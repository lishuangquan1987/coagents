package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
)

func TestSnapshotLossNotRepairedFromCurrent(t *testing.T) {
	root := t.TempDir()
	srcDir := t.TempDir()
	curTemplate := filepath.Join(srcDir, "role-template.toml")
	if err := os.WriteFile(curTemplate, []byte("version=1 prompt='原始当前模板中文'"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	snap, rules := sampleSnapshot(t, "sess-loss", "快照原文规则")
	snap.SourceRefs = []string{curTemplate}
	if err := s.Freeze("r-loss", snap); err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	mInit, err := s.LoadMeta("r-loss")
	if err != nil || mInit.SnapshotFile == "" {
		t.Fatalf("LoadMeta: %+v err=%v", mInit, err)
	}
	snapFile := filepath.Join(s.RunDir("r-loss"), filepath.FromSlash(mInit.SnapshotFile))
	savedBytes, err := os.ReadFile(snapFile)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	// 冻结后当前模板/源码全部改变：先证明正常快照读的是原文而不是当前模板。
	if err := os.WriteFile(curTemplate, []byte("version=999 prompt='后来被改写的当前模板'"), 0o644); err != nil {
		t.Fatal(err)
	}
	s1, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := s1.LoadSessionSnapshot("r-loss")
	if err != nil || !bytes.Equal(loaded.FrozenRulesJSON, rules) {
		t.Fatalf("baseline snapshot load failed or used current template: %v", err)
	}
	_ = s1.Close()

	// A. 快照文件丢失：即使 meta.json 里仍留有 RulesDigest 甚至内嵌规则，也拒绝用当前内容或重算补齐重建。
	if err := os.Remove(snapFile); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s2.LoadSessionSnapshot("r-loss"); err == nil {
		t.Fatalf("missing snapshot file was silently repaired: %+v", got)
	}
	if _, statErr := os.Stat(snapFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("LoadSessionSnapshot must not recreate missing snapshot file on disk: %v", statErr)
	}
	meta, err := s2.LoadMeta("r-loss")
	if err != nil || meta.RulesDigest != shaHex(rules) {
		t.Fatalf("original digest metadata should remain intact: %+v err=%v", meta, err)
	}
	_ = s2.Close()

	// B. 快照被截断/损坏一半：同样拒绝恢复。
	if err := os.WriteFile(snapFile, savedBytes[:len(savedBytes)/3], 0o600); err != nil {
		t.Fatal(err)
	}
	s3, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s3.LoadSessionSnapshot("r-loss"); err == nil {
		t.Fatal("corrupted snapshot file was silently repaired")
	}
	// 确认磁盘上的损坏文件未被重写为当前模板内容。
	diskNow, _ := os.ReadFile(snapFile)
	if bytes.Contains(diskNow, []byte("后来被改写的当前模板")) {
		t.Fatal("store wrote current template into snapshot audit file")
	}
	_ = s3.Close()
}

func TestRecoveryBackupRoundTripsUncommittedContent(t *testing.T) {
	root := t.TempDir()
	srcDir := t.TempDir()
	relFiles := []string{filepath.Join("cmd", "main.go"), filepath.Join("data", "blob.bin")}
	bodies := [][]byte{
		[]byte("package main\n// 用户未提交的重要改动：\nfmt.Println(\"你好，未提交世界\")\n"),
		{0x00, 0xff, 0xfe, 0x0a, 0x0d, 'x', 0x80, 0x7f},
	}
	for i, rel := range relFiles {
		p := filepath.Join(srcDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, bodies[i], 0o640); err != nil {
			t.Fatal(err)
		}
	}

	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	snap, rules := sampleSnapshot(t, "sess-rec", "恢复备份原规则")
	if err := s.Freeze("r-backup", snap); err != nil {
		t.Fatal(err)
	}
	ts := Tombstone{ID: "tb-rec", DomainKind: "repo", Identity: "origin-repo", Resource: "cmd/main.go", Reason: "pending write outcome", OwnerRunID: "r-backup"}
	if err := s.AddTombstone("r-backup", ts); err != nil {
		t.Fatal(err)
	}

	backup, err := s.SaveRecoveryBackup("r-backup", srcDir, relFiles)
	if err != nil {
		t.Fatalf("SaveRecoveryBackup: %v", err)
	}
	if backup.ManifestPath == "" || backup.Manifest.ManifestDigest == "" || len(backup.Manifest.Files) != len(relFiles) {
		t.Fatalf("incomplete backup manifest: %+v", backup.Manifest)
	}
	// 保存后原目录文件被改、被删。
	if err := os.WriteFile(filepath.Join(srcDir, relFiles[0]), []byte("corrupted after backup"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(srcDir, relFiles[1])); err != nil {
		t.Fatal(err)
	}

	back, files, err := ReadRecoveryBackup(backup.Dir)
	if err != nil {
		t.Fatalf("ReadRecoveryBackup: %v", err)
	}
	if back.Manifest.ManifestDigest != backup.Manifest.ManifestDigest {
		t.Fatalf("manifest digest changed on read: %s vs %s", back.Manifest.ManifestDigest, backup.Manifest.ManifestDigest)
	}
	gotRules, ok := files[back.Manifest.RulesFile]
	if !ok || !bytes.Equal(gotRules, rules) {
		t.Fatalf("backup did not round-trip frozen rules raw bytes: ok=%v len=%d", ok, len(gotRules))
	}
	wantByRel := map[string][]byte{}
	for i, rel := range relFiles {
		wantByRel[filepath.ToSlash(rel)] = bodies[i]
	}
	for _, fe := range back.Manifest.Files {
		rel := strings.TrimPrefix(fe.Path, "files/")
		body, ok := wantByRel[rel]
		if !ok {
			t.Fatalf("unexpected backup manifest file %s", fe.Path)
		}
		key := filepath.ToSlash(fe.Path)
		b, ok := files[key]
		if !ok || !bytes.Equal(b, body) {
			t.Fatalf("backup file %s did not round-trip exact bytes under canonical manifest key: got=%q ok=%v wantLen=%d", fe.Path, b, ok, len(body))
		}
	}

	// 用户显式指定新位置：核验 Git/文件身份后持久化 RecoveryLocation，不改 FrozenRulesJSON。
	newPath := t.TempDir()
	for i, rel := range relFiles {
		p := filepath.Join(newPath, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		_ = os.WriteFile(p, bodies[i], 0o640)
	}
	// 快照中记录的未提交恢复输入文件也必须在新位置完整存在。
	for _, sf := range snap.SessionFiles {
		p := filepath.Join(newPath, filepath.FromSlash(sf.Path))
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		_ = os.WriteFile(p, sf.Body, 0o600)
	}
	if err := os.MkdirAll(filepath.Join(newPath, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	verifyCalled := 0
	verifyGit := func(dir, oid, tree string) error {
		verifyCalled++
		if filepath.Clean(dir) != filepath.Clean(newPath) || oid != "expected-oid-123" {
			return errors.New("wrong git identity")
		}
		return nil
	}
	// 先测验证失败时不产生成功位置记录。
	if _, err := s.ApplyRecoveryLocation("r-backup", srcDir, newPath, "wrong-oid", "", verifyGit); err == nil {
		t.Fatal("expected failure when git verifier rejects identity")
	}
	if verifyCalled == 0 {
		t.Fatal("expected git verifier callback to be invoked")
	}
	loc, err := s.ApplyRecoveryLocation("r-backup", srcDir, newPath, "expected-oid-123", "", verifyGit)
	if err != nil {
		t.Fatalf("ApplyRecoveryLocation: %v", err)
	}
	if loc.NewPath != newPath || loc.OriginPath != srcDir || loc.OID != "expected-oid-123" || loc.Digest == "" || loc.BackupManifest == "" {
		t.Fatalf("unexpected RecoveryLocation: %+v", loc)
	}
	// 不存在的新路径拒绝。
	if _, err := s.ApplyRecoveryLocation("r-backup", srcDir, filepath.Join(root, "does-not-exist"), "", "", nil); err == nil {
		t.Fatal("non-existent new path must be rejected")
	}
	_ = s.Close()

	s2, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	persisted, err := s2.LoadRecoveryLocation("r-backup")
	if err != nil || persisted.Digest != loc.Digest || persisted.NewPath != newPath {
		t.Fatalf("RecoveryLocation not persisted across reopen: %+v err=%v", persisted, err)
	}
	afterSnap, err := s2.LoadSessionSnapshot("r-backup")
	if err != nil || !bytes.Equal(afterSnap.FrozenRulesJSON, rules) {
		t.Fatalf("FrozenRulesJSON changed by location recovery: err=%v", err)
	}
	tombs, err := s2.OpenTombstones("r-backup")
	if err != nil {
		t.Fatal(err)
	}
	alive := false
	for _, x := range tombs {
		if x.ID == ts.ID && !x.Released {
			alive = true
		}
	}
	if !alive {
		t.Fatal("write-domain tombstone was released by recovery location change")
	}
}

func TestRecoveryLocationRejectsDirtyMissingOrUnpreservedFiles(t *testing.T) {
	s, root := openTestStore(t)
	runID := "r-rec-c4"
	snap, _ := sampleSnapshot(t, "sess-c4", "c4")
	snap.SessionFiles = []FileSnapshot{
		{Path: "a.txt", SHA256: shaHex([]byte("alpha-body")), Body: []byte("alpha-body")},
		{Path: "sub/b.txt", SHA256: shaHex([]byte("beta-body")), Body: []byte("beta-body")},
	}
	if err := s.Freeze(runID, snap); err != nil {
		t.Fatal(err)
	}
	missingOrigin := filepath.Join(root, "origin-gone")

	// 1) 原位置已消失，但快照含完整 SessionFiles：新位置缺 sub/b.txt 必须拒绝，且不持久化 RecoveryLocation。
	incompleteNew := t.TempDir()
	if err := os.WriteFile(filepath.Join(incompleteNew, "a.txt"), []byte("alpha-body"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyRecoveryLocation(runID, missingOrigin, incompleteNew, "", "", nil); err == nil {
		t.Fatal("must reject new location missing snapshot SessionFile sub/b.txt")
	}
	if _, err := s.LoadRecoveryLocation(runID); err == nil {
		t.Fatal("rejected migration must not persist RecoveryLocation")
	}

	// 2) 新位置含脏文件（内容被改成别的、或同名其它目录冒充）必须拒绝。
	dirtyNew := t.TempDir()
	_ = os.WriteFile(filepath.Join(dirtyNew, "a.txt"), []byte("alpha-body"), 0o600)
	_ = os.MkdirAll(filepath.Join(dirtyNew, "sub"), 0o700)
	_ = os.WriteFile(filepath.Join(dirtyNew, "sub", "b.txt"), []byte("dirty-different-bytes"), 0o600)
	if _, err := s.ApplyRecoveryLocation(runID, missingOrigin, dirtyNew, "", "", nil); err == nil {
		t.Fatal("must reject new location with dirty bytes for snapshot file")
	}
	if _, err := s.LoadRecoveryLocation(runID); err == nil {
		t.Fatal("dirty rejection must not persist RecoveryLocation")
	}

	// 3) 请求显式列出无法从原位置或快照保全的文件（原目录不可读且快照无记录）必须拒绝。
	if _, err := s.ApplyRecoveryLocationRequest(runID, RecoveryLocationRequest{
		OriginPath: missingOrigin,
		NewPath:    incompleteNew,
		Files:      []string{"a.txt", "never-backed-up.dat"},
	}, nil); err == nil {
		t.Fatal("must reject when an explicitly listed file cannot be preserved in backup")
	}
	if _, err := s.LoadRecoveryLocation(runID); err == nil {
		t.Fatal("unpreserved-files rejection must not persist RecoveryLocation")
	}

	// 4) 假迁移：新位置与原 cwd 相同目录必须拒绝（即使文件都在）。
	if _, err := s.ApplyRecoveryLocation(runID, incompleteNew, incompleteNew, "", "", nil); err == nil {
		t.Fatal("must reject migration to identical directory as originPath")
	}

	// 5) expectedOID 非空但非 Git 目录（即使传了假 .git 文件夹也不能只靠目录存在通过）。
	fakeGit := filepath.Join(incompleteNew, ".git")
	_ = os.MkdirAll(fakeGit, 0o700)
	_ = os.MkdirAll(filepath.Join(incompleteNew, "sub"), 0o700)
	_ = os.WriteFile(filepath.Join(incompleteNew, "sub", "b.txt"), []byte("beta-body"), 0o600)
	if _, err := s.ApplyRecoveryLocation(runID, missingOrigin, incompleteNew, "deadbeefoid", "", nil); err == nil {
		t.Fatal("expectedOID must be verified by verifyGit or real git rev-parse, not just .git directory presence")
	}
	if _, err := s.LoadRecoveryLocation(runID); err == nil {
		t.Fatal("git mismatch must not persist RecoveryLocation")
	}

	// 6) 完整新位置 + 正确的备份 manifest SHA 核验后通过。
	if _, err := s.ApplyRecoveryLocation(runID, missingOrigin, incompleteNew, "", "", nil); err != nil {
		t.Fatalf("complete new location with exact snapshot files should succeed: %v", err)
	}
	loc, err := s.LoadRecoveryLocation(runID)
	if err != nil || loc.NewPath != incompleteNew {
		t.Fatalf("valid RecoveryLocation not persisted: %+v err=%v", loc, err)
	}
}

func TestScanUnfinishedLeavesCommittedUnfrozenRunNotNeededHumanWhenFreezeIntentUnknown(t *testing.T) {
	// 对照 I2 下半句：若 run 未冻结而 freeze intent 卡在 started，ScanUnfinished 标 effect_unknown + NeedsHuman。
	s, root := openTestStore(t)
	runID := "r-uncommitted"
	if err := s.CreateRun(runID, Meta{RunID: runID, State: "created"}); err != nil {
		t.Fatal(err)
	}
	// 通过内部路径制造一个 started intent（不走 FreezeWithFirstInput，因为它在 meta 前就会写）。
	s.opMu.Lock()
	err := s.recordIntentState(runID, &Intent{ActionID: "external-stuck", CommandDigest: "d", Payload: json.RawMessage(`{"x":1}`)}, TxStarted)
	s.opMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s2, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if _, err := s2.ScanUnfinished(); err != nil {
		t.Fatal(err)
	}
	in, err := s2.LoadIntent(runID, "external-stuck")
	if err != nil || in.State != TxEffectUnknown {
		t.Fatalf("stuck non-freeze intent must be marked effect_unknown: %+v err=%v", in, err)
	}
	m, err := s2.LoadMeta(runID)
	if err != nil || !m.NeedsHuman {
		t.Fatalf("meta.NeedsHuman must be true for stuck non-freeze intent: %+v err=%v", m, err)
	}
}

func TestScanUnfinishedPreservesOtherPendingIntentAndInterruptedState(t *testing.T) {
	t.Run("other pending intent keeps NeedsHuman", func(t *testing.T) {
		root := t.TempDir()
		s, err := Open(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CreateRun("r-mix", Meta{State: "running"}); err != nil {
			t.Fatal(err)
		}
		snap, _ := sampleSnapshot(t, "sess-mix", "v1")
		if err := s.FreezeWithFirstInput("r-mix", snap, []byte("first prompt"), "st1", agent.SessionBinding{Member: "coder.c1", AgentID: "dsh", ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "i1"}}); err != nil {
			t.Fatal(err)
		}
		// 注入另一个外部副作用 intent 并使其停留在 started。
		_, _, err = s.Execute(context.Background(), "r-mix", Intent{ActionID: "other-ext", Kind: "write"}, func(ctx context.Context) ([]byte, error) {
			// 在 fn 执行期间以第二句柄 Open 模拟启动扫描，或直接用 hooks 注入执行中断。
			return nil, errors.New("boom")
		})
		_ = err
		// 用直接写 intent 记录方式构造 started 状态并清除 freeze 的 TxDone 以模拟 meta 已提交但收尾未完成。
		in := Intent{ActionID: "other-ext", Kind: "write", State: TxStarted}
		if err := s.recordIntentState("r-mix", &in, TxStarted); err != nil {
			t.Fatal(err)
		}
		// 移除 session.frozen 事件不必要；直接测试 NeedsHuman 不被 freezeCommitted 分支清掉。
		s.Close()
		s2, err := Open(root)
		if err != nil {
			t.Fatal(err)
		}
		defer s2.Close()
		out, err := s2.ScanUnfinished()
		if err != nil {
			t.Fatal(err)
		}
		meta, err := s2.LoadMeta("r-mix")
		if err != nil {
			t.Fatal(err)
		}
		if !meta.NeedsHuman {
			t.Fatalf("other pending intent lost NeedsHuman: meta=%+v out=%+v", meta, out)
		}
	})

	t.Run("running run keeps interrupted after backfilling frozen event", func(t *testing.T) {
		root := t.TempDir()
		s, err := Open(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CreateRun("r-run", Meta{State: "running", StepStates: map[string]string{"st1": "running"}}); err != nil {
			t.Fatal(err)
		}
		snap, _ := sampleSnapshot(t, "sess-run", "v1")
		if err := s.FreezeWithFirstInput("r-run", snap, []byte("prompt"), "st1", agent.SessionBinding{Member: "coder.c1", ModelChoice: agent.ModelChoice{Mode: "follow"}}); err != nil {
			t.Fatal(err)
		}
		// 强制把 meta 设为 running 且删掉 frozen 审计事件模拟边界崩溃。
		m, _ := s.LoadMeta("r-run")
		m.State = "running"
		m.NeedsHuman = false
		if err := s.saveMeta(m); err != nil {
			t.Fatal(err)
		}
		// 重建一个没有 session.frozen 的干净 journal（保留合法 CRC）。
		if err := os.Remove(s.eventsPath("r-run")); err != nil {
			t.Fatal(err)
		}
		s.invalidateProj("r-run")
		s.Close()

		s2, err := Open(root)
		if err != nil {
			t.Fatal(err)
		}
		defer s2.Close()
		out, err := s2.ScanUnfinished()
		if err != nil {
			t.Fatal(err)
		}
		m2, err := s2.LoadMeta("r-run")
		if err != nil {
			t.Fatal(err)
		}
		if m2.State != "interrupted" || !m2.NeedsHuman || m2.StepStates["st1"] != "interrupted" || len(out) == 0 {
			t.Fatalf("running run was not marked interrupted after backfill: meta=%+v out=%+v", m2, out)
		}
	})
}
