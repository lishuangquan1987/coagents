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

// manualReworkCmd 构造一个 6 键 manual.rework 命令（runId 与 Command.RunID 同值，模拟客户端 payload）。
func manualReworkCmd(e *Engine, cmdID, runID, pkgID, cand, reason string, mutate func(*Command, *ManualReworkPayload)) (CommandResult, error) {
	cmd := Command{
		ID: cmdID, RunID: runID, Kind: CmdManualRework,
		Payload: mustJSON(ManualReworkPayload{
			RunID: runID, PackageID: pkgID, CandidateSHA: cand, Confirmed: true,
			Reason: reason, Actor: "local-user",
		}),
	}
	payload := ManualReworkPayload{}
	if err := json.Unmarshal(cmd.Payload, &payload); err != nil {
		return CommandResult{}, err
	}
	if mutate != nil {
		mutate(&cmd, &payload)
		cmd.Payload = mustJSON(payload)
	}
	return e.Submit(cmd)
}

func manualReworkSteps(st RunState, pkgID, kind string) []Step {
	var out []Step
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil {
			continue
		}
		if pkgID != "" && s.WorkPackageID != pkgID {
			continue
		}
		if kind != "" && s.Kind != kind {
			continue
		}
		out = append(out, *s)
	}
	return out
}

func manualReworkCount(t *testing.T, e *Engine, runID, pkgID, kind string) int {
	t.Helper()
	return len(manualReworkSteps(e.Projection().Runs[runID], pkgID, kind))
}

func manualReworkPkgPtr(t *testing.T, st *RunState, pkgID string) *PackageState {
	t.Helper()
	pkg := st.Packages[pkgID]
	if pkg == nil {
		t.Fatalf("projection 缺少工作包 %s", pkgID)
	}
	return pkg
}

// p4d2GatedManualSetup 建立 work=manual + 2 个必审分片的工作包并等初始写者完成，返回真实候选/meta/specs/首片 pass 结果。
func p4d2GatedManualSetup(t *testing.T, env *autoMergeEnv, e *Engine, runID, pkgID string) (cand string, meta ShardMeta, specs []ReviewShardSpec, first CommandResult) {
	t.Helper()
	specs = autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
		agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, pkgID, PkgAwaitingReview)
	cand = autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta = autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	first = autoSubmitShardRaw(t, e, runID, pkgID, specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "p4d2-"+runID+"-shard-1")
	if !first.Accepted {
		t.Fatalf("首片 pass 应受理: %+v", first)
	}
	return cand, meta, specs, first
}

// p4d2TriggerAutoReworkAndNeedsHuman 提交第二片 blocker 触发真实自动 StepKindRework（在飞），再用缺 ShardID 的
// gated 提交把包归约 PkgNeedsHuman（允许人工打回），保留在飞自动打回与已核验候选。
func p4d2TriggerAutoReworkAndNeedsHuman(t *testing.T, e *Engine, env *autoMergeEnv, runID, pkgID, cand string, meta ShardMeta, specs []ReviewShardSpec, blockerID, prefix string) string {
	t.Helper()
	blocker := autoSubmitShardRaw(t, e, runID, pkgID, specs[1].ShardID, "reviewer.main", cand, blockerReviewJSON(blockerID), meta, prefix+"-shard-2-blocker")
	if !blocker.Accepted {
		t.Fatalf("第二片 blocker 应受理: %+v", blocker)
	}
	badRes, badErr := e.Submit(Command{
		ID: prefix + "-gate-fail", RunID: runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: "reviewer.main"}),
	})
	if badErr != nil || !badRes.Accepted || badRes.Status != PkgNeedsHuman {
		t.Fatalf("前置：gated fail 应把包归约 needs-human: res=%+v err=%v", badRes, badErr)
	}
	p := e.Projection()
	cur := pkgFromProj(p, runID, pkgID)
	rework := manualReworkSteps(p.Runs[runID], pkgID, StepKindRework)
	if cur.Status != PkgNeedsHuman || cur.ReworkRounds != 0 || cur.ReviewCandidateSHA != cand || cur.ReviewPassed || len(rework) != 1 || rework[0].Status != StepRunning {
		t.Fatalf("前置：needs-human + 唯一在飞自动打回 + 已核验候选不符: pkg=%+v rework=%+v", cur, rework)
	}
	return rework[0].ID
}

// p4d2Close 关闭 engine/store（测试模拟重启）；调用前需已释放任何阻塞 Runner 的通道。
func p4d2Close(t *testing.T, e *Engine, st *store.Store) {
	t.Helper()
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
}

// p4d2Reopen 用同一 store root 真实重新打开 store 与 NewEngine（loadFromDisk 恢复路径）。
func p4d2Reopen(t *testing.T, root string, runner Runner, disableAutoResumeQueued bool) (*Engine, *store.Store) {
	t.Helper()
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	e2, err := NewEngine(Config{Store: st2, Runner: runner, MaxRounds: 3, DisableAutoResumeQueued: disableAutoResumeQueued})
	if err != nil {
		_ = st2.Close()
		t.Fatalf("NewEngine after reopen: %v", err)
	}
	t.Cleanup(func() {
		_ = e2.Close()
		_ = st2.Close()
	})
	return e2, st2
}

// p4d2StripLedgers 从持久化 engine-state.json 的 run Ledger 与 engine-ledger.json 删除某 actionID（模拟 ledger 丢失/损坏，
// 用于验证业务状态 PendingManualRework 的崩溃对账幂等）。
func p4d2StripLedgers(t *testing.T, root, runID, actionID string) {
	t.Helper()
	runPath := filepath.Join(root, "runs", runID, "engine-state.json")
	b, err := os.ReadFile(runPath)
	if err != nil {
		t.Fatalf("read engine-state for ledger strip: %v", err)
	}
	var pr persistedRun
	if err := json.Unmarshal(b, &pr); err != nil {
		t.Fatalf("parse engine-state for ledger strip: %v", err)
	}
	delete(pr.Ledger, actionID)
	out, err := json.MarshalIndent(pr, "", "  ")
	if err != nil {
		t.Fatalf("marshal engine-state for ledger strip: %v", err)
	}
	if err := os.WriteFile(runPath, append(out, '\n'), 0o600); err != nil {
		t.Fatalf("write engine-state for ledger strip: %v", err)
	}
	globalPath := filepath.Join(root, "engine-ledger.json")
	gb, gerr := os.ReadFile(globalPath)
	if gerr == nil {
		var gl map[string]ledgerEntry
		if json.Unmarshal(gb, &gl) == nil {
			delete(gl, actionID)
			if gout, merr := json.MarshalIndent(gl, "", "  "); merr == nil {
				if werr := os.WriteFile(globalPath, append(gout, '\n'), 0o600); werr != nil {
					t.Fatalf("write global ledger for strip: %v", werr)
				}
			}
		}
	}
}

// TestManualReworkWaitsForSettledScopesAndDoesNotConsumeAutoRound 覆盖 P4d-2 的真实完整流程：
// ManualOnly pending + 后到 blocker 派出的真实自动 rework 正在飞 → 人工打回：
//   - 受理后等待停证（Accepted=true/Status=waiting-stop-evidence），不建续改 Writer；
//   - 旧待验收候选文件被真实标记 Invalidated，Engine Pending* 清空；等待期间 merge/approve 被禁（claims+handler）；
//   - Runner 真实收到 ctx 取消；EvStopFacts/终结事件回流且 Scope 收口 Settled 后自动派发 StepKindResume；
//   - 续改步骤同成员/同 worktree/同后端会话、Round=pkg.ReworkRounds、ReworkAttempt=0、ActionPlan=defaultActionPlan(owns)；
//   - 续改完成走 finishStep default → PkgAwaitingReview + CodeVersion++；ReworkRounds 不变（不耗自动轮）；
//   - 旧 pending 失效后直接 package.merge / manual.approve / ManualApproveWork 均拒绝，mission 未动。
func TestManualReworkWaitsForSettledScopesAndDoesNotConsumeAutoRound(t *testing.T) {
	env := newAutoMergeEnv(t, "run-p4d2-waits", nil)
	runID := env.runID
	const pkgID = "WP-1"
	const reason = "人工验收发现范围不符：请按新原因返工并保留已通过部分"

	var resumeMu sync.Mutex
	var resumeCalls []StepSpec
	reworkStarted := make(chan struct{})
	cancelObserved := make(chan struct{})
	releaseStop := make(chan struct{})
	resumeStarted := make(chan struct{})
	releaseResume := make(chan struct{})
	var startOnce, cancelOnce, resumeStartOnce, releaseResumeOnce sync.Once
	writeRunner := autoNormalRunner()
	resumeWriter := autoWriterRunner(
		func(spec StepSpec) string { return "src/a.txt" },
		func(spec StepSpec) string { return "package WP-1 manual rework\n" },
	)
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		switch spec.Kind {
		case StepKindRework:
			startOnce.Do(func() { close(reworkStarted) })
			<-ctx.Done()
			cancelOnce.Do(func() { close(cancelObserved) })
			<-releaseStop
			// 真实停证回流：先发 EvStopFacts（完整停证），再以最终事件终结；WriteNone 表示未写代码。
			facts := *provenStop()
			facts.Requested = true
			emit(StepEvent{RunID: runID, StepID: spec.ID, MemberID: spec.MemberID, Kind: EvStopFacts, StopFacts: &facts})
			return StepResult{SessionID: spec.BackendSessionID, Err: ctx.Err(), ExitCode: 1, Delivered: false, WriteState: WriteNone, StopFacts: &facts}, nil
		case StepKindResume:
			resumeMu.Lock()
			resumeCalls = append(resumeCalls, spec)
			resumeMu.Unlock()
			// 暂停在真实写入之前：用于验证「已派发/续改运行」窗口的同包 step.resume 闸门，不影响真实写入/完成。
			resumeStartOnce.Do(func() { close(resumeStarted) })
			<-releaseResume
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
			close(releaseStop)
		}
	})
	t.Cleanup(func() { releaseResumeOnce.Do(func() { close(releaseResume) }) })

	specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
		agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, pkgID, PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})

	// 首片 pass（1/2 incomplete）→ manual.approve 登记真实 ManualOnly pending。
	first := autoSubmitShardRaw(t, e, runID, pkgID, specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "p4d2-waits-shard-1")
	if !first.Accepted {
		t.Fatalf("首片 pass 应受理: %+v", first)
	}
	resA, errA := manualApproveCmd(e, "p4d2-waits-approve", runID, pkgID, cand, nil)
	if errA != nil || !resA.Accepted || resA.Status != PkgAwaitingAcceptance {
		t.Fatalf("前置：manual.approve 应登记 ManualOnly pending: res=%+v err=%v", resA, errA)
	}
	pre := pkgFromProj(e.Projection(), runID, pkgID)
	digest := pre.PendingDigest
	codeBefore := pre.CodeVersion
	if digest == "" || !pre.PendingManualOnly || pre.PendingCandidateSHA != cand || pre.ReviewPassed || pre.ApprovedSHA != "" ||
		pre.Worktree != env.wtPath && pre.Worktree != "" {
		t.Fatalf("前置：ManualOnly pending 字段不符: %+v", pre)
	}
	pcBefore, ok := manualReadPending(t, env.repo, runID, pkgID)
	if !ok || pcBefore.CandidateSHA != cand || pcBefore.Digest != digest || !pcBefore.ManualOnly || pcBefore.Invalidated {
		t.Fatalf("前置：应有有效 ManualOnly PendingCandidate 文件: %+v ok=%v", pcBefore, ok)
	}

	// 第二片 blocker → 真实自动 StepKindRework 派出并运行（在飞、未交付/未写入）。
	blocker := autoSubmitShardRaw(t, e, runID, pkgID, specs[1].ShardID, "reviewer.main", cand, blockerReviewJSON("B-P4D2"), meta, "p4d2-waits-shard-2-blocker")
	if !blocker.Accepted {
		t.Fatalf("第二片 blocker 应受理: %+v", blocker)
	}
	select {
	case <-reworkStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("等待自动打回 Runner 启动超时")
	}
	// 真实 gated fail 归约（缺 ShardID）让包进入允许人工打回的 PkgNeedsHuman，同时保留在飞自动打回与候选/pending 证据。
	badRes, badErr := e.Submit(Command{
		ID: "p4d2-waits-gate-fail", RunID: runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: "reviewer.main"}),
	})
	if badErr != nil || !badRes.Accepted || badRes.Status != PkgNeedsHuman {
		t.Fatalf("前置：gated fail 应把包归约 needs-human: res=%+v err=%v", badRes, badErr)
	}
	preProj := e.Projection()
	preRun := preProj.Runs[runID]
	prePkg := preRun.Packages[pkgID]
	if prePkg.Status != PkgNeedsHuman || prePkg.ReworkRounds != 0 || prePkg.PendingDigest != digest || prePkg.PendingCandidateSHA != cand ||
		!prePkg.PendingManualOnly || prePkg.ReviewCandidateSHA != cand || !preRun.NeedsHuman {
		t.Fatalf("前置：needs-human + 在飞自动打回 + ManualOnly pending 证据不符: pkg=%+v run.NeedsHuman=%v", prePkg, preRun.NeedsHuman)
	}
	autoRework := manualReworkSteps(preRun, pkgID, StepKindRework)
	if len(autoRework) != 1 || autoRework[0].Status != StepRunning {
		t.Fatalf("前置：应有唯一在飞自动打回步骤: %+v", autoRework)
	}
	autoReworkID := autoRework[0].ID

	// ---- 人工打回受理：取消在飞自动打回，等待 StopFacts/Scope Settled；不创建续改 Writer ----
	res, err := manualReworkCmd(e, "p4d2-waits-rework", runID, pkgID, cand, reason, nil)
	if err != nil || !res.Accepted || res.Status != manualReworkStatusWaiting {
		t.Fatalf("在飞人工打回应 Accepted=true/Status=waiting-stop-evidence: res=%+v err=%v", res, err)
	}
	select {
	case <-cancelObserved:
	case <-time.After(15 * time.Second):
		t.Fatal("manual.rework 必须经 Engine attempts[step].cancel() 真实取消在飞 Runner（ctx 未取消）")
	}
	if res.StepID != "" || len(res.StepIDs) != 1 || res.StepIDs[0] != autoReworkID {
		t.Fatalf("waiting 结果不得返回续改 StepID，应报告被取消的在飞步骤: %+v", res)
	}
	p := e.Projection()
	stNow := p.Runs[runID]
	pending := stNow.PendingManualRework
	if pending == nil || pending.Status != manualReworkStatusWaiting || pending.PackageID != pkgID || pending.CandidateSHA != cand ||
		pending.Reason != reason || pending.Actor != "local-user" || pending.ActionID != "p4d2-waits-rework" ||
		len(pending.CancelledStepIDs) != 1 || pending.CancelledStepIDs[0] != autoReworkID || pending.ResumeStepID != "" {
		t.Fatalf("waiting 的 PendingManualRework 不符: %+v", pending)
	}
	cur := pkgFromProj(p, runID, pkgID)
	if cur.ReworkRounds != 0 || cur.CodeVersion != codeBefore || cur.PendingDigest != "" || cur.PendingCandidateSHA != "" || cur.PendingManualOnly ||
		cur.RetryableRework || cur.MergeCommit != "" || cur.Status != PkgNeedsHuman || cur.ReviewCandidateSHA != cand || cur.ApprovedSHA != "" {
		t.Fatalf("waiting 期间包状态不符（Pending* 必须清空、ReworkRounds/CodeVersion 不变、旧候选保留展示）: %+v", cur)
	}
	if n := len(manualReworkSteps(stNow, pkgID, StepKindResume)); n != 0 {
		t.Fatalf("waiting-stop-evidence 期间绝不创建 StepKindResume，实际 %d 个", n)
	}
	if s := stNow.Steps[autoReworkID]; s == nil || s.Status != StepCancelling || !s.CancelRequested {
		t.Fatalf("在飞自动打回应被置 Cancelling/CancelRequested: %+v", s)
	}
	// 旧 PendingCandidate 文件真实失效（已落盘），Engine Pending* 已清空。
	pcAfter, ok := manualReadPending(t, env.repo, runID, pkgID)
	if !ok || !pcAfter.Invalidated || pcAfter.Published || pcAfter.MergeCommit != "" || pcAfter.CandidateSHA != cand ||
		pcAfter.Digest != digest || pcAfter.InvalidatedReason == "" || pcAfter.InvalidatedByActionID != "p4d2-waits-rework" || pcAfter.InvalidatedAt.IsZero() {
		t.Fatalf("旧 PendingCandidate 必须真实落盘 Invalidated（digest 不变、未发布）: %+v ok=%v", pcAfter, ok)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("人工打回不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
		t.Fatalf("等待停证期间写者 HEAD 不得被改写: %s != %s", got, cand)
	}

	// ---- 未证毕不 resume：等待窗口内不得建 Writer；claim/handler 对 merge/approve 禁用+拒绝 ----
	time.Sleep(250 * time.Millisecond)
	pWait := e.Projection()
	if len(manualReworkSteps(pWait.Runs[runID], pkgID, StepKindResume)) != 0 {
		t.Fatal("StopFacts/Scope 未证毕前不得创建续改步骤")
	}
	if gpkg := pkgFromProj(pWait, runID, pkgID); gpkg.ReworkRounds != 0 || gpkg.CodeVersion != codeBefore || gpkg.PendingDigest != "" {
		t.Fatalf("等待期间不得耗轮/推进 CodeVersion/恢复 pending: %+v", gpkg)
	}
	if pmWait := pWait.Runs[runID].PendingManualRework; pmWait == nil || pmWait.Status != manualReworkStatusWaiting || pmWait.ResumeStepID != "" {
		t.Fatalf("等待期间 PendingManualRework 应保持 waiting 且无续改步骤: %+v", pmWait)
	}
	// 等待期间同包 old pending 已失效：merge/approve 的 claim 与 handler 都必须拒绝，mission 不动、pending 文件不被“复活”。
	stClaim := pWait.Runs[runID]
	pkgClaim := stClaim.Packages[pkgID]
	if enabled, why := mergeActionClaim(&stClaim, pkgClaim, GateProgress{}); enabled || !strings.Contains(why, "人工打回") {
		t.Fatalf("PendingManualRework 等待期间 merge claim 必须 disabled + 真实原因: enabled=%v why=%q", enabled, why)
	}
	if enabled, why := approvalActionClaim(&stClaim, pkgClaim, GateProgress{}); enabled || !strings.Contains(why, "人工打回") {
		t.Fatalf("PendingManualRework 等待期间 approve claim 必须 disabled + 真实原因: enabled=%v why=%q", enabled, why)
	}
	resM, errM := manualMergeCmd(e, "p4d2-waits-merge-during", runID, pkgID, cand, digest, nil)
	if errM == nil || !errors.Is(errM, ErrBadCommand) || resM.Accepted || resM.Status != "rejected" || !strings.Contains(resM.Reason, "人工打回") {
		t.Fatalf("等待期间旧 pending 的 package.merge 必须 rejected（真实人工打回原因）: res=%+v err=%v", resM, errM)
	}
	resA2, errA2 := manualApproveCmd(e, "p4d2-waits-approve-during", runID, pkgID, cand, nil)
	if errA2 == nil || !errors.Is(errA2, ErrBadCommand) || resA2.Accepted || resA2.Status != "rejected" || !strings.Contains(resA2.Reason, "人工打回") {
		t.Fatalf("等待期间 manual.approve 必须 rejected（真实人工打回原因）: res=%+v err=%v", resA2, errA2)
	}
	if pcStill, ok := manualReadPending(t, env.repo, runID, pkgID); !ok || !pcStill.Invalidated || pcStill.Published {
		t.Fatalf("等待期间旧 pending 必须保持 Invalidated/未发布: %+v ok=%v", pcStill, ok)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("等待期间 merge/approve 拒绝不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	// ---- I-3 / M-3：waiting 期间同包 step.resume 与提交类命令均须 rejected+ErrBadCommand（不缓存）、零新步骤/零 Runner ----
	initialSteps := manualReworkSteps(stNow, pkgID, StepKindInitial)
	if len(initialSteps) != 1 || initialSteps[0].Status != StepDone {
		t.Fatalf("前置：应有唯一已 Done 的初始写者步骤: %+v", initialSteps)
	}
	initialStepID := initialSteps[0].ID
	gateStepsBefore := len(stNow.StepOrder)
	gateResumeCalls := func() int {
		resumeMu.Lock()
		defer resumeMu.Unlock()
		return len(resumeCalls)
	}
	gateIDs := []string{
		"p4d2-waits-resume-waiting", "p4d2-waits-submit-waiting", "p4d2-waits-review-waiting", "p4d2-waits-publish-waiting",
	}
	// step.resume 目标该包已 Done 的初始写者（若闸门缺失会复制成新的 StepKindResume 写者并在 queue 中被调度）。
	if rr, rerr := e.Submit(Command{
		ID: gateIDs[0], RunID: runID, Kind: CmdResumeStep,
		Payload: mustJSON(ResumePayload{RunID: runID, StepID: initialStepID}),
	}); rerr == nil || !errors.Is(rerr, ErrBadCommand) || rr.Accepted || rr.Status != "rejected" ||
		!strings.Contains(rr.Reason, "人工打回") || !strings.Contains(rr.Reason, "等待停止证据") {
		t.Fatalf("I-3：waiting 期间同包 step.resume 必须 rejected+ErrBadCommand+真实人工打回原因: res=%+v err=%v", rr, rerr)
	}
	// cmdSubmitStep：等待停证期间不得为该包插入额外写者/覆盖人工打回状态。
	if sr, serr := e.Submit(Command{
		ID: gateIDs[1], RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "p4d2-waits-injected-writer", MemberID: "coder.c1", WorkPackageID: pkgID,
			Worktree: env.wtPath, Cwd: env.wtPath, Owns: []string{"src/a.txt"}, Prompt: "等待人工打回期间禁止插入写者", Kind: StepKindInitial,
		}),
	}); serr == nil || !errors.Is(serr, ErrBadCommand) || sr.Accepted || sr.Status != "rejected" ||
		!strings.Contains(sr.Reason, "人工打回") || !strings.Contains(sr.Reason, "等待停止证据") {
		t.Fatalf("M-3：PendingManualRework 期间 cmdSubmitStep 必须 rejected+ErrBadCommand+真实原因: res=%+v err=%v", sr, serr)
	}
	// cmdSubmitReview：不得受理旧候选的新审阅提交。
	if revr, reverr := e.Submit(Command{
		ID: gateIDs[2], RunID: runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: "reviewer.main"}),
	}); reverr == nil || !errors.Is(reverr, ErrBadCommand) || revr.Accepted || revr.Status != "rejected" ||
		!strings.Contains(revr.Reason, "人工打回") || !strings.Contains(revr.Reason, "等待停止证据") {
		t.Fatalf("M-3：PendingManualRework 期间 cmdSubmitReview 必须 rejected+ErrBadCommand+真实原因: res=%+v err=%v", revr, reverr)
	}
	// cmdPublishPackage：legacy package.publish 也不能把已失效旧候选标为 published。
	if pubr, puberr := e.Submit(Command{
		ID: gateIDs[3], RunID: runID, Kind: CmdPublishPackage,
		Payload: mustJSON(PublishPayload{RunID: runID, PackageID: pkgID, MergeCommit: "ffffffffffffffffffffffffffffffffffffffff", ApprovedSHA: cand, Confirmed: true}),
	}); puberr == nil || !errors.Is(puberr, ErrBadCommand) || pubr.Accepted || pubr.Status != "rejected" ||
		!strings.Contains(pubr.Reason, "人工打回") || !strings.Contains(pubr.Reason, "等待停止证据") {
		t.Fatalf("M-3：PendingManualRework 期间 cmdPublishPackage 必须 rejected+ErrBadCommand+真实原因: res=%+v err=%v", pubr, puberr)
	}
	for _, id := range gateIDs {
		if _, cached := e.ledger[id]; cached {
			t.Fatalf("闸门拒绝 %s 不得写入 ledger（ErrBadCommand 不缓存假失败）", id)
		}
	}
	gateProj := e.Projection()
	gateRun := gateProj.Runs[runID]
	gatePkg := pkgFromProj(gateProj, runID, pkgID)
	if len(gateRun.StepOrder) != gateStepsBefore || len(gateRun.Steps) != gateStepsBefore {
		t.Fatalf("waiting 期间闸门拒绝不得新增/删除步骤: before=%d order=%d steps=%d", gateStepsBefore, len(gateRun.StepOrder), len(gateRun.Steps))
	}
	if gateRun.PendingManualRework == nil || gateRun.PendingManualRework.Status != manualReworkStatusWaiting || gateRun.PendingManualRework.ResumeStepID != "" {
		t.Fatalf("闸门拒绝不得改变 PendingManualRework: %+v", gateRun.PendingManualRework)
	}
	if gateResumeCalls() != 0 || gatePkg.CodeVersion != codeBefore || gatePkg.Status != PkgNeedsHuman {
		t.Fatalf("闸门拒绝不得启动续改 Runner/推进 CodeVersion/改包状态: calls=%d code=%d status=%s", gateResumeCalls(), gatePkg.CodeVersion, gatePkg.Status)
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
		t.Fatalf("闸门拒绝不得改写 HEAD: %s != %s", got, cand)
	}

	// ---- 证毕回流：Release StopFacts → Scope 收口 Settled → 自动派发同成员 StepKindResume → 完成 ----
	close(releaseStop)
	select {
	case <-resumeStarted:
	case <-time.After(60 * time.Second):
		t.Fatal("停证回流后应真实派发并启动续改 Runner")
	}
	// ---- I-3：dispatched/续改运行窗口同包 step.resume 仍必须拒绝（不得在人工续改完成前插入额外写者/改写 HEAD） ----
	waitCond(t, 30*time.Second, "停证回流后应为 rework-dispatched 且续改步骤 running", func() bool {
		pr := e.Projection()
		r := pr.Runs[runID]
		dp := r.PendingManualRework
		if dp == nil || dp.Status != manualReworkStatusDispatched || dp.ResumeStepID == "" {
			return false
		}
		s := r.Steps[dp.ResumeStepID]
		return s != nil && s.Status == StepRunning
	})
	dProj := e.Projection()
	dRun := dProj.Runs[runID]
	dPkg := pkgFromProj(dProj, runID, pkgID)
	dp := dRun.PendingManualRework
	if dp == nil || dp.Status != manualReworkStatusDispatched || dp.ResumeStepID == "" {
		t.Fatalf("停证回流后应为 rework-dispatched 且记录续改步骤: %+v", dp)
	}
	resumeStepID := dp.ResumeStepID
	if ds := dRun.Steps[resumeStepID]; ds == nil || ds.Status != StepRunning {
		t.Fatalf("续改步骤应已启动运行: %+v", ds)
	}
	dispatchedSteps := len(dRun.StepOrder)
	dispatchedCode := dPkg.CodeVersion
	dispatchedHead := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	for _, tc := range []struct {
		name     string
		target   string
		explicit bool
	}{
		{"initial-done", initialStepID, false},
		{"cancelled-auto-rework", autoReworkID, true},
	} {
		id := "p4d2-waits-resume-dispatched-" + tc.name
		dr, derr := e.Submit(Command{
			ID: id, RunID: runID, Kind: CmdResumeStep,
			Payload: mustJSON(ResumePayload{RunID: runID, StepID: tc.target, ExplicitCancelled: tc.explicit}),
		})
		if derr == nil || !errors.Is(derr, ErrBadCommand) || dr.Accepted || dr.Status != "rejected" ||
			!strings.Contains(dr.Reason, "人工打回") || !strings.Contains(dr.Reason, "已派发续改步骤") {
			t.Fatalf("I-3：续改运行窗口同包 step.resume(%s) 必须 rejected+ErrBadCommand+真实人工打回原因: res=%+v err=%v", tc.name, dr, derr)
		}
		if _, cached := e.ledger[id]; cached {
			t.Fatalf("续改运行窗口 step.resume(%s) 拒绝不得写入 ledger", tc.name)
		}
	}
	// dispatched 窗口下同类提交/publish 闸门同样生效（同一 manualReworkBlocksPackageAction 路径）。
	if sr, serr := e.Submit(Command{
		ID: "p4d2-waits-submit-dispatched", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "p4d2-waits-injected-writer-2", MemberID: "coder.c1", WorkPackageID: pkgID,
			Worktree: env.wtPath, Cwd: env.wtPath, Owns: []string{"src/a.txt"}, Prompt: "续改运行期间禁止插入写者", Kind: StepKindInitial,
		}),
	}); serr == nil || !errors.Is(serr, ErrBadCommand) || sr.Accepted || sr.Status != "rejected" ||
		!strings.Contains(sr.Reason, "人工打回") || !strings.Contains(sr.Reason, "已派发续改步骤") {
		t.Fatalf("I-3/M-3：续改运行窗口 cmdSubmitStep 仍须 rejected+ErrBadCommand+真实原因: res=%+v err=%v", sr, serr)
	}
	time.Sleep(150 * time.Millisecond)
	dProj2 := e.Projection()
	dRun2 := dProj2.Runs[runID]
	dPkg2 := pkgFromProj(dProj2, runID, pkgID)
	if len(dRun2.StepOrder) != dispatchedSteps || len(manualReworkSteps(dRun2, pkgID, StepKindResume)) != 1 {
		t.Fatalf("续改运行窗口闸门拒绝不得新增步骤: before=%d after=%d", dispatchedSteps, len(dRun2.StepOrder))
	}
	if dPkg2.CodeVersion != dispatchedCode || dPkg2.Status != PkgRunning {
		t.Fatalf("续改运行窗口闸门拒绝不得推进 CodeVersion/改包状态: code=%d(before %d) status=%s", dPkg2.CodeVersion, dispatchedCode, dPkg2.Status)
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != dispatchedHead || got != cand {
		t.Fatalf("续改运行窗口闸门拒绝不得改写 HEAD: %s (expected %s)", got, cand)
	}
	if resumeCallsNow := func() int {
		resumeMu.Lock()
		defer resumeMu.Unlock()
		return len(resumeCalls)
	}(); resumeCallsNow != 1 {
		t.Fatalf("续改运行窗口不得启动额外 Runner: resumeCalls=%d", resumeCallsNow)
	}
	releaseResumeOnce.Do(func() { close(releaseResume) })
	waitCond(t, 90*time.Second, "停证回流后自动派发续改并完成（AwaitingReview/PendingManualRework 清）", func() bool {
		pr := e.Projection()
		pk := pkgFromProj(pr, runID, pkgID)
		return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil
	})
	finalProj := e.Projection()
	finalRun := finalProj.Runs[runID]
	finalPkg := pkgFromProj(finalProj, runID, pkgID)
	if finalPkg.ReworkRounds != 0 {
		t.Fatalf("人工打回不得消耗自动打回轮次：ReworkRounds=%d（应保持 0）", finalPkg.ReworkRounds)
	}
	if finalPkg.CodeVersion != codeBefore+1 {
		t.Fatalf("续改完成应走 finishStep default 推进 CodeVersion 一次: before=%d after=%d", codeBefore, finalPkg.CodeVersion)
	}
	if finalPkg.ReviewPassed || finalPkg.ReviewCandidateSHA != "" || finalPkg.ApprovedSHA != "" || finalPkg.LastIssues != nil ||
		finalPkg.PendingDigest != "" || finalPkg.PendingCandidateSHA != "" || finalPkg.PendingManualOnly || finalPkg.MergeCommit != "" || finalPkg.RetryableRework {
		t.Fatalf("续改完成后旧候选/旧审阅/旧 pending 绑定必须全部失效: %+v", finalPkg)
	}
	if finalPkg.Reason != "执行完成，等待审查" {
		t.Fatalf("续改完成原因应为既有 finishStep default 文案: %q", finalPkg.Reason)
	}
	resumeSteps := manualReworkSteps(finalRun, pkgID, StepKindResume)
	if len(resumeSteps) != 1 {
		t.Fatalf("应只创建一个 StepKindResume，实际 %d: %+v", len(resumeSteps), resumeSteps)
	}
	if resumeSteps[0].Status != StepDone || resumeSteps[0].Round != 0 || resumeSteps[0].ReworkAttempt != 0 {
		t.Fatalf("续改步骤应 done/Round=0/ReworkAttempt=0: %+v", resumeSteps[0].StepSpec)
	}
	reworkSteps := manualReworkSteps(finalRun, pkgID, StepKindRework)
	if len(reworkSteps) != 1 || reworkSteps[0].ID != autoReworkID || reworkSteps[0].Status != StepCancelled {
		t.Fatalf("不应重复派发或重启旧自动打回：rework steps=%+v", reworkSteps)
	}
	if reworkSteps[0].WriteState != WriteNone || !reworkSteps[0].CancelRequested {
		t.Fatalf("被人工打回取消的自动打回应 Cancelled/WriteNone: %+v", reworkSteps[0])
	}
	// 续改 StepSpec：同 member/worktree/后端 session、ActionPlan=defaultActionPlan(owns)、Owns=pkg.Owns、prompt 含原因原文。
	resumeMu.Lock()
	calls := append([]StepSpec(nil), resumeCalls...)
	resumeMu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("续改 Runner 应只调用一次，实际 %d", len(calls))
	}
	rs := calls[0]
	if rs.MemberID != "coder.c1" || rs.Worktree != env.wtPath || rs.Cwd != env.wtPath || rs.BackendSessionID != "backend-coder.c1" ||
		rs.Round != 0 || rs.ReworkAttempt != 0 || rs.Kind != StepKindResume || rs.Origin != "resume" {
		t.Fatalf("续改步骤未沿用同成员/同 worktree/同后端 session 或轮次字段错误: %+v", rs)
	}
	if !rs.ActionPlan.WriteKeys.Complete || rs.ActionPlan.Operation != "write" || len(rs.ActionPlan.WriteKeys.Keys) != len(resumeSteps[0].ActionPlan.WriteKeys.Keys) ||
		len(rs.Owns) != 1 || rs.Owns[0] != "src/a.txt" {
		t.Fatalf("续改 ActionPlan/Owns 必须来自 defaultActionPlan(pkg.Owns): plan=%+v owns=%v", rs.ActionPlan, rs.Owns)
	}
	for _, k := range rs.ActionPlan.WriteKeys.Keys {
		if k.Kind != "path" || (k.Resource != "src/a.txt" && !strings.Contains(k.Resource, "outbox")) {
			t.Fatalf("defaultActionPlan 只应覆盖 pkg.Owns（及角色 outbox）: %+v", rs.ActionPlan.WriteKeys.Keys)
		}
	}
	if !strings.Contains(rs.Prompt, "人工打回") || !strings.Contains(rs.Prompt, reason) || !strings.Contains(rs.Prompt, cand) ||
		!strings.Contains(rs.Prompt, "不消耗任何自动打回轮次") {
		t.Fatalf("续改 prompt 必须含人工打回语义、真实原因原文与候选: %q", rs.Prompt)
	}
	// 新 HEAD / 新内容真实产出；mission 未动；旧 pending 仍 Invalidated/未发布。
	newHead := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	if newHead == cand {
		t.Fatal("人工打回续改应真实产生新 HEAD")
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("人工打回续改不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	pcFinal, ok := manualReadPending(t, env.repo, runID, pkgID)
	if !ok || !pcFinal.Invalidated || pcFinal.Published || pcFinal.CandidateSHA != cand || pcFinal.Digest != digest {
		t.Fatalf("旧 pending 文件最终应保持 Invalidated/未发布: %+v ok=%v", pcFinal, ok)
	}

	// ---- 旧 pending 失效后 direct merge/approve（含底层 ManualApproveWork）必须拒绝 ----
	resMOld, errMOld := manualMergeCmd(e, "p4d2-waits-old-merge", runID, pkgID, cand, digest, nil)
	if errMOld == nil || !errors.Is(errMOld, ErrBadCommand) || resMOld.Accepted || resMOld.Status != "rejected" {
		t.Fatalf("旧 pending 失效后 package.merge 必须拒绝: res=%+v err=%v", resMOld, errMOld)
	}
	resAOld, errAOld := manualApproveCmd(e, "p4d2-waits-old-approve", runID, pkgID, cand, nil)
	if errAOld == nil || !errors.Is(errAOld, ErrBadCommand) || resAOld.Accepted || resAOld.Status != "rejected" {
		t.Fatalf("旧 pending 失效后 manual.approve 必须拒绝: res=%+v err=%v", resAOld, errAOld)
	}
	if pm := e.publications[runID]; pm == nil {
		t.Fatal("人工打回受理应已初始化 PublicationManager（用于失效旧 pending）")
	} else {
		dec, mErr := pm.ManualApproveWork(context.Background(), ManualWorkRequest{
			PackageID: pkgID, CandidateSHA: cand, ExpectedDigest: digest, ActionID: "p4d2-direct-manual-approve-work",
			MissionDir: env.missionDir, MissionRef: env.missionRef, MemberWorktree: env.wtPath, Confirmed: true,
		})
		if mErr == nil || !errors.Is(mErr, ErrCandidateMismatch) || dec.Merged || dec.MergeSHA != "" || !strings.Contains(dec.Reason, "失效") {
			t.Fatalf("ManualApproveWork 必须拒绝 Invalidated 待验收记录: dec=%+v err=%v", dec, mErr)
		}
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("旧 pending 失效后的 merge/approve 拒绝不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	if finalPkgAfter := pkgFromProj(e.Projection(), runID, pkgID); finalPkgAfter.Status != PkgAwaitingReview || finalPkgAfter.MergeCommit != "" ||
		finalPkgAfter.PendingDigest != "" || finalPkgAfter.ReworkRounds != 0 {
		t.Fatalf("旧 pending 拒绝不得改变续改后的真实状态: %+v", finalPkgAfter)
	}

	// 事件/feed 真实、确定性幂等：waiting 与 dispatched 各一次，含 reason/actor/candidate/取消步骤/续改步骤。
	js, rerr := e.Store().ReadEvents(runID)
	if rerr != nil {
		t.Fatal(rerr)
	}
	waitingEvents, dispatchedEvents, needsEvents := 0, 0, 0
	for _, rec := range js.Records {
		if rec.Kind != "manual-rework" {
			continue
		}
		var d map[string]any
		if json.Unmarshal(rec.Data, &d) != nil {
			continue
		}
		if d["actionId"] != "p4d2-waits-rework" || d["packageId"] != pkgID || d["candidateSha"] != cand || d["actor"] != "local-user" ||
			d["reason"] != reason || d["consumesAutoRound"] != false || d["mode"] != MergeModeManual {
			t.Fatalf("manual-rework 事件数据不符: %+v", d)
		}
		switch d["status"] {
		case manualReworkStatusWaiting:
			waitingEvents++
			if ids, _ := d["cancelledStepIds"].([]any); len(ids) != 1 || ids[0] != autoReworkID {
				t.Fatalf("waiting 事件应记录 cancelledStepIds=[%s]: %+v", autoReworkID, d)
			}
		case "rework-dispatched":
			dispatchedEvents++
			if d["resumeStepId"] != resumeSteps[0].ID {
				t.Fatalf("dispatched 事件应记录真实续改步骤 ID: %+v", d)
			}
		case "needs-human":
			needsEvents++
		}
	}
	if waitingEvents != 1 || dispatchedEvents != 1 || needsEvents != 0 {
		t.Fatalf("manual-rework 事件应 waiting=1/dispatched=1/needs=0，实际 %d/%d/%d", waitingEvents, dispatchedEvents, needsEvents)
	}
	if _, ok := manualFeedHas(e, runID, "人工打回已受理"); !ok {
		t.Fatal("应写人工打回 waiting 的真实 feed")
	}
	if _, ok := manualFeedHas(e, runID, "已按人工打回派发原会话续改步骤 "+resumeSteps[0].ID); !ok {
		t.Fatal("应写人工打回 dispatched 的真实 feed")
	}
	if _, ok := manualFeedHas(e, runID, reason); !ok {
		t.Fatal("人工打回 feed 应保留真实原因原文")
	}
}
