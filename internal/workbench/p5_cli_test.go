package workbench_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/discovery"
	"coagents/internal/engine"
	"coagents/internal/runlock"
	"coagents/internal/workbench"
)

// p5FuncAgent 是最小的本地 Fake Agent：记录调用次数并执行注入函数；不启动真实模型/CLI/网络。
type p5FuncAgent struct {
	name  string
	calls atomic.Int64
	fn    func(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error)
}

func (a *p5FuncAgent) Name() string { return a.name }

func (a *p5FuncAgent) Run(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	a.calls.Add(1)
	return a.fn(ctx, req, ev)
}

// p5BlockingAgent 阻塞到 Engine 取消本步的 attempt ctx（step.cancel 或 Close），记录是否观察到取消。
type p5BlockingAgent struct {
	started        chan struct{}
	calls          atomic.Int64
	observedCancel atomic.Bool
}

func (a *p5BlockingAgent) Name() string { return "p5-blocking-fixture" }

func (a *p5BlockingAgent) Run(ctx context.Context, _ agent.Request, _ chan<- agent.Event) (agent.Result, error) {
	n := a.calls.Add(1)
	if n == 1 {
		select {
		case a.started <- struct{}{}:
		default:
		}
	}
	<-ctx.Done()
	a.observedCancel.Store(true)
	return agent.Result{ExitCode: 1}, ctx.Err()
}

// p5GateAgent 启动后信号 started，并等待 release 关闭或 ctx 取消；用于验证不同数据根可并行执行。
type p5GateAgent struct {
	started chan struct{}
	release <-chan struct{}
	final   string
	calls   atomic.Int64
}

func (a *p5GateAgent) Name() string { return "p5-gate-fixture" }

func (a *p5GateAgent) Run(ctx context.Context, req agent.Request, _ chan<- agent.Event) (agent.Result, error) {
	a.calls.Add(1)
	select {
	case a.started <- struct{}{}:
	default:
	}
	select {
	case <-a.release:
		return agent.Result{SessionID: "p5-gate-" + req.MemberID, Final: a.final, ExitCode: 0}, nil
	case <-ctx.Done():
		return agent.Result{ExitCode: 1}, ctx.Err()
	}
}

// p5OptionsWithAgent 返回与 appTestEnv 同一 temp DataRoot/repo/GlobalDir/证书配置，但替换注入的 Agent。
func p5OptionsWithAgent(env *appTestEnv, ag agent.Agent) workbench.EngineAppOptions {
	opts := env.options()
	opts.Agents = map[string]agent.Agent{env.inst.ID: ag}
	return opts
}

// p5WaitSignal 等待 started 等信号；超时打印真实失败而不是静默继续。
func p5WaitSignal(t *testing.T, ch <-chan struct{}, what string, timeout time.Duration) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("%s 超时（%s）", what, timeout)
	}
}

// p5LedgerKeys 读取 engine-ledger.json 的真实命令 ID 键集合（不存在时返回空集合）。
func p5LedgerKeys(t *testing.T, dataRoot string) map[string]struct{} {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dataRoot, "engine-ledger.json"))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]struct{}{}
	}
	if err != nil {
		t.Fatalf("读取 engine-ledger.json 失败: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("解析 engine-ledger.json 失败: %v", err)
	}
	keys := make(map[string]struct{}, len(raw))
	for k := range raw {
		keys[k] = struct{}{}
	}
	return keys
}

// p5AssertNoFinishCommands 断言 Engine 持久命令账本里没有本 run 的 cli-finish-*（确定性或重试后缀）命令。
func p5AssertNoFinishCommands(t *testing.T, dataRoot, runID string) {
	t.Helper()
	first := "cli-finish-" + runID
	for k := range p5LedgerKeys(t, dataRoot) {
		if k == first || strings.HasPrefix(k, first+"-") {
			t.Fatalf("不应提交 run.finish，但 ledger 中出现命令 %q（run=%s）", k, runID)
		}
	}
}

// TestRunEngineTurnCompletesWithPublisherWait 覆盖真实 Engine/Backend/git + Fake FactsAgent 的完成路径：
// RunEngineTurn 经 Publisher 通知 + ticker 兜底等到步骤完成，提交确定性 run.finish 并由投影确认 Finished；
// 断言 completed 结果、真实 Final、发布通知、Agent 仅一次、持久化可从 ReadEngineSessions 读到、
// EngineApp 已 Close（锁释放、同根可重开且不重跑）、未触碰 LocalEngine 的 GlobalDir/runs 归档。
func TestRunEngineTurnCompletesWithPublisherWait(t *testing.T) {
	const prompt = "请用只读方式总结当前仓库（P5 完成路径）"
	const final = "p5 turn final answer"
	env := newAppTestEnv(t, final)

	var published, sawFinishedProjection atomic.Int64
	opts := env.options()
	opts.OnProjection = func(p engine.Projection) {
		published.Add(1)
		for _, r := range p.Runs {
			if r.Finished {
				sawFinishedProjection.Add(1)
			}
		}
	}

	res, err := workbench.RunEngineTurn(context.Background(), workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst", Prompt: prompt, App: opts,
	})
	if err != nil {
		t.Fatalf("RunEngineTurn 应成功完成: %v", err)
	}
	if res == nil {
		t.Fatal("RunEngineTurn 未返回结果")
	}
	if res.Outcome != workbench.EngineRunCompleted {
		t.Fatalf("Outcome = %q, want completed（res=%+v）", res.Outcome, res)
	}
	if res.RunID == "" || res.SessionID == "" {
		t.Fatalf("结果必须包含真实 runID/sessionID: %+v", res)
	}
	if res.State != "finished" || !res.Finished {
		t.Fatalf("completed 必须对应 Engine 真实 finished run: %+v", res)
	}
	if res.NeedsHuman || res.PendingQuestions != 0 || res.Reason != "" {
		t.Fatalf("成功完成不应带 needs-human/pending/reason: %+v", res)
	}
	if res.Final != final {
		t.Fatalf("Final = %q, want %q", res.Final, final)
	}
	if res.Steps != 1 {
		t.Fatalf("Steps = %d, want 1", res.Steps)
	}

	// Publisher 是 Engine loop 内的真实发布回调：必须至少观察到一次 Finished 投影；非阻塞通知通道支撑等待。
	if published.Load() == 0 {
		t.Fatal("OnProjection/Publisher 从未被调用（等待未走真实 Publisher 通知）")
	}
	if sawFinishedProjection.Load() == 0 {
		t.Fatal("Publisher 未观察到 run.Finished 的投影")
	}

	// Fake FactsAgent 恰好调用一次，请求来自真实 session.start 的只读 analyst 原文。
	if got := env.fake.requestCount(); got != 1 {
		t.Fatalf("Fake FactsAgent 应恰好调用 1 次，实际 %d", got)
	}
	reqs := env.fake.requests()
	if len(reqs) != 1 || reqs[0].Prompt != prompt || reqs[0].MemberID != p2AnalystMember || reqs[0].Sandbox != "read-only" {
		t.Fatalf("Fake 收到的请求应为 analyst 只读原文: %+v", reqs)
	}

	// run.finish 使用确定性 ID 并落盘到 Engine 命令账本。
	if _, ok := p5LedgerKeys(t, env.dataRoot)["cli-finish-"+res.RunID]; !ok {
		t.Fatalf("ledger 应包含确定性 finish 命令 cli-finish-%s: %v", res.RunID, p5LedgerKeys(t, env.dataRoot))
	}

	// 数据已落盘：ReadEngineSessions 只读看到同一 session/run 与真实完成字段。
	listing, lerr := workbench.ReadEngineSessions(env.dataRoot)
	if lerr != nil {
		t.Fatalf("ReadEngineSessions: %v", lerr)
	}
	if len(listing.Sessions) != 1 || len(listing.OrphanRuns) != 0 {
		t.Fatalf("应恰有 1 个会话且无 orphan run: %+v", listing)
	}
	sess := listing.Sessions[0]
	if sess.ID != res.SessionID || sess.Dir != filepath.Clean(env.repo) || sess.DefaultRole != "analyst" ||
		!sess.Frozen || sess.Closed {
		// RunEngineTurn 在 submit-input 成功后已复核 Backend 本地草稿被移除（否则报错返回）；这里再确认
		// 持久事实是同一 ID 的唯一冻结会话，没有未冻结草稿/重复会话。
		t.Fatalf("会话字段应来自真实冻结会话（草稿已清理为唯一冻结活动会话）: %+v", sess)
	}
	if len(sess.Runs) != 1 {
		t.Fatalf("会话应有 1 个持久 run: %+v", sess.Runs)
	}
	run := sess.Runs[0]
	if run.ID != res.RunID || run.SessionID != res.SessionID || run.State != "finished" ||
		!run.Finished || run.NeedsHuman || run.StepCount != 1 || run.CreatedAt.IsZero() {
		t.Fatalf("持久 run 摘要应为真实完成事实: %+v", run)
	}
	if len(sess.MissingRunIDs) != 0 {
		t.Fatalf("不应有缺失 run: %v", sess.MissingRunIDs)
	}

	// RunEngineTurn 已 Close：同 DataRoot 可再次 Open，Fake 不被重跑，且锁已释放。
	reopened, oerr := workbench.OpenEngineApp(context.Background(), env.options())
	if oerr != nil {
		t.Fatalf("RunEngineTurn 返回后同一 DataRoot 应可重新 Open（锁释放）: %v", oerr)
	}
	ep := reopened.Engine.Projection()
	persisted, ok := ep.Runs[res.RunID]
	if !ok || !persisted.Finished || persisted.SessionID != res.SessionID {
		t.Fatalf("重开后应读到已持久化的 Finished run: ok=%v run=%+v", ok, persisted)
	}
	if got := env.fake.requestCount(); got != 1 {
		t.Fatalf("重开不得重跑已完成 run 的 Agent，实际调用 %d", got)
	}
	if cerr := reopened.Close(); cerr != nil {
		t.Fatalf("reopened.Close: %v", cerr)
	}
	appAcquireLockProbe(t, env.dataRoot)

	// 不触碰 LocalEngine 归档：<GlobalDir>/runs 不存在。
	if _, serr := os.Stat(filepath.Join(env.globalDir, "runs")); !os.IsNotExist(serr) {
		t.Fatalf("run 路径不得创建 LocalEngine 归档 <GlobalDir>/runs: stat err=%v", serr)
	}
}

// TestRunEngineTurnRejectsWriteRoleWithoutSession 覆盖写角色/无工作包边界：CLI 不绕过 Backend 的默认
// 只读角色限制——默认角色 coder（sandbox=workspace-write）在冻结前被真实拒绝，RunEngineTurn 返回
// 真实错误（不创建/冻结会话、不调用 Agent、不写 sessions/runs、不触碰 LocalEngine 归档），锁仍释放。
// 不存在的默认角色同样在冻结前被拒绝。
func TestRunEngineTurnRejectsWriteRoleWithoutSession(t *testing.T) {
	for _, tc := range []struct {
		name     string
		role     string
		wantText []string
	}{
		{
			name: "coder write role",
			role: "coder",
			wantText: []string{
				"提交输入失败", "默认角色 \"coder\"", "workspace-write", "不是只读角色",
				"写角色需工作包/受信写计划", "P2 尚未接线", "未创建/冻结会话",
			},
		},
		{
			name: "unknown role",
			role: "no-such-role",
			wantText: []string{
				"提交输入失败", "默认角色 \"no-such-role\"", "不存在或已停用", "未创建会话",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newAppTestEnv(t, "should not run")
			res, err := workbench.RunEngineTurn(context.Background(), workbench.EngineRunRequest{
				Dir: env.repo, Role: tc.role, Prompt: "尝试用写角色/非法角色启动", App: env.options(),
			})
			if err == nil {
				t.Fatalf("角色 %q 应被真实拒绝，实际 res=%+v", tc.role, res)
			}
			if res != nil {
				t.Fatalf("角色拒绝不应返回结果: %+v", res)
			}
			for _, want := range tc.wantText {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("拒绝错误应含真实原因 %q: %v", want, err)
				}
			}
			if got := env.fake.requestCount(); got != 0 {
				t.Fatalf("角色拒绝不得调用 Agent，实际 %d", got)
			}
			listing, lerr := workbench.ReadEngineSessions(env.dataRoot)
			if lerr != nil {
				t.Fatalf("ReadEngineSessions: %v", lerr)
			}
			if len(listing.Sessions) != 0 || len(listing.OrphanRuns) != 0 {
				t.Fatalf("角色拒绝不得创建/冻结任何会话或 run: %+v", listing)
			}
			if _, serr := os.Stat(filepath.Join(env.dataRoot, "sessions", "ws-1.json")); !os.IsNotExist(serr) {
				t.Fatalf("角色拒绝不得写入 sessions/ws-1.json: stat err=%v", serr)
			}
			appAcquireLockProbe(t, env.dataRoot)
			if _, serr := os.Stat(filepath.Join(env.globalDir, "runs")); !os.IsNotExist(serr) {
				t.Fatalf("角色拒绝不得触碰 LocalEngine <GlobalDir>/runs 归档: stat err=%v", serr)
			}
		})
	}
}

// TestRunEngineTurnNeedsHumanNoFalseSuccess 覆盖真实失败归约：Fake Agent 返回错误 → run needs-human；
// RunEngineTurn 返回 Outcome needs-human（非成功），不调用 run.finish、不伪造 Final、run 未 Finished，
// Reason/持久事实真实；Close 后锁释放且重开不重跑。
func TestRunEngineTurnNeedsHumanNoFalseSuccess(t *testing.T) {
	env := newAppTestEnv(t, "should not be used")
	const failMsg = "fixture agent failure: quota exceeded"
	ag := &p5FuncAgent{name: "p5-failing-fixture", fn: func(_ context.Context, _ agent.Request, _ chan<- agent.Event) (agent.Result, error) {
		return agent.Result{ExitCode: 1}, errors.New(failMsg)
	}}
	opts := p5OptionsWithAgent(env, ag)

	res, err := workbench.RunEngineTurn(context.Background(), workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst", Prompt: "触发真实失败", App: opts,
	})
	if err != nil {
		t.Fatalf("needs-human 是已确立的真实结果，不应作为调用错误返回: %v", err)
	}
	if res == nil {
		t.Fatal("RunEngineTurn 未返回结果")
	}
	if res.Outcome != workbench.EngineRunNeedsHuman {
		t.Fatalf("Outcome = %q, want needs-human（res=%+v）", res.Outcome, res)
	}
	if res.Finished || !res.NeedsHuman || res.State != "needs-human" {
		t.Fatalf("needs-human 必须来自 Engine 真实归约（未 Finished、NeedsHuman/State 一致）: %+v", res)
	}
	if res.Final != "" {
		t.Fatalf("needs-human 不得伪造/回显 Final: %q", res.Final)
	}
	if !strings.Contains(res.Reason, "步骤执行失败") || !strings.Contains(res.Reason, failMsg) {
		t.Fatalf("Reason 应为真实 Engine 失败原因: %q", res.Reason)
	}
	if res.Steps != 1 || res.PendingQuestions != 0 {
		t.Fatalf("needs-human 结果计数不符: %+v", res)
	}
	if got := ag.calls.Load(); got != 1 {
		t.Fatalf("Failing Agent 应恰好调用 1 次，实际 %d", got)
	}

	// 未调用 run.finish（账本无 cli-finish-*）。
	p5AssertNoFinishCommands(t, env.dataRoot, res.RunID)

	// 持久事实：run 未 Finished、NeedsHuman、Reason 真实。
	listing, lerr := workbench.ReadEngineSessions(env.dataRoot)
	if lerr != nil {
		t.Fatalf("ReadEngineSessions: %v", lerr)
	}
	if len(listing.Sessions) != 1 || len(listing.Sessions[0].Runs) != 1 {
		t.Fatalf("应恰有 1 会话/1 run: %+v", listing)
	}
	persisted := listing.Sessions[0].Runs[0]
	if persisted.ID != res.RunID || persisted.Finished || !persisted.NeedsHuman || persisted.State != "needs-human" {
		t.Fatalf("持久 run 应为真实 needs-human 且未 Finished: %+v", persisted)
	}
	if persisted.Reason != res.Reason || persisted.StepCount != 1 {
		t.Fatalf("持久 run 的 Reason/StepCount 应与结果一致: %+v vs %+v", persisted, res)
	}

	// 重开：真实失败状态保留，needs-human 不自动重跑 Agent。
	reopened, oerr := workbench.OpenEngineApp(context.Background(), opts)
	if oerr != nil {
		t.Fatalf("needs-human 后应可重新 Open（锁已释放）: %v", oerr)
	}
	ep := reopened.Engine.Projection()
	run, ok := ep.Runs[res.RunID]
	if !ok || run.Finished || !run.NeedsHuman || run.State != "needs-human" {
		t.Fatalf("重开后应保留真实 needs-human（未 Finished）: ok=%v run=%+v", ok, run)
	}
	for id, s := range run.Steps {
		if s == nil || s.Status != engine.StepFailed {
			t.Fatalf("失败步骤 %s 应为 StepFailed（真实失败而非伪造完成）: %+v", id, s)
		}
	}
	if got := ag.calls.Load(); got != 1 {
		t.Fatalf("重开不得自动重跑 needs-human 的失败步骤，Agent 调用 %d", got)
	}
	if cerr := reopened.Close(); cerr != nil {
		t.Fatalf("reopened.Close: %v", cerr)
	}
	appAcquireLockProbe(t, env.dataRoot)
}

// TestRunEngineTurnContextEndedAfterOpenBeforeInput 覆盖 M-3 的「OpenEngineApp 成功后、任何提交前」窄窗：
// NewEngine 的首次 rebuildProjection 在 Open 返回前调用 OnProjection；观察者在此取消 ctx。
// RunEngineTurn 必须立即返回 cancelled 结果 + 包装 context.Canceled，不 open-workspace/submit-input，
// 不调用 Agent、不写会话/run，并 defer Close 释放数据根锁。
func TestRunEngineTurnContextEndedAfterOpenBeforeInput(t *testing.T) {
	env := newAppTestEnv(t, "should not be used")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var publishCalls atomic.Int64
	opts := env.options()
	opts.OnProjection = func(engine.Projection) {
		if publishCalls.Add(1) == 1 {
			cancel()
		}
	}
	res, err := workbench.RunEngineTurn(ctx, workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst", Prompt: "不应提交任何输入", App: opts,
	})
	if publishCalls.Load() == 0 {
		t.Fatal("测试前提未成立：OpenEngineApp 内 NewEngine 的投影发布未触发 OnProjection")
	}
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Open 后 ctx 已结束应返回包装 context.Canceled 的错误，实际 %v", err)
	}
	if res == nil {
		t.Fatal("Open 后 ctx 已结束应返回 cancelled Outcome 结果（RunID 为空），实际 nil")
	}
	if res.Outcome != workbench.EngineRunCancelled {
		t.Fatalf("Outcome = %q, want cancelled", res.Outcome)
	}
	if res.RunID != "" || res.SessionID != "" || res.Steps != 0 || res.State != "" ||
		res.Finished || res.NeedsHuman || res.Final != "" {
		t.Fatalf("尚未提交输入时结果不得带任何 run/session/步骤事实: %+v", res)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("Open 后 ctx 已结束不得调用 Agent，实际 %d", got)
	}
	listing, lerr := workbench.ReadEngineSessions(env.dataRoot)
	if lerr != nil {
		t.Fatalf("ReadEngineSessions: %v", lerr)
	}
	if len(listing.Sessions) != 0 || len(listing.OrphanRuns) != 0 {
		t.Fatalf("Open 后 ctx 已结束不得创建会话/run（open-workspace/submit-input 均未提交）: %+v", listing)
	}
	if _, serr := os.Stat(filepath.Join(env.dataRoot, "sessions", "ws-1.json")); !os.IsNotExist(serr) {
		t.Fatalf("不得写出 sessions/ws-1.json: stat err=%v", serr)
	}
	appAcquireLockProbe(t, env.dataRoot)
}

// TestRunEngineTurnContextEndedBeforeFinishDoesNotFinish 覆盖 M-3 的「run 已可 finish（步骤全部 Done、无在飞、
// 无 pending）但 ctx 在等待者提交 run.finish 前结束」窄窗：OnProjection 在步骤完成投影上取消 ctx；
// RunEngineTurn 必须走取消语义（Outcome cancelled、errors.Is context.Canceled）、绝不提交 run.finish
// （ledger 无 cli-finish-*）、run 保持未 Finished；真实 Done 步骤的 Final 留在 Result 但 CLI 不会打印为答案。
func TestRunEngineTurnContextEndedBeforeFinishDoesNotFinish(t *testing.T) {
	const realFinal = "real final of done step before cancel"
	env := newAppTestEnv(t, realFinal)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var armed, triggered atomic.Bool
	var publishCalls atomic.Int64
	opts := env.options()
	opts.OnProjection = func(p engine.Projection) {
		publishCalls.Add(1)
		if armed.Load() {
			return
		}
		for _, r := range p.Runs {
			if r.Finished || r.NeedsHuman || len(r.Steps) == 0 {
				continue
			}
			allDone := true
			for _, s := range r.Steps {
				if s == nil || s.Status != engine.StepDone {
					allDone = false
					break
				}
			}
			if !allDone {
				continue
			}
			for _, q := range r.Questions {
				if q.Status == "pending" {
					allDone = false
				}
			}
			if !allDone {
				continue
			}
			// 此刻投影已是「全部 Done、无在飞、无 pending」：等待者若不重查 ctx 就会提交 run.finish。
			if armed.CompareAndSwap(false, true) {
				triggered.Store(true)
				cancel()
			}
			return
		}
	}

	res, err := workbench.RunEngineTurn(ctx, workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst", Prompt: "步骤完成后、finish 前取消", App: opts,
	})
	if !triggered.Load() || !armed.Load() {
		t.Fatalf("测试前提未成立：未在步骤完成/可 finish 的投影上触发取消（publishCalls=%d）", publishCalls.Load())
	}
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("finish 前 ctx 结束应返回包装 context.Canceled 的错误，实际 %v", err)
	}
	if res == nil || res.RunID == "" || res.SessionID == "" {
		t.Fatalf("已创建 run 后 ctx 结束应返回真实 run/session 快照: %+v", res)
	}
	if res.Outcome != workbench.EngineRunCancelled {
		t.Fatalf("Outcome = %q, want cancelled（不得因步骤 Done 就报 completed）", res.Outcome)
	}
	if res.Finished || res.NeedsHuman || res.State != "idle" || res.Steps != 1 {
		t.Fatalf("ctx 取消时 run 应为真实未 Finished/idle/1 步: %+v", res)
	}
	if res.Final != realFinal {
		t.Fatalf("Result.Final 应为真实 Done 步骤原文（不伪造，也不被当作答案打印）: %q", res.Final)
	}
	if got := env.fake.requestCount(); got != 1 {
		t.Fatalf("Agent 应恰好调用 1 次，实际 %d", got)
	}
	// 最关键断言：绝未提交 run.finish（确定性 ID 与任何后缀尝试都不存在）。
	p5AssertNoFinishCommands(t, env.dataRoot, res.RunID)

	listing, lerr := workbench.ReadEngineSessions(env.dataRoot)
	if lerr != nil {
		t.Fatalf("ReadEngineSessions: %v", lerr)
	}
	if len(listing.Sessions) != 1 || len(listing.Sessions[0].Runs) != 1 {
		t.Fatalf("应恰有 1 会话/1 run: %+v", listing)
	}
	persisted := listing.Sessions[0].Runs[0]
	if persisted.Finished || persisted.State != "idle" || persisted.NeedsHuman || persisted.StepCount != 1 {
		t.Fatalf("持久 run 必须未 Finished/idle（ctx 结束不 finish）: %+v", persisted)
	}
	appAcquireLockProbe(t, env.dataRoot)
}

// TestRunEngineTurnDoesNotReportCompletedWhenFinishPersistenceFails 覆盖 M-4：在步骤完成（可 finish）的
// 投影回调中把 runs/<runID>/engine-state.json 及其 .bak 换成非空目录，使真实 Engine 的 cmdFinishRun 先把
// 内存置 Finished 后在 persistRun 写盘失败（内存投影 Finished、磁盘不是）。RunEngineTurn 必须读取磁盘核实：
// 不得返回 Outcome=completed（本实现返回 nil 结果 + 错误），CLI 因而只打印真实错误 exit1，不输出伪 completed
// 事实行；错误含真实 finish 写盘失败与持久化核实原因；锁仍释放。
func TestRunEngineTurnDoesNotReportCompletedWhenFinishPersistenceFails(t *testing.T) {
	env := newAppTestEnv(t, "final before persist failure")
	var injected atomic.Bool
	var injectMu sync.Mutex
	var injectErr error
	var poisonedStatePath string
	opts := env.options()
	opts.OnProjection = func(p engine.Projection) {
		if injected.Load() {
			return
		}
		for _, r := range p.Runs {
			if r.Finished || r.NeedsHuman || len(r.Steps) == 0 {
				continue
			}
			allDone := true
			for _, s := range r.Steps {
				if s == nil || s.Status != engine.StepDone {
					allDone = false
					break
				}
			}
			if !allDone {
				continue
			}
			for _, q := range r.Questions {
				if q.Status == "pending" {
					allDone = false
				}
			}
			if !allDone {
				continue
			}
			if !injected.CompareAndSwap(false, true) {
				return
			}
			// 与 engine 测试同口径的跨平台写盘故障注入：engine-state.json 占为目录，另让 .bak 为非空目录，
			// 令 writeJSONAtomic 的 rename 与 fallback 都失败（persistRun 返回错误，内存已置 Finished）。
			runDir := filepath.Join(env.dataRoot, "runs", r.ID)
			statePath := filepath.Join(runDir, "engine-state.json")
			bakPath := statePath + ".bak"
			poisonedStatePath = statePath
			err := os.RemoveAll(statePath)
			if err == nil {
				err = os.Mkdir(statePath, 0o700)
			}
			if err == nil {
				err = os.RemoveAll(bakPath)
			}
			if err == nil {
				err = os.Mkdir(bakPath, 0o700)
			}
			if err == nil {
				err = os.WriteFile(filepath.Join(bakPath, "occupied"), []byte("x"), 0o600)
			}
			injectMu.Lock()
			injectErr = err
			injectMu.Unlock()
			return
		}
	}

	res, err := workbench.RunEngineTurn(context.Background(), workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst", Prompt: "finish 写盘失败不得报 completed", App: opts,
	})
	injectMu.Lock()
	ierr := injectErr
	injectMu.Unlock()
	if !injected.Load() {
		t.Fatal("测试前提未成立：故障注入未在步骤完成的投影上触发")
	}
	if ierr != nil {
		t.Fatalf("注写盘故障失败: %v", ierr)
	}
	if err == nil {
		t.Fatalf("finish 持久化失败时 RunEngineTurn 不得成功: res=%+v", res)
	}
	if res != nil && res.Outcome == workbench.EngineRunCompleted {
		t.Fatalf("磁盘未确认 Finished，绝不返回 Outcome=completed: %+v", res)
	}
	for _, want := range []string{"结束 run", "拒绝报告 completed", "无法确认已持久落盘", "持久 run 状态文件"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误应含真实 finish 失败与持久化核实原因 %q: %v", want, err)
		}
	}
	if got := env.fake.requestCount(); got != 1 {
		t.Fatalf("Agent 应恰好调用 1 次，实际 %d", got)
	}
	// 写盘失败后磁盘现场仍是故障目录（未落盘 Finished）；读盘核实才没被内存 Finished 误导。
	info, serr := os.Stat(poisonedStatePath)
	if serr != nil || !info.IsDir() {
		t.Fatalf("故障注入后 engine-state.json 应仍为目录（未落盘）: info=%v err=%v", info, serr)
	}
	appAcquireLockProbe(t, env.dataRoot)
}

// p5CancelObservation 记录 Publisher 投影中真实出现的取消请求/取消中/已取消步骤状态。
type p5CancelObservation struct {
	cancelRequested atomic.Bool
	cancelling      atomic.Bool
	cancelled       atomic.Bool
}

func p5ObserveCancels(obs *p5CancelObservation) func(engine.Projection) {
	return func(p engine.Projection) {
		for _, r := range p.Runs {
			for _, s := range r.Steps {
				if s == nil {
					continue
				}
				if s.CancelRequested {
					obs.cancelRequested.Store(true)
				}
				if s.Status == engine.StepCancelling {
					obs.cancelling.Store(true)
				}
				if s.Status == engine.StepCancelled {
					obs.cancelled.Store(true)
				}
			}
		}
	}
}

// TestRunEngineTurnTimeoutOrCancelRequestsCancel 覆盖 ctx 取消与超时两条真实取消路径：
// Fake Agent 阻塞直到 Engine attempt ctx 被取消；RunEngineTurn 在 ctx 结束后经 Backend.Submit cancel
// 请求真实 step.cancel，短 grace 内观察到 Runner 取消与步骤 StepCancelled；不调用 run.finish、
// 不伪称完成，返回真实 ctx 错误、Outcome cancelled/timeout、未 Finished，Close 释放锁，重开不重跑。
func TestRunEngineTurnTimeoutOrCancelRequestsCancel(t *testing.T) {
	t.Run("explicit cancel", func(t *testing.T) {
		env := newAppTestEnv(t, "should not be used")
		ag := &p5BlockingAgent{started: make(chan struct{}, 1)}
		obs := &p5CancelObservation{}
		opts := p5OptionsWithAgent(env, ag)
		opts.OnProjection = p5ObserveCancels(obs)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		goroutineDone := make(chan struct{})
		go func() {
			select {
			case <-ag.started:
				cancel()
			case <-goroutineDone:
			}
		}()
		res, err := workbench.RunEngineTurn(ctx, workbench.EngineRunRequest{
			Dir: env.repo, Role: "analyst", Prompt: "阻塞直到显式取消", App: opts,
		})
		close(goroutineDone)

		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("取消路径应返回包装 context.Canceled 的错误，实际 %v", err)
		}
		if res == nil || res.RunID == "" || res.SessionID == "" {
			t.Fatalf("取消路径应返回真实 run/session 结果: %+v", res)
		}
		if res.Outcome != workbench.EngineRunCancelled {
			t.Fatalf("Outcome = %q, want cancelled", res.Outcome)
		}
		if res.Finished || res.State == "finished" {
			t.Fatalf("取消后不得 Finished/state=finished: %+v", res)
		}
		if res.Final != "" {
			t.Fatalf("取消路径不得伪造最终输出: %q", res.Final)
		}
		if got := ag.calls.Load(); got != 1 {
			t.Fatalf("Blocking Agent 应恰好调用 1 次，实际 %d", got)
		}
		if !ag.observedCancel.Load() {
			t.Fatal("Runner 未观察到 ctx 取消（Backend cancel 未真实取消步骤）")
		}
		if !obs.cancelRequested.Load() || !obs.cancelled.Load() {
			t.Fatalf("Publisher 应观察到真实 step.cancel 与 StepCancelled 状态（requested=%v cancelling=%v cancelled=%v）",
				obs.cancelRequested.Load(), obs.cancelling.Load(), obs.cancelled.Load())
		}
		p5AssertNoFinishCommands(t, env.dataRoot, res.RunID)
		appAcquireLockProbe(t, env.dataRoot)

		// 重开验证持久事实：步骤真实取消、run 未 Finished；不自动重跑阻塞 Agent。
		reopened, oerr := workbench.OpenEngineApp(context.Background(), opts)
		if oerr != nil {
			t.Fatalf("取消后应可重新 Open（锁释放）: %v", oerr)
		}
		run, ok := reopened.Engine.Projection().Runs[res.RunID]
		if !ok || run.Finished {
			t.Fatalf("重开后持久 run 应存在且未 Finished: ok=%v run=%+v", ok, run)
		}
		if len(run.Steps) != 1 {
			t.Fatalf("应有 1 个真实步骤: %+v", run.Steps)
		}
		for id, s := range run.Steps {
			if s == nil || s.Status != engine.StepCancelled {
				t.Fatalf("步骤 %s 应为真实 StepCancelled（grace 观察取消收口），实际 %+v", id, s)
			}
		}
		if got := ag.calls.Load(); got != 1 {
			t.Fatalf("重开不得自动重跑已取消步骤，Agent 调用 %d", got)
		}
		if cerr := reopened.Close(); cerr != nil {
			t.Fatalf("reopened.Close: %v", cerr)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		env := newAppTestEnv(t, "should not be used")
		obs := &p5CancelObservation{}
		var (
			res  *workbench.EngineRunResult
			err  error
			ag   *p5BlockingAgent
			opts workbench.EngineAppOptions
		)
		// 高负载下极短 timeout 可能在 runner 启动前就到期：仅当确实未启动 Agent 时才用更长 timeout 重试，
		// 每次重试都换全新 DataRoot/Agent，保证最终断言的是“已启动并被真实取消”的一次 run。
		for attempt, timeout := range []time.Duration{3 * time.Second, 10 * time.Second, 20 * time.Second} {
			ag = &p5BlockingAgent{started: make(chan struct{}, 1)}
			opts = p5OptionsWithAgent(env, ag)
			opts.DataRoot = t.TempDir()
			opts.OnProjection = p5ObserveCancels(obs)
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			type outcome struct {
				res *workbench.EngineRunResult
				err error
			}
			ch := make(chan outcome, 1)
			go func() {
				r, e := workbench.RunEngineTurn(ctx, workbench.EngineRunRequest{
					Dir: env.repo, Role: "analyst", Prompt: "阻塞直到超时", App: opts,
				})
				ch <- outcome{r, e}
			}()
			var out outcome
			started := false
			select {
			case <-ag.started:
				started = true
				out = <-ch
			case out = <-ch:
				// select 可能先取到结果而 started 信号仍缓冲在 channel 中；以真实 calls>0 判定是否已启动。
				started = ag.calls.Load() > 0
			}
			cancel()
			if started && errors.Is(out.err, context.DeadlineExceeded) && out.res != nil && out.res.RunID != "" {
				res, err = out.res, out.err
				break
			}
			if !started && errors.Is(out.err, context.DeadlineExceeded) {
				t.Logf("timeout attempt %d（%s）在 runner 启动前到期，换更长 timeout 重试", attempt+1, timeout)
				continue
			}
			t.Fatalf("timeout attempt %d unexpected: started=%v res=%+v err=%v", attempt+1, started, out.res, out.err)
		}
		if res == nil || err == nil {
			t.Fatalf("未获得 runner 已启动的超时结果: res=%+v err=%v", res, err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timeout 路径应返回包装 context.DeadlineExceeded 的错误，实际 %v", err)
		}
		if res.Outcome != workbench.EngineRunTimeout {
			t.Fatalf("Outcome = %q, want timeout", res.Outcome)
		}
		if res.RunID == "" || res.SessionID == "" || res.Finished || res.State == "finished" {
			t.Fatalf("超时结果应含真实 run/session 且未 Finished: %+v", res)
		}
		if res.Final != "" {
			t.Fatalf("超时路径不得伪造最终输出: %q", res.Final)
		}
		if got := ag.calls.Load(); got != 1 {
			t.Fatalf("Blocking Agent 应恰好调用 1 次，实际 %d", got)
		}
		if !ag.observedCancel.Load() {
			t.Fatal("Runner 未观察到超时取消（Backend cancel 未真实取消步骤）")
		}
		if !obs.cancelRequested.Load() || !obs.cancelled.Load() {
			t.Fatalf("Publisher 应观察到真实 step.cancel 与 StepCancelled 状态（requested=%v cancelling=%v cancelled=%v）",
				obs.cancelRequested.Load(), obs.cancelling.Load(), obs.cancelled.Load())
		}
		p5AssertNoFinishCommands(t, opts.DataRoot, res.RunID)
		appAcquireLockProbe(t, opts.DataRoot)

		reopened, oerr := workbench.OpenEngineApp(context.Background(), opts)
		if oerr != nil {
			t.Fatalf("超时后应可重新 Open（锁释放）: %v", oerr)
		}
		run, ok := reopened.Engine.Projection().Runs[res.RunID]
		if !ok || run.Finished {
			t.Fatalf("重开后持久 run 应存在且未 Finished: ok=%v run=%+v", ok, run)
		}
		for id, s := range run.Steps {
			if s == nil || s.Status != engine.StepCancelled {
				t.Fatalf("步骤 %s 应为真实 StepCancelled，实际 %+v", id, s)
			}
		}
		if got := ag.calls.Load(); got != 1 {
			t.Fatalf("重开不得自动重跑已取消步骤，Agent 调用 %d", got)
		}
		if cerr := reopened.Close(); cerr != nil {
			t.Fatalf("reopened.Close: %v", cerr)
		}
	})
}

// TestRunEngineTurnPendingQuestionsDoesNotFinish 覆盖真实 pending questions 路径：只读 analyst 经 Fake
// Agent 向自身 outbox 写入合法 questions.json，由真实 Engine 收集为 pending QuestionRequest 且无在飞步骤。
// RunEngineTurn 必须返回 pending-questions、不调用 run.finish、run 未 Finished，且重开后问题仍可答。
func TestRunEngineTurnPendingQuestionsDoesNotFinish(t *testing.T) {
	env := newAppTestEnv(t, "should not be used")
	const (
		rawQuestions = `{"questions":[{"id":"Q-1","text":"是否需要保留旧导入格式？","options":["保留","不保留"],"blocking":true}]}`
		draftFinal   = "已输出 questions.json 草稿，等待用户回答"
	)
	var writes atomic.Int64
	ag := &p5FuncAgent{name: "p5-questions-fixture", fn: func(_ context.Context, req agent.Request, _ chan<- agent.Event) (agent.Result, error) {
		// 第一次调用写 questions.json；回答后的续步只返回普通 Final，不再写问题。
		if writes.Add(1) == 1 {
			dir := filepath.Join(req.Cwd, ".coagents", "outbox", req.MemberID)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return agent.Result{ExitCode: 1}, err
			}
			if err := os.WriteFile(filepath.Join(dir, "questions.json"), []byte(rawQuestions), 0o644); err != nil {
				return agent.Result{ExitCode: 1}, err
			}
			return agent.Result{SessionID: "p5-backend-" + req.MemberID, Final: draftFinal, ExitCode: 0}, nil
		}
		return agent.Result{SessionID: "p5-backend-" + req.MemberID, Final: "已收到回答并继续完成", ExitCode: 0}, nil
	}}
	opts := p5OptionsWithAgent(env, ag)

	res, err := workbench.RunEngineTurn(context.Background(), workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst", Prompt: "请先澄清需求，再继续", App: opts,
	})
	if err != nil {
		t.Fatalf("pending-questions 是已确立的等待态，不应作为调用错误返回: %v", err)
	}
	if res == nil {
		t.Fatal("RunEngineTurn 未返回结果")
	}
	if res.Outcome != workbench.EngineRunPendingQuestions {
		t.Fatalf("Outcome = %q, want pending-questions（res=%+v）", res.Outcome, res)
	}
	if res.Finished || res.NeedsHuman || res.State != "idle" {
		t.Fatalf("pending questions 时 run 应为未 Finished/NeedsHuman=false/idle: %+v", res)
	}
	if res.PendingQuestions != 1 {
		t.Fatalf("PendingQuestions = %d, want 1", res.PendingQuestions)
	}
	if res.Final != draftFinal {
		t.Fatalf("Result.Final 应是真实完成步骤文本（CLI 不会在 pending-questions 时打印）: %q", res.Final)
	}
	if res.Steps != 1 || res.Reason != "" {
		t.Fatalf("pending-questions 不应有额外步骤/needs-human reason: %+v", res)
	}
	if got := ag.calls.Load(); got != 1 {
		t.Fatalf("Question Agent 应只被调用 1 次（无回答不续步），实际 %d", got)
	}

	// 未调用 run.finish；run 仍在等回答。
	p5AssertNoFinishCommands(t, env.dataRoot, res.RunID)
	listing, lerr := workbench.ReadEngineSessions(env.dataRoot)
	if lerr != nil {
		t.Fatalf("ReadEngineSessions: %v", lerr)
	}
	if len(listing.Sessions) != 1 || len(listing.Sessions[0].Runs) != 1 {
		t.Fatalf("应恰有 1 会话/1 run: %+v", listing)
	}
	persisted := listing.Sessions[0].Runs[0]
	if persisted.ID != res.RunID || persisted.Finished || persisted.NeedsHuman || persisted.State != "idle" {
		t.Fatalf("持久 run 应为未结束/idle 且问题等待: %+v", persisted)
	}

	// 重开真实 EngineApp：pending QuestionRequest 仍持久存在且可回答（RunEngineTurn 未 finish）。
	reopened, oerr := workbench.OpenEngineApp(context.Background(), opts)
	if oerr != nil {
		t.Fatalf("pending questions 后应可重新 Open: %v", oerr)
	}
	ep := reopened.Engine.Projection()
	run, ok := ep.Runs[res.RunID]
	if !ok || run.Finished || run.NeedsHuman {
		t.Fatalf("重开后 run 应仍未 Finished/NeedsHuman: ok=%v run=%+v", ok, run)
	}
	if len(run.Questions) != 1 || run.Questions[0].Status == "superseded" || run.Questions[0].Status == "answered" {
		t.Fatalf("重开后应保留 pending 问题批次: %+v", run.Questions)
	}
	req := run.Questions[0]
	if req.Status != "pending" || !req.Blocking || req.StepID == "" || req.Digest == "" {
		t.Fatalf("pending 问题字段不完整: %+v", req)
	}
	answerPayload, merr := json.Marshal(engine.QuestionAnswerPayload{
		RequestID: req.ID, Digest: req.Digest, Answers: map[string]string{"Q-1": "保留"},
	})
	if merr != nil {
		t.Fatalf("编码 questions.answer payload: %v", merr)
	}
	ansRes, aerr := reopened.Engine.Submit(engine.Command{
		ID: "p5-answer-" + res.RunID, SessionID: res.SessionID, RunID: res.RunID,
		Kind: engine.CmdQuestionAnswer, Payload: answerPayload,
	})
	if aerr != nil || !ansRes.Accepted {
		t.Fatalf("pending 问题应仍可回答: res=%+v err=%v", ansRes, aerr)
	}
	if ansRes.Status != "answered" {
		t.Fatalf("回答命令状态应为 answered: %+v", ansRes)
	}
	// 回答后同 run 为原提问成员建立只读续步；Fake Agent 第二次返回普通 Final，步骤真实完成。
	if ansRes.StepID != "" {
		appWaitStep(t, reopened.Engine, res.RunID, ansRes.StepID, engine.StepDone)
	}
	answered := reopened.Engine.Projection().Runs[res.RunID]
	if len(answered.Questions) == 0 || answered.Questions[0].Status != "answered" ||
		answered.Questions[0].Answers["Q-1"] != "保留" {
		t.Fatalf("回答后问题应为 answered 且保留答案: %+v", answered.Questions)
	}
	if answered.Finished {
		t.Fatalf("回答问题/续步完成不应自动 finish run（仍需显式 run.finish）: %+v", answered)
	}
	if got := ag.calls.Load(); got != 2 {
		t.Fatalf("回答后应恰好续步调用 Agent 1 次（总计 2），实际 %d", got)
	}
	p5AssertNoFinishCommands(t, env.dataRoot, res.RunID)
	if cerr := reopened.Close(); cerr != nil {
		t.Fatalf("reopened.Close: %v", cerr)
	}
	appAcquireLockProbe(t, env.dataRoot)
}

// TestRunEngineTurnRejectsLockedDataRoot 覆盖数据根互斥与 LocalEngine 归档隔离：
// 真实 EngineApp 持有同 DataRoot 的 .engine.lock 时 RunEngineTurn 如实失败（含 ErrLocked、数据根、提示），
// 不回退 LocalEngine、不调用 Agent、不写会话；期间 sessions 只读可并发；关闭后同根可成功 run。
// 预置的 <GlobalDir>/runs LocalEngine 归档保持字节与 mtime 不变。
func TestRunEngineTurnRejectsLockedDataRoot(t *testing.T) {
	env := newAppTestEnv(t, "after lock released final")
	archiveDir := filepath.Join(env.globalDir, "runs")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatalf("创建预置 LocalEngine 归档目录: %v", err)
	}
	legacyPath := filepath.Join(archiveDir, "legacy-local.json")
	const legacyContent = `{"legacy":"LocalEngine archive must stay untouched"}`
	if err := os.WriteFile(legacyPath, []byte(legacyContent), 0o644); err != nil {
		t.Fatalf("写入预置 LocalEngine 归档: %v", err)
	}
	beforeInfo, err := os.Stat(legacyPath)
	if err != nil {
		t.Fatalf("stat 预置归档: %v", err)
	}

	holder, oerr := workbench.OpenEngineApp(context.Background(), env.options())
	if oerr != nil {
		t.Fatalf("holder OpenEngineApp: %v", oerr)
	}

	// 同根被占用：不得绕过锁，也不得回退 LocalEngine；错误带真实数据根/锁/提示。
	res, rerr := workbench.RunEngineTurn(context.Background(), workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst", Prompt: "同根应被锁拒绝", App: env.options(),
	})
	if rerr == nil {
		t.Fatalf("同 DataRoot 已被占用时 RunEngineTurn 必须失败，实际 res=%+v", res)
	}
	if res != nil {
		t.Fatalf("锁冲突不应返回伪造/部分结果: %+v", res)
	}
	if !errors.Is(rerr, runlock.ErrLocked) {
		t.Fatalf("锁冲突错误应包装 runlock.ErrLocked，实际 %v", rerr)
	}
	for _, want := range []string{env.dataRoot, ".engine.lock", "-data-dir", "关闭占用"} {
		if !strings.Contains(rerr.Error(), want) {
			t.Fatalf("锁冲突错误应含真实数据根/提示 %q: %v", want, rerr)
		}
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("锁冲突不得调用 Agent，实际 %d", got)
	}

	// 持锁期间 sessions 只读列表仍可并发成功（不取锁、不报 lock 冲突）。
	if listing, lerr := workbench.ReadEngineSessions(env.dataRoot); lerr != nil || len(listing.Sessions) != 0 || len(listing.OrphanRuns) != 0 {
		t.Fatalf("持锁期间只读 sessions 应成功且为空: listing=%+v err=%v", listing, lerr)
	}
	if cerr := holder.Close(); cerr != nil {
		t.Fatalf("holder.Close: %v", cerr)
	}

	// 关闭持有者后同根可成功运行。
	res, err = workbench.RunEngineTurn(context.Background(), workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst", Prompt: "锁释放后应完成", App: env.options(),
	})
	if err != nil || res == nil || res.Outcome != workbench.EngineRunCompleted {
		t.Fatalf("释放同根锁后 RunEngineTurn 应成功: res=%+v err=%v", res, err)
	}
	if got := env.fake.requestCount(); got != 1 {
		t.Fatalf("释放锁后应恰好调用 Agent 1 次，实际 %d", got)
	}
	appAcquireLockProbe(t, env.dataRoot)

	// 预置 LocalEngine 归档内容/mtime 不变，且目录中只有预置文件（run 未读写该归档）。
	if b, rerr := os.ReadFile(legacyPath); rerr != nil || string(b) != legacyContent {
		t.Fatalf("预置 LocalEngine 归档被改写: err=%v content=%q", rerr, string(b))
	}
	afterInfo, serr := os.Stat(legacyPath)
	if serr != nil {
		t.Fatalf("stat 归档 after: %v", serr)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) || afterInfo.Size() != beforeInfo.Size() {
		t.Fatalf("预置 LocalEngine 归档 stat 变化: before=%v after=%v", beforeInfo.ModTime(), afterInfo.ModTime())
	}
	entries, derr := os.ReadDir(archiveDir)
	if derr != nil {
		t.Fatalf("读取归档目录: %v", derr)
	}
	if len(entries) != 1 || entries[0].Name() != "legacy-local.json" {
		t.Fatalf("run 路径不得在 <GlobalDir>/runs 写入任何内容: %v", entries)
	}
}

// TestRunEngineTurnDifferentDataRootsRunConcurrently 覆盖不同 -data-dir 并发：两个 RunEngineTurn 同时
// 各自持有不同数据根锁并阻塞在各自 Fake Agent 中（证明互不互斥），释放后都真实完成并只写各自数据根。
func TestRunEngineTurnDifferentDataRootsRunConcurrently(t *testing.T) {
	env := newAppTestEnv(t, "unused")
	release := make(chan struct{})
	agA := &p5GateAgent{started: make(chan struct{}, 1), release: release, final: "concurrent final A"}
	optsA := p5OptionsWithAgent(env, agA)
	optsA.DataRoot = t.TempDir()
	agB := &p5GateAgent{started: make(chan struct{}, 1), release: release, final: "concurrent final B"}
	optsB := p5OptionsWithAgent(env, agB)
	optsB.DataRoot = t.TempDir()

	type outcome struct {
		res *workbench.EngineRunResult
		err error
	}
	chA := make(chan outcome, 1)
	chB := make(chan outcome, 1)
	// A 启动并阻塞（持有 rootA 锁、Agent 在跑）；随后 B 仍应能启动（不同数据根可并行）。
	go func() {
		r, e := workbench.RunEngineTurn(context.Background(), workbench.EngineRunRequest{
			Dir: env.repo, Role: "analyst", Prompt: "并行 A", App: optsA,
		})
		chA <- outcome{r, e}
	}()
	p5WaitSignal(t, agA.started, "数据根 A 的 runner 启动", 45*time.Second)
	go func() {
		r, e := workbench.RunEngineTurn(context.Background(), workbench.EngineRunRequest{
			Dir: env.repo, Role: "analyst", Prompt: "并行 B", App: optsB,
		})
		chB <- outcome{r, e}
	}()
	p5WaitSignal(t, agB.started, "数据根 B 的 runner 启动（A 仍持锁阻塞）", 45*time.Second)
	close(release)

	outA := <-chA
	outB := <-chB
	if outA.err != nil || outA.res == nil || outA.res.Outcome != workbench.EngineRunCompleted || outA.res.Final != "concurrent final A" {
		t.Fatalf("数据根 A 应真实完成: res=%+v err=%v", outA.res, outA.err)
	}
	if outB.err != nil || outB.res == nil || outB.res.Outcome != workbench.EngineRunCompleted || outB.res.Final != "concurrent final B" {
		t.Fatalf("数据根 B 应真实完成: res=%+v err=%v", outB.res, outB.err)
	}
	if agA.calls.Load() != 1 || agB.calls.Load() != 1 {
		t.Fatalf("每个并行 run 的 Agent 应各调用 1 次: A=%d B=%d", agA.calls.Load(), agB.calls.Load())
	}

	// 各自数据根只含自己的会话/run（不串写）。
	for label, tc := range map[string]struct {
		root string
		res  *workbench.EngineRunResult
	}{"A": {optsA.DataRoot, outA.res}, "B": {optsB.DataRoot, outB.res}} {
		listing, lerr := workbench.ReadEngineSessions(tc.root)
		if lerr != nil {
			t.Fatalf("数据根 %s ReadEngineSessions: %v", label, lerr)
		}
		if len(listing.Sessions) != 1 || len(listing.Sessions[0].Runs) != 1 || len(listing.OrphanRuns) != 0 {
			t.Fatalf("数据根 %s 应只含自己的 1 会话/1 run: %+v", label, listing)
		}
		if listing.Sessions[0].ID != tc.res.SessionID || listing.Sessions[0].Runs[0].ID != tc.res.RunID {
			t.Fatalf("数据根 %s 的持久 ID 与结果不一致: %+v vs %+v", label, listing.Sessions[0], tc.res)
		}
		appAcquireLockProbe(t, tc.root)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("并行用例只应调用替换后的 Gate Agent，env.fake 调用 %d", got)
	}
	if _, serr := os.Stat(filepath.Join(env.globalDir, "runs")); !os.IsNotExist(serr) {
		t.Fatalf("并行 run 不得写 LocalEngine 归档: stat err=%v", serr)
	}
}

// TestRunEngineTurnFailsClosedWithoutDrivers 覆盖无可用驱动：OpenEngineApp 的 ErrNoUsableDriver 原样
// 包装返回（errors.Is + 真实实例状态/scan/证书/权限提示），不创建会话/不调用 Agent/不残留锁。
func TestRunEngineTurnFailsClosedWithoutDrivers(t *testing.T) {
	env := newAppTestEnv(t, "should not run")
	pending := env.inst
	pending.Status = agent.AgentPendingDriver
	pending.StatusReason = "本机 dsh 尚未完成真实校准（p5 pending-driver）"
	pending.Missing = []string{"calibration"}
	opts := env.options()
	opts.Agents = nil
	opts.Instances = []discovery.Instance{pending}

	res, err := workbench.RunEngineTurn(context.Background(), workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst", Prompt: "无驱动不应执行", App: opts,
	})
	if err == nil {
		t.Fatalf("无可用驱动时 RunEngineTurn 必须失败，实际 res=%+v", res)
	}
	if res != nil {
		t.Fatalf("无可用驱动失败不应返回结果: %+v", res)
	}
	if !errors.Is(err, workbench.ErrNoUsableDriver) {
		t.Fatalf("应包装 workbench.ErrNoUsableDriver，实际 %v", err)
	}
	for _, want := range []string{pending.ID, "pending-driver", "缺少: calibration", "coagents-cli scan", "校准证书", "COAGENTS_DSH_PERMISSION_MODES"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("ErrNoUsableDriver 错误应含真实诊断/提示 %q: %v", want, err)
		}
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("无可用驱动不得调用 Agent，实际 %d", got)
	}
	if _, serr := os.Stat(filepath.Join(env.dataRoot, "sessions")); !os.IsNotExist(serr) {
		t.Fatalf("启动失败不得写会话: stat err=%v", serr)
	}
	appAcquireLockProbe(t, env.dataRoot)
}
