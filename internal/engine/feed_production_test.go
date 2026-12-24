package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
	"coagents/internal/worktree"
)

func readFeedProduction(t *testing.T, st *store.Store, runID string) []Message {
	t.Helper()
	msgs, err := NewFeed(st).Read(runID)
	if err != nil {
		t.Fatalf("读取 run %s feed.jsonl: %v", runID, err)
	}
	return msgs
}

func feedMessageByID(t *testing.T, msgs []Message, id string) Message {
	t.Helper()
	for _, m := range msgs {
		if m.ID == id {
			return m
		}
	}
	ids := make([]string, 0, len(msgs))
	for _, m := range msgs {
		ids = append(ids, m.ID)
	}
	t.Fatalf("feed 中找不到消息 ID %s；现有=%v", id, ids)
	return Message{}
}

func feedMessageIDs(msgs []Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.ID)
	}
	return out
}

func feedMessageByIDPrefix(t *testing.T, msgs []Message, prefix string) Message {
	t.Helper()
	for _, m := range msgs {
		if strings.HasPrefix(m.ID, prefix) {
			return m
		}
	}
	t.Fatalf("feed 中找不到 ID 前缀 %s；现有=%v", prefix, feedMessageIDs(msgs))
	return Message{}
}

// feedAssertIDPrefixes 要求长度一致且逐条 ID 以给定确定性前缀开头（精确 ID 也是前缀）。
func feedAssertIDPrefixes(t *testing.T, msgs []Message, wantPrefixes []string) {
	t.Helper()
	got := feedMessageIDs(msgs)
	if len(got) != len(wantPrefixes) {
		t.Fatalf("feed 消息数量/顺序不符: got=%v wantPrefixes=%v", got, wantPrefixes)
	}
	for i := range wantPrefixes {
		if !strings.HasPrefix(got[i], wantPrefixes[i]) {
			t.Fatalf("第 %d 条 feed ID 不符: got=%s wantPrefix=%s (all=%v)", i, got[i], wantPrefixes[i], got)
		}
	}
}

func feedHasID(msgs []Message, id string) bool {
	for _, m := range msgs {
		if m.ID == id {
			return true
		}
	}
	return false
}

func feedAssertRefFirst(t *testing.T, m Message, want string) {
	t.Helper()
	if len(m.Refs) == 0 || m.Refs[0] != want {
		t.Fatalf("消息 %s Refs 第一项必须为真实 stepID %q: refs=%v", m.ID, want, m.Refs)
	}
}

func feedHasRef(m Message, want string) bool {
	for _, r := range m.Refs {
		if r == want {
			return true
		}
	}
	return false
}

// mergeManualFeed 用真实 worktree.Merge 把候选提交合入 mission，随后测试再经 CmdPublishPackage 人工确认。
func mergeManualFeed(t *testing.T, env *autoMergeEnv, e *Engine, owns []string, candidate, actionID string) string {
	t.Helper()
	ruleDigest := autoRuleDigest(t, e, env.runID)
	missionHead := autoGitOK(t, env.missionDir, "rev-parse", "HEAD")
	res, err := worktree.Merge(context.Background(), worktree.MergeOptions{
		Repo: env.repo, WorkDir: env.missionDir, MissionRef: env.missionRef,
		OriginH: missionHead, SourceS: candidate,
		ActionID: actionID, IntentID: "intent-" + actionID, RunID: env.runID, PackageID: "WP-1",
		Mode: "manual", BaseOID: env.base, RuleDigest: ruleDigest,
		AuditDir: filepath.Join(env.missionDir, ".coagents", "pub-audit"),
		Approval: worktree.Approval{Kind: "manual", SourceSHA: candidate, BaseOID: env.base, Owns: owns, RuleDigest: ruleDigest, Passed: true},
		Owns:     owns,
	})
	if err != nil || res.Status != "done" || res.MergeSHA == "" {
		t.Fatalf("真实 worktree.Merge(%s) 失败: res=%+v err=%v", actionID, res, err)
	}
	return res.MergeSHA
}

// TestEngineFeedWritesUserInputAndStepResults 覆盖 Continue 用户原文、lead 全文结果、coder 事实摘要与 reviewer
// 事实摘要的作者/正文/refs/顺序；正文只来自真实字段，不编造 commit 或文件数。
func TestEngineFeedWritesUserInputAndStepResults(t *testing.T) {
	env := newAutoMergeEnv(t, "run-feed-basic", nil)
	replyText := "收到，我会按计划执行。\n第二行保留尾随空格  "
	writeRunner := autoNormalRunner()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.Kind == StepKindContinue && spec.WorkPackageID == "" {
			return StepResult{SessionID: "sess-continue", Final: replyText, ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		}
		return writeRunner.Run(context.Background(), spec, emit)
	}
	e, sid := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)

	userInput := "  首行 用户原话 αβγ\r\n第二行\t\n  "
	contRes, err := e.Submit(Command{
		ID: "cont-feed-1", SessionID: sid, Kind: CmdContinue,
		Payload: mustJSON(ContinuePayload{UserInput: userInput, MemberID: "reviewer.main"}),
	})
	if err != nil || !contRes.Accepted {
		t.Fatalf("session.continue 失败: res=%+v err=%v", contRes, err)
	}
	contRun := contRes.RunID
	contStep := contRes.StepID
	waitCond(t, 15*time.Second, "continue step done", func() bool {
		return stepByID(e.Projection(), contRun, contStep).Status == StepDone
	})

	contMsgs := readFeedProduction(t, e.Store(), contRun)
	if len(contMsgs) != 2 {
		t.Fatalf("Continue 后应恰有 2 条 feed 消息（用户原文+lead 结果），实际 %d: %v", len(contMsgs), feedMessageIDs(contMsgs))
	}
	userMsg := contMsgs[0]
	if userMsg.ID != "feed-user-"+contRun || userMsg.Author != AuthorUser || userMsg.Kind != KindUserInput {
		t.Fatalf("用户消息 ID/作者/类型错误: %+v", userMsg)
	}
	if userMsg.Body != userInput || len(userMsg.Body) != len(userInput) {
		t.Fatalf("用户消息 Body 必须逐字节等于 UserInput（不 trim）: got=%q want=%q", userMsg.Body, userInput)
	}
	feedAssertRefFirst(t, userMsg, contStep)
	leadMsg := contMsgs[1]
	if leadMsg.ID != "feed-result-"+contStep || leadMsg.Author != "reviewer.main" || leadMsg.Kind != KindSpec || leadMsg.Role != "reviewer" {
		t.Fatalf("lead 结果消息作者/类型/ID 错误: %+v", leadMsg)
	}
	if leadMsg.Body != replyText {
		t.Fatalf("lead 结果 Body 必须保留 Final 原文: got=%q want=%q", leadMsg.Body, replyText)
	}
	feedAssertRefFirst(t, leadMsg, contStep)

	// 工作包 coder 结果：引擎已知事实（包/步骤/写入状态），不伪造 commit/文件数/自测统计。
	pkgRes, err := e.Submit(Command{
		ID: "pkgs-feed-basic", RunID: env.runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: env.runID,
			Packages: []agent.WorkPackage{{
				ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1",
			}},
			Prompts: map[string]string{"WP-1": "实现 WP-1 的原始任务"},
		}),
	})
	if err != nil || !pkgRes.Accepted {
		t.Fatalf("packages.submit 失败: res=%+v err=%v", pkgRes, err)
	}
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	runProj := e.Projection().Runs[env.runID]
	var coderStep string
	for _, id := range runProj.StepOrder {
		s := runProj.Steps[id]
		if s != nil && s.WorkPackageID == "WP-1" && s.Kind == StepKindInitial {
			coderStep = s.ID
		}
	}
	if coderStep == "" {
		t.Fatal("找不到 WP-1 初始步骤")
	}
	runMsgs := readFeedProduction(t, e.Store(), env.runID)
	if len(runMsgs) != 1 {
		t.Fatalf("初始写步骤完成后应恰有 1 条 coder 结果消息，实际 %d: %v", len(runMsgs), feedMessageIDs(runMsgs))
	}
	coderMsg := runMsgs[0]
	if coderMsg.ID != "feed-result-"+coderStep || coderMsg.Author != "coder.c1" || coderMsg.Kind != KindCoderFact || coderMsg.Role != "coder" {
		t.Fatalf("coder 结果消息作者/类型/ID 错误: %+v", coderMsg)
	}
	if !strings.Contains(coderMsg.Body, "WP-1") || !strings.Contains(coderMsg.Body, coderStep) || !strings.Contains(coderMsg.Body, "写入状态 written") {
		t.Fatalf("coder 事实正文缺少真实字段: %q", coderMsg.Body)
	}
	if strings.Contains(coderMsg.Body, "个文件") || strings.Contains(coderMsg.Body, "commit ") {
		t.Fatalf("coder 事实正文不得编造文件数或 commit: %q", coderMsg.Body)
	}
	feedAssertRefFirst(t, coderMsg, coderStep)
	if !feedHasRef(coderMsg, "detail:"+env.runID) {
		t.Fatalf("coder 结果缺少 detail ref: %v", coderMsg.Refs)
	}

	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	revRes, err := e.Submit(Command{
		ID: "rev-feed-pass", RunID: env.runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{
			RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main",
			ReviewRaw: passReviewJSON(), CommitSHA: cand,
		}),
	})
	if err != nil || !revRes.Accepted || revRes.Status != PkgPassed {
		t.Fatalf("review pass 失败: res=%+v err=%v", revRes, err)
	}
	runMsgs = readFeedProduction(t, e.Store(), env.runID)
	if len(runMsgs) != 2 {
		t.Fatalf("review pass 后应有 2 条消息（coder 结果+reviewer 结果），实际 %v", feedMessageIDs(runMsgs))
	}
	reviewMsg := runMsgs[1]
	if !strings.HasPrefix(reviewMsg.ID, "feed-review-WP-1-r0-pass-") || reviewMsg.Author != "reviewer.main" || reviewMsg.Kind != KindReviewFact || reviewMsg.Role != "reviewer" {
		t.Fatalf("reviewer 结果消息作者/类型/ID 错误: %+v", reviewMsg)
	}
	if reviewMsg.Body != "审查通过：0 blocker、0 major、0 minor" {
		t.Fatalf("reviewer 事实正文计数错误: %q", reviewMsg.Body)
	}
	feedAssertRefFirst(t, reviewMsg, coderStep)
	if !feedHasRef(reviewMsg, "artifact:"+cand) {
		t.Fatalf("reviewer 事实应绑定真实提交 artifact: %v", reviewMsg.Refs)
	}
	if !feedHasRef(reviewMsg, "detail:"+env.runID) {
		t.Fatalf("reviewer 结果缺少 detail ref: %v", reviewMsg.Refs)
	}
	feedAssertIDPrefixes(t, runMsgs, []string{"feed-result-" + coderStep, "feed-review-WP-1-r0-pass-"})
}

// TestEngineFeedReviewReworkMergeAndAbandon 覆盖 review fail→rework→pass、手动发布成功、自动合并成功、
// 合并冲突 needs-human 与显式放弃等待等真实节点的 feed 消息（作者/正文/refs/顺序）。
func TestEngineFeedReviewReworkMergeAndAbandon(t *testing.T) {
	t.Run("manual_rework_merge", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-manual", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		autoSubmitPackages(t, e, env.runID, nil,
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		proj := e.Projection().Runs[env.runID]
		var initialStep string
		for _, id := range proj.StepOrder {
			if s := proj.Steps[id]; s != nil && s.WorkPackageID == "WP-1" && s.Kind == StepKindInitial {
				initialStep = s.ID
			}
		}
		if initialStep == "" {
			t.Fatal("找不到初始写步骤")
		}
		cand1 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")

		failRes, err := e.Submit(Command{
			ID: "feed-manual-fail-1", RunID: env.runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{
				RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main",
				ReviewRaw: blockerReviewJSON("B-1"), CommitSHA: cand1,
			}),
		})
		if err != nil || !failRes.Accepted {
			t.Fatalf("提交 blocker fail 失败: res=%+v err=%v", failRes, err)
		}
		waitCond(t, 15*time.Second, "rework step done", func() bool {
			run := e.Projection().Runs[env.runID]
			for _, id := range run.StepOrder {
				s := run.Steps[id]
				if s != nil && s.WorkPackageID == "WP-1" && s.Kind == StepKindRework && s.Status == StepDone {
					return true
				}
			}
			return false
		})
		runProj := e.Projection().Runs[env.runID]
		var reworkStep string
		for _, id := range runProj.StepOrder {
			if s := runProj.Steps[id]; s != nil && s.WorkPackageID == "WP-1" && s.Kind == StepKindRework && s.Status == StepDone {
				reworkStep = s.ID
			}
		}
		if reworkStep == "" {
			t.Fatal("找不到已完成打回步骤")
		}
		msgs := readFeedProduction(t, e.Store(), env.runID)
		feedAssertIDPrefixes(t, msgs, []string{"feed-result-" + initialStep, "feed-review-WP-1-r0-fail-", "feed-system-rework-WP-1-r1-" + reworkStep, "feed-result-" + reworkStep})
		reviewFail := feedMessageByIDPrefix(t, msgs, "feed-review-WP-1-r0-fail-")
		if reviewFail.Author != "reviewer.main" || reviewFail.Kind != KindReviewFact {
			t.Fatalf("review fail 消息作者/类型错误: %+v", reviewFail)
		}
		if !strings.Contains(reviewFail.Body, "审查未通过：1 blocker、0 major、0 minor") || !strings.Contains(reviewFail.Body, "问题：B-1") {
			t.Fatalf("review fail 正文应含真实计数与 Issue ID: %q", reviewFail.Body)
		}
		feedAssertRefFirst(t, reviewFail, initialStep)
		if !feedHasRef(reviewFail, "artifact:"+cand1) {
			t.Fatalf("review fail 应绑定真实 artifact: %v", reviewFail.Refs)
		}
		reworkNotice := feedMessageByID(t, msgs, "feed-system-rework-WP-1-r1-"+reworkStep)
		if reworkNotice.Author != AuthorSystem || reworkNotice.Kind != KindSystem {
			t.Fatalf("打回通知作者必须为 system: %+v", reworkNotice)
		}
		if !strings.Contains(reworkNotice.Body, "已派第 1 轮打回给成员 coder.c1") || !strings.Contains(reworkNotice.Body, reworkStep) || !strings.Contains(reworkNotice.Body, "问题：B-1") {
			t.Fatalf("打回通知正文不准确: %q", reworkNotice.Body)
		}
		feedAssertRefFirst(t, reworkNotice, reworkStep)
		reworkResult := feedMessageByID(t, msgs, "feed-result-"+reworkStep)
		if reworkResult.Author != "coder.c1" || reworkResult.Kind != KindCoderFact || !strings.Contains(reworkResult.Body, "轮次 1") {
			t.Fatalf("打回 coder 结果事实错误: %+v", reworkResult)
		}

		cand2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		if cand2 == cand1 {
			t.Fatal("打回未产生新提交")
		}
		passRes, err := e.Submit(Command{
			ID: "feed-manual-pass-1", RunID: env.runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{
				RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main",
				ReviewRaw: passReviewJSON(), CommitSHA: cand2,
			}),
		})
		if err != nil || !passRes.Accepted || passRes.Status != PkgPassed {
			t.Fatalf("pass review 失败: res=%+v err=%v", passRes, err)
		}
		msgs = readFeedProduction(t, e.Store(), env.runID)
		reviewPass := feedMessageByIDPrefix(t, msgs, "feed-review-WP-1-r1-pass-")
		if reviewPass.Author != "reviewer.main" || reviewPass.Kind != KindReviewFact || reviewPass.Body != "审查通过：0 blocker、0 major、0 minor" {
			t.Fatalf("review pass 消息错误: %+v", reviewPass)
		}
		feedAssertRefFirst(t, reviewPass, reworkStep)
		if !feedHasRef(reviewPass, "artifact:"+cand2) {
			t.Fatalf("review pass 应绑定新候选 artifact: %v", reviewPass.Refs)
		}

		mergeSHA := mergeManualFeed(t, env, e, []string{"src/a.txt"}, cand2, "feed-manual-merge")
		pubRes, err := e.Submit(Command{
			ID: "feed-manual-pub-1", RunID: env.runID, Kind: CmdPublishPackage,
			Payload: mustJSON(PublishPayload{RunID: env.runID, PackageID: "WP-1", MergeCommit: mergeSHA, ApprovedSHA: cand2, Confirmed: true}),
		})
		if err != nil || !pubRes.Accepted || pubRes.Status != PkgPublished {
			t.Fatalf("人工发布失败: res=%+v err=%v", pubRes, err)
		}
		msgs = readFeedProduction(t, e.Store(), env.runID)
		mergeID := "feed-merge-WP-1-" + shortSHA(mergeSHA)
		mergeMsg := feedMessageByID(t, msgs, mergeID)
		if mergeMsg.Author != AuthorSystem || mergeMsg.Kind != KindSystem {
			t.Fatalf("合并消息作者必须为 system: %+v", mergeMsg)
		}
		if !strings.Contains(mergeMsg.Body, "人工确认发布合并到 mission") || !strings.Contains(mergeMsg.Body, mergeSHA) {
			t.Fatalf("人工发布消息正文不准确: %q", mergeMsg.Body)
		}
		feedAssertRefFirst(t, mergeMsg, reworkStep)
		if !feedHasRef(mergeMsg, "merge:"+mergeSHA) {
			t.Fatalf("合并消息缺少真实 merge ref: %v", mergeMsg.Refs)
		}
		if feedMessageIDs(msgs)[len(msgs)-1] != mergeID {
			t.Fatalf("合并消息应为当前最后一条: %v", feedMessageIDs(msgs))
		}
	})

	t.Run("auto_merge_success", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-auto", nil)
		e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		res := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "reviewer.main", cand, specs, meta, "feed-auto")
		if !res.Accepted || res.Status != PkgPublished {
			t.Fatalf("自动合并未发布: %+v", res)
		}
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if pkg.MergeCommit == "" {
			t.Fatal("自动合并未记录 merge commit")
		}
		msgs := readFeedProduction(t, e.Store(), env.runID)
		approved := feedMessageByIDPrefix(t, msgs, "feed-system-review-approved-WP-1-r0-")
		if approved.Author != AuthorSystem || !strings.Contains(approved.Body, "审阅分片已收齐并通过") || !strings.Contains(approved.Body, "2 个分片") {
			t.Fatalf("自动审查通过系统消息错误: %+v", approved)
		}
		mergeID := "feed-merge-WP-1-" + shortSHA(pkg.MergeCommit)
		mergeMsg := feedMessageByID(t, msgs, mergeID)
		if mergeMsg.Author != AuthorSystem || mergeMsg.Kind != KindSystem {
			t.Fatalf("自动合并消息作者必须为 system: %+v", mergeMsg)
		}
		if !strings.Contains(mergeMsg.Body, "已自动合并入 mission") || !strings.Contains(mergeMsg.Body, pkg.MergeCommit) || !strings.Contains(mergeMsg.Body, shortSHA(cand)) {
			t.Fatalf("自动合并消息正文缺少真实 SHA: %q", mergeMsg.Body)
		}
		if !feedHasRef(mergeMsg, "merge:"+pkg.MergeCommit) {
			t.Fatalf("自动合并消息缺少真实 merge ref: %v", mergeMsg.Refs)
		}
		runSnap := e.Projection().Runs[env.runID]
		pkgStep := packageFeedStepRef(&runSnap, &pkg)
		if pkgStep == "" {
			t.Fatal("自动合并消息应绑定真实步骤 ref")
		}
		feedAssertRefFirst(t, mergeMsg, pkgStep)
		ids := feedMessageIDs(msgs)
		idxApproved, idxMerge := -1, -1
		for i, id := range ids {
			if id == approved.ID {
				idxApproved = i
			}
			if id == mergeID {
				idxMerge = i
			}
		}
		if !(idxApproved >= 0 && idxMerge > idxApproved) {
			t.Fatalf("顺序应为 审查通过系统消息 在 自动合并消息 之前: %v", ids)
		}
	})

	t.Run("auto_merge_conflict_needs_human", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-conflict", map[string]string{"src/conflict.txt": "base line\n"})
		runner := autoWriterRunner(
			func(spec StepSpec) string { return "src/conflict.txt" },
			func(spec StepSpec) string { return "candidate line\n" },
		)
		e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", runner)
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "改冲突文件", Owns: []string{"src/conflict.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		autoWrite(t, env.missionDir, "src/conflict.txt", "mission line\n")
		autoGitOK(t, env.missionDir, "add", "src/conflict.txt")
		autoGitOK(t, env.missionDir, "commit", "-m", "mission side conflicting change")
		meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/conflict.txt"})
		res := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "reviewer.main", cand, specs, meta, "feed-conflict")
		if !res.Accepted || res.Status != PkgNeedsHuman {
			t.Fatalf("冲突应 needs-human: %+v", res)
		}
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		msgs := readFeedProduction(t, e.Store(), env.runID)
		var conflictMsg *Message
		for i := range msgs {
			if strings.HasPrefix(msgs[i].ID, "feed-system-merge-needs-human-WP-1-") {
				conflictMsg = &msgs[i]
			}
			if strings.HasPrefix(msgs[i].ID, "feed-merge-") {
				t.Fatalf("合并冲突不得写成功合并消息: %+v", msgs[i])
			}
		}
		if conflictMsg == nil {
			t.Fatalf("合并冲突缺少 needs-human feed 消息: %v", feedMessageIDs(msgs))
		}
		if conflictMsg.Author != AuthorSystem || conflictMsg.Kind != KindSystem {
			t.Fatalf("合并冲突消息作者必须为 system: %+v", *conflictMsg)
		}
		if !strings.Contains(conflictMsg.Body, "自动合并需人工处理") || !strings.Contains(conflictMsg.Body, "合并未完成") || !strings.Contains(conflictMsg.Body, pkg.Reason) {
			t.Fatalf("合并冲突正文不准确: %q (pkg.Reason=%q)", conflictMsg.Body, pkg.Reason)
		}
		if !strings.HasPrefix(conflictMsg.ID, "feed-system-merge-needs-human-WP-1-") {
			t.Fatalf("合并冲突消息 ID 错误: %s", conflictMsg.ID)
		}
		runSnap := e.Projection().Runs[env.runID]
		stepRef := packageFeedStepRef(&runSnap, &pkg)
		feedAssertRefFirst(t, *conflictMsg, stepRef)
	})

	t.Run("abandon", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-abandon", nil)
		release := make(chan struct{})
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			emit(StepEvent{Kind: EvDelivered, Delivered: true})
			<-release
			return StepResult{Err: errors.New("released after abandon"), ExitCode: 1, WriteState: WriteUnknown}, nil
		})
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		if _, err := e.Submit(Command{
			ID: "feed-abandon-sub-1", RunID: env.runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{
				RunID: env.runID, StepID: "abandon-s1", MemberID: "coder.c1",
				Prompt: "执行中等待放弃", Owns: []string{"src/abandon.txt"},
			}),
		}); err != nil {
			t.Fatalf("提交步骤失败: %v", err)
		}
		waitCond(t, 10*time.Second, "abandon step running", func() bool {
			return stepByID(e.Projection(), env.runID, "abandon-s1").Status == StepRunning
		})
		if _, err := e.Submit(Command{
			ID: "feed-abandon-cancel-1", RunID: env.runID, Kind: CmdCancelStep,
			Payload: mustJSON(CancelPayload{RunID: env.runID, StepID: "abandon-s1"}),
		}); err != nil {
			t.Fatalf("取消请求失败: %v", err)
		}
		waitCond(t, 10*time.Second, "abandon step cancelling", func() bool {
			return stepByID(e.Projection(), env.runID, "abandon-s1").Status == StepCancelling
		})
		abRes, err := e.Submit(Command{
			ID: "feed-abandon-1", RunID: env.runID, Kind: CmdAbandonStop,
			Payload: mustJSON(ConfirmAbandon{Confirmed: true, Reason: "用户确认不再等待", Actor: "human-operator", StepID: "abandon-s1"}),
		})
		if err != nil || !abRes.Accepted || abRes.Status != "abandoned" {
			t.Fatalf("stop.abandon 失败: res=%+v err=%v", abRes, err)
		}
		if st := stepByID(e.Projection(), env.runID, "abandon-s1"); st.Status != StepAbandoned {
			t.Fatalf("放弃等待后步骤应为 abandoned: %+v", st)
		}
		msgs := readFeedProduction(t, e.Store(), env.runID)
		abMsg := feedMessageByIDPrefix(t, msgs, "feed-system-abandon-abandon-s1-")
		if abMsg.Author != AuthorSystem || abMsg.Kind != KindSystem {
			t.Fatalf("放弃等待消息作者必须为 system: %+v", abMsg)
		}
		for _, want := range []string{"已放弃等待", "用户确认不再等待", "human-operator", "abandon-s1", "tombstone", "保留"} {
			if !strings.Contains(abMsg.Body, want) {
				t.Fatalf("放弃等待正文缺少 %q: %q", want, abMsg.Body)
			}
		}
		feedAssertRefFirst(t, abMsg, "abandon-s1")
		if !feedHasRef(abMsg, "tombstone:scope-abandon-s1") || !feedHasRef(abMsg, "detail:"+env.runID) {
			t.Fatalf("放弃等待消息缺少真实 tombstone/detail refs: %v", abMsg.Refs)
		}
		countBefore := len(msgs)
		close(release)
		time.Sleep(150 * time.Millisecond)
		if after := readFeedProduction(t, e.Store(), env.runID); len(after) != countBefore {
			t.Fatalf("已放弃步骤的迟到完成事件不得再写结果消息: before=%d after=%v", countBefore, feedMessageIDs(after))
		}
		if st := stepByID(e.Projection(), env.runID, "abandon-s1"); st.Status != StepAbandoned {
			t.Fatalf("迟到事件不得覆盖 abandoned 终态: %+v", st)
		}
	})
}

// TestEngineFeedIDsDeterministicAndIdempotent 验证所有节点 ID 可由业务键确定、重复同节点/同 ID Append/重放不增行，
// 以及重启后重放已记账命令不重跑 Runner、不重复写 feed。
func TestEngineFeedIDsDeterministicAndIdempotent(t *testing.T) {
	env := newAutoMergeEnv(t, "run-feed-ids", nil)
	runner := &scriptedRunner{fn: func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		return autoNormalRunner().Run(context.Background(), spec, emit)
	}}
	e, sid := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	root := e.Store().Root()

	contCmd := Command{
		ID: "feed-ids-cont-1", SessionID: sid, Kind: CmdContinue,
		Payload: mustJSON(ContinuePayload{UserInput: "确定性 ID 的用户原话", MemberID: "reviewer.main"}),
	}
	contRes, err := e.Submit(contCmd)
	if err != nil || !contRes.Accepted {
		t.Fatalf("Continue 失败: res=%+v err=%v", contRes, err)
	}
	contRun, contStep := contRes.RunID, contRes.StepID
	waitCond(t, 15*time.Second, "continue done", func() bool {
		return stepByID(e.Projection(), contRun, contStep).Status == StepDone
	})
	callsAfterContinue := len(runner.snapshotCalls())
	dupRes, err := e.Submit(contCmd)
	if err != nil || !dupRes.Duplicate || len(runner.snapshotCalls()) != callsAfterContinue {
		t.Fatalf("重复 Continue 命令必须走幂等账本且不重跑: res=%+v err=%v calls=%d", dupRes, err, len(runner.snapshotCalls()))
	}
	if got := feedMessageIDs(readFeedProduction(t, e.Store(), contRun)); strings.Join(got, ",") != strings.Join([]string{"feed-user-" + contRun, "feed-result-" + contStep}, ",") {
		t.Fatalf("重复 Continue 后 feed 行变化: %v", got)
	}

	autoSubmitPackages(t, e, env.runID, nil,
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	proj := e.Projection().Runs[env.runID]
	var initialStep string
	for _, id := range proj.StepOrder {
		if s := proj.Steps[id]; s != nil && s.WorkPackageID == "WP-1" && s.Kind == StepKindInitial {
			initialStep = s.ID
		}
	}
	failCmd := Command{
		ID: "feed-ids-fail-1", RunID: env.runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", ReviewRaw: blockerReviewJSON("B-1"), CommitSHA: "cand-1"}),
	}
	if _, err := e.Submit(failCmd); err != nil {
		t.Fatalf("提交 fail 失败: %v", err)
	}
	waitCond(t, 15*time.Second, "rework done", func() bool {
		run := e.Projection().Runs[env.runID]
		for _, id := range run.StepOrder {
			if s := run.Steps[id]; s != nil && s.WorkPackageID == "WP-1" && s.Kind == StepKindRework && s.Status == StepDone {
				return true
			}
		}
		return false
	})
	var reworkStep string
	for _, id := range e.Projection().Runs[env.runID].StepOrder {
		if s := e.Projection().Runs[env.runID].Steps[id]; s != nil && s.WorkPackageID == "WP-1" && s.Kind == StepKindRework && s.Status == StepDone {
			reworkStep = s.ID
		}
	}
	msgs := readFeedProduction(t, e.Store(), env.runID)
	wantBeforePass := []string{"feed-result-" + initialStep, "feed-review-WP-1-r0-fail-", "feed-system-rework-WP-1-r1-" + reworkStep, "feed-result-" + reworkStep}
	feedAssertIDPrefixes(t, msgs, wantBeforePass)
	// 同命令 ID 重放不增行。
	if _, err := e.Submit(failCmd); err != nil {
		t.Fatalf("重放 fail 命令不应报错: %v", err)
	}
	if got := len(readFeedProduction(t, e.Store(), env.runID)); got != len(wantBeforePass) {
		t.Fatalf("重放 fail 命令后 feed 行数变化: %d", got)
	}

	cand2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	passCmd := Command{
		ID: "feed-ids-pass-1", RunID: env.runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", ReviewRaw: passReviewJSON(), CommitSHA: cand2}),
	}
	if res, err := e.Submit(passCmd); err != nil || !res.Accepted {
		t.Fatalf("提交 pass 失败: res=%+v err=%v", res, err)
	}
	msgs = readFeedProduction(t, e.Store(), env.runID)
	if !strings.HasPrefix(msgs[len(msgs)-1].ID, "feed-review-WP-1-r1-pass-") {
		t.Fatalf("pass 后最后一条应为确定性 review pass 消息: %v", feedMessageIDs(msgs))
	}
	passCount := len(msgs)
	// 不同命令 ID 的重复 pass 命中同一节点 ID：feed.Append 幂等，不增行。
	passAgain := Command{ID: "feed-ids-pass-2", RunID: env.runID, Kind: CmdSubmitReview, Payload: passCmd.Payload}
	if res, err := e.Submit(passAgain); err != nil || !res.Accepted {
		t.Fatalf("重复 pass 失败: res=%+v err=%v", res, err)
	}
	msgs = readFeedProduction(t, e.Store(), env.runID)
	if len(msgs) != passCount {
		t.Fatalf("重复 pass 不得新增 feed 行: before=%d after=%v", passCount, feedMessageIDs(msgs))
	}
	// 同 ID 直接 Append 幂等。
	feed := NewFeed(e.Store())
	if _, err := feed.Append(msgs[len(msgs)-1]); err != nil {
		t.Fatalf("同 ID Append 应幂等成功: %v", err)
	}
	if got := len(readFeedProduction(t, e.Store(), env.runID)); got != passCount {
		t.Fatalf("同 ID Append 后 feed 行数变化: %d", got)
	}

	mergeSHA := mergeManualFeed(t, env, e, []string{"src/a.txt"}, cand2, "feed-ids-merge")
	pubCmd := Command{
		ID: "feed-ids-pub-1", RunID: env.runID, Kind: CmdPublishPackage,
		Payload: mustJSON(PublishPayload{RunID: env.runID, PackageID: "WP-1", MergeCommit: mergeSHA, ApprovedSHA: cand2, Confirmed: true}),
	}
	if res, err := e.Submit(pubCmd); err != nil || !res.Accepted {
		t.Fatalf("人工发布失败: res=%+v err=%v", res, err)
	}
	msgs = readFeedProduction(t, e.Store(), env.runID)
	mergeID := "feed-merge-WP-1-" + shortSHA(mergeSHA)
	if msgs[len(msgs)-1].ID != mergeID {
		t.Fatalf("merge 后最后一条应为确定性 merge 消息 %s，实际 %v", mergeID, feedMessageIDs(msgs))
	}
	wantAll := append(append([]string{}, wantBeforePass...), "feed-review-WP-1-r1-pass-", mergeID)
	feedAssertIDPrefixes(t, msgs, wantAll)
	pubCount := len(msgs)
	if _, err := e.Submit(pubCmd); err != nil {
		t.Fatalf("重放 publish 命令不应报错: %v", err)
	}
	if res, err := e.Submit(Command{ID: "feed-ids-pub-2", RunID: env.runID, Kind: CmdPublishPackage, Payload: pubCmd.Payload}); err == nil || res.Accepted {
		t.Fatalf("对已发布包的新 publish 应被拒绝且不写 feed: res=%+v err=%v", res, err)
	}
	if got := len(readFeedProduction(t, e.Store(), env.runID)); got != pubCount {
		t.Fatalf("发布重放/拒绝后 feed 行数变化: %d != %d", got, pubCount)
	}

	// 重启后重放已记账命令：不重跑 Runner、不重复写 feed，消息 ID 与重启前一致。
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	st := e.Store()
	if err := st.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	reopenCalls := 0
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		reopenCalls++
		return StepResult{}, errors.New("重开后禁止重跑")
	})})
	if err != nil {
		t.Fatalf("reopen engine: %v", err)
	}
	defer e2.Close()
	replayRes, err := e2.Submit(passCmd)
	if err != nil || !replayRes.Duplicate {
		t.Fatalf("重启后重放已记账 pass 命令应幂等返回 Duplicate: res=%+v err=%v", replayRes, err)
	}
	if replayRes.Duplicate != true || replayRes.Accepted != true {
		t.Fatalf("重放应返回首次结果（Accepted=true）且 Duplicate=true: %+v", replayRes)
	}
	replayCont, err := e2.Submit(contCmd)
	if err != nil || !replayCont.Duplicate {
		t.Fatalf("重启后重放 Continue 应幂等: res=%+v err=%v", replayCont, err)
	}
	time.Sleep(150 * time.Millisecond)
	if reopenCalls != 0 {
		t.Fatalf("重启重放不得调用 Runner，实际 %d 次", reopenCalls)
	}
	msgs2 := readFeedProduction(t, st2, env.runID)
	feedAssertIDPrefixes(t, msgs2, wantAll)
	if got := len(readFeedProduction(t, st2, contRun)); got != 2 {
		t.Fatalf("重启后 Continue run feed 消息数变化: %d", got)
	}
}

// TestEngineFeedSurvivesReopenWithoutModelCalls 验证关闭 Engine/Store 后重开：新 Engine 不自动调用 Runner，
// 新 DetailReader.Feed 与 NewFeed.Read 读出同样消息，模型探测零调用。
func TestEngineFeedSurvivesReopenWithoutModelCalls(t *testing.T) {
	env := newAutoMergeEnv(t, "run-feed-reopen", nil)
	replyText := "重开后仍应读到的 lead 原文  \n含换行"
	writeRunner := autoNormalRunner()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.Kind == StepKindContinue && spec.WorkPackageID == "" {
			return StepResult{SessionID: "sess-reopen", Final: replyText, ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		}
		return writeRunner.Run(context.Background(), spec, emit)
	}
	e, sid := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	root := e.Store().Root()
	contRes, err := e.Submit(Command{
		ID: "feed-reopen-cont-1", SessionID: sid, Kind: CmdContinue,
		Payload: mustJSON(ContinuePayload{UserInput: "重开前用户原话\r\n保留  ", MemberID: "reviewer.main"}),
	})
	if err != nil || !contRes.Accepted {
		t.Fatalf("Continue 失败: res=%+v err=%v", contRes, err)
	}
	contRun := contRes.RunID
	waitCond(t, 15*time.Second, "reopen continue done", func() bool {
		return stepByID(e.Projection(), contRun, contRes.StepID).Status == StepDone
	})
	autoSubmitPackages(t, e, env.runID, nil,
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	if _, err := e.Submit(Command{
		ID: "feed-reopen-pass-1", RunID: env.runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", ReviewRaw: passReviewJSON(), CommitSHA: cand}),
	}); err != nil {
		t.Fatalf("pass review 失败: %v", err)
	}
	msgsEnvBefore := readFeedProduction(t, e.Store(), env.runID)
	msgsContBefore := readFeedProduction(t, e.Store(), contRun)
	if len(msgsEnvBefore) != 2 || len(msgsContBefore) != 2 {
		t.Fatalf("重开前 feed 数量不符合预期: env=%d cont=%d", len(msgsEnvBefore), len(msgsContBefore))
	}
	projectionBefore := e.Projection()

	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	st := e.Store()
	if err := st.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}

	runnerCalls := 0
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		runnerCalls++
		return StepResult{}, errors.New("重开后禁止自动执行")
	})})
	if err != nil {
		t.Fatalf("reopen engine: %v", err)
	}
	defer e2.Close()
	time.Sleep(200 * time.Millisecond)
	if runnerCalls != 0 {
		t.Fatalf("重开 Engine 不得调用 Runner，实际 %d 次", runnerCalls)
	}
	proj := e2.Projection()
	for _, runID := range []string{env.runID, contRun} {
		if proj.Runs[runID].State != projectionBefore.Runs[runID].State {
			t.Fatalf("重开后 run %s 状态变化: %s -> %s", runID, projectionBefore.Runs[runID].State, proj.Runs[runID].State)
		}
	}

	modelCalls := 0
	probe := func(string) (string, error) {
		modelCalls++
		panic("重开读取 feed 不得调用模型")
	}
	reader, err := NewDetailReader(root, DetailWithModelCaller(probe))
	if err != nil {
		t.Fatalf("NewDetailReader: %v", err)
	}
	rawEnv, err := reader.Feed(env.runID)
	if err != nil {
		t.Fatalf("DetailReader.Feed env run: %v", err)
	}
	rawCont, err := reader.Feed(contRun)
	if err != nil {
		t.Fatalf("DetailReader.Feed cont run: %v", err)
	}
	if len(rawEnv) != len(msgsEnvBefore) || len(rawCont) != len(msgsContBefore) {
		t.Fatalf("DetailReader.Feed 重开后消息数量不一致: env=%d/%d cont=%d/%d", len(rawEnv), len(msgsEnvBefore), len(rawCont), len(msgsContBefore))
	}
	afterEnv := readFeedProduction(t, st2, env.runID)
	afterCont := readFeedProduction(t, st2, contRun)
	for _, pair := range []struct {
		before, after []Message
	}{{msgsEnvBefore, afterEnv}, {msgsContBefore, afterCont}} {
		for i := range pair.before {
			b, a := pair.before[i], pair.after[i]
			if b.ID != a.ID || b.Author != a.Author || b.Kind != a.Kind || b.Body != a.Body || strings.Join(b.Refs, "|") != strings.Join(a.Refs, "|") || !b.At.Equal(a.At) {
				t.Fatalf("重开后 feed 消息不一致:\n before=%+v\n after=%+v", b, a)
			}
		}
	}
	// DetailReader.Feed（store.FeedMessage）同样保留关键字段且序号连续。
	for i, rm := range rawEnv {
		if rm.ID != msgsEnvBefore[i].ID || rm.Body != msgsEnvBefore[i].Body || rm.Member != msgsEnvBefore[i].Author || rm.Seq != uint64(i+1) {
			t.Fatalf("DetailReader.Feed 消息字段不一致: %+v vs %+v", rm, msgsEnvBefore[i])
		}
	}
	if modelCalls != 0 {
		t.Fatalf("重开读取期间模型调用次数 = %d，必须为 0", modelCalls)
	}
}

// TestEngineFeedWriteFailureNotSilent 注入真实持久化失败（feed.jsonl 路径被目录占用），验证：
//   - 命令路径（Continue）返回明确失败且步骤不启动、主状态如实 needs-human 并重开一致；
//   - 事件路径（步骤完成）不改写既有归一结果，写 feed.failed 审计事件，消息确未落盘。
func TestEngineFeedWriteFailureNotSilent(t *testing.T) {
	t.Run("command_path_continue_user_input", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-cmd-fail", nil)
		runner := &scriptedRunner{}
		e, sid := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		root := e.Store().Root()
		nextRunID := fmt.Sprintf("%s-run-2", sid)
		feedPath := filepath.Join(root, "runs", nextRunID, "feed.jsonl")
		if err := os.MkdirAll(feedPath, 0o700); err != nil {
			t.Fatalf("注入 feed 写入失败（目录占用 feed.jsonl）: %v", err)
		}
		res, err := e.Submit(Command{
			ID: "feed-cmd-fail-cont-1", SessionID: sid, Kind: CmdContinue,
			Payload: mustJSON(ContinuePayload{UserInput: "不能静默丢失的用户原话", MemberID: "reviewer.main"}),
		})
		if err == nil {
			t.Fatal("feed 写失败时命令必须返回错误，不能静默成功")
		}
		if !errors.Is(err, errFeedWrite) {
			t.Fatalf("命令错误应可用于识别 feed 写入失败: %v", err)
		}
		if res.Accepted || res.Status != "feed-write-failed" || res.RunID != nextRunID || res.StepID == "" {
			t.Fatalf("feed 写失败时命令结果不得表现为成功: %+v", res)
		}
		if !strings.Contains(res.Reason, "feed message not persisted") {
			t.Fatalf("命令失败原因应明确说明 feed 未落盘: %q", res.Reason)
		}
		facts := e.Projection().Facts
		if facts["feed.failed.count"] != "1" || facts["feed.failed.lastError"] == "" {
			t.Fatalf("Projection.Facts 应暴露 run 级 feed 写入失败计数/原因（审计之外的可观察性）: %v", facts)
		}
		if calls := runner.snapshotCalls(); len(calls) != 0 {
			t.Fatalf("用户输入未写入 feed 时不得启动 Runner，实际调用 %d 次", len(calls))
		}
		runProj := e.Projection().Runs[nextRunID]
		if !runProj.NeedsHuman {
			t.Fatalf("feed 写失败后 run 必须如实 needs-human: %+v", runProj)
		}
		step := runProj.Steps[res.StepID]
		if step == nil || step.Status != StepNeedsHuman || step.Err == "" {
			t.Fatalf("步骤必须如实归约为 needs-human 而不是 running/done: %+v", step)
		}
		if step.Status == StepRunning || step.Status == StepDone {
			t.Fatalf("不得假称运行或完成: %+v", step)
		}
		js, err := e.Store().ReadEvents(nextRunID)
		if err != nil {
			t.Fatalf("ReadEvents: %v", err)
		}
		sawFeedFailed, sawSealed := false, false
		for _, rec := range js.Records {
			if rec.Kind == "prompt.sealed" {
				sawSealed = true
			}
			if rec.Kind == "feed.failed" {
				sawFeedFailed = true
				if rec.StepID != res.StepID {
					t.Fatalf("feed.failed 应绑定真实 stepID: %+v", rec)
				}
				if !strings.Contains(rec.Body, "feed-user-"+nextRunID) || !strings.Contains(rec.Body, "未落盘") {
					t.Fatalf("feed.failed 审计正文缺少消息 ID/原因: %q", rec.Body)
				}
			}
		}
		if !sawFeedFailed {
			t.Fatal("feed 写失败必须留下 feed.failed 审计事件")
		}
		if sawSealed {
			t.Fatal("未启动 Runner 的步骤不应有 prompt.sealed / step.started")
		}
		if _, err := readFeedProductionGuarded(e.Store(), nextRunID); err == nil {
			t.Fatal("feed 消息确实未落盘：Read 应因目录占用失败，而不是返回成功")
		}

		// 重开：主状态仍如实 needs-human，fake Runner 仍不被调用，恢复 feed 路径后无伪造用户消息。
		if err := e.Close(); err != nil {
			t.Fatalf("Close engine: %v", err)
		}
		st := e.Store()
		if err := st.Close(); err != nil {
			t.Fatalf("Close store: %v", err)
		}
		if err := os.Remove(feedPath); err != nil {
			t.Fatalf("恢复 feed 文件名: %v", err)
		}
		if err := os.WriteFile(feedPath, nil, 0o600); err != nil {
			t.Fatalf("重建空 feed 文件: %v", err)
		}
		st2, err := store.Open(root)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		defer st2.Close()
		reopenCalls := 0
		e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
			reopenCalls++
			return StepResult{}, errors.New("重开后禁止自动执行")
		})})
		if err != nil {
			t.Fatalf("reopen engine: %v", err)
		}
		defer e2.Close()
		time.Sleep(150 * time.Millisecond)
		if reopenCalls != 0 {
			t.Fatalf("重开后不得启动 Runner，实际 %d 次", reopenCalls)
		}
		run2 := e2.Projection().Runs[nextRunID]
		if !run2.NeedsHuman || run2.Steps[res.StepID] == nil || run2.Steps[res.StepID].Status != StepNeedsHuman {
			t.Fatalf("重开后被阻塞步骤状态应保持一致: %+v", run2)
		}
		if msgs, err := NewFeed(st2).Read(nextRunID); err != nil || len(msgs) != 0 {
			t.Fatalf("feed 未成功落盘时不应出现用户消息行: msgs=%v err=%v", feedMessageIDs(msgs), err)
		}
	})

	t.Run("event_path_step_completion", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-ev-fail", nil)
		started := make(chan struct{})
		release := make(chan struct{})
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			close(started)
			<-release
			return StepResult{SessionID: "sess-ev", Final: "完成", ExitCode: 0, Delivered: true, WriteState: WriteWritten}, nil
		})
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		root := e.Store().Root()
		autoSubmitPackages(t, e, env.runID, nil,
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("Runner 未启动")
		}
		proj := e.Projection().Runs[env.runID]
		var stepID string
		for _, id := range proj.StepOrder {
			if s := proj.Steps[id]; s != nil && s.WorkPackageID == "WP-1" && s.Kind == StepKindInitial {
				stepID = s.ID
			}
		}
		if stepID == "" {
			t.Fatal("找不到初始步骤")
		}
		feedPath := filepath.Join(root, "runs", env.runID, "feed.jsonl")
		if err := os.Remove(feedPath); err != nil {
			t.Fatalf("移除 feed.jsonl: %v", err)
		}
		if err := os.Mkdir(feedPath, 0o700); err != nil {
			t.Fatalf("注入 feed 写入失败（目录占用 feed.jsonl）: %v", err)
		}
		close(release)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)

		step := stepByID(e.Projection(), env.runID, stepID)
		if step.Status != StepDone || step.Final != "完成" {
			t.Fatalf("feed 写失败不得破坏步骤正常归约: %+v", step)
		}
		runProj := e.Projection().Runs[env.runID]
		if runProj.NeedsHuman {
			t.Fatalf("事件路径 feed 写失败不得把 run 改为 needs-human: %+v", runProj)
		}
		if pkg := pkgFromProj(e.Projection(), env.runID, "WP-1"); pkg.Status != PkgAwaitingReview {
			t.Fatalf("feed 写失败不得改变包状态: %+v", pkg)
		}
		js, err := e.Store().ReadEvents(env.runID)
		if err != nil {
			t.Fatalf("ReadEvents: %v", err)
		}
		sawCompleted, sawFeedFailed := false, false
		for _, rec := range js.Records {
			switch rec.Kind {
			case "step.completed":
				if rec.StepID == stepID {
					sawCompleted = true
				}
			case "feed.failed":
				sawFeedFailed = true
				if rec.StepID != stepID || rec.MemberID != "coder.c1" {
					t.Fatalf("事件路径 feed.failed 缺少真实 step/member: %+v", rec)
				}
				if !strings.Contains(rec.Body, "feed-result-"+stepID) || !strings.Contains(rec.Body, "coder-result") {
					t.Fatalf("feed.failed 审计正文缺少消息 ID/类型: %q", rec.Body)
				}
			}
		}
		if !sawCompleted {
			t.Fatal("业务事件 step.completed 应照常落盘")
		}
		if !sawFeedFailed {
			t.Fatal("事件路径 feed 写失败必须写 feed.failed 审计事件")
		}
		facts := e.Projection().Facts
		if facts["feed.failed.count"] != "1" || facts["feed.failed.lastError"] == "" {
			t.Fatalf("事件路径 Projection.Facts 应暴露 feed 写入失败计数/原因: %v", facts)
		}
		// 恢复 feed 文件后读取：完成结果消息确实没有写入任何行（不是假称已通知）。
		if err := os.Remove(feedPath); err != nil {
			t.Fatalf("移除占用目录: %v", err)
		}
		if err := os.WriteFile(feedPath, nil, 0o600); err != nil {
			t.Fatalf("恢复空 feed 文件: %v", err)
		}
		msgs, err := NewFeed(e.Store()).Read(env.runID)
		if err != nil {
			t.Fatalf("恢复后读取 feed: %v", err)
		}
		if len(msgs) != 0 {
			t.Fatalf("feed 写失败时不得出现已通知/已写入的假象: %v", feedMessageIDs(msgs))
		}
	})
}

func readFeedProductionGuarded(st *store.Store, runID string) ([]Message, error) {
	return NewFeed(st).Read(runID)
}
