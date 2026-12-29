package acp

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"coagents/internal/agent"
)

func modeSandboxWireFacts(t *testing.T, logPath string) (modeIDs []string, setModeIdx, promptIdx int) {
	t.Helper()
	recs := readLogRecords(t, logPath)
	setModeIdx, promptIdx = -1, -1
	for i, r := range recs {
		var method string
		_ = json.Unmarshal(r.Obj["method"], &method)
		switch method {
		case "session/set_mode":
			if setModeIdx < 0 {
				setModeIdx = i
			}
			pm := paramsMap(r.Obj["params"])
			var id string
			_ = json.Unmarshal(pm["modeId"], &id)
			modeIDs = append(modeIDs, id)
		case "session/prompt":
			if promptIdx < 0 {
				promptIdx = i
			}
		}
	}
	return modeIDs, setModeIdx, promptIdx
}

func TestRunModeSandboxEnforcesExactSessionMode(t *testing.T) {
	cases := []struct {
		policy string
		modeID string
	}{
		{"read-only", "read-only"},
		{"workspace-write", "workspace-write"},
		{"full", "agent-full-access"},
	}
	for _, tc := range cases {
		t.Run(tc.policy, func(t *testing.T) {
			t.Setenv("GO_ACP_MODES", "both")
			tmp := t.TempDir()
			logPath := filepath.Join(tmp, "mode-wire.jsonl")
			d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
				c.ModeSandbox = true
			})
			res, err := d.Run(context.Background(), agent.Request{
				Cwd:      tmp,
				Prompt:   "mode sandbox request",
				Sandbox:  agent.SandboxPolicy(tc.policy),
				Approval: agent.ApprovalPolicy("never"),
			}, nil)
			if err != nil || res.Err != nil {
				t.Fatalf("Run with verified mode sandbox %q failed: res=%+v err=%v", tc.policy, res, err)
			}
			if !d.Caps().Sandbox {
				t.Fatalf("Caps.Sandbox should be true after successful session/set_mode for %q", tc.policy)
			}
			modeIDs, setModeIdx, promptIdx := modeSandboxWireFacts(t, logPath)
			if len(modeIDs) != 1 || modeIDs[0] != tc.modeID {
				t.Fatalf("set_mode modeIds = %v, want exactly [%s]", modeIDs, tc.modeID)
			}
			if setModeIdx < 0 || promptIdx < 0 || setModeIdx >= promptIdx {
				t.Fatalf("session/set_mode must precede session/prompt: setModeIdx=%d promptIdx=%d", setModeIdx, promptIdx)
			}
		})
	}
}

func TestRunModeSandboxRejectsMissingModeBeforePrompt(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "read-only-only")
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "mode-wire.jsonl")
	d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
		c.ModeSandbox = true
	})
	res, err := d.Run(context.Background(), agent.Request{
		Cwd:      tmp,
		Prompt:   "workspace write should be refused without matching mode",
		Sandbox:  agent.SandboxPolicy("workspace-write"),
		Approval: agent.ApprovalPolicy("never"),
	}, nil)
	if err == nil || !errors.Is(err, ErrSandboxUnsupported) {
		t.Fatalf("expected ErrSandboxUnsupported when workspace-write mode is absent, got res=%+v err=%v", res, err)
	}
	recs := readLogRecords(t, logPath)
	if countMethod(recs, "session/prompt") != 0 {
		t.Fatal("mode-sandbox rejection must happen before session/prompt")
	}
	if countMethod(recs, "session/set_mode") != 0 {
		t.Fatal("must not send set_mode when no matching mode was negotiated")
	}
	if d.Caps().Sandbox {
		t.Fatal("Caps.Sandbox must remain false after failed mode sandbox enforcement")
	}
}

func TestRunModeSandboxRejectsSetModeFailureBeforePrompt(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "both")
	t.Setenv("GO_ACP_SET_MODE_REJECT", "1")
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "mode-wire.jsonl")
	d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
		c.ModeSandbox = true
	})
	res, err := d.Run(context.Background(), agent.Request{
		Cwd:      tmp,
		Prompt:   "read-only should be refused if set_mode fails",
		Sandbox:  agent.SandboxPolicy("read-only"),
		Approval: agent.ApprovalPolicy("never"),
	}, nil)
	if err == nil || !errors.Is(err, ErrSandboxUnsupported) {
		t.Fatalf("expected ErrSandboxUnsupported when set_mode fails, got res=%+v err=%v", res, err)
	}
	recs := readLogRecords(t, logPath)
	if countMethod(recs, "session/prompt") != 0 {
		t.Fatal("set_mode failure must stop before session/prompt")
	}
	if countMethod(recs, "session/set_mode") != 1 {
		t.Fatal("expected exactly one attempted session/set_mode")
	}
	if d.Caps().Sandbox {
		t.Fatal("Caps.Sandbox must remain false after set_mode failure")
	}
}

func TestRunModeSandboxFlagDefaultRejectsBeforeSession(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "mode-wire.jsonl")
	d := newHelperDriver(t, "mode-sandbox", logPath, nil)
	_, err := d.Run(context.Background(), agent.Request{
		Cwd:      tmp,
		Prompt:   "unverified mode sandbox must not start a session",
		Sandbox:  agent.SandboxPolicy("read-only"),
		Approval: agent.ApprovalPolicy("never"),
	}, nil)
	if err == nil || !errors.Is(err, ErrSandboxUnsupported) {
		t.Fatalf("expected ErrSandboxUnsupported with ModeSandbox=false, got %v", err)
	}
	recs := readLogRecords(t, logPath)
	if countMethod(recs, "session/new") != 0 || countMethod(recs, "session/prompt") != 0 {
		t.Fatal("ModeSandbox=false must still reject before session/new and session/prompt")
	}
}

func TestRunModeSandboxSingleModeDoesNotOverclaimCaps(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "read-only-only")
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "mode-wire.jsonl")
	d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
		c.ModeSandbox = true
	})
	res, err := d.Run(context.Background(), agent.Request{
		Cwd:      tmp,
		Prompt:   "read-only should work with a single-mode bridge",
		Sandbox:  agent.SandboxPolicy("read-only"),
		Approval: agent.ApprovalPolicy("never"),
	}, nil)
	if err != nil || res.Err != nil {
		t.Fatalf("read-only mode should still be enforced when it is the only mode: res=%+v err=%v", res, err)
	}
	modeIDs, _, _ := modeSandboxWireFacts(t, logPath)
	if len(modeIDs) != 1 || modeIDs[0] != "read-only" {
		t.Fatalf("set_mode modeIds = %v, want [read-only]", modeIDs)
	}
	if d.Caps().Sandbox {
		t.Fatal("Caps.Sandbox must stay false unless both read-only and workspace-write modes are exposed")
	}
}

func TestRunModeSandboxResumeUsesLoadedModes(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "both")
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "mode-wire.jsonl")
	d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
		c.ModeSandbox = true
	})
	d.BindSession("s-old", tmp)
	res, err := d.Run(context.Background(), agent.Request{
		SessionID: "s-old",
		Cwd:       tmp,
		Prompt:    "resume with mode sandbox",
		Sandbox:   agent.SandboxPolicy("read-only"),
		Approval:  agent.ApprovalPolicy("never"),
	}, nil)
	if err != nil || res.Err != nil {
		t.Fatalf("resume with loaded modes failed: res=%+v err=%v", res, err)
	}
	recs := readLogRecords(t, logPath)
	if !hasMethod(recs, "session/load") {
		t.Fatal("resume should use session/load when loadSession is negotiated")
	}
	modeIDs, setModeIdx, promptIdx := modeSandboxWireFacts(t, logPath)
	if len(modeIDs) != 1 || modeIDs[0] != "read-only" {
		t.Fatalf("resume set_mode modeIds = %v, want [read-only]", modeIDs)
	}
	if setModeIdx < 0 || promptIdx < 0 || setModeIdx >= promptIdx {
		t.Fatalf("resume session/set_mode must precede session/prompt: setModeIdx=%d promptIdx=%d", setModeIdx, promptIdx)
	}
	if !d.Caps().Sandbox {
		t.Fatal("Caps.Sandbox should be true after successful resume set_mode with both modes exposed")
	}
}
