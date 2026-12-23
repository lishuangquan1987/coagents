package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/store"
)

func writePersistedRunForRecovery(t *testing.T, st *store.Store, run RunState) {
	t.Helper()
	payload := struct {
		Run *RunState `json:"run"`
	}{Run: &run}
	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(st.RunDir(run.ID), "engine-state.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestResumeFromVerifiedPositionDoesNotModifyFrozenGroup(t *testing.T) {
	root := t.TempDir()
	origin := initGitDir(t)
	rel1 := "notes/local-wip.txt"
	rel2 := "extra/handoff-draft.md"
	for rel, body := range map[string]string{rel1: "未提交笔记第一行\n第二行", rel2: "# 未提交草稿\n"} {
		p := filepath.Join(origin, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	newPath := t.TempDir()
	if err := runGitCmd(t, filepath.Dir(newPath), "clone", origin, newPath); err != nil {
		t.Fatal(err)
	}
	oid := runGitSession(t, origin, "rev-parse", "HEAD")
	tree := runGitSession(t, origin, "rev-parse", "HEAD^{tree}")

	_, _, insts, bindings := sessionTestRules(t)
	svc, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	choice := makeSessionChoice(origin, "sess-reloc", sessionTestFrozenRoles(), bindings, insts)
	choice.SessionFiles = []store.FileSnapshot{
		{Path: rel1, Body: []byte("未提交笔记第一行\n第二行"), SHA256: store.DigestBytes([]byte("未提交笔记第一行\n第二行"))},
	}
	sess, run1, err := svc.StartSession(context.Background(), choice)
	if err != nil {
		t.Fatal(err)
	}
	svc.Close()

	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ts := store.Tombstone{ID: "ts-reloc-hold", DomainKind: "repo", Identity: origin, Resource: "sub/x.go", Reason: "pending effect", OwnerRunID: run1.ID}
	if err := st.AddTombstone(run1.ID, ts); err != nil {
		t.Fatal(err)
	}
	// 记录旧 cwd，确认 store 拒绝假迁移而接受新位置
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// 原目录彻底删除：只能依靠持久化快照 SessionFiles 与恢复前保存的额外未提交文件备份
	// 先用原位置保存额外未提交文件备份（合法 RecoverySource）
	st1, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	backup, err := st1.SaveRecoveryBackup(run1.ID, origin, []string{rel1, rel2})
	if err != nil {
		t.Fatal(err)
	}
	st1.Close()

	if err := os.RemoveAll(origin); err != nil {
		t.Fatal(err)
	}

	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()
	loc, err := recSvc.RecoverLocation(context.Background(), LocationRecoveryRequest{
		RunID: run1.ID, OriginPath: origin, RecoverySource: backup.Dir,
		NewPath: newPath, ExpectedOID: oid, ExpectedTree: tree,
		Files: []string{rel2}, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("RecoverLocation should succeed from snapshot + saved backup: %v", err)
	}
	if loc.NewPath != newPath || loc.OriginPath != origin || loc.OID != oid || loc.Tree != tree || loc.BackupManifest == "" || loc.Digest == "" {
		t.Fatalf("incomplete RecoveryLocation: %+v", loc)
	}
	for rel, want := range map[string]string{rel1: "未提交笔记第一行\n第二行", rel2: "# 未提交草稿\n"} {
		b, err := os.ReadFile(filepath.Join(newPath, filepath.FromSlash(rel)))
		if err != nil || string(b) != want {
			t.Fatalf("restored uncommitted file %s mismatch: %q err=%v", rel, b, err)
		}
	}

	// 关闭并重新 Open store 验证落盘
	recSvc.Close()
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	locDisk, err := st2.LoadRecoveryLocation(run1.ID)
	if err != nil || locDisk.Digest != loc.Digest || locDisk.NewPath != newPath {
		t.Fatalf("RecoveryLocation not persisted across reopen: %+v err=%v", locDisk, err)
	}
	mAfter, err := st2.LoadMeta(run1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if string(mAfter.FrozenRulesJSON) != string(sess.FrozenRulesJSON) || mAfter.RulesDigest != sess.RulesDigest || mAfter.Group.Name != sess.GroupName {
		t.Fatalf("frozen rules/group changed after relocation: %+v", mAfter)
	}
	snapAfter, err := st2.LoadSessionSnapshot(run1.ID)
	if err != nil || !bytes.Equal(snapAfter.FrozenRulesJSON, sess.FrozenRulesJSON) {
		t.Fatalf("frozen snapshot changed after relocation: err=%v", err)
	}
	tombs, err := st2.OpenTombstones(run1.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundTomb := false
	for _, x := range tombs {
		if x.ID == ts.ID && !x.Released {
			foundTomb = true
		}
	}
	if !foundTomb {
		t.Fatal("tombstone must remain unreleased after location recovery")
	}
}

func runGitCmd(t *testing.T, cwd string, args ...string) error {
	t.Helper()
	cmd := gitCommand(cwd, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return errors.New("git " + strings.Join(args, " ") + " failed: " + err.Error() + ": " + string(out))
	}
	return nil
}

func TestMissingOriginalRequiresValidSaveBeforeOfferingRecovery(t *testing.T) {
	root := t.TempDir()
	origin := initGitDir(t)
	rel := "src/wip.go"
	_ = os.MkdirAll(filepath.Join(origin, "src"), 0o700)
	_ = os.WriteFile(filepath.Join(origin, rel), []byte("package wip // 未保存原内容"), 0o600)

	newPath := t.TempDir()
	if err := runGitCmd(t, filepath.Dir(newPath), "clone", origin, newPath); err != nil {
		t.Fatal(err)
	}
	oid := runGitSession(t, origin, "rev-parse", "HEAD")
	tree := runGitSession(t, origin, "rev-parse", "HEAD^{tree}")

	_, _, insts, bindings := sessionTestRules(t)
	svc, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	choice := makeSessionChoice(origin, "sess-loss", sessionTestFrozenRoles(), bindings, insts)
	choice.SessionFiles = []store.FileSnapshot{
		{Path: rel, Body: []byte("package wip // 未保存原内容"), SHA256: store.DigestBytes([]byte("package wip // 未保存原内容"))},
	}
	_, run1, err := svc.StartSession(context.Background(), choice)
	if err != nil {
		t.Fatal(err)
	}
	svc.Close()

	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	m, err := st.LoadMeta(run1.ID)
	if err != nil {
		t.Fatal(err)
	}
	snapFile := filepath.Join(st.RunDir(run1.ID), filepath.FromSlash(m.SnapshotFile))
	st.Close()

	// 原目录消失 + 快照文件损坏 → 拒绝迁移恢复
	if err := os.RemoveAll(origin); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapFile, []byte("{corrupted-snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}

	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = recSvc.RecoverLocation(context.Background(), LocationRecoveryRequest{
		RunID: run1.ID, OriginPath: origin, NewPath: newPath,
		ExpectedOID: oid, ExpectedTree: tree, Confirmed: true,
	})
	if err == nil {
		t.Fatal("RecoverLocation must fail when origin missing and snapshot corrupt with no valid backup")
	}
	recSvc.Close()

	stAfter, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, lerr := stAfter.LoadRecoveryLocation(run1.ID); lerr == nil {
		stAfter.Close()
		t.Fatal("failed recovery must not persist RecoveryLocation")
	}
	// 快照损坏不被修复重建
	if _, serr := stAfter.LoadSessionSnapshot(run1.ID); serr == nil {
		stAfter.Close()
		t.Fatal("LoadSessionSnapshot must still reject corrupted snapshot (not silently rebuilt)")
	}
	stAfter.Close()

	// 若有独立可读的已保存原规则/文件备份（RecoverySource 指向有效 store 备份目录）→ 可保全恢复
	// 在另一个 run 上保存过有效备份（用同一冻结规则）
	rootB := t.TempDir()
	stB, err := store.Open(rootB)
	if err != nil {
		t.Fatal(err)
	}
	if err := stB.CreateRun(run1.ID, store.Meta{State: "interrupted", Cwd: origin, FrozenRulesJSON: m.FrozenRulesJSON, RulesDigest: m.RulesDigest}); err != nil {
		t.Fatal(err)
	}
	// 构造带原规则与 wip 文件的合法备份目录：先恢复临时源目录生成 SaveRecoveryBackup，再移走源目录
	srcRestore := t.TempDir()
	_ = os.MkdirAll(filepath.Join(srcRestore, "src"), 0o700)
	_ = os.WriteFile(filepath.Join(srcRestore, rel), []byte("package wip // 未保存原内容"), 0o600)
	bk, err := stB.SaveRecoveryBackup(run1.ID, srcRestore, []string{rel})
	if err != nil {
		t.Fatal(err)
	}
	// 把 bk 拷到 root 的对应 run 备份目录供 RecoverySource 使用
	destBkDir := filepath.Join(root, "saved-backup-copy")
	if err := copyDirTree(bk.Dir, destBkDir); err != nil {
		t.Fatal(err)
	}
	stB.Close()

	recSvc2, err := NewRecoveryService(rootB, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc2.Close()
	locB, err := recSvc2.RecoverLocation(context.Background(), LocationRecoveryRequest{
		RunID: run1.ID, OriginPath: origin, RecoverySource: destBkDir, NewPath: newPath,
		ExpectedOID: oid, ExpectedTree: tree, Files: []string{rel}, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("valid independent RecoverySource backup should allow preservation and recovery: %v", err)
	}
	if locB.NewPath != newPath {
		t.Fatalf("unexpected locB: %+v", locB)
	}
}

func copyDirTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600)
	})
}

func TestRecoveryRefusesDirtyOccupiedOrWrongOIDDirectory(t *testing.T) {
	root := t.TempDir()
	origin := initGitDir(t)
	rel := "app/config.local.json"
	_ = os.MkdirAll(filepath.Join(origin, "app"), 0o700)
	origBody := []byte(`{"token":"original-uncommitted-value"}` + "\n")
	if err := os.WriteFile(filepath.Join(origin, filepath.FromSlash(rel)), origBody, 0o600); err != nil {
		t.Fatal(err)
	}
	oid := runGitSession(t, origin, "rev-parse", "HEAD")
	tree := runGitSession(t, origin, "rev-parse", "HEAD^{tree}")

	_, _, insts, bindings := sessionTestRules(t)
	svc, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	choice := makeSessionChoice(origin, "sess-dirty", sessionTestFrozenRoles(), bindings, insts)
	choice.SessionFiles = []store.FileSnapshot{
		{Path: rel, Body: origBody, SHA256: store.DigestBytes(origBody)},
	}
	_, run1, err := svc.StartSession(context.Background(), choice)
	if err != nil {
		t.Fatal(err)
	}
	svc.Close()

	// A. 新目录同名未提交文件已存在但字节不同（脏冲突）：拒绝覆盖并停下，原脏字节保持不动
	dirtyDir := t.TempDir()
	if err := runGitCmd(t, filepath.Dir(dirtyDir), "clone", origin, dirtyDir); err != nil {
		t.Fatal(err)
	}
	conflictBody := []byte(`{"token":"FOREIGN-DIRTY-BYTES"}` + "\n")
	_ = os.MkdirAll(filepath.Join(dirtyDir, "app"), 0o700)
	_ = os.WriteFile(filepath.Join(dirtyDir, filepath.FromSlash(rel)), conflictBody, 0o600)

	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recSvc.RecoverLocation(context.Background(), LocationRecoveryRequest{
		RunID: run1.ID, OriginPath: origin, NewPath: dirtyDir,
		ExpectedOID: oid, ExpectedTree: tree, Confirmed: true,
	}); err == nil {
		t.Fatal("must refuse new directory with conflicting dirty file bytes")
	}
	gotConflict, _ := os.ReadFile(filepath.Join(dirtyDir, filepath.FromSlash(rel)))
	if !bytes.Equal(gotConflict, conflictBody) {
		t.Fatalf("conflicting dirty file must never be overwritten: got %q", gotConflict)
	}
	recSvc.Close()

	// B. 目录正被另一活跃 run 占用（另一 running run 的 meta.Cwd 指向该路径）：拒绝
	occupiedDir := t.TempDir()
	if err := runGitCmd(t, filepath.Dir(occupiedDir), "clone", origin, occupiedDir); err != nil {
		t.Fatal(err)
	}
	stOcc, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := stOcc.CreateRun("run-occupier-active", store.Meta{State: "running", Cwd: occupiedDir, Dir: occupiedDir}); err != nil {
		t.Fatal(err)
	}
	stOcc.Close()
	recSvc2, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recSvc2.RecoverLocation(context.Background(), LocationRecoveryRequest{
		RunID: run1.ID, OriginPath: origin, NewPath: occupiedDir,
		ExpectedOID: oid, ExpectedTree: tree, Confirmed: true,
	}); err == nil {
		t.Fatal("must refuse new directory occupied by another active running run")
	}
	recSvc2.Close()

	// C. Git HEAD OID 与记录不符（不同提交历史）：拒绝
	wrongOIDDir := initGitDir(t)
	_ = os.WriteFile(filepath.Join(wrongOIDDir, "other.txt"), []byte("different history commit\n"), 0o644)
	runGitSession(t, wrongOIDDir, "add", "other.txt")
	runGitSession(t, wrongOIDDir, "commit", "-m", "diverged commit")
	_ = os.MkdirAll(filepath.Join(wrongOIDDir, "app"), 0o700)
	_ = os.WriteFile(filepath.Join(wrongOIDDir, filepath.FromSlash(rel)), origBody, 0o600)

	recSvc3, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc3.Close()
	if _, err := recSvc3.RecoverLocation(context.Background(), LocationRecoveryRequest{
		RunID: run1.ID, OriginPath: origin, NewPath: wrongOIDDir,
		ExpectedOID: oid, ExpectedTree: tree, Confirmed: true,
	}); err == nil {
		t.Fatal("must refuse new directory with mismatched git HEAD OID")
	}
	stEnd, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer stEnd.Close()
	if _, err := stEnd.LoadRecoveryLocation(run1.ID); err == nil {
		t.Fatal("none of the refused recoveries may persist RecoveryLocation")
	}
}

func TestReopenAfterCrashDoesNotReplayToolOrDuplicateMerge(t *testing.T) {
	root := t.TempDir()
	repoDir := initGitDir(t)
	// 准备一个 feature 分支用于真实 git merge
	runGitSession(t, repoDir, "checkout", "-b", "feature-1")
	_ = os.WriteFile(filepath.Join(repoDir, "feat.txt"), []byte("feature content\n"), 0o644)
	runGitSession(t, repoDir, "add", "feat.txt")
	runGitSession(t, repoDir, "commit", "-m", "feature work")
	featOID := runGitSession(t, repoDir, "rev-parse", "HEAD")
	runGitSession(t, repoDir, "checkout", "main")
	mainBefore := runGitSession(t, repoDir, "rev-parse", "HEAD")

	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-crash-recovery"
	if err := st.CreateRun(runID, store.Meta{
		State: "running", Cwd: repoDir, Dir: repoDir,
		StepStates: map[string]string{"step-tool": "running", "step-merge": "running", "step-acked": "running"},
	}); err != nil {
		t.Fatal(err)
	}
	// 给会话冻结规则，便于后续断言不变
	_, fr, _, _ := sessionTestRules(t)
	rawRules, _ := json.Marshal(fr)
	snap := store.SessionSnapshot{
		ID: "snap-crash", Dir: repoDir, DefaultRole: "analyst",
		Group:           store.GroupSpec{Name: "grp-crash", DefaultRole: "analyst"},
		FrozenRulesJSON: rawRules, RulesDigest: store.DigestBytes(rawRules),
	}
	if err := st.Freeze(runID, snap); err != nil {
		t.Fatal(err)
	}

	var externalWrites atomic.Int32
	crashErr := errors.New("simulated power loss after effect before persistence")
	// 1) tool-write-1：外部副作用发生（writeCount=1），但 AfterEffect 崩溃，intent 停在 started
	_, _, err = st.Execute(context.Background(), runID, store.Intent{
		ActionID: "tool-write-1", StepID: "step-tool", Kind: "tool.write", Payload: json.RawMessage(`{"file":"a.txt"}`),
	}, func(_ context.Context) ([]byte, error) {
		externalWrites.Add(1)
		return []byte("side-effect-done"), nil
	})
	_ = err
	// 上面未注入钩子，正常完成了；改用 AfterEffect 钩子制造真正 started 中断：
	// 直接用带钩子的新动作：先重置钩子
	st.SetHooks(store.Hooks{
		AfterEffect: func() error { return crashErr },
	})
	_, _, err = st.Execute(context.Background(), runID, store.Intent{
		ActionID: "tool-crash-1", StepID: "step-tool", Kind: "tool.write", Payload: json.RawMessage(`{"file":"b.txt"}`),
	}, func(_ context.Context) ([]byte, error) {
		externalWrites.Add(1)
		return []byte(`{"wrote":"b.txt"}`), nil
	})
	if err == nil || !strings.Contains(err.Error(), "after effect") {
		t.Fatalf("expected simulated after-effect crash, got %v", err)
	}
	st.SetHooks(store.Hooks{})

	// 2) merge：git merge 真实发生并产生 merge commit，但结果未持久化即崩溃
	st.SetHooks(store.Hooks{
		AfterEffect: func() error { return crashErr },
	})
	_, _, err = st.Execute(context.Background(), runID, store.Intent{
		ActionID: "merge-crash-1", StepID: "step-merge", Kind: "git.merge",
		Payload: json.RawMessage(`{"targetBranch":"main","featureOID":"` + featOID + `"}`),
	}, func(_ context.Context) ([]byte, error) {
		cmd := gitCommand(repoDir, "merge", "--no-ff", "-m", "merge feature-1", "feature-1")
		out, merr := cmd.CombinedOutput()
		if merr != nil {
			return nil, errors.New(string(out))
		}
		externalWrites.Add(1)
		return []byte(runGitSession(t, repoDir, "rev-parse", "HEAD")), nil
	})
	if err == nil {
		t.Fatal("expected simulated merge crash after git merge")
	}
	st.SetHooks(store.Hooks{})

	// 3) tool-acked-1：外部副作用已执行，且结果事件已写入 events.jsonl，只是 intent 停在 started
	ackedPayload := json.RawMessage(`{"file":"c.txt"}`)
	st.SetHooks(store.Hooks{
		AfterEffect: func() error { return crashErr },
	})
	_, _, err = st.Execute(context.Background(), runID, store.Intent{
		ActionID: "tool-acked-1", StepID: "step-acked", Kind: "tool.write", Payload: ackedPayload,
	}, func(_ context.Context) ([]byte, error) {
		externalWrites.Add(1)
		// 在回调内写结果事件（模拟已写事件只缺应答落盘），随后通过 AfterEffect 钩子崩溃
		if _, evErr := st.AppendEvent(runID, store.EventRecord{
			Kind: "tool.result", StepID: "step-acked", Body: `{"actionId":"tool-acked-1","result":"acked-output-ok"}`,
			Data: mustJSONForTest(map[string]string{"actionId": "tool-acked-1", "result": "acked-output-ok"}),
		}); evErr != nil {
			return nil, evErr
		}
		return []byte("acked-output-ok"), nil
	})
	if err == nil {
		t.Fatal("expected simulated after-effect crash for tool-acked-1")
	}
	st.SetHooks(store.Hooks{})

	// 关掉 store 模拟进程退出，用新实例 Open 读盘
	st.Close()

	var modelCalls atomic.Int32
	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{
		OnModel:         func() { modelCalls.Add(1) },
		OnExternalWrite: func() { externalWrites.Add(100) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()

	scan, err := recSvc.ScanRecovery()
	if err != nil || scan.ModelCalls != 0 || len(scan.Runs) == 0 {
		t.Fatalf("ScanRecovery returned invalid summary: %+v err=%v", scan, err)
	}
	if modelCalls.Load() != 0 {
		t.Fatalf("ScanRecovery must never invoke model callbacks, got %d", modelCalls.Load())
	}
	writesAfterScan := externalWrites.Load()

	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	mScanned, err := st2.LoadMeta(runID)
	if err != nil {
		t.Fatal(err)
	}
	if mScanned.State != "interrupted" || mScanned.StepStates["step-tool"] != "interrupted" || mScanned.StepStates["step-merge"] != "interrupted" {
		t.Fatalf("running run/steps not marked interrupted on scan: state=%s steps=%v", mScanned.State, mScanned.StepStates)
	}
	st2.Close()

	// Reconcile 未充分取证的外部写入：保持 unknown 且 NeedsHuman，绝不重发外部写
	resUnknown, err := recSvc.Reconcile(runID, ReconcileEvidence{ActionID: "tool-crash-1", IntentID: "tool-crash-1"})
	if err != nil {
		t.Fatalf("Reconcile unknown: %v", err)
	}
	if resUnknown.Replayed || externalWrites.Load() != writesAfterScan {
		t.Fatalf("Reconcile replayed external write: before=%d after=%d", writesAfterScan, externalWrites.Load())
	}
	if !resUnknown.NeedsHuman || (resUnknown.State != store.TxEffectUnknown && resUnknown.Status != "unknown") {
		t.Fatalf("unproven effect must stay effect_unknown/unknown and NeedsHuman: %+v", resUnknown)
	}

	// Reconcile 已真实发生的 merge：核对真实 git parents/tree 后补记审计，不重复 merge
	mergeHead := runGitSession(t, repoDir, "rev-parse", "HEAD")
	mergeTree := runGitSession(t, repoDir, "rev-parse", "HEAD^{tree}")
	resMerge, err := recSvc.Reconcile(runID, ReconcileEvidence{
		ActionID: "merge-crash-1", IntentID: "merge-crash-1",
		ObservedDone: true, Result: []byte(mergeHead), MergeRepo: repoDir,
		MergeCommitOID: mergeHead, ExpectedTree: mergeTree, ExpectedParentOID: mainBefore,
	})
	if err != nil {
		t.Fatalf("Reconcile merge with verified OIDs: %v", err)
	}
	if resMerge.Replayed {
		t.Fatal("reconciled merge must report Replayed=false")
	}
	afterMergeHead := runGitSession(t, repoDir, "rev-parse", "HEAD")
	if afterMergeHead != mergeHead {
		t.Fatalf("HEAD moved after merge reconcile (double merge?): before=%s after=%s", mergeHead, afterMergeHead)
	}
	parents := strings.Fields(runGitSession(t, repoDir, "rev-list", "--parents", "-n", "1", "HEAD"))
	if len(parents) != 3 || parents[1] != mainBefore || parents[2] != featOID {
		t.Fatalf("merge commit must have exact parents (%s, %s): got %v", mainBefore, featOID, parents)
	}

	// Reconcile 已写事件只缺应答落盘的步骤：补记结果，不重发外部副作用
	resAcked, err := recSvc.Reconcile(runID, ReconcileEvidence{
		ActionID: "tool-acked-1", IntentID: "tool-acked-1",
		ObservedDone: true, EventWritten: true, Result: []byte("acked-output-ok"),
	})
	if err != nil || resAcked.Replayed || externalWrites.Load() != writesAfterScan {
		t.Fatalf("reconcile acknowledged event must backfill without replaying: %+v writes=%d err=%v", resAcked, externalWrites.Load(), err)
	}

	// 跨重启再次核对：重开 store 确认 reconcile 审计已落盘，且没有任何重跑
	recSvc.Close()
	st3, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st3.Close()
	events, err := st3.ReadEvents(runID)
	if err != nil {
		t.Fatal(err)
	}
	mergeAuditCount := 0
	for _, ev := range events.Records {
		if strings.HasPrefix(ev.Kind, "reconcile.") && strings.Contains(string(ev.Data)+ev.Body, "merge-crash-1") {
			mergeAuditCount++
		}
	}
	if mergeAuditCount != 1 {
		t.Fatalf("expected exactly one persisted merge reconcile audit event, got %d", mergeAuditCount)
	}
	if externalWrites.Load() != writesAfterScan || modelCalls.Load() != 0 {
		t.Fatalf("external effects or model were invoked during recovery: writes=%d (want %d) model=%d", externalWrites.Load(), writesAfterScan, modelCalls.Load())
	}
}

func mustJSONForTest(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func TestInvalidSessionNeverColdStarts(t *testing.T) {
	root := t.TempDir()
	workDir := t.TempDir()
	_, _, insts, bindings := sessionTestRules(t)
	svc, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	choice := makeSessionChoice(workDir, "sess-cold", sessionTestFrozenRoles(), bindings, insts)
	_, run1, err := svc.StartSession(context.Background(), choice)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := svc.LoadSession(choice.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	svc.Close()

	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()

	badCases := []ColdStartRequest{
		{RunID: run1.ID, ErrKind: agent.ErrKind("auth-failed"), Cwd: workDir, FrozenRulesDigest: sess.RulesDigest},
		{RunID: run1.ID, ErrKind: agent.ErrKind("permission-denied"), Cwd: workDir, FrozenRulesDigest: sess.RulesDigest},
		{RunID: run1.ID, ErrKind: agent.ErrKind("rate-limited"), Cwd: workDir, FrozenRulesDigest: sess.RulesDigest},
		{RunID: run1.ID, ErrKind: agent.ErrKind("network-error"), Cwd: workDir, FrozenRulesDigest: sess.RulesDigest},
		{RunID: run1.ID, ErrKind: agent.ErrKind(""), Cwd: workDir, FrozenRulesDigest: sess.RulesDigest},
		{RunID: run1.ID, ErrKind: agent.ErrKind("cancelled"), Cwd: workDir, FrozenRulesDigest: sess.RulesDigest},
		// session-expired 但跨 cwd 拒绝
		{RunID: run1.ID, ErrKind: agent.ErrSessionExpired, Cwd: t.TempDir(), FrozenRulesDigest: sess.RulesDigest},
		// session-expired 但冻结规则摘要不符拒绝
		{RunID: run1.ID, ErrKind: agent.ErrSessionExpired, Cwd: workDir, FrozenRulesDigest: "different-digest"},
		// session-expired 但入口版本变化拒绝
		{RunID: run1.ID, StepID: "st-ver", ErrKind: agent.ErrSessionExpired, Cwd: workDir, FrozenRulesDigest: sess.RulesDigest, Entry: "dsh", EntryVersion: "99.0.0"},
	}
	// 先记录冻结入口版本（通过绑定/快照 Member 信息核对）
	for _, bc := range badCases {
		if bc.EntryVersion == "99.0.0" {
			// 写入 step 入口版本快照供 RecoveryService 对照
			writeStepEntryMeta(t, root, run1.ID, bc.StepID, "dsh", "0.3.0")
		}
	}
	for _, bc := range badCases {
		prop, err := recSvc.EvaluateColdStart(bc)
		if err == nil && prop.ColdStarted {
			t.Fatalf("cold start must be refused for non-matching case: %+v", bc)
		}
	}

	// 明确 session-expired 且规则/cwd/入口版本完全一致：允许 ColdStarted 且不含旧 session 上下文
	writeStepEntryMeta(t, root, run1.ID, "st-ok", "dsh", "0.3.0")
	okProp, err := recSvc.EvaluateColdStart(ColdStartRequest{
		RunID: run1.ID, StepID: "st-ok", ErrKind: agent.ErrSessionExpired,
		Cwd: workDir, Entry: "dsh", EntryVersion: "0.3.0",
		FrozenRulesDigest: sess.RulesDigest, BackendSessionID: "backend-old-session-id",
		Prompt: "原任务提示词",
	})
	if err != nil {
		t.Fatalf("explicit session-expired with identical context should allow cold start: %v", err)
	}
	if !okProp.ColdStarted || okProp.BackendSessionID != "" || okProp.Kind != StepKindColdStart {
		t.Fatalf("cold start proposal must set ColdStarted and empty BackendSessionID: %+v", okProp)
	}
}

func writeStepEntryMeta(t *testing.T, root, runID, stepID, entry, version string) {
	t.Helper()
	p := filepath.Join(root, "runs", runID, "step-entries.json")
	m := map[string]map[string]string{}
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	m[stepID] = map[string]string{"entry": entry, "entryVersion": version}
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestInterruptedStepOffersExplicitResumeOrRerunNotAutoLoop(t *testing.T) {
	root := t.TempDir()
	workDir := t.TempDir()
	_, _, insts, bindings := sessionTestRules(t)
	svc, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	choice := makeSessionChoice(workDir, "sess-resume", sessionTestFrozenRoles(), bindings, insts)
	sess, run1, err := svc.StartSession(context.Background(), choice)
	if err != nil {
		t.Fatal(err)
	}
	// 持久化两个后端步骤：一个已取消，一个在 running（重启后 interrupted）
	rState := run1
	rState.Steps = map[string]*Step{
		"step-cancelled": {
			StepSpec: StepSpec{ID: "step-cancelled", RunID: run1.ID, SessionID: sess.ID, MemberID: bindings[1].Member, Prompt: "被取消的写任务", BackendSessionID: "backend-cancel-1", Cwd: workDir, FrozenRulesDigest: sess.RulesDigest},
			Status:   StepCancelled,
		},
		"step-int": {
			StepSpec: StepSpec{ID: "step-int", RunID: run1.ID, SessionID: sess.ID, MemberID: bindings[0].Member, Prompt: "被中断的分析任务", BackendSessionID: "backend-int-1", Cwd: workDir, Entry: "dsh", EntryVersion: "0.3.0", FrozenRulesDigest: sess.RulesDigest},
			Status:   StepRunning,
		},
	}
	rState.StepOrder = []string{"step-cancelled", "step-int"}
	writePersistedRunForRecovery(t, mustOpenStore(t, root), rState)

	// 更新 store meta 让 step-cancelled 为 cancelled、step-int 为 running
	st := mustOpenStore(t, root)
	m, err := st.LoadMeta(run1.ID)
	if err != nil {
		t.Fatal(err)
	}
	m.StepStates["step-cancelled"] = "cancelled"
	m.StepStates["step-int"] = "running"
	m.State = "running"
	// 通过再 Freeze 不改 meta.StepStates 直接写？使用 CreateRun 会覆盖——改走文件落盘
	if err := writeJSONAtomic(filepath.Join(st.RunDir(m.RunID), "meta.json"), m); err != nil {
		st.Close()
		t.Fatal(err)
	}
	st.Close()
	svc.Close()

	var modelCalls atomic.Int32
	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{OnModel: func() { modelCalls.Add(1) }})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()

	if _, err := recSvc.ScanRecovery(); err != nil {
		t.Fatal(err)
	}
	stAfter, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	mAfter, err := stAfter.LoadMeta(run1.ID)
	if err != nil {
		t.Fatal(err)
	}
	stAfter.Close()
	if mAfter.StepStates["step-int"] != "interrupted" {
		t.Fatalf("running step must become interrupted after scan: %+v", mAfter.StepStates)
	}
	if mAfter.StepStates["step-cancelled"] != "cancelled" {
		t.Fatalf("cancelled backend step must not be revived by scan: %+v", mAfter.StepStates)
	}
	if modelCalls.Load() != 0 {
		t.Fatal("no model call may happen during scan or recovery option listing")
	}

	// 支持 Resume 的入口：提供 resume 与重跑选项，但不自动执行
	opts, err := recSvc.StepRecoveryOptions(run1.ID, "step-int", agent.Caps{Resume: true})
	if err != nil {
		t.Fatal(err)
	}
	var hasResume bool
	for _, o := range opts {
		if o.AutoRestart {
			t.Fatalf("option must never AutoRestart: %+v", o)
		}
		if o.Kind == "resume" {
			hasResume = true
		}
	}
	if !hasResume {
		t.Fatalf("Caps.Resume=true should offer explicit resume option: %+v", opts)
	}
	res, err := recSvc.ChooseStepRecovery(run1.ID, "step-int", "resume", agent.Caps{Resume: true})
	if err != nil || !res.Accepted || res.Step.BackendSessionID != "backend-int-1" || res.Step.Origin != "resume" {
		t.Fatalf("explicit resume should produce resume proposal bound to original backend session: %+v err=%v", res, err)
	}
	if modelCalls.Load() != 0 {
		t.Fatal("ChooseStepRecovery must only prepare an explicit action, not auto-run model")
	}

	// Caps.Resume=false：不提供保证恢复原上下文的 resume，只给冷启重做/新建并附诚实说明
	optsNoResume, err := recSvc.StepRecoveryOptions(run1.ID, "step-int", agent.Caps{Resume: false})
	if err != nil {
		t.Fatal(err)
	}
	hasHonestCold := false
	for _, o := range optsNoResume {
		if o.Kind == "resume" {
			t.Fatalf("Caps.Resume=false must not offer resume-original option: %+v", optsNoResume)
		}
		if o.HonestNote == "" {
			t.Fatalf("recovery option must carry honest explanation: %+v", o)
		}
		if o.Kind == "cold-rerun" || o.Kind == "rerun" {
			hasHonestCold = true
		}
	}
	if !hasHonestCold {
		t.Fatalf("Caps.Resume=false should offer cold-rerun/new option: %+v", optsNoResume)
	}
	if _, err := recSvc.ChooseStepRecovery(run1.ID, "step-int", "resume", agent.Caps{Resume: false}); err == nil {
		t.Fatal("Choosing resume on Caps.Resume=false must be refused rather than faking context")
	}
	coldChoice, err := recSvc.ChooseStepRecovery(run1.ID, "step-int", "cold-rerun", agent.Caps{Resume: false})
	if err != nil || !coldChoice.Accepted || !coldChoice.Step.ColdStarted || coldChoice.Step.BackendSessionID != "" {
		t.Fatalf("cold-rerun must be marked ColdStarted without old session context: %+v err=%v", coldChoice, err)
	}

	// 已取消的 step：即使用户续聊也不自动重启；显式选项默认不含原上下文 resume
	cancelOpts, err := recSvc.StepRecoveryOptions(run1.ID, "step-cancelled", agent.Caps{Resume: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range cancelOpts {
		if o.AutoRestart {
			t.Fatalf("cancelled step option must never auto restart: %+v", o)
		}
	}
}

func mustOpenStore(t *testing.T, root string) *store.Store {
	t.Helper()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return st
}
