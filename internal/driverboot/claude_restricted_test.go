package driverboot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
)

func writeClaudeSettings(t *testing.T, home, body string) {
	t.Helper()
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
}

func claudeCertWithRestricted(t *testing.T, bridge, driver string, state string) *calibration.Manifest {
	t.Helper()
	cert := testCert(t, driver, bridge, "1.2.3")
	cap := calibration.Capability{Tested: true, Source: calibration.SourceCanary, RequestDigest: "qr", ReplyDigest: "rr", State: calibration.StateSupported}
	if state == calibration.StateUnsupported {
		cap.State = calibration.StateUnsupported
		cert.Fallbacks[calibration.CapClaudeRestricted] = calibration.FallbackStop
	}
	cert.Capabilities[calibration.CapClaudeRestricted] = cap
	if err := cert.CertifiedAvailable(); err != nil {
		t.Fatalf("fixture cert with CapClaudeRestricted should remain certified: %v", err)
	}
	return cert
}

func TestACPConfigForClaudeRestrictedGatingAndProviderEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	bridge := filepath.Join(home, "acp-bridge")
	writeTestFile(t, bridge, "fake bridge", 0o755)

	// Missing settings file: restricted still enabled (ambient env/OAuth may supply provider config), env nil.
	cert := claudeCertWithRestricted(t, bridge, "claude", calibration.StateSupported)
	cfg, err := ACPConfigFor("acp-claude", []string{bridge, "acp"}, true, cert)
	if err != nil {
		t.Fatalf("ACPConfigFor without settings: %v", err)
	}
	if !cfg.ModeSandbox || !cfg.ClaudeRestricted {
		t.Fatalf("cert with Sandbox+ClaudeRestricted must enable both: %+v", cfg)
	}
	if cfg.ClaudeProviderEnv != nil {
		t.Fatalf("missing settings should yield nil provider env, got %d entries", len(cfg.ClaudeProviderEnv))
	}

	// Existing settings env: only string values are copied; non-string entries are ignored.
	writeClaudeSettings(t, home, `{"env":{"ANTHROPIC_BASE_URL":"https://provider.invalid","ANTHROPIC_MODEL":"model-x","NON_STRING":123,"EMPTY":""}}`)
	cfg2, err := ACPConfigFor("acp-claude", []string{bridge, "acp"}, true, cert)
	if err != nil {
		t.Fatalf("ACPConfigFor with settings: %v", err)
	}
	if got := cfg2.ClaudeProviderEnv["ANTHROPIC_BASE_URL"]; got != "https://provider.invalid" {
		t.Fatalf("ANTHROPIC_BASE_URL not forwarded from settings env")
	}
	if got := cfg2.ClaudeProviderEnv["ANTHROPIC_MODEL"]; got != "model-x" {
		t.Fatalf("ANTHROPIC_MODEL not forwarded from settings env")
	}
	if _, ok := cfg2.ClaudeProviderEnv["NON_STRING"]; ok {
		t.Fatal("non-string settings env value must be ignored")
	}
	if len(cfg2.ClaudeProviderEnv) != 3 {
		t.Fatalf("provider env count = %d, want 3 string entries", len(cfg2.ClaudeProviderEnv))
	}
	if cfg2.ClaudeProviderEnv["EMPTY"] != "" {
		t.Fatal("empty string provider env should stay empty string")
	}

	// Gate negatives: no marker, unsupported marker, modeSandbox=false, non-Claude driver.
	noMarker := testCert(t, "claude", bridge, "1.2.3")
	if cfg, err := ACPConfigFor("acp-claude", []string{bridge}, true, noMarker); err != nil || cfg.ClaudeRestricted {
		t.Fatalf("cert without CapClaudeRestricted must not enable restricted: cfg=%+v err=%v", cfg, err)
	}
	unsupported := claudeCertWithRestricted(t, bridge, "claude", calibration.StateUnsupported)
	if cfg, err := ACPConfigFor("acp-claude", []string{bridge}, true, unsupported); err != nil || cfg.ClaudeRestricted {
		t.Fatalf("CapClaudeRestricted=unsupported must not enable restricted: cfg=%+v err=%v", cfg, err)
	}
	if cfg, err := ACPConfigFor("acp-claude", []string{bridge}, false, cert); err != nil || cfg.ClaudeRestricted {
		t.Fatalf("modeSandbox=false must not enable restricted: cfg=%+v err=%v", cfg, err)
	}
	codexCert := claudeCertWithRestricted(t, bridge, "codex", calibration.StateSupported)
	if cfg, err := ACPConfigFor("acp-codex", []string{bridge}, true, codexCert); err != nil || cfg.ClaudeRestricted {
		t.Fatalf("acp-codex must never enable Claude restricted: cfg=%+v err=%v", cfg, err)
	}
	if cfg, err := ACPConfigFor("acp-claude", []string{bridge}, true, nil); err != nil || cfg.ClaudeRestricted {
		t.Fatalf("nil cert must not enable restricted: cfg=%+v err=%v", cfg, err)
	}
	// Exported helper must not trust the caller-provided modeSandbox bool alone: a cert with
	// CapClaudeRestricted supported but CapSandbox unsupported must stay off even if bool is true.
	noSandbox := claudeCertWithRestricted(t, bridge, "claude", calibration.StateSupported)
	noSandbox.Capabilities[calibration.CapSandbox] = calibration.Capability{
		Tested: true, Source: calibration.SourceCanary, RequestDigest: "qs", ReplyDigest: "rs", State: calibration.StateUnsupported,
	}
	noSandbox.Fallbacks[calibration.CapSandbox] = calibration.FallbackStop
	if err := noSandbox.CertifiedAvailable(); err != nil {
		t.Fatalf("no-sandbox fixture cert should remain certified: %v", err)
	}
	if cfg, err := ACPConfigFor("acp-claude", []string{bridge}, true, noSandbox); err != nil || cfg.ClaudeRestricted {
		t.Fatalf("cert with CapSandbox unsupported must not enable restricted even when modeSandbox bool is true: cfg=%+v err=%v", cfg, err)
	}
}

func TestLoadClaudeProviderEnvErrorsDoNotLeakSettingsContent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	writeClaudeSettings(t, home, `{"env":{"ANTHROPIC_AUTH_TOKEN":"super-secret-value"`)
	env, err := LoadClaudeProviderEnv()
	if err == nil || env != nil {
		t.Fatalf("malformed settings must fail closed: env=%v err=%v", env, err)
	}
	if strings.Contains(err.Error(), "super-secret-value") {
		t.Fatal("settings content/secret must not be included in error text")
	}
}

func TestBuildAgentsClaudeRestrictedFromCert(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	writeClaudeSettings(t, home, `{"env":{"ANTHROPIC_AUTH_TOKEN":"test-provider-secret","ANTHROPIC_BASE_URL":"https://provider.invalid"}}`)
	root := t.TempDir()
	bridge := filepath.Join(root, "acp-bridge")
	writeTestFile(t, bridge, "fake bridge", 0o755)
	t.Setenv("COAGENTS_ACP_COMMAND", "")
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	inst := discovery.Instance{
		ID: "inst-claude", Vendor: "claude", DriverID: "acp-claude", Label: "Claude Code",
		Path: filepath.Join(root, "claude-cli"), Version: "1.2.3", Status: agent.AgentAvailable, Bridge: bridge,
	}

	t.Run("claude cert with both capabilities enables restricted and loads env", func(t *testing.T) {
		cert := claudeCertWithRestricted(t, bridge, "claude", calibration.StateSupported)
		boot := New(Options{
			GlobalDir: t.TempDir(), DriverRoot: t.TempDir(),
			Manifests: map[string]*calibration.Manifest{"acp-claude": cert},
		})
		agents, err := boot.BuildAgents([]discovery.Instance{inst})
		if err != nil {
			t.Fatalf("BuildAgents: %v", err)
		}
		ag, ok := agents[inst.ID].(*acpInstanceAgent)
		if !ok {
			t.Fatalf("agents[%s] = %T, want *acpInstanceAgent", inst.ID, agents[inst.ID])
		}
		if !ag.modeSandbox || !ag.driverConfig.ModeSandbox {
			t.Fatal("cert with CapSandbox=supported must enable ModeSandbox in agent and config")
		}
		if !ag.driverConfig.ClaudeRestricted {
			t.Fatal("cert with acp-claude + CapSandbox + CapClaudeRestricted must enable restricted config")
		}
		if !ag.driverConfig.ReadOnlyOutboxRoot {
			t.Fatal("Engine BuildAgents restricted config must enable read-only outbox whitelist mode")
		}
		if got := ag.driverConfig.ClaudeProviderEnv["ANTHROPIC_AUTH_TOKEN"]; got != "test-provider-secret" {
			t.Fatal("provider env not loaded into driver config")
		}
		if got := ag.driverConfig.ClaudeProviderEnv["ANTHROPIC_BASE_URL"]; got != "https://provider.invalid" {
			t.Fatal("provider base URL not loaded into driver config")
		}
	})

	t.Run("legacy claude cert without marker stays exact mode sandbox only", func(t *testing.T) {
		cert := testCert(t, "claude", bridge, "1.2.3")
		boot := New(Options{
			GlobalDir: t.TempDir(), DriverRoot: t.TempDir(),
			Manifests: map[string]*calibration.Manifest{"acp-claude": cert},
		})
		agents, err := boot.BuildAgents([]discovery.Instance{inst})
		if err != nil {
			t.Fatalf("BuildAgents: %v", err)
		}
		ag := agents[inst.ID].(*acpInstanceAgent)
		if !ag.modeSandbox {
			t.Fatal("legacy cert should keep ModeSandbox from CapSandbox")
		}
		if ag.driverConfig.ClaudeRestricted || ag.driverConfig.ClaudeProviderEnv != nil || ag.driverConfig.ReadOnlyOutboxRoot {
			t.Fatalf("legacy cert must not enable restricted/read-only outbox or carry provider env: %+v", ag.driverConfig)
		}
	})
}
