package workbench_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/store"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

const p58CLIFinalReply = "p58 final verdict agent wrote outbox/verdict.json"

// p58CLIAgent 复用 P7e 真实本地 Fake Agent（真实 outbox/git commit/review.json），仅按提示词识别自动终验步骤：
// 该步骤写入配置的 verdict.json（或按 write=false 不写，模拟缺失）；其余步骤仍走 p7eCLIAgent。
type p58CLIAgent struct {
	*p7eCLIAgent
	mu          sync.Mutex
	verdictRaw  string
	verdictWrit bool
	finalCalls  int
}

func p58NewCLIAgent(plan, verdictRaw string, write bool) *p58CLIAgent {
	return &p58CLIAgent{p7eCLIAgent: newP7eCLIAgentWith(p7eCLISpec, plan), verdictRaw: verdictRaw, verdictWrit: write}
}

func (a *p58CLIAgent) finalCallCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.finalCalls
}

func (a *p58CLIAgent) Run(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	if string(req.MemberID) == "analyst.analyst" && strings.Contains(req.Prompt, "自动终验步骤") && strings.Contains(req.Prompt, "verdict.json") {
		// 终验调用同样是 analyst 成员的真实 Agent 调用；计入与其它步骤同口径的调用统计（同时不写 spec/plan）。
		a.record(string(req.MemberID))
		a.mu.Lock()
		a.finalCalls++
		raw, write := a.verdictRaw, a.verdictWrit
		a.mu.Unlock()
		if write {
			dir := filepath.Join(req.Cwd, ".coagents", "outbox", string(req.MemberID))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return agent.Result{ExitCode: 1}, err
			}
			if err := os.WriteFile(filepath.Join(dir, "verdict.json"), []byte(raw), 0o644); err != nil {
				return agent.Result{ExitCode: 1}, err
			}
		}
		return agent.Result{SessionID: "p7e-backend-analyst.analyst", Final: p58CLIFinalReply, ExitCode: 0}, nil
	}
	return a.p7eCLIAgent.Run(ctx, req, ev)
}

func p58CLIPlan(finalVerdict bool) string {
	if !finalVerdict {
		return p7eCLIPlan
	}
	return strings.TrimSuffix(p7eCLIPlan, "}") + `,"finalVerdict":true}`
}

// TestP58CLIRunEngineTurnWaitsForFinalVerdictPassThenFinishes 覆盖真实 RunEngineTurn/waitEngineRun 的 opt-in
// 自动终验完整 CLI 闭环：analyst 自动 plan(finalVerdict:true) → coder/reviewer → work=auto 合并全部 published
// → Engine 自动只读 analyst 终验（真实 Fake Agent 写 verdict.json pass）→ CLI 仅在终验 pass 后才提交
// cli-finish 并由 Engine 确认真实 Finished 落盘。断言终验 Agent 恰 1 次、总 4 步、result 暴露 pass/digest、
// ledger 有 cli-finish；旧 manual/未 opt-in CLI 行为不在此改。
func TestP58CLIRunEngineTurnWaitsForFinalVerdictPassThenFinishes(t *testing.T) {
	env := newAppTestEnv(t, "should not be used")
	raw := `{"items":[{"ac":"AC-1","pass":true,"evidence":"已合并 mission 与权威证据满足 AC-1"}],"overall":"pass"}`
	ag := p58NewCLIAgent(p58CLIPlan(true), raw, true)
	opts := p5OptionsWithAgent(env, ag)
	opts.MissionRef = ""
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	res, err := workbench.RunEngineTurn(ctx, workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst", Prompt: "请产出 spec.md 与 plan.json，并 opt-in 自动终验（finalVerdict:true）；work=auto 全发布后等待终验通过才可结束",
		WorkMerge: "auto", App: opts,
	})
	if err != nil {
		t.Fatalf("opt-in 自动终验全链应完成，err=%v res=%+v", err, res)
	}
	if ctx.Err() != nil {
		t.Fatalf("应在 deadline 前完成，ctx.Err=%v res=%+v", ctx.Err(), res)
	}
	if res == nil || res.Outcome != workbench.EngineRunCompleted || !res.Finished || res.NeedsHuman {
		t.Fatalf("终验 pass 后 CLI 应 completed/Finished/非 needs-human: %+v", res)
	}
	if !res.FinalVerdictRequested || res.FinalVerdictOverall != "pass" || res.FinalVerdictDigest != store.DigestBytes([]byte(raw)) {
		t.Fatalf("CLI 结果必须暴露真实终验 pass/digest: %+v", res)
	}
	if res.State != "finished" || res.Steps != 4 || res.PendingQuestions != 0 || len(res.AwaitingPackages) != 0 {
		t.Fatalf("completed 结果应有 4 步（initial analyst/coder/review/final verdict）且无等待: %+v", res)
	}
	if res.Final != p58CLIFinalReply {
		t.Fatalf("最后 Done 步骤原文应来自终验 Agent: %q", res.Final)
	}
	if got := ag.finalCallCount(); got != 1 {
		t.Fatalf("终验 Agent 必须恰调用 1 次，实际 %d", got)
	}
	if got := ag.callCount("analyst.analyst"); got != 2 {
		t.Fatalf("analyst 角色应调用 2 次（首次 plan + 终验），实际 %d", got)
	}
	if got := ag.callCount("coder.coder"); got != 1 {
		t.Fatalf("coder 应调用 1 次，实际 %d", got)
	}
	if got := ag.callCount("reviewer.reviewer"); got != 1 {
		t.Fatalf("reviewer 应调用 1 次，实际 %d", got)
	}
	if got := ag.totalCalls(); got != 4 {
		t.Fatalf("总 Agent 调用应为 4，实际 %d", got)
	}
	if _, ok := p5LedgerKeys(t, env.dataRoot)["cli-finish-"+res.RunID]; !ok {
		t.Fatalf("终验 pass 后 CLI 才应真实提交 cli-finish-%s 命令", res.RunID)
	}
}

// TestP58CLIRunEngineTurnFinalVerdictNotPassNeverFinishes 覆盖 CLI 等待循环对未通过终验的 fail-closed 行为：
// 合法 fail 与缺失 verdict 两种情况下 Engine 均 needs-human；RunEngineTurn 返回 needs-human（非 completed）、
// 不 Finished、不提交 cli-finish、终验 Agent 恰 1 次；missing 时 Overall 为空且原因明确、合法 fail 保留 digest/AC。
func TestP58CLIRunEngineTurnFinalVerdictNotPassNeverFinishes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		raw         string
		write       bool
		wantOverall string
		wantDigest  bool
		wantReason  []string
	}{
		{
			name: "legal fail", raw: `{"items":[{"ac":"AC-1","pass":false,"evidence":"未满足 AC-1"}],"overall":"fail"}`,
			write: true, wantOverall: "fail", wantDigest: true, wantReason: []string{"自动终验未通过", "AC-1"},
		},
		{
			name: "missing verdict", raw: "", write: false, wantOverall: "", wantDigest: false,
			wantReason: []string{"自动终验结果无效", "缺少 verdict.json"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newAppTestEnv(t, "should not be used")
			ag := p58NewCLIAgent(p58CLIPlan(true), tc.raw, tc.write)
			opts := p5OptionsWithAgent(env, ag)
			opts.MissionRef = ""
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
			defer cancel()
			res, err := workbench.RunEngineTurn(ctx, workbench.EngineRunRequest{
				Dir: env.repo, Role: "analyst", Prompt: "请产出 spec.md 与 plan.json 并 opt-in 自动终验；work=auto",
				WorkMerge: "auto", App: opts,
			})
			if err != nil {
				t.Fatalf("终验未通过应作为真实 needs-human 结果返回，不应只是 error: err=%v res=%+v", err, res)
			}
			if res == nil || res.Outcome != workbench.EngineRunNeedsHuman || res.Finished || !res.NeedsHuman {
				t.Fatalf("终验未通过必须 needs-human、未 Finished、非 completed: %+v", res)
			}
			if !res.FinalVerdictRequested || res.FinalVerdictOverall != tc.wantOverall {
				t.Fatalf("终验状态不符: wantOverall=%q res=%+v", tc.wantOverall, res)
			}
			if tc.wantDigest {
				if res.FinalVerdictDigest != store.DigestBytes([]byte(tc.raw)) {
					t.Fatalf("合法 fail 应保留权威 digest: %q", res.FinalVerdictDigest)
				}
			} else if res.FinalVerdictDigest != "" {
				t.Fatalf("缺失 verdict 不得有 digest: %q", res.FinalVerdictDigest)
			}
			for _, want := range tc.wantReason {
				if !strings.Contains(res.FinalVerdictReason, want) || !strings.Contains(res.Reason, want) {
					t.Fatalf("终验失败原因应含 %q: reason=%q final=%q", want, res.Reason, res.FinalVerdictReason)
				}
			}
			if ag.finalCallCount() != 1 || ag.totalCalls() != 4 {
				t.Fatalf("未通过终验不得自动重派/重跑: final=%d total=%d", ag.finalCallCount(), ag.totalCalls())
			}
			for key := range p5LedgerKeys(t, env.dataRoot) {
				if strings.HasPrefix(key, "cli-finish-") {
					t.Fatalf("终验未 pass 时 CLI 绝不得提交 run.finish（发现 ledger %q）", key)
				}
			}
		})
	}
}

// TestP58M3FinishRunBlockedUntilFinalVerdictPass 覆盖 M3/Backend finish-run 经 runFinishBlockedReason 自动受门禁：
// 自动 plan opt-in 的 WP-1 已审阅通过待人工 merge（PkgPassed，FinalVerdictRequested=true、终验尚未建立）时，
// Backend.Submit(finish-run) 必须本地拒绝并说明自动终验尚未完成、零状态变化（不提交 Engine finish）；
// 经 M3 真正确认合并 WP-1 → Engine 自动建终验步（Fake 写 pass）→ 终验 pass 后 CanFinish 才为 true、显式
// M3 finish-run 成功且 run Finished（仍不自动 finish）。
func TestP58M3FinishRunBlockedUntilFinalVerdictPass(t *testing.T) {
	e := newP7RoleEnv(t)
	hits := &atomic.Int64{}
	plan := strings.TrimSuffix(p7eSinglePlan(), "}") + `,"finalVerdict":true}`
	raw := `{"items":[{"ac":"AC-1","pass":true,"evidence":"M3 自动终验证据满足 AC-1"},{"ac":"AC-2","pass":true,"evidence":"M3 自动终验证据满足 AC-2"}],"overall":"pass"}`
	base := p7eNewRunner(plan, p7eReviewPass)
	var mu sync.Mutex
	finalCalls := 0
	wrapped := engine.RunnerFunc(func(ctx context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		if strings.HasPrefix(spec.ID, "step-final-verdict-") {
			mu.Lock()
			finalCalls++
			mu.Unlock()
			dir := filepath.Join(spec.Cwd, ".coagents", "outbox", string(spec.MemberID))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return engine.StepResult{ExitCode: 1, WriteState: engine.WriteUnknown, Err: err}, nil
			}
			if err := os.WriteFile(filepath.Join(dir, "verdict.json"), []byte(raw), 0o644); err != nil {
				return engine.StepResult{ExitCode: 1, WriteState: engine.WriteUnknown, Err: err}, nil
			}
			return engine.StepResult{SessionID: spec.BackendSessionID, Final: "p58 m3 final verdict written", ExitCode: 0, Delivered: true, WriteState: engine.WriteNone}, nil
		}
		return base.run(ctx, spec, emit)
	})
	f := newFixtureWithRunner(t, hits, wrapped)
	f.missionRef = ""
	p58Base := p7eGitOut(t, f.repo, "rev-parse", "HEAD")
	b := p7NewBackend(t, e, f, workbench.WithGlobalDir(e.globalDir), workbench.WithMissionRef(""))
	if err := b.Submit(p7SetMembers("coder", "user", f.repo, p7eCoderMembers)); err != nil {
		t.Fatalf("真实 Backend set-role-members coder 失败: %v", err)
	}
	if err := b.Submit(p7SetMembers("reviewer", "user", f.repo, p7eReviewerMembers)); err != nil {
		t.Fatalf("真实 Backend set-role-members reviewer 失败: %v", err)
	}
	m3 := ui.NewM3Controller(b)
	if err := m3.OpenWorkspace(f.repo); err != nil {
		t.Fatalf("M3Controller.OpenWorkspace: %v", err)
	}
	if err := m3.SubmitInput("P58 M3 自动终验门禁：请分析并交付工作包"); err != nil {
		t.Fatalf("M3Controller.SubmitInput: %v", err)
	}
	sid := b.Projection().ActiveSessionID
	if sid == "" {
		t.Fatalf("真实 Backend 启动后没有 ActiveSessionID")
	}
	if err := m3.SelectSession(sid); err != nil {
		t.Fatalf("M3Controller.SelectSession(%q): %v", sid, err)
	}
	runID, rr := p2CurrentRun(t, f, sid)
	if rr.SessionID != sid {
		t.Fatalf("当前 run SessionID=%q 与活动会话 %q 不一致", rr.SessionID, sid)
	}
	f.sessionID, f.runID = sid, runID
	fx := &p7eFixture{t: t, f: f, roleEnv: e, backend: b, m3: m3, runner: base, sid: sid, runID: runID, base: p58Base}
	// 1) 自动 plan 派发 1 包 → auto review → PkgPassed（等待人工 merge），终验尚不能建立。
	p7eWaitPackages(t, fx, 1)
	r0 := fx.run()
	if !r0.FinalVerdictRequested || r0.FinalVerdictOverall != "" || r0.FinalVerdictStepID != "" {
		t.Fatalf("PkgPassed 阶段应有终验意图但尚无终验步: %+v", r0)
	}
	pkgPending := p7eWaitPending(t, fx, "WP-1")
	if pkgPending.Status != engine.PkgPassed {
		t.Fatalf("WP-1 应为 PkgPassed: %+v", pkgPending)
	}
	// 2) M3/Backend finish-run 在终验未 pass 时必须被新的 runFinishBlockedReason 门禁拒绝（即使当前无在飞）。
	before := fx.run()
	err := b.Submit(ui.Command{Kind: "finish-run", SessionID: sid, Fields: map[string]string{"runId": runID}})
	if err == nil || !strings.Contains(err.Error(), "自动终验") || !strings.Contains(err.Error(), "尚未") || !strings.Contains(err.Error(), "不能结束") {
		t.Fatalf("M3 finish-run 在终验未 pass 前应被拒绝并说明自动终验/尚未/不能结束: err=%v", err)
	}
	after := fx.run()
	if after.Finished || after.FinalVerdictOverall == "pass" || after.FinalVerdictStepID != "" || after.Version != before.Version || len(after.Steps) != len(before.Steps) {
		t.Fatalf("M3 finish-run 被拒必须零状态变化、未 Finished、未伪造终验: before=%+v after=%+v", before, after)
	}
	if p := p2FindSession(t, b.Projection(), sid); p.Run == nil || p.Run.CanFinish || !strings.Contains(p.Run.FinishReason, "自动终验") {
		t.Fatalf("M3 投影应 CanFinish=false 且 FinishReason 来自终验门禁: %+v", p.Run)
	}

	// 3) 经 M3 真正确认合并 WP-1 published → Engine schedule 自动建终验步并写入 pass。
	_, mergeSHA := p7eMergeViaM3(t, fx, "WP-1")
	if mergeSHA == "" {
		t.Fatal("M3 合并应产生真实 merge commit")
	}
	p7eWaitRun(t, fx, "after publish final verdict pass", func(rr engine.RunState) bool {
		return rr.FinalVerdictOverall == "pass" || rr.NeedsHuman
	})
	r1 := fx.run()
	if r1.NeedsHuman || r1.FinalVerdictOverall != "pass" || r1.FinalVerdictDigest != store.DigestBytes([]byte(raw)) {
		t.Fatalf("M3 合并 published 后应自动终验 pass 并写 digest: needsHuman=%v reason=%q overall=%q digest=%q", r1.NeedsHuman, r1.Reason, r1.FinalVerdictOverall, r1.FinalVerdictDigest)
	}
	if r1.Finished {
		t.Fatal("终验 pass 后 M3 不得自动 Finished")
	}
	if got := fx.run().Packages["WP-1"]; got == nil || got.Status != engine.PkgPublished || got.MergeCommit != mergeSHA || !got.ReviewPassed {
		t.Fatalf("终验不得改写已发布包/merge: %+v", got)
	}
	mu.Lock()
	gotFinalCalls := finalCalls
	mu.Unlock()
	if gotFinalCalls != 1 {
		t.Fatalf("M3 场景终验 runner 应恰执行一次，实际 %d", gotFinalCalls)
	}
	if p := p2FindSession(t, b.Projection(), sid); p.Run == nil || !p.Run.CanFinish || p.Run.FinishReason != "" {
		t.Fatalf("终验 pass 后 M3 投影应 CanFinish=true/FinishReason 空（只是可结束，未自动结束）: %+v", p.Run)
	}

	// 4) 显式 M3 finish-run 现在才成功，Engine 真实 Finished（仍需用户动作）。
	if err := b.Submit(ui.Command{Kind: "finish-run", SessionID: sid, Fields: map[string]string{"runId": runID}}); err != nil {
		t.Fatalf("终验 pass 后 M3 finish-run 应成功: %v", err)
	}
	if final := fx.run(); !final.Finished {
		t.Fatalf("显式 M3 finish-run 后 Engine run 应 Finished: %+v", final)
	}
}

// p58GateCheckingAgent 是 workbench_test 侧真实 agent.Agent：只有真实 AgentRunner 传入非 nil req.Gate 才写
// outbox/verdict.json；用于 OpenEngineApp 生产恢复接线回归（不绕过 AgentRunner.Run 与 Gate 注入）。
type p58GateCheckingAgent struct {
	mu       sync.Mutex
	raw      string
	calls    int
	gateSeen int
	lastErr  string
}

func (a *p58GateCheckingAgent) Name() string { return "p58-openapp-gate-agent" }

func (a *p58GateCheckingAgent) Run(_ context.Context, req agent.Request, _ chan<- agent.Event) (agent.Result, error) {
	a.mu.Lock()
	a.calls++
	if req.Gate != nil {
		a.gateSeen++
	}
	raw := a.raw
	a.mu.Unlock()
	if req.Gate == nil {
		a.mu.Lock()
		a.lastErr = "req.Gate == nil"
		a.mu.Unlock()
		return agent.Result{ExitCode: 1}, context.Canceled
	}
	dir := filepath.Join(req.Cwd, ".coagents", "outbox", string(req.MemberID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return agent.Result{ExitCode: 1}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "verdict.json"), []byte(raw), 0o644); err != nil {
		return agent.Result{ExitCode: 1}, err
	}
	return agent.Result{SessionID: "p58-openapp-session", Final: "p58 OpenEngineApp real AgentRunner verdict written", ExitCode: 0}, nil
}

func (a *p58GateCheckingAgent) snapshot() (calls, gateSeen int, lastErr string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls, a.gateSeen, a.lastErr
}

// p58SeedMissingFinalVerdictForOpenApp 在 OpenEngineApp 的正式 DataRoot 布局中直接落盘一个最小但真实的
// opt-in run 状态：全部包 published、FinalVerdictStepID==""、Requested=true、session 已持久化、Disable true
// 会走的重开路径所需字段齐全（模拟发布后崩溃窗口）。仅测试夹具；生产写盘仍走 Engine。
func p58SeedMissingFinalVerdictForOpenApp(t *testing.T, env *appTestEnv) (runID, sid, workDir string) {
	t.Helper()
	root := env.dataRoot
	st, err := store.Open(root)
	if err != nil {
		t.Fatalf("seed store.Open: %v", err)
	}
	runID = "run-p58-openapp-gate"
	sid = "sess-" + runID
	if err := st.CreateRun(runID, store.Meta{State: "idle"}); err != nil {
		_ = st.Close()
		t.Fatalf("seed CreateRun: %v", err)
	}
	_ = st.Close()
	workDir = t.TempDir()
	role := agent.FrozenRole{
		RoleID: "analyst", Member: "analyst.analyst", Sandbox: "read-only", Approval: "never",
		Owns: []string{"outbox/spec.md", "outbox/plan.json", "outbox/questions.json", "outbox/verdict.json"},
	}
	sess := engine.SessionState{
		ID: sid, Dir: workDir, DefaultRole: "analyst", RulesDigest: "p58-openapp-rules", Frozen: false,
		Bindings: map[string]engine.MemberBinding{"analyst.analyst": {
			MemberID: "analyst.analyst", AgentID: "inst-analyst", Driver: "fixture",
			BackendSessionID: "backend-analyst.analyst", Cwd: workDir, Worktree: workDir,
		}},
		Roles: map[string]agent.FrozenRole{"analyst.analyst": role},
	}
	sb, err := json.MarshalIndent(sess, "", "  ")
	if err != nil {
		t.Fatalf("seed marshal session: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sessions", sid+".json"), sb, 0o600); err != nil {
		t.Fatalf("seed session file: %v", err)
	}
	rr := engine.RunState{
		ID: runID, SessionID: sid, State: "idle", Cwd: workDir, Repo: workDir, MissionDir: workDir,
		FinalVerdictRequested: true, FinalVerdictMember: "analyst.analyst", FinalVerdictACs: []string{"AC-1"},
		PackageOrder: []string{"WP-1"},
		Packages: map[string]*engine.PackageState{"WP-1": {
			ID: "WP-1", Status: engine.PkgPublished, ReviewPassed: true, ApprovedSHA: "approved-sha", MergeCommit: "merge-sha",
		}},
		Steps: map[string]*engine.Step{}, StepOrder: nil,
	}
	payload := map[string]any{"run": rr, "ledger": map[string]any{}}
	pb, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatalf("seed marshal engine-state: %v", err)
	}
	statePath := filepath.Join(root, "runs", runID, "engine-state.json")
	if err := os.WriteFile(statePath, pb, 0o600); err != nil {
		t.Fatalf("seed write %s: %v", statePath, err)
	}
	return runID, sid, workDir
}

// TestP58OpenEngineAppRecoveryRealAgentRunnerGateInjectedBeforeStartup 是审核 I-1 的生产入口回归：
// 准备持久化“全部 published、FinalVerdictStepID==""”的 opt-in 状态 → 真实 workbench.OpenEngineApp
// （app.go 固定 DisableAutoResumeQueued=true、ScopeDir 非空；真实 AgentRunner 仅由 NewEngine 在 startup
// 调度前注入 Gate，OpenEngineApp 不在返回后再写 runner.Gate）→
// 真实 AgentRunner 注入 nil-Gate 修正必须让 startup 终验步拿到非 nil Gate，fake agent.Agent 实际被调用并写
// 合法 verdict.json → 终验 pass/Digest 正确、不 NeedsHuman/不自动 Finished。若 NewEngine 未在 loadFromDisk
// 调度前注入 Gate，本测试会复现审核 I-1 的 needs-human/拒绝启动。
func TestP58OpenEngineAppRecoveryRealAgentRunnerGateInjectedBeforeStartup(t *testing.T) {
	env := newAppTestEnv(t, "should not be used")
	runID, sid, workDir := p58SeedMissingFinalVerdictForOpenApp(t, env)
	raw := `{"items":[{"ac":"AC-1","pass":true,"evidence":"openapp 恢复真实 AgentRunner 证据满足 AC-1"}],"overall":"pass"}`
	ag := &p58GateCheckingAgent{raw: raw}
	opts := env.options()
	// 注入 fake Agent 到冻结绑定所用 AgentID；Instances/Manifests 等仍用 env 的最小驱动发现快照。
	opts.Agents = map[string]agent.Agent{"inst-analyst": ag}
	opts.MissionRef = ""
	opts.Workspaces = []string{workDir}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	app, err := workbench.OpenEngineApp(ctx, opts)
	if err != nil {
		t.Fatalf("OpenEngineApp 恢复 missing-final-verdict 状态失败（I-1 接线/驱动装配错误）: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	deadline := time.Now().Add(75 * time.Second)
	var rr engine.RunState
	for {
		if cur, ok := app.Engine.Projection().Runs[runID]; ok {
			rr = cur
			if rr.FinalVerdictOverall == "pass" || rr.NeedsHuman {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("OpenEngineApp 恢复终验等待超时: reason=%q overall=%q projected=%+v", rr.Reason, rr.FinalVerdictOverall, rr)
		}
		time.Sleep(20 * time.Millisecond)
	}
	calls, gateSeen, lastErr := ag.snapshot()
	if rr.NeedsHuman || rr.FinalVerdictOverall != "pass" || rr.FinalVerdictDigest != store.DigestBytes([]byte(raw)) {
		t.Fatalf("OpenEngineApp 生产真实 AgentRunner 恢复终验应 pass: calls=%d gateSeen=%d agentErr=%q needsHuman=%v reason=%q overall=%q digest=%q", calls, gateSeen, lastErr, rr.NeedsHuman, rr.Reason, rr.FinalVerdictOverall, rr.FinalVerdictDigest)
	}
	if rr.Finished {
		t.Fatal("OpenEngineApp 恢复终验 pass 不得自动 Finished")
	}
	if calls != 1 || gateSeen != 1 {
		t.Fatalf("OpenEngineApp 必须经真实 AgentRunner 实际调用 fake Agent 一次且 req.Gate 非 nil: calls=%d gateSeen=%d agentErr=%q", calls, gateSeen, lastErr)
	}
	nFinal := 0
	for _, id := range rr.StepOrder {
		if s := rr.Steps[id]; s != nil && strings.HasPrefix(s.ID, "step-final-verdict-") {
			nFinal++
			if s.Status != engine.StepDone || !s.ReadOnly || s.WorkPackageID != "" || s.RoleID != "analyst" {
				t.Fatalf("OpenEngineApp 补建终验步应 Done/只读 analyst/无包: %+v", s)
			}
		}
	}
	if nFinal != 1 {
		t.Fatalf("OpenEngineApp 恢复应恰有一个终验步，实际 %d", nFinal)
	}
	if rr.SessionID != sid || rr.Packages["WP-1"] == nil || rr.Packages["WP-1"].Status != engine.PkgPublished {
		t.Fatalf("OpenEngineApp 恢复后 session/package 状态异常: session=%q pkg=%+v", rr.SessionID, rr.Packages["WP-1"])
	}
}
