package driverboot

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain 为整个 driverboot 测试包隔离真实用户主目录：生产 New 按 parity 会追加
// ~/.coagents/calibration，若测试沿用开发机真实 HOME，那里已有的同驱动有效证书会在加载顺序中
// 覆盖各测试的合成夹具。这里统一把 HOME/USERPROFILE/APPDATA/XDG_CONFIG_HOME 指向测试专用临时目录，
// 让所有现有与未来测试（包括子测试）默认不受真实 home 的证书、默认 DriverRoot 影响。
// 需要验证 home fallback 的测试可在子测试内用 t.Setenv("HOME"/"USERPROFILE", 自己的临时目录) 覆盖，
// t.Setenv 会在该测试结束时恢复回这里的隔离值。
// TestMain 没有 *testing.T，所以用 os.MkdirTemp + defer/显式清理而不是 t.TempDir。
var (
	testIsolationRoot    string
	testIsolatedHome     string
	testOriginalUserHome string
)

func TestMain(m *testing.M) {
	// 仅测试子进程使用：让测试二进制冒充最小 ACP 入口，验证证书匹配后的 initialize Handshake。
	// 正常测试进程不带该变量，不会触发此分支。
	if os.Getenv("DRIVERBOOT_FAKE_ACP") == "1" {
		os.Exit(runFakeDriverbootACPAgent())
	}
	root, err := os.MkdirTemp("", "driverboot-home-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "driverboot tests: create isolated home root: %v\n", err)
		os.Exit(1)
	}
	home := filepath.Join(root, "home")
	appData := filepath.Join(root, "appdata")
	xdgConfig := filepath.Join(root, "xdg-config")
	for _, dir := range []string{home, appData, xdgConfig} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			_ = os.RemoveAll(root)
			fmt.Fprintf(os.Stderr, "driverboot tests: create isolated dir %s: %v\n", dir, err)
			os.Exit(1)
		}
	}
	testIsolationRoot = root
	testIsolatedHome = home
	if original, herr := os.UserHomeDir(); herr == nil {
		testOriginalUserHome = original
	}

	keys := []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME"}
	values := map[string]string{
		"HOME":            home,
		"USERPROFILE":     home,
		"APPDATA":         appData,
		"XDG_CONFIG_HOME": xdgConfig,
	}
	oldValues := make(map[string]string, len(keys))
	hadValue := make(map[string]bool, len(keys))
	restore := func() {
		for _, k := range keys {
			if hadValue[k] {
				_ = os.Setenv(k, oldValues[k])
			} else {
				_ = os.Unsetenv(k)
			}
		}
	}
	for _, k := range keys {
		oldValues[k], hadValue[k] = os.LookupEnv(k)
		if err := os.Setenv(k, values[k]); err != nil {
			restore()
			_ = os.RemoveAll(root)
			fmt.Fprintf(os.Stderr, "driverboot tests: set %s for isolation: %v\n", k, err)
			os.Exit(1)
		}
	}

	code := m.Run()
	restore()
	_ = os.RemoveAll(root)
	os.Exit(code)
}

// TestPackageIsolatesUserHome 锁定 TestMain 的主目录隔离，防止未来删掉隔离后测试重新被开发机
// 真实 ~/.coagents/calibration 中的同驱动证书覆盖；它只描述测试进程环境，不改生产 home fallback。
func TestPackageIsolatesUserHome(t *testing.T) {
	got, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("os.UserHomeDir: %v", err)
	}
	if got != testIsolatedHome {
		t.Fatalf("os.UserHomeDir() = %q, want isolated test home %q", got, testIsolatedHome)
	}
	if testOriginalUserHome != "" && got == testOriginalUserHome {
		t.Fatalf("tests still resolve the real user home %q; TestMain isolation is ineffective", got)
	}
	for _, k := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME"} {
		v := os.Getenv(k)
		if v == "" || !strings.HasPrefix(v, testIsolationRoot) {
			t.Fatalf("%s = %q, want a path under isolated root %q", k, v, testIsolationRoot)
		}
	}
	// 默认目录解析也必须落在隔离根内，不能读写真实 ~/.coagents 或 OS 配置目录。
	boot := New(Options{})
	if !strings.HasPrefix(boot.GlobalDir(), testIsolationRoot) {
		t.Fatalf("default GlobalDir = %q, want under isolated root %q", boot.GlobalDir(), testIsolationRoot)
	}
	if !strings.HasPrefix(boot.DriverRoot(), testIsolationRoot) {
		t.Fatalf("default DriverRoot = %q, want under isolated root %q", boot.DriverRoot(), testIsolationRoot)
	}
}
