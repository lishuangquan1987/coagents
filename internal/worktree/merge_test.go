package worktree

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupMissionMerge(t *testing.T, runID string) (repo, base, missionDir, missionRef string, m *Manager) {
	t.Helper()
	ctx := context.Background()
	repo, base = gitTestRepo(t)
	var err error
	m, err = NewManager(ctx, repo, runID, base)
	if err != nil {
		t.Fatal(err)
	}
	missionDir = filepath.Join(t.TempDir(), "mission-checkout")
	if err := m.CreateMissionWorktree(ctx, missionDir); err != nil {
		t.Fatal(err)
	}
	return repo, base, missionDir, m.MissionRef, m
}

func manualMergeOpts(repo, workDir, missionRef, auditDir, actionID, h, s string, owns []string) MergeOptions {
	return MergeOptions{
		Repo: repo, WorkDir: workDir, MissionRef: missionRef,
		OriginH: h, SourceS: s, AuditDir: auditDir,
		IntentID: actionID, ActionID: actionID, RunID: "r", PackageID: "pkg",
		Mode: "manual", Owns: owns, BaseOID: h, RuleDigest: "rule-1",
		Approval: Approval{Kind: "manual", SourceSHA: s, BaseOID: h, Owns: owns, RuleDigest: "rule-1", Passed: true},
	}
}

func TestMergeRefusesDirtyTargetOrMovedHead(t *testing.T) {
	ctx := context.Background()
	repo, base, missionDir, missionRef, m := setupMissionMerge(t, "run-m1")

	// 候选 commit
	gitRun(t, missionDir, "checkout", "-b", "cand-m1")
	writeRepoFile(t, missionDir, "internal/foo/new.txt", "x\n")
	s := commitAll(t, missionDir, "candidate")
	gitRun(t, missionDir, "checkout", m.MissionBr)
	if br := gitRun(t, missionDir, "branch", "--show-current"); br != m.MissionBr {
		t.Fatalf("切回后当前分支 = %q，期望 %q", br, m.MissionBr)
	}

	auditDir := filepath.Join(t.TempDir(), "audit")
	// 1. 目标 dirty：新建未提交文件
	writeRepoFile(t, missionDir, "user-dirty.txt", "do not lose")
	_, err := Merge(ctx, manualMergeOpts(repo, missionDir, missionRef, auditDir, "act-dirty", base, s, []string{"internal/foo"}))
	if !errors.Is(err, ErrDirtyTarget) {
		t.Fatalf("dirty 目标应返回 ErrDirtyTarget，实际: %v", err)
	}
	if got := gitRun(t, missionDir, "rev-parse", "HEAD"); got != base {
		t.Fatalf("dirty 拒绝后 HEAD 不应改变: %s", got)
	}
	if _, err := os.Stat(filepath.Join(missionDir, "user-dirty.txt")); err != nil {
		t.Fatal("拒绝 dirty 时不得删除用户未提交文件")
	}
	os.Remove(filepath.Join(missionDir, "user-dirty.txt"))

	// 2. OriginH 与当前工作树 HEAD 不同（moved head）：拒绝且不执行 merge
	_, err = Merge(ctx, manualMergeOpts(repo, missionDir, missionRef, auditDir, "act-moved", s, s, []string{"internal/foo"}))
	if !errors.Is(err, ErrMovedHead) {
		t.Fatalf("OriginH 与当前 HEAD 不同应返回 ErrMovedHead，实际: %v", err)
	}
	if got := gitRun(t, missionDir, "rev-parse", "HEAD"); got != base {
		t.Fatalf("moved head 拒绝后 HEAD 改变: %s", got)
	}

	// 3. Important-1 目标分支绑定：WorkDir 在 main（且 main HEAD == base == OriginH）也必须拒绝，绝不写进用户主分支
	mainBefore := gitRun(t, repo, "rev-parse", "main")
	mainHeadBefore := gitRun(t, repo, "rev-parse", "HEAD")
	if mainBefore != base || mainHeadBefore != base {
		t.Fatalf("测试前置：主工作区应在 main==base: %s %s", mainBefore, mainHeadBefore)
	}
	_, err = Merge(ctx, manualMergeOpts(repo, repo, missionRef, auditDir, "act-wrong-branch", base, s, []string{"internal/foo"}))
	if !errors.Is(err, ErrMovedHead) {
		t.Fatalf("WorkDir 在 main 分支时 Merge 必须拒绝并返回 ErrMovedHead，实际: %v", err)
	}
	if got := gitRun(t, repo, "rev-parse", "main"); got != base {
		t.Fatalf("用户主分支 main 被误写入: %s", got)
	}
}

func TestCrashAfterMergeBeforeJournalReconcilesByOIDs(t *testing.T) {
	ctx := context.Background()
	repo, base, missionDir, missionRef, _ := setupMissionMerge(t, "run-crash")

	gitRun(t, repo, "branch", "cand-crash", base)
	candDir := filepath.Join(t.TempDir(), "cand-crash")
	gitRun(t, repo, "worktree", "add", candDir, "cand-crash")
	writeRepoFile(t, candDir, "internal/foo/crash.txt", "crash-safe\n")
	s := commitAll(t, candDir, "crash candidate")

	auditDir := filepath.Join(t.TempDir(), "audit")
	crashErr := errors.New("simulated power loss after git merge before journal")
	opts := manualMergeOpts(repo, missionDir, missionRef, auditDir, "act-crash-1", base, s, []string{"internal/foo"})
	opts.HookAfterMerge = func(m MergedFact) error { return crashErr }

	_, err := Merge(ctx, opts)
	if !errors.Is(err, crashErr) {
		t.Fatalf("应触发注入的崩溃错误: %v", err)
	}
	mAfter := gitRun(t, missionDir, "rev-parse", "HEAD")
	if mAfter == base {
		t.Fatal("git merge 应已实际发生")
	}
	if err := VerifyMergeCommit(ctx, repo, mAfter, base, s); err != nil {
		t.Fatalf("merge commit parents 不符: %v", err)
	}
	// journal 里还没有 done 结果
	recPath := filepath.Join(auditDir, "publication-act-crash-1.json")
	raw := readFile(t, recPath)
	if strings.Contains(raw, `"status": "done"`) {
		t.Fatalf("崩溃场景不应已写 done result: %s", raw)
	}

	// 重启：读取 intent 后调 ReconcilePublication
	rec := parseIntentFile(t, recPath)
	res, err := ReconcilePublication(ctx, repo, auditDir, rec)
	if err != nil {
		t.Fatalf("崩溃对账应成功补写 done: %v", err)
	}
	if res.MergeSHA != mAfter || res.Status != "done" {
		t.Fatalf("对账结果不匹配: %+v", res)
	}
	if len(res.Parents) != 2 || res.Parents[0] != base || res.Parents[1] != s {
		t.Fatalf("对账 parents 不精确: %v", res.Parents)
	}
	// 不产生第二个 merge commit，HEAD 不变
	if got := gitRun(t, missionDir, "rev-parse", "HEAD"); got != mAfter {
		t.Fatalf("对账产生了新的 merge commit: %s -> %s", mAfter, got)
	}
	// 再次对账幂等：仍不新增 commit，且返回同一 M
	res2, err := ReconcilePublication(ctx, repo, auditDir, rec)
	if err != nil || res2.MergeSHA != mAfter {
		t.Fatalf("重复对账不幂等: %+v %v", res2, err)
	}
}

func parseIntentFile(t *testing.T, path string) PublicationIntent {
	t.Helper()
	var rec PublicationRecord
	if err := json.Unmarshal([]byte(readFile(t, path)), &rec); err != nil {
		t.Fatal(err)
	}
	return rec.Intent
}

func TestHeadSameButNotMergedIsNotProof(t *testing.T) {
	ctx := context.Background()
	repo, base, missionDir, missionRef, _ := setupMissionMerge(t, "run-hs")

	// 造一个与 mission 无关但内容相同的 commit S2（非当前 mission 祖先）
	candDir := filepath.Join(t.TempDir(), "cand-hs")
	gitRun(t, repo, "branch", "cand-hs-br", base)
	gitRun(t, repo, "worktree", "add", candDir, "cand-hs-br")
	writeRepoFile(t, candDir, "internal/foo/identical.txt", "same content\n")
	s := commitAll(t, candDir, "candidate content")

	// 在 mission 上写入完全相同内容的新 commit（相同 tree，但无 parent S，S 也非祖先）
	writeRepoFile(t, missionDir, "internal/foo/identical.txt", "same content\n")
	h := commitAll(t, missionDir, "same tree but different commit message")
	if h == base || h == s {
		t.Fatal("HEAD 应为新的独立 commit")
	}
	// 此时 SourceS 并未作为 parent 合入，且当前 HEAD != OriginH(base)：Reconcile 不能把「内容一样 / HEAD 包含字符串」当已合并
	auditDir := filepath.Join(t.TempDir(), "audit")
	intent := PublicationIntent{
		IntentID: "hs-1", ActionID: "hs-1", Repo: repo, MissionRef: missionRef,
		OriginH: base, SourceS: s, Status: "intent_saved",
	}
	res, err := ReconcilePublication(ctx, repo, auditDir, intent)
	if err == nil || res.Status != "unknown" || !res.NeedsHuman {
		t.Fatalf("HEAD 移动但不是 [H,S] merge 应判 unknown/blocked: %+v %v", res, err)
	}
	if err := VerifyMergeCommit(ctx, repo, h, base, s); err == nil {
		t.Fatal("cherry-pick 单父提交不能通过 VerifyMergeCommit")
	}
	if IsMergedInto(ctx, repo, s, missionRef) {
		t.Fatal("cherry-pick 后原 SourceS 不应是 mission 祖先")
	}
	// VerifyMergeCommit 只认精确 parent tuple，不认「分支 HEAD 等于 H」
	if err := VerifyMergeCommit(ctx, repo, base, base, s); err == nil {
		t.Fatal("普通提交不能冒充 merge commit")
	}

	// Important-3：用 commit-tree 伪造 parents=[H,S] 但 tree 被改写（故意用 base 的旧 tree，与 merge-tree 结果不同），ReconcilePublication 不得补写 done
	tamperedTreeOut, err := runGit(ctx, repo, "commit-tree", strings.TrimSpace(mustRunGit(t, repo, "rev-parse", base+"^{tree}")), "-p", base, "-p", s, "-m", "forged wrong tree")
	if err != nil {
		t.Fatal(err)
	}
	forgedM := strings.TrimSpace(tamperedTreeOut)
	if err := VerifyMergeCommit(ctx, repo, forgedM, base, s); err != nil {
		t.Fatalf("forged commit parents 确实为 [H,S]: %v", err)
	}
	// 把独立伪造 ref 指到 forgedM，作为另一个 missionRef 验证对账拒绝
	forgedRef := "refs/heads/coagents/run-hs/forged"
	gitRun(t, repo, "update-ref", forgedRef, forgedM)
	forgedAudit := filepath.Join(t.TempDir(), "audit-forged")
	forgedIntent := PublicationIntent{
		IntentID: "forged-1", ActionID: "forged-1", Repo: repo, MissionRef: forgedRef,
		OriginH: base, SourceS: s, Status: "intent_saved",
	}
	fres, ferr := ReconcilePublication(ctx, repo, forgedAudit, forgedIntent)
	if got := gitRun(t, repo, "rev-parse", forgedRef); got != forgedM {
		t.Fatalf("前置：forgedRef 应指向伪造 M: %s", got)
	}
	if ferr == nil || fres.Status == "done" {
		t.Fatalf("伪造 tree 的 commit-tree merge 不得被对账为 done: %+v %v", fres, ferr)
	}
	if fres.Status != "unknown" || !fres.NeedsHuman {
		t.Fatalf("伪造 tree 对账应为 unknown/NeedsHuman: %+v", fres)
	}

	// 对账时传入不同 ActionID / H / S 与磁盘 intent 冲突 -> 拒绝
	recPath := filepath.Join(auditDir, "publication-hs-1.json")
	_ = recPath
	if err := saveIntent(filepath.Join(auditDir, "publication-hs-2.json"), intent); err != nil {
		t.Fatal(err)
	}
	mismatched := intent
	mismatched.ActionID = "different-action"
	mismatched.IntentID = "hs-2" // 让 IntentID 命中刚写入的磁盘记录、但 ActionID 不同
	if _, err := ReconcilePublication(ctx, repo, auditDir, mismatched); !errors.Is(err, ErrApprovalMismatch) {
		t.Fatalf("ActionID 与磁盘 intent 不一致必须拒绝: %v", err)
	}
}

func mustRunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return gitRun(t, dir, args...)
}

func TestConflictPreservesWorkAndDoesNotDoubleMerge(t *testing.T) {
	ctx := context.Background()
	repo, base, missionDir, missionRef, _ := setupMissionMerge(t, "run-conflict")

	// mission 与 candidate 同时修改同一行产生冲突
	writeRepoFile(t, missionDir, "internal/foo/a.txt", "mission version\n")
	h := commitAll(t, missionDir, "mission edit")

	candDir := filepath.Join(t.TempDir(), "cand-conflict")
	gitRun(t, repo, "branch", "cand-conflict-br", base)
	gitRun(t, repo, "worktree", "add", candDir, "cand-conflict-br")
	writeRepoFile(t, candDir, "internal/foo/a.txt", "candidate version\n")
	writeRepoFile(t, candDir, "internal/foo/cand-only.txt", "keep candidate work\n")
	s := commitAll(t, candDir, "candidate edit")

	auditDir := filepath.Join(t.TempDir(), "audit")
	opts := manualMergeOpts(repo, missionDir, missionRef, auditDir, "act-conflict", h, s, []string{"internal/foo"})
	res, err := Merge(ctx, opts)
	if err == nil || !errors.Is(err, ErrNeedsHuman) {
		t.Fatalf("冲突应返回 ErrNeedsHuman: res=%+v err=%v", res, err)
	}
	if !res.NeedsHuman || res.Status != "conflict" {
		t.Fatalf("冲突结果标记不正确: %+v", res)
	}
	if !containsStr(res.Conflicts, "internal/foo/a.txt") {
		t.Fatalf("冲突文件列表缺少 internal/foo/a.txt: %v", res.Conflicts)
	}
	// 冲突现场保留：MERGE_HEAD 存在、冲突标记存在、候选分支保留
	gitHeadFile := filepath.Join(repo, ".git", "worktrees")
	_ = gitHeadFile
	if out := gitRun(t, missionDir, "rev-parse", "--verify", "MERGE_HEAD"); strings.TrimSpace(out) != s {
		t.Fatalf("MERGE_HEAD 应保留且等于 S: %s", out)
	}
	content := readFile(t, filepath.Join(missionDir, "internal/foo/a.txt"))
	if !strings.Contains(content, "<<<<<<<") || !strings.Contains(content, "candidate version") {
		t.Fatalf("冲突标记或候选内容被抹掉: %s", content)
	}
	// 再查 CheckPublicationConflict 能报告冲突状态
	cres, err := CheckPublicationConflict(ctx, auditDir, missionDir, "act-conflict")
	if err != nil || !cres.NeedsHuman || !containsStr(cres.Conflicts, "internal/foo/a.txt") {
		t.Fatalf("CheckPublicationConflict 未报告冲突: %+v %v", cres, err)
	}
	// 重复对账/调用不得 double merge 或 abort：mission ref 仍停在 h（冲突未提交）
	if got := gitRun(t, repo, "rev-parse", missionRef); got != h {
		t.Fatalf("冲突期间 mission ref 不应移动: %s", got)
	}
	// 候选分支 commit S 仍然存在且未被修改
	if got := gitRun(t, repo, "rev-parse", "cand-conflict-br"); got != s {
		t.Fatalf("候选分支被改动: %s", got)
	}

	// 真正验证不 double merge：同 ActionID 再次 Merge 必须拒绝重放，mission ref 不产生第二个 merge commit
	_, err = Merge(ctx, manualMergeOpts(repo, missionDir, missionRef, auditDir, "act-conflict", h, s, []string{"internal/foo"}))
	if err == nil {
		t.Fatal("冲突未决时同 ActionID 再次 Merge 必须拒绝，不得 double merge")
	}
	// 同 OriginH/SourceS 但换不同 ActionID 直接 Merge，因 WorkDir 处于冲突未决（MERGE_HEAD + dirty）也必须拒绝
	_, err = Merge(ctx, manualMergeOpts(repo, missionDir, missionRef, auditDir, "act-conflict-new", h, s, []string{"internal/foo"}))
	if err == nil {
		t.Fatal("工作区卡在冲突 merge 现场时，新 ActionID 也不得绕过状态检查二次 merge")
	}
	// 重启对账两次：报告 conflict/NeedsHuman 且不移动 mission ref、不 abort
	for i := 0; i < 2; i++ {
		rres, rerr := ReconcilePublication(ctx, repo, auditDir, parseIntentFile(t, filepath.Join(auditDir, "publication-act-conflict.json")))
		if rerr == nil || !rres.NeedsHuman {
			t.Fatalf("冲突未决对账必须返回 NeedsHuman 错误: %+v %v", rres, rerr)
		}
	}
	if got := gitRun(t, repo, "rev-parse", missionRef); got != h {
		t.Fatalf("重试/对账后 mission ref 发生变化: %s", got)
	}
	if !isUnmergedState(ctx, missionDir) {
		t.Fatal("MERGE_HEAD 冲突现场被意外清除")
	}
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestOnlyPassedIdenticalCommitCanMergeAutomatically(t *testing.T) {
	ctx := context.Background()
	repo, base, missionDir, missionRef, _ := setupMissionMerge(t, "run-auto")

	candDir := filepath.Join(t.TempDir(), "cand-auto")
	gitRun(t, repo, "branch", "cand-auto-br", base)
	gitRun(t, repo, "worktree", "add", candDir, "cand-auto-br")
	writeRepoFile(t, candDir, "internal/foo/auto.txt", "v1\n")
	s1 := commitAll(t, candDir, "auto v1")
	writeRepoFile(t, candDir, "internal/foo/auto.txt", "v2\n")
	s2 := commitAll(t, candDir, "auto v2")

	auditDir := filepath.Join(t.TempDir(), "audit")
	// 审核通过的是 s1，试图合并 s2（不同 SHA） -> 拒绝
	opts := MergeOptions{
		Repo: repo, WorkDir: missionDir, MissionRef: missionRef, OriginH: base, SourceS: s2,
		AuditDir: auditDir, IntentID: "auto-bad", ActionID: "auto-bad",
		Mode: "auto", Owns: []string{"internal/foo"}, BaseOID: base, RuleDigest: "r1",
		Approval: Approval{Kind: "auto", SourceSHA: s1, BaseOID: base, Owns: []string{"internal/foo"}, RuleDigest: "r1", Passed: true},
	}
	if _, err := Merge(ctx, opts); !errors.Is(err, ErrApprovalMismatch) {
		t.Fatalf("auto 合并不同 SHA 必须拒绝: %v", err)
	}
	// 审核结论 fail（Passed=false） -> 拒绝
	opts.IntentID, opts.ActionID = "auto-fail", "auto-fail"
	opts.SourceS = s1
	opts.Approval.SourceSHA = s1
	opts.Approval.Passed = false
	if _, err := Merge(ctx, opts); !errors.Is(err, ErrApprovalMismatch) {
		t.Fatalf("未通过审核的 commit auto 合并必须拒绝: %v", err)
	}
	// 精确 s1 + Passed -> 成功且 M 的 parent[1] 恰为 s1
	opts.IntentID, opts.ActionID = "auto-ok", "auto-ok"
	opts.Approval.Passed = true
	res, err := Merge(ctx, opts)
	if err != nil {
		t.Fatalf("同一通过 commit auto 合并应成功: %v", err)
	}
	if err := VerifyMergeCommit(ctx, repo, res.MergeSHA, base, s1); err != nil {
		t.Fatalf("M parents 不精确: %v", err)
	}
	_ = missionRef
}

func TestManualApprovalIsExactSHAAndCannotSkipScope(t *testing.T) {
	ctx := context.Background()
	repo, base, missionDir, missionRef, _ := setupMissionMerge(t, "run-man")

	candDir := filepath.Join(t.TempDir(), "cand-man")
	gitRun(t, repo, "branch", "cand-man-br", base)
	gitRun(t, repo, "worktree", "add", candDir, "cand-man-br")
	// 候选改动了 owns 外的 internal/bar
	writeRepoFile(t, candDir, "internal/bar/evil.txt", "out of scope\n")
	sBad := commitAll(t, candDir, "out of scope change")

	auditDir := filepath.Join(t.TempDir(), "audit")
	// 1. manual 审批通过 sBad，但 owns 只有 internal/foo：范围审计必须阻断（人工批准不豁免范围）
	opts := manualMergeOpts(repo, missionDir, missionRef, auditDir, "man-scope", base, sBad, []string{"internal/foo"})
	if _, err := Merge(ctx, opts); err == nil {
		t.Fatal("manual approval 不得跳过 owns 范围审计")
	}
	var se *ScopeError
	opts.IntentID, opts.ActionID = "man-scope2", "man-scope2"
	if _, err := Merge(ctx, opts); !errors.As(err, &se) {
		// 也可由 ScopeError 包装，但 checkApprovalAndScope 直接返回 AuditDiff 的 *ScopeError
		t.Fatalf("期望 ScopeError，实际: %v", err)
	}

	// 2. 合法范围内 sGood，但审批的是旧 SHA sOld -> 拒绝
	gitRun(t, repo, "branch", "cand-man-good", base)
	gitRun(t, repo, "branch", "-f", "cand-man-good", sBad) // reset ref target below via worktree
	gitRun(t, candDir, "checkout", "-B", "cand-man-good", base)
	writeRepoFile(t, candDir, "internal/foo/ok.txt", "ok\n")
	sOld := commitAll(t, candDir, "good old")
	writeRepoFile(t, candDir, "internal/foo/ok.txt", "ok v2\n")
	sNew := commitAll(t, candDir, "good new")

	opts2 := manualMergeOpts(repo, missionDir, missionRef, auditDir, "man-sha", base, sNew, []string{"internal/foo"})
	opts2.Approval.SourceSHA = sOld // 旧批准票
	if _, err := Merge(ctx, opts2); !errors.Is(err, ErrApprovalMismatch) {
		t.Fatalf("旧 approval 不能批准新 SHA: %v", err)
	}
	// 3. 精确 SHA + 范围匹配 -> 成功
	opts2.IntentID, opts2.ActionID = "man-ok", "man-ok"
	opts2.Approval.SourceSHA = sNew
	res, err := Merge(ctx, opts2)
	if err != nil || res.Status != "done" {
		t.Fatalf("合法 manual merge 失败: %+v %v", res, err)
	}
}

func TestPublishRewriteNeverChangesPastMission(t *testing.T) {
	ctx := context.Background()
	repo, base, missionDir, missionRef, _ := setupMissionMerge(t, "run-rw")

	candDir := filepath.Join(t.TempDir(), "cand-rw")
	gitRun(t, repo, "branch", "cand-rw-br", base)
	gitRun(t, repo, "worktree", "add", candDir, "cand-rw-br")
	writeRepoFile(t, candDir, "internal/foo/v.txt", "first published\n")
	s1 := commitAll(t, candDir, "publish v1")

	auditDir := filepath.Join(t.TempDir(), "audit")
	opts := manualMergeOpts(repo, missionDir, missionRef, auditDir, "pub-v1", base, s1, []string{"internal/foo"})
	res1, err := Merge(ctx, opts)
	if err != nil {
		t.Fatalf("第一次发布失败: %v", err)
	}
	m1 := res1.MergeSHA
	if err := VerifyMergeCommit(ctx, repo, m1, base, s1); err != nil {
		t.Fatal(err)
	}
	pastRecordBefore := readFile(t, filepath.Join(auditDir, "publication-pub-v1.json"))

	// 重写候选分支名指向新 commit s2（分支名相同、OID 改变）
	writeRepoFile(t, candDir, "internal/foo/v.txt", "rewritten second\n")
	s2 := commitAll(t, candDir, "publish v2 rewritten")
	if s2 == s1 {
		t.Fatal("s2 应不同于 s1")
	}

	// 用旧 approval（SourceSHA=s1）发布 s2 必须拒绝
	badOpts := manualMergeOpts(repo, missionDir, missionRef, auditDir, "pub-v2-bad", m1, s2, []string{"internal/foo"})
	badOpts.Approval.SourceSHA = s1
	if _, err := Merge(ctx, badOpts); !errors.Is(err, ErrApprovalMismatch) {
		t.Fatalf("旧 approval 不得发布重写后的新 SHA: %v", err)
	}

	// 用同一 ActionID "pub-v1" 重新提交不同 OriginH/SourceS 也必须拒绝且不改写历史记录
	replayOpts := manualMergeOpts(repo, missionDir, missionRef, auditDir, "pub-v1", m1, s2, []string{"internal/foo"})
	if _, err := Merge(ctx, replayOpts); err == nil {
		t.Fatal("同 ActionID 不同内容不得重放发布")
	}

	// 历史 mission 提交 m1 及其 parent/tree 完全未变，仍含 m1；past 记录字节未变
	if err := VerifyMergeCommit(ctx, repo, m1, base, s1); err != nil {
		t.Fatalf("已发布历史提交被改变: %v", err)
	}
	if !IsMergedInto(ctx, repo, m1, missionRef) {
		t.Fatal("mission 历史应保留原 merge commit m1 为祖先")
	}
	if after := readFile(t, filepath.Join(auditDir, "publication-pub-v1.json")); after != pastRecordBefore {
		t.Fatal("历史发布记录被后续重写修改")
	}

	// 用全新 actionID 与精确 s2 approval 发布新提交是允许的，且只新增 merge，不改写 m1
	okOpts := manualMergeOpts(repo, missionDir, missionRef, auditDir, "pub-v2-ok", m1, s2, []string{"internal/foo"})
	res2, err := Merge(ctx, okOpts)
	if err != nil {
		t.Fatalf("新 approval 发布新 commit 应成功: %v", err)
	}
	if err := VerifyMergeCommit(ctx, repo, res2.MergeSHA, m1, s2); err != nil {
		t.Fatalf("第二次 merge parents 应为 [m1 s2]: %v", err)
	}
	if !IsMergedInto(ctx, repo, m1, missionRef) || !IsMergedInto(ctx, repo, s1, missionRef) {
		t.Fatal("第二次发布后旧提交仍必须在 mission 历史中")
	}
}
