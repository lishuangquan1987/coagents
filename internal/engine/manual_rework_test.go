package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
)

func p4dRetryClaimFixture() (*RunState, *SessionState, *PackageState) {
	st := &RunState{ID: "run-p4d-claim", MaxRounds: 3}
	sess := &SessionState{
		ID: "sess-p4d-claim",
		Bindings: map[string]MemberBinding{
			"coder.c1": {MemberID: "coder.c1", Locked: false},
		},
		Roles: map[string]agent.FrozenRole{
			"coder.c1": {Member: "coder.c1"},
		},
	}
	pkg := &PackageState{
		ID: "WP-1", Assignee: "coder.c1", Status: PkgPending,
		RetryableRework: true,
	}
	st.Packages = map[string]*PackageState{"WP-1": pkg}
	return st, sess, pkg
}

// TestRetryReworkClaimReasons 固化 P4d retry 的共享判据与禁用原因优先级：
// run 级 Finished/NeedsHuman → 已发布/结束 → 排队/进行中的打回 → 没有未消耗打回 → 精确包状态/ReviewPassed →
// 成员绑定/锁 → 额度；PendingDigest/PendingCandidateSHA/PendingManualOnly 不参与判定（ManualOnly pending 后到
// blocker 的合法恢复路径可 retry）；并确认与 startReworkAttempt 的额度条件一致
// （ReworkRounds >= MaxRounds，含 MaxRounds<=0 也不会 enabled 后必被拒）。
func TestRetryReworkClaimReasons(t *testing.T) {
	notRetryableReason := "当前没有未消耗的可重试打回（仅当打回未发生代码写入且未消耗额度时可重试）"
	lockReason := "取消后未证实工具/副作用已停止"
	cases := []struct {
		name              string
		mutate            func(st *RunState, sess *SessionState, pkg *PackageState) *PackageState
		wantEnabled       bool
		wantExactReason   string
		wantReasonContain string
		wantReasonNot     string
	}{
		{
			name:        "enabled",
			wantEnabled: true,
		},
		{
			name: "enabled-at-last-round-below-quota",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.ReworkRounds = 2
				return pkg
			},
			wantEnabled: true,
		},
		{
			name: "nil-package",
			mutate: func(*RunState, *SessionState, *PackageState) *PackageState {
				return nil
			},
			wantReasonContain: "工作包状态缺失",
		},
		{
			name: "finished-run",
			mutate: func(st *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				st.Finished = true
				return pkg
			},
			wantReasonContain: "run 已结束（finished）",
			wantReasonNot:     notRetryableReason,
		},
		{
			name: "finished-priority-over-retryable-lock-quota",
			mutate: func(st *RunState, sess *SessionState, pkg *PackageState) *PackageState {
				st.Finished = true
				pkg.RetryableRework = false
				pkg.ReworkRounds = 3
				mb := sess.Bindings["coder.c1"]
				mb.Locked = true
				mb.LockedStepID = "step-lock-owner"
				mb.LockReason = lockReason
				sess.Bindings["coder.c1"] = mb
				return pkg
			},
			wantReasonContain: "run 已结束（finished）",
			wantReasonNot:     "已用满",
		},
		{
			name: "needs-human-run",
			mutate: func(st *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				st.NeedsHuman = true
				st.Reason = "人工核对写入失败"
				return pkg
			},
			wantReasonContain: "needs-human",
			wantReasonNot:     "打回步骤",
		},
		{
			name: "needs-human-run-reason-embedded",
			mutate: func(st *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				st.NeedsHuman = true
				st.Reason = "人工核对写入失败"
				return pkg
			},
			wantReasonContain: "人工核对写入失败",
		},
		{
			name: "needs-human-run-empty-reason",
			mutate: func(st *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				st.NeedsHuman = true
				st.Reason = ""
				return pkg
			},
			wantReasonContain: "未记录原因",
		},
		{
			name: "needs-human-priority-over-pending-rework",
			mutate: func(st *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				st.NeedsHuman = true
				st.Reason = "需要人工核对"
				pkg.PendingRework = &RoundAttempt{StepID: "rework-needs-human"}
				return pkg
			},
			wantReasonContain: "needs-human",
			wantReasonNot:     "打回步骤 rework-needs-human",
		},
		{
			name: "published-priority-over-pending",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.Status = PkgPublished
				pkg.PendingRework = &RoundAttempt{StepID: "rework-published"}
				return pkg
			},
			wantReasonContain: "已发布",
			wantReasonNot:     "打回步骤 rework-published",
		},
		{
			name: "done",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.Status = PkgDone
				return pkg
			},
			wantReasonContain: "已结束",
		},
		{
			name: "pending-rework",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.PendingRework = &RoundAttempt{StepID: "rework-WP-1-r1-queued"}
				return pkg
			},
			wantExactReason: "打回步骤 rework-WP-1-r1-queued 正在排队/进行中，等待当前打回结算后再重试",
		},
		{
			name: "pending-rework-priority-over-not-retryable",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.RetryableRework = false
				pkg.PendingRework = &RoundAttempt{StepID: "rework-WP-1-r1-running"}
				return pkg
			},
			wantReasonContain: "打回步骤 rework-WP-1-r1-running 正在排队/进行中",
		},
		{
			name: "not-retryable",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.RetryableRework = false
				return pkg
			},
			wantExactReason: notRetryableReason,
		},
		{
			name: "status-passed",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.Status = PkgPassed
				return pkg
			},
			wantReasonContain: "passed",
		},
		{
			name: "status-awaiting-acceptance",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.Status = PkgAwaitingAcceptance
				return pkg
			},
			wantReasonContain: "awaiting-acceptance",
		},
		{
			name: "status-needs-human",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.Status = PkgNeedsHuman
				return pkg
			},
			wantReasonContain: "needs-human",
		},
		{
			name: "status-reviewing",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.Status = PkgReviewing
				return pkg
			},
			wantReasonContain: "reviewing",
		},
		{
			name: "status-awaiting-review",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.Status = PkgAwaitingReview
				return pkg
			},
			wantReasonContain: "awaiting-review",
		},
		{
			name: "review-passed-on-pending-retryable",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.ReviewPassed = true
				return pkg
			},
			wantReasonContain: "ReviewPassed=true",
		},
		{
			name: "pending-digest-registered-still-enabled",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.PendingDigest = "sha256:pending-digest"
				return pkg
			},
			wantEnabled: true,
		},
		{
			name: "pending-candidate-registered-still-enabled",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.PendingCandidateSHA = "cand-pending"
				return pkg
			},
			wantEnabled: true,
		},
		{
			name: "pending-manual-only-registered-still-enabled",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.PendingManualOnly = true
				return pkg
			},
			wantEnabled: true,
		},
		{
			name: "manual-only-pending-fields-all-set-still-enabled",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.PendingDigest = "sha256:pending-digest"
				pkg.PendingCandidateSHA = "cand-pending"
				pkg.PendingManualOnly = true
				return pkg
			},
			wantEnabled: true,
		},
		{
			name: "member-binding-missing",
			mutate: func(_ *RunState, sess *SessionState, pkg *PackageState) *PackageState {
				delete(sess.Bindings, "coder.c1")
				return pkg
			},
			wantReasonContain: "无法解析打回成员 coder.c1",
		},
		{
			name: "member-locked",
			mutate: func(_ *RunState, sess *SessionState, pkg *PackageState) *PackageState {
				mb := sess.Bindings["coder.c1"]
				mb.Locked = true
				mb.LockedStepID = "step-lock-owner"
				mb.LockReason = lockReason
				sess.Bindings["coder.c1"] = mb
				return pkg
			},
			wantReasonContain: lockReason,
			wantReasonNot:     notRetryableReason,
		},
		{
			name: "member-locked-empty-lock-reason",
			mutate: func(_ *RunState, sess *SessionState, pkg *PackageState) *PackageState {
				mb := sess.Bindings["coder.c1"]
				mb.Locked = true
				mb.LockedStepID = "step-lock-owner"
				mb.LockReason = ""
				sess.Bindings["coder.c1"] = mb
				return pkg
			},
			wantReasonContain: "成员存在未证实停止锁",
		},
		{
			name: "quota-exhausted",
			mutate: func(_ *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				pkg.ReworkRounds = 3
				return pkg
			},
			wantReasonContain: "已用满 3 次自动打回额度",
		},
		{
			name: "quota-zero-maxrounds-matches-handler",
			mutate: func(st *RunState, _ *SessionState, pkg *PackageState) *PackageState {
				st.MaxRounds = 0
				pkg.ReworkRounds = 0
				return pkg
			},
			wantReasonContain: "已用满 0 次自动打回额度",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, sess, pkg := p4dRetryClaimFixture()
			if tc.mutate != nil {
				pkg = tc.mutate(st, sess, pkg)
			}
			enabled, why := retryReworkClaim(st, sess, pkg)
			if enabled != tc.wantEnabled {
				t.Fatalf("retryReworkClaim enabled=%v want=%v reason=%q", enabled, tc.wantEnabled, why)
			}
			if tc.wantEnabled {
				if why != "" {
					t.Fatalf("enabled 时不得带 Reason: %q", why)
				}
				return
			}
			if strings.TrimSpace(why) == "" {
				t.Fatal("disabled 时必须给出真实 Reason")
			}
			if tc.wantExactReason != "" && why != tc.wantExactReason {
				t.Fatalf("Reason=%q want=%q", why, tc.wantExactReason)
			}
			if tc.wantReasonContain != "" && !strings.Contains(why, tc.wantReasonContain) {
				t.Fatalf("Reason=%q 应包含 %q", why, tc.wantReasonContain)
			}
			if tc.wantReasonNot != "" && strings.Contains(why, tc.wantReasonNot) {
				t.Fatalf("Reason=%q 不应包含 %q（优先级错误）", why, tc.wantReasonNot)
			}
		})
	}

	// st==nil 也不得 panic；返回 disabled 真实原因。
	_, sess, pkg := p4dRetryClaimFixture()
	if enabled, why := retryReworkClaim(nil, sess, pkg); enabled || strings.TrimSpace(why) == "" {
		t.Fatalf("nil RunState 必须 disabled + Reason: enabled=%v reason=%q", enabled, why)
	}
	// sess==nil / 成员绑定缺失同样不允许 enabled，也不得 panic。
	st, _, pkg := p4dRetryClaimFixture()
	if enabled, why := retryReworkClaim(st, nil, pkg); enabled || !strings.Contains(why, "无法解析打回成员 coder.c1") {
		t.Fatalf("nil SessionState 必须 disabled + 成员绑定原因: enabled=%v reason=%q", enabled, why)
	}
}

// TestRetryReworkCardEnabledOnlyWhenRetryable 用真实 store/git/脚本 Runner 走完整链路：
//   - 真实 review blocker（legacy 单审）自动派发 rework#1，脚本 Runner 返回 WriteNone → RetryableRework=true 且
//     PendingRework==nil → review 卡唯一 retry 动作 enabled、非危险，审阅结论仍为 durable fail、Gate 未知、无分片假进度；
//   - 经 Engine.Submit(CmdRetryRework) 且 payload 使用客户端小写键 {"runId","packageId"}（无 json tag 也可解）成功派新 rework
//     步骤 → PendingRework 出现，retry disabled 且 Reason 含真实新步骤 ID；
//   - 清除审阅证据后，仅靠 PendingRework/RetryableRework 仍发 review 卡（retry 宿主），verdict=unknown、Gate.Known=false、
//     无 Shards、不伪造 pass/收齐；释放后 retry 重新 enabled；
//   - 额度用满（ReworkRounds==MaxRounds）disabled + 真实原因；额度恢复后 enabled；
//   - 真实取消未证实停止锁成员后 disabled + 真实 LockReason（不改既有 direct API 失败语义）；
//   - published 后 disabled + 真实原因。
func TestRetryReworkCardEnabledOnlyWhenRetryable(t *testing.T) {
	env := newAutoMergeEnv(t, "run-p4d-retry-card", nil)
	runID := env.runID
	const pkgID = "WP-1"

	var reworkCalls atomic.Int32
	releaseRetry := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseRetry) }) }
	writeRunner := autoNormalRunner()
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		switch {
		case spec.ID == "p4d-lock-c1":
			<-ctx.Done()
			return StepResult{SessionID: "sess-p4d-lock", Err: ctx.Err(), ExitCode: 1, Delivered: true, WriteState: WriteUnknown}, nil
		case spec.Kind == StepKindRework:
			if reworkCalls.Add(1) == 1 {
				// 第一轮自动打回：明确未发生代码写入 → 不消耗额度，进入可重试状态。
				return StepResult{SessionID: "sess-p4d-rework-1", Final: "未写代码", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
			}
			// retry 派出的新打回：阻塞到测试确认 PendingRework 期间卡片 disabled 后再释放，仍返回 WriteNone。
			select {
			case <-ctx.Done():
				return StepResult{SessionID: "sess-p4d-rework-2", Err: ctx.Err(), ExitCode: 1, Delivered: true, WriteState: WriteUnknown}, nil
			case <-releaseRetry:
			}
			return StepResult{SessionID: "sess-p4d-rework-2", Final: "重试仍未写代码", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		default:
			return writeRunner.Run(ctx, spec, emit)
		}
	})
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	t.Cleanup(release) // 先于 Engine.Close 释放阻塞中的 Runner，避免清理阶段悬挂。

	// 测试专用状态注入：只在已由真实链路建立的 retryable 状态上模拟额度用满/取消锁后发布等边界。
	e.RegisterCommandHandler("test.p4d-mutate-pkg", func(e *Engine, cmd Command) (CommandResult, error) {
		st := e.runs[runID]
		pkg := st.Packages[pkgID]
		if pkg == nil {
			return CommandResult{Accepted: false, Reason: "test hook: package missing"}, errors.New("test hook: package missing")
		}
		var op string
		if err := json.Unmarshal(cmd.Payload, &op); err != nil {
			return CommandResult{Accepted: false, Reason: "test hook: invalid payload"}, err
		}
		switch op {
		case "clear-review-evidence":
			pkg.LastIssues = nil
			pkg.ReviewCandidateSHA = ""
			pkg.ReviewPassed = false
			pkg.ApprovedSHA = ""
		case "set-rounds-max":
			pkg.ReworkRounds = st.MaxRounds
		case "reset-rounds":
			pkg.ReworkRounds = 0
		case "set-published":
			pkg.Status = PkgPublished
		default:
			return CommandResult{Accepted: false, Reason: "test hook: unknown mutation"}, errors.New("test hook: unknown mutation")
		}
		return CommandResult{Accepted: true, RunID: runID, SessionID: st.SessionID, StepID: pkg.ActiveStepID, Status: pkg.Status, Reason: pkg.Reason}, nil
	})
	mutate := func(id, mutation string) {
		t.Helper()
		res, err := e.Submit(Command{ID: id, RunID: runID, Kind: "test.p4d-mutate-pkg", Payload: mustJSON(mutation)})
		if err != nil || !res.Accepted {
			t.Fatalf("test hook %q 失败: res=%+v err=%v", mutation, res, err)
		}
	}
	reviewCard := func(stage string) Card {
		t.Helper()
		p := e.Projection()
		c, ok := cardByKind(p.Cards, CardKindReview)
		if !ok || c.Review == nil {
			t.Fatalf("%s: 应发 review 卡（retry 宿主），实际=%v", stage, cardIDs(p.Cards))
		}
		return c
	}
	assertRetryEnabled := func(stage string) Card {
		t.Helper()
		c := reviewCard(stage)
		if len(c.Actions) != 1 {
			t.Fatalf("%s: review 卡必须恰好声明一个 retry 动作: %+v", stage, c.Actions)
		}
		a := c.Actions[0]
		if a.Action != CardActionRetry || a.Label != "重试打回" || a.CommandKind != CmdRetryRework ||
			a.Dangerous || !a.Enabled || a.Reason != "" {
			t.Fatalf("%s: retry 动作应唯一 enabled/非危险/无 Reason: %+v", stage, c.Actions)
		}
		assertCardsClaimsP4b(t, e.Projection().Cards)
		return c
	}
	assertRetryDisabled := func(stage, reasonSubstr string) Card {
		t.Helper()
		c := reviewCard(stage)
		if len(c.Actions) != 1 {
			t.Fatalf("%s: review 卡必须恰好声明一个 retry 动作: %+v", stage, c.Actions)
		}
		a := c.Actions[0]
		if a.Action != CardActionRetry || a.Label != "重试打回" || a.CommandKind != CmdRetryRework ||
			a.Dangerous || a.Enabled || !strings.Contains(a.Reason, reasonSubstr) {
			t.Fatalf("%s: retry 动作应 unique disabled 且 Reason 含 %q: %+v", stage, reasonSubstr, c.Actions)
		}
		assertCardsClaimsP4b(t, e.Projection().Cards)
		return c
	}

	autoSubmitPackages(t, e, runID, nil,
		agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, pkgID, PkgAwaitingReview)

	// 真实 blocker review → 自动 rework#1 → Runner WriteNone → 未消耗额度、可显式重试。
	failRes, err := e.Submit(Command{
		ID: "p4d-review-fail-1", RunID: runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: "reviewer.main", ReviewRaw: blockerReviewJSON("B-1")}),
	})
	if err != nil || !failRes.Accepted {
		t.Fatalf("真实 blocker fail 失败: res=%+v err=%v", failRes, err)
	}
	waitCond(t, 30*time.Second, "rework#1 WriteNone 后进入可重试（ReworkRounds=0）", func() bool {
		p := pkgFromProj(e.Projection(), runID, pkgID)
		return p.RetryableRework && p.PendingRework == nil && p.ReworkRounds == 0
	})
	oldRework := ""
	for _, id := range e.Projection().Runs[runID].StepOrder {
		if s := stepByID(e.Projection(), runID, id); s.WorkPackageID == pkgID && s.Kind == StepKindRework {
			oldRework = s.ID
		}
	}
	if oldRework == "" {
		t.Fatal("第一轮自动打回未生成步骤")
	}

	// (a) RetryableRework=true 且 PendingRework==nil：review 卡 retry enabled；审阅字段仍只读、保守（Gate 未知、无 shards）。
	c := assertRetryEnabled("WriteNone 后")
	if c.Review.Verdict != "fail" || c.Review.ReviewPassed || c.Review.Gate.Known ||
		len(c.Review.Gate.Shards) != 0 || len(c.Review.Gate.MissingShards) != 0 {
		t.Fatalf("WriteNone 后审阅卡应保留 durable fail 结论且 Gate 未知/无分片假进度: %+v", c.Review)
	}
	if len(c.Review.Issues) != 1 || c.Review.Issues[0].ID != "B-1" {
		t.Fatalf("durable LastIssues 应作为历史证据保留: %+v", c.Review.Issues)
	}
	beforeClickPkg := pkgFromProj(e.Projection(), runID, pkgID)
	if beforeClickPkg.Status != PkgPending {
		t.Fatalf("未写入打回结算后应为 pending: %+v", beforeClickPkg)
	}

	// 点击语义：与 P4d-1 客户端一致，payload 只带 runId/packageId（Go JSON 大小写不敏感匹配无 tag 的 payload 字段）。
	retryRes, err := e.Submit(Command{
		ID: "p4d-retry-click-1", RunID: runID, Kind: CmdRetryRework,
		Payload: mustJSON(map[string]any{"runId": runID, "packageId": pkgID}),
	})
	if err != nil || !retryRes.Accepted || retryRes.Status != "rework-dispatched" || retryRes.RunID != runID ||
		retryRes.StepID == "" || retryRes.StepID == oldRework {
		t.Fatalf("review 卡 retry 经 rework.retry 应成功派新打回步骤: res=%+v old=%s err=%v", retryRes, oldRework, err)
	}
	retryStep := retryRes.StepID
	waitCond(t, 30*time.Second, "retry 派出的新 rework 进行中且 PendingRework 指向新步骤", func() bool {
		p := pkgFromProj(e.Projection(), runID, pkgID)
		// startReworkAttempt 先置 reworking；launchStep 启动后会把包状态写为 running；排队时仍是 reworking。
		return p.PendingRework != nil && p.PendingRework.StepID == retryStep && !p.RetryableRework &&
			(p.Status == PkgReworking || p.Status == PkgRunning)
	})

	// PendingRework 在飞：唯一 retry disabled，Reason 含真实新步骤 ID（旧重试不能并发重入）。
	assertRetryDisabled("PendingRework 在飞", "打回步骤 "+retryStep+" 正在排队/进行中，等待当前打回结算后再重试")

	// 无审阅证据但 PendingRework!=nil：仍必须发 review 卡作为 retry 宿主，字段保守 unknown/Gate 未知/无 shards、不伪造 pass。
	mutate("p4d-hook-clear-pending", "clear-review-evidence")
	pendingCleared := pkgFromProj(e.Projection(), runID, pkgID)
	if pendingCleared.PendingRework == nil || pendingCleared.LastIssues != nil || pendingCleared.ReviewCandidateSHA != "" ||
		pendingCleared.ReviewPassed || pendingCleared.ApprovedSHA != "" {
		t.Fatalf("清除证据后的前置应为 PendingRework!=nil 且无审阅证据: %+v", pendingCleared)
	}
	c = assertRetryDisabled("PendingRework 在飞且无审阅证据", "打回步骤 "+retryStep+" 正在排队/进行中")
	if c.Review.Verdict != "unknown" || c.Status != "unknown" || c.Review.ReviewPassed || c.Review.Gate.Known ||
		len(c.Review.Gate.Shards) != 0 || len(c.Review.Issues) != 0 {
		t.Fatalf("仅 PendingRework 宿主时审阅字段必须保守 unknown/Gate 未知/无 shards: review=%+v", c.Review)
	}
	if strings.Contains(c.Summary, "审查通过") || strings.Contains(c.Summary, "已收齐") || strings.Contains(c.Review.Summary, "已收齐") {
		t.Fatalf("无审阅证据时 Summary 不得伪造通过/收齐: %q", c.Review.Summary)
	}
	assertNoGateFakeCompleteText(t, e.Projection().Cards)

	// 释放 retry 的 rework → WriteNone 再次结算：RetryableRework=true、PendingRework==nil、ReworkRounds 仍为 0；
	// 即使仍无任何审阅证据，review 卡也必须继续存在（RetryableRework 是 retry 宿主），且 retry 重新 enabled。
	release()
	waitCond(t, 30*time.Second, "重试的 rework WriteNone 结算后再次可重试", func() bool {
		p := pkgFromProj(e.Projection(), runID, pkgID)
		return p.RetryableRework && p.PendingRework == nil && p.ReworkRounds == 0 && p.Status == PkgPending
	})
	c = assertRetryEnabled("重试 WriteNone 后（无审阅证据）")
	if c.Review.Verdict != "unknown" || c.Status != "unknown" || c.Review.ReviewPassed || c.Review.Gate.Known ||
		len(c.Review.Gate.Shards) != 0 || len(c.Review.Issues) != 0 {
		t.Fatalf("仅 RetryableRework 宿主时审阅字段必须保守 unknown/Gate 未知/无 shards: review=%+v", c.Review)
	}
	assertNoGateFakeCompleteText(t, e.Projection().Cards)

	// 额度用满：ReworkRounds==MaxRounds（3）→ 下一次是第 4 次，必须 disabled + 真实原因，不能 enabled 后必被拒。
	mutate("p4d-hook-rounds-max", "set-rounds-max")
	if p := pkgFromProj(e.Projection(), runID, pkgID); p.ReworkRounds != 3 || !p.RetryableRework {
		t.Fatalf("额度前置 ReworkRounds=3 且 RetryableRework=true: %+v", p)
	}
	assertRetryDisabled("额度用满", "已用满 3 次自动打回额度")
	mutate("p4d-hook-rounds-reset", "reset-rounds")
	assertRetryEnabled("额度恢复")

	// 成员锁：真实取消未证实停止的步骤 → 成员 coder.c1 被锁 → retry disabled，Reason 带真实 LockReason。
	if _, err := e.Submit(Command{
		ID: "p4d-lock-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{RunID: runID, StepID: "p4d-lock-c1", MemberID: "coder.c1", Prompt: "阻塞成员", Owns: []string{"src/lock.txt"}}),
	}); err != nil {
		t.Fatalf("提交阻塞步骤失败: %v", err)
	}
	waitCond(t, 30*time.Second, "阻塞成员步骤 running", func() bool {
		return stepByID(e.Projection(), runID, "p4d-lock-c1").Status == StepRunning
	})
	if res, err := e.Submit(Command{
		ID: "p4d-lock-cancel", RunID: runID, Kind: CmdCancelStep,
		Payload: mustJSON(CancelPayload{RunID: runID, StepID: "p4d-lock-c1"}),
	}); err != nil || !res.Accepted {
		t.Fatalf("取消阻塞步骤失败: res=%+v err=%v", res, err)
	}
	waitCond(t, 30*time.Second, "未证实停止的步骤 cancelled 并锁成员", func() bool {
		return stepByID(e.Projection(), runID, "p4d-lock-c1").Status == StepCancelled
	})
	lockedProj := e.Projection()
	mb := lockedProj.Sessions[lockedProj.Runs[runID].SessionID].Bindings["coder.c1"]
	if !mb.Locked || mb.LockReason == "" {
		t.Fatalf("前置：取消未证实停止应锁住 coder.c1: %+v", mb)
	}
	c = assertRetryDisabled("成员锁", mb.LockReason)
	if !strings.Contains(c.Actions[0].Reason, "已被未证实停止锁住") || !strings.Contains(c.Actions[0].Reason, "成员锁") {
		t.Fatalf("成员锁 disabled Reason 应如实说明锁与原因: %q", c.Actions[0].Reason)
	}
	if p := pkgFromProj(lockedProj, runID, pkgID); !p.RetryableRework || p.PendingRework != nil {
		t.Fatalf("成员锁只禁用卡片，不改写 RetryableRework/PendingRework: %+v", p)
	}

	// 发布后：即使 RetryableRework 仍为 true（测试注入旧/异常状态），也必须 disabled + 真实 published 原因。
	mutate("p4d-hook-published", "set-published")
	if p := pkgFromProj(e.Projection(), runID, pkgID); p.Status != PkgPublished {
		t.Fatalf("发布前置 Status 应为 published: %+v", p)
	}
	assertRetryDisabled("已发布", "已发布")
}

// TestRetryReworkCardDisabledWithoutConsumableRework 用真实 Runner/Engine 固化「没有可重试打回」的两种宿主：
//   - 正常 pass 后 review 卡 retry 必须 disabled +「当前没有未消耗的可重试打回…」；
//   - 同成员在飞导致自动打回排队（PendingRework 指向 queued 步骤）时 retry 必须 disabled + 步骤 ID 原因，且不被误启用。
func TestRetryReworkCardDisabledWithoutConsumableRework(t *testing.T) {
	t.Run("normal-pass", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d-normal-pass", nil)
		runID := env.runID
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		autoSubmitPackages(t, e, runID, nil,
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		submitReview(t, e, runID, "WP-1", "reviewer.main", "p4d-normal-pass-review", passReviewJSON())
		waitCond(t, 30*time.Second, "正常 pass 后 ReviewPassed=true", func() bool {
			p := pkgFromProj(e.Projection(), runID, "WP-1")
			return p.ReviewPassed && (p.Status == PkgPassed || p.Status == PkgPublished || p.Status == PkgDone)
		})
		p := e.Projection()
		pkg := pkgFromProj(p, runID, "WP-1")
		if pkg.RetryableRework || pkg.PendingRework != nil {
			t.Fatalf("正常 pass 后不得留下可重试打回: %+v", pkg)
		}
		c, ok := cardByKind(p.Cards, CardKindReview)
		if !ok || c.Review == nil || c.Review.Verdict != "pass" || !c.Review.ReviewPassed {
			t.Fatalf("正常 pass 后应发 pass 的 review 卡: %+v", c.Review)
		}
		if len(c.Actions) != 1 {
			t.Fatalf("review 卡必须恰好声明一个 retry 动作: %+v", c.Actions)
		}
		a := c.Actions[0]
		if a.Action != CardActionRetry || a.Label != "重试打回" || a.CommandKind != CmdRetryRework || a.Dangerous ||
			a.Enabled || a.Reason != "当前没有未消耗的可重试打回（仅当打回未发生代码写入且未消耗额度时可重试）" {
			t.Fatalf("正常 pass 后 retry 必须 disabled + 真实原因: %+v", a)
		}
		assertCardsClaimsP4b(t, p.Cards)
	})

	t.Run("queued-pending-rework", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d-queued-rework", nil)
		runID := env.runID
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		writeRunner := autoNormalRunner()
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if spec.ID == "p4d-queued-coder" {
				close(started)
				<-release
				return StepResult{SessionID: "sess-p4d-queued-coder", Final: "blocker done", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
			}
			return writeRunner.Run(ctx, spec, emit)
		})
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		t.Cleanup(releaseFn) // 先于 Engine.Close 释放阻塞中的 Runner。

		autoSubmitPackages(t, e, runID, nil,
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		// 同成员 coder.c1 的在飞步骤占住执行槽位 → 随后 fail review 的自动打回只能排队（PendingRework 指向 queued 步骤）。
		if _, err := e.Submit(Command{
			ID: "p4d-queued-sub-blocker", RunID: runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{RunID: runID, StepID: "p4d-queued-coder", MemberID: "coder.c1", Prompt: "阻塞成员", Owns: []string{"src/a.txt"}}),
		}); err != nil {
			t.Fatalf("提交阻塞步骤失败: %v", err)
		}
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("阻塞步骤未启动")
		}
		if res, err := e.Submit(Command{
			ID: "p4d-queued-fail", RunID: runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", CommitSHA: cand, ReviewRaw: blockerReviewJSON("B-1")}),
		}); err != nil || !res.Accepted {
			t.Fatalf("排队打回期间的 fail review 失败: res=%+v err=%v", res, err)
		}
		queuedRework := ""
		waitCond(t, 30*time.Second, "打回因同成员在飞而排队（PendingRework 指向 queued 步骤）", func() bool {
			queuedRework = ""
			for _, id := range e.Projection().Runs[runID].StepOrder {
				if s := stepByID(e.Projection(), runID, id); s.WorkPackageID == "WP-1" && s.Kind == StepKindRework && s.Status == StepQueued {
					queuedRework = s.ID
				}
			}
			p := pkgFromProj(e.Projection(), runID, "WP-1")
			return queuedRework != "" && p.PendingRework != nil && p.PendingRework.StepID == queuedRework
		})
		p := e.Projection()
		c, ok := cardByKind(p.Cards, CardKindReview)
		if !ok || c.Review == nil {
			t.Fatalf("排队打回必须仍有 review 卡作为 retry 宿主: %v", cardIDs(p.Cards))
		}
		if len(c.Actions) != 1 {
			t.Fatalf("review 卡必须恰好声明一个 retry 动作: %+v", c.Actions)
		}
		a := c.Actions[0]
		wantReason := "打回步骤 " + queuedRework + " 正在排队/进行中，等待当前打回结算后再重试"
		if a.Action != CardActionRetry || a.CommandKind != CmdRetryRework || a.Label != "重试打回" || a.Dangerous ||
			a.Enabled || a.Reason != wantReason {
			t.Fatalf("排队打回时 retry 必须 disabled + 步骤 ID 原因: got=%+v wantReason=%q", a, wantReason)
		}
		if pkg := pkgFromProj(p, runID, "WP-1"); pkg.PendingRework == nil || pkg.PendingRework.StepID != queuedRework {
			t.Fatalf("排队打回期间 PendingRework 应指向 queued 步骤: %+v", pkg)
		}
		assertCardsClaimsP4b(t, p.Cards)

		// 释放阻塞步骤后排队打回真实启动并完成（WriteWritten 消耗第 1 轮），不在测试结束时遗留活动 Runner。
		releaseFn()
		waitCond(t, 30*time.Second, "排队打回启动并完成第 1 轮", func() bool {
			pkg := pkgFromProj(e.Projection(), runID, "WP-1")
			return pkg.PendingRework == nil && pkg.ReworkRounds == 1 && pkg.Status == PkgAwaitingReview
		})
	})
}

// TestRetryReworkCardStrictRunBinding 固化 P4d 对 rework.retry 的 RunID 权威绑定收紧：
// 空 Command.RunID（即使 payload.RunID 存在）、未知 run、payload.RunID 与 Command.RunID 不一致、
// 跨 run（run 存在但无该包）、空/空白/未知 PackageID → 全部 Accepted=false + ErrBadCommand（未知 run/包同时 ErrNotFound）；
// 不改变任何状态/版本/feed/ledger、不缓存失败（同 ID 重试不返回 Duplicate）；合法请求（payload 仅 packageId，RunID 可选）成功派发。
func TestRetryReworkCardStrictRunBinding(t *testing.T) {
	env := newAutoMergeEnv(t, "run-p4d-strict-bind", nil)
	runID := env.runID
	const pkgID = "WP-1"
	var reworkCalls atomic.Int32
	writeRunner := autoNormalRunner()
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.Kind == StepKindRework {
			reworkCalls.Add(1)
			return StepResult{SessionID: "sess-p4d-strict-rework", Final: "未写代码", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		}
		if spec.RunID != runID {
			// 第二个 run 只为验证跨 run 绑定，不写仓库、不触碰 mission。
			return StepResult{SessionID: spec.BackendSessionID, Final: "第二个 run 只读完成", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		}
		return writeRunner.Run(ctx, spec, emit)
	})
	e, sid := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)

	autoSubmitPackages(t, e, runID, nil,
		agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, pkgID, PkgAwaitingReview)
	if res, err := e.Submit(Command{
		ID: "p4d-strict-fail-1", RunID: runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: "reviewer.main", ReviewRaw: blockerReviewJSON("B-1")}),
	}); err != nil || !res.Accepted {
		t.Fatalf("seed blocker fail 失败: res=%+v err=%v", res, err)
	}
	waitCond(t, 30*time.Second, "seed rework WriteNone 后进入可重试", func() bool {
		p := pkgFromProj(e.Projection(), runID, pkgID)
		return p.RetryableRework && p.PendingRework == nil && p.ReworkRounds == 0 && p.Status == PkgPending
	})

	// 在同一冻结会话真实开第二个 run（无工作包），用于跨 run / payload.RunID 不一致场景。
	cont, err := e.Submit(Command{
		ID: "p4d-strict-continue", SessionID: sid, Kind: CmdContinue,
		Payload: mustJSON(ContinuePayload{RunID: runID, MemberID: "reviewer.main", UserInput: "第二个 run：只读"}),
	})
	if err != nil || !cont.Accepted || cont.RunID == "" || cont.RunID == runID {
		t.Fatalf("第二个 run 创建失败: res=%+v err=%v", cont, err)
	}
	run2 := cont.RunID
	waitCond(t, 30*time.Second, "第二个 run 的只读步骤完成", func() bool {
		return stepByID(e.Projection(), run2, cont.StepID).Status == StepDone
	})

	base := e.Projection()
	basePkg := pkgFromProj(base, runID, pkgID)
	if !basePkg.RetryableRework || basePkg.PendingRework != nil || basePkg.ReworkRounds != 0 || basePkg.Status != PkgPending {
		t.Fatalf("基线应是可重试且未变更: %+v", basePkg)
	}
	baseFeed := readFeedProduction(t, e.Store(), runID)
	baseFeed2 := readFeedProduction(t, e.Store(), run2)
	baseVer := base.Version
	baseRunVer := base.Runs[runID].Version
	baseRun2Ver := base.Runs[run2].Version
	baseSteps := len(base.Runs[runID].StepOrder)
	baseSteps2 := len(base.Runs[run2].StepOrder)

	badCases := []struct {
		name         string
		id           string
		runID        string
		payload      string
		wantNotFound bool
		wantMismatch bool
		wantReasonIn string
	}{
		{
			name: "empty-command-runid-with-payload-runid", id: "p4d-bad-empty-runid-1", runID: "",
			payload:      `{"runId":"` + runID + `","packageId":"` + pkgID + `"}`,
			wantReasonIn: "Command.RunID",
		},
		{
			name: "empty-command-runid-without-payload-runid", id: "p4d-bad-empty-runid-2", runID: "",
			payload:      `{"packageId":"` + pkgID + `"}`,
			wantReasonIn: "Command.RunID",
		},
		{
			name: "blank-command-runid", id: "p4d-bad-blank-runid", runID: "   ",
			payload:      `{"runId":"` + runID + `","packageId":"` + pkgID + `"}`,
			wantReasonIn: "Command.RunID",
		},
		{
			name: "command-runid-surrounding-spaces-not-normalized", id: "p4d-bad-spaced-runid", runID: " " + runID + " ",
			payload:      `{"packageId":"` + pkgID + `"}`,
			wantNotFound: true, wantReasonIn: "找不到 run",
		},
		{
			name: "payload-runid-surrounding-spaces-mismatch", id: "p4d-bad-spaced-payload-runid", runID: runID,
			payload:      `{"runId":" ` + runID + ` ","packageId":"` + pkgID + `"}`,
			wantMismatch: true, wantReasonIn: "不一致",
		},
		{
			name: "wrong-type-payload", id: "p4d-bad-wrong-type-payload", runID: runID,
			payload:      `{"runId":123,"packageId":"` + pkgID + `"}`,
			wantReasonIn: "payload 解析失败",
		},
		{
			name: "extra-fields-do-not-bypass-empty-runid", id: "p4d-bad-empty-runid-extra", runID: "",
			payload:      `{"runId":"` + runID + `","packageId":"` + pkgID + `","confirmed":true,"actor":"local-user","extra":{"x":1}}`,
			wantReasonIn: "Command.RunID",
		},
		{
			name: "unknown-run", id: "p4d-bad-unknown-run", runID: "run-p4d-unknown",
			payload:      `{"runId":"run-p4d-unknown","packageId":"` + pkgID + `"}`,
			wantNotFound: true, wantReasonIn: "找不到 run",
		},
		{
			name: "payload-runid-mismatch-existing-run", id: "p4d-bad-mismatch-existing", runID: runID,
			payload:      `{"runId":"` + run2 + `","packageId":"` + pkgID + `"}`,
			wantMismatch: true, wantReasonIn: "不一致",
		},
		{
			name: "payload-runid-mismatch-unknown-run", id: "p4d-bad-mismatch-unknown", runID: runID,
			payload:      `{"runId":"run-p4d-other","packageId":"` + pkgID + `"}`,
			wantMismatch: true, wantReasonIn: "不一致",
		},
		{
			name: "cross-run-package-missing", id: "p4d-bad-cross-run", runID: run2,
			payload:      `{"runId":"` + run2 + `","packageId":"` + pkgID + `"}`,
			wantNotFound: true, wantReasonIn: "找不到 run",
		},
		{
			name: "empty-packageid", id: "p4d-bad-empty-pkg", runID: runID,
			payload:      `{"runId":"` + runID + `","packageId":""}`,
			wantReasonIn: "packageId",
		},
		{
			name: "blank-packageid", id: "p4d-bad-blank-pkg", runID: runID,
			payload:      `{"runId":"` + runID + `","packageId":"   "}`,
			wantReasonIn: "packageId",
		},
		{
			name: "unknown-packageid", id: "p4d-bad-unknown-pkg", runID: runID,
			payload:      `{"runId":"` + runID + `","packageId":"WP-NOPE"}`,
			wantNotFound: true, wantReasonIn: "找不到 run",
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := e.Submit(Command{ID: tc.id, RunID: tc.runID, Kind: CmdRetryRework, Payload: []byte(tc.payload)})
			if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Duplicate {
				t.Fatalf("严格拒绝必须 ErrBadCommand/Accepted=false/非 Duplicate: res=%+v err=%v", res, err)
			}
			if errors.Is(err, ErrNotFound) != tc.wantNotFound {
				t.Fatalf("ErrNotFound=%v want=%v err=%v", errors.Is(err, ErrNotFound), tc.wantNotFound, err)
			}
			if errors.Is(err, ErrCandidateMismatch) != tc.wantMismatch {
				t.Fatalf("ErrCandidateMismatch=%v want=%v err=%v", errors.Is(err, ErrCandidateMismatch), tc.wantMismatch, err)
			}
			if res.Status != "rejected" || strings.TrimSpace(res.Reason) == "" || !strings.Contains(res.Reason, tc.wantReasonIn) {
				t.Fatalf("拒绝结果必须有 rejected + 清晰 Reason 含 %q: %+v", tc.wantReasonIn, res)
			}
			if _, ok := e.ledger[tc.id]; ok {
				t.Fatalf("严格拒绝不得缓存进 ledger: id=%s entry=%+v", tc.id, e.ledger[tc.id])
			}
			now := e.Projection()
			if now.Version != baseVer || now.Runs[runID].Version != baseRunVer || now.Runs[run2].Version != baseRun2Ver {
				t.Fatalf("拒绝命令不得推进全局/run 版本: base=(%d,%d,%d) now=(%d,%d,%d)",
					baseVer, baseRunVer, baseRun2Ver, now.Version, now.Runs[runID].Version, now.Runs[run2].Version)
			}
			if len(now.Runs[runID].StepOrder) != baseSteps || len(now.Runs[run2].StepOrder) != baseSteps2 {
				t.Fatalf("拒绝命令不得新增步骤: run1=%d->%d run2=%d->%d", baseSteps, len(now.Runs[runID].StepOrder), baseSteps2, len(now.Runs[run2].StepOrder))
			}
			cur := pkgFromProj(now, runID, pkgID)
			if !cur.RetryableRework || cur.PendingRework != nil || cur.ReworkRounds != 0 || cur.Status != PkgPending ||
				cur.Reason != basePkg.Reason || cur.ActiveStepID != basePkg.ActiveStepID {
				t.Fatalf("拒绝命令不得改变可重试状态/包字段: before=%+v after=%+v", basePkg, cur)
			}
			if feed := readFeedProduction(t, e.Store(), runID); len(feed) != len(baseFeed) {
				t.Fatalf("拒绝命令不得写 run1 feed: %d -> %d", len(baseFeed), len(feed))
			}
			if feed := readFeedProduction(t, e.Store(), run2); len(feed) != len(baseFeed2) {
				t.Fatalf("拒绝命令不得写 run2 feed: %d -> %d", len(baseFeed2), len(feed))
			}
			assertCardsClaimsP4b(t, now.Cards)
		})
	}

	// 同一被拒命令重放：仍不被 ledger 缓存为 Duplicate，重新校验并同样拒绝（零变更）。
	if res, err := e.Submit(Command{
		ID: "p4d-bad-empty-runid-1", RunID: "", Kind: CmdRetryRework,
		Payload: []byte(`{"runId":"` + runID + `","packageId":"` + pkgID + `"}`),
	}); err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Duplicate {
		t.Fatalf("被拒命令同 ID 重放应重新拒绝且不 Duplicate: res=%+v err=%v", res, err)
	}
	if got := len(readFeedProduction(t, e.Store(), runID)); got != len(baseFeed) {
		t.Fatalf("被拒命令重放不得写 feed: %d -> %d", len(baseFeed), got)
	}
	afterBad := e.Projection()
	if afterBad.Version != baseVer || afterBad.Runs[runID].Version != baseRunVer {
		t.Fatalf("被拒重放不得推进版本: base=(%d,%d) now=(%d,%d)", baseVer, baseRunVer, afterBad.Version, afterBad.Runs[runID].Version)
	}
	// 裸非法 JSON 会在 handleCommandDigest 阶段被 ErrBadCommand 拒绝（不进 handler、无 Status/Reason 要求）；
	// 仍必须零变更、不进 ledger，同 ID 重放不返回 Duplicate。
	malformedCmd := Command{ID: "p4d-bad-malformed-json", RunID: runID, Kind: CmdRetryRework, Payload: []byte(`{"runId":`)}
	if res, err := e.Submit(malformedCmd); err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Duplicate {
		t.Fatalf("裸非法 JSON payload 应以 ErrBadCommand 拒绝且非 Duplicate: res=%+v err=%v", res, err)
	}
	if _, ok := e.ledger[malformedCmd.ID]; ok {
		t.Fatalf("裸非法 JSON payload 不得缓存进 ledger: %+v", e.ledger[malformedCmd.ID])
	}
	if res, err := e.Submit(malformedCmd); err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Duplicate {
		t.Fatalf("裸非法 JSON payload 同 ID 重放应重新拒绝且不 Duplicate: res=%+v err=%v", res, err)
	}
	afterMalformed := e.Projection()
	if afterMalformed.Version != baseVer || afterMalformed.Runs[runID].Version != baseRunVer ||
		len(afterMalformed.Runs[runID].StepOrder) != baseSteps || len(readFeedProduction(t, e.Store(), runID)) != len(baseFeed) {
		t.Fatalf("裸非法 JSON payload 拒绝不得改变版本/步骤/feed: base=(%d,%d,%d,%d) now=(%d,%d,%d,%d)",
			baseVer, baseRunVer, baseSteps, len(baseFeed), afterMalformed.Version, afterMalformed.Runs[runID].Version,
			len(afterMalformed.Runs[runID].StepOrder), len(readFeedProduction(t, e.Store(), runID)))
	}

	// 正向对照：RunID 绑定正确且 payload.RunID 省略（可选）→ 合法 retry 成功派新 rework（真实 runner 调用增加）。
	okRes, err := e.Submit(Command{
		ID: "p4d-strict-valid-retry", RunID: runID, Kind: CmdRetryRework,
		Payload: []byte(`{"packageId":"` + pkgID + `"}`),
	})
	if err != nil || !okRes.Accepted || okRes.Duplicate || okRes.Status != "rework-dispatched" || okRes.RunID != runID || okRes.StepID == "" {
		t.Fatalf("正确 RunID + payload 仅 packageId 的合法 retry 应成功: res=%+v err=%v", okRes, err)
	}
	waitCond(t, 30*time.Second, "合法 retry 的新打回 WriteNone 结算后回到可重试", func() bool {
		p := pkgFromProj(e.Projection(), runID, pkgID)
		return p.RetryableRework && p.PendingRework == nil && p.ReworkRounds == 0
	})
	if got := reworkCalls.Load(); got < 2 {
		t.Fatalf("合法 retry 应真实派发并运行新 rework（rework calls>=2），实际 %d", got)
	}
	if len(e.Projection().Runs[run2].StepOrder) != baseSteps2 {
		t.Fatalf("合法 retry 只作用于 run1，不得改动 run2: %d -> %d", baseSteps2, len(e.Projection().Runs[run2].StepOrder))
	}

	// 成功 retry 的幂等：同 ID 同 payload 重放必须返回 ledger 缓存的 Duplicate=true，不重复派发/不新增步骤。
	stepsBeforeReplay := len(e.Projection().Runs[runID].StepOrder)
	callsBeforeReplay := reworkCalls.Load()
	replay, rerr := e.Submit(Command{
		ID: "p4d-strict-valid-retry", RunID: runID, Kind: CmdRetryRework,
		Payload: []byte(`{"packageId":"` + pkgID + `"}`),
	})
	if rerr != nil || !replay.Accepted || !replay.Duplicate || replay.StepID != okRes.StepID || replay.Status != "rework-dispatched" {
		t.Fatalf("成功 retry 同 ID 重放应返回 Duplicate 的原成功结果: res=%+v err=%v first=%+v", replay, rerr, okRes)
	}
	if p := e.Projection(); len(p.Runs[runID].StepOrder) != stepsBeforeReplay {
		t.Fatalf("成功 retry 同 ID 重放不得重复派 rework 步骤: %d -> %d", stepsBeforeReplay, len(p.Runs[runID].StepOrder))
	}
	if reworkCalls.Load() != callsBeforeReplay {
		t.Fatalf("成功 retry 同 ID 重放不得再次调用 Runner: %d -> %d", callsBeforeReplay, reworkCalls.Load())
	}
	if p := pkgFromProj(e.Projection(), runID, pkgID); !p.RetryableRework || p.PendingRework != nil {
		t.Fatalf("成功 retry 重放后不得产生新的 PendingRework/消耗重试状态: %+v", p)
	}
}

// p4dSeedRetryableForGateTest 用真实 store/git/脚本 Runner 建立唯一正常可重试状态：
// 真实 blocker review → 自动 rework → Runner WriteNone → PkgPending + RetryableRework=true + PendingRework=nil。
func p4dSeedRetryableForGateTest(t *testing.T, env *autoMergeEnv, runner Runner) *Engine {
	t.Helper()
	runID := env.runID
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	autoSubmitPackages(t, e, runID, nil,
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
	res, err := e.Submit(Command{
		ID: "p4d-gate-seed-fail-" + runID, RunID: runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: "WP-1", ReviewerMember: "reviewer.main", ReviewRaw: blockerReviewJSON("B-1")}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("seed blocker fail 失败: res=%+v err=%v", res, err)
	}
	waitCond(t, 30*time.Second, "seed rework WriteNone 后进入唯一正常可重试状态", func() bool {
		p := e.Projection()
		pkg := pkgFromProj(p, runID, "WP-1")
		st := p.Runs[runID]
		return pkg.RetryableRework && pkg.PendingRework == nil && pkg.ReworkRounds == 0 && pkg.Status == PkgPending &&
			!pkg.ReviewPassed && !st.Finished && !st.NeedsHuman
	})
	return e
}

// p4dAssertRetryHardGateRejected 断言 P4d-1 I-1 的 handler 硬闸门：直接 rework.retry 必须
// Accepted=false + Status=rejected + ErrBadCommand（不缓存/非 Duplicate）、Reason 含真实闸门原因，
// 且零状态/版本/feed/ledger/新步骤改动；同 ID 重放仍重新拒绝。review 卡 retry 同时保持 disabled + 同一原因。
func p4dAssertRetryHardGateRejected(t *testing.T, e *Engine, runID, cmdID, wantReason string) {
	t.Helper()
	const pkgID = "WP-1"
	base := e.Projection()
	baseSt := base.Runs[runID]
	basePkg := pkgFromProj(base, runID, pkgID)
	baseFeed := readFeedProduction(t, e.Store(), runID)
	baseVer := base.Version
	baseRunVer := baseSt.Version
	baseSteps := len(baseSt.StepOrder)
	reworkCount := func(p Projection) int {
		n := 0
		for _, id := range p.Runs[runID].StepOrder {
			if s := stepByID(p, runID, id); s.Kind == StepKindRework {
				n++
			}
		}
		return n
	}
	baseReworks := reworkCount(base)
	cmd := Command{
		ID: cmdID, RunID: runID, Kind: CmdRetryRework,
		Payload: []byte(`{"runId":"` + runID + `","packageId":"` + pkgID + `"}`),
	}
	check := func(stage string, res CommandResult, err error) {
		t.Helper()
		if err == nil || !errors.Is(err, ErrBadCommand) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrCandidateMismatch) ||
			res.Accepted || res.Duplicate || res.Status != "rejected" || !strings.Contains(res.Reason, wantReason) {
			t.Fatalf("%s: 硬闸门拒绝应为 ErrBadCommand/非 NotFound/非 CandidateMismatch/rejected/非 Duplicate 且 Reason 含 %q: res=%+v err=%v",
				stage, wantReason, res, err)
		}
	}
	res, err := e.Submit(cmd)
	check("首次拒绝", res, err)
	if entry, ok := e.ledger[cmdID]; ok {
		t.Fatalf("硬闸门拒绝不得缓存进 ledger: id=%s entry=%+v", cmdID, entry)
	}
	now := e.Projection()
	if now.Version != baseVer || now.Runs[runID].Version != baseRunVer {
		t.Fatalf("硬闸门拒绝不得推进版本: base=(%d,%d) now=(%d,%d)",
			baseVer, baseRunVer, now.Version, now.Runs[runID].Version)
	}
	if len(now.Runs[runID].StepOrder) != baseSteps || reworkCount(now) != baseReworks {
		t.Fatalf("硬闸门拒绝不得新增步骤/rework: steps=%d->%d reworks=%d->%d",
			baseSteps, len(now.Runs[runID].StepOrder), baseReworks, reworkCount(now))
	}
	for _, id := range now.Runs[runID].StepOrder {
		if _, existed := baseSt.Steps[id]; existed {
			continue
		}
		if s := stepByID(now, runID, id); s.Status == StepQueued {
			t.Fatalf("硬闸门拒绝不得新增 queued 步骤（死队列）: %+v", s)
		}
	}
	cur := pkgFromProj(now, runID, pkgID)
	if !cur.RetryableRework || cur.PendingRework != nil || cur.Status != basePkg.Status || cur.Reason != basePkg.Reason ||
		cur.ReworkRounds != basePkg.ReworkRounds || cur.ActiveStepID != basePkg.ActiveStepID || cur.ReviewPassed != basePkg.ReviewPassed {
		t.Fatalf("硬闸门拒绝不得改变包/可重试状态: before=%+v after=%+v", basePkg, cur)
	}
	if feed := readFeedProduction(t, e.Store(), runID); len(feed) != len(baseFeed) {
		t.Fatalf("硬闸门拒绝不得写 feed: %d -> %d", len(baseFeed), len(feed))
	}
	review, ok := cardByKind(now.Cards, CardKindReview)
	if !ok || review.Review == nil || len(review.Actions) != 1 || review.Actions[0].Enabled ||
		!strings.Contains(review.Actions[0].Reason, wantReason) {
		t.Fatalf("硬闸门拒绝后 review retry 应仍 disabled + 原因含 %q: %+v", wantReason, review.Actions)
	}
	assertCardsClaimsP4b(t, now.Cards)
	// 同一命令重放：被拒命令不进 ledger，必须重新拒绝（不返回 Duplicate），仍零变更/无 feed。
	replay, rerr := e.Submit(cmd)
	check("同 ID 重放", replay, rerr)
	if _, ok := e.ledger[cmdID]; ok {
		t.Fatalf("硬闸门拒绝同 ID 重放后仍不得缓存进 ledger: id=%s", cmdID)
	}
	after := e.Projection()
	if after.Version != baseVer || after.Runs[runID].Version != baseRunVer || len(after.Runs[runID].StepOrder) != baseSteps {
		t.Fatalf("硬闸门拒绝同 ID 重放不得推进版本/新增步骤: base=(%d,%d,%d) now=(%d,%d,%d)",
			baseVer, baseRunVer, baseSteps, after.Version, after.Runs[runID].Version, len(after.Runs[runID].StepOrder))
	}
	if feed := readFeedProduction(t, e.Store(), runID); len(feed) != len(baseFeed) {
		t.Fatalf("硬闸门拒绝同 ID 重放不得写 feed: %d -> %d", len(baseFeed), len(feed))
	}
}

// TestRetryReworkRejectsFinishedAndNeedsHumanRuns 是 P4d-1 I-1 的真实链路回归：
//   - 唯一可重试状态下 run.finish 公开命令成功（只置 Finished、不清 RetryableRework）→ review retry disabled +
//     「run 已结束（finished）」；直接 rework.retry → ErrBadCommand/rejected、无新 step/queued、可重试状态/版本/
//     feed/ledger 不变、同 ID 重放不缓存；卡面与 handler 原因一致；
//   - 公开 CmdSubmitStep 的真实失败步骤把 run 置 needs-human（包仍 Pending+Retryable）→ 同样 disabled + 原因含
//     run.Reason，handler 拒绝零变更，不产出 canAdmit 永远拒绝的死队列。
func TestRetryReworkRejectsFinishedAndNeedsHumanRuns(t *testing.T) {
	seedRunner := func(failStepID string) Runner {
		writeRunner := autoNormalRunner()
		return RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if failStepID != "" && spec.ID == failStepID {
				return StepResult{SessionID: "sess-p4d-gate-fail", Err: errors.New("pump failed"), ExitCode: 1, Delivered: true, WriteState: WriteNone}, nil
			}
			if spec.Kind == StepKindRework {
				return StepResult{SessionID: "sess-p4d-gate-rework", Final: "未写代码", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
			}
			return writeRunner.Run(ctx, spec, emit)
		})
	}

	t.Run("finished-run", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d-gate-finished", nil)
		runID := env.runID
		e := p4dSeedRetryableForGateTest(t, env, seedRunner(""))
		fin, err := e.Submit(Command{
			ID: "p4d-gate-finish-run", RunID: runID, Kind: CmdFinishRun,
			Payload: mustJSON(FinishRunPayload{RunID: runID}),
		})
		if err != nil || !fin.Accepted || fin.Status != "finished" {
			t.Fatalf("可重试状态下 run.finish 应通过公开命令成功: res=%+v err=%v", fin, err)
		}
		p := e.Projection()
		st := p.Runs[runID]
		pkg := pkgFromProj(p, runID, "WP-1")
		if !st.Finished || pkg.Status != PkgPending || !pkg.RetryableRework || pkg.PendingRework != nil {
			t.Fatalf("前置：run.finish 只置 Finished，不清 Pending/Retryable: run=%+v pkg=%+v", st, pkg)
		}
		review, ok := cardByKind(p.Cards, CardKindReview)
		if !ok || review.Review == nil || len(review.Actions) != 1 {
			t.Fatalf("finished 但 RetryableRework=true 仍应发 review 卡作为 disabled retry 宿主: %v", cardIDs(p.Cards))
		}
		a := review.Actions[0]
		if a.Action != CardActionRetry || a.CommandKind != CmdRetryRework || a.Enabled || !strings.Contains(a.Reason, "run 已结束（finished）") {
			t.Fatalf("finished run 的 review retry 必须 disabled + 真实原因: %+v", a)
		}
		assertCardsClaimsP4b(t, p.Cards)
		p4dAssertRetryHardGateRejected(t, e, runID, "p4d-gate-retry-finished", "run 已结束（finished）")
	})

	t.Run("needs-human-run", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d-gate-needs-human", nil)
		runID := env.runID
		e := p4dSeedRetryableForGateTest(t, env, seedRunner("p4d-gate-fail-step"))
		sub, err := e.Submit(Command{
			ID: "p4d-gate-submit-failing-step", RunID: runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{RunID: runID, StepID: "p4d-gate-fail-step", MemberID: "coder.c1", Prompt: "真实失败步骤", Owns: []string{"src/b.txt"}}),
		})
		if err != nil || !sub.Accepted {
			t.Fatalf("提交真实失败步骤失败: res=%+v err=%v", sub, err)
		}
		waitCond(t, 30*time.Second, "无包 coder 步骤真实失败并置 run needs-human（包保持可重试）", func() bool {
			pr := e.Projection()
			s := stepByID(pr, runID, "p4d-gate-fail-step")
			st := pr.Runs[runID]
			return (s.Status == StepFailed || s.Status == StepNeedsHuman) && st.NeedsHuman && strings.Contains(st.Reason, "pump failed")
		})
		p := e.Projection()
		pkg := pkgFromProj(p, runID, "WP-1")
		if pkg.Status != PkgPending || !pkg.RetryableRework || pkg.PendingRework != nil {
			t.Fatalf("前置：run needs-human 时包应仍处 Pending+Retryable（旧缺口状态）: pkg=%+v", pkg)
		}
		review, ok := cardByKind(p.Cards, CardKindReview)
		if !ok || review.Review == nil || len(review.Actions) != 1 {
			t.Fatalf("run needs-human 但 RetryableRework=true 仍应发 review 卡作为 disabled retry 宿主: %v", cardIDs(p.Cards))
		}
		a := review.Actions[0]
		if a.Action != CardActionRetry || a.CommandKind != CmdRetryRework || a.Enabled ||
			!strings.Contains(a.Reason, "needs-human") || !strings.Contains(a.Reason, "pump failed") {
			t.Fatalf("needs-human run 的 review retry 必须 disabled + 真实原因（含 run 原因）: %+v", a)
		}
		assertCardsClaimsP4b(t, p.Cards)
		p4dAssertRetryHardGateRejected(t, e, runID, "p4d-gate-retry-needs-human", "run 处于 needs-human")
	})

	t.Run("package-gate-states", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-p4d-gate-package-states", nil)
		runID := env.runID
		e := p4dSeedRetryableForGateTest(t, env, seedRunner(""))
		// 只用测试注入模拟「RetryableRework=true 但包状态/ReviewPassed 异常」的旧缺口数据；
		// 随后的卡片/命令路径仍走真实 Engine loop 与真实 store/git 状态持久化。
		e.RegisterCommandHandler("test.p4d-gate-mutate-pkg", func(e *Engine, cmd Command) (CommandResult, error) {
			st := e.runs[runID]
			pkg := st.Packages["WP-1"]
			if pkg == nil {
				return CommandResult{Accepted: false, Reason: "test hook: package missing"}, errors.New("test hook: package missing")
			}
			var op string
			if err := json.Unmarshal(cmd.Payload, &op); err != nil {
				return CommandResult{Accepted: false, Reason: "test hook: invalid payload"}, err
			}
			switch op {
			case "set-review-passed":
				pkg.ReviewPassed = true
			case "clear-review-passed":
				pkg.ReviewPassed = false
			case "set-awaiting-acceptance":
				pkg.Status = PkgAwaitingAcceptance
			case "set-needs-human":
				pkg.Status = PkgNeedsHuman
			case "set-reviewing":
				pkg.Status = PkgReviewing
			default:
				return CommandResult{Accepted: false, Reason: "test hook: unknown mutation"}, errors.New("test hook: unknown mutation")
			}
			return CommandResult{Accepted: true, RunID: runID, SessionID: st.SessionID, StepID: pkg.ActiveStepID, Status: pkg.Status, Reason: pkg.Reason}, nil
		})
		mutate := func(id, op string) {
			t.Helper()
			res, err := e.Submit(Command{ID: id, RunID: runID, Kind: "test.p4d-gate-mutate-pkg", Payload: mustJSON(op)})
			if err != nil || !res.Accepted {
				t.Fatalf("test hook %s 失败: res=%+v err=%v", op, res, err)
			}
		}
		checkGate := func(stage, wantReason string) {
			t.Helper()
			p := e.Projection()
			review, ok := cardByKind(p.Cards, CardKindReview)
			if !ok || review.Review == nil || len(review.Actions) != 1 || review.Actions[0].Enabled ||
				!strings.Contains(review.Actions[0].Reason, wantReason) {
				t.Fatalf("%s: review retry 应 disabled + Reason 含 %q: %+v", stage, wantReason, review.Actions)
			}
			assertCardsClaimsP4b(t, p.Cards)
		}

		// Pending + RetryableRework=true 但 durable ReviewPassed=true：不能当可重试打回。
		mutate("p4d-gate-hook-review-passed", "set-review-passed")
		checkGate("Pending + ReviewPassed=true 异常", "ReviewPassed=true")
		p4dAssertRetryHardGateRejected(t, e, runID, "p4d-gate-retry-review-passed", "ReviewPassed=true")
		mutate("p4d-gate-hook-clear-review-passed", "clear-review-passed")

		// 非 Pending 的精确可重试包状态（awaiting-acceptance）：不能重试（仅 PkgPending 可重试）。
		mutate("p4d-gate-hook-awaiting", "set-awaiting-acceptance")
		checkGate("状态 awaiting-acceptance 异常", "awaiting-acceptance")
		p4dAssertRetryHardGateRejected(t, e, runID, "p4d-gate-retry-awaiting-acceptance", "awaiting-acceptance")

		// 其它非 Pending 状态（needs-human / reviewing）同样不能重试。
		mutate("p4d-gate-hook-pkg-needs-human", "set-needs-human")
		checkGate("状态 needs-human 异常", "needs-human")
		p4dAssertRetryHardGateRejected(t, e, runID, "p4d-gate-retry-pkg-needs-human", "needs-human")
		mutate("p4d-gate-hook-reviewing", "set-reviewing")
		checkGate("状态 reviewing 异常", "reviewing")
		p4dAssertRetryHardGateRejected(t, e, runID, "p4d-gate-retry-reviewing", "reviewing")
	})
}

// TestRetryReworkAllowedAfterManualOnlyPendingBlockedByLateBlockerAndNoWrite 是 P4d-1 I-2 的真实 2 分片 gate 恢复链路：
//   - work=manual、MaxRounds=3：首片 pass（gate incomplete）→ manual.approve 成功登记 ManualOnly pending
//     （PendingDigest/PendingCandidateSHA/PendingManualOnly 非空，Status=AwaitingAcceptance，ReviewPassed=false）；
//   - 同候选剩余分片后到 blocker → GateBlocked；额度有余 → applyValidatedReview 自动派真实 StepKindRework；
//     Runner 返回 WriteNone → settlePendingReworkAfterNoWrite 置 PkgPending/RetryableRework=true/PendingRework=nil，
//     ManualOnly pending 字段保留；merge 因 blocker 不可用/被拒；
//   - 此时唯一合法恢复入口：review 卡 retry 必须 Enabled=true，直接 rework.retry 成功派新 rework，且 retry 本身
//     不先消耗轮次（ReworkRounds 仍 0）；
//   - 新 rework 真实 WriteWritten 产出新 HEAD → 只由真实写入消耗第 1 轮，invalidateReviewCandidateForNewHead
//     清空全部 pending 字段并置回 PkgAwaitingReview。
func TestRetryReworkAllowedAfterManualOnlyPendingBlockedByLateBlockerAndNoWrite(t *testing.T) {
	env := newAutoMergeEnv(t, "run-p4d-pending-recover", nil)
	runID := env.runID
	const pkgID = "WP-1"

	var reworkCalls atomic.Int32
	releaseRetry := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseRetry) }) }
	writeRunner := autoNormalRunner()
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.Kind == StepKindRework {
			if reworkCalls.Add(1) == 1 {
				// 后到 blocker 触发的自动 rework：明确 WriteNone → 不耗轮、保留 ManualOnly pending 字段、进入可重试。
				return StepResult{SessionID: "sess-p4d-pending-rework-1", Final: "未写代码", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
			}
			// retry 派出的新 rework：阻塞到测试确认「retry 本身未先耗轮 / PendingRework 在飞」后，再真实写入并提交新 HEAD。
			select {
			case <-ctx.Done():
				return StepResult{SessionID: "sess-p4d-pending-rework-2", Err: ctx.Err(), ExitCode: 1, Delivered: true, WriteState: WriteUnknown}, nil
			case <-releaseRetry:
			}
			return writeRunner.Run(ctx, spec, emit)
		}
		return writeRunner.Run(ctx, spec, emit)
	})
	e, _, stStore := manualStartEngineRounds(t, env, 3, runner)
	t.Cleanup(func() {
		_ = e.Close()
		_ = stStore.Close()
	})
	t.Cleanup(release) // 后注册先执行：先释放阻塞中的 Runner，再关闭 Engine/store。

	specs := autoShardSpecs(pkgID, "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{pkgID: specs},
		agent.WorkPackage{ID: pkgID, Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, pkgID, PkgAwaitingReview)
	cand1 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand1, []string{"AC-1"}, []string{"src/a.txt"})

	// 首片 pass（1/2，gate incomplete）→ manual.approve 成功登记 ManualOnly pending。
	pass1 := autoSubmitShardRaw(t, e, runID, pkgID, specs[0].ShardID, "reviewer.main", cand1, passReviewJSON(), meta, "p4d-pending-recover-pass-1")
	if !pass1.Accepted {
		t.Fatalf("首片 pass 应受理: %+v", pass1)
	}
	cur := pkgFromProj(e.Projection(), runID, pkgID)
	if cur.Status != PkgReviewing || cur.ReviewCandidateSHA != cand1 || cur.ReviewPassed || cur.PendingDigest != "" {
		t.Fatalf("前置：首片 pass 后应为 reviewing/候选 cand1/无 pending: %+v", cur)
	}
	resA, errA := manualApproveCmd(e, "p4d-pending-recover-approve", runID, pkgID, cand1, nil)
	if errA != nil || !resA.Accepted || resA.Status != PkgAwaitingAcceptance {
		t.Fatalf("前置：manual.approve 应成功登记 ManualOnly pending: res=%+v err=%v", resA, errA)
	}
	cur = pkgFromProj(e.Projection(), runID, pkgID)
	digest := cur.PendingDigest
	if cur.Status != PkgAwaitingAcceptance || !cur.PendingManualOnly || digest == "" || cur.PendingCandidateSHA != cand1 ||
		cur.ReviewPassed || cur.ApprovedSHA != "" || cur.MergeCommit != "" {
		t.Fatalf("前置：ManualOnly pending 字段不符: %+v", cur)
	}
	codeBefore := cur.CodeVersion

	// 同候选第 2 片 blocker：GateBlocked；MaxRounds=3 有余量 → applyValidatedReview 自动派真实 StepKindRework（不清 pending）。
	late := autoSubmitShardRaw(t, e, runID, pkgID, specs[1].ShardID, "reviewer.main", cand1, blockerReviewJSON("B-LATE"), meta, "p4d-pending-recover-blocker-2")
	if !late.Accepted {
		t.Fatalf("后到 blocker 应受理: %+v", late)
	}
	waitCond(t, 60*time.Second, "后到 blocker 触发自动 rework→WriteNone 后进入可重试且保留 ManualOnly pending", func() bool {
		p := e.Projection()
		cur := pkgFromProj(p, runID, pkgID)
		st := p.Runs[runID]
		return cur.Status == PkgPending && cur.RetryableRework && cur.PendingRework == nil && cur.ReworkRounds == 0 &&
			cur.PendingDigest == digest && cur.PendingCandidateSHA == cand1 && cur.PendingManualOnly &&
			!cur.ReviewPassed && !st.Finished && !st.NeedsHuman && hasIssueID(cur.LastIssues, "B-LATE")
	})
	autoProj := e.Projection()
	autoRework := ""
	for _, id := range autoProj.Runs[runID].StepOrder {
		if s := stepByID(autoProj, runID, id); s.WorkPackageID == pkgID && s.Kind == StepKindRework {
			autoRework = s.ID
		}
	}
	if autoRework == "" {
		t.Fatal("后到 blocker 应自动派发真实 StepKindRework 打回")
	}
	if s := stepByID(autoProj, runID, autoRework); s.WriteState != WriteNone || s.Status != StepDone {
		t.Fatalf("自动打回应以 WriteNone 完成结算: %+v", s)
	}
	if reworkCalls.Load() != 1 {
		t.Fatalf("应只自动调用一次 rework Runner，实际 %d", reworkCalls.Load())
	}

	cur = pkgFromProj(autoProj, runID, pkgID)
	if cur.PendingDigest != digest || cur.PendingCandidateSHA != cand1 || !cur.PendingManualOnly {
		t.Fatalf("WriteNone 结算不得清除 ManualOnly pending 字段: %+v", cur)
	}
	// merge 此时仍不可用：若发 merge 卡也只能 disabled；直接 package.merge 被 blocker/状态拒绝且不移动 mission。
	if mergeCard, ok := cardByKind(autoProj.Cards, CardKindMerge); ok {
		if mergeCard.Merge == nil || manualCardPrimaryAction(t, mergeCard).Enabled || manualCardReworkAction(t, mergeCard).Enabled {
			t.Fatalf("blocker+pending 状态下 merge 卡不得 enabled: %+v", mergeCard)
		}
	}
	if resM, errM := manualMergeCmd(e, "p4d-pending-recover-merge", runID, pkgID, cand1, digest, nil); errM == nil ||
		!errors.Is(errM, ErrBadCommand) || resM.Accepted || resM.Status != "rejected" || !strings.Contains(resM.Reason, "blocker") {
		t.Fatalf("blocker 下 ManualOnly pending 不得 merge: res=%+v err=%v", resM, errM)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("merge 被拒不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}

	// 关键断言：Pending* 仍非空但包是唯一合法可重试状态（PkgPending+RetryableRework=nil 的 PendingRework）→ retry 必须 enabled。
	p := e.Projection()
	review, ok := cardByKind(p.Cards, CardKindReview)
	if !ok || review.Review == nil || len(review.Actions) != 1 {
		t.Fatalf("PkgPending+RetryableRework 应发 review 卡作为 retry 宿主: %v", cardIDs(p.Cards))
	}
	a := review.Actions[0]
	if a.Action != CardActionRetry || a.CommandKind != CmdRetryRework || a.Label != "重试打回" || a.Dangerous || !a.Enabled || a.Reason != "" {
		t.Fatalf("ManualOnly pending 保留但合法恢复状态下 review retry 必须 enabled: %+v", a)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// 直接 rework.retry：成功派新 rework，且 retry 本身不先消耗轮次（ReworkRounds 仍 0、新 rework 阻塞中）。
	retryRes, err := e.Submit(Command{
		ID: "p4d-pending-recover-retry", RunID: runID, Kind: CmdRetryRework,
		Payload: mustJSON(map[string]any{"runId": runID, "packageId": pkgID}),
	})
	if err != nil || !retryRes.Accepted || retryRes.Duplicate || retryRes.Status != "rework-dispatched" || retryRes.RunID != runID ||
		retryRes.StepID == "" || retryRes.StepID == autoRework {
		t.Fatalf("合法恢复状态的 rework.retry 应成功派新 rework: res=%+v auto=%s err=%v", retryRes, autoRework, err)
	}
	retryStep := retryRes.StepID
	waitCond(t, 30*time.Second, "retry 派出的新 rework 进行中且 retry 本身未先耗轮", func() bool {
		ps := pkgFromProj(e.Projection(), runID, pkgID)
		return ps.PendingRework != nil && ps.PendingRework.StepID == retryStep && !ps.RetryableRework && ps.ReworkRounds == 0
	})
	pending := pkgFromProj(e.Projection(), runID, pkgID)
	if pending.PendingDigest != digest || pending.PendingCandidateSHA != cand1 || !pending.PendingManualOnly {
		t.Fatalf("新 rework 未真实产出新 HEAD 前不应提前清 pending 字段: %+v", pending)
	}

	// 释放 retry 的新 rework：真实 WriteWritten 产出新 HEAD → 只由真实写入消耗第 1 轮，旧 pending/候选审阅绑定全清。
	release()
	waitCond(t, 60*time.Second, "retry 的新 rework 真实写入新 HEAD 并消耗第 1 轮", func() bool {
		cur := pkgFromProj(e.Projection(), runID, pkgID)
		head, herr := autoGit(env.wtPath, "rev-parse", "HEAD")
		return herr == nil && head != cand1 && cur.PendingRework == nil && cur.ReworkRounds == 1 && cur.Status == PkgAwaitingReview
	})
	final := pkgFromProj(e.Projection(), runID, pkgID)
	if final.PendingDigest != "" || final.PendingCandidateSHA != "" || final.PendingManualOnly {
		t.Fatalf("新 HEAD 后 pending 字段必须全部清空: %+v", final)
	}
	if final.ReviewCandidateSHA != "" || final.ReviewPassed || final.ApprovedSHA != "" || final.MergeCommit != "" {
		t.Fatalf("新 HEAD 后旧候选审阅/pending 绑定必须失效: %+v", final)
	}
	if final.CodeVersion <= codeBefore {
		t.Fatalf("真实 rework 新 HEAD 应推进 CodeVersion（before=%d after=%d）", codeBefore, final.CodeVersion)
	}
	finalHead := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	if finalHead == cand1 {
		t.Fatal("rework 应产生新候选提交")
	}
	if reworkCalls.Load() != 2 {
		t.Fatalf("应自动+retry 共调用 2 次 rework Runner，实际 %d", reworkCalls.Load())
	}
}
