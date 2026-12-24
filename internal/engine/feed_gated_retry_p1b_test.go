package engine

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
)

func feedMessagesWithPrefix(msgs []Message, prefix string) []Message {
	out := make([]Message, 0)
	for _, m := range msgs {
		if strings.HasPrefix(m.ID, prefix) {
			out = append(out, m)
		}
	}
	return out
}

func feedSystemMessageContaining(t *testing.T, msgs []Message, substr string) Message {
	t.Helper()
	for _, m := range msgs {
		if m.Author == AuthorSystem && strings.Contains(m.Body, substr) {
			return m
		}
	}
	t.Fatalf("feed 中找不到正文包含 %q 的 system 消息；现有=%v", substr, feedMessageIDs(msgs))
	return Message{}
}

// TestEngineFeedGatedFailuresEmitNeedsHumanFacts 覆盖 gated review 缺失 ShardID、候选提交不一致、Gate 拒绝、
// 旧批准候选已合入 mission 等 needs-human 分支：每条都要写真实原因的 system 消息（真实 step ref/detail），
// 同一 reason 的重复失败幂等不增行；后置 feed 失败时业务仍 Accepted=true 并带 Warnings，重放不假失败。
func TestEngineFeedGatedFailuresEmitNeedsHumanFacts(t *testing.T) {
	env := newAutoMergeEnv(t, "run-feed-gated-fail", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=auto,main=manual", "", autoNormalRunner())
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	initialStep := ""
	for _, id := range e.Projection().Runs[env.runID].StepOrder {
		if s := stepByID(e.Projection(), env.runID, id); s.WorkPackageID == "WP-1" && s.Kind == StepKindInitial {
			initialStep = s.ID
		}
	}
	if initialStep == "" {
		t.Fatal("未找到 WP-1 初始执行步骤")
	}
	const gatePrefix = "feed-system-needs-human-review-gate-WP-1-r0-"
	gateMsgs := func() []Message {
		return feedMessagesWithPrefix(readFeedProduction(t, e.Store(), env.runID), gatePrefix)
	}
	submitGated := func(id, shardID, commit string) (CommandResult, error) {
		return e.Submit(Command{
			ID: id, RunID: env.runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{
				RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main",
				CommitSHA: commit, ShardID: shardID, ReviewRaw: passReviewJSON(),
			}),
		})
	}
	assertGateFact := func(res CommandResult, wantCount int) Message {
		t.Helper()
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if res.Accepted != true || res.Status != PkgNeedsHuman || res.RunID != env.runID || pkg.Status != PkgNeedsHuman {
			t.Fatalf("gated fail 应 Accepted=true 且业务 needs-human: res=%+v pkg=%+v", res, pkg)
		}
		if res.Reason == "" || pkg.Reason != res.Reason {
			t.Fatalf("gated fail 结果/包状态原因应一致非空: res=%q pkg=%q", res.Reason, pkg.Reason)
		}
		msgs := gateMsgs()
		if len(msgs) != wantCount {
			t.Fatalf("gated needs-human 消息数=%d want=%d: %v", len(msgs), wantCount, feedMessageIDs(readFeedProduction(t, e.Store(), env.runID)))
		}
		for _, m := range msgs {
			if m.Author != AuthorSystem {
				t.Fatalf("gated needs-human 消息必须 system 作者: %+v", m)
			}
		}
		last := msgs[len(msgs)-1]
		if !strings.Contains(last.Body, res.Reason) || !strings.Contains(last.Body, "工作包 WP-1 需人工处理") {
			t.Fatalf("gated needs-human 正文应含真实原因与工作包: %q", last.Body)
		}
		feedAssertRefFirst(t, last, initialStep)
		if !feedHasRef(last, "detail:"+env.runID) {
			t.Fatalf("gated needs-human 消息缺 detail ref: %v", last.Refs)
		}
		if got := feedFailedRecords(t, e.Store(), env.runID); len(got) != 0 {
			t.Fatalf("feed 正常时不应有 feed.failed: %+v", got)
		}
		return last
	}

	// 1) 缺 ShardID。
	res, err := submitGated("gated-fail-missing-0", "", cand)
	if err != nil {
		t.Fatalf("缺 ShardID 提交不应返回业务错误: %v", err)
	}
	if !strings.Contains(res.Reason, "缺少 ShardID") {
		t.Fatalf("缺 ShardID 原因不符: %q", res.Reason)
	}
	firstMsg := assertGateFact(res, 1)
	// 同一 reason（不同命令 ID、不同审阅者成员也可）重放：同 ID 幂等，不增消息。
	res2, err := e.Submit(Command{
		ID: "gated-fail-missing-1", RunID: env.runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", CommitSHA: cand, ShardID: "", ReviewRaw: blockerReviewJSON("B-1")}),
	})
	if err != nil {
		t.Fatalf("重复 gated fail 不应报错: %v", err)
	}
	if same := assertGateFact(res2, 1); same.ID != firstMsg.ID || same.Body != firstMsg.Body {
		t.Fatalf("同 reason 重复 gated fail 应幂等同一条消息: before=%+v after=%+v", firstMsg, same)
	}

	// 2) 候选提交不一致（载荷不是 40 位合法 OID / 与写者 HEAD 不符）。
	res, err = submitGated("gated-fail-mismatch-0", "WP-1-sh-1", "deadbeef")
	if err != nil {
		t.Fatalf("候选不一致提交不应返回业务错误: %v", err)
	}
	if !strings.Contains(res.Reason, "候选提交不一致") {
		t.Fatalf("候选不一致原因不符: %q", res.Reason)
	}
	mismatchMsg := assertGateFact(res, 2)
	if mismatchMsg.ID == firstMsg.ID {
		t.Fatalf("不同 gated fail reason 不得共用同一 ID: %s", mismatchMsg.ID)
	}

	// 3) Gate 拒绝（未知 ShardID 等无效证据）。
	res, err = submitGated("gated-fail-reject-0", "WP-1-unknown-shard", cand)
	if err != nil {
		t.Fatalf("Gate 拒绝提交不应返回业务错误: %v", err)
	}
	if !strings.Contains(res.Reason, "WP-1-unknown-shard") && !strings.Contains(res.Reason, "无效") && !strings.Contains(res.Reason, "拒绝") {
		t.Fatalf("Gate 拒绝原因应含声明/证据信息: %q", res.Reason)
	}
	rejectMsg := assertGateFact(res, 3)
	if rejectMsg.ID == firstMsg.ID || rejectMsg.ID == mismatchMsg.ID {
		t.Fatalf("Gate 拒绝与前述失败应有不同确定性 ID: %s", rejectMsg.ID)
	}

	// 4) 旧 ApprovedSHA 已真实合入 mission，新候选到达时拒绝覆盖并交人。
	oldApproved := cand
	if merged := mergeManualFeed(t, env, e, []string{"src/a.txt"}, oldApproved, "gated-old-approved-merge"); merged == "" {
		t.Fatal("旧批准候选未真实合入 mission")
	}
	autoWrite(t, env.wtPath, "src/a.txt", "package WP-1 v2\n")
	autoGitOK(t, env.wtPath, "add", "src/a.txt")
	autoGitOK(t, env.wtPath, "commit", "-m", "candidate v2 after old approved merge")
	cand2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	e.RegisterCommandHandler("test.set-approved-old", func(e *Engine, cmd Command) (CommandResult, error) {
		pkg := e.runs[env.runID].Packages["WP-1"]
		pkg.ApprovedSHA = oldApproved
		return CommandResult{Accepted: true, RunID: env.runID, StepID: pkg.ActiveStepID, Status: pkg.Status}, nil
	})
	if res, err := e.Submit(Command{ID: "gated-set-old-approved", RunID: env.runID, Kind: "test.set-approved-old"}); err != nil || !res.Accepted {
		t.Fatalf("设置旧 ApprovedSHA 失败: res=%+v err=%v", res, err)
	}
	res, err = submitGated("gated-fail-old-approved-0", "WP-1-sh-1", cand2)
	if err != nil {
		t.Fatalf("旧批准已合入分支不应返回业务错误: %v", err)
	}
	if !strings.Contains(res.Reason, "旧批准候选") || !strings.Contains(res.Reason, "已合入 mission") {
		t.Fatalf("旧批准候选已合入原因不符: %q", res.Reason)
	}
	oldMsg := assertGateFact(res, 4)
	if oldMsg.ID == firstMsg.ID || oldMsg.ID == mismatchMsg.ID || oldMsg.ID == rejectMsg.ID {
		t.Fatalf("旧批准已合入消息应使用新判别 ID: %s", oldMsg.ID)
	}
	if pkg := pkgFromProj(e.Projection(), env.runID, "WP-1"); pkg.ApprovedSHA != oldApproved {
		t.Fatalf("拒绝新候选时不应改写旧 ApprovedSHA: %q", pkg.ApprovedSHA)
	}

	// 5) gated fail 后置 feed 失败：业务归约已生效 → Accepted=true + Status needs-human + Warnings，
	//    同命令重放仍 Accepted=true+同 Warnings（Duplicate），feed.failed 审计保留。
	breakFeedWithDirectory(t, e.Store(), env.runID)
	failCmd := Command{
		ID: "gated-fail-feed-error-0", RunID: env.runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", ReviewRaw: passReviewJSON()}),
	}
	res, err = e.Submit(failCmd)
	if err != nil || !res.Accepted || res.Status != PkgNeedsHuman {
		t.Fatalf("gated fail 后置 feed 失败应 Accepted=true 且 Status=needs-human: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Reason, "缺少 ShardID") {
		t.Fatalf("feed 失败不应改变真实业务原因: %q", res.Reason)
	}
	assertFeedWarnings(t, res, "gated fail")
	if pkg := pkgFromProj(e.Projection(), env.runID, "WP-1"); pkg.Status != PkgNeedsHuman || !strings.Contains(pkg.Reason, "缺少 ShardID") {
		t.Fatalf("feed 失败时 gated 业务状态必须已生效: %+v", pkg)
	}
	failedIDs := feedFailedMessageIDs(t, e.Store(), env.runID)
	foundAudit := false
	for _, id := range failedIDs {
		if strings.HasPrefix(id, gatePrefix) {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatalf("gated fail 的 feed 写失败应留 feed.failed 审计（ID 前缀 %s）: %v", gatePrefix, failedIDs)
	}
	replay, err := e.Submit(failCmd)
	if err != nil || !replay.Duplicate || !replay.Accepted || replay.Status != PkgNeedsHuman {
		t.Fatalf("gated fail feed 失败后同 ID 重放不得假失败: res=%+v err=%v", replay, err)
	}
	assertFeedWarnings(t, replay, "gated fail replay")
	if len(replay.Warnings) != len(res.Warnings) {
		t.Fatalf("重放 Warnings 应与首次一致: first=%v replay=%v", res.Warnings, replay.Warnings)
	}
}

// TestEngineFeedReworkRetryDispatchAndFailure 覆盖 rework.retry：WriteNone 不消耗额度后显式重试成功派新打回，
// 必须写成行“已派第 N 轮打回…步骤 X”的 system 消息（新 stepID 进 ID/refs）；成员锁导致派生失败时
// 归约 needs-human、写 rework-failed 消息，且命令返回业务失败。
func TestEngineFeedReworkRetryDispatchAndFailure(t *testing.T) {
	env := newAutoMergeEnv(t, "run-feed-retry-rework", nil)
	var reworkCalls atomic.Int32
	writeRunner := autoNormalRunner()
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		switch {
		case spec.ID == "retry-lock-c1":
			<-ctx.Done()
			return StepResult{SessionID: "sess-lock", Err: ctx.Err(), ExitCode: 1, Delivered: true, WriteState: WriteUnknown}, nil
		case spec.Kind == StepKindRework:
			if reworkCalls.Add(1) == 2 {
				return writeRunner.Run(ctx, spec, emit)
			}
			return StepResult{SessionID: "sess-rework", Final: "未写代码", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		default:
			return writeRunner.Run(ctx, spec, emit)
		}
	})
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	autoSubmitPackages(t, e, env.runID, nil,
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand1 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	failCmd := func(id, issueID, commit string) Command {
		return Command{
			ID: id, RunID: env.runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", CommitSHA: commit, ReviewRaw: blockerReviewJSON(issueID)}),
		}
	}
	retryCmd := func(id string) Command {
		return Command{ID: id, RunID: env.runID, Kind: CmdRetryRework, Payload: mustJSON(ReworkRetryPayload{RunID: env.runID, PackageID: "WP-1"})}
	}
	waitRetryable := func(rounds int, msg string) {
		t.Helper()
		waitCond(t, 30*time.Second, msg, func() bool {
			p := pkgFromProj(e.Projection(), env.runID, "WP-1")
			return p.RetryableRework && p.PendingRework == nil && p.ReworkRounds == rounds
		})
	}

	// 第一轮 fail 派 rework#1（返回 WriteNone，不消耗额度）。
	if res, err := e.Submit(failCmd("retry-fail-1", "B-1", cand1)); err != nil || !res.Accepted {
		t.Fatalf("首次 blocker fail 失败: res=%+v err=%v", res, err)
	}
	waitRetryable(0, "rework#1 WriteNone 后进入可重试")
	var oldRework string
	for _, id := range e.Projection().Runs[env.runID].StepOrder {
		if s := stepByID(e.Projection(), env.runID, id); s.WorkPackageID == "WP-1" && s.Kind == StepKindRework {
			oldRework = s.ID
		}
	}
	if oldRework == "" {
		t.Fatal("第一轮打回未生成步骤")
	}

	// 显式重试成功：派新 rework 步骤（同轮第 1 轮），必须补写 rework-dispatched feed。
	res, err := e.Submit(retryCmd("retry-cmd-1"))
	if err != nil {
		t.Fatalf("rework.retry 成功不应报错: %v (res=%+v)", err, res)
	}
	if !res.Accepted || res.Status != "rework-dispatched" || res.StepID == "" || res.StepID == oldRework {
		t.Fatalf("rework.retry 结果应指向新打回步骤: res=%+v old=%s", res, oldRework)
	}
	retryStep := res.StepID
	msgs := readFeedProduction(t, e.Store(), env.runID)
	dispatchMsg := feedMessageByID(t, msgs, "feed-system-rework-WP-1-r1-"+retryStep)
	if dispatchMsg.Author != AuthorSystem {
		t.Fatalf("打回派发消息必须 system 作者: %+v", dispatchMsg)
	}
	for _, want := range []string{"已派第 1 轮打回给成员 coder.c1", "步骤 " + retryStep, "1 blocker", "问题：B-1", "工作包 WP-1 审查未通过"} {
		if !strings.Contains(dispatchMsg.Body, want) {
			t.Fatalf("rework.retry 派发消息正文缺 %q: %q", want, dispatchMsg.Body)
		}
	}
	feedAssertRefFirst(t, dispatchMsg, retryStep)
	if !feedHasRef(dispatchMsg, "detail:"+env.runID) {
		t.Fatalf("rework.retry 派发消息缺 detail ref: %v", dispatchMsg.Refs)
	}
	waitCond(t, 30*time.Second, "rework.retry 的 rework#2 写代码并消耗第 1 轮", func() bool {
		p := pkgFromProj(e.Projection(), env.runID, "WP-1")
		return p.ReworkRounds == 1 && p.Status == PkgAwaitingReview && p.PendingRework == nil
	})
	cand2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	if cand2 == cand1 {
		t.Fatal("成功重试的打回应产生新候选提交")
	}

	// 第二轮 fail（B-2）→ rework#3 WriteNone，仍可重试；随后用成员锁阻塞再次 retry。
	if res, err := e.Submit(failCmd("retry-fail-2", "B-2", cand2)); err != nil || !res.Accepted {
		t.Fatalf("第二次 blocker fail 失败: res=%+v err=%v", res, err)
	}
	waitRetryable(1, "第二轮打回 WriteNone 后仍可重试（rounds=1）")
	if _, err := e.Submit(Command{
		ID: "retry-lock-submit", RunID: env.runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{RunID: env.runID, StepID: "retry-lock-c1", MemberID: "coder.c1", Prompt: "阻塞成员", Owns: []string{"src/lock.txt"}}),
	}); err != nil {
		t.Fatalf("提交阻塞步骤失败: %v", err)
	}
	waitCond(t, 30*time.Second, "成员锁阻塞步骤 running", func() bool {
		return stepByID(e.Projection(), env.runID, "retry-lock-c1").Status == StepRunning
	})
	if res, err := e.Submit(Command{
		ID: "retry-lock-cancel", RunID: env.runID, Kind: CmdCancelStep,
		Payload: mustJSON(CancelPayload{RunID: env.runID, StepID: "retry-lock-c1"}),
	}); err != nil || !res.Accepted {
		t.Fatalf("取消阻塞步骤失败: res=%+v err=%v", res, err)
	}
	waitCond(t, 30*time.Second, "未证实停止的步骤进入 cancelled 并锁成员", func() bool {
		return stepByID(e.Projection(), env.runID, "retry-lock-c1").Status == StepCancelled
	})

	beforeRetryCount := len(readFeedProduction(t, e.Store(), env.runID))
	failRes, err := e.Submit(retryCmd("retry-cmd-locked"))
	if err == nil || failRes.Accepted {
		t.Fatalf("成员锁未释放时 rework.retry 应返回业务失败: res=%+v err=%v", failRes, err)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	if pkg.Status != PkgNeedsHuman || pkg.Reason == "" || !strings.Contains(pkg.Reason, "打回无法派生") || !strings.Contains(pkg.Reason, "成员锁未释放") {
		t.Fatalf("rework.retry 派生失败应归约 needs-human 并带真实原因: %+v", pkg)
	}
	msgs = readFeedProduction(t, e.Store(), env.runID)
	if len(msgs) != beforeRetryCount+1 {
		t.Fatalf("rework.retry 失败应新增一条真实原因消息: before=%d after=%v", beforeRetryCount, feedMessageIDs(msgs))
	}
	failedMsg := feedMessageByIDPrefix(t, msgs, "feed-system-rework-failed-WP-1-r1-")
	if failedMsg.Author != AuthorSystem || !strings.Contains(failedMsg.Body, "成员锁未释放") || !strings.Contains(failedMsg.Body, "打回无法派生") {
		t.Fatalf("rework-failed 消息应说明真实派生失败原因: %+v", failedMsg)
	}
	if !feedHasRef(failedMsg, "detail:"+env.runID) {
		t.Fatalf("rework-failed 消息缺 detail ref: %v", failedMsg.Refs)
	}
	// 同一失败命令重放不增行、不缓存假失败（业务失败本身不因 feed 成功而变 Accepted）。
	replay, err := e.Submit(retryCmd("retry-cmd-locked"))
	if err != nil || replay.Accepted || !replay.Duplicate {
		t.Fatalf("业务失败的 rework.retry 重放应保持失败且 Duplicate: res=%+v err=%v", replay, err)
	}
	if got := len(readFeedProduction(t, e.Store(), env.runID)); got != len(msgs) {
		t.Fatalf("失败重放不应追加 feed: %d != %d", got, len(msgs))
	}
}
