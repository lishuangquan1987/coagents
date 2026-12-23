package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"time"
)

// EventRecord 是 events.jsonl 中的一行审计事件。CRC 为 IEEE CRC32，覆盖除 CRC 外的规范字段。
type EventRecord struct {
	Seq          uint64          `json:"seq"`
	Kind         string          `json:"kind"`
	Time         time.Time       `json:"time"`
	StepID       string          `json:"stepId,omitempty"`
	RoleID       string          `json:"roleId,omitempty"`
	MemberID     string          `json:"memberId,omitempty"`
	Body         string          `json:"body,omitempty"`
	Origin       string          `json:"origin,omitempty"` // new | resume
	Phase        string          `json:"phase,omitempty"`  // observed | complete | final（补写 final 不替换 prompt）
	Truncated    bool            `json:"truncated,omitempty"`
	PromptDigest string          `json:"promptDigest,omitempty"`
	RawDigest    string          `json:"rawDigest,omitempty"`
	Data         json.RawMessage `json:"data,omitempty"`
	CRC          uint32          `json:"crc"`
}

// JournalStatus 描述 journal 可读完整前缀及损坏尾部位置（若有）。
type JournalStatus struct {
	Records     []EventRecord `json:"records"`
	CompleteSeq uint64        `json:"completeSeq"`
	Corrupt     bool          `json:"corrupt"`
	CorruptAt   int64         `json:"corruptAt"`
	Reason      string        `json:"reason,omitempty"`
	NeedsHuman  bool          `json:"needsHuman"`
}

// PromptSeal 记录 step 完整 prompt 原件的摘要与大小信息。
type PromptSeal struct {
	StepID       string    `json:"stepId"`
	PromptDigest string    `json:"promptDigest"`
	RawDigest    string    `json:"rawDigest"`
	Size         int       `json:"size"`
	RawSize      int       `json:"rawSize"`
	SealedAt     time.Time `json:"sealedAt"`
}

func eventCRC(ev EventRecord) uint32 {
	// 复制结构体并清零 CRC 字段后序列化，字段集合固定、键序由 struct 顺序确定。
	ev.CRC = 0
	b, _ := json.Marshal(ev)
	return crc32.ChecksumIEEE(b)
}

// ReadJournalFile 顺序解析 events.jsonl 完整行：遇到 JSON 不完整、CRC 不符或序号非递增时停止，
// 仅返回损坏点之前的完整前缀，绝不读取损坏点之后的内容，也绝不修改文件字节。
func ReadJournalFile(path string) (JournalStatus, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return JournalStatus{}, nil
		}
		return JournalStatus{}, err
	}
	st := JournalStatus{}
	var prevSeq uint64
	for off := 0; off < len(raw); {
		relNL := bytes.IndexByte(raw[off:], '\n')
		if relNL < 0 {
			// 尾部无换行：要么是未写完的半行，要么是无换行完整 JSON（仍需 CRC 通过才认，但长度不完整也可能 CRC 过？仍要求换行终止）
			if off < len(raw) {
				st.Corrupt = true
				st.CorruptAt = int64(off)
				st.Reason = "unterminated journal line (partial write tail)"
			}
			break
		}
		lineEnd := off + relNL
		line := raw[off:lineEnd]
		nextOff := lineEnd + 1
		trimmed := bytes.TrimSuffix(line, []byte{'\r'})
		if len(trimmed) == 0 {
			st.Corrupt = true
			st.CorruptAt = int64(off)
			st.Reason = "empty journal line"
			break
		}
		var ev EventRecord
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			st.Corrupt = true
			st.CorruptAt = int64(off)
			st.Reason = "corrupt journal JSON: " + err.Error()
			break
		}
		if eventCRC(ev) != ev.CRC {
			st.Corrupt = true
			st.CorruptAt = int64(off)
			st.Reason = "journal CRC mismatch"
			break
		}
		if ev.Seq <= prevSeq {
			st.Corrupt = true
			st.CorruptAt = int64(off)
			st.Reason = "journal sequence not monotonic"
			break
		}
		prevSeq = ev.Seq
		st.CompleteSeq = ev.Seq
		st.Records = append(st.Records, ev)
		off = nextOff
	}
	st.NeedsHuman = st.Corrupt
	return st, nil
}

func (s *Store) eventsPath(runID string) string {
	return filepath.Join(s.RunDir(runID), "events.jsonl")
}

// AppendEvent 先追加 events.jsonl 并 fsync 成功，之后才更新内存投影并触发 OnProject。
// 若 journal 已有损坏尾部，拒绝向损坏点之后继续追加（ErrNeedsHuman），保护审计真实性。
func (s *Store) AppendEvent(runID string, ev EventRecord) (EventRecord, error) {
	if err := s.checkOpen(); err != nil {
		return EventRecord{}, err
	}
	s.opMu.Lock()
	saved, proj, notify, err := s.appendEventPersisted(runID, ev)
	s.opMu.Unlock()
	// OnProject 在 opMu 与 mu 均释放后调用，回调里可安全调用同实例 LoadMeta/Projection/AppendEvent。
	if err == nil && notify && s.getHooks().OnProject != nil {
		s.getHooks().OnProject(cloneProjection(proj))
	}
	return saved, err
}

// appendEventLocked 供已持有 opMu 的内部流程（如冻结提交后补写审计）调用；
// 与 AppendEvent 一样不在锁内触发 OnProject，投影回调由外层或下次正常 AppendEvent 驱动。
func (s *Store) appendEventLocked(runID string, ev EventRecord) (EventRecord, error) {
	saved, _, _, err := s.appendEventPersisted(runID, ev)
	return saved, err
}

func (s *Store) invalidateProj(runID string) {
	s.mu.Lock()
	delete(s.proj, runID)
	delete(s.projSize, runID)
	s.mu.Unlock()
}

// appendEventPersisted 在调用方持有 opMu 时执行全部持久化与缓存更新；返回 notify=true 表示
// 应由调用方在释放 opMu 后调用 OnProject(proj)。
func (s *Store) appendEventPersisted(runID string, ev EventRecord) (EventRecord, Projection, bool, error) {
	if err := s.ensureRunDirs(runID); err != nil {
		return EventRecord{}, Projection{}, false, err
	}
	jst, err := ReadJournalFile(s.eventsPath(runID))
	if err != nil {
		return EventRecord{}, Projection{}, false, err
	}
	if jst.Corrupt {
		return EventRecord{}, Projection{}, false, fmt.Errorf("%w: journal already corrupt at offset %d (%s)", ErrNeedsHuman, jst.CorruptAt, jst.Reason)
	}
	h := s.getHooks()
	if h.BeforeAppendJournal != nil {
		if err := h.BeforeAppendJournal(); err != nil {
			s.invalidateProj(runID)
			return EventRecord{}, Projection{}, false, fmt.Errorf("before append journal: %w", err)
		}
	}
	m, err := s.loadMetaUnlocked(runID)
	if err != nil {
		return EventRecord{}, Projection{}, false, err
	}
	seq := m.LastEventSeq
	if jst.CompleteSeq > seq {
		seq = jst.CompleteSeq
	}
	ev.Seq = seq + 1
	if ev.Time.IsZero() {
		ev.Time = time.Now().UTC()
	}
	ev.Data = copyBytes(ev.Data)
	ev.CRC = eventCRC(ev)
	line, err := json.Marshal(ev)
	if err != nil {
		return EventRecord{}, Projection{}, false, err
	}
	// 一旦开始追加，任何错误（含 AfterAppendJournal / saveMeta 失败）都可能已改变磁盘前缀，必须作废缓存。
	if err := appendLineSync(s.eventsPath(runID), append(line, '\n')); err != nil {
		s.invalidateProj(runID)
		return EventRecord{}, Projection{}, false, fmt.Errorf("append journal: %w", err)
	}
	if h.AfterAppendJournal != nil {
		// 磁盘已持久化但通知前崩溃：作废缓存，下次 Projection 从磁盘前缀重放对齐。
		if err := h.AfterAppendJournal(); err != nil {
			s.invalidateProj(runID)
			return EventRecord{}, Projection{}, false, fmt.Errorf("after append journal: %w", err)
		}
	}

	// 落盘成功后：先持久化 meta 序号与内存投影缓存，OnProject 交给外层在无锁状态触发。
	m.LastEventSeq = ev.Seq
	if err := s.saveMeta(m); err != nil {
		s.invalidateProj(runID)
		return EventRecord{}, Projection{}, false, err
	}
	proj := s.buildProjectionLocked(runID, m, jst.Records)
	proj.ReadView = append(proj.ReadView, ev)
	proj.HistoryEvents = append(proj.HistoryEvents, ev)
	proj.Run.LastSeq = ev.Seq
	proj.Run.EventCount = len(proj.ReadView)
	s.mu.Lock()
	s.proj[runID] = proj
	if fi, statErr := os.Stat(s.eventsPath(runID)); statErr == nil {
		s.projSize[runID] = fi.Size()
	}
	s.mu.Unlock()
	return ev, proj, true, nil
}

// ReadEvents 读取磁盘上完整的合法 journal 前缀及损坏标记。
func (s *Store) ReadEvents(runID string) (JournalStatus, error) {
	if err := s.checkOpen(); err != nil {
		return JournalStatus{}, err
	}
	return ReadJournalFile(s.eventsPath(runID))
}

// SealPrompt 把 step 的完整原始 Prompt 字节逐字节写入 prompts/<stepID>.txt（原子写 + fsync），
// 并把 promptDigest（SHA-256）关联进审计事件。cleanPrompt 只用于展示截断，不覆盖原件。
func (s *Store) SealPrompt(runID, stepID string, rawPrompt, cleanPrompt []byte) (PromptSeal, error) {
	if err := s.checkOpen(); err != nil {
		return PromptSeal{}, err
	}
	if stepID == "" {
		return PromptSeal{}, errors.New("stepID must not be empty")
	}
	s.opMu.Lock()
	if err := s.ensureRunDirs(runID); err != nil {
		s.opMu.Unlock()
		return PromptSeal{}, err
	}
	promptPath := filepath.Join(s.RunDir(runID), "prompts", safeFileName(stepID)+".txt")
	h := s.getHooks()
	if err := s.atomicWriteFile(promptPath, rawPrompt, 0o600, h.BeforeRename, h.AfterRename); err != nil {
		s.opMu.Unlock()
		return PromptSeal{}, err
	}
	digest := sha256Hex(rawPrompt)
	body := string(cleanPrompt)
	truncated := false
	if len(cleanPrompt) == 0 || body == string(rawPrompt) {
		body = string(rawPrompt)
	} else {
		truncated = true
	}
	seal := PromptSeal{
		StepID:       stepID,
		PromptDigest: digest,
		RawDigest:    digest,
		Size:         len(rawPrompt),
		RawSize:      len(rawPrompt),
		SealedAt:     time.Now().UTC(),
	}
	m, err := s.loadMetaUnlocked(runID)
	if err != nil {
		s.opMu.Unlock()
		return PromptSeal{}, err
	}
	m.Prompts[stepID] = seal
	m.LastTxSeq++
	if err := s.saveMeta(m); err != nil {
		s.opMu.Unlock()
		return PromptSeal{}, err
	}
	s.opMu.Unlock()

	// 关联审计事件在 prompt 文件与 meta 都已持久化之后写入（AppendEvent 内部自取锁）。
	if _, err := s.AppendEvent(runID, EventRecord{
		Kind:         "prompt.sealed",
		StepID:       stepID,
		Body:         body,
		Truncated:    truncated,
		PromptDigest: digest,
		RawDigest:    digest,
	}); err != nil {
		return seal, err
	}
	return seal, nil
}

// LoadPrompt 读取完整 Prompt 原文字节并返回其 SHA-256 摘要。
func (s *Store) LoadPrompt(runID, stepID string) ([]byte, string, error) {
	if err := s.checkOpen(); err != nil {
		return nil, "", err
	}
	b, err := os.ReadFile(filepath.Join(s.RunDir(runID), "prompts", safeFileName(stepID)+".txt"))
	if err != nil {
		return nil, "", err
	}
	digest := sha256Hex(b)
	m, err := s.LoadMeta(runID)
	if err == nil && len(m.Prompts) > 0 {
		if seal, ok := m.Prompts[stepID]; ok && seal.PromptDigest != "" && seal.PromptDigest != digest {
			return nil, "", fmt.Errorf("%w: prompt %s digest mismatch", ErrSnapshotInvalid, stepID)
		}
	}
	return b, digest, nil
}

// LoadRawPrompt 返回与 LoadPrompt 相同的完整原始 Prompt 字节。
func (s *Store) LoadRawPrompt(runID, stepID string) ([]byte, error) {
	b, _, err := s.LoadPrompt(runID, stepID)
	return b, err
}

func safeFileName(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
			if c == '.' && (i == 0 || s[i-1] == '.') {
				out = append(out, '_')
			} else {
				out = append(out, c)
			}
		default:
			out = append(out, '_')
		}
	}
	if len(out) == 0 {
		return "unnamed"
	}
	return string(out)
}
