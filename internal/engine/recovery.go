package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// ErrColdStartRefused 表示冷启动前提不成立（非 session-expired、跨 cwd、规则或入口版本不符）。
var ErrColdStartRefused = errors.New("cold start refused")

// RecoveryCallbacks 记录外部模型与副作用回调；恢复流程绝不调用它们。
type RecoveryCallbacks struct {
	OnModel         func()
	OnExternalWrite func()
}

// RecoveryScan 是启动扫描结果：扫描本身绝不产生模型调用或自动推进。
type RecoveryScan struct {
	Runs            []store.RecoveryRun `json:"runs"`
	InterruptedRuns int                 `json:"interruptedRuns"`
	ModelCalls      int                 `json:"modelCalls"`
}

// ReconcileEvidence 是针对具名 ActionID/IntentID 的取证材料；缺证据时绝不重发副作用。
type ReconcileEvidence struct {
	ActionID          string
	IntentID          string
	ObservedDone      bool
	EventWritten      bool
	Result            []byte
	ResultDigest      string
	MergeRepo         string
	MergeCommitOID    string
	ExpectedTree      string
	ExpectedParentOID string
}

// ReconcileResult 记录一次按证据对账后的持久结果。
type ReconcileResult struct {
	ActionID    string
	State       string
	Status      string
	NeedsHuman  bool
	Reconciled  bool
	AlreadyDone bool
	Replayed    bool
	Result      []byte
}

// StepResumeOption 是提供给用户显式选择的中断步骤处置项；永不自动执行。
type StepResumeOption struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Label       string `json:"label"`
	HonestNote  string `json:"honestNote"`
	AutoRestart bool   `json:"autoRestart"`
}

// StepResumeDecision 是用户显式选择恢复动作后生成的执行提议（未执行任何模型调用）。
type StepResumeDecision struct {
	Accepted    bool
	Action      string
	Step        StepSpec
	Explanation string
}

// ColdStartRequest 请求判断一次失败是否允许生成冷启动提议。
type ColdStartRequest struct {
	RunID             string
	StepID            string
	ErrKind           agent.ErrKind
	Cwd               string
	Entry             string
	EntryVersion      string
	FrozenRulesDigest string
	BackendSessionID  string
	Prompt            string
}

// ColdStartProposal 是冷启动提议：ColdStarted=true 时不携带旧后端 session 上下文。
type ColdStartProposal struct {
	ColdStarted      bool   `json:"coldStarted"`
	Origin           string `json:"origin"`
	Kind             string `json:"kind"`
	BackendSessionID string `json:"backendSessionId"`
	PriorSessionID   string `json:"priorSessionId,omitempty"`
	Cwd              string `json:"cwd"`
	RulesDigest      string `json:"rulesDigest"`
	Prompt           string `json:"prompt"`
}

// LocationRecoveryRequest 是用户显式提供原位置与迁移新位置的恢复请求。
type LocationRecoveryRequest struct {
	RunID          string
	OriginPath     string
	RecoverySource string
	NewPath        string
	ExpectedOID    string
	ExpectedTree   string
	Files          []string
	Confirmed      bool
}

// RecoveryService 负责启动扫描、具名事务对账、显式步骤恢复/冷启提议与迁移位置核验。
type RecoveryService struct {
	mu        sync.Mutex
	root      string
	callbacks RecoveryCallbacks
}

// NewRecoveryService 打开数据根目录上的恢复服务；callbacks 仅用于断言恢复流程从不触发外部调用。
func NewRecoveryService(root string, callbacks RecoveryCallbacks) (*RecoveryService, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("RecoveryService 数据根目录不能为空")
	}
	st, err := store.Open(root)
	if err != nil {
		return nil, fmt.Errorf("open store for recovery service: %w", err)
	}
	defer st.Close()
	return &RecoveryService{root: root, callbacks: callbacks}, nil
}

// Close 关闭恢复服务（每次操作均即时落盘关闭 store，无悬挂句柄）。
func (s *RecoveryService) Close() error { return nil }

// ScanRecovery 调用真实 store.ScanUnfinished，把 running run/step 持久化为 interrupted，不触发模型。
func (s *RecoveryService) ScanRecovery() (RecoveryScan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := store.Open(s.root)
	if err != nil {
		return RecoveryScan{}, err
	}
	defer st.Close()
	if _, err := st.ScanUnfinished(); err != nil {
		return RecoveryScan{}, fmt.Errorf("store ScanUnfinished: %w", err)
	}
	// 持久化 engine-state.json 的 run/step 同步标 interrupted（不触碰 cancelled/done/failed）。
	runsDir := filepath.Join(s.root, "runs")
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		return RecoveryScan{}, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// 兜底：即使 meta.State 不是 running（例如此前标过其它状态但残留 step=running），也强制标 interrupted。
		if m, merr := st.LoadMeta(e.Name()); merr == nil {
			changedMeta := false
			for stepID, stState := range m.StepStates {
				if stState == "running" {
					m.StepStates[stepID] = "interrupted"
					changedMeta = true
				}
			}
			if len(m.InterruptedSteps) > 0 {
				for _, id := range m.InterruptedSteps {
					if m.StepStates[id] == "running" {
						m.StepStates[id] = "interrupted"
						changedMeta = true
					}
				}
			}
			if changedMeta {
				m.NeedsHuman = true
				if m.State == "running" {
					m.State = "interrupted"
				}
				if err := writeJSONAtomic(filepath.Join(st.RunDir(e.Name()), "meta.json"), m); err != nil {
					return RecoveryScan{}, fmt.Errorf("persist interrupted step states for run %s: %w", e.Name(), err)
				}
			}
		}
		p := filepath.Join(st.RunDir(e.Name()), "engine-state.json")
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			continue
		}
		var doc struct {
			Run *RunState `json:"run"`
		}
		if json.Unmarshal(b, &doc) != nil || doc.Run == nil {
			continue
		}
		changed := false
		for _, step := range doc.Run.Steps {
			if step.Status == StepRunning || step.Status == StepCancelling {
				step.Status = StepInterrupted
				doc.Run.NeedsHuman = true
				changed = true
			}
		}
		if changed {
			if doc.Run.State == "running" {
				doc.Run.State = "interrupted"
			}
			if err := writeJSONAtomic(p, doc); err != nil {
				return RecoveryScan{}, fmt.Errorf("persist interrupted engine-state for run %s: %w", e.Name(), err)
			}
		}
	}
	// 再次调用 ScanUnfinished 保证 meta 与同步后的状态一致且幂等。
	finalRuns, err := st.ScanUnfinished()
	if err != nil {
		return RecoveryScan{}, err
	}
	// 扫描绝不调用 s.callbacks.OnModel，模型调用计数恒为 0。
	return RecoveryScan{Runs: finalRuns, InterruptedRuns: len(finalRuns), ModelCalls: 0}, nil
}

// Reconcile 只按具名 ActionID/IntentID 取证补记结果；证据不足保持 unknown 且 NeedsHuman。
func (s *RecoveryService) Reconcile(originalRunID string, evidence ReconcileEvidence) (ReconcileResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	actionID := firstNonEmpty(evidence.ActionID, evidence.IntentID)
	if actionID == "" {
		return ReconcileResult{}, errors.New("Reconcile 必须指定具名 ActionID/IntentID，不能笼统重放 run")
	}
	st, err := store.Open(s.root)
	if err != nil {
		return ReconcileResult{}, err
	}
	defer st.Close()

	in, err := st.LoadIntent(originalRunID, actionID)
	if err != nil {
		return ReconcileResult{}, fmt.Errorf("load intent %s for run %s: %w", actionID, originalRunID, err)
	}
	out := ReconcileResult{ActionID: actionID, State: in.State, Status: in.State}
	if in.State == store.TxDone || in.State == store.TxEffectObserved {
		out.AlreadyDone = true
		out.Status = "already-done"
		out.Result = append([]byte(nil), in.Result...)
		return out, nil
	}
	if in.State == store.TxFailed {
		out.Status = "failed"
		return out, nil
	}

	// 只处理仍处于 started / intent_saved / effect_unknown 的具名事务。
	needsHuman := in.State == store.TxEffectUnknown || in.Kind == "git.merge" || strings.Contains(in.Kind, "write")
	alreadyAudited := hasReconcileAudit(st, originalRunID, actionID)

	// 1) git.merge：仅当真实 Git 仓库的 HEAD 提交具有预期 parent/tree 才认定已合并，绝不再次 merge。
	if strings.Contains(in.Kind, "merge") || evidence.MergeRepo != "" {
		if verifiedMergeByGit(evidence) {
			if !alreadyAudited {
				data := mustJSON(map[string]any{
					"actionId": actionID, "commitOID": evidence.MergeCommitOID,
					"tree": evidence.ExpectedTree, "parent": evidence.ExpectedParentOID,
				})
				if _, err := st.AppendEvent(originalRunID, store.EventRecord{
					Kind: "reconcile.merge", StepID: in.StepID, Body: "verified existing merge commit by OID/parent/tree; no replay", Data: data,
				}); err != nil {
					return ReconcileResult{}, fmt.Errorf("append merge reconcile audit: %w", err)
				}
			}
			out.Reconciled = true
			out.Status = "reconciled"
			out.Result = append([]byte(nil), evidence.Result...)
			return out, nil
		}
		return s.markIntentUnknown(st, originalRunID, in, actionID, needsHuman, out)
	}

	// 2) 副作用已执行且结果事件已写入，只缺应答落盘：提供对应事件证据或已持久化事件核验则补记，不重发。
	if evidence.ObservedDone && (evidence.EventWritten || journalHasActionResult(st, originalRunID, actionID)) {
		res := evidence.Result
		if len(res) == 0 {
			res = []byte("event-observed")
		}
		backfilled, err := backfillIntentDone(st, originalRunID, in, actionID, res)
		if err != nil {
			return ReconcileResult{}, err
		}
		out.State = backfilled
		out.Status = "reconciled"
		out.Reconciled = true
		out.Result = res
		return out, nil
	}

	// 3) 证据不足 / 重复发送未知：保持 effect_unknown + NeedsHuman，不触发外部回调。
	return s.markIntentUnknown(st, originalRunID, in, actionID, true, out)
}

func (s *RecoveryService) markIntentUnknown(st *store.Store, runID string, in store.Intent, actionID string, needsHuman bool, out ReconcileResult) (ReconcileResult, error) {
	// store.Execute 在重复提交未完成 intent 时会持久化 TxEffectUnknown + NeedsHuman；
	// 但绝不在 Execute 中重传外部 fn —— 这里用与命令 digest 相同的 fn 是违反禁令的，
	// 因此直接通过一次带钩子的状态固化不可行；改为通过追加审计事件 + 直接更新 meta 账本实现。
	m, err := st.LoadMeta(runID)
	if err != nil {
		return ReconcileResult{}, err
	}
	rec := m.ActionIDs[actionID]
	rec.ActionID = in.ActionID
	rec.CommandDigest = in.CommandDigest
	rec.StepID = in.StepID
	rec.Kind = in.Kind
	rec.Payload = in.Payload
	rec.State = store.TxEffectUnknown
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = in.CreatedAt
	}
	rec.UpdatedAt = nowUTC()
	m.ActionIDs[actionID] = rec
	m.CommandIDs[actionID] = store.CommandRecord{
		ActionID: actionID, CommandDigest: in.CommandDigest, State: store.TxEffectUnknown,
		Error: "effect outcome unknown; awaiting named evidence", UpdatedAt: rec.UpdatedAt,
	}
	if needsHuman {
		m.NeedsHuman = true
	}
	// intents.jsonl 追加一条 effect_unknown 记录，保证 LoadIntent 读到最新状态一致。
	b, err := json.Marshal(rec)
	if err != nil {
		return ReconcileResult{}, err
	}
	if err := appendLineDurable(filepath.Join(st.RunDir(runID), "intents.jsonl"), append(b, '\n')); err != nil {
		return ReconcileResult{}, fmt.Errorf("append effect_unknown intent record: %w", err)
	}
	if err := writeJSONAtomic(filepath.Join(st.RunDir(runID), "meta.json"), m); err != nil {
		return ReconcileResult{}, fmt.Errorf("persist effect_unknown meta: %w", err)
	}
	out.State = store.TxEffectUnknown
	out.Status = "unknown"
	out.NeedsHuman = needsHuman
	return out, nil
}

func backfillIntentDone(st *store.Store, runID string, in store.Intent, actionID string, result []byte) (string, error) {
	m, err := st.LoadMeta(runID)
	if err != nil {
		return "", err
	}
	rec := in
	rec.State = store.TxDone
	rec.Result = result
	rec.Error = ""
	m.ActionIDs[actionID] = rec
	m.CommandIDs[actionID] = store.CommandRecord{
		ActionID: actionID, CommandDigest: in.CommandDigest, State: store.TxDone, Result: result, UpdatedAt: nowUTC(),
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	if err := appendLineDurable(filepath.Join(st.RunDir(runID), "intents.jsonl"), append(b, '\n')); err != nil {
		return "", err
	}
	if err := writeJSONAtomic(filepath.Join(st.RunDir(runID), "meta.json"), m); err != nil {
		return "", err
	}
	return store.TxDone, nil
}

func appendLineDurable(path string, line []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func hasReconcileAudit(st *store.Store, runID, actionID string) bool {
	jst, err := st.ReadEvents(runID)
	if err != nil {
		return false
	}
	for _, ev := range jst.Records {
		if strings.HasPrefix(ev.Kind, "reconcile.") && (strings.Contains(string(ev.Data), actionID) || strings.Contains(ev.Body, actionID)) {
			return true
		}
	}
	return false
}

func journalHasActionResult(st *store.Store, runID, actionID string) bool {
	jst, err := st.ReadEvents(runID)
	if err != nil {
		return false
	}
	for _, ev := range jst.Records {
		if strings.Contains(string(ev.Data), actionID) || strings.Contains(ev.Body, actionID) {
			return true
		}
	}
	return false
}

func verifiedMergeByGit(ev ReconcileEvidence) bool {
	if ev.MergeRepo == "" || ev.MergeCommitOID == "" {
		return false
	}
	head := strings.TrimSpace(runGitOut(ev.MergeRepo, "rev-parse", "HEAD"))
	if head != ev.MergeCommitOID {
		return false
	}
	if ev.ExpectedTree != "" {
		tree := strings.TrimSpace(runGitOut(ev.MergeRepo, "rev-parse", "HEAD^{tree}"))
		if tree != ev.ExpectedTree {
			return false
		}
	}
	if ev.ExpectedParentOID != "" {
		parents := strings.Fields(runGitOut(ev.MergeRepo, "rev-list", "--parents", "-n", "1", "HEAD"))
		found := false
		for _, p := range parents[1:] {
			if p == ev.ExpectedParentOID {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func runGitOut(dir string, args ...string) string {
	cmd := exec.CommandContext(context.Background(), "git", append([]string{
		"-C", dir, "-c", "core.hooksPath=" + filepath.Join(dir, ".coagents-no-hooks"),
		"-c", "gc.auto=0", "--literal-pathspecs",
	}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// StepRecoveryOptions 按真实入口能力与步骤状态给出显式恢复项，绝不提供自动重启。
func (s *RecoveryService) StepRecoveryOptions(runID, stepID string, caps agent.Caps) ([]StepResumeOption, error) {
	_, cancelled, err := s.findPersistedStep(runID, stepID)
	if err != nil {
		return nil, err
	}
	if cancelled {
		return []StepResumeOption{
			{ID: "explicit-rerun", Kind: "rerun", Label: "显式重新执行（新步骤/新会话，不自动重启）", HonestNote: "该步骤此前已被取消；取消不会自动失效，只有用户显式重跑才会创建新执行"},
			{ID: "cold-rerun", Kind: "cold-rerun", Label: "冷启重做（不保留已取消上下文）", HonestNote: "以同一冻结规则启动新后端会话；旧已取消 session 上下文不保证带入"},
		}, nil
	}
	if caps.Resume {
		return []StepResumeOption{
			{ID: "resume-original", Kind: "resume", Label: "恢复原会话（显式）", HonestNote: "由用户显式触发恢复原后端 session；不自动重启中断步骤"},
			{ID: "cold-rerun", Kind: "cold-rerun", Label: "冷启重做（新会话上下文，不伪称续跑）", HonestNote: "使用同一冻结规则新建后端会话并注入 handoff，不携带旧后端上下文"},
			{ID: "new-run", Kind: "new", Label: "新建运行", HonestNote: "新建独立 run 与后端会话"},
		}, nil
	}
	return []StepResumeOption{
		{ID: "cold-rerun", Kind: "cold-rerun", Label: "冷启重做（新会话上下文，不伪称续跑）", HonestNote: "入口 Caps.Resume=false，无法恢复原会话上下文；只能以同一冻结规则冷启动新会话"},
		{ID: "new-run", Kind: "new", Label: "新建会话/新建运行", HonestNote: "不携带旧会话上下文；原中断现场保留供审计核对"},
	}, nil
}

func (s *RecoveryService) findPersistedStep(runID, stepID string) (Step, bool, error) {
	b, err := os.ReadFile(filepath.Join(s.root, "runs", runID, "engine-state.json"))
	if err != nil {
		return Step{}, false, fmt.Errorf("read persisted engine-state for run %s: %w", runID, err)
	}
	var doc struct {
		Run *RunState `json:"run"`
	}
	if err := json.Unmarshal(b, &doc); err != nil || doc.Run == nil {
		return Step{}, false, fmt.Errorf("decode engine-state for run %s: %w", runID, err)
	}
	step, ok := doc.Run.Steps[stepID]
	if !ok || step == nil {
		return Step{}, false, fmt.Errorf("run %s has no step %s", runID, stepID)
	}
	cancelled := step.Status == StepCancelled || step.Status == "cancelled"
	return *step, cancelled, nil
}

// ChooseStepRecovery 执行用户显式选择的 resume 或 cold-rerun/new-session 处置提议。
func (s *RecoveryService) ChooseStepRecovery(runID, stepID, choice string, caps agent.Caps) (StepResumeDecision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	step, cancelled, err := s.findPersistedStep(runID, stepID)
	if err != nil {
		return StepResumeDecision{}, err
	}
	switch choice {
	case "resume":
		if cancelled || !caps.Resume {
			return StepResumeDecision{}, errors.New("已取消步骤或入口不支持 Resume（Caps.Resume=false），拒绝冒充恢复原会话上下文；请选择冷启重做或新建")
		}
		spec := step.StepSpec
		spec.Kind = StepKindResume
		spec.Origin = "resume"
		spec.ColdStarted = false
		return StepResumeDecision{Accepted: true, Action: "resume", Step: spec, Explanation: "用户显式选择恢复原后端 session；未自动重启"}, nil
	case "cold-rerun", "rerun":
		spec := step.StepSpec
		spec.ID = stepID + "-rerun"
		spec.Kind = StepKindColdStart
		spec.Origin = "cold-start"
		spec.ColdStarted = true
		spec.BackendSessionID = ""
		spec.PriorSessionID = step.BackendSessionID
		spec.Prompt = "【冷启重做：新会话上下文，不冒充原会话续跑】\n" + step.Prompt
		return StepResumeDecision{Accepted: true, Action: choice, Step: spec, Explanation: "用户显式选择冷启重做，新后端会话不含旧上下文"}, nil
	case "new", "new-run":
		spec := step.StepSpec
		spec.ID = stepID + "-new"
		spec.Kind = StepKindContinue
		spec.Origin = "new"
		spec.ColdStarted = false
		spec.BackendSessionID = ""
		return StepResumeDecision{Accepted: true, Action: "new-run", Step: spec, Explanation: "用户显式选择新建运行，不含旧会话上下文"}, nil
	default:
		return StepResumeDecision{}, fmt.Errorf("未知的显式恢复选择 %q", choice)
	}
}

// EvaluateColdStart 只在明确 session-expired 且冻结规则/cwd/入口版本一致时返回 ColdStarted 提议。
func (s *RecoveryService) EvaluateColdStart(req ColdStartRequest) (ColdStartProposal, error) {
	st, err := store.Open(s.root)
	if err != nil {
		return ColdStartProposal{}, err
	}
	defer st.Close()
	m, err := st.LoadMeta(req.RunID)
	if err != nil {
		return ColdStartProposal{}, fmt.Errorf("load run meta for cold start check: %w", err)
	}
	if req.ErrKind != agent.ErrSessionExpired {
		return ColdStartProposal{}, fmt.Errorf("%w: 仅入口明确识别 session-expired 才允许冷启动，实际 ErrKind=%q", ErrColdStartRefused, req.ErrKind)
	}
	wantDigest := m.RulesDigest
	if wantDigest == "" {
		// 兼容引擎持久化会话快照中的 digest
		if len(m.FrozenRulesJSON) > 0 {
			wantDigest = store.DigestBytes(m.FrozenRulesJSON)
		}
	}
	if req.FrozenRulesDigest == "" || req.FrozenRulesDigest != wantDigest {
		return ColdStartProposal{}, fmt.Errorf("%w: 冻结规则 digest 不一致（got=%s want=%s）", ErrColdStartRefused, req.FrozenRulesDigest, wantDigest)
	}
	frozenCwd := m.Cwd
	if loc, lerr := st.LoadRecoveryLocation(req.RunID); lerr == nil && loc.NewPath != "" {
		// 位置核验迁移后新 cwd 以恢复位置证据为准，仍要求请求 cwd 精确匹配。
		frozenCwd = loc.NewPath
	}
	if frozenCwd == "" || !sameDirPath(req.Cwd, frozenCwd) {
		return ColdStartProposal{}, fmt.Errorf("%w: 请求 cwd %q 与原冻结 cwd %q 不一致，跨 cwd 绝不冷启动", ErrColdStartRefused, req.Cwd, frozenCwd)
	}
	// 若提供 StepID 对应入口版本快照，核对 entry 与 entryVersion 未漂移。
	if req.StepID != "" {
		if e, v, ok := loadStepEntryRecord(s.root, req.RunID, req.StepID); ok {
			if req.Entry != "" && e != "" && req.Entry != e {
				return ColdStartProposal{}, fmt.Errorf("%w: 入口 %s 与冻结入口 %s 不一致", ErrColdStartRefused, req.Entry, e)
			}
			if req.EntryVersion != "" && v != "" && req.EntryVersion != v {
				return ColdStartProposal{}, fmt.Errorf("%w: 入口版本 %s 与冻结入口版本 %s 不一致", ErrColdStartRefused, req.EntryVersion, v)
			}
		}
	}
	return ColdStartProposal{
		ColdStarted: true, Origin: "cold-start", Kind: StepKindColdStart,
		BackendSessionID: "", PriorSessionID: req.BackendSessionID,
		Cwd: req.Cwd, RulesDigest: wantDigest,
		Prompt: "【ColdStarted：原后端会话已明确失效，本提议为同冻结规则新建会话，不含旧会话上下文】\n" + req.Prompt,
	}, nil
}

func loadStepEntryRecord(root, runID, stepID string) (string, string, bool) {
	b, err := os.ReadFile(filepath.Join(root, "runs", runID, "step-entries.json"))
	if err != nil {
		return "", "", false
	}
	m := map[string]map[string]string{}
	if json.Unmarshal(b, &m) != nil {
		return "", "", false
	}
	rec, ok := m[stepID]
	if !ok {
		return "", "", false
	}
	return rec["entry"], rec["entryVersion"], true
}

// RecoverLocation 核验原位置保全、新位置文件字节/Git OID 与占用冲突后持久化 RecoveryLocation。
func (s *RecoveryService) RecoverLocation(ctx context.Context, req LocationRecoveryRequest) (store.RecoveryLocation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return store.RecoveryLocation{}, err
	}
	if !req.Confirmed {
		return store.RecoveryLocation{}, errors.New("恢复位置必须由用户显式确认（Confirmed=true）")
	}
	st, err := store.Open(s.root)
	if err != nil {
		return store.RecoveryLocation{}, err
	}
	defer st.Close()

	m, err := st.LoadMeta(req.RunID)
	if err != nil {
		return store.RecoveryLocation{}, fmt.Errorf("load meta for run %s: %w", req.RunID, err)
	}
	originPath := firstNonEmpty(req.OriginPath, m.Dir, m.Cwd)
	if originPath == "" || req.NewPath == "" {
		return store.RecoveryLocation{}, errors.New("OriginPath 与 NewPath 均不能为空")
	}

	// 1) 读取可验证的原快照（若损坏/丢失则走独立 RecoverySource 备份核验）。
	snap, snapErr := st.LoadSessionSnapshot(req.RunID)
	originReadable := isReadableDir(originPath)

	var backupFiles map[string][]byte
	var backupManifest store.RecoveryBackupManifest
	if req.RecoverySource != "" {
		bkDir := req.RecoverySource
		// 兼容 meta.RecoverySource 保存的是 manifest 路径或目录名的情况。
		if strings.HasSuffix(bkDir, "manifest.json") {
			bkDir = filepath.Dir(bkDir)
		} else if info, err := os.Stat(bkDir); err != nil || !info.IsDir() {
			cand := filepath.Join(st.RunDir(req.RunID), "recovery-backups", bkDir)
			if info, err := os.Stat(cand); err == nil && info.IsDir() {
				bkDir = cand
			}
		}
		bk, bodies, berr := store.ReadRecoveryBackup(bkDir)
		if berr != nil {
			return store.RecoveryLocation{}, fmt.Errorf("RecoverySource 备份不可验证，拒绝恢复: %w", berr)
		}
		// 校验备份中的冻结规则与持久化 meta 原规则一致，拒绝拿别人的规则充当原规则。
		if !bytes.Equal(bodies[bk.Manifest.RulesFile], m.FrozenRulesJSON) {
			return store.RecoveryLocation{}, errors.New("RecoverySource 中的 frozen-rules 与原会话冻结规则不一致，拒绝恢复")
		}
		backupFiles = bodies
		backupManifest = bk.Manifest
	}

	if !originReadable && snapErr != nil && backupFiles == nil {
		return store.RecoveryLocation{}, fmt.Errorf("原位置 %q 不可读且持久化快照损坏/缺失（%v），无有效已保存备份可保全原规则与未提交文件，拒绝提供迁移恢复", originPath, snapErr)
	}

	// 2) 汇总必须在新位置精确存在的相对文件字节：优先用快照/独立备份的原字节，不从脏新目录猜内容。
	expectedBodies := map[string][]byte{}
	if snapErr == nil {
		for _, sf := range snap.SessionFiles {
			expectedBodies[filepath.ToSlash(filepath.Clean(filepath.FromSlash(sf.Path)))] = append([]byte(nil), sf.Body...)
		}
	}
	// 快照中无完整 SessionFiles 但原目录仍可读时，可按原目录读取请求列出的文件保全。
	if originReadable {
		for _, rel := range req.Files {
			relClean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
			if _, ok := expectedBodies[relClean]; !ok {
				b, rerr := os.ReadFile(filepath.Join(originPath, filepath.FromSlash(relClean)))
				if rerr != nil {
					return store.RecoveryLocation{}, fmt.Errorf("读取原位置未提交文件 %s 失败: %w", rel, rerr)
				}
				expectedBodies[relClean] = b
			}
		}
	}
	// 独立有效备份补足快照损坏时缺失的 SessionFiles 字节。
	for rel, body := range backupFiles {
		if rel == backupManifest.RulesFile {
			continue
		}
		if _, ok := expectedBodies[rel]; !ok {
			expectedBodies[rel] = append([]byte(nil), body...)
		}
	}

	// 3) 新位置占用检查：非自身活跃 run 正占用该 NewPath，拒绝假迁移/双写者。
	entries, err := os.ReadDir(filepath.Join(s.root, "runs"))
	if err != nil {
		return store.RecoveryLocation{}, err
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == req.RunID {
			continue
		}
		om, err := st.LoadMeta(e.Name())
		if err != nil {
			continue
		}
		occupiedPath := firstNonEmpty(om.Cwd, om.Dir)
		if occupiedPath != "" && sameDirPath(occupiedPath, req.NewPath) {
			if om.State == "running" || om.State == "created" {
				return store.RecoveryLocation{}, fmt.Errorf("新位置 %s 正被其它活跃 run %s（state=%s）占用，拒绝迁移", req.NewPath, e.Name(), om.State)
			}
			// 即使非 running，只要该 run 仍有未释放 tombstone 指向同目录也拒绝。
			if len(om.Tombstones) > 0 {
				return store.RecoveryLocation{}, fmt.Errorf("新位置 %s 关联未释放 tombstone（run %s），拒绝迁移占用", req.NewPath, e.Name())
			}
		}
	}

	// 4) 在新位置文件落盘前，先核验 Git HEAD OID / Tree（传真实 verifier 由 store 二次核验）。
	//    同时绝不覆盖新位置已有但字节不同的冲突文件。
	for rel, want := range expectedBodies {
		p := filepath.Join(req.NewPath, filepath.FromSlash(rel))
		if existing, rerr := os.ReadFile(p); rerr == nil {
			if !bytes.Equal(existing, want) {
				return store.RecoveryLocation{}, fmt.Errorf("新位置文件 %s 已存在但内容与备份/快照原字节不同（脏内容冲突），拒绝覆盖并停下", rel)
			}
		}
	}

	// 先验证 Git 身份：若 OID/Tree 不符直接返回，不向新位置写入任何文件。
	if req.ExpectedOID != "" || req.ExpectedTree != "" {
		if err := verifyGitStrict(req.NewPath, req.ExpectedOID, req.ExpectedTree); err != nil {
			return store.RecoveryLocation{}, err
		}
	}

	// 5) 恢复缺失的原未提交文件到新目录（快照 SessionFiles 用 store.RestoreSessionFiles，备份文件用精确字节原子写）。
	if snapErr == nil && len(snap.SessionFiles) > 0 {
		if err := st.RestoreSessionFiles(snap, req.NewPath); err != nil {
			return store.RecoveryLocation{}, fmt.Errorf("RestoreSessionFiles 写入备份原文件失败: %w", err)
		}
	}
	for rel, want := range expectedBodies {
		p := filepath.Join(req.NewPath, filepath.FromSlash(rel))
		if _, err := os.Stat(p); err == nil {
			continue
		}
		if err := writeFileAtomicPreserved(p, want); err != nil {
			return store.RecoveryLocation{}, fmt.Errorf("写入备份未提交文件 %s 失败: %w", rel, err)
		}
	}

	// 6) 调正式 store.ApplyRecoveryLocationRequest 做权威备份 manifest + SHA + Git OID 核验并持久化 RecoveryLocation。
	filesList := make([]string, 0, len(expectedBodies))
	for rel := range expectedBodies {
		filesList = append(filesList, rel)
	}
	// store 内部会从快照 SessionFiles 自动汇总并核验其备份 manifest SHA；
	// 对于来自独立 RecoverySource 的额外文件，本函数上方已逐一按备份原字节核验并写入新目录，
	// 因此 Files 不再传额外相对路径，避免 store 在 origin 不可读且快照无该路径时重复索取备份。
	if _, err := st.AppendEvent(req.RunID, store.EventRecord{
		Kind: "recovery.location-verified", Body: "verified backup files restored to verified new location", Data: mustJSON(filesList),
	}); err != nil {
		return store.RecoveryLocation{}, fmt.Errorf("append recovery location audit event: %w", err)
	}
	loc, err := st.ApplyRecoveryLocationRequest(req.RunID, store.RecoveryLocationRequest{
		OriginPath: originPath, RecoverySource: firstNonEmpty(originPath, req.RecoverySource),
		NewPath: req.NewPath, ExpectedOID: req.ExpectedOID, ExpectedTree: req.ExpectedTree,
		Files: nil,
	}, verifyGitStrict)
	if err != nil {
		return store.RecoveryLocation{}, fmt.Errorf("store ApplyRecoveryLocationRequest: %w", err)
	}
	return loc, nil
}

func writeFileAtomicPreserved(path string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".coagents-restore.tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY, 0o600)
	if err == nil {
		err = f.Sync()
		closeErr := f.Close()
		if err == nil {
			err = closeErr
		}
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func verifyGitStrict(dir, expectedOID, expectedTree string) error {
	head := strings.TrimSpace(runGitOut(dir, "rev-parse", "HEAD"))
	if head == "" {
		return fmt.Errorf("目录 %q 不是可验证的 Git 仓库，无法核对 HEAD OID", dir)
	}
	if expectedOID != "" && head != expectedOID {
		return fmt.Errorf("git HEAD %s != expected OID %s in %s", head, expectedOID, dir)
	}
	if expectedTree != "" {
		tree := strings.TrimSpace(runGitOut(dir, "rev-parse", "HEAD^{tree}"))
		if tree != expectedTree {
			return fmt.Errorf("git tree %s != expected tree %s in %s", tree, expectedTree, dir)
		}
	}
	return nil
}

func isReadableDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
