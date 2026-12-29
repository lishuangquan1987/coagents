package acp

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
)

func restrictedWireParams(recs []logRecord, method string) (map[string]json.RawMessage, bool) {
	for _, r := range recs {
		var m string
		if json.Unmarshal(r.Obj["method"], &m) == nil && m == method {
			return paramsMap(r.Obj["params"]), true
		}
	}
	return nil, false
}

func assertRestrictedMeta(t *testing.T, raw json.RawMessage, wantEnv map[string]string) {
	t.Helper()
	var meta struct {
		ClaudeCode struct {
			Options struct {
				AllowDangerouslySkipPermissions json.RawMessage            `json:"allowDangerouslySkipPermissions"`
				ExtraArgs                       map[string]json.RawMessage `json:"extraArgs"`
				Env                             map[string]string          `json:"env"`
			} `json:"options"`
		} `json:"claudeCode"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("invalid Claude restricted meta: %v raw=%s", err, raw)
	}
	if string(meta.ClaudeCode.Options.AllowDangerouslySkipPermissions) != "false" {
		t.Fatalf("allowDangerouslySkipPermissions must be false, got %s", meta.ClaudeCode.Options.AllowDangerouslySkipPermissions)
	}
	restricted, ok := meta.ClaudeCode.Options.ExtraArgs["restricted"]
	if !ok || string(restricted) != "null" {
		t.Fatalf("extraArgs.restricted must be null (boolean flag), got %q present=%t", restricted, ok)
	}
	for k, want := range wantEnv {
		if got := meta.ClaudeCode.Options.Env[k]; got != want {
			t.Fatalf("provider env %s not forwarded to metadata", k)
		}
	}
}

func TestClaudeRestrictedMetaOnlyWhenEnabled(t *testing.T) {
	off := NewDriver(Config{})
	if off.claudeRestrictedMeta() != nil {
		t.Fatal("Claude meta must not be injected unless ClaudeRestricted is enabled")
	}
	if off.sandboxModeID(agent.SandboxPolicy("workspace-write")) != "workspace-write" {
		t.Fatal("default mapping must remain the exact vendor workspace-write mode")
	}

	on := NewDriver(Config{ClaudeRestricted: true, ClaudeProviderEnv: map[string]string{"ANTHROPIC_BASE_URL": "https://provider.invalid"}})
	for policy, want := range map[agent.SandboxPolicy]string{
		"read-only":       "default",
		"workspace-write": "acceptEdits",
		"full":            "",
		"unrestricted":    "",
		"":                "",
	} {
		if got := on.sandboxModeID(policy); got != want {
			t.Fatalf("ClaudeRestricted sandboxModeID(%q) = %q, want %q", policy, got, want)
		}
	}
	meta := on.claudeRestrictedMeta()
	if meta == nil {
		t.Fatal("ClaudeRestricted must produce session meta")
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	assertRestrictedMeta(t, raw, map[string]string{"ANTHROPIC_BASE_URL": "https://provider.invalid"})
}

func TestClaudeRestrictedRunSendsMetaMapsModesAndDoesNotLeakEnv(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "claude")
	const secret = "round70-secret-provider-value"
	for _, tc := range []struct {
		name     string
		sandbox  agent.SandboxPolicy
		wantMode string
	}{
		{name: "workspace-write maps to acceptEdits", sandbox: "workspace-write", wantMode: "acceptEdits"},
		{name: "read-only maps to default", sandbox: "read-only", wantMode: "default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			logPath := filepath.Join(tmp, "wire.jsonl")
			cbCalls := 0
			d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
				c.ModeSandbox = true
				c.ClaudeRestricted = true
				c.ClaudeProviderEnv = map[string]string{
					"ANTHROPIC_AUTH_TOKEN": secret,
					"ANTHROPIC_BASE_URL":   "https://provider.invalid",
				}
				c.HostPolicy = agent.HostPolicy{ReadFiles: true, WriteFiles: true, Terminal: true, RequestPermission: true, WritableRoots: []string{tmp}}
				c.RequestApproval = func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
					cbCalls++
					yes := true
					a.Answer = &yes
					return a, nil
				}
			})
			ev := make(chan agent.Event, 128)
			eventsDone := make(chan []agent.Event)
			go func() {
				var got []agent.Event
				for e := range ev {
					got = append(got, e)
				}
				eventsDone <- got
			}()
			res, err := d.Run(context.Background(), agent.Request{
				Cwd: tmp, Prompt: "restricted claude test", Sandbox: tc.sandbox, Approval: agent.ApprovalPolicy("never"),
			}, ev)
			close(ev)
			events := <-eventsDone
			if err != nil || res.Err != nil {
				t.Fatalf("restricted run should succeed: err=%v res=%+v", err, res)
			}
			if cbCalls != 0 {
				t.Fatalf("approval callback must not be consulted: calls=%d", cbCalls)
			}
			recs := readLogRecords(t, logPath)
			newParams, ok := restrictedWireParams(recs, "session/new")
			if !ok {
				t.Fatal("missing session/new")
			}
			metaRaw, ok := newParams["_meta"]
			if !ok {
				t.Fatal("Claude restricted session/new must carry _meta")
			}
			assertRestrictedMeta(t, metaRaw, map[string]string{
				"ANTHROPIC_AUTH_TOKEN": secret,
				"ANTHROPIC_BASE_URL":   "https://provider.invalid",
			})
			modeParams, ok := restrictedWireParams(recs, "session/set_mode")
			if !ok {
				t.Fatal("missing session/set_mode")
			}
			var modeID string
			_ = json.Unmarshal(modeParams["modeId"], &modeID)
			if modeID != tc.wantMode {
				t.Fatalf("set_mode modeId = %q, want %q", modeID, tc.wantMode)
			}
			if !d.Caps().Sandbox {
				t.Fatal("Caps.Sandbox should become true after both restricted mode mappings are observed")
			}
			for _, e := range events {
				if strings.Contains(e.Text, secret) || strings.Contains(string(e.Data), secret) {
					t.Fatalf("provider env value leaked into event kind=%s", e.Kind)
				}
			}
		})
	}
}

func TestClaudeRestrictedResumeCarriesMetaAndMappedMode(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "claude")
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "wire.jsonl")
	d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
		c.ModeSandbox = true
		c.ClaudeRestricted = true
		c.ClaudeProviderEnv = map[string]string{"ANTHROPIC_BASE_URL": "https://provider.invalid"}
	})
	d.BindSession("s-old", tmp)
	res, err := d.Run(context.Background(), agent.Request{
		SessionID: "s-old", Cwd: tmp, Prompt: "resume restricted", Sandbox: agent.SandboxPolicy("workspace-write"), Approval: agent.ApprovalPolicy("never"),
	}, nil)
	if err != nil || res.Err != nil {
		t.Fatalf("restricted resume failed: err=%v res=%+v", err, res)
	}
	recs := readLogRecords(t, logPath)
	loadParams, ok := restrictedWireParams(recs, "session/load")
	if !ok {
		t.Fatal("missing session/load")
	}
	metaRaw, ok := loadParams["_meta"]
	if !ok {
		t.Fatal("Claude restricted session/load must carry _meta")
	}
	assertRestrictedMeta(t, metaRaw, map[string]string{"ANTHROPIC_BASE_URL": "https://provider.invalid"})
	modeParams, ok := restrictedWireParams(recs, "session/set_mode")
	if !ok {
		t.Fatal("missing resume session/set_mode")
	}
	var modeID string
	_ = json.Unmarshal(modeParams["modeId"], &modeID)
	if modeID != "acceptEdits" {
		t.Fatalf("resume set_mode modeId = %q, want acceptEdits", modeID)
	}
}

func TestClaudeRestrictedRejectsUnsupportedSandboxesBeforeWire(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "claude")
	for _, sandbox := range []agent.SandboxPolicy{"full", "unrestricted", ""} {
		t.Run("sandbox_"+string(sandbox), func(t *testing.T) {
			tmp := t.TempDir()
			logPath := filepath.Join(tmp, "wire.jsonl")
			d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
				c.ModeSandbox = true
				c.ClaudeRestricted = true
			})
			res, err := d.Run(context.Background(), agent.Request{
				Cwd: tmp, Prompt: "must not start", Sandbox: sandbox, Approval: agent.ApprovalPolicy("never"),
			}, nil)
			if !errors.Is(err, ErrSandboxUnsupported) || !errors.Is(res.Err, ErrSandboxUnsupported) {
				t.Fatalf("unsupported restricted sandbox %q must fail closed: err=%v res=%+v", sandbox, err, res)
			}
			recs := readLogRecords(t, logPath)
			for _, method := range []string{"initialize", "session/new", "session/set_mode", "session/prompt"} {
				if hasMethod(recs, method) {
					t.Fatalf("unsupported restricted sandbox must not reach bridge; found %s", method)
				}
			}
		})
	}
}

func TestClaudeRestrictedStillRefusesApprovalAskBeforeWire(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "claude")
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "wire.jsonl")
	cbCalls := 0
	d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
		c.ModeSandbox = true
		c.ClaudeRestricted = true
		c.RequestApproval = func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
			cbCalls++
			yes := true
			a.Answer = &yes
			return a, nil
		}
	})
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: tmp, Prompt: "must not start", Sandbox: agent.SandboxPolicy("workspace-write"), Approval: agent.ApprovalPolicy("ask"),
	}, nil)
	if !errors.Is(err, ErrApprovalUnsupported) || !errors.Is(res.Err, ErrApprovalUnsupported) {
		t.Fatalf("Claude restricted must keep approval=ask refused: err=%v res=%+v", err, res)
	}
	if cbCalls != 0 {
		t.Fatalf("approval callback must not be consulted: calls=%d", cbCalls)
	}
	recs := readLogRecords(t, logPath)
	for _, method := range []string{"initialize", "session/new", "session/set_mode", "session/prompt"} {
		if hasMethod(recs, method) {
			t.Fatalf("approval=ask refusal must not reach bridge; found %s", method)
		}
	}
}
