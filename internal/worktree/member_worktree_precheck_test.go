package worktree

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCreateMemberWorktreeAtExistingMemberBranchIsRejectedAndKept 固化 M-2 预检契约：
// 既有同名成员分支必须被 MemberBranchExists 明确识别并拒绝，分支 OID 与存在性原样保留、不建 wtPath。
func TestCreateMemberWorktreeAtExistingMemberBranchIsRejectedAndKept(t *testing.T) {
	ctx := context.Background()
	repo, base := gitTestRepo(t)
	const runID = "run-m2-existing-branch"
	m, err := NewManager(ctx, repo, runID, base)
	if err != nil {
		t.Fatal(err)
	}
	branch, err := MemberBranch(runID, "coder.c1")
	if err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "branch", branch, base)
	wt := filepath.Join(m.WorktreesDir, "coder.c1")
	if _, err := m.CreateMemberWorktreeAt(ctx, "coder.c1", base); err == nil || !strings.Contains(err.Error(), "成员分支已存在") {
		t.Fatalf("existing member branch must be rejected without overwriting it, got %v", err)
	}
	if exists, berr := MemberBranchExists(ctx, repo, branch); berr != nil || !exists {
		t.Fatalf("existing member branch must remain: exists=%v err=%v", exists, berr)
	}
	if got := strings.TrimSpace(gitRun(t, repo, "rev-parse", "--verify", "refs/heads/"+branch)); got != base {
		t.Fatalf("existing member branch OID must remain %s, got %s", base, got)
	}
	if _, serr := os.Stat(wt); !os.IsNotExist(serr) {
		t.Fatalf("rejected existing-branch call must not create wtPath %s: err=%v", wt, serr)
	}
}

// TestCreateMemberWorktreeAtBranchPrecheckErrorDoesNotFallThrough 固化 M-2 的预检错误分类：
// MemberBranchExists 的非退出码 1 错误（此处为已取消 ctx 的真实 git 调用失败）必须原样传播，
// 绝不能被当作“分支不存在”继续走到创建/回滚；旧 show-ref 预检查会把任何 error 当不存在。
func TestCreateMemberWorktreeAtBranchPrecheckErrorDoesNotFallThrough(t *testing.T) {
	repo, base := gitTestRepo(t)
	const runID = "run-m2-precheck-error"
	m, err := NewManager(context.Background(), repo, runID, base)
	if err != nil {
		t.Fatal(err)
	}
	branch, err := MemberBranch(runID, "coder.c1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = m.CreateMemberWorktreeAt(ctx, "coder.c1", base)
	if err == nil || !strings.Contains(err.Error(), "检查成员分支") || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("pre-check error must propagate as a member-branch existence failure, got %v", err)
	}
	if exists, berr := MemberBranchExists(context.Background(), repo, branch); berr != nil || exists {
		t.Fatalf("failed pre-check must not create a member branch: exists=%v err=%v", exists, berr)
	}
	wt := filepath.Join(m.WorktreesDir, "coder.c1")
	if _, serr := os.Stat(wt); !os.IsNotExist(serr) {
		t.Fatalf("failed pre-check must not create wtPath %s: err=%v", wt, serr)
	}
}
