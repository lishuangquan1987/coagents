package ui

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// p49AdvancedProjection 在 p46UIProjection 的 security 自定义角色上设置显式高级摘要，供 Round49 测试。
func p49AdvancedProjection(approval, schema string, owns []string, enabled bool) Projection {
	p := p46UIProjection(true)
	for i := range p.RoleTemplates {
		if p.RoleTemplates[i].ID == "security" {
			p.RoleTemplates[i].Approval = approval
			p.RoleTemplates[i].Schema = schema
			p.RoleTemplates[i].Owns = append([]string(nil), owns...)
			p.RoleTemplates[i].Enabled = enabled
		}
	}
	return p
}

// TestP49CustomRoleAdvancedControllerPopulateAndRejections 覆盖自定义编辑器高级字段 populate/
// 缺省归一（Approval 空→never、Schema 空→none、Owns 深拷贝）、非法 schema/approval setter 保留原值
// +Notice+零命令，以及 owns 的人类输入换行/逗号解析、trim、空段忽略与空输入清空。
func TestP49CustomRoleAdvancedControllerPopulateAndRejections(t *testing.T) {
	// 旧摘要缺省字段：populate 必须归一为 never/none/空，而不是空值。
	engDefault := newM3RoleEditDeleteFake(p46UIProjection(true))
	cDefault := NewM3Controller(engDefault)
	if err := cDefault.OpenRoleEditor("security"); err != nil {
		t.Fatalf("OpenRoleEditor(default security): %v", err)
	}
	eDefault := cDefault.View().RoleEdit
	if eDefault == nil || !eDefault.Custom || eDefault.Approval != "never" || eDefault.Schema != "none" ||
		len(eDefault.Owns) != 0 || eDefault.OwnsText != "" {
		t.Fatalf("缺省高级摘要应归一 Approval=never/Schema=none/Owns=[]：%+v", eDefault)
	}
	if len(engDefault.submitAttempts) != 0 || len(engDefault.cmds) != 0 {
		t.Fatalf("打开编辑器不得发命令：attempts=%+v cmds=%+v", engDefault.submitAttempts, engDefault.cmds)
	}

	ownsInitial := []string{"outbox/report.md", "outbox/review.json"}
	eng := newM3RoleEditDeleteFake(p49AdvancedProjection("never", "review", ownsInitial, true))
	c := NewM3Controller(eng)
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("OpenRoleEditor(advanced security): %v", err)
	}
	e := c.View().RoleEdit
	if e == nil || !e.Custom || e.Create || e.BuiltinTemplate || !e.Enabled || e.Approval != "never" ||
		e.Schema != "review" || !reflect.DeepEqual(e.Owns, ownsInitial) ||
		e.OwnsText != "outbox/report.md\noutbox/review.json" || e.Dirty {
		t.Fatalf("自定义高级字段初始 populate 不符：%+v", e)
	}
	// View.RoleEdit.Owns 是独立深拷贝：改快照切片不得影响投影/草稿。
	e.Owns[0] = "outbox/mutated-view.md"
	if rt := p46UIFindRole(t, eng.proj.RoleTemplates, "security"); !reflect.DeepEqual(rt.Owns, ownsInitial) {
		t.Fatalf("修改 View.RoleEdit.Owns 不得污染投影摘要：%+v", rt.Owns)
	}
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("重新打开高级 security: %v", err)
	}
	if e = c.View().RoleEdit; e == nil || !reflect.DeepEqual(e.Owns, ownsInitial) {
		t.Fatalf("重开自定义编辑器应重新 populate 原始 Owns：%+v", e)
	}
	if len(eng.submitAttempts) != 0 {
		t.Fatalf("打开/修改快照不得发命令：%+v", eng.submitAttempts)
	}

	for _, bad := range []string{"", "REVIEW", " review", "review ", "unknown"} {
		err := c.SetRoleDraftField("schema", bad)
		if err == nil || !strings.Contains(err.Error(), "Schema") || !strings.Contains(err.Error(), "非法") ||
			!strings.Contains(err.Error(), "none|review|verdict|questions|plan") {
			t.Fatalf("schema=%q 应拒绝并说明允许值：%v", bad, err)
		}
		if got := c.View().RoleEdit; got == nil || got.Schema != "review" || got.Dirty || got.Approval != "never" ||
			!reflect.DeepEqual(got.Owns, ownsInitial) || got.OwnsText != "outbox/report.md\noutbox/review.json" {
			t.Fatalf("非法 schema=%q 必须保留原值且不置 Dirty：%+v", bad, got)
		}
		if notice := c.View().Notice; !strings.Contains(notice, "Schema") || !strings.Contains(notice, "非法") {
			t.Fatalf("非法 schema=%q 应记录真实 Notice：%q", bad, notice)
		}
		if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("非法 schema=%q 不得发命令：attempts=%+v cmds=%+v", bad, eng.submitAttempts, eng.cmds)
		}
	}
	for _, bad := range []string{"never", "ask", ""} {
		err := c.SetRoleDraftField("approval", bad)
		if err == nil || !strings.Contains(err.Error(), "只读") || !strings.Contains(err.Error(), "不可编辑") ||
			!strings.Contains(err.Error(), "固定") {
			t.Fatalf("approval=%q 应拒绝并说明只读固定：%v", bad, err)
		}
		if got := c.View().RoleEdit; got == nil || got.Approval != "never" || got.Schema != "review" || got.Dirty ||
			!reflect.DeepEqual(got.Owns, ownsInitial) || got.OwnsText != "outbox/report.md\noutbox/review.json" {
			t.Fatalf("approval=%q 被拒必须保留原值且不置 Dirty：%+v", bad, got)
		}
		if notice := c.View().Notice; !strings.Contains(notice, "只读") || !strings.Contains(notice, "审批") {
			t.Fatalf("approval 被拒应记录真实 Notice：%q", notice)
		}
		if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("approval=%q 不得发命令：attempts=%+v cmds=%+v", bad, eng.submitAttempts, eng.cmds)
		}
	}

	const mixedOwnsInput = " outbox/a.md,\n outbox/b.json , ,\n\n outbox/c.txt "
	if err := c.SetRoleDraftField("owns", mixedOwnsInput); err != nil {
		t.Fatalf("owns 换行/逗号解析失败: %v", err)
	}
	e = c.View().RoleEdit
	wantThree := []string{"outbox/a.md", "outbox/b.json", "outbox/c.txt"}
	if e == nil || !reflect.DeepEqual(e.Owns, wantThree) || e.OwnsText != mixedOwnsInput || !e.Dirty || c.View().Notice != "" {
		t.Fatalf("owns 混合输入解析结果不符：draft=%+v notice=%q", e, c.View().Notice)
	}
	const emptyOwnsInput = " \n , \n "
	if err := c.SetRoleDraftField("owns", emptyOwnsInput); err != nil {
		t.Fatalf("owns 空输入清空失败: %v", err)
	}
	e = c.View().RoleEdit
	if e == nil || len(e.Owns) != 0 || e.OwnsText != emptyOwnsInput || !e.Dirty {
		t.Fatalf("owns 空输入（仅空白/逗号/换行）应清空为 []：%+v", e)
	}
	const finalOwnsInput = "outbox/report.md,\n outbox/verdict.json , "
	if err := c.SetRoleDraftField("owns", finalOwnsInput); err != nil {
		t.Fatalf("owns 再次设置失败: %v", err)
	}
	e = c.View().RoleEdit
	if want := []string{"outbox/report.md", "outbox/verdict.json"}; e == nil || !reflect.DeepEqual(e.Owns, want) ||
		e.OwnsText != finalOwnsInput {
		t.Fatalf("owns 第二次解析结果不符：%+v want=%v", e, want)
	}
	if err := c.SetRoleDraftField("schema", "verdict"); err != nil {
		t.Fatalf("SetRoleDraftField(schema,verdict): %v", err)
	}
	if e = c.View().RoleEdit; e == nil || e.Schema != "verdict" || e.Approval != "never" || len(e.Owns) != 2 || !e.Dirty {
		t.Fatalf("合法 schema/owns setter 后草稿不符：%+v", e)
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("仅本地 schema/owns 输入不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
}

// TestP49CustomRoleAdvancedControllerSaveClearDisabledFailure 覆盖保存精确 10 字段（schema verdict +
// owns JSON 数组）、投影/重启 fake 摘要更新、显式清空 owns=[]/schema=none、停用中改高级且保持停用，
// 以及失败保留含高级字段草稿 + Notice + 重试成功。
func TestP49CustomRoleAdvancedControllerSaveClearDisabledFailure(t *testing.T) {
	ownsInitial := []string{"outbox/report.md", "outbox/review.json"}
	eng := newM3RoleEditDeleteFake(p49AdvancedProjection("never", "review", ownsInitial, true))
	c := NewM3Controller(eng)
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("OpenRoleEditor(security): %v", err)
	}
	if e := c.View().RoleEdit; e == nil || e.OwnsText != "outbox/report.md\noutbox/review.json" {
		t.Fatalf("首次打开应把摘要 Owns join 初始化 OwnsText：%+v", e)
	}
	if err := c.SetRoleDraftField("schema", "verdict"); err != nil {
		t.Fatalf("SetRoleDraftField(schema): %v", err)
	}
	const firstRawOwns = "outbox/report.md,\n outbox/verdict.json , "
	if err := c.SetRoleDraftField("owns", firstRawOwns); err != nil {
		t.Fatalf("SetRoleDraftField(owns): %v", err)
	}
	if e := c.View().RoleEdit; e == nil || e.OwnsText != firstRawOwns || len(e.Owns) != 2 {
		t.Fatalf("setter owns 应原样保存 OwnsText 并同步解析 Owns：%+v", e)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("SaveRoleDraft 高级更新: %v", err)
	}
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-role-template" {
		t.Fatalf("高级保存应恰一条 update-role-template：%+v", eng.cmds)
	}
	cmd := eng.cmds[0]
	wantFields := map[string]string{
		"role": "security", "workspace": p7UIWorkspace, "scope": "user", "name": "安全审阅",
		"prompt": "旧的安全审阅提示词。", "sandbox": "read-only",
		"members": `[{"localId":"lead","agent":"dsh-a","model":"model-a"},{"localId":"audit","agent":"dsh-b","model":""}]`,
		"enabled": "true", "schema": "verdict", "owns": `["outbox/report.md","outbox/verdict.json"]`,
	}
	if cmd.SessionID != "" || cmd.Model != "" || cmd.DriverID != "" || cmd.Text != "" ||
		!reflect.DeepEqual(cmd.Fields, wantFields) || len(cmd.Fields) != 10 {
		t.Fatalf("高级 update-role-template 命令契约不符：%+v", cmd)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("高级保存成功后应清空草稿：%+v", v.RoleEdit)
	}
	rt := p46UIFindRole(t, v.RoleTemplates, "security")
	wantOwns := []string{"outbox/report.md", "outbox/verdict.json"}
	if !rt.Enabled || !rt.CustomEditable || rt.MembersEditable || rt.Name != "安全审阅" || rt.Approval != "never" ||
		rt.Schema != "verdict" || !reflect.DeepEqual(rt.Owns, wantOwns) {
		t.Fatalf("高级保存后 fake 摘要不符：%+v", rt)
	}
	if !p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("高级保存后启用角色应仍在 RoleOptions：%v", v.RoleOptions)
	}

	// 重开确认 fake 已用新 schema/owns 刷新摘要，再显式清空。
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("重开高级保存后的 security: %v", err)
	}
	if e := c.View().RoleEdit; e == nil || e.Schema != "verdict" || e.Approval != "never" || !reflect.DeepEqual(e.Owns, wantOwns) ||
		e.OwnsText != "outbox/report.md\noutbox/verdict.json" {
		t.Fatalf("重开应 populate fake 更新后的 schema/owns：%+v", e)
	}
	if err := c.SetRoleDraftField("schema", "none"); err != nil {
		t.Fatalf("清空 schema: %v", err)
	}
	const clearRawOwns = " \n,\n "
	if err := c.SetRoleDraftField("owns", clearRawOwns); err != nil {
		t.Fatalf("清空 owns: %v", err)
	}
	if e := c.View().RoleEdit; e == nil || e.OwnsText != clearRawOwns || len(e.Owns) != 0 {
		t.Fatalf("清空 owns 时 OwnsText 应保留原始输入且 Owns=[]：%+v", e)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("清空高级字段保存: %v", err)
	}
	if len(eng.cmds) != 2 || eng.cmds[1].Kind != "update-role-template" || len(eng.cmds[1].Fields) != 10 ||
		eng.cmds[1].Fields["schema"] != "none" || eng.cmds[1].Fields["owns"] != "[]" ||
		eng.cmds[1].Fields["enabled"] != "true" {
		t.Fatalf("清空高级字段命令契约不符：%+v", eng.cmds[1])
	}
	v = c.View()
	rt = p46UIFindRole(t, v.RoleTemplates, "security")
	if !rt.Enabled || rt.Approval != "never" || rt.Schema != "none" || len(rt.Owns) != 0 || rt.Name != "安全审阅" {
		t.Fatalf("清空高级字段后摘要不符：%+v", rt)
	}
	if !p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("清空高级字段后启用角色应仍在 RoleOptions：%v", v.RoleOptions)
	}

	// 停用与高级字段同改，随后重开被停用行改高级字段：保持 enabled=false。
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("再次打开 security: %v", err)
	}
	if e := c.View().RoleEdit; e == nil || e.OwnsText != "" || len(e.Owns) != 0 {
		t.Fatalf("清空保存后重开 OwnsText/Owns 应为空：%+v", e)
	}
	if err := c.SetRoleDraftField("enabled", "false"); err != nil {
		t.Fatalf("SetRoleDraftField(enabled,false): %v", err)
	}
	if err := c.SetRoleDraftField("schema", "plan"); err != nil {
		t.Fatalf("SetRoleDraftField(schema,plan): %v", err)
	}
	if err := c.SetRoleDraftField("owns", "outbox/report.md\noutbox/spec.md"); err != nil {
		t.Fatalf("SetRoleDraftField(owns 两项): %v", err)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("停用+高级保存: %v", err)
	}
	if len(eng.cmds) != 3 || eng.cmds[2].Kind != "update-role-template" || len(eng.cmds[2].Fields) != 10 ||
		eng.cmds[2].Fields["enabled"] != "false" || eng.cmds[2].Fields["schema"] != "plan" ||
		eng.cmds[2].Fields["owns"] != `["outbox/report.md","outbox/spec.md"]` {
		t.Fatalf("停用+高级命令契约不符：%+v", eng.cmds[2])
	}
	v = c.View()
	rt = p46UIFindRole(t, v.RoleTemplates, "security")
	if rt.Enabled || !rt.CustomEditable || rt.Approval != "never" || rt.Schema != "plan" ||
		!reflect.DeepEqual(rt.Owns, []string{"outbox/report.md", "outbox/spec.md"}) {
		t.Fatalf("停用+高级保存后摘要不符：%+v", rt)
	}
	if p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("停用+高级保存后 RoleOptions 不应含 security：%v", v.RoleOptions)
	}

	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("重开被停用高级行: %v", err)
	}
	eDisabled := c.View().RoleEdit
	if eDisabled == nil || !eDisabled.Custom || eDisabled.Enabled || eDisabled.Schema != "plan" ||
		eDisabled.Approval != "never" || !reflect.DeepEqual(eDisabled.Owns, []string{"outbox/report.md", "outbox/spec.md"}) ||
		eDisabled.OwnsText != "outbox/report.md\noutbox/spec.md" {
		t.Fatalf("重开被停用行应 populate Enabled=false 与高级字段：%+v", eDisabled)
	}
	if err := c.SetRoleDraftField("schema", "questions"); err != nil {
		t.Fatalf("停用行 SetRoleDraftField(schema,questions): %v", err)
	}
	if err := c.SetRoleDraftField("owns", " outbox/report.md "); err != nil {
		t.Fatalf("停用行 SetRoleDraftField(owns): %v", err)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("停用中改高级保存: %v", err)
	}
	if len(eng.cmds) != 4 || eng.cmds[3].Kind != "update-role-template" || len(eng.cmds[3].Fields) != 10 ||
		eng.cmds[3].Fields["enabled"] != "false" || eng.cmds[3].Fields["schema"] != "questions" ||
		eng.cmds[3].Fields["owns"] != `["outbox/report.md"]` {
		t.Fatalf("停用中改高级命令契约不符：%+v", eng.cmds[3])
	}
	v = c.View()
	rt = p46UIFindRole(t, v.RoleTemplates, "security")
	if rt.Enabled || !rt.CustomEditable || rt.Schema != "questions" || rt.Approval != "never" ||
		!reflect.DeepEqual(rt.Owns, []string{"outbox/report.md"}) {
		t.Fatalf("停用中改高级后摘要不符：%+v", rt)
	}
	if p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("停用中改高级后 RoleOptions 仍不得含 security：%v", v.RoleOptions)
	}

	// 失败保留含高级字段的草稿：Notice/零新命令，故障解除后重试成功。
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("失败测试前打开 security: %v", err)
	}
	if e := c.View().RoleEdit; e == nil || e.OwnsText != "outbox/report.md" {
		t.Fatalf("失败测试前打开应 populate 上一步保存的 OwnsText：%+v", e)
	}
	if err := c.SetRoleDraftField("name", "失败保留高级"); err != nil {
		t.Fatalf("SetRoleDraftField(name): %v", err)
	}
	if err := c.SetRoleDraftField("schema", "review"); err != nil {
		t.Fatalf("SetRoleDraftField(schema,review): %v", err)
	}
	const failedRawOwns = "outbox/report.md, outbox/verdict.json"
	if err := c.SetRoleDraftField("owns", failedRawOwns); err != nil {
		t.Fatalf("SetRoleDraftField(owns 两项): %v", err)
	}
	sentinel := errors.New("P49 高级字段保存后端拒绝")
	eng.fail = sentinel
	beforeCmds := len(eng.cmds)
	beforeAttempts := len(eng.submitAttempts)
	if err := c.SaveRoleDraft(); err == nil {
		t.Fatal("高级字段保存失败时应返回错误")
	}
	v = c.View()
	eFailed := v.RoleEdit
	if eFailed == nil || !eFailed.Custom || eFailed.Enabled || eFailed.Name != "失败保留高级" ||
		eFailed.Schema != "review" || eFailed.Approval != "never" ||
		!reflect.DeepEqual(eFailed.Owns, []string{"outbox/report.md", "outbox/verdict.json"}) ||
		eFailed.OwnsText != failedRawOwns {
		t.Fatalf("失败必须保留含高级字段的完整草稿：%+v", eFailed)
	}
	if !strings.Contains(v.Notice, sentinel.Error()) {
		t.Fatalf("失败应展示真实 Notice：%q", v.Notice)
	}
	if len(eng.cmds) != beforeCmds || len(eng.submitAttempts) != beforeAttempts+1 {
		t.Fatalf("失败尝试应恰一次且不误记成功：cmds=%+v attempts=%+v", eng.cmds, eng.submitAttempts)
	}
	eng.fail = nil
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("故障解除后重试高级保存: %v", err)
	}
	if len(eng.cmds) != beforeCmds+1 || eng.cmds[beforeCmds].Kind != "update-role-template" ||
		len(eng.cmds[beforeCmds].Fields) != 10 || eng.cmds[beforeCmds].Fields["enabled"] != "false" ||
		eng.cmds[beforeCmds].Fields["schema"] != "review" ||
		eng.cmds[beforeCmds].Fields["owns"] != `["outbox/report.md","outbox/verdict.json"]` ||
		eng.cmds[beforeCmds].Fields["name"] != "失败保留高级" {
		t.Fatalf("失败重试成功命令契约不符：%+v", eng.cmds[beforeCmds])
	}
	v = c.View()
	if v.RoleEdit != nil {
		t.Fatalf("失败重试成功后应清空草稿：%+v", v.RoleEdit)
	}
	rt = p46UIFindRole(t, v.RoleTemplates, "security")
	if rt.Enabled || !rt.CustomEditable || rt.Name != "失败保留高级" || rt.Schema != "review" ||
		rt.Approval != "never" || !reflect.DeepEqual(rt.Owns, []string{"outbox/report.md", "outbox/verdict.json"}) {
		t.Fatalf("失败重试成功后 fake 摘要不符：%+v", rt)
	}
	if p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("失败重试后角色仍停用，不得在 RoleOptions：%v", v.RoleOptions)
	}
	if len(eng.cmds) != 5 {
		t.Fatalf("高级生命周期应恰五条 update 命令：%+v", eng.cmds)
	}
	for i, cmd := range eng.cmds {
		if cmd.Kind != "update-role-template" {
			t.Fatalf("命令[%d] 应为 update-role-template：%+v", i, cmd)
		}
	}
	for _, kind := range []string{"restore-role-default", "save-role-template", "set-role-members", "update-builtin-role-template", "delete-role-template"} {
		if got := p7UIHasCmd(eng.cmds, kind); len(got) != 0 {
			t.Fatalf("自定义高级字段路径不得误发 %s：%+v", kind, eng.cmds)
		}
	}
}

// TestP49CreateBuiltinMemberRejectAdvancedFields 覆盖 Round50 后 Create 已允许 schema/owns（默认 none/[]、
// approval 只读 never、enabled 仍拒绝），而 BuiltinTemplate 仍只支持 name/prompt/enabled、拒绝
// schema/owns/approval，旧内置成员编辑草稿仍只允许成员/保存范围；拒绝均保留原值、Notice、零命令。
func TestP49CreateBuiltinMemberRejectAdvancedFields(t *testing.T) {
	// Create：默认 Approval=never/Schema=none/Owns=[]；非法 schema/approval/enabled 仍拒绝，
	// 合法 schema/owns 现已允许且只改本地草稿。
	engCreate := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: p7UIProjection(true)}}
	cCreate := NewM3Controller(engCreate)
	if err := cCreate.OpenNewRoleEditor(); err != nil {
		t.Fatalf("OpenNewRoleEditor: %v", err)
	}
	if e := cCreate.View().RoleEdit; e == nil || !e.Create || e.Approval != "never" || e.Schema != "none" ||
		len(e.Owns) != 0 || e.OwnsText != "" {
		t.Fatalf("Create 初始高级默认应为 Approval=never/Schema=none/Owns=[]/OwnsText=\"\"：%+v", e)
	}
	for _, tc := range []struct{ field, value, want string }{
		{"schema", "unknown", "非法"},
		{"approval", "never", "只读固定"},
		{"enabled", "false", "始终启用"},
	} {
		err := cCreate.SetRoleDraftField(tc.field, tc.value)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("Create 设置 %s=%q 应拒绝并含 %q：%v", tc.field, tc.value, tc.want, err)
		}
		e := cCreate.View().RoleEdit
		if e == nil || !e.Create || e.Enabled || e.Schema != "none" || e.Approval != "never" || len(e.Owns) != 0 || e.Dirty {
			t.Fatalf("Create 被拒 %s=%q 后必须保留默认状态且不置 Dirty：%+v", tc.field, tc.value, e)
		}
		if notice := cCreate.View().Notice; !strings.Contains(notice, tc.want) {
			t.Fatalf("Create 被拒 %s 应记录真实 Notice：%q", tc.field, notice)
		}
	}
	if len(engCreate.cmds) != 0 {
		t.Fatalf("Create 高级字段被拒不得发命令：%+v", engCreate.cmds)
	}
	if err := cCreate.SetRoleDraftField("schema", "verdict"); err != nil {
		t.Fatalf("Create 合法 schema=verdict 应允许：%v", err)
	}
	if err := cCreate.SetRoleDraftField("owns", "outbox/report.md, outbox/verdict.json"); err != nil {
		t.Fatalf("Create 合法 owns 应允许：%v", err)
	}
	if e := cCreate.View().RoleEdit; e == nil || e.Schema != "verdict" || len(e.Owns) != 2 ||
		e.OwnsText != "outbox/report.md, outbox/verdict.json" || !e.Dirty {
		t.Fatalf("Create 合法 schema/owns 应写入草稿：%+v", e)
	}
	if len(engCreate.cmds) != 0 {
		t.Fatalf("Create 本地 schema/owns 输入不得发命令：%+v", engCreate.cmds)
	}

	// BuiltinTemplate：Round51 起只读 populate 高级真值（coder none/never/[outbox/report.md]），
	// 仍只允许 name/prompt/enabled；schema/owns/approval setter 均按只读/职责固定/不可编辑拒绝，
	// 保留原值+Notice+零命令+不 Dirty。
	engBuiltin := newM3BuiltinRoleEditFake(p47UIProjection(true))
	cBuiltin := NewM3Controller(engBuiltin)
	if err := cBuiltin.OpenBuiltinTemplateEditor("coder"); err != nil {
		t.Fatalf("OpenBuiltinTemplateEditor(coder): %v", err)
	}
	builtinOwns := []string{"outbox/report.md"}
	if e := cBuiltin.View().RoleEdit; e == nil || !e.BuiltinTemplate || e.Approval != "never" ||
		e.Schema != "none" || !reflect.DeepEqual(e.Owns, builtinOwns) || e.OwnsText != "outbox/report.md" {
		t.Fatalf("BuiltinTemplate 应只读 populate coder 高级真值：%+v", e)
	}
	for _, tc := range []struct{ field, value string }{
		{"schema", "review"}, {"owns", `["outbox/report.md"]`}, {"approval", "never"},
	} {
		err := cBuiltin.SetRoleDraftField(tc.field, tc.value)
		if err == nil || !strings.Contains(err.Error(), "只读") || !strings.Contains(err.Error(), "职责固定") ||
			!strings.Contains(err.Error(), "不可编辑") || !strings.Contains(err.Error(), tc.field) {
			t.Fatalf("BuiltinTemplate 设置 %s 应按只读/职责固定/不可编辑拒绝：%v", tc.field, err)
		}
		e := cBuiltin.View().RoleEdit
		if e == nil || !e.BuiltinTemplate || e.Custom || e.Schema != "none" || e.Approval != "never" ||
			!reflect.DeepEqual(e.Owns, builtinOwns) || e.OwnsText != "outbox/report.md" || e.Dirty ||
			cBuiltin.View().Notice == "" {
			t.Fatalf("BuiltinTemplate 被拒 %s 后必须保留原草稿+Notice：%+v", tc.field, e)
		}
	}
	if len(engBuiltin.submitAttempts) != 0 || len(engBuiltin.cmds) != 0 {
		t.Fatalf("BuiltinTemplate 高级字段被拒不得发命令：attempts=%+v cmds=%+v", engBuiltin.submitAttempts, engBuiltin.cmds)
	}

	// 旧内置成员编辑：schema/owns/approval 走旧拒绝文案，草稿保留。
	engMember := newM3RoleEditDeleteFake(p46UIProjection(true))
	cMember := NewM3Controller(engMember)
	if err := cMember.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("OpenRoleEditor(coder member): %v", err)
	}
	for _, tc := range []struct{ field, value string }{
		{"schema", "review"}, {"owns", `["outbox/report.md"]`}, {"approval", "never"},
	} {
		err := cMember.SetRoleDraftField(tc.field, tc.value)
		if err == nil || !strings.Contains(err.Error(), "内置角色成员编辑草稿") {
			t.Fatalf("旧成员编辑器设置 %s 应保留旧拒绝文案：%v", tc.field, err)
		}
		e := cMember.View().RoleEdit
		if e == nil || e.Custom || e.BuiltinTemplate || e.Schema != "" || e.Approval != "" || len(e.Owns) != 0 || e.Dirty {
			t.Fatalf("旧成员编辑器被拒 %s 后草稿不符：%+v", tc.field, e)
		}
	}
	if len(engMember.submitAttempts) != 0 || len(engMember.cmds) != 0 {
		t.Fatalf("旧成员编辑器高级字段被拒不得发命令：attempts=%+v cmds=%+v", engMember.submitAttempts, engMember.cmds)
	}
}

// TestP49CustomUpdateFakePreservesAdvancedWhenKeysAbsent 覆盖旧 7/8 字段 fake 兼容：update-role-template
// 不带 schema/owns（以及旧 7 字段不带 enabled）时不得覆盖已有高级摘要；Approval 永不改。
func TestP49CustomUpdateFakePreservesAdvancedWhenKeysAbsent(t *testing.T) {
	ownsInitial := []string{"outbox/report.md", "outbox/review.json"}
	eng := newM3RoleEditDeleteFake(p49AdvancedProjection("never", "review", ownsInitial, true))
	old7 := map[string]string{
		"role": "security", "workspace": p7UIWorkspace, "scope": "user",
		"name": "旧七字段 fake 更新", "prompt": "旧七字段 fake 提示词。", "sandbox": "read-only",
		"members": `[{"localId":"lead","agent":"dsh-a","model":"model-a"},{"localId":"audit","agent":"dsh-b","model":""}]`,
	}
	if err := eng.Submit(Command{Kind: "update-role-template", Fields: old7}); err != nil {
		t.Fatalf("fake 旧 7 字段 update 应成功：%v", err)
	}
	rt := p46UIFindRole(t, eng.proj.RoleTemplates, "security")
	if rt.Name != "旧七字段 fake 更新" || !rt.Enabled || rt.Approval != "never" || rt.Schema != "review" ||
		!reflect.DeepEqual(rt.Owns, ownsInitial) || !rt.Modified || !rt.CustomEditable {
		t.Fatalf("fake 旧 7 字段 update 不应覆盖 enabled/schema/owns/approval：%+v", rt)
	}
	old8 := make(map[string]string, len(old7)+1)
	for k, v := range old7 {
		old8[k] = v
	}
	old8["enabled"] = "false"
	old8["name"] = "旧八字段 fake 停用"
	if err := eng.Submit(Command{Kind: "update-role-template", Fields: old8}); err != nil {
		t.Fatalf("fake 旧 8 字段 update 应成功：%v", err)
	}
	rt = p46UIFindRole(t, eng.proj.RoleTemplates, "security")
	if rt.Enabled || rt.Name != "旧八字段 fake 停用" || rt.Approval != "never" || rt.Schema != "review" ||
		!reflect.DeepEqual(rt.Owns, ownsInitial) || !rt.Modified || !rt.CustomEditable {
		t.Fatalf("fake 旧 8 字段 update 不应覆盖 schema/owns/approval：%+v", rt)
	}
}

// TestP49AskApprovalPopulateReadOnlyAndNotSent 是可选验证：摘要 Approval=="ask" 时自定义编辑器
// populate 原样 ask（不伪装 never），setter 仍只读拒绝，保存命令不携带 approval 且 fake 摘要不改写它；
// Tester 只读文案在 m3_role_advanced_tester_test.go 覆盖。
func TestP49AskApprovalPopulateReadOnlyAndNotSent(t *testing.T) {
	eng := newM3RoleEditDeleteFake(p49AdvancedProjection("ask", "review", []string{"outbox/report.md"}, true))
	c := NewM3Controller(eng)
	if err := c.OpenRoleEditor("security"); err != nil {
		t.Fatalf("OpenRoleEditor(ask security): %v", err)
	}
	e := c.View().RoleEdit
	if e == nil || !e.Custom || e.Approval != "ask" || e.Schema != "review" ||
		!reflect.DeepEqual(e.Owns, []string{"outbox/report.md"}) || e.OwnsText != "outbox/report.md" {
		t.Fatalf("Approval==ask 摘要应原样 populate（只读展示，不伪装 never）：%+v", e)
	}
	if err := c.SetRoleDraftField("approval", "never"); err == nil || !strings.Contains(err.Error(), "只读") {
		t.Fatalf("Approval==ask 时 setter 仍应只读拒绝：%v", err)
	}
	if err := c.SetRoleDraftField("schema", "verdict"); err != nil {
		t.Fatalf("Approval==ask 只读不影响合法 schema setter：%v", err)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("UI fake 保存（仅验证不发 approval 字段）: %v", err)
	}
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-role-template" || len(eng.cmds[0].Fields) != 10 {
		t.Fatalf("ask 摘要保存应仍为精确 10 字段 update：%+v", eng.cmds)
	}
	if _, exists := eng.cmds[0].Fields["approval"]; exists {
		t.Fatalf("保存命令不得携带 approval 字段：%+v", eng.cmds[0].Fields)
	}
	rt := p46UIFindRole(t, c.View().RoleTemplates, "security")
	if rt.Approval != "ask" || rt.Schema != "verdict" || !reflect.DeepEqual(rt.Owns, []string{"outbox/report.md"}) {
		t.Fatalf("保存不得改写摘要 Approval=ask，只更新 schema/owns：%+v", rt)
	}
}
