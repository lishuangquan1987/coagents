package workbench_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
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

// p7RoleEnv 是 P7a 角色成员测试的驱动程序预检夹具：所有实例都指向同一合成入口路径（同一张 dsh 证书
// 才与入口匹配），通过实例 ID / Caps / Models / Status 区分可用性、模型目录与拒绝原因。
type p7RoleEnv struct {
	t             *testing.T
	globalDir     string
	entry         string
	boot          *driverboot.Boot
	instA         discovery.Instance
	instB         discovery.Instance
	instOpenModel discovery.Instance
	instFollow    discovery.Instance
	instPending   discovery.Instance
	instBroken    discovery.Instance
	instNoSandbox discovery.Instance
	instances     []discovery.Instance
}

func newP7RoleEnv(t *testing.T) *p7RoleEnv {
	t.Helper()
	p3IsolateEnv(t)
	entry := filepath.Join(t.TempDir(), "fake-dsh.cmd")
	globalDir := t.TempDir()
	cert := p3TestCert(t, "dsh", entry, p3InstanceVersion)
	boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, p3Perms())

	instA := p3DSHInstance("dsh-a", entry)
	instA.Caps.ModelOverride = true
	instA.Models = []agent.ModelInfo{{ID: "model-a", Name: "Model A"}, {ID: "model-shared", Name: "Shared"}}
	instB := p3DSHInstance("dsh-b", entry)
	instB.Caps.ModelOverride = true
	instB.Models = []agent.ModelInfo{{ID: "model-b", Name: "Model B"}, {ID: "model-shared", Name: "Shared"}}
	instOpenModel := p3DSHInstance("dsh-openmodel", entry)
	instOpenModel.Caps.ModelOverride = true // Models 为空：与 driverboot 同口径，支持覆盖且目录为空时允许任意非空模型 ID
	instFollow := p3DSHInstance("dsh-follow", entry)
	instFollow.Caps.ModelOverride = false
	instFollow.Models = []agent.ModelInfo{{ID: "model-a", Name: "Model A"}}
	instPending := p3DSHInstance("dsh-pending", entry)
	instPending.Status = agent.AgentPendingDriver
	instPending.StatusReason = "等待校准"
	instBroken := p3DSHInstance("dsh-broken", entry)
	instBroken.Status = agent.AgentBroken
	instBroken.StatusReason = "入口损坏"
	instNoSandbox := p3DSHInstance("dsh-nosandbox", entry)
	instNoSandbox.Caps.Sandbox = false

	e := &p7RoleEnv{
		t: t, globalDir: globalDir, entry: entry,
		instA: instA, instB: instB, instOpenModel: instOpenModel, instFollow: instFollow,
		instPending: instPending, instBroken: instBroken, instNoSandbox: instNoSandbox,
		instances: []discovery.Instance{instA, instB, instOpenModel, instFollow, instPending, instBroken, instNoSandbox},
	}
	e.boot = boot
	return e
}

func p7Builtin(t *testing.T, id string) roles.Template {
	t.Helper()
	tpl, err := roles.Builtin(id)
	if err != nil {
		t.Fatalf("roles.Builtin(%s): %v", id, err)
	}
	return tpl
}

func p7NewBackend(t *testing.T, e *p7RoleEnv, f *fixture, opts ...workbench.Option) *workbench.Backend {
	t.Helper()
	all := []workbench.Option{
		workbench.WithWorkspaces(f.repo),
		workbench.WithDriverBoot(e.boot, e.instances),
	}
	all = append(all, opts...)
	return p2Backend(t, f, all...)
}

func p7SetMembers(role, scope, workspace, members string) ui.Command {
	return ui.Command{Kind: "set-role-members", Fields: map[string]string{
		"role": role, "scope": scope, "workspace": workspace, "members": members,
	}}
}

func p7RestoreRole(role, scope, workspace string) ui.Command {
	return ui.Command{Kind: "restore-role-default", Fields: map[string]string{
		"role": role, "scope": scope, "workspace": workspace,
	}}
}

func p7FindRole(t *testing.T, templates []ui.RoleTemplateSummary, role string) ui.RoleTemplateSummary {
	t.Helper()
	for _, rt := range templates {
		if rt.ID == role {
			return rt
		}
	}
	t.Fatalf("RoleTemplates 缺少角色 %s：%+v", role, templates)
	return ui.RoleTemplateSummary{}
}

func p7LoadRole(t *testing.T, role, globalDir, workspaceDir string) roles.Template {
	t.Helper()
	tpl, err := roles.Load(role, globalDir, workspaceDir)
	if err != nil {
		t.Fatalf("roles.Load(%s): %v", role, err)
	}
	return tpl
}

func p7FrozenMember(sess engine.SessionState, member string) *agent.FrozenRole {
	for i := range sess.FrozenRules.Roles {
		if string(sess.FrozenRules.Roles[i].Member) == member {
			return &sess.FrozenRules.Roles[i]
		}
	}
	return nil
}

func p7RoleMember(t *testing.T, tpl roles.Template, localID string) roles.Member {
	t.Helper()
	for _, m := range tpl.Members {
		if m.LocalID == localID {
			return m
		}
	}
	t.Fatalf("角色 %s 缺少成员 %s：%+v", tpl.Decl.ID, localID, tpl.Members)
	return roles.Member{}
}

// p7SnapshotFiles 把给定根下全部普通文件的相对路径映射为精确字节；根不存在视为空。
// 用它同时断言「旧覆盖字节不变」「无新文件/残留临时文件」。
func p7SnapshotFiles(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, root := range roots {
		if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
			continue
		}
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			out[root+"|"+rel] = string(raw)
			return nil
		})
		if err != nil {
			t.Fatalf("p7SnapshotFiles(%s): %v", root, err)
		}
	}
	return out
}

func p7FileKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// p7AssertFilesEqual 断言文件树（路径集合与每个文件的精确字节）完全一致。
func p7AssertFilesEqual(t *testing.T, label string, want, got map[string]string) {
	t.Helper()
	if reflect.DeepEqual(want, got) {
		return
	}
	t.Fatalf("%s：文件树发生未预期变化\nbefore keys=%v\nafter  keys=%v\nbefore=%s\nafter=%s",
		label, p7FileKeys(want), p7FileKeys(got), p7FilesDump(want), p7FilesDump(got))
}

func p7FilesDump(m map[string]string) string {
	var b strings.Builder
	for _, k := range p7FileKeys(m) {
		b.WriteString(k)
		b.WriteString(" => ")
		b.WriteString(m[k])
		b.WriteString("\n---\n")
	}
	return b.String()
}

// TestP7RoleMembersSaveReloadPreservesPromptOwnsAndFreezesNewSessionOnly 覆盖 P7a 核心正向链路：
//   - 先冻结 analyst 会话 ws-1（单 coder 成员 coder.coder）；
//   - set-role-members 把 coder 写成 user 覆盖：2 成员、不同 available 实例、一 pick 一 follow；
//   - 磁盘 roles.Load 的 Prompt（逐字节含换行）/Owns/Sandbox/Schema/Approval/Name/Description 与生效 base 相等，
//     显式 Decl.Members 顺序/实例/模型齐全，Projection.RoleTemplates 摘要一致；
//   - 旧会话 ws-1 的 FrozenRules/RulesDigest/成员绑定/Engine Projection/权威 feed 逐字段不变（不调 Engine）；
//   - 新草稿 ws-2 提交后才冻结新团队：FrozenRules 出现 2 个 coder 成员且绑定实例/模型正确；
//   - 默认只读闸门不变：写角色作默认仍被拒、不冻结。
func TestP7RoleMembersSaveReloadPreservesPromptOwnsAndFreezesNewSessionOnly(t *testing.T) {
	e := newP7RoleEnv(t)
	fake := &p3RecordingFactsAgent{
		final: "p7 fake final",
		facts: agent.StopFacts{ProcessTreeReaped: true, ClosedOutputs: true},
	}
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{e.instA.ID: fake, e.instB.ID: fake})
	globalDir := e.globalDir
	b := p7NewBackend(t, e, f, workbench.WithGlobalDir(globalDir), workbench.WithMissionRef("refs/heads/main"))

	baseCoder := p7LoadRole(t, "coder", globalDir, f.repo)
	if baseCoder.Source != "builtin" || len(baseCoder.Decl.Members) != 0 {
		t.Fatalf("夹具前提：coder 应为无显式 [[member]] 的内置模板：source=%s members=%+v", baseCoder.Source, baseCoder.Decl.Members)
	}

	m3 := ui.NewM3Controller(b)
	if err := m3.OpenWorkspace(f.repo); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if err := m3.SubmitInput("P7 冻结旧会话\n原文"); err != nil {
		t.Fatalf("冻结旧 analyst 会话: %v", err)
	}
	runID, runState := p2CurrentRun(t, f, "ws-1")
	step := p2StepByKind(t, runState, engine.StepKindInitial)
	p2WaitStep(t, f, runID, step.ID, engine.StepDone)

	epBefore := f.eng.Projection()
	sessBefore, ok := epBefore.Sessions["ws-1"]
	if !ok || !sessBefore.Frozen || sessBefore.DefaultRole != "analyst" {
		t.Fatalf("夹具前提：ws-1 应是冻结 analyst 会话：%+v", epBefore.Sessions)
	}
	if p7FrozenMember(sessBefore, "coder.coder") == nil {
		t.Fatalf("夹具前提：旧会话应有默认单 coder 成员 coder.coder：%+v", sessBefore.FrozenRules.Roles)
	}
	if len(sessBefore.FrozenRules.Roles) != 3 {
		t.Fatalf("夹具前提：旧会话应冻结 3 个默认成员：%d", len(sessBefore.FrozenRules.Roles))
	}
	feedBefore, feedAuth, feedErr := b.M3SessionFeed("ws-1")
	if feedErr != nil || !feedAuth || len(feedBefore) == 0 {
		t.Fatalf("夹具前提：旧会话应有权威 feed：auth=%v err=%v msgs=%d", feedAuth, feedErr, len(feedBefore))
	}

	members := `[{"localId":"coder-1","agent":"dsh-a","model":"model-a"},{"localId":"coder-2","agent":"dsh-b","model":""}]`
	if err := b.Submit(p7SetMembers("coder", "user", f.repo, members)); err != nil {
		t.Fatalf("set-role-members coder 应成功: %v", err)
	}

	// 1) 只写用户级覆盖；工作区级没有 coder 文件（未写错 scope）。
	userPath := filepath.Join(globalDir, "roles", "coder.toml")
	wsPath := filepath.Join(f.repo, ".coagents", "roles", "coder.toml")
	raw, err := os.ReadFile(userPath)
	if err != nil {
		t.Fatalf("用户级 coder 覆盖应落盘 %s: %v", userPath, err)
	}
	if _, err := os.Stat(wsPath); !os.IsNotExist(err) {
		t.Fatalf("scope=user 不得写工作区覆盖: %v", err)
	}
	if strings.Count(string(raw), "[[member]]") != 2 {
		t.Fatalf("覆盖文件应显式写出 2 个 [[member]]（否则会回退成默认单成员）：\n%s", raw)
	}
	if !strings.Contains(string(raw), baseCoder.Decl.Prompt) {
		t.Fatal("覆盖文件应逐字节保留生效模板 coder prompt（含换行）")
	}

	// 2) 磁盘 roles.Load：其余字段与生效 base 逐字段相等，成员顺序/实例/模型正确。
	got := p7LoadRole(t, "coder", globalDir, f.repo)
	if got.Source != "user" || !got.Modified {
		t.Fatalf("保存后应生效为 user 覆盖：source=%s modified=%v", got.Source, got.Modified)
	}
	if got.Decl.ID != baseCoder.Decl.ID || got.Decl.Name != baseCoder.Decl.Name ||
		got.Decl.Description != baseCoder.Decl.Description || got.Decl.Sandbox != baseCoder.Decl.Sandbox ||
		got.Decl.Approval != baseCoder.Decl.Approval || got.Decl.Agent != baseCoder.Decl.Agent ||
		got.Decl.Model != baseCoder.Decl.Model || got.Decl.Schema != baseCoder.Decl.Schema ||
		got.Decl.Disabled != baseCoder.Decl.Disabled || got.Decl.Prompt != baseCoder.Decl.Prompt ||
		!reflect.DeepEqual(got.Decl.Owns, baseCoder.Decl.Owns) {
		t.Fatalf("保存成员必须完整保留生效模板其余字段：\ngot=%+v\nbase=%+v", got.Decl, baseCoder.Decl)
	}
	wantDeclMembers := []agent.MemberDecl{
		{ID: "coder-1", Agent: "dsh-a", Model: "model-a"},
		{ID: "coder-2", Agent: "dsh-b", Model: ""},
	}
	if !reflect.DeepEqual(got.Decl.Members, wantDeclMembers) {
		t.Fatalf("显式 Decl.Members 必须与提交一致且保持顺序：got=%+v want=%+v", got.Decl.Members, wantDeclMembers)
	}
	m1 := p7RoleMember(t, got, "coder-1")
	if m1.MemberID != "coder.coder-1" || m1.AgentID != "dsh-a" ||
		m1.Model != (agent.ModelChoice{Mode: "pick", InstanceID: "dsh-a", Selected: "model-a"}) {
		t.Fatalf("coder-1 归一成员不正确：%+v", m1)
	}
	m2 := p7RoleMember(t, got, "coder-2")
	if m2.MemberID != "coder.coder-2" || m2.AgentID != "dsh-b" ||
		m2.Model != (agent.ModelChoice{Mode: "follow", InstanceID: "dsh-b"}) {
		t.Fatalf("coder-2 归一成员不正确：%+v", m2)
	}

	// 3) Projection：摘要携带真实成员/sandbox/覆盖标记/可编辑（仅 workbench 后端）。
	projAfter := b.Projection()
	rt := p7FindRole(t, projAfter.RoleTemplates, "coder")
	if rt.Source != "user" || !rt.Modified || !rt.MembersEditable || !rt.Enabled || rt.Sandbox != "workspace-write" {
		t.Fatalf("Projection coder 摘要元信息不正确：%+v", rt)
	}
	wantMembers := []ui.RoleMemberSummary{
		{LocalID: "coder-1", MemberID: "coder.coder-1", AgentID: "dsh-a", Model: "model-a", ModelMode: "pick"},
		{LocalID: "coder-2", MemberID: "coder.coder-2", AgentID: "dsh-b", Model: "", ModelMode: "follow"},
	}
	if !reflect.DeepEqual(rt.Members, wantMembers) {
		t.Fatalf("Projection coder.Members 应与磁盘一致：got=%+v want=%+v", rt.Members, wantMembers)
	}

	// 4) 旧冻结会话/旧 run：Engine Projection 逐字段不变、Version 不变、权威 feed 不变、无新 run。
	epAfterSave := f.eng.Projection()
	if epAfterSave.Version != epBefore.Version {
		t.Fatalf("角色编辑不得调用 Engine：Version before=%d after=%d", epBefore.Version, epAfterSave.Version)
	}
	if !reflect.DeepEqual(epBefore, epAfterSave) {
		t.Fatalf("角色编辑不得改动旧会话/旧 run/Engine Projection：\nbefore=%+v\nafter=%+v", epBefore, epAfterSave)
	}
	feedAfter, feedAuth2, feedErr2 := b.M3SessionFeed("ws-1")
	if feedErr2 != nil || !feedAuth2 || !reflect.DeepEqual(feedBefore, feedAfter) {
		t.Fatalf("角色编辑不得改动旧会话权威 feed：auth=%v err=%v\nbefore=%+v\nafter=%+v", feedAuth2, feedErr2, feedBefore, feedAfter)
	}
	if p7FrozenMember(epAfterSave.Sessions["ws-1"], "coder.coder-1") != nil ||
		p7FrozenMember(epAfterSave.Sessions["ws-1"], "coder.coder") == nil {
		t.Fatal("旧冻结会话仍应只有单 coder 成员 coder.coder，不得被新成员污染")
	}

	// 5) 新草稿提交后才冻结新团队：ws-2 的 FrozenRules/Bindings 出现 2 个 coder 成员且实例/模型正确。
	if err := b.Submit(ui.Command{Kind: "new-session", Workspace: f.repo}); err != nil {
		t.Fatalf("new-session: %v", err)
	}
	if p := b.Projection(); p.ActiveSessionID != "ws-2" {
		t.Fatalf("新草稿应为活动 ws-2，实际 %q", p.ActiveSessionID)
	}
	if d := p2FindSession(t, b.Projection(), "ws-2"); d.Frozen || d.DefaultRole != "analyst" || d.DriverID != e.instA.ID {
		t.Fatalf("从冻结会话继承的新草稿应携带默认成员已解析实例 ID %q（同驱动多实例时不能继承有歧义的驱动种类）：%+v", e.instA.ID, d)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-2", Text: "P7 新会话"}); err != nil {
		t.Fatalf("新会话首条输入应使用新团队成功冻结: %v", err)
	}
	epNew := f.eng.Projection()
	sessNew, ok := epNew.Sessions["ws-2"]
	if !ok || !sessNew.Frozen || sessNew.DefaultRole != "analyst" {
		t.Fatalf("ws-2 应冻结为 analyst 会话：%+v", sessNew)
	}
	if len(sessNew.FrozenRules.Roles) != 4 || len(sessNew.FrozenRules.Binding) != 4 || len(sessNew.Bindings) != 4 {
		t.Fatalf("新团队应冻结 4 个成员（analyst 1 + coder 2 + reviewer 1）：rules=%d rulesBindings=%d sessionBindings=%d",
			len(sessNew.FrozenRules.Roles), len(sessNew.FrozenRules.Binding), len(sessNew.Bindings))
	}
	nc1 := p7FrozenMember(sessNew, "coder.coder-1")
	nc2 := p7FrozenMember(sessNew, "coder.coder-2")
	if nc1 == nil || nc2 == nil {
		t.Fatalf("新冻结会话应含 coder.coder-1 与 coder.coder-2：%+v", sessNew.FrozenRules.Roles)
	}
	if nc1.RoleID != "coder" || nc1.Sandbox != "workspace-write" || nc1.Prompt != baseCoder.Decl.Prompt ||
		!reflect.DeepEqual(nc1.Owns, baseCoder.Decl.Owns) || nc1.AgentID != "dsh-a" ||
		nc1.Model != (agent.ModelChoice{Mode: "pick", InstanceID: "dsh-a", Selected: "model-a"}) {
		t.Fatalf("新冻结 coder.coder-1 应保留 prompt/owns/sandbox 并绑定 dsh-a+model-a：%+v", nc1)
	}
	if nc2.RoleID != "coder" || nc2.Prompt != baseCoder.Decl.Prompt || nc2.AgentID != "dsh-b" ||
		nc2.Model != (agent.ModelChoice{Mode: "follow", InstanceID: "dsh-b"}) {
		t.Fatalf("新冻结 coder.coder-2 应以 follow 绑定 dsh-b：%+v", nc2)
	}
	for member, want := range map[string]struct {
		agentID string
		model   agent.ModelChoice
	}{
		"coder.coder-1": {agentID: "dsh-a", model: agent.ModelChoice{Mode: "pick", InstanceID: "dsh-a", Selected: "model-a"}},
		"coder.coder-2": {agentID: "dsh-b", model: agent.ModelChoice{Mode: "follow", InstanceID: "dsh-b"}},
	} {
		bind, ok := sessNew.Bindings[member]
		if !ok {
			t.Fatalf("新会话缺少成员绑定 %s：%+v", member, sessNew.Bindings)
		}
		if bind.MemberID != agent.MemberID(member) || bind.AgentID != want.agentID || bind.Driver != dsh.Name ||
			bind.Model != want.model || bind.EntryVersion != p3InstanceVersion || bind.Cwd != f.repo {
			t.Fatalf("新会话成员绑定 %s 应为解析后的实例/模型事实（EntryVersion=%s）：%+v", member, p3InstanceVersion, bind)
		}
	}
	// 旧会话在新 run 建立后仍按原冻结快照保留。
	if oldAfter := epNew.Sessions["ws-1"]; !reflect.DeepEqual(sessBefore, oldAfter) {
		t.Fatalf("新会话冻结不得改动旧会话 ws-1：\nbefore=%+v\nafter=%+v", sessBefore, oldAfter)
	}
	runNew, rsNew := p2CurrentRun(t, f, "ws-2")
	stepNew := p2StepByKind(t, rsNew, engine.StepKindInitial)
	p2WaitStep(t, f, runNew, stepNew.ID, engine.StepDone)

	// 6) 默认只读闸门保留：把新草稿默认角色设成 coder（写角色）后首条输入仍被明确拒绝、不冻结。
	if err := b.Submit(ui.Command{Kind: "new-session", Workspace: f.repo}); err != nil {
		t.Fatalf("new-session ws-3: %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "set-default-role", SessionID: "ws-3", Role: "coder"}); err != nil {
		t.Fatalf("set-default-role ws-3=coder: %v", err)
	}
	epGateBefore := f.eng.Projection()
	err = b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-3", Text: "写角色默认应被拒"})
	if err == nil {
		t.Fatal("默认角色为写角色 coder 时首条输入必须被拒")
	}
	if !strings.Contains(err.Error(), "不是只读角色") || !strings.Contains(err.Error(), "coder") {
		t.Fatalf("默认只读拒绝应说明写角色 sandbox：%v", err)
	}
	if epGateAfter := f.eng.Projection(); !reflect.DeepEqual(epGateBefore, epGateAfter) {
		t.Fatalf("默认只读拒绝不得改动 Engine（不冻结/不建 run）：\nbefore=%+v\nafter=%+v", epGateBefore, epGateAfter)
	}
	pGate := b.Projection()
	if pGate.ActiveSessionID != "ws-3" {
		t.Fatalf("被拒后草稿 ws-3 应保留为活动草稿，实际 %q", pGate.ActiveSessionID)
	}
	draftGate := p2FindSession(t, pGate, "ws-3")
	if draftGate.Frozen || draftGate.DefaultRole != "coder" {
		t.Fatalf("被拒后 coder 草稿应保留可改：%+v", draftGate)
	}
}

// TestP7RoleMembersValidationRejectsWithoutSideEffects 覆盖 §3.2 校验矩阵的全部拒绝路径：
// 每次 Submit 都必须返回带真实字段/原因的错误，旧 user/workspace 覆盖字节不变、无新文件/临时文件、
// 角色投影与 Engine Projection 不变（不写模板、不调用 Engine）。末尾覆盖成功的工作区保存，以及
// 「工作区覆盖优先」的显式 user 保存拒绝与 coder 被改成只读后的拒绝；两者同样零副作用。
func TestP7RoleMembersValidationRejectsWithoutSideEffects(t *testing.T) {
	e := newP7RoleEnv(t)
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{})
	globalDir := e.globalDir

	// 预置既有覆盖：这些文件在每次拒绝后必须逐字节不变；自定义 security 模板用于证明「仅内置角色」。
	userAnalyst := p7Builtin(t, "analyst")
	userAnalyst.Decl.Name = "已有用户分析员"
	userAnalyst.Decl.Prompt = "已有用户分析员提示词\n第二行"
	if err := roles.SaveOverride(globalDir, userAnalyst); err != nil {
		t.Fatalf("预置用户 analyst 覆盖: %v", err)
	}
	// 外部把工作区 reviewer 改成可写：保存 reviewer 成员必须被只读约束拒绝（不能借编辑成员放松审阅只读）。
	wsReviewer := p7Builtin(t, "reviewer")
	wsReviewer.Decl.Sandbox = "workspace-write"
	if err := roles.SaveWorkspaceOverride(f.repo, wsReviewer); err != nil {
		t.Fatalf("预置可写 reviewer 工作区覆盖: %v", err)
	}
	customTOML := "id = \"security\"\nname = \"安全审计\"\nsandbox = \"read-only\"\nschema = \"review\"\nprompt = '''\n你是安全审计员。\n'''\n"
	if err := os.WriteFile(filepath.Join(globalDir, "roles", "security.toml"), []byte(customTOML), 0o644); err != nil {
		t.Fatalf("预置自定义角色 security: %v", err)
	}
	b := p7NewBackend(t, e, f, workbench.WithGlobalDir(globalDir))

	roots := []string{globalDir, filepath.Join(f.repo, ".coagents")}
	filesBefore := p7SnapshotFiles(t, roots...)
	projBefore := b.Projection().RoleTemplates
	// M-1：P7a 成员编辑仅支持内置三 ID；自定义角色 security 可只读展示（Members/Sandbox/来源真实），
	// 但必须 MembersEditable=false，UI 不显示可保存的编辑/恢复入口。
	if rt := p7FindRole(t, projBefore, "security"); rt.MembersEditable || rt.Sandbox != "read-only" || rt.Source != "user" {
		t.Fatalf("自定义角色 security 应只读展示（MembersEditable=false，仍带真实 sandbox/来源）：%+v", rt)
	}
	for _, id := range []string{"analyst", "coder", "reviewer"} {
		if rt := p7FindRole(t, projBefore, id); !rt.MembersEditable {
			t.Fatalf("内置角色 %s 应 MembersEditable=true：%+v", id, rt)
		}
	}
	epBefore := f.eng.Projection()
	if len(epBefore.Sessions) != 0 || len(epBefore.Runs) != 0 {
		t.Fatalf("夹具前提：拒绝路径不应提前有 Engine 会话/run：%+v", epBefore)
	}

	one := func(localID, agent, model string) string {
		return fmt.Sprintf(`[{"localId":%q,"agent":%q,"model":%q}]`, localID, agent, model)
	}
	var many strings.Builder
	many.WriteString("[")
	for i := 0; i < 33; i++ {
		if i > 0 {
			many.WriteString(",")
		}
		fmt.Fprintf(&many, `{"localId":"m%d","agent":"dsh-a","model":""}`, i)
	}
	many.WriteString("]")

	type rejectCase struct {
		name      string
		role      string
		scope     string
		workspace string
		members   string
		want      []string
	}
	cases := []rejectCase{
		{name: "空成员列表", role: "coder", scope: "user", workspace: f.repo, members: "[]", want: []string{"至少需要 1 个成员"}},
		{name: "缺少 members 字段", role: "coder", scope: "user", workspace: f.repo, members: "", want: []string{"members"}},
		{name: "members 非法 JSON", role: "coder", scope: "user", workspace: f.repo, members: "{", want: []string{"JSON"}},
		{name: "members 含未知键", role: "coder", scope: "user", workspace: f.repo,
			members: `[{"localId":"c1","agent":"dsh-a","model":"","extra":1}]`, want: []string{"仅支持 localId/agent/model"}},
		{name: "重复 localId", role: "coder", scope: "user", workspace: f.repo,
			members: `[{"localId":"dup","agent":"dsh-a","model":""},{"localId":"dup","agent":"dsh-b","model":""}]`, want: []string{"重复"}},
		{name: "大小写不敏感重复 localId", role: "coder", scope: "user", workspace: f.repo,
			members: `[{"localId":"Dup","agent":"dsh-a","model":""},{"localId":"dup","agent":"dsh-b","model":""}]`, want: []string{"重复", "大小写不敏感"}},
		{name: "localId 为点", role: "coder", scope: "user", workspace: f.repo, members: one(".", "dsh-a", ""), want: []string{"localId", "非法"}},
		{name: "localId 含冒号", role: "coder", scope: "user", workspace: f.repo, members: one("a:b", "dsh-a", ""), want: []string{"非法"}},
		{name: "localId 含空格", role: "coder", scope: "user", workspace: f.repo, members: one("a b", "dsh-a", ""), want: []string{"非法"}},
		{name: "localId 含斜杠", role: "coder", scope: "user", workspace: f.repo, members: one("a/b", "dsh-a", ""), want: []string{"非法"}},
		{name: "localId 含反斜杠", role: "coder", scope: "user", workspace: f.repo, members: one(`a\b`, "dsh-a", ""), want: []string{"非法"}},
		{name: "localId 含点号", role: "coder", scope: "user", workspace: f.repo, members: one("a.b", "dsh-a", ""), want: []string{"非法"}},
		{name: "localId 双点", role: "coder", scope: "user", workspace: f.repo, members: one("..", "dsh-a", ""), want: []string{"非法"}},
		{name: "localId 超长", role: "coder", scope: "user", workspace: f.repo, members: one(strings.Repeat("a", 33), "dsh-a", ""), want: []string{"非法", "32"}},
		{name: "localId 连字符开头", role: "coder", scope: "user", workspace: f.repo, members: one("-lead", "dsh-a", ""), want: []string{"非法"}},
		{name: "localId 下划线开头", role: "coder", scope: "user", workspace: f.repo, members: one("_lead", "dsh-a", ""), want: []string{"非法"}},
		{name: "localId 为空", role: "coder", scope: "user", workspace: f.repo, members: one("", "dsh-a", ""), want: []string{"非法"}},
		{name: "localId 非 ASCII", role: "coder", scope: "user", workspace: f.repo, members: one("成员一", "dsh-a", ""), want: []string{"非法"}},
		{name: "成员数超上限", role: "coder", scope: "user", workspace: f.repo, members: many.String(), want: []string{"超过上限 32"}},
		{name: "未知角色", role: "architect", scope: "user", workspace: f.repo, members: one("c1", "dsh-a", ""), want: []string{"仅支持内置角色", "analyst/coder/reviewer"}},
		{name: "空角色", role: "", scope: "user", workspace: f.repo, members: one("c1", "dsh-a", ""), want: []string{"仅支持内置角色"}},
		{name: "自定义角色", role: "security", scope: "user", workspace: f.repo, members: one("c1", "dsh-a", ""), want: []string{"仅支持内置角色"}},
		{name: "未知实例", role: "coder", scope: "user", workspace: f.repo, members: one("c1", "ghost", ""), want: []string{"实例不存在", "ghost"}},
		{name: "pending 实例", role: "coder", scope: "user", workspace: f.repo, members: one("c1", "dsh-pending", ""), want: []string{"状态为 pending-driver", "等待校准"}},
		{name: "broken 实例", role: "coder", scope: "user", workspace: f.repo, members: one("c1", "dsh-broken", ""), want: []string{"状态为 broken", "入口损坏"}},
		{name: "空 agent", role: "coder", scope: "user", workspace: f.repo, members: one("c1", "", ""), want: []string{"agent 不能为空"}},
		{name: "模型不在实例目录", role: "coder", scope: "user", workspace: f.repo, members: one("c1", "dsh-a", "model-z"), want: []string{"不在实例", "model-z"}},
		{name: "实例不支持 ModelOverride", role: "coder", scope: "user", workspace: f.repo, members: one("c1", "dsh-follow", "model-a"), want: []string{"Caps.ModelOverride", "dsh-follow"}},
		{name: "实例缺 Caps.Sandbox", role: "coder", scope: "user", workspace: f.repo, members: one("c1", "dsh-nosandbox", ""), want: []string{"Caps.Sandbox", "dsh-nosandbox"}},
		{name: "reviewer 被外部改成可写", role: "reviewer", scope: "workspace", workspace: f.repo, members: one("r1", "dsh-a", ""), want: []string{"必须保持只读", "read-only", "workspace-write"}},
		{name: "workspace scope 缺 workspace", role: "coder", scope: "workspace", workspace: "", members: one("c1", "dsh-a", ""), want: []string{"需要已打开的工作区"}},
		{name: "workspace scope 未打开", role: "coder", scope: "workspace", workspace: filepath.Join(t.TempDir(), "not-opened"), members: one("c1", "dsh-a", ""), want: []string{"尚未打开"}},
		{name: "非法 scope", role: "coder", scope: "global", workspace: f.repo, members: one("c1", "dsh-a", ""), want: []string{"scope", "user|workspace"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := b.Submit(p7SetMembers(c.role, c.scope, c.workspace, c.members))
			if err == nil {
				t.Fatalf("拒绝路径必须返回错误")
			}
			for _, want := range c.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("错误应含真实原因 %q，实际：%v", want, err)
				}
			}
			p7AssertFilesEqual(t, c.name, filesBefore, p7SnapshotFiles(t, roots...))
			if after := b.Projection().RoleTemplates; !reflect.DeepEqual(projBefore, after) {
				t.Fatalf("拒绝不得改变角色投影：\nbefore=%+v\nafter=%+v", projBefore, after)
			}
			if after := f.eng.Projection(); !reflect.DeepEqual(epBefore, after) {
				t.Fatalf("拒绝不得触碰 Engine Projection：\nbefore=%+v\nafter=%+v", epBefore, after)
			}
		})
	}

	// 成功的工作区保存（用于制造「工作区覆盖遮蔽 user」与验证合法保存可用）。
	if err := b.Submit(p7SetMembers("coder", "workspace", f.repo, one("w1", "dsh-b", "model-b"))); err != nil {
		t.Fatalf("工作区 coder 保存应成功: %v", err)
	}
	filesShadow := p7SnapshotFiles(t, roots...)
	projShadow := b.Projection().RoleTemplates
	rtShadow := p7FindRole(t, projShadow, "coder")
	if rtShadow.Source != "workspace" || !rtShadow.Modified || !rtShadow.MembersEditable || len(rtShadow.Members) != 1 ||
		rtShadow.Members[0].LocalID != "w1" || rtShadow.Members[0].AgentID != "dsh-b" || rtShadow.Members[0].Model != "model-b" {
		t.Fatalf("合法工作区保存后 Projection coder 摘要不正确：%+v", rtShadow)
	}
	shadowErr := b.Submit(p7SetMembers("coder", "user", f.repo, one("u1", "dsh-a", "")))
	if shadowErr == nil || !strings.Contains(shadowErr.Error(), "工作区覆盖优先") || !strings.Contains(shadowErr.Error(), "scope=workspace") {
		t.Fatalf("显式 user 保存遇到工作区覆盖遮蔽必须拒绝并说明：%v", shadowErr)
	}
	p7AssertFilesEqual(t, "显式 user 被工作区覆盖遮蔽", filesShadow, p7SnapshotFiles(t, roots...))
	if !reflect.DeepEqual(projShadow, b.Projection().RoleTemplates) {
		t.Fatalf("被遮蔽的 user 保存不得改动角色投影：%+v", b.Projection().RoleTemplates)
	}

	// coder 被外部改成只读：保存其成员必须拒绝（不能经本 API 把写角色变成只读/放松校验）。
	badCoder := p7Builtin(t, "coder")
	badCoder.Decl.Sandbox = "read-only"
	if err := roles.SaveWorkspaceOverride(f.repo, badCoder); err != nil {
		t.Fatalf("外部改写 coder 为只读: %v", err)
	}
	filesBad := p7SnapshotFiles(t, roots...)
	projBad := b.Projection().RoleTemplates
	badErr := b.Submit(p7SetMembers("coder", "workspace", f.repo, one("c1", "dsh-a", "")))
	if badErr == nil || !strings.Contains(badErr.Error(), "必须为可写角色") || !strings.Contains(badErr.Error(), "read-only") {
		t.Fatalf("只读 coder 保存成员必须拒绝并说明真实 sandbox：%v", badErr)
	}
	p7AssertFilesEqual(t, "只读 coder 拒绝", filesBad, p7SnapshotFiles(t, roots...))
	if !reflect.DeepEqual(projBad, b.Projection().RoleTemplates) {
		t.Fatalf("只读 coder 拒绝不得改动角色投影：%+v", b.Projection().RoleTemplates)
	}
	if after := f.eng.Projection(); !reflect.DeepEqual(epBefore, after) {
		t.Fatalf("全部角色模板尝试（含合法工作区保存与拒绝）都不得触碰 Engine Projection：\nbefore=%+v\nafter=%+v", epBefore, after)
	}
}

// TestP7RoleMembersScopeRulesAndRestore 覆盖 scope 规则与恢复语义：
// effective 保存（builtin→user）；user 保存保留已有自定义 prompt；workspace 保存以当前生效模板（user 自定义
// prompt）为 base；workspace 遮蔽时显式 user 拒；显式 workspace/effective/user 恢复只删目标 scope 并按
// workspace>user>builtin 重新生效；builtin/重复恢复 no-op；无 globalDir 时 user/effective 明确拒绝、
// workspace 仍可用；workspace 可省略给用户级保存。
func TestP7RoleMembersScopeRulesAndRestore(t *testing.T) {
	e := newP7RoleEnv(t)
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{})
	globalDir := e.globalDir
	b := p7NewBackend(t, e, f, workbench.WithGlobalDir(globalDir))
	userPath := filepath.Join(globalDir, "roles", "coder.toml")
	wsPath := filepath.Join(f.repo, ".coagents", "roles", "coder.toml")
	one := func(localID, agent, model string) string {
		return fmt.Sprintf(`[{"localId":%q,"agent":%q,"model":%q}]`, localID, agent, model)
	}
	wsRoot := filepath.Join(f.repo, ".coagents")

	// a) 空 scope=effective：coder 当前为 builtin → 自动写用户级，不写工作区。
	if err := b.Submit(p7SetMembers("coder", "", f.repo, one("eff", "dsh-a", ""))); err != nil {
		t.Fatalf("effective scope 保存 builtin coder 应成功（选 user 级）: %v", err)
	}
	if _, err := os.Stat(userPath); err != nil {
		t.Fatalf("effective 保存应写用户级覆盖 %s: %v", userPath, err)
	}
	if _, err := os.Stat(wsPath); !os.IsNotExist(err) {
		t.Fatalf("effective 保存 builtin coder 不得写工作区覆盖: %v", err)
	}
	got := p7LoadRole(t, "coder", globalDir, f.repo)
	if got.Source != "user" || p7RoleMember(t, got, "eff").MemberID != "coder.eff" {
		t.Fatalf("effective 保存后应生效 user 覆盖成员 eff：source=%s members=%+v", got.Source, got.Members)
	}
	if rt := p7FindRole(t, b.Projection().RoleTemplates, "coder"); rt.Source != "user" || !rt.Modified || len(rt.Members) != 1 || rt.Members[0].LocalID != "eff" {
		t.Fatalf("Projection 应反映 eff 的 user 覆盖：%+v", rt)
	}

	// 给用户覆盖写入自定义 prompt/name：后续 user/workspace 保存都必须逐字节保留当前生效模板的其余字段。
	userTpl := p7LoadRole(t, "coder", globalDir, f.repo)
	userTpl.Decl.Prompt = "用户自定义 coder 提示词\n第二行\n 保留空白 "
	userTpl.Decl.Name = "用户 coder"
	userTpl.Decl.Description = "用户描述"
	if err := roles.SaveOverride(globalDir, userTpl); err != nil {
		t.Fatalf("写入自定义用户 coder 覆盖: %v", err)
	}
	userPrompt, userName := userTpl.Decl.Prompt, userTpl.Decl.Name
	if rt := p7FindRole(t, b.Projection().RoleTemplates, "coder"); rt.Name != userName || rt.Source != "user" {
		t.Fatalf("自定义用户覆盖应经 Projection 刷新可见：%+v", rt)
	}

	// b) 显式 user 保存：base 为当前生效 user 覆盖，保留自定义 prompt/name；成员替换为 c1。
	if err := b.Submit(p7SetMembers("coder", "user", f.repo, one("c1", "dsh-a", "model-a"))); err != nil {
		t.Fatalf("显式 user 保存 c1 应成功: %v", err)
	}
	got = p7LoadRole(t, "coder", globalDir, f.repo)
	if got.Source != "user" || got.Decl.Name != userName || got.Decl.Prompt != userPrompt || got.Decl.Description != "用户描述" {
		t.Fatalf("显式 user 保存必须保留自定义用户 prompt/name/description：%+v", got.Decl)
	}
	if m := p7RoleMember(t, got, "c1"); m.MemberID != "coder.c1" || m.AgentID != "dsh-a" ||
		m.Model != (agent.ModelChoice{Mode: "pick", InstanceID: "dsh-a", Selected: "model-a"}) {
		t.Fatalf("显式 user 保存后成员 c1 不正确：%+v", m)
	}
	if _, err := os.Stat(wsPath); !os.IsNotExist(err) {
		t.Fatalf("显式 user 保存不得写工作区覆盖: %v", err)
	}

	// c) 显式 workspace 保存：base 为当前生效 user 覆盖（自定义 prompt），写工作区覆盖且立即生效。
	if err := b.Submit(p7SetMembers("coder", "workspace", f.repo, one("w1", "dsh-b", "model-b"))); err != nil {
		t.Fatalf("显式 workspace 保存 w1 应成功: %v", err)
	}
	got = p7LoadRole(t, "coder", globalDir, f.repo)
	if got.Source != "workspace" || got.Decl.Name != userName || got.Decl.Prompt != userPrompt || got.Decl.Description != "用户描述" {
		t.Fatalf("workspace 保存必须完整保留当前生效（用户自定义）模板其余字段：source=%s decl=%+v", got.Source, got.Decl)
	}
	wantWSDecl := []agent.MemberDecl{{ID: "w1", Agent: "dsh-b", Model: "model-b"}}
	if !reflect.DeepEqual(got.Decl.Members, wantWSDecl) {
		t.Fatalf("workspace 覆盖应显式写入提交成员：got=%+v want=%+v", got.Decl.Members, wantWSDecl)
	}
	if m := p7RoleMember(t, got, "w1"); m.MemberID != "coder.w1" || m.AgentID != "dsh-b" ||
		m.Model != (agent.ModelChoice{Mode: "pick", InstanceID: "dsh-b", Selected: "model-b"}) {
		t.Fatalf("workspace 保存后成员 w1 不正确：%+v", m)
	}
	rtWS := p7FindRole(t, b.Projection().RoleTemplates, "coder")
	if rtWS.Source != "workspace" || !rtWS.Modified || !rtWS.MembersEditable || len(rtWS.Members) != 1 || rtWS.Members[0].LocalID != "w1" {
		t.Fatalf("Projection 应反映工作区覆盖生效：%+v", rtWS)
	}

	// d) workspace 覆盖存在时显式 user 保存被拒（遮蔽），文件与投影零变化。
	filesShadow := p7SnapshotFiles(t, globalDir, wsRoot)
	projShadow := b.Projection().RoleTemplates
	shadowErr := b.Submit(p7SetMembers("coder", "user", f.repo, one("u1", "dsh-a", "")))
	if shadowErr == nil || !strings.Contains(shadowErr.Error(), "工作区覆盖优先") || !strings.Contains(shadowErr.Error(), "scope=workspace") {
		t.Fatalf("workspace 覆盖遮蔽时显式 user 保存必须拒绝并说明：%v", shadowErr)
	}
	p7AssertFilesEqual(t, "workspace 遮蔽 user 保存", filesShadow, p7SnapshotFiles(t, globalDir, wsRoot))
	if !reflect.DeepEqual(projShadow, b.Projection().RoleTemplates) {
		t.Fatalf("被遮蔽的 user 保存不得改变角色投影：%+v", b.Projection().RoleTemplates)
	}

	// e) 显式 workspace 恢复：只删工作区覆盖，用户覆盖（含自定义 prompt）保留并重新露出为生效来源。
	userBytes, err := os.ReadFile(userPath)
	if err != nil {
		t.Fatalf("读取用户覆盖字节: %v", err)
	}
	if err := b.Submit(p7RestoreRole("coder", "workspace", f.repo)); err != nil {
		t.Fatalf("显式 workspace 恢复应成功: %v", err)
	}
	if _, err := os.Stat(wsPath); !os.IsNotExist(err) {
		t.Fatalf("显式 workspace 恢复应删除工作区覆盖: %v", err)
	}
	if gotBytes, err := os.ReadFile(userPath); err != nil || string(gotBytes) != string(userBytes) {
		t.Fatalf("恢复工作区覆盖不得改动用户覆盖字节：err=%v", err)
	}
	got = p7LoadRole(t, "coder", globalDir, f.repo)
	if got.Source != "user" || got.Decl.Prompt != userPrompt {
		t.Fatalf("删工作区覆盖后应露出 user 覆盖（含自定义 prompt）：source=%s", got.Source)
	}
	if m := p7RoleMember(t, got, "c1"); m.MemberID != "coder.c1" {
		t.Fatalf("露出 user 覆盖后成员应回到 c1：%+v", got.Members)
	}
	if rt := p7FindRole(t, b.Projection().RoleTemplates, "coder"); rt.Source != "user" || len(rt.Members) != 1 || rt.Members[0].LocalID != "c1" {
		t.Fatalf("Projection 应如实显示 Source=user 与 c1：%+v", rt)
	}

	// f) 重新写工作区覆盖后用空 scope=effective 恢复：只删工作区覆盖，用户覆盖字节不变。
	if err := b.Submit(p7SetMembers("coder", "workspace", f.repo, one("w1", "dsh-b", "model-b"))); err != nil {
		t.Fatalf("重写 workspace 覆盖: %v", err)
	}
	if got := p7LoadRole(t, "coder", globalDir, f.repo); got.Source != "workspace" || got.Decl.Prompt != userPrompt {
		t.Fatalf("重写 workspace 覆盖应再次生效并保留 user prompt：%+v", got.Decl)
	}
	if err := b.Submit(p7RestoreRole("coder", "", f.repo)); err != nil {
		t.Fatalf("effective 恢复应成功: %v", err)
	}
	if _, err := os.Stat(wsPath); !os.IsNotExist(err) {
		t.Fatalf("effective 恢复应删除 workspace 覆盖: %v", err)
	}
	if gotBytes, err := os.ReadFile(userPath); err != nil || string(gotBytes) != string(userBytes) {
		t.Fatalf("effective 恢复只删工作区覆盖，不得改动用户覆盖字节：err=%v", err)
	}
	if got := p7LoadRole(t, "coder", globalDir, f.repo); got.Source != "user" || got.Decl.Prompt != userPrompt || p7RoleMember(t, got, "c1").MemberID != "coder.c1" {
		t.Fatalf("effective 恢复后应露出未动的 user 覆盖 c1：%+v", got.Members)
	}

	// g) 显式 user 恢复：只删用户覆盖 → 回到 builtin 默认单成员。
	if err := b.Submit(p7RestoreRole("coder", "user", f.repo)); err != nil {
		t.Fatalf("显式 user 恢复应成功: %v", err)
	}
	if _, err := os.Stat(userPath); !os.IsNotExist(err) {
		t.Fatalf("显式 user 恢复应删除用户覆盖: %v", err)
	}
	got = p7LoadRole(t, "coder", globalDir, f.repo)
	if got.Source != "builtin" || got.Modified || len(got.Decl.Members) != 0 {
		t.Fatalf("恢复 user 覆盖后应回到 builtin（无显式成员）：source=%s modified=%v declMembers=%+v", got.Source, got.Modified, got.Decl.Members)
	}
	if len(got.Members) != 1 || got.Members[0].MemberID != "coder.coder" {
		t.Fatalf("builtin coder 应归一为单成员 coder.coder：%+v", got.Members)
	}
	rtBuiltin := p7FindRole(t, b.Projection().RoleTemplates, "coder")
	if rtBuiltin.Source != "builtin" || rtBuiltin.Modified || !rtBuiltin.MembersEditable ||
		len(rtBuiltin.Members) != 1 || rtBuiltin.Members[0].MemberID != "coder.coder" {
		t.Fatalf("Projection 应如实显示 builtin 默认成员：%+v", rtBuiltin)
	}

	// h) 重复恢复/内置无覆盖恢复均 no-op 成功；不产生任何文件。
	for i := 0; i < 2; i++ {
		if err := b.Submit(p7RestoreRole("coder", "user", f.repo)); err != nil {
			t.Fatalf("重复 user 恢复应 no-op 成功: %v", err)
		}
	}
	for _, scope := range []string{"", "user", "workspace"} {
		if err := b.Submit(p7RestoreRole("analyst", scope, f.repo)); err != nil {
			t.Fatalf("builtin analyst scope=%q 恢复应 no-op 成功: %v", scope, err)
		}
	}
	if _, err := os.Stat(userPath); !os.IsNotExist(err) {
		t.Fatalf("no-op 恢复不得创建用户覆盖: %v", err)
	}
	if _, err := os.Stat(wsPath); !os.IsNotExist(err) {
		t.Fatalf("no-op 恢复不得创建工作区覆盖: %v", err)
	}
	// 自定义/未知角色不属于 P7 可恢复范围：明确拒绝，不删 security.toml。
	if err := os.WriteFile(filepath.Join(globalDir, "roles", "security.toml"), []byte("id = \"security\"\nname = \"安全审计\"\nsandbox = \"read-only\"\nschema = \"review\"\nprompt = '''\n你是安全审计员。\n'''\n"), 0o644); err != nil {
		t.Fatalf("写 custom security: %v", err)
	}
	customErr := b.Submit(p7RestoreRole("security", "", f.repo))
	if customErr == nil || !strings.Contains(customErr.Error(), "仅支持内置角色") {
		t.Fatalf("自定义角色恢复应明确拒绝：%v", customErr)
	}
	if _, err := os.Stat(filepath.Join(globalDir, "roles", "security.toml")); err != nil {
		t.Fatalf("被拒的自定义角色恢复不得删除其文件: %v", err)
	}
	if err := os.Remove(filepath.Join(globalDir, "roles", "security.toml")); err != nil {
		t.Fatalf("清理 custom security: %v", err)
	}

	// i) 用户级保存/恢复可省略 workspace（无活动会话时 View.Workspace 为空）：只动 ~/.coagents。
	if err := b.Submit(p7SetMembers("coder", "user", "", one("g1", "dsh-a", ""))); err != nil {
		t.Fatalf("workspace 为空的 user 保存应成功: %v", err)
	}
	if got := p7LoadRole(t, "coder", globalDir, f.repo); got.Source != "user" || p7RoleMember(t, got, "g1").MemberID != "coder.g1" {
		t.Fatalf("workspace 为空时 user 保存应写全局覆盖 g1：%+v", got.Members)
	}
	if _, err := os.Stat(wsPath); !os.IsNotExist(err) {
		t.Fatalf("workspace 为空的 user 保存不得写工作区: %v", err)
	}
	if err := b.Submit(p7RestoreRole("coder", "user", "")); err != nil {
		t.Fatalf("workspace 为空的 user 恢复应成功: %v", err)
	}
	if got := p7LoadRole(t, "coder", globalDir, f.repo); got.Source != "builtin" {
		t.Fatalf("恢复后 coder 应回 builtin：%s", got.Source)
	}

	// j) 无 globalDir：user / effective（builtin→user）保存明确拒绝；scope=workspace 仍可写工作区并恢复。
	bNoGlobal := p7NewBackend(t, e, f)
	noGlobalErr := bNoGlobal.Submit(p7SetMembers("coder", "user", f.repo, one("u1", "dsh-a", "")))
	if noGlobalErr == nil || !strings.Contains(noGlobalErr.Error(), "globalDir") || !strings.Contains(noGlobalErr.Error(), "scope=workspace") {
		t.Fatalf("无 globalDir 时 user 保存必须明确拒绝并说明：%v", noGlobalErr)
	}
	if _, err := os.Stat(userPath); !os.IsNotExist(err) {
		t.Fatalf("无 globalDir 的 user 保存不得暗写任何文件: %v", err)
	}
	effNoGlobalErr := bNoGlobal.Submit(p7SetMembers("coder", "", f.repo, one("u1", "dsh-a", "")))
	if effNoGlobalErr == nil || !strings.Contains(effNoGlobalErr.Error(), "globalDir") {
		t.Fatalf("无 globalDir 时 effective（builtin→user）保存必须明确拒绝：%v", effNoGlobalErr)
	}
	if err := bNoGlobal.Submit(p7SetMembers("coder", "workspace", f.repo, one("w1", "dsh-b", "model-b"))); err != nil {
		t.Fatalf("无 globalDir 时 workspace 保存应仍可用: %v", err)
	}
	if got := p7LoadRole(t, "coder", "", f.repo); got.Source != "workspace" || p7RoleMember(t, got, "w1").MemberID != "coder.w1" {
		t.Fatalf("无 globalDir 的 workspace 覆盖应生效 w1：%+v", got.Members)
	}
	if err := bNoGlobal.Submit(p7RestoreRole("coder", "", f.repo)); err != nil {
		t.Fatalf("无 globalDir 时 effective 恢复工作区覆盖应成功: %v", err)
	}
	if _, err := os.Stat(wsPath); !os.IsNotExist(err) {
		t.Fatalf("effective 恢复应删除工作区覆盖: %v", err)
	}
	if len(f.eng.Projection().Sessions) != 0 || len(f.eng.Projection().Runs) != 0 {
		t.Fatalf("纯角色模板作用域/恢复操作不得创建 Engine 会话/run：%+v", f.eng.Projection())
	}
}

// TestP7RoleEditDoesNotCreateEngineCommandsOrRuns 直接经 Backend.Submit 锁定：角色成员保存/恢复只写/删
// 模板文件，不向 Engine 提交任何命令（Version/Store 文件不变、无会话/run），且 Projection 立即反映真实
// roles.LoadAll 结果；恢复后回到 builtin 默认单成员。
func TestP7RoleEditDoesNotCreateEngineCommandsOrRuns(t *testing.T) {
	e := newP7RoleEnv(t)
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{e.instA.ID: &p3RecordingFactsAgent{final: "不应被调用"}})
	b := p7NewBackend(t, e, f, workbench.WithGlobalDir(e.globalDir))

	epBefore := f.eng.Projection()
	storeBefore := p7SnapshotFiles(t, f.storeRoot)
	if epBefore.Version != 0 || len(epBefore.Sessions) != 0 || len(epBefore.Runs) != 0 {
		t.Fatalf("夹具前提：Engine 初始应为空（Version=0）：%+v", epBefore)
	}
	userPath := filepath.Join(e.globalDir, "roles", "coder.toml")
	wsPath := filepath.Join(f.repo, ".coagents", "roles", "coder.toml")
	if _, err := os.Stat(userPath); !os.IsNotExist(err) {
		t.Fatalf("夹具前提：不应预存用户 coder 覆盖: %v", err)
	}
	if _, err := os.Stat(wsPath); !os.IsNotExist(err) {
		t.Fatalf("夹具前提：不应预存工作区 coder 覆盖: %v", err)
	}

	members := `[{"localId":"coder-1","agent":"dsh-a","model":"model-a"},{"localId":"coder-2","agent":"dsh-b","model":""}]`
	if err := b.Submit(p7SetMembers("coder", "user", f.repo, members)); err != nil {
		t.Fatalf("set-role-members 应成功: %v", err)
	}
	epAfterSave := f.eng.Projection()
	if epAfterSave.Version != epBefore.Version || !reflect.DeepEqual(epBefore, epAfterSave) {
		t.Fatalf("set-role-members 不得向 Engine 提交任何命令：\nbefore=%+v\nafter=%+v", epBefore, epAfterSave)
	}
	storeAfterSave := p7SnapshotFiles(t, f.storeRoot)
	if !reflect.DeepEqual(storeBefore, storeAfterSave) {
		t.Fatalf("set-role-members 不得改 Engine Store：\nbefore=%v\nafter=%v", p7FileKeys(storeBefore), p7FileKeys(storeAfterSave))
	}
	rtSave := p7FindRole(t, b.Projection().RoleTemplates, "coder")
	if rtSave.Source != "user" || !rtSave.Modified || !rtSave.MembersEditable || !rtSave.Enabled || rtSave.Sandbox != "workspace-write" {
		t.Fatalf("保存后 Projection coder 摘要应反映 user 覆盖且可编辑：%+v", rtSave)
	}
	wantMembers := []ui.RoleMemberSummary{
		{LocalID: "coder-1", MemberID: "coder.coder-1", AgentID: "dsh-a", Model: "model-a", ModelMode: "pick"},
		{LocalID: "coder-2", MemberID: "coder.coder-2", AgentID: "dsh-b", Model: "", ModelMode: "follow"},
	}
	if !reflect.DeepEqual(rtSave.Members, wantMembers) {
		t.Fatalf("Projection coder.Members 应来自真实 LoadAll：got=%+v want=%+v", rtSave.Members, wantMembers)
	}
	if got := p7LoadRole(t, "coder", e.globalDir, f.repo); got.Source != "user" || !reflect.DeepEqual(got.Decl.Members, []agent.MemberDecl{
		{ID: "coder-1", Agent: "dsh-a", Model: "model-a"}, {ID: "coder-2", Agent: "dsh-b", Model: ""},
	}) {
		t.Fatalf("磁盘 coder 覆盖应为提交的显式成员：%+v", got.Decl.Members)
	}

	if err := b.Submit(p7RestoreRole("coder", "", f.repo)); err != nil {
		t.Fatalf("restore-role-default 应成功: %v", err)
	}
	if _, err := os.Stat(userPath); !os.IsNotExist(err) {
		t.Fatalf("effective 恢复应删除用户 coder 覆盖: %v", err)
	}
	epAfterRestore := f.eng.Projection()
	if !reflect.DeepEqual(epBefore, epAfterRestore) || epAfterRestore.Version != epBefore.Version {
		t.Fatalf("restore-role-default 不得向 Engine 提交任何命令：\nbefore=%+v\nafter=%+v", epBefore, epAfterRestore)
	}
	storeAfterRestore := p7SnapshotFiles(t, f.storeRoot)
	if !reflect.DeepEqual(storeBefore, storeAfterRestore) {
		t.Fatalf("restore-role-default 不得改 Engine Store：\nbefore=%v\nafter=%v", p7FileKeys(storeBefore), p7FileKeys(storeAfterRestore))
	}
	rtRestore := p7FindRole(t, b.Projection().RoleTemplates, "coder")
	if rtRestore.Source != "builtin" || rtRestore.Modified || !rtRestore.MembersEditable ||
		len(rtRestore.Members) != 1 || rtRestore.Members[0].MemberID != "coder.coder" {
		t.Fatalf("恢复后 Projection coder 应为 builtin 默认单成员：%+v", rtRestore)
	}
}

// TestP7RoleMembersAllowCustomModelWhenCatalogEmpty 冻结模型校验口径（§3.2.4）：实例
// Caps.ModelOverride=true 且已探测 Models 为空（无目录可对）时允许任意非空模型 ID，与
// driverboot.normalizeModelChoice 同口径；保存后磁盘/Projection 保留该 pick。Models 非空时必须命中
// 目录已由拒绝矩阵（模型不在实例目录）覆盖；不支持 ModelOverride 的 pick 也已覆盖。
func TestP7RoleMembersAllowCustomModelWhenCatalogEmpty(t *testing.T) {
	e := newP7RoleEnv(t)
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{})
	b := p7NewBackend(t, e, f, workbench.WithGlobalDir(e.globalDir))
	members := `[{"localId":"r-open","agent":"dsh-openmodel","model":"custom-model-x"}]`
	if err := b.Submit(p7SetMembers("reviewer", "user", f.repo, members)); err != nil {
		t.Fatalf("Models 为空且 Caps.ModelOverride=true 时应允许任意非空模型（同 driverboot 口径）: %v", err)
	}
	got := p7LoadRole(t, "reviewer", e.globalDir, f.repo)
	if got.Source != "user" {
		t.Fatalf("reviewer 保存应落为用户级覆盖：source=%s", got.Source)
	}
	m := p7RoleMember(t, got, "r-open")
	if m.MemberID != "reviewer.r-open" || m.AgentID != "dsh-openmodel" ||
		m.Model != (agent.ModelChoice{Mode: "pick", InstanceID: "dsh-openmodel", Selected: "custom-model-x"}) {
		t.Fatalf("空模型目录实例上的自定义模型应保持 pick 并绑定该实例：%+v", m)
	}
	rt := p7FindRole(t, b.Projection().RoleTemplates, "reviewer")
	if rt.Source != "user" || rt.Sandbox != "read-only" || len(rt.Members) != 1 ||
		rt.Members[0].LocalID != "r-open" || rt.Members[0].AgentID != "dsh-openmodel" ||
		rt.Members[0].Model != "custom-model-x" || rt.Members[0].ModelMode != "pick" {
		t.Fatalf("Projection 应如实携带空模型目录实例上的自定义 pick：%+v", rt)
	}
	if ep := f.eng.Projection(); len(ep.Sessions) != 0 || len(ep.Runs) != 0 || ep.Version != 0 {
		t.Fatalf("保存角色成员不得调用 Engine：%+v", ep)
	}
}

// TestP7RoleMembersDefaultRoleMemberDeclarationOrder 覆盖 I-1：多成员默认角色的默认成员是
// buildStartPayload/defaultReadOnlyMember 同口径的「FrozenRules.Roles 声明序中 defaultRole 的首个启用
// 成员」，不是 role.role 或字典序。声明序 [lead@dsh-a follow, aaa@dsh-b pick model-b] 时：
//   - 冻结 ws-1 的默认成员是 analyst.lead（follow/dsh-a），aaa 仍是 dsh-b pick model-b；
//   - 新草稿 ws-2 继承 lead 的 Model=""、DriverID=dsh-a（不是 aaa 的 model-b/dsh-b），首条输入成功；
//   - 子测 B 让 aaa 的 model-b 也在 lead 的实例目录（交集）中：旧字典序实现会把 model-b 静默套给 lead，
//     仍必须冻结/草稿/会话 Projection 的 Model/DriverID 全部取 lead 的 follow/bind.Driver 值。
func TestP7RoleMembersDefaultRoleMemberDeclarationOrder(t *testing.T) {
	t.Run("aaa 模型不在 lead 实例目录", func(t *testing.T) { p7RunDefaultRoleMemberOrderCase(t, false) })
	t.Run("aaa 模型也在 lead 实例目录（交集不串模型）", func(t *testing.T) { p7RunDefaultRoleMemberOrderCase(t, true) })
}

func p7RunDefaultRoleMemberOrderCase(t *testing.T, overlapModelInLeadInstance bool) {
	t.Helper()
	e := newP7RoleEnv(t)
	if overlapModelInLeadInstance {
		// dsh-a 的模型目录也加入 model-b：使 aaa 的 pick 在 lead 的实例上同样合法，旧实现不会在预检/启动
		// 失败而会静默把 aaa 的模型套给 lead。
		e.instances[0].Models = append(append([]agent.ModelInfo(nil), e.instances[0].Models...), agent.ModelInfo{ID: "model-b", Name: "Model B"})
	}
	fake := &p3RecordingFactsAgent{final: "p7 default member order", facts: agent.StopFacts{ProcessTreeReaped: true, ClosedOutputs: true}}
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{e.instA.ID: fake, e.instB.ID: fake})
	b := p7NewBackend(t, e, f, workbench.WithGlobalDir(e.globalDir), workbench.WithMissionRef("refs/heads/main"))

	members := `[{"localId":"lead","agent":"dsh-a","model":""},{"localId":"aaa","agent":"dsh-b","model":"model-b"}]`
	if err := b.Submit(p7SetMembers("analyst", "user", f.repo, members)); err != nil {
		t.Fatalf("保存 analyst 声明序 [lead, aaa] 应成功: %v", err)
	}
	got := p7LoadRole(t, "analyst", e.globalDir, f.repo)
	if got.Source != "user" || len(got.Members) != 2 || got.Members[0].LocalID != "lead" || got.Members[1].LocalID != "aaa" {
		t.Fatalf("analyst 覆盖应保留声明顺序 [lead, aaa]：source=%s members=%+v", got.Source, got.Members)
	}
	leadDecl := p7RoleMember(t, got, "lead")
	aaaDecl := p7RoleMember(t, got, "aaa")
	if leadDecl.MemberID != "analyst.lead" || leadDecl.AgentID != "dsh-a" || leadDecl.Model != (agent.ModelChoice{Mode: "follow", InstanceID: "dsh-a"}) {
		t.Fatalf("lead 应归一为 follow@dsh-a：%+v", leadDecl)
	}
	if aaaDecl.MemberID != "analyst.aaa" || aaaDecl.AgentID != "dsh-b" ||
		aaaDecl.Model != (agent.ModelChoice{Mode: "pick", InstanceID: "dsh-b", Selected: "model-b"}) {
		t.Fatalf("aaa 应归一为 pick model-b@dsh-b：%+v", aaaDecl)
	}

	// 冻结 ws-1：默认成员是声明序首个 analyst 成员 analyst.lead。
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "默认成员声明序首步"}); err != nil {
		t.Fatalf("保存 analyst 多成员后首条输入应成功冻结: %v", err)
	}
	run1, rs1 := p2CurrentRun(t, f, "ws-1")
	step1 := p2StepByKind(t, rs1, engine.StepKindInitial)
	p2WaitStep(t, f, run1, step1.ID, engine.StepDone)
	ep1 := f.eng.Projection()
	sess1 := ep1.Sessions["ws-1"]
	if len(sess1.FrozenRules.Roles) != 4 {
		t.Fatalf("ws-1 应冻结 analyst 2 成员 + coder + reviewer 共 4 个成员：%+v", sess1.FrozenRules.Roles)
	}
	leadIdx, aaaIdx := -1, -1
	for i, r := range sess1.FrozenRules.Roles {
		switch string(r.Member) {
		case "analyst.lead":
			leadIdx = i
		case "analyst.aaa":
			aaaIdx = i
		}
	}
	if leadIdx < 0 || aaaIdx < 0 || leadIdx >= aaaIdx {
		t.Fatalf("声明序应保证 analyst.lead 在 FrozenRules.Roles 中先于 analyst.aaa：lead=%d aaa=%d roles=%+v", leadIdx, aaaIdx, sess1.FrozenRules.Roles)
	}
	leadFrozen := p7FrozenMember(sess1, "analyst.lead")
	aaaFrozen := p7FrozenMember(sess1, "analyst.aaa")
	if leadFrozen.AgentID != "dsh-a" || leadFrozen.Model != (agent.ModelChoice{Mode: "follow", InstanceID: "dsh-a"}) {
		t.Fatalf("冻结 analyst.lead 应 follow@dsh-a：%+v", leadFrozen)
	}
	if aaaFrozen.AgentID != "dsh-b" || aaaFrozen.Model != (agent.ModelChoice{Mode: "pick", InstanceID: "dsh-b", Selected: "model-b"}) {
		t.Fatalf("冻结 analyst.aaa 应 pick model-b@dsh-b：%+v", aaaFrozen)
	}
	// 会话 Projection.Model/DriverID 必须来自 lead（follow → Model 空；DriverID=bind.Driver），不得是 aaa
	// 的 model-b/dsh-b。
	s1 := p2FindSession(t, b.Projection(), "ws-1")
	if s1.Model != "" || s1.DriverID != dsh.Name {
		t.Fatalf("ws-1 Projection.Model/DriverID 应来自默认成员 lead（follow/驱动种类 %q），实际 model=%q driver=%q", dsh.Name, s1.Model, s1.DriverID)
	}

	// new-session 草稿继承 lead：Model 空、DriverID 是 lead 已解析实例 dsh-a（不是 aaa 的 dsh-b）。
	if err := b.Submit(ui.Command{Kind: "new-session", Workspace: f.repo}); err != nil {
		t.Fatalf("new-session: %v", err)
	}
	d2 := p2FindSession(t, b.Projection(), "ws-2")
	if d2.Frozen || d2.DefaultRole != "analyst" || d2.Model != "" || d2.DriverID != e.instA.ID {
		t.Fatalf("新草稿应继承默认成员 lead 的 Model=\"\"/DriverID=%q，不得串到 aaa 的 model-b/%q：%+v", e.instA.ID, e.instB.ID, d2)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-2", Text: "新会话沿用 lead"}); err != nil {
		t.Fatalf("继承 lead 的新草稿首条输入应成功（不得因 aaa 的模型/实例而失败）: %v", err)
	}
	run2, rs2 := p2CurrentRun(t, f, "ws-2")
	step2 := p2StepByKind(t, rs2, engine.StepKindInitial)
	p2WaitStep(t, f, run2, step2.ID, engine.StepDone)
	sess2 := f.eng.Projection().Sessions["ws-2"]
	lead2 := p7FrozenMember(sess2, "analyst.lead")
	if lead2 == nil || lead2.AgentID != "dsh-a" || lead2.Model.Mode != "follow" || lead2.Model.Selected != "" || lead2.Model.InstanceID != "dsh-a" {
		t.Fatalf("新冻结会话说 analyst.lead 必须保持 follow@dsh-a（不得套用 aaa 的 model-b）：%+v", lead2)
	}
	bind := sess2.Bindings["analyst.lead"]
	if bind.AgentID != "dsh-a" || bind.Driver != dsh.Name || bind.Model.Mode != "follow" || bind.Model.Selected != "" ||
		bind.Model.InstanceID != "dsh-a" || bind.EntryVersion != p3InstanceVersion {
		t.Fatalf("新冻结会话 analyst.lead 绑定应解析为 follow@dsh-a/驱动种类 %q：%+v", dsh.Name, bind)
	}
	if a2 := p7FrozenMember(sess2, "analyst.aaa"); a2 == nil || a2.AgentID != "dsh-b" || a2.Model.Mode != "pick" || a2.Model.Selected != "model-b" {
		t.Fatalf("新冻结会话 analyst.aaa 自身仍应 pick model-b@dsh-b：%+v", a2)
	}
	s2 := p2FindSession(t, b.Projection(), "ws-2")
	if s2.Model != "" || s2.DriverID != dsh.Name {
		t.Fatalf("ws-2 会话 Projection.Model/DriverID 应来自 lead：model=%q driver=%q", s2.Model, s2.DriverID)
	}
}

// TestP7RoleEditAfterRestartAcceptsRestoredSessionWorkspace 覆盖 I-2：用真实 OpenEngineApp/Engine/store
// 在同一 DataRoot 上关闭后重启（不传 Workspaces，模拟 -backend engine 不带 -dir 重启：b.workspaces 为空、旧
// 会话由 Engine loadFromDisk 恢复为活动会话）。经 M3 OpenRoleEditor→SaveRoleDraft（user 与 workspace scope）
// 与 RestoreRoleDefault（workspace/user/effective）应能在恢复会话的 Dir 上真实写/删角色模板；任意未知路径
// 仍被拒且零副作用。
func TestP7RoleEditAfterRestartAcceptsRestoredSessionWorkspace(t *testing.T) {
	e := newP7RoleEnv(t)
	fake := &p3RecordingFactsAgent{final: "p7 restart fake", facts: agent.StopFacts{ProcessTreeReaped: true, ClosedOutputs: true}}
	agents := map[string]agent.Agent{e.instA.ID: fake, e.instB.ID: fake}
	f := p3NewFixtureWithAgents(t, agents)
	cert := e.boot.CertFor(dsh.Name, e.entry)
	if cert == nil {
		t.Fatal("夹具前提：env.boot 应有与 entry 匹配的 dsh 证书")
	}
	dataRoot := t.TempDir()
	cfg := workbench.EngineAppOptions{
		DataRoot: dataRoot, GlobalDir: e.globalDir, PermissionModes: p3Perms(),
		Manifests: map[string]*calibration.Manifest{dsh.Name: cert},
		Instances: e.instances, Agents: agents, MissionRef: "refs/heads/main",
	}
	app1, err := workbench.OpenEngineApp(context.Background(), cfg)
	if err != nil {
		t.Fatalf("第一次 OpenEngineApp: %v", err)
	}
	closed1 := false
	defer func() {
		if !closed1 {
			_ = app1.Close()
		}
	}()
	m3a := ui.NewM3Controller(app1.Backend)
	if err := m3a.OpenWorkspace(f.repo); err != nil {
		t.Fatalf("第一次 M3 OpenWorkspace: %v", err)
	}
	if err := m3a.SubmitInput("P7 重启前首条输入"); err != nil {
		t.Fatalf("第一次提交首条输入冻结 ws-1: %v", err)
	}
	run1, rs1 := p2CurrentRun(t, &fixture{eng: app1.Engine}, "ws-1")
	step1 := p2StepByKind(t, rs1, engine.StepKindInitial)
	p2WaitStep(t, &fixture{eng: app1.Engine}, run1, step1.ID, engine.StepDone)
	if got := app1.Backend.Projection(); len(got.Workspaces) != 1 || got.Workspaces[0] != f.repo {
		t.Fatalf("夹具前提：第一次运行 open-workspace 后本地 Workspaces 应含 %q：%v", f.repo, got.Workspaces)
	}
	if err := app1.Close(); err != nil {
		t.Fatalf("关闭第一次 EngineApp: %v", err)
	}
	closed1 = true

	// 重启：同一 DataRoot/证书/实例，但不传 Workspaces（cfg.Workspaces 保持空）。
	app2, err := workbench.OpenEngineApp(context.Background(), cfg)
	if err != nil {
		t.Fatalf("第二次 OpenEngineApp（同一 DataRoot 重启）: %v", err)
	}
	defer func() { _ = app2.Close() }()
	restored := app2.Backend.Projection()
	if len(restored.Workspaces) != 0 {
		t.Fatalf("重启后 Backend 未传 WithWorkspaces 时本地 Workspaces 应为空：%v", restored.Workspaces)
	}
	if restored.ActiveSessionID != "ws-1" {
		t.Fatalf("重启后应恢复 ws-1 为活动会话：%q", restored.ActiveSessionID)
	}
	if len(restored.Sessions) != 1 || restored.Sessions[0].ID != "ws-1" || !restored.Sessions[0].Frozen {
		t.Fatalf("重启后 Projection.Sessions[0] 应为恢复的冻结会话 ws-1：%+v", restored.Sessions)
	}

	m3 := ui.NewM3Controller(app2.Backend)
	v := m3.View()
	if v.ActiveSessionID != "ws-1" || v.Workspace != f.repo {
		t.Fatalf("重启后 M3 活动会话/Workspace 应来自恢复会话（ws-1/%q）：active=%q workspace=%q", f.repo, v.ActiveSessionID, v.Workspace)
	}
	if len(v.RoleTemplates) != 3 {
		t.Fatalf("重启后 RoleTemplates 应从恢复会话 Dir 真实加载 3 个内置模板：%+v", v.RoleTemplates)
	}
	userCoder := filepath.Join(e.globalDir, "roles", "coder.toml")
	wsCoder := filepath.Join(f.repo, ".coagents", "roles", "coder.toml")
	one := func(localID, agent, model string) string {
		return fmt.Sprintf(`[{"localId":%q,"agent":%q,"model":%q}]`, localID, agent, model)
	}

	// 1) 重启后 user scope：M3 OpenRoleEditor→改成员→SaveRoleDraft 成功且真实写盘。
	if err := m3.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("重启后 OpenRoleEditor(coder): %v", err)
	}
	if e := m3.View().RoleEdit; e == nil || e.Workspace != f.repo || e.Scope != "user" || len(e.Members) != 1 ||
		e.Members[0].LocalID != "coder" || e.Members[0].AgentID != "" || e.Members[0].Model != "" {
		t.Fatalf("重启后 coder 编辑器初始草稿应来自恢复会话 Dir 的 builtin 模板：%+v", e)
	}
	if err := m3.SetRoleMemberField(0, "agent", "dsh-a"); err != nil {
		t.Fatalf("重启后 SetRoleMemberField(agent): %v", err)
	}
	if err := m3.SetRoleMemberField(0, "model", "model-a"); err != nil {
		t.Fatalf("重启后 SetRoleMemberField(model): %v", err)
	}
	if err := m3.SaveRoleDraft(); err != nil {
		t.Fatalf("重启后 M3 SaveRoleDraft(user scope) 应成功（b.workspaces 为空但恢复会话 Dir 是已打开工作区）: %v", err)
	}
	if _, err := os.Stat(userCoder); err != nil {
		t.Fatalf("重启后 user 保存应真实写入 %s: %v", userCoder, err)
	}
	if got := p7LoadRole(t, "coder", e.globalDir, f.repo); got.Source != "user" || p7RoleMember(t, got, "coder").AgentID != "dsh-a" ||
		p7RoleMember(t, got, "coder").Model.Selected != "model-a" {
		t.Fatalf("重启后 user 覆盖内容不正确：source=%s members=%+v", got.Source, got.Members)
	}
	if rt := p7FindRole(t, app2.Backend.Projection().RoleTemplates, "coder"); rt.Source != "user" || !rt.MembersEditable ||
		len(rt.Members) != 1 || rt.Members[0].AgentID != "dsh-a" || rt.Members[0].Model != "model-a" {
		t.Fatalf("重启后 Projection 应反映 user 覆盖：%+v", rt)
	}

	// 2) 重启后 workspace scope：再编辑 coder→scope=workspace→Save，写工作区覆盖并立即生效。
	if err := m3.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("重启后再次 OpenRoleEditor(coder): %v", err)
	}
	if err := m3.SetRoleMemberField(0, "localId", "w1"); err != nil {
		t.Fatalf("重启后 SetRoleMemberField(localId): %v", err)
	}
	if err := m3.SetRoleDraftScope("workspace"); err != nil {
		t.Fatalf("重启后 SetRoleDraftScope: %v", err)
	}
	if err := m3.SaveRoleDraft(); err != nil {
		t.Fatalf("重启后 M3 SaveRoleDraft(workspace scope) 应成功: %v", err)
	}
	if _, err := os.Stat(wsCoder); err != nil {
		t.Fatalf("重启后 workspace 保存应真实写入 %s: %v", wsCoder, err)
	}
	if got := p7LoadRole(t, "coder", e.globalDir, f.repo); got.Source != "workspace" || p7RoleMember(t, got, "w1").AgentID != "dsh-a" {
		t.Fatalf("重启后 workspace 覆盖应生效 w1：source=%s members=%+v", got.Source, got.Members)
	}

	// 3) 重启后恢复：显式 workspace → 删工作区露出 user；重写后 effective → 只删工作区；user → 回 builtin。
	if err := m3.RestoreRoleDefault("coder", "workspace"); err != nil {
		t.Fatalf("重启后 RestoreRoleDefault(workspace): %v", err)
	}
	if _, err := os.Stat(wsCoder); !os.IsNotExist(err) {
		t.Fatalf("重启后显式 workspace 恢复应删除工作区覆盖: %v", err)
	}
	if got := p7LoadRole(t, "coder", e.globalDir, f.repo); got.Source != "user" || p7RoleMember(t, got, "coder").AgentID != "dsh-a" {
		t.Fatalf("重启后删工作区覆盖应露出 user 覆盖：source=%s members=%+v", got.Source, got.Members)
	}
	if err := m3.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("重启后第三次 OpenRoleEditor(coder): %v", err)
	}
	if err := m3.SetRoleDraftScope("workspace"); err != nil {
		t.Fatalf("重启后第三次 SetRoleDraftScope: %v", err)
	}
	if err := m3.SaveRoleDraft(); err != nil {
		t.Fatalf("重启后重写 workspace 覆盖: %v", err)
	}
	if got := p7LoadRole(t, "coder", e.globalDir, f.repo); got.Source != "workspace" {
		t.Fatalf("重启后重写 workspace 覆盖应再次生效：source=%s", got.Source)
	}
	if err := m3.RestoreRoleDefault("coder", ""); err != nil {
		t.Fatalf("重启后 effective RestoreRoleDefault: %v", err)
	}
	if _, err := os.Stat(wsCoder); !os.IsNotExist(err) {
		t.Fatalf("重启后 effective 恢复应删除工作区覆盖: %v", err)
	}
	if _, err := os.Stat(userCoder); err != nil {
		t.Fatalf("重启后 effective 恢复不得删除用户覆盖: %v", err)
	}
	if got := p7LoadRole(t, "coder", e.globalDir, f.repo); got.Source != "user" {
		t.Fatalf("重启后 effective 恢复应露出 user 覆盖：source=%s", got.Source)
	}
	if err := m3.RestoreRoleDefault("coder", "user"); err != nil {
		t.Fatalf("重启后 RestoreRoleDefault(user): %v", err)
	}
	if _, err := os.Stat(userCoder); !os.IsNotExist(err) {
		t.Fatalf("重启后 user 恢复应删除用户覆盖: %v", err)
	}
	if got := p7LoadRole(t, "coder", e.globalDir, f.repo); got.Source != "builtin" || len(got.Decl.Members) != 0 {
		t.Fatalf("重启后 user 恢复应回到 builtin coder：source=%s declMembers=%+v", got.Source, got.Decl.Members)
	}

	// 4) 未知/未登记 workspace 仍被拒（user 与 workspace scope 都拒），零文件变化。
	filesBefore := p7SnapshotFiles(t, e.globalDir, filepath.Join(f.repo, ".coagents"))
	unknown := filepath.Join(t.TempDir(), "not-open")
	for _, scope := range []string{"workspace", "user"} {
		err := app2.Backend.Submit(p7SetMembers("coder", scope, unknown, one("c1", "dsh-a", "")))
		if err == nil || !strings.Contains(err.Error(), "尚未打开") || !strings.Contains(err.Error(), "not-open") {
			t.Fatalf("重启后未知 workspace scope=%s 必须被拒并说明：%v", scope, err)
		}
		p7AssertFilesEqual(t, "未知 workspace scope="+scope, filesBefore, p7SnapshotFiles(t, e.globalDir, filepath.Join(f.repo, ".coagents")))
	}
	errUnknownRestore := app2.Backend.Submit(p7RestoreRole("coder", "workspace", unknown))
	if errUnknownRestore == nil || !strings.Contains(errUnknownRestore.Error(), "尚未打开") {
		t.Fatalf("重启后未知 workspace 的恢复默认也必须被拒：%v", errUnknownRestore)
	}
	p7AssertFilesEqual(t, "未知 workspace 恢复默认", filesBefore, p7SnapshotFiles(t, e.globalDir, filepath.Join(f.repo, ".coagents")))
}

// TestP7RoleMembersSaveWithoutDriverBootSkipsBindingPreflight 覆盖 M-2：b.boot==nil（legacy/嵌入，无
// driverboot 解析）时与 buildStartPayload 对齐不做整组 ResolveBindings 预检（roles.ValidateEntryBinding
// 不补空 selector 继承，对 builtin 空 agent 成员恒拒）。WithDriverBoot(nil, instances) 提供启动快照时，
// 成员级校验仍生效，保存应成功；生产 OpenEngineApp 恒注入 boot→走 ResolveBindings。
func TestP7RoleMembersSaveWithoutDriverBootSkipsBindingPreflight(t *testing.T) {
	e := newP7RoleEnv(t)
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{})
	b := p2Backend(t, f,
		workbench.WithGlobalDir(e.globalDir),
		workbench.WithWorkspaces(f.repo),
		workbench.WithDriverBoot(nil, []discovery.Instance{e.instA, e.instB}),
	)
	members := `[{"localId":"c1","agent":"dsh-a","model":"model-a"},{"localId":"c2","agent":"dsh-b","model":""}]`
	if err := b.Submit(p7SetMembers("coder", "user", f.repo, members)); err != nil {
		t.Fatalf("boot==nil 的 legacy 路径保存 coder 成员应成功（跳过整组绑定预检）: %v", err)
	}
	got := p7LoadRole(t, "coder", e.globalDir, f.repo)
	if got.Source != "user" || len(got.Members) != 2 || got.Members[0].MemberID != "coder.c1" || got.Members[1].MemberID != "coder.c2" {
		t.Fatalf("boot==nil 保存应真实落盘显式成员：source=%s members=%+v", got.Source, got.Members)
	}
	if rt := p7FindRole(t, b.Projection().RoleTemplates, "coder"); rt.Source != "user" || len(rt.Members) != 2 || !rt.MembersEditable {
		t.Fatalf("boot==nil 保存后 Projection 应反映覆盖成员：%+v", rt)
	}
	// 跳过整组绑定预检不等于跳过成员级校验：未知实例仍被拒（此分支无副作用）。
	filesBefore := p7SnapshotFiles(t, e.globalDir, filepath.Join(f.repo, ".coagents"))
	if err := b.Submit(p7SetMembers("coder", "user", f.repo, `[{"localId":"bad","agent":"ghost","model":""}]`)); err == nil ||
		!strings.Contains(err.Error(), "实例不存在") {
		t.Fatalf("boot==nil 仍必须做成员级实例/状态/模型校验：%v", err)
	}
	p7AssertFilesEqual(t, "boot==nil 成员级拒绝", filesBefore, p7SnapshotFiles(t, e.globalDir, filepath.Join(f.repo, ".coagents")))
	if ep := f.eng.Projection(); len(ep.Sessions) != 0 || len(ep.Runs) != 0 || ep.Version != 0 {
		t.Fatalf("保存角色成员不得调用 Engine：%+v", ep)
	}
}

// TestP7RoleNewSessionInheritsResolvedInstanceOnlyWhenStillRegistered 覆盖 M-3：new-session 仅在默认成员
// 已解析实例仍在 b.instances 时继承其实例 ID；实例已消失（重启后旧实例不在快照、同驱动另有可用实例）
// 时留空，由 ResolveBindings 的既有空 selector 规则选当前可用实例（不回退到歧义的 Driver kind，也不
// 让旧可成功路径变失败）。
func TestP7RoleNewSessionInheritsResolvedInstanceOnlyWhenStillRegistered(t *testing.T) {
	e := newP7RoleEnv(t)
	fake := &p3RecordingFactsAgent{final: "p7 m3 inheritance", facts: agent.StopFacts{ProcessTreeReaped: true, ClosedOutputs: true}}
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{e.instA.ID: fake, e.instB.ID: fake})
	b1 := p7NewBackend(t, e, f, workbench.WithGlobalDir(e.globalDir), workbench.WithMissionRef("refs/heads/main"))
	if err := b1.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	if err := b1.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "旧实例可用时的会话"}); err != nil {
		t.Fatalf("首条输入冻结 ws-1: %v", err)
	}
	run1, rs1 := p2CurrentRun(t, f, "ws-1")
	step1 := p2StepByKind(t, rs1, engine.StepKindInitial)
	p2WaitStep(t, f, run1, step1.ID, engine.StepDone)
	if bind := f.eng.Projection().Sessions["ws-1"].Bindings[p2AnalystMember]; bind.AgentID != e.instA.ID {
		t.Fatalf("夹具前提：ws-1 默认成员应解析到旧实例 %s：%+v", e.instA.ID, bind)
	}

	// 新 Backend 只登记 dsh-b（与旧实例同驱动、同入口/证书，但 dsh-a 已不在启动快照）。
	b2 := p2Backend(t, f,
		workbench.WithGlobalDir(e.globalDir),
		workbench.WithDriverBoot(e.boot, []discovery.Instance{e.instB}),
		workbench.WithMissionRef("refs/heads/main"),
	)
	if err := b2.Submit(ui.Command{Kind: "new-session", Workspace: f.repo}); err != nil {
		t.Fatalf("new-session: %v", err)
	}
	d2 := p2FindSession(t, b2.Projection(), "ws-2")
	if d2.Frozen || d2.DefaultRole != "analyst" || d2.Model != "" || d2.DriverID != "" {
		t.Fatalf("默认成员已解析实例 dsh-a 不在 b.instances 时草稿 DriverID 应留空（走既有选择规则），不得继承失效 dsh-a：%+v", d2)
	}
	if err := b2.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-2", Text: "旧实例消失后仍可新建会话"}); err != nil {
		t.Fatalf("旧实例消失但同驱动仍有可用实例时 new-session 草稿应可提交（留空由预检按既有规则选择）: %v", err)
	}
	run2, rs2 := p2CurrentRun(t, f, "ws-2")
	step2 := p2StepByKind(t, rs2, engine.StepKindInitial)
	p2WaitStep(t, f, run2, step2.ID, engine.StepDone)
	sess2 := f.eng.Projection().Sessions["ws-2"]
	if bind := sess2.Bindings[p2AnalystMember]; bind.AgentID != e.instB.ID || bind.Driver != dsh.Name || bind.Model.Mode != "follow" {
		t.Fatalf("留空 selector 后应由 ResolveBindings 选择当前可用实例 dsh-b：%+v", bind)
	}
	if len(sess2.FrozenRules.Roles) != 3 {
		t.Fatalf("新会话应正常冻结 3 个 builtin 成员：%+v", sess2.FrozenRules.Roles)
	}
}

// TestP7RoleMembersLocalIDBoundaryAndCasePreserved 冻结 localID 规则边界：32 字符合法（33 已在拒绝矩阵
// 覆盖），并保留大小写/下划线/连字符原文；归一 MemberID 为 <role>.<localID>，磁盘显式成员与 Projection 一致。
func TestP7RoleMembersLocalIDBoundaryAndCasePreserved(t *testing.T) {
	e := newP7RoleEnv(t)
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{})
	b := p7NewBackend(t, e, f, workbench.WithGlobalDir(e.globalDir))
	longID := strings.Repeat("A", 32)
	mixed := "Coder-One_2"
	members := fmt.Sprintf(`[{"localId":%q,"agent":"dsh-a","model":""},{"localId":%q,"agent":"dsh-b","model":""}]`, mixed, longID)
	if err := b.Submit(p7SetMembers("coder", "user", f.repo, members)); err != nil {
		t.Fatalf("32 字符 localID 与混合大小写应合法可保存: %v", err)
	}
	got := p7LoadRole(t, "coder", e.globalDir, f.repo)
	if len(got.Decl.Members) != 2 || got.Decl.Members[0].ID != mixed || got.Decl.Members[1].ID != longID {
		t.Fatalf("localID 原文/大小写/顺序必须保留：%+v", got.Decl.Members)
	}
	for _, want := range []struct{ local, member, agent string }{
		{mixed, "coder." + mixed, "dsh-a"},
		{longID, "coder." + longID, "dsh-b"},
	} {
		m := p7RoleMember(t, got, want.local)
		if m.MemberID != agent.MemberID(want.member) || m.AgentID != want.agent {
			t.Fatalf("localID %q 应归一为 %q@%s：%+v", want.local, want.member, want.agent, m)
		}
	}
	rt := p7FindRole(t, b.Projection().RoleTemplates, "coder")
	if len(rt.Members) != 2 || rt.Members[0].LocalID != mixed || rt.Members[0].MemberID != "coder."+mixed ||
		rt.Members[1].LocalID != longID || rt.Members[1].MemberID != "coder."+longID {
		t.Fatalf("Projection.Members 应保留 localID 原文/大小写与顺序：%+v", rt.Members)
	}
}

// TestP7RoleMembersPreflightReportsCertAndPermissionFailures 覆盖证书/权限同源预检失败路径：
// 无与入口匹配的有效校准证书、缺 dsh PermissionModes[workspace-write] 时保存均失败、零文件改动，
// 错误保留 driverboot 的真实原因；补齐证书+权限后同一请求成功。
func TestP7RoleMembersPreflightReportsCertAndPermissionFailures(t *testing.T) {
	const one = `[{"localId":"c1","agent":"dsh-a","model":""}]`
	t.Run("缺证书", func(t *testing.T) {
		e := newP7RoleEnv(t)
		f := p3NewFixtureWithAgents(t, map[string]agent.Agent{})
		bootNoCert := p3Boot(t, e.globalDir, nil, p3Perms())
		b := p2Backend(t, f,
			workbench.WithGlobalDir(e.globalDir),
			workbench.WithWorkspaces(f.repo),
			workbench.WithDriverBoot(bootNoCert, e.instances),
		)
		roots := []string{e.globalDir, filepath.Join(f.repo, ".coagents")}
		filesBefore := p7SnapshotFiles(t, roots...)
		projBefore := b.Projection().RoleTemplates
		err := b.Submit(p7SetMembers("coder", "user", f.repo, one))
		if err == nil || !strings.Contains(err.Error(), "校准证书") || !strings.Contains(err.Error(), "dsh-a") {
			t.Fatalf("缺证书时保存应失败并给出真实原因：%v", err)
		}
		p7AssertFilesEqual(t, "缺证书预检", filesBefore, p7SnapshotFiles(t, roots...))
		if after := b.Projection().RoleTemplates; !reflect.DeepEqual(projBefore, after) {
			t.Fatalf("缺证书预检失败不得改变角色投影：%+v", after)
		}
	})
	t.Run("缺 workspace-write PermissionModes", func(t *testing.T) {
		e := newP7RoleEnv(t)
		f := p3NewFixtureWithAgents(t, map[string]agent.Agent{})
		cert := e.boot.CertFor(dsh.Name, e.entry)
		if cert == nil {
			t.Fatal("夹具前提：env.boot 应有 dsh 证书")
		}
		bootNoWrite := p3Boot(t, e.globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, map[string]string{"read-only": "p7-ro-only"})
		b := p2Backend(t, f,
			workbench.WithGlobalDir(e.globalDir),
			workbench.WithWorkspaces(f.repo),
			workbench.WithDriverBoot(bootNoWrite, e.instances),
		)
		roots := []string{e.globalDir, filepath.Join(f.repo, ".coagents")}
		filesBefore := p7SnapshotFiles(t, roots...)
		projBefore := b.Projection().RoleTemplates
		err := b.Submit(p7SetMembers("coder", "user", f.repo, one))
		if err == nil || !strings.Contains(err.Error(), "PermissionModes") || !strings.Contains(err.Error(), "workspace-write") {
			t.Fatalf("缺 workspace-write 权限映射时保存应失败并给出真实原因：%v", err)
		}
		p7AssertFilesEqual(t, "缺权限映射预检", filesBefore, p7SnapshotFiles(t, roots...))
		if after := b.Projection().RoleTemplates; !reflect.DeepEqual(projBefore, after) {
			t.Fatalf("缺权限映射预检失败不得改变角色投影：%+v", after)
		}
	})
	t.Run("补齐证书与权限后成功", func(t *testing.T) {
		e := newP7RoleEnv(t)
		f := p3NewFixtureWithAgents(t, map[string]agent.Agent{})
		b := p7NewBackend(t, e, f, workbench.WithGlobalDir(e.globalDir))
		if err := b.Submit(p7SetMembers("coder", "user", f.repo, one)); err != nil {
			t.Fatalf("证书/PermissionModes 齐全时同一请求应成功: %v", err)
		}
		if got := p7LoadRole(t, "coder", e.globalDir, f.repo); got.Source != "user" || p7RoleMember(t, got, "c1").AgentID != "dsh-a" {
			t.Fatalf("补齐后保存应真实生效 c1@dsh-a：source=%s members=%+v", got.Source, got.Members)
		}
	})
}
