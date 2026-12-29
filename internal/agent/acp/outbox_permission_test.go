package acp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/outboxroot"
)

func outboxTestRequest(repo, member, sessionID string) agent.Request {
	return agent.Request{
		SessionID: sessionID, Cwd: repo, MemberID: member,
		Role:    agent.RoleSpec{Prompt: "ROLE-ONLY", Sandbox: "read-only", Approval: "never", Owns: []string{"outbox/spec.md"}},
		Sandbox: agent.SandboxPolicy("read-only"), Approval: agent.ApprovalPolicy("never"),
		Prompt: "TASK-ONLY",
	}
}

func decodeLogString(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("decode log string: %v raw=%s", err, raw)
	}
	return s
}

func outboxWireParams(t *testing.T, recs []logRecord, method string) map[string]json.RawMessage {
	t.Helper()
	for _, r := range recs {
		var m string
		if json.Unmarshal(r.Obj["method"], &m) == nil && m == method {
			return paramsMap(r.Obj["params"])
		}
	}
	t.Fatalf("wire log missing method %q", method)
	return nil
}

func outboxPermResult(t *testing.T, recs []logRecord, tag string) string {
	t.Helper()
	for _, r := range recs {
		if r.Tag == tag {
			return string(r.Raw)
		}
	}
	t.Fatalf("wire log missing permission result tag %q", tag)
	return ""
}

func TestReadOnlyOutboxPermissionAllowsOnlyWhitelistedOutboxEdits(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "claude")
	repo := t.TempDir()
	const member = "analyst.analyst"
	allowed := filepath.Join(repo, ".coagents", "outbox", member, "spec.md")
	denied := filepath.Join(repo, "escape.txt")
	t.Setenv("GO_ACP_OUTBOX_ALLOWED", allowed)
	t.Setenv("GO_ACP_OUTBOX_DENIED", denied)
	t.Setenv("GO_ACP_OUTBOX_PREFIX", "ob")
	logPath := filepath.Join(t.TempDir(), "wire.jsonl")
	d := newHelperDriver(t, "outbox-perm", logPath, func(c *Config) {
		c.ModeSandbox = true
		c.ClaudeRestricted = true
		c.ReadOnlyOutboxRoot = true
	})
	res, err := d.Run(context.Background(), outboxTestRequest(repo, member, ""), nil)
	if err != nil || res.Err != nil {
		t.Fatalf("outbox-permission Run failed: err=%v resErr=%v", err, res.Err)
	}
	recs := readLogRecords(t, logPath)
	// 1) 白名单内 outbox 文件：仅 allow_once（allow-1）；越界仓库文件：reject-1。
	allowedResult := outboxPermResult(t, recs, "OUTBOX-PERM-RESULT-ob-1")
	if !strings.Contains(allowedResult, `"optionId":"allow-1"`) || !strings.Contains(allowedResult, `"outcome":"selected"`) {
		t.Fatalf("whitelisted outbox edit should be allow_once: %s", allowedResult)
	}
	deniedResult := outboxPermResult(t, recs, "OUTBOX-PERM-RESULT-ob-2")
	if strings.Contains(deniedResult, "allow-1") || !strings.Contains(deniedResult, `"optionId":"reject-1"`) {
		t.Fatalf("non-whitelisted repo write must be rejected: %s", deniedResult)
	}
	// 2) cwd 仍是仓库根（不是 outbox），模式仍为只读 default，保留仓库读取能力。
	newParams := outboxWireParams(t, recs, "session/new")
	if got := decodeLogString(t, newParams["cwd"]); !strings.EqualFold(filepath.Clean(got), filepath.Clean(repo)) {
		t.Fatalf("session/new cwd should stay repo root, got %q want %q", got, repo)
	}
	modeParams := outboxWireParams(t, recs, "session/set_mode")
	if got := decodeLogString(t, modeParams["modeId"]); got != "default" {
		t.Fatalf("read-only logical sandbox should keep mode default, got %q", got)
	}
	// 3) runtime note 插在角色 prompt 与任务 prompt 之间，并把 outbox/<file> 映射到实际绝对路径。
	var promptSeen string
	for _, r := range recs {
		if r.Tag == "OUTBOX-SEEN-PROMPT" {
			promptSeen = string(r.Raw)
		}
	}
	if promptSeen == "" {
		t.Fatal("missing OUTBOX-SEEN-PROMPT log")
	}
	if strings.Index(promptSeen, "ROLE-ONLY") < 0 || strings.Index(promptSeen, "TASK-ONLY") < 0 ||
		strings.Index(promptSeen, "ROLE-ONLY") > strings.Index(promptSeen, "只读成员 outbox 交付") ||
		strings.Index(promptSeen, "只读成员 outbox 交付") > strings.Index(promptSeen, "TASK-ONLY") {
		t.Fatalf("runtime note must sit between role prompt and task prompt: %s", promptSeen)
	}
	if !strings.Contains(promptSeen, "spec.md") || !strings.Contains(promptSeen, ".coagents") {
		t.Fatalf("runtime note must map outbox whitelist: %s", promptSeen)
	}
	if st, statErr := os.Stat(filepath.Join(repo, ".coagents", "outbox", member)); statErr != nil || !st.IsDir() {
		t.Fatalf("member outbox root should have been prepared: %v", statErr)
	}
}

func TestReadOnlyOutboxPermissionResumeKeepsRepoRootAndAllowlist(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "claude")
	repo := t.TempDir()
	const member = "analyst.analyst"
	allowed := filepath.Join(repo, ".coagents", "outbox", member, "spec.md")
	t.Setenv("GO_ACP_OUTBOX_ALLOWED", allowed)
	t.Setenv("GO_ACP_OUTBOX_DENIED", filepath.Join(repo, "escape.txt"))
	t.Setenv("GO_ACP_OUTBOX_PREFIX", "ob")
	logPath := filepath.Join(t.TempDir(), "wire.jsonl")
	d := newHelperDriver(t, "outbox-perm", logPath, func(c *Config) {
		c.ModeSandbox = true
		c.ClaudeRestricted = true
		c.ReadOnlyOutboxRoot = true
	})
	first, err := d.Run(context.Background(), outboxTestRequest(repo, member, ""), nil)
	if err != nil || first.Err != nil || first.SessionID == "" {
		t.Fatalf("first outbox run failed: err=%v res=%+v", err, first)
	}
	t.Setenv("GO_ACP_OUTBOX_PREFIX", "ob2")
	// 模拟 Engine 重新打开/重建 driver 后的续跑：新 driver 先 BindSession(原 cwd)，再同 cwd resume。
	d2 := newHelperDriver(t, "outbox-perm", logPath, func(c *Config) {
		c.ModeSandbox = true
		c.ClaudeRestricted = true
		c.ReadOnlyOutboxRoot = true
	})
	d2.BindSession(first.SessionID, repo)
	second, err := d2.Run(context.Background(), outboxTestRequest(repo, member, first.SessionID), nil)
	if err != nil || second.Err != nil || second.SessionID != first.SessionID {
		t.Fatalf("resume outbox run failed: err=%v res=%+v", err, second)
	}
	recs := readLogRecords(t, logPath)
	loadParams := outboxWireParams(t, recs, "session/load")
	if got := decodeLogString(t, loadParams["cwd"]); !strings.EqualFold(filepath.Clean(got), filepath.Clean(repo)) {
		t.Fatalf("resume session/load cwd should stay repo root, got %q", got)
	}
	if mode := decodeLogString(t, outboxWireParams(t, recs, "session/set_mode")["modeId"]); mode != "default" {
		t.Fatalf("resume mode = %q, want default", mode)
	}
	if got := outboxPermResult(t, recs, "OUTBOX-PERM-RESULT-ob2-1"); !strings.Contains(got, `"optionId":"allow-1"`) {
		t.Fatalf("resume whitelisted edit not allowed: %s", got)
	}
	if got := outboxPermResult(t, recs, "OUTBOX-PERM-RESULT-ob2-2"); strings.Contains(got, "allow-1") {
		t.Fatalf("resume non-whitelisted edit must be rejected: %s", got)
	}
}

func TestReadOnlyOutboxPermissionIsOptInAndAskStillRejected(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "claude")
	repo := t.TempDir()
	const member = "analyst.analyst"
	t.Setenv("GO_ACP_OUTBOX_ALLOWED", filepath.Join(repo, ".coagents", "outbox", member, "spec.md"))
	t.Setenv("GO_ACP_OUTBOX_DENIED", filepath.Join(repo, "escape.txt"))
	t.Setenv("GO_ACP_OUTBOX_PREFIX", "ob")
	logPath := filepath.Join(t.TempDir(), "wire.jsonl")

	t.Run("default config still rejects both permission requests", func(t *testing.T) {
		d := newHelperDriver(t, "outbox-perm", logPath, func(c *Config) {
			c.ModeSandbox = true
			c.ClaudeRestricted = true
			// ReadOnlyOutboxRoot 默认 false：不得出现白名单自动批准，也不插入 outbox note。
		})
		res, err := d.Run(context.Background(), outboxTestRequest(repo, member, ""), nil)
		if err != nil || res.Err != nil {
			t.Fatalf("default config run failed: err=%v resErr=%v", err, res.Err)
		}
		recs := readLogRecords(t, logPath)
		for _, tag := range []string{"OUTBOX-PERM-RESULT-ob-1", "OUTBOX-PERM-RESULT-ob-2"} {
			if got := outboxPermResult(t, recs, tag); strings.Contains(got, "allow-1") || !strings.Contains(got, `"optionId":"reject-1"`) {
				t.Fatalf("without ReadOnlyOutboxRoot %s must be rejected: %s", tag, got)
			}
		}
		for _, r := range recs {
			if r.Tag == "OUTBOX-SEEN-PROMPT" && strings.Contains(string(r.Raw), "只读成员 outbox 交付") {
				t.Fatal("runtime outbox note must not be inserted when ReadOnlyOutboxRoot=false")
			}
		}
	})

	t.Run("approval ask is still rejected before wire even with outbox mode", func(t *testing.T) {
		log2 := filepath.Join(t.TempDir(), "wire2.jsonl")
		d := newHelperDriver(t, "outbox-perm", log2, func(c *Config) {
			c.ModeSandbox = true
			c.ClaudeRestricted = true
			c.ReadOnlyOutboxRoot = true
		})
		req := outboxTestRequest(repo, member, "")
		req.Approval = agent.ApprovalPolicy("ask")
		req.Role.Approval = agent.ApprovalPolicy("ask")
		res, err := d.Run(context.Background(), req, nil)
		if err == nil || !strings.Contains(err.Error(), "approval=ask") {
			t.Fatalf("approval=ask must remain rejected pre-wire: err=%v resErr=%v", err, res.Err)
		}
		if recs := readLogRecords(t, log2); len(recs) != 0 {
			t.Fatalf("approval=ask rejected before wire must produce no frames, got %d records", len(recs))
		}
	})
}

func TestReadOnlyOutboxModeRejectsInvalidMemberBeforeSpawn(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "claude")
	repo := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "wire.jsonl")
	d := newHelperDriver(t, "outbox-perm", logPath, func(c *Config) {
		c.ModeSandbox = true
		c.ClaudeRestricted = true
		c.ReadOnlyOutboxRoot = true
	})
	_, err := d.Run(context.Background(), outboxTestRequest(repo, "bad/member", ""), nil)
	if err == nil || !strings.Contains(err.Error(), "只读 outbox 模式") {
		t.Fatalf("invalid member id must fail closed in outbox mode: err=%v", err)
	}
	if recs := readLogRecords(t, logPath); len(recs) != 0 {
		t.Fatalf("invalid member must not spawn/session before rejection, got %d records", len(recs))
	}
}

func marshalOutboxPerm(t *testing.T, kind string, rawInput, locations any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"sessionId": "s1",
		"toolCall": map[string]any{
			"toolCallId": "tc1", "title": "Write file", "kind": kind,
			"rawInput": rawInput, "locations": locations,
		},
		"options": []map[string]any{
			{"optionId": "a1", "name": "Allow once", "kind": "allow_once"},
			{"optionId": "r1", "name": "Reject", "kind": "reject_once"},
		},
	})
	if err != nil {
		t.Fatalf("marshal permission params: %v", err)
	}
	return b
}

// TestAllowReadOnlyOutboxPermissionRequiresExactWhitelistEdit 覆盖逐次批准判定的纯逻辑边界：
// 只有 kind=edit、rawInput.file_path 与全部 locations 都命中自有成员 outbox 白名单才返回 true。
func TestAllowReadOnlyOutboxPermissionRequiresExactWhitelistEdit(t *testing.T) {
	repo := t.TempDir()
	const member = "analyst.analyst"
	root, err := outboxroot.Prepare(repo, member, []string{"outbox/spec.md"})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	allowedAbs := filepath.Join(root.Dir, "spec.md")
	allowedRel := filepath.ToSlash(filepath.Join(".coagents", "outbox", member, "spec.md"))
	otherMember := filepath.Join(repo, ".coagents", "outbox", "reviewer.reviewer", "spec.md")
	loc := func(paths ...string) []map[string]any {
		out := make([]map[string]any, 0, len(paths))
		for _, p := range paths {
			out = append(out, map[string]any{"path": p})
		}
		return out
	}
	fileRaw := func(p string) map[string]any {
		return map[string]any{"file_path": p, "content": "x"}
	}
	cases := []struct {
		name string
		raw  json.RawMessage
		want bool
	}{
		{"absolute whitelist file", marshalOutboxPerm(t, "edit", fileRaw(allowedAbs), loc(allowedAbs)), true},
		{"relative whitelist file from repo cwd", marshalOutboxPerm(t, "edit", fileRaw(allowedRel), loc(allowedRel)), true},
		{"kind read rejected", marshalOutboxPerm(t, "read", fileRaw(allowedAbs), loc(allowedAbs)), false},
		{"empty kind rejected", marshalOutboxPerm(t, "", fileRaw(allowedAbs), loc(allowedAbs)), false},
		{"missing file_path rejected", marshalOutboxPerm(t, "edit", map[string]any{"content": "x"}, loc(allowedAbs)), false},
		{"empty locations rejected", marshalOutboxPerm(t, "edit", fileRaw(allowedAbs), loc()), false},
		{"one location outside rejected", marshalOutboxPerm(t, "edit", fileRaw(allowedAbs), loc(allowedAbs, filepath.Join(root.Dir, "other.md"))), false},
		{"raw path outside rejected", marshalOutboxPerm(t, "edit", fileRaw(filepath.Join(root.Dir, "other.md")), loc(allowedAbs)), false},
		{"same filename at repo root rejected", marshalOutboxPerm(t, "edit", fileRaw(filepath.Join(repo, "spec.md")), loc(filepath.Join(repo, "spec.md"))), false},
		{"other member outbox rejected", marshalOutboxPerm(t, "edit", fileRaw(otherMember), loc(otherMember)), false},
		{"non-whitelisted sibling rejected", marshalOutboxPerm(t, "edit", fileRaw(filepath.Join(root.Dir, "other.md")), loc(filepath.Join(root.Dir, "other.md"))), false},
		{"dotdot escape rejected", marshalOutboxPerm(t, "edit", fileRaw(filepath.Join(root.Dir, "..", "reviewer.reviewer", "spec.md")), loc(allowedAbs)), false},
		{"invalid params rejected", json.RawMessage(`not-json`), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := allowReadOnlyOutboxPermission(tc.raw, root, repo); got != tc.want {
				t.Fatalf("allow=%t want=%t params=%s", got, tc.want, tc.raw)
			}
		})
	}

	t.Run("empty owns allows nothing", func(t *testing.T) {
		empty, err := outboxroot.Prepare(t.TempDir(), "reviewer.reviewer", nil)
		if err != nil {
			t.Fatalf("Prepare empty owns: %v", err)
		}
		p := filepath.Join(empty.Dir, "spec.md")
		raw := marshalOutboxPerm(t, "edit", fileRaw(p), loc(p))
		if allowReadOnlyOutboxPermission(raw, empty, empty.Repo) {
			t.Fatal("role without owns must not get any edit permission")
		}
	})
}

func TestOutboxPermissionOverrideNeverSelectsAllowAlways(t *testing.T) {
	ap := NewApprover(nil)
	params := json.RawMessage(`{"sessionId":"s","toolCall":{"toolCallId":"t","title":"w","kind":"edit","rawInput":{"file_path":"x"},"locations":[{"path":"x"}]},"options":[{"optionId":"always-1","name":"Always","kind":"allow_always"}]}`)
	out, herr := ap.handlePermission(context.Background(), agent.HostPolicy{RequestPermission: true}, agent.ApprovalPolicy("never"), params, func(json.RawMessage) bool { return true })
	if herr != nil {
		t.Fatalf("handlePermission: %v", herr)
	}
	b, _ := json.Marshal(out)
	if strings.Contains(string(b), "always-1") || !strings.Contains(string(b), `"outcome":"cancelled"`) {
		t.Fatalf("override must not promote to allow_always; got %s", b)
	}
}
