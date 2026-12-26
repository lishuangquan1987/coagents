package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/worktree"
)

// p7TestEnv 是 P7 plan 派发测试的仓库环境：main 仓库 + 初始 base + 一个独立的 init/analyst detached worktree，
// 不预建任何成员 worktree/branch（由 P7d 自动派发路径按最终 assignee 创建）。wtPath 仍为 coder.c1 的成员
// worktree 期望路径（= <repo>/.coagents/worktrees/<runID>/coder.c1），便于 P7c 等既有断言沿用。
type p7TestEnv struct {
	repo       string
	base       string
	runID      string
	missionRef string
	wtPath     string
	initDir    string
}

func newP7PlanTestEnv(t *testing.T, runID string) *p7TestEnv {
	t.Helper()
	repo := t.TempDir()
	autoGitOK(t, repo, "init", "-b", "main")
	autoWrite(t, repo, "README.md", "base\n")
	autoGitOK(t, repo, "add", ".")
	autoGitOK(t, repo, "commit", "-m", "base commit")
	base := autoGitOK(t, repo, "rev-parse", "HEAD")
	initDir := filepath.Join(t.TempDir(), "p7-init-worktree")
	if err := os.MkdirAll(filepath.Dir(initDir), 0o755); err != nil {
		t.Fatal(err)
	}
	autoGitOK(t, repo, "worktree", "add", "--detach", initDir, base)
	wtPath := filepath.Join(repo, ".coagents", "worktrees", runID, "coder.c1")
	return &p7TestEnv{
		repo: repo, base: base, runID: runID,
		missionRef: "refs/heads/coagents/" + runID + "/mission",
		wtPath:     wtPath, initDir: initDir,
	}
}

func p7MemberWorktreePath(env *p7TestEnv, member string) string {
	return filepath.Join(env.repo, ".coagents", "worktrees", env.runID, member)
}

func p7dIndependentPlan() string {
	return p7PlanJSON(
		p7PkgSpec{ID: "WP-1", Goal: "独立 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
		p7PkgSpec{ID: "WP-2", Goal: "独立 B", Owns: []string{"src/b.txt"}, ACs: []string{"AC-2"}},
	)
}

// p7dPassReviewFor 为 P7d 独立包测试的 fake reviewer 生成按包/分片真实匹配的 pass + reviewMeta。
func p7dPassReviewFor(_ int, spec StepSpec) p7cReviewOutput {
	files, acs := []string{"src/a.txt"}, []string{"AC-1"}
	switch spec.WorkPackageID {
	case "WP-2":
		files, acs = []string{"src/b.txt"}, []string{"AC-2"}
	case "WP-3":
		files, acs = []string{"src/c.txt"}, []string{"AC-1"}
	}
	return p7cReviewOutput{OutboxJSON: p7cReviewJSON("pass", "P7d pass "+spec.ShardID, nil, p7cMeta(files, acs, "go1.27.3"))}
}

func p7dWorktreeListPaths(t *testing.T, repo string) []string {
	t.Helper()
	out := autoGitOK(t, repo, "worktree", "list", "--porcelain")
	var paths []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "worktree ") {
			paths = append(paths, filepath.Clean(filepath.FromSlash(strings.TrimPrefix(line, "worktree "))))
		}
	}
	return paths
}

func p7dCountWorktree(t *testing.T, repo, path string) int {
	t.Helper()
	n := 0
	for _, got := range p7dWorktreeListPaths(t, repo) {
		if sameDirPath(got, path) {
			n++
		}
	}
	return n
}

func p7dWaitBothIndependentPending(t *testing.T, e *Engine, runID string) RunState {
	t.Helper()
	waitCond(t, 90*time.Second, "both independent member packages auto-review pass pending", func() bool {
		rr := p7Run(e, runID)
		p1, p2 := rr.Packages["WP-1"], rr.Packages["WP-2"]
		return p1 != nil && p2 != nil && p1.Status == PkgPassed && p2.Status == PkgPassed &&
			p1.ReviewPassed && p2.ReviewPassed && p1.PendingDigest != "" && p2.PendingDigest != ""
	})
	return p7Run(e, runID)
}

// TestP7PlanDispatchCreatesPerMemberWorktreesAndLeavesMainUntouched 覆盖 P7d 核心隔离：
// 每个最终被分配的非只读 coder 成员恰创建一个 member worktree/branch（未分配 coder.c3 不建）；两独立包
// （不同成员、无 depends）都真实派发/提交/通过自动审阅 pending，各自 commit 只落自己的 member 分支，
// repo main HEAD 与主工作树文件/状态完全不变；pkg.Worktree、写者步骤 Cwd/Worktree、自动 review step 均绑定
// 各自候选成员 worktree；同成员/未分配成员/分支唯一性都如实断言。
func TestP7PlanDispatchCreatesPerMemberWorktreesAndLeavesMainUntouched(t *testing.T) {
	const runID = "run-p7d-members"
	roles := p7cRoles([]string{"c1", "c2", "c3"}, []string{"r1", "r2"})
	plan := p7dIndependentPlan()
	runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, p7dPassReviewFor)
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	beforeHead := autoGitOK(t, fx.env.repo, "rev-parse", "HEAD")
	if beforeHead != fx.env.base {
		t.Fatalf("precondition: main HEAD should start at base %s, got %s", fx.env.base, beforeHead)
	}
	p7WaitPackages(t, fx.e, runID, 2)
	_, _ = p7cWaitPkg(t, fx, "WP-1 auto-review pending", func(ps PackageState, rr RunState) bool {
		return ps.Status == PkgPassed && ps.ReviewPassed && ps.PendingDigest != ""
	})
	rr := p7dWaitBothIndependentPending(t, fx.e, runID)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("P7d independent different-member packages must dispatch/pass without needs-human: %q", rr.Reason)
	}
	p1, p2 := rr.Packages["WP-1"], rr.Packages["WP-2"]
	wt1 := p7MemberWorktreePath(fx.env, "coder.c1")
	wt2 := p7MemberWorktreePath(fx.env, "coder.c2")
	wt3 := p7MemberWorktreePath(fx.env, "coder.c3")
	if wt1 != fx.env.wtPath {
		t.Fatalf("test setup: env.wtPath should equal coder.c1 member path: %q vs %q", fx.env.wtPath, wt1)
	}
	if p1.Worktree != wt1 || p2.Worktree != wt2 {
		t.Fatalf("packages must bind their final-assignee member worktrees: WP-1=%q(want %q) WP-2=%q(want %q)", p1.Worktree, wt1, p2.Worktree, wt2)
	}
	branch1 := "coagents/" + runID + "/coder.c1"
	branch2 := "coagents/" + runID + "/coder.c2"
	branch3 := "coagents/" + runID + "/coder.c3"
	// 只创建最终被分配的 c1/c2；未分配 c3 的 worktree/branch 均不存在。
	if fi, err := os.Stat(wt1); err != nil || !fi.IsDir() {
		t.Fatalf("coder.c1 member worktree missing: %v", err)
	}
	if fi, err := os.Stat(wt2); err != nil || !fi.IsDir() {
		t.Fatalf("coder.c2 member worktree missing: %v", err)
	}
	if _, err := os.Stat(wt3); !os.IsNotExist(err) {
		t.Fatalf("unassigned coder.c3 must not get a member worktree: err=%v", err)
	}
	for _, br := range []string{branch1, branch2} {
		if exists, err := worktree.MemberBranchExists(context.Background(), fx.env.repo, br); err != nil || !exists {
			t.Fatalf("assigned member branch %s must exist: exists=%v err=%v", br, exists, err)
		}
	}
	if exists, err := worktree.MemberBranchExists(context.Background(), fx.env.repo, branch3); err != nil || exists {
		t.Fatalf("unassigned coder.c3 branch must not exist: exists=%v err=%v", exists, err)
	}
	// 每个成员 worktree 仅创建一次（worktree list 中精确一条）。
	if got := p7dCountWorktree(t, fx.env.repo, wt1); got != 1 {
		t.Fatalf("coder.c1 worktree must be created exactly once, got %d (all=%v)", got, p7dWorktreeListPaths(t, fx.env.repo))
	}
	if got := p7dCountWorktree(t, fx.env.repo, wt2); got != 1 {
		t.Fatalf("coder.c2 worktree must be created exactly once, got %d", got)
	}
	if got := p7dCountWorktree(t, fx.env.repo, wt3); got != 0 {
		t.Fatalf("coder.c3 must not appear in git worktree list, got %d", got)
	}
	// 各 member worktree 的 HEAD/分支真实前进：分支引用与 worktree HEAD 一致，均从初始 base 分叉且仅一个提交。
	cand1 := autoGitOK(t, wt1, "rev-parse", "HEAD")
	cand2 := autoGitOK(t, wt2, "rev-parse", "HEAD")
	if cand1 == fx.env.base || cand2 == fx.env.base || cand1 == cand2 {
		t.Fatalf("both member writers must produce distinct new commits beyond base %s: c1=%s c2=%s", fx.env.base, cand1, cand2)
	}
	for _, tc := range []struct{ member, wt, branch, cand string }{
		{"coder.c1", wt1, branch1, cand1},
		{"coder.c2", wt2, branch2, cand2},
	} {
		if got := autoGitOK(t, tc.wt, "symbolic-ref", "-q", "HEAD"); got != "refs/heads/"+tc.branch {
			t.Fatalf("%s worktree must be checked out on branch %s, got %q", tc.member, tc.branch, got)
		}
		if got := autoGitOK(t, fx.env.repo, "rev-parse", "--verify", "refs/heads/"+tc.branch); got != tc.cand {
			t.Fatalf("branch %s must point to member worktree HEAD %s, got %s", tc.branch, tc.cand, got)
		}
		commits := strings.Fields(autoGitOK(t, tc.wt, "rev-list", "HEAD"))
		if len(commits) != 2 || commits[0] != tc.cand || commits[1] != fx.env.base {
			t.Fatalf("%s must have base + exactly one writer commit, got %v (base=%s)", tc.member, commits, fx.env.base)
		}
		if got := autoGitOK(t, fx.env.repo, "merge-base", cand1, cand2); got != fx.env.base {
			t.Fatalf("independent member branches must diverge at base %s, merge-base=%s", fx.env.base, got)
		}
	}
	// 写者真实写入提交在各自成员 worktree：c1 只看到 src/a.txt，c2 只看到 src/b.txt（互不叠加/污染）。
	if _, err := os.Stat(filepath.Join(wt1, "src", "a.txt")); err != nil {
		t.Fatalf("coder.c1 commit must be in coder.c1 worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt1, "src", "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("coder.c1 worktree must not contain WP-2 file src/b.txt: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(wt2, "src", "b.txt")); err != nil {
		t.Fatalf("coder.c2 commit must be in coder.c2 worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt2, "src", "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("coder.c2 worktree must not contain WP-1 file src/a.txt: err=%v", err)
	}
	// repo main HEAD、主工作树分支/文件/状态均不被写者触碰，mission 未因 manual work 移动。
	if got := autoGitOK(t, fx.env.repo, "rev-parse", "HEAD"); got != fx.env.base {
		t.Fatalf("main HEAD must stay at base %s after member writer commits, got %s", fx.env.base, got)
	}
	if got := autoGitOK(t, fx.env.repo, "symbolic-ref", "-q", "HEAD"); got != "refs/heads/main" {
		t.Fatalf("main worktree branch must remain refs/heads/main, got %q", got)
	}
	if got := autoGitOK(t, fx.env.repo, "status", "--porcelain"); got != "" {
		t.Fatalf("main worktree must remain clean after member commits, got %q", got)
	}
	if _, err := os.Stat(filepath.Join(fx.env.repo, "src", "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("writer must not touch main worktree src/a.txt: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(fx.env.repo, "src", "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("writer must not touch main worktree src/b.txt: err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(fx.env.repo, "README.md")); err != nil || string(got) != "base\n" {
		t.Fatalf("main worktree README must remain untouched: err=%v content=%q", err, string(got))
	}
	if got := autoGitOK(t, fx.env.repo, "rev-parse", "--verify", fx.env.missionRef); got != fx.env.base {
		t.Fatalf("mission branch must stay at initial base %s before merge, got %s", fx.env.base, got)
	}
	// 写者步骤与自动 review step 均绑定各自 member worktree（review 读候选 writer worktree）。
	s1 := p7PackageStep(t, rr, "WP-1", StepKindInitial)
	s2 := p7PackageStep(t, rr, "WP-2", StepKindInitial)
	if s1.Cwd != wt1 || s1.Worktree != wt1 || s2.Cwd != wt2 || s2.Worktree != wt2 {
		t.Fatalf("writer steps must run in their member worktrees: WP-1=%s/%s WP-2=%s/%s", s1.Cwd, s1.Worktree, s2.Cwd, s2.Worktree)
	}
	rv1 := rr.Steps["review-WP-1-v1-WP-1-sh1"]
	rv2 := rr.Steps["review-WP-2-v1-WP-2-sh1"]
	if rv1 == nil || rv1.Status != StepDone || rv1.Cwd != wt1 || rv1.Worktree != wt1 ||
		rv2 == nil || rv2.Status != StepDone || rv2.Cwd != wt2 || rv2.Worktree != wt2 {
		t.Fatalf("auto review steps must use their candidate member worktrees: rv1=%+v rv2=%+v", rv1, rv2)
	}
	if p1.PendingCandidateSHA != cand1 || p2.PendingCandidateSHA != cand2 {
		t.Fatalf("pending candidates must be each member HEAD: WP-1=%s(want %s) WP-2=%s(want %s)", p1.PendingCandidateSHA, cand1, p2.PendingCandidateSHA, cand2)
	}
}

// TestP7PerMemberWorktreesAuditEachPackageOwnsCleanly 覆盖独立审计：两独立成员候选各自 AuditDiff(base..cand)
// 只含自己 owns（用错误 owns 反向证明不包含对方改动）；并构造共享树顺序提交反例，证明旧共享 worktree 下
// 后包审计会叠加前包 owns 的情形已不再发生在自动派发路径（不新增生产旁路，仅测试用 worktree.AuditDiff）。
func TestP7PerMemberWorktreesAuditEachPackageOwnsCleanly(t *testing.T) {
	const runID = "run-p7d-audit"
	roles := p7cRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	plan := p7dIndependentPlan()
	runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, p7dPassReviewFor)
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	p7WaitPackages(t, fx.e, runID, 2)
	rr := p7dWaitBothIndependentPending(t, fx.e, runID)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("independent audit fixture must not needs-human: %q", rr.Reason)
	}
	ctx := context.Background()
	cand1 := autoGitOK(t, fx.env.wtPath, "rev-parse", "HEAD")
	cand2 := autoGitOK(t, p7MemberWorktreePath(fx.env, "coder.c2"), "rev-parse", "HEAD")
	if err := worktree.AuditDiff(ctx, fx.env.repo, fx.env.base, cand1, []string{"src/a.txt"}); err != nil {
		t.Fatalf("WP-1 candidate must audit clean against own owns: %v", err)
	}
	if err := worktree.AuditDiff(ctx, fx.env.repo, fx.env.base, cand2, []string{"src/b.txt"}); err != nil {
		t.Fatalf("WP-2 candidate must audit clean against own owns: %v", err)
	}
	// 反向：WP-1 候选不含 WP-2 owns；WP-2 候选不含 WP-1 owns（独立分叉 base，不再叠加）。
	if err := worktree.AuditDiff(ctx, fx.env.repo, fx.env.base, cand1, []string{"src/b.txt"}); err == nil {
		t.Fatal("WP-1 candidate must not contain WP-2 owns")
	} else if !strings.Contains(err.Error(), "src/a.txt") {
		t.Fatalf("WP-1 wrong-owns audit error should identify own changed path src/a.txt: %v", err)
	}
	if err := worktree.AuditDiff(ctx, fx.env.repo, fx.env.base, cand2, []string{"src/a.txt"}); err == nil {
		t.Fatal("WP-2 candidate must not contain WP-1 owns")
	} else if !strings.Contains(err.Error(), "src/b.txt") {
		t.Fatalf("WP-2 wrong-owns audit error should identify own changed path src/b.txt: %v", err)
	}
	if got := autoGitOK(t, fx.env.repo, "merge-base", cand1, cand2); got != fx.env.base {
		t.Fatalf("independent candidates must share only base %s, merge-base=%s", fx.env.base, got)
	}
	// 对照反例：旧共享 worktree 下同一分支先提交 a 再提交 b，则 base..headB 同时含 a+b，按 B owns 审必越界。
	contrast := filepath.Join(t.TempDir(), "shared-worktree-contrast")
	autoGitOK(t, fx.env.repo, "worktree", "add", "--detach", contrast, fx.env.base)
	t.Cleanup(func() { _, _ = autoGit(fx.env.repo, "worktree", "remove", "--force", contrast) })
	autoWrite(t, contrast, "src/a.txt", "shared a\n")
	autoGitOK(t, contrast, "add", "src/a.txt")
	autoGitOK(t, contrast, "commit", "-m", "shared tree: WP-1 commit")
	autoWrite(t, contrast, "src/b.txt", "shared b\n")
	autoGitOK(t, contrast, "add", "src/b.txt")
	autoGitOK(t, contrast, "commit", "-m", "shared tree: WP-2 commit")
	sharedHead := autoGitOK(t, contrast, "rev-parse", "HEAD")
	if err := worktree.AuditDiff(ctx, fx.env.repo, fx.env.base, sharedHead, []string{"src/b.txt"}); err == nil {
		t.Fatal("contrast shared worktree: second package diff must include first package owns and fail audit")
	} else if !strings.Contains(err.Error(), "src/a.txt") {
		t.Fatalf("contrast shared worktree error should identify stacked src/a.txt: %v", err)
	}
}

func p7dFindStep(rr RunState, pkgID, kind string) *Step {
	for _, id := range rr.StepOrder {
		s := rr.Steps[id]
		if s != nil && s.WorkPackageID == pkgID && s.Kind == kind {
			return s
		}
	}
	return nil
}

// TestP7SameMemberMultiplePackagesValidation 覆盖 P7d 新增依赖校验：
//   - 最终 assignee 相同的多个包若无（传递）depends 链 → 拒绝（先 assign 后校验，显式同成员与空 assignee 轮转同成员都覆盖），
//     零包零步、无 root handoff、无 member worktree/branch 残留；
//   - 同成员多包有传递 depends 链（WP1←WP2←WP3）→ 接受，三者共享唯一 member worktree，后包按依赖排队。
func TestP7SameMemberMultiplePackagesValidation(t *testing.T) {
	for _, tc := range []struct {
		name, runID string
		roles       []agent.FrozenRole
		plan        string
	}{
		{
			name: "explicit same member independent packages rejected", runID: "run-p7d-same-explicit",
			roles: p7cRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			plan: p7PlanJSON(
				p7PkgSpec{ID: "WP-1", Goal: "同成员独立 1", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
				p7PkgSpec{ID: "WP-2", Goal: "同成员独立 2", Owns: []string{"src/b.txt"}, ACs: []string{"AC-2"}, Assignee: "coder.c1"},
			),
		},
		{
			name: "empty assignee rotation to same member independent packages rejected", runID: "run-p7d-same-rotation",
			roles: p7cRoles([]string{"c1"}, []string{"r1", "r2"}),
			plan: p7PlanJSON(
				p7PkgSpec{ID: "WP-1", Goal: "轮转同成员 1", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
				p7PkgSpec{ID: "WP-2", Goal: "轮转同成员 2", Owns: []string{"src/b.txt"}, ACs: []string{"AC-2"}},
			),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := tc.plan
			runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
				if call == 1 {
					return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
				}
				return p7AnalystWrite{}
			}, p7dPassReviewFor)
			fx := startP7PlanDispatchFixture(t, tc.runID, tc.roles, runner)
			p7WaitStepTerminal(t, fx.e, tc.runID, fx.analystStepID)
			waitCond(t, 45*time.Second, "same-member independent packages rejected needs-human", func() bool {
				return p7Run(fx.e, tc.runID).NeedsHuman
			})
			rr := p7Run(fx.e, tc.runID)
			for _, want := range []string{"同成员", "coder.c1", "WP-2", "WP-1", "depends"} {
				if !strings.Contains(rr.Reason, want) {
					t.Fatalf("same-member rejection reason missing %q: %q", want, rr.Reason)
				}
			}
			if rr.PlanRejectedReason != rr.Reason {
				t.Fatalf("same-member validation rejection should own its reason: reason=%q planRejected=%q", rr.Reason, rr.PlanRejectedReason)
			}
			if len(rr.Packages) != 0 || len(rr.PackageOrder) != 0 {
				t.Fatalf("rejected same-member plan must create zero packages: %v", rr.PackageOrder)
			}
			if len(rr.Steps) != 1 || len(rr.StepOrder) != 1 || rr.StepOrder[0] != fx.analystStepID {
				t.Fatalf("rejected same-member plan must create zero package steps: %v", rr.StepOrder)
			}
			for _, name := range []string{"spec.md", "plan.json"} {
				if _, err := os.Stat(filepath.Join(fx.e.st.RunDir(tc.runID), "handoff", name)); !os.IsNotExist(err) {
					t.Fatalf("same-member validation rejects before handoff write; %s should be absent: err=%v", name, err)
				}
			}
			for _, member := range []string{"coder.c1", "coder.c2"} {
				if _, err := os.Stat(p7MemberWorktreePath(fx.env, member)); !os.IsNotExist(err) {
					t.Fatalf("rejected plan must not create member %s worktree: err=%v", member, err)
				}
				exists, err := worktree.MemberBranchExists(context.Background(), fx.env.repo, "coagents/"+tc.runID+"/"+member)
				if err != nil || exists {
					t.Fatalf("rejected plan must not create member %s branch: exists=%v err=%v", member, exists, err)
				}
			}
			if calls := runner.snapshotCalls(); len(calls) != 1 {
				t.Fatalf("rejected same-member plan must launch only analyst: calls=%d", len(calls))
			}
			if evs := p7RunEvents(t, fx.e, tc.runID, "plan.dispatched"); len(evs) != 0 {
				t.Fatalf("rejected same-member plan must not emit plan.dispatched: %+v", evs)
			}
		})
	}

	t.Run("same member transitive depends chain accepted and shares one worktree", func(t *testing.T) {
		const runID = "run-p7d-same-chain"
		roles := p7cRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
		plan := p7PlanJSON(
			p7PkgSpec{ID: "WP-1", Goal: "同成员链 1", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
			p7PkgSpec{ID: "WP-2", Goal: "同成员链 2", Owns: []string{"src/b.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}, Assignee: "coder.c1"},
			p7PkgSpec{ID: "WP-3", Goal: "同成员链 3", Owns: []string{"src/c.txt"}, Depends: []string{"WP-2"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
			if call == 1 {
				return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
			}
			return p7AnalystWrite{}
		}, p7dPassReviewFor)
		fx := startP7PlanDispatchFixture(t, runID, roles, runner)
		p7WaitPackages(t, fx.e, runID, 3)
		p7WaitPackageStepStatus(t, fx.e, runID, "WP-1", StepKindInitial, StepDone)
		_, _ = p7cWaitPkg(t, fx, "WP-1 auto-review pending", func(ps PackageState, rr RunState) bool {
			return ps.Status == PkgPassed && ps.ReviewPassed && ps.PendingDigest != ""
		})
		rr := p7Run(fx.e, runID)
		if rr.NeedsHuman || rr.Reason != "" {
			t.Fatalf("same-member depends chain must be accepted: %q", rr.Reason)
		}
		for _, id := range []string{"WP-1", "WP-2", "WP-3"} {
			p := rr.Packages[id]
			if p == nil || p.Assignee != "coder.c1" || p.Worktree != fx.env.wtPath {
				t.Fatalf("same-member package %s must share coder.c1 worktree %s: %+v", id, fx.env.wtPath, p)
			}
		}
		if got := p7dCountWorktree(t, fx.env.repo, fx.env.wtPath); got != 1 {
			t.Fatalf("same-member chain must create only one coder.c1 worktree, got %d (all=%v)", got, p7dWorktreeListPaths(t, fx.env.repo))
		}
		if _, err := os.Stat(p7MemberWorktreePath(fx.env, "coder.c2")); !os.IsNotExist(err) {
			t.Fatalf("unassigned coder.c2 must not get a worktree: err=%v", err)
		}
		if exists, err := worktree.MemberBranchExists(context.Background(), fx.env.repo, "coagents/"+runID+"/coder.c1"); err != nil || !exists {
			t.Fatalf("coder.c1 branch should exist for accepted chain: exists=%v err=%v", exists, err)
		}
		if exists, err := worktree.MemberBranchExists(context.Background(), fx.env.repo, "coagents/"+runID+"/coder.c2"); err != nil || exists {
			t.Fatalf("coder.c2 branch must not exist for all-c1 plan: exists=%v err=%v", exists, err)
		}
		s2 := p7PackageStep(t, rr, "WP-2", StepKindInitial)
		s3 := p7PackageStep(t, rr, "WP-3", StepKindInitial)
		if s2.Status != StepQueued || !strings.Contains(s2.Reason, "依赖包 WP-1") {
			t.Fatalf("WP-2 must wait for WP-1 published: %+v", s2.StepSpec)
		}
		if s3.Status != StepQueued || !strings.Contains(s3.Reason, "依赖包 WP-2") {
			t.Fatalf("WP-3 must wait for WP-2 published: %+v", s3.StepSpec)
		}
	})
}

// TestP7MemberWorktreeCreationFailureLeavesNoPartialPackagesAndRetries 覆盖失败注入（既有冲突分支）：
// coder.c2 预置既有成员分支 → 派发创建 c1 成功、c2 冲突失败 → 零包零步/needs-human 真原因；本次新建 c1
// worktree+branch 被清理，既有 c2 冲突分支保留、mission 保留；修复（删除冲突分支）后同 run 有效 analyst 续步
// 重试成功，不因遗留分支卡死。
func TestP7MemberWorktreeCreationFailureLeavesNoPartialPackagesAndRetries(t *testing.T) {
	const runID = "run-p7d-create-fail"
	env := newP7PlanTestEnv(t, runID)
	roles := p7cRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	conflictBranch := "coagents/" + runID + "/coder.c2"
	autoGitOK(t, env.repo, "branch", conflictBranch, env.base)
	plan := p7dIndependentPlan()
	runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call >= 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, p7dPassReviewFor)
	fx := startP7PlanDispatchFixtureOnEnv(t, runID, env, roles, runner)
	analyst := p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
	if analyst.Status != StepDone {
		t.Fatalf("analyst initial should finish done even when worktree creation rejects: %+v", analyst.StepSpec)
	}
	waitCond(t, 45*time.Second, "member worktree conflict rejects dispatch", func() bool {
		rr := p7Run(fx.e, runID)
		return rr.NeedsHuman && strings.Contains(rr.Reason, "创建每成员 worktree 失败")
	})
	rr := p7Run(fx.e, runID)
	for _, want := range []string{"创建每成员 worktree 失败", "coder.c2", "成员分支已存在", conflictBranch} {
		if !strings.Contains(rr.Reason, want) {
			t.Fatalf("worktree creation failure reason missing %q: %q", want, rr.Reason)
		}
	}
	if rr.PlanRejectedReason != rr.Reason {
		t.Fatalf("worktree creation rejection should own its reason: reason=%q planRejected=%q", rr.Reason, rr.PlanRejectedReason)
	}
	if len(rr.Packages) != 0 || len(rr.PackageOrder) != 0 || len(rr.Steps) != 1 || len(rr.StepOrder) != 1 {
		t.Fatalf("worktree creation failure must leave zero packages/steps: pkgs=%v steps=%v", rr.PackageOrder, rr.StepOrder)
	}
	if calls := runner.snapshotCalls(); len(calls) != 1 {
		t.Fatalf("worktree creation failure must launch only analyst (no writer/reviewer): calls=%d", len(calls))
	}
	if _, err := os.Stat(p7MemberWorktreePath(env, "coder.c1")); !os.IsNotExist(err) {
		t.Fatalf("first member coder.c1 worktree must be cleaned after later member conflict: stat err=%v", err)
	}
	if exists, err := worktree.MemberBranchExists(context.Background(), env.repo, "coagents/"+runID+"/coder.c1"); err != nil || exists {
		t.Fatalf("first member coder.c1 branch must be deleted after later member conflict: exists=%v err=%v", exists, err)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", "--verify", "refs/heads/"+conflictBranch); got != env.base {
		t.Fatalf("pre-existing conflict branch must be preserved at base %s, got %s", env.base, got)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", "--verify", "refs/heads/coagents/"+runID+"/mission"); got != env.base {
		t.Fatalf("mission branch must remain at base %s after cleanup, got %s", env.base, got)
	}
	if evs := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(evs) != 0 {
		t.Fatalf("worktree creation failure must not emit plan.dispatched: %+v", evs)
	}

	// 修复阻塞：移除预置冲突分支后，同 run 通过真实 analyst 只读续步重试有效 plan。
	autoGitOK(t, env.repo, "branch", "-D", conflictBranch)
	if exists, err := worktree.MemberBranchExists(context.Background(), env.repo, conflictBranch); err != nil || exists {
		t.Fatalf("test setup: conflict branch should be deleted before retry: exists=%v err=%v", exists, err)
	}
	const retryStepID = "p7d-retry-analyst"
	_ = p7cSubmitAnalystContinue(t, fx.e, runID, retryStepID, "修复成员分支冲突后重试有效 plan", env.initDir)
	rr = p7dWaitBothIndependentPending(t, fx.e, runID)
	if rr.NeedsHuman || rr.Reason != "" || rr.PlanRejectedReason != "" {
		t.Fatalf("retry after cleanup/repair must clear plan-owned rejection and dispatch: needsHuman=%v reason=%q planRejected=%q", rr.NeedsHuman, rr.Reason, rr.PlanRejectedReason)
	}
	if len(rr.PackageOrder) != 2 || len(rr.Packages) != 2 {
		t.Fatalf("retry must create both packages: %v", rr.PackageOrder)
	}
	for _, member := range []string{"coder.c1", "coder.c2"} {
		if _, err := os.Stat(p7MemberWorktreePath(env, member)); err != nil {
			t.Fatalf("retry must recreate member %s worktree: %v", member, err)
		}
		exists, err := worktree.MemberBranchExists(context.Background(), env.repo, "coagents/"+runID+"/"+member)
		if err != nil || !exists {
			t.Fatalf("retry must recreate member %s branch: exists=%v err=%v", member, exists, err)
		}
	}
	if got := rr.Packages["WP-1"].Worktree; got != p7MemberWorktreePath(env, "coder.c1") {
		t.Fatalf("retry WP-1 worktree mismatch: %s", got)
	}
	if got := rr.Packages["WP-2"].Worktree; got != p7MemberWorktreePath(env, "coder.c2") {
		t.Fatalf("retry WP-2 worktree mismatch: %s", got)
	}
	if evs := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(evs) != 1 {
		t.Fatalf("retry should emit exactly one plan.dispatched event, got %d", len(evs))
	}
	if evs := p7RunEvents(t, fx.e, runID, "plan.rejected"); len(evs) != 1 {
		t.Fatalf("retry should preserve the historical plan.rejected event, got %d", len(evs))
	}
}

// TestP7MemberWorktreeCreationCleanupFailureKeepsOriginalCause 覆盖清理本身失败：注入 CleanupWorktree 失败后，
// 拒绝原因必须以原始 worktree 创建冲突为主并如实追加清理遗留（c1 worktree/branch 仍在、c2 既有分支保留）；
// 不掩盖原错、不臆造成功、不删既有分支。
func TestP7MemberWorktreeCreationCleanupFailureKeepsOriginalCause(t *testing.T) {
	const runID = "run-p7d-cleanup-fail"
	env := newP7PlanTestEnv(t, runID)
	roles := p7cRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	conflictBranch := "coagents/" + runID + "/coder.c2"
	autoGitOK(t, env.repo, "branch", conflictBranch, env.base)
	wt1 := p7MemberWorktreePath(env, "coder.c1")
	origCleanup := autoPlanCleanupWorktree
	autoPlanCleanupWorktree = func(ctx context.Context, repo, path, keepRef string, allowDiscard bool) error {
		if sameDirPath(path, wt1) {
			return errors.New("injected member worktree cleanup failure")
		}
		return worktree.CleanupWorktree(ctx, repo, path, keepRef, allowDiscard)
	}
	t.Cleanup(func() { autoPlanCleanupWorktree = origCleanup })
	plan := p7dIndependentPlan()
	runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, p7dPassReviewFor)
	fx := startP7PlanDispatchFixtureOnEnv(t, runID, env, roles, runner)
	p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
	waitCond(t, 45*time.Second, "creation failure with cleanup failure reports leftovers", func() bool {
		rr := p7Run(fx.e, runID)
		return rr.NeedsHuman && strings.Contains(rr.Reason, "清理本次新建成员 worktree/branch 遗留")
	})
	rr := p7Run(fx.e, runID)
	for _, want := range []string{"创建每成员 worktree 失败", "coder.c2", "成员分支已存在", "清理本次新建成员 worktree/branch 遗留", "injected member worktree cleanup failure"} {
		if !strings.Contains(rr.Reason, want) {
			t.Fatalf("cleanup-failure rejection reason missing %q: %q", want, rr.Reason)
		}
	}
	if rr.PlanRejectedReason != rr.Reason {
		t.Fatalf("cleanup-failure rejection should own its reason: reason=%q planRejected=%q", rr.Reason, rr.PlanRejectedReason)
	}
	if len(rr.Packages) != 0 || len(rr.PackageOrder) != 0 || len(rr.StepOrder) != 1 {
		t.Fatalf("cleanup-failure rejection must still create zero packages/steps: pkgs=%v steps=%v", rr.PackageOrder, rr.StepOrder)
	}
	if fi, err := os.Stat(wt1); err != nil || !fi.IsDir() {
		t.Fatalf("truthful leftover: coder.c1 worktree should remain when cleanup fails: err=%v", err)
	}
	if exists, err := worktree.MemberBranchExists(context.Background(), env.repo, "coagents/"+runID+"/coder.c1"); err != nil || !exists {
		t.Fatalf("truthful leftover: coder.c1 branch should remain when worktree cleanup fails: exists=%v err=%v", exists, err)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", "--verify", "refs/heads/"+conflictBranch); got != env.base {
		t.Fatalf("existing conflict branch must remain untouched even when cleanup fails: got %s", got)
	}
	if evs := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(evs) != 0 {
		t.Fatalf("cleanup-failure rejection must not emit plan.dispatched: %+v", evs)
	}
}

// TestP7ColdStartWithPerMemberWorktreeFailsClosedToNeedsHuman 记录 P7d 已知边界：不改 canColdStart；package 写者/
// review 步骤 Cwd 为每成员 worktree，而 session 冻结 binding Cwd 仍是 session 级目录，session-expired 自动冷启
// 因请求 cwd 与冻结 cwd 不一致被保守拒绝（needs-human，不自动重跑、不伪停）；同 cwd 的控制样例可通过，证明
// 拒绝来自该 cwd 差异而不是无条件拒绝。
func TestP7ColdStartWithPerMemberWorktreeFailsClosedToNeedsHuman(t *testing.T) {
	frozenCwd := t.TempDir()
	memberCwd := filepath.Join(frozenCwd, ".coagents", "worktrees", "run-cold", "coder.c1")
	sess := &SessionState{
		ID: "sid-cold", Frozen: true, Dir: frozenCwd, RulesDigest: "digest-p7d",
		Bindings: map[string]MemberBinding{
			"coder.c1": {MemberID: "coder.c1", Cwd: frozenCwd, Worktree: frozenCwd, Entry: "cli", EntryVersion: "v1", BackendSessionID: "backend-cold"},
		},
	}
	e := &Engine{sessions: map[string]*SessionState{"sid-cold": sess}}
	st := &RunState{ID: "run-cold", SessionID: "sid-cold", Cwd: frozenCwd}
	step := &Step{StepSpec: StepSpec{
		MemberID: "coder.c1", Cwd: memberCwd, Worktree: memberCwd, RequestedCwdCheck: memberCwd,
		Entry: "cli", EntryVersion: "v1", BackendSessionID: "backend-cold", Origin: "resume",
		FrozenRulesDigest: "digest-p7d", Kind: StepKindInitial,
	}}
	allowed, reason := e.canColdStart(st, step)
	if allowed {
		t.Fatal("per-member worktree cwd must not be auto cold-started against session-frozen cwd")
	}
	if !strings.Contains(reason, "请求 cwd") || !strings.Contains(reason, "冻结 cwd") {
		t.Fatalf("cold-start refusal should identify cwd mismatch: %q", reason)
	}
	// 控制：同一 step 若 cwd 与冻结 cwd 一致则可通过（证明 above 拒绝仅因 P7d 成员 worktree 路径差异）。
	control := *step
	control.Cwd, control.Worktree, control.RequestedCwdCheck = frozenCwd, frozenCwd, frozenCwd
	if allowed, why := e.canColdStart(st, &control); !allowed {
		t.Fatalf("control with frozen cwd should be allowed by canColdStart: %q", why)
	}
}

// TestP7PerMemberIndependentWritersRemainSerializedByUnknownReadDomain 实际观察 P7d 并发边界：两独立不同成员
// 包虽各有 worktree 且均被接受，但自动包 ActionPlan.ReadKeys 仍 Unknown；第一写者在飞时第二写者被既有读域
// Unknown 保守互斥挡住（保持 Queued，原因含读域 Unknown），Runner 实测 maxWriterInFlight=1。不为并行放宽 canAdmit。
func TestP7PerMemberIndependentWritersRemainSerializedByUnknownReadDomain(t *testing.T) {
	const runID = "run-p7d-conservative-serial"
	roles := p7cRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	plan := p7dIndependentPlan()
	base := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, p7dPassReviewFor)
	writerStarted := make(chan struct{})
	releaseWriter := make(chan struct{})
	var writerOnce sync.Once
	var mu sync.Mutex
	writerInFlight, maxWriterInFlight := 0, 0
	wrapped := &scriptedRunner{}
	wrapped.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		isWriter := spec.WorkPackageID != "" && !spec.ReadOnly && spec.Kind == StepKindInitial
		if isWriter {
			mu.Lock()
			writerInFlight++
			if writerInFlight > maxWriterInFlight {
				maxWriterInFlight = writerInFlight
			}
			mu.Unlock()
			defer func() {
				mu.Lock()
				writerInFlight--
				mu.Unlock()
			}()
		}
		if isWriter && spec.WorkPackageID == "WP-1" {
			writerOnce.Do(func() { close(writerStarted) })
			<-releaseWriter
		}
		return base.fn(call, spec, emit)
	}
	fx := startP7PlanDispatchFixture(t, runID, roles, wrapped)
	select {
	case <-writerStarted:
	case <-time.After(60 * time.Second):
		t.Fatal("WP-1 writer did not start")
	}
	waitCond(t, 30*time.Second, "WP-1 writer running while WP-2 writer queued by read-domain barrier", func() bool {
		rr := p7Run(fx.e, runID)
		s1 := p7dFindStep(rr, "WP-1", StepKindInitial)
		s2 := p7dFindStep(rr, "WP-2", StepKindInitial)
		return s1 != nil && s1.Status == StepRunning && s2 != nil && s2.Status == StepQueued
	})
	rr := p7Run(fx.e, runID)
	s2 := p7dFindStep(rr, "WP-2", StepKindInitial)
	if s2 == nil || !strings.Contains(s2.Reason, "读域") || !strings.Contains(s2.Reason, "Unknown") {
		t.Fatalf("second independent writer must stay queued by unchanged Unknown-read-domain rule: %+v", s2)
	}
	if _, err := os.Stat(p7MemberWorktreePath(fx.env, "coder.c2")); err != nil {
		t.Fatalf("WP-2 member worktree should still exist while its writer is conservatively queued: %v", err)
	}
	close(releaseWriter)
	rr = p7dWaitBothIndependentPending(t, fx.e, runID)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("both independent packages must eventually pass after serialized writers: %q", rr.Reason)
	}
	mu.Lock()
	gotMax := maxWriterInFlight
	mu.Unlock()
	if gotMax != 1 {
		t.Fatalf("P7d observation changed: independent writers actually overlapped max=%d (expected conservative serialization = 1)", gotMax)
	}
	t.Logf("P7d observed: two independent different-member writers with per-member worktrees remain serialized by Unknown read-domain rule (maxWriterInFlight=%d)", gotMax)
}

// TestP7IndependentAutoReviewPackagesRealManualMergeBoth 覆盖 C-1：两独立成员的 AutoReview 包都真实 gated pass
// 并登记 pending 后，真实 package.merge 必须可依次合并两包（正序、反序各一遍）。每包自己的写者预留仍需等到
// 自身合并成功落盘后才释放；peer 闭合只用于 forbidden 扫描，不能提前释放另一包写域。断言 mission 真正形成
// 两个 --no-ff merge commit（第二包以前一个 merge 为第一父）、两文件都在 mission worktree、pending 标记
// Published+MergeCommit、人工合并审计事件各一条、main HEAD 与主工作树完全不变。
func TestP7IndependentAutoReviewPackagesRealManualMergeBoth(t *testing.T) {
	for _, tc := range []struct {
		name, runID string
		order       []string
	}{
		{name: "WP-1 then WP-2", runID: "run-p7d-realmerge-12", order: []string{"WP-1", "WP-2"}},
		{name: "WP-2 then WP-1", runID: "run-p7d-realmerge-21", order: []string{"WP-2", "WP-1"}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			roles := p7cRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
			plan := p7dIndependentPlan()
			runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
				if call == 1 {
					return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
				}
				return p7AnalystWrite{}
			}, p7dPassReviewFor)
			fx := startP7PlanDispatchFixture(t, tc.runID, roles, runner)
			p7WaitPackages(t, fx.e, tc.runID, 2)
			rr := p7dWaitBothIndependentPending(t, fx.e, tc.runID)
			if rr.NeedsHuman || rr.Reason != "" {
				t.Fatalf("positive merge fixture must not needs-human before merge: %q", rr.Reason)
			}
			missionDir := rr.MissionDir
			if missionDir == "" {
				t.Fatal("run must have real mission worktree dir for merge")
			}
			files := map[string]string{"WP-1": "src/a.txt", "WP-2": "src/b.txt"}
			contents := map[string]string{}
			for _, id := range []string{"WP-1", "WP-2"} {
				contents[id] = "package " + id + " round 0 kind initial step " + p7PackageStep(t, rr, id, StepKindInitial).ID + "\n"
			}
			cands := map[string]string{
				"WP-1": rr.Packages["WP-1"].PendingCandidateSHA,
				"WP-2": rr.Packages["WP-2"].PendingCandidateSHA,
			}
			digests := map[string]string{
				"WP-1": rr.Packages["WP-1"].PendingDigest,
				"WP-2": rr.Packages["WP-2"].PendingDigest,
			}
			for _, id := range []string{"WP-1", "WP-2"} {
				if cands[id] == "" || digests[id] == "" {
					t.Fatalf("package %s must have exact pending candidate/digest: cand=%q digest=%q", id, cands[id], digests[id])
				}
			}
			mainHeadBefore := autoGitOK(t, fx.env.repo, "rev-parse", "HEAD")
			var prevMission string
			for i, pkgID := range tc.order {
				res, err := manualMergeCmd(fx.e, "p7d-"+tc.runID+"-merge-"+pkgID, tc.runID, pkgID, cands[pkgID], digests[pkgID], nil)
				if err != nil || !res.Accepted || res.Status != PkgPublished {
					t.Fatalf("real package.merge %s failed under peer clean closure (i=%d): res=%+v err=%v", pkgID, i, res, err)
				}
				rr = p7Run(fx.e, tc.runID)
				if rr.NeedsHuman || rr.Reason != "" {
					t.Fatalf("after merging %s run must not needs-human: %q", pkgID, rr.Reason)
				}
				pkg := rr.Packages[pkgID]
				if pkg == nil || pkg.Status != PkgPublished || pkg.MergeCommit == "" || !pkg.ReviewPassed || pkg.ApprovedSHA != cands[pkgID] {
					t.Fatalf("merged package %s state mismatch: %+v", pkgID, pkg)
				}
				mergeSHA := pkg.MergeCommit
				if got := autoGitOK(t, fx.env.repo, "rev-parse", fx.env.missionRef); got != mergeSHA {
					t.Fatalf("mission head after merging %s must equal its mergeCommit %s, got %s", pkgID, mergeSHA, got)
				}
				wantCount := "1"
				if i == 1 {
					wantCount = "2"
				}
				if got := autoMergeCount(t, fx.env.repo, fx.env.missionRef); got != wantCount {
					t.Fatalf("mission merge commit count after merging %s must be %s, got %s", pkgID, wantCount, got)
				}
				parents := strings.Fields(autoGitOK(t, fx.env.repo, "rev-list", "--parents", "-n", "1", mergeSHA))
				wantParent := fx.env.base
				if i > 0 {
					wantParent = prevMission
				}
				if len(parents) != 3 || parents[0] != mergeSHA || parents[1] != wantParent || parents[2] != cands[pkgID] {
					t.Fatalf("merge %s must be --no-ff with parents [merge, prevMission=%s, candidate=%s], got %v", pkgID, wantParent, cands[pkgID], parents)
				}
				gotFile, readErr := os.ReadFile(filepath.Join(missionDir, filepath.FromSlash(files[pkgID])))
				if readErr != nil || string(gotFile) != contents[pkgID] {
					t.Fatalf("mission worktree must contain merged %s content for %s: err=%v content=%q", files[pkgID], pkgID, readErr, string(gotFile))
				}
				if i == 0 {
					other := tc.order[1]
					if _, statErr := os.Stat(filepath.Join(missionDir, filepath.FromSlash(files[other]))); !os.IsNotExist(statErr) {
						t.Fatalf("after first merge %s, other package file %s must not exist in mission yet: err=%v", pkgID, files[other], statErr)
					}
				} else {
					for _, id := range []string{"WP-1", "WP-2"} {
						if b, err := os.ReadFile(filepath.Join(missionDir, filepath.FromSlash(files[id]))); err != nil || string(b) != contents[id] {
							t.Fatalf("mission worktree must contain both package files after second merge, %s err=%v content=%q", files[id], err, string(b))
						}
					}
				}
				pc, ok := manualReadPending(t, fx.env.repo, tc.runID, pkgID)
				if !ok || !pc.Published || pc.MergeCommit != mergeSHA || pc.CandidateSHA != cands[pkgID] {
					t.Fatalf("pending for %s must be Published with mergeCommit=%s: ok=%v pc=%+v", pkgID, mergeSHA, ok, pc)
				}
				if i == 0 {
					other := tc.order[1]
					opc, ok := manualReadPending(t, fx.env.repo, tc.runID, other)
					if !ok || opc.Published || opc.MergeCommit != "" {
						t.Fatalf("other pending %s must stay unpublished until its own merge: ok=%v pc=%+v", other, ok, opc)
					}
				}
				if got := manualPublishedEventCount(t, fx.e, tc.runID, pkgID, mergeSHA, MergeModeManual); got != 1 {
					t.Fatalf("published manual audit event for %s must be exactly 1, got %d", pkgID, got)
				}
				if got := manualPublishedEventCount(t, fx.e, tc.runID, pkgID, mergeSHA, MergeModeAuto); got != 0 {
					t.Fatalf("manual merge %s must not write mode=auto event, got %d", pkgID, got)
				}
				// 本包写者预留必须此时才释放；peer 预留仍保留归它自己，等它合并成功后才释放。
				autoAssertWriterScopeReleased(t, fx.e, tc.runID, pkgID)
				if i == 0 {
					other := tc.order[1]
					otherIntent := autoWriterIntentID(t, fx.e, tc.runID, other)
					ts, ok, terr := fx.e.ScopeManager().Tombstone(otherIntent)
					if terr != nil || !ok {
						t.Fatalf("peer writer tombstone %s must remain readable after other merge: ok=%v err=%v", otherIntent, ok, terr)
					}
					if len(unreleasedWriteKeys(ts)) == 0 {
						t.Fatalf("peer writer reservation %s must NOT be released by other package's merge: %+v", otherIntent, ts)
					}
				}
				prevMission = mergeSHA
			}
			for _, pkgID := range tc.order {
				pkg := rr.Packages[pkgID]
				pc, ok := manualReadPending(t, fx.env.repo, tc.runID, pkgID)
				if pkg == nil || pkg.Status != PkgPublished || pkg.MergeCommit == "" || pkg.PendingDigest != pc.Digest ||
					!ok || !pc.Published || pc.MergeCommit != pkg.MergeCommit {
					t.Fatalf("final published package/pending mismatch for %s: pkg=%+v ok=%v pc=%+v", pkgID, pkg, ok, pc)
				}
				autoAssertWriterScopeReleased(t, fx.e, tc.runID, pkgID)
			}
			if got := autoGitOK(t, fx.env.repo, "rev-parse", "HEAD"); got != mainHeadBefore || got != fx.env.base {
				t.Fatalf("main HEAD must remain %s after merges, got %s", fx.env.base, got)
			}
			if got := autoGitOK(t, fx.env.repo, "symbolic-ref", "-q", "HEAD"); got != "refs/heads/main" {
				t.Fatalf("main worktree branch must remain refs/heads/main, got %q", got)
			}
			if got := autoGitOK(t, fx.env.repo, "status", "--porcelain"); got != "" {
				t.Fatalf("main worktree must remain clean after merges, got %q", got)
			}
			for _, rel := range []string{"src/a.txt", "src/b.txt"} {
				if _, err := os.Stat(filepath.Join(fx.env.repo, filepath.FromSlash(rel))); !os.IsNotExist(err) {
					t.Fatalf("real merge must not write %s into main worktree: err=%v", rel, err)
				}
			}
			if got, err := os.ReadFile(filepath.Join(fx.env.repo, "README.md")); err != nil || string(got) != "base\n" {
				t.Fatalf("main README must remain untouched: err=%v content=%q", err, string(got))
			}
		})
	}
}

// TestP7AutoReviewManualMergeStillBlocksExternalUnresolvedTombstone 固化 C-1 的负向红线：即使当前是 AutoReview
// 包且有 clean peer，真正 external unresolved 写域墓碑仍阻断真实 package.merge；补齐具名闭合证据后才放行。
func TestP7AutoReviewManualMergeStillBlocksExternalUnresolvedTombstone(t *testing.T) {
	const runID = "run-p7d-external-block"
	roles := p7cRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	plan := p7dIndependentPlan()
	runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, p7dPassReviewFor)
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	p7WaitPackages(t, fx.e, runID, 2)
	rr := p7dWaitBothIndependentPending(t, fx.e, runID)
	cand1 := rr.Packages["WP-1"].PendingCandidateSHA
	digest1 := rr.Packages["WP-1"].PendingDigest
	const extIntent = "external-unresolved-p7d"
	identity := canonicalRepoIdentity(&RunState{Repo: fx.env.repo})
	extKey := agent.DomainKey{Kind: "path", Identity: identity, Resource: NormalizeScopePath("src/external.txt")}
	if _, err := fx.e.ScopeManager().Reserve(ScopeIntent{
		IntentID: extIntent, Member: "coder.c2", RunID: runID,
		RepoIdentity: identity, WriteKeys: []agent.DomainKey{extKey}, Revision: 1,
	}); err != nil {
		t.Fatalf("reserve external unresolved scope: %v", err)
	}
	res, err := manualMergeCmd(fx.e, "p7d-external-block-merge", runID, "WP-1", cand1, digest1, nil)
	if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != PkgNeedsHuman {
		t.Fatalf("external unresolved tombstone must block real package.merge: res=%+v err=%v", res, err)
	}
	run := p7Run(fx.e, runID)
	if !run.NeedsHuman || !strings.Contains(run.Reason, "未决写域") || !strings.Contains(run.Reason, extIntent) {
		t.Fatalf("blocked run reason must identify unresolved domain and external intent: %q", run.Reason)
	}
	pkg := pkgFromProj(fx.e.Projection(), runID, "WP-1")
	if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || pkg.ApprovedSHA != cand1 || pkg.PendingDigest != digest1 {
		t.Fatalf("blocked package state mismatch: %+v", pkg)
	}
	if got := autoGitOK(t, fx.env.repo, "rev-parse", fx.env.missionRef); got != fx.env.base || autoMergeCount(t, fx.env.repo, fx.env.missionRef) != "0" {
		t.Fatalf("blocked external scope must not move mission: head=%s merges=%s", got, autoMergeCount(t, fx.env.repo, fx.env.missionRef))
	}
	pc, ok := manualReadPending(t, fx.env.repo, runID, "WP-1")
	if !ok || pc.Published || pc.MergeCommit != "" {
		t.Fatalf("blocked package pending must remain unpublished: ok=%v pc=%+v", ok, pc)
	}
	for _, pkgID := range []string{"WP-1", "WP-2"} {
		intent := autoWriterIntentID(t, fx.e, runID, pkgID)
		ts, ok, terr := fx.e.ScopeManager().Tombstone(intent)
		if terr != nil || !ok || len(unreleasedWriteKeys(ts)) == 0 {
			t.Fatalf("blocked merge must keep %s writer reservation unreleased: ok=%v err=%v ts=%+v", pkgID, ok, terr, ts)
		}
	}
	extTS, ok, err := fx.e.ScopeManager().Tombstone(extIntent)
	if err != nil || !ok {
		t.Fatalf("read external tombstone: ok=%v err=%v", ok, err)
	}
	if _, err := fx.e.ScopeManager().ApplyEvidence(ScopeEvidence{
		IntentID: extIntent, ScopeRef: DomainScopeRef(extKey), Kind: "executor-closed",
		Verified: true, Ref: "test-close-p7d-external", Revision: extTS.Revision,
	}); err != nil {
		t.Fatalf("close external scope: %v", err)
	}
	res2, err2 := manualMergeCmd(fx.e, "p7d-external-closed-retry", runID, "WP-1", cand1, digest1, nil)
	if err2 != nil || !res2.Accepted || res2.Status != PkgPublished {
		t.Fatalf("after external evidence closure real merge must succeed with clean peer still active: res=%+v err=%v", res2, err2)
	}
	run = p7Run(fx.e, runID)
	pkg = pkgFromProj(fx.e.Projection(), runID, "WP-1")
	if run.NeedsHuman || run.Reason != "" || pkg.Status != PkgPublished || pkg.MergeCommit == "" || pkg.AutoBlockedReason != "" {
		t.Fatalf("recovered merge must publish package and clear own needs-human: run=%+v pkg=%+v", run, pkg)
	}
	// WP-2 仍未合并：它的写者预留不得因 WP-1 成功而释放。
	peerIntent := autoWriterIntentID(t, fx.e, runID, "WP-2")
	if ts, ok, terr := fx.e.ScopeManager().Tombstone(peerIntent); terr != nil || !ok || len(unreleasedWriteKeys(ts)) == 0 {
		t.Fatalf("WP-2 writer reservation must remain unreleased after WP-1 merge: ok=%v err=%v ts=%+v", ok, terr, ts)
	}
}

// TestP7PeerAutoReservationsStillBlockWhenUncleanOrOutOfScope 固化 C-1 的 peer 严格边界：同 run 另一 AutoReview
// 包若写者未证实（WriteState != Written/None）、预留已取消、或任一方不是 AutoReview（peer/当前），都不得被
// 当成可忽略的 clean peer；真实 package.merge 必须 needs-human，mission/pending 不动且预留不释放。
func TestP7PeerAutoReservationsStillBlockWhenUncleanOrOutOfScope(t *testing.T) {
	for _, tc := range []struct {
		name, runID string
		mutate      func(t *testing.T, fx *p7Fixture, rr RunState) string
	}{
		{
			name: "peer writer write state unproven", runID: "run-p7d-peerneg-write",
			mutate: func(t *testing.T, fx *p7Fixture, rr RunState) string {
				peer := p7PackageStep(t, rr, "WP-2", StepKindInitial)
				fx.e.runs[rr.ID].Steps[peer.ID].WriteState = WriteUnknown
				return scopeIntentID(fx.e.runs[rr.ID].Steps[peer.ID])
			},
		},
		{
			name: "peer writer reservation cancelling", runID: "run-p7d-peerneg-cancel",
			mutate: func(t *testing.T, fx *p7Fixture, rr RunState) string {
				peer := p7PackageStep(t, rr, "WP-2", StepKindInitial)
				intent := scopeIntentID(&peer)
				if _, err := fx.e.ScopeManager().RequestCancel(intent); err != nil {
					t.Fatalf("cancel peer reservation: %v", err)
				}
				return intent
			},
		},
		{
			name: "peer package not AutoReview", runID: "run-p7d-peerneg-peerlegacy",
			mutate: func(t *testing.T, fx *p7Fixture, rr RunState) string {
				peer := p7PackageStep(t, rr, "WP-2", StepKindInitial)
				fx.e.runs[rr.ID].Packages["WP-2"].AutoReview = false
				return scopeIntentID(&peer)
			},
		},
		{
			name: "current package not AutoReview", runID: "run-p7d-peerneg-currentlegacy",
			mutate: func(t *testing.T, fx *p7Fixture, rr RunState) string {
				peer := p7PackageStep(t, rr, "WP-2", StepKindInitial)
				fx.e.runs[rr.ID].Packages["WP-1"].AutoReview = false
				return scopeIntentID(&peer)
			},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			roles := p7cRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
			plan := p7dIndependentPlan()
			runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
				if call == 1 {
					return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
				}
				return p7AnalystWrite{}
			}, p7dPassReviewFor)
			fx := startP7PlanDispatchFixture(t, tc.runID, roles, runner)
			p7WaitPackages(t, fx.e, tc.runID, 2)
			rr := p7dWaitBothIndependentPending(t, fx.e, tc.runID)
			peerIntent := tc.mutate(t, fx, rr)
			cand1 := rr.Packages["WP-1"].PendingCandidateSHA
			digest1 := rr.Packages["WP-1"].PendingDigest
			res, err := manualMergeCmd(fx.e, "merge-"+tc.runID, tc.runID, "WP-1", cand1, digest1, nil)
			if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != PkgNeedsHuman {
				t.Fatalf("unclean/out-of-scope peer must block real package.merge: res=%+v err=%v", res, err)
			}
			run := p7Run(fx.e, tc.runID)
			if !run.NeedsHuman || !strings.Contains(run.Reason, "未决写域") || !strings.Contains(run.Reason, peerIntent) {
				t.Fatalf("blocked run reason must name unresolved peer intent %q: %q", peerIntent, run.Reason)
			}
			pkg := pkgFromProj(fx.e.Projection(), tc.runID, "WP-1")
			if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || pkg.AutoBlockedReason == "" {
				t.Fatalf("blocked package state mismatch: %+v", pkg)
			}
			if got := autoGitOK(t, fx.env.repo, "rev-parse", fx.env.missionRef); got != fx.env.base || autoMergeCount(t, fx.env.repo, fx.env.missionRef) != "0" {
				t.Fatalf("blocked peer case must not move mission: head=%s merges=%s", got, autoMergeCount(t, fx.env.repo, fx.env.missionRef))
			}
			pc, ok := manualReadPending(t, fx.env.repo, tc.runID, "WP-1")
			if !ok || pc.Published || pc.MergeCommit != "" {
				t.Fatalf("blocked peer package pending must remain unpublished: ok=%v pc=%+v", ok, pc)
			}
			ts, ok, terr := fx.e.ScopeManager().Tombstone(peerIntent)
			if terr != nil || !ok || len(unreleasedWriteKeys(ts)) == 0 {
				t.Fatalf("blocked peer reservation %q must remain unreleased: ok=%v err=%v ts=%+v", peerIntent, ok, terr, ts)
			}
		})
	}
}

// TestP7PeerAllowedScopesDisjointnessIsConservative 单测 C-1 的纯键不相交判据：只有全部 peer allowed 写键是
// canonical path 且与当前包 owns/closed allowed 写键无相等/父子覆盖时才允许忽略；重叠、identity 不符、非 path、
// 不可解析与当前键不可判定等情况都必须返回 false（保持未决）。
func TestP7PeerAllowedScopesDisjointnessIsConservative(t *testing.T) {
	st := &RunState{Repo: filepath.Join(t.TempDir(), "repo")}
	identity := canonicalRepoIdentity(st)
	ref := func(kind, ident, resource string) string {
		return DomainScopeRef(agent.DomainKey{Kind: kind, Identity: ident, Resource: resource})
	}
	p1 := ref("path", identity, "src/a.txt")
	p2 := ref("path", identity, "src/b.txt")
	out1 := ref("path", identity, ".coagents/outbox/coder.c1/report.md")
	out2 := ref("path", identity, ".coagents/outbox/coder.c2/report.md")
	for _, tc := range []struct {
		name, owns string
		current    []string
		peer       []string
		want       bool
	}{
		{name: "disjoint owns and per-member outbox", owns: "src/a.txt", current: []string{p1, out1}, peer: []string{p2, out2}, want: true},
		{name: "peer equals current own", owns: "src/a.txt", current: []string{p1}, peer: []string{p1}, want: false},
		{name: "peer child under current own", owns: "src/a.txt", current: []string{p1}, peer: []string{ref("path", identity, "src/a.txt/sub/x")}, want: false},
		{name: "peer parent covers current own", owns: "src/a.txt", current: []string{p1}, peer: []string{ref("path", identity, "src")}, want: false},
		{name: "peer overlaps current closed outbox key", owns: "src/a.txt", current: []string{p1, out1}, peer: []string{p2, out1}, want: false},
		{name: "peer identity differs", owns: "src/a.txt", current: []string{p1}, peer: []string{ref("path", "other-repo", "src/b.txt")}, want: false},
		{name: "peer non-path kind", owns: "src/a.txt", current: []string{p1}, peer: []string{ref("repo", identity, "src/b.txt")}, want: false},
		{name: "peer ref malformed", owns: "src/a.txt", current: []string{p1}, peer: []string{"not-a-ref"}, want: false},
		{name: "current closed ref malformed", owns: "src/a.txt", current: []string{"not-a-ref"}, peer: []string{p2}, want: false},
		{name: "current allowed non-path", owns: "src/a.txt", current: []string{ref("repo", identity, "src/a.txt")}, peer: []string{p2}, want: false},
		{name: "current owns empty with no allowed", owns: "", current: nil, peer: []string{p2}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := &PackageState{Owns: nil}
			if tc.owns != "" {
				pkg.Owns = []string{tc.owns}
			}
			got := coMergePeerAllowedScopesDisjoint(st, pkg, tc.current, tc.peer)
			if got != tc.want {
				t.Fatalf("coMergePeerAllowedScopesDisjoint(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// TestP7MemberWorktreePartialAdminFailureRollsBackAndRetries 用真实 Git 自然障碍做 Engine 层 I-1 回归：
// analyst 步骤收尾后把 .git/worktrees 临时换成普通文件，随后自动派发在 git worktree add 创建成员分支之后
// 因无法创建 admin 目录而失败（branch 已建、path 不存在）。Manager 回滚必须删除该新建分支（不留 partial），
// Engine 拒绝零包零步；移走障碍并恢复 admin 目录后，同 run 的 analyst continue 重试必须真实成功派发两包。
func TestP7MemberWorktreePartialAdminFailureRollsBackAndRetries(t *testing.T) {
	const runID = "run-p7d-partial-admin"
	env := newP7PlanTestEnv(t, runID)
	roles := p7cRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	plan := p7dIndependentPlan()
	baseRunner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call >= 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, p7dPassReviewFor)
	adminRoot := filepath.Join(env.repo, ".git", "worktrees")
	backupRoot := filepath.Join(env.repo, ".git", "worktrees-p7d-obstacle-backup")
	var once sync.Once
	var injectMu sync.Mutex
	var injectErr error
	inner := baseRunner.fn
	baseRunner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		res, err := inner(call, spec, emit)
		if err == nil && spec.WorkPackageID == "" && spec.ReadOnly {
			once.Do(func() {
				if rerr := os.Rename(adminRoot, backupRoot); rerr != nil {
					injectMu.Lock()
					injectErr = rerr
					injectMu.Unlock()
					return
				}
				if werr := os.WriteFile(adminRoot, []byte("p7d partial-failure admin obstacle\n"), 0o644); werr != nil {
					injectMu.Lock()
					injectErr = werr
					injectMu.Unlock()
				}
			})
		}
		return res, err
	}
	t.Cleanup(func() {
		// 任何中途失败都恢复 admin 目录，避免干扰临时仓库清理。
		if _, err := os.Stat(backupRoot); err == nil {
			_ = os.Remove(adminRoot)
			_ = os.Rename(backupRoot, adminRoot)
		}
	})
	fx := startP7PlanDispatchFixtureOnEnv(t, runID, env, roles, baseRunner)
	analyst := p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
	if analyst.Status != StepDone {
		t.Fatalf("analyst initial step should finish done despite later injected admin obstacle: %+v", analyst.StepSpec)
	}
	waitCond(t, 45*time.Second, "partial git admin failure rejects dispatch", func() bool {
		rr := p7Run(fx.e, runID)
		return rr.NeedsHuman && strings.Contains(rr.Reason, "创建每成员 worktree 失败")
	})
	rr := p7Run(fx.e, runID)
	injectMu.Lock()
	gotInjectErr := injectErr
	injectMu.Unlock()
	if gotInjectErr != nil {
		t.Fatalf("failed to inject .git/worktrees obstacle from analyst runner: %v", gotInjectErr)
	}
	if got, rerr := os.ReadFile(adminRoot); rerr != nil || string(got) != "p7d partial-failure admin obstacle\n" {
		t.Fatalf("obstacle .git/worktrees must be the injected file during failed attempt: err=%v content=%q", rerr, string(got))
	}
	if fi, err := os.Stat(backupRoot); err != nil || !fi.IsDir() {
		t.Fatalf("moved admin backup dir must still exist: fi=%v err=%v", fi, err)
	}
	if !strings.Contains(rr.Reason, "git worktree add") {
		t.Fatalf("rejection must carry real git worktree add failure: %q", rr.Reason)
	}
	if rr.PlanRejectedReason != rr.Reason {
		t.Fatalf("partial git failure rejection should own its reason: reason=%q planRejected=%q", rr.Reason, rr.PlanRejectedReason)
	}
	if len(rr.Packages) != 0 || len(rr.PackageOrder) != 0 || len(rr.Steps) != 1 || len(rr.StepOrder) != 1 {
		t.Fatalf("partial git failure must leave zero packages/steps: pkgs=%v steps=%v", rr.PackageOrder, rr.StepOrder)
	}
	if calls := baseRunner.snapshotCalls(); len(calls) != 1 {
		t.Fatalf("partial git failure must launch only analyst (no writer/reviewer): calls=%d", len(calls))
	}
	if _, err := os.Stat(p7MemberWorktreePath(env, "coder.c1")); !os.IsNotExist(err) {
		t.Fatalf("partial git failure must leave no coder.c1 worktree path: err=%v", err)
	}
	if exists, err := worktree.MemberBranchExists(context.Background(), env.repo, "coagents/"+runID+"/coder.c1"); err != nil || exists {
		t.Fatalf("partial git failure must roll back newly-created coder.c1 member branch: exists=%v err=%v", exists, err)
	}
	if evs := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(evs) != 0 {
		t.Fatalf("partial git failure must not emit plan.dispatched: %+v", evs)
	}

	// 移除障碍并恢复原有 admin 目录（init/mission worktree 仍有效），同 run analyst continue 重试。
	if err := os.Remove(adminRoot); err != nil {
		t.Fatalf("remove obstacle file: %v", err)
	}
	if err := os.Rename(backupRoot, adminRoot); err != nil {
		t.Fatalf("restore worktree admin dir: %v", err)
	}
	if got := p7dCountWorktree(t, env.repo, env.initDir); got != 1 {
		t.Fatalf("restored git admin must keep analyst init worktree registered: count=%d", got)
	}
	_ = p7cSubmitAnalystContinue(t, fx.e, runID, "p7d-retry-partial-admin", "恢复 .git/worktrees 后重试有效 plan", env.initDir)
	rr = p7dWaitBothIndependentPending(t, fx.e, runID)
	if rr.NeedsHuman || rr.Reason != "" || rr.PlanRejectedReason != "" {
		t.Fatalf("retry after partial rollback/repair must clear plan-owned rejection: needsHuman=%v reason=%q planRejected=%q", rr.NeedsHuman, rr.Reason, rr.PlanRejectedReason)
	}
	if len(rr.PackageOrder) != 2 || len(rr.Packages) != 2 {
		t.Fatalf("retry after partial rollback must create both packages: %v", rr.PackageOrder)
	}
	for _, member := range []string{"coder.c1", "coder.c2"} {
		if _, err := os.Stat(p7MemberWorktreePath(env, member)); err != nil {
			t.Fatalf("retry must recreate member %s worktree: %v", member, err)
		}
		exists, err := worktree.MemberBranchExists(context.Background(), env.repo, "coagents/"+runID+"/"+member)
		if err != nil || !exists {
			t.Fatalf("retry must recreate member %s branch: exists=%v err=%v", member, exists, err)
		}
	}
	if evs := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(evs) != 1 {
		t.Fatalf("retry after partial failure must emit exactly one plan.dispatched event, got %d", len(evs))
	}
	if evs := p7RunEvents(t, fx.e, runID, "plan.rejected"); len(evs) != 1 {
		t.Fatalf("retry must preserve the single historical plan.rejected event, got %d", len(evs))
	}
}
