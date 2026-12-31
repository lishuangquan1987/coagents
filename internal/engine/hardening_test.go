package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// TestEngineHardeningRejectedCommandsDoNotEnterLedgerOrAdvanceVersion
// 固化拒绝命令不占幂等键、不推进版本，且已接受命令的重复提交不改状态。
func TestEngineHardeningRejectedCommandsDoNotEnterLedgerOrAdvanceVersion(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		<-gate
		return StepResult{SessionID: spec.BackendSessionID, WriteState: WriteWritten, Delivered: true}, nil
	}
	e, sid, runID := startTestEngine(t, st, runner)

	badID := "hardening-bad-kind"
	_, err = e.Submit(Command{ID: badID, RunID: runID, Kind: "not-a-command"})
	if !errors.Is(err, ErrBadCommand) {
		t.Fatalf("未知命令应返回 ErrBadCommand，实际 %v", err)
	}
	before := e.Projection().Runs[runID].Version
	valid := Command{
		ID: badID, RunID: runID, SessionID: sid, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-step", MemberID: "coder.c1",
			Cwd: t.TempDir(), Owns: []string{"internal/h"}, Prompt: "work",
		}),
	}
	res, err := e.Submit(valid)
	if err != nil || !res.Accepted {
		t.Fatalf("被拒绝的坏命令不应占用 ID，实际 res=%+v err=%v", res, err)
	}
	waitCond(t, 2*time.Second, "有效步骤启动", func() bool {
		return stepByID(e.Projection(), runID, "h-step").Status == StepRunning
	})
	afterAccept := e.Projection().Runs[runID].Version
	if afterAccept <= before {
		t.Fatalf("接受命令应推进 run 版本：before=%d after=%d", before, afterAccept)
	}
	dup, err := e.Submit(valid)
	if err != nil || !dup.Duplicate || dup.StepID != "h-step" {
		t.Fatalf("同 ID 同内容重放应返回原结果，实际 res=%+v err=%v", dup, err)
	}
	if got := e.Projection().Runs[runID].Version; got != afterAccept {
		t.Fatalf("幂等重放不得再次推进版本：want=%d got=%d", afterAccept, got)
	}

	conflictID := "hardening-conflict"
	conflict := Command{
		ID: conflictID, RunID: runID, Kind: CmdSubmitStep, ExpectedVersion: afterAccept + 100,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-conflict", MemberID: "coder.c2",
			Cwd: t.TempDir(), Owns: []string{"internal/c"}, Prompt: "conflict",
		}),
	}
	if _, err := e.Submit(conflict); !errors.Is(err, ErrConflict) {
		t.Fatalf("错误 ExpectedVersion 应返回 ErrConflict，实际 %v", err)
	}
	if got := e.Projection().Runs[runID].Version; got != afterAccept {
		t.Fatalf("版本冲突命令不得推进版本：want=%d got=%d", afterAccept, got)
	}
	conflict.ExpectedVersion = 0
	if res, err := e.Submit(conflict); err != nil || !res.Accepted {
		t.Fatalf("冲突拒绝不应占用 ID，修正后应被接受，实际 res=%+v err=%v", res, err)
	}
}

// TestEngineHardeningMissingManifestBecomesUnknownBarrier 验证没有 ActionPlan/owns 时不会被当成空写域。
func TestEngineHardeningMissingManifestBecomesUnknownBarrier(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()
	started := make(chan struct{}, 1)
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == "h-unknown" {
			started <- struct{}{}
			<-gate
		}
		return StepResult{SessionID: spec.BackendSessionID, WriteState: WriteWritten, Delivered: true}, nil
	}
	e, _, runID := startTestEngine(t, st, runner)
	unknownDir, knownDir := t.TempDir(), t.TempDir()
	_, err = e.Submit(Command{
		ID: "h-unknown-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-unknown", MemberID: "coder.c1",
			Cwd: unknownDir, Worktree: unknownDir, Prompt: "no manifest",
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("无 ActionPlan 步骤未曾启动")
	}
	unknown := stepByID(e.Projection(), runID, "h-unknown")
	if unknown.ActionPlan.WriteKeys.Complete {
		t.Fatalf("无 manifest 的步骤不得被赋予完整写域: %+v", unknown.ActionPlan.WriteKeys)
	}
	_, err = e.Submit(Command{
		ID: "h-known-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-known", MemberID: "coder.c2",
			Cwd: knownDir, Worktree: knownDir, Owns: []string{"internal/known"}, Prompt: "known writer",
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	known := stepByID(e.Projection(), runID, "h-known")
	if known.Status != StepQueued || !strings.Contains(known.Reason, "Unknown") {
		t.Fatalf("未知写域屏障必须阻止其它写者并行，实际 status=%s reason=%s", known.Status, known.Reason)
	}
	time.Sleep(100 * time.Millisecond)
	if calls := runner.snapshotCalls(); len(calls) != 1 {
		t.Fatalf("Unknown 屏障下只允许先启动的步骤运行，runner 调用 %d 次", len(calls))
	}
}

// TestEngineHardeningCancelPreservesKnownScopeOnly 固化取消未证实停止时只锁真实写键，不扩大成 Unknown 通配。
func TestEngineHardeningCancelPreservesKnownScopeOnly(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cancelCh := make(chan struct{})
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == "h-cancel" {
			<-cancelCh
			return StepResult{Err: errors.New("cancelled while writing"), WriteState: WriteUnknown}, nil
		}
		return StepResult{SessionID: spec.BackendSessionID, WriteState: WriteWritten, Delivered: true}, nil
	}
	e, _, runID := startTestEngine(t, st, runner)
	if _, err := e.Submit(Command{
		ID: "h-cancel-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-cancel", MemberID: "coder.c1",
			Cwd: t.TempDir(), Owns: []string{"internal/cancel"}, Prompt: "work",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "准备取消的步骤运行", func() bool {
		return stepByID(e.Projection(), runID, "h-cancel").Status == StepRunning
	})
	if _, err := e.Cancel(runID, "h-cancel", "h-cancel-command"); err != nil {
		t.Fatal(err)
	}
	close(cancelCh)
	waitCond(t, 2*time.Second, "未证实停止的步骤进入 cancelled", func() bool {
		return stepByID(e.Projection(), runID, "h-cancel").Status == StepCancelled
	})
	cancelled := stepByID(e.Projection(), runID, "h-cancel")
	if !cancelled.CancelRequested || cancelled.WriteState == WriteWritten || cancelled.WriteState == WriteNone {
		t.Fatalf("取消步骤应保留取消标记与未知写入状态: %+v", cancelled)
	}
	if !strings.Contains(cancelled.Err, "cancelled while writing") {
		t.Fatalf("取消步骤不得吞掉具体取消错误: %q", cancelled.Err)
	}
	tombstones, err := e.st.OpenTombstones(runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ts := range tombstones {
		if ts.ID == scopeIntentID(&cancelled) && ts.DomainKind == "unknown" {
			t.Fatalf("完整写域取消不得产生 Unknown 通配墓碑: %+v", ts)
		}
	}
	if _, err := e.Submit(Command{
		ID: "h-disjoint-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-disjoint", MemberID: "coder.c2",
			Cwd: t.TempDir(), Owns: []string{"internal/disjoint"}, Prompt: "other",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "取消未证实不阻断其它成员的不相交写者", func() bool {
		return stepByID(e.Projection(), runID, "h-disjoint").Status == StepDone
	})
}

// TestEngineHardeningQueuedStepSurvivesReopen 验证排队步骤与冻结规则经新 store/Engine 重开仍由依赖门控，并在依赖发布后准入。
func TestEngineHardeningQueuedStepSurvivesReopen(t *testing.T) {
	root := t.TempDir()
	st1, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runner1 := &scriptedRunner{}
	e1, sid, runID := startTestEngine(t, st1, runner1)
	digest := e1.Projection().Sessions[sid].RulesDigest
	if _, err := e1.Submit(Command{
		ID: "h-packages", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID, QueueOnly: true,
			Packages: []agent.WorkPackage{{ID: "DEP", Goal: "dependency", Owns: []string{"internal/dep"}, Assignee: "coder.c1"}},
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e1.Submit(Command{
		ID: "h-queued", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-waiting", MemberID: "coder.c2",
			Cwd: t.TempDir(), Owns: []string{"internal/waiting"}, Depends: []string{"DEP"}, Prompt: "wait",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	queued := stepByID(e1.Projection(), runID, "h-waiting")
	if queued.Status != StepQueued || !strings.Contains(queued.Reason, "DEP") {
		t.Fatalf("未发布依赖应让步骤保持 queued，实际 status=%s reason=%s", queued.Status, queued.Reason)
	}
	if err := e1.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	runner2 := &scriptedRunner{}
	e2, err := NewEngine(Config{Store: st2, Runner: runner2, MaxRounds: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	restored := e2.Projection()
	if restored.Sessions[sid].RulesDigest != digest {
		t.Fatalf("重开后冻结规则摘要变化：want=%s got=%s", digest, restored.Sessions[sid].RulesDigest)
	}
	if stepByID(restored, runID, "h-waiting").Status != StepQueued {
		t.Fatalf("重开后排队步骤状态丢失: %+v", stepByID(restored, runID, "h-waiting"))
	}
	if len(runner2.snapshotCalls()) != 0 {
		t.Fatal("重开不得自动重跑或越过依赖启动排队步骤")
	}
	submitReview(t, e2, runID, "DEP", "reviewer.main", "h-dep-pass", passReviewJSON())
	if _, err := e2.Submit(Command{
		ID: "h-dep-publish", RunID: runID, Kind: CmdPublishPackage,
		Payload: mustJSON(PublishPayload{RunID: runID, PackageID: "DEP", MergeCommit: "sha-DEP", Confirmed: true}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "依赖发布后恢复的排队步骤得到准入", func() bool {
		return stepByID(e2.Projection(), runID, "h-waiting").Status == StepDone
	})
	calls := runner2.snapshotCalls()
	if len(calls) != 1 || calls[0].ID != "h-waiting" {
		t.Fatalf("恢复后仅应运行原排队步骤一次，实际调用 %+v", calls)
	}
}

type hardeningCaptureAgent struct {
	got agent.Request
}

// TestEngineHardeningContinueDoesNotForgeEmptyWriteScope 固化 session.continue 没有受信计划时的保守写域。
func TestEngineHardeningContinueDoesNotForgeEmptyWriteScope(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()
	started := make(chan struct{}, 1)
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == "h-writer" {
			started <- struct{}{}
			<-gate
		}
		return StepResult{SessionID: spec.BackendSessionID, WriteState: WriteWritten, Delivered: true}, nil
	}
	e, sid, runID := startTestEngine(t, st, runner)
	if _, err := e.Submit(Command{
		ID: "h-writer-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-writer", MemberID: "coder.c1",
			Cwd: t.TempDir(), Owns: []string{"internal/h-writer"}, Prompt: "write",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("写步骤未启动")
	}
	runsBefore := len(e.Projection().Runs)
	if res, err := e.Submit(Command{
		ID: "h-continue-coder-no-plan", SessionID: sid, Kind: CmdContinue,
		Payload: mustJSON(ContinuePayload{MemberID: "coder.c2", UserInput: "继续对话"}),
	}); err == nil || res.Accepted {
		t.Fatalf("非只读 coder 无受信计划时 continue 必须拒绝: res=%+v err=%v", res, err)
	}
	if got := len(e.Projection().Runs); got != runsBefore {
		t.Fatalf("被拒绝的 continue 不得创建 run: before=%d after=%d", runsBefore, got)
	}
	res, err := e.Submit(Command{
		ID: "h-continue-reviewer", SessionID: sid, Kind: CmdContinue,
		Payload: mustJSON(ContinuePayload{MemberID: "reviewer.main", UserInput: "只读继续对话"}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("只读角色 continue 应被接受排队: res=%+v err=%v", res, err)
	}
	cont := stepByID(e.Projection(), res.RunID, res.StepID)
	if cont.Status != StepQueued || !cont.ActionPlan.WriteKeys.Complete || len(cont.ActionPlan.WriteKeys.Keys) != 0 {
		t.Fatalf("在飞写者旁只读 continue 必须排队且写集为空: %+v", cont)
	}
	plans, err := e.ContinueWithPlan(sid, "受信只读计划", "h-continue-coder-trusted", agent.ActionPlan{
		MemberID: "coder.c2", ID: "trusted-readonly",
		WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "test-trusted-manifest"},
	})
	if err != nil || !plans.Accepted {
		t.Fatalf("带受信无写 ActionPlan 的 coder continue 应接受: res=%+v err=%v", plans, err)
	}
	if got := stepByID(e.Projection(), plans.RunID, plans.StepID); got.Status != StepQueued {
		t.Fatalf("受信计划读域未知时仍须在在飞写者旁排队，实际 %s", got.Status)
	}
	if calls := runner.snapshotCalls(); len(calls) != 1 {
		t.Fatalf("continue 不得在在飞写者旁启动，runner 调用 %d 次", len(calls))
	}
}

// TestEngineHardeningReadOnlyContinueCanBeCancelled 固化只读步骤无写域预留时仍能取消。
func TestEngineHardeningReadOnlyContinueCanBeCancelled(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()
	started := make(chan struct{}, 1)
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		started <- struct{}{}
		<-gate
		return StepResult{SessionID: "readonly-new-session", WriteState: WriteNone, Delivered: true}, nil
	}
	e, sid, _ := startTestEngine(t, st, runner)
	res, err := e.Submit(Command{
		ID: "h-ro-continue", SessionID: sid, Kind: CmdContinue,
		Payload: mustJSON(ContinuePayload{MemberID: "reviewer.main", UserInput: "只读分析"}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("只读 continue 提交失败: res=%+v err=%v", res, err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("只读 continue 未启动")
	}
	cancelled, err := e.Cancel(res.RunID, res.StepID, "h-ro-cancel")
	if err != nil || !cancelled.Accepted {
		t.Fatalf("只读步骤必须可取消: res=%+v err=%v", cancelled, err)
	}
	release()
	waitCond(t, 2*time.Second, "只读步骤进入 cancelled", func() bool {
		return stepByID(e.Projection(), res.RunID, res.StepID).Status == StepCancelled
	})
	step := stepByID(e.Projection(), res.RunID, res.StepID)
	if !step.CancelRequested {
		t.Fatalf("取消标记未保留: %+v", step)
	}
	// 只读 continue 带 outbox 白名单（review.json）时允许且仅允许窄的 outbox 写键预留；
	// 绝不出现 Unknown/通配假写域墓碑。取消与停止证明随既有写键路径工作。
	if ts, ok, terr := e.scopes.Tombstone(scopeIntentID(&step)); terr != nil {
		t.Fatal(terr)
	} else if !ok {
		t.Fatal("带 outbox 白名单的只读 continue 必须持有窄 outbox 写键预留")
	} else {
		if ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
			t.Fatalf("只读步骤预留不得携带 Unknown 域: %+v", ts)
		}
		if len(ts.WriteKeys) == 0 {
			t.Fatalf("只读步骤预留必须仅含 outbox 写键: %+v", ts)
		}
		for _, k := range ts.WriteKeys {
			if !strings.HasPrefix(NormalizeScopePath(k.Resource), ".coagents/outbox/reviewer.main/") {
				t.Fatalf("只读步骤预留只允许 outbox 写键: %v", ts.WriteKeys)
			}
		}
	}
	tombstones, err := e.st.OpenTombstones(res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ts := range tombstones {
		if ts.OwnerRunID == res.RunID {
			t.Fatalf("只读步骤取消不得写通配/Unknown 墓碑: %+v", ts)
		}
	}
	if !e.Projection().Sessions[sid].Bindings["reviewer.main"].Locked {
		t.Fatal("取消后未收到停止证明前应暂锁成员")
	}
	if err := e.EmitStepEvent(StepEvent{
		RunID: res.RunID, StepID: res.StepID, Kind: EvStopFacts, StopFacts: provenStop(),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "完整 StopFacts 解除无写域只读步骤的成员锁", func() bool {
		return !e.Projection().Sessions[sid].Bindings["reviewer.main"].Locked
	})
	if _, err := e.Submit(Command{
		ID: "h-ro-after-stop", RunID: res.RunID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: res.RunID, StepID: "h-ro-next", MemberID: "reviewer.main", Kind: StepKindReview,
			Cwd: t.TempDir(), Prompt: "next readonly action",
			ActionPlan: agent.ActionPlan{
				ID: "h-ro-next-plan", MemberID: "reviewer.main",
				WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "test-readonly"},
			},
		}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "解锁后 reviewer 下一步可执行", func() bool {
		return stepByID(e.Projection(), res.RunID, "h-ro-next").Status == StepDone
	})
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	e2, err := NewEngine(Config{Store: st2, Runner: &scriptedRunner{}, MaxRounds: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	if e2.Projection().Sessions[sid].Bindings["reviewer.main"].Locked {
		t.Fatal("重开后已证停止的成员锁不得恢复为锁定")
	}
}

// TestEngineHardeningStopFactsMustMatchLockOwner 固化其它步骤的停止事实绝不能清掉当前写者的成员锁。
func TestEngineHardeningStopFactsMustMatchLockOwner(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cancelCh := make(chan struct{})
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == "h-lock-a" {
			<-cancelCh
			return StepResult{Err: errors.New("cancelled while writing"), WriteState: WriteUnknown}, nil
		}
		return StepResult{SessionID: spec.BackendSessionID, WriteState: WriteWritten, Delivered: true}, nil
	}
	e, sid, runID := startTestEngine(t, st, runner)
	if _, err := e.Submit(Command{
		ID: "h-lock-a-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-lock-a", MemberID: "coder.c1",
			Cwd: t.TempDir(), Owns: []string{"internal/locked/a"}, Prompt: "writer",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 5*time.Second, "写者运行", func() bool {
		return stepByID(e.Projection(), runID, "h-lock-a").Status == StepRunning
	})
	if _, err := e.Cancel(runID, "h-lock-a", "h-lock-a-cancel"); err != nil {
		t.Fatal(err)
	}
	close(cancelCh)
	waitCond(t, 5*time.Second, "未证实停止的写者进入 cancelled 并锁成员", func() bool {
		return stepByID(e.Projection(), runID, "h-lock-a").Status == StepCancelled &&
			e.Projection().Sessions[sid].Bindings["coder.c1"].Locked
	})
	binding := e.Projection().Sessions[sid].Bindings["coder.c1"]
	if binding.LockedStepID != "h-lock-a" {
		t.Fatalf("成员锁归属必须记录为 h-lock-a，实际 %q", binding.LockedStepID)
	}
	if _, err := e.Submit(Command{
		ID: "h-lock-b-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-lock-b", MemberID: "coder.c1",
			Cwd: t.TempDir(), Prompt: "trusted no-write step",
			ActionPlan: agent.ActionPlan{
				ID: "h-lock-b-plan", MemberID: "coder.c1",
				WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "test-trusted-empty"},
			},
		}),
	}); err != nil {
		t.Fatal(err)
	}
	b := stepByID(e.Projection(), runID, "h-lock-b")
	if b.Status != StepQueued || !strings.Contains(b.Reason, "锁") {
		t.Fatalf("被锁成员的零写步骤必须排队: %+v", b)
	}
	if res, err := e.Cancel(runID, "h-lock-b", "h-lock-b-cancel"); err != nil || res.Status != StepCancelled {
		t.Fatalf("取消从未启动的零写步骤失败: res=%+v err=%v", res, err)
	}
	if err := e.EmitStepEvent(StepEvent{
		RunID: runID, StepID: "h-lock-b", Kind: EvStopFacts, StopFacts: provenStop(),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 5*time.Second, "错误归属的停止事实已归约", func() bool {
		return stepByID(e.Projection(), runID, "h-lock-b").StopFacts != nil
	})
	if !e.Projection().Sessions[sid].Bindings["coder.c1"].Locked {
		t.Fatal("从未启动的 B 的 StopFacts 不得清除 A 的未证实停止成员锁")
	}
	if _, err := e.Submit(Command{
		ID: "h-lock-c-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-lock-c", MemberID: "coder.c1",
			Cwd: t.TempDir(), Owns: []string{"internal/locked/c"}, Prompt: "queued until A proven",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if c := stepByID(e.Projection(), runID, "h-lock-c"); c.Status != StepQueued {
		t.Fatalf("A 未获本人停证前 coder.c1 的写者必须排队: %+v", c)
	}
	if err := e.EmitStepEvent(StepEvent{
		RunID: runID, StepID: "h-lock-a", Kind: EvStopFacts, StopFacts: provenStop(),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 5*time.Second, "A 自己的完整停证解锁并自动恢复排队写者", func() bool {
		return stepByID(e.Projection(), runID, "h-lock-c").Status == StepDone &&
			!e.Projection().Sessions[sid].Bindings["coder.c1"].Locked
	})
}

// TestEngineHardeningStopFactsBeforeCancelKeepsRequested 固化先到 StopFacts 后取消时 Requested 随引擎意图更新。
func TestEngineHardeningStopFactsBeforeCancelKeepsRequested(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()
	started := make(chan struct{}, 1)
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		started <- struct{}{}
		<-gate
		return StepResult{SessionID: "ro-stop-before-cancel", WriteState: WriteNone, Delivered: true}, nil
	}
	e, sid, _ := startTestEngine(t, st, runner)
	res, err := e.Continue(sid, "只读分析", "h-stop-before-cancel-continue")
	if err != nil || !res.Accepted {
		t.Fatalf("只读 Continue 提交失败: res=%+v err=%v", res, err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("只读步骤未启动")
	}
	if err := e.EmitStepEvent(StepEvent{
		RunID: res.RunID, StepID: res.StepID, Kind: EvStopFacts, StopFacts: provenStop(),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 5*time.Second, "取消之前已保存完整 StopFacts", func() bool {
		return stepByID(e.Projection(), res.RunID, res.StepID).StopFacts != nil
	})
	if _, err := e.Cancel(res.RunID, res.StepID, "h-stop-before-cancel"); err != nil {
		t.Fatal(err)
	}
	release()
	waitCond(t, 5*time.Second, "取消后依据已存 StopFacts 不遗留成员锁", func() bool {
		s := stepByID(e.Projection(), res.RunID, res.StepID)
		return s.Status == StepCancelled && !e.Projection().Sessions[sid].Bindings["reviewer.main"].Locked
	})
	stored := stepByID(e.Projection(), res.RunID, res.StepID).StopFacts
	if stored == nil || !stored.Requested || !stored.ProvenStopped() {
		t.Fatalf("取消后已存 StopFacts 的 Requested 必须随引擎意图更新: %+v", stored)
	}
}

// TestEngineHardeningDefaultPlanReadDomainStaysUnknown 固化包 owns 不能冒充完整读域证据。
func TestEngineHardeningDefaultPlanReadDomainStaysUnknown(t *testing.T) {
	ap := defaultActionPlan(&RunState{Repo: "repo"}, "coder.c1", []string{"internal/a"}, 1)
	if ap.ReadKeys.Complete {
		t.Fatalf("owns 占位只能作为写归属，不能合成 Complete=true 的读域: %+v", ap)
	}
}

// TestEngineHardeningUnknownDoneStillBlocksSameMember 固化 Unknown 写域不会因同成员某步 Done 被提前豁免。
func TestEngineHardeningUnknownDoneStillBlocksSameMember(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	runner := &scriptedRunner{}
	e, _, runID := startTestEngine(t, st, runner)
	if _, err := e.Submit(Command{
		ID: "h-unk-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-unknown-done", MemberID: "coder.c1",
			Cwd: t.TempDir(), Prompt: "no plan means unknown",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "Unknown 步骤完成", func() bool {
		return stepByID(e.Projection(), runID, "h-unknown-done").Status == StepDone
	})
	if _, err := e.Submit(Command{
		ID: "h-after-unknown", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-after-unknown", MemberID: "coder.c1",
			Cwd: t.TempDir(), Owns: []string{"internal/after"}, Prompt: "must stay queued",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	next := stepByID(e.Projection(), runID, "h-after-unknown")
	if next.Status != StepQueued || !strings.Contains(next.Reason, "Unknown") {
		t.Fatalf("同成员完成一个 Unknown 步骤不得豁免后续写者: %+v", next)
	}
}

// TestEngineHardeningLearnedSessionPersistsAcrossReopen 固化新获得的后端会话 ID 在重启后不丢失。
func TestEngineHardeningLearnedSessionPersistsAcrossReopen(t *testing.T) {
	root := t.TempDir()
	workDir := t.TempDir()
	st1, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		return StepResult{SessionID: "learned-session-1", ExitCode: 0, WriteState: WriteWritten, Delivered: true}, nil
	}
	e1, err := NewEngine(Config{Store: st1, Runner: runner, MaxRounds: 3})
	if err != nil {
		t.Fatal(err)
	}
	fr, bindings := defaultTestRoles(t, "coder.c1", "coder.c2", "coder.c3")
	for i := range bindings {
		bindings[i].SessionID = ""
	}
	sid, runID := "h-learn-session", "h-learn-run"
	res, err := e1.Submit(Command{
		ID: "h-learn-start", SessionID: sid, Kind: CmdSessionStart,
		Payload: mustJSON(StartSessionPayload{
			RunID: runID, Dir: workDir, Cwd: workDir, DefaultRole: "coder", GroupName: "g-h-learn",
			FrozenRules: agent.FrozenRules{Roles: fr, Binding: bindings}, Bindings: bindings,
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("start session failed: res=%+v err=%v", res, err)
	}
	if _, err := e1.Submit(Command{
		ID: "h-learn-step", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-learn-step", MemberID: "coder.c1",
			Cwd: workDir, Worktree: workDir, Owns: []string{"internal/h-learn"}, Prompt: "learn session",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "runner 返回新的后端会话 ID", func() bool {
		return stepByID(e1.Projection(), runID, "h-learn-step").Status == StepDone
	})
	if got := e1.Projection().Sessions[sid].Bindings["coder.c1"].BackendSessionID; got != "learned-session-1" {
		t.Fatalf("当前进程学习到的会话未更新: %q", got)
	}
	if err := e1.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	e2, err := NewEngine(Config{Store: st2, Runner: &scriptedRunner{}, MaxRounds: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	if got := e2.Projection().Sessions[sid].Bindings["coder.c1"].BackendSessionID; got != "learned-session-1" {
		t.Fatalf("重启后丢失 runner 实际返回的后端会话 ID: %q", got)
	}
}

// TestEngineHardeningQueuedCancelLeavesNoTombstone 固化从未启动的排队步骤取消后不生成无法解除的写域墓碑。
func TestEngineHardeningQueuedCancelLeavesNoTombstone(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()
	started := make(chan struct{}, 1)
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.WorkPackageID == "WP-QC" && spec.Kind == StepKindInitial {
			started <- struct{}{}
			<-gate
		}
		return StepResult{SessionID: spec.BackendSessionID, WriteState: WriteWritten, Delivered: true}, nil
	}
	e, _, runID := startTestEngine(t, st, runner)
	res, err := e.Submit(Command{
		ID: "h-qc-packages", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID,
			Packages: []agent.WorkPackage{{
				ID: "WP-QC", Goal: "holds shared path", Owns: []string{"internal/shared"}, Assignee: "coder.c1",
			}},
			Worktrees: map[string]string{"WP-QC": t.TempDir()},
		}),
	})
	if err != nil || !res.Accepted || len(res.StepIDs) != 1 {
		t.Fatalf("submit package failed: res=%+v err=%v", res, err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("包初始写步骤未启动")
	}
	queuedDir := t.TempDir()
	if _, err := e.Submit(Command{
		ID: "h-qc-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-qb", MemberID: "coder.c2", Worktree: queuedDir, Cwd: queuedDir,
			Owns: []string{"internal/shared"}, Prompt: "must queue",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if stp := stepByID(e.Projection(), runID, "h-qb"); stp.Status != StepQueued {
		t.Fatalf("冲突写者应排队，实际 %s", stp.Status)
	}
	if res, err := e.Cancel(runID, "h-qb", "h-qc-cancel"); err != nil || res.Status != StepCancelled {
		t.Fatalf("取消排队步骤失败: res=%+v err=%v", res, err)
	}
	if stp := stepByID(e.Projection(), runID, "h-qb"); stp.Status != StepCancelled || stp.WriteState != WriteNone {
		t.Fatalf("排队取消应保持无写入终态: %+v", stp)
	}
	tombstones, err := e.st.OpenTombstones(runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ts := range tombstones {
		if strings.Contains(ts.ID, "h-qb") {
			t.Fatalf("从未启动的排队步骤取消不得留下墓碑: %+v", ts)
		}
	}
	release()
	waitCond(t, 2*time.Second, "原包写步骤完成", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP-QC").Status == PkgAwaitingReview
	})
	submitReview(t, e, runID, "WP-QC", "reviewer.main", "h-qc-pass", passReviewJSON())
	if _, err := e.Submit(Command{
		ID: "h-qc-publish", RunID: runID, Kind: CmdPublishPackage,
		Payload: mustJSON(PublishPayload{RunID: runID, PackageID: "WP-QC", MergeCommit: "sha-QC", Confirmed: true}),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(Command{
		ID: "h-qc-next", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-qc-next", MemberID: "coder.c2",
			Cwd: t.TempDir(), Owns: []string{"internal/shared"}, Prompt: "same scope after cancel",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "排队取消不永久阻塞同写域后续写者", func() bool {
		return stepByID(e.Projection(), runID, "h-qc-next").Status == StepDone
	})
}

// TestEngineHardeningColdStartCarriesOriginalReservation 固化冷启动承接原 IntentID，验证发布后旧写域不会永久卡住。
func TestEngineHardeningColdStartCarriesOriginalReservation(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workDir := t.TempDir()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == "h-cs1" {
			return StepResult{Err: errors.New("session expired"), ErrKind: agent.ErrSessionExpired, ExitCode: 1}, nil
		}
		return StepResult{SessionID: "fresh-cs-session", WriteState: WriteWritten, Delivered: true}, nil
	}
	e, _, runID := startTestEngineWithDir(t, st, runner, workDir)
	if _, err := e.Submit(Command{
		ID: "h-cs-pkg", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID, QueueOnly: true,
			Packages: []agent.WorkPackage{{ID: "WP-CS", Goal: "cold start carrier", Owns: []string{"internal/cs"}, Assignee: "coder.c1"}},
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(Command{
		ID: "h-cs-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-cs1", MemberID: "coder.c1", WorkPackageID: "WP-CS",
			Cwd: workDir, Worktree: workDir, Owns: []string{"internal/cs"}, Prompt: "work",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "冷启动步骤完成", func() bool {
		for _, s := range e.Projection().Runs[runID].Steps {
			if s.ColdStarted && s.Status == StepDone {
				return true
			}
		}
		return false
	})
	var cold Step
	for _, s := range e.Projection().Runs[runID].Steps {
		if s.ColdStarted {
			cold = *s
		}
	}
	wantColdIntent := runScopedScopeIntentID(e.scopeIntentNamespace, runID, "h-cs1")
	if cold.ScopeIntentID != wantColdIntent {
		t.Fatalf("冷启动必须承接原写域 IntentID，实际 %q，期望 %q", cold.ScopeIntentID, wantColdIntent)
	}
	if _, ok, err := e.scopes.Tombstone(runScopedScopeIntentID(e.scopeIntentNamespace, runID, cold.ID)); err == nil && ok {
		t.Fatal("冷启动不得再生成第二份孤立写域预留")
	}
	resumeRes, err := e.Submit(Command{
		ID: "h-cs-resume", RunID: runID, Kind: CmdResumeStep,
		Payload: mustJSON(ResumePayload{RunID: runID, StepID: cold.ID}),
	})
	if err != nil || !resumeRes.Accepted {
		t.Fatalf("显式 resume 冷启动步骤应接受: res=%+v err=%v", resumeRes, err)
	}
	resumed := stepByID(e.Projection(), runID, resumeRes.StepID)
	coldIntent := scopeIntentID(&cold)
	if scopeIntentID(&resumed) == coldIntent {
		t.Fatalf("resume 新步骤不得复用冷启动承接的旧 IntentID: %q", scopeIntentID(&resumed))
	}
	if resumed.Origin != "resume" || resumed.BackendSessionID != "fresh-cs-session" {
		t.Fatalf("resume 冷启动后应接续当前新后端会话并标 resume: origin=%q backend=%q", resumed.Origin, resumed.BackendSessionID)
	}
	waitCond(t, 2*time.Second, "resume 新步骤领取独立预留并完成", func() bool {
		return stepByID(e.Projection(), runID, resumeRes.StepID).Status == StepDone
	})
	resumedDone := stepByID(e.Projection(), runID, resumeRes.StepID)
	wantResumeIntent := runScopedScopeIntentID(e.scopeIntentNamespace, runID, resumeRes.StepID)
	if resumedDone.ScopeIntentID != wantResumeIntent || wantResumeIntent == coldIntent {
		t.Fatalf("resume 必须领取独立的新 run-scoped IntentID: got=%q want=%q cold=%q", resumedDone.ScopeIntentID, wantResumeIntent, coldIntent)
	}
	if _, ok, terr := e.scopes.Tombstone(wantResumeIntent); terr != nil || !ok {
		t.Fatalf("resume 新写域预留 missing: ok=%v err=%v id=%q", ok, terr, wantResumeIntent)
	}
	submitReview(t, e, runID, "WP-CS", "reviewer.main", "h-cs-pass", passReviewJSON())
	if _, err := e.Submit(Command{
		ID: "h-cs-publish", RunID: runID, Kind: CmdPublishPackage,
		Payload: mustJSON(PublishPayload{RunID: runID, PackageID: "WP-CS", MergeCommit: "sha-CS", Confirmed: true}),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(Command{
		ID: "h-cs-next", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-cs-next", MemberID: "coder.c1",
			Cwd: workDir, Worktree: workDir, Owns: []string{"internal/cs"}, Prompt: "follow after cold",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "冷启动发布后原写域预留被释放", func() bool {
		return stepByID(e.Projection(), runID, "h-cs-next").Status == StepDone
	})
}

// TestEngineHardeningQueuedReworkIsIdempotent 固化排队中的打回不会因重复 blocker 审查被多次派生。
func TestEngineHardeningQueuedReworkIsIdempotent(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()
	started := make(chan struct{}, 1)
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == "h-busy" {
			started <- struct{}{}
			<-gate
		}
		return StepResult{SessionID: spec.BackendSessionID, WriteState: WriteWritten, Delivered: true}, nil
	}
	e, _, runID := startTestEngine(t, st, runner)
	if _, err := e.Submit(Command{
		ID: "h-rw-packages", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID,
			Packages: []agent.WorkPackage{{
				ID: "WP-RW", Goal: "rework queue", Owns: []string{"internal/rw"}, Assignee: "coder.c1",
			}},
			Worktrees: map[string]string{"WP-RW": t.TempDir()},
		}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "WP-RW 初始完成", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP-RW").Status == PkgAwaitingReview
	})
	if _, err := e.Submit(Command{
		ID: "h-rw-busy", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-busy", MemberID: "coder.c1",
			Cwd: t.TempDir(), Owns: []string{"internal/busy"}, Prompt: "occupy coder.c1",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("占用成员 coder.c1 的步骤未启动")
	}
	submitReview(t, e, runID, "WP-RW", "reviewer.main", "h-rw-fail-1", blockerReviewJSON("B-RW1"))
	firstPending := pkgFromProj(e.Projection(), runID, "WP-RW").PendingRework
	if firstPending == nil {
		t.Fatal("排队打回也必须在入队前持久化 PendingRework")
	}
	submitReview(t, e, runID, "WP-RW", "reviewer.main", "h-rw-fail-2", blockerReviewJSON("B-RW2"))
	proj := e.Projection()
	reworkSteps := 0
	for _, s := range proj.Runs[runID].Steps {
		if s.Kind == StepKindRework && s.WorkPackageID == "WP-RW" {
			reworkSteps++
		}
	}
	if reworkSteps != 1 {
		t.Fatalf("重复 blocker 审查不得派生多个排队打回，实际 %d", reworkSteps)
	}
	if pending := pkgFromProj(proj, runID, "WP-RW").PendingRework; pending == nil || pending.StepID != firstPending.StepID {
		t.Fatalf("PendingRework 应保持首次排队步骤: got=%+v want=%+v", pending, firstPending)
	}
	release()
	waitCond(t, 2*time.Second, "排队打回只执行一次并完成", func() bool {
		p := pkgFromProj(e.Projection(), runID, "WP-RW")
		return p.Status == PkgAwaitingReview && p.ReworkRounds == 1 && p.PendingRework == nil
	})
	reworkCalls := 0
	for _, c := range runner.snapshotCalls() {
		if c.Kind == StepKindRework && c.WorkPackageID == "WP-RW" {
			reworkCalls++
		}
	}
	if reworkCalls != 1 {
		t.Fatalf("排队打回 runner 调用应为 1，实际 %d", reworkCalls)
	}
}

// TestEngineHardeningRejectsUnknownMemberAndExplicitColdStartMetadata 固化冻结成员校验与显式冷启动投影。
func TestEngineHardeningRejectsUnknownMemberAndExplicitColdStartMetadata(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		<-gate
		return StepResult{SessionID: "fresh-explicit-cold", WriteState: WriteWritten, Delivered: true}, nil
	}
	e, sid, runID := startTestEngine(t, st, runner)
	ghost, err := e.Submit(Command{
		ID: "h-ghost-step", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-ghost", MemberID: "ghost.member",
			Cwd: t.TempDir(), Owns: []string{"internal/ghost"}, Prompt: "escape frozen group",
		}),
	})
	if err == nil || ghost.Accepted || len(runner.snapshotCalls()) != 0 {
		t.Fatalf("未冻结成员必须被拒绝且不能执行: res=%+v err=%v calls=%d", ghost, err, len(runner.snapshotCalls()))
	}
	if _, exists := e.Projection().Runs[runID].Steps["h-ghost"]; exists {
		t.Fatal("被拒绝的未冻结成员不得留下步骤")
	}
	if _, err := e.Submit(Command{
		ID: "h-ghost-continue", SessionID: sid, Kind: CmdContinue,
		Payload: mustJSON(ContinuePayload{MemberID: "ghost.member", UserInput: "hi"}),
	}); err == nil {
		t.Fatal("未冻结成员不得通过 session.continue 启动")
	}
	oldRunCount := len(e.Projection().Runs)
	if _, err := e.Submit(Command{
		ID: "h-ghost-packages", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID,
			Packages: []agent.WorkPackage{{
				ID: "WP-GHOST", Goal: "bad assignee", Owns: []string{"internal/g"}, Assignee: "ghost.member",
			}},
		}),
	}); err == nil {
		t.Fatal("未冻结成员不得成为工作包 assignee")
	}
	if len(e.Projection().Runs) != oldRunCount {
		t.Fatal("被拒绝的 continue 不应创建新 run")
	}

	if _, err := e.Submit(Command{
		ID: "h-explicit-cold", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-cold-explicit", MemberID: "coder.c1", Kind: StepKindColdStart,
			Cwd: t.TempDir(), Owns: []string{"internal/cold-explicit"}, Prompt: "new session",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "显式冷启动步骤进入运行", func() bool {
		return stepByID(e.Projection(), runID, "h-cold-explicit").Status == StepRunning
	})
	cold := stepByID(e.Projection(), runID, "h-cold-explicit")
	if cold.Origin != "cold-start" || !cold.ColdStarted || cold.BackendSessionID != "" || cold.PriorSessionID != "backend-coder.c1" {
		t.Fatalf("显式冷启动元数据不得伪称 resume 或丢旧 session: %+v", cold.StepSpec)
	}
}

// TestEngineHardeningFinishRunRejectsQueuedStep 固化仍有排队步骤的 run 不能被标为结束。
func TestEngineHardeningFinishRunRejectsQueuedStep(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e, sid, runID := startTestEngine(t, st, &scriptedRunner{})
	if _, err := e.Submit(Command{
		ID: "h-fin-dep", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID, QueueOnly: true,
			Packages: []agent.WorkPackage{{ID: "DEP-FIN", Goal: "pending dep", Owns: []string{"internal/d"}, Assignee: "coder.c1"}},
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(Command{
		ID: "h-fin-queue", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "h-fin-queued", MemberID: "coder.c2",
			Cwd: t.TempDir(), Owns: []string{"internal/q"}, Depends: []string{"DEP-FIN"}, Prompt: "wait",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	res, err := e.Submit(Command{
		ID: "h-fin-finish", SessionID: sid, RunID: runID, Kind: CmdFinishRun,
		Payload: mustJSON(FinishRunPayload{RunID: runID}),
	})
	if err == nil || res.Accepted {
		t.Fatalf("仍有排队步骤时 finish 必须拒绝: res=%+v err=%v", res, err)
	}
	proj := e.Projection()
	if proj.Runs[runID].Finished || stepByID(proj, runID, "h-fin-queued").Status != StepQueued {
		t.Fatal("拒绝 finish 后 run 不能标 finished，排队步骤应保持 queued")
	}
}

func (a *hardeningCaptureAgent) Name() string { return "hardening-capture" }

func (a *hardeningCaptureAgent) Run(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	a.got = req
	ev <- agent.Event{Kind: agent.EventFinal, Text: "final from agent"}
	return agent.Result{SessionID: "returned-session", Final: "agent result"}, nil
}

// TestEngineHardeningAgentRunnerPassesFrozenRole 固化角色提示/权限/角色 owns 与用户 prompt、包 owns 分离透传。
func TestEngineHardeningAgentRunnerPassesFrozenRole(t *testing.T) {
	ag := &hardeningCaptureAgent{}
	runner := NewAgentRunner(map[string]agent.Agent{"fake": ag})
	// AgentRunner 未配置写域准入门时拒绝启动（fail-closed）；测试夹具显式注入放行门。
	runner.Gate = allowAllGate
	spec := StepSpec{
		ID: "h-role", RunID: "r1", MemberID: "coder.c1", AgentID: "fake",
		Prompt: "user prompt", RolePrompt: "frozen role prompt", RoleOwns: []string{"outbox/report.md"},
		Owns: []string{"src/owned-by-package"}, Sandbox: "workspace-write", Approval: "never",
		Model: "selected-model", BackendSessionID: "old-session", Worktree: t.TempDir(),
		Schema: []byte(`{"type":"object"}`),
	}
	res, err := runner.Run(context.Background(), spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "returned-session" || res.Final != "agent result" {
		t.Fatalf("AgentRunner 结果映射错误: %+v", res)
	}
	got := ag.got
	if got.Prompt != spec.Prompt || got.Role.Prompt != spec.RolePrompt {
		t.Fatalf("用户 prompt 与冻结角色 prompt 必须分离传递: %+v", got)
	}
	if len(got.Role.Owns) != 1 || got.Role.Owns[0] != "outbox/report.md" {
		t.Fatalf("不得用包 owns 替代冻结角色 owns: %+v", got.Role.Owns)
	}
	if got.Role.Sandbox != "workspace-write" || got.Role.Approval != "never" ||
		got.Sandbox != "workspace-write" || got.Approval != "never" {
		t.Fatalf("冻结权限策略未透传: %+v", got)
	}
	if got.Model != "selected-model" || got.MemberID != "coder.c1" || got.SessionID != "old-session" || got.Cwd != spec.Worktree {
		t.Fatalf("模型/成员/会话/工作目录透传错误: %+v", got)
	}
	// I4：准入门与作用域上下文必须随请求注入（无预留步骤 IntentID 为空）。
	if got.Gate == nil || got.RunID != spec.RunID || got.IntentID != "" {
		t.Fatalf("写域准入门上下文注入错误: gate=%v runID=%q intentID=%q", got.Gate, got.RunID, got.IntentID)
	}
	if string(got.Schema) != `{"type":"object"}` || string(got.Role.Schema) != `{"type":"object"}` {
		t.Fatalf("结构约束未同时透传: req=%s role=%s", got.Schema, got.Role.Schema)
	}
}
