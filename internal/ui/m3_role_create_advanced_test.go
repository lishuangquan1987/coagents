package ui

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// TestP50CreateRoleAdvancedDefaultsSettersAndSave 覆盖 Create 高级字段：打开默认 Approval=never/
// Schema=none/Owns=[]/OwnsText=""；非法 schema 与 approval setter 保留原值+Notice+零命令；合法
// schema verdict + owns 换行/逗号（raw 原样保留）保存精确 9 字段（不含 enabled/approval），
// fake 摘要更新 Approval never/Schema verdict/Owns 两项，RoleOptions 出现新角色。
func TestP50CreateRoleAdvancedDefaultsSettersAndSave(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: m3RoleCreateProjection(true)}}
	c := NewM3Controller(eng)
	if err := c.OpenNewRoleEditor(); err != nil {
		t.Fatalf("OpenNewRoleEditor: %v", err)
	}
	e := c.View().RoleEdit
	if e == nil || !e.Create || e.Approval != "never" || e.Schema != "none" ||
		len(e.Owns) != 0 || e.OwnsText != "" || e.Dirty {
		t.Fatalf("Create 初始高级默认不符：%+v", e)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("仅打开 Create 不得发命令：%+v", eng.cmds)
	}

	for _, bad := range []string{"", "REVIEW", " review", "review ", "unknown"} {
		err := c.SetRoleDraftField("schema", bad)
		if err == nil || !strings.Contains(err.Error(), "Schema") || !strings.Contains(err.Error(), "非法") ||
			!strings.Contains(err.Error(), "none|review|verdict|questions|plan") {
			t.Fatalf("Create schema=%q 应拒绝并说明允许值：%v", bad, err)
		}
		got := c.View().RoleEdit
		if got == nil || got.Schema != "none" || got.Approval != "never" || len(got.Owns) != 0 || got.Dirty {
			t.Fatalf("Create 非法 schema=%q 必须保留原值且不置 Dirty：%+v", bad, got)
		}
		if notice := c.View().Notice; !strings.Contains(notice, "Schema") || !strings.Contains(notice, "非法") {
			t.Fatalf("Create 非法 schema=%q 应记录 Notice：%q", bad, notice)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("Create 非法 schema=%q 不得发命令：%+v", bad, eng.cmds)
		}
	}
	for _, bad := range []string{"never", "ask"} {
		err := c.SetRoleDraftField("approval", bad)
		if err == nil || !strings.Contains(err.Error(), "只读") || !strings.Contains(err.Error(), "不可编辑") {
			t.Fatalf("Create approval=%q 应只读拒绝：%v", bad, err)
		}
		got := c.View().RoleEdit
		if got == nil || got.Approval != "never" || got.Schema != "none" || len(got.Owns) != 0 || got.Dirty {
			t.Fatalf("Create approval=%q 被拒必须保留 never 且不置 Dirty：%+v", bad, got)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("Create approval 被拒不得发命令：%+v", eng.cmds)
		}
	}

	if err := c.SetRoleDraftField("schema", "verdict"); err != nil {
		t.Fatalf("Create 合法 schema=verdict: %v", err)
	}
	const rawOwns = " outbox/report.md,\n outbox/verdict.json , "
	if err := c.SetRoleDraftField("owns", rawOwns); err != nil {
		t.Fatalf("Create 合法 owns: %v", err)
	}
	e = c.View().RoleEdit
	wantOwns := []string{"outbox/report.md", "outbox/verdict.json"}
	if e == nil || e.Schema != "verdict" || e.Approval != "never" ||
		!reflect.DeepEqual(e.Owns, wantOwns) || e.OwnsText != rawOwns || !e.Dirty {
		t.Fatalf("Create 合法 schema/owns setter 后草稿不符：%+v", e)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("Create 本地高级输入不得发命令：%+v", eng.cmds)
	}
	// 已有高级值后非法 setter 仍保留 verdict/two 与 raw OwnsText。
	if err := c.SetRoleDraftField("schema", "nope"); err == nil || !strings.Contains(err.Error(), "非法") {
		t.Fatalf("Create 已有 verdict 后非法 schema 应拒绝：%v", err)
	}
	if got := c.View().RoleEdit; got == nil || got.Schema != "verdict" ||
		!reflect.DeepEqual(got.Owns, wantOwns) || got.OwnsText != rawOwns {
		t.Fatalf("Create 非法 schema 必须保留已填高级字段：%+v", got)
	}
	if err := c.SetRoleDraftField("approval", "never"); err == nil || !strings.Contains(err.Error(), "只读") {
		t.Fatalf("Create 已填高级字段后 approval 仍应拒绝：%v", err)
	}
	if got := c.View().RoleEdit; got == nil || got.Approval != "never" ||
		got.Schema != "verdict" || !reflect.DeepEqual(got.Owns, wantOwns) || got.OwnsText != rawOwns {
		t.Fatalf("Create approval 被拒必须保留已填高级字段：%+v", got)
	}

	for field, value := range map[string]string{
		"role": "security", "name": "安全审阅", "prompt": "你是安全审阅者。",
	} {
		if err := c.SetRoleDraftField(field, value); err != nil {
			t.Fatalf("SetRoleDraftField(%s): %v", field, err)
		}
	}
	if err := c.SetRoleMemberField(0, "localId", "lead"); err != nil {
		t.Fatalf("SetRoleMemberField(localId): %v", err)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("SaveRoleDraft advanced create: %v", err)
	}
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "save-role-template" {
		t.Fatalf("Create 高级保存应恰发一条 save-role-template：%+v", eng.cmds)
	}
	cmd := eng.cmds[0]
	wantFields := map[string]string{
		"role": "security", "workspace": p7UIWorkspace, "scope": "user", "name": "安全审阅",
		"prompt": "你是安全审阅者。", "sandbox": "read-only",
		"members": `[{"localId":"lead","agent":"dsh-a","model":""}]`,
		"schema":  "verdict", "owns": `["outbox/report.md","outbox/verdict.json"]`,
	}
	if cmd.SessionID != "" || cmd.Model != "" || cmd.DriverID != "" || cmd.Text != "" ||
		!reflect.DeepEqual(cmd.Fields, wantFields) || len(cmd.Fields) != 9 {
		t.Fatalf("Create 高级 save-role-template 命令契约不符（应恰 9 字段）：%+v", cmd)
	}
	if _, ok := cmd.Fields["enabled"]; ok {
		t.Fatalf("Create 命令不得携带 enabled：%+v", cmd.Fields)
	}
	if _, ok := cmd.Fields["approval"]; ok {
		t.Fatalf("Create 命令不得携带 approval：%+v", cmd.Fields)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("Create 高级保存成功后应清空草稿：%+v", v.RoleEdit)
	}
	rt := p46UIFindRole(t, v.RoleTemplates, "security")
	if !rt.Enabled || !rt.CustomEditable || rt.MembersEditable || rt.Name != "安全审阅" ||
		rt.Prompt != "你是安全审阅者。" || rt.Sandbox != "read-only" || rt.Source != "user" ||
		rt.Approval != "never" || rt.Schema != "verdict" || !reflect.DeepEqual(rt.Owns, wantOwns) || !rt.Modified {
		t.Fatalf("Create 高级保存后 fake 摘要不符：%+v", rt)
	}
	if !p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("Create 高级保存后 RoleOptions 应含 security：%v", v.RoleOptions)
	}
}

// TestP50CreateAdvancedFailureRetainsDraftAndEmptyOwns 覆盖创建失败保留含高级字段的完整草稿
// （Schema/Owns/OwnsText/Approval 保留、Notice、零成功命令）并可重试；另验证空 owns 输入与
// 完全不触碰高级字段时仍发 9 字段且 schema=none/owns=[]。
func TestP50CreateAdvancedFailureRetainsDraftAndEmptyOwns(t *testing.T) {
	t.Run("failure retains advanced draft then retry", func(t *testing.T) {
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: m3RoleCreateProjection(true)}}
		c := NewM3Controller(eng)
		if err := c.OpenNewRoleEditor(); err != nil {
			t.Fatalf("OpenNewRoleEditor: %v", err)
		}
		for field, value := range map[string]string{
			"role": "security", "name": "失败保留高级新建", "prompt": "失败保留高级新建提示词。",
		} {
			if err := c.SetRoleDraftField(field, value); err != nil {
				t.Fatalf("SetRoleDraftField(%s): %v", field, err)
			}
		}
		if err := c.SetRoleMemberField(0, "localId", "lead"); err != nil {
			t.Fatalf("SetRoleMemberField(localId): %v", err)
		}
		if err := c.SetRoleDraftField("schema", "questions"); err != nil {
			t.Fatalf("SetRoleDraftField(schema): %v", err)
		}
		const rawOwns = "outbox/report.md, outbox/spec.md,"
		if err := c.SetRoleDraftField("owns", rawOwns); err != nil {
			t.Fatalf("SetRoleDraftField(owns): %v", err)
		}
		sentinel := errors.New("P50 创建后端拒绝")
		eng.fail = sentinel
		if err := c.SaveRoleDraft(); err == nil {
			t.Fatal("创建失败应返回错误")
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("失败尝试不得留下成功命令：%+v", eng.cmds)
		}
		v := c.View()
		eFailed := v.RoleEdit
		wantOwns := []string{"outbox/report.md", "outbox/spec.md"}
		if eFailed == nil || !eFailed.Create || eFailed.Enabled || eFailed.Name != "失败保留高级新建" ||
			eFailed.Schema != "questions" || eFailed.Approval != "never" ||
			!reflect.DeepEqual(eFailed.Owns, wantOwns) || eFailed.OwnsText != rawOwns {
			t.Fatalf("创建失败必须保留含高级字段/raw OwnsText 的完整草稿：%+v", eFailed)
		}
		if !strings.Contains(v.Notice, sentinel.Error()) {
			t.Fatalf("创建失败应展示真实 Notice：%q", v.Notice)
		}
		eng.fail = nil
		if err := c.SaveRoleDraft(); err != nil {
			t.Fatalf("故障解除后重试创建应成功：%v", err)
		}
		if len(eng.cmds) != 1 || eng.cmds[0].Kind != "save-role-template" ||
			len(eng.cmds[0].Fields) != 9 || eng.cmds[0].Fields["schema"] != "questions" ||
			eng.cmds[0].Fields["owns"] != `["outbox/report.md","outbox/spec.md"]` {
			t.Fatalf("失败重试成功命令契约不符：%+v", eng.cmds)
		}
		if c.View().RoleEdit != nil {
			t.Fatalf("重试成功后应清空创建草稿：%+v", c.View().RoleEdit)
		}
		rt := p46UIFindRole(t, c.View().RoleTemplates, "security")
		if rt.Approval != "never" || rt.Schema != "questions" ||
			!reflect.DeepEqual(rt.Owns, wantOwns) || !rt.CustomEditable || !rt.Enabled {
			t.Fatalf("失败重试成功后 fake 摘要不符：%+v", rt)
		}
	})

	t.Run("empty owns input sends empty JSON", func(t *testing.T) {
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: m3RoleCreateProjection(true)}}
		c := NewM3Controller(eng)
		if err := c.OpenNewRoleEditor(); err != nil {
			t.Fatalf("OpenNewRoleEditor: %v", err)
		}
		for field, value := range map[string]string{
			"role": "emptyowns", "name": "空白名单角色", "prompt": "空白名单提示词。",
		} {
			if err := c.SetRoleDraftField(field, value); err != nil {
				t.Fatalf("SetRoleDraftField(%s): %v", field, err)
			}
		}
		if err := c.SetRoleMemberField(0, "localId", "lead"); err != nil {
			t.Fatalf("SetRoleMemberField(localId): %v", err)
		}
		const emptyRaw = " \n , \n "
		if err := c.SetRoleDraftField("owns", emptyRaw); err != nil {
			t.Fatalf("SetRoleDraftField(empty owns): %v", err)
		}
		if e := c.View().RoleEdit; e == nil || len(e.Owns) != 0 || e.OwnsText != emptyRaw || e.Schema != "none" || e.Approval != "never" {
			t.Fatalf("Create 空 owns 输入应清空 Owns 且保留 raw OwnsText：%+v", e)
		}
		if err := c.SaveRoleDraft(); err != nil {
			t.Fatalf("空 owns 创建保存: %v", err)
		}
		if len(eng.cmds) != 1 || len(eng.cmds[0].Fields) != 9 ||
			eng.cmds[0].Fields["schema"] != "none" || eng.cmds[0].Fields["owns"] != "[]" {
			t.Fatalf("空 owns/默认 schema 创建命令应 9 字段且 owns=[]/schema=none：%+v", eng.cmds)
		}
		rt := p46UIFindRole(t, c.View().RoleTemplates, "emptyowns")
		if rt.Approval != "never" || rt.Schema != "none" || len(rt.Owns) != 0 {
			t.Fatalf("空 owns 创建后 fake 摘要不符：%+v", rt)
		}
	})

	t.Run("untouched advanced fields default none and empty", func(t *testing.T) {
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: m3RoleCreateProjection(true)}}
		c := NewM3Controller(eng)
		if err := c.OpenNewRoleEditor(); err != nil {
			t.Fatalf("OpenNewRoleEditor: %v", err)
		}
		for field, value := range map[string]string{
			"role": "oldnew", "name": "旧流程新角色", "prompt": "旧流程新角色提示词。",
		} {
			if err := c.SetRoleDraftField(field, value); err != nil {
				t.Fatalf("SetRoleDraftField(%s): %v", field, err)
			}
		}
		if err := c.SetRoleMemberField(0, "localId", "lead"); err != nil {
			t.Fatalf("SetRoleMemberField(localId): %v", err)
		}
		if err := c.SaveRoleDraft(); err != nil {
			t.Fatalf("旧流程不触碰高级字段创建: %v", err)
		}
		if len(eng.cmds) != 1 || len(eng.cmds[0].Fields) != 9 ||
			eng.cmds[0].Fields["schema"] != "none" || eng.cmds[0].Fields["owns"] != "[]" ||
			eng.cmds[0].Fields["role"] != "oldnew" {
			t.Fatalf("旧流程不触碰高级字段应仍发 9 字段且 schema=none/owns=[]：%+v", eng.cmds)
		}
		rt := p46UIFindRole(t, c.View().RoleTemplates, "oldnew")
		if rt.Approval != "never" || rt.Schema != "none" || len(rt.Owns) != 0 || !rt.Enabled {
			t.Fatalf("旧流程创建后 fake 摘要默认高级值不符：%+v", rt)
		}
	})
}

// TestP51CreateAdvancedDraftResetsAfterCloseOrSwitch 覆盖 Round50 可选建议：Create 设 schema verdict+
// owns raw 后 Close 或切会话清除草稿，再次 Open 必须是全新默认（Approval never/Schema none/Owns=[]/
// OwnsText=""/Dirty=false），不能保留上次高级输入或脏标记，且全程零命令。
func TestP51CreateAdvancedDraftResetsAfterCloseOrSwitch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clear func(t *testing.T, c *M3Controller, eng *m3RoleCreateFake)
	}{
		{
			name: "CloseRoleEditor",
			clear: func(t *testing.T, c *M3Controller, _ *m3RoleCreateFake) {
				c.CloseRoleEditor()
			},
		},
		{
			name: "SelectSession",
			clear: func(t *testing.T, c *M3Controller, _ *m3RoleCreateFake) {
				if err := c.SelectSession("s2"); err != nil {
					t.Fatalf("SelectSession(s2): %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: m3RoleCreateProjection(true)}}
			c := NewM3Controller(eng)
			if err := c.OpenNewRoleEditor(); err != nil {
				t.Fatalf("首次 OpenNewRoleEditor: %v", err)
			}
			if err := c.SetRoleDraftField("role", "temporary"); err != nil {
				t.Fatalf("Set role: %v", err)
			}
			if err := c.SetRoleDraftField("name", "临时高级草稿"); err != nil {
				t.Fatalf("Set name: %v", err)
			}
			if err := c.SetRoleDraftField("schema", "verdict"); err != nil {
				t.Fatalf("Set schema verdict: %v", err)
			}
			const rawOwns = "outbox/report.md, outbox/verdict.json"
			if err := c.SetRoleDraftField("owns", rawOwns); err != nil {
				t.Fatalf("Set owns: %v", err)
			}
			if e := c.View().RoleEdit; e == nil || !e.Create || !e.Dirty || e.Schema != "verdict" ||
				len(e.Owns) != 2 || e.OwnsText != rawOwns || e.Name != "临时高级草稿" {
				t.Fatalf("清除前 Create 高级草稿状态不符：%+v", e)
			}
			if len(eng.cmds) != 0 {
				t.Fatalf("仅设置 Create 本地高级草稿不得发命令：cmds=%+v", eng.cmds)
			}
			tc.clear(t, c, eng)
			if e := c.View().RoleEdit; e != nil {
				t.Fatalf("%s 后旧 Create 草稿应清除：%+v", tc.name, e)
			}
			if err := c.OpenNewRoleEditor(); err != nil {
				t.Fatalf("%s 后重新 OpenNewRoleEditor: %v", tc.name, err)
			}
			e := c.View().RoleEdit
			if e == nil || !e.Create || e.Approval != "never" || e.Schema != "none" ||
				len(e.Owns) != 0 || e.OwnsText != "" || e.Dirty || e.RoleID != "" || e.Name != "" || e.Prompt != "" {
				t.Fatalf("%s 后重新打开 Create 应为 fresh 默认（never/none/[]/\"\"/Dirty=false）：%+v", tc.name, e)
			}
			if len(eng.cmds) != 0 {
				t.Fatalf("%s 后重新打开 Create 仍不得发命令：cmds=%+v", tc.name, eng.cmds)
			}
		})
	}
}
