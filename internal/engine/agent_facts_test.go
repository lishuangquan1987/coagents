package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// factsFakeAgent 实现 agent.Agent 与 agent.FactsAgent：Runner 必须优先调用 RunWithFacts。
type factsFakeAgent struct {
	mu        sync.Mutex
	runCalls  int
	withFacts int
	events    []agent.Event
	result    agent.Result
	runErr    error
	facts     agent.StopFacts
	run       func(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, agent.StopFacts, error)
}

func (a *factsFakeAgent) Name() string { return "facts-fake" }

func (a *factsFakeAgent) Run(context.Context, agent.Request, chan<- agent.Event) (agent.Result, error) {
	a.mu.Lock()
	a.runCalls++
	a.mu.Unlock()
	return agent.Result{}, errors.New("factsFakeAgent: 实现了 FactsAgent 时不得退化为 Run")
}

func (a *factsFakeAgent) RunWithFacts(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, agent.StopFacts, error) {
	a.mu.Lock()
	a.withFacts++
	run := a.run
	events := append([]agent.Event(nil), a.events...)
	res := a.result
	facts := a.facts
	runErr := a.runErr
	a.mu.Unlock()
	if run != nil {
		return run(ctx, req, ev)
	}
	for _, e := range events {
		ev <- e
	}
	return res, facts, runErr
}

func (a *factsFakeAgent) callCounts() (runCalls, withFacts int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.runCalls, a.withFacts
}

// lastFactsFakeAgent 只实现 agent.Agent + agent.LastStopFactsAgent（模拟 ACP 驱动形态）。
type lastFactsFakeAgent struct {
	mu        sync.Mutex
	runCalls  int
	lastCalls int
	facts     agent.StopFacts
	result    agent.Result
	runErr    error
	run       func(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error)
}

func (a *lastFactsFakeAgent) Name() string { return "last-facts-fake" }

func (a *lastFactsFakeAgent) Run(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	a.mu.Lock()
	a.runCalls++
	run := a.run
	res := a.result
	runErr := a.runErr
	a.mu.Unlock()
	if run != nil {
		return run(ctx, req, ev)
	}
	return res, runErr
}

func (a *lastFactsFakeAgent) LastStopFacts() agent.StopFacts {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastCalls++
	if a.runCalls == 0 {
		// 未发生 Run 时返回非零 facts 等于把上一轮结果带进新轮；夹具以此锁定「先 Run 后 LastStopFacts」。
		return agent.StopFacts{}
	}
	return a.facts
}

func (a *lastFactsFakeAgent) callCounts() (runCalls, lastCalls int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.runCalls, a.lastCalls
}

// plainFakeAgent 模拟未实现任何事实接口的普通 agent。
type plainFakeAgent struct {
	mu     sync.Mutex
	called int
	result agent.Result
	runErr error
	run    func(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error)
}

func (a *plainFakeAgent) Name() string { return "plain-fake" }

func (a *plainFakeAgent) Run(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	a.mu.Lock()
	a.called++
	run := a.run
	res := a.result
	runErr := a.runErr
	a.mu.Unlock()
	if run != nil {
		return run(ctx, req, ev)
	}
	return res, runErr
}

func (a *plainFakeAgent) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.called
}

// reviewOutboxAgent 通过真实 AgentRunner 运行：普通步骤只返回成功；review/repair 步骤
// （请求带 review schema）把 review.json 写到成员自己的 outbox，Final/ReviewRaw 均为空，
// 模拟真实 reviewer 只交付 outbox 文件的方式。
type reviewOutboxAgent struct {
	mu          sync.Mutex
	requests    []agent.Request
	reviewBytes []byte
}

func (a *reviewOutboxAgent) Name() string { return "review-outbox-fake" }

func (a *reviewOutboxAgent) Run(_ context.Context, req agent.Request, _ chan<- agent.Event) (agent.Result, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	reviewBytes := append([]byte(nil), a.reviewBytes...)
	a.mu.Unlock()
	if !strings.Contains(string(req.Schema), `"verdict"`) {
		return agent.Result{SessionID: req.SessionID, Final: "done"}, nil
	}
	dir := filepath.Join(req.Cwd, ".coagents", "outbox", req.MemberID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return agent.Result{Err: err}, nil
	}
	if err := os.WriteFile(filepath.Join(dir, "review.json"), reviewBytes, 0o600); err != nil {
		return agent.Result{Err: err}, nil
	}
	return agent.Result{SessionID: req.SessionID}, nil
}

func (a *reviewOutboxAgent) requestSnapshot() []agent.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agent.Request(nil), a.requests...)
}

func startFactsEngine(t *testing.T, workDir string, agents map[string]agent.Agent) (*Engine, *AgentRunner, string, string, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	runner := NewAgentRunner(agents)
	e, sid, runID := startTestEngineWithDir(t, st, runner, workDir)
	runner.Gate = NewScopeAdmitGate(e.scopes)
	return e, runner, sid, runID, st
}

func submitFactsStep(t *testing.T, e *Engine, runID, stepID, member string, owns []string) {
	t.Helper()
	res, err := e.Submit(Command{
		ID: "submit-" + stepID, RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: stepID, MemberID: agent.MemberID(member), Owns: owns, Prompt: "facts test step",
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("提交步骤 %s 失败: res=%+v err=%v", stepID, res, err)
	}
}

func waitStepStatus(t *testing.T, e *Engine, runID, stepID, want string) Step {
	t.Helper()
	waitCond(t, 30*time.Second, "步骤 "+stepID+" 进入 "+want, func() bool {
		return stepByID(e.Projection(), runID, stepID).Status == want
	})
	return stepByID(e.Projection(), runID, stepID)
}

func factsScopeTombstone(t *testing.T, e *Engine, runID, stepID string) (ScopeTombstone, bool) {
	t.Helper()
	step := e.Projection().Runs[runID].Steps[stepID]
	if step == nil {
		t.Fatalf("投影中找不到步骤 %s", stepID)
	}
	ts, ok, err := e.scopes.Tombstone(scopeIntentID(step))
	if err != nil {
		t.Fatalf("读取步骤 %s 的写域墓碑失败: %v", stepID, err)
	}
	return ts, ok
}

func factsStepCountByKind(p Projection, runID, kind string) int {
	n := 0
	for _, s := range p.Runs[runID].Steps {
		if s.Kind == kind {
			n++
		}
	}
	return n
}

func assertFactsEqual(t *testing.T, got *agent.StopFacts, want agent.StopFacts) {
	t.Helper()
	if got == nil {
		t.Fatalf("StopFacts 为 nil，期望 %+v", want)
	}
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("StopFacts 不一致:\n got=%+v\nwant=%+v", *got, want)
	}
}

// FactsAgent 直接实现 RunWithFacts：Runner 必须优先走 RunWithFacts，observed facts 完整进入
// StepResult.StopFacts；事件仍逐条原样转发；不伪造 Delivered/ReviewRaw，也不自行改 Requested。
func TestAgentRunnerFillsFactsFromFactsAgent(t *testing.T) {
	observed := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	facts := agent.StopFacts{
		ProcessTreeReaped: true,
		ClosedOutputs:     true,
		ToolEvidence:      []agent.Evidence{{Source: "fake-driver", TestID: "tools-quiesced", ObservedAt: observed}},
		EffectEvidence:    []agent.Evidence{{Source: "fake-driver", TestID: "effects-settled", ObservedAt: observed}},
		UnknownTools:      []string{"unobserved-tool"},
		UnknownEffects:    []string{"unobserved-effect"},
		UnknownScopes:     []string{"unobserved-scope"},
		ObservedAt:        observed,
	}
	events := []agent.Event{
		{Kind: agent.EventThinking, Seq: 1, Text: "先思考"},
		{Kind: agent.EventToolCall, Seq: 2, Tool: "fs/write_text_file", Text: "写 a.txt"},
		{Kind: agent.EventFinal, Seq: 3, Text: "流式最终文本"},
	}
	ag := &factsFakeAgent{
		result: agent.Result{SessionID: "driver-session", Final: "driver-final", ExitCode: 0},
		facts:  facts,
		events: events,
	}
	runner := NewAgentRunner(map[string]agent.Agent{"instance-1": ag})
	runner.Gate = allowAllGate
	cwd := t.TempDir()
	var (
		progress      []StepEvent
		writeObserved int
	)
	spec := StepSpec{
		ID: "s-facts", ScopeIntentID: "scope-intent-1", RunID: "run-facts", MemberID: "coder.c1",
		AgentID: "instance-1", Cwd: cwd, Worktree: cwd, Prompt: "p", Sandbox: "workspace-write", Approval: "never",
		ActionPlan: agent.ActionPlan{ID: "ap-1", MemberID: "coder.c1", WriteKeys: agent.DomainSet{Complete: true}},
	}
	res, err := runner.Run(context.Background(), spec, func(ev StepEvent) {
		switch ev.Kind {
		case EvProgress:
			progress = append(progress, ev)
		case EvWriteObserved:
			writeObserved++
		}
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	runCalls, withFacts := ag.callCounts()
	if runCalls != 0 || withFacts != 1 {
		t.Fatalf("实现了 FactsAgent 时必须只调用 RunWithFacts 一次: Run=%d RunWithFacts=%d", runCalls, withFacts)
	}
	if res.SessionID != "driver-session" || res.Final != "driver-final" || res.ExitCode != 0 || res.Cwd != cwd {
		t.Fatalf("既有结果字段映射错误: %+v", res)
	}
	assertFactsEqual(t, res.StopFacts, facts)
	if res.StopFacts.Requested {
		t.Fatal("Runner 不得自行把 Requested 置真")
	}
	if res.Delivered {
		t.Fatal("Runner 不得伪造 Delivered=true")
	}
	if res.ReviewRaw != nil {
		t.Fatalf("Runner 不得伪造 ReviewRaw: %s", res.ReviewRaw)
	}
	if res.WriteState != WriteWritten {
		t.Fatalf("写工具事件应沿用既有推断得到 written: %q", res.WriteState)
	}
	if writeObserved != 1 {
		t.Fatalf("写工具事件应产生一次 EvWriteObserved，实际 %d", writeObserved)
	}
	if len(progress) != len(events) {
		t.Fatalf("EvProgress 数量应与 agent 事件一一对应: got=%d want=%d", len(progress), len(events))
	}
	for i, ev := range progress {
		if ev.StepID != spec.ID || ev.RunID != spec.RunID || ev.MemberID != spec.MemberID {
			t.Fatalf("第 %d 条 EvProgress 的步骤归属错误: %+v", i, ev)
		}
		if string(ev.Data) != string(mustJSON(events[i])) {
			t.Fatalf("第 %d 条 EvProgress Data 未原样保留 agent.Event:\n got=%s\nwant=%s", i, ev.Data, mustJSON(events[i]))
		}
		var decoded agent.Event
		if err := json.Unmarshal(ev.Data, &decoded); err != nil {
			t.Fatalf("第 %d 条 EvProgress Data 不是合法 agent.Event: %v", i, err)
		}
		if decoded.Kind != events[i].Kind || decoded.Seq != events[i].Seq || decoded.Text != events[i].Text || decoded.Tool != events[i].Tool {
			t.Fatalf("第 %d 条 EvProgress 事件字段被改写: got=%+v want=%+v", i, decoded, events[i])
		}
	}
}

// EvStopFacts 注入的部分事实与终态事实合并后，各字段/Unknown 并集保留且 Requested 只随引擎取消意图。
func TestAgentRunnerFactsMergeWithEarlierEvStopFacts(t *testing.T) {
	workDir := t.TempDir()
	started := make(chan struct{})
	earlier := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	later := time.Now().UTC().Truncate(time.Second)
	ag := &factsFakeAgent{
		run: func(ctx context.Context, _ agent.Request, _ chan<- agent.Event) (agent.Result, agent.StopFacts, error) {
			close(started)
			<-ctx.Done()
			return agent.Result{Err: ctx.Err()}, agent.StopFacts{
				ClosedOutputs: true,
				UnknownTools:  []string{"terminal-unknown"},
				ObservedAt:    later,
			}, nil
		},
	}
	e, _, sid, runID, _ := startFactsEngine(t, workDir, map[string]agent.Agent{"dsh": ag})
	const stepID = "facts-merge-s1"
	submitFactsStep(t, e, runID, stepID, "coder.c1", []string{"internal/facts-merge"})
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("facts fake agent 未启动")
	}
	// 先注入部分 EvStopFacts：此时步骤仍在运行。
	if err := e.EmitStepEvent(StepEvent{
		RunID: runID, StepID: stepID, Kind: EvStopFacts,
		StopFacts: &agent.StopFacts{ProcessTreeReaped: true, UnknownTools: []string{"earlier-unknown"}, ObservedAt: earlier},
	}); err != nil {
		t.Fatalf("注入 EvStopFacts 失败: %v", err)
	}
	waitCond(t, 30*time.Second, "先注入的部分 StopFacts 已归约", func() bool {
		f := stepByID(e.Projection(), runID, stepID).StopFacts
		return f != nil && f.ProcessTreeReaped
	})
	if _, err := e.Cancel(runID, stepID, "facts-merge-cancel"); err != nil {
		t.Fatalf("取消步骤失败: %v", err)
	}
	waitStepStatus(t, e, runID, stepID, StepCancelled)

	step := stepByID(e.Projection(), runID, stepID)
	f := step.StopFacts
	if f == nil {
		t.Fatal("终态事实必须保留，不得为 nil")
	}
	if !f.Requested {
		t.Fatal("Step.StopFacts.Requested 必须随引擎取消意图为 true")
	}
	if !f.ProcessTreeReaped || !f.ClosedOutputs {
		t.Fatalf("先注入与终态事实的布尔并集应保留: %+v", f)
	}
	if len(f.UnknownTools) != 2 || !containsString(f.UnknownTools, "earlier-unknown") || !containsString(f.UnknownTools, "terminal-unknown") {
		t.Fatalf("两轮未知工具列表应合并保留: %v", f.UnknownTools)
	}
	if !f.ObservedAt.Equal(later) {
		t.Fatalf("ObservedAt 应采用较新的终态观测: got=%v want=%v", f.ObservedAt, later)
	}
	if f.ProvenStopped() {
		t.Fatal("仍带 UnknownTools 的合并事实不得当作已证明停止")
	}
	if binding := e.Projection().Sessions[sid].Bindings["coder.c1"]; !binding.Locked || binding.LockedStepID != stepID {
		t.Fatalf("未证实停止的成员锁应保留: %+v", binding)
	}
	if ts, ok := factsScopeTombstone(t, e, runID, stepID); !ok || allTombstoneKeysReleased(ts) || ts.Phase == ScopePhaseSettled {
		t.Fatalf("未证实停止的写域 tombstone 不得释放: ok=%v ts=%+v", ok, ts)
	}
}

// 只实现 LastStopFactsAgent 的 agent：先 Run 后 LastStopFacts，成功/取消/错误路径均正确采纳观测事实。
func TestAgentRunnerUsesLastStopFactsAfterRun(t *testing.T) {
	observed := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	observedFacts := agent.StopFacts{
		ProcessTreeReaped: true,
		ClosedOutputs:     true,
		ToolEvidence:      []agent.Evidence{{Source: "acp-fake", TestID: "tool", ObservedAt: observed}},
		EffectEvidence:    []agent.Evidence{{Source: "acp-fake", TestID: "effect", ObservedAt: observed}},
		UnknownTools:      []string{"unobserved-tool"},
		ObservedAt:        observed,
	}

	t.Run("observed facts", func(t *testing.T) {
		ag := &lastFactsFakeAgent{result: agent.Result{SessionID: "sid", Final: "ok"}, facts: observedFacts}
		runner := NewAgentRunner(map[string]agent.Agent{"instance-1": ag})
		runner.Gate = allowAllGate
		res, err := runner.Run(context.Background(), StepSpec{
			ID: "s-last", RunID: "run-last", MemberID: "coder.c1", AgentID: "instance-1",
			Cwd: t.TempDir(), Prompt: "p",
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ag.runCalls != 1 || ag.lastCalls != 1 {
			t.Fatalf("必须先 Run 后 LastStopFacts 各一次: run=%d last=%d", ag.runCalls, ag.lastCalls)
		}
		assertFactsEqual(t, res.StopFacts, observedFacts)
		if res.StopFacts.Requested {
			t.Fatal("Runner 不得自行把 Requested 置真")
		}
		if res.Delivered || res.ReviewRaw != nil {
			t.Fatalf("Runner 不得伪造 Delivered/ReviewRaw: %+v", res)
		}
	})

	t.Run("zero observed facts", func(t *testing.T) {
		ag := &lastFactsFakeAgent{result: agent.Result{SessionID: "sid", Final: "ok"}, facts: agent.NewStopFacts()}
		runner := NewAgentRunner(map[string]agent.Agent{"instance-1": ag})
		runner.Gate = allowAllGate
		res, err := runner.Run(context.Background(), StepSpec{
			ID: "s-last-zero", RunID: "run-last-zero", MemberID: "coder.c1", AgentID: "instance-1",
			Cwd: t.TempDir(), Prompt: "p",
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ag.lastCalls != 1 {
			t.Fatalf("Run 后必须尝试读取 LastStopFacts: last=%d", ag.lastCalls)
		}
		if res.StopFacts != nil {
			t.Fatalf("ObservedAt 零值的 facts 不得被采纳（NewStopFacts 不是已观测）: %+v", *res.StopFacts)
		}
	})

	t.Run("run error still adopts", func(t *testing.T) {
		runErr := errors.New("driver failed")
		ag := &lastFactsFakeAgent{
			result: agent.Result{SessionID: "sid", Err: runErr, ErrKind: agent.ErrSessionExpired},
			facts:  observedFacts,
		}
		runner := NewAgentRunner(map[string]agent.Agent{"instance-1": ag})
		runner.Gate = allowAllGate
		res, err := runner.Run(context.Background(), StepSpec{
			ID: "s-last-err", RunID: "run-last-err", MemberID: "coder.c1", AgentID: "instance-1",
			Cwd: t.TempDir(), Prompt: "p",
		}, nil)
		if err != nil {
			t.Fatalf("AgentRunner 应把驱动错误放进 Result.Err 而不是返回 error: %v", err)
		}
		if !errors.Is(res.Err, runErr) || res.ErrKind != agent.ErrSessionExpired {
			t.Fatalf("驱动的 Err/ErrKind 必须保留: err=%v kind=%q", res.Err, res.ErrKind)
		}
		assertFactsEqual(t, res.StopFacts, observedFacts)
	})

	t.Run("cancel adopts facts and keeps unknown write state", func(t *testing.T) {
		started := make(chan struct{})
		ag := &lastFactsFakeAgent{
			facts: observedFacts,
			run: func(ctx context.Context, _ agent.Request, _ chan<- agent.Event) (agent.Result, error) {
				close(started)
				<-ctx.Done()
				return agent.Result{Err: ctx.Err()}, nil
			},
		}
		runner := NewAgentRunner(map[string]agent.Agent{"instance-1": ag})
		runner.Gate = allowAllGate
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type outcome struct {
			res StepResult
			err error
		}
		ch := make(chan outcome, 1)
		go func() {
			res, err := runner.Run(ctx, StepSpec{
				ID: "s-last-cancel", RunID: "run-last-cancel", MemberID: "coder.c1", AgentID: "instance-1",
				Cwd: t.TempDir(), Prompt: "p",
			}, nil)
			ch <- outcome{res: res, err: err}
		}()
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("agent 未启动")
		}
		cancel()
		select {
		case o := <-ch:
			if o.err != nil {
				t.Fatalf("Run 返回 error: %v", o.err)
			}
			if o.res.WriteState != WriteUnknown {
				t.Fatalf("ctx 取消时 WriteState 必须保持 unknown: %q", o.res.WriteState)
			}
			if o.res.Err == nil {
				t.Fatal("ctx 取消错误应保留在 Result.Err")
			}
			assertFactsEqual(t, o.res.StopFacts, observedFacts)
			if ag.lastCalls != 1 {
				t.Fatalf("取消终态也必须读取一次 LastStopFacts: last=%d", ag.lastCalls)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("取消后 AgentRunner 未返回")
		}
	})
}

// FactsAgent 返回的 facts 即使带非空字段，只要 ObservedAt 为零值就不得被当作已观测采纳。
func TestAgentRunnerIgnoresFactsWithZeroObservedAt(t *testing.T) {
	ag := &factsFakeAgent{
		result: agent.Result{SessionID: "sid", Final: "ok"},
		facts: agent.StopFacts{
			ProcessTreeReaped: true, ClosedOutputs: true,
			UnknownTools: []string{"unobserved"},
		},
	}
	runner := NewAgentRunner(map[string]agent.Agent{"instance-1": ag})
	runner.Gate = allowAllGate
	res, err := runner.Run(context.Background(), StepSpec{
		ID: "s-zero", RunID: "run-zero", MemberID: "coder.c1", AgentID: "instance-1",
		Cwd: t.TempDir(), Prompt: "p",
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopFacts != nil {
		t.Fatalf("ObservedAt 零值的 facts 必须过滤为 nil: %+v", *res.StopFacts)
	}
}

// 未实现任何事实接口的 agent：StopFacts 必须为 nil，不新增「已停」假象。
func TestAgentRunnerWithoutFactsInterfaceLeavesStopFactsNil(t *testing.T) {
	ag := &plainFakeAgent{result: agent.Result{SessionID: "sid", Final: "ok", ExitCode: 0}}
	runner := NewAgentRunner(map[string]agent.Agent{"instance-1": ag})
	runner.Gate = allowAllGate
	res, err := runner.Run(context.Background(), StepSpec{
		ID: "s-no-facts", RunID: "run-no-facts", MemberID: "coder.c1", AgentID: "instance-1",
		Cwd: t.TempDir(), Prompt: "p",
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ag.callCount() != 1 {
		t.Fatalf("agent 应被调用 1 次，实际 %d", ag.callCount())
	}
	if res.StopFacts != nil {
		t.Fatalf("未提供事实时 StopFacts 必须为 nil: %+v", *res.StopFacts)
	}
	if res.Delivered || res.ReviewRaw != nil {
		t.Fatalf("不得伪造 Delivered/ReviewRaw: %+v", res)
	}
	if res.Final != "ok" || res.SessionID != "sid" || res.ExitCode != 0 {
		t.Fatalf("既有结果字段语义不得改变: %+v", res)
	}
}

// 未知 AgentID 即使 map 里只有一个非 default agent 也必须拒绝；拒绝发生在调用任何 agent 之前，
// 没有驱动被调用、确定零写入，因此 WriteState 应为 WriteNone（未用写域可释放）；default 回退和精确 AgentID 优先仍保留。
func TestAgentRunnerUnknownAgentIDDoesNotUseSingleAgent(t *testing.T) {
	t.Run("single non-default agent is not borrowed", func(t *testing.T) {
		ag := &plainFakeAgent{result: agent.Result{Final: "should-not-run"}}
		runner := NewAgentRunner(map[string]agent.Agent{"fake": ag})
		runner.Gate = allowAllGate
		res, err := runner.Run(context.Background(), StepSpec{
			ID: "s-unknown", RunID: "run-unknown", MemberID: "coder.c1", AgentID: "other",
			Cwd: t.TempDir(), Prompt: "p",
		}, nil)
		if err == nil {
			t.Fatal("未知 AgentID 必须报错，不得借用唯一的非 default agent")
		}
		if !strings.Contains(err.Error(), "agentID") || !strings.Contains(err.Error(), "other") {
			t.Fatalf("错误必须指出缺失的 AgentID: %v", err)
		}
		if res.WriteState != WriteNone {
			t.Fatalf("未调用任何 agent 的拒绝必须为 WriteNone（确定零写入、可释放未用写域）: %q", res.WriteState)
		}
		if res.StopFacts != nil {
			t.Fatalf("未知 AgentID 不得产生 StopFacts: %+v", *res.StopFacts)
		}
		if ag.callCount() != 0 {
			t.Fatalf("未知 AgentID 不得调用任何 agent，实际 fake 被调用 %d 次", ag.callCount())
		}
	})

	t.Run("default still falls back", func(t *testing.T) {
		ag := &plainFakeAgent{result: agent.Result{SessionID: "default-session", Final: "ok"}}
		runner := NewAgentRunner(map[string]agent.Agent{"default": ag})
		runner.Gate = allowAllGate
		res, err := runner.Run(context.Background(), StepSpec{
			ID: "s-default", RunID: "run-default", MemberID: "coder.c1", AgentID: "anything",
			Cwd: t.TempDir(), Prompt: "p",
		}, nil)
		if err != nil {
			t.Fatalf("显式 default 回退仍应可用: %v", err)
		}
		if ag.callCount() != 1 || res.Final != "ok" || res.SessionID != "default-session" {
			t.Fatalf("default 回退未生效: calls=%d res=%+v", ag.callCount(), res)
		}
	})

	t.Run("exact id wins over default", func(t *testing.T) {
		exact := &plainFakeAgent{result: agent.Result{Final: "exact"}}
		def := &plainFakeAgent{result: agent.Result{Final: "default"}}
		runner := NewAgentRunner(map[string]agent.Agent{"default": def, "fake": exact})
		runner.Gate = allowAllGate
		res, err := runner.Run(context.Background(), StepSpec{
			ID: "s-exact", RunID: "run-exact", MemberID: "coder.c1", AgentID: "fake",
			Cwd: t.TempDir(), Prompt: "p",
		}, nil)
		if err != nil {
			t.Fatalf("精确 AgentID 解析失败: %v", err)
		}
		if res.Final != "exact" || exact.callCount() != 1 || def.callCount() != 0 {
			t.Fatalf("精确 AgentID 必须优先于 default: res=%+v exact=%d default=%d", res, exact.callCount(), def.callCount())
		}
	})
}

// 真实 Engine 路径：FactsAgent 在取消后返回的 observed（但未证明停止的）facts 进入 Step.StopFacts，
// 但不足以解锁成员/释放写域，事件与 feed 照常落盘。
func TestAgentRunnerFactsReachFinishStepAndKeepUnprovenLock(t *testing.T) {
	workDir := t.TempDir()
	started := make(chan struct{})
	observed := time.Now().UTC().Truncate(time.Second)
	ag := &factsFakeAgent{
		run: func(ctx context.Context, _ agent.Request, _ chan<- agent.Event) (agent.Result, agent.StopFacts, error) {
			close(started)
			<-ctx.Done()
			return agent.Result{Err: ctx.Err()}, agent.StopFacts{
				ProcessTreeReaped: true,
				UnknownTools:      []string{"unobserved"},
				UnknownEffects:    []string{"unobserved"},
				UnknownScopes:     []string{"unobserved"},
				ObservedAt:        observed,
			}, nil
		},
	}
	e, _, sid, runID, st := startFactsEngine(t, workDir, map[string]agent.Agent{"dsh": ag})
	const stepID = "facts-cancel-unproven"
	submitFactsStep(t, e, runID, stepID, "coder.c1", []string{"internal/facts-cancel-unproven"})
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("facts fake agent 未启动")
	}
	if _, err := e.Cancel(runID, stepID, "facts-cancel-unproven-cancel"); err != nil {
		t.Fatalf("取消步骤失败: %v", err)
	}
	waitStepStatus(t, e, runID, stepID, StepCancelled)

	p := e.Projection()
	step := stepByID(p, runID, stepID)
	if step.CancelRequested != true {
		t.Fatal("取消的步骤必须保留 CancelRequested=true")
	}
	if step.WriteState != WriteUnknown {
		t.Fatalf("ctx 取消时 WriteState 必须保持 unknown: %q", step.WriteState)
	}
	f := step.StopFacts
	if f == nil {
		t.Fatal("FactsAgent 返回的 observed facts 必须进入 Step.StopFacts")
	}
	if !f.ObservedAt.Equal(observed) || !f.ProcessTreeReaped || f.ClosedOutputs || f.DeliveryReceipt {
		t.Fatalf("StopFacts 字段未如实保留: %+v", f)
	}
	if !f.Requested {
		t.Fatal("Step.StopFacts.Requested 必须由引擎取消意图置真")
	}
	if len(f.UnknownTools) != 1 || f.UnknownTools[0] != "unobserved" {
		t.Fatalf("UnknownTools 必须保留: %v", f.UnknownTools)
	}
	if f.ProvenStopped() {
		t.Fatal("含 Unknown 的 facts 不得当作已证明停止")
	}
	if step.Delivered {
		t.Fatal("AgentRunner/终态不得伪造 Delivered=true")
	}
	binding := p.Sessions[sid].Bindings["coder.c1"]
	if !binding.Locked || binding.LockedStepID != stepID {
		t.Fatalf("停止未证实时成员锁必须保留并归属本步骤: %+v", binding)
	}
	if ts, ok := factsScopeTombstone(t, e, runID, stepID); !ok || allTombstoneKeysReleased(ts) || ts.Phase == ScopePhaseSettled {
		t.Fatalf("停止未证实时写域 tombstone 不得释放: ok=%v ts=%+v", ok, ts)
	}
	msgs := readFeedProduction(t, st, runID)
	cancelMsg := feedMessageByID(t, msgs, "feed-system-step-cancelled-"+stepID)
	if !strings.Contains(cancelMsg.Body, "未证实工具/副作用已停止") {
		t.Fatalf("取消 feed 必须如实说明未证实停止: %s", cancelMsg.Body)
	}
	events, err := st.ReadEvents(runID)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	sawCancelled := false
	for _, rec := range events.Records {
		if rec.Kind == "step.cancelled" && rec.StepID == stepID {
			sawCancelled = true
		}
	}
	if !sawCancelled {
		t.Fatal("events.jsonl 缺少本步骤的 step.cancelled 事件")
	}
}

// 真实 Engine 路径：完整 ProvenStopped 的终态 facts 在取消后释放写域并保持成员未锁。
func TestAgentRunnerProvenStopFactsUnlockAndReleaseScope(t *testing.T) {
	workDir := t.TempDir()
	started := make(chan struct{})
	observed := time.Now().UTC().Truncate(time.Second)
	proven := agent.StopFacts{
		DeliveryReceipt:   true,
		ProcessTreeReaped: true,
		ClosedOutputs:     true,
		ToolEvidence:      []agent.Evidence{{Source: "fake-driver", TestID: "tools-quiesced", ObservedAt: observed}},
		EffectEvidence:    []agent.Evidence{{Source: "fake-driver", TestID: "effects-settled", ObservedAt: observed}},
		ObservedAt:        observed,
	}
	ag := &factsFakeAgent{
		run: func(ctx context.Context, _ agent.Request, _ chan<- agent.Event) (agent.Result, agent.StopFacts, error) {
			close(started)
			<-ctx.Done()
			return agent.Result{Err: ctx.Err()}, proven, nil
		},
	}
	e, _, sid, runID, _ := startFactsEngine(t, workDir, map[string]agent.Agent{"dsh": ag})
	const stepID = "facts-proven-s1"
	submitFactsStep(t, e, runID, stepID, "coder.c1", []string{"internal/facts-proven"})
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("facts fake agent 未启动")
	}
	if _, err := e.Cancel(runID, stepID, "facts-proven-cancel"); err != nil {
		t.Fatalf("取消步骤失败: %v", err)
	}
	waitStepStatus(t, e, runID, stepID, StepCancelled)

	step := stepByID(e.Projection(), runID, stepID)
	if step.StopFacts == nil || !step.StopFacts.ProvenStopped() || !step.StopFacts.Requested {
		t.Fatalf("完整终态 facts 应被采纳且 Requested 由引擎置真: %+v", step.StopFacts)
	}
	if step.Delivered {
		t.Fatal("Delivered 不由 Runner 伪造")
	}
	if binding := e.Projection().Sessions[sid].Bindings["coder.c1"]; binding.Locked {
		t.Fatalf("ProvenStopped 后成员不得保持未证实停止锁: %+v", binding)
	}
	ts, ok := factsScopeTombstone(t, e, runID, stepID)
	if !ok {
		t.Fatal("步骤的写域墓碑不应消失")
	}
	if !allTombstoneKeysReleased(ts) {
		t.Fatalf("ProvenStopped 后写域写键应全部释放: %+v", ts)
	}
	msgs := readFeedProduction(t, e.Store(), runID)
	cancelMsg := feedMessageByID(t, msgs, "feed-system-step-cancelled-"+stepID)
	if !strings.Contains(cancelMsg.Body, "停止证明完整") {
		t.Fatalf("取消 feed 应说明停止证明完整: %s", cancelMsg.Body)
	}
}

// 真实 Engine 路径：成功终态也如实留存 observed facts（Requested 仍为 false），不据此冒充已停或解锁。
func TestAgentRunnerFactsPersistOnSuccess(t *testing.T) {
	workDir := t.TempDir()
	observed := time.Now().UTC().Truncate(time.Second)
	facts := agent.StopFacts{
		ProcessTreeReaped: true,
		UnknownTools:      []string{"unobserved"},
		ObservedAt:        observed,
	}
	ag := &factsFakeAgent{
		result: agent.Result{SessionID: "facts-success-session", Final: "done"},
		facts:  facts,
	}
	e, _, sid, runID, _ := startFactsEngine(t, workDir, map[string]agent.Agent{"dsh": ag})
	const stepID = "facts-success-s1"
	submitFactsStep(t, e, runID, stepID, "coder.c1", []string{"internal/facts-success"})
	waitStepStatus(t, e, runID, stepID, StepDone)

	step := stepByID(e.Projection(), runID, stepID)
	if step.Final != "done" || step.Err != "" {
		t.Fatalf("成功终态字段应保持: %+v", step)
	}
	if step.StopFacts == nil {
		t.Fatal("成功终态的 observed facts 必须留存")
	}
	if !reflect.DeepEqual(*step.StopFacts, facts) {
		t.Fatalf("成功终态 StopFacts 应与驱动报告一致（Requested 保持 false）: got=%+v want=%+v", *step.StopFacts, facts)
	}
	if step.StopFacts.Requested || step.StopFacts.ProvenStopped() {
		t.Fatal("非取消成功路径不得把 facts 当作已请求/已证明停止")
	}
	if step.Delivered {
		t.Fatal("AgentRunner 不得伪造 Delivered=true")
	}
	if step.WriteState != WriteUnknown {
		t.Fatalf("无写工具事件时 WriteState 应保持 unknown: %q", step.WriteState)
	}
	if binding := e.Projection().Sessions[sid].Bindings["coder.c1"]; binding.Locked {
		t.Fatalf("成功步骤不应锁成员: %+v", binding)
	}
	if ts, ok := factsScopeTombstone(t, e, runID, stepID); !ok || allTombstoneKeysReleased(ts) {
		t.Fatalf("成功写步骤的写域预留不得被未请求的 facts 释放: ok=%v ts=%+v", ok, ts)
	}
}

// 真实 Engine 路径：完全没有 facts 的 agent 在取消后 Step.StopFacts 保持 nil，且成员锁与写域仍保留。
func TestAgentRunnerWithoutFactsKeepsLockAfterCancel(t *testing.T) {
	workDir := t.TempDir()
	started := make(chan struct{})
	ag := &plainFakeAgent{
		run: func(ctx context.Context, _ agent.Request, _ chan<- agent.Event) (agent.Result, error) {
			close(started)
			<-ctx.Done()
			return agent.Result{Err: ctx.Err()}, nil
		},
	}
	e, _, sid, runID, st := startFactsEngine(t, workDir, map[string]agent.Agent{"dsh": ag})
	const stepID = "facts-none-cancel"
	submitFactsStep(t, e, runID, stepID, "coder.c1", []string{"internal/facts-none-cancel"})
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("plain agent 未启动")
	}
	if _, err := e.Cancel(runID, stepID, "facts-none-cancel-id"); err != nil {
		t.Fatalf("取消步骤失败: %v", err)
	}
	waitStepStatus(t, e, runID, stepID, StepCancelled)

	step := stepByID(e.Projection(), runID, stepID)
	if step.StopFacts != nil {
		t.Fatalf("未提供 facts 时 Step.StopFacts 必须为 nil，不得伪造已停: %+v", *step.StopFacts)
	}
	if binding := e.Projection().Sessions[sid].Bindings["coder.c1"]; !binding.Locked || binding.LockedStepID != stepID {
		t.Fatalf("无 facts 的取消必须保持未证实停止锁: %+v", binding)
	}
	if ts, ok := factsScopeTombstone(t, e, runID, stepID); !ok || allTombstoneKeysReleased(ts) || ts.Phase == ScopePhaseSettled {
		t.Fatalf("无 facts 时写域 tombstone 不得被释放: ok=%v ts=%+v", ok, ts)
	}
	msgs := readFeedProduction(t, st, runID)
	cancelMsg := feedMessageByID(t, msgs, "feed-system-step-cancelled-"+stepID)
	if !strings.Contains(cancelMsg.Body, "未证实工具/副作用已停止") {
		t.Fatalf("取消 feed 必须如实说明未证实停止: %s", cancelMsg.Body)
	}
}

// 真实 Engine 路径：review 步骤不提供 ReviewRaw/Final，只把合法 review.json 写进 outbox，
// finishStep 必须先读 outbox（经 schema 校验）交给 applyReview，最终正常通过。
func TestReviewStepConsumesOutboxReviewJSON(t *testing.T) {
	workDir := t.TempDir()
	validReview := passReviewJSON()
	fake := &reviewOutboxAgent{reviewBytes: validReview}
	e, _, _, runID, st := startFactsEngine(t, workDir, map[string]agent.Agent{"dsh": fake})
	if _, err := e.Submit(Command{
		ID: "review-outbox-pkgs", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID,
			Packages: []agent.WorkPackage{{
				ID: "WP-1", Goal: "review outbox", Owns: []string{"internal/review-outbox"},
				ACs: []string{"AC-1"}, Assignee: "coder.c1",
			}},
		}),
	}); err != nil {
		t.Fatalf("提交工作包失败: %v", err)
	}
	waitCond(t, 30*time.Second, "初始写者完成、包进入 awaiting-review", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP-1").Status == PkgAwaitingReview
	})
	res, err := e.Submit(Command{
		ID: "review-outbox-step", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "review-outbox-s1", MemberID: "reviewer.main", WorkPackageID: "WP-1",
			Kind: StepKindReview, Prompt: "审阅 WP-1 并写出 review.json",
			ActionPlan: agent.ActionPlan{ID: "ap-review-outbox", MemberID: "reviewer.main", WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "test-readonly-review"}},
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("提交 review 步骤失败: res=%+v err=%v", res, err)
	}
	waitCond(t, 30*time.Second, "review 步骤消费 outbox review.json 并通过", func() bool {
		pkg := pkgFromProj(e.Projection(), runID, "WP-1")
		return stepByID(e.Projection(), runID, "review-outbox-s1").Status == StepDone &&
			pkg.Status == PkgPassed && pkg.ReviewPassed
	})

	step := stepByID(e.Projection(), runID, "review-outbox-s1")
	if step.Final != "" || step.Err != "" {
		t.Fatalf("本用例中 reviewer 的 Final/Err 为空，通过必须来自 outbox: final=%q err=%q", step.Final, step.Err)
	}
	if len(step.Artifacts) != 1 || step.Artifacts[0].Name != "review.json" {
		t.Fatalf("应仅收集 outbox review.json: %+v", step.Artifacts)
	}
	artifact := step.Artifacts[0]
	gotRaw, rerr := os.ReadFile(artifact.Path)
	if rerr != nil || !reflect.DeepEqual(gotRaw, []byte(validReview)) {
		t.Fatalf("权威 handoff 中收集的 review.json 内容不符: err=%v got=%q", rerr, gotRaw)
	}
	wantPath := filepath.Join(st.RunDir(runID), "handoff", "members", "reviewer.main", "review.json")
	if filepath.Clean(artifact.Path) != filepath.Clean(wantPath) {
		t.Fatalf("Artifact.Path 应为权威目录: got=%s want=%s", artifact.Path, wantPath)
	}
	if artifact.SHA256 != store.DigestBytes(validReview) {
		t.Fatalf("ArtifactRecord SHA256 不符: %s", artifact.SHA256)
	}
	pkg := pkgFromProj(e.Projection(), runID, "WP-1")
	if pkg.Status != PkgPassed || !pkg.ReviewPassed || pkg.ReviewMember != "reviewer.main" {
		t.Fatalf("Review 结论应经 applyReview 生效: %+v", pkg)
	}
	if pkg.SchemaRepairUsed || pkg.ReworkRounds != 0 {
		t.Fatalf("合法 outbox review 不应触发 schema repair/打回: %+v", pkg)
	}
	if n := factsStepCountByKind(e.Projection(), runID, StepKindRepair); n != 0 {
		t.Fatalf("合法 outbox review 不应派生 repair 步骤: %d", n)
	}
	reqs := fake.requestSnapshot()
	if len(reqs) != 2 {
		t.Fatalf("应恰好调用 agent 2 次（初始写者 + reviewer），实际 %d", len(reqs))
	}
	if reqs[1].MemberID != "reviewer.main" || !strings.Contains(string(reqs[1].Schema), `"verdict"`) {
		t.Fatalf("第二次调用应为带 review schema 的 reviewer 请求: %+v", reqs[1])
	}
	if filepath.Clean(reqs[1].Cwd) != filepath.Clean(workDir) {
		t.Fatalf("reviewer 请求的 Cwd 应为会话工作目录: got=%s want=%s", reqs[1].Cwd, workDir)
	}
}

// outbox 里 schema 非法的 review.json 在 collectStepOutbox 就被拒绝：走 outbox.rejected/needs-human，
// 不进入 applyReview 的一次 schema repair，也不消耗打回轮。
func TestReviewStepInvalidOutboxRejectedWithoutSchemaRepair(t *testing.T) {
	workDir := t.TempDir()
	fake := &reviewOutboxAgent{reviewBytes: []byte(`{"verdict":"maybe"}`)}
	e, _, _, runID, st := startFactsEngine(t, workDir, map[string]agent.Agent{"dsh": fake})
	if _, err := e.Submit(Command{
		ID: "review-invalid-pkgs", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID,
			Packages: []agent.WorkPackage{{
				ID: "WP-1", Goal: "invalid outbox review", Owns: []string{"internal/review-invalid"},
				ACs: []string{"AC-1"}, Assignee: "coder.c1",
			}},
		}),
	}); err != nil {
		t.Fatalf("提交工作包失败: %v", err)
	}
	waitCond(t, 30*time.Second, "初始写者完成、包进入 awaiting-review", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP-1").Status == PkgAwaitingReview
	})
	res, err := e.Submit(Command{
		ID: "review-invalid-step", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "review-invalid-s1", MemberID: "reviewer.main", WorkPackageID: "WP-1",
			Kind: StepKindReview, Prompt: "审阅 WP-1 并写出 review.json",
			ActionPlan: agent.ActionPlan{ID: "ap-review-invalid", MemberID: "reviewer.main", WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "test-readonly-review"}},
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("提交 review 步骤失败: res=%+v err=%v", res, err)
	}
	waitCond(t, 30*time.Second, "非法 outbox review 被拒绝并交人", func() bool {
		pkg := pkgFromProj(e.Projection(), runID, "WP-1")
		return stepByID(e.Projection(), runID, "review-invalid-s1").Status == StepNeedsHuman &&
			pkg.Status == PkgNeedsHuman
	})

	step := stepByID(e.Projection(), runID, "review-invalid-s1")
	if !strings.Contains(step.Err, "review.json") || !strings.Contains(step.Err, "schema") {
		t.Fatalf("拒绝必须带 review.json schema 诊断: err=%q final=%q", step.Err, step.Final)
	}
	pkg := pkgFromProj(e.Projection(), runID, "WP-1")
	if pkg.SchemaRepairUsed {
		t.Fatal("非法 outbox 不得被当成已进入 schema repair 的既有语义")
	}
	if pkg.ReworkRounds != 0 {
		t.Fatalf("非法 outbox 不得消耗打回轮: %d", pkg.ReworkRounds)
	}
	if !strings.Contains(pkg.Reason, "outbox") {
		t.Fatalf("包原因应指出 outbox 校验失败: %q", pkg.Reason)
	}
	if !e.Projection().Runs[runID].NeedsHuman {
		t.Fatal("非法 outbox 后 run 应进入 needs-human")
	}
	if n := factsStepCountByKind(e.Projection(), runID, StepKindRepair); n != 0 {
		t.Fatalf("非法 outbox 不应派生 repair 步骤（不是一次纠错）: %d", n)
	}
	events, err := st.ReadEvents(runID)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	sawRejected := false
	for _, rec := range events.Records {
		if rec.Kind == "outbox.rejected" && rec.StepID == "review-invalid-s1" {
			sawRejected = true
		}
	}
	if !sawRejected {
		t.Fatal("events.jsonl 缺少 outbox.rejected 审计")
	}
	authority := filepath.Join(st.RunDir(runID), "handoff", "members", "reviewer.main", "review.json")
	if _, serr := os.Stat(authority); !os.IsNotExist(serr) {
		t.Fatalf("非法 outbox review 不得复制进权威目录: %v", serr)
	}
}

// repair 步骤（由非法 review 触发的一次同 session 协议纠错）同样能从 outbox 消费合法 review.json；
// 成功通过且不消耗打回轮/不重复派纠错。
func TestReviewRepairStepConsumesOutboxReviewJSON(t *testing.T) {
	workDir := t.TempDir()
	validReview := passReviewJSON()
	fake := &reviewOutboxAgent{reviewBytes: validReview}
	e, _, _, runID, _ := startFactsEngine(t, workDir, map[string]agent.Agent{"dsh": fake})
	if _, err := e.Submit(Command{
		ID: "repair-outbox-pkgs", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID,
			Packages: []agent.WorkPackage{{
				ID: "WP-1", Goal: "repair outbox", Owns: []string{"internal/repair-outbox"},
				ACs: []string{"AC-1"}, Assignee: "coder.c1",
			}},
		}),
	}); err != nil {
		t.Fatalf("提交工作包失败: %v", err)
	}
	waitCond(t, 30*time.Second, "初始写者完成、包进入 awaiting-review", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP-1").Status == PkgAwaitingReview
	})
	codeVersionBefore := pkgFromProj(e.Projection(), runID, "WP-1").CodeVersion
	res, err := e.Submit(Command{
		ID: "repair-outbox-invalid-review", RunID: runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{
			RunID: runID, PackageID: "WP-1", ReviewerMember: "reviewer.main",
			ReviewRaw: json.RawMessage(`{"verdict":"maybe"}`),
		}),
	})
	if err != nil || !res.Accepted || res.StepID == "" {
		t.Fatalf("非法 review 应触发一次协议纠错步骤: res=%+v err=%v", res, err)
	}
	repairStepID := res.StepID
	if !strings.HasPrefix(repairStepID, "repair-review-WP-1-") {
		t.Fatalf("返回的 StepID 应是修复步骤: %q", repairStepID)
	}
	waitCond(t, 30*time.Second, "repair 步骤消费 outbox review.json 后通过", func() bool {
		pkg := pkgFromProj(e.Projection(), runID, "WP-1")
		return stepByID(e.Projection(), runID, repairStepID).Status == StepDone &&
			pkg.Status == PkgPassed && pkg.ReviewPassed
	})

	step := stepByID(e.Projection(), runID, repairStepID)
	if step.Kind != StepKindRepair {
		t.Fatalf("步骤类型应为 repair: %q", step.Kind)
	}
	if step.Final != "" || step.Err != "" {
		t.Fatalf("本用例中 repair 的 Final/Err 为空，通过必须来自 outbox: final=%q err=%q", step.Final, step.Err)
	}
	artifactFound := false
	for _, a := range step.Artifacts {
		if a.Name != "review.json" {
			continue
		}
		artifactFound = true
		gotRaw, rerr := os.ReadFile(a.Path)
		if rerr != nil || !reflect.DeepEqual(gotRaw, []byte(validReview)) {
			t.Fatalf("repair 收集的 review.json 内容不符: err=%v got=%q", rerr, gotRaw)
		}
	}
	if !artifactFound {
		t.Fatalf("repair 步骤应收集到 outbox review.json: %+v", step.Artifacts)
	}
	pkg := pkgFromProj(e.Projection(), runID, "WP-1")
	if !pkg.SchemaRepairUsed {
		t.Fatal("首次 schema 失败应留下一次纠错已使用的标记")
	}
	if pkg.ReworkRounds != 0 || pkg.CodeVersion != codeVersionBefore {
		t.Fatalf("协议纠错通过不得消耗打回轮/计新代码版本: rounds=%d codeVer=%d (was %d)", pkg.ReworkRounds, pkg.CodeVersion, codeVersionBefore)
	}
	if n := factsStepCountByKind(e.Projection(), runID, StepKindRepair); n != 1 {
		t.Fatalf("应恰好一次 repair 步骤，不得再派生: %d", n)
	}
	reqs := fake.requestSnapshot()
	if len(reqs) != 2 {
		t.Fatalf("应恰好调用 agent 2 次（初始写者 + repair），实际 %d", len(reqs))
	}
	repairReq := reqs[1]
	if repairReq.MemberID != "reviewer.main" || repairReq.SessionID != "backend-reviewer-main" {
		t.Fatalf("repair 必须在原 reviewer 同 session 重发: %+v", repairReq)
	}
	if !strings.Contains(string(repairReq.Schema), `"verdict"`) {
		t.Fatalf("repair 请求应携带 review schema: %s", repairReq.Schema)
	}
}

// repair 的 outbox review.json 若 schema 非法：仍在 collectStepOutbox 被拒绝并交人，
// 不进入二次 schema repair（SchemaRepairUsed 已为 true 也不额外派生）。
func TestReviewRepairStepInvalidOutboxRejectedWithoutSecondRepair(t *testing.T) {
	workDir := t.TempDir()
	fake := &reviewOutboxAgent{reviewBytes: []byte(`{"still":"broken"}`)}
	e, _, _, runID, st := startFactsEngine(t, workDir, map[string]agent.Agent{"dsh": fake})
	if _, err := e.Submit(Command{
		ID: "repair-invalid-pkgs", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID,
			Packages: []agent.WorkPackage{{
				ID: "WP-1", Goal: "repair invalid outbox", Owns: []string{"internal/repair-invalid"},
				ACs: []string{"AC-1"}, Assignee: "coder.c1",
			}},
		}),
	}); err != nil {
		t.Fatalf("提交工作包失败: %v", err)
	}
	waitCond(t, 30*time.Second, "初始写者完成、包进入 awaiting-review", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP-1").Status == PkgAwaitingReview
	})
	res, err := e.Submit(Command{
		ID: "repair-invalid-review", RunID: runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{
			RunID: runID, PackageID: "WP-1", ReviewerMember: "reviewer.main",
			ReviewRaw: json.RawMessage(`{"verdict":"maybe"}`),
		}),
	})
	if err != nil || !res.Accepted || res.StepID == "" {
		t.Fatalf("非法 review 应触发一次协议纠错步骤: res=%+v err=%v", res, err)
	}
	repairStepID := res.StepID
	waitCond(t, 30*time.Second, "repair 的非法 outbox 被拒绝并交人", func() bool {
		pkg := pkgFromProj(e.Projection(), runID, "WP-1")
		return stepByID(e.Projection(), runID, repairStepID).Status == StepNeedsHuman &&
			pkg.Status == PkgNeedsHuman
	})

	step := stepByID(e.Projection(), runID, repairStepID)
	if !strings.Contains(step.Err, "review.json") || !strings.Contains(step.Err, "schema") {
		t.Fatalf("拒绝必须带 review.json schema 诊断: err=%q final=%q", step.Err, step.Final)
	}
	pkg := pkgFromProj(e.Projection(), runID, "WP-1")
	if !pkg.SchemaRepairUsed {
		t.Fatal("此前首次 schema 失败应已使用一次纠错")
	}
	if pkg.ReworkRounds != 0 {
		t.Fatalf("非法 repair outbox 不得消耗打回轮: %d", pkg.ReworkRounds)
	}
	if n := factsStepCountByKind(e.Projection(), runID, StepKindRepair); n != 1 {
		t.Fatalf("非法 outbox 不得导致第二次 schema repair: %d", n)
	}
	events, err := st.ReadEvents(runID)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	sawRejected := false
	for _, rec := range events.Records {
		if rec.Kind == "outbox.rejected" && rec.StepID == repairStepID {
			sawRejected = true
		}
	}
	if !sawRejected {
		t.Fatal("events.jsonl 缺少 repair 的 outbox.rejected 审计")
	}
	authority := filepath.Join(st.RunDir(runID), "handoff", "members", "reviewer.main", "review.json")
	if _, serr := os.Stat(authority); !os.IsNotExist(serr) {
		t.Fatalf("非法 repair outbox review 不得复制进权威目录: %v", serr)
	}
}
