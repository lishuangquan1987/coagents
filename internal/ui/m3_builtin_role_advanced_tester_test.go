package ui

import (
	"reflect"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestP51BuiltinAdvancedReadOnlyTester1584 在 1584×1067 用真实 Tester 分别打开 analyst/reviewer 的
// “编辑内置角色”：断言只读高级标题、Schema 中文标签、Approval never 固定说明、owns 顿号连接/单值、
// 职责说明均可见，启用状态与只读 Sandbox 仍在，且不存在任何可编辑高级控件（标签/placeholder 均无）。
// 随后实际停用并保存，命令仍精确 6 字段且 fake 摘要保留 advanced 真值。
func TestP51BuiltinAdvancedReadOnlyTester1584(t *testing.T) {
	cases := []struct {
		id          string
		schema      string
		schemaLabel string
		owns        []string
	}{
		{
			id: "analyst", schema: "none", schemaLabel: "无（none）",
			owns: []string{"outbox/spec.md", "outbox/plan.json", "outbox/questions.json", "outbox/verdict.json"},
		},
		{
			id: "reviewer", schema: "review", schemaLabel: "审阅结论（review）",
			owns: []string{"outbox/review.json"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			eng := newM3BuiltinRoleEditFake(p47SingleBuiltinProjection(true, tc.id))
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
			p46TesterClickScrolling(t, tt, bump, "编辑角色")
			e := c.View().RoleEdit
			if e == nil || !e.BuiltinTemplate || e.Custom || e.Create || e.RoleID != tc.id ||
				e.Approval != "never" || e.Schema != tc.schema || !reflect.DeepEqual(e.Owns, tc.owns) ||
				e.OwnsText != strings.Join(tc.owns, "\n") || e.Dirty {
				t.Fatalf("Tester 点击编辑角色后 BuiltinTemplate 只读高级草稿不符：%+v", e)
			}
			texts := strings.Join(tt.Texts(), "\n")
			wants := []string{
				"编辑内置角色",
				"高级字段（只读）",
				"Schema（只读）：" + tc.schemaLabel,
				"Approval（只读）：never（固定，不可编辑；ask 当前会被启动预检拒绝）",
				"owns（只读）：" + strings.Join(tc.owns, "、"),
				"内置角色的 schema/approval/owns 由职责固定，只读展示，不在此表单编辑；保存保留原值。",
				"启用状态",
				"内置角色沙箱由职责固定，不可在此修改",
			}
			for _, want := range wants {
				if !strings.Contains(texts, want) {
					t.Fatalf("1584 内置只读表单缺少 %q；texts=%s", want, texts)
				}
			}
			for _, forbidden := range []string{"输出 Schema", "审批策略", "产出白名单（owns）"} {
				if _, ok := tt.Find(forbidden); ok {
					t.Fatalf("内置只读表单不应存在可编辑高级控件标签 %q；texts=%s", forbidden, texts)
				}
				if strings.Contains(texts, forbidden) {
					t.Fatalf("内置只读表单文本不应包含可编辑高级控件标签 %q；texts=%s", forbidden, texts)
				}
			}
			if _, ok := tt.Find(p49OwnsPlaceholder); ok {
				t.Fatalf("内置只读表单不应存在 owns 可编辑 TextArea placeholder；texts=%s", texts)
			}
			if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
				t.Fatalf("仅打开/查看内置只读高级字段不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
			}

			// 实际经真实 Tester 停用并保存：仍只发 6 字段，摘要 advanced 真值保留。
			p46TesterPick(t, tt, bump, "启用（新会话可选）", "停用（新会话不可选）")
			if e = c.View().RoleEdit; e == nil || e.Enabled || e.Schema != tc.schema || e.Approval != "never" ||
				!reflect.DeepEqual(e.Owns, tc.owns) {
				t.Fatalf("Tester 停用后内置草稿应仅改 enabled 并保留高级真值：%+v", e)
			}
			wantScope, wantName, wantPrompt := e.Scope, e.Name, e.Prompt
			p46TesterClickScrolling(t, tt, bump, "保存修改")
			if len(eng.cmds) != 1 || len(eng.submitAttempts) != 1 ||
				eng.cmds[0].Kind != "update-builtin-role-template" {
				t.Fatalf("内置只读 Tester 保存应恰发一条 update-builtin-role-template：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
			}
			fields := eng.cmds[0].Fields
			wantFields := p47TemplateFields(tc.id, wantName, wantPrompt, "false", wantScope, p7UIWorkspace)
			if !reflect.DeepEqual(fields, wantFields) || len(fields) != 6 {
				t.Fatalf("内置只读 Tester 保存命令应为精确 6 字段：got=%+v want=%+v", fields, wantFields)
			}
			for _, forbidden := range []string{"schema", "owns", "approval"} {
				if _, ok := fields[forbidden]; ok {
					t.Fatalf("内置只读 Tester 保存命令不得携带 %s：%+v", forbidden, fields)
				}
			}
			v := c.View()
			if v.RoleEdit != nil {
				t.Fatalf("内置只读 Tester 保存成功后应关闭表单：%+v", v.RoleEdit)
			}
			rt := p46UIFindRole(t, v.RoleTemplates, tc.id)
			if rt.Enabled || rt.Approval != "never" || rt.Schema != tc.schema ||
				!reflect.DeepEqual(rt.Owns, tc.owns) || rt.CustomEditable || !rt.MembersEditable {
				t.Fatalf("内置只读 Tester 保存后摘要应保留 advanced 真值：%+v", rt)
			}
		})
	}
}

// TestP51BuiltinAdvancedReadOnlyDefaultsTester 验证摘要三字段缺失时，内置只读表单仍正常渲染归一值：
// Schema 无（none）、Approval never（固定/不可编辑）、owns 无（空），不崩溃且不发命令。
func TestP51BuiltinAdvancedReadOnlyDefaultsTester(t *testing.T) {
	proj := p47SingleBuiltinProjection(true, "reviewer")
	for i := range proj.RoleTemplates {
		proj.RoleTemplates[i].Approval = ""
		proj.RoleTemplates[i].Schema = ""
		proj.RoleTemplates[i].Owns = nil
	}
	eng := newM3BuiltinRoleEditFake(proj)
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
	p46TesterClickScrolling(t, tt, bump, "编辑角色")
	e := c.View().RoleEdit
	if e == nil || e.Approval != "never" || e.Schema != "none" || len(e.Owns) != 0 || e.OwnsText != "" {
		t.Fatalf("缺省高级摘要应归一 never/none/空：%+v", e)
	}
	texts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"高级字段（只读）",
		"Schema（只读）：无（none）",
		"Approval（只读）：never（固定，不可编辑；ask 当前会被启动预检拒绝）",
		"owns（只读）：无（空）",
		"内置角色的 schema/approval/owns 由职责固定，只读展示，不在此表单编辑；保存保留原值。",
	} {
		if !strings.Contains(texts, want) {
			t.Fatalf("缺省高级摘要只读表单缺少 %q；texts=%s", want, texts)
		}
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("缺省高级摘要仅展示不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
}

// TestP51BuiltinAdvancedReadOnlyTester1024LongOwns 验证只读高级文本最长分析师（4 项 owns）加入后，
// 1024×768 窄窗仍能用双向滚动 helper 到达启用控件并保存 6 字段，且摘要高级真值保留。
func TestP51BuiltinAdvancedReadOnlyTester1024LongOwns(t *testing.T) {
	eng := newM3BuiltinRoleEditFake(p47SingleBuiltinProjection(true, "analyst"))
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
	if e == nil || !e.BuiltinTemplate || e.RoleID != "analyst" || len(e.Owns) != 4 || e.Schema != "none" ||
		e.Approval != "never" {
		t.Fatalf("1024×768 打开 analyst 内置只读表单草稿不符：%+v", e)
	}
	texts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"高级字段（只读）",
		"Schema（只读）：无（none）",
		"owns（只读）：outbox/spec.md、outbox/plan.json、outbox/questions.json、outbox/verdict.json",
	} {
		if !strings.Contains(texts, want) {
			t.Fatalf("1024×768 内置只读表单缺少 %q；texts=%s", want, texts)
		}
	}
	p46TesterPick(t, tt, bump, "启用（新会话可选）", "停用（新会话不可选）")
	p46TesterClickScrolling(t, tt, bump, "保存修改")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-builtin-role-template" ||
		len(eng.cmds[0].Fields) != 6 || eng.cmds[0].Fields["enabled"] != "false" {
		t.Fatalf("1024×768 内置只读长文本保存命令应为精确 6 字段且 enabled=false：%+v", eng.cmds)
	}
	if rt := p46UIFindRole(t, c.View().RoleTemplates, "analyst"); rt.Enabled || rt.Approval != "never" ||
		rt.Schema != "none" || len(rt.Owns) != 4 {
		t.Fatalf("1024×768 保存后 analyst 应停用且保留 advanced 真值：%+v", rt)
	}
}
