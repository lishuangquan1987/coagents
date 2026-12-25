package engine

import (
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

const (
	p3dQueuedStepID    = "p3d-waiting"
	p3dQueuedFeedID    = "feed-system-step-interrupted-" + p3dQueuedStepID
	p3dInterruptedBody = "重启后禁用自动恢复排队步骤：原状态 queued，未自动入队并转为 interrupted；需人工处理后显式恢复"
)

// setupP3dQueuedDependencyFixture 用真实 engine 命令构造并关闭一个 store：
// 冻结 session + queue-only 的 DEP 包 + 依赖 DEP 的 coder.c2 步骤 p3d-waiting（保持 queued）。
func setupP3dQueuedDependencyFixture(t *testing.T) (root, sid, runID string) {
	t.Helper()
	root = t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	runner := &scriptedRunner{}
	e, sid, runID := startTestEngine(t, st, runner)
	if _, err := e.Submit(Command{
		ID: "p3d-fx-packages", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID, QueueOnly: true,
			Packages: []agent.WorkPackage{{ID: "DEP", Goal: "dependency", Owns: []string{"internal/dep"}, Assignee: "coder.c1"}},
		}),
	}); err != nil {
		t.Fatalf("前置：提交依赖包: %v", err)
	}
	if _, err := e.Submit(Command{
		ID: "p3d-fx-queued", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: p3dQueuedStepID, MemberID: "coder.c2",
			Cwd: t.TempDir(), Owns: []string{"internal/waiting"}, Depends: []string{"DEP"}, Prompt: "wait",
		}),
	}); err != nil {
		t.Fatalf("前置：提交排队步骤: %v", err)
	}
	queued := stepByID(e.Projection(), runID, p3dQueuedStepID)
	if queued.Status != StepQueued {
		t.Fatalf("前置：期望步骤保持 queued，实际 status=%s reason=%s", queued.Status, queued.Reason)
	}
	if calls := runner.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("前置：排队步骤不应启动，实际调用 %+v", calls)
	}
	if err := e.Close(); err != nil {
		t.Fatalf("前置：关闭 Engine: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("前置：关闭 Store: %v", err)
	}
	return root, sid, runID
}

// TestDisableAutoResumeQueuedCorruptFeedFailsClosed 验证损坏 feed.jsonl 上 true 重开必须失败：
// 不能因 feedHasMessage 的 true-on-error 把新中断说明当作“已存在”而静默丢失或半落盘；
// 修复 feed 后重开应成功，既有消息保留且中断说明恰好一条。
func TestDisableAutoResumeQueuedCorruptFeedFailsClosed(t *testing.T) {
	root, _, runID := setupP3dQueuedDependencyFixture(t)
	feedPath := filepath.Join(root, "runs", runID, "feed.jsonl")

	st, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := NewFeed(st).Append(Message{
		ID: "p3d-preexisting-feed", RunID: runID, Author: AuthorSystem, Kind: KindSystem, Body: "既有系统消息",
	}); err != nil {
		_ = st.Close()
		t.Fatalf("准备既有 feed 消息: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("关闭准备用 store: %v", err)
	}
	origFeed, err := os.ReadFile(feedPath)
	if err != nil || len(origFeed) == 0 {
		t.Fatalf("读取既有 feed 字节: len=%d err=%v", len(origFeed), err)
	}
	corrupt := append(append([]byte(nil), origFeed...), []byte("{broken-feed-json\n")...)
	if err := os.WriteFile(feedPath, corrupt, 0o600); err != nil {
		t.Fatalf("注入损坏 feed: %v", err)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("损坏 feed 后重开 store: %v", err)
	}
	e2, err := NewEngine(Config{Store: st2, Runner: &scriptedRunner{}, MaxRounds: 3, DisableAutoResumeQueued: true})
	if err == nil {
		if e2 != nil {
			_ = e2.Close()
		}
		_ = st2.Close()
		t.Fatal("损坏 feed 上 true 重开必须失败，不能静默丢失中断说明")
	}
	if e2 != nil {
		t.Fatalf("失败时不应返回 Engine: %+v", e2)
	}
	if !errors.Is(err, store.ErrFeedCorrupt) {
		t.Fatalf("错误必须传播 feed 读错误并包装 store.ErrFeedCorrupt，实际 %v", err)
	}
	if !strings.Contains(err.Error(), p3dQueuedStepID) {
		t.Fatalf("错误应指出未写入中断说明的步骤 %s: %v", p3dQueuedStepID, err)
	}
	persisted := readPersistedRunP3d(t, st2, runID)
	if s := persisted.Steps[p3dQueuedStepID]; s == nil || s.Status != StepQueued {
		t.Fatalf("损坏 feed 失败时不得把 interrupted 状态落盘: %+v", s)
	}
	if persisted.NeedsHuman {
		t.Fatalf("损坏 feed 失败时不得部分写回 needs-human: %+v", persisted)
	}
	meta, err := st2.LoadMeta(runID)
	if err != nil {
		t.Fatalf("LoadMeta: %v", err)
	}
	if meta.StepStates[p3dQueuedStepID] != StepQueued || meta.NeedsHuman || meta.State == "needs-human" {
		t.Fatalf("损坏 feed 失败时 meta 不应被改写: state=%q needsHuman=%v steps=%v", meta.State, meta.NeedsHuman, meta.StepStates)
	}
	// 失败不得“修复/截断”损坏日志（不悄悄丢坏行），也不得追加中断说明。
	if after, rerr := os.ReadFile(feedPath); rerr != nil || string(after) != string(corrupt) {
		t.Fatalf("失败后损坏 feed 应保持原字节不变: len=%d err=%v", len(after), rerr)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("关闭失败用 store: %v", err)
	}

	if err := os.WriteFile(feedPath, origFeed, 0o600); err != nil {
		t.Fatalf("修复 feed: %v", err)
	}
	st3, err := store.Open(root)
	if err != nil {
		t.Fatalf("修复后重开 store: %v", err)
	}
	defer st3.Close()
	runner3 := &scriptedRunner{}
	e3, err := NewEngine(Config{Store: st3, Runner: runner3, MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("修复 feed 后 true 重开应成功: %v", err)
	}
	defer e3.Close()
	if got := stepByID(e3.Projection(), runID, p3dQueuedStepID); got.Status != StepInterrupted {
		t.Fatalf("修复 feed 后旧 queued 应转 interrupted，实际 %s (%s)", got.Status, got.Reason)
	}
	msgs := readFeedProduction(t, st3, runID)
	msg := feedMessageByID(t, msgs, p3dQueuedFeedID)
	if msg.Author != AuthorSystem || msg.Kind != KindSystem || !strings.Contains(msg.Body, "原状态 queued") {
		t.Fatalf("修复后中断说明不准确: %+v", msg)
	}
	if n := countFeedIDP3d(msgs, p3dQueuedFeedID); n != 1 {
		t.Fatalf("修复后中断说明应恰好 1 条，实际 %d", n)
	}
	feedMessageByID(t, msgs, "p3d-preexisting-feed")
	if calls := runner3.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("修复后重开不得启动旧步骤，实际调用 %+v", calls)
	}
}

// TestDisableAutoResumeQueuedCorruptMetaFailsClosed 验证 meta.json 损坏时 true 重开必须失败（LoadMeta
// 失败不能静默跳过），且不把 engine-state.json 半写为 interrupted；修复 meta 后重开成功并可按幂等
// feed ID 继续写回。
func TestDisableAutoResumeQueuedCorruptMetaFailsClosed(t *testing.T) {
	root, _, runID := setupP3dQueuedDependencyFixture(t)
	metaPath := filepath.Join(root, "runs", runID, "meta.json")
	origMeta, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("读取原始 meta.json: %v", err)
	}
	if err := os.WriteFile(metaPath, []byte("{broken-meta-json\n"), 0o600); err != nil {
		t.Fatalf("注入损坏 meta: %v", err)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("损坏 meta 后重开 store: %v", err)
	}
	e2, err := NewEngine(Config{Store: st2, Runner: &scriptedRunner{}, MaxRounds: 3, DisableAutoResumeQueued: true})
	if err == nil {
		if e2 != nil {
			_ = e2.Close()
		}
		_ = st2.Close()
		t.Fatal("meta.json 损坏时 true 重开必须失败，不能静默跳过 meta 写回")
	}
	if e2 != nil {
		t.Fatalf("失败时不应返回 Engine: %+v", e2)
	}
	if !strings.Contains(err.Error(), "meta") {
		t.Fatalf("错误应指明 meta.json 读取/写回失败: %v", err)
	}
	persisted := readPersistedRunP3d(t, st2, runID)
	if s := persisted.Steps[p3dQueuedStepID]; s == nil || s.Status != StepQueued {
		t.Fatalf("meta 损坏失败时 engine-state 不得被半写为 interrupted: %+v", s)
	}
	if persisted.NeedsHuman {
		t.Fatalf("meta 损坏失败时 engine-state 不得被半写为 needs-human: %+v", persisted)
	}
	// feed 写发生在持久化之前：说明已 fsync，但同 ID 幂等使修复后重开不会重复/冲突。
	if n := countFeedIDP3d(readFeedProduction(t, st2, runID), p3dQueuedFeedID); n != 1 {
		t.Fatalf("失败前应已写入 1 条中断说明（之后靠同 ID 幂等）: %d", n)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("关闭失败用 store: %v", err)
	}

	if err := os.WriteFile(metaPath, origMeta, 0o600); err != nil {
		t.Fatalf("修复 meta: %v", err)
	}
	st3, err := store.Open(root)
	if err != nil {
		t.Fatalf("修复 meta 后重开 store: %v", err)
	}
	defer st3.Close()
	runner3 := &scriptedRunner{}
	e3, err := NewEngine(Config{Store: st3, Runner: runner3, MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("修复 meta 后 true 重开应成功: %v", err)
	}
	defer e3.Close()
	if got := stepByID(e3.Projection(), runID, p3dQueuedStepID); got.Status != StepInterrupted {
		t.Fatalf("修复 meta 后旧 queued 应转 interrupted，实际 %s (%s)", got.Status, got.Reason)
	}
	meta, err := st3.LoadMeta(runID)
	if err != nil {
		t.Fatalf("修复后 LoadMeta: %v", err)
	}
	if meta.StepStates[p3dQueuedStepID] != StepInterrupted || !meta.NeedsHuman || meta.State != "needs-human" {
		t.Fatalf("修复后 meta 应写回 interrupted/needs-human: state=%q needsHuman=%v steps=%v", meta.State, meta.NeedsHuman, meta.StepStates)
	}
	if n := countFeedIDP3d(readFeedProduction(t, st3, runID), p3dQueuedFeedID); n != 1 {
		t.Fatalf("修复后重开应复用同 ID 中断说明，不重复也不冲突: %d", n)
	}
	if calls := runner3.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("修复后重开不得启动旧步骤，实际调用 %+v", calls)
	}
}

// TestDisableAutoResumeQueuedReconcilesInterruptedStateWithStaleMeta 模拟“engine-state.json 已写为
// interrupted/needs-human、meta.json 仍停在旧 queued/running”的部分写回现场，验证 true 重开幂等对账：
// 不改写 already-interrupted 状态，但把陈旧 meta 补齐为 interrupted/needs-human；再次重开不重复写 feed。
func TestDisableAutoResumeQueuedReconcilesInterruptedStateWithStaleMeta(t *testing.T) {
	root, _, runID := setupP3dQueuedDependencyFixture(t)
	statePath := filepath.Join(root, "runs", runID, "engine-state.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("读取 engine-state.json: %v", err)
	}
	var pr persistedRun
	if err := json.Unmarshal(raw, &pr); err != nil || pr.Run == nil {
		t.Fatalf("解析 engine-state.json: err=%v", err)
	}
	step := pr.Run.Steps[p3dQueuedStepID]
	if step == nil || step.Status != StepQueued {
		t.Fatalf("前置：engine-state 应为 queued: %+v", step)
	}
	// 模拟上次 true 重开已把业务状态写进 engine-state.json，但 meta.json 写失败未更新。
	step.Status = StepInterrupted
	step.Reason = p3dInterruptedBody
	pr.Run.NeedsHuman = true
	pr.Run.Reason = "重启后禁用自动恢复排队步骤：历史 queued 步骤已转为 interrupted 交人工处理，不自动运行"
	pr.Run.State = "needs-human"
	written, err := json.MarshalIndent(&pr, "", "  ")
	if err != nil {
		t.Fatalf("编码模拟 engine-state: %v", err)
	}
	if err := os.WriteFile(statePath, append(written, '\n'), 0o600); err != nil {
		t.Fatalf("写入模拟 engine-state: %v", err)
	}

	probe, err := store.Open(root)
	if err != nil {
		t.Fatalf("探查 store.Open: %v", err)
	}
	oldMeta, err := probe.LoadMeta(runID)
	if err != nil {
		t.Fatalf("探查 LoadMeta: %v", err)
	}
	if oldMeta.StepStates[p3dQueuedStepID] != StepQueued || oldMeta.NeedsHuman || oldMeta.State == "needs-human" {
		_ = probe.Close()
		t.Fatalf("前置：meta 应为旧 queued/running 状态: state=%q needsHuman=%v steps=%v", oldMeta.State, oldMeta.NeedsHuman, oldMeta.StepStates)
	}
	if err := probe.Close(); err != nil {
		t.Fatalf("关闭探查 store: %v", err)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("重开 store: %v", err)
	}
	runner2 := &scriptedRunner{}
	e2, err := NewEngine(Config{Store: st2, Runner: runner2, MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		_ = st2.Close()
		t.Fatalf("应允许重开并自愈陈旧 meta，实际错误: %v", err)
	}
	if len(runner2.snapshotCalls()) != 0 {
		t.Fatalf("对账重开不得启动 Runner，实际调用 %+v", runner2.snapshotCalls())
	}
	proj := e2.Projection()
	if got := stepByID(proj, runID, p3dQueuedStepID); got.Status != StepInterrupted || !strings.Contains(got.Reason, "原状态 queued") {
		t.Fatalf("重开后已中断步骤状态/原因应保持: %+v", got)
	}
	if !proj.Runs[runID].NeedsHuman || !strings.Contains(proj.Runs[runID].Reason, "禁用自动恢复") {
		t.Fatalf("重开后 run 应保持 needs-human/原因: %+v", proj.Runs[runID])
	}
	meta, err := st2.LoadMeta(runID)
	if err != nil {
		t.Fatalf("自愈后 LoadMeta: %v", err)
	}
	if meta.StepStates[p3dQueuedStepID] != StepInterrupted || !meta.NeedsHuman || meta.State != "needs-human" {
		t.Fatalf("true 重开应把陈旧 meta 对账为 interrupted/needs-human: state=%q needsHuman=%v steps=%v", meta.State, meta.NeedsHuman, meta.StepStates)
	}
	persisted := readPersistedRunP3d(t, st2, runID)
	if s := persisted.Steps[p3dQueuedStepID]; s == nil || s.Status != StepInterrupted || s.Reason != p3dInterruptedBody {
		t.Fatalf("自愈重写不得丢失 engine-state 的中断状态/原因: %+v", s)
	}
	if !persisted.NeedsHuman || !strings.Contains(persisted.Reason, "禁用自动恢复") {
		t.Fatalf("自愈重写不得丢失 run needs-human/原因: %+v", persisted)
	}
	msgs := readFeedProduction(t, st2, runID)
	if n := countFeedIDP3d(msgs, p3dQueuedFeedID); n != 1 {
		t.Fatalf("已是 interrupted 的步骤重开应补 1 条 system 说明: %d ids=%v", n, feedMessageIDs(msgs))
	}
	if err := e2.Close(); err != nil {
		t.Fatalf("关闭 Engine 2: %v", err)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("关闭 Store 2: %v", err)
	}

	// 再次重开：meta 已一致，状态/feed 稳定，不重复追加。
	st3, err := store.Open(root)
	if err != nil {
		t.Fatalf("再次重开 store: %v", err)
	}
	defer st3.Close()
	runner3 := &scriptedRunner{}
	e3, err := NewEngine(Config{Store: st3, Runner: runner3, MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("再次 true 重开: %v", err)
	}
	defer e3.Close()
	if got := stepByID(e3.Projection(), runID, p3dQueuedStepID); got.Status != StepInterrupted {
		t.Fatalf("再次重开应保持 interrupted: %+v", got)
	}
	if len(runner3.snapshotCalls()) != 0 {
		t.Fatalf("再次重开不得启动 Runner，实际调用 %+v", runner3.snapshotCalls())
	}
	meta3, err := st3.LoadMeta(runID)
	if err != nil || meta3.StepStates[p3dQueuedStepID] != StepInterrupted || !meta3.NeedsHuman || meta3.State != "needs-human" {
		t.Fatalf("再次重开后 meta 应保持对账结果: state=%q needsHuman=%v steps=%v err=%v", meta3.State, meta3.NeedsHuman, meta3.StepStates, err)
	}
	if n := countFeedIDP3d(readFeedProduction(t, st3, runID), p3dQueuedFeedID); n != 1 {
		t.Fatalf("再次重开不得重复追加/冲突: %d", n)
	}
}

// TestDisableAutoResumeQueuedLeavesFinishedRunQueuedStepUntouched 验证 finished run 中残留的 queued
// 步骤不参与“禁用自动恢复”转换：不改成 interrupted、不设 NeedsHuman、不写人工 feed；入队整体跳过。
func TestDisableAutoResumeQueuedLeavesFinishedRunQueuedStepUntouched(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	const (
		runID  = "run-p3d-finished-queued"
		stepID = "step-p3d-finished-queued"
	)
	if err := st.CreateRun(runID, store.Meta{
		RunID: runID, State: "finished", StepStates: map[string]string{stepID: StepQueued},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	writePersistedRunForRecovery(t, st, RunState{
		ID: runID, SessionID: "sess-p3d-finished-queued", State: "finished", Finished: true,
		Steps: map[string]*Step{
			stepID: {StepSpec: StepSpec{ID: stepID, RunID: runID, MemberID: "coder.c1", Kind: StepKindInitial}, Status: StepQueued},
		},
		StepOrder: []string{stepID},
	})
	if err := st.Close(); err != nil {
		t.Fatalf("关闭准备用 store: %v", err)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("重开 store: %v", err)
	}
	defer st2.Close()
	runner := &scriptedRunner{}
	e, err := NewEngine(Config{Store: st2, Runner: runner, MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("NewEngine(true): %v", err)
	}
	defer e.Close()

	proj := e.Projection()
	runProj := proj.Runs[runID]
	if !runProj.Finished || runProj.NeedsHuman || runProj.Reason != "" {
		t.Fatalf("finished run 的残留 queued 不得被改成 needs-human: finished=%v needsHuman=%v reason=%q", runProj.Finished, runProj.NeedsHuman, runProj.Reason)
	}
	if got := stepByID(proj, runID, stepID); got.Status != StepQueued || got.Reason != "" {
		t.Fatalf("finished run 的 queued 步骤应保持原状，实际 %+v", got)
	}
	if proj.State != "finished" {
		t.Fatalf("投影状态应保持 finished，实际 %q", proj.State)
	}
	if calls := runner.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("finished+queued 不得被自动准入，实际调用 %+v", calls)
	}
	if q := len(e.queue); q != 0 {
		t.Fatalf("true 重开必须整体跳过入队：finished run 的 queued 步骤不应进入调度队列，实际 %d 条", q)
	}
	persisted := readPersistedRunP3d(t, st2, runID)
	if s := persisted.Steps[stepID]; s == nil || s.Status != StepQueued || persisted.NeedsHuman || persisted.Reason != "" {
		t.Fatalf("engine-state 不应被改写: %+v / run=%+v", s, persisted)
	}
	meta, err := st2.LoadMeta(runID)
	if err != nil {
		t.Fatalf("LoadMeta: %v", err)
	}
	if meta.State != "finished" || meta.NeedsHuman || meta.StepStates[stepID] != StepQueued {
		t.Fatalf("meta 不应被改写: state=%q needsHuman=%v steps=%v", meta.State, meta.NeedsHuman, meta.StepStates)
	}
	if msgs := readFeedProduction(t, st2, runID); len(msgs) != 0 {
		t.Fatalf("finished+queued 不应写人工中断 feed: %v", feedMessageIDs(msgs))
	}
}

// TestDisableAutoResumeQueuedMixedInterruptedReasonIsStable 验证同一 run 同时含 running 与 queued
// 步骤时，true 重开多次得到稳定、同时保留两类事实的 Run.Reason；已有非空具体原因不被覆盖。
func TestDisableAutoResumeQueuedMixedInterruptedReasonIsStable(t *testing.T) {
	const (
		runningID = "p3d-mix-running"
		queuedID  = "p3d-mix-queued"
	)
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	started := make(chan struct{}, 1)
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == runningID {
			started <- struct{}{}
			select {
			case <-gate:
			case <-ctx.Done():
				return StepResult{WriteState: WriteUnknown}, ctx.Err()
			}
		}
		return StepResult{SessionID: spec.BackendSessionID, WriteState: WriteWritten, Delivered: true}, nil
	})
	e, _, runID := startTestEngine(t, st, runner)
	if _, err := e.Submit(Command{
		ID: "p3d-mix-submit-running", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: runningID, MemberID: "coder.c1",
			Cwd: t.TempDir(), Owns: []string{"internal/mix-running"}, Prompt: "occupy coder.c1",
		}),
	}); err != nil {
		t.Fatalf("提交 running 步骤: %v", err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("running 步骤未启动")
	}
	if _, err := e.Submit(Command{
		ID: "p3d-mix-submit-queued", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: queuedID, MemberID: "coder.c1",
			Cwd: t.TempDir(), Owns: []string{"internal/mix-queued"}, Prompt: "wait for coder.c1",
		}),
	}); err != nil {
		t.Fatalf("提交 queued 步骤: %v", err)
	}
	pre := e.Projection()
	if got := stepByID(pre, runID, runningID).Status; got != StepRunning {
		t.Fatalf("前置：%s 应为 running，实际 %s", runningID, got)
	}
	if got := stepByID(pre, runID, queuedID); got.Status != StepQueued || got.Reason == "" {
		t.Fatalf("前置：%s 应为 queued 且带等待原因，实际 %+v", queuedID, got)
	}
	// 先停 loop 再放行阻塞 Runner，保留“running + queued”的持久化现场。
	if err := e.Close(); err != nil {
		t.Fatalf("关闭 Engine 1: %v", err)
	}
	release()
	if err := st.Close(); err != nil {
		t.Fatalf("关闭 Store 1: %v", err)
	}

	statePath := filepath.Join(root, "runs", runID, "engine-state.json")
	origState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("读取原始 engine-state: %v", err)
	}
	var origPR persistedRun
	if err := json.Unmarshal(origState, &origPR); err != nil || origPR.Run == nil {
		t.Fatalf("解析原始 engine-state: err=%v", err)
	}
	if s := origPR.Run.Steps[runningID]; s == nil || s.Status != StepRunning {
		t.Fatalf("前置：engine-state 的 %s 应为 running: %+v", runningID, s)
	}
	if s := origPR.Run.Steps[queuedID]; s == nil || s.Status != StepQueued {
		t.Fatalf("前置：engine-state 的 %s 应为 queued: %+v", queuedID, s)
	}
	if origPR.Run.Reason != "" {
		t.Fatalf("前置：原始 run 无既有 Reason，实际 %q", origPR.Run.Reason)
	}

	reasons := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		if err := os.WriteFile(statePath, origState, 0o600); err != nil {
			t.Fatalf("第 %d 次恢复原始 engine-state: %v", i, err)
		}
		sti, err := store.Open(root)
		if err != nil {
			t.Fatalf("第 %d 次 store.Open: %v", i, err)
		}
		runneri := &scriptedRunner{}
		ei, err := NewEngine(Config{Store: sti, Runner: runneri, MaxRounds: 3, DisableAutoResumeQueued: true})
		if err != nil {
			_ = sti.Close()
			t.Fatalf("第 %d 次 true 重开: %v", i, err)
		}
		pi := ei.Projection()
		runi := pi.Runs[runID]
		if !runi.NeedsHuman || runi.Reason == "" {
			_ = ei.Close()
			_ = sti.Close()
			t.Fatalf("第 %d 次重开 run 应 needs-human 且有原因: %+v", i, runi)
		}
		if got := stepByID(pi, runID, runningID).Status; got != StepInterrupted {
			_ = ei.Close()
			_ = sti.Close()
			t.Fatalf("第 %d 次重开 running 应转 interrupted，实际 %s", i, got)
		}
		if got := stepByID(pi, runID, queuedID).Status; got != StepInterrupted {
			_ = ei.Close()
			_ = sti.Close()
			t.Fatalf("第 %d 次重开 queued 应转 interrupted，实际 %s", i, got)
		}
		if calls := runneri.snapshotCalls(); len(calls) != 0 {
			_ = ei.Close()
			_ = sti.Close()
			t.Fatalf("第 %d 次重开不得启动 Runner，实际调用 %+v", i, calls)
		}
		reasons = append(reasons, runi.Reason)
		if err := ei.Close(); err != nil {
			t.Fatalf("第 %d 次关闭 Engine: %v", i, err)
		}
		if err := sti.Close(); err != nil {
			t.Fatalf("第 %d 次关闭 Store: %v", i, err)
		}
	}
	for i, r := range reasons {
		if r != reasons[0] {
			t.Fatalf("混合 running+queued 的 Run.Reason 必须与 map 遍历顺序无关: #0=%q #%d=%q", reasons[0], i, r)
		}
	}
	if !strings.Contains(reasons[0], "未完成") || !strings.Contains(reasons[0], "排队") {
		t.Fatalf("混合状态的 Reason 应同时保留“未完成”与“排队”事实: %q", reasons[0])
	}

	// 已有非空具体原因（如合并/审阅原因）时不得被一般的重启原因覆盖。
	var copyPR persistedRun
	rawCopy, err := json.Marshal(&origPR)
	if err != nil {
		t.Fatalf("复制原始 engine-state: %v", err)
	}
	if err := json.Unmarshal(rawCopy, &copyPR); err != nil {
		t.Fatalf("解析复制 engine-state: %v", err)
	}
	const existingReason = "既有具体原因：合并冲突待人工处理"
	copyPR.Run.Reason = existingReason
	existingBytes, err := json.MarshalIndent(&copyPR, "", "  ")
	if err != nil {
		t.Fatalf("编码既有原因 engine-state: %v", err)
	}
	if err := os.WriteFile(statePath, append(existingBytes, '\n'), 0o600); err != nil {
		t.Fatalf("写入既有原因 engine-state: %v", err)
	}
	sts, err := store.Open(root)
	if err != nil {
		t.Fatalf("既有原因重开 store: %v", err)
	}
	es, err := NewEngine(Config{Store: sts, Runner: &scriptedRunner{}, MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		_ = sts.Close()
		t.Fatalf("既有原因 true 重开: %v", err)
	}
	if got := es.Projection().Runs[runID].Reason; got != existingReason {
		_ = es.Close()
		_ = sts.Close()
		t.Fatalf("既有非空 Run.Reason 不应被覆盖: got=%q want=%q", got, existingReason)
	}
	if err := es.Close(); err != nil {
		t.Fatalf("关闭既有原因 Engine: %v", err)
	}
	if err := sts.Close(); err != nil {
		t.Fatalf("关闭既有原因 Store: %v", err)
	}
}

// TestDisableAutoResumeQueuedSyncsQueuedPackageStep 验证带 WorkPackageID 的普通（非打回）queued
// 步骤转 interrupted 时所属包同步归约为 needs-human + 明确原因，ActiveStepID 指向该中断步骤；
// 未受影响的其它包保持不变。
func TestDisableAutoResumeQueuedSyncsQueuedPackageStep(t *testing.T) {
	root := t.TempDir()
	st1, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	runner1 := &scriptedRunner{}
	e1, _, runID := startTestEngine(t, st1, runner1)
	if _, err := e1.Submit(Command{
		ID: "p3d-pkg-sync-submit", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID,
			Packages: []agent.WorkPackage{
				{ID: "WP-DEP", Goal: "dependency", Owns: []string{"internal/dep"}, Assignee: "coder.c1"},
				{ID: "WP-WAIT", Goal: "waits for dep", Owns: []string{"internal/wait-pkg"}, Assignee: "coder.c2", Depends: []string{"WP-DEP"}},
			},
		}),
	}); err != nil {
		t.Fatalf("提交工作包: %v", err)
	}
	waitCond(t, 5*time.Second, "WP-DEP 初始步骤完成并等待审阅", func() bool {
		return pkgFromProj(e1.Projection(), runID, "WP-DEP").Status == PkgAwaitingReview
	})
	waitProj := e1.Projection()
	waitPkg := pkgFromProj(waitProj, runID, "WP-WAIT")
	if waitPkg.Status != PkgRunning || waitPkg.ActiveStepID == "" {
		t.Fatalf("前置：WP-WAIT 应为 running 且带 ActiveStepID: %+v", waitPkg)
	}
	waitStepID := waitPkg.ActiveStepID
	if got := stepByID(waitProj, runID, waitStepID); got.Status != StepQueued || got.WorkPackageID != "WP-WAIT" {
		t.Fatalf("前置：WP-WAIT 的步骤应为 queued 包步骤: %+v", got)
	}
	if err := e1.Close(); err != nil {
		t.Fatalf("关闭 Engine 1: %v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("关闭 Store 1: %v", err)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("重开 store: %v", err)
	}
	defer st2.Close()
	runner2 := &scriptedRunner{}
	e2, err := NewEngine(Config{Store: st2, Runner: runner2, MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("NewEngine(true): %v", err)
	}
	defer e2.Close()
	proj := e2.Projection()
	if got := stepByID(proj, runID, waitStepID); got.Status != StepInterrupted {
		t.Fatalf("WP-WAIT 的 queued 步骤应转 interrupted: %+v", got)
	}
	pkg := pkgFromProj(proj, runID, "WP-WAIT")
	if pkg.Status != PkgNeedsHuman {
		t.Fatalf("WP-WAIT 包应同步为 needs-human，实际 %q（reason=%q）", pkg.Status, pkg.Reason)
	}
	for _, want := range []string{waitStepID, "queued", "人工"} {
		if !strings.Contains(pkg.Reason, want) {
			t.Fatalf("WP-WAIT 包原因应含 %q，实际 %q", want, pkg.Reason)
		}
	}
	if pkg.ActiveStepID != waitStepID {
		t.Fatalf("WP-WAIT.ActiveStepID 应保持指向该中断步骤 %s，实际 %q", waitStepID, pkg.ActiveStepID)
	}
	if pkg.PendingRework != nil {
		t.Fatalf("非打回包的 PendingRework 应保持为空: %+v", pkg.PendingRework)
	}
	if dep := pkgFromProj(proj, runID, "WP-DEP"); dep.Status != PkgAwaitingReview {
		t.Fatalf("未受影响的 WP-DEP 包不应被改动，实际 %q（reason=%q）", dep.Status, dep.Reason)
	}
	if len(runner2.snapshotCalls()) != 0 {
		t.Fatalf("true 重开不得启动 Runner，实际调用 %+v", runner2.snapshotCalls())
	}
	persisted := readPersistedRunP3d(t, st2, runID)
	pp := persisted.Packages["WP-WAIT"]
	if pp == nil || pp.Status != PkgNeedsHuman || pp.ActiveStepID != waitStepID || !strings.Contains(pp.Reason, waitStepID) {
		t.Fatalf("engine-state 中 WP-WAIT 包状态应已同步: %+v", pp)
	}
	meta, err := st2.LoadMeta(runID)
	if err != nil {
		t.Fatalf("LoadMeta: %v", err)
	}
	if meta.StepStates[waitStepID] != StepInterrupted || !meta.NeedsHuman || meta.State != "needs-human" {
		t.Fatalf("meta 应写回 interrupted/needs-human: state=%q needsHuman=%v steps=%v", meta.State, meta.NeedsHuman, meta.StepStates)
	}
}

// TestDisableAutoResumeQueuedSyncsQueuedReworkPackageState 复现 queued rework → interrupted：
// 包必须从 reworking 归约为 needs-human + 明确原因，PendingRework 清空（不再指旧 StepID，不消耗
// 打回轮次），ActiveStepID 保留为该中断步骤；Runner 不启动。沿用既有 hardening 夹具思路。
func TestDisableAutoResumeQueuedSyncsQueuedReworkPackageState(t *testing.T) {
	const (
		pkgID    = "WP-RW-P3D"
		busyID   = "p3d-busy"
		busyOwns = "internal/busy"
	)
	root := t.TempDir()
	st1, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	started := make(chan struct{}, 1)
	runner1 := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == busyID {
			started <- struct{}{}
			select {
			case <-gate:
			case <-ctx.Done():
				return StepResult{WriteState: WriteUnknown}, ctx.Err()
			}
		}
		return StepResult{SessionID: spec.BackendSessionID, WriteState: WriteWritten, Delivered: true}, nil
	})
	e1, _, runID := startTestEngine(t, st1, runner1)
	if _, err := e1.Submit(Command{
		ID: "p3d-rw-packages", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID,
			Packages: []agent.WorkPackage{{
				ID: pkgID, Goal: "queued rework", Owns: []string{"internal/rw-p3d"}, Assignee: "coder.c1",
			}},
			Worktrees: map[string]string{pkgID: t.TempDir()},
		}),
	}); err != nil {
		t.Fatalf("提交工作包: %v", err)
	}
	waitCond(t, 5*time.Second, pkgID+" 初始步骤完成并等待审阅", func() bool {
		return pkgFromProj(e1.Projection(), runID, pkgID).Status == PkgAwaitingReview
	})
	// 占用 coder.c1，使随后 blocker 审阅派生的打回只能 queued。
	if _, err := e1.Submit(Command{
		ID: "p3d-rw-busy-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: busyID, MemberID: "coder.c1",
			Cwd: t.TempDir(), Owns: []string{busyOwns}, Prompt: "occupy coder.c1",
		}),
	}); err != nil {
		t.Fatalf("提交占用步骤: %v", err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("占用 coder.c1 的步骤未启动")
	}
	submitReview(t, e1, runID, pkgID, "reviewer.main", "p3d-rw-fail-1", blockerReviewJSON("B-P3D-1"))

	pre := e1.Projection()
	prePkg := pkgFromProj(pre, runID, pkgID)
	if prePkg.Status != PkgReworking || prePkg.PendingRework == nil || prePkg.ActiveStepID == "" {
		t.Fatalf("前置：queued 打回应让包处于 reworking 且 PendingRework 非空: %+v", prePkg)
	}
	reworkID := prePkg.ActiveStepID
	if prePkg.PendingRework.StepID != reworkID {
		t.Fatalf("前置：PendingRework.StepID=%q 应指向 ActiveStepID=%q", prePkg.PendingRework.StepID, reworkID)
	}
	preStep := stepByID(pre, runID, reworkID)
	if preStep.Kind != StepKindRework || preStep.Status != StepQueued || preStep.WorkPackageID != pkgID {
		t.Fatalf("前置：应是 queued 的包打回步骤: %+v", preStep)
	}
	preRounds := prePkg.ReworkRounds
	// 先停 loop 再放行阻塞 Runner，保留“running busy + queued rework”的持久化现场。
	if err := e1.Close(); err != nil {
		t.Fatalf("关闭 Engine 1: %v", err)
	}
	release()
	if err := st1.Close(); err != nil {
		t.Fatalf("关闭 Store 1: %v", err)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("重开 store: %v", err)
	}
	defer st2.Close()
	runner2 := &scriptedRunner{}
	e2, err := NewEngine(Config{Store: st2, Runner: runner2, MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("NewEngine(true): %v", err)
	}
	defer e2.Close()
	proj := e2.Projection()
	if got := stepByID(proj, runID, reworkID); got.Status != StepInterrupted || !strings.Contains(got.Reason, "禁用自动恢复") {
		t.Fatalf("queued 打回步骤应转 interrupted 并写明原因: %+v", got)
	}
	pkg := pkgFromProj(proj, runID, pkgID)
	if pkg.Status != PkgNeedsHuman {
		t.Fatalf("打回包应从 reworking 归约为 needs-human，实际 %q（reason=%q）", pkg.Status, pkg.Reason)
	}
	for _, want := range []string{reworkID, "rework", "queued", "人工"} {
		if !strings.Contains(pkg.Reason, want) {
			t.Fatalf("打回包原因应含 %q，实际 %q", want, pkg.Reason)
		}
	}
	if pkg.PendingRework != nil {
		t.Fatalf("queued 打回中断后 PendingRework 必须清空（不得再指旧 StepID 阻塞 rework.retry）: %+v", pkg.PendingRework)
	}
	if pkg.ActiveStepID != reworkID {
		t.Fatalf("ActiveStepID 应保留为该中断步骤 %s，实际 %q", reworkID, pkg.ActiveStepID)
	}
	if pkg.ReworkRounds != preRounds {
		t.Fatalf("未启动的排队打回不得消耗打回轮次: before=%d after=%d", preRounds, pkg.ReworkRounds)
	}
	if pkg.RetryableRework {
		t.Fatalf("run 已 needs-human 时不得把旧 queued 打回标为 RetryableRework（否则 retry.rework 派生永远无法准入的 queued 打回）: %+v", pkg)
	}
	if len(pkg.LastIssues) == 0 || pkg.ReviewMember != "reviewer.main" {
		t.Fatalf("审阅意见/审阅成员应保留: lastIssues=%+v reviewMember=%q", pkg.LastIssues, pkg.ReviewMember)
	}
	if !proj.Runs[runID].NeedsHuman {
		t.Fatalf("run 应 needs-human: %+v", proj.Runs[runID])
	}
	if calls := runner2.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("true 重开不得启动旧 queued 打回，实际调用 %+v", calls)
	}

	persisted := readPersistedRunP3d(t, st2, runID)
	pp := persisted.Packages[pkgID]
	if pp == nil || pp.Status != PkgNeedsHuman || pp.PendingRework != nil || pp.ActiveStepID != reworkID ||
		pp.ReworkRounds != preRounds || !strings.Contains(pp.Reason, reworkID) {
		t.Fatalf("engine-state 中打回包应同步为 needs-human/清空 PendingRework/保留 ActiveStepID: %+v", pp)
	}
	if ps := persisted.Steps[reworkID]; ps == nil || ps.Status != StepInterrupted {
		t.Fatalf("engine-state 中打回步骤应为 interrupted: %+v", ps)
	}
	meta, err := st2.LoadMeta(runID)
	if err != nil {
		t.Fatalf("LoadMeta: %v", err)
	}
	if meta.StepStates[reworkID] != StepInterrupted || !meta.NeedsHuman || meta.State != "needs-human" {
		t.Fatalf("meta 应写回 interrupted/needs-human: state=%q needsHuman=%v steps=%v", meta.State, meta.NeedsHuman, meta.StepStates)
	}
	if msg := feedMessageByID(t, readFeedProduction(t, st2, runID), "feed-system-step-interrupted-"+reworkID); msg.Author != AuthorSystem || !strings.Contains(msg.Body, "原状态 queued") {
		t.Fatalf("旧 queued 打回应有确定性 system 中断说明: %+v", msg)
	}
}
