package driverboot

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
)

func TestProbeCandidateACPCertHandshakeAndCaps(t *testing.T) {
	t.Setenv("DRIVERBOOT_FAKE_ACP", "1")
	t.Setenv("COAGENTS_ACP_COMMAND", "")
	t.Setenv("PATH", probePATH(""))
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	t.Run("certified mode sandbox enables availability and Caps.Sandbox", func(t *testing.T) {
		cert := testCert(t, "reasonix", exe, "v9.9.9")
		boot := New(Options{
			GlobalDir: t.TempDir(), DriverRoot: t.TempDir(),
			Manifests: map[string]*calibration.Manifest{"acp-reasonix": cert},
		})
		res, err := boot.ProbeCandidate(context.Background(), "reasonix", "acp-reasonix", exe)
		if err != nil {
			t.Fatalf("ProbeCandidate: %v", err)
		}
		if res.Status != agent.AgentAvailable || !res.HandshakeOK || !res.RuntimeOK || res.Err != "" {
			t.Fatalf("certified ACP should be available after handshake: %+v", res)
		}
		if !res.Caps.Sandbox || !res.Caps.JSONStream || !res.Caps.Resume {
			t.Fatalf("certified caps should include Sandbox/JSONStream/Resume: %+v", res.Caps)
		}
		if res.Caps.OutputSchema || res.Caps.ModelOverride || res.Caps.IntermediateAsk {
			t.Fatalf("unverified caps must stay false: %+v", res.Caps)
		}
	})

	t.Run("certified but CapSandbox unsupported keeps Caps.Sandbox false", func(t *testing.T) {
		cert := testCert(t, "reasonix", exe, "v9.9.9")
		cert.Capabilities[calibration.CapSandbox] = calibration.Capability{
			Tested: true, Source: calibration.SourceCanary,
			RequestDigest: "q4", ReplyDigest: "r4", State: calibration.StateUnsupported,
		}
		cert.Fallbacks[calibration.CapSandbox] = calibration.FallbackStop
		if err := cert.CertifiedAvailable(); err != nil {
			t.Fatalf("fixture cert should remain certified: %v", err)
		}
		boot := New(Options{
			GlobalDir: t.TempDir(), DriverRoot: t.TempDir(),
			Manifests: map[string]*calibration.Manifest{"acp-reasonix": cert},
		})
		res, err := boot.ProbeCandidate(context.Background(), "reasonix", "acp-reasonix", exe)
		if err != nil {
			t.Fatalf("ProbeCandidate: %v", err)
		}
		if res.Status != agent.AgentAvailable || !res.HandshakeOK {
			t.Fatalf("certified ACP should still be available without sandbox caps: %+v", res)
		}
		if res.Caps.Sandbox {
			t.Fatalf("unsupported CapSandbox must keep Caps.Sandbox=false: %+v", res.Caps)
		}
	})

	t.Run("handshake failure stays pending-driver and never claims available", func(t *testing.T) {
		t.Setenv("DRIVERBOOT_FAKE_ACP_FAIL", "1")
		cert := testCert(t, "reasonix", exe, "v9.9.9")
		boot := New(Options{
			GlobalDir: t.TempDir(), DriverRoot: t.TempDir(),
			Manifests: map[string]*calibration.Manifest{"acp-reasonix": cert},
		})
		res, err := boot.ProbeCandidate(context.Background(), "reasonix", "acp-reasonix", exe)
		if err != nil {
			t.Fatalf("ProbeCandidate: %v", err)
		}
		if res.Status != agent.AgentPendingDriver || res.HandshakeOK {
			t.Fatalf("failed certified handshake must stay pending-driver: %+v", res)
		}
		if res.Caps != (agent.Caps{}) {
			t.Fatalf("failed handshake must not expose caps: %+v", res.Caps)
		}
	})
}

func TestProbeCandidateACPResolvedArgvMatchesRuntimePrecedence(t *testing.T) {
	t.Setenv("DRIVERBOOT_FAKE_ACP", "1")
	t.Setenv("COAGENTS_ACP_COMMAND", "")
	t.Setenv("PATH", probePATH(""))
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	t.Run("env bridge overrides builtin cert path and cannot false-available", func(t *testing.T) {
		other := writeVersionStub(t, filepath.Join(t.TempDir(), "other-bridge"), "other-bridge 1.0.0")
		t.Setenv("COAGENTS_ACP_COMMAND", other)
		cert := testCert(t, "reasonix", exe, "v9.9.9")
		boot := New(Options{
			GlobalDir: t.TempDir(), DriverRoot: t.TempDir(),
			Manifests: map[string]*calibration.Manifest{"acp-reasonix": cert},
		})
		res, err := boot.ProbeCandidate(context.Background(), "reasonix", "acp-reasonix", exe)
		if err != nil {
			t.Fatalf("ProbeCandidate: %v", err)
		}
		if res.Status != agent.AgentPendingDriver || res.HandshakeOK || res.Caps != (agent.Caps{}) {
			t.Fatalf("env-prioritized bridge mismatch must stay pending (no builtin cert misuse): %+v", res)
		}
		// Entries must reflect the resolved env bridge, not the higher-priority builtin CLI.
		foundEnvExec := false
		for _, e := range res.Entries {
			if e.Kind == "acp" && e.Exec == other {
				foundEnvExec = true
			}
		}
		if !foundEnvExec {
			t.Fatalf("ACP entry should use env-resolved bridge %q: %+v", other, res.Entries)
		}
	})

	t.Run("env-only external bridge without PATH standard bridge is certified", func(t *testing.T) {
		cli := writeVersionStub(t, filepath.Join(t.TempDir(), "claude-cli"), "claude-cli 9.9.9")
		t.Setenv("COAGENTS_ACP_COMMAND", exe)
		cert := testCert(t, "claude", exe, "9.9.9")
		boot := New(Options{
			GlobalDir: t.TempDir(), DriverRoot: t.TempDir(),
			Manifests: map[string]*calibration.Manifest{"acp-claude": cert},
		})
		res, err := boot.ProbeCandidate(context.Background(), "claude", "acp-claude", cli)
		if err != nil {
			t.Fatalf("ProbeCandidate: %v", err)
		}
		if res.Status != agent.AgentAvailable || !res.HandshakeOK || !res.RuntimeOK || !res.Caps.Sandbox {
			t.Fatalf("env-only certified bridge should be available after handshake: %+v", res)
		}
		for _, e := range res.Entries {
			if e.Kind == "acp" && e.Exec != exe {
				t.Fatalf("ACP entry Exec = %q, want env bridge %q", e.Exec, exe)
			}
		}
	})

	t.Run("managed-active bridge without PATH standard bridge is certified", func(t *testing.T) {
		t.Setenv("COAGENTS_ACP_COMMAND", "")
		driverRoot := t.TempDir()
		dir, oldEntry := writeManagedActive(t, driverRoot, "acp-claude")
		// 把受管入口换成真实可执行的测试二进制（fake hook 以子进程 env 生效），
		// 以验证 ACPCommandForInstance 的 managed 分支与证书/握手同源。
		bin, err := os.ReadFile(exe)
		if err != nil {
			t.Fatalf("read test executable: %v", err)
		}
		if err := os.Remove(oldEntry); err != nil {
			t.Fatalf("remove managed fixture placeholder: %v", err)
		}
		entry := filepath.Join(dir, "acp-bridge.exe")
		if err := os.WriteFile(entry, bin, 0o755); err != nil {
			t.Fatalf("write managed fake bridge: %v", err)
		}
		cli := writeVersionStub(t, filepath.Join(t.TempDir(), "claude-cli"), "claude-cli 9.9.9")
		cert := testCert(t, "claude", entry, "9.9.9")
		boot := New(Options{
			GlobalDir: t.TempDir(), DriverRoot: driverRoot,
			Manifests: map[string]*calibration.Manifest{"acp-claude": cert},
		})
		res, err := boot.ProbeCandidate(context.Background(), "claude", "acp-claude", cli)
		if err != nil {
			t.Fatalf("ProbeCandidate: %v", err)
		}
		if res.Status != agent.AgentAvailable || !res.HandshakeOK || !res.RuntimeOK || !res.Caps.Sandbox {
			t.Fatalf("managed-active certified bridge should be available after handshake: %+v", res)
		}
		for _, e := range res.Entries {
			if e.Kind == "acp" && e.Exec != entry {
				t.Fatalf("ACP entry Exec = %q, want managed bridge %q", e.Exec, entry)
			}
		}
	})
}
