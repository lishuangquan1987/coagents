package workbench_test

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
	"coagents/internal/agent/dsh"
	"coagents/internal/engine"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

// p3BlockingFactsAgent 是取消路径的 Fake FactsAgent：RunWithFacts 阻塞直到 Engine 取消上下文
// （step.cancel），随后返回调用方给定的 StopFacts（可含 Unknown）与 Err；不启动真实模型/进程。
type p3BlockingFactsAgent struct {
	started     chan struct{}
	returnFacts agent.StopFacts
	exitCode    int
	calls       atomic.Int64
}

func (a *p3BlockingFactsAgent) Name() string { return "p3-blocking-facts" }

func (a *p3BlockingFactsAgent) RunWithFacts(ctx context.Context, req agent.Request, _ chan<- agent.Event) (agent.Result, agent.StopFacts, error) {
	a.calls.Add(1)
	if a.started != nil {
		select {
		case a.started <- struct{}{}:
		default:
		}
	}
	<-ctx.Done()
	// 取消后返回观测到的停止事实（含 Unknown）；Result.Err 保持 ctx 取消错误、WriteState=Unknown。
	res := agent.Result{
		SessionID: "p3-cancelled-" + string(req.MemberID), Err: ctx.Err(), ErrKind: agent.ErrKind("cancelled"),
		ExitCode: a.exitCode,
	}
	return res, a.returnFacts, ctx.Err()
}

func (a *p3BlockingFactsAgent) Run(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	res, _, err := a.RunWithFacts(ctx, req, ev)
	return res, err
}

func (a *p3BlockingFactsAgent) requestCount() int64 { return a.calls.Load() }

// p3PlainBlockingAgent 只实现 agent.Agent（不是 FactsAgent/LastStopFactsAgent）：取消后不提供任何
// Facts，返回 ExitCode=0/WriteUnknown；用于验证无事实时停止字段保持未证实、不因退出码显示已停止。
type p3PlainBlockingAgent struct {
	started chan struct{}
	calls   atomic.Int64
}

func (a *p3PlainBlockingAgent) Name() string { return "p3-plain-blocking" }

func (a *p3PlainBlockingAgent) Run(ctx context.Context, _ agent.Request, _ chan<- agent.Event) (agent.Result, error) {
	a.calls.Add(1)
	if a.started != nil {
		select {
		case a.started <- struct{}{}:
		default:
		}
	}
	<-ctx.Done()
	return agent.Result{
		SessionID: "p3-plain-cancelled", Err: ctx.Err(), ExitCode: 0,
	}, nil
}

// p3PlainAgent 只实现 agent.Agent：正常完成并返回 ExitCode=0、Final，不提供任何 StopFacts。
type p3PlainAgent struct {
	final string
	calls atomic.Int64
}

func (a *p3PlainAgent) Name() string { return "p3-plain" }

func (a *p3PlainAgent) Run(_ context.Context, req agent.Request, _ chan<- agent.Event) (agent.Result, error) {
	a.calls.Add(1)
	final := a.final
	if final == "" {
		final = "plain final"
	}
	return agent.Result{SessionID: "p3-plain-" + string(req.MemberID), Final: final, ExitCode: 0}, nil
}

// p3WaitRunningStarted 等待真实 step 进入 running 且 Fake Agent 已被调用。
func p3WaitRunningStarted(t *testing.T, f *fixture, started <-chan struct{}, runID, stepID string) {
	t.Helper()
	p2WaitStep(t, f, runID, stepID, engine.StepRunning)
	select {
	case <-started:
	case <-time.After(p2WaitTimeout):
		t.Fatalf("等待 Fake Agent 启动超时（run=%s step=%s）", runID, stepID)
	}
}

// p3FindAction 按 ID 查找 ui.AvailableDetailActions 返回的动作按钮。
func p3FindAction(actions []ui.ActionButton, id string) (ui.ActionButton, bool) {
	for _, b := range actions {
		if b.ID == id || b.ActionID == id || b.Kind == id {
			return b, true
		}
	}
	return ui.ActionButton{}, false
}

// TestP3StopFactsMappedToStepDetail 覆盖 P3c 的 StopFacts → M3StepDetail 映射与缓存刷新：
//   - 运行中先读详情：无 StopFacts，停止字段全零/未证实，CancelRequested=false，AllowCancel=true；
//   - 取消经真实 step.cancel → Fake FactsAgent 返回含 Unknown 的 facts（ToolEvidence/EffectEvidence
//     非空但 UnknownTools/UnknownEffects 非空，另有 UnknownScopes）→ step cancelled，Engine 把
//     Requested 置为真实 cancelRequested；
//   - 再次读同一 run/member/step（签名因 ep.Version/stat 变化必须刷新）：ProcessTreeReaped/ClosedOutputs/
//     ToolsStopped/EffectsStopped/ToolsUnknown/EffectsUnknown/Unknown* 与 facts 完全一致，
//     CancelRequested 真实；Caps 仍零；AllowCancel=false、Retry/Rework 仍 false+原因；
//   - UI 停止证明/动作 helper 不显示已停止：EvaluateDetailStop.Stopped=false、Label/Severity 保守警告，
//     AvailableDetailActions 的 cancel/retry/rework 全部 disabled 并带原因。
func TestP3StopFactsMappedToStepDetail(t *testing.T) {
	p3IsolateEnv(t)
	entry := filepath.Join(t.TempDir(), "fake-dsh.cmd")
	inst := p3DSHInstance("inst-dsh", entry)
	cert := p3TestCert(t, "dsh", entry, p3InstanceVersion)
	globalDir := t.TempDir()
	boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, p3Perms())

	now := time.Now().UTC()
	returnFacts := agent.NewStopFacts() // UnknownTools/UnknownEffects/UnknownScopes 初始为 ["unobserved"]
	returnFacts.DeliveryReceipt = true
	returnFacts.ProcessTreeReaped = true
	returnFacts.ClosedOutputs = true
	returnFacts.ToolEvidence = []agent.Evidence{{Source: "p3-fake-tool", TestID: "tool-1", Entry: entry, Version: p3InstanceVersion, ObservedAt: now}}
	returnFacts.EffectEvidence = []agent.Evidence{{Source: "p3-fake-effect", TestID: "effect-1", Entry: entry, Version: p3InstanceVersion, ObservedAt: now}}
	returnFacts.UnknownScopes = []string{"scope-unresolved"}
	returnFacts.ObservedAt = now

	fake := &p3BlockingFactsAgent{started: make(chan struct{}, 1), returnFacts: returnFacts}
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{inst.ID: fake})
	b := p2Backend(t, f,
		workbench.WithGlobalDir(globalDir),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDriverBoot(boot, []discovery.Instance{inst}),
	)
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "P3 取消后事实映射"}); err != nil {
		t.Fatalf("submit-input: %v", err)
	}
	runID, runState := p2CurrentRun(t, f, "ws-1")
	step := p2StepByKind(t, runState, engine.StepKindInitial)
	p3WaitRunningStarted(t, f, fake.started, runID, step.ID)

	// 运行中第一次读：无 StopFacts（或尚未观测停止），停止字段必须全零/未证实，不能显示已停止。
	liveBefore, claimsBefore, _, _, _ := b.M3StepDetail(runID, p2AnalystMember, step.ID, engine.DetailFilterAll, 1, 50)
	if liveBefore.Status != "running" || liveBefore.CancelRequested {
		t.Fatalf("取消前详情应为运行中且 CancelRequested=false：%+v", liveBefore)
	}
	if liveBefore.ProcessTreeReaped || liveBefore.ClosedOutputs || liveBefore.ToolsStopped || liveBefore.EffectsStopped ||
		liveBefore.ToolsUnknown || liveBefore.EffectsUnknown ||
		len(liveBefore.UnknownTools) != 0 || len(liveBefore.UnknownEffects) != 0 || len(liveBefore.UnknownScopes) != 0 {
		t.Fatalf("运行中/无 facts 时停止字段必须保守零/未证实：%+v", liveBefore)
	}
	if !claimsBefore.AllowCancel || strings.TrimSpace(claimsBefore.CancelReason) != "" {
		t.Fatalf("真实 running step 的 AllowCancel 应仍为 true 且无原因：%+v", claimsBefore)
	}
	if stopBefore := ui.EvaluateDetailStop(liveBefore); stopBefore.Stopped || stopBefore.SafeCancelled || stopBefore.Severity == "ok" {
		t.Fatalf("运行中/无 facts 不得显示已停止/安全取消：%+v", stopBefore)
	}
	if liveBefore.Caps != (agent.Caps{}) || claimsBefore.Caps != (agent.Caps{}) {
		t.Fatalf("Caps 仍应保守零（不把 discovery Caps 当 step 协商结果）：live=%+v claims=%+v", liveBefore.Caps, claimsBefore.Caps)
	}

	// 真实取消：Engine step.cancel → 取消上下文 → Fake 返回 facts → step cancelled。
	if err := b.Submit(ui.Command{Kind: "cancel", SessionID: "ws-1", Fields: map[string]string{"runId": runID}}); err != nil {
		t.Fatalf("cancel running step: %v", err)
	}
	p2WaitStep(t, f, runID, step.ID, engine.StepCancelled)

	epFinal := f.eng.Projection()
	finalStep := epFinal.Runs[runID].Steps[step.ID]
	if finalStep == nil || finalStep.Status != engine.StepCancelled || !finalStep.CancelRequested {
		t.Fatalf("取消后真实 step 应为 cancelled 且 CancelRequested=true：%+v", finalStep)
	}
	if finalStep.StopFacts == nil {
		t.Fatalf("Fake FactsAgent 返回的 StopFacts 应保留在 Step.StopFacts")
	}
	if !finalStep.StopFacts.Requested {
		t.Fatalf("Engine 应把 StopFacts.Requested 记为真实取消意图（CancelRequested=true）：%+v", finalStep.StopFacts)
	}
	if finalStep.StopFacts.ProvenStopped() {
		t.Fatalf("含 Unknown 的 facts 不得被算作 ProvenStopped：%+v", finalStep.StopFacts)
	}

	// 取消完成后第二次读同一查询：缓存签名（ep.Version + stat）必须变化并刷新到事实映射。
	live, claims, _, _, _ := b.M3StepDetail(runID, p2AnalystMember, step.ID, engine.DetailFilterAll, 1, 50)
	if live.Status != "cancelled" || !live.CancelRequested {
		t.Fatalf("取消后详情应为 cancelled 且 CancelRequested 真实：%+v", live)
	}
	if live.Abandoned {
		t.Fatalf("未放弃等待的取消不应显示 Abandoned：%+v", live)
	}
	if live.ProcessTreeReaped != returnFacts.ProcessTreeReaped || live.ClosedOutputs != returnFacts.ClosedOutputs {
		t.Fatalf("ProcessTreeReaped/ClosedOutputs 应原样映射 facts：live=%+v facts=%+v", live, returnFacts)
	}
	// ToolEvidence/EffectEvidence 非空但 Unknown 非空：Stopped 必须为 false，Unknown 标志/列表如实。
	if live.ToolsStopped || live.EffectsStopped {
		t.Fatalf("仍有 UnknownTools/UnknownEffects 时 ToolsStopped/EffectsStopped 必须为 false：%+v", live)
	}
	if !live.ToolsUnknown || !live.EffectsUnknown {
		t.Fatalf("UnknownTools/UnknownEffects 非空时 ToolsUnknown/EffectsUnknown 应为 true：%+v", live)
	}
	if !reflect.DeepEqual(live.UnknownTools, returnFacts.UnknownTools) ||
		!reflect.DeepEqual(live.UnknownEffects, returnFacts.UnknownEffects) ||
		!reflect.DeepEqual(live.UnknownScopes, returnFacts.UnknownScopes) {
		t.Fatalf("Unknown* 列表应逐项复制 facts：live=%+v facts=%+v", live, returnFacts)
	}
	if live.Caps != (agent.Caps{}) || claims.Caps != (agent.Caps{}) {
		t.Fatalf("Caps 仍应保守零：live=%+v claims=%+v", live.Caps, claims.Caps)
	}
	if claims.AllowCancel || strings.TrimSpace(claims.CancelReason) == "" {
		t.Fatalf("cancelled step 的取消应 disabled 且带原因：%+v", claims)
	}
	if claims.AllowRetry || strings.TrimSpace(claims.RetryReason) == "" ||
		claims.AllowRework || strings.TrimSpace(claims.ReworkReason) == "" {
		t.Fatalf("AllowRetry/AllowRework 仍必须 false 并带 P2 未接线原因：%+v", claims)
	}
	if !strings.Contains(claims.RetryReason, "尚未接线") || !strings.Contains(claims.ReworkReason, "尚未接线") {
		t.Fatalf("Retry/Rework 禁用原因应说明尚未接线：%+v", claims)
	}

	// UI 停止证明/动作 helper：未闭合 Unknown 时绝不显示已停止；重试/打回仍禁用并保留原因。
	stop := ui.EvaluateDetailStop(live)
	if stop.Stopped || stop.SafeCancelled || stop.Severity == "ok" || !stop.ConflictBlocked {
		t.Fatalf("含 Unknown 的 facts 不得显示已停止/安全取消：%+v", stop)
	}
	if !strings.Contains(stop.Label, "停止未证实") {
		t.Fatalf("停止状态标签应为「停止未证实」：%q", stop.Label)
	}
	if !strings.Contains(stop.WarningBanner, "取消已请求") || !strings.Contains(stop.WarningBanner, "停止未证实") {
		t.Fatalf("取消未证实停止应有警告横幅：%q", stop.WarningBanner)
	}
	actions := ui.AvailableDetailActions(live, claims)
	for _, id := range []string{ui.DetailActionCancel, ui.DetailActionRetry, ui.DetailActionRework} {
		btn, ok := p3FindAction(actions, id)
		if !ok || !btn.Disabled || strings.TrimSpace(btn.Reason) == "" {
			t.Fatalf("未证实停止后动作 %s 必须 disabled 并带原因：%+v", id, btn)
		}
	}
	retryBtn, _ := p3FindAction(actions, ui.DetailActionRetry)
	reworkBtn, _ := p3FindAction(actions, ui.DetailActionRework)
	if retryBtn.Reason != claims.RetryReason || reworkBtn.Reason != claims.ReworkReason {
		t.Fatalf("重试/打回禁用原因应来自 claims（未接线）：retry=%q rework=%q claims=%+v", retryBtn.Reason, reworkBtn.Reason, claims)
	}
	view := ui.BuildDetailView(live, claims)
	if view.Stop.Stopped || view.Stop.SafeCancelled || view.Stop.Severity == "ok" {
		t.Fatalf("BuildDetailView 不得把未证实停止显示为已停止：%+v", view.Stop)
	}
	if got := fake.requestCount(); got != 1 {
		t.Fatalf("取消路径 Fake FactsAgent 应恰好调用 1 次，实际 %d", got)
	}
}

// p3AssertNoFactsDetailHonest 断言无 facts 的详情停止字段保守零/未证实，且 UI 不显示已停止。
func p3AssertNoFactsDetailHonest(t *testing.T, label string, live ui.DetailLiveState, claims ui.DetailClaims) {
	t.Helper()
	if live.ProcessTreeReaped || live.ClosedOutputs || live.ToolsStopped || live.EffectsStopped ||
		live.ToolsUnknown || live.EffectsUnknown ||
		len(live.UnknownTools) != 0 || len(live.UnknownEffects) != 0 || len(live.UnknownScopes) != 0 {
		t.Fatalf("%s: 无 facts 时停止字段必须保守零/未证实：%+v", label, live)
	}
	if live.Caps != (agent.Caps{}) || claims.Caps != (agent.Caps{}) {
		t.Fatalf("%s: Caps 仍应保守零：live=%+v claims=%+v", label, live.Caps, claims.Caps)
	}
	if claims.AllowCancel || claims.AllowRetry || claims.AllowRework {
		t.Fatalf("%s: 不应放开 cancel/retry/rework：%+v", label, claims)
	}
	if strings.TrimSpace(claims.CancelReason) == "" || strings.TrimSpace(claims.RetryReason) == "" || strings.TrimSpace(claims.ReworkReason) == "" {
		t.Fatalf("%s: 禁用动作必须有真实原因：%+v", label, claims)
	}
	stop := ui.EvaluateDetailStop(live)
	if stop.Stopped || stop.SafeCancelled || stop.Severity == "ok" || !stop.ConflictBlocked {
		t.Fatalf("%s: 无 facts 不得显示已停止/安全取消：%+v", label, stop)
	}
	if !strings.Contains(stop.Label, "停止未证实") {
		t.Fatalf("%s: 停止标签应为「停止未证实」：%q", label, stop.Label)
	}
	actions := ui.AvailableDetailActions(live, claims)
	for _, id := range []string{ui.DetailActionCancel, ui.DetailActionRetry, ui.DetailActionRework} {
		btn, ok := p3FindAction(actions, id)
		if !ok || !btn.Disabled || strings.TrimSpace(btn.Reason) == "" {
			t.Fatalf("%s: 动作 %s 必须 disabled 并带原因：%+v", label, id, btn)
		}
	}
	view := ui.BuildDetailView(live, claims)
	if view.Stop.Stopped || view.Stop.SafeCancelled || view.Stop.Severity == "ok" {
		t.Fatalf("%s: BuildDetailView 不得显示已停止：%+v", label, view.Stop)
	}
}

// TestP3FactsHonestWithoutFacts 锁定「无事实不伪造」：
//   - 普通 Agent（非 FactsAgent）正常完成且 ExitCode=0 → Step.StopFacts 为 nil，详情停止字段全零/未证实，
//     UI 不显示已停止（不能因退出码为 0 推断停止）；
//   - 普通 Agent 取消后（无 facts、ExitCode=0）→ StopFacts 仍为 nil，CancelRequested 真实但停止未证实，
//     重试/打回/取消仍禁用且带原因。
func TestP3FactsHonestWithoutFacts(t *testing.T) {
	newP3Backend := func(t *testing.T, fake agent.Agent) (*fixture, *workbench.Backend, *discovery.Instance) {
		t.Helper()
		entry := filepath.Join(t.TempDir(), "fake-dsh.cmd")
		inst := p3DSHInstance("inst-dsh", entry)
		cert := p3TestCert(t, "dsh", entry, p3InstanceVersion)
		globalDir := t.TempDir()
		boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, p3Perms())
		f := p3NewFixtureWithAgents(t, map[string]agent.Agent{inst.ID: fake})
		b := p2Backend(t, f,
			workbench.WithGlobalDir(globalDir),
			workbench.WithMissionRef("refs/heads/main"),
			workbench.WithDriverBoot(boot, []discovery.Instance{inst}),
		)
		if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
			t.Fatalf("open-workspace: %v", err)
		}
		return f, b, &inst
	}

	t.Run("ordinary agent completes with exit code zero and no facts", func(t *testing.T) {
		p3IsolateEnv(t)
		plain := &p3PlainAgent{final: "plain done"}
		f, b, _ := newP3Backend(t, plain)
		if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "无 facts 正常完成"}); err != nil {
			t.Fatalf("submit-input: %v", err)
		}
		runID, runState := p2CurrentRun(t, f, "ws-1")
		step := p2StepByKind(t, runState, engine.StepKindInitial)
		p2WaitStep(t, f, runID, step.ID, engine.StepDone)
		finalStep := f.eng.Projection().Runs[runID].Steps[step.ID]
		if finalStep == nil || finalStep.Status != engine.StepDone {
			t.Fatalf("普通 Agent 正常完成后 step 应为 done：%+v", finalStep)
		}
		if finalStep.StopFacts != nil {
			t.Fatalf("普通 Agent（非 FactsAgent）完成后 Step.StopFacts 必须为 nil（不因 ExitCode=0 伪造事实）：%+v", finalStep.StopFacts)
		}
		if finalStep.CancelRequested {
			t.Fatalf("正常完成不应有 CancelRequested：%+v", finalStep)
		}
		live, claims, _, _, _ := b.M3StepDetail(runID, p2AnalystMember, step.ID, engine.DetailFilterAll, 1, 50)
		if live.Status != "completed" {
			t.Fatalf("普通 Agent 完成后详情状态应为 completed：%+v", live)
		}
		p3AssertNoFactsDetailHonest(t, "正常完成 ExitCode=0 无 facts", live, claims)
		if got := plain.calls.Load(); got != 1 {
			t.Fatalf("普通 Agent 应恰好调用 1 次，实际 %d", got)
		}
		if _, ok := b.M3StepPrompt(runID, step.ID); !ok {
			t.Fatalf("普通 Agent 完成后的 sealed prompt 应仍可读")
		}
	})

	t.Run("ordinary agent cancelled with exit code zero and no facts", func(t *testing.T) {
		p3IsolateEnv(t)
		plain := &p3PlainBlockingAgent{started: make(chan struct{}, 1)}
		f, b, _ := newP3Backend(t, plain)
		if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "无 facts 取消"}); err != nil {
			t.Fatalf("submit-input: %v", err)
		}
		runID, runState := p2CurrentRun(t, f, "ws-1")
		step := p2StepByKind(t, runState, engine.StepKindInitial)
		p3WaitRunningStarted(t, f, plain.started, runID, step.ID)
		if err := b.Submit(ui.Command{Kind: "cancel", SessionID: "ws-1", Fields: map[string]string{"runId": runID}}); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		p2WaitStep(t, f, runID, step.ID, engine.StepCancelled)
		finalStep := f.eng.Projection().Runs[runID].Steps[step.ID]
		if finalStep == nil || finalStep.Status != engine.StepCancelled || !finalStep.CancelRequested {
			t.Fatalf("取消后普通 Agent 步骤应为 cancelled/CancelRequested：%+v", finalStep)
		}
		if finalStep.StopFacts != nil {
			t.Fatalf("普通 Agent 取消后无 facts 时 Step.StopFacts 必须为 nil：%+v", finalStep.StopFacts)
		}
		live, claims, _, _, _ := b.M3StepDetail(runID, p2AnalystMember, step.ID, engine.DetailFilterAll, 1, 50)
		if live.Status != "cancelled" || !live.CancelRequested || live.Abandoned {
			t.Fatalf("取消后详情应为 cancelled、CancelRequested=true、无 Abandoned：%+v", live)
		}
		p3AssertNoFactsDetailHonest(t, "取消 ExitCode=0 无 facts", live, claims)
		stop := ui.EvaluateDetailStop(live)
		if !strings.Contains(stop.WarningBanner, "取消已请求") || !strings.Contains(stop.WarningBanner, "停止未证实") {
			t.Fatalf("取消已请求但无 facts 应显示未证实警告：%+v", stop)
		}
		if got := plain.calls.Load(); got != 1 {
			t.Fatalf("普通 Agent 应恰好调用 1 次，实际 %d", got)
		}
	})
}
