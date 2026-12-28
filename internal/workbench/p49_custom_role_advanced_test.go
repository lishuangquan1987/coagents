package workbench_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/roles"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

func p49AssertOwns(t *testing.T, stage string, got, want []string) {
	t.Helper()
	if len(want) == 0 {
		if len(got) != 0 {
			t.Fatalf("%s：owns 应为空，实际 %v", stage, got)
		}
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s：owns=%v want=%v", stage, got, want)
	}
}

// TestP49CustomRoleAdvancedFieldsScopesRestart 覆盖 user/workspace：创建自定义角色默认
// approval=never/schema=none/owns=[] → update 显式 schema+owns 并与名称/Prompt/Sandbox/成员同改 →
// 文件解析/重启/Projection 摘要一致；旧 7 字段与旧 8 字段调用（缺省 schema/owns）保持既有高级值；
// 停用中可改高级字段且保持 Disabled；enabled=true 与高级字段同改重新启用；显式 schema=none 与 owns=[]
// 清空；全程 Approval 保持 never、Engine/Fake 零变化。
func TestP49CustomRoleAdvancedFieldsScopesRestart(t *testing.T) {
	for _, scope := range []string{"user", "workspace"} {
		t.Run(scope, func(t *testing.T) {
			env := p45NewEnv(t)
			ws := env.f.repo
			initialMembers := `[{"localId":"lead","agent":"inst-a","model":"m-b"}]`
			if err := p45Submit(t, env.b, p45Fields("audit", "默认高级审计", "默认高级提示词。", "read-only", scope, ws,
				initialMembers)); err != nil {
				t.Fatalf("创建自定义 audit: %v", err)
			}
			loaded0, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(默认创建): %v", err)
			}
			if loaded0.Source != scope || loaded0.Decl.Approval != "never" || loaded0.Decl.Schema != "none" ||
				len(loaded0.Decl.Owns) != 0 || loaded0.Decl.Disabled {
				t.Fatalf("创建默认高级字段不符（应 approval=never/schema=none/owns=[]/enabled）：%+v", loaded0.Decl)
			}
			rt0 := p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if !rt0.Enabled || !rt0.CustomEditable || rt0.Source != scope || rt0.Approval != "never" ||
				rt0.Schema != "none" || len(rt0.Owns) != 0 || rt0.Name != "默认高级审计" {
				t.Fatalf("创建后 Projection 高级摘要不符：%+v", rt0)
			}
			if !p46HasString(ui.NewController(env.b).View().RoleOptions, "audit") {
				t.Fatal("创建后的启用 audit 应进入 RoleOptions")
			}
			engineBefore := env.f.eng.Projection()
			fakeBefore := env.fake.requestCount()

			// 显式 schema/owns 与其它字段/成员一起更新。
			ownsTwo := []string{"outbox/report.md", "outbox/verdict.json"}
			ownsTwoJSON := `["outbox/report.md","outbox/verdict.json"]`
			members2 := `[{"localId":"lead","agent":"inst-b","model":"m-c"},{"localId":"verifier","agent":"inst-a","model":""}]`
			updateFields := p45Fields("audit", "高级审计角色", "带 verdict schema 的提示词。", "workspace-write", scope, ws, members2)
			updateFields["schema"] = "verdict"
			updateFields["owns"] = ownsTwoJSON
			if err := p46Update(t, env.b, updateFields); err != nil {
				t.Fatalf("update 显式 schema/owns 应成功: %v", err)
			}
			loaded, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(advanced audit): %v", err)
			}
			wantMembers2 := []agent.MemberDecl{
				{ID: "lead", Agent: "inst-b", Model: "m-c"},
				{ID: "verifier", Agent: "inst-a", Model: ""},
			}
			if loaded.Source != scope || !loaded.Modified || loaded.Decl.Disabled ||
				loaded.Decl.Name != "高级审计角色" || loaded.Decl.Prompt != "带 verdict schema 的提示词。" ||
				loaded.Decl.Sandbox != "workspace-write" || loaded.Decl.Approval != "never" ||
				loaded.Decl.Schema != "verdict" || !reflect.DeepEqual(loaded.Decl.Members, wantMembers2) {
				t.Fatalf("update 后 audit 落盘字段不符：%+v", loaded.Decl)
			}
			p49AssertOwns(t, "update 后落盘", loaded.Decl.Owns, ownsTwo)
			rt := p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if !rt.Enabled || !rt.CustomEditable || rt.MembersEditable || rt.Source != scope ||
				rt.Name != "高级审计角色" || rt.Prompt != "带 verdict schema 的提示词。" ||
				rt.Sandbox != "workspace-write" || rt.Approval != "never" || rt.Schema != "verdict" {
				t.Fatalf("update 后 Projection 高级摘要不符：%+v", rt)
			}
			p49AssertOwns(t, "update 后 Projection", rt.Owns, ownsTwo)
			p45AssertRoleMembers(t, rt.Members, []ui.RoleMemberSummary{
				{LocalID: "lead", MemberID: "audit.lead", AgentID: "inst-b", Model: "m-c", ModelMode: "pick"},
				{LocalID: "verifier", MemberID: "audit.verifier", AgentID: "inst-a", Model: "", ModelMode: "follow"},
			})
			// Projection 返回的 Owns 必须是深拷贝：修改调用方拿到的切片不得污染缓存或后续 Projection/View。
			mutProj := env.b.Projection()
			for i := range mutProj.RoleTemplates {
				if mutProj.RoleTemplates[i].ID == "audit" && len(mutProj.RoleTemplates[i].Owns) > 0 {
					mutProj.RoleTemplates[i].Owns[0] = "outbox/mutated-projection.md"
				}
			}
			rtAfterMut := p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			p49AssertOwns(t, "修改 Projection 返回值后重新读取", rtAfterMut.Owns, ownsTwo)
			mutView := ui.NewController(env.b).View()
			for i := range mutView.RoleTemplates {
				if mutView.RoleTemplates[i].ID == "audit" && len(mutView.RoleTemplates[i].Owns) > 0 {
					mutView.RoleTemplates[i].Owns[0] = "outbox/mutated-view.md"
				}
			}
			rtAfterViewMut := p45FindRole(t, ui.NewController(env.b).View().RoleTemplates, "audit")
			p49AssertOwns(t, "修改 M1 View 返回值后重新读取", rtAfterViewMut.Owns, ownsTwo)
			b1 := p46NewRestartBackend(t, env)
			rtRestart := p45FindRole(t, b1.Projection().RoleTemplates, "audit")
			if !rtRestart.Enabled || !rtRestart.CustomEditable || rtRestart.Source != scope ||
				rtRestart.Approval != "never" || rtRestart.Schema != "verdict" || rtRestart.Name != "高级审计角色" ||
				rtRestart.Prompt != "带 verdict schema 的提示词。" || rtRestart.Sandbox != "workspace-write" {
				t.Fatalf("重启后 Projection 高级摘要不符：%+v", rtRestart)
			}
			p49AssertOwns(t, "重启后 Projection", rtRestart.Owns, ownsTwo)
			if !p46HasString(ui.NewController(b1).View().RoleOptions, "audit") {
				t.Fatal("重启后启用的 audit 应仍在 RoleOptions")
			}

			// 旧 7 字段调用（无 enabled/schema/owns）：高级字段必须保持 verdict/two，Approval 仍 never。
			old7 := p45Fields("audit", "旧七字段改名", "旧七字段保留高级提示词。", "read-only", scope, ws, initialMembers)
			if err := p46Update(t, env.b, old7); err != nil {
				t.Fatalf("旧 7 字段 update 应成功: %v", err)
			}
			loadedOld7, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(old7): %v", err)
			}
			if loadedOld7.Decl.Disabled || loadedOld7.Decl.Name != "旧七字段改名" ||
				loadedOld7.Decl.Prompt != "旧七字段保留高级提示词。" || loadedOld7.Decl.Sandbox != "read-only" ||
				loadedOld7.Decl.Approval != "never" || loadedOld7.Decl.Schema != "verdict" {
				t.Fatalf("旧 7 字段调用丢失高级字段或 Approval：%+v", loadedOld7.Decl)
			}
			p49AssertOwns(t, "旧 7 字段后落盘", loadedOld7.Decl.Owns, ownsTwo)
			rt = p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if !rt.Enabled || rt.Approval != "never" || rt.Schema != "verdict" || rt.Name != "旧七字段改名" {
				t.Fatalf("旧 7 字段后摘要不符：%+v", rt)
			}
			p49AssertOwns(t, "旧 7 字段后 Projection", rt.Owns, ownsTwo)

			// 旧 8 字段调用（仅加 enabled=false）：高级字段保持，Disable 生效。
			old8 := p45Fields("audit", "旧八字段停用", "旧八字段保留高级提示词。", "workspace-write", scope, ws, initialMembers)
			old8["enabled"] = "false"
			if err := p46Update(t, env.b, old8); err != nil {
				t.Fatalf("旧 8 字段 update（enabled=false）应成功: %v", err)
			}
			loadedOld8, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(old8): %v", err)
			}
			if !loadedOld8.Decl.Disabled || loadedOld8.Decl.Approval != "never" || loadedOld8.Decl.Schema != "verdict" ||
				loadedOld8.Decl.Name != "旧八字段停用" || loadedOld8.Decl.Prompt != "旧八字段保留高级提示词。" ||
				loadedOld8.Decl.Sandbox != "workspace-write" {
				t.Fatalf("旧 8 字段调用丢失高级字段或未停用：%+v", loadedOld8.Decl)
			}
			p49AssertOwns(t, "旧 8 字段后落盘", loadedOld8.Decl.Owns, ownsTwo)
			rt = p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if rt.Enabled || !rt.CustomEditable || rt.Approval != "never" || rt.Schema != "verdict" || rt.Name != "旧八字段停用" {
				t.Fatalf("旧 8 字段后摘要不符：%+v", rt)
			}
			p49AssertOwns(t, "旧 8 字段后 Projection", rt.Owns, ownsTwo)
			if p46HasString(ui.NewController(env.b).View().RoleOptions, "audit") {
				t.Fatal("旧 8 字段 enabled=false 后 audit 应移出 RoleOptions")
			}

			// 停用中改高级字段（schema plan + owns 两项），不传 enabled：内容/高级更新且保持停用。
			disabledAdv := p45Fields("audit", "停用中改高级", "停用中改高级提示词。", "read-only", scope, ws, initialMembers)
			disabledAdv["schema"] = "plan"
			disabledAdv["owns"] = ownsTwoJSON
			if err := p46Update(t, env.b, disabledAdv); err != nil {
				t.Fatalf("停用中改高级字段应成功: %v", err)
			}
			loadedDisabled, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(disabled advanced): %v", err)
			}
			if !loadedDisabled.Decl.Disabled || loadedDisabled.Decl.Schema != "plan" ||
				loadedDisabled.Decl.Approval != "never" || loadedDisabled.Decl.Name != "停用中改高级" ||
				loadedDisabled.Decl.Prompt != "停用中改高级提示词。" || loadedDisabled.Decl.Sandbox != "read-only" {
				t.Fatalf("停用中改高级字段后落盘不符：%+v", loadedDisabled.Decl)
			}
			p49AssertOwns(t, "停用中改高级后落盘", loadedDisabled.Decl.Owns, ownsTwo)
			rt = p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if rt.Enabled || !rt.CustomEditable || rt.Approval != "never" || rt.Schema != "plan" || rt.Name != "停用中改高级" {
				t.Fatalf("停用中改高级后摘要不符：%+v", rt)
			}
			p49AssertOwns(t, "停用中改高级后 Projection", rt.Owns, ownsTwo)
			if p46HasString(ui.NewController(env.b).View().RoleOptions, "audit") {
				t.Fatal("停用中改高级后 audit 仍不得进入 RoleOptions")
			}

			// enabled=true 与高级字段同改：重新启用并切 schema review / owns 单路径。
			ownsOne := []string{"outbox/verdict.json"}
			enableAdv := p45Fields("audit", "启用并改高级", "启用并改高级提示词。", "workspace-write", scope, ws, members2)
			enableAdv["enabled"] = "true"
			enableAdv["schema"] = "review"
			enableAdv["owns"] = `["outbox/verdict.json"]`
			if err := p46Update(t, env.b, enableAdv); err != nil {
				t.Fatalf("enabled=true 与高级字段同改应成功: %v", err)
			}
			loadedEnabled, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(enabled advanced): %v", err)
			}
			if loadedEnabled.Decl.Disabled || loadedEnabled.Decl.Schema != "review" ||
				loadedEnabled.Decl.Approval != "never" || loadedEnabled.Decl.Name != "启用并改高级" ||
				loadedEnabled.Decl.Prompt != "启用并改高级提示词。" || loadedEnabled.Decl.Sandbox != "workspace-write" ||
				!reflect.DeepEqual(loadedEnabled.Decl.Members, wantMembers2) {
				t.Fatalf("enabled+高级同改后落盘不符：%+v", loadedEnabled.Decl)
			}
			p49AssertOwns(t, "enabled+高级同改后落盘", loadedEnabled.Decl.Owns, ownsOne)
			rt = p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if !rt.Enabled || !rt.CustomEditable || rt.Approval != "never" || rt.Schema != "review" || rt.Name != "启用并改高级" {
				t.Fatalf("enabled+高级同改后摘要不符：%+v", rt)
			}
			p49AssertOwns(t, "enabled+高级同改后 Projection", rt.Owns, ownsOne)
			if !p46HasString(ui.NewController(env.b).View().RoleOptions, "audit") {
				t.Fatal("enabled=true+高级同改后 audit 应重回 RoleOptions")
			}

			// 显式 schema=none 与 owns=[] 清空。
			clearFields := p45Fields("audit", "清空高级字段", "清空高级字段提示词。", "read-only", scope, ws, initialMembers)
			clearFields["schema"] = "none"
			clearFields["owns"] = "[]"
			if err := p46Update(t, env.b, clearFields); err != nil {
				t.Fatalf("清空 schema/owns 应成功: %v", err)
			}
			loadedClear, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(cleared advanced): %v", err)
			}
			if loadedClear.Decl.Disabled || loadedClear.Decl.Schema != "none" ||
				loadedClear.Decl.Approval != "never" || loadedClear.Decl.Name != "清空高级字段" ||
				loadedClear.Decl.Prompt != "清空高级字段提示词。" || loadedClear.Decl.Sandbox != "read-only" {
				t.Fatalf("清空高级字段后落盘不符：%+v", loadedClear.Decl)
			}
			p49AssertOwns(t, "清空后落盘", loadedClear.Decl.Owns, nil)
			rt = p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if !rt.Enabled || !rt.CustomEditable || rt.Approval != "never" || rt.Schema != "none" || rt.Name != "清空高级字段" {
				t.Fatalf("清空高级字段后摘要不符：%+v", rt)
			}
			p49AssertOwns(t, "清空后 Projection", rt.Owns, nil)
			if !p46HasString(ui.NewController(env.b).View().RoleOptions, "audit") {
				t.Fatal("清空高级字段后 audit 应仍在 RoleOptions")
			}
			b2 := p46NewRestartBackend(t, env)
			rtClearRestart := p45FindRole(t, b2.Projection().RoleTemplates, "audit")
			if !rtClearRestart.Enabled || !rtClearRestart.CustomEditable || rtClearRestart.Source != scope ||
				rtClearRestart.Approval != "never" || rtClearRestart.Schema != "none" ||
				rtClearRestart.Name != "清空高级字段" || rtClearRestart.Prompt != "清空高级字段提示词。" ||
				rtClearRestart.Sandbox != "read-only" {
				t.Fatalf("清空后重启摘要不符：%+v", rtClearRestart)
			}
			p49AssertOwns(t, "清空后重启 Projection", rtClearRestart.Owns, nil)
			loadedClearRestart, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("重启 roles.Load(cleared): %v", err)
			}
			if loadedClearRestart.Decl.Schema != "none" || loadedClearRestart.Decl.Approval != "never" ||
				len(loadedClearRestart.Decl.Owns) != 0 {
				t.Fatalf("清空后重启 roles.Load 不符：%+v", loadedClearRestart.Decl)
			}
			if got := env.f.eng.Projection(); !reflect.DeepEqual(engineBefore, got) {
				t.Fatalf("自定义高级字段编辑不得改 Engine/冻结状态：\nbefore=%+v\nafter=%+v", engineBefore, got)
			}
			if got := env.fake.requestCount(); got != fakeBefore {
				t.Fatalf("自定义高级字段编辑不得调用 Fake：before=%d after=%d", fakeBefore, got)
			}
		})
	}
}

// TestP49CustomRoleAdvancedFixturePreservesApprovalAndDescription 使用带 Description/Approval/Schema/Owns
// 的已有自定义模板（user/workspace），验证显式高级更新与旧 7 字段调用都保留 Description/Approval，
// 重启后文件与摘要仍一致。
func TestP49CustomRoleAdvancedFixturePreservesApprovalAndDescription(t *testing.T) {
	for _, scope := range []string{"user", "workspace"} {
		t.Run(scope, func(t *testing.T) {
			env := p45NewEnv(t)
			ws := env.f.repo
			auditPath := p46WriteRoleAtScope(t, env.globalDir, ws, scope, "audit", p46AdvancedAuditTOML)
			beforeBytes := mustReadTestFile(t, auditPath)
			initial := p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if !initial.Enabled || !initial.CustomEditable || initial.Source != scope ||
				initial.Approval != "never" || initial.Schema != "review" || initial.Name != "旧审计名" {
				t.Fatalf("夹具前提：高级 fixture 摘要不符：%+v", initial)
			}
			p49AssertOwns(t, "夹具前提 Projection", initial.Owns, []string{"outbox/report.md"})
			initialLoaded, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("夹具前提 roles.Load(audit): %v", err)
			}
			if initialLoaded.Decl.Approval != "never" || initialLoaded.Decl.Schema != "review" ||
				initialLoaded.Decl.Description != "保留：旧描述与 outbox/report.md" {
				t.Fatalf("夹具前提：roles.Load 应保留 Approval/Schema/Description：%+v", initialLoaded.Decl)
			}
			p49AssertOwns(t, "夹具前提 roles.Load", initialLoaded.Decl.Owns, []string{"outbox/report.md"})

			// 显式更新 schema/owns + 内容，Description 与 Approval 必须保留。
			ownsTwo := []string{"outbox/report.md", "outbox/spec.md"}
			fields := p45Fields("audit", "高级审计改名", "高级 fixture 新提示词。", "workspace-write", scope, ws,
				`[{"localId":"lead","agent":"inst-b","model":"m-c"}]`)
			fields["schema"] = "questions"
			fields["owns"] = `["outbox/report.md","outbox/spec.md"]`
			if err := p46Update(t, env.b, fields); err != nil {
				t.Fatalf("高级 fixture update 应成功: %v", err)
			}
			if got := mustReadTestFile(t, auditPath); got == beforeBytes {
				t.Fatal("高级 fixture 更新后目标文件应被改写")
			}
			loaded, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(fixture advanced): %v", err)
			}
			if loaded.Source != scope || loaded.Decl.Disabled || loaded.Decl.ID != "audit" ||
				loaded.Decl.Name != "高级审计改名" || loaded.Decl.Prompt != "高级 fixture 新提示词。" ||
				loaded.Decl.Sandbox != "workspace-write" || loaded.Decl.Approval != "never" ||
				loaded.Decl.Schema != "questions" ||
				loaded.Decl.Description != "保留：旧描述与 outbox/report.md" {
				t.Fatalf("高级 fixture 更新丢失 Approval/Description 或字段不符：%+v", loaded.Decl)
			}
			p49AssertOwns(t, "高级 fixture 更新后落盘", loaded.Decl.Owns, ownsTwo)
			rt := p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if !rt.Enabled || !rt.CustomEditable || rt.Approval != "never" || rt.Schema != "questions" ||
				rt.Name != "高级审计改名" || rt.Prompt != "高级 fixture 新提示词。" || rt.Sandbox != "workspace-write" {
				t.Fatalf("高级 fixture 更新后摘要不符：%+v", rt)
			}
			p49AssertOwns(t, "高级 fixture 更新后 Projection", rt.Owns, ownsTwo)

			// 旧 7 字段调用：缺省 schema/owns 保留 questions/two，Description/Approval 仍不变。
			old7 := p45Fields("audit", "高级 fixture 旧调用", "旧 7 字段保留高级 fixture。", "read-only", scope, ws,
				`[{"localId":"only","agent":"inst-a","model":""}]`)
			if err := p46Update(t, env.b, old7); err != nil {
				t.Fatalf("高级 fixture 旧 7 字段 update 应成功: %v", err)
			}
			loadedOld7, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(fixture old7): %v", err)
			}
			if loadedOld7.Decl.Disabled || loadedOld7.Decl.Name != "高级 fixture 旧调用" ||
				loadedOld7.Decl.Prompt != "旧 7 字段保留高级 fixture。" || loadedOld7.Decl.Sandbox != "read-only" ||
				loadedOld7.Decl.Approval != "never" || loadedOld7.Decl.Schema != "questions" ||
				loadedOld7.Decl.Description != "保留：旧描述与 outbox/report.md" {
				t.Fatalf("高级 fixture 旧 7 字段调用丢失高级字段：%+v", loadedOld7.Decl)
			}
			p49AssertOwns(t, "高级 fixture 旧 7 字段后落盘", loadedOld7.Decl.Owns, ownsTwo)

			b2 := p46NewRestartBackend(t, env)
			rt2 := p45FindRole(t, b2.Projection().RoleTemplates, "audit")
			if !rt2.Enabled || !rt2.CustomEditable || rt2.Source != scope || rt2.Approval != "never" ||
				rt2.Schema != "questions" || rt2.Name != "高级 fixture 旧调用" ||
				rt2.Prompt != "旧 7 字段保留高级 fixture。" || rt2.Sandbox != "read-only" {
				t.Fatalf("高级 fixture 旧 7 字段后重启摘要不符：%+v", rt2)
			}
			p49AssertOwns(t, "高级 fixture 重启 Projection", rt2.Owns, ownsTwo)
			loadedRestart, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("重启 roles.Load(fixture old7): %v", err)
			}
			if loadedRestart.Decl.Approval != "never" || loadedRestart.Decl.Schema != "questions" ||
				loadedRestart.Decl.Description != "保留：旧描述与 outbox/report.md" {
				t.Fatalf("高级 fixture 重启落盘不符：%+v", loadedRestart.Decl)
			}
			p49AssertOwns(t, "高级 fixture 重启落盘", loadedRestart.Decl.Owns, ownsTwo)
		})
	}
}

// TestP49CustomRoleAdvancedInvalidMatrixAndCreateOnly 覆盖 update 显式 schema/owns 的全部非法输入：
// schema 空/大小写/前后空格/未知；owns 非 JSON/null/对象/字符串/尾随垃圾/数字/null 元素/非 outbox/
// 越界/点段/.git/空元素/未闭合/超上限；均报错且包含位置说明与未写入，文件/Projection/Engine/Fake 零变化。
// save 仍拒绝 schema/owns/enabled；update 带 approval（即使 "never"）仍按未知字段拒绝。
func TestP49CustomRoleAdvancedInvalidMatrixAndCreateOnly(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	members := `[{"localId":"lead","agent":"inst-a","model":"m-b"}]`
	if err := p45Submit(t, env.b, p45Fields("audit", "有效高级矩阵角色", "有效提示词。", "read-only", "user", ws, members)); err != nil {
		t.Fatalf("创建 audit 夹具: %v", err)
	}
	beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
	beforeProj := env.b.Projection()
	beforeEngine := env.f.eng.Projection()
	beforeFake := env.fake.requestCount()
	baseFields := func() map[string]string {
		return p45Fields("audit", "不应落盘名称", "不应落盘提示词。", "workspace-write", "user", ws, members)
	}
	assertZero := func(stage string) {
		t.Helper()
		if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
			t.Fatalf("%s：失败不得改任何角色文件：\nbefore=%v\nafter=%v", stage, beforeFiles, got)
		}
		if got := env.b.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("%s：失败不得污染 Projection/缓存：\nbefore=%+v\nafter=%+v", stage, beforeProj, got)
		}
		if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
			t.Fatalf("%s：失败不得改 Engine：before=%+v after=%+v", stage, beforeEngine, got)
		}
		if got := env.fake.requestCount(); got != beforeFake {
			t.Fatalf("%s：失败不得调用 Fake：before=%d after=%d", stage, beforeFake, got)
		}
		if opts := ui.NewController(env.b).View().RoleOptions; !p46HasString(opts, "audit") {
			t.Fatalf("%s：失败后 audit 应保持启用并在 RoleOptions：%v", stage, opts)
		}
	}

	for _, bad := range []string{"", "REVIEW", " review", "review ", "unknown"} {
		t.Run("invalid_schema_"+bad, func(t *testing.T) {
			fields := baseFields()
			fields["schema"] = bad
			err := p46Update(t, env.b, fields)
			if err == nil || !strings.Contains(err.Error(), "schema") || !strings.Contains(err.Error(), "未写入") ||
				!strings.Contains(err.Error(), "none|review|verdict|questions|plan") {
				t.Fatalf("schema=%q 应拒绝并说明允许值/未写入：%v", bad, err)
			}
			assertZero("schema=" + bad)
		})
	}

	ownsBad := []struct{ name, raw string }{
		{name: "not json", raw: "not json"},
		{name: "null", raw: "null"},
		{name: "object", raw: "{}"},
		{name: "string", raw: `"x"`},
		{name: "trailing garbage", raw: `["outbox/report.md"] trailing`},
		{name: "number element", raw: `[1]`},
		{name: "null element", raw: `[null]`},
		{name: "non outbox", raw: `["src/x.go"]`},
		{name: "dotdot", raw: `["outbox/../x"]`},
		{name: "dotgit", raw: `["outbox/.git/x"]`},
		{name: "empty element", raw: `[""]`},
		{name: "unclosed", raw: `[`},
		{name: "trailing comma", raw: `["outbox/report.md",]`},
	}
	for _, tc := range ownsBad {
		t.Run("invalid_owns_"+tc.name, func(t *testing.T) {
			fields := baseFields()
			fields["owns"] = tc.raw
			err := p46Update(t, env.b, fields)
			if err == nil || !strings.Contains(err.Error(), "owns") || !strings.Contains(err.Error(), "未写入") {
				t.Fatalf("非法 owns=%q 应拒绝并定位 owns/未写入：%v", tc.raw, err)
			}
			assertZero("owns=" + tc.name)
		})
	}
	t.Run("invalid_owns_over_limit", func(t *testing.T) {
		items := make([]string, 33)
		for i := range items {
			items[i] = fmt.Sprintf("outbox/p49-%02d.json", i)
		}
		raw, err := json.Marshal(items)
		if err != nil {
			t.Fatalf("marshal >limit owns: %v", err)
		}
		fields := baseFields()
		fields["owns"] = string(raw)
		err = p46Update(t, env.b, fields)
		if err == nil || !strings.Contains(err.Error(), "owns") || !strings.Contains(err.Error(), "最多") ||
			!strings.Contains(err.Error(), "未写入") {
			t.Fatalf("超上限 owns 应拒绝并说明上限/未写入：%v", err)
		}
		assertZero("owns over limit")
	})

	for _, tc := range []struct{ key, value string }{
		{key: "schema", value: "review"},
		{key: "owns", value: `["outbox/report.md"]`},
		{key: "enabled", value: "false"},
	} {
		t.Run("save_rejects_"+tc.key, func(t *testing.T) {
			fields := p45Fields("brandnew", "不应创建角色", "不应创建提示词。", "read-only", "user", ws, members)
			fields[tc.key] = tc.value
			err := p45Submit(t, env.b, fields)
			if err == nil || !strings.Contains(err.Error(), "未知字段") || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("save-role-template 应拒绝 %s 字段并报未知字段：%v", tc.key, err)
			}
			assertZero("save rejects " + tc.key)
			if p45HasRole(env.b.Projection().RoleTemplates, "brandnew") {
				t.Fatalf("save 含 %s 被拒不得创建 brandnew：%+v", tc.key, env.b.Projection().RoleTemplates)
			}
		})
	}

	t.Run("update_rejects_approval_even_never", func(t *testing.T) {
		fields := baseFields()
		fields["approval"] = "never"
		err := p46Update(t, env.b, fields)
		if err == nil || !strings.Contains(err.Error(), "未知字段") || !strings.Contains(err.Error(), "approval") {
			t.Fatalf("update 带 approval（即使 never）仍应按未知字段拒绝：%v", err)
		}
		assertZero("update approval=never")
	})
}

// TestP49CustomRoleAdvancedFieldsLeaveFrozenSessionUnchanged 用真实 fake runner 以自定义只读角色启动并
// 完成旧 run，再更新该模板的 schema/owns 与停用+高级字段：旧冻结会话/旧 run/Engine 投影与 Fake 请求
// 逐字段不变，Backend 摘要真实更新；显式确认旧 FrozenRole 仍保持 schema=none/owns=[]。
func TestP49CustomRoleAdvancedFieldsLeaveFrozenSessionUnchanged(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	basePrompt := "初始自定义高级冻结 prompt"
	if err := p45Submit(t, env.b, p45Fields("audit", "高级冻结审计", basePrompt, "read-only", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)); err != nil {
		t.Fatalf("创建自定义 audit 角色: %v", err)
	}
	if err := env.m3.OpenWorkspace(ws); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if err := env.m3.SetDefaultRole("audit"); err != nil {
		t.Fatalf("SetDefaultRole(audit): %v", err)
	}
	if err := env.m3.SubmitInput("P49 冻结自定义高级字段旧会话"); err != nil {
		t.Fatalf("启动冻结自定义 audit 旧会话: %v", err)
	}
	runID, runState := p2CurrentRun(t, env.f, "ws-1")
	step := p2StepByKind(t, runState, engine.StepKindInitial)
	p2WaitStep(t, env.f, runID, step.ID, engine.StepDone)
	engineBefore := env.f.eng.Projection()
	sessBefore, ok := engineBefore.Sessions["ws-1"]
	if !ok || !sessBefore.Frozen || sessBefore.DefaultRole != "audit" || len(sessBefore.RunIDs) == 0 {
		t.Fatalf("夹具前提：ws-1 应为冻结的 audit 旧会话：%+v", engineBefore.Sessions)
	}
	var oldFrozen *agent.FrozenRole
	for i := range sessBefore.FrozenRules.Roles {
		if string(sessBefore.FrozenRules.Roles[i].Member) == "audit.lead" {
			oldFrozen = &sessBefore.FrozenRules.Roles[i]
			break
		}
	}
	if oldFrozen == nil || oldFrozen.Prompt != basePrompt || oldFrozen.SchemaName != "none" || len(oldFrozen.Owns) != 0 {
		t.Fatalf("夹具前提：旧冻结 audit.lead 应保持初始 prompt/schema=none/owns=[]：%+v", oldFrozen)
	}
	beforeRequests := env.fake.requests()
	if len(beforeRequests) != 1 {
		t.Fatalf("夹具前提：旧 run 应调用 Fake 1 次：%d", len(beforeRequests))
	}

	// 显式高级更新（schema=verdict + owns 两项 + 内容/成员）。
	ownsTwo := []string{"outbox/report.md", "outbox/verdict.json"}
	fields := p45Fields("audit", "高级冻结改名", "新高级提示词不应影响旧 run。", "workspace-write", "user", ws,
		`[{"localId":"lead","agent":"inst-b","model":"m-c"}]`)
	fields["schema"] = "verdict"
	fields["owns"] = `["outbox/report.md","outbox/verdict.json"]`
	if err := p46Update(t, env.b, fields); err != nil {
		t.Fatalf("冻结后更新 schema/owns 应成功: %v", err)
	}
	if after := env.f.eng.Projection(); !reflect.DeepEqual(engineBefore, after) {
		t.Fatalf("高级字段更新不得改冻结会话/旧 run/Engine 投影：\nbefore=%+v\nafter=%+v", engineBefore, after)
	}
	gotRequests := env.fake.requests()
	if len(gotRequests) != 1 || gotRequests[0].SessionID != beforeRequests[0].SessionID ||
		gotRequests[0].MemberID != beforeRequests[0].MemberID ||
		gotRequests[0].RunID != beforeRequests[0].RunID ||
		gotRequests[0].Prompt != beforeRequests[0].Prompt ||
		gotRequests[0].Role.Prompt != basePrompt {
		t.Fatalf("高级字段更新不得新增/改写 Fake 请求：before=%+v after=%+v", beforeRequests, gotRequests)
	}
	rt := p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
	if !rt.Enabled || !rt.CustomEditable || rt.Name != "高级冻结改名" ||
		rt.Prompt != "新高级提示词不应影响旧 run。" || rt.Sandbox != "workspace-write" ||
		rt.Approval != "never" || rt.Schema != "verdict" {
		t.Fatalf("高级更新后 Backend Projection 摘要不符：%+v", rt)
	}
	p49AssertOwns(t, "高级更新后 Backend Projection", rt.Owns, ownsTwo)

	// 停用 + 再改高级字段，旧 run/Engine/Fake 仍不变。
	disableFields := p45Fields("audit", "停用高级冻结", "停用后的高级提示词。", "workspace-write", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)
	disableFields["enabled"] = "false"
	disableFields["schema"] = "plan"
	disableFields["owns"] = `["outbox/report.md"]`
	if err := p46Update(t, env.b, disableFields); err != nil {
		t.Fatalf("停用+改高级字段应成功: %v", err)
	}
	if after := env.f.eng.Projection(); !reflect.DeepEqual(engineBefore, after) {
		t.Fatalf("停用+高级更新不得改冻结会话/旧 run/Engine 投影：\nbefore=%+v\nafter=%+v", engineBefore, after)
	}
	gotRequests = env.fake.requests()
	if len(gotRequests) != 1 || gotRequests[0].SessionID != beforeRequests[0].SessionID ||
		gotRequests[0].MemberID != beforeRequests[0].MemberID ||
		gotRequests[0].RunID != beforeRequests[0].RunID ||
		gotRequests[0].Prompt != beforeRequests[0].Prompt ||
		gotRequests[0].Role.Prompt != basePrompt {
		t.Fatalf("停用+高级更新不得新增/改写 Fake 请求：before=%+v after=%+v", beforeRequests, gotRequests)
	}
	rt = p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
	if rt.Enabled || !rt.CustomEditable || rt.Name != "停用高级冻结" ||
		rt.Prompt != "停用后的高级提示词。" || rt.Approval != "never" || rt.Schema != "plan" {
		t.Fatalf("停用+高级更新后 Backend Projection 摘要不符：%+v", rt)
	}
	p49AssertOwns(t, "停用+高级更新后 Backend Projection", rt.Owns, []string{"outbox/report.md"})
}

// TestP49LegacyNoBootStillValidatesOwnsPaths 覆盖 boot==nil（legacy 无驱动预检）路径：preflightRoleTemplate
// 对 boot nil 直接返回，但 owns 的 outbox 路径仍必须由显式 roles.ValidateTemplate(next) 拒绝非法路径且零
// 副作用；合法 schema/owns 在 legacy 后端仍可保存并保留 approval=never/description。
func TestP49LegacyNoBootStillValidatesOwnsPaths(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	auditPath := p46WriteRoleAtScope(t, env.globalDir, ws, "user", "audit", p46AdvancedAuditTOML)
	bLegacy := p2Backend(t, env.f,
		workbench.WithGlobalDir(env.globalDir),
		workbench.WithWorkspaces(ws),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDiscovery(p45DiscoveryProjection(env.instances)),
		workbench.WithDriverBoot(nil, env.instances),
	)
	beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
	beforeProj := bLegacy.Projection()
	beforeEngine := env.f.eng.Projection()
	beforeFake := env.fake.requestCount()

	badFields := p45Fields("audit", "legacy 不应落盘", "legacy 不应落盘提示词。", "workspace-write", "user", ws,
		`[{"localId":"lead","agent":"inst-b","model":"m-c"}]`)
	badFields["owns"] = `["outbox/../x"]`
	err := p46Update(t, bLegacy, badFields)
	if err == nil || !strings.Contains(err.Error(), "owns") || !strings.Contains(err.Error(), "未写入") {
		t.Fatalf("boot==nil 时非法 owns 路径仍必须被显式模板校验拒绝：%v", err)
	}
	if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
		t.Fatalf("boot==nil 非法 owns 拒绝不得改角色文件：\nbefore=%v\nafter=%v", beforeFiles, got)
	}
	if got := bLegacy.Projection(); !reflect.DeepEqual(beforeProj, got) {
		t.Fatalf("boot==nil 非法 owns 拒绝不得污染 Projection：\nbefore=%+v\nafter=%+v", beforeProj, got)
	}
	if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
		t.Fatalf("boot==nil 非法 owns 拒绝不得改 Engine：before=%+v after=%+v", beforeEngine, got)
	}
	if got := env.fake.requestCount(); got != beforeFake {
		t.Fatalf("boot==nil 非法 owns 拒绝不得调用 Fake：before=%d after=%d", beforeFake, got)
	}
	if got := mustReadTestFile(t, auditPath); got != beforeFiles[auditPath] {
		t.Fatal("boot==nil 非法 owns 拒绝不得改目标模板字节")
	}

	// 同一 legacy 后端带合法 schema/owns 更新应成功，说明不是一刀切拒绝 legacy。
	goodOwns := []string{"outbox/report.md", "outbox/verdict.json"}
	goodFields := p45Fields("audit", "legacy 合法高级", "legacy 合法高级提示词。", "read-only", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)
	goodFields["schema"] = "questions"
	goodFields["owns"] = `["outbox/report.md","outbox/verdict.json"]`
	if err := p46Update(t, bLegacy, goodFields); err != nil {
		t.Fatalf("boot==nil 合法 schema/owns 更新应成功: %v", err)
	}
	loaded, err := roles.Load("audit", env.globalDir, ws)
	if err != nil {
		t.Fatalf("roles.Load(legacy advanced): %v", err)
	}
	if loaded.Decl.Name != "legacy 合法高级" || loaded.Decl.Prompt != "legacy 合法高级提示词。" ||
		loaded.Decl.Sandbox != "read-only" || loaded.Decl.Approval != "never" ||
		loaded.Decl.Schema != "questions" || loaded.Decl.Description != "保留：旧描述与 outbox/report.md" {
		t.Fatalf("legacy 合法高级更新落盘字段不符：%+v", loaded.Decl)
	}
	p49AssertOwns(t, "legacy 合法高级更新", loaded.Decl.Owns, goodOwns)
	rt := p45FindRole(t, bLegacy.Projection().RoleTemplates, "audit")
	if !rt.Enabled || !rt.CustomEditable || rt.Approval != "never" || rt.Schema != "questions" ||
		rt.Name != "legacy 合法高级" || rt.Sandbox != "read-only" {
		t.Fatalf("legacy 合法高级更新后 Projection 摘要不符：%+v", rt)
	}
	p49AssertOwns(t, "legacy 合法高级更新 Projection", rt.Owns, goodOwns)
	if got := env.fake.requestCount(); got != beforeFake {
		t.Fatalf("legacy 合法高级更新不得调用 Fake：before=%d after=%d", beforeFake, got)
	}
}

// TestP49UpdatedAdvancedFieldsFreezeNewSessionOnly 是 M-1 正向冻结测试：旧 read-only 自定义默认角色
// 会话启动完成后，把角色更新为 schema=verdict + owns 两项；在同一工作区新建会话并提交首条输入启动，
// 新会话 FrozenRules.Roles 必须携带新 SchemaName/Owns 两项/Approval=never，旧会话仍保持原
// schema=none/owns=[]/Approval=never；旧 run/旧 Fake 请求不变，新请求携带新冻结字段。
func TestP49UpdatedAdvancedFieldsFreezeNewSessionOnly(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	basePrompt := "初始正向冻结自定义 prompt"
	if err := p45Submit(t, env.b, p45Fields("audit", "正向冻结审计", basePrompt, "read-only", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)); err != nil {
		t.Fatalf("创建自定义 audit 角色: %v", err)
	}
	if err := env.m3.OpenWorkspace(ws); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if err := env.m3.SetDefaultRole("audit"); err != nil {
		t.Fatalf("SetDefaultRole(audit): %v", err)
	}
	if err := env.m3.SubmitInput("P49 旧会话启动：初始 schema=none/owns=[]"); err != nil {
		t.Fatalf("启动旧自定义 audit 会话: %v", err)
	}
	oldRunID, oldRunState := p2CurrentRun(t, env.f, "ws-1")
	oldStep := p2StepByKind(t, oldRunState, engine.StepKindInitial)
	p2WaitStep(t, env.f, oldRunID, oldStep.ID, engine.StepDone)
	engineBefore := env.f.eng.Projection()
	oldSessBefore, ok := engineBefore.Sessions["ws-1"]
	if !ok || !oldSessBefore.Frozen || oldSessBefore.DefaultRole != "audit" {
		t.Fatalf("夹具前提：ws-1 应为冻结的旧 audit 会话：%+v", engineBefore.Sessions)
	}
	var oldRoleBefore *agent.FrozenRole
	for i := range oldSessBefore.FrozenRules.Roles {
		if string(oldSessBefore.FrozenRules.Roles[i].Member) == "audit.lead" {
			oldRoleBefore = &oldSessBefore.FrozenRules.Roles[i]
			break
		}
	}
	if oldRoleBefore == nil || oldRoleBefore.Prompt != basePrompt || oldRoleBefore.SchemaName != "none" ||
		len(oldRoleBefore.Owns) != 0 || string(oldRoleBefore.Approval) != "never" {
		t.Fatalf("夹具前提：旧冻结 audit.lead 应为原 schema=none/owns=[]/approval=never：%+v", oldRoleBefore)
	}
	beforeRequests := env.fake.requests()
	if len(beforeRequests) != 1 || len(beforeRequests[0].Role.Schema) != 0 ||
		len(beforeRequests[0].Role.Owns) != 0 || string(beforeRequests[0].Role.Approval) != "never" {
		t.Fatalf("夹具前提：旧 run 的 Fake 请求应携带旧 schema/owns/approval：%+v", beforeRequests)
	}

	// 更新自定义角色高级字段：新会话应冻结新值，旧会话/旧 run 保持不变。
	ownsTwo := []string{"outbox/report.md", "outbox/verdict.json"}
	updatedPrompt := "更新后的 schema verdict 提示词。"
	fields := p45Fields("audit", "正向冻结审计（更新）", updatedPrompt, "read-only", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)
	fields["schema"] = "verdict"
	fields["owns"] = `["outbox/report.md","outbox/verdict.json"]`
	if err := p46Update(t, env.b, fields); err != nil {
		t.Fatalf("更新 schema/owns 应成功: %v", err)
	}
	if after := env.f.eng.Projection(); !reflect.DeepEqual(engineBefore, after) {
		t.Fatalf("更新高级字段不得改旧冻结会话/旧 run：\nbefore=%+v\nafter=%+v", engineBefore, after)
	}
	if got := env.fake.requests(); len(got) != 1 {
		t.Fatalf("更新高级字段不得新增 Fake 请求：%+v", got)
	}

	// 同工作区新建独立会话：继承默认角色 audit，但此时应使用更新后的 schema/owns 冻结。
	if err := env.m3.NewSession(); err != nil {
		t.Fatalf("同工作区 NewSession: %v", err)
	}
	draftProj := env.b.Projection()
	newDraft := p2FindSession(t, draftProj, draftProj.ActiveSessionID)
	if newDraft.ID != "ws-2" || newDraft.Frozen || newDraft.Run != nil || newDraft.Dir != ws || newDraft.DefaultRole != "audit" {
		t.Fatalf("新会话草稿应同工作区继承 audit 且未冻结：%+v", newDraft)
	}
	if err := env.m3.SubmitInput("P49 新会话首条输入：冻结更新后的 schema/owns"); err != nil {
		t.Fatalf("新会话首条输入应成功启动并冻结新高级字段: %v", err)
	}
	newRunID, newRunState := p2CurrentRun(t, env.f, "ws-2")
	newStep := p2StepByKind(t, newRunState, engine.StepKindInitial)
	p2WaitStep(t, env.f, newRunID, newStep.ID, engine.StepDone)

	finalEngine := env.f.eng.Projection()
	newSess, ok := finalEngine.Sessions["ws-2"]
	if !ok || !newSess.Frozen || newSess.DefaultRole != "audit" {
		t.Fatalf("新会话应冻结为 audit：%+v", finalEngine.Sessions)
	}
	var newRole *agent.FrozenRole
	for i := range newSess.FrozenRules.Roles {
		if string(newSess.FrozenRules.Roles[i].Member) == "audit.lead" {
			newRole = &newSess.FrozenRules.Roles[i]
			break
		}
	}
	if newRole == nil {
		t.Fatalf("新会话 FrozenRules 缺少 audit.lead：%+v", newSess.FrozenRules.Roles)
	}
	if newRole.Prompt != updatedPrompt || newRole.SchemaName != "verdict" ||
		!reflect.DeepEqual(newRole.Owns, ownsTwo) || string(newRole.Approval) != "never" {
		t.Fatalf("新会话 audit.lead 应冻结更新后的 schema=verdict/owns 两项/approval=never：%+v", newRole)
	}

	oldSessFinal, ok := finalEngine.Sessions["ws-1"]
	if !ok || !oldSessFinal.Frozen {
		t.Fatalf("旧会话 ws-1 仍应保留：%+v", finalEngine.Sessions)
	}
	var oldRoleFinal *agent.FrozenRole
	for i := range oldSessFinal.FrozenRules.Roles {
		if string(oldSessFinal.FrozenRules.Roles[i].Member) == "audit.lead" {
			oldRoleFinal = &oldSessFinal.FrozenRules.Roles[i]
			break
		}
	}
	if oldRoleFinal == nil || oldRoleFinal.Prompt != basePrompt || oldRoleFinal.SchemaName != "none" ||
		len(oldRoleFinal.Owns) != 0 || string(oldRoleFinal.Approval) != "never" {
		t.Fatalf("旧会话 ws-1 仍应保持 schema=none/owns=[]/approval=never/旧 prompt：%+v", oldRoleFinal)
	}

	gotRequests := env.fake.requests()
	if len(gotRequests) != 2 {
		t.Fatalf("旧 run + 新 run 应恰调用 Fake 两次：%d", len(gotRequests))
	}
	if gotRequests[0].SessionID != beforeRequests[0].SessionID || gotRequests[0].RunID != beforeRequests[0].RunID ||
		gotRequests[0].Prompt != beforeRequests[0].Prompt ||
		len(gotRequests[0].Role.Schema) != 0 || len(gotRequests[0].Role.Owns) != 0 {
		t.Fatalf("旧 Fake 请求不得因更新/新会话而改变：before=%+v after=%+v", beforeRequests[0], gotRequests[0])
	}
	if gotRequests[1].RunID != newRunID || gotRequests[1].MemberID != "audit.lead" ||
		len(gotRequests[1].Role.Schema) == 0 || !reflect.DeepEqual(gotRequests[1].Role.Owns, ownsTwo) ||
		string(gotRequests[1].Role.Approval) != "never" || gotRequests[1].Role.Prompt != updatedPrompt {
		t.Fatalf("新 Fake 请求应携带新冻结 schema/owns/approval/prompt：%+v", gotRequests[1])
	}
}
