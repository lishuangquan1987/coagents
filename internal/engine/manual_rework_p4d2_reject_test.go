package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
)

func p4d2PkgJSON(t *testing.T, e *Engine, runID, pkgID string) string {
	t.Helper()
	b, err := json.Marshal(pkgFromProj(e.Projection(), runID, pkgID))
	if err != nil {
		t.Fatalf("marshal pkg state: %v", err)
	}
	return string(b)
}

func p4d2PendingFileJSON(t *testing.T, repo, runID, pkgID string) string {
	t.Helper()
	b, err := os.ReadFile(manualPendingPath(repo, runID, pkgID))
	if err != nil {
		t.Fatalf("read pending file bytes: %v", err)
	}
	return string(b)
}

// p4d2AssertNoManualReworkSideEffects 断言一次被拒的 manual.rework 没有改包/步骤/pending 文件/mission/refs/版本。
func p4d2AssertNoManualReworkSideEffects(t *testing.T, stage string, e *Engine, env *autoMergeEnv, runID, pkgID string,
	pkgBefore, pcBefore, refsBefore, missionBefore string, stepsBefore int, versionBefore uint64, rwBefore, codeBefore int) {
	t.Helper()
	pr := e.Projection()
	run := pr.Runs[runID]
	if got := p4d2PkgJSON(t, e, runID, pkgID); got != pkgBefore {
		t.Fatalf("%s: 拒绝不得改动 PackageState:\nbefore=%s\nafter =%s", stage, pkgBefore, got)
	}
	if run.PendingManualRework != nil {
		t.Fatalf("%s: 拒绝不得写入 PendingManualRework: %+v", stage, run.PendingManualRework)
	}
	if len(run.StepOrder) != stepsBefore {
		t.Fatalf("%s: 拒绝不得新增/删除步骤: %d -> %d (%v)", stage, stepsBefore, len(run.StepOrder), run.StepOrder)
	}
	if run.Version != versionBefore {
		t.Fatalf("%s: rejected/ErrBadCommand 不得推进 run 版本: %d -> %d", stage, versionBefore, run.Version)
	}
	if got := p4d2PendingFileJSON(t, env.repo, runID, pkgID); got != pcBefore {
		t.Fatalf("%s: 拒绝不得改/失效既有待验收文件:\nbefore=%s\nafter =%s", stage, pcBefore, got)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != missionBefore {
		t.Fatalf("%s: 拒绝不得移动 mission: %s -> %s", stage, missionBefore, got)
	}
	if got := autoGitOK(t, env.repo, "for-each-ref", "--format=%(refname) %(objectname)"); got != refsBefore {
		t.Fatalf("%s: 拒绝不得新建/改写 refs:\nbefore=%s\nafter =%s", stage, refsBefore, got)
	}
	gotPkg := pkgFromProj(pr, runID, pkgID)
	if gotPkg.ReworkRounds != rwBefore || gotPkg.CodeVersion != codeBefore {
		t.Fatalf("%s: 拒绝不得耗轮/推进 CodeVersion: rw %d->%d code %d->%d", stage, rwBefore, gotPkg.ReworkRounds, codeBefore, gotPkg.CodeVersion)
	}
}

// TestManualReworkRejectsPublishedCandidateWithoutFixBase 覆盖已发布/已合入候选的明确拒绝（无 fix base；P4d 不支持
// FixFiles/新 worktree），且零副作用（不建 Fix commit/分支/worktree、不动 mission/pending/包/步骤）：
//   - 真实 package.merge 发布后（PkgPublished + MergeCommit）再 manual.rework；
//   - 候选已被外部合入 mission（包仍在 PkgPassed + 有效 pending，Git 祖先证明已发布）；
//   - legacy package.publish 的只读 published（无真实 MergeCommit）。
func TestManualReworkRejectsPublishedCandidateWithoutFixBase(t *testing.T) {
	t.Run("published package is rejected without fix base", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-published", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		runID := env.runID
		const pkgID = "WP-1"
		specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
			agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		cand := manualGatedPassPending(t, env, e, pkgID, specs, "p4d2-published")
		digest := pkgFromProj(e.Projection(), runID, pkgID).PendingDigest
		resM, errM := manualMergeCmd(e, "p4d2-published-merge", runID, pkgID, cand, digest, nil)
		if errM != nil || !resM.Accepted || resM.Status != PkgPublished {
			t.Fatalf("前置：真实人工合并应发布: res=%+v err=%v", resM, errM)
		}
		beforeProj := e.Projection()
		beforePkg := pkgFromProj(beforeProj, runID, pkgID)
		beforeRun := beforeProj.Runs[runID]
		if beforePkg.Status != PkgPublished || beforePkg.MergeCommit == "" || beforePkg.PendingDigest != digest {
			t.Fatalf("前置：应 PkgPublished + MergeCommit + 保留 pending 审计: %+v", beforePkg)
		}
		refsBefore := autoGitOK(t, env.repo, "for-each-ref", "--format=%(refname) %(objectname)")
		missionBefore := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
		worktreesBefore := autoGitOK(t, env.repo, "worktree", "list", "--porcelain")
		stepsBefore := len(beforeRun.StepOrder)
		pcBefore, pcOK := manualReadPending(t, env.repo, runID, pkgID)
		if !pcOK || !pcBefore.Published || pcBefore.Invalidated {
			t.Fatalf("前置：已发布 pending 文件应 Published 且未失效: %+v", pcBefore)
		}

		res, err := manualReworkCmd(e, "p4d2-published-rework", runID, pkgID, cand, "尝试对已发布候选人工打回", nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" {
			t.Fatalf("已发布候选 manual.rework 必须 rejected+ErrBadCommand: res=%+v err=%v", res, err)
		}
		for _, want := range []string{"已发布", "fix base", "FixFiles", "新 worktree"} {
			if !strings.Contains(res.Reason, want) {
				t.Fatalf("已发布拒绝原因应明确含 %q: %q", want, res.Reason)
			}
		}
		after := e.Projection()
		afterRun := after.Runs[runID]
		afterPkg := pkgFromProj(after, runID, pkgID)
		if afterRun.PendingManualRework != nil || len(afterRun.StepOrder) != stepsBefore || !reflect.DeepEqual(afterPkg, beforePkg) ||
			afterRun.Version != beforeRun.Version {
			t.Fatalf("已发布拒绝必须零副作用（无 pending rework/新步骤/包变更/版本推进）: pkg=%+v pending=%+v", afterPkg, afterRun.PendingManualRework)
		}
		pcAfter, okAfter := manualReadPending(t, env.repo, runID, pkgID)
		if !okAfter || !pcAfter.Published || pcAfter.Invalidated || pcAfter.MergeCommit != beforePkg.MergeCommit || pcAfter.Digest != digest {
			t.Fatalf("已发布拒绝不得改 pending 文件（不得标记失效/覆盖 Published）: %+v ok=%v", pcAfter, okAfter)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != missionBefore || autoMergeCount(t, env.repo, env.missionRef) != "1" {
			t.Fatalf("已发布拒绝不得再次 merge/移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		if got := autoGitOK(t, env.repo, "for-each-ref", "--format=%(refname) %(objectname)"); got != refsBefore {
			t.Fatalf("已发布拒绝不得新建 Fix ref/分支/提交:\nbefore=%s\nafter =%s", refsBefore, got)
		}
		if got := autoGitOK(t, env.repo, "worktree", "list", "--porcelain"); got != worktreesBefore {
			t.Fatalf("已发布拒绝不得新建 Fix worktree:\nbefore=%s\nafter =%s", worktreesBefore, got)
		}
		// 不得写 manual-rework 事件（rejected 零副作用）。
		js, rerr := e.Store().ReadEvents(runID)
		if rerr != nil {
			t.Fatal(rerr)
		}
		for _, rec := range js.Records {
			if rec.Kind == "manual-rework" {
				t.Fatalf("已发布候选拒绝不得写 manual-rework 事件: %s", rec.Body)
			}
		}
	})

	t.Run("candidate already merged into mission is rejected as published without fix base", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-extmerged", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		runID := env.runID
		const pkgID = "WP-1"
		specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
			agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		cand := manualGatedPassPending(t, env, e, pkgID, specs, "p4d2-extmerged")
		pre := pkgFromProj(e.Projection(), runID, pkgID)
		digest := pre.PendingDigest
		if pre.Status != PkgPassed || digest == "" || pre.PendingCandidateSHA != cand || pre.MergeCommit != "" {
			t.Fatalf("前置：应 PkgPassed + 有效 pending: %+v", pre)
		}
		// 外部 git 直接把候选合入 mission（没有本引擎动作/迁移审计）：候选已是 mission 祖先 → 已发布。
		autoGitOK(t, env.missionDir, "merge", "--no-ff", "-m", "external merge of candidate", cand)
		extHead := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
		if !strings.Contains(autoGitOK(t, env.repo, "rev-list", "--parents", "-n", "1", extHead), cand) {
			t.Fatalf("前置：外部 merge 应以候选为父: %s", extHead)
		}
		beforePkg := p4d2PkgJSON(t, e, runID, pkgID)
		beforePC := p4d2PendingFileJSON(t, env.repo, runID, pkgID)
		refsBefore := autoGitOK(t, env.repo, "for-each-ref", "--format=%(refname) %(objectname)")
		beforeRun := e.Projection().Runs[runID]

		res, err := manualReworkCmd(e, "p4d2-extmerged-rework", runID, pkgID, cand, "尝试对已合入 mission 的候选人工打回", nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" {
			t.Fatalf("已合入 mission 的候选 manual.rework 必须 rejected: res=%+v err=%v", res, err)
		}
		for _, want := range []string{"已合入 mission", "已发布", "fix base", "FixFiles", "新 worktree"} {
			if !strings.Contains(res.Reason, want) {
				t.Fatalf("已合入候选拒绝原因应含 %q: %q", want, res.Reason)
			}
		}
		p4d2AssertNoManualReworkSideEffects(t, "external-merged", e, env, runID, pkgID, beforePkg, beforePC, refsBefore, extHead,
			len(beforeRun.StepOrder), beforeRun.Version, pre.ReworkRounds, pre.CodeVersion)
		if pc, ok := manualReadPending(t, env.repo, runID, pkgID); !ok || pc.Invalidated || pc.Published || pc.Digest != digest || pc.CandidateSHA != cand {
			t.Fatalf("已合入拒绝不得失效/发布旧 pending 文件: %+v ok=%v", pc, ok)
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
			t.Fatalf("已合入拒绝不得改写 writer HEAD: %s != %s", got, cand)
		}
	})

	t.Run("legacy package.publish readonly published rejects without fix base", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-legacypub", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		runID := env.runID
		const pkgID = "WP-1"
		autoSubmitPackages(t, e, runID, nil,
			agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, pkgID, PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		pass := autoSubmitLegacyReview(t, e, runID, pkgID, "reviewer.main", cand, "p4d2-legacypub-pass")
		if !pass.Accepted || pass.Status != PkgPassed {
			t.Fatalf("前置：legacy pass 应 PkgPassed: %+v", pass)
		}
		pubRes, pubErr := e.Submit(Command{
			ID: "p4d2-legacypub-publish", RunID: runID, Kind: CmdPublishPackage,
			Payload: mustJSON(PublishPayload{RunID: runID, PackageID: pkgID, MergeCommit: strings.Repeat("c", 40), Confirmed: true}),
		})
		if pubErr != nil || !pubRes.Accepted || pubRes.Status != PkgPublished {
			t.Fatalf("前置：legacy package.publish 应 Published: res=%+v err=%v", pubRes, pubErr)
		}
		pre := pkgFromProj(e.Projection(), runID, pkgID)
		if pre.Status != PkgPublished || pre.MergeCommit == "" {
			t.Fatalf("前置：legacy published 状态不符: %+v", pre)
		}
		beforePkg := p4d2PkgJSON(t, e, runID, pkgID)
		beforeRun := e.Projection().Runs[runID]
		refsBefore := autoGitOK(t, env.repo, "for-each-ref", "--format=%(refname) %(objectname)")
		missionBefore := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
		res, err := manualReworkCmd(e, "p4d2-legacypub-rework", runID, pkgID, cand, "尝试对 legacy published 人工打回", nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" {
			t.Fatalf("legacy published manual.rework 必须 rejected: res=%+v err=%v", res, err)
		}
		for _, want := range []string{"已发布", "fix base", "FixFiles", "新 worktree"} {
			if !strings.Contains(res.Reason, want) {
				t.Fatalf("legacy published 拒绝原因应含 %q: %q", want, res.Reason)
			}
		}
		after := e.Projection()
		if after.Runs[runID].PendingManualRework != nil || len(after.Runs[runID].StepOrder) != len(beforeRun.StepOrder) ||
			p4d2PkgJSON(t, e, runID, pkgID) != beforePkg || after.Runs[runID].Version != beforeRun.Version {
			t.Fatalf("legacy published 拒绝必须零副作用: pkg=%s", p4d2PkgJSON(t, e, runID, pkgID))
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != missionBefore {
			t.Fatalf("legacy published 拒绝不得移动 mission: %s -> %s", missionBefore, got)
		}
		if got := autoGitOK(t, env.repo, "for-each-ref", "--format=%(refname) %(objectname)"); got != refsBefore {
			t.Fatalf("legacy published 拒绝不得新建 refs/Fix commit: before=%s after=%s", refsBefore, got)
		}
	})
}

// TestManualReworkRejectsBadBindingsWithoutSideEffects 逐项覆盖参数/绑定/候选错配的严格拒绝与零副作用：
// 空/未知 Command.RunID（无 active 回退）、payload.runId 不一致、空/未知 PackageID、Confirmed=false、空白 Reason/Actor、
// 空/错 CandidateSHA；以及已核验候选字段不一致/全部缺失（不能凭 payload 或当前 HEAD 授权）。
// 每个拒绝都必须是 Accepted=false/Status=rejected/ErrBadCommand（错误分类含 ErrCandidateMismatch/ErrNotFound），
// 不改包/步骤/pending 文件/mission/refs/版本，也不耗轮；合法 payload 仍可成功（最后的恢复验证）。
func TestManualReworkRejectsBadBindingsWithoutSideEffects(t *testing.T) {
	env := newAutoMergeEnv(t, "run-p4d2-badbind", nil)
	normalRunner := autoNormalRunner()
	resumeWriter := autoWriterRunner(
		func(spec StepSpec) string { return "src/a.txt" },
		func(spec StepSpec) string { return "package WP-1 manual rework (badbind final)\n" },
	)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.Kind == StepKindResume {
			return resumeWriter.Run(ctx, spec, emit)
		}
		return normalRunner.Run(ctx, spec, emit)
	}))
	runID := env.runID
	const pkgID = "WP-1"
	specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
		agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	cand := manualGatedPassPending(t, env, e, pkgID, specs, "p4d2-badbind")
	pre := pkgFromProj(e.Projection(), runID, pkgID)
	digest := pre.PendingDigest
	if pre.Status != PkgPassed || !pre.ReviewPassed || pre.ApprovedSHA != cand || pre.ReviewCandidateSHA != cand ||
		pre.PendingCandidateSHA != cand || pre.PendingDigest == "" || pre.PendingManualOnly {
		t.Fatalf("前置：应完整 gated pass + 有效 pending: %+v", pre)
	}
	beforePkg := p4d2PkgJSON(t, e, runID, pkgID)
	beforePC := p4d2PendingFileJSON(t, env.repo, runID, pkgID)
	refsBefore := autoGitOK(t, env.repo, "for-each-ref", "--format=%(refname) %(objectname)")
	missionBefore := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
	beforeRun := e.Projection().Runs[runID]
	stepsBefore := len(beforeRun.StepOrder)
	verBefore := beforeRun.Version

	type tc struct {
		name      string
		mutate    func(*Command, *ManualReworkPayload)
		wantErr   error
		wantInMsg string
	}
	cases := []tc{
		{"empty Command.RunID no active fallback", func(c *Command, p *ManualReworkPayload) { c.RunID = "" }, ErrBadCommand, "Command.RunID"},
		{"blank Command.RunID", func(c *Command, p *ManualReworkPayload) { c.RunID = "   " }, ErrBadCommand, "Command.RunID"},
		{"payload.runId mismatch", func(c *Command, p *ManualReworkPayload) { p.RunID = "run-other" }, ErrCandidateMismatch, "payload.runId"},
		{"unknown run", func(c *Command, p *ManualReworkPayload) { c.RunID = "run-missing"; p.RunID = "run-missing" }, ErrNotFound, "找不到 run"},
		{"empty packageId", func(c *Command, p *ManualReworkPayload) { p.PackageID = "" }, ErrBadCommand, "packageId"},
		{"blank packageId", func(c *Command, p *ManualReworkPayload) { p.PackageID = "  " }, ErrBadCommand, "packageId"},
		{"unknown package", func(c *Command, p *ManualReworkPayload) { p.PackageID = "WP-NOPE" }, ErrNotFound, "WP-NOPE"},
		{"confirmed false", func(c *Command, p *ManualReworkPayload) { p.Confirmed = false }, ErrBadCommand, "Confirmed=true"},
		{"empty reason", func(c *Command, p *ManualReworkPayload) { p.Reason = "" }, ErrBadCommand, "Reason"},
		{"blank reason", func(c *Command, p *ManualReworkPayload) { p.Reason = " \t " }, ErrBadCommand, "Reason"},
		{"empty actor", func(c *Command, p *ManualReworkPayload) { p.Actor = "" }, ErrBadCommand, "Actor"},
		{"blank actor", func(c *Command, p *ManualReworkPayload) { p.Actor = "  " }, ErrBadCommand, "Actor"},
		{"empty candidate", func(c *Command, p *ManualReworkPayload) { p.CandidateSHA = "" }, ErrCandidateMismatch, "candidateSha"},
		{"wrong candidate", func(c *Command, p *ManualReworkPayload) { p.CandidateSHA = strings.Repeat("b", 40) }, ErrCandidateMismatch, "不一致"},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id := "p4d2-badbind-" + string(rune('a'+i))
			res, err := manualReworkCmd(e, id, runID, pkgID, cand, "人工打回原因", c.mutate)
			if err == nil || !errors.Is(err, ErrBadCommand) || c.wantErr != nil && !errors.Is(err, c.wantErr) {
				t.Fatalf("应 rejected + ErrBadCommand（含 %v）: res=%+v err=%v", c.wantErr, res, err)
			}
			if res.Accepted || res.Status != "rejected" || res.Duplicate || !strings.Contains(res.Reason, c.wantInMsg) {
				t.Fatalf("拒绝结果分类/原因不符: res=%+v err=%v（应含 %q）", res, err, c.wantInMsg)
			}
			p4d2AssertNoManualReworkSideEffects(t, c.name, e, env, runID, pkgID, beforePkg, beforePC, refsBefore, missionBefore,
				stepsBefore, verBefore, pre.ReworkRounds, pre.CodeVersion)
		})
	}
	// 不一致/缺失的已核验候选字段：不能凭 payload 或当前 HEAD 授权；claim 也必须 disabled + 真实原因。
	// 用测试专用命令在 loop 内改 RunState（模拟持久状态被外部破坏/旧数据冲突），随后恢复。
	mutatePkg := func(id string, fn func(*PackageState)) {
		t.Helper()
		e.RegisterCommandHandler("test.p4d2-mutate-pkg", func(e *Engine, cmd Command) (CommandResult, error) {
			st := e.runs[runID]
			pkg := st.Packages[pkgID]
			if pkg == nil {
				return CommandResult{Accepted: false}, errors.New("test hook: package missing")
			}
			fn(pkg)
			return CommandResult{Accepted: true, RunID: runID, SessionID: st.SessionID, Status: pkg.Status}, nil
		})
		res, err := e.Submit(Command{ID: id, RunID: runID, Kind: "test.p4d2-mutate-pkg", Payload: mustJSON("go")})
		if err != nil || !res.Accepted {
			t.Fatalf("test hook %s 失败: res=%+v err=%v", id, res, err)
		}
	}
	// (a) 多候选字段不一致（ReviewCandidateSHA/ApprovedSHA/PendingCandidateSHA/…）：handler rejected + claim disabled。
	origApproved := pre.ApprovedSHA
	mutatePkg("p4d2-badbind-mutate-inconsistent", func(p *PackageState) { p.ApprovedSHA = strings.Repeat("d", 40) })
	{
		proj := e.Projection()
		stNow := proj.Runs[runID]
		sessNow := proj.Sessions[stNow.SessionID]
		pkgNow := stNow.Packages[pkgID]
		if enabled, why := manualReworkClaim(&stNow, &sessNow, pkgNow); enabled || !strings.Contains(why, "不一致") {
			t.Fatalf("候选字段不一致时 rework claim 必须 disabled + 真实不一致原因: enabled=%v why=%q", enabled, why)
		}
		if c, ok := cardByKind(proj.Cards, CardKindMerge); ok {
			// 候选字段不一致不影响 merge 自身 (仍按 pending/ReviewPassed 判定)，但 rework 动作必须 disabled + 不一致原因。
			if rw := manualCardReworkAction(t, c); rw.Enabled || !strings.Contains(rw.Reason, "不一致") {
				t.Fatalf("候选字段不一致时 merge 卡 rework 必须 disabled + 不一致原因: %+v", rw)
			}
		} else {
			t.Fatalf("前置：一致时应有 merge 卡: %v", cardIDs(proj.Cards))
		}
		beforeVer := e.Projection().Runs[runID].Version
		res, err := manualReworkCmd(e, "p4d2-badbind-inconsistent", runID, pkgID, cand, "人工打回原因", nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || !errors.Is(err, ErrCandidateMismatch) || res.Accepted || res.Status != "rejected" ||
			!strings.Contains(res.Reason, "不一致") {
			t.Fatalf("多候选字段不一致必须 rejected+ErrCandidateMismatch: res=%+v err=%v", res, err)
		}
		if got := e.Projection().Runs[runID].Version; got != beforeVer {
			t.Fatalf("候选不一致拒绝不得推进版本: %d -> %d", beforeVer, got)
		}
	}
	mutatePkg("p4d2-badbind-restore-approved", func(p *PackageState) { p.ApprovedSHA = origApproved })
	// (b) 全部已核验候选缺失：claim disabled；handler ErrCandidateMismatch；不凭当前 HEAD 自动授权。
	savedCand := *e.Projection().Runs[runID].Packages[pkgID]
	mutatePkg("p4d2-badbind-clear-candidates", func(p *PackageState) {
		p.ReviewCandidateSHA = ""
		p.PendingCandidateSHA = ""
		p.ApprovedSHA = ""
		p.PendingDigest = ""
		p.PendingManualOnly = false
	})
	{
		proj := e.Projection()
		stNow := proj.Runs[runID]
		sessNow := proj.Sessions[stNow.SessionID]
		pkgNow := stNow.Packages[pkgID]
		if enabled, why := manualReworkClaim(&stNow, &sessNow, pkgNow); enabled || !strings.Contains(why, "没有已核验的候选") {
			t.Fatalf("候选缺失时 rework claim 必须 disabled + 真实原因: enabled=%v why=%q", enabled, why)
		}
		if c, ok := cardByKind(proj.Cards, CardKindMerge); ok {
			if rw := manualCardReworkAction(t, c); rw.Enabled || !strings.Contains(rw.Reason, "没有已核验的候选") {
				t.Fatalf("候选缺失时 merge 卡 rework 必须 disabled + 原因: %+v", rw)
			}
		}
		res, err := manualReworkCmd(e, "p4d2-badbind-nocandidate", runID, pkgID, cand, "人工打回原因", nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || !errors.Is(err, ErrCandidateMismatch) || res.Accepted || res.Status != "rejected" ||
			!strings.Contains(res.Reason, "没有已核验的候选") {
			t.Fatalf("候选全部缺失必须 rejected+ErrCandidateMismatch（不能凭 payload/HEAD）: res=%+v err=%v", res, err)
		}
	}
	// 恢复真实 state 字段，验证之前所有拒绝均无残留副作用，合法命令仍能成功（会立即 resume，因为无在飞/停证条件已满足）。
	_ = savedCand
	mutatePkg("p4d2-badbind-restore-final", func(p *PackageState) {
		p.ReviewCandidateSHA = cand
		p.PendingCandidateSHA = cand
		p.ApprovedSHA = cand
		p.PendingDigest = digest
		p.PendingManualOnly = false
	})
	restored := pkgFromProj(e.Projection(), runID, pkgID)
	if restored.ReviewCandidateSHA != cand || restored.PendingDigest != digest || restored.Status != PkgPassed || !restored.ReviewPassed {
		t.Fatalf("恢复后的状态应回到 PkgPassed+有效 pending: %+v", restored)
	}
	// 合法 payload（payload.runId 非空同值）→ 无在飞且停证条件满足：立即派发 StepKindResume，旧 pending 失效。
	okRes, okErr := manualReworkCmd(e, "p4d2-badbind-valid", runID, pkgID, cand, "绑定全部合法的人工打回原因", nil)
	if okErr != nil || !okRes.Accepted || okRes.Status != "rework-dispatched" || okRes.StepID == "" {
		t.Fatalf("所有拒绝零副作用后，合法 manual.rework 应正常立即派发续改: res=%+v err=%v", okRes, okErr)
	}
	waitCond(t, 60*time.Second, "合法人工打回调用的续改完成", func() bool {
		pr := e.Projection()
		pk := pkgFromProj(pr, runID, pkgID)
		return pk.Status == PkgAwaitingReview && pr.Runs[runID].PendingManualRework == nil
	})
	if pc, ok := manualReadPending(t, env.repo, runID, pkgID); !ok || !pc.Invalidated || pc.Published {
		t.Fatalf("合法人工打回后旧 pending 应失效且未发布: %+v ok=%v", pc, ok)
	}
	if pkgF := pkgFromProj(e.Projection(), runID, pkgID); pkgF.ReworkRounds != 0 || pkgF.CodeVersion != pre.CodeVersion+1 {
		t.Fatalf("合法人工打回不应耗自动轮并应推进 CodeVersion: %+v", pkgF)
	}
}

// TestManualReworkRejectsWrongStateAutoWorkAndGitDrift 覆盖：
//   - 非允许状态（awaiting-review 无候选 / reviewing 有候选）→ rejected 零副作用；reviewing 时 approval 卡有 approve+rework
//     但 rework disabled + 真实状态原因；
//   - work=auto → rejected（仅 work=manual），零副作用、不产生人工卡；
//   - 写者 worktree 脏 / HEAD 已漂移 → rejected 零副作用（不得失效有效旧 pending 文件）；清理/新候选后行为如实。
func TestManualReworkRejectsWrongStateAutoWorkAndGitDrift(t *testing.T) {
	t.Run("wrong states are rejected without side effects", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-wrongstate", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		runID := env.runID
		const pkgID = "WP-1"
		specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
			agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, pkgID, PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		beforeRun := e.Projection().Runs[runID]
		// awaiting-review：允许状态之外；候选尚未核验（所有候选字段为空）。
		res, err := manualReworkCmd(e, "p4d2-wrongstate-awaiting-review", runID, pkgID, cand, "人工打回原因", nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" || !strings.Contains(res.Reason, "awaiting-review") {
			t.Fatalf("awaiting-review 状态必须 rejected + 真实状态原因: res=%+v err=%v", res, err)
		}
		if pr := e.Projection(); pr.Runs[runID].PendingManualRework != nil || len(pr.Runs[runID].StepOrder) != len(beforeRun.StepOrder) ||
			pr.Runs[runID].Version != beforeRun.Version {
			t.Fatalf("非允许状态拒绝必须零副作用: pending=%+v version=%d", pr.Runs[runID].PendingManualRework, pr.Runs[runID].Version)
		}
		if _, ok := manualReadPending(t, env.repo, runID, pkgID); ok {
			t.Fatal("非允许状态拒绝不得写待验收文件")
		}
		// 首片 pass → PkgReviewing + 已核验候选，但 reviewing 不在允许集合（仅未发布的 passed/awaiting-acceptance/needs-human）。
		first := autoSubmitShardRaw(t, e, runID, pkgID, specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "p4d2-wrongstate-shard-1")
		if !first.Accepted {
			t.Fatalf("首片 pass 应受理: %+v", first)
		}
		stReview := e.Projection()
		cur := pkgFromProj(stReview, runID, pkgID)
		if cur.Status != PkgReviewing || cur.ReviewCandidateSHA != cand || cur.ReviewPassed {
			t.Fatalf("前置：应 reviewing + 已核验候选: %+v", cur)
		}
		beforePkg := p4d2PkgJSON(t, e, runID, pkgID)
		beforeRun2 := stReview.Runs[runID]
		approval, ok := cardByKind(stReview.Cards, CardKindApproval)
		if !ok {
			t.Fatalf("reviewing+候选应发 approval 卡: %v", cardIDs(stReview.Cards))
		}
		if ap := manualCardPrimaryAction(t, approval); !ap.Enabled {
			t.Fatalf("approval 卡 approve 应 enabled: %+v", ap)
		}
		if rw := manualCardReworkAction(t, approval); rw.Enabled || !strings.Contains(rw.Reason, "reviewing") || !strings.Contains(rw.Reason, "不可人工打回") {
			t.Fatalf("reviewing 的 approval 卡 rework 必须 disabled + 真实状态原因: %+v", rw)
		}
		sessReview := stReview.Sessions[beforeRun2.SessionID]
		if enabled, why := manualReworkClaim(&beforeRun2, &sessReview, beforeRun2.Packages[pkgID]); enabled || !strings.Contains(why, "reviewing") {
			t.Fatalf("reviewing 状态下 claim 必须 disabled + 真实原因: enabled=%v why=%q", enabled, why)
		}
		res2, err2 := manualReworkCmd(e, "p4d2-wrongstate-reviewing", runID, pkgID, cand, "人工打回原因", nil)
		if err2 == nil || !errors.Is(err2, ErrBadCommand) || res2.Accepted || res2.Status != "rejected" ||
			!strings.Contains(res2.Reason, "reviewing") || !strings.Contains(res2.Reason, "不可人工打回") {
			t.Fatalf("reviewing 状态必须 rejected + 真实状态原因: res=%+v err=%v", res2, err2)
		}
		after := e.Projection()
		if after.Runs[runID].PendingManualRework != nil || p4d2PkgJSON(t, e, runID, pkgID) != beforePkg ||
			len(after.Runs[runID].StepOrder) != len(beforeRun2.StepOrder) || after.Runs[runID].Version != beforeRun2.Version {
			t.Fatalf("reviewing 拒绝必须零副作用: pkg=%s", p4d2PkgJSON(t, e, runID, pkgID))
		}
		if _, ok := manualReadPending(t, env.repo, runID, pkgID); ok {
			t.Fatal("reviewing 拒绝不得写待验收文件/失效不存在的 pending")
		}
	})

	t.Run("work=auto rejects and never creates manual cards", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-autowork", nil)
		e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
		runID := env.runID
		const pkgID = "WP-1"
		// 无分片 legacy 单审：work=auto 未接入自动合并时保守停在 PkgPassed（不 publish），ApprovedSHA 为真实候选。
		autoSubmitPackages(t, e, runID, nil,
			agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, pkgID, PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		pass := autoSubmitLegacyReview(t, e, runID, pkgID, "reviewer.main", cand, "p4d2-autowork-pass")
		if !pass.Accepted || pass.Status != PkgPassed {
			t.Fatalf("前置：work=auto legacy pass 应停在 PkgPassed: %+v", pass)
		}
		pre := pkgFromProj(e.Projection(), runID, pkgID)
		if pre.Status != PkgPassed || !pre.ReviewPassed || pre.ApprovedSHA != cand || pre.MergeCommit != "" {
			t.Fatalf("前置：auto PkgPassed 字段不符: %+v", pre)
		}
		pr := e.Projection()
		if _, ok := cardByKind(pr.Cards, CardKindApproval); ok {
			t.Fatal("work=auto 不得发 approval 卡")
		}
		if _, ok := cardByKind(pr.Cards, CardKindMerge); ok {
			t.Fatal("work=auto 不得发 merge 卡")
		}
		for _, c := range pr.Cards {
			for _, a := range c.Actions {
				if a.Action == CardActionRework {
					t.Fatalf("work=auto 任何卡都不得声明 rework 动作: %+v", c)
				}
			}
		}
		beforePkg := p4d2PkgJSON(t, e, runID, pkgID)
		beforeRun := pr.Runs[runID]
		missionBefore := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
		refsBefore := autoGitOK(t, env.repo, "for-each-ref", "--format=%(refname) %(objectname)")
		res, err := manualReworkCmd(e, "p4d2-autowork-rework", runID, pkgID, cand, "尝试对 work=auto 人工打回", nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" || !strings.Contains(res.Reason, "work=auto") {
			t.Fatalf("work=auto 必须 rejected（仅 work=manual）: res=%+v err=%v", res, err)
		}
		after := e.Projection()
		if after.Runs[runID].PendingManualRework != nil || p4d2PkgJSON(t, e, runID, pkgID) != beforePkg ||
			len(after.Runs[runID].StepOrder) != len(beforeRun.StepOrder) || after.Runs[runID].Version != beforeRun.Version {
			t.Fatalf("work=auto 拒绝必须零副作用: pkg=%s", p4d2PkgJSON(t, e, runID, pkgID))
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != missionBefore {
			t.Fatalf("work=auto 拒绝不得移动 mission: %s -> %s", missionBefore, got)
		}
		if got := autoGitOK(t, env.repo, "for-each-ref", "--format=%(refname) %(objectname)"); got != refsBefore {
			t.Fatalf("work=auto 拒绝不得新建 refs: before=%s after=%s", refsBefore, got)
		}
	})

	t.Run("dirty worktree and moved writer HEAD reject without invalidating pending", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d2-gitdrift", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		runID := env.runID
		const pkgID = "WP-1"
		specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
			agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		cand := manualGatedPassPending(t, env, e, pkgID, specs, "p4d2-gitdrift")
		pre := pkgFromProj(e.Projection(), runID, pkgID)
		digest := pre.PendingDigest
		beforePkg := p4d2PkgJSON(t, e, runID, pkgID)
		pcBefore := p4d2PendingFileJSON(t, env.repo, runID, pkgID)
		refsBefore := autoGitOK(t, env.repo, "for-each-ref", "--format=%(refname) %(objectname)")
		missionBefore := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
		beforeRun := e.Projection().Runs[runID]
		stepsBefore := len(beforeRun.StepOrder)
		verBefore := beforeRun.Version

		// (1) 脏写者 worktree：真实拒绝，旧 pending 不被失效（失败即零副作用，可清理后重试）。
		autoWrite(t, env.wtPath, "src/a.txt", "uncommitted dirty edit for manual rework test\n")
		res, err := manualReworkCmd(e, "p4d2-gitdrift-dirty", runID, pkgID, cand, "脏 worktree 上尝试人工打回", nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" ||
			!strings.Contains(res.Reason, "未提交改动") {
			t.Fatalf("脏 worktree 必须 rejected + 真实原因: res=%+v err=%v", res, err)
		}
		p4d2AssertNoManualReworkSideEffects(t, "dirty-worktree", e, env, runID, pkgID, beforePkg, pcBefore, refsBefore, missionBefore,
			stepsBefore, verBefore, pre.ReworkRounds, pre.CodeVersion)
		if pc, ok := manualReadPending(t, env.repo, runID, pkgID); !ok || pc.Invalidated || pc.Digest != digest || pc.CandidateSHA != cand {
			t.Fatalf("脏 worktree 拒绝不得失效/改写有效旧 pending 文件: %+v ok=%v", pc, ok)
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
			t.Fatalf("脏 worktree 拒绝不得改写/提交候选 HEAD: %s != %s", got, cand)
		}
		// 清理脏现场后重试合法（同一动作 ID 因 rejected 未被缓存，可重新校验）：
		autoGitOK(t, env.wtPath, "checkout", "--", "src/a.txt")
		// (2) 写者又提交了新 HEAD（未审新候选）：旧候选不得被人工打回，拒绝且零副作用。
		autoWrite(t, env.wtPath, "src/a.txt", "unaudited new commit after pending\n")
		autoGitOK(t, env.wtPath, "add", "src/a.txt")
		autoGitOK(t, env.wtPath, "commit", "-m", "unaudited moved HEAD")
		moved := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		if moved == cand {
			t.Fatal("前置：应产生新 HEAD")
		}
		refsMoved := autoGitOK(t, env.repo, "for-each-ref", "--format=%(refname) %(objectname)")
		res2, err2 := manualReworkCmd(e, "p4d2-gitdrift-moved", runID, pkgID, cand, "HEAD 漂移后尝试人工打回", nil)
		if err2 == nil || !errors.Is(err2, ErrBadCommand) || res2.Accepted || res2.Status != "rejected" ||
			!strings.Contains(res2.Reason, "HEAD") || !strings.Contains(res2.Reason, "不符") {
			t.Fatalf("HEAD 漂移必须 rejected + 真实原因: res=%+v err=%v", res2, err2)
		}
		p4d2AssertNoManualReworkSideEffects(t, "moved-head", e, env, runID, pkgID, beforePkg, pcBefore, refsMoved, missionBefore,
			stepsBefore, verBefore, pre.ReworkRounds, pre.CodeVersion)
		if pc, ok := manualReadPending(t, env.repo, runID, pkgID); !ok || pc.Invalidated || pc.Digest != digest || pc.CandidateSHA != cand {
			t.Fatalf("HEAD 漂移拒绝不得失效/改写有效旧 pending 文件: %+v ok=%v", pc, ok)
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != moved {
			t.Fatalf("HEAD 漂移拒绝不得改写新 HEAD: %s != %s", got, moved)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != missionBefore || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("HEAD 漂移拒绝不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
	})
}
