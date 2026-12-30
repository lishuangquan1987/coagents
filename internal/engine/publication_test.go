package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
	"coagents/internal/worktree"
)

type t13Env struct {
	repo       string
	base       string
	runID      string
	wm         *worktree.Manager
	missionDir string
}

func t13Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{
		"--literal-pathspecs", "-C", dir,
		"-c", "core.hooksPath=" + filepath.Join(os.TempDir(), "t13-no-hooks"),
		"-c", "core.autocrlf=false",
		"-c", "gc.auto=0",
		"-c", "commit.gpgSign=false",
		"-c", "user.name=t13-test", "-c", "user.email=t13@test.local",
	}, args...)
	cmd := exec.CommandContext(context.Background(), "git", full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v 失败: %v (%s)", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

func t13Write(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// t13RetryNoisy 只对测试夹具里已登记的 Windows git.exe 瞬态噪声（见 autoGitNoisyText）做有限重试；
// 其它错误立即失败，避免掩盖真实的分支/worktree/Git 错误。
// 生产 worktree.Manager 在 attach 失败时已自行回滚本次新建的分支/worktree，这里不改生产语义。
func t13RetryNoisy(t *testing.T, what string, op func() error) {
	t.Helper()
	if err := t13RetryNoisyErr(what, op); err != nil {
		t.Fatal(err)
	}
}

// t13RetryNoisyErr 是 t13RetryNoisy 的错误返回核心，便于直接断言非噪声立即失败与噪声耗尽两个分支。
func t13RetryNoisyErr(what string, op func() error) error {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		err := op()
		if err == nil {
			return nil
		}
		if !autoGitNoisyText(err.Error()) {
			return fmt.Errorf("%s: %w", what, err)
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("%s failed after retries (Windows git noise persists): %w", what, lastErr)
}

// t13CreateMemberWorktree 是 t13 测试夹具创建成员 worktree 的唯一入口：仅对已登记 Windows Git 噪声重试。
func t13CreateMemberWorktree(t *testing.T, wm *worktree.Manager, memberID, baseOID string) worktree.MemberWorktree {
	t.Helper()
	var mw worktree.MemberWorktree
	t13RetryNoisy(t, "create member worktree "+memberID, func() error {
		var err error
		mw, err = wm.CreateMemberWorktreeAt(context.Background(), memberID, baseOID)
		return err
	})
	return mw
}

func t13Setup(t *testing.T, runID string) *t13Env {
	t.Helper()
	ctx := context.Background()
	repo := t.TempDir()
	t13Git(t, repo, "init", "-b", "main")
	t13Git(t, repo, "config", "user.name", "t13-test")
	t13Git(t, repo, "config", "user.email", "t13@test.local")
	t13Git(t, repo, "config", "core.autocrlf", "false")
	t13Write(t, repo, "README.md", "base\n")
	t13Write(t, repo, "shared.txt", "line1\n")
	t13Git(t, repo, "add", "README.md", "shared.txt")
	t13Git(t, repo, "commit", "-m", "base commit")
	base := t13Git(t, repo, "rev-parse", "HEAD")

	wm, err := worktree.NewManager(ctx, repo, runID, base)
	if err != nil {
		t.Fatal(err)
	}
	missionDir := filepath.Join(t.TempDir(), "mission-wt")
	t13RetryNoisy(t, "create mission worktree", func() error { return wm.CreateMissionWorktree(ctx, missionDir) })
	return &t13Env{repo: repo, base: base, runID: runID, wm: wm, missionDir: missionDir}
}

func (e *t13Env) candidate(t *testing.T, memberID, rel, content string) (string, string) {
	t.Helper()
	mw := t13CreateMemberWorktree(t, e.wm, memberID, "")
	t13Write(t, mw.Path, rel, content)
	t13Git(t, mw.Path, "add", rel)
	t13Git(t, mw.Path, "commit", "-m", "candidate "+memberID)
	sha := t13Git(t, mw.Path, "rev-parse", "HEAD")
	return sha, mw.Path
}

func t13PassVerdictJSON(t *testing.T, acs ...string) []byte {
	t.Helper()
	type item struct {
		AC       string `json:"ac"`
		Pass     bool   `json:"pass"`
		Evidence string `json:"evidence"`
	}
	items := make([]item, 0, len(acs))
	for _, ac := range acs {
		items = append(items, item{AC: ac, Pass: true, Evidence: "verified"})
	}
	b, err := json.Marshal(map[string]any{"items": items, "overall": "pass"})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAutoMergeWaitsForCompleteReviewAndScope(t *testing.T) {
	ctx := context.Background()
	fmDef, err := ParseFrozenMerge("")
	if err != nil || fmDef.Work != "auto" || fmDef.Main != "manual" {
		t.Fatalf("默认冻结配置应为 work=auto/main=manual，实际: %+v err=%v", fmDef, err)
	}
	// 冻结规则优先于外部临时传入的 Merge。
	frozenRules := &agent.FrozenRules{Merge: "work=auto,main=manual"}
	env := t13Setup(t, "r-auto-gate")
	pm, err := NewPublicationManager(PublicationConfig{
		Repo: env.repo, RunID: env.runID, Manager: env.wm,
		Merge:       FrozenMerge{Work: "manual", Main: "auto"}, // 应被 FrozenRules 覆盖
		FrozenRules: frozenRules,
	})
	if err != nil {
		t.Fatal(err)
	}
	if pm.FrozenMerge().Work != "auto" || pm.FrozenMerge().Main != "manual" {
		t.Fatalf("必须从冻结配置读取 merge，实际: %+v", pm.FrozenMerge())
	}

	cand, memberWT := env.candidate(t, "coder-a", "src/a.txt", "hello a\n")
	req := PublicationRequest{
		RunID: env.runID, PackageID: "wp-a",
		CandidateSHA: cand, ApprovedSHA: cand, BaseOID: env.base,
		Owns: []string{"src"}, RuleDigest: "rule-v1",
		MissionDir: env.missionDir, MissionRef: env.wm.MissionRef,
		Branch: "coagents/" + env.runID + "/coder-a", MemberWorktree: memberWT,
		IntentConfirmed: true,
		Gate:            GateSummary{Complete: false, Pass: true, Artifact: cand},
	}

	// 1. 分片未收齐：不可自动合并。
	dec, err := pm.AutoMergeWork(ctx, req)
	if err != nil || dec.Merged || dec.Status != PublishDeferred {
		t.Fatalf("未收齐分片不应自动合并: dec=%+v err=%v", dec, err)
	}
	if got := t13Git(t, env.repo, "rev-parse", env.wm.MissionRef); got != env.base {
		t.Fatalf("mission HEAD 不应改变: %s", got)
	}

	// 2. 审阅产物只对应旧 SHA：不可合。
	req.Gate = GateSummary{Complete: true, Pass: true, Artifact: env.base}
	req.ReviewArtifact = env.base
	if dec, _ = pm.AutoMergeWork(ctx, req); dec.Merged {
		t.Fatal("旧版本审核结果不得当作当前候选通过")
	}
	req.ReviewArtifact = cand

	// 3. 存在未决写域停止证明缺失：不合并且 needs-human。
	req.Gate = GateSummary{Complete: true, Pass: true, Artifact: cand}
	req.UnresolvedScopes = []string{"external-effect-1"}
	if dec, _ = pm.AutoMergeWork(ctx, req); dec.Merged || !dec.NeedsHuman {
		t.Fatalf("未决写域未闭合时不得自动合并: %+v", dec)
	}
	req.UnresolvedScopes = nil

	// 4. 发布意图未复核：不合。
	req.IntentConfirmed = false
	if dec, _ = pm.AutoMergeWork(ctx, req); dec.Merged {
		t.Fatal("发布意图未复核不得合并")
	}
	req.IntentConfirmed = true

	// 5. 越界改动（Owns 只声明 src，候选实际改了 root-forbidden.txt）：needs-human 且保留候选修改。
	env2 := t13Setup(t, "r-auto-scope")
	pm2, err := NewPublicationManager(PublicationConfig{Repo: env2.repo, RunID: env2.runID, Manager: env2.wm})
	if err != nil {
		t.Fatal(err)
	}
	outCand, outWT := env2.candidate(t, "coder-b", "root-forbidden.txt", "out of scope\n")
	outDec, _ := pm2.AutoMergeWork(ctx, PublicationRequest{
		RunID: env2.runID, PackageID: "wp-b",
		CandidateSHA: outCand, ApprovedSHA: outCand, BaseOID: env2.base,
		Owns: []string{"src"}, RuleDigest: "rule-v1",
		MissionDir: env2.missionDir, MissionRef: env2.wm.MissionRef,
		MemberWorktree: outWT, Branch: "coagents/" + env2.runID + "/coder-b",
		IntentConfirmed: true,
		Gate:            GateSummary{Complete: true, Pass: true, Artifact: outCand},
	})
	if outDec.Merged || !outDec.NeedsHuman {
		t.Fatalf("越界候选必须 needs-human 且不合并: %+v", outDec)
	}
	if got := t13Git(t, outWT, "rev-parse", "HEAD"); got != outCand {
		t.Fatalf("越界拒绝后候选提交应保留: %s", got)
	}

	// 6. 合法候选：门禁全过后真实合入 mission。
	dec, err = pm.AutoMergeWork(ctx, req)
	if err != nil || !dec.Merged || dec.MergeSHA == "" {
		t.Fatalf("门禁全通过的候选应自动合并成功: dec=%+v err=%v", dec, err)
	}
	if !worktree.IsMergedInto(ctx, env.repo, cand, env.wm.MissionRef) {
		t.Fatal("候选提交未进入 mission 祖先链")
	}
}

func TestManualWorkApprovalPinsExactCandidate(t *testing.T) {
	ctx := context.Background()
	env := t13Setup(t, "r-man-pin")
	pm, err := NewPublicationManager(PublicationConfig{
		Repo: env.repo, RunID: env.runID, Manager: env.wm,
		Merge: FrozenMerge{Work: "manual", Main: "manual"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cand1, memberWT := env.candidate(t, "coder-m", "src/p.txt", "v1\n")
	req := PublicationRequest{
		RunID: env.runID, PackageID: "wp-m", CandidateSHA: cand1, ApprovedSHA: cand1,
		BaseOID: env.base, Owns: []string{"src"}, RuleDigest: "rule-man",
		MissionDir: env.missionDir, MissionRef: env.wm.MissionRef,
		Branch: "coagents/" + env.runID + "/coder-m", MemberWorktree: memberWT,
		Gate: GateSummary{Complete: true, Pass: true, Artifact: cand1},
	}
	dec, err := pm.PublishWork(ctx, req)
	if err != nil || dec.Status != PublishPending || dec.Pending == nil || dec.Merged {
		t.Fatalf("work=manual 审查通过后应登记待验收而不自动合并: dec=%+v err=%v", dec, err)
	}
	pc1 := *dec.Pending
	if pc1.CandidateSHA != cand1 || pc1.Digest == "" || pc1.ApprovedAt.IsZero() {
		t.Fatalf("待验收候选记录字段不完整: %+v", pc1)
	}
	if got := t13Git(t, env.repo, "rev-parse", env.wm.MissionRef); got != env.base {
		t.Fatalf("manual 未确认前 mission 不应变化: %s", got)
	}

	// 候选分支推进到新提交 cand2（模拟页面显示最新 HEAD，但授权仍绑定 cand1）。
	t13Write(t, memberWT, "src/p.txt", "v2\n")
	t13Git(t, memberWT, "commit", "-am", "v2")
	cand2 := t13Git(t, memberWT, "rev-parse", "HEAD")

	// 1. 拿页面当前 HEAD（cand2）冒充授权合并被登记为 cand1 的候选：拒绝。
	if bad, bErr := pm.ManualApproveWork(ctx, ManualWorkRequest{
		PackageID: "wp-m", CandidateSHA: cand2, ExpectedDigest: pc1.Digest,
		ActionID: "act-pin-1", MissionDir: env.missionDir, Confirmed: true,
	}); bad.Merged || bErr == nil {
		t.Fatalf("页面当前 HEAD 不能替代绑定的 candidateSHA: %+v %v", bad, bErr)
	}
	// 2. expectedDigest 不符：拒绝。
	if bad, bErr := pm.ManualApproveWork(ctx, ManualWorkRequest{
		PackageID: "wp-m", CandidateSHA: cand1, ExpectedDigest: "digest-wrong",
		ActionID: "act-pin-2", MissionDir: env.missionDir, MemberWorktree: memberWT,
		Branch: "coagents/" + env.runID + "/coder-m", Confirmed: true,
	}); bad.Merged || bErr == nil {
		t.Fatalf("expectedDigest 不符必须拒绝: %+v %v", bad, bErr)
	}
	// 3. 重新登记 cand2 为新待验收候选后，旧 cand1 授权即过期，拒绝。
	pc2, err := pm.RegisterPendingCandidate(PublicationRequest{
		RunID: env.runID, PackageID: "wp-m", CandidateSHA: cand2, ApprovedSHA: cand2,
		BaseOID: env.base, Owns: []string{"src"}, RuleDigest: "rule-man",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 注意成员 worktree 当前 HEAD=cand2，用 cand1 + MemberWorktree 也必须因候选不匹配先拒绝。
	if bad, bErr := pm.ManualApproveWork(ctx, ManualWorkRequest{
		PackageID: "wp-m", CandidateSHA: cand1, ExpectedDigest: pc1.Digest,
		ActionID: "act-pin-3", MissionDir: env.missionDir, MemberWorktree: memberWT, Confirmed: true,
	}); bad.Merged || bErr == nil {
		t.Fatalf("被新提交取代的旧候选不得批准: %+v %v", bad, bErr)
	}
	// 4. 精确绑定 cand2 + 当前摘要 + 一次性 actionID：成功合并一次。
	okDec, err := pm.ManualApproveWork(ctx, ManualWorkRequest{
		PackageID: "wp-m", CandidateSHA: cand2, ExpectedDigest: pc2.Digest,
		ActionID: "act-pin-ok", MissionDir: env.missionDir, MemberWorktree: memberWT,
		Branch: "coagents/" + env.runID + "/coder-m", Confirmed: true,
	})
	if err != nil || !okDec.Merged {
		t.Fatalf("精确绑定候选确认后应成功合并一次: %+v %v", okDec, err)
	}
	if verr := worktree.VerifyMergeCommit(ctx, env.repo, okDec.MergeSHA, env.base, cand2); verr != nil {
		t.Fatalf("merge commit parents 不符: %v", verr)
	}
	// 5. 已发布候选再次确认：拒绝。
	if again, aErr := pm.ManualApproveWork(ctx, ManualWorkRequest{
		PackageID: "wp-m", CandidateSHA: cand2, ExpectedDigest: pc2.Digest,
		ActionID: "act-pin-again", MissionDir: env.missionDir, Confirmed: true,
	}); again.Merged || aErr == nil {
		t.Fatalf("已发布候选不得重复合并: %+v %v", again, aErr)
	}
}

func TestMergeConflictMarksNeedsHumanAndKeepsWork(t *testing.T) {
	ctx := context.Background()
	env := t13Setup(t, "r-conflict")
	// 候选分支基于 base 把 shared.txt 改为 candidate 版本。
	mw := t13CreateMemberWorktree(t, env.wm, "coder-c", "")
	t13Write(t, mw.Path, "shared.txt", "candidate version\n")
	t13Git(t, mw.Path, "commit", "-am", "candidate edit shared")
	candSHA := t13Git(t, mw.Path, "rev-parse", "HEAD")

	// mission 分支自己前进并把同一行改成冲突的 mission 版本（BaseOID 仍为 base）。
	t13Write(t, env.missionDir, "shared.txt", "mission version\n")
	t13Git(t, env.missionDir, "commit", "-am", "mission edit shared")
	missionBefore := t13Git(t, env.missionDir, "rev-parse", "HEAD")

	pm, err := NewPublicationManager(PublicationConfig{
		Repo: env.repo, RunID: env.runID, Manager: env.wm,
		Merge: FrozenMerge{Work: "auto", Main: "manual"},
	})
	if err != nil {
		t.Fatal(err)
	}
	dec, err := pm.AutoMergeWork(ctx, PublicationRequest{
		RunID: env.runID, PackageID: "wp-c", CandidateSHA: candSHA, ApprovedSHA: candSHA,
		BaseOID: env.base, Owns: []string{"shared.txt"}, RuleDigest: "rule-c",
		MissionDir: env.missionDir, MissionRef: env.wm.MissionRef,
		Branch: mw.Branch, MemberWorktree: mw.Path,
		IntentConfirmed: true,
		Gate:            GateSummary{Complete: true, Pass: true, Artifact: candSHA},
	})
	if !dec.NeedsHuman || dec.Status != PublishNeedsHuman || !errors.Is(err, worktree.ErrNeedsHuman) {
		t.Fatalf("真实 Git 冲突必须返回 NeedsHuman 且包装 worktree.ErrNeedsHuman: dec=%+v err=%v", dec, err)
	}
	if len(dec.Conflicts) == 0 || dec.Conflicts[0] != "shared.txt" {
		t.Fatalf("冲突文件列表应包含 shared.txt: %v", dec.Conflicts)
	}
	gitDir := t13Git(t, env.missionDir, "rev-parse", "--absolute-git-dir")
	if _, sErr := os.Stat(filepath.Join(gitDir, "MERGE_HEAD")); sErr != nil {
		t.Fatalf("冲突现场 MERGE_HEAD 必须保留，绝不自动 abort: %v", sErr)
	}
	content, rErr := os.ReadFile(filepath.Join(env.missionDir, "shared.txt"))
	if rErr != nil || !strings.Contains(string(content), "<<<<<<<") {
		t.Fatalf("冲突文件内容应保留冲突标记: %v %s", rErr, content)
	}
	if got := t13Git(t, env.repo, "rev-parse", env.wm.MissionRef); got != missionBefore {
		t.Fatalf("冲突后 mission ref 不应推进: got=%s want=%s", got, missionBefore)
	}
	if got := t13Git(t, mw.Path, "rev-parse", "HEAD"); got != candSHA {
		t.Fatalf("原候选分支提交不得被改写: got=%s want=%s", got, candSHA)
	}
}

func TestManualMainRefusesDirtyOrMovedTarget(t *testing.T) {
	ctx := context.Background()
	env := t13Setup(t, "r-main")
	// 在 mission 分支制造一个已合并的进展提交。
	t13Write(t, env.missionDir, "src/mission-feature.txt", "done\n")
	t13Git(t, env.missionDir, "add", "src/mission-feature.txt")
	t13Git(t, env.missionDir, "commit", "-m", "mission progress")

	verdictRaw := t13PassVerdictJSON(t, "AC-1", "AC-2")
	baseMain := FrozenMerge{Work: "auto", Main: "manual"}
	pmManual, err := NewPublicationManager(PublicationConfig{
		Repo: env.repo, RunID: env.runID, Manager: env.wm, Merge: baseMain,
	})
	if err != nil {
		t.Fatal(err)
	}
	mainReq := MainMergeRequest{
		MainDir: env.repo, TargetRef: "refs/heads/main", ExpectedHead: env.base,
		MissionRef: env.wm.MissionRef, VerdictJSON: verdictRaw, KnownACs: []string{"AC-1", "AC-2"},
		PolicyDigest: "policy-1", MergePolicyDigest: "policy-1", ActionID: "m-main-1", Confirmed: true,
	}
	res, err := pmManual.MergeMain(ctx, mainReq)
	if err != nil || res.Merged || res.Status != PublishRefused {
		t.Fatalf("main=manual 绝不自动把 mission 合回主分支: %+v %v", res, err)
	}
	if got := t13Git(t, env.repo, "rev-parse", "main"); got != env.base {
		t.Fatalf("main=manual 下 main ref 被改动: %s", got)
	}

	// 切到 main=auto 仍需逐 AC pass、目标未漂移、目录干净。
	pmAuto, err := NewPublicationManager(PublicationConfig{
		Repo: env.repo, RunID: env.runID, Manager: env.wm,
		Merge: FrozenMerge{Work: "auto", Main: "auto"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 1. 脏目录拒绝。
	t13Write(t, env.repo, "dirty-untracked.txt", "keep me\n")
	if r, _ := pmAuto.MergeMain(ctx, mainReq); r.Merged || r.Status == PublishMerged {
		t.Fatalf("目录脏时 main=auto 必须拒绝: %+v", r)
	}
	if _, sErr := os.Stat(filepath.Join(env.repo, "dirty-untracked.txt")); sErr != nil {
		t.Fatal("拒绝 dirty 时不得删除用户文件")
	}
	os.Remove(filepath.Join(env.repo, "dirty-untracked.txt"))

	// 2. HEAD 漂移拒绝。
	t13Write(t, env.repo, "main-advance.txt", "other work\n")
	t13Git(t, env.repo, "add", "main-advance.txt")
	t13Git(t, env.repo, "commit", "-m", "advance main")
	mainMoved := t13Git(t, env.repo, "rev-parse", "main")
	if r, _ := pmAuto.MergeMain(ctx, mainReq); r.Merged || !r.NeedsHuman {
		t.Fatalf("原 HEAD 漂移后 main=auto 必须拒绝: %+v", r)
	}
	if got := t13Git(t, env.repo, "rev-parse", "main"); got != mainMoved {
		t.Fatalf("漂移拒绝后 main 不应改变: %s", got)
	}

	// 3. 目标分支不是已验证 targetRef（如切到其它分支）拒绝。
	t13Git(t, env.repo, "branch", "other-branch", mainMoved)
	t13Git(t, env.repo, "checkout", "other-branch")
	if r, _ := pmAuto.MergeMain(ctx, mainReq); r.Merged {
		t.Fatal("目标分支不符时必须拒绝")
	}
	t13Git(t, env.repo, "checkout", "main")
	t13Git(t, env.repo, "reset", "--hard", env.base)

	// 4. 终验 AC 缺项或 fail 拒绝。
	failVerdict := []byte(`{"items":[{"ac":"AC-1","pass":true,"evidence":"ok"},{"ac":"AC-2","pass":false,"evidence":"bug"}],"overall":"fail"}`)
	badReq := mainReq
	badReq.VerdictJSON = failVerdict
	if r, _ := pmAuto.MergeMain(ctx, badReq); r.Merged || !r.NeedsHuman {
		t.Fatalf("终验有 AC fail 时拒绝: %+v", r)
	}
	missingAC := []byte(`{"items":[{"ac":"AC-1","pass":true,"evidence":"ok"}],"overall":"pass"}`)
	badReq.VerdictJSON = missingAC
	if r, _ := pmAuto.MergeMain(ctx, badReq); r.Merged || !r.NeedsHuman {
		t.Fatalf("终验缺 AC 时必须拒绝: %+v", r)
	}

	// 5. 全部条件满足且 main=auto：成功合回 main。
	okRes, err := pmAuto.MergeMain(ctx, mainReq)
	if err != nil || !okRes.Merged {
		t.Fatalf("合法 main=auto 应成功合回 main: %+v %v", okRes, err)
	}
	if got := t13Git(t, env.repo, "rev-parse", "main"); got != okRes.MergeSHA || got == env.base {
		t.Fatalf("main ref 未推进到 merge commit: %s", got)
	}
}

func TestMergeConfigParsingAndPriority(t *testing.T) {
	// 显式键值为空必须报错，绝不静默回默认。
	for _, bad := range []string{"work=", "work=auto,work=", "main=", `{"work":""}`, `{"unknown":"manual"}`, `{"work":"bad"}`, "work=auto,work=manual"} {
		if _, err := ParseFrozenMerge(bad); err == nil {
			t.Fatalf("非法 merge 配置 %q 必须报错", bad)
		}
	}
	fm, err := ParseFrozenMerge("work=manual,main=manual")
	if err != nil || fm.Work != "manual" || fm.Main != "manual" {
		t.Fatalf("解析 work=manual,main=manual 失败: %+v err=%v", fm, err)
	}
	// 优先级：FrozenRules.Merge 非空 > cfg.Merge > 默认。
	env := t13Setup(t, "r-prio")
	pm1, err := NewPublicationManager(PublicationConfig{
		Repo: env.repo, RunID: "r-prio-1", Manager: env.wm,
		FrozenRules: &agent.FrozenRules{Merge: "work=manual,main=manual"},
		Merge:       FrozenMerge{Work: "auto", Main: "auto"},
	})
	if err != nil || pm1.FrozenMerge().Work != "manual" || pm1.FrozenMerge().Main != "manual" {
		t.Fatalf("FrozenRules.Merge 非空应优先: %+v err=%v", pm1.FrozenMerge(), err)
	}
	// FrozenRules.Merge 为空时不把 cfg.Merge(manual) 退回 auto。
	pm2, err := NewPublicationManager(PublicationConfig{
		Repo: env.repo, RunID: "r-prio-2", Manager: env.wm,
		FrozenRules: &agent.FrozenRules{ID: "sess-1", Merge: ""},
		Merge:       FrozenMerge{Work: "manual", Main: "manual"},
	})
	if err != nil || pm2.FrozenMerge().Work != "manual" || pm2.FrozenMerge().Main != "manual" {
		t.Fatalf("FrozenRules.Merge 为空时不得把 cfg.Merge 静默退回 auto: %+v err=%v", pm2.FrozenMerge(), err)
	}
	// 两者均未指定才回落默认 auto/manual。
	pm3, err := NewPublicationManager(PublicationConfig{Repo: env.repo, RunID: "r-prio-3", Manager: env.wm})
	if err != nil || pm3.FrozenMerge().Work != "auto" || pm3.FrozenMerge().Main != "manual" {
		t.Fatalf("未指定时应用默认 work=auto/main=manual: %+v err=%v", pm3.FrozenMerge(), err)
	}
}

func TestMainMergeAuditIdempotencyAndPrechecks(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateRun("r-main-audit", store.Meta{}); err != nil {
		t.Fatal(err)
	}

	// 构造 main 与 mission 改同一文件同一行冲突的场景。
	env := t13Setup(t, "r-main-audit")
	t13Write(t, env.repo, "shared.txt", "main conflicting line\n")
	t13Git(t, env.repo, "commit", "-am", "main edit shared")
	mainHeadBefore := t13Git(t, env.repo, "rev-parse", "main")

	t13Write(t, env.missionDir, "shared.txt", "mission conflicting line\n")
	t13Git(t, env.missionDir, "commit", "-am", "mission edit shared")
	missionHead := t13Git(t, env.missionDir, "rev-parse", "HEAD")

	pm, err := NewPublicationManager(PublicationConfig{
		Repo: env.repo, RunID: env.runID, Manager: env.wm, Store: st,
		Merge: FrozenMerge{Work: "auto", Main: "auto"},
	})
	if err != nil {
		t.Fatal(err)
	}
	verdictRaw := t13PassVerdictJSON(t, "AC-1", "AC-2")
	req := MainMergeRequest{
		MainDir: env.repo, TargetRef: "refs/heads/main", ExpectedHead: mainHeadBefore,
		MissionRef: env.wm.MissionRef, VerdictJSON: verdictRaw, KnownACs: []string{"AC-1", "AC-2"},
		PolicyDigest: "p1", MergePolicyDigest: "p1", ActionID: "main-act-conflict", Confirmed: true,
	}

	// 1. 冲突时必须返回 NeedsHuman 且写 merge 审计事件（status=conflict），不改写 main HEAD。
	confDec, confErr := pm.MergeMain(ctx, req)
	if confDec.Merged || !confDec.NeedsHuman || confErr == nil {
		t.Fatalf("冲突的 main 合并应 NeedsHuman 并返回错误: %+v %v", confDec, confErr)
	}
	events, err := st.ReadEvents(env.runID)
	if err != nil {
		t.Fatal(err)
	}
	foundConflictEvent := false
	for _, ev := range events.Records {
		if ev.Kind == "merge" && strings.Contains(string(ev.Data), "main-act-conflict") && strings.Contains(string(ev.Data), `"status":"conflict"`) {
			foundConflictEvent = true
		}
	}
	if !foundConflictEvent {
		t.Fatalf("main 合并冲突分支必须写 merge 事件（含 actionId 与 status=conflict），events=%d", len(events.Records))
	}
	if got := t13Git(t, env.repo, "rev-parse", "main"); got != mainHeadBefore {
		t.Fatalf("冲突后 main ref 不应改变: %s", got)
	}

	// 冲突后的幂等：同 ActionID 同参数直接返回首次记录，不叠加执行 git merge。
	againDec, _ := pm.MergeMain(ctx, req)
	if againDec.MergeSHA != confDec.MergeSHA || againDec.Status != confDec.Status {
		t.Fatalf("同 ActionID 冲突结果应幂等返回首次结果: %+v vs %+v", againDec, confDec)
	}
	// 同 ActionID 不同参数：拒绝并返回冲突错误。
	diffReq := req
	diffReq.ActionID = "main-act-conflict"
	diffReq.TargetRef = "refs/heads/other"
	if _, dErr := pm.MergeMain(ctx, diffReq); dErr == nil {
		t.Fatal("同 ActionID 不同参数必须返回冲突错误")
	}

	// 2. 清理冲突现场（仅测试清理），验证 MERGE_HEAD 存在时拒绝叠加合并。
	if mergeHeadExists(ctx, env.repo) {
		t13Git(t, env.repo, "merge", "--abort")
	}
	gitDir := t13Git(t, env.repo, "rev-parse", "--absolute-git-dir")
	if err := os.WriteFile(filepath.Join(gitDir, "MERGE_HEAD"), []byte(mainHeadBefore+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mhReq := req
	mhReq.ActionID = "main-act-mergehead"
	if r, _ := pm.MergeMain(ctx, mhReq); r.Merged {
		t.Fatal("MERGE_HEAD 存在时必须拒绝 main 合并")
	}
	os.Remove(filepath.Join(gitDir, "MERGE_HEAD"))

	// 3. KnownACs 为空或 AllACs 含重复：拒绝。
	emptyACReq := req
	emptyACReq.KnownACs = nil
	emptyACReq.ActionID = "main-act-emptyac"
	if r, _ := pm.MergeMain(ctx, emptyACReq); r.Merged || !r.NeedsHuman {
		t.Fatalf("KnownACs 为空时不得允许 main=auto: %+v", r)
	}
	dupACReq := req
	dupACReq.VerdictJSON = nil
	dupACReq.PassedACs = []string{"AC-1", "AC-2"}
	dupACReq.AllACs = []string{"AC-1", "AC-2", "AC-2"}
	dupACReq.ActionID = "main-act-dupac"
	if r, _ := pm.MergeMain(ctx, dupACReq); r.Merged || !r.NeedsHuman {
		t.Fatalf("AllACs 含重复项时必须拒绝: %+v", r)
	}

	// 4. 换独立干净的 main 工作树与无冲突 mission 分支：验证成功合并与 ActionID 幂等。
	mainCleanDir := filepath.Join(t.TempDir(), "main-clean")
	t13Git(t, env.repo, "worktree", "add", "-b", "main-clean", mainCleanDir, mainHeadBefore)
	t13Git(t, env.missionDir, "checkout", "-b", "clean-mission", mainHeadBefore)
	t13Write(t, env.missionDir, "src/clean.txt", "clean feature\n")
	t13Git(t, env.missionDir, "add", "src/clean.txt")
	t13Git(t, env.missionDir, "commit", "-m", "clean mission file")
	cleanOID := t13Git(t, env.missionDir, "rev-parse", "HEAD")
	t13Git(t, env.missionDir, "checkout", env.wm.MissionBr)
	t13Git(t, env.missionDir, "reset", "--hard", cleanOID)

	okReq := req
	okReq.MainDir = mainCleanDir
	okReq.TargetRef = "refs/heads/main-clean"
	okReq.MissionRef = "refs/heads/clean-mission"
	okReq.ExpectedHead = mainHeadBefore
	okReq.ActionID = "main-act-ok"
	okDec, err := pm.MergeMain(ctx, okReq)
	if err != nil || !okDec.Merged || okDec.MergeSHA == "" {
		stOut := t13Git(t, mainCleanDir, "status", "--porcelain", "--untracked-files=all")
		t.Fatalf("干净且终验通过的 main=auto 应成功: %+v err=%v status=%q", okDec, err, stOut)
	}
	// 成功后同 ActionID 同参数重提：幂等返回同一 mergeCommit，不再次 merge。
	againOK, err := pm.MergeMain(ctx, okReq)
	if err != nil || againOK.MergeSHA != okDec.MergeSHA || t13Git(t, mainCleanDir, "rev-parse", "main-clean") != okDec.MergeSHA {
		t.Fatalf("main 合并成功后 ActionID 幂等重提不得重复执行: %+v err=%v", againOK, err)
	}
	_ = missionHead
}
