package workbench_test

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"coagents/internal/engine"
)

func p7eCallCounts(calls []p7eCall) (analyst, writer, reviewer int) {
	for _, c := range calls {
		switch {
		case c.WorkPackageID == "":
			analyst++
		case c.Kind == string(engine.StepKindReview):
			reviewer++
		default:
			writer++
		}
	}
	return analyst, writer, reviewer
}

func p7eAssertEnabledMergeSet(t *testing.T, got []string, want ...string) {
	t.Helper()
	gotCopy := append([]string(nil), got...)
	wantCopy := append([]string(nil), want...)
	sort.Strings(gotCopy)
	sort.Strings(wantCopy)
	if strings.Join(gotCopy, ",") != strings.Join(wantCopy, ",") {
		t.Fatalf("enabled merge 卡集合不符：got=%v want=%v", gotCopy, wantCopy)
	}
}

func p7eAssertFrozenTeam(t *testing.T, e *p7eFixture) {
	t.Helper()
	sess, ok := e.f.eng.Projection().Sessions[e.sid]
	if !ok || !sess.Frozen || sess.DefaultRole != "analyst" {
		t.Fatalf("真实 Backend 首条输入应冻结 analyst 会话：%+v", sess)
	}
	if len(sess.FrozenRules.Roles) != 5 {
		t.Fatalf("冻结团队应为 analyst 1 + coder 2 + reviewer 2 = 5 成员：%+v", sess.FrozenRules.Roles)
	}
	for _, want := range []struct{ member, role, agent, model string }{
		{"coder.c1", "coder", "dsh-a", "model-a"},
		{"coder.c2", "coder", "dsh-b", "model-b"},
		{"reviewer.r1", "reviewer", "dsh-a", "model-a"},
		{"reviewer.r2", "reviewer", "dsh-b", "model-b"},
	} {
		fr := p7FrozenMember(sess, want.member)
		if fr == nil || fr.RoleID != want.role || fr.AgentID != want.agent || fr.Model.Mode != "pick" ||
			fr.Model.InstanceID != want.agent || fr.Model.Selected != want.model {
			t.Fatalf("FrozenRules 缺少/错配成员 %s（role=%s agent=%s model=%s）：%+v", want.member, want.role, want.agent, want.model, fr)
		}
		bind, ok := sess.Bindings[want.member]
		if !ok || bind.AgentID != want.agent || bind.Model.Selected != want.model || bind.Cwd != e.f.repo {
			t.Fatalf("会话绑定 %s 应为真实实例 %s/%s 且 cwd=repo：%+v ok=%v", want.member, want.agent, want.model, bind, ok)
		}
	}
	if len(sess.FrozenRules.Binding) != 5 {
		t.Fatalf("FrozenRules.Binding 应含全部 5 个已解析成员绑定：%+v", sess.FrozenRules.Binding)
	}
	for _, want := range []struct{ member, agent string }{
		{"coder.c1", "dsh-a"}, {"coder.c2", "dsh-b"}, {"reviewer.r1", "dsh-a"}, {"reviewer.r2", "dsh-b"},
	} {
		found := false
		for _, b := range sess.FrozenRules.Binding {
			if string(b.Member) == want.member && b.AgentID == want.agent &&
				b.ModelChoice.InstanceID == want.agent && b.Cwd == e.f.repo {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("FrozenRules.Binding 缺少成员 %s 的真实解析实例 %s：%+v", want.member, want.agent, sess.FrozenRules.Binding)
		}
	}
}

// TestBackendP7PlanToManualMergeThroughRealEngine 是 P7e-1 核心真实协作闭环：
// 真实 Backend set-role-members 配置 coder.c1/c2、reviewer.r1/r2 的真实实例/模型 → M3 OpenWorkspace+SubmitInput
// 首条输入真实冻结 analyst 会话 → fake Runner 写真实 outbox spec/plan → 真实自动派发（每成员 worktree，单 shard
// 自动审阅）→ WP-1 写/审/pending（WP-2 依赖排队）→ M3 唯一 enabled 危险 merge 卡经 CardAction+确认后由真实
// Backend/Engine 执行 --no-ff package.merge → WP-2 放行/写/审/pending → 第二次 M3 合并。全程断言真实 Engine
// Projection、真实 Git 提交/merge parents、pending 文件与 M3 只读卡，不只看 UI 投影，也不直接调用 Engine 合并。
func TestBackendP7PlanToManualMergeThroughRealEngine(t *testing.T) {
	runner := p7eNewRunner(p7eChainPlan(), p7eReviewPass)
	e := p7eStart(t, runner)
	rr := p7eWaitPackages(t, e, 2)
	p7eAssertFrozenTeam(t, e)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("自动派发后不应 needs-human：%q", rr.Reason)
	}
	if rr.MissionRef != "refs/heads/coagents/"+e.runID+"/mission" || rr.BaseOID != e.base || rr.MissionDir == "" {
		t.Fatalf("规范 mission 上下文不完整：ref=%q base=%q wantBase=%q dir=%q", rr.MissionRef, rr.BaseOID, e.base, rr.MissionDir)
	}
	e.mission = rr.MissionRef
	missionDir := rr.MissionDir
	if got := p7eGitOut(t, e.f.repo, "rev-parse", e.mission); got != e.base {
		t.Fatalf("mission 初始 HEAD 应等于 run base %s，实际 %s", e.base, got)
	}

	// 1) WP-1 先写/审/pending；WP-2 因依赖尚未发布仍排队。
	pkg1 := p7eWaitPending(t, e, "WP-1")
	rr = e.run()
	if len(rr.PackageOrder) != 2 || rr.PackageOrder[0] != "WP-1" || rr.PackageOrder[1] != "WP-2" {
		t.Fatalf("包序应为 [WP-1, WP-2]：%v", rr.PackageOrder)
	}
	wt1 := p7eMemberWorktreePath(e, "coder.c1")
	wt2 := p7eMemberWorktreePath(e, "coder.c2")
	if pkg1.Worktree != wt1 || pkg1.AutoReview != true || pkg1.Assignee != "coder.c1" || pkg1.Status != engine.PkgPassed ||
		!pkg1.ReviewPassed || pkg1.PendingDigest == "" || pkg1.PendingCandidateSHA == "" || pkg1.PendingManualOnly {
		t.Fatalf("WP-1 pending 状态应绑定 coder.c1 成员 worktree/AutoReview/gated pass：%+v wantWt=%s", pkg1, wt1)
	}
	s2Queued := p7eFindStep(rr, "WP-2", engine.StepKindInitial)
	if s2Queued == nil || s2Queued.Status != engine.StepQueued || !strings.Contains(s2Queued.Reason, "依赖包 WP-1") {
		t.Fatalf("WP-2 应因依赖 WP-1 未发布排队：%+v", s2Queued)
	}
	if got := runner.writerCallsFor("WP-2"); got != 0 {
		t.Fatalf("WP-1 未发布前 WP-2 写者步骤不得被 Runner 调用：calls=%d", got)
	}
	s1 := p7eFindStep(rr, "WP-1", engine.StepKindInitial)
	if s1 == nil || s1.Status != engine.StepDone || s1.WriteState != engine.WriteWritten ||
		s1.MemberID != "coder.c1" || s1.Cwd != wt1 || s1.Worktree != wt1 {
		t.Fatalf("WP-1 写者步骤应真实完成在 coder.c1 成员 worktree：%+v", s1)
	}
	cand1 := p7eGitOut(t, wt1, "rev-parse", "HEAD")
	if cand1 == e.base || cand1 != pkg1.PendingCandidateSHA || cand1 != pkg1.ApprovedSHA {
		t.Fatalf("WP-1 真实候选 HEAD 应等于 pending/ApprovedSHA 且前进：cand=%s pending=%s approved=%s base=%s",
			cand1, pkg1.PendingCandidateSHA, pkg1.ApprovedSHA, e.base)
	}
	rv1 := p7eStepsOf(rr, "WP-1", engine.StepKindReview)
	if len(rv1) != 1 || rv1[0].Status != engine.StepDone || rv1[0].MemberID != "reviewer.r1" ||
		rv1[0].Cwd != wt1 || rv1[0].Worktree != wt1 || !rv1[0].ReadOnly || !rv1[0].TargetReview {
		t.Fatalf("WP-1 自动审阅步骤应绑定 reviewer.r1 与 coder.c1 候选 worktree：%+v", rv1)
	}
	pc1, ok := p7eReadPending(t, e, "WP-1")
	if !ok || pc1.RunID != e.runID || pc1.PackageID != "WP-1" || pc1.Published || pc1.ManualOnly ||
		pc1.CandidateSHA != cand1 || pc1.Digest != pkg1.PendingDigest || pc1.ReviewedBase != e.base {
		t.Fatalf("WP-1 真实 pending 文件应绑定精确候选/摘要/审计基点且未发布：ok=%v pc=%+v", ok, pc1)
	}
	if got := p7eGitOut(t, e.f.repo, "rev-parse", e.mission); got != e.base || p7eGitOut(t, e.f.repo, "rev-list", "--merges", "--count", e.mission) != "0" {
		t.Fatalf("WP-1 pending 但尚未经 M3 确认时 mission 不得移动：head=%s merges=%s", got, p7eGitOut(t, e.f.repo, "rev-list", "--merges", "--count", e.mission))
	}
	// M3 此时只有 WP-1 的唯一可执行 merge 卡；WP-2 尚无 pending/merge 卡。
	view := e.m3.View()
	mcs := p7eMergeCards(view)
	if len(mcs) != 1 || mcs[0].PackageID != "WP-1" {
		t.Fatalf("WP-1 pending 阶段 M3 应只有 WP-1 一张 merge 卡：%+v", mcs)
	}
	if ids := p7eEnabledMergePkgIDs(view); len(ids) != 1 || ids[0] != "WP-1" {
		t.Fatalf("WP-1 pending 阶段应只有 WP-1 merge 动作 enabled：%v", ids)
	}
	p7eAssertEnabledMergeCard(t, mcs[0], pkg1, e.runID)
	if _, ok := p7eFindMergeCard(view, "WP-2"); ok {
		t.Fatal("WP-2 尚未 pass/pending，M3 不得出现其 merge 卡")
	}

	// 2) 经 M3 危险确认合并 WP-1：mission 真实 --no-ff merge commit、pending published、main 不动。
	pub1, merge1 := p7eMergeViaM3(t, e, "WP-1")
	if merge1 == e.base || merge1 == cand1 || pub1.MergeCommit != merge1 || pub1.Status != engine.PkgPublished {
		t.Fatalf("WP-1 应真实合并产生新 merge commit：merge=%s base=%s cand=%s pkg=%+v", merge1, e.base, cand1, pub1)
	}
	pc1, ok = p7eReadPending(t, e, "WP-1")
	if !ok || !pc1.Published || pc1.MergeCommit != merge1 || pc1.CandidateSHA != cand1 || pc1.Digest != pkg1.PendingDigest {
		t.Fatalf("WP-1 pending 文件应标 Published+MergeCommit=%s：ok=%v pc=%+v", merge1, ok, pc1)
	}
	if got := p7eGitOut(t, e.f.repo, "rev-parse", e.mission); got != merge1 {
		t.Fatalf("mission HEAD 应等于 WP-1 mergeCommit %s，实际 %s", merge1, got)
	}
	if got := p7eGitOut(t, e.f.repo, "rev-list", "--merges", "--count", e.mission); got != "1" {
		t.Fatalf("合并 WP-1 后 mission 应恰有 1 个 merge commit，实际 %s", got)
	}
	parents1 := strings.Fields(p7eGitOut(t, e.f.repo, "rev-list", "--parents", "-n", "1", merge1))
	if len(parents1) != 3 || parents1[0] != merge1 || parents1[1] != e.base || parents1[2] != cand1 {
		t.Fatalf("WP-1 merge commit 应为 --no-ff parents[merge,base,cand]：%v", parents1)
	}
	gotA, readErrA := os.ReadFile(filepath.Join(missionDir, "src", "a.txt"))
	if readErrA != nil || string(gotA) != p7eCommitContent(e.run(), "WP-1", engine.StepKindInitial) {
		t.Fatalf("mission worktree 应含 WP-1 真实提交内容：err=%v content=%q", readErrA, string(gotA))
	}
	if _, err := os.Stat(filepath.Join(missionDir, "src", "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("WP-2 尚未合并，mission worktree 不应出现 src/b.txt：err=%v", err)
	}
	if got := p7eGitOut(t, e.f.repo, "rev-parse", "HEAD"); got != e.base {
		t.Fatalf("合并 WP-1 后 main HEAD 仍须为 %s，实际 %s", e.base, got)
	}
	if got := p7eGitOut(t, e.f.repo, "symbolic-ref", "-q", "HEAD"); got != "refs/heads/main" {
		t.Fatalf("main 分支不得被改写，实际 %q", got)
	}
	if got := p7eGitOut(t, e.f.repo, "status", "--porcelain"); got != "" {
		t.Fatalf("合并后 main 工作树应保持干净：%q", got)
	}
	if _, err := os.Stat(filepath.Join(e.f.repo, "src", "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("真实 merge 不得把 src/a.txt 写进 main 工作树：err=%v", err)
	}

	// 3) WP-2 被放行：真实在 coder.c2 worktree 提交/审阅 pass/pending。
	pkg2 := p7eWaitPending(t, e, "WP-2")
	rr = e.run()
	if rr.NeedsHuman || rr.Reason != "" || rr.PlanRejectedReason != "" {
		t.Fatalf("WP-2 放行并 pass 后不应 needs-human：%q", rr.Reason)
	}
	if pkg2.Worktree != wt2 || pkg2.Assignee != "coder.c2" || !pkg2.AutoReview || pkg2.Status != engine.PkgPassed ||
		!pkg2.ReviewPassed || pkg2.PendingDigest == "" || pkg2.PendingCandidateSHA == "" || pkg2.PendingManualOnly {
		t.Fatalf("WP-2 pending 状态应绑定 coder.c2 worktree/AutoReview/gated pass：%+v", pkg2)
	}
	s2 := p7eFindStep(rr, "WP-2", engine.StepKindInitial)
	if s2 == nil || s2.Status != engine.StepDone || s2.WriteState != engine.WriteWritten ||
		s2.MemberID != "coder.c2" || s2.Cwd != wt2 || s2.Worktree != wt2 {
		t.Fatalf("WP-2 写者步骤应真实完成在 coder.c2 成员 worktree：%+v", s2)
	}
	cand2 := p7eGitOut(t, wt2, "rev-parse", "HEAD")
	if cand2 == e.base || cand2 == cand1 || cand2 != pkg2.PendingCandidateSHA || cand2 != pkg2.ApprovedSHA {
		t.Fatalf("WP-2 真实候选 HEAD 应独立于 base/WP-1 且等于 pending：cand2=%s cand1=%s base=%s", cand2, cand1, e.base)
	}
	rv2 := p7eStepsOf(rr, "WP-2", engine.StepKindReview)
	if len(rv2) != 1 || rv2[0].Status != engine.StepDone || rv2[0].MemberID != "reviewer.r2" ||
		rv2[0].Cwd != wt2 || rv2[0].Worktree != wt2 || !rv2[0].ReadOnly {
		t.Fatalf("WP-2 自动审阅应由 reviewer.r2 在 coder.c2 候选 worktree 完成：%+v", rv2)
	}
	pc2, ok := p7eReadPending(t, e, "WP-2")
	if !ok || pc2.Published || pc2.ManualOnly || pc2.CandidateSHA != cand2 || pc2.Digest != pkg2.PendingDigest {
		t.Fatalf("WP-2 pending 文件应绑定精确新候选且未发布：ok=%v pc=%+v", ok, pc2)
	}
	// WP-1 已发布：其只读 merge 卡无 enabled 动作；此刻唯一 enabled merge 卡是 WP-2。
	view = e.m3.View()
	pubCard1, ok := p7eFindMergeCard(view, "WP-1")
	if !ok {
		t.Fatalf("WP-1 已发布后 M3 应保留只读 published merge 卡：%+v", view.Cards)
	}
	p7eAssertPublishedCard(t, pubCard1, *rr.Packages["WP-1"])
	card2, ok := p7eFindMergeCard(view, "WP-2")
	if !ok {
		t.Fatalf("WP-2 pending 后 M3 应有 merge 卡：%+v", view.Cards)
	}
	p7eAssertEnabledMergeCard(t, card2, pkg2, e.runID)
	if ids := p7eEnabledMergePkgIDs(view); len(ids) != 1 || ids[0] != "WP-2" {
		t.Fatalf("WP-1 已发布后应仅 WP-2 merge 动作 enabled：%v", ids)
	}

	// 4) 经 M3 危险确认合并 WP-2：第二个真实 --no-ff merge，mission 含两包文件，两包均 Published。
	pub2, merge2 := p7eMergeViaM3(t, e, "WP-2")
	if merge2 == merge1 || merge2 == cand2 || pub2.Status != engine.PkgPublished {
		t.Fatalf("WP-2 应产生第二个真实 merge commit：merge1=%s merge2=%s pkg=%+v", merge1, merge2, pub2)
	}
	rr = e.run()
	if rr.NeedsHuman || rr.Reason != "" || rr.PlanRejectedReason != "" || rr.PendingManualRework != nil {
		t.Fatalf("两包合并后不得遗留 needs-human/人工打回：run=%+v", rr)
	}
	if len(rr.ManualEvidenceRecords) != 0 {
		t.Fatalf("自动审阅 pass + 人工确认合并不得伪造人工放行证据：%+v", rr.ManualEvidenceRecords)
	}
	for _, tc := range []struct {
		id, cand, digest, merge string
	}{
		{"WP-1", cand1, pkg1.PendingDigest, merge1},
		{"WP-2", cand2, pkg2.PendingDigest, merge2},
	} {
		pkg := rr.Packages[tc.id]
		if pkg == nil || pkg.Status != engine.PkgPublished || !pkg.ReviewPassed || !pkg.AutoReview ||
			pkg.MergeCommit != tc.merge || pkg.ApprovedSHA != tc.cand || pkg.PendingCandidateSHA != tc.cand ||
			pkg.PendingDigest != tc.digest || pkg.PendingManualOnly {
			t.Fatalf("最终包 %s 应 AutoReview pass + published 精确候选/merge：%+v", tc.id, pkg)
		}
		pc, ok := p7eReadPending(t, e, tc.id)
		if !ok || !pc.Published || pc.MergeCommit != tc.merge || pc.CandidateSHA != tc.cand || pc.Digest != tc.digest || pc.ManualOnly {
			t.Fatalf("最终 pending %s 应 Published 且绑定精确摘要/merge：ok=%v pc=%+v", tc.id, ok, pc)
		}
	}
	if got := p7eGitOut(t, e.f.repo, "rev-parse", e.mission); got != merge2 {
		t.Fatalf("最终 mission HEAD 应为第二次 merge %s，实际 %s", merge2, got)
	}
	if got := p7eGitOut(t, e.f.repo, "rev-list", "--merges", "--count", e.mission); got != "2" {
		t.Fatalf("最终 mission 应恰有两个真实 merge commits，实际 %s", got)
	}
	parents2 := strings.Fields(p7eGitOut(t, e.f.repo, "rev-list", "--parents", "-n", "1", merge2))
	if len(parents2) != 3 || parents2[0] != merge2 || parents2[1] != merge1 || parents2[2] != cand2 {
		t.Fatalf("WP-2 merge commit 应为 --no-ff parents[merge2,merge1,cand2]：%v", parents2)
	}
	for _, tc := range []struct{ rel, kind, pkg string }{
		{"src/a.txt", engine.StepKindInitial, "WP-1"},
		{"src/b.txt", engine.StepKindInitial, "WP-2"},
	} {
		b, err := os.ReadFile(filepath.Join(missionDir, filepath.FromSlash(tc.rel)))
		want := p7eCommitContent(rr, tc.pkg, tc.kind)
		if err != nil || string(b) != want || want == "" {
			t.Fatalf("最终 mission worktree 文件 %s 应为 %s 真实提交内容：err=%v content=%q want=%q", tc.rel, tc.pkg, err, string(b), want)
		}
		if _, err := os.Stat(filepath.Join(e.f.repo, filepath.FromSlash(tc.rel))); !os.IsNotExist(err) {
			t.Fatalf("main 工作树不得出现 %s：err=%v", tc.rel, err)
		}
	}
	if got := p7eGitOut(t, e.f.repo, "rev-parse", "HEAD"); got != e.base {
		t.Fatalf("最终 main HEAD 必须仍为初始 base %s，实际 %s", e.base, got)
	}
	if got := p7eGitOut(t, e.f.repo, "status", "--porcelain"); got != "" {
		t.Fatalf("最终 main 工作树应保持干净：%q", got)
	}
	// M3 最终两张只读 published 卡，无任何 enabled merge 动作（绝不本地伪造可再点）。
	finalView := e.m3.View()
	finalCards := p7eMergeCards(finalView)
	if len(finalCards) != 2 {
		t.Fatalf("最终 M3 应有 WP-1/WP-2 两张 merge 卡：%+v", finalCards)
	}
	for _, tc := range []struct {
		id  string
		pkg engine.PackageState
	}{
		{"WP-1", *rr.Packages["WP-1"]}, {"WP-2", *rr.Packages["WP-2"]},
	} {
		card, ok := p7eFindMergeCard(finalView, tc.id)
		if !ok {
			t.Fatalf("最终 M3 缺少 %s merge 卡：%+v", tc.id, finalView.Cards)
		}
		p7eAssertPublishedCard(t, card, tc.pkg)
	}
	if ids := p7eEnabledMergePkgIDs(finalView); len(ids) != 0 {
		t.Fatalf("两包发布后不得再有 enabled merge 动作：%v", ids)
	}
	// 真实 Runner 只做真实步骤：1 analyst + 2 writer + 2 reviewer，无重复/假合并。
	calls := runner.snapshot()
	analystCalls, writerCalls, reviewerCalls := 0, 0, 0
	for _, c := range calls {
		switch {
		case c.WorkPackageID == "":
			analystCalls++
		case c.Kind == string(engine.StepKindReview):
			reviewerCalls++
		default:
			writerCalls++
		}
	}
	if len(calls) != 5 || analystCalls != 1 || writerCalls != 2 || reviewerCalls != 2 ||
		runner.writerCallsFor("WP-1") != 1 || runner.writerCallsFor("WP-2") != 1 {
		t.Fatalf("真实 Runner 调用序列应为 1 analyst+2 writer+2 reviewer（无额外假合并步骤）：calls=%+v", calls)
	}
}

// TestBackendP7IndependentMembersMergeBothThroughM3 覆盖 P7d C-1 的生产 Backend/M3 路径：两个不同成员独立包
// （无 depends；WP-1 coder.c1/reviewer.r1，WP-2 coder.c2/reviewer.r2）都真实 pass/pending 后，M3 同时给出两张
// enabled 危险 merge 卡；分别按正序与反序经真实确认合并均成功（不是直接调 Engine 命令）。断言真实 merge
// parents/两次 merge commit、mission 两文件、pending Published、main 不动、无 needs-human。
func TestBackendP7IndependentMembersMergeBothThroughM3(t *testing.T) {
	for _, tc := range []struct {
		name  string
		order []string
	}{
		{name: "WP-1 then WP-2", order: []string{"WP-1", "WP-2"}},
		{name: "WP-2 then WP-1", order: []string{"WP-2", "WP-1"}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			runner := p7eNewRunner(p7eIndependentPlan(), p7eReviewPass)
			e := p7eStart(t, runner)
			rr := p7eWaitPackages(t, e, 2)
			p7eAssertFrozenTeam(t, e)
			if rr.NeedsHuman || rr.Reason != "" {
				t.Fatalf("独立双包派发后不应 needs-human：%q", rr.Reason)
			}
			e.mission = rr.MissionRef
			missionDir := rr.MissionDir
			if e.mission == "" || missionDir == "" {
				t.Fatalf("独立双包运行缺少规范 mission 上下文：ref=%q dir=%q", e.mission, missionDir)
			}
			p1 := p7eWaitPending(t, e, "WP-1")
			p2 := p7eWaitPending(t, e, "WP-2")
			rr = e.run()
			if rr.NeedsHuman || rr.Reason != "" || rr.PendingManualRework != nil {
				t.Fatalf("独立双包都 pending 后不应 needs-human/人工打回：run=%+v", rr)
			}
			wt1 := p7eMemberWorktreePath(e, "coder.c1")
			wt2 := p7eMemberWorktreePath(e, "coder.c2")
			if p1.Worktree != wt1 || p2.Worktree != wt2 || p1.Assignee != "coder.c1" || p2.Assignee != "coder.c2" ||
				!p1.AutoReview || !p2.AutoReview || !p1.ReviewPassed || !p2.ReviewPassed ||
				p1.PendingDigest == "" || p2.PendingDigest == "" || p1.ReviewMember != "reviewer.r1" || p2.ReviewMember != "reviewer.r2" {
				t.Fatalf("独立包应各自绑定成员 worktree 与独立 reviewer：p1=%+v p2=%+v", p1, p2)
			}
			cands := map[string]string{"WP-1": p1.PendingCandidateSHA, "WP-2": p2.PendingCandidateSHA}
			digests := map[string]string{"WP-1": p1.PendingDigest, "WP-2": p2.PendingDigest}
			if cands["WP-1"] == "" || cands["WP-2"] == "" || cands["WP-1"] == cands["WP-2"] || cands["WP-1"] == e.base || cands["WP-2"] == e.base {
				t.Fatalf("独立候选必须不同且前进：cands=%v base=%s", cands, e.base)
			}
			if got := p7eGitOut(t, e.f.repo, "merge-base", cands["WP-1"], cands["WP-2"]); got != e.base {
				t.Fatalf("独立成员候选应只在初始 base 分叉：merge-base=%s want=%s", got, e.base)
			}
			for _, x := range []struct {
				wt, own, other, pkg, member, cand string
			}{
				{wt1, "src/a.txt", "src/b.txt", "WP-1", "coder.c1", cands["WP-1"]},
				{wt2, "src/b.txt", "src/a.txt", "WP-2", "coder.c2", cands["WP-2"]},
			} {
				if got := p7eGitOut(t, x.wt, "rev-parse", "HEAD"); got != x.cand {
					t.Fatalf("%s 工作树 HEAD 应等于其候选：got=%s want=%s", x.pkg, got, x.cand)
				}
				if _, err := os.Stat(filepath.Join(x.wt, filepath.FromSlash(x.own))); err != nil {
					t.Fatalf("%s 成员 worktree 缺少自己文件 %s：%v", x.pkg, x.own, err)
				}
				if _, err := os.Stat(filepath.Join(x.wt, filepath.FromSlash(x.other))); !os.IsNotExist(err) {
					t.Fatalf("%s 成员 worktree 不应含另一包文件 %s：err=%v", x.pkg, x.other, err)
				}
				init := p7eFindStep(rr, x.pkg, engine.StepKindInitial)
				if init == nil || string(init.MemberID) != x.member || init.Cwd != x.wt || init.Worktree != x.wt {
					t.Fatalf("%s 写者步骤应落在 %s 成员 worktree：%+v", x.pkg, x.member, init)
				}
			}
			// 两包 pending 时 M3 应同时出现两张 enabled 危险 merge 卡。
			view := e.m3.View()
			if got := p7eMergeCards(view); len(got) != 2 {
				t.Fatalf("两独立包 pending 时 M3 应有且仅有两张 merge 卡：%+v", got)
			}
			p7eAssertEnabledMergeSet(t, p7eEnabledMergePkgIDs(view), "WP-1", "WP-2")
			for _, id := range []string{"WP-1", "WP-2"} {
				card, ok := p7eFindMergeCard(view, id)
				if !ok {
					t.Fatalf("M3 缺少独立包 %s merge 卡", id)
				}
				p7eAssertEnabledMergeCard(t, card, *rr.Packages[id], e.runID)
			}
			if got := p7eGitOut(t, e.f.repo, "rev-parse", e.mission); got != e.base || p7eGitOut(t, e.f.repo, "rev-list", "--merges", "--count", e.mission) != "0" {
				t.Fatalf("未确认前两独立包不得移动 mission：head=%s merges=%s", got, p7eGitOut(t, e.f.repo, "rev-list", "--merges", "--count", e.mission))
			}

			mergeByPkg := map[string]string{}
			prevMission := e.base
			for i, pkgID := range tc.order {
				other := tc.order[1-i]
				pub, merge := p7eMergeViaM3(t, e, pkgID)
				if pub.Status != engine.PkgPublished || merge == prevMission || merge == cands[pkgID] {
					t.Fatalf("独立包 %s 第 %d 次 M3 合并应成功产生新 merge commit：pub=%+v merge=%s prev=%s", pkgID, i+1, pub, merge, prevMission)
				}
				mergeByPkg[pkgID] = merge
				rr = e.run()
				if got := p7eGitOut(t, e.f.repo, "rev-parse", e.mission); got != merge {
					t.Fatalf("合并 %s 后 mission HEAD 应为 %s，实际 %s", pkgID, merge, got)
				}
				wantCount := "1"
				if i == 1 {
					wantCount = "2"
				}
				if got := p7eGitOut(t, e.f.repo, "rev-list", "--merges", "--count", e.mission); got != wantCount {
					t.Fatalf("合并 %s 后 mission merge 数应为 %s，实际 %s", pkgID, wantCount, got)
				}
				parents := strings.Fields(p7eGitOut(t, e.f.repo, "rev-list", "--parents", "-n", "1", merge))
				if len(parents) != 3 || parents[0] != merge || parents[1] != prevMission || parents[2] != cands[pkgID] {
					t.Fatalf("%s merge parents 应为 [merge,prev,cand]=[%s,%s,%s]，实际 %v", pkgID, merge, prevMission, cands[pkgID], parents)
				}
				ownFile, otherFile := "src/a.txt", "src/b.txt"
				if pkgID == "WP-2" {
					ownFile, otherFile = "src/b.txt", "src/a.txt"
				}
				b, err := os.ReadFile(filepath.Join(missionDir, filepath.FromSlash(ownFile)))
				if err != nil || string(b) != p7eCommitContent(rr, pkgID, engine.StepKindInitial) {
					t.Fatalf("合并 %s 后 mission 应含其真实文件内容：err=%v content=%q", pkgID, err, string(b))
				}
				pc, ok := p7eReadPending(t, e, pkgID)
				if !ok || !pc.Published || pc.MergeCommit != merge || pc.CandidateSHA != cands[pkgID] || pc.Digest != digests[pkgID] {
					t.Fatalf("%s pending 应 Published 绑定 merge=%s：ok=%v pc=%+v", pkgID, merge, ok, pc)
				}
				view = e.m3.View()
				pubCard, ok := p7eFindMergeCard(view, pkgID)
				if !ok {
					t.Fatalf("合并 %s 后 M3 缺少其只读 published merge 卡", pkgID)
				}
				p7eAssertPublishedCard(t, pubCard, pub)
				if i == 0 {
					if _, err := os.Stat(filepath.Join(missionDir, filepath.FromSlash(otherFile))); !os.IsNotExist(err) {
						t.Fatalf("只合并 %s 时 mission 不应出现另一包文件 %s：err=%v", pkgID, otherFile, err)
					}
					opc, ok := p7eReadPending(t, e, other)
					if !ok || opc.Published || opc.MergeCommit != "" {
						t.Fatalf("另一独立包 %s pending 不应因本包合并提前 Published：ok=%v pc=%+v", other, ok, opc)
					}
					otherCard, ok := p7eFindMergeCard(view, other)
					if !ok {
						t.Fatalf("另一独立包 %s 仍 pending，应保留 merge 卡", other)
					}
					p7eAssertEnabledMergeCard(t, otherCard, *rr.Packages[other], e.runID)
					p7eAssertEnabledMergeSet(t, p7eEnabledMergePkgIDs(view), other)
				}
				prevMission = merge
			}
			rr = e.run()
			if rr.NeedsHuman || rr.Reason != "" || rr.PendingManualRework != nil || len(rr.ManualEvidenceRecords) != 0 {
				t.Fatalf("独立双包合并后不得遗留 needs-human/人工证据：run=%+v", rr)
			}
			for _, id := range []string{"WP-1", "WP-2"} {
				pkg := rr.Packages[id]
				pc, ok := p7eReadPending(t, e, id)
				if pkg == nil || pkg.Status != engine.PkgPublished || !pkg.ReviewPassed || !pkg.AutoReview || !ok ||
					!pc.Published || pc.MergeCommit != pkg.MergeCommit || pc.Digest != pkg.PendingDigest || pkg.MergeCommit != mergeByPkg[id] {
					t.Fatalf("独立双包最终 %s 状态/pending 不完整：pkg=%+v ok=%v pc=%+v", id, pkg, ok, pc)
				}
			}
			for _, tc := range []struct{ rel, pkg string }{{"src/a.txt", "WP-1"}, {"src/b.txt", "WP-2"}} {
				b, err := os.ReadFile(filepath.Join(missionDir, filepath.FromSlash(tc.rel)))
				if err != nil || string(b) != p7eCommitContent(rr, tc.pkg, engine.StepKindInitial) {
					t.Fatalf("最终 mission 文件 %s 应为 %s 真实提交内容：err=%v content=%q", tc.rel, tc.pkg, err, string(b))
				}
			}
			if got := p7eGitOut(t, e.f.repo, "rev-parse", e.mission); got != mergeByPkg[tc.order[1]] {
				t.Fatalf("最终 mission HEAD 应为最后一次 merge %s，实际 %s", mergeByPkg[tc.order[1]], got)
			}
			p7eAssertMainUntouched(t, e)
			finalView := e.m3.View()
			p7eAssertEnabledMergeSet(t, p7eEnabledMergePkgIDs(finalView))
			for _, id := range []string{"WP-1", "WP-2"} {
				card, ok := p7eFindMergeCard(finalView, id)
				if !ok {
					t.Fatalf("最终 M3 缺少 %s published merge 卡", id)
				}
				p7eAssertPublishedCard(t, card, *rr.Packages[id])
			}
			analystCalls, writerCalls, reviewerCalls := p7eCallCounts(runner.snapshot())
			if analystCalls != 1 || writerCalls != 2 || reviewerCalls != 2 || runner.writerCallsFor("WP-1") != 1 || runner.writerCallsFor("WP-2") != 1 {
				t.Fatalf("独立双包 Runner 应仅 1 analyst+2 writer+2 reviewer：calls=%+v", runner.snapshot())
			}
		})
	}
}

// TestBackendP7AutoReviewFailureTriggersReworkAndRepass 覆盖真实 Backend/M3 自动 rework 闭环：reviewer 首轮写
// 真实 blocker（带合法 reviewMeta）→ Engine 自动派发同 coder/同成员 worktree/同 backend session 的 rework →
// fake writer 第二次真实 commit → 新 ReviewRound/新 review step → 第二轮 pass+pending → M3 merge 卡确认后真实
// 合并新候选一次。断言没有人工提交/人工放行证据，最终 pending 绑定第二轮新 HEAD。
func TestBackendP7AutoReviewFailureTriggersReworkAndRepass(t *testing.T) {
	runner := p7eNewRunner(p7eSinglePlan(), p7eReviewFailRound1)
	e := p7eStart(t, runner)
	_ = p7eWaitPackages(t, e, 1)
	p7eAssertFrozenTeam(t, e)
	pkg := p7eWaitPending(t, e, "WP-1")
	rr := e.run()
	if rr.NeedsHuman || rr.Reason != "" || rr.PlanRejectedReason != "" || rr.PendingManualRework != nil {
		t.Fatalf("自动 rework+第二轮 pass 后不应 needs-human/人工打回：run=%+v", rr)
	}
	e.mission = rr.MissionRef
	missionDir := rr.MissionDir
	if e.mission == "" || missionDir == "" {
		t.Fatalf("自动 rework 测试缺少规范 mission：ref=%q dir=%q", e.mission, missionDir)
	}
	wt1 := p7eMemberWorktreePath(e, "coder.c1")
	if pkg.Status != engine.PkgPassed || !pkg.ReviewPassed || !pkg.AutoReview || pkg.ReviewMember != "reviewer.r1" ||
		pkg.PendingDigest == "" || pkg.PendingCandidateSHA == "" || pkg.ApprovedSHA != pkg.PendingCandidateSHA ||
		pkg.ReviewCandidateSHA != pkg.PendingCandidateSHA || pkg.PendingManualOnly || pkg.ReworkRounds != 1 ||
		pkg.CodeVersion != 2 || pkg.RetryableRework || pkg.PendingRework != nil || len(pkg.LastIssues) != 0 {
		t.Fatalf("第二轮 pass 后包状态应含 rework 计数/新候选绑定且无残留 issues：%+v", pkg)
	}
	initials := p7eStepsOf(rr, "WP-1", engine.StepKindInitial)
	reworks := p7eStepsOf(rr, "WP-1", engine.StepKindRework)
	reviews := p7eStepsOf(rr, "WP-1", engine.StepKindReview)
	if len(initials) != 1 || len(reworks) != 1 || len(reviews) != 2 {
		t.Fatalf("应恰有 1 initial writer + 1 自动 rework + 2 轮 review：initial=%d rework=%d review=%d", len(initials), len(reworks), len(reviews))
	}
	init, rw := initials[0], reworks[0]
	if init.Status != engine.StepDone || init.WriteState != engine.WriteWritten || init.MemberID != "coder.c1" ||
		init.Cwd != wt1 || init.Worktree != wt1 || init.ResultSessionID != "backend-coder.c1" {
		t.Fatalf("initial writer 步骤绑定不正确：%+v", init)
	}
	if rw.Status != engine.StepDone || rw.WriteState != engine.WriteWritten || rw.MemberID != "coder.c1" || rw.RoleID != "coder" ||
		rw.ReadOnly || rw.TargetReview || rw.Cwd != wt1 || rw.Worktree != wt1 ||
		rw.BackendSessionID != init.ResultSessionID || rw.BackendSessionID == "" || rw.ReworkAttempt != 1 || rw.Round != 1 || rw.ID == init.ID {
		t.Fatalf("自动 rework 必须复用同 coder/worktree/backend session 且为独立 rework 步骤：rw=%+v init=%+v", rw, init)
	}
	for i, rv := range reviews {
		wantRound := i + 1
		wantID := fmt.Sprintf("review-WP-1-v%d-WP-1-sh1", wantRound)
		if rv.Status != engine.StepDone || rv.MemberID != "reviewer.r1" || rv.Cwd != wt1 || rv.Worktree != wt1 ||
			!rv.ReadOnly || !rv.TargetReview || rv.ReviewRound != wantRound || rv.Round != wantRound || rv.ID != wantID {
			t.Fatalf("第 %d 轮 review 步骤不一致：%+v wantID=%s", wantRound, rv, wantID)
		}
	}
	commits := strings.Fields(p7eGitOut(t, wt1, "rev-list", "HEAD"))
	if len(commits) != 3 || commits[2] != e.base || commits[0] == commits[1] {
		t.Fatalf("自动 rework 后应 base + initial commit + rework commit 三段历史：%v base=%s", commits, e.base)
	}
	candInitial, candRework := commits[1], commits[0]
	if pkg.PendingCandidateSHA != candRework || pkg.ApprovedSHA != candRework || pkg.ReviewCandidateSHA != candRework {
		t.Fatalf("pending/Approved/ReviewCandidate 必须绑定 rework 第二轮新候选：cand=%s pkg=%+v", candRework, pkg)
	}
	if candRework == candInitial || pkg.PendingCandidateSHA == candInitial {
		t.Fatalf("rework 必须产生新 HEAD 且旧候选不得继续有效：initial=%s rework=%s", candInitial, candRework)
	}
	if _, ok := p7eReadPending(t, e, "WP-1"); !ok {
		t.Fatal("rework 后第二轮 pass 应真实登记 pending 文件")
	}
	pc, ok := p7eReadPending(t, e, "WP-1")
	if !ok || pc.CandidateSHA != candRework || pc.Digest != pkg.PendingDigest || pc.Published || pc.ManualOnly {
		t.Fatalf("pending 文件应绑定第二轮新候选且未发布：ok=%v pc=%+v", ok, pc)
	}
	view := e.m3.View()
	if got := p7eMergeCards(view); len(got) != 1 || got[0].PackageID != "WP-1" {
		t.Fatalf("第二轮 pass 后 M3 应只有 WP-1 一张 merge 卡：%+v", got)
	}
	p7eAssertEnabledMergeSet(t, p7eEnabledMergePkgIDs(view), "WP-1")
	card, ok := p7eFindMergeCard(view, "WP-1")
	if !ok {
		t.Fatal("第二轮 pass 后 M3 缺少 merge 卡")
	}
	p7eAssertEnabledMergeCard(t, card, pkg, e.runID)
	if got := p7eGitOut(t, e.f.repo, "rev-parse", e.mission); got != e.base {
		t.Fatalf("M3 确认前 mission 不得移动：%s != base %s", got, e.base)
	}

	pub, merge := p7eMergeViaM3(t, e, "WP-1")
	if merge == e.base || merge == candRework || merge == candInitial || pub.MergeCommit != merge || pub.Status != engine.PkgPublished {
		t.Fatalf("rework 后真实合并应产生新 merge commit：merge=%s base=%s candInitial=%s candRework=%s pkg=%+v", merge, e.base, candInitial, candRework, pub)
	}
	rr = e.run()
	if rr.NeedsHuman || rr.Reason != "" || rr.PendingManualRework != nil || len(rr.ManualEvidenceRecords) != 0 {
		t.Fatalf("rework 自动闭环不得留下 needs-human/人工打回/人工放行证据：run=%+v", rr)
	}
	if pub.ReworkRounds != 1 || pub.CodeVersion != 2 || !pub.ReviewPassed || !pub.AutoReview || pub.MergeCommit != merge {
		t.Fatalf("发布后 rework 计数/新候选绑定应保留：%+v", pub)
	}
	if got := p7eGitOut(t, e.f.repo, "rev-list", "--merges", "--count", e.mission); got != "1" {
		t.Fatalf("rework 后真实合并只应产生一个 merge commit，实际 %s", got)
	}
	parents := strings.Fields(p7eGitOut(t, e.f.repo, "rev-list", "--parents", "-n", "1", merge))
	if len(parents) != 3 || parents[0] != merge || parents[1] != e.base || parents[2] != candRework {
		t.Fatalf("最终 merge 必须绑定第二轮新候选 parents[merge,base,candRework]：%v", parents)
	}
	pc, ok = p7eReadPending(t, e, "WP-1")
	if !ok || !pc.Published || pc.MergeCommit != merge || pc.CandidateSHA != candRework || pc.Digest != pkg.PendingDigest {
		t.Fatalf("最终 pending 应 Published 且绑定第二轮候选/merge：ok=%v pc=%+v", ok, pc)
	}
	wantContent := p7eCommitContent(rr, "WP-1", engine.StepKindRework)
	if wantContent == "" {
		t.Fatal("final run 应保留自动 rework 步骤用于确定真实内容")
	}
	if got, err := os.ReadFile(filepath.Join(missionDir, "src", "a.txt")); err != nil || string(got) != wantContent {
		t.Fatalf("mission 应包含第二轮 rework 真实提交内容：err=%v content=%q want=%q", err, string(got), wantContent)
	}
	p7eAssertMainUntouched(t, e)
	finalView := e.m3.View()
	p7eAssertEnabledMergeSet(t, p7eEnabledMergePkgIDs(finalView))
	pubCard, ok := p7eFindMergeCard(finalView, "WP-1")
	if !ok {
		t.Fatal("最终 M3 缺少 published merge 卡")
	}
	p7eAssertPublishedCard(t, pubCard, pub)
	analystCalls, writerCalls, reviewerCalls := p7eCallCounts(runner.snapshot())
	if analystCalls != 1 || writerCalls != 2 || reviewerCalls != 2 || runner.writerCallsFor("WP-1") != 2 {
		t.Fatalf("自动 rework 应只调用 Runner 1 analyst+2 writer（initial/rework）+2 reviewer：calls=%+v", runner.snapshot())
	}
}

// TestBackendP7MissingMetaBlocksMergeCard 覆盖无效 reviewMeta 的真实 fail-closed 路径：reviewer 写合法 pass
// verdict 但缺顶层 reviewMeta 或 toolchain 为空白 → 包 needs-human、无 ReviewPassed/无 pending/无 rework/无真实
// 合并、M3 无 pending/published/enabled merge 动作；mission/main 均不动。
func TestBackendP7MissingMetaBlocksMergeCard(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       p7eReviewMode
		wantReason []string
	}{
		{
			name: "missing reviewMeta", mode: p7eReviewMissingMeta,
			wantReason: []string{"自动审阅 reviewMeta 无效", "缺少顶层 reviewMeta"},
		},
		{
			name: "empty reviewMeta toolchain", mode: p7eReviewEmptyToolchain,
			wantReason: []string{"自动审阅 reviewMeta 无效", "reviewMeta.toolchain 为空"},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			runner := p7eNewRunner(p7eSinglePlan(), tc.mode)
			e := p7eStart(t, runner)
			_ = p7eWaitPackages(t, e, 1)
			p7eAssertFrozenTeam(t, e)
			pkg := p7eWaitPkg(t, e, "WP-1", engine.PkgNeedsHuman)
			rr := e.run()
			e.mission = rr.MissionRef
			if e.mission == "" || rr.MissionDir == "" {
				t.Fatalf("运行缺少规范 mission 上下文：ref=%q dir=%q", e.mission, rr.MissionDir)
			}
			for _, want := range tc.wantReason {
				if !strings.Contains(pkg.Reason, want) {
					t.Fatalf("needs-human 原因缺少真实 reviewMeta 失败原因 %q：%q", want, pkg.Reason)
				}
			}
			if !rr.NeedsHuman || rr.Reason != pkg.Reason || pkg.AutoBlockedReason != pkg.Reason {
				t.Fatalf("无效 reviewMeta 的 needs-human 原因应在 run/pkg/autoBlocked 一致：run=%q pkg=%q auto=%q", rr.Reason, pkg.Reason, pkg.AutoBlockedReason)
			}
			if pkg.Status != engine.PkgNeedsHuman || pkg.ReviewPassed || pkg.ApprovedSHA != "" || pkg.ReviewCandidateSHA != "" ||
				pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" || pkg.PendingManualOnly || pkg.MergeCommit != "" ||
				pkg.CodeVersion != 1 || pkg.ReworkRounds != 0 {
				t.Fatalf("无效 reviewMeta 绝不能留下 pass/pending/candidate/merge 证据：%+v", pkg)
			}
			if _, ok := p7eReadPending(t, e, "WP-1"); ok {
				t.Fatal("无效 reviewMeta 不得写 pending 候选文件")
			}
			reviews := p7eStepsOf(rr, "WP-1", engine.StepKindReview)
			if len(reviews) != 1 || reviews[0].Status != engine.StepDone {
				t.Fatalf("无效 reviewMeta 只应执行一次 review 且不再派审：%+v", reviews)
			}
			if reworks := p7eStepsOf(rr, "WP-1", engine.StepKindRework); len(reworks) != 0 {
				t.Fatalf("无效 reviewMeta 不得自动 rework：%+v", reworks)
			}
			view := e.m3.View()
			if ids := p7eEnabledMergePkgIDs(view); len(ids) != 0 {
				t.Fatalf("无效 reviewMeta 后 M3 不得有 enabled merge 动作：%v", ids)
			}
			if card, ok := p7eFindMergeCard(view, "WP-1"); ok {
				if card.Merge.Pending || card.Merge.Published || card.Merge.MergeCommit != "" {
					t.Fatalf("无效 reviewMeta 后 M3 不得有 pending/published merge 卡：%+v", card.Merge)
				}
				for _, a := range card.Actions {
					if a.Action == "merge" && a.Enabled {
						t.Fatalf("无效 reviewMeta 后 merge 动作不得 enabled：%+v", a)
					}
				}
			}
			if got := p7eGitOut(t, e.f.repo, "rev-parse", e.mission); got != e.base || p7eGitOut(t, e.f.repo, "rev-list", "--merges", "--count", e.mission) != "0" {
				t.Fatalf("无效 reviewMeta 不得移动 mission：head=%s merges=%s", got, p7eGitOut(t, e.f.repo, "rev-list", "--merges", "--count", e.mission))
			}
			p7eAssertMainUntouched(t, e)
			analystCalls, writerCalls, reviewerCalls := p7eCallCounts(runner.snapshot())
			if analystCalls != 1 || writerCalls != 1 || reviewerCalls != 1 || runner.writerCallsFor("WP-1") != 1 {
				t.Fatalf("无效 reviewMeta 不应追加 writer/reviewer/rework 调用：calls=%+v", runner.snapshot())
			}
		})
	}
}

// TestBackendP7SameMemberDependentPackagesMergeThroughM3 覆盖同成员两包（depends 链）的真实 Backend/M3 流程：
// 仅配置一个 coder 成员 coder.c1；plan 两个包都指派 coder.c1、WP-2 depends WP-1（P7d 校验要求同成员多包有 depends）。
// analyst(fake Runner 写真实 outbox) → 真实 P7b 自动派发 → WP-1 在 coder.c1 唯一成员 worktree 提交/自动审阅(pass)/
// pending → M3 危险确认真实 package.merge → WP-2 放行时同一 worktree 先按 Round80 依赖包首启同步快进到 WP-1
// 人工 merge（merge1），再在 merge1 之上提交 src/b.txt（autoAuditBase=merge-base(missionHead=merge1,cand2)=merge1，
// 不能复用 run 初始 base 或过时的 cand1 审计基点）→ 自动审阅(pass)/pending → M3 第二次真实合并。断言真实 Git parents/内容/审计基点/
// 调用序列与 M3 卡；脚本 Runner 不经过 AgentRunner Admit 门，也不调用真实模型/DSH 自动提交（那是真实 E2E 范围）。
func TestBackendP7SameMemberDependentPackagesMergeThroughM3(t *testing.T) {
	plan := p7ePlanJSON(
		p7ePlanPkg{ID: "WP-1", Goal: "同成员链 1：A 模块", Owns: []string{"src/a.txt"}, AC: []string{"AC-1"}, Assignee: "coder.c1"},
		p7ePlanPkg{ID: "WP-2", Goal: "同成员链 2：B 模块", Owns: []string{"src/b.txt"}, Depends: []string{"WP-1"}, AC: []string{"AC-2"}, Assignee: "coder.c1"},
	)
	runner := p7eNewRunner(plan, p7eReviewPass)
	e := p7eStartWithCoderMembers(t, runner, `[{"localId":"c1","agent":"dsh-a","model":"model-a"}]`)
	rr := p7eWaitPackages(t, e, 2)
	if rr.NeedsHuman || rr.Reason != "" || rr.PlanRejectedReason != "" {
		t.Fatalf("同成员依赖链自动派发后不应 needs-human：reason=%q planRejected=%q", rr.Reason, rr.PlanRejectedReason)
	}
	e.mission = rr.MissionRef
	missionDir := rr.MissionDir
	wt := p7eMemberWorktreePath(e, "coder.c1")
	pkg1 := p7eWaitPending(t, e, "WP-1")
	rr = e.run()
	if pkg1.Worktree != wt || pkg1.Assignee != "coder.c1" || !pkg1.AutoReview || pkg1.Status != engine.PkgPassed ||
		!pkg1.ReviewPassed || pkg1.PendingDigest == "" || pkg1.PendingCandidateSHA == "" || pkg1.PendingManualOnly {
		t.Fatalf("WP-1 pending 应绑定 coder.c1 唯一成员 worktree/AutoReview/gated pass：%+v wantWt=%s", pkg1, wt)
	}
	// WP-2 依赖未发布前只能排队，不能调用 Runner。
	s2Queued := p7eFindStep(rr, "WP-2", engine.StepKindInitial)
	if s2Queued == nil || s2Queued.Status != engine.StepQueued || !strings.Contains(s2Queued.Reason, "依赖包 WP-1") {
		t.Fatalf("WP-2 应因依赖 WP-1 未发布排队：%+v", s2Queued)
	}
	if got := runner.writerCallsFor("WP-2"); got != 0 {
		t.Fatalf("WP-1 未发布前 WP-2 写者不得被 Runner 调用：calls=%d", got)
	}
	s1 := p7eFindStep(rr, "WP-1", engine.StepKindInitial)
	if s1 == nil || s1.Status != engine.StepDone || s1.WriteState != engine.WriteWritten ||
		s1.MemberID != "coder.c1" || s1.Cwd != wt || s1.Worktree != wt {
		t.Fatalf("WP-1 写者步骤应真实完成在 coder.c1 成员 worktree：%+v", s1)
	}
	cand1 := p7eGitOut(t, wt, "rev-parse", "HEAD")
	if cand1 == e.base || cand1 != pkg1.PendingCandidateSHA || cand1 != pkg1.ApprovedSHA {
		t.Fatalf("WP-1 真实候选 HEAD 应前进且等于 pending/ApprovedSHA：cand=%s pending=%s approved=%s base=%s",
			cand1, pkg1.PendingCandidateSHA, pkg1.ApprovedSHA, e.base)
	}
	rv1 := p7eStepsOf(rr, "WP-1", engine.StepKindReview)
	if len(rv1) != 1 || rv1[0].Status != engine.StepDone || rv1[0].MemberID != "reviewer.r1" ||
		rv1[0].Cwd != wt || rv1[0].Worktree != wt || !rv1[0].ReadOnly || !rv1[0].TargetReview {
		t.Fatalf("WP-1 自动审阅应由 reviewer.r1 在 coder.c1 候选 worktree 完成：%+v", rv1)
	}
	pc1, ok := p7eReadPending(t, e, "WP-1")
	if !ok || pc1.Published || pc1.CandidateSHA != cand1 || pc1.Digest != pkg1.PendingDigest ||
		pc1.ReviewedBase != e.base || pc1.MergeCommit != "" {
		t.Fatalf("WP-1 pending 应绑定精确候选/摘要/审计基点 base 且未发布：ok=%v pc=%+v", ok, pc1)
	}
	// 合并前 M3 只有 WP-1 可执行 merge 卡。
	view := e.m3.View()
	if ids := p7eEnabledMergePkgIDs(view); len(ids) != 1 || ids[0] != "WP-1" {
		t.Fatalf("WP-1 pending 阶段应仅 WP-1 merge 动作 enabled：%v", ids)
	}

	// 1) M3 确认合并 WP-1：真实 --no-ff merge，mission 含 src/a.txt。
	pub1, merge1 := p7eMergeViaM3(t, e, "WP-1")
	if pub1.Status != engine.PkgPublished || pub1.MergeCommit != merge1 || merge1 == e.base || merge1 == cand1 {
		t.Fatalf("WP-1 应真实合并发布：pkg=%+v merge=%s base=%s cand=%s", pub1, merge1, e.base, cand1)
	}
	parents1 := strings.Fields(p7eGitOut(t, e.f.repo, "rev-list", "--parents", "-n", "1", merge1))
	if len(parents1) != 3 || parents1[0] != merge1 || parents1[1] != e.base || parents1[2] != cand1 {
		t.Fatalf("WP-1 merge commit 应为 --no-ff parents[merge,base,cand1]：%v", parents1)
	}
	if gotA, err := os.ReadFile(filepath.Join(missionDir, "src", "a.txt")); err != nil || string(gotA) != p7eCommitContent(e.run(), "WP-1", engine.StepKindInitial) {
		t.Fatalf("合并 WP-1 后 mission 应含 src/a.txt 真实内容：err=%v content=%q", err, string(gotA))
	}
	if _, err := os.Stat(filepath.Join(missionDir, "src", "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("WP-2 尚未合并，mission 不应出现 src/b.txt：err=%v", err)
	}

	// 2) WP-2 放行：同一 coder.c1 共享 worktree 先快进同步到 WP-1 merge1，再在其上提交 src/b.txt。
	pkg2 := p7eWaitPending(t, e, "WP-2")
	rr = e.run()
	if rr.NeedsHuman || rr.Reason != "" || rr.PlanRejectedReason != "" {
		t.Fatalf("WP-2 放行并 pass 后不应 needs-human：%q planRejected=%q", rr.Reason, rr.PlanRejectedReason)
	}
	if pkg2.Worktree != wt || pkg2.Assignee != "coder.c1" || !pkg2.AutoReview || pkg2.Status != engine.PkgPassed ||
		!pkg2.ReviewPassed || pkg2.PendingDigest == "" || pkg2.PendingCandidateSHA == "" || pkg2.PendingManualOnly {
		t.Fatalf("WP-2 pending 应绑定同一 coder.c1 worktree/AutoReview/gated pass：%+v wantWt=%s", pkg2, wt)
	}
	s2 := p7eFindStep(rr, "WP-2", engine.StepKindInitial)
	if s2 == nil || s2.Status != engine.StepDone || s2.WriteState != engine.WriteWritten ||
		s2.MemberID != "coder.c1" || s2.Cwd != wt || s2.Worktree != wt {
		t.Fatalf("WP-2 写者步骤应真实完成在同一 coder.c1 成员 worktree：%+v", s2)
	}
	cand2 := p7eGitOut(t, wt, "rev-parse", "HEAD")
	if cand2 == e.base || cand2 == cand1 || cand2 != pkg2.PendingCandidateSHA || cand2 != pkg2.ApprovedSHA {
		t.Fatalf("WP-2 候选应是在 WP-1 merge1 之上的新提交且等于 pending：cand2=%s merge1=%s cand1=%s base=%s", cand2, merge1, cand1, e.base)
	}
	// WP-2 候选必须基于已人工发布的 merge1（Round80 依赖包首启快进同步，同成员同样生效），因此包含 WP-1 内容。
	p7eGitOut(t, wt, "merge-base", "--is-ancestor", merge1, cand2) // 无输出；失败时 p7eGitOut 会 Fatal。
	p7eGitOut(t, wt, "merge-base", "--is-ancestor", cand1, cand2)
	p7eGitOut(t, wt, "cat-file", "-e", cand2+":src/a.txt")
	rv2 := p7eStepsOf(rr, "WP-2", engine.StepKindReview)
	if len(rv2) != 1 || rv2[0].Status != engine.StepDone || rv2[0].MemberID != "reviewer.r2" ||
		rv2[0].Cwd != wt || rv2[0].Worktree != wt || !rv2[0].ReadOnly || !rv2[0].TargetReview {
		t.Fatalf("WP-2 自动审阅应由 reviewer.r2 在 coder.c1 共享 worktree 完成：%+v", rv2)
	}
	pc2, ok := p7eReadPending(t, e, "WP-2")
	if !ok || pc2.Published || pc2.CandidateSHA != cand2 || pc2.Digest != pkg2.PendingDigest || pc2.MergeCommit != "" {
		t.Fatalf("WP-2 pending 应绑定精确候选 cand2/摘要且未发布：ok=%v pc=%+v", ok, pc2)
	}
	// 关键：同成员第二包的审计/审批基点必须是当前审计基点 merge1（merge-base(missionHead=merge1, cand2)），
	// 不能复用 run 初始 base 或旧的 cand1；否则 AuditDiff 会把 WP-1 的 src/a.txt 误判越界，或把审批证据错配。
	if pc2.ReviewedBase != merge1 {
		t.Fatalf("WP-2 pending 的审计基点应为 WP-1 人工 merge1（merge-base(missionHead=merge1, cand2)），got=%q want=%q runBase=%s",
			pc2.ReviewedBase, merge1, e.base)
	}
	// WP-2 pending 时仅 WP-2 merge 动作 enabled；WP-1 卡为只读 published。
	view = e.m3.View()
	if ids := p7eEnabledMergePkgIDs(view); len(ids) != 1 || ids[0] != "WP-2" {
		t.Fatalf("WP-1 已发布后应仅 WP-2 merge 动作 enabled：%v", ids)
	}

	// 3) M3 确认合并 WP-2：第二个真实 merge；mission 同时含两包文件。
	pub2, merge2 := p7eMergeViaM3(t, e, "WP-2")
	if pub2.Status != engine.PkgPublished || pub2.MergeCommit != merge2 || merge2 == merge1 || merge2 == cand2 {
		t.Fatalf("WP-2 应产生第二个真实 merge commit：pkg=%+v merge2=%s merge1=%s cand2=%s", pub2, merge2, merge1, cand2)
	}
	rr = e.run()
	if rr.NeedsHuman || rr.Reason != "" || rr.PlanRejectedReason != "" {
		t.Fatalf("同成员两包合并后不应 needs-human：%q planRejected=%q", rr.Reason, rr.PlanRejectedReason)
	}
	parents2 := strings.Fields(p7eGitOut(t, e.f.repo, "rev-list", "--parents", "-n", "1", merge2))
	if len(parents2) != 3 || parents2[0] != merge2 || parents2[1] != merge1 || parents2[2] != cand2 {
		t.Fatalf("WP-2 merge commit 应为 --no-ff parents[merge2,merge1,cand2]：%v", parents2)
	}
	if got := p7eGitOut(t, e.f.repo, "rev-parse", e.mission); got != merge2 {
		t.Fatalf("最终 mission HEAD 应为 %s，实际 %s", merge2, got)
	}
	if got := p7eGitOut(t, e.f.repo, "rev-list", "--merges", "--count", e.mission); got != "2" {
		t.Fatalf("最终 mission 应恰有两个真实 merge commits，实际 %s", got)
	}
	finalRR := e.run()
	for _, tc := range []struct {
		id, cand, digest, merge, pendingMerge string
	}{{"WP-1", cand1, pkg1.PendingDigest, merge1, merge1}, {"WP-2", cand2, pkg2.PendingDigest, merge2, merge2}} {
		pkg := finalRR.Packages[tc.id]
		if pkg == nil || pkg.Status != engine.PkgPublished || !pkg.ReviewPassed || !pkg.AutoReview ||
			pkg.MergeCommit != tc.merge || pkg.ApprovedSHA != tc.cand || pkg.PendingCandidateSHA != tc.cand ||
			pkg.PendingDigest != tc.digest || pkg.PendingManualOnly || pkg.Worktree != wt || pkg.Assignee != "coder.c1" {
			t.Fatalf("最终包 %s 应为同成员 worktree 上 AutoReview pass+published 精确候选/merge：%+v", tc.id, pkg)
		}
		pc, ok := p7eReadPending(t, e, tc.id)
		if !ok || !pc.Published || pc.MergeCommit != tc.pendingMerge || pc.CandidateSHA != tc.cand || pc.Digest != tc.digest || pc.ManualOnly {
			t.Fatalf("最终 pending %s 应为 Published 且绑定精确摘要/merge：ok=%v pc=%+v", tc.id, ok, pc)
		}
	}
	for _, tc := range []struct{ rel, kind, pkg string }{
		{"src/a.txt", engine.StepKindInitial, "WP-1"},
		{"src/b.txt", engine.StepKindInitial, "WP-2"},
	} {
		b, err := os.ReadFile(filepath.Join(missionDir, filepath.FromSlash(tc.rel)))
		want := p7eCommitContent(rr, tc.pkg, tc.kind)
		if err != nil || string(b) != want || want == "" {
			t.Fatalf("最终 mission 文件 %s 应为 %s 真实提交内容：err=%v content=%q want=%q", tc.rel, tc.pkg, err, string(b), want)
		}
		if _, err := os.Stat(filepath.Join(e.f.repo, filepath.FromSlash(tc.rel))); !os.IsNotExist(err) {
			t.Fatalf("main 工作树不得出现 %s：err=%v", tc.rel, err)
		}
	}
	p7eAssertMainUntouched(t, e)
	finalView := e.m3.View()
	if ids := p7eEnabledMergePkgIDs(finalView); len(ids) != 0 {
		t.Fatalf("两包发布后不得再有 enabled merge 动作：%v", ids)
	}
	for _, id := range []string{"WP-1", "WP-2"} {
		card, ok := p7eFindMergeCard(finalView, id)
		if !ok {
			t.Fatalf("最终 M3 缺少 %s published merge 卡：%+v", id, finalView.Cards)
		}
		p7eAssertPublishedCard(t, card, *finalRR.Packages[id])
	}
	// 真实 Runner 只做：1 analyst + WP-1 writer/reviewer + WP-2 writer/reviewer，无额外/重复调用。
	calls := runner.snapshot()
	analystCalls, writerCalls, reviewerCalls := p7eCallCounts(calls)
	if len(calls) != 5 || analystCalls != 1 || writerCalls != 2 || reviewerCalls != 2 ||
		runner.writerCallsFor("WP-1") != 1 || runner.writerCallsFor("WP-2") != 1 {
		t.Fatalf("同成员链真实 Runner 调用序列应为 1 analyst+2 writer+2 reviewer：calls=%+v", calls)
	}
	// 两次 writer 调用都必须来自同一 coder.c1 成员、同一共享 worktree。
	for _, c := range calls {
		if c.WorkPackageID != "" && c.Kind != string(engine.StepKindReview) && (c.MemberID != "coder.c1" || c.Worktree != wt || c.Cwd != wt) {
			t.Fatalf("同成员链两包写者都应在 coder.c1 的共享 worktree 执行：%+v wantWt=%s", c, wt)
		}
	}
}
