package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// TestManualReworkCompletedReplayDoesNotMisreportUnfinishedOldAction 是复审 J-2 的真实回归（未完成旧动作）：
// A 受理落盘失败（persist-failed 不缓存）→ 收尾流程落盘并因依赖未满足真实入队（resume-queued，同时写出 dispatched 审计
// 事件）→ 重启/DisableAutoResumeQueued 把 queued 续改转 interrupted → pending needs-human → 清依赖后新 ActionID B 同包
// 同候选真正完成（pending 清）。此时 ledger 无 A、A 的续改步骤并非 Done：重放 A 旧 payload 绝不能被 completedReplay 凭
// dispatched 事件误报“已完成”并缓存假成功；必须走真实当前状态拒绝（rejected+ErrBadCommand），无新步骤/无 Runner/HEAD 不变。
func TestManualReworkCompletedReplayDoesNotMisreportUnfinishedOldAction(t *testing.T) {
	env := newAutoMergeEnv(t, "run-p4d2-j2-unfinished", nil)
	runID := env.runID
	const pkgID = "WP-1"
	const actionA = "p4d2-j2-old-a"
	const reasonA = "依赖未满足时人工打回：persist 失败后排队，旧动作未完成"

	var runnerCalls, resumeCalls atomic.Int32
	var resumeSeq atomic.Int32
	normalRunner := autoNormalRunner()
	resumeWriter := autoWriterRunner(
		func(spec StepSpec) string { return "src/a.txt" },
		func(spec StepSpec) string {
			return fmt.Sprintf("package WP-1 manual rework replay seq #%d\n", resumeSeq.Add(1))
		},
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
	cand := manualGatedPassPending(t, env, e, pkgID, specs, "p4d2-j2-unfinished")
	codeBefore := pkgFromProj(e.Projection(), runID, pkgID).CodeVersion
	if runnerCalls.Load() != 1 {
		t.Fatalf("前置：仅初始写者应调用 Runner 一次，实际 %d", runnerCalls.Load())
	}

	// 注入依赖 → 受理时续改只能排队（resume-queued）；不启动 Runner。
	e.RegisterCommandHandler("test.p4d2-j2-set-depends", func(e *Engine, cmd Command) (CommandResult, error) {
		st := e.runs[runID]
		var deps []string
		if err := json.Unmarshal(cmd.Payload, &deps); err != nil {
			return CommandResult{Accepted: false}, err
		}
		st.Packages[pkgID].Depends = deps
		return CommandResult{Accepted: true, RunID: runID, SessionID: st.SessionID, Status: st.Packages[pkgID].Status}, nil
	})
	if depRes, depErr := e.Submit(Command{ID: "p4d2-j2-set-depends", RunID: runID, Kind: "test.p4d2-j2-set-depends", Payload: mustJSON([]string{"WP-0"})}); depErr != nil || !depRes.Accepted {
		t.Fatalf("set-depends hook 失败: res=%+v err=%v", depRes, depErr)
	}

	// A：受理 persist 失败一次（不缓存）；收尾流程在收尾 persist 成功后真实入队 resume（并写 dispatched 审计事件）。
	injected := errors.New("injected old-action accept persist failure")
	var persistCalls atomic.Int32
	e.persistRunTestHook = func(string) error {
		if persistCalls.Add(1) == 1 {
			return injected
		}
		return nil
	}
	resA, errA := manualReworkCmd(e, actionA, runID, pkgID, cand, reasonA, nil)
	e.persistRunTestHook = nil
	if errA == nil || !errors.Is(errA, ErrBadCommand) || !errors.Is(errA, injected) || resA.Accepted || resA.Status != "persist-failed" {
		t.Fatalf("A：受理 persist 失败应返回 persist-failed+ErrBadCommand: res=%+v err=%v", resA, errA)
	}
	if _, cached := e.ledger[actionA]; cached {
		t.Fatal("A：persist-failed 不得被缓存进 ledger")
	}
	pa := e.Projection()
	pmA := pa.Runs[runID].PendingManualRework
	if pmA == nil || pmA.Status != manualReworkStatusResumeQueued || pmA.ActionID != actionA || pmA.ResumeStepID == "" {
		t.Fatalf("A：收尾流程应落盘为 resume-queued: %+v", pmA)
	}
	oldResumeID := pmA.ResumeStepID
	if s := pa.Runs[runID].Steps[oldResumeID]; s == nil || s.Status != StepQueued || s.Kind != StepKindResume {
		t.Fatalf("A：续改步骤应在队列中（未启动）: %+v", s)
	}
	// 关键：resume-queued 时已写出 dispatched 审计事件（其本身不代表完成）。
	evd, ok := manualEventData(t, e, runID, "manual-rework", actionA, manualReworkStatusDispatched)
	if !ok {
		t.Fatal("A：resume-queued 时应已写 dispatched 审计事件（J-2 误报的来源）")
	}
	if got, _ := evd["resumeStepId"].(string); got != oldResumeID {
		t.Fatalf("A：dispatched 事件的 resumeStepId 应为排队续改步骤: %q != %q", got, oldResumeID)
	}

	// 真实重启 + DisableAutoResumeQueued=true：queued 续改转 interrupted → pending needs-human，不自动恢复/不调 Runner。
	root := e.Store().Root()
	p4d2Close(t, e, stStore)
	reopened, _ := p4d2Reopen(t, root, runner, true)
	time.Sleep(200 * time.Millisecond)
	rp := reopened.Projection()
	rpRun := rp.Runs[runID]
	rpPkg := pkgFromProj(rp, runID, pkgID)
	pm := rpRun.PendingManualRework
	if pm == nil || pm.Status != manualReworkStatusNeedsHuman || pm.ActionID != actionA || pm.ResumeStepID != "" ||
		!strings.Contains(pm.Detail, "从未启动") || !strings.Contains(pm.Detail, "interrupted") {
		t.Fatalf("J-2 前置：重启禁用自动恢复 queued 续改后 A 应 needs-human + 真实原因: %+v", pm)
	}
	if s := rpRun.Steps[oldResumeID]; s == nil || s.Status != StepInterrupted {
		t.Fatalf("J-2 前置：旧 queued 续改应转 interrupted（非 Done）: %+v", s)
	}
	if !rpRun.NeedsHuman || rpPkg.Status != PkgNeedsHuman {
		t.Fatalf("J-2 前置：A 的 needs-human 应保留: run=%v pkg=%s", rpRun.NeedsHuman, rpPkg.Status)
	}
	if _, cached := reopened.ledger[actionA]; cached {
		t.Fatal("J-2 前置：A 的 persist-failed 结果不应在重启 ledger 中")
	}
	if resumeCalls.Load() != 0 {
		t.Fatalf("J-2 前置：重启/DisableAutoResumeQueued 不得自动调续改 Runner，实际 %d", resumeCalls.Load())
	}

	// 清依赖（正常命令触达调度；A 无人可恢复，旧 interrupted 步骤不自动重跑）。
	reopened.RegisterCommandHandler("test.p4d2-j2-clear-depends", func(e *Engine, cmd Command) (CommandResult, error) {
		st := e.runs[runID]
		st.Packages[pkgID].Depends = nil
		return CommandResult{Accepted: true, RunID: runID, SessionID: st.SessionID, Status: st.Packages[pkgID].Status}, nil
	})
	if clearRes, clearErr := reopened.Submit(Command{ID: "p4d2-j2-clear-depends", RunID: runID, Kind: "test.p4d2-j2-clear-depends", Payload: mustJSON("clear")}); clearErr != nil || !clearRes.Accepted {
		t.Fatalf("clear-depends hook 失败: res=%+v err=%v", clearRes, clearErr)
	}
	if resumeCalls.Load() != 0 {
		t.Fatalf("清依赖后 A 仍处于 needs-human，不得自动重跑旧 interrupted 步骤: %d", resumeCalls.Load())
	}

	// 新 ActionID B（同包同候选）真正完成续改。
	resB, errB := manualReworkCmd(reopened, "p4d2-j2-new-b", runID, pkgID, cand, "人工处理依赖后用新动作真正完成续改", nil)
	if errB != nil || !resB.Accepted || resB.Status != manualReworkStatusDispatched || resB.StepID == "" || resB.StepID == oldResumeID {
		t.Fatalf("J-2：新 ActionID B 应重新派发并完成: res=%+v err=%v", resB, errB)
	}
	waitCond(t, 90*time.Second, "J-2：B 的新续改应真实完成（AwaitingReview/pending 清/run 不再 needs-human）", func() bool {
		pr := reopened.Projection()
		pk := pkgFromProj(pr, runID, pkgID)
		return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil && !pr.Runs[runID].NeedsHuman
	})
	afterBProj := reopened.Projection()
	afterBRun := afterBProj.Runs[runID]
	afterBPkg := pkgFromProj(afterBProj, runID, pkgID)
	if resumeCalls.Load() != 1 || runnerCalls.Load() != 2 {
		t.Fatalf("J-2：仅 B 的续改应调用 Runner（总 2）: resume=%d total=%d", resumeCalls.Load(), runnerCalls.Load())
	}
	if afterBPkg.ReworkRounds != 0 || afterBPkg.CodeVersion != codeBefore+1 {
		t.Fatalf("J-2：B 续改不得耗自动轮并应推进 CodeVersion 一次: rounds=%d code=%d(before %d)", afterBPkg.ReworkRounds, afterBPkg.CodeVersion, codeBefore)
	}
	if old := afterBRun.Steps[oldResumeID]; old == nil || old.Status != StepInterrupted {
		t.Fatalf("J-2：A 的旧续改必须保持 interrupted（未完成）: %+v", old)
	}
	headAfterB := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	if headAfterB == cand {
		t.Fatal("J-2：B 续改应真实产生新 HEAD")
	}

	// ---- J-2 核心：A 从未完成（续改 interrupted）→ 重放 A 旧 payload 不得 Accepted/不得缓存成功 ----
	if _, cached := reopened.ledger[actionA]; cached {
		t.Fatal("J-2 前置：A 的旧动作 ledger 应缺失（persist-failed 未缓存）")
	}
	stepsBeforeReplay := len(afterBRun.StepOrder)
	dupA, dupErr := manualReworkCmd(reopened, actionA, runID, pkgID, cand, reasonA, nil)
	if dupErr == nil || !errors.Is(dupErr, ErrBadCommand) || dupA.Accepted || dupA.Duplicate ||
		dupA.Status != "rejected" || !strings.Contains(dupA.Reason, "awaiting-review") {
		t.Fatalf("J-2：A 的续改是 interrupted（未 Done），重放 A 绝不能凭 dispatched 审计事件返回 Accepted/Duplicate 假成功；应为当前真实状态 rejected+ErrBadCommand: res=%+v err=%v", dupA, dupErr)
	}
	if _, cached := reopened.ledger[actionA]; cached {
		t.Fatal("J-2：未完成 A 的 rejected 结果不得被缓存（ErrBadCommand 不缓存；更不得缓存成功）")
	}
	afterReplay := reopened.Projection()
	ar := afterReplay.Runs[runID]
	if len(ar.StepOrder) != stepsBeforeReplay || ar.PendingManualRework != nil || ar.NeedsHuman {
		t.Fatalf("J-2：重放未完成 A 不得新建/改动步骤或 pending: steps=%d pending=%+v needsHuman=%v", len(ar.StepOrder), ar.PendingManualRework, ar.NeedsHuman)
	}
	if resumeCalls.Load() != 1 || runnerCalls.Load() != 2 {
		t.Fatalf("J-2：重放未完成 A 不得启动 Runner: resume=%d total=%d", resumeCalls.Load(), runnerCalls.Load())
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != headAfterB {
		t.Fatalf("J-2：重放未完成 A 不得改写 HEAD: %s != %s", got, headAfterB)
	}
	// 旧 ActionID 异 payload 仍 ErrDuplicateID（不得借未完成旧 ID 重开新动作）。
	if mres, merr := manualReworkCmd(reopened, actionA, runID, pkgID, cand, reasonA+"（被篡改的原因）", nil); merr == nil || !errors.Is(merr, ErrDuplicateID) || mres.Accepted || mres.Duplicate {
		t.Fatalf("J-2：旧 ActionID 异 payload 必须 ErrDuplicateID: res=%+v err=%v", mres, merr)
	}
	if rr := reopened.Projection().Runs[runID]; len(rr.StepOrder) != stepsBeforeReplay || resumeCalls.Load() != 1 || runnerCalls.Load() != 2 {
		t.Fatalf("J-2：旧 ActionID 异 payload 拒绝不得产生新步骤/Runner: steps=%d resume=%d total=%d", len(rr.StepOrder), resumeCalls.Load(), runnerCalls.Load())
	}
}

// TestManualReworkCompletedReplayWinsOverNewPendingAndRequiresDoneStep 是复审 J-2 的真实回归（真正完成 + 新 pending/完成）：
//   - A 真正完成（续改 StepDone）后删掉其 in-memory ledger（模拟 ledger 丢失）；
//   - 新候选登记后新 ActionID B 真实受理但依赖未满足 → B 处于 resume-queued（当前 pending=B）；
//     重放 A 旧 payload 仍必须返回 A 自己的 Duplicate 原始 StepID（不报 B、不触碰 B pending、不启动写者、不改 HEAD）；
//   - 清依赖 B 完成后再重放 A（再删 ledger）仍返回 A 的 Duplicate 原始 StepID；
//   - 同 actionId 存在冲突 payload 审计记录时（即使同 ID 也有真实完成记录）优先 ErrDuplicateID，不被 done 覆盖、不缓存成功。
func TestManualReworkCompletedReplayWinsOverNewPendingAndRequiresDoneStep(t *testing.T) {
	env := newAutoMergeEnv(t, "run-p4d2-j2-done", nil)
	runID := env.runID
	const pkgID = "WP-1"
	const actionA = "p4d2-j2-done-a"
	const actionB = "p4d2-j2-done-b"
	const reasonA = "人工打回 A：真正完成后再被新动作取代"
	const reasonB = "人工打回 B：新 pending 不应被旧 A 重放干扰"

	var runnerCalls, resumeCalls atomic.Int32
	var resumeSeq atomic.Int32
	normalRunner := autoNormalRunner()
	resumeWriter := autoWriterRunner(
		func(spec StepSpec) string { return "src/a.txt" },
		func(spec StepSpec) string {
			return fmt.Sprintf("package WP-1 manual rework replay seq #%d\n", resumeSeq.Add(1))
		},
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
	cand1 := manualGatedPassPending(t, env, e, pkgID, specs, "p4d2-j2-done")
	codeBefore := pkgFromProj(e.Projection(), runID, pkgID).CodeVersion

	// A：正常受理并真实完成续改。
	resA, errA := manualReworkCmd(e, actionA, runID, pkgID, cand1, reasonA, nil)
	if errA != nil || !resA.Accepted || resA.Status != manualReworkStatusDispatched || resA.StepID == "" {
		t.Fatalf("前置：A 人工打回应受理并派发: res=%+v err=%v", resA, errA)
	}
	resumeAID := resA.StepID
	waitCond(t, 90*time.Second, "J-2：A 的续改应真实完成（AwaitingReview/pending 清）", func() bool {
		pr := e.Projection()
		pk := pkgFromProj(pr, runID, pkgID)
		return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil && !pr.Runs[runID].NeedsHuman
	})
	projA := e.Projection()
	if s := projA.Runs[runID].Steps[resumeAID]; s == nil || s.Kind != StepKindResume || s.Status != StepDone {
		t.Fatalf("J-2 前置：A 的续改步骤必须真实 StepDone: %+v", s)
	}
	headAfterA := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	if headAfterA == cand1 {
		t.Fatal("J-2 前置：A 续改应产生新 HEAD")
	}
	if got := pkgFromProj(projA, runID, pkgID); got.CodeVersion != codeBefore+1 || got.ReworkRounds != 0 || got.ReviewCandidateSHA != "" {
		t.Fatalf("J-2 前置：A 完成后包状态不符: %+v", got)
	}

	// 测试钩子：删除 in-memory ledger 条目（模拟 ledger 丢失；handleCommand 只查 in-memory ledger）。
	e.RegisterCommandHandler("test.p4d2-j2-drop-ledger", func(e *Engine, cmd Command) (CommandResult, error) {
		var id string
		if err := json.Unmarshal(cmd.Payload, &id); err != nil {
			return CommandResult{Accepted: false}, err
		}
		delete(e.ledger, id)
		return CommandResult{Accepted: true, RunID: runID, SessionID: e.runs[runID].SessionID, Status: "ledger-dropped"}, nil
	})
	dropLedger := func(cmdID, actionID string) {
		t.Helper()
		r, err := e.Submit(Command{ID: cmdID, RunID: runID, Kind: "test.p4d2-j2-drop-ledger", Payload: mustJSON(actionID)})
		if err != nil || !r.Accepted {
			t.Fatalf("drop ledger %s 失败: res=%+v err=%v", actionID, r, err)
		}
		if _, cached := e.ledger[actionID]; cached {
			t.Fatalf("前置：ledger 应已删除 %s", actionID)
		}
	}
	dropLedger("p4d2-j2-drop-a-1", actionA)

	// 新候选（A 续改后的 HEAD）重新收齐两个分片 → PkgPassed + durable pending，B 才可合法发起。
	passB := manualSubmitAllShards(t, env, e, runID, pkgID, "reviewer.main", headAfterA, []string{"src/a.txt"}, specs, "p4d2-j2-done-bpass")
	if !passB.Accepted || passB.Status != PkgPassed {
		t.Fatalf("J-2 前置：新候选两片 pass 应登记 pending 并 PkgPassed: %+v", passB)
	}
	if pkg := pkgFromProj(e.Projection(), runID, pkgID); pkg.PendingDigest == "" || pkg.PendingCandidateSHA != headAfterA {
		t.Fatalf("J-2 前置：新候选 pending 字段不符: %+v", pkg)
	}

	// 注入依赖使 B 的续改真实排队（B pending 保持活跃，用于验证重放 A 不触碰 B）。
	e.RegisterCommandHandler("test.p4d2-j2-set-depends", func(e *Engine, cmd Command) (CommandResult, error) {
		st := e.runs[runID]
		var deps []string
		if err := json.Unmarshal(cmd.Payload, &deps); err != nil {
			return CommandResult{Accepted: false}, err
		}
		st.Packages[pkgID].Depends = deps
		return CommandResult{Accepted: true, RunID: runID, SessionID: st.SessionID, Status: st.Packages[pkgID].Status}, nil
	})
	if depRes, depErr := e.Submit(Command{ID: "p4d2-j2-set-depends", RunID: runID, Kind: "test.p4d2-j2-set-depends", Payload: mustJSON([]string{"WP-0"})}); depErr != nil || !depRes.Accepted {
		t.Fatalf("set-depends hook 失败: res=%+v err=%v", depRes, depErr)
	}
	resB, errB := manualReworkCmd(e, actionB, runID, pkgID, headAfterA, reasonB, nil)
	if errB != nil || !resB.Accepted || resB.Status != manualReworkStatusDispatched || resB.StepID == "" || resB.StepID == resumeAID {
		t.Fatalf("J-2 前置：B 人工打回应受理并排队: res=%+v err=%v", resB, errB)
	}
	resumeBID := resB.StepID
	pB := e.Projection()
	pmB := pB.Runs[runID].PendingManualRework
	if pmB == nil || pmB.ActionID != actionB || pmB.Status != manualReworkStatusResumeQueued || pmB.ResumeStepID != resumeBID {
		t.Fatalf("J-2 前置：B 应为当前 pending（resume-queued）: %+v", pmB)
	}
	if s := pB.Runs[runID].Steps[resumeBID]; s == nil || s.Status != StepQueued {
		t.Fatalf("J-2 前置：B 续改应 queued: %+v", s)
	}
	stepsWithBPending := len(pB.Runs[runID].StepOrder)
	if resumeCalls.Load() != 1 || runnerCalls.Load() != 2 {
		t.Fatalf("J-2 前置：仅 A 续改应已运行（总 2），B 排队中: resume=%d total=%d", resumeCalls.Load(), runnerCalls.Load())
	}

	// ---- A 已完成而 B pending：删 A ledger 后重放 A → 必须返回 A 自己的 Duplicate 原 StepID，不触碰 B ----
	replayA1, rerr1 := manualReworkCmd(e, actionA, runID, pkgID, cand1, reasonA, nil)
	if rerr1 != nil || !replayA1.Accepted || !replayA1.Duplicate || replayA1.Status != manualReworkStatusDispatched || replayA1.StepID != resumeAID {
		t.Fatalf("J-2：A 真正完成（续改 StepDone）后，即使 B 是当前 pending，重放 A 仍应返回 A 的 Duplicate 原 StepID（不得报 B/不得被 pending 拒）: res=%+v err=%v", replayA1, rerr1)
	}
	afterReplay1 := e.Projection()
	ar1 := afterReplay1.Runs[runID]
	pmB1 := ar1.PendingManualRework
	if pmB1 == nil || pmB1.ActionID != actionB || pmB1.Status != manualReworkStatusResumeQueued || pmB1.ResumeStepID != resumeBID ||
		!strings.Contains(pmB1.Detail, "依赖") {
		t.Fatalf("J-2：重放已完成 A 不得触碰/替换当前 pending B: %+v", pmB1)
	}
	if len(ar1.StepOrder) != stepsWithBPending || len(manualReworkSteps(ar1, pkgID, StepKindResume)) != 2 {
		t.Fatalf("J-2：重放 A 不得新增/删除步骤: before=%d after=%d", stepsWithBPending, len(ar1.StepOrder))
	}
	if s := ar1.Steps[resumeBID]; s == nil || s.Status != StepQueued {
		t.Fatalf("J-2：重放 A 不得启动/改变 B 的排队续改步骤: %+v", s)
	}
	if resumeCalls.Load() != 1 || runnerCalls.Load() != 2 {
		t.Fatalf("J-2：重放 A 不得启动写者: resume=%d total=%d", resumeCalls.Load(), runnerCalls.Load())
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != headAfterA {
		t.Fatalf("J-2：重放 A 不得改写 HEAD: %s != %s", got, headAfterA)
	}
	// 重放结果进入 ledger 的只能是 A 自己的正面 Duplicate 结果（不是 B、不是假失败）。
	if le, cached := e.ledger[actionA]; !cached {
		t.Fatal("J-2：A 完成后重放应进入 ledger 幂等缓存")
	} else if !le.Result.Accepted || !le.Result.Duplicate || le.Result.StepID != resumeAID {
		t.Fatalf("J-2：ledger 缓存的 A 重放结果应为 A 自己的 Duplicate 原 StepID: %+v", le.Result)
	}

	// 清依赖：B 真实启动并完成续改。
	e.RegisterCommandHandler("test.p4d2-j2-clear-depends", func(e *Engine, cmd Command) (CommandResult, error) {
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
	if clearRes, clearErr := e.Submit(Command{ID: "p4d2-j2-clear-depends", RunID: runID, Kind: "test.p4d2-j2-clear-depends", Payload: mustJSON("clear")}); clearErr != nil || !clearRes.Accepted {
		t.Fatalf("clear-depends hook 失败: res=%+v err=%v", clearRes, clearErr)
	}
	waitCond(t, 90*time.Second, "J-2：清依赖后 B 的续改应真实完成（AwaitingReview/pending 清）", func() bool {
		pr := e.Projection()
		pk := pkgFromProj(pr, runID, pkgID)
		return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil && !pr.Runs[runID].NeedsHuman
	})
	afterBProj := e.Projection()
	afterBRun := afterBProj.Runs[runID]
	afterBPkg := pkgFromProj(afterBProj, runID, pkgID)
	if s := afterBRun.Steps[resumeBID]; s == nil || s.Status != StepDone {
		t.Fatalf("J-2：B 的续改步骤应完成: %+v", s)
	}
	if afterBPkg.ReworkRounds != 0 || afterBPkg.CodeVersion != codeBefore+2 {
		t.Fatalf("J-2：A+B 两次人工续改各推进 CodeVersion 一次且不耗自动轮: rounds=%d code=%d(before %d)", afterBPkg.ReworkRounds, afterBPkg.CodeVersion, codeBefore)
	}
	if resumeCalls.Load() != 2 || runnerCalls.Load() != 3 {
		t.Fatalf("J-2：A+B 续改各运行一次（总 3）: resume=%d total=%d", resumeCalls.Load(), runnerCalls.Load())
	}
	headAfterB := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	if headAfterB == headAfterA {
		t.Fatal("J-2：B 续改应真实产生新 HEAD")
	}
	stepsAfterB := len(afterBRun.StepOrder)

	// ---- A 完成、B 也完成：再删 A ledger 重放 A 仍应返回 A 的 Duplicate 原 StepID（不重复/不报 B） ----
	dropLedger("p4d2-j2-drop-a-2", actionA)
	replayA2, rerr2 := manualReworkCmd(e, actionA, runID, pkgID, cand1, reasonA, nil)
	if rerr2 != nil || !replayA2.Accepted || !replayA2.Duplicate || replayA2.Status != manualReworkStatusDispatched || replayA2.StepID != resumeAID {
		t.Fatalf("J-2：A 完成、B 也完成后重放 A 仍应返回 A 的 Duplicate 原 StepID: res=%+v err=%v", replayA2, rerr2)
	}
	if rr := e.Projection().Runs[runID]; rr.PendingManualRework != nil || len(rr.StepOrder) != stepsAfterB ||
		len(manualReworkSteps(rr, pkgID, StepKindResume)) != 2 || resumeCalls.Load() != 2 || runnerCalls.Load() != 3 {
		t.Fatalf("J-2：B 完成后重放 A 不得新增步骤/写者/pending: steps=%d resume=%d total=%d pending=%+v", len(rr.StepOrder), resumeCalls.Load(), runnerCalls.Load(), rr.PendingManualRework)
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != headAfterB {
		t.Fatalf("J-2：B 完成后重放 A 不得改写 HEAD: %s != %s", got, headAfterB)
	}

	// ---- 同 actionId 有冲突 payload 记录时，即使同 ID 也有真实 Done 记录，也必须 ErrDuplicateID（sawMismatch 不被 done 覆盖）----
	dropLedger("p4d2-j2-drop-a-3", actionA)
	if _, aevErr := e.Store().AppendEvent(runID, store.EventRecord{
		Kind: "manual-rework", MemberID: "coder.c1", Body: "conflicting old manual-rework record (J-2 mismatch precedence)",
		Data: mustJSON(map[string]any{
			"actionId": actionA, "packageId": pkgID, "candidateSha": cand1,
			"reason": "与 A 原始 payload 冲突的旧原因", "actor": "local-user",
			"status": manualReworkStatusDispatched, "resumeStepId": resumeAID, "cancelledStepIds": []string{},
		}),
	}); aevErr != nil {
		t.Fatalf("注入冲突 manual-rework 审计记录失败: %v", aevErr)
	}
	mres, merr := manualReworkCmd(e, actionA, runID, pkgID, cand1, reasonA, nil)
	if merr == nil || !errors.Is(merr, ErrDuplicateID) || mres.Accepted || mres.Duplicate {
		t.Fatalf("J-2：同 actionId 存在冲突 payload 记录时（即使有 done 记录）必须 ErrDuplicateID、不得被 done 覆盖成成功: res=%+v err=%v", mres, merr)
	}
	if le, cached := e.ledger[actionA]; cached {
		// ErrDuplicateID 的 rejected 回执按 handleCommand 既有语义可被缓存，但绝不能缓存 Accepted/Duplicate 成功。
		if le.Result.Accepted || le.Result.Duplicate || le.Result.Status != "rejected" {
			t.Fatalf("J-2：冲突 payload 的 ErrDuplicateID 不得缓存 Accepted/Duplicate 成功结果: %+v", le.Result)
		}
	}
	if rr := e.Projection().Runs[runID]; len(rr.StepOrder) != stepsAfterB || rr.PendingManualRework != nil || resumeCalls.Load() != 2 || runnerCalls.Load() != 3 {
		t.Fatalf("J-2：冲突 payload 拒绝不得产生新步骤/写者: steps=%d resume=%d total=%d", len(rr.StepOrder), resumeCalls.Load(), runnerCalls.Load())
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != headAfterB {
		t.Fatalf("J-2：冲突 payload 拒绝不得改写 HEAD: %s != %s", got, headAfterB)
	}
}
