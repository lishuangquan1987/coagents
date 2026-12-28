package workbench_test

import (
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/engine"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

func p54FinishEnv(t *testing.T) (*fixture, *workbench.Backend, *atomic.Int64) {
	t.Helper()
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	b := p2Backend(t, f,
		workbench.WithGlobalDir(t.TempDir()),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
	)
	return f, b, hits
}

func p54OpenAndFreeze(t *testing.T, f *fixture, b *workbench.Backend, prompt string) (runID string, stepID string) {
	t.Helper()
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", Text: prompt}); err != nil {
		t.Fatalf("submit-input: %v", err)
	}
	p := b.Projection()
	active := p.ActiveSessionID
	if active == "" {
		t.Fatal("提交后应有活动会话")
	}
	runID, run := p2CurrentRun(t, f, active)
	step := p2StepByKind(t, run, engine.StepKindInitial)
	p2WaitStep(t, f, runID, step.ID, engine.StepDone)
	return runID, step.ID
}

func p54FindDurableRun(t *testing.T, root, runID string) workbench.EngineRunListing {
	t.Helper()
	listing, err := workbench.ReadEngineSessions(root)
	if err != nil {
		t.Fatalf("ReadEngineSessions(%s): %v", root, err)
	}
	for _, sess := range listing.Sessions {
		for _, run := range sess.Runs {
			if run.ID == runID {
				return run
			}
		}
	}
	t.Fatalf("持久化 run %s 未出现在 ReadEngineSessions 结果中：%+v", runID, listing)
	return workbench.EngineRunListing{}
}

// TestP54FinishRunEligibleAndPersistsFinished 覆盖真实 Engine/Backend 显式收尾主路径：
// 首轮 done 后 Run idle/CanFinish=true/FinishReason=""；finish-run 成功只提交 Engine CmdFinishRun，
// Engine Run.Finished=true/State=finished 且 ReadEngineSessions 磁盘可见；Backend 投影 Run completed、
// CanFinish=false、FinishReason 含 finished；Runner 不增；重复 finish 同 run 再拒且零变化。
func TestP54FinishRunEligibleAndPersistsFinished(t *testing.T) {
	f, b, hits := p54FinishEnv(t)
	runID, _ := p54OpenAndFreeze(t, f, b, "P54 首轮完成：等待用户显式 finish")
	before := f.eng.Projection()
	if run, ok := before.Runs[runID]; !ok || run.Finished || run.State == "finished" {
		t.Fatalf("finish-run 前 Engine run 不应已 finished：%+v", run)
	}
	sessBefore := p2FindSession(t, b.Projection(), "ws-1")
	if sessBefore.Run == nil || sessBefore.Run.RunID != runID || sessBefore.Run.Status != "idle" ||
		!sessBefore.Run.CanFinish || sessBefore.Run.FinishReason != "" {
		t.Fatalf("首轮 done 后应 idle/CanFinish=true/FinishReason 空：%+v", sessBefore.Run)
	}
	hitsBefore := hits.Load()
	if err := b.Submit(ui.Command{Kind: "finish-run", SessionID: "ws-1", Fields: map[string]string{"runId": runID}}); err != nil {
		t.Fatalf("finish-run 当前可结束 run: %v", err)
	}
	afterEngine := f.eng.Projection()
	runAfter, ok := afterEngine.Runs[runID]
	if !ok || !runAfter.Finished || runAfter.State != "finished" {
		t.Fatalf("finish-run 后 Engine run 必须 Finished=true/State=finished：%+v", runAfter)
	}
	if got := hits.Load(); got != hitsBefore {
		t.Fatalf("finish-run 不得调用 Runner：before=%d after=%d", hitsBefore, got)
	}
	durable := p54FindDurableRun(t, f.storeRoot, runID)
	if !durable.Finished || durable.State != "finished" || durable.SessionID != "ws-1" {
		t.Fatalf("ReadEngineSessions 应从磁盘读到真实 finished run：%+v", durable)
	}
	afterProj := b.Projection()
	sessAfter := p2FindSession(t, afterProj, "ws-1")
	if sessAfter.Run == nil || sessAfter.Run.RunID != runID || sessAfter.Run.Status != "completed" ||
		sessAfter.Run.CanFinish || !strings.Contains(sessAfter.Run.FinishReason, "finished") {
		t.Fatalf("finish-run 成功后 Backend Run 应为 completed/CanFinish=false/FinishReason 含 finished：%+v", sessAfter.Run)
	}

	// 重复 finish 同一 run：在 Backend 本地再校验即拒绝，零 Engine.Submit/零变化/Runner 不增。
	beforeRepeatEngine := f.eng.Projection()
	beforeRepeatProj := b.Projection()
	beforeRepeatHits := hits.Load()
	err := b.Submit(ui.Command{Kind: "finish-run", SessionID: "ws-1", Fields: map[string]string{"runId": runID}})
	if err == nil || !strings.Contains(err.Error(), runID) || !strings.Contains(err.Error(), "已完成") ||
		!strings.Contains(err.Error(), "不能重复结束") {
		t.Fatalf("重复 finish-run 应返回含 runID/finished 原因的错误：%v", err)
	}
	if got := f.eng.Projection(); !reflect.DeepEqual(beforeRepeatEngine, got) {
		t.Fatalf("重复 finish-run 不得改 Engine：before=%+v after=%+v", beforeRepeatEngine, got)
	}
	if got := b.Projection(); !reflect.DeepEqual(beforeRepeatProj, got) {
		t.Fatalf("重复 finish-run 不得改 Backend 投影：before=%+v after=%+v", beforeRepeatProj, got)
	}
	if got := hits.Load(); got != beforeRepeatHits {
		t.Fatalf("重复 finish-run 不得调用 Runner：before=%d after=%d", beforeRepeatHits, got)
	}
}

// TestP54FinishRunOldRunIDRejectedAfterContinue 覆盖竞态守卫：先 finished run1，再继续会话创建新 run2；
// 用旧 run1 ID 调 finish-run 必须因“不是当前 run/当前 run 已变化”拒绝，零 Engine/Runner 变化，
// 不得结束新 run2（run2 仍 idle/CanFinish=true）；run1 保持 finished。
func TestP54FinishRunOldRunIDRejectedAfterContinue(t *testing.T) {
	f, b, hits := p54FinishEnv(t)
	run1, _ := p54OpenAndFreeze(t, f, b, "P54 run1 完成后继续新 run")
	if err := b.Submit(ui.Command{Kind: "finish-run", SessionID: "ws-1", Fields: map[string]string{"runId": run1}}); err != nil {
		t.Fatalf("finish run1: %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "P54 完成后续聊新 run2"}); err != nil {
		t.Fatalf("finished run 后续聊开启新 run: %v", err)
	}
	run2, runState2 := p2CurrentRun(t, f, "ws-1")
	if run2 == run1 {
		t.Fatalf("继续会话应创建新 run，不应复用 finished run %s", run1)
	}
	step2 := p2StepByKind(t, runState2, engine.StepKindContinue)
	p2WaitStep(t, f, run2, step2.ID, engine.StepDone)
	sess := p2FindSession(t, b.Projection(), "ws-1")
	if sess.Run == nil || sess.Run.RunID != run2 || !sess.Run.CanFinish || sess.Run.FinishReason != "" || sess.Run.Status == "completed" {
		t.Fatalf("run2 完成后应成为当前可结束 run：%+v", sess.Run)
	}
	if r1 := f.eng.Projection().Runs[run1]; !r1.Finished || r1.State != "finished" {
		t.Fatalf("run1 应保持 finished：%+v", r1)
	}
	beforeEngine := f.eng.Projection()
	beforeProj := b.Projection()
	beforeHits := hits.Load()
	err := b.Submit(ui.Command{Kind: "finish-run", SessionID: "ws-1", Fields: map[string]string{"runId": run1}})
	if err == nil || !strings.Contains(err.Error(), run1) || !strings.Contains(err.Error(), run2) ||
		!strings.Contains(err.Error(), "当前 run 已变化") {
		t.Fatalf("旧 runID finish-run 应因当前 run 已变化拒绝并含旧/新 ID：%v", err)
	}
	if got := f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
		t.Fatalf("旧 runID 竞态拒绝不得改 Engine：before=%+v after=%+v", beforeEngine, got)
	}
	if got := b.Projection(); !reflect.DeepEqual(beforeProj, got) {
		t.Fatalf("旧 runID 竞态拒绝不得改 Backend 投影：before=%+v after=%+v", beforeProj, got)
	}
	if got := hits.Load(); got != beforeHits {
		t.Fatalf("旧 runID 竞态拒绝不得调用 Runner：before=%d after=%d", beforeHits, got)
	}
	after := f.eng.Projection()
	if r2 := after.Runs[run2]; r2.Finished || r2.State == "finished" {
		t.Fatalf("旧 runID 请求不得误结束新 run2：%+v", r2)
	}
	if r1 := after.Runs[run1]; !r1.Finished || r1.State != "finished" {
		t.Fatalf("run1 应保持 finished：%+v", r1)
	}
}

// TestP54FinishRunRejectsInvalidTargetsZeroSideEffects 覆盖错误目标：空 SessionID、空 runId、ghost 会话/
// run、不属于目标会话的 run 均拒绝且零 Engine/Backend/Runner 变化；目标会话的其它真实 run 不被误结束。
func TestP54FinishRunRejectsInvalidTargetsZeroSideEffects(t *testing.T) {
	f, b, hits := p54FinishEnv(t)
	run1, _ := p54OpenAndFreeze(t, f, b, "P54 错误目标拒绝测试 run1")
	beforeEngine := f.eng.Projection()
	beforeProj := b.Projection()
	beforeHits := hits.Load()
	for _, tc := range []struct {
		name string
		cmd  ui.Command
		want []string
	}{
		{name: "empty session id", cmd: ui.Command{Kind: "finish-run", Fields: map[string]string{"runId": run1}},
			want: []string{"必须明确指定 SessionID"}},
		{name: "empty runId", cmd: ui.Command{Kind: "finish-run", SessionID: "ws-1"},
			want: []string{"缺少 runId", "ws-1"}},
		{name: "ghost session", cmd: ui.Command{Kind: "finish-run", SessionID: "ghost-sess", Fields: map[string]string{"runId": run1}},
			want: []string{"ghost-sess", "不存在"}},
		{name: "ghost run", cmd: ui.Command{Kind: "finish-run", SessionID: "ws-1", Fields: map[string]string{"runId": "ghost-run"}},
			want: []string{"ghost-run", "不存在"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := b.Submit(tc.cmd)
			if err == nil {
				t.Fatalf("非法 finish-run 应拒绝")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("错误应包含 %q：%v", want, err)
				}
			}
			if got := f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
				t.Fatalf("非法目标不得改 Engine：before=%+v after=%+v", beforeEngine, got)
			}
			if got := b.Projection(); !reflect.DeepEqual(beforeProj, got) {
				t.Fatalf("非法目标不得改 Backend 投影：before=%+v after=%+v", beforeProj, got)
			}
			if got := hits.Load(); got != beforeHits {
				t.Fatalf("非法目标不得调用 Runner：before=%d after=%d", beforeHits, got)
			}
		})
	}

	// 再冻结第二个会话 ws-2（run2），拿 ws-1 的 run1 冒充 ws-2 的运行 → 不属于目标会话拒绝。
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace ws-2: %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", Text: "P54 第二会话 run2"}); err != nil {
		t.Fatalf("submit-input ws-2: %v", err)
	}
	run2, runState2 := p2CurrentRun(t, f, "ws-2")
	step2 := p2StepByKind(t, runState2, engine.StepKindInitial)
	p2WaitStep(t, f, run2, step2.ID, engine.StepDone)
	beforeWrongEngine := f.eng.Projection()
	beforeWrongProj := b.Projection()
	beforeWrongHits := hits.Load()
	err := b.Submit(ui.Command{Kind: "finish-run", SessionID: "ws-2", Fields: map[string]string{"runId": run1}})
	if err == nil || !strings.Contains(err.Error(), run1) || !strings.Contains(err.Error(), "不属于会话 ws-2") ||
		!strings.Contains(err.Error(), "ws-1") {
		t.Fatalf("跨会话 runID 应被拒绝并说明实际归属：%v", err)
	}
	if got := f.eng.Projection(); !reflect.DeepEqual(beforeWrongEngine, got) {
		t.Fatalf("跨会话拒绝不得改 Engine：before=%+v after=%+v", beforeWrongEngine, got)
	}
	if got := b.Projection(); !reflect.DeepEqual(beforeWrongProj, got) {
		t.Fatalf("跨会话拒绝不得改 Backend 投影：before=%+v after=%+v", beforeWrongProj, got)
	}
	if got := hits.Load(); got != beforeWrongHits {
		t.Fatalf("跨会话拒绝不得调用 Runner：before=%d after=%d", beforeWrongHits, got)
	}
	if r := f.eng.Projection().Runs[run2]; r.Finished || r.State == "finished" {
		t.Fatalf("跨会话请求不得误结束 ws-2 的当前 run2：%+v", r)
	}
	if r := f.eng.Projection().Runs[run1]; r.Finished || r.State == "finished" {
		t.Fatalf("跨会话请求不得结束 ws-1 的 run1：%+v", r)
	}
}

// TestP54FinishRunBlockedInFlightZeroSideEffects 覆盖真实 Engine 的阻断集成：gated running 步骤期间
// 投影为 running/CanFinish=false/含在飞原因；finish-run 被 Backend 本地拒绝、零 Engine/Runner 变化；
// 释放步骤完成后 run 仍不会自动 finish（显式收尾），CanFinish 才变 true。
func TestP54FinishRunBlockedInFlightZeroSideEffects(t *testing.T) {
	hits := &atomic.Int64{}
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var once sync.Once
	releaseRunner := func() { once.Do(func() { close(release) }) }
	defer releaseRunner()
	const gateToken = "P54-FINISH-INFLIGHT-GATE"
	f := newFixtureWithRunner(t, hits, p2GatedRunner(hits, started, p2Gate{token: gateToken, release: release}))
	b := p2Backend(t, f,
		workbench.WithGlobalDir(t.TempDir()),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
	)
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", Text: "P54 in-flight gate " + gateToken}); err != nil {
		t.Fatalf("submit-input: %v", err)
	}
	runID, runState := p2CurrentRun(t, f, "ws-1")
	step := p2StepByKind(t, runState, engine.StepKindInitial)
	p2WaitStep(t, f, runID, step.ID, engine.StepRunning)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("等待 gated Runner 到达 started 超时")
	}
	beforeEngine := f.eng.Projection()
	beforeProj := b.Projection()
	beforeHits := hits.Load()
	sess := p2FindSession(t, beforeProj, "ws-1")
	if sess.Run == nil || sess.Run.Status != "running" || sess.Run.CanFinish ||
		!strings.Contains(sess.Run.FinishReason, "步骤") {
		t.Fatalf("running 期间应为 running/CanFinish=false/含步骤阻断原因：%+v", sess.Run)
	}
	err := b.Submit(ui.Command{Kind: "finish-run", SessionID: "ws-1", Fields: map[string]string{"runId": runID}})
	if err == nil || !strings.Contains(err.Error(), runID) || !strings.Contains(err.Error(), "仍有排队") ||
		!strings.Contains(err.Error(), "步骤") {
		t.Fatalf("in-flight finish-run 应被拒绝并含 runID/步骤原因：%v", err)
	}
	if got := f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
		t.Fatalf("in-flight 拒绝不得改 Engine：before=%+v after=%+v", beforeEngine, got)
	}
	if got := b.Projection(); !reflect.DeepEqual(beforeProj, got) {
		t.Fatalf("in-flight 拒绝不得改 Backend 投影：before=%+v after=%+v", beforeProj, got)
	}
	if got := hits.Load(); got != beforeHits {
		t.Fatalf("in-flight 拒绝不得调用 Runner：before=%d after=%d", beforeHits, got)
	}
	releaseRunner()
	p2WaitStep(t, f, runID, step.ID, engine.StepDone)
	after := f.eng.Projection()
	if r := after.Runs[runID]; r.Finished || r.State == "finished" {
		t.Fatalf("步骤完成后不应自动 finish run：%+v", r)
	}
	sessAfter := p2FindSession(t, b.Projection(), "ws-1")
	if sessAfter.Run == nil || sessAfter.Run.Status != "idle" || !sessAfter.Run.CanFinish || sessAfter.Run.FinishReason != "" {
		t.Fatalf("步骤完成后应变为 idle/CanFinish=true/FinishReason 空，等待用户显式 finish：%+v", sessAfter.Run)
	}
}
