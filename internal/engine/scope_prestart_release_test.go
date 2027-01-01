package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// scopeBlockedTestAgent 模拟真实驱动在写域准入门拒绝后的结构化上报：
// knownNoWrites=true 表示拒绝发生在任何进程/会话/工具启动之前（如 DSH/ACP 启动前模型回合门）；
// 否则模拟执行已开始后的 host/tool 级 scope-blocked；emitWrite 模拟已观察到写工具事件。
type scopeBlockedTestAgent struct {
	knownNoWrites bool
	emitWrite     bool
}

func (a *scopeBlockedTestAgent) Name() string { return "scope-blocked-test" }

func (a *scopeBlockedTestAgent) Run(_ context.Context, _ agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	if a.emitWrite && ev != nil {
		ev <- agent.Event{Kind: agent.EventToolCall, Tool: "fs/write_text_file"}
	}
	return agent.Result{
		ErrKind:       agent.ErrScopeBlocked,
		Err:           errors.New("scope gate denied test action: scope-blocked"),
		KnownNoWrites: a.knownNoWrites,
	}, nil
}

// genericPrestartTestAgent 模拟 O-6 的其它启动前校验失败（如 manifest mismatch / 策略不支持 / Probe broken）：
// 不是 scope-blocked，但模型进程/会话尚未启动，驱动证明 KnownNoWrites。
type genericPrestartTestAgent struct {
	knownNoWrites bool
}

func (a *genericPrestartTestAgent) Name() string { return "generic-prestart-test" }

func (a *genericPrestartTestAgent) Run(_ context.Context, _ agent.Request, _ chan<- agent.Event) (agent.Result, error) {
	return agent.Result{
		Err:           errors.New("dsh: manifest mismatch before model process start"),
		KnownNoWrites: a.knownNoWrites,
	}, nil
}

// TestAgentRunnerGenericPrestartFailureKnownNoWritesMapsToWriteNone 回归 O-6 适配层：非 scope-blocked 的启动前
// 校验失败只要驱动证明 KnownNoWrites 且无写事件，也应归约 WriteNone（释放未用预留）；无证明仍保守 Unknown。
func TestAgentRunnerGenericPrestartFailureKnownNoWritesMapsToWriteNone(t *testing.T) {
	runner := NewAgentRunner(map[string]agent.Agent{"default": &genericPrestartTestAgent{knownNoWrites: true}})
	runner.Gate = allowAllGate
	spec := StepSpec{ID: "s-generic-known-none", RunID: "run-o6", MemberID: "coder.c1", Cwd: t.TempDir(), Sandbox: "workspace-write", Prompt: "p"}
	res, err := runner.Run(context.Background(), spec, nil)
	if err != nil {
		t.Fatalf("AgentRunner.Run transport err: %v", err)
	}
	if res.Err == nil || res.ErrKind != "" {
		t.Fatalf("应保留非 scope-blocked 的启动前校验错误: %+v", res)
	}
	if res.WriteState != WriteNone {
		t.Fatalf("非 scope-blocked 但 KnownNoWrites 且无写事件应映射 WriteNone: %+v", res)
	}

	runner.Agents["default"] = &genericPrestartTestAgent{knownNoWrites: false}
	res, err = runner.Run(context.Background(), spec, nil)
	if err != nil {
		t.Fatalf("AgentRunner.Run transport err: %v", err)
	}
	if res.Err == nil || res.WriteState != WriteUnknown {
		t.Fatalf("没有 KnownNoWrites 证明的启动前失败必须保持 WriteUnknown: %+v", res)
	}
}

// TestAgentRunnerPreInvocationFailuresAreWriteNone 覆盖 O-6 的 Engine 适配层启动前失败：未配置准入门或没有
// 注册 agent 时任何 agent.Run 都未被调用，确定零写入 → WriteNone（可释放未使用写域预留），而不再保守 Unknown。
func TestAgentRunnerPreInvocationFailuresAreWriteNone(t *testing.T) {
	spec := StepSpec{ID: "s-preinvoke", RunID: "run-o6-pre", MemberID: "coder.c1", AgentID: "missing-agent", Cwd: t.TempDir(), Prompt: "p"}

	runner := NewAgentRunner(map[string]agent.Agent{"default": &genericPrestartTestAgent{knownNoWrites: true}})
	res, err := runner.Run(context.Background(), spec, nil)
	if err == nil || !strings.Contains(err.Error(), "准入门") {
		t.Fatalf("未配置准入门必须拒绝启动: res=%+v err=%v", res, err)
	}
	if res.WriteState != WriteNone {
		t.Fatalf("未调用 agent 的启动前拒绝必须为 WriteNone: %+v", res)
	}

	runner.Gate = allowAllGate
	runner.Agents = map[string]agent.Agent{}
	res, err = runner.Run(context.Background(), spec, nil)
	if err == nil || !strings.Contains(err.Error(), "no agent registered") {
		t.Fatalf("未注册 agent 必须拒绝启动: res=%+v err=%v", res, err)
	}
	if res.WriteState != WriteNone {
		t.Fatalf("未找到 agent、未调用任何驱动的启动前失败必须为 WriteNone: %+v", res)
	}
}

// TestAgentRunnerKnownNoWritesMapsToWriteNone 回归 O-1 的适配层：只有驱动明确证明执行前已拒绝且本步
// 没有任何写事件时，AgentRunner 才把 WriteState 映射为 WriteNone；启动后 scope-blocked 仍保守 Unknown；
// 若已观察到写事件，即使驱动误标 KnownNoWrites 也必须保持 Written。
func TestAgentRunnerKnownNoWritesMapsToWriteNone(t *testing.T) {
	runner := NewAgentRunner(map[string]agent.Agent{"default": &scopeBlockedTestAgent{knownNoWrites: true}})
	runner.Gate = allowAllGate
	spec := StepSpec{ID: "s-known-none", RunID: "run-1", MemberID: "coder.c1", Cwd: t.TempDir(), Sandbox: "workspace-write", Prompt: "p"}
	res, err := runner.Run(context.Background(), spec, nil)
	if err != nil {
		t.Fatalf("AgentRunner.Run transport err: %v", err)
	}
	if res.ErrKind != agent.ErrScopeBlocked || res.Err == nil {
		t.Fatalf("必须保留结构化 scope-blocked 失败: %+v", res)
	}
	if res.WriteState != WriteNone {
		t.Fatalf("启动前准入门拒绝（KnownNoWrites）且无写事件应映射 WriteNone: %+v", res)
	}

	runner.Agents["default"] = &scopeBlockedTestAgent{} // 启动后/未证明零写
	res, err = runner.Run(context.Background(), spec, nil)
	if err != nil {
		t.Fatalf("AgentRunner.Run transport err: %v", err)
	}
	if res.ErrKind != agent.ErrScopeBlocked || res.WriteState != WriteUnknown {
		t.Fatalf("没有 KnownNoWrites 证明的 scope-blocked 必须保持 WriteUnknown: %+v", res)
	}

	runner.Agents["default"] = &scopeBlockedTestAgent{knownNoWrites: true, emitWrite: true}
	res, err = runner.Run(context.Background(), spec, nil)
	if err != nil {
		t.Fatalf("AgentRunner.Run transport err: %v", err)
	}
	if res.WriteState != WriteWritten {
		t.Fatalf("已观察到写工具事件时不得被 KnownNoWrites 覆盖成 WriteNone: %+v", res)
	}
}

func runPrestartDenialScenario(t *testing.T, knownNoWrites bool) (*Engine, *RunState, *Step, agent.Agent) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	workDir := t.TempDir()
	ag := &scopeBlockedTestAgent{knownNoWrites: knownNoWrites}
	runner := NewAgentRunner(map[string]agent.Agent{"default": ag})
	e, _, runID := startTestEngineWithDir(t, st, runner, workDir)
	runner.Gate = NewScopeAdmitGate(e.scopes)
	const stepID = "prestart-o1-step"
	if _, err := e.Submit(Command{
		ID: "prestart-o1-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: stepID, MemberID: "coder.c1",
			Cwd: workDir, Worktree: workDir, Owns: []string{"work/"}, Prompt: "prestart gate zero-write release test",
		}),
	}); err != nil {
		t.Fatalf("Submit step: %v", err)
	}
	waitCond(t, 10*time.Second, "启动前 gate 拒绝步骤归约为失败", func() bool {
		s := stepByID(e.Projection(), runID, stepID)
		return s.Status == StepFailed
	})
	runState := e.runs[runID]
	if runState == nil || runState.Steps[stepID] == nil {
		t.Fatalf("run state missing after step finished: %+v", runState)
	}
	return e, runState, runState.Steps[stepID], ag
}

// TestEnginePrestartGateDenialReleasesUnusedScope 回归 O-1：真实 Engine+ScopeManager+AgentRunner 下，
// 启动前 gate 拒绝（KnownNoWrites）→ finishStep 归约 WriteNone 并释放预留写键；随后同成员新 run 以新写域
// 请求 gate 必须被放行（不再被旧 reserved 墓碑阻断）。同场景若驱动未证明零写（启动后拒绝，WriteUnknown），
// 预留必须保守保留并继续阻断新 run——证明修复没有放宽启动后安全语义。
func TestEnginePrestartGateDenialReleasesUnusedScope(t *testing.T) {
	t.Run("prestart_known_zero_writes_releases_and_next_run_admitted", func(t *testing.T) {
		e, runState, step, _ := runPrestartDenialScenario(t, true)
		if step.WriteState != WriteNone {
			t.Fatalf("启动前准入门拒绝（KnownNoWrites）必须归约 WriteNone: %+v", step)
		}
		if !runState.NeedsHuman || !strings.Contains(step.Err, "scope gate denied") {
			t.Fatalf("拒绝仍须如实 needs-human 并保留原因: needsHuman=%v err=%q", runState.NeedsHuman, step.Err)
		}
		ts, ok, terr := e.scopes.Tombstone(scopeIntentID(step))
		if terr != nil || !ok || len(ts.WriteKeys) == 0 {
			t.Fatalf("预留墓碑应存在且有写键: ok=%v ts=%+v err=%v", ok, ts, terr)
		}
		if !allTombstoneKeysReleased(ts) {
			t.Fatalf("启动前零写入拒绝后未使用的写键必须全部释放（否则泄漏 reserved 墓碑）: %+v", ts)
		}
		repoIdentity := canonicalRepoIdentity(runState)
		nextIntent := "scope-next-run-prestart-o1"
		if _, rerr := e.scopes.Reserve(ScopeIntent{
			IntentID: nextIntent, Member: "coder.c1", RunID: "run-next-prestart-o1", RepoIdentity: repoIdentity, Revision: 1,
			WriteKeys: []agent.DomainKey{{Kind: "path", Identity: repoIdentity, Resource: "work/next.txt"}},
		}); rerr != nil {
			t.Fatalf("reserve next run scope: %v", rerr)
		}
		dec := NewScopeAdmitGate(e.scopes).AdmitAction(agent.GateRequest{
			IntentID: nextIntent, RunID: "run-next-prestart-o1", Member: "coder.c1", Kind: "model", Tool: "model",
			Plan: agent.ActionPlan{ID: "ap-next", MemberID: "coder.c1", Tool: "model",
				WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: repoIdentity, Resource: "work/next.txt"}}}},
			Cwd: step.Cwd, RepoIdentity: repoIdentity,
			Frozen: agent.GatePermission{Sandbox: agent.SandboxPolicy("workspace-write")},
		})
		if !dec.Allowed {
			t.Fatalf("旧预留写键释放后，同成员新 run 必须可被准入门放行: %+v", dec)
		}
	})

	t.Run("post_start_unknown_without_proof_keeps_reservation_blocking", func(t *testing.T) {
		e, runState, step, _ := runPrestartDenialScenario(t, false)
		if step.WriteState != WriteUnknown {
			t.Fatalf("无零写证明的 scope-blocked 必须保持 WriteUnknown: %+v", step)
		}
		ts, ok, terr := e.scopes.Tombstone(scopeIntentID(step))
		if terr != nil || !ok || len(ts.WriteKeys) == 0 {
			t.Fatalf("预留墓碑应存在且有写键: ok=%v ts=%+v err=%v", ok, ts, terr)
		}
		if allTombstoneKeysReleased(ts) {
			t.Fatalf("WriteUnknown 失败不得释放写域预留: %+v", ts)
		}
		repoIdentity := canonicalRepoIdentity(runState)
		nextIntent := "scope-next-run-poststart-o1"
		if _, rerr := e.scopes.Reserve(ScopeIntent{
			IntentID: nextIntent, Member: "coder.c1", RunID: "run-next-poststart-o1", RepoIdentity: repoIdentity, Revision: 1,
			WriteKeys: []agent.DomainKey{{Kind: "path", Identity: repoIdentity, Resource: "work/next.txt"}},
		}); rerr != nil {
			t.Fatalf("reserve next run scope: %v", rerr)
		}
		dec := NewScopeAdmitGate(e.scopes).AdmitAction(agent.GateRequest{
			IntentID: nextIntent, RunID: "run-next-poststart-o1", Member: "coder.c1", Kind: "model", Tool: "model",
			Plan: agent.ActionPlan{ID: "ap-next", MemberID: "coder.c1", Tool: "model",
				WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: repoIdentity, Resource: "work/next.txt"}}}},
			Cwd: step.Cwd, RepoIdentity: repoIdentity,
			Frozen: agent.GatePermission{Sandbox: agent.SandboxPolicy("workspace-write")},
		})
		if dec.Allowed || !strings.Contains(strings.Join(dec.Reasons, " | "), scopeIntentID(step)) {
			t.Fatalf("无零写证明的旧预留必须继续阻断并指明该预留: %+v old=%s", dec, scopeIntentID(step))
		}
	})
}
