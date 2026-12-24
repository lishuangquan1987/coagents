package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
	"coagents/internal/verdict"
)

// TestEngineFeedQueuedStepClearsWaitReason 验证排队期间 scheduler 写入的等待原因（成员在飞等）
// 在步骤真正启动时被清除，完成/失败 feed 正文不把旧等待原因当成本步结果。
func TestEngineFeedQueuedStepClearsWaitReason(t *testing.T) {
	env := newAutoMergeEnv(t, "run-feed-queued-reason", nil)
	started := make(chan struct{})
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == "queued-reason-blocker" {
			close(started)
			<-release
			return StepResult{SessionID: "sess-blocker", Final: "blocker done", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		}
		return StepResult{SessionID: "sess-second", Final: "queued step done", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
	})
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	submit := func(cmdID, stepID string) {
		t.Helper()
		if _, err := e.Submit(Command{
			ID: cmdID, RunID: env.runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{RunID: env.runID, StepID: stepID, MemberID: "coder.c1", Prompt: "test " + stepID, Owns: []string{"src/a.txt"}}),
		}); err != nil {
			t.Fatalf("提交步骤 %s 失败: %v", stepID, err)
		}
	}
	submit("queued-reason-sub-1", "queued-reason-blocker")
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("阻塞步骤未启动")
	}
	submit("queued-reason-sub-2", "queued-reason-second")
	waitCond(t, 30*time.Second, "第二个步骤因同成员在飞而排队并写等待原因", func() bool {
		s := stepByID(e.Projection(), env.runID, "queued-reason-second")
		return s.Status == StepQueued && s.Reason != ""
	})
	oldReason := stepByID(e.Projection(), env.runID, "queued-reason-second").Reason
	if !strings.Contains(oldReason, "已有在飞步骤") {
		t.Fatalf("排队等待原因应说明成员已有在飞步骤: %q", oldReason)
	}

	close(release)
	released = true
	waitCond(t, 30*time.Second, "第二个步骤启动并完成", func() bool {
		s := stepByID(e.Projection(), env.runID, "queued-reason-second")
		return s.Status == StepDone
	})
	msgs := readFeedProduction(t, e.Store(), env.runID)
	// 非包步骤完成用 Lead 全文保存 Final 原文；等待原因绝不得被拼进正文。
	doneMsg := feedMessageByID(t, msgs, "feed-result-queued-reason-second")
	if doneMsg.Body != "queued step done" {
		t.Fatalf("排队后完成的步骤正文应保持真实 Final，不得拼旧等待原因: %q (oldReason=%q)", doneMsg.Body, oldReason)
	}
	if strings.Contains(doneMsg.Body, oldReason) || strings.Contains(doneMsg.Body, "已有在飞步骤") || strings.Contains(doneMsg.Body, "在飞") {
		t.Fatalf("完成消息泄漏旧等待原因: %q", doneMsg.Body)
	}
	if s := stepByID(e.Projection(), env.runID, "queued-reason-second"); s.Reason != "" {
		t.Fatalf("启动后步骤 Reason 应清除排队等待原因: %q", s.Reason)
	}
}

// TestEngineFeedPassCancellingQueuedReworkUsesRealStepRef 验证新 pass 到达撤销尚未启动的排队打回时，
// pkg.ActiveStepID 恢复为真实产出步骤、pass 消息 refs[0] 不指向从未启动的 queued 打回，且取消事实成行。
func TestEngineFeedPassCancellingQueuedReworkUsesRealStepRef(t *testing.T) {
	env := newAutoMergeEnv(t, "run-feed-cancel-queued-rework", nil)
	started := make(chan struct{})
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	writeRunner := autoNormalRunner()
	var reworkStarts atomic.Int32
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == "queued-rework-blocker" {
			close(started)
			<-release
			return StepResult{SessionID: "sess-blocker", Final: "blocker done", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		}
		if spec.Kind == StepKindRework {
			reworkStarts.Add(1)
		}
		return writeRunner.Run(ctx, spec, emit)
	})
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	autoSubmitPackages(t, e, env.runID, nil,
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
		t.Fatal("未找到 WP-1 初始步骤")
	}
	// 同成员 coder.c1 的第二步占住唯一在飞槽位（写域为自身已完成步骤的预留，准入门允许同成员续写）。
	if _, err := e.Submit(Command{
		ID: "queued-rework-sub-blocker", RunID: env.runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{RunID: env.runID, StepID: "queued-rework-blocker", MemberID: "coder.c1", Prompt: "阻塞成员", Owns: []string{"src/a.txt"}}),
	}); err != nil {
		t.Fatalf("提交阻塞步骤失败: %v", err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("阻塞步骤未启动")
	}
	// fail review 到达时成员在飞 → startReworkAttempt 只能把打回排进队列。
	if res, err := e.Submit(Command{
		ID: "queued-rework-fail", RunID: env.runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", CommitSHA: cand, ReviewRaw: blockerReviewJSON("B-1")}),
	}); err != nil || !res.Accepted {
		t.Fatalf("排队打回期间的 fail review 失败: res=%+v err=%v", res, err)
	}
	queuedRework := ""
	waitCond(t, 30*time.Second, "打回因同成员在飞而排队", func() bool {
		queuedRework = ""
		for _, id := range e.Projection().Runs[env.runID].StepOrder {
			if s := stepByID(e.Projection(), env.runID, id); s.WorkPackageID == "WP-1" && s.Kind == StepKindRework && s.Status == StepQueued {
				queuedRework = s.ID
			}
		}
		p := pkgFromProj(e.Projection(), env.runID, "WP-1")
		return queuedRework != "" && p.PendingRework != nil && p.PendingRework.StepID == queuedRework && p.ActiveStepID == queuedRework
	})

	// 新 pass 到达：撤销未启动的排队打回，恢复 ActiveStepID。
	if res, err := e.Submit(Command{
		ID: "queued-rework-pass", RunID: env.runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", CommitSHA: cand, ReviewRaw: passReviewJSON()}),
	}); err != nil || !res.Accepted {
		t.Fatalf("pass review 失败: res=%+v err=%v", res, err)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	if pkg.Status != PkgPassed || pkg.ActiveStepID != initialStep || pkg.PendingRework != nil {
		t.Fatalf("pass 撤销排队打回后包状态/ActiveStepID 不符: %+v (initial=%s)", pkg, initialStep)
	}
	qStep := stepByID(e.Projection(), env.runID, queuedRework)
	if qStep.Status != StepCancelled {
		t.Fatalf("未启动的排队打回应被撤销为 cancelled: %+v", qStep)
	}
	if n := reworkStarts.Load(); n != 0 {
		t.Fatalf("排队打回被撤销后不得再启动 Runner，实际 %d 次", n)
	}
	msgs := readFeedProduction(t, e.Store(), env.runID)
	passMsg := feedMessageByIDPrefix(t, msgs, "feed-review-WP-1-r0-pass-")
	feedAssertRefFirst(t, passMsg, initialStep)
	if feedHasRef(passMsg, queuedRework) {
		t.Fatalf("pass 消息 refs 不应指向从未启动的 queued 打回 %s: %v", queuedRework, passMsg.Refs)
	}
	if !feedHasRef(passMsg, "artifact:"+cand) {
		t.Fatalf("核验通过的真实候选应带 artifact ref: %v", passMsg.Refs)
	}
	cancelMsg := feedMessageByID(t, msgs, "feed-system-step-cancelled-"+queuedRework)
	if cancelMsg.Author != AuthorSystem || !strings.Contains(cancelMsg.Body, "撤销未启动的排队打回") {
		t.Fatalf("撤销排队打回应有真实原因的系统消息: %+v", cancelMsg)
	}
	if len(feedFailedRecords(t, e.Store(), env.runID)) != 0 {
		t.Fatal("本流程 feed 正常，不应有 feed.failed")
	}

	close(release)
	released = true
	waitCond(t, 30*time.Second, "阻塞步骤结束", func() bool {
		return stepByID(e.Projection(), env.runID, "queued-rework-blocker").Status == StepDone
	})
}

// TestEngineFeedNeedsHumanBranches 覆盖其它会归约 needs-human 的正常路径都补写真实原因 feed，
// 且不与已有具体消息重复。
func TestEngineFeedNeedsHumanBranches(t *testing.T) {
	t.Run("non_gated_sharded_step", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-sharded-step", nil)
		writeRunner := autoNormalRunner()
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if spec.ID == "review-step-sharded" {
				return StepResult{SessionID: "sess-rev", ReviewRaw: passReviewJSON(), Final: string(passReviewJSON()), ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
			}
			return writeRunner.Run(ctx, spec, emit)
		})
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		if _, err := e.Submit(Command{
			ID: "sharded-step-review-submit", RunID: env.runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{
				RunID: env.runID, StepID: "review-step-sharded", MemberID: "reviewer.main", WorkPackageID: "WP-1",
				Kind: StepKindReview, Prompt: "直接给分片包下普通 review 结论",
				ActionPlan: agent.ActionPlan{ID: "ap-sharded-step", MemberID: "reviewer.main", WriteKeys: agent.DomainSet{Complete: true}},
			}),
		}); err != nil {
			t.Fatalf("提交 review 步骤失败: %v", err)
		}
		waitCond(t, 30*time.Second, "分片包的非 gated review 步骤完成并归约 needs-human", func() bool {
			s := stepByID(e.Projection(), env.runID, "review-step-sharded")
			p := pkgFromProj(e.Projection(), env.runID, "WP-1")
			return s.Status == StepDone && p.Status == PkgNeedsHuman
		})
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if !strings.Contains(pkg.Reason, "审阅分片闸门") {
			t.Fatalf("分片包普通 review 应停在 needs-human 并说明分片闸门: %q", pkg.Reason)
		}
		msgs := readFeedProduction(t, e.Store(), env.runID)
		gateFacts := make([]Message, 0)
		for _, m := range msgs {
			if m.Author == AuthorSystem && strings.Contains(m.Body, pkg.Reason) {
				gateFacts = append(gateFacts, m)
			}
		}
		if len(gateFacts) != 1 {
			t.Fatalf("分片包 needs-human 应恰有一条含真实原因的 system 消息（不重复），实际 %d: %v", len(gateFacts), feedMessageIDs(msgs))
		}
		m := gateFacts[0]
		if !strings.Contains(m.ID, "review-shards-required-WP-1-r0-") || !strings.Contains(m.Body, "工作包 WP-1 需人工处理") {
			t.Fatalf("非 gated 分片包 needs-human 消息错误: %+v", m)
		}
		if len(feedFailedRecords(t, e.Store(), env.runID)) != 0 {
			t.Fatal("本流程 feed 正常，不应有 feed.failed")
		}
	})

	t.Run("schema_repair_used_again", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-schema-repair", nil)
		writeRunner := autoNormalRunner()
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if spec.Kind == StepKindRepair {
				return StepResult{SessionID: "sess-repair", Final: "not valid json", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
			}
			return writeRunner.Run(ctx, spec, emit)
		})
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		autoSubmitPackages(t, e, env.runID, nil,
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		invalid := json.RawMessage(`{"verdict":"maybe"}`)
		res1, err := e.Submit(Command{
			ID: "schema-repair-cmd-1", RunID: env.runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", CommitSHA: cand, ReviewRaw: invalid}),
		})
		if err != nil || !res1.Accepted || res1.StepID == "" {
			t.Fatalf("首次非法 review 应触发一次协议纠错步骤: res=%+v err=%v", res1, err)
		}
		repairStep := res1.StepID
		waitCond(t, 30*time.Second, "协议纠错步骤重发仍非法后交人", func() bool {
			return stepByID(e.Projection(), env.runID, repairStep).Status == StepDone &&
				pkgFromProj(e.Projection(), env.runID, "WP-1").Status == PkgNeedsHuman
		})
		msgs := readFeedProduction(t, e.Store(), env.runID)
		repairFailMsg := feedMessageByID(t, msgs, "feed-system-step-needs-human-"+repairStep)
		if !strings.Contains(repairFailMsg.Body, "审阅协议纠错步骤 "+repairStep) || !strings.Contains(repairFailMsg.Body, "重发后仍无有效 review.json") {
			t.Fatalf("协议纠错步骤失败应有具体 needs-human 消息: %q", repairFailMsg.Body)
		}

		// 再次提交非法 review：SchemaRepairUsed 分支，不得再派纠错步骤，写真实原因 system 消息。
		res2, err := e.Submit(Command{
			ID: "schema-repair-cmd-2", RunID: env.runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", CommitSHA: cand, ReviewRaw: invalid}),
		})
		if err != nil || !res2.Accepted || res2.Status != PkgNeedsHuman {
			t.Fatalf("SchemaRepairUsed 再失败应 Accepted=true 且 needs-human: res=%+v err=%v", res2, err)
		}
		if !strings.Contains(res2.Reason, "schema 校验再次失败") {
			t.Fatalf("SchemaRepairUsed 原因应说明再次失败: %q", res2.Reason)
		}
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if pkg.Reason != res2.Reason || pkg.Status != PkgNeedsHuman {
			t.Fatalf("包状态/原因应与命令结果一致: %+v res=%q", pkg, res2.Reason)
		}
		msgs = readFeedProduction(t, e.Store(), env.runID)
		repairFacts := feedMessagesWithPrefix(msgs, "feed-system-needs-human-review-schema-repair-WP-1-r0-")
		if len(repairFacts) != 1 {
			t.Fatalf("SchemaRepairUsed 再失败应恰有一条 system 原因消息: %v", feedMessageIDs(msgs))
		}
		m := repairFacts[0]
		if m.Author != AuthorSystem || !strings.Contains(m.Body, res2.Reason) || !strings.Contains(m.Body, "工作包 WP-1 需人工处理") {
			t.Fatalf("SchemaRepairUsed 原因消息内容不符: %+v", m)
		}
		feedAssertRefFirst(t, m, repairStep)
		if !feedHasRef(m, "detail:"+env.runID) {
			t.Fatalf("SchemaRepairUsed 原因消息缺 detail ref: %v", m.Refs)
		}
		dup := 0
		for _, mm := range msgs {
			if mm.Author == AuthorSystem && strings.Contains(mm.Body, "schema 校验再次失败") {
				dup++
			}
		}
		if dup != 1 {
			t.Fatalf("SchemaRepairUsed 原因消息重复 %d 次: %v", dup, feedMessageIDs(msgs))
		}
		if n := len(writeRunner.snapshotCalls()); n != 1 {
			t.Fatalf("除初始写者外不应再启动 runner（修复步骤由自定义 Runner 完成），实际 %d 次", n)
		}
	})

	t.Run("repair_launch_failure", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-repair-launch", nil)
		writeRunner := autoNormalRunner()
		e, _, st := autoStartEngineOn(t, env, "", "manual", "work=manual,main=manual", env.repo, "", writeRunner)
		t.Cleanup(func() {
			_ = e.Close()
			_ = st.Close()
		})
		autoSubmitPackages(t, e, env.runID, nil,
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		hookMsg := "injected repair seal failure"
		st.SetHooks(store.Hooks{BeforeRename: func(path string) error {
			if strings.Contains(filepath.ToSlash(path), "/prompts/") {
				return errors.New(hookMsg)
			}
			return nil
		}})
		res, err := e.Submit(Command{
			ID: "repair-launch-fail-cmd-1", RunID: env.runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", CommitSHA: cand, ReviewRaw: json.RawMessage(`{"verdict":"maybe"}`)}),
		})
		st.SetHooks(store.Hooks{})
		if err != nil || !res.Accepted || res.Status != PkgNeedsHuman {
			t.Fatalf("协议纠错无法启动应 Accepted=true 且 needs-human: res=%+v err=%v", res, err)
		}
		if !strings.Contains(res.Reason, "协议纠错重发未能启动") || !strings.Contains(res.Reason, hookMsg) {
			t.Fatalf("启动失败原因应保留真实 seal 失败信息: %q", res.Reason)
		}
		repairStep := res.StepID
		if repairStep == "" || !strings.HasPrefix(repairStep, "repair-review-WP-1-") {
			t.Fatalf("结果应指向未能启动的 repair 步骤: %q", repairStep)
		}
		if s := stepByID(e.Projection(), env.runID, repairStep); s.Status != StepNeedsHuman || !strings.Contains(s.Err, hookMsg) {
			t.Fatalf("repair 步骤应如实标记 needs-human 并保留失败原因: %+v", s)
		}
		if n := len(writeRunner.snapshotCalls()); n != 1 {
			t.Fatalf("seal 失败的 repair 不得启动 Runner（只有初始写者 1 次），实际 %d 次", n)
		}
		msgs := readFeedProduction(t, e.Store(), env.runID)
		hookFacts := make([]Message, 0)
		for _, m := range msgs {
			if m.Author == AuthorSystem && strings.Contains(m.Body, hookMsg) {
				hookFacts = append(hookFacts, m)
			}
		}
		if len(hookFacts) != 1 {
			t.Fatalf("repair 启动失败应恰有一条含真实原因 system 消息（不得与兜底 needs-human 重复），实际 %d: %v", len(hookFacts), feedMessageIDs(msgs))
		}
		hm := hookFacts[0]
		if hm.ID != "feed-system-step-needs-human-"+repairStep || !strings.Contains(hm.Body, "未能启动") || !strings.Contains(hm.Body, "类型 repair") {
			t.Fatalf("repair 启动失败消息应为具体步骤 needs-human 事实: %+v", hm)
		}
		feedAssertRefFirst(t, hm, repairStep)
		for _, m := range msgs {
			if strings.HasPrefix(m.ID, "feed-system-needs-human-repair-launch-failed-") {
				t.Fatalf("已有具体步骤失败消息时不应追加同义 repair-launch-failed 兜底消息: %s", m.ID)
			}
		}
		if len(feedFailedRecords(t, e.Store(), env.runID)) != 0 {
			t.Fatal("本流程 feed 正常，不应有 feed.failed")
		}
	})

	t.Run("session_binding_persist_failure", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-feed-bind-fail", nil)
		writeRunner := autoNormalRunner()
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if spec.ID == "bind-fail-s1" {
				return StepResult{SessionID: "new-sess-bind", Final: "ok", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
			}
			return writeRunner.Run(ctx, spec, emit)
		})
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		root := e.Store().Root()
		sessDir := filepath.Join(root, "sessions")
		bakDir := sessDir + ".bak"
		if err := os.Rename(sessDir, bakDir); err != nil {
			t.Fatalf("移开 sessions 目录失败: %v", err)
		}
		if err := os.WriteFile(sessDir, []byte("not a directory"), 0o600); err != nil {
			_ = os.Rename(bakDir, sessDir)
			t.Fatalf("以普通文件占用 sessions 路径失败: %v", err)
		}
		restored := false
		defer func() {
			if !restored {
				_ = os.Remove(sessDir)
				_ = os.Rename(bakDir, sessDir)
			}
		}()
		if _, err := e.Submit(Command{
			ID: "bind-fail-submit", RunID: env.runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{RunID: env.runID, StepID: "bind-fail-s1", MemberID: "coder.c1", Prompt: "新会话绑定持久化失败", Owns: []string{"src/bind.txt"}}),
		}); err != nil {
			t.Fatalf("提交步骤失败: %v", err)
		}
		waitCond(t, 30*time.Second, "新会话绑定持久化失败后步骤 needs-human", func() bool {
			return stepByID(e.Projection(), env.runID, "bind-fail-s1").Status == StepNeedsHuman
		})
		// 恢复 sessions 路径再做读取与后续断言。
		if err := os.Remove(sessDir); err != nil {
			t.Fatalf("移除占位文件失败: %v", err)
		}
		if err := os.Rename(bakDir, sessDir); err != nil {
			t.Fatalf("恢复 sessions 目录失败: %v", err)
		}
		restored = true
		step := stepByID(e.Projection(), env.runID, "bind-fail-s1")
		if !strings.Contains(step.Err, "持久化新后端会话绑定失败") {
			t.Fatalf("步骤错误应说明绑定持久化失败: %+v", step)
		}
		if !e.Projection().Runs[env.runID].NeedsHuman {
			t.Fatal("会话绑定持久化失败后 run 必须 needs-human")
		}
		msgs := readFeedProduction(t, e.Store(), env.runID)
		msg := feedMessageByID(t, msgs, "feed-system-step-needs-human-bind-fail-s1")
		if msg.Author != AuthorSystem {
			t.Fatalf("绑定失败 needs-human 消息必须 system 作者: %+v", msg)
		}
		for _, want := range []string{"持久化新后端会话绑定失败", "步骤 bind-fail-s1", "类型 initial"} {
			if !strings.Contains(msg.Body, want) {
				t.Fatalf("绑定失败消息正文缺 %q: %q", want, msg.Body)
			}
		}
		feedAssertRefFirst(t, msg, "bind-fail-s1")
		if !feedHasRef(msg, "detail:"+env.runID) {
			t.Fatalf("绑定失败消息缺 detail ref: %v", msg.Refs)
		}
		if len(feedFailedRecords(t, e.Store(), env.runID)) != 0 {
			t.Fatal("本流程 feed 正常，不应有 feed.failed")
		}
	})

	t.Run("multi_reviewer_aggregate", func(t *testing.T) {
		st := openFeedTestStore(t)
		e := &Engine{st: st, feed: NewFeed(st)}
		runID := "run-feed-review-aggregate"
		run := &RunState{ID: runID, Steps: map[string]*Step{}, StepOrder: []string{"w1"}}
		run.Steps["w1"] = &Step{StepSpec: StepSpec{ID: "w1", WorkPackageID: "WP-1"}, Status: StepDone}
		pkg := &PackageState{ID: "WP-1", Assignee: "coder.c1", ActiveStepID: "w1"}
		res, verr := verdict.ValidateReview(passReviewJSON())
		if verr != nil {
			t.Fatalf("ValidateReview: %v", verr)
		}
		aggregate := []agent.MemberID{"reviewer.r2", "reviewer.r1"}
		if err := e.feedReviewResult(run, pkg, "reviewer.r1", res, "cand-verified-1", aggregate); err != nil {
			t.Fatalf("feedReviewResult aggregate: %v", err)
		}
		// 同事实重放（成员顺序不同）幂等，不增行。
		if err := e.feedReviewResult(run, pkg, "reviewer.r1", res, "cand-verified-1", []agent.MemberID{"reviewer.r1", "reviewer.r2"}); err != nil {
			t.Fatalf("feedReviewResult aggregate replay: %v", err)
		}
		msgs := readFeedProduction(t, st, runID)
		if len(msgs) != 1 {
			t.Fatalf("同一聚合事实重放不应增行: %v", feedMessageIDs(msgs))
		}
		aggMsg := msgs[0]
		if aggMsg.Author != AuthorSystem || aggMsg.Kind != KindSystem {
			t.Fatalf("多人聚合审阅结论必须 system 消息，不冒充单个成员: %+v", aggMsg)
		}
		for _, want := range []string{"2 位审阅者聚合", "reviewer.r1", "reviewer.r2", "0 blocker", "0 major", "0 minor"} {
			if !strings.Contains(aggMsg.Body, want) {
				t.Fatalf("多人聚合正文缺 %q: %q", want, aggMsg.Body)
			}
		}
		if !strings.HasPrefix(aggMsg.ID, "feed-review-WP-1-r0-pass-") {
			t.Fatalf("聚合审阅结论 ID 前缀错误: %s", aggMsg.ID)
		}
		feedAssertRefFirst(t, aggMsg, "w1")
		if !feedHasRef(aggMsg, "artifact:cand-verified-1") || !feedHasRef(aggMsg, "detail:"+runID) {
			t.Fatalf("聚合审阅结论 refs 缺 artifact/detail: %v", aggMsg.Refs)
		}

		// 单人结论仍为成员署名消息，且 ID 与聚合消息不同（判别事实包含审阅者集合）。
		if err := e.feedReviewResult(run, pkg, "reviewer.r1", res, "cand-verified-1", nil); err != nil {
			t.Fatalf("feedReviewResult single: %v", err)
		}
		msgs = readFeedProduction(t, st, runID)
		if len(msgs) != 2 {
			t.Fatalf("单人审阅结论应成新消息: %v", feedMessageIDs(msgs))
		}
		single := msgs[1]
		if single.ID == aggMsg.ID {
			t.Fatalf("多人聚合与单人成员结论不得共用 ID: %s", single.ID)
		}
		if single.Author != "reviewer.r1" || single.Kind != KindReviewFact {
			t.Fatalf("单人审阅结论应保持成员署名: %+v", single)
		}
		feedAssertRefFirst(t, single, "w1")
		if !feedHasRef(single, "artifact:cand-verified-1") {
			t.Fatalf("单人审阅结论应保留核验 artifact: %v", single.Refs)
		}
	})
}
