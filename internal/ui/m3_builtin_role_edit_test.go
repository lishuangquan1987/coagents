package ui

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// m3BuiltinRoleEditFake 在 Round46 的 m3RoleEditDeleteFake 之上模拟 Backend 对
// update-builtin-role-template 与 restore-role-default 的成功投影刷新。originals 保存初始内置角色快照，
// restore 成功后按 effective/目标 scope 回退到初始内置模板；失败仍由 m3FakeEngine.fail 注入。
type m3BuiltinRoleEditFake struct {
	*m3RoleEditDeleteFake
	originals map[string]RoleTemplateSummary
}

func newM3BuiltinRoleEditFake(proj Projection) *m3BuiltinRoleEditFake {
	f := &m3BuiltinRoleEditFake{
		m3RoleEditDeleteFake: newM3RoleEditDeleteFake(proj),
		originals:            map[string]RoleTemplateSummary{},
	}
	for _, rt := range proj.RoleTemplates {
		cp := rt
		cp.Members = append([]RoleMemberSummary(nil), rt.Members...)
		f.originals[rt.ID] = cp
	}
	return f
}

func (f *m3BuiltinRoleEditFake) Submit(cmd Command) error {
	if err := f.m3RoleEditDeleteFake.Submit(cmd); err != nil {
		return err
	}
	switch cmd.Kind {
	case "update-builtin-role-template":
		role := strings.TrimSpace(cmd.Fields["role"])
		rt := findRoleTemplateSummary(f.proj.RoleTemplates, role)
		if rt == nil {
			return nil
		}
		rt.Name = strings.TrimSpace(cmd.Fields["name"])
		rt.Prompt = cmd.Fields["prompt"]
		rt.Enabled = cmd.Fields["enabled"] == "true"
		rt.Modified = true
		if scope := cmd.Fields["scope"]; scope == "user" || scope == "workspace" {
			rt.Source = scope
		}
	case "restore-role-default":
		role := strings.TrimSpace(cmd.Fields["role"])
		rt := findRoleTemplateSummary(f.proj.RoleTemplates, role)
		orig, ok := f.originals[role]
		scope := strings.TrimSpace(cmd.Fields["scope"])
		if rt != nil && ok && (scope == "" || scope == rt.Source) {
			cp := orig
			cp.Members = append([]RoleMemberSummary(nil), orig.Members...)
			*rt = cp
		}
	}
	return nil
}

// p47UIProjection 在 p7UIProjection 真形内置角色摘要上补上真实 Prompt 与由职责固定的高级字段真值
// （Round51：analyst none/4 owns、coder none/report、reviewer review/review.json，Approval 均 never），
// 供 Round47/Round51 内置模板编辑器与只读展示测试；editable=false 保持 LocalEngine 零能力（无按钮/拒绝编辑）。
func p47UIProjection(editable bool) Projection {
	p := p7UIProjection(editable)
	prompts := map[string]string{
		"analyst":  "内置需求分析师 prompt。",
		"coder":    "内置代码编写者 prompt。",
		"reviewer": "内置审阅者 prompt。",
	}
	advanced := map[string]struct {
		schema string
		owns   []string
	}{
		"analyst":  {schema: "none", owns: []string{"outbox/spec.md", "outbox/plan.json", "outbox/questions.json", "outbox/verdict.json"}},
		"coder":    {schema: "none", owns: []string{"outbox/report.md"}},
		"reviewer": {schema: "review", owns: []string{"outbox/review.json"}},
	}
	for i := range p.RoleTemplates {
		if prompt, ok := prompts[p.RoleTemplates[i].ID]; ok {
			p.RoleTemplates[i].Prompt = prompt
		}
		if adv, ok := advanced[p.RoleTemplates[i].ID]; ok {
			p.RoleTemplates[i].Approval = "never"
			p.RoleTemplates[i].Schema = adv.schema
			p.RoleTemplates[i].Owns = append([]string(nil), adv.owns...)
		}
	}
	return p
}

func p47SingleBuiltinProjection(editable bool, id string) Projection {
	p := p47UIProjection(editable)
	out := p
	out.RoleTemplates = nil
	for _, rt := range p.RoleTemplates {
		if rt.ID == id {
			out.RoleTemplates = append(out.RoleTemplates, rt)
		}
	}
	return out
}

func p47TemplateFields(role, name, prompt, enabled, scope, ws string) map[string]string {
	return map[string]string{
		"role": role, "workspace": ws, "scope": scope,
		"name": name, "prompt": prompt, "enabled": enabled,
	}
}

// TestM3BuiltinTemplateEditControllerLifecycle 覆盖内置模板全字段编辑：Open populate、三模式字段边界、
// scope 可切、成员操作拒绝、保存只发 6 字段 update-builtin-role-template（禁用/重新启用）、成功清草稿、
// Projection/RoleOptions 更新、恢复默认后回到启用 original；旧内置成员/自定义路径不受影响。
func TestM3BuiltinTemplateEditControllerLifecycle(t *testing.T) {
	eng := newM3BuiltinRoleEditFake(p47UIProjection(true))
	c := NewM3Controller(eng)
	if err := c.OpenBuiltinTemplateEditor("analyst"); err != nil {
		t.Fatalf("OpenBuiltinTemplateEditor(analyst): %v", err)
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("打开内置模板编辑器不得发送命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	e := c.View().RoleEdit
	wantMembers := []RoleMemberDraft{{LocalID: "analyst", AgentID: "dsh-a", Model: ""}}
	if e == nil || !e.BuiltinTemplate || e.Custom || e.Create || e.RoleID != "analyst" ||
		e.Name != "需求分析师" || e.Prompt != "内置需求分析师 prompt。" || !e.Enabled ||
		e.Sandbox != "read-only" || e.Scope != "user" || e.Workspace != p7UIWorkspace ||
		e.Dirty || !reflect.DeepEqual(e.Members, wantMembers) {
		t.Fatalf("内置模板编辑草稿初始值不符：%+v", e)
	}

	// 允许 name/prompt/enabled；enabled 必须精确 true|false 且拒绝时保留原值。
	for _, set := range []struct{ field, value string }{
		{"name", "需求分析师（新）"}, {"prompt", "新的分析师 prompt。\n第二行。"}, {"enabled", "false"},
	} {
		if err := c.SetRoleDraftField(set.field, set.value); err != nil {
			t.Fatalf("SetRoleDraftField(%s): %v", set.field, err)
		}
	}
	if got := c.View().RoleEdit; got == nil || got.Enabled || got.Name != "需求分析师（新）" ||
		got.Prompt != "新的分析师 prompt。\n第二行。" || !got.Dirty {
		t.Fatalf("合法字段修改后的内置模板草稿不符：%+v", got)
	}
	for _, bad := range []string{"TRUE", "False", "", "0", "yes"} {
		if err := c.SetRoleDraftField("enabled", bad); err == nil || !strings.Contains(err.Error(), "非法") {
			t.Fatalf("enabled=%q 应拒绝并说明非法：%v", bad, err)
		}
		if got := c.View().RoleEdit; got == nil || got.Enabled {
			t.Fatalf("非法 enabled=%q 拒绝后应保留原 Enabled=false：%+v", bad, got)
		}
	}
	for _, tc := range []struct{ field, value, want string }{
		{"role", "other", "不可更改"},
		{"roleID", "other", "不可更改"},
		{"sandbox", "workspace-write", "sandbox"},
	} {
		err := c.SetRoleDraftField(tc.field, tc.value)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("内置模板 SetRoleDraftField(%s) 应拒绝并含 %q：%v", tc.field, tc.want, err)
		}
	}
	if got := c.View().RoleEdit; got == nil || got.RoleID != "analyst" || got.Sandbox != "read-only" || got.Enabled {
		t.Fatalf("被拒字段修改必须保留原值：%+v", got)
	}

	// 成员操作在 BuiltinTemplate 下全部拒绝，不能静默接受后在保存时丢弃。
	if err := c.AddRoleMember(); err == nil || !strings.Contains(err.Error(), "不修改成员") || !strings.Contains(err.Error(), "编辑成员") {
		t.Fatalf("BuiltinTemplate AddRoleMember 应拒绝并提示用编辑成员：%v", err)
	}
	if err := c.RemoveRoleMember(0); err == nil || !strings.Contains(err.Error(), "不修改成员") {
		t.Fatalf("BuiltinTemplate RemoveRoleMember 应拒绝：%v", err)
	}
	if err := c.SetRoleMemberField(0, "localId", "changed"); err == nil || !strings.Contains(err.Error(), "不修改成员") {
		t.Fatalf("BuiltinTemplate SetRoleMemberField 应拒绝：%v", err)
	}
	if got := c.View().RoleEdit; got == nil || !reflect.DeepEqual(got.Members, wantMembers) {
		t.Fatalf("成员操作被拒后内置模板草稿成员不得变：%+v", got)
	}

	// BuiltinTemplate 允许切保存范围 user↔workspace；最终 user。
	if err := c.SetRoleDraftScope("workspace"); err != nil {
		t.Fatalf("SetRoleDraftScope(workspace): %v", err)
	}
	if got := c.View().RoleEdit; got == nil || got.Scope != "workspace" || !got.Dirty {
		t.Fatalf("BuiltinTemplate 应允许 scope=workspace：%+v", got)
	}
	if err := c.SetRoleDraftScope("user"); err != nil {
		t.Fatalf("SetRoleDraftScope(user): %v", err)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("SaveRoleDraft builtin template: %v", err)
	}
	if len(eng.cmds) != 1 || len(eng.submitAttempts) != 1 {
		t.Fatalf("内置模板保存应恰发一条本地模板命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	cmd := eng.cmds[0]
	wantFields := p47TemplateFields("analyst", "需求分析师（新）", "新的分析师 prompt。\n第二行。", "false", "user", p7UIWorkspace)
	if cmd.Kind != "update-builtin-role-template" || cmd.SessionID != "" || cmd.Model != "" || cmd.DriverID != "" || cmd.Text != "" ||
		!reflect.DeepEqual(cmd.Fields, wantFields) || len(cmd.Fields) != 6 {
		t.Fatalf("update-builtin-role-template 命令契约不符：%+v", cmd)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("保存成功后应清内置模板草稿：%+v", v.RoleEdit)
	}
	rt := p46UIFindRole(t, v.RoleTemplates, "analyst")
	if rt.Name != "需求分析师（新）" || rt.Prompt != "新的分析师 prompt。\n第二行。" || rt.Enabled ||
		rt.Source != "user" || !rt.Modified || !rt.MembersEditable || rt.CustomEditable || rt.Sandbox != "read-only" ||
		!reflect.DeepEqual(rt.Members, p46UIFindRole(t, p47UIProjection(true).RoleTemplates, "analyst").Members) {
		t.Fatalf("禁用保存后 Projection 摘要不符：%+v", rt)
	}
	if p46UIHasString(v.RoleOptions, "analyst") || !p46UIHasString(v.RoleOptions, "coder") || !p46UIHasString(v.RoleOptions, "reviewer") {
		t.Fatalf("禁用 analyst 后 RoleOptions 应移除它、保留其它启用角色：%v", v.RoleOptions)
	}

	// 重新启用：再开 BuiltinTemplate，enabled=false 回填，改 true 保存。
	if err := c.OpenBuiltinTemplateEditor("analyst"); err != nil {
		t.Fatalf("重新 OpenBuiltinTemplateEditor(analyst): %v", err)
	}
	if got := c.View().RoleEdit; got == nil || !got.BuiltinTemplate || got.Enabled || got.Name != "需求分析师（新）" ||
		got.Prompt != "新的分析师 prompt。\n第二行。" || got.Scope != "user" || got.Sandbox != "read-only" {
		t.Fatalf("重新打开 disabled 内置模板草稿不符：%+v", got)
	}
	if err := c.SetRoleDraftField("enabled", "true"); err != nil {
		t.Fatalf("重新启用 SetRoleDraftField(enabled=true): %v", err)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("重新启用 SaveRoleDraft: %v", err)
	}
	if len(eng.cmds) != 2 || eng.cmds[1].Fields["enabled"] != "true" {
		t.Fatalf("重新启用应发第二条内置模板命令 enabled=true：%+v", eng.cmds)
	}
	v = c.View()
	if rt := p46UIFindRole(t, v.RoleTemplates, "analyst"); !rt.Enabled || !p46UIHasString(v.RoleOptions, "analyst") {
		t.Fatalf("重新启用后 Projection/RoleOptions 应恢复 analyst：rt=%+v opts=%v", rt, v.RoleOptions)
	}

	// 恢复默认：既有 restore-role-default 把 Name/Prompt/Enabled/Source 恢复为初始内置模板（清除 override）。
	if err := c.RestoreRoleDefault("analyst", ""); err != nil {
		t.Fatalf("RestoreRoleDefault(analyst): %v", err)
	}
	if len(eng.cmds) != 3 || eng.cmds[2].Kind != "restore-role-default" {
		t.Fatalf("恢复默认应发精确 restore-role-default：%+v", eng.cmds)
	}
	v = c.View()
	restored := p46UIFindRole(t, v.RoleTemplates, "analyst")
	orig := p46UIFindRole(t, p47UIProjection(true).RoleTemplates, "analyst")
	if !reflect.DeepEqual(restored, orig) {
		t.Fatalf("恢复默认后 analyst 应回到初始内置摘要：\nrestored=%+v\norig=%+v", restored, orig)
	}
	if !p46UIHasString(v.RoleOptions, "analyst") {
		t.Fatalf("恢复默认后 RoleOptions 应重新含 analyst：%v", v.RoleOptions)
	}
	for _, kind := range []string{"save-role-template", "update-role-template", "delete-role-template"} {
		if len(p7UIHasCmd(eng.cmds, kind)) != 0 {
			t.Fatalf("内置模板编辑不得触达自定义命令 %s：%+v", kind, eng.cmds)
		}
	}
}

// TestM3BuiltinTemplateModesMutexAndRejections 验证自定义/内置成员/BuiltinTemplate/新建四分支持互斥
// 单草稿，以及 local/自定义/错误行/不存在/旧成员草稿字段语义；所有拒绝均零命令。
func TestM3BuiltinTemplateModesMutexAndRejections(t *testing.T) {
	t.Run("draft modes are mutually exclusive and old member editor unchanged", func(t *testing.T) {
		eng := newM3BuiltinRoleEditFake(p46UIProjection(true))
		c := NewM3Controller(eng)
		if err := c.OpenBuiltinTemplateEditor("analyst"); err != nil {
			t.Fatalf("OpenBuiltinTemplateEditor: %v", err)
		}
		if e := c.View().RoleEdit; e == nil || !e.BuiltinTemplate || e.Custom || e.Create {
			t.Fatalf("BuiltinTemplate 模式不符：%+v", e)
		}
		// 旧“编辑成员”仍是成员草稿；不能再借它改 name/prompt。
		if err := c.OpenRoleEditor("analyst"); err != nil {
			t.Fatalf("OpenRoleEditor builtin member: %v", err)
		}
		e := c.View().RoleEdit
		if e == nil || e.BuiltinTemplate || e.Custom || e.Create || e.RoleID != "analyst" {
			t.Fatalf("内置成员编辑模式不符：%+v", e)
		}
		if err := c.SetRoleDraftField("name", "x"); err == nil || !strings.Contains(err.Error(), "内置角色成员编辑草稿") {
			t.Fatalf("旧内置成员草稿 SetRoleDraftField 拒绝文案应保持：%v", err)
		}
		// 自定义编辑仍为 Custom 模式（不是 BuiltinTemplate）。
		if err := c.OpenRoleEditor("security"); err != nil {
			t.Fatalf("OpenRoleEditor custom: %v", err)
		}
		e = c.View().RoleEdit
		if e == nil || !e.Custom || e.BuiltinTemplate || e.Create || e.RoleID != "security" {
			t.Fatalf("Custom 模式不符：%+v", e)
		}
		// 新建仍为 Create 模式。
		if err := c.OpenNewRoleEditor(); err != nil {
			t.Fatalf("OpenNewRoleEditor: %v", err)
		}
		e = c.View().RoleEdit
		if e == nil || !e.Create || e.BuiltinTemplate || e.Custom {
			t.Fatalf("Create 模式不符：%+v", e)
		}
		// 再切回 BuiltinTemplate 正常。
		if err := c.OpenBuiltinTemplateEditor("coder"); err != nil {
			t.Fatalf("OpenBuiltinTemplateEditor(coder): %v", err)
		}
		if e = c.View().RoleEdit; e == nil || !e.BuiltinTemplate || e.Custom || e.Create || e.RoleID != "coder" {
			t.Fatalf("切回 BuiltinTemplate 模式不符：%+v", e)
		}
		if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("模式切换/本地拒绝不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
		}
	})

	t.Run("local custom error missing reject with Notice and zero commands", func(t *testing.T) {
		localEng := &m3FakeEngine{proj: p47UIProjection(false)}
		local := NewM3Controller(localEng)
		if err := local.OpenBuiltinTemplateEditor("analyst"); err == nil || !strings.Contains(err.Error(), "不可编辑") ||
			!strings.Contains(err.Error(), "仅 engine 后端") {
			t.Fatalf("LocalEngine OpenBuiltinTemplateEditor 应拒绝并说明：%v", err)
		}
		if v := local.View(); v.RoleEdit != nil || !strings.Contains(v.Notice, "不可编辑") {
			t.Fatalf("local 拒绝应无草稿且 Notice 说明：draft=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if len(localEng.cmds) != 0 {
			t.Fatalf("local 拒绝不得发命令：%+v", localEng.cmds)
		}

		eng := newM3BuiltinRoleEditFake(p46UIProjection(true))
		c := NewM3Controller(eng)
		if err := c.OpenBuiltinTemplateEditor("security"); err == nil || !strings.Contains(err.Error(), "不是内置角色") ||
			!strings.Contains(err.Error(), "自定义角色") {
			t.Fatalf("自定义角色不得用 BuiltinTemplate 编辑器：%v", err)
		}
		if err := c.OpenBuiltinTemplateEditor("ghost"); err == nil || !strings.Contains(err.Error(), "未找到") {
			t.Fatalf("不存在角色应拒绝：%v", err)
		}
		rt := findRoleTemplateSummary(eng.proj.RoleTemplates, "coder")
		rt.Error = "模板解析失败"
		if err := c.OpenBuiltinTemplateEditor("coder"); err == nil || !strings.Contains(err.Error(), "不可编辑") ||
			!strings.Contains(err.Error(), "模板加载失败") {
			t.Fatalf("错误行应拒绝并说明加载失败：%v", err)
		}
		if v := c.View(); v.RoleEdit != nil {
			t.Fatalf("拒绝场景不得建立/残留草稿：%+v", v.RoleEdit)
		}
		if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("拒绝场景不得发送命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
		}
	})
}

func TestM3BuiltinTemplateEditFailureKeepsDraftAndRejectsStaleCapability(t *testing.T) {
	eng := newM3BuiltinRoleEditFake(p47UIProjection(true))
	c := NewM3Controller(eng)
	if err := c.OpenBuiltinTemplateEditor("analyst"); err != nil {
		t.Fatalf("OpenBuiltinTemplateEditor: %v", err)
	}
	if err := c.SetRoleDraftField("name", "失败保留内置名"); err != nil {
		t.Fatalf("SetRoleDraftField(name): %v", err)
	}
	sentinel := errors.New("update-builtin-role-template 后端拒绝")
	eng.fail = sentinel
	if err := c.SaveRoleDraft(); err == nil {
		t.Fatal("后端拒绝时 SaveRoleDraft 应返回错误")
	}
	v := c.View()
	if v.RoleEdit == nil || !v.RoleEdit.BuiltinTemplate || v.RoleEdit.Name != "失败保留内置名" {
		t.Fatalf("保存失败应保留 BuiltinTemplate 草稿/输入：%+v", v.RoleEdit)
	}
	if !strings.Contains(v.Notice, sentinel.Error()) {
		t.Fatalf("失败应展示真实 Notice：%q", v.Notice)
	}
	if len(eng.submitAttempts) != 1 || eng.submitAttempts[0].Kind != "update-builtin-role-template" || len(eng.cmds) != 0 {
		t.Fatalf("失败应恰尝试一次 builtin 模板命令且不误记成功：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	eng.fail = nil
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("清除故障后重试保存: %v", err)
	}
	if c.View().RoleEdit != nil || len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-builtin-role-template" {
		t.Fatalf("重试成功后应清草稿且仅留 builtin 模板命令：draft=%+v cmds=%+v", c.View().RoleEdit, eng.cmds)
	}

	// 打开后角色变为不可编辑（如切 LocalEngine/被替换）：保存必须拒绝、保留草稿、零新命令、Notice 真实。
	if err := c.OpenBuiltinTemplateEditor("analyst"); err != nil {
		t.Fatalf("重新 OpenBuiltinTemplateEditor: %v", err)
	}
	if err := c.SetRoleDraftField("name", "能力失效保留"); err != nil {
		t.Fatalf("SetRoleDraftField: %v", err)
	}
	rt := findRoleTemplateSummary(eng.proj.RoleTemplates, "analyst")
	rt.MembersEditable = false
	err := c.SaveRoleDraft()
	if err == nil || !strings.Contains(err.Error(), "不可编辑") {
		t.Fatalf("内置能力失效后保存应拒绝并说明：%v", err)
	}
	if len(eng.submitAttempts) != 2 || eng.submitAttempts[0].Kind != "update-builtin-role-template" ||
		eng.submitAttempts[1].Kind != "update-builtin-role-template" {
		t.Fatalf("能力失效拒绝不得发新命令：attempts=%+v", eng.submitAttempts)
	}
	v = c.View()
	if v.RoleEdit == nil || v.RoleEdit.Name != "能力失效保留" || !strings.Contains(v.Notice, "不可编辑") {
		t.Fatalf("能力失效拒绝应保留草稿并显示 Notice：draft=%+v notice=%q", v.RoleEdit, v.Notice)
	}
}
