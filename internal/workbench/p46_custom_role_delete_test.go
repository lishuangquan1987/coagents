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
	"coagents/internal/workbench"
)

func p46Delete(t *testing.T, b *workbench.Backend, fields map[string]string) error {
	t.Helper()
	return b.Submit(ui.Command{Kind: "delete-role-template", Fields: fields})
}

func p46DeleteFields(role, scope, ws string) map[string]string {
	return map[string]string{"role": role, "workspace": ws, "scope": scope}
}

// TestP46DeleteCustomRoleScopesAndRestart 覆盖 user/workspace 两 scope 合法删除：仅目标层自定义文件删除，
// 其它角色/其它层字节不变，Projection 与 RoleOptions 立即移除、重启仍无；零 Engine/Fake 调用。
func TestP46DeleteCustomRoleScopesAndRestart(t *testing.T) {
	for _, scope := range []string{"user", "workspace"} {
		t.Run(scope, func(t *testing.T) {
			env := p45NewEnv(t)
			ws := env.f.repo
			targetPath := p46WriteRoleAtScope(t, env.globalDir, ws, scope, "audit", p46AdvancedAuditTOML)
			p46WriteRoleAtScope(t, env.globalDir, ws, scope, "other", p46SimpleRoleTOML("other", "Other Role", "other prompt"))
			p46WriteRoleAtScope(t, env.globalDir, ws, "user", "keep", p46KeepRoleTOML)
			p46WriteRoleAtScope(t, env.globalDir, ws, "workspace", "keep", p46KeepRoleTOML)
			otherLayerAudit := p45RoleFile(env.globalDir, ws, map[string]string{"user": "workspace", "workspace": "user"}[scope], "audit")

			beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
			if _, ok := beforeFiles[targetPath]; !ok {
				t.Fatalf("夹具前提：目标文件不在快照中：%s", targetPath)
			}
			if _, statErr := os.Stat(otherLayerAudit); !os.IsNotExist(statErr) {
				t.Fatalf("夹具前提：另一层不应存在 audit: %v", statErr)
			}
			beforeProj := env.b.Projection()
			rtBefore := p45FindRole(t, beforeProj.RoleTemplates, "audit")
			if rtBefore.Source != scope || !rtBefore.CustomEditable || rtBefore.Error != "" {
				t.Fatalf("删除前 audit 摘要不符：%+v", rtBefore)
			}
			if !p46HasString(ui.NewController(env.b).View().RoleOptions, "audit") {
				t.Fatal("删除前 RoleOptions 应包含 audit")
			}
			beforeEngine := env.f.eng.Projection()
			if got := env.fake.requestCount(); got != 0 {
				t.Fatalf("夹具前提：未启动会话前 Fake 应 0 调用：%d", got)
			}

			if err := p46Delete(t, env.b, p46DeleteFields("audit", scope, ws)); err != nil {
				t.Fatalf("删除 %s audit 应成功: %v", scope, err)
			}
			if _, statErr := os.Stat(targetPath); !os.IsNotExist(statErr) {
				t.Fatalf("成功后目标文件应删除：%s err=%v", targetPath, statErr)
			}
			if _, statErr := os.Stat(otherLayerAudit); !os.IsNotExist(statErr) {
				t.Fatalf("删除不得在另一层创建/残留 audit：%v", statErr)
			}
			afterFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
			wantFiles := make(map[string]string, len(beforeFiles)-1)
			for p, raw := range beforeFiles {
				if p != targetPath {
					wantFiles[p] = raw
				}
			}
			if !reflect.DeepEqual(afterFiles, wantFiles) {
				t.Fatalf("删除只应移除目标 audit 文件，其它角色/层字节不得变：\nbefore=%v\nafter=%v", wantFiles, afterFiles)
			}
			if loaded, lerr := roles.Load("audit", env.globalDir, ws); lerr == nil {
				t.Fatalf("删除后 roles.Load(audit) 不应成功读取自定义模板：%+v", loaded)
			}
			for _, tpl := range mustLoadAllRoles(t, env.globalDir, ws) {
				if tpl.Decl.ID == "audit" {
					t.Fatalf("删除后 LoadAll 不应再列 audit：%+v", tpl)
				}
			}

			afterProj := env.b.Projection()
			if p45HasRole(afterProj.RoleTemplates, "audit") {
				t.Fatalf("删除后 Projection 不应再含 audit：%+v", afterProj.RoleTemplates)
			}
			if p46HasString(ui.NewController(env.b).View().RoleOptions, "audit") {
				t.Fatalf("删除后 RoleOptions 不应再含 audit：%v", ui.NewController(env.b).View().RoleOptions)
			}
			if !p45HasRole(afterProj.RoleTemplates, "other") || !p45HasRole(afterProj.RoleTemplates, "keep") {
				t.Fatalf("删除 audit 不得影响其它角色：%+v", afterProj.RoleTemplates)
			}
			if afterEngine := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, afterEngine) {
				t.Fatalf("角色模板 delete 不得修改 Engine 投影/冻结会话/旧 run：\nbefore=%+v\nafter=%+v", beforeEngine, afterEngine)
			}
			if got := env.fake.requestCount(); got != 0 {
				t.Fatalf("角色模板 delete 不得调用 Fake：%d", got)
			}

			b2 := p46NewRestartBackend(t, env)
			rt2 := b2.Projection().RoleTemplates
			if p45HasRole(rt2, "audit") || !p45HasRole(rt2, "other") || !p45HasRole(rt2, "keep") {
				t.Fatalf("重启后仅 audit 应消失、其它角色保留：%+v", rt2)
			}
			if p46HasString(ui.NewController(b2).View().RoleOptions, "audit") {
				t.Fatalf("重启后 RoleOptions 不应含已删除 audit：%v", ui.NewController(b2).View().RoleOptions)
			}
		})
	}
}

func mustLoadAllRoles(t *testing.T, globalDir, ws string) []roles.Template {
	t.Helper()
	all, err := roles.LoadAll(globalDir, ws)
	if err != nil {
		t.Fatalf("roles.LoadAll: %v", err)
	}
	return all
}

// TestP46DeleteCustomRoleRejectsInvalidMatrix 覆盖 delete-role-template 非法矩阵：未知字段、内置/不存在/
// 错 scope/legacy 跨层遮蔽、缺 globalDir/workspace 未打开等均拒绝且零文件删除/零缓存污染/零 Engine。
func TestP46DeleteCustomRoleRejectsInvalidMatrix(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	p46WriteRoleAtScope(t, env.globalDir, ws, "user", "userrole", p46SimpleRoleTOML("userrole", "User Role", "user prompt"))
	p46WriteRoleAtScope(t, env.globalDir, ws, "workspace", "wsrole", p46SimpleRoleTOML("wsrole", "WS Role", "ws prompt"))
	p46WriteRoleAtScope(t, env.globalDir, ws, "user", "other", p46SimpleRoleTOML("other", "Other", "other prompt"))
	crossRaw := p46SimpleRoleTOML("cross", "Cross Role", "cross prompt")
	p46WriteRoleAtScope(t, env.globalDir, ws, "user", "cross", crossRaw)
	p46WriteRoleAtScope(t, env.globalDir, ws, "workspace", "cross", strings.Replace(crossRaw, `name = "Cross Role"`, `name = "Cross WS"`, 1))
	p46WriteRoleAtScope(t, env.globalDir, ws, "user", "keep", p46KeepRoleTOML)
	p46WriteRoleAtScope(t, env.globalDir, ws, "workspace", "keep", p46KeepRoleTOML)

	beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
	beforeProj := env.b.Projection()
	beforeEngine := env.f.eng.Projection()
	beforeFake := env.fake.requestCount()
	type badCase struct {
		name   string
		fields map[string]string
		want   string
	}
	cases := []badCase{
		{name: "unknown field name", fields: func() map[string]string {
			f := p46DeleteFields("userrole", "user", ws)
			f["name"] = "x"
			return f
		}(), want: "未知字段"},
		{name: "unknown field members", fields: func() map[string]string {
			f := p46DeleteFields("userrole", "user", ws)
			f["members"] = "[]"
			return f
		}(), want: "未知字段"},
		{name: "role ID uppercase", fields: p46DeleteFields("Userrole", "user", ws), want: "ID"},
		{name: "role ID starts with digit", fields: p46DeleteFields("1userrole", "user", ws), want: "ID"},
		{name: "role ID contains dot", fields: p46DeleteFields("user.role", "user", ws), want: "ID"},
		{name: "role ID empty", fields: p46DeleteFields(" ", "user", ws), want: "ID"},
		{name: "builtin analyst", fields: p46DeleteFields("analyst", "user", ws), want: "内置"},
		{name: "builtin coder", fields: p46DeleteFields("coder", "user", ws), want: "内置"},
		{name: "builtin reviewer", fields: p46DeleteFields("reviewer", "user", ws), want: "内置"},
		{name: "nonexistent custom", fields: p46DeleteFields("ghost", "user", ws), want: "不存在"},
		{name: "scope empty", fields: p46DeleteFields("userrole", "", ws), want: "scope"},
		{name: "scope invalid", fields: p46DeleteFields("userrole", "global", ws), want: "scope"},
		{name: "user target via workspace scope", fields: p46DeleteFields("userrole", "workspace", ws), want: "scope"},
		{name: "workspace target via user scope", fields: p46DeleteFields("wsrole", "user", ws), want: "scope"},
		{name: "legacy cross-layer mask", fields: p46DeleteFields("cross", "workspace", ws), want: "手工清理"},
		{name: "workspace scope missing workspace", fields: p46DeleteFields("wsrole", "workspace", ""), want: "workspace"},
		{name: "workspace not opened", fields: func() map[string]string {
			f := p46DeleteFields("userrole", "workspace", ws)
			f["workspace"] = ws + "-not-opened"
			return f
		}(), want: "尚未打开"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := p46Delete(t, env.b, tc.fields)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("非法 delete 应拒绝且包含 %q，实际: %v", tc.want, err)
			}
			if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
				t.Fatalf("失败 delete 不得删除/改动任何角色文件：\nbefore=%v\nafter=%v", beforeFiles, got)
			}
			if got := env.b.Projection(); !reflect.DeepEqual(beforeProj, got) {
				t.Fatalf("失败 delete 不得污染 Projection/缓存：\nbefore=%+v\nafter=%+v", beforeProj, got)
			}
			if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
				t.Fatalf("失败 delete 不得改 Engine 投影：before=%+v after=%+v", beforeEngine, got)
			}
			if got := env.fake.requestCount(); got != beforeFake {
				t.Fatalf("失败 delete 不得调用 Fake：before=%d after=%d", beforeFake, got)
			}
		})
	}

	t.Run("user scope without globalDir", func(t *testing.T) {
		bNoGlobal := p2Backend(t, env.f,
			workbench.WithWorkspaces(ws),
			workbench.WithMissionRef("refs/heads/main"),
		)
		err := p46Delete(t, bNoGlobal, p46DeleteFields("userrole", "user", ws))
		if err == nil || !strings.Contains(err.Error(), "全局角色目录") {
			t.Fatalf("无 globalDir 时 user delete 应拒绝并说明全局目录：%v", err)
		}
		if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
			t.Fatal("globalDir 缺失拒绝不得改动/删除任何角色文件")
		}
		if got := env.fake.requestCount(); got != beforeFake {
			t.Fatalf("globalDir 缺失拒绝不得调用 Fake：%d", got-beforeFake)
		}
	})
}

// TestP46DeleteRejectsCrossWorkspaceLegacyShadow 覆盖同名自定义角色位于另一个已知工作区：删除全局 user
// 文件会露出/改变 other 工作区角色的生效状态，必须拒绝、两个文件字节均不变、不改任何工作区。
func TestP46DeleteRejectsCrossWorkspaceLegacyShadow(t *testing.T) {
	env := p45NewEnv(t)
	repo := env.f.repo
	other := initTestRepo(t)
	bBoth := p2Backend(t, env.f,
		workbench.WithGlobalDir(env.globalDir),
		workbench.WithWorkspaces(repo, other),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDiscovery(p45DiscoveryProjection(env.instances)),
		workbench.WithDriverBoot(env.boot, env.instances),
	)
	userPath := p46WriteRoleAtScope(t, env.globalDir, repo, "user", "shadow", p46SimpleRoleTOML("shadow", "User Shadow", "user shadow prompt"))
	wsPath := p46WriteRoleAtScope(t, env.globalDir, other, "workspace", "shadow", p46SimpleRoleTOML("shadow", "Other WS Shadow", "other ws shadow prompt"))
	userBefore := mustReadTestFile(t, userPath)
	wsBefore := mustReadTestFile(t, wsPath)
	err := p46Delete(t, bBoth, p46DeleteFields("shadow", "user", repo))
	if err == nil || !strings.Contains(err.Error(), "其它已知工作区") || !strings.Contains(err.Error(), "手工清理") {
		t.Fatalf("删除 user shadow 遇其它工作区同名文件应拒绝并提示手工清理：%v", err)
	}
	if got := mustReadTestFile(t, userPath); got != userBefore {
		t.Fatalf("拒绝后 user shadow 文件字节不得改变：\nbefore=%q\nafter=%q", userBefore, got)
	}
	if got := mustReadTestFile(t, wsPath); got != wsBefore {
		t.Fatalf("拒绝后 other workspace shadow 文件字节不得改变：\nbefore=%q\nafter=%q", wsBefore, got)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("跨工作区拒绝不得调用 Fake：%d", got)
	}
}

// TestP46UpdateDeleteLeaveFrozenSessionAndOldRunUnchanged 用真实 fake runner 先以自定义只读角色 audit
// 启动并完成一次 run，冻结旧会话；随后 update audit+wsaudit 再 delete 二者：Engine 投影（含冻结
// FrozenRules/旧 run/Version）逐字段不变、Fake 不再被调用；模板 Projection 与 RoleOptions 却按新模板变化。
func TestP46UpdateDeleteLeaveFrozenSessionAndOldRunUnchanged(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	oldPrompt := "old frozen audit prompt"
	oldMembers := `[{"localId":"lead","agent":"inst-a","model":"m-b"}]`
	if err := p45Submit(t, env.b, p45Fields("audit", "旧冻结审计", oldPrompt, "read-only", "user", ws, oldMembers)); err != nil {
		t.Fatalf("创建待冻结 user audit: %v", err)
	}
	if err := p45Submit(t, env.b, p45Fields("wsaudit", "旧冻结 WS 审计", "old frozen ws prompt", "read-only", "workspace", ws, oldMembers)); err != nil {
		t.Fatalf("创建待冻结 workspace wsaudit: %v", err)
	}
	if err := env.m3.OpenWorkspace(ws); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if err := env.m3.SetDefaultRole("audit"); err != nil {
		t.Fatalf("SetDefaultRole(audit): %v", err)
	}
	if err := env.m3.SubmitInput("P46 冻结旧会话与旧 run"); err != nil {
		t.Fatalf("启动冻结自定义角色会话: %v", err)
	}
	runID, runState := p2CurrentRun(t, env.f, "ws-1")
	step := p2StepByKind(t, runState, engine.StepKindInitial)
	p2WaitStep(t, env.f, runID, step.ID, engine.StepDone)
	engineBefore := env.f.eng.Projection()
	sessBefore, ok := engineBefore.Sessions["ws-1"]
	if !ok || !sessBefore.Frozen || sessBefore.DefaultRole != "audit" || len(sessBefore.RunIDs) == 0 || sessBefore.CurrentRunID == "" {
		t.Fatalf("夹具前提：ws-1 应为冻结 audit 会话且有旧 run：%+v", engineBefore.Sessions)
	}
	var oldFrozen *agent.FrozenRole
	for i := range sessBefore.FrozenRules.Roles {
		r := &sessBefore.FrozenRules.Roles[i]
		if string(r.Member) == "audit.lead" {
			oldFrozen = r
			break
		}
	}
	if oldFrozen == nil || oldFrozen.Prompt != oldPrompt {
		t.Fatalf("夹具前提：冻结 rules 应含 audit.lead 旧 prompt %q：%+v", oldPrompt, sessBefore.FrozenRules.Roles)
	}
	beforeRequests := env.fake.requests()
	if len(beforeRequests) != 1 {
		t.Fatalf("夹具前提：旧 run 应调用 Fake 恰 1 次：%d", len(beforeRequests))
	}

	newMembers := `[{"localId":"lead","agent":"inst-b","model":"m-c"},{"localId":"helper","agent":"inst-a","model":""}]`
	if err := p46Update(t, env.b, p45Fields("audit", "新冻结审计", "new audit prompt", "read-only", "user", ws, newMembers)); err != nil {
		t.Fatalf("更新已冻结会话使用的 audit 模板应成功: %v", err)
	}
	if err := p46Update(t, env.b, p45Fields("wsaudit", "新冻结 WS 审计", "new ws prompt", "read-only", "workspace", ws, newMembers)); err != nil {
		t.Fatalf("更新已冻结会话同工作区的 wsaudit 模板应成功: %v", err)
	}
	if afterUpdate := env.f.eng.Projection(); !reflect.DeepEqual(engineBefore, afterUpdate) {
		t.Fatalf("update 模板不得改冻结会话/旧 run/Engine 投影：\nbefore=%+v\nafter=%+v", engineBefore, afterUpdate)
	}
	if got := env.fake.requests(); len(got) != 1 || got[0].SessionID != beforeRequests[0].SessionID ||
		got[0].MemberID != beforeRequests[0].MemberID || got[0].RunID != beforeRequests[0].RunID ||
		got[0].Prompt != beforeRequests[0].Prompt || got[0].Role.Prompt != beforeRequests[0].Role.Prompt {
		t.Fatalf("update 模板不得新增/改写 Fake 请求：before=%+v after=%+v", beforeRequests, got)
	}
	afterUpdateProj := env.b.Projection()
	if rt := p45FindRole(t, afterUpdateProj.RoleTemplates, "audit"); rt.Prompt != "new audit prompt" || rt.Name != "新冻结审计" {
		t.Fatalf("update 后 Backend 模板摘要应反映新值：%+v", rt)
	}
	if afterEngine := env.f.eng.Projection(); !reflect.DeepEqual(engineBefore, afterEngine) {
		t.Fatalf("模板摘要更新后 Engine 投影仍应不变：\nbefore=%+v\nafter=%+v", engineBefore, afterEngine)
	}

	if err := p46Delete(t, env.b, p46DeleteFields("audit", "user", ws)); err != nil {
		t.Fatalf("删除已冻结会话曾用的 user audit 模板应成功: %v", err)
	}
	if err := p46Delete(t, env.b, p46DeleteFields("wsaudit", "workspace", ws)); err != nil {
		t.Fatalf("删除已冻结会话同工作区的 wsaudit 模板应成功: %v", err)
	}
	if afterDelete := env.f.eng.Projection(); !reflect.DeepEqual(engineBefore, afterDelete) {
		t.Fatalf("delete 模板不得改冻结会话/旧 run/Engine 投影：\nbefore=%+v\nafter=%+v", engineBefore, afterDelete)
	}
	if got := env.fake.requests(); len(got) != 1 || got[0].SessionID != beforeRequests[0].SessionID ||
		got[0].MemberID != beforeRequests[0].MemberID || got[0].RunID != beforeRequests[0].RunID ||
		got[0].Prompt != beforeRequests[0].Prompt || got[0].Role.Prompt != beforeRequests[0].Role.Prompt {
		t.Fatalf("delete 模板不得新增/改写 Fake 请求：before=%+v after=%+v", beforeRequests, got)
	}
	afterDeleteProj := env.b.Projection()
	if p45HasRole(afterDeleteProj.RoleTemplates, "audit") || p45HasRole(afterDeleteProj.RoleTemplates, "wsaudit") {
		t.Fatalf("delete 后 Backend RoleTemplates 不应再含 audit/wsaudit：%+v", afterDeleteProj.RoleTemplates)
	}
	opts := ui.NewController(env.b).View().RoleOptions
	if p46HasString(opts, "audit") || p46HasString(opts, "wsaudit") {
		t.Fatalf("delete 后 RoleOptions 不应再含 audit/wsaudit：%v", opts)
	}
	// 旧冻结会话仍保留其冻结规则/默认角色/旧 run；只读快照不得因模板删除被“修正”。
	if len(afterDeleteProj.Sessions) == 0 {
		t.Fatal("Backend Projection 仍应保留旧会话快照供只读展示")
	}
}

// TestP46DeletedDraftDefaultRoleStartFailsClosedAndKeepsDraft 覆盖可选 Minor3 场景：未冻结草稿的
// DefaultRole 指向的自定义角色被删除后，下一次 start/submit-input 必须 fail-closed（零 Engine 启动、
// 零 Fake 调用），草稿保留未冻结与原 DefaultRole，不做本地回退/暗选其它角色。
func TestP46DeletedDraftDefaultRoleStartFailsClosedAndKeepsDraft(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	auditPath := p45RoleFile(env.globalDir, ws, "user", "audit")
	if err := p45Submit(t, env.b, p45Fields("audit", "待删默认角色", "draft default prompt", "read-only", "user", ws,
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
	if err := p46Delete(t, env.b, p46DeleteFields("audit", "user", ws)); err != nil {
		t.Fatalf("删除草稿当前默认自定义角色 audit 应成功（只改模板文件）: %v", err)
	}
	if _, statErr := os.Stat(auditPath); !os.IsNotExist(statErr) {
		t.Fatalf("删除后 audit 模板文件应不存在：%v", statErr)
	}
	if p45HasRole(env.b.Projection().RoleTemplates, "audit") {
		t.Fatalf("删除后 Backend RoleTemplates 不应含 audit：%+v", env.b.Projection().RoleTemplates)
	}
	err := env.m3.SubmitInput("默认自定义角色被删除后启动必须失败关闭")
	if err == nil || !strings.Contains(err.Error(), "audit") {
		t.Fatalf("被删默认角色启动应 fail-closed 并指明角色 audit：%v", err)
	}
	afterProj := env.b.Projection()
	draftAfter := p2FindSession(t, afterProj, "ws-1")
	if draftAfter.Frozen || draftAfter.DefaultRole != "audit" || draftAfter.Run != nil {
		t.Fatalf("启动被拒后草稿应保留未冻结与原 DefaultRole=audit：%+v", draftAfter)
	}
	if afterEngine := env.f.eng.Projection(); !reflect.DeepEqual(engineBefore, afterEngine) {
		t.Fatalf("默认角色被删后的启动拒绝不得改 Engine 投影/创建 run：\nbefore=%+v\nafter=%+v", engineBefore, afterEngine)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("fail-closed 启动不得调用 Fake：%d", got)
	}
}
