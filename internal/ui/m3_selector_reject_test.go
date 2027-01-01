package ui

import (
	"errors"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// selectorVisibleExact 返回可访问名称精确等于 name 且裁剪后真实可见的元素数：用于证明下拉触发器
// 当前显示的是真实 View 值（“analyst”“coder”“dsh-a（DSH A）”等），而非仍停留在被拒绝的选项。
func selectorVisibleExact(tt *myui.Tester, name string) int {
	n := 0
	for _, a := range tt.AccessAll() {
		if a.Name == name && a.Bounds.W > 0 && a.Bounds.H > 0 {
			n++
		}
	}
	return n
}

// selectorInputVisibleValue 返回指定可访问名称的可见输入框当前 Value（空串是合法真实值）。
func selectorInputVisibleValue(t *testing.T, tt *myui.Tester, name string) string {
	t.Helper()
	for _, a := range tt.AccessAll() {
		if a.Name == name && a.Bounds.W > 0 && a.Bounds.H > 0 {
			return a.Value
		}
	}
	t.Fatalf("输入框 %q 未真实可见；texts=%v", name, tt.Texts())
	return ""
}

func selectorNoticeVisible(t *testing.T, tt *myui.Tester, want string) {
	t.Helper()
	for _, a := range tt.AccessAll() {
		hay := a.Name + "\n" + a.Value + "\n" + a.Description + "\n" + a.Placeholder
		if strings.Contains(hay, want) && a.Bounds.W > 0 && a.Bounds.H > 0 {
			return
		}
	}
	t.Fatalf("应显示真实可见的 Notice %q；texts=%v", want, tt.Texts())
}

// TestM3RuleSelectorRejectedRoleResetsVisibleValue：默认角色下拉被后端拒绝后，触发器必须回同步显示
// 真实旧角色（不能残留被拒绝的 coder），Notice 可见、零成功命令，后续提交使用真实旧角色。
func TestM3RuleSelectorRejectedRoleResetsVisibleValue(t *testing.T) {
	eng, _ := newM3DefaultAgentUIEnv(false)
	sentinel := errors.New("set-default-role 后端拒绝：规则冻结中")
	eng.failKind, eng.failErr = "set-default-role", sentinel
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	t.Cleanup(tt.Close)
	tt.Frame()
	if selectorVisibleExact(tt, "analyst") == 0 || selectorVisibleExact(tt, "coder") != 0 {
		t.Fatalf("初始应只显示当前角色 analyst；texts=%v", tt.Texts())
	}
	if err := tt.Click("analyst"); err != nil {
		t.Fatalf("打开默认角色下拉失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if selectorVisibleExact(tt, "coder") == 0 {
		t.Fatalf("打开角色下拉后应看到可选项 coder；texts=%v", tt.Texts())
	}
	if err := tt.Click("coder"); err != nil {
		t.Fatalf("点击 coder 选项失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()

	if n := selectorVisibleExact(tt, "coder"); n != 0 {
		t.Fatalf("后端拒绝后下拉不得残留被拒绝的 coder（可见精确元素 %d 个）；texts=%v", n, tt.Texts())
	}
	if n := selectorVisibleExact(tt, "analyst"); n == 0 {
		t.Fatalf("后端拒绝后下拉应回同步显示真实旧角色 analyst；texts=%v", tt.Texts())
	}
	selectorNoticeVisible(t, tt, sentinel.Error())
	if len(eng.cmds) != 0 {
		t.Fatalf("被拒绝的角色选择不得记为成功命令：%+v", eng.cmds)
	}
	v := c.View()
	if v.DefaultRole != "analyst" || c.m1.View().Draft.Role != "analyst" {
		t.Fatalf("拒绝后 M3/M1 View 应保持真实 analyst：view=%q draft=%q", v.DefaultRole, c.m1.View().Draft.Role)
	}
	if err := c.SubmitInput("角色拒绝后提交应使用真实 analyst"); err != nil {
		t.Fatalf("拒绝后 SubmitInput: %v", err)
	}
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "submit-input" || eng.cmds[0].Role != "analyst" ||
		eng.cmds[0].Model != "model-a" || eng.cmds[0].DriverID != "dsh-a" {
		t.Fatalf("拒绝后首条提交必须携带真实旧角色/模型/实例：%+v", eng.cmds)
	}
}

// TestM3RuleSelectorAcceptedRoleUpdatesVisibleValue：正常接受的角色选择仍需发精确命令并更新触发器
// 为所选角色（强制重建不破坏成功路径），Notice 为空、无多余命令。
func TestM3RuleSelectorAcceptedRoleUpdatesVisibleValue(t *testing.T) {
	eng, _ := newM3DefaultAgentUIEnv(false)
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	t.Cleanup(tt.Close)
	tt.Frame()
	if err := tt.Click("analyst"); err != nil {
		t.Fatalf("打开默认角色下拉失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("coder"); err != nil {
		t.Fatalf("点击 coder 选项失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()
	if selectorVisibleExact(tt, "coder") == 0 {
		t.Fatalf("成功选择后下拉触发器应显示 coder；texts=%v", tt.Texts())
	}
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "set-default-role" || eng.cmds[0].Role != "coder" || eng.cmds[0].SessionID != "s2" {
		t.Fatalf("成功角色选择应发精确 set-default-role coder：%+v", eng.cmds)
	}
	if v := c.View(); v.DefaultRole != "coder" || c.m1.View().Draft.Role != "coder" || strings.TrimSpace(v.Notice) != "" {
		t.Fatalf("成功角色选择后 View/Draft 应为 coder 且无 Notice：view=%q draft=%q notice=%q", v.DefaultRole, c.m1.View().Draft.Role, v.Notice)
	}
}

// TestM3RuleSelectorRejectedDriverResetsVisibleInstanceAndModel：默认实例下拉被后端拒绝后，
// SelectOf 内部文案必须回同步到真实旧实例（不能残留 dsh-b），被清空后又回滚的模型文本也保持
// 真实 model-a；Notice 可见、无成功 set-driver、后续提交使用旧实例/旧模型。
func TestM3RuleSelectorRejectedDriverResetsVisibleInstanceAndModel(t *testing.T) {
	eng, _ := newM3DefaultAgentUIEnv(false)
	sentinel := errors.New("set-driver 后端拒绝：入口不可用")
	eng.failKind, eng.failErr = "set-driver", sentinel
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	t.Cleanup(tt.Close)
	tt.Frame()
	if selectorVisibleExact(tt, "dsh-a（DSH A）") == 0 || selectorVisibleExact(tt, "dsh-b（DSH B）") != 0 {
		t.Fatalf("初始应只显示当前实例 dsh-a（DSH A）；texts=%v", tt.Texts())
	}
	if got := selectorInputVisibleValue(t, tt, "留空跟随 CLI 默认"); got != "model-a" {
		t.Fatalf("初始模型输入应为 model-a，实际 %q", got)
	}
	if err := tt.Click("dsh-a（DSH A）"); err != nil {
		t.Fatalf("打开默认实例下拉失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("dsh-b（DSH B）"); err != nil {
		t.Fatalf("点击 dsh-b 选项失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()

	if n := selectorVisibleExact(tt, "dsh-b（DSH B）"); n != 0 {
		t.Fatalf("后端拒绝后下拉不得残留被拒绝的 dsh-b（可见精确元素 %d 个）；texts=%v", n, tt.Texts())
	}
	if n := selectorVisibleExact(tt, "dsh-a（DSH A）"); n == 0 {
		t.Fatalf("后端拒绝后下拉应回同步显示真实旧实例 dsh-a（DSH A）；texts=%v", tt.Texts())
	}
	selectorNoticeVisible(t, tt, sentinel.Error())
	// 不兼容模型先清空、实例切换被拒后回滚旧模型：两次 set-model 是真实成功命令，set-driver 不成功。
	if len(eng.cmds) != 2 || eng.cmds[0].Kind != "set-model" || eng.cmds[0].Model != "" ||
		eng.cmds[1].Kind != "set-model" || eng.cmds[1].Model != "model-a" {
		t.Fatalf("拒绝路径应保留真实的清空+回滚 set-model 命令且无 set-driver：%+v", eng.cmds)
	}
	if got := selectorInputVisibleValue(t, tt, "留空跟随 CLI 默认"); got != "model-a" {
		t.Fatalf("实例拒绝回滚后模型输入应显示真实 model-a，实际 %q", got)
	}
	v := c.View()
	draft := c.m1.View().Draft
	if v.DriverID != "dsh-a" || v.DefaultInstanceID != "dsh-a" || v.Model != "model-a" ||
		draft.DriverID != "dsh-a" || draft.Model != "model-a" {
		t.Fatalf("拒绝后 M3/M1 View 应保持 dsh-a/model-a：view=%+v draft=%+v", v, draft)
	}
	if err := c.SubmitInput("实例拒绝后提交应使用真实旧实例"); err != nil {
		t.Fatalf("拒绝后 SubmitInput: %v", err)
	}
	if len(eng.cmds) != 3 || eng.cmds[2].Kind != "submit-input" ||
		eng.cmds[2].DriverID != "dsh-a" || eng.cmds[2].Model != "model-a" || eng.cmds[2].Role != "analyst" {
		t.Fatalf("拒绝后首条提交必须携带真实 dsh-a/model-a/analyst：%+v", eng.cmds)
	}
}

// TestM3RuleSelectorRejectedModelRestoresInputAndUsesRealModel：模型输入框逐键发送 set-model；
// 后端拒绝时输入框必须回同步显示真实旧模型（不能残留被拒绝的输入），Notice 可见、零成功命令，
// 后续提交使用真实旧模型；成功输入路径保持正常更新（不额外即时整卡重建；既有签名/周期刷新仍可能
// 重建卡片但保留焦点，跨 tick 可继续输入，无拒绝 Notice）。
func TestM3RuleSelectorRejectedModelRestoresInputAndUsesRealModel(t *testing.T) {
	t.Run("rejected model typing restores real old value", func(t *testing.T) {
		eng, _ := newM3DefaultAgentUIEnv(false)
		sentinel := errors.New("set-model 后端拒绝：模型不在允许列表")
		eng.failKind, eng.failErr = "set-model", sentinel
		c := NewM3Controller(eng)
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
		}, 1024, 768)
		t.Cleanup(tt.Close)
		tt.Frame()
		if got := selectorInputVisibleValue(t, tt, "留空跟随 CLI 默认"); got != "model-a" {
			t.Fatalf("初始模型输入应为 model-a，实际 %q", got)
		}
		if err := tt.Focus("留空跟随 CLI 默认"); err != nil {
			t.Fatalf("聚焦模型输入框失败：%v；texts=%v", err, tt.Texts())
		}
		tt.Type("x")
		tt.Frame()
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
		if got := selectorInputVisibleValue(t, tt, "留空跟随 CLI 默认"); got != "model-a" {
			t.Fatalf("后端拒绝后模型输入框必须回同步显示真实 model-a，实际 %q；texts=%v", got, tt.Texts())
		}
		selectorNoticeVisible(t, tt, sentinel.Error())
		if len(eng.cmds) != 0 {
			t.Fatalf("被拒绝的 set-model 不得记为成功命令：%+v", eng.cmds)
		}
		v := c.View()
		if v.Model != "model-a" || c.m1.View().Draft.Model != "model-a" {
			t.Fatalf("拒绝后 M3/M1 模型应保持 model-a：view=%q draft=%q", v.Model, c.m1.View().Draft.Model)
		}
		if err := c.SubmitInput("模型拒绝后提交应使用真实 model-a"); err != nil {
			t.Fatalf("拒绝后 SubmitInput: %v", err)
		}
		if len(eng.cmds) != 1 || eng.cmds[0].Kind != "submit-input" || eng.cmds[0].Model != "model-a" ||
			eng.cmds[0].Role != "analyst" || eng.cmds[0].DriverID != "dsh-a" {
			t.Fatalf("拒绝后首条提交必须携带真实 model-a：%+v", eng.cmds)
		}
	})

	t.Run("accepted model typing still updates input and view", func(t *testing.T) {
		eng, _ := newM3DefaultAgentUIEnv(false)
		c := NewM3Controller(eng)
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
		}, 1024, 768)
		t.Cleanup(tt.Close)
		tt.Frame()
		if err := tt.Focus("留空跟随 CLI 默认"); err != nil {
			t.Fatalf("聚焦模型输入框失败：%v；texts=%v", err, tt.Texts())
		}
		tt.Type("x")
		tt.Frame()
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
		got := selectorInputVisibleValue(t, tt, "留空跟随 CLI 默认")
		if got == "model-a" || !strings.Contains(got, "model-a") || !strings.Contains(got, "x") {
			t.Fatalf("成功输入后输入框应包含新键入 x 而非被错误重置，实际 %q；texts=%v", got, tt.Texts())
		}
		if len(eng.cmds) != 1 || eng.cmds[0].Kind != "set-model" || eng.cmds[0].Model != got {
			t.Fatalf("成功输入应只发一条与输入框一致的 set-model：got=%+v input=%q", eng.cmds, got)
		}
		if v := c.View(); v.Model != got || c.m1.View().Draft.Model != got {
			t.Fatalf("成功输入后 M3/M1 模型应等于输入值 %q：view=%q draft=%q", got, v.Model, c.m1.View().Draft.Model)
		}
		// 既有签名/周期刷新（tick）仍会重建选择器卡，但 MyGo 应保留焦点、可继续多键输入；不应因 C7 丢失焦点。
		if !tt.Focused("留空跟随 CLI 默认") {
			t.Fatalf("成功输入跨 tick 后模型输入框应仍保持焦点；texts=%v", tt.Texts())
		}
		tt.Type("y")
		tt.Frame()
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
		after := selectorInputVisibleValue(t, tt, "留空跟随 CLI 默认")
		if after == got || !strings.Contains(after, "x") || !strings.Contains(after, "y") {
			t.Fatalf("跨 tick 不重新 Focus 继续输入 y 后输入框应包含 x+y 且不同于 %q，实际 %q；texts=%v", got, after, tt.Texts())
		}
		if len(eng.cmds) != 2 || eng.cmds[1].Kind != "set-model" || eng.cmds[1].Model != after {
			t.Fatalf("连续两键应发两条与各步输入一致的 set-model：got=%+v after=%q", eng.cmds, after)
		}
		if v := c.View(); v.Model != after || c.m1.View().Draft.Model != after {
			t.Fatalf("连续输入后 M3/M1 模型应等于输入值 %q：view=%q draft=%q", after, v.Model, c.m1.View().Draft.Model)
		}
		if strings.Contains(strings.Join(tt.Texts(), "\n"), "后端拒绝") {
			t.Fatalf("成功路径不应显示后端拒绝 Notice；texts=%v", tt.Texts())
		}
	})
}

// TestM3RuleSelectorNoActiveSessionModelTypingStaysVisible 回归 reviewer-r118 I-1：已有工作区但无活动
// 会话/草稿时（真实 workbench Backend 可达：groups=1, sessions=0, CanEditSelectors=true），模型输入
// 成功写入本地 drafts[""] 且不发命令；M3View.Model 必须同样取真实草稿值，输入框保持可见可编辑，
// 不能被误判为“拒绝”清空而草稿/后续 SubmitInput 仍保留输入值。
func TestM3RuleSelectorNoActiveSessionModelTypingStaysVisible(t *testing.T) {
	proj := p7UIProjection(false)
	proj.ActiveSessionID = ""
	proj.Sessions = nil
	proj.Workspaces = []string{p7UIWorkspace}
	eng := &m3DefaultAgentFake{proj: proj}
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	t.Cleanup(tt.Close)
	if m3ConsoleOnboardingActive(c.View()) {
		t.Fatalf("测试前提：已有工作区分组但无活动会话应渲染控制台而非 onboarding：%+v", c.View().WorkspaceGroups)
	}
	tt.Frame()
	for _, want := range []string{"会话规则与选择器", "模型"} {
		if !tt.HasText(want) {
			t.Fatalf("无活动会话但已有工作区时规则选择器应可见（%q）；texts=%v", want, tt.Texts())
		}
	}
	if got := selectorInputVisibleValue(t, tt, "留空跟随 CLI 默认"); got != "" {
		t.Fatalf("无活动会话初始模型草稿应为空，实际输入框 Value %q", got)
	}
	if err := tt.Focus("留空跟随 CLI 默认"); err != nil {
		t.Fatalf("无活动会话下聚焦模型输入框失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Type("x")
	tt.Frame()
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()
	if got := selectorInputVisibleValue(t, tt, "留空跟随 CLI 默认"); got != "x" {
		t.Fatalf("无活动会话成功输入后输入框必须保留可见 x，不得被误判拒绝清空，实际 %q；texts=%v", got, tt.Texts())
	}
	if v := c.View(); v.Model != "x" || c.m1.View().Draft.Model != "x" {
		t.Fatalf("无活动会话 View.Model 与真实草稿应同为 x：view=%q draft=%q", v.Model, c.m1.View().Draft.Model)
	}
	if len(eng.cmds) != 0 || strings.TrimSpace(c.View().Notice) != "" {
		t.Fatalf("无活动会话模型输入只写本地草稿，不发命令且无拒绝 Notice：cmds=%+v notice=%q", eng.cmds, c.View().Notice)
	}
	if err := c.SubmitInput("无活动会话模型输入应随提交发送 x"); err != nil {
		t.Fatalf("无活动会话 SubmitInput: %v", err)
	}
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "submit-input" || eng.cmds[0].Model != "x" {
		t.Fatalf("无活动会话首条提交必须携带界面/草稿一致的 Model=x：%+v", eng.cmds)
	}
}

// m3ClearFailFake 模拟默认实例切换时“先清空不兼容模型”的第一步 set-model 就失败：不应再尝试
// set-driver，也不应把模型显示成已清空/新实例。
type m3ClearFailFake struct {
	*m3DefaultAgentFake
}

func (f *m3ClearFailFake) Submit(cmd Command) error {
	if cmd.Kind == "set-model" {
		return errors.New("set-model 清空失败：后端拒绝")
	}
	return f.m3DefaultAgentFake.Submit(cmd)
}

// TestM3RuleSelectorDriverRejectionVariants 补齐 reviewer-r118 O-1 的两条拒绝分支：
// (1) 清空不兼容模型第一步即失败（未发 set-driver，模型/实例/草稿均保持旧值）；
// (2) 目标实例与当前模型兼容、无清空步骤时 set-driver 被拒（模型 model-b 与实例 dsh-a 保持）。
func TestM3RuleSelectorDriverRejectionVariants(t *testing.T) {
	t.Run("clear failure before driver keeps old model and instance", func(t *testing.T) {
		base, _ := newM3DefaultAgentUIEnv(false)
		eng := &m3ClearFailFake{m3DefaultAgentFake: base}
		c := NewM3Controller(eng)
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
		}, 1024, 768)
		t.Cleanup(tt.Close)
		tt.Frame()
		if err := tt.Click("dsh-a（DSH A）"); err != nil {
			t.Fatalf("打开默认实例下拉失败：%v；texts=%v", err, tt.Texts())
		}
		tt.Frame()
		if err := tt.Click("dsh-b（DSH B）"); err != nil {
			t.Fatalf("点击 dsh-b 选项失败：%v；texts=%v", err, tt.Texts())
		}
		tt.Frame()
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
		if selectorVisibleExact(tt, "dsh-b（DSH B）") != 0 || selectorVisibleExact(tt, "dsh-a（DSH A）") == 0 {
			t.Fatalf("清空失败后应只显示旧实例 dsh-a（DSH A）；texts=%v", tt.Texts())
		}
		if got := selectorInputVisibleValue(t, tt, "留空跟随 CLI 默认"); got != "model-a" {
			t.Fatalf("清空失败后模型输入应保持 model-a，实际 %q", got)
		}
		selectorNoticeVisible(t, tt, "set-model 清空失败：后端拒绝")
		if len(base.cmds) != 0 {
			t.Fatalf("清空失败时不应有成功命令（也不应尝试 set-driver）：%+v", base.cmds)
		}
		if v := c.View(); v.DriverID != "dsh-a" || v.Model != "model-a" || c.m1.View().Draft.DriverID != "dsh-a" || c.m1.View().Draft.Model != "model-a" {
			t.Fatalf("清空失败后 View/Draft 应保持 dsh-a+model-a：view=%+v draft=%+v", v, c.m1.View().Draft)
		}
		if err := c.SubmitInput("清空失败后提交应保持旧模型"); err != nil {
			t.Fatalf("SubmitInput: %v", err)
		}
		if len(base.cmds) != 1 || base.cmds[0].Kind != "submit-input" || base.cmds[0].Model != "model-a" || base.cmds[0].DriverID != "dsh-a" {
			t.Fatalf("清空失败后首条提交应携带旧 dsh-a/model-a：%+v", base.cmds)
		}
	})

	t.Run("compatible model driver rejection keeps model-b", func(t *testing.T) {
		eng, _ := newM3DefaultAgentUIEnv(false)
		// dsh-a 与 dsh-b 都支持 model-b：SelectDefaultDriver 直接 set-driver，无清空步骤。
		eng.proj.Sessions[1].Model = "model-b"
		sentinel := errors.New("set-driver 后端拒绝：兼容模型的实例切换失败")
		eng.failKind, eng.failErr = "set-driver", sentinel
		c := NewM3Controller(eng)
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
		}, 1024, 768)
		t.Cleanup(tt.Close)
		tt.Frame()
		if got := selectorInputVisibleValue(t, tt, "留空跟随 CLI 默认"); got != "model-b" {
			t.Fatalf("兼容模型初始输入应为 model-b，实际 %q", got)
		}
		if err := tt.Click("dsh-a（DSH A）"); err != nil {
			t.Fatalf("打开默认实例下拉失败：%v；texts=%v", err, tt.Texts())
		}
		tt.Frame()
		if err := tt.Click("dsh-b（DSH B）"); err != nil {
			t.Fatalf("点击 dsh-b 选项失败：%v；texts=%v", err, tt.Texts())
		}
		tt.Frame()
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
		if selectorVisibleExact(tt, "dsh-b（DSH B）") != 0 || selectorVisibleExact(tt, "dsh-a（DSH A）") == 0 {
			t.Fatalf("兼容模型拒绝后应只显示旧实例 dsh-a（DSH A）；texts=%v", tt.Texts())
		}
		if got := selectorInputVisibleValue(t, tt, "留空跟随 CLI 默认"); got != "model-b" {
			t.Fatalf("兼容模型拒绝后输入应保持 model-b，实际 %q", got)
		}
		selectorNoticeVisible(t, tt, sentinel.Error())
		if len(eng.cmds) != 0 {
			t.Fatalf("兼容模型拒绝时不应有成功命令（无清空/回滚命令）：%+v", eng.cmds)
		}
		v := c.View()
		if v.DriverID != "dsh-a" || v.Model != "model-b" || c.m1.View().Draft.DriverID != "dsh-a" || c.m1.View().Draft.Model != "model-b" {
			t.Fatalf("兼容模型拒绝后 View/Draft 应保持 dsh-a+model-b：view=%+v draft=%+v", v, c.m1.View().Draft)
		}
		if err := c.SubmitInput("兼容模型拒绝后提交应保持 model-b"); err != nil {
			t.Fatalf("SubmitInput: %v", err)
		}
		if len(eng.cmds) != 1 || eng.cmds[0].Kind != "submit-input" || eng.cmds[0].Model != "model-b" || eng.cmds[0].DriverID != "dsh-a" {
			t.Fatalf("兼容模型拒绝后首条提交应携带旧 dsh-a/model-b：%+v", eng.cmds)
		}
	})
}

// m3RollbackFailFake 模拟默认实例切换的部分失败：首次 set-model 清空成功，set-driver 被拒，
// 回滚 set-model 也被拒（Controller 合并错误并保留真实已清空模型）。用于验证真实 View 回同步。
type m3RollbackFailFake struct {
	*m3DefaultAgentFake
	modelCalls int
}

func (f *m3RollbackFailFake) Submit(cmd Command) error {
	if cmd.Kind == "set-model" {
		f.modelCalls++
		if f.modelCalls == 2 {
			return errors.New("恢复原会话模型失败：set-model 后端拒绝")
		}
	}
	if cmd.Kind == "set-driver" {
		return errors.New("set-driver 后端拒绝：入口不可用")
	}
	return f.m3DefaultAgentFake.Submit(cmd)
}

// TestM3RuleSelectorDriverPartialRollbackResyncsModelAndInstance：实例切换在清空模型后 set-driver
// 失败、回滚模型也失败时，真实草稿保留已清空模型且实例仍为旧值；UI 必须显示旧实例 dsh-a 与空模型
// （不能残留被拒绝的 dsh-b 或旧 model-a 文本），Notice 含合并错误，后续提交携带真实清空后的模型。
func TestM3RuleSelectorDriverPartialRollbackResyncsModelAndInstance(t *testing.T) {
	base, _ := newM3DefaultAgentUIEnv(false)
	eng := &m3RollbackFailFake{m3DefaultAgentFake: base}
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	t.Cleanup(tt.Close)
	tt.Frame()
	if err := tt.Click("dsh-a（DSH A）"); err != nil {
		t.Fatalf("打开默认实例下拉失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("dsh-b（DSH B）"); err != nil {
		t.Fatalf("点击 dsh-b 选项失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()

	if n := selectorVisibleExact(tt, "dsh-b（DSH B）"); n != 0 {
		t.Fatalf("部分失败后下拉不得残留被拒绝的 dsh-b（可见精确元素 %d 个）；texts=%v", n, tt.Texts())
	}
	if n := selectorVisibleExact(tt, "dsh-a（DSH A）"); n == 0 {
		t.Fatalf("部分失败后下拉应显示真实旧实例 dsh-a（DSH A）；texts=%v", tt.Texts())
	}
	if got := selectorInputVisibleValue(t, tt, "留空跟随 CLI 默认"); got != "" {
		t.Fatalf("清空成功且回滚失败时模型输入应显示真实空值，实际 %q；texts=%v", got, tt.Texts())
	}
	texts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"set-driver 后端拒绝", "恢复原会话模型失败"} {
		if !strings.Contains(texts, want) {
			t.Fatalf("Notice 应包含合并错误片段 %q；texts=%v", want, tt.Texts())
		}
	}
	if len(base.cmds) != 1 || base.cmds[0].Kind != "set-model" || base.cmds[0].Model != "" {
		t.Fatalf("只应有一条成功清空 set-model 命令（set-driver 与回滚均失败）：%+v", base.cmds)
	}
	v := c.View()
	draft := c.m1.View().Draft
	if v.DriverID != "dsh-a" || v.DefaultInstanceID != "dsh-a" || v.Model != "" ||
		draft.DriverID != "dsh-a" || draft.Model != "" {
		t.Fatalf("部分失败后真实 View 应为 dsh-a+空模型：view=%+v draft=%+v", v, draft)
	}
	if err := c.SubmitInput("部分失败后提交应携带真实清空后的模型"); err != nil {
		t.Fatalf("部分失败后 SubmitInput: %v", err)
	}
	if len(base.cmds) != 2 || base.cmds[1].Kind != "submit-input" || base.cmds[1].DriverID != "dsh-a" || base.cmds[1].Model != "" {
		t.Fatalf("部分失败后首条提交必须携带真实 dsh-a+空模型：%+v", base.cmds)
	}
}
