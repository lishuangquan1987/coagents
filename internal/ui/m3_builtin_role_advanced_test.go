package ui

import (
	"reflect"
	"strings"
	"testing"
)

// TestP51BuiltinAdvancedPopulateAndDefaults 覆盖 BuiltinTemplate 只读高级字段 populate：reviewer 为
// never/review/[outbox/review.json]，analyst 为 never/none/4 项 owns；OwnsText 与 Custom 一样以换行
// join，且与摘要互不共享可变切片；缺省摘要字段归一为 never/none/空且只读展示 helper 不炸。
func TestP51BuiltinAdvancedPopulateAndDefaults(t *testing.T) {
	t.Run("reviewer", func(t *testing.T) {
		eng := newM3BuiltinRoleEditFake(p47UIProjection(true))
		c := NewM3Controller(eng)
		if err := c.OpenBuiltinTemplateEditor("reviewer"); err != nil {
			t.Fatalf("OpenBuiltinTemplateEditor(reviewer): %v", err)
		}
		if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("仅打开内置模板编辑器不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
		}
		v := c.View()
		e := v.RoleEdit
		wantOwns := []string{"outbox/review.json"}
		if e == nil || !e.BuiltinTemplate || e.Custom || e.Create || e.RoleID != "reviewer" ||
			e.Approval != "never" || e.Schema != "review" || !reflect.DeepEqual(e.Owns, wantOwns) ||
			e.OwnsText != "outbox/review.json" || e.Dirty {
			t.Fatalf("reviewer 只读高级字段 populate 不符：%+v", e)
		}
		// 修改 View 返回的 Owns 不应污染草稿或 Projection（populate 使用副本）。
		before := p46UIFindRole(t, v.RoleTemplates, "reviewer")
		e.Owns[0] = "outbox/mutated.json"
		v2 := c.View()
		if got := p46UIFindRole(t, v2.RoleTemplates, "reviewer"); !reflect.DeepEqual(got.Owns, before.Owns) {
			t.Fatalf("修改 View 的 Owns 不应改动 Projection 摘要：before=%v after=%v", before.Owns, got.Owns)
		}
		if got := v2.RoleEdit; got == nil || !reflect.DeepEqual(got.Owns, wantOwns) {
			t.Fatalf("修改 View 的 Owns 不应改动草稿副本：%+v", got)
		}
	})

	t.Run("analyst", func(t *testing.T) {
		eng := newM3BuiltinRoleEditFake(p47UIProjection(true))
		c := NewM3Controller(eng)
		if err := c.OpenBuiltinTemplateEditor("analyst"); err != nil {
			t.Fatalf("OpenBuiltinTemplateEditor(analyst): %v", err)
		}
		e := c.View().RoleEdit
		wantOwns := []string{"outbox/spec.md", "outbox/plan.json", "outbox/questions.json", "outbox/verdict.json"}
		if e == nil || !e.BuiltinTemplate || e.Custom || e.Create || e.RoleID != "analyst" ||
			e.Approval != "never" || e.Schema != "none" || !reflect.DeepEqual(e.Owns, wantOwns) ||
			e.OwnsText != "outbox/spec.md\noutbox/plan.json\noutbox/questions.json\noutbox/verdict.json" || e.Dirty {
			t.Fatalf("analyst 只读高级字段 populate 不符：%+v", e)
		}
		if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("仅打开 analyst 内置模板不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
		}
	})

	t.Run("missing summary fields normalize to never none empty", func(t *testing.T) {
		proj := p47SingleBuiltinProjection(true, "reviewer")
		for i := range proj.RoleTemplates {
			proj.RoleTemplates[i].Approval = ""
			proj.RoleTemplates[i].Schema = ""
			proj.RoleTemplates[i].Owns = nil
		}
		eng := newM3BuiltinRoleEditFake(proj)
		c := NewM3Controller(eng)
		if err := c.OpenBuiltinTemplateEditor("reviewer"); err != nil {
			t.Fatalf("OpenBuiltinTemplateEditor(缺省 high fields): %v", err)
		}
		e := c.View().RoleEdit
		if e == nil || !e.BuiltinTemplate || e.Approval != "never" || e.Schema != "none" ||
			len(e.Owns) != 0 || e.OwnsText != "" || e.Dirty {
			t.Fatalf("缺省摘要高级字段应归一 never/none/空：%+v", e)
		}
		if got := m3RoleSchemaDisplay(e.Schema); got != "无（none）" {
			t.Fatalf("缺省 Schema 只读标签应为 无（none），got=%q", got)
		}
		if got := m3RoleOwnsDisplay(e.Owns); got != "无（空）" {
			t.Fatalf("缺省 owns 只读文案应为 无（空），got=%q", got)
		}
		if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("缺省摘要仅打开编辑器不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
		}
	})
}

// TestP51BuiltinAdvancedSettersRejectAndSavePreserves 覆盖 BuiltinTemplate setter 对 approval/schema/
// owns 全部明确拒绝（只读/职责固定/不可编辑），保留原值+Notice+零命令+不 Dirty；随后合法 name/prompt/
// enabled 修改与保存仍发精确 6 字段（无 schema/owns/approval），fake 摘要高级字段保留 reviewer 真值。
func TestP51BuiltinAdvancedSettersRejectAndSavePreserves(t *testing.T) {
	eng := newM3BuiltinRoleEditFake(p47UIProjection(true))
	c := NewM3Controller(eng)
	if err := c.OpenBuiltinTemplateEditor("reviewer"); err != nil {
		t.Fatalf("OpenBuiltinTemplateEditor(reviewer): %v", err)
	}
	start := *c.View().RoleEdit
	for _, tc := range []struct{ field, value string }{
		{"approval", "never"},
		{"approval", "ask"},
		{"schema", "review"},
		{"schema", "none"},
		{"schema", "verdict"},
		{"owns", "outbox/report.md"},
		{"owns", ""},
		{"owns", "outbox/review.json, outbox/report.md"},
	} {
		err := c.SetRoleDraftField(tc.field, tc.value)
		if err == nil {
			t.Fatalf("BuiltinTemplate %s=%q 应被拒绝，实际成功", tc.field, tc.value)
		}
		for _, want := range []string{"只读", "职责固定", "不可编辑", tc.field} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("BuiltinTemplate %s 拒绝错误应包含 %q：%v", tc.field, want, err)
			}
		}
		v := c.View()
		e := v.RoleEdit
		if e == nil || !e.BuiltinTemplate || e.Approval != start.Approval || e.Schema != start.Schema ||
			!reflect.DeepEqual(e.Owns, start.Owns) || e.OwnsText != start.OwnsText ||
			e.Name != start.Name || e.Prompt != start.Prompt || e.Enabled != start.Enabled ||
			e.RoleID != start.RoleID || e.Sandbox != start.Sandbox || e.Dirty {
			t.Fatalf("BuiltinTemplate %s 被拒后应保留原值且不 Dirty：got=%+v start=%+v", tc.field, e, start)
		}
		if v.Notice == "" || !strings.Contains(v.Notice, "只读") || !strings.Contains(v.Notice, "职责固定") {
			t.Fatalf("BuiltinTemplate %s 被拒后 Notice 应显示真实拒绝原因：%q", tc.field, v.Notice)
		}
		if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("BuiltinTemplate %s 本地拒绝不得发命令：attempts=%+v cmds=%+v", tc.field, eng.submitAttempts, eng.cmds)
		}
	}

	wantName := "审阅者（Round51只读）"
	wantPrompt := "审阅者 Round51 只读高级字段保存测试 prompt。"
	for field, value := range map[string]string{"name": wantName, "prompt": wantPrompt, "enabled": "false"} {
		if err := c.SetRoleDraftField(field, value); err != nil {
			t.Fatalf("BuiltinTemplate SetRoleDraftField(%s): %v", field, err)
		}
	}
	if e := c.View().RoleEdit; e == nil || e.Name != wantName || e.Prompt != wantPrompt || e.Enabled || !e.Dirty ||
		e.Approval != start.Approval || e.Schema != start.Schema || !reflect.DeepEqual(e.Owns, start.Owns) ||
		e.OwnsText != start.OwnsText {
		t.Fatalf("合法字段修改后高级字段应保持原值：%+v", e)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("BuiltinTemplate SaveRoleDraft: %v", err)
	}
	if len(eng.cmds) != 1 || len(eng.submitAttempts) != 1 || eng.cmds[0].Kind != "update-builtin-role-template" {
		t.Fatalf("内置模板保存应恰好一条 update-builtin-role-template：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	cmd := eng.cmds[0]
	wantFields := p47TemplateFields("reviewer", wantName, wantPrompt, "false", start.Scope, p7UIWorkspace)
	if !reflect.DeepEqual(cmd.Fields, wantFields) || len(cmd.Fields) != 6 {
		t.Fatalf("内置模板保存仍应为精确 6 字段（无 schema/owns/approval）：got=%+v want=%+v", cmd.Fields, wantFields)
	}
	for _, forbidden := range []string{"schema", "owns", "approval"} {
		if _, ok := cmd.Fields[forbidden]; ok {
			t.Fatalf("内置模板保存命令不得携带 %s：%+v", forbidden, cmd.Fields)
		}
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("保存成功后应清空内置模板草稿：%+v", v.RoleEdit)
	}
	rt := p46UIFindRole(t, v.RoleTemplates, "reviewer")
	wantOwns := []string{"outbox/review.json"}
	if rt.Name != wantName || rt.Prompt != wantPrompt || rt.Enabled || rt.Approval != "never" ||
		rt.Schema != "review" || !reflect.DeepEqual(rt.Owns, wantOwns) || rt.CustomEditable || !rt.MembersEditable {
		t.Fatalf("保存后 fake 摘要应保留 advanced 真值并更新合法字段：%+v", rt)
	}
}

// TestP51BuiltinAdvancedFixtureTruth 固定 p47UIProjection 三内置角色真实高级字段夹具，后续 P47/P51 都依赖。
func TestP51BuiltinAdvancedFixtureTruth(t *testing.T) {
	p := p47UIProjection(true)
	cases := []struct {
		id     string
		schema string
		owns   []string
	}{
		{"analyst", "none", []string{"outbox/spec.md", "outbox/plan.json", "outbox/questions.json", "outbox/verdict.json"}},
		{"coder", "none", []string{"outbox/report.md"}},
		{"reviewer", "review", []string{"outbox/review.json"}},
	}
	for _, tc := range cases {
		rt := p46UIFindRole(t, p.RoleTemplates, tc.id)
		if rt.Approval != "never" || rt.Schema != tc.schema || !reflect.DeepEqual(rt.Owns, tc.owns) {
			t.Fatalf("p47UIProjection %s 高级字段真值不符：%+v", tc.id, rt)
		}
	}
}
