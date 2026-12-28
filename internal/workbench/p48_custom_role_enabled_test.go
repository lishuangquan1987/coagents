package workbench_test

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/roles"
	"coagents/internal/ui"
)

// TestP48CustomRoleDisableReenableScopesAndRestart 覆盖 user/workspace 自定义角色启用/停用：
// 显式 enabled=false 与内容/成员同改、停用仍在 RoleTemplates 且 CustomEditable=true、移出
// RoleOptions、仅写目标层且其它角色字节不变；不传 enabled 的旧 7 字段调用保留 Disabled；
// 停用中可继续更新且传 false 仍停用；传 true 重新启用并恢复 RoleOptions；停用中与启用后重启持久化；
// 高级字段保留、Engine/Fake 零变化。
func TestP48CustomRoleDisableReenableScopesAndRestart(t *testing.T) {
	for _, scope := range []string{"user", "workspace"} {
		t.Run(scope, func(t *testing.T) {
			env := p45NewEnv(t)
			ws := env.f.repo
			otherScope := map[string]string{"user": "workspace", "workspace": "user"}[scope]
			auditPath := p46WriteRoleAtScope(t, env.globalDir, ws, scope, "audit", p46AdvancedAuditTOML)
			keepPath := p46WriteRoleAtScope(t, env.globalDir, ws, scope, "keep", p46KeepRoleTOML)
			otherAuditPath := p45RoleFile(env.globalDir, ws, otherScope, "audit")
			initialAudit := mustReadTestFile(t, auditPath)
			keepBefore := mustReadTestFile(t, keepPath)
			if _, err := os.Stat(otherAuditPath); !os.IsNotExist(err) {
				t.Fatalf("夹具前提：%s 层不应存在 audit 模板: %v", otherScope, err)
			}

			initial := p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if !initial.Enabled || initial.Name != "旧审计名" || initial.Prompt != "旧版审计提示词：保留换行与引号。\n" ||
				initial.Source != scope || !initial.CustomEditable || initial.MembersEditable || initial.Error != "" {
				t.Fatalf("夹具前提：audit 初始摘要不符：%+v", initial)
			}
			beforeEngine := env.f.eng.Projection()
			beforeFake := env.fake.requestCount()

			// 停用并与名称/Prompt/Sandbox/成员一起改：只写目标层，高级字段保留。
			disableMembers := `[{"localId":"lead","agent":"inst-b","model":"m-c"},{"localId":"verifier","agent":"inst-a","model":""}]`
			disableFields := p45Fields("audit", " 停用审计 ", "停用提示词。\n第二行。", "workspace-write", scope, ws, disableMembers)
			disableFields["enabled"] = "false"
			if err := p46Update(t, env.b, disableFields); err != nil {
				t.Fatalf("停用 %s audit 并同改内容应成功: %v", scope, err)
			}
			if after := mustReadTestFile(t, auditPath); after == initialAudit {
				t.Fatalf("停用更新后目标层 audit 文件应被改写")
			}
			if got := mustReadTestFile(t, keepPath); got != keepBefore {
				t.Fatalf("停用 audit 不得改写同层 keep 模板字节")
			}
			if _, err := os.Stat(otherAuditPath); !os.IsNotExist(err) {
				t.Fatalf("停用 %s audit 不得写另一层模板: %v", scope, err)
			}
			loadedDisabled, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(disabled audit): %v", err)
			}
			wantDisableMembers := []agent.MemberDecl{
				{ID: "lead", Agent: "inst-b", Model: "m-c"},
				{ID: "verifier", Agent: "inst-a", Model: ""},
			}
			if loadedDisabled.Source != scope || !loadedDisabled.Modified || !loadedDisabled.Decl.Disabled ||
				loadedDisabled.Decl.ID != "audit" || loadedDisabled.Decl.Name != "停用审计" ||
				loadedDisabled.Decl.Prompt != "停用提示词。\n第二行。" || loadedDisabled.Decl.Sandbox != "workspace-write" ||
				loadedDisabled.Decl.Approval != "never" || loadedDisabled.Decl.Schema != "review" ||
				loadedDisabled.Decl.Description != "保留：旧描述与 outbox/report.md" ||
				!reflect.DeepEqual(loadedDisabled.Decl.Owns, []string{"outbox/report.md"}) ||
				!reflect.DeepEqual(loadedDisabled.Decl.Members, wantDisableMembers) {
				t.Fatalf("停用后 audit 落盘字段/高级字段保留不符：%+v", loadedDisabled.Decl)
			}
			rt := p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if rt.Enabled || !rt.CustomEditable || rt.MembersEditable || rt.Source != scope ||
				rt.Name != "停用审计" || rt.Prompt != "停用提示词。\n第二行。" || rt.Sandbox != "workspace-write" ||
				rt.Error != "" || !rt.Modified {
				t.Fatalf("停用后 Projection audit 摘要不符：%+v", rt)
			}
			p45AssertRoleMembers(t, rt.Members, []ui.RoleMemberSummary{
				{LocalID: "lead", MemberID: "audit.lead", AgentID: "inst-b", Model: "m-c", ModelMode: "pick"},
				{LocalID: "verifier", MemberID: "audit.verifier", AgentID: "inst-a", Model: "", ModelMode: "follow"},
			})
			opts := ui.NewController(env.b).View().RoleOptions
			if p46HasString(opts, "audit") || !p46HasString(opts, "keep") || !p46HasString(opts, "analyst") {
				t.Fatalf("停用后 RoleOptions 应移除 audit、保留启用的 keep/内置：%v", opts)
			}

			// 停用状态下重启仍落盘为 Disabled=true、可编辑自定义角色、不在 RoleOptions。
			bDisabled := p46NewRestartBackend(t, env)
			rtDisabled := p45FindRole(t, bDisabled.Projection().RoleTemplates, "audit")
			if rtDisabled.Enabled || !rtDisabled.CustomEditable || rtDisabled.Source != scope ||
				rtDisabled.Name != "停用审计" || rtDisabled.Prompt != "停用提示词。\n第二行。" {
				t.Fatalf("停用状态重启后 audit 摘要不符：%+v", rtDisabled)
			}
			if p46HasString(ui.NewController(bDisabled).View().RoleOptions, "audit") {
				t.Fatalf("停用状态重启后 RoleOptions 仍不得含 audit：%v", ui.NewController(bDisabled).View().RoleOptions)
			}
			if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
				t.Fatalf("停用自定义角色不得改 Engine/旧 run：before=%+v after=%+v", beforeEngine, got)
			}
			if got := env.fake.requestCount(); got != beforeFake {
				t.Fatalf("停用自定义角色不得调用 Fake：before=%d after=%d", beforeFake, got)
			}

			// 旧 7 字段调用（无 enabled 键）更新已停用角色必须保留 Disabled=true，内容可改。
			noEnabledFields := p45Fields("audit", "停用审计改名", "无 enabled 的旧调用更新。", "read-only", scope, ws,
				`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)
			if err := p46Update(t, env.b, noEnabledFields); err != nil {
				t.Fatalf("缺省 enabled 更新 disabled 自定义角色应成功: %v", err)
			}
			loadedNoEnabled, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(no-enabled update): %v", err)
			}
			if !loadedNoEnabled.Decl.Disabled || loadedNoEnabled.Decl.Name != "停用审计改名" ||
				loadedNoEnabled.Decl.Prompt != "无 enabled 的旧调用更新。" || loadedNoEnabled.Decl.Sandbox != "read-only" ||
				loadedNoEnabled.Decl.Description != "保留：旧描述与 outbox/report.md" ||
				loadedNoEnabled.Decl.Schema != "review" ||
				!reflect.DeepEqual(loadedNoEnabled.Decl.Owns, []string{"outbox/report.md"}) {
				t.Fatalf("缺省 enabled 必须保留 Disabled=true 与高级字段：%+v", loadedNoEnabled.Decl)
			}
			rt = p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if rt.Enabled || rt.Name != "停用审计改名" || rt.Prompt != "无 enabled 的旧调用更新。" ||
				!rt.CustomEditable || p46HasString(ui.NewController(env.b).View().RoleOptions, "audit") {
				t.Fatalf("缺省 enabled 更新后仍应停用且可编辑：rt=%+v opts=%v", rt, ui.NewController(env.b).View().RoleOptions)
			}

			// 显式 enabled=false 更新已停用角色仍可改内容并保持停用。
			falseFields := p45Fields("audit", "停用审计改名二", "显式 false 更新。", "workspace-write", scope, ws, disableMembers)
			falseFields["enabled"] = "false"
			if err := p46Update(t, env.b, falseFields); err != nil {
				t.Fatalf("显式 enabled=false 更新 disabled 自定义角色应成功: %v", err)
			}
			loadedFalse, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(explicit false update): %v", err)
			}
			if !loadedFalse.Decl.Disabled || loadedFalse.Decl.Name != "停用审计改名二" ||
				loadedFalse.Decl.Prompt != "显式 false 更新。" || loadedFalse.Decl.Sandbox != "workspace-write" ||
				!reflect.DeepEqual(loadedFalse.Decl.Members, wantDisableMembers) ||
				loadedFalse.Decl.Description != "保留：旧描述与 outbox/report.md" ||
				loadedFalse.Decl.Approval != "never" || loadedFalse.Decl.Schema != "review" {
				t.Fatalf("显式 false 更新结果不符：%+v", loadedFalse.Decl)
			}
			rt = p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if rt.Enabled || rt.Name != "停用审计改名二" || rt.Prompt != "显式 false 更新。" ||
				!rt.CustomEditable || p46HasString(ui.NewController(env.b).View().RoleOptions, "audit") {
				t.Fatalf("显式 false 更新后仍应停用且可编辑：rt=%+v", rt)
			}

			// 重新启用并与内容/成员同改：RoleOptions 重现、重启后仍启用。
			enableMembers := `[{"localId":"lead","agent":"inst-a","model":"m-b"},{"localId":"reviewer2","agent":"inst-b","model":""}]`
			enableFields := p45Fields("audit", "重新启用审计", "重新启用后的提示词。", "workspace-write", scope, ws, enableMembers)
			enableFields["enabled"] = "true"
			if err := p46Update(t, env.b, enableFields); err != nil {
				t.Fatalf("重新启用 %s audit 应成功: %v", scope, err)
			}
			wantEnableMembers := []agent.MemberDecl{
				{ID: "lead", Agent: "inst-a", Model: "m-b"},
				{ID: "reviewer2", Agent: "inst-b", Model: ""},
			}
			loadedEnabled, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(re-enabled audit): %v", err)
			}
			if loadedEnabled.Decl.Disabled || loadedEnabled.Source != scope ||
				loadedEnabled.Decl.Name != "重新启用审计" || loadedEnabled.Decl.Prompt != "重新启用后的提示词。" ||
				loadedEnabled.Decl.Sandbox != "workspace-write" || loadedEnabled.Decl.Approval != "never" ||
				loadedEnabled.Decl.Schema != "review" ||
				loadedEnabled.Decl.Description != "保留：旧描述与 outbox/report.md" ||
				!reflect.DeepEqual(loadedEnabled.Decl.Owns, []string{"outbox/report.md"}) ||
				!reflect.DeepEqual(loadedEnabled.Decl.Members, wantEnableMembers) {
				t.Fatalf("重新启用后 audit 落盘字段不符：%+v", loadedEnabled.Decl)
			}
			rt = p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if !rt.Enabled || !rt.CustomEditable || rt.MembersEditable || rt.Source != scope ||
				rt.Name != "重新启用审计" || rt.Prompt != "重新启用后的提示词。" ||
				rt.Sandbox != "workspace-write" || rt.Error != "" || !rt.Modified {
				t.Fatalf("重新启用后 Projection audit 摘要不符：%+v", rt)
			}
			p45AssertRoleMembers(t, rt.Members, []ui.RoleMemberSummary{
				{LocalID: "lead", MemberID: "audit.lead", AgentID: "inst-a", Model: "m-b", ModelMode: "pick"},
				{LocalID: "reviewer2", MemberID: "audit.reviewer2", AgentID: "inst-b", Model: "", ModelMode: "follow"},
			})
			if opts := ui.NewController(env.b).View().RoleOptions; !p46HasString(opts, "audit") {
				t.Fatalf("重新启用后 RoleOptions 应重新包含 audit：%v", opts)
			}
			if got := mustReadTestFile(t, keepPath); got != keepBefore {
				t.Fatalf("启用/停用 audit 不得改写 keep 模板字节")
			}
			if _, err := os.Stat(otherAuditPath); !os.IsNotExist(err) {
				t.Fatalf("启用 %s audit 不得写另一层模板: %v", scope, err)
			}
			if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
				t.Fatalf("启用自定义角色不得改 Engine/旧 run：before=%+v after=%+v", beforeEngine, got)
			}
			if got := env.fake.requestCount(); got != beforeFake {
				t.Fatalf("启用自定义角色不得调用 Fake：before=%d after=%d", beforeFake, got)
			}

			bEnabled := p46NewRestartBackend(t, env)
			rtRestart := p45FindRole(t, bEnabled.Projection().RoleTemplates, "audit")
			if !rtRestart.Enabled || !rtRestart.CustomEditable || rtRestart.Source != scope ||
				rtRestart.Name != "重新启用审计" || rtRestart.Prompt != "重新启用后的提示词。" ||
				rtRestart.Sandbox != "workspace-write" {
				t.Fatalf("重启后 audit 应仍启用且摘要一致：%+v", rtRestart)
			}
			if !p46HasString(ui.NewController(bEnabled).View().RoleOptions, "audit") {
				t.Fatalf("重启后 RoleOptions 应含重新启用的 audit：%v", ui.NewController(bEnabled).View().RoleOptions)
			}
			loadedRestart, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("重启 roles.Load audit: %v", err)
			}
			if loadedRestart.Decl.Disabled || loadedRestart.Decl.Name != "重新启用审计" ||
				loadedRestart.Decl.Prompt != "重新启用后的提示词。" || loadedRestart.Decl.Sandbox != "workspace-write" ||
				loadedRestart.Decl.Approval != "never" || loadedRestart.Decl.Schema != "review" ||
				!reflect.DeepEqual(loadedRestart.Decl.Owns, []string{"outbox/report.md"}) ||
				!reflect.DeepEqual(loadedRestart.Decl.Members, wantEnableMembers) {
				t.Fatalf("重启后 audit 落盘字段不符：%+v", loadedRestart.Decl)
			}
		})
	}
}

// TestP48CustomRoleEnabledRejectsInvalidAndSaveStaysCreateOnly 覆盖 update-role-template 的 enabled
// 非法值（空/大小写/1/yes/带空格）全部在写前拒绝且零文件/Projection/Engine/Fake 副作用；save-role-template
// save 白名单为 9 字段（schema/owns 可选），仍不接受 enabled（真/假值均拒绝），合法创建仍恒启用。
func TestP48CustomRoleEnabledRejectsInvalidAndSaveStaysCreateOnly(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	if err := p45Submit(t, env.b, p45Fields("audit", "有效审计角色", "有效提示词。", "read-only", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)); err != nil {
		t.Fatalf("创建 audit 夹具: %v", err)
	}
	beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
	beforeProj := env.b.Projection()
	beforeEngine := env.f.eng.Projection()
	beforeFake := env.fake.requestCount()
	for _, bad := range []string{"", "TRUE", "1", "yes", " true", "false "} {
		t.Run("invalid_enabled_"+bad, func(t *testing.T) {
			fields := p45Fields("audit", "不应落盘名称", "不应落盘提示词。", "workspace-write", "user", ws,
				`[{"localId":"lead","agent":"inst-b","model":"m-c"}]`)
			fields["enabled"] = bad
			err := p46Update(t, env.b, fields)
			if err == nil || !strings.Contains(err.Error(), "enabled") || !strings.Contains(err.Error(), "精确") {
				t.Fatalf("enabled=%q 应被拒绝并说明精确 true/false：%v", bad, err)
			}
			if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
				t.Fatalf("非法 enabled 不得改任何角色文件：\nbefore=%v\nafter=%v", beforeFiles, got)
			}
			if got := env.b.Projection(); !reflect.DeepEqual(beforeProj, got) {
				t.Fatalf("非法 enabled 不得污染 Projection/缓存：\nbefore=%+v\nafter=%+v", beforeProj, got)
			}
			if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
				t.Fatalf("非法 enabled 不得改 Engine：before=%+v after=%+v", beforeEngine, got)
			}
			if got := env.fake.requestCount(); got != beforeFake {
				t.Fatalf("非法 enabled 不得调用 Fake：before=%d after=%d", beforeFake, got)
			}
			opts := ui.NewController(env.b).View().RoleOptions
			if !p46HasString(opts, "audit") {
				t.Fatalf("非法 enabled 后 audit 仍应启用并留在 RoleOptions：%v", opts)
			}
		})
	}
	for _, enabledValue := range []string{"true", "false"} {
		t.Run("save_rejects_enabled_"+enabledValue, func(t *testing.T) {
			fields := p45Fields("brandnew", "不应创建的角色", "不应创建提示词。", "read-only", "user", ws,
				`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)
			fields["enabled"] = enabledValue
			err := p45Submit(t, env.b, fields)
			if err == nil || !strings.Contains(err.Error(), "未知字段") || !strings.Contains(err.Error(), "enabled") {
				t.Fatalf("save-role-template 应拒绝 enabled=%q 字段并报未知字段：%v", enabledValue, err)
			}
			if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
				t.Fatalf("save 含 enabled 被拒不得改任何角色文件：\nbefore=%v\nafter=%v", beforeFiles, got)
			}
			if got := env.b.Projection(); !reflect.DeepEqual(beforeProj, got) {
				t.Fatalf("save 含 enabled 被拒不得污染 Projection：\nbefore=%+v\nafter=%+v", beforeProj, got)
			}
			if p45HasRole(env.b.Projection().RoleTemplates, "brandnew") {
				t.Fatalf("save 含 enabled 被拒不得创建 brandnew：%+v", env.b.Projection().RoleTemplates)
			}
			if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
				t.Fatalf("save 含 enabled 被拒不得改 Engine：before=%+v after=%+v", beforeEngine, got)
			}
			if got := env.fake.requestCount(); got != beforeFake {
				t.Fatalf("save 含 enabled 被拒不得调用 Fake：before=%d after=%d", beforeFake, got)
			}
		})
	}

	validCreate := p45Fields("brandnew", "合法新角色", "合法创建提示词。", "read-only", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)
	if err := p45Submit(t, env.b, validCreate); err != nil {
		t.Fatalf("无 enabled 的合法 save-role-template 仍应成功: %v", err)
	}
	rt := p45FindRole(t, env.b.Projection().RoleTemplates, "brandnew")
	if !rt.Enabled || !rt.CustomEditable || rt.Source != "user" || rt.Name != "合法新角色" {
		t.Fatalf("合法创建的自定义角色应恒启用且可编辑：%+v", rt)
	}
	if !p46HasString(ui.NewController(env.b).View().RoleOptions, "brandnew") {
		t.Fatalf("合法创建后 RoleOptions 应含 brandnew：%v", ui.NewController(env.b).View().RoleOptions)
	}
}

// TestP48CustomRoleDisableDeleteLeavesFrozenSessionAndOldRunUnchanged 用真实 fake runner 以默认自定义
// 只读角色启动并完成旧 run，随后停用该角色（新 Prompt/名字/成员）并删除已停用角色：Engine 投影/
// FrozenRules/旧 run/Fake 请求逐字段不变；Backend Projection 更新且删除后角色消失。
func TestP48CustomRoleDisableDeleteLeavesFrozenSessionAndOldRunUnchanged(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	basePrompt := "初始自定义审计 prompt"
	if err := p45Submit(t, env.b, p45Fields("audit", "自定义冻结审计", basePrompt, "read-only", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)); err != nil {
		t.Fatalf("创建自定义 audit 角色: %v", err)
	}
	if err := env.m3.OpenWorkspace(ws); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if err := env.m3.SetDefaultRole("audit"); err != nil {
		t.Fatalf("SetDefaultRole(audit): %v", err)
	}
	if err := env.m3.SubmitInput("P48 冻结自定义 audit 旧会话"); err != nil {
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
	var oldFrozenPrompt string
	for _, r := range sessBefore.FrozenRules.Roles {
		if string(r.Member) == "audit.lead" {
			oldFrozenPrompt = r.Prompt
			break
		}
	}
	if oldFrozenPrompt != basePrompt {
		t.Fatalf("夹具前提：冻结 audit.lead prompt 应等于创建时 prompt：got=%q want=%q", oldFrozenPrompt, basePrompt)
	}
	beforeRequests := env.fake.requests()
	if len(beforeRequests) != 1 {
		t.Fatalf("夹具前提：旧 run 应调用 Fake 1 次：%d", len(beforeRequests))
	}

	// 停用并改名/Prompt/成员/Sandbox：旧冻结规则与 run 不变。
	disabledPrompt := "停用后的新提示词不应影响旧 run。"
	disableFields := p45Fields("audit", "停用冻结角色", disabledPrompt, "workspace-write", "user", ws,
		`[{"localId":"lead","agent":"inst-b","model":"m-c"}]`)
	disableFields["enabled"] = "false"
	if err := p46Update(t, env.b, disableFields); err != nil {
		t.Fatalf("停用已冻结会话使用的自定义角色应成功: %v", err)
	}
	if after := env.f.eng.Projection(); !reflect.DeepEqual(engineBefore, after) {
		t.Fatalf("停用自定义角色不得改冻结会话/旧 run/Engine 投影：\nbefore=%+v\nafter=%+v", engineBefore, after)
	}
	gotRequests := env.fake.requests()
	if len(gotRequests) != 1 || gotRequests[0].SessionID != beforeRequests[0].SessionID ||
		gotRequests[0].MemberID != beforeRequests[0].MemberID ||
		gotRequests[0].RunID != beforeRequests[0].RunID ||
		gotRequests[0].Prompt != beforeRequests[0].Prompt ||
		gotRequests[0].Role.Prompt != basePrompt {
		t.Fatalf("停用自定义角色不得新增/改写 Fake 请求：before=%+v after=%+v", beforeRequests, gotRequests)
	}
	rt := p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
	if rt.Enabled || !rt.CustomEditable || rt.Name != "停用冻结角色" || rt.Prompt != disabledPrompt ||
		rt.Sandbox != "workspace-write" || rt.Source != "user" || !rt.Modified {
		t.Fatalf("停用后 Backend Projection audit 摘要不符：%+v", rt)
	}
	if p46HasString(ui.NewController(env.b).View().RoleOptions, "audit") {
		t.Fatalf("停用后 RoleOptions 不应含 audit：%v", ui.NewController(env.b).View().RoleOptions)
	}

	// 已停用自定义角色仍可删除；删除后角色消失，但 Engine/旧 run/Fake 仍不变。
	if err := p46Delete(t, env.b, p46DeleteFields("audit", "user", ws)); err != nil {
		t.Fatalf("删除已停用自定义角色应成功: %v", err)
	}
	if p45HasRole(env.b.Projection().RoleTemplates, "audit") {
		t.Fatalf("删除后 Backend RoleTemplates 不应含 audit：%+v", env.b.Projection().RoleTemplates)
	}
	if _, statErr := os.Stat(p45RoleFile(env.globalDir, ws, "user", "audit")); !os.IsNotExist(statErr) {
		t.Fatalf("删除后 audit 模板文件应不存在：%v", statErr)
	}
	if after := env.f.eng.Projection(); !reflect.DeepEqual(engineBefore, after) {
		t.Fatalf("删除已停用自定义角色不得改冻结会话/旧 run/Engine 投影：\nbefore=%+v\nafter=%+v", engineBefore, after)
	}
	gotRequests = env.fake.requests()
	if len(gotRequests) != 1 || gotRequests[0].SessionID != beforeRequests[0].SessionID ||
		gotRequests[0].MemberID != beforeRequests[0].MemberID ||
		gotRequests[0].RunID != beforeRequests[0].RunID ||
		gotRequests[0].Prompt != beforeRequests[0].Prompt ||
		gotRequests[0].Role.Prompt != basePrompt {
		t.Fatalf("删除已停用自定义角色不得新增/改写 Fake 请求：before=%+v after=%+v", beforeRequests, gotRequests)
	}
}

// TestP48DisabledDraftDefaultRoleStartFailsClosedAndKeepsDraft 覆盖未冻结草稿的 DefaultRole 指向
// 自定义角色、随后该角色被停用：下一次 start/submit-input 必须 fail-closed（零 Engine run/Fake），
// 草稿保留未冻结与原 DefaultRole，角色仍在 RoleTemplates（可编辑/删除）。
func TestP48DisabledDraftDefaultRoleStartFailsClosedAndKeepsDraft(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	if err := p45Submit(t, env.b, p45Fields("audit", "草稿默认审计角色", "draft default prompt", "read-only", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)); err != nil {
		t.Fatalf("创建草稿默认自定义角色 audit: %v", err)
	}
	if err := env.m3.OpenWorkspace(ws); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if err := env.m3.SetDefaultRole("audit"); err != nil {
		t.Fatalf("SetDefaultRole(audit): %v", err)
	}
	beforeProj := env.b.Projection()
	draftBefore := p2FindSession(t, beforeProj, "ws-1")
	if draftBefore.Frozen || draftBefore.DefaultRole != "audit" || draftBefore.Run != nil {
		t.Fatalf("夹具前提：ws-1 应为 DefaultRole=audit 的未冻结草稿：%+v", draftBefore)
	}
	engineBefore := env.f.eng.Projection()
	disableFields := p45Fields("audit", "停用草稿默认角色", "disabled draft prompt", "read-only", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)
	disableFields["enabled"] = "false"
	if err := p46Update(t, env.b, disableFields); err != nil {
		t.Fatalf("停用草稿当前默认自定义角色 audit 应成功（只改模板文件）: %v", err)
	}
	afterDisable := env.b.Projection()
	rt := p45FindRole(t, afterDisable.RoleTemplates, "audit")
	if rt.Enabled || !rt.CustomEditable || rt.Name != "停用草稿默认角色" || rt.Source != "user" {
		t.Fatalf("停用后 audit 应仍在 RoleTemplates 且 CustomEditable=true：%+v", rt)
	}
	if p46HasString(ui.NewController(env.b).View().RoleOptions, "audit") {
		t.Fatalf("停用后 RoleOptions 不应含 audit：%v", ui.NewController(env.b).View().RoleOptions)
	}
	if draftAfterDisable := p2FindSession(t, afterDisable, "ws-1"); draftAfterDisable.Frozen || draftAfterDisable.DefaultRole != "audit" {
		t.Fatalf("停用角色后草稿应保留未冻结与原 DefaultRole=audit：%+v", draftAfterDisable)
	}
	err := env.m3.SubmitInput("默认自定义角色被停用后启动必须失败关闭")
	if err == nil || !strings.Contains(err.Error(), "audit") {
		t.Fatalf("被停用默认角色启动应 fail-closed 并指明角色 audit：%v", err)
	}
	projAfter := env.b.Projection()
	draftAfter := p2FindSession(t, projAfter, "ws-1")
	if draftAfter.Frozen || draftAfter.DefaultRole != "audit" || draftAfter.Run != nil {
		t.Fatalf("启动被拒后草稿应保留未冻结与原 DefaultRole=audit：%+v", draftAfter)
	}
	if afterEngine := env.f.eng.Projection(); !reflect.DeepEqual(engineBefore, afterEngine) {
		t.Fatalf("默认角色被停用后的启动拒绝不得改 Engine 投影/创建 run：\nbefore=%+v\nafter=%+v", engineBefore, afterEngine)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("fail-closed 启动不得调用 Fake：%d", got)
	}
	if !p45HasRole(projAfter.RoleTemplates, "audit") {
		t.Fatalf("启动失败后仍应保留已停用 audit 在 RoleTemplates 供编辑/删除：%+v", projAfter.RoleTemplates)
	}
}

// TestP48CustomRoleDisableRemovesFirstEnabledAndAllDisabledFailClosed 覆盖自定义角色在启用角色排序中
// 的位置：停用三个内置角色后仅剩启用的自定义 audit 会被 open-workspace 选为 DefaultRole；
// 再停用 audit 后 RoleOptions 为空、新草稿不回退暗选、submit-input 沿用 fail-closed（零 run/Fake）。
func TestP48CustomRoleDisableRemovesFirstEnabledAndAllDisabledFailClosed(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	if err := p45Submit(t, env.b, p45Fields("audit", "唯一启用审计", "only enabled custom prompt", "read-only", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)); err != nil {
		t.Fatalf("创建自定义 audit: %v", err)
	}
	for _, id := range []string{"analyst", "coder", "reviewer"} {
		if err := p47Update(t, env.b, p47Fields(id, id+" 停用", id+" disabled prompt", "false", "user", ws)); err != nil {
			t.Fatalf("停用内置 %s 以测得自定义 firstEnabledRole: %v", id, err)
		}
	}
	if opts := ui.NewController(env.b).View().RoleOptions; !reflect.DeepEqual(opts, []string{"audit"}) {
		t.Fatalf("三个内置停用后 RoleOptions 应只剩启用的自定义 audit：%v", opts)
	}
	if err := env.b.Submit(ui.Command{Kind: "open-workspace", Workspace: ws}); err != nil {
		t.Fatalf("仅 audit 启用时 open-workspace: %v", err)
	}
	draftProj := env.b.Projection()
	draft := p2FindSession(t, draftProj, draftProj.ActiveSessionID)
	if draft.Frozen || draft.DefaultRole != "audit" {
		t.Fatalf("firstEnabledRole 应选择唯一启用的自定义 audit：%+v", draft)
	}

	disableFields := p45Fields("audit", "停用唯一审计", "disabled only custom prompt", "read-only", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)
	disableFields["enabled"] = "false"
	if err := p46Update(t, env.b, disableFields); err != nil {
		t.Fatalf("停用唯一启用的自定义 audit 应成功: %v", err)
	}
	proj := env.b.Projection()
	rt := p45FindRole(t, proj.RoleTemplates, "audit")
	if rt.Enabled || !rt.CustomEditable || rt.Name != "停用唯一审计" || rt.Source != "user" || !rt.Modified {
		t.Fatalf("全停用后 audit 应仍在 RoleTemplates 且 Enabled=false/CustomEditable=true：%+v", rt)
	}
	if opts := ui.NewController(env.b).View().RoleOptions; len(opts) != 0 {
		t.Fatalf("含自定义角色全停用后 RoleOptions 应为空：%v", opts)
	}
	if err := env.b.Submit(ui.Command{Kind: "open-workspace", Workspace: ws}); err != nil {
		t.Fatalf("全停用后 open-workspace 应允许（仅不暗选默认角色）: %v", err)
	}
	draftProj = env.b.Projection()
	draft = p2FindSession(t, draftProj, draftProj.ActiveSessionID)
	if draft.Frozen || draft.DefaultRole != "" {
		t.Fatalf("全停用后 firstEnabledRole 应为空、不暗选角色：%+v", draft)
	}
	if err := env.m3.SubmitInput("全停用（含自定义角色）后启动必须 fail-closed"); err == nil {
		t.Fatal("全停用（含自定义角色）后 submit-input 应 fail-closed 拒绝")
	}
	if len(env.f.eng.Projection().Runs) != 0 || env.fake.requestCount() != 0 {
		t.Fatalf("全停用（含自定义角色）启动失败不得创建 run/调用 Fake：runs=%d fake=%d",
			len(env.f.eng.Projection().Runs), env.fake.requestCount())
	}
}
