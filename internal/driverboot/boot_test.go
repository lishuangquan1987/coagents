package driverboot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
)

func TestBootLoadsOnlyCertifiedManifests(t *testing.T) {
	t.Run("explicit and directories", func(t *testing.T) {
		root := t.TempDir()
		manifestDir := filepath.Join(root, "manifests")
		globalDir := filepath.Join(root, "global")
		entryDsh := filepath.Join(root, "entry-dsh")
		entryClaude := filepath.Join(root, "entry-claude")
		entryCodex := filepath.Join(root, "entry-codex")
		entryReasonix := filepath.Join(root, "entry-reasonix")
		entryReplay := filepath.Join(root, "entry-replay")
		entryPending := filepath.Join(root, "entry-pending")

		explicitValid := testCert(t, "reasonix", entryReasonix, "1.2.3")
		pending := testCert(t, "dsh", entryPending, testDSHVersion)
		pending.CertificationStage = calibration.StageProtocolOnly
		replay := testCert(t, "codex", entryReplay, "1.2.3")
		replay.FixtureReplay = true

		// 扁平 manifest.json（dsh 别名）、manifestDir 子目录（claude 别名；codex 是 fixtureReplay 假证书）、
		// globalDir/calibration 子目录（codex 有效证书覆盖无效项）。
		writeManifestFile(t, filepath.Join(manifestDir, "manifest.json"), testCert(t, "dsh", entryDsh, testDSHVersion))
		writeManifestFile(t, filepath.Join(manifestDir, "claude", "manifest.json"), testCert(t, "claude", entryClaude, "1.2.3"))
		writeManifestFile(t, filepath.Join(manifestDir, "codex", "manifest.json"), replay)
		writeManifestFile(t, filepath.Join(globalDir, "calibration", "codex", "manifest.json"), testCert(t, "codex", entryCodex, "1.2.3"))
		writeTestFile(t, filepath.Join(manifestDir, "junk", "manifest.json"), "{not json", 0o644)

		before := snapshotFiles(t, manifestDir, globalDir)
		boot := New(Options{
			GlobalDir:   globalDir,
			ManifestDir: manifestDir,
			Manifests: map[string]*calibration.Manifest{
				"acp-reasonix": explicitValid,
				"dsh-native":   pending,
			},
		})
		after := snapshotFiles(t, manifestDir, globalDir)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("New 不得生成或改写证书文件；目录内容发生变化")
		}

		wantKeys := []string{"dsh-native", "acp-claude", "acp-codex", "acp-reasonix"}
		if len(boot.certs) != len(wantKeys) {
			t.Fatalf("certs keys = %v, want exactly %v", certKeys(boot.certs), wantKeys)
		}
		for _, k := range wantKeys {
			if boot.certs[k] == nil {
				t.Fatalf("certs[%q] missing; got keys %v", k, certKeys(boot.certs))
			}
		}
		if boot.certs["acp-reasonix"] != explicitValid {
			t.Fatalf("显式有效证书应保留（acp-reasonix）")
		}
		if got := boot.certs["dsh-native"]; got == nil || got.EntryArgv[0] != entryDsh {
			t.Fatalf("无效显式证书应被忽略、扁平目录有效 dsh 证书应加载: %+v", got)
		}
		if got := boot.certs["acp-claude"]; got == nil || got.EntryArgv[0] != entryClaude {
			t.Fatalf("claude 子目录证书未加载/别名未归一: %+v", got)
		}
		if got := boot.certs["acp-codex"]; got == nil || got.EntryArgv[0] != entryCodex {
			t.Fatalf("globalDir/calibration 有效 codex 证书未加载: %+v", got)
		}
	})

	t.Run("normalizes driver aliases", func(t *testing.T) {
		cases := []struct {
			manifestDriver string
			wantKey        string
		}{
			{"dsh", "dsh-native"},
			{"dsh-native", "dsh-native"},
			{"deepseek-harness", "dsh-native"},
			{"claude", "acp-claude"},
			{"acp-claude", "acp-claude"},
			{"codex", "acp-codex"},
			{"acp-codex", "acp-codex"},
			{"reasonix", "acp-reasonix"},
			{"acp-reasonix", "acp-reasonix"},
		}
		for _, tc := range cases {
			dir := t.TempDir()
			writeManifestFile(t, filepath.Join(dir, "manifest.json"), testCert(t, tc.manifestDriver, filepath.Join(dir, "entry"), "1.2.3"))
			boot := New(Options{GlobalDir: t.TempDir(), ManifestDir: dir})
			if len(boot.certs) != 1 || boot.certs[tc.wantKey] == nil {
				t.Fatalf("driver %q: certs keys = %v, want only %q", tc.manifestDriver, certKeys(boot.certs), tc.wantKey)
			}
		}
	})

	t.Run("reads home calibration fallback", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		globalDir := t.TempDir()
		entry := filepath.Join(home, "codex-entry")
		writeManifestFile(t, filepath.Join(home, ".coagents", "calibration", "manifest.json"), testCert(t, "codex", entry, "1.2.3"))
		boot := New(Options{GlobalDir: globalDir})
		if boot.certs["acp-codex"] == nil {
			t.Fatalf("未读取 ~/.coagents/calibration 默认证书目录；keys=%v", certKeys(boot.certs))
		}
	})
}

func certKeys(in map[string]*calibration.Manifest) []string {
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	return keys
}

func TestBootDefaultsAndAccessors(t *testing.T) {
	home := t.TempDir()
	cfg := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", cfg)
	t.Setenv("XDG_CONFIG_HOME", cfg)

	boot := New(Options{})
	if got, want := boot.GlobalDir(), filepath.Join(home, ".coagents"); got != want {
		t.Fatalf("default GlobalDir = %q, want %q", got, want)
	}
	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("os.UserConfigDir: %v", err)
	}
	if got, want := boot.DriverRoot(), filepath.Join(base, "Coagents", "drivers"); got != want {
		t.Fatalf("default DriverRoot = %q, want %q", got, want)
	}
	if pm := boot.PermissionModes(); pm == nil || len(pm) != 0 {
		t.Fatalf("nil PermissionModes should yield non-nil empty map, got %#v", pm)
	}

	explicit := New(Options{GlobalDir: "G", DriverRoot: "D"})
	if explicit.GlobalDir() != "G" || explicit.DriverRoot() != "D" {
		t.Fatalf("explicit dirs must be preserved verbatim: %q %q", explicit.GlobalDir(), explicit.DriverRoot())
	}
}

func TestPermissionModesCopiedAndFiltered(t *testing.T) {
	in := map[string]string{
		"read-only":       "ro-preset",
		"workspace-write": "",
		"full":            "full-preset",
	}
	boot := New(Options{GlobalDir: t.TempDir(), PermissionModes: in})
	got := boot.PermissionModes()
	if len(got) != 2 || got["read-only"] != "ro-preset" || got["full"] != "full-preset" {
		t.Fatalf("PermissionModes = %#v, want only non-empty read-only/full", got)
	}
	if _, exists := got["workspace-write"]; exists {
		t.Fatalf("empty permission mapping must be filtered: %#v", got)
	}
	// 修改返回副本与原始输入均不得影响 Boot 内部状态。
	got["read-only"] = "mutated-return"
	delete(got, "full")
	in["full"] = "mutated-input"
	in["read-only"] = "mutated-input"
	again := boot.PermissionModes()
	if again["read-only"] != "ro-preset" || again["full"] != "full-preset" {
		t.Fatalf("Boot PermissionModes changed after caller mutation: %#v", again)
	}
}

func TestDiscoverReadsCompleteCacheOnly(t *testing.T) {
	globalDir := t.TempDir()
	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", probePATH(bin))
	boot := New(Options{GlobalDir: globalDir, DriverRoot: t.TempDir()})

	// 无完整缓存且不扫描：只报告 ErrNoValidCache，不生成缓存/实例。
	got, err := boot.Discover(context.Background(), false)
	if !errors.Is(err, discovery.ErrNoValidCache) {
		t.Fatalf("Discover(false) without cache err = %v, want ErrNoValidCache", err)
	}
	if len(got) != 0 {
		t.Fatalf("Discover(false) without cache returned %d instances", len(got))
	}

	inst := discovery.Instance{
		ID: "inst-cache", Vendor: "dsh", DriverID: "dsh-native", Label: "DeepSeek Harness",
		Path: filepath.Join(bin, "dsh"), Version: testDSHVersion, Status: agent.AgentAvailable,
	}
	writeCompleteCache(t, globalDir, 7, []discovery.Instance{inst})
	before := snapshotFiles(t, globalDir)

	for _, autoScan := range []bool{false, true} {
		got, err := boot.Discover(context.Background(), autoScan)
		if err != nil {
			t.Fatalf("Discover(autoScan=%v) with complete cache: %v", autoScan, err)
		}
		if len(got) != 1 || got[0].ID != inst.ID || got[0].Status != agent.AgentAvailable {
			t.Fatalf("Discover(autoScan=%v) = %+v, want cached available %s", autoScan, got, inst.ID)
		}
	}
	if after := snapshotFiles(t, globalDir); !reflect.DeepEqual(before, after) {
		t.Fatalf("Discover with complete cache must not rewrite cache (autoScan=false/true)")
	}
}
