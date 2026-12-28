package ui

import (
	"reflect"
	"strings"
	"testing"
)

// TestP48CustomRoleEnabledControllerLifecycle 覆盖自定义角色编辑器的启用/停用：打开时 populate
// Enabled；非法 setter 保留原值并 Notice；切停用保存精确 10 字段（含 enabled=false/schema/owns）后 Projection
// Enabled=false、仍在 RoleTemplates 且 CustomEditable=true、移出 RoleOptions；被停用行可重开继续编辑，
// 显式 true 保存重新启用并恢复 RoleOptions；最后停用后仍可走删除确认删除。
func TestP48CustomRoleEnabledControllerLifecycle(t *testing.T) {
	eng := newM3RoleEditDeleteFake(p46UIProjection(true))
	c := NewM3Controller(eng)
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("OpenRoleEditor(security): %v", err)
	}
	e := c.View().RoleEdit
	if e == nil || !e.Custom || e.Create || e.BuiltinTemplate || e.RoleID != "security" ||
		e.Name != "安全审阅" || e.Prompt != "旧的安全审阅提示词。" || e.Sandbox != "read-only" ||
		e.Scope != "user" || !e.Enabled || e.Dirty {
		t.Fatalf("自定义编辑草稿应 populate Enabled=true 且不改旧字段：%+v", e)
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("打开自定义编辑器不得发送命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}

	for _, bad := range []string{"", "TRUE", "1", "yes", " true", "false "} {
		err := c.SetRoleDraftField("enabled", bad)
		if err == nil || !strings.Contains(err.Error(), "启用状态") || !strings.Contains(err.Error(), "非法") {
			t.Fatalf("enabled=%q 应被拒绝并说明启用状态非法：%v", bad, err)
		}
		if got := c.View().RoleEdit; got == nil || !got.Enabled || got.Dirty {
			t.Fatalf("非法 enabled=%q 必须保留原值 true 且不置 Dirty：%+v", bad, got)
		}
		if notice := c.View().Notice; !strings.Contains(notice, "启用状态") || !strings.Contains(notice, "非法") {
			t.Fatalf("非法 enabled=%q 应记录真实 Notice：%q", bad, notice)
		}
		if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("非法 enabled=%q 不得发命令：attempts=%+v cmds=%+v", bad, eng.submitAttempts, eng.cmds)
		}
	}

	if err := c.SetRoleDraftField("enabled", "false"); err != nil {
		t.Fatalf("SetRoleDraftField(enabled,false): %v", err)
	}
	e = c.View().RoleEdit
	if e == nil || e.Enabled || !e.Dirty || c.View().Notice != "" {
		t.Fatalf("合法切停用应写 Enabled=false、Dirty=true 并清旧 Notice：draft=%+v notice=%q", e, c.View().Notice)
	}
	if len(eng.submitAttempts) != 0 {
		t.Fatalf("仅改本地启用状态不得发命令：%+v", eng.submitAttempts)
	}
	if err := c.SetRoleDraftField("enabled", "yes"); err == nil {
		t.Fatal("Enabled=false 后非法 setter 仍应拒绝")
	}
	if e := c.View().RoleEdit; e == nil || e.Enabled {
		t.Fatalf("从 false 出发的非法 setter 必须保留原值 false：%+v", e)
	}

	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("SaveRoleDraft 停用自定义角色: %v", err)
	}
	if len(eng.submitAttempts) != 1 || len(eng.cmds) != 1 {
		t.Fatalf("停用保存应恰发一条命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	cmd := eng.cmds[0]
	wantDisabledFields := map[string]string{
		"role": "security", "workspace": p7UIWorkspace, "scope": "user", "name": "安全审阅",
		"prompt": "旧的安全审阅提示词。", "sandbox": "read-only",
		"members": `[{"localId":"lead","agent":"dsh-a","model":"model-a"},{"localId":"audit","agent":"dsh-b","model":""}]`,
		"enabled": "false",
		"schema":  "none",
		"owns":    "[]",
	}
	if cmd.Kind != "update-role-template" || cmd.SessionID != "" || cmd.Model != "" || cmd.DriverID != "" || cmd.Text != "" ||
		!reflect.DeepEqual(cmd.Fields, wantDisabledFields) || len(cmd.Fields) != 10 {
		t.Fatalf("停用保存命令契约不符：%+v", cmd)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("停用保存成功后应清空草稿：%+v", v.RoleEdit)
	}
	rt := p46UIFindRole(t, v.RoleTemplates, "security")
	if rt.Enabled || !rt.CustomEditable || rt.MembersEditable || rt.Source != "user" ||
		rt.Name != "安全审阅" || rt.Prompt != "旧的安全审阅提示词。" || rt.Sandbox != "read-only" {
		t.Fatalf("停用保存后摘要不符：%+v", rt)
	}
	if p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("停用后 RoleOptions 不应含 security：%v", v.RoleOptions)
	}

	// 被停用自定义行仍可打开编辑器，修改内容并保持 enabled=false。
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("重新打开已停用自定义角色应成功：%v", err)
	}
	e = c.View().RoleEdit
	if e == nil || !e.Custom || e.Enabled || e.RoleID != "security" {
		t.Fatalf("重开被停用自定义角色应 populate Enabled=false：%+v", e)
	}
	if err := c.SetRoleDraftField("name", "安全审阅（停用中改名）"); err != nil {
		t.Fatalf("停用中 SetRoleDraftField(name): %v", err)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("停用中保存内容修改: %v", err)
	}
	if len(eng.cmds) != 2 || eng.cmds[1].Kind != "update-role-template" ||
		eng.cmds[1].Fields["enabled"] != "false" || eng.cmds[1].Fields["name"] != "安全审阅（停用中改名）" ||
		eng.cmds[1].Fields["schema"] != "none" || eng.cmds[1].Fields["owns"] != "[]" ||
		len(eng.cmds[1].Fields) != 10 {
		t.Fatalf("停用中更新应仍发 10 字段且 enabled=false/schema=none/owns=[]：%+v", eng.cmds[1])
	}
	v = c.View()
	rt = p46UIFindRole(t, v.RoleTemplates, "security")
	if rt.Enabled || rt.Name != "安全审阅（停用中改名）" || !rt.CustomEditable {
		t.Fatalf("停用中保存后应保持停用且更新名称：%+v", rt)
	}
	if p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("停用中改名后 RoleOptions 仍不得含 security：%v", v.RoleOptions)
	}

	// 重开被停用行并切回启用，保存后 RoleOptions 重现。
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("再次打开已停用自定义角色: %v", err)
	}
	if err := c.SetRoleDraftField("enabled", "true"); err != nil {
		t.Fatalf("SetRoleDraftField(enabled,true): %v", err)
	}
	if err := c.SetRoleDraftField("name", "安全审阅（重新启用）"); err != nil {
		t.Fatalf("SetRoleDraftField(name): %v", err)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("重新启用保存: %v", err)
	}
	if len(eng.cmds) != 3 || eng.cmds[2].Kind != "update-role-template" ||
		eng.cmds[2].Fields["enabled"] != "true" || eng.cmds[2].Fields["name"] != "安全审阅（重新启用）" ||
		eng.cmds[2].Fields["schema"] != "none" || eng.cmds[2].Fields["owns"] != "[]" ||
		len(eng.cmds[2].Fields) != 10 {
		t.Fatalf("重新启用应发 10 字段且 enabled=true/schema=none/owns=[]：%+v", eng.cmds[2])
	}
	v = c.View()
	rt = p46UIFindRole(t, v.RoleTemplates, "security")
	if !rt.Enabled || !rt.CustomEditable || rt.Name != "安全审阅（重新启用）" {
		t.Fatalf("重新启用后摘要应 Enabled=true 且可编辑：%+v", rt)
	}
	if !p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("重新启用后 RoleOptions 应重新含 security：%v", v.RoleOptions)
	}

	// 再停用后仍可从停用行走删除确认；删除成功角色消失、权限仍为自定义。
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("停用前打开自定义角色: %v", err)
	}
	if err := c.SetRoleDraftField("enabled", "false"); err != nil {
		t.Fatalf("SetRoleDraftField(enabled,false): %v", err)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("再次停用保存: %v", err)
	}
	if err := c.RequestDeleteCustomRole("security"); err != nil {
		t.Fatalf("已停用自定义角色仍应可请求删除：%v", err)
	}
	if v := c.View(); v.RoleDelete == nil || v.RoleDelete.RoleID != "security" || v.RoleDelete.Name != "安全审阅（重新启用）" {
		t.Fatalf("已停用角色删除待确认快照不符：%+v", v.RoleDelete)
	}
	if len(eng.cmds) != 4 {
		t.Fatalf("请求删除只应设待确认、不得发命令：%+v", eng.cmds)
	}
	if err := c.ConfirmDeleteCustomRole(); err != nil {
		t.Fatalf("确认删除已停用自定义角色应成功：%v", err)
	}
	v = c.View()
	if findRoleTemplateSummary(v.RoleTemplates, "security") != nil || p46UIHasString(v.RoleOptions, "security") || v.RoleDelete != nil {
		t.Fatalf("删除已停用自定义角色后应消失且清待确认：templates=%+v opts=%v delete=%+v", v.RoleTemplates, v.RoleOptions, v.RoleDelete)
	}
	wantKinds := []string{"update-role-template", "update-role-template", "update-role-template", "update-role-template", "delete-role-template"}
	if len(eng.cmds) != len(wantKinds) || len(eng.submitAttempts) != len(wantKinds) {
		t.Fatalf("生命周期命令数量不符：want=%v cmds=%+v attempts=%+v", wantKinds, eng.cmds, eng.submitAttempts)
	}
	for i, kind := range wantKinds {
		if eng.cmds[i].Kind != kind {
			t.Fatalf("命令[%d] kind=%q want=%q：%+v", i, eng.cmds[i].Kind, kind, eng.cmds)
		}
	}
	for _, kind := range []string{"restore-role-default", "save-role-template", "set-role-members", "update-builtin-role-template"} {
		if got := p7UIHasCmd(eng.cmds, kind); len(got) != 0 {
			t.Fatalf("自定义启停/删除路径不得误发 %s：%+v", kind, eng.cmds)
		}
	}
}

// TestP48CreateRejectsEnabledField 覆盖新建自定义角色始终启用：Create 草稿拒绝 enabled setter
// （保持 Enabled=false/Dirty=false/Notice 说明始终启用、零命令）；BuiltinTemplate 与自定义的 enabled
// 行为由 P47/P48 其它测试回归。
func TestP48CreateRejectsEnabledField(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: p7UIProjection(true)}}
	c := NewM3Controller(eng)
	if err := c.OpenNewRoleEditor(); err != nil {
		t.Fatalf("OpenNewRoleEditor: %v", err)
	}
	for _, value := range []string{"true", "false"} {
		err := c.SetRoleDraftField("enabled", value)
		if err == nil || !strings.Contains(err.Error(), "始终启用") || !strings.Contains(err.Error(), "不支持") {
			t.Fatalf("Create 设置 enabled=%q 应拒绝并说明始终启用：%v", value, err)
		}
		e := c.View().RoleEdit
		if e == nil || !e.Create || e.Enabled || e.Dirty {
			t.Fatalf("Create 被拒 enabled=%q 后应保留原草稿且不置 Dirty：%+v", value, e)
		}
		if notice := c.View().Notice; !strings.Contains(notice, "始终启用") {
			t.Fatalf("Create enabled 拒绝应显示 Notice：%q", notice)
		}
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("Create enabled 被拒不得发命令：cmds=%+v", eng.cmds)
	}
}
