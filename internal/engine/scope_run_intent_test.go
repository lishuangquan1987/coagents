package engine

import (
	"path/filepath"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/store"
)

func newScopeRunIntentTestStep(t *testing.T, runID, repo, owns string) (*RunState, *Step) {
	t.Helper()
	run := &RunState{ID: runID, SessionID: "sess-" + runID, Repo: repo, Cwd: repo}
	wt := filepath.Join(repo, ".coagents", "worktrees", runID, "coder.coder")
	key := agent.DomainKey{Kind: "path", Identity: canonicalRepoIdentity(run), Resource: owns}
	step := &Step{
		StepSpec: StepSpec{
			ID: "step-pkg-WP-1-3", RunID: runID, WorkPackageID: "WP-1", MemberID: "coder.coder", Kind: StepKindInitial,
			Worktree: wt, Cwd: wt, OutboxOwns: []string{"outbox/report.md"},
			ActionPlan: agent.ActionPlan{ID: "ap-default", MemberID: "coder.coder", WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{key}}},
		},
		Status: StepQueued,
	}
	run.Steps = map[string]*Step{step.ID: step}
	run.StepOrder = []string{step.ID}
	run.Packages = map[string]*PackageState{"WP-1": {ID: "WP-1", Owns: []string{owns}, Assignee: "coder.coder", Status: PkgReworking}}
	return run, step
}

// TestNewRunReusingStepIDDoesNotCollideWithPriorRunReservation 回归真实窗口暴露的跨 run scope IntentID 撞车：
// 同一数据根下，一个 run 的写者处于 needs-human 等未释放状态时又新建会话；重启后 e.seq 重置，新 run 的
// WP-1 写者再次得到 step-pkg-WP-1-3。旧实现只按 stepID（或数据根命名空间+stepID）派生 IntentID，
// 新步骤撞上旧 run 未释放的 Tombstone，scope gate 以旧写键核对新动作而误判“写键越出预留写域范围”。
// 修复后每个新步骤的 IntentID 含 runID，旧 run 的预留不被新 run 认领；新 run 的模型回合按自身预留放行。
func TestNewRunReusingStepIDDoesNotCollideWithPriorRunReservation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		shared bool
	}{{name: "shared_scope_dir", shared: true}, {name: "default_per_store_scope_dir", shared: false}} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "engine-data")
			sharedScope := filepath.Join(t.TempDir(), "global-scope-barriers")
			st, err := store.Open(root)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()
			cfg := Config{Store: st, Runner: NoopRunner{}}
			if tc.shared {
				cfg.ScopeDir = sharedScope
			}
			e, err := NewEngine(cfg)
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}
			defer func() { _ = e.Close() }()

			repo := t.TempDir()
			runA, stepA := newScopeRunIntentTestStep(t, "ws-1-run-1", repo, "src/a.txt")
			if err := e.reserveScopeTombstone(runA, stepA); err != nil {
				t.Fatalf("reserve prior run A: %v", err)
			}
			runB, stepB := newScopeRunIntentTestStep(t, "ws-2-run-1", repo, "docs/guide-greeting.md")
			if err := e.reserveScopeTombstone(runB, stepB); err != nil {
				t.Fatalf("reserve new run B with reused step ID: %v", err)
			}

			intentA, intentB := scopeIntentID(stepA), scopeIntentID(stepB)
			wantA := runScopedScopeIntentID(e.scopeIntentNamespace, runA.ID, stepA.ID)
			wantB := runScopedScopeIntentID(e.scopeIntentNamespace, runB.ID, stepB.ID)
			if intentA != wantA || intentB != wantB || intentA == intentB {
				t.Fatalf("new steps must get distinct run-scoped intent IDs: A=%q (want %q) B=%q (want %q)", intentA, wantA, intentB, wantB)
			}
			if _, ok, terr := e.scopes.Tombstone(intentA); terr != nil || !ok {
				t.Fatalf("prior run A tombstone missing: ok=%v err=%v", ok, terr)
			}
			tsB, ok, terr := e.scopes.Tombstone(intentB)
			if terr != nil || !ok || tsB.Phase != ScopePhaseReserved {
				t.Fatalf("new run B reservation missing/reserved: ok=%v err=%v ts=%+v", ok, terr, tsB)
			}

			gate := NewScopeAdmitGate(e.scopes)
			dec := gate.AdmitAction(agent.GateRequest{
				IntentID: intentB, RunID: runB.ID, SessionID: runB.SessionID, Member: string(stepB.MemberID),
				Kind: "model", Plan: stepB.ActionPlan, Cwd: stepB.Cwd, RepoIdentity: canonicalRepoIdentity(runB),
				Frozen: agent.GatePermission{Sandbox: agent.SandboxPolicy("workspace-write")},
			})
			if !dec.Allowed {
				t.Fatalf("new run B model turn must be admitted against its own reservation, got blocked: %+v", dec)
			}
		})
	}
}

// reserveLegacyActiveScopeForTest 模拟旧版本在新步骤持久化之前已按旧格式（默认 bare：scope-<stepID>；
// 共享 salted：scope-<ns>-<stepID>）成功预留写域，但步骤本身仍以 queued/StartedAt=0/ScopeIntentID 空落盘。
func reserveLegacyActiveScopeForTest(t *testing.T, scopeDir, legacyIntentID string, run *RunState, step *Step) {
	t.Helper()
	sm, err := NewScopeManager(scopeDir)
	if err != nil {
		t.Fatalf("open legacy scope manager: %v", err)
	}
	defer func() { _ = sm.Close() }()
	in := scopeIntentForStep(run, step)
	in.IntentID = legacyIntentID
	if _, err := sm.Reserve(in); err != nil {
		t.Fatalf("reserve legacy active intent %q: %v", legacyIntentID, err)
	}
	ts, ok, terr := sm.Tombstone(legacyIntentID)
	if terr != nil || !ok || ts.Phase != ScopePhaseReserved || ts.RunID != run.ID || ts.Member != string(step.MemberID) {
		t.Fatalf("legacy tombstone must be active reserved for same run/member: ok=%v ts=%+v err=%v", ok, ts, terr)
	}
}

// TestLegacyQueuedCrashWindowReusesOwnActiveReservation 回归 review-r98 I-1：launchStep 先 reserveScopeTombstone
// （旧格式 bare/salted ID），随后在 persist StepRunning/StartedAt 前崩溃。磁盘上步骤仍是 queued、StartedAt=0、
// ScopeIntentID 空，但 scope store 已有本 run 的旧 active reserved。新代码必须沿用同一旧 IntentID（同仓库、同 run、
// 同成员、仍活跃），不能另建 run-scoped 新预留——否则两个 reserved 并存，模型回合会被自己的旧预留守卫自阻。
func TestLegacyQueuedCrashWindowReusesOwnActiveReservation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		shared bool
	}{{name: "default_scope_dir", shared: false}, {name: "shared_scope_dir", shared: true}} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "engine-data")
			sharedScope := filepath.Join(t.TempDir(), "shared-scope-barriers")
			repo := t.TempDir()
			st, err := store.Open(root)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()
			run, step := newScopeRunIntentTestStep(t, "ws-1-run-1", repo, "src/a.txt")
			legacyIntent := "scope-" + step.ID
			scopeDir := filepath.Join(root, "scope-barriers")
			if tc.shared {
				ns := scopeIntentNamespaceForStore(root)
				if ns == "" {
					t.Fatal("shared data root must have non-empty namespace")
				}
				legacyIntent = "scope-" + ns + "-" + step.ID
				scopeDir = sharedScope
			}
			reserveLegacyActiveScopeForTest(t, scopeDir, legacyIntent, run, step)
			persistScopeNamespaceRun(t, st, run)

			cfg := Config{Store: st, Runner: NoopRunner{}}
			if tc.shared {
				cfg.ScopeDir = sharedScope
			}
			e, err := NewEngine(cfg)
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}
			defer func() { _ = e.Close() }()
			loaded := e.runs[run.ID]
			if loaded == nil || loaded.Steps[step.ID] == nil {
				t.Fatal("setup: persisted queued run/step must be loaded")
			}
			ls := loaded.Steps[step.ID]
			if !ls.StartedAt.IsZero() || ls.ScopeIntentID != "" || ls.Status != StepQueued {
				t.Fatalf("setup expected query crash-window shape: status=%s started=%v intent=%q", ls.Status, ls.StartedAt, ls.ScopeIntentID)
			}
			if err := e.reserveScopeTombstone(loaded, ls); err != nil {
				t.Fatalf("recover crash-window step: %v", err)
			}
			if got := scopeIntentID(ls); got != legacyIntent {
				t.Fatalf("queued crash-window step must reuse its own active legacy intent: got=%q want=%q", got, legacyIntent)
			}
			newID := runScopedScopeIntentID(e.scopeIntentNamespace, loaded.ID, ls.ID)
			if newID == legacyIntent {
				t.Fatal("setup: run-scoped and legacy intent IDs must differ")
			}
			if ts, ok, terr := e.scopes.Tombstone(newID); terr != nil || ok {
				t.Fatalf("must not create duplicate run-scoped reservation %q: ok=%v ts=%+v err=%v", newID, ok, ts, terr)
			}
			tsOld, ok, terr := e.scopes.Tombstone(legacyIntent)
			if terr != nil || !ok || tsOld.Phase != ScopePhaseReserved {
				t.Fatalf("legacy active reservation must stay intact/reserved: ok=%v ts=%+v err=%v", ok, tsOld, terr)
			}
			gate := NewScopeAdmitGate(e.scopes)
			dec := gate.AdmitAction(agent.GateRequest{
				IntentID: scopeIntentID(ls), RunID: loaded.ID, SessionID: loaded.SessionID, Member: string(ls.MemberID),
				Kind: "model", Plan: ls.ActionPlan, Cwd: ls.Cwd, RepoIdentity: canonicalRepoIdentity(loaded),
				Frozen: agent.GatePermission{Sandbox: agent.SandboxPolicy("workspace-write")},
			})
			if !dec.Allowed {
				t.Fatalf("recovered queued step model turn must be admitted against its own legacy reservation: %+v", dec)
			}
		})
	}
}

// TestDefaultScopeStartedLegacyStepReusesBareReservation 回归 review-r98 M-2：默认 ScopeDir（无命名空间）下，
// 升级前已启动（StartedAt 非零）且 ScopeIntentID 为空的旧步骤重开时必须继续沿用旧 bare "scope-"+stepID 预留；
// 不得被误分配 run-scoped 新 ID 而留下孤立旧预留。
func TestDefaultScopeStartedLegacyStepReusesBareReservation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "engine-data")
	repo := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	run, step := newScopeRunIntentTestStep(t, "ws-1-run-1", repo, "src/a.txt")
	step.Status = StepInterrupted
	step.StartedAt = nowUTC()
	run.NeedsHuman = true
	legacyIntent := "scope-" + step.ID
	reserveLegacyActiveScopeForTest(t, filepath.Join(root, "scope-barriers"), legacyIntent, run, step)
	persistScopeNamespaceRun(t, st, run)

	e, err := NewEngine(Config{Store: st, Runner: NoopRunner{}})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = e.Close() }()
	loaded := e.runs[run.ID]
	if loaded == nil || loaded.Steps[step.ID] == nil {
		t.Fatal("setup: persisted run/step must be loaded")
	}
	ls := loaded.Steps[step.ID]
	if ls.StartedAt.IsZero() || ls.ScopeIntentID != "" {
		t.Fatalf("setup expected loaded started legacy step with empty ScopeIntentID: started=%v intent=%q", ls.StartedAt, ls.ScopeIntentID)
	}
	if err := e.reserveScopeTombstone(loaded, ls); err != nil {
		t.Fatalf("reserve started legacy step: %v", err)
	}
	if got := scopeIntentID(ls); got != legacyIntent {
		t.Fatalf("started legacy default-scope step must reuse old bare intent: got=%q want=%q", got, legacyIntent)
	}
	newID := runScopedScopeIntentID(e.scopeIntentNamespace, loaded.ID, ls.ID)
	if ts, ok, terr := e.scopes.Tombstone(newID); terr != nil || ok {
		t.Fatalf("started legacy step must not create orphan run-scoped reservation %q: ok=%v ts=%+v err=%v", newID, ok, ts, terr)
	}
	tsOld, ok, terr := e.scopes.Tombstone(legacyIntent)
	if terr != nil || !ok || tsOld.Phase != ScopePhaseReserved {
		t.Fatalf("legacy bare reservation must stay active: ok=%v ts=%+v err=%v", ok, tsOld, terr)
	}
}

// TestSharedScopeQueuedCrashWindowDoesNotAdoptForeignActiveBare 回归 review-r98 delta I-D1：共享 ScopeDir 下，
// 已载入但 StartedAt 为零的旧 queued 步骤不得沿用他数据根的 active 旧 bare 预留——bare 不含数据根命名空间，
// 即使同 repo/run/member 也可能属于另一数据根；shared 只认本根旧 salted（没有则分配本根 run-scoped ID）。
func TestSharedScopeQueuedCrashWindowDoesNotAdoptForeignActiveBare(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ownSalted bool
	}{
		{name: "foreign_bare_only", ownSalted: false},
		{name: "foreign_bare_plus_own_salted", ownSalted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared := filepath.Join(t.TempDir(), "shared-scope-barriers")
			repo := t.TempDir()
			rootB := filepath.Join(t.TempDir(), "engine-data-B")
			st, err := store.Open(rootB)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()
			runB, stepB := newScopeRunIntentTestStep(t, "ws-1-run-1", repo, "src/a.txt")
			// 另一数据根 A 只在共享 ScopeDir 留下了 active 旧 bare 预留（与 B 同 repo/runID/member/stepID）。
			runA, stepA := newScopeRunIntentTestStep(t, "ws-1-run-1", repo, "src/a.txt")
			foreignBare := "scope-" + stepA.ID
			reserveLegacyActiveScopeForTest(t, shared, foreignBare, runA, stepA)
			nsB := scopeIntentNamespaceForStore(rootB)
			if nsB == "" {
				t.Fatal("shared data root B must have non-empty namespace")
			}
			want := runScopedScopeIntentID(nsB, runB.ID, stepB.ID)
			if tc.ownSalted {
				ownSalted := "scope-" + nsB + "-" + stepB.ID
				reserveLegacyActiveScopeForTest(t, shared, ownSalted, runB, stepB)
				want = ownSalted
			}
			if want == foreignBare {
				t.Fatal("setup: expected own intent must differ from foreign bare")
			}
			persistScopeNamespaceRun(t, st, runB)

			e, err := NewEngine(Config{Store: st, Runner: NoopRunner{}, ScopeDir: shared})
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}
			defer func() { _ = e.Close() }()
			loaded := e.runs[runB.ID]
			if loaded == nil || loaded.Steps[stepB.ID] == nil {
				t.Fatal("setup: persisted queued run/step must be loaded")
			}
			ls := loaded.Steps[stepB.ID]
			if !ls.StartedAt.IsZero() || ls.ScopeIntentID != "" || ls.Status != StepQueued {
				t.Fatalf("setup expected queued crash-window shape: status=%s started=%v intent=%q", ls.Status, ls.StartedAt, ls.ScopeIntentID)
			}
			if err := e.reserveScopeTombstone(loaded, ls); err != nil {
				t.Fatalf("recover shared queued step: %v", err)
			}
			got := scopeIntentID(ls)
			if got == foreignBare {
				t.Fatalf("shared queued step must not adopt another data root's active bare reservation (%q)", foreignBare)
			}
			if got != want {
				t.Fatalf("shared queued step must use its own namespace intent: got=%q want=%q", got, want)
			}
			if ts, ok, terr := e.scopes.Tombstone(got); terr != nil || !ok || ts.Phase != ScopePhaseReserved {
				t.Fatalf("own reservation %q must exist/active: ok=%v ts=%+v err=%v", got, ok, ts, terr)
			}
			tsA, ok, terr := e.scopes.Tombstone(foreignBare)
			if terr != nil || !ok || tsA.Phase != ScopePhaseReserved {
				t.Fatalf("foreign bare reservation must remain intact/reserved: ok=%v ts=%+v err=%v", ok, tsA, terr)
			}
			// 他根 active bare 仍存在时，Admit 可能因外根未释放写键冲突而 fail-closed；本测试只守“不采用外根 bare、
			// 本根自有预留已建立”，不放行也不是冒用外根 IntentID（自有默认/shared 崩溃窗口的放行由前两测试覆盖）。
		})
	}
}
