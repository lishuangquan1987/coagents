package engine

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestP7ManualMergeRejectsWhilePeerReviewInFlightAndSucceedsAfter 端到端复现并关闭 M-1：
// WP-1 已 AutoReview pass 并登记 pending，而对端 WP-2 的只读 review 正阻塞在 Running（其 outbox 写域预留
// scope-review-WP-2-v1-WP-2-sh1 尚未闭合）。修复前此时点确认合并 WP-1 会被发布阶段保守判 needs-human；
// 修复后 merge 卡禁用并提示等待、直接 package.merge 以 ErrBadCommand/rejected 零副作用拒绝（不消耗候选/
// 不写 Git/不 needs-human）；放行对端 review 后，同一 WP-1 候选正常真实合并，随后 WP-2 也真实合并。
func TestP7ManualMergeRejectsWhilePeerReviewInFlightAndSucceedsAfter(t *testing.T) {
	const runID = "run-r34-m1-peer-review"
	roles := p7cRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	plan := p7dIndependentPlan()
	wp2ReviewStarted := make(chan struct{})
	releaseWP2Review := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWP2Review) }) }
	defer release()

	review := func(call int, spec StepSpec) p7cReviewOutput {
		if spec.WorkPackageID == "WP-2" {
			startOnce.Do(func() { close(wp2ReviewStarted) })
			<-releaseWP2Review
		}
		return p7dPassReviewFor(call, spec)
	}
	runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, review)
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	p7WaitPackages(t, fx.e, runID, 2)
	select {
	case <-wp2ReviewStarted:
	case <-time.After(90 * time.Second):
		t.Fatal("WP-2 review never reached the blocked fake reviewer")
	}
	waitCond(t, 90*time.Second, "WP-1 pending while WP-2 review is blocked in flight", func() bool {
		rr := p7Run(fx.e, runID)
		p1, p2 := rr.Packages["WP-1"], rr.Packages["WP-2"]
		if p1 == nil || p2 == nil {
			return false
		}
		rev := peerReviewStep(rr, "WP-2")
		return p1.Status == PkgPassed && p1.ReviewPassed && p1.PendingDigest != "" &&
			rev != nil && rev.Status == StepRunning
	})

	rr := p7Run(fx.e, runID)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("fixture must not be needs-human before the early merge attempt: %q", rr.Reason)
	}
	wp2Review := peerReviewStep(rr, "WP-2")
	if wp2Review == nil || wp2Review.Status != StepRunning {
		t.Fatalf("expected WP-2 review step blocked in Running, got %+v", wp2Review)
	}
	wp1 := rr.Packages["WP-1"]
	enabled, why := mergeActionClaim(&rr, wp1, GateProgress{})
	if enabled {
		t.Fatal("merge claim must be disabled while peer review is in flight")
	}
	for _, want := range []string{"对端工作包 WP-2", wp2Review.ID, "仍在飞", "等待该步骤结束"} {
		if !strings.Contains(why, want) {
			t.Fatalf("merge disabled claim reason must contain %q, got %q", want, why)
		}
	}

	cards := fx.e.Projection().Cards
	mc, ok := cardByKind(cards, CardKindMerge)
	if !ok || mc.PackageID != "WP-1" {
		t.Fatalf("expected WP-1 merge card while WP-2 review is blocked, got %+v (ok=%v)", mc, ok)
	}
	ma, ok := p7cAction(mc, CardActionMerge)
	if !ok || ma.Enabled || !ma.Dangerous || !strings.Contains(ma.Reason, "对端工作包 WP-2") ||
		!strings.Contains(ma.Reason, wp2Review.ID) || !strings.Contains(ma.Reason, "等待该步骤结束") {
		t.Fatalf("merge card action must be disabled with peer-wait reason: ok=%v action=%+v", ok, ma)
	}

	cand, digest := wp1.PendingCandidateSHA, wp1.PendingDigest
	if cand == "" || digest == "" || wp1.ApprovedSHA != cand {
		t.Fatalf("fixture WP-1 pending binding missing: %+v", wp1)
	}
	missionBefore := autoGitOK(t, fx.env.repo, "rev-parse", fx.env.missionRef)
	mainBefore := autoGitOK(t, fx.env.repo, "rev-parse", "HEAD")
	res, err := manualMergeCmd(fx.e, "r34-m1-early-merge", runID, "WP-1", cand, digest, nil)
	if err == nil || !errors.Is(err, ErrBadCommand) {
		t.Fatalf("early package.merge must be rejected with ErrBadCommand, got res=%+v err=%v", res, err)
	}
	if res.Accepted || res.Status != "rejected" || !strings.Contains(res.Reason, "对端工作包 WP-2") ||
		!strings.Contains(res.Reason, wp2Review.ID) || !strings.Contains(res.Reason, "等待该步骤结束") {
		t.Fatalf("early package.merge must return rejected with real peer-wait reason: res=%+v err=%v", res, err)
	}
	rrAfter := p7Run(fx.e, runID)
	p1After := rrAfter.Packages["WP-1"]
	if rrAfter.NeedsHuman || rrAfter.Reason != "" {
		t.Fatalf("rejected early merge must NOT turn the run needs-human: reason=%q", rrAfter.Reason)
	}
	if p1After == nil || p1After.Status != PkgPassed || p1After.PendingCandidateSHA != cand ||
		p1After.PendingDigest != digest || p1After.MergeCommit != "" {
		t.Fatalf("rejected early merge must not consume or alter the pending candidate: %+v", p1After)
	}
	if pc, ok := manualReadPending(t, fx.env.repo, runID, "WP-1"); !ok || pc.Published || pc.Invalidated || pc.CandidateSHA != cand {
		t.Fatalf("WP-1 pending file must remain intact/unpublished after rejected early merge: ok=%v pc=%+v", ok, pc)
	}
	if got := autoGitOK(t, fx.env.repo, "rev-parse", fx.env.missionRef); got != missionBefore {
		t.Fatalf("early rejected merge must not move mission: got %s want %s", got, missionBefore)
	}
	if got := autoGitOK(t, fx.env.repo, "rev-parse", "HEAD"); got != mainBefore {
		t.Fatalf("early rejected merge must not move main HEAD: got %s want %s", got, mainBefore)
	}
	if got := autoMergeCount(t, fx.env.repo, fx.env.missionRef); got != "0" {
		t.Fatalf("early rejected merge must not create a merge commit: merges=%s", got)
	}
	if got := manualPublishedEventCount(t, fx.e, runID, "WP-1", cand, MergeModeManual); got != 0 {
		t.Fatalf("early rejected merge must not append published event: count=%d", got)
	}

	// 对端 review 正常完成：两包都 pending；同一 WP-1 候选现在可正常合并，随后 WP-2 也可合并。
	release()
	p7dWaitBothIndependentPending(t, fx.e, runID)
	rrReady := p7Run(fx.e, runID)
	if rrReady.NeedsHuman || rrReady.Reason != "" {
		t.Fatalf("after peer review finishes, run must remain healthy: %q", rrReady.Reason)
	}
	wp1Ready := *rrReady.Packages["WP-1"]
	if enabled, why := mergeActionClaim(&rrReady, &wp1Ready, GateProgress{}); !enabled {
		t.Fatalf("merge claim must be enabled after peer review finishes: %s", why)
	}

	for _, pkgID := range []string{"WP-1", "WP-2"} {
		rrCur := p7Run(fx.e, runID)
		p := rrCur.Packages[pkgID]
		if p == nil || p.Status != PkgPassed || p.PendingCandidateSHA == "" || p.PendingDigest == "" {
			t.Fatalf("package %s must be pending before its real merge: %+v", pkgID, p)
		}
		mres, merr := manualMergeCmd(fx.e, "r34-m1-merge-"+pkgID, runID, pkgID, p.PendingCandidateSHA, p.PendingDigest, nil)
		if merr != nil || !mres.Accepted || mres.Status != PkgPublished {
			t.Fatalf("real package.merge %s after peer review finished failed: res=%+v err=%v", pkgID, mres, merr)
		}
	}
	rrFinal := p7Run(fx.e, runID)
	if rrFinal.NeedsHuman || rrFinal.Finished || rrFinal.Reason != "" {
		t.Fatalf("final run state after both real merges unexpected: needsHuman=%v finished=%v reason=%q", rrFinal.NeedsHuman, rrFinal.Finished, rrFinal.Reason)
	}
	for _, pkgID := range []string{"WP-1", "WP-2"} {
		p := rrFinal.Packages[pkgID]
		if p == nil || p.Status != PkgPublished || p.MergeCommit == "" {
			t.Fatalf("package %s must be published after retry: %+v", pkgID, p)
		}
		if pc, ok := manualReadPending(t, fx.env.repo, runID, pkgID); !ok || !pc.Published || pc.MergeCommit != p.MergeCommit {
			t.Fatalf("package %s pending must be Published with mergeCommit: ok=%v pc=%+v", pkgID, ok, pc)
		}
	}
	if got := autoMergeCount(t, fx.env.repo, fx.env.missionRef); got != "2" {
		t.Fatalf("both packages must create real merge commits after peer review finishes, got %s", got)
	}
}

func peerReviewStep(rr RunState, pkgID string) *Step {
	for _, id := range rr.StepOrder {
		s := rr.Steps[id]
		if s != nil && s.WorkPackageID == pkgID && s.Kind == StepKindReview {
			return s
		}
	}
	return nil
}
