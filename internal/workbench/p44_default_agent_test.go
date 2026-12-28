package workbench_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
	"coagents/internal/agent/dsh"
	"coagents/internal/engine"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

const p44AnalystTOML = `id = "analyst"
name = "P44 分析师团队"
sandbox = "read-only"
approval = "never"
schema = "none"
prompt = "p44 analyst prompt"

[[member]]
id = "lead"
agent = "inst-a"
model = "m-a"

[[member]]
id = "helper"
agent = "inst-a"
`

const p44CoderTOML = `id = "coder"
name = "P44 代码编写者"
sandbox = "workspace-write"
approval = "never"
schema = "none"
prompt = "p44 coder prompt"

[[member]]
id = "coder"
agent = "inst-a"
`

const p44ReviewerTOML = `id = "reviewer"
name = "P44 审阅者"
sandbox = "read-only"
approval = "never"
schema = "review"
prompt = "p44 reviewer prompt"

[[member]]
id = "reviewer"
agent = "inst-a"
`

const p44AnalystEmptyLeadTOML = `id = "analyst"
name = "P44 分析师（空默认实例）"
sandbox = "read-only"
approval = "never"
schema = "none"
prompt = "p44 analyst prompt"

[[member]]
id = "lead"

[[member]]
id = "helper"
agent = "inst-a"
`

const p44AnalystExplicitLeadEmptyHelperTOML = `id = "analyst"
name = "P44 分析师（空继承成员）"
sandbox = "read-only"
approval = "never"
schema = "none"
prompt = "p44 analyst prompt"

[[member]]
id = "lead"
agent = "inst-a"

[[member]]
id = "helper"
`

const p44CoderNoAgentTOML = `id = "coder"
name = "P44 代码编写者（继承默认实例）"
sandbox = "workspace-write"
approval = "never"
schema = "none"
prompt = "p44 coder prompt"

[[member]]
id = "coder"
`

const p44ReviewerNoAgentTOML = `id = "reviewer"
name = "P44 审阅者（继承默认实例）"
sandbox = "read-only"
approval = "never"
schema = "review"
prompt = "p44 reviewer prompt"

[[member]]
id = "reviewer"
`

type p44DefaultAgentEnv struct {
	f        *fixture
	b        *workbench.Backend
	m3       *ui.M3Controller
	fake     *p3RecordingFactsAgent
	instA    discovery.Instance
	instB    discovery.Instance
	template map[string][]byte
}

func p44ModelCapabilityCert(t *testing.T, entry string) *calibration.Manifest {
	t.Helper()
	cert := p3TestCert(t, "dsh", entry, p3InstanceVersion)
	cert.Capabilities[calibration.CapModelOverride] = calibration.Capability{
		Tested: true, Source: calibration.SourceCanary,
		RequestDigest: "p44-model-override-request", ReplyDigest: "p44-model-override-reply",
		State: calibration.StateSupported,
	}
	return cert
}

func p44InstanceWithModels(id, entry string, models ...string) discovery.Instance {
	inst := p3DSHInstance(id, entry)
	inst.Caps.ModelOverride = true
	for _, m := range models {
		inst.Models = append(inst.Models, agent.ModelInfo{ID: m})
	}
	return inst
}

func p44ReadRoleFiles(t *testing.T, repo string) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte, 3)
	for _, id := range []string{"analyst", "coder", "reviewer"} {
		raw, err := os.ReadFile(filepath.Join(repo, ".coagents", "roles", id+".toml"))
		if err != nil {
			t.Fatalf("读取原始角色模板 %s: %v", id, err)
		}
		out[id] = raw
	}
	return out
}

func newP44DefaultAgentEnv(t *testing.T, includePending bool) *p44DefaultAgentEnv {
	return newP44DefaultAgentEnvWithTemplates(t, includePending, p44AnalystTOML, p44CoderTOML, p44ReviewerTOML)
}

func newP44DefaultAgentEnvWithTemplates(t *testing.T, includePending bool, analystTOML, coderTOML, reviewerTOML string) *p44DefaultAgentEnv {
	t.Helper()
	p3IsolateEnv(t)
	entry := filepath.Join(t.TempDir(), "p44-dsh.cmd")
	instA := p44InstanceWithModels("inst-a", entry, "m-a", "m-b")
	instB := p44InstanceWithModels("inst-b", entry, "m-b", "m-c")
	instances := []discovery.Instance{instA, instB}
	if includePending {
		pending := p3DSHInstance("inst-pending", filepath.Join(t.TempDir(), "p44-pending.cmd"))
		pending.Status = agent.AgentPendingDriver
		pending.StatusReason = "等待真实校准"
		instances = append(instances, pending)
	}
	globalDir := t.TempDir()
	boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: p44ModelCapabilityCert(t, entry)}, p3Perms())
	fake := &p3RecordingFactsAgent{
		final: "p44 initial final",
		facts: agent.StopFacts{ProcessTreeReaped: true, ClosedOutputs: true},
	}
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{"inst-a": fake, "inst-b": fake})
	p2WriteRoleTemplate(t, f.repo, "analyst", analystTOML)
	p2WriteRoleTemplate(t, f.repo, "coder", coderTOML)
	p2WriteRoleTemplate(t, f.repo, "reviewer", reviewerTOML)
	before := p44ReadRoleFiles(t, f.repo)
	b := p2Backend(t, f,
		workbench.WithGlobalDir(globalDir),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDriverBoot(boot, instances),
	)
	m3 := ui.NewM3Controller(b)
	if err := m3.OpenWorkspace(f.repo); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	return &p44DefaultAgentEnv{f: f, b: b, m3: m3, fake: fake, instA: instA, instB: instB, template: before}
}

func p44FindFrozenRole(t *testing.T, sess engine.SessionState, member string) agent.FrozenRole {
	t.Helper()
	role := p2FrozenRole(sess, member)
	if role == nil {
		t.Fatalf("冻结会话缺少 FrozenRole %s：%+v", member, sess.FrozenRules.Roles)
	}
	return *role
}

func p44FindBinding(t *testing.T, bindings []agent.SessionBinding, member string) agent.SessionBinding {
	t.Helper()
	for _, b := range bindings {
		if string(b.Member) == member {
			return b
		}
	}
	t.Fatalf("绑定列表缺少成员 %s：%+v", member, bindings)
	return agent.SessionBinding{}
}

func p44AssertFrozenMember(t *testing.T, sess engine.SessionState, member, agentID, mode, selected string) {
	t.Helper()
	role := p44FindFrozenRole(t, sess, member)
	if role.AgentID != agentID || role.Model.Mode != mode || role.Model.Selected != selected {
		t.Fatalf("FrozenRole %s 应为 AgentID=%s Mode=%s Selected=%s，实际 AgentID=%s Model=%+v",
			member, agentID, mode, selected, role.AgentID, role.Model)
	}
	mb, ok := sess.Bindings[member]
	if !ok {
		t.Fatalf("Engine session 缺少成员绑定 %s", member)
	}
	if mb.AgentID != agentID || mb.Driver != dsh.Name || mb.EntryVersion != p3InstanceVersion ||
		mb.Model.Mode != mode || mb.Model.Selected != selected || mb.Model.InstanceID != agentID {
		t.Fatalf("Engine 绑定 %s 应解析为实例 %s / Mode=%s / Selected=%s：%+v",
			member, agentID, mode, selected, mb)
	}
	fb := p44FindBinding(t, sess.FrozenRules.Binding, member)
	if fb.AgentID != agentID || fb.Driver != dsh.Name || fb.ModelChoice.Mode != mode ||
		fb.ModelChoice.Selected != selected || fb.ModelChoice.InstanceID != agentID {
		t.Fatalf("FrozenRules.Binding %s 应与 Engine 绑定一致：%+v", member, fb)
	}
}

func p44AssertNonDefaultMembersUnchanged(t *testing.T, sess engine.SessionState) {
	t.Helper()
	p44AssertFrozenMember(t, sess, "analyst.helper", "inst-a", "follow", "")
	p44AssertFrozenMember(t, sess, "coder.coder", "inst-a", "follow", "")
	p44AssertFrozenMember(t, sess, "reviewer.reviewer", "inst-a", "follow", "")
}

func p44AssertTemplatesUnchanged(t *testing.T, env *p44DefaultAgentEnv) {
	t.Helper()
	if after := p44ReadRoleFiles(t, env.f.repo); !reflect.DeepEqual(env.template, after) {
		t.Fatalf("角色模板文件不得被会话级默认实例/模型选择改写：\nbefore=%q\nafter=%q", env.template, after)
	}
}

func p44AssertSnapshotMember(t *testing.T, env *p44DefaultAgentEnv, member, agentID, mode, selected string) {
	t.Helper()
	snap, err := env.f.st.LoadSessionSnapshot("ws-1-run-1")
	if err != nil {
		t.Fatalf("读取冻结快照: %v", err)
	}
	var rules agent.FrozenRules
	if err := json.Unmarshal(snap.FrozenRulesJSON, &rules); err != nil {
		t.Fatalf("解析快照 FrozenRulesJSON: %v", err)
	}
	var role *agent.FrozenRole
	for i := range rules.Roles {
		if string(rules.Roles[i].Member) == member {
			role = &rules.Roles[i]
			break
		}
	}
	if role == nil || role.AgentID != agentID || role.Model.Mode != mode || role.Model.Selected != selected {
		t.Fatalf("冻结快照 FrozenRules 的 %s 应记录 AgentID=%s Mode=%s Selected=%s：%+v",
			member, agentID, mode, selected, role)
	}
	fb := p44FindBinding(t, snap.Bindings, member)
	if fb.AgentID != agentID || fb.Driver != dsh.Name || fb.ModelChoice.Mode != mode ||
		fb.ModelChoice.Selected != selected || fb.ModelChoice.InstanceID != agentID {
		t.Fatalf("冻结快照 Bindings 的 %s 应与 FrozenRules/Engine 同源：%+v", member, fb)
	}
}

func p44WaitInitialDone(t *testing.T, env *p44DefaultAgentEnv) {
	t.Helper()
	runID, runState := p2CurrentRun(t, env.f, "ws-1")
	step := p2StepByKind(t, runState, engine.StepKindInitial)
	p2WaitStep(t, env.f, runID, step.ID, engine.StepDone)
}

func p44ReadPersistedSession(t *testing.T, storeRoot string) engine.SessionState {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(storeRoot, "sessions", "ws-1.json"))
	if err != nil {
		t.Fatalf("读取持久化会话: %v", err)
	}
	var sess engine.SessionState
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("解析持久化会话: %v", err)
	}
	return sess
}

// TestP44ExplicitDefaultInstanceOverridesTemplateForSession 验证 boot 注入时，草稿显式实例覆盖模板
// 默认角色首成员（即使模板显式写 inst-a），只影响该默认成员；其它角色/成员仍按模板 inst-a，
// 模板字节不变，FrozenRules/Bindings/持久化会话同源；续聊继续沿用该冻结绑定与只读成员。
func TestP44ExplicitDefaultInstanceOverridesTemplateForSession(t *testing.T) {
	env := newP44DefaultAgentEnv(t, false)
	if err := env.m3.SetDefaultDriver("inst-b"); err != nil {
		t.Fatalf("SetDefaultDriver(inst-b): %v", err)
	}
	if err := env.m3.SubmitInput("P44 显式默认实例\n原文"); err != nil {
		t.Fatalf("显式默认实例首条输入应成功冻结：%v", err)
	}
	p44WaitInitialDone(t, env)

	sess := env.f.eng.Projection().Sessions["ws-1"]
	if !sess.Frozen || sess.DefaultRole != "analyst" {
		t.Fatalf("首条输入后应为已冻结 analyst 会话：%+v", sess)
	}
	p44AssertFrozenMember(t, sess, "analyst.lead", "inst-b", "follow", "")
	p44AssertNonDefaultMembersUnchanged(t, sess)
	if lead := p44FindFrozenRole(t, sess, "analyst.lead"); lead.Model.InstanceID != "inst-b" {
		t.Fatalf("默认成员 follow 模型的 InstanceID 应对齐所选实例 inst-b：%+v", lead.Model)
	}
	p44AssertTemplatesUnchanged(t, env)

	persisted := p44ReadPersistedSession(t, env.f.storeRoot)
	p44AssertFrozenMember(t, persisted, "analyst.lead", "inst-b", "follow", "")
	p44AssertNonDefaultMembersUnchanged(t, persisted)
	p44AssertSnapshotMember(t, env, "analyst.lead", "inst-b", "follow", "")

	sp := p2FindSession(t, env.b.Projection(), "ws-1")
	if sp.DefaultInstanceID != "inst-b" || sp.DriverID != dsh.Name {
		t.Fatalf("冻结会话投影默认实例应为 inst-b、驱动种类为 dsh-native：%+v", sp)
	}

	// 续聊必须沿用已冻结的默认成员绑定（inst-b），不重新按模板 AgentID 解析或修改冻结规则。
	beforeRoles := append([]agent.FrozenRole(nil), sess.FrozenRules.Roles...)
	beforeBindings := append([]agent.SessionBinding(nil), sess.FrozenRules.Binding...)
	if err := env.m3.SubmitInput("P44 续聊\n原文"); err != nil {
		t.Fatalf("已冻结会话续聊应成功：%v", err)
	}
	runID, runState := p2CurrentRun(t, env.f, "ws-1")
	if runID != "ws-1-run-2" {
		t.Fatalf("续聊应建立第二个 run，实际 %s", runID)
	}
	step := p2StepByKind(t, runState, engine.StepKindContinue)
	p2WaitStep(t, env.f, runID, step.ID, engine.StepDone)
	if got := env.fake.requestCount(); got != 2 {
		t.Fatalf("首轮+续聊后 Fake 应调用 2 次，实际 %d", got)
	}
	reqs := env.fake.requests()
	if len(reqs) != 2 || reqs[1].MemberID != "analyst.lead" || reqs[1].Sandbox != "read-only" {
		t.Fatalf("续聊仍应由冻结的只读默认成员 analyst.lead 执行：%+v", reqs)
	}
	after := env.f.eng.Projection().Sessions["ws-1"]
	if !reflect.DeepEqual(beforeRoles, after.FrozenRules.Roles) || !reflect.DeepEqual(beforeBindings, after.FrozenRules.Binding) {
		t.Fatalf("续聊不得改写已冻结的默认实例/绑定：\nbeforeRoles=%+v\nafterRoles=%+v\nbeforeBindings=%+v\nafterBindings=%+v",
			beforeRoles, after.FrozenRules.Roles, beforeBindings, after.FrozenRules.Binding)
	}
	p44AssertFrozenMember(t, after, "analyst.lead", "inst-b", "follow", "")
	p44AssertTemplatesUnchanged(t, env)
}

// TestP44ExplicitDefaultModelSelection 覆盖显式模型的各种组合：
// - 显式实例 + 支持模型：默认成员实例覆盖且 pick 该模型；
// - 仅显式实例：模板旧 pick 被清为 follow 新实例默认；
// - 仅显式模型：沿用模板实例并由该实例校验 pick。
func TestP44ExplicitDefaultModelSelection(t *testing.T) {
	t.Run("instance plus model picks session model", func(t *testing.T) {
		env := newP44DefaultAgentEnv(t, false)
		if err := env.m3.SetDefaultModel("m-b"); err != nil {
			t.Fatalf("SetDefaultModel(m-b): %v", err)
		}
		if err := env.m3.SetDefaultDriver("inst-b"); err != nil {
			t.Fatalf("SetDefaultDriver(inst-b): %v", err)
		}
		if err := env.m3.SubmitInput("P44 显式实例与模型"); err != nil {
			t.Fatalf("显式实例+模型启动应成功：%v", err)
		}
		p44WaitInitialDone(t, env)
		sess := env.f.eng.Projection().Sessions["ws-1"]
		p44AssertFrozenMember(t, sess, "analyst.lead", "inst-b", "pick", "m-b")
		p44AssertSnapshotMember(t, env, "analyst.lead", "inst-b", "pick", "m-b")
		p44AssertNonDefaultMembersUnchanged(t, sess)
		p44AssertTemplatesUnchanged(t, env)
	})

	t.Run("instance only clears template pick to follow", func(t *testing.T) {
		env := newP44DefaultAgentEnv(t, false)
		if err := env.m3.SetDefaultDriver("inst-b"); err != nil {
			t.Fatalf("SetDefaultDriver(inst-b): %v", err)
		}
		if err := env.m3.SubmitInput("P44 仅实例清除旧 pick"); err != nil {
			t.Fatalf("仅显式实例启动应成功：%v", err)
		}
		p44WaitInitialDone(t, env)
		sess := env.f.eng.Projection().Sessions["ws-1"]
		lead := p44FindFrozenRole(t, sess, "analyst.lead")
		if lead.AgentID != "inst-b" || lead.Model.Mode != "follow" || lead.Model.Selected != "" || lead.Model.InstanceID != "inst-b" {
			t.Fatalf("仅显式实例时模板旧 pick m-a 应清为 follow inst-b：%+v", lead)
		}
		p44AssertNonDefaultMembersUnchanged(t, sess)
		p44AssertTemplatesUnchanged(t, env)
	})

	t.Run("model only follows template default instance", func(t *testing.T) {
		env := newP44DefaultAgentEnv(t, false)
		if err := env.m3.SetDefaultModel("m-b"); err != nil {
			t.Fatalf("SetDefaultModel(m-b): %v", err)
		}
		if err := env.m3.SubmitInput("P44 仅显式模型"); err != nil {
			t.Fatalf("仅显式模型启动应成功：%v", err)
		}
		p44WaitInitialDone(t, env)
		sess := env.f.eng.Projection().Sessions["ws-1"]
		p44AssertFrozenMember(t, sess, "analyst.lead", "inst-a", "pick", "m-b")
		p44AssertNonDefaultMembersUnchanged(t, sess)
		p44AssertTemplatesUnchanged(t, env)
	})
}

// TestP44NoExplicitSelectionKeepsTemplate 验证草稿没有显式实例/模型时完全沿用既有模板解析：
// 默认成员仍为模板的 inst-a + pick m-a，其它成员与冻结路径不变。
func TestP44NoExplicitSelectionKeepsTemplate(t *testing.T) {
	env := newP44DefaultAgentEnv(t, false)
	if err := env.m3.SubmitInput("P44 无显式选择沿用模板"); err != nil {
		t.Fatalf("无显式选择首条输入应成功：%v", err)
	}
	p44WaitInitialDone(t, env)
	sess := env.f.eng.Projection().Sessions["ws-1"]
	p44AssertFrozenMember(t, sess, "analyst.lead", "inst-a", "pick", "m-a")
	p44AssertNonDefaultMembersUnchanged(t, sess)
	p44AssertTemplatesUnchanged(t, env)
}

// TestP44EmptyAgentMembersFollowExplicitDefaultInstance 覆盖剩余 P44 边界：模板里 AgentID 为空的其它
// 成员（analyst.helper / coder.coder / reviewer.reviewer）在会话显式选 inst-b 后，仍按既有
// ResolveBindings 继承规则跟随默认实例 inst-b；只覆盖默认角色首成员，不改写这些成员的 FrozenRole。
func TestP44EmptyAgentMembersFollowExplicitDefaultInstance(t *testing.T) {
	env := newP44DefaultAgentEnvWithTemplates(t, false,
		p44AnalystExplicitLeadEmptyHelperTOML, p44CoderNoAgentTOML, p44ReviewerNoAgentTOML)
	if err := env.m3.SetDefaultDriver("inst-b"); err != nil {
		t.Fatalf("SetDefaultDriver(inst-b): %v", err)
	}
	if err := env.m3.SubmitInput("P44 空 AgentID 成员跟随显式默认实例"); err != nil {
		t.Fatalf("显式默认实例启动应成功：%v", err)
	}
	p44WaitInitialDone(t, env)
	sess := env.f.eng.Projection().Sessions["ws-1"]
	p44AssertFrozenMember(t, sess, "analyst.lead", "inst-b", "follow", "")
	for _, member := range []string{"analyst.helper", "coder.coder", "reviewer.reviewer"} {
		role := p44FindFrozenRole(t, sess, member)
		if role.AgentID != "" {
			t.Fatalf("模板 AgentID 为空的成员 %s 不应被显式默认实例改写 FrozenRole：%+v", member, role)
		}
		fb := p44FindBinding(t, sess.FrozenRules.Binding, member)
		mb, ok := sess.Bindings[member]
		if !ok || fb.AgentID != "inst-b" || mb.AgentID != "inst-b" {
			t.Fatalf("模板空 AgentID 成员 %s 应按既有继承规则跟随显式默认实例 inst-b：binding=%+v engineBinding=%+v ok=%v", member, fb, mb, ok)
		}
	}
	p44AssertTemplatesUnchanged(t, env)
}

// TestP44EmptyDefaultMemberWithExplicitModelOnly 覆盖内置型模板：默认成员 AgentID/Model 都为空时
// 仅显式选模型 m-b，也应解析到模板默认实例 inst-a 并成为该实例的 pick，快照/绑定同源。
func TestP44EmptyDefaultMemberWithExplicitModelOnly(t *testing.T) {
	env := newP44DefaultAgentEnvWithTemplates(t, false, p44AnalystEmptyLeadTOML, p44CoderTOML, p44ReviewerTOML)
	if err := env.m3.SetDefaultModel("m-b"); err != nil {
		t.Fatalf("SetDefaultModel(m-b): %v", err)
	}
	if err := env.m3.SubmitInput("P44 空默认成员+仅显式模型"); err != nil {
		t.Fatalf("仅显式模型启动应成功：%v", err)
	}
	p44WaitInitialDone(t, env)
	sess := env.f.eng.Projection().Sessions["ws-1"]
	p44AssertFrozenMember(t, sess, "analyst.lead", "inst-a", "pick", "m-b")
	p44AssertSnapshotMember(t, env, "analyst.lead", "inst-a", "pick", "m-b")
	p44AssertNonDefaultMembersUnchanged(t, sess)
	p44AssertTemplatesUnchanged(t, env)
}

// TestP44ExplicitDefaultInstanceRejectsBeforeEngine 验证显式默认实例/模型不可用、未登记或模型不支持时，
// 在调用 Engine 前失败：投影/草稿保留、无 session/run 落盘、Fake 0 调用、模板不变。
func TestP44ExplicitDefaultInstanceRejectsBeforeEngine(t *testing.T) {
	type tc struct {
		name       string
		driverID   string
		model      string
		wantErr    []string
		wantDriver string
		wantModel  string
	}
	cases := []tc{
		{
			name: "unknown instance", driverID: "inst-missing", wantDriver: "inst-missing",
			wantErr: []string{"成员绑定预检失败", "analyst.lead", "inst-missing", "未匹配任何实例"},
		},
		{
			name: "pending instance", driverID: "inst-pending", wantDriver: "inst-pending",
			wantErr: []string{"成员绑定预检失败", "analyst.lead", "inst-pending", "pending-driver"},
		},
		{
			name: "model not in selected instance catalog", driverID: "inst-b", model: "m-a",
			wantDriver: "inst-b", wantModel: "m-a",
			wantErr: []string{"成员绑定预检失败", "analyst.lead", "m-a", "inst-b", "已探测模型列表"},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			env := newP44DefaultAgentEnv(t, true)
			if tt.driverID != "" {
				if err := env.m3.SetDefaultDriver(tt.driverID); err != nil {
					t.Fatalf("SetDefaultDriver(%s): %v", tt.driverID, err)
				}
			}
			if tt.model != "" {
				if err := env.m3.SetDefaultModel(tt.model); err != nil {
					t.Fatalf("SetDefaultModel(%s): %v", tt.model, err)
				}
			}
			before := env.f.eng.Projection()
			err := env.b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "不得冻结 " + tt.name})
			if err == nil {
				t.Fatal("预期预检拒绝，实际成功")
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("错误需包含 %q，实际: %v", want, err)
				}
			}
			if after := env.f.eng.Projection(); !reflect.DeepEqual(before, after) {
				t.Fatalf("预检拒绝不得创建/冻结 Engine 会话或 run：\nbefore=%+v\nafter=%+v", before, after)
			}
			if len(before.Sessions) != 0 || len(before.Runs) != 0 {
				t.Fatalf("夹具前提：预检拒绝前 Engine 应为空：%+v", before)
			}
			if got := env.fake.requestCount(); got != 0 {
				t.Fatalf("预检拒绝不得调用 Fake FactsAgent，实际 %d 次", got)
			}
			for _, rel := range []string{filepath.Join("sessions", "ws-1.json"), filepath.Join("runs", "ws-1-run-1")} {
				if _, statErr := os.Stat(filepath.Join(env.f.storeRoot, rel)); !os.IsNotExist(statErr) {
					t.Fatalf("预检拒绝不得写入磁盘路径 %s（stat err=%v）", rel, statErr)
				}
			}
			p := env.b.Projection()
			if p.ActiveSessionID != "ws-1" || len(p.Sessions) != 1 {
				t.Fatalf("预检拒绝后草稿应保留且为活动会话：active=%q sessions=%+v", p.ActiveSessionID, p.Sessions)
			}
			d := p2FindSession(t, p, "ws-1")
			if d.Frozen || d.Closed || d.Run != nil || d.DefaultRole != "analyst" ||
				d.DriverID != tt.wantDriver || d.Model != tt.wantModel {
				t.Fatalf("预检拒绝后草稿选择器应原样保留（driver=%q model=%q）：%+v", tt.wantDriver, tt.wantModel, d)
			}
			p44AssertTemplatesUnchanged(t, env)
		})
	}

	// 失败后草稿仍可改并成功启动（证明未遗留坏状态或半冻结）。
	env := newP44DefaultAgentEnv(t, true)
	if err := env.m3.SetDefaultDriver("inst-missing"); err != nil {
		t.Fatalf("SetDefaultDriver(inst-missing): %v", err)
	}
	if err := env.m3.SubmitInput("第一次失败"); err == nil {
		t.Fatal("未登记实例首条输入应失败")
	}
	if err := env.m3.SetDefaultDriver("inst-b"); err != nil {
		t.Fatalf("失败后改选可用实例：%v", err)
	}
	if err := env.m3.SubmitInput("失败后重试"); err != nil {
		t.Fatalf("改选可用实例后应能启动：%v", err)
	}
	p44WaitInitialDone(t, env)
	sess := env.f.eng.Projection().Sessions["ws-1"]
	p44AssertFrozenMember(t, sess, "analyst.lead", "inst-b", "follow", "")
}

// TestP44M3SelectDefaultDriverThroughBackend 验证 UI 控制器→真实 Backend 的整条链路：
// 当前 draft Model=m-a 切到不含 m-a 的 inst-b 时，发 set-model "" 再 set-driver；首条输入后以
// inst-b + follow 冻结。这是真实命令/持久化链路，不使用 UI fake。
func TestP44M3SelectDefaultDriverThroughBackend(t *testing.T) {
	env := newP44DefaultAgentEnv(t, false)
	if err := env.m3.SetDefaultModel("m-a"); err != nil {
		t.Fatalf("SetDefaultModel(m-a): %v", err)
	}
	beforeSelect := p2FindSession(t, env.b.Projection(), "ws-1")
	if beforeSelect.DriverID != "" || beforeSelect.Model != "m-a" {
		t.Fatalf("前置草稿选择器不符：%+v", beforeSelect)
	}
	if err := env.m3.SelectDefaultDriver("inst-b"); err != nil {
		t.Fatalf("SelectDefaultDriver(inst-b): %v", err)
	}
	afterSelect := p2FindSession(t, env.b.Projection(), "ws-1")
	if afterSelect.Frozen || afterSelect.DriverID != "inst-b" || afterSelect.Model != "" {
		t.Fatalf("切换不兼容实例后应清模型并切实例：%+v", afterSelect)
	}
	if err := env.m3.SubmitInput("P44 真实 Backend 链路"); err != nil {
		t.Fatalf("SubmitInput: %v", err)
	}
	p44WaitInitialDone(t, env)
	sess := env.f.eng.Projection().Sessions["ws-1"]
	p44AssertFrozenMember(t, sess, "analyst.lead", "inst-b", "follow", "")
	p44AssertNonDefaultMembersUnchanged(t, sess)
	p44AssertTemplatesUnchanged(t, env)
}
