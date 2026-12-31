package engine

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/worktree"
)

// TestManualMergePostMergeBudgetExpiredReconcilesWithFreshBudget 覆盖 Round98 O-3：
// 人工合并主预算（manualMergeTimeout）在 git merge 已产生、收尾 done 审计尚未落盘时耗尽，
// 旧实现随后仍用已过期的合并 ctx 对账→失败→needs-human/无 MergeSHA（靠用户同 ID 重试才自愈）。
// 修复后第 9 步对账使用独立 manualMergeReconcileTimeout 预算，在同一命令内按真实 merge commit 补记
// published、待验收状态、审计/feed 并释放写域；不重复 merge。测试缩短主预算并用既有 HookAfterMerge
// 确定性模拟“merge 后收尾失败且主预算已耗尽”（生产钩子 nil 时无行为）。
func TestManualMergePostMergeBudgetExpiredReconcilesWithFreshBudget(t *testing.T) {
	prev := manualMergeTimeout
	manualMergeTimeout = 20 * time.Second
	t.Cleanup(func() { manualMergeTimeout = prev })

	env := newAutoMergeEnv(t, "run-manual-post-merge-budget", nil)
	runner := autoWriterRunner(
		func(spec StepSpec) string { return "src/a.txt" },
		func(spec StepSpec) string { return "candidate edit for post-merge budget\n" },
	)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	// 必须在首次登记 pending（创建并缓存 PublicationManager）之前设置钩子；仅 package.merge 的 worktree.Merge
	// 会调用 HookAfterMerge，登记阶段不触发。钩子在 merge 成功、done 审计落盘前睡过主预算截止点，
	// 确定性模拟收尾阶段预算耗尽。
	var hookRan atomic.Bool
	e.mergeOptsTestHook = func(opts *worktree.MergeOptions) {
		opts.HookAfterMerge = func(worktree.MergedFact) error {
			hookRan.Store(true)
			time.Sleep(manualMergeTimeout + 300*time.Millisecond)
			return errors.New("injected post-merge closeout failure after budget expiry")
		}
	}
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	cand := manualGatedPassPending(t, env, e, "WP-1", specs, "manual-post-merge-budget")
	digest := pkgFromProj(e.Projection(), runID, "WP-1").PendingDigest

	res, err := manualMergeCmd(e, "manual-merge-budget-expired", runID, "WP-1", cand, digest, nil)
	if !hookRan.Load() {
		t.Fatalf("测试钩子未执行（merge 未到 post-merge 阶段）: res=%+v err=%v", res, err)
	}
	if err != nil || !res.Accepted || res.Status != PkgPublished {
		t.Fatalf("merge 已产生且主预算耗尽后，独立对账预算应在同一命令内补记 published，不得 needs-human: res=%+v err=%v", res, err)
	}
	var data map[string]string
	if err := json.Unmarshal(res.Data, &data); err != nil || data["mergeCommit"] == "" || data["candidateSha"] != cand {
		t.Fatalf("published 结果 Data 应含真实 mergeCommit/candidateSha: %s err=%v", res.Data, err)
	}
	mergeSHA := data["mergeCommit"]
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != mergeSHA || autoMergeCount(t, env.repo, env.missionRef) != "1" {
		t.Fatalf("应只产生一次真实 merge 且 mission HEAD=mergeSHA: head=%s merges=%s want=%s", got, autoMergeCount(t, env.repo, env.missionRef), mergeSHA)
	}
	p := e.Projection()
	pkg := pkgFromProj(p, runID, "WP-1")
	st := p.Runs[runID]
	if pkg.Status != PkgPublished || pkg.MergeCommit != mergeSHA || pkg.AutoBlockedReason != "" || st.NeedsHuman || st.Reason != "" {
		t.Fatalf("对账补记后应 published 且无 needs-human: pkg=%+v run=%+v", pkg, st)
	}
	if pc, ok := manualReadPending(t, env.repo, runID, "WP-1"); !ok || !pc.Published || pc.MergeCommit != mergeSHA {
		t.Fatalf("待验收文件应同步 Published+MergeCommit: %+v ok=%v", pc, ok)
	}
	if n := manualPublishedEventCount(t, e, runID, "WP-1", mergeSHA, MergeModeManual); n != 1 {
		t.Fatalf("人工 published 事件应恰一条: %d", n)
	}
	if n := manualPublishedEventCount(t, e, runID, "WP-1", mergeSHA, MergeModeAuto); n != 0 {
		t.Fatalf("人工对账不得写 mode=auto 事件: %d", n)
	}
	if _, ok := manualFeedHas(e, runID, "工作包 WP-1 已由人工确认发布合并到 mission：mergeCommit "+mergeSHA); !ok {
		t.Fatal("对账补状态应补写真实人工合并 feed")
	}
	autoAssertWriterScopeReleased(t, e, runID, "WP-1")
	// 同 actionID 重提必须命中 ledger Duplicate/幂等结果，不触发第二次 merge。
	res2, err2 := manualMergeCmd(e, "manual-merge-budget-expired", runID, "WP-1", cand, digest, nil)
	if err2 != nil || !res2.Accepted || res2.Status != PkgPublished {
		t.Fatalf("同 actionID 重提应幂等返回 published: res=%+v err=%v", res2, err2)
	}
	if got := autoMergeCount(t, env.repo, env.missionRef); got != "1" {
		t.Fatalf("重提不得第二次 merge: count=%s", got)
	}
}

// TestManualMergeBudgetWordingCondition 覆盖审核 M-1：兜底“独立对账未能证明”文案只在主预算耗尽且
// 确实执行了第 9 步独立对账（MergeSHA 非空或 mergeErr 非 nil）、dec 无冲突证据时追加；
// 未尝试对账的 mergeHeadExists guard needs-human 不追加，真实冲突（Conflicts 或 Raw.Status=conflict）不追加。
func TestManualMergeBudgetWordingCondition(t *testing.T) {
	cases := []struct {
		name               string
		budgetExpired      bool
		reconcileAttempted bool
		dec                PublicationDecision
		want               bool
	}{
		{name: "not expired", budgetExpired: false, reconcileAttempted: true, dec: PublicationDecision{NeedsHuman: true}, want: false},
		{name: "guard not reconciled", budgetExpired: true, reconcileAttempted: false, dec: PublicationDecision{NeedsHuman: true, Status: PublishNeedsHuman}, want: false},
		{name: "reconciled non-conflict failed", budgetExpired: true, reconcileAttempted: true, dec: PublicationDecision{NeedsHuman: true, Status: PublishNeedsHuman, Raw: &worktree.PublicationResult{Status: "failed"}}, want: true},
		{name: "reconciled nil raw", budgetExpired: true, reconcileAttempted: true, dec: PublicationDecision{NeedsHuman: true, Status: PublishNeedsHuman}, want: true},
		{name: "conflicts list", budgetExpired: true, reconcileAttempted: true, dec: PublicationDecision{Conflicts: []string{"src/a.txt"}}, want: false},
		{name: "raw conflict", budgetExpired: true, reconcileAttempted: true, dec: PublicationDecision{Raw: &worktree.PublicationResult{Status: "conflict"}}, want: false},
	}
	for _, c := range cases {
		if got := manualMergeShouldAppendBudgetWording(c.budgetExpired, c.reconcileAttempted, c.dec); got != c.want {
			t.Fatalf("%s: got=%v want=%v", c.name, got, c.want)
		}
	}
}

// TestManualMergeNonConflictFailureDoesNotClaimConflictScene 覆盖 Round98 O-3 的文案误报：
// mission 工作树脏导致 worktree.Merge 在 ensureCleanAndAt 拒绝（无冲突文件、无 merge commit），
// 旧实现却写“合并未完成，保留原修改与冲突现场”，UI 误报冲突现场。非冲突失败应写“保留现场待对账”，
// 且只读不带冲突措辞；真实冲突（既有 test 覆盖）保持原冲突文案。
func TestManualMergeNonConflictFailureDoesNotClaimConflictScene(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-dirty-mission", nil)
	runner := autoWriterRunner(
		func(spec StepSpec) string { return "src/a.txt" },
		func(spec StepSpec) string { return "candidate edit for dirty mission\n" },
	)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	cand := manualGatedPassPending(t, env, e, "WP-1", specs, "manual-dirty-mission")
	digest := pkgFromProj(e.Projection(), runID, "WP-1").PendingDigest

	// mission 工作树出现未提交改动：Merge 在 ensureCleanAndAt 拒绝，无冲突文件/无 merge commit。
	const dirty = "uncommitted mission edit\n"
	autoWrite(t, env.missionDir, "src/a.txt", dirty)
	missionBefore := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
	res, err := manualMergeCmd(e, "manual-merge-dirty-mission", runID, "WP-1", cand, digest, nil)
	if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != PkgNeedsHuman {
		t.Fatalf("mission 工作树不干净应 needs-human 且不缓存失败: res=%+v err=%v", res, err)
	}
	pkg := pkgFromProj(e.Projection(), runID, "WP-1")
	if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || !strings.Contains(pkg.Reason, "合并未完成") {
		t.Fatalf("非冲突失败应 needs-human 并保留真实原因: %+v", pkg)
	}
	if !strings.Contains(pkg.Reason, "保留现场待对账") || strings.Contains(pkg.Reason, "冲突") {
		t.Fatalf("非冲突失败不得误报冲突现场（应保留现场待对账）: %q", pkg.Reason)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != missionBefore || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("失败不得移动 mission/产生 merge: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	if b, rerr := os.ReadFile(filepath.Join(env.missionDir, "src", "a.txt")); rerr != nil || string(b) != dirty {
		t.Fatalf("mission 未提交现场应保留: %q err=%v", string(b), rerr)
	}
}
