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
	backupVerified, _, err := store.ReadRecoveryBackup(filepath.Dir(loc.BackupManifest))
	if err != nil {
		t.Fatalf("persisted RecoveryLocation backup manifest invalid: %v", err)
	}
	manifestPaths := map[string]bool{}
	for _, fe := range backupVerified.Manifest.Files {
		if !strings.HasPrefix(fe.Path, "files/") || strings.Contains(fe.Path, "files/files/") {
			t.Fatalf("backup manifest must list each original relative path once without files/ key duplication: %+v", fe)
		}
		manifestPaths[strings.TrimPrefix(fe.Path, "files/")] = true
	}
	if len(manifestPaths) != 2 || !manifestPaths[filepath.ToSlash(rel1)] || !manifestPaths[filepath.ToSlash(rel2)] {
		t.Fatalf("backup manifest must cover snapshot and independent backup files exactly once: %+v", backupVerified.Manifest.Files)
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
	if scan.InterruptedRuns != 1 {
		t.Fatalf("本轮扫描新标 interrupted 的 run 应只有 1 个，实际 %d", scan.InterruptedRuns)
	}
	scanAgain, err := recSvc.ScanRecovery()
	if err != nil || scanAgain.InterruptedRuns != 0 {
		t.Fatalf("再次扫描不得重复计数已 interrupted 的 run: %+v err=%v", scanAgain, err)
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
	if resMerge.State != store.TxDone || resMerge.Status != "reconciled" || !resMerge.Reconciled {
		t.Fatalf("verified merge must complete intent and report reconciled: %+v", resMerge)
	}
	if string(resMerge.Result) != mergeHead {
		t.Fatalf("verified merge result must be verified commit OID: got=%q want=%q", resMerge.Result, mergeHead)
	}
	if resMerge.Replayed {
		t.Fatal("reconciled merge must report Replayed=false")
	}
	repeatMerge, err := recSvc.Reconcile(runID, ReconcileEvidence{
		ActionID: "merge-crash-1", IntentID: "merge-crash-1",
		Result: []byte("forged-on-replay"), MergeRepo: repoDir,
		MergeCommitOID: mergeHead, ExpectedTree: mergeTree, ExpectedParentOID: mainBefore,
	})
	if err != nil || !repeatMerge.AlreadyDone || string(repeatMerge.Result) != mergeHead {
		t.Fatalf("merge reconcile replay must return persisted done result: %+v err=%v", repeatMerge, err)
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
	if resAcked.State != store.TxDone || string(resAcked.Result) != "acked-output-ok" {
		t.Fatalf("acked reconcile must use persisted event result: %+v", resAcked)
	}
	repeatAck, err := recSvc.Reconcile(runID, ReconcileEvidence{
		ActionID: "tool-acked-1", IntentID: "tool-acked-1",
		Result: []byte("forged-again"),
	})
	if err != nil || !repeatAck.AlreadyDone || string(repeatAck.Result) != "acked-output-ok" {
		t.Fatalf("acked reconcile replay must be idempotent: %+v err=%v", repeatAck, err)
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
	for _, id := range []string{"merge-crash-1", "tool-acked-1"} {
		in, ierr := st3.LoadIntent(runID, id)
		if ierr != nil || in.State != store.TxDone {
			t.Fatalf("reconcile must persist TxDone for %s: %+v err=%v", id, in, ierr)
		}
	}
	mFinal, err := st3.LoadMeta(runID)
	if err != nil {
		t.Fatal(err)
	}
	if !mFinal.NeedsHuman {
		t.Fatal("仍有 tool-crash-1 未决副作用的 run 不得因其它 intent 对账而清 NeedsHuman")
	}
	if externalWrites.Load() != writesAfterScan || modelCalls.Load() != 0 {
		t.Fatalf("external effects or model were invoked during recovery: writes=%d (want %d) model=%d", externalWrites.Load(), writesAfterScan, modelCalls.Load())
	}
}

// TestReconcileUsesExactStoredActionResultAndDigest 固化未认证 actionId 前缀不能冒充、事件结果为准且摘要不符保持 unknown。
func TestReconcileUsesExactStoredActionResultAndDigest(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-reconcile-exact"
	if err := st.CreateRun(runID, store.Meta{RunID: runID, State: "running", Cwd: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	st.SetHooks(store.Hooks{AfterEffect: func() error { return errors.New("simulated crash after effect") }})
	_, _, err = st.Execute(context.Background(), runID, store.Intent{
		ActionID: "m1", StepID: "step-m1", Kind: "tool.write", Payload: json.RawMessage(`{"x":1}`),
	}, func(context.Context) ([]byte, error) { return []byte("real-side-effect"), nil })
	if err == nil {
		t.Fatal("expected AfterEffect crash to leave intent started")
	}
	st.SetHooks(store.Hooks{})
	if _, err := st.AppendEvent(runID, store.EventRecord{
		Kind: "tool.result", StepID: "step-m10",
		Data: mustJSONForTest(map[string]string{"actionId": "m10", "result": "prefix-collision"}),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendEvent(runID, store.EventRecord{
		Kind: "tool.progress", StepID: "step-m1",
		Data: mustJSONForTest(map[string]string{"actionId": "m1", "result": "not-a-result-kind"}),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendEvent(runID, store.EventRecord{
		Kind: "tool.result", StepID: "step-other",
		Data: mustJSONForTest(map[string]string{"actionId": "m1", "result": "wrong-step-result"}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()
	res, err := recSvc.Reconcile(runID, ReconcileEvidence{
		ActionID: "m1", ObservedDone: true, EventWritten: true, Result: []byte("forged-caller-result"),
	})
	if err != nil || res.Reconciled || res.State != store.TxEffectUnknown || !res.NeedsHuman {
		t.Fatalf("m1 不得借用 m10 的事件或调用方伪造 Result 补记 done: %+v err=%v", res, err)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	in, err := st2.LoadIntent(runID, "m1")
	if err != nil || in.State != store.TxEffectUnknown || bytes.Equal(in.Result, []byte("forged-caller-result")) {
		t.Fatalf("错误证据后 intent 必须保持 effect_unknown 且不落伪造结果: %+v err=%v", in, err)
	}
	if _, err := st2.AppendEvent(runID, store.EventRecord{
		Kind: "tool.result", StepID: "step-m1",
		Data: mustJSONForTest(map[string]string{"actionId": "m1", "result": "event-real-result"}),
	}); err != nil {
		t.Fatal(err)
	}
	st2.Close()

	res, err = recSvc.Reconcile(runID, ReconcileEvidence{
		ActionID: "m1", Result: []byte("caller-says-this"), ResultDigest: store.DigestBytes([]byte("wrong-digest-target")),
	})
	if err != nil || res.Reconciled || res.State != store.TxEffectUnknown {
		t.Fatalf("ResultDigest 与落盘事件结果不符必须保持 unknown: %+v err=%v", res, err)
	}
	res, err = recSvc.Reconcile(runID, ReconcileEvidence{
		ActionID: "m1", Result: []byte("caller-says-this"), ResultDigest: store.DigestBytes([]byte("event-real-result")),
	})
	if err != nil || !res.Reconciled || res.State != store.TxDone || string(res.Result) != "event-real-result" {
		t.Fatalf("摘要匹配时必须采用落盘事件 result 补 done: %+v err=%v", res, err)
	}
	again, err := recSvc.Reconcile(runID, ReconcileEvidence{
		ActionID: "m1", Result: []byte("different-replay"), ResultDigest: store.DigestBytes([]byte("event-real-result")),
	})
	if err != nil || !again.AlreadyDone || string(again.Result) != "event-real-result" {
		t.Fatalf("重复 Reconcile 必须幂等返回已落盘结果: %+v err=%v", again, err)
	}

	st3, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st3.Close()
	final, err := st3.LoadIntent(runID, "m1")
	if err != nil || final.State != store.TxDone || final.Seq == 0 || string(final.Result) != "event-real-result" {
		t.Fatalf("补记 TxDone 必须按正式 journal/tx 结构递增 seq 并保存结果: %+v err=%v", final, err)
	}
	mFinal, err := st3.LoadMeta(runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, note := range mFinal.RecoveryNotes {
		if strings.Contains(note, "action m1 outcome unknown") {
			t.Fatalf("recovered intent must remove its stale unknown recovery note: %v", mFinal.RecoveryNotes)
		}
	}
}

// TestReconcileVerifiedMergeCompletesIntentAndClearsNeedsHuman 固化已验证祖先 merge 提交可完成 intent、清唯一未决 NeedsHuman 且后续提交不影响判断。
func TestReconcileVerifiedMergeCompletesIntentAndClearsNeedsHuman(t *testing.T) {
	root := t.TempDir()
	repo := initGitDir(t)
	runGitSession(t, repo, "checkout", "-b", "feature-reconcile")
	if err := os.WriteFile(filepath.Join(repo, "feature.txt"), []byte("feature body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitSession(t, repo, "add", "feature.txt")
	runGitSession(t, repo, "commit", "-m", "feature work")
	runGitSession(t, repo, "checkout", "main")
	mainBefore := runGitSession(t, repo, "rev-parse", "HEAD")

	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-merge-reconcile-one"
	if err := st.CreateRun(runID, store.Meta{
		RunID: runID, State: "running", Cwd: repo, Dir: repo,
		StepStates: map[string]string{"step-merge": "running"},
	}); err != nil {
		t.Fatal(err)
	}
	st.SetHooks(store.Hooks{AfterEffect: func() error { return errors.New("simulated crash after merge") }})
	_, _, err = st.Execute(context.Background(), runID, store.Intent{
		ActionID: "merge-only", StepID: "step-merge", Kind: "git.merge",
		Payload: json.RawMessage(`{"target":"main","feature":"feature-reconcile"}`),
	}, func(context.Context) ([]byte, error) {
		if err := runGitCmd(t, repo, "merge", "--no-ff", "-m", "merge feature-reconcile", "feature-reconcile"); err != nil {
			return nil, err
		}
		return []byte(runGitSession(t, repo, "rev-parse", "HEAD")), nil
	})
	if err == nil {
		t.Fatal("expected simulated post-merge crash")
	}
	st.SetHooks(store.Hooks{})
	mergeHead := runGitSession(t, repo, "rev-parse", "HEAD")
	mergeTree := runGitSession(t, repo, "rev-parse", "HEAD^{tree}")
	parents := strings.Fields(runGitSession(t, repo, "rev-list", "--parents", "-n", "1", mergeHead))
	if len(parents) != 3 || parents[1] != mainBefore {
		t.Fatalf("test setup merge commit parents invalid: %v mainBefore=%s", parents, mainBefore)
	}
	writePersistedRunForRecovery(t, st, RunState{
		ID: runID, SessionID: "sess-merge-one", State: "running",
		Steps: map[string]*Step{
			"step-merge": {StepSpec: StepSpec{ID: "step-merge", RunID: runID}, Status: StepRunning, Reason: "crashed mid merge"},
		},
	})
	st.Close()

	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()
	scan, err := recSvc.ScanRecovery()
	if err != nil || scan.InterruptedRuns != 1 {
		t.Fatalf("expected one newly interrupted run, got %+v err=%v", scan, err)
	}
	// 在待对账 merge 提交之上继续产生新提交；祖先核验仍须识别原 merge，不得只比 HEAD。
	if err := os.WriteFile(filepath.Join(repo, "after.txt"), []byte("later commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitSession(t, repo, "add", "after.txt")
	runGitSession(t, repo, "commit", "-m", "later work")
	laterHead := runGitSession(t, repo, "rev-parse", "HEAD")
	wrongTree := runGitSession(t, repo, "rev-parse", "HEAD^{tree}")

	for name, ev := range map[string]ReconcileEvidence{
		"missing tree/parent": {ActionID: "merge-only", MergeRepo: repo, MergeCommitOID: mergeHead},
		"wrong tree":          {ActionID: "merge-only", MergeRepo: repo, MergeCommitOID: mergeHead, ExpectedTree: wrongTree, ExpectedParentOID: mainBefore},
	} {
		bad, berr := recSvc.Reconcile(runID, ev)
		if berr != nil || bad.Reconciled || bad.State != store.TxEffectUnknown {
			t.Fatalf("merge evidence %s must stay unknown, not done: %+v err=%v", name, bad, berr)
		}
	}
	res, err := recSvc.Reconcile(runID, ReconcileEvidence{
		ActionID: "merge-only", IntentID: "merge-only", MergeRepo: repo,
		MergeCommitOID: mergeHead, ExpectedTree: mergeTree, ExpectedParentOID: mainBefore,
	})
	if err != nil || !res.Reconciled || res.State != store.TxDone || string(res.Result) != mergeHead {
		t.Fatalf("ancestor verified merge must reconcile TxDone even after later commits: %+v err=%v", res, err)
	}
	if got := runGitSession(t, repo, "rev-parse", "HEAD"); got != laterHead {
		t.Fatalf("reconcile must not replay merge or move HEAD: got=%s want=%s", got, laterHead)
	}
	scanAfter, err := recSvc.ScanRecovery()
	if err != nil || scanAfter.InterruptedRuns != 0 || len(scanAfter.Runs) != 0 {
		t.Fatalf("reconciled run must not be re-marked needs-human by next scan: %+v err=%v", scanAfter, err)
	}
	again, err := recSvc.Reconcile(runID, ReconcileEvidence{
		ActionID: "merge-only", MergeRepo: repo, MergeCommitOID: mergeHead,
	})
	if err != nil || !again.AlreadyDone || string(again.Result) != mergeHead {
		t.Fatalf("merge reconcile replay must be idempotent: %+v err=%v", again, err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	m, err := st2.LoadMeta(runID)
	if err != nil || m.NeedsHuman {
		t.Fatalf("唯一未决 merge 获证后必须清除 NeedsHuman: %+v err=%v", m, err)
	}
	in, err := st2.LoadIntent(runID, "merge-only")
	if err != nil || in.State != store.TxDone || string(in.Result) != mergeHead {
		t.Fatalf("verified merge intent must be TxDone persisted: %+v err=%v", in, err)
	}
	for _, note := range m.RecoveryNotes {
		if strings.Contains(note, "action merge-only outcome unknown") {
			t.Fatalf("reconciled intent must not retain stale unknown recovery note: %v", m.RecoveryNotes)
		}
	}
	rawState, err := os.ReadFile(filepath.Join(st2.RunDir(runID), "engine-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stateDoc struct {
		Run RunState `json:"run"`
	}
	if err := json.Unmarshal(rawState, &stateDoc); err != nil {
		t.Fatal(err)
	}
	if stateDoc.Run.Steps["step-merge"].Status != StepDone || stateDoc.Run.NeedsHuman || stateDoc.Run.State != "idle" {
		t.Fatalf("settled engine-state must persist step done/needsHuman false/idle: %+v", stateDoc.Run)
	}
	if stateDoc.Run.Steps["step-merge"].Reason != "" {
		t.Fatalf("settled engine step must not retain stale reason: %q", stateDoc.Run.Steps["step-merge"].Reason)
	}
}

// TestReconcileDoesNotClearUnrelatedNeedsHuman 固化 intent 获证只收敛对应步骤，不清其它人工 needs-human。
func TestReconcileDoesNotClearUnrelatedNeedsHuman(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-unrelated-human"
	if err := st.CreateRun(runID, store.Meta{
		RunID: runID, State: "needs-human", NeedsHuman: true, Cwd: t.TempDir(),
		StepStates: map[string]string{"step-unrelated": "interrupted"},
	}); err != nil {
		t.Fatal(err)
	}
	st.SetHooks(store.Hooks{AfterEffect: func() error { return errors.New("simulated crash") }})
	_, _, err = st.Execute(context.Background(), runID, store.Intent{
		ActionID: "unrelated-done", StepID: "step-unrelated", Kind: "tool.write", Payload: json.RawMessage(`{"x":1}`),
	}, func(context.Context) ([]byte, error) { return []byte("ok"), nil })
	if err == nil {
		t.Fatal("expected simulated crash")
	}
	st.SetHooks(store.Hooks{})
	if _, err := st.AppendEvent(runID, store.EventRecord{
		Kind: "tool.result", StepID: "step-unrelated",
		Data: mustJSONForTest(map[string]string{"actionId": "unrelated-done", "result": "ok"}),
	}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()
	res, err := recSvc.Reconcile(runID, ReconcileEvidence{ActionID: "unrelated-done"})
	if err != nil || !res.Reconciled || res.State != store.TxDone {
		t.Fatalf("intent itself should reconcile done: %+v err=%v", res, err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	m, err := st2.LoadMeta(runID)
	if err != nil || !m.NeedsHuman || m.State != "needs-human" {
		t.Fatalf("intent reconciliation must not clear unrelated human needs-human state: %+v err=%v", m, err)
	}
}

// TestRecoverLocationCorruptSnapshotIgnoresReadableOrigin 固化原快照损坏时，即使 origin 当前可读也不得冒充原未提交文件来源。
func TestRecoverLocationCorruptSnapshotIgnoresReadableOrigin(t *testing.T) {
	root := t.TempDir()
	origin := initGitDir(t)
	rel := "notes/wip.txt"
	if err := os.MkdirAll(filepath.Join(origin, "notes"), 0o700); err != nil {
		t.Fatal(err)
	}
	body := []byte("original uncommitted body\n")
	if err := os.WriteFile(filepath.Join(origin, filepath.FromSlash(rel)), body, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, insts, bindings := sessionTestRules(t)
	svc, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	choice := makeSessionChoice(origin, "sess-corrupt-readable", sessionTestFrozenRoles(), bindings, insts)
	choice.SessionFiles = []store.FileSnapshot{{Path: rel, Body: body, SHA256: store.DigestBytes(body)}}
	_, run1, err := svc.StartSession(context.Background(), choice)
	if err != nil {
		t.Fatal(err)
	}
	svc.Close()
	oid := runGitSession(t, origin, "rev-parse", "HEAD")
	tree := runGitSession(t, origin, "rev-parse", "HEAD^{tree}")
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	m, err := st.LoadMeta(run1.ID)
	if err != nil {
		t.Fatal(err)
	}
	backup, err := st.SaveRecoveryBackup(run1.ID, origin, []string{rel})
	if err != nil {
		t.Fatal(err)
	}
	snapFile := filepath.Join(st.RunDir(run1.ID), filepath.FromSlash(m.SnapshotFile))
	if err := os.WriteFile(snapFile, []byte("{corrupt-snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	st.Close()
	newPath := t.TempDir()
	if err := runGitCmd(t, filepath.Dir(newPath), "clone", origin, newPath); err != nil {
		t.Fatal(err)
	}
	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()
	if _, err := recSvc.RecoverLocation(context.Background(), LocationRecoveryRequest{
		RunID: run1.ID, OriginPath: origin, NewPath: newPath,
		ExpectedOID: oid, ExpectedTree: tree, Confirmed: true,
	}); err == nil {
		t.Fatal("损坏快照且无有效独立备份时，即使 origin 可读也必须拒绝，不能把当前 origin 字节当原快照")
	}
	if _, statErr := os.Stat(filepath.Join(newPath, filepath.FromSlash(rel))); !os.IsNotExist(statErr) {
		t.Fatalf("被拒绝的恢复不得向新位置写入无法证明来源的文件: %v", statErr)
	}
	stAfter, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer stAfter.Close()
	if _, err := stAfter.LoadRecoveryLocation(run1.ID); err == nil {
		t.Fatal("被拒绝的恢复不得持久化 RecoveryLocation")
	}
	jst, err := stAfter.ReadEvents(run1.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range jst.Records {
		if ev.Kind == "recovery.location-verified" {
			t.Fatal("未获证的位置恢复不得留下成功审计事件")
		}
	}

	// origin 后来被脏写，但独立备份仍保留原字节：显式 RecoverySource 应恢复备份原字节而不是当前 origin。
	dirtyBody := []byte("later dirty origin bytes\n")
	if err := os.WriteFile(filepath.Join(origin, filepath.FromSlash(rel)), dirtyBody, 0o600); err != nil {
		t.Fatal(err)
	}
	loc, err := recSvc.RecoverLocation(context.Background(), LocationRecoveryRequest{
		RunID: run1.ID, OriginPath: origin, RecoverySource: backup.Dir, NewPath: newPath,
		ExpectedOID: oid, ExpectedTree: tree, Confirmed: true, Files: []string{rel},
	})
	if err != nil {
		t.Fatalf("valid independent backup must recover despite dirty origin: %v", err)
	}
	gotNew, err := os.ReadFile(filepath.Join(newPath, filepath.FromSlash(rel)))
	if err != nil || !bytes.Equal(gotNew, body) {
		t.Fatalf(" recovered bytes must come from verified backup, got=%q err=%v", gotNew, err)
	}
	stillDirty, _ := os.ReadFile(filepath.Join(origin, filepath.FromSlash(rel)))
	if !bytes.Equal(stillDirty, dirtyBody) {
		t.Fatalf("recovery must not modify origin file: %q", stillDirty)
	}
	if loc.BackupManifest == "" {
		t.Fatalf("successful recovery missing verified backup manifest: %+v", loc)
	}
}

// TestRecoverLocationBackupStorageKeysCannotCollide 固化 files/ 前缀与 frozen-rules.json 源文件名不产生 map 键覆盖。
func TestRecoverLocationBackupStorageKeysCannotCollide(t *testing.T) {
	root := t.TempDir()
	origin := initGitDir(t)
	rels := []string{"notes/wip.txt", "files/notes/wip.txt", "frozen-rules.json"}
	bodies := [][]byte{[]byte("TOP-LEVEL notes content\n"), []byte("NESTED under-files content\n"), []byte("USER SOURCE FILE named frozen-rules.json\n")}
	for i, rel := range rels {
		p := filepath.Join(origin, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, bodies[i], 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, _, insts, bindings := sessionTestRules(t)
	svc, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	choice := makeSessionChoice(origin, "sess-storage-keys", sessionTestFrozenRoles(), bindings, insts)
	_, run1, err := svc.StartSession(context.Background(), choice)
	if err != nil {
		t.Fatal(err)
	}
	svc.Close()
	oid := runGitSession(t, origin, "rev-parse", "HEAD")
	tree := runGitSession(t, origin, "rev-parse", "HEAD^{tree}")
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	backup, err := st.SaveRecoveryBackup(run1.ID, origin, rels)
	if err != nil {
		t.Fatal(err)
	}
	m, err := st.LoadMeta(run1.ID)
	if err != nil {
		t.Fatal(err)
	}
	snapFile := filepath.Join(st.RunDir(run1.ID), filepath.FromSlash(m.SnapshotFile))
	if err := os.WriteFile(snapFile, []byte("{corrupt-for-storage-key-test"), 0o600); err != nil {
		t.Fatal(err)
	}
	st.Close()
	newPath := t.TempDir()
	if err := runGitCmd(t, filepath.Dir(newPath), "clone", origin, newPath); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(origin); err != nil {
		t.Fatal(err)
	}
	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()
	loc, err := recSvc.RecoverLocation(context.Background(), LocationRecoveryRequest{
		RunID: run1.ID, OriginPath: origin, RecoverySource: backup.Dir, NewPath: newPath,
		ExpectedOID: oid, ExpectedTree: tree, Confirmed: true, Files: rels,
	})
	if err != nil {
		t.Fatalf("valid backup with colliding source names must still recover: %v", err)
	}
	for i, rel := range rels {
		got, rerr := os.ReadFile(filepath.Join(newPath, filepath.FromSlash(rel)))
		if rerr != nil || !bytes.Equal(got, bodies[i]) {
			t.Fatalf("recovered %s bytes wrong: got=%q want=%q err=%v", rel, got, bodies[i], rerr)
		}
	}
	if loc.BackupManifest == "" {
		t.Fatal("successful recovery must persist verified new backup manifest")
	}
}

// TestScanRecoveryCountsCancellingStepOnce 固化 cancelling 步骤被标 interrupted 且只计一次。
func TestScanRecoveryCountsCancellingStepOnce(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-scan-cancelling"
	if err := st.CreateRun(runID, store.Meta{
		RunID: runID, State: "running", Cwd: t.TempDir(),
		StepStates: map[string]string{"step-cancelling": "cancelling"},
	}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()
	scan1, err := recSvc.ScanRecovery()
	if err != nil || scan1.InterruptedRuns != 1 {
		t.Fatalf("first scan must count cancelling step run once: %+v err=%v", scan1, err)
	}
	scan2, err := recSvc.ScanRecovery()
	if err != nil || scan2.InterruptedRuns != 0 {
		t.Fatalf("second scan must not count the same cancelling step again: %+v err=%v", scan2, err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	m, err := st2.LoadMeta(runID)
	if err != nil {
		t.Fatal(err)
	}
	if m.StepStates["step-cancelling"] != "interrupted" {
		t.Fatalf("cancelling step state must converge to interrupted: %+v", m.StepStates)
	}
	if len(m.InterruptedSteps) != 1 || m.InterruptedSteps[0] != "step-cancelling" {
		t.Fatalf("cancelling step must be recorded in InterruptedSteps: %+v", m.InterruptedSteps)
	}
}

// TestReconcileAlreadyDoneBookkeepingDoesNotSettleStep 固化已 done 的记账 intent 不得把中断步骤伪造成 done。
func TestReconcileAlreadyDoneBookkeepingDoesNotSettleStep(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-bookkeeping-done"
	if err := st.CreateRun(runID, store.Meta{
		RunID: runID, State: "running", Cwd: t.TempDir(),
		StepStates: map[string]string{"step-rework": "running"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Execute(context.Background(), runID, store.Intent{
		ActionID: "rework-round:bookkeeping", StepID: "step-rework", Kind: "round.rework.intent",
		Payload: json.RawMessage(`{"round":1}`),
	}, func(context.Context) ([]byte, error) { return []byte("intent-recorded"), nil }); err != nil {
		t.Fatal(err)
	}
	writePersistedRunForRecovery(t, st, RunState{
		ID: runID, SessionID: "sess-book", State: "running",
		Steps: map[string]*Step{
			"step-rework": {StepSpec: StepSpec{ID: "step-rework", RunID: runID}, Status: StepRunning},
		},
	})
	st.Close()
	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()
	scan, err := recSvc.ScanRecovery()
	if err != nil || scan.InterruptedRuns != 1 {
		t.Fatalf("expected interrupted run from crash: %+v err=%v", scan, err)
	}
	res, err := recSvc.Reconcile(runID, ReconcileEvidence{ActionID: "rework-round:bookkeeping"})
	if err != nil || !res.AlreadyDone || res.Reconciled {
		t.Fatalf("bookkeeping intent must be read-only already-done: %+v err=%v", res, err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	m, err := st2.LoadMeta(runID)
	if err != nil || m.NeedsHuman != true || m.State != "interrupted" ||
		m.StepStates["step-rework"] != "interrupted" || len(m.InterruptedSteps) != 1 {
		t.Fatalf("already-done bookkeeping intent must not settle interrupted step: %+v err=%v", m, err)
	}
	rawState, err := os.ReadFile(filepath.Join(st2.RunDir(runID), "engine-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stateDoc struct {
		Run RunState `json:"run"`
	}
	if err := json.Unmarshal(rawState, &stateDoc); err != nil {
		t.Fatal(err)
	}
	if stateDoc.Run.Steps["step-rework"].Status != StepInterrupted || !stateDoc.Run.NeedsHuman {
		t.Fatalf("engine-state must keep interrupted step: %+v", stateDoc.Run)
	}
}

// TestReconcileMultipleIntentsSameStepSettlesOnlyWhenAllDone 固化同步骤多 intent 时须全部终态才收敛。
func TestReconcileMultipleIntentsSameStepSettlesOnlyWhenAllDone(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-two-intents-one-step"
	if err := st.CreateRun(runID, store.Meta{
		RunID: runID, State: "running", Cwd: t.TempDir(),
		StepStates: map[string]string{"step-x": "running"},
	}); err != nil {
		t.Fatal(err)
	}
	st.SetHooks(store.Hooks{AfterEffect: func() error { return errors.New("simulated crash") }})
	for _, actionID := range []string{"act-a", "act-b"} {
		if _, _, err := st.Execute(context.Background(), runID, store.Intent{
			ActionID: actionID, StepID: "step-x", Kind: "tool.write", Payload: json.RawMessage(`{"k":1}`),
		}, func(context.Context) ([]byte, error) { return []byte("res-" + actionID), nil }); err == nil {
			t.Fatalf("expected simulated crash for %s", actionID)
		}
	}
	st.SetHooks(store.Hooks{})
	for _, actionID := range []string{"act-a", "act-b"} {
		if _, err := st.AppendEvent(runID, store.EventRecord{
			Kind: "tool.result", StepID: "step-x",
			Data: mustJSONForTest(map[string]string{"actionId": actionID, "result": "res-" + actionID}),
		}); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	writePersistedRunForRecovery(t, mustOpenStore(t, root), RunState{
		ID: runID, SessionID: "sess-two-intents", State: "running",
		Steps: map[string]*Step{
			"step-x": {StepSpec: StepSpec{ID: "step-x", RunID: runID}, Status: StepRunning},
		},
	})
	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()
	if _, err := recSvc.ScanRecovery(); err != nil {
		t.Fatal(err)
	}
	resA, err := recSvc.Reconcile(runID, ReconcileEvidence{ActionID: "act-a"})
	if err != nil || !resA.Reconciled {
		t.Fatalf("act-a should reconcile: %+v err=%v", resA, err)
	}
	stA, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	mA, err := stA.LoadMeta(runID)
	if err != nil || mA.NeedsHuman != true || mA.StepStates["step-x"] != "interrupted" {
		stA.Close()
		t.Fatalf("step must stay interrupted while act-b unresolved: %+v err=%v", mA, err)
	}
	stA.Close()
	resB, err := recSvc.Reconcile(runID, ReconcileEvidence{ActionID: "act-b"})
	if err != nil || !resB.Reconciled || resB.State != store.TxDone {
		t.Fatalf("act-b should reconcile done: %+v err=%v", resB, err)
	}
	stB, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer stB.Close()
	mB, err := stB.LoadMeta(runID)
	if err != nil || mB.NeedsHuman || mB.State != "idle" || mB.StepStates["step-x"] != "done" || len(mB.InterruptedSteps) != 0 {
		t.Fatalf("all intents settled must settle step and run: %+v err=%v", mB, err)
	}
	rawState, err := os.ReadFile(filepath.Join(stB.RunDir(runID), "engine-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stateDoc struct {
		Run RunState `json:"run"`
	}
	if err := json.Unmarshal(rawState, &stateDoc); err != nil {
		t.Fatal(err)
	}
	if stateDoc.Run.Steps["step-x"].Status != StepDone || stateDoc.Run.NeedsHuman || stateDoc.Run.State != "idle" {
		t.Fatalf("engine-state must be aligned after full settle: %+v", stateDoc.Run)
	}
}

// TestScanRecoveryAlignsStaleEngineStateAfterSettle 固化 meta 已收敛而 engine-state 同步中断时可自愈。
func TestScanRecoveryAlignsStaleEngineStateAfterSettle(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-stale-engine-state"
	if err := st.CreateRun(runID, store.Meta{
		RunID: runID, State: "running", Cwd: t.TempDir(),
		StepStates: map[string]string{"step-z": "running"},
	}); err != nil {
		t.Fatal(err)
	}
	st.SetHooks(store.Hooks{AfterEffect: func() error { return errors.New("simulated crash") }})
	if _, _, err := st.Execute(context.Background(), runID, store.Intent{
		ActionID: "act-z", StepID: "step-z", Kind: "tool.write", Payload: json.RawMessage(`{"k":1}`),
	}, func(context.Context) ([]byte, error) { return []byte("res-z"), nil }); err == nil {
		t.Fatal("expected simulated crash")
	}
	st.SetHooks(store.Hooks{})
	if _, err := st.AppendEvent(runID, store.EventRecord{
		Kind: "tool.result", StepID: "step-z",
		Data: mustJSONForTest(map[string]string{"actionId": "act-z", "result": "res-z"}),
	}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()
	if _, err := recSvc.Reconcile(runID, ReconcileEvidence{ActionID: "act-z"}); err != nil {
		t.Fatal(err)
	}
	// 模拟收敛与 engine-state 同步之间崩溃：meta 已 idle，engine-state 仍 interrupted/needs-human。
	stale := RunState{
		ID: runID, SessionID: "sess-stale", State: "interrupted", NeedsHuman: true, Reason: "crashed",
		Steps: map[string]*Step{
			"step-z": {StepSpec: StepSpec{ID: "step-z", RunID: runID}, Status: StepInterrupted, Reason: "crashed"},
		},
	}
	writePersistedRunForRecovery(t, mustOpenStore(t, root), stale)
	scan, err := recSvc.ScanRecovery()
	if err != nil || len(scan.Runs) != 0 {
		t.Fatalf("settled run must not be reported as needing recovery: %+v err=%v", scan, err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	rawState, err := os.ReadFile(filepath.Join(st2.RunDir(runID), "engine-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stateDoc struct {
		Run RunState `json:"run"`
	}
	if err := json.Unmarshal(rawState, &stateDoc); err != nil {
		t.Fatal(err)
	}
	if stateDoc.Run.State != "idle" || stateDoc.Run.NeedsHuman || stateDoc.Run.Steps["step-z"].Status != StepDone {
		t.Fatalf("scan must align stale engine-state to settled meta: %+v", stateDoc.Run)
	}
}

// TestScanRecoveryCancellingUnderNeedsHumanCountedOnce 固化 needs-human run 中 cancelling 步骤只计一次。
func TestScanRecoveryCancellingUnderNeedsHumanCountedOnce(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-needs-human-cancelling"
	if err := st.CreateRun(runID, store.Meta{
		RunID: runID, State: "needs-human", NeedsHuman: true, Cwd: t.TempDir(),
		StepStates: map[string]string{"step-x": "cancelling"},
	}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()
	scan1, err := recSvc.ScanRecovery()
	if err != nil || scan1.InterruptedRuns != 1 {
		t.Fatalf("first scan must count cancelling under needs-human once: %+v err=%v", scan1, err)
	}
	scan2, err := recSvc.ScanRecovery()
	if err != nil || scan2.InterruptedRuns != 0 {
		t.Fatalf("second scan must not recount: %+v err=%v", scan2, err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	m, err := st2.LoadMeta(runID)
	if err != nil {
		t.Fatal(err)
	}
	if m.StepStates["step-x"] != "interrupted" || len(m.InterruptedSteps) != 1 {
		t.Fatalf("cancelling step must converge to interrupted with InterruptedSteps entry: %+v", m)
	}
}

// TestReconcileRetriesSettleAfterCompleteThenSettleCrash 固化 Complete 落 done 后、Settle 提交前崩溃可经重试/扫描自愈。
func TestReconcileRetriesSettleAfterCompleteThenSettleCrash(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-complete-settle-crash"
	if err := st.CreateRun(runID, store.Meta{
		RunID: runID, State: "running", Cwd: t.TempDir(),
		StepStates: map[string]string{"step-s": "running"},
	}); err != nil {
		t.Fatal(err)
	}
	st.SetHooks(store.Hooks{AfterEffect: func() error { return errors.New("simulated crash") }})
	if _, _, err := st.Execute(context.Background(), runID, store.Intent{
		ActionID: "a1", StepID: "step-s", Kind: "tool.write", Payload: json.RawMessage(`{"k":1}`),
	}, func(context.Context) ([]byte, error) { return []byte("res-a1"), nil }); err == nil {
		t.Fatal("expected simulated crash")
	}
	st.SetHooks(store.Hooks{})
	if _, err := st.AppendEvent(runID, store.EventRecord{
		Kind: "tool.result", StepID: "step-s",
		Data: mustJSONForTest(map[string]string{"actionId": "a1", "result": "res-a1"}),
	}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	writePersistedRunForRecovery(t, mustOpenStore(t, root), RunState{
		ID: runID, SessionID: "sess-cs", State: "running",
		Steps: map[string]*Step{
			"step-s": {StepSpec: StepSpec{ID: "step-s", RunID: runID}, Status: StepRunning},
		},
	})
	scanSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanSvc.ScanRecovery(); err != nil {
		t.Fatal(err)
	}
	scanSvc.Close()
	stInj, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	stInj.SetHooks(store.Hooks{BeforeRename: func(path string) error {
		if filepath.Base(path) != "meta.json" {
			return nil
		}
		raw, rerr := os.ReadFile(filepath.Join(filepath.Dir(path), "intents.jsonl"))
		if rerr != nil {
			return nil
		}
		if bytes.Contains(raw, []byte(`"actionId":"a1"`)) && bytes.Contains(raw, []byte(`"state":"done"`)) {
			return errors.New("injected crash before settle meta commit")
		}
		return nil
	}})
	if _, err := stInj.CompleteRecoveredIntent(runID, "a1", []byte("res-a1")); err == nil {
		stInj.Close()
		t.Fatal("expected injected failure between complete and settle")
	}
	stInj.Close()
	stProbe, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	inDone, err := stProbe.LoadIntent(runID, "a1")
	if err != nil || inDone.State != store.TxDone || !inDone.Recovered {
		stProbe.Close()
		t.Fatalf("intent must be persisted done with recovery provenance: %+v err=%v", inDone, err)
	}
	mProbe, err := stProbe.LoadMeta(runID)
	if err != nil || mProbe.StepStates["step-s"] != "interrupted" || !mProbe.NeedsHuman {
		stProbe.Close()
		t.Fatalf("step must remain interrupted after the injected crash: %+v err=%v", mProbe, err)
	}
	stProbe.Close()

	// 重试路径 1：Reconcile AlreadyDone + Recovered 标记触发幂等收敛。
	recSvc2, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc2.Close()
	retry, err := recSvc2.Reconcile(runID, ReconcileEvidence{ActionID: "a1"})
	if err != nil || !retry.AlreadyDone {
		t.Fatalf("retry must report already-done without error: %+v err=%v", retry, err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := st2.LoadMeta(runID)
	if err != nil || m2.NeedsHuman || m2.State != "idle" || m2.StepStates["step-s"] != "done" {
		st2.Close()
		t.Fatalf("retry must settle step/run after crash window: %+v err=%v", m2, err)
	}
	inRef, err := st2.LoadIntent(runID, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if rec, ok := m2.ActionIDs["a1"]; !ok || rec.State != store.TxDone || rec.Seq != inRef.Seq || !rec.Recovered {
		st2.Close()
		t.Fatalf("retry must repair meta ActionIDs ledger: got=%+v want seq=%d", m2.ActionIDs["a1"], inRef.Seq)
	}
	if cmd, ok := m2.CommandIDs["a1"]; !ok || cmd.State != store.TxDone {
		st2.Close()
		t.Fatalf("retry must repair meta CommandIDs ledger: got=%+v", m2.CommandIDs["a1"])
	}
	if m2.LastTxSeq < inRef.Seq {
		st2.Close()
		t.Fatalf("retry must advance LastTxSeq to intent seq: lastTxSeq=%d want>=%d", m2.LastTxSeq, inRef.Seq)
	}
	for _, note := range m2.RecoveryNotes {
		if strings.Contains(note, "action a1 outcome unknown") {
			st2.Close()
			t.Fatalf("retry must remove stale unknown note: %v", m2.RecoveryNotes)
		}
	}
	st2.Close()

	// 重试路径 2：仅扫描也应按 Recovered 标记补收敛（重置 engine-state 与 meta 后验证）。
	st3, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	stale := RunState{
		ID: runID, SessionID: "sess-cs", State: "interrupted", NeedsHuman: true,
		Steps: map[string]*Step{
			"step-s": {StepSpec: StepSpec{ID: "step-s", RunID: runID}, Status: StepInterrupted},
		},
	}
	writePersistedRunForRecovery(t, st3, stale)
	st3.Close()
	scan, err := recSvc2.ScanRecovery()
	if err != nil || len(scan.Runs) != 0 {
		t.Fatalf("scan must not report the healed run: %+v err=%v", scan, err)
	}
	st4, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st4.Close()
	rawState, err := os.ReadFile(filepath.Join(st4.RunDir(runID), "engine-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stateDoc struct {
		Run RunState `json:"run"`
	}
	if err := json.Unmarshal(rawState, &stateDoc); err != nil {
		t.Fatal(err)
	}
	if stateDoc.Run.State != "idle" || stateDoc.Run.NeedsHuman || stateDoc.Run.Steps["step-s"].Status != StepDone {
		t.Fatalf("scan must align engine-state via recovered intent: %+v", stateDoc.Run)
	}
	m4, err := st4.LoadMeta(runID)
	if err != nil {
		t.Fatal(err)
	}
	if rec, ok := m4.ActionIDs["a1"]; !ok || rec.State != store.TxDone || rec.Seq != inRef.Seq || !rec.Recovered {
		t.Fatalf("scan-only heal must also repair ActionIDs ledger: got=%+v want seq=%d", m4.ActionIDs["a1"], inRef.Seq)
	}
	if cmd, ok := m4.CommandIDs["a1"]; !ok || cmd.State != store.TxDone {
		t.Fatalf("scan-only heal must also repair CommandIDs ledger: got=%+v", m4.CommandIDs["a1"])
	}
	if m4.LastTxSeq < inRef.Seq {
		t.Fatalf("scan-only heal must advance LastTxSeq: %d want>=%d", m4.LastTxSeq, inRef.Seq)
	}
	for _, note := range m4.RecoveryNotes {
		if strings.Contains(note, "action a1 outcome unknown") {
			t.Fatalf("scan-only heal must remove stale unknown note: %v", m4.RecoveryNotes)
		}
	}
}

// TestScanOnlyHealReportsConsistentCounts 固化仅扫描自愈时 InterruptedRuns 与 Runs 列表一致。
func TestScanOnlyHealReportsConsistentCounts(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-scan-only-heal-count"
	if err := st.CreateRun(runID, store.Meta{
		RunID: runID, State: "running", Cwd: t.TempDir(),
		StepStates: map[string]string{"step-c": "running"},
	}); err != nil {
		t.Fatal(err)
	}
	st.SetHooks(store.Hooks{AfterEffect: func() error { return errors.New("simulated crash") }})
	if _, _, err := st.Execute(context.Background(), runID, store.Intent{
		ActionID: "act-c", StepID: "step-c", Kind: "tool.write", Payload: json.RawMessage(`{"k":1}`),
	}, func(context.Context) ([]byte, error) { return []byte("res-c"), nil }); err == nil {
		t.Fatal("expected simulated crash")
	}
	st.SetHooks(store.Hooks{})
	if _, err := st.AppendEvent(runID, store.EventRecord{
		Kind: "tool.result", StepID: "step-c",
		Data: mustJSONForTest(map[string]string{"actionId": "act-c", "result": "res-c"}),
	}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	// 复现 M10 场景：Complete 落 done 后、meta 收敛前失败（无任何先前 Scan），随后仅扫描一次。
	stInj, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	stInj.SetHooks(store.Hooks{BeforeRename: func(path string) error {
		if filepath.Base(path) != "meta.json" {
			return nil
		}
		raw, rerr := os.ReadFile(filepath.Join(filepath.Dir(path), "intents.jsonl"))
		if rerr != nil {
			return nil
		}
		if bytes.Contains(raw, []byte(`"actionId":"act-c"`)) && bytes.Contains(raw, []byte(`"state":"done"`)) {
			return errors.New("injected crash before settle meta commit")
		}
		return nil
	}})
	if _, err := stInj.CompleteRecoveredIntent(runID, "act-c", []byte("res-c")); err == nil {
		stInj.Close()
		t.Fatal("expected injected failure between complete and settle")
	}
	stInj.Close()
	writePersistedRunForRecovery(t, mustOpenStore(t, root), RunState{
		ID: runID, SessionID: "sess-scan-only", State: "running",
		Steps: map[string]*Step{
			"step-c": {StepSpec: StepSpec{ID: "step-c", RunID: runID}, Status: StepRunning},
		},
	})
	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()
	scan, err := recSvc.ScanRecovery()
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Runs) != 0 || scan.InterruptedRuns != 0 {
		t.Fatalf("scan-only heal must keep counts consistent with Runs list: %+v", scan)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	m, err := st2.LoadMeta(runID)
	if err != nil || m.State != "idle" || m.NeedsHuman || m.StepStates["step-c"] != "done" {
		t.Fatalf("scan-only heal must settle run from recovered intent: %+v err=%v", m, err)
	}
}

// TestRepairHealsStaleTxSnapshotAfterCrash 固化 tx.json 快照写入失败后经重试/直接修复恢复一致。
func TestRepairHealsStaleTxSnapshotAfterCrash(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-tx-snapshot-crash"
	if err := st.CreateRun(runID, store.Meta{
		RunID: runID, State: "running", Cwd: t.TempDir(),
		StepStates: map[string]string{"step-t": "running"},
	}); err != nil {
		t.Fatal(err)
	}
	st.SetHooks(store.Hooks{AfterEffect: func() error { return errors.New("simulated crash") }})
	if _, _, err := st.Execute(context.Background(), runID, store.Intent{
		ActionID: "a-tx", StepID: "step-t", Kind: "tool.write", Payload: json.RawMessage(`{"k":1}`),
	}, func(context.Context) ([]byte, error) { return []byte("res-tx"), nil }); err == nil {
		t.Fatal("expected simulated crash")
	}
	st.SetHooks(store.Hooks{})
	if _, err := st.AppendEvent(runID, store.EventRecord{
		Kind: "tool.result", StepID: "step-t",
		Data: mustJSONForTest(map[string]string{"actionId": "a-tx", "result": "res-tx"}),
	}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	writePersistedRunForRecovery(t, mustOpenStore(t, root), RunState{
		ID: runID, SessionID: "sess-tx", State: "running",
		Steps: map[string]*Step{
			"step-t": {StepSpec: StepSpec{ID: "step-t", RunID: runID}, Status: StepRunning},
		},
	})
	stInj, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	stInj.SetHooks(store.Hooks{BeforeRename: func(path string) error {
		if filepath.Base(path) != "tx.json" {
			return nil
		}
		raw, rerr := os.ReadFile(filepath.Join(filepath.Dir(path), "intents.jsonl"))
		if rerr != nil {
			return nil
		}
		if bytes.Contains(raw, []byte(`"actionId":"a-tx"`)) && bytes.Contains(raw, []byte(`"state":"done"`)) {
			return errors.New("injected crash before tx.json snapshot")
		}
		return nil
	}})
	if _, err := stInj.CompleteRecoveredIntent(runID, "a-tx", []byte("res-tx")); err == nil {
		stInj.Close()
		t.Fatal("expected injected tx.json write failure")
	}
	stInj.Close()
	stProbe, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	inDone, err := stProbe.LoadIntent(runID, "a-tx")
	if err != nil || inDone.State != store.TxDone || !inDone.Recovered {
		stProbe.Close()
		t.Fatalf("intent must be done with provenance: %+v err=%v", inDone, err)
	}
	stProbe.Close()

	recSvc, err := NewRecoveryService(root, RecoveryCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer recSvc.Close()
	if _, err := recSvc.Reconcile(runID, ReconcileEvidence{ActionID: "a-tx"}); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	txRaw, err := os.ReadFile(filepath.Join(st2.RunDir(runID), "tx.json"))
	if err != nil {
		t.Fatal(err)
	}
	var txSnap store.Intent
	if err := json.Unmarshal(txRaw, &txSnap); err != nil {
		t.Fatal(err)
	}
	if txSnap.State != store.TxDone || txSnap.Seq != inDone.Seq || !txSnap.Recovered || !bytes.Equal(txSnap.Result, []byte("res-tx")) {
		st2.Close()
		t.Fatalf("retry must rebuild stale tx.json snapshot: %+v", txSnap)
	}
	// 直接调用 Repair 的幂等分支：再修一次不改变任何账本/快照字节。
	metaBefore, err := st2.LoadMeta(runID)
	if err != nil {
		t.Fatal(err)
	}
	txBefore := append([]byte(nil), txRaw...)
	if err := st2.RepairRecoveredMetaLedger(runID); err != nil {
		t.Fatal(err)
	}
	metaAfter, err := st2.LoadMeta(runID)
	if err != nil {
		t.Fatal(err)
	}
	txRawAfter, err := os.ReadFile(filepath.Join(st2.RunDir(runID), "tx.json"))
	if err != nil {
		t.Fatal(err)
	}
	st2.Close()
	if metaAfter.LastTxSeq != metaBefore.LastTxSeq || len(metaAfter.RecoveryNotes) != len(metaBefore.RecoveryNotes) {
		t.Fatalf("repair must be idempotent on consistent meta: before=%+v after=%+v", metaBefore, metaAfter)
	}
	if !bytes.Equal(txBefore, txRawAfter) {
		t.Fatal("repair must not rewrite a consistent tx.json")
	}
}

// TestCompleteRecoveredIntentRepeatIsPurelyIdempotent 固化重复 Complete 不再触发 settle 副作用路径。
func TestCompleteRecoveredIntentRepeatIsPurelyIdempotent(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-complete-repeat"
	if err := st.CreateRun(runID, store.Meta{
		RunID: runID, State: "running", Cwd: t.TempDir(),
		StepStates: map[string]string{"step-r": "interrupted"},
	}); err != nil {
		t.Fatal(err)
	}
	st.SetHooks(store.Hooks{AfterEffect: func() error { return errors.New("simulated crash") }})
	if _, _, err := st.Execute(context.Background(), runID, store.Intent{
		ActionID: "act-r", StepID: "step-r", Kind: "tool.write", Payload: json.RawMessage(`{"k":1}`),
	}, func(context.Context) ([]byte, error) { return []byte("res"), nil }); err == nil {
		t.Fatal("expected simulated crash")
	}
	st.SetHooks(store.Hooks{})
	st.Close()
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	first, err := st2.CompleteRecoveredIntent(runID, "act-r", []byte("res"))
	if err != nil || first.State != store.TxDone {
		st2.Close()
		t.Fatalf("first complete should record done: %+v err=%v", first, err)
	}
	before, err := st2.LoadMeta(runID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := st2.CompleteRecoveredIntent(runID, "act-r", []byte("res"))
	if err != nil || second.State != store.TxDone || !bytes.Equal(second.Result, []byte("res")) {
		st2.Close()
		t.Fatalf("repeat complete must be idempotent: %+v err=%v", second, err)
	}
	after, err := st2.LoadMeta(runID)
	st2.Close()
	if err != nil {
		t.Fatal(err)
	}
	if before.StepStates["step-r"] != after.StepStates["step-r"] || before.NeedsHuman != after.NeedsHuman {
		t.Fatalf("repeat complete must not mutate settle state: before=%+v after=%+v", before.StepStates, after.StepStates)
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
		// session-expired 且其余一致，但请求省略权威入口/版本或缺少 StepID：不得绕过冻结值
		{RunID: run1.ID, StepID: "st-ver", ErrKind: agent.ErrSessionExpired, Cwd: workDir, FrozenRulesDigest: sess.RulesDigest, Entry: "", EntryVersion: "0.3.0"},
		{RunID: run1.ID, StepID: "st-ver", ErrKind: agent.ErrSessionExpired, Cwd: workDir, FrozenRulesDigest: sess.RulesDigest, Entry: "dsh", EntryVersion: ""},
		{RunID: run1.ID, StepID: "st-ver", ErrKind: agent.ErrSessionExpired, Cwd: workDir, FrozenRulesDigest: sess.RulesDigest, Entry: "", EntryVersion: ""},
		{RunID: run1.ID, ErrKind: agent.ErrSessionExpired, Cwd: workDir, FrozenRulesDigest: sess.RulesDigest, Entry: "dsh", EntryVersion: "0.3.0"},
	}
	// 权威步骤记录在 engine-state.json（legacy step-entries.json 不再作为入口版本依据）。
	writeStepEntryMeta(t, root, run1.ID, "st-ver", "dsh", "0.3.0")
	for _, bc := range badCases {
		prop, err := recSvc.EvaluateColdStart(bc)
		if err == nil && prop.ColdStarted {
			t.Fatalf("cold start must be refused for non-matching case: %+v", bc)
		}
	}

	// 明确 session-expired 且规则/cwd/入口版本完全一致：允许 ColdStarted 且不含旧 session 上下文
	writeStepEntryMeta(t, root, run1.ID, "st-ok", "dsh", "0.3.0")
	handoffDir := filepath.Join(root, "runs", run1.ID, "handoff")
	if err := os.MkdirAll(handoffDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(handoffDir, "spec.md"), []byte("# authoritative handoff\n"), 0o600); err != nil {
		t.Fatal(err)
	}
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
	if okProp.PriorSessionID != "auth-backend-st-ok" {
		t.Fatalf("cold start proposal must use authoritative prior session from step record: %+v", okProp)
	}
	if okProp.HandoffDir != handoffDir || string(okProp.HandoffInput["spec.md"]) != "# authoritative handoff\n" {
		t.Fatalf("cold start proposal must carry authoritative handoff: %+v", okProp)
	}
}

func writeStepEntryMeta(t *testing.T, root, runID, stepID, entry, version string) {
	t.Helper()
	p := filepath.Join(root, "runs", runID, "engine-state.json")
	doc := struct {
		Run *RunState `json:"run"`
	}{}
	if b, err := os.ReadFile(p); err == nil {
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatal(err)
		}
	}
	if doc.Run == nil {
		run := RunState{ID: runID, Steps: map[string]*Step{}}
		if b, err := os.ReadFile(filepath.Join(root, "work-sessions", "runs", runID+".json")); err == nil {
			if err := json.Unmarshal(b, &run); err != nil {
				t.Fatal(err)
			}
		}
		if run.Steps == nil {
			run.Steps = map[string]*Step{}
		}
		doc.Run = &run
	}
	if doc.Run.Steps == nil {
		doc.Run.Steps = map[string]*Step{}
	}
	doc.Run.Steps[stepID] = &Step{
		StepSpec: StepSpec{
			ID: stepID, RunID: runID, MemberID: "coder.c1", Entry: entry, EntryVersion: version,
			BackendSessionID: "auth-backend-" + stepID, Prompt: "authoritative prompt for " + stepID,
		},
		Status: StepRunning,
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append(b, '\n'), 0o600); err != nil {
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
	hasCancelledResume := false
	for _, o := range cancelOpts {
		if o.AutoRestart {
			t.Fatalf("cancelled step option must never auto restart: %+v", o)
		}
		if o.Kind == "resume" {
			hasCancelledResume = true
		}
	}
	if !hasCancelledResume {
		t.Fatalf("Caps.Resume=true 时已取消步骤也应提供需要显式选择的 resume 提议: %+v", cancelOpts)
	}
	cancelledResume, err := recSvc.ChooseStepRecovery(run1.ID, "step-cancelled", "resume", agent.Caps{Resume: true})
	if err != nil || !cancelledResume.Accepted || cancelledResume.Step.BackendSessionID != "backend-cancel-1" {
		t.Fatalf("已取消步骤在用户显式选择且 Caps.Resume=true 时应可准备原会话 resume: %+v err=%v", cancelledResume, err)
	}
	if _, err := recSvc.ChooseStepRecovery(run1.ID, "step-cancelled", "resume", agent.Caps{Resume: false}); err == nil {
		t.Fatal("Caps.Resume=false 时不得为已取消步骤恢复原会话")
	}
	for _, o := range cancelOpts {
		if _, err := recSvc.ChooseStepRecovery(run1.ID, "step-cancelled", o.ID, agent.Caps{Resume: true}); err != nil {
			t.Fatalf("StepResumeOption.ID=%s 必须可直接传回 ChooseStepRecovery: %v", o.ID, err)
		}
	}
	for _, o := range optsNoResume {
		if _, err := recSvc.ChooseStepRecovery(run1.ID, "step-int", o.ID, agent.Caps{Resume: false}); err != nil {
			t.Fatalf("Caps.Resume=false 的 StepResumeOption.ID=%s 必须可直接传回 ChooseStepRecovery: %v", o.ID, err)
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
