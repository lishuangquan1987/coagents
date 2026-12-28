package workbench_test

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/engine"
	"coagents/internal/roles"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

func p47Fields(role, name, prompt, enabled, scope, ws string) map[string]string {
	return map[string]string{
		"role": role, "workspace": ws, "scope": scope,
		"name": name, "prompt": prompt, "enabled": enabled,
	}
}

func p47Update(t *testing.T, b *workbench.Backend, fields map[string]string) error {
	t.Helper()
	return b.Submit(ui.Command{Kind: "update-builtin-role-template", Fields: fields})
}

func p47Restore(t *testing.T, b *workbench.Backend, role, scope, ws string) error {
	t.Helper()
	return b.Submit(ui.Command{Kind: "restore-role-default", Fields: map[string]string{
		"role": role, "scope": scope, "workspace": ws,
	}})
}

func p47AssertBuiltinDeclPreserved(t *testing.T, stage string, base roles.Template, loaded roles.Template,
	wantName, wantPrompt string, wantDisabled bool) {
	t.Helper()
	want := base.Decl
	want.Name = wantName
	want.Prompt = wantPrompt
	want.Disabled = wantDisabled
	if !reflect.DeepEqual(loaded.Decl, want) {
		t.Fatalf("%s：内置角色仅应替换 Name/Prompt/Disabled，其余高级字段必须保留：\ngot=%+v\nwant=%+v", stage, loaded.Decl, want)
	}
}

// TestP47BuiltinTemplateEditUserReviewerPreservesFieldsAndRestart 覆盖无 override 的 builtin reviewer
// 在 user 层编辑 Name/Prompt/Disabled：只写用户层，保留 Reviewer 的 Description/Approval/Schema/Owns/
// Members/Sandbox/ID，重启可读，Projection/Enabled/RoleOptions 更新，restore 默认恢复初始启用模板；
// 零 Engine/旧 run/Fake 副作用。
func TestP47BuiltinTemplateEditUserReviewerPreservesFieldsAndRestart(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	base, err := roles.Load("reviewer", env.globalDir, ws)
	if err != nil {
		t.Fatalf("fixture roles.Load(reviewer): %v", err)
	}
	if base.Source != "builtin" || base.Decl.Schema != "review" || base.Decl.Sandbox != "read-only" {
		t.Fatalf("夹具前提：reviewer 应为 builtin 且带 schema=review/read-only：%+v", base.Decl)
	}
	beforeProj := env.b.Projection()
	rtBefore := p45FindRole(t, beforeProj.RoleTemplates, "reviewer")
	origMembers := append([]ui.RoleMemberSummary(nil), rtBefore.Members...)
	if !p46HasString(ui.NewController(env.b).View().RoleOptions, "reviewer") {
		t.Fatal("夹具前提：初始 RoleOptions 应含 reviewer")
	}
	beforeEngine := env.f.eng.Projection()
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("夹具前提：Fake 应 0 调用：%d", got)
	}

	newName := "审核者（改）"
	newPrompt := "新的审核者提示词：\n保留 ''' 三引号与 \"双引号\"。"
	if err := p47Update(t, env.b, p47Fields("reviewer", " 审核者（改） ", newPrompt, "false", "user", ws)); err != nil {
		t.Fatalf("user 编辑 builtin reviewer 应成功: %v", err)
	}
	userPath := p45RoleFile(env.globalDir, ws, "user", "reviewer")
	wsPath := p45RoleFile(env.globalDir, ws, "workspace", "reviewer")
	if _, statErr := os.Stat(userPath); statErr != nil {
		t.Fatalf("user scope 应写用户层 reviewer.toml：%v", statErr)
	}
	if _, statErr := os.Stat(wsPath); !os.IsNotExist(statErr) {
		t.Fatalf("user scope 不得写工作区层 reviewer.toml：%v", statErr)
	}
	loaded, err := roles.Load("reviewer", env.globalDir, ws)
	if err != nil {
		t.Fatalf("roles.Load(updated reviewer): %v", err)
	}
	if loaded.Source != "user" || !loaded.Modified {
		t.Fatalf("user override 应生效为 Source=user/Modified=true：source=%s modified=%v", loaded.Source, loaded.Modified)
	}
	p47AssertBuiltinDeclPreserved(t, "user update", base, loaded, newName, newPrompt, true)

	proj := env.b.Projection()
	rt := p45FindRole(t, proj.RoleTemplates, "reviewer")
	if rt.Name != newName || rt.Prompt != newPrompt || rt.Enabled || rt.Source != "user" || !rt.Modified ||
		rt.Error != "" || rt.Sandbox != "read-only" || !rt.MembersEditable || rt.CustomEditable ||
		!reflect.DeepEqual(rt.Members, origMembers) {
		t.Fatalf("user 更新后 Projection reviewer 摘要不符：%+v", rt)
	}
	if rtBefore.Source != "builtin" || !rtBefore.Enabled {
		t.Fatalf("夹具前提：更新前 reviewer 应为启用 builtin：%+v", rtBefore)
	}
	opts := ui.NewController(env.b).View().RoleOptions
	if p46HasString(opts, "reviewer") {
		t.Fatalf("停用 reviewer 后 RoleOptions 不应含它：%v", opts)
	}
	if !p46HasString(opts, "analyst") || !p46HasString(opts, "coder") {
		t.Fatalf("停用 reviewer 不应影响其它内置角色选项：%v", opts)
	}
	if afterEngine := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, afterEngine) {
		t.Fatalf("内置模板 update 不得改 Engine 投影：before=%+v after=%+v", beforeEngine, afterEngine)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("内置模板 update 不得调用 Fake：%d", got)
	}

	b2 := p46NewRestartBackend(t, env)
	rt2 := p45FindRole(t, b2.Projection().RoleTemplates, "reviewer")
	if rt2.Name != newName || rt2.Prompt != newPrompt || rt2.Enabled || rt2.Source != "user" || !rt2.Modified ||
		!reflect.DeepEqual(rt2.Members, origMembers) || rt2.Sandbox != "read-only" {
		t.Fatalf("重启后 reviewer 摘要不符：%+v", rt2)
	}
	if p46HasString(ui.NewController(b2).View().RoleOptions, "reviewer") {
		t.Fatalf("重启后停用 reviewer 仍不应在 RoleOptions：%v", ui.NewController(b2).View().RoleOptions)
	}
	loaded2, err := roles.Load("reviewer", env.globalDir, ws)
	if err != nil {
		t.Fatalf("重启 roles.Load(reviewer): %v", err)
	}
	p47AssertBuiltinDeclPreserved(t, "restart", base, loaded2, newName, newPrompt, true)

	// 既有 restore-role-default 恢复默认：删 user override，回到 builtin 启用 Name/Prompt 与完整高级字段。
	if err := p47Restore(t, env.b, "reviewer", "", ws); err != nil {
		t.Fatalf("restore-role-default reviewer: %v", err)
	}
	if _, statErr := os.Stat(userPath); !os.IsNotExist(statErr) {
		t.Fatalf("restore 后 user reviewer.toml 应删除：%v", statErr)
	}
	restored := p45FindRole(t, env.b.Projection().RoleTemplates, "reviewer")
	if !reflect.DeepEqual(restored, rtBefore) {
		t.Fatalf("restore 后 reviewer 应回到初始 builtin 摘要：\nrestored=%+v\nbefore=%+v", restored, rtBefore)
	}
	if !p46HasString(ui.NewController(env.b).View().RoleOptions, "reviewer") {
		t.Fatalf("restore 后 RoleOptions 应重新含 reviewer：%v", ui.NewController(env.b).View().RoleOptions)
	}
	if afterEngine := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, afterEngine) {
		t.Fatalf("restore 默认不得改 Engine 投影：before=%+v after=%+v", beforeEngine, afterEngine)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("restore 默认不得调用 Fake：%d", got)
	}
}

// TestP47BuiltinTemplateEditWorkspaceCoderAndEffectiveScope 覆盖 workspace 层从 builtin coder 创建
// override；保留 Sandbox=workspace-write/Approval/Schema/Owns/Members/Desc，只写目标 ws；再以
// scope="" effective 更新仍写 workspace 层；重启可见；restore 删除工作区覆盖回 builtin。
func TestP47BuiltinTemplateEditWorkspaceCoderAndEffectiveScope(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	base, err := roles.Load("coder", env.globalDir, ws)
	if err != nil {
		t.Fatalf("fixture roles.Load(coder): %v", err)
	}
	if base.Source != "builtin" || base.Decl.Sandbox != "workspace-write" {
		t.Fatalf("夹具前提：coder 应为 builtin workspace-write：%+v", base.Decl)
	}
	rtBefore := p45FindRole(t, env.b.Projection().RoleTemplates, "coder")
	beforeEngine := env.f.eng.Projection()

	name1, prompt1 := "代码编写者（WS改）", "WS 代码编写者 prompt。"
	if err := p47Update(t, env.b, p47Fields("coder", name1, prompt1, "true", "workspace", ws)); err != nil {
		t.Fatalf("workspace 编辑 builtin coder 应成功: %v", err)
	}
	userPath := p45RoleFile(env.globalDir, ws, "user", "coder")
	wsPath := p45RoleFile(env.globalDir, ws, "workspace", "coder")
	if _, statErr := os.Stat(wsPath); statErr != nil {
		t.Fatalf("workspace scope 应写 ws/.coagents/roles/coder.toml：%v", statErr)
	}
	if _, statErr := os.Stat(userPath); !os.IsNotExist(statErr) {
		t.Fatalf("workspace scope 不得写用户层 coder.toml：%v", statErr)
	}
	loaded, err := roles.Load("coder", env.globalDir, ws)
	if err != nil {
		t.Fatalf("roles.Load(updated coder): %v", err)
	}
	if loaded.Source != "workspace" || !loaded.Modified || loaded.Decl.Sandbox != "workspace-write" ||
		loaded.Decl.Owns == nil || len(loaded.Decl.Owns) == 0 {
		t.Fatalf("workspace override 来源/高级字段不符：%+v source=%s", loaded.Decl, loaded.Source)
	}
	p47AssertBuiltinDeclPreserved(t, "workspace update", base, loaded, name1, prompt1, false)
	rt1 := p45FindRole(t, env.b.Projection().RoleTemplates, "coder")
	if rt1.Name != name1 || rt1.Prompt != prompt1 || !rt1.Enabled || rt1.Source != "workspace" || !rt1.Modified ||
		!reflect.DeepEqual(rt1.Members, rtBefore.Members) || !p46HasString(ui.NewController(env.b).View().RoleOptions, "coder") {
		t.Fatalf("workspace 更新后 Projection/RoleOptions 不符：rt=%+v opts=%v", rt1, ui.NewController(env.b).View().RoleOptions)
	}

	// scope="" effective：当前生效来源 workspace → 写工作区层，不写用户层。
	name2, prompt2 := "代码编写者（Effective）", "effective scope 新 prompt。"
	if err := p47Update(t, env.b, p47Fields("coder", name2, prompt2, "true", "", ws)); err != nil {
		t.Fatalf("effective scope 编辑 builtin coder 应成功: %v", err)
	}
	if _, statErr := os.Stat(userPath); !os.IsNotExist(statErr) {
		t.Fatalf("effective 解析到 workspace 后不得写用户层：%v", statErr)
	}
	loadedEff, _ := roles.Load("coder", env.globalDir, ws)
	if loadedEff.Source != "workspace" {
		t.Fatalf("effective 更新后仍应 Source=workspace：%s", loadedEff.Source)
	}
	p47AssertBuiltinDeclPreserved(t, "effective update", base, loadedEff, name2, prompt2, false)
	rtEff := p45FindRole(t, env.b.Projection().RoleTemplates, "coder")
	if rtEff.Name != name2 || rtEff.Prompt != prompt2 || rtEff.Source != "workspace" || !rtEff.Enabled {
		t.Fatalf("effective 更新后 Projection coder 不符：%+v", rtEff)
	}

	b2 := p46NewRestartBackend(t, env)
	rt2 := p45FindRole(t, b2.Projection().RoleTemplates, "coder")
	if rt2.Name != name2 || rt2.Prompt != prompt2 || rt2.Source != "workspace" || !rt2.Enabled ||
		rt2.Sandbox != "workspace-write" || !reflect.DeepEqual(rt2.Members, rtBefore.Members) {
		t.Fatalf("重启后 workspace coder 摘要不符：%+v", rt2)
	}
	if err := p47Restore(t, env.b, "coder", "", ws); err != nil {
		t.Fatalf("restore coder effective: %v", err)
	}
	if _, statErr := os.Stat(wsPath); !os.IsNotExist(statErr) {
		t.Fatalf("restore 后工作区 coder.toml 应删除：%v", statErr)
	}
	restored := p45FindRole(t, env.b.Projection().RoleTemplates, "coder")
	if !reflect.DeepEqual(restored, rtBefore) {
		t.Fatalf("restore 后 coder 应回到初始 builtin 摘要：\nrestored=%+v\nbefore=%+v", restored, rtBefore)
	}
	if afterEngine := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, afterEngine) {
		t.Fatalf("workspace/effective update/restore 不得改 Engine 投影：before=%+v after=%+v", beforeEngine, afterEngine)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("workspace/effective update/restore 不得调用 Fake：%d", got)
	}
}

// TestP47BuiltinTemplateEditPreservesExplicitMembersAndAdvancedOverride 覆盖已有 user override（显式
// 两成员、从 builtin 继承 Schema=review/Owns/Desc/Sandbox/Approval）的内置 reviewer：update 模板只换
// Name/Prompt/Disabled，成员/高级字段原样保留，effective 空 scope 命中 user，重启可见；零 Engine/Fake。
func TestP47BuiltinTemplateEditPreservesExplicitMembersAndAdvancedOverride(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	members := `[{"localId":"r1","agent":"inst-a","model":"m-b"},{"localId":"r2","agent":"inst-b","model":"m-c"}]`
	if err := env.b.Submit(p7SetMembers("reviewer", "user", ws, members)); err != nil {
		t.Fatalf("准备 reviewer 显式两成员 user override: %v", err)
	}
	baseOverride, err := roles.Load("reviewer", env.globalDir, ws)
	if err != nil {
		t.Fatalf("roles.Load(reviewer override): %v", err)
	}
	if baseOverride.Source != "user" || len(baseOverride.Decl.Members) != 2 || baseOverride.Decl.Schema != "review" {
		t.Fatalf("夹具前提：reviewer override 应含两成员与 schema=review：%+v source=%s", baseOverride.Decl, baseOverride.Source)
	}
	rtBefore := p45FindRole(t, env.b.Projection().RoleTemplates, "reviewer")
	beforeMembers := append([]ui.RoleMemberSummary(nil), rtBefore.Members...)
	beforeEngine := env.f.eng.Projection()

	newName, newPrompt := "成员保留审核者", "模板新 prompt，保留既有 [[member]]。"
	if err := p47Update(t, env.b, p47Fields("reviewer", newName, newPrompt, "false", "", ws)); err != nil {
		t.Fatalf("effective user override 编辑 builtin reviewer 应成功: %v", err)
	}
	userPath := p45RoleFile(env.globalDir, ws, "user", "reviewer")
	wsPath := p45RoleFile(env.globalDir, ws, "workspace", "reviewer")
	if _, statErr := os.Stat(userPath); statErr != nil {
		t.Fatalf("effective=user 应更新用户层 reviewer.toml：%v", statErr)
	}
	if _, statErr := os.Stat(wsPath); !os.IsNotExist(statErr) {
		t.Fatalf("effective=user 不得写工作区层 reviewer.toml：%v", statErr)
	}
	loaded, err := roles.Load("reviewer", env.globalDir, ws)
	if err != nil {
		t.Fatalf("roles.Load(updated override): %v", err)
	}
	if loaded.Source != "user" {
		t.Fatalf("effective=user override 应 Source=user：%s", loaded.Source)
	}
	p47AssertBuiltinDeclPreserved(t, "members-preserved update", baseOverride, loaded, newName, newPrompt, true)
	rt := p45FindRole(t, env.b.Projection().RoleTemplates, "reviewer")
	if rt.Name != newName || rt.Prompt != newPrompt || rt.Enabled || rt.Source != "user" || !rt.Modified ||
		!reflect.DeepEqual(rt.Members, beforeMembers) || !rt.MembersEditable || rt.CustomEditable {
		t.Fatalf("成员保留 update 后 Projection reviewer 不符：%+v", rt)
	}
	if !strings.Contains(loaded.Decl.Members[0].Agent, "inst-a") || loaded.Decl.Members[1].Agent != "inst-b" {
		t.Fatalf("显式成员实例必须保留：%+v", loaded.Decl.Members)
	}
	if afterEngine := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, afterEngine) {
		t.Fatalf("成员保留 update 不得改 Engine 投影：before=%+v after=%+v", beforeEngine, afterEngine)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("成员保留 update 不得调用 Fake：%d", got)
	}
	b2 := p46NewRestartBackend(t, env)
	rt2 := p45FindRole(t, b2.Projection().RoleTemplates, "reviewer")
	if rt2.Name != newName || rt2.Prompt != newPrompt || rt2.Enabled || !reflect.DeepEqual(rt2.Members, beforeMembers) {
		t.Fatalf("重启后成员保留 reviewer 摘要不符：%+v", rt2)
	}
	if !p46HasString(ui.NewController(b2).View().RoleOptions, "analyst") || p46HasString(ui.NewController(b2).View().RoleOptions, "reviewer") {
		t.Fatalf("重启后 RoleOptions 不应含 disabled reviewer、仍含其它启用角色：%v", ui.NewController(b2).View().RoleOptions)
	}
}

// TestP47BuiltinTemplateDisableReenableAllDisabledAndFirstEnabledDraft 覆盖停用/重新启用循环与全停用：
// disabled 角色仍在 RoleTemplates（Enabled=false、可编辑/恢复），RoleOptions 过滤；新 open-workspace 草稿
// DefaultRole 取 firstEnabledRole（停用 analyst→coder；重新启用→analyst；全停用→空且启动 fail-closed）；
// restore 全部默认后回到全启用初始模板。
func TestP47BuiltinTemplateDisableReenableAllDisabledAndFirstEnabledDraft(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	if opts := ui.NewController(env.b).View().RoleOptions; !reflect.DeepEqual(opts, []string{"analyst", "coder", "reviewer"}) {
		t.Fatalf("夹具前提：初始 RoleOptions 应为三个内置角色：%v", opts)
	}

	if err := p47Update(t, env.b, p47Fields("analyst", "停用的分析师", "disabled analyst prompt", "false", "user", ws)); err != nil {
		t.Fatalf("停用 analyst 应成功: %v", err)
	}
	proj := env.b.Projection()
	rt := p45FindRole(t, proj.RoleTemplates, "analyst")
	if rt.Enabled || rt.Name != "停用的分析师" || rt.Prompt != "disabled analyst prompt" ||
		!rt.MembersEditable || rt.CustomEditable || rt.Source != "user" || !rt.Modified {
		t.Fatalf("停用后 analyst 应仍在 RoleTemplates 且可编辑/停用标记：%+v", rt)
	}
	opts := ui.NewController(env.b).View().RoleOptions
	if reflect.DeepEqual(opts, []string{"coder", "reviewer"}) == false {
		t.Fatalf("停用 analyst 后 RoleOptions 应为 coder/reviewer：%v", opts)
	}
	if err := env.b.Submit(ui.Command{Kind: "open-workspace", Workspace: ws}); err != nil {
		t.Fatalf("停用 analyst 后 open-workspace: %v", err)
	}
	draftProj := env.b.Projection()
	draft := p2FindSession(t, draftProj, draftProj.ActiveSessionID)
	if draft.Frozen || draft.DefaultRole != "coder" {
		t.Fatalf("firstEnabledRole 应跳过停用 analyst 选择 coder：%+v", draft)
	}

	if err := p47Update(t, env.b, p47Fields("analyst", "重新启用的分析师", "re-enabled analyst prompt", "true", "user", ws)); err != nil {
		t.Fatalf("重新启用 analyst 应成功: %v", err)
	}
	rt = p45FindRole(t, env.b.Projection().RoleTemplates, "analyst")
	if !rt.Enabled || rt.Name != "重新启用的分析师" || rt.Prompt != "re-enabled analyst prompt" ||
		!p46HasString(ui.NewController(env.b).View().RoleOptions, "analyst") {
		t.Fatalf("重新启用后 analyst 摘要/RoleOptions 不符：rt=%+v opts=%v", rt, ui.NewController(env.b).View().RoleOptions)
	}
	if err := env.b.Submit(ui.Command{Kind: "open-workspace", Workspace: ws}); err != nil {
		t.Fatalf("重新启用后 open-workspace: %v", err)
	}
	draftProj = env.b.Projection()
	draft = p2FindSession(t, draftProj, draftProj.ActiveSessionID)
	if draft.DefaultRole != "analyst" {
		t.Fatalf("重新启用 analyst 后新草稿应回到首个启用 analyst：%+v", draft)
	}

	// 全停用三个内置角色：允许成功；仍在 RoleTemplates/Enabled=false；RoleOptions 空；新草稿默认角色为空。
	for _, id := range []string{"analyst", "coder", "reviewer"} {
		if err := p47Update(t, env.b, p47Fields(id, id+" disabled", id+" disabled prompt", "false", "user", ws)); err != nil {
			t.Fatalf("全停用步骤 disable %s 应成功: %v", id, err)
		}
	}
	proj = env.b.Projection()
	for _, id := range []string{"analyst", "coder", "reviewer"} {
		rt := p45FindRole(t, proj.RoleTemplates, id)
		if rt.Enabled || !rt.MembersEditable || rt.CustomEditable || rt.Source != "user" || !rt.Modified {
			t.Fatalf("全停用后 %s 仍应在 RoleTemplates 且 Enabled=false/可恢复：%+v", id, rt)
		}
	}
	if opts := ui.NewController(env.b).View().RoleOptions; len(opts) != 0 {
		t.Fatalf("全停用后 RoleOptions 应为空：%v", opts)
	}
	if err := env.b.Submit(ui.Command{Kind: "open-workspace", Workspace: ws}); err != nil {
		t.Fatalf("全停用后 open-workspace 应允许（仅不暗选默认角色）: %v", err)
	}
	draftProj = env.b.Projection()
	draft = p2FindSession(t, draftProj, draftProj.ActiveSessionID)
	if draft.DefaultRole != "" {
		t.Fatalf("全停用时 firstEnabledRole 应为空，不暗选角色：%+v", draft)
	}
	if err := env.m3.SubmitInput("全停用后启动必须 fail-closed"); err == nil {
		t.Fatal("全停用后 submit-input 应 fail-closed 拒绝")
	}
	if len(env.f.eng.Projection().Runs) != 0 || env.fake.requestCount() != 0 {
		t.Fatalf("全停用启动失败不得创建 run/调用 Fake：runs=%d fake=%d", len(env.f.eng.Projection().Runs), env.fake.requestCount())
	}

	// 恢复三个内置角色默认：回到启用、初始 Name/Prompt、builtin Source；RoleOptions 与 firstEnabled 恢复。
	for _, id := range []string{"analyst", "coder", "reviewer"} {
		if err := p47Restore(t, env.b, id, "", ws); err != nil {
			t.Fatalf("全停用后 restore %s: %v", id, err)
		}
	}
	proj = env.b.Projection()
	for _, id := range []string{"analyst", "coder", "reviewer"} {
		rt := p45FindRole(t, proj.RoleTemplates, id)
		if !rt.Enabled || rt.Source != "builtin" || rt.Modified {
			t.Fatalf("restore 后 %s 应回到启用 builtin：%+v", id, rt)
		}
	}
	if opts := ui.NewController(env.b).View().RoleOptions; !reflect.DeepEqual(opts, []string{"analyst", "coder", "reviewer"}) {
		t.Fatalf("restore 全部默认后 RoleOptions 应恢复全启用：%v", opts)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("停用/恢复全程不得调用 Fake：%d", got)
	}
}

// TestP47BuiltinTemplateEditLeavesFrozenSessionAndOldRunUnchanged 用真实 fake runner 以默认 analyst
// 启动并完成旧 run 后，编辑内置 analyst 模板（改名/Prompt/停用）与 coder Prompt：Engine 投影/冻结
// FrozenRules/旧 run 逐字段不变、Fake 请求不变；Backend Projection 摘要更新且恢复默认后仍不变。
func TestP47BuiltinTemplateEditLeavesFrozenSessionAndOldRunUnchanged(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	baseAnalyst, err := roles.Load("analyst", env.globalDir, ws)
	if err != nil {
		t.Fatalf("roles.Load(analyst): %v", err)
	}
	if err := env.m3.OpenWorkspace(ws); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if err := env.m3.SubmitInput("P47 冻结内置 analyst 旧会话"); err != nil {
		t.Fatalf("启动冻结 analyst 旧会话: %v", err)
	}
	runID, runState := p2CurrentRun(t, env.f, "ws-1")
	step := p2StepByKind(t, runState, engine.StepKindInitial)
	p2WaitStep(t, env.f, runID, step.ID, engine.StepDone)
	engineBefore := env.f.eng.Projection()
	sessBefore, ok := engineBefore.Sessions["ws-1"]
	if !ok || !sessBefore.Frozen || sessBefore.DefaultRole != "analyst" || len(sessBefore.RunIDs) == 0 {
		t.Fatalf("夹具前提：ws-1 应为冻结 analyst 旧会话：%+v", engineBefore.Sessions)
	}
	var oldFrozenPrompt string
	for _, r := range sessBefore.FrozenRules.Roles {
		if string(r.Member) == "analyst.analyst" {
			oldFrozenPrompt = r.Prompt
			break
		}
	}
	if oldFrozenPrompt != baseAnalyst.Decl.Prompt {
		t.Fatalf("夹具前提：冻结 analyst.analyst prompt 应等于内置默认 prompt：got=%q", oldFrozenPrompt)
	}
	beforeRequests := env.fake.requests()
	if len(beforeRequests) != 1 {
		t.Fatalf("夹具前提：旧 run 应调用 Fake 1 次：%d", len(beforeRequests))
	}
	beforeEngine := engineBefore
	newPrompt := "新的已编辑 analyst 模板 prompt（不应影响冻结旧会话）。"
	if err := p47Update(t, env.b, p47Fields("analyst", "已编辑分析师", newPrompt, "false", "user", ws)); err != nil {
		t.Fatalf("编辑已冻结会话使用的 builtin analyst 模板应成功: %v", err)
	}
	if err := p47Update(t, env.b, p47Fields("coder", "已编辑编码者", "新的 coder 模板 prompt。", "true", "user", ws)); err != nil {
		t.Fatalf("编辑 coder 模板应成功: %v", err)
	}
	if after := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, after) {
		t.Fatalf("内置模板编辑不得改冻结会话/旧 run/Engine 投影：\nbefore=%+v\nafter=%+v", beforeEngine, after)
	}
	gotRequests := env.fake.requests()
	if len(gotRequests) != 1 || gotRequests[0].SessionID != beforeRequests[0].SessionID ||
		gotRequests[0].MemberID != beforeRequests[0].MemberID || gotRequests[0].RunID != beforeRequests[0].RunID ||
		gotRequests[0].Prompt != beforeRequests[0].Prompt || gotRequests[0].Role.Prompt != baseAnalyst.Decl.Prompt {
		t.Fatalf("内置模板编辑不得新增/改写 Fake 请求：before=%+v after=%+v", beforeRequests, gotRequests)
	}
	proj := env.b.Projection()
	rt := p45FindRole(t, proj.RoleTemplates, "analyst")
	if rt.Name != "已编辑分析师" || rt.Prompt != newPrompt || rt.Enabled || rt.Source != "user" || !rt.Modified {
		t.Fatalf("模板编辑后 Backend Projection analyst 摘要不符：%+v", rt)
	}
	if !strings.Contains(oldFrozenPrompt, "需求分析师") {
		t.Fatalf("夹具前提：旧冻结 prompt 应为默认 analyst prompt：%q", oldFrozenPrompt)
	}
	if err := p47Restore(t, env.b, "analyst", "", ws); err != nil {
		t.Fatalf("restore analyst 默认: %v", err)
	}
	if after := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, after) {
		t.Fatalf("restore 内置模板不得改冻结会话/旧 run/Engine 投影：\nbefore=%+v\nafter=%+v", beforeEngine, after)
	}
	if got := env.fake.requestCount(); got != 1 {
		t.Fatalf("内置模板 update/restore 不得调用 Fake 新增请求：%d", got)
	}
}
