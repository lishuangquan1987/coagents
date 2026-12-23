package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"coagents/internal/agent"
)

// GroupSpec 是冻结编组的标识与成员清单（对应计划中 SessionSnapshot.Group 的组标识与 Members 约束）。
type GroupSpec struct {
	Name        string       `json:"name"`
	DefaultRole string       `json:"defaultRole"`
	Merge       string       `json:"merge"`
	Members     []MemberSpec `json:"members"`
}

// MemberSpec 固定成员 ID、角色、AgentID/驱动、模型原态与提示摘要。
type MemberSpec struct {
	ID           string            `json:"id"`
	RoleID       string            `json:"roleId"`
	AgentID      string            `json:"agentId"`
	Driver       string            `json:"driver"`
	Model        agent.ModelChoice `json:"model"`
	PromptDigest string            `json:"promptDigest"`
}

// FileSnapshot 保存未提交恢复输入文件的相对路径、源引用、SHA-256、权限与完整字节 body。
// Body 在 JSON 中以 base64 编码存储，读取后还原为原始字节，不受磁盘原文件后续修改/删除影响。
type FileSnapshot struct {
	Path       string `json:"path"`
	SourcePath string `json:"sourcePath"`
	SHA256     string `json:"sha256"`
	Mode       uint32 `json:"mode"`
	Body       []byte `json:"body"`
}

// SessionSnapshot 是会话冻结的权威规则快照；FrozenRulesJSON 为完整可还原原字节。
type SessionSnapshot struct {
	ID                 string                 `json:"id"`
	Dir                string                 `json:"dir"`
	DefaultRole        string                 `json:"defaultRole"`
	Group              GroupSpec              `json:"group"`
	FrozenRulesJSON    []byte                 `json:"frozenRulesJson"`
	RulesDigest        string                 `json:"rulesDigest"`
	SourceRefs         []string               `json:"sourceRefs"`
	SessionFiles       []FileSnapshot         `json:"sessionFiles"`
	RoleTemplateSource string                 `json:"roleTemplateSource"`
	CompiledRulesJSON  []byte                 `json:"compiledRulesJson"`
	SanitizedAt        time.Time              `json:"sanitizedAt"`
	Dependencies       []string               `json:"dependencies"`
	DefaultModelChoice agent.ModelChoice      `json:"defaultModelChoice"`
	MergeConfig        string                 `json:"mergeConfig"`
	Bindings           []agent.SessionBinding `json:"bindings"`
	CreatedAt          time.Time              `json:"createdAt"`
	ContentDigest      string                 `json:"contentDigest"`
}

func normalizeSnapshot(snap *SessionSnapshot) {
	if snap.DefaultModelChoice.Mode == "follow" {
		snap.DefaultModelChoice.Selected = ""
	}
	for i := range snap.Group.Members {
		if snap.Group.Members[i].Model.Mode == "follow" {
			snap.Group.Members[i].Model.Selected = ""
		}
	}
	for i := range snap.Bindings {
		if snap.Bindings[i].ModelChoice.Mode == "follow" {
			snap.Bindings[i].ModelChoice.Selected = ""
		}
	}
	if snap.CreatedAt.IsZero() {
		snap.CreatedAt = time.Now().UTC()
	}
}

func snapshotContentDigest(snap SessionSnapshot) (string, error) {
	snap.ContentDigest = ""
	b, err := json.Marshal(snap)
	if err != nil {
		return "", err
	}
	return sha256Hex(b), nil
}

func prepareSnapshot(runID string, in SessionSnapshot) (SessionSnapshot, []byte, string, error) {
	snap := in
	if len(snap.FrozenRulesJSON) == 0 {
		return SessionSnapshot{}, nil, "", errors.New("FrozenRulesJSON must not be empty")
	}
	digest := sha256Hex(snap.FrozenRulesJSON)
	if snap.RulesDigest != "" && snap.RulesDigest != digest {
		return SessionSnapshot{}, nil, "", fmt.Errorf("RulesDigest %s does not match sha256(FrozenRulesJSON) %s", snap.RulesDigest, digest)
	}
	snap.RulesDigest = digest
	if snap.Group.Name == "" {
		return SessionSnapshot{}, nil, "", errors.New("Group.Name must not be empty for frozen session")
	}
	if snap.ID == "" {
		return SessionSnapshot{}, nil, "", errors.New("snapshot ID must not be empty")
	}
	if err := validateFileSnapshots(snap.SessionFiles); err != nil {
		return SessionSnapshot{}, nil, "", err
	}
	if snap.MergeConfig != "" {
		snap.Group.Merge = snap.MergeConfig
	}
	normalizeSnapshot(&snap)
	cd, err := snapshotContentDigest(snap)
	if err != nil {
		return SessionSnapshot{}, nil, "", err
	}
	snap.ContentDigest = cd
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return SessionSnapshot{}, nil, "", err
	}
	withNL := append(data, '\n')
	return snap, withNL, sha256Hex(withNL), nil
}

func validateFileSnapshots(files []FileSnapshot) error {
	for _, f := range files {
		if !isLocalRel(f.Path) {
			return fmt.Errorf("SessionFiles path %q must be a safe relative path inside session", f.Path)
		}
		if f.SHA256 != "" && sha256Hex(f.Body) != f.SHA256 {
			return fmt.Errorf("SessionFiles %s body sha256 mismatch", f.Path)
		}
	}
	return nil
}

// Freeze 原子持久化会话冻结快照：快照文件按内容寻址写入不可变文件名（不覆盖已有快照），
// 先写快照文件并 fsync，最后原子替换 meta.json 作为唯一提交点。已冻结 run 内容相同则幂等成功，
// 内容不同则返回 ErrSnapshotImmutable；冻结不会释放任何 tombstone。
func (s *Store) Freeze(runID string, snap SessionSnapshot) error {
	return s.freezeInternal(runID, snap, nil, "", nil)
}

// FreezeWithFirstInput 在同一提交事务中落盘冻结编组/规则、首个完整 prompt 字节、
// 首次输入标记与 SessionBinding。崩溃于 meta 提交点前时 meta 保持未冻结完整旧态；
// 只有 meta 原子替换成功才表示整个冻结+首输入事务生效。
func (s *Store) FreezeWithFirstInput(runID string, snap SessionSnapshot, firstPrompt []byte, stepID string, binding agent.SessionBinding) error {
	if len(firstPrompt) == 0 {
		return errors.New("firstPrompt must not be empty for FreezeWithFirstInput")
	}
	if stepID == "" {
		return errors.New("stepID must not be empty for FreezeWithFirstInput")
	}
	// 按 Member 去重合并（同 Member 时入参 binding 作为最新事实），保证快照与 meta 的 Bindings 顺序一致。
	merged := mergeBindingByMember(append(append([]agent.SessionBinding(nil), snap.Bindings...), binding))
	snap.Bindings = merged
	return s.freezeInternal(runID, snap, firstPrompt, stepID, merged)
}

func normalizeBindings(list []agent.SessionBinding) []agent.SessionBinding {
	out := cloneBindings(list)
	for i := range out {
		if out[i].ModelChoice.Mode == "follow" {
			out[i].ModelChoice.Selected = ""
		}
	}
	return out
}

func sameFrozenContent(m Meta, snap SessionSnapshot, _ string) bool {
	if m.RulesDigest != snap.RulesDigest || m.DefaultRole != snap.DefaultRole || m.Dir != snap.Dir || m.SnapshotID != snap.ID {
		return false
	}
	if len(m.Members) > 0 || len(snap.Group.Members) > 0 {
		// Group JSON 比较已覆盖成员。
	}
	f1, _ := json.Marshal(m.Members)
	f2, _ := json.Marshal(snap.Group.Members)
	if string(m.FrozenRulesJSON) != string(snap.FrozenRulesJSON) {
		return false
	}
	g1, _ := json.Marshal(m.Group)
	g2, _ := json.Marshal(snap.Group)
	if !bytes.Equal(g1, g2) {
		return false
	}
	b1, _ := json.Marshal(normalizeBindings(m.Bindings))
	b2, _ := json.Marshal(normalizeBindings(snap.Bindings))
	return bytes.Equal(b1, b2) && (len(f1) == 0 || bytes.Equal(f1, f2))
}

func (s *Store) freezeInternal(runID string, in SessionSnapshot, firstPrompt []byte, stepID string, allBindings []agent.SessionBinding) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	// I1：先赋给 snap.Bindings 再过 normalize/prepare，确保快照文件与 meta.Bindings 完全一致。
	if allBindings != nil {
		in.Bindings = normalizeBindings(allBindings)
	}
	prepared, snapBytes, snapFileSHA, err := prepareSnapshot(runID, in)
	if err != nil {
		return err
	}

	s.opMu.Lock()
	projNotify, err := s.freezePersisted(runID, prepared, snapBytes, snapFileSHA, firstPrompt, stepID)
	s.opMu.Unlock()
	// 若在 meta 提交后通知/收尾阶段出错，真实错误如实向上返回，但盘上权威 meta 已是冻结完成状态；
	// 后续 ScanUnfinished 或幂等重放会把 freeze:<runID> intent 与审计事件补齐为 done。
	if err != nil {
		return err
	}
	if projNotify != nil {
		if h := s.getHooks(); h.OnProject != nil {
			h.OnProject(cloneProjection(*projNotify))
		}
	}
	return nil
}

func (s *Store) freezePersisted(runID string, prepared SessionSnapshot, snapBytes []byte, snapFileSHA string, firstPrompt []byte, stepID string) (*Projection, error) {
	if err := s.ensureRunDirs(runID); err != nil {
		return nil, err
	}
	h := s.getHooks()

	// C2：按内容寻址的不可变快照文件名——第二次 Freeze 永远写新文件，绝不覆盖已落盘快照。
	snapRel := filepath.ToSlash(filepath.Join("snapshots", fmt.Sprintf("session-%s-%s.json", safeFileName(prepared.ID), snapFileSHA[:16])))
	snapAbs := filepath.Join(s.RunDir(runID), filepath.FromSlash(snapRel))

	// C3：已冻结检查在触碰 intent 和任何文件之前执行，已提交事实绝不被改写。
	m0, err := s.loadMetaUnlocked(runID)
	if err != nil {
		return nil, err
	}
	if m0.Frozen {
		if sameFrozenContent(m0, prepared, snapRel) {
			if firstPrompt == nil || (m0.FirstInputRecorded && m0.FirstStepID == stepID && m0.FirstPromptDigest == sha256Hex(firstPrompt)) {
				s.reconcileFreezeIntent(runID)
				return nil, nil
			}
		}
		return nil, fmt.Errorf("%w (run %s)", ErrSnapshotImmutable, runID)
	}

	// 未冻结但已有卡在 started 的 freeze intent 时，按未完成 intent 规则处理，不盲目重开一遍。
	if firstPrompt != nil {
		latest, _, err := s.latestIntents(runID)
		if err != nil {
			return nil, err
		}
		if prev, ok := latest["freeze:"+runID]; ok && (prev.State == TxStarted || prev.State == TxIntentSaved || prev.State == TxEffectUnknown) {
			rec := prev
			if err := s.recordIntentState(runID, &rec, TxEffectUnknown); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("%w: previous freeze intent for run %s did not reach commit point (state=%s)", ErrNeedsHuman, runID, prev.State)
		}
	}

	// 若目标不可变快照文件已存在（同一次重试留下的孤儿文件），先验证字节一致；否则原子写入。
	if existingBytes, rerr := os.ReadFile(snapAbs); rerr == nil {
		if sha256Hex(existingBytes) != snapFileSHA {
			return nil, errors.New("immutable content-addressed snapshot file collision with different bytes")
		}
	} else {
		if err := s.atomicWriteFile(snapAbs, snapBytes, 0o600, h.BeforeRename, h.AfterRename); err != nil {
			return nil, fmt.Errorf("write snapshot file: %w", err)
		}
	}

	// 若指定了首条输入事务，按固定顺序记录事务意图（快照文件已安全落盘后 durable intent -> started）。
	var txIntent Intent
	if firstPrompt != nil {
		if h.BeforeWriteIntent != nil {
			if err := h.BeforeWriteIntent(); err != nil {
				return nil, fmt.Errorf("freeze before intent: %w", err)
			}
		}
		payload := json.RawMessage(fmt.Sprintf(`{"snapshotId":%q,"stepId":%q,"rulesDigest":%q,"snapshotSha256":%q}`, prepared.ID, stepID, prepared.RulesDigest, snapFileSHA))
		cd, _ := CommandDigest(payload)
		txIntent = Intent{ActionID: "freeze:" + runID, CommandDigest: cd, StepID: stepID, Kind: "session.freeze", Payload: payload}
		if err := s.recordIntentState(runID, &txIntent, TxIntentSaved); err != nil {
			return nil, err
		}
		if h.AfterWriteIntent != nil {
			if err := h.AfterWriteIntent(); err != nil {
				return nil, fmt.Errorf("freeze after intent: %w", err)
			}
		}
		if err := s.recordIntentState(runID, &txIntent, TxStarted); err != nil {
			return nil, err
		}
	}

	var firstDigest string
	if firstPrompt != nil {
		promptAbs := filepath.Join(s.RunDir(runID), "prompts", safeFileName(stepID)+".txt")
		if err := s.atomicWriteFile(promptAbs, firstPrompt, 0o600, h.BeforeRename, h.AfterRename); err != nil {
			return nil, fmt.Errorf("write first prompt file: %w", err)
		}
		firstDigest = sha256Hex(firstPrompt)
	}

	// 在 meta 提交前重读最新 meta，保留 tombstone、已有 prompt 记录与幂等账本。
	m, err := s.loadMetaUnlocked(runID)
	if err != nil {
		return nil, err
	}
	if m.Frozen {
		return nil, fmt.Errorf("%w (run %s became frozen concurrently)", ErrSnapshotImmutable, runID)
	}
	m.Frozen = true
	m.SnapshotID = prepared.ID
	m.SnapshotFile = snapRel
	m.SnapshotSHA256 = snapFileSHA
	m.FrozenRulesJSON = copyBytes(prepared.FrozenRulesJSON)
	m.RulesDigest = prepared.RulesDigest
	m.Group = prepared.Group
	m.DefaultRole = prepared.DefaultRole
	m.Members = prepared.Group.Members
	m.Dir = prepared.Dir
	if m.Cwd == "" {
		m.Cwd = prepared.Dir
	}
	if prepared.MergeConfig != "" {
		m.MergeConfig = prepared.MergeConfig
	} else if prepared.Group.Merge != "" {
		m.MergeConfig = prepared.Group.Merge
	}
	m.Bindings = cloneBindings(prepared.Bindings)
	if firstPrompt != nil {
		m.FirstInputRecorded = true
		m.FirstStepID = stepID
		m.FirstPromptDigest = firstDigest
		m.Prompts[stepID] = PromptSeal{
			StepID:       stepID,
			PromptDigest: firstDigest,
			RawDigest:    firstDigest,
			Size:         len(firstPrompt),
			RawSize:      len(firstPrompt),
			SealedAt:     time.Now().UTC(),
		}
	}

	// meta.json 原子替换是唯一的权威提交点。提交后立即作废投影缓存。
	if err := s.saveMeta(m); err != nil {
		return nil, fmt.Errorf("commit freeze meta: %w", err)
	}
	s.invalidateProj(runID)

	// 以下收尾步骤若返回错误（如钩子注入崩溃），盘上 meta 已完整提交；保持错误如实返回，
	// 同时尽力把 intent/审计补齐（失败也不篡改 meta.Frozen），启动扫描 ScanUnfinished 会幂等补齐。
	s.reconcileFreezeIntent(runID)
	if firstPrompt != nil {
		jst, rerr := ReadJournalFile(s.eventsPath(runID))
		if rerr == nil && !jst.Corrupt {
			hasFrozenEvent := false
			for _, ev := range jst.Records {
				if ev.Kind == "session.frozen" && ev.StepID == stepID {
					hasFrozenEvent = true
					break
				}
			}
			if !hasFrozenEvent {
				_, proj, notify, err := s.appendEventPersisted(runID, EventRecord{
					Kind:         "session.frozen",
					StepID:       stepID,
					Body:         fmt.Sprintf("frozen group=%s rulesDigest=%s", m.Group.Name, m.RulesDigest),
					PromptDigest: firstDigest,
				})
				if err != nil {
					return nil, fmt.Errorf("freeze committed in meta but session.frozen audit append failed: %w", err)
				}
				if notify {
					return &proj, nil
				}
			}
		}
	}
	return nil, nil
}

// reconcileFreezeIntent 在权威 meta 已提交冻结的前提下，把 freeze:<runID> intent 补齐到 done。
// 调用方需持有 opMu。
func (s *Store) reconcileFreezeIntent(runID string) error {
	m, err := s.loadMetaUnlocked(runID)
	if err != nil {
		return err
	}
	if !m.Frozen || !m.FirstInputRecorded || m.SnapshotSHA256 == "" {
		return nil
	}
	latest, _, err := s.latestIntents(runID)
	if err != nil {
		return err
	}
	actionID := "freeze:" + runID
	prev, ok := latest[actionID]
	if !ok || prev.State == TxDone {
		return nil
	}
	rec := prev
	return s.recordIntentState(runID, &rec, TxDone)
}

func mergeBindingByMember(list []agent.SessionBinding) []agent.SessionBinding {
	out := make([]agent.SessionBinding, 0, len(list))
	for _, b := range list {
		found := false
		for i := range out {
			if out[i].Member == b.Member {
				out[i] = b
				found = true
				break
			}
		}
		if !found {
			out = append(out, b)
		}
	}
	return out
}

func cloneBindings(in []agent.SessionBinding) []agent.SessionBinding {
	out := make([]agent.SessionBinding, len(in))
	copy(out, in)
	return out
}

// LoadSessionSnapshot 读盘校验快照完整性：文件必须存在、SHA-256 与 meta 记录一致、
// FrozenRulesJSON 的 sha256 与快照及 meta 中记录的 RulesDigest 一致、ContentDigest 自洽。
// 任一项不符即返回错误拒绝恢复，绝不重算填补或用当前模板修复，也绝不重建丢失的快照文件。
func (s *Store) LoadSessionSnapshot(runID string) (SessionSnapshot, error) {
	if err := s.checkOpen(); err != nil {
		return SessionSnapshot{}, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	m, err := s.loadMetaUnlocked(runID)
	if err != nil {
		return SessionSnapshot{}, fmt.Errorf("load meta for snapshot: %w", err)
	}
	if m.SnapshotFile == "" || m.RulesDigest == "" || m.SnapshotSHA256 == "" {
		return SessionSnapshot{}, fmt.Errorf("%w: run %s has incomplete snapshot reference/digests in meta", ErrSnapshotInvalid, runID)
	}
	snapPath := filepath.Join(s.RunDir(runID), filepath.FromSlash(m.SnapshotFile))
	raw, err := os.ReadFile(snapPath)
	if err != nil {
		return SessionSnapshot{}, fmt.Errorf("%w: snapshot file missing or unreadable (%v)", ErrSnapshotInvalid, err)
	}
	if sha256Hex(raw) != m.SnapshotSHA256 {
		return SessionSnapshot{}, fmt.Errorf("%w: snapshot file sha256 does not match meta recorded snapshot digest", ErrSnapshotInvalid)
	}
	var snap SessionSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return SessionSnapshot{}, fmt.Errorf("%w: snapshot JSON truncated or corrupt (%v)", ErrSnapshotInvalid, err)
	}
	if snap.ID == "" || m.SnapshotID != snap.ID || len(snap.FrozenRulesJSON) == 0 {
		return SessionSnapshot{}, fmt.Errorf("%w: snapshot identity/rules missing", ErrSnapshotInvalid)
	}
	if sha256Hex(snap.FrozenRulesJSON) != snap.RulesDigest || snap.RulesDigest != m.RulesDigest {
		return SessionSnapshot{}, fmt.Errorf("%w: frozen rules digest mismatch with meta", ErrSnapshotInvalid)
	}
	if len(m.FrozenRulesJSON) > 0 && sha256Hex(m.FrozenRulesJSON) != m.RulesDigest {
		return SessionSnapshot{}, fmt.Errorf("%w: meta frozen rules digest mismatch", ErrSnapshotInvalid)
	}
	cd, err := snapshotContentDigest(snap)
	if err != nil || cd != snap.ContentDigest {
		return SessionSnapshot{}, fmt.Errorf("%w: snapshot content digest mismatch", ErrSnapshotInvalid)
	}
	if err := validateFileSnapshots(snap.SessionFiles); err != nil {
		return SessionSnapshot{}, fmt.Errorf("%w: %v", ErrSnapshotInvalid, err)
	}
	return snap, nil
}

// VerifySnapshotFiles 检查 baseDir 下的恢复文件与快照中记录的 SHA-256 完全一致。
func (s *Store) VerifySnapshotFiles(snap SessionSnapshot, baseDir string) error {
	for _, f := range snap.SessionFiles {
		p := filepath.Join(baseDir, filepath.FromSlash(f.Path))
		b, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("verify restored file %s: %w", f.Path, err)
		}
		if sha256Hex(b) != f.SHA256 || !bytes.Equal(b, f.Body) {
			return fmt.Errorf("restored file %s does not match frozen snapshot sha256", f.Path)
		}
	}
	return nil
}

// RestoreSessionFiles 将快照内的未提交文件完整 body 恢复到 destDir（按快照相对路径原子写入）。
func (s *Store) RestoreSessionFiles(snap SessionSnapshot, destDir string) error {
	if err := validateFileSnapshots(snap.SessionFiles); err != nil {
		return err
	}
	h := s.getHooks()
	for _, f := range snap.SessionFiles {
		p := filepath.Join(destDir, filepath.FromSlash(f.Path))
		if err := s.atomicWriteFile(p, f.Body, 0o600, h.BeforeRename, h.AfterRename); err != nil {
			return err
		}
	}
	return nil
}

// RecordModelObserved 追加一次入口实际解析/发送模型的观察记录，不改写 ModelChoice 原态。
func (s *Store) RecordModelObserved(runID string, obs agent.ModelObserved) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	s.opMu.Lock()
	if err := s.ensureRunDirs(runID); err != nil {
		s.opMu.Unlock()
		return err
	}
	m, err := s.loadMetaUnlocked(runID)
	if err != nil {
		s.opMu.Unlock()
		return err
	}
	m.Observations = append(m.Observations, obs)
	for i := range m.Bindings {
		if obs.Instance == "" || m.Bindings[i].ModelChoice.InstanceID == obs.Instance || m.Bindings[i].ModelObserved.Instance == obs.Instance {
			m.Bindings[i].ModelObserved = obs
		}
	}
	if err := s.saveMeta(m); err != nil {
		s.opMu.Unlock()
		return err
	}
	s.opMu.Unlock()
	_, err = s.AppendEvent(runID, EventRecord{
		Kind: "model.observed",
		Body: fmt.Sprintf("instance=%s sent=%s source=%s", obs.Instance, obs.SentID, obs.Source),
	})
	return err
}
