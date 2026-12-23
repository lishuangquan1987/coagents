package acceptance

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func hashForTest(data []byte) string { d := sha256.Sum256(data); return hex.EncodeToString(d[:]) }
func eventJSON(t *testing.T, events ...TestEvent) []byte {
	t.Helper()
	var out []string
	for _, e := range events {
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return []byte(strings.Join(out, "\n"))
}
func goEvents(t *testing.T, items ...string) []byte {
	t.Helper()
	evs := []TestEvent{}
	for _, item := range items {
		a, name, ok := strings.Cut(item, " ")
		if !ok {
			a = item
		}
		evs = append(evs, TestEvent{Action: a, Package: "example", Test: name, Output: ""})
	}
	return eventJSON(t, evs...)
}
func greenJSON(t *testing.T) []byte {
	t.Helper()
	return goEvents(t, "start", "run TestOne", "run TestOne/child", "pass TestOne/child", "pass TestOne", "pass")
}
func testNow() time.Time { return time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC) }
func fixtureEvidence(t *testing.T) (Evidence, Case) {
	t.Helper()
	artifact := []byte("independent host capture, not test stdout\n")
	// 构造含 TestAcceptanceM1RealEntry 四个厂家子测试全部 RUN/PASS 的完整层级树。
	jsonBytes := goEvents(t,
		"start",
		"run TestAcceptanceM1RealEntry",
		"run TestAcceptanceM1RealEntry/dsh", "pass TestAcceptanceM1RealEntry/dsh",
		"run TestAcceptanceM1RealEntry/claude", "pass TestAcceptanceM1RealEntry/claude",
		"run TestAcceptanceM1RealEntry/codex", "pass TestAcceptanceM1RealEntry/codex",
		"run TestAcceptanceM1RealEntry/reasonix", "pass TestAcceptanceM1RealEntry/reasonix",
		"pass TestAcceptanceM1RealEntry",
		"pass",
	)
	envHash := hashForTest([]byte("independent-env-fingerprint"))
	when := testNow().Add(-time.Minute).Format(time.RFC3339Nano)
	obs := Observation{CaptureID: "actual-capture", Source: SourceRealEntry, ObservedAt: when, Host: "collector-host", OS: "windows", Entry: "real-entry", Version: "go1.27.3", RunID: "run-real-1", ArtifactPath: "m1/actual-capture/window.bin", SHA256: hashForTest(artifact), EnvDigest: envHash, Exit: 0, Test: "TestAcceptanceM1RealEntry"}
	ev, err := BindCollectorEvidence(obs, artifact, jsonBytes)
	if err != nil {
		t.Fatal(err)
	}
	req := Case{ID: "m1.real-entry", Stage: "m1", OS: "windows", Entry: "real-entry", Version: "go1.27.3", EnvDigest: envHash, Executable: "canonical test command", RunID: obs.RunID, TestName: obs.Test, Kind: obs.Source}
	return ev, req
}
func deniedReport(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrBlocked) {
		t.Fatalf("not blocked: %v", err)
	}
}

// 空运行、no test files、no matching tests 和 skip 全部不通过；pause/cont 后的实际 PASS 合法。
func TestLedgerRejectsNoTestsAndSkips(t *testing.T) {
	runs := [][]byte{
		nil,
		eventJSON(t, TestEvent{Action: "output", Package: "example", Output: "no test files\n"}),
		eventJSON(t, TestEvent{Action: "output", Package: "example", Output: "testing: warning: no tests to run\n"}, TestEvent{Action: "start", Package: "example"}, TestEvent{Action: "skip", Package: "example"}),
		goEvents(t, "start", "run TestOne", "skip TestOne", "pass"),
		goEvents(t, "start", "run TestOne", "fail TestOne", "pass"),
		eventJSON(t, TestEvent{Action: "start", Package: "example"}),
	}
	for _, raw := range runs {
		if ParseTestJSON(raw).Passed() {
			t.Fatalf("accepted a non-run: %s", raw)
		}
	}
	parallel := goEvents(t, "start", "run TestOne", "run TestOne/child", "pause TestOne/child", "cont TestOne/child", "pass TestOne/child", "pass TestOne", "pass")
	validTree := ParseTestJSON(parallel)
	if !validTree.Passed() {
		t.Fatalf("valid pause/cont rejected: valid=%v leaflist=%v roots=%d", validTree.valid, validTree.Leaves, len(validTree.Roots))
	}
	r := ParseTestJSON(greenJSON(t))
	if !r.Passed() || !r.HasTest("TestOne/child") || r.HasTest("TestOne/missing") {
		t.Fatalf("unexpected run tree: %+v", r)
	}
}

// fixture 只能证明结构；自报 real 名或无来源感知的构造证据不能通过 CheckCase/产品门。
func TestLedgerDoesNotPromoteFixtureToReal(t *testing.T) {
	ev, req := fixtureEvidence(t)
	ev.Obs.Source = SourceLocal
	req.Kind = SourceLocal
	if err := CheckEvidence(ev, req, acceptTrust{}, testNow(), time.Hour); !errors.Is(err, ErrBlocked) {
		t.Fatalf("local evidence entered product gate: %v", err)
	}
	dir := t.TempDir()
	artifact := []byte("worker claimed a model capture\n")
	j := greenJSON(t)
	obs := Observation{CaptureID: "cap", Source: SourceRealEntry, ObservedAt: testNow().Format(time.RFC3339Nano), Host: "worker", OS: "windows", Entry: "real-entry", Version: "v", RunID: "r", ArtifactPath: "m1/obs.json", SHA256: hashForTest(artifact), Exit: 0, Test: "TestOne/child"}
	archive, err := json.Marshal(struct {
		TestJSON []byte `json:"testJSON"`
		Pass     bool   `json:"claimedPass"`
	}{TestJSON: j, Pass: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "m1_obs.json"), archive, 0o600); err != nil {
		t.Fatal(err)
	}
	obs.ArtifactPath = "m1_obs.json"
	obs.SHA256 = hashForTest(archive)
	if err := os.WriteFile(filepath.Join(dir, "obs.json"), artifact, 0o600); err != nil {
		t.Fatal(err)
	}
	ledger := Ledger{Cases: []Case{{ID: req.ID, Stage: "m1", OS: "windows", Kind: SourceRealEntry, State: "PASS", TestName: obs.Test}}, Observations: []Observation{obs}}
	deny := noTrust{}
	s := NewCollectorState(dir, deny)
	ev, idleErr := s.CheckCase(ledger.Cases[0], ledger, testNow(), time.Hour)
	if idleErr == nil {
		t.Fatalf("worker evidence unexpectedly trusted: %+v %v", ev, idleErr)
	}
}

// 错误 OS、进入/退出新鲜度、未来 5 分钟容差与不同用途原件的哈希绑定。
func TestLedgerRejectsWrongOSOrFreshness(t *testing.T) {
	now := testNow()
	for _, tc := range []struct{ name, os, time string }{{"wrong os", "darwin", now.Format(time.RFC3339Nano)}, {"stale", "windows", now.Add(-time.Hour - time.Second).Format(time.RFC3339Nano)}, {"future", "windows", now.Add(5*time.Minute + time.Second).Format(time.RFC3339Nano)}} {
		t.Run(tc.name, func(t *testing.T) {
			ev, req := fixtureEvidence(t)
			ev.Obs.OS = tc.os
			ev.Obs.ObservedAt = tc.time
			if err := CheckEvidence(ev, req, acceptTrust{}, now, time.Hour); !errors.Is(err, ErrBlocked) {
				t.Fatalf("wrong OS/freshness passed: %v", err)
			}
		})
	}
	ev, req := fixtureEvidence(t)
	if err := CheckEvidence(ev, req, acceptTrust{}, now, time.Hour); err != nil {
		t.Fatalf("just fresh evidence rejected: %v", err)
	}
	ev.Raw = []byte("changed original")
	if err := CheckEvidence(ev, req, acceptTrust{}, now, time.Hour); !errors.Is(err, ErrBlocked) {
		t.Fatal("artifact SHA mismatch accepted")
	}
	ev, req = fixtureEvidence(t)
	ev.Obs.ObservedAt = now.Add(5 * time.Minute).Format(time.RFC3339Nano)
	if err := CheckEvidence(ev, req, acceptTrust{}, now, time.Hour); err != nil {
		t.Fatalf("5-minute future tolerance rejected: %v", err)
	}
}

// 真实失败要保留，不能同树下伪造 Bin 哈希重写 PASS；采集返回非零仍报 FAILED。
func TestLedgerFailedRunStaysFailed(t *testing.T) {
	failed := goEvents(t, "start", "run TestParent", "fail TestParent", "fail")
	if ParseTestJSON(failed).Passed() {
		t.Fatal("failed actual run passed")
	}
	raw := []byte("actual process output showing model error\n")
	when := testNow().Format(time.RFC3339Nano)
	obs := Observation{CaptureID: "fail", Source: SourceRealEntry, ObservedAt: when, Host: "collector-host", OS: "windows", Entry: "e", Version: "v", RunID: "r", ArtifactPath: "out.raw", SHA256: hashForTest(raw), Exit: 1, Test: "TestParent"}
	ev, err := BindCollectorEvidence(obs, raw, failed)
	if err == nil || !errors.Is(err, ErrFailed) {
		t.Fatalf("failed exit was accepted: %+v %v", ev, err)
	}
	ev, req := fixtureEvidence(t)
	ev.Obs.Exit = 1
	ev.Obs.SHA256 = hashForTest(raw)
	ev.Raw = raw
	if err := CheckEvidence(ev, req, acceptTrust{}, testNow(), time.Hour); !errors.Is(err, ErrFailed) {
		t.Fatalf("failure was promoted: %+v", err)
	}
}

// 父 PASS 但任一子 skip/fail 均拒绝；缺少中间父 RUN，重复 RUN/终态和 JSON 后的未知事件都不通过。
func TestLedgerRejectsChildSkippedUnderParentPass(t *testing.T) {
	for _, result := range []string{"skip", "fail"} {
		r := goEvents(t, "start", "run TestOne", "run TestOne/child", "run TestOne/child/leaf", result+" TestOne/child/leaf", "pass TestOne/child", "pass TestOne", "pass")
		if ParseTestJSON(r).Passed() {
			t.Fatalf("parent PASS hid child %s", result)
		}
		_, err := BindCollectorEvidence(Observation{CaptureID: "rejected-" + result, Source: SourceRealEntry, ObservedAt: testNow().Format(time.RFC3339Nano), Host: "host", OS: "windows", Entry: "e", Version: "v", RunID: "r", ArtifactPath: "raw", SHA256: hashForTest([]byte(result)), Exit: 0, Test: "TestOne/child"}, []byte(result), r)
		if !errors.Is(err, ErrFailed) {
			t.Fatalf("child %s accepted: %v", result, err)
		}
	}
	for _, events := range [][]string{
		{"start", "run TestParent/child/leaf", "pass TestParent/child/leaf", "pass TestParent", "pass"},
		{"start", "run TestParent", "run TestParent", "pass TestParent", "pass"},
		{"start", "run TestParent", "run TestParent/child", "pass TestParent/child", "pass"},
	} {
		if ParseTestJSON(goEvents(t, events...)).Passed() {
			t.Fatalf("invalid hierarchy accepted: %v", events)
		}
	}
}

type noTrust struct{}

func (noTrust) VerifySource(Observation, []byte, []byte) bool { return false }

type acceptTrust struct{}

func (acceptTrust) VerifySource(o Observation, raw, testRaw []byte) bool {
	return o.Host == "collector-host" && len(raw) > 0 && len(testRaw) > 0
}

// 无 verify 授权、只伪造 PASS JSON、或不可读原件都无法取得 Evidence；测试受权实例仅核对规则。
func TestLedgerRejectsWorkerForgedObservation(t *testing.T) {
	ev, req := fixtureEvidence(t)
	// 未注入 SourceVerifier（nil）一律拒绝，哪怕结构合法。
	if err := CheckEvidence(ev, req, nil, testNow(), time.Hour); err == nil {
		t.Fatal("CheckEvidence passed with nil SourceVerifier")
	}
	if err := CheckEvidence(ev, req, noTrust{}, testNow(), time.Hour); err == nil {
		t.Fatal("CheckEvidence passed when SourceVerifier returns false")
	}
	if err := CheckEvidence(ev, req, acceptTrust{}, testNow(), time.Hour); err != nil {
		t.Fatal(err)
	}
	// 攻击者连 EnvDigest 也置空绕过 env 校验：仍必须因 EnvDigest 为空拒绝。
	r2 := req
	r2.EnvDigest = ""
	if err := CheckEvidence(ev, r2, acceptTrust{}, testNow(), time.Hour); err == nil {
		t.Fatal("evidence accepted when EnvDigest empty")
	}
	// 伪造文本并同时重算 SHA256 以绕过 hash 检查：仍因 TestSHA256 与树不一致被拒绝。
	forged := []byte("worker output claims observation.json was authorized\n")
	f2 := ev
	f2.Raw = forged
	f2.Obs.SHA256 = hashForTest(forged)
	f2.Tests = forged
	f2.Obs.TestSHA256 = hashForTest(forged)
	if err := CheckEvidence(f2, req, acceptTrust{}, testNow(), time.Hour); err == nil {
		t.Fatal("forged raw and fake tree with recomputed hashes accepted")
	}
	// 1) 篡改原件字节但不改 SHA256：哈希核对必须拒绝。
	ev.Raw = forged
	if err := CheckEvidence(ev, req, acceptTrust{}, testNow(), time.Hour); err == nil {
		t.Fatal("tampered artifact bytes accepted under original hash")
	}
	// 2) 攻击者伪造另一份不含目标测试的 PASS 树并同步改 TestSHA256：TestName 与绑定测试树不一致仍拒绝。
	ev, _ = fixtureEvidence(t)
	otherTree := goEvents(t, "start", "run TestOther", "pass TestOther", "pass")
	ev.Tests = otherTree
	ev.Obs.TestSHA256 = hashForTest(otherTree)
	if err := CheckEvidence(ev, req, acceptTrust{}, testNow(), time.Hour); err == nil {
		t.Fatal("substituted PASS tree for unrelated test accepted")
	}
	// 3) 只伪造 artifact 字节和 Observation 但 SourceVerifier 拒绝来源：即使测试树真实通过也不能判 PASS。
	ev, _ = fixtureEvidence(t)
	ev.Raw = forged
	ev.Obs.SHA256 = hashForTest(forged)
	if err := CheckEvidence(ev, req, noTrust{}, testNow(), time.Hour); err == nil {
		t.Fatal("artifact rejected by source verifier was accepted")
	}
	// 3) 恢复原原件，仅篡改 Observation.Test 指向树中不存在的测试名：拒绝。
	ev, _ = fixtureEvidence(t)
	ev.Obs.Test = "TestOne/not-in-tree"
	if err := CheckEvidence(ev, req, acceptTrust{}, testNow(), time.Hour); err == nil {
		t.Fatal("Observation.Test not present in tree was accepted")
	}
	// 4) 用其它全 PASS 测试名 TestSomethingElse 伪造 m1.real-entry，绕过四家子测试：规范 TestName 检查拒绝。
	other := goEvents(t, "start", "run TestSomethingElse", "pass TestSomethingElse", "pass")
	fakeObs := Observation{CaptureID: "fake", Source: SourceRealEntry, ObservedAt: testNow().Format(time.RFC3339Nano), Host: "collector-host", OS: "windows", Entry: "real-entry", Version: "v", RunID: "r", ArtifactPath: "raw", SHA256: hashForTest([]byte("raw")), EnvDigest: hashForTest([]byte("env")), Exit: 0, Test: "TestSomethingElse"}
	fakeEv, err := BindCollectorEvidence(fakeObs, []byte("raw"), other)
	if err != nil {
		t.Fatal(err)
	}
	fakeReq := req
	fakeReq.TestName = "TestSomethingElse"
	fakeReq.EnvDigest = fakeObs.EnvDigest
	if err := CheckEvidence(fakeEv, fakeReq, acceptTrust{}, testNow(), time.Hour); err == nil {
		t.Fatal("m1.real-entry accepted an unrelated test name instead of four required entry subtests")
	}
	// 独立实例的受权记录文件才可被 CheckCase 接受；下面的无权限原型不被接受。
	// 自身结构校验不是来源；外部来源验签必须返回 false 且产品门须无注入。
	dir := t.TempDir()
	artifact := filepath.Join(dir, "obs.raw")
	if err := os.WriteFile(artifact, forged, 0o600); err != nil {
		t.Fatal(err)
	}
	obs := Observation{CaptureID: "worker", Source: SourceRealEntry, ObservedAt: testNow().Format(time.RFC3339Nano), Host: "collector-host", OS: "windows", Entry: "real-entry", Version: "go1.27.3", RunID: "r", ArtifactPath: "obs.raw", SHA256: hashForTest(forged), Exit: 0, Test: "TestOne/child"}
	c := Case{ID: "m1.real-entry", Stage: "m1", OS: "windows", Kind: SourceRealEntry, State: "PASS", EvidenceRef: "worker", TestName: obs.Test}
	ledger := Ledger{Cases: []Case{c}, Observations: []Observation{obs}}
	s := NewCollectorState(dir, noTrust{})
	result, err := s.CheckCase(c, ledger, testNow(), time.Hour)
	if err == nil || result.Obs.CaptureID != "" {
		t.Fatalf("unauthorized source passed: %+v %v", result, err)
	}
	// 真实验真结果需由受权端注入，而非仅靠 JSON 同名原件；以下路径另由包内受权验证器检查。
	if _, err := os.Stat(filepath.Join(dir, "trusted")); !os.IsNotExist(err) {
		t.Fatalf("unexpected privileged upload: %v", err)
	}
}

// 复制其它 Run 的原件和哈希、CaseID/测试错配、外层文件越界都无法绕过 CheckCase 的绑定检查。
func TestLedgerRejectsCopiedEvidenceForWrongRun(t *testing.T) {
	ev, req := fixtureEvidence(t)
	if err := CheckEvidence(ev, req, acceptTrust{}, testNow(), time.Hour); err != nil {
		t.Fatal(err)
	}
	req.RunID = "different-run"
	if err := CheckEvidence(ev, req, acceptTrust{}, testNow(), time.Hour); err == nil {
		t.Fatal("copied evidence accepted for wrong run")
	}
	req.RunID = ev.Obs.RunID
	req.TestName = "TestOne/other"
	if err := CheckEvidence(ev, req, acceptTrust{}, testNow(), time.Hour); err == nil {
		t.Fatal("accepted unrelated required test")
	}
	if _, err := BindCollectorEvidence(ev.Obs, ev.Raw, goEvents(t, "start", "run TestParent", "pass TestParent", "pass")); err == nil {
		t.Fatal("accepted mismatching actual tree")
	}
}
