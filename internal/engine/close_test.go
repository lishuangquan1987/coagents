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

// TestEngineCloseCancelsAndWaitsRunnerGoroutines 验证 Close：
//   - 停 loop 后取消所有在飞步骤的 ctx；
//   - 取消后仍阻塞的 Runner goroutine 会让 Close 等待，直到它真正结束才返回；
//   - 两个并发在飞成员都被覆盖；
//   - Close 幂等；关闭后 EmitStepEvent/Submit 不阻塞、不 panic。
func TestEngineCloseCancelsAndWaitsRunnerGoroutines(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	started := make(chan string, 2)
	cancelled := make(chan string, 2)
	returned := make(chan string, 2)
	releaseReturn := make(chan struct{})
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		started <- spec.ID
		<-ctx.Done()
		cancelled <- spec.ID
		// 取消后故意继续阻塞：Close 必须等 Runner goroutine 真正退出，而不是只 cancel 就返回。
		<-releaseReturn
		returned <- spec.ID
		return StepResult{WriteState: WriteUnknown}, ctx.Err()
	})
	e, _, runID := startTestEngine(t, st, runner)
	// 失败路径也要先解除 Runner 的取消后阻塞，避免 t.Cleanup 里的 Engine.Close 等满默认超时。
	t.Cleanup(func() {
		select {
		case <-releaseReturn:
		default:
			close(releaseReturn)
		}
	})
	steps := []struct{ id, member, owns string }{
		{"close-a", "coder.c1", "internal/close-a"},
		{"close-b", "coder.c2", "internal/close-b"},
	}
	for _, s := range steps {
		plan := agent.ActionPlan{
			ID: "ap-" + s.id, MemberID: s.member,
			EntryProfile: "manifest", Tool: "write", Operation: "write",
			WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "repo", Resource: s.owns}}},
			ReadKeys:  agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "repo", Resource: s.owns}}},
		}
		res, err := e.Submit(Command{
			ID: "submit-" + s.id, RunID: runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{
				RunID: runID, StepID: s.id, MemberID: agent.MemberID(s.member),
				Cwd: t.TempDir(), Worktree: t.TempDir(), Owns: []string{s.owns},
				ActionPlan: plan, Prompt: "block until close",
			}),
		})
		if err != nil || !res.Accepted {
			t.Fatalf("提交步骤 %s 被拒绝: res=%+v err=%v", s.id, res, err)
		}
	}

	seenStarted := map[string]bool{}
	for len(seenStarted) < 2 {
		select {
		case id := <-started:
			seenStarted[id] = true
		case <-time.After(10 * time.Second):
			p := e.Projection()
			t.Fatalf("等待两个步骤启动超时: %v; close-a=%+v close-b=%+v", seenStarted,
				stepByID(p, runID, "close-a"), stepByID(p, runID, "close-b"))
		}
	}
	waitCond(t, 5*time.Second, "两个步骤均为 running", func() bool {
		p := e.Projection()
		return stepByID(p, runID, "close-a").Status == StepRunning && stepByID(p, runID, "close-b").Status == StepRunning
	})

	closeErrCh := make(chan error, 1)
	go func() { closeErrCh <- e.Close() }()

	// Close 必须先取消两个在飞步骤的 ctx。
	seenCancelled := map[string]bool{}
	for len(seenCancelled) < 2 {
		select {
		case id := <-cancelled:
			seenCancelled[id] = true
		case err := <-closeErrCh:
			t.Fatalf("Close 在 Runner 退出前提前返回: err=%v", err)
		case <-time.After(10 * time.Second):
			t.Fatalf("等待 Close 取消在飞步骤超时: cancelled=%v", seenCancelled)
		}
	}
	// 此时 Runner 仍阻塞在 releaseReturn：Close 不得返回（证明它在等 goroutine 结束）。
	select {
	case err := <-closeErrCh:
		t.Fatalf("Close 必须在所有 Runner goroutine 结束后才返回，实际在取消后提前返回: err=%v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(releaseReturn)
	select {
	case err := <-closeErrCh:
		if err != nil {
			t.Fatalf("合作 Runner 正常退出时 Close 应返回 nil: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Runner 退出后 Close 仍未返回（可能死锁）")
	}
	// Close 返回时两个 Runner 都已结束（returned 已在返回前发送）。
	seenReturned := map[string]bool{}
	for len(seenReturned) < 2 {
		select {
		case id := <-returned:
			seenReturned[id] = true
		default:
			t.Fatalf("Close 返回时尚有 Runner goroutine 未结束: %v", seenReturned)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatalf("重复 Close 应幂等返回同一 nil 结果: %v", err)
	}

	// 关闭后 emit 不阻塞/不 panic：evCh 可能有空位（成功投递即丢弃）或经 doneCh 返回 ErrEngineClosed，均合法。
	emitDone := make(chan error, 1)
	go func() {
		emitDone <- e.EmitStepEvent(StepEvent{RunID: runID, StepID: "close-a", Kind: EvProgress})
	}()
	select {
	case err := <-emitDone:
		if err != nil && !errors.Is(err, ErrEngineClosed) {
			t.Fatalf("Close 后 EmitStepEvent 只能成功（丢弃）或 ErrEngineClosed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close 后 EmitStepEvent 阻塞")
	}
	submitDone := make(chan error, 1)
	go func() {
		_, err := e.Submit(Command{
			ID: "after-close", RunID: runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{
				RunID: runID, StepID: "after-close", MemberID: "coder.c1",
				Cwd: t.TempDir(), Owns: []string{"internal/after-close"}, Prompt: "after close",
			}),
		})
		submitDone <- err
	}()
	select {
	case err := <-submitDone:
		if !errors.Is(err, ErrEngineClosed) {
			t.Fatalf("Close 后 Submit 应返回 ErrEngineClosed，实际 %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close 后 Submit 阻塞")
	}
}

// TestEngineCloseTimesOutForUncooperativeRunner 验证不观察 ctx.Done 的 Runner 不会让 Close 无限阻塞：
// Close 仍已取消其 ctx，但有限等待超时后返回明确错误；解除阻塞后 goroutine 正常收尾，重复 Close 返回同一错误。
func TestEngineCloseTimesOutForUncooperativeRunner(t *testing.T) {
	oldTimeout := runnerShutdownTimeout
	runnerShutdownTimeout = 250 * time.Millisecond
	defer func() { runnerShutdownTimeout = oldTimeout }()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	started := make(chan struct{}, 1)
	never := make(chan struct{})
	ctxErrCh := make(chan error, 1)
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		started <- struct{}{}
		// 故意不观察 ctx.Done，模拟不合作 Runner（例如忽略取消的驱动/子进程）。
		<-never
		ctxErrCh <- ctx.Err()
		return StepResult{WriteState: WriteUnknown}, ctx.Err()
	})
	e, _, runID := startTestEngine(t, st, runner)
	if _, err := e.Submit(Command{
		ID: "submit-close-stuck", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "close-stuck", MemberID: "coder.c1",
			Cwd: t.TempDir(), Owns: []string{"internal/close-stuck"}, Prompt: "stubborn runner",
		}),
	}); err != nil {
		t.Fatalf("提交步骤: %v", err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("不合作 Runner 未启动")
	}

	begin := time.Now()
	closeDone := make(chan error, 1)
	go func() { closeDone <- e.Close() }()
	var closeErr error
	select {
	case closeErr = <-closeDone:
	case <-time.After(10 * time.Second):
		t.Fatal("不合作 Runner 时 Close 未在合理时间内返回（应超时返回错误而非无限阻塞）")
	}
	elapsed := time.Since(begin)
	if closeErr == nil {
		t.Fatal("Runner 未退出时 Close 必须返回超时错误，不得静默成功")
	}
	if !strings.Contains(closeErr.Error(), "did not exit within") || !strings.Contains(closeErr.Error(), runnerShutdownTimeout.String()) {
		t.Fatalf("超时错误应点名 Runner 未在期限内退出及期限 %s: %v", runnerShutdownTimeout, closeErr)
	}
	if elapsed < runnerShutdownTimeout {
		t.Fatalf("Close 不应在等待期限前就报超时: elapsed=%v timeout=%v", elapsed, runnerShutdownTimeout)
	}

	// 即使 Runner 不观察 ctx，Close 也已在等待前取消它；解除阻塞后可观察到 context.Canceled。
	close(never)
	select {
	case cerr := <-ctxErrCh:
		if !errors.Is(cerr, context.Canceled) {
			t.Fatalf("Close 应取消在飞 Runner 的 ctx，实际 %v", cerr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("解除阻塞后不合作 Runner 未返回")
	}
	// 等 runner goroutine 及其外层收尾结束，避免测试结束后遗留 goroutine。
	runnersDone := make(chan struct{})
	go func() {
		e.runnerWG.Wait()
		close(runnersDone)
	}()
	select {
	case <-runnersDone:
	case <-time.After(10 * time.Second):
		t.Fatal("解除阻塞后 Runner goroutine 未结束")
	}
	// 重复 Close 幂等返回同一超时错误（closeOnce 已缓存结果）。
	if again := e.Close(); again == nil || again.Error() != closeErr.Error() {
		t.Fatalf("重复 Close 应返回同一超时错误: got=%v want=%v", again, closeErr)
	}
}
