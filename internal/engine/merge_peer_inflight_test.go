package engine

import (
	"strings"
	"testing"
)

// TestMergeClaimDisabledWhilePeerStepInFlight 固化 M-1 的本地判据：同 run 其它工作包仍有
// Running/Cancelling 步骤（review/repair 的 outbox 预留或写者写域尚未闭合）时，merge claim 必须 disabled
// 并给出包含对端包/步骤/等待的原因；对端 queued/done/failed 或非包级步骤不妨碍本包合并。
func TestMergeClaimDisabledWhilePeerStepInFlight(t *testing.T) {
	cand := strings.Repeat("a", 40)
	base := strings.Repeat("b", 40)
	readyPkg := func() *PackageState {
		return &PackageState{
			ID: "WP-1", Status: PkgPassed, ReviewPassed: true,
			PendingCandidateSHA: cand, PendingDigest: "digest-pending", ApprovedSHA: cand,
		}
	}
	runWith := func(step *Step) *RunState {
		st := &RunState{
			ID: "run-m1-claim", SessionID: "sess-m1", Repo: "repo-m1", MissionDir: "mission-m1",
			MissionRef: "coagents/run-m1-claim/mission", BaseOID: base,
			Packages: map[string]*PackageState{
				"WP-1": readyPkg(),
				"WP-2": {ID: "WP-2", Status: PkgReviewing, AutoReview: true},
			},
			Steps: map[string]*Step{},
		}
		if step != nil {
			st.Steps[step.ID] = step
			st.StepOrder = []string{step.ID}
		}
		return st
	}
	peerStep := func(id, pkg, kind, status string, readOnly bool) *Step {
		return &Step{
			StepSpec: StepSpec{ID: id, WorkPackageID: pkg, Kind: kind, MemberID: "reviewer.r1", ReadOnly: readOnly},
			Status:   status,
		}
	}

	t.Run("peer_review_running_blocks_with_real_reason", func(t *testing.T) {
		step := peerStep("review-WP-2-v1-WP-2-sh1", "WP-2", StepKindReview, StepRunning, true)
		enabled, why := mergeActionClaim(runWith(step), readyPkg(), GateProgress{})
		if enabled {
			t.Fatal("merge must be disabled while peer review is running")
		}
		for _, want := range []string{"对端工作包 WP-2", step.ID, "仍在飞", "review/running", "等待该步骤结束"} {
			if !strings.Contains(why, want) {
				t.Fatalf("merge disabled reason must contain %q, got %q", want, why)
			}
		}
	})
	t.Run("peer_review_cancelling_blocks", func(t *testing.T) {
		step := peerStep("review-WP-2-v1-WP-2-sh1", "WP-2", StepKindReview, StepCancelling, true)
		if enabled, why := mergeActionClaim(runWith(step), readyPkg(), GateProgress{}); enabled || !strings.Contains(why, "取消中") && !strings.Contains(why, "cancelling") {
			t.Fatalf("merge must stay disabled while peer review is cancelling (reservation not yet settled): enabled=%v why=%q", enabled, why)
		}
	})
	t.Run("peer_writer_running_blocks", func(t *testing.T) {
		step := peerStep("step-pkg-WP-2-3", "WP-2", StepKindInitial, StepRunning, false)
		if enabled, why := mergeActionClaim(runWith(step), readyPkg(), GateProgress{}); enabled || !strings.Contains(why, "WP-2") || !strings.Contains(why, step.ID) {
			t.Fatalf("merge must be disabled while peer writer is running: enabled=%v why=%q", enabled, why)
		}
	})
	for _, status := range []string{StepQueued, StepDone, StepFailed, StepCancelled} {
		t.Run("peer_review_"+status+"_does_not_block", func(t *testing.T) {
			step := peerStep("review-WP-2-v1-WP-2-sh1", "WP-2", StepKindReview, status, true)
			if enabled, why := mergeActionClaim(runWith(step), readyPkg(), GateProgress{}); !enabled {
				t.Fatalf("non-inflight peer review status %s must not block merge: why=%q", status, why)
			}
		})
	}
	t.Run("non_package_step_does_not_block", func(t *testing.T) {
		step := peerStep("continue-analyst", "", StepKindContinue, StepRunning, true)
		if enabled, why := mergeActionClaim(runWith(step), readyPkg(), GateProgress{}); !enabled {
			t.Fatalf("running non-package step must not block merge: why=%q", why)
		}
	})
	t.Run("same_package_running_step_does_not_block_claim", func(t *testing.T) {
		step := peerStep("review-WP-1-v1-WP-1-sh1", "WP-1", StepKindReview, StepRunning, true)
		if enabled, why := mergeActionClaim(runWith(step), readyPkg(), GateProgress{}); !enabled {
			t.Fatalf("peer check must exclude the target package itself: why=%q", why)
		}
	})
	t.Run("no_peer_steps_keeps_existing_enabled_behavior", func(t *testing.T) {
		if enabled, why := mergeActionClaim(runWith(nil), readyPkg(), GateProgress{}); !enabled {
			t.Fatalf("single-package pending with no peer steps must remain mergeable: why=%q", why)
		}
	})
}
