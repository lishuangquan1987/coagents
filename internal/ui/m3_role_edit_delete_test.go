package ui

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// m3RoleEditDeleteFake 在 m3RoleCreateFake（save-role-template 成功刷新）之上，模拟 Backend 对
// update-role-template/delete-role-template 的成功投影刷新；失败仍由 m3FakeEngine.fail 注入且不改投影。
// submitAttempts 记录所有真正到达引擎的提交（含被 fail 拒绝的），用于断言失败确认确实尝试过一次精确命令。
type m3RoleEditDeleteFake struct {
	*m3RoleCreateFake
	submitAttempts []Command
}

func newM3RoleEditDeleteFake(proj Projection) *m3RoleEditDeleteFake {
	return &m3RoleEditDeleteFake{m3RoleCreateFake: &m3RoleCreateFake{
		m3FakeEngine: &m3FakeEngine{proj: proj},
	}}
}

func p46RoleMemberSummaries(role, raw string) []RoleMemberSummary {
	var members []roleMemberWire
	if err := json.Unmarshal([]byte(raw), &members); err != nil {
		return nil
	}
	out := make([]RoleMemberSummary, 0, len(members))
	for _, m := range members {
		mode := "follow"
		if m.Model != "" {
			mode = "pick"
		}
		out = append(out, RoleMemberSummary{
			LocalID: m.LocalID, MemberID: role + "." + m.LocalID,
			AgentID: m.Agent, Model: m.Model, ModelMode: mode,
		})
	}
	return out
}

func (f *m3RoleEditDeleteFake) Submit(cmd Command) error {
	f.submitAttempts = append(f.submitAttempts, cmd)
	if err := f.m3RoleCreateFake.Submit(cmd); err != nil {
		return err
	}
	switch cmd.Kind {
	case "update-role-template":
		role := strings.TrimSpace(cmd.Fields["role"])
		rt := findRoleTemplateSummary(f.proj.RoleTemplates, role)
		if rt == nil {
			return nil
		}
		rt.Name = strings.TrimSpace(cmd.Fields["name"])
		rt.Prompt = cmd.Fields["prompt"]
		rt.Sandbox = strings.TrimSpace(cmd.Fields["sandbox"])
		rt.Members = p46RoleMemberSummaries(role, cmd.Fields["members"])
		if rawEnabled, ok := cmd.Fields["enabled"]; ok {
			rt.Enabled = rawEnabled == "true"
		}
		if rawSchema, ok := cmd.Fields["schema"]; ok {
			rt.Schema = rawSchema
		}
		if rawOwns, ok := cmd.Fields["owns"]; ok {
			var owns []string
			if err := json.Unmarshal([]byte(rawOwns), &owns); err != nil {
				return err
			}
			rt.Owns = owns
		}
		rt.Source = cmd.Fields["scope"]
		rt.Modified = true
		rt.CustomEditable = true
		rt.MembersEditable = false
	case "delete-role-template":
		role := strings.TrimSpace(cmd.Fields["role"])
		for i := range f.proj.RoleTemplates {
			if f.proj.RoleTemplates[i].ID == role {
				f.proj.RoleTemplates = append(f.proj.RoleTemplates[:i], f.proj.RoleTemplates[i+1:]...)
				break
			}
		}
	}
	return nil
}

// p46UIProjection 在 p7UIProjection 基础上追加一个自定义角色 security（user、两成员、真实 Prompt），
// 供 Round46 自定义编辑/删除控制器与 Tester 使用；editable=false 时角色为 LocalEngine 只读（CustomEditable=false）。
func p46UIProjection(editable bool) Projection {
	p := p7UIProjection(editable)
	p.RoleTemplates = append(p.RoleTemplates, RoleTemplateSummary{
		ID: "security", Name: "安全审阅", Enabled: true, Source: "user",
		Prompt: "旧的安全审阅提示词。", Sandbox: "read-only",
		Members: []RoleMemberSummary{
			{LocalID: "lead", MemberID: "security.lead", AgentID: "dsh-a", Model: "model-a", ModelMode: "pick"},
			{LocalID: "audit", MemberID: "security.audit", AgentID: "dsh-b", Model: "", ModelMode: "follow"},
		},
		MembersEditable: false, CustomEditable: editable, Modified: true,
	})
	return p
}

func p46UIProjectionWithCustomScope(editable bool, scope string) Projection {
	p := p46UIProjection(editable)
	for i := range p.RoleTemplates {
		if p.RoleTemplates[i].ID == "security" {
			p.RoleTemplates[i].Source = scope
		}
	}
	return p
}

func p46UIHasString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func p46UIFindRole(t *testing.T, templates []RoleTemplateSummary, id string) RoleTemplateSummary {
	t.Helper()
	rt := findRoleTemplateSummary(templates, id)
	if rt == nil {
		t.Fatalf("RoleTemplates 缺少 %s：%+v", id, templates)
	}
	return *rt
}

// TestM3RoleCustomEditControllerLifecycle 覆盖自定义角色全字段编辑草稿：populate Name/Prompt/Sandbox/
// Enabled/Scope/Members/Custom=true、ID 与 scope 不可改、成员可改/添加/至少保留 1 行、保存仅发精确
// update-role-template（10 字段，含 enabled/schema/owns；旧摘要缺省归一 none/[]）、成功清草稿并按新投影刷新；
// 内置/新建旧语义不在本测重测。
func TestM3RoleCustomEditControllerLifecycle(t *testing.T) {
	eng := newM3RoleEditDeleteFake(p46UIProjection(true))
	c := NewM3Controller(eng)
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("OpenRoleEditor(security): %v", err)
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("打开自定义编辑器不得发送命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	e := c.View().RoleEdit
	wantMembers := []RoleMemberDraft{
		{LocalID: "lead", AgentID: "dsh-a", Model: "model-a"},
		{LocalID: "audit", AgentID: "dsh-b", Model: ""},
	}
	if e == nil || !e.Custom || e.Create || e.RoleID != "security" || e.Name != "安全审阅" ||
		e.Prompt != "旧的安全审阅提示词。" || e.Sandbox != "read-only" || e.Scope != "user" ||
		e.Workspace != p7UIWorkspace || !e.Enabled || e.Dirty || !reflect.DeepEqual(e.Members, wantMembers) {
		t.Fatalf("自定义编辑草稿初始值不符：%+v", e)
	}

	if err := c.SetRoleDraftField("role", "other"); err == nil || !strings.Contains(err.Error(), "不可更改") {
		t.Fatalf("自定义编辑禁止改角色 ID：%v", err)
	}
	if err := c.SetRoleDraftField("roleID", "other"); err == nil || !strings.Contains(err.Error(), "不可更改") {
		t.Fatalf("自定义编辑禁止改 roleID：%v", err)
	}
	if err := c.SetRoleDraftScope("workspace"); err == nil || !strings.Contains(err.Error(), "不可更改") {
		t.Fatalf("自定义编辑禁止改 scope：%v", err)
	}
	if got := c.View().RoleEdit; got == nil || got.RoleID != "security" || got.Scope != "user" || got.Dirty {
		t.Fatalf("被拒的 ID/scope 修改必须保留原值且不置 Dirty：%+v", got)
	}
	if len(eng.submitAttempts) != 0 {
		t.Fatalf("本地被拒操作不得发送命令：%+v", eng.submitAttempts)
	}

	for field, value := range map[string]string{
		"name": "安全审阅（改）", "prompt": "新的安全审阅提示词。\n第二行。", "sandbox": "workspace-write",
	} {
		if err := c.SetRoleDraftField(field, value); err != nil {
			t.Fatalf("SetRoleDraftField(%s): %v", field, err)
		}
	}
	if err := c.RemoveRoleMember(1); err != nil {
		t.Fatalf("RemoveRoleMember(1): %v", err)
	}
	if err := c.RemoveRoleMember(0); err == nil || !strings.Contains(err.Error(), "至少需要 1 个成员") {
		t.Fatalf("编辑自定义角色禁止移除最后一行：%v", err)
	}
	if got := c.View().RoleEdit; got == nil || len(got.Members) != 1 {
		t.Fatalf("移除最后一行被拒后应保留 1 个成员：%+v", got)
	}
	if err := c.AddRoleMember(); err != nil {
		t.Fatalf("AddRoleMember: %v", err)
	}
	// 第 0 行改为 dsh-b + model-c；第 1 行改为 dsh-a + follow，最终两成员具不同实例/模型模式。
	for _, set := range []struct {
		index int
		field string
		value string
	}{
		{0, "localId", "lead2"}, {0, "agent", "dsh-b"}, {0, "model", "model-c"},
		{1, "localId", "helper"}, {1, "agent", "dsh-a"},
	} {
		if err := c.SetRoleMemberField(set.index, set.field, set.value); err != nil {
			t.Fatalf("SetRoleMemberField(%d,%s): %v", set.index, set.field, err)
		}
	}
	e = c.View().RoleEdit
	wantEdited := []RoleMemberDraft{
		{LocalID: "lead2", AgentID: "dsh-b", Model: "model-c"},
		{LocalID: "helper", AgentID: "dsh-a", Model: ""},
	}
	if e == nil || e.Name != "安全审阅（改）" || e.Prompt != "新的安全审阅提示词。\n第二行。" ||
		e.Sandbox != "workspace-write" || e.RoleID != "security" || e.Scope != "user" ||
		!reflect.DeepEqual(e.Members, wantEdited) || !e.Dirty {
		t.Fatalf("自定义编辑草稿状态不符：%+v", e)
	}

	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("SaveRoleDraft custom: %v", err)
	}
	if len(eng.submitAttempts) != 1 || len(eng.cmds) != 1 {
		t.Fatalf("自定义保存应恰发一条本地模板命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	cmd := eng.cmds[0]
	wantFields := map[string]string{
		"role": "security", "workspace": p7UIWorkspace, "scope": "user", "name": "安全审阅（改）",
		"prompt": "新的安全审阅提示词。\n第二行。", "sandbox": "workspace-write",
		"members": `[{"localId":"lead2","agent":"dsh-b","model":"model-c"},{"localId":"helper","agent":"dsh-a","model":""}]`,
		"enabled": "true",
		"schema":  "none",
		"owns":    "[]",
	}
	if cmd.Kind != "update-role-template" || cmd.SessionID != "" || cmd.Model != "" || cmd.DriverID != "" || cmd.Text != "" ||
		!reflect.DeepEqual(cmd.Fields, wantFields) || len(cmd.Fields) != 10 {
		t.Fatalf("update-role-template 命令契约不符：%+v", cmd)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("保存成功后应清空自定义编辑草稿：%+v", v.RoleEdit)
	}
	rt := p46UIFindRole(t, v.RoleTemplates, "security")
	if rt.Name != "安全审阅（改）" || rt.Prompt != "新的安全审阅提示词。\n第二行。" || rt.Sandbox != "workspace-write" ||
		rt.Source != "user" || !rt.CustomEditable || rt.MembersEditable || !rt.Modified || !rt.Enabled ||
		!reflect.DeepEqual(rt.Members, []RoleMemberSummary{
			{LocalID: "lead2", MemberID: "security.lead2", AgentID: "dsh-b", Model: "model-c", ModelMode: "pick"},
			{LocalID: "helper", MemberID: "security.helper", AgentID: "dsh-a", Model: "", ModelMode: "follow"},
		}) {
		t.Fatalf("保存后按新投影刷新的摘要不符：%+v", rt)
	}
	if !p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("保存后 RoleOptions 应仍含 security：%v", v.RoleOptions)
	}
}

// TestM3RoleCustomEditWorkspaceScopeIsFixed 验证 workspace 来源自定义角色的草稿 Scope=workspace、
// 不可改 scope、保存命令精确携带 scope=workspace；内置成员编辑仍保留既有 SetRoleDraftScope 行为。
func TestM3RoleCustomEditWorkspaceScopeIsFixed(t *testing.T) {
	eng := newM3RoleEditDeleteFake(p46UIProjectionWithCustomScope(true, "workspace"))
	c := NewM3Controller(eng)
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("OpenRoleEditor workspace custom: %v", err)
	}
	e := c.View().RoleEdit
	if e == nil || !e.Custom || e.Scope != "workspace" || e.Workspace != p7UIWorkspace || e.RoleID != "security" {
		t.Fatalf("workspace 自定义草稿初始值不符：%+v", e)
	}
	if err := c.SetRoleDraftScope("user"); err == nil || !strings.Contains(err.Error(), "不可更改") {
		t.Fatalf("workspace 自定义角色不得改 scope：%v", err)
	}
	if got := c.View().RoleEdit; got == nil || got.Scope != "workspace" {
		t.Fatalf("被拒 scope 修改后仍应保持 workspace：%+v", got)
	}
	if err := c.SetRoleDraftField("name", "工作区安全角色"); err != nil {
		t.Fatalf("SetRoleDraftField(name): %v", err)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("SaveRoleDraft workspace custom: %v", err)
	}
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-role-template" ||
		eng.cmds[0].Fields["scope"] != "workspace" || eng.cmds[0].Fields["workspace"] != p7UIWorkspace {
		t.Fatalf("workspace 自定义保存命令字段不符：%+v", eng.cmds)
	}
	// 内置角色（MembersEditable=true）仍走旧成员编辑：允许改变保存范围并只发 set-role-members。
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("打开内置 coder 成员编辑: %v", err)
	}
	e = c.View().RoleEdit
	if e == nil || e.Custom || e.Create || e.RoleID != "coder" {
		t.Fatalf("内置成员编辑草稿不应被标为 Custom：%+v", e)
	}
	if err := c.SetRoleDraftScope("workspace"); err != nil {
		t.Fatalf("内置成员编辑仍应允许改变保存范围：%v", err)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("内置 set-role-members 保存: %v", err)
	}
	if len(eng.cmds) != 2 || eng.cmds[1].Kind != "set-role-members" {
		t.Fatalf("内置成员编辑应仍发 set-role-members：%+v", eng.cmds)
	}
}

func TestM3RoleCustomEditFailureKeepsDraftAndRejectsStaleCapability(t *testing.T) {
	eng := newM3RoleEditDeleteFake(p46UIProjection(true))
	c := NewM3Controller(eng)
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("OpenRoleEditor: %v", err)
	}
	if err := c.SetRoleDraftField("name", "失败保留草稿"); err != nil {
		t.Fatalf("SetRoleDraftField: %v", err)
	}
	sentinel := errors.New("update-role-template 后端拒绝")
	eng.fail = sentinel
	if err := c.SaveRoleDraft(); err == nil {
		t.Fatal("后端拒绝时 SaveRoleDraft 应返回错误")
	}
	v := c.View()
	if v.RoleEdit == nil || !v.RoleEdit.Custom || v.RoleEdit.Name != "失败保留草稿" {
		t.Fatalf("保存失败必须保留 custom 草稿/输入：%+v", v.RoleEdit)
	}
	if !strings.Contains(v.Notice, sentinel.Error()) {
		t.Fatalf("失败应展示真实 Notice：%q", v.Notice)
	}
	if len(eng.submitAttempts) != 1 || eng.submitAttempts[0].Kind != "update-role-template" || len(eng.cmds) != 0 {
		t.Fatalf("失败尝试应恰一次 update 命令且不误记成功：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	eng.fail = nil
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("清除故障后重试 update: %v", err)
	}
	if c.View().RoleEdit != nil || len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-role-template" {
		t.Fatalf("重试成功后应清草稿且仅留 update 命令：draft=%+v cmds=%+v", c.View().RoleEdit, eng.cmds)
	}

	// 打开后角色变为不可编辑（如后端变只读/变内置）：保存必须拒绝、保留草稿、零新命令、Notice 真实。
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("重新 OpenRoleEditor: %v", err)
	}
	if err := c.SetRoleDraftField("name", "能力失效保留"); err != nil {
		t.Fatalf("SetRoleDraftField: %v", err)
	}
	rt := findRoleTemplateSummary(eng.proj.RoleTemplates, "security")
	rt.CustomEditable = false
	err := c.SaveRoleDraft()
	if err == nil || !strings.Contains(err.Error(), "不可编辑") {
		t.Fatalf("CustomEditable 失效后保存应拒绝并说明：%v", err)
	}
	if len(eng.submitAttempts) != 2 || eng.submitAttempts[0].Kind != "update-role-template" || eng.submitAttempts[1].Kind != "update-role-template" {
		t.Fatalf("能力失效拒绝不得发新命令：attempts=%+v", eng.submitAttempts)
	}
	v = c.View()
	if v.RoleEdit == nil || v.RoleEdit.Name != "能力失效保留" || !strings.Contains(v.Notice, "不可编辑") {
		t.Fatalf("能力失效拒绝应保留草稿并显示 Notice：draft=%+v notice=%q", v.RoleEdit, v.Notice)
	}
}

// TestM3RoleCustomLocalReadOnly 验证 LocalEngine/零能力投影：自定义角色无任何新建/编辑/删除入口，
// 控制器 Open/Request/Confirm/Save 均拒绝且零命令；内置 old 路径也不产生可删除入口。
func TestM3RoleCustomLocalReadOnly(t *testing.T) {
	eng := &m3FakeEngine{proj: p46UIProjection(false)}
	c := NewM3Controller(eng)
	if err := c.OpenRoleEditor("security"); err == nil || !strings.Contains(err.Error(), "不可编辑") ||
		!strings.Contains(err.Error(), "仅 engine 后端") {
		t.Fatalf("local 自定义角色 OpenRoleEditor 应拒绝并说明：%v", err)
	}
	if v := c.View(); v.RoleEdit != nil || !strings.Contains(v.Notice, "不可编辑") {
		t.Fatalf("local 拒绝应无草稿且显示原因：draft=%+v notice=%q", v.RoleEdit, v.Notice)
	}
	if err := c.RequestDeleteCustomRole("security"); err == nil || !strings.Contains(err.Error(), "不可删除") ||
		!strings.Contains(err.Error(), "仅 engine 后端") {
		t.Fatalf("local 自定义角色 RequestDelete 应拒绝并说明：%v", err)
	}
	if err := c.RequestDeleteCustomRole("coder"); err == nil || !strings.Contains(err.Error(), "不可删除") {
		t.Fatalf("local 内置 coder 也不得请求删除：%v", err)
	}
	if err := c.RequestDeleteCustomRole("analyst"); err == nil || !strings.Contains(err.Error(), "内置") {
		t.Fatalf("local 内置 analyst 删除应明确内置拒绝：%v", err)
	}
	if err := c.ConfirmDeleteCustomRole(); err == nil {
		t.Fatal("无待确认时 ConfirmDelete 应拒绝")
	}
	if err := c.SaveRoleDraft(); err == nil {
		t.Fatal("无草稿时 SaveRoleDraft 应拒绝")
	}
	v := c.View()
	if v.RoleDelete != nil || v.RoleEdit != nil || len(eng.cmds) != 0 {
		t.Fatalf("local 拒绝不得建立状态/发命令：delete=%+v edit=%+v cmds=%+v", v.RoleDelete, v.RoleEdit, eng.cmds)
	}
	for _, rt := range v.RoleTemplates {
		if canEdit, canRestore := m3RoleRowActions(rt); canEdit || canRestore {
			t.Fatalf("local 角色 %s 不应产生内置成员编辑/恢复入口：%v/%v", rt.ID, canEdit, canRestore)
		}
		if canEdit, canDelete := m3RoleCustomActions(rt); canEdit || canDelete {
			t.Fatalf("local 角色 %s 不应产生自定义编辑/删除入口：%v/%v", rt.ID, canEdit, canDelete)
		}
	}
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	for _, unwanted := range []string{"新建自定义角色", "编辑角色", "删除角色", "编辑成员", "恢复默认"} {
		if _, ok := tt.Find(unwanted); ok {
			t.Fatalf("local 渲染不应出现可操作入口 %q；texts=%v", unwanted, tt.Texts())
		}
	}
	if !tt.HasText("当前后端只读（LocalEngine）") {
		t.Fatalf("local 角色团队应说明只读原因；texts=%v", tt.Texts())
	}
}

// TestM3RoleCustomErrorRowRejected 验证加载错误的自定义摘要即使误带 CustomEditable=true 也不产生
// 编辑/删除入口：渲染 helper 拒绝，OpenRoleEditor/RequestDelete 记录加载失败原因、不建状态、零命令。
func TestM3RoleCustomErrorRowRejected(t *testing.T) {
	eng := newM3RoleEditDeleteFake(p46UIProjection(true))
	rt := findRoleTemplateSummary(eng.proj.RoleTemplates, "security")
	rt.Error = "模板 TOML 解析失败"
	c := NewM3Controller(eng)
	err := c.OpenRoleEditor("security")
	if err == nil || !strings.Contains(err.Error(), "不可编辑") || !strings.Contains(err.Error(), "模板加载失败") {
		t.Fatalf("错误行 OpenRoleEditor 应拒绝并说明加载失败：%v", err)
	}
	if err := c.RequestDeleteCustomRole("security"); err == nil || !strings.Contains(err.Error(), "不可删除") ||
		!strings.Contains(err.Error(), "模板加载失败") {
		t.Fatalf("错误行 RequestDelete 应拒绝并说明加载失败：%v", err)
	}
	if v := c.View(); v.RoleEdit != nil || v.RoleDelete != nil || len(eng.submitAttempts) != 0 {
		t.Fatalf("错误行拒绝不得建立草稿/待确认/发命令：edit=%+v delete=%+v attempts=%+v", v.RoleEdit, v.RoleDelete, eng.submitAttempts)
	}
	if canEdit, canDelete := m3RoleCustomActions(*rt); canEdit || canDelete {
		t.Fatalf("错误自定义行不得产生编辑/删除动作：%v/%v", canEdit, canDelete)
	}
}

func TestM3RoleDeleteConfirmLifecycle(t *testing.T) {
	t.Run("request and cancel zero commands; request returns snapshot", func(t *testing.T) {
		eng := newM3RoleEditDeleteFake(p46UIProjection(true))
		c := NewM3Controller(eng)
		if err := c.RequestDeleteCustomRole("security"); err != nil {
			t.Fatalf("RequestDeleteCustomRole: %v", err)
		}
		if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("请求删除只应设置待确认，零命令：%+v", eng.submitAttempts)
		}
		d := c.View().RoleDelete
		if d == nil || d.RoleID != "security" || d.Name != "安全审阅" || d.Scope != "user" || d.Workspace != p7UIWorkspace {
			t.Fatalf("待确认删除快照不符：%+v", d)
		}
		c.CancelDeleteCustomRole()
		if v := c.View(); v.RoleDelete != nil {
			t.Fatalf("取消后待确认应清空：%+v", v.RoleDelete)
		}
		if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("取消不得发命令：%+v", eng.submitAttempts)
		}
	})

	t.Run("failure retains pending and matching draft then retry success", func(t *testing.T) {
		eng := newM3RoleEditDeleteFake(p46UIProjection(true))
		c := NewM3Controller(eng)
		if err := c.OpenRoleEditor("security"); err != nil {
			t.Fatalf("OpenRoleEditor: %v", err)
		}
		if err := c.SetRoleDraftField("name", "待删除编辑草稿"); err != nil {
			t.Fatalf("SetRoleDraftField: %v", err)
		}
		if err := c.RequestDeleteCustomRole("security"); err != nil {
			t.Fatalf("RequestDeleteCustomRole: %v", err)
		}
		sentinel := errors.New("delete-role-template 后端拒绝")
		eng.fail = sentinel
		if err := c.ConfirmDeleteCustomRole(); err == nil {
			t.Fatal("后端拒绝时 ConfirmDelete 应返回错误")
		}
		v := c.View()
		if v.RoleDelete == nil || v.RoleDelete.RoleID != "security" || v.RoleEdit == nil || v.RoleEdit.Name != "待删除编辑草稿" {
			t.Fatalf("失败后应保留待确认与匹配草稿：delete=%+v edit=%+v", v.RoleDelete, v.RoleEdit)
		}
		if !strings.Contains(v.Notice, sentinel.Error()) {
			t.Fatalf("删除失败应展示真实 Notice：%q", v.Notice)
		}
		if len(eng.submitAttempts) != 1 || eng.submitAttempts[0].Kind != "delete-role-template" || len(eng.cmds) != 0 {
			t.Fatalf("失败确认应恰好尝试一次 delete 且不误记成功：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
		}
		eng.fail = nil
		if err := c.ConfirmDeleteCustomRole(); err != nil {
			t.Fatalf("清除故障后重试确认删除: %v", err)
		}
		cmds := eng.cmds
		if len(cmds) != 1 || len(eng.submitAttempts) != 2 {
			t.Fatalf("重试成功应仅有一条被接受的 delete：attempts=%+v cmds=%+v", eng.submitAttempts, cmds)
		}
		cmd := cmds[0]
		wantFields := map[string]string{"role": "security", "workspace": p7UIWorkspace, "scope": "user"}
		if cmd.Kind != "delete-role-template" || cmd.SessionID != "" || cmd.Model != "" || cmd.DriverID != "" || cmd.Text != "" ||
			!reflect.DeepEqual(cmd.Fields, wantFields) || len(cmd.Fields) != 3 {
			t.Fatalf("delete-role-template 命令契约不符：%+v", cmd)
		}
		v = c.View()
		if v.RoleDelete != nil || v.RoleEdit != nil {
			t.Fatalf("删除成功后应清待确认并关闭匹配草稿：delete=%+v edit=%+v", v.RoleDelete, v.RoleEdit)
		}
		if p46UIHasString(v.RoleOptions, "security") || findRoleTemplateSummary(v.RoleTemplates, "security") != nil {
			t.Fatalf("删除成功后 RoleTemplates/RoleOptions 应移除 security：templates=%+v opts=%v", v.RoleTemplates, v.RoleOptions)
		}
		if len(p7UIHasCmd(eng.cmds, "restore-role-default")) != 0 {
			t.Fatalf("删除不得误触 builtin restore：%+v", eng.cmds)
		}
	})

	t.Run("custom edit save success clears matching stale delete pending", func(t *testing.T) {
		eng := newM3RoleEditDeleteFake(p46UIProjection(true))
		c := NewM3Controller(eng)
		if err := c.OpenRoleEditor("security"); err != nil {
			t.Fatalf("OpenRoleEditor: %v", err)
		}
		if err := c.SetRoleDraftField("name", "安全审阅（保存后）"); err != nil {
			t.Fatalf("SetRoleDraftField: %v", err)
		}
		if err := c.RequestDeleteCustomRole("security"); err != nil {
			t.Fatalf("RequestDeleteCustomRole: %v", err)
		}
		if v := c.View(); v.RoleDelete == nil || v.RoleDelete.Name != "安全审阅" || v.RoleEdit == nil || v.RoleEdit.Name != "安全审阅（保存后）" {
			t.Fatalf("夹具前提：待确认应快照旧 Name，编辑草稿保留新 Name：delete=%+v edit=%+v", v.RoleDelete, v.RoleEdit)
		}
		if err := c.SaveRoleDraft(); err != nil {
			t.Fatalf("SaveRoleDraft custom: %v", err)
		}
		v := c.View()
		if v.RoleDelete != nil || v.RoleEdit != nil {
			t.Fatalf("自定义保存成功后应清草稿并清同目标待确认删除，避免陈旧 Name：delete=%+v edit=%+v", v.RoleDelete, v.RoleEdit)
		}
		if rt := p46UIFindRole(t, v.RoleTemplates, "security"); rt.Name != "安全审阅（保存后）" {
			t.Fatalf("保存成功后新投影 Name 应更新：%+v", rt)
		}
		if len(eng.submitAttempts) != 1 || eng.submitAttempts[0].Kind != "update-role-template" ||
			len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-role-template" {
			t.Fatalf("保存成功应恰一条 update，且不发送 delete：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
		}
		err := c.ConfirmDeleteCustomRole()
		if err == nil || !strings.Contains(err.Error(), "没有待确认删除") {
			t.Fatalf("保存清 pending 后再 Confirm 应返回 no pending：%v", err)
		}
		if len(eng.submitAttempts) != 1 || len(eng.cmds) != 1 {
			t.Fatalf("无待确认 Confirm 不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
		}
	})

	t.Run("opening editor clears stale delete pending", func(t *testing.T) {
		eng := newM3RoleEditDeleteFake(p46UIProjection(true))
		c := NewM3Controller(eng)
		request := func() {
			t.Helper()
			if err := c.RequestDeleteCustomRole("security"); err != nil {
				t.Fatalf("RequestDeleteCustomRole: %v", err)
			}
			if c.View().RoleDelete == nil {
				t.Fatal("夹具前提：请求后应有待确认快照")
			}
		}
		request()
		if err := c.OpenRoleEditor("security"); err != nil {
			t.Fatalf("OpenRoleEditor custom: %v", err)
		}
		if v := c.View(); v.RoleDelete != nil || v.RoleEdit == nil || !v.RoleEdit.Custom {
			t.Fatalf("成功打开自定义编辑器应替代/清掉 stale delete pending：delete=%+v edit=%+v", v.RoleDelete, v.RoleEdit)
		}
		request()
		if err := c.OpenNewRoleEditor(); err != nil {
			t.Fatalf("OpenNewRoleEditor: %v", err)
		}
		if v := c.View(); v.RoleDelete != nil || v.RoleEdit == nil || !v.RoleEdit.Create {
			t.Fatalf("成功打开新建编辑器应清掉 stale delete pending：delete=%+v edit=%+v", v.RoleDelete, v.RoleEdit)
		}
		request()
		if err := c.OpenRoleEditor("coder"); err != nil {
			t.Fatalf("OpenRoleEditor builtin: %v", err)
		}
		if v := c.View(); v.RoleDelete != nil || v.RoleEdit == nil || v.RoleEdit.Custom || v.RoleEdit.RoleID != "coder" {
			t.Fatalf("成功打开内置成员编辑器也应清掉 stale delete pending：delete=%+v edit=%+v", v.RoleDelete, v.RoleEdit)
		}
		if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("打开编辑器/清 pending 不得发送命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
		}
	})

	t.Run("session transitions and Close clear pending", func(t *testing.T) {
		actions := []struct {
			name string
			act  func(c *M3Controller) error
		}{
			{name: "NewSession", act: func(c *M3Controller) error { return c.NewSession() }},
			{name: "OpenWorkspace", act: func(c *M3Controller) error { return c.OpenWorkspace(initGitRepo(t)) }},
			{name: "SelectSession", act: func(c *M3Controller) error { return c.SelectSession("s2") }},
		}
		for _, a := range actions {
			a := a
			t.Run(a.name, func(t *testing.T) {
				eng := newM3RoleEditDeleteFake(p46UIProjection(true))
				c := NewM3Controller(eng)
				if err := c.RequestDeleteCustomRole("security"); err != nil {
					t.Fatalf("RequestDeleteCustomRole: %v", err)
				}
				if c.View().RoleDelete == nil {
					t.Fatal("夹具前提：请求后应有待确认快照")
				}
				if err := a.act(c); err != nil {
					t.Fatalf("%s: %v", a.name, err)
				}
				if v := c.View(); v.RoleDelete != nil {
					t.Fatalf("%s 成功后应清待确认删除：%+v", a.name, v.RoleDelete)
				}
				if got := p7UIHasCmd(eng.cmds, "delete-role-template"); len(got) != 0 {
					t.Fatalf("%s 不得发送 delete 命令：%+v", a.name, got)
				}
			})
		}
		t.Run("CloseRoleEditor", func(t *testing.T) {
			eng := newM3RoleEditDeleteFake(p46UIProjection(true))
			c := NewM3Controller(eng)
			if err := c.OpenRoleEditor("security"); err != nil {
				t.Fatalf("OpenRoleEditor: %v", err)
			}
			if err := c.RequestDeleteCustomRole("security"); err != nil {
				t.Fatalf("RequestDeleteCustomRole: %v", err)
			}
			c.CloseRoleEditor()
			if v := c.View(); v.RoleDelete != nil || v.RoleEdit != nil {
				t.Fatalf("CloseRoleEditor 应清待确认与草稿：delete=%+v edit=%+v", v.RoleDelete, v.RoleEdit)
			}
			if len(eng.cmds) != 0 {
				t.Fatalf("Close 不得发送命令：%+v", eng.cmds)
			}
		})
	})

	t.Run("builtin nonexistent stale capability and local rejections", func(t *testing.T) {
		eng := newM3RoleEditDeleteFake(p46UIProjection(true))
		c := NewM3Controller(eng)
		for _, id := range []string{"analyst", "coder", "reviewer"} {
			if err := c.RequestDeleteCustomRole(id); err == nil || !strings.Contains(err.Error(), "内置") {
				t.Fatalf("内置角色 %s 请求删除应拒绝并说明内置：%v", id, err)
			}
		}
		if err := c.RequestDeleteCustomRole("ghost"); err == nil || !strings.Contains(err.Error(), "未找到") {
			t.Fatalf("不存在角色请求删除应拒绝：%v", err)
		}
		if err := c.ConfirmDeleteCustomRole(); err == nil {
			t.Fatal("无待确认时 ConfirmDelete 应拒绝")
		}
		if v := c.View(); v.RoleDelete != nil || len(eng.submitAttempts) != 0 {
			t.Fatalf("内置/不存在/无待确认拒绝不得建立待确认或发命令：delete=%+v attempts=%+v", v.RoleDelete, eng.submitAttempts)
		}
		if err := c.RequestDeleteCustomRole("security"); err != nil {
			t.Fatalf("请求删除自定义 security: %v", err)
		}
		rt := findRoleTemplateSummary(eng.proj.RoleTemplates, "security")
		rt.CustomEditable = false // 模拟打开确认后后端/投影变为只读
		if err := c.ConfirmDeleteCustomRole(); err == nil || !strings.Contains(err.Error(), "不可删除") {
			t.Fatalf("确认前能力失效应拒绝并说明：%v", err)
		}
		if v := c.View(); v.RoleDelete == nil || !strings.Contains(v.Notice, "不可删除") {
			t.Fatalf("能力失效失败应保留待确认与 Notice：delete=%+v notice=%q", v.RoleDelete, v.Notice)
		}
		if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("能力失效/内置拒绝不得发送任何命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
		}
		eng.fail = nil
		c2 := NewM3Controller(&m3FakeEngine{proj: p46UIProjection(false)})
		if err := c2.RequestDeleteCustomRole("security"); err == nil || !strings.Contains(err.Error(), "不可删除") {
			t.Fatalf("LocalEngine 自定义角色不得请求删除：%v", err)
		}
		if err := c2.RequestDeleteCustomRole("coder"); err == nil || !strings.Contains(err.Error(), "不可删除") {
			t.Fatalf("LocalEngine 内置 coder 不得请求删除：%v", err)
		}
		if v := c2.View(); v.RoleDelete != nil {
			t.Fatalf("local 拒绝不得建立待确认：%+v", v.RoleDelete)
		}
	})
}
