package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
)

// TestManualReworkCancelsInFlightWriterViaEngineBeforeStartingResume 覆盖 P4d-2 安全关键顺序：
// 初始写者完成 → 首片 pass → 第二片 blocker 自动派出真实 StepKindRework 在飞 → gated fail 归约 PkgNeedsHuman：
//   - manual.rework 必须经 Engine 的尝试取消 helper（attempts[step].cancel）真实取消在飞 Runner（ctx 取消被观察到），
//     绝不把 ManualActions.ManualRework 当生产状态机；
//   - 取消后仅回收到「不完整 StopFacts」时仍不得创建续改步骤（waiting，不耗轮/不推进 CodeVersion/不写新 HEAD）；
//   - 完整 StopFacts + Scope Settled 后才自动创建同成员/同 worktree/同后端 session 的 StepKindResume（Round=ReworkRounds、
//     ReworkAttempt=0、ActionPlan=defaultActionPlan(owns)、prompt 含真实人工原因），完成走 finishStep default；
//   - 不重复派发：旧自动打回只 1 步且为 cancelled/WriteNone，续改仅 1 步；ReworkRounds 保持 0。
func TestManualReworkCancelsInFlightWriterViaEngineBeforeStartingResume(t *testing.T) {
	env := newAutoMergeEnv(t, "run-p4d2-cancel", nil)
	runID := env.runID
	const pkgID = "WP-1"
	const reason = "人工打回：当前候选不满足验收，请按原因返工"

	reworkStarted := make(chan struct{})
	cancelObserved := make(chan struct{})
	partialStopEmitted := make(chan struct{})
	releaseStop := make(chan struct{})
	var startOnce, cancelOnce, partialOnce sync.Once
	var resumeMu sync.Mutex
	var resumeCalls []StepSpec
	normal := autoNormalRunner()
	resumeWriter := autoWriterRunner(
		func(spec StepSpec) string { return "src/a.txt" },
		func(spec StepSpec) string { return "package WP-1 manual rework (cancel test)\n" },
	)
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		switch spec.Kind {
		case StepKindRework:
			startOnce.Do(func() { close(reworkStarted) })
			<-ctx.Done()
			cancelOnce.Do(func() { close(cancelObserved) })
			// 先回流一份不完整停证（缺 delivery/tool/effect evidence）：不满足 ProvenStopped，仍必须等待。
			now := time.Now().UTC()
			part := agent.StopFacts{Requested: true, ProcessTreeReaped: true, ClosedOutputs: true, ObservedAt: now}
			emit(StepEvent{RunID: runID, StepID: spec.ID, MemberID: spec.MemberID, Kind: EvStopFacts, StopFacts: &part})
			partialOnce.Do(func() { close(partialStopEmitted) })
			<-releaseStop
			full := *provenStop()
			full.Requested = true
			emit(StepEvent{RunID: runID, StepID: spec.ID, MemberID: spec.MemberID, Kind: EvStopFacts, StopFacts: &full})
			return StepResult{SessionID: spec.BackendSessionID, Err: ctx.Err(), ExitCode: 1, Delivered: false, WriteState: WriteNone, StopFacts: &full}, nil
		case StepKindResume:
			resumeMu.Lock()
			resumeCalls = append(resumeCalls, spec)
			resumeMu.Unlock()
			return resumeWriter.Run(ctx, spec, emit)
		default:
			return normal.Run(ctx, spec, emit)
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
			close(releaseStop)
		}
	})

	cand, meta, specs, _ := p4d2GatedManualSetup(t, env, e, runID, pkgID)
	codeBefore := pkgFromProj(e.Projection(), runID, pkgID).CodeVersion

	// 第二片 blocker → 自动 rework 在飞；缺 ShardID 的真实 gated fail → 包 PkgNeedsHuman（允许人工打回）。
	// 注意：reworkRunner 启动后阻塞在 ctx.Done，故 blocker 提交返回时 rework 可能尚未进入 running。
	blocker := autoSubmitShardRaw(t, e, runID, pkgID, specs[1].ShardID, "reviewer.main", cand, blockerReviewJSON("B-P4D2-CANCEL"), meta, "p4d2-cancel-shard-2-blocker")
	if !blocker.Accepted {
		t.Fatalf("第二片 blocker 应受理: %+v", blocker)
	}
	select {
	case <-reworkStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("等待自动打回 Runner 启动超时")
	}
	badRes, badErr := e.Submit(Command{
		ID: "p4d2-cancel-gate-fail", RunID: runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: "reviewer.main"}),
	})
	if badErr != nil || !badRes.Accepted || badRes.Status != PkgNeedsHuman {
		t.Fatalf("gated fail 应归约 needs-human: res=%+v err=%v", badRes, badErr)
	}
	pre := e.Projection()
	preRun := pre.Runs[runID]
	prePkg := pkgFromProj(pre, runID, pkgID)
	reworkSteps := manualReworkSteps(preRun, pkgID, StepKindRework)
	if len(reworkSteps) != 1 || reworkSteps[0].Status != StepRunning || prePkg.Status != PkgNeedsHuman ||
		prePkg.ReviewCandidateSHA != cand || prePkg.ReviewPassed || preRun.NeedsHuman != true {
		t.Fatalf("前置：应有在飞自动打回 + needs-human + 已核验候选: pkg=%+v rework=%+v", prePkg, reworkSteps)
	}
	if prePkg.PendingDigest != "" || prePkg.PendingCandidateSHA != "" || prePkg.ApprovedSHA != "" {
		t.Fatalf("前置：未人工接管时不应有 pending/ApprovedSHA: %+v", prePkg)
	}
	autoRework := reworkSteps[0]
	autoReworkID := autoRework.ID

	// ---- 人工打回受理：通过 Engine cancel helper 取消在飞自动打回 ----
	res, err := manualReworkCmd(e, "p4d2-cancel-rework", runID, pkgID, cand, reason, nil)
	if err != nil || !res.Accepted || res.Status != manualReworkStatusWaiting || res.StepID != "" ||
		len(res.StepIDs) != 1 || res.StepIDs[0] != autoRework.ID {
		t.Fatalf("在飞人工打回应 Accepted=true/Status=waiting-stop-evidence 且仅报告取消步骤: res=%+v err=%v", res, err)
	}
	select {
	case <-cancelObserved:
	case <-time.After(15 * time.Second):
		t.Fatal("在飞 Runner 的 ctx 未在取消后变为完成（attempts[step].cancel 未真正生效）")
	}
	select {
	case <-partialStopEmitted:
	case <-time.After(15 * time.Second):
		t.Fatal("不完整 StopFacts 未回流")
	}
	waitCond(t, 15*time.Second, "不完整 StopFacts 被 Engine 记录且步骤仍 Cancelling", func() bool {
		st := e.Projection().Runs[runID]
		s := st.Steps[autoReworkID]
		return s != nil && s.Status == StepCancelling && s.StopFacts != nil && !EvaluateStopProof(*s.StopFacts).Stopped
	})
	// ---- 不完整停证：不得 resume（即使已收到 EvStopFacts）；轮次/CodeVersion/HEAD 均不变 ----
	time.Sleep(250 * time.Millisecond)
	pStop := e.Projection()
	stStop := pStop.Runs[runID]
	pkgStop := pkgFromProj(pStop, runID, pkgID)
	pendingStop := stStop.PendingManualRework
	if pendingStop == nil || pendingStop.Status != manualReworkStatusWaiting || pendingStop.ResumeStepID != "" {
		t.Fatalf("不完整停证阶段 PendingManualRework 必须仍为 waiting 且无续改步骤: %+v", pendingStop)
	}
	if len(manualReworkSteps(stStop, pkgID, StepKindResume)) != 0 {
		t.Fatal("不完整 StopFacts 阶段不得创建 StepKindResume")
	}
	if pkgStop.ReworkRounds != 0 || pkgStop.CodeVersion != codeBefore || pkgStop.Status != PkgNeedsHuman {
		t.Fatalf("等待停证期间不得耗轮/推进 CodeVersion/改状态: %+v", pkgStop)
	}
	stepStop := stStop.Steps[autoRework.ID]
	if stepStop == nil || stepStop.Status != StepCancelling || !stepStop.CancelRequested || stepStop.StopFacts == nil {
		t.Fatalf("取消中步骤应 Cancelling/CancelRequested 并已记录不完整 StopFacts: %+v", stepStop)
	}
	if EvaluateStopProof(*stepStop.StopFacts).Stopped {
		t.Fatalf("前置：回流的第一份 StopFacts 应不完整: %+v", stepStop.StopFacts)
	}
	ts, hasTS, tsErr := e.ScopeManager().Tombstone(scopeIntentID(stepStop))
	if tsErr != nil || !hasTS {
		t.Fatalf("取消中的写者应有 scope 墓碑: ok=%v err=%v", hasTS, tsErr)
	}
	if ts.Phase != ScopePhaseCancelling || EvaluateStopProof(ts.StopFacts).Stopped || len(unreleasedWriteKeys(ts)) == 0 {
		t.Fatalf("不完整停证阶段 scope 必须保持 Cancelling/未释放写键: phase=%s stopped=%v unreleased=%d", ts.Phase, EvaluateStopProof(ts.StopFacts).Stopped, len(unreleasedWriteKeys(ts)))
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
		t.Fatalf("等待停证期间不得产生新 HEAD: %s != %s", got, cand)
	}

	// ---- 完整停证回流：Scope 收口 Settled → 自动派发 StepKindResume → 完成 ----
	close(releaseStop)
	waitCond(t, 90*time.Second, "完整 StopFacts 后自动派发续改并完成", func() bool {
		pr := e.Projection()
		pk := pkgFromProj(pr, runID, pkgID)
		return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil
	})
	finalProj := e.Projection()
	finalRun := finalProj.Runs[runID]
	finalPkg := pkgFromProj(finalProj, runID, pkgID)
	if finalPkg.ReworkRounds != 0 || finalPkg.CodeVersion != codeBefore+1 || finalPkg.Reason != "执行完成，等待审查" {
		t.Fatalf("续改完成应不耗轮且 CodeVersion+1/AwaitingReview: %+v", finalPkg)
	}
	if finalPkg.ReviewPassed || finalPkg.ReviewCandidateSHA != "" || finalPkg.ApprovedSHA != "" || finalPkg.LastIssues != nil ||
		finalPkg.PendingDigest != "" || finalPkg.PendingCandidateSHA != "" || finalPkg.PendingManualOnly || finalPkg.RetryableRework {
		t.Fatalf("续改完成后旧审阅/旧 pending 绑定必须失效: %+v", finalPkg)
	}
	resumeSteps := manualReworkSteps(finalRun, pkgID, StepKindResume)
	if len(resumeSteps) != 1 {
		t.Fatalf("应恰好创建 1 个 StepKindResume，实际 %d: %+v", len(resumeSteps), resumeSteps)
	}
	rsStep := resumeSteps[0]
	if rsStep.Status != StepDone || rsStep.Round != 0 || rsStep.ReworkAttempt != 0 || rsStep.MemberID != "coder.c1" || rsStep.Worktree != env.wtPath {
		t.Fatalf("续改步骤字段不符: %+v", rsStep.StepSpec)
	}
	reworkAfter := manualReworkSteps(finalRun, pkgID, StepKindRework)
	if len(reworkAfter) != 1 || reworkAfter[0].ID != autoRework.ID || reworkAfter[0].Status != StepCancelled || reworkAfter[0].WriteState != WriteNone {
		t.Fatalf("旧自动打回应只 1 步且被取消/WriteNone，不得重复派发: %+v", reworkAfter)
	}
	// 同一后端 session/成员/worktree：初始写者 → 自动打回 → 人工续改 使用同一 member/worktree/后端 session。
	if reworkAfter[0].MemberID != "coder.c1" || reworkAfter[0].Worktree != env.wtPath || reworkAfter[0].BackendSessionID == "" ||
		rsStep.MemberID != reworkAfter[0].MemberID || rsStep.Worktree != reworkAfter[0].Worktree ||
		rsStep.BackendSessionID != reworkAfter[0].BackendSessionID || rsStep.BackendSessionID != "backend-coder.c1" {
		t.Fatalf("续改必须沿用同 member/worktree/后端 session: resume=%+v rework=%+v", rsStep.StepSpec, reworkAfter[0].StepSpec)
	}
	resumeMu.Lock()
	calls := append([]StepSpec(nil), resumeCalls...)
	resumeMu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("续改 Runner 应恰好调用 1 次，实际 %d", len(calls))
	}
	c := calls[0]
	if c.Kind != StepKindResume || c.Round != 0 || c.ReworkAttempt != 0 || c.Origin != "resume" || c.MemberID != "coder.c1" ||
		c.Worktree != env.wtPath || c.Cwd != env.wtPath || c.BackendSessionID != "backend-coder.c1" {
		t.Fatalf("续改 Runner 收到的 StepSpec 不符: %+v", c)
	}
	if !c.ActionPlan.WriteKeys.Complete || c.ActionPlan.Operation != "write" || len(c.ActionPlan.WriteKeys.Keys) != len(rsStep.ActionPlan.WriteKeys.Keys) ||
		len(c.Owns) != 1 || c.Owns[0] != "src/a.txt" {
		t.Fatalf("续改 ActionPlan 必须来自 defaultActionPlan(pkg.Owns) 且 Owns=pkg.Owns: plan=%+v owns=%v", c.ActionPlan, c.Owns)
	}
	if !strings.Contains(c.Prompt, "人工打回") || !strings.Contains(c.Prompt, reason) || !strings.Contains(c.Prompt, cand) {
		t.Fatalf("续改 prompt 必须含人工打回语义/原因原文/候选: %q", c.Prompt)
	}
	newHead := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	if newHead == cand {
		t.Fatal("续改应真实产生新 HEAD")
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("人工打回续改不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	// 取消的自动打回 scope 已收口 Settled；旧候选/旧 p4d-1 retry 不复活。
	tsAfter, okAfter, errAfter := e.ScopeManager().Tombstone(scopeIntentID(&reworkAfter[0]))
	if errAfter != nil || !okAfter || tsAfter.Phase != ScopePhaseSettled || len(unreleasedWriteKeys(tsAfter)) != 0 ||
		tsAfter.UnknownWrite || len(tsAfter.UnknownKinds) != 0 || len(tsAfter.UnknownScopes) != 0 {
		t.Fatalf("被取消自动打回的 scope 应在人工续改前收口为 Settled: ok=%v err=%v ts=%+v", okAfter, errAfter, tsAfter)
	}
	sessFinal := e.Projection().Sessions[finalRun.SessionID]
	if enabled, _ := retryReworkClaim(&finalRun, &sessFinal, finalRun.Packages[pkgID]); enabled {
		t.Fatal("人工打回续改完成后旧 retry 不得复活")
	}
}

// TestManualReworkRejectsAbandonedUnknownScope 覆盖「Abandoned/Unknown 永不 resume」：
//   - 用户在飞步骤被 stop.abandon → StepAbandoned/Abandoned 墓碑/Abandonment；manual.rework 必须 needs-human、保留墓碑/现场、不建 Writer；
//     同 ID 重放与「ledger 丢失后的重启对账」仍幂等 needs-human；同包同候选新动作在屏障未解时仍 needs-human；
//   - 取消的 Runner 回流 UnknownScopes 的不完整停证 → 成员锁/墓碑保留、needs-human、不 resume；
//   - 目标步骤本身是 Unknown 写域（无 ActionPlan 的未知写）→ 即使取消停证完整，UnknownWrite/UnknownKinds 屏障仍不 resume。
func TestManualReworkRejectsAbandonedUnknownScope(t *testing.T) {
	t.Run("user abandon is not stop evidence and never resumes", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-abandoned", nil)
		runID := env.runID
		const pkgID = "WP-1"
		releaseStop := make(chan struct{})
		reworkStarted := make(chan struct{})
		var startOnce sync.Once
		normal := autoNormalRunner()
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if spec.Kind == StepKindRework {
				startOnce.Do(func() { close(reworkStarted) })
				<-ctx.Done()
				<-releaseStop
				return StepResult{SessionID: spec.BackendSessionID, Err: ctx.Err(), ExitCode: 1, Delivered: false, WriteState: WriteNone}, nil
			}
			return normal.Run(ctx, spec, emit)
		})
		e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
		t.Cleanup(func() {
			_ = e.Close()
			_ = stStore.Close()
		})
		t.Cleanup(func() { close(releaseStop) })

		cand, meta, specs, _ := p4d2GatedManualSetup(t, env, e, runID, pkgID)
		codeBefore := pkgFromProj(e.Projection(), runID, pkgID).CodeVersion
		// blocker 提交前 rework 可能尚未启动、需等待：这里先提交 blocker，再等待 runner 启动，然后 gated fail。
		blocker := autoSubmitShardRaw(t, e, runID, pkgID, specs[1].ShardID, "reviewer.main", cand, blockerReviewJSON("B-P4D2-ABANDON"), meta, "p4d2-abandon-shard-2")
		if !blocker.Accepted {
			t.Fatalf("blocker 应受理: %+v", blocker)
		}
		select {
		case <-reworkStarted:
		case <-time.After(30 * time.Second):
			t.Fatal("等待自动打回 Runner 启动超时")
		}
		badRes, badErr := e.Submit(Command{
			ID: "p4d2-abandon-gate-fail", RunID: runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: "reviewer.main"}),
		})
		if badErr != nil || !badRes.Accepted || badRes.Status != PkgNeedsHuman {
			t.Fatalf("前置：gated fail 应 needs-human: res=%+v err=%v", badRes, badErr)
		}
		pre := e.Projection()
		autoReworkID := manualReworkSteps(pre.Runs[runID], pkgID, StepKindRework)[0].ID
		if pkgFromProj(pre, runID, pkgID).Status != PkgNeedsHuman {
			t.Fatalf("前置：应 PkgNeedsHuman: %+v", pkgFromProj(pre, runID, pkgID))
		}
		// 用户显式放弃等待该在飞自动打回（不是停止证明）。
		abRes, abErr := e.Submit(Command{
			ID: "p4d2-abandon-stop", RunID: runID, Kind: CmdAbandonStop,
			Payload: mustJSON(ConfirmAbandon{Confirmed: true, Reason: "用户放弃等待该自动打回", Actor: "local-user", StepID: autoReworkID}),
		})
		if abErr != nil || !abRes.Accepted || abRes.Status != "abandoned" {
			t.Fatalf("stop.abandon 应受理: res=%+v err=%v", abRes, abErr)
		}
		abProj := e.Projection()
		if s := abProj.Runs[runID].Steps[autoReworkID]; s == nil || s.Status != StepAbandoned {
			t.Fatalf("放弃后步骤应为 StepAbandoned: %+v", s)
		}
		tsAb, okAb, errAb := e.ScopeManager().Tombstone(scopeIntentID(abProj.Runs[runID].Steps[autoReworkID]))
		if errAb != nil || !okAb || tsAb.Phase != ScopePhaseAbandoned || tsAb.AbandonReason == "" {
			t.Fatalf("放弃后 scope 墓碑必须为 Abandoned 且保留原因: ok=%v err=%v ts=%+v", okAb, errAb, tsAb)
		}
		if len(abProj.Runs[runID].Abandonments) != 1 {
			t.Fatalf("应持久化 Abandonment: %+v", abProj.Runs[runID].Abandonments)
		}

		// 人工打回：Abandoned 不是停止 → needs-human，保留墓碑/现场，绝不创建续改步骤。
		res, err := manualReworkCmd(e, "p4d2-abandoned-rework", runID, pkgID, cand, "人工打回（但用户已放弃等待）", nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "needs-human" ||
			!strings.Contains(res.Reason, "放弃等待") || !strings.Contains(res.Reason, "绝不 resume") {
			t.Fatalf("Abandoned 屏障下 manual.rework 必须 needs-human（保留墓碑，绝不 resume）: res=%+v err=%v", res, err)
		}
		after := e.Projection()
		afterRun := after.Runs[runID]
		afterPkg := pkgFromProj(after, runID, pkgID)
		if afterPkg.Status != PkgNeedsHuman || afterPkg.ReworkRounds != 0 || afterPkg.CodeVersion != codeBefore ||
			afterPkg.MergeCommit != "" || !strings.Contains(afterPkg.Reason, "人工打回无法继续") || afterRun.NeedsHuman != true ||
			afterRun.Reason != afterPkg.Reason {
			t.Fatalf("Abandoned 后包/run 应 needs-human + 真实原因且不耗轮/不推进版本: pkg=%+v run.NeedsHuman=%v", afterPkg, afterRun.NeedsHuman)
		}
		pm := afterRun.PendingManualRework
		if pm == nil || pm.Status != manualReworkStatusNeedsHuman || pm.ActionID != "p4d2-abandoned-rework" || pm.CandidateSHA != cand ||
			!strings.Contains(pm.Detail, "放弃等待") {
			t.Fatalf("PendingManualRework 必须落盘 needs-human + 真实 Detail: %+v", pm)
		}
		if len(manualReworkSteps(afterRun, pkgID, StepKindResume)) != 0 {
			t.Fatal("Abandoned 后绝不创建 StepKindResume")
		}
		if s := afterRun.Steps[autoReworkID]; s == nil || s.Status != StepAbandoned {
			t.Fatalf("放弃等待的步骤必须保持 StepAbandoned: %+v", s)
		}
		if ts2, ok2, _ := e.ScopeManager().Tombstone(scopeIntentID(afterRun.Steps[autoReworkID])); !ok2 || ts2.Phase != ScopePhaseAbandoned {
			t.Fatalf("needs-human 后 Abandoned 墓碑必须保留: %+v", ts2)
		}
		if len(afterRun.Abandonments) != 1 {
			t.Fatalf("needs-human 后 Abandonment 必须保留: %+v", afterRun.Abandonments)
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
			t.Fatalf("Abandoned 后不得产生新 HEAD: %s != %s", got, cand)
		}
		if _, ok := manualFeedHas(e, runID, "工作包 WP-1 人工打回需人工处理"); !ok {
			t.Fatal("Abandoned needs-human 应写真实 feed")
		}
		// 同 ID 重放：ledger Duplicate 返回首次 needs-human 结果，不重复取消/不新建步骤/不重复事件。
		dup, dupErr := manualReworkCmd(e, "p4d2-abandoned-rework", runID, pkgID, cand, "人工打回（但用户已放弃等待）", nil)
		if dupErr == nil || !errors.Is(dupErr, ErrBadCommand) || dup.Accepted || !dup.Duplicate || dup.Status != "needs-human" {
			t.Fatalf("同 ID 重放 Abandoned needs-human 应 Duplicate + 原失败结果: res=%+v err=%v", dup, dupErr)
		}
		// 同 ID 异 payload → ErrDuplicateID。
		_, diffErr := manualReworkCmd(e, "p4d2-abandoned-rework", runID, pkgID, cand, "另一个原因", nil)
		if diffErr == nil || !errors.Is(diffErr, ErrDuplicateID) {
			t.Fatalf("同 ID 异 payload 应 ErrDuplicateID: %v", diffErr)
		}
		// 同包同候选的新动作（needs-human 终态可重试）：Abandoned 仍在 → 仍 needs-human，不 resume，ActionID 更新为新动作。
		retryRes, retryErr := manualReworkCmd(e, "p4d2-abandoned-retry", runID, pkgID, cand, "人工处理后仍尝试人工打回", nil)
		if retryErr == nil || !errors.Is(retryErr, ErrBadCommand) || retryRes.Accepted || retryRes.Status != "needs-human" ||
			!strings.Contains(retryRes.Reason, "放弃等待") {
			t.Fatalf("Abandoned 下新动作重试仍应 needs-human、不 resume: res=%+v err=%v", retryRes, retryErr)
		}
		after2 := e.Projection()
		if pm2 := after2.Runs[runID].PendingManualRework; pm2 == nil || pm2.ActionID != "p4d2-abandoned-retry" || pm2.Status != manualReworkStatusNeedsHuman {
			t.Fatalf("新动作重试应替换 needs-human 待办（单 pending），仍保留 needs-human: %+v", pm2)
		}
		if len(manualReworkSteps(after2.Runs[runID], pkgID, StepKindResume)) != 0 {
			t.Fatal("Abandoned 新动作重试后绝不创建 StepKindResume")
		}
		if len(after2.Runs[runID].Abandonments) != 1 {
			t.Fatalf("重试不得消除 Abandonment: %+v", after2.Runs[runID].Abandonments)
		}
		// 事件幂等：同 action+status 只一条；新 action 有自己的 needs-human 事件。
		js, rerr := e.Store().ReadEvents(runID)
		if rerr != nil {
			t.Fatal(rerr)
		}
		cntOld, cntNew := 0, 0
		for _, rec := range js.Records {
			if rec.Kind != "manual-rework" {
				continue
			}
			var d map[string]any
			if json.Unmarshal(rec.Data, &d) != nil {
				continue
			}
			if d["status"] == "needs-human" && d["actionId"] == "p4d2-abandoned-rework" {
				cntOld++
			}
			if d["status"] == "needs-human" && d["actionId"] == "p4d2-abandoned-retry" {
				cntNew++
			}
		}
		if cntOld != 1 || cntNew != 1 {
			t.Fatalf("needs-human 审计事件应各 1 条（幂等），实际 old=%d new=%d", cntOld, cntNew)
		}

		// ---- 重启 + ledger 丢失：同 ActionID 同 payload 依据 PendingManualRework 业务对账幂等（不重复取消/不 resume）----
		root := e.Store().Root()
		e.Close()
		_ = stStore.Close()
		p4d2StripLedgers(t, root, runID, "p4d2-abandoned-retry")
		var fakeCalls int32
		var fakeMu sync.Mutex
		reopened, _ := p4d2Reopen(t, root, RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
			fakeMu.Lock()
			fakeCalls++
			fakeMu.Unlock()
			return StepResult{}, errors.New("重开后不得自动调模型/重跑写者")
		}), true)
		// 等 advance 跑完：pending 保持 needs-human，不产生新步骤/fake 调用。
		time.Sleep(150 * time.Millisecond)
		rep := reopened.Projection()
		if pmR := rep.Runs[runID].PendingManualRework; pmR == nil || pmR.Status != manualReworkStatusNeedsHuman || pmR.ActionID != "p4d2-abandoned-retry" {
			t.Fatalf("重启后 PendingManualRework 应保持 needs-human: %+v", pmR)
		}
		if len(manualReworkSteps(rep.Runs[runID], pkgID, StepKindResume)) != 0 {
			t.Fatal("重启后不得自动 resume/重建 Writer")
		}
		// 同 ID 同 payload：ledger 已丢，业务对账返回 Duplicate=true + 当前 needs-human，绝不重新执行。
		recRes, recErr := manualReworkCmd(reopened, "p4d2-abandoned-retry", runID, pkgID, cand, "人工处理后仍尝试人工打回", nil)
		if recErr == nil || !errors.Is(recErr, ErrBadCommand) || recRes.Accepted || !recRes.Duplicate || recRes.Status != "needs-human" {
			t.Fatalf("ledger 丢失重启后同 ID 同 payload 应按 PendingManualRework 对账为 Duplicate+needs-human: res=%+v err=%v", recRes, recErr)
		}
		// 同 ID 异 payload → ErrDuplicateID（服务端业务对账也拒绝）。
		_, recDiff := manualReworkCmd(reopened, "p4d2-abandoned-retry", runID, pkgID, cand, "ledger 丢失后换原因", nil)
		if recDiff == nil || !errors.Is(recDiff, ErrDuplicateID) {
			t.Fatalf("重启后同 ID 异 payload 应 ErrDuplicateID: %v", recDiff)
		}
		fakeMu.Lock()
		gotFake := fakeCalls
		fakeMu.Unlock()
		if gotFake != 0 {
			t.Fatalf("重启/对账/Abandoned 绝不重跑旧写者或调模型，实际 Runner 调用 %d 次", gotFake)
		}
		stepR := reopened.Projection().Runs[runID].Steps[autoReworkID]
		if stepR == nil {
			t.Fatalf("重启后 Abandoned 步骤记录缺失: %s", autoReworkID)
		}
		if tsR, okR, _ := reopened.ScopeManager().Tombstone(scopeIntentID(stepR)); !okR || tsR.Phase != ScopePhaseAbandoned {
			t.Fatalf("重启后 Abandoned 墓碑必须保留: %+v", tsR)
		}
	})

	t.Run("unknown stop facts keep lock and never resume", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-unknown-stop", nil)
		runID := env.runID
		const pkgID = "WP-1"
		reworkStarted := make(chan struct{})
		var startOnce sync.Once
		normal := autoNormalRunner()
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if spec.Kind == StepKindRework {
				startOnce.Do(func() { close(reworkStarted) })
				<-ctx.Done()
				// 取消后有未知外部作用域：ProvenStopped=false（未知副作用未闭合，不是停止证明）。
				facts := *provenStop()
				facts.Requested = true
				facts.UnknownScopes = []string{"remote-session-unknown"}
				emit(StepEvent{RunID: runID, StepID: spec.ID, MemberID: spec.MemberID, Kind: EvStopFacts, StopFacts: &facts})
				return StepResult{SessionID: spec.BackendSessionID, Err: ctx.Err(), ExitCode: 1, Delivered: false, WriteState: WriteNone, StopFacts: &facts}, nil
			}
			return normal.Run(ctx, spec, emit)
		})
		e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
		t.Cleanup(func() {
			_ = e.Close()
			_ = stStore.Close()
		})
		cand, meta, specs, _ := p4d2GatedManualSetup(t, env, e, runID, pkgID)
		codeBefore := pkgFromProj(e.Projection(), runID, pkgID).CodeVersion
		blocker := autoSubmitShardRaw(t, e, runID, pkgID, specs[1].ShardID, "reviewer.main", cand, blockerReviewJSON("B-P4D2-UNKNOWN"), meta, "p4d2-unknown-shard-2")
		if !blocker.Accepted {
			t.Fatalf("blocker 应受理: %+v", blocker)
		}
		select {
		case <-reworkStarted:
		case <-time.After(30 * time.Second):
			t.Fatal("等待自动打回 Runner 启动超时")
		}
		badRes, badErr := e.Submit(Command{
			ID: "p4d2-unknown-gate-fail", RunID: runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: "reviewer.main"}),
		})
		if badErr != nil || !badRes.Accepted || badRes.Status != PkgNeedsHuman {
			t.Fatalf("前置：gated fail 应 needs-human: res=%+v err=%v", badRes, badErr)
		}
		autoReworkID := manualReworkSteps(e.Projection().Runs[runID], pkgID, StepKindRework)[0].ID

		res, err := manualReworkCmd(e, "p4d2-unknown-rework", runID, pkgID, cand, "人工打回（未知副作用待核）", nil)
		if err != nil || !res.Accepted {
			t.Fatalf("受理阶段取消在飞步骤应先 Accepted（随后 StopFacts 未证毕→needs-human）: res=%+v err=%v", res, err)
		}
		waitCond(t, 60*time.Second, "UnknownScopes 停证后 PendingManualRework=needs-human 且不 resume", func() bool {
			pr := e.Projection()
			return pr.Runs[runID].PendingManualRework != nil && pr.Runs[runID].PendingManualRework.Status == manualReworkStatusNeedsHuman
		})
		fin := e.Projection()
		finRun := fin.Runs[runID]
		finPkg := pkgFromProj(fin, runID, pkgID)
		pm := finRun.PendingManualRework
		if pm == nil || pm.Status != manualReworkStatusNeedsHuman || pm.ResumeStepID != "" || !strings.Contains(pm.Detail, "停止") {
			t.Fatalf("UnknownScopes 必须 needs-human + 真实原因且不派发: %+v", pm)
		}
		if finPkg.Status != PkgNeedsHuman || finPkg.ReworkRounds != 0 || finPkg.CodeVersion != codeBefore || !strings.Contains(finPkg.Reason, "人工打回无法继续") {
			t.Fatalf("UnknownScopes 后包应 needs-human、不耗轮/不推进版本: %+v", finPkg)
		}
		if len(manualReworkSteps(finRun, pkgID, StepKindResume)) != 0 {
			t.Fatal("UnknownScopes 后绝不创建 StepKindResume")
		}
		step := finRun.Steps[autoReworkID]
		if step == nil || step.Status != StepCancelled || step.WriteState != WriteNone {
			t.Fatalf("取消的自动打回应 Cancelled/WriteNone: %+v", step)
		}
		// 未证实停止：成员锁与写域墓碑/写键保留（不释放）。
		sess := fin.Sessions[finRun.SessionID]
		mb := sess.Bindings["coder.c1"]
		if !mb.Locked || mb.LockedStepID != autoReworkID || mb.LockReason == "" {
			t.Fatalf("UnknownScopes 未证实停止必须保留成员锁: %+v", mb)
		}
		ts, ok, terr := e.ScopeManager().Tombstone(scopeIntentID(step))
		if terr != nil || !ok {
			t.Fatalf("应保留取消中 steps 的 scope 墓碑: ok=%v err=%v", ok, terr)
		}
		if ts.Phase == ScopePhaseSettled || ts.Phase == ScopePhaseAbandoned || EvaluateStopProof(ts.StopFacts).Stopped ||
			len(ts.StopFacts.UnknownScopes) == 0 || ts.StopFacts.UnknownScopes[0] != "remote-session-unknown" || len(unreleasedWriteKeys(ts)) == 0 {
			t.Fatalf("UnknownScopes 后 scope 必须保留 Unknown/未释放写键且非 Settled: %+v", ts)
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
			t.Fatalf("UnknownScopes 后不得产生新 HEAD: %s != %s", got, cand)
		}
		if _, ok := manualFeedHas(e, runID, "工作包 WP-1 人工打回需人工处理"); !ok {
			t.Fatal("UnknownScopes needs-human 应写真实 feed")
		}
		// 成员锁下新动作同包同候选：handler 零副作用拒绝（不建 Writer、不清锁）。
		lockedRes, lockedErr := manualReworkCmd(e, "p4d2-unknown-rework-locked", runID, pkgID, cand, "锁住后再次人工打回", nil)
		if lockedErr == nil || !errors.Is(lockedErr, ErrBadCommand) || lockedRes.Accepted || !strings.Contains(lockedRes.Reason, "未证实停止锁") {
			t.Fatalf("成员未证实停止锁下新 manual.rework 应 rejected: res=%+v err=%v", lockedRes, lockedErr)
		}
		if mb2 := e.Projection().Sessions[finRun.SessionID].Bindings["coder.c1"]; !mb2.Locked {
			t.Fatalf("失败的新动作不得清掉成员锁: %+v", mb2)
		}
	})

	t.Run("unknown write barrier blocks resume even after complete stop facts", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-unknown-write", nil)
		runID := env.runID
		const pkgID = "WP-1"
		const unkStepID = "p4d2-unknown-write-step"
		unkStarted := make(chan struct{})
		unkCancelled := make(chan struct{})
		var startOnce, cancelOnce sync.Once
		normal := autoNormalRunner()
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if spec.ID == unkStepID {
				startOnce.Do(func() { close(unkStarted) })
				<-ctx.Done()
				cancelOnce.Do(func() { close(unkCancelled) })
				facts := *provenStop()
				facts.Requested = true
				emit(StepEvent{RunID: runID, StepID: spec.ID, MemberID: spec.MemberID, Kind: EvStopFacts, StopFacts: &facts})
				return StepResult{SessionID: spec.BackendSessionID, Err: ctx.Err(), ExitCode: 1, Delivered: false, WriteState: WriteNone, StopFacts: &facts}, nil
			}
			return normal.Run(ctx, spec, emit)
		})
		e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
		t.Cleanup(func() {
			_ = e.Close()
			_ = stStore.Close()
		})
		cand, _, _, _ := p4d2GatedManualSetup(t, env, e, runID, pkgID)
		codeBefore := pkgFromProj(e.Projection(), runID, pkgID).CodeVersion

		// 启动一个没有 ActionPlan/owns 的手工步骤（写域 Unknown，Complete=false）：真实在飞写者但无法证明写域有限。
		subRes, subErr := e.Submit(Command{
			ID: "p4d2-unknown-write-submit", RunID: runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{RunID: runID, StepID: unkStepID, MemberID: "coder.c1", WorkPackageID: pkgID,
				Worktree: env.wtPath, Cwd: env.wtPath, Prompt: "未知写域步骤（人工打回 Unknown 屏障测试）", Kind: StepKindInitial}),
		})
		if subErr != nil || !subRes.Accepted {
			t.Fatalf("前置：提交未知写域步骤失败: res=%+v err=%v", subRes, subErr)
		}
		select {
		case <-unkStarted:
		case <-time.After(30 * time.Second):
			t.Fatal("等待未知写域步骤 Runner 启动超时")
		}
		// 真实 gated fail 把包归约 PkgNeedsHuman（允许人工打回），保留已核验候选与在飞未知写域步骤。
		badRes, badErr := e.Submit(Command{
			ID: "p4d2-unknown-write-gate-fail", RunID: runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: "reviewer.main"}),
		})
		if badErr != nil || !badRes.Accepted || badRes.Status != PkgNeedsHuman {
			t.Fatalf("前置：gated fail 应 needs-human: res=%+v err=%v", badRes, badErr)
		}
		pre := e.Projection()
		preStep := pre.Runs[runID].Steps[unkStepID]
		if preStep == nil || preStep.Status != StepRunning || preStep.ActionPlan.WriteKeys.Complete || preStep.WorkPackageID != pkgID {
			t.Fatalf("前置：应有在飞 Unknown 写域步骤: %+v", preStep)
		}
		if pkgFromProj(pre, runID, pkgID).ReviewCandidateSHA != cand {
			t.Fatalf("前置：应保留已核验候选: %+v", pkgFromProj(pre, runID, pkgID))
		}

		res, err := manualReworkCmd(e, "p4d2-unknown-write-rework", runID, pkgID, cand, "人工打回：未知写域屏障必须保留", nil)
		if err != nil || !res.Accepted {
			t.Fatalf("受理阶段取消应 Accepted（随后 Unknown 屏障→needs-human）: res=%+v err=%v", res, err)
		}
		select {
		case <-unkCancelled:
		case <-time.After(15 * time.Second):
			t.Fatal("未知写域步骤 Runner 的 ctx 未被取消")
		}
		waitCond(t, 60*time.Second, "未知写域屏障→PendingManualRework=needs-human 且不 resume", func() bool {
			pr := e.Projection()
			return pr.Runs[runID].PendingManualRework != nil && pr.Runs[runID].PendingManualRework.Status == manualReworkStatusNeedsHuman
		})
		fin := e.Projection()
		finRun := fin.Runs[runID]
		finPkg := pkgFromProj(fin, runID, pkgID)
		pm := finRun.PendingManualRework
		if pm == nil || !strings.Contains(pm.Detail, "Unknown") || pm.ResumeStepID != "" {
			t.Fatalf("Unknown 写域屏障必须 needs-human 且不派发续改: %+v", pm)
		}
		if len(manualReworkSteps(finRun, pkgID, StepKindResume)) != 0 {
			t.Fatal("UnknownWrite 屏障下绝不创建 StepKindResume")
		}
		if finPkg.Status != PkgNeedsHuman || finPkg.ReworkRounds != 0 || finPkg.CodeVersion != codeBefore {
			t.Fatalf("UnknownWrite 后包应 needs-human、不耗轮/不推进版本: %+v", finPkg)
		}
		step := finRun.Steps[unkStepID]
		if step == nil || step.Status != StepCancelled || step.WriteState != WriteNone || step.StopFacts == nil || !EvaluateStopProof(*step.StopFacts).Stopped {
			t.Fatalf("前置：未知写域步骤应以完整停证+WriteNone 取消: %+v", step)
		}
		ts, ok, terr := e.ScopeManager().Tombstone(scopeIntentID(step))
		if terr != nil || !ok {
			t.Fatalf("UnknownWrite 墓碑必须保留: ok=%v err=%v", ok, terr)
		}
		if !ts.UnknownWrite || len(ts.UnknownKinds) == 0 || ts.Phase == ScopePhaseSettled || ts.Phase == ScopePhaseAbandoned {
			t.Fatalf("即使停证完整，UnknownWrite/UnknownKinds 未闭合也必须保留墓碑且不 Settled: %+v", ts)
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
			t.Fatalf("UnknownWrite 屏障后不得产生新 HEAD: %s != %s", got, cand)
		}
	})
}
