package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestP48CreateEditorHidesEnabledControl 用 MyGo Tester 在 1584×1067 验证新建自定义角色表单不渲染
// 启用/停用控件（创建恒启用），同时保持旧名称/Prompt/Sandbox/成员表单可见；控制器不接受 enabled。
func TestP48CreateEditorHidesEnabledControl(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: p7UIProjection(true)}}
	c := NewM3Controller(eng)
	if err := c.OpenNewRoleEditor(); err != nil {
		t.Fatalf("OpenNewRoleEditor: %v", err)
	}
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	if !tt.HasText("新建自定义角色") {
		t.Fatalf("应渲染新建自定义角色表单；texts=%v", tt.Texts())
	}
	for _, unwanted := range []string{"启用状态", "启用（新会话可选）", "停用（新会话不可选）", "停用后新会话不再可选该角色"} {
		if tt.HasText(unwanted) {
			t.Fatalf("新建自定义角色表单不应显示启用/停用控件文案 %q；texts=%v", unwanted, tt.Texts())
		}
	}
	if !tt.HasText("保存范围") || !tt.HasText("创建角色") {
		t.Fatalf("新建表单应保留旧保存范围/创建角色入口；texts=%v", tt.Texts())
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("仅打开新建表单不得发命令：cmds=%+v", eng.cmds)
	}
}

// TestP48CustomRoleTesterDisableAndReenable 用 MyGo Tester 在 1584×1067 操作自定义 security 行：
// 点“编辑角色”→ 表单显示启用状态且 Sandbox/成员区保持 → 选择停用 → 保存修改（精确 10 字段、enabled=false）
// → 行显示已停用且 RoleOptions 移除 → 重开被停用行显示 Enabled=false → 选择启用 → 保存修改
// → 行恢复启用、RoleOptions 重现；全程旧“保存范围”只读自定义语义与无 restore 命令不变。
func TestP48CustomRoleTesterDisableAndReenable(t *testing.T) {
	eng := newM3RoleEditDeleteFake(p46TesterCustomFirstProjection(t))
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	if !tt.HasText("安全审阅（security）") {
		t.Fatalf("初始应显示自定义 security 行；texts=%v", tt.Texts())
	}

	p46TesterClickScrolling(t, tt, bump, "编辑角色")
	e := c.View().RoleEdit
	if e == nil || !e.Custom || e.Create || e.BuiltinTemplate || e.RoleID != "security" || !e.Enabled ||
		e.Name != "安全审阅" || e.Sandbox != "read-only" || e.Scope != "user" {
		t.Fatalf("Tester 打开自定义编辑器后草稿不符：%+v", e)
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("仅打开自定义编辑器不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	editorTexts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"编辑自定义角色", "启用状态", "启用（新会话可选）", "停用后新会话不再可选该角色", "可重新启用。",
		"只读（read-only）", "保存范围", "保存修改", "#1 localId", "添加成员", "移除",
	} {
		if !strings.Contains(editorTexts, want) {
			t.Fatalf("自定义编辑器缺少 %q（应保留 Sandbox/成员区并新增启用控件）；texts=%s", want, editorTexts)
		}
	}
	scopeOnce := m3RoleScopeText("user") + "（不可更改）"
	if got := strings.Count(editorTexts, scopeOnce); got != 1 {
		t.Fatalf("自定义编辑器 scope 只读展示应仍为恰好 1 处，实际 %d 处；texts=%s", got, editorTexts)
	}

	p46TesterPick(t, tt, bump, "启用（新会话可选）", "停用（新会话不可选）")
	e = c.View().RoleEdit
	if e == nil || e.Enabled || e.RoleID != "security" || !e.Custom {
		t.Fatalf("Tester 选择停用后自定义草稿应 Enabled=false：%+v", e)
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("仅切换启用状态不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	if !tt.HasText("停用（新会话不可选）") {
		t.Fatalf("切停用后启用状态控件应显示停用选项；texts=%v", tt.Texts())
	}

	p46TesterClickScrolling(t, tt, bump, "保存修改")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-role-template" {
		t.Fatalf("Tester 保存停用应发恰一条 update-role-template：%+v", eng.cmds)
	}
	fields := eng.cmds[0].Fields
	if len(fields) != 10 || fields["role"] != "security" || fields["scope"] != "user" ||
		fields["workspace"] != p7UIWorkspace || fields["name"] != "安全审阅" ||
		fields["prompt"] != "旧的安全审阅提示词。" || fields["sandbox"] != "read-only" ||
		fields["enabled"] != "false" ||
		fields["schema"] != "none" || fields["owns"] != "[]" ||
		!strings.Contains(fields["members"], `"localId":"lead"`) ||
		!strings.Contains(fields["members"], `"localId":"audit"`) {
		t.Fatalf("Tester 停用保存命令字段不符：%+v", fields)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("停用保存成功后应关闭编辑表单：%+v", v.RoleEdit)
	}
	rt := p46UIFindRole(t, v.RoleTemplates, "security")
	if rt.Enabled || !rt.CustomEditable || rt.MembersEditable || rt.Name != "安全审阅" || rt.Source != "user" {
		t.Fatalf("Tester 停用后自定义摘要不符：%+v", rt)
	}
	if p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("Tester 停用后 RoleOptions 不应含 security：%v", v.RoleOptions)
	}
	if !tt.HasText("安全审阅（security）") || !tt.HasText("已停用") {
		t.Fatalf("Tester 停用后角色行仍应显示并标记已停用；texts=%v", tt.Texts())
	}

	p46TesterClickCustomEditScrolling(t, tt, bump)
	e = c.View().RoleEdit
	if e == nil || !e.Custom || e.Enabled || e.RoleID != "security" {
		t.Fatalf("Tester 重开被停用自定义行应 populate Enabled=false：%+v", e)
	}
	if len(eng.submitAttempts) != 1 {
		t.Fatalf("重开被停用自定义行不得发新命令：%+v", eng.submitAttempts)
	}
	if !tt.HasText("停用（新会话不可选）") {
		t.Fatalf("重开被停用行启用状态控件应显示停用选项；texts=%v", tt.Texts())
	}
	p46TesterPick(t, tt, bump, "停用（新会话不可选）", "启用（新会话可选）")
	e = c.View().RoleEdit
	if e == nil || !e.Enabled || !e.Custom || e.RoleID != "security" {
		t.Fatalf("Tester 选择重新启用后草稿应 Enabled=true：%+v", e)
	}
	if len(eng.submitAttempts) != 1 || len(eng.cmds) != 1 {
		t.Fatalf("仅切换重新启用不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	p46TesterClickScrolling(t, tt, bump, "保存修改")
	if len(eng.cmds) != 2 || eng.cmds[1].Kind != "update-role-template" ||
		len(eng.cmds[1].Fields) != 10 || eng.cmds[1].Fields["enabled"] != "true" ||
		eng.cmds[1].Fields["schema"] != "none" || eng.cmds[1].Fields["owns"] != "[]" ||
		eng.cmds[1].Fields["role"] != "security" {
		t.Fatalf("Tester 重新启用保存应发 10 字段 enabled=true/schema=none/owns=[]：%+v", eng.cmds[1])
	}
	v = c.View()
	if v.RoleEdit != nil {
		t.Fatalf("重新启用保存成功后应关闭编辑表单：%+v", v.RoleEdit)
	}
	rt = p46UIFindRole(t, v.RoleTemplates, "security")
	if !rt.Enabled || !rt.CustomEditable || rt.Name != "安全审阅" {
		t.Fatalf("Tester 重新启用后摘要不符：%+v", rt)
	}
	if !p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("Tester 重新启用后 RoleOptions 应恢复 security：%v", v.RoleOptions)
	}
	if tt.HasText("已停用") {
		t.Fatalf("Tester 重新启用后页面不应残留已停用标记；texts=%v", tt.Texts())
	}
	if got := p7UIHasCmd(eng.cmds, "restore-role-default"); len(got) != 0 {
		t.Fatalf("自定义启停不得误发 restore-role-default：%+v", got)
	}
	if len(eng.submitAttempts) != 2 || len(eng.cmds) != 2 {
		t.Fatalf("Tester 停用/重新启用应恰两条 update 命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
}
