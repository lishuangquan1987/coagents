package workbench_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

// p2AnalystMember 是内置 analyst 模板经 roles.Freeze 后的默认成员 ID（roleID + "." + 默认本地成员 ID）。
const p2AnalystMember = "analyst.analyst"

func p2Backend(t *testing.T, f *fixture, opts ...workbench.Option) *workbench.Backend {
	t.Helper()
	all := []workbench.Option{workbench.WithDetailOptions(engine.DetailWithModelCaller(f.modelProbe))}
	all = append(all, opts...)
	b, err := workbench.New(f.eng, f.storeRoot, all...)
	if err != nil {
		t.Fatalf("workbench.New: %v", err)
	}
	return b
}

func p2FindSession(t *testing.T, p ui.Projection, id string) ui.SessionProjection {
	t.Helper()
	for _, s := range p.Sessions {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("Projection 缺少会话 %s：%+v", id, p.Sessions)
	return ui.SessionProjection{}
}

func p2HasSession(p ui.Projection, id string) bool {
	for _, s := range p.Sessions {
		if s.ID == id {
			return true
		}
	}
	return false
}

func p2RoleMap(templates []ui.RoleTemplateSummary) map[string]ui.RoleTemplateSummary {
	out := make(map[string]ui.RoleTemplateSummary, len(templates))
	for _, rt := range templates {
		out[rt.ID] = rt
	}
	return out
}

func p2AssertBuiltins(t *testing.T, templates []ui.RoleTemplateSummary) {
	t.Helper()
	m := p2RoleMap(templates)
	for _, id := range []string{"analyst", "coder", "reviewer"} {
		rt, ok := m[id]
		if !ok {
			t.Fatalf("RoleTemplates 缺少内置角色 %s：%+v", id, templates)
		}
		if !rt.Enabled || rt.Error != "" || rt.Source != "builtin" {
			t.Fatalf("内置角色 %s 应为 Enabled=true、Source=builtin、无 Error：%+v", id, rt)
		}
	}
}

// p2CurrentRun 返回会话最新登记的真实 run 与当前投影。
func p2CurrentRun(t *testing.T, f *fixture, sessionID string) (string, engine.RunState) {
	t.Helper()
	ep := f.eng.Projection()
	sess, ok := ep.Sessions[sessionID]
	if !ok {
		t.Fatalf("Engine 投影缺少会话 %s", sessionID)
	}
	if len(sess.RunIDs) == 0 {
		t.Fatalf("会话 %s 没有 run", sessionID)
	}
	runID := sess.RunIDs[len(sess.RunIDs)-1]
	run, ok := ep.Runs[runID]
	if !ok {
		t.Fatalf("Engine 投影缺少 run %s", runID)
	}
	return runID, run
}

func p2StepByKind(t *testing.T, run engine.RunState, kind string) *engine.Step {
	t.Helper()
	for _, id := range run.StepOrder {
		if s := run.Steps[id]; s != nil && s.Kind == kind {
			return s
		}
	}
	t.Fatalf("run %s 缺少 kind=%s 的 step：%v", run.ID, kind, run.StepOrder)
	return nil
}

func p2FeedByID(t *testing.T, msgs []ui.Message, id string) ui.Message {
	t.Helper()
	for _, m := range msgs {
		if m.ID == id {
			return m
		}
	}
	t.Fatalf("feed 缺少消息 %s：%+v", id, msgs)
	return ui.Message{}
}

// p2Gate 描述一个阻塞条件：prompt 含 token 的步骤在 started 报告后阻塞，直到 release 被关闭
// （不响应 ctx 取消，便于稳定观察真实 StepRunning/StepCancelling；由测试显式放行）。
type p2Gate struct {
	token   string
	release chan struct{}
}

// p2GatedRunner 在 continueAwareRunner 基础上按 p2Gate 阻塞匹配的步骤；其它步骤（含写包步骤）正常完成。
func p2GatedRunner(hits *atomic.Int64, started chan<- struct{}, gates ...p2Gate) engine.Runner {
	base := continueAwareRunner(hits)
	return engine.RunnerFunc(func(ctx context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		for _, g := range gates {
			if strings.Contains(spec.Prompt, g.token) {
				select {
				case started <- struct{}{}:
				default:
				}
				<-g.release
			}
		}
		return base.Run(ctx, spec, emit)
	})
}

// p2WaitTimeout 是 P2 测试正向等待的上限：共享机器上其他代理可能同时跑 engine/git 测试，
// 10s 的夹具等待会被外部负载拖超时；这只是等待容错，不放宽任何行为断言（失败仍报当前 status/reason）。
const p2WaitTimeout = 60 * time.Second

// p2WaitStep 等待步骤进入 want 状态：语义与 fixture.waitStep 相同（失败时报 status/reason/err），
// 仅等待上限更宽，避免共享机器负载导致的误报超时。
func p2WaitStep(t *testing.T, f *fixture, runID, stepID, want string) engine.Step {
	t.Helper()
	deadline := time.Now().Add(p2WaitTimeout)
	var last engine.Step
	found := false
	for time.Now().Before(deadline) {
		if run, ok := f.eng.Projection().Runs[runID]; ok {
			if s, ok := run.Steps[stepID]; ok {
				last, found = *s, true
				if s.Status == want {
					return *s
				}
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !found {
		t.Fatalf("等待步骤 %s 进入 %s 超时：run %s 中没有该步骤", stepID, want, runID)
	}
	t.Fatalf("等待步骤 %s 进入 %s 超时（当前 status=%s reason=%q err=%q）", stepID, want, last.Status, last.Reason, last.Err)
	return engine.Step{}
}

// TestP2ControlPlaneDraftsLifecycle 覆盖 P2 本地控制面（不写 Engine）：
// WithGlobalDir/WithWorkspaces/WithDiscovery 选项初值、open-workspace 校验与 Recent/Workspaces 去重、
// 草稿合并/排序/active、new-session 继承、set-default-role/model/driver 仅改草稿、对 Engine 冻结会话的
// 修改返回 ErrFrozenSession、close-draft、关闭草稿不可改/新草稿不复用 ID；全程 Engine 投影/Version/
// Runner/磁盘 run 目录不变；非 Git/不存在目录报错且本地状态不变。
func TestP2ControlPlaneDraftsLifecycle(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	globalDir := t.TempDir()
	disc := ui.DiscoveryProjection{
		Scanning: true, Epoch: 9, Status: "p2-discovery",
		Instances: []ui.DriverInstance{{
			ID: "inst-1", Vendor: "fixture", DriverID: "fixture-driver", Label: "Fixture",
			Missing: []string{"none"}, Models: []agent.ModelInfo{{ID: "m-1", Name: "M1"}},
		}},
	}
	b := p2Backend(t, f,
		workbench.WithGlobalDir(globalDir),
		workbench.WithWorkspaces(f.repo, f.repo, "   "),
		workbench.WithDiscovery(disc),
		workbench.WithMissionRef("refs/heads/main"),
	)

	p0 := b.Projection()
	if !reflect.DeepEqual(p0.Workspaces, []string{f.repo}) || !reflect.DeepEqual(p0.RecentWorkspaces, []string{f.repo}) {
		t.Fatalf("WithWorkspaces 应去空白/去重并同序初始化 Workspaces/Recent：%+v", p0)
	}
	if p0.ActiveSessionID != "" || len(p0.Sessions) != 0 {
		t.Fatalf("初始无会话时不应凭空产生草稿：%+v", p0)
	}
	if !reflect.DeepEqual(p0.Discovery, disc) {
		t.Fatalf("Discovery 应返回 option 注入值：got=%+v want=%+v", p0.Discovery, disc)
	}
	if p0.Notice != "" {
		t.Fatalf("初始 Notice 应为空，实际 %q", p0.Notice)
	}
	p2AssertBuiltins(t, p0.RoleTemplates)
	if len(p0.RoleTemplates) != 3 {
		t.Fatalf("无自定义模板时应恰为 3 个内置模板：%+v", p0.RoleTemplates)
	}

	// 返回的 Discovery/Workspaces/Recent 必须是副本：调用方修改不得污染 Backend。
	p0.Discovery.Instances[0].Missing[0] = "tampered"
	p0.Discovery.Instances[0].Models[0].ID = "tampered"
	p0.Workspaces[0] = "tampered"
	p0.RecentWorkspaces[0] = "tampered"
	if p := b.Projection(); !reflect.DeepEqual(p.Discovery, disc) || p.Workspaces[0] != f.repo || p.RecentWorkspaces[0] != f.repo {
		t.Fatalf("Projection 返回的控制面切片必须是深拷贝：%+v", p)
	}

	ep0 := f.eng.Projection()
	// open-workspace：trim + Clean，合法 Git 仓库；生成 ws-1 草稿，不创建 Engine 会话/run。
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: "  " + f.repo + string(os.PathSeparator) + "  "}); err != nil {
		t.Fatalf("open-workspace 合法仓库失败: %v", err)
	}
	p1 := b.Projection()
	if p1.ActiveSessionID != "ws-1" {
		t.Fatalf("open-workspace 后 ActiveSessionID 应为新草稿 ws-1，实际 %q", p1.ActiveSessionID)
	}
	if !reflect.DeepEqual(p1.Workspaces, []string{f.repo}) || !reflect.DeepEqual(p1.RecentWorkspaces, []string{f.repo}) {
		t.Fatalf("open-workspace 应去重并追加工作区/最近目录：%+v", p1)
	}
	if len(p1.Sessions) != 1 {
		t.Fatalf("此时应只有 1 个本地草稿，无 Engine 会话：%+v", p1.Sessions)
	}
	d1 := p2FindSession(t, p1, "ws-1")
	if d1.Dir != f.repo || d1.Frozen || d1.Closed || d1.Run != nil || d1.DefaultRole != "analyst" || d1.Model != "" || d1.DriverID != "" {
		t.Fatalf("新草稿字段错误（应 Frozen=false、无 Run、role=首个启用角色 analyst）：%+v", d1)
	}
	p2AssertBuiltins(t, p1.RoleTemplates)
	if !reflect.DeepEqual(ep0, f.eng.Projection()) {
		t.Fatalf("open-workspace 不得创建 Engine 会话/run 或改变 Engine 投影：\nbefore=%+v\nafter=%+v", ep0, f.eng.Projection())
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("草稿控制面操作不得触发 Runner，实际 %d", got)
	}
	if _, err := os.Stat(filepath.Join(f.storeRoot, "runs", "ws-1")); !os.IsNotExist(err) {
		t.Fatalf("草稿不得创建 Engine run 目录 runs/ws-1（stat err=%v）", err)
	}

	// new-session：第二个草稿 ws-2，创建序稳定，active 指向新草稿。
	if err := b.Submit(ui.Command{Kind: "new-session", Workspace: f.repo}); err != nil {
		t.Fatalf("new-session: %v", err)
	}
	p2 := b.Projection()
	if p2.ActiveSessionID != "ws-2" || len(p2.Sessions) != 2 || p2.Sessions[0].ID != "ws-1" || p2.Sessions[1].ID != "ws-2" {
		t.Fatalf("new-session 后应多出草稿 ws-2 且按创建序、active=ws-2：%+v", p2)
	}
	if s := p2FindSession(t, p2, "ws-2"); s.Frozen || s.Run != nil || s.Dir != f.repo || s.DefaultRole != "analyst" {
		t.Fatalf("第二个草稿字段错误：%+v", s)
	}

	// set-default-role/model/driver：只改未冻结草稿，Projection 反映；无 SessionID 时作用于 active。
	for _, cmd := range []ui.Command{
		{Kind: "set-default-role", SessionID: "ws-2", Role: "coder"},
		{Kind: "set-model", SessionID: "ws-2", Model: "model-x"},
		{Kind: "set-driver", SessionID: "ws-2", DriverID: "drv-y"},
		{Kind: "set-model", Model: "model-z"}, // active=ws-2
	} {
		if err := b.Submit(cmd); err != nil {
			t.Fatalf("Submit(%+v): %v", cmd, err)
		}
	}
	p3 := b.Projection()
	d2 := p2FindSession(t, p3, "ws-2")
	if d2.DefaultRole != "coder" || d2.Model != "model-z" || d2.DriverID != "drv-y" || d2.Frozen {
		t.Fatalf("草稿选择器修改应反映在 Projection（不改 Engine、不冻结）：%+v", d2)
	}
	if d1b := p2FindSession(t, p3, "ws-1"); d1b.DefaultRole != "analyst" || d1b.Model != "" {
		t.Fatalf("修改 ws-2 不得串改 ws-1：%+v", d1b)
	}

	// 真实 Engine 冻结会话：set-default-role/model/driver 与 close-draft 必须返回 ErrFrozenSession。
	f.start()
	epFrozen := f.eng.Projection()
	hitsBefore := hits.Load()
	for _, cmd := range []ui.Command{
		{Kind: "set-default-role", SessionID: f.sessionID, Role: "analyst"},
		{Kind: "set-model", SessionID: f.sessionID, Model: "other"},
		{Kind: "set-driver", SessionID: f.sessionID, DriverID: "other-driver"},
		{Kind: "close-draft", SessionID: f.sessionID},
	} {
		err := b.Submit(cmd)
		if !errors.Is(err, ui.ErrFrozenSession) {
			t.Fatalf("对 Engine 冻结会话执行 %q 应返回 ErrFrozenSession，实际 %v", cmd.Kind, err)
		}
	}
	if !reflect.DeepEqual(epFrozen, f.eng.Projection()) {
		t.Fatal("对冻结会话的拒绝修改不得改变 Engine 投影")
	}
	if got := hits.Load(); got != hitsBefore {
		t.Fatalf("拒绝修改不得触发 Runner：before=%d after=%d", hitsBefore, got)
	}
	p4 := b.Projection()
	if p4.ActiveSessionID != "ws-2" {
		t.Fatalf("本地 active 草稿优先于 Engine 活动会话：%q", p4.ActiveSessionID)
	}
	if !p4.Sessions[0].Frozen || p4.Sessions[0].ID != f.sessionID {
		t.Fatalf("Engine 会话应按 ID 排序并映射 Frozen=true：%+v", p4.Sessions)
	}

	// close-draft：草稿 Closed=true；重复 close 仍 nil；未知目标 nil；关闭草稿的选择器修改被拒绝。
	if err := b.Submit(ui.Command{Kind: "close-draft", SessionID: "ws-1"}); err != nil {
		t.Fatalf("close-draft ws-1: %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "close-draft"}); err != nil { // active=ws-2
		t.Fatalf("close-draft active: %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "close-draft", SessionID: "unknown-session"}); err != nil {
		t.Fatalf("close-draft 未知目标应 nil（与 LocalEngine 一致），实际 %v", err)
	}
	p5 := b.Projection()
	if !p2FindSession(t, p5, "ws-1").Closed || !p2FindSession(t, p5, "ws-2").Closed {
		t.Fatalf("close-draft 后草稿应 Closed=true：%+v", p5.Sessions)
	}
	if p5.ActiveSessionID != "ws-2" {
		t.Fatalf("close-draft 不应改 active：%q", p5.ActiveSessionID)
	}
	if err := b.Submit(ui.Command{Kind: "set-model", SessionID: "ws-2", Model: "must-not-apply"}); err == nil {
		t.Fatal("已关闭草稿不能修改选择器，应返回错误")
	}
	if err := b.Submit(ui.Command{Kind: "set-default-role", SessionID: "ws-1", Role: "coder"}); err == nil {
		t.Fatal("已关闭草稿不能修改默认角色，应返回错误")
	}
	if got := p2FindSession(t, b.Projection(), "ws-2"); got.Model != "model-z" || got.DefaultRole != "coder" {
		t.Fatalf("已关闭草稿的选择器不得被修改：%+v", got)
	}

	// 新草稿不复用已关闭草稿/Engine 会话 ID；已关闭草稿不把写角色选择带进新草稿（回落到首个启用角色）。
	if err := b.Submit(ui.Command{Kind: "new-session"}); err != nil {
		t.Fatalf("关闭后 new-session: %v", err)
	}
	p6 := b.Projection()
	if p6.ActiveSessionID != "ws-3" {
		t.Fatalf("新草稿应取未占用 ID ws-3（复用已关闭 ws-1/ws-2 是冲突）：%q", p6.ActiveSessionID)
	}
	d3 := p2FindSession(t, p6, "ws-3")
	if d3.Frozen || d3.Closed || d3.Dir != f.repo || d3.DefaultRole != "analyst" {
		t.Fatalf("关闭草稿后的新草稿应 Frozen=false、继承 Dir、回落 analyst 角色：%+v", d3)
	}
	if err := b.Submit(ui.Command{Kind: "set-default-role", SessionID: "", Role: "reviewer"}); err != nil {
		t.Fatalf("active 草稿设置角色: %v", err)
	}
	if got := p2FindSession(t, b.Projection(), "ws-3"); got.DefaultRole != "reviewer" {
		t.Fatalf("active 草稿角色应更新为 reviewer：%+v", got)
	}

	// 第二个真实 Git 仓库：Workspaces 追加、Recent 最近在前并去重、新草稿 Dir 跟随。
	repo2 := initTestRepo(t)
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: repo2}); err != nil {
		t.Fatalf("open-workspace repo2: %v", err)
	}
	p7 := b.Projection()
	if !reflect.DeepEqual(p7.Workspaces, []string{f.repo, repo2}) || !reflect.DeepEqual(p7.RecentWorkspaces, []string{repo2, f.repo}) {
		t.Fatalf("打开新仓库应追加 Workspaces、Recent 最近在前：workspaces=%v recent=%v", p7.Workspaces, p7.RecentWorkspaces)
	}
	if p7.ActiveSessionID != "ws-4" || p2FindSession(t, p7, "ws-4").Dir != repo2 {
		t.Fatalf("新仓库应生成 active 草稿 ws-4：%+v", p7)
	}
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
		t.Fatalf("重新打开 repo: %v", err)
	}
	p8 := b.Projection()
	if !reflect.DeepEqual(p8.Workspaces, []string{f.repo, repo2}) || !reflect.DeepEqual(p8.RecentWorkspaces, []string{f.repo, repo2}) {
		t.Fatalf("重新打开已有仓库应去重并把 Recent 提前：workspaces=%v recent=%v", p8.Workspaces, p8.RecentWorkspaces)
	}
	if p8.ActiveSessionID != "ws-5" {
		t.Fatalf("重新打开 repo 应生成新草稿 ws-5：%q", p8.ActiveSessionID)
	}

	// 非法 open-workspace：非 Git 目录与不存在目录报错，本地/Engine 状态不变。
	pBefore := b.Projection()
	notGit := t.TempDir()
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: notGit}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "git") {
		t.Fatalf("非 Git 目录必须返回明确错误，实际 %v", err)
	}
	if !reflect.DeepEqual(pBefore, b.Projection()) {
		t.Fatal("非法 open-workspace（非 Git）不得改变本地状态")
	}
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: missing}); err == nil {
		t.Fatal("不存在目录的 open-workspace 应返回错误")
	}
	if !reflect.DeepEqual(pBefore, b.Projection()) {
		t.Fatal("非法 open-workspace（不存在）不得改变本地状态")
	}
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: "   "}); err == nil {
		t.Fatal("空路径的 open-workspace 应返回错误")
	}
	if !reflect.DeepEqual(pBefore, b.Projection()) {
		t.Fatal("空路径的 open-workspace 不得改变本地状态")
	}
	// M4：new-session 显式 cmd.Workspace 也必须做目录/Git 校验（复用 open-workspace 校验），失败不建草稿。
	for _, bad := range []string{notGit, missing} {
		if err := b.Submit(ui.Command{Kind: "new-session", Workspace: bad}); err == nil {
			t.Fatalf("new-session 显式传入非 Git/不存在目录 %q 应返回错误", bad)
		}
		if !reflect.DeepEqual(pBefore, b.Projection()) {
			t.Fatalf("非法 new-session（%q）不得创建草稿或改变本地/Engine 状态", bad)
		}
	}

	// 全程：Engine 投影/Version 与 Runner 调用次数保持不变，且 Engine 中不存在任何草稿/草稿 ID。
	if !reflect.DeepEqual(epFrozen, f.eng.Projection()) {
		t.Fatalf("控制面草稿操作不得改变 Engine 投影/Version：\nbefore=%+v\nafter=%+v", epFrozen, f.eng.Projection())
	}
	if got := hits.Load(); got != hitsBefore {
		t.Fatalf("控制面草稿操作不得触发 Runner：before=%d after=%d", hitsBefore, got)
	}
	epEnd := f.eng.Projection()
	for _, id := range []string{"ws-1", "ws-2", "ws-3", "ws-4", "ws-5"} {
		if _, ok := epEnd.Sessions[id]; ok {
			t.Fatalf("Engine 不应存在草稿会话 %s", id)
		}
		if _, err := os.Stat(filepath.Join(f.storeRoot, "runs", id)); !os.IsNotExist(err) {
			t.Fatalf("Engine 不应存在草稿 run 目录 %s（stat err=%v）", id, err)
		}
	}
}

// TestP2FirstInputFreezesDraftThenContinue 覆盖草稿→首条输入冻结→续聊→运行中拒绝的完整控制面链路：
// M3Controller.OpenWorkspace 建 draft → SetDefaultModel/Driver → SubmitInput 原文（含换行/尾随空格）→
// Engine session.start 同命令建立 session+首个 run+initial step（只读 analyst.analyst，显式只读 ActionPlan）
// → feed 原文/结果、prompt sealed、DetailReader 原文一致 → 草稿消失/同 ID frozen → 第二次 SubmitInput
// 走 session.continue 新 run（两 run 共存）→ 第三轮 gated run 运行中再提交被拒且 Engine 不变。
func TestP2FirstInputFreezesDraftThenContinue(t *testing.T) {
	hits := &atomic.Int64{}
	gateToken := "P2-GATE-FIRST"
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRunner := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseRunner()
	f := newFixtureWithRunner(t, hits, p2GatedRunner(hits, started, p2Gate{token: gateToken, release: release}))
	b := p2Backend(t, f,
		workbench.WithGlobalDir(t.TempDir()),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
	)
	m3 := ui.NewM3Controller(b)

	if err := m3.OpenWorkspace(f.repo); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if v := m3.View(); v.ActiveSessionID != "ws-1" || v.Frozen {
		t.Fatalf("打开工作区后 M3 应显示未冻结草稿 ws-1：active=%q frozen=%v", v.ActiveSessionID, v.Frozen)
	}
	if err := m3.SetDefaultModel("fixture-model"); err != nil {
		t.Fatalf("SetDefaultModel: %v", err)
	}
	if err := m3.SetDefaultDriver("fixture-driver"); err != nil {
		t.Fatalf("SetDefaultDriver: %v", err)
	}
	pd := b.Projection()
	if d := p2FindSession(t, pd, "ws-1"); d.Frozen || d.Run != nil || d.DefaultRole != "analyst" || d.Model != "fixture-model" || d.DriverID != "fixture-driver" {
		t.Fatalf("提交前草稿选择器应反映在 Projection：%+v", d)
	}
	epDraft := f.eng.Projection()
	if len(epDraft.Sessions) != 0 || len(epDraft.Runs) != 0 {
		t.Fatalf("首条输入前不应有 Engine 会话/run：%+v", epDraft)
	}

	raw1 := "首条\n原文 "
	if err := m3.SubmitInput(raw1); err != nil {
		t.Fatalf("首条 SubmitInput 应成功冻结草稿: %v", err)
	}
	if got := m3.View().DraftInput; got != "" {
		t.Fatalf("成功提交后 M1 本地输入草稿应清空，实际 %q", got)
	}

	ep1 := f.eng.Projection()
	sess, ok := ep1.Sessions["ws-1"]
	if !ok {
		t.Fatalf("首条输入后 Engine 应出现同 ID 冻结会话 ws-1：%v", ep1.Sessions)
	}
	if !sess.Frozen || sess.Closed || sess.DefaultRole != "analyst" || sess.Merge != "manual" {
		t.Fatalf("冻结会话字段错误：%+v", sess)
	}
	if sess.FrozenRules.ID != "ws-1" || sess.FrozenRules.Merge != "manual" || len(sess.FrozenRules.Roles) != 3 || len(sess.FrozenRules.Binding) != 3 {
		t.Fatalf("FrozenRules 应由 roles.Freeze 构建（3 个启用角色、manual、ID=target）：%+v", sess.FrozenRules)
	}
	if len(sess.RunIDs) != 1 || sess.RunIDs[0] != "ws-1-run-1" || sess.CurrentRunID != "ws-1-run-1" {
		t.Fatalf("首条输入应建立首个 run ws-1-run-1：runIDs=%v current=%q", sess.RunIDs, sess.CurrentRunID)
	}
	if len(sess.Bindings) != 3 {
		t.Fatalf("应为每个冻结角色建立绑定（3 个）：%+v", sess.Bindings)
	}
	if bind, ok := sess.Bindings[p2AnalystMember]; !ok || bind.Driver != "fixture-driver" || bind.Model.Mode != "pick" || bind.Model.Selected != "fixture-model" {
		t.Fatalf("默认成员的草稿 driver/model 应带入绑定（模板 agent/model 留空时不猜其它成员）：%+v", sess.Bindings[p2AnalystMember])
	}
	if coder := sess.Bindings["coder.coder"]; coder.Driver != "" || coder.Model.Mode != "follow" {
		t.Fatalf("非默认成员不得套用草稿的 driver/model：%+v", coder)
	}
	run1, ok := ep1.Runs["ws-1-run-1"]
	if !ok || run1.SessionID != "ws-1" || run1.MissionRef != "refs/heads/main" {
		t.Fatalf("首个 run 应继承 WithMissionRef 并属于 ws-1：%+v", run1)
	}
	if len(run1.StepOrder) != 1 {
		t.Fatalf("session.start 应同时登记首个 step：%v", run1.StepOrder)
	}
	step1ID := run1.StepOrder[0]
	p2WaitStep(t, f, run1.ID, step1ID, engine.StepDone)
	ep1 = f.eng.Projection()
	run1 = ep1.Runs[run1.ID]
	step1 := run1.Steps[step1ID]
	if step1 == nil {
		t.Fatalf("缺少首个 step %s", step1ID)
	}
	if step1.Kind != engine.StepKindInitial || step1.MemberID != p2AnalystMember || step1.Status != engine.StepDone {
		t.Fatalf("首步应为 analyst 的 initial 完成步骤：%+v", step1)
	}
	if step1.Prompt != raw1 || step1.Final != "done initial" {
		t.Fatalf("首步 prompt 必须逐字节等于输入原文、Final 来自脚本 Runner：prompt=%q final=%q", step1.Prompt, step1.Final)
	}
	if !step1.ReadOnly || !step1.ActionPlan.WriteKeys.Complete || len(step1.ActionPlan.WriteKeys.Keys) != 0 ||
		step1.ActionPlan.WriteKeys.EvidenceRef != "read-only-role" || step1.ActionPlan.ID != "ap-ws-1-initial" || step1.ActionPlan.MemberID != p2AnalystMember {
		t.Fatalf("首步应带显式只读受信空写 ActionPlan（Complete=true、无写键）：%+v", step1.ActionPlan)
	}
	if step1.FrozenRulesDigest != sess.RulesDigest {
		t.Fatalf("首步应绑定会话冻结规则摘要：step=%q session=%q", step1.FrozenRulesDigest, sess.RulesDigest)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("首条输入应恰好触发一次 Runner，实际 %d", got)
	}

	// draft 从 Projection 消失，同 ID 转为 frozen Engine 会话，M3 视图反映冻结。
	pAfter := b.Projection()
	if pAfter.ActiveSessionID != "ws-1" || len(pAfter.Sessions) != 1 {
		t.Fatalf("草稿应转为同 ID 的冻结会话（不得重复展示）：active=%q sessions=%+v", pAfter.ActiveSessionID, pAfter.Sessions)
	}
	sAfter := p2FindSession(t, pAfter, "ws-1")
	if !sAfter.Frozen || sAfter.Run == nil || sAfter.Run.RunID != run1.ID || sAfter.Run.Status != "idle" {
		t.Fatalf("Projection 应映射冻结会话与已完成 run（idle）：%+v", sAfter)
	}
	if sAfter.Model != "fixture-model" || sAfter.DriverID != "fixture-driver" {
		t.Fatalf("Projection 应映射默认成员绑定的模型/驱动：%+v", sAfter)
	}
	if v := m3.View(); !v.Frozen || v.ActiveSessionID != "ws-1" || v.Running || v.DefaultRole != "analyst" {
		t.Fatalf("M3 View 首轮完成后应为冻结空闲 analyst 会话：%+v", v)
	}

	feed1, auth, err := b.M3SessionFeed("ws-1")
	if err != nil || !auth {
		t.Fatalf("读取首轮权威 feed: auth=%v err=%v", auth, err)
	}
	if len(feed1) != 2 {
		t.Fatalf("首轮 feed 应为用户原文+成员结果两条，实际 %d：%+v", len(feed1), feed1)
	}
	user1 := p2FeedByID(t, feed1, "feed-user-"+run1.ID)
	if user1.Author != "user" || user1.Kind != engine.KindUserInput || user1.RunID != run1.ID || user1.Body != raw1 {
		t.Fatalf("首轮用户 feed 必须逐字节保留原文且作者为 user：%+v", user1)
	}
	res1 := p2FeedByID(t, feed1, "feed-result-"+step1ID)
	if res1.Author != p2AnalystMember || res1.RunID != run1.ID || res1.Body != "done initial" {
		t.Fatalf("首轮结果 feed 应来自真实 Engine 生产消息：%+v", res1)
	}
	if len(res1.Refs) == 0 || res1.Refs[0] != step1ID {
		t.Fatalf("结果 feed Refs 应以真实 stepID 开头：%+v", res1)
	}

	// sealed prompt：workbench M3StepPrompt、DetailReader.CopyPrompt 都逐字节读回原文；M3StepDetail 如实。
	if got, ok := b.M3StepPrompt(run1.ID, step1ID); !ok || got != raw1 {
		t.Fatalf("M3StepPrompt 应逐字节返回首条原文：ok=%v got=%q want=%q", ok, got, raw1)
	}
	reader, err := engine.NewDetailReader(f.storeRoot)
	if err != nil {
		t.Fatalf("NewDetailReader: %v", err)
	}
	rawFromDetail, err := reader.CopyPrompt(run1.ID, step1ID)
	_ = reader.Close()
	if err != nil || rawFromDetail != raw1 {
		t.Fatalf("DetailReader.CopyPrompt 应逐字节返回首条原文：got=%q err=%v", rawFromDetail, err)
	}
	live1, claims1, items1, _, _ := b.M3StepDetail(run1.ID, p2AnalystMember, step1ID, engine.DetailFilterAll, 1, 50)
	if live1.Status != "completed" || !live1.PromptStored || !live1.HasPromptRef || !claims1.AllowViewPrompt || len(items1) == 0 {
		t.Fatalf("首步真实 step 详情应含 sealed prompt 与完成状态：live=%+v claims=%+v items=%d", live1, claims1, len(items1))
	}
	if claims1.AllowCancel || strings.TrimSpace(claims1.CancelReason) == "" {
		t.Fatalf("已完成 step 的取消应禁用并说明原因：%+v", claims1)
	}
	mv1 := m3.View()
	if len(mv1.Bubbles) != 2 {
		t.Fatalf("M3 群聊应只展示权威 feed 的两条消息：%+v", mv1.Bubbles)
	}
	foundRaw1 := false
	for _, bubble := range mv1.Bubbles {
		if bubble.Message.Author == "user" && bubble.Message.Body == raw1 {
			foundRaw1 = true
		}
	}
	if !foundRaw1 {
		t.Fatalf("M3 群聊应展示逐字节用户原文：%+v", mv1.Bubbles)
	}

	// 第二次 SubmitInput：session.continue 新 run（RunIDs=2），feed 新用户原文+结果、prompt sealed、两 run 共存。
	raw2 := "第二轮\r\n续聊 原文\t"
	if err := m3.SubmitInput(raw2); err != nil {
		t.Fatalf("第二次 SubmitInput（续聊）: %v", err)
	}
	ep2 := f.eng.Projection()
	sess2 := ep2.Sessions["ws-1"]
	if len(sess2.RunIDs) != 2 || sess2.RunIDs[0] != run1.ID || sess2.RunIDs[1] != "ws-1-run-2" || sess2.CurrentRunID != "ws-1-run-2" {
		t.Fatalf("session.continue 应追加第二个 run 并保持首个 run：runIDs=%v current=%q", sess2.RunIDs, sess2.CurrentRunID)
	}
	run2 := ep2.Runs["ws-1-run-2"]
	if len(run2.StepOrder) != 1 {
		t.Fatalf("续聊 run 应只有一个 continue step：%v", run2.StepOrder)
	}
	step2ID := run2.StepOrder[0]
	p2WaitStep(t, f, run2.ID, step2ID, engine.StepDone)
	ep2 = f.eng.Projection()
	if len(ep2.Runs) != 2 {
		t.Fatalf("两 run 应共存：%v", ep2.Runs)
	}
	if ep2.Runs[run1.ID].Steps[step1ID].Status != engine.StepDone {
		t.Fatalf("新 run 不得改变旧 run 的完成步骤：%+v", ep2.Runs[run1.ID].Steps[step1ID])
	}
	step2 := ep2.Runs[run2.ID].Steps[step2ID]
	if step2.Kind != engine.StepKindContinue || step2.MemberID != p2AnalystMember || step2.Status != engine.StepDone {
		t.Fatalf("续聊步骤应为 analyst.analyst 的 continue 完成步骤：%+v", step2)
	}
	if step2.Prompt != raw2 || step2.Final != "done continue" {
		t.Fatalf("续聊 prompt 必须逐字节等于第二次原文：prompt=%q final=%q", step2.Prompt, step2.Final)
	}
	if !step2.ReadOnly || !step2.ActionPlan.WriteKeys.Complete || len(step2.ActionPlan.WriteKeys.Keys) != 0 {
		t.Fatalf("只读续聊应由 Engine 自动填充受信空写计划：%+v", step2.ActionPlan)
	}
	if got, ok := b.M3StepPrompt(run2.ID, step2ID); !ok || got != raw2 {
		t.Fatalf("续聊 sealed prompt 应逐字节读回：ok=%v got=%q", ok, got)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("两轮均完成后 Runner 调用应恰为 2 次，实际 %d", got)
	}
	feed2, auth, err := b.M3SessionFeed("ws-1")
	if err != nil || !auth {
		t.Fatalf("读取两轮 feed: auth=%v err=%v", auth, err)
	}
	if len(feed2) != 4 {
		t.Fatalf("两轮 feed 应共 4 条（用户+结果 ×2），实际 %d：%+v", len(feed2), feed2)
	}
	if u := p2FeedByID(t, feed2, "feed-user-"+run2.ID); u.Author != "user" || u.Kind != engine.KindUserInput || u.Body != raw2 {
		t.Fatalf("续聊用户 feed 必须逐字节保留原文：%+v", u)
	}
	if r := p2FeedByID(t, feed2, "feed-result-"+step2ID); r.Author != p2AnalystMember || r.Body != "done continue" || r.RunID != run2.ID {
		t.Fatalf("续聊结果 feed 应来自真实 Engine：%+v", r)
	}
	if u := p2FeedByID(t, feed2, "feed-user-"+run1.ID); u.Body != raw1 {
		t.Fatalf("追加 run2 不得改动 run1 的 feed 原文：%+v", u)
	}
	if mv2 := m3.View(); len(mv2.Bubbles) != 4 || mv2.Running {
		t.Fatalf("M3 应展示两轮 4 条权威消息且非运行中：bubbles=%d running=%v", len(mv2.Bubbles), mv2.Running)
	}

	// 第三轮 gated run 运行中：再次提交（M3 与直接 Backend）都必须被拒绝，Engine 投影/Version 不变。
	raw3 := "第三轮 阻塞 " + gateToken + "\n"
	if err := m3.SubmitInput(raw3); err != nil {
		t.Fatalf("第三轮（gated）SubmitInput: %v", err)
	}
	ep3 := f.eng.Projection()
	sess3 := ep3.Sessions["ws-1"]
	if len(sess3.RunIDs) != 3 {
		t.Fatalf("第三轮应创建第三个 run：%v", sess3.RunIDs)
	}
	run3ID := sess3.RunIDs[2]
	run3 := ep3.Runs[run3ID]
	if len(run3.StepOrder) != 1 {
		t.Fatalf("第三轮应有单个 initial/continue step：%v", run3.StepOrder)
	}
	step3ID := run3.StepOrder[0]
	p2WaitStep(t, f, run3ID, step3ID, engine.StepRunning)
	select {
	case <-started:
	case <-time.After(p2WaitTimeout):
		t.Fatal("等待 gated Runner 启动超时")
	}
	epRunning := f.eng.Projection()
	hitsRunning := hits.Load()
	errM3 := m3.SubmitInput("运行中追加不应成功")
	if errM3 == nil || !strings.Contains(errM3.Error(), "运行中") || !strings.Contains(errM3.Error(), "草稿已保留") {
		t.Fatalf("运行中 M3 SubmitInput 应明确拒绝并保留草稿（不本地排队），实际 %v", errM3)
	}
	errBackend := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "绕过控制器运行中追发"})
	if errBackend == nil || !strings.Contains(errBackend.Error(), "运行中不排队") {
		t.Fatalf("运行中 Backend Submit 应明确拒绝且不调用 Engine，实际 %v", errBackend)
	}
	errStart := b.Submit(ui.Command{Kind: "start", SessionID: "ws-1", Text: "start 别名运行中追发"})
	if errStart == nil || !strings.Contains(errStart.Error(), "运行中不排队") {
		t.Fatalf("运行中 start 别名也应拒绝，实际 %v", errStart)
	}
	if after := f.eng.Projection(); !reflect.DeepEqual(epRunning, after) {
		t.Fatalf("运行中拒绝追加不得改变 Engine 投影/Version：\nbefore=%+v\nafter=%+v", epRunning, after)
	}
	if got := hits.Load(); got != hitsRunning {
		t.Fatalf("运行中拒绝追加不得新增 Runner 调用：before=%d after=%d", hitsRunning, got)
	}
	if mv3 := m3.View(); !mv3.Running {
		t.Fatal("gated 步骤运行中 M3 View 应显示 Running=true")
	}
	releaseRunner()
	p2WaitStep(t, f, run3ID, step3ID, engine.StepDone)
	if got := hits.Load(); got != 3 {
		t.Fatalf("三轮全部完成后 Runner 调用应恰为 3 次，实际 %d", got)
	}
}

// TestP2WriteRoleRejectedWithoutFreeze 覆盖写角色默认成员首条输入拒绝：SetDefaultRole("coder") 后
// SubmitInput 报明确错误、Engine 无新 session/run、Runner 0 次、草稿仍 Frozen=false 且角色/模型/驱动保留；
// 改回只读角色后同一草稿可成功冻结。M1Controller 本地草稿同步由 Controller 路径验证。
func TestP2WriteRoleRejectedWithoutFreeze(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	b := p2Backend(t, f,
		workbench.WithGlobalDir(t.TempDir()),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
	)
	m3 := ui.NewM3Controller(b)
	if err := m3.OpenWorkspace(f.repo); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if err := m3.SetDefaultModel("m-keep"); err != nil {
		t.Fatalf("SetDefaultModel: %v", err)
	}
	if err := m3.SetDefaultDriver("drv-keep"); err != nil {
		t.Fatalf("SetDefaultDriver: %v", err)
	}
	if err := m3.SetDefaultRole("coder"); err != nil {
		t.Fatalf("SetDefaultRole(coder): %v", err)
	}
	if v := m3.View(); v.DefaultRole != "coder" {
		t.Fatalf("M1 本地草稿应同步为 coder：%q", v.DefaultRole)
	}
	if d := p2FindSession(t, b.Projection(), "ws-1"); d.DefaultRole != "coder" || d.Frozen || d.Closed || d.Model != "m-keep" || d.DriverID != "drv-keep" {
		t.Fatalf("草稿应已切到写角色 coder 且未冻结：%+v", d)
	}

	epBefore := f.eng.Projection()
	hitsBefore := hits.Load()
	err := m3.SubmitInput("写角色不应被冻结")
	if err == nil {
		t.Fatal("默认成员为写角色（coder）时首条输入必须被拒绝")
	}
	if !strings.Contains(err.Error(), "只读") || !strings.Contains(err.Error(), "写角色") {
		t.Fatalf("写角色拒绝错误应明确说明需要只读/工作包与受信写计划：%v", err)
	}
	if after := f.eng.Projection(); !reflect.DeepEqual(epBefore, after) {
		t.Fatalf("写角色拒绝不得创建/冻结 Engine 会话或 run：\nbefore=%+v\nafter=%+v", epBefore, after)
	}
	if got := hits.Load(); got != hitsBefore || got != 0 {
		t.Fatalf("写角色拒绝不得触发 Runner：before=%d after=%d", hitsBefore, got)
	}
	pFail := b.Projection()
	if pFail.ActiveSessionID != "ws-1" || len(pFail.Sessions) != 1 {
		t.Fatalf("写角色拒绝后活动会话应仍为草稿 ws-1：%+v", pFail)
	}
	dFail := p2FindSession(t, pFail, "ws-1")
	if dFail.Frozen || dFail.Closed || dFail.Run != nil || dFail.DefaultRole != "coder" || dFail.Model != "m-keep" || dFail.DriverID != "drv-keep" {
		t.Fatalf("写角色拒绝后草稿必须保留未冻结且内容不变：%+v", dFail)
	}
	if _, err := os.Stat(filepath.Join(f.storeRoot, "runs", "ws-1")); !os.IsNotExist(err) {
		t.Fatalf("写角色拒绝不得创建 run 目录 runs/ws-1（stat err=%v）", err)
	}
	if v := m3.View(); v.Frozen || v.ActiveSessionID != "ws-1" || v.DefaultRole != "coder" || v.DraftInput != "" {
		t.Fatalf("拒绝后 M3 View 应仍显示未冻结 coder 草稿：%+v", v)
	}

	// 改回只读角色（M1Controller.saveDraftField 同步 Backend 草稿）；同一草稿可成功冻结。
	if err := m3.SetDefaultRole("analyst"); err != nil {
		t.Fatalf("SetDefaultRole(analyst): %v", err)
	}
	if v := m3.View(); v.DefaultRole != "analyst" {
		t.Fatalf("M1 本地草稿应同步回 analyst：%q", v.DefaultRole)
	}
	if err := m3.SubmitInput("改回只读后首条输入"); err != nil {
		t.Fatalf("改回只读角色后 SubmitInput 应成功：%v", err)
	}
	runID, run := p2CurrentRun(t, f, "ws-1")
	step := p2StepByKind(t, run, engine.StepKindInitial)
	p2WaitStep(t, f, runID, step.ID, engine.StepDone)
	epDone := f.eng.Projection()
	if sess := epDone.Sessions["ws-1"]; !sess.Frozen || sess.DefaultRole != "analyst" {
		t.Fatalf("改回只读后冻结会话默认角色应为 analyst：%+v", sess)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("改回只读后应恰好运行一次 Runner，实际 %d", got)
	}
	if v := m3.View(); !v.Frozen || v.ActiveSessionID != "ws-1" || v.Running {
		t.Fatalf("成功后 M3 View 应显示冻结空闲会话：%+v", v)
	}
}

// TestP2CancelRunningStepByRunActionAndDetailAction 覆盖取消命令桥：
//   - M3 RunAction(cancel) 与 M3 DetailAction(cancel) 都经 M1Controller → Backend cancel(Fields runId)
//     → 对该 run 的真实 running step 发 step.cancel，Projection 保守映射 cancelling、不伪 Stopped/停证；
//   - 另一个空闲 Engine 会话/run 完全不受影响；跨会话/未知 run/无在飞步骤的 cancel 均报错且不改状态；
//   - 运行中 submit-input 拒绝；Runner 放行后步骤终态 cancelled 但仍保留未闭合取消（不冒充已停止）。
func TestP2CancelRunningStepByRunActionAndDetailAction(t *testing.T) {
	hits := &atomic.Int64{}
	gateA, gateB := "P2-GATE-A", "P2-GATE-B"
	started := make(chan struct{}, 8)
	releaseA := make(chan struct{})
	releaseB := make(chan struct{})
	var onceA, onceB sync.Once
	closeA := func() { onceA.Do(func() { close(releaseA) }) }
	closeB := func() { onceB.Do(func() { close(releaseB) }) }
	defer closeA()
	defer closeB()

	f := newFixtureWithRunner(t, hits, p2GatedRunner(hits, started,
		p2Gate{token: gateA, release: releaseA}, p2Gate{token: gateB, release: releaseB}))
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithMissionRef("refs/heads/main"))

	// 另一个空闲 Engine 会话/run：经真实 Engine 命令建好并完成一个写步骤，后续取消不得影响它。
	f.startSession("sess-other", "run-other", testRules(), testBindings(f.repo))
	otherSteps := f.submitPackageBatch("run-other", "cmd-p2-other-step", []agent.WorkPackage{{
		ID: "WP-OTHER", Goal: "其它会话的空闲步骤", Owns: []string{"src/other.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1",
	}})
	if len(otherSteps) != 1 {
		t.Fatalf("前置：其它会话应登记一个写步骤，实际 %v", otherSteps)
	}
	otherStepID := otherSteps[0]
	p2WaitStep(t, f, "run-other", otherStepID, engine.StepDone)

	m3 := ui.NewM3Controller(b)
	if err := m3.OpenWorkspace(f.repo); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if err := m3.SubmitInput("阻塞任务 A " + gateA); err != nil {
		t.Fatalf("M3 SubmitInput(gated A): %v", err)
	}
	run1, run1State := p2CurrentRun(t, f, "ws-1")
	step1 := p2StepByKind(t, run1State, engine.StepKindInitial)
	p2WaitStep(t, f, run1, step1.ID, engine.StepRunning)
	select {
	case <-started:
	case <-time.After(p2WaitTimeout):
		t.Fatal("等待 gated Runner A 启动超时")
	}

	// 运行中 submit-input 拒绝且 Engine 不变（M3 与直接 Backend 两条路径）。
	beforeAppend := f.eng.Projection()
	if err := m3.SubmitInput("运行中追加"); err == nil || !strings.Contains(err.Error(), "运行中") || !strings.Contains(err.Error(), "草稿已保留") {
		t.Fatalf("运行中 M3 SubmitInput 应拒绝并保留草稿（不本地排队），实际 %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "运行中直接追发"}); err == nil || !strings.Contains(err.Error(), "运行中不排队") {
		t.Fatalf("运行中 Backend SubmitInput 应拒绝，实际 %v", err)
	}
	if !reflect.DeepEqual(beforeAppend, f.eng.Projection()) {
		t.Fatal("运行中拒绝追加不得改变 Engine 投影")
	}

	// 跨会话/未知 run 的 cancel：报错且不改 Engine/Projection。
	beforeBad := f.eng.Projection()
	if err := b.Submit(ui.Command{Kind: "cancel", SessionID: "sess-other", Fields: map[string]string{"runId": run1}}); err == nil || !strings.Contains(err.Error(), "不属于会话") {
		t.Fatalf("cancel 指定其它会话但 run 属于 ws-1 应拒绝并说明归属：%v", err)
	}
	if err := b.Submit(ui.Command{Kind: "cancel", SessionID: "ws-1", Fields: map[string]string{"runId": "run-nope"}}); err == nil {
		t.Fatal("cancel 未知 run 应返回错误")
	}
	if !reflect.DeepEqual(beforeBad, f.eng.Projection()) {
		t.Fatal("非法 cancel 不得改变 Engine 投影")
	}
	otherRunBefore := f.eng.Projection().Runs["run-other"]

	// 第二个工作会话必须在取消发生前启动：Engine 的未证实停止 tombstone 会阻断之后的新只读步骤。
	// 默认角色改为只读 reviewer，使两个 gated 步骤（不同成员）可并存；随后分别经 RunAction 与
	// DetailAction 取消，覆盖两条真实 UI 取消路径。
	if err := m3.NewSession(); err != nil {
		t.Fatalf("M3 NewSession: %v", err)
	}
	if v := m3.View(); v.ActiveSessionID != "ws-2" || v.Frozen {
		t.Fatalf("NewSession 后应为新草稿 ws-2：active=%q frozen=%v", v.ActiveSessionID, v.Frozen)
	}
	if err := m3.SetDefaultRole("reviewer"); err != nil {
		t.Fatalf("SetDefaultRole(reviewer): %v", err)
	}
	if v := m3.View(); v.DefaultRole != "reviewer" {
		t.Fatalf("ws-2 M1 本地草稿应同步为 reviewer：%q", v.DefaultRole)
	}
	if err := m3.SubmitInput("阻塞任务 B " + gateB); err != nil {
		t.Fatalf("M3 SubmitInput(gated B): %v", err)
	}
	run2, run2State := p2CurrentRun(t, f, "ws-2")
	step2 := p2StepByKind(t, run2State, engine.StepKindInitial)
	if step2.MemberID != "reviewer.reviewer" || step2.RoleID != "reviewer" {
		t.Fatalf("ws-2 gated 步骤应使用只读 reviewer 成员：%+v", step2)
	}
	p2WaitStep(t, f, run2, step2.ID, engine.StepRunning)
	select {
	case <-started:
	case <-time.After(p2WaitTimeout):
		t.Fatal("等待 gated Runner B 启动超时")
	}

	// 两个 running run 并存时，active=ws-2 的运行中追加仍必须被拒绝。
	beforeAppend2 := f.eng.Projection()
	if err := m3.SubmitInput("ws-2 运行中追加"); err == nil || !strings.Contains(err.Error(), "运行中") || !strings.Contains(err.Error(), "草稿已保留") {
		t.Fatalf("ws-2 运行中 M3 SubmitInput 应拒绝并保留草稿，实际 %v", err)
	}
	if !reflect.DeepEqual(beforeAppend2, f.eng.Projection()) {
		t.Fatal("运行中拒绝追加不得改变 Engine 投影")
	}
	if ws1 := p2FindSession(t, b.Projection(), "ws-1").Run; ws1 == nil || ws1.Status != "running" {
		t.Fatalf("ws-2 运行中追加拒绝不得影响仍在运行的 ws-1/run1：%+v", ws1)
	}

	// 运行页取消（M3 RunAction，active=ws-2）：真实 running step → step.cancel → StepCancelling。
	if err := m3.RunAction(ui.DetailActionCancel); err != nil {
		t.Fatalf("运行页取消（RunAction）应成功: %v", err)
	}
	p2WaitStep(t, f, run2, step2.ID, engine.StepCancelling)
	epCancel := f.eng.Projection()
	stepCancelling := epCancel.Runs[run2].Steps[step2.ID]
	if stepCancelling == nil || stepCancelling.Status != engine.StepCancelling || !stepCancelling.CancelRequested {
		t.Fatalf("取消后真实步骤应为 cancelling 且 CancelRequested=true：%+v", stepCancelling)
	}
	if stepCancelling.StopFacts != nil && stepCancelling.StopFacts.ProvenStopped() {
		t.Fatalf("取消请求不得伪造停止证明：%+v", stepCancelling.StopFacts)
	}
	pCancel := b.Projection()
	run2Proj := p2FindSession(t, pCancel, "ws-2").Run
	if run2Proj == nil || run2Proj.RunID != run2 || run2Proj.Status != "cancelling" {
		t.Fatalf("取消中 ws-2 run 应保守映射 cancelling：%+v", run2Proj)
	}
	if run2Proj.Stopped || run2Proj.ProcessTreeReaped || run2Proj.OutputsClosed || run2Proj.ToolsStopped || run2Proj.EffectsStopped ||
		run2Proj.StopEvidence != "" || run2Proj.Caps != (agent.Caps{}) {
		t.Fatalf("取消中不得出现伪 Stopped/StopProven/Caps：%+v", run2Proj)
	}
	vCancel := m3.View()
	if !vCancel.Running || !strings.Contains(vCancel.StopBanner, "停止未证实") {
		t.Fatalf("取消中 M3 View 应提示停止未证实：running=%v banner=%q", vCancel.Running, vCancel.StopBanner)
	}
	// 取消 ws-2 不得影响仍在运行的 ws-1/run1。
	if ws1 := p2FindSession(t, pCancel, "ws-1").Run; ws1 == nil || ws1.Status != "running" {
		t.Fatalf("取消 ws-2 不得改动仍在运行的 ws-1/run1：%+v", ws1)
	}
	if s := epCancel.Runs[run1].Steps[step1.ID]; s == nil || s.Status != engine.StepRunning {
		t.Fatalf("ws-1 步骤应仍在运行：%+v", s)
	}

	// 另一个空闲 run/会话不受影响。
	if !reflect.DeepEqual(otherRunBefore, epCancel.Runs["run-other"]) {
		t.Fatalf("取消 ws-2/run2 不得改动其它 run run-other：\nbefore=%+v\nafter=%+v", otherRunBefore, epCancel.Runs["run-other"])
	}
	if s := epCancel.Runs["run-other"].Steps[otherStepID]; s == nil || s.Status != engine.StepDone {
		t.Fatalf("其它会话的已完成步骤应保持 done：%+v", s)
	}
	if s := p2FindSession(t, pCancel, "sess-other"); s.Run == nil || s.Run.Status != "idle" {
		t.Fatalf("其它会话在 Projection 中应保持 idle：%+v", s)
	}

	// 无在飞步骤的 run（其它会话已完成）：cancel 明确报错且不改状态。
	beforeIdle := f.eng.Projection()
	if err := b.Submit(ui.Command{Kind: "cancel", SessionID: "sess-other", Fields: map[string]string{"runId": "run-other"}}); err == nil || !strings.Contains(err.Error(), "没有正在运行或排队的步骤可取消") {
		t.Fatalf("没有在飞步骤时 cancel 应明确报错，实际 %v", err)
	}
	if !reflect.DeepEqual(beforeIdle, f.eng.Projection()) {
		t.Fatal("无在飞步骤的 cancel 失败不得改变 Engine 投影")
	}

	// ws-1 的真实 running step 详情：取消按钮 enabled；点击 DetailAction(cancel) 取消 ws-1（不依赖 active）。
	m3.OpenMemberDetail(p2AnalystMember, step1.ID, run1, ui.DetailLiveState{}, ui.DetailClaims{})
	vd := m3.View()
	if !vd.DetailOpen || vd.DetailView.RunID != run1 || vd.DetailView.StepID != step1.ID || vd.DetailView.MemberID != p2AnalystMember {
		t.Fatalf("详情路由应为 ws-1 的真实 running step：%+v", vd.DetailView)
	}
	cancelBtn, ok := findP1bActionButton(vd.DetailView.Actions, ui.DetailActionCancel)
	if !ok || cancelBtn.Disabled || strings.TrimSpace(cancelBtn.Reason) != "" {
		t.Fatalf("真实 running step 的取消按钮必须 enabled 且无禁用原因：%+v", cancelBtn)
	}
	for _, id := range []string{ui.DetailActionRetry, ui.DetailActionRework} {
		if btn, ok := findP1bActionButton(vd.DetailView.Actions, id); !ok || !btn.Disabled || strings.TrimSpace(btn.Reason) == "" {
			t.Fatalf("running step 的 %s 必须 disabled 并带原因：%+v", id, btn)
		}
	}
	if vd.DetailView.Stop.Stopped || vd.DetailView.Stop.SafeCancelled || !vd.DetailView.Stop.ConflictBlocked || vd.DetailView.Stop.Severity == "ok" {
		t.Fatalf("running step 不得显示已停止/安全取消：%+v", vd.DetailView.Stop)
	}
	if err := m3.DetailAction(ui.DetailActionCancel); err != nil {
		t.Fatalf("详情取消按钮（DetailAction cancel）应成功提交 step.cancel: %v", err)
	}
	p2WaitStep(t, f, run1, step1.ID, engine.StepCancelling)
	epBoth := f.eng.Projection()
	if s := epBoth.Runs[run1].Steps[step1.ID]; s == nil || s.Status != engine.StepCancelling || !s.CancelRequested {
		t.Fatalf("详情取消后 ws-1 步骤应为 cancelling：%+v", s)
	}
	if s := epBoth.Runs[run2].Steps[step2.ID]; s == nil || s.Status != engine.StepCancelling || !s.CancelRequested {
		t.Fatalf("取消 ws-1 不得改动 ws-2 的 cancelling 步骤：%+v", s)
	}
	if !reflect.DeepEqual(otherRunBefore, epBoth.Runs["run-other"]) {
		t.Fatalf("取消 ws-1 不得改动其它会话 run-other：before=%+v after=%+v", otherRunBefore, epBoth.Runs["run-other"])
	}
	pBoth := b.Projection()
	for _, sid := range []string{"ws-1", "ws-2"} {
		if r := p2FindSession(t, pBoth, sid).Run; r == nil || r.Status != "cancelling" || r.Stopped || r.StopEvidence != "" {
			t.Fatalf("取消中 %s run 应保守映射 cancelling 且无停证：%+v", sid, r)
		}
	}

	// 放行 A：ws-1 步骤终态 cancelled；ws-2 仍 cancelling；run1 仍保守 cancelling；详情取消不再可用。
	closeA()
	p2WaitStep(t, f, run1, step1.ID, engine.StepCancelled)
	epReleased := f.eng.Projection()
	stepReleased := epReleased.Runs[run1].Steps[step1.ID]
	if stepReleased == nil || stepReleased.Status != engine.StepCancelled || !stepReleased.CancelRequested {
		t.Fatalf("放行后 ws-1 步骤应为 cancelled/CancelRequested：%+v", stepReleased)
	}
	if stepReleased.StopFacts != nil && stepReleased.StopFacts.ProvenStopped() {
		t.Fatalf("无完整停止事实的取消不得被标为 ProvenStopped：%+v", stepReleased.StopFacts)
	}
	if s := epReleased.Runs[run2].Steps[step2.ID]; s == nil || s.Status != engine.StepCancelling {
		t.Fatalf("放行 A 不得改动 ws-2 仍在取消中的步骤：%+v", s)
	}
	if runR := p2FindSession(t, b.Projection(), "ws-1").Run; runR == nil || runR.Status != "cancelling" {
		t.Fatalf("取消已请求但停止未证实时 run 必须保持 cancelling：%+v", runR)
	}
	liveRel, claimsRel, _, _, _ := b.M3StepDetail(run1, p2AnalystMember, step1.ID, engine.DetailFilterAll, 1, 50)
	if liveRel.Status != "cancelled" || claimsRel.AllowCancel || strings.TrimSpace(claimsRel.CancelReason) == "" {
		t.Fatalf("cancelled step 的详情应如实为 cancelled、取消禁用并给原因：live=%+v claims=%+v", liveRel, claimsRel)
	}
	if liveRel.ProcessTreeReaped || liveRel.ClosedOutputs || liveRel.ToolsStopped || liveRel.EffectsStopped || liveRel.ToolsUnknown || liveRel.EffectsUnknown {
		t.Fatalf("取消终态不得伪造停止/Unknown 事实：%+v", liveRel)
	}

	// 步骤全部终态后（无在飞步骤）：cancel 返回明确错误且不改 Engine 状态。
	beforeTerminal := f.eng.Projection()
	if err := b.Submit(ui.Command{Kind: "cancel", SessionID: "ws-1", Fields: map[string]string{"runId": run1}}); err == nil || !strings.Contains(err.Error(), "没有正在运行或排队的步骤可取消") {
		t.Fatalf("run1 已无在飞步骤时 cancel 应明确报错，实际 %v", err)
	}
	if !reflect.DeepEqual(beforeTerminal, f.eng.Projection()) {
		t.Fatal("无在飞步骤的 cancel 失败不得改变 Engine 投影")
	}

	closeB()
	p2WaitStep(t, f, run2, step2.ID, engine.StepCancelled)
	epEnd := f.eng.Projection()
	if s := epEnd.Runs[run2].Steps[step2.ID]; s == nil || s.Status != engine.StepCancelled {
		t.Fatalf("放行 B 后 ws-2 步骤应为 cancelled：%+v", s)
	} else if s.StopFacts != nil && s.StopFacts.ProvenStopped() {
		t.Fatalf("ws-2 取消终态不得伪造 ProvenStopped：%+v", s.StopFacts)
	}
	if s := epEnd.Runs[run1].Steps[step1.ID]; s == nil || s.Status != engine.StepCancelled {
		t.Fatalf("放行 B 不得改动 ws-1 的取消终态：%+v", s)
	}
	if !reflect.DeepEqual(otherRunBefore, epEnd.Runs["run-other"]) {
		t.Fatalf("放行 B 不得改动其它会话 run-other：before=%+v after=%+v", otherRunBefore, epEnd.Runs["run-other"])
	}
	for _, sid := range []string{"ws-1", "ws-2"} {
		if run := p2FindSession(t, b.Projection(), sid).Run; run == nil || run.Status != "cancelling" || run.Stopped || run.StopEvidence != "" {
			t.Fatalf("%s 取消终态（停止未证实）应仍显示 cancelling：%+v", sid, run)
		}
	}
}

// TestP2DetailClaimsForRunningStep 覆盖详情 claims 语义：
//   - 真实 running step：AllowCancel=true 且 CancelReason 为空、AllowViewPrompt=true、停止/Unknown 保守为零，
//     重试/打回 false 且有原因；M3 详情按钮 cancel/copy enabled、retry/rework disabled 带原因；
//   - 完成后：AllowCancel=false + 原因，M3 cancel 按钮 disabled；点击被拒绝且不改 Engine；
//   - memberScope / M3SessionDetail 旧成员范围：AllowCancel 始终 false + 原因，不伪造停止证明。
func TestP2DetailClaimsForRunningStep(t *testing.T) {
	hits := &atomic.Int64{}
	gateToken := "P2-GATE-CLAIMS"
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var once sync.Once
	releaseRunner := func() { once.Do(func() { close(release) }) }
	defer releaseRunner()
	f := newFixtureWithRunner(t, hits, p2GatedRunner(hits, started, p2Gate{token: gateToken, release: release}))
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithMissionRef("refs/heads/main"))

	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	raw := "claims 运行中 " + gateToken + "\n"
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: raw}); err != nil {
		t.Fatalf("submit-input(gated): %v", err)
	}
	runID, runState := p2CurrentRun(t, f, "ws-1")
	step := p2StepByKind(t, runState, engine.StepKindInitial)
	p2WaitStep(t, f, runID, step.ID, engine.StepRunning)
	select {
	case <-started:
	case <-time.After(p2WaitTimeout):
		t.Fatal("等待 gated Runner 启动超时")
	}

	live, claims, items, total, hasMore := b.M3StepDetail(runID, p2AnalystMember, step.ID, engine.DetailFilterAll, 1, 50)
	if live.RunID != runID || live.MemberID != p2AnalystMember || live.StepID != step.ID || live.StepMemberID != p2AnalystMember {
		t.Fatalf("running step 详情路由错误：%+v", live)
	}
	if live.Status != "running" || live.CancelRequested || live.Abandoned {
		t.Fatalf("running step live 应只反映真实运行事实：%+v", live)
	}
	if !live.PromptStored || !live.HasPromptRef || !claims.AllowViewPrompt {
		t.Fatalf("launch 前已 seal prompt，running step 应可读 prompt：live=%+v claims=%+v", live, claims)
	}
	if !claims.AllowCancel {
		t.Fatalf("真实 running step 必须 AllowCancel=true：%+v", claims)
	}
	if claims.CancelReason != "" {
		t.Fatalf("AllowCancel=true 时 CancelReason 必须为空，实际 %q", claims.CancelReason)
	}
	if claims.AllowRetry || claims.AllowRework || claims.PauseSupported || claims.Caps != (agent.Caps{}) {
		t.Fatalf("重试/打回/暂停/Caps 必须保守为 false：%+v", claims)
	}
	for name, reason := range map[string]string{"RetryReason": claims.RetryReason, "ReworkReason": claims.ReworkReason} {
		if strings.TrimSpace(reason) == "" {
			t.Fatalf("claims.%s 必须说明 P2 未接线原因：%+v", name, claims)
		}
	}
	if live.ProcessTreeReaped || live.ClosedOutputs || live.ToolsStopped || live.EffectsStopped || live.ToolsUnknown || live.EffectsUnknown ||
		len(live.UnknownTools) != 0 || len(live.UnknownEffects) != 0 || len(live.UnknownScopes) != 0 {
		t.Fatalf("running step 不得伪造停止/Unknown 证明：%+v", live)
	}
	if total < 1 || len(items) == 0 || hasMore {
		t.Fatalf("running step 应有真实 step.started 事件：items=%d total=%d hasMore=%v", len(items), total, hasMore)
	}
	sawStarted := false
	for _, it := range items {
		if it.Kind == "step.started" {
			sawStarted = true
		}
	}
	if !sawStarted {
		t.Fatalf("running step 详情应含真实 step.started 事件：%+v", items)
	}

	// 成员范围（空 stepID 与 runID:memberID 合成标记）以及旧 M3SessionDetail 一律不得开放取消。
	for _, routeStep := range []string{"", runID + ":" + p2AnalystMember} {
		lm, cm, _, _, _ := b.M3StepDetail(runID, p2AnalystMember, routeStep, engine.DetailFilterAll, 1, 50)
		if cm.AllowCancel || strings.TrimSpace(cm.CancelReason) == "" {
			t.Fatalf("成员范围路由 %q 必须 AllowCancel=false 并带原因：%+v", routeStep, cm)
		}
		if cm.AllowRetry || cm.AllowRework || cm.AllowViewPrompt || cm.PauseSupported || cm.Caps != (agent.Caps{}) {
			t.Fatalf("成员范围路由 %q 不得开放复制/写动作或 Caps：%+v", routeStep, cm)
		}
		if lm.Status != "running" || lm.StepID != runID+":"+p2AnalystMember {
			t.Fatalf("成员范围 live 应保守映射运行中代表步骤/合成路由：%+v", lm)
		}
	}
	sessLive, sessClaims, _ := b.M3SessionDetail(runID, p2AnalystMember)
	if sessClaims.AllowCancel || sessClaims.AllowRetry || sessClaims.AllowRework || sessClaims.AllowViewPrompt || sessClaims.PauseSupported || sessClaims.Caps != (agent.Caps{}) {
		t.Fatalf("M3SessionDetail 旧成员范围必须保持全禁用：%+v", sessClaims)
	}
	for name, reason := range map[string]string{"CancelReason": sessClaims.CancelReason, "RetryReason": sessClaims.RetryReason, "ReworkReason": sessClaims.ReworkReason, "PromptReason": sessClaims.PromptReason} {
		if strings.TrimSpace(reason) == "" {
			t.Fatalf("M3SessionDetail claims.%s 必须说明原因：%+v", name, sessClaims)
		}
	}
	if sessLive.Status != "running" || sessLive.ProcessTreeReaped || sessLive.ClosedOutputs || sessLive.ToolsStopped || sessLive.EffectsStopped {
		t.Fatalf("M3SessionDetail live 不得伪造停止：%+v", sessLive)
	}

	// M3Controller 按真实 running step 详情渲染按钮。
	c := ui.NewM3Controller(b)
	c.OpenMemberDetail(p2AnalystMember, step.ID, runID, ui.DetailLiveState{}, ui.DetailClaims{})
	vd := c.View()
	if cancelBtn, ok := findP1bActionButton(vd.DetailView.Actions, ui.DetailActionCancel); !ok || cancelBtn.Disabled || strings.TrimSpace(cancelBtn.Reason) != "" {
		t.Fatalf("M3 running step 的取消按钮应 enabled：%+v", cancelBtn)
	}
	if copyBtn, ok := findP1bActionButton(vd.DetailView.Actions, ui.DetailActionCopyPrompt); !ok || copyBtn.Disabled {
		t.Fatalf("M3 running step 的复制按钮应 enabled（sealed prompt 可读）：%+v", copyBtn)
	}
	for _, id := range []string{ui.DetailActionRetry, ui.DetailActionRework} {
		if btn, ok := findP1bActionButton(vd.DetailView.Actions, id); !ok || !btn.Disabled || strings.TrimSpace(btn.Reason) == "" {
			t.Fatalf("M3 running step 的 %s 必须 disabled 并说明原因：%+v", id, btn)
		}
	}
	if vd.DetailView.Stop.Stopped || vd.DetailView.Stop.SafeCancelled || !vd.DetailView.Stop.ConflictBlocked || vd.DetailView.Stop.Severity == "ok" {
		t.Fatalf("M3 running step 不得显示已停止/安全取消：%+v", vd.DetailView.Stop)
	}

	// 放行 → 真实完成：AllowCancel=false + 原因；M3 详情取消按钮 disabled，点击被拒绝且不改 Engine。
	releaseRunner()
	p2WaitStep(t, f, runID, step.ID, engine.StepDone)
	liveDone, claimsDone, _, _, _ := b.M3StepDetail(runID, p2AnalystMember, step.ID, engine.DetailFilterAll, 1, 50)
	if liveDone.Status != "completed" || claimsDone.AllowCancel || strings.TrimSpace(claimsDone.CancelReason) == "" {
		t.Fatalf("完成 step 应 AllowCancel=false 并给出真实状态原因：live=%+v claims=%+v", liveDone, claimsDone)
	}
	if claimsDone.AllowRetry || claimsDone.AllowRework || claimsDone.PauseSupported || claimsDone.Caps != (agent.Caps{}) {
		t.Fatalf("完成 step 的 retry/rework/pause/caps 仍应保守禁用：%+v", claimsDone)
	}
	if liveDone.ProcessTreeReaped || liveDone.ClosedOutputs || liveDone.ToolsStopped || liveDone.EffectsStopped {
		t.Fatalf("完成 step 不得伪造停止证明：%+v", liveDone)
	}
	epBeforeReject := f.eng.Projection()
	hitsBeforeReject := hits.Load()
	vDone := c.View()
	if btn, ok := findP1bActionButton(vDone.DetailView.Actions, ui.DetailActionCancel); !ok || !btn.Disabled || strings.TrimSpace(btn.Reason) == "" {
		t.Fatalf("完成 step 的 M3 取消按钮必须 disabled 并带原因：%+v", btn)
	}
	if err := c.DetailAction(ui.DetailActionCancel); err == nil {
		t.Fatal("完成 step 的 M3 取消按钮被点击必须返回错误")
	}
	if !reflect.DeepEqual(epBeforeReject, f.eng.Projection()) {
		t.Fatal("点击已禁用的详情取消不得改变 Engine 投影")
	}
	if got := hits.Load(); got != hitsBeforeReject {
		t.Fatalf("点击已禁用详情取消不得新增 Runner 调用：before=%d after=%d", hitsBeforeReject, got)
	}
	if got, ok := b.M3StepPrompt(runID, step.ID); !ok || got != raw {
		t.Fatalf("完成前后 sealed prompt 都应逐字节可读：ok=%v got=%q", ok, got)
	}
}

const p2ScoutTOML = `id = "scout"
name = "只读侦察员"
description = "P2 自定义只读角色（用户目录）"
sandbox = "read-only"
approval = "never"
agent = "fixture-agent"
model = "fixture-model"
schema = "none"
owns = []
prompt = '''
你是只读侦察员（P2 自定义模板）：只读仓库并报告，不修改任何文件。
'''
`

const p2ScribeTOML = `id = "scribe"
name = "写码匠"
description = "P2 自定义写角色（工作区覆盖）"
sandbox = "workspace-write"
approval = "never"
schema = "none"
owns = []
prompt = "你是写码匠（P2 自定义写模板）：只可按受信写计划修改仓库文件。"
`

const p2RetiredTOML = `id = "retired"
name = "已停用角色"
sandbox = "read-only"
approval = "never"
disabled = true
schema = "none"
owns = []
prompt = "该模板已停用，不应成为可选角色。"
`

const p2ProbeTOML = `id = "probe"
name = "探针角色"
sandbox = "read-only"
approval = "never"
schema = "none"
prompt = "仅用于验证角色模板缓存随磁盘变化刷新。"
`

const p2LaneTOML = `id = "lane"
name = "第二工作区只读角色"
sandbox = "read-only"
approval = "never"
schema = "none"
prompt = "第二个仓库专属的只读角色。"
`

const p2BrokenTOML = `id = "broken"
name = "坏模板"
sandbox = "read-only"
approval = "never"
schema = "none"
prompt = "带未知键的非法模板，roles.LoadAll 必须报错。"
unknown_key = "not-allowed"
`

func p2WriteRoleTemplate(t *testing.T, dir, id, content string) {
	t.Helper()
	roleDir := filepath.Join(dir, ".coagents", "roles")
	if err := os.MkdirAll(roleDir, 0o755); err != nil {
		t.Fatalf("MkdirAll 角色目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(roleDir, id+".toml"), []byte(content), 0o644); err != nil {
		t.Fatalf("写工作区角色模板 %s: %v", id, err)
	}
}

func p2WriteGlobalRoleTemplate(t *testing.T, globalDir, id, content string) {
	t.Helper()
	roleDir := filepath.Join(globalDir, "roles")
	if err := os.MkdirAll(roleDir, 0o755); err != nil {
		t.Fatalf("MkdirAll 用户角色目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(roleDir, id+".toml"), []byte(content), 0o644); err != nil {
		t.Fatalf("写用户角色模板 %s: %v", id, err)
	}
}

func p2FrozenRole(sess engine.SessionState, member string) *agent.FrozenRole {
	for i := range sess.FrozenRules.Roles {
		if string(sess.FrozenRules.Roles[i].Member) == member {
			return &sess.FrozenRules.Roles[i]
		}
	}
	return nil
}

// TestP2RoleTemplatesWorkspaceAndGlobalOverrides 覆盖真实 roles.LoadAll 路径下的角色模板目录：
// WithGlobalDir 用户模板（Source=user）、工作区 .coagents/roles 模板（Source=workspace）、disabled 模板
// （Enabled=false）；模板写盘/切换工作区后 Projection 缓存刷新；自定义只读角色作默认角色可成功启动，
// FrozenRules 保留模板真实 Prompt/AgentID/Model；自定义写角色默认成员被拒（不冻结、无 Runner）；
// 改成同一模板集里的只读角色后成功；模板解析失败时 RoleTemplates 保守给一条 Enabled=false Error，
// SubmitInput 明确报错且不调 Engine，同一草稿修复后仍可成功。
func TestP2RoleTemplatesWorkspaceAndGlobalOverrides(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	userDir := filepath.Join(t.TempDir(), "global")
	p2WriteGlobalRoleTemplate(t, userDir, "scout", p2ScoutTOML)
	p2WriteRoleTemplate(t, f.repo, "scribe", p2ScribeTOML)
	p2WriteRoleTemplate(t, f.repo, "retired", p2RetiredTOML)
	b := p2Backend(t, f,
		workbench.WithGlobalDir(userDir),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
	)

	p0 := b.Projection()
	m0 := p2RoleMap(p0.RoleTemplates)
	if len(p0.RoleTemplates) != 6 {
		t.Fatalf("RoleTemplates 应为 3 内置 + scout(user) + scribe/retired(workspace)，实际 %+v", p0.RoleTemplates)
	}
	p2AssertBuiltins(t, p0.RoleTemplates)
	if rt, ok := m0["scout"]; !ok || !rt.Enabled || rt.Error != "" || rt.Source != "user" {
		t.Fatalf("全局用户模板 scout 应为 Enabled=true、Source=user：%+v", m0["scout"])
	}
	if rt, ok := m0["scribe"]; !ok || !rt.Enabled || rt.Error != "" || rt.Source != "workspace" {
		t.Fatalf("工作区模板 scribe 应为 Enabled=true、Source=workspace：%+v", m0["scribe"])
	}
	if rt, ok := m0["retired"]; !ok || rt.Enabled || rt.Error != "" || rt.Source != "workspace" {
		t.Fatalf("disabled 工作区模板 retired 应为 Enabled=false、Source=workspace：%+v", m0["retired"])
	}
	cv := ui.NewController(b).View()
	for _, opt := range cv.RoleOptions {
		if opt == "retired" {
			t.Fatalf("已停用模板 retired 不得进入 RoleOptions：%v", cv.RoleOptions)
		}
	}
	if len(cv.RoleOptions) == 0 {
		t.Fatalf("RoleOptions 应包含启用模板：%v", cv.RoleOptions)
	}

	// 缓存按目录签名刷新：同一目录新增模板文件后 Projection 应看到它（不需要重启/重新 New）。
	p2WriteRoleTemplate(t, f.repo, "probe", p2ProbeTOML)
	if rt, ok := p2RoleMap(b.Projection().RoleTemplates)["probe"]; !ok || !rt.Enabled || rt.Source != "workspace" {
		t.Fatalf("角色目录新增模板后 Projection 应刷新并包含 probe：%+v", b.Projection().RoleTemplates)
	}

	// 自定义只读角色 scout 作默认角色：session.start 成功，FrozenRules 使用模板真实 Prompt/AgentID/Model。
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "scout"}); err != nil {
		t.Fatalf("open-workspace(role=scout): %v", err)
	}
	if d := p2FindSession(t, b.Projection(), "ws-1"); d.DefaultRole != "scout" || d.Frozen {
		t.Fatalf("草稿应使用自定义只读角色 scout：%+v", d)
	}
	const scoutInput = "请侦察仓库\n"
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: scoutInput}); err != nil {
		t.Fatalf("自定义只读角色 scout 首条输入应成功: %v", err)
	}
	run1, run1State := p2CurrentRun(t, f, "ws-1")
	step1 := p2StepByKind(t, run1State, engine.StepKindInitial)
	p2WaitStep(t, f, run1, step1.ID, engine.StepDone)
	ep1 := f.eng.Projection()
	sess1 := ep1.Sessions["ws-1"]
	if !sess1.Frozen || sess1.DefaultRole != "scout" {
		t.Fatalf("自定义只读角色应冻结为 defaultRole=scout：%+v", sess1)
	}
	fr := p2FrozenRole(sess1, "scout.scout")
	if fr == nil {
		t.Fatalf("FrozenRules 应包含 scout 模板成员 scout.scout：%+v", sess1.FrozenRules.Roles)
	}
	if fr.RoleID != "scout" || fr.AgentID != "fixture-agent" || fr.Model.Mode != "pick" || fr.Model.Selected != "fixture-model" ||
		!strings.Contains(fr.Prompt, "只读侦察员") || fr.Sandbox != "read-only" {
		t.Fatalf("scout 冻结角色应保留模板真实 Prompt/AgentID/Model/Sandbox：%+v", fr)
	}
	bind, ok := sess1.Bindings["scout.scout"]
	if !ok || bind.AgentID != "fixture-agent" || bind.Driver != "fixture-agent" || bind.Model.Mode != "pick" || bind.Model.Selected != "fixture-model" || bind.Cwd != f.repo {
		t.Fatalf("scout 绑定应保留模板真实 AgentID/Model 且 Cwd=dir：%+v", bind)
	}
	step1Full := ep1.Runs[run1].Steps[step1.ID]
	if step1Full.MemberID != "scout.scout" || step1Full.RoleID != "scout" || step1Full.Kind != engine.StepKindInitial || step1Full.Prompt != scoutInput || !step1Full.ReadOnly {
		t.Fatalf("自定义只读首步应使用 scout 成员与原文：%+v", step1Full)
	}
	s1Proj := p2FindSession(t, b.Projection(), "ws-1")
	if s1Proj.Model != "fixture-model" || s1Proj.DriverID != "fixture-agent" {
		t.Fatalf("冻结会话 Projection 应映射模板真实 Model/DriverID：%+v", s1Proj)
	}
	msgs1, auth1, err1 := b.M3SessionFeed("ws-1")
	if err1 != nil || !auth1 || len(msgs1) != 2 {
		t.Fatalf("自定义角色首轮 feed 应可读：msgs=%d auth=%v err=%v", len(msgs1), auth1, err1)
	}
	if u := p2FeedByID(t, msgs1, "feed-user-"+run1); u.Body != scoutInput {
		t.Fatalf("自定义角色用户原文 feed 应逐字节一致：%+v", u)
	}
	if r := p2FeedByID(t, msgs1, "feed-result-"+step1.ID); r.Author != "scout.scout" {
		t.Fatalf("自定义角色结果 feed 作者应为 scout.scout：%+v", r)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("自定义只读角色应恰好调用一次 Runner，实际 %d", got)
	}

	// 自定义写角色 scribe 作默认角色：首条输入明确拒绝，Engine/草稿/Runner 均不变。
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "scribe"}); err != nil {
		t.Fatalf("open-workspace(role=scribe): %v", err)
	}
	if active := b.Projection().ActiveSessionID; active != "ws-2" {
		t.Fatalf("自定义写角色草稿应为 ws-2，实际 %q", active)
	}
	epBeforeWrite := f.eng.Projection()
	hitsBeforeWrite := hits.Load()
	errWrite := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-2", Text: "用写角色写代码"})
	if errWrite == nil || !strings.Contains(errWrite.Error(), "写角色") || !strings.Contains(errWrite.Error(), "只读") {
		t.Fatalf("自定义写角色默认成员必须被明确拒绝（需工作包/受信写计划）：%v", errWrite)
	}
	if !reflect.DeepEqual(epBeforeWrite, f.eng.Projection()) {
		t.Fatalf("自定义写角色拒绝不得创建/冻结 Engine 会话：\nbefore=%+v\nafter=%+v", epBeforeWrite, f.eng.Projection())
	}
	if hits.Load() != hitsBeforeWrite {
		t.Fatalf("自定义写角色拒绝不得触发 Runner：before=%d after=%d", hitsBeforeWrite, hits.Load())
	}
	if d := p2FindSession(t, b.Projection(), "ws-2"); d.Frozen || d.Closed || d.DefaultRole != "scribe" || d.Run != nil {
		t.Fatalf("自定义写角色拒绝后草稿应保留未冻结：%+v", d)
	}

	// 同一草稿改回同一模板集里的只读角色 scout 后成功冻结（写拒绝不是永久封死草稿）。
	if err := b.Submit(ui.Command{Kind: "set-default-role", SessionID: "ws-2", Role: "scout"}); err != nil {
		t.Fatalf("set-default-role(scout): %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-2", Text: "改回只读 scout 后输入"}); err != nil {
		t.Fatalf("改写角色草稿改回只读 scout 后应可启动: %v", err)
	}
	run2, run2State := p2CurrentRun(t, f, "ws-2")
	step2 := p2StepByKind(t, run2State, engine.StepKindInitial)
	p2WaitStep(t, f, run2, step2.ID, engine.StepDone)
	if sess2 := f.eng.Projection().Sessions["ws-2"]; !sess2.Frozen || sess2.DefaultRole != "scout" {
		t.Fatalf("改回只读 scout 后应冻结 defaultRole=scout：%+v", sess2)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("自定义只读两轮应恰好 Runner 两次，实际 %d", got)
	}

	// 切换工作区目录：缓存按 dir 刷新，不应继续显示 repo1 的工作区模板；用户模板 scout 仍全局生效。
	repo2 := initTestRepo(t)
	p2WriteRoleTemplate(t, repo2, "lane", p2LaneTOML)
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: repo2, Role: "lane"}); err != nil {
		t.Fatalf("open-workspace(repo2, role=lane): %v", err)
	}
	pNew := b.Projection()
	if pNew.ActiveSessionID != "ws-3" {
		t.Fatalf("repo2 新草稿应为 ws-3：%q", pNew.ActiveSessionID)
	}
	mNew := p2RoleMap(pNew.RoleTemplates)
	if rt, ok := mNew["lane"]; !ok || !rt.Enabled || rt.Source != "workspace" {
		t.Fatalf("repo2 的 RoleTemplates 应含工作区模板 lane：%+v", pNew.RoleTemplates)
	}
	if rt, ok := mNew["scout"]; !ok || rt.Source != "user" {
		t.Fatalf("WithGlobalDir 用户模板 scout 应对所有工作区生效：%+v", pNew.RoleTemplates)
	}
	for _, unwanted := range []string{"scribe", "retired", "probe"} {
		if _, ok := mNew[unwanted]; ok {
			t.Fatalf("切到 repo2 后不应展示 repo1 的工作区模板 %s：%+v", unwanted, pNew.RoleTemplates)
		}
	}

	// 模板解析失败：RoleTemplates 保守给一条 Enabled=false 的 Error；SubmitInput 明确报错且不调 Engine；
	// 修复（删除坏文件）后同一草稿可正常冻结。
	repo3 := initTestRepo(t)
	p2WriteRoleTemplate(t, repo3, "broken", p2BrokenTOML)
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: repo3}); err != nil {
		t.Fatalf("open-workspace(repo3): %v", err)
	}
	pBad := b.Projection()
	if pBad.ActiveSessionID != "ws-4" {
		t.Fatalf("repo3 新草稿应为 ws-4：%q", pBad.ActiveSessionID)
	}
	if len(pBad.RoleTemplates) != 1 || pBad.RoleTemplates[0].Enabled || strings.TrimSpace(pBad.RoleTemplates[0].Error) == "" {
		t.Fatalf("LoadAll 失败时 RoleTemplates 应保守返回一条 Enabled=false 的 Error 摘要：%+v", pBad.RoleTemplates)
	}
	if d := p2FindSession(t, pBad, "ws-4"); d.Frozen || d.Closed || d.DefaultRole != "" {
		t.Fatalf("模板失败时草稿仍应保留、无可用默认角色：%+v", d)
	}
	epBad := f.eng.Projection()
	hitsBad := hits.Load()
	errBad := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-4", Text: "坏模板下不能启动"})
	if errBad == nil || !strings.Contains(errBad.Error(), "角色模板") {
		t.Fatalf("模板加载失败时 SubmitInput 应明确报错，实际 %v", errBad)
	}
	if !reflect.DeepEqual(epBad, f.eng.Projection()) {
		t.Fatal("模板加载失败时不得创建/冻结 Engine 会话")
	}
	if hits.Load() != hitsBad {
		t.Fatal("模板加载失败时不得触发 Runner")
	}
	if d := p2FindSession(t, b.Projection(), "ws-4"); d.Frozen || d.Closed {
		t.Fatalf("模板加载失败后草稿应保留：%+v", d)
	}
	if err := os.Remove(filepath.Join(repo3, ".coagents", "roles", "broken.toml")); err != nil {
		t.Fatalf("删除坏模板: %v", err)
	}
	pFixed := b.Projection()
	p2AssertBuiltins(t, pFixed.RoleTemplates)
	if rt, ok := p2RoleMap(pFixed.RoleTemplates)["scout"]; !ok || rt.Source != "user" || !rt.Enabled {
		t.Fatalf("删除坏模板后 RoleTemplates 应恢复并仍含用户模板 scout：%+v", pFixed.RoleTemplates)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-4", Text: "修复模板后输入"}); err != nil {
		t.Fatalf("模板修复后同一草稿应可提交: %v", err)
	}
	run4, run4State := p2CurrentRun(t, f, "ws-4")
	step4 := p2StepByKind(t, run4State, engine.StepKindInitial)
	p2WaitStep(t, f, run4, step4.ID, engine.StepDone)
	if sess4 := f.eng.Projection().Sessions["ws-4"]; !sess4.Frozen || sess4.DefaultRole != "analyst" {
		t.Fatalf("模板修复后默认角色应回落首个启用内置角色 analyst：%+v", sess4)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("三次成功启动应恰好 Runner 三次，实际 %d", got)
	}
}

// TestP2StartAliasAndEmptyInputDoNotMutate 覆盖 start 与 submit-input 共用映射、空/仅空白输入拒绝、
// 未知目标报 ui.ErrNoSession，以及 start 别名首条输入原文（含前后空白）逐字节进入 prompt/feed。
func TestP2StartAliasAndEmptyInputDoNotMutate(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	b := p2Backend(t, f,
		workbench.WithGlobalDir(t.TempDir()),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
	)
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	ep0 := f.eng.Projection()
	for _, text := range []string{"", "   ", "\n\t "} {
		for _, kind := range []string{"submit-input", "start"} {
			err := b.Submit(ui.Command{Kind: kind, SessionID: "ws-1", Text: text})
			if err == nil || !strings.Contains(err.Error(), "输入内容为空") {
				t.Fatalf("%s 空/仅空白输入（%q）应明确报错，实际 %v", kind, text, err)
			}
		}
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-none", Text: "未知目标"}); !errors.Is(err, ui.ErrNoSession) {
		t.Fatalf("submit-input 未知目标应返回包装 ui.ErrNoSession 的错误，实际 %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", Text: ""}); err == nil {
		t.Fatal("空 SessionID/空文本应报错")
	}
	if !reflect.DeepEqual(ep0, f.eng.Projection()) {
		t.Fatal("空/未知输入不得改变 Engine 投影")
	}
	if d := p2FindSession(t, b.Projection(), "ws-1"); d.Frozen || d.Closed {
		t.Fatalf("空输入后草稿应保留未冻结：%+v", d)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("空/未知输入不得触发 Runner，实际 %d", got)
	}

	raw := "  start 别名首条（保留前导/尾随空白） "
	if err := b.Submit(ui.Command{Kind: "start", SessionID: "ws-1", Text: raw}); err != nil {
		t.Fatalf("start 别名首条输入: %v", err)
	}
	runID, run := p2CurrentRun(t, f, "ws-1")
	step := p2StepByKind(t, run, engine.StepKindInitial)
	p2WaitStep(t, f, runID, step.ID, engine.StepDone)
	ep1 := f.eng.Projection()
	if st := ep1.Runs[runID].Steps[step.ID]; st == nil || st.Prompt != raw || st.Status != engine.StepDone {
		t.Fatalf("start 别名应逐字节保留原文并完成 initial step：%+v", st)
	}
	msgs, auth, err := b.M3SessionFeed("ws-1")
	if err != nil || !auth {
		t.Fatalf("start 后 feed: auth=%v err=%v", auth, err)
	}
	if u := p2FeedByID(t, msgs, "feed-user-"+runID); u.Body != raw {
		t.Fatalf("start 别名用户原文 feed 应逐字节一致：%+v", u)
	}
	if p := b.Projection(); !p2FindSession(t, p, "ws-1").Frozen || p.ActiveSessionID != "ws-1" {
		t.Fatalf("start 后 Projection 应为同 ID 冻结会话：%+v", p)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("start 应恰好触发一次 Runner，实际 %d", got)
	}
}

// TestP2ConcurrentControlPlaneProjectionAndDraftEdits 覆盖并发控制面：并发 new-session 不得产生
// 重复/冲突 ID（Submit 串行化）、并发 Projection 读取与 set-model/set-default-role 编辑不得竞态/丢状态；
// 全程 Engine 投影不变、无 Runner 调用。
func TestP2ConcurrentControlPlaneProjectionAndDraftEdits(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithMissionRef("refs/heads/main"))
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	epBefore := f.eng.Projection()

	const creators = 4
	var wg sync.WaitGroup
	errCh := make(chan error, creators)
	for i := 0; i < creators; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := b.Submit(ui.Command{Kind: "new-session"}); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发 new-session 失败: %v", err)
	}
	p := b.Projection()
	if len(p.Sessions) != creators+1 {
		t.Fatalf("并发 new-session 后应有 %d 个草稿，实际 %d：%+v", creators+1, len(p.Sessions), p.Sessions)
	}
	ids := map[string]bool{}
	for _, s := range p.Sessions {
		if ids[s.ID] {
			t.Fatalf("并发 new-session 产生重复 ID %q：%+v", s.ID, p.Sessions)
		}
		ids[s.ID] = true
		if s.Frozen || s.Run != nil || s.Closed {
			t.Fatalf("并发新建的草稿应为未冻结、无 run、未关闭：%+v", s)
		}
	}
	if p.ActiveSessionID == "" || !ids[p.ActiveSessionID] {
		t.Fatalf("并发 new-session 后 active 应指向真实草稿：%q", p.ActiveSessionID)
	}
	if !reflect.DeepEqual(epBefore, f.eng.Projection()) {
		t.Fatal("并发草稿创建不得改变 Engine 投影")
	}

	// 并发读取 Projection + 并发修改 active 草稿的 model/默认角色；结果必须是两个合法选择之一且无错误。
	const readers, rounds, writers = 6, 20, 12
	var wg2 sync.WaitGroup
	errCh2 := make(chan error, 64)
	for r := 0; r < readers; r++ {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			for i := 0; i < rounds; i++ {
				proj := b.Projection()
				if proj.ActiveSessionID == "" {
					errCh2 <- errors.New("并发 Projection 出现空 ActiveSessionID")
					return
				}
			}
		}()
	}
	for w := 0; w < writers; w++ {
		wg2.Add(1)
		go func(w int) {
			defer wg2.Done()
			if err := b.Submit(ui.Command{Kind: "set-model", Model: []string{"m-a", "m-b"}[w%2]}); err != nil {
				errCh2 <- err
				return
			}
			if err := b.Submit(ui.Command{Kind: "set-default-role", Role: []string{"coder", "analyst"}[w%2]}); err != nil {
				errCh2 <- err
			}
		}(w)
	}
	wg2.Wait()
	close(errCh2)
	for err := range errCh2 {
		t.Fatalf("并发 Projection/草稿编辑失败: %v", err)
	}
	pEnd := b.Projection()
	if len(pEnd.Sessions) != creators+1 {
		t.Fatalf("并发编辑不得丢失草稿：%d", len(pEnd.Sessions))
	}
	active := p2FindSession(t, pEnd, pEnd.ActiveSessionID)
	if active.Frozen || active.Closed || active.Run != nil {
		t.Fatalf("并发编辑后 active 仍是未冻结草稿：%+v", active)
	}
	if active.Model != "m-a" && active.Model != "m-b" {
		t.Fatalf("并发 set-model 结果应为 m-a/m-b 之一：%+v", active)
	}
	if active.DefaultRole != "analyst" && active.DefaultRole != "coder" {
		t.Fatalf("并发 set-default-role 结果应为 analyst/coder 之一：%+v", active)
	}
	if !reflect.DeepEqual(epBefore, f.eng.Projection()) {
		t.Fatal("并发控制面编辑不得改变 Engine 投影")
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("并发控制面编辑不得触发 Runner，实际 %d", got)
	}
}

// TestP2ConcurrentSubmitInputSerializesSingleStart 覆盖并发 SubmitInput 同一草稿：Submit 串行化保证
// 恰有一次 session.start 成功；另一次在首个 run 仍在飞/排队时被明确拒绝（运行中不排队），不会重复冻结
// 或产生第二个 run；最终 Engine 只有一个冻结会话/run，Runner 只调用一次。
func TestP2ConcurrentSubmitInputSerializesSingleStart(t *testing.T) {
	hits := &atomic.Int64{}
	gateToken := "P2-GATE-CONC"
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var once sync.Once
	releaseRunner := func() { once.Do(func() { close(release) }) }
	defer releaseRunner()
	f := newFixtureWithRunner(t, hits, p2GatedRunner(hits, started, p2Gate{token: gateToken, release: release}))
	b := p2Backend(t, f,
		workbench.WithGlobalDir(t.TempDir()),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
	)
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}

	const n = 2
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: fmt.Sprintf("并发首条 %d %s", i, gateToken)})
		}(i)
	}
	wg.Wait()
	close(errs)
	okCount, failCount := 0, 0
	failMsg := ""
	for err := range errs {
		if err == nil {
			okCount++
		} else {
			failCount++
			failMsg = err.Error()
		}
	}
	if okCount != 1 || failCount != 1 {
		t.Fatalf("并发提交同一草稿应恰有一次成功、一次运行中拒绝，实际 ok=%d fail=%d failMsg=%q", okCount, failCount, failMsg)
	}
	if !strings.Contains(failMsg, "运行中不排队") {
		t.Fatalf("失败方应为运行中不排队/不续聊拒绝，实际 %q", failMsg)
	}
	ep := f.eng.Projection()
	if len(ep.Sessions) != 1 || len(ep.Runs) != 1 {
		t.Fatalf("并发 SubmitInput 不得重复冻结/建第二个 run：sessions=%d runs=%d", len(ep.Sessions), len(ep.Runs))
	}
	sess := ep.Sessions["ws-1"]
	if !sess.Frozen || len(sess.RunIDs) != 1 || sess.RunIDs[0] != "ws-1-run-1" {
		t.Fatalf("并发 SubmitInput 后应恰好一个冻结会话/run：%+v", sess)
	}
	p := b.Projection()
	if len(p.Sessions) != 1 || !p2FindSession(t, p, "ws-1").Frozen {
		t.Fatalf("成功后 Projection 应只剩同 ID 冻结会话：%+v", p)
	}
	releaseRunner()
	runID, run := p2CurrentRun(t, f, "ws-1")
	step := p2StepByKind(t, run, engine.StepKindInitial)
	p2WaitStep(t, f, runID, step.ID, engine.StepDone)
	if got := hits.Load(); got != 1 {
		t.Fatalf("并发提交只应触发一次 Runner，实际 %d", got)
	}
}

// TestP2CancelQueuedStepWarningsFlowToProjectionNotice 覆盖统一提交 helper 的警告语义：
// 取消一个 running 步骤（Accepted，无告警）与一个 queued 步骤；queued 步骤取消已生效但 post-commit
// feed 写入因 feed.jsonl 损坏失败 → Engine 返回 Accepted=true + Warnings，Backend 不把成功变失败、
// 不因 feed 失败回滚真实取消状态，并把最近告警放进 Projection.Notice（UI 可见）。
func TestP2CancelQueuedStepWarningsFlowToProjectionNotice(t *testing.T) {
	hits := &atomic.Int64{}
	gateToken := "P2-GATE-WARN"
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var once sync.Once
	releaseRunner := func() { once.Do(func() { close(release) }) }
	defer releaseRunner()
	f := newFixtureWithRunner(t, hits, p2GatedRunner(hits, started, p2Gate{token: gateToken, release: release}))
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithMissionRef("refs/heads/main"))
	f.start()

	// 同成员两步：WP-A 运行中（gated）、WP-B 排队（同一成员互斥），未启动的 queued 步骤取消会写 feed。
	steps := f.submitPackageBatch(f.runID, "cmd-p2-warn", []agent.WorkPackage{
		{ID: "WP-A", Goal: "阻塞 " + gateToken, Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		{ID: "WP-B", Goal: "排队等待", Owns: []string{"src/b.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	})
	if len(steps) != 2 {
		t.Fatalf("前置：应登记 running+queued 两个真实步骤，实际 %v", steps)
	}
	p2WaitStep(t, f, f.runID, steps[0], engine.StepRunning)
	p2WaitStep(t, f, f.runID, steps[1], engine.StepQueued)
	select {
	case <-started:
	case <-time.After(p2WaitTimeout):
		t.Fatal("等待 gated Runner 启动超时")
	}

	// 损坏 feed.jsonl：queued 步骤取消的 post-commit feed 写入失败，Engine 应如实 Accepted=true+Warnings。
	feedPath := filepath.Join(f.st.RunDir(f.runID), "feed.jsonl")
	af, err := os.OpenFile(feedPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("打开 feed.jsonl 制造损坏: %v", err)
	}
	if _, err := af.WriteString("{not-a-valid-feed-line\n"); err != nil {
		_ = af.Close()
		t.Fatalf("写入损坏 feed 行: %v", err)
	}
	if err := af.Close(); err != nil {
		t.Fatalf("关闭 feed.jsonl: %v", err)
	}

	if err := b.Submit(ui.Command{Kind: "cancel", SessionID: f.sessionID, Fields: map[string]string{"runId": f.runID}}); err != nil {
		t.Fatalf("queued 步骤取消应 Accepted=true+Warnings（后置 feed 失败不得变成取消失败）: %v", err)
	}
	p := b.Projection()
	if !strings.Contains(p.Notice, "未落盘") || !strings.Contains(p.Notice, "feed") {
		t.Fatalf("成功但带 Warnings 的取消应把最近告警放进 Projection.Notice，实际 %q", p.Notice)
	}

	// 真实取消状态不回滚：running → cancelling（阻塞 Runner 未返回），queued → cancelled。
	ep := f.eng.Projection()
	if s := ep.Runs[f.runID].Steps[steps[0]]; s == nil || s.Status != engine.StepCancelling || !s.CancelRequested {
		t.Fatalf("running 步骤取消应继续生效为 cancelling：%+v", s)
	}
	if s := ep.Runs[f.runID].Steps[steps[1]]; s == nil || s.Status != engine.StepCancelled || !s.CancelRequested {
		t.Fatalf("queued 步骤取消应已生效为 cancelled（不因 feed 失败回滚）：%+v", s)
	}
	if run := p2FindSession(t, p, f.sessionID).Run; run == nil || run.Status != "cancelling" || run.Stopped || run.StopEvidence != "" {
		t.Fatalf("告警场景不应伪造停止事实，run 应保守 cancelling：%+v", run)
	}
	// M2：失败命令不改写 lastWarning；随后成功的本地控制面命令应清空最近告警。
	if err := b.Submit(ui.Command{Kind: "set-model", SessionID: "ws-none", Model: "x"}); err == nil {
		t.Fatal("对未知草稿 set-model 应返回错误")
	}
	if got := b.Projection().Notice; got != p.Notice {
		t.Fatalf("失败命令不得改写 lastWarning：before=%q after=%q", p.Notice, got)
	}
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
		t.Fatalf("告警后成功的 open-workspace: %v", err)
	}
	if got := b.Projection().Notice; got != "" {
		t.Fatalf("成功的本地控制面命令（open-workspace）应清空 lastWarning，实际 %q", got)
	}

	releaseRunner()
	p2WaitStep(t, f, f.runID, steps[0], engine.StepCancelled)
	if s := f.eng.Projection().Runs[f.runID].Steps[steps[0]]; s.StopFacts != nil && s.StopFacts.ProvenStopped() {
		t.Fatalf("告警场景的取消终态也不得伪造 ProvenStopped：%+v", s.StopFacts)
	}
}

// TestP2SubmitInputWorkMergeOptInAndValidation 覆盖 ui.Command.WorkMerge 的控制面边界：
//   - 非法值（含未知/大小写/空白）在首条输入冻结前拒绝，Engine 投影/草稿/Runner 均不变；
//   - 显式 auto 作为 opt-in 同时写入冻结会话 Merge 与 FrozenRules.Merge（Engine 发布门禁读取后者）；
//   - 空值默认 manual 保持既有语义（本测试的非法尝试之后仍能以 auto 正常启动）；
//   - 会话冻结后显式再传 WorkMerge 直接拒绝，不新建 run、不调用 Runner，绝不静默改冻结模式。
func TestP2SubmitInputWorkMergeOptInAndValidation(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	b := p2Backend(t, f,
		workbench.WithGlobalDir(t.TempDir()),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
	)
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	beforeInvalid := f.eng.Projection()
	for _, raw := range []string{"bogus", "AUTO", " auto", "manual ", "auto,main=manual"} {
		err := b.Submit(ui.Command{Kind: "submit-input", Text: "不应冻结", WorkMerge: raw})
		if err == nil || !strings.Contains(err.Error(), "非法 work 合并模式") || !strings.Contains(err.Error(), "auto 或 manual") {
			t.Fatalf("WorkMerge=%q 应被明确拒绝并说明可选值，err=%v", raw, err)
		}
	}
	if afterInvalid := f.eng.Projection(); !reflect.DeepEqual(beforeInvalid, afterInvalid) {
		t.Fatalf("非法 WorkMerge 不得改变 Engine 投影/冻结会话：\nbefore=%+v\nafter=%+v", beforeInvalid, afterInvalid)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("非法 WorkMerge 不得调用 Runner，实际 %d 次", got)
	}
	active := b.Projection().ActiveSessionID
	if active == "" || active == f.sessionID {
		t.Fatalf("非法拒绝后应保留未冻结草稿为活动会话，实际 %q", active)
	}
	if d := p2FindSession(t, b.Projection(), active); d.Frozen || d.Closed || d.Run != nil {
		t.Fatalf("非法 WorkMerge 后草稿应仍可编辑且未冻结：%+v", d)
	}

	if err := b.Submit(ui.Command{Kind: "submit-input", Text: "显式 auto 合并", WorkMerge: "auto"}); err != nil {
		t.Fatalf("显式 WorkMerge=auto 应能启动: %v", err)
	}
	ep := f.eng.Projection()
	sess, ok := ep.Sessions[active]
	if !ok || !sess.Frozen {
		t.Fatalf("提交后应冻结真实会话 %s：%+v", active, ep.Sessions)
	}
	if sess.Merge != "auto" || sess.FrozenRules.Merge != "auto" {
		t.Fatalf("显式 auto 应同时写入会话 Merge 与冻结规则 Merge，实际 sess=%q rules=%q", sess.Merge, sess.FrozenRules.Merge)
	}
	var runID string
	for id, run := range ep.Runs {
		if run.SessionID == active {
			runID = id
			if run.Merge != "auto" {
				t.Fatalf("新 run 的 Merge 应为 auto，实际 %q", run.Merge)
			}
		}
	}
	if runID == "" {
		t.Fatalf("显式 auto 提交后应有真实 run（session=%s）", active)
	}
	run := ep.Runs[runID]
	step := p2StepByKind(t, run, engine.StepKindInitial)
	p2WaitStep(t, f, runID, step.ID, engine.StepDone)
	if got := hits.Load(); got != 1 {
		t.Fatalf("显式 auto 首轮应恰好调用 Runner 1 次，实际 %d", got)
	}

	runsBefore := len(f.eng.Projection().Runs)
	err := b.Submit(ui.Command{Kind: "submit-input", Text: "续聊不应改合并模式", WorkMerge: "manual"})
	if err == nil || !strings.Contains(err.Error(), "已冻结") || !strings.Contains(err.Error(), "更改合并模式") {
		t.Fatalf("冻结会话显式更改 WorkMerge 应被拒绝，err=%v", err)
	}
	if got := len(f.eng.Projection().Runs); got != runsBefore {
		t.Fatalf("拒绝更改冻结合并模式不得创建新 run：before=%d after=%d", runsBefore, got)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("拒绝更改冻结合并模式不得调用 Runner：want 1 got %d", got)
	}
	if s := f.eng.Projection().Sessions[active]; s.Merge != "auto" || s.FrozenRules.Merge != "auto" {
		t.Fatalf("拒绝后冻结 Merge 必须保持 auto：sess=%q rules=%q", s.Merge, s.FrozenRules.Merge)
	}
}
