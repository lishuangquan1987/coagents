package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestP47BuiltinTemplateTesterEditDisableReenableRestore 用 MyGo Tester 在 1584×1067 真实尺寸操作
// 单个内置 analyst 行（避免多行同名按钮歧义）：点“编辑角色”→ 追加 Name/Prompt、选停用与 workspace
// 范围→ 保存修改 → 行仍显示“已停用”但 RoleOptions 移除 → 再点编辑角色重新启用 → 恢复默认回到初始模板。
func TestP47BuiltinTemplateTesterEditDisableReenableRestore(t *testing.T) {
	eng := newM3BuiltinRoleEditFake(p47SingleBuiltinProjection(true, "analyst"))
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
	orig := p46UIFindRole(t, p47UIProjection(true).RoleTemplates, "analyst")
	if !tt.HasText("编辑角色") || !tt.HasText("编辑成员") {
		t.Fatalf("内置 engine 行应同时有编辑角色/编辑成员入口；texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("恢复默认"); ok {
		t.Fatal("初始 builtin 无覆盖时不应有恢复默认按钮")
	}

	p46TesterClickScrolling(t, tt, bump, "编辑角色")
	e := c.View().RoleEdit
	if e == nil || !e.BuiltinTemplate || e.Custom || e.Create || e.RoleID != "analyst" ||
		e.Name != orig.Name || e.Prompt != orig.Prompt || !e.Enabled || e.Sandbox != "read-only" || e.Scope != "user" {
		t.Fatalf("Tester 点击编辑角色后的 BuiltinTemplate 草稿不符：%+v", e)
	}
	if len(eng.submitAttempts) != 0 {
		t.Fatalf("仅打开内置模板表单不得发命令：%+v", eng.submitAttempts)
	}
	if !tt.HasText("编辑内置角色") {
		t.Fatalf("应显示标题“编辑内置角色”；texts=%v", tt.Texts())
	}
	texts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"内置角色沙箱由职责固定", "成员由“编辑成员”配置", "停用后新会话不再可选该角色"} {
		if !strings.Contains(texts, want) {
			t.Fatalf("内置模板表单缺少说明 %q；texts=%v", want, texts)
		}
	}
	for _, forbidden := range []string{"添加成员", "移除"} {
		if _, ok := tt.Find(forbidden); ok {
			t.Fatalf("内置模板表单不应渲染成员操作 %q；texts=%v", forbidden, texts)
		}
	}

	p46TesterAppend(t, tt, bump, "角色名称", "（Tester改）")
	p46TesterAppend(t, tt, bump, "该角色的提示词（必填）", " Tester 已改。")
	p46TesterPick(t, tt, bump, "启用（新会话可选）", "停用（新会话不可选）")
	p46TesterPick(t, tt, bump, "用户级（~/.coagents/roles）", "仅本工作区（.coagents/roles）")
	e = c.View().RoleEdit
	wantPrompt := orig.Prompt + " Tester 已改。"
	if e == nil || e.Name != "需求分析师（Tester改）" || e.Prompt != wantPrompt ||
		e.Enabled || e.Scope != "workspace" || e.Sandbox != "read-only" || e.RoleID != "analyst" {
		t.Fatalf("Tester 输入/选择后的内置模板草稿不符：name=%q prompt=%q enabled=%v scope=%q",
			func() string {
				if e == nil {
					return "<nil>"
				}
				return e.Name
			}(),
			func() string {
				if e == nil {
					return "<nil>"
				}
				return e.Prompt
			}(), func() bool {
				if e == nil {
					return false
				}
				return e.Enabled
			}(), func() string {
				if e == nil {
					return "<nil>"
				}
				return e.Scope
			}())
	}
	if len(eng.submitAttempts) != 0 {
		t.Fatalf("填写内置模板表单不得发命令：%+v", eng.submitAttempts)
	}

	p46TesterClickScrolling(t, tt, bump, "保存修改")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-builtin-role-template" {
		t.Fatalf("Tester 点击保存修改应发恰一条 update-builtin-role-template：%+v", eng.cmds)
	}
	wantFields := p47TemplateFields("analyst", "需求分析师（Tester改）", wantPrompt, "false", "workspace", p7UIWorkspace)
	if !reflectFieldsEqual(eng.cmds[0].Fields, wantFields) || len(eng.cmds[0].Fields) != 6 {
		t.Fatalf("Tester 内置模板保存命令字段不符：got=%+v want=%+v", eng.cmds[0].Fields, wantFields)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("保存成功后应关闭内置模板表单：%+v", v.RoleEdit)
	}
	rt := p46UIFindRole(t, v.RoleTemplates, "analyst")
	if rt.Name != "需求分析师（Tester改）" || rt.Prompt != wantPrompt || rt.Enabled ||
		rt.Source != "workspace" || !rt.Modified || rt.CustomEditable || !rt.MembersEditable {
		t.Fatalf("保存停用后 Projection analyst 不符：%+v", rt)
	}
	if !tt.HasText("需求分析师（Tester改）（analyst）") || !tt.HasText("已停用") {
		t.Fatalf("停用后角色行仍应显示新名与已停用标记；texts=%v", tt.Texts())
	}
	if p46UIHasString(v.RoleOptions, "analyst") {
		t.Fatalf("停用后 RoleOptions 不应含 analyst：%v", v.RoleOptions)
	}
	if _, ok := tt.Find("恢复默认"); !ok {
		t.Fatal("保存 override 后内置行应出现恢复默认按钮")
	}

	// 重新启用。
	p46TesterClickScrolling(t, tt, bump, "编辑角色")
	if e := c.View().RoleEdit; e == nil || !e.BuiltinTemplate || e.Enabled || e.Scope != "workspace" {
		t.Fatalf("重新打开 disabled 内置模板草稿不符：%+v", e)
	}
	p46TesterPick(t, tt, bump, "停用（新会话不可选）", "启用（新会话可选）")
	p46TesterClickScrolling(t, tt, bump, "保存修改")
	if len(eng.cmds) != 2 || eng.cmds[1].Kind != "update-builtin-role-template" ||
		eng.cmds[1].Fields["enabled"] != "true" || eng.cmds[1].Fields["scope"] != "workspace" {
		t.Fatalf("Tester 重新启用命令不符：%+v", eng.cmds)
	}
	v = c.View()
	if rt := p46UIFindRole(t, v.RoleTemplates, "analyst"); !rt.Enabled || !p46UIHasString(v.RoleOptions, "analyst") {
		t.Fatalf("重新启用后 Projection/RoleOptions 应恢复 analyst：rt=%+v opts=%v", rt, v.RoleOptions)
	}

	// 恢复默认：先要求行内二次确认（首次点击零命令），确认后才恢复初始 Name/Prompt/Enabled/Source builtin。
	p46TesterClickScrolling(t, tt, bump, "恢复默认")
	if len(eng.cmds) != 2 {
		t.Fatalf("首次点击恢复默认只应打开确认、不得发命令：%+v", eng.cmds)
	}
	if !tt.HasText("确认恢复默认") || !strings.Contains(strings.Join(tt.Texts(), "\n"), "待恢复默认：需求分析师（Tester改）（analyst）") {
		t.Fatalf("首次点击恢复默认后应显示行内确认（角色/确认按钮）；texts=%v", tt.Texts())
	}
	p46TesterClickScrolling(t, tt, bump, "确认恢复默认")
	if len(eng.cmds) != 3 || eng.cmds[2].Kind != "restore-role-default" {
		t.Fatalf("Tester 确认恢复默认应发精确 restore-role-default：%+v", eng.cmds)
	}
	v = c.View()
	restored := p46UIFindRole(t, v.RoleTemplates, "analyst")
	if restored.Name != orig.Name || restored.Prompt != orig.Prompt || !restored.Enabled ||
		restored.Source != "builtin" || restored.Modified || !p46UIHasString(v.RoleOptions, "analyst") {
		t.Fatalf("恢复默认后 Projection 应回到初始内置模板：%+v opts=%v", restored, v.RoleOptions)
	}
	if !tt.HasText("需求分析师（analyst）") {
		t.Fatalf("恢复默认后角色行应回到初始名称；texts=%v", tt.Texts())
	}
	for _, kind := range []string{"save-role-template", "update-role-template", "delete-role-template", "set-role-members"} {
		if len(p7UIHasCmd(eng.cmds, kind)) != 0 {
			t.Fatalf("内置模板 Tester 流程不得发 %s：%+v", kind, eng.cmds)
		}
	}
}

// TestP47BuiltinTemplateNarrowWindowReachable 在 1024×768 Tester 滚动打开内置模板编辑表单，聚焦 Name
// 输入并保存，验证窄窗可达与保存按钮可点；零误解锁/成员命令。
func TestP47BuiltinTemplateNarrowWindowReachable(t *testing.T) {
	eng := newM3BuiltinRoleEditFake(p47SingleBuiltinProjection(true, "coder"))
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	p46TesterClickScrolling(t, tt, bump, "编辑角色")
	e := c.View().RoleEdit
	if e == nil || !e.BuiltinTemplate || e.RoleID != "coder" || e.Sandbox != "workspace-write" || !e.Enabled {
		t.Fatalf("1024×768 点击编辑角色后 BuiltinTemplate 草稿不符：%+v", e)
	}
	p46TesterAppend(t, tt, bump, "角色名称", "（窄窗）")
	p46TesterFocus(t, tt, "该角色的提示词（必填）")
	if got := c.View().RoleEdit; got == nil || got.Name != "代码编写者（窄窗）" {
		t.Fatalf("1024×768 Tester 输入未进入内置模板草稿：%+v", got)
	}
	p46TesterClickScrolling(t, tt, bump, "保存修改")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-builtin-role-template" ||
		eng.cmds[0].Fields["name"] != "代码编写者（窄窗）" || len(eng.cmds[0].Fields) != 6 {
		t.Fatalf("1024×768 保存内置模板命令不符：%+v", eng.cmds)
	}
	if c.View().RoleEdit != nil {
		t.Fatalf("1024×768 保存成功后应关闭表单：%+v", c.View().RoleEdit)
	}
}

// TestP47BuiltinRoleLayoutKeepsMergeConfirmFirstClick 用完整 3 内置行（每行新增“编辑角色”，含
// 编辑成员/恢复默认）+ 待确认合并卡验证 1584×1067 下合并按钮仍在 footer 之上且首击可达、零命令、
// footer 贴底；角色团队位置未回退。
func TestP47BuiltinRoleLayoutKeepsMergeConfirmFirstClick(t *testing.T) {
	f := newM3P4bFake(m3P4cMergeCard())
	f.proj = p47UIProjection(true)
	c := NewM3Controller(f)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{ConfirmCardAction: c.ConfirmCardAction}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	for _, label := range []string{"编辑角色", "编辑成员", "恢复默认", "新建自定义角色", "确认合并（需确认）"} {
		if !tt.HasText(label) {
			t.Fatalf("完整内置角色行页面缺少 %q；texts=%v", label, tt.Texts())
		}
	}
	mergeRect, ok := tt.Find("确认合并（需确认）")
	sendRect, sendOK := tt.Find("发送")
	if !ok || !sendOK {
		t.Fatalf("应同时存在合并入口与 footer：merge=%v send=%v", ok, sendOK)
	}
	if mergeRect.Y+mergeRect.H > sendRect.Y {
		t.Fatalf("内置行新增编辑角色按钮不得把合并确认推到 footer 下：merge=%+v send=%+v", mergeRect, sendRect)
	}
	if err := tt.Click("确认合并（需确认）"); err != nil {
		t.Fatalf("完整内置角色行下合并确认必须首击可达：%v", err)
	}
	bump()
	if c.View().CardConfirm == nil || len(f.commandCopies()) != 0 {
		t.Fatalf("首击合并只应打开确认区且不发送命令：confirm=%+v cmds=%+v", c.View().CardConfirm, f.commandCopies())
	}
	assertSendFooterPinnedAtBottom(t, tt, "完整内置角色行打开合并确认后")
}

// TestP47BuiltinTemplateLocalReadOnly 验证 LocalEngine 零能力：无内置模板/成员编辑或恢复按钮，控制器
// OpenBuiltinTemplateEditor 明确拒绝并保留 Notice、零草稿零命令。
func TestP47BuiltinTemplateLocalReadOnly(t *testing.T) {
	eng := &m3FakeEngine{proj: p47UIProjection(false)}
	c := NewM3Controller(eng)
	for _, id := range []string{"analyst", "coder", "reviewer"} {
		if err := c.OpenBuiltinTemplateEditor(id); err == nil || !strings.Contains(err.Error(), "不可编辑") ||
			!strings.Contains(err.Error(), "仅 engine 后端") {
			t.Fatalf("LocalEngine OpenBuiltinTemplateEditor(%s) 应拒绝并说明：%v", id, err)
		}
	}
	if v := c.View(); v.RoleEdit != nil || !strings.Contains(v.Notice, "不可编辑") || len(eng.cmds) != 0 {
		t.Fatalf("local 拒绝不得建草稿/发命令且显示 Notice：draft=%+v notice=%q cmds=%+v", v.RoleEdit, v.Notice, eng.cmds)
	}
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	for _, unwanted := range []string{"编辑角色", "编辑成员", "恢复默认", "新建自定义角色"} {
		if _, ok := tt.Find(unwanted); ok {
			t.Fatalf("LocalEngine 不应渲染按钮 %q；texts=%v", unwanted, tt.Texts())
		}
	}
	if !tt.HasText("当前后端只读（LocalEngine）") {
		t.Fatalf("LocalEngine 角色团队应显示只读说明；texts=%v", tt.Texts())
	}
}
