package engine

import (
	"path/filepath"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// TestCoMergeInFlightReviewOutboxScopesExcludedFromAutoMergeBarrier 回归 Round77 真实双包 E2E attempt2：
// WP-2 收齐 reviewAll 分片时，另一包的只读审阅 review-WP-1-v1-WP-1-sh2 仍在飞，其 outbox 写预留
// （scope-...-review-WP-1-v1-WP-1-sh2）被保守发布屏障当成未决写域，导致可合并的 WP-2 被误标 needs-human。
// 严格证明该在飞步骤为只读 review、仅持有自身 outbox 写键且与当前包 owns/闭合键不相交时，自动合并可忽略
// 该预留；而缺少例外、非只读/多写键/非 running/同包/重叠键都必须继续阻断。
func TestCoMergeInFlightReviewOutboxScopesExcludedFromAutoMergeBarrier(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewEngine(Config{Store: st, Runner: NoopRunner{}})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close(); _ = st.Close() })

	repo := filepath.Join(t.TempDir(), "repo")
	wt1 := filepath.Join(repo, ".coagents", "worktrees", "ws-1-run-1", "coder.c1")
	wt2 := filepath.Join(repo, ".coagents", "worktrees", "ws-1-run-1", "coder.c2")
	runID := "run-inflight-review-scope"
	if err := st.CreateRun(runID, store.Meta{RunID: runID, State: "running"}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	pkg := &PackageState{ID: "WP-2", AutoReview: true, Owns: []string{"farewell.go", "farewell_test.go"}}
	run := &RunState{
		ID: runID, SessionID: "sess-inflight-review", Cwd: repo, Repo: repo, MaxRounds: 3,
		Packages: map[string]*PackageState{"WP-2": pkg}, Steps: map[string]*Step{},
	}
	identity := canonicalRepoIdentity(run)
	writer := &Step{
		StepSpec: StepSpec{
			ID: "step-pkg-WP-2", RunID: runID, WorkPackageID: "WP-2", MemberID: "coder.c2", RoleID: "coder",
			Cwd: wt2, Worktree: wt2,
			ActionPlan: agent.ActionPlan{
				MemberID: "coder.c2",
				WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{
					{Kind: "path", Identity: identity, Resource: "farewell.go"},
					{Kind: "path", Identity: identity, Resource: "farewell_test.go"},
				}},
			},
		},
		Status: StepDone, WriteState: WriteWritten,
	}
	review := &Step{
		StepSpec: StepSpec{
			ID: "review-WP-1-v1-WP-1-sh2", RunID: runID, WorkPackageID: "WP-1", MemberID: "reviewer.r2", RoleID: "reviewer",
			Cwd: wt1, Worktree: wt1, Kind: StepKindReview, ReadOnly: true, TargetReview: true,
			ShardID: "WP-1-sh2", ReviewRound: 1, FrozenRulesDigest: "fr-inflight-review",
			OutboxOwns: []string{"outbox/review.json"},
			ActionPlan: agent.ActionPlan{MemberID: "reviewer.r2", WriteKeys: agent.DomainSet{Complete: true}},
		},
		Status: StepRunning, WriteState: WriteUnknown,
	}
	run.Steps[writer.ID] = writer
	run.Steps[review.ID] = review
	run.StepOrder = []string{writer.ID, review.ID}
	if err := e.reserveScopeTombstone(run, writer); err != nil {
		t.Fatalf("reserve current writer scope: %v", err)
	}
	if err := e.reserveScopeTombstone(run, review); err != nil {
		t.Fatalf("reserve in-flight review outbox scope: %v", err)
	}
	writerIntent := scopeIntentID(writer)
	reviewIntent := scopeIntentID(review)
	if writerIntent == "" || reviewIntent == "" || writerIntent == reviewIntent {
		t.Fatalf("scope intent IDs mismatch: writer=%q review=%q", writerIntent, reviewIntent)
	}
	closedIntents, closedKeys := packageClosableWriterStepsForTest(t, e, run, pkg)
	if len(closedIntents) != 1 || closedIntents[0] != writerIntent {
		t.Fatalf("current package closable writer intents mismatch: %v", closedIntents)
	}
	ts, ok, err := e.scopes.Tombstone(reviewIntent)
	if err != nil || !ok || ts.Phase != ScopePhaseReserved || len(unreleasedWriteKeys(ts)) == 0 {
		t.Fatalf("in-flight review outbox reservation mismatch: ok=%v err=%v ts=%+v", ok, err, ts)
	}
	// 旧行为：未把该在飞只读审阅预留列入例外时，自动合并的未决写域汇总会命中它。
	if got, _ := e.collectUnresolvedAutoScopes(run, nil, closedIntents); !scopeUnresolvedContains(got, reviewIntent) {
		t.Fatalf("baseline unresolved scopes must include in-flight review outbox reservation %q: %v", reviewIntent, got)
	}
	intents, keys := e.coMergeInFlightReviewOutboxScopes(run, pkg, closedIntents)
	if len(intents) != 1 || intents[0] != reviewIntent {
		t.Fatalf("in-flight review scope must be eligible for auto-merge ignore: intents=%v want=[%s]", intents, reviewIntent)
	}
	wantKey := DomainScopeRef(agent.DomainKey{Kind: "path", Identity: identity, Resource: ".coagents/outbox/reviewer.r2/review.json"})
	if len(keys) != 1 || keys[0] != wantKey {
		t.Fatalf("in-flight review scope keys must be exactly outbox allow-list: %v want=[%s]", keys, wantKey)
	}
	closedForUnresolved := append(append([]string(nil), closedIntents...), intents...)
	if got, _ := e.collectUnresolvedAutoScopes(run, nil, closedForUnresolved); len(got) != 0 {
		t.Fatalf("with in-flight review outbox exception unresolved scopes must be empty: %v", got)
	}
	pm := &PublicationManager{repo: repo, runID: runID, scope: e.scopes}
	req := PublicationRequest{
		RunID: runID, PackageID: pkg.ID, Owns: pkg.Owns,
		ClosedWriteIntents: closedIntents, ClosedWriteKeys: closedKeys,
	}
	if dec := pm.admitPublishScope(req); dec.Allowed {
		t.Fatalf("without explicit in-flight review exception publish admission must conservatively block: %+v", dec)
	}
	reqAll := req
	reqAll.PeerInFlightReviewIntents = intents
	reqAll.PeerInFlightReviewKeys = keys
	if dec := pm.admitPublishScope(reqAll); !dec.Allowed {
		t.Fatalf("strict in-flight review outbox exception must let publish admission pass: %+v", dec)
	}
	// outbox 预留不得被忽略逻辑释放或转移。
	if tsAfter, okAfter, errAfter := e.scopes.Tombstone(reviewIntent); errAfter != nil || !okAfter || tsAfter.Phase == ScopePhaseSettled || len(unreleasedWriteKeys(tsAfter)) == 0 {
		t.Fatalf("in-flight review outbox tombstone must stay active/unreleased: ok=%v err=%v ts=%+v", okAfter, errAfter, tsAfter)
	}
	// 例外声明必须成对且键不得与当前 owns 重叠。
	reqHalf := req
	reqHalf.PeerInFlightReviewIntents = intents
	if dec := pm.admitPublishScope(reqHalf); dec.Allowed {
		t.Fatalf("unpaired in-flight review intents/keys must be blocked: %+v", dec)
	}
	reqOverlap := reqAll
	reqOverlap.PeerInFlightReviewKeys = []string{DomainScopeRef(agent.DomainKey{Kind: "path", Identity: identity, Resource: "farewell.go"})}
	if dec := pm.admitPublishScope(reqOverlap); dec.Allowed {
		t.Fatalf("in-flight review key overlapping current owns must be blocked: %+v", dec)
	}
	// 声明键并非该预留未释放键的子集（换成一个不重叠但不属于该 tombstone 的键）仍必须阻断。
	reqNotOwnedKey := reqAll
	reqNotOwnedKey.PeerInFlightReviewKeys = []string{DomainScopeRef(agent.DomainKey{Kind: "path", Identity: identity, Resource: ".coagents/outbox/reviewer.r8/review.json"})}
	if dec := pm.admitPublishScope(reqNotOwnedKey); dec.Allowed {
		t.Fatalf("in-flight review key not owned by the declared tombstone must be blocked: %+v", dec)
	}
	reqBadKey := reqAll
	reqBadKey.PeerInFlightReviewKeys = []string{"not-a-domain-scope-ref"}
	if dec := pm.admitPublishScope(reqBadKey); dec.Allowed {
		t.Fatalf("unparseable in-flight review key must be blocked: %+v", dec)
	}
	reqKeysOnly := req
	reqKeysOnly.PeerInFlightReviewKeys = keys
	if dec := pm.admitPublishScope(reqKeysOnly); dec.Allowed {
		t.Fatalf("in-flight review keys without intents must be blocked: %+v", dec)
	}

	// 负例：非纯只读审阅计划（带代码写键）、非 running、同包审阅都不得被当作可忽略的在飞审阅 outbox。
	review.ActionPlan.WriteKeys.Keys = []agent.DomainKey{{Kind: "path", Identity: identity, Resource: "src/a.txt"}}
	if got, _ := e.coMergeInFlightReviewOutboxScopes(run, pkg, closedIntents); len(got) != 0 {
		t.Fatalf("review step with extra write key must not be ignored: %v", got)
	}
	review.ActionPlan.WriteKeys.Keys = nil
	review.Status = StepDone
	if got, _ := e.coMergeInFlightReviewOutboxScopes(run, pkg, closedIntents); len(got) != 0 {
		t.Fatalf("non-running review step must not be ignored: %v", got)
	}
	review.Status = StepRunning
	review.WorkPackageID = pkg.ID
	if got, _ := e.coMergeInFlightReviewOutboxScopes(run, pkg, closedIntents); len(got) != 0 {
		t.Fatalf("same-package review step must not be ignored: %v", got)
	}
	// 取消请求已发出（Cancelling）的在飞审阅不再是活动预留，自动合并不得忽略。
	review.WorkPackageID = "WP-1"
	if _, err := e.scopes.RequestCancel(reviewIntent); err != nil {
		t.Fatalf("request cancel in-flight review scope: %v", err)
	}
	if got, _ := e.coMergeInFlightReviewOutboxScopes(run, pkg, closedIntents); len(got) != 0 {
		t.Fatalf("cancelling review scope must not be ignored: %v", got)
	}
	// 带 Unknown 屏障的审阅（声明不完整）即使 running 且只持 outbox 写键，也不得被忽略或直接准入。
	unknownReview := &Step{
		StepSpec: StepSpec{
			ID: "review-WP-3-v1-WP-3-sh1", RunID: runID, WorkPackageID: "WP-3", MemberID: "reviewer.r3", RoleID: "reviewer",
			Cwd: wt1, Worktree: wt1, Kind: StepKindReview, ReadOnly: true, TargetReview: true,
			ShardID: "WP-3-sh1", ReviewRound: 1, FrozenRulesDigest: "fr-inflight-review-unknown",
			OutboxOwns: []string{"outbox/review.json"},
			ActionPlan: agent.ActionPlan{MemberID: "reviewer.r3", WriteKeys: agent.DomainSet{Complete: false, UnknownCause: "unknown-review"}},
		},
		Status: StepRunning, WriteState: WriteUnknown,
	}
	run.Steps[unknownReview.ID] = unknownReview
	run.StepOrder = append(run.StepOrder, unknownReview.ID)
	if err := e.reserveScopeTombstone(run, unknownReview); err != nil {
		t.Fatalf("reserve unknown review scope: %v", err)
	}
	unknownIntent := scopeIntentID(unknownReview)
	uts, uok, uerr := e.scopes.Tombstone(unknownIntent)
	if uerr != nil || !uok || !uts.UnknownWrite || uts.Phase != ScopePhaseReserved {
		t.Fatalf("unknown review tombstone setup mismatch: ok=%v err=%v ts=%+v", uok, uerr, uts)
	}
	if got, _ := e.coMergeInFlightReviewOutboxScopes(run, pkg, closedIntents); len(got) != 0 {
		t.Fatalf("unknown-barrier review scope must not be ignored: %v", got)
	}
	unknownKeyRef := DomainScopeRef(agent.DomainKey{Kind: "path", Identity: identity, Resource: ".coagents/outbox/reviewer.r3/review.json"})
	reqUnknown := reqAll
	reqUnknown.PeerInFlightReviewIntents = []string{unknownIntent}
	reqUnknown.PeerInFlightReviewKeys = []string{unknownKeyRef}
	if dec := pm.admitPublishScope(reqUnknown); dec.Allowed {
		t.Fatalf("unknown-barrier review tombstone must not be admitted as in-flight exception: %+v", dec)
	}
	// 其它 run 的只读审阅 outbox 预留（即使同仓库、无 Unknown、键不重叠）同样不得被当前包借用。
	otherReviewKey := agent.DomainKey{Kind: "path", Identity: identity, Resource: ".coagents/outbox/reviewer.r9/review.json"}
	otherIntent := "scope-inflight-review-other-run"
	if _, err := e.scopes.Reserve(ScopeIntent{
		IntentID: otherIntent, Member: "reviewer.r9", RunID: "other-run", SessionID: run.SessionID,
		RepoIdentity: identity, Revision: 1, WriteKeys: []agent.DomainKey{otherReviewKey},
	}); err != nil {
		t.Fatalf("reserve other-run review scope: %v", err)
	}
	reqOtherRun := reqAll
	reqOtherRun.PeerInFlightReviewIntents = []string{otherIntent}
	reqOtherRun.PeerInFlightReviewKeys = []string{DomainScopeRef(otherReviewKey)}
	if dec := pm.admitPublishScope(reqOtherRun); dec.Allowed {
		t.Fatalf("other-run review tombstone must not be admitted as current-run in-flight exception: %+v", dec)
	}
}

func packageClosableWriterStepsForTest(t *testing.T, e *Engine, run *RunState, pkg *PackageState) ([]string, []string) {
	t.Helper()
	_, intents, keys := e.packageClosableWriterSteps(run, pkg)
	return intents, keys
}
