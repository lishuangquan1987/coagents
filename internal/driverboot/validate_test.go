package driverboot

import (
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
)

type validateFixture struct {
	boot      *Boot
	instances []discovery.Instance
	frozen    []agent.FrozenRole
	resolved  []agent.SessionBinding
	root      string
	entryA    string
	entryB    string
}

func newValidateFixture(t *testing.T) *validateFixture {
	t.Helper()
	root := t.TempDir()
	entryA := filepath.Join(root, "dsh-a")
	entryB := filepath.Join(root, "dsh-b")
	certA := testCert(t, "dsh", entryA, testDSHVersion)
	caps := readOnlyCaps()
	instances := []discovery.Instance{
		instancePending("inst-pending", filepath.Join(root, "pending")),
		instanceDSH("inst-dsh-a", entryA, caps),
		instanceDSH("inst-dsh-b", entryB, caps),
	}
	boot := New(Options{
		GlobalDir:       t.TempDir(),
		PermissionModes: map[string]string{"read-only": "ro-preset", "workspace-write": "ws-preset"},
		Manifests:       map[string]*calibration.Manifest{"dsh-native": certA},
	})
	frozen := []agent.FrozenRole{roleAnalyst(""), roleCoder("")}
	resolved, err := boot.ResolveBindings(frozen, blankBindings(frozen, root), "analyst", memberAnalyst, "", instances)
	if err != nil {
		t.Fatalf("fixture ResolveBindings: %v", err)
	}
	return &validateFixture{boot: boot, instances: instances, frozen: frozen, resolved: resolved, root: root, entryA: entryA, entryB: entryB}
}

func copyBindings(in []agent.SessionBinding) []agent.SessionBinding {
	return append([]agent.SessionBinding(nil), in...)
}

func copyFrozen(in []agent.FrozenRole) []agent.FrozenRole {
	return append([]agent.FrozenRole(nil), in...)
}

func copyInstances(in []discovery.Instance) []discovery.Instance {
	return append([]discovery.Instance(nil), in...)
}

func TestValidateBindingsRevalidatesFrozenOnly(t *testing.T) {
	t.Run("unchanged snapshot passes", func(t *testing.T) {
		f := newValidateFixture(t)
		if err := f.boot.ValidateBindings(f.frozen, f.resolved, "analyst", f.instances); err != nil {
			t.Fatalf("ValidateBindings: %v", err)
		}
	})

	t.Run("instance becomes pending lists member and reason", func(t *testing.T) {
		f := newValidateFixture(t)
		instances := copyInstances(f.instances)
		for i := range instances {
			if instances[i].ID == "inst-dsh-a" {
				instances[i].Status = agent.AgentPendingDriver
				instances[i].StatusReason = "校准证书已过期"
			}
		}
		err := f.boot.ValidateBindings(f.frozen, f.resolved, "analyst", instances)
		if err == nil {
			t.Fatalf("ValidateBindings must reject pending instance")
		}
		for _, want := range []string{"analyst.analyst", "inst-dsh-a", "pending-driver", "校准证书已过期"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})

	t.Run("missing cert fails", func(t *testing.T) {
		f := newValidateFixture(t)
		noCert := New(Options{GlobalDir: t.TempDir(), PermissionModes: map[string]string{"read-only": "ro", "workspace-write": "ws"}})
		err := noCert.ValidateBindings(f.frozen, f.resolved, "analyst", f.instances)
		if err == nil {
			t.Fatalf("ValidateBindings without certs must fail")
		}
		for _, want := range []string{"inst-dsh-a", "校准证书"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})

	t.Run("missing permission mapping fails", func(t *testing.T) {
		f := newValidateFixture(t)
		certA := testCert(t, "dsh", f.entryA, testDSHVersion)
		noPerms := New(Options{GlobalDir: t.TempDir(), Manifests: map[string]*calibration.Manifest{"dsh-native": certA}})
		err := noPerms.ValidateBindings(f.frozen, f.resolved, "analyst", f.instances)
		if err == nil {
			t.Fatalf("ValidateBindings without PermissionModes must fail")
		}
		for _, want := range []string{"analyst.analyst", "read-only", "PermissionModes"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})

	t.Run("lost Caps.Sandbox fails", func(t *testing.T) {
		f := newValidateFixture(t)
		instances := copyInstances(f.instances)
		for i := range instances {
			if instances[i].ID == "inst-dsh-a" {
				instances[i].Caps.Sandbox = false
			}
		}
		err := f.boot.ValidateBindings(f.frozen, f.resolved, "analyst", instances)
		if err == nil {
			t.Fatalf("ValidateBindings must reject lost Caps.Sandbox")
		}
		for _, want := range []string{"analyst.analyst", "Caps.Sandbox", "read-only"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})

	t.Run("driver kind drift fails", func(t *testing.T) {
		f := newValidateFixture(t)
		bindings := copyBindings(f.resolved)
		bindings[0].Driver = "acp-claude"
		err := f.boot.ValidateBindings(f.frozen, bindings, "analyst", f.instances)
		if err == nil {
			t.Fatalf("ValidateBindings must reject driver drift")
		}
		for _, want := range []string{"analyst.analyst", "驱动种类", "不一致"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})

	t.Run("ModelChoice instance drift fails", func(t *testing.T) {
		f := newValidateFixture(t)
		bindings := copyBindings(f.resolved)
		bindings[0].ModelChoice.InstanceID = "inst-dsh-b"
		err := f.boot.ValidateBindings(f.frozen, bindings, "analyst", f.instances)
		if err == nil {
			t.Fatalf("ValidateBindings must reject ModelChoice instance drift")
		}
		for _, want := range []string{"analyst.analyst", "ModelChoice.InstanceID", "不一致"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})

	t.Run("missing AgentID never re-resolves selector", func(t *testing.T) {
		f := newValidateFixture(t)
		frozen := copyFrozen(f.frozen)
		frozen[0].AgentID = "inst-dsh-a" // 即使 role 仍带显式 selector，也不得重新解析
		bindings := copyBindings(f.resolved)
		bindings[0].AgentID = ""
		err := f.boot.ValidateBindings(frozen, bindings, "analyst", f.instances)
		if err == nil {
			t.Fatalf("ValidateBindings with empty frozen AgentID must fail instead of re-resolving")
		}
		for _, want := range []string{"analyst.analyst", "缺少 AgentID"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})

	t.Run("unknown frozen instance fails", func(t *testing.T) {
		f := newValidateFixture(t)
		bindings := copyBindings(f.resolved)
		bindings[0].AgentID = "inst-ghost"
		err := f.boot.ValidateBindings(f.frozen, bindings, "analyst", f.instances)
		if err == nil {
			t.Fatalf("ValidateBindings with unknown instance must fail")
		}
		for _, want := range []string{"analyst.analyst", "inst-ghost", "不在登记列表"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})

	t.Run("missing binding for enabled member fails", func(t *testing.T) {
		f := newValidateFixture(t)
		err := f.boot.ValidateBindings(f.frozen, f.resolved[:1], "analyst", f.instances)
		if err == nil {
			t.Fatalf("ValidateBindings must reject missing enabled member binding")
		}
		for _, want := range []string{"coder.coder", "漏绑定"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})

	t.Run("disabled member binding rejected by roles", func(t *testing.T) {
		f := newValidateFixture(t)
		frozen := copyFrozen(f.frozen)
		frozen[1].Disabled = true
		err := f.boot.ValidateBindings(frozen, f.resolved, "analyst", f.instances)
		if err == nil {
			t.Fatalf("ValidateBindings must reject binding for disabled member")
		}
		for _, want := range []string{"coder.coder", "已停用"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})

	t.Run("disabled default role rejected by roles", func(t *testing.T) {
		f := newValidateFixture(t)
		frozen := copyFrozen(f.frozen)
		frozen[0].Disabled = true
		err := f.boot.ValidateBindings(frozen, f.resolved, "analyst", f.instances)
		if err == nil {
			t.Fatalf("ValidateBindings must reject disabled default role")
		}
		for _, want := range []string{"默认角色", "已停用"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
	})
}

func TestValidateBindingsModelCatalogChange(t *testing.T) {
	root := t.TempDir()
	entryA := filepath.Join(root, "dsh-a")
	certA := testCert(t, "dsh", entryA, testDSHVersion)
	caps := agent.Caps{Sandbox: true, ModelOverride: true, Resume: true}
	inst := instanceDSH("inst-dsh-a", entryA, caps, agent.ModelInfo{ID: "model-good"})
	boot := New(Options{
		GlobalDir:       t.TempDir(),
		PermissionModes: map[string]string{"read-only": "ro-preset"},
		Manifests:       map[string]*calibration.Manifest{"dsh-native": certA},
	})
	frozen := []agent.FrozenRole{roleAnalyst("")}
	bindings := []agent.SessionBinding{{
		Member: memberAnalyst, AgentID: "inst-dsh-a",
		ModelChoice: agent.ModelChoice{Mode: "pick", InstanceID: "inst-dsh-a", Selected: "model-good"},
	}}
	resolved, err := boot.ResolveBindings(frozen, bindings, "analyst", memberAnalyst, "", []discovery.Instance{inst})
	if err != nil {
		t.Fatalf("fixture ResolveBindings: %v", err)
	}
	if err := boot.ValidateBindings(frozen, resolved, "analyst", []discovery.Instance{inst}); err != nil {
		t.Fatalf("ValidateBindings(unchanged): %v", err)
	}

	changedModels := instanceDSH("inst-dsh-a", entryA, caps, agent.ModelInfo{ID: "model-other"})
	err = boot.ValidateBindings(frozen, resolved, "analyst", []discovery.Instance{changedModels})
	if err == nil {
		t.Fatalf("ValidateBindings must reject model missing from current catalog")
	}
	for _, want := range []string{"model-good", "不在实例"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("catalog error %q missing %q", err, want)
		}
	}

	noOverride := instanceDSH("inst-dsh-a", entryA, agent.Caps{Sandbox: true}, agent.ModelInfo{ID: "model-good"})
	err = boot.ValidateBindings(frozen, resolved, "analyst", []discovery.Instance{noOverride})
	if err == nil {
		t.Fatalf("ValidateBindings must reject lost ModelOverride for pick")
	}
	if !strings.Contains(err.Error(), "Caps.ModelOverride") {
		t.Fatalf("model override error = %q", err)
	}
}

func TestValidateBindingsACPArgv(t *testing.T) {
	root := t.TempDir()
	bridge := filepath.Join(root, "acp-bridge")
	writeTestFile(t, bridge, "fake bridge", 0o755)
	cert := testCert(t, "claude", bridge, "1.2.3")
	t.Setenv("COAGENTS_ACP_COMMAND", "")
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	boot := New(Options{
		GlobalDir: t.TempDir(), DriverRoot: t.TempDir(),
		Manifests: map[string]*calibration.Manifest{"acp-claude": cert},
	})
	acpInst := discovery.Instance{
		ID: "inst-acp", Vendor: "claude", DriverID: "acp-claude", Label: "Claude Code",
		Path: filepath.Join(root, "claude-cli"), Version: "1.2.3", Status: agent.AgentAvailable, Bridge: bridge,
	}
	frozen := []agent.FrozenRole{{
		RoleID: "custom", Prompt: "custom prompt", Member: "custom.custom",
		Approval: "never", Model: agent.ModelChoice{Mode: "follow"},
	}}
	resolved, err := boot.ResolveBindings(frozen, blankBindings(frozen, root), "custom", "custom.custom", "", []discovery.Instance{acpInst})
	if err != nil {
		t.Fatalf("fixture ResolveBindings(ACP, empty sandbox): %v", err)
	}
	if resolved[0].AgentID != "inst-acp" || resolved[0].Driver != "acp-claude" {
		t.Fatalf("ACP resolved binding = %+v", resolved[0])
	}
	if err := boot.ValidateBindings(frozen, resolved, "custom", []discovery.Instance{acpInst}); err != nil {
		t.Fatalf("ValidateBindings(ACP unchanged): %v", err)
	}

	noBridge := acpInst
	noBridge.Bridge = ""
	err = boot.ValidateBindings(frozen, resolved, "custom", []discovery.Instance{noBridge})
	if err == nil {
		t.Fatalf("ValidateBindings must reject ACP instance whose bridge argv disappeared")
	}
	for _, want := range []string{"inst-acp", "ACP 桥接启动命令"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("ACP argv validation error %q missing %q", err, want)
		}
	}
}
