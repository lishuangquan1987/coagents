package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

func TestIntentPersistedBeforeScopeMutation(t *testing.T) {
	dir := t.TempDir()
	m1, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatalf("OpenScopeManager: %v", err)
	}

	if err := m1.MarkMutationStarted("intent-1", 7); err == nil {
		t.Fatal("未预留直接标记 mutation 必须拒绝")
	}
	// 无写键且无 Unknown 的空意图拒绝生成假「无风险」tombstone。
	if _, err := m1.Reserve(ScopeIntent{IntentID: "empty", Member: "m", Revision: 1}); err == nil {
		t.Fatal("空写集无 Unknown 标志的预留必须拒绝")
	}

	rev, err := m1.Reserve(ScopeIntent{
		IntentID: "intent-1", Member: "coder.1", RunID: "run-1",
		RepoIdentity: "repo-main", Paths: []string{"repo/a"},
		Deps: []string{"lock-1"}, SessionInputDigest: "sha256:input",
		Revision: 7,
	})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if rev.Revision != 7 {
		t.Fatalf("预留 revision 不符: %+v", rev)
	}

	if err := m1.Close(); err != nil {
		t.Fatalf("Close m1: %v", err)
	}

	// 跨正式 store.Store 实例重开：intents.jsonl 中有持久化 intent，meta.json Tombstones 中有正式墓碑。
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	intentRec, err := st.LoadIntent(scopeInternalRunID, "reserve:intent-1")
	if err != nil {
		t.Fatalf("正式 store LoadIntent 未找到预留: %v", err)
	}
	if intentRec.Kind != "scope-reserve" || intentRec.State != store.TxDone {
		t.Fatalf("正式 intent 记录状态不符: %+v", intentRec)
	}
	officialTS, err := st.OpenTombstones(scopeInternalRunID)
	if err != nil || len(officialTS) == 0 {
		t.Fatalf("正式 store OpenTombstones 未返回墓碑: %v %v", officialTS, err)
	}
	// 同时确认 scope-barriers 是独立内部 runID，业务 run-1 未被创建污染。
	if _, err := st.LoadMeta("run-1"); !errors.Is(err, os.ErrNotExist) {
		if _, serr := os.Stat(filepath.Join(dir, "runs", "run-1")); os.IsNotExist(serr) == false {
			// loadMeta 错误包装或目录检查至少满足其一；业务 run 目录不得被预留创建。
			t.Fatal("预留不得创建业务 run-1 目录")
		}
	}
	// 跨 ScopeManager 实例重开核对。
	m2, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatalf("reopen ScopeManager: %v", err)
	}

	ts, ok, err := m2.Tombstone("intent-1")
	if err != nil || !ok {
		t.Fatalf("重开后读不到墓碑 intent-1: ok=%v err=%v", ok, err)
	}
	if ts.Phase != ScopePhaseReserved || ts.Revision != 7 || ts.RepoIdentity != "repo-main" {
		t.Fatalf("墓碑字段与预留不符: %+v", ts)
	}

	if err := m2.MarkMutationStarted("intent-1", 8); err == nil {
		t.Fatal("scope revision 不一致必须拒绝")
	}
	if err := m2.MarkMutationStarted("intent-1", 7); err != nil {
		t.Fatalf("一致 revision 标记 mutation 失败: %v", err)
	}
	if err := m2.Close(); err != nil {
		t.Fatal(err)
	}

	m3, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m3.Close() }()
	journal, err := m3.Store().LoadJournal()
	if err != nil || len(journal) < 3 {
		t.Fatalf("顺序日志不足: len=%d err=%v", len(journal), err)
	}
	firstMutationIdx := -1
	for i, entry := range journal {
		if entry.Kind == "mutation-marked" && entry.IntentID == "intent-1" && firstMutationIdx == -1 {
			firstMutationIdx = i
		}
	}
	if firstMutationIdx < 2 {
		t.Fatalf("mutation-marked 前必须先持久化 intent-saved 与 tombstone-saved，实际 journal: %+v", journal)
	}
	if journal[0].Kind != "intent-saved" || journal[1].Kind != "tombstone-saved" {
		t.Fatalf("顺序必须先 intent-saved 再 tombstone-saved: %+v", journal[:min(3, len(journal))])
	}
}

func TestProcessReapedAloneDoesNotProveDaemonOrRemoteStopped(t *testing.T) {
	facts := agent.NewStopFacts()
	facts.ProcessTreeReaped = true
	facts.ClosedOutputs = true
	d := EvaluateStopProof(facts)
	if d.Stopped {
		t.Fatalf("ProcessTreeReaped + ClosedOutputs 绝不证明 daemon/远程副作用已停: %+v", d)
	}
	if !d.ProcessStopped {
		t.Fatalf("已回收进程树应仅报告 ProcessStopped=true: %+v", d)
	}

	facts.Requested = true
	facts.DeliveryReceipt = true
	facts.UnknownEffects = []string{"remote-build-job"}
	facts.UnknownScopes = []string{"daemon-effect"}
	if d2 := EvaluateStopProof(facts); d2.Stopped {
		t.Fatalf("仍有 UnknownEffects/UnknownScopes 时不得判 Stopped: %+v", d2)
	}

	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sm.Close() }()
	_, err = sm.Reserve(ScopeIntent{
		IntentID: "reap-1", Member: "m", RunID: "r", RepoIdentity: "repo",
		Paths: []string{"src"}, Revision: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts, err := sm.RecordStopFacts("reap-1", facts)
	if err != nil {
		t.Fatal(err)
	}
	if ts.Phase == ScopePhaseSettled {
		t.Fatalf("仅有回收事实不得自动把 tombstone 置为 settled: %+v", ts)
	}
	if dec := sm.Admit(ScopeRequest{
		Kind: "tool", Frozen: ScopePermission{Sandbox: "workspace-write"},
		Write: DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo", Resource: "src/a.go"}}},
	}); dec.Allowed {
		t.Fatalf("daemon/远程未停时同域写仍必须阻断: %+v", dec)
	}
}

func TestNoParentExitOrTimeoutBecomesStopProof(t *testing.T) {
	base := agent.NewStopFacts()
	base.Requested = true
	base.DeliveryReceipt = true
	base.ProcessTreeReaped = true
	base.ClosedOutputs = true
	if d := EvaluateStopProofWithTimeout(base, true); d.Stopped {
		t.Fatalf("ctx 超时/超期等待本身绝不成为停止证明: %+v", d)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Millisecond)
	defer cancel()
	time.Sleep(5 * time.Millisecond)
	if ctx.Err() == nil {
		t.Fatal("预期 ctx 已超时")
	}
	if d := EvaluateStopProof(base); d.Stopped {
		t.Fatalf("缺工具/效果证据与 Unknown 清单非空时不得判 Stopped: %+v", d)
	}

	noObs := base
	noObs.UnknownTools, noObs.UnknownEffects, noObs.UnknownScopes = nil, nil, nil
	if d := EvaluateStopProof(noObs); d.Stopped {
		t.Fatalf("缺 ToolEvidence/EffectEvidence/ObservedAt 不得判 Stopped: %+v", d)
	}

	full := base
	full.ToolEvidence = []agent.Evidence{{Source: "entry", TestID: "no-more-work", Artifact: "tool-quiesced", ObservedAt: time.Now()}}
	full.EffectEvidence = []agent.Evidence{{Source: "effect", TestID: "effect-receipt", Artifact: "sha256:done", ObservedAt: time.Now()}}
	full.UnknownTools, full.UnknownEffects, full.UnknownScopes = nil, nil, nil
	full.ObservedAt = time.Now()
	if d := EvaluateStopProof(full); !d.Stopped {
		t.Fatalf("具名证据齐全且无 Unknown 时应判 Stopped: %+v", d)
	}
	if d := EvaluateStopProofWithTimeout(full, true); d.Stopped {
		t.Fatalf("超时标志不得判 Stopped: %+v", d)
	}
}

func TestGhostWriterPreventsOverlapUntilScopeShownSettled(t *testing.T) {
	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sm.Close() }()

	_, err = sm.Reserve(ScopeIntent{
		IntentID: "ghost-1", Member: "coder.1", RunID: "run-g1", SessionID: "s-g1",
		RepoIdentity: "repo-main", Paths: []string{"pkg/a"}, Deps: []string{"cache-x"}, Revision: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sm.RequestCancel("ghost-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := sm.RecordStopFacts("ghost-1", agent.StopFacts{
		Requested: true, ProcessTreeReaped: true, ClosedOutputs: true,
		UnknownTools: []string{"t"}, ObservedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	overlap := ScopeRequest{
		Kind: "tool", Frozen: ScopePermission{Sandbox: "workspace-write"}, RepoIdentity: "repo-main",
		Write: DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo-main", Resource: "pkg/a/file.go"}}},
	}
	if dec := sm.Admit(overlap); dec.Allowed || dec.Status != ScopeBlocked {
		t.Fatalf("未证实停止的幽灵写者必须持续阻止同域重叠写: %+v", dec)
	}

	// entry-no-more-work 覆盖 pkg/a 子树释放该 path 写键（但不置整体 Settled，且 Cancelling 仍阻断其它共享调用）。
	if _, err := sm.ApplyEvidence(ScopeEvidence{
		IntentID: "ghost-1", ScopeRef: DomainScopeRef(DomainKey{Kind: "path", Identity: "repo-main", Resource: "pkg/a"}),
		Kind: "entry-no-more-work", Verified: true, Ref: "proof://entry/123", Revision: 2, Subtree: true,
	}); err != nil {
		t.Fatalf("ApplyEvidence path: %v", err)
	}
	// 预留自身仍处 Cancelling：新写动作在 Cancelling 期间受共享屏障阻断。
	if dec := sm.Admit(overlap); dec.Allowed {
		t.Fatalf("Cancelling 未结束前即使单键已释放也不放行共享写: %+v", dec)
	}

	// 提供完整停证，释放 deps cache-x，并核对未闭合项仍阻止 Settled。
	if _, err := sm.RecordStopFacts("ghost-1", agent.StopFacts{
		DeliveryReceipt: true,
		ToolEvidence:    []agent.Evidence{{Source: "tool", TestID: "closed", Artifact: "ok", ObservedAt: time.Now()}},
		EffectEvidence:  []agent.Evidence{{Source: "effect", TestID: "done", Artifact: "sha256:1", ObservedAt: time.Now()}},
		ObservedAt:      time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	// 旧 StopFacts 中的 UnknownTools:["t"] 取并集保留 -> 仍阻止 Settled（保守正确）。
	if _, err := sm.ApplyEvidence(ScopeEvidence{
		IntentID: "ghost-1", EffectID: "t", ScopeRef: "unknown:t",
		Kind: "entry-no-more-work", Verified: true, Ref: "proof://tool/t", Revision: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sm.ApplyEvidence(ScopeEvidence{
		IntentID: "ghost-1", ScopeRef: DomainScopeRef(DomainKey{Kind: "deps", Identity: "repo-main", Resource: "cache-x"}),
		Kind: "executor-closed", Verified: true, Ref: "proof://exec/closed", Revision: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sm.EvaluateAndSettle("ghost-1"); err == nil {
		// StopFacts.UnknownTools 仍非空，EvaluateStopProof 不允许 Stopped=true。
		t.Fatal("StopFacts 仍有 UnknownTools 时 EvaluateAndSettle 必须拒绝")
	}
	// 新预留验证正向 Settled（无未闭合 Unknown，写键被 entry-no-more-work 全部覆盖 + 完整停证）。
	if _, err := sm.Reserve(ScopeIntent{IntentID: "g2", Member: "m", RunID: "r2", RepoIdentity: "repo-main", Paths: []string{"p"}, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := sm.RequestCancel("g2"); err != nil {
		t.Fatal(err)
	}
	if _, err := sm.RecordStopFacts("g2", agent.StopFacts{
		DeliveryReceipt: true, ProcessTreeReaped: true, ClosedOutputs: true,
		ToolEvidence:   []agent.Evidence{{Source: "t", TestID: "q", Artifact: "1", ObservedAt: time.Now()}},
		EffectEvidence: []agent.Evidence{{Source: "e", TestID: "q", Artifact: "2", ObservedAt: time.Now()}},
		ObservedAt:     time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sm.ApplyEvidence(ScopeEvidence{
		IntentID: "g2", ScopeRef: DomainScopeRef(DomainKey{Kind: "path", Identity: "repo-main", Resource: "p"}),
		Kind: "entry-no-more-work", Verified: true, Ref: "proof://g2/p", Revision: 1, Subtree: true,
	}); err != nil {
		t.Fatal(err)
	}
	settled, err := sm.EvaluateAndSettle("g2")
	if err != nil || settled.Phase != ScopePhaseSettled {
		t.Fatalf("完整停证与全域释放后 EvaluateAndSettle 应成功: %+v err=%v", settled, err)
	}
	// 与仍处 Cancelling 的 ghost-1 不同，g2 已 Settled，在独立干净目录上与 disjoint 其它墓碑核对放行。
	smClean, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = smClean.Close() }()
	_, err = smClean.Reserve(ScopeIntent{IntentID: "g-done", Member: "m", RunID: "r3", RepoIdentity: "repo-main", Paths: []string{"pkg/a"}, Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := smClean.RequestCancel("g-done"); err != nil {
		t.Fatal(err)
	}
	if _, err := smClean.RecordStopFacts("g-done", agent.StopFacts{
		DeliveryReceipt: true, ProcessTreeReaped: true, ClosedOutputs: true,
		ToolEvidence:   []agent.Evidence{{Source: "t", TestID: "q", Artifact: "1", ObservedAt: time.Now()}},
		EffectEvidence: []agent.Evidence{{Source: "e", TestID: "q", Artifact: "2", ObservedAt: time.Now()}},
		ObservedAt:     time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := smClean.ApplyEvidence(ScopeEvidence{
		IntentID: "g-done", ScopeRef: DomainScopeRef(DomainKey{Kind: "path", Identity: "repo-main", Resource: "pkg/a"}),
		Kind: "entry-no-more-work", Verified: true, Ref: "proof://gdone/p", Revision: 1, Subtree: true,
	}); err != nil {
		t.Fatal(err)
	}
	if ts, err := smClean.EvaluateAndSettle("g-done"); err != nil || ts.Phase != ScopePhaseSettled {
		t.Fatalf("g-done 应成功 Settled: %+v %v", ts, err)
	}
	if dec := smClean.Admit(overlap); !dec.Allowed {
		t.Fatalf("写者停证闭合且 Settled 后同域写应放行: %+v", dec)
	}
}

func TestAbandonRequiresPromptUserDecisionAndNeverClearsTombstone(t *testing.T) {
	dir := t.TempDir()
	m1, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = m1.Reserve(ScopeIntent{
		IntentID: "ab-1", Member: "coder.1", RunID: "run-1", RepoIdentity: "repo",
		Paths: []string{"a"}, UnknownKinds: []string{"unknown-daemon"}, UnknownWrite: true, Revision: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, bad := range []AbandonRequest{
		{IntentID: "ab-1", Confirmed: false, Reason: "用户等不及", Actor: "user", Now: time.Now()},
		{IntentID: "ab-1", Confirmed: true, Reason: "", Actor: "user", Now: time.Now()},
		{IntentID: "ab-1", Confirmed: true, Reason: "放弃等待", Actor: "", Now: time.Now()},
	} {
		if _, err := m1.Abandon(bad); err == nil {
			t.Fatalf("非法 AbandonRequest 必须拒绝: %+v", bad)
		}
	}

	ts, err := m1.Abandon(AbandonRequest{
		IntentID: "ab-1", Confirmed: true, Reason: "外部远程任务无法即时确认，用户放弃等待",
		Actor: "user:admin", Now: time.Now(),
	})
	if err != nil {
		t.Fatalf("合法 Abandon 失败: %v", err)
	}
	if ts.Phase != ScopePhaseAbandoned || ts.AbandonActor != "user:admin" || ts.AbandonReason == "" || ts.Warning == "" {
		t.Fatalf("Abandoned 墓碑须保留阶段、actor、原因与警告: %+v", ts)
	}
	if err := m1.Close(); err != nil {
		t.Fatal(err)
	}

	m2, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m2.Close() }()
	after, ok, err := m2.Tombstone("ab-1")
	if err != nil || !ok || after.Phase != ScopePhaseAbandoned || after.Warning == "" {
		t.Fatalf("重启后 Abandoned 墓碑或警告丢失: ok=%v err=%v ts=%+v", ok, err, after)
	}
	audit, err := m2.Store().LoadAudit()
	if err != nil || len(audit) != 1 || audit[0].Actor != "user:admin" {
		t.Fatalf("放弃等待独立审计未持久化: %+v err=%v", audit, err)
	}
	if _, err := m2.ApplyEvidence(ScopeEvidence{
		IntentID: "ab-1", ScopeRef: DomainScopeRef(DomainKey{Kind: "path", Identity: "repo", Resource: "a"}),
		Kind: "entry-no-more-work", Verified: true, Ref: "proof://late/1", Revision: 1, Subtree: true,
	}); err != nil {
		t.Fatalf("Abandoned 后接收部分证据不应报错: %v", err)
	}
	if after, _, _ := m2.Tombstone("ab-1"); after.Phase != ScopePhaseAbandoned || after.Warning == "" {
		t.Fatalf("Abandoned Phase 与警告不可被后续证据抹掉: %+v", after)
	}
	if _, err := m2.EvaluateAndSettle("ab-1"); err == nil {
		t.Fatal("Abandoned 预留不允许 Settled")
	}
	if dec := m2.Admit(ScopeRequest{
		Kind: "tool", Frozen: ScopePermission{Sandbox: "workspace-write"},
		Write: DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo", Resource: "other/y.go"}}},
	}); dec.Allowed {
		t.Fatalf("Abandoned 不消 Unknown 阻断，其它路径写同样受阻: %+v", dec)
	}
}

func TestToolAndEffectEvidenceOnlyUnlocksCoveredScope(t *testing.T) {
	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sm.Close() }()

	_, err = sm.Reserve(ScopeIntent{
		IntentID: "ev-1", Member: "m1", RunID: "r1", RepoIdentity: "repo",
		Paths: []string{"src/x.go", "src/y.go", "src/z.go"}, Revision: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sm.RequestCancel("ev-1"); err != nil {
		t.Fatal(err)
	}
	if dec := sm.Admit(ScopeRequest{
		Kind: "tool", ToolName: "fs/read_text_file",
		Read:   DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo", Resource: "src/x.go"}}},
		Write:  DomainSet{Complete: true},
		Frozen: ScopePermission{Sandbox: "read-only"},
	}); dec.Allowed {
		t.Fatalf("Cancelling 阶段只读共享工具请求也应受限: %+v", dec)
	}

	refX := DomainScopeRef(DomainKey{Kind: "path", Identity: "repo", Resource: "src/x.go"})
	// 非法证据必须显式返回 error（C1/C3）。
	for _, badEv := range []ScopeEvidence{
		{IntentID: "ev-1", ScopeRef: refX, Kind: "effect-receipt-hash", Verified: false, Ref: "r1"},
		{IntentID: "wrong-intent", ScopeRef: refX, Kind: "effect-receipt-hash", Verified: true, Ref: "r2"},
		{IntentID: "ev-1", ScopeRef: "path:repo:src/other.go", Kind: "effect-receipt-hash", Verified: true, Ref: "r3"},
	} {
		if _, err := sm.ApplyEvidence(badEv); err == nil {
			t.Fatalf("非法证据必须返回 error: %+v", badEv)
		}
	}

	// C3：effect-receipt-hash 只记 ProofRefs，不释放写域供后续写者进入。
	if _, err := sm.ApplyEvidence(ScopeEvidence{
		IntentID: "ev-1", EffectID: "eff-x", ScopeRef: refX, Kind: "effect-receipt-hash",
		Verified: true, Ref: "receipt://sha256/x", Revision: 5,
	}); err != nil {
		t.Fatal(err)
	}
	if released, _ := sm.IsScopeReleased("ev-1", DomainKey{Kind: "path", Identity: "repo", Resource: "src/x.go"}); released {
		t.Fatal("effect-receipt-hash 不得单独释放写键供后续写者进入")
	}

	// 提供 executor-closed 精确覆盖 x.go：只解锁 x.go，不解锁 y.go/z.go，且不置整体 Settled。
	if _, err := sm.ApplyEvidence(ScopeEvidence{
		IntentID: "ev-1", ScopeRef: refX, Kind: "executor-closed",
		Verified: true, Ref: "proof://executor/x-closed", Revision: 5,
	}); err != nil {
		t.Fatal(err)
	}
	if released, err := sm.IsScopeReleased("ev-1", DomainKey{Kind: "path", Identity: "repo", Resource: "src/x.go"}); err != nil || !released {
		t.Fatalf("executor-closed 精确覆盖后 x.go 应释放: released=%v err=%v", released, err)
	}
	for _, p := range []string{"src/y.go", "src/z.go"} {
		if released, _ := sm.IsScopeReleased("ev-1", DomainKey{Kind: "path", Identity: "repo", Resource: p}); released {
			t.Fatalf("未覆盖的 %s 不得被释放", p)
		}
	}
	if ts, _, _ := sm.Tombstone("ev-1"); ts.Phase == ScopePhaseSettled {
		t.Fatalf("局部证据释放不得将整体 Phase 置为 Settled: %+v", ts)
	}

	// ManualResolve 只释放明确列出的 y.go，不连带释放 z.go，也不改 Settled。
	if _, err := sm.ManualResolve(ManualResolve{IntentID: "ev-1", ScopeRef: DomainScopeRef(DomainKey{Kind: "path", Identity: "repo", Resource: "src/y.go"}), Confirmed: true, EvidenceRef: "manual://ticket/1"}); err != nil {
		t.Fatal(err)
	}
	if released, _ := sm.IsScopeReleased("ev-1", DomainKey{Kind: "path", Identity: "repo", Resource: "src/y.go"}); !released {
		t.Fatal("ManualResolve 指定的 src/y.go 应释放")
	}
	if released, _ := sm.IsScopeReleased("ev-1", DomainKey{Kind: "path", Identity: "repo", Resource: "src/z.go"}); released {
		t.Fatal("ManualResolve 不得连带释放未列出的 src/z.go")
	}
	if _, err := sm.ManualResolve(ManualResolve{IntentID: "ev-1", Confirmed: true, EvidenceRef: "x"}); err == nil {
		t.Fatal("ManualResolve 缺 ScopeRef 必须拒绝")
	}
	// z.go 用 ManualResolve 单独释放后，仍因停证未齐而 EvaluateAndSettle 拒绝。
	if _, err := sm.ManualResolve(ManualResolve{IntentID: "ev-1", ScopeRef: DomainScopeRef(DomainKey{Kind: "path", Identity: "repo", Resource: "src/z.go"}), Confirmed: true, EvidenceRef: "manual://ticket/2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := sm.EvaluateAndSettle("ev-1"); err == nil {
		t.Fatal("停证未满足时即使全部写键已释放也不得 Settled")
	}
}

func TestNewSessionDoesNotClearCrossSessionTombstone(t *testing.T) {
	dir := t.TempDir()
	m1, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = m1.Reserve(ScopeIntent{
		IntentID: "cross-1", Member: "coder.1", RunID: "run-A", SessionID: "sess-A",
		RepoIdentity: "repo-main", Paths: []string{"repo\\a\\sub"}, Deps: []string{"pkg-cache"},
		Revision: 11,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m1.Close(); err != nil {
		t.Fatal(err)
	}

	// 跨正式 store.Store 实例核验 OpenTombstones 可见未释放墓碑。
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	openTS, err := st.OpenTombstones(scopeInternalRunID)
	if err != nil || len(openTS) == 0 {
		t.Fatalf("跨实例 store.Open OpenTombstones 为空: %v", err)
	}
	_ = st.Close()

	m2, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m2.Close() }()

	if _, ok, err := m2.Tombstone("cross-1"); err != nil || !ok {
		t.Fatalf("重开实例后墓碑必须存在: ok=%v err=%v", ok, err)
	}

	dec := m2.Admit(ScopeRequest{
		Plan: agent.ActionPlan{MemberID: "coder.2"}, Member: "coder.2",
		SessionID: "sess-B", RunID: "run-B", Kind: "tool", RepoIdentity: "repo-main", ScopeRevision: 11,
		Write:  DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo-main", Resource: NormalizeScopePath("./repo/a/./sub/child.go")}}},
		Frozen: ScopePermission{Sandbox: "workspace-write"},
	})
	if dec.Allowed {
		t.Fatalf("新会话与路径别名不得清除跨会话 tombstone: %+v", dec)
	}
	depDec := m2.Admit(ScopeRequest{
		SessionID: "sess-C", Kind: "tool", RepoIdentity: "other-repo",
		Write:  DomainSet{Complete: true, Keys: []DomainKey{{Kind: "deps", Identity: "repo-main", Resource: "pkg-cache"}}},
		Frozen: ScopePermission{Sandbox: "workspace-write"},
	})
	if depDec.Allowed {
		t.Fatalf("共享 deps 域跨仓库仍应阻断: %+v", depDec)
	}
}

func TestUnsupportedPauseAndResumeOfferHonestActions(t *testing.T) {
	noPause := PauseCapability{Caps: agent.Caps{Resume: false}, PauseSupported: false}
	if CanPause(noPause) {
		t.Fatal("Caps.Resume=false 时 CanPause 必须为 false")
	}
	actions := AvailablePauseActions(noPause)
	if len(actions) == 0 {
		t.Fatal("不支持暂停恢复时仍须给出诚实可操作项")
	}
	kinds := map[string]bool{}
	for _, a := range actions {
		kinds[a.Kind] = true
		if a.Kind == "pause-resume" || a.AutoRestart {
			t.Fatalf("不支持暂停/恢复时不得提供保证恢复暂停或自动重启项: %+v", a)
		}
	}
	if !kinds["cancel"] || (!kinds["abandon"] && !kinds["observe"]) {
		t.Fatalf("诚实动作须包含取消（收集停止证据），以及放弃等待或完成后查看: %+v", kinds)
	}

	half := PauseCapability{Caps: agent.Caps{Resume: true}, PauseSupported: false}
	if CanPause(half) {
		t.Fatal("PauseSupported=false 时 CanPause 必须为 false")
	}

	resumable := PauseCapability{Caps: agent.Caps{Resume: true}, PauseSupported: true}
	if !CanPause(resumable) {
		t.Fatal("Resume 与 PauseSupported 均真时 CanPause 应为真")
	}
	post := PostCancelActions(resumable)
	foundResumeOriginal := false
	for _, a := range post {
		if a.AutoRestart {
			t.Fatalf("取消后绝不自动重启已取消 step: %+v", a)
		}
		if a.Kind == "resume-original" {
			foundResumeOriginal = true
		}
	}
	if !foundResumeOriginal {
		t.Fatalf("支持 resume 的入口取消后应提示恢复原 session: %+v", post)
	}
	for _, a := range PostCancelActions(noPause) {
		if a.Kind == "resume-original" {
			t.Fatalf("不支持 resume 时不得提示恢复原 session: %+v", a)
		}
	}
}

func TestPartialSettlementLeavesOtherKeysBlocked(t *testing.T) {
	dir := t.TempDir()
	m1, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatal(err)
	}

	_, err = m1.Reserve(ScopeIntent{
		IntentID: "part-1", Member: "m1", RunID: "r1", RepoIdentity: "repo",
		Paths: []string{"work/a.txt", "work/b.txt", "work/c.txt"}, Deps: []string{"remote-lock"},
		Revision: 9,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m1.RequestCancel("part-1"); err != nil {
		t.Fatal(err)
	}

	refA := DomainScopeRef(DomainKey{Kind: "path", Identity: "repo", Resource: "work/a.txt"})
	// 1. receipt 证据：即使重开也不释放 A。
	if _, err := m1.ApplyEvidence(ScopeEvidence{
		IntentID: "part-1", EffectID: "eff-a", ScopeRef: refA, Kind: "effect-receipt-hash",
		Verified: true, Ref: "proof://receipt/a", Revision: 9,
	}); err != nil {
		t.Fatal(err)
	}
	if err := m1.Close(); err != nil {
		t.Fatal(err)
	}
	mTmp, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	if released, _ := mTmp.IsScopeReleased("part-1", DomainKey{Kind: "path", Identity: "repo", Resource: "work/a.txt"}); released {
		t.Fatal("receipt 证据后跨实例重开不得把 A 当已释放")
	}
	_ = mTmp.Close()

	// 2. 提供精确覆盖 A 的 executor-closed 证据，A 才被释放。
	m1b, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m1b.ApplyEvidence(ScopeEvidence{
		IntentID: "part-1", EffectID: "eff-a", ScopeRef: refA, Kind: "executor-closed",
		Verified: true, Ref: "proof://executor/a-closed", Revision: 9,
	}); err != nil {
		t.Fatal(err)
	}
	if err := m1b.Close(); err != nil {
		t.Fatal(err)
	}

	// 跨 Manager 实例从正式 store 磁盘重开核对。
	m2, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m2.Close() }()

	ts, ok, err := m2.Tombstone("part-1")
	if err != nil || !ok {
		t.Fatalf("重开读墓碑失败: ok=%v err=%v", ok, err)
	}
	if ts.Phase == ScopePhaseSettled {
		t.Fatalf("部分结算不得将整体 Phase 置为 Settled: %+v", ts)
	}
	// Cancelling 仍活跃时，任何共享写先被 Cancelling 全局屏障阻断。
	reqA := ScopeRequest{
		Kind: "tool", RepoIdentity: "repo", ScopeRevision: 9, Frozen: ScopePermission{Sandbox: "workspace-write"},
		Write: DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo", Resource: "work/a.txt"}}},
	}
	if dec := m2.Admit(reqA); dec.Allowed || dec.Status != ScopeBlocked {
		t.Fatalf("Cancelling 期间共享写必须阻断: %+v", dec)
	}

	keyA := DomainKey{Kind: "path", Identity: "repo", Resource: "work/a.txt"}
	keyB := DomainKey{Kind: "path", Identity: "repo", Resource: "work/b.txt"}
	keyC := DomainKey{Kind: "path", Identity: "repo", Resource: "work/c.txt"}
	keyDep := DomainKey{Kind: "deps", Identity: "repo", Resource: "remote-lock"}

	if released, err := m2.IsScopeReleased("part-1", keyA); err != nil || !released {
		t.Fatalf("跨实例重开后 A 应已释放: %v %v", released, err)
	}
	for _, k := range []DomainKey{keyB, keyC, keyDep} {
		if released, err := m2.IsScopeReleased("part-1", k); err != nil || released {
			t.Fatalf("跨实例重开后 %v 必须仍未释放: %v %v", k, released, err)
		}
	}

	if _, err := m2.ApplyEvidence(ScopeEvidence{
		IntentID: "part-1", ScopeRef: DomainScopeRef(keyB), Kind: "effect-receipt-hash", Verified: true, Ref: "stale", Revision: 8,
	}); !errors.Is(err, ErrScopeRevisionMismatch) {
		t.Fatalf("旧 revision 证据必须返回 ErrScopeRevisionMismatch，实际: %v", err)
	}
	if released, _ := m2.IsScopeReleased("part-1", keyB); released {
		t.Fatal("旧 revision 证据不得释放 keyB")
	}
}
