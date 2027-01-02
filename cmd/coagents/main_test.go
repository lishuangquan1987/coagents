package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/agent/discovery"
	"coagents/internal/driverboot"
	"coagents/internal/runlock"
)

// mapEnv 把环境变量表包装成 parseCLI 的 getenv，隔离真实进程环境。
func mapEnv(vals map[string]string) func(string) string {
	return func(key string) string { return vals[key] }
}

// isolateHome 把用户目录/配置目录指向独立临时目录，避免读取真实 ~/.coagents 或真实 APPDATA。
func isolateHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
}

// TestParseCLIBackendFlag 覆盖 -backend 默认/取值校验与 -m1 组合规则（纯解析，不启动窗口）。
func TestParseCLIBackendFlag(t *testing.T) {
	globalDir := t.TempDir()
	env := mapEnv(map[string]string{"COAGENTS_GLOBAL_DIR": globalDir})

	t.Run("default backend is engine for M3", func(t *testing.T) {
		cfg, err := parseCLI(nil, env)
		if err != nil {
			t.Fatalf("parseCLI: %v", err)
		}
		if cfg.backend != backendEngine || !cfg.scan || cfg.m1 || cfg.dir != "" || cfg.dataDir != "" {
			t.Fatalf("默认应为 engine/M3/scan=true 且无附加参数：%+v", cfg)
		}
		if cfg.globalDir != globalDir || cfg.permissionModes != nil {
			t.Fatalf("默认全局目录应来自 COAGENTS_GLOBAL_DIR、权限映射为空：%+v", cfg)
		}
	})

	t.Run("explicit engine keeps data dir and flags", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "engine-data")
		config := mapEnv(map[string]string{
			"COAGENTS_GLOBAL_DIR":           globalDir,
			"COAGENTS_DSH_PERMISSION_MODES": "read-only=ro-preset,workspace-write=rw-preset",
		})
		cfg, err := parseCLI([]string{"-backend", "engine", "-data-dir", dataDir, "-scan=false", "-dir", `E:\repo`}, config)
		if err != nil {
			t.Fatalf("parseCLI: %v", err)
		}
		if cfg.backend != backendEngine || cfg.dataDir != dataDir || cfg.scan || cfg.m1 || cfg.dir != `E:\repo` {
			t.Fatalf("engine 参数解析错误：%+v", cfg)
		}
		wantModes := map[string]string{"read-only": "ro-preset", "workspace-write": "rw-preset"}
		if !reflect.DeepEqual(cfg.permissionModes, wantModes) {
			t.Fatalf("权限映射 = %v, want %v", cfg.permissionModes, wantModes)
		}
	})

	t.Run("local is explicit read-only opt-in", func(t *testing.T) {
		cfg, err := parseCLI([]string{"-backend", "local"}, env)
		if err != nil {
			t.Fatalf("parseCLI: %v", err)
		}
		if cfg.backend != backendLocal || !cfg.scan || cfg.m1 || cfg.dir != "" || cfg.dataDir != "" {
			t.Fatalf("显式 local 应为只读预览/M3/scan=true：%+v", cfg)
		}
	})

	t.Run("unknown backend is exit 2", func(t *testing.T) {
		for _, bad := range []string{"cloud", "LOCAL", "engine "} {
			_, err := parseCLI([]string{"-backend", bad}, env)
			if err == nil {
				t.Fatalf("-backend %q 应被拒绝", bad)
			}
			if got := exitCode(err); got != 2 {
				t.Fatalf("-backend %q 退出码 = %d, want 2（错误：%v）", bad, got, err)
			}
			if !strings.Contains(err.Error(), "只接受 local 或 engine") {
				t.Fatalf("-backend %q 错误应说明取值：%v", bad, err)
			}
		}
	})

	t.Run("m1 with engine is rejected as exit 2", func(t *testing.T) {
		_, err := parseCLI([]string{"-m1", "-backend", "engine"}, env)
		if err == nil {
			t.Fatalf("-m1 -backend engine 应被拒绝")
		}
		if got := exitCode(err); got != 2 {
			t.Fatalf("退出码 = %d, want 2: %v", got, err)
		}
		if !strings.Contains(err.Error(), "-m1 仅支持 -backend local") {
			t.Fatalf("错误应明确说明 -m1 仅支持 local：%v", err)
		}
	})

	t.Run("m1 alone requires explicit local backend", func(t *testing.T) {
		_, err := parseCLI([]string{"-m1"}, env)
		if err == nil {
			t.Fatalf("-m1 未显式指定 -backend local 时应被拒绝，避免落入只读预览")
		}
		if got := exitCode(err); got != 2 {
			t.Fatalf("退出码 = %d, want 2: %v", got, err)
		}
		if !strings.Contains(err.Error(), "-m1 仅支持 -backend local") {
			t.Fatalf("错误应明确说明 -m1 仅支持 local：%v", err)
		}
	})

	t.Run("m1 with local remains allowed", func(t *testing.T) {
		cfg, err := parseCLI([]string{"-m1", "-backend", "local", "-dir", "repo"}, env)
		if err != nil {
			t.Fatalf("parseCLI: %v", err)
		}
		if !cfg.m1 || cfg.backend != backendLocal || cfg.dir != "repo" {
			t.Fatalf("-m1 local 应保持可选：%+v", cfg)
		}
	})

	t.Run("positional args and malformed flags are exit 2", func(t *testing.T) {
		cases := [][]string{
			{"extra"},
			{"-backend"},
			{"-no-such-flag"},
			{"-scan=maybe"},
		}
		for _, args := range cases {
			_, err := parseCLI(args, env)
			if err == nil {
				t.Fatalf("args %v 应被拒绝", args)
			}
			if got := exitCode(err); got != 2 {
				t.Fatalf("args %v 退出码 = %d, want 2: %v", args, got, err)
			}
		}
	})
}

// TestParseCLIGlobalDirFallback 验证 COAGENTS_GLOBAL_DIR 为空时回退 discovery.GlobalDir()。
func TestParseCLIGlobalDirFallback(t *testing.T) {
	isolateHome(t)
	want, err := discovery.GlobalDir()
	if err != nil {
		t.Fatalf("discovery.GlobalDir: %v", err)
	}
	cfg, err := parseCLI(nil, mapEnv(map[string]string{}))
	if err != nil {
		t.Fatalf("parseCLI: %v", err)
	}
	if cfg.globalDir != want {
		t.Fatalf("空 COAGENTS_GLOBAL_DIR 应回退 discovery.GlobalDir()=%q，实际 %q", want, cfg.globalDir)
	}
}

// TestParsePermissionModes 覆盖 COAGENTS_DSH_PERMISSION_MODES 的合法/非法/空值解析（不猜默认 preset）。
func TestParsePermissionModes(t *testing.T) {
	valid := []struct {
		raw  string
		want map[string]string
	}{
		{"", nil},
		{"   ", nil},
		{"read-only=ro-preset", map[string]string{"read-only": "ro-preset"}},
		{" read-only = ro-preset , workspace-write = rw-preset ", map[string]string{
			"read-only": "ro-preset", "workspace-write": "rw-preset",
		}},
		// 非内置键也按显式声明保留（只做格式校验，不擅自改写/猜测语义）。
		{"danger-full-access=full-preset", map[string]string{"danger-full-access": "full-preset"}},
	}
	for _, tc := range valid {
		got, err := driverboot.ParsePermissionModes(tc.raw)
		if err != nil {
			t.Fatalf("driverboot.ParsePermissionModes(%q) 应成功，实际 %v", tc.raw, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("driverboot.ParsePermissionModes(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
	if got, _ := driverboot.ParsePermissionModes(""); got != nil {
		t.Fatalf("空字符串应返回 nil map，实际 %v", got)
	}

	invalid := []string{
		",",
		"read-only=ro,",
		",read-only=ro",
		"read-only=ro,,workspace-write=rw",
		"read-only",
		"=ro-preset",
		"read-only=",
		"read-only=   ",
		" read-only=ro , ",
		"read-only=ro,read-only=rw",
		"read-only=ro=extra",
	}
	for _, raw := range invalid {
		got, err := driverboot.ParsePermissionModes(raw)
		if err == nil || got != nil {
			t.Fatalf("driverboot.ParsePermissionModes(%q) 应失败且不返回映射，实际 map=%v err=%v", raw, got, err)
		}
	}
}

// TestParseCLIEnvPermissionModes 验证 env 解析结果进入 cliConfig，非法 env 以 exit 1（非用法错误）退出。
func TestParseCLIEnvPermissionModes(t *testing.T) {
	globalDir := t.TempDir()
	cfg, err := parseCLI(nil, mapEnv(map[string]string{
		"COAGENTS_GLOBAL_DIR":           globalDir,
		"COAGENTS_DSH_PERMISSION_MODES": "read-only=ro, workspace-write=rw",
	}))
	if err != nil {
		t.Fatalf("parseCLI: %v", err)
	}
	if want := map[string]string{"read-only": "ro", "workspace-write": "rw"}; !reflect.DeepEqual(cfg.permissionModes, want) {
		t.Fatalf("env 权限映射 = %v, want %v", cfg.permissionModes, want)
	}

	cfg, err = parseCLI(nil, mapEnv(map[string]string{"COAGENTS_GLOBAL_DIR": globalDir}))
	if err != nil || cfg.permissionModes != nil {
		t.Fatalf("未设置权限映射应为 nil：cfg=%+v err=%v", cfg.permissionModes, err)
	}

	for _, raw := range []string{"read-only=", "read-only", "read-only=ro,", "read-only=ro,read-only=rw"} {
		_, err := parseCLI(nil, mapEnv(map[string]string{
			"COAGENTS_GLOBAL_DIR":           globalDir,
			"COAGENTS_DSH_PERMISSION_MODES": raw,
		}))
		if err == nil {
			t.Fatalf("非法权限映射 %q 应报错", raw)
		}
		if got := exitCode(err); got != 1 {
			t.Fatalf("非法 env 退出码 = %d, want 1（错误：%v）", got, err)
		}
		if !strings.Contains(err.Error(), "COAGENTS_DSH_PERMISSION_MODES") {
			t.Fatalf("错误应指出 env 名：%v", err)
		}
	}
}

// TestRunHelpAndUsageErrors 验证 -h 退出 0 且帮助文案说明默认 engine 与显式 local 预览；用法/backend/-m1 错误退出 2 并打印用法；
// 环境解析错误退出 1 且不启动窗口/后端。
func TestRunHelpAndUsageErrors(t *testing.T) {
	var out bytes.Buffer
	if code := run([]string{"-h"}, &out); code != 0 {
		t.Fatalf("-h 退出码 = %d, want 0（输出：%s）", code, out.String())
	}
	help := out.String()
	for _, want := range []string{
		"用法: coagents", "默认使用真实 Engine", "显式 opt-in 的旧 M1/只读预览", "不支持配置角色成员",
		"桌面单实例锁", "desktop.lock", "第二实例", "-backend", "local", "engine", "-data-dir", "-dir",
		"-m1", "须同时指定 -backend local", "-scan",
	} {
		if !strings.Contains(help, want) {
			t.Fatalf("帮助文本缺少 %q：\n%s", want, help)
		}
	}

	out.Reset()
	if code := run([]string{"-backend", "cloud"}, &out); code != 2 {
		t.Fatalf("未知 backend 退出码 = %d, want 2", code)
	}
	text := out.String()
	for _, want := range []string{"-backend 只接受 local 或 engine", "用法: coagents", "opt-in"} {
		if !strings.Contains(text, want) {
			t.Fatalf("未知 backend 输出缺少 %q：\n%s", want, text)
		}
	}

	out.Reset()
	if code := run([]string{"-m1", "-backend", "engine"}, &out); code != 2 {
		t.Fatalf("-m1 -backend engine 退出码 = %d, want 2", code)
	}
	if !strings.Contains(out.String(), "-m1 仅支持 -backend local") {
		t.Fatalf("-m1 engine 输出应说明组合被拒绝：\n%s", out.String())
	}

	out.Reset()
	if code := run([]string{"-m1"}, &out); code != 2 {
		t.Fatalf("-m1 未显式指定 local 退出码 = %d, want 2", code)
	}
	if !strings.Contains(out.String(), "-m1 仅支持 -backend local") {
		t.Fatalf("-m1 未显式指定 local 输出应说明需要 -backend local：\n%s", out.String())
	}

	out.Reset()
	if code := run([]string{"-no-such-flag"}, &out); code != 2 {
		t.Fatalf("未知 flag 退出码 = %d, want 2", code)
	}
	if !strings.Contains(out.String(), "用法: coagents") {
		t.Fatalf("未知 flag 应打印用法：\n%s", out.String())
	}

	// 非法 env 在参数解析阶段失败（exit 1），不打开锁/窗口/后端。
	isolateHome(t)
	t.Setenv("COAGENTS_GLOBAL_DIR", t.TempDir())
	t.Setenv("COAGENTS_DSH_PERMISSION_MODES", "read-only=")
	out.Reset()
	if code := run([]string{"-backend", "engine", "-scan=false"}, &out); code != 1 {
		t.Fatalf("非法权限映射退出码 = %d, want 1（输出：%s）", code, out.String())
	}
	if !strings.Contains(out.String(), "COAGENTS_DSH_PERMISSION_MODES") {
		t.Fatalf("非法权限映射输出应指出 env 名：\n%s", out.String())
	}
	if strings.Contains(out.String(), "用法: coagents") {
		t.Fatalf("env 解析错误不属于用法错误，不应打印用法：\n%s", out.String())
	}
}

// TestRunEngineFailsClosedWithoutDriversAndReleasesDesktopLock 走真实 run → runApp → OpenEngineApp：
// -backend engine 且 -scan=false、无缓存/无驱动时必须 exit 1、输出 ErrNoUsableDriver 原因与 scan/证书
// 提示，不打开窗口，并释放桌面锁与 engine 数据根锁、不写会话。
func TestRunEngineFailsClosedWithoutDriversAndReleasesDesktopLock(t *testing.T) {
	isolateHome(t)
	globalDir := t.TempDir()
	dataRoot := t.TempDir()
	t.Setenv("COAGENTS_GLOBAL_DIR", globalDir)
	t.Setenv("COAGENTS_DSH_PERMISSION_MODES", "")
	var out bytes.Buffer
	code := run([]string{"-backend", "engine", "-data-dir", dataRoot, "-scan=false"}, &out)
	if code != 1 {
		t.Fatalf("无可用驱动时退出码 = %d, want 1（输出：%s）", code, out.String())
	}
	text := out.String()
	for _, want := range []string{"coagents Engine 后端启动失败", "coagents-cli scan", "校准证书"} {
		if !strings.Contains(text, want) {
			t.Fatalf("启动失败输出缺少 %q：\n%s", want, text)
		}
	}

	// 桌面锁与 engine 数据根锁都应在失败返回后释放（OS 文件锁仍可由本进程重新获取）。
	desktopLock, err := runlock.AcquireWithPurpose(filepath.Join(globalDir, "locks", "desktop.lock"), "test")
	if err != nil {
		t.Fatalf("桌面单实例锁未释放: %v", err)
	}
	if err := desktopLock.Release(); err != nil {
		t.Fatalf("释放探测桌面锁: %v", err)
	}
	engineLock, err := runlock.Acquire(filepath.Join(dataRoot, ".engine.lock"))
	if err != nil {
		t.Fatalf("engine 数据根锁未释放: %v", err)
	}
	if err := engineLock.Release(); err != nil {
		t.Fatalf("释放探测 engine 锁: %v", err)
	}

	if _, err := os.Stat(filepath.Join(globalDir, "runs")); !os.IsNotExist(err) {
		t.Fatalf("engine 启动失败不应创建 LocalEngine 的 <GlobalDir>/runs：err=%v", err)
	}
	entries, err := os.ReadDir(filepath.Join(dataRoot, "runs"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("读取数据根 runs: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("无驱动启动失败不应写出 run/session：%v", entries)
	}
}

// TestRunDefaultsToEngineAndFailsClosedWithoutDrivers 验证不传 -backend 时走 engine 而非只读 local：
// 无可用驱动与发现缓存时必须在启动窗口前失败，并留下 engine 错误提示；不能创建 LocalEngine 的 runs。
func TestRunDefaultsToEngineAndFailsClosedWithoutDrivers(t *testing.T) {
	isolateHome(t)
	globalDir := t.TempDir()
	dataRoot := t.TempDir()
	t.Setenv("COAGENTS_GLOBAL_DIR", globalDir)
	t.Setenv("COAGENTS_DSH_PERMISSION_MODES", "")
	var out bytes.Buffer
	code := run([]string{"-data-dir", dataRoot, "-scan=false"}, &out)
	if code != 1 {
		t.Fatalf("默认后端无可用驱动时退出码 = %d, want 1（输出：%s）", code, out.String())
	}
	text := out.String()
	for _, want := range []string{"coagents Engine 后端启动失败", "coagents-cli scan", "校准证书"} {
		if !strings.Contains(text, want) {
			t.Fatalf("默认引擎启动失败输出缺少 %q：\n%s", want, text)
		}
	}
	if strings.Contains(text, "用法: coagents") {
		t.Fatalf("启动期失败不是用法错误，不应打印用法：\n%s", text)
	}
	if _, err := os.Stat(filepath.Join(globalDir, "runs")); !os.IsNotExist(err) {
		t.Fatalf("默认 engine 启动失败不应创建 LocalEngine 的 <GlobalDir>/runs：err=%v", err)
	}
}

// TestRunRejectsSecondDesktopInstanceWithOwnerInfo 验证桌面单实例锁：另一持有者存在时，engine 启动在
// 取锁阶段即 exit 1，输出含 owner/path/purpose，不打开 engine 数据根/store（不写 `.engine.lock`/runs），
// 且其他进程释放锁后可重新获取。
func TestRunRejectsSecondDesktopInstanceWithOwnerInfo(t *testing.T) {
	isolateHome(t)
	globalDir := t.TempDir()
	dataRoot := t.TempDir()
	t.Setenv("COAGENTS_GLOBAL_DIR", globalDir)
	t.Setenv("COAGENTS_DSH_PERMISSION_MODES", "")

	held, err := runlock.AcquireWithPurpose(filepath.Join(globalDir, "locks", "desktop.lock"), "desktop")
	if err != nil {
		t.Fatalf("预占桌面单实例锁: %v", err)
	}
	t.Cleanup(func() { _ = held.Release() })

	var out bytes.Buffer
	code := run([]string{"-backend", "engine", "-data-dir", dataRoot, "-scan=false"}, &out)
	if code != 1 {
		t.Fatalf("桌面锁冲突退出码 = %d, want 1（输出：%s）", code, out.String())
	}
	text := out.String()
	for _, want := range []string{
		"获取桌面单实例锁失败", "desktop.lock", "held by pid",
		fmt.Sprintf("pid %d", os.Getpid()), `purpose "desktop"`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("桌面锁冲突输出缺少 %q（owner/path）：\n%s", want, text)
		}
	}
	if strings.Contains(text, "用法: coagents") {
		t.Fatalf("运行期单实例冲突不属于用法错误，不应打印用法：\n%s", text)
	}
	// 在取锁阶段就失败：不得调用 OpenEngineApp 打开 store/数据根锁或写 run。
	for _, name := range []string{".engine.lock", "runs"} {
		if _, err := os.Stat(filepath.Join(dataRoot, name)); !os.IsNotExist(err) {
			t.Fatalf("桌面锁冲突不应对数据根创建 %s：err=%v", name, err)
		}
	}

	if err := held.Release(); err != nil {
		t.Fatalf("释放预占桌面锁: %v", err)
	}
	probe, err := runlock.AcquireWithPurpose(filepath.Join(globalDir, "locks", "desktop.lock"), "test")
	if err != nil {
		t.Fatalf("桌面锁释放后应可重新获取: %v", err)
	}
	if err := probe.Release(); err != nil {
		t.Fatalf("释放探测桌面锁: %v", err)
	}
}
