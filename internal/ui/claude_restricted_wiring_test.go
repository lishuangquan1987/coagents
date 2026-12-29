package ui

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/acp"
	"coagents/internal/agent/calibration"
)

func TestCachedACPDriverClaudeRestrictedWiring(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	settingsDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(settingsDir, 0o755); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://provider.invalid"}}`), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
	supported := calibration.Capability{Tested: true, Source: calibration.SourceCanary, RequestDigest: "q", ReplyDigest: "r", State: calibration.StateSupported}
	restrictedCert := &calibration.Manifest{Capabilities: map[string]calibration.Capability{
		calibration.CapSandbox:          supported,
		calibration.CapClaudeRestricted: supported,
	}}
	legacyCert := &calibration.Manifest{Capabilities: map[string]calibration.Capability{
		calibration.CapSandbox: supported,
	}}
	e := &LocalEngine{acpDrivers: map[string]*acp.Driver{}}

	restricted, err := e.cachedACPDriverLocked("sid-a", "acp-claude", []string{"bridge"}, true, restrictedCert)
	if err != nil || restricted == nil {
		t.Fatalf("restricted ACP driver construction failed: d=%v err=%v", restricted, err)
	}
	again, err := e.cachedACPDriverLocked("sid-a", "acp-claude", []string{"bridge"}, true, restrictedCert)
	if err != nil || again != restricted {
		t.Fatalf("same session+config should reuse cached driver: d=%p again=%p err=%v", restricted, again, err)
	}
	legacy, err := e.cachedACPDriverLocked("sid-a", "acp-claude", []string{"bridge"}, true, legacyCert)
	if err != nil || legacy == nil {
		t.Fatalf("legacy ACP driver construction failed: d=%v err=%v", legacy, err)
	}
	if legacy == restricted {
		t.Fatal("legacy cert and ClaudeRestricted cert must not share a cached driver")
	}

	// Malformed existing settings must fail closed (no driver cached for the restricted config).
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"), []byte(`{"env":{"ANTHROPIC_AUTH_TOKEN":"do-not-leak"`), 0o600); err != nil {
		t.Fatalf("rewrite malformed settings: %v", err)
	}
	before := len(e.acpDrivers)
	bad, err := e.cachedACPDriverLocked("sid-b", "acp-claude", []string{"bridge"}, true, restrictedCert)
	if err == nil || bad != nil {
		t.Fatalf("malformed Claude settings must fail closed: d=%v err=%v", bad, err)
	}
	if len(e.acpDrivers) != before {
		t.Fatal("failed provider env loading must not cache an ACP driver")
	}
}

func uiClaudeRestrictedCert(t *testing.T, bridge string) *calibration.Manifest {
	t.Helper()
	supported := calibration.Capability{Tested: true, Source: calibration.SourceCanary, RequestDigest: "q", ReplyDigest: "r", State: calibration.StateSupported}
	m := &calibration.Manifest{
		Driver:             "claude",
		Tool:               "fixture-tool",
		Version:            "1.2.3",
		VendorCLI:          "fixture-cli",
		Runtime:            "go-fixture",
		OS:                 runtime.GOOS,
		Arch:               runtime.GOARCH,
		EntryArgv:          []string{bridge},
		CapturedAt:         time.Now().UTC(),
		Digests:            map[string]string{"entry": strings.Repeat("ab", 32)},
		CertificationStage: calibration.StageRealEntryVerified,
		ModelEntitlement:   true,
		Fixtures:           []string{"manifest.json"},
		Capabilities: map[string]calibration.Capability{
			calibration.CapModelProgress:    supported,
			calibration.CapJSONStream:       supported,
			calibration.CapResume:           supported,
			calibration.CapSandbox:          supported,
			calibration.CapClaudeRestricted: supported,
			calibration.CapOutputSchema:     {Tested: true, Source: calibration.SourceCanary, RequestDigest: "q5", ReplyDigest: "r5", State: calibration.StateUnsupported},
			calibration.CapIntermediateAsk:  {Tested: true, Source: calibration.SourceCanary, RequestDigest: "q6", ReplyDigest: "r6", State: calibration.StateUnsupported},
			calibration.CapApproval:         {Tested: true, Source: calibration.SourceCanary, RequestDigest: "q7", ReplyDigest: "r7", State: calibration.StateUnsupported},
		},
		Fallbacks: map[string]string{
			calibration.CapOutputSchema:    calibration.FallbackPromptJSONRepair,
			calibration.CapIntermediateAsk: calibration.FallbackQuestionsFile,
			calibration.CapApproval:        calibration.FallbackStop,
		},
	}
	if err := m.CertifiedAvailable(); err != nil {
		t.Fatalf("UI fixture cert should be CertifiedAvailable: %v", err)
	}
	return m
}

func TestLocalEngineClaudeRestrictedConfigErrorLeavesNoOrphanRunArchive(t *testing.T) {
	repo := initGitRepo(t)
	globalDir := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	settingsDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(settingsDir, 0o755); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"), []byte(`{"env":{"ANTHROPIC_AUTH_TOKEN":"do-not-leak"`), 0o600); err != nil {
		t.Fatalf("write malformed settings.json: %v", err)
	}
	bridgeDir := t.TempDir()
	bridge := filepath.Join(bridgeDir, "claude-acp-stub")
	if err := os.WriteFile(bridge, []byte("stub"), 0o755); err != nil {
		t.Fatalf("write bridge stub: %v", err)
	}
	cert := uiClaudeRestrictedCert(t, bridge)
	eng := NewLocalEngine(LocalEngineOptions{
		GlobalDir: globalDir,
		Manifests: map[string]*calibration.Manifest{"acp-claude": cert},
	})
	t.Setenv("COAGENTS_ACP_COMMAND", "")
	eng.mu.Lock()
	eng.proj.Discovery.Instances = []DriverInstance{{
		ID: "inst-claude", Vendor: "claude", DriverID: "acp-claude", Label: "Claude Code",
		Path: repo, Status: agent.AgentAvailable, Bridge: bridge,
		Caps: agent.Caps{Resume: true, Sandbox: true},
	}}
	eng.mu.Unlock()
	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	sid := eng.Projection().ActiveSessionID

	err := eng.Submit(Command{Kind: "submit-input", SessionID: sid, Text: "first input must fail cleanly"})
	if err == nil || !strings.Contains(err.Error(), "构造 ACP 驱动失败") {
		t.Fatalf("corrupt Claude settings should fail ACP driver construction, got err=%v", err)
	}
	if entries, rerr := os.ReadDir(filepath.Join(globalDir, "runs")); rerr == nil {
		for _, entry := range entries {
			t.Fatalf("failed startRun left orphan archive entry %q", entry.Name())
		}
	} else if !os.IsNotExist(rerr) {
		t.Fatalf("read runs dir: %v", rerr)
	}
	eng.mu.Lock()
	frozen := eng.sessions[sid].proj.Frozen
	driverCount := len(eng.acpDrivers)
	eng.mu.Unlock()
	if frozen {
		t.Fatal("failed ACP driver construction must not freeze the session")
	}
	if driverCount != 0 {
		t.Fatalf("failed ACP driver construction must not cache a driver, got %d", driverCount)
	}
	reopened := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir})
	if notice := reopened.Projection().Notice; strings.Contains(notice, "损坏的 run 归档") {
		t.Fatalf("reopen reported a corrupt run archive left by failed start: %s", notice)
	}
}
