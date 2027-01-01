package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/acp"
	"coagents/internal/store"
)

// allowAllGate 是测试夹具：显式注入 AgentRunner 的放行准入门。
var allowAllGate = agent.AdmitGateFunc(func(agent.GateRequest) agent.GateDecision {
	return agent.GateDecision{Allowed: true, Status: "admitted", Evidence: "test gate allow"}
})

// gateConsultingAgent 模拟真实 ACP 驱动：先取 Runner 注入的准入门，
// 在「执行」fs/write_text_file 前用 DescribeHostAction 形状的 ActionPlan 过 Admit；
// 被拒绝时返回 ErrKind=scope-blocked 的结构化失败，绝不继续执行。
type gateConsultingAgent struct {
	mu        sync.Mutex
	reqs      []agent.Request
	targetRel string // 相对 req.Cwd 的目标写路径
}

func (a *gateConsultingAgent) Name() string { return "gate-consulting" }

func (a *gateConsultingAgent) Run(_ context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	a.mu.Lock()
	a.reqs = append(a.reqs, req)
	a.mu.Unlock()
	if req.Gate == nil {
		return agent.Result{Err: errors.New("req.Gate 未注入，拒绝执行（fail-closed）")}, nil
	}
	target := filepath.Join(req.Cwd, filepath.FromSlash(a.targetRel))
	plan := agent.ActionPlan{
		ID: "ap-host-1", MemberID: string(req.MemberID), EntryProfile: "acp-host",
		Tool: "fs/write_text_file", Operation: "fs/write_text_file",
		ReadKeys:  agent.DomainSet{Complete: true, Keys: []agent.DomainKey{}},
		WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: req.RepoIdentity, Resource: target}}},
	}
	dec := req.Gate.AdmitAction(agent.GateRequest{
		IntentID: req.IntentID, RunID: req.RunID, Member: string(req.MemberID),
		Kind: "tool", Tool: plan.Tool, Plan: plan,
		Cwd: req.Cwd, RepoIdentity: req.RepoIdentity,
		Frozen: agent.GatePermission{Sandbox: req.Sandbox, ReadOnly: req.Sandbox == "read-only"},
	})
	if !dec.Allowed {
		return agent.Result{
			ErrKind: agent.ErrScopeBlocked,
			Err:     fmt.Errorf("scope-blocked (%s): %s", dec.Status, strings.Join(dec.Reasons, "; ")),
		}, nil
	}
	if ev != nil {
		ev <- agent.Event{Kind: agent.EventFinal, Text: "wrote " + a.targetRel}
	}
	return agent.Result{SessionID: "returned-session", Final: "done"}, nil
}

// 未配置写域准入门时，AgentRunner 必须拒绝启动步骤（fail-closed，不得静默放行）。
func TestAgentRunnerWithoutGateRefusesStepLaunch(t *testing.T) {
	ag := &gateConsultingAgent{targetRel: "work/a.txt"}
	runner := NewAgentRunner(map[string]agent.Agent{"default": ag})
	res, err := runner.Run(context.Background(), StepSpec{
		ID: "s-no-gate", RunID: "r1", MemberID: "coder.c1",
		Cwd: t.TempDir(), Sandbox: "workspace-write", Prompt: "p",
	}, nil)
	if err == nil {
		t.Fatal("未配置准入门的 AgentRunner 必须拒绝启动步骤")
	}
	if !strings.Contains(err.Error(), "准入门") {
		t.Fatalf("拒绝错误必须明确指出缺少写域准入门: %v", err)
	}
	if res.WriteState != WriteNone {
		t.Fatalf("未配置准入门、未调用任何 agent 的拒绝必须为 WriteNone（确定零写入、可释放未用写域）: %+v", res)
	}
	ag.mu.Lock()
	called := len(ag.reqs)
	ag.mu.Unlock()
	if called != 0 {
		t.Fatal("拒绝启动时不得调用任何 agent")
	}
}

// 配置准入门后，AgentRunner 把 Gate/IntentID/RunID/ActionPlan/RepoIdentity 注入 agent.Request。
func TestAgentRunnerInjectsGateAndScopeContext(t *testing.T) {
	ag := &gateConsultingAgent{targetRel: "work/a.txt"}
	runner := NewAgentRunner(map[string]agent.Agent{"default": ag})
	runner.Gate = allowAllGate
	cwd := t.TempDir()
	plan := agent.ActionPlan{ID: "ap-step-1", MemberID: "coder.c1", WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: cwd, Resource: "work/"}}}}
	spec := StepSpec{
		ID: "s-gate", ScopeIntentID: "scope-s-gate", RunID: "run-1", MemberID: "coder.c1",
		Cwd: cwd, Worktree: cwd, Sandbox: "workspace-write", RepoIdentity: cwd,
		ActionPlan: plan, Prompt: "p",
	}
	if _, err := runner.Run(context.Background(), spec, nil); err != nil {
		t.Fatal(err)
	}
	ag.mu.Lock()
	defer ag.mu.Unlock()
	if len(ag.reqs) != 1 {
		t.Fatalf("agent 应被调用 1 次，实际 %d", len(ag.reqs))
	}
	got := ag.reqs[0]
	if got.Gate == nil {
		t.Fatal("agent.Request 必须携带准入门 Gate")
	}
	if got.IntentID != "scope-s-gate" || got.RunID != "run-1" || got.RepoIdentity != cwd {
		t.Fatalf("Gate/IntentID/RunID/RepoIdentity 注入错误: %+v", got)
	}
	if got.Plan.ID != plan.ID || len(got.Plan.WriteKeys.Keys) != 1 {
		t.Fatalf("ActionPlan 未透传: %+v", got.Plan)
	}
}

// ScopeGate 适配真实 ScopeManager：存在 Cancelling 墓碑时，工具写/读（含不相交只读）全部被拒。
func TestScopeAdmitGateBlocksToolOnCancellingTombstone(t *testing.T) {
	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer sm.Close()
	repo := t.TempDir()
	// 步骤自身的写域预留（Admit 关联 IntentID 时必须真实存在）。
	if _, err := sm.Reserve(ScopeIntent{
		IntentID: "scope-step-9", Member: "coder.c1", RepoIdentity: repo, Revision: 1,
		Paths: []string{"work/"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sm.Reserve(ScopeIntent{
		IntentID: "scope-blocker", Member: "coder.c2", RepoIdentity: repo, Revision: 1,
		Paths: []string{"blocker/keep.txt"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sm.RequestCancel("scope-blocker"); err != nil {
		t.Fatal(err)
	}
	gate := NewScopeAdmitGate(sm)
	cwd := t.TempDir()

	writePlan := agent.ActionPlan{
		EntryProfile: "acp-host", Tool: "fs/write_text_file", Operation: "fs/write_text_file",
		ReadKeys:  agent.DomainSet{Complete: true},
		WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: repo, Resource: filepath.Join(cwd, "work", "a.txt")}}},
	}
	dec := gate.AdmitAction(agent.GateRequest{
		IntentID: "scope-step-9", RunID: "run-1", Member: "coder.c1",
		Kind: "tool", Tool: "fs/write_text_file", Plan: writePlan,
		Cwd: cwd, RepoIdentity: repo,
		Frozen: agent.GatePermission{Sandbox: "workspace-write"},
	})
	if dec.Allowed || dec.Status != ScopeBlocked {
		t.Fatalf("Cancelling 期间工具写入必须被拒（blocked）: %+v", dec)
	}
	found := false
	for _, r := range dec.Reasons {
		if strings.Contains(r, "Cancelling") {
			found = true
		}
	}
	if !found {
		t.Fatalf("拒绝原因必须包含 Cancelling: %v", dec.Reasons)
	}

	readPlan := agent.ActionPlan{
		EntryProfile: "acp-host", Tool: "fs/read_text_file", Operation: "fs/read_text_file",
		ReadKeys:  agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: repo, Resource: filepath.Join(cwd, "unrelated", "r.txt")}}},
		WriteKeys: agent.DomainSet{Complete: true},
	}
	dec = gate.AdmitAction(agent.GateRequest{
		Kind: "tool", Tool: "fs/read_text_file", Plan: readPlan,
		Cwd: cwd, RepoIdentity: repo,
		Frozen: agent.GatePermission{Sandbox: "read-only", ReadOnly: true},
	})
	if dec.Allowed {
		t.Fatalf("Cancelling 期间只读 RPC/工具同样必须被拒: %+v", dec)
	}
}

// ScopeGate 把宿主绝对路径键换算为仓库相对键并执行预留覆盖校验：
// 预留范围内放行，越出预留写域拒绝；只读冻结权限拒绝写工具。
func TestScopeAdmitGateConvertsKeysAndEnforcesReservation(t *testing.T) {
	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer sm.Close()
	repo := t.TempDir()
	cwd := t.TempDir() // 成员 worktree
	if _, err := sm.Reserve(ScopeIntent{
		IntentID: "scope-step-1", Member: "coder.c1", RunID: "run-1",
		RepoIdentity: repo, Revision: 1, Paths: []string{"pkg/"},
	}); err != nil {
		t.Fatal(err)
	}
	gate := NewScopeAdmitGate(sm)

	writeReq := func(rel string, frozen agent.GatePermission) agent.GateRequest {
		return agent.GateRequest{
			IntentID: "scope-step-1", RunID: "run-1", Member: "coder.c1",
			Kind: "tool", Tool: "fs/write_text_file",
			Plan: agent.ActionPlan{
				EntryProfile: "acp-host", Tool: "fs/write_text_file", Operation: "fs/write_text_file",
				ReadKeys:  agent.DomainSet{Complete: true},
				WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: repo, Resource: filepath.Join(cwd, filepath.FromSlash(rel))}}},
			},
			Cwd: cwd, RepoIdentity: repo, Frozen: frozen,
		}
	}
	dec := gate.AdmitAction(writeReq("pkg/a.go", agent.GatePermission{Sandbox: "workspace-write"}))
	if !dec.Allowed {
		t.Fatalf("预留范围内的写必须放行: %+v", dec)
	}
	dec = gate.AdmitAction(writeReq("other/b.go", agent.GatePermission{Sandbox: "workspace-write"}))
	if dec.Allowed || dec.Status != ScopeBlocked {
		t.Fatalf("越出预留写域的写必须被拒: %+v", dec)
	}
	if len(dec.Reasons) == 0 || !strings.Contains(strings.Join(dec.Reasons, ";"), "越出预留") {
		t.Fatalf("越界原因必须明确: %v", dec.Reasons)
	}
	dec = gate.AdmitAction(writeReq("pkg/c.go", agent.GatePermission{Sandbox: "read-only", ReadOnly: true}))
	if dec.Allowed || dec.Status != ScopeDenied {
		t.Fatalf("只读冻结权限下非 outbox 写工具必须被拒（denied）: %+v", dec)
	}
}

// 组合测试：真实 Host.AdmitHostAction → NewScopeAdmitGate → 真实 Reserve 的完整链路。
// read-only reviewer 的 outbox 交付写（预留覆盖）放行；预留外写仍拒；RepoIdentity 沿请求透传。
func TestHostAdmitScopeThroughRealGateAndReservation(t *testing.T) {
	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer sm.Close()
	repo := t.TempDir()
	cwd := t.TempDir()
	outboxRel := ".coagents/outbox/reviewer.main/review.json"
	if _, err := sm.Reserve(ScopeIntent{
		IntentID: "scope-rev-step", Member: "reviewer.main", RunID: "run-rev",
		RepoIdentity: repo, Revision: 1,
		Paths:     []string{outboxRel},
		WriteKeys: []agent.DomainKey{{Kind: "path", Identity: repo, Resource: outboxRel}},
	}); err != nil {
		t.Fatal(err)
	}
	host := acp.NewHost(acp.HostConfig{
		Policy:       agent.HostPolicy{ReadFiles: true, WriteFiles: true, WritableRoots: []string{cwd}},
		Cwd:          cwd,
		Gate:         NewScopeAdmitGate(sm),
		RunID:        "run-rev",
		IntentID:     "scope-rev-step",
		Member:       "reviewer.main",
		RepoIdentity: repo,
		Frozen:       agent.GatePermission{Sandbox: agent.SandboxPolicy("read-only"), ReadOnly: true},
	})
	// outbox 交付写在预留覆盖内放行（RepoIdentity 透传命中预留身份）。
	if herr := host.AdmitHostAction("fs/write_text_file", []byte(`{"path":"`+outboxRel+`","content":"{}"}`)); herr != nil {
		t.Fatalf("read-only reviewer 的 outbox 交付写必须经预留放行: %+v", herr)
	}
	// outbox 目录之外的写仍拒（权限语义先于预留）。
	if herr := host.AdmitHostAction("fs/write_text_file", []byte(`{"path":"other/x.txt","content":"no"}`)); herr == nil {
		t.Fatal("read-only 角色的预留外写必须被拒")
	}
	// 越界同目录文件也拒（预留逐键覆盖，不是整个 outbox 目录放行）。
	if herr := host.AdmitHostAction("fs/write_text_file", []byte(`{"path":".coagents/outbox/reviewer.main/other.txt","content":"no"}`)); herr == nil {
		t.Fatal("预留外的 outbox 文件写必须被拒")
	}
	// 权限协商 RPC 声明为完整空域，不再无条件 scope-blocked。
	if herr := host.AdmitHostAction("session/request_permission", []byte(`{"options":[]}`)); herr != nil {
		t.Fatalf("request_permission 是无共享副作用的权限协商，不得被门无条件阻断: %+v", herr)
	}
}

// 端到端：调度放行后的真实执行步骤在 Admit 拒绝时——
// 不执行工具、步骤如实转为失败/needs-human、Reason 携带拒绝原因、预留墓碑不被释放。
func TestEngineStepFailsWhenScopeGateDeniesExecution(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	workDir := t.TempDir()

	ag := &gateConsultingAgent{targetRel: "work/inside-own.txt"}
	runner := NewAgentRunner(map[string]agent.Agent{"default": ag})
	e, _, runID := startTestEngineWithDir(t, st, runner, workDir)
	// 必须挂在 Engine 自己的 ScopeManager 上：预留/墓碑与 launchStep 的 reserveScopeTombstone 同源。
	gate := NewScopeAdmitGate(e.scopes)
	runner.Gate = gate
	// 另一成员的 Cancelling 墓碑：与步骤写域不相交（调度可放行），
	// 但执行前的 Admit 仍必须按「Cancelling 禁止一切共享工具」拒绝——这正是 I4 缺口要堵住的点。
	if _, err := e.scopes.Reserve(ScopeIntent{
		IntentID: "scope-blocker", Member: "coder.c2", RepoIdentity: workDir, Revision: 1,
		Paths: []string{"blocker/keep.txt"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.scopes.RequestCancel("scope-blocker"); err != nil {
		t.Fatal(err)
	}

	if _, err := e.Submit(Command{
		ID: "gate-e2e-step", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "gate-e2e-s1", MemberID: "coder.c1",
			Cwd: workDir, Owns: []string{"work/"}, Prompt: "write inside own scope",
		}),
	}); err != nil {
		t.Fatal(err)
	}

	waitCond(t, 10*time.Second, "步骤应在 Admit 拒绝后如实失败", func() bool {
		return stepByID(e.Projection(), runID, "gate-e2e-s1").Status == StepFailed
	})

	p := e.Projection()
	run := p.Runs[runID]
	step := run.Steps["gate-e2e-s1"]
	if !run.NeedsHuman {
		t.Fatalf("Admit 拒绝后 run 必须进入 needs-human: %+v", run)
	}
	if !strings.Contains(step.Err, "scope-blocked") || !strings.Contains(step.Err, "Cancelling") {
		t.Fatalf("步骤错误必须携带 Admit 拒绝原因: %q", step.Err)
	}
	if !strings.Contains(run.Reason, "scope-blocked") {
		t.Fatalf("run Reason 必须携带 Admit 拒绝原因: %q", run.Reason)
	}
	if step.WriteState == WriteWritten {
		t.Fatal("被拒绝执行的步骤不得标记为已写入")
	}
	// 本步预留墓碑未被释放（未证实零写入），保持阻断直到人工/证据闭合。
	ts, ok, terr := e.scopes.Tombstone(scopeIntentID(step))
	if terr != nil || !ok {
		t.Fatalf("步骤写域预留必须仍然存在: ok=%v err=%v", ok, terr)
	}
	if ts.Phase == ScopePhaseSettled {
		t.Fatal("Admit 拒绝的失败步骤不得自动释放写域预留")
	}
	// 失败路径不得继续派出同包新写者。
	if step.CancelRequested {
		t.Fatal("该失败不是取消，不得标记取消")
	}
}

// outboxProbingAgent 在单轮内按 host 形状（绝对路径 + Identity=req.RepoIdentity）对多个目标
// 逐个过准入门：允许则真实写盘，拒绝只记录不中断。用于锁定「预留（含 outbox 白名单）→
// AgentRunner → agent 逐工具门 → 真实 Admit」全链路的放行/拒绝行为。
type outboxProbingAgent struct {
	mu     sync.Mutex
	writes []outboxProbeWrite
}

type outboxProbeWrite struct {
	rel     string // 相对 req.Cwd 的写目标
	allowed bool   // 期望准入门放行
}

func (a *outboxProbingAgent) Name() string { return "outbox-probing" }

func (a *outboxProbingAgent) Run(_ context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	if req.Gate == nil {
		return agent.Result{Err: errors.New("req.Gate 未注入，拒绝执行（fail-closed）")}, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.writes = nil
	for _, w := range []outboxProbeWrite{
		{rel: "work/inside.txt", allowed: true},
		{rel: ".coagents/outbox/" + string(req.MemberID) + "/report.md", allowed: true},
		{rel: "other/outside.txt", allowed: false},
	} {
		target := filepath.Join(req.Cwd, filepath.FromSlash(w.rel))
		plan := agent.ActionPlan{
			ID: "ap-host-outbox", MemberID: string(req.MemberID), EntryProfile: "acp-host",
			Tool: "fs/write_text_file", Operation: "fs/write_text_file",
			ReadKeys:  agent.DomainSet{Complete: true, Keys: []agent.DomainKey{}},
			WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: req.RepoIdentity, Resource: target}}},
		}
		dec := req.Gate.AdmitAction(agent.GateRequest{
			IntentID: req.IntentID, RunID: req.RunID, Member: string(req.MemberID),
			Kind: "tool", Tool: plan.Tool, Plan: plan,
			Cwd: req.Cwd, RepoIdentity: req.RepoIdentity,
			Frozen: agent.GatePermission{Sandbox: req.Sandbox, ReadOnly: req.Sandbox == "read-only"},
		})
		if dec.Allowed != w.allowed {
			return agent.Result{ErrKind: agent.ErrScopeBlocked, Err: fmt.Errorf(
				"outbox probe %s: gate decision mismatch (allowed=%v want=%v): %s",
				w.rel, dec.Allowed, w.allowed, strings.Join(dec.Reasons, "; "))}, nil
		}
		if !dec.Allowed {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return agent.Result{Err: err}, nil
		}
		if err := os.WriteFile(target, []byte("written via gate: "+w.rel), 0o600); err != nil {
			return agent.Result{Err: err}, nil
		}
		a.writes = append(a.writes, w)
	}
	return agent.Result{SessionID: "returned-session", Final: "done"}, nil
}

// 全链路：launchStep 真实预留（包 owns + outbox 白名单写键）→ AgentRunner 注入 →
// agent 逐工具门（真实 ScopeAdmitGate）→ 预留内包文件与 outbox 交付写落盘、预留外写被拒。
func TestEngineWriterWritesOwnScopeAndOutboxThroughRealGate(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workDir := t.TempDir()
	ag := &outboxProbingAgent{}
	runner := NewAgentRunner(map[string]agent.Agent{"default": ag})
	e, _, runID := startTestEngineWithDir(t, st, runner, workDir)
	runner.Gate = NewScopeAdmitGate(e.scopes)
	if _, err := e.Submit(Command{
		ID: "outbox-e2e-step", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "outbox-e2e-s1", MemberID: "coder.c1",
			Cwd: workDir, Worktree: workDir, Owns: []string{"work/"}, Prompt: "write own scope and outbox",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 10*time.Second, "写步骤经真实门完成", func() bool {
		return stepByID(e.Projection(), runID, "outbox-e2e-s1").Status == StepDone
	})
	for _, rel := range []string{"work/inside.txt", filepath.Join(".coagents", "outbox", "coder.c1", "report.md")} {
		data, rerr := os.ReadFile(filepath.Join(workDir, filepath.FromSlash(rel)))
		if rerr != nil || !strings.Contains(string(data), "written via gate") {
			t.Fatalf("预留覆盖内的写必须真实落盘 %s: data=%q err=%v", rel, data, rerr)
		}
	}
	if _, serr := os.Stat(filepath.Join(workDir, "other", "outside.txt")); !os.IsNotExist(serr) {
		t.Fatalf("预留外写不得落盘: %v", serr)
	}
	ag.mu.Lock()
	defer ag.mu.Unlock()
	if len(ag.writes) != 2 {
		t.Fatalf("应恰好完成 2 次预留覆盖内写入，实际 %+v", ag.writes)
	}
}

// 成员 outbox 白名单必须并入写域预留：空写键计划 + OutboxOwns 也真正落预留，
// 门适配器把指向该绝对路径的宿主写判定为预留覆盖放行，越界文件仍拒，取消/释放路径随既有写键工作。
func TestReserveIncludesOutboxWhitelistKeys(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e, _, _ := startTestEngine(t, st, &scriptedRunner{})

	repo := t.TempDir()
	runSt := &RunState{ID: "run-ob", SessionID: "sess-ob", Repo: repo, Cwd: repo}
	step := &Step{StepSpec: StepSpec{
		ID: "s-ob", MemberID: "coder.c1", Cwd: repo, Worktree: repo,
		OutboxOwns: []string{"outbox/report.md", "outbox/notes.md"},
		// 只读式空写键计划（如 reviewer）：仅凭计划不会预留，outbox 白名单必须补上写副作用声明。
		ActionPlan: agent.ActionPlan{ID: "ap-ob", MemberID: "coder.c1", WriteKeys: agent.DomainSet{Complete: true}},
	}}

	in := scopeIntentForStep(runSt, step)
	want := map[string]bool{
		".coagents/outbox/coder.c1/report.md": false,
		".coagents/outbox/coder.c1/notes.md":  false,
	}
	for _, k := range in.WriteKeys {
		if k.Kind == "path" && k.Identity == repo {
			if _, ok := want[k.Resource]; ok {
				want[k.Resource] = true
			}
		}
	}
	for res, seen := range want {
		if !seen {
			t.Fatalf("scopeIntentForStep 缺少 outbox 写键: %s（keys=%v）", res, in.WriteKeys)
		}
	}

	if err := e.reserveScopeTombstone(runSt, step); err != nil {
		t.Fatalf("outbox 白名单必须触发真实预留: %v", err)
	}
	ts, ok, terr := e.scopes.Tombstone(scopeIntentID(step))
	if terr != nil || !ok {
		t.Fatalf("预留必须存在: ok=%v err=%v", ok, terr)
	}
	if len(ts.WriteKeys) != 2 {
		t.Fatalf("预留写键应恰为 2 个 outbox 键: %v", ts.WriteKeys)
	}

	// 门适配器：宿主绝对路径写 → 换算为仓库相对键 → 预留覆盖判定。
	gate := NewScopeAdmitGate(e.scopes)
	gateWrite := func(rel string) agent.GateDecision {
		return gate.AdmitAction(agent.GateRequest{
			IntentID: scopeIntentID(step), RunID: runSt.ID, Member: "coder.c1",
			Kind: "tool", Tool: "fs/write_text_file",
			Plan: agent.ActionPlan{
				EntryProfile: "acp-host", Tool: "fs/write_text_file", Operation: "fs/write_text_file",
				ReadKeys:  agent.DomainSet{Complete: true},
				WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: repo, Resource: filepath.Join(repo, filepath.FromSlash(rel))}}},
			},
			Cwd: repo, RepoIdentity: repo,
			Frozen: agent.GatePermission{Sandbox: "workspace-write"},
		})
	}
	if dec := gateWrite(".coagents/outbox/coder.c1/report.md"); !dec.Allowed {
		t.Fatalf("outbox 白名单内的宿主写必须放行: %+v", dec)
	}
	if dec := gateWrite(".coagents/outbox/coder.c1/evil.md"); dec.Allowed {
		t.Fatal("outbox 越界文件必须被拒")
	}

	// 取消/释放路径随既有写键工作：逐键 executor-closed 证据后写键全部释放。
	for _, k := range ts.WriteKeys {
		if _, err := e.scopes.ApplyEvidence(ScopeEvidence{
			IntentID: scopeIntentID(step), ScopeRef: DomainScopeRef(k), Kind: "executor-closed",
			Verified: true, Ref: "test-closed", Revision: ts.Revision,
		}); err != nil {
			t.Fatalf("ApplyEvidence 失败: %v", err)
		}
	}
	tsAfter, ok2, _ := e.scopes.Tombstone(scopeIntentID(step))
	if !ok2 || !allTombstoneKeysReleased(tsAfter) {
		t.Fatalf("outbox 写键应随既有证据路径全部释放: %+v", tsAfter)
	}
}
