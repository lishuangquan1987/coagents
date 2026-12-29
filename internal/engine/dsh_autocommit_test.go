package engine

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/dsh"
)

func newAutoCommitRepo(t *testing.T) (dir, base string) {
	t.Helper()
	dir = t.TempDir()
	autoGitOK(t, dir, "init", "-q", "-b", "main")
	autoWrite(t, dir, "README.md", "base readme\n")
	autoWrite(t, dir, "src/a.txt", "base a\n")
	autoGitOK(t, dir, "add", "-A")
	autoGitOK(t, dir, "commit", "-q", "-m", "base")
	base = strings.TrimSpace(autoGitOK(t, dir, "rev-parse", "HEAD"))
	if base == "" {
		t.Fatal("base OID empty")
	}
	return dir, base
}

const (
	autoCommitRunID  = "ws-1-run-1"
	autoCommitMember = "coder.coder"
)

// newAutoCommitMemberWorktree 在仓库内创建真实成员链接 worktree（与产品 worktree.Manager 路径/分支约定一致）。
func newAutoCommitMemberWorktree(t *testing.T) (repo, base, wt string) {
	t.Helper()
	repo, base = newAutoCommitRepo(t)
	wt = filepath.Join(repo, ".coagents", "worktrees", autoCommitRunID, autoCommitMember)
	autoGitOK(t, repo, "worktree", "add", "-q", "-b", "coagents/"+autoCommitRunID+"/"+autoCommitMember, wt, base)
	return repo, base, wt
}

func TestAutoCommitDSHWriterChangesCommitsOnlyOwnedFiles(t *testing.T) {
	dir, base := newAutoCommitRepo(t)
	autoWrite(t, dir, "src/a.txt", "updated a\n")
	autoWrite(t, dir, "src/new.txt", "new file\n")
	autoWrite(t, dir, ".coagents/outbox/coder.coder/report.md", "report\n")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	committed, sha, err := autoCommitDSHWriterChanges(ctx, base, dir, "WP-1", []string{"src/a.txt", "src/new.txt"})
	if err != nil || !committed || sha == "" || sha == base {
		t.Fatalf("auto-commit should succeed: committed=%v sha=%q err=%v", committed, sha, err)
	}
	if head := strings.TrimSpace(autoGitOK(t, dir, "rev-parse", "HEAD")); head != sha {
		t.Fatalf("HEAD=%s want %s", head, sha)
	}
	names := strings.Fields(autoGitOK(t, dir, "show", "--name-only", "--format=", "HEAD"))
	if len(names) != 2 || names[0] != "src/a.txt" || names[1] != "src/new.txt" {
		t.Fatalf("auto commit must contain exactly the two owned files: %v", names)
	}
	msg := autoGitOK(t, dir, "log", "-1", "--format=%B")
	if !strings.Contains(msg, "WP-1") || !strings.Contains(msg, "auto-committed by coagents engine") {
		t.Fatalf("auto commit message must carry WP id and disclose engine auto-commit: %q", msg)
	}
	status := autoGitOK(t, dir, "status", "--porcelain")
	if strings.Contains(status, "src/") {
		t.Fatalf("owned files must be clean after auto-commit; status=%q", status)
	}
	if !strings.Contains(status, ".coagents") {
		t.Fatalf(".coagents must stay uncommitted (outside candidate); status=%q", status)
	}
	committed2, _, err := autoCommitDSHWriterChanges(ctx, base, dir, "WP-1", []string{"src/a.txt", "src/new.txt"})
	if err != nil || committed2 {
		t.Fatalf("second call after commit must be a no-op: committed=%v err=%v", committed2, err)
	}
}

func TestAutoCommitDSHWriterChangesRejectsOutOfOwns(t *testing.T) {
	dir, base := newAutoCommitRepo(t)
	autoWrite(t, dir, "src/a.txt", "updated a\n")
	autoWrite(t, dir, "README.md", "out-of-owns change\n")
	ctx := context.Background()
	committed, sha, err := autoCommitDSHWriterChanges(ctx, base, dir, "WP-1", []string{"src/a.txt"})
	if err == nil || committed || sha != "" {
		t.Fatalf("out-of-owns change must be rejected: committed=%v sha=%q err=%v", committed, sha, err)
	}
	if !strings.Contains(err.Error(), "owns 外") || !strings.Contains(err.Error(), "README.md") {
		t.Fatalf("error must name out-of-owns path: %v", err)
	}
	if head := strings.TrimSpace(autoGitOK(t, dir, "rev-parse", "HEAD")); head != base {
		t.Fatalf("rejected auto-commit must not move HEAD: got %s want %s", head, base)
	}
	status := autoGitOK(t, dir, "status", "--porcelain")
	if !strings.Contains(status, "src/a.txt") || !strings.Contains(status, "README.md") {
		t.Fatalf("rejected auto-commit must leave both changes uncommitted for audit: %q", status)
	}
	if staged := autoGitOK(t, dir, "diff", "--cached", "--name-only"); staged != "" {
		t.Fatalf("rejected auto-commit must not stage files: %q", staged)
	}
}

func TestAutoCommitDSHWriterChangesCleanNoopAndCommitsOnTopOfModelCommit(t *testing.T) {
	dir, base := newAutoCommitRepo(t)
	ctx := context.Background()
	if committed, _, err := autoCommitDSHWriterChanges(ctx, base, dir, "WP-1", []string{"src/a.txt"}); err != nil || committed {
		t.Fatalf("clean tree must be a no-op: committed=%v err=%v", committed, err)
	}
	autoWrite(t, dir, "src/a.txt", "committed by model\n")
	autoGitOK(t, dir, "add", "-A")
	autoGitOK(t, dir, "commit", "-q", "-m", "WP-1 coder commit")
	modelHead := strings.TrimSpace(autoGitOK(t, dir, "rev-parse", "HEAD"))
	autoWrite(t, dir, "src/a.txt", "later uncommitted change\n")
	committed, sha, err := autoCommitDSHWriterChanges(ctx, base, dir, "WP-1", []string{"src/a.txt"})
	if err != nil || !committed || sha == "" || sha == modelHead {
		t.Fatalf("owned dirty changes after a model commit must be auto-committed on top of HEAD: committed=%v sha=%q err=%v", committed, sha, err)
	}
	history := strings.Fields(autoGitOK(t, dir, "rev-list", "HEAD"))
	if len(history) != 3 || history[0] != sha || history[1] != modelHead || history[2] != base {
		t.Fatalf("auto-commit must add one commit on top of the model commit, preserving base history: %v", history)
	}
	if got := strings.TrimSpace(autoGitOK(t, dir, "show", "HEAD:src/a.txt")); got != "later uncommitted change" {
		t.Fatalf("auto-commit must capture the later owned change: %q", got)
	}
	if status := autoGitOK(t, dir, "status", "--porcelain"); strings.Contains(status, "src/a.txt") {
		t.Fatalf("owned change should be clean after auto-commit, status=%q", status)
	}

	// 模型已自行提交后，若后续脏改动越出 owns，仍必须拒绝，不得在候选之上掩盖越界。
	autoWrite(t, dir, "README.md", "out-of-owns later change\n")
	committed2, _, err2 := autoCommitDSHWriterChanges(ctx, base, dir, "WP-1", []string{"src/a.txt"})
	if err2 == nil || committed2 || !strings.Contains(err2.Error(), "README.md") {
		t.Fatalf("out-of-owns dirty change after model commit must be rejected: committed=%v err=%v", committed2, err2)
	}
	if head := strings.TrimSpace(autoGitOK(t, dir, "rev-parse", "HEAD")); head != sha {
		t.Fatalf("rejected auto-commit must not move HEAD: got %s want %s", head, sha)
	}
	if status := autoGitOK(t, dir, "status", "--porcelain"); !strings.Contains(status, "README.md") {
		t.Fatalf("rejected out-of-owns change must remain visible for audit, status=%q", status)
	}
}

func TestAutoCommitDSHWriterChangesCommitsReworkOnTopOfCandidate(t *testing.T) {
	repo, base, wt := newAutoCommitMemberWorktree(t)
	autoWrite(t, wt, "src/a.txt", "candidate one\n")
	committed, cand, err := autoCommitDSHWriterChanges(context.Background(), base, wt, "WP-1", []string{"src/a.txt"})
	if err != nil || !committed || cand == base {
		t.Fatalf("initial candidate auto-commit failed: committed=%v cand=%q err=%v", committed, cand, err)
	}
	// rework 在候选 HEAD（非 run base）之上再次修改同一 owns 文件：必须允许并追加提交。
	autoWrite(t, wt, "src/a.txt", "candidate two after rework\n")
	committed2, reworkSHA, err := autoCommitDSHWriterChanges(context.Background(), base, wt, "WP-1", []string{"src/a.txt"})
	if err != nil || !committed2 || reworkSHA == "" || reworkSHA == cand {
		t.Fatalf("rework on top of candidate HEAD must be auto-committed: committed=%v sha=%q err=%v", committed2, reworkSHA, err)
	}
	history := strings.Fields(autoGitOK(t, wt, "rev-list", "HEAD"))
	if len(history) != 3 || history[0] != reworkSHA || history[1] != cand || history[2] != base {
		t.Fatalf("rework must add one commit on top of the candidate, preserving base: %v", history)
	}
	names := strings.Fields(autoGitOK(t, wt, "show", "--name-only", "--format=", "HEAD"))
	if len(names) != 1 || names[0] != "src/a.txt" {
		t.Fatalf("rework commit must contain exactly the owned file: %v", names)
	}
	if got := strings.TrimSpace(autoGitOK(t, wt, "show", "HEAD:src/a.txt")); got != "candidate two after rework" {
		t.Fatalf("rework commit content mismatch: %q", got)
	}
	if mainHead := strings.TrimSpace(autoGitOK(t, repo, "rev-parse", "refs/heads/main")); mainHead != base {
		t.Fatalf("main branch must not move across rework auto-commits: got %s want %s", mainHead, base)
	}
}

func TestAutoCommitDSHWriterChangesCommitsSecondPackageOnTopOfFirst(t *testing.T) {
	repo, base, wt := newAutoCommitMemberWorktree(t)
	autoWrite(t, wt, "src/a.txt", "package one\n")
	committed1, firstSHA, err := autoCommitDSHWriterChanges(context.Background(), base, wt, "WP-1", []string{"src/a.txt"})
	if err != nil || !committed1 || firstSHA == base {
		t.Fatalf("first package auto-commit failed: committed=%v sha=%q err=%v", committed1, firstSHA, err)
	}
	// 同成员第二包（depends 满足后）在共享 worktree 的候选 HEAD 之上写自己的 owns。
	autoWrite(t, wt, "src/b.txt", "package two\n")
	committed2, secondSHA, err := autoCommitDSHWriterChanges(context.Background(), base, wt, "WP-2", []string{"src/b.txt"})
	if err != nil || !committed2 || secondSHA == "" || secondSHA == firstSHA {
		t.Fatalf("second package on shared worktree must be auto-committed on top of first candidate: committed=%v sha=%q err=%v", committed2, secondSHA, err)
	}
	history := strings.Fields(autoGitOK(t, wt, "rev-list", "HEAD"))
	if len(history) != 3 || history[0] != secondSHA || history[1] != firstSHA || history[2] != base {
		t.Fatalf("second package must add one commit on top of the first candidate: %v", history)
	}
	names := strings.Fields(autoGitOK(t, wt, "show", "--name-only", "--format=", "HEAD"))
	if len(names) != 1 || names[0] != "src/b.txt" {
		t.Fatalf("second package commit must contain only its owns (not prior package files): %v", names)
	}
	if status := autoGitOK(t, wt, "status", "--porcelain"); status != "" {
		t.Fatalf("member worktree should be clean after both auto-commits: %q", status)
	}
	if mainHead := strings.TrimSpace(autoGitOK(t, repo, "rev-parse", "refs/heads/main")); mainHead != base {
		t.Fatalf("main branch must not move across same-member multi-package auto-commits: got %s want %s", mainHead, base)
	}
}

func TestAutoCommitDSHWriterChangesSecondPackageRejectsPriorDirtyOutsideOwns(t *testing.T) {
	repo, base, wt := newAutoCommitMemberWorktree(t)
	autoWrite(t, wt, "src/a.txt", "package one\n")
	_, firstSHA, err := autoCommitDSHWriterChanges(context.Background(), base, wt, "WP-1", []string{"src/a.txt"})
	if err != nil {
		t.Fatalf("first package auto-commit failed: %v", err)
	}
	autoWrite(t, wt, "README.md", "leftover dirty from prior work outside second owns\n")
	autoWrite(t, wt, "src/b.txt", "package two\n")
	committed, _, err := autoCommitDSHWriterChanges(context.Background(), base, wt, "WP-2", []string{"src/b.txt"})
	if err == nil || committed || !strings.Contains(err.Error(), "README.md") {
		t.Fatalf("second package must reject prior dirty files outside its owns: committed=%v err=%v", committed, err)
	}
	if head := strings.TrimSpace(autoGitOK(t, wt, "rev-parse", "HEAD")); head != firstSHA {
		t.Fatalf("rejected second-package auto-commit must not move HEAD: got %s want %s", head, firstSHA)
	}
	if status := autoGitOK(t, wt, "status", "--porcelain"); !strings.Contains(status, "README.md") || !strings.Contains(status, "src/b.txt") {
		t.Fatalf("rejected changes must remain visible for audit, status=%q", status)
	}
	if mainHead := strings.TrimSpace(autoGitOK(t, repo, "rev-parse", "refs/heads/main")); mainHead != base {
		t.Fatalf("main branch must not move on rejected auto-commit: got %s want %s", mainHead, base)
	}
}

func TestAutoCommitDSHWriterChangesRejectsUnrelatedHistory(t *testing.T) {
	_, base, wt := newAutoCommitMemberWorktree(t)
	autoGitOK(t, wt, "checkout", "-q", "--orphan", "orphan-branch")
	autoWrite(t, wt, "src/a.txt", "orphan history\n")
	autoGitOK(t, wt, "add", "-A")
	autoGitOK(t, wt, "commit", "-q", "-m", "orphan commit")
	orphanHead := strings.TrimSpace(autoGitOK(t, wt, "rev-parse", "HEAD"))
	autoWrite(t, wt, "src/a.txt", "change after orphan\n")
	committed, _, err := autoCommitDSHWriterChanges(context.Background(), base, wt, "WP-1", []string{"src/a.txt"})
	if err == nil || committed || !strings.Contains(err.Error(), "不是本次运行 base 的后代") {
		t.Fatalf("auto-commit must reject a member branch not descended from run base: committed=%v err=%v", committed, err)
	}
	if head := strings.TrimSpace(autoGitOK(t, wt, "rev-parse", "HEAD")); head != orphanHead {
		t.Fatalf("rejected unrelated history must not move HEAD: got %s want %s", head, orphanHead)
	}
	if status := autoGitOK(t, wt, "status", "--porcelain"); !strings.Contains(status, "src/a.txt") {
		t.Fatalf("rejected change must remain visible for audit, status=%q", status)
	}
}

// TestAutoCommitDSHWriterChangesRejectsStagedHiddenOutsideContent 复现审核 I-1 的首个场景：
// 已暂存 owns 外 README 后把工作树 README 还原成 base，只检查 worktree diff 会漏掉暂存内容而整索引提交。
func TestAutoCommitDSHWriterChangesRejectsStagedHiddenOutsideContent(t *testing.T) {
	dir, base := newAutoCommitRepo(t)
	autoWrite(t, dir, "README.md", "OUT-OF-OWNS STAGED SECRET\n")
	autoGitOK(t, dir, "add", "README.md")
	autoWrite(t, dir, "README.md", "base readme\n") // 工作树还原，暂存区仍保留越界内容
	autoWrite(t, dir, "src/a.txt", "updated a\n")
	committed, sha, err := autoCommitDSHWriterChanges(context.Background(), base, dir, "WP-1", []string{"src/a.txt"})
	if err == nil || committed || sha != "" {
		t.Fatalf("staged outside content hidden from worktree diff must be rejected: committed=%v sha=%q err=%v", committed, sha, err)
	}
	if !strings.Contains(err.Error(), "索引") || !strings.Contains(err.Error(), "README.md") {
		t.Fatalf("error must name the staged out-of-owns path: %v", err)
	}
	if head := strings.TrimSpace(autoGitOK(t, dir, "rev-parse", "HEAD")); head != base {
		t.Fatalf("rejected auto-commit must not move HEAD: got %s want %s", head, base)
	}
	if got := strings.TrimSpace(autoGitOK(t, dir, "show", "HEAD:README.md")); got != "base readme" {
		t.Fatalf("HEAD README must stay base content: %q", got)
	}
	if got := autoGitOK(t, dir, "show", ":README.md"); !strings.Contains(got, "OUT-OF-OWNS STAGED SECRET") {
		t.Fatalf("staged outside content should remain untouched in index for audit: %q", got)
	}
}

// TestAutoCommitDSHWriterChangesRejectsStagedOutsideToInsideRename 复现审核 I-1 的 rename 场景：
// 禁止 rename detection 后，README.md -> src/moved.txt 会同时列出 owns 外源路径 README.md 并被拒绝。
func TestAutoCommitDSHWriterChangesRejectsStagedOutsideToInsideRename(t *testing.T) {
	dir, base := newAutoCommitRepo(t)
	autoGitOK(t, dir, "mv", "README.md", "src/moved.txt")
	committed, sha, err := autoCommitDSHWriterChanges(context.Background(), base, dir, "WP-1", []string{"src/a.txt", "src/moved.txt"})
	if err == nil || committed || sha != "" {
		t.Fatalf("outside-to-inside rename must be rejected: committed=%v sha=%q err=%v", committed, sha, err)
	}
	if !strings.Contains(err.Error(), "README.md") {
		t.Fatalf("error must name the rename source outside owns: %v", err)
	}
	if head := strings.TrimSpace(autoGitOK(t, dir, "rev-parse", "HEAD")); head != base {
		t.Fatalf("rejected auto-commit must not move HEAD: got %s want %s", head, base)
	}
	if status := autoGitOK(t, dir, "status", "--porcelain"); !strings.Contains(status, "README.md") || !strings.Contains(status, "src/moved.txt") {
		t.Fatalf("rejected rename must remain in place for audit: %q", status)
	}
}

func TestAutoCommitDSHWriterChangesRejectsStagedCoagentsPath(t *testing.T) {
	dir, base := newAutoCommitRepo(t)
	autoWrite(t, dir, ".coagents/secret.txt", "engine managed\n")
	autoGitOK(t, dir, "add", ".coagents/secret.txt")
	autoWrite(t, dir, "src/a.txt", "updated a\n")
	committed, sha, err := autoCommitDSHWriterChanges(context.Background(), base, dir, "WP-1", []string{"src/a.txt"})
	if err == nil || committed || sha != "" {
		t.Fatalf("staged .coagents path must be rejected: committed=%v sha=%q err=%v", committed, sha, err)
	}
	if !strings.Contains(err.Error(), "索引含暂存") || !strings.Contains(err.Error(), ".coagents") {
		t.Fatalf("error must name the staged .coagents path: %v", err)
	}
	if head := strings.TrimSpace(autoGitOK(t, dir, "rev-parse", "HEAD")); head != base {
		t.Fatalf("rejected auto-commit must not move HEAD: got %s want %s", head, base)
	}
}

// TestAutoCommitWriterChangesUnsupportedDriverNoopAndDSHCommits 验证 wrapper：
// 非授权驱动（acp-codex）no-op；DSH 写者在真实成员 worktree 上提交；main 仓库 HEAD 不动。
func TestAutoCommitWriterChangesUnsupportedDriverNoopAndDSHCommits(t *testing.T) {
	repo, base, wt := newAutoCommitMemberWorktree(t)
	autoWrite(t, wt, "src/a.txt", "updated a\n")
	e := &Engine{}
	st := &RunState{ID: autoCommitRunID, BaseOID: base, Repo: repo, Cwd: repo}
	pkg := &PackageState{ID: "WP-1", Owns: []string{"src/a.txt"}}
	step := &Step{StepSpec: StepSpec{Worktree: wt, MemberID: agent.MemberID(autoCommitMember), Driver: "acp-codex"}}
	if err := e.autoCommitWriterChanges(st, pkg, step); err != nil {
		t.Fatalf("non-DSH driver method must be no-op: %v", err)
	}
	if head := strings.TrimSpace(autoGitOK(t, wt, "rev-parse", "HEAD")); head != base {
		t.Fatalf("non-DSH step must not be auto-committed: HEAD=%s base=%s", head, base)
	}
	step.Driver = dsh.Name
	if err := e.autoCommitWriterChanges(st, pkg, step); err != nil {
		t.Fatalf("DSH writer auto-commit failed: %v", err)
	}
	newHead := strings.TrimSpace(autoGitOK(t, wt, "rev-parse", "HEAD"))
	if newHead == base {
		t.Fatal("DSH writer should have been auto-committed")
	}
	if branch := strings.TrimSpace(autoGitOK(t, wt, "symbolic-ref", "--short", "HEAD")); branch != "coagents/"+autoCommitRunID+"/"+autoCommitMember {
		t.Fatalf("auto-commit must land on the member branch: %q", branch)
	}
	if mainHead := strings.TrimSpace(autoGitOK(t, repo, "rev-parse", "refs/heads/main")); mainHead != base {
		t.Fatalf("main branch must not move when auto-committing a member worktree: main=%s base=%s", mainHead, base)
	}
	if !strings.Contains(step.Reason, "自动提交") {
		t.Fatalf("auto-commit should leave an audit reason on the step: %q", step.Reason)
	}
}

// TestAutoCommitDSHWriterChangesRejectsRepoRoot 复现审核 I-2：legacy 仓库根（main 分支）不得被自动提交推进。
func TestAutoCommitDSHWriterChangesRejectsRepoRoot(t *testing.T) {
	repo, base := newAutoCommitRepo(t)
	autoWrite(t, repo, "src/a.txt", "updated a\n")
	e := &Engine{}
	st := &RunState{ID: autoCommitRunID, BaseOID: base, Repo: repo, Cwd: repo}
	pkg := &PackageState{ID: "WP-1", Owns: []string{"src/a.txt"}}
	step := &Step{StepSpec: StepSpec{Worktree: repo, Cwd: repo, MemberID: agent.MemberID(autoCommitMember), Driver: dsh.Name}}
	err := e.autoCommitWriterChanges(st, pkg, step)
	if err == nil {
		t.Fatal("repo root on main branch must be rejected, not auto-committed")
	}
	if !strings.Contains(err.Error(), "安全检查失败") || !strings.Contains(err.Error(), "不是本次成员 worktree") {
		t.Fatalf("error must explain the member worktree identity mismatch: %v", err)
	}
	if head := strings.TrimSpace(autoGitOK(t, repo, "rev-parse", "HEAD")); head != base {
		t.Fatalf("main HEAD must stay at base: got %s want %s", head, base)
	}
	if status := autoGitOK(t, repo, "status", "--porcelain"); !strings.Contains(status, "src/a.txt") {
		t.Fatalf("rejected change must remain uncommitted for human audit: %q", status)
	}
	if strings.Contains(step.Reason, "自动提交") {
		t.Fatalf("rejected step must not claim auto-commit: %q", step.Reason)
	}
}

// TestAutoCommitDSHWriterChangesLegacyRepoRootNoopWhenNoCommitNeeded 覆盖审核 M-2：
// legacy 仓库根（非成员 worktree）若 clean 或模型已自行提交（HEAD 已前进），Engine 无需代提交，
// 必须保持原 no-op 行为，不因新身份 guard 把既有流程转成 needs-human；有脏改动时仍拒绝（上测）。
func TestAutoCommitDSHWriterChangesLegacyRepoRootNoopWhenNoCommitNeeded(t *testing.T) {
	t.Run("clean_tree", func(t *testing.T) {
		repo, base := newAutoCommitRepo(t)
		e := &Engine{}
		st := &RunState{ID: autoCommitRunID, BaseOID: base, Repo: repo, Cwd: repo}
		pkg := &PackageState{ID: "WP-1", Owns: []string{"src/a.txt"}}
		step := &Step{StepSpec: StepSpec{Worktree: repo, Cwd: repo, MemberID: agent.MemberID(autoCommitMember), Driver: dsh.Name}}
		if err := e.autoCommitWriterChanges(st, pkg, step); err != nil {
			t.Fatalf("legacy clean tree needs no auto-commit and must remain a no-op: %v", err)
		}
		if head := strings.TrimSpace(autoGitOK(t, repo, "rev-parse", "HEAD")); head != base {
			t.Fatalf("clean tree HEAD must stay at base: got %s want %s", head, base)
		}
	})

	t.Run("model_already_committed", func(t *testing.T) {
		repo, base := newAutoCommitRepo(t)
		autoWrite(t, repo, "src/a.txt", "committed by model\n")
		autoGitOK(t, repo, "add", "src/a.txt")
		autoGitOK(t, repo, "commit", "-q", "-m", "WP-1 model commit")
		modelHead := strings.TrimSpace(autoGitOK(t, repo, "rev-parse", "HEAD"))
		if modelHead == base {
			t.Fatal("test setup: model commit must advance HEAD")
		}
		e := &Engine{}
		st := &RunState{ID: autoCommitRunID, BaseOID: base, Repo: repo, Cwd: repo}
		pkg := &PackageState{ID: "WP-1", Owns: []string{"src/a.txt"}}
		step := &Step{StepSpec: StepSpec{Worktree: repo, Cwd: repo, MemberID: agent.MemberID(autoCommitMember), Driver: dsh.Name}}
		if err := e.autoCommitWriterChanges(st, pkg, step); err != nil {
			t.Fatalf("model already committed in legacy repo root; Engine has nothing to do and must no-op: %v", err)
		}
		if head := strings.TrimSpace(autoGitOK(t, repo, "rev-parse", "HEAD")); head != modelHead {
			t.Fatalf("no-op must not add another commit: got %s want %s", head, modelHead)
		}
		if strings.Contains(step.Reason, "自动提交") {
			t.Fatalf("no-op must not claim auto-commit: %q", step.Reason)
		}
	})
}

// TestAutoCommitDSHWriterChangesRejectsWrongBranch 验证即使目录路径恰好等于成员 worktree，也必须当前分支精确为成员分支。
func TestAutoCommitDSHWriterChangesRejectsWrongBranch(t *testing.T) {
	repo, base, wt := newAutoCommitMemberWorktree(t)
	autoGitOK(t, wt, "checkout", "-q", "-b", "some-other-branch")
	autoWrite(t, wt, "src/a.txt", "updated a\n")
	e := &Engine{}
	st := &RunState{ID: autoCommitRunID, BaseOID: base, Repo: repo, Cwd: repo}
	pkg := &PackageState{ID: "WP-1", Owns: []string{"src/a.txt"}}
	step := &Step{StepSpec: StepSpec{Worktree: wt, MemberID: agent.MemberID(autoCommitMember), Driver: dsh.Name}}
	err := e.autoCommitWriterChanges(st, pkg, step)
	if err == nil {
		t.Fatal("wrong branch in member worktree path must be rejected")
	}
	if !strings.Contains(err.Error(), "不是成员分支") {
		t.Fatalf("error must name the member branch mismatch: %v", err)
	}
	if head := strings.TrimSpace(autoGitOK(t, wt, "rev-parse", "HEAD")); head != base {
		t.Fatalf("wrong-branch worktree HEAD must stay at base: got %s want %s", head, base)
	}
	if status := autoGitOK(t, wt, "status", "--porcelain"); !strings.Contains(status, "src/a.txt") {
		t.Fatalf("rejected change must remain uncommitted for human audit: %q", status)
	}
}

// TestAutoCommitDSHWriterChangesRejectsRewrittenGitPointer 验证模型把 .git 改指向本地替代仓库时，
// Engine 不会在伪仓库里自动提交，也不会推进主仓库/替代仓库 HEAD。
func TestAutoCommitDSHWriterChangesRejectsRewrittenGitPointer(t *testing.T) {
	repo, base, wt := newAutoCommitMemberWorktree(t)
	other := t.TempDir()
	autoGitOK(t, other, "init", "-q", "-b", "main")
	autoWrite(t, other, "README.md", "other repo\n")
	autoGitOK(t, other, "add", "-A")
	autoGitOK(t, other, "commit", "-q", "-m", "other base")
	otherHead := strings.TrimSpace(autoGitOK(t, other, "rev-parse", "HEAD"))

	pointer := "gitdir: " + filepath.ToSlash(filepath.Join(other, ".git")) + "\n"
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte(pointer), 0o644); err != nil {
		t.Fatal(err)
	}
	autoWrite(t, wt, "src/a.txt", "updated a\n")
	e := &Engine{}
	st := &RunState{ID: autoCommitRunID, BaseOID: base, Repo: repo, Cwd: repo}
	pkg := &PackageState{ID: "WP-1", Owns: []string{"src/a.txt"}}
	step := &Step{StepSpec: StepSpec{Worktree: wt, MemberID: agent.MemberID(autoCommitMember), Driver: dsh.Name}}
	err := e.autoCommitWriterChanges(st, pkg, step)
	if err == nil {
		t.Fatal("rewritten .git pointer must be rejected before auto-commit")
	}
	if !strings.Contains(err.Error(), "安全检查失败") || (!strings.Contains(err.Error(), "不是成员分支") && !strings.Contains(err.Error(), "Git common dir")) {
		t.Fatalf("error must explain the branch/common-dir identity mismatch: %v", err)
	}
	if head := strings.TrimSpace(autoGitOK(t, repo, "rev-parse", "refs/heads/main")); head != base {
		t.Fatalf("main repo HEAD must stay at base: got %s want %s", head, base)
	}
	if head := strings.TrimSpace(autoGitOK(t, other, "rev-parse", "HEAD")); head != otherHead {
		t.Fatalf("impostor repo HEAD must not move: got %s want %s", head, otherHead)
	}
}

// TestAutoCommitDSHWriterChangesIgnoredOutsideFileNotCommitted 记录已接受边界（审核 M-1）：
// gitignore 的 owns 外文件不会进入候选提交；这里只验证提交内容不含 ignored 文件，避免误以为它被拒绝。
func TestAutoCommitDSHWriterChangesIgnoredOutsideFileNotCommitted(t *testing.T) {
	dir, base := newAutoCommitRepo(t)
	autoWrite(t, dir, ".git/info/exclude", "ignored/\n")
	autoWrite(t, dir, "ignored/evil.txt", "ignored outside file\n")
	autoWrite(t, dir, "src/a.txt", "updated a\n")
	committed, sha, err := autoCommitDSHWriterChanges(context.Background(), base, dir, "WP-1", []string{"src/a.txt"})
	if err != nil || !committed || sha == "" {
		t.Fatalf("ignored files are outside candidate; owned change should still commit: committed=%v err=%v", committed, err)
	}
	names := strings.Fields(autoGitOK(t, dir, "show", "--name-only", "--format=", "HEAD"))
	if len(names) != 1 || names[0] != "src/a.txt" {
		t.Fatalf("ignored outside file must not enter commit: %v", names)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "ignored", "evil.txt")); statErr != nil {
		t.Fatalf("ignored file should remain untouched in worktree: %v", statErr)
	}
}

func TestDSHWriterCommitGuidanceOnlyForBoundDSHMember(t *testing.T) {
	sess := &SessionState{Bindings: map[string]MemberBinding{
		"coder.coder":     {MemberID: "coder.coder", Driver: dsh.Name},
		"analyst.analyst": {MemberID: "analyst.analyst", Driver: "acp-codex"},
	}}
	g := writerCommitGuidance(sess, agent.MemberID("coder.coder"))
	for _, want := range []string{"不要改写", ".gitlocal", "auto-committed", "自动提交"} {
		if !strings.Contains(g, want) {
			t.Fatalf("DSH writer guidance missing %q: %q", want, g)
		}
	}
	if got := writerCommitGuidance(sess, agent.MemberID("analyst.analyst")); got != "" {
		t.Fatalf("non-DSH binding must not receive guidance: %q", got)
	}
	if got := writerCommitGuidance(sess, agent.MemberID("reviewer.reviewer")); got != "" {
		t.Fatalf("unbound member must not receive guidance: %q", got)
	}
	if got := writerCommitGuidance(nil, agent.MemberID("coder.coder")); got != "" {
		t.Fatalf("nil session must not receive guidance: %q", got)
	}
}

// TestManualReworkWriterPromptIncludesDSHGuidanceOnlyForDSH 验证人工打回续改 prompt 的 DSH 接线：
// 原有人工理由/候选/要求保留；仅 DSH 绑定成员追加“沙箱拒写 Git 元数据/Engine 代提交”说明，
// 与自动 rework 的 prompt 一致（manual resume 同样是候选 HEAD 之上的续改写者）。
func TestManualReworkWriterPromptIncludesDSHGuidanceOnlyForDSH(t *testing.T) {
	pkg := &PackageState{ID: "WP-1", Assignee: "coder.c1"}
	p := &PendingManualRework{CandidateSHA: "cand-sha", Reason: "请修复边界条件", Actor: "tester"}
	dshSess := &SessionState{Bindings: map[string]MemberBinding{"coder.c1": {MemberID: "coder.c1", Driver: dsh.Name}}}
	prompt := manualReworkWriterPrompt(dshSess, pkg, p)
	for _, want := range []string{
		"【人工打回】", "cand-sha", "请修复边界条件", "完成后正常提交",
		"【Git 提交说明（DSH 链接 worktree）】", "不要改写 `.git`", "自动提交",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("manual rework DSH prompt missing %q: %q", want, prompt)
		}
	}
	nonDSHSess := &SessionState{Bindings: map[string]MemberBinding{"coder.c1": {MemberID: "coder.c1", Driver: "acp-codex"}}}
	nonPrompt := manualReworkWriterPrompt(nonDSHSess, pkg, p)
	if strings.Contains(nonPrompt, "【Git 提交说明（DSH 链接 worktree）】") {
		t.Fatalf("non-DSH manual rework prompt must not contain DSH commit guidance: %q", nonPrompt)
	}
	if !strings.Contains(nonPrompt, "请修复边界条件") || !strings.Contains(nonPrompt, "完成后正常提交") {
		t.Fatalf("non-DSH manual rework prompt lost original content: %q", nonPrompt)
	}
	if got := manualReworkWriterPrompt(nil, pkg, p); !strings.Contains(got, "请修复边界条件") || strings.Contains(got, "【Git 提交说明") {
		t.Fatalf("nil session should get only the base manual rework prompt without DSH guidance: %q", got)
	}
	if got := manualReworkWriterPrompt(dshSess, nil, p); got != "" {
		t.Fatalf("nil package must return empty prompt: %q", got)
	}
}

// TestBuildPackagePromptIncludesDSHCommitGuidanceOnlyForDSH 验证自动派包 prompt 的真实接线：
// 只有绑定 dsh-native 的写者才看到“不要改写 .git / Engine 代提交”的说明，其它驱动 prompt 不变。
func TestBuildPackagePromptIncludesDSHCommitGuidanceOnlyForDSH(t *testing.T) {
	base := p7BaseRoles([]string{"c1"}, []string{"r1"})
	sess := p7PromptSession(base)
	wp := agent.WorkPackage{ID: "WP-G", Goal: "提交引导接线", Owns: []string{"src/g.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"}
	before := buildPackagePrompt(sess, wp, "coder.c1")
	if strings.Contains(before, "【Git 提交说明（DSH 链接 worktree）】") {
		t.Fatalf("non-DSH package prompt must not contain DSH commit guidance:\n%s", before)
	}
	sess.Bindings["coder.c1"] = MemberBinding{MemberID: "coder.c1", AgentID: "inst-c1", Driver: dsh.Name}
	after := buildPackagePrompt(sess, wp, "coder.c1")
	for _, want := range []string{
		"【Git 提交说明（DSH 链接 worktree）】",
		"不要改写 `.git` 文件、不要创建 `.gitlocal`",
		"Engine 会在本次交付后，仅把 owns 内的真实改动自动提交到你的成员分支",
	} {
		if !strings.Contains(after, want) {
			t.Fatalf("DSH package prompt missing %q:\n%s", want, after)
		}
	}
}

func TestOwnsAllowsChangedPathPlatformAware(t *testing.T) {
	if !ownsAllowsChangedPath([]string{"src/a.txt"}, "src/a.txt") {
		t.Fatal("exact owned file must be allowed")
	}
	if !ownsAllowsChangedPath([]string{"src/"}, "src/deep/new.go") {
		t.Fatal("owned directory prefix must be allowed")
	}
	for _, bad := range []string{"README.md", "../src/a.txt", "/src/a.txt", "src/../README.md", ""} {
		if ownsAllowsChangedPath([]string{"src/a.txt"}, bad) {
			t.Fatalf("path %q must not be allowed", bad)
		}
	}
	caseInsensitive := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	if got := ownsAllowsChangedPath([]string{"src/a.txt"}, "src/A.TXT"); got != caseInsensitive {
		t.Fatalf("case folding allow-list on %s: got %v want %v", runtime.GOOS, got, caseInsensitive)
	}
}

func TestAutoCommitDSHWriterChangesNoBaseIsNoop(t *testing.T) {
	dir := t.TempDir()
	autoGitOK(t, dir, "init", "-q", "-b", "main")
	committed, sha, err := autoCommitDSHWriterChanges(context.Background(), "", dir, "WP-1", []string{"src/a.txt"})
	if err != nil || committed || sha != "" {
		t.Fatalf("missing base OID must skip conservatively: committed=%v sha=%q err=%v", committed, sha, err)
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		t.Fatal(statErr)
	}
}
