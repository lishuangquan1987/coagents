package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestP7ManualMergeCrossMemberDependentWorktreeSync 验证默认人工合并路径（work=manual，M3 默认）：
// WP-1（coder.c1）与 WP-2（coder.c2，depends WP-1）均为 AutoReview；WP-1 审阅通过后停在
// PkgPassed/pending，WP-2 保持 queued。用户公开 package.merge 确认合并 WP-1 后，依赖门才放行 WP-2；
// Round80 的成员 worktree 快进同步必须在 WP-2 启动前执行，使其在 coder.c2 独立 worktree 看到 WP-1 merge；
// WP-2 审阅通过后再次人工 package.merge 真实发布，mission 同时含两份 owns 文件。全程不 auto merge。
func TestP7ManualMergeCrossMemberDependentWorktreeSync(t *testing.T) {
	const runID = "run-p7-manual-cross-member-sync"
	roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	plan := p7PlanJSONReviewAll(true,
		p7PkgSpec{ID: "WP-1", Goal: "实现 A 模块", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		p7PkgSpec{ID: "WP-2", Goal: "实现依赖 A 的 B 模块", Owns: []string{"src/b.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}, Assignee: "coder.c2"},
	)
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, map[string]p7TestReviewCfg{
		"WP-1": {Files: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
		"WP-2": {Files: []string{"src/b.txt"}, ACs: []string{"AC-2"}},
	})
	baseFn := runner.fn
	var wp2InitialCalls atomic.Int32
	var upstreamSeen atomic.Bool
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.WorkPackageID == "WP-2" && !spec.ReadOnly && spec.Kind == StepKindInitial {
			wp2InitialCalls.Add(1)
			body, err := os.ReadFile(filepath.Join(spec.Worktree, "src", "a.txt"))
			if err != nil {
				return StepResult{
					Err:      fmt.Errorf("manual package.merge 放行后 WP-2 启动仍看不到 WP-1 已合并的 src/a.txt（worktree=%s）: %w", spec.Worktree, err),
					ExitCode: 1, WriteState: WriteUnknown,
				}, nil
			}
			if got := strings.TrimSpace(string(body)); got != "package WP-1" {
				return StepResult{Err: fmt.Errorf("WP-2 看到的上游 src/a.txt 内容不符: %q", got), ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			upstreamSeen.Store(true)
		}
		return baseFn(call, spec, emit)
	}

	// startP7PlanDispatchFixture 以 work=manual 启动，AutoReview=true 由 P7 自动 plan 派发设置。
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	waitWP2Initial := func() *Step {
		for _, sid := range p7Run(fx.e, runID).StepOrder {
			s := p7Run(fx.e, runID).Steps[sid]
			if s != nil && s.WorkPackageID == "WP-2" && s.Kind == StepKindInitial {
				return s
			}
		}
		return nil
	}
	deadline := time.Now().Add(120 * time.Second)
	for {
		rr := p7Run(fx.e, runID)
		p1 := rr.Packages["WP-1"]
		if p1 != nil && p1.Status == PkgPassed && p1.ReviewPassed && p1.PendingDigest != "" && p1.PendingCandidateSHA != "" {
			break
		}
		if rr.NeedsHuman {
			t.Fatalf("WP-1 manual gated pass must not needs-human before user merge: reason=%q p1=%+v", rr.Reason, p1)
		}
		if time.Now().After(deadline) {
			t.Fatalf("WP-1 did not reach manual pending: needsHuman=%v reason=%q p1=%+v", rr.NeedsHuman, rr.Reason, p1)
		}
		time.Sleep(100 * time.Millisecond)
	}
	rr := p7Run(fx.e, runID)
	p1 := rr.Packages["WP-1"]
	if wp2Step := waitWP2Initial(); wp2Step == nil || wp2Step.Status != StepQueued {
		t.Fatalf("WP-2 initial must stay queued before WP-1 manual merge: %+v", wp2Step)
	}
	if got := wp2InitialCalls.Load(); got != 0 {
		t.Fatalf("WP-2 must not launch before user confirmed WP-1 merge: calls=%d", got)
	}
	mergeCmd := func(cmdID, pkgID, cand, digest string) CommandResult {
		t.Helper()
		res, err := fx.e.Submit(Command{
			ID: cmdID, RunID: runID, Kind: CmdPackageMerge,
			Payload: mustJSON(PackageMergePayload{
				PackageID: pkgID, CandidateSHA: cand, ExpectedDigest: digest, Confirmed: true,
				Actor: "local-user", Reason: "Round81 人工确认合并已登记的精确候选（依赖链测试）",
			}),
		})
		if err != nil || !res.Accepted {
			t.Fatalf("package.merge %s must be accepted: res=%+v err=%v", pkgID, res, err)
		}
		return res
	}
	res1 := mergeCmd("manual-merge-wp1", "WP-1", p1.PendingCandidateSHA, p1.PendingDigest)
	if res1.Status != PkgPublished {
		t.Fatalf("WP-1 manual merge must publish: %+v", res1)
	}
	// 用户合并 WP-1 后，WP-2 才由依赖门放行；其 initial 必须先快进到 WP-1 merge。
	deadline = time.Now().Add(120 * time.Second)
	for {
		rr = p7Run(fx.e, runID)
		p2 := rr.Packages["WP-2"]
		if p2 != nil && p2.Status == PkgPassed && p2.ReviewPassed && p2.PendingDigest != "" && p2.PendingCandidateSHA != "" {
			break
		}
		if rr.NeedsHuman {
			t.Fatalf("WP-2 after WP-1 manual merge must reach manual pending, not needs-human: reason=%q p2=%+v", rr.Reason, p2)
		}
		if time.Now().After(deadline) {
			t.Fatalf("WP-2 did not reach manual pending after WP-1 merge: needsHuman=%v reason=%q p2=%+v", rr.NeedsHuman, rr.Reason, p2)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := wp2InitialCalls.Load(); got != 1 {
		t.Fatalf("WP-2 initial Runner calls=%d, want 1", got)
	}
	if !upstreamSeen.Load() {
		t.Fatal("WP-2 writer never observed WP-1's manually merged src/a.txt after sync")
	}
	p1After := rr.Packages["WP-1"]
	p2 := rr.Packages["WP-2"]
	if p1After.Status != PkgPublished || p1After.MergeCommit == "" || p2.ReviewPassed != true || p2.PendingCandidateSHA == "" {
		t.Fatalf("manual pending/published state mismatch before second merge: p1=%+v p2=%+v", p1After, p2)
	}
	if _, err := autoGit(fx.env.repo, "merge-base", "--is-ancestor", p1After.MergeCommit, p2.PendingCandidateSHA); err != nil {
		t.Fatalf("WP-2 manual candidate %s must descend from WP-1 merge %s: %v", p2.PendingCandidateSHA, p1After.MergeCommit, err)
	}
	res2 := mergeCmd("manual-merge-wp2", "WP-2", p2.PendingCandidateSHA, p2.PendingDigest)
	if res2.Status != PkgPublished {
		t.Fatalf("WP-2 manual merge must publish: %+v", res2)
	}
	deadline = time.Now().Add(60 * time.Second)
	for {
		rr = p7Run(fx.e, runID)
		p2b := rr.Packages["WP-2"]
		if p2b != nil && p2b.Status == PkgPublished && p2b.MergeCommit != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("WP-2 did not publish after manual merge: p2=%+v", p2b)
		}
		time.Sleep(100 * time.Millisecond)
	}
	missionRef := "refs/heads/coagents/" + runID + "/mission"
	for file, want := range map[string]string{"src/a.txt": "package WP-1", "src/b.txt": "package WP-2"} {
		if got := strings.TrimSpace(autoGitOK(t, fx.env.repo, "show", missionRef+":"+file)); got != want {
			t.Fatalf("mission %s = %q, want %q", file, got, want)
		}
	}
	if _, err := autoGit(fx.env.repo, "merge-base", "--is-ancestor", rr.Packages["WP-1"].MergeCommit, rr.Packages["WP-2"].MergeCommit); err != nil {
		t.Fatalf("WP-2 manual merge %s must descend from WP-1 merge %s: %v", rr.Packages["WP-2"].MergeCommit, rr.Packages["WP-1"].MergeCommit, err)
	}
	// 手工路径不得偷偷自动合并：两次发布都必须来自用户 package.merge 命令。
	if got := autoMergeCount(t, fx.env.repo, missionRef); got != "2" {
		t.Fatalf("manual dependency chain must perform exactly two real merges, got %s", got)
	}
}
