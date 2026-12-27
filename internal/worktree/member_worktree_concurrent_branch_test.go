package worktree

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCreateMemberWorktreeAtConcurrentBranchAppearingAfterPrecheckIsNotDeleted 回归 M-2 的 TOCTOU：
// 预检通过后、本调用取得分支所有权前，外部并发创建了同名成员分支。memberWorktreeCreateBranch 的 git branch
// 失败即所有权未取得，CreateMemberWorktreeAt 必须直接返回且不得进入回滚、不得删除外部分支。
func TestCreateMemberWorktreeAtConcurrentBranchAppearingAfterPrecheckIsNotDeleted(t *testing.T) {
	ctx := context.Background()
	repo, base := gitTestRepo(t)
	const runID = "run-m2-concurrency"
	m, err := NewManager(ctx, repo, runID, base)
	if err != nil {
		t.Fatal(err)
	}
	branch, err := MemberBranch(runID, "coder.c1")
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(m.WorktreesDir, "coder.c1")
	if exists, berr := MemberBranchExists(ctx, repo, branch); berr != nil || exists {
		t.Fatalf("precondition: member branch should be absent before CreateMemberWorktreeAt: exists=%v err=%v", exists, berr)
	}
	origCreate := memberWorktreeCreateBranch
	defer func() { memberWorktreeCreateBranch = origCreate }()
	memberWorktreeCreateBranch = func(callCtx context.Context, repoArg, branchArg, baseArg string) error {
		// 模拟外部并发：预检后、本调用的原子 branch 创建前，同名成员分支已由外部建立。
		if _, err := runGit(callCtx, repoArg, "branch", branchArg, baseArg); err != nil {
			return err
		}
		return origCreate(callCtx, repoArg, branchArg, baseArg)
	}
	if _, err := m.CreateMemberWorktreeAt(ctx, "coder.c1", base); err == nil || !strings.Contains(err.Error(), "创建成员分支") {
		t.Fatalf("branch-ownership create failure must be returned without rollback, got %v", err)
	}
	if exists, berr := MemberBranchExists(ctx, repo, branch); berr != nil || !exists {
		t.Fatalf("external concurrently-created member branch must NOT be deleted by failed CreateMemberWorktreeAt: exists=%v err=%v", exists, berr)
	}
	if got := strings.TrimSpace(gitRun(t, repo, "rev-parse", "--verify", "refs/heads/"+branch)); got != base {
		t.Fatalf("external concurrently-created member branch OID must remain %s, got %s", base, got)
	}
	if _, serr := os.Stat(wt); !os.IsNotExist(serr) {
		t.Fatalf("failed ownership create must not create wtPath %s: err=%v", wt, serr)
	}
}
