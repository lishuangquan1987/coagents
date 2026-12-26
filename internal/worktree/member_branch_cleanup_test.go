package worktree

import (
	"context"
	"strings"
	"testing"
)

// TestMemberBranchHelpersOnlyTouchExactRunMemberBranches 固化 P7d 失败清理所需的安全边界：
// MemberBranchExists 只接受 coagents/<run>/<member>；DeleteMemberBranch 仅删精确成员分支、幂等，
// 绝不删除 mission 分支、用户分支或其它非成员分支。
func TestMemberBranchHelpersOnlyTouchExactRunMemberBranches(t *testing.T) {
	ctx := context.Background()
	repo, base := gitTestRepo(t)
	const runID = "run-branch-cleanup"
	wm, err := NewManager(ctx, repo, runID, base)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	mw, err := wm.CreateMemberWorktreeAt(ctx, "coder.c1", base)
	if err != nil {
		t.Fatalf("CreateMemberWorktreeAt: %v", err)
	}
	exists, err := MemberBranchExists(ctx, repo, mw.Branch)
	if err != nil || !exists {
		t.Fatalf("created member branch should exist: exists=%v err=%v", exists, err)
	}
	if err := CleanupWorktree(ctx, repo, mw.Path, base, true); err != nil {
		t.Fatalf("CleanupWorktree: %v", err)
	}
	// CleanupWorktree 本身不删分支；DeleteMemberBranch 精确删除本次新建成员分支。
	if exists, err := MemberBranchExists(ctx, repo, mw.Branch); err != nil || !exists {
		t.Fatalf("CleanupWorktree should leave branch for explicit safe delete: exists=%v err=%v", exists, err)
	}
	if err := DeleteMemberBranch(ctx, repo, mw.Branch); err != nil {
		t.Fatalf("DeleteMemberBranch created member: %v", err)
	}
	if exists, err := MemberBranchExists(ctx, repo, mw.Branch); err != nil || exists {
		t.Fatalf("deleted member branch should no longer exist: exists=%v err=%v", exists, err)
	}
	// 幂等：分支已不存在时再次删除返回 nil。
	if err := DeleteMemberBranch(ctx, repo, mw.Branch); err != nil {
		t.Fatalf("DeleteMemberBranch should be idempotent when missing: %v", err)
	}

	// mission 分支由 NewManager 创建（或已存在），绝不能删除。
	missionBr, err := MissionBranch(runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := DeleteMemberBranch(ctx, repo, missionBr); err == nil || !strings.Contains(err.Error(), "mission") {
		t.Fatalf("mission branch deletion must be rejected, got %v", err)
	}
	if got := strings.TrimSpace(gitRun(t, repo, "rev-parse", "--verify", "refs/heads/"+missionBr)); got != base {
		t.Fatalf("mission branch must remain at base %s, got %s", base, got)
	}

	// 用户/其它任意分支（即使叫 coagents 前缀但非精确三段成员名）都不得删除。
	gitRun(t, repo, "branch", "feature/user", base)
	gitRun(t, repo, "branch", "coagents/not-a-member", base)
	for _, branch := range []string{"feature/user", "main", "coagents/not-a-member", "coagents/" + runID, "coagents/" + runID + "/coder.c1/extra"} {
		if err := DeleteMemberBranch(ctx, repo, branch); err == nil {
			t.Fatalf("non-member branch %q must be rejected for deletion", branch)
		}
	}
	for _, branch := range []string{"feature/user", "main", "coagents/not-a-member"} {
		if got := strings.TrimSpace(gitRun(t, repo, "rev-parse", "--verify", "refs/heads/"+branch)); got != base {
			t.Fatalf("non-member branch %q must remain intact", branch)
		}
	}
	if _, err := MemberBranchExists(ctx, repo, "feature/user"); err == nil {
		t.Fatalf("MemberBranchExists must reject non-member branch names")
	}
}
