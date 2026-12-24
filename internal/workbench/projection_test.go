package workbench_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/store"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

// TestBackendProjectionMapsRealEngineSession 用真实 store + 真实临时 Git 仓库 + 脚本化 Runner
// 经真实 Engine 命令创建会话并完成两个成员的工作包步骤，断言 Backend.Projection 只读映射
// 与 Engine 投影一致、未注入工作区/发现时控制面为空、角色模板来自真实内置模板、停证/Caps/Final
// 不伪造，且 UI 控制器只读消费不 panic。
func TestBackendProjectionMapsRealEngineSession(t *testing.T) {
	f := newFixture(t)
	f.start()
	stepC1, stepC2 := f.completeTwoPackages()

	ep := f.eng.Projection()
	if ep.RunID != f.runID || len(ep.Sessions) != 1 || len(ep.Runs) != 1 {
		t.Fatalf("前置：真实 Engine 投影应只有本会话与本 run，实际 ep.RunID=%q sessions=%d runs=%d", ep.RunID, len(ep.Sessions), len(ep.Runs))
	}
	epSess, ok := ep.Sessions[f.sessionID]
	if !ok {
		t.Fatalf("前置：Engine 投影缺少会话 %s", f.sessionID)
	}
	epRun, ok := ep.Runs[f.runID]
	if !ok {
		t.Fatalf("前置：Engine 投影缺少 run %s", f.runID)
	}
	if epRun.State != "idle" {
		t.Fatalf("前置：两个写步骤完成后真实 run.State 应为 idle，实际 %q", epRun.State)
	}
	if got := f.runnerHits.Load(); got != 2 {
		t.Fatalf("前置：两次工作包步骤应各调用一次脚本 Runner，实际 %d 次", got)
	}
	for _, stepID := range []string{stepC1, stepC2} {
		st := epRun.Steps[stepID]
		if st == nil || st.Status != engine.StepDone || st.Final == "" {
			t.Fatalf("前置：步骤 %s 应已真实完成并带 Final，实际 %+v", stepID, st)
		}
	}

	p := f.backend.Projection()
	// 未注入 WithWorkspaces/WithDiscovery：工作区/最近目录/发现/通知保持空，不伪造。
	if len(p.Workspaces) != 0 || len(p.RecentWorkspaces) != 0 || p.Notice != "" ||
		!reflect.DeepEqual(p.Discovery, ui.DiscoveryProjection{}) {
		t.Fatalf("未注入的控制面字段应保持空：%+v", p)
	}
	// P2：RoleTemplates 由真实 roles.LoadAll 从内置模板加载（无用户/工作区覆盖）。
	if len(p.RoleTemplates) != 3 {
		t.Fatalf("RoleTemplates 应来自真实 roles.LoadAll 的三个内置模板，实际 %+v", p.RoleTemplates)
	}
	for _, want := range []string{"analyst", "coder", "reviewer"} {
		found := false
		for _, rt := range p.RoleTemplates {
			if rt.ID != want {
				continue
			}
			found = true
			if !rt.Enabled || rt.Error != "" || rt.Source != "builtin" {
				t.Fatalf("内置角色 %s 应为 Enabled=true、Source=builtin、无 Error：%+v", want, rt)
			}
		}
		if !found {
			t.Fatalf("RoleTemplates 缺少内置角色 %s：%+v", want, p.RoleTemplates)
		}
	}
	if p.ActiveSessionID != f.sessionID {
		t.Fatalf("ActiveSessionID 应指向 Engine 活动 run 所属会话 %q，实际 %q", f.sessionID, p.ActiveSessionID)
	}
	if len(p.Sessions) != 1 {
		t.Fatalf("Sessions 应只含真实 Engine 的 1 个会话，实际 %d 个", len(p.Sessions))
	}
	s := p.Sessions[0]
	if s.ID != epSess.ID || s.Dir != epSess.Dir || s.Frozen != epSess.Frozen || s.DefaultRole != epSess.DefaultRole || s.Closed != epSess.Closed {
		t.Fatalf("会话字段应与 Engine 投影一致：got=%+v ep=%+v", s, epSess)
	}
	if !s.Frozen || s.DefaultRole != "coder" {
		t.Fatalf("真实冻结会话应映射为 Frozen=true、DefaultRole=coder：%+v", s)
	}
	// 默认角色 member：coder.coder 不存在 → 排序后首个 coder 角色成员 coder.c1。
	if s.Model != "fixture-model" {
		t.Fatalf("Model 应从 coder.c1 冻结角色 pick 选择映射为 fixture-model，实际 %q", s.Model)
	}
	if s.DriverID != "fixture-driver" {
		t.Fatalf("DriverID 应从 coder.c1 绑定映射为 fixture-driver，实际 %q", s.DriverID)
	}
	wantBackendSess := epSess.Bindings["coder.c1"].BackendSessionID
	if wantBackendSess != "sess-coder.c1" {
		t.Fatalf("前置：脚本步骤完成后 coder.c1 绑定应写回 sess-coder.c1，实际 %q", wantBackendSess)
	}
	if s.BackendSessID != wantBackendSess {
		t.Fatalf("BackendSessID 应与默认成员绑定一致：got=%q want=%q", s.BackendSessID, wantBackendSess)
	}
	if s.FrozenSummary == "" || !strings.Contains(s.FrozenSummary, "冻结规则") || !strings.Contains(s.FrozenSummary, "coder") {
		t.Fatalf("FrozenSummary 应如实概括冻结规则与默认角色，实际 %q", s.FrozenSummary)
	}

	if s.Run == nil {
		t.Fatal("会话选择了真实 run，Run 不应为 nil")
	}
	if s.Run.RunID != epRun.ID || s.Run.RunID != f.runID {
		t.Fatalf("Run.RunID 应为真实 run %q，实际 %q", epRun.ID, s.Run.RunID)
	}
	// 两个步骤已完成、run 未 Finished/NeedsHuman → Engine deriveRunState 为 idle；不得标 running/completed。
	if s.Run.Status != "idle" || s.Run.Status == "running" {
		t.Fatalf("Run.Status 应按真实事实映射为 idle（非 running），实际 %q", s.Run.Status)
	}
	if s.Run.Final != "" {
		t.Fatalf("Run.Final 必须留空：不得把某一步的 Final 合成为群聊答案，实际 %q", s.Run.Final)
	}
	if s.Run.Caps != (agent.Caps{}) {
		t.Fatalf("Run.Caps 必须全 false（Engine 不保存 driver 协商能力），实际 %+v", s.Run.Caps)
	}
	if s.Run.Stopped || s.Run.ProcessTreeReaped || s.Run.OutputsClosed || s.Run.ToolsStopped || s.Run.EffectsStopped || s.Run.StopEvidence != "" {
		t.Fatalf("P1a 停止事实必须保守留零，不得伪造已停止/已证实：%+v", s.Run)
	}
	if s.Run.ExitCode != 0 || s.Run.HasExitCode {
		t.Fatalf("RunState 无统一退出码，ExitCode/HasExitCode 应保持零值：exit=%d has=%v", s.Run.ExitCode, s.Run.HasExitCode)
	}
	if len(s.Run.Events) != 0 {
		t.Fatalf("P1a 不合成 run 级事件摘要（成员事件按成员读取），实际 %d 条", len(s.Run.Events))
	}
	if s.Run.Model != "" || s.Run.Driver != "" || s.Run.DriverID != "" {
		t.Fatalf("多成员 run 没有单一模型/驱动，应留空不猜：%+v", s.Run)
	}
	if s.Run.Err != epRun.Reason {
		t.Fatalf("Run.Err 应映射真实 run.Reason=%q，实际 %q", epRun.Reason, s.Run.Err)
	}

	// 只读边界：不实现 legacy 的 M3FeedMessages/M3RunPrompt 与任何 step 动作能力；
	// P1b 读侧通过新的权威 M3SessionFeed/M3StepPrompt/M3StepDetail 提供只读能力（见 p1b_test.go）。
	if _, ok := any(f.backend).(interface{ M3FeedMessages(string) []ui.Message }); ok {
		t.Fatal("不应实现 legacy 历史 feed 提供者 M3FeedMessages")
	}
	if _, ok := any(f.backend).(interface{ M3RunPrompt(string) (string, bool) }); ok {
		t.Fatal("不应实现 run 级 prompt 提供者 M3RunPrompt")
	}
	if _, ok := any(f.backend).(interface{ SubmitDetailAction(ui.DetailCommand) error }); ok {
		t.Fatal("只读适配不应实现 step 动作能力")
	}

	// M1 控制器只读消费：冻结会话、Run 存在、停止未证实、无可用动作。
	cv := ui.NewController(f.backend).View()
	if cv.ActiveSessionID != f.sessionID || cv.ActiveSession == nil {
		t.Fatalf("M1 View 应指向活动会话 %q：%+v", f.sessionID, cv)
	}
	if cv.Workspace != f.repo || !cv.ActiveSession.Frozen || !cv.ActiveSession.SelectorsLocked || !cv.RoleSelectorsReadOnly {
		t.Fatalf("M1 View 应反映冻结会话与只读选择器：workspace=%q session=%+v readOnly=%v", cv.Workspace, cv.ActiveSession, cv.RoleSelectorsReadOnly)
	}
	if cv.ActiveSession.Run.RunID != f.runID || cv.ActiveSession.Run.Status != "idle" || cv.ActiveSession.Run.StopProven {
		t.Fatalf("M1 View 的运行状态应来自真实投影且未证实停止：%+v", cv.ActiveSession.Run)
	}
	if cv.Notice != "" {
		t.Fatalf("P1a 不应伪造通知，实际 %q", cv.Notice)
	}

	// M3 控制器只读消费：冻结事实可见；群聊只展示真实 Engine 生产 feed 的两条成员结果与成员徽标
	// （不得出现本地回显或合成 Final），运行页按钮仍全部 disabled 并带原因。
	// 不依赖 M3Controller 构造时是否初始化 ChatRunID（HEAD 与恢复归档任务版本不同）；
	// 路由后的 ChatRunID 断言见 TestBackendM3ControllerReadsPersistedDetail 的 OpenMember 路径。
	mv := ui.NewM3Controller(f.backend).View()
	if mv.ActiveSessionID != f.sessionID || !mv.Frozen || mv.Running {
		t.Fatalf("M3 View 应反映冻结会话与非运行 run：active=%q frozen=%v running=%v", mv.ActiveSessionID, mv.Frozen, mv.Running)
	}
	if len(mv.Bubbles) != 2 || len(mv.Members) != 2 {
		t.Fatalf("M3 View 应只展示真实 Engine 生产 feed 的 2 条结果与 2 个成员：bubbles=%d members=%d", len(mv.Bubbles), len(mv.Members))
	}
	for _, b := range mv.Bubbles {
		if b.Message.Kind != engine.KindCoderFact || !strings.HasPrefix(b.Message.ID, "feed-result-step-pkg-") || strings.HasPrefix(b.Message.ID, "engine-run-") {
			t.Fatalf("群聊内容必须来自真实 feed，不得合成 Final/本地回显：%+v", b.Message)
		}
	}
	for _, b := range mv.Buttons {
		if !b.Disabled || b.Reason == "" {
			t.Fatalf("运行页按钮应全部 disabled 且带原因（P1a 不执行动作）：%+v", b)
		}
	}
	if mv.Notice != "" {
		t.Fatalf("P1a M3 View 不应伪造通知，实际 %q", mv.Notice)
	}

	t.Run("empty engine", func(t *testing.T) {
		root := t.TempDir()
		st, err := store.Open(root)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer st.Close()
		eng, err := engine.New(st, engine.RunnerFunc(func(context.Context, engine.StepSpec, func(engine.StepEvent)) (engine.StepResult, error) {
			return engine.StepResult{Err: errors.New("空引擎不应调用 Runner")}, errors.New("空引擎不应调用 Runner")
		}))
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()
		b, err := workbench.New(eng, root)
		if err != nil {
			t.Fatalf("workbench.New: %v", err)
		}
		p := b.Projection()
		if p.ActiveSessionID != "" || len(p.Sessions) != 0 {
			t.Fatalf("无会话时 Projection 应为空且不 panic：%+v", p)
		}
		if cv := ui.NewController(b).View(); cv.ActiveSessionID != "" || cv.ActiveSession != nil || len(cv.Sessions) != 0 {
			t.Fatalf("无会话时 M1 View 应为空且不 panic：%+v", cv)
		}
		if mv := ui.NewM3Controller(b).View(); mv.ActiveSessionID != "" || len(mv.Bubbles) != 0 || len(mv.Buttons) != 0 {
			t.Fatalf("无会话时 M3 View 应为空且不 panic：%+v", mv)
		}
		if live, claims, items := b.M3SessionDetail("", "coder.c1"); !reflect.DeepEqual(live, ui.DetailLiveState{}) || !reflect.DeepEqual(claims, ui.DetailClaims{}) || len(items) != 0 {
			t.Fatalf("无会话时详情查询应返回零值：live=%+v claims=%+v items=%d", live, claims, len(items))
		}
	})
}

// TestBackendProjectionSortsSessionsAndPicksActiveRunSession 验证多会话时 Sessions 按 ID 排序，
// 并把 Engine 当前活动 run 所属会话映射为 ActiveSessionID。
func TestBackendProjectionSortsSessionsAndPicksActiveRunSession(t *testing.T) {
	f := newFixture(t)
	f.start()
	f.completeTwoPackages()

	otherRules := agent.FrozenRules{
		ID: "fr-workbench-other", Merge: "work=manual,main=manual",
		Roles: []agent.FrozenRole{
			{RoleID: "coder", Member: "coder.x1", AgentID: "fixture", Prompt: "其它会话规则", Sandbox: "workspace-write", Approval: "never"},
		},
	}
	otherRunID := "run-workbench-other"
	f.startSession("sess-workbench-other", otherRunID, otherRules, []agent.SessionBinding{
		{Member: "coder.x1", AgentID: "fixture", Driver: "fixture-driver", SessionID: "backend-x1", Cwd: f.repo},
	})

	ep := f.eng.Projection()
	if ep.RunID != otherRunID {
		t.Fatalf("前置：后创建的会话 run 应成为 Engine 当前活动 run，实际 %q", ep.RunID)
	}
	p := f.backend.Projection()
	if len(p.Sessions) != 2 {
		t.Fatalf("两个真实会话应映射为 2 项，实际 %d", len(p.Sessions))
	}
	if p.Sessions[0].ID != "sess-workbench" || p.Sessions[1].ID != "sess-workbench-other" {
		t.Fatalf("Sessions 必须按 session ID 升序输出，实际 %q, %q", p.Sessions[0].ID, p.Sessions[1].ID)
	}
	if p.ActiveSessionID != "sess-workbench-other" {
		t.Fatalf("ActiveSessionID 应优先取活动 run 所属会话 sess-workbench-other，实际 %q", p.ActiveSessionID)
	}
	if p.Sessions[0].Run == nil || p.Sessions[0].Run.RunID != f.runID {
		t.Fatalf("旧会话仍应映射其真实 run %q：%+v", f.runID, p.Sessions[0].Run)
	}
	other := p.Sessions[1]
	if other.Run == nil || other.Run.RunID != otherRunID || other.Run.Status != "idle" {
		t.Fatalf("新会话应映射真实 run %q（idle）：%+v", otherRunID, other.Run)
	}
	if other.Frozen != true || other.DefaultRole != "coder" || other.Model != "" || other.DriverID != "fixture-driver" || other.BackendSessID != "backend-x1" {
		t.Fatalf("新会话默认成员事实推导错误（follow 模型应留空）：%+v", other)
	}
}

// TestBackendProjectionTracksEngineStateChanges 验证 Projection 不缓存旧事实：步骤运行中映射
// running 且停止事实仍保守留零，完成后再取到新状态与新写回的后端会话绑定。
func TestBackendProjectionTracksEngineStateChanges(t *testing.T) {
	hits := &atomic.Int64{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	f := newFixtureWithRunner(t, hits, gatedScriptedRunner(hits, started, release))
	f.start()

	p0 := f.backend.Projection()
	if len(p0.Sessions) != 1 || p0.Sessions[0].Run == nil || p0.Sessions[0].Run.Status != "idle" {
		t.Fatalf("未提交步骤前 run 应为 idle：%+v", p0.Sessions)
	}
	if p0.Sessions[0].BackendSessID != "backend-c1" {
		t.Fatalf("前置：启动前 coder.c1 绑定应为 backend-c1，实际 %q", p0.Sessions[0].BackendSessID)
	}

	stepID := f.submitPackage("WP-1", "coder.c1", "src/a.txt", "cmd-submit-wp-track")
	select {
	case <-started:
	case <-time.After(waitStepTimeout):
		t.Fatal("等待脚本 Runner 启动超时")
	}
	f.waitStep(f.runID, stepID, engine.StepRunning)

	pRunning := f.backend.Projection()
	run := pRunning.Sessions[0].Run
	if run == nil || run.RunID != f.runID || run.Status != "running" {
		t.Fatalf("步骤运行中 Projection 应映射 running：%+v", run)
	}
	if run.Caps != (agent.Caps{}) || run.Stopped || run.ProcessTreeReaped || run.OutputsClosed || run.ToolsStopped || run.EffectsStopped || run.StopEvidence != "" {
		t.Fatalf("运行中仍不得伪造 Caps 或停止事实：%+v", run)
	}
	if run.Final != "" || len(run.Events) != 0 {
		t.Fatalf("运行中不应合成 Final 或事件摘要：%+v", run)
	}
	if pRunning.Sessions[0].BackendSessID != "backend-c1" {
		t.Fatalf("步骤尚未完成时绑定不应提前变化，实际 %q", pRunning.Sessions[0].BackendSessID)
	}

	live, claims, items := f.backend.M3SessionDetail(f.runID, "coder.c1")
	if live.Status != "running" || live.RunID != f.runID || live.MemberID != "coder.c1" || live.StepID != f.runID+":coder.c1" || live.StepMemberID != "coder.c1" {
		t.Fatalf("步骤运行中成员详情 live 应映射 running 且路由稳定：%+v", live)
	}
	if live.ProcessTreeReaped || live.ClosedOutputs || live.ToolsStopped || live.EffectsStopped || live.CancelRequested || live.Abandoned {
		t.Fatalf("运行中不得伪造停止/取消/放弃事实：%+v", live)
	}
	assertReadOnlyClaims(t, "运行中详情", claims)
	if len(items) != 1 || items[0].Kind != "step.started" {
		t.Fatalf("运行中 events.jsonl 应只有 step.started 一条：%+v", items)
	}
	wantDetailItemsEqual(t, "运行中详情", items, f.directDetail(f.runID, "coder.c1").Items)

	close(release)
	f.waitStep(f.runID, stepID, engine.StepDone)

	epDone := f.eng.Projection()
	doneStep := epDone.Runs[f.runID].Steps[stepID]
	if doneStep == nil || doneStep.Final == "" {
		t.Fatalf("前置：步骤完成后应有真实 Final：%+v", doneStep)
	}
	pDone := f.backend.Projection()
	runDone := pDone.Sessions[0].Run
	if runDone == nil || runDone.RunID != f.runID {
		t.Fatalf("完成后 Projection 仍应映射真实 run：%+v", runDone)
	}
	if runDone.Status == "running" || runDone.Status != "idle" {
		t.Fatalf("步骤完成后 run 应回到 idle，不得保留旧 running：%q", runDone.Status)
	}
	if runDone.Final != "" {
		t.Fatalf("步骤 Final 非空也不得合成为 run Final，实际 %q", runDone.Final)
	}
	if pDone.Sessions[0].BackendSessID != "sess-coder.c1" {
		t.Fatalf("步骤完成后 Projection 应读到新写回的 coder.c1 绑定 sess-coder.c1，实际 %q", pDone.Sessions[0].BackendSessID)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("只读投影不应额外调用 Runner，实际调用 %d 次", got)
	}
}

// TestBackendCancelRequestedFromRealCancel 验证取消事实只来自真实 Engine cancel 命令：
// 运行中取消且停止未证实时，run 保守映射为 cancelling（不置 StopProven、不放开新写者），
// 成员详情如实映射 CancelRequested/Status，事件仍从持久 events.jsonl 读取且与 DetailReader 一致。
func TestBackendCancelRequestedFromRealCancel(t *testing.T) {
	hits := &atomic.Int64{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	f := newFixtureWithRunner(t, hits, gatedScriptedRunner(hits, started, release))
	f.start()

	stepID := f.submitPackage("WP-1", "coder.c1", "src/a.txt", "cmd-submit-wp-cancel")
	select {
	case <-started:
	case <-time.After(waitStepTimeout):
		t.Fatal("等待脚本 Runner 启动超时")
	}
	f.waitStep(f.runID, stepID, engine.StepRunning)
	liveBefore, _, itemsBefore := f.backend.M3SessionDetail(f.runID, "coder.c1")
	if liveBefore.Status != "running" || liveBefore.CancelRequested {
		t.Fatalf("取消前 live 应为 running 且尚未请求取消：%+v", liveBefore)
	}
	if len(itemsBefore) != 1 || itemsBefore[0].Kind != "step.started" {
		t.Fatalf("取消前应只有 step.started 事件：%+v", itemsBefore)
	}
	if got := f.backend.Projection().Sessions[0].Run.Status; got != "running" {
		t.Fatalf("取消前 run 应映射 running，实际 %q", got)
	}

	res, err := f.eng.Cancel(f.runID, stepID, "cmd-cancel-step")
	if err != nil || !res.Accepted || res.StepID != stepID {
		t.Fatalf("真实 Engine cancel 命令应被接受：res=%+v err=%v", res, err)
	}
	f.waitStep(f.runID, stepID, engine.StepCancelled)

	epRun := f.eng.Projection().Runs[f.runID]
	epStep := epRun.Steps[stepID]
	if epStep == nil || epStep.Status != engine.StepCancelled || !epStep.CancelRequested {
		t.Fatalf("前置：步骤应已被 Engine 归约为 cancelled 且 CancelRequested：%+v", epStep)
	}
	if epStep.StopFacts != nil && epStep.StopFacts.ProvenStopped() {
		t.Fatalf("前置：该脚本取消没有完整停止证明：%+v", epStep.StopFacts)
	}

	p := f.backend.Projection()
	run := p.Sessions[0].Run
	if run == nil || run.RunID != f.runID {
		t.Fatalf("取消后仍应映射真实 run：%+v", run)
	}
	if run.Status != "cancelling" {
		t.Fatalf("已取消但停止未证实的 run 必须保守映射为 cancelling，实际 %q", run.Status)
	}
	if run.Stopped || run.ProcessTreeReaped || run.OutputsClosed || run.ToolsStopped || run.EffectsStopped || run.StopEvidence != "" || run.Caps != (agent.Caps{}) {
		t.Fatalf("不得把未证实停止标为已停止或伪造 Caps：%+v", run)
	}

	cv := ui.NewController(f.backend).View()
	if cv.ActiveSession == nil || !cv.ActiveSession.Run.CancelRequested || cv.ActiveSession.Run.StopProven || cv.ActiveSession.Run.AllowNewWriter {
		t.Fatalf("M1 视图应显示取消已请求、停止未证实且不允许新写者：%+v", cv.ActiveSession)
	}
	if !strings.Contains(cv.ActiveSession.Run.CancelStatusText, "停止未证实") {
		t.Fatalf("M1 取消状态应说明停止未证实，实际 %q", cv.ActiveSession.Run.CancelStatusText)
	}
	mv := ui.NewM3Controller(f.backend).View()
	if !mv.Running || !strings.Contains(mv.StopBanner, "停止未证实") {
		t.Fatalf("M3 视图在 cancelling 下应提示停止未证实：running=%v banner=%q", mv.Running, mv.StopBanner)
	}

	live, claims, items := f.backend.M3SessionDetail(f.runID, "coder.c1")
	if live.Status != "cancelled" || !live.CancelRequested || live.Abandoned {
		t.Fatalf("取消后 live 应映射 cancelled、CancelRequested=true、Abandoned=false：%+v", live)
	}
	if live.ProcessTreeReaped || live.ClosedOutputs || live.ToolsStopped || live.EffectsStopped || live.ToolsUnknown || live.EffectsUnknown || live.Caps != (agent.Caps{}) {
		t.Fatalf("取消未证实停止时不得伪造停止/Unknown/Caps：%+v", live)
	}
	assertReadOnlyClaims(t, "取消后详情", claims)
	wantDetailItemsEqual(t, "取消后详情与 DetailReader", items, f.directDetail(f.runID, "coder.c1").Items)
	if len(items) != 2 || items[0].Kind != "step.started" || items[1].Kind != "step.cancelled" {
		t.Fatalf("取消后真实持久事件应为 step.started + step.cancelled：%+v", items)
	}
}

// TestBackendSameMemberRunningPreferredOverQueuedAndCancelTransitions 覆盖同成员多步骤（I3）与
// queued/cancelling 状态分支：A 运行中、B 同成员 queued 时详情必须取 A；取消 A 后（A cancelling、
// B 仍 queued，Runner 不响应 ctx）详情与 run 必须映射 cancelling 且不放开新写者；A 最终 cancelled
// 且停止未证实时无运行中步骤，回退到 queued 的 B，而 run 仍保守为 cancelling（未闭合取消优先）。
func TestBackendSameMemberRunningPreferredOverQueuedAndCancelTransitions(t *testing.T) {
	hits := &atomic.Int64{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	f := newFixtureWithRunner(t, hits, blockingScriptedRunner(hits, started, release))
	f.start()

	ids := f.submitPackageBatch(f.runID, "cmd-submit-wp-a-b", []agent.WorkPackage{
		{ID: "WP-A", Goal: "先执行 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		{ID: "WP-B", Goal: "后续排队 B", Owns: []string{"src/b.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	})
	if len(ids) != 2 {
		t.Fatalf("前置：应登记 A/B 两个步骤，实际 %d", len(ids))
	}
	stepA, stepB := ids[0], ids[1]
	select {
	case <-started:
	case <-time.After(waitStepTimeout):
		t.Fatal("等待 A 的脚本 Runner 启动超时")
	}
	f.waitStep(f.runID, stepA, engine.StepRunning)
	f.waitStep(f.runID, stepB, engine.StepQueued)

	// 阶段 1：A running（M3 详情必须取 A，不能被后登记的 queued B 覆盖）。
	live, claims, items := f.backend.M3SessionDetail(f.runID, "coder.c1")
	if live.Status != "running" || live.Meta.WorkPackage != "WP-A" || live.CancelRequested || live.Abandoned {
		t.Fatalf("同成员 A running + B queued 时代表步骤必须取 A（running/Meta WP-A），不能被 queued B 覆盖：%+v", live)
	}
	assertReadOnlyClaims(t, "A 运行中详情", claims)
	wantDetailItemsEqual(t, "A 运行中详情与 DetailReader", items, f.directDetail(f.runID, "coder.c1").Items)
	if len(items) != 1 || items[0].Kind != "step.started" {
		t.Fatalf("A 运行中应只有 A 的 step.started 事件（B 未启动）：%+v", items)
	}
	if run := f.backend.Projection().Sessions[0].Run; run == nil || run.RunID != f.runID || run.Status != "running" {
		t.Fatalf("A 运行中 run 应映射 running：%+v", run)
	}

	// 阶段 2：真实取消 A；blocking runner 不响应 ctx，A 停留在 StepCancelling，B 仍 queued。
	res, err := f.eng.Cancel(f.runID, stepA, "cmd-cancel-wp-a")
	if err != nil || !res.Accepted || res.StepID != stepA {
		t.Fatalf("真实 Engine cancel 应被接受：res=%+v err=%v", res, err)
	}
	f.waitStep(f.runID, stepA, engine.StepCancelling)
	f.waitStep(f.runID, stepB, engine.StepQueued)

	live2, claims2, items2 := f.backend.M3SessionDetail(f.runID, "coder.c1")
	if live2.Status != "cancelling" || live2.Meta.WorkPackage != "WP-A" || !live2.CancelRequested || live2.Abandoned {
		t.Fatalf("取消 A 后（A cancelling、B queued）详情必须仍取 A 并映射 cancelling/CancelRequested：%+v", live2)
	}
	assertReadOnlyClaims(t, "A 取消中详情", claims2)
	wantDetailItemsEqual(t, "A 取消中详情与 DetailReader", items2, f.directDetail(f.runID, "coder.c1").Items)
	if len(items2) != 1 || items2[0].Kind != "step.started" {
		t.Fatalf("A 取消中尚无终态事件，应仍只有 step.started：%+v", items2)
	}
	p2 := f.backend.Projection()
	run2 := p2.Sessions[0].Run
	if run2 == nil || run2.RunID != f.runID || run2.Status != "cancelling" {
		t.Fatalf("存在 cancelling 步骤时 run 必须保守映射 cancelling（即使仍有 queued 的 B）：%+v", run2)
	}
	if run2.Stopped || run2.ProcessTreeReaped || run2.OutputsClosed || run2.ToolsStopped || run2.EffectsStopped || run2.StopEvidence != "" || run2.Caps != (agent.Caps{}) || run2.Final != "" {
		t.Fatalf("取消中不得伪造停止/Caps/Final：%+v", run2)
	}
	cv := ui.NewController(f.backend).View()
	if cv.ActiveSession == nil || !cv.ActiveSession.Run.CancelRequested || cv.ActiveSession.Run.StopProven || cv.ActiveSession.Run.AllowNewWriter {
		t.Fatalf("M1 视图在 A 取消中应显示取消已请求、停止未证实且不允许新写者：%+v", cv.ActiveSession)
	}
	mv := ui.NewM3Controller(f.backend).View()
	if !mv.Running || !strings.Contains(mv.StopBanner, "停止未证实") {
		t.Fatalf("M3 视图在 cancelling 下应提示停止未证实：running=%v banner=%q", mv.Running, mv.StopBanner)
	}

	// 阶段 3：放行 Runner → A 被取消且停止未证实（成员锁阻断 B）；代表步骤回退 queued B，run 仍待闭合。
	close(release)
	f.waitStep(f.runID, stepA, engine.StepCancelled)
	f.waitStep(f.runID, stepB, engine.StepQueued)
	live3, claims3, items3 := f.backend.M3SessionDetail(f.runID, "coder.c1")
	if live3.Status != "queued" || live3.Meta.WorkPackage != "WP-B" || live3.CancelRequested || live3.Abandoned {
		t.Fatalf("A 已取消且无 running/cancelling 时代表步骤应回退 queued B：%+v", live3)
	}
	assertReadOnlyClaims(t, "A 取消后详情", claims3)
	wantDetailItemsEqual(t, "A 取消后详情与 DetailReader", items3, f.directDetail(f.runID, "coder.c1").Items)
	if len(items3) != 2 || items3[0].Kind != "step.started" || items3[1].Kind != "step.cancelled" {
		t.Fatalf("A 取消后真实持久事件应为 step.started + step.cancelled：%+v", items3)
	}
	p3 := f.backend.Projection()
	if run3 := p3.Sessions[0].Run; run3 == nil || run3.Status != "cancelling" {
		t.Fatalf("A 已取消但停止未证实，未闭合取消优先于 queued B，run 仍应 cancelling：%+v", run3)
	}
}

// TestBackendAbandonStopMapsConservatively 用真实 CmdAbandonStop 在步骤运行中放弃等待：
// Engine 的 NeedsHuman=false 且 deriveRunState 归约 idle；Backend 必须保守映射 cancelling，
// M1 AllowNewWriter=false、M3 显示停止未证实，详情 Abandoned=true、Status=abandoned，items 来自真实持久事件。
func TestBackendAbandonStopMapsConservatively(t *testing.T) {
	hits := &atomic.Int64{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	f := newFixtureWithRunner(t, hits, gatedScriptedRunner(hits, started, release))
	f.start()

	stepID := f.submitPackage("WP-1", "coder.c1", "src/a.txt", "cmd-submit-wp-abandon")
	select {
	case <-started:
	case <-time.After(waitStepTimeout):
		t.Fatal("等待脚本 Runner 启动超时")
	}
	f.waitStep(f.runID, stepID, engine.StepRunning)

	payload, err := json.Marshal(engine.ConfirmAbandon{Confirmed: true, Reason: "等待过久，用户显式放弃等待", Actor: "user", StepID: stepID})
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.eng.Submit(engine.Command{ID: "cmd-abandon-stop", RunID: f.runID, Kind: engine.CmdAbandonStop, Payload: payload})
	if err != nil || !res.Accepted || res.Status != "abandoned" || res.StepID != stepID {
		t.Fatalf("真实 CmdAbandonStop 应被接受：res=%+v err=%v", res, err)
	}
	f.waitStep(f.runID, stepID, engine.StepAbandoned)

	epRun := f.eng.Projection().Runs[f.runID]
	if epRun.NeedsHuman {
		t.Fatalf("前置：CmdAbandonStop 不设 NeedsHuman，实际 needsHuman=true：%+v", epRun)
	}
	if epRun.State != "idle" {
		t.Fatalf("前置：Engine deriveRunState 对 StepAbandoned 应归约 idle（这正是必须由适配层保守处理的原因），实际 %q", epRun.State)
	}
	if len(epRun.Abandonments) == 0 || epRun.Steps[stepID] == nil || epRun.Steps[stepID].Status != engine.StepAbandoned {
		t.Fatalf("前置：应已持久化 Abandonment 且步骤为 abandoned：abandonments=%+v step=%+v", epRun.Abandonments, epRun.Steps[stepID])
	}

	p := f.backend.Projection()
	run := p.Sessions[0].Run
	if run == nil || run.RunID != f.runID {
		t.Fatalf("放弃等待后仍应映射真实 run：%+v", run)
	}
	if run.Status != "cancelling" {
		t.Fatalf("已放弃等待/停止未证实的 run 不得映射 idle，必须保守为 cancelling：%q", run.Status)
	}
	if run.Stopped || run.ProcessTreeReaped || run.OutputsClosed || run.ToolsStopped || run.EffectsStopped || run.StopEvidence != "" || run.Caps != (agent.Caps{}) || run.Final != "" {
		t.Fatalf("放弃等待不得伪造停止/Caps/Final：%+v", run)
	}
	cv := ui.NewController(f.backend).View()
	if cv.ActiveSession == nil || cv.ActiveSession.Run.AllowNewWriter || cv.ActiveSession.Run.StopProven || !cv.ActiveSession.Run.CancelRequested || !strings.Contains(cv.ActiveSession.Run.CancelStatusText, "停止未证实") {
		t.Fatalf("M1 视图对放弃等待必须显示停止未证实且不放开新写者：%+v", cv.ActiveSession)
	}
	mv := ui.NewM3Controller(f.backend).View()
	if !mv.Running || !strings.Contains(mv.StopBanner, "停止未证实") {
		t.Fatalf("M3 视图对放弃等待应显示停止未证实：running=%v banner=%q", mv.Running, mv.StopBanner)
	}

	live, claims, items := f.backend.M3SessionDetail(f.runID, "coder.c1")
	if live.Status != "abandoned" || !live.Abandoned || live.CancelRequested {
		t.Fatalf("放弃等待后 live 应映射 abandoned + Abandoned=true（未请求取消则 CancelRequested=false）：%+v", live)
	}
	if live.ProcessTreeReaped || live.ClosedOutputs || live.ToolsStopped || live.EffectsStopped || live.ToolsUnknown || live.EffectsUnknown || live.Caps != (agent.Caps{}) {
		t.Fatalf("放弃等待未证实停止时不得伪造停止/Unknown/Caps：%+v", live)
	}
	assertReadOnlyClaims(t, "放弃等待详情", claims)
	wantDetailItemsEqual(t, "放弃等待详情与 DetailReader", items, f.directDetail(f.runID, "coder.c1").Items)
	if len(items) != 2 || items[0].Kind != "step.started" || items[1].Kind != "stop.abandoned" {
		t.Fatalf("放弃等待后真实持久事件应为 step.started + stop.abandoned：%+v", items)
	}

	c := ui.NewM3Controller(f.backend)
	c.OpenMember("coder.c1")
	vd := c.View()
	if !vd.DetailOpen || vd.DetailView.RunID != f.runID || vd.DetailView.MemberID != "coder.c1" {
		t.Fatalf("放弃等待成员详情路由错误：open=%v run=%q member=%q", vd.DetailOpen, vd.DetailView.RunID, vd.DetailView.MemberID)
	}
	if vd.DetailView.Stop.Stopped || vd.DetailView.Stop.SafeCancelled || !strings.Contains(vd.DetailView.Stop.Label, "放弃等待") || !strings.Contains(vd.DetailView.Stop.Label, "停止未证实") {
		t.Fatalf("放弃等待详情 Stop 标签应显示已放弃等待且停止未证实：%+v", vd.DetailView.Stop)
	}
	assertNoEnabledDetailActions(t, "放弃等待详情", vd.DetailView.Actions)
}

// TestBackendRunStatusFinishedAndNeedsHuman 覆盖 Finished→completed 与 NeedsHuman→needs-human 两个状态分支：
// 真实 run.finish 命令与真实失败步骤分别驱动，均不伪造停止证明/Final，详情状态按真实步骤映射。
func TestBackendRunStatusFinishedAndNeedsHuman(t *testing.T) {
	t.Run("finished", func(t *testing.T) {
		f := newFixture(t)
		f.start()
		f.completeTwoPackages()
		payload, err := json.Marshal(engine.FinishRunPayload{RunID: f.runID})
		if err != nil {
			t.Fatal(err)
		}
		res, err := f.eng.Submit(engine.Command{ID: "cmd-finish-run", RunID: f.runID, Kind: engine.CmdFinishRun, Payload: payload})
		if err != nil || !res.Accepted || res.Status != "finished" {
			t.Fatalf("真实 CmdFinishRun 应被接受：res=%+v err=%v", res, err)
		}
		epRun := f.eng.Projection().Runs[f.runID]
		if !epRun.Finished || epRun.State != "finished" {
			t.Fatalf("前置：run 应真实 Finished/State=finished：%+v", epRun)
		}
		p := f.backend.Projection()
		run := p.Sessions[0].Run
		if run == nil || run.RunID != f.runID || run.Status != "completed" {
			t.Fatalf("Finished run 应映射 completed：%+v", run)
		}
		if run.Final != "" || run.Stopped || run.ProcessTreeReaped || run.OutputsClosed || run.ToolsStopped || run.EffectsStopped || run.StopEvidence != "" || run.Caps != (agent.Caps{}) {
			t.Fatalf("Finished 映射不得合成 Final 或伪造停止/Caps：%+v", run)
		}
		cv := ui.NewController(f.backend).View()
		if cv.ActiveSession == nil || cv.ActiveSession.Run.Status != "completed" || cv.ActiveSession.Run.StopProven || cv.ActiveSession.Run.CancelRequested {
			t.Fatalf("M1 视图 Finished run 应为 completed 且未证实停止/未取消：%+v", cv.ActiveSession)
		}
		mv := ui.NewM3Controller(f.backend).View()
		if mv.Running {
			t.Fatalf("Finished run 不应标记为运行中：%+v", mv)
		}
		live, claims, _ := f.backend.M3SessionDetail(f.runID, "coder.c1")
		if live.Status != "completed" || live.CancelRequested || live.Abandoned {
			t.Fatalf("Finished run 的成员详情应映射 completed 且无取消/放弃：%+v", live)
		}
		assertReadOnlyClaims(t, "Finished 详情", claims)
	})

	t.Run("needs-human", func(t *testing.T) {
		hits := &atomic.Int64{}
		f := newFixtureWithRunner(t, hits, failingScriptedRunner(hits, "WP-FAIL"))
		f.start()
		stepID := f.submitPackage("WP-FAIL", "coder.c1", "src/x.txt", "cmd-submit-wp-fail")
		f.waitStep(f.runID, stepID, engine.StepFailed)

		epRun := f.eng.Projection().Runs[f.runID]
		if !epRun.NeedsHuman || epRun.State != "needs-human" || epRun.Reason == "" {
			t.Fatalf("前置：失败步骤应使 run needs-human 且带 Reason：state=%q needsHuman=%v reason=%q", epRun.State, epRun.NeedsHuman, epRun.Reason)
		}
		p := f.backend.Projection()
		run := p.Sessions[0].Run
		if run == nil || run.RunID != f.runID || run.Status != "needs-human" {
			t.Fatalf("NeedsHuman run 应映射 needs-human：%+v", run)
		}
		if run.Err != epRun.Reason || run.Final != "" || run.Stopped || run.ProcessTreeReaped || run.OutputsClosed || run.ToolsStopped || run.EffectsStopped || run.StopEvidence != "" || run.Caps != (agent.Caps{}) {
			t.Fatalf("needs-human 映射应取真实 Reason 且不伪造 Final/停止/Caps：%+v", run)
		}
		cv := ui.NewController(f.backend).View()
		if cv.ActiveSession == nil || cv.ActiveSession.Run.Status != "needs-human" || cv.ActiveSession.Run.StopProven {
			t.Fatalf("M1 视图 NeedsHuman run 应为 needs-human 且未证实停止：%+v", cv.ActiveSession)
		}
		mv := ui.NewM3Controller(f.backend).View()
		if mv.Running {
			t.Fatalf("needs-human run 不应标记为运行中：%+v", mv)
		}
		live, claims, items := f.backend.M3SessionDetail(f.runID, "coder.c1")
		if live.Status != "failed" || live.CancelRequested || live.Abandoned {
			t.Fatalf("失败步骤 live 应映射 failed 且无取消/放弃：%+v", live)
		}
		if live.ProcessTreeReaped || live.ClosedOutputs || live.ToolsStopped || live.EffectsStopped || live.ToolsUnknown || live.EffectsUnknown || live.Caps != (agent.Caps{}) {
			t.Fatalf("失败步骤不得伪造停止/Unknown/Caps：%+v", live)
		}
		assertReadOnlyClaims(t, "失败步骤详情", claims)
		wantDetailItemsEqual(t, "失败步骤详情与 DetailReader", items, f.directDetail(f.runID, "coder.c1").Items)
		if len(items) < 2 || items[len(items)-1].Kind != "step.failed" {
			t.Fatalf("失败步骤应落 step.failed 事件：%+v", items)
		}
	})
}

// TestBackendProjectionSmokeWithCanonicalMissionWorktree 用默认规范 MissionRef 走真实
// StartSession → initRunMission：验证 Engine 真实创建 coagents/<run>/mission 分支与 mission 工作树、
// 记录 BaseOID，Backend 仍能只读映射该 run 的投影与成员详情（补 M4 对规范流程的冒烟覆盖）。
func TestBackendProjectionSmokeWithCanonicalMissionWorktree(t *testing.T) {
	f := newFixture(t)
	f.missionRef = "" // 不传非规范引用：走 Engine 默认规范 MissionRef 派生与真实 mission 工作树创建
	f.start()

	epRun := f.eng.Projection().Runs[f.runID]
	wantRef := "refs/heads/coagents/" + f.runID + "/mission"
	if epRun.MissionRef != wantRef {
		t.Fatalf("规范 MissionRef 应派生为 %q，实际 %q", wantRef, epRun.MissionRef)
	}
	if epRun.MissionDir == "" || epRun.BaseOID == "" {
		t.Fatalf("规范 MissionRef 应真实创建 mission 工作树并记录基点：%+v", epRun)
	}
	if info, err := os.Stat(epRun.MissionDir); err != nil || !info.IsDir() {
		t.Fatalf("MissionDir 应真实存在：%q err=%v", epRun.MissionDir, err)
	}

	stepID := f.submitPackage("WP-1", "coder.c1", "src/a.txt", "cmd-submit-wp-canonical")
	f.waitStep(f.runID, stepID, engine.StepDone)

	p := f.backend.Projection()
	if len(p.Sessions) != 1 || p.Sessions[0].ID != f.sessionID || p.Sessions[0].Run == nil || p.Sessions[0].Run.RunID != f.runID || p.Sessions[0].Run.Status != "idle" {
		t.Fatalf("规范 MissionRef 下投影仍应映射真实会话/run/idle：%+v", p.Sessions)
	}
	live, claims, items := f.backend.M3SessionDetail(f.runID, "coder.c1")
	if live.RunID != f.runID || live.Status != "completed" || len(items) == 0 {
		t.Fatalf("规范 MissionRef 下成员详情应正常：live=%+v items=%d", live, len(items))
	}
	assertReadOnlyClaims(t, "规范 MissionRef 详情", claims)
	wantDetailItemsEqual(t, "规范 MissionRef 详情与 DetailReader", items, f.directDetail(f.runID, "coder.c1").Items)
}
