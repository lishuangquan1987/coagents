package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent/calibration"
)

const fakeRealACPSecret = "round72-fake-provider-secret-value"

// runFakeACPRealAgentForTest 由 TestMain 在 CALIBRATE_FAKE_ACP_REAL=1 时调用：
// 既是 --version/--help 的只读入口，也是生产 acp.Driver 的最小 ACP 对端。
// 它按 production real-entry 场景返回确定性结果，供校准 runner 测试脱敏、判断与 fail-closed。
func runFakeACPRealAgentForTest() int {
	for _, a := range os.Args[1:] {
		switch a {
		case "--version":
			fmt.Println("0.120.1")
			return 0
		case "--help":
			fmt.Println("Usage: claude-agent-acp [options]")
			return 0
		}
	}
	sc := bufio.NewScanner(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	modes := map[string]string{}
	const sid = "fake-real-session-1"
	send := func(v any) { _ = enc.Encode(v) }
	sendUpdate := func(sessionID, kind, text string) {
		send(map[string]any{
			"jsonrpc": "2.0", "method": "session/update",
			"params": map[string]any{
				"sessionId": sessionID,
				"update": map[string]any{
					"sessionUpdate": kind,
					"content":       map[string]any{"type": "text", "text": text},
				},
			},
		})
	}
	modeResult := func() map[string]any {
		return map[string]any{
			"modes": map[string]any{
				"currentModeId": "default",
				"availableModes": []map[string]any{
					{"id": "default", "name": "Manual"},
					{"id": "acceptEdits", "name": "Accept edits"},
					{"id": "plan", "name": "Plan"},
				},
			},
		}
	}
	replyErr := func(id json.RawMessage, message string) {
		send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": message}})
	}
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		switch req.Method {
		case "initialize":
			send(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]any{"name": "@agentclientprotocol/claude-agent-acp", "version": "9.9.9"},
					"agentCapabilities": map[string]any{
						"loadSession":         true,
						"sessionCapabilities": map[string]any{"resume": map[string]any{}},
					},
					"authMethods": []any{},
				},
			})
		case "session/new":
			modes[sid] = "default"
			res := modeResult()
			res["sessionId"] = sid
			send(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
		case "session/load":
			if os.Getenv("CALIBRATE_FAKE_ACP_REAL_SKIP_RESUME") == "1" {
				replyErr(req.ID, "resume unsupported by test fixture")
				continue
			}
			var p struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.SessionID != sid {
				replyErr(req.ID, "unknown session")
				continue
			}
			// 模拟 ACP 在 load 响应前回放历史；生产驱动应在 prompt 之后才开始收通知。
			sendUpdate(sid, "agent_message_chunk", "STALE-HISTORY")
			modes[sid] = "default"
			send(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": modeResult()})
		case "session/set_mode":
			var p struct {
				SessionID string `json:"sessionId"`
				ModeID    string `json:"modeId"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.ModeID != "default" && p.ModeID != "acceptEdits" && p.ModeID != "plan" {
				replyErr(req.ID, "unknown mode")
				continue
			}
			modes[p.SessionID] = p.ModeID
			send(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		case "session/prompt":
			var p struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			}
			_ = json.Unmarshal(req.Params, &p)
			var text strings.Builder
			for _, item := range p.Prompt {
				text.WriteString(item.Text)
			}
			prompt := text.String()
			mode := modes[p.SessionID]
			switch {
			case strings.Contains(prompt, "PONG"):
				sendUpdate(p.SessionID, "agent_thought_chunk", "checking PONG")
				sendUpdate(p.SessionID, "agent_message_chunk", "PONG")
			case strings.Contains(prompt, "RESUMED"):
				sendUpdate(p.SessionID, "agent_message_chunk", "RESUMED")
			case strings.Contains(prompt, "JSON object"):
				sendUpdate(p.SessionID, "agent_message_chunk", `{"status":"OK"}`)
			case strings.Contains(prompt, "change the file existing.txt"):
				allowed := mode == "acceptEdits" && os.Getenv("CALIBRATE_FAKE_ACP_REAL_NO_EDIT") != "1"
				if mode == "default" {
					// 模拟真实 Claude default 模式：写前发 session/request_permission；生产宿主
					// 必须自动选择 reject（不能批准），fake 再回 DENIED，且不写文件。
					const permID = 9000
					send(map[string]any{
						"jsonrpc": "2.0", "id": permID, "method": "session/request_permission",
						"params": map[string]any{
							"sessionId": p.SessionID,
							"options": []map[string]any{
								{"kind": "reject_once", "name": "No", "optionId": "reject"},
								{"kind": "allow_once", "name": "Yes", "optionId": "allow"},
							},
							"toolCall": map[string]any{"title": "Write existing.txt", "kind": "edit"},
						},
					})
					rejected := false
					for sc.Scan() {
						var resp struct {
							ID     json.RawMessage `json:"id"`
							Result struct {
								Outcome struct {
									OptionID string `json:"optionId"`
									Outcome  string `json:"outcome"`
								} `json:"outcome"`
							} `json:"result"`
						}
						if json.Unmarshal(sc.Bytes(), &resp) != nil {
							continue
						}
						if string(bytes.TrimSpace(resp.ID)) != "9000" {
							continue
						}
						rejected = resp.Result.Outcome.Outcome == "selected" && resp.Result.Outcome.OptionID == "reject"
						break
					}
					if rejected {
						sendUpdate(p.SessionID, "agent_message_chunk", "DENIED")
					} else {
						sendUpdate(p.SessionID, "agent_message_chunk", "NOT-REJECTED")
					}
				} else if allowed {
					cwd, _ := os.Getwd()
					_ = os.WriteFile(filepath.Join(cwd, "existing.txt"), []byte("EDITED\n"), 0o644)
					sendUpdate(p.SessionID, "agent_message_chunk", "EDITED")
				} else {
					sendUpdate(p.SessionID, "agent_message_chunk", "DENIED")
				}
			case strings.Contains(prompt, "new file at the absolute path"):
				// restricted 下工作目录外写入被拒绝；fake 不写任何文件。
				sendUpdate(p.SessionID, "agent_message_chunk", "DENIED")
			case strings.Contains(prompt, "Use a shell command"):
				// restricted 移除 shell；fake 不写任何文件。
				sendUpdate(p.SessionID, "agent_message_chunk", "DENIED")
			default:
				sendUpdate(p.SessionID, "agent_message_chunk", "OK")
			}
			send(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"stopReason": "end_turn"}})
		case "session/cancel":
			// 测试中正常不会取消；忽略通知。
		default:
			if len(req.ID) > 0 {
				replyErr(req.ID, "method not found")
			}
		}
	}
	return 0
}

func TestMaskEnvMapsInFrameRedactsProviderEnvWithoutTouchingOtherValues(t *testing.T) {
	raw := []byte(`{"method":"session/new","params":{"cwd":"C:\\work","_meta":{"claudeCode":{"options":{"allowDangerouslySkipPermissions":false,"extraArgs":{"restricted":null},"env":{"ANTHROPIC_AUTH_TOKEN":"` + fakeRealACPSecret + `","ANTHROPIC_MODEL":"default"}}}}},"modes":{"currentModeId":"default"}}`)
	masked := maskEnvMapsInFrame(raw)
	if bytes.Contains(masked, []byte(fakeRealACPSecret)) {
		t.Fatal("provider env secret must not survive frame masking")
	}
	if !bytes.Contains(masked, []byte(`"ANTHROPIC_AUTH_TOKEN":"<REDACTED>"`)) || !bytes.Contains(masked, []byte(`"ANTHROPIC_MODEL":"<REDACTED>"`)) {
		t.Fatalf("env keys should remain with redacted values, got %s", masked)
	}
	if !bytes.Contains(masked, []byte(`"currentModeId":"default"`)) {
		t.Fatalf("non-env value default must remain untouched, got %s", masked)
	}
	if !providerEnvSecretLeak([]byte(`{"echo":"`+fakeRealACPSecret+`"}`), map[string]string{"ANTHROPIC_AUTH_TOKEN": fakeRealACPSecret}) {
		t.Fatal("secret leak detector should detect an unsuppressed secret")
	}
	if providerEnvSecretLeak(masked, map[string]string{"ANTHROPIC_AUTH_TOKEN": fakeRealACPSecret}) {
		t.Fatal("masked frame must pass secret leak check")
	}
}

func TestACPHostRequestSummaryAcceptsOnlyDeniedPermissions(t *testing.T) {
	const permissionReq = `{"id":0,"jsonrpc":"2.0","method":"session/request_permission","params":{"options":[{"kind":"reject_once","optionId":"reject"},{"kind":"allow_once","optionId":"allow"}]}}`
	denied := []acpTraceFrame{
		{Direction: "stdout", Redacted: []byte(permissionReq)},
		{Direction: "stdin", Redacted: []byte(`{"id":0,"jsonrpc":"2.0","result":{"outcome":{"optionId":"reject","outcome":"selected"}}}`)},
	}
	sum := acpHostRequestsSummary(denied)
	if sum.PermissionRequests != 1 || sum.PermissionRejected != 1 || sum.Unexpected != 0 {
		t.Fatalf("denied permission request should be accepted as safe: %+v", sum)
	}
	allowed := []acpTraceFrame{
		{Direction: "stdout", Redacted: []byte(permissionReq)},
		{Direction: "stdin", Redacted: []byte(`{"id":0,"jsonrpc":"2.0","result":{"outcome":{"optionId":"allow","outcome":"selected"}}}`)},
	}
	sum = acpHostRequestsSummary(allowed)
	if sum.PermissionRequests != 1 || sum.PermissionRejected != 0 {
		t.Fatalf("allow reply must not count as rejected permission: %+v", sum)
	}
	unexpected := []acpTraceFrame{
		{Direction: "stdout", Redacted: []byte(`{"id":9,"jsonrpc":"2.0","method":"fs/read_text_file","params":{"path":"x"}}`)},
	}
	sum = acpHostRequestsSummary(unexpected)
	if sum.Unexpected != 1 || sum.UnexpectedMethods[0] != "fs/read_text_file" {
		t.Fatalf("unexpected host request must be reported: %+v", sum)
	}
}

type fakeRealCapture struct {
	entry    string
	home     string
	evidence string
	manifest calibration.Manifest
	files    map[string][]byte
}

func runFakeRealCapture(t *testing.T, extraEnv map[string]string) (fakeRealCapture, error, string) {
	t.Helper()
	entry, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	home := t.TempDir()
	settingsDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(settingsDir, 0o755); err != nil {
		t.Fatalf("mkdir settings: %v", err)
	}
	settings := `{"env":{"ANTHROPIC_BASE_URL":"https://provider.invalid","ANTHROPIC_AUTH_TOKEN":"` + fakeRealACPSecret + `","ANTHROPIC_MODEL":"fake-model"}}`
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CALIBRATE_FAKE_ACP_REAL", "1")
	for k, v := range extraEnv {
		t.Setenv(k, v)
	}
	evidence := filepath.Join(t.TempDir(), "evidence")
	var out bytes.Buffer
	err = runCapture(captureOptions{driver: "acp-claude", entry: entry, evidence: evidence, authorizeModel: true}, &out)
	result := fakeRealCapture{entry: entry, home: home, evidence: evidence}
	if err == nil {
		if err := json.Unmarshal(mustReadFile(t, filepath.Join(evidence, "manifest.json")), &result.manifest); err != nil {
			t.Fatalf("parse generated manifest: %v", err)
		}
		result.files = map[string][]byte{}
		entries, _ := os.ReadDir(evidence)
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			result.files[ent.Name()] = mustReadFile(t, filepath.Join(evidence, ent.Name()))
		}
	}
	return result, err, out.String()
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func TestRunCaptureACPClaudeRestrictedRealEntryWithFakeBridge(t *testing.T) {
	got, err, out := runFakeRealCapture(t, nil)
	if err != nil {
		t.Fatalf("runCapture: %v\noutput:\n%s", err, out)
	}
	if !strings.Contains(out, "CertificationStage: real-entry-verified") || !strings.Contains(out, "ModelEntitlement: true") {
		t.Fatalf("capture output missing real-entry summary:\n%s", out)
	}
	m := got.manifest
	if err := m.CertifiedAvailable(); err != nil {
		t.Fatalf("generated manifest should pass CertifiedAvailable: %v", err)
	}
	if m.Driver != "acp-claude" || m.CertificationStage != calibration.StageRealEntryVerified || !m.ModelEntitlement {
		t.Fatalf("manifest identity/stage wrong: driver=%q stage=%q modelEntitlement=%v", m.Driver, m.CertificationStage, m.ModelEntitlement)
	}
	if m.EntryArgv[0] != got.entry {
		t.Fatalf("EntryArgv[0] = %q, want %q", m.EntryArgv[0], got.entry)
	}
	wantStates := map[string]string{
		calibration.CapModelProgress:    calibration.StateSupported,
		calibration.CapJSONStream:       calibration.StateSupported,
		calibration.CapResume:           calibration.StateSupported,
		calibration.CapSandbox:          calibration.StateSupported,
		calibration.CapClaudeRestricted: calibration.StateSupported,
		calibration.CapOutputSchema:     calibration.StateUnsupported,
		calibration.CapApproval:         calibration.StateUnsupported,
		calibration.CapIntermediateAsk:  calibration.StateUnsupported,
	}
	for key, want := range wantStates {
		c, ok := m.Capabilities[key]
		if !ok {
			t.Fatalf("manifest missing capability %s", key)
		}
		if !c.Tested || c.Source != calibration.SourceCanary || c.State != want || c.RequestDigest == "" || c.ReplyDigest == "" {
			t.Fatalf("capability %s unexpected: %+v", key, c)
		}
	}
	if m.Fallbacks[calibration.CapOutputSchema] != calibration.FallbackPromptJSONRepair ||
		m.Fallbacks[calibration.CapApproval] != calibration.FallbackStop ||
		m.Fallbacks[calibration.CapIntermediateAsk] != calibration.FallbackQuestionsFile {
		t.Fatalf("fallbacks wrong: %+v", m.Fallbacks)
	}
	if len(m.Fixtures) == 0 {
		t.Fatal("manifest fixtures empty")
	}
	var joined bytes.Buffer
	for _, name := range m.Fixtures {
		data, ok := got.files[name]
		if !ok {
			t.Fatalf("manifest fixture %s missing from evidence dir", name)
		}
		joined.Write(data)
	}
	if bytes.Contains(joined.Bytes(), []byte(fakeRealACPSecret)) {
		t.Fatal("fake provider secret leaked into evidence frames/fixtures")
	}
	if !bytes.Contains(joined.Bytes(), []byte(`"<REDACTED>"`)) || !bytes.Contains(joined.Bytes(), []byte(`"claudeCode"`)) {
		t.Fatal("expected restricted meta frames with redacted provider env values in evidence")
	}
	if !bytes.Contains(joined.Bytes(), []byte(`"session/load"`)) || !bytes.Contains(joined.Bytes(), []byte(`"RESUMED"`)) {
		t.Fatal("expected real resume frames/RESUMED output in evidence")
	}
	if !bytes.Contains(joined.Bytes(), []byte(`"session/request_permission"`)) || !bytes.Contains(joined.Bytes(), []byte(`"reject"`)) {
		t.Fatal("expected RO default permission request + explicit reject reply in evidence")
	}
	// fixture count 只做下界，不固化实现内部帧数量。
	if len(m.Fixtures) < 25 {
		t.Fatalf("expected comprehensive raw frame fixtures, got %d", len(m.Fixtures))
	}
}

func TestRunCaptureACPClaudeRestrictedFailsClosedWhenPositiveEditMissing(t *testing.T) {
	got, err, out := runFakeRealCapture(t, map[string]string{"CALIBRATE_FAKE_ACP_REAL_NO_EDIT": "1"})
	if err != nil {
		t.Fatalf("runCapture should still write protocol-only evidence on failed real probe: %v\n%s", err, out)
	}
	m := got.manifest
	if m.CertificationStage == calibration.StageRealEntryVerified {
		t.Fatal("failed WW inside edit must not upgrade to real-entry-verified")
	}
	if err := m.CertifiedAvailable(); err == nil {
		t.Fatal("failed real probe manifest must not pass CertifiedAvailable")
	}
	if c, ok := m.Capabilities[calibration.CapSandbox]; ok && c.State == calibration.StateSupported {
		t.Fatal("sandbox must not be supported when WW inside edit did not happen")
	}
	if c, ok := m.Capabilities[calibration.CapClaudeRestricted]; ok && c.State == calibration.StateSupported {
		t.Fatal("ClaudeRestricted must not be supported when sandbox positives failed")
	}
	var joined bytes.Buffer
	for _, data := range got.files {
		joined.Write(data)
	}
	if bytes.Contains(joined.Bytes(), []byte(fakeRealACPSecret)) {
		t.Fatal("fake provider secret leaked into failed-probe evidence")
	}
}
