package driverboot

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"coagents/internal/agent/discovery"
)

func newACPBin(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	return bin
}

func TestACPCommandPrecedence(t *testing.T) {
	t.Run("none", func(t *testing.T) {
		bin := newACPBin(t)
		t.Setenv("COAGENTS_ACP_COMMAND", "")
		t.Setenv("PATH", bin)
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir()})
		argv, source := boot.ACPCommand("acp-fixture", nil)
		if len(argv) != 0 || source != "none" {
			t.Fatalf("expected nil/none, got %v/%q", argv, source)
		}
	})

	t.Run("env overrides instance managed and PATH", func(t *testing.T) {
		bin := newACPBin(t)
		t.Setenv("PATH", bin)
		root := filepath.Join(t.TempDir(), "drivers")
		_, managedEntry := writeManagedActive(t, root, "acp-fixture")
		bridgePath := filepath.Join(bin, "instance-bridge")
		writeTestFile(t, bridgePath, "fake", 0o755)
		writeVersionStub(t, filepath.Join(bin, "fixture-acp"), "fixture-bridge 1.2.3")
		t.Setenv("COAGENTS_ACP_COMMAND", "my-bridge --mode fast")
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: root})
		instances := []discovery.Instance{{ID: "inst", DriverID: "acp-fixture", Bridge: bridgePath}}
		argv, source := boot.ACPCommand("acp-fixture", instances)
		if want := []string{"my-bridge", "--mode", "fast"}; !reflect.DeepEqual(argv, want) || source != "env:COAGENTS_ACP_COMMAND" {
			t.Fatalf("env must win: got %v/%q, want %v/env:COAGENTS_ACP_COMMAND (managed=%s)", argv, source, want, managedEntry)
		}
	})

	t.Run("instance Bridge path beats managed and PATH", func(t *testing.T) {
		bin := newACPBin(t)
		t.Setenv("PATH", bin)
		t.Setenv("COAGENTS_ACP_COMMAND", "")
		root := filepath.Join(t.TempDir(), "drivers")
		writeManagedActive(t, root, "acp-fixture")
		writeVersionStub(t, filepath.Join(bin, "fixture-acp"), "fixture-bridge 1.2.3")
		bridgePath := filepath.Join(t.TempDir(), "my-acp-bridge")
		writeTestFile(t, bridgePath, "fake", 0o755)
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: root})
		instances := []discovery.Instance{{ID: "inst", DriverID: "acp-fixture", Bridge: bridgePath}}
		argv, source := boot.ACPCommand("acp-fixture", instances)
		if !reflect.DeepEqual(argv, []string{bridgePath}) || source != "instance.Bridge" {
			t.Fatalf("instance.Bridge path must win: got %v/%q", argv, source)
		}
	})

	t.Run("instance Bridge PATH lookup", func(t *testing.T) {
		bin := newACPBin(t)
		t.Setenv("PATH", bin)
		t.Setenv("COAGENTS_ACP_COMMAND", "")
		writeVersionStub(t, filepath.Join(bin, "mybridge"), "fixture 1.2.3")
		lookedUp, err := exec.LookPath("mybridge")
		if err != nil {
			t.Fatalf("lookup fixture bridge in test PATH: %v", err)
		}
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir()})
		instances := []discovery.Instance{{ID: "inst", DriverID: "acp-fixture", Bridge: "mybridge"}}
		argv, source := boot.ACPCommand("acp-fixture", instances)
		if !reflect.DeepEqual(argv, []string{lookedUp}) || source != "instance.Bridge(PATH)" {
			t.Fatalf("instance.Bridge PATH lookup: got %v/%q, want [%s]/instance.Bridge(PATH)", argv, source, lookedUp)
		}
	})

	t.Run("instance sentinel acp-bridge falls through to managed", func(t *testing.T) {
		bin := newACPBin(t)
		t.Setenv("PATH", bin)
		t.Setenv("COAGENTS_ACP_COMMAND", "")
		root := filepath.Join(t.TempDir(), "drivers")
		_, entry := writeManagedActive(t, root, "acp-fixture")
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: root})
		instances := []discovery.Instance{{ID: "inst", DriverID: "acp-fixture", Bridge: "acp-bridge"}}
		argv, source := boot.ACPCommand("acp-fixture", instances)
		if !reflect.DeepEqual(argv, []string{entry}) || source != "managed:acp-fixture" {
			t.Fatalf("sentinel acp-bridge must fall through to managed: got %v/%q, want [%s]/managed:acp-fixture", argv, source, entry)
		}
	})

	t.Run("managed driverID entry beats acp-bridge and PATH", func(t *testing.T) {
		bin := newACPBin(t)
		t.Setenv("PATH", bin)
		t.Setenv("COAGENTS_ACP_COMMAND", "")
		writeVersionStub(t, filepath.Join(bin, "fixture-acp"), "fixture-bridge 1.2.3")
		root := filepath.Join(t.TempDir(), "drivers")
		_, driverEntry := writeManagedActive(t, root, "acp-fixture")
		writeManagedActive(t, root, "acp-bridge")
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: root})
		argv, source := boot.ACPCommand("acp-fixture", nil)
		if !reflect.DeepEqual(argv, []string{driverEntry}) || source != "managed:acp-fixture" {
			t.Fatalf("managed driverID active must win: got %v/%q, want [%s]/managed:acp-fixture", argv, source, driverEntry)
		}
	})

	t.Run("managed acp-bridge fallback", func(t *testing.T) {
		bin := newACPBin(t)
		t.Setenv("PATH", bin)
		t.Setenv("COAGENTS_ACP_COMMAND", "")
		root := filepath.Join(t.TempDir(), "drivers")
		_, entry := writeManagedActive(t, root, "acp-bridge")
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: root})
		argv, source := boot.ACPCommand("acp-fixture", nil)
		if !reflect.DeepEqual(argv, []string{entry}) || source != "managed:acp-bridge" {
			t.Fatalf("managed acp-bridge fallback: got %v/%q, want [%s]/managed:acp-bridge", argv, source, entry)
		}
	})

	t.Run("PATH standard bridge name", func(t *testing.T) {
		bin := newACPBin(t)
		t.Setenv("PATH", bin)
		t.Setenv("COAGENTS_ACP_COMMAND", "")
		writeVersionStub(t, filepath.Join(bin, "fixture-acp"), "fixture-bridge 1.2.3")
		lookedUp, err := exec.LookPath("fixture-acp")
		if err != nil {
			t.Fatalf("lookup fixture bridge: %v", err)
		}
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir()})
		argv, source := boot.ACPCommand("acp-fixture", nil)
		if !reflect.DeepEqual(argv, []string{lookedUp}) || source != "path:fixture-acp" {
			t.Fatalf("PATH bridge: got %v/%q, want [%s]/path:fixture-acp", argv, source, lookedUp)
		}
	})

	t.Run("PATH acp vendor name fallback", func(t *testing.T) {
		bin := newACPBin(t)
		t.Setenv("PATH", bin)
		t.Setenv("COAGENTS_ACP_COMMAND", "")
		writeVersionStub(t, filepath.Join(bin, "acp-fixture"), "fixture-bridge 1.2.3")
		lookedUp, err := exec.LookPath("acp-fixture")
		if err != nil {
			t.Fatalf("lookup acp-fixture: %v", err)
		}
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir()})
		argv, source := boot.ACPCommand("acp-fixture", nil)
		if !reflect.DeepEqual(argv, []string{lookedUp}) || source != "path:acp-fixture" {
			t.Fatalf("PATH acp-<vendor>: got %v/%q, want [%s]/path:acp-fixture", argv, source, lookedUp)
		}
	})

	t.Run("other driver instance bridge ignored", func(t *testing.T) {
		bin := newACPBin(t)
		t.Setenv("PATH", bin)
		t.Setenv("COAGENTS_ACP_COMMAND", "")
		bridgePath := filepath.Join(t.TempDir(), "other-bridge")
		writeTestFile(t, bridgePath, "fake", 0o755)
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir()})
		instances := []discovery.Instance{{ID: "other", DriverID: "acp-other", Bridge: bridgePath}}
		if argv, source := boot.ACPCommand("acp-fixture", instances); len(argv) != 0 || source != "none" {
			t.Fatalf("instance of another driver must not supply argv: got %v/%q", argv, source)
		}
	})
}

func TestACPCommandReasonixBuiltin(t *testing.T) {
	t.Run("PATH reasonix fallback appends acp subcommand", func(t *testing.T) {
		bin := newACPBin(t)
		t.Setenv("COAGENTS_ACP_COMMAND", "")
		t.Setenv("PATH", probePATH(bin))
		writeReasonixStub(t, bin, "1.38.11")
		lookedUp, err := exec.LookPath("reasonix")
		if err != nil {
			t.Fatalf("lookup reasonix stub: %v", err)
		}
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir()})
		argv, source := boot.ACPCommand("acp-reasonix", nil)
		if !reflect.DeepEqual(argv, []string{lookedUp, "acp"}) || source != "path:reasonix acp (built-in)" {
			t.Fatalf("reasonix built-in fallback: got %v/%q, want [%s acp]/path:reasonix acp (built-in)", argv, source, lookedUp)
		}
	})

	t.Run("instance path preferred for built-in acp", func(t *testing.T) {
		bin := newACPBin(t)
		t.Setenv("COAGENTS_ACP_COMMAND", "")
		t.Setenv("PATH", probePATH(bin))
		pathA := writeReasonixStub(t, t.TempDir(), "1.18.0")
		pathB := writeReasonixStub(t, t.TempDir(), "1.38.11")
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir()})
		instances := []discovery.Instance{
			{ID: "inst-b", DriverID: "acp-reasonix", Path: pathB},
			{ID: "inst-a", DriverID: "acp-reasonix", Path: pathA},
		}
		argv, source := boot.ACPCommandForInstance(instances[1], instances)
		if !reflect.DeepEqual(argv, []string{pathA, "acp"}) || source != "instance.Path(reasonix acp built-in)" {
			t.Fatalf("instance path must win for built-in acp: got %v/%q, want [%s acp]/instance.Path(reasonix acp built-in)", argv, source, pathA)
		}
	})

	t.Run("standard reasonix-acp bridge still wins", func(t *testing.T) {
		bin := newACPBin(t)
		t.Setenv("COAGENTS_ACP_COMMAND", "")
		t.Setenv("PATH", probePATH(bin))
		writeReasonixStub(t, bin, "1.18.0")
		bridge := writeVersionStub(t, filepath.Join(bin, "reasonix-acp"), "reasonix-acp 0.1.0")
		boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir()})
		argv, source := boot.ACPCommand("acp-reasonix", nil)
		if !reflect.DeepEqual(argv, []string{bridge}) || source != "path:reasonix-acp" {
			t.Fatalf("standard bridge must precede built-in: got %v/%q, want [%s]/path:reasonix-acp", argv, source, bridge)
		}
	})
}
