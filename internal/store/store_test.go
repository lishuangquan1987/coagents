package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
)

func openTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatalf("Open(%q): %v", root, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, root
}

func shaHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func sampleSnapshot(t *testing.T, id, marker string) (SessionSnapshot, []byte) {
	t.Helper()
	rules := []byte(`{"id":"` + id + `","roles":[{"roleId":"analyst","prompt":"你是主对话分析员。` + marker + `\n保留完整中文与换行。","sandbox":"read-only","approval":"never"}],"merge":"work=auto,main=manual","driver":"dsh","entryVersion":"0.9.1"}`)
	return SessionSnapshot{
		ID:                 id,
		Dir:                "/workspace/proj",
		DefaultRole:        "analyst",
		Group:              GroupSpec{Name: "grp-" + marker, DefaultRole: "analyst", Members: []MemberSpec{{ID: "analyst.main", RoleID: "analyst", AgentID: "dsh", Model: agent.ModelChoice{Mode: "follow", InstanceID: "inst-1"}, PromptDigest: shaHex([]byte("你是主对话分析员。"))}}},
		FrozenRulesJSON:    rules,
		RulesDigest:        shaHex(rules),
		SourceRefs:         []string{"/templates/analyst.toml"},
		SessionFiles:       []FileSnapshot{{Path: "internal/draft.go", SourcePath: "/workspace/proj/internal/draft.go", SHA256: shaHex([]byte("package draft\n// 未提交修改 " + marker + "\n")), Body: []byte("package draft\n// 未提交修改 " + marker + "\n")}},
		RoleTemplateSource: "builtin/analyst.toml",
		CompiledRulesJSON:  append([]byte(nil), rules...),
		Dependencies:       []string{"dsh>=0.9"},
		DefaultModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "inst-1"},
		MergeConfig:        "work=auto,main=manual",
	}, rules
}

func TestDataRootRules(t *testing.T) {
	if got := DataRootFor("windows", map[string]string{"APPDATA": `C:\Users\u\AppData\Roaming`}, `C:\Users\u`); got != filepath.Join(`C:\Users\u\AppData\Roaming`, "Coagents") {
		t.Fatalf("windows DataRoot = %q", got)
	}
	if got := DataRootFor("darwin", nil, "/Users/u"); got != filepath.Join("/Users/u", "Library", "Application Support", "Coagents") {
		t.Fatalf("darwin DataRoot = %q", got)
	}
	if got := DataRootFor("linux", map[string]string{"XDG_CONFIG_HOME": "/tmp/xdg"}, "/home/u"); got != filepath.Join("/home/u", ".config", "coagents") {
		t.Fatalf("linux DataRoot = %q", got)
	}
	home, _ := os.UserHomeDir()
	if GlobalRoot() != filepath.Join(home, ".coagents") {
		t.Fatalf("GlobalRoot = %q", GlobalRoot())
	}
}

func TestWriteIntentBeforeCall(t *testing.T) {
	s, root := openTestStore(t)
	runID := "run-tx-intent"
	if err := s.CreateRun(runID, Meta{RunID: runID, State: "running"}); err != nil {
		t.Fatal(err)
	}
	var order []string
	s.SetHooks(Hooks{
		AfterWriteIntent: func() error { order = append(order, "intent-fsynced"); return nil },
	})
	payload := json.RawMessage(`{"path":"a.txt","body":"hello"}`)
	calls := 0
	fn := func(ctx context.Context) ([]byte, error) {
		calls++
		order = append(order, "fn-called")
		// 执行外部副作用前，另开实例从磁盘读必须已经能看到 intent 且已 started。
		s2, err := Open(root)
		if err != nil {
			return nil, err
		}
		defer s2.Close()
		seen, err := s2.LoadIntent(runID, "act-1")
		if err != nil {
			return nil, fmt.Errorf("intent not durable on disk before fn: %w", err)
		}
		if seen.State != TxStarted {
			return nil, fmt.Errorf("intent state before fn = %q, want started", seen.State)
		}
		return []byte("result-bytes"), nil
	}
	res, st, err := s.Execute(context.Background(), runID, Intent{ActionID: "act-1", StepID: "step-1", Kind: "write", Payload: payload}, fn)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if string(res) != "result-bytes" || st.State != TxDone || st.CommandDigest == "" {
		t.Fatalf("unexpected result/status: %q %+v", res, st)
	}
	if strings.Join(order, ",") != "intent-fsynced,fn-called" {
		t.Fatalf("order = %v, want intent persisted before fn", order)
	}
	// 同 ActionID 同内容重复提交：直接返回已存终态，不再执行 fn。
	res2, st2, err := s.Execute(context.Background(), runID, Intent{ActionID: "act-1", Payload: payload}, func(ctx context.Context) ([]byte, error) {
		return nil, errors.New("must not be called")
	})
	if err != nil || calls != 1 || st2.State != TxDone || !bytes.Equal(res2, res) {
		t.Fatalf("idempotent replay failed: res=%q st=%+v err=%v calls=%d", res2, st2, err, calls)
	}
	// 同 ActionID 不同内容摘要：必须拒绝。
	_, _, err = s.Execute(context.Background(), runID, Intent{ActionID: "act-1", Payload: json.RawMessage(`{"path":"b.txt"}`)}, fn)
	if !errors.Is(err, ErrActionConflict) {
		t.Fatalf("digest conflict err = %v, want ErrActionConflict", err)
	}
	if calls != 1 {
		t.Fatalf("fn called %d times, want 1", calls)
	}
	committedNotified := false
	s.SetHooks(Hooks{OnCommitted: func(st TxStatus) {
		if st.State == TxDone {
			// 通知触发时结果必须已持久化到磁盘。
			s2, e := Open(root)
			if e == nil {
				defer s2.Close()
				in, e := s2.LoadIntent(runID, "act-2")
				if e == nil && in.State == TxDone && string(in.Result) == "r2" {
					committedNotified = true
				}
			}
		}
	}})
	if _, _, err := s.Execute(context.Background(), runID, Intent{ActionID: "act-2", Payload: payload}, func(ctx context.Context) ([]byte, error) {
		return []byte("r2"), nil
	}); err != nil || !committedNotified {
		t.Fatalf("result must be durable before OnCommitted: notified=%v err=%v", committedNotified, err)
	}
}

func TestCrashAfterWriteThenRestartDoesNotRepeat(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(t.TempDir(), "external-marker.log")
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateRun("r1", Meta{RunID: "r1", State: "running"}); err != nil {
		t.Fatal(err)
	}
	crashed := errors.New("simulated crash after external write")
	s.SetHooks(Hooks{AfterEffect: func() error { return crashed }})
	calls1 := 0
	_, _, err = s.Execute(context.Background(), "r1", Intent{ActionID: "merge-1", Payload: json.RawMessage(`{"target":"main"}`)}, func(ctx context.Context) ([]byte, error) {
		calls1++
		f, e := os.OpenFile(marker, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if e != nil {
			return nil, e
		}
		if _, e = f.WriteString("merged!\n"); e == nil {
			e = f.Sync()
		}
		_ = f.Close()
		return []byte(`{"oid":"abc"}`), e
	})
	if err == nil || calls1 != 1 {
		t.Fatalf("expected crash error after fn ran once, err=%v calls=%d", err, calls1)
	}
	_ = s.Close() // 模拟进程退出后重新 Open。

	s2, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	calls2 := 0
	_, st, err := s2.Execute(context.Background(), "r1", Intent{ActionID: "merge-1", Payload: json.RawMessage(`{"target":"main"}`)}, func(ctx context.Context) ([]byte, error) {
		calls2++
		f, e := os.OpenFile(marker, os.O_APPEND|os.O_WRONLY, 0o600)
		if e != nil {
			return nil, e
		}
		defer f.Close()
		_, e = f.WriteString("merged!\n")
		return []byte(`{"oid":"abc"}`), e
	})
	if err == nil {
		t.Fatal("expected error for interrupted action on restart, got nil")
	}
	if !errors.Is(err, ErrNeedsHuman) && !errors.Is(err, ErrEffectUnknown) {
		t.Fatalf("err = %v, want ErrNeedsHuman or ErrEffectUnknown", err)
	}
	if calls2 != 0 {
		t.Fatalf("fn re-executed on restart: calls2=%d", calls2)
	}
	if st.State != TxEffectUnknown && st.State != "needs_human" {
		t.Fatalf("state = %q, want effect_unknown", st.State)
	}
	raw, err := os.ReadFile(marker)
	if err != nil || string(raw) != "merged!\n" {
		t.Fatalf("external marker was duplicated or lost: %q err=%v", raw, err)
	}
	meta, err := s2.LoadMeta("r1")
	if err != nil || !meta.NeedsHuman {
		t.Fatalf("meta must flag NeedsHuman: %+v err=%v", meta, err)
	}
}

func TestCrashBeforeIntentHasNoAction(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.SetHooks(Hooks{BeforeWriteIntent: func() error { return errors.New("disk failure before intent fsync") }})
	calls := 0
	_, _, err = s.Execute(context.Background(), "r1", Intent{ActionID: "act-never", Kind: "write", Payload: json.RawMessage(`{"x":1}`)}, func(ctx context.Context) ([]byte, error) {
		calls++
		return []byte("x"), nil
	})
	if err == nil {
		t.Fatal("expected injected error")
	}
	if calls != 0 {
		t.Fatalf("fn must never run before intent durable; calls=%d", calls)
	}
	_ = s.Close()

	s2, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if in, err := s2.LoadIntent("r1", "act-never"); err == nil {
		t.Fatalf("intent leaked to disk after pre-write failure: %+v", in)
	}
	raw, _ := os.ReadFile(filepath.Join(root, "runs", "r1", "intents.jsonl"))
	if len(raw) > 0 && strings.Contains(string(raw), "act-never") {
		t.Fatalf("intents.jsonl contains act-never: %s", raw)
	}
	// 故障清除后同一 ActionID 可以正常执行（磁盘上确无残留 intent）。
	s2.SetHooks(Hooks{})
	if _, st, err := s2.Execute(context.Background(), "r1", Intent{ActionID: "act-never", Payload: json.RawMessage(`{"x":1}`)}, func(ctx context.Context) ([]byte, error) {
		calls++
		return []byte("ok"), nil
	}); err != nil || st.State != TxDone || calls != 1 {
		t.Fatalf("clean execute after fault removed failed: st=%+v err=%v calls=%d", st, err, calls)
	}
}

func TestPartialJournalRecoveryRetainsAuditAndMarksInterrupted(t *testing.T) {
	s, root := openTestStore(t)
	runID := "run-journal"
	if err := s.CreateRun(runID, Meta{RunID: runID, State: "running", StepStates: map[string]string{"s1": "running", "s2": "running", "s3": "done"}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := s.AppendEvent(runID, EventRecord{Kind: "step.output", StepID: "s1", Body: fmt.Sprintf("line-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	jpath := filepath.Join(s.RunDir(runID), "events.jsonl")
	// 追加一条半截 JSON 行（带换行），再加一条格式正确但位置在损坏点之后的完整 JSON 行。
	extra, _ := json.Marshal(EventRecord{Seq: 4, Kind: "late", CRC: 12345})
	torn := append([]byte(`{"seq":4,"kind":"st`), append(extra, '\n')...)
	f, err := os.OpenFile(jpath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(torn); err != nil {
		t.Fatal(err)
	}
	_ = f.Sync()
	_ = f.Close()
	beforeBytes, err := os.ReadFile(jpath)
	if err != nil {
		t.Fatal(err)
	}

	jst, err := s.ReadEvents(runID)
	if err != nil {
		t.Fatalf("ReadEvents returned error instead of valid prefix: %v", err)
	}
	if len(jst.Records) != 3 || !jst.Corrupt {
		t.Fatalf("want 3 valid records and Corrupt=true, got %d records corrupt=%v", len(jst.Records), jst.Corrupt)
	}
	for i, r := range jst.Records {
		if r.Seq != uint64(i+1) || r.Body != fmt.Sprintf("line-%d", i) {
			t.Fatalf("prefix record %d wrong: %+v", i, r)
		}
	}

	interrupted, err := s.ScanUnfinished()
	if err != nil {
		t.Fatalf("ScanUnfinished: %v", err)
	}
	found := false
	for _, ir := range interrupted {
		if ir.RunID == runID {
			found = true
			if len(ir.InterruptedSteps) < 2 || !ir.NeedsHuman {
				t.Fatalf("interrupted record incomplete: %+v", ir)
			}
		}
	}
	if !found {
		t.Fatalf("running run %s not reported by ScanUnfinished: %+v", runID, interrupted)
	}
	_ = s.Close()

	s2, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	// 再 Open 一次不得截断或改写原审计文件。
	afterBytes, err := os.ReadFile(jpath)
	if err != nil || !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("audit file was modified during recovery: before=%d after=%d err=%v", len(beforeBytes), len(afterBytes), err)
	}
	meta, err := s2.LoadMeta(runID)
	if err != nil {
		t.Fatal(err)
	}
	if !meta.JournalCorrupt || !meta.AuditIncomplete {
		t.Fatalf("meta not marked audit incomplete: %+v", meta)
	}
	if meta.StepStates["s1"] != "interrupted" || meta.StepStates["s2"] != "interrupted" || meta.StepStates["s3"] != "done" {
		t.Fatalf("step states = %v, want running steps interrupted and done untouched", meta.StepStates)
	}
	st2, err := s2.ReadEvents(runID)
	if err != nil || len(st2.Records) != 3 {
		t.Fatalf("reopened valid prefix len = %d err=%v", len(st2.Records), err)
	}
}

func TestEventStoredBeforeProjectionNotification(t *testing.T) {
	s, _ := openTestStore(t)
	runID := "run-proj"
	if err := s.CreateRun(runID, Meta{RunID: runID, State: "running"}); err != nil {
		t.Fatal(err)
	}
	var projectedSeqs []uint64
	s.SetHooks(Hooks{OnProject: func(p Projection) {
		// 回调里直接读盘确认 journal 已 fsync 落盘，且 Projection 已包含该事件。
		raw, err := os.ReadFile(filepath.Join(s.RunDir(runID), "events.jsonl"))
		if err != nil || !strings.Contains(string(raw), fmt.Sprintf(`"seq":%d`, p.Run.LastSeq)) {
			t.Errorf("OnProject fired before journal persisted: lastSeq=%d err=%v", p.Run.LastSeq, err)
		}
		if len(p.ReadView) == 0 || p.ReadView[len(p.ReadView)-1].Seq != p.Run.LastSeq {
			t.Errorf("ReadView not updated with last event: %+v", p)
		}
		projectedSeqs = append(projectedSeqs, p.Run.LastSeq)
	}})
	if _, err := s.AppendEvent(runID, EventRecord{Kind: "msg", Body: "first"}); err != nil {
		t.Fatal(err)
	}
	if len(projectedSeqs) != 1 || projectedSeqs[0] != 1 {
		t.Fatalf("expected one projected event seq=1, got %v", projectedSeqs)
	}

	// 注入 journal 追加写失败：OnProject 不得调用，内存 Projection 不得前进。
	s.SetHooks(Hooks{
		BeforeAppendJournal: func() error { return errors.New("injected journal write failure") },
		OnProject: func(p Projection) {
			t.Errorf("OnProject must not fire when journal append fails: seq=%d", p.Run.LastSeq)
		},
	})
	_, err := s.AppendEvent(runID, EventRecord{Kind: "msg", Body: "second"})
	if err == nil {
		t.Fatal("expected AppendEvent error under injected journal failure")
	}
	proj, err := s.Projection(runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(proj.ReadView) != 1 || len(proj.HistoryEvents) != 1 || proj.Run.LastSeq != 1 {
		t.Fatalf("projection advanced despite journal failure: %+v", proj.Run)
	}
	s.SetHooks(Hooks{})
	jst, err := s.ReadEvents(runID)
	if err != nil || len(jst.Records) != 1 {
		t.Fatalf("disk journal should still have only first complete event: %+v err=%v", jst, err)
	}
}

func TestAuditSealsRawAndCleanFullPrompt(t *testing.T) {
	s, root := openTestStore(t)
	runID := "run-prompt"
	if err := s.CreateRun(runID, Meta{RunID: runID, State: "running"}); err != nil {
		t.Fatal(err)
	}
	raw := []byte("你是资深审查员。\n请逐条核对以下验收标准：\n" + strings.Repeat("保持中文原文与行尾空格  \n\t制表符", 3000) + "\nEND-RAW\x00\xff")
	clean := string(raw[:400]) + "…[已截断展示]"
	seal, err := s.SealPrompt(runID, "step-9", raw, []byte(clean))
	if err != nil {
		t.Fatalf("SealPrompt: %v", err)
	}
	if seal.PromptDigest != shaHex(raw) {
		t.Fatalf("PromptDigest = %s, want sha256 of raw prompt %s", seal.PromptDigest, shaHex(raw))
	}
	got, digest, err := s.LoadPrompt(runID, "step-9")
	if err != nil || !bytes.Equal(got, raw) || digest != shaHex(raw) {
		t.Fatalf("LoadPrompt mismatch: len=%d digest=%s err=%v", len(got), digest, err)
	}
	diskPrompt, err := os.ReadFile(filepath.Join(root, "runs", runID, "prompts", "step-9.txt"))
	if err != nil || !bytes.Equal(diskPrompt, raw) {
		t.Fatalf("prompt file must hold full verbatim prompt bytes: len=%d err=%v", len(diskPrompt), err)
	}
	// 事件可只放截断 body 供展示，但 digest 指向完整 prompt。
	jst, err := s.ReadEvents(runID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range jst.Records {
		if ev.PromptDigest == shaHex(raw) {
			found = true
			if !ev.Truncated || ev.Body == string(raw) {
				t.Fatalf("display event should be marked truncated when clean body differs: %+v", ev)
			}
		}
	}
	if !found {
		t.Fatal("no audit event references the sealed promptDigest")
	}
	// 重启后原件逐字节一致。
	_ = s.Close()
	s2, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got2, _, err := s2.LoadPrompt(runID, "step-9")
	if err != nil || !bytes.Equal(got2, raw) {
		t.Fatalf("LoadPrompt after reopen mismatch: len=%d err=%v", len(got2), err)
	}
}

func TestCrashDuringSnapshotLeavesOldCompleteVersion(t *testing.T) {
	s, root := openTestStore(t)
	runID := "run-snap"
	if err := s.CreateRun(runID, Meta{RunID: runID, State: "running"}); err != nil {
		t.Fatal(err)
	}
	snap1, rules1 := sampleSnapshot(t, "sess-1", "v1")
	if err := s.Freeze(runID, snap1); err != nil {
		t.Fatalf("Freeze v1: %v", err)
	}
	mInit, err := s.LoadMeta(runID)
	if err != nil || mInit.SnapshotFile == "" {
		t.Fatalf("LoadMeta SnapshotFile: %+v err=%v", mInit, err)
	}
	snapPath := filepath.Join(s.RunDir(runID), filepath.FromSlash(mInit.SnapshotFile))
	oldBytes, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1) 第二次快照写入在 snapshot rename 前注入崩溃：旧 v1 文件与 meta 必须完好可还原。
	s.SetHooks(Hooks{BeforeRename: func(target string) error {
		if strings.Contains(filepath.ToSlash(target), "/snapshots/") {
			return errors.New("crash before snapshot rename")
		}
		return nil
	}})
	snap2, _ := sampleSnapshot(t, snap1.ID, "v2-totally-different-content")
	if err := s.Freeze(runID, snap2); err == nil {
		t.Fatal("expected Freeze error when snapshot rename fails")
	}
	afterBytes, err := os.ReadFile(snapPath)
	if err != nil || !bytes.Equal(oldBytes, afterBytes) {
		t.Fatalf("old snapshot file bytes changed on pre-rename crash: equal=%v err=%v", bytes.Equal(oldBytes, afterBytes), err)
	}
	_ = s.Close()

	// 2) 第二次 Freeze 已写完快照文件但在 meta 提交前崩溃：meta 仍指向未覆盖的旧 v1，必须完整还原 v1。
	s3, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	s3.SetHooks(Hooks{BeforeRename: func(target string) error {
		if filepath.Clean(target) == filepath.Clean(filepath.Join(s3.RunDir(runID), "meta.json")) {
			return errors.New("crash before meta commit rename")
		}
		return nil
	}})
	if err := s3.Freeze(runID, snap2); err == nil {
		t.Fatal("expected error when meta commit rename fails")
	}
	_ = s3.Close()
	s4, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s4.Close()
	got, err := s4.LoadSessionSnapshot(runID)
	if err != nil {
		t.Fatalf("LoadSessionSnapshot must succeed with old complete v1 after failed second Freeze: %v", err)
	}
	if !bytes.Equal(got.FrozenRulesJSON, rules1) || got.RulesDigest != shaHex(rules1) || got.Group.Name != snap1.Group.Name {
		t.Fatalf("v1 rules/group not restored intact: got=%+v", got)
	}
	if len(got.SessionFiles) != len(snap1.SessionFiles) || !bytes.Equal(got.SessionFiles[0].Body, snap1.SessionFiles[0].Body) {
		t.Fatalf("v1 SessionFiles not restored intact: %+v vs %+v", got.SessionFiles, snap1.SessionFiles)
	}
	meta, err := s4.LoadMeta(runID)
	if err != nil || meta.SnapshotSHA256 != shaHex(oldBytes) {
		t.Fatalf("meta no longer points to original complete snapshot: %+v err=%v", meta, err)
	}
}

func TestFreezeRejectsRewriteOfFrozenRules(t *testing.T) {
	s, _ := openTestStore(t)
	snap, rules := sampleSnapshot(t, "sess-immutable", "v1")
	if err := s.Freeze("r-immut", snap); err != nil {
		t.Fatal(err)
	}
	// 完全相同内容重放：幂等成功（CreatedAt 不视为规则变化）。
	replay := snap
	if err := s.Freeze("r-immut", replay); err != nil {
		t.Fatalf("identical Freeze replay should be idempotent: %v", err)
	}
	// 修改规则 / 编组 / 成员：一律拒绝且不改变已存快照。
	changed, _ := sampleSnapshot(t, "sess-immutable", "tampered-v2")
	if err := s.Freeze("r-immut", changed); err == nil {
		t.Fatal("second Freeze with different rules must be rejected")
	}
	changedRules := snap
	changedRules.Group = snap.Group
	changedRules.Group.DefaultRole = "other-role"
	if err := s.Freeze("r-immut", changedRules); err == nil {
		t.Fatal("second Freeze changing group must be rejected")
	}
	// FreezeWithFirstInput 对已经 Freeze（未带首输入）的 run 也不能改写冻结规则。
	diffPrompt := bytes.NewBufferString("different").Bytes()
	if err := s.FreezeWithFirstInput("r-immut", changed, diffPrompt, "st-1", agent.SessionBinding{Member: "analyst.main"}); err == nil {
		t.Fatal("FreezeWithFirstInput must not overwrite already frozen rules")
	}
	got, err := s.LoadSessionSnapshot("r-immut")
	if err != nil || !bytes.Equal(got.FrozenRulesJSON, rules) || got.Group.DefaultRole != "analyst" {
		t.Fatalf("frozen snapshot was altered: err=%v", err)
	}
}

func TestCallbacksAndSideEffectsDoNotHoldStoreLock(t *testing.T) {
	s, root := openTestStore(t)
	runID := "r-lock-free"
	if err := s.CreateRun(runID, Meta{RunID: runID, State: "running"}); err != nil {
		t.Fatal(err)
	}
	snap, _ := sampleSnapshot(t, "sess-lf", "lockfree")
	snap.Bindings = []agent.SessionBinding{{
		Member:      "analyst.main",
		ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "inst-1", Selected: "stale-selected-should-be-cleared"},
	}}
	extraBinding := agent.SessionBinding{
		Member:      "analyst.main",
		Driver:      "dsh",
		SessionID:   "s1",
		Cwd:         "/workspace/proj",
		ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "inst-1", Selected: "also-stale"},
	}
	if err := s.FreezeWithFirstInput(runID, snap, []byte("hello prompt"), "st1", extraBinding); err != nil {
		t.Fatal(err)
	}
	// I1：follow 模式 Selected 清空，快照与 meta 的 Bindings 顺序一致且无重复 Member。
	gotSnap, err := s.LoadSessionSnapshot(runID)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := s.LoadMeta(runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotSnap.Bindings) != len(meta.Bindings) || len(meta.Bindings) != 1 {
		t.Fatalf("bindings not merged/deduped consistently: snap=%d meta=%d", len(gotSnap.Bindings), len(meta.Bindings))
	}
	if meta.Bindings[0].ModelChoice.Selected != "" || gotSnap.Bindings[0].ModelChoice.Selected != "" {
		t.Fatalf("follow ModelChoice.Selected was not cleared: %+v vs %+v", gotSnap.Bindings[0].ModelChoice, meta.Bindings[0].ModelChoice)
	}

	type cbResult struct{ err error }
	done := make(chan cbResult, 1)
	go func() {
		var cbErr error
		s.SetHooks(Hooks{OnProject: func(p Projection) {
			if _, err := s.LoadMeta(runID); err != nil {
				cbErr = fmt.Errorf("OnProject LoadMeta failed: %w", err)
			}
			if _, err := s.Projection(runID); err != nil {
				cbErr = fmt.Errorf("OnProject Projection failed: %w", err)
			}
		}})
		if _, err := s.AppendEvent(runID, EventRecord{Kind: "probe", Body: "cb"}); err != nil {
			done <- cbResult{err: err}
			return
		}
		s.SetHooks(Hooks{OnCommitted: func(st TxStatus) {
			if _, err := s.LoadMeta(runID); err != nil {
				cbErr = fmt.Errorf("OnCommitted LoadMeta failed: %w", err)
			}
		}})
		// fn 内调用同实例读方法，且并发另一个相同 ActionID 的 Execute 不得重复执行 fn。
		gate := make(chan struct{})
		fnDone := make(chan struct{})
		var concurrent, maxConcurrent, calls int
		var mu sync.Mutex
		go func() {
			_, _, err := s.Execute(context.Background(), runID, Intent{ActionID: "conc-act", Payload: json.RawMessage(`{"k":1}`)}, func(ctx context.Context) ([]byte, error) {
				mu.Lock()
				calls++
				concurrent++
				if concurrent > maxConcurrent {
					maxConcurrent = concurrent
				}
				mu.Unlock()
				// fn 内读同实例 Store 不能死锁
				if _, err := s.LoadMeta(runID); err != nil {
					return nil, err
				}
				if _, err := s.Projection(runID); err != nil {
					return nil, err
				}
				<-gate
				mu.Lock()
				concurrent--
				mu.Unlock()
				close(fnDone)
				return []byte("fn-result"), nil
			})
			if err != nil {
				done <- cbResult{err: fmt.Errorf("first Execute failed: %w", err)}
			}
		}()
		<-fnDoneWaitStart(s, runID)
		// 第二个同 ActionID 并发调用：在第一个 fn 仍阻塞时启动，必须等待而非并发执行 fn。
		secondReturned := make(chan error, 1)
		go func() {
			res, st, err := s.Execute(context.Background(), runID, Intent{ActionID: "conc-act", Payload: json.RawMessage(`{"k":1}`)}, func(ctx context.Context) ([]byte, error) {
				mu.Lock()
				calls++
				concurrent++
				mu.Unlock()
				return []byte("second-should-not-run"), nil
			})
			if err != nil || string(res) != "fn-result" || st.State != TxDone {
				secondReturned <- fmt.Errorf("second Execute result wrong: %q %+v %v", res, st, err)
				return
			}
			secondReturned <- nil
		}()
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		soFarCalls := calls
		mu.Unlock()
		if soFarCalls != 1 {
			done <- cbResult{err: fmt.Errorf("fn was entered %d times while first call still running", soFarCalls)}
			return
		}
		close(gate)
		<-fnDone
		if err := <-secondReturned; err != nil {
			done <- cbResult{err: err}
			return
		}
		mu.Lock()
		finalCalls, maxC := calls, maxConcurrent
		mu.Unlock()
		if finalCalls != 1 || maxC != 1 {
			done <- cbResult{err: fmt.Errorf("expected single fn execution, calls=%d maxConcurrent=%d", finalCalls, maxC)}
			return
		}
		done <- cbResult{err: cbErr}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal(r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock detected: callback or fn calling Store methods blocked on lock (or inflight wait deadlocked)")
	}
	_ = root
}

func fnDoneWaitStart(s *Store, runID string) chan struct{} {
	ch := make(chan struct{})
	go func() {
		for {
			_, err := s.LoadIntent(runID, "conc-act")
			if err == nil {
				close(ch)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	return ch
}

func TestCommandDigestPreservesLargeIntegers(t *testing.T) {
	d1, err1 := CommandDigest(json.RawMessage(`{"n":9007199254740992,"b":1}`))
	d2, err2 := CommandDigest(json.RawMessage(`{"b":1,"n":9007199254740993}`))
	if err1 != nil || err2 != nil {
		t.Fatalf("CommandDigest errors: %v %v", err1, err2)
	}
	if d1 == d2 {
		t.Fatalf("CommandDigest collapsed distinct >2^53 integers to same digest: %s", d1)
	}
	// 键序不同但数值相同的 JSON 摘要应相同。
	d3, err3 := CommandDigest(json.RawMessage(`{"b":1,"n":9007199254740992}`))
	if err3 != nil || d1 != d3 {
		t.Fatalf("canonical JSON digest unstable for key order: %s vs %s", d1, d3)
	}
}

func TestProjectionCacheInvalidatedOnPostAppendError(t *testing.T) {
	s, _ := openTestStore(t)
	runID := "r-proj-cache"
	if err := s.CreateRun(runID, Meta{RunID: runID, State: "running"}); err != nil {
		t.Fatal(err)
	}
	s.SetHooks(Hooks{})
	if _, err := s.AppendEvent(runID, EventRecord{Kind: "e1", Body: "one"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Projection(runID); err != nil {
		t.Fatal(err)
	}
	// 事件已写入 journal 并 fsync，但 AfterAppendJournal 注入失败返回错误：投影缓存必须作废。
	s.SetHooks(Hooks{AfterAppendJournal: func() error { return errors.New("crash after journal append before projection update") }})
	if _, err := s.AppendEvent(runID, EventRecord{Kind: "e2", Body: "two"}); err == nil {
		t.Fatal("expected AfterAppendJournal error")
	}
	s.SetHooks(Hooks{})
	p, err := s.Projection(runID)
	if err != nil {
		t.Fatal(err)
	}
	// 磁盘前缀已有 2 条事件，Projection() 从磁盘重放必须能看到两条，绝不返回缺事件的陈旧缓存。
	if len(p.ReadView) != 2 {
		t.Fatalf("projection lost persisted event after cache invalidation: got %d events, want 2", len(p.ReadView))
	}
}

func TestFreezeCommittedBeforePostCommitErrorReconciledByScan(t *testing.T) {
	s, root := openTestStore(t)
	if err := s.CreateRun("r-pc", Meta{RunID: "r-pc", State: "created"}); err != nil {
		t.Fatal(err)
	}
	snap, _ := sampleSnapshot(t, "sess-postcommit", "pc")
	s.SetHooks(Hooks{AfterRename: func(p string) error {
		if filepath.Base(p) == "meta.json" {
			return errors.New("simulated crash notification right after meta commit rename")
		}
		return nil
	}})
	err := s.FreezeWithFirstInput("r-pc", snap, []byte("first prompt"), "step-pc", agent.SessionBinding{Member: "analyst.main", SessionID: "sess-1"})
	if err == nil {
		t.Fatal("expected injected AfterRename error to be returned truthfully")
	}
	_ = s.Close()

	// 新实例扫描启动：meta 已提交冻结，因此应补齐 TxDone 与审计事件，不标 NeedsHuman/effect_unknown。
	s2, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	m, err := s2.LoadMeta("r-pc")
	if err != nil || !m.Frozen || !m.FirstInputRecorded {
		t.Fatalf("meta commit should have taken effect on disk: %+v err=%v", m, err)
	}
	if _, err := s2.ScanUnfinished(); err != nil {
		t.Fatalf("ScanUnfinished: %v", err)
	}
	mAfter, err := s2.LoadMeta("r-pc")
	if err != nil {
		t.Fatal(err)
	}
	if mAfter.NeedsHuman {
		t.Fatalf("committed freeze run must not be flagged NeedsHuman after ScanUnfinished: %+v", mAfter.RecoveryNotes)
	}
	intent, err := s2.LoadIntent("r-pc", "freeze:r-pc")
	if err != nil || intent.State != TxDone {
		t.Fatalf("freeze intent must be reconciled to done, got %+v err=%v", intent, err)
	}
	jst, err := s2.ReadEvents("r-pc")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range jst.Records {
		if ev.Kind == "session.frozen" {
			found = true
		}
	}
	if !found {
		t.Fatal("ScanUnfinished did not backfill missing session.frozen audit event")
	}
}

func TestFreezePersistsFullRulesAndUncommittedRecoveryInputs(t *testing.T) {
	root := t.TempDir()
	srcDir := t.TempDir()
	tmplPath := filepath.Join(srcDir, "analyst.toml")
	if err := os.WriteFile(tmplPath, []byte("prompt = '原模板'"), 0o600); err != nil {
		t.Fatal(err)
	}
	subRel := filepath.Join("internal", "uncommitted", "fix.go")
	subAbs := filepath.Join(srcDir, subRel)
	if err := os.MkdirAll(filepath.Dir(subAbs), 0o700); err != nil {
		t.Fatal(err)
	}
	uncommitted := []byte("package fix\n// 未提交的改动：中文注释、特殊字节\n\x00\x01\xfe\xff末尾无换行")
	if err := os.WriteFile(subAbs, uncommitted, 0o600); err != nil {
		t.Fatal(err)
	}
	secondRel := ".env.local"
	if err := os.WriteFile(filepath.Join(srcDir, secondRel), []byte("SECRET=not-for-log-but-recovery=原值\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateRun("rf", Meta{RunID: "rf", State: "running"}); err != nil {
		t.Fatal(err)
	}
	snap, rules := sampleSnapshot(t, "sess-freeze", "原样冻结")
	snap.SourceRefs = []string{tmplPath}
	snap.SessionFiles = []FileSnapshot{
		{Path: "internal/uncommitted/fix.go", SourcePath: subAbs, SHA256: shaHex(uncommitted), Mode: 0o600, Body: uncommitted},
		{Path: ".env.local", SourcePath: filepath.Join(srcDir, secondRel), SHA256: shaHex([]byte("SECRET=not-for-log-but-recovery=原值\n")), Mode: 0o600, Body: []byte("SECRET=not-for-log-but-recovery=原值\n")},
	}
	snap.FrozenRulesJSON = rules
	snap.RulesDigest = shaHex(rules)
	if err := s.Freeze("rf", snap); err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	_ = s.Close()

	// 冻结后：删除模板源文件、改写并移动未提交源文件，当前磁盘内容已与快照无关。
	if err := os.Remove(tmplPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subAbs, []byte("package fix // 已被用户继续改写"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(srcDir, secondRel))
	movedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(movedDir, "fix.go"), uncommitted, 0o600); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	loaded, err := s2.LoadSessionSnapshot("rf")
	if err != nil {
		t.Fatalf("LoadSessionSnapshot: %v", err)
	}
	if !bytes.Equal(loaded.FrozenRulesJSON, rules) || loaded.RulesDigest != shaHex(rules) {
		t.Fatalf("frozen rules bytes/digest changed: %q vs %q", loaded.FrozenRulesJSON, rules)
	}
	var decoded map[string]any
	if err := json.Unmarshal(loaded.FrozenRulesJSON, &decoded); err != nil {
		t.Fatalf("FrozenRulesJSON must decode: %v", err)
	}
	if len(loaded.SessionFiles) != 2 {
		t.Fatalf("SessionFiles count = %d, want 2", len(loaded.SessionFiles))
	}
	byPath := map[string]FileSnapshot{}
	for _, f := range loaded.SessionFiles {
		byPath[f.Path] = f
	}
	if !bytes.Equal(byPath["internal/uncommitted/fix.go"].Body, uncommitted) {
		t.Fatalf("uncommitted body altered: %q vs %q", byPath["internal/uncommitted/fix.go"].Body, uncommitted)
	}
	// 恢复到新位置并逐文件核验 SHA-256。
	dest := t.TempDir()
	if err := s2.RestoreSessionFiles(loaded, dest); err != nil {
		t.Fatalf("RestoreSessionFiles: %v", err)
	}
	if err := s2.VerifySnapshotFiles(loaded, dest); err != nil {
		t.Fatalf("VerifySnapshotFiles: %v", err)
	}
	restored, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash("internal/uncommitted/fix.go")))
	if err != nil || !bytes.Equal(restored, uncommitted) {
		t.Fatalf("restored file content mismatch: %q err=%v", restored, err)
	}
	if err := os.WriteFile(filepath.Join(dest, ".env.local"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s2.VerifySnapshotFiles(loaded, dest); err == nil {
		t.Fatal("VerifySnapshotFiles must fail after a restored file is modified")
	}
}

func TestFreezeRulesDetectTamperNotMatchDigest(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	snap, rules := sampleSnapshot(t, "sess-tamper", "原始规则")
	snap.RulesDigest = shaHex([]byte("wrong-digest"))
	if err := s.Freeze("rt", snap); err == nil {
		t.Fatal("Freeze must reject mismatched caller-supplied RulesDigest")
	}

	snap.RulesDigest = shaHex(rules)
	if err := s.Freeze("rt", snap); err != nil {
		t.Fatalf("valid Freeze failed: %v", err)
	}
	mSnap, err := s.LoadMeta("rt")
	if err != nil {
		t.Fatal(err)
	}
	snapPath := filepath.Join(s.RunDir("rt"), filepath.FromSlash(mSnap.SnapshotFile))
	origSnapBytes, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	var tamperedSnap SessionSnapshot
	if err := json.Unmarshal(origSnapBytes, &tamperedSnap); err != nil {
		t.Fatal(err)
	}
	tamperedSnap.FrozenRulesJSON = bytes.Replace(tamperedSnap.FrozenRulesJSON, []byte("主对话"), []byte("恶意改"), 1)
	if bytes.Equal(tamperedSnap.FrozenRulesJSON, rules) {
		t.Fatal("test tamper did not modify FrozenRulesJSON")
	}
	tampered, err := json.MarshalIndent(tamperedSnap, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapPath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s2.LoadSessionSnapshot("rt"); err == nil {
		t.Fatalf("tampered snapshot was accepted: %q", got.FrozenRulesJSON)
	}
	_ = s2.Close()

	if err := os.WriteFile(snapPath, origSnapBytes[:len(origSnapBytes)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	s3, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if _, err := s3.LoadSessionSnapshot("rt"); err == nil {
		t.Fatal("truncated snapshot was accepted")
	}

	origSnapBytesCopy := append([]byte(nil), origSnapBytes...)
	if err := os.WriteFile(snapPath, origSnapBytesCopy, 0o600); err != nil {
		t.Fatal(err)
	}
	metaPath := filepath.Join(s3.RunDir("rt"), "meta.json")
	metaRaw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	var badM Meta
	if err := json.Unmarshal(metaRaw, &badM); err != nil {
		t.Fatal(err)
	}
	badM.FrozenRulesJSON = append(append([]byte(nil), badM.FrozenRulesJSON...), byte(' '))
	badMeta, err := json.MarshalIndent(badM, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, badMeta, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.LoadSessionSnapshot("rt"); err == nil {
		t.Fatal("meta rules/digest mismatch was accepted")
	}
}

func TestFollowDefaultTextVsObservedModel(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := sampleSnapshot(t, "sess-follow", "follow")
	snap.DefaultModelChoice = agent.ModelChoice{Mode: "follow", InstanceID: "inst-1", Selected: ""}
	snap.Bindings = []agent.SessionBinding{{
		Member:      agent.MemberID("analyst.main"),
		AgentID:     "dsh",
		Driver:      "dsh",
		SessionID:   "sess-backend-1",
		Cwd:         "/workspace/proj",
		ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "inst-1", Selected: ""},
	}}
	if err := s.Freeze("r-follow", snap); err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	obs := agent.ModelObserved{Instance: "inst-1", EntryVersion: "1.4.0", SentID: "deepseek-internal-default-x", Source: "entry-resolved"}
	if err := s.RecordModelObserved("r-follow", obs); err != nil {
		t.Fatalf("RecordModelObserved: %v", err)
	}
	binding := agent.SessionBinding{
		Member:      agent.MemberID("coder.c1"),
		AgentID:     "acp-claude",
		Driver:      "claude",
		SessionID:   "sess-backend-2",
		Cwd:         "/workspace/proj",
		ModelChoice: agent.ModelChoice{Mode: "selected", InstanceID: "inst-2", Selected: "claude-explicit-pick"},
	}
	pickSnap, _ := sampleSnapshot(t, "sess-pick", "pick")
	pickSnap.Bindings = []agent.SessionBinding{binding}
	if err := s.Freeze("r-pick", pickSnap); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordModelObserved("r-pick", agent.ModelObserved{Instance: "inst-2", SentID: "entry-chosen-other"}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	s2, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	gotSnap, err := s2.LoadSessionSnapshot("r-follow")
	if err != nil {
		t.Fatal(err)
	}
	if gotSnap.DefaultModelChoice.Mode != "follow" || gotSnap.DefaultModelChoice.Selected != "" {
		t.Fatalf("DefaultModelChoice was mutated: %+v", gotSnap.DefaultModelChoice)
	}
	if gotSnap.Bindings[0].ModelChoice.Mode != "follow" || gotSnap.Bindings[0].ModelChoice.Selected != "" {
		t.Fatalf("ModelChoice.Selected must remain empty for follow mode: %+v", gotSnap.Bindings[0].ModelChoice)
	}
	meta, err := s2.LoadMeta("r-follow")
	if err != nil {
		t.Fatal(err)
	}
	if len(meta.Observations) != 1 || meta.Observations[0].SentID != obs.SentID || meta.Observations[0].Source != obs.Source {
		t.Fatalf("ModelObserved not persisted: %+v", meta.Observations)
	}
	if meta.Bindings[0].ModelChoice.Selected != "" {
		t.Fatalf("meta binding ModelChoice was overwritten by observation: %+v", meta.Bindings[0].ModelChoice)
	}
	pickSnapGot, err := s2.LoadSessionSnapshot("r-pick")
	if err != nil {
		t.Fatal(err)
	}
	if pickSnapGot.Bindings[0].ModelChoice.Selected != "claude-explicit-pick" {
		t.Fatalf("explicit ModelChoice.Selected was overwritten: %+v", pickSnapGot.Bindings[0].ModelChoice)
	}
}

func TestFirstValidInputAndSameTxBinding(t *testing.T) {
	firstPrompt := []byte("第一条真正生效的用户输入：请实现冻结编组。\n完整正文不截断")
	stepID := "step-first"
	binding := agent.SessionBinding{
		Member:      agent.MemberID("analyst.main"),
		AgentID:     "dsh",
		Driver:      "dsh-native",
		SessionID:   "backend-session-xyz",
		Cwd:         "/workspace/proj",
		ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "inst-1"},
	}
	type crashPoint struct {
		name string
		hook Hooks
	}
	points := []crashPoint{
		{"before-intent", Hooks{BeforeWriteIntent: func() error { return errors.New("crash before intent") }}},
		{"after-intent", Hooks{AfterWriteIntent: func() error { return errors.New("crash after intent") }}},
		{"before-snapshot-rename", Hooks{BeforeRename: func(p string) error {
			if strings.Contains(filepath.ToSlash(p), "/snapshots/") {
				return errors.New("crash before snapshot rename")
			}
			return nil
		}}},
		{"before-meta-rename", Hooks{BeforeRename: func(p string) error {
			if filepath.Base(p) == "meta.json" {
				return errors.New("crash before meta rename")
			}
			return nil
		}}},
	}
	for _, cp := range points {
		t.Run(cp.name, func(t *testing.T) {
			root := t.TempDir()
			s, err := Open(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.CreateRun("r1", Meta{RunID: "r1", State: "created"}); err != nil {
				t.Fatal(err)
			}
			snap, _ := sampleSnapshot(t, "sess-tx", cp.name)
			s.SetHooks(cp.hook)
			err = s.FreezeWithFirstInput("r1", snap, firstPrompt, stepID, binding)
			if err == nil {
				t.Fatalf("injected crash at %s did not fail operation", cp.name)
			}
			_ = s.Close()
			s2, err := Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer s2.Close()
			meta, err := s2.LoadMeta("r1")
			if err != nil {
				t.Fatal(err)
			}
			if (meta.FirstInputRecorded || len(meta.Bindings) > 0) && (!meta.Frozen || meta.RulesDigest == "" || meta.Group.Name == "") {
				t.Fatalf("inconsistent half-committed state: %+v", meta)
			}
			if meta.Frozen && meta.FirstInputRecorded {
				ls, lerr := s2.LoadSessionSnapshot("r1")
				if lerr != nil {
					t.Fatalf("committed meta but broken snapshot: %v", lerr)
				}
				pb, _, perr := s2.LoadPrompt("r1", stepID)
				if perr != nil || !bytes.Equal(pb, firstPrompt) || meta.FirstPromptDigest != shaHex(firstPrompt) || ls.Group.Name == "" {
					t.Fatalf("committed state incomplete: promptErr=%v digestMatch=%v", perr, meta.FirstPromptDigest == shaHex(firstPrompt))
				}
			} else if meta.FirstInputRecorded || len(meta.Bindings) > 0 {
				t.Fatalf("partial first input/binding without frozen group: %+v", meta)
			}
		})
	}

	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	snap, rules := sampleSnapshot(t, "sess-ok", "commit")
	if err := s.FreezeWithFirstInput("r-ok", snap, firstPrompt, stepID, binding); err != nil {
		t.Fatalf("FreezeWithFirstInput: %v", err)
	}
	_ = s.Close()
	s2, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	meta, err := s2.LoadMeta("r-ok")
	if err != nil {
		t.Fatal(err)
	}
	if !meta.Frozen || !meta.FirstInputRecorded || meta.Group.Name != snap.Group.Name || meta.RulesDigest != shaHex(rules) {
		t.Fatalf("committed meta incomplete: %+v", meta)
	}
	if meta.FirstPromptDigest != shaHex(firstPrompt) || meta.Bindings[0].SessionID != binding.SessionID || meta.Bindings[0].Cwd != binding.Cwd || meta.Bindings[0].Driver != binding.Driver {
		t.Fatalf("binding or first prompt digest wrong: %+v", meta)
	}
	pb, _, err := s2.LoadPrompt("r-ok", stepID)
	if err != nil || !bytes.Equal(pb, firstPrompt) {
		t.Fatalf("first prompt not persisted verbatim: %q err=%v", pb, err)
	}
	ls, err := s2.LoadSessionSnapshot("r-ok")
	if err != nil || !bytes.Equal(ls.FrozenRulesJSON, rules) {
		t.Fatalf("snapshot not persisted: err=%v", err)
	}
}

func TestFreezeRecoveryIsNotLockRelease(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := Tombstone{ID: "tomb-1", DomainKind: "path", Identity: "repo-abc", Resource: "src/shared.go", Reason: "unknown effect during write", OwnerRunID: "run-lock"}
	if err := s.AddTombstone("run-lock", ts); err != nil {
		t.Fatal(err)
	}
	snap, _ := sampleSnapshot(t, "sess-lock", "lock")
	if err := s.Freeze("run-lock", snap); err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	if err := s.RecordModelObserved("run-lock", agent.ModelObserved{Instance: "i1", SentID: "m1", Source: "resume"}); err != nil {
		t.Fatal(err)
	}
	newDir := t.TempDir()
	if err := s.RestoreSessionFiles(snap, newDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "README.md"), []byte("recovered worktree"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyRecoveryLocation("run-lock", filepath.Join(root, "missing-origin"), newDir, "", "", nil); err != nil {
		t.Fatalf("ApplyRecoveryLocation: %v", err)
	}
	_ = s.Close()

	s2, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	tombs, err := s2.OpenTombstones("run-lock")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, x := range tombs {
		if x.ID == ts.ID {
			found = true
			if x.Released {
				t.Fatal("tombstone marked released by freeze/recovery")
			}
		}
	}
	if !found {
		t.Fatalf("tombstone disappeared after freeze/recovery: %+v", tombs)
	}
	if _, err := s2.LoadSessionSnapshot("run-lock"); err != nil {
		t.Fatalf("snapshot lost: %v", err)
	}
}
