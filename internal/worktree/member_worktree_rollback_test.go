package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func worktreeAdminNames(t *testing.T, repo string) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(repo, ".git", "worktrees"))
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]bool{}
		}
		t.Fatalf("read worktree admin dir: %v", err)
	}
	names := make(map[string]bool, len(entries))
	for _, e := range entries {
		names[e.Name()] = true
	}
	return names
}

func sameWorktreeAdminNames(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for name := range a {
		if !b[name] {
			return false
		}
	}
	return true
}

func assertMemberWorktreeAtBase(t *testing.T, repo, wt string, w MemberWorktree, base, wantBranch string) {
	t.Helper()
	if fi, err := os.Stat(wt); err != nil || !fi.IsDir() {
		t.Fatalf("member worktree path %s missing/not dir: %v", wt, err)
	}
	if w.MemberID != "coder.c1" || w.Branch != wantBranch || w.Path != wt || w.BaseOID != base {
		t.Fatalf("member worktree metadata mismatch: %+v", w)
	}
	if got := strings.TrimSpace(gitRun(t, wt, "rev-parse", "HEAD")); got != base {
		t.Fatalf("member worktree HEAD must equal base %s, got %s", base, got)
	}
	if got := strings.TrimSpace(gitRun(t, wt, "branch", "--show-current")); got != w.Branch {
		t.Fatalf("member worktree must be on branch %s, got %q", w.Branch, got)
	}
	if got := strings.TrimSpace(gitRun(t, repo, "rev-parse", "--verify", "refs/heads/"+w.Branch)); got != base {
		t.Fatalf("member branch %s must point to base %s, got %s", w.Branch, base, got)
	}
}

// TestCreateMemberWorktreeAtNaturalAdminObstacleRollsBackBranchAndRetries 用真实 git 行为复现审核 I-1 自然探针：
// 把 .git/worktrees 预置为普通文件后，git worktree add -b 在创建成员分支之后失败（path/admin 未建成）。
// CreateMemberWorktreeAt 必须返回真实 git 错误、回滚本次新建精确成员分支、保留既有用户分支与障碍文件本身；
// 移除障碍后同 run 重试成功，branch/path/HEAD=base 正确，且不残留其它 admin 条目。
func TestCreateMemberWorktreeAtNaturalAdminObstacleRollsBackBranchAndRetries(t *testing.T) {
	ctx := context.Background()
	repo, base := gitTestRepo(t)
	const runID = "run-rollback-natural"
	m, err := NewManager(ctx, repo, runID, base)
	if err != nil {
		t.Fatal(err)
	}
	const branch = "coagents/run-rollback-natural/coder.c1"
	wt := filepath.Join(m.WorktreesDir, "coder.c1")
	gitRun(t, repo, "branch", "feature/user", base)
	adminRoot := filepath.Join(repo, ".git", "worktrees")
	if _, err := os.Stat(adminRoot); !os.IsNotExist(err) {
		t.Fatalf("precondition: .git/worktrees should not exist before first worktree admin creation: err=%v", err)
	}
	const obstacle = "preexisting-worktrees-root-obstacle\n"
	if err := os.WriteFile(adminRoot, []byte(obstacle), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateMemberWorktreeAt(ctx, "coder.c1", base); err == nil {
		t.Fatal("CreateMemberWorktreeAt must fail when .git/worktrees is a regular file")
	} else if !strings.Contains(err.Error(), "git worktree add") {
		t.Fatalf("failure must retain real git worktree add error: %v", err)
	}
	if exists, berr := MemberBranchExists(ctx, repo, branch); berr != nil || exists {
		t.Fatalf("failed creation must roll back this call's member branch %s: exists=%v err=%v", branch, exists, berr)
	}
	if _, serr := os.Stat(wt); !os.IsNotExist(serr) {
		t.Fatalf("failed creation must leave no worktree path %s: err=%v", wt, serr)
	}
	if fi, serr := os.Stat(adminRoot); serr != nil || fi.IsDir() {
		t.Fatalf("pre-existing obstacle file .git/worktrees must stay a file: stat=%v err=%v", fi, serr)
	}
	if got, rerr := os.ReadFile(adminRoot); rerr != nil || string(got) != obstacle {
		t.Fatalf("pre-existing obstacle content must remain untouched: err=%v content=%q", rerr, string(got))
	}
	if got := strings.TrimSpace(gitRun(t, repo, "rev-parse", "--verify", "refs/heads/feature/user")); got != base {
		t.Fatalf("pre-existing user branch must remain at base, got %s", got)
	}

	if err := os.Remove(adminRoot); err != nil {
		t.Fatalf("remove obstacle: %v", err)
	}
	w, err := m.CreateMemberWorktreeAt(ctx, "coder.c1", base)
	if err != nil {
		t.Fatalf("retry after obstacle removal must succeed: %v", err)
	}
	assertMemberWorktreeAtBase(t, repo, wt, w, base, branch)
	names := worktreeAdminNames(t, repo)
	if len(names) != 1 {
		t.Fatalf("successful retry must leave exactly one fresh admin entry (no stale suffix entries), got %v", names)
	}
	if got := strings.TrimSpace(gitRun(t, repo, "rev-parse", "--verify", "refs/heads/feature/user")); got != base {
		t.Fatalf("pre-existing user branch must remain at base after retry, got %s", got)
	}
}

// TestCreateMemberWorktreeAtPartialCreationRollsBackBranchPathAdmin 注入“真实 git worktree add 已完整创建
// branch/path/admin 但报告失败”的部分失败：回滚必须清掉本次新建的三类残留，既有其它 worktree 与用户分支不动；
// 重试成功且不遗留额外后缀 admin 条目。
func TestCreateMemberWorktreeAtPartialCreationRollsBackBranchPathAdmin(t *testing.T) {
	ctx := context.Background()
	repo, base := gitTestRepo(t)
	const runID = "run-rollback-partial"
	m, err := NewManager(ctx, repo, runID, base)
	if err != nil {
		t.Fatal(err)
	}
	const branch = "coagents/run-rollback-partial/coder.c1"
	wt := filepath.Join(m.WorktreesDir, "coder.c1")
	gitRun(t, repo, "branch", "feature/user", base)
	otherWt := filepath.Join(t.TempDir(), "other-existing-worktree")
	gitRun(t, repo, "worktree", "add", "-b", "feature/other", otherWt, base)
	otherHead := strings.TrimSpace(gitRun(t, otherWt, "rev-parse", "HEAD"))
	adminBefore := worktreeAdminNames(t, repo)
	if len(adminBefore) == 0 {
		t.Fatal("precondition: existing other worktree should have an admin entry")
	}
	origAdd := memberWorktreeAdd
	defer func() { memberWorktreeAdd = origAdd }()
	memberWorktreeAdd = func(callCtx context.Context, repoArg, wtArg, branchArg, baseArg string) error {
		if _, err := runGit(callCtx, repoArg, "worktree", "add", "-b", branchArg, wtArg, baseArg); err != nil {
			return err
		}
		return errors.New("injected partial worktree creation failure after real git add")
	}
	_, err = m.CreateMemberWorktreeAt(ctx, "coder.c1", base)
	memberWorktreeAdd = origAdd
	if err == nil || !strings.Contains(err.Error(), "injected partial worktree creation failure") {
		t.Fatalf("partial creation must return original injected error, got %v", err)
	}
	if exists, berr := MemberBranchExists(ctx, repo, branch); berr != nil || exists {
		t.Fatalf("partial creation rollback must delete newly created branch %s: exists=%v err=%v", branch, exists, berr)
	}
	if _, serr := os.Stat(wt); !os.IsNotExist(serr) {
		t.Fatalf("partial creation rollback must remove newly created worktree path %s: err=%v", wt, serr)
	}
	adminAfter := worktreeAdminNames(t, repo)
	if !sameWorktreeAdminNames(adminBefore, adminAfter) {
		t.Fatalf("partial creation rollback must leave admin entries exactly as before: before=%v after=%v", adminBefore, adminAfter)
	}
	if got := strings.TrimSpace(gitRun(t, otherWt, "rev-parse", "HEAD")); got != otherHead || got != base {
		t.Fatalf("existing other worktree must remain untouched: HEAD=%s want=%s base=%s", got, otherHead, base)
	}
	if got := strings.TrimSpace(gitRun(t, otherWt, "branch", "--show-current")); got != "feature/other" {
		t.Fatalf("existing other worktree branch must remain feature/other, got %q", got)
	}
	if got := strings.TrimSpace(gitRun(t, repo, "rev-parse", "--verify", "refs/heads/feature/user")); got != base {
		t.Fatalf("pre-existing user branch must remain at base, got %s", got)
	}
	if got := strings.TrimSpace(gitRun(t, repo, "rev-parse", "--verify", "refs/heads/coagents/run-rollback-partial/mission")); got != base {
		t.Fatalf("mission branch must remain at base, got %s", got)
	}

	w, err := m.CreateMemberWorktreeAt(ctx, "coder.c1", base)
	if err != nil {
		t.Fatalf("retry after successful rollback must succeed: %v", err)
	}
	assertMemberWorktreeAtBase(t, repo, wt, w, base, branch)
	adminRetry := worktreeAdminNames(t, repo)
	if len(adminRetry) != len(adminBefore)+1 {
		t.Fatalf("retry must add exactly one admin entry without stale suffix entries: before=%v after=%v", adminBefore, adminRetry)
	}
	for name := range adminBefore {
		if !adminRetry[name] {
			t.Fatalf("existing worktree admin entry %s must remain after retry: before=%v after=%v", name, adminBefore, adminRetry)
		}
	}
	if got := strings.TrimSpace(gitRun(t, otherWt, "rev-parse", "HEAD")); got != otherHead {
		t.Fatalf("existing other worktree must remain untouched after retry: HEAD=%s want=%s", got, otherHead)
	}
}

// TestCreateMemberWorktreeAtRollbackFailureKeepsOriginalAndReportsLeftover 验证 rollback 本身失败时绝不掩盖
// 原始 worktree add 错误：返回 error 同时包含原失败、回滚失败与真实遗留（此处成员分支无法删除）；残留分支保留
// 供上层如实记录，绝不臆造清理成功。
func TestCreateMemberWorktreeAtRollbackFailureKeepsOriginalAndReportsLeftover(t *testing.T) {
	ctx := context.Background()
	repo, base := gitTestRepo(t)
	const runID = "run-rollback-fail"
	m, err := NewManager(ctx, repo, runID, base)
	if err != nil {
		t.Fatal(err)
	}
	const branch = "coagents/run-rollback-fail/coder.c1"
	wt := filepath.Join(m.WorktreesDir, "coder.c1")
	origAdd := memberWorktreeAdd
	origRollback := memberWorktreeRollbackGit
	defer func() {
		memberWorktreeAdd = origAdd
		memberWorktreeRollbackGit = origRollback
	}()
	memberWorktreeAdd = func(callCtx context.Context, repoArg, wtArg, branchArg, baseArg string) error {
		if _, err := runGit(callCtx, repoArg, "worktree", "add", "-b", branchArg, wtArg, baseArg); err != nil {
			return err
		}
		return errors.New("injected primary worktree add failure after real git add")
	}
	memberWorktreeRollbackGit = func(context.Context, string, ...string) (string, error) {
		return "", errors.New("injected rollback git failure")
	}
	_, err = m.CreateMemberWorktreeAt(ctx, "coder.c1", base)
	memberWorktreeAdd = origAdd
	memberWorktreeRollbackGit = origRollback
	if err == nil {
		t.Fatal("rollback failure must still return error")
	}
	for _, want := range []string{
		"injected primary worktree add failure after real git add",
		"回滚本次新建成员 worktree/branch 失败",
		"injected rollback git failure",
		branch,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("rollback-failure error must retain %q: %v", want, err)
		}
	}
	if exists, berr := MemberBranchExists(ctx, repo, branch); berr != nil || !exists {
		t.Fatalf("rollback git failure must leave newly-created branch present for truthful reporting: exists=%v err=%v", exists, berr)
	}
	if _, serr := os.Stat(wt); !os.IsNotExist(serr) {
		t.Fatalf("rollback git failure may still clean worktree path via fallback, path should be absent: err=%v", serr)
	}
	// 清理测试残留，避免影响该临时仓库后续使用。
	gitRun(t, repo, "branch", "-D", branch)
}
