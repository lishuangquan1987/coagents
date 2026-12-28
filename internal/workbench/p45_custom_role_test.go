package workbench_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
	"coagents/internal/agent/dsh"
	"coagents/internal/driverboot"
	"coagents/internal/engine"
	"coagents/internal/roles"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

type p45CustomRoleEnv struct {
	f         *fixture
	b         *workbench.Backend
	m3        *ui.M3Controller
	fake      *p3RecordingFactsAgent
	boot      *driverboot.Boot
	globalDir string
	instances []discovery.Instance
}

func p45DiscoveryProjection(instances []discovery.Instance) ui.DiscoveryProjection {
	out := ui.DiscoveryProjection{Instances: make([]ui.DriverInstance, 0, len(instances))}
	for _, in := range instances {
		out.Instances = append(out.Instances, ui.DriverInstance{
			ID: in.ID, Vendor: in.Vendor, DriverID: in.DriverID, Label: in.Label,
			Path: in.Path, Version: in.Version, Status: in.Status, StatusReason: in.StatusReason,
			Bridge: in.Bridge, FixAction: in.FixAction,
			Missing: append([]string(nil), in.Missing...), Models: append([]agent.ModelInfo(nil), in.Models...),
			Caps: in.Caps,
		})
	}
	return out
}

func p45NewEnv(t *testing.T) *p45CustomRoleEnv {
	t.Helper()
	p3IsolateEnv(t)
	entry := filepath.Join(t.TempDir(), "p45-dsh.cmd")
	instA := p44InstanceWithModels("inst-a", entry, "m-a", "m-b")
	instB := p44InstanceWithModels("inst-b", entry, "m-b", "m-c")
	noModel := p3DSHInstance("inst-nomodel", entry)
	noModel.Models = []agent.ModelInfo{{ID: "m-a"}}
	pending := p3DSHInstance("inst-pending", filepath.Join(t.TempDir(), "p45-pending.cmd"))
	pending.Status = agent.AgentPendingDriver
	pending.StatusReason = "等待真实校准"
	noCert := p3DSHInstance("inst-nocert", filepath.Join(t.TempDir(), "p45-nocert.cmd"))
	instances := []discovery.Instance{instA, instB, noModel, pending, noCert}
	globalDir := t.TempDir()
	boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{
		dsh.Name: p44ModelCapabilityCert(t, entry),
	}, p3Perms())
	fake := &p3RecordingFactsAgent{
		final: "p45 custom role final",
		facts: agent.StopFacts{ProcessTreeReaped: true, ClosedOutputs: true},
	}
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{
		instA.ID: fake, instB.ID: fake, noModel.ID: fake, noCert.ID: fake,
	})
	b := p2Backend(t, f,
		workbench.WithGlobalDir(globalDir),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDiscovery(p45DiscoveryProjection(instances)),
		workbench.WithDriverBoot(boot, instances),
	)
	return &p45CustomRoleEnv{
		f: f, b: b, m3: ui.NewM3Controller(b), fake: fake, boot: boot,
		globalDir: globalDir, instances: instances,
	}
}

func p45Fields(role, name, prompt, sandbox, scope, ws, members string) map[string]string {
	return map[string]string{
		"role": role, "workspace": ws, "scope": scope, "name": name,
		"prompt": prompt, "sandbox": sandbox, "members": members,
	}
}

func p45ValidFields(role, ws string) map[string]string {
	return p45Fields(role, "Valid Name", "Valid role prompt.", "read-only", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)
}

func p45Submit(t *testing.T, b *workbench.Backend, fields map[string]string) error {
	t.Helper()
	return b.Submit(ui.Command{Kind: "save-role-template", Fields: fields})
}

func p45FindRole(t *testing.T, templates []ui.RoleTemplateSummary, roleID string) ui.RoleTemplateSummary {
	t.Helper()
	for _, rt := range templates {
		if rt.ID == roleID {
			return rt
		}
	}
	t.Fatalf("RoleTemplates 缺少 %s：%+v", roleID, templates)
	return ui.RoleTemplateSummary{}
}

func p45HasRole(templates []ui.RoleTemplateSummary, roleID string) bool {
	for _, rt := range templates {
		if rt.ID == roleID {
			return true
		}
	}
	return false
}

func p45RoleFile(globalDir, ws, scope, role string) string {
	if scope == "user" {
		return filepath.Join(globalDir, "roles", role+".toml")
	}
	return filepath.Join(ws, ".coagents", "roles", role+".toml")
}

func p45AllCustomRoleFiles(t *testing.T, globalDir, ws string) []string {
	t.Helper()
	var out []string
	for _, dir := range []string{filepath.Join(globalDir, "roles"), filepath.Join(ws, ".coagents", "roles")} {
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatalf("读取角色目录 %s: %v", dir, err)
		}
		for _, e := range entries {
			if !e.IsDir() {
				out = append(out, filepath.Join(dir, e.Name()))
			}
		}
	}
	return out
}

func p45AssertRoleMembers(t *testing.T, members []ui.RoleMemberSummary, want []ui.RoleMemberSummary) {
	t.Helper()
	if !reflect.DeepEqual(members, want) {
		t.Fatalf("角色成员摘要不符：got=%+v want=%+v", members, want)
	}
}

// TestP45CreateCustomRoleScopesAndRestart 验证 user/workspace 两作用域的合法创建：
// 多成员/模型、含三引号与换行的 prompt、中文 name、只读/可写 sandbox；文件只落目标层，
// 重启新 Backend 可读，user 跨工作区可见，workspace 仅目标工作区可见；RoleCatalogEditable=true。
func TestP45CreateCustomRoleScopesAndRestart(t *testing.T) {
	prompt := "你是安全审阅者“甲”。\n保留三引号 ''' 与末尾 ' 及 \"双引号\"；\n第二行。"
	members := `[{"localId":"lead","agent":"inst-a","model":"m-b"},{"localId":"helper","agent":"inst-b","model":"m-c"}]`

	t.Run("user scope global and survives restart", func(t *testing.T) {
		env := p45NewEnv(t)
		if !env.b.Projection().RoleCatalogEditable {
			t.Fatal("workbench engine Backend 的 RoleCatalogEditable 应为 true")
		}
		fields := p45Fields("security", " 安全审阅 ", prompt, "read-only", "user", env.f.repo, members)
		if err := p45Submit(t, env.b, fields); err != nil {
			t.Fatalf("创建用户级自定义角色失败: %v", err)
		}
		userPath := p45RoleFile(env.globalDir, env.f.repo, "user", "security")
		wsPath := p45RoleFile(env.globalDir, env.f.repo, "workspace", "security")
		if _, err := os.Stat(userPath); err != nil {
			t.Fatalf("用户级角色文件应存在: %v", err)
		}
		if _, err := os.Stat(wsPath); !os.IsNotExist(err) {
			t.Fatalf("user scope 不得写工作区文件 %s：%v", wsPath, err)
		}
		loaded, err := roles.Load("security", env.globalDir, env.f.repo)
		if err != nil {
			t.Fatalf("roles.Load 新建安全角色失败: %v", err)
		}
		if loaded.Source != "user" || !loaded.Modified || loaded.Decl.ID != "security" ||
			loaded.Decl.Name != "安全审阅" || loaded.Decl.Prompt != prompt ||
			loaded.Decl.Sandbox != "read-only" || loaded.Decl.Approval != "never" ||
			loaded.Decl.Schema != "none" || loaded.Decl.Disabled || len(loaded.Decl.Owns) != 0 ||
			len(loaded.Decl.Members) != 2 {
			t.Fatalf("新建角色模板字段不符：%+v", loaded)
		}
		if loaded.Decl.Members[0] != (agent.MemberDecl{ID: "lead", Agent: "inst-a", Model: "m-b"}) ||
			loaded.Decl.Members[1] != (agent.MemberDecl{ID: "helper", Agent: "inst-b", Model: "m-c"}) {
			t.Fatalf("新建角色成员写入不符：%+v", loaded.Decl.Members)
		}
		p := env.b.Projection()
		rt := p45FindRole(t, p.RoleTemplates, "security")
		if rt.Name != "安全审阅" || rt.Source != "user" || !rt.Modified || !rt.Enabled ||
			rt.Sandbox != "read-only" || rt.Error != "" {
			t.Fatalf("Projection 新建角色摘要不符：%+v", rt)
		}
		p45AssertRoleMembers(t, rt.Members, []ui.RoleMemberSummary{
			{LocalID: "lead", MemberID: "security.lead", AgentID: "inst-a", Model: "m-b", ModelMode: "pick"},
			{LocalID: "helper", MemberID: "security.helper", AgentID: "inst-b", Model: "m-c", ModelMode: "pick"},
		})
		roleOptions := []string{}
		for _, opt := range ui.NewController(env.b).View().RoleOptions {
			if opt == "security" {
				roleOptions = append(roleOptions, opt)
			}
		}
		if !reflect.DeepEqual(roleOptions, []string{"security"}) {
			t.Fatalf("新建角色应进入 RoleOptions：%v", ui.NewController(env.b).View().RoleOptions)
		}

		b2 := p2Backend(t, env.f,
			workbench.WithGlobalDir(env.globalDir),
			workbench.WithWorkspaces(env.f.repo),
			workbench.WithMissionRef("refs/heads/main"),
			workbench.WithDriverBoot(env.boot, env.instances),
		)
		if rt2 := p45FindRole(t, b2.Projection().RoleTemplates, "security"); rt2.Source != "user" || !rt2.Modified {
			t.Fatalf("重启新 Backend 后用户级角色应仍可读：%+v", rt2)
		}
		other := initTestRepo(t)
		bOther := p2Backend(t, env.f,
			workbench.WithGlobalDir(env.globalDir),
			workbench.WithWorkspaces(other),
			workbench.WithMissionRef("refs/heads/main"),
			workbench.WithDriverBoot(env.boot, env.instances),
		)
		if !p45HasRole(bOther.Projection().RoleTemplates, "security") {
			t.Fatalf("用户级自定义角色应在其它工作区可见：%+v", bOther.Projection().RoleTemplates)
		}
	})

	t.Run("workspace scope only target workspace and survives restart", func(t *testing.T) {
		env := p45NewEnv(t)
		fields := p45Fields("audit", "审计专员", "你是审计专员。\n只审计，不改写。", "workspace-write",
			"workspace", env.f.repo, `[{"localId":"audit","agent":"inst-a","model":"m-b"}]`)
		if err := p45Submit(t, env.b, fields); err != nil {
			t.Fatalf("创建工作区级自定义角色失败: %v", err)
		}
		wsPath := p45RoleFile(env.globalDir, env.f.repo, "workspace", "audit")
		userPath := p45RoleFile(env.globalDir, env.f.repo, "user", "audit")
		if _, err := os.Stat(wsPath); err != nil {
			t.Fatalf("工作区级角色文件应存在: %v", err)
		}
		if _, err := os.Stat(userPath); !os.IsNotExist(err) {
			t.Fatalf("workspace scope 不得写用户级文件 %s：%v", userPath, err)
		}
		loaded, err := roles.Load("audit", env.globalDir, env.f.repo)
		if err != nil {
			t.Fatalf("roles.Load 新建审计角色失败: %v", err)
		}
		if loaded.Source != "workspace" || !loaded.Modified || loaded.Decl.Sandbox != "workspace-write" ||
			loaded.Decl.Name != "审计专员" || len(loaded.Decl.Members) != 1 {
			t.Fatalf("工作区级新建角色字段不符：%+v", loaded)
		}
		rt := p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
		if rt.Source != "workspace" || !rt.Modified || rt.Sandbox != "workspace-write" || !rt.Enabled {
			t.Fatalf("Projection 工作区级摘要不符：%+v", rt)
		}
		opts := ui.NewController(env.b).View().RoleOptions
		found := false
		for _, opt := range opts {
			if opt == "audit" {
				found = true
			}
		}
		if !found {
			t.Fatalf("工作区级新建角色应进入 RoleOptions：%v", opts)
		}
		b2 := p2Backend(t, env.f,
			workbench.WithGlobalDir(env.globalDir),
			workbench.WithWorkspaces(env.f.repo),
			workbench.WithMissionRef("refs/heads/main"),
			workbench.WithDriverBoot(env.boot, env.instances),
		)
		if rt2 := p45FindRole(t, b2.Projection().RoleTemplates, "audit"); rt2.Source != "workspace" || !rt2.Modified {
			t.Fatalf("重启新 Backend 后工作区级角色应仍可读：%+v", rt2)
		}
		other := initTestRepo(t)
		bOther := p2Backend(t, env.f,
			workbench.WithGlobalDir(env.globalDir),
			workbench.WithWorkspaces(other),
			workbench.WithMissionRef("refs/heads/main"),
			workbench.WithDriverBoot(env.boot, env.instances),
		)
		if p45HasRole(bOther.Projection().RoleTemplates, "audit") {
			t.Fatalf("工作区级自定义角色不得泄漏到其它工作区：%+v", bOther.Projection().RoleTemplates)
		}
	})
}

// TestP45M3CreateReadOnlyCustomRoleStartsAsDefault 覆盖真实 UI 控制器→Backend→Engine 链路：
// 新建只读自定义角色（多成员/模型）→可见/可选→设为默认角色→冻结启动；fake runner 只执行首成员。
func TestP45M3CreateReadOnlyCustomRoleStartsAsDefault(t *testing.T) {
	env := p45NewEnv(t)
	m3 := env.m3
	if err := m3.OpenWorkspace(env.f.repo); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if err := m3.OpenNewRoleEditor(); err != nil {
		t.Fatalf("OpenNewRoleEditor: %v", err)
	}
	edit := m3.View().RoleEdit
	if edit == nil || !edit.Create || edit.Scope != "user" || edit.Sandbox != "read-only" ||
		len(edit.Members) != 1 || edit.Members[0].AgentID != "inst-a" || edit.Dirty {
		t.Fatalf("新建角色初始草稿不符：%+v", edit)
	}
	for field, value := range map[string]string{
		"role": "inspector", "name": "巡检员", "prompt": "你是巡检员。\n只报告，不修改；保留 \"引号\" 与 '''。",
	} {
		if err := m3.SetRoleDraftField(field, value); err != nil {
			t.Fatalf("SetRoleDraftField(%s): %v", field, err)
		}
	}
	if err := m3.SetRoleMemberField(0, "localId", "lead"); err != nil {
		t.Fatalf("SetRoleMemberField(0,localId): %v", err)
	}
	if err := m3.SetRoleMemberField(0, "model", "m-b"); err != nil {
		t.Fatalf("SetRoleMemberField(0,model): %v", err)
	}
	if err := m3.AddRoleMember(); err != nil {
		t.Fatalf("AddRoleMember: %v", err)
	}
	if err := m3.SetRoleMemberField(1, "localId", "helper"); err != nil {
		t.Fatalf("SetRoleMemberField(1,localId): %v", err)
	}
	if err := m3.SetRoleMemberField(1, "agent", "inst-b"); err != nil {
		t.Fatalf("SetRoleMemberField(1,agent): %v", err)
	}
	if err := m3.SetRoleMemberField(1, "model", "m-c"); err != nil {
		t.Fatalf("SetRoleMemberField(1,model): %v", err)
	}
	if err := m3.SaveRoleDraft(); err != nil {
		t.Fatalf("SaveRoleDraft 新角色失败: %v", err)
	}
	v := m3.View()
	if v.RoleEdit != nil {
		t.Fatalf("创建成功后应清空角色草稿：%+v", v.RoleEdit)
	}
	if !p45HasRole(v.RoleTemplates, "inspector") {
		t.Fatalf("创建后 RoleTemplates 应刷新出 inspector：%+v", v.RoleTemplates)
	}
	roleOpt := false
	for _, opt := range v.RoleOptions {
		if opt == "inspector" {
			roleOpt = true
		}
	}
	if !roleOpt {
		t.Fatalf("创建后默认角色 RoleOptions 应包含 inspector：%v", v.RoleOptions)
	}
	if err := m3.SetDefaultRole("inspector"); err != nil {
		t.Fatalf("SetDefaultRole(inspector): %v", err)
	}
	if err := m3.SubmitInput("P45 只读自定义角色启动"); err != nil {
		t.Fatalf("只读自定义默认角色首条输入应成功：%v", err)
	}
	runID, runState := p2CurrentRun(t, env.f, "ws-1")
	step := p2StepByKind(t, runState, engine.StepKindInitial)
	p2WaitStep(t, env.f, runID, step.ID, engine.StepDone)
	sess := env.f.eng.Projection().Sessions["ws-1"]
	if !sess.Frozen || sess.DefaultRole != "inspector" {
		t.Fatalf("会话应冻结为 inspector 默认角色：%+v", sess)
	}
	if len(sess.FrozenRules.Roles) != 5 {
		t.Fatalf("应冻结内置3角色+自定义2成员=5个 FrozenRole，实际 %d", len(sess.FrozenRules.Roles))
	}
	lead := sess.FrozenRules.Roles
	var foundLead, foundHelper bool
	for _, r := range lead {
		switch string(r.Member) {
		case "inspector.lead":
			foundLead = true
			if r.AgentID != "inst-a" || r.Model.Mode != "pick" || r.Model.Selected != "m-b" {
				t.Fatalf("inspector.lead 冻结规则不符：%+v", r)
			}
		case "inspector.helper":
			foundHelper = true
			if r.AgentID != "inst-b" || r.Model.Mode != "pick" || r.Model.Selected != "m-c" {
				t.Fatalf("inspector.helper 冻结规则不符：%+v", r)
			}
		}
	}
	if !foundLead || !foundHelper {
		t.Fatalf("自定义角色两成员应进入 FrozenRules.Roles：%+v", lead)
	}
	if mb := sess.Bindings["inspector.lead"]; mb.AgentID != "inst-a" || mb.Model.Selected != "m-b" || mb.Driver != dsh.Name {
		t.Fatalf("inspector.lead 绑定不符：%+v", mb)
	}
	if mb := sess.Bindings["inspector.helper"]; mb.AgentID != "inst-b" || mb.Model.Selected != "m-c" || mb.Driver != dsh.Name {
		t.Fatalf("inspector.helper 绑定不符：%+v", mb)
	}
	if got := env.fake.requestCount(); got != 1 {
		t.Fatalf("只读自定义默认角色启动后 Fake 应调用 1 次，实际 %d", got)
	}
	reqs := env.fake.requests()
	if len(reqs) != 1 || string(reqs[0].MemberID) != "inspector.lead" || reqs[0].Sandbox != "read-only" {
		t.Fatalf("首轮应由 inspector.lead 只读执行：%+v", reqs)
	}
}

// TestP45WorkspaceWriteCustomRoleCannotBeDefault 验证可写自定义角色可创建但用作默认仍被既有只读门拒绝：
// 失败在调用 Engine 前，不冻结/不落盘会话，草稿保留，Fake 0 调用。
func TestP45WorkspaceWriteCustomRoleCannotBeDefault(t *testing.T) {
	env := p45NewEnv(t)
	fields := p45Fields("builder", "构建者", "你负责构建。", "workspace-write", "user", env.f.repo,
		`[{"localId":"build","agent":"inst-a","model":"m-b"}]`)
	if err := p45Submit(t, env.b, fields); err != nil {
		t.Fatalf("创建工作区可写自定义角色应成功（仅默认角色受门限制）: %v", err)
	}
	if err := env.m3.OpenWorkspace(env.f.repo); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if err := env.m3.SetDefaultRole("builder"); err != nil {
		t.Fatalf("SetDefaultRole(builder): %v", err)
	}
	before := env.f.eng.Projection()
	err := env.m3.SubmitInput("可写角色不能作为默认")
	if err == nil {
		t.Fatal("workspace-write 自定义角色作为默认应被既有只读门拒绝")
	}
	for _, want := range []string{"不是只读角色", "builder"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误需包含 %q，实际: %v", want, err)
		}
	}
	if after := env.f.eng.Projection(); !reflect.DeepEqual(before, after) {
		t.Fatalf("被拒绝的启动不得修改 Engine 投影：\nbefore=%+v\nafter=%+v", before, after)
	}
	if len(before.Sessions) != 0 || len(before.Runs) != 0 {
		t.Fatalf("夹具前提：启动前 Engine 应为空：%+v", before)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("被拒绝启动不得调用 Fake：%d", got)
	}
	p := env.b.Projection()
	d := p2FindSession(t, p, "ws-1")
	if d.Frozen || d.Closed || d.DefaultRole != "builder" || d.Run != nil {
		t.Fatalf("拒绝后草稿应保留为未冻结 builder 草稿：%+v", d)
	}
	if _, err := os.Stat(p45RoleFile(env.globalDir, env.f.repo, "user", "builder")); err != nil {
		t.Fatalf("可写角色模板文件应仍保留：%v", err)
	}
}
