package engine

import (
	"strings"
	"testing"

	"coagents/internal/agent"
)

// p4d2ClaimFixture 构造只读 claim/card 判据夹具（不执行 Git）；每个用例取一份新副本避免测试间污染。
func p4d2ClaimFixture(mode, status string) (*Engine, *RunState, *SessionState, *PackageState) {
	const cand = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const runID = "run-p4d2-claim"
	const sessID = "sess-p4d2-claim"
	pkg := &PackageState{
		ID: "WP-1", Assignee: "coder.c1", Status: status, Goal: "写 A",
		Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"},
		ReviewCandidateSHA: cand, ApprovedSHA: cand, ReviewPassed: true,
		PendingDigest: "sha256:digest", PendingCandidateSHA: cand, PendingManualOnly: false,
		ReviewMember: "reviewer.main",
	}
	switch status {
	case PkgAwaitingAcceptance, PkgNeedsHuman:
		// ManualOnly 人工复核待验收：ReviewPassed=false、ApprovedSHA 空，候选由 ReviewCandidateSHA/PendingCandidateSHA 一致绑定。
		pkg.ReviewPassed = false
		pkg.ApprovedSHA = ""
		pkg.PendingManualOnly = true
	case PkgPublished:
		pkg.MergeCommit = "cccccccccccccccccccccccccccccccccccccccc"
	case PkgReviewing:
		pkg.PendingDigest = ""
		pkg.PendingCandidateSHA = ""
		pkg.ReviewPassed = false
		pkg.ApprovedSHA = ""
	}
	st := &RunState{
		ID: runID, SessionID: sessID, MaxRounds: 3,
		Repo: "/repo/coagents", MissionRef: "refs/heads/coagents/" + runID + "/mission",
		MissionDir: "/mission-worktree", BaseOID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Packages: map[string]*PackageState{"WP-1": pkg},
	}
	sess := &SessionState{
		ID: sessID, Frozen: true, RulesDigest: "sha256:rules",
		FrozenRules: agent.FrozenRules{Merge: mode},
		Bindings: map[string]MemberBinding{
			"coder.c1":      {MemberID: "coder.c1", BackendSessionID: "backend-coder.c1", Worktree: "/wt/coder.c1"},
			"reviewer.main": {MemberID: "reviewer.main", BackendSessionID: "backend-reviewer-main", Worktree: "/wt/coder.c1"},
		},
		Roles: map[string]agent.FrozenRole{
			"coder.c1":      {Member: "coder.c1", RoleID: "coder", Sandbox: agent.SandboxPolicy("workspace-write")},
			"reviewer.main": {Member: "reviewer.main", RoleID: "reviewer", Sandbox: agent.SandboxPolicy("read-only")},
		},
	}
	e := &Engine{
		runs:        map[string]*RunState{runID: st},
		sessions:    map[string]*SessionState{sessID: sess},
		reviewGates: map[string]*reviewGateState{},
	}
	return e, st, sess, pkg
}

// TestManualReworkClaimAndCardActions 固化 P4d-2 共享 claim 与卡片动作契约（纯内存、不跑 Git）：
//   - work=manual 未发布的 passed/awaiting-acceptance/needs-human 且候选字段一致、成员可写未锁、mission 上下文齐全 → enabled；
//   - published/done/其它状态/work=auto/Finished → disabled + 真实原因；
//   - 多候选字段不一致/全部缺失 → disabled（不能凭 payload/HEAD）；
//   - PendingManualRework（同包 waiting/resume-queued/rework-dispatched；或另一包待办）→ disabled + 真实原因；
//   - 同包 needs-human 是人工打回终态但允许人工处理屏障后用新 ActionID 重试：本地无硬障碍 → rework enabled；
//     成员仍锁/候选不一致/已发布等本地硬障碍 → disabled + 真实原因；merge/approve 在 PendingManualRework 任意状态恒 disabled；
//   - 成员锁/只读成员/绑定缺失/上下文缺失/已有 MergeCommit → disabled + 真实原因；
//   - approval 卡 = [approve, rework]，merge 卡 = [merge, rework]；published merge 卡仍发 rework 但恒 disabled；
//     work=auto 没有 approval/merge 卡也没有 rework 动作；review 卡仍只有 retry 动作；
//   - PendingManualRework 期间同包 merge/approve claim 均 disabled + 真实原因。
func TestManualReworkClaimAndCardActions(t *testing.T) {
	const cand = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	manualMode := "work=manual,main=manual"

	// ---- 1) enabled 场景 ----
	T := func(name string, wantEnabled bool, wantReason string, mutate func(*RunState, *SessionState, *PackageState, *Engine)) {
		t.Helper()
		mode, status := manualMode, PkgPassed
		if strings.HasPrefix(name, "awaiting-acceptance|") {
			status = PkgAwaitingAcceptance
		} else if strings.HasPrefix(name, "needs-human|") {
			status = PkgNeedsHuman
		} else if strings.HasPrefix(name, "work-auto|") {
			mode = "work=auto,main=manual"
			status = PkgPassed
			// auto 没有 pending 登记语义：以 legacy ApprovedSHA 候选构造
		}
		e, st, sess, pkg := p4d2ClaimFixture(mode, status)
		if strings.HasPrefix(name, "work-auto|") {
			pkg.PendingDigest = ""
			pkg.PendingCandidateSHA = ""
			pkg.PendingManualOnly = false
			pkg.ReviewCandidateSHA = ""
			pkg.ReviewPassed = true
			pkg.ApprovedSHA = cand
		}
		if mutate != nil {
			mutate(st, sess, pkg, e)
		}
		enabled, why := manualReworkClaim(st, sess, pkg)
		if enabled != wantEnabled {
			t.Fatalf("%s: manualReworkClaim enabled=%v（期望 %v），reason=%q", name, enabled, wantEnabled, why)
		}
		if wantEnabled && why != "" {
			t.Fatalf("%s: enabled 不应带 Reason: %q", name, why)
		}
		if !wantEnabled {
			if strings.TrimSpace(why) == "" {
				t.Fatalf("%s: disabled 必须带真实原因", name)
			}
			if wantReason != "" && !strings.Contains(why, wantReason) {
				t.Fatalf("%s: disabled 原因应含 %q，实际 %q", name, wantReason, why)
			}
		}
	}
	T("passed|gated pending consistent", true, "", nil)
	T("awaiting-acceptance|ManualOnly pending consistent", true, "", nil)
	T("needs-human|ManualOnly pending + run.NeedsHuman=true still reworkable", true, "", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		st.NeedsHuman = true
		st.Reason = "manual rework is the remedy for needs-human"
	})
	T("needs-human|gated pending ReviewPassed=true", true, "", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		pkg.PendingManualOnly = false
		pkg.ReviewPassed = true
		pkg.ApprovedSHA = cand
	})
	T("work-auto|rework only work=manual", false, "work=auto", nil)
	T("published|no fix base", false, "fix base", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		pkg.Status = PkgPublished
	})
	T("done|not reworkable", false, "不再人工打回", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		pkg.Status = PkgDone
	})
	T("pending|state not allowed", false, `当前状态 "pending" 不可人工打回`, func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		pkg.Status = PkgPending
	})
	T("running|state not allowed", false, `当前状态 "running" 不可人工打回`, func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		pkg.Status = PkgRunning
	})
	T("reviewing|state not allowed", false, `当前状态 "reviewing" 不可人工打回`, func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		pkg.Status = PkgReviewing
	})
	T("awaiting-review|state not allowed", false, `当前状态 "awaiting-review" 不可人工打回`, func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		pkg.Status = PkgAwaitingReview
	})
	T("reworking|state not allowed", false, `当前状态 "reworking" 不可人工打回`, func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		pkg.Status = PkgReworking
	})
	T("finished|run finished", false, "已结束（finished）", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		st.Finished = true
	})
	T("merge-commit|already merged", false, "MergeCommit", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		pkg.MergeCommit = "dddddddddddddddddddddddddddddddddddddddd"
	})
	T("candidate-inconsistent|fields disagree", false, "不一致", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		pkg.ApprovedSHA = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	})
	T("candidate-missing|no verified candidate", false, "没有已核验的候选", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		pkg.ReviewCandidateSHA = ""
		pkg.PendingCandidateSHA = ""
		pkg.ApprovedSHA = ""
	})
	T("candidate-bad-oid|not hex OID", false, "不是合法 commit OID", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		pkg.ReviewCandidateSHA = "not-a-sha"
		pkg.PendingCandidateSHA = ""
		pkg.ApprovedSHA = ""
	})
	T("member-locked|unproven stop lock", false, "未证实停止锁", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		mb := sess.Bindings["coder.c1"]
		mb.Locked = true
		mb.LockedStepID = "some-step"
		mb.LockReason = "取消后未证实停止"
		sess.Bindings["coder.c1"] = mb
	})
	T("member-locked-empty-reason|fallback reason", false, "成员存在未证实停止锁", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		mb := sess.Bindings["coder.c1"]
		mb.Locked = true
		sess.Bindings["coder.c1"] = mb
	})
	T("member-readonly|cannot dispatch writer", false, "只读角色", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		r := sess.Roles["coder.c1"]
		r.Sandbox = agent.SandboxPolicy("read-only")
		sess.Roles["coder.c1"] = r
	})
	T("member-missing-binding|cannot resolve", false, "无法解析人工打回成员", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		delete(sess.Bindings, "coder.c1")
	})
	T("mission-context-missing|no context", false, "缺少 mission 上下文", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		st.MissionDir = ""
	})
	// PendingManualRework 阻断：同包活动三状态 + 另一包待办。
	for _, ps := range []string{manualReworkStatusWaiting, manualReworkStatusResumeQueued, manualReworkStatusDispatched} {
		status := ps
		wantReason := "等待停止证据"
		switch status {
		case manualReworkStatusResumeQueued, manualReworkStatusDispatched:
			wantReason = "已派发续改步骤"
		}
		T("pending-manual-rework|"+status, false, wantReason, func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
			st.PendingManualRework = &PendingManualRework{
				ActionID: "action-" + status, PackageID: pkg.ID, CandidateSHA: cand, Reason: "人工原因", Actor: "local-user",
				Status: status, ResumeStepID: "manual-rework-WP-1-x", CancelledStepIDs: []string{"step-cancelled"},
				Detail: "needs-human detail: UnknownScope",
			}
		})
	}
	// I-2：同包 needs-human 终态的恢复入口不能永久 disabled——本地无硬障碍时 rework enabled（handler 仍做真实 Git/停证重验）。
	T("pending-manual-rework|needs-human local prerequisites satisfied", true, "", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		st.PendingManualRework = &PendingManualRework{
			ActionID: "action-needs-human", PackageID: pkg.ID, CandidateSHA: cand, Reason: "人工原因", Actor: "local-user",
			Status: manualReworkStatusNeedsHuman, Detail: "步骤 X 已 Abandoned，绝不 resume", CancelledStepIDs: []string{"step-cancelled"},
		}
	})
	T("pending-manual-rework|other package", false, "另一工作包", func(st *RunState, sess *SessionState, pkg *PackageState, e *Engine) {
		st.PendingManualRework = &PendingManualRework{ActionID: "a-other", PackageID: "WP-2", CandidateSHA: cand, Status: manualReworkStatusWaiting}
	})

	// ---- 2) 卡片动作形状/claims ----
	// 2a) PkgPassed + 有效 pending：merge 卡 = merge+rework；两动作均 enabled（无 Reason）。
	{
		e, _, _, _ := p4d2ClaimFixture(manualMode, PkgPassed)
		cards := e.buildCards()
		assertCardsClaimsP4b(t, cards)
		merge, ok := cardByKind(cards, CardKindMerge)
		if !ok {
			t.Fatalf("PkgPassed+pending 应发 merge 卡: %v", cardIDs(cards))
		}
		if a := manualCardPrimaryAction(t, merge); !a.Enabled || a.Reason != "" || a.CommandKind != CmdPackageMerge || !a.Dangerous {
			t.Fatalf("merge 主动作应 enabled 无 Reason: %+v", a)
		}
		if rw := manualCardReworkAction(t, merge); !rw.Enabled || rw.Reason != "" || rw.CommandKind != CmdManualRework || rw.Label != "人工打回" || !rw.Dangerous {
			t.Fatalf("merge 卡 rework 应 enabled/无 Reason/dangerous manual.rework: %+v", rw)
		}
		if _, ok := cardByKind(cards, CardKindApproval); ok {
			t.Fatal("passed 包不得同时发 approval")
		}
	}
	// 2b) PkgReviewing + 已核验候选：approval 卡 = approve+rework；approve enabled；rework disabled + 真实 reviewing 状态原因。
	{
		e, _, _, _ := p4d2ClaimFixture(manualMode, PkgReviewing)
		cards := e.buildCards()
		assertCardsClaimsP4b(t, cards)
		approval, ok := cardByKind(cards, CardKindApproval)
		if !ok {
			t.Fatalf("reviewing+候选 应发 approval 卡: %v", cardIDs(cards))
		}
		if a := manualCardPrimaryAction(t, approval); !a.Enabled || a.Action != CardActionApprove || a.CommandKind != CmdManualApprove || !a.Dangerous || a.Label != "人工复核放行" {
			t.Fatalf("approval 主动作应为 enabled 的 approve: %+v", a)
		}
		if rw := manualCardReworkAction(t, approval); rw.Enabled || !strings.Contains(rw.Reason, "reviewing") || rw.CommandKind != CmdManualRework || !rw.Dangerous {
			t.Fatalf("reviewing approval 卡 rework 必 disabled + 真实原因（允许状态不含 reviewing）: %+v", rw)
		}
		if _, ok := cardByKind(cards, CardKindMerge); ok {
			t.Fatal("reviewing 不得发 merge 卡")
		}
	}
	// 2c) PkgNeedsHuman + ReviewCandidateSHA（无 pending）：approval 卡 approve+rework 均 enabled（人工打回可在 needs-human 发起）。
	{
		e, st, sess, pkg := p4d2ClaimFixture(manualMode, PkgNeedsHuman)
		pkg.PendingDigest = ""
		pkg.PendingCandidateSHA = ""
		pkg.PendingManualOnly = false
		pkg.ReviewPassed = false
		pkg.ApprovedSHA = ""
		st.NeedsHuman = true
		st.Reason = pkg.Reason
		if enabled, why := manualReworkClaim(st, sess, pkg); !enabled {
			t.Fatalf("needs-human 无 pending 应可人工打回: %q", why)
		}
		cards := e.buildCards()
		approval, ok := cardByKind(cards, CardKindApproval)
		if !ok {
			t.Fatalf("needs-human+候选应发 approval 卡: %v", cardIDs(cards))
		}
		if ap := manualCardPrimaryAction(t, approval); !ap.Enabled {
			t.Fatalf("无 blocker 的 needs-human approve 应 enabled: %+v", ap)
		}
		if rw := manualCardReworkAction(t, approval); !rw.Enabled {
			t.Fatalf("needs-human approval 卡 rework 应 enabled: %+v", rw)
		}
	}
	// 2d) PendingManualRework waiting + PkgNeedsHuman + 已登记 pending：merge 卡发但 merge/rework 均 disabled + 真实人工打回原因；
	//     approval 被 merge 卡互斥抑制。
	{
		e, st, _, pkg := p4d2ClaimFixture(manualMode, PkgNeedsHuman)
		st.PendingManualRework = &PendingManualRework{ActionID: "a-wait", PackageID: pkg.ID, CandidateSHA: cand, Reason: "原因", Actor: "local-user",
			Status: manualReworkStatusWaiting, CancelledStepIDs: []string{"rework-WP-1-r1-1"}}
		cards := e.buildCards()
		assertCardsClaimsP4b(t, cards)
		merge, ok := cardByKind(cards, CardKindMerge)
		if !ok {
			t.Fatalf("PendingManualRework 期间已登记 pending 的包仍应发 merge 卡（disabled 真实原因）: %v", cardIDs(cards))
		}
		if a := manualCardPrimaryAction(t, merge); a.Enabled || !strings.Contains(a.Reason, "人工打回") || !strings.Contains(a.Reason, "等待停止证据") {
			t.Fatalf("PendingManualRework 期间 merge 必须 disabled + 真实 artificial reason: %+v", a)
		}
		if rw := manualCardReworkAction(t, merge); rw.Enabled || !strings.Contains(rw.Reason, "等待停止证据") {
			t.Fatalf("PendingManualRework 期间 rework 必须 disabled + 等待原因: %+v", rw)
		}
		if enabled, why := mergeActionClaim(st, pkg, GateProgress{}); enabled || !strings.Contains(why, "等待停止证据") {
			t.Fatalf("mergeActionClaim 必须 disabled + 等待原因: enabled=%v why=%q", enabled, why)
		}
		if enabled, why := approvalActionClaim(st, pkg, GateProgress{}); enabled || !strings.Contains(why, "等待停止证据") {
			t.Fatalf("approvalActionClaim 必须 disabled + 等待原因: enabled=%v why=%q", enabled, why)
		}
		if _, ok := cardByKind(cards, CardKindApproval); ok {
			t.Fatal("已发 merge 卡的 PendingManualRework 包不得同时发 approval")
		}
	}
	// 2e) PendingManualRework waiting + PkgNeedsHuman + 无 pending 字段：approval 卡发，approve/rework 均 disabled + 真实人工打回原因。
	{
		e, st, _, pkg := p4d2ClaimFixture(manualMode, PkgNeedsHuman)
		pkg.PendingDigest = ""
		pkg.PendingCandidateSHA = ""
		pkg.PendingManualOnly = false
		pkg.ReviewPassed = false
		pkg.ApprovedSHA = ""
		st.NeedsHuman = true
		st.Reason = pkg.Reason
		st.PendingManualRework = &PendingManualRework{ActionID: "a-wait-noharm", PackageID: pkg.ID, CandidateSHA: cand, Reason: "原因", Actor: "local-user",
			Status: manualReworkStatusWaiting, CancelledStepIDs: []string{"step-x"}}
		cards := e.buildCards()
		assertCardsClaimsP4b(t, cards)
		approval, ok := cardByKind(cards, CardKindApproval)
		if !ok {
			t.Fatalf("needs-human + 候选 + PendingManualRework 应发 approval 卡: %v", cardIDs(cards))
		}
		if ap := manualCardPrimaryAction(t, approval); ap.Enabled || !strings.Contains(ap.Reason, "人工打回") || !strings.Contains(ap.Reason, "等待停止证据") {
			t.Fatalf("PendingManualRework 期间 approve 必须 disabled + 真实原因: %+v", ap)
		}
		if rw := manualCardReworkAction(t, approval); rw.Enabled || !strings.Contains(rw.Reason, "等待停止证据") {
			t.Fatalf("PendingManualRework 期间 rework 必须 disabled + 等待原因: %+v", rw)
		}
	}
	// 2f) PendingManualRework needs-human + 真实本地不可逆屏障（Abandoned/Abandonment，J-3）：
	//     rework 必须 disabled + 真实“已放弃等待/不是停止证明/needs-human”原因（本地必败，不再让按钮替用户替换 pending/写新事件）；
	//     merge 主 claim 与 approve 在 PendingManualRework 任意状态仍必须 disabled + needs-human Detail 真实原因；
	//     已登记 pending 字段时 merge 卡存在（与 disabled rework 共存），approval 被 merge 卡互斥抑制。
	{
		e, st, _, pkg := p4d2ClaimFixture(manualMode, PkgNeedsHuman)
		const abStepID = "rework-WP-1-r1-1"
		st.Steps = map[string]*Step{abStepID: {
			StepSpec: StepSpec{ID: abStepID, WorkPackageID: pkg.ID, MemberID: "coder.c1", Kind: StepKindRework},
			Status:   StepAbandoned, WriteState: WriteUnknown, StartedAt: nowUTC(),
		}}
		st.StepOrder = []string{abStepID}
		st.Abandonments = []Abandonment{{StepID: abStepID, Reason: "用户放弃等待停止", Actor: "local-user", Confirmed: true, Time: nowUTC()}}
		st.PendingManualRework = &PendingManualRework{ActionID: "a-needs", PackageID: pkg.ID, CandidateSHA: cand, Reason: "原因", Actor: "local-user",
			Status: manualReworkStatusNeedsHuman, Detail: "步骤 X 已 Abandoned，绝不 resume", CancelledStepIDs: []string{abStepID}}
		if enabled, why := manualReworkClaim(st, e.sessions[st.SessionID], pkg); enabled || !strings.Contains(why, "Abandonment") ||
			!strings.Contains(why, "放弃等待") || !strings.Contains(why, "绝不 resume") || !strings.Contains(why, "needs-human") {
			t.Fatalf("J-3：needs-human 待办 + Abandoned 不可逆屏障时 rework claim 必须 disabled + 真实原因: enabled=%v why=%q", enabled, why)
		}
		cards := e.buildCards()
		merge, ok := cardByKind(cards, CardKindMerge)
		if !ok {
			t.Fatalf("needs-human PendingManualRework + pending 字段应发 merge 卡: %v", cardIDs(cards))
		}
		if rw := manualCardReworkAction(t, merge); rw.Enabled || !strings.Contains(rw.Reason, "Abandonment") || !strings.Contains(rw.Reason, "放弃等待") ||
			!strings.Contains(rw.Reason, "needs-human") || rw.CommandKind != CmdManualRework || !rw.Dangerous {
			t.Fatalf("J-3：needs-human 待办 + Abandoned 不可逆屏障时 rework 必须 disabled + 真实原因: %+v", rw)
		}
		if a := manualCardPrimaryAction(t, merge); a.Enabled || !strings.Contains(a.Reason, "Abandoned") {
			t.Fatalf("needs-human 待办 merge 必须 disabled + Detail: %+v", a)
		}
		if enabled, why := approvalActionClaim(st, pkg, GateProgress{}); enabled || !strings.Contains(why, "Abandoned") {
			t.Fatalf("needs-human 待办 approval 必须 disabled + Detail: enabled=%v why=%q", enabled, why)
		}
		if _, ok := cardByKind(cards, CardKindApproval); ok {
			t.Fatal("已发 merge 卡时不得同时发 approval")
		}
		assertCardsClaimsP4b(t, cards)
	}
	// 2f-1) needs-human 待办但成员仍被未证实停止锁住：本地硬障碍 → rework disabled + 真实锁原因；解锁后恢复 enabled。
	{
		e, st, sess, pkg := p4d2ClaimFixture(manualMode, PkgNeedsHuman)
		st.PendingManualRework = &PendingManualRework{ActionID: "a-needs-locked", PackageID: pkg.ID, CandidateSHA: cand, Reason: "原因", Actor: "local-user",
			Status: manualReworkStatusNeedsHuman, Detail: "取消后未证实停止：缺少 stop facts"}
		mb := sess.Bindings["coder.c1"]
		mb.Locked = true
		mb.LockedStepID = "rework-WP-1-r1-1"
		mb.LockReason = "取消后未证实停止"
		sess.Bindings["coder.c1"] = mb
		cards := e.buildCards()
		assertCardsClaimsP4b(t, cards)
		merge, ok := cardByKind(cards, CardKindMerge)
		if !ok {
			t.Fatalf("needs-human 待办 + 已登记 pending 字段应发 merge 卡: %v", cardIDs(cards))
		}
		if rw := manualCardReworkAction(t, merge); rw.Enabled || !strings.Contains(rw.Reason, "未证实停止锁") || !strings.Contains(rw.Reason, "取消后未证实停止") {
			t.Fatalf("成员锁未解除时 rework 必须 disabled + 真实锁原因: %+v", rw)
		}
		if a := manualCardPrimaryAction(t, merge); a.Enabled || !strings.Contains(a.Reason, "needs-human") {
			t.Fatalf("成员锁未解除时 merge 仍必须 disabled + needs-human 原因: %+v", a)
		}
		// barrier 解除（成员锁清除）后：本地判据全部满足 → 卡片 rework 变为 enabled（新 ActionID 恢复入口）。
		mb.Locked = false
		mb.LockedStepID = ""
		mb.LockReason = ""
		sess.Bindings["coder.c1"] = mb
		cardsAfter := e.buildCards()
		assertCardsClaimsP4b(t, cardsAfter)
		mergeAfter, ok := cardByKind(cardsAfter, CardKindMerge)
		if !ok {
			t.Fatalf("解锁后应仍发 merge 卡: %v", cardIDs(cardsAfter))
		}
		if rw := manualCardReworkAction(t, mergeAfter); !rw.Enabled || rw.Reason != "" {
			t.Fatalf("成员锁解除后 needs-human 待办 rework 必须 enabled: %+v", rw)
		}
		if a := manualCardPrimaryAction(t, mergeAfter); a.Enabled {
			t.Fatalf("解锁后 PendingManualRework 期间 merge 仍必须 disabled: %+v", a)
		}
	}
	// 2f-2) needs-human 待办且续改派发已清空全部 Engine 候选字段（仅 PendingManualRework.CandidateSHA 保留）：
	//      approval 卡必须回退展示 pending 候选作为 rework 恢复入口；approve 仍因 needs-human 待办 disabled。
	{
		e, st, _, pkg := p4d2ClaimFixture(manualMode, PkgNeedsHuman)
		pkg.ReviewCandidateSHA = ""
		pkg.ApprovedSHA = ""
		pkg.PendingDigest = ""
		pkg.PendingCandidateSHA = ""
		pkg.PendingManualOnly = false
		pkg.ReviewPassed = false
		st.NeedsHuman = true
		st.Reason = "人工打回无法继续：人工打回续改步骤启动失败：injected"
		st.PendingManualRework = &PendingManualRework{ActionID: "a-needs-cleared", PackageID: pkg.ID, CandidateSHA: cand, Reason: "原因", Actor: "local-user",
			Status: manualReworkStatusNeedsHuman, Detail: "人工打回续改步骤 manual-rework-WP-1-x 启动失败：injected"}
		cards := e.buildCards()
		assertCardsClaimsP4b(t, cards)
		if _, ok := cardByKind(cards, CardKindMerge); ok {
			t.Fatal("无 pending 字段的 needs-human 待办不应发 merge 卡（走 approval 恢复入口）")
		}
		approval, ok := cardByKind(cards, CardKindApproval)
		if !ok {
			t.Fatalf("needs-human 待办 + 仅 pending.CandidateSHA 时应发 approval 卡作为恢复入口: %v", cardIDs(cards))
		}
		if approval.Approval == nil || approval.Approval.CandidateSHA != cand || !strings.Contains(approval.ID, cand) {
			t.Fatalf("approval 卡候选必须回退到同包 PendingManualRework.CandidateSHA: %+v", approval)
		}
		if !strings.Contains(approval.Summary, "needs-human") || !strings.Contains(approval.Summary, "旧候选/旧待验收绑定已失效") {
			t.Fatalf("needs-human 待办 approval 摘要应如实描述恢复条件: %q", approval.Summary)
		}
		if ap := manualCardPrimaryAction(t, approval); ap.Enabled || !strings.Contains(ap.Reason, "needs-human") {
			t.Fatalf("needs-human 待办 approve 必须 disabled + 真实原因: %+v", ap)
		}
		if rw := manualCardReworkAction(t, approval); !rw.Enabled || rw.Reason != "" {
			t.Fatalf("needs-human 待办 approval 卡 rework 应 enabled（新 ActionID 恢复入口）: %+v", rw)
		}
	}
	// 2f-3) M-2：ManualOnly AwaitingAcceptance waiting（已清 Pending*）→ merge 卡仍展示 pending.CandidateSHA、
	//      如实说明「人工打回等待停止证据；旧待验收候选已失效」；merge/rework 均 disabled + 等待原因，不误述为通过。
	{
		e, st, _, pkg := p4d2ClaimFixture(manualMode, PkgAwaitingAcceptance)
		pkg.PendingDigest = ""
		pkg.PendingCandidateSHA = ""
		pkg.PendingManualOnly = false
		pkg.ReviewPassed = false
		pkg.ApprovedSHA = ""
		st.NeedsHuman = true
		st.Reason = "人工打回等待停止证据"
		st.PendingManualRework = &PendingManualRework{ActionID: "a-wait-accept", PackageID: pkg.ID, CandidateSHA: cand, Reason: "原因", Actor: "local-user",
			Status: manualReworkStatusWaiting, CancelledStepIDs: []string{"rework-WP-1-r1-1"}}
		cards := e.buildCards()
		assertCardsClaimsP4b(t, cards)
		if _, ok := cardByKind(cards, CardKindApproval); ok {
			t.Fatal("awaiting-acceptance 不得发 approval 卡")
		}
		merge, ok := cardByKind(cards, CardKindMerge)
		if !ok {
			t.Fatalf("ManualOnly AwaitingAcceptance waiting 应发 merge 卡（disabled + 真实人工打回原因）: %v", cardIDs(cards))
		}
		if merge.Merge == nil {
			t.Fatal("merge 卡缺少 Merge 详情")
		}
		if merge.Merge.CandidateSHA != cand || merge.Merge.Pending || merge.Merge.ExpectedDigest != "" || merge.Merge.ManualOnly {
			t.Fatalf("waiting merge 卡候选/字段不符（候选应回退 pending.CandidateSHA、不得仍声称已登记 pending/ManualOnly）: %+v", merge.Merge)
		}
		for _, want := range []string{"人工打回", "等待停止证据", "旧待验收候选已失效"} {
			if !strings.Contains(merge.Summary, want) {
				t.Fatalf("waiting merge 卡摘要应含 %q（不得回退误述审查通过）: %q", want, merge.Summary)
			}
		}
		if a := manualCardPrimaryAction(t, merge); a.Enabled || !strings.Contains(a.Reason, "等待停止证据") {
			t.Fatalf("waiting merge 必须 disabled + 等待原因: %+v", a)
		}
		if rw := manualCardReworkAction(t, merge); rw.Enabled || !strings.Contains(rw.Reason, "等待停止证据") {
			t.Fatalf("waiting rework 必须 disabled + 等待原因: %+v", rw)
		}
	}
	// 2f-4) J-3 不过度禁用：needs-human + queued 续改被 DisableAutoResumeQueued 转 interrupted（StartedAt=0，从未启动）
	//       + 成员未锁 → 可恢复，rework 仍 enabled（I-2 恢复闭环不丢）。
	{
		e, st, _, pkg := p4d2ClaimFixture(manualMode, PkgNeedsHuman)
		const queuedResumeID = "manual-rework-WP-1-queued"
		st.Steps = map[string]*Step{queuedResumeID: {
			StepSpec: StepSpec{ID: queuedResumeID, WorkPackageID: pkg.ID, MemberID: "coder.c1", Kind: StepKindResume},
			Status:   StepInterrupted, WriteState: WriteUnknown, // StartedAt 零：从未启动，无 Runner/副作用
		}}
		st.StepOrder = []string{queuedResumeID}
		pkg.ReviewCandidateSHA = ""
		pkg.ApprovedSHA = ""
		pkg.PendingDigest = ""
		pkg.PendingCandidateSHA = ""
		pkg.PendingManualOnly = false
		pkg.ReviewPassed = false
		st.NeedsHuman = true
		st.Reason = "人工打回无法继续：人工打回续改步骤 manual-rework-WP-1-queued 从未启动（queued 被转为 interrupted…）"
		st.PendingManualRework = &PendingManualRework{ActionID: "a-needs-queued", PackageID: pkg.ID, CandidateSHA: cand, Reason: "原因", Actor: "local-user",
			Status: manualReworkStatusNeedsHuman, Detail: "人工打回续改步骤 manual-rework-WP-1-queued 从未启动（queued 被转为 interrupted…）；不自动重派，需人工复核后用新动作重试"}
		if enabled, why := manualReworkClaim(st, e.sessions[st.SessionID], pkg); !enabled || why != "" {
			t.Fatalf("J-3：queued 续改 interrupted(StartedAt=0) 属可恢复 needs-human，rework claim 必须 enabled: enabled=%v why=%q", enabled, why)
		}
		cards := e.buildCards()
		assertCardsClaimsP4b(t, cards)
		approval, ok := cardByKind(cards, CardKindApproval)
		if !ok {
			t.Fatalf("queued interrupted 可恢复 needs-human 应发 approval 卡: %v", cardIDs(cards))
		}
		if approval.Approval == nil || approval.Approval.CandidateSHA != cand {
			t.Fatalf("approval 卡候选应回退 pending.CandidateSHA: %+v", approval.Approval)
		}
		if rw := manualCardReworkAction(t, approval); !rw.Enabled || rw.Reason != "" {
			t.Fatalf("J-3：queued interrupted(StartedAt=0) 可恢复 needs-human 的 rework 必须 enabled: %+v", rw)
		}
	}
	// 2f-5) J-3 不过度禁用：needs-human + launch 失败的续改步骤 StepNeedsHuman/WriteNone（StartedAt 非零）
	//       + 成员未锁 → 可恢复，rework 仍 enabled。
	{
		e, st, _, pkg := p4d2ClaimFixture(manualMode, PkgNeedsHuman)
		const failedResumeID = "manual-rework-WP-1-launchfail"
		st.Steps = map[string]*Step{failedResumeID: {
			StepSpec: StepSpec{ID: failedResumeID, WorkPackageID: pkg.ID, MemberID: "coder.c1", Kind: StepKindResume},
			Status:   StepNeedsHuman, WriteState: WriteNone, StartedAt: nowUTC(), Err: "人工打回续改步骤未能启动: injected",
		}}
		st.StepOrder = []string{failedResumeID}
		pkg.ReviewCandidateSHA = ""
		pkg.ApprovedSHA = ""
		pkg.PendingDigest = ""
		pkg.PendingCandidateSHA = ""
		pkg.PendingManualOnly = false
		pkg.ReviewPassed = false
		st.NeedsHuman = true
		st.Reason = "人工打回无法继续：人工打回续改步骤 manual-rework-WP-1-launchfail 启动失败：injected"
		st.PendingManualRework = &PendingManualRework{ActionID: "a-needs-launchfail", PackageID: pkg.ID, CandidateSHA: cand, Reason: "原因", Actor: "local-user",
			Status: manualReworkStatusNeedsHuman, ResumeStepID: failedResumeID, Detail: "人工打回续改步骤 manual-rework-WP-1-launchfail 启动失败：injected"}
		if enabled, why := manualReworkClaim(st, e.sessions[st.SessionID], pkg); !enabled || why != "" {
			t.Fatalf("J-3：launch-failed StepNeedsHuman/WriteNone 属可恢复 needs-human，rework claim 必须 enabled: enabled=%v why=%q", enabled, why)
		}
		cards := e.buildCards()
		assertCardsClaimsP4b(t, cards)
		approval, ok := cardByKind(cards, CardKindApproval)
		if !ok {
			t.Fatalf("launch-failed 可恢复 needs-human 应发 approval 卡: %v", cardIDs(cards))
		}
		if rw := manualCardReworkAction(t, approval); !rw.Enabled || rw.Reason != "" {
			t.Fatalf("J-3：launch-failed 可恢复 needs-human 的 rework 必须 enabled: %+v", rw)
		}
	}
	// 2f-6) J-3 不可逆屏障之三：已取消/待证步骤曾启动且 WriteState != none → rework disabled + 真实写状态原因。
	{
		e, st, _, pkg := p4d2ClaimFixture(manualMode, PkgNeedsHuman)
		const cancelledID = "rework-WP-1-r1-9"
		st.Steps = map[string]*Step{cancelledID: {
			StepSpec: StepSpec{ID: cancelledID, WorkPackageID: pkg.ID, MemberID: "coder.c1", Kind: StepKindRework},
			Status:   StepCancelled, WriteState: WriteUnknown, StartedAt: nowUTC(), CancelRequested: true,
		}}
		st.StepOrder = []string{cancelledID}
		pkg.ReviewCandidateSHA = ""
		pkg.ApprovedSHA = ""
		pkg.PendingDigest = ""
		pkg.PendingCandidateSHA = ""
		pkg.PendingManualOnly = false
		pkg.ReviewPassed = false
		st.NeedsHuman = true
		st.Reason = "人工打回无法继续：步骤 rework-WP-1-r1-9 已取消但写入状态为 unknown"
		st.PendingManualRework = &PendingManualRework{ActionID: "a-needs-unknownwrite", PackageID: pkg.ID, CandidateSHA: cand, Reason: "原因", Actor: "local-user",
			Status: manualReworkStatusNeedsHuman, CancelledStepIDs: []string{cancelledID}, Detail: "步骤 rework-WP-1-r1-9 已取消但写入状态为 unknown"}
		if enabled, why := manualReworkClaim(st, e.sessions[st.SessionID], pkg); enabled || !strings.Contains(why, "写入状态") || !strings.Contains(why, "非 none") {
			t.Fatalf("J-3：已取消步骤 WriteState!=none 不可逆屏障时 rework claim 必须 disabled + 真实写状态: enabled=%v why=%q", enabled, why)
		}
		cards := e.buildCards()
		assertCardsClaimsP4b(t, cards)
		approval, ok := cardByKind(cards, CardKindApproval)
		if !ok {
			t.Fatalf("needs-human + 待证 WriteUnknown 应发 approval 卡（disabled rework）: %v", cardIDs(cards))
		}
		if rw := manualCardReworkAction(t, approval); rw.Enabled || !strings.Contains(rw.Reason, "写入状态") || !strings.Contains(rw.Reason, "unknown") {
			t.Fatalf("J-3：WriteState!=none 的取消步骤 rework 必须 disabled + 真实写状态: %+v", rw)
		}
	}
	// 2f-7) J-3 不可逆屏障之二：StartedAt≠0 的 interrupted（曾启动，停止未证实）→ rework disabled + 真实原因。
	{
		e, st, _, pkg := p4d2ClaimFixture(manualMode, PkgNeedsHuman)
		const interruptedID = "rework-WP-1-r1-7"
		st.Steps = map[string]*Step{interruptedID: {
			StepSpec: StepSpec{ID: interruptedID, WorkPackageID: pkg.ID, MemberID: "coder.c1", Kind: StepKindRework},
			Status:   StepInterrupted, WriteState: WriteUnknown, StartedAt: nowUTC(),
		}}
		st.StepOrder = []string{interruptedID}
		st.NeedsHuman = true
		st.Reason = "人工打回无法继续：步骤 rework-WP-1-r1-7 因重启/恢复为 interrupted，停止未证实"
		st.PendingManualRework = &PendingManualRework{ActionID: "a-needs-interrupted", PackageID: pkg.ID, CandidateSHA: cand, Reason: "原因", Actor: "local-user",
			Status: manualReworkStatusNeedsHuman, Detail: "步骤 rework-WP-1-r1-7 因重启/恢复为 interrupted，停止未证实"}
		if enabled, why := manualReworkClaim(st, e.sessions[st.SessionID], pkg); enabled || !strings.Contains(why, "interrupted") || !strings.Contains(why, "停止未证实") {
			t.Fatalf("J-3：StartedAt≠0 interrupted 不可逆屏障时 rework claim 必须 disabled + 真实原因: enabled=%v why=%q", enabled, why)
		}
		cards := e.buildCards()
		assertCardsClaimsP4b(t, cards)
		merge, ok := cardByKind(cards, CardKindMerge)
		if !ok {
			t.Fatalf("fixture 有 pending 字段时应发 merge 卡: %v", cardIDs(cards))
		}
		if rw := manualCardReworkAction(t, merge); rw.Enabled || !strings.Contains(rw.Reason, "interrupted") {
			t.Fatalf("J-3：StartedAt≠0 interrupted 的 rework 必须 disabled + 真实原因: %+v", rw)
		}
	}
	// 2g) published merge 卡：仍声明 [merge, rework]；merge/rework 都 disabled + 真实已发布/无 fix base 原因。
	{
		e, _, _, _ := p4d2ClaimFixture(manualMode, PkgPublished)
		cards := e.buildCards()
		assertCardsClaimsP4b(t, cards)
		merge, ok := cardByKind(cards, CardKindMerge)
		if !ok || merge.Merge == nil || !merge.Merge.Published {
			t.Fatalf("published 应发只读 merge 卡: %v", cardIDs(cards))
		}
		if a := manualCardPrimaryAction(t, merge); a.Enabled || !strings.Contains(a.Reason, "已发布") {
			t.Fatalf("published merge 主动作必须 disabled + 已发布原因: %+v", a)
		}
		if rw := manualCardReworkAction(t, merge); rw.Enabled || !strings.Contains(rw.Reason, "已发布") || !strings.Contains(rw.Reason, "fix base") || !strings.Contains(rw.Reason, "FixFiles") {
			t.Fatalf("published merge 卡 rework 必须 disabled + 已发布/无 fix base 真实原因: %+v", rw)
		}
		if enabled, why := manualReworkClaimFromEngine(e); enabled || !strings.Contains(why, "已发布") {
			t.Fatalf("published 的 manualReworkClaim 必须 disabled: enabled=%v why=%q", enabled, why)
		}
	}
	// 2h) work=auto：没有任何 approval/merge 人工卡/ rework 动作；review 卡仍只有唯一 retry 动作（P4d-1 不回归）。
	{
		e, st, sess, _ := p4d2ClaimFixture("work=auto,main=manual", PkgPassed)
		st.NeedsHuman = false
		cards := e.buildCards()
		for _, c := range cards {
			if c.Kind == CardKindApproval || c.Kind == CardKindMerge {
				t.Fatalf("work=auto 不得发 approval/merge 人工卡: %+v", c)
			}
			for _, a := range c.Actions {
				if a.Action == CardActionRework || a.CommandKind == CmdManualRework {
					t.Fatalf("work=auto 任何卡都不得声明 rework/manual.rework: %+v", c)
				}
			}
		}
		if enabled, why := manualReworkClaim(st, sess, st.Packages["WP-1"]); enabled || !strings.Contains(why, "work=auto") {
			t.Fatalf("work=auto manualReworkClaim 必须 disabled: enabled=%v why=%q", enabled, why)
		}
		assertCardsClaimsP4b(t, cards)
	}
}

// manualReworkClaimFromEngine 用 fixture 引擎内的 run/session/pkg 调共享 claim（避免测试里反复构造指针）。
func manualReworkClaimFromEngine(e *Engine) (bool, string) {
	for _, st := range e.runs {
		sess := e.sessions[st.SessionID]
		for _, pkg := range st.Packages {
			return manualReworkClaim(st, sess, pkg)
		}
	}
	return false, "no fixture"
}
