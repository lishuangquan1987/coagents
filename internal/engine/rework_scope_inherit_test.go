package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
)

// 回归真实 E2E3：写者完成后写域预留按设计保留到合并/发布；自动 rework 若新建 IntentID，
// 工具级 ScopeManager.Admit 会因与旧预留写键重叠而拒绝每次写/outbox 调用（canAdmit 已豁免同成员
// 下一写者，但 Admit 只认 req.IntentID 自身预留）。修复让同包同成员同 worktree 的 rework/resume
// 沿用初始写者的活跃预留；以下测试用真实 ScopeManager 验证修复前阻断、修复后真正被 Admit 放行。

func newWriterScopeFixture(t *testing.T) (e *Engine, st *RunState, initial *Step, writeKey agent.DomainKey) {
	t.Helper()
	sm, err := NewScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	e = &Engine{scopes: sm}
	repo := t.TempDir()
	wt := filepath.Join(repo, ".coagents", "worktrees", "run-r", "coder.c1")
	st = &RunState{ID: "run-r", SessionID: "sess-r", Repo: repo, Cwd: repo}
	identity := canonicalRepoIdentity(st)
	writeKey = agent.DomainKey{Kind: "path", Identity: identity, Resource: "src/a.txt"}
	initialPlan := agent.ActionPlan{ID: "ap-init", MemberID: "coder.c1", WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{writeKey}}}
	initial = &Step{
		StepSpec: StepSpec{
			ID: "step-pkg-WP-1-3", RunID: st.ID, WorkPackageID: "WP-1", MemberID: "coder.c1", Kind: StepKindInitial,
			Worktree: wt, Cwd: wt, OutboxOwns: []string{"outbox/report.md"}, ActionPlan: initialPlan,
		},
		Status: StepDone, WriteState: WriteWritten,
	}
	st.Steps = map[string]*Step{initial.ID: initial}
	st.StepOrder = []string{initial.ID}
	st.Packages = map[string]*PackageState{"WP-1": {ID: "WP-1", Owns: []string{"src/a.txt"}, Status: PkgReworking}}
	if err := e.reserveScopeTombstone(st, initial); err != nil {
		t.Fatalf("reserve initial writer scope: %v", err)
	}
	return e, st, initial, writeKey
}

func newWriterContinuationStep(st *RunState, id, kind string, keys []agent.DomainKey) *Step {
	return &Step{
		StepSpec: StepSpec{
			ID: id, RunID: st.ID, WorkPackageID: "WP-1", MemberID: "coder.c1", Kind: kind,
			Worktree: st.Steps[st.StepOrder[0]].Worktree, Cwd: st.Steps[st.StepOrder[0]].Cwd,
			OutboxOwns: []string{"outbox/report.md"},
			ActionPlan: agent.ActionPlan{ID: "ap-" + id, MemberID: "coder.c1", WriteKeys: agent.DomainSet{Complete: true, Keys: keys}},
		},
		Status: StepQueued,
	}
}

func TestNewReworkIntentWithoutInheritanceIsBlockedByOldWriterReservation(t *testing.T) {
	e, st, initial, writeKey := newWriterScopeFixture(t)
	control := newWriterContinuationStep(st, "rework-WP-1-r1-control", StepKindRework, []agent.DomainKey{writeKey})
	if err := e.reserveScopeTombstone(st, control); err != nil {
		t.Fatalf("control new intent reserve: %v", err)
	}
	controlIntent := scopeIntentID(control)
	if controlIntent == scopeIntentID(initial) {
		t.Fatalf("control must use a fresh IntentID, got %q", controlIntent)
	}
	rev := uint64(1)
	if ts, ok, err := e.scopes.Tombstone(controlIntent); err != nil || !ok {
		t.Fatalf("control tombstone missing: ok=%v err=%v", ok, err)
	} else {
		rev = ts.Revision
	}
	dec := e.scopes.Admit(ScopeRequest{
		IntentID: controlIntent, ScopeRevision: rev, Member: "coder.c1", RunID: st.ID,
		Kind: "tool", ToolName: "write", Plan: control.ActionPlan,
		Write: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{writeKey}}, Frozen: ScopePermission{Sandbox: "workspace-write"},
	})
	if dec.Allowed {
		t.Fatalf("control without inheritance must be blocked by old writer reservation: %+v", dec)
	}
	if !strings.Contains(strings.Join(dec.Reasons, " | "), scopeIntentID(initial)) || !strings.Contains(strings.Join(dec.Reasons, " | "), "未释放写域重叠") {
		t.Fatalf("block reason must name the old writer reservation: %+v", dec)
	}
}

func TestWriterContinuationInheritsActiveReservationAndAdmitsWritesAndOutbox(t *testing.T) {
	for _, kind := range []string{StepKindRework, StepKindResume} {
		t.Run(kind, func(t *testing.T) {
			e, st, initial, writeKey := newWriterScopeFixture(t)
			rework := newWriterContinuationStep(st, "rework-WP-1-r1-1", kind, []agent.DomainKey{writeKey})
			freshIntent := scopeIntentID(rework)
			e.inheritWriterScopeIntent(st, rework)
			if rework.ScopeIntentID != scopeIntentID(initial) {
				t.Fatalf("%s must inherit initial writer IntentID %q, got %q", kind, scopeIntentID(initial), rework.ScopeIntentID)
			}
			if _, ok, err := e.scopes.Tombstone(freshIntent); err != nil || ok {
				t.Fatalf("inherited %s must not create a separate fresh tombstone %q: ok=%v err=%v", kind, freshIntent, ok, err)
			}
			if err := e.reserveScopeTombstone(st, rework); err != nil {
				t.Fatalf("reserving inherited %s scope must be a no-op success: %v", kind, err)
			}
			ts, ok, err := e.scopes.Tombstone(rework.ScopeIntentID)
			if err != nil || !ok || ts.Phase == ScopePhaseSettled || ts.Phase == ScopePhaseAbandoned || ts.Phase == ScopePhaseCancelling {
				t.Fatalf("inherited scope tombstone must stay active: ok=%v err=%v ts=%+v", ok, err, ts)
			}
			keys := append([]agent.DomainKey{writeKey}, outboxDomainKeys(st, rework)...)
			if len(keys) < 2 {
				t.Fatalf("expected write key plus outbox key, got %+v", keys)
			}
			dec := e.scopes.Admit(ScopeRequest{
				IntentID: rework.ScopeIntentID, ScopeRevision: ts.Revision, Member: "coder.c1", RunID: st.ID,
				Kind: "tool", ToolName: "write", Plan: rework.ActionPlan,
				Write: agent.DomainSet{Complete: true, Keys: keys}, Frozen: ScopePermission{Sandbox: "workspace-write"},
			})
			if !dec.Allowed {
				t.Fatalf("%s writes/outbox under inherited reservation must be admitted: %+v", kind, dec)
			}
		})
	}
}

// TestAutoReworkInheritsLatestActiveReservationAfterManualHandover 回归真实 E2E12：
// 人工打回交接释放了初始写者的写域预留，manual resume 因此以自己的新 IntentID 继续写；
// manual resume 完成后自动 review fail，自动 rework 若仍只回看初始写者就会新建重叠 IntentID，
// 被 manual resume 的未释放预留以“未释放写域重叠”拒绝并 needs-human。
// 修复后自动 rework（以及其后的第二轮自动 rework）必须继承最近完成的活跃续改预留，
// 并在真实 ScopeManager.Admit 上放行写入与 outbox；修复前首个“继承”断言即失败。
func TestAutoReworkInheritsLatestActiveReservationAfterManualHandover(t *testing.T) {
	e, st, initial, writeKey := newWriterScopeFixture(t)
	initialIntent := scopeIntentID(initial)

	// 人工打回交接：手工/自动续改前的旧写者可闭合，释放其写域写键（与 manualReworkHandoverBarrier 同路径）。
	st.PendingManualRework = &PendingManualRework{PackageID: "WP-1"}
	e.tryReleaseScope(st, initial)
	tsInitial, ok, err := e.scopes.Tombstone(initialIntent)
	if err != nil || !ok || !allTombstoneKeysReleased(tsInitial) {
		t.Fatalf("manual handover must release initial writer reservation keys: ok=%v err=%v ts=%+v", ok, err, tsInitial)
	}

	// manual resume 在旧写者预留已释放后启动：它不能复用旧 IntentID，只能以自己的新预留继续写。
	manualResume := newWriterContinuationStep(st, "manual-rework-WP-1-e2e12", StepKindResume, []agent.DomainKey{writeKey})
	e.inheritWriterScopeIntent(st, manualResume)
	if manualResume.ScopeIntentID != "" {
		t.Fatalf("manual resume must not inherit an already released initial reservation: got %q", manualResume.ScopeIntentID)
	}
	if err := e.reserveScopeTombstone(st, manualResume); err != nil {
		t.Fatalf("reserve manual resume fresh scope: %v", err)
	}
	manualIntent := scopeIntentID(manualResume)
	if manualIntent == initialIntent {
		t.Fatalf("manual resume must continue with a fresh active IntentID, got %q", manualIntent)
	}
	manualResume.Status = StepDone
	manualResume.WriteState = WriteWritten
	st.Steps[manualResume.ID] = manualResume
	st.StepOrder = append(st.StepOrder, manualResume.ID)
	st.PendingManualRework = nil
	st.Packages["WP-1"].Status = PkgReviewing

	// v2 真实审阅 fail 后的第一轮自动 rework：必须继承 manual resume 的活跃预留。
	rework1 := newWriterContinuationStep(st, "rework-WP-1-r1-e2e12", StepKindRework, []agent.DomainKey{writeKey})
	freshRework1 := scopeIntentID(rework1)
	e.inheritWriterScopeIntent(st, rework1)
	if rework1.ScopeIntentID != manualIntent {
		t.Fatalf("auto rework must inherit latest active manual-resume reservation %q, got %q (fresh would be %q)", manualIntent, rework1.ScopeIntentID, freshRework1)
	}
	if _, ok, err := e.scopes.Tombstone(freshRework1); err != nil || ok {
		t.Fatalf("inherited auto rework must not reserve a separate fresh tombstone %q: ok=%v err=%v", freshRework1, ok, err)
	}
	if err := e.reserveScopeTombstone(st, rework1); err != nil {
		t.Fatalf("reserve inherited auto rework scope: %v", err)
	}
	assertContinuationAdmitted := func(step *Step, label string) {
		t.Helper()
		ts, ok, err := e.scopes.Tombstone(step.ScopeIntentID)
		if err != nil || !ok || ts.Phase == ScopePhaseSettled || ts.Phase == ScopePhaseAbandoned || ts.Phase == ScopePhaseCancelling {
			t.Fatalf("%s: inherited scope tombstone must stay active: ok=%v err=%v ts=%+v", label, ok, err, ts)
		}
		keys := append([]agent.DomainKey{writeKey}, outboxDomainKeys(st, step)...)
		dec := e.scopes.Admit(ScopeRequest{
			IntentID: step.ScopeIntentID, ScopeRevision: ts.Revision, Member: "coder.c1", RunID: st.ID,
			Kind: "tool", ToolName: "write", Plan: step.ActionPlan,
			Write: agent.DomainSet{Complete: true, Keys: keys}, Frozen: ScopePermission{Sandbox: "workspace-write"},
		})
		if !dec.Allowed {
			t.Fatalf("%s: write/outbox under inherited manual-resume reservation must be admitted: %+v", label, dec)
		}
	}
	assertContinuationAdmitted(rework1, "auto rework round 1")
	rework1.Status = StepDone
	rework1.WriteState = WriteWritten
	st.Steps[rework1.ID] = rework1
	st.StepOrder = append(st.StepOrder, rework1.ID)

	// 若修复后的 v3 仍 fail，第二轮自动 rework 同样必须沿用最近一轮续改的活跃预留，不能再新建重叠 Intent。
	rework2 := newWriterContinuationStep(st, "rework-WP-1-r2-e2e12", StepKindRework, []agent.DomainKey{writeKey})
	e.inheritWriterScopeIntent(st, rework2)
	if rework2.ScopeIntentID != manualIntent {
		t.Fatalf("second auto rework must inherit the same latest active continuation reservation %q, got %q", manualIntent, rework2.ScopeIntentID)
	}
	if err := e.reserveScopeTombstone(st, rework2); err != nil {
		t.Fatalf("reserve second auto rework inherited scope: %v", err)
	}
	assertContinuationAdmitted(rework2, "auto rework round 2")
}

func TestWriterContinuationDoesNotInheritReservationThatDoesNotCoverNewKeys(t *testing.T) {
	e, st, initial, writeKey := newWriterScopeFixture(t)
	extraKey := agent.DomainKey{Kind: "path", Identity: writeKey.Identity, Resource: "src/b.txt"}
	rework := newWriterContinuationStep(st, "rework-WP-1-r1-extra", StepKindRework, []agent.DomainKey{writeKey, extraKey})
	e.inheritWriterScopeIntent(st, rework)
	if rework.ScopeIntentID != "" {
		t.Fatalf("an out-of-reservation new key must prevent inheritance, got ScopeIntentID=%q", rework.ScopeIntentID)
	}
	if err := e.reserveScopeTombstone(st, rework); err != nil {
		t.Fatalf("fresh intent reserve for out-of-reservation rework: %v", err)
	}
	fresh := scopeIntentID(rework)
	if fresh == scopeIntentID(initial) {
		t.Fatalf("out-of-reservation rework must keep a new IntentID, got old %q", fresh)
	}
	ts, ok, err := e.scopes.Tombstone(fresh)
	if err != nil || !ok {
		t.Fatalf("fresh rework tombstone missing: ok=%v err=%v", ok, err)
	}
	dec := e.scopes.Admit(ScopeRequest{
		IntentID: fresh, ScopeRevision: ts.Revision, Member: "coder.c1", RunID: st.ID,
		Kind: "tool", ToolName: "write", Plan: rework.ActionPlan,
		Write: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{writeKey, extraKey}}, Frozen: ScopePermission{Sandbox: "workspace-write"},
	})
	if dec.Allowed {
		t.Fatalf("out-of-reservation rework must stay blocked by old writer reservation: %+v", dec)
	}
}

func TestSharedWriterReservationIsNotReleasedByContinuationAlone(t *testing.T) {
	setup := func(t *testing.T) (*Engine, *RunState, *Step) {
		t.Helper()
		e, st, _, writeKey := newWriterScopeFixture(t)
		rework := newWriterContinuationStep(st, "rework-WP-1-r1-guard", StepKindRework, []agent.DomainKey{writeKey})
		e.inheritWriterScopeIntent(st, rework)
		if rework.ScopeIntentID == "" {
			t.Fatal("setup: rework must inherit the shared reservation")
		}
		return e, st, rework
	}

	t.Run("continuation_write_none_or_cancel_keeps_shared_reservation", func(t *testing.T) {
		e, st, rework := setup(t)
		e.tryReleaseScope(st, rework)
		ts, ok, err := e.scopes.Tombstone(scopeIntentID(st.Steps[st.StepOrder[0]]))
		if err != nil || !ok {
			t.Fatalf("shared reservation missing: ok=%v err=%v", ok, err)
		}
		if allTombstoneKeysReleased(ts) || ts.Phase == ScopePhaseSettled {
			t.Fatalf("rework WriteNone/cancel alone must not release the initial writer's shared reservation: %+v", ts)
		}
	})

	t.Run("published_package_releases_shared_reservation", func(t *testing.T) {
		e, st, rework := setup(t)
		st.Packages["WP-1"].Status = PkgPublished
		e.tryReleaseScope(st, rework)
		ts, ok, err := e.scopes.Tombstone(scopeIntentID(st.Steps[st.StepOrder[0]]))
		if err != nil || !ok || !allTombstoneKeysReleased(ts) {
			t.Fatalf("published package must release the shared reservation: ok=%v err=%v ts=%+v", ok, err, ts)
		}
	})

	t.Run("manual_rework_handover_may_release_shared_reservation", func(t *testing.T) {
		e, st, rework := setup(t)
		st.Packages["WP-1"].Status = PkgNeedsHuman
		st.PendingManualRework = &PendingManualRework{PackageID: "WP-1"}
		e.tryReleaseScope(st, rework)
		ts, ok, err := e.scopes.Tombstone(scopeIntentID(st.Steps[st.StepOrder[0]]))
		if err != nil || !ok || !allTombstoneKeysReleased(ts) {
			t.Fatalf("manual rework handover must be able to release the shared reservation: ok=%v err=%v ts=%+v", ok, err, ts)
		}
	})
}

func TestStopProofOnSharedContinuationDoesNotReleaseInitialReservation(t *testing.T) {
	e, st, initial, writeKey := newWriterScopeFixture(t)
	rework := newWriterContinuationStep(st, "rework-WP-1-r1-cancel", StepKindRework, []agent.DomainKey{writeKey})
	e.inheritWriterScopeIntent(st, rework)
	shared := scopeIntentID(initial)
	if _, err := e.scopes.RequestCancel(shared); err != nil {
		t.Fatalf("RequestCancel shared intent: %v", err)
	}
	facts := t13ProvenStopFacts()
	if _, err := e.scopes.RecordStopFacts(shared, facts); err != nil {
		t.Fatalf("RecordStopFacts shared intent: %v", err)
	}
	// 守卫本身：rework 取消 + 完整停证，但包尚在 reworking/未发布，不得释放共享写键。
	e.tryReleaseScope(st, rework)
	ts, ok, err := e.scopes.Tombstone(shared)
	if err != nil || !ok {
		t.Fatalf("shared tombstone missing: ok=%v err=%v", ok, err)
	}
	if allTombstoneKeysReleased(ts) || len(unreleasedWriteKeys(ts)) == 0 {
		t.Fatalf("setup: tryReleaseScope guard should keep shared keys unreleased: %+v", ts)
	}
	// 完整停证到达 unlockMemberIfStopped（finishStep defer / EvStopFacts 路径同源）：
	// 只允许解除成员进程锁，绝不允许兜底 ApplyEvidence 绕过守卫释放共享初始写者预留。
	e.unlockMemberIfStopped(st, rework, &facts)
	tsAfter, ok2, err2 := e.scopes.Tombstone(shared)
	if err2 != nil || !ok2 {
		t.Fatalf("shared tombstone missing after stop proof: ok=%v err=%v", ok2, err2)
	}
	if !tsAfter.StopFacts.ProvenStopped() {
		t.Fatalf("setup: recorded stop facts must be proven: %+v", tsAfter.StopFacts)
	}
	if allTombstoneKeysReleased(tsAfter) || len(unreleasedWriteKeys(tsAfter)) == 0 {
		t.Fatalf("stop-proof fallback bypassed shared release guard and released initial writer reservation: %+v", tsAfter)
	}
}

func TestManualHandoverBarrierRequiresAllSharedIntentWritersClosable(t *testing.T) {
	setup := func(t *testing.T, writeState string) (*Engine, *RunState, *PackageState, *Step) {
		t.Helper()
		e, st, _, writeKey := newWriterScopeFixture(t)
		rework := newWriterContinuationStep(st, "rework-WP-1-r1-handover", StepKindRework, []agent.DomainKey{writeKey})
		rework.Status = StepDone
		rework.WriteState = writeState
		e.inheritWriterScopeIntent(st, rework)
		if rework.ScopeIntentID == "" {
			t.Fatal("setup: rework must share the initial writer reservation")
		}
		st.Steps[rework.ID] = rework
		st.StepOrder = append(st.StepOrder, rework.ID)
		pkg := st.Packages["WP-1"]
		pkg.Status = PkgNeedsHuman
		st.PendingManualRework = &PendingManualRework{PackageID: "WP-1"}
		return e, st, pkg, rework
	}

	t.Run("unverified_shared_writer_blocks_and_keeps_keys", func(t *testing.T) {
		e, st, pkg, rework := setup(t, WriteUnknown)
		initial := st.Steps[st.StepOrder[0]]
		reason := e.manualReworkHandoverBarrier(st, pkg)
		if reason == "" {
			t.Fatal("manual handover must reject a shared intent whose Done continuation writer has unverified write state")
		}
		if !strings.Contains(reason, rework.ID) || !strings.Contains(reason, scopeIntentID(initial)) || !strings.Contains(reason, "共享写域预留") {
			t.Fatalf("handover rejection must name the unverified shared writer/intent: %q", reason)
		}
		ts, ok, err := e.scopes.Tombstone(scopeIntentID(initial))
		if err != nil || !ok {
			t.Fatalf("shared tombstone missing: ok=%v err=%v", ok, err)
		}
		if allTombstoneKeysReleased(ts) || len(unreleasedWriteKeys(ts)) == 0 {
			t.Fatalf("rejected handover must not release shared keys: %+v", ts)
		}
	})

	t.Run("all_shared_writers_closable_handover_releases", func(t *testing.T) {
		e, st, pkg, rework := setup(t, WriteWritten)
		initial := st.Steps[st.StepOrder[0]]
		if reason := e.manualReworkHandoverBarrier(st, pkg); reason != "" {
			t.Fatalf("handover with all shared writers closable should pass, got: %q", reason)
		}
		if rework.WriteState != WriteWritten {
			t.Fatal("setup: rework write state should be WriteWritten")
		}
		ts, ok, err := e.scopes.Tombstone(scopeIntentID(initial))
		if err != nil || !ok || !allTombstoneKeysReleased(ts) {
			t.Fatalf("allowed handover should release the shared reservation: ok=%v err=%v ts=%+v", ok, err, ts)
		}
	})
}

func TestManualReworkEvaluateReleasesHeldSharedKeysOnlyAfterSharedWriterPrecheck(t *testing.T) {
	setup := func(t *testing.T, addUnknownSharedSibling bool) (*Engine, *RunState, *PackageState, *PendingManualRework, *Step) {
		t.Helper()
		e, st, initial, writeKey := newWriterScopeFixture(t)
		rework := newWriterContinuationStep(st, "rework-WP-1-r1-cancelled", StepKindRework, []agent.DomainKey{writeKey})
		rework.Status = StepCancelled
		rework.CancelRequested = true
		rework.WriteState = WriteNone
		rework.StartedAt = nowUTC()
		e.inheritWriterScopeIntent(st, rework)
		if rework.ScopeIntentID == "" {
			t.Fatal("setup: cancelled rework must inherit the shared initial reservation")
		}
		st.Steps[rework.ID] = rework
		st.StepOrder = append(st.StepOrder, rework.ID)
		if addUnknownSharedSibling {
			// 该未知写者在取消前已继承同一共享预留（真实场景：先前的续改/同 intent 写者遗留 WriteUnknown）。
			sib := newWriterContinuationStep(st, "rework-WP-1-r1-unknown-sibling", StepKindRework, []agent.DomainKey{writeKey})
			sib.Status = StepDone
			sib.WriteState = WriteUnknown
			e.inheritWriterScopeIntent(st, sib)
			if sib.ScopeIntentID == "" {
				t.Fatal("setup: unknown sibling must share the initial intent")
			}
			st.Steps[sib.ID] = sib
			st.StepOrder = append(st.StepOrder, sib.ID)
		}
		facts := t13ProvenStopFacts()
		rework.StopFacts = &facts
		shared := scopeIntentID(initial)
		if _, err := e.scopes.RequestCancel(shared); err != nil {
			t.Fatalf("RequestCancel shared: %v", err)
		}
		if _, err := e.scopes.RecordStopFacts(shared, facts); err != nil {
			t.Fatalf("RecordStopFacts shared: %v", err)
		}
		// 普通取消时 PendingManualRework 尚未建立：I-1 守卫保留共享写键。
		e.unlockMemberIfStopped(st, rework, &facts)
		ts, ok, err := e.scopes.Tombstone(shared)
		if err != nil || !ok {
			t.Fatalf("shared tombstone missing: ok=%v err=%v", ok, err)
		}
		if allTombstoneKeysReleased(ts) || len(unreleasedWriteKeys(ts)) == 0 {
			t.Fatalf("setup: plain cancel stop proof must keep shared keys held by I-1 guard: %+v", ts)
		}
		pkg := st.Packages["WP-1"]
		pkg.Status = PkgNeedsHuman
		p := &PendingManualRework{PackageID: "WP-1", CancelledStepIDs: []string{rework.ID}, Status: manualReworkStatusWaiting}
		st.PendingManualRework = p
		return e, st, pkg, p, rework
	}

	t.Run("full_stop_proof_and_all_shared_writers_closable_releases_and_ready", func(t *testing.T) {
		e, st, pkg, p, _ := setup(t, false)
		shared := scopeIntentID(st.Steps[st.StepOrder[0]])
		state, detail := e.evaluateManualReworkStop(st, nil, pkg, p)
		if state != "ready" || detail != "" {
			t.Fatalf("manual rework evaluate must become ready after PendingManualRework established and full stop proof present: state=%q detail=%q", state, detail)
		}
		ts, ok, err := e.scopes.Tombstone(shared)
		if err != nil || !ok || ts.Phase != ScopePhaseSettled || !allTombstoneKeysReleased(ts) {
			t.Fatalf("shared initial reservation must be released and settled for handover: ok=%v err=%v ts=%+v", ok, err, ts)
		}
		if why := e.manualReworkHandoverBarrier(st, pkg); why != "" {
			t.Fatalf("handover barrier after evaluate release should pass: %q", why)
		}
	})

	t.Run("unverified_shared_writer_still_blocks_release_and_needs_human", func(t *testing.T) {
		e, st, pkg, p, _ := setup(t, true)
		shared := scopeIntentID(st.Steps[st.StepOrder[0]])
		state, detail := e.evaluateManualReworkStop(st, nil, pkg, p)
		if state != manualReworkStatusNeedsHuman {
			t.Fatalf("evaluate must refuse when a shared writer is not closable: state=%q detail=%q", state, detail)
		}
		if !strings.Contains(detail, "rework-WP-1-r1-unknown-sibling") || !strings.Contains(detail, "共享写域") || !strings.Contains(detail, "未通过可闭合判据") {
			t.Fatalf("evaluate detail must name the unverified shared writer and shared-domain precheck: %q", detail)
		}
		ts, ok, err := e.scopes.Tombstone(shared)
		if err != nil || !ok || allTombstoneKeysReleased(ts) || len(unreleasedWriteKeys(ts)) == 0 {
			t.Fatalf("evaluate must not release shared keys when a shared writer is unclosable: ok=%v err=%v ts=%+v", ok, err, ts)
		}
	})
}

// TestSecondPackageFreshIntentAfterPriorPublishAdmits 固化“同成员第二包（新 initial 步骤）”的写域边界：
// 第二包不在 inheritWriterScopeIntent 的范围内（只覆盖同包 rework/resume），不会复用第一包的 IntentID；
// 但它与第一包共用同成员 outbox 键。第一包未发布前，旧的活跃预留会拒绝第二包新 Intent 的 Admit；
// 第一包发布（tryReleaseScope 真实释放全部写键）后，第二包自己的新 Intent 可预留并放行写入+outbox。
// 该测试回答 Round 18 登记中“第二包写域/outbox 预留是否仍被旧预留阻断”的疑问；真实第二包端到端未在此覆盖。
func TestSecondPackageFreshIntentAfterPriorPublishAdmits(t *testing.T) {
	e, st, initial, writeKey := newWriterScopeFixture(t)
	firstIntent := scopeIntentID(initial)
	secondKey := agent.DomainKey{Kind: "path", Identity: writeKey.Identity, Resource: "src/b.txt"}
	firstStep := st.Steps[st.StepOrder[0]]
	// 同成员 WP-2（depends WP-1）共享同一成员 worktree/outbox，但 owns 与第一包不交。
	st.Packages["WP-2"] = &PackageState{ID: "WP-2", Owns: []string{"src/b.txt"}, Depends: []string{"WP-1"}, Assignee: "coder.c1", Status: PkgRunning}
	second := &Step{
		StepSpec: StepSpec{
			ID: "step-pkg-WP-2-1", RunID: st.ID, WorkPackageID: "WP-2", MemberID: "coder.c1", Kind: StepKindInitial,
			Worktree: firstStep.Worktree, Cwd: firstStep.Cwd, OutboxOwns: []string{"outbox/report.md"},
			ActionPlan: agent.ActionPlan{ID: "ap-WP-2-1", MemberID: "coder.c1", WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{secondKey}}},
		},
		Status: StepQueued,
	}
	st.Steps[second.ID] = second
	st.StepOrder = append(st.StepOrder, second.ID)
	// 第二包是新 initial，不是续改：不得继承第一包 IntentID。
	e.inheritWriterScopeIntent(st, second)
	if second.ScopeIntentID != "" {
		t.Fatalf("fresh initial step of a later package must not inherit the prior package intent: got %q", second.ScopeIntentID)
	}
	if err := e.reserveScopeTombstone(st, second); err != nil {
		t.Fatalf("reserve second package fresh intent: %v", err)
	}
	secondIntent := scopeIntentID(second)
	if secondIntent == firstIntent {
		t.Fatalf("second package must use its own fresh IntentID, got shared %q", secondIntent)
	}
	ts2, ok, err := e.scopes.Tombstone(secondIntent)
	if err != nil || !ok {
		t.Fatalf("second package tombstone missing: ok=%v err=%v", ok, err)
	}
	secondKeys := append([]agent.DomainKey{secondKey}, outboxDomainKeys(st, second)...)
	admit := func() ScopeDecision {
		return e.scopes.Admit(ScopeRequest{
			IntentID: secondIntent, ScopeRevision: ts2.Revision, Member: "coder.c1", RunID: st.ID,
			Kind: "tool", ToolName: "write", Plan: second.ActionPlan,
			Write: agent.DomainSet{Complete: true, Keys: secondKeys}, Frozen: ScopePermission{Sandbox: "workspace-write"},
		})
	}
	// 第一包尚未发布：旧的活跃预留仍占着同成员 outbox 键，第二包新 Intent 的写入/outbox 被拒。
	// 说明：该状态是手工提前 reserve 构造的 ScopeManager 重叠边界；正常 depends 调度会等 WP-1
	// published 后才准入 WP-2（canAdmit 依赖硬闸门），不会在发布前运行第二包。
	if dec := admit(); dec.Allowed {
		t.Fatalf("before prior package publish, a fresh second-package intent must be blocked by the still-active old reservation: %+v", dec)
	} else if why := strings.Join(dec.Reasons, " | "); !strings.Contains(why, firstIntent) || !strings.Contains(why, "未释放写域重叠") {
		t.Fatalf("pre-publish block must name the prior writer reservation %q: %+v", firstIntent, dec)
	}
	// 第一包发布：按生产路径 tryReleaseScope 释放其写入步骤的预留写键（PkgPublished 是允许释放路径）。
	st.Packages["WP-1"].Status = PkgPublished
	e.tryReleaseScope(st, initial)
	ts1, ok, err := e.scopes.Tombstone(firstIntent)
	if err != nil || !ok || !allTombstoneKeysReleased(ts1) {
		t.Fatalf("published first package must release all its writer keys: ok=%v err=%v ts=%+v", ok, err, ts1)
	}
	// 第二包自己的预留未被第一包发布释放，仍完整持有自己的写键与 outbox 键。
	if ts2, ok, err = e.scopes.Tombstone(secondIntent); err != nil || !ok || ts2.Phase != ScopePhaseReserved || allTombstoneKeysReleased(ts2) {
		t.Fatalf("second package reservation must stay active and intact: ok=%v err=%v ts=%+v", ok, err, ts2)
	}
	if dec := admit(); !dec.Allowed {
		t.Fatalf("after prior package publish releases its keys, second package fresh intent must admit writes/outbox: %+v", dec)
	}
	// 反向确认：第二包的预留没有被第一包发布误释放，因此第一包同成员 outbox 旧键再写仍被第二包新预留拦截。
	// （生产上旧包已发布不再写；这里只验证第二包预留的键没有被释放或改写成空壳。）
	if len(unreleasedWriteKeys(ts2)) != len(secondKeys) {
		t.Fatalf("second package reservation must hold exactly its own write+outbox keys: got %+v want %+v", unreleasedWriteKeys(ts2), secondKeys)
	}
}
