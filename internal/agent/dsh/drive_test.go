package dsh

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
)

var (
	fakeExe  string
	fakeRoot string
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "coagents-fake-dsh-*")
	if err != nil {
		panic(err)
	}
	fakeRoot = dir
	fakeExe = filepath.Join(dir, "fake-dsh.exe")
	cmd := exec.Command("go", "build", "-o", fakeExe, "./testdata/fakecli")
	if out, err := cmd.CombinedOutput(); err != nil {
		_, _ = os.Stderr.WriteString("build fake dsh failed: " + err.Error() + "\n" + string(out) + "\n")
		_ = os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func fakeCLIPath(t *testing.T) string {
	t.Helper()
	return fakeExe
}

func realHelpFixtures(t *testing.T) (top, headless string) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	top = filepath.Join(wd, "testdata", "help.txt")
	headless = filepath.Join(wd, "testdata", "headless-help.txt")
	return top, headless
}

func newFakeEnv(t *testing.T, mode string) map[string]string {
	t.Helper()
	top, headless := realHelpFixtures(t)
	return map[string]string{
		"COAGENTS_FAKE_DSH_MODE":          mode,
		"COAGENTS_FAKE_DSH_RECORD":        t.TempDir(),
		"COAGENTS_FAKE_DSH_HELP":          top,
		"COAGENTS_FAKE_DSH_HEADLESS_HELP": headless,
	}
}

func applyEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for k, v := range env {
		t.Setenv(k, v)
	}
}

func readRecordedCalls(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".txt") {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		out = append(out, string(b))
	}
	return out
}

// runArgvCalls 过滤出真正的 headless 运行调用（排除 Probe 的 --version/--help）。
func runArgvCalls(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	for _, c := range readRecordedCalls(t, dir) {
		if strings.Contains(c, "--profile\x00headless") && !strings.Contains(c, "--help") {
			out = append(out, c)
		}
	}
	return out
}

func TestNativeEntryAndCompatibilityDistinct(t *testing.T) {
	exe := fakeCLIPath(t)
	top, headless := realHelpFixtures(t)

	// 1. Installed entry, version + help readable, but no VerifiedManifest -> not available.
	env := map[string]string{
		"COAGENTS_FAKE_DSH_HELP":          top,
		"COAGENTS_FAKE_DSH_HEADLESS_HELP": headless,
	}
	applyEnv(t, env)
	d := NewDriver(Config{EntryPath: exe})
	p, err := d.Probe(context.Background(), agent.ProbeRequest{Path: exe})
	if err != nil {
		t.Fatalf("Probe error: %v", err)
	}
	if !p.Found || p.Version != "0.3.0-rc.4" {
		t.Fatalf("expected Found=true Version=0.3.0-rc.4, got Found=%v Version=%q", p.Found, p.Version)
	}
	if p.Status == agent.AgentAvailable || p.Classify() == agent.AgentAvailable {
		t.Fatalf("installed help-only probe must not be available: %+v", p)
	}
	if p.Status != agent.AgentPendingDriver && p.Classify() != agent.AgentPendingDriver {
		t.Fatalf("expected pending-driver for uncalibrated install, got Status=%q Classify=%q Err=%q", p.Status, p.Classify(), p.Err)
	}
	if p.Caps.ModelOverride || p.Caps.OutputSchema || p.Caps.Sandbox || p.Caps.IntermediateAsk {
		t.Fatalf("unexpected Caps from help alone: %+v", p.Caps)
	}
	if !p.Caps.JSONStream || !p.Caps.Resume {
		t.Fatalf("expected JSONStream/Resume true from help: %+v", p.Caps)
	}
	var kinds []string
	for _, e := range p.Entries {
		kinds = append(kinds, e.Kind)
		if !e.Compatible {
			t.Fatalf("expected compatible entry for real help fixture: %+v", e)
		}
	}
	joined := strings.Join(kinds, ",")
	if !strings.Contains(joined, "cli") || !strings.Contains(joined, "native-dsh") {
		t.Fatalf("expected cli and native-dsh EntryInfo, got %v", kinds)
	}

	// 2. I8：缺 --json 或 --session-id 是 §7.2 能力降级，不是入口 broken。
	tmpHelp := filepath.Join(t.TempDir(), "reduced-help.txt")
	if err := os.WriteFile(tmpHelp, []byte("Usage: dsh --profile headless\n  --approval-policy <policy>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	applyEnv(t, map[string]string{"COAGENTS_FAKE_DSH_HEADLESS_HELP": tmpHelp})
	d2 := NewDriver(Config{EntryPath: exe})
	p2, err := d2.Probe(context.Background(), agent.ProbeRequest{Path: exe})
	if err != nil {
		t.Fatalf("Probe 2 error: %v", err)
	}
	if p2.Caps.JSONStream || p2.Caps.Resume {
		t.Fatalf("expected JSONStream/Resume false on missing flags, got %+v", p2.Caps)
	}
	for _, e := range p2.Entries {
		if e.Kind == "native-dsh" && (!e.Compatible || len(e.Missing) != 0) {
			t.Fatalf("missing optional caps should still be Compatible entry without Required Missing, got %+v", e)
		}
	}
	if p2.Classify() != agent.AgentPendingDriver || p2.Status == agent.AgentBroken {
		t.Fatalf("missing --json/--session-id should be pending-driver not broken: Status=%q Classify=%q Err=%q", p2.Status, p2.Classify(), p2.Err)
	}

	// Run resume on entry without --session-id must reject with ErrResumeUnsupported.
	resNoResume, errNoResume := d2.Run(context.Background(), agent.Request{
		SessionID: "s1", Cwd: t.TempDir(), Prompt: "hi", Approval: "never",
	}, nil)
	if errNoResume == nil || resNoResume.Err == nil || !errors.Is(errNoResume, ErrResumeUnsupported) {
		t.Fatalf("expected ErrResumeUnsupported when Caps.Resume=false, got err=%v res=%+v", errNoResume, resNoResume)
	}

	// Run with JSONStream=false downgrades per §7.2: no --json flag, plain stdout becomes Final.
	t.Setenv("COAGENTS_FAKE_DSH_PLAIN", "1")
	plainRec := t.TempDir()
	t.Setenv("COAGENTS_FAKE_DSH_RECORD", plainRec)
	resPlain, errPlain := d2.Run(context.Background(), agent.Request{
		Cwd: t.TempDir(), Prompt: "hi", Approval: "never",
	}, nil)
	if errPlain != nil || resPlain.Err != nil {
		t.Fatalf("JSONStream=false fallback failed: err=%v res.Err=%v", errPlain, resPlain.Err)
	}
	if strings.TrimSpace(resPlain.Final) != "plain final answer" {
		t.Fatalf("expected plain stdout in Final, got %q", resPlain.Final)
	}
	for _, c := range runArgvCalls(t, plainRec) {
		if strings.Contains(c, "--json") {
			t.Fatalf("must not pass --json when Caps.JSONStream=false: %s", c)
		}
	}
	t.Setenv("COAGENTS_FAKE_DSH_PLAIN", "0")
	applyEnv(t, map[string]string{"COAGENTS_FAKE_DSH_HEADLESS_HELP": headless})

	// 3. VerifiedManifest required for available, and mismatched manifest marks broken.
	m := validTestManifest(t, exe)
	d3 := NewDriver(Config{EntryPath: exe, VerifiedManifest: &m})
	p3, err := d3.Probe(context.Background(), agent.ProbeRequest{Path: exe})
	if err != nil {
		t.Fatalf("Probe with non-certified manifest err: %v", err)
	}
	if p3.Status == agent.AgentAvailable || p3.Classify() == agent.AgentAvailable {
		t.Fatalf("manifest without CertifiedAvailable proof must not yield available: %+v", p3)
	}
	// 非 CertifiedAvailable 清单注入时也拒绝 Run 执行模型任务（I5）。
	resM, errM := d3.Run(context.Background(), agent.Request{
		Cwd: t.TempDir(), Prompt: "run", Approval: "never",
	}, nil)
	if errM == nil || resM.Err == nil {
		t.Fatal("Run must refuse non-certified VerifiedManifest")
	}
	// manifest Version 不匹配时 Probe broken，Run 也拒绝。
	mVerBad := m
	mVerBad.Version = "9.9.9"
	dVerBad := NewDriver(Config{EntryPath: exe, VerifiedManifest: &mVerBad})
	pVerBad, err := dVerBad.Probe(context.Background(), agent.ProbeRequest{Path: exe})
	if err != nil || pVerBad.Status != agent.AgentBroken {
		t.Fatalf("version mismatch manifest should be broken: %+v err=%v", pVerBad, err)
	}
	resVB, _ := dVerBad.Run(context.Background(), agent.Request{
		Cwd: t.TempDir(), Prompt: "run", Approval: "never",
	}, nil)
	if resVB.Err == nil {
		t.Fatal("Run must refuse manifest with wrong Version")
	}

	// Mismatched EntryArgv[0] must mark broken and never fall back to ACP.
	mBad := m
	mBad.EntryArgv = []string{filepath.Join(t.TempDir(), "other-dsh.exe")}
	dBad := NewDriver(Config{EntryPath: exe, VerifiedManifest: &mBad})
	pBad, err := dBad.Probe(context.Background(), agent.ProbeRequest{Path: exe})
	if err != nil {
		t.Fatalf("Probe Bad error: %v", err)
	}
	if pBad.RuntimeOK || pBad.Status != agent.AgentBroken {
		t.Fatalf("mismatched manifest entry should be broken with RuntimeOK=false: %+v", pBad)
	}

	// 4. Probe on a nonexistent path never falls back to ACP or any other command.
	otherMarker := filepath.Join(t.TempDir(), "acp-called.txt")
	t.Setenv("ACP_MARKER_FILE", otherMarker)
	dMissing := NewDriver(Config{EntryPath: filepath.Join(t.TempDir(), "definitely-missing-dsh.exe")})
	pm, err := dMissing.Probe(context.Background(), agent.ProbeRequest{Path: filepath.Join(t.TempDir(), "definitely-missing-dsh.exe")})
	if err != nil {
		t.Fatalf("missing probe should report observation without hard error: %v", err)
	}
	if pm.Found {
		t.Fatalf("missing entry reported Found=true: %+v", pm)
	}
	if _, err := os.Stat(otherMarker); !os.IsNotExist(err) {
		t.Fatal("native failure must not invoke any ACP bridge")
	}
}

func validTestManifest(t *testing.T, exe string) calibration.Manifest {
	t.Helper()
	return calibration.Manifest{
		Driver:     "dsh",
		Tool:       "deepseek-harness",
		Version:    "0.3.0-rc.4",
		OS:         "windows",
		Arch:       "amd64",
		EntryArgv:  []string{exe},
		CapturedAt: time.Now(),
	}
}

func TestNativeUnknownDoesNotSupportOverride(t *testing.T) {
	exe := fakeCLIPath(t)
	rec := t.TempDir()
	env := newFakeEnv(t, "events")
	env["COAGENTS_FAKE_DSH_RECORD"] = rec
	env["COAGENTS_FAKE_DSH_LARGE"] = "0"
	applyEnv(t, env)

	d := NewDriver(Config{EntryPath: exe})
	cwd := t.TempDir()
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: cwd, Prompt: "hi", Model: "some-model",
		Approval: "never",
	}, nil)
	if err == nil && res.Err == nil {
		t.Fatal("expected model override unsupported error")
	}
	// Run 在缓存未命中时先只读 Probe（允许 --version/--help 调用），但绝不发起 headless 模型运行。
	runCalls := runArgvCalls(t, rec)
	if len(runCalls) != 0 {
		t.Fatalf("unsupported model override must not start headless run, got %v", runCalls)
	}
	for _, c := range readRecordedCalls(t, rec) {
		if strings.Contains(c, "some-model") || strings.Contains(c, "--model") {
			t.Fatalf("must not send --model to CLI: %s", c)
		}
	}
	if !strings.Contains(errText(err, res), "model") {
		t.Fatalf("expected explicit model unsupported reason, got err=%v res.Err=%v", err, res.Err)
	}

	// Schema must not emit --output-schema; it degrades via prompt stdin and preserves original Final.
	res2, err2 := d.Run(context.Background(), agent.Request{
		Cwd: cwd, Prompt: "give json", Schema: []byte(`{"type":"object"}`),
		Approval: "never",
	}, nil)
	if err2 != nil || res2.Err != nil {
		t.Fatalf("schema prompt fallback should run: err=%v res.Err=%v", err2, res2.Err)
	}
	if res2.Final != "done!" {
		t.Fatalf("Result.Final must be entry output, got %q", res2.Final)
	}
	runCalls = runArgvCalls(t, rec)
	if len(runCalls) != 1 {
		t.Fatalf("expected one headless run call, got %v", runCalls)
	}
	if strings.Contains(runCalls[0], "--output-schema") || strings.Contains(runCalls[0], "--model") {
		t.Fatalf("guessed flags leaked into argv: %s", runCalls[0])
	}
	stdinData := readStdinRecords(t, rec)
	if len(stdinData) != 1 || !strings.Contains(stdinData[0], "give json") || !strings.Contains(stdinData[0], `{"type":"object"}`) {
		t.Fatalf("expected schema prompt fallback delivered via stdin, got %q", stdinData)
	}
}

func readStdinRecords(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".stdin") {
			b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
			out = append(out, string(b))
		}
	}
	return out
}

func errText(err error, res agent.Result) string {
	if err != nil {
		return err.Error()
	}
	if res.Err != nil {
		return res.Err.Error()
	}
	return ""
}

func TestNativeEventsFinalExit(t *testing.T) {
	exe := fakeCLIPath(t)
	env := newFakeEnv(t, "events")
	env["COAGENTS_FAKE_DSH_LARGE"] = "1"
	applyEnv(t, env)
	d := NewDriver(Config{EntryPath: exe})
	ch := make(chan agent.Event, 256)
	res, _, runErr := d.RunWithFacts(context.Background(), agent.Request{
		Cwd: t.TempDir(), Prompt: "go", Approval: "never",
	}, ch)
	_ = runErr
	if runErr != nil || res.Err != nil {
		t.Fatalf("Run failed: err=%v res.Err=%v", runErr, res.Err)
	}
	close(ch)
	var evs []agent.Event
	for e := range ch {
		evs = append(evs, e)
	}
	// Required sequence kinds in order: session, status, text(big), thinking, tool_call, tool_result, text, plan, error, (raw line), final
	var kinds []agent.EventKind
	for _, e := range evs {
		kinds = append(kinds, e.Kind)
	}
	wantSeq := []agent.EventKind{
		agent.EventSession, agent.EventStatus, agent.EventText, agent.EventThinking,
		agent.EventToolCall, agent.EventToolResult, agent.EventText, agent.EventPlan,
		agent.EventError, agent.EventText, agent.EventFinal,
	}
	if len(kinds) != len(wantSeq) {
		t.Fatalf("event kinds count=%d want=%d: %v", len(kinds), len(wantSeq), kinds)
	}
	for i := range wantSeq {
		if kinds[i] != wantSeq[i] {
			t.Fatalf("kind[%d]=%q want %q (all=%v)", i, kinds[i], wantSeq[i], kinds)
		}
	}
	if len(evs[2].Text) < 200000 { // 70000 个「长」 UTF-8 = 210000 bytes
		t.Fatalf("large event was truncated: len=%d", len(evs[2].Text))
	}
	// I2：真实 tool_call.input / tool_result.result 字段解析。
	if evs[4].Tool != "bash" || evs[4].Text != `{"command":"go test"}` || !strings.Contains(string(evs[4].Data), `"callId":"c1"`) {
		t.Fatalf("tool_call event mapping wrong: %+v", evs[4])
	}
	if evs[5].Text != "ok" || !strings.Contains(string(evs[5].Data), `"callId":"c1"`) {
		t.Fatalf("tool_result event mapping wrong: %+v", evs[5])
	}
	for _, e := range evs {
		if e.Kind == agent.EventText && e.Truncated != (len(e.Text) == 5) {
			t.Fatalf("unexpected Truncated propagation: %+v", e)
		}
	}
	if res.Final != "done!" || res.ExitCode != 0 || res.SessionID != "sess-123" {
		t.Fatalf("bad Result: %+v", res)
	}

	// Non-zero exit preserves exit code, Final and Err != nil.
	env["COAGENTS_FAKE_DSH_MODE"] = "exit-nonzero"
	applyEnv(t, env)
	res2, facts2, err2 := d.RunWithFacts(context.Background(), agent.Request{
		Cwd: t.TempDir(), Prompt: "fail", Approval: "never",
	}, nil)
	if res2.ExitCode != 7 {
		t.Fatalf("expected ExitCode=7, got %d (err=%v)", res2.ExitCode, res2.Err)
	}
	if res2.Err == nil {
		t.Fatal("non-zero exit must set Result.Err")
	}
	if res2.Final != "partial answer" {
		t.Fatalf("expected partial final preserved, got %q", res2.Final)
	}
	if !facts2.ClosedOutputs {
		t.Fatalf("clean EOF on non-zero exit should still have ClosedOutputs=true: %+v facts", facts2)
	}
	if err2 != nil {
		t.Fatalf("non-zero process exit reports Result.Err rather than transport error, got err=%v", err2)
	}
}

func TestPromptViaStdinNoInjection(t *testing.T) {
	exe := fakeCLIPath(t)
	rec := t.TempDir()
	env := newFakeEnv(t, "echo-stdin")
	env["COAGENTS_FAKE_DSH_RECORD"] = rec
	applyEnv(t, env)
	d := NewDriver(Config{EntryPath: exe})

	pwnedMarker := filepath.Join(t.TempDir(), "PWNED")
	prompts := []string{
		"-h",
		"--session-id evil",
		"第一行 \"quoted\" & echo PWNED > " + pwnedMarker + "\n第二行 %PATH% & whoami\n末尾 -h",
	}
	for _, p := range prompts {
		res, err := d.Run(context.Background(), agent.Request{
			Cwd: t.TempDir(), Prompt: p, Approval: "never",
		}, nil)
		if err != nil || res.Err != nil || res.ExitCode != 0 {
			t.Fatalf("Run failed for prompt %q: err=%v res=%+v", p, err, res)
		}
		if res.Final != p {
			t.Fatalf("prompt round-trip via stdin mismatch:\nwant %q\ngot  %q", p, res.Final)
		}
	}
	if _, err := os.Stat(pwnedMarker); !os.IsNotExist(err) {
		t.Fatalf("prompt injection executed extra shell command: %v", err)
	}
	stdins := readStdinRecords(t, rec)
	if len(stdins) != len(prompts) {
		t.Fatalf("expected %d stdin records, got %d", len(prompts), len(stdins))
	}
	joined := strings.Join(stdins, "|")
	for _, p := range prompts {
		if !strings.Contains(joined, p) {
			t.Fatalf("exact prompt bytes not delivered to stdin: want %q in %q", p, joined)
		}
	}
}

func TestNativeResumePreservesSessionCwdAndUnknownError(t *testing.T) {
	exe := fakeCLIPath(t)
	rec := t.TempDir()
	env := newFakeEnv(t, "resume-ok")
	env["COAGENTS_FAKE_DSH_RECORD"] = rec
	applyEnv(t, env)
	d := NewDriver(Config{EntryPath: exe})
	cwd := t.TempDir()

	// Cwd empty on resume must refuse rather than silently using another cwd.
	res0, err0 := d.Run(context.Background(), agent.Request{
		SessionID: "sess-old", Prompt: "cont", Approval: "never",
	}, nil)
	if err0 == nil && res0.Err == nil {
		t.Fatal("resume with empty Cwd must fail")
	}

	res, err := d.Run(context.Background(), agent.Request{
		SessionID: "sess-old", Cwd: cwd, Prompt: "cont", Approval: "never",
	}, nil)
	if err != nil || res.Err != nil {
		t.Fatalf("resume failed: err=%v res.Err=%v", err, res.Err)
	}
	calls := runArgvCalls(t, rec)
	if len(calls) == 0 {
		t.Fatalf("no resume invocation recorded")
	}
	last := calls[len(calls)-1]
	if !strings.Contains(last, "cwd="+cwd) {
		t.Fatalf("resume cwd mismatch: %s want cwd=%s", last, cwd)
	}
	if !strings.Contains(last, "--session-id\x00sess-old") {
		t.Fatalf("resume session-id argv mismatch: %s", last)
	}
	// Prompt must not be in argv.
	for _, c := range calls {
		if strings.Contains(c, "cont") {
			t.Fatalf("prompt leaked into argv: %s", c)
		}
	}

	// Plain auth / not found English text with exit 1 is NOT session expired.
	env["COAGENTS_FAKE_DSH_MODE"] = "resume-auth-fail"
	applyEnv(t, env)
	resAuth, _ := d.Run(context.Background(), agent.Request{
		SessionID: "sess-old", Cwd: cwd, Prompt: "cont", Approval: "never",
	}, nil)
	if resAuth.ExitCode != 1 || resAuth.Err == nil {
		t.Fatalf("expected exit 1 error, got %+v", resAuth)
	}
	if resAuth.ErrKind == agent.ErrSessionExpired {
		t.Fatal("must not guess session-expired from English prose text")
	}

	// Only explicit top-level error code + resume + non-zero exit marks ErrSessionExpired.
	env["COAGENTS_FAKE_DSH_MODE"] = "resume-structured-expired"
	applyEnv(t, env)
	resExp, _ := d.Run(context.Background(), agent.Request{
		SessionID: "sess-old", Cwd: cwd, Prompt: "cont", Approval: "never",
	}, nil)
	if resExp.ErrKind != agent.ErrSessionExpired || resExp.Err == nil {
		t.Fatalf("expected ErrSessionExpired on structured session_not_found, got %+v", resExp)
	}

	// I2 negative cases: exit 0, nested error.code, tool_result code, and non-resume all must NOT be session-expired.
	notExpiredCases := []struct {
		mode string
		req  agent.Request
	}{
		{"resume-structured-expired-exit0", agent.Request{SessionID: "sess-old", Cwd: cwd, Prompt: "x", Approval: "never"}},
		{"resume-nested-code", agent.Request{SessionID: "sess-old", Cwd: cwd, Prompt: "x", Approval: "never"}},
		{"resume-tool-code", agent.Request{SessionID: "sess-old", Cwd: cwd, Prompt: "x", Approval: "never"}},
		{"resume-new-session-no-sessionid", agent.Request{Cwd: cwd, Prompt: "x", Approval: "never"}},
	}
	for _, tc := range notExpiredCases {
		env["COAGENTS_FAKE_DSH_MODE"] = tc.mode
		applyEnv(t, env)
		r, _ := d.Run(context.Background(), tc.req, nil)
		if r.ErrKind == agent.ErrSessionExpired {
			t.Fatalf("mode %s must NOT be ErrSessionExpired: %+v", tc.mode, r)
		}
	}

	// I3: error 帧无 code 的 message 必须写入非零退出的 Result.Err（stderr 为空时也不吞原因）。
	env["COAGENTS_FAKE_DSH_MODE"] = "resume-error-msg-no-code"
	applyEnv(t, env)
	rMsg, _ := d.Run(context.Background(), agent.Request{
		SessionID: "sess-old", Cwd: cwd, Prompt: "x", Approval: "never",
	}, nil)
	if rMsg.Err == nil || !strings.Contains(rMsg.Err.Error(), "quota exhausted for this account") {
		t.Fatalf("expected lastErrorMessage in Result.Err, got %+v", rMsg)
	}
}

func TestRunCancelSandboxAndSessionMismatch(t *testing.T) {
	exe := fakeCLIPath(t)
	env := newFakeEnv(t, "hang")
	applyEnv(t, env)
	d := NewDriver(Config{
		EntryPath:       exe,
		PermissionModes: map[string]string{"read-only": "my-verified-readonly"},
	})
	// Sandbox read-only maps to explicit preset; approval ask refuses without process start.
	resAsk, errAsk := d.Run(context.Background(), agent.Request{
		Cwd: t.TempDir(), Prompt: "x", Approval: "ask", Sandbox: "read-only",
	}, nil)
	if errAsk == nil && resAsk.Err == nil {
		t.Fatal("ask without approval channel must refuse")
	}

	// Unknown sandbox policy refuses explicitly.
	resSb, errSb := d.Run(context.Background(), agent.Request{
		Cwd: t.TempDir(), Prompt: "x", Approval: "never", Sandbox: "full",
	}, nil)
	if errSb == nil || resSb.Err == nil {
		t.Fatalf("unmapped sandbox must fail with ErrUnsupportedSandbox, got %+v", resSb)
	}

	// Context cancel reaps process tree and reports conservative StopFacts.
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	start := time.Now()
	resC, facts, errC := d.RunWithFacts(ctx, agent.Request{
		Cwd: t.TempDir(), Prompt: "hang", Approval: "never", Sandbox: "read-only",
	}, nil)
	if time.Since(start) > 15*time.Second {
		t.Fatal("cancel took too long")
	}
	if errC == nil && resC.Err == nil {
		t.Fatal("cancelled run must report error")
	}
	if resC.ErrKind == agent.ErrSessionExpired {
		t.Fatal("cancelled run must not be classified as session-expired")
	}
	if !facts.Requested {
		t.Fatalf("StopFacts.Requested should be true after cancel: %+v", facts)
	}

	// SessionMismatch：resume 时入口返回了另一个 sessionId，必须报错且绝不归类会话过期。
	t.Setenv("COAGENTS_FAKE_DSH_MODE", "resume-session-mismatch")
	resMM, errMM := d.Run(context.Background(), agent.Request{
		SessionID: "sess-old", Cwd: t.TempDir(), Prompt: "cont", Approval: "never", Sandbox: "read-only",
	}, nil)
	if errMM == nil && resMM.Err == nil {
		t.Fatalf("session mismatch must return error, got %+v", resMM)
	}
	if !strings.Contains(errText(errMM, resMM), "sess-DIFFERENT") {
		t.Fatalf("session mismatch error should identify mismatched session: %s", errText(errMM, resMM))
	}
	if resMM.ErrKind == agent.ErrSessionExpired {
		t.Fatalf("session mismatch must NOT be ErrSessionExpired: %+v", resMM)
	}

	// EntryBroken：Probe 已判 broken 的入口缓存在 Run 中必须拒绝继续运行模型。
	mBad := validTestManifest(t, exe)
	mBad.EntryArgv = []string{filepath.Join(t.TempDir(), "other-entry.exe")}
	dBad := NewDriver(Config{EntryPath: exe, VerifiedManifest: &mBad})
	pBad, errBad := dBad.Probe(context.Background(), agent.ProbeRequest{Path: exe})
	if errBad != nil || pBad.Status != agent.AgentBroken {
		t.Fatalf("expected broken probe for mismatched manifest entry: %+v err=%v", pBad, errBad)
	}
	recBefore := t.TempDir()
	t.Setenv("COAGENTS_FAKE_DSH_RECORD", recBefore)
	resBroken, errBroken := dBad.Run(context.Background(), agent.Request{
		Cwd: t.TempDir(), Prompt: "must not run", Approval: "never",
	}, nil)
	if errBroken == nil && resBroken.Err == nil {
		t.Fatal("Run must refuse after broken Probe cache")
	}
	if len(runArgvCalls(t, recBefore)) != 0 {
		t.Fatal("Run on broken cached entry must not launch model process")
	}
}

func TestSessionNotFoundRealShapeStaysFailSafe(t *testing.T) {
	exe := fakeCLIPath(t)
	env := newFakeEnv(t, "resume-real-nocode")
	applyEnv(t, env)
	d := NewDriver(Config{EntryPath: exe})
	res, _ := d.Run(context.Background(), agent.Request{
		SessionID: "sess-old", Cwd: t.TempDir(), Prompt: "cont", Approval: "never",
	}, nil)
	// 0.3.0-rc.4 真实无 code 帧默认不自动冷启（fail-safe），即使 stderr 出现 session_not_found 文字也不匹配。
	if res.Err == nil || res.ExitCode != 1 {
		t.Fatalf("expected exit 1 error for unknown session, got %+v", res)
	}
	if res.ErrKind == agent.ErrSessionExpired {
		t.Fatalf("real 0.3.0-rc.4 code-less prose must NOT be auto-classified as session-expired: %+v", res)
	}

	// 无顶层 code 时即使通过 SessionNotFoundCodes 配置也不匹配（绝不放宽去匹配英文散文）。
	dCfg := NewDriver(Config{EntryPath: exe, SessionNotFoundCodes: map[string]bool{"session_not_found": true}})
	resCfg, _ := dCfg.Run(context.Background(), agent.Request{
		SessionID: "sess-old", Cwd: t.TempDir(), Prompt: "cont", Approval: "never",
	}, nil)
	if resCfg.ErrKind == agent.ErrSessionExpired {
		t.Fatal("SessionNotFoundCodes must only match structured top-level code, never prose")
	}
}

// TestProbeRealDshReadOnly runs only --version and --help against the real local dsh,
// never a model task. Skipped when dsh is not on PATH.
func TestProbeRealDshReadOnly(t *testing.T) {
	if _, err := exec.LookPath("dsh"); err != nil {
		t.Skip("dsh not installed on PATH")
	}
	d := New()
	p, err := d.Probe(context.Background(), agent.ProbeRequest{})
	if err != nil {
		t.Fatalf("real dsh read-only probe err: %v", err)
	}
	if !p.Found || p.Version == "" || versionRe.FindString(p.Version) != p.Version {
		t.Fatalf("expected non-empty semantic version from real dsh, got Found=%v Version=%q Err=%s", p.Found, p.Version, p.Err)
	}
	if p.Status == agent.AgentAvailable {
		t.Fatal("read-only help probe must never report available")
	}
	t.Logf("real dsh Probe: Found=%v Path=%q Version=%q RuntimeOK=%v HandshakeOK=%v Status=%q Classify=%q Caps=%+v Err=%q",
		p.Found, p.Path, p.Version, p.RuntimeOK, p.HandshakeOK, p.Status, p.Classify(), p.Caps, p.Err)
	for _, e := range p.Entries {
		t.Logf("  entry: Kind=%s Version=%s Exec=%q Required=%v Compatible=%v Missing=%v", e.Kind, e.Version, e.Exec, e.Required, e.Compatible, e.Missing)
	}
}
