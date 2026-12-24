package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

func breakFeedWithDirectory(t *testing.T, st *store.Store, runID string) string {
	t.Helper()
	feedPath := filepath.Join(st.RunDir(runID), "feed.jsonl")
	if err := os.Remove(feedPath); err != nil && !os.IsNotExist(err) {
		t.Fatalf("移除 feed.jsonl: %v", err)
	}
	if err := os.Mkdir(feedPath, 0o700); err != nil {
		t.Fatalf("以目录占用 feed.jsonl 注入写入失败: %v", err)
	}
	return feedPath
}

func restoreEmptyFeedFile(t *testing.T, feedPath string) {
	t.Helper()
	if err := os.Remove(feedPath); err != nil && !os.IsNotExist(err) {
		t.Fatalf("移除占用目录: %v", err)
	}
	if err := os.WriteFile(feedPath, nil, 0o600); err != nil {
		t.Fatalf("恢复空 feed 文件: %v", err)
	}
}

func feedFailedRecords(t *testing.T, st *store.Store, runID string) []store.EventRecord {
	t.Helper()
	js, err := st.ReadEvents(runID)
	if err != nil {
		t.Fatalf("ReadEvents(%s): %v", runID, err)
	}
	out := make([]store.EventRecord, 0)
	for _, rec := range js.Records {
		if rec.Kind == "feed.failed" {
			out = append(out, rec)
		}
	}
	return out
}

func feedFailedMessageIDs(t *testing.T, st *store.Store, runID string) []string {
	t.Helper()
	ids := make([]string, 0)
	for _, rec := range feedFailedRecords(t, st, runID) {
		var data map[string]any
		if err := json.Unmarshal(rec.Data, &data); err == nil {
			if id, ok := data["messageId"].(string); ok {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func assertFeedWarnings(t *testing.T, res CommandResult, label string) {
	t.Helper()
	if len(res.Warnings) == 0 {
		t.Fatalf("%s: 后置 feed 失败必须返回 Warnings: %+v", label, res)
	}
	joined := strings.Join(res.Warnings, "\n")
	if !strings.Contains(joined, "业务操作已生效，但群聊消息未落盘") || !strings.Contains(joined, "feed message not persisted") {
		t.Fatalf("%s: Warnings 必须明确业务已生效但 feed 未落盘: %q", label, joined)
	}
}

func hasStringPrefix(list []string, prefix string) bool {
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

// TestEngineFeedWarningsForPostCommitFailures 验证业务状态已生效后仅 feed 写失败时：
// 命令 Accepted=true + 真实 Status/Reason + Warnings；账本缓存同一结果，同 ID 重放仍 Accepted=true+warning；
// feed.failed 审计/Facts 保留；前置 Continue 用户输入失败仍 Accepted=false（见既有 TestEngineFeedWriteFailureNotSilent）。
func TestEngineFeedWarningsForPostCommitFailures(t *testing.T) {
	t.Run("review_pass_and_manual_publish", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-warn-pass", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		autoSubmitPackages(t, e, env.runID, nil,
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		breakFeedWithDirectory(t, e.Store(), env.runID)

		passCmd := Command{
			ID: "warn-pass-cmd", RunID: env.runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", ReviewRaw: passReviewJSON(), CommitSHA: cand}),
		}
		res, err := e.Submit(passCmd)
		if err != nil || !res.Accepted || res.Status != PkgPassed {
			t.Fatalf("review pass 后置 feed 失败应 Accepted=true 且保留真实 passed 状态: res=%+v err=%v", res, err)
		}
		assertFeedWarnings(t, res, "review pass")
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if !pkg.ReviewPassed || pkg.Status != PkgPassed {
			t.Fatalf("业务状态 review pass 必须已生效: %+v", pkg)
		}
		failedIDs := feedFailedMessageIDs(t, e.Store(), env.runID)
		if !hasStringPrefix(failedIDs, "feed-review-WP-1-r0-pass-") {
			t.Fatalf("应留下 review pass 消息的 feed.failed 审计: %v", failedIDs)
		}
		if got := e.Projection().Facts["feed.failed.count"]; got == "" || got == "0" {
			t.Fatalf("Projection.Facts 应暴露 feed.failed.count: %v", e.Projection().Facts)
		}
		eventsBefore := len(feedFailedRecords(t, e.Store(), env.runID))
		factsBefore := e.Projection().Facts["feed.failed.count"]

		replay, err := e.Submit(passCmd)
		if err != nil || !replay.Duplicate || !replay.Accepted || replay.Status != PkgPassed {
			t.Fatalf("同 ID 重放必须幂等返回 Accepted=true+真实状态: res=%+v err=%v", replay, err)
		}
		assertFeedWarnings(t, replay, "review pass replay")
		if strings.Join(replay.Warnings, "\n") != strings.Join(res.Warnings, "\n") {
			t.Fatalf("重放 Warnings 应一致: got=%v want=%v", replay.Warnings, res.Warnings)
		}
		if got := len(feedFailedRecords(t, e.Store(), env.runID)); got != eventsBefore {
			t.Fatalf("重放不应重新尝试写 feed/新增 feed.failed: before=%d after=%d", eventsBefore, got)
		}
		if got := e.Projection().Facts["feed.failed.count"]; got != factsBefore {
			t.Fatalf("重放不应增加 feed 失败计数: before=%s after=%s", factsBefore, got)
		}

		pubCmd := Command{
			ID: "warn-pub-cmd", RunID: env.runID, Kind: CmdPublishPackage,
			Payload: mustJSON(PublishPayload{RunID: env.runID, PackageID: "WP-1", MergeCommit: "merge-sha-E1", ApprovedSHA: cand, Confirmed: true}),
		}
		pubRes, err := e.Submit(pubCmd)
		if err != nil || !pubRes.Accepted || pubRes.Status != PkgPublished {
			t.Fatalf("发布后置 feed 失败应 Accepted=true 且保留 published 状态: res=%+v err=%v", pubRes, err)
		}
		assertFeedWarnings(t, pubRes, "manual publish")
		pkg = pkgFromProj(e.Projection(), env.runID, "WP-1")
		if pkg.Status != PkgPublished || pkg.MergeCommit != "merge-sha-E1" {
			t.Fatalf("发布业务状态必须已生效: %+v", pkg)
		}
		failedIDs = feedFailedMessageIDs(t, e.Store(), env.runID)
		if !hasStringPrefix(failedIDs, "feed-merge-WP-1-") {
			t.Fatalf("应留下发布消息的 feed.failed 审计: %v", failedIDs)
		}
		pubReplay, err := e.Submit(pubCmd)
		if err != nil || !pubReplay.Duplicate || !pubReplay.Accepted || pubReplay.Status != PkgPublished {
			t.Fatalf("发布命令同 ID 重放不得假失败: res=%+v err=%v", pubReplay, err)
		}
		assertFeedWarnings(t, pubReplay, "manual publish replay")
	})

	t.Run("review_fail_rework", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-warn-rework", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		autoSubmitPackages(t, e, env.runID, nil,
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		breakFeedWithDirectory(t, e.Store(), env.runID)

		failCmd := Command{
			ID: "warn-fail-cmd", RunID: env.runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", ReviewRaw: blockerReviewJSON("B-1"), CommitSHA: cand}),
		}
		res, err := e.Submit(failCmd)
		if err != nil || !res.Accepted || res.Status != PkgRunning {
			t.Fatalf("review fail 后置 feed 失败应 Accepted=true 且保留真实 running 状态: res=%+v err=%v", res, err)
		}
		assertFeedWarnings(t, res, "review fail + rework dispatch")
		proj := e.Projection().Runs[env.runID]
		var reworkStep string
		for _, id := range proj.StepOrder {
			if s := proj.Steps[id]; s != nil && s.WorkPackageID == "WP-1" && s.Kind == StepKindRework {
				reworkStep = s.ID
			}
		}
		if reworkStep == "" {
			t.Fatal("review fail 必须已派发真实 rework 步骤")
		}
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if pkg.Status != PkgRunning || pkg.PendingRework == nil || pkg.PendingRework.StepID != reworkStep {
			t.Fatalf("打回业务状态必须已生效: %+v", pkg)
		}
		failedIDs := feedFailedMessageIDs(t, e.Store(), env.runID)
		if !hasStringPrefix(failedIDs, "feed-review-WP-1-r0-fail-") || !hasStringPrefix(failedIDs, "feed-system-rework-WP-1-r1-"+reworkStep) {
			t.Fatalf("review fail 与 rework 派发消息都应留下 feed.failed 审计: %v", failedIDs)
		}
		replay, err := e.Submit(failCmd)
		if err != nil || !replay.Duplicate || !replay.Accepted {
			t.Fatalf("失败打回命令同 ID 重放不得假失败: res=%+v err=%v", replay, err)
		}
		assertFeedWarnings(t, replay, "review fail replay")
		waitCond(t, 30*time.Second, "rework done after feed warnings", func() bool {
			return pkgFromProj(e.Projection(), env.runID, "WP-1").ReworkRounds == 1
		})
		if got := stepByID(e.Projection(), env.runID, reworkStep); got.Status != StepDone {
			t.Fatalf("后置 feed 失败不得阻止打回步骤正常完成: %+v", got)
		}
		if !hasStringPrefix(feedFailedMessageIDs(t, e.Store(), env.runID), "feed-result-"+reworkStep) {
			t.Fatalf("打回步骤完成消息失败也应留下 feed.failed 审计: %v", feedFailedMessageIDs(t, e.Store(), env.runID))
		}
	})

	t.Run("queued_cancel", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-warn-cancel", nil)
		started := make(chan struct{})
		release := make(chan struct{})
		closed := false
		defer func() {
			if !closed {
				close(release)
			}
		}()
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if spec.ID == "warn-cancel-blocker" {
				close(started)
				<-release
				return StepResult{SessionID: "s-block", Final: "blocker done", ExitCode: 0, Delivered: true, WriteState: WriteWritten}, nil
			}
			return StepResult{SessionID: "s-q", Final: "queued done", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		})
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		if _, err := e.Submit(Command{
			ID: "warn-cancel-sub-blocker", RunID: env.runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{RunID: env.runID, StepID: "warn-cancel-blocker", MemberID: "coder.c1", Prompt: "block", Owns: []string{"src/a.txt"}}),
		}); err != nil {
			t.Fatalf("提交阻塞步骤: %v", err)
		}
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("阻塞步骤未启动")
		}
		if _, err := e.Submit(Command{
			ID: "warn-cancel-sub-queued", RunID: env.runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{RunID: env.runID, StepID: "warn-cancel-queued", MemberID: "coder.c1", Prompt: "queued", Owns: []string{"src/a.txt"}}),
		}); err != nil {
			t.Fatalf("提交排队步骤: %v", err)
		}
		waitCond(t, 30*time.Second, "queued step waiting", func() bool {
			s := stepByID(e.Projection(), env.runID, "warn-cancel-queued")
			return s.Status == StepQueued && s.Reason != ""
		})
		breakFeedWithDirectory(t, e.Store(), env.runID)
		cancelCmd := Command{
			ID: "warn-cancel-cmd", RunID: env.runID, Kind: CmdCancelStep,
			Payload: mustJSON(CancelPayload{RunID: env.runID, StepID: "warn-cancel-queued"}),
		}
		res, err := e.Submit(cancelCmd)
		if err != nil || !res.Accepted || res.Status != StepCancelled {
			t.Fatalf("排队取消后置 feed 失败应 Accepted=true 且 status=cancelled: res=%+v err=%v", res, err)
		}
		assertFeedWarnings(t, res, "queued cancel")
		if got := stepByID(e.Projection(), env.runID, "warn-cancel-queued"); got.Status != StepCancelled {
			t.Fatalf("排队取消失败后业务状态必须仍为 cancelled: %+v", got)
		}
		replay, err := e.Submit(cancelCmd)
		if err != nil || !replay.Duplicate || !replay.Accepted || replay.Status != StepCancelled {
			t.Fatalf("排队取消同 ID 重放不得假失败: res=%+v err=%v", replay, err)
		}
		assertFeedWarnings(t, replay, "queued cancel replay")
		if !hasStringPrefix(feedFailedMessageIDs(t, e.Store(), env.runID), "feed-system-step-cancelled-warn-cancel-queued") {
			t.Fatalf("排队取消应留下 feed.failed 审计: %v", feedFailedMessageIDs(t, e.Store(), env.runID))
		}
		close(release)
		closed = true
		waitCond(t, 30*time.Second, "blocker done after cancel warnings", func() bool {
			return stepByID(e.Projection(), env.runID, "warn-cancel-blocker").Status == StepDone
		})
	})

	t.Run("abandon", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-warn-abandon", nil)
		release := make(chan struct{})
		closed := false
		defer func() {
			if !closed {
				close(release)
			}
		}()
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			emit(StepEvent{Kind: EvDelivered, Delivered: true})
			<-release
			return StepResult{Err: errors.New("released after abandon"), ExitCode: 1, WriteState: WriteUnknown}, nil
		})
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		if _, err := e.Submit(Command{
			ID: "warn-abandon-sub", RunID: env.runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{RunID: env.runID, StepID: "warn-abandon-s1", MemberID: "coder.c1", Prompt: "abandon", Owns: []string{"src/abandon.txt"}}),
		}); err != nil {
			t.Fatalf("提交放弃步骤: %v", err)
		}
		waitCond(t, 30*time.Second, "abandon step running", func() bool {
			return stepByID(e.Projection(), env.runID, "warn-abandon-s1").Status == StepRunning
		})
		if _, err := e.Submit(Command{
			ID: "warn-abandon-cancel", RunID: env.runID, Kind: CmdCancelStep,
			Payload: mustJSON(CancelPayload{RunID: env.runID, StepID: "warn-abandon-s1"}),
		}); err != nil {
			t.Fatalf("取消请求: %v", err)
		}
		waitCond(t, 30*time.Second, "abandon step cancelling", func() bool {
			return stepByID(e.Projection(), env.runID, "warn-abandon-s1").Status == StepCancelling
		})
		breakFeedWithDirectory(t, e.Store(), env.runID)
		abCmd := Command{
			ID: "warn-abandon-cmd", RunID: env.runID, Kind: CmdAbandonStop,
			Payload: mustJSON(ConfirmAbandon{Confirmed: true, Reason: "warn abandon reason", Actor: "operator-warn", StepID: "warn-abandon-s1"}),
		}
		res, err := e.Submit(abCmd)
		if err != nil || !res.Accepted || res.Status != "abandoned" {
			t.Fatalf("放弃等待后置 feed 失败应 Accepted=true 且 status=abandoned: res=%+v err=%v", res, err)
		}
		assertFeedWarnings(t, res, "abandon")
		if got := stepByID(e.Projection(), env.runID, "warn-abandon-s1"); got.Status != StepAbandoned {
			t.Fatalf("放弃等待业务状态必须仍为 abandoned: %+v", got)
		}
		replay, err := e.Submit(abCmd)
		if err != nil || !replay.Duplicate || !replay.Accepted || replay.Status != "abandoned" {
			t.Fatalf("放弃等待同 ID 重放不得假失败: res=%+v err=%v", replay, err)
		}
		assertFeedWarnings(t, replay, "abandon replay")
		if !hasStringPrefix(feedFailedMessageIDs(t, e.Store(), env.runID), "feed-system-abandon-warn-abandon-s1-") {
			t.Fatalf("放弃等待应留下 feed.failed 审计: %v", feedFailedMessageIDs(t, e.Store(), env.runID))
		}
		close(release)
		closed = true
		time.Sleep(150 * time.Millisecond)
		if got := stepByID(e.Projection(), env.runID, "warn-abandon-s1"); got.Status != StepAbandoned {
			t.Fatalf("迟到事件不得覆盖 abandoned: %+v", got)
		}
	})
}

// TestEngineFeedUnverifiedManualShasNotPresentedAsVerified 验证非 gated review 的假 CommitSHA 与
// 人工发布命令载荷里的假 MergeCommit 都不会写成 artifact:/merge: 事实或“已验证/已合并”措辞。
func TestEngineFeedUnverifiedManualShasNotPresentedAsVerified(t *testing.T) {
	env := newAutoMergeEnv(t, "run-feed-unverified-shas", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	autoSubmitPackages(t, e, env.runID, nil,
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	res, err := e.Submit(Command{
		ID: "unverified-pass-1", RunID: env.runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", ReviewRaw: passReviewJSON(), CommitSHA: "declared-fake-sha"}),
	})
	if err != nil || !res.Accepted || res.Status != PkgPassed {
		t.Fatalf("legacy pass review 业务语义不应被 feed 核验改变: res=%+v err=%v", res, err)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	if pkg.ApprovedSHA != "declared-fake-sha" {
		t.Fatalf("既有 pkg.ApprovedSHA 业务字段语义必须保持: %q", pkg.ApprovedSHA)
	}
	msgs := readFeedProduction(t, e.Store(), env.runID)
	reviewMsg := feedMessageByIDPrefix(t, msgs, "feed-review-WP-1-r0-pass-")
	for _, r := range reviewMsg.Refs {
		if strings.HasPrefix(r, "artifact:") {
			t.Fatalf("未核验 CommitSHA 不得写成 artifact ref: %v", reviewMsg.Refs)
		}
	}
	if strings.Contains(reviewMsg.Body, "已验证") || strings.Contains(reviewMsg.Body, "declared-fake-sha") {
		t.Fatalf("review 正文不得把命令载荷 SHA 当已验证事实: %q", reviewMsg.Body)
	}
	feedAssertRefFirst(t, reviewMsg, pkg.ActiveStepID)

	pubRes, err := e.Submit(Command{
		ID: "unverified-pub-1", RunID: env.runID, Kind: CmdPublishPackage,
		Payload: mustJSON(PublishPayload{RunID: env.runID, PackageID: "WP-1", MergeCommit: "merge-sha-1", ApprovedSHA: pkg.ApprovedSHA, Confirmed: true}),
	})
	if err != nil || !pubRes.Accepted || pubRes.Status != PkgPublished {
		t.Fatalf("人工发布业务语义不应改变: res=%+v err=%v", pubRes, err)
	}
	msgs = readFeedProduction(t, e.Store(), env.runID)
	pubMsg := feedMessageByIDPrefix(t, msgs, "feed-merge-WP-1-unverified-merge-sha-1")
	if pubMsg.Author != AuthorSystem || pubMsg.Kind != KindSystem {
		t.Fatalf("未核验人工发布消息必须 system 作者: %+v", pubMsg)
	}
	if !strings.Contains(pubMsg.Body, "未经 Git 核验") || !strings.Contains(pubMsg.Body, "不作为已合入证据") || !strings.Contains(pubMsg.Body, "merge-sha-1") {
		t.Fatalf("未核验 mergeCommit 正文措辞不诚实: %q", pubMsg.Body)
	}
	if strings.Contains(pubMsg.Body, "已由人工确认发布合并到 mission") || strings.Contains(pubMsg.Body, "已自动合并") {
		t.Fatalf("未核验 mergeCommit 不得宣称已合并: %q", pubMsg.Body)
	}
	for _, r := range pubMsg.Refs {
		if strings.HasPrefix(r, "merge:") || strings.HasPrefix(r, "artifact:") {
			t.Fatalf("未核验 mergeCommit 不得写 merge:/artifact: ref: %v", pubMsg.Refs)
		}
	}
	feedAssertRefFirst(t, pubMsg, pkg.ActiveStepID)
	if !feedHasRef(pubMsg, "detail:"+env.runID) {
		t.Fatalf("未核验人工发布消息仍应带 detail ref: %v", pubMsg.Refs)
	}
}

// TestEngineFeedReviewSameRoundDifferentFacts 验证同一轮两次不同 fail review 各自成行（不同确定 ID/正文），
// 且未核验命令载荷 CommitSHA 不写 artifact ref。
func TestEngineFeedReviewSameRoundDifferentFacts(t *testing.T) {
	env := newAutoMergeEnv(t, "run-feed-same-round", nil)
	writeRunner := autoNormalRunner()
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == "lock-coder-c1" {
			emit(StepEvent{Kind: EvDelivered, Delivered: true})
			<-ctx.Done()
			return StepResult{Err: ctx.Err(), ExitCode: 1, WriteState: WriteUnknown}, nil
		}
		return writeRunner.Run(ctx, spec, emit)
	})
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	autoSubmitPackages(t, e, env.runID, nil,
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	var initialStep string
	for _, id := range e.Projection().Runs[env.runID].StepOrder {
		if s := e.Projection().Runs[env.runID].Steps[id]; s != nil && s.WorkPackageID == "WP-1" && s.Kind == StepKindInitial {
			initialStep = s.ID
		}
	}
	if initialStep == "" {
		t.Fatal("找不到初始写步骤")
	}
	// 取消一个无 StopFacts 的步骤使 coder.c1 成员锁住；之后 startReworkAttempt 在派生前失败，
	// 不发生轮次递增，因此两次不同 fail review 都落在同一 round 0。
	if _, err := e.Submit(Command{
		ID: "same-round-lock-sub", RunID: env.runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{RunID: env.runID, StepID: "lock-coder-c1", MemberID: "coder.c1", Prompt: "lock", Owns: []string{"src/lock.txt"}}),
	}); err != nil {
		t.Fatalf("提交锁成员步骤: %v", err)
	}
	waitCond(t, 30*time.Second, "lock step running", func() bool {
		return stepByID(e.Projection(), env.runID, "lock-coder-c1").Status == StepRunning
	})
	if _, err := e.Cancel(env.runID, "lock-coder-c1", "same-round-lock-cancel"); err != nil {
		t.Fatalf("取消锁成员步骤: %v", err)
	}
	waitCond(t, 30*time.Second, "lock step cancelled unproven", func() bool {
		return stepByID(e.Projection(), env.runID, "lock-coder-c1").Status == StepCancelled
	})

	fail1 := Command{
		ID: "same-round-fail-1", RunID: env.runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", ReviewRaw: blockerReviewJSON("B-1"), CommitSHA: "declared-sha-1"}),
	}
	if res, err := e.Submit(fail1); err == nil || res.Accepted {
		t.Fatalf("成员锁下打回无法派生应按业务错误返回: res=%+v err=%v", res, err)
	}
	fail2Raw := json.RawMessage(`{"verdict":"fail","summary":"第二个不同的阻塞问题","issues":[{"id":"B-2","severity":"blocker","file":"b.go","line":9,"ac":"AC-1","title":"另一处阻塞","detail":"不同详情","suggestion":"另一修复"}]}`)
	fail2 := Command{
		ID: "same-round-fail-2", RunID: env.runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", ReviewRaw: fail2Raw, CommitSHA: "declared-sha-2"}),
	}
	if res, err := e.Submit(fail2); err == nil || res.Accepted {
		t.Fatalf("第二次不同 fail 同样应业务失败返回: res=%+v err=%v", res, err)
	}
	msgs := readFeedProduction(t, e.Store(), env.runID)
	failMsgs := make([]Message, 0, 2)
	for _, m := range msgs {
		if strings.HasPrefix(m.ID, "feed-review-WP-1-r0-fail-") {
			failMsgs = append(failMsgs, m)
		}
	}
	if len(failMsgs) != 2 {
		t.Fatalf("同一轮两次不同 fail 应各有一条 review-result，实际 %d: %v", len(failMsgs), feedMessageIDs(msgs))
	}
	if failMsgs[0].ID == failMsgs[1].ID {
		t.Fatalf("不同 fail 事实不得共用 ID（否则被静默去重）: %s", failMsgs[0].ID)
	}
	if failMsgs[0].Author != "reviewer.main" || failMsgs[1].Author != "reviewer.main" || failMsgs[0].Kind != KindReviewFact || failMsgs[1].Kind != KindReviewFact {
		t.Fatalf("review fail 作者/类型错误: %+v / %+v", failMsgs[0], failMsgs[1])
	}
	if !strings.Contains(failMsgs[0].Body, "问题：B-1") || !strings.Contains(failMsgs[1].Body, "问题：B-2") {
		t.Fatalf("两条 fail 正文应各含自己的 issue: %q / %q", failMsgs[0].Body, failMsgs[1].Body)
	}
	for _, m := range failMsgs {
		feedAssertRefFirst(t, m, initialStep)
		for _, r := range m.Refs {
			if strings.HasPrefix(r, "artifact:") || strings.Contains(r, "declared-sha") {
				t.Fatalf("未核验 CommitSHA 不得成为 artifact 事实: %v", m.Refs)
			}
		}
		if strings.Contains(m.Body, "已验证") {
			t.Fatalf("review 正文不得宣称已验证未核验 SHA: %q", m.Body)
		}
	}
	if pkg := pkgFromProj(e.Projection(), env.runID, "WP-1"); pkg.Status != PkgNeedsHuman {
		t.Fatalf("打回派生失败后包应 needs-human: %+v", pkg)
	}
	if !hasStringPrefix(feedMessageIDs(msgs), "feed-system-rework-failed-WP-1-r0-") {
		t.Fatalf("打回派生失败应写 rework-failed 系统消息: %v", feedMessageIDs(msgs))
	}
}
