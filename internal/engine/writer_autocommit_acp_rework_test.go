package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// claudeACPReworkRunner 模拟 Claude restricted 写者：真实改 owns 文件但不写 git（无 shell/Git），
// 且不发射写工具事件（StepResult.WriteState=WriteUnknown）。Reviewer 仍走真实 outbox/review.json。
func claudeACPReworkRunner(release <-chan struct{}, writeFn func(call int, spec StepSpec) error, reviewFn func(call int, spec StepSpec) p7cReviewOutput) *scriptedRunner {
	r := &scriptedRunner{}
	var mu sync.Mutex
	analystCalls, writerCalls, reviewCalls := 0, 0, 0
	r.fn = func(_ int, spec StepSpec, _ func(StepEvent)) (StepResult, error) {
		sid := spec.BackendSessionID
		if sid == "" {
			sid = "backend-" + string(spec.MemberID)
		}
		switch {
		case spec.WorkPackageID == "" && spec.ReadOnly:
			mu.Lock()
			analystCalls++
			call := analystCalls
			mu.Unlock()
			if call == 1 {
				<-release
			}
			plan := p7PlanJSON(p7PkgSpec{ID: "WP-1", Goal: "Claude restricted rework", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}})
			if err := p7cWriteAnalystArtifacts(spec, p7AnalystWrite{Spec: p7SpecAC1, Plan: plan}); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			return StepResult{SessionID: sid, Final: "analyst artifacts written", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		case spec.Kind == StepKindReview:
			mu.Lock()
			reviewCalls++
			call := reviewCalls
			mu.Unlock()
			out := reviewFn(call, spec)
			if err := p7cWriteReviewOutbox(spec, out.OutboxJSON); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			return StepResult{SessionID: sid, Final: out.Final, ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		case spec.WorkPackageID != "" && !spec.ReadOnly:
			mu.Lock()
			writerCalls++
			call := writerCalls
			mu.Unlock()
			if err := writeFn(call, spec); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			// 模拟无写工具事件的 Claude：实际文件改动已落盘，但 WriteState 仍为 unknown，等待 Engine 代提交。
			return StepResult{SessionID: sid, Final: "claude writer output", ExitCode: 0, Delivered: true, WriteState: WriteUnknown}, nil
		default:
			return StepResult{Err: fmt.Errorf("unexpected claude rework step kind=%s pkg=%s readonly=%v", spec.Kind, spec.WorkPackageID, spec.ReadOnly), ExitCode: 1, WriteState: WriteUnknown}, nil
		}
	}
	return r
}

func startClaudeACPReworkFixture(t *testing.T, runID string, writeFn func(call int, spec StepSpec) error, reviewFn func(call int, spec StepSpec) p7cReviewOutput) *p7Fixture {
	t.Helper()
	release := make(chan struct{})
	roles := p7cRoles([]string{"c1"}, []string{"r1"})
	fx := startP7PlanDispatchFixture(t, runID, roles, claudeACPReworkRunner(release, writeFn, reviewFn))
	sess := fx.e.sessions[fx.sid]
	if sess == nil {
		close(release)
		t.Fatalf("fixture session %s missing", fx.sid)
	}
	mb, ok := sess.Bindings["coder.c1"]
	if !ok {
		close(release)
		t.Fatalf("fixture coder.c1 binding missing")
	}
	// 与真实 Engine 的证书门控 Claude restricted 写者同口径：步骤从绑定继承 Driver=acp-claude。
	mb.Driver = acpClaudeDriverID
	sess.Bindings["coder.c1"] = mb
	close(release)
	return fx
}

// claudeACPReworkReview 第 1 轮 blocker fail 触发自动 rework；第 2 轮 pass 验证自动审阅重新派发。
func claudeACPReworkReview(call int, spec StepSpec) p7cReviewOutput {
	files := []string{"src/a.txt"}
	if call == 1 || spec.ReviewRound == 1 {
		failRaw := p7cReviewJSON("fail", "存在 blocker，需打回", p7cBlockingIssue(), p7cMeta(files, []string{"AC-1"}, "go1.27.3"))
		return p7cReviewOutput{OutboxJSON: failRaw}
	}
	passRaw := p7cReviewJSON("pass", "rework 后满足 AC-1", nil, p7cMeta(files, []string{"AC-1"}, "go1.27.3"))
	return p7cReviewOutput{OutboxJSON: passRaw}
}

func claudeACPReworkWriteOwned(call int, spec StepSpec) error {
	rel := spec.Owns[0]
	full := filepath.Join(spec.Cwd, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return os.WriteFile(full, []byte(fmt.Sprintf("claude restricted writer %s round=%d call=%d\n", spec.Kind, spec.Round, call)), 0o644)
}

// TestAutoCommitWriterChangesClaudeRestrictedAutoReworkDispatch 回归审核 I-1：
// Claude restricted 写者的自动 rework 不发射写工具事件（WriteState=unknown）；finishStep 必须先尝试
// Engine 自动提交 owns 改动并据此标 WriteWritten，再判定写证据，才能消费打回轮次并派发新审阅。
func TestAutoCommitWriterChangesClaudeRestrictedAutoReworkDispatch(t *testing.T) {
	const runID = "run-claude-acp-rework"
	fx := startClaudeACPReworkFixture(t, runID, claudeACPReworkWriteOwned, claudeACPReworkReview)
	pkg, rr := p7cWaitPkg(t, fx, "Claude rework -> auto-commit -> new review pass", func(ps PackageState, rr RunState) bool {
		return ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed && ps.ReworkRounds == 1 && ps.CodeVersion == 2 && !rr.NeedsHuman
	})
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("Claude auto rework must not leave needs-human: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	initials := p7cStepsOf(rr, "WP-1", StepKindInitial)
	reworks := p7cStepsOf(rr, "WP-1", StepKindRework)
	if len(initials) != 1 || len(reworks) != 1 {
		t.Fatalf("expected exactly one initial and one rework writer step, got initial=%d rework=%d", len(initials), len(reworks))
	}
	for _, s := range []Step{initials[0], reworks[0]} {
		if s.Driver != acpClaudeDriverID || s.Status != StepDone || s.WriteState != WriteWritten {
			t.Fatalf("writer step must be Claude restricted, done, auto-commit-proven written: %+v", s.StepSpec)
		}
		if !strings.Contains(s.Reason, "Claude restricted 写者实际改动已由 Engine 自动提交") {
			t.Fatalf("writer step must carry Claude auto-commit audit reason: %q", s.Reason)
		}
	}
	reviews := p7cStepsOf(rr, "WP-1", StepKindReview)
	if len(reviews) != 2 {
		t.Fatalf("expected round1 blocker and round2 pass review steps, got %d", len(reviews))
	}
	if reviews[0].Status != StepDone || reviews[1].Status != StepDone || reviews[1].ReviewRound != 2 || reviews[1].ID != "review-WP-1-v2-WP-1-sh1" {
		t.Fatalf("new review round after Claude rework mismatch: %+v / %+v", reviews[0].StepSpec, reviews[1].StepSpec)
	}
	// 两次真实 Engine 自动提交：base <- initial <- rework，均由 Coagents Engine 提交、仅 owns 文件、消息披露 Claude。
	commits := strings.Fields(autoGitOK(t, fx.env.wtPath, "rev-list", "HEAD"))
	if len(commits) != 3 || commits[2] != fx.env.base || commits[0] == commits[1] {
		t.Fatalf("expected base + initial + rework auto commits: %v (base=%s)", commits, fx.env.base)
	}
	for i := 0; i < 2; i++ {
		c := commits[i]
		meta := autoGitOK(t, fx.env.wtPath, "log", "-1", "--format=%an|%s", c)
		if !strings.HasPrefix(meta, "Coagents Engine|WP-1: delivered changes (auto-committed by coagents engine; Claude restricted writer has no shell/Git") {
			t.Fatalf("commit %s must be Engine-authored with Claude auto-commit message: %q", c, meta)
		}
		names := strings.Fields(autoGitOK(t, fx.env.wtPath, "show", "--name-only", "--format=", c))
		if len(names) != 1 || names[0] != "src/a.txt" {
			t.Fatalf("auto commit %s must contain only owns src/a.txt, got %v", c, names)
		}
	}
	body, err := os.ReadFile(filepath.Join(fx.env.wtPath, "src", "a.txt"))
	if err != nil || !strings.Contains(string(body), "claude restricted writer rework") {
		t.Fatalf("worktree must contain rework auto-committed content: %q err=%v", string(body), err)
	}
	if clean := autoGitOK(t, fx.env.wtPath, "status", "--porcelain"); clean != "" {
		t.Fatalf("coder worktree must be clean after Engine auto commits: %s", clean)
	}
	if got := autoGitOK(t, fx.env.repo, "rev-parse", fx.env.missionRef); got != fx.env.base {
		t.Fatalf("manual work merge must not move mission before acceptance: %s != %s", got, fx.env.base)
	}
	if pkg.ApprovedSHA != commits[0] || pkg.ReviewCandidateSHA != commits[0] || pkg.PendingCandidateSHA != commits[0] {
		t.Fatalf("pending candidate must bind the rework auto-commit HEAD %s: %+v", commits[0], pkg)
	}
}

// TestAutoCommitWriterChangesClaudeReworkNoOwnedChangeStillNeedsHuman 守门：Claude rework 仍为 unknown
// 且没有 owns 改动时，Engine 无改动可提交/无写证据，不得伪造 WriteWritten 或消耗打回轮次。
func TestAutoCommitWriterChangesClaudeReworkNoOwnedChangeStillNeedsHuman(t *testing.T) {
	const runID = "run-claude-acp-rework-nochange"
	writeFn := func(call int, spec StepSpec) error {
		if call == 1 {
			return claudeACPReworkWriteOwned(call, spec)
		}
		return nil // rework 返回但没有任何 owns 改动，WriteState 仍 unknown
	}
	fx := startClaudeACPReworkFixture(t, runID, writeFn, claudeACPReworkReview)
	pkg, rr := p7cWaitNeedsHuman(t, fx, "Claude rework without owned change still needs-human")
	reworks := p7cStepsOf(rr, "WP-1", StepKindRework)
	if len(reworks) != 1 {
		t.Fatalf("expected one rework step, got %d", len(reworks))
	}
	rw := reworks[0]
	if rw.Status != StepNeedsHuman || rw.WriteState != WriteUnknown {
		t.Fatalf("no-owns-change rework must stay needs-human/unknown (never forged written): %+v", rw.StepSpec)
	}
	if !strings.Contains(pkg.Reason, "WriteState=unknown") || !strings.Contains(rr.Reason, "WriteState=unknown") {
		t.Fatalf("needs-human must be explained by unproven WriteState=unknown: pkg=%q run=%q", pkg.Reason, rr.Reason)
	}
	if pkg.ReworkRounds != 0 || pkg.CodeVersion != 1 || pkg.ReviewPassed {
		t.Fatalf("unproven rework must not consume round or pass review: %+v", pkg)
	}
	if got := len(p7cStepsOf(rr, "WP-1", StepKindReview)); got != 1 {
		t.Fatalf("unproven rework must not dispatch a new review, got %d review steps", got)
	}
	commits := strings.Fields(autoGitOK(t, fx.env.wtPath, "rev-list", "HEAD"))
	if len(commits) != 2 || commits[1] != fx.env.base {
		t.Fatalf("no owned change means no new auto commit: %v (base=%s)", commits, fx.env.base)
	}
}

// TestAutoCommitWriterChangesClaudeReworkOutOfOwnsRejectedWithoutWritten 守门：Claude rework 的 dirty worktree
// 若包含 owns 外改动，必须由自动提交守卫拒绝并交 needs-human，不能提交或标 WriteWritten。
func TestAutoCommitWriterChangesClaudeReworkOutOfOwnsRejectedWithoutWritten(t *testing.T) {
	const runID = "run-claude-acp-rework-outsider"
	writeFn := func(call int, spec StepSpec) error {
		if call == 1 {
			return claudeACPReworkWriteOwned(call, spec)
		}
		return os.WriteFile(filepath.Join(spec.Cwd, "forbidden.txt"), []byte("outside owns\n"), 0o644)
	}
	fx := startClaudeACPReworkFixture(t, runID, writeFn, claudeACPReworkReview)
	pkg, rr := p7cWaitNeedsHuman(t, fx, "Claude rework outside owns rejected")
	reworks := p7cStepsOf(rr, "WP-1", StepKindRework)
	if len(reworks) != 1 {
		t.Fatalf("expected one rework step, got %d", len(reworks))
	}
	rw := reworks[0]
	waitCond(t, 10*time.Second, "rework step needs-human after auto-commit rejection", func() bool {
		s := stepByID(fx.e.Projection(), runID, rw.ID)
		return s.Status == StepNeedsHuman
	})
	rw = stepByID(fx.e.Projection(), runID, rw.ID)
	if rw.WriteState == WriteWritten || rw.WriteState != WriteUnknown {
		t.Fatalf("out-of-owns rework must not be marked written: %q", rw.WriteState)
	}
	if !strings.Contains(rw.Err, "自动提交失败") || !strings.Contains(rw.Err, "forbidden.txt") {
		t.Fatalf("rework must fail via auto-commit guard mentioning forbidden.txt: err=%q", rw.Err)
	}
	if !strings.Contains(pkg.Reason, "forbidden.txt") || pkg.Status != PkgNeedsHuman {
		t.Fatalf("package must be needs-human due to forbidden out-of-owns file: status=%q reason=%q", pkg.Status, pkg.Reason)
	}
	if pkg.ReworkRounds != 0 || pkg.CodeVersion != 1 || pkg.ReviewPassed || len(p7cStepsOf(rr, "WP-1", StepKindReview)) != 1 {
		t.Fatalf("rejected rework must not consume round/dispatch new review: %+v", pkg)
	}
	commits := strings.Fields(autoGitOK(t, fx.env.wtPath, "rev-list", "HEAD"))
	if len(commits) != 2 || commits[1] != fx.env.base {
		t.Fatalf("out-of-owns change must not be auto-committed: %v (base=%s)", commits, fx.env.base)
	}
	if names := strings.Fields(autoGitOK(t, fx.env.wtPath, "show", "--name-only", "--format=", commits[0])); len(names) != 1 || names[0] != "src/a.txt" {
		t.Fatalf("initial auto commit must stay owns-only: %v", names)
	}
}
