package driverboot

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
	"coagents/internal/agent/dsh"
	"coagents/internal/roles"
)

const (
	memberAnalyst agent.MemberID = "analyst.analyst"
	memberCoder   agent.MemberID = "coder.coder"
)

func readOnlyCaps() agent.Caps {
	return agent.Caps{JSONStream: true, Resume: true, Sandbox: true}
}

func roleAnalyst(agentID string) agent.FrozenRole {
	return agent.FrozenRole{
		RoleID: "analyst", Prompt: "analyst prompt", Sandbox: "read-only", Approval: "never",
		Member: memberAnalyst, AgentID: agentID, Model: agent.ModelChoice{Mode: "follow"},
	}
}

func roleCoder(agentID string) agent.FrozenRole {
	return agent.FrozenRole{
		RoleID: "coder", Prompt: "coder prompt", Sandbox: "workspace-write", Approval: "never",
		Member: memberCoder, AgentID: agentID, Model: agent.ModelChoice{Mode: "follow"},
	}
}

func blankBindings(frozen []agent.FrozenRole, cwd string) []agent.SessionBinding {
	out := make([]agent.SessionBinding, 0, len(frozen))
	for _, f := range frozen {
		out = append(out, agent.SessionBinding{Member: f.Member, AgentID: f.AgentID, ModelChoice: f.Model, Cwd: cwd})
	}
	return out
}

func instanceDSH(id, entry string, caps agent.Caps, models ...agent.ModelInfo) discovery.Instance {
	return discovery.Instance{
		ID: id, Vendor: "dsh", DriverID: dsh.Name, Label: "DeepSeek Harness " + id,
		Path: entry, Version: testDSHVersion, Status: agent.AgentAvailable, Caps: caps, Models: models,
	}
}

func instancePending(id, entry string) discovery.Instance {
	return discovery.Instance{
		ID: id, Vendor: "dsh", DriverID: dsh.Name, Label: "Pending " + id,
		Path: entry, Version: testDSHVersion, Status: agent.AgentPendingDriver,
		StatusReason: "尚未完成真实校准证书验证", Caps: readOnlyCaps(),
	}
}

func TestResolveBindingsSelectsDefaultAndRejectsAmbiguity(t *testing.T) {
	root := t.TempDir()
	entryA := filepath.Join(root, "dsh-a")
	entryB := filepath.Join(root, "dsh-b")
	certA := testCert(t, "dsh", entryA, testDSHVersion)
	certB := testCert(t, "dsh", entryB, testDSHVersion)
	caps := readOnlyCaps()
	instances := []discovery.Instance{
		instancePending("inst-pending", filepath.Join(root, "pending")),
		instanceDSH("inst-dsh-a", entryA, caps),
		instanceDSH("inst-dsh-b", entryB, caps),
	}
	perms := map[string]string{"read-only": "ro-preset", "workspace-write": "ws-preset"}
	frozen := []agent.FrozenRole{roleAnalyst(""), roleCoder("")}
	bindings := blankBindings(frozen, root)
	bindingsBefore := append([]agent.SessionBinding(nil), bindings...)
	frozenBefore := append([]agent.FrozenRole(nil), frozen...)

	t.Run("empty hint takes first available; non-default member inherits", func(t *testing.T) {
		boot := New(Options{
			GlobalDir:       t.TempDir(),
			PermissionModes: perms,
			Manifests:       map[string]*calibration.Manifest{"dsh-native": certA},
		})
		resolved, err := boot.ResolveBindings(frozen, bindings, "analyst", memberAnalyst, "", instances)
		if err != nil {
			t.Fatalf("ResolveBindings: %v", err)
		}
		if len(resolved) != 2 {
			t.Fatalf("resolved len = %d, want 2", len(resolved))
		}
		for i, wantMember := range []agent.MemberID{memberAnalyst, memberCoder} {
			b := resolved[i]
			if b.Member != wantMember {
				t.Fatalf("resolved[%d].Member = %s, want %s", i, b.Member, wantMember)
			}
			if b.AgentID != "inst-dsh-a" {
				t.Fatalf("resolved[%d].AgentID = %q, want first available inst-dsh-a", i, b.AgentID)
			}
			if b.Driver != dsh.Name {
				t.Fatalf("resolved[%d].Driver = %q, want %q", i, b.Driver, dsh.Name)
			}
			wantModel := agent.ModelChoice{Mode: "follow", InstanceID: "inst-dsh-a"}
			if b.ModelChoice != wantModel {
				t.Fatalf("resolved[%d].ModelChoice = %+v, want %+v", i, b.ModelChoice, wantModel)
			}
			if b.ModelObserved.EntryVersion != testDSHVersion {
				t.Fatalf("resolved[%d].ModelObserved.EntryVersion = %q, want %q", i, b.ModelObserved.EntryVersion, testDSHVersion)
			}
			if b.Cwd != root || b.SessionID != "" {
				t.Fatalf("resolved[%d] must preserve Cwd/SessionID: %+v", i, b)
			}
		}
		if !reflect.DeepEqual(bindings, bindingsBefore) || !reflect.DeepEqual(frozen, frozenBefore) {
			t.Fatalf("ResolveBindings must not mutate input slices")
		}
		if &resolved[0] == &bindings[0] {
			t.Fatalf("ResolveBindings must return a new slice")
		}
	})

	t.Run("hint selects second instance with matching cert", func(t *testing.T) {
		boot := New(Options{
			GlobalDir:       t.TempDir(),
			PermissionModes: perms,
			Manifests:       map[string]*calibration.Manifest{"dsh-native": certB},
		})
		resolved, err := boot.ResolveBindings(frozen[:1], blankBindings(frozen[:1], root), "analyst", memberAnalyst, "inst-dsh-b", instances)
		if err != nil {
			t.Fatalf("ResolveBindings: %v", err)
		}
		if len(resolved) != 1 || resolved[0].AgentID != "inst-dsh-b" || resolved[0].Driver != dsh.Name {
			t.Fatalf("hint must select inst-dsh-b: %+v", resolved)
		}
		if resolved[0].ModelChoice.InstanceID != "inst-dsh-b" {
			t.Fatalf("ModelChoice.InstanceID must normalize to instance ID: %+v", resolved[0].ModelChoice)
		}
	})

	t.Run("driver kind hint is ambiguous with multiple instances", func(t *testing.T) {
		boot := New(Options{
			GlobalDir:       t.TempDir(),
			PermissionModes: perms,
			Manifests:       map[string]*calibration.Manifest{"dsh-native": certA},
		})
		got, err := boot.ResolveBindings(frozen[:1], blankBindings(frozen[:1], root), "analyst", memberAnalyst, dsh.Name, instances)
		if err == nil {
			t.Fatalf("driver-kind hint matching multiple instances must be rejected, got %+v", got)
		}
		if got != nil {
			t.Fatalf("on error want nil bindings, got %+v", got)
		}
		for _, want := range []string{dsh.Name, "inst-pending", "inst-dsh-a", "inst-dsh-b", "多个"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("ambiguity error %q missing %q", err, want)
			}
		}
	})

	t.Run("pending hint rejected by status", func(t *testing.T) {
		boot := New(Options{
			GlobalDir:       t.TempDir(),
			PermissionModes: perms,
			Manifests:       map[string]*calibration.Manifest{"dsh-native": certA},
		})
		_, err := boot.ResolveBindings(frozen[:1], blankBindings(frozen[:1], root), "analyst", memberAnalyst, "inst-pending", instances)
		if err == nil {
			t.Fatalf("pending instance must be rejected")
		}
		for _, want := range []string{"inst-pending", "pending-driver", "尚未完成真实校准证书验证"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("pending error %q missing %q", err, want)
			}
		}
	})

	t.Run("second available instance without matching cert rejected", func(t *testing.T) {
		boot := New(Options{
			GlobalDir:       t.TempDir(),
			PermissionModes: perms,
			Manifests:       map[string]*calibration.Manifest{"dsh-native": certA},
		})
		_, err := boot.ResolveBindings(frozen[:1], blankBindings(frozen[:1], root), "analyst", memberAnalyst, "inst-dsh-b", instances)
		if err == nil {
			t.Fatalf("instance without matching cert must be rejected")
		}
		for _, want := range []string{"inst-dsh-b", "校准证书"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("cert error %q missing %q", err, want)
			}
		}
	})
}

func TestResolveBindingsSelectorPriority(t *testing.T) {
	root := t.TempDir()
	entryA := filepath.Join(root, "dsh-a")
	entryB := filepath.Join(root, "dsh-b")
	certA := testCert(t, "dsh", entryA, testDSHVersion)
	certB := testCert(t, "dsh", entryB, testDSHVersion)
	caps := readOnlyCaps()
	instances := []discovery.Instance{
		instancePending("inst-pending", filepath.Join(root, "pending")),
		instanceDSH("inst-dsh-a", entryA, caps),
		instanceDSH("inst-dsh-b", entryB, caps),
	}
	perms := map[string]string{"read-only": "ro-preset", "workspace-write": "ws-preset"}
	bootA := New(Options{GlobalDir: t.TempDir(), PermissionModes: perms, Manifests: map[string]*calibration.Manifest{"dsh-native": certA}})
	bootB := New(Options{GlobalDir: t.TempDir(), PermissionModes: perms, Manifests: map[string]*calibration.Manifest{"dsh-native": certB}})

	t.Run("role.AgentID wins over binding and hint", func(t *testing.T) {
		frozen := []agent.FrozenRole{roleAnalyst("inst-dsh-a")}
		bindings := []agent.SessionBinding{{
			Member: memberAnalyst, AgentID: "inst-pending", ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "inst-dsh-b"},
		}}
		resolved, err := bootA.ResolveBindings(frozen, bindings, "analyst", memberAnalyst, "inst-pending", instances)
		if err != nil {
			t.Fatalf("ResolveBindings: %v", err)
		}
		if resolved[0].AgentID != "inst-dsh-a" {
			t.Fatalf("role.AgentID must win, got %q", resolved[0].AgentID)
		}
	})

	t.Run("binding.AgentID wins over ModelChoice.InstanceID and hint", func(t *testing.T) {
		frozen := []agent.FrozenRole{roleAnalyst("")}
		bindings := []agent.SessionBinding{{
			Member: memberAnalyst, AgentID: "inst-dsh-a", ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "inst-pending"},
		}}
		resolved, err := bootA.ResolveBindings(frozen, bindings, "analyst", memberAnalyst, "inst-pending", instances)
		if err != nil {
			t.Fatalf("ResolveBindings: %v", err)
		}
		if resolved[0].AgentID != "inst-dsh-a" {
			t.Fatalf("binding.AgentID must win, got %q", resolved[0].AgentID)
		}
	})

	t.Run("ModelChoice.InstanceID wins over hint", func(t *testing.T) {
		frozen := []agent.FrozenRole{roleAnalyst("")}
		bindings := []agent.SessionBinding{{
			Member: memberAnalyst, ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "inst-dsh-a"},
		}}
		resolved, err := bootA.ResolveBindings(frozen, bindings, "analyst", memberAnalyst, "inst-pending", instances)
		if err != nil {
			t.Fatalf("ResolveBindings: %v", err)
		}
		if resolved[0].AgentID != "inst-dsh-a" {
			t.Fatalf("ModelChoice.InstanceID must win, got %q", resolved[0].AgentID)
		}
	})

	t.Run("unique driver kind selector resolves", func(t *testing.T) {
		frozen := []agent.FrozenRole{roleAnalyst("")}
		single := []discovery.Instance{instanceDSH("inst-dsh-a", entryA, caps)}
		resolved, err := bootA.ResolveBindings(frozen, blankBindings(frozen, root), "analyst", memberAnalyst, dsh.Name, single)
		if err != nil {
			t.Fatalf("ResolveBindings: %v", err)
		}
		if resolved[0].AgentID != "inst-dsh-a" {
			t.Fatalf("unique kind selector must resolve, got %q", resolved[0].AgentID)
		}
	})

	t.Run("non-default member inherits explicit default instance", func(t *testing.T) {
		frozen := []agent.FrozenRole{roleAnalyst("inst-dsh-b"), roleCoder("")}
		resolved, err := bootB.ResolveBindings(frozen, blankBindings(frozen, root), "analyst", memberAnalyst, "inst-pending", instances)
		if err != nil {
			t.Fatalf("ResolveBindings: %v", err)
		}
		for i := range resolved {
			if resolved[i].AgentID != "inst-dsh-b" {
				t.Fatalf("resolved[%d].AgentID = %q, want inherited explicit default inst-dsh-b", i, resolved[i].AgentID)
			}
		}
	})

	t.Run("non-default explicit pending selector is rejected, not inherited", func(t *testing.T) {
		frozen := []agent.FrozenRole{roleAnalyst(""), roleCoder("inst-pending")}
		_, err := bootA.ResolveBindings(frozen, blankBindings(frozen, root), "analyst", memberAnalyst, "", instances)
		if err == nil {
			t.Fatalf("explicit failing non-default selector must be rejected")
		}
		for _, want := range []string{"coder.coder", "inst-pending", "pending-driver"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("non-default error %q missing %q", err, want)
			}
		}
	})
}

func TestResolveBindingsModelChoices(t *testing.T) {
	root := t.TempDir()
	entryA := filepath.Join(root, "dsh-a")
	certA := testCert(t, "dsh", entryA, testDSHVersion)
	perms := map[string]string{"read-only": "ro-preset", "workspace-write": "ws-preset"}
	models := []agent.ModelInfo{{ID: "model-good"}}
	modelInst := instanceDSH("inst-dsh-a", entryA, agent.Caps{Sandbox: true, ModelOverride: true}, models...)
	noOverride := instanceDSH("inst-dsh-a", entryA, agent.Caps{Sandbox: true}, models...)
	otherCatalog := instanceDSH("inst-dsh-a", entryA, agent.Caps{Sandbox: true, ModelOverride: true}, agent.ModelInfo{ID: "model-other"})
	boot := New(Options{GlobalDir: t.TempDir(), PermissionModes: perms, Manifests: map[string]*calibration.Manifest{"dsh-native": certA}})
	frozen := []agent.FrozenRole{roleAnalyst("")}

	t.Run("binding pick accepted and normalized to instance ID", func(t *testing.T) {
		bindings := []agent.SessionBinding{{
			Member: memberAnalyst, ModelChoice: agent.ModelChoice{Mode: "pick", InstanceID: dsh.Name, Selected: "model-good"},
		}}
		resolved, err := boot.ResolveBindings(frozen, bindings, "analyst", memberAnalyst, "", []discovery.Instance{modelInst})
		if err != nil {
			t.Fatalf("ResolveBindings: %v", err)
		}
		want := agent.ModelChoice{Mode: "pick", InstanceID: "inst-dsh-a", Selected: "model-good"}
		if resolved[0].ModelChoice != want {
			t.Fatalf("ModelChoice = %+v, want %+v", resolved[0].ModelChoice, want)
		}
	})

	t.Run("role pick used when binding follows", func(t *testing.T) {
		f := frozen[0]
		f.Model = agent.ModelChoice{Mode: "pick", Selected: "model-good"}
		bindings := []agent.SessionBinding{{Member: memberAnalyst, AgentID: "inst-dsh-a", ModelChoice: agent.ModelChoice{Mode: "follow"}}}
		resolved, err := boot.ResolveBindings([]agent.FrozenRole{f}, bindings, "analyst", memberAnalyst, "", []discovery.Instance{modelInst})
		if err != nil {
			t.Fatalf("ResolveBindings: %v", err)
		}
		want := agent.ModelChoice{Mode: "pick", InstanceID: "inst-dsh-a", Selected: "model-good"}
		if resolved[0].ModelChoice != want {
			t.Fatalf("ModelChoice = %+v, want %+v", resolved[0].ModelChoice, want)
		}
	})

	t.Run("follow clears stale selected", func(t *testing.T) {
		bindings := []agent.SessionBinding{{
			Member: memberAnalyst, AgentID: "inst-dsh-a", ModelChoice: agent.ModelChoice{Mode: "follow", Selected: "stale"},
		}}
		resolved, err := boot.ResolveBindings(frozen, bindings, "analyst", memberAnalyst, "", []discovery.Instance{modelInst})
		if err != nil {
			t.Fatalf("ResolveBindings: %v", err)
		}
		want := agent.ModelChoice{Mode: "follow", InstanceID: "inst-dsh-a"}
		if resolved[0].ModelChoice != want {
			t.Fatalf("ModelChoice = %+v, want %+v", resolved[0].ModelChoice, want)
		}
	})

	t.Run("pick with empty selected rejected", func(t *testing.T) {
		bindings := []agent.SessionBinding{{
			Member: memberAnalyst, AgentID: "inst-dsh-a", ModelChoice: agent.ModelChoice{Mode: "pick", Selected: ""},
		}}
		_, err := boot.ResolveBindings(frozen, bindings, "analyst", memberAnalyst, "", []discovery.Instance{modelInst})
		if err == nil {
			t.Fatalf("pick with empty Selected must be rejected")
		}
		for _, want := range []string{"pick", "模型 ID 为空"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("pick empty error %q missing %q", err, want)
			}
		}
	})

	t.Run("dsh pick without ModelOverride rejected", func(t *testing.T) {
		bindings := []agent.SessionBinding{{
			Member: memberAnalyst, AgentID: "inst-dsh-a", ModelChoice: agent.ModelChoice{Mode: "pick", Selected: "model-good"},
		}}
		_, err := boot.ResolveBindings(frozen, bindings, "analyst", memberAnalyst, "", []discovery.Instance{noOverride})
		if err == nil {
			t.Fatalf("dsh pick without ModelOverride must be rejected")
		}
		for _, want := range []string{"Caps.ModelOverride", "model-good"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("model override error %q missing %q", err, want)
			}
		}
	})

	t.Run("pick outside catalog rejected", func(t *testing.T) {
		bindings := []agent.SessionBinding{{
			Member: memberAnalyst, AgentID: "inst-dsh-a", ModelChoice: agent.ModelChoice{Mode: "pick", Selected: "model-good"},
		}}
		_, err := boot.ResolveBindings(frozen, bindings, "analyst", memberAnalyst, "", []discovery.Instance{otherCatalog})
		if err == nil {
			t.Fatalf("pick outside catalog must be rejected")
		}
		for _, want := range []string{"model-good", "不在实例"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("catalog error %q missing %q", err, want)
			}
		}
	})
}

func TestResolveBindingsFailClosed(t *testing.T) {
	root := t.TempDir()
	entryA := filepath.Join(root, "dsh-a")
	entryB := filepath.Join(root, "dsh-b")
	entryPending := filepath.Join(root, "dsh-pending")
	certA := testCert(t, "dsh", entryA, testDSHVersion)
	certB := testCert(t, "dsh", entryB, testDSHVersion)
	caps := readOnlyCaps()
	perms := map[string]string{"read-only": "ro-preset", "workspace-write": "ws-preset"}
	newBoot := func(manifests map[string]*calibration.Manifest, permissionModes map[string]string) *Boot {
		return New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir(), Manifests: manifests, PermissionModes: permissionModes})
	}

	type failCase struct {
		name          string
		boot          *Boot
		instances     []discovery.Instance
		frozen        []agent.FrozenRole
		bindings      []agent.SessionBinding
		defaultRole   string
		defaultMember agent.MemberID
		hint          string
		want          []string
	}
	single := func(boot *Boot, instances []discovery.Instance, hint string, want ...string) failCase {
		frozen := []agent.FrozenRole{roleAnalyst("")}
		return failCase{
			boot: boot, instances: instances, frozen: frozen, bindings: blankBindings(frozen, root),
			defaultRole: "analyst", defaultMember: memberAnalyst, hint: hint, want: want,
		}
	}

	broken := instanceDSH("inst-broken", entryA, caps)
	broken.Status = agent.AgentBroken
	broken.StatusReason = "必需入口不兼容"
	uninstalled := instanceDSH("inst-gone", entryA, caps)
	uninstalled.Status = agent.AgentUninstalled
	uninstalled.StatusReason = "未安装"
	noSandbox := instanceDSH("inst-dsh-a", entryA, caps)
	noSandbox.Caps.Sandbox = false
	unknownKind := instanceDSH("inst-unknown", entryA, caps)
	unknownKind.DriverID = "other-driver"

	coderFrozen := []agent.FrozenRole{roleCoder("")}
	coderBindings := blankBindings(coderFrozen, root)
	askFrozen := []agent.FrozenRole{roleAnalyst("")}
	askFrozen[0].Approval = "ask"
	disabledFrozen := []agent.FrozenRole{roleAnalyst(""), roleCoder("")}
	disabledFrozen[1].Disabled = true
	missingMemberFrozen := []agent.FrozenRole{roleAnalyst(""), roleCoder("")}
	missingMemberBindings := blankBindings([]agent.FrozenRole{roleAnalyst(""), roleCoder("")}, root)[:1]
	nonDefaultFrozen := []agent.FrozenRole{roleAnalyst(""), roleCoder("inst-pending")}
	dshAOnly := []discovery.Instance{instanceDSH("inst-dsh-a", entryA, caps)}
	pendingOnly := []discovery.Instance{instancePending("inst-pending", entryPending)}

	cases := []failCase{
		single(newBoot(map[string]*calibration.Manifest{"dsh-native": certA}, perms),
			[]discovery.Instance{instancePending("inst-pending", entryPending), instanceDSH("inst-dsh-a", entryA, caps)},
			"inst-pending", "inst-pending", "pending-driver", "尚未完成真实校准证书验证"),
		single(newBoot(map[string]*calibration.Manifest{"dsh-native": certA}, perms), []discovery.Instance{broken}, "inst-broken", "inst-broken", "broken", "必需入口不兼容"),
		single(newBoot(map[string]*calibration.Manifest{"dsh-native": certA}, perms), []discovery.Instance{uninstalled}, "inst-gone", "inst-gone", "uninstalled", "未安装"),
		single(newBoot(nil, perms), dshAOnly, "", "inst-dsh-a", "校准证书", "entry="+entryA),
		single(newBoot(map[string]*calibration.Manifest{"dsh-native": certB}, perms), dshAOnly, "", "inst-dsh-a", "校准证书", "entry="+entryA),
		single(newBoot(map[string]*calibration.Manifest{"dsh-native": certA}, perms), []discovery.Instance{noSandbox}, "", "inst-dsh-a", "Caps.Sandbox", "read-only"),
		{
			name: "dsh approval ask rejected", boot: newBoot(map[string]*calibration.Manifest{"dsh-native": certA}, perms),
			instances: dshAOnly, frozen: askFrozen, bindings: blankBindings(askFrozen, root),
			defaultRole: "analyst", defaultMember: memberAnalyst, hint: "",
			want: []string{"analyst.analyst", "approval=ask", "RequestApproval"},
		},
		{
			name: "default member not in default role rejected", boot: newBoot(map[string]*calibration.Manifest{"dsh-native": certA}, perms),
			instances: dshAOnly, frozen: []agent.FrozenRole{roleAnalyst("")}, bindings: blankBindings([]agent.FrozenRole{roleAnalyst("")}, root),
			defaultRole: "coder", defaultMember: memberAnalyst, hint: "",
			want: []string{"默认成员", "不属于启用的默认角色"},
		},
		{
			name: "dsh missing sandbox mapping rejected", boot: newBoot(map[string]*calibration.Manifest{"dsh-native": certA}, map[string]string{"read-only": "ro-preset"}),
			instances: dshAOnly, frozen: coderFrozen, bindings: coderBindings,
			defaultRole: "coder", defaultMember: memberCoder, hint: "",
			want: []string{"coder.coder", "workspace-write", "PermissionModes"},
		},
		single(newBoot(map[string]*calibration.Manifest{"dsh-native": certA}, perms), dshAOnly, "no-such-instance", "no-such-instance", "未匹配"),
		single(newBoot(map[string]*calibration.Manifest{"dsh-native": certA}, perms), pendingOnly, "", "没有 available", "inst-pending", "pending-driver"),
		single(newBoot(map[string]*calibration.Manifest{"dsh-native": certA}, perms), []discovery.Instance{unknownKind}, "inst-unknown", "inst-unknown", "不受支持", "other-driver"),
		{
			name: "non-default explicit pending selector rejected", boot: newBoot(map[string]*calibration.Manifest{"dsh-native": certA}, perms),
			instances: []discovery.Instance{instanceDSH("inst-dsh-a", entryA, caps), instancePending("inst-pending", entryPending)},
			frozen:    nonDefaultFrozen, bindings: blankBindings(nonDefaultFrozen, root),
			defaultRole: "analyst", defaultMember: memberAnalyst, hint: "",
			want: []string{"coder.coder", "inst-pending", "pending-driver"},
		},
		{
			name: "disabled member binding rejected by roles", boot: newBoot(map[string]*calibration.Manifest{"dsh-native": certA}, perms),
			instances: dshAOnly, frozen: disabledFrozen, bindings: blankBindings(disabledFrozen, root),
			defaultRole: "analyst", defaultMember: memberAnalyst, hint: "",
			want: []string{"coder.coder", "已停用"},
		},
		{
			name: "missing enabled member binding rejected by roles", boot: newBoot(map[string]*calibration.Manifest{"dsh-native": certA}, perms),
			instances: dshAOnly, frozen: missingMemberFrozen, bindings: missingMemberBindings,
			defaultRole: "analyst", defaultMember: memberAnalyst, hint: "",
			want: []string{"coder.coder", "漏绑定"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.boot.ResolveBindings(c.frozen, c.bindings, c.defaultRole, c.defaultMember, c.hint, c.instances)
			if err == nil {
				t.Fatalf("want error, got %+v", got)
			}
			if got != nil {
				t.Fatalf("on error want nil bindings, got %+v", got)
			}
			for _, want := range c.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q missing %q", err, want)
				}
			}
		})
	}
}

func TestResolveBindingsACPRejectsClosedCapabilities(t *testing.T) {
	root := t.TempDir()
	bridge := filepath.Join(root, "acp-bridge")
	writeTestFile(t, bridge, "fake bridge", 0o755)
	cli := filepath.Join(root, "claude-cli")
	acpCert := testCert(t, "claude", bridge, "1.2.3")
	otherCert := testCert(t, "claude", filepath.Join(root, "other-bridge"), "1.2.3")
	t.Setenv("COAGENTS_ACP_COMMAND", "")
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	newBoot := func(certs map[string]*calibration.Manifest) *Boot {
		return New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir(), Manifests: certs})
	}
	acpInstance := func(bridgePath string) discovery.Instance {
		return discovery.Instance{
			ID: "inst-acp", Vendor: "claude", DriverID: "acp-claude", Label: "Claude Code",
			Path: cli, Version: "1.2.3", Status: agent.AgentAvailable, Bridge: bridgePath,
		}
	}
	frozen := []agent.FrozenRole{roleAnalyst("")}
	bindings := blankBindings(frozen, root)

	t.Run("non-empty sandbox rejected", func(t *testing.T) {
		boot := newBoot(map[string]*calibration.Manifest{"acp-claude": acpCert})
		got, err := boot.ResolveBindings(frozen, bindings, "analyst", memberAnalyst, "", []discovery.Instance{acpInstance(bridge)})
		if err == nil {
			t.Fatalf("ACP with non-empty sandbox must be rejected, got %+v", got)
		}
		for _, want := range []string{"inst-acp", "Caps.Sandbox", "read-only"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("ACP sandbox error %q missing %q", err, want)
			}
		}
	})

	t.Run("missing bridge argv rejected", func(t *testing.T) {
		boot := newBoot(map[string]*calibration.Manifest{"acp-claude": acpCert})
		_, err := boot.ResolveBindings(frozen, bindings, "analyst", memberAnalyst, "", []discovery.Instance{acpInstance("")})
		if err == nil {
			t.Fatalf("ACP without bridge argv must be rejected")
		}
		for _, want := range []string{"inst-acp", "ACP 桥接启动命令"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("ACP argv error %q missing %q", err, want)
			}
		}
	})

	t.Run("mismatched bridge cert rejected", func(t *testing.T) {
		boot := newBoot(map[string]*calibration.Manifest{"acp-claude": otherCert})
		_, err := boot.ResolveBindings(frozen, bindings, "analyst", memberAnalyst, "", []discovery.Instance{acpInstance(bridge)})
		if err == nil {
			t.Fatalf("ACP with mismatched cert must be rejected")
		}
		for _, want := range []string{"inst-acp", "校准证书", "acp-claude"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("ACP cert error %q missing %q", err, want)
			}
		}
	})
}

func TestResolveBindingsBuiltinRolesWithPermissions(t *testing.T) {
	root := t.TempDir()
	entryA := filepath.Join(root, "dsh-a")
	certA := testCert(t, "dsh", entryA, testDSHVersion)
	tpls, err := roles.Builtins()
	if err != nil {
		t.Fatalf("roles.Builtins: %v", err)
	}
	frozen, err := roles.Freeze(tpls...)
	if err != nil {
		t.Fatalf("roles.Freeze: %v", err)
	}
	if len(frozen) != 3 {
		t.Fatalf("builtin frozen roles = %d, want 3", len(frozen))
	}
	boot := New(Options{
		GlobalDir:       t.TempDir(),
		PermissionModes: map[string]string{"read-only": "ro-preset", "workspace-write": "ws-preset"},
		Manifests:       map[string]*calibration.Manifest{"dsh-native": certA},
	})
	instances := []discovery.Instance{instanceDSH("inst-dsh-a", entryA, readOnlyCaps())}
	resolved, err := boot.ResolveBindings(frozen, blankBindings(frozen, root), "analyst", "analyst.analyst", "", instances)
	if err != nil {
		t.Fatalf("ResolveBindings(builtin roles): %v", err)
	}
	wantMembers := []agent.MemberID{"analyst.analyst", "coder.coder", "reviewer.reviewer"}
	for i, wantMember := range wantMembers {
		if resolved[i].Member != wantMember {
			t.Fatalf("resolved[%d].Member = %s, want %s", i, resolved[i].Member, wantMember)
		}
		if resolved[i].AgentID != "inst-dsh-a" || resolved[i].Driver != dsh.Name {
			t.Fatalf("resolved[%d] = %+v, want inherited inst-dsh-a/dsh-native", i, resolved[i])
		}
		if resolved[i].ModelChoice.InstanceID != "inst-dsh-a" {
			t.Fatalf("resolved[%d].ModelChoice.InstanceID = %q", i, resolved[i].ModelChoice.InstanceID)
		}
	}
}

func TestResolveBindingsReasonixBuiltinArgv(t *testing.T) {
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
	frozen := []agent.FrozenRole{roleAnalyst("inst-reasonix")}
	resolved, err := boot.ResolveBindings(frozen, blankBindings(frozen, root), "analyst", memberAnalyst, "", []discovery.Instance{inst})
	if err != nil {
		t.Fatalf("ResolveBindings(reasonix built-in argv): %v", err)
	}
	if resolved[0].AgentID != inst.ID || resolved[0].Driver != "acp-reasonix" || resolved[0].ModelObserved.EntryVersion != inst.Version {
		t.Fatalf("resolved reasonix binding = %+v, want AgentID=%s Driver=acp-reasonix EntryVersion=%s", resolved[0], inst.ID, inst.Version)
	}
}
