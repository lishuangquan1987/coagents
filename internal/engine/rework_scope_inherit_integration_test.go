package engine

import (
	"strings"
	"testing"

	"coagents/internal/agent"
)

// TestP7AutoReviewManualReworkThenAutoReworkInheritsManualScope 覆盖真实 E2E12 的完整 Engine 级链路：
// v1 pass（AutoReview）→ 真实 manual.rework → 同成员 manual resume 新 commit → 自动 v2 review fail（blocker）
// → Engine 自动派发 StepKindRework → 该 rework 必须继承 manual resume 的活跃写域预留并真实完成（scripted runner
// 做真实新 commit）→ v3 review pass → PkgPassed/ReworkRounds=1/CodeVersion=3，全程不得 needs-human。
//
// 关键回归点：manual 交接释放初始写者预留后，manual resume 使用自己的新 IntentID；旧实现里自动 rework
// 只回看 StepKindInitial，于是新建重叠 IntentID，在真实 DSH scope gate 上被 manual resume 的未释放预留拒绝。
// 本测试同时断言 rework.ScopeIntentID == manualResume.ScopeIntentID 并用真实 ScopeManager.Admit 验证写/outbox。
func TestP7AutoReviewManualReworkThenAutoReworkInheritsManualScope(t *testing.T) {
	const runID = "run-r33-manual-auto-rework"
	files := []string{"src/a.txt"}
	acs := []string{"AC-1"}
	failRaw := p7cReviewJSON("fail", "人工续改引入 AC-1 回归", p7cBlockingIssue(), p7cMeta(files, acs, "go1.27.3"))
	passRaw := p7cReviewJSON("pass", "满足 AC-1", nil, p7cMeta(files, acs, "go1.27.3"))
	roles := p7cRoles([]string{"c1"}, []string{"r1"})
	plan := p7PlanJSON(p7PkgSpec{ID: "WP-1", Goal: "人工续改后失败再自动打回", Owns: files, ACs: acs})
	runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
		return p7AnalystWrite{Spec: p7SpecAC1, Plan: plan}
	}, func(call int, _ StepSpec) p7cReviewOutput {
		switch call {
		case 1:
			return p7cReviewOutput{OutboxJSON: passRaw}
		case 2:
			return p7cReviewOutput{OutboxJSON: failRaw}
		default:
			return p7cReviewOutput{OutboxJSON: passRaw}
		}
	})
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)

	// 1) 首轮真实 AutoReview pass：登记待验收候选，ReworkRounds 仍为 0。
	firstPkg, firstRun := p7cWaitPkg(t, fx, "v1 auto review pass", func(ps PackageState, rr RunState) bool {
		return ps.Status == PkgPassed && ps.PendingCandidateSHA != "" && ps.PendingDigest != "" && ps.ReviewPassed &&
			ps.ReworkRounds == 0 && ps.CodeVersion == 1 && !rr.NeedsHuman &&
			len(p7cStepsOf(rr, "WP-1", StepKindReview)) == 1
	})
	firstCand := firstPkg.PendingCandidateSHA
	initials := p7cStepsOf(firstRun, "WP-1", StepKindInitial)
	if len(initials) != 1 {
		t.Fatalf("expected one initial writer step, got %d", len(initials))
	}
	initialIntent := scopeIntentID(&initials[0])

	// 2) 真实 manual.rework 命令（六键 payload）。首轮无在飞步骤，应直接派发同成员同会话 resume。
	res, err := manualReworkCmd(fx.e, "r33-manual-rework", runID, "WP-1", firstCand, "用户要求续改并在 report 如实记录", nil)
	if err != nil || !res.Accepted {
		t.Fatalf("manual.rework must be accepted: res=%+v err=%v", res, err)
	}

	// 3) manual resume 提交 → 自动 v2 review 以合法 blocker fail → 自动 rework 提交 → 自动 v3 review pass。
	finalPkg, finalRun := p7cWaitPkg(t, fx, "manual resume -> v2 fail -> auto rework -> v3 pass", func(ps PackageState, rr RunState) bool {
		return ps.Status == PkgPassed && ps.PendingCandidateSHA != "" && ps.PendingCandidateSHA != firstCand &&
			ps.PendingDigest != "" && ps.ReviewPassed && ps.ReworkRounds == 1 && ps.CodeVersion == 3 && !rr.NeedsHuman &&
			len(p7cStepsOf(rr, "WP-1", StepKindReview)) == 3 && len(p7cStepsOf(rr, "WP-1", StepKindRework)) == 1
	})
	if finalRun.NeedsHuman || finalRun.Reason != "" {
		t.Fatalf("manual+auto rework success must not leave needs-human: needsHuman=%v reason=%q", finalRun.NeedsHuman, finalRun.Reason)
	}

	resumes := p7cStepsOf(finalRun, "WP-1", StepKindResume)
	if len(resumes) != 1 {
		t.Fatalf("expected exactly one manual resume step, got %d", len(resumes))
	}
	resume := resumes[0]
	if resume.Status != StepDone || resume.WriteState != WriteWritten || resume.Round != 0 || resume.ReworkAttempt != 0 {
		t.Fatalf("manual resume must complete as written without consuming auto round: %+v", resume.StepSpec)
	}
	resumeIntent := scopeIntentID(&resume)
	if resumeIntent == "" || resumeIntent == initialIntent {
		t.Fatalf("manual resume must create its own active scope after handover released initial %q: got %q", initialIntent, resumeIntent)
	}
	tsInitial, ok, terr := fx.e.scopes.Tombstone(initialIntent)
	if terr != nil || !ok || !allTombstoneKeysReleased(tsInitial) {
		t.Fatalf("initial writer scope should have been released by manual handover: ok=%v err=%v ts=%+v", ok, terr, tsInitial)
	}

	reworks := p7cStepsOf(finalRun, "WP-1", StepKindRework)
	if len(reworks) != 1 {
		t.Fatalf("expected one automatic rework step, got %d", len(reworks))
	}
	rw := reworks[0]
	if rw.ReworkAttempt != 1 || rw.Round != 1 || rw.Status != StepDone || rw.WriteState != WriteWritten {
		t.Fatalf("auto rework round/status mismatch: %+v", rw.StepSpec)
	}
	if rw.ScopeIntentID != resumeIntent {
		t.Fatalf("auto rework must inherit manual-resume active scope %q, got %q", resumeIntent, rw.ScopeIntentID)
	}
	tsRework, ok, err := fx.e.scopes.Tombstone(rw.ScopeIntentID)
	if err != nil || !ok || tsRework.Phase == ScopePhaseSettled || tsRework.Phase == ScopePhaseAbandoned || tsRework.Phase == ScopePhaseCancelling {
		t.Fatalf("inherited auto rework scope tombstone must stay active: ok=%v err=%v ts=%+v", ok, err, tsRework)
	}
	admitKeys := []agent.DomainKey{{Kind: "path", Identity: canonicalRepoIdentity(&finalRun), Resource: "src/a.txt"}}
	admitKeys = append(admitKeys, outboxDomainKeys(&finalRun, &rw)...)
	dec := fx.e.scopes.Admit(ScopeRequest{
		IntentID: rw.ScopeIntentID, ScopeRevision: tsRework.Revision, Member: string(rw.MemberID), RunID: finalRun.ID,
		Kind: "tool", ToolName: "write", Plan: rw.ActionPlan, Frozen: ScopePermission{Sandbox: "workspace-write"},
		Write: agent.DomainSet{Complete: true, Keys: admitKeys},
	})
	if !dec.Allowed {
		t.Fatalf("auto rework writes/outbox under inherited manual-resume scope must be admitted: %+v", dec)
	}

	reviews := p7cStepsOf(finalRun, "WP-1", StepKindReview)
	if len(reviews) != 3 {
		t.Fatalf("expected three auto review rounds (pass/fail/pass), got %d", len(reviews))
	}
	if reviews[1].ReviewRound != 2 || reviews[1].Status != StepDone || reviews[1].MemberID != "reviewer.r1" {
		t.Fatalf("v2 blocker review step mismatch: %+v", reviews[1].StepSpec)
	}
	if reviews[2].ReviewRound != 3 || reviews[2].Status != StepDone || reviews[2].ID == reviews[1].ID {
		t.Fatalf("v3 post-rework pass review step mismatch: %+v", reviews[2].StepSpec)
	}
	if finalPkg.LastIssues != nil || finalPkg.PendingRework != nil || finalPkg.RetryableRework {
		t.Fatalf("final passed package must clear blocker/rework state: %+v", finalPkg)
	}
	if !finalPkg.AutoReview || finalPkg.PendingCandidateSHA == firstCand {
		t.Fatalf("final candidate binding must reflect the v3 rework HEAD: %+v", finalPkg)
	}
	// 新 HEAD 链必须是 base → initial → manual resume → auto rework 三个真实提交。
	commits := strings.Fields(autoGitOK(t, fx.env.wtPath, "rev-list", "HEAD"))
	if len(commits) != 4 || commits[3] != fx.env.base || commits[2] != firstCand || commits[0] == commits[1] || commits[1] == commits[2] {
		t.Fatalf("expected base + initial + manual-resume + auto-rework commits, got %v (base=%s firstCand=%s)", commits, fx.env.base, firstCand)
	}
	if finalPkg.PendingCandidateSHA != commits[0] || finalPkg.ApprovedSHA != commits[0] {
		t.Fatalf("final pending/approved SHA must bind auto-rework HEAD %s: %+v", commits[0], finalPkg)
	}
	// 真实 failed review feed 必须记录 v2 blocker fail 与随后自动 rework；不得把人工续改直接假通过。
	feeds := p7FeedWithPrefix(t, fx.e, runID, "")
	var sawFail, sawRework bool
	for _, m := range feeds {
		if strings.Contains(m.Body, "审查未通过") && strings.Contains(m.Body, "blocker") {
			sawFail = true
		}
		if strings.Contains(m.Body, "已派第 1 轮打回") && strings.Contains(m.Body, rw.ID) {
			sawRework = true
		}
	}
	if !sawFail || !sawRework {
		t.Fatalf("feed must record v2 blocker fail and automatic round-1 rework dispatch: fail=%v rework=%v", sawFail, sawRework)
	}
}
