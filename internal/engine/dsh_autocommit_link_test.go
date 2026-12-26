package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/dsh"
)

// TestAutoCommitDSHWriterChangesAcceptsLinkedRepoPath 回归审核 I-3：仓库路径经 junction/symlink 访问时
// 合法成员 linked worktree 必须仍能自动提交。两种别名组合都覆盖：
//   - state.Repo 用链接路径，worktree 用链接路径（旧实现 common-dir 字符串比较失败）；
//   - state.Repo 用真实路径，worktree 用链接路径（worktree 路径字符串比较失败）。
func TestAutoCommitDSHWriterChangesAcceptsLinkedRepoPath(t *testing.T) {
	for _, tc := range []struct {
		name          string
		stateUsesReal bool
	}{
		{name: "state_repo_uses_link_path"},
		{name: "state_repo_uses_real_path", stateUsesReal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			realRepo, base := newAutoCommitRepo(t)
			parent := t.TempDir()
			linkRepo := filepath.Join(parent, "repo-link")
			makeAutoCommitLink(t, linkRepo, realRepo)
			wtLink := filepath.Join(linkRepo, ".coagents", "worktrees", autoCommitRunID, autoCommitMember)
			autoGitOK(t, linkRepo, "worktree", "add", "-q", "-b", "coagents/"+autoCommitRunID+"/"+autoCommitMember, wtLink, base)
			autoWrite(t, wtLink, "src/a.txt", "updated via linked repo path\n")

			stateRepo := linkRepo
			if tc.stateUsesReal {
				stateRepo = realRepo
			}
			e := &Engine{}
			st := &RunState{ID: autoCommitRunID, BaseOID: base, Repo: stateRepo, Cwd: stateRepo}
			pkg := &PackageState{ID: "WP-1", Owns: []string{"src/a.txt"}}
			step := &Step{StepSpec: StepSpec{Worktree: wtLink, MemberID: agent.MemberID(autoCommitMember), Driver: dsh.Name}}
			if err := e.autoCommitDSHWriterChanges(st, pkg, step); err != nil {
				t.Fatalf("linked repo path must not be rejected by identity guard: %v", err)
			}
			newHead := strings.TrimSpace(autoGitOK(t, wtLink, "rev-parse", "HEAD"))
			if newHead == base {
				t.Fatal("auto-commit should advance the member worktree HEAD")
			}
			if branch := strings.TrimSpace(autoGitOK(t, wtLink, "symbolic-ref", "--short", "HEAD")); branch != "coagents/"+autoCommitRunID+"/"+autoCommitMember {
				t.Fatalf("auto-commit must land on the member branch, got %q", branch)
			}
			if mainHead := strings.TrimSpace(autoGitOK(t, realRepo, "rev-parse", "refs/heads/main")); mainHead != base {
				t.Fatalf("main branch must not move: got %s want %s", mainHead, base)
			}
			if !strings.Contains(step.Reason, "自动提交") {
				t.Fatalf("auto-commit should leave an audit reason: %q", step.Reason)
			}
		})
	}
}
