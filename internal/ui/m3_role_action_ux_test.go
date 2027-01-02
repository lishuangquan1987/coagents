package ui

import (
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// round123OpenRolesPanel 打开生产 D1 角色面板；失败时直接给出当前控件文本便于定位布局回归。
func round123OpenRolesPanel(t *testing.T, tt *myui.Tester, bump func()) {
	t.Helper()
	if err := tt.Click("管理角色"); err != nil {
		t.Fatalf("点击底部管理角色失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	if !tt.HasText("新建自定义角色") {
		t.Fatalf("角色面板应显示新建自定义角色；texts=%v", tt.Texts())
	}
}

// assertRound123AboveFooter 断言控件在当前视口内、位于底部固定输入区之上；只在首屏立即可达时通过。
func assertRound123AboveFooter(t *testing.T, tt *myui.Tester, label string, footerY float32) {
	t.Helper()
	rect, ok := tt.Find(label)
	if !ok {
		t.Fatalf("首屏应存在 %q；texts=%v", label, tt.Texts())
	}
	if rect.Y < 0 || rect.Y+rect.H > footerY {
		t.Fatalf("%q 首屏应完整位于底部输入区之上：rect=%+v footerY=%v", label, rect, footerY)
	}
}

// TestRound123RoleCreateTopActionsFirstScreen 在 1584×1067 与 1024×768 生产 D1 角色面板中验证：
// 点开新建自定义角色后，保存范围与“创建角色/取消”主操作就在首屏（在底部固定输入区之上、成员区之前），
// 无需向下滚动即可取消、切换为工作区保存并直接创建；下方原有添加成员与底部操作仍保留。
func TestRound123RoleCreateTopActionsFirstScreen(t *testing.T) {
	for _, size := range []struct {
		name          string
		width, height float32
	}{{name: "1584x1067", width: 1584, height: 1067}, {name: "1024x768", width: 1024, height: 768}} {
		t.Run(size.name, func(t *testing.T) {
			eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: m3RoleCreateProjection(true)}}
			c := NewM3Controller(eng)
			c.SetWindowWidth(int(size.width))
			rev := myui.NewSignal(0)
			tt := myui.NewTester(func() {
				applyConsoleTheme()
				renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
			}, size.width, size.height)
			defer tt.Close()
			tt.Frame()
			bump := func() {
				rev.Update(func(n int) int { return n + 1 })
				tt.Frame()
			}
			round123OpenRolesPanel(t, tt, bump)
			if err := tt.Click("新建自定义角色"); err != nil {
				t.Fatalf("首屏点击新建自定义角色失败：%v；texts=%v", err, tt.Texts())
			}
			bump()
			v := c.View()
			if v.RoleEdit == nil || !v.RoleEdit.Create || len(eng.cmds) != 0 {
				t.Fatalf("点击新建应只打开本地创建草稿且零命令：edit=%+v cmds=%+v", v.RoleEdit, eng.cmds)
			}
			sendR, sendOK := tt.Find("发送")
			if !sendOK {
				t.Fatalf("角色面板底部应保留固定输入区发送按钮；texts=%v", tt.Texts())
			}
			for _, label := range []string{"保存范围", "用户级（~/.coagents/roles）", "创建角色", "取消"} {
				assertRound123AboveFooter(t, tt, label, sendR.Y)
			}
			if !tt.HasText("添加成员") {
				t.Fatalf("新建表单底部应保留添加成员；texts=%v", tt.Texts())
			}
			saveR, _ := tt.Find("创建角色")
			scopeR, _ := tt.Find("用户级（~/.coagents/roles）")
			addR, _ := tt.Find("添加成员")
			if saveR.Y >= addR.Y || scopeR.Y >= addR.Y {
				t.Fatalf("首屏主操作条应在成员区之前：save=%+v scope=%+v add=%+v", saveR, scopeR, addR)
			}
			if err := tt.Click("取消"); err != nil {
				t.Fatalf("首屏直接点击取消失败（不应需要滚动）：%v", err)
			}
			bump()
			if c.View().RoleEdit != nil {
				t.Fatalf("首屏取消应关闭新建草稿：%+v", c.View().RoleEdit)
			}

			if err := tt.Click("新建自定义角色"); err != nil {
				t.Fatalf("取消后首屏重新打开新建失败：%v", err)
			}
			bump()
			if err := tt.Click("用户级（~/.coagents/roles）"); err != nil {
				t.Fatalf("首屏直接展开保存范围失败：%v", err)
			}
			tt.Frame()
			if err := tt.Click("仅本工作区（.coagents/roles）"); err != nil {
				t.Fatalf("首屏选择工作区保存失败：%v；texts=%v", err, tt.Texts())
			}
			bump()
			if e := c.View().RoleEdit; e == nil || e.Scope != "workspace" {
				t.Fatalf("首屏选择工作区级后草稿 Scope 应为 workspace：%+v", e)
			}
			// 用 controller 直接填好草稿，保持滚动位置不动；再点首屏“创建角色”完成创建。
			for field, value := range map[string]string{
				"role": "safety", "name": "安全审阅", "prompt": "你是安全审阅者，只报告，不修改。",
			} {
				if err := c.SetRoleDraftField(field, value); err != nil {
					t.Fatalf("SetRoleDraftField(%s): %v", field, err)
				}
			}
			if err := c.SetRoleMemberField(0, "localId", "lead"); err != nil {
				t.Fatalf("SetRoleMemberField(localId): %v", err)
			}
			bump()
			if err := tt.Click("创建角色"); err != nil {
				t.Fatalf("不滚动直接点击首屏创建角色失败：%v", err)
			}
			bump()
			if len(eng.cmds) != 1 || eng.cmds[0].Kind != "save-role-template" {
				t.Fatalf("首屏创建应只发一条 save-role-template：%+v", eng.cmds)
			}
			fields := eng.cmds[0].Fields
			if len(fields) != 9 || fields["role"] != "safety" || fields["name"] != "安全审阅" ||
				fields["prompt"] != "你是安全审阅者，只报告，不修改。" || fields["scope"] != "workspace" ||
				fields["workspace"] != p7UIWorkspace || fields["sandbox"] != "read-only" ||
				fields["schema"] != "none" || fields["owns"] != "[]" ||
				fields["members"] != `[{"localId":"lead","agent":"dsh-a","model":""}]` {
				t.Fatalf("首屏创建命令字段不符：%+v", fields)
			}
			v = c.View()
			if v.RoleEdit != nil || !p7UIHasRole(v.RoleTemplates, "safety") || !tt.HasText("安全审阅（safety）") {
				t.Fatalf("首屏创建成功后应关闭表单并显示新角色：edit=%+v roles=%+v", v.RoleEdit, v.RoleTemplates)
			}
			for _, opt := range v.RoleOptions {
				if opt == "safety" {
					goto optionsOK
				}
			}
			t.Fatalf("首屏创建后默认角色选项应包含 safety：%v", v.RoleOptions)
		optionsOK:
		})
	}
}

// TestRound123BuiltinTemplateTopActionsFirstScreen 验证编辑内置角色长表单同样首屏提供保存范围与
// 保存修改/取消（位于高级只读信息之前）；首屏直接取消可关闭，不发送任何命令。
func TestRound123BuiltinTemplateTopActionsFirstScreen(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: p7UIProjection(true)}}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1584)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	round123OpenRolesPanel(t, tt, bump)
	if err := tt.Click("编辑角色"); err != nil {
		t.Fatalf("首屏点击内置角色编辑失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	v := c.View()
	if v.RoleEdit == nil || !v.RoleEdit.BuiltinTemplate || v.RoleEdit.Custom || v.RoleEdit.Create {
		t.Fatalf("点击内置角色编辑应打开 BuiltinTemplate 草稿：%+v", v.RoleEdit)
	}
	sendR, sendOK := tt.Find("发送")
	if !sendOK {
		t.Fatalf("角色面板底部应保留发送按钮；texts=%v", tt.Texts())
	}
	for _, label := range []string{"保存范围", "用户级（~/.coagents/roles）", "保存修改", "取消"} {
		assertRound123AboveFooter(t, tt, label, sendR.Y)
	}
	saveR, _ := tt.Find("保存修改")
	advancedR, ok := tt.Find("高级字段（只读）")
	if !ok {
		t.Fatalf("内置模板表单应显示只读高级字段；texts=%v", tt.Texts())
	}
	if saveR.Y >= advancedR.Y {
		t.Fatalf("内置模板顶部保存修改应在高级字段之前：save=%+v advanced=%+v", saveR, advancedR)
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("内置模板首屏直接点击取消失败：%v", err)
	}
	bump()
	if c.View().RoleEdit != nil {
		t.Fatalf("首屏取消应关闭内置模板草稿：%+v", c.View().RoleEdit)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("打开/首屏取消内置模板表单不得发送命令：%+v", eng.cmds)
	}
}
