package driverboot

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
	"coagents/internal/agent/dsh"
)

func TestBuildAgentsKeysByInstanceID(t *testing.T) {
	root := t.TempDir()
	dshEntry := writeDSHStub(t, root, testDSHVersion)
	bridge := filepath.Join(root, "acp-bridge")
	writeTestFile(t, bridge, "fake bridge", 0o755)
	t.Setenv("COAGENTS_ACP_COMMAND", "")
	t.Setenv("PATH", probePATH(filepath.Join(root, "empty-bin")))
	boot := New(Options{
		GlobalDir:       t.TempDir(),
		DriverRoot:      t.TempDir(),
		PermissionModes: map[string]string{"read-only": "ro-preset"},
		Manifests: map[string]*calibration.Manifest{
			"dsh-native": testCert(t, "dsh", dshEntry, testDSHVersion),
			"acp-claude": testCert(t, "claude", bridge, "1.2.3"),
		},
	})
	instances := []discovery.Instance{
		{
			ID: "inst-dsh", Vendor: "dsh", DriverID: dsh.Name, Label: "DeepSeek Harness",
			Path: dshEntry, Version: testDSHVersion, Status: agent.AgentAvailable,
			Caps: agent.Caps{JSONStream: true, Resume: true, Sandbox: true},
		},
		{
			ID: "inst-claude", Vendor: "claude", DriverID: "acp-claude", Label: "Claude Code",
			Path: filepath.Join(root, "claude-cli"), Version: "1.2.3", Status: agent.AgentAvailable, Bridge: bridge,
		},
		{
			ID: "inst-pending", Vendor: "dsh", DriverID: dsh.Name, Label: "Pending",
			Path: dshEntry, Version: testDSHVersion, Status: agent.AgentPendingDriver,
		},
		{
			ID: "inst-broken", Vendor: "dsh", DriverID: dsh.Name, Label: "Broken",
			Path: dshEntry, Version: testDSHVersion, Status: agent.AgentBroken,
		},
	}
	agents, err := boot.BuildAgents(instances)
	if err != nil {
		t.Fatalf("BuildAgents: %v", err)
	}
	if len(agents) != 2 {
		t.Fatalf("BuildAgents returned %d agents (keys %v), want only the 2 available instances", len(agents), agentKeys(agents))
	}
	dshAgent, ok := agents["inst-dsh"].(*dsh.Driver)
	if !ok || dshAgent == nil {
		t.Fatalf("agents[inst-dsh] = %T, want *dsh.Driver", agents["inst-dsh"])
	}
	if dshAgent.Name() != dsh.Name {
		t.Fatalf("dsh agent Name() = %q, want %q", dshAgent.Name(), dsh.Name)
	}
	// 用构造出的 driver 实际 Probe 一次，证明 VerifiedManifest/EntryPath 已正确接线（仍是只读探测）。
	probe, err := dshAgent.Probe(context.Background(), agent.ProbeRequest{Path: dshEntry})
	if err != nil {
		t.Fatalf("built dsh driver Probe: %v", err)
	}
	if probe.Status != agent.AgentAvailable {
		t.Fatalf("built dsh driver probe status = %q, want available (cert must be wired), err=%q", probe.Status, probe.Err)
	}
	acpAgent, ok := agents["inst-claude"].(*acpInstanceAgent)
	if !ok || acpAgent == nil {
		t.Fatalf("agents[inst-claude] = %T, want *acpInstanceAgent", agents["inst-claude"])
	}
	if acpAgent.Name() != "acp-claude" {
		t.Fatalf("acp agent Name() = %q, want acp-claude", acpAgent.Name())
	}
	for _, id := range []string{"inst-pending", "inst-broken"} {
		if _, exists := agents[id]; exists {
			t.Fatalf("non-available instance %s must not be in Agents", id)
		}
	}
}

func agentKeys(agents map[string]agent.Agent) []string {
	keys := make([]string, 0, len(agents))
	for k := range agents {
		keys = append(keys, k)
	}
	return keys
}

func TestBuildAgentsFailsClosed(t *testing.T) {
	root := t.TempDir()
	entry := filepath.Join(root, "entry")
	bridge := filepath.Join(root, "acp-bridge")
	writeTestFile(t, bridge, "fake bridge", 0o755)
	t.Setenv("COAGENTS_ACP_COMMAND", "")
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	perms := map[string]string{"read-only": "ro-preset"}

	t.Run("available dsh without cert", func(t *testing.T) {
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir(), PermissionModes: perms})
		instances := []discovery.Instance{instanceDSH("inst-dsh-a", entry, readOnlyCaps())}
		agents, err := boot.BuildAgents(instances)
		if err == nil || agents != nil {
			t.Fatalf("want nil agents + error, got %v / %v", agents, err)
		}
		for _, want := range []string{"inst-dsh-a", "校准证书"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})

	t.Run("available acp without bridge argv", func(t *testing.T) {
		boot := New(Options{
			GlobalDir: t.TempDir(), DriverRoot: t.TempDir(),
			Manifests: map[string]*calibration.Manifest{"acp-claude": testCert(t, "claude", bridge, "1.2.3")},
		})
		instances := []discovery.Instance{{
			ID: "inst-acp", Vendor: "claude", DriverID: "acp-claude", Label: "Claude Code",
			Path: filepath.Join(root, "claude-cli"), Version: "1.2.3", Status: agent.AgentAvailable,
		}}
		agents, err := boot.BuildAgents(instances)
		if err == nil || agents != nil {
			t.Fatalf("want nil agents + error, got %v / %v", agents, err)
		}
		for _, want := range []string{"inst-acp", "ACP 桥接启动命令"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})

	t.Run("available acp with mismatched cert", func(t *testing.T) {
		boot := New(Options{
			GlobalDir: t.TempDir(), DriverRoot: t.TempDir(),
			Manifests: map[string]*calibration.Manifest{"acp-claude": testCert(t, "claude", filepath.Join(root, "other-bridge"), "1.2.3")},
		})
		instances := []discovery.Instance{{
			ID: "inst-acp", Vendor: "claude", DriverID: "acp-claude", Label: "Claude Code",
			Path: filepath.Join(root, "claude-cli"), Version: "1.2.3", Status: agent.AgentAvailable, Bridge: bridge,
		}}
		agents, err := boot.BuildAgents(instances)
		if err == nil || agents != nil {
			t.Fatalf("want nil agents + error, got %v / %v", agents, err)
		}
		for _, want := range []string{"inst-acp", "校准证书"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})

	t.Run("available unknown driver kind", func(t *testing.T) {
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir(), Manifests: map[string]*calibration.Manifest{"dsh-native": testCert(t, "dsh", entry, testDSHVersion)}})
		inst := instanceDSH("inst-unknown", entry, readOnlyCaps())
		inst.DriverID = "other-driver"
		agents, err := boot.BuildAgents([]discovery.Instance{inst})
		if err == nil || agents != nil {
			t.Fatalf("want nil agents + error, got %v / %v", agents, err)
		}
		for _, want := range []string{"inst-unknown", "不受支持", "other-driver"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})
}

func TestACPAgentIsPerMember(t *testing.T) {
	root := t.TempDir()
	bridge := filepath.Join(root, "acp-bridge")
	writeTestFile(t, bridge, "fake bridge", 0o755)
	t.Setenv("COAGENTS_ACP_COMMAND", "")
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	boot := New(Options{
		GlobalDir: t.TempDir(), DriverRoot: t.TempDir(),
		Manifests: map[string]*calibration.Manifest{"acp-claude": testCert(t, "claude", bridge, "1.2.3")},
	})
	instances := []discovery.Instance{{
		ID: "inst-acp", Vendor: "claude", DriverID: "acp-claude", Label: "Claude Code",
		Path: filepath.Join(root, "claude-cli"), Version: "1.2.3", Status: agent.AgentAvailable, Bridge: bridge,
	}}
	agents, err := boot.BuildAgents(instances)
	if err != nil {
		t.Fatalf("BuildAgents: %v", err)
	}
	ag, ok := agents["inst-acp"].(*acpInstanceAgent)
	if !ok {
		t.Fatalf("agents[inst-acp] = %T, want *acpInstanceAgent", agents["inst-acp"])
	}
	dCoder, err := ag.driverFor("coder.c1")
	if err != nil {
		t.Fatalf("driverFor(coder.c1): %v", err)
	}
	dReviewer, err := ag.driverFor("reviewer.main")
	if err != nil {
		t.Fatalf("driverFor(reviewer.main): %v", err)
	}
	if dCoder == nil || dReviewer == nil {
		t.Fatalf("driverFor must lazily create drivers")
	}
	if dCoder == dReviewer {
		t.Fatalf("different members must receive different *acp.Driver pointers (runMu/active/lastCancel are single-value)")
	}
	if again, err := ag.driverFor("coder.c1"); err != nil || again != dCoder {
		t.Fatalf("same member must reuse its own driver pointer (err=%v)", err)
	}
	wantArgv := []string{bridge}
	if got := dCoder.CommandLine(); !reflect.DeepEqual(got, wantArgv) {
		t.Fatalf("ACP driver CommandLine = %v, want %v", got, wantArgv)
	}
	// 不传 HostPolicy/Approval 等其他配置：驱动命令仍只来自 argv，避免静默扩大 ACP 权限面。
	if got := dReviewer.CommandLine(); !reflect.DeepEqual(got, wantArgv) {
		t.Fatalf("reviewer ACP driver CommandLine = %v, want %v", got, wantArgv)
	}
}

func TestScannerWithBootProducesAvailableInstanceForResolveAndBuild(t *testing.T) {
	root := t.TempDir()
	entry := writeDSHStub(t, root, testDSHVersion)
	cert := testCert(t, "dsh", entry, testDSHVersion)
	boot := New(Options{
		GlobalDir:       t.TempDir(),
		DriverRoot:      t.TempDir(),
		PermissionModes: map[string]string{"read-only": "ro-preset"},
		Manifests:       map[string]*calibration.Manifest{"dsh-native": cert},
	})
	sc := boot.Scanner([]discovery.Candidate{{
		ID: "inst-real-dsh", Vendor: "dsh", DriverID: dsh.Name, Path: entry, Source: "test",
	}}, nil)
	rep, err := sc.Scan(context.Background(), true)
	if err != nil {
		t.Fatalf("Scanner.Scan: %v", err)
	}
	if len(rep.Instances) != 1 {
		t.Fatalf("scanned instances = %d, want 1: %+v", len(rep.Instances), rep.Instances)
	}
	inst := rep.Instances[0]
	if inst.ID != "inst-real-dsh" || inst.Status != agent.AgentAvailable || inst.Version != testDSHVersion {
		t.Fatalf("real discovery/probe result = %+v, want available inst-real-dsh @ %s", inst, testDSHVersion)
	}

	frozen := []agent.FrozenRole{roleAnalyst("")}
	resolved, err := boot.ResolveBindings(frozen, blankBindings(frozen, root), "analyst", memberAnalyst, "", rep.Instances)
	if err != nil {
		t.Fatalf("ResolveBindings with real discovery instance: %v", err)
	}
	if resolved[0].AgentID != inst.ID || resolved[0].Driver != dsh.Name || resolved[0].ModelObserved.EntryVersion != inst.Version {
		t.Fatalf("resolved binding = %+v, want AgentID=%s Driver=%s EntryVersion=%s", resolved[0], inst.ID, dsh.Name, inst.Version)
	}
	agents, err := boot.BuildAgents(rep.Instances)
	if err != nil {
		t.Fatalf("BuildAgents with real discovery instance: %v", err)
	}
	if _, ok := agents[inst.ID].(*dsh.Driver); !ok {
		t.Fatalf("agents[%s] = %T, want *dsh.Driver", inst.ID, agents[inst.ID])
	}
}

func TestBuildAgentsReasonixBuiltinArgv(t *testing.T) {
	root := t.TempDir()
	cli := writeReasonixStub(t, root, "1.18.0")
	t.Setenv("COAGENTS_ACP_COMMAND", "")
	t.Setenv("PATH", probePATH(""))
	boot := New(Options{
		GlobalDir: t.TempDir(), DriverRoot: t.TempDir(),
		Manifests: map[string]*calibration.Manifest{"acp-reasonix": testCert(t, "reasonix", cli, "1.18.0")},
	})
	inst := discovery.Instance{
		ID: "inst-reasonix", Vendor: "reasonix", DriverID: "acp-reasonix", Label: "Reasonix",
		Path: cli, Version: "reasonix v1.18.0", Status: agent.AgentAvailable,
		Caps: agent.Caps{JSONStream: true, Resume: true, Sandbox: true},
	}
	agents, err := boot.BuildAgents([]discovery.Instance{inst})
	if err != nil {
		t.Fatalf("BuildAgents(reasonix built-in): %v", err)
	}
	ag, ok := agents[inst.ID].(*acpInstanceAgent)
	if !ok {
		t.Fatalf("agents[%s] = %T, want *acpInstanceAgent", inst.ID, agents[inst.ID])
	}
	d, err := ag.driverFor("coder.c1")
	if err != nil {
		t.Fatalf("driverFor(reasonix): %v", err)
	}
	if got, want := d.CommandLine(), []string{cli, "acp"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("reasonix ACP driver CommandLine = %v, want %v", got, want)
	}
}

func TestBuildAgentsACPModeSandboxFlagFromCert(t *testing.T) {
	root := t.TempDir()
	bridge := filepath.Join(root, "acp-bridge")
	writeTestFile(t, bridge, "fake bridge", 0o755)
	t.Setenv("COAGENTS_ACP_COMMAND", "")
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	inst := discovery.Instance{
		ID: "inst-acp", Vendor: "claude", DriverID: "acp-claude", Label: "Claude Code",
		Path: filepath.Join(root, "claude-cli"), Version: "1.2.3", Status: agent.AgentAvailable, Bridge: bridge,
	}

	t.Run("supported cert enables mode sandbox", func(t *testing.T) {
		cert := testCert(t, "claude", bridge, "1.2.3")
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
		if !ag.modeSandbox {
			t.Fatal("CapSandbox=supported cert must enable ACP mode sandbox on the per-member drivers")
		}
	})

	t.Run("unsupported cert keeps mode sandbox off", func(t *testing.T) {
		cert := testCert(t, "claude", bridge, "1.2.3")
		cert.Capabilities[calibration.CapSandbox] = calibration.Capability{
			Tested: true, Source: calibration.SourceCanary,
			RequestDigest: "q4", ReplyDigest: "r4", State: calibration.StateUnsupported,
		}
		cert.Fallbacks[calibration.CapSandbox] = calibration.FallbackStop
		if err := cert.CertifiedAvailable(); err != nil {
			t.Fatalf("unsupported-sandbox cert should still be a valid certificate: %v", err)
		}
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
		if ag.modeSandbox {
			t.Fatal("CapSandbox=unsupported cert must not enable ACP mode sandbox")
		}
	})
}
