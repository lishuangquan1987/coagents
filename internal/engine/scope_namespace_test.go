package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// sharedScopeNamespaceStep 构造与真实初始写者同形的 step（同 run/session/step ID，不同数据根与仓库）。
func sharedScopeNamespaceStep(t *testing.T, repo string) (*RunState, *Step) {
	t.Helper()
	st := &RunState{ID: "ws-1-run-1", SessionID: "ws-1", Repo: repo, Cwd: repo}
	wt := filepath.Join(repo, ".coagents", "worktrees", "ws-1-run-1", "coder.c1")
	key := agent.DomainKey{Kind: "path", Identity: canonicalRepoIdentity(st), Resource: "src/a.txt"}
	step := &Step{
		StepSpec: StepSpec{
			ID: "step-pkg-WP-1-3", RunID: st.ID, WorkPackageID: "WP-1", MemberID: "coder.c1", Kind: StepKindInitial,
			Worktree: wt, Cwd: wt, OutboxOwns: []string{"outbox/report.md"},
			ActionPlan: agent.ActionPlan{ID: "ap-init", MemberID: "coder.c1", WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{key}}},
		},
		Status: StepQueued,
	}
	st.Steps = map[string]*Step{step.ID: step}
	st.StepOrder = []string{step.ID}
	st.Packages = map[string]*PackageState{"WP-1": {ID: "WP-1", Owns: []string{"src/a.txt"}, Assignee: "coder.c1", Status: PkgReworking}}
	return st, step
}

// TestSharedScopeDirNamespacesIntentIDsPerDataRoot 回归真实 E2E 暴露的“跨 data-dir 撞 scope 墓碑”：
// 桌面/CLI engine 后端显式把 ScopeDir 指向 <GlobalDir>/scope-barriers（与 LocalEngine 只读准入门共享）；
// 不同 -data-dir 的数据根各自生成 ws-1-run-1 与相同 step ID，若 IntentID 不含数据根命名空间，第二个
// 数据根会与旧数据根遗留的活跃/已释放墓碑撞 ID（reserve 报“已存在/拒绝复用旧 IntentID”）。
// 修复：显式共享 ScopeDir 时首次预留把数据根短哈希写进 Step.ScopeIntentID；不同数据根（即使同 step ID、
// 不同仓库）各有独立墓碑并可各自 Admit；同一数据根重开仍得到相同命名空间，不会绕过同根保护。
// 默认 ScopeDir（Store.Root()/scope-barriers）不命名空间，IntentID 保持 "scope-"+step.ID。
func TestSharedScopeDirNamespacesIntentIDsPerDataRoot(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "global-scope-barriers")
	rootA := filepath.Join(t.TempDir(), "engine-data-a")
	rootB := filepath.Join(t.TempDir(), "engine-data-b")
	rootC := filepath.Join(t.TempDir(), "engine-data-c")
	repoA, repoB, repoC := t.TempDir(), t.TempDir(), t.TempDir()

	openShared := func(root string) (*Engine, *store.Store) {
		st, err := store.Open(root)
		if err != nil {
			t.Fatalf("store.Open(%s): %v", root, err)
		}
		e, err := NewEngine(Config{Store: st, Runner: NoopRunner{}, ScopeDir: shared})
		if err != nil {
			_ = st.Close()
			t.Fatalf("NewEngine(%s, shared scope): %v", root, err)
		}
		return e, st
	}
	closeEngine := func(e *Engine, st *store.Store) {
		if err := e.Close(); err != nil {
			t.Errorf("engine.Close: %v", err)
		}
		_ = st.Close()
	}

	nsA := scopeIntentNamespaceForStore(rootA)
	nsB := scopeIntentNamespaceForStore(rootB)
	if nsA == "" || nsB == "" || nsA == nsB {
		t.Fatalf("distinct data roots must get distinct non-empty namespaces: A=%q B=%q", nsA, nsB)
	}

	// 数据根 A：真实共享 ScopeDir，首次预留把命名空间固化进步骤；Admit 自身写+outbox 放行。
	eA, stA := openShared(rootA)
	runA, stepA := sharedScopeNamespaceStep(t, repoA)
	if err := eA.reserveScopeTombstone(runA, stepA); err != nil {
		t.Fatalf("reserve data root A: %v", err)
	}
	if want := "scope-" + nsA + "-" + stepA.ID; stepA.ScopeIntentID != want {
		t.Fatalf("data root A must namespace its intent id: got %q want %q", stepA.ScopeIntentID, want)
	}
	tsA, ok, err := eA.scopes.Tombstone(scopeIntentID(stepA))
	if err != nil || !ok || tsA.Phase != ScopePhaseReserved {
		t.Fatalf("data root A tombstone missing/not reserved: ok=%v err=%v ts=%+v", ok, err, tsA)
	}
	keyA := append([]agent.DomainKey{runA.Steps[stepA.ID].ActionPlan.WriteKeys.Keys[0]}, outboxDomainKeys(runA, stepA)...)
	if dec := eA.scopes.Admit(ScopeRequest{
		IntentID: scopeIntentID(stepA), ScopeRevision: tsA.Revision, Member: "coder.c1", RunID: runA.ID,
		Kind: "tool", ToolName: "write", Plan: stepA.ActionPlan,
		Write: agent.DomainSet{Complete: true, Keys: keyA}, Frozen: ScopePermission{Sandbox: "workspace-write"},
	}); !dec.Allowed {
		t.Fatalf("data root A must admit its own reserved writes/outbox: %+v", dec)
	}
	// 模拟数据根 A 的包已发布并释放写键（墓碑仍在共享目录中处于 allReleased/reserved，未删除）；
	// 旧代码下新数据根 B 复用同一 IntentID 时 reserveScopeTombstone 会报“已全部释放，拒绝复用旧 IntentID”。
	runA.Packages["WP-1"].Status = PkgPublished
	eA.tryReleaseScope(runA, stepA)
	tsARel, okRel, errRel := eA.scopes.Tombstone(scopeIntentID(stepA))
	if errRel != nil || !okRel || !allTombstoneKeysReleased(tsARel) {
		t.Fatalf("data root A tombstone should stay present with all keys released: ok=%v err=%v ts=%+v", okRel, errRel, tsARel)
	}
	tsA = tsARel
	closeEngine(eA, stA)

	// 数据根 B（不同仓库，但同样的 ws-1-run-1 / step-pkg-WP-1-3）：修复前会被 A 已释放的旧 IntentID 拒绝预留。
	eB, stB := openShared(rootB)
	runB, stepB := sharedScopeNamespaceStep(t, repoB)
	if err := eB.reserveScopeTombstone(runB, stepB); err != nil {
		t.Fatalf("data root B must reserve its own namespaced intent even though A left an active tombstone: %v", err)
	}
	if want := "scope-" + nsB + "-" + stepB.ID; stepB.ScopeIntentID != want {
		t.Fatalf("data root B must namespace its intent id: got %q want %q", stepB.ScopeIntentID, want)
	}
	if stepB.ScopeIntentID == scopeIntentID(stepA) {
		t.Fatalf("data roots must not share one intent id: %q", stepB.ScopeIntentID)
	}
	tsB, ok, err := eB.scopes.Tombstone(scopeIntentID(stepB))
	if err != nil || !ok || tsB.Phase != ScopePhaseReserved {
		t.Fatalf("data root B tombstone missing/not reserved: ok=%v err=%v ts=%+v", ok, err, tsB)
	}
	if tsB.RunID != "ws-1-run-1" || tsB.Member != "coder.c1" {
		t.Fatalf("data root B tombstone should keep the same run/member shape: B=%+v A=%+v", tsB, tsA)
	}
	if tsB.RepoIdentity != canonicalRepoIdentity(runB) || tsB.RepoIdentity == tsA.RepoIdentity {
		t.Fatalf("data root B tombstone should be recorded under its own run/member/repo: B=%+v A=%+v", tsB, tsA)
	}
	// A 的旧墓碑仍在（共享目录未被清理）；B 的写键属于另一仓库身份，不与 A 的写键冲突，Admit 应放行。
	if tsA2, ok2, err2 := eB.scopes.Tombstone(scopeIntentID(stepA)); err2 != nil || !ok2 || tsA2.Phase != ScopePhaseReserved {
		t.Fatalf("data root A's tombstone must stay intact in the shared dir: ok=%v err=%v ts=%+v", ok2, err2, tsA2)
	}
	keyB := append([]agent.DomainKey{stepB.ActionPlan.WriteKeys.Keys[0]}, outboxDomainKeys(runB, stepB)...)
	admitB := func() ScopeDecision {
		return eB.scopes.Admit(ScopeRequest{
			IntentID: scopeIntentID(stepB), ScopeRevision: tsB.Revision, Member: "coder.c1", RunID: runB.ID,
			Kind: "tool", ToolName: "write", Plan: stepB.ActionPlan,
			Write: agent.DomainSet{Complete: true, Keys: keyB}, Frozen: ScopePermission{Sandbox: "workspace-write"},
		})
	}
	if dec := admitB(); !dec.Allowed {
		t.Fatalf("data root B must not be blocked by data root A's unrelated repo reservation: %+v", dec)
	}
	// B 发布释放自己的写键（同样把墓碑留在共享目录的 allReleased 状态），随后关闭引擎。
	runB.Packages["WP-1"].Status = PkgPublished
	eB.tryReleaseScope(runB, stepB)
	if tsBRel, ok, err := eB.scopes.Tombstone(scopeIntentID(stepB)); err != nil || !ok || !allTombstoneKeysReleased(tsBRel) {
		t.Fatalf("data root B tombstone should stay present with all keys released: ok=%v err=%v ts=%+v", ok, err, tsBRel)
	}
	closeEngine(eB, stB)

	// 同一数据根 B 重开：命名空间确定 → 生成的 IntentID 与磁盘上 B 已释放墓碑相同 → reserve 必须严格拒绝
	// （与旧行为一致，不因命名空间而丢失同根复用冲突保护；也不会误用 A 的墓碑）。
	eB2, stB2 := openShared(rootB)
	runB2, stepB2 := sharedScopeNamespaceStep(t, repoB)
	if err := eB2.reserveScopeTombstone(runB2, stepB2); err == nil {
		t.Fatalf("reopening the same data root must still hit its own active tombstone; got step intent %q", stepB2.ScopeIntentID)
	} else if !strings.Contains(err.Error(), "scope-"+nsB+"-"+stepB.ID) {
		t.Fatalf("same-root rejection must name the namespaced intent: %v", err)
	}
	closeEngine(eB2, stB2)

	// 默认 ScopeDir（空）→ Store.Root()/scope-barriers 已按数据根隔离，IntentID 保持旧的 "scope-"+step.ID。
	stC, err := store.Open(rootC)
	if err != nil {
		t.Fatalf("store.Open C: %v", err)
	}
	eC, err := NewEngine(Config{Store: stC, Runner: NoopRunner{}})
	if err != nil {
		_ = stC.Close()
		t.Fatalf("NewEngine default scope: %v", err)
	}
	runC, stepC := sharedScopeNamespaceStep(t, repoC)
	if err := eC.reserveScopeTombstone(runC, stepC); err != nil {
		t.Fatalf("reserve default-scope data root C: %v", err)
	}
	if stepC.ScopeIntentID != "" || scopeIntentID(stepC) != "scope-"+stepC.ID {
		t.Fatalf("default per-store scope dir must keep legacy intent id: field=%q id=%q", stepC.ScopeIntentID, scopeIntentID(stepC))
	}
	if ts, ok, err := eC.scopes.Tombstone("scope-" + stepC.ID); err != nil || !ok || ts.Phase != ScopePhaseReserved {
		t.Fatalf("default-scope legacy tombstone missing: ok=%v err=%v ts=%+v", ok, err, ts)
	}
	closeEngine(eC, stC)
}

// preReserveLegacyUnnamespacedScope 模拟旧版本在共享 ScopeDir 中留下的未命名空间墓碑（"scope-"+step.ID）。
func preReserveLegacyUnnamespacedScope(t *testing.T, shared string, run *RunState, step *Step) {
	t.Helper()
	sm, err := NewScopeManager(shared)
	if err != nil {
		t.Fatalf("open legacy scope manager: %v", err)
	}
	in := scopeIntentForStep(run, step)
	if in.IntentID != "scope-"+step.ID {
		t.Fatalf("setup: legacy intent id must be unsalted: %q", in.IntentID)
	}
	if _, err := sm.Reserve(in); err != nil {
		_ = sm.Close()
		t.Fatalf("reserve legacy tombstone: %v", err)
	}
	if err := sm.Close(); err != nil {
		t.Fatalf("close legacy scope manager: %v", err)
	}
}

// legacyScopeTombstoneAllReleased 模拟旧版本在共享 ScopeDir 中留下并已释放全部写键、但 Phase 仍 reserved 的
// 未命名空间墓碑（真实 E2E 报“已全部释放，拒绝复用旧 IntentID”的形态）。
func legacyScopeTombstoneAllReleased(t *testing.T, shared string, run *RunState, step *Step) {
	t.Helper()
	sm, err := NewScopeManager(shared)
	if err != nil {
		t.Fatalf("open legacy scope manager: %v", err)
	}
	defer func() { _ = sm.Close() }()
	in := scopeIntentForStep(run, step)
	if _, err := sm.Reserve(in); err != nil {
		t.Fatalf("reserve legacy tombstone: %v", err)
	}
	for i := 0; i < len(in.WriteKeys)+2; i++ {
		ts, ok, err := sm.Tombstone(in.IntentID)
		if err != nil || !ok {
			t.Fatalf("legacy tombstone missing during release: ok=%v err=%v", ok, err)
		}
		if allTombstoneKeysReleased(ts) {
			return
		}
		progressed := false
		for _, k := range ts.WriteKeys {
			rel, rerr := sm.IsScopeReleased(in.IntentID, k)
			if rerr != nil {
				t.Fatalf("IsScopeReleased legacy: %v", rerr)
			}
			if rel {
				continue
			}
			if _, aerr := sm.ApplyEvidence(ScopeEvidence{
				IntentID: in.IntentID, ScopeRef: DomainScopeRef(k), Kind: "executor-closed",
				Verified: true, Ref: "test-legacy-release", Revision: ts.Revision,
			}); aerr != nil {
				t.Fatalf("ApplyEvidence legacy: %v", aerr)
			}
			progressed = true
			break
		}
		if !progressed {
			t.Fatalf("legacy release made no progress: ts=%+v", ts)
		}
	}
	ts, ok, err := sm.Tombstone(in.IntentID)
	if err != nil || !ok || !allTombstoneKeysReleased(ts) {
		t.Fatalf("legacy tombstone should end allReleased: ok=%v err=%v ts=%+v", ok, err, ts)
	}
}

// persistScopeNamespaceRun 把合成 run 写入本 store 的 engine-state.json，模拟升级前已持久化的旧 run。
func persistScopeNamespaceRun(t *testing.T, st *store.Store, run *RunState) {
	t.Helper()
	dir := st.RunDir(run.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir run dir: %v", err)
	}
	if err := writeJSONAtomic(filepath.Join(dir, "engine-state.json"), persistedRun{Run: run}); err != nil {
		t.Fatalf("persist synthetic run: %v", err)
	}
}

// TestSharedScopeAdoptsLegacyUnnamespacedReservationForSameRepo 固化升级兼容：旧版本持久化的同仓库、同 step
// 未命名空间预留，新 Engine（显式共享 ScopeDir）必须继续沿用旧 ID，而不是另建同键的带命名空间预留；
// 否则旧 run 重启后的取消/收口会看不到旧墓碑，且新预期量会被旧预留判“未释放写域重叠”阻断。
func TestSharedScopeAdoptsLegacyUnnamespacedReservationForSameRepo(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared-scope")
	root := filepath.Join(t.TempDir(), "engine-data")
	repo := t.TempDir()
	run, step := sharedScopeNamespaceStep(t, repo)
	// 旧版本中曾启动的步骤：StartedAt 非零（持久化载入后可能被转为 interrupted/needs-human）。
	step.Status = StepInterrupted
	step.StartedAt = nowUTC()
	run.NeedsHuman = true
	preReserveLegacyUnnamespacedScope(t, shared, run, step)

	st, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	persistScopeNamespaceRun(t, st, run)
	e, err := NewEngine(Config{Store: st, Runner: NoopRunner{}, ScopeDir: shared})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewEngine shared scope: %v", err)
	}
	defer func() { _ = e.Close(); _ = st.Close() }()

	loaded := e.runs[run.ID]
	if loaded == nil || loaded.Steps[step.ID] == nil {
		t.Fatalf("setup: persisted run/step must be loaded from disk: run=%v", loaded != nil)
	}
	loadedStep := loaded.Steps[step.ID]
	if loadedStep.ScopeIntentID != "" {
		t.Fatalf("setup: persisted legacy step must have empty ScopeIntentID, got %q", loadedStep.ScopeIntentID)
	}
	if err := e.reserveScopeTombstone(loaded, loadedStep); err != nil {
		t.Fatalf("re-reserving a persisted legacy step must keep working: %v", err)
	}
	if loadedStep.ScopeIntentID != "" || scopeIntentID(loadedStep) != "scope-"+step.ID {
		t.Fatalf("same-repo legacy reservation must be adopted unsalted: field=%q id=%q", loadedStep.ScopeIntentID, scopeIntentID(loadedStep))
	}
	if ts, ok, err := e.scopes.Tombstone("scope-" + step.ID); err != nil || !ok || ts.Phase != ScopePhaseReserved {
		t.Fatalf("legacy tombstone must stay the active reservation: ok=%v err=%v ts=%+v", ok, err, ts)
	}
	salted := "scope-" + scopeIntentNamespaceForStore(root) + "-" + step.ID
	if _, ok, err := e.scopes.Tombstone(salted); err != nil || ok {
		t.Fatalf("must not create a second namespaced reservation for the adopted legacy step: ok=%v err=%v id=%s", ok, err, salted)
	}
}

// TestSharedScopeDoesNotAdoptLegacySameRepoFromAnotherDataRoot 回归 task-62 I-1：legacy 采用只能针对
// 本 store 启动时载入的既有步骤。另一数据根（即使同一仓库、同 run/step ID）留下的未命名空间墓碑（active
// 或 allReleased）不得被本进程新数据根的新步骤采用；新根必须使用自己的 salted IntentID 并成功预留。
func TestSharedScopeDoesNotAdoptLegacySameRepoFromAnotherDataRoot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release bool
	}{
		{name: "legacy_all_released_same_repo", release: true},
		{name: "legacy_active_same_repo", release: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared := filepath.Join(t.TempDir(), "shared-scope")
			repo := t.TempDir()
			runOld, stepOld := sharedScopeNamespaceStep(t, repo)
			if tc.release {
				legacyScopeTombstoneAllReleased(t, shared, runOld, stepOld)
			} else {
				preReserveLegacyUnnamespacedScope(t, shared, runOld, stepOld)
			}
			rootNew := filepath.Join(t.TempDir(), "engine-data-new")
			st, err := store.Open(rootNew)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			e, err := NewEngine(Config{Store: st, Runner: NoopRunner{}, ScopeDir: shared})
			if err != nil {
				_ = st.Close()
				t.Fatalf("NewEngine shared scope: %v", err)
			}
			defer func() { _ = e.Close(); _ = st.Close() }()
			runNew, stepNew := sharedScopeNamespaceStep(t, repo) // 同 repo、同 run/step ID 的新数据根
			if err := e.reserveScopeTombstone(runNew, stepNew); err != nil {
				t.Fatalf("new data root must not adopt another root's legacy same-repo tombstone: %v", err)
			}
			want := "scope-" + scopeIntentNamespaceForStore(rootNew) + "-" + stepNew.ID
			if stepNew.ScopeIntentID != want {
				t.Fatalf("new data root must use its own salted intent: got %q want %q", stepNew.ScopeIntentID, want)
			}
			if _, ok, terr := e.scopes.Tombstone(want); terr != nil || !ok {
				t.Fatalf("new salted tombstone missing: ok=%v err=%v", ok, terr)
			}
			// 旧根 legacy 墓碑保持原样（未被采用/未被改动）。
			tsOld, ok, terr := e.scopes.Tombstone("scope-" + stepOld.ID)
			if terr != nil || !ok || tsOld.RepoIdentity != canonicalRepoIdentity(runOld) {
				t.Fatalf("legacy tombstone from the other data root must remain intact: ok=%v err=%v ts=%+v", ok, terr, tsOld)
			}
			if tc.release != allTombstoneKeysReleased(tsOld) {
				t.Fatalf("legacy tombstone release state changed: release=%v ts=%+v", tc.release, tsOld)
			}
		})
	}
}

// TestSharedScopeDoesNotAdoptLegacyForNeverStartedQueuedStep 回归 task-63 Minor-1：本 store 载入但从未启动
// （StartedAt 为零、从未 reserve）的旧 queued 步骤不满足 legacyScopeSteps，因此即使共享目录存在另一数据根
// 同 repo 的 legacy 墓碑，也必须使用本根 salted IntentID 并成功预留，而不是沿用/撞上他根的 legacy 墓碑。
func TestSharedScopeDoesNotAdoptLegacyForNeverStartedQueuedStep(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared-scope")
	repo := t.TempDir()
	runOld, stepOld := sharedScopeNamespaceStep(t, repo)
	legacyScopeTombstoneAllReleased(t, shared, runOld, stepOld) // 另一数据根（同 repo）的旧 legacy allReleased

	root := filepath.Join(t.TempDir(), "engine-data-loaded-queued")
	st, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	runQ, stepQ := sharedScopeNamespaceStep(t, repo) // queued、StartedAt 零、从未启动
	if !stepQ.StartedAt.IsZero() || stepQ.Status != StepQueued {
		t.Fatalf("setup: expected never-started queued step: status=%s started=%v", stepQ.Status, stepQ.StartedAt)
	}
	persistScopeNamespaceRun(t, st, runQ)
	e, err := NewEngine(Config{Store: st, Runner: NoopRunner{}, ScopeDir: shared})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewEngine shared scope: %v", err)
	}
	defer func() { _ = e.Close(); _ = st.Close() }()
	loaded := e.runs[runQ.ID]
	if loaded == nil || loaded.Steps[stepQ.ID] == nil {
		t.Fatal("setup: persisted queued run/step must be loaded")
	}
	loadedStep := loaded.Steps[stepQ.ID]
	if loadedStep.ScopeIntentID != "" || !loadedStep.StartedAt.IsZero() {
		t.Fatalf("setup: loaded never-started step must keep empty ScopeIntentID and zero StartedAt: %+v", loadedStep.StepSpec)
	}
	if err := e.reserveScopeTombstone(loaded, loadedStep); err != nil {
		t.Fatalf("never-started loaded step must not adopt another root's legacy tombstone: %v", err)
	}
	want := "scope-" + scopeIntentNamespaceForStore(root) + "-" + stepQ.ID
	if loadedStep.ScopeIntentID != want {
		t.Fatalf("never-started loaded step must use its own salted intent: got %q want %q", loadedStep.ScopeIntentID, want)
	}
	if _, ok, terr := e.scopes.Tombstone(want); terr != nil || !ok {
		t.Fatalf("new salted tombstone missing: ok=%v err=%v", ok, terr)
	}
	tsOld, ok, terr := e.scopes.Tombstone("scope-" + stepOld.ID)
	if terr != nil || !ok || !allTombstoneKeysReleased(tsOld) {
		t.Fatalf("foreign legacy tombstone must stay intact/allReleased: ok=%v err=%v ts=%+v", ok, terr, tsOld)
	}
}

// TestSharedScopeNamespaceStableAcrossJunctionAlias 回归 task-62 I-2：Windows EvalSymlinks 不解析 junction，
// 同一数据根经 junction 别名访问时必须得到相同命名空间（普通 symlink 由 EvalSymlinks 解析）。
// 引擎级复现：经真实路径预留/发布释放 salted 墓碑后，经 junction 别名重开同一数据根，必须命中自己的
// allReleased salted 墓碑并拒绝复用，而不是得到新命名空间、绕过同根复用保护并遗留孤儿墓碑。
func TestSharedScopeNamespaceStableAcrossJunctionAlias(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "data-real")
	if err := os.MkdirAll(realRoot, 0o700); err != nil {
		t.Fatalf("mkdir real data root: %v", err)
	}
	linkRoot := filepath.Join(base, "data-link")
	makeAutoCommitLink(t, linkRoot, realRoot)
	nsReal := scopeIntentNamespaceForStore(realRoot)
	if nsReal == "" {
		t.Fatal("namespace must not be empty")
	}
	if nsLink := scopeIntentNamespaceForStore(linkRoot); nsLink != nsReal {
		t.Fatalf("junction alias must map to the same namespace: real=%q link=%q", nsReal, nsLink)
	}
	if nsTrail := scopeIntentNamespaceForStore(linkRoot + string(os.PathSeparator)); nsTrail != nsReal {
		t.Fatalf("trailing separator must not change the namespace: got %q want %q", nsTrail, nsReal)
	}

	shared := filepath.Join(t.TempDir(), "shared-scope")
	repo := t.TempDir()
	want := "scope-" + nsReal + "-step-pkg-WP-1-3"
	st1, err := store.Open(realRoot)
	if err != nil {
		t.Fatalf("store.Open(real): %v", err)
	}
	e1, err := NewEngine(Config{Store: st1, Runner: NoopRunner{}, ScopeDir: shared})
	if err != nil {
		_ = st1.Close()
		t.Fatalf("NewEngine(real): %v", err)
	}
	run1, step1 := sharedScopeNamespaceStep(t, repo)
	if err := e1.reserveScopeTombstone(run1, step1); err != nil {
		t.Fatalf("reserve via real path: %v", err)
	}
	if step1.ScopeIntentID != want {
		t.Fatalf("real path must produce expected salted intent: got %q want %q", step1.ScopeIntentID, want)
	}
	run1.Packages["WP-1"].Status = PkgPublished
	e1.tryReleaseScope(run1, step1)
	if ts, ok, terr := e1.scopes.Tombstone(want); terr != nil || !ok || !allTombstoneKeysReleased(ts) {
		t.Fatalf("real-path tombstone should be present with all keys released: ok=%v err=%v ts=%+v", ok, terr, ts)
	}
	if cerr := e1.Close(); cerr != nil {
		t.Fatalf("close real-path engine: %v", cerr)
	}
	_ = st1.Close()

	st2, err := store.Open(linkRoot)
	if err != nil {
		t.Fatalf("store.Open(link): %v", err)
	}
	e2, err := NewEngine(Config{Store: st2, Runner: NoopRunner{}, ScopeDir: shared})
	if err != nil {
		_ = st2.Close()
		t.Fatalf("NewEngine(link): %v", err)
	}
	defer func() { _ = e2.Close(); _ = st2.Close() }()
	run2, step2 := sharedScopeNamespaceStep(t, repo)
	err = e2.reserveScopeTombstone(run2, step2)
	if err == nil {
		t.Fatalf("reopening via junction alias must still hit its own released salted tombstone; got intent %q", step2.ScopeIntentID)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("junction-alias rejection must name the same salted intent %q: %v", want, err)
	}
}

// TestSharedScopeDoesNotAdoptLegacyReservationFromAnotherRepo 固化混合版本/多数据根边界：共享目录里来自
// 另一仓库的旧未命名空间墓碑不得捕获新数据根的步骤；新步骤应使用带命名空间的 IntentID 并成功预留，
// 不受另一仓库旧预留（不同写键身份）影响。
func TestSharedScopeDoesNotAdoptLegacyReservationFromAnotherRepo(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared-scope")
	rootNew := filepath.Join(t.TempDir(), "engine-data-new")
	repoOld, repoNew := t.TempDir(), t.TempDir()
	runOld, stepOld := sharedScopeNamespaceStep(t, repoOld)
	preReserveLegacyUnnamespacedScope(t, shared, runOld, stepOld)

	st, err := store.Open(rootNew)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	e, err := NewEngine(Config{Store: st, Runner: NoopRunner{}, ScopeDir: shared})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewEngine shared scope: %v", err)
	}
	defer func() { _ = e.Close(); _ = st.Close() }()
	runNew, stepNew := sharedScopeNamespaceStep(t, repoNew)
	if err := e.reserveScopeTombstone(runNew, stepNew); err != nil {
		t.Fatalf("new data root must not be captured by another repo's legacy tombstone: %v", err)
	}
	if want := "scope-" + scopeIntentNamespaceForStore(rootNew) + "-" + stepNew.ID; stepNew.ScopeIntentID != want {
		t.Fatalf("new data root must use its own namespaced intent: got %q want %q", stepNew.ScopeIntentID, want)
	}
	if scopeIntentID(stepNew) == "scope-"+stepNew.ID {
		t.Fatal("new data root must not resolve to the legacy saltless intent id")
	}
	keyNew := append([]agent.DomainKey{stepNew.ActionPlan.WriteKeys.Keys[0]}, outboxDomainKeys(runNew, stepNew)...)
	tsNew, ok, err := e.scopes.Tombstone(scopeIntentID(stepNew))
	if err != nil || !ok {
		t.Fatalf("new namespaced tombstone missing: ok=%v err=%v", ok, err)
	}
	if dec := e.scopes.Admit(ScopeRequest{
		IntentID: scopeIntentID(stepNew), ScopeRevision: tsNew.Revision, Member: "coder.c1", RunID: runNew.ID,
		Kind: "tool", ToolName: "write", Plan: stepNew.ActionPlan,
		Write: agent.DomainSet{Complete: true, Keys: keyNew}, Frozen: ScopePermission{Sandbox: "workspace-write"},
	}); !dec.Allowed {
		t.Fatalf("new data root writes/outbox must be admitted despite another repo's legacy reservation: %+v", dec)
	}
	// 另一仓库旧墓碑仍在且不被改动。
	if tsOld, ok, err := e.scopes.Tombstone("scope-" + stepOld.ID); err != nil || !ok || tsOld.Phase != ScopePhaseReserved || tsOld.RepoIdentity != canonicalRepoIdentity(runOld) {
		t.Fatalf("legacy reservation from another repo must remain intact: ok=%v err=%v ts=%+v", ok, err, tsOld)
	}
}
