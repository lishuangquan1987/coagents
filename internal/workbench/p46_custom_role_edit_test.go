package workbench_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/roles"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

const p46AdvancedAuditTOML = `id = "audit"
name = "旧审计名"
description = "保留：旧描述与 outbox/report.md"
sandbox = "read-only"
approval = "never"
schema = "review"
owns = ["outbox/report.md"]
disabled = false
prompt = '''
旧版审计提示词：保留换行与引号。
'''

[[member]]
id = "lead"
agent = "inst-a"
model = "m-b"
`

const p46PausedRoleTOML = `id = "paused"
name = "旧暂停角色"
sandbox = "read-only"
approval = "never"
schema = "none"
prompt = "old paused prompt"
disabled = true

[[member]]
id = "only"
agent = "inst-a"
model = ""
`

const p46KeepRoleTOML = `id = "keep"
name = "Keep Role"
sandbox = "read-only"
approval = "never"
schema = "none"
prompt = "keep prompt"

[[member]]
id = "keep"
agent = "inst-a"
model = ""
`

func p46Update(t *testing.T, b *workbench.Backend, fields map[string]string) error {
	t.Helper()
	return b.Submit(ui.Command{Kind: "update-role-template", Fields: fields})
}

func p46SimpleRoleTOML(id, name, prompt string) string {
	return fmt.Sprintf(`id = %q
name = %q
sandbox = "read-only"
approval = "never"
schema = "none"
prompt = %q

[[member]]
id = "lead"
agent = "inst-a"
model = ""
`, id, name, prompt)
}

func p46WriteRoleAtScope(t *testing.T, globalDir, ws, scope, id, content string) string {
	t.Helper()
	if scope == "user" {
		p2WriteGlobalRoleTemplate(t, globalDir, id, content)
	} else {
		p2WriteRoleTemplate(t, ws, id, content)
	}
	return p45RoleFile(globalDir, ws, scope, id)
}

func p46HasString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func p46NewRestartBackend(t *testing.T, env *p45CustomRoleEnv) *workbench.Backend {
	t.Helper()
	return p2Backend(t, env.f,
		workbench.WithGlobalDir(env.globalDir),
		workbench.WithWorkspaces(env.f.repo),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDiscovery(p45DiscoveryProjection(env.instances)),
		workbench.WithDriverBoot(env.boot, env.instances),
	)
}

// TestP46UpdateCustomRoleScopesAndAdvancedFields 覆盖 user/workspace 两作用域的合法更新：
// Name/Prompt/Sandbox/多成员与模型更新、高级字段（Description/Approval/Schema/Owns/ID）保留、
// 只写目标层文件、其它层/其它角色/Disabled 状态不变、重启可读、Projection 摘要 Prompt/CustomEditable
// 更新且缓存失效、RoleOptions 反映启用角色，零 Engine 调用/状态变化。
func TestP46UpdateCustomRoleScopesAndAdvancedFields(t *testing.T) {
	for _, scope := range []string{"user", "workspace"} {
		t.Run(scope, func(t *testing.T) {
			env := p45NewEnv(t)
			ws := env.f.repo
			auditPath := p46WriteRoleAtScope(t, env.globalDir, ws, scope, "audit", p46AdvancedAuditTOML)
			pausedPath := p46WriteRoleAtScope(t, env.globalDir, ws, scope, "paused", p46PausedRoleTOML)
			globalKeepPath := p46WriteRoleAtScope(t, env.globalDir, ws, "user", "keep", p46KeepRoleTOML)
			wsKeepPath := p46WriteRoleAtScope(t, env.globalDir, ws, "workspace", "keep", p46KeepRoleTOML)
			otherAuditPath := p45RoleFile(env.globalDir, ws, map[string]string{"user": "workspace", "workspace": "user"}[scope], "audit")

			beforeAudit, err := os.ReadFile(auditPath)
			if err != nil {
				t.Fatalf("读取更新前 audit 模板: %v", err)
			}
			beforePaused, err := os.ReadFile(pausedPath)
			if err != nil {
				t.Fatalf("读取更新前 paused 模板: %v", err)
			}
			beforeGlobalKeep, err := os.ReadFile(globalKeepPath)
			if err != nil {
				t.Fatalf("读取更新前 global keep 模板: %v", err)
			}
			beforeWSKeep, err := os.ReadFile(wsKeepPath)
			if err != nil {
				t.Fatalf("读取更新前 workspace keep 模板: %v", err)
			}
			if _, statErr := os.Stat(otherAuditPath); !os.IsNotExist(statErr) {
				t.Fatalf("夹具前提：%s 层不应存在 audit 模板: %v", map[string]string{"user": "workspace", "workspace": "user"}[scope], statErr)
			}

			beforeProj := env.b.Projection()
			rtBefore := p45FindRole(t, beforeProj.RoleTemplates, "audit")
			if rtBefore.Name != "旧审计名" || rtBefore.Prompt != "旧版审计提示词：保留换行与引号。\n" ||
				rtBefore.Source != scope || !rtBefore.CustomEditable || rtBefore.MembersEditable ||
				rtBefore.Sandbox != "read-only" || !rtBefore.Enabled || rtBefore.Error != "" {
				t.Fatalf("更新前 audit 摘要不符：%+v", rtBefore)
			}
			pausedBefore := p45FindRole(t, beforeProj.RoleTemplates, "paused")
			if pausedBefore.Enabled || !pausedBefore.CustomEditable || pausedBefore.Source != scope {
				t.Fatalf("更新前 paused 摘要不符：%+v", pausedBefore)
			}
			beforeOpts := ui.NewController(env.b).View().RoleOptions
			if !p46HasString(beforeOpts, "audit") || p46HasString(beforeOpts, "paused") {
				t.Fatalf("更新前 RoleOptions 应含启用的 audit、不含 disabled paused：%v", beforeOpts)
			}
			beforeEngine := env.f.eng.Projection()
			if got := env.fake.requestCount(); got != 0 {
				t.Fatalf("夹具前提：未启动会话前 Fake 应 0 调用：%d", got)
			}

			newName := "新审计名"
			newPrompt := "新版审计提示词：\n保留三引号 ''' 与 \"双引号\"。\n第二行。"
			members := `[{"localId":"lead","agent":"inst-b","model":"m-c"},{"localId":"verifier","agent":"inst-a","model":""}]`
			fields := p45Fields("audit", " 新审计名 ", newPrompt, "workspace-write", scope, ws, members)
			if err := p46Update(t, env.b, fields); err != nil {
				t.Fatalf("更新 %s audit 应成功: %v", scope, err)
			}
			afterAudit, err := os.ReadFile(auditPath)
			if err != nil {
				t.Fatalf("读取更新后 audit 模板: %v", err)
			}
			if string(afterAudit) == string(beforeAudit) {
				t.Fatal("更新成功后目标层 audit 文件应被改写")
			}
			if _, statErr := os.Stat(otherAuditPath); !os.IsNotExist(statErr) {
				t.Fatalf("更新 %s 不得写另一层 audit 模板: %v", scope, statErr)
			}
			afterGlobalKeep, _ := os.ReadFile(globalKeepPath)
			afterWSKeep, _ := os.ReadFile(wsKeepPath)
			if string(afterGlobalKeep) != string(beforeGlobalKeep) || string(afterWSKeep) != string(beforeWSKeep) {
				t.Fatal("更新 audit 不得改写 keep 的任一层模板字节")
			}
			afterPaused, _ := os.ReadFile(pausedPath)
			if string(afterPaused) != string(beforePaused) {
				t.Fatal("更新 audit 不得改写 paused 模板")
			}

			loaded, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(updated audit): %v", err)
			}
			if loaded.Source != scope || !loaded.Modified || loaded.Decl.ID != "audit" ||
				loaded.Decl.Name != newName || loaded.Decl.Prompt != newPrompt ||
				loaded.Decl.Sandbox != "workspace-write" || loaded.Decl.Approval != "never" ||
				loaded.Decl.Schema != "review" || loaded.Decl.Description != "保留：旧描述与 outbox/report.md" ||
				loaded.Decl.Disabled || !reflect.DeepEqual(loaded.Decl.Owns, []string{"outbox/report.md"}) {
				t.Fatalf("更新后高级字段/身份未完整保留：%+v", loaded.Decl)
			}
			wantMembers := []agent.MemberDecl{
				{ID: "lead", Agent: "inst-b", Model: "m-c"},
				{ID: "verifier", Agent: "inst-a", Model: ""},
			}
			if !reflect.DeepEqual(loaded.Decl.Members, wantMembers) {
				t.Fatalf("更新后成员不符：got=%+v want=%+v", loaded.Decl.Members, wantMembers)
			}

			afterProj := env.b.Projection()
			rt := p45FindRole(t, afterProj.RoleTemplates, "audit")
			if rt.Name != newName || rt.Prompt != newPrompt || rt.Source != scope || !rt.Modified ||
				!rt.CustomEditable || rt.MembersEditable || rt.Sandbox != "workspace-write" ||
				!rt.Enabled || rt.Error != "" {
				t.Fatalf("更新后 Projection 摘要不符：%+v", rt)
			}
			wantSummary := []ui.RoleMemberSummary{
				{LocalID: "lead", MemberID: "audit.lead", AgentID: "inst-b", Model: "m-c", ModelMode: "pick"},
				{LocalID: "verifier", MemberID: "audit.verifier", AgentID: "inst-a", Model: "", ModelMode: "follow"},
			}
			p45AssertRoleMembers(t, rt.Members, wantSummary)
			afterOpts := ui.NewController(env.b).View().RoleOptions
			if !p46HasString(afterOpts, "audit") || p46HasString(afterOpts, "paused") {
				t.Fatalf("更新后 RoleOptions 应仍含启用 audit、不含 paused：%v", afterOpts)
			}

			// Disabled 自定义角色也走同一 update；预检临时启用但落盘必须保留 Disabled=true，摘要 Enabled=false。
			pausedFields := p45Fields("paused", "新暂停角色", "new paused prompt", "workspace-write", scope, ws,
				`[{"localId":"only","agent":"inst-a","model":"m-b"}]`)
			if err := p46Update(t, env.b, pausedFields); err != nil {
				t.Fatalf("更新 disabled 自定义角色应成功: %v", err)
			}
			loadedPaused, err := roles.Load("paused", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(updated paused): %v", err)
			}
			if !loadedPaused.Decl.Disabled || loadedPaused.Decl.Name != "新暂停角色" || loadedPaused.Decl.Prompt != "new paused prompt" ||
				loadedPaused.Decl.Sandbox != "workspace-write" || loadedPaused.Decl.Approval != "never" ||
				loadedPaused.Decl.Schema != "none" {
				t.Fatalf("更新不得改变 Disabled 或其它高级字段：%+v", loadedPaused.Decl)
			}
			rtPaused := p45FindRole(t, env.b.Projection().RoleTemplates, "paused")
			if rtPaused.Enabled || rtPaused.Name != "新暂停角色" || !rtPaused.CustomEditable || rtPaused.Prompt != "new paused prompt" {
				t.Fatalf("更新后 disabled 摘要不符：%+v", rtPaused)
			}
			if p46HasString(ui.NewController(env.b).View().RoleOptions, "paused") {
				t.Fatal("disabled 角色更新后仍不得进入 RoleOptions")
			}

			if afterEngine := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, afterEngine) {
				t.Fatalf("角色模板 update 不得修改 Engine 投影/冻结会话/旧 run：\nbefore=%+v\nafter=%+v", beforeEngine, afterEngine)
			}
			if got := env.fake.requestCount(); got != 0 {
				t.Fatalf("角色模板 update 不得调用 Fake：%d", got)
			}

			b2 := p46NewRestartBackend(t, env)
			rt2 := p45FindRole(t, b2.Projection().RoleTemplates, "audit")
			if rt2.Name != newName || rt2.Prompt != newPrompt || rt2.Sandbox != "workspace-write" ||
				rt2.Source != scope || !rt2.CustomEditable || rt2.Enabled == false {
				t.Fatalf("重启后 Projection audit 摘要不符：%+v", rt2)
			}
			rtPaused2 := p45FindRole(t, b2.Projection().RoleTemplates, "paused")
			if rtPaused2.Enabled || rtPaused2.Name != "新暂停角色" || !rtPaused2.CustomEditable {
				t.Fatalf("重启后 Projection paused 摘要不符：%+v", rtPaused2)
			}
			loaded2, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("重启 roles.Load audit: %v", err)
			}
			if loaded2.Decl.Name != newName || loaded2.Decl.Prompt != newPrompt || loaded2.Decl.Approval != "never" ||
				loaded2.Decl.Schema != "review" || !reflect.DeepEqual(loaded2.Decl.Owns, []string{"outbox/report.md"}) ||
				!reflect.DeepEqual(loaded2.Decl.Members, wantMembers) {
				t.Fatalf("重启后 audit 模板字段不符：%+v", loaded2.Decl)
			}
		})
	}
}

// p46SnapshotRoleFiles 读取目标 global/workspace 角色目录下全部 .toml 的绝对路径→原始字节，用于断言
// 失败写命令或非目标操作不改任何文件内容（包含隐藏/其它角色文件）。
func p46SnapshotRoleFiles(t *testing.T, globalDir, ws string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, dir := range []string{filepath.Join(globalDir, "roles"), filepath.Join(ws, ".coagents", "roles")} {
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatalf("读取角色目录 %s: %v", dir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".toml") {
				continue
			}
			p := filepath.Join(dir, entry.Name())
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("读取角色模板 %s: %v", p, err)
			}
			out[filepath.Clean(p)] = string(raw)
		}
	}
	return out
}

func mustReadTestFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取测试文件 %s: %v", path, err)
	}
	return string(raw)
}

// TestP46UpdateLegacyNoBootPreservesApprovalAskAndOwns 覆盖 boot 未注入的 legacy 路径（沿用既有
// preflightRoleTemplate 跳过整组绑定预检语义）：update 仍保留生效模板的 approval=ask/schema/owns 等
// 高级字段，只替换允许字段；不要求 approval=ask 能在 P3 boot 下通过启动预检。
func TestP46UpdateLegacyNoBootPreservesApprovalAskAndOwns(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	raw := strings.Replace(p46AdvancedAuditTOML, `approval = "never"`, `approval = "ask"`, 1)
	auditPath := p46WriteRoleAtScope(t, env.globalDir, ws, "user", "audit", raw)
	before := mustReadTestFile(t, auditPath)
	bLegacy := p2Backend(t, env.f,
		workbench.WithGlobalDir(env.globalDir),
		workbench.WithWorkspaces(ws),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDiscovery(p45DiscoveryProjection(env.instances)),
		workbench.WithDriverBoot(nil, env.instances),
	)
	if err := p46Update(t, bLegacy, p45Fields("audit", "Legacy Ask Updated", "legacy ask new prompt", "workspace-write", "user", ws,
		`[{"localId":"lead","agent":"inst-b","model":"m-c"}]`)); err != nil {
		t.Fatalf("legacy no-boot 下更新应成功: %v", err)
	}
	if got := mustReadTestFile(t, auditPath); got == before {
		t.Fatal("legacy 更新成功后目标文件应改写")
	}
	loaded, err := roles.Load("audit", env.globalDir, ws)
	if err != nil {
		t.Fatalf("roles.Load legacy updated audit: %v", err)
	}
	if loaded.Decl.ID != "audit" || loaded.Decl.Name != "Legacy Ask Updated" ||
		loaded.Decl.Prompt != "legacy ask new prompt" || loaded.Decl.Sandbox != "workspace-write" ||
		loaded.Decl.Approval != "ask" || loaded.Decl.Schema != "review" ||
		!reflect.DeepEqual(loaded.Decl.Owns, []string{"outbox/report.md"}) ||
		loaded.Decl.Description != "保留：旧描述与 outbox/report.md" ||
		len(loaded.Decl.Members) != 1 || loaded.Decl.Members[0] != (agent.MemberDecl{ID: "lead", Agent: "inst-b", Model: "m-c"}) {
		t.Fatalf("legacy 更新未保留高级字段/身份：%+v", loaded.Decl)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("legacy update 不得调用 Fake：%d", got)
	}
}
