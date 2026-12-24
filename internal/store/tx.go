package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Intent 是一次外部副作用动作的计划与持久化状态记录。
type Intent struct {
	ActionID      string          `json:"actionId"`
	CommandDigest string          `json:"commandDigest"`
	StepID        string          `json:"stepId"`
	Kind          string          `json:"kind"`
	Payload       json.RawMessage `json:"payload"`
	CreatedAt     time.Time       `json:"createdAt"`
	UpdatedAt     time.Time       `json:"updatedAt"`
	State         string          `json:"state"`
	Result        []byte          `json:"result,omitempty"`
	Error         string          `json:"error,omitempty"`
	Recovered     bool            `json:"recovered,omitempty"`
	Seq           uint64          `json:"seq"`
}

// Tx 是 Intent 的别名（当前事务/动作快照）。
type Tx = Intent

// TxRecord 是持久化在 meta.json ActionIDs 中的事务快照类型。
type TxRecord = Intent

// TxStatus 是动作执行或幂等查询后的状态视图。
type TxStatus struct {
	ActionID      string `json:"actionId"`
	CommandDigest string `json:"commandDigest"`
	State         string `json:"state"`
	Result        []byte `json:"result,omitempty"`
	Error         string `json:"error,omitempty"`
	NeedsHuman    bool   `json:"needsHuman"`
}

// DigestBytes 返回字节串的 SHA-256 十六进制小写摘要。
func DigestBytes(b []byte) string { return sha256Hex(b) }

// CommandDigest 计算 canonical JSON（去空白、键序规范化）的 SHA-256 摘要。
// 使用 json.Number 保留大整数精度（避免 >2^53 整数被 float64 舍入成相同值）；
// 非合法 JSON 的原始字节则按原始字节计算 SHA-256。
func CommandDigest(v any) (string, error) {
	raw, ok := v.(json.RawMessage)
	if !ok {
		switch t := v.(type) {
		case []byte:
			raw = t
		default:
			b, err := json.Marshal(v)
			if err != nil {
				return "", err
			}
			return sha256Hex(b), nil
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err == nil {
		// 确保没有第二个拼接 JSON 值残留。
		var extra any
		if err := dec.Decode(&extra); errors.Is(err, io.EOF) {
			if canon, err := json.Marshal(decoded); err == nil {
				return sha256Hex(canon), nil
			}
		}
	}
	return sha256Hex(raw), nil
}

func (s *Store) intentsPath(runID string) string {
	return filepath.Join(s.RunDir(runID), "intents.jsonl")
}

func readIntentsFromFile(path string) ([]Intent, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Intent
	for off := 0; off < len(raw); {
		nl := -1
		for i := off; i < len(raw); i++ {
			if raw[i] == '\n' {
				nl = i
				break
			}
		}
		if nl < 0 {
			break // 末尾未完整换行的半行视为崩溃尾部，不当作已确认记录
		}
		line := raw[off:nl]
		off = nl + 1
		if len(line) == 0 {
			continue
		}
		var in Intent
		if err := json.Unmarshal(line, &in); err != nil {
			break
		}
		out = append(out, in)
	}
	return out, nil
}

func (s *Store) latestIntents(runID string) (map[string]Intent, uint64, error) {
	list, err := readIntentsFromFile(s.intentsPath(runID))
	if err != nil {
		return nil, 0, err
	}
	m := make(map[string]Intent, len(list))
	var maxSeq uint64
	for _, in := range list {
		m[in.ActionID] = in
		if in.Seq > maxSeq {
			maxSeq = in.Seq
		}
	}
	return m, maxSeq, nil
}

func (s *Store) appendIntent(runID string, in Intent) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return appendLineSync(s.intentsPath(runID), append(data, '\n'))
}

func (s *Store) saveTxSnapshot(runID string, in Intent) error {
	b, err := json.MarshalIndent(in, "", "  ")
	if err != nil {
		return err
	}
	h := s.getHooks()
	return s.atomicWriteFile(filepath.Join(s.RunDir(runID), "tx.json"), append(b, '\n'), 0o600, h.BeforeRename, h.AfterRename)
}

// recordIntentState 在调用方持有 opMu 时持久化一次 intent 状态变更（追加 intents.jsonl + fsync、
// 原子写 tx.json，并在终态/effect_unknown 同步 meta.json 账本）。不执行任何外部回调。
func (s *Store) recordIntentState(runID string, in *Intent, state string) error {
	now := time.Now().UTC()
	in.UpdatedAt = now
	in.State = state
	_, maxSeq, err := s.latestIntents(runID)
	if err != nil {
		return err
	}
	in.Seq = maxSeq + 1
	// 关键持久化顺序：先把 intent 状态写入 intents.jsonl 并 fsync，再写 tx.json 快照。
	if err := s.appendIntent(runID, *in); err != nil {
		return err
	}
	if err := s.saveTxSnapshot(runID, *in); err != nil {
		return err
	}
	switch state {
	case TxDone, TxFailed, TxEffectUnknown:
		m, err := s.loadMetaUnlocked(runID)
		if err != nil {
			return err
		}
		if in.Seq > m.LastTxSeq {
			m.LastTxSeq = in.Seq
		}
		m.ActionIDs[in.ActionID] = *in
		m.CommandIDs[in.ActionID] = CommandRecord{
			ActionID:      in.ActionID,
			CommandDigest: in.CommandDigest,
			State:         in.State,
			Result:        in.Result,
			Error:         in.Error,
			UpdatedAt:     in.UpdatedAt,
		}
		if state == TxEffectUnknown {
			m.NeedsHuman = true
			note := fmt.Sprintf("action %s outcome unknown; manual recovery required", in.ActionID)
			found := false
			for _, existing := range m.RecoveryNotes {
				if existing == note {
					found = true
					break
				}
			}
			if !found {
				m.RecoveryNotes = append(m.RecoveryNotes, note)
			}
		}
		return s.saveMeta(m)
	}
	return nil
}

// Execute 按固定顺序执行带持久化意图的外部副作用动作：
//  1. 同 ActionID 并发调用通过 s.inflight 占位互斥：后到者等待首个执行完成后重读幂等终态，绝不并发重入 fn。
//  2. 校验 ActionID 与命令内容摘要绑定；重复同 digest 且已 done/effect_observed 直接返回已存结果；
//     若发现已存在未完成（intent_saved/started）或 effect_unknown 记录，置 effect_unknown 并返回 ErrNeedsHuman/ErrEffectUnknown。
//  3. 先持久化 intent_saved 并 fsync，再持久化 started 并 fsync；随后释放 opMu 调用 fn（fn 内可读 Store 不死锁）。
//  4. fn 返回后重新获取 opMu 持久化结果（done/failed）并 fsync，释放锁后再触发 OnCommitted。
func (s *Store) Execute(ctx context.Context, runID string, in Intent, fn func(ctx context.Context) ([]byte, error)) ([]byte, TxStatus, error) {
	if err := s.checkOpen(); err != nil {
		return nil, TxStatus{}, err
	}
	if in.ActionID == "" {
		return nil, TxStatus{}, errors.New("ActionID must not be empty")
	}
	if fn == nil {
		return nil, TxStatus{}, errors.New("fn must not be nil")
	}
	inflightKey := runID + "\x00" + in.ActionID

	// 阶段 0：注册同实例同 ActionID 的 inflight 占位（由 s.mu 保护，不使用 opMu，防与磁盘 IO 死锁）。
	s.mu.Lock()
	for {
		if s.inflight == nil {
			s.inflight = make(map[string]chan struct{})
		}
		if existingCh, busy := s.inflight[inflightKey]; busy {
			s.mu.Unlock()
			// 已有同 ActionID 在本实例执行中：等其结束后重新走幂等读盘，不重复执行 fn。
			select {
			case <-existingCh:
			case <-ctx.Done():
				return nil, TxStatus{}, ctx.Err()
			}
			s.mu.Lock()
			continue
		}
		ch := make(chan struct{})
		s.inflight[inflightKey] = ch
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.inflight, inflightKey)
			close(ch)
			s.mu.Unlock()
		}()
		break
	}

	// 阶段 1：在 opMu 内做幂等判断和 intent_saved -> started 持久化；不在锁内调用 fn 或通知。
	s.opMu.Lock()
	rec, alreadyDone, earlyStatus, earlyErr := s.prepareIntentForExecute(runID, in)
	s.opMu.Unlock()
	if earlyErr != nil || alreadyDone {
		return earlyStatusResult(earlyStatus, earlyErr, alreadyDone)
	}

	// 阶段 2：释放 opMu 后执行外部副作用与 AfterEffect 钩子；即使模拟 crash 直接返回 error，
	// 盘上 intent 仍停留在 started（未确认完成），后续重开会进入 effect_unknown/ErrNeedsHuman。
	result, fnErr := fn(ctx)
	if fnErr == nil {
		if h := s.getHooks(); h.AfterEffect != nil {
			if err := h.AfterEffect(); err != nil {
				return nil, TxStatus{ActionID: rec.ActionID, CommandDigest: rec.CommandDigest, State: TxStarted, NeedsHuman: true}, fmt.Errorf("after effect: %w", err)
			}
		}
	}

	// 阶段 3：重新加 opMu 持久化终态结果，释放锁后再调用 OnCommitted。
	s.opMu.Lock()
	rec.Result = copyBytes(result)
	if fnErr != nil {
		rec.Error = fnErr.Error()
	}
	finalState := TxDone
	if fnErr != nil {
		finalState = TxFailed
	}
	persistErr := s.recordIntentState(runID, &rec, finalState)
	s.opMu.Unlock()
	if persistErr != nil {
		return nil, TxStatus{ActionID: rec.ActionID, CommandDigest: rec.CommandDigest, State: TxEffectUnknown, NeedsHuman: true}, fmt.Errorf("persist result before notify: %w", persistErr)
	}
	st := TxStatus{ActionID: rec.ActionID, CommandDigest: rec.CommandDigest, State: finalState, Result: copyBytes(rec.Result), Error: rec.Error}
	if h := s.getHooks(); h.OnCommitted != nil {
		h.OnCommitted(st) // 不持有 opMu / mu
	}
	if fnErr != nil {
		return nil, st, fnErr
	}
	return copyBytes(rec.Result), st, nil
}

func earlyStatusResult(st TxStatus, err error, alreadyDone bool) ([]byte, TxStatus, error) {
	if alreadyDone {
		return copyBytes(st.Result), st, nil
	}
	return copyBytes(st.Result), st, err
}

// prepareIntentForExecute 在调用方持有 opMu 时执行幂等检查和意图落盘，返回 rec 供锁外 fn 完成后收尾。
func (s *Store) prepareIntentForExecute(runID string, in Intent) (Intent, bool, TxStatus, error) {
	if err := s.ensureRunDirs(runID); err != nil {
		return Intent{}, false, TxStatus{}, err
	}
	cmdDigest := in.CommandDigest
	if len(in.Payload) > 0 || cmdDigest == "" {
		d, err := CommandDigest(in.Payload)
		if err != nil {
			return Intent{}, false, TxStatus{}, err
		}
		cmdDigest = d
	}
	latest, _, err := s.latestIntents(runID)
	if err != nil {
		return Intent{}, false, TxStatus{}, err
	}
	h := s.getHooks()
	if existing, ok := latest[in.ActionID]; ok {
		if existing.CommandDigest != cmdDigest {
			return Intent{}, false, TxStatus{ActionID: in.ActionID, CommandDigest: existing.CommandDigest, State: existing.State}, ErrActionConflict
		}
		switch existing.State {
		case TxDone, TxEffectObserved:
			st := TxStatus{ActionID: existing.ActionID, CommandDigest: existing.CommandDigest, State: existing.State, Result: copyBytes(existing.Result)}
			return existing, true, st, nil
		case TxFailed:
			st := TxStatus{ActionID: existing.ActionID, CommandDigest: existing.CommandDigest, State: existing.State, Error: existing.Error}
			return existing, false, st, fmt.Errorf("%w: %s: %s", ErrTxFailed, st.ActionID, st.Error)
		default: // intent_saved | started | effect_unknown：绝不盲目重发
			rec := existing
			if err := s.recordIntentState(runID, &rec, TxEffectUnknown); err != nil {
				return Intent{}, false, TxStatus{}, err
			}
			st := TxStatus{ActionID: rec.ActionID, CommandDigest: rec.CommandDigest, State: TxEffectUnknown, Result: copyBytes(rec.Result), NeedsHuman: true}
			return Intent{}, false, st, fmt.Errorf("%w: %w (action %s state was %s)", ErrNeedsHuman, ErrEffectUnknown, in.ActionID, existing.State)
		}
	}

	now := time.Now().UTC()
	rec := Intent{
		ActionID:      in.ActionID,
		CommandDigest: cmdDigest,
		StepID:        in.StepID,
		Kind:          in.Kind,
		Payload:       copyBytes(in.Payload),
		CreatedAt:     now,
		UpdatedAt:     now,
		State:         TxIntentSaved,
	}
	// BeforeWriteIntent 在首次触碰 intents.jsonl 前执行，保证失败时磁盘零残留。
	if h.BeforeWriteIntent != nil {
		if err := h.BeforeWriteIntent(); err != nil {
			return Intent{}, false, TxStatus{}, fmt.Errorf("before write intent: %w", err)
		}
	}
	if err := s.recordIntentState(runID, &rec, TxIntentSaved); err != nil {
		return Intent{}, false, TxStatus{}, err
	}
	if h.AfterWriteIntent != nil {
		if err := h.AfterWriteIntent(); err != nil {
			return Intent{}, false, TxStatus{}, fmt.Errorf("after write intent: %w", err)
		}
	}
	if err := s.recordIntentState(runID, &rec, TxStarted); err != nil {
		return Intent{}, false, TxStatus{}, err
	}
	return rec, false, TxStatus{}, nil
}

// LoadIntent 从磁盘 intents.jsonl 读取指定 ActionID 的最新一条状态记录。
func (s *Store) LoadIntent(runID, actionID string) (Intent, error) {
	if err := s.checkOpen(); err != nil {
		return Intent{}, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	latest, _, err := s.latestIntents(runID)
	if err != nil {
		return Intent{}, err
	}
	in, ok := latest[actionID]
	if !ok {
		return Intent{}, fmt.Errorf("intent %s in run %s: %w", actionID, runID, os.ErrNotExist)
	}
	in.Result = copyBytes(in.Result)
	in.Payload = copyBytes(in.Payload)
	return in, nil
}

// LoadIntents 返回 run 内全部 intent 的最新状态（只读）。
func (s *Store) LoadIntents(runID string) (map[string]Intent, error) {
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	latest, _, err := s.latestIntents(runID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Intent, len(latest))
	for id, in := range latest {
		in.Result = copyBytes(in.Result)
		in.Payload = copyBytes(in.Payload)
		out[id] = in
	}
	return out, nil
}

// CompleteRecoveredIntent 把经具名外部事实核验的未决 intent 落为 done（只写审计，绝不调用副作用回调）。
// seq 由 intents.jsonl 最新值递增并同步 tx.json/meta。仅当本次调用真的发生非终态→done 迁移且
// intent 属于外部副作用类（SettlesStepIntentKind）时，才在同一次收敛里把对应中断步骤落为 done
// 并幂等同步 engine-state；重复调用是纯幂等读取。记账类 intent（如 round.rework.intent、
// session.freeze）绝不据其收敛步骤——已 done 的记账 intent 不代表步骤完成。
func (s *Store) CompleteRecoveredIntent(runID, actionID string, result []byte) (Intent, error) {
	in, transitioned, err := s.recordRecoveredIntent(runID, actionID, TxDone, result, "")
	if err != nil {
		return in, err
	}
	if transitioned && SettlesStepIntentKind(in.Kind) {
		if serr := s.SettleRecoveredStep(runID, in.StepID); serr != nil {
			return in, serr
		}
	}
	return in, nil
}

// MarkRecoveredIntentUnknown 把证据不足/重复发送的 intent 落为 effect_unknown 并保留人工恢复提示。
func (s *Store) MarkRecoveredIntentUnknown(runID, actionID, reason string) (Intent, error) {
	in, _, err := s.recordRecoveredIntent(runID, actionID, TxEffectUnknown, nil, reason)
	return in, err
}

func (s *Store) recordRecoveredIntent(runID, actionID, state string, result []byte, reason string) (Intent, bool, error) {
	if err := s.checkOpen(); err != nil {
		return Intent{}, false, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	latest, _, err := s.latestIntents(runID)
	if err != nil {
		return Intent{}, false, err
	}
	in, ok := latest[actionID]
	if !ok {
		return Intent{}, false, fmt.Errorf("intent %s in run %s: %w", actionID, runID, os.ErrNotExist)
	}
	if state == TxDone && (in.State == TxDone || in.State == TxEffectObserved) {
		return in, false, nil
	}
	if state == TxDone && in.State == TxFailed {
		return Intent{}, false, fmt.Errorf("%w: cannot complete failed intent %s", ErrActionConflict, actionID)
	}
	transitioned := true
	in.Result = copyBytes(result)
	in.Error = reason
	if state == TxDone {
		// provenance：该 done 由恢复对账写入，区别于正常 Execute 完成；
		// 已落 done 但收敛步骤前崩溃时，只有带此标记的副作用 intent 允许重试收敛。
		in.Recovered = true
	}
	if err := s.recordIntentState(runID, &in, state); err != nil {
		return Intent{}, false, err
	}
	if state == TxDone {
		m, err := s.loadMetaUnlocked(runID)
		if err != nil {
			return Intent{}, false, err
		}
		note := fmt.Sprintf("action %s outcome unknown; manual recovery required", actionID)
		filtered := m.RecoveryNotes[:0]
		for _, existing := range m.RecoveryNotes {
			if existing != note {
				filtered = append(filtered, existing)
			}
		}
		if len(filtered) != len(m.RecoveryNotes) {
			m.RecoveryNotes = filtered
			if err := s.saveMeta(m); err != nil {
				return Intent{}, false, err
			}
		}
	}
	return in, transitioned, nil
}

// SettlesStepIntentKind 只有真实外部副作用类 intent 才允许收敛步骤；
// 副作用 intent 的 Kind 契约是 "git.merge" 或 "tool.<操作>" 前缀。
// 记账类（意图登记/冻结）已 done 不代表步骤完成，绝不据其把中断步骤伪造成 done。
func SettlesStepIntentKind(kind string) bool {
	return kind == "git.merge" || strings.HasPrefix(kind, "tool.")
}

// RepairRecoveredMetaLedger 按权威 intents/tx 账本补修 meta：同步 ActionIDs/CommandIDs/LastTxSeq，
// 并移除已终态 action 的 unknown 恢复提示。仅供恢复自愈路径（Reconcile 重试/Scan）在崩溃窗口后调用；
// 不触碰步骤/run 级收敛（那是 SettleRecoveredStep 的职责），也不改 NeedsHuman 判定。
func (s *Store) RepairRecoveredMetaLedger(runID string) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	latest, _, err := s.latestIntents(runID)
	if err != nil {
		return err
	}
	m, err := s.loadMetaUnlocked(runID)
	if err != nil {
		return err
	}
	changed := false
	for id, in := range latest {
		if cur, ok := m.ActionIDs[id]; !ok || cur.State != in.State || cur.Seq != in.Seq ||
			cur.Recovered != in.Recovered || !bytes.Equal(cur.Result, in.Result) || cur.Error != in.Error {
			cp := in
			cp.Result = copyBytes(in.Result)
			cp.Payload = copyBytes(in.Payload)
			m.ActionIDs[id] = cp
			changed = true
		}
		wantCmd := CommandRecord{
			ActionID: in.ActionID, CommandDigest: in.CommandDigest, State: in.State,
			Result: in.Result, Error: in.Error, UpdatedAt: in.UpdatedAt,
		}
		if cur, ok := m.CommandIDs[id]; !ok || cur.State != wantCmd.State ||
			!bytes.Equal(cur.Result, wantCmd.Result) || cur.Error != wantCmd.Error {
			m.CommandIDs[id] = wantCmd
			changed = true
		}
		if in.Seq > m.LastTxSeq {
			m.LastTxSeq = in.Seq
			changed = true
		}
		if in.State == TxDone || in.State == TxEffectObserved {
			note := fmt.Sprintf("action %s outcome unknown; manual recovery required", id)
			filtered := m.RecoveryNotes[:0]
			for _, existing := range m.RecoveryNotes {
				if existing != note {
					filtered = append(filtered, existing)
				}
			}
			if len(filtered) != len(m.RecoveryNotes) {
				m.RecoveryNotes = filtered
				changed = true
			}
		}
	}
	// I8：intents.jsonl 已落盘、tx.json 快照写入前崩溃的窗口——按最大 Seq 的最新 intent 幂等重建 tx.json。
	txChanged, err := s.repairTxSnapshotLocked(runID, latest)
	if err != nil {
		return err
	}
	changed = changed || txChanged
	if !changed {
		return nil
	}
	return s.saveMeta(m)
}

func (s *Store) repairTxSnapshotLocked(runID string, latest map[string]Intent) (bool, error) {
	var newest Intent
	found := false
	for _, in := range latest {
		if !found || in.Seq > newest.Seq {
			newest = in
			found = true
		}
	}
	if !found {
		return false, nil
	}
	p := filepath.Join(s.RunDir(runID), "tx.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			// 从未写过 tx.json 的历史 run 不凭空创建快照。
			return false, nil
		}
		return false, err
	}
	var snap Intent
	if json.Unmarshal(raw, &snap) == nil && snap.ActionID == newest.ActionID &&
		snap.State == newest.State && snap.Seq == newest.Seq && snap.Recovered == newest.Recovered &&
		bytes.Equal(snap.Result, newest.Result) {
		return false, nil
	}
	if err := s.saveTxSnapshot(runID, newest); err != nil {
		return false, err
	}
	return true, nil
}

// SettleRecoveredStep 把对应 interrupted/running 步骤收敛为 done：仅当该步骤关联的全部 intent
// 均已终态（绝不让 cancelling 步骤被一个完成 intent 覆盖取消语义），并从 meta 的 InterruptedSteps
// 移除。run 级 NeedsHuman/idle 收敛与 changed 无关、可重入；随后按权威 meta 幂等对齐 engine-state。
// 人工设置的 needs-human、journal 损坏或其它未决原因绝不代清。
func (s *Store) SettleRecoveredStep(runID, stepID string) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	latest, _, err := s.latestIntents(runID)
	if err != nil {
		return err
	}
	m, err := s.loadMetaUnlocked(runID)
	if err != nil {
		return err
	}
	stepIntentsSettled := true
	if stepID != "" {
		for _, rec := range latest {
			if rec.StepID != stepID {
				continue
			}
			switch rec.State {
			case TxDone, TxFailed, TxEffectObserved:
			default:
				stepIntentsSettled = false
			}
		}
	}
	changed := false
	if stepID != "" && stepIntentsSettled {
		if state, ok := m.StepStates[stepID]; ok &&
			(state == "running" || state == "interrupted") {
			m.StepStates[stepID] = "done"
			changed = true
		}
		filtered := m.InterruptedSteps[:0]
		for _, id := range m.InterruptedSteps {
			if id == stepID {
				changed = true
				continue
			}
			filtered = append(filtered, id)
		}
		m.InterruptedSteps = filtered
	}
	allIntentsSettled := true
	for _, rec := range latest {
		switch rec.State {
		case TxDone, TxFailed, TxEffectObserved:
		default:
			allIntentsSettled = false
		}
	}
	noActiveSteps := true
	for _, state := range m.StepStates {
		if state == "running" || state == "cancelling" || state == "interrupted" {
			noActiveSteps = false
		}
	}
	clearRun := (m.State == "running" || m.State == "interrupted") &&
		allIntentsSettled && noActiveSteps && len(m.InterruptedSteps) == 0 &&
		!m.JournalCorrupt && !m.AuditIncomplete
	if clearRun {
		m.NeedsHuman = false
		m.State = "idle"
	}
	if changed || clearRun {
		if err := s.saveMeta(m); err != nil {
			return err
		}
	}
	return s.syncRecoveredEngineState(runID, m)
}

// syncRecoveredEngineState 把 engine-state.json 幂等对齐到权威 meta：目标步骤按 meta 状态映射、
// run 级 state/needsHuman/reason 直接取 meta。meta 已收敛而 engine-state 同步前崩溃时，
// 后续 Settle/对账重试也会经此自愈，不会永久分叉。
func (s *Store) syncRecoveredEngineState(runID string, m Meta) error {
	p := filepath.Join(s.RunDir(runID), "engine-state.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return fmt.Errorf("decode engine-state for recovery settle: %w", err)
	}
	runMap, _ := doc["run"].(map[string]any)
	if runMap == nil {
		return errors.New("engine-state has no run object")
	}
	if steps, ok := runMap["steps"].(map[string]any); ok {
		for stepID, metaState := range m.StepStates {
			stepMap, exists := steps[stepID].(map[string]any)
			if !exists {
				continue
			}
			switch metaState {
			case "done":
				stepMap["Status"] = "done"
				delete(stepMap, "reason")
				delete(stepMap, "err")
				delete(stepMap, "errKind")
			case "queued":
				stepMap["Status"] = "queued"
			case "interrupted":
				stepMap["Status"] = "interrupted"
			case "running":
				stepMap["Status"] = "running"
			case "cancelling":
				stepMap["Status"] = "cancelling"
			case "cancelled":
				stepMap["Status"] = "cancelled"
			case "failed":
				stepMap["Status"] = "failed"
			case "needs-human":
				stepMap["Status"] = "needs-human"
			case "abandoned":
				stepMap["Status"] = "abandoned"
			}
		}
	}
	runMap["needsHuman"] = m.NeedsHuman
	switch m.State {
	case "idle", "running", "interrupted", "created", "completed", "finished", "needs-human":
		runMap["state"] = m.State
	}
	if !m.NeedsHuman {
		runMap["reason"] = ""
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	h := s.getHooks()
	return s.atomicWriteFile(p, append(out, '\n'), 0o600, h.BeforeRename, h.AfterRename)
}
