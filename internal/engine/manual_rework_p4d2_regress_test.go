package engine

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
)

// TestManualReworkQueuedResumeLaunchFailureAbortsAndRecovers 是复审 J-1 的真实回归：
// resume-queued（依赖未满足）→ 解除依赖走通用队列 scheduleAfterChange 的 launchStep → 该次 Resume launch 的
// running 落盘失败一次（persistRunTestHook）→ 必须与 advance 直接启动路径一致地 abort（清假 attempt、释放未启动写域
// 预留、WriteNone/StepNeedsHuman/Err），并 markManualReworkNeedsHuman 做真实 needs-human 归约（保留 pending/墓碑、
// 不自动重派、feed/事件一次）；随后新 ActionID 重试必须成功派发并完成续改（不得因“未释放写键”永久 needs-human）。
func TestManualReworkQueuedResumeLaunchFailureAbortsAndRecovers(t *testing.T) {
	env := newAutoMergeEnv(t, "run-p4d2-j1-queued", nil)
	runID := env.runID
	const pkgID = "WP-1"
	const actionA = "p4d2-j1-rework-a"

	var runnerCalls, resumeCalls atomic.Int32
	normalRunner := autoNormalRunner()
	resumeWriter := autoWriterRunner(
		func(spec StepSpec) string { return "src/a.txt" },
		func(spec StepSpec) string { return "package WP-1 manual rework after queued launch failure\n" },
	)
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		runnerCalls.Add(1)
		if spec.Kind == StepKindResume {
			resumeCalls.Add(1)
			return resumeWriter.Run(ctx, spec, emit)
		}
		return normalRunner.Run(ctx, spec, emit)
	})
	e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
	t.Cleanup(func() {
		_ = e.Close()
		_ = stStore.Close()
	})

	specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
		agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	cand := manualGatedPassPending(t, env, e, pkgID, specs, "p4d2-j1-queued")
	codeBefore := pkgFromProj(e.Projection(), runID, pkgID).CodeVersion
	if runnerCalls.Load() != 1 {
		t.Fatalf("前置：仅初始写者应调用 Runner 一次，实际 %d", runnerCalls.Load())
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
		t.Fatalf("前置：候选 HEAD 不符: %s != %s", got, cand)
	}

	// 注入未发布依赖：受理时 canAdmit=false → 续改真实排队（resume-queued），不启动 Runner。
	e.RegisterCommandHandler("test.p4d2-j1-set-depends", func(e *Engine, cmd Command) (CommandResult, error) {
		st := e.runs[runID]
		var deps []string
		if err := json.Unmarshal(cmd.Payload, &deps); err != nil {
			return CommandResult{Accepted: false}, err
		}
		st.Packages[pkgID].Depends = deps
		return CommandResult{Accepted: true, RunID: runID, SessionID: st.SessionID, Status: st.Packages[pkgID].Status}, nil
	})
	if depRes, depErr := e.Submit(Command{ID: "p4d2-j1-set-depends", RunID: runID, Kind: "test.p4d2-j1-set-depends", Payload: mustJSON([]string{"WP-0"})}); depErr != nil || !depRes.Accepted {
		t.Fatalf("set-depends hook 失败: res=%+v err=%v", depRes, depErr)
	}
	resA, errA := manualReworkCmd(e, actionA, runID, pkgID, cand, "依赖未满足时人工打回（续改排队，队列启动失败回归）", nil)
	if errA != nil || !resA.Accepted || resA.Status != "rework-dispatched" || resA.StepID == "" {
		t.Fatalf("前置：依赖未满足时人工打回应受理并排队: res=%+v err=%v", resA, errA)
	}
	resumeAID := resA.StepID
	pA := e.Projection()
	if pm := pA.Runs[runID].PendingManualRework; pm == nil || pm.Status != manualReworkStatusResumeQueued || pm.ResumeStepID != resumeAID || pm.ActionID != actionA {
		t.Fatalf("前置：应为 resume-queued 且指向排队续改步骤: %+v", pm)
	}
	if s := pA.Runs[runID].Steps[resumeAID]; s == nil || s.Status != StepQueued {
		t.Fatalf("前置：续改步骤应 queued: %+v", s)
	}
	if resumeCalls.Load() != 0 || runnerCalls.Load() != 1 {
		t.Fatalf("前置：排队续改不得启动 Runner: resume=%d total=%d", resumeCalls.Load(), runnerCalls.Load())
	}

	// 解除依赖走真实通用队列调度（custom handler 自带的 dispatch 收尾持久化=第 1 次；scheduleAfterChange 队列 launchStep
	// 的 running 落盘=第 2 次，被注入失败一次）。之后 mark/收尾 persist 正常成功。
	injected := errors.New("injected queued-resume launch persist failure")
	var persistCalls atomic.Int32
	e.persistRunTestHook = func(string) error {
		if persistCalls.Add(1) == 2 {
			return injected
		}
		return nil
	}
	e.RegisterCommandHandler("test.p4d2-j1-clear-depends", func(e *Engine, cmd Command) (CommandResult, error) {
		st := e.runs[runID]
		pkg := st.Packages[pkgID]
		pkg.Depends = nil
		// 已创建的排队续改步骤在创建时冻结了 step.Depends；真实场景依赖包发布后 canAdmit 会放行，
		// 这里等价地解除排队步骤副本上的依赖（测试注入）。
		if st.PendingManualRework != nil && st.PendingManualRework.ResumeStepID != "" {
			if qs := st.Steps[st.PendingManualRework.ResumeStepID]; qs != nil {
				qs.Depends = nil
			}
		}
		return CommandResult{Accepted: true, RunID: runID, SessionID: st.SessionID, Status: st.Packages[pkgID].Status}, nil
	})
	clearRes, clearErr := e.Submit(Command{ID: "p4d2-j1-clear-depends", RunID: runID, Kind: "test.p4d2-j1-clear-depends", Payload: mustJSON("clear")})
	e.persistRunTestHook = nil
	if clearErr != nil || !clearRes.Accepted {
		t.Fatalf("clear-depends hook 失败: res=%+v err=%v", clearRes, clearErr)
	}
	if persistCalls.Load() < 3 {
		t.Fatalf("前置：解除依赖应触发 dispatch/队列 launch 失败/needs-human 持久化至少 3 次，实际 %d", persistCalls.Load())
	}

	pr := e.Projection()
	run := pr.Runs[runID]
	pk := pkgFromProj(pr, runID, pkgID)
	pend := run.PendingManualRework
	if pend == nil || pend.Status != manualReworkStatusNeedsHuman || pend.ResumeStepID != resumeAID || pend.ActionID != actionA ||
		!strings.Contains(pend.Detail, "启动失败") || !strings.Contains(pend.Detail, injected.Error()) {
		t.Fatalf("J-1：队列启动失败必须 needs-human + 真实启动失败原因（保留 pending/ResumeStepID）: %+v", pend)
	}
	if !run.NeedsHuman || pk.Status != PkgNeedsHuman || !strings.Contains(pk.Reason, "启动失败") ||
		pk.AutoBlockedReason == "" || pk.AutoBlockedReason != pk.Reason {
		t.Fatalf("J-1：队列启动失败后 run/包应 needs-human + 真实原因: runNeedsHuman=%v runReason=%q pkg=%+v", run.NeedsHuman, run.Reason, pk)
	}
	s := run.Steps[resumeAID]
	if s == nil || s.Status != StepNeedsHuman || s.WriteState != WriteNone || s.CancelRequested ||
		!strings.Contains(s.Err, "未能启动") || !strings.Contains(s.Err, injected.Error()) {
		t.Fatalf("J-1：队列启动失败续改步骤必须 abort 收口为 StepNeedsHuman/WriteNone/Err: %+v", s)
	}
	if pk.ActiveStepID != resumeAID {
		t.Fatalf("J-1：ActiveStepID 应与收口步骤一致: active=%q resume=%q", pk.ActiveStepID, resumeAID)
	}
	if _, still := e.attempts[resumeAID]; still {
		t.Fatalf("J-1：队列启动失败后不得残留假 attempt: %s", resumeAID)
	}
	if resumeCalls.Load() != 0 || runnerCalls.Load() != 1 {
		t.Fatalf("J-1：队列 launch 失败发生在 Runner 启动前，不得调用 Runner: resume=%d total=%d", resumeCalls.Load(), runnerCalls.Load())
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
		t.Fatalf("J-1：队列启动失败后 HEAD 不得变化: %s != %s", got, cand)
	}
	// 写域预留必须已释放且无 Unknown 屏障；否则后续新 ActionID 会被 handover barrier 以“未释放写键”永久 needs-human。
	if ts, ok, terr := e.scopes.Tombstone(scopeIntentID(s)); terr != nil || !ok {
		t.Fatalf("J-1：已启动过的续改应预留过写域墓碑，应可读: ok=%v err=%v", ok, terr)
	} else if unrel := unreleasedWriteKeys(ts); len(unrel) > 0 || ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
		t.Fatalf("J-1：abort 后写域预留必须释放、无 Unknown 屏障: unreleased=%v tombstone=%+v", unrel, ts)
	}

	// 事件/feed 一次且真实：manual-rework needs-human 审计 1 条；不得重复写通用 step-needs-human feed。
	js, rerr := e.Store().ReadEvents(runID)
	if rerr != nil {
		t.Fatal(rerr)
	}
	needsEvents := 0
	for _, rec := range js.Records {
		if rec.Kind != "manual-rework" {
			continue
		}
		var d map[string]any
		if json.Unmarshal(rec.Data, &d) != nil {
			continue
		}
		if d["actionId"] == actionA && d["status"] == manualReworkStatusNeedsHuman {
			needsEvents++
		}
	}
	if needsEvents != 1 {
		t.Fatalf("J-1：needs-human 审计事件应恰好 1 条，实际 %d", needsEvents)
	}
	if e.feedHasMessage(runID, "feed-system-step-needs-human-"+resumeAID) {
		t.Fatal("J-1：人工续改队列启动失败不应走通用 step-needs-human feed（避免与人工打回 feed 重复）")
	}
	if msgs, ferr := e.feed.Read(runID); ferr != nil {
		t.Fatalf("read feed: %v", ferr)
	} else {
		n := 0
		for _, m := range msgs {
			if strings.Contains(m.Body, "人工打回需人工处理") {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("J-1：人工打回 needs-human feed 应恰好 1 条，实际 %d", n)
		}
	}

	// 再触发 advance/schedule：needs-human 必须早返回，不复活 dispatched/queued、不重试 launch。
	e.RegisterCommandHandler("test.p4d2-j1-advance", func(e *Engine, cmd Command) (CommandResult, error) {
		e.advancePendingManualRework()
		return CommandResult{Accepted: true, RunID: runID, SessionID: e.runs[runID].SessionID, Status: "advanced"}, nil
	})
	if advRes, advErr := e.Submit(Command{ID: "p4d2-j1-advance", RunID: runID, Kind: "test.p4d2-j1-advance", Payload: mustJSON("again")}); advErr != nil || !advRes.Accepted {
		t.Fatalf("advance 触发命令失败: res=%+v err=%v", advRes, advErr)
	}
	pr2 := e.Projection()
	if pm2 := pr2.Runs[runID].PendingManualRework; pm2 == nil || pm2.Status != manualReworkStatusNeedsHuman || pm2.ResumeStepID != resumeAID || pm2.ActionID != actionA {
		t.Fatalf("J-1：advance 不得把 needs-human 复活为重派: %+v", pm2)
	}
	if s2 := pr2.Runs[runID].Steps[resumeAID]; s2 == nil || s2.Status != StepNeedsHuman || s2.WriteState != WriteNone {
		t.Fatalf("J-1：advance 不得复活假 Running/改写收口步骤: %+v", s2)
	}
	if len(manualReworkSteps(pr2.Runs[runID], pkgID, StepKindResume)) != 1 || runnerCalls.Load() != 1 {
		t.Fatalf("J-1：advance 后不得新建步骤/自动重派 Runner: resumeSteps=%d calls=%d", len(manualReworkSteps(pr2.Runs[runID], pkgID, StepKindResume)), runnerCalls.Load())
	}

	// 新 ActionID 重试（同包同候选，改 Reason 原文）：旧失败续改不得阻断；写域预留已释放 → 可重新派发并完成。
	retryRes, retryErr := manualReworkCmd(e, "p4d2-j1-rework-b", runID, pkgID, cand, "人工处理续改排队启动失败后用新动作重试", nil)
	if retryErr != nil || !retryRes.Accepted || retryRes.Status != manualReworkStatusDispatched || retryRes.StepID == "" || retryRes.StepID == resumeAID {
		t.Fatalf("J-1：新 ActionID 重试应可恢复派发（不得被旧未释放写键永久 needs-human）: res=%+v err=%v", retryRes, retryErr)
	}
	waitCond(t, 90*time.Second, "J-1：新 ActionID 续改应完成（AwaitingReview/pending 清/run 不再 needs-human）", func() bool {
		pr := e.Projection()
		pk := pkgFromProj(pr, runID, pkgID)
		return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil && !pr.Runs[runID].NeedsHuman
	})
	finProj := e.Projection()
	finRun := finProj.Runs[runID]
	finPkg := pkgFromProj(finProj, runID, pkgID)
	if finRun.NeedsHuman {
		t.Fatalf("J-1：重试续改成功后 run.NeedsHuman 应清理: reason=%q", finRun.Reason)
	}
	if finPkg.ReworkRounds != 0 || finPkg.CodeVersion != codeBefore+1 {
		t.Fatalf("J-1：重试续改不得耗自动轮并应推进 CodeVersion 一次: rounds=%d code=%d(before %d)", finPkg.ReworkRounds, finPkg.CodeVersion, codeBefore)
	}
	if resumeCalls.Load() != 1 || runnerCalls.Load() != 2 {
		t.Fatalf("J-1：仅重试续改应再调用 Runner 一次（总 2）: resume=%d total=%d", resumeCalls.Load(), runnerCalls.Load())
	}
	if old := finRun.Steps[resumeAID]; old == nil || old.Status != StepNeedsHuman || old.WriteState != WriteNone {
		t.Fatalf("J-1：旧队列启动失败续改步骤应保留 needs-human/none: %+v", old)
	}
	if len(manualReworkSteps(finRun, pkgID, StepKindResume)) != 2 {
		t.Fatalf("J-1：应保留旧失败续改 + 新完成续改共 2 个步骤，实际 %d", len(manualReworkSteps(finRun, pkgID, StepKindResume)))
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got == cand {
		t.Fatal("J-1：重试续改应真实产生新 HEAD")
	}
}

// TestManualReworkClearsSameOriginRunNeedsHumanAfterTakeover 是独立审核 I-1 的真实回归：
//
//	(a) 在飞自动打回已 EvDelivered 但未写代码，被 manual.rework 取消：finishStep 取消分支的 delivered 会再次把
//	    run 置 needs-human（并消耗自动轮）。人工接管续改成功后 st.NeedsHuman 必须被同源清理；之后为该新候选重新
//	    收齐分片并出现 blocker 时，新的自动 StepKindRework 必须能真实被准入并启动 Runner（不被陈旧 needs-human 永久卡住）。
//	(b) 普通 runner 失败（delivery.go 写 st.Reason="步骤执行失败: "+pkg.Reason）后 manual.rework→续改完成：
//	    st.NeedsHuman 必须清理、续改成功、不耗自动轮；只清同源。
func TestManualReworkClearsSameOriginRunNeedsHumanAfterTakeover(t *testing.T) {
	t.Run("delivered_auto_rework_cancelled_then_resume_keeps_auto_rework_admissible", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-i1-delivered", nil)
		runID := env.runID
		const pkgID = "WP-1"

		var reworkCalls atomic.Int32
		delivered := make(chan struct{})
		var deliveredOnce sync.Once
		cancelSeen := make(chan struct{})
		var cancelOnce sync.Once
		releaseStop := make(chan struct{})
		var releaseOnce sync.Once
		var reworkMu sync.Mutex
		reworkIDs := make([]string, 0)

		writeRunner := autoNormalRunner()
		resumeWriter := autoWriterRunner(
			func(spec StepSpec) string { return "src/a.txt" },
			func(spec StepSpec) string { return "package WP-1 manual rework after delivered cancel\n" },
		)
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			switch spec.Kind {
			case StepKindRework:
				n := reworkCalls.Add(1)
				reworkMu.Lock()
				reworkIDs = append(reworkIDs, spec.ID)
				reworkMu.Unlock()
				if n == 1 {
					// 第一轮自动打回：真实报告 prompt 已送达（EvDelivered），但尚未发生代码写入；保持运行直到被人工打回取消。
					emit(StepEvent{RunID: runID, StepID: spec.ID, MemberID: spec.MemberID, Kind: EvDelivered, Delivered: true})
					deliveredOnce.Do(func() { close(delivered) })
					<-ctx.Done()
					cancelOnce.Do(func() { close(cancelSeen) })
					<-releaseStop
					facts := *provenStop()
					facts.Requested = true
					emit(StepEvent{RunID: runID, StepID: spec.ID, MemberID: spec.MemberID, Kind: EvStopFacts, StopFacts: &facts})
					return StepResult{SessionID: spec.BackendSessionID, Err: ctx.Err(), ExitCode: 1, Delivered: true, WriteState: WriteNone, StopFacts: &facts}, nil
				}
				// 第二轮自动打回：只需证明被真实准入/启动；立即以未写入失败收口，不阻塞测试收尾。
				return StepResult{SessionID: spec.BackendSessionID, Err: errors.New("second auto rework observed (intentional, no write)"), ExitCode: 1, Delivered: false, WriteState: WriteNone}, nil
			case StepKindResume:
				return resumeWriter.Run(ctx, spec, emit)
			default:
				return writeRunner.Run(ctx, spec, emit)
			}
		})
		e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
		t.Cleanup(func() {
			_ = e.Close()
			_ = stStore.Close()
		})
		t.Cleanup(func() {
			select {
			case <-releaseStop:
			default:
				releaseOnce.Do(func() { close(releaseStop) })
			}
		})

		specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
			agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, pkgID, PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		first := autoSubmitShardRaw(t, e, runID, pkgID, specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "p4d2-i1-delivered-shard-1")
		if !first.Accepted {
			t.Fatalf("首片 pass 应受理: %+v", first)
		}
		// 第二片 blocker → 真实自动 StepKindRework 派出；等它真实 EvDelivered（未写代码）。
		blocker := autoSubmitShardRaw(t, e, runID, pkgID, specs[1].ShardID, "reviewer.main", cand, blockerReviewJSON("B-P4D2-I1"), meta, "p4d2-i1-delivered-shard-2-blocker")
		if !blocker.Accepted {
			t.Fatalf("第二片 blocker 应受理: %+v", blocker)
		}
		select {
		case <-delivered:
		case <-time.After(30 * time.Second):
			t.Fatal("等待自动打回 EvDelivered 超时")
		}
		// gated fail 让包进入允许人工打回的 PkgNeedsHuman（保留在飞自动打回）。
		badRes, badErr := e.Submit(Command{
			ID: "p4d2-i1-delivered-gate-fail", RunID: runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: "reviewer.main"}),
		})
		if badErr != nil || !badRes.Accepted || badRes.Status != PkgNeedsHuman {
			t.Fatalf("前置：gated fail 应把包归约 needs-human: res=%+v err=%v", badRes, badErr)
		}
		preRun := e.Projection().Runs[runID]
		preReworks := manualReworkSteps(preRun, pkgID, StepKindRework)
		if len(preReworks) != 1 || preReworks[0].Status != StepRunning || !preReworks[0].Delivered {
			t.Fatalf("前置：应有唯一在飞、已 EvDelivered 的自动打回: %+v", preReworks)
		}
		firstReworkID := preReworks[0].ID
		codeBefore := pkgFromProj(e.Projection(), runID, pkgID).CodeVersion

		// ---- 人工打回：取消已送达未写入的自动打回；停证回流后 delivered 分支会把 run 置 needs-human ----
		res, err := manualReworkCmd(e, "p4d2-i1-delivered-rework", runID, pkgID, cand, "人工打回：自动打回已送达但未写入，由人工接管", nil)
		if err != nil || !res.Accepted || res.Status != manualReworkStatusWaiting {
			t.Fatalf("在飞人工打回应 Accepted/Status=waiting: res=%+v err=%v", res, err)
		}
		select {
		case <-cancelSeen:
		case <-time.After(15 * time.Second):
			t.Fatal("manual.rework 必须真实取消在飞 Runner（ctx）")
		}
		releaseOnce.Do(func() { close(releaseStop) })

		waitCond(t, 90*time.Second, "人工接管续改完成（AwaitingReview/PendingManualRework 清）", func() bool {
			pr := e.Projection()
			pk := pkgFromProj(pr, runID, pkgID)
			return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil
		})
		finProj := e.Projection()
		finRun := finProj.Runs[runID]
		finPkg := pkgFromProj(finProj, runID, pkgID)
		if finRun.NeedsHuman || finRun.Reason != "" {
			t.Fatalf("I-1：人工接管续改成功后 run.NeedsHuman 必须被同源清理（否则永久卡住后续自动打回）: needsHuman=%v reason=%q", finRun.NeedsHuman, finRun.Reason)
		}
		if finPkg.ReworkRounds != 1 {
			t.Fatalf("已 EvDelivered 的自动打回轮次应按既有语义计数为 1（人工续改不耗轮）: %d", finPkg.ReworkRounds)
		}
		if finPkg.CodeVersion != codeBefore+1 {
			t.Fatalf("续改完成应推进 CodeVersion 一次: before=%d after=%d", codeBefore, finPkg.CodeVersion)
		}
		newHead := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		if newHead == cand {
			t.Fatal("人工续改应真实产生新 HEAD")
		}

		// ---- 新候选重新收齐分片 + 新 blocker：第二次自动打回必须能真实被准入（st.NeedsHuman 已清） ----
		meta2 := autoTestMeta(t, env, e, runID, "reviewer.main", newHead, []string{"AC-1"}, []string{"src/a.txt"})
		pass2 := autoSubmitShardRaw(t, e, runID, pkgID, specs[0].ShardID, "reviewer.main", newHead, passReviewJSON(), meta2, "p4d2-i1-delivered-new-shard-1")
		if !pass2.Accepted {
			t.Fatalf("新候选首片 pass 应受理: %+v", pass2)
		}
		block2 := autoSubmitShardRaw(t, e, runID, pkgID, specs[1].ShardID, "reviewer.main", newHead, blockerReviewJSON("B-P4D2-I1-NEW"), meta2, "p4d2-i1-delivered-new-shard-2-blocker")
		if !block2.Accepted {
			t.Fatalf("新候选第二片 blocker 应受理: %+v", block2)
		}
		waitCond(t, 60*time.Second, "新候选 blocker 后第二次自动打回必须真实启动 Runner（不被陈旧 run.NeedsHuman 卡 queued）", func() bool {
			return reworkCalls.Load() >= 2
		})
		waitCond(t, 60*time.Second, "第二次自动打回步骤应真实终结（Runner 立即以未写入失败收口）", func() bool {
			r := e.Projection().Runs[runID]
			for _, s := range manualReworkSteps(r, pkgID, StepKindRework) {
				if s.ID != firstReworkID && s.Status == StepFailed {
					return true
				}
			}
			return false
		})
		reworkMu.Lock()
		ids := append([]string(nil), reworkIDs...)
		reworkMu.Unlock()
		if len(ids) != 2 || ids[0] != firstReworkID || ids[1] == firstReworkID {
			t.Fatalf("自动打回应真实被准入两次且第二次为新步骤: %v", ids)
		}
	})

	t.Run("ordinary_runner_failure_then_resume_clears_needs_human", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-i1-ordinary", nil)
		runID := env.runID
		const pkgID = "WP-1"
		const failStepID = "p4d2-i1-ordinary-fail-step"
		const failMsg = "boom-ordinary-step"

		normalRunner := autoNormalRunner()
		resumeWriter := autoWriterRunner(
			func(spec StepSpec) string { return "src/a.txt" },
			func(spec StepSpec) string { return "package WP-1 manual rework after ordinary failure\n" },
		)
		var resumeCalls atomic.Int32
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			switch {
			case spec.ID == failStepID:
				// 普通写步骤真实失败：delivery.go 走「步骤执行失败: <err>」分支，run.Reason 带前缀。
				return StepResult{SessionID: spec.BackendSessionID, Err: errors.New(failMsg), ExitCode: 1, WriteState: WriteNone, Delivered: false}, nil
			case spec.Kind == StepKindResume:
				resumeCalls.Add(1)
				return resumeWriter.Run(ctx, spec, emit)
			default:
				return normalRunner.Run(ctx, spec, emit)
			}
		})
		e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
		t.Cleanup(func() {
			_ = e.Close()
			_ = stStore.Close()
		})
		cand, _, _, _ := p4d2GatedManualSetup(t, env, e, runID, pkgID)
		pre := pkgFromProj(e.Projection(), runID, pkgID)
		codeBefore := pre.CodeVersion
		if pre.ReworkRounds != 0 || pre.ReviewCandidateSHA != cand || pre.PendingRework != nil {
			t.Fatalf("前置：初始候选状态不符: %+v", pre)
		}

		subRes, subErr := e.Submit(Command{
			ID: "p4d2-i1-ordinary-submit-step", RunID: runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{
				RunID: runID, StepID: failStepID, MemberID: "coder.c1", WorkPackageID: pkgID,
				Worktree: env.wtPath, Cwd: env.wtPath, Owns: []string{"src/a.txt"},
				Prompt: "普通写步骤（故意失败，用于 I-1 回归）", Kind: StepKindInitial,
			}),
		})
		if subErr != nil || !subRes.Accepted {
			t.Fatalf("提交同包普通步骤应受理: res=%+v err=%v", subRes, subErr)
		}
		waitCond(t, 30*time.Second, "普通 runner 失败应落为 run/包 needs-human（步骤执行失败: 前缀）", func() bool {
			pr := e.Projection()
			pk := pkgFromProj(pr, runID, pkgID)
			r := pr.Runs[runID]
			return r.NeedsHuman && r.Reason == "步骤执行失败: "+failMsg && pk.Status == PkgNeedsHuman && pk.Reason == failMsg
		})
		failProj := e.Projection()
		failRun := failProj.Runs[runID]
		failPkg := pkgFromProj(failProj, runID, pkgID)
		if failPkg.ReworkRounds != 0 || failPkg.ReviewCandidateSHA != cand {
			t.Fatalf("普通失败后前置：ReworkRounds 应 0、仍保留已核验候选: %+v", failPkg)
		}
		if fs := failRun.Steps[failStepID]; fs == nil || fs.Status != StepFailed || fs.WriteState != WriteNone {
			t.Fatalf("普通失败步骤状态应为 failed/none: %+v", fs)
		}

		// 人工打回接管：无在飞、失败步骤未写入已释放写域、初始写者可闭合 → 立即派发续改。
		mRes, mErr := manualReworkCmd(e, "p4d2-i1-ordinary-rework", runID, pkgID, cand, "人工接管普通步骤失败后打回修复", nil)
		if mErr != nil || !mRes.Accepted || mRes.Status != manualReworkStatusDispatched || mRes.StepID == "" {
			t.Fatalf("普通失败后 manual.rework 应立即派发续改: res=%+v err=%v", mRes, mErr)
		}
		waitCond(t, 90*time.Second, "普通失败人工接管续改完成（AwaitingReview/PendingManualRework 清）", func() bool {
			pr := e.Projection()
			pk := pkgFromProj(pr, runID, pkgID)
			return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil
		})
		finProj := e.Projection()
		finRun := finProj.Runs[runID]
		finPkg := pkgFromProj(finProj, runID, pkgID)
		if finRun.NeedsHuman || finRun.Reason != "" {
			t.Fatalf("I-1(b)：普通失败「步骤执行失败: %s」经人工接管续改成功后 run.NeedsHuman 必须清理: needsHuman=%v reason=%q", failMsg, finRun.NeedsHuman, finRun.Reason)
		}
		if finPkg.ReworkRounds != 0 || finPkg.CodeVersion != codeBefore+1 {
			t.Fatalf("普通失败后人工续改不得耗自动轮，且应推进 CodeVersion 一次: rounds=%d code=%d(before %d)", finPkg.ReworkRounds, finPkg.CodeVersion, codeBefore)
		}
		if finPkg.ReviewCandidateSHA != "" || finPkg.ReviewPassed || finPkg.PendingDigest != "" {
			t.Fatalf("续改完成后旧候选/旧 pending 应失效: %+v", finPkg)
		}
		if resumeCalls.Load() != 1 {
			t.Fatalf("续改 Runner 应恰好调用一次: %d", resumeCalls.Load())
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got == cand {
			t.Fatal("人工续改应真实产生新 HEAD")
		}
	})
}

// TestManualReworkLaunchFailureAndPersistFailure 是独立审核 I-4 的真实回归：
//   - launch 期间的 persistRun 失败（once 注入）：launchStep 已把步骤置 Running/StartedAt/attempts/ActionPlan 预留；
//     必须收口为 StepNeedsHuman/WriteNone/Err、清理假 attempt、释放未启动写域预留；状态机保持 needs-human（advance 早返回
//     不复活 dispatched/resume-queued、不自动重复 launch）；新 ActionID 重试可成功并完成续改。
//   - 受理落盘 persistRun 失败：返回 persisted-failed + ErrBadCommand（不缓存）；收尾流程落盘并真实派发续改后，同 ID 同 payload
//     重放按业务 pending（续改运行中）或已完成审计事件返回 Duplicate 当前真实状态，不重复取消/不重复 resume；完成后同 ID
//     异 payload 仍 ErrDuplicateID。
func TestManualReworkLaunchFailureAndPersistFailure(t *testing.T) {
	t.Run("launch_persist_failure_aborts_resume_step_and_recovers_with_new_action", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-i4-launch", nil)
		runID := env.runID
		const pkgID = "WP-1"

		var runnerCalls atomic.Int32
		normalRunner := autoNormalRunner()
		resumeWriter := autoWriterRunner(
			func(spec StepSpec) string { return "src/a.txt" },
			func(spec StepSpec) string { return "package WP-1 manual rework after launch failure\n" },
		)
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			runnerCalls.Add(1)
			if spec.Kind == StepKindResume {
				return resumeWriter.Run(ctx, spec, emit)
			}
			return normalRunner.Run(ctx, spec, emit)
		})
		e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
		t.Cleanup(func() {
			_ = e.Close()
			_ = stStore.Close()
		})

		specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
			agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		cand := manualGatedPassPending(t, env, e, pkgID, specs, "p4d2-i4-launch")
		if runnerCalls.Load() != 1 {
			t.Fatalf("前置：仅初始写者应调用 Runner 一次，实际 %d", runnerCalls.Load())
		}
		codeBefore := pkgFromProj(e.Projection(), runID, pkgID).CodeVersion
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
			t.Fatalf("前置：候选 HEAD 不符: %s != %s", got, cand)
		}

		// 注入：第 1 次 persist 是受理落盘（成功）；第 2 次是 launchStep 的 running 落盘（失败一次）。
		injected := errors.New("injected launch running-persist failure")
		var persistCalls atomic.Int32
		e.persistRunTestHook = func(string) error {
			if persistCalls.Add(1) == 2 {
				return injected
			}
			return nil
		}
		res, err := manualReworkCmd(e, "p4d2-i4-launch-a", runID, pkgID, cand, "人工打回：注入续改启动持久化失败", nil)
		e.persistRunTestHook = nil
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted {
			t.Fatalf("launch 持久化失败必须 ErrBadCommand/Accepted=false: res=%+v err=%v", res, err)
		}
		if res.Status != "needs-human" || !strings.Contains(res.Reason, "启动失败") || !strings.Contains(res.Reason, injected.Error()) {
			t.Fatalf("launch 持久化失败必须如实返回 needs-human + 启动失败原因: res=%+v", res)
		}
		if got := persistCalls.Load(); got < 3 {
			t.Fatalf("前置：应至少触发受理/launch/needs-human 三次持久化，实际 %d", got)
		}

		p := e.Projection()
		pr := p.Runs[runID]
		pk := pkgFromProj(p, runID, pkgID)
		pend := pr.PendingManualRework
		if pend == nil || pend.Status != manualReworkStatusNeedsHuman || pend.ResumeStepID == "" ||
			!strings.Contains(pend.Detail, "启动失败") || !strings.Contains(pend.Detail, injected.Error()) {
			t.Fatalf("launch 失败后 PendingManualRework 应为 needs-human+真实启动失败原因: %+v", pend)
		}
		if !pr.NeedsHuman || pk.Status != PkgNeedsHuman || !strings.Contains(pk.Reason, "启动失败") {
			t.Fatalf("launch 失败后 run/包应 needs-human+真实原因: runNeedsHuman=%v runReason=%q pkg=%+v", pr.NeedsHuman, pr.Reason, pk)
		}
		rs := manualReworkSteps(pr, pkgID, StepKindResume)
		if len(rs) != 1 || rs[0].ID != pend.ResumeStepID {
			t.Fatalf("launch 失败后应只有被收口的失败续改步骤: %+v", rs)
		}
		s := rs[0]
		if s.Status != StepNeedsHuman || s.WriteState != WriteNone || !strings.Contains(s.Err, "启动失败") || s.CancelRequested {
			t.Fatalf("launch 失败必须把假 Running 收口为 StepNeedsHuman/WriteNone/Err: %+v", s)
		}
		if pb := e.Projection().Runs[runID]; len(manualReworkSteps(pb, pkgID, StepKindResume)) != 1 {
			t.Fatal("launch 失败不得自动重复派发续改步骤")
		}
		if pk.ActiveStepID != s.ID {
			t.Fatalf("ActiveStepID 应与真实终结步骤一致: active=%q failed=%q", pk.ActiveStepID, s.ID)
		}
		if _, still := e.attempts[s.ID]; still {
			t.Fatalf("launch 失败后不得残留假 attempt: %s", s.ID)
		}
		if runnerCalls.Load() != 1 {
			t.Fatalf("launch 失败发生在启动 Runner 之前，不得调用 Runner: %d", runnerCalls.Load())
		}

		// 再触发若干次 advance/schedule：needs-human 必须早返回，不复活 dispatched/queued、不重试 launch。
		e.RegisterCommandHandler("test.p4d2-i4-advance", func(e *Engine, cmd Command) (CommandResult, error) {
			e.advancePendingManualRework()
			return CommandResult{Accepted: true, RunID: runID, Status: "advanced"}, nil
		})
		advRes, advErr := e.Submit(Command{ID: "p4d2-i4-launch-advance", RunID: runID, Kind: "test.p4d2-i4-advance", Payload: mustJSON("advance-again")})
		if advErr != nil || !advRes.Accepted {
			t.Fatalf("advance 触发命令失败: res=%+v err=%v", advRes, advErr)
		}
		p2 := e.Projection()
		pr2 := p2.Runs[runID]
		pend2 := pr2.PendingManualRework
		if pend2 == nil || pend2.Status != manualReworkStatusNeedsHuman || pend2.ResumeStepID != s.ID || !strings.Contains(pend2.Detail, "启动失败") {
			t.Fatalf("advance 不得把 needs-human 复活为 dispatched/resume-queued: %+v", pend2)
		}
		rs2 := manualReworkSteps(pr2, pkgID, StepKindResume)
		if len(rs2) != 1 || rs2[0].ID != s.ID || rs2[0].Status != StepNeedsHuman {
			t.Fatalf("advance 不得重试 launch/新建续改步骤: %+v", rs2)
		}
		if runnerCalls.Load() != 1 || persistCalls.Load() < 3 {
			t.Fatalf("advance 后仍不得自动 launch Runner: runnerCalls=%d persistCalls=%d", runnerCalls.Load(), persistCalls.Load())
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
			t.Fatalf("launch 失败后 HEAD 不得变化: %s != %s", got, cand)
		}

		// 新 ActionID 重试（同包同候选，改 Reason 原文）：旧失败续改步骤不得阻断；应重新派发并完成。
		retryRes, retryErr := manualReworkCmd(e, "p4d2-i4-launch-b", runID, pkgID, cand, "人工处理续改启动失败后用新动作重试", nil)
		if retryErr != nil || !retryRes.Accepted || retryRes.Status != manualReworkStatusDispatched || retryRes.StepID == "" || retryRes.StepID == s.ID {
			t.Fatalf("launch 失败后新 ActionID 重试应重新派发续改: res=%+v err=%v", retryRes, retryErr)
		}
		waitCond(t, 90*time.Second, "新 ActionID 重试的续改应完成（AwaitingReview/pending 清）", func() bool {
			pr := e.Projection()
			pk := pkgFromProj(pr, runID, pkgID)
			return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil
		})
		finProj := e.Projection()
		finRun := finProj.Runs[runID]
		finPkg := pkgFromProj(finProj, runID, pkgID)
		if finRun.NeedsHuman {
			t.Fatalf("重试续改成功后 run.NeedsHuman 应清理: reason=%q", finRun.Reason)
		}
		if finPkg.ReworkRounds != 0 || finPkg.CodeVersion != codeBefore+1 {
			t.Fatalf("重试续改不得耗自动轮并应推进 CodeVersion 一次: rounds=%d code=%d(before %d)", finPkg.ReworkRounds, finPkg.CodeVersion, codeBefore)
		}
		if runnerCalls.Load() != 2 {
			t.Fatalf("仅重试续改应再调用 Runner 一次（总 2）: %d", runnerCalls.Load())
		}
		if old := finRun.Steps[s.ID]; old == nil || old.Status != StepNeedsHuman {
			t.Fatalf("旧失败续改步骤应收口为 needs-human 并保留: %+v", old)
		}
		allResume := manualReworkSteps(finRun, pkgID, StepKindResume)
		if len(allResume) != 2 {
			t.Fatalf("应保留旧失败续改 + 新完成续改共 2 个步骤: %+v", allResume)
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got == cand {
			t.Fatal("重试续改应真实产生新 HEAD")
		}
	})

	t.Run("accept_persist_failure_not_cached_and_replays_idempotently", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-i4-persist", nil)
		runID := env.runID
		const pkgID = "WP-1"
		const actionID = "p4d2-i4-persist-a"
		const reason = "人工打回：注入受理持久化失败"

		resumeStarted := make(chan struct{})
		releaseResume := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		var resumeCalls atomic.Int32
		normalRunner := autoNormalRunner()
		resumeWriter := autoWriterRunner(
			func(spec StepSpec) string { return "src/a.txt" },
			func(spec StepSpec) string { return "package WP-1 manual rework after accept persist failure\n" },
		)
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if spec.Kind == StepKindResume {
				resumeCalls.Add(1)
				startOnce.Do(func() { close(resumeStarted) })
				<-releaseResume
				return resumeWriter.Run(ctx, spec, emit)
			}
			return normalRunner.Run(ctx, spec, emit)
		})
		e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
		t.Cleanup(func() {
			_ = e.Close()
			_ = stStore.Close()
		})
		t.Cleanup(func() {
			releaseOnce.Do(func() { close(releaseResume) })
		})

		specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
			agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		cand := manualGatedPassPending(t, env, e, pkgID, specs, "p4d2-i4-persist")
		codeBefore := pkgFromProj(e.Projection(), runID, pkgID).CodeVersion

		injected := errors.New("injected accept persist failure")
		var persistCalls atomic.Int32
		e.persistRunTestHook = func(string) error {
			if persistCalls.Add(1) == 1 {
				return injected
			}
			return nil
		}
		res, err := manualReworkCmd(e, actionID, runID, pkgID, cand, reason, nil)
		e.persistRunTestHook = nil
		if err == nil || !errors.Is(err, ErrBadCommand) || !errors.Is(err, injected) || res.Accepted ||
			res.Status != "persist-failed" || !strings.Contains(res.Reason, "人工打回状态持久化失败") {
			t.Fatalf("受理落盘失败应返回 persist-failed + ErrBadCommand(包装根因)/Accepted=false: res=%+v err=%v", res, err)
		}
		// 不缓存假失败：ledger 不得含该 actionID（之后同 ID 重放必须按业务对账，而不是永久 Duplicate 旧失败）。
		if _, cached := e.ledger[actionID]; cached {
			t.Fatalf("persist-failed 不得被缓存进 ledger（否则同 ID 重放永久返回假失败）")
		}
		select {
		case <-resumeStarted:
		case <-time.After(30 * time.Second):
			t.Fatal("受理 persist 失败后收尾流程应落盘并真实派发续改 Runner（用于验证不出现失败回执+写者已跑且永久失败的矛盾）")
		}
		waitCond(t, 30*time.Second, "受理 persist 失败后收尾流程应把人工打回落盘为 dispatched 且续改 running", func() bool {
			pr := e.Projection()
			r := pr.Runs[runID]
			dp := r.PendingManualRework
			if dp == nil || dp.Status != manualReworkStatusDispatched || dp.ResumeStepID == "" {
				return false
			}
			s := r.Steps[dp.ResumeStepID]
			return s != nil && s.Status == StepRunning
		})
		p1 := e.Projection()
		run1 := p1.Runs[runID]
		pkg1 := pkgFromProj(p1, runID, pkgID)
		if run1.PendingManualRework == nil || run1.PendingManualRework.Status != manualReworkStatusDispatched || run1.PendingManualRework.ResumeStepID == "" {
			t.Fatalf("收尾流程应把已生效的人工打回落盘为 dispatched: %+v", run1.PendingManualRework)
		}
		resumeID := run1.PendingManualRework.ResumeStepID
		if pkg1.Status != PkgRunning || pkg1.ActiveStepID != resumeID {
			t.Fatalf("续改 Runner 运行中包应为 running/ActiveStepID=续改步骤: %+v", pkg1)
		}

		// 同 ID 同 payload 重放（续改运行中）：业务 pending 已生效 → Duplicate 当前真实状态；不得重复取消/重复 resume。
		replay, rErr := manualReworkCmd(e, actionID, runID, pkgID, cand, reason, nil)
		if rErr != nil || !replay.Accepted || !replay.Duplicate || replay.Status != manualReworkStatusDispatched || replay.StepID != resumeID {
			t.Fatalf("persist 失败未缓存：运行中同 ID 重放应按业务 pending 对账返回 Duplicate 当前状态: res=%+v err=%v", replay, rErr)
		}
		if resumeCalls.Load() != 1 || len(manualReworkSteps(e.Projection().Runs[runID], pkgID, StepKindResume)) != 1 {
			t.Fatalf("同 ID 重放不得重复启动/新建续改: calls=%d", resumeCalls.Load())
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
			t.Fatalf("续改被阻塞期间 HEAD 不得被改写: %s != %s", got, cand)
		}

		// 释放续改 → 完成；期间不得自动重试或重复派发。
		releaseOnce.Do(func() { close(releaseResume) })
		waitCond(t, 90*time.Second, "持久化对账后的续改应完成（AwaitingReview/pending 清/run 不再 needs-human）", func() bool {
			pr := e.Projection()
			pk := pkgFromProj(pr, runID, pkgID)
			return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil && !pr.Runs[runID].NeedsHuman
		})
		finProj := e.Projection()
		finRun := finProj.Runs[runID]
		finPkg := pkgFromProj(finProj, runID, pkgID)
		if finRun.NeedsHuman {
			t.Fatalf("续改完成后 run 不应 needs-human: %q", finRun.Reason)
		}
		if finPkg.ReworkRounds != 0 || finPkg.CodeVersion != codeBefore+1 {
			t.Fatalf("受理 persist 失败但真实生效的人工续改不得耗自动轮并应推进 CodeVersion 一次: rounds=%d code=%d(before %d)", finPkg.ReworkRounds, finPkg.CodeVersion, codeBefore)
		}
		if resumeCalls.Load() != 1 || len(manualReworkSteps(finRun, pkgID, StepKindResume)) != 1 {
			t.Fatalf("应恰好一个续改步骤/Runner 调用: calls=%d", resumeCalls.Load())
		}
		newHead := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		if newHead == cand {
			t.Fatal("续改应真实产生新 HEAD")
		}

		// 完成后（PendingManualRework 已清）：同 ID 同 payload 仍必须按持久审计事件对账为
		// Duplicate 当前状态，绝不再次取消/重复 resume，也不得被状态（AwaitingReview）误拒。
		// 先删掉运行中重放留下的 in-memory ledger 条目（模拟 ledger 丢失/未持久化），强制走已完成审计事件对账路径。
		e.RegisterCommandHandler("test.p4d2-i4-drop-ledger", func(e *Engine, cmd Command) (CommandResult, error) {
			delete(e.ledger, actionID)
			return CommandResult{Accepted: true, RunID: runID, Status: "ledger-dropped"}, nil
		})
		dropRes, dropErr := e.Submit(Command{ID: "p4d2-i4-persist-drop-ledger", RunID: runID, Kind: "test.p4d2-i4-drop-ledger", Payload: mustJSON(actionID)})
		if dropErr != nil || !dropRes.Accepted {
			t.Fatalf("模拟 ledger 丢失失败: res=%+v err=%v", dropRes, dropErr)
		}
		if _, still := e.ledger[actionID]; still {
			t.Fatal("前置：in-memory ledger 应已不含该 actionID")
		}
		after, aErr := manualReworkCmd(e, actionID, runID, pkgID, cand, reason, nil)
		if aErr != nil || !after.Accepted || !after.Duplicate || after.Status != manualReworkStatusDispatched || after.StepID != resumeID {
			t.Fatalf("受理失败但已真实完成：完成后同 ID 重放仍应 Duplicate 当前真实状态: res=%+v err=%v", after, aErr)
		}
		if resumeCalls.Load() != 1 || len(manualReworkSteps(e.Projection().Runs[runID], pkgID, StepKindResume)) != 1 {
			t.Fatalf("完成后同 ID 重放不得重复续改: calls=%d", resumeCalls.Load())
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != newHead {
			t.Fatalf("完成后同 ID 重放不得改写 HEAD: %s != %s", got, newHead)
		}
		if le, cached := e.ledger[actionID]; cached {
			// 重放产生的 ledger 只能是正面的 Duplicate 当前状态，绝不能是 persist-failed 假失败回执。
			if !le.Result.Accepted || !le.Result.Duplicate || le.Result.Status != manualReworkStatusDispatched {
				t.Fatalf("重放后 ledger 不得缓存旧的 persist-failed 假失败结果: %+v", le.Result)
			}
		} else {
			t.Fatal("完成后重放得到 Duplicate 结果后应进入 ledger 幂等缓存")
		}
		// 同 ID 异 payload：仍 ErrDuplicateID（按持久审计对账）。
		if diffRes, diffErr := manualReworkCmd(e, actionID, runID, pkgID, cand, "换一个原因", nil); diffErr == nil || !errors.Is(diffErr, ErrDuplicateID) || diffRes.Duplicate {
			t.Fatalf("同 ID 异 payload 必须 ErrDuplicateID: res=%+v err=%v", diffRes, diffErr)
		}
	})
}

// TestManualReworkAppendsWriterWorktreeConsistency 是独立审核 M-1 的真实回归：
// 同包经 cmdSubmitStep 追加一个使用另一 worktree（W2）的后续写者后，manual.rework 的候选 Git 校验
// （packageCandidateWriter=最后写者 → W2）与真正派发的续改 worktree/后端会话必须完全同源：续改必须在 W2
// 写入/提交，W1（旧 worktree）HEAD 保持候选不变；否则会用已校验候选之外的旧 W1 续改。
func TestManualReworkAppendsWriterWorktreeConsistency(t *testing.T) {
	env := newAutoMergeEnv(t, "run-p4d2-multiwt", nil)
	runID := env.runID
	const pkgID = "WP-1"
	const w2StepID = "p4d2-multiwt-w2-step"

	var resumeMu sync.Mutex
	resumeCalls := make([]StepSpec, 0)
	normalRunner := autoNormalRunner()
	resumeWriter := autoWriterRunner(
		func(spec StepSpec) string { return "src/a.txt" },
		func(spec StepSpec) string { return "package WP-1 manual rework in appended worktree W2\n" },
	)
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == w2StepID {
			// 追加的第二 worktree 写者：不实际改 HEAD（候选仍是 cand），但如实声明本轮已写入（WriteWritten）并绑定后端会话。
			return StepResult{SessionID: firstNonEmpty(spec.BackendSessionID, "backend-coder.c1"), Final: "done " + spec.ID, ExitCode: 0, Delivered: true, WriteState: WriteWritten}, nil
		}
		if spec.Kind == StepKindResume {
			resumeMu.Lock()
			resumeCalls = append(resumeCalls, spec)
			resumeMu.Unlock()
			return resumeWriter.Run(ctx, spec, emit)
		}
		return normalRunner.Run(ctx, spec, emit)
	})
	e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
	t.Cleanup(func() {
		_ = e.Close()
		_ = stStore.Close()
	})

	specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
		agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, pkgID, PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	first := autoSubmitShardRaw(t, e, runID, pkgID, specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "p4d2-multiwt-shard-1")
	if !first.Accepted {
		t.Fatalf("首片 pass 应受理: %+v", first)
	}
	// 为同成员/同包新增第二个 worktree（从候选 cand 建立），并用 cmdSubmitStep 追加不同 worktree 的后续写者。
	w2 := filepath.Join(filepath.Dir(env.wtPath), "coder.w2")
	autoGitOK(t, env.repo, "worktree", "add", "-b", "coagents/"+runID+"/coder.w2", w2, cand)
	subRes, subErr := e.Submit(Command{
		ID: "p4d2-multiwt-submit-w2", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: w2StepID, MemberID: "coder.c1", WorkPackageID: pkgID,
			Worktree: w2, Cwd: w2, Owns: []string{"src/a.txt"},
			Prompt: "同一包使用第二个 worktree 的后续写者", Kind: StepKindInitial,
		}),
	})
	if subErr != nil || !subRes.Accepted {
		t.Fatalf("提交同包第二 worktree 写者应受理: res=%+v err=%v", subRes, subErr)
	}
	waitCond(t, 30*time.Second, "第二 worktree 写者步骤完成", func() bool {
		s := e.Projection().Runs[runID].Steps[w2StepID]
		return s != nil && s.Status == StepDone
	})
	waitCond(t, 30*time.Second, "第二写者完成后包回到 awaiting-review", func() bool {
		return pkgFromProj(e.Projection(), runID, pkgID).Status == PkgAwaitingReview
	})
	// 用缺 ShardID 的 gated fail 让包进入允许人工打回的 needs-human（保留真实候选与写者步骤）。
	badRes, badErr := e.Submit(Command{
		ID: "p4d2-multiwt-gate-fail", RunID: runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: "reviewer.main"}),
	})
	if badErr != nil || !badRes.Accepted || badRes.Status != PkgNeedsHuman {
		t.Fatalf("前置：gated fail 应把包归约 needs-human: res=%+v err=%v", badRes, badErr)
	}
	preProj := e.Projection()
	preRun := preProj.Runs[runID]
	prePkg := pkgFromProj(preProj, runID, pkgID)
	if prePkg.Status != PkgNeedsHuman || prePkg.ReviewCandidateSHA != cand || prePkg.ReworkRounds != 0 {
		t.Fatalf("前置：needs-human + 候选 + 轮次不符: %+v", prePkg)
	}
	if w2s := preRun.Steps[w2StepID]; w2s == nil || w2s.Worktree != w2 || w2s.WriteState != WriteWritten {
		t.Fatalf("前置：第二 worktree 写者步骤不符: %+v", w2s)
	}
	codeBefore := prePkg.CodeVersion

	// 人工打回：handler 必须按 packageCandidateWriter（最后写者 W2）核验 HEAD==cand；续改也必须用同一 W2/后端会话。
	mRes, mErr := manualReworkCmd(e, "p4d2-multiwt-rework", runID, pkgID, cand, "人工打回：按第二 worktree 写者的候选续改", nil)
	if mErr != nil || !mRes.Accepted || mRes.Status != manualReworkStatusDispatched || mRes.StepID == "" {
		t.Fatalf("多 worktree 人工打回应受理并立即派发续改: res=%+v err=%v", mRes, mErr)
	}
	waitCond(t, 90*time.Second, "多 worktree 人工续改完成（AwaitingReview/pending 清）", func() bool {
		pr := e.Projection()
		pk := pkgFromProj(pr, runID, pkgID)
		return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil
	})
	finProj := e.Projection()
	finRun := finProj.Runs[runID]
	finPkg := pkgFromProj(finProj, runID, pkgID)
	if finRun.NeedsHuman {
		t.Fatalf("多 worktree 续改完成后 run 不应 needs-human: %q", finRun.Reason)
	}
	resumeMu.Lock()
	calls := append([]StepSpec(nil), resumeCalls...)
	resumeMu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("续改 Runner 应恰好调用一次，实际 %d", len(calls))
	}
	rs := calls[0]
	if rs.Worktree != w2 || rs.Cwd != w2 {
		t.Fatalf("M-1：续改必须使用与候选 Git 校验同源的最后写者 worktree W2（%s），实际 worktree=%q cwd=%q", w2, rs.Worktree, rs.Cwd)
	}
	if rs.BackendSessionID != "backend-coder.c1" {
		t.Fatalf("续改后端会话应沿用最后写者/成员冻结绑定: %q", rs.BackendSessionID)
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
		t.Fatalf("旧 W1 worktree HEAD 不得被续改改写: %s != %s", got, cand)
	}
	newW2Head := autoGitOK(t, w2, "rev-parse", "HEAD")
	if newW2Head == cand {
		t.Fatal("续改应在 W2 真实写入并提交新 HEAD")
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("人工续改不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	if finPkg.ReworkRounds != 0 || finPkg.CodeVersion != codeBefore+1 {
		t.Fatalf("多 worktree 续改不得耗自动轮并应推进 CodeVersion 一次: rounds=%d code=%d(before %d)", finPkg.ReworkRounds, finPkg.CodeVersion, codeBefore)
	}
	if finPkg.ReviewCandidateSHA != "" || finPkg.PendingDigest != "" {
		t.Fatalf("续改完成后旧候选/旧 pending 应失效: %+v", finPkg)
	}
}
