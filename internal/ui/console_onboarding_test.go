package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

func consoleOnboardingRectInWindow(t *testing.T, tt *myui.Tester, text string, w, h float32) myui.Rect {
	t.Helper()
	r, ok := tt.Find(text)
	if !ok {
		t.Fatalf("%dx%d 未找到 %q；texts=%v", int(w), int(h), text, tt.Texts())
	}
	if r.X < 0 || r.Y < 0 || r.X+r.W > w+0.5 || r.Y+r.H > h+0.5 {
		t.Fatalf("%dx%d 的 %q 超出窗口：%+v", int(w), int(h), text, r)
	}
	return r
}

// TestConsoleOnboardingGuardOnlyPristineRecognizedBackend 锁定空态守卫：仅已识别后端且无任何工作区/会话/内容时
// 才显示首次启动引导；未知/空后端（旧调用与测试 fake）与任何已有状态都保留既有控制台。Notice/StopBanner 允许存在
// （打开失败时仍留在引导页显示真实错误）。
func TestConsoleOnboardingGuardOnlyPristineRecognizedBackend(t *testing.T) {
	for _, kind := range []string{"local", "engine"} {
		if !m3ConsoleOnboardingActive(M3View{BackendKind: kind}) {
			t.Fatalf("kind=%q 的空白投影应进入首次启动引导", kind)
		}
	}
	for _, kind := range []string{"", "unknown"} {
		if m3ConsoleOnboardingActive(M3View{BackendKind: kind}) {
			t.Fatalf("kind=%q 不得冒充成已识别后端的首次启动引导", kind)
		}
	}
	withNotice := M3View{BackendKind: "local", Notice: "打开失败", StopBanner: "停止未证实"}
	if !m3ConsoleOnboardingActive(withNotice) {
		t.Fatal("引导页需要保留 Notice/StopBanner 显示真实错误，不得因此切走")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*M3View)
	}{
		{"workspace", func(v *M3View) { v.Workspace = `E:\repo` }},
		{"active-session", func(v *M3View) { v.ActiveSessionID = "s1" }},
		{"chat-run", func(v *M3View) { v.ChatRunID = "run-1" }},
		{"workspace-groups", func(v *M3View) { v.WorkspaceGroups = []WorkspaceGroupView{{Path: `E:\repo`}} }},
		{"sessions", func(v *M3View) { v.Sessions = []SessionView{{ID: "s1"}} }},
		{"cards", func(v *M3View) { v.Cards = []CardView{{ID: "c1"}} }},
		{"bubbles", func(v *M3View) { v.Bubbles = []BubbleView{{Message: Message{ID: "m1"}}} }},
		{"queued-inputs", func(v *M3View) { v.QueuedInputs = []QueuedInput{{}} }},
		{"frozen", func(v *M3View) { v.Frozen = true }},
		{"running", func(v *M3View) { v.Running = true }},
		{"detail-open", func(v *M3View) { v.DetailOpen = true }},
		{"card-confirm", func(v *M3View) { v.CardConfirm = &CardConfirmView{CardID: "c1"} }},
		{"card-submitting", func(v *M3View) { v.CardSubmitting = &CardSubmittingView{CardID: "c1"} }},
		{"role-edit", func(v *M3View) { v.RoleEdit = &RoleEditView{RoleID: "analyst"} }},
		{"role-delete", func(v *M3View) { v.RoleDelete = &RoleDeleteView{RoleID: "custom"} }},
	} {
		v := M3View{BackendKind: "engine"}
		tc.mutate(&v)
		if m3ConsoleOnboardingActive(v) {
			t.Fatalf("%s 存在时不得显示空白首次启动引导，必须保留既有控制台", tc.name)
		}
	}
}

// TestConsoleOnboardingEmptyLocalShowsGuideNotConsole 用真实 LocalEngine（未打开工作区、未创建任何会话）
// 在 1584×1067 与 1024×768 渲染生产可达首屏：居中引导卡含标题/三步/工作区输入/选择文件夹/打开工作区/
// 本地只读说明与精确命令；不出现旧控制台长文、输入坞、角色团队或 CLI 总览，不伪造角色/实例。
func TestConsoleOnboardingEmptyLocalShowsGuideNotConsole(t *testing.T) {
	for _, tc := range []struct{ w, h float32 }{{1584, 1067}, {1024, 768}} {
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
		c := NewM3Controller(eng)
		if v := c.View(); v.BackendKind != "local" || v.Workspace != "" || v.ActiveSessionID != "" || len(v.WorkspaceGroups) != 0 {
			t.Fatalf("%dx%d 前置应为真实 LocalEngine 空态：%+v", int(tc.w), int(tc.h), v)
		}
		actions := defaultM3Actions(c, M3Actions{})
		tt := myui.NewTester(func() {
			applyConsoleTheme()
			renderM3Root(c.View(), c, actions, nil)
		}, tc.w, tc.h)
		tt.Frame()

		for _, want := range []string{
			"开始使用", "从一个 Git 工作区开始",
			"打开一个本地文件夹建立工作区，开始本地只读使用；配置角色与多 CLI 协同需改用 engine 后端（见下方启动命令）。",
			"打开 Git 工作区", "配置角色与成员", "发起协同会话",
			"退出本窗口后用下方命令启动 engine 后端，再新建角色并添加本机 CLI 实例与模型。",
			"在 engine 后端中发送任务，各角色按工作包执行、审阅与合并。", "需 engine 后端",
			"工作区目录（Git 仓库）", "选择文件夹…", "打开工作区",
			"打开后自动创建草稿会话，可在左侧切换工作区与会话。",
			m3LocalBackendTitle, m3LocalBackendCapability, m3LocalBackendHowTo,
			"engine 后端启动命令：", m3EngineLaunchCommand(c.View()), m3LocalBackendCopyLabel,
		} {
			if !tt.HasText(want) {
				t.Fatalf("%dx%d 空态引导缺少 %q；texts=%v", int(tc.w), int(tc.h), want, tt.Texts())
			}
			_ = consoleOnboardingRectInWindow(t, tt, want, tc.w, tc.h)
		}
		for _, absent := range []string{
			"M3 群聊工作台", "会话规则与选择器", "角色团队（多成员 / 多实例）",
			"本机 Agent CLI", "默认角色", "新建会话", "当前工作区：", "已登记", "可用实例",
			"配置角色与成员，再发起会话让多个本机 CLI 智能体协同完成工作。",
			"在角色团队中新建角色，为角色添加多个本机 CLI 实例与模型。",
			"发送任务后各角色按工作包执行、审阅与合并，共同完成目标。",
		} {
			if tt.HasText(absent) {
				t.Fatalf("%dx%d 空态不应出现旧控制台内容/假数据 %q；texts=%v", int(tc.w), int(tc.h), absent, tt.Texts())
			}
		}
		if _, ok := tt.Find("发送"); ok {
			t.Fatalf("%dx%d 空态不应出现旧输入坞“发送”按钮；texts=%v", int(tc.w), int(tc.h), tt.Texts())
		}
		// 三步说明在目标宽屏与 1024 下同一行，均在引导卡内且不与标题重叠。
		first := consoleOnboardingRectInWindow(t, tt, "打开 Git 工作区", tc.w, tc.h)
		second := consoleOnboardingRectInWindow(t, tt, "配置角色与成员", tc.w, tc.h)
		third := consoleOnboardingRectInWindow(t, tt, "发起协同会话", tc.w, tc.h)
		if first.Y != second.Y || second.Y != third.Y || !(first.X < second.X && second.X < third.X) {
			t.Fatalf("%dx%d 三步说明应同行从左到右：%+v %+v %+v", int(tc.w), int(tc.h), first, second, third)
		}
		title := consoleOnboardingRectInWindow(t, tt, "从一个 Git 工作区开始", tc.w, tc.h)
		if title.Y+title.H > first.Y {
			t.Fatalf("%dx%d 主标题与步骤卡重叠：title=%+v step=%+v", int(tc.w), int(tc.h), title, first)
		}
		// 空态没有输入坞/会话侧栏，所有操作都在引导卡内；真实 LocalEngine 不得显示任何制作中的假角色/假实例。
		if tt.HasText("运行中") {
			t.Fatalf("%dx%d 空工作区不得显示运行中：texts=%v", int(tc.w), int(tc.h), tt.Texts())
		}
		tt.Close()
	}
}

// TestConsoleOnboardingOpensRealWorkspaceFromEmptyState：真实 LocalEngine 空态输入真实 Git 仓库路径并点击
// 「打开工作区」→ 进入完整控制台，空态消失；工作区名/规则卡/角色团队/CLI 总览/输入坞恢复真实投影。
func TestConsoleOnboardingOpensRealWorkspaceFromEmptyState(t *testing.T) {
	repo := initGitRepo(t)
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir(), ScopeGate: &recordingScopeGate{}})
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	actions := defaultM3Actions(c, M3Actions{})
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, actions, rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	if !tt.HasText("从一个 Git 工作区开始") {
		t.Fatalf("前置应为真实 LocalEngine 空态引导：texts=%v", tt.Texts())
	}
	if err := tt.Focus("Git 工作区目录"); err != nil {
		t.Fatalf("聚焦空态工作区输入失败：%v", err)
	}
	tt.Type(repo)
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()
	if c.View().Workspace != "" || !tt.HasText("从一个 Git 工作区开始") {
		t.Fatalf("仅输入目录、未点击打开时不得离开引导或改动投影：workspace=%q", c.View().Workspace)
	}
	if err := tt.Click("打开工作区"); err != nil {
		t.Fatalf("点击空态“打开工作区”失败：%v；texts=%v", err, tt.Texts())
	}
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()
	v := c.View()
	if v.Workspace != repo || v.ActiveSessionID == "" || len(v.WorkspaceGroups) == 0 {
		t.Fatalf("真实 open-workspace 后投影应进入工作区/草稿：workspace=%q active=%q groups=%+v", v.Workspace, v.ActiveSessionID, v.WorkspaceGroups)
	}
	if v.BackendKind != "local" {
		t.Fatalf("打开工作区不得改变只读后端类别：%q", v.BackendKind)
	}
	for _, want := range []string{
		"M3 群聊工作台", "当前工作区：" + m3WorkspaceName(repo), "会话规则与选择器", "发送",
		"角色团队（多成员 / 多实例）", "本机 Agent CLI", "选择文件夹…",
	} {
		if !tt.HasText(want) {
			t.Fatalf("打开真实工作区后应恢复完整控制台 %q；texts=%v", want, tt.Texts())
		}
	}
	if tt.HasText("从一个 Git 工作区开始") || tt.HasText("开始使用") {
		t.Fatalf("进入控制台后空态引导应消失；texts=%v", tt.Texts())
	}
	if !tt.HasText(m3LocalBackendTitle) {
		t.Fatalf("打开工作区后的 LocalEngine 只读引导仍应存在：texts=%v", tt.Texts())
	}
}

// TestConsoleOnboardingChooseFolderFlowAndCancel：空态「选择文件夹…」走既有 applyPickedWorkspaceFolder 顺序
// （先写输入信号再 OpenWorkspace）；取消（ok=false）不改输入/不打开/不写 Notice、留在引导。
func TestConsoleOnboardingChooseFolderFlowAndCancel(t *testing.T) {
	t.Run("picked real repo opens workspace", func(t *testing.T) {
		repo := initGitRepo(t)
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
		c := NewM3Controller(eng)
		var currents []string
		actions := defaultM3Actions(c, M3Actions{
			ChooseWorkspaceFolder: func(current string) (string, bool) {
				currents = append(currents, current)
				return repo, true
			},
		})
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			applyConsoleTheme()
			renderM3Root(c.View(), c, actions, rev)
		}, 1024, 768)
		defer tt.Close()
		tt.Frame()
		if err := tt.Click("选择文件夹…"); err != nil {
			t.Fatalf("点击空态“选择文件夹…”失败：%v；texts=%v", err, tt.Texts())
		}
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
		if len(currents) != 1 || currents[0] != "" {
			t.Fatalf("选择文件夹应把当前输入（初始为空）传给回调一次：%v", currents)
		}
		if v := c.View(); v.Workspace != repo || v.ActiveSessionID == "" {
			t.Fatalf("选中真实仓库后应打开工作区并创建草稿：workspace=%q active=%q", v.Workspace, v.ActiveSessionID)
		}
		if tt.HasText("从一个 Git 工作区开始") || !tt.HasText("M3 群聊工作台") || !tt.HasText("发送") {
			t.Fatalf("选中后应切到控制台（空态消失、发送恢复）：texts=%v", tt.Texts())
		}
	})

	t.Run("cancel keeps empty state untouched", func(t *testing.T) {
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
		c := NewM3Controller(eng)
		calls := 0
		actions := defaultM3Actions(c, M3Actions{
			ChooseWorkspaceFolder: func(current string) (string, bool) {
				calls++
				return `E:\never-used`, false
			},
		})
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			applyConsoleTheme()
			renderM3Root(c.View(), c, actions, rev)
		}, 1584, 1067)
		defer tt.Close()
		tt.Frame()
		if err := tt.Focus("Git 工作区目录"); err != nil {
			t.Fatalf("聚焦空态工作区输入失败：%v", err)
		}
		const typed = `E:\kept-input`
		tt.Type(typed)
		if err := tt.Click("选择文件夹…"); err != nil {
			t.Fatalf("点击“选择文件夹…”失败：%v", err)
		}
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
		v := c.View()
		if calls != 1 || v.Workspace != "" || v.ActiveSessionID != "" || v.Notice != "" {
			t.Fatalf("取消选择不得打开/改投影/写 Notice：calls=%d workspace=%q active=%q notice=%q", calls, v.Workspace, v.ActiveSessionID, v.Notice)
		}
		if !tt.HasText("从一个 Git 工作区开始") || tt.HasText("M3 群聊工作台") {
			t.Fatalf("取消后应留在空态引导：texts=%v", tt.Texts())
		}
	})
}

// TestConsoleOnboardingOpenFailureStaysOnGuideWithRealError：空态打开非 Git 目录必须留在引导、显示真实
// Notice，不进入控制台、不伪造成功/角色/实例。失败后重新输入真实 Git 仓库仍能打开（输入信号未被清空/污染）。
func TestConsoleOnboardingOpenFailureStaysOnGuideWithRealError(t *testing.T) {
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
	c := NewM3Controller(eng)
	notRepo := t.TempDir()
	repo := initGitRepo(t)
	rev := myui.NewSignal(0)
	pickCalls := 0
	actions := defaultM3Actions(c, M3Actions{
		ChooseWorkspaceFolder: func(current string) (string, bool) {
			pickCalls++
			return repo, true
		},
	})
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, actions, rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	if err := tt.Focus("Git 工作区目录"); err != nil {
		t.Fatalf("聚焦空态工作区输入失败：%v", err)
	}
	tt.Type(notRepo)
	if err := tt.Click("打开工作区"); err != nil {
		t.Fatalf("点击“打开工作区”失败：%v", err)
	}
	bump()
	v := c.View()
	if v.Workspace != "" || v.ActiveSessionID != "" {
		t.Fatalf("打开非 Git 目录失败后不得进入工作区/创建草稿：workspace=%q active=%q", v.Workspace, v.ActiveSessionID)
	}
	if strings.TrimSpace(v.Notice) == "" {
		t.Fatal("打开失败应留下真实 Notice（不能静默）")
	}
	if !tt.HasText("从一个 Git 工作区开始") || tt.HasText("M3 群聊工作台") {
		t.Fatalf("打开失败后应留在空态引导：texts=%v", tt.Texts())
	}
	if !tt.HasText(v.Notice) {
		t.Fatalf("空态引导应就近显示真实错误 %q：texts=%v", v.Notice, tt.Texts())
	}
	// 失败后仍可通过空态「选择文件夹…」选中真实 Git 仓库并进入控制台，证明失败没有破坏引导回调/投影。
	if err := tt.Click("选择文件夹…"); err != nil {
		t.Fatalf("失败后点击“选择文件夹…”失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	if pickCalls != 1 {
		t.Fatalf("失败后选择文件夹应调用回调一次：calls=%d", pickCalls)
	}
	if got := c.View().Workspace; got != repo {
		t.Fatalf("失败后选择真实仓库应成功打开：got=%q want=%q", got, repo)
	}
	if !tt.HasText("M3 群聊工作台") || tt.HasText("从一个 Git 工作区开始") {
		t.Fatalf("重试成功后应进入控制台：texts=%v", tt.Texts())
	}
}

// TestConsoleOnboardingOptionalActionsNoDeadButtons：无 ChooseWorkspaceFolder 时不渲染“选择文件夹…”；
// 无 CopyEngineLaunch 时不渲染复制按钮；点击注入的复制只调用一次回调、零 Engine 命令、不改投影。
func TestConsoleOnboardingOptionalActionsNoDeadButtons(t *testing.T) {
	t.Run("local without choose/copy actions", func(t *testing.T) {
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
		c := NewM3Controller(eng)
		before := c.View()
		opened := 0
		actions := M3Actions{OpenWorkspace: func(path string) { opened++ }}
		tt := myui.NewTester(func() {
			applyConsoleTheme()
			renderM3Root(c.View(), c, actions, nil)
		}, 1024, 768)
		tt.Frame()
		for _, want := range []string{"从一个 Git 工作区开始", "打开工作区", m3LocalBackendTitle, m3LocalBackendCapability, m3LocalBackendHowTo, m3EngineLaunchCommand(before)} {
			if !tt.HasText(want) {
				t.Fatalf("无可选动作时仍应显示 %q：texts=%v", want, tt.Texts())
			}
			_ = consoleOnboardingRectInWindow(t, tt, want, 1024, 768)
		}
		if err := tt.Click("打开工作区"); err != nil || opened != 1 {
			t.Fatalf("有 OpenWorkspace 回调时应可点击打开一次：err=%v opened=%d", err, opened)
		}
		if _, ok := tt.Find("选择文件夹…"); ok || tt.HasText("选择文件夹…") {
			t.Fatal("无 ChooseWorkspaceFolder 动作时不得渲染“选择文件夹…”按钮或文字")
		}
		if _, ok := tt.Find(m3LocalBackendCopyLabel); ok || tt.HasText(m3LocalBackendCopyLabel) {
			t.Fatal("无 CopyEngineLaunch 动作时不得渲染“复制启动命令”按钮或文字")
		}
		if tt.HasText("本地只读后端（LocalEngine）：角色模板仅展示") {
			t.Fatalf("空态不应带出旧控制台的只读角色说明：texts=%v", tt.Texts())
		}
		if c.View().Workspace != "" || c.View().Notice != "" {
			t.Fatalf("仅渲染空态不得改投影/写 Notice：%+v", c.View())
		}
		tt.Close()

		// 全部动作缺失时三个按钮均不渲染（不产生无操作的主 CTA），只保留真实说明。
		none := myui.NewTester(func() {
			applyConsoleTheme()
			renderM3Root(c.View(), c, M3Actions{}, nil)
		}, 1024, 768)
		defer none.Close()
		none.Frame()
		if !none.HasText("从一个 Git 工作区开始") {
			t.Fatalf("零动作时空态仍应显示真实说明：texts=%v", none.Texts())
		}
		for _, label := range []string{"打开工作区", "选择文件夹…", m3LocalBackendCopyLabel} {
			if _, ok := none.Find(label); ok {
				t.Fatalf("对应回调缺失时不得渲染无操作按钮/文字 %q：texts=%v", label, none.Texts())
			}
		}
	})

	t.Run("injected copy callback only once and zero engine commands", func(t *testing.T) {
		stub := &m3StubEngine{proj: Projection{BackendKind: "local"}}
		c := NewM3Controller(stub)
		copies := 0
		actions := M3Actions{CopyEngineLaunch: func() { copies++ }}
		tt := myui.NewTester(func() {
			applyConsoleTheme()
			renderM3Root(c.View(), c, actions, nil)
		}, 1024, 768)
		defer tt.Close()
		tt.Frame()
		if err := tt.Click(m3LocalBackendCopyLabel); err != nil {
			t.Fatalf("点击空态“复制启动命令”失败：%v；texts=%v", err, tt.Texts())
		}
		if copies != 1 || len(stub.commands()) != 0 {
			t.Fatalf("注入复制动作应恰调用一次且零 Engine 命令：copies=%d cmds=%+v", copies, stub.commands())
		}
		if c.View().Workspace != "" {
			t.Fatalf("复制启动命令不得打开工作区：%+v", c.View())
		}
	})
}

// TestConsoleOnboardingEngineShapeHasNoLocalGuide：engine 形态的空白投影也应显示引导，但不得显示 LocalEngine
// 只读说明/启动命令/复制按钮，不得把 engine 空态冒充成本地只读；1024×768 下关键内容在窗内。
func TestConsoleOnboardingEngineShapeHasNoLocalGuide(t *testing.T) {
	c := NewM3Controller(&m3StubEngine{proj: Projection{BackendKind: "engine"}})
	if v := c.View(); v.BackendKind != "engine" || v.Workspace != "" {
		t.Fatalf("前置应为 engine 形态空投影：%+v", v)
	}
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, M3Actions{OpenWorkspace: func(string) {}}, nil)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	for _, want := range []string{
		"从一个 Git 工作区开始", "打开 Git 工作区", "配置角色与成员", "发起协同会话", "打开工作区", "Engine 后端",
		"打开一个本地文件夹建立工作区，配置角色与成员，再发起会话让多个本机 CLI 智能体协同完成工作。",
		"在角色团队中新建角色，为角色添加多个本机 CLI 实例与模型。",
		"发送任务后各角色按工作包执行、审阅与合并，共同完成目标。",
	} {
		if !tt.HasText(want) {
			t.Fatalf("engine 空态缺少 %q：texts=%v", want, tt.Texts())
		}
	}
	for _, hidden := range []string{m3LocalBackendTitle, m3LocalBackendCapability, m3LocalBackendHowTo, "engine 后端启动命令：", m3EngineLaunchCommand(M3View{BackendKind: "local"}), m3LocalBackendCopyLabel, "需 engine 后端", "开始本地只读使用"} {
		if tt.HasText(hidden) {
			t.Fatalf("engine 空态不得显示 LocalEngine 专属文案 %q：texts=%v", hidden, tt.Texts())
		}
	}
	_ = consoleOnboardingRectInWindow(t, tt, "打开工作区", 1024, 768)
	if tt.HasText("M3 群聊工作台") {
		t.Fatalf("engine 空态不应显示旧控制台：texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("发送"); ok {
		t.Fatalf("engine 空态不应显示旧控制台：texts=%v", tt.Texts())
	}
	if got := c.View().Workspace; got != "" {
		t.Fatalf("仅渲染 engine 空态不得改投影：workspace=%q", got)
	}
}

// TestConsoleOnboardingMinWindow640x560ShowsOpenFailureNoticeWithoutScrolling：支持的最小窗口
// 640×560 下打开非 Git 目录失败后，真实 Notice 必须在首屏可见（错误前移到标题/说明之后、步骤之前），
// 不需先滚动；且仍留在空态、不进入工作区，之后可滚动到达“打开工作区”重试。
func TestConsoleOnboardingMinWindow640x560ShowsOpenFailureNoticeWithoutScrolling(t *testing.T) {
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
	c := NewM3Controller(eng)
	notRepo := t.TempDir()
	rev := myui.NewSignal(0)
	actions := defaultM3Actions(c, M3Actions{
		ChooseWorkspaceFolder: func(current string) (string, bool) { return "", false },
	})
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, actions, rev)
	}, 640, 560)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	if err := tt.Focus("Git 工作区目录"); err != nil {
		t.Fatalf("640×560 聚焦空态工作区输入失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Type(notRepo)
	if _, ok := tt.Find("打开工作区"); !ok {
		t.Fatalf("640×560 初始首屏应有“打开工作区”：texts=%v", tt.Texts())
	}
	if err := tt.Click("打开工作区"); err != nil {
		t.Fatalf("640×560 点击“打开工作区”失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	v := c.View()
	if v.Workspace != "" || strings.TrimSpace(v.Notice) == "" {
		t.Fatalf("640×560 打开非 Git 目录应失败并留下真实 Notice：workspace=%q notice=%q", v.Workspace, v.Notice)
	}
	if tt.HasText("M3 群聊工作台") {
		t.Fatalf("640×560 打开失败后不得进入控制台：texts=%v", tt.Texts())
	}
	alert := consoleOnboardingRectInWindow(t, tt, "提示", 640, 560)
	notice := consoleOnboardingRectInWindow(t, tt, v.Notice, 640, 560)
	if notice.Y < alert.Y {
		t.Fatalf("640×560 错误正文应在提示标题之下：alert=%+v notice=%+v", alert, notice)
	}
}

// TestConsoleOnboardingNarrow640WrapsWithoutHorizontalOverflowAndScrollsToGuide：非目标窄窗 640×800 下
// 引导卡可纵向滚动，三步说明自动换行而不横向溢出；标题/输入/打开按钮/本地只读引导的复制按钮均可到达并点击。
func TestConsoleOnboardingNarrow640WrapsWithoutHorizontalOverflowAndScrollsToGuide(t *testing.T) {
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
	c := NewM3Controller(eng)
	copies := 0
	actions := defaultM3Actions(c, M3Actions{
		ChooseWorkspaceFolder: func(current string) (string, bool) { return "", false },
		CopyEngineLaunch:      func() { copies++ },
	})
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, actions, nil)
	}, 640, 800)
	defer tt.Close()
	tt.Frame()
	for _, want := range []string{"从一个 Git 工作区开始", "打开 Git 工作区", "配置角色与成员", "发起协同会话", "打开工作区"} {
		r, ok := tt.Find(want)
		if !ok {
			t.Fatalf("640 窄窗缺少 %q；texts=%v", want, tt.Texts())
		}
		if r.X < 0 || r.X+r.W > 640.5 || r.Y < 0 {
			t.Fatalf("640 窄窗 %q 横向溢出或顶部被裁切：%+v", want, r)
		}
	}
	// 复制按钮在长引导底部，允许经纵向滚动到达；到达后必须在窗内且点击只触发注入回调一次。
	reachable := false
	for i := 0; i < 12; i++ {
		if r, ok := tt.Find(m3LocalBackendCopyLabel); ok && r.X >= 0 && r.X+r.W <= 640.5 && r.Y >= 0 && r.Y+r.H <= 800.5 {
			reachable = true
			break
		}
		tt.Scroll(myui.Point{X: 320, Y: 500}, 0, 280)
	}
	if !reachable {
		t.Fatalf("640 窄窗纵向滚动后仍无法到达“复制启动命令”：texts=%v", tt.Texts())
	}
	if err := tt.Click(m3LocalBackendCopyLabel); err != nil {
		t.Fatalf("640 窄窗点击“复制启动命令”失败：%v", err)
	}
	if copies != 1 || c.View().Workspace != "" {
		t.Fatalf("窄窗复制应恰调用注入回调一次且不打开工作区：copies=%d workspace=%q", copies, c.View().Workspace)
	}
}
