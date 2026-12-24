package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// progressFakeAgent 是真实 AgentRunner 背后的脚本 agent：按顺序发出真实驱动形状的 agent.Event 后返回。
type progressFakeAgent struct {
	mu     sync.Mutex
	calls  int
	reqs   []agent.Request
	events []agent.Event
	result agent.Result
}

func (a *progressFakeAgent) Name() string { return "progress-fake" }

func (a *progressFakeAgent) Run(_ context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	a.mu.Lock()
	a.calls++
	a.reqs = append(a.reqs, req)
	events := append([]agent.Event(nil), a.events...)
	res := a.result
	a.mu.Unlock()
	for _, e := range events {
		ev <- e
	}
	return res, nil
}

func (a *progressFakeAgent) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func progressTestEvents() []agent.Event {
	return []agent.Event{
		{Kind: agent.EventThinking, Seq: 1, Text: "先思考：需要修改 a.txt\n第二行"},
		{Kind: agent.EventText, Seq: 2, Text: "开始输出文本", Truncated: true},
		{Kind: agent.EventToolCall, Seq: 3, Tool: "fs/write_text_file", Text: "写 a.txt", Data: json.RawMessage(`{"path":"a.txt"}`)},
		{Kind: agent.EventToolResult, Seq: 4, Tool: "fs/write_text_file", Text: "ok", Data: json.RawMessage(`{"output":"written"}`)},
		{Kind: agent.EventPlan, Seq: 5, Text: "1. 写文件\n2. 测试"},
		{Kind: agent.EventStatus, Seq: 6, Text: "working"},
		{Kind: agent.EventSession, Seq: 7, Data: json.RawMessage(`{"sessionId":"sess-progress"}`)},
		{Kind: agent.EventError, Seq: 8, Text: "Authorization: Bearer sk-progress-secret-123 token=supersecrettoken"},
		{Kind: agent.EventKind("stderr"), Seq: 9, Text: "diagnostic only: retry 1"},
		{Kind: agent.EventKind("command"), Seq: 10, Tool: "bash", Text: "go test ./..."},
		{Kind: agent.EventKind("exit"), Seq: 11, Text: "exit 2", Data: json.RawMessage(`{"exit_code":2}`)},
		{Kind: agent.EventFinal, Seq: 12, Text: "最终结果"},
	}
}

// TestEngineProgressEventsPersistAndDetailFilters 走真实 Engine + AgentRunner + fake agent：
// EvProgress 落 events.jsonl，DetailReader.Detail 可按 all/tool/text/error 读写并区分 stderr 诊断，
// 成员隔离、重开可读且零模型调用；进程事件不改变步骤业务终态。
func TestEngineProgressEventsPersistAndDetailFilters(t *testing.T) {
	env := newAutoMergeEnv(t, "run-progress", nil)
	fake := &progressFakeAgent{
		events: progressTestEvents(),
		result: agent.Result{SessionID: "sess-progress", Final: "最终结果", ExitCode: 0},
	}
	runner := NewAgentRunner(map[string]agent.Agent{"default": fake})
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	runner.Gate = NewScopeAdmitGate(e.scopes)

	res, err := e.Submit(Command{
		ID: "sub-progress-1", RunID: env.runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: env.runID, StepID: "progress-s1", MemberID: "coder.c1",
			Prompt: "请执行过程事件测试", Owns: []string{"src/progress.txt"},
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("提交步骤失败: res=%+v err=%v", res, err)
	}
	waitCond(t, 15*time.Second, "progress step done", func() bool {
		return stepByID(e.Projection(), env.runID, "progress-s1").Status == StepDone
	})
	if n := fake.callCount(); n != 1 {
		t.Fatalf("fake agent 应调用 1 次，实际 %d", n)
	}

	step := stepByID(e.Projection(), env.runID, "progress-s1")
	if step.Final != "最终结果" || step.Status != StepDone {
		t.Fatalf("过程事件不得改坏步骤终态: %+v", step)
	}
	if run := e.Projection().Runs[env.runID]; run.NeedsHuman {
		t.Fatalf("过程事件不应把 run 置为 needs-human: %+v", run)
	}

	root := e.Store().Root()
	modelCalls := 0
	probe := func(prompt string) (string, error) {
		modelCalls++
		panic("详情/重开读取绝不允许调用模型")
	}
	reader, err := NewDetailReader(root, DetailWithModelCaller(probe))
	if err != nil {
		t.Fatalf("NewDetailReader: %v", err)
	}
	all, err := reader.Detail(env.runID, "coder.c1", "progress-s1", "all", 1, 500)
	if err != nil {
		t.Fatalf("Detail all: %v", err)
	}
	byKind := map[string][]DetailEvent{}
	for _, it := range all.Items {
		byKind[it.Kind] = append(byKind[it.Kind], it)
	}
	first := func(kind string) DetailEvent {
		t.Helper()
		if len(byKind[kind]) == 0 {
			t.Fatalf("详情缺少 kind=%s 的过程事件；items=%+v", kind, all.Items)
		}
		return byKind[kind][0]
	}
	if it := first("thinking"); it.Body != "先思考：需要修改 a.txt\n第二行" || it.Truncated {
		t.Fatalf("thinking 事件 body/truncated 错误: %+v", it)
	}
	if it := first("text"); it.Body != "开始输出文本" || !it.Truncated {
		t.Fatalf("text 事件 body/truncated 错误: %+v", it)
	}
	if it := first("tool_call"); it.Body != "写 a.txt" || it.Tool != "fs/write_text_file" {
		t.Fatalf("tool_call body/tool 错误: %+v", it)
	}
	if it := first("tool_result"); it.Body != "ok" || it.Tool != "fs/write_text_file" {
		t.Fatalf("tool_result body/tool 错误: %+v", it)
	}
	if it := first("plan"); it.Body != "1. 写文件\n2. 测试" {
		t.Fatalf("plan 事件 body 错误: %+v", it)
	}
	if it := first("status"); it.Body != "working" {
		t.Fatalf("status 事件 body 错误: %+v", it)
	}
	if it := first("final"); it.Body != "最终结果" {
		t.Fatalf("final 事件 body 错误: %+v", it)
	}
	errItem := first("error")
	if strings.Contains(errItem.Body, "sk-progress-secret-123") || strings.Contains(errItem.Body, "supersecrettoken") {
		t.Fatalf("error 事件未脱敏认证信息: %q", errItem.Body)
	}
	if !strings.Contains(errItem.Body, "[REDACTED]") || errItem.IsDiagnostic {
		t.Fatalf("error 事件应脱敏且非 stderr 诊断标记: %+v", errItem)
	}
	if strings.Contains(string(errItem.Data), "sk-progress-secret-123") || strings.Contains(string(errItem.Data), "supersecrettoken") {
		t.Fatalf("error 事件 Data 未脱敏认证信息: %s", errItem.Data)
	}
	stderrItem := first("stderr")
	if stderrItem.Body != "diagnostic only: retry 1" || !stderrItem.IsDiagnostic || !stderrItem.Diagnostic {
		t.Fatalf("stderr 事件必须标记为诊断用途并保真正文: %+v", stderrItem)
	}
	if it := first("command"); it.Body != "go test ./..." || it.Tool != "bash" {
		t.Fatalf("command 事件 body/tool 错误: %+v", it)
	}
	exitItem := first("exit")
	if exitItem.Body != "exit 2" || !exitItem.HasExitCode || exitItem.ExitCode != 2 {
		t.Fatalf("exit 事件退出码未按 DetailReader 约定读出: %+v", exitItem)
	}
	if all.Meta.SessionID != "sess-progress" {
		t.Fatalf("过程事件中的真实 sessionId 未进入详情元信息: %+v", all.Meta)
	}
	if !all.Truncated {
		t.Fatal("存在截断过程事件时 DetailResult.Truncated 必须为 true")
	}

	// 事件记录层：StepID/MemberID/RoleID/Origin/Phase/Truncated 与原始 agent.Event JSON 都要保真。
	js, err := e.Store().ReadEvents(env.runID)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	sawThinkingRecord := false
	for _, rec := range js.Records {
		if rec.Kind != "thinking" || rec.StepID != "progress-s1" {
			continue
		}
		sawThinkingRecord = true
		if rec.MemberID != "coder.c1" {
			t.Fatalf("过程事件 MemberID 错误: %+v", rec)
		}
		if rec.RoleID == "" || rec.Origin != step.Origin || rec.Phase != "observed" {
			t.Fatalf("过程事件 RoleID/Origin/Phase 错误: %+v", rec)
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(rec.Data, &payload); err != nil {
			t.Fatalf("过程事件 Data 不是合法 JSON: %v (%s)", err, rec.Data)
		}
		var orig agent.Event
		if err := json.Unmarshal(payload["agentEvent"], &orig); err != nil {
			t.Fatalf("Data.agentEvent 未保留原始 agent.Event JSON: %v", err)
		}
		if orig.Kind != agent.EventThinking || orig.Seq != 1 || orig.Text != "先思考：需要修改 a.txt\n第二行" {
			t.Fatalf("Data.agentEvent 内容被改写: %+v", orig)
		}
	}
	if !sawThinkingRecord {
		t.Fatal("events.jsonl 缺少 thinking 过程事件")
	}

	// 过滤：tool / text / error 由既有 DetailReader 规则判定。
	tools, err := reader.Detail(env.runID, "coder.c1", "progress-s1", "tool", 1, 100)
	if err != nil {
		t.Fatalf("Detail tool: %v", err)
	}
	if tools.Total != 3 {
		t.Fatalf("tool 过滤应命中 tool_call/tool_result/command 共 3 条，实际 %d: %+v", tools.Total, tools.Items)
	}
	for _, it := range tools.Items {
		if it.Kind != "tool_call" && it.Kind != "tool_result" && it.Kind != "command" {
			t.Fatalf("tool 过滤混入非工具事件: %+v", it)
		}
	}
	texts, err := reader.Detail(env.runID, "coder.c1", "progress-s1", "text", 1, 100)
	if err != nil {
		t.Fatalf("Detail text: %v", err)
	}
	if texts.Total != 2 {
		t.Fatalf("text 过滤应命中 thinking+text 共 2 条，实际 %d", texts.Total)
	}
	for _, it := range texts.Items {
		if it.Kind != "thinking" && it.Kind != "text" {
			t.Fatalf("text 过滤混入非文本事件: %+v", it)
		}
	}
	errs, err := reader.Detail(env.runID, "coder.c1", "progress-s1", "error", 1, 100)
	if err != nil {
		t.Fatalf("Detail error: %v", err)
	}
	if errs.Total != 3 {
		t.Fatalf("error 过滤应命中 error/stderr/exit(2) 共 3 条，实际 %d", errs.Total)
	}
	for _, it := range errs.Items {
		switch it.Kind {
		case "error", "stderr":
		case "exit":
			if !it.HasExitCode || it.ExitCode == 0 {
				t.Fatalf("error 过滤中的 exit 必须是非零退出码: %+v", it)
			}
		default:
			t.Fatalf("error 过滤混入非错误事件: %+v", it)
		}
	}

	// 成员隔离：另一个成员查询同一 step 看不到 coder.c1 的过程事件。
	other, err := reader.Detail(env.runID, "coder.c2", "progress-s1", "all", 1, 100)
	if err != nil {
		t.Fatalf("Detail other member: %v", err)
	}
	if other.Total != 0 {
		t.Fatalf("别的成员不得读到 coder.c1 的过程事件: %+v", other.Items)
	}
	if modelCalls != 0 {
		t.Fatalf("Detail 读取期间模型调用次数 = %d，必须为 0", modelCalls)
	}

	// Data 解析失败/字段缺失：安全记录 kind=progress、空正文，不 panic 不伪造文本；合法但 Truncated 字段透传。
	if err := e.EmitStepEvent(StepEvent{RunID: env.runID, StepID: "progress-s1", MemberID: "coder.c1", Kind: EvProgress, Data: json.RawMessage(`{not-json`)}); err != nil {
		t.Fatalf("EmitStepEvent malformed: %v", err)
	}
	if err := e.EmitStepEvent(StepEvent{RunID: env.runID, StepID: "progress-s1", MemberID: "coder.c1", Kind: EvProgress, Data: json.RawMessage(`{}`)}); err != nil {
		t.Fatalf("EmitStepEvent missing fields: %v", err)
	}
	if err := e.EmitStepEvent(StepEvent{RunID: env.runID, StepID: "progress-s1", MemberID: "coder.c1", Kind: EvProgress, Data: json.RawMessage(`{"Kind":"text","Text":"字段缺失但可解析","Truncated":true}`)}); err != nil {
		t.Fatalf("EmitStepEvent partial: %v", err)
	}
	var lastDetail DetailResult
	waitCond(t, 5*time.Second, "malformed progress events recorded safely", func() bool {
		d, derr := reader.Detail(env.runID, "coder.c1", "progress-s1", "all", 1, 500)
		if derr != nil {
			return false
		}
		progressEmpty, partialText := 0, false
		for _, it := range d.Items {
			if it.Kind == "progress" && it.Body == "" {
				progressEmpty++
			}
			if it.Kind == "text" && it.Body == "字段缺失但可解析" && it.Truncated {
				partialText = true
			}
		}
		if progressEmpty >= 2 && partialText {
			lastDetail = d
			return true
		}
		return false
	})
	for _, it := range lastDetail.Items {
		if it.Kind == "progress" && it.Body == "" && !strings.Contains(string(it.Data), "parseError") && !strings.Contains(string(it.Data), `"missing":true`) && !strings.Contains(string(it.Data), "agentEvent") {
			t.Fatalf("无法解析的过程事件缺少诊断 Data: %+v", it)
		}
	}
	if stepAfter := stepByID(e.Projection(), env.runID, "progress-s1"); stepAfter.Status != StepDone || stepAfter.Final != "最终结果" {
		t.Fatalf("坏 Data 的 progress 不得破坏步骤终态: %+v", stepAfter)
	}

	allBefore := lastDetail.Total
	// 重开：关闭 Engine/Store，用 panicking runner 重建 Engine，确认不自动重跑、详情仍可读、模型零调用。
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	st := e.Store()
	if err := st.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	reopenCalls := 0
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		reopenCalls++
		return StepResult{}, errors.New("重开后禁止自动重跑步骤")
	})})
	if err != nil {
		t.Fatalf("reopen engine: %v", err)
	}
	defer e2.Close()
	time.Sleep(150 * time.Millisecond)
	if reopenCalls != 0 {
		t.Fatalf("重开 Engine 不得自动重跑步骤，实际 Runner 调用 %d 次", reopenCalls)
	}
	if got := stepByID(e2.Projection(), env.runID, "progress-s1"); got.Status != StepDone || got.Final != "最终结果" {
		t.Fatalf("重开后步骤终态丢失: %+v", got)
	}
	reader2, err := NewDetailReader(root, DetailWithModelCaller(probe))
	if err != nil {
		t.Fatalf("NewDetailReader reopen: %v", err)
	}
	reopened, err := reader2.Detail(env.runID, "coder.c1", "progress-s1", "all", 1, 500)
	if err != nil {
		t.Fatalf("Detail reopen: %v", err)
	}
	if reopened.Total != allBefore {
		t.Fatalf("重开后过程事件数量变化: got=%d want=%d", reopened.Total, allBefore)
	}
	texts2, err := reader2.Detail(env.runID, "coder.c1", "progress-s1", "text", 1, 100)
	if err != nil || texts2.Total != 3 {
		t.Fatalf("重开后 text 过滤结果错误: total=%d err=%v", texts2.Total, err)
	}
	if modelCalls != 0 {
		t.Fatalf("重开/详情读取期间模型调用次数 = %d，必须为 0", modelCalls)
	}
}

// TestEngineProgressWriteFailureObservable 注入首条过程事件 journal 追加失败：
// 失败不静默（写 progress.write-failed 审计事件 + Projection.Facts 计数/原因），不递归/死循环，不破坏业务归约。
func TestEngineProgressWriteFailureObservable(t *testing.T) {
	env := newAutoMergeEnv(t, "run-progress-fail", nil)
	fake := &progressFakeAgent{
		events: []agent.Event{
			{Kind: agent.EventThinking, Seq: 1, Text: "这条 thinking 的 journal 写入会被注入失败"},
			{Kind: agent.EventText, Seq: 2, Text: "随后文本"},
			{Kind: agent.EventFinal, Seq: 3, Text: "最终结果"},
		},
		result: agent.Result{SessionID: "sess-progress-fail", Final: "最终结果", ExitCode: 0},
	}
	runner := NewAgentRunner(map[string]agent.Agent{"default": fake})
	e, _, st := autoStartEngineOn(t, env, "", "manual", "work=manual,main=manual", env.repo, env.missionRef, runner)
	defer func() {
		_ = e.Close()
		_ = st.Close()
	}()
	runner.Gate = NewScopeAdmitGate(e.scopes)

	failedOnce := false
	st.SetHooks(store.Hooks{BeforeAppendJournal: func() error {
		if failedOnce {
			return nil
		}
		raw, rerr := os.ReadFile(filepath.Join(st.RunDir(env.runID), "events.jsonl"))
		if rerr != nil {
			return nil
		}
		if bytes.Contains(raw, []byte(`"kind":"step.started"`)) && !bytes.Contains(raw, []byte(`"kind":"thinking"`)) {
			failedOnce = true
			return errors.New("injected progress journal failure")
		}
		return nil
	}})

	if _, err := e.Submit(Command{
		ID: "sub-progress-fail-1", RunID: env.runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: env.runID, StepID: "progress-fail-s1", MemberID: "coder.c1",
			Prompt: "过程事件写入失败注入", Owns: []string{"src/fail.txt"},
		}),
	}); err != nil {
		t.Fatalf("提交步骤失败: %v", err)
	}
	// 真实 AgentRunner + prompt.seal/feed fsync：高负载下启动+注入失败+完成可能超过 15s，正等待放宽到 30s。
	waitCond(t, 30*time.Second, "progress failure step done", func() bool {
		return stepByID(e.Projection(), env.runID, "progress-fail-s1").Status == StepDone
	})
	st.SetHooks(store.Hooks{})

	step := stepByID(e.Projection(), env.runID, "progress-fail-s1")
	if step.Status != StepDone || step.Final != "最终结果" {
		t.Fatalf("过程事件写入失败不得改变业务终态: %+v", step)
	}
	if run := e.Projection().Runs[env.runID]; run.NeedsHuman {
		t.Fatalf("过程事件写入失败只应可观察，不应把 run 改坏: %+v", run)
	}
	if fake.callCount() != 1 {
		t.Fatalf("fake agent 应仅调用 1 次，实际 %d", fake.callCount())
	}
	facts := e.Projection().Facts
	if facts["events.progress.failed"] != "1" {
		t.Fatalf("Projection.Facts 应暴露过程事件写入失败计数: %v", facts)
	}
	if !strings.Contains(facts["events.progress.lastError"], "injected progress journal failure") {
		t.Fatalf("Projection.Facts 应暴露最后错误原因: %v", facts)
	}

	js, err := st.ReadEvents(env.runID)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	var sawText, sawAudit, sawCompleted, sawThinking bool
	for _, rec := range js.Records {
		switch rec.Kind {
		case "thinking":
			sawThinking = true
		case "text":
			if rec.Body == "随后文本" {
				sawText = true
			}
		case "step.completed":
			if rec.StepID == "progress-fail-s1" {
				sawCompleted = true
			}
		case "progress.write-failed":
			sawAudit = true
			if rec.StepID != "progress-fail-s1" || rec.MemberID != "coder.c1" {
				t.Fatalf("progress.write-failed 审计缺少步骤/成员绑定: %+v", rec)
			}
			if !strings.Contains(rec.Body, "injected progress journal failure") {
				t.Fatalf("progress.write-failed 审计正文缺少真实原因: %q", rec.Body)
			}
			var data map[string]any
			if err := json.Unmarshal(rec.Data, &data); err != nil {
				t.Fatalf("progress.write-failed Data 非法: %v", err)
			}
			if data["progressKind"] != "thinking" {
				t.Fatalf("审计应记录失败的过程事件 kind: %+v", data)
			}
		}
	}
	if sawThinking {
		t.Fatal("被注入失败的 thinking 事件不应出现在 journal 中")
	}
	if !sawAudit || !sawText || !sawCompleted {
		t.Fatalf("失败后后续事件与审计必须可观察: audit=%v text=%v completed=%v", sawAudit, sawText, sawCompleted)
	}
}
