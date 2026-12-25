package workbench_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
	"coagents/internal/agent/dsh"
	"coagents/internal/driverboot"
	"coagents/internal/engine"
	"coagents/internal/store"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

// p3InstanceVersion 是合成 discovery 实例与合成校准证书共同声明的入口版本；
// 测试用它核对绑定解析后的 ModelObserved.EntryVersion（以及 Engine 落盘的 Bindings[...].EntryVersion）。
const p3InstanceVersion = "0.3.0-rc.4"

// p3IsolateEnv 把 HOME/APPDATA/XDG 等用户目录指向独立临时目录，并清空 COAGENTS_* 环境，
// 避免机器真实 ~/.coagents 里的校准证书/受管桥接/权限映射干扰合成夹具（不读取真实用户配置）。
func p3IsolateEnv(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("COAGENTS_ACP_COMMAND", "")
	t.Setenv("COAGENTS_DSH_PERMISSION_MODES", "")
	t.Setenv("COAGENTS_GLOBAL_DIR", filepath.Join(home, ".coagents"))
}

// p3TestCert 构造一个格式合法、CertifiedAvailable 通过的合成校准证书；它不是真实授权证据，
// 也不写入任何校准目录（仅经 driverboot.Options.Manifests 显式注入，不执行真实模型/窗口）。
// 字段与 internal/driverboot/fixtures_test.go 的 testCert 保持最小等价（不能 import 其测试 helper）。
func p3TestCert(t *testing.T, driver, entry, version string) *calibration.Manifest {
	t.Helper()
	if version == "" {
		version = p3InstanceVersion
	}
	m := &calibration.Manifest{
		Driver:             driver,
		Tool:               "fixture-tool",
		Version:            version,
		VendorCLI:          "fixture-cli",
		Runtime:            "go-fixture",
		OS:                 runtime.GOOS,
		Arch:               runtime.GOARCH,
		EntryArgv:          []string{entry},
		CapturedAt:         time.Now().UTC(),
		Digests:            map[string]string{"entry": strings.Repeat("ab", 32)},
		CertificationStage: calibration.StageRealEntryVerified,
		ModelEntitlement:   true,
		Fixtures:           []string{"manifest.json"},
		Capabilities: map[string]calibration.Capability{
			calibration.CapModelProgress:   {Tested: true, Source: calibration.SourceCanary, RequestDigest: "q1", ReplyDigest: "r1", State: calibration.StateSupported},
			calibration.CapJSONStream:      {Tested: true, Source: calibration.SourceNegotiation, RequestDigest: "q2", ReplyDigest: "r2", State: calibration.StateSupported},
			calibration.CapResume:          {Tested: true, Source: calibration.SourceNegotiation, RequestDigest: "q3", ReplyDigest: "r3", State: calibration.StateSupported},
			calibration.CapSandbox:         {Tested: true, Source: calibration.SourceCanary, RequestDigest: "q4", ReplyDigest: "r4", State: calibration.StateSupported},
			calibration.CapOutputSchema:    {Tested: true, Source: calibration.SourceCanary, RequestDigest: "q5", ReplyDigest: "r5", State: calibration.StateUnsupported},
			calibration.CapIntermediateAsk: {Tested: true, Source: calibration.SourceCanary, RequestDigest: "q6", ReplyDigest: "r6", State: calibration.StateUnsupported},
			calibration.CapApproval:        {Tested: true, Source: calibration.SourceCanary, RequestDigest: "q7", ReplyDigest: "r7", State: calibration.StateUnsupported},
		},
		Fallbacks: map[string]string{
			calibration.CapOutputSchema:    calibration.FallbackPromptJSONRepair,
			calibration.CapIntermediateAsk: calibration.FallbackQuestionsFile,
			calibration.CapApproval:        calibration.FallbackStop,
		},
	}
	if err := m.CertifiedAvailable(); err != nil {
		t.Fatalf("p3TestCert 合成证书必须通过 CertifiedAvailable: %v", err)
	}
	return m
}

// p3Boot 构造注入合成证书与显式权限映射的 driverboot.Boot：
// DriverRoot 与 ManifestDir 都指向独立临时目录，GlobalDir 为调用方临时目录，绝不读取真实 ~/.coagents。
func p3Boot(t *testing.T, globalDir string, certs map[string]*calibration.Manifest, perms map[string]string) *driverboot.Boot {
	t.Helper()
	return driverboot.New(driverboot.Options{
		GlobalDir:       globalDir,
		DriverRoot:      filepath.Join(t.TempDir(), "drivers"),
		PermissionModes: perms,
		Manifests:       certs,
		ManifestDir:     filepath.Join(t.TempDir(), "calibration-manifests"),
	})
}

// p3Perms 返回 read-only 与 workspace-write 都有显式 preset 映射的权限表（不猜 preset）。
func p3Perms() map[string]string {
	return map[string]string{"read-only": "p3-read-only-preset", "workspace-write": "p3-workspace-write-preset"}
}

// p3DSHInstance 构造一个 available 的合成 dsh 实例（入口只是临时路径，不执行）。
// Caps.Sandbox=true 才能满足内置 analyst/reviewer 的 read-only 与 coder 的 workspace-write 策略。
func p3DSHInstance(id, entry string) discovery.Instance {
	return discovery.Instance{
		ID: id, Vendor: "dsh", DriverID: dsh.Name, Label: "合成 dsh " + id,
		Path: entry, Version: p3InstanceVersion, Status: agent.AgentAvailable,
		Caps: agent.Caps{JSONStream: true, Resume: true, Sandbox: true},
	}
}

// p3ACPInstance 构造一个 available 的合成 ACP 实例（未配置桥接/证书时预检必须拒绝）。
func p3ACPInstance(id, entry string) discovery.Instance {
	return discovery.Instance{
		ID: id, Vendor: "claude", DriverID: "acp-claude", Label: "合成 ACP " + id,
		Path: entry, Version: p3InstanceVersion, Status: agent.AgentAvailable,
	}
}

// p3NewFixtureWithAgents 与 newFixtureWithRunner 同样使用真实 store/git/Engine，但 Runner 固定为
// 真实 engine.AgentRunner（Agents 按实例 ID 注册）；Engine 建好后立即注入 ScopeManager 的写域准入门，
// 之后才允许任何 Submit。不启动真实模型/窗口。
func p3NewFixtureWithAgents(t *testing.T, agents map[string]agent.Agent) *fixture {
	t.Helper()
	f := &fixture{
		t: t, missionRef: "refs/heads/main",
		runnerHits: &atomic.Int64{}, modelHits: &atomic.Int64{}, publishes: &atomic.Int64{},
	}
	f.repo = initTestRepo(t)
	f.storeRoot = t.TempDir()
	st, err := store.Open(f.storeRoot)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f.st = st
	runner := engine.NewAgentRunner(agents)
	eng, err := engine.New(st, runner)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	runner.Gate = engine.NewScopeAdmitGate(eng.ScopeManager())
	t.Cleanup(func() { _ = eng.Close() })
	f.eng = eng
	f.modelProbe = func(string) (string, error) {
		f.modelHits.Add(1)
		return "", errors.New("只读适配不应调用模型")
	}
	return f
}

// p3RecordingFactsAgent 是实现了 agent.FactsAgent 的本地 Fake：记录调用次数/请求原文与成员，
// 立即返回 Final/SessionID 与带 ObservedAt 的 StopFacts；不启动真实模型、CLI 或网络。
type p3RecordingFactsAgent struct {
	final string
	facts agent.StopFacts
	calls atomic.Int64
	mu    sync.Mutex
	reqs  []agent.Request
}

func (a *p3RecordingFactsAgent) Name() string { return "p3-fake-facts" }

func (a *p3RecordingFactsAgent) RunWithFacts(_ context.Context, req agent.Request, _ chan<- agent.Event) (agent.Result, agent.StopFacts, error) {
	a.calls.Add(1)
	a.mu.Lock()
	a.reqs = append(a.reqs, req)
	a.mu.Unlock()
	facts := a.facts
	if facts.ObservedAt.IsZero() {
		facts.ObservedAt = time.Now().UTC()
	}
	final := a.final
	if final == "" {
		final = "p3 fake final"
	}
	return agent.Result{SessionID: "p3-backend-" + string(req.MemberID), Final: final, ExitCode: 0}, facts, nil
}

func (a *p3RecordingFactsAgent) Run(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	res, _, err := a.RunWithFacts(ctx, req, ev)
	return res, err
}

func (a *p3RecordingFactsAgent) requestCount() int64 { return a.calls.Load() }

func (a *p3RecordingFactsAgent) requests() []agent.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]agent.Request, len(a.reqs))
	copy(out, a.reqs)
	return out
}

// TestP3FirstInputResolvesBindingsAndRunsReadOnly 覆盖 P3c 首条输入成功链路：
// 草稿经 WithDriverBoot 注入的 Boot/instances 在 session.start 前解析全部启用成员绑定，
// FrozenRules.Binding / payload.Bindings 与 Engine SessionState.Bindings 都带解析后的
// AgentID=实例 ID、Driver=dsh.Name、EntryVersion=实例版本；随后真实 Engine 只读首步由 Fake FactsAgent
// 执行恰好一次，feed 保留用户原文+成员结果、sealed prompt 可复制、run 单步完成并映射 idle。
func TestP3FirstInputResolvesBindingsAndRunsReadOnly(t *testing.T) {
	p3IsolateEnv(t)
	entry := filepath.Join(t.TempDir(), "fake-dsh.cmd")
	inst := p3DSHInstance("inst-dsh", entry)
	cert := p3TestCert(t, "dsh", entry, p3InstanceVersion)
	globalDir := t.TempDir()
	boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, p3Perms())
	fake := &p3RecordingFactsAgent{
		final: "p3 initial final",
		facts: agent.StopFacts{ProcessTreeReaped: true, ClosedOutputs: true},
	}
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{inst.ID: fake})
	b := p2Backend(t, f,
		workbench.WithGlobalDir(globalDir),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDriverBoot(boot, []discovery.Instance{inst}),
	)
	m3 := ui.NewM3Controller(b)
	if err := m3.OpenWorkspace(f.repo); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if ep := f.eng.Projection(); len(ep.Sessions) != 0 || len(ep.Runs) != 0 {
		t.Fatalf("首条输入前不应有 Engine 会话/run：%+v", ep)
	}

	raw := "P3 首条\n原文 "
	if err := m3.SubmitInput(raw); err != nil {
		t.Fatalf("P3 首条 SubmitInput 应经驱动预检成功冻结草稿: %v", err)
	}

	ep := f.eng.Projection()
	sess, ok := ep.Sessions["ws-1"]
	if !ok || !sess.Frozen || sess.Closed || sess.DefaultRole != "analyst" || sess.Merge != "manual" {
		t.Fatalf("首条输入后应出现同 ID 的冻结 analyst 会话：%+v", sess)
	}
	if len(sess.FrozenRules.Roles) != 3 || len(sess.FrozenRules.Binding) != 3 || len(sess.Bindings) != 3 {
		t.Fatalf("全部 3 个启用成员（analyst/coder/reviewer）都应被冻结并解析绑定：roles=%d bindings=%d sessBindings=%d",
			len(sess.FrozenRules.Roles), len(sess.FrozenRules.Binding), len(sess.Bindings))
	}
	// FrozenRules.Binding 必须写入解析结果（不只是 payload.Bindings）：AgentID/Driver/ModelObserved 归一。
	for _, rb := range sess.FrozenRules.Binding {
		if rb.AgentID != inst.ID || rb.Driver != dsh.Name || rb.ModelChoice.Mode != "follow" ||
			rb.ModelChoice.InstanceID != inst.ID || rb.ModelObserved.EntryVersion != inst.Version {
			t.Fatalf("冻结绑定 %s 应写入 ResolveBindings 解析结果（AgentID=%s Driver=%s EntryVersion=%s）：%+v",
				rb.Member, inst.ID, dsh.Name, inst.Version, rb)
		}
	}
	// Engine SessionState.Bindings 来自 payload 的解析结果：AgentID==实例 ID、Driver==dsh.Name、EntryVersion==实例版本。
	for member, mb := range sess.Bindings {
		if mb.AgentID != inst.ID || mb.Driver != dsh.Name || mb.EntryVersion != inst.Version ||
			mb.Model.Mode != "follow" || mb.Model.InstanceID != inst.ID {
			t.Fatalf("会话成员绑定 %s 应为解析后的实例事实（AgentID=%s Driver=%s EntryVersion=%s）：%+v",
				member, inst.ID, dsh.Name, inst.Version, mb)
		}
	}
	mb, ok := sess.Bindings[p2AnalystMember]
	if !ok || mb.MemberID != p2AnalystMember || mb.AgentID != inst.ID || mb.Driver != dsh.Name || mb.EntryVersion != inst.Version {
		t.Fatalf("默认成员 analyst.analyst 的会话绑定缺失/未解析：%+v", mb)
	}
	if len(sess.RunIDs) != 1 || sess.CurrentRunID != "ws-1-run-1" {
		t.Fatalf("首条输入应建立首个 run ws-1-run-1：runIDs=%v current=%q", sess.RunIDs, sess.CurrentRunID)
	}

	runID, runState := p2CurrentRun(t, f, "ws-1")
	step := p2StepByKind(t, runState, engine.StepKindInitial)
	p2WaitStep(t, f, runID, step.ID, engine.StepDone)
	ep = f.eng.Projection()
	runState = ep.Runs[runID]
	step = runState.Steps[step.ID]
	if step == nil || step.Status != engine.StepDone || step.Kind != engine.StepKindInitial || step.MemberID != p2AnalystMember {
		t.Fatalf("首步应为 analyst.analyst 的 initial 完成步骤：%+v", step)
	}
	if !step.ReadOnly || !step.ActionPlan.WriteKeys.Complete || len(step.ActionPlan.WriteKeys.Keys) != 0 ||
		step.ActionPlan.WriteKeys.EvidenceRef != "read-only-role" || step.ActionPlan.ID != "ap-ws-1-initial" {
		t.Fatalf("只读首步仍应带只读受信空写 ActionPlan：%+v", step.ActionPlan)
	}
	if runState.NeedsHuman {
		t.Fatalf("Fake 正常返回后 run 不应 needs-human：%+v", runState)
	}
	if step.StopFacts == nil || step.StopFacts.ObservedAt.IsZero() {
		t.Fatalf("Fake FactsAgent 返回的 StopFacts 应经 AgentRunner 落到真实 step：%+v", step.StopFacts)
	}

	// run 映射：单步完成、空闲（idle），未宣称停止证明。
	p := b.Projection()
	if p.ActiveSessionID != "ws-1" || len(p.Sessions) != 1 {
		t.Fatalf("成功后活动会话应指向冻结的 ws-1 且草稿已移除：active=%q sessions=%+v", p.ActiveSessionID, p.Sessions)
	}
	sp := p2FindSession(t, p, "ws-1")
	if !sp.Frozen || sp.Run == nil || sp.Run.RunID != runID || sp.Run.Status != "idle" || sp.Run.Stopped {
		t.Fatalf("首轮 run 应完成其单步并映射 idle：%+v", sp.Run)
	}

	// feed：用户原文 + 成员结果两条，均来自真实 Engine 权威 feed。
	feed, auth, err := b.M3SessionFeed("ws-1")
	if err != nil || !auth || len(feed) != 2 {
		t.Fatalf("首轮权威 feed 应为用户原文+成员结果两条：auth=%v err=%v feed=%+v", auth, err, feed)
	}
	userMsg := p2FeedByID(t, feed, "feed-user-"+runID)
	if userMsg.Author != "user" || userMsg.Kind != engine.KindUserInput || userMsg.Body != raw {
		t.Fatalf("首轮用户 feed 必须逐字节保留原文：%+v", userMsg)
	}
	resMsg := p2FeedByID(t, feed, "feed-result-"+step.ID)
	if resMsg.Author != p2AnalystMember || resMsg.Body != "p3 initial final" || resMsg.RunID != runID {
		t.Fatalf("首轮结果 feed 应来自 Fake FactsAgent 的真实 Engine 归约：%+v", resMsg)
	}

	// sealed prompt 可复制；详情 live/claims 与 JSON 一致。
	if got, ok := b.M3StepPrompt(runID, step.ID); !ok || got != raw {
		t.Fatalf("M3StepPrompt 应逐字节读回首条原文：ok=%v got=%q want=%q", ok, got, raw)
	}
	live, claims, _, _, _ := b.M3StepDetail(runID, p2AnalystMember, step.ID, engine.DetailFilterAll, 1, 50)
	if live.Status != "completed" || !live.PromptStored || !live.HasPromptRef || !claims.AllowViewPrompt {
		t.Fatalf("完成首步应带 sealed prompt 且可查看：live=%+v claims=%+v", live, claims)
	}
	if claims.AllowCancel || strings.TrimSpace(claims.CancelReason) == "" {
		t.Fatalf("已完成 step 的取消应禁用并说明原因：%+v", claims)
	}

	// Fake FactsAgent 恰好被调用一次，且请求来自真实 session.start（原文/成员/只读）、未经过真实模型。
	if got := fake.requestCount(); got != 1 {
		t.Fatalf("Fake FactsAgent 应恰好调用 1 次，实际 %d", got)
	}
	reqs := fake.requests()
	if len(reqs) != 1 {
		t.Fatalf("Fake 请求记录应为 1 条，实际 %d", len(reqs))
	}
	if reqs[0].MemberID != p2AnalystMember || reqs[0].Prompt != raw || reqs[0].Sandbox != "read-only" {
		t.Fatalf("Fake 收到的请求应为 analyst 只读首条原文：%+v", reqs[0])
	}
}

// p3AssertSubmitRejected 断言一次 submit-input（目标为已打开但未冻结的 ws-1 草稿）在预检阶段被拒绝：
// 错误包含 want 中全部关键字；Engine 投影（含 Version）完全不变、没有 session/run 落盘；Fake 0 调用；
// 草稿仍在且可改（set-model 成功），未被冻结或移除。
func p3AssertSubmitRejected(t *testing.T, f *fixture, b *workbench.Backend, fake *p3RecordingFactsAgent, text string, want ...string) {
	t.Helper()
	epBefore := f.eng.Projection()
	err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: text})
	if err == nil {
		t.Fatalf("预期预检拒绝，实际成功提交")
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("预检拒绝错误需包含 %q，实际: %v", w, err)
		}
	}
	if after := f.eng.Projection(); !reflect.DeepEqual(epBefore, after) {
		t.Fatalf("预检拒绝不得创建/冻结 Engine 会话或 run：\nbefore=%+v\nafter=%+v", epBefore, after)
	}
	if len(epBefore.Sessions) != 0 || len(epBefore.Runs) != 0 {
		t.Fatalf("夹具前提：预检拒绝前 Engine 应为空：%+v", epBefore)
	}
	if got := fake.requestCount(); got != 0 {
		t.Fatalf("预检拒绝不得调用 Fake FactsAgent，实际 %d 次", got)
	}
	for _, rel := range []string{filepath.Join("sessions", "ws-1.json"), filepath.Join("runs", "ws-1-run-1")} {
		if _, statErr := os.Stat(filepath.Join(f.storeRoot, rel)); !os.IsNotExist(statErr) {
			t.Fatalf("预检拒绝不得写入磁盘路径 %s（stat err=%v）", rel, statErr)
		}
	}
	p := b.Projection()
	if p.ActiveSessionID != "ws-1" || len(p.Sessions) != 1 {
		t.Fatalf("预检拒绝后活动会话应仍为未冻结草稿 ws-1：active=%q sessions=%+v", p.ActiveSessionID, p.Sessions)
	}
	d := p2FindSession(t, p, "ws-1")
	if d.Frozen || d.Closed || d.Run != nil || d.DefaultRole != "analyst" {
		t.Fatalf("预检拒绝后草稿应保留为未冻结 analyst 草稿：%+v", d)
	}
	// 草稿保持可编辑：改模型只改本地草稿，不触碰 Engine。
	if err := b.Submit(ui.Command{Kind: "set-model", SessionID: "ws-1", Model: "p3-after-reject"}); err != nil {
		t.Fatalf("预检拒绝后草稿应仍可修改: %v", err)
	}
	d2 := p2FindSession(t, b.Projection(), "ws-1")
	if d2.Model != "p3-after-reject" || d2.Frozen || d2.Run != nil {
		t.Fatalf("草稿修改应只改本地模型且保持未冻结：%+v", d2)
	}
	if after := f.eng.Projection(); !reflect.DeepEqual(epBefore, after) {
		t.Fatalf("修改草稿不得触碰 Engine：\nbefore=%+v\nafter=%+v", epBefore, after)
	}
}

// TestP3FirstInputRejectsPendingOrUncertifiedBeforeFreeze 覆盖 P3c 首条输入的预检拒绝（全部在 Engine
// 调用之前）：pending 实例、无证书、证书入口不匹配、缺 read-only / workspace-write PermissionModes
// 映射、实例未确认 Caps.Sandbox、ACP 无可用桥接命令。每种情况错误都指出受影响成员与原因，
// Engine 无 session/run/Version/磁盘写入，Fake 0 调用，草稿保留且可改。
func TestP3FirstInputRejectsPendingOrUncertifiedBeforeFreeze(t *testing.T) {
	newCase := func(t *testing.T, boot *driverboot.Boot, instances []discovery.Instance) (*fixture, *workbench.Backend, *p3RecordingFactsAgent, string) {
		t.Helper()
		fake := &p3RecordingFactsAgent{}
		f := p3NewFixtureWithAgents(t, map[string]agent.Agent{"inst-dsh": fake, "inst-pending": fake, "inst-acp-claude": fake})
		b := p2Backend(t, f,
			workbench.WithGlobalDir(boot.GlobalDir()),
			workbench.WithWorkspaces(f.repo),
			workbench.WithMissionRef("refs/heads/main"),
			workbench.WithDriverBoot(boot, instances),
		)
		return f, b, fake, f.repo
	}

	t.Run("pending instance", func(t *testing.T) {
		p3IsolateEnv(t)
		entry := filepath.Join(t.TempDir(), "pending-dsh.cmd")
		cert := p3TestCert(t, "dsh", entry, p3InstanceVersion)
		globalDir := t.TempDir()
		boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, p3Perms())
		inst := p3DSHInstance("inst-pending", entry)
		inst.Status = agent.AgentPendingDriver
		inst.StatusReason = "尚未完成真实校准证书验证"
		f, b, fake, repo := newCase(t, boot, []discovery.Instance{inst})
		if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: repo}); err != nil {
			t.Fatalf("open-workspace: %v", err)
		}
		p3AssertSubmitRejected(t, f, b, fake, "pending 实例不应冻结", "成员绑定预检失败", "analyst.analyst", "pending-driver")
	})

	t.Run("missing certificate", func(t *testing.T) {
		p3IsolateEnv(t)
		entry := filepath.Join(t.TempDir(), "nocert-dsh.cmd")
		globalDir := t.TempDir()
		boot := p3Boot(t, globalDir, nil, p3Perms())
		inst := p3DSHInstance("inst-dsh", entry)
		f, b, fake, repo := newCase(t, boot, []discovery.Instance{inst})
		if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: repo}); err != nil {
			t.Fatalf("open-workspace: %v", err)
		}
		p3AssertSubmitRejected(t, f, b, fake, "无证书不应冻结", "成员绑定预检失败", "analyst.analyst", "校准证书")
	})

	t.Run("certificate entry mismatch", func(t *testing.T) {
		p3IsolateEnv(t)
		instEntry := filepath.Join(t.TempDir(), "real-entry-dsh.cmd")
		certEntry := filepath.Join(t.TempDir(), "other-entry-dsh.cmd")
		cert := p3TestCert(t, "dsh", certEntry, p3InstanceVersion)
		globalDir := t.TempDir()
		boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, p3Perms())
		inst := p3DSHInstance("inst-dsh", instEntry)
		f, b, fake, repo := newCase(t, boot, []discovery.Instance{inst})
		if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: repo}); err != nil {
			t.Fatalf("open-workspace: %v", err)
		}
		p3AssertSubmitRejected(t, f, b, fake, "证书入口不匹配不应冻结", "成员绑定预检失败", "analyst.analyst", "校准证书", instEntry)
	})

	t.Run("missing read-only permission mode", func(t *testing.T) {
		p3IsolateEnv(t)
		entry := filepath.Join(t.TempDir(), "dsh.cmd")
		cert := p3TestCert(t, "dsh", entry, p3InstanceVersion)
		globalDir := t.TempDir()
		boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, map[string]string{"workspace-write": "p3-write-preset"})
		inst := p3DSHInstance("inst-dsh", entry)
		f, b, fake, repo := newCase(t, boot, []discovery.Instance{inst})
		if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: repo}); err != nil {
			t.Fatalf("open-workspace: %v", err)
		}
		p3AssertSubmitRejected(t, f, b, fake, "缺 read-only 映射不应冻结", "成员绑定预检失败", "analyst.analyst", "read-only", "PermissionModes")
	})

	t.Run("missing workspace-write permission mode for enabled coder", func(t *testing.T) {
		p3IsolateEnv(t)
		entry := filepath.Join(t.TempDir(), "dsh.cmd")
		cert := p3TestCert(t, "dsh", entry, p3InstanceVersion)
		globalDir := t.TempDir()
		boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, map[string]string{"read-only": "p3-ro-preset"})
		inst := p3DSHInstance("inst-dsh", entry)
		f, b, fake, repo := newCase(t, boot, []discovery.Instance{inst})
		if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: repo}); err != nil {
			t.Fatalf("open-workspace: %v", err)
		}
		p3AssertSubmitRejected(t, f, b, fake, "缺 workspace-write 映射不应冻结", "成员绑定预检失败", "coder.coder", "workspace-write", "PermissionModes")
	})

	t.Run("instance without sandbox capability", func(t *testing.T) {
		p3IsolateEnv(t)
		entry := filepath.Join(t.TempDir(), "dsh.cmd")
		cert := p3TestCert(t, "dsh", entry, p3InstanceVersion)
		globalDir := t.TempDir()
		boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, p3Perms())
		inst := p3DSHInstance("inst-dsh", entry)
		inst.Caps = agent.Caps{JSONStream: true}
		f, b, fake, repo := newCase(t, boot, []discovery.Instance{inst})
		if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: repo}); err != nil {
			t.Fatalf("open-workspace: %v", err)
		}
		p3AssertSubmitRejected(t, f, b, fake, "Caps.Sandbox=false 不应冻结", "成员绑定预检失败", "analyst.analyst", "Caps.Sandbox")
	})

	t.Run("ACP unavailable without bridge", func(t *testing.T) {
		p3IsolateEnv(t)
		entry := filepath.Join(t.TempDir(), "fake-acp-bridge.cmd")
		globalDir := t.TempDir()
		boot := p3Boot(t, globalDir, nil, p3Perms())
		inst := p3ACPInstance("inst-acp-claude", entry)
		f, b, fake, repo := newCase(t, boot, []discovery.Instance{inst})
		if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: repo}); err != nil {
			t.Fatalf("open-workspace: %v", err)
		}
		// 裁定 ACP 无可用桥接：锁住 PATH（open-workspace 已用完 git），环境变量/实例/受管/ PATH 都无候选。
		t.Setenv("PATH", t.TempDir())
		p3AssertSubmitRejected(t, f, b, fake, "ACP 不可用不应冻结", "成员绑定预检失败", "analyst.analyst", "acp-claude", "ACP 桥接启动命令")
	})
}

// p3ContinueRejected 断言一次续聊因绑定复核失败被拒绝：错误含 want 全部关键字；Engine 投影（含 Version、
// 旧会话/旧 run）与权威 feed 完全不变；不产生新 run 目录；Fake 调用次数不增；旧会话仍可按原快照读取。
func p3ContinueRejected(t *testing.T, f *fixture, b *workbench.Backend, fake *p3RecordingFactsAgent, before engine.Projection, feedBefore []ui.Message, callsBefore int64, want ...string) {
	t.Helper()
	err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "续聊复核失败不应产生新 run"})
	if err == nil {
		t.Fatalf("绑定复核失败时续聊必须被拒绝，实际成功")
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("续聊绑定复核错误需包含 %q，实际: %v", w, err)
		}
	}
	after := f.eng.Projection()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("续聊复核失败不得修改 Engine 投影/Version/旧会话：\nbefore=%+v\nafter=%+v", before, after)
	}
	feedAfter, auth, ferr := b.M3SessionFeed("ws-1")
	if ferr != nil || !auth || !reflect.DeepEqual(feedBefore, feedAfter) {
		t.Fatalf("续聊复核失败不得改动旧会话权威 feed：auth=%v err=%v\nbefore=%+v\nafter=%+v", auth, ferr, feedBefore, feedAfter)
	}
	if got := fake.requestCount(); got != callsBefore {
		t.Fatalf("续聊复核失败不得新增 Fake 调用：before=%d after=%d", callsBefore, got)
	}
	if _, statErr := os.Stat(filepath.Join(f.storeRoot, "runs", "ws-1-run-3")); !os.IsNotExist(statErr) {
		t.Fatalf("续聊复核失败不得产生第三个 run 目录（stat err=%v）", statErr)
	}
}

// TestP3ContinueRevalidatesBindings 覆盖 P3c 续聊前复核：
//   - 同一 Boot/instances 的新 Backend 对已解析冻结会话续聊成功（sessionBindingsOf 还原的绑定，含
//     EntryVersion，能通过 driverboot.ValidateBindings），第二轮真实 run 完成且 feed 追加；
//   - 缺少实例快照、实例变 pending、证书失效的新 Backend 续聊都被拒：错误列出受影响成员与原因，
//     Engine 投影/旧会话/旧 run/feed/Fake 调用数全部不变，不产生新 run。
func TestP3ContinueRevalidatesBindings(t *testing.T) {
	p3IsolateEnv(t)
	entry := filepath.Join(t.TempDir(), "fake-dsh.cmd")
	inst := p3DSHInstance("inst-dsh", entry)
	cert := p3TestCert(t, "dsh", entry, p3InstanceVersion)
	globalDir := t.TempDir()
	boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, p3Perms())
	fake := &p3RecordingFactsAgent{final: "p3 continue final"}
	f := p3NewFixtureWithAgents(t, map[string]agent.Agent{inst.ID: fake})
	baseOpts := []workbench.Option{
		workbench.WithGlobalDir(globalDir),
		workbench.WithMissionRef("refs/heads/main"),
	}

	// 第一轮：真实首条输入冻结会话并完成。
	b1 := p2Backend(t, f, append(append([]workbench.Option(nil), baseOpts...),
		workbench.WithDriverBoot(boot, []discovery.Instance{inst}))...)
	if err := b1.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	if err := b1.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "第一轮\n原文"}); err != nil {
		t.Fatalf("P3 首条输入应成功: %v", err)
	}
	run1, run1State := p2CurrentRun(t, f, "ws-1")
	step1 := p2StepByKind(t, run1State, engine.StepKindInitial)
	p2WaitStep(t, f, run1, step1.ID, engine.StepDone)
	if got := fake.requestCount(); got != 1 {
		t.Fatalf("首轮后 Fake 调用应为 1，实际 %d", got)
	}

	// 同一 boot/instances 的新 Backend 续聊：ValidateBindings 必须接受 P3c 解析后的冻结绑定。
	b2 := p2Backend(t, f, append(append([]workbench.Option(nil), baseOpts...),
		workbench.WithDriverBoot(boot, []discovery.Instance{inst}))...)
	if err := b2.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "第二轮\n续聊"}); err != nil {
		t.Fatalf("已解析冻结会话经 ValidateBindings 续聊应成功: %v", err)
	}
	ep2 := f.eng.Projection()
	sess2 := ep2.Sessions["ws-1"]
	if len(sess2.RunIDs) != 2 || sess2.RunIDs[0] != run1 || sess2.CurrentRunID != "ws-1-run-2" {
		t.Fatalf("续聊应追加第二个 run 并保留首个 run：runIDs=%v current=%q", sess2.RunIDs, sess2.CurrentRunID)
	}
	run2 := sess2.RunIDs[1]
	run2State := ep2.Runs[run2]
	step2 := p2StepByKind(t, run2State, engine.StepKindContinue)
	p2WaitStep(t, f, run2, step2.ID, engine.StepDone)
	if got := fake.requestCount(); got != 2 {
		t.Fatalf("续聊成功后 Fake 调用应为 2，实际 %d", got)
	}
	reqs := fake.requests()
	if len(reqs) != 2 || reqs[1].SessionID != "p3-backend-"+string(p2AnalystMember) || reqs[1].MemberID != p2AnalystMember {
		t.Fatalf("续聊请求应沿用首轮冻结的只读成员与后端会话：%+v", reqs)
	}
	if mb := f.eng.Projection().Sessions["ws-1"].Bindings[p2AnalystMember]; mb.AgentID != inst.ID || mb.Driver != dsh.Name || mb.EntryVersion != inst.Version {
		t.Fatalf("续聊后冻结绑定仍应保留解析后的实例事实：%+v", mb)
	}
	fb, auth, ferr := b2.M3SessionFeed("ws-1")
	if ferr != nil || !auth || len(fb) != 4 {
		t.Fatalf("两轮 feed 应共 4 条（用户+结果 ×2）：auth=%v err=%v feed=%+v", auth, ferr, fb)
	}
	if u := p2FeedByID(t, fb, "feed-user-"+run2); u.Author != "user" || u.Body != "第二轮\n续聊" {
		t.Fatalf("续聊用户 feed 应逐字节保留原文：%+v", u)
	}
	if r := p2FeedByID(t, fb, "feed-result-"+step2.ID); r.Author != p2AnalystMember || r.Body != "p3 continue final" {
		t.Fatalf("续聊结果 feed 应来自 Fake FactsAgent 的真实 Engine 归约：%+v", r)
	}

	// 失败复核的统一前置快照。
	beforeBad := f.eng.Projection()
	feedBefore := append([]ui.Message(nil), fb...)
	callsBefore := fake.requestCount()

	// 1) 新 Backend 的 discovery 快照缺少该实例：不能续聊，不自动换入口。
	bMissing := p2Backend(t, f, append(append([]workbench.Option(nil), baseOpts...),
		workbench.WithDriverBoot(boot, nil))...)
	p3ContinueRejected(t, f, bMissing, fake, beforeBad, feedBefore, callsBefore,
		"绑定当前不可用，拒绝续聊", "analyst.analyst", inst.ID, "已不在登记列表")

	// 2) 实例快照变为 pending：按同一 ID 复核仍拒绝，不换厂商/入口。
	pending := inst
	pending.Status = agent.AgentPendingDriver
	pending.StatusReason = "证书已失效，等待重新校准"
	bPending := p2Backend(t, f, append(append([]workbench.Option(nil), baseOpts...),
		workbench.WithDriverBoot(boot, []discovery.Instance{pending}))...)
	p3ContinueRejected(t, f, bPending, fake, beforeBad, feedBefore, callsBefore,
		"绑定当前不可用，拒绝续聊", "analyst.analyst", inst.ID, "pending-driver")

	// 3) Boot 内存证书失效（无证书）：每次续聊重新核对证书/入口匹配，不沿用旧冻结信任。
	bootNoCert := p3Boot(t, globalDir, nil, p3Perms())
	bNoCert := p2Backend(t, f, append(append([]workbench.Option(nil), baseOpts...),
		workbench.WithDriverBoot(bootNoCert, []discovery.Instance{inst}))...)
	p3ContinueRejected(t, f, bNoCert, fake, beforeBad, feedBefore, callsBefore,
		"绑定当前不可用，拒绝续聊", "analyst.analyst", "校准证书")

	// 三组失败之后旧会话/旧 run/feed/Fake 调用仍与复核前一致。
	epFinal := f.eng.Projection()
	if len(epFinal.Runs) != 2 || epFinal.Sessions["ws-1"].CurrentRunID != "ws-1-run-2" {
		t.Fatalf("续聊复核失败后旧会话/旧 run 必须原样保留：sessions=%+v runs=%d", epFinal.Sessions, len(epFinal.Runs))
	}
	if _, statErr := os.Stat(filepath.Join(f.storeRoot, "runs", "ws-1-run-3")); !os.IsNotExist(statErr) {
		t.Fatalf("三次复核失败都不得产生新 run 目录（stat err=%v）", statErr)
	}
}

// p3AssertStartRejectedNoEngine 是写角色/全成员校验拒绝的公共断言：Engine 投影不变、Fake 0 调用、
// 无 session/run 落盘、ws-1 草稿保留未冻结且可改。
func p3AssertStartRejectedNoEngine(t *testing.T, f *fixture, b *workbench.Backend, fake *p3RecordingFactsAgent, epBefore engine.Projection, wantRole string) {
	t.Helper()
	if after := f.eng.Projection(); !reflect.DeepEqual(epBefore, after) {
		t.Fatalf("拒绝不得创建/冻结 Engine 会话或 run：\nbefore=%+v\nafter=%+v", epBefore, after)
	}
	if len(epBefore.Sessions) != 0 || len(epBefore.Runs) != 0 {
		t.Fatalf("夹具前提：拒绝前 Engine 应为空：%+v", epBefore)
	}
	if got := fake.requestCount(); got != 0 {
		t.Fatalf("拒绝不得调用 Fake FactsAgent，实际 %d 次", got)
	}
	for _, rel := range []string{filepath.Join("sessions", "ws-1.json"), filepath.Join("runs", "ws-1-run-1")} {
		if _, statErr := os.Stat(filepath.Join(f.storeRoot, rel)); !os.IsNotExist(statErr) {
			t.Fatalf("拒绝不得写入磁盘路径 %s（stat err=%v）", rel, statErr)
		}
	}
	p := b.Projection()
	if p.ActiveSessionID != "ws-1" || len(p.Sessions) != 1 {
		t.Fatalf("拒绝后活动会话应仍为未冻结草稿 ws-1：active=%q sessions=%+v", p.ActiveSessionID, p.Sessions)
	}
	d := p2FindSession(t, p, "ws-1")
	if d.Frozen || d.Closed || d.Run != nil || d.DefaultRole != wantRole {
		t.Fatalf("拒绝后草稿应保留为未冻结的 %s 草稿：%+v", wantRole, d)
	}
}

// TestP3WriteRoleStillRefusedAndAllMembersValidated 锁定 P3c 的只读边界与全成员预检：
//   - 默认角色 coder（写）→ 原 P2 只读拒绝，先于任何驱动解析/Engine 调用；
//   - 默认 analyst 但启用的 coder 没有 workspace-write 的 PermissionModes 映射 → 预检拒绝（不冻结），
//     错误明确指出受影响成员 coder.coder；
//   - 默认 analyst 但 coder 模板显式指向不存在的实例 → 预检拒绝，错误指出 coder.coder 与缺失实例；
//   - 三种情况均无 Engine 投影/Version/磁盘副作用、Fake 0 调用、草稿保留且可继续编辑。
func TestP3WriteRoleStillRefusedAndAllMembersValidated(t *testing.T) {
	t.Run("default coder still refused before binding preflight", func(t *testing.T) {
		p3IsolateEnv(t)
		entry := filepath.Join(t.TempDir(), "fake-dsh.cmd")
		inst := p3DSHInstance("inst-dsh", entry)
		cert := p3TestCert(t, "dsh", entry, p3InstanceVersion)
		globalDir := t.TempDir()
		boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, p3Perms())
		fake := &p3RecordingFactsAgent{}
		f := p3NewFixtureWithAgents(t, map[string]agent.Agent{inst.ID: fake})
		b := p2Backend(t, f,
			workbench.WithGlobalDir(globalDir),
			workbench.WithMissionRef("refs/heads/main"),
			workbench.WithDriverBoot(boot, []discovery.Instance{inst}),
		)
		if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
			t.Fatalf("open-workspace: %v", err)
		}
		if err := b.Submit(ui.Command{Kind: "set-default-role", SessionID: "ws-1", Role: "coder"}); err != nil {
			t.Fatalf("set-default-role coder: %v", err)
		}
		epBefore := f.eng.Projection()
		err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "写角色默认成员不应冻结"})
		if err == nil {
			t.Fatal("默认成员为写角色 coder 时首条输入必须被拒绝")
		}
		if !strings.Contains(err.Error(), "只读") || !strings.Contains(err.Error(), "写角色") {
			t.Fatalf("写角色拒绝错误应沿用原 P2 只读/工作包说明：%v", err)
		}
		if strings.Contains(err.Error(), "成员绑定预检失败") {
			t.Fatalf("默认写角色拒绝应先于驱动绑定预检（不进入 ResolveBindings）：%v", err)
		}
		p3AssertStartRejectedNoEngine(t, f, b, fake, epBefore, "coder")
		// 改回只读角色后同一草稿仍可改（本地草稿未损坏）。
		if err := b.Submit(ui.Command{Kind: "set-default-role", SessionID: "ws-1", Role: "analyst"}); err != nil {
			t.Fatalf("写角色拒绝后草稿应可改回 analyst: %v", err)
		}
		if d := p2FindSession(t, b.Projection(), "ws-1"); d.DefaultRole != "analyst" || d.Frozen {
			t.Fatalf("改回后草稿应保持未冻结 analyst：%+v", d)
		}
	})

	t.Run("enabled coder without workspace-write mapping rejects all-member preflight", func(t *testing.T) {
		p3IsolateEnv(t)
		entry := filepath.Join(t.TempDir(), "fake-dsh.cmd")
		inst := p3DSHInstance("inst-dsh", entry)
		cert := p3TestCert(t, "dsh", entry, p3InstanceVersion)
		globalDir := t.TempDir()
		// 只给 read-only 映射：默认 analyst/reviewer 可解析，但启用的 coder 要求 workspace-write → 整次拒绝。
		boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, map[string]string{"read-only": "p3-ro-preset"})
		fake := &p3RecordingFactsAgent{}
		f := p3NewFixtureWithAgents(t, map[string]agent.Agent{inst.ID: fake})
		b := p2Backend(t, f,
			workbench.WithGlobalDir(globalDir),
			workbench.WithMissionRef("refs/heads/main"),
			workbench.WithDriverBoot(boot, []discovery.Instance{inst}),
		)
		if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
			t.Fatalf("open-workspace: %v", err)
		}
		epBefore := f.eng.Projection()
		err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "默认 analyst 但启用 coder 缺写映射"})
		if err == nil {
			t.Fatal("启用的 coder 没有 workspace-write 映射时整次 session.start 必须被预检拒绝")
		}
		for _, w := range []string{"成员绑定预检失败", "coder.coder", "workspace-write", "PermissionModes"} {
			if !strings.Contains(err.Error(), w) {
				t.Fatalf("预检拒绝错误需指出受影响成员 coder.coder 与原因 %q，实际: %v", w, err)
			}
		}
		p3AssertStartRejectedNoEngine(t, f, b, fake, epBefore, "analyst")
		if err := b.Submit(ui.Command{Kind: "set-model", SessionID: "ws-1", Model: "p3-analyst-editable"}); err != nil {
			t.Fatalf("预检拒绝后草稿应仍可修改: %v", err)
		}
		if d := p2FindSession(t, b.Projection(), "ws-1"); d.Model != "p3-analyst-editable" || d.Frozen {
			t.Fatalf("预检拒绝后草稿应只改本地模型且保持未冻结：%+v", d)
		}
	})

	t.Run("enabled coder with missing explicit instance rejects all-member preflight", func(t *testing.T) {
		p3IsolateEnv(t)
		entry := filepath.Join(t.TempDir(), "fake-dsh.cmd")
		inst := p3DSHInstance("inst-dsh", entry)
		cert := p3TestCert(t, "dsh", entry, p3InstanceVersion)
		globalDir := t.TempDir()
		boot := p3Boot(t, globalDir, map[string]*calibration.Manifest{dsh.Name: cert}, p3Perms())
		fake := &p3RecordingFactsAgent{}
		f := p3NewFixtureWithAgents(t, map[string]agent.Agent{inst.ID: fake})
		// 工作区覆盖 coder 模板：显式 agent 指向未登记实例（默认 analyst 仍可解析可用实例）。
		p2WriteRoleTemplate(t, f.repo, "coder", p3CoderMissingInstanceTOML)
		b := p2Backend(t, f,
			workbench.WithGlobalDir(globalDir),
			workbench.WithMissionRef("refs/heads/main"),
			workbench.WithDriverBoot(boot, []discovery.Instance{inst}),
		)
		if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
			t.Fatalf("open-workspace: %v", err)
		}
		epBefore := f.eng.Projection()
		err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "启用的 coder 指向缺失实例"})
		if err == nil {
			t.Fatal("启用的 coder 指向缺失实例时整次 session.start 必须被预检拒绝")
		}
		for _, w := range []string{"成员绑定预检失败", "coder.coder", "inst-missing"} {
			if !strings.Contains(err.Error(), w) {
				t.Fatalf("预检拒绝错误需指出受影响成员 coder.coder 与缺失实例 %q，实际: %v", w, err)
			}
		}
		p3AssertStartRejectedNoEngine(t, f, b, fake, epBefore, "analyst")
	})
}

// p3CoderMissingInstanceTOML 是工作区覆盖的 coder 模板：显式指向一个未登记实例，
// 用于验证全成员预检会因非默认成员的实例缺失而拒绝整次只读会话启动（不猜默认入口）。
const p3CoderMissingInstanceTOML = `id = "coder"
name = "代码编写者"
description = "P3 预检夹具：coder 显式指向不存在的实例"
sandbox = "workspace-write"
approval = "never"
agent = "inst-missing"
schema = "none"
owns = ["outbox/report.md"]
prompt = '''
你是预检夹具中的写角色：仅用于验证全成员绑定校验会拒绝缺失实例。
'''
`

// TestP3WithNilBootKeepsP2Legacy 锁定 WithDriverBoot(nil, ...) 完全保留 P2 legacy 行为：
// 即使注入了实例快照（且该实例是 pending、若走预检必然失败），boot 为 nil 时不解析/不校验绑定，
// 草稿仍按 P2 语义把默认成员的 driver/model 带入绑定（非默认成员不猜），首轮与续聊都照常成功。
func TestP3WithNilBootKeepsP2Legacy(t *testing.T) {
	p3IsolateEnv(t)
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	pending := p3DSHInstance("inst-pending", filepath.Join(t.TempDir(), "pending-dsh.cmd"))
	pending.Status = agent.AgentPendingDriver
	pending.StatusReason = "若走预检必被拒绝的 pending 实例"
	b := p2Backend(t, f,
		workbench.WithGlobalDir(t.TempDir()),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDriverBoot(nil, []discovery.Instance{pending}),
	)
	m3 := ui.NewM3Controller(b)
	if err := m3.OpenWorkspace(f.repo); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if err := m3.SetDefaultModel("fixture-model"); err != nil {
		t.Fatalf("SetDefaultModel: %v", err)
	}
	if err := m3.SetDefaultDriver("fixture-driver"); err != nil {
		t.Fatalf("SetDefaultDriver: %v", err)
	}
	raw1 := "P2 legacy 首条\n原文 "
	if err := m3.SubmitInput(raw1); err != nil {
		t.Fatalf("WithDriverBoot(nil) 时首条输入应保持 P2 成功语义: %v", err)
	}
	ep := f.eng.Projection()
	sess, ok := ep.Sessions["ws-1"]
	if !ok || !sess.Frozen {
		t.Fatalf("WithDriverBoot(nil) 时仍应由 session.start 冻结草稿：%+v", sess)
	}
	if len(sess.FrozenRules.Binding) != 3 || len(sess.Bindings) != 3 {
		t.Fatalf("P2 legacy 仍应为 3 个启用成员建立绑定：rules=%d sessions=%d", len(sess.FrozenRules.Binding), len(sess.Bindings))
	}
	// P2 legacy 绑定原样：默认成员从草稿带入 driver/model（AgentID 仍空），非默认成员不套用草稿选择。
	legacyAnalyst := sess.Bindings[p2AnalystMember]
	if legacyAnalyst.AgentID != "" || legacyAnalyst.Driver != "fixture-driver" || legacyAnalyst.EntryVersion != "" ||
		legacyAnalyst.Model.Mode != "pick" || legacyAnalyst.Model.Selected != "fixture-model" {
		t.Fatalf("WithDriverBoot(nil) 的默认成员绑定应完全保留 P2 草稿带入语义（不解析 AgentID/EntryVersion）：%+v", legacyAnalyst)
	}
	if legacyCoder := sess.Bindings["coder.coder"]; legacyCoder.Driver != "" || legacyCoder.Model.Mode != "follow" || legacyCoder.AgentID != "" {
		t.Fatalf("WithDriverBoot(nil) 时非默认成员绑定不得套用草稿 driver/model：%+v", legacyCoder)
	}
	if rb := sess.FrozenRules.Binding; rb[2].AgentID != "" || rb[2].Driver != "" || rb[2].ModelObserved.EntryVersion != "" {
		t.Fatalf("WithDriverBoot(nil) 时 FrozenRules.Binding 应保持 P2 未解析原样：%+v", rb)
	}
	run1, run1State := p2CurrentRun(t, f, "ws-1")
	step1 := p2StepByKind(t, run1State, engine.StepKindInitial)
	p2WaitStep(t, f, run1, step1.ID, engine.StepDone)
	if got := hits.Load(); got != 1 {
		t.Fatalf("P2 legacy 首轮 Runner 应恰为 1 次，实际 %d", got)
	}
	// 续聊也不触发 boot 校验（pending 快照若被使用必然失败），P2 legacy 续聊照常成功。
	if err := m3.SubmitInput("P2 legacy 续聊"); err != nil {
		t.Fatalf("WithDriverBoot(nil) 时续聊应保持 P2 成功语义: %v", err)
	}
	ep2 := f.eng.Projection()
	if len(ep2.Sessions["ws-1"].RunIDs) != 2 {
		t.Fatalf("P2 legacy 续聊应追加第二个 run：runIDs=%v", ep2.Sessions["ws-1"].RunIDs)
	}
	run2 := ep2.Sessions["ws-1"].RunIDs[1]
	step2 := p2StepByKind(t, ep2.Runs[run2], engine.StepKindContinue)
	p2WaitStep(t, f, run2, step2.ID, engine.StepDone)
	if got := hits.Load(); got != 2 {
		t.Fatalf("P2 legacy 两轮 Runner 应恰为 2 次，实际 %d", got)
	}
	feed, auth, err := b.M3SessionFeed("ws-1")
	if err != nil || !auth || len(feed) != 4 {
		t.Fatalf("P2 legacy 两轮 feed 应为 4 条：auth=%v err=%v feed=%+v", auth, err, feed)
	}
}
