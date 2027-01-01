package ui

import (
	"reflect"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// consoleNavVisibleInRightPane 判断滚动区里的区块标题是否真正进入右侧可见区域（顶栏 48px 之下、输入坞顶
// footerTop 之上；X 在左侧栏 280px + 间距之外）。bottom 用输入坞实测顶边而不是粗略窗高减常数，避免标题被
// footer 覆盖仍误通过。只测可见性，不约束具体滚动偏移算法。
func consoleNavVisibleInRightPane(r myui.Rect, w, footerTop float32) bool {
	return r.X > 300 && r.Y >= 48 && r.Y+r.H <= footerTop && r.X+r.W <= w+0.5
}

// TestConsoleSidebarQuickNavRevealsRoleTeamAndCLIWithoutCommands：长内容控制台（5 卡 fixture）在 640×560、
// 1024×768、1584×1067 下同步 controller 宽度（贴近真实 ticker 路径），侧栏底部「快速定位」的“角色与成员”
// “本机 CLI 实例”只做本地滚动即可把对应既有区块标题带入右侧可见区（输入坞之上）；1024/1584 最大滚动时两区
// 同屏，CLI 点击不再移动属钳制而非失效，640 下两区先后移动、可反复往返；全程零 Engine 命令，活动会话/
// 工作区/草稿/卡片/输入坞与侧栏既有入口不变。
func TestConsoleSidebarQuickNavRevealsRoleTeamAndCLIWithoutCommands(t *testing.T) {
	const roleTitle = "角色团队（多成员 / 多实例）"
	const cliTitle = "本机 Agent CLI"
	for _, tc := range []struct{ w, h float32 }{{640, 560}, {1024, 768}, {1584, 1067}} {
		f := newM3P4bFake(m3P4CardsFixture()...)
		c := NewM3Controller(f)
		c.SetWindowWidth(int(tc.w))
		before := c.View()
		if before.ActiveSessionID == "" || before.Workspace == "" || len(before.Cards) == 0 {
			t.Fatalf("%dx%d 前置应有真实会话/工作区/卡片：active=%q workspace=%q cards=%d", int(tc.w), int(tc.h), before.ActiveSessionID, before.Workspace, len(before.Cards))
		}
		actions := defaultM3Actions(c, M3Actions{})
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			applyConsoleTheme()
			renderM3Root(c.View(), c, actions, rev)
		}, tc.w, tc.h)
		tt.Frame()
		footerLabel, ok := tt.Find("发送消息")
		if !ok {
			t.Fatalf("%dx%d 输入坞缺少“发送消息”标签；texts=%v", int(tc.w), int(tc.h), tt.Texts())
		}
		footerTop := footerLabel.Y
		// 导航在侧栏内（x 在 0..292），不是主区域里的游离按钮；其它侧栏/输入坞入口仍存在。
		for _, label := range []string{"快速定位", "角色与成员", "本机 CLI 实例"} {
			r, ok := tt.Find(label)
			if !ok {
				t.Fatalf("%dx%d 侧栏缺少 %q；texts=%v", int(tc.w), int(tc.h), label, tt.Texts())
			}
			if r.X < 0 || r.X+r.W > 292 || r.Y < 0 || r.Y+r.H > tc.h {
				t.Fatalf("%dx%d %q 应在侧栏内且完整可见：%+v", int(tc.w), int(tc.h), label, r)
			}
		}
		for _, want := range []string{"工作区", "选择文件夹…", "打开工作区", "M3 群聊工作台", "发送"} {
			if !tt.HasText(want) {
				t.Fatalf("%dx%d 导航不得挤掉既有入口 %q；texts=%v", int(tc.w), int(tc.h), want, tt.Texts())
			}
		}
		roleBefore, roleBeforeOK := tt.Find(roleTitle)
		cliBefore, _ := tt.Find(cliTitle)
		if !roleBeforeOK {
			t.Fatalf("%dx%d 控制台缺少角色团队区块：texts=%v", int(tc.w), int(tc.h), tt.Texts())
		}
		if _, ok := tt.Find(cliTitle); !ok {
			t.Fatalf("%dx%d 控制台缺少 CLI 总览区块：texts=%v", int(tc.w), int(tc.h), tt.Texts())
		}
		// 前置：这两个长内容区块初始都在可视区之外（否则下面的滚动断言没有意义）。
		if roleBefore.Y < footerTop || cliBefore.Y < footerTop {
			t.Fatalf("%dx%d 前置 fixture 应让角色/CLI 区块位于首屏之外：role=%+v cli=%+v", int(tc.w), int(tc.h), roleBefore, cliBefore)
		}
		if got := len(f.commandCopies()); got != 0 {
			t.Fatalf("%dx%d 初始渲染不应发命令：%d", int(tc.w), int(tc.h), got)
		}
		if got := len(f.cmds); got != 0 {
			t.Fatalf("%dx%d 初始渲染不应发 Engine 会话命令：%+v", int(tc.w), int(tc.h), f.cmds)
		}

		// 角色与成员：点击仅本地滚动，标题进入右侧可见区。
		if err := tt.Click("角色与成员"); err != nil {
			t.Fatalf("%dx%d 点击“角色与成员”失败：%v；texts=%v", int(tc.w), int(tc.h), err, tt.Texts())
		}
		tt.Frame()
		tt.Frame()
		role, ok := tt.Find(roleTitle)
		if !ok {
			t.Fatalf("%dx%d 滚动后角色团队标题丢失；texts=%v", int(tc.w), int(tc.h), tt.Texts())
		}
		if !consoleNavVisibleInRightPane(role, tc.w, footerTop) {
			t.Fatalf("%dx%d 点击“角色与成员”后角色团队应进入右侧可见区：rect=%+v", int(tc.w), int(tc.h), role)
		}
		if role.Y >= roleBefore.Y {
			t.Fatalf("%dx%d 点击“角色与成员”应实际向上滚到角色区：before=%+v after=%+v", int(tc.w), int(tc.h), roleBefore, role)
		}
		// 周期 rev 刷新（桌面 400ms ticker 等价）不得把滚动区弹回顶部或重建导航闭包目标。
		for i := 0; i < 3; i++ {
			rev.Update(func(n int) int { return n + 1 })
			tt.Frame()
		}
		roleTick, ok := tt.Find(roleTitle)
		if !ok || !consoleNavVisibleInRightPane(roleTick, tc.w, footerTop) {
			t.Fatalf("%dx%d 周期刷新后角色区应保持可见：ok=%v rect=%+v", int(tc.w), int(tc.h), ok, roleTick)
		}
		if roleTick.Y < role.Y-2 || roleTick.Y > role.Y+2 {
			t.Fatalf("%dx%d 周期刷新不应跳动已定位的角色区：after=%+v tick=%+v", int(tc.w), int(tc.h), role, roleTick)
		}
		if got := c.View(); got.ActiveSessionID != before.ActiveSessionID || got.Workspace != before.Workspace || got.DraftInput != before.DraftInput || got.ChatRunID != before.ChatRunID || len(got.Cards) != len(before.Cards) {
			t.Fatalf("%dx%d 定位不得改会话/工作区/草稿/卡片：before=%+v after=%+v", int(tc.w), int(tc.h), before, got)
		}

		// 角色点击后 CLI 在三个视口都已同屏可见（640 也已在输入坞之上）；但再点 CLI 仍能继续上移（640）
		// 或被最大滚动钳制（1024/1584 不移动）。因此按视口断言，不把“点击移动”全记在角色点击头上。
		cliAfterRole, _ := tt.Find(cliTitle)
		if !consoleNavVisibleInRightPane(cliAfterRole, tc.w, footerTop) {
			t.Fatalf("%dx%d 点角色后 CLI 应已同屏进入可见区：rect=%+v footerTop=%.1f", int(tc.w), int(tc.h), cliAfterRole, footerTop)
		}
		// 本机 CLI 实例：标题进入右侧可见区（紧贴输入坞之上，不被 footer 覆盖）。
		if err := tt.Click("本机 CLI 实例"); err != nil {
			t.Fatalf("%dx%d 点击“本机 CLI 实例”失败：%v；texts=%v", int(tc.w), int(tc.h), err, tt.Texts())
		}
		tt.Frame()
		tt.Frame()
		cli, ok := tt.Find(cliTitle)
		if !ok {
			t.Fatalf("%dx%d 滚动后 CLI 总览标题丢失；texts=%v", int(tc.w), int(tc.h), tt.Texts())
		}
		if !consoleNavVisibleInRightPane(cli, tc.w, footerTop) {
			t.Fatalf("%dx%d 点击“本机 CLI 实例”后 CLI 总览应进入右侧可见区：rect=%+v", int(tc.w), int(tc.h), cli)
		}
		if tc.w <= 640 {
			// 最小窗：角色区与 CLI 标题同屏但未到最大滚动，CLI 按钮必须真把标题继续上移。
			if cli.Y > cliAfterRole.Y-2 {
				t.Fatalf("%dx%d 最小窗点 CLI 应继续实际上移（≥2px）：afterRole=%+v afterCLI=%+v", int(tc.w), int(tc.h), cliAfterRole, cli)
			}
		} else {
			// 目标宽屏：已到最大滚动，CLI 点击被钳制；只断言不被推下。
			if cli.Y > cliAfterRole.Y+2 {
				t.Fatalf("%dx%d CLI 已同屏可见时再点不应把它推下：afterRole=%+v afterCLI=%+v", int(tc.w), int(tc.h), cliAfterRole, cli)
			}
		}

		// 再次点“角色与成员”应能回到角色区（不是一次性失效的按钮）。
		if err := tt.Click("角色与成员"); err != nil {
			t.Fatalf("%dx%d 第二次点击“角色与成员”失败：%v", int(tc.w), int(tc.h), err)
		}
		tt.Frame()
		tt.Frame()
		roleAgain, ok := tt.Find(roleTitle)
		if !ok || !consoleNavVisibleInRightPane(roleAgain, tc.w, footerTop) {
			t.Fatalf("%dx%d 再次点击“角色与成员”后应回到角色区：ok=%v rect=%+v", int(tc.w), int(tc.h), ok, roleAgain)
		}

		// 全程零 Engine 命令；活动会话/工作区/草稿/卡片与视图保持；输入坞仍在底部可达。
		if got := len(f.commandCopies()); got != 0 {
			t.Fatalf("%dx%d 定位不得发送 Engine 命令：%+v", int(tc.w), int(tc.h), f.commandCopies())
		}
		if got := len(f.cmds); got != 0 {
			t.Fatalf("%dx%d 定位不得发送 Engine 会话命令：%+v", int(tc.w), int(tc.h), f.cmds)
		}
		after := c.View()
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("%dx%d 侧栏定位不应修改 M3View：\nbefore=%+v\nafter=%+v", int(tc.w), int(tc.h), before, after)
		}
		send, ok := tt.Find("发送")
		if !ok || send.X < 300 || send.Y < 48 || send.Y+send.H > tc.h {
			t.Fatalf("%dx%d 定位后输入坞“发送”应仍在窗内：ok=%v rect=%+v", int(tc.w), int(tc.h), ok, send)
		}
		if top, ok := tt.Find("Coagents"); !ok || top.Y < 0 || top.Y+top.H > 48 {
			t.Fatalf("%dx%d 顶栏应保持固定可见：ok=%v rect=%+v", int(tc.w), int(tc.h), ok, top)
		}
		tt.Close()
	}
}

// TestConsoleSidebarQuickNavAbsentWithoutCallbacksAndInOnboarding：旧三参侧栏调用不出现“快速定位”（布局兼容）；
// 只传一个回调时只显示对应按钮；真实 LocalEngine 首次启动空态（onboarding）无导航；打开真实工作区进入控制台后
// 导航才出现，证明它只属于控制台侧栏且未影响空态首屏。
func TestConsoleSidebarQuickNavAbsentWithoutCallbacksAndInOnboarding(t *testing.T) {
	t.Run("three-arg sidebar has no quick nav and partial callbacks only show matching button", func(t *testing.T) {
		v := M3View{
			Workspace: `C:\repo\coagents`, ActiveSessionID: "ws-1",
			WorkspaceGroups: []WorkspaceGroupView{{Path: `C:\repo\coagents`, Name: "coagents", Active: true, Sessions: []SessionView{{ID: "ws-1"}}}},
		}
		tt := myui.NewTester(func() {
			repoSig := myui.NewSignal(v.Workspace)
			renderM3WorkspaceSidebar(M3Actions{}, repoSig, func() M3View { return v })
		}, 320, 640)
		defer tt.Close()
		tt.Frame()
		for _, absent := range []string{"快速定位", "角色与成员", "本机 CLI 实例"} {
			if _, ok := tt.Find(absent); ok {
				t.Fatalf("旧三参侧栏不应出现 %q：texts=%v", absent, tt.Texts())
			}
		}
		if !tt.HasText("工作区") || !tt.HasText("新建会话") {
			t.Fatalf("旧侧栏内容应保持：texts=%v", tt.Texts())
		}

		ttPartial := myui.NewTester(func() {
			repoSig := myui.NewSignal(v.Workspace)
			renderM3WorkspaceSidebar(M3Actions{}, repoSig, func() M3View { return v }, m3ConsoleNav{RoleTeam: func() {}})
		}, 320, 640)
		defer ttPartial.Close()
		ttPartial.Frame()
		if !ttPartial.HasText("快速定位") {
			t.Fatalf("部分回调侧栏应显示快速定位：texts=%v", ttPartial.Texts())
		}
		if _, ok := ttPartial.Find("角色与成员"); !ok {
			t.Fatalf("提供 RoleTeam 回调时应显示对应按钮：texts=%v", ttPartial.Texts())
		}
		if _, ok := ttPartial.Find("本机 CLI 实例"); ok {
			t.Fatalf("未提供 CLIInventory 回调时不应显示无用按钮：texts=%v", ttPartial.Texts())
		}
	})

	t.Run("onboarding has no sidebar nav until real workspace opens", func(t *testing.T) {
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
			t.Fatalf("前置应为真实 LocalEngine 空态：texts=%v", tt.Texts())
		}
		for _, absent := range []string{"快速定位", "角色与成员", "本机 CLI 实例"} {
			if _, ok := tt.Find(absent); ok {
				t.Fatalf("空态引导不应出现侧栏导航 %q：texts=%v", absent, tt.Texts())
			}
		}
		if err := c.OpenWorkspace(repo); err != nil {
			t.Fatalf("真实 OpenWorkspace 失败：%v", err)
		}
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
		tt.Frame()
		if !tt.HasText("M3 群聊工作台") {
			t.Fatalf("打开工作区后应进入控制台：texts=%v", tt.Texts())
		}
		for _, want := range []string{"快速定位", "角色与成员", "本机 CLI 实例"} {
			if _, ok := tt.Find(want); !ok {
				t.Fatalf("控制台侧栏应出现 %q：texts=%v", want, tt.Texts())
			}
		}
		if strings.Contains(strings.Join(tt.Texts(), "\n"), "从一个 Git 工作区开始") {
			t.Fatalf("进入控制台后空态标题应消失：texts=%v", tt.Texts())
		}
	})
}

// TestConsoleSidebarQuickNavKeepsSidebarListReachableAt640：新增的固定 footer 会缩小最小窗侧栏列表高度，
// 但既有列表必须仍可操作：640×560 下首组“新建会话”仍在窗内可见；通过侧栏列表区域滚动可到达第三组的
// “s3·草稿”并点击切换（零 Engine 命令）；滚动列表不带动“快速定位”footer，且导航按钮仍能把角色区带入可见区。
func TestConsoleSidebarQuickNavKeepsSidebarListReachableAt640(t *testing.T) {
	f := newM3P4bFake(m3P4CardsFixture()...)
	c := NewM3Controller(f)
	c.SetWindowWidth(640)
	actions := defaultM3Actions(c, M3Actions{})
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, actions, nil)
	}, 640, 560)
	defer tt.Close()
	tt.Frame()
	footerLabel, ok := tt.Find("发送消息")
	if !ok {
		t.Fatalf("640×560 输入坞缺少“发送消息”标签；texts=%v", tt.Texts())
	}
	footerTop := footerLabel.Y
	// 首组新建会话按钮在最小窗侧栏内仍然首屏可见、可点（其它组允许侧栏列表滚动）。
	firstNew, ok := tt.Find("新建会话")
	if !ok {
		t.Fatalf("640×560 侧栏缺少“新建会话”：texts=%v", tt.Texts())
	}
	if firstNew.X < 0 || firstNew.X+firstNew.W > 292 || firstNew.Y < 48 || firstNew.Y+firstNew.H > 560 {
		t.Fatalf("640×560 首组“新建会话”应仍在侧栏首屏可见：%+v", firstNew)
	}
	navBefore, ok := tt.Find("角色与成员")
	if !ok {
		t.Fatalf("640×560 缺少侧栏导航“角色与成员”：texts=%v", tt.Texts())
	}
	// 滚动侧栏列表到达第三组会话：footer 应固定不动，列表可滚到 s3。
	reached := false
	for i := 0; i < 12; i++ {
		if s3, ok := tt.Find("s3·草稿"); ok && s3.X < 292 && s3.Y >= 48 && s3.Y+s3.H <= 560 {
			reached = true
			break
		}
		tt.Scroll(myui.Point{X: 150, Y: 400}, 0, 160)
		tt.Frame()
	}
	if !reached {
		t.Fatalf("640×560 侧栏列表滚动后仍无法到达第三组“s3·草稿”：texts=%v", tt.Texts())
	}
	navAfter, ok := tt.Find("角色与成员")
	if !ok || navAfter.Y < navBefore.Y-1 || navAfter.Y > navBefore.Y+1 {
		t.Fatalf("滚动侧栏列表不应带动快速定位 footer：before=%+v after=%+v ok=%v", navBefore, navAfter, ok)
	}
	if err := tt.Click("s3·草稿"); err != nil {
		t.Fatalf("640×560 点击滚动后的“s3·草稿”失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	tt.Frame()
	if got := c.View().ActiveSessionID; got != "s3" {
		t.Fatalf("点击滚动后的第三组会话应本地切换到 s3：got=%q", got)
	}
	if got := len(f.commandCopies()); got != 0 {
		t.Fatalf("会话切换 + 侧栏列表滚动不得发送 Engine 命令：%+v", f.commandCopies())
	}
	if got := len(f.cmds); got != 0 {
		t.Fatalf("会话切换 + 侧栏列表滚动不得发送 Engine 会话命令：%+v", f.cmds)
	}
	// 列表滚动后导航按钮仍有效：把角色区带入输入坞之上的可见区。
	if err := tt.Click("角色与成员"); err != nil {
		t.Fatalf("列表滚动后点击“角色与成员”失败：%v", err)
	}
	tt.Frame()
	tt.Frame()
	role, ok := tt.Find("角色团队（多成员 / 多实例）")
	if !ok || !consoleNavVisibleInRightPane(role, 640, footerTop) {
		t.Fatalf("列表滚动后快速定位应仍可把角色区带入可见区：ok=%v rect=%+v footerTop=%.1f", ok, role, footerTop)
	}
}
