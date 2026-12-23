package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitTestRepo 在独立 t.TempDir() 初始化真实 git 仓库，配置局部身份与换行规则。
func gitTestRepo(t *testing.T) (string, string) {
	t.Helper()
	// 路径含中文与空格，覆盖 Windows 路径兼容性
	dir := filepath.Join(t.TempDir(), "仓库 空格")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "init", "-b", "main")
	gitRun(t, dir, "config", "user.name", "Worktree Tester")
	gitRun(t, dir, "config", "user.email", "worktree@example.invalid")
	gitRun(t, dir, "config", "core.autocrlf", "false")
	gitRun(t, dir, "config", "commit.gpgSign", "false")
	writeRepoFile(t, dir, ".gitattributes", "* text=auto eol=lf\n")
	writeRepoFile(t, dir, "README.md", "root\n")
	writeRepoFile(t, dir, "internal/foo/a.txt", "alpha\n")
	writeRepoFile(t, dir, "internal/bar/b.txt", "beta\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	return dir, base
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeRepoFile(t *testing.T, repo, rel, content string) {
	t.Helper()
	p := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitAll(t *testing.T, repo, msg string) string {
	t.Helper()
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "--allow-empty", "-m", msg)
	return strings.TrimSpace(gitRun(t, repo, "rev-parse", "HEAD"))
}

// addSymlinkBlob 通过 Git plumbing 写入 mode=120000 的 symlink 并提交，
// 规避 Windows 创建符号链接需要管理员权限的问题。
func addSymlinkBlob(t *testing.T, repo, linkPath, target, msg string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "hash-object", "-w", "--stdin")
	cmd.Stdin = bytes.NewBufferString(target)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hash-object: %v %s", err, out)
	}
	blob := strings.TrimSpace(string(out))
	gitRun(t, repo, "update-index", "--add", "--cacheinfo", "120000,"+blob+","+linkPath)
	gitRun(t, repo, "commit", "-m", msg)
	return strings.TrimSpace(gitRun(t, repo, "rev-parse", "HEAD"))
}

func TestMemberWorktreesAreIndependent(t *testing.T) {
	ctx := context.Background()
	repo, base := gitTestRepo(t)
	m, err := NewManager(ctx, repo, "run-1", base)
	if err != nil {
		t.Fatal(err)
	}
	if m.MissionBr != "coagents/run-1/mission" || m.MissionRef != "refs/heads/coagents/run-1/mission" || m.BaseOID != base {
		t.Fatalf("mission 元数据不符: %+v", m)
	}
	// mission 是普通 refs/heads 分支：在独立 checkout 中 branch --show-current 精确输出 MissionBr 且不 detached
	missionCheckout := filepath.Join(t.TempDir(), "mission-check")
	if err := m.CreateMissionWorktree(ctx, missionCheckout); err != nil {
		t.Fatal(err)
	}
	if br := gitRun(t, missionCheckout, "branch", "--show-current"); br != m.MissionBr {
		t.Fatalf("mission branch --show-current = %q，期望 %q", br, m.MissionBr)
	}
	if sym := gitRun(t, missionCheckout, "symbolic-ref", "HEAD"); sym != m.MissionRef {
		t.Fatalf("mission symbolic-ref = %q，期望 %q", sym, m.MissionRef)
	}
	// 同名 mission worktree 重复检出被 git 拒绝（防两个 worktree 同时写同一分支）
	if err := m.CreateMissionWorktree(ctx, filepath.Join(t.TempDir(), "mission-check-2")); err == nil {
		t.Fatal("同一 mission 分支不应被检出到两个 worktree")
	}

	// 非法 memberId（含保留名 mission）与重名拒绝
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`, " a", "a ", "a..b", ".hidden", "mission", "Mission"} {
		if _, err := m.CreateMemberWorktree(ctx, bad); err == nil {
			t.Fatalf("非法 memberId 未被拒绝: %q", bad)
		}
	}
	if _, err := MemberBranch("run-1", "mission"); err == nil {
		t.Fatal("MemberBranch 应拒绝保留名 mission")
	}
	w1, err := m.CreateMemberWorktree(ctx, "coder.c1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateMemberWorktree(ctx, "coder.c1"); err == nil {
		t.Fatal("重名 memberId 应被拒绝")
	}
	w2, err := m.CreateMemberWorktree(ctx, "coder.c2")
	if err != nil {
		t.Fatal(err)
	}
	if w1.Path == w2.Path || w1.Branch != "coagents/run-1/coder.c1" || w2.Branch != "coagents/run-1/coder.c2" {
		t.Fatalf("成员分支或路径不独立: %+v %+v", w1, w2)
	}

	// .git/info/exclude 含 .coagents/，tracked .gitignore 未被改动
	excl, err := os.ReadFile(filepath.Join(repo, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(excl), ".coagents/") {
		t.Fatalf("exclude 未包含 .coagents/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".gitignore")); !os.IsNotExist(err) {
		t.Fatal("不应创建 tracked .gitignore")
	}
	if dirty, _ := WorktreeDirty(ctx, repo); dirty {
		t.Fatal("主仓库工作区不应因创建 worktree 而变脏")
	}

	// w1 修改不影响主仓库与 w2
	writeRepoFile(t, w1.Path, "internal/foo/a.txt", "from-c1\n")
	_ = commitAll(t, w1.Path, "c1 change")
	if got := gitRun(t, w2.Path, "rev-parse", "HEAD"); got != base {
		t.Fatalf("w2 HEAD 被 w1 改动: %s", got)
	}
	if got := gitRun(t, repo, "rev-parse", "HEAD"); got != base {
		t.Fatalf("主仓库 HEAD 被 w1 改动: %s", got)
	}

	// 保守清理：未合并内容且无授权 -> 拒绝；授权后才清理；绝不误删未授权内容
	if err := CleanupWorktree(ctx, repo, w1.Path, m.MissionRef, false); err == nil {
		t.Fatal("含未合并提交的工作树在无授权时不应被清理")
	}
	if _, err := os.Stat(w1.Path); err != nil {
		t.Fatalf("拒绝清理后目录不应消失: %v", err)
	}
	// 未提交文件：无授权拒绝清理且不丢数据
	w2dirty := "uncommitted-user-data"
	writeRepoFile(t, w2.Path, "internal/foo/untracked.txt", w2dirty)
	if err := CleanupWorktree(ctx, repo, w2.Path, m.MissionRef, false); err == nil {
		t.Fatal("未提交文件在无授权时不应被清理")
	}
	if b, _ := os.ReadFile(filepath.Join(w2.Path, "internal/foo/untracked.txt")); string(b) != w2dirty {
		t.Fatal("未提交文件数据丢失")
	}
}

func TestReviewerDetachedCheckoutIsImmutable(t *testing.T) {
	ctx := context.Background()
	repo, base := gitTestRepo(t)
	m, err := NewManager(ctx, repo, "run-rev", base)
	if err != nil {
		t.Fatal(err)
	}
	// 在分支上推进一个 commit 作为审查目标
	gitRun(t, repo, "branch", "candidate", base)
	candWt := filepath.Join(t.TempDir(), "cand")
	gitRun(t, repo, "worktree", "add", candWt, "candidate")
	writeRepoFile(t, candWt, "internal/foo/a.txt", "reviewed snapshot\n")
	s1 := commitAll(t, candWt, "review target")

	r1, err := m.CreateReviewerWorktree(ctx, "reviewer.r1", s1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := m.CreateReviewerWorktree(ctx, "reviewer.r2", s1)
	if err != nil {
		t.Fatal(err)
	}
	if r1.Path == r2.Path {
		t.Fatal("两个 reviewer worktree 必须各自独立")
	}
	for _, r := range []ReviewerWorktree{r1, r2} {
		if got := gitRun(t, r.Path, "rev-parse", "HEAD"); got != s1 {
			t.Fatalf("reviewer HEAD %s != %s", got, s1)
		}
		// symbolic-ref 在 detached HEAD 时退出码非 0
		cmd := exec.Command("git", "-C", r.Path, "symbolic-ref", "-q", "HEAD")
		if out, err := cmd.Output(); err == nil {
			t.Fatalf("reviewer 不应在分支上，却指向 %s", out)
		}
	}

	// candidate 分支继续推进，不改变 reviewer 已签出的快照
	writeRepoFile(t, candWt, "internal/foo/a.txt", "later change\n")
	s2 := commitAll(t, candWt, "later commit")
	if s2 == s1 {
		t.Fatal("OID 未变化")
	}
	if got := gitRun(t, r1.Path, "rev-parse", "HEAD"); got != s1 {
		t.Fatalf("reviewer1 被后续提交移动: %s", got)
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(r1.Path, "internal/foo/a.txt"))); got != "reviewed snapshot" {
		t.Fatalf("reviewer1 文件快照被改变: %s", got)
	}
	// 分支名重复创建 reviewer worktree 应失败（每个 reviewer 独立）
	if _, err := m.CreateReviewerWorktree(ctx, "reviewer.r1", s1); err == nil {
		t.Fatal("同名 reviewer 重复创建应拒绝")
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestOwnsDirectoryAndSymlinkAndRenameAreChecked(t *testing.T) {
	ctx := context.Background()
	repo, base := gitTestRepo(t)

	// 空泛 owns / .. / .git 规则拒绝
	for _, bad := range [][]string{nil, {}, {"."}, {""}, {"../x"}, {"/abs"}, {".git/config"}, {".coagents/x"}, {`internal\foo`}} {
		if err := AuditDiff(ctx, repo, base, base, bad); err == nil {
			t.Fatalf("非法 owns 未拒绝: %v", bad)
		}
	}

	// 在独立分支构造：owns 内新增、删除、目录内改名（边界：internal/foobar 不属于 internal/foo）
	gitRun(t, repo, "checkout", "-b", "feature-ok", base)
	writeRepoFile(t, repo, "internal/foo/new.txt", "new\n")
	writeRepoFile(t, repo, "internal/foobar/not-owned.txt", "sibling prefix\n")
	os.Remove(filepath.Join(repo, "internal/bar/b.txt"))
	gitRun(t, repo, "mv", "internal/foo/a.txt", "internal/foo/renamed.txt")
	// 先把 internal/foobar 的暂存退回，单独验证 pure in-scope commit 通过
	gitRun(t, repo, "reset")
	os.Remove(filepath.Join(repo, "internal/foobar/not-owned.txt"))
	if err := os.MkdirAll(filepath.Join(repo, "internal/foobar"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(repo, "internal/foobar/not-owned.txt"))
	gitRun(t, repo, "add", "internal/foo", "internal/bar")
	gitRun(t, repo, "commit", "-m", "in-scope add/delete/rename")
	okHead := strings.TrimSpace(gitRun(t, repo, "rev-parse", "HEAD"))
	if err := AuditDiff(ctx, repo, base, okHead, []string{"internal/foo", "internal/bar"}); err != nil {
		t.Fatalf("目录内新增/删除/改名应通过: %v", err)
	}

	// 改名越界：旧路径在 owns 内、新路径在 owns 外 -> 阻断并列出旧/新路径
	gitRun(t, repo, "checkout", "-b", "feature-bad-rename", base)
	gitRun(t, repo, "mv", "internal/foo/a.txt", "internal/outside.txt")
	badRename := commitAll(t, repo, "rename outside")
	err := AuditDiff(ctx, repo, base, badRename, []string{"internal/foo"})
	var se *ScopeError
	if !errors.As(err, &se) {
		t.Fatalf("改名越界未返回 ScopeError: %v", err)
	}
	foundNew := false
	for _, v := range se.Violations {
		if v.Path == "internal/outside.txt" {
			foundNew = true
		}
	}
	if !foundNew {
		t.Fatalf("改名目标越界未列出: %+v", se.Violations)
	}
	// 反向：源路径在 owns 外、目标路径在 owns 内，旧路径也必须被检查并列出
	gitRun(t, repo, "checkout", "-b", "feature-bad-rename-src", base)
	gitRun(t, repo, "mv", "internal/bar/b.txt", "internal/foo/stolen.txt")
	srcRename := commitAll(t, repo, "rename from outside")
	err = AuditDiff(ctx, repo, base, srcRename, []string{"internal/foo"})
	if !errors.As(err, &se) {
		t.Fatalf("改名源越界未返回 ScopeError: %v", err)
	}
	foundOld := false
	for _, v := range se.Violations {
		if v.Path == "internal/bar/b.txt" {
			foundOld = true
		}
	}
	if !foundOld {
		t.Fatalf("改名源路径越界未列出: %+v", se.Violations)
	}

	// internal/foobar 边界与目录外新增阻断
	gitRun(t, repo, "checkout", "-b", "feature-boundary", base)
	writeRepoFile(t, repo, "internal/foobar/x.txt", "boundary\n")
	boundaryHead := commitAll(t, repo, "prefix boundary")
	if err := AuditDiff(ctx, repo, base, boundaryHead, []string{"internal/foo"}); err == nil {
		t.Fatal("internal/foobar 不属于 internal/foo，应判越界")
	}

	// symlink 指向 owns 内 -> 通过；指向 owns 外 / 逃逸仓库 -> 阻断
	gitRun(t, repo, "checkout", "-b", "feature-sym", base)
	symOK := addSymlinkBlob(t, repo, "internal/foo/ok-link", "a.txt", "symlink inside owns")
	if err := AuditDiff(ctx, repo, base, symOK, []string{"internal/foo"}); err != nil {
		t.Fatalf("owns 内 symlink 目标应通过: %v", err)
	}
	symOut := addSymlinkBlob(t, repo, "internal/foo/out-link", "../../bar/b.txt", "symlink outside owns")
	if err := AuditDiff(ctx, repo, base, symOut, []string{"internal/foo"}); err == nil {
		t.Fatal("指向 owns 外的 symlink 应判越界")
	}
	symEsc := addSymlinkBlob(t, repo, "internal/foo/esc-link", "../../../../etc/passwd", "symlink escape repo")
	err = AuditDiff(ctx, repo, base, symEsc, []string{"internal/foo"})
	if err == nil || !strings.Contains(fmt.Sprint(err), "internal/foo/esc-link") {
		t.Fatalf("逃逸仓库的 symlink 应阻断并带路径: %v", err)
	}
}

func TestPathOverlapWaitsThroughPublication(t *testing.T) {
	ctx := context.Background()
	repo, base := gitTestRepo(t)
	// 通过 Manager 构造 mission 与成员分支，验证分支名 coagents/r-ov/a 与 mission coagents/r-ov 共存
	ovm, err := NewManager(ctx, repo, "r-ov", base)
	if err != nil {
		t.Fatal(err)
	}
	missionDir := filepath.Join(t.TempDir(), "mission-wt")
	if err := ovm.CreateMissionWorktree(ctx, missionDir); err != nil {
		t.Fatal(err)
	}
	candDir := filepath.Join(t.TempDir(), "cand-wt")
	gitRun(t, repo, "worktree", "add", "-b", "coagents/r-ov/a", candDir, base)
	writeRepoFile(t, candDir, "internal/foo/x.txt", "A\n")
	sA := commitAll(t, candDir, "pkg A")
	gitRun(t, missionDir, "merge", "--no-ff", "--no-edit", sA)
	mergeA := strings.TrimSpace(gitRun(t, missionDir, "rev-parse", "HEAD"))

	pkgB := PackageSpec{ID: "B", Owns: []string{"internal/foo/sub", "internal/foo"}, Base: base}
	// 前包 running / passed 未发布，且 owns 重叠 -> 不可开始
	for _, st := range []string{"running", "passed", "conflict"} {
		ok, reason := CanStartPackage(ctx, repo, pkgB, []PackageState{{ID: "A", Owns: []string{"internal/foo"}, Status: st, ApprovedSHA: sA}}, base)
		if ok {
			t.Fatalf("前包状态 %s 未发布时不应放行: %s", st, reason)
		}
	}
	// 不相交 owns 可开始
	ok, reason := CanStartPackage(ctx, repo, PackageSpec{ID: "C", Owns: []string{"internal/bar"}, Base: base},
		[]PackageState{{ID: "A", Owns: []string{"internal/foo"}, Status: "running"}}, base)
	if !ok {
		t.Fatalf("不相交 owns 不应被阻塞: %s", reason)
	}
	// 假称 published，但 MergeCommit 不在当前 mission 祖先中；pkgB.Base == missionHead 确保走到祖先核验分支而非被 Base 短路
	otherBranch := commitAll(t, candDir, "unrelated tip")
	ok, reason = CanStartPackage(ctx, repo, PackageSpec{ID: "B", Owns: []string{"internal/foo"}, Base: mergeA},
		[]PackageState{{ID: "A", Owns: []string{"internal/foo"}, Status: "published", MergeCommit: otherBranch}}, mergeA)
	if ok || !strings.Contains(reason, "祖先") {
		t.Fatalf("MergeCommit 非 mission 祖先时必须被 IsMergedInto 核验拦截: ok=%v reason=%s", ok, reason)
	}
	// 前包已合并且新包基于最新 mission HEAD -> 放行
	ok, reason = CanStartPackage(ctx, repo, PackageSpec{ID: "B", Owns: []string{"internal/foo"}, Base: mergeA},
		[]PackageState{{ID: "A", Owns: []string{"internal/foo"}, Status: "published", MergeCommit: mergeA, ApprovedSHA: sA}}, mergeA)
	if !ok {
		t.Fatalf("前包已合并且基于最新 mission HEAD 应放行: %s", reason)
	}
}

func TestMergeRequiresCommittedRangeNotDirtyWorktree(t *testing.T) {
	ctx := context.Background()
	repo, base := gitTestRepo(t)
	m, err := NewManager(ctx, repo, "run-dirty", base)
	if err != nil {
		t.Fatal(err)
	}
	w, err := m.CreateMemberWorktree(ctx, "coder.d1")
	if err != nil {
		t.Fatal(err)
	}
	// 提交范围内文件，再在工作区留下未提交脏文件（含越界文件）
	writeRepoFile(t, w.Path, "internal/foo/a.txt", "committed\n")
	s := commitAll(t, w.Path, "committed foo change")
	writeRepoFile(t, w.Path, "internal/bar/dirty-uncommitted.txt", "dirty outside owns\n")
	writeRepoFile(t, w.Path, "internal/foo/dirty-inside.txt", "dirty inside owns\n")

	// AuditDiff 只审 base...head 提交区间：dirty 的 internal/bar 未提交，不应混入区间审计
	if err := AuditDiff(ctx, repo, base, s, []string{"internal/foo"}); err != nil {
		t.Fatalf("提交区间审计不应把未提交 dirty 文件算入: %v", err)
	}
	// MergeCommittedMember 拒绝带未提交改动的工作树作为已审候选合并
	missionDir := filepath.Join(t.TempDir(), "mission-dirty-wt")
	if err := m.CreateMissionWorktree(ctx, missionDir); err != nil {
		t.Fatal(err)
	}
	auditDir := filepath.Join(t.TempDir(), "audit")
	ap := Approval{Kind: "auto", SourceSHA: s, BaseOID: base, Owns: []string{"internal/foo"}, Passed: true}
	_, err = MergeCommittedMember(ctx, repo, w.Path, missionDir, w.Branch, base, s, MergeOptions{
		Mode: "auto", Owns: []string{"internal/foo"}, BaseOID: base, RuleDigest: "r1",
		Approval: ap, AuditDir: auditDir, IntentID: "dirty-1", ActionID: "dirty-1", MissionRef: m.MissionRef,
	})
	if err == nil {
		t.Fatal("成员工作树有未提交改动时不应允许作为已审 commit 合并")
	}
	// mission 上不应产生 merge
	if got := gitRun(t, missionDir, "rev-parse", "HEAD"); got != base {
		t.Fatalf("拒绝 dirty 合并后 mission HEAD 改变: %s", got)
	}
	// 提交并清理 dirty 文件（移到 owns 外 commit 则范围审计拦截）后可通过
	gitRun(t, w.Path, "reset", "--hard", "HEAD")
	gitRun(t, w.Path, "clean", "-fd")
	ap.RuleDigest = "r1"
	res, err := MergeCommittedMember(ctx, repo, w.Path, missionDir, w.Branch, base, s, MergeOptions{
		Mode: "auto", Owns: []string{"internal/foo"}, BaseOID: base, RuleDigest: "r1",
		Approval: ap, AuditDir: auditDir, IntentID: "clean-2", ActionID: "clean-2", MissionRef: m.MissionRef,
	})
	if err != nil {
		t.Fatalf("清理 dirty 后干净已审 commit 应可合并: %v", err)
	}
	if res.MergeSHA == "" || res.Status != "done" {
		t.Fatalf("合并结果异常: %+v", res)
	}
}
