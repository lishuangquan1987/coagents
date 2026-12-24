package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"coagents/internal/store"
)

// TestEngineFeedInterruptedStepOnReopen 验证重开时 running/cancelling 步骤被归约为 interrupted 后，
// 以 system 作者写入确定性 feed 说明（原状态/禁止自动重跑），再次重开不重复追加且 Runner 不被调用。
func TestEngineFeedInterruptedStepOnReopen(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	runID := "run-feed-interrupted"
	if err := st.CreateRun(runID, store.Meta{RunID: runID, State: "running"}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	writePersistedRunForRecovery(t, st, RunState{
		ID: runID, SessionID: "sess-feed-int", State: "running",
		Steps: map[string]*Step{
			"s1": {StepSpec: StepSpec{ID: "s1", RunID: runID, MemberID: "coder.c1", RoleID: "coder", Kind: StepKindInitial}, Status: StepRunning},
		},
		StepOrder: []string{"s1"},
	})
	if err := st.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	calls := 0
	e, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		calls++
		return StepResult{}, errors.New("重启中断步骤禁止自动重跑")
	})})
	if err != nil {
		_ = st2.Close()
		t.Fatalf("NewEngine: %v", err)
	}
	if calls != 0 {
		t.Fatalf("重开不得调用 Runner，实际 %d 次", calls)
	}
	proj := e.Projection()
	runProj := proj.Runs[runID]
	if !runProj.NeedsHuman || runProj.Steps["s1"] == nil || runProj.Steps["s1"].Status != StepInterrupted {
		t.Fatalf("重开应如实归约 interrupted/needs-human: %+v", runProj)
	}
	msgs := readFeedProduction(t, st2, runID)
	if len(msgs) != 1 {
		t.Fatalf("重开中断步骤应恰好写 1 条系统 feed 消息，实际 %v", feedMessageIDs(msgs))
	}
	msg := msgs[0]
	if msg.ID != "feed-system-step-interrupted-s1" || msg.Author != AuthorSystem || msg.Kind != KindSystem {
		t.Fatalf("中断系统消息 ID/作者/类型错误: %+v", msg)
	}
	for _, want := range []string{"因进程重启中断", "原状态 running", "禁止自动重跑工具", "s1", "coder.c1"} {
		if !strings.Contains(msg.Body, want) {
			t.Fatalf("中断系统消息正文缺少 %q: %q", want, msg.Body)
		}
	}
	feedAssertRefFirst(t, msg, "s1")
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close store 2: %v", err)
	}

	// 第二次重开：该步骤已是 interrupted，不再产生新消息。
	st3, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store 3: %v", err)
	}
	defer st3.Close()
	e3, err := NewEngine(Config{Store: st3, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		calls++
		return StepResult{}, errors.New("第二次重开仍不得重跑")
	})})
	if err != nil {
		t.Fatalf("NewEngine 3: %v", err)
	}
	if err := e3.Close(); err != nil {
		t.Fatalf("Close engine 3: %v", err)
	}
	if calls != 0 {
		t.Fatalf("第二次重开不得调用 Runner，实际 %d 次", calls)
	}
	msgs2 := readFeedProduction(t, st3, runID)
	if len(msgs2) != 1 || msgs2[0].ID != msg.ID || msgs2[0].Body != msg.Body {
		t.Fatalf("第二次重开不得重复追加中断消息: %v", feedMessageIDs(msgs2))
	}
}
