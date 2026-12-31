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
// 修复：显式共享 ScopeDir 时首次预留把数据根短哈希 + runID 写进 Step.ScopeIntentID；不同数据根（即使同
// step ID、不同仓库）各有独立墓碑并可各自 Admit；同一数据根重开仍得到相同命名空间，不会绕过同根保护。
// 同一数据根的不同 run 复用同一 stepID 时 runID 使 IntentID 不同（Round98 跨 run 撞车修复）；
// 默认 ScopeDir（Store.Root()/scope-barriers）同样使用含 runID 的 "scope-<runID>-<stepID>"。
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
	if want := "scope-" + nsA + "-" + runA.ID + "-" + stepA.ID; stepA.ScopeIntentID != want {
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
	if want := "scope-" + nsB + "-" + runB.ID + "-" + stepB.ID; stepB.ScopeIntentID != want {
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
	} else if !strings.Contains(err.Error(), "scope-"+nsB+"-"+runB2.ID+"-"+stepB.ID) {
		t.Fatalf("same-root rejection must name the namespaced intent: %v", err)
	}
	closeEngine(eB2, stB2)

	// 默认 ScopeDir（空）→ Store.Root()/scope-barriers 也按 runID 派生新步骤 IntentID，防同根重开后新 run
	// 复用旧 run 的 stepID 时撞上旧预留。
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
	wantC := "scope-" + runC.ID + "-" + stepC.ID
	if stepC.ScopeIntentID != wantC {
		t.Fatalf("default per-store scope dir must use run-scoped intent id: got=%q want=%q", stepC.ScopeIntentID, wantC)
	}
	if ts, ok, err := eC.scopes.Tombstone(wantC); err != nil || !ok || ts.Phase != ScopePhaseReserved {
		t.Fatalf("default-scope run-scoped tombstone missing: ok=%v err=%v ts=%+v", ok, err, ts)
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

// TestSharedScopeAdoptsLegacyUnnamespacedReservationAcrossRepoAlias 固化 legacy 采用的身份别名感知：
// 旧版本持久化墓碑的 RepoIdentity 是真实路径，升级后同 store 载入的已启动步骤经 junction/symlink 别名
// 表达同一物理 repo 时，仍必须沿用旧未命名空间预约（否则另建 salted 预留会与旧预约冲突或重复预留）。
func TestSharedScopeAdoptsLegacyUnnamespacedReservationAcrossRepoAlias(t *testing.T) {
	base := t.TempDir()
	realRepo := filepath.Join(base, "real-repo")
	if err := os.MkdirAll(realRepo, 0o755); err != nil {
		t.Fatalf("mkdir real repo: %v", err)
	}
	alias := filepath.Join(base, "alias-repo")
	makeAutoCommitLink(t, alias, realRepo)
	shared := filepath.Join(base, "shared-scope")
	root := filepath.Join(base, "engine-data")
	run, step := sharedScopeNamespaceStep(t, realRepo)
	step.Status = StepInterrupted
	step.StartedAt = nowUTC()
	run.NeedsHuman = true
	// 旧版本墓碑保存真实 repo 身份（旧代码当时以 realRepo 运行并预留）。
	preReserveLegacyUnnamespacedScope(t, shared, run, step)

	// 升级后的持久化 run 改以别名路径表达同一物理 repo。
	run.Repo = alias
	run.Cwd = alias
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
	if canonicalRepoIdentity(loaded) == realRepo || !sameDomainLocation(loaded.Repo, realRepo) {
		t.Fatalf("setup: loaded run must use a real alias of the legacy repo: loaded=%q legacy=%q", canonicalRepoIdentity(loaded), realRepo)
	}
	if err := e.reserveScopeTombstone(loaded, loadedStep); err != nil {
		t.Fatalf("re-reserving a persisted legacy step via repo alias must keep working: %v", err)
	}
	if loadedStep.ScopeIntentID != "" || scopeIntentID(loadedStep) != "scope-"+step.ID {
		t.Fatalf("alias same physical repo legacy reservation must be adopted unsalted: field=%q id=%q", loadedStep.ScopeIntentID, scopeIntentID(loadedStep))
	}
	if ts, ok, terr := e.scopes.Tombstone("scope-" + step.ID); terr != nil || !ok || ts.Phase != ScopePhaseReserved || ts.RepoIdentity != realRepo {
		t.Fatalf("legacy tombstone must stay the active reservation with original identity: ok=%v err=%v ts=%+v", ok, terr, ts)
	}
	salted := "scope-" + scopeIntentNamespaceForStore(root) + "-" + step.ID
	if _, ok, terr := e.scopes.Tombstone(salted); terr != nil || ok {
		t.Fatalf("alias adoption must not create a second namespaced reservation: ok=%v err=%v id=%s", ok, terr, salted)
	}

	// adopted alias 的旧 writer 完成后，闭合判据必须把 stored real outbox 键与当前 alias outbox 键识别为同一
	// 物理键（否则 packageClosableWriterSteps 返回空、发布被保守阻断）；allowed 仍返回 stored real 引用。
	loadedStep.Status = StepDone
	loadedStep.WriteState = WriteWritten
	pkg := loaded.Packages["WP-1"]
	if pkg == nil {
		t.Fatal("setup: package WP-1 must be loaded")
	}
	closedSteps, intents, allowed := e.packageClosableWriterSteps(loaded, pkg)
	if len(closedSteps) != 1 || closedSteps[0] != loadedStep {
		t.Fatalf("adopted alias writer must be structurally closable after Done/WriteWritten: steps=%d", len(closedSteps))
	}
	if len(intents) != 1 || intents[0] != "scope-"+step.ID {
		t.Fatalf("closed intent must stay the adopted legacy intent: got=%v", intents)
	}
	if !e.sharedWriterStepStructurallyClosable(loaded, pkg, loadedStep) {
		t.Fatal("sharedWriterStepStructurallyClosable must accept the adopted alias writer's stored real outbox key")
	}
	realOutbox := DomainScopeRef(agent.DomainKey{Kind: "path", Identity: realRepo, Resource: ".coagents/outbox/coder.c1/report.md"})
	aliasOutbox := DomainScopeRef(agent.DomainKey{Kind: "path", Identity: alias, Resource: ".coagents/outbox/coder.c1/report.md"})
	realA := DomainScopeRef(agent.DomainKey{Kind: "path", Identity: realRepo, Resource: "src/a.txt"})
	if len(allowed) != 2 || !containsString(allowed, realOutbox) || !containsString(allowed, realA) || containsString(allowed, aliasOutbox) {
		t.Fatalf("allowed must be the two stored real refs (owns+outbox), not alias refs: got=%v want=[%s %s]", allowed, realOutbox, realA)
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
			want := "scope-" + scopeIntentNamespaceForStore(rootNew) + "-" + runNew.ID + "-" + stepNew.ID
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
	want := "scope-" + scopeIntentNamespaceForStore(root) + "-" + loaded.ID + "-" + stepQ.ID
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
	want := "scope-" + nsReal + "-ws-1-run-1-step-pkg-WP-1-3"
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

// TestCrossDataRootActiveReservedTombstoneDoesNotBlockDifferentRepoAdmission 固化 Round 20 残余①中可安全收紧的
// 最常见场景：旧数据根 awaiting-merge 的 active 预留（Phase=Reserved）仍留在显式共享 ScopeDir 中。新数据根
// （不同仓库、同 ws-1-run-1 / step ID / 成员）的 canAdmit 不应仅因成员名相同而被旧根的 salted 预留全局挡住；
// 只按写键冲突检查（仓库身份不同 → 不冲突）后放行，reserve 与 Admit 也放行。同仓库的旧根 active 预留仍
// 保守阻断（不改变现有跨 run 安全）；Cancelling/Abandoned/Unknown 也仍走原有全局保守阻断（未在本次放宽）。
func TestCrossDataRootActiveReservedTombstoneDoesNotBlockDifferentRepoAdmission(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared-scope")
	rootA := filepath.Join(t.TempDir(), "engine-data-a")
	rootB := filepath.Join(t.TempDir(), "engine-data-b")
	rootC := filepath.Join(t.TempDir(), "engine-data-c")
	repoA, repoB := t.TempDir(), t.TempDir()

	// 旧数据根 A：真实预留保持 active Reserved（不发布/不释放），关闭引擎后墓碑留在共享目录。
	stA, err := store.Open(rootA)
	if err != nil {
		t.Fatalf("store.Open A: %v", err)
	}
	eA, err := NewEngine(Config{Store: stA, Runner: NoopRunner{}, ScopeDir: shared})
	if err != nil {
		_ = stA.Close()
		t.Fatalf("NewEngine A: %v", err)
	}
	runA, stepA := sharedScopeNamespaceStep(t, repoA)
	if err := eA.reserveScopeTombstone(runA, stepA); err != nil {
		t.Fatalf("reserve A: %v", err)
	}
	tsA, ok, terr := eA.scopes.Tombstone(scopeIntentID(stepA))
	if terr != nil || !ok || tsA.Phase != ScopePhaseReserved || allTombstoneKeysReleased(tsA) {
		t.Fatalf("old root A must leave an active Reserved tombstone: ok=%v err=%v ts=%+v", ok, terr, tsA)
	}
	if cerr := eA.Close(); cerr != nil {
		t.Fatalf("close A: %v", cerr)
	}
	_ = stA.Close()

	// 新数据根 B（不同仓库）：旧根 active 预留不得以成员名阻断调度。
	stB, err := store.Open(rootB)
	if err != nil {
		t.Fatalf("store.Open B: %v", err)
	}
	eB, err := NewEngine(Config{Store: stB, Runner: NoopRunner{}, ScopeDir: shared})
	if err != nil {
		_ = stB.Close()
		t.Fatalf("NewEngine B: %v", err)
	}
	runB, stepB := sharedScopeNamespaceStep(t, repoB)
	if ok, why := eB.canAdmit(runB, stepB); !ok {
		_ = eB.Close()
		_ = stB.Close()
		t.Fatalf("new data root B (different repo) must be admissible despite old root A's active Reserved tombstone: %s", why)
	}
	if err := eB.reserveScopeTombstone(runB, stepB); err != nil {
		_ = eB.Close()
		_ = stB.Close()
		t.Fatalf("reserve B: %v", err)
	}
	tsB, ok, terr := eB.scopes.Tombstone(scopeIntentID(stepB))
	if terr != nil || !ok || tsB.Phase != ScopePhaseReserved {
		t.Fatalf("root B salted tombstone missing: ok=%v err=%v ts=%+v", ok, terr, tsB)
	}
	keyB := append([]agent.DomainKey{stepB.ActionPlan.WriteKeys.Keys[0]}, outboxDomainKeys(runB, stepB)...)
	if dec := eB.scopes.Admit(ScopeRequest{
		IntentID: scopeIntentID(stepB), ScopeRevision: tsB.Revision, Member: "coder.c1", RunID: runB.ID,
		Kind: "tool", ToolName: "write", Plan: stepB.ActionPlan,
		Write: agent.DomainSet{Complete: true, Keys: keyB}, Frozen: ScopePermission{Sandbox: "workspace-write"},
	}); !dec.Allowed {
		t.Fatalf("new data root B (different repo) must admit writes/outbox despite old root A's active tombstone: %+v", dec)
	}
	// 旧根 A 的墓碑在整个过程中保持原样（未被采用/释放/修改）。
	if tsA2, ok2, err2 := eB.scopes.Tombstone(scopeIntentID(stepA)); err2 != nil || !ok2 || tsA2.Phase != ScopePhaseReserved || allTombstoneKeysReleased(tsA2) {
		t.Fatalf("old root A's active tombstone must stay intact: ok=%v err=%v ts=%+v", ok2, err2, tsA2)
	}
	if cerr := eB.Close(); cerr != nil {
		t.Fatalf("close B: %v", cerr)
	}
	_ = stB.Close()

	// 同仓库（RepoIdentity 相同）的旧根 active 预留：仍走原有成员级保守阻断（当前残余，不因跨根命名空间放宽）。
	stC, err := store.Open(rootC)
	if err != nil {
		t.Fatalf("store.Open C: %v", err)
	}
	eC, err := NewEngine(Config{Store: stC, Runner: NoopRunner{}, ScopeDir: shared})
	if err != nil {
		_ = stC.Close()
		t.Fatalf("NewEngine C: %v", err)
	}
	defer func() { _ = eC.Close(); _ = stC.Close() }()
	runC, stepC := sharedScopeNamespaceStep(t, repoA)
	if okC, whyC := eC.canAdmit(runC, stepC); okC {
		t.Fatalf("same-repo old-root active Reserved tombstone must still block conservatively; why=%q", whyC)
	} else if !strings.Contains(whyC, "成员存在未解除的写域 tombstone") && !strings.Contains(whyC, "冲突") {
		t.Fatalf("same-repo conservative block should name tombstone or key conflict: %q", whyC)
	}
}

// TestCrossDataRootSameRepoAliasStillBlocked 回归 task-65 I-1：旧数据根留有 active Reserved salted 墓碑时，
// 新数据根若使用旧仓库的物理别名（Windows junction/symlink，或 Windows 大小写变体），不得被误判为“不同 repo”
// 而放宽同成员保护。reposProvablyDifferent 必须把同一物理目录判为 false；canAdmit 仍按成员级保守阻断。
func TestCrossDataRootSameRepoAliasStillBlocked(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared-scope")
	rootA := filepath.Join(t.TempDir(), "engine-data-a")
	realRepo := t.TempDir()
	stA, err := store.Open(rootA)
	if err != nil {
		t.Fatalf("store.Open A: %v", err)
	}
	eA, err := NewEngine(Config{Store: stA, Runner: NoopRunner{}, ScopeDir: shared})
	if err != nil {
		_ = stA.Close()
		t.Fatalf("NewEngine A: %v", err)
	}
	runA, stepA := sharedScopeNamespaceStep(t, realRepo)
	if err := eA.reserveScopeTombstone(runA, stepA); err != nil {
		t.Fatalf("reserve A: %v", err)
	}
	tsA, ok, terr := eA.scopes.Tombstone(scopeIntentID(stepA))
	if terr != nil || !ok || tsA.Phase != ScopePhaseReserved || allTombstoneKeysReleased(tsA) {
		t.Fatalf("old root A must leave an active Reserved tombstone: ok=%v err=%v ts=%+v", ok, terr, tsA)
	}
	if cerr := eA.Close(); cerr != nil {
		t.Fatalf("close A: %v", cerr)
	}
	_ = stA.Close()

	aliasRepo := filepath.Join(t.TempDir(), "repo-alias")
	makeAutoCommitLink(t, aliasRepo, realRepo)
	if same, sameErr := sameExistingDir(aliasRepo, realRepo); sameErr != nil || !same {
		t.Fatalf("setup: alias must point to the same physical repo: same=%v err=%v", same, sameErr)
	}
	aliasRun, _ := sharedScopeNamespaceStep(t, aliasRepo)
	if reposProvablyDifferent(tsA.RepoIdentity, canonicalRepoIdentity(aliasRun)) {
		t.Fatalf("same physical repo through alias must not be provably different: tombstoneRepo=%q aliasRepo=%q", tsA.RepoIdentity, canonicalRepoIdentity(aliasRun))
	}
	assertBlocked := func(name, repoPath string) {
		t.Helper()
		root := filepath.Join(t.TempDir(), "engine-data-"+name)
		st, serr := store.Open(root)
		if serr != nil {
			t.Fatalf("store.Open %s: %v", name, serr)
		}
		e, eerr := NewEngine(Config{Store: st, Runner: NoopRunner{}, ScopeDir: shared})
		if eerr != nil {
			_ = st.Close()
			t.Fatalf("NewEngine %s: %v", name, eerr)
		}
		defer func() { _ = e.Close(); _ = st.Close() }()
		run, step := sharedScopeNamespaceStep(t, repoPath)
		okAdmit, why := e.canAdmit(run, step)
		if okAdmit {
			t.Fatalf("%s: same physical repo (alias/case variant) must still be blocked conservatively; why=%q", name, why)
		}
		if !strings.Contains(why, "成员存在未解除的写域 tombstone") && !strings.Contains(why, "冲突") {
			t.Fatalf("%s: conservative block should name tombstone or key conflict: %q", name, why)
		}
	}
	assertBlocked("alias", aliasRepo)

	// Windows 大小写变体同一物理目录：同样必须保守阻断（Windows 文件系统默认大小写不敏感）。
	caseRepo := strings.ToUpper(realRepo)
	if caseRepo != realRepo {
		fi, cerr := os.Stat(caseRepo)
		fj, rerr := os.Stat(realRepo)
		if cerr == nil && rerr == nil && fi.IsDir() && fj.IsDir() && os.SameFile(fi, fj) {
			caseRun, _ := sharedScopeNamespaceStep(t, caseRepo)
			if reposProvablyDifferent(tsA.RepoIdentity, canonicalRepoIdentity(caseRun)) {
				t.Fatalf("case-variant same physical repo must not be provably different: tombstoneRepo=%q caseRepo=%q", tsA.RepoIdentity, canonicalRepoIdentity(caseRun))
			}
			assertBlocked("case", caseRepo)
		}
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
	if want := "scope-" + scopeIntentNamespaceForStore(rootNew) + "-" + runNew.ID + "-" + stepNew.ID; stepNew.ScopeIntentID != want {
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

// TestCrossDataRootForeignActiveReservedTombstoneDoesNotBlockMergeUnresolved 回归 E2E14 真实缺陷：
// 显式共享 ScopeDir 下，旧数据根 A（不同物理仓库）awaiting-merge 留下的 active Reserved salted 墓碑
// 不得被新数据根 B 的未决写域汇总当作自身 barrier，从而阻断 B 的 package.merge。B 自己的同一轮闭合
// 写者预留仍按既有 closedIntents 规则跳过；A 的墓碑保持原样不被采用/释放。同仓库旧根与仓库别名仍保守阻断。
func TestCrossDataRootForeignActiveReservedTombstoneDoesNotBlockMergeUnresolved(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared-scope")
	rootA := filepath.Join(t.TempDir(), "engine-data-a")
	rootB := filepath.Join(t.TempDir(), "engine-data-b")
	repoA, repoB := t.TempDir(), t.TempDir()

	stA, err := store.Open(rootA)
	if err != nil {
		t.Fatalf("store.Open A: %v", err)
	}
	eA, err := NewEngine(Config{Store: stA, Runner: NoopRunner{}, ScopeDir: shared})
	if err != nil {
		_ = stA.Close()
		t.Fatalf("NewEngine A: %v", err)
	}
	runA, stepA := sharedScopeNamespaceStep(t, repoA)
	if err := eA.reserveScopeTombstone(runA, stepA); err != nil {
		t.Fatalf("reserve A: %v", err)
	}
	intentA := scopeIntentID(stepA)
	tsA, ok, terr := eA.scopes.Tombstone(intentA)
	if terr != nil || !ok || tsA.Phase != ScopePhaseReserved || len(unreleasedWriteKeys(tsA)) == 0 {
		t.Fatalf("old root A must leave an active Reserved tombstone with unreleased write keys: ok=%v err=%v ts=%+v", ok, terr, tsA)
	}
	if cerr := eA.Close(); cerr != nil {
		t.Fatalf("close A: %v", cerr)
	}
	_ = stA.Close()

	// 新数据根 B（不同仓库）自己的 write 步骤已闭合待合并；A 的 active Reserved 不应进入未决列表。
	stB, err := store.Open(rootB)
	if err != nil {
		t.Fatalf("store.Open B: %v", err)
	}
	eB, err := NewEngine(Config{Store: stB, Runner: NoopRunner{}, ScopeDir: shared})
	if err != nil {
		_ = stB.Close()
		t.Fatalf("NewEngine B: %v", err)
	}
	runB, stepB := sharedScopeNamespaceStep(t, repoB)
	if err := eB.reserveScopeTombstone(runB, stepB); err != nil {
		_ = eB.Close()
		_ = stB.Close()
		t.Fatalf("reserve B: %v", err)
	}
	if err := stB.CreateRun(runB.ID, store.Meta{RunID: runB.ID, State: "running"}); err != nil {
		_ = eB.Close()
		_ = stB.Close()
		t.Fatalf("CreateRun B meta: %v", err)
	}
	if got := scopeIntentID(stepB); got == intentA {
		t.Fatalf("data roots must get distinct salted intents: A=%q B=%q", intentA, got)
	}
	unresolved, _ := eB.collectUnresolvedAutoScopes(runB, nil, []string{scopeIntentID(stepB)})
	if len(unresolved) != 0 {
		_ = eB.Close()
		_ = stB.Close()
		t.Fatalf("old root A's active Reserved tombstone from another repo must not block B merge unresolved scopes: %v", unresolved)
	}
	if tsA2, ok2, err2 := eB.scopes.Tombstone(intentA); err2 != nil || !ok2 || tsA2.Phase != ScopePhaseReserved || len(unreleasedWriteKeys(tsA2)) == 0 {
		t.Fatalf("old root A's reserved tombstone must stay intact: ok=%v err=%v ts=%+v", ok2, err2, tsA2)
	}
	if cerr := eB.Close(); cerr != nil {
		t.Fatalf("close B: %v", cerr)
	}
	_ = stB.Close()

	// 同仓库的旧根 active Reserved：仍保守阻断 B 的未决写域汇总。
	rootC := filepath.Join(t.TempDir(), "engine-data-c")
	stC, err := store.Open(rootC)
	if err != nil {
		t.Fatalf("store.Open C: %v", err)
	}
	eC, err := NewEngine(Config{Store: stC, Runner: NoopRunner{}, ScopeDir: shared})
	if err != nil {
		_ = stC.Close()
		t.Fatalf("NewEngine C: %v", err)
	}
	defer func() { _ = eC.Close(); _ = stC.Close() }()
	runC, _ := sharedScopeNamespaceStep(t, repoA)
	unresolvedC, _ := eC.collectUnresolvedAutoScopes(runC, nil, nil)
	if !scopeUnresolvedContains(unresolvedC, intentA) {
		t.Fatalf("same-repo old-root active Reserved tombstone must still appear unresolved: %v", unresolvedC)
	}

	// 同一物理仓库经 junction/符号链接别名：仍保守阻断。
	aliasRepo := filepath.Join(t.TempDir(), "repo-alias")
	makeAutoCommitLink(t, aliasRepo, repoA)
	if same, sameErr := sameExistingDir(aliasRepo, repoA); sameErr != nil || !same {
		t.Fatalf("setup: alias must point to same physical repo: same=%v err=%v", same, sameErr)
	}
	rootD := filepath.Join(t.TempDir(), "engine-data-d")
	stD, err := store.Open(rootD)
	if err != nil {
		t.Fatalf("store.Open D: %v", err)
	}
	eD, err := NewEngine(Config{Store: stD, Runner: NoopRunner{}, ScopeDir: shared})
	if err != nil {
		_ = stD.Close()
		t.Fatalf("NewEngine D: %v", err)
	}
	defer func() { _ = eD.Close(); _ = stD.Close() }()
	runD, _ := sharedScopeNamespaceStep(t, aliasRepo)
	unresolvedD, _ := eD.collectUnresolvedAutoScopes(runD, nil, nil)
	if !scopeUnresolvedContains(unresolvedD, intentA) {
		t.Fatalf("same physical repo through alias must still appear unresolved: %v", unresolvedD)
	}
}

// TestCrossRootForeignReservedScopeOnlyIgnoresProvablyForeignReserved 固化放宽的精确边界：
// 只有显式共享 ScopeDir + 其它 salted 数据根命名空间 + Reserved + 无 Unknown + 物理仓库可证不同才忽略。
// 同根、同仓库、别名、legacy 未命名空间、缺失/不可读旧仓库、Cancelling/Abandoned/Unknown 全部 false。
func TestCrossRootForeignReservedScopeOnlyIgnoresProvablyForeignReserved(t *testing.T) {
	repoA, repoB := t.TempDir(), t.TempDir()
	aliasRepo := filepath.Join(t.TempDir(), "repo-alias-b")
	makeAutoCommitLink(t, aliasRepo, repoB)
	missingRepo := filepath.Join(t.TempDir(), "removed-repo")
	rootA := filepath.Join(t.TempDir(), "engine-data-a")
	rootB := filepath.Join(t.TempDir(), "engine-data-b")
	nsA, nsB := scopeIntentNamespaceForStore(rootA), scopeIntentNamespaceForStore(rootB)
	runB, stepB := sharedScopeNamespaceStep(t, repoB)
	ts := ScopeTombstone{
		IntentID:     "scope-" + nsA + "-" + stepB.ID,
		Member:       string(stepB.MemberID),
		RunID:        runB.ID,
		RepoIdentity: repoA,
		Phase:        ScopePhaseReserved,
		WriteKeys:    append([]agent.DomainKey{stepB.ActionPlan.WriteKeys.Keys[0]}, outboxDomainKeys(runB, stepB)...),
	}
	e := &Engine{scopeIntentNamespace: nsB}
	if !e.crossRootForeignReservedScope(runB, ts) {
		t.Fatalf("baseline foreign Reserved from another repo must be ignored")
	}
	mutate := func(name string, edit func(*ScopeTombstone), want bool) {
		t.Helper()
		cand := ts
		cand.UnknownKinds = append([]string(nil), ts.UnknownKinds...)
		cand.UnknownScopes = append([]string(nil), ts.UnknownScopes...)
		edit(&cand)
		if got := e.crossRootForeignReservedScope(runB, cand); got != want {
			t.Fatalf("%s: crossRootForeignReservedScope=%v want %v (tomb=%+v)", name, got, want, cand)
		}
	}
	mutate("same data-root namespace", func(c *ScopeTombstone) { c.IntentID = "scope-" + nsB + "-" + runB.ID + "-" + stepB.ID }, false)
	mutate("legacy unsalted intent", func(c *ScopeTombstone) { c.IntentID = "scope-" + stepB.ID }, false)
	mutate("custom non-salted intent", func(c *ScopeTombstone) { c.IntentID = "custom-intent" }, false)
	e.scopeIntentNamespace = ""
	if e.crossRootForeignReservedScope(runB, ts) {
		t.Fatalf("default per-store ScopeDir must keep global tombstone behavior (conservative block)")
	}
	e.scopeIntentNamespace = nsB
	mutate("same repo", func(c *ScopeTombstone) { c.RepoIdentity = repoB }, false)
	mutate("repo alias", func(c *ScopeTombstone) { c.RepoIdentity = aliasRepo }, false)
	mutate("missing old repo", func(c *ScopeTombstone) { c.RepoIdentity = missingRepo }, false)
	mutate("empty repo identity", func(c *ScopeTombstone) { c.RepoIdentity = "" }, false)
	mutate("cancelling", func(c *ScopeTombstone) { c.Phase = ScopePhaseCancelling }, false)
	mutate("abandoned", func(c *ScopeTombstone) { c.Phase = ScopePhaseAbandoned }, false)
	mutate("running", func(c *ScopeTombstone) { c.Phase = ScopePhaseRunning }, false)
	mutate("settled", func(c *ScopeTombstone) { c.Phase = ScopePhaseSettled }, false)
	mutate("unknown write", func(c *ScopeTombstone) { c.UnknownWrite = true }, false)
	mutate("unknown kinds", func(c *ScopeTombstone) { c.UnknownKinds = []string{"mcp-side-effect"} }, false)
	mutate("unknown scopes", func(c *ScopeTombstone) { c.UnknownScopes = []string{"daemon"} }, false)
}

// TestCrossDataRootForeignActiveReservedTombstoneDoesNotBlockPublishScopeClosure 回归 E2E15 真实暴露的
// 第二个跨数据根阻断点：collectUnresolved 修好后，PublicationManager.admitPublishScope 仍扫描共享 ScopeDir
// 全部墓碑并因旧根 A 的 active Reserved 未闭合而拒绝 B 的 package.merge。B 已闭合自身写者预留后必须放行；
// 同仓库旧根（不同数据根）的 active Reserved 仍必须阻断。
func TestCrossDataRootForeignActiveReservedTombstoneDoesNotBlockPublishScopeClosure(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared-scope")
	rootA := filepath.Join(t.TempDir(), "engine-data-a")
	rootB := filepath.Join(t.TempDir(), "engine-data-b")
	repoA, repoB := t.TempDir(), t.TempDir()
	open := func(root string) (*Engine, *store.Store) {
		st, err := store.Open(root)
		if err != nil {
			t.Fatalf("store.Open(%s): %v", root, err)
		}
		e, err := NewEngine(Config{Store: st, Runner: NoopRunner{}, ScopeDir: shared})
		if err != nil {
			_ = st.Close()
			t.Fatalf("NewEngine(%s): %v", root, err)
		}
		return e, st
	}
	closeEngine := func(e *Engine, st *store.Store) {
		if err := e.Close(); err != nil {
			t.Fatalf("Engine.Close: %v", err)
		}
		_ = st.Close()
	}
	closedKeysFor := func(run *RunState, step *Step) []string {
		keys := []string{DomainScopeRef(step.ActionPlan.WriteKeys.Keys[0])}
		for _, k := range outboxDomainKeys(run, step) {
			keys = append(keys, DomainScopeRef(k))
		}
		return keys
	}

	eA, stA := open(rootA)
	runA, stepA := sharedScopeNamespaceStep(t, repoA)
	if err := eA.reserveScopeTombstone(runA, stepA); err != nil {
		t.Fatalf("reserve A: %v", err)
	}
	intentA := scopeIntentID(stepA)
	closeEngine(eA, stA)

	eB, stB := open(rootB)
	runB, stepB := sharedScopeNamespaceStep(t, repoB)
	if err := eB.reserveScopeTombstone(runB, stepB); err != nil {
		t.Fatalf("reserve B: %v", err)
	}
	pmB := &PublicationManager{repo: repoB, runID: runB.ID, scope: eB.scopes, scopeNamespace: eB.scopeIntentNamespace}
	reqB := PublicationRequest{
		RunID: runB.ID, Owns: []string{"src/a.txt"},
		ClosedWriteIntents: []string{scopeIntentID(stepB)}, ClosedWriteKeys: closedKeysFor(runB, stepB),
	}
	if decB := pmB.admitPublishScope(reqB); !decB.Allowed {
		_ = eB.Close()
		_ = stB.Close()
		t.Fatalf("B's closed writer must allow publish scope despite A's foreign active Reserved tombstone: %+v", decB)
	}
	if tsA, ok, err := eB.scopes.Tombstone(intentA); err != nil || !ok || tsA.Phase != ScopePhaseReserved || len(unreleasedWriteKeys(tsA)) == 0 {
		_ = eB.Close()
		_ = stB.Close()
		t.Fatalf("A's active Reserved tombstone must stay intact after B publish scope check: ok=%v err=%v ts=%+v", ok, err, tsA)
	}
	closeEngine(eB, stB)

	// 同仓库 C（另一数据根）的活跃写者已闭合时，旧根 A 同仓库 active Reserved 仍必须阻断发布范围检查。
	rootC := filepath.Join(t.TempDir(), "engine-data-c")
	eC, stC := open(rootC)
	defer closeEngine(eC, stC)
	runC, stepC := sharedScopeNamespaceStep(t, repoA)
	if err := eC.reserveScopeTombstone(runC, stepC); err != nil {
		t.Fatalf("reserve C: %v", err)
	}
	pmC := &PublicationManager{repo: repoA, runID: runC.ID, scope: eC.scopes, scopeNamespace: eC.scopeIntentNamespace}
	reqC := PublicationRequest{
		RunID: runC.ID, Owns: []string{"src/a.txt"},
		ClosedWriteIntents: []string{scopeIntentID(stepC)}, ClosedWriteKeys: closedKeysFor(runC, stepC),
	}
	decC := pmC.admitPublishScope(reqC)
	if decC.Allowed || !strings.Contains(strings.Join(decC.Reasons, "; "), intentA) {
		t.Fatalf("same-repo old-root active Reserved tombstone must still block publish scope closure and name %s: %+v", intentA, decC)
	}
}

func scopeUnresolvedContains(in []string, want string) bool {
	for _, v := range in {
		if v == want {
			return true
		}
	}
	return false
}
