package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
)

func p4d2EditRunState(t *testing.T, root, runID string, mutate func(*RunState)) {
	t.Helper()
	path := filepath.Join(root, "runs", runID, "engine-state.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read engine-state for edit: %v", err)
	}
	var pr persistedRun
	if err := json.Unmarshal(b, &pr); err != nil || pr.Run == nil {
		t.Fatalf("parse engine-state for edit: %v", err)
	}
	mutate(pr.Run)
	out, err := json.MarshalIndent(pr, "", "  ")
	if err != nil {
		t.Fatalf("marshal edited engine-state: %v", err)
	}
	if err := os.WriteFile(path, append(out, '\n'), 0o600); err != nil {
		t.Fatalf("write edited engine-state: %v", err)
	}
}

// TestManualReworkIdempotencyAndRestart 覆盖 P4d-2 的幂等/重启契约：
//   - 合法 manual.rework（无在飞/停证条件已满足）立即派发 StepKindResume：Accepted=true/Status=rework-dispatched + StepID；
//   - 同 ActionID 同 payload（含 Reason 原文两端空格）→ ledger Duplicate，不重复 resume/取消/失效/事件；
//   - ledger 丢失（同进程删除 in-memory ledger）后同 ID 同 payload → 依据 PendingManualRework 业务对账 Duplicate=true，仍不重复执行；
//   - 同 ActionID 异 payload → ErrDuplicateID；活动期间新 ActionID → rejected（单 PendingManualRework）；
//   - 续改完成后旧 pending 失效；重启（真实 NewEngine/loadFromDisk）后不自动调模型、不重复 resume；
//     重启后同 ID 重放仍 Duplicate（ledger 从磁盘恢复），同 ID 异 payload 仍 ErrDuplicateID，新动作因状态 AwaitingReview 被拒且零副作用。
func TestManualReworkIdempotencyAndRestart(t *testing.T) {
	env := newAutoMergeEnv(t, "run-p4d2-idem", nil)
	runID := env.runID
	const pkgID = "WP-1"
	const reason = "  保留原文空格的人工原因：请返工  "

	resumeStarted := make(chan struct{})
	releaseResume := make(chan struct{})
	var resumeOnce sync.Once
	var resumeCalls atomic.Int32
	normal := autoNormalRunner()
	resumeWriter := autoWriterRunner(
		func(spec StepSpec) string { return "src/a.txt" },
		func(spec StepSpec) string { return "package WP-1 manual rework (idempotency)\n" },
	)
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.Kind == StepKindResume {
			resumeCalls.Add(1)
			resumeOnce.Do(func() { close(resumeStarted) })
			<-releaseResume
			return resumeWriter.Run(ctx, spec, emit)
		}
		return normal.Run(ctx, spec, emit)
	})
	e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
	t.Cleanup(func() {
		_ = e.Close()
		_ = stStore.Close()
	})
	t.Cleanup(func() {
		select {
		case <-releaseResume:
		default:
			close(releaseResume)
		}
	})

	specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
		agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	cand := manualGatedPassPending(t, env, e, pkgID, specs, "p4d2-idem")
	pre := pkgFromProj(e.Projection(), runID, pkgID)
	codeBefore := pre.CodeVersion

	// 1) 合法人工打回：无在飞、停证条件满足 → 立即派发 StepKindResume（running，等待 releaseResume）。
	res, err := manualReworkCmd(e, "p4d2-idem-rework", runID, pkgID, cand, reason, nil)
	if err != nil || !res.Accepted || res.Duplicate || res.Status != "rework-dispatched" || res.StepID == "" {
		t.Fatalf("合法 manual.rework 应 Accepted=true/Status=rework-dispatched+StepID: res=%+v err=%v", res, err)
	}
	resumeID := res.StepID
	select {
	case <-resumeStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("等待续改 Runner 启动超时")
	}
	p1 := e.Projection()
	pending1 := p1.Runs[runID].PendingManualRework
	if pending1 == nil || pending1.Status != manualReworkStatusDispatched || pending1.ResumeStepID != resumeID || pending1.ActionID != "p4d2-idem-rework" ||
		pending1.Reason != reason || pending1.Actor != "local-user" || pending1.CandidateSHA != cand || pending1.PackageID != pkgID {
		t.Fatalf("派发后的 PendingManualRework 不符（Reason 必须保留原文两端空格）: %+v", pending1)
	}
	if len(manualReworkSteps(p1.Runs[runID], pkgID, StepKindResume)) != 1 {
		t.Fatal("应恰好一个 StepKindResume")
	}
	pcInv, ok := manualReadPending(t, env.repo, runID, pkgID)
	if !ok || !pcInv.Invalidated || pcInv.InvalidatedByActionID != "p4d2-idem-rework" || pcInv.Published {
		t.Fatalf("旧 pending 应失效且未发布: %+v ok=%v", pcInv, ok)
	}
	countManualReworkEvents := func(e *Engine) (waiting, dispatched, needs int) {
		js, rerr := e.Store().ReadEvents(runID)
		if rerr != nil {
			t.Fatal(rerr)
		}
		for _, rec := range js.Records {
			if rec.Kind != "manual-rework" {
				continue
			}
			var d map[string]any
			if json.Unmarshal(rec.Data, &d) != nil {
				continue
			}
			switch d["status"] {
			case manualReworkStatusWaiting:
				waiting++
			case "rework-dispatched":
				dispatched++
			case "needs-human":
				needs++
			}
		}
		return
	}
	w0, d0, n0 := countManualReworkEvents(e)
	if w0 != 0 || d0 != 1 || n0 != 0 {
		t.Fatalf("立即派发（无 waiting）应仅 1 条 dispatched 事件，实际 waiting=%d dispatched=%d needs=%d", w0, d0, n0)
	}
	snapRunBefore := e.Projection().Runs[runID]

	// 2) 同 ID 同 payload → ledger Duplicate=true，原结果返回，不重复执行。
	dup, dupErr := manualReworkCmd(e, "p4d2-idem-rework", runID, pkgID, cand, reason, nil)
	if dupErr != nil || !dup.Accepted || !dup.Duplicate || dup.Status != "rework-dispatched" || dup.StepID != resumeID {
		t.Fatalf("同 ID 同 payload 应 Duplicate 原结果: res=%+v err=%v", dup, dupErr)
	}
	if got := e.Projection().Runs[runID]; len(manualReworkSteps(got, pkgID, StepKindResume)) != 1 || got.Version != snapRunBefore.Version ||
		got.PendingManualRework == nil || got.PendingManualRework.ResumeStepID != resumeID {
		t.Fatalf("Duplicate 不得新增步骤/改 pending/推进版本: version %d->%d", snapRunBefore.Version, got.Version)
	}
	if w1, d1, n1 := countManualReworkEvents(e); w1 != 0 || d1 != 1 || n1 != 0 {
		t.Fatalf("Duplicate 不得重复写事件: waiting=%d dispatched=%d needs=%d", w1, d1, n1)
	}
	pcDup, _ := manualReadPending(t, env.repo, runID, pkgID)
	if pcDup.InvalidatedByActionID != "p4d2-idem-rework" || pcDup.InvalidatedAt != pcInv.InvalidatedAt || pcDup.InvalidatedReason != pcInv.InvalidatedReason {
		t.Fatalf("Duplicate 不得重写 pending 失效记录: before=%+v after=%+v", pcInv, pcDup)
	}

	// 3) 模拟 ledger 丢失（同进程删除该 actionID 的 in-memory ledger；持久账本随后也不会含它）→ 同 ID 同 payload 业务对账。
	e.RegisterCommandHandler("test.p4d2-drop-ledger", func(e *Engine, cmd Command) (CommandResult, error) {
		var id string
		if err := json.Unmarshal(cmd.Payload, &id); err != nil {
			return CommandResult{Accepted: false, Reason: "test hook: bad payload"}, err
		}
		delete(e.ledger, id)
		return CommandResult{Accepted: true, RunID: runID, Status: "ledger-dropped"}, nil
	})
	dropRes, dropErr := e.Submit(Command{ID: "p4d2-idem-drop-ledger", RunID: runID, Kind: "test.p4d2-drop-ledger", Payload: mustJSON("p4d2-idem-rework")})
	if dropErr != nil || !dropRes.Accepted {
		t.Fatalf("drop ledger test hook 失败: res=%+v err=%v", dropRes, dropErr)
	}
	rec, recErr := manualReworkCmd(e, "p4d2-idem-rework", runID, pkgID, cand, reason, nil)
	if recErr != nil || !rec.Accepted || !rec.Duplicate || rec.Status != "rework-dispatched" || rec.StepID != resumeID {
		t.Fatalf("ledger 丢失后同 ID 同 payload 应按 PendingManualRework 对账 Duplicate+当前状态: res=%+v err=%v", rec, recErr)
	}
	if got := e.Projection().Runs[runID]; len(manualReworkSteps(got, pkgID, StepKindResume)) != 1 || got.PendingManualRework == nil || got.PendingManualRework.ResumeStepID != resumeID {
		t.Fatalf("业务对账不得重复 resume/改 pending: %+v", got.PendingManualRework)
	}
	if resumeCalls.Load() != 1 {
		t.Fatalf("业务对账不得重复启动续改 Runner，实际调用 %d 次", resumeCalls.Load())
	}

	// 4) 同 ID 异 payload → ErrDuplicateID（不二次执行）。
	_, diffErr := manualReworkCmd(e, "p4d2-idem-rework", runID, pkgID, cand, "换一个原因", nil)
	if diffErr == nil || !errors.Is(diffErr, ErrDuplicateID) {
		t.Fatalf("同 ID 异 payload 应 ErrDuplicateID: %v", diffErr)
	}
	// 5) 活动期间新 ActionID → rejected（单 pending），零副作用。
	actRes, actErr := manualReworkCmd(e, "p4d2-idem-rework-second", runID, pkgID, cand, "活动期间第二个人工打回", nil)
	if actErr == nil || !errors.Is(actErr, ErrBadCommand) || actRes.Accepted || actRes.Status != "rejected" || !strings.Contains(actRes.Reason, "已有待处理的人工打回") {
		t.Fatalf("活动期间不同 ActionID 必须 rejected（单 PendingManualRework）: res=%+v err=%v", actRes, actErr)
	}
	if got := e.Projection().Runs[runID]; len(manualReworkSteps(got, pkgID, StepKindResume)) != 1 || got.PendingManualRework == nil || got.PendingManualRework.ActionID != "p4d2-idem-rework" {
		t.Fatalf("第二 ActionID 拒绝不得改 pending/新增步骤: %+v", got.PendingManualRework)
	}

	// 6) 释放续改 → 完成（AwaitingReview/CodeVersion++/ReworkRounds 仍 0/PendingManualRework 清）。
	close(releaseResume)
	waitCond(t, 60*time.Second, "续改完成", func() bool {
		pr := e.Projection()
		pk := pkgFromProj(pr, runID, pkgID)
		return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil
	})
	doneProj := e.Projection()
	donePkg := pkgFromProj(doneProj, runID, pkgID)
	doneRun := doneProj.Runs[runID]
	if donePkg.ReworkRounds != 0 || donePkg.CodeVersion != codeBefore+1 || donePkg.ReviewPassed || donePkg.ReviewCandidateSHA != "" ||
		donePkg.ApprovedSHA != "" || donePkg.PendingDigest != "" || donePkg.PendingCandidateSHA != "" || donePkg.MergeCommit != "" {
		t.Fatalf("续改完成状态不符: %+v", donePkg)
	}
	if t2, ok2 := manualReadPending(t, env.repo, runID, pkgID); !ok2 || !t2.Invalidated || t2.Published {
		t.Fatalf("完成后旧 pending 仍应失效未发布: %+v", t2)
	}
	resumeIDAfter := ""
	for _, s := range manualReworkSteps(doneRun, pkgID, StepKindResume) {
		resumeIDAfter = s.ID
	}
	if resumeIDAfter != resumeID || resumeCalls.Load() != 1 {
		t.Fatalf("续改步骤 ID/调用次数不符: id=%s calls=%d", resumeIDAfter, resumeCalls.Load())
	}

	// 7) 完成后同 ID 重放 → ledger Duplicate（返回首次派发结果），不重复 resume。
	replay, replayErr := manualReworkCmd(e, "p4d2-idem-rework", runID, pkgID, cand, reason, nil)
	if replayErr != nil || !replay.Accepted || !replay.Duplicate || replay.Status != "rework-dispatched" || replay.StepID != resumeID {
		t.Fatalf("完成后同 ID 重放应 Duplicate 原结果: res=%+v err=%v", replay, replayErr)
	}
	if len(manualReworkSteps(e.Projection().Runs[runID], pkgID, StepKindResume)) != 1 {
		t.Fatal("完成后重放不得新增续改步骤")
	}

	// 8) 重启（真实 NewEngine/loadFromDisk）：不自动重跑/不重复 resume；同 ID 仍 Duplicate；新动作被状态拒。
	root := e.Store().Root()
	p4d2Close(t, e, stStore)
	var fakeCalls atomic.Int32
	reopened, _ := p4d2Reopen(t, root, RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		fakeCalls.Add(1)
		return StepResult{}, errors.New("重启后不得自动调模型/重跑写者")
	}), false)
	time.Sleep(200 * time.Millisecond)
	rp := reopened.Projection()
	rpPkg := pkgFromProj(rp, runID, pkgID)
	if rpPkg.Status != PkgAwaitingReview || rp.Runs[runID].PendingManualRework != nil || fakeCalls.Load() != 0 ||
		len(manualReworkSteps(rp.Runs[runID], pkgID, StepKindResume)) != 1 || rpPkg.ReworkRounds != 0 {
		t.Fatalf("重启后不得自动 resume/调 Runner，状态应保持 AwaitingReview: pkg=%+v calls=%d", rpPkg, fakeCalls.Load())
	}
	replay2, replayErr2 := manualReworkCmd(reopened, "p4d2-idem-rework", runID, pkgID, cand, reason, nil)
	if replayErr2 != nil || !replay2.Accepted || !replay2.Duplicate || replay2.Status != "rework-dispatched" || replay2.StepID != resumeID {
		t.Fatalf("重启后同 ID 重放应仍由持久 ledger Duplicate: res=%+v err=%v", replay2, replayErr2)
	}
	if _, err := manualReworkCmd(reopened, "p4d2-idem-rework", runID, pkgID, cand, "重启后换原因", nil); err == nil || !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("重启后同 ID 异 payload 应 ErrDuplicateID: %v", err)
	}
	newRes, newErr := manualReworkCmd(reopened, "p4d2-idem-after-done", runID, pkgID, cand, "续改完成后对旧候选再打回", nil)
	if newErr == nil || !errors.Is(newErr, ErrBadCommand) || newRes.Accepted || newRes.Status != "rejected" || !strings.Contains(newRes.Reason, "awaiting-review") {
		t.Fatalf("续改完成后对旧候选的新 manual.rework 应因状态 awaiting-review 被拒: res=%+v err=%v", newRes, newErr)
	}
	if fakeCalls.Load() != 0 {
		t.Fatalf("重启后任何重放/拒绝都不得调 Runner，实际 %d 次", fakeCalls.Load())
	}
	if rpAfter := reopened.Projection(); len(manualReworkSteps(rpAfter.Runs[runID], pkgID, StepKindResume)) != 1 || rpAfter.Runs[runID].PendingManualRework != nil {
		t.Fatalf("重启后重放/拒绝不得新增步骤或 pending: %+v", rpAfter.Runs[runID].PendingManualRework)
	}
}

// TestManualReworkRestartRecoveryAndDisableAutoResumeQueued 覆盖重启恢复选择：
//
//	A. 崩溃时仍有在飞目标（已取消但未终结）→ 重启把它转 interrupted（StartedAt 非零）→ advance 必须 needs-human，
//	   不自动重跑旧写者、不 resume、保留墓碑/成员锁/现场；
//	B. 崩溃点已在停证/取消完成后、仅差自动推进（持久 step=cancelled+完整 StopFacts，Scope 手工收口为 Settled）→
//	   即使 DisableAutoResumeQueued=true，reopen 也会自动派发同成员 StepKindResume 并完成（停证已齐的显式人工打回契约继续）；
//	   不调旧写者/自动打回，只调用一次续改 Runner；不耗轮；旧 pending 失效后 merge 被拒；
//	C. 续改步骤已 queued（依赖未满足）时崩溃 → DisableAutoResumeQueued=true 不自动恢复该历史排队步骤→转 interrupted；
//	   PendingManualRework→needs-human（不重复 resume、不调 Runner）；人工清依赖后用新动作重试可恢复并完成。
func TestManualReworkRestartRecoveryAndDisableAutoResumeQueued(t *testing.T) {
	t.Run("reopen with interrupted in-flight target needs-human and never reruns writer", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-reopen-interrupted", nil)
		runID := env.runID
		const pkgID = "WP-1"
		reworkStarted := make(chan struct{})
		cancelObserved := make(chan struct{})
		stopEmitted := make(chan struct{})
		releaseBlock := make(chan struct{})
		var startOnce, cancelOnce, stopOnce sync.Once
		normal := autoNormalRunner()
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if spec.Kind == StepKindRework {
				startOnce.Do(func() { close(reworkStarted) })
				<-ctx.Done()
				cancelOnce.Do(func() { close(cancelObserved) })
				full := *provenStop()
				full.Requested = true
				emit(StepEvent{RunID: runID, StepID: spec.ID, MemberID: spec.MemberID, Kind: EvStopFacts, StopFacts: &full})
				stopOnce.Do(func() { close(stopEmitted) })
				<-releaseBlock
				return StepResult{SessionID: spec.BackendSessionID, Err: ctx.Err(), ExitCode: 1, Delivered: false, WriteState: WriteNone, StopFacts: &full}, nil
			}
			return normal.Run(ctx, spec, emit)
		})
		e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
		t.Cleanup(func() {
			_ = e.Close()
			_ = stStore.Close()
		})
		t.Cleanup(func() {
			select {
			case <-releaseBlock:
			default:
				close(releaseBlock)
			}
		})
		cand, meta, specs, _ := p4d2GatedManualSetup(t, env, e, runID, pkgID)
		codeBefore := pkgFromProj(e.Projection(), runID, pkgID).CodeVersion
		blocker := autoSubmitShardRaw(t, e, runID, pkgID, specs[1].ShardID, "reviewer.main", cand, blockerReviewJSON("B-P4D2-REOPEN"), meta, "p4d2-reopen-int-shard-2")
		if !blocker.Accepted {
			t.Fatalf("blocker 应受理: %+v", blocker)
		}
		select {
		case <-reworkStarted:
		case <-time.After(30 * time.Second):
			t.Fatal("等待自动打回 Runner 启动超时")
		}
		badRes, badErr := e.Submit(Command{
			ID: "p4d2-reopen-int-gate-fail", RunID: runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: "reviewer.main"}),
		})
		if badErr != nil || !badRes.Accepted || badRes.Status != PkgNeedsHuman {
			t.Fatalf("前置：gated fail 应 needs-human: res=%+v err=%v", badRes, badErr)
		}
		autoReworkID := manualReworkSteps(e.Projection().Runs[runID], pkgID, StepKindRework)[0].ID

		res, err := manualReworkCmd(e, "p4d2-reopen-int-rework", runID, pkgID, cand, "中断/重启恢复测试：等待停证中崩溃", nil)
		if err != nil || !res.Accepted || res.Status != manualReworkStatusWaiting {
			t.Fatalf("人工打回应先 waiting: res=%+v err=%v", res, err)
		}
		select {
		case <-cancelObserved:
		case <-time.After(15 * time.Second):
			t.Fatal("Runner ctx 未取消")
		}
		select {
		case <-stopEmitted:
		case <-time.After(15 * time.Second):
			t.Fatal("完整 EvStopFacts 未回流")
		}
		// 等 EvStopFacts 被 loop 处理并持久化（step.StopFacts 落盘、scope StopFacts 记录/写键释放），但 step 仍 Cancelling（无终结事件）。
		waitCond(t, 30*time.Second, "EvStopFacts 已持久化且步骤仍 Cancelling（模拟崩溃前）", func() bool {
			st := e.Projection().Runs[runID]
			s := st.Steps[autoReworkID]
			if s == nil || s.Status != StepCancelling || s.StopFacts == nil || !EvaluateStopProof(*s.StopFacts).Stopped {
				return false
			}
			ts, ok, terr := e.ScopeManager().Tombstone(scopeIntentID(s))
			return terr == nil && ok && ts.HasStopFacts && EvaluateStopProof(ts.StopFacts).Stopped && len(unreleasedWriteKeys(ts)) == 0 && ts.Phase == ScopePhaseCancelling
		})
		if len(manualReworkSteps(e.Projection().Runs[runID], pkgID, StepKindResume)) != 0 {
			t.Fatal("崩溃前（step 仍 Cancelling）不得创建续改步骤")
		}
		// 模拟崩溃：先停 loop（Close），再释放阻塞的 Runner 让其返回（终结事件被丢进已停止 loop）；持久状态停在 Cancelling。
		root := e.Store().Root()
		closed := make(chan error, 1)
		go func() { closed <- e.Close() }()
		time.Sleep(150 * time.Millisecond)
		close(releaseBlock)
		if cerr := <-closed; cerr != nil {
			t.Fatalf("模拟崩溃 Close 失败: %v", cerr)
		}
		if serr := stStore.Close(); serr != nil {
			t.Fatalf("Close store: %v", serr)
		}
		// 落盘状态核对：step 仍 cancelling、pending waiting、无续改步骤。
		diskPath := filepath.Join(root, "runs", runID, "engine-state.json")
		db, rerr := os.ReadFile(diskPath)
		if rerr != nil {
			t.Fatal(rerr)
		}
		var pr persistedRun
		if json.Unmarshal(db, &pr) != nil || pr.Run == nil {
			t.Fatal("解析崩溃落盘状态失败")
		}
		if pr.Run.Steps[autoReworkID] == nil || pr.Run.Steps[autoReworkID].Status != StepCancelling {
			t.Fatalf("崩溃落盘时目标步骤应仍为 cancelling: %+v", pr.Run.Steps[autoReworkID])
		}
		if pr.Run.PendingManualRework == nil || pr.Run.PendingManualRework.Status != manualReworkStatusWaiting || pr.Run.PendingManualRework.ResumeStepID != "" {
			t.Fatalf("崩溃落盘时 PendingManualRework 应为 waiting 且无续改步骤: %+v", pr.Run.PendingManualRework)
		}
		for _, s := range pr.Run.Steps {
			if s != nil && s.Kind == StepKindResume {
				t.Fatalf("崩溃落盘不应有续改步骤（尚未证毕）: %+v", s)
			}
		}

		// 真实重启：running/cancelling → interrupted；advance 必须 needs-human，不自动 resume/不重跑旧写者。
		var fakeCalls atomic.Int32
		reopened, _ := p4d2Reopen(t, root, RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
			fakeCalls.Add(1)
			return StepResult{}, errors.New("重启后不得自动重跑旧写者/调模型")
		}), false)
		time.Sleep(250 * time.Millisecond)
		rp := reopened.Projection()
		rpRun := rp.Runs[runID]
		rpPkg := pkgFromProj(rp, runID, pkgID)
		pm := rpRun.PendingManualRework
		if pm == nil || pm.Status != manualReworkStatusNeedsHuman || pm.ResumeStepID != "" || !strings.Contains(pm.Detail, "interrupted") || !strings.Contains(pm.Detail, "不自动 resume") {
			t.Fatalf("重启后 interrupted 目标必须 needs-human + 真实原因，不 resume: %+v", pm)
		}
		if fakeCalls.Load() != 0 || len(manualReworkSteps(rpRun, pkgID, StepKindResume)) != 0 {
			t.Fatalf("重启后绝不自动 resume/重跑旧写者: calls=%d", fakeCalls.Load())
		}
		if s := rpRun.Steps[autoReworkID]; s == nil || s.Status != StepInterrupted {
			t.Fatalf("重启后原在飞步骤应为 interrupted: %+v", s)
		}
		if rpPkg.Status != PkgNeedsHuman || !strings.Contains(rpPkg.Reason, "人工打回无法继续") || !rpRun.NeedsHuman || rpPkg.ReworkRounds != 0 || rpPkg.CodeVersion != codeBefore {
			t.Fatalf("重启 needs-human 归约不符，且不得耗轮/推进 CodeVersion: pkg=%+v run.NeedsHuman=%v", rpPkg, rpRun.NeedsHuman)
		}
		// 墓碑/成员锁/现场保留（Cancelling 未收口、未自动改为 Settled）。
		ts, ok, terr := reopened.ScopeManager().Tombstone(scopeIntentID(rpRun.Steps[autoReworkID]))
		if terr != nil || !ok || ts.Phase == ScopePhaseSettled || ts.Phase == ScopePhaseAbandoned || EvaluateStopProof(ts.StopFacts).Stopped != true {
			t.Fatalf("重启后墓碑现场不符（应保留且未自动 Settled）: ok=%v err=%v ts=%+v", ok, terr, ts)
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
			t.Fatalf("重启后不得产生新 HEAD: %s != %s", got, cand)
		}
		// 恢复路径：人工处理后用新动作重试（此处模拟成员锁/中断由人接管后重试仍需先满足证据；直接调用新动作会被 blocked 的目标 interrupted 拒绝为 needs-human）。
		retryRes, retryErr := manualReworkCmd(reopened, "p4d2-reopen-int-retry", runID, pkgID, cand, "重启后人工重试", nil)
		if retryErr == nil || !errors.Is(retryErr, ErrBadCommand) || retryRes.Accepted || retryRes.Status != "needs-human" || !strings.Contains(retryRes.Reason, "interrupted") {
			t.Fatalf("带 interrupted 目标的新动作应比补证后仍需人工处理: res=%+v err=%v", retryRes, retryErr)
		}
		if fakeCalls.Load() != 0 {
			t.Fatalf("新动作 needs-human 也不得调 Runner: %d", fakeCalls.Load())
		}
	})

	t.Run("reopen with settled proof auto-resumes even when DisableAutoResumeQueued", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-reopen-settled", nil)
		runID := env.runID
		const pkgID = "WP-1"
		const reason = "崩溃重启后继续人工打回：停证已齐"
		reworkStarted := make(chan struct{})
		stopSeen := make(chan struct{})
		releaseBlock := make(chan struct{})
		var startOnce, stopOnce sync.Once
		normal := autoNormalRunner()
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if spec.Kind == StepKindRework {
				startOnce.Do(func() { close(reworkStarted) })
				<-ctx.Done()
				full := *provenStop()
				full.Requested = true
				emit(StepEvent{RunID: runID, StepID: spec.ID, MemberID: spec.MemberID, Kind: EvStopFacts, StopFacts: &full})
				stopOnce.Do(func() { close(stopSeen) })
				<-releaseBlock
				return StepResult{SessionID: spec.BackendSessionID, Err: ctx.Err(), ExitCode: 1, Delivered: false, WriteState: WriteNone, StopFacts: &full}, nil
			}
			return normal.Run(ctx, spec, emit)
		})
		e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
		t.Cleanup(func() {
			_ = e.Close()
			_ = stStore.Close()
		})
		t.Cleanup(func() {
			select {
			case <-releaseBlock:
			default:
				close(releaseBlock)
			}
		})
		cand, meta, specs, _ := p4d2GatedManualSetup(t, env, e, runID, pkgID)
		pre := pkgFromProj(e.Projection(), runID, pkgID)
		codeBefore := pre.CodeVersion
		blocker := autoSubmitShardRaw(t, e, runID, pkgID, specs[1].ShardID, "reviewer.main", cand, blockerReviewJSON("B-P4D2-REOPEN-SETTLED"), meta, "p4d2-reopen-settled-shard-2")
		if !blocker.Accepted {
			t.Fatalf("blocker 应受理: %+v", blocker)
		}
		select {
		case <-reworkStarted:
		case <-time.After(30 * time.Second):
			t.Fatal("等待自动打回 Runner 启动超时")
		}
		badRes, badErr := e.Submit(Command{
			ID: "p4d2-reopen-settled-gate-fail", RunID: runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: "reviewer.main"}),
		})
		if badErr != nil || !badRes.Accepted || badRes.Status != PkgNeedsHuman {
			t.Fatalf("前置：gated fail 应 needs-human: res=%+v err=%v", badRes, badErr)
		}
		autoReworkID := manualReworkSteps(e.Projection().Runs[runID], pkgID, StepKindRework)[0].ID
		res, err := manualReworkCmd(e, "p4d2-reopen-settled-rework", runID, pkgID, cand, reason, nil)
		if err != nil || !res.Accepted || res.Status != manualReworkStatusWaiting {
			t.Fatalf("人工打回应先 waiting: res=%+v err=%v", res, err)
		}
		select {
		case <-stopSeen:
		case <-time.After(15 * time.Second):
			t.Fatal("EvStopFacts 未回流")
		}
		waitCond(t, 30*time.Second, "EvStopFacts 已处理且 step 仍 Cancelling", func() bool {
			st := e.Projection().Runs[runID]
			s := st.Steps[autoReworkID]
			if s == nil || s.Status != StepCancelling || s.StopFacts == nil || !EvaluateStopProof(*s.StopFacts).Stopped {
				return false
			}
			ts, ok, terr := e.ScopeManager().Tombstone(scopeIntentID(s))
			return terr == nil && ok && ts.HasStopFacts && EvaluateStopProof(ts.StopFacts).Stopped && len(unreleasedWriteKeys(ts)) == 0
		})
		// 自动打回现在继承初始写者尚未释放的共享写域预留（真实 E2E3 修复）：模拟崩溃收口时必须用实际继承的
		// scopeIntentID，而不是 "scope-"+rework step ID（该独立 intent 已不存在）。并断言它确实是初始写者 intent。
		runForIntent := e.Projection().Runs[runID]
		autoReworkScopeIntent := scopeIntentID(runForIntent.Steps[autoReworkID])
		initialWriter := manualReworkSteps(runForIntent, pkgID, StepKindInitial)[0]
		wantInitialIntent := scopeIntentID(&initialWriter)
		if autoReworkScopeIntent != wantInitialIntent {
			t.Fatalf("自动打回必须继承初始写者共享写域预留：got=%q initialStep=%q want=%q", autoReworkScopeIntent, initialWriter.ID, wantInitialIntent)
		}
		// 模拟崩溃点：停证已持久化、step 仍 cancelling（finishStep/advance 尚未运行）；随后落盘修改为 step=cancelled，并收口 Scope 为 Settled。
		root := e.Store().Root()
		closed := make(chan error, 1)
		go func() { closed <- e.Close() }()
		time.Sleep(150 * time.Millisecond)
		close(releaseBlock)
		if cerr := <-closed; cerr != nil {
			t.Fatalf("模拟崩溃 Close 失败: %v", cerr)
		}
		if serr := stStore.Close(); serr != nil {
			t.Fatalf("Close store: %v", serr)
		}
		p4d2EditRunState(t, root, runID, func(st *RunState) {
			s := st.Steps[autoReworkID]
			if s == nil {
				t.Fatalf("崩溃落盘状态缺少自动打回步骤 %s", autoReworkID)
			}
			s.Status = StepCancelled
			s.WriteState = WriteNone
			s.FinishedAt = nowUTC()
			if st.PendingManualRework == nil || st.PendingManualRework.Status != manualReworkStatusWaiting {
				t.Fatalf("崩溃落盘状态 PendingManualRework 应 waiting: %+v", st.PendingManualRework)
			}
			st.PendingManualRework.Detail = ""
			// 该 run 的 needs-human 是 gated fail 产生的陈旧原因：人工打回接管并停证已齐后应可继续。
			st.NeedsHuman = false
			st.Reason = ""
		})
		// 用新 ScopeManager 收口墓碑：停证已齐 + 写键已释放 → EvaluateAndSettle 唯一入口置 Settled。
		sm, smErr := NewScopeManager(filepath.Join(root, "scope-barriers"))
		if smErr != nil {
			t.Fatalf("open ScopeManager for settle: %v", smErr)
		}
		intentID := autoReworkScopeIntent
		tsBefore, hasBefore, tbErr := sm.Tombstone(intentID)
		if tbErr != nil || !hasBefore {
			_ = sm.Close()
			t.Fatalf("读取待收口墓碑失败: ok=%v err=%v", hasBefore, tbErr)
		}
		facts := *provenStop()
		facts.Requested = true
		if _, rerr := sm.RecordStopFacts(intentID, facts); rerr != nil {
			_ = sm.Close()
			t.Fatalf("RecordStopFacts: %v", rerr)
		}
		for _, k := range tsBefore.WriteKeys {
			if _, eerr := sm.ApplyEvidence(ScopeEvidence{
				IntentID: intentID, ScopeRef: DomainScopeRef(k), Kind: "executor-closed",
				Verified: true, Ref: "p4d2-reopen-settled-proof", Revision: tsBefore.Revision,
			}); eerr != nil {
				_ = sm.Close()
				t.Fatalf("ApplyEvidence %s: %v", DomainScopeRef(k), eerr)
			}
		}
		settled, serr := sm.EvaluateAndSettle(intentID)
		if serr != nil || settled.Phase != ScopePhaseSettled || len(unreleasedWriteKeys(settled)) != 0 || settled.UnknownWrite || len(settled.UnknownKinds) != 0 || len(settled.UnknownScopes) != 0 {
			_ = sm.Close()
			t.Fatalf("收口 Settled 失败: phase=%s err=%v ts=%+v", settled.Phase, serr, settled)
		}
		if cerr := sm.Close(); cerr != nil {
			t.Fatalf("close ScopeManager: %v", cerr)
		}

		// 真实重启（DisableAutoResumeQueued=true）：等待停证且停证/Scope 已齐的人工打回仍自动 resume（不是恢复历史 queued 步骤）。
		var resumeMu sync.Mutex
		var resumeCalls []StepSpec
		resumeWriter := autoWriterRunner(
			func(spec StepSpec) string { return "src/a.txt" },
			func(spec StepSpec) string { return "package WP-1 manual rework (reopen settled)\n" },
		)
		reopened, _ := p4d2Reopen(t, root, RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			resumeMu.Lock()
			resumeCalls = append(resumeCalls, spec)
			resumeMu.Unlock()
			return resumeWriter.Run(ctx, spec, emit)
		}), true)
		waitCond(t, 90*time.Second, "重启后停证已齐的人工打回应自动续改完成（不耗轮/CodeVersion++/pending 清）", func() bool {
			pr := reopened.Projection()
			pk := pkgFromProj(pr, runID, pkgID)
			return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil
		})
		rp := reopened.Projection()
		rpRun := rp.Runs[runID]
		rpPkg := pkgFromProj(rp, runID, pkgID)
		if rpPkg.ReworkRounds != 0 || rpPkg.CodeVersion != codeBefore+1 || rpPkg.ReviewCandidateSHA != "" || rpPkg.ApprovedSHA != "" ||
			rpPkg.PendingDigest != "" || rpPkg.PendingCandidateSHA != "" || rpPkg.ReviewPassed || rpPkg.MergeCommit != "" {
			t.Fatalf("重启自动续改完成状态不符: %+v", rpPkg)
		}
		if rpRun.NeedsHuman {
			t.Fatalf("停证已齐并成功续改后不得残留 run.NeedsHuman: %+v", rpRun.Reason)
		}
		resumeSteps := manualReworkSteps(rpRun, pkgID, StepKindResume)
		if len(resumeSteps) != 1 || resumeSteps[0].Status != StepDone || resumeSteps[0].Round != 0 || resumeSteps[0].ReworkAttempt != 0 ||
			resumeSteps[0].MemberID != "coder.c1" || resumeSteps[0].Worktree != env.wtPath || resumeSteps[0].BackendSessionID != "backend-coder.c1" {
			t.Fatalf("重启自动派发的续改步骤不符: %+v", resumeSteps)
		}
		if len(resumeCalls) != 1 {
			t.Fatalf("重启后应只调用一次续改 Runner（不重跑旧写者/自动打回），实际 %d", len(resumeCalls))
		}
		if c := resumeCalls[0]; c.Kind != StepKindResume || !strings.Contains(c.Prompt, reason) || !strings.Contains(c.Prompt, cand) || c.ReworkAttempt != 0 {
			t.Fatalf("重启后续改 StepSpec 不符: %+v", c)
		}
		if rw := manualReworkSteps(rpRun, pkgID, StepKindRework); len(rw) != 1 || rw[0].ID != autoReworkID || rw[0].Status != StepCancelled {
			t.Fatalf("不得重复派发/重跑旧自动打回: %+v", rw)
		}
		newHead := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		if newHead == cand {
			t.Fatal("重启续改应真实产生新 HEAD")
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("重启续改不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		// 该子场景此前没有登记 ManualOnly pending（无 pending 文件）；续改完成后旧候选的 package.merge 仍必须被拒。
		resM, errM := manualMergeCmd(reopened, "p4d2-reopen-settled-old-merge", runID, pkgID, cand, pre.PendingDigest, nil)
		if errM == nil || !errors.Is(errM, ErrBadCommand) || resM.Accepted || resM.Status != "rejected" {
			t.Fatalf("重启续改后旧 pending 的 package.merge 必须拒绝: res=%+v err=%v", resM, errM)
		}
	})

	t.Run("queued resume under DisableAutoResumeQueued becomes needs-human and recovers with a new action", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-queued-resume", nil)
		runID := env.runID
		const pkgID = "WP-1"
		var resumeMu sync.Mutex
		var resumeCalls []StepSpec
		normal := autoNormalRunner()
		resumeWriter := autoWriterRunner(
			func(spec StepSpec) string { return "src/a.txt" },
			func(spec StepSpec) string { return "package WP-1 manual rework (queued resume recovered)\n" },
		)
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if spec.Kind == StepKindResume {
				resumeMu.Lock()
				resumeCalls = append(resumeCalls, spec)
				resumeMu.Unlock()
				return resumeWriter.Run(ctx, spec, emit)
			}
			return normal.Run(ctx, spec, emit)
		})
		e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
		t.Cleanup(func() {
			_ = e.Close()
			_ = stStore.Close()
		})
		specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
			agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		cand := manualGatedPassPending(t, env, e, pkgID, specs, "p4d2-queued")
		pre := pkgFromProj(e.Projection(), runID, pkgID)
		digest := pre.PendingDigest
		codeBefore := pre.CodeVersion

		// 测试注入：让包依赖一个不存在的包，使续改步骤 canAdmit=false（合法排队等待，不启动 Runner）。
		e.RegisterCommandHandler("test.p4d2-set-depends", func(e *Engine, cmd Command) (CommandResult, error) {
			st := e.runs[runID]
			pkg := st.Packages[pkgID]
			var deps []string
			if err := json.Unmarshal(cmd.Payload, &deps); err != nil {
				return CommandResult{Accepted: false}, err
			}
			pkg.Depends = deps
			return CommandResult{Accepted: true, RunID: runID, SessionID: st.SessionID, Status: pkg.Status}, nil
		})
		depRes, depErr := e.Submit(Command{ID: "p4d2-queued-set-depends", RunID: runID, Kind: "test.p4d2-set-depends", Payload: mustJSON([]string{"WP-0"})})
		if depErr != nil || !depRes.Accepted {
			t.Fatalf("set depends hook 失败: res=%+v err=%v", depRes, depErr)
		}
		res, err := manualReworkCmd(e, "p4d2-queued-rework", runID, pkgID, cand, "依赖未满足时人工打回（续改排队）", nil)
		if err != nil || !res.Accepted || res.Status != "rework-dispatched" || res.StepID == "" {
			t.Fatalf("停证已齐但 canAdmit 不满足时应 Accepted=true/rework-dispatched 且返回排队中的续改 StepID: res=%+v err=%v", res, err)
		}
		queuedResumeID := res.StepID
		p1 := e.Projection()
		pend1 := p1.Runs[runID].PendingManualRework
		if pend1 == nil || pend1.Status != manualReworkStatusResumeQueued || pend1.ResumeStepID != queuedResumeID || !strings.Contains(pend1.Detail, "依赖包") {
			t.Fatalf("排队续改时 PendingManualRework 应为 resume-queued + 依赖未满足原因: %+v", pend1)
		}
		pkg1 := pkgFromProj(p1, runID, pkgID)
		if pkg1.Status != PkgReworking || pkg1.ReworkRounds != 0 || pkg1.CodeVersion != codeBefore {
			t.Fatalf("排队续改时包应 PkgReworking、不耗轮/不推进 CodeVersion: %+v", pkg1)
		}
		rs1 := manualReworkSteps(p1.Runs[runID], pkgID, StepKindResume)
		if len(rs1) != 1 || rs1[0].ID != queuedResumeID || rs1[0].Status != StepQueued || rs1[0].Round != 0 || rs1[0].ReworkAttempt != 0 ||
			rs1[0].MemberID != "coder.c1" || rs1[0].Worktree != env.wtPath || rs1[0].BackendSessionID != "backend-coder.c1" {
			t.Fatalf("排队续改步骤字段不符: %+v", rs1)
		}
		resumeMu.Lock()
		calls1 := len(resumeCalls)
		resumeMu.Unlock()
		if calls1 != 0 {
			t.Fatalf("未准入的续改步骤不得启动 Runner，实际 %d 次", calls1)
		}
		if pc, ok := manualReadPending(t, env.repo, runID, pkgID); !ok || !pc.Invalidated || pc.InvalidatedByActionID != "p4d2-queued-rework" {
			t.Fatalf("排队续改时旧 pending 应已失效: %+v ok=%v", pc, ok)
		}

		// 崩溃/重启 + DisableAutoResumeQueued=true：queued 续改步骤不自动恢复，转 interrupted → pending needs-human，不调 Runner。
		root := e.Store().Root()
		p4d2Close(t, e, stStore)
		var failCalls atomic.Int32
		reopened, _ := p4d2Reopen(t, root, RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
			failCalls.Add(1)
			return StepResult{}, errors.New("DisableAutoResumeQueued 下不得自动恢复 queued 续改/调 Runner")
		}), true)
		time.Sleep(200 * time.Millisecond)
		rp := reopened.Projection()
		rpRun := rp.Runs[runID]
		rpPkg := pkgFromProj(rp, runID, pkgID)
		pm := rpRun.PendingManualRework
		if pm == nil || pm.Status != manualReworkStatusNeedsHuman || pm.ResumeStepID != "" || pm.ActionID != "p4d2-queued-rework" ||
			!strings.Contains(pm.Detail, "从未启动") || !strings.Contains(pm.Detail, "interrupted") {
			t.Fatalf("重启禁用自动恢复 queued 续改后应 needs-human + 真实原因（不自动重派）: %+v", pm)
		}
		if failCalls.Load() != 0 {
			t.Fatalf("DisableAutoResumeQueued 下不得自动启动续改 Runner，实际 %d 次", failCalls.Load())
		}
		rs2 := manualReworkSteps(rpRun, pkgID, StepKindResume)
		if len(rs2) != 1 || rs2[0].ID != queuedResumeID || rs2[0].Status != StepInterrupted {
			t.Fatalf("历史 queued 续改步骤应转 interrupted 且不新增第二个续改: %+v", rs2)
		}
		if rpPkg.Status != PkgNeedsHuman || !rpRun.NeedsHuman || !strings.Contains(rpPkg.Reason, "人工打回无法继续") ||
			!strings.Contains(rpPkg.Reason, "从未启动") || !strings.Contains(rpPkg.Reason, "interrupted") {
			t.Fatalf("重启后包/run 应 needs-human + 真实原因（续改从未启动/interrupted）: pkg=%+v run.NeedsHuman=%v", rpPkg, rpRun.NeedsHuman)
		}
		if _, ok := manualFeedHas(reopened, runID, "人工打回需人工处理"); !ok {
			t.Fatal("重启 queued 续改 → needs-human 应写真实 feed")
		}
		// 用正常 Runner 再次真实重开（状态已是 needs-human 等待人工处理；loadFromDisk 不应自动 resume 或调 Runner）。
		p4d2Close(t, reopened, reopened.Store())
		reopened2, _ := p4d2Reopen(t, root, runner, true)
		time.Sleep(100 * time.Millisecond)
		if pr := reopened2.Projection(); pr.Runs[runID].PendingManualRework == nil || pr.Runs[runID].PendingManualRework.Status != manualReworkStatusNeedsHuman {
			t.Fatalf("再次重开 needs-human 待办应保持: %+v", pr.Runs[runID].PendingManualRework)
		}
		resumeMu.Lock()
		callsBeforeRecovery := len(resumeCalls)
		resumeMu.Unlock()
		if callsBeforeRecovery != 0 {
			t.Fatalf("needs-human 待办在人工处理前不得自动调 Runner: %d", callsBeforeRecovery)
		}
		// I-2：needs-human 终态必须能从卡片点 rework 恢复。此时候选字段已在派发续改时清空，卡片必须回退展示
		// PendingManualRework.CandidateSHA（approval 恢复入口）；本地无硬障碍（成员未锁/未发布/上下文齐）→ rework Enabled。
		{
			prCards := reopened2.Projection()
			rNow := prCards.Runs[runID]
			sessNow := reopened2.sessions[rNow.SessionID]
			pkgNow := rNow.Packages[pkgID]
			if enabled, why := manualReworkClaim(&rNow, sessNow, pkgNow); !enabled || why != "" {
				t.Fatalf("I-2：needs-human 待办本地无硬障碍时 rework claim 必须 enabled: enabled=%v why=%q", enabled, why)
			}
			approval, ok := cardByKind(prCards.Cards, CardKindApproval)
			if !ok {
				t.Fatalf("I-2：needs-human 待办 + 清空候选字段后应发 approval 卡作为 rework 恢复入口: cards=%v", cardIDs(prCards.Cards))
			}
			if approval.Approval == nil || approval.Approval.CandidateSHA != cand || !strings.Contains(approval.ID, cand) {
				t.Fatalf("I-2：approval 卡必须回退到同包 PendingManualRework.CandidateSHA=%s: %+v", cand, approval)
			}
			if !strings.Contains(approval.Summary, "needs-human") || !strings.Contains(approval.Summary, "旧候选/旧待验收绑定已失效") {
				t.Fatalf("I-2：needs-human 待办 approval 摘要应如实说明恢复条件: %q", approval.Summary)
			}
			if ap := manualCardPrimaryAction(t, approval); ap.Enabled || !strings.Contains(ap.Reason, "needs-human") {
				t.Fatalf("I-2：needs-human 待办 approve 仍必须 disabled + 真实原因: %+v", ap)
			}
			if rw := manualCardReworkAction(t, approval); !rw.Enabled || rw.Reason != "" || rw.CommandKind != CmdManualRework || !rw.Dangerous {
				t.Fatalf("I-2：needs-human 待办本地无硬障碍时卡片 rework 必须 enabled（新 ActionID 恢复入口）: %+v", rw)
			}
			if _, ok := cardByKind(prCards.Cards, CardKindMerge); ok {
				t.Fatal("I-2：无 pending 字段的 needs-human 待办不得发 merge 卡（避免互斥抑制 approval 恢复入口）")
			}
			assertCardsClaimsP4b(t, prCards.Cards)

			// 同 ID 重放旧 payload：ledger 仍在时返回旧的成功结果（Duplicate，旧结果不改写当前持久状态）；
			// 不得重新取消/重复派发/推进状态/新增步骤/调 Runner。
			oldReason := "依赖未满足时人工打回（续改排队）"
			stepCountBeforeReplay := len(rNow.StepOrder)
			dup, dupErr := manualReworkCmd(reopened2, "p4d2-queued-rework", runID, pkgID, cand, oldReason, nil)
			if dupErr != nil || !dup.Accepted || !dup.Duplicate || dup.Status != "rework-dispatched" || dup.StepID != queuedResumeID {
				t.Fatalf("I-2：同 ID 同 payload 重放应返回 ledger 旧 Duplicate 结果且无副作用: res=%+v err=%v", dup, dupErr)
			}
			afterDup := reopened2.Projection()
			ar := afterDup.Runs[runID]
			if len(ar.StepOrder) != stepCountBeforeReplay || ar.PendingManualRework == nil ||
				ar.PendingManualRework.Status != manualReworkStatusNeedsHuman || ar.PendingManualRework.ResumeStepID != "" ||
				ar.PendingManualRework.ActionID != "p4d2-queued-rework" {
				t.Fatalf("同 ID 重放不得产生新副作用/改变 needs-human 待办: pending=%+v steps=%d", ar.PendingManualRework, len(ar.StepOrder))
			}
			if failCalls.Load() != 0 {
				t.Fatalf("同 ID 重放不得调用 Runner: %d", failCalls.Load())
			}
			// 模拟该 ActionID 的 ledger 条目丢失：按业务 PendingManualRework 对账必须返回旧 needs-human 幂等结果（Duplicate）。
			reopened2.RegisterCommandHandler("test.p4d2-drop-queued-ledger", func(e *Engine, cmd Command) (CommandResult, error) {
				delete(e.ledger, "p4d2-queued-rework")
				return CommandResult{Accepted: true, RunID: runID, Status: "ledger-dropped"}, nil
			})
			if dropRes, dropErr := reopened2.Submit(Command{ID: "p4d2-queued-drop-ledger", RunID: runID, Kind: "test.p4d2-drop-queued-ledger", Payload: mustJSON("drop")}); dropErr != nil || !dropRes.Accepted {
				t.Fatalf("drop queued ledger hook 失败: res=%+v err=%v", dropRes, dropErr)
			}
			bizDup, bizErr := manualReworkCmd(reopened2, "p4d2-queued-rework", runID, pkgID, cand, oldReason, nil)
			if bizErr == nil || !errors.Is(bizErr, ErrBadCommand) || bizDup.Accepted || !bizDup.Duplicate || bizDup.Status != manualReworkStatusNeedsHuman ||
				!strings.Contains(bizDup.Reason, "从未启动") || !strings.Contains(bizDup.Reason, "interrupted") {
				t.Fatalf("I-2：ledger 丢失后同 ID 同 payload 重放应按业务 pending 返回旧 needs-human 幂等结果（Duplicate）: res=%+v err=%v", bizDup, bizErr)
			}
			if _, still := reopened2.ledger["p4d2-queued-rework"]; still {
				t.Fatal("needs-human 幂等结果（ErrBadCommand）不得被缓存进 ledger")
			}
			// 同 ID 异 payload：ErrDuplicateID（不二次执行）。
			if diffRes, diffErr := manualReworkCmd(reopened2, "p4d2-queued-rework", runID, pkgID, cand, "同 ID 换原因试图绕过", nil); diffErr == nil || !errors.Is(diffErr, ErrDuplicateID) || diffRes.Duplicate {
				t.Fatalf("I-2：同 ID 异 payload 必须 ErrDuplicateID: res=%+v err=%v", diffRes, diffErr)
			}
			if rr := reopened2.Projection().Runs[runID]; len(rr.StepOrder) != stepCountBeforeReplay ||
				rr.PendingManualRework == nil || rr.PendingManualRework.Status != manualReworkStatusNeedsHuman ||
				rr.PendingManualRework.ActionID != "p4d2-queued-rework" || failCalls.Load() != 0 {
				t.Fatalf("重放/异 payload 拒绝不得产生新步骤或改变 needs-human 待办: pending=%+v steps=%d calls=%d", rr.PendingManualRework, len(rr.StepOrder), failCalls.Load())
			}
		}

		// 恢复：人工处理依赖后（测试注入清除 Depends），用新 ActionID 重试；旧 interrupted 步骤从未启动、不阻断，重新派发新续改并完成。
		reopened2.RegisterCommandHandler("test.p4d2-clear-depends", func(e *Engine, cmd Command) (CommandResult, error) {
			st := e.runs[runID]
			pkg := st.Packages[pkgID]
			pkg.Depends = nil
			return CommandResult{Accepted: true, RunID: runID, SessionID: st.SessionID, Status: pkg.Status}, nil
		})
		clearRes, clearErr := reopened2.Submit(Command{ID: "p4d2-queued-clear-depends", RunID: runID, Kind: "test.p4d2-clear-depends", Payload: mustJSON("clear")})
		if clearErr != nil || !clearRes.Accepted {
			t.Fatalf("clear depends hook 失败: res=%+v err=%v", clearRes, clearErr)
		}
		retryRes, retryErr := manualReworkCmd(reopened2, "p4d2-queued-retry", runID, pkgID, cand, "人工处理依赖后用新动作重试人工打回", nil)
		if retryErr != nil || !retryRes.Accepted || retryRes.Status != "rework-dispatched" || retryRes.StepID == "" || retryRes.StepID == queuedResumeID {
			t.Fatalf("人工处理依赖后新动作重试应重新派发新续改并受理: res=%+v err=%v", retryRes, retryErr)
		}
		waitCond(t, 90*time.Second, "恢复重试的新续改应完成（AwaitingReview/pending 清/run 不再 needs-human）", func() bool {
			pr := reopened2.Projection()
			pk := pkgFromProj(pr, runID, pkgID)
			return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil && !pr.Runs[runID].NeedsHuman
		})
		fin := reopened2.Projection()
		finRun := fin.Runs[runID]
		finPkg := pkgFromProj(fin, runID, pkgID)
		if finPkg.ReworkRounds != 0 || finPkg.CodeVersion != codeBefore+1 || finPkg.ReviewCandidateSHA != "" || finPkg.ApprovedSHA != "" ||
			finPkg.PendingDigest != "" || finPkg.PendingCandidateSHA != "" || finPkg.ReviewPassed {
			t.Fatalf("恢复续改完成状态不符: %+v", finPkg)
		}
		allResume := manualReworkSteps(finRun, pkgID, StepKindResume)
		if len(allResume) != 2 {
			t.Fatalf("应保留旧 interrupted 续改 + 新 done 续改共 2 个步骤，实际 %d: %+v", len(allResume), allResume)
		}
		oldStep, newStep := allResume[0], allResume[1]
		if oldStep.ID != queuedResumeID || oldStep.Status != StepInterrupted || newStep.ID != retryRes.StepID || newStep.Status != StepDone {
			t.Fatalf("旧 interrupted 步骤不得重跑，新续改应 done: old=%+v new=%+v", oldStep, newStep)
		}
		if newStep.MemberID != "coder.c1" || newStep.Worktree != env.wtPath || newStep.BackendSessionID != "backend-coder.c1" || newStep.Round != 0 || newStep.ReworkAttempt != 0 {
			t.Fatalf("新续改步骤绑定/轮次不符: %+v", newStep.StepSpec)
		}
		if failCalls.Load() != 0 {
			t.Fatalf("恢复重试前后旧 interrupted 步骤从未被重跑: %d", failCalls.Load())
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got == cand {
			t.Fatal("恢复续改应真实产生新 HEAD")
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("恢复续改不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		if pc, ok := manualReadPending(t, env.repo, runID, pkgID); !ok || !pc.Invalidated || pc.Published || pc.Digest != digest {
			t.Fatalf("恢复后旧 pending 应保持失效/未发布: %+v ok=%v", pc, ok)
		}
	})
}
