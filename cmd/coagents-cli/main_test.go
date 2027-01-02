package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/driverboot"
	"coagents/internal/engine"
	"coagents/internal/workbench"
)

func TestCLIHelpAndSubcommandFlags(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"-help"}, &out, &errBuf); code != 0 {
		t.Fatalf("-help exit code = %d, want 0; stderr=%s", code, errBuf.String())
	}
	for _, want := range []string{"scan", "probe", "run", "sessions", "doctor", "git init", "-dir"} {
		if want == "git init" {
			continue
		}
		if !strings.Contains(out.String(), want) {
			t.Fatalf("help text missing %q:\n%s", want, out.String())
		}
	}

	// 子命令 -h 同样返回 0。
	out.Reset()
	if code := run([]string{"scan", "-h"}, &out, &errBuf); code != 0 {
		t.Fatalf("scan -h exit = %d", code)
	}
	// 缺少必填参数必须非零退出，绝不触发真实模型。
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"run", "-dir", t.TempDir()}, &out, &errBuf); code == 0 {
		t.Fatal("run with missing role/prompt unexpectedly succeeded")
	}
	// probe 无 -path 返回参数错误。
	if code := run([]string{"probe"}, &out, &errBuf); code == 0 {
		t.Fatal("probe without -path unexpectedly succeeded")
	}
	// doctor 不触发模型，正常退出 0。
	out.Reset()
	if code := run([]string{"doctor"}, &out, &errBuf); code != 0 {
		t.Fatalf("doctor exit = %d, stderr=%s", code, errBuf.String())
	}
	// scan -skip 真实跳过且不写缓存。
	skipGlobal := t.TempDir()
	t.Setenv("COAGENTS_GLOBAL_DIR", skipGlobal)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"scan", "-skip"}, &out, &errBuf); code != 0 {
		t.Fatalf("scan -skip exit = %d, out=%s err=%s", code, out.String(), errBuf.String())
	}
	if _, err := os.Stat(skipGlobal + "/agents.json"); !os.IsNotExist(err) {
		t.Fatalf("scan -skip wrote agents.json cache: err=%v", err)
	}
	// 扫描手动不存在的路径：只读探测，不伪造可用，不崩溃。
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"scan", "-path", `C:\nonexistent\coagents-missing-cli-xyz.exe`, "-vendor", "dsh"}, &out, &errBuf); code != 0 {
		t.Fatalf("scan manual missing path exit = %d, stderr=%s", code, errBuf.String())
	}
	if strings.Contains(out.String(), "[available]") {
		t.Fatalf("missing manual path must not be reported available: %s", out.String())
	}
}

func TestCLIBinaryHelpExitZero(t *testing.T) {
	exe := t.TempDir() + "/coagents-cli-test.exe"
	build := exec.Command("go", "build", "-o", exe, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build cli failed: %v\n%s", err, out)
	}
	out, err := exec.Command(exe, "-help").CombinedOutput()
	if err != nil {
		t.Fatalf("binary -help failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "Coagents") {
		t.Fatalf("unexpected help output: %s", out)
	}
}

// isolateCLIEnv 把用户配置目录指向独立临时目录并清空 COAGENTS_*，避免读到真实 ~/.coagents/证书/缓存。
// 与 cmd/coagents 的 isolateHome 同口径；P5 新测试专用，不改旧测试环境。
func isolateCLIEnv(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("COAGENTS_GLOBAL_DIR", "")
	t.Setenv("COAGENTS_DSH_PERMISSION_MODES", "")
}

// swapRunEngineTurn 替换 CLI 的 run 引擎 hook（测试恢复）；绝不在这类测试里启动真实 Engine/模型。
func swapRunEngineTurn(t *testing.T, fn func(context.Context, workbench.EngineRunRequest) (*workbench.EngineRunResult, error)) {
	t.Helper()
	old := runEngineTurnFn
	runEngineTurnFn = fn
	t.Cleanup(func() { runEngineTurnFn = old })
}

// swapReadEngineSessions 替换 CLI 的 sessions 只读 hook（测试恢复）。
func swapReadEngineSessions(t *testing.T, fn func(string) (workbench.EngineSessionsListing, error)) {
	t.Helper()
	old := readEngineSessionsFn
	readEngineSessionsFn = fn
	t.Cleanup(func() { readEngineSessionsFn = old })
}

// TestCLIHelpDocumentsEnginePathDataRootLockAndReadOnly 锁定新 help 契约：真实 Engine/OpenEngineApp、
// -data-dir/-scan/-timeout、默认共享数据根与 .engine.lock 互斥、不同根并行、sessions 只读可并发、
// 只读默认角色限制、LocalEngine 归档不触碰、桌面 M3 默认 engine 且 local 仅显式只读预览、scan/probe/doctor 控制面不变。
func TestCLIHelpDocumentsEnginePathDataRootLockAndReadOnly(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"-help"}, &out, &errBuf); code != 0 {
		t.Fatalf("-help exit = %d, stderr=%s", code, errBuf.String())
	}
	help := out.String()
	for _, want := range []string{
		"coagents-cli run -dir",
		"workbench.OpenEngineApp",
		"-data-dir <dir>",
		"-scan=true|false",
		"-timeout <duration>",
		".engine.lock",
		"互斥",
		"-data-dir 指定独立数据根",
		"不同数据根可并行",
		"只读默认角色",
		"写角色/工作包/写计划尚未接线",
		"LocalEngine 归档",
		"COAGENTS_GLOBAL_DIR",
		"COAGENTS_DSH_PERMISSION_MODES",
		"-timeout 默认 30m，0 表示无限",
		"run.finish",
		"coagents-cli sessions [-data-dir <dir>] [-json]",
		"不取 .engine.lock",
		"不修改/迁移任何文件",
		"并发读取",
		"没有持久化 Engine 会话",
		"orphan-runs",
		"session-missing",
		"桌面 coagents 的 M3 默认使用真实 Engine",
		"-backend local 仅为显式只读预览/旧 M1",
		"scan/probe/doctor 保持原控制面实现",
	} {
		if !strings.Contains(help, want) {
			t.Fatalf("帮助文本缺少 %q:\n%s", want, help)
		}
	}
	// 子命令 -h 返回 0 并展示各自 flag（timeout/data-dir）。
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"run", "-h"}, &out, &errBuf); code != 0 {
		t.Fatalf("run -h exit = %d", code)
	}
	for _, want := range []string{"-data-dir", "-scan", "-timeout", "-dir", "-role", "-prompt"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("run -h 缺少 flag %q: %s", want, out.String())
		}
	}
	out.Reset()
	if code := run([]string{"sessions", "-h"}, &out, &errBuf); code != 0 {
		t.Fatalf("sessions -h exit = %d", code)
	}
	for _, want := range []string{"-data-dir", "-json"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("sessions -h 缺少 flag %q: %s", want, out.String())
		}
	}
}

// TestCLIParsePermissionModes 覆盖 CLI 与桌面共用 driverboot.ParsePermissionModes 的语义：
// 合法/空值、非内置键、空格与拒绝空项/缺 '='/多余 '='/空键/空 preset/重复键（不猜默认 preset）。
func TestCLIParsePermissionModes(t *testing.T) {
	valid := []struct {
		raw  string
		want map[string]string
	}{
		{"", nil},
		{"   ", nil},
		{"read-only=ro-preset", map[string]string{"read-only": "ro-preset"}},
		{" read-only = ro-preset , workspace-write = rw-preset ", map[string]string{"read-only": "ro-preset", "workspace-write": "rw-preset"}},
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
	if got, err := driverboot.ParsePermissionModes(""); err != nil || got != nil {
		t.Fatalf("空字符串应返回 nil map/nil error，实际 map=%v err=%v", got, err)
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

// TestCLIRunBuildsEngineRequest 验证 CLI 正确解析 run flags/env 并构造 workbench.EngineRunRequest/
// EngineAppOptions：默认数据根（与桌面 -backend engine 相同）、-data-dir、GlobalDir、PermissionModes、
// AutoScan(-scan)、timeout 上下文（默认 30m / 显式 / 0 无限）、dir/role/prompt/model/driver 原样传递。
func TestCLIRunBuildsEngineRequest(t *testing.T) {
	t.Run("defaults from env and 30m timeout", func(t *testing.T) {
		isolateCLIEnv(t)
		globalDir := filepath.Join(t.TempDir(), "global-config")
		t.Setenv("COAGENTS_GLOBAL_DIR", "  "+globalDir+"  ")
		t.Setenv("COAGENTS_DSH_PERMISSION_MODES", " read-only = ro-preset , workspace-write=rw-preset ")
		wantRoot, derr := workbench.DefaultEngineDataRoot()
		if derr != nil {
			t.Fatalf("DefaultEngineDataRoot: %v", derr)
		}
		var gotCtx context.Context
		var gotReq workbench.EngineRunRequest
		calls := 0
		swapRunEngineTurn(t, func(ctx context.Context, req workbench.EngineRunRequest) (*workbench.EngineRunResult, error) {
			calls++
			gotCtx, gotReq = ctx, req
			return &workbench.EngineRunResult{
				RunID: "run-hook-1", SessionID: "sess-hook-1", Outcome: workbench.EngineRunCompleted,
				State: "finished", Steps: 1, Finished: true, Final: "hook final",
			}, nil
		})
		dir := filepath.Join(t.TempDir(), "repo")
		// 原文首尾空白/换行必须原样传给 RunEngineTurn（CLI 只对必填判空做 trim，不裁剪传给 Backend 的原文）。
		const prompt = "  请只读总结\n原文第二行  "
		var out, errBuf bytes.Buffer
		code := run([]string{
			"run", "-dir", dir, "-role", "analyst", "-prompt", prompt, "-model", "model-x", "-driver", "inst-dsh",
		}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("run exit = %d, want 0; out=%s err=%s", code, out.String(), errBuf.String())
		}
		if calls != 1 {
			t.Fatalf("RunEngineTurn hook 应调用 1 次，实际 %d", calls)
		}
		if gotReq.Dir != dir || gotReq.Role != "analyst" || gotReq.Prompt != prompt || gotReq.Model != "model-x" || gotReq.DriverID != "inst-dsh" {
			t.Fatalf("RunEngineRequest 字段应原样传递: %+v", gotReq)
		}
		if gotReq.WorkMerge != "manual" {
			t.Fatalf("默认 -work 应为 manual（保持既有待人工确认合并语义），实际 %q", gotReq.WorkMerge)
		}
		if gotReq.App.DataRoot != wantRoot {
			t.Fatalf("默认 DataRoot = %q, want DefaultEngineDataRoot()=%q", gotReq.App.DataRoot, wantRoot)
		}
		if gotReq.App.GlobalDir != globalDir {
			t.Fatalf("GlobalDir = %q, want trimmed env %q", gotReq.App.GlobalDir, globalDir)
		}
		wantModes := map[string]string{"read-only": "ro-preset", "workspace-write": "rw-preset"}
		if !reflect.DeepEqual(gotReq.App.PermissionModes, wantModes) {
			t.Fatalf("PermissionModes = %v, want %v", gotReq.App.PermissionModes, wantModes)
		}
		if !gotReq.App.AutoScan {
			t.Fatal("-scan 默认应为 true")
		}
		deadline, hasDeadline := gotCtx.Deadline()
		if !hasDeadline {
			t.Fatal("默认 -timeout 30m 应给 RunEngineTurn 传入带 deadline 的 ctx")
		}
		if remaining := time.Until(deadline); remaining <= 29*time.Minute || remaining > 30*time.Minute {
			t.Fatalf("默认 timeout 剩余应约 30m，实际 %s", remaining)
		}
		for _, want := range []string{
			"run=run-hook-1 session=sess-hook-1 outcome=completed state=finished steps=1\n",
			"hook final\n",
		} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("completed 输出缺少 %q: %s", want, out.String())
			}
		}
		if errBuf.Len() != 0 {
			t.Fatalf("completed 不应写 stderr: %s", errBuf.String())
		}
	})

	t.Run("explicit work auto opt-in forwarded", func(t *testing.T) {
		isolateCLIEnv(t)
		var gotReq workbench.EngineRunRequest
		swapRunEngineTurn(t, func(_ context.Context, req workbench.EngineRunRequest) (*workbench.EngineRunResult, error) {
			gotReq = req
			return &workbench.EngineRunResult{RunID: "r-auto", SessionID: "s-auto", Outcome: workbench.EngineRunCompleted, State: "finished", Steps: 3, Finished: true, Final: "auto merged"}, nil
		})
		dir := filepath.Join(t.TempDir(), "repo")
		var out, errBuf bytes.Buffer
		code := run([]string{"run", "-dir", dir, "-role", "analyst", "-prompt", "p", "-work", "auto"}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("run -work auto exit = %d, want 0; out=%s err=%s", code, out.String(), errBuf.String())
		}
		if gotReq.WorkMerge != "auto" {
			t.Fatalf("显式 -work auto 应原样传入 RunEngineTurn，实际 %q", gotReq.WorkMerge)
		}
		if !strings.Contains(out.String(), "outcome=completed state=finished steps=3\n") || !strings.Contains(out.String(), "auto merged\n") {
			t.Fatalf("自动合并完成输出应显示真实 completed 结果/Final: %s", out.String())
		}
		if errBuf.Len() != 0 {
			t.Fatalf("completed 不应写 stderr: %s", errBuf.String())
		}
	})

	t.Run("explicit data dir scan false timeout 5s", func(t *testing.T) {
		isolateCLIEnv(t)
		dataDir := filepath.Join(t.TempDir(), "custom-engine-root")
		var gotReq workbench.EngineRunRequest
		var hasDeadline bool
		var remaining time.Duration
		swapRunEngineTurn(t, func(ctx context.Context, req workbench.EngineRunRequest) (*workbench.EngineRunResult, error) {
			gotReq = req
			var dl time.Time
			dl, hasDeadline = ctx.Deadline()
			remaining = time.Until(dl)
			return &workbench.EngineRunResult{RunID: "r2", SessionID: "s2", Outcome: workbench.EngineRunCompleted, State: "finished", Steps: 1, Finished: true}, nil
		})
		dir := filepath.Join(t.TempDir(), "repo")
		var out, errBuf bytes.Buffer
		code := run([]string{
			"run", "-dir", dir, "-role", "analyst", "-prompt", "p",
			"-data-dir", "  " + dataDir + "  ", "-scan=false", "-timeout", "5s",
		}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("run exit = %d, want 0; err=%s", code, errBuf.String())
		}
		if gotReq.App.DataRoot != dataDir {
			t.Fatalf("显式 -data-dir 应传到 EngineAppOptions.DataRoot=%q，实际 %q", dataDir, gotReq.App.DataRoot)
		}
		if gotReq.App.AutoScan {
			t.Fatal("-scan=false 应传 AutoScan=false")
		}
		if gotReq.App.GlobalDir != "" {
			t.Fatalf("空 COAGENTS_GLOBAL_DIR 应传空让 OpenEngineApp 解析默认值，实际 %q", gotReq.App.GlobalDir)
		}
		if gotReq.App.PermissionModes != nil {
			t.Fatalf("未设置权限环境应为 nil PermissionModes，实际 %v", gotReq.App.PermissionModes)
		}
		if !hasDeadline || remaining <= 0 || remaining > 5*time.Second {
			t.Fatalf("-timeout 5s 应传入约 5s deadline: has=%v remaining=%s", hasDeadline, remaining)
		}
	})

	t.Run("timeout zero means no deadline", func(t *testing.T) {
		isolateCLIEnv(t)
		hasDeadline := true
		swapRunEngineTurn(t, func(ctx context.Context, _ workbench.EngineRunRequest) (*workbench.EngineRunResult, error) {
			_, hasDeadline = ctx.Deadline()
			return &workbench.EngineRunResult{RunID: "r3", SessionID: "s3", Outcome: workbench.EngineRunCompleted, State: "finished", Steps: 1, Finished: true}, nil
		})
		var out, errBuf bytes.Buffer
		code := run([]string{"run", "-dir", "repo", "-role", "analyst", "-prompt", "p", "-timeout", "0"}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("-timeout 0 exit = %d, want 0; err=%s", code, errBuf.String())
		}
		if hasDeadline {
			t.Fatal("-timeout 0 表示无限，传给 RunEngineTurn 的 ctx 不应有 deadline")
		}
	})
}

// TestCLIRunRejectsInvalidInputWithoutStarting 验证参数/环境错误在调用引擎前返回正确退出码：
// 必填缺失/非法 timeout/未知 flag 为 2；非法 COAGENTS_DSH_PERMISSION_MODES 为 1；hook 均不得被调用。
func TestCLIRunRejectsInvalidInputWithoutStarting(t *testing.T) {
	isolateCLIEnv(t)
	var calls atomic.Int64
	swapRunEngineTurn(t, func(context.Context, workbench.EngineRunRequest) (*workbench.EngineRunResult, error) {
		calls.Add(1)
		return &workbench.EngineRunResult{RunID: "should-not", SessionID: "should-not", Outcome: workbench.EngineRunCompleted, State: "finished", Steps: 1, Finished: true}, nil
	})
	dir := filepath.Join(t.TempDir(), "repo")
	validArgs := []string{"run", "-dir", dir, "-role", "analyst", "-prompt", "p"}
	runCase := func(t *testing.T, args []string) (int, string, string) {
		t.Helper()
		var out, errBuf bytes.Buffer
		code := run(args, &out, &errBuf)
		return code, out.String(), errBuf.String()
	}

	t.Run("missing required flags are exit 2", func(t *testing.T) {
		cases := [][]string{
			{"run"},
			{"run", "-dir", dir},
			{"run", "-dir", dir, "-role", "analyst"},
			{"run", "-role", "analyst", "-prompt", "p"},
			{"run", "-dir", dir, "-prompt", "p"},
		}
		for _, args := range cases {
			code, out, errText := runCase(t, args)
			if code != 2 {
				t.Fatalf("args %v exit = %d, want 2; out=%s err=%s", args, code, out, errText)
			}
			if !strings.Contains(errText, "必须指定 -dir、-role 与 -prompt") {
				t.Fatalf("args %v 错误应说明必填项: %s", args, errText)
			}
		}
	})

	t.Run("whitespace-only required flags are exit 2", func(t *testing.T) {
		// M-2：空白必填（含 tab/换行）按 trim 后为空判为参数错误 exit 2，必须在启动引擎/调用 hook 前拒绝。
		cases := [][]string{
			{"run", "-dir", "   ", "-role", "analyst", "-prompt", "p"},
			{"run", "-dir", "\t", "-role", "analyst", "-prompt", "p"},
			{"run", "-dir", dir, "-role", "   ", "-prompt", "p"},
			{"run", "-dir", dir, "-role", " \t\n ", "-prompt", "p"},
			{"run", "-dir", dir, "-role", "analyst", "-prompt", "   "},
			{"run", "-dir", dir, "-role", "analyst", "-prompt", " \t\n "},
		}
		for _, args := range cases {
			code, out, errText := runCase(t, args)
			if code != 2 {
				t.Fatalf("空白必填 args %v exit = %d, want 2; out=%s err=%s", args, code, out, errText)
			}
			if !strings.Contains(errText, "必须指定 -dir、-role 与 -prompt") {
				t.Fatalf("空白必填 args %v 错误应说明必填项: %s", args, errText)
			}
			if out != "" {
				t.Fatalf("空白参数错误不应有 stdout 结果: %q", out)
			}
		}
	})

	t.Run("negative timeout is exit 2", func(t *testing.T) {
		args := append(append([]string{}, validArgs...), "-timeout", "-5s")
		code, out, errText := runCase(t, args)
		if code != 2 {
			t.Fatalf("负 timeout exit = %d, want 2; out=%s err=%s", code, out, errText)
		}
		if !strings.Contains(errText, "-timeout 不能为负数") || !strings.Contains(errText, "0 表示无限") {
			t.Fatalf("负 timeout 错误应说明原因/0 语义: %s", errText)
		}
	})

	t.Run("malformed timeout and unknown flag are exit 2", func(t *testing.T) {
		for _, extra := range [][]string{{"-timeout", "not-a-duration"}, {"-timeout", "1x"}, {"-no-such-flag"}} {
			args := append(append([]string{}, validArgs...), extra...)
			code, out, errText := runCase(t, args)
			if code != 2 {
				t.Fatalf("args %v exit = %d, want 2; out=%s err=%s", args, code, out, errText)
			}
		}
	})

	t.Run("invalid work merge is exit 2 before engine", func(t *testing.T) {
		for _, raw := range []string{"", "AUTO", " auto", "manual ", "merge", "true"} {
			args := append(append([]string{}, validArgs...), "-work", raw)
			code, out, errText := runCase(t, args)
			if code != 2 {
				t.Fatalf("非法 -work %q exit = %d, want 2; out=%s err=%s", raw, code, out, errText)
			}
			if !strings.Contains(errText, "非法 -work") || !strings.Contains(errText, "manual 或 auto") {
				t.Fatalf("非法 -work %q 错误应说明可选值: %s", raw, errText)
			}
			if out != "" {
				t.Fatalf("非法 -work %q 不应有 stdout 结果: %q", raw, out)
			}
		}
	})

	t.Run("invalid permission env is exit 1 before engine", func(t *testing.T) {
		for _, raw := range []string{"read-only=", "read-only", "read-only=ro,", "read-only=ro,read-only=rw"} {
			t.Setenv("COAGENTS_DSH_PERMISSION_MODES", raw)
			code, out, errText := runCase(t, validArgs)
			if code != 1 {
				t.Fatalf("非法权限 env %q exit = %d, want 1; out=%s err=%s", raw, code, out, errText)
			}
			if !strings.Contains(errText, "无效的 COAGENTS_DSH_PERMISSION_MODES") || !strings.Contains(errText, "COAGENTS_DSH_PERMISSION_MODES") {
				t.Fatalf("非法权限 env %q 错误应指出 env 名: %s", raw, errText)
			}
		}
		t.Setenv("COAGENTS_DSH_PERMISSION_MODES", "")
	})

	if got := calls.Load(); got != 0 {
		t.Fatalf("参数/环境错误不得启动 RunEngineTurn，实际调用 %d 次", got)
	}
}

// cliRunStubbed 用给定 stub 结果/错误执行一次 run，返回退出码/stdout/stderr（隔离环境，hook 自动恢复）。
func cliRunStubbed(t *testing.T, res *workbench.EngineRunResult, runErr error) (int, string, string) {
	t.Helper()
	swapRunEngineTurn(t, func(context.Context, workbench.EngineRunRequest) (*workbench.EngineRunResult, error) {
		return res, runErr
	})
	var out, errBuf bytes.Buffer
	code := run([]string{"run", "-dir", "repo", "-role", "analyst", "-prompt", "p"}, &out, &errBuf)
	return code, out.String(), errBuf.String()
}

// TestCLIRunOutcomeOutputAndExitCodes 验证 CLI 对 RunEngineTurn 结果的输出/退出码映射：
// completed=0 并打印真实 Final；needs-human/pending-questions/cancelled/timeout=1 且不伪造 Final；
// needs-human 打真实 Reason 到 stderr；错误（锁/关闭/空结果）如实透传且 exit1；警告不掩盖结果。
func TestCLIRunOutcomeOutputAndExitCodes(t *testing.T) {
	isolateCLIEnv(t)

	t.Run("completed prints facts and final exit 0", func(t *testing.T) {
		code, out, errText := cliRunStubbed(t, &workbench.EngineRunResult{
			RunID: "run-c", SessionID: "sess-c", Outcome: workbench.EngineRunCompleted, State: "finished",
			Steps: 2, Finished: true, Final: "真实 final\n第二行",
		}, nil)
		if code != 0 {
			t.Fatalf("completed exit = %d, want 0; err=%s", code, errText)
		}
		for _, want := range []string{
			"run=run-c session=sess-c outcome=completed state=finished steps=2\n",
			"真实 final\n第二行\n",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("completed stdout 缺少 %q: %q", want, out)
			}
		}
		if errText != "" {
			t.Fatalf("completed 不应写 stderr: %q", errText)
		}
	})

	t.Run("completed with warning still exit 0", func(t *testing.T) {
		code, out, errText := cliRunStubbed(t, &workbench.EngineRunResult{
			RunID: "run-w", SessionID: "sess-w", Outcome: workbench.EngineRunCompleted, State: "finished",
			Steps: 1, Finished: true, Final: "ok", Warnings: []string{"非致命诊断原文"},
		}, nil)
		if code != 0 {
			t.Fatalf("completed+warning exit = %d, want 0", code)
		}
		if !strings.Contains(out, "outcome=completed") || !strings.Contains(errText, "run warning: 非致命诊断原文") {
			t.Fatalf("警告应打印但不改变成功: out=%q err=%q", out, errText)
		}
	})

	t.Run("needs-human prints real reason no final exit 1", func(t *testing.T) {
		code, out, errText := cliRunStubbed(t, &workbench.EngineRunResult{
			RunID: "run-nh", SessionID: "sess-nh", Outcome: workbench.EngineRunNeedsHuman, State: "needs-human",
			Steps: 1, NeedsHuman: true, Reason: "步骤执行失败: provider quota exceeded", Final: "DO-NOT-PRINT-FINAL",
		}, nil)
		if code != 1 {
			t.Fatalf("needs-human exit = %d, want 1", code)
		}
		if !strings.Contains(out, "run=run-nh session=sess-nh outcome=needs-human state=needs-human steps=1\n") {
			t.Fatalf("needs-human 事实行缺失: %q", out)
		}
		if strings.Contains(out, "DO-NOT-PRINT-FINAL") || strings.Contains(errText, "DO-NOT-PRINT-FINAL") {
			t.Fatalf("needs-human 不得伪造/打印 Final: out=%q err=%q", out, errText)
		}
		if !strings.Contains(errText, "run needs-human: 步骤执行失败: provider quota exceeded") {
			t.Fatalf("needs-human 应把真实 Reason 打到 stderr: %q", errText)
		}
	})

	t.Run("needs-human without reason reports honest fallback exit 1", func(t *testing.T) {
		code, out, errText := cliRunStubbed(t, &workbench.EngineRunResult{
			RunID: "run-nh2", SessionID: "sess-nh2", Outcome: workbench.EngineRunNeedsHuman, State: "needs-human",
			Steps: 1, NeedsHuman: true,
		}, nil)
		if code != 1 {
			t.Fatalf("needs-human(empty reason) exit = %d, want 1", code)
		}
		if !strings.Contains(out, "outcome=needs-human state=needs-human") || !strings.Contains(errText, "未提供 Reason") {
			t.Fatalf("空 Reason 应如实说明而未提供虚假原因: out=%q err=%q", out, errText)
		}
	})

	t.Run("pending-questions does not print final exit 1", func(t *testing.T) {
		code, out, errText := cliRunStubbed(t, &workbench.EngineRunResult{
			RunID: "run-q", SessionID: "sess-q", Outcome: workbench.EngineRunPendingQuestions, State: "idle",
			Steps: 1, PendingQuestions: 2, Final: "DRAFT-FINAL-MUST-NOT-PRINT",
		}, nil)
		if code != 1 {
			t.Fatalf("pending-questions exit = %d, want 1", code)
		}
		if !strings.Contains(out, "run=run-q session=sess-q outcome=pending-questions state=idle steps=1\n") {
			t.Fatalf("pending-questions 事实行缺失: %q", out)
		}
		if strings.Contains(out, "DRAFT-FINAL-MUST-NOT-PRINT") || strings.Contains(errText, "DRAFT-FINAL-MUST-NOT-PRINT") {
			t.Fatalf("pending-questions 不得打印/伪造 Final: out=%q err=%q", out, errText)
		}
		if !strings.Contains(errText, "run pending-questions: 2 个待答问题等待回答") || !strings.Contains(errText, "未调用 run.finish") {
			t.Fatalf("pending-questions 诊断应说明等待回答/未 finish: %q", errText)
		}
	})

	t.Run("awaiting-merge lists unpublished packages and does not print final exit 1", func(t *testing.T) {
		code, out, errText := cliRunStubbed(t, &workbench.EngineRunResult{
			RunID: "run-am", SessionID: "sess-am", Outcome: workbench.EngineRunAwaitingMerge, State: "idle",
			Steps: 3, Finished: false, NeedsHuman: false, PendingQuestions: 0,
			AwaitingPackages: []workbench.EngineRunPackage{
				{ID: "WP-1", Status: engine.PkgPassed},
				{ID: "WP-2", Status: engine.PkgAwaitingReview},
				{ID: "WP-3", Status: engine.PkgNeedsHuman},
			},
			Final: "DRAFT-FINAL-MUST-NOT-PRINT",
		}, nil)
		if code != 1 {
			t.Fatalf("awaiting-merge exit = %d, want 1", code)
		}
		wantLine := "run=run-am session=sess-am outcome=awaiting-merge state=idle steps=3\n"
		if !strings.Contains(out, wantLine) {
			t.Fatalf("awaiting-merge 事实行缺失（want %q）: %q", wantLine, out)
		}
		for _, forbidden := range []string{
			"DRAFT-FINAL-MUST-NOT-PRINT", "outcome=completed", "outcome=needs-human", "outcome=pending-questions",
		} {
			if strings.Contains(out, forbidden) || strings.Contains(errText, forbidden) {
				t.Fatalf("awaiting-merge 不得打印 Final 或伪 completed/needs-human/pending（%q）: out=%q err=%q", forbidden, out, errText)
			}
		}
		for _, want := range []string{
			"run awaiting-merge: 3 个工作包尚未合并发布：",
			"WP-1[passed]",
			"WP-2[awaiting-review]",
			"WP-3[needs-human]",
			"未调用 run.finish",
			"run 保持未完成",
			"请通过桌面/后续入口人工确认合并（待验收/合并卡）后再继续",
		} {
			if !strings.Contains(errText, want) {
				t.Fatalf("awaiting-merge stderr 缺少真实摘要 %q: %q", want, errText)
			}
		}
		for _, forbidden := range []string{"run needs-human:", "run pending-questions:", "needs-human（未提供 Reason）"} {
			if strings.Contains(errText, forbidden) {
				t.Fatalf("awaiting-merge 不得作为 needs-human/pending 输出（%q）: %q", forbidden, errText)
			}
		}
	})

	t.Run("awaiting-merge with work auto reports unmet auto publish conditions not manual card", func(t *testing.T) {
		swapRunEngineTurn(t, func(context.Context, workbench.EngineRunRequest) (*workbench.EngineRunResult, error) {
			return &workbench.EngineRunResult{
				RunID: "run-am-auto", SessionID: "sess-am-auto", Outcome: workbench.EngineRunAwaitingMerge, State: "idle",
				Steps: 3, Finished: false, NeedsHuman: false,
				AwaitingPackages: []workbench.EngineRunPackage{{ID: "WP-1", Status: engine.PkgNeedsHuman}},
				Final:            "DRAFT-FINAL-MUST-NOT-PRINT",
			}, nil
		})
		var out, errBuf bytes.Buffer
		code := run([]string{"run", "-dir", "repo", "-role", "analyst", "-prompt", "p", "-work", "auto"}, &out, &errBuf)
		if code != 1 {
			t.Fatalf("auto awaiting-merge exit = %d, want 1; out=%s err=%s", code, out.String(), errBuf.String())
		}
		if !strings.Contains(out.String(), "run=run-am-auto session=sess-am-auto outcome=awaiting-merge state=idle steps=3\n") {
			t.Fatalf("auto awaiting-merge 事实行缺失: %q", out.String())
		}
		if strings.Contains(out.String(), "DRAFT-FINAL-MUST-NOT-PRINT") || strings.Contains(out.String(), "outcome=completed") {
			t.Fatalf("auto awaiting-merge 不得打印 Final/伪 completed: %q", out.String())
		}
		errText := errBuf.String()
		for _, want := range []string{
			"run awaiting-merge: 1 个工作包尚未自动合并发布：WP-1[needs-human]",
			"-work auto 不会绕过审阅门禁/写域/冲突检查",
			"当前未满足自动发布条件",
			"未调用 run.finish",
			"run 保持未完成",
			"请查看未发布包状态",
		} {
			if !strings.Contains(errText, want) {
				t.Fatalf("auto awaiting-merge stderr 缺少真实摘要 %q: %q", want, errText)
			}
		}
		for _, forbidden := range []string{"人工确认合并", "待验收/合并卡", "outcome=completed", "DRAFT-FINAL-MUST-NOT-PRINT"} {
			if strings.Contains(errText, forbidden) || strings.Contains(out.String(), forbidden) {
				t.Fatalf("auto awaiting-merge 不得误导为人工卡/完成（%q）: out=%q err=%q", forbidden, out.String(), errText)
			}
		}
	})

	t.Run("awaiting-merge without package details uses honest fallback exit 1", func(t *testing.T) {
		code, out, errText := cliRunStubbed(t, &workbench.EngineRunResult{
			RunID: "run-am0", SessionID: "sess-am0", Outcome: workbench.EngineRunAwaitingMerge, State: "idle", Steps: 1,
		}, nil)
		if code != 1 {
			t.Fatalf("awaiting-merge(no detail) exit = %d, want 1", code)
		}
		if !strings.Contains(out, "run=run-am0 session=sess-am0 outcome=awaiting-merge state=idle steps=1\n") {
			t.Fatalf("awaiting-merge(no detail) 事实行缺失: %q", out)
		}
		for _, want := range []string{"0 个工作包尚未合并发布", "Engine 未返回未发布包明细", "未调用 run.finish"} {
			if !strings.Contains(errText, want) {
				t.Fatalf("awaiting-merge 空包明细应诚实说明 %q: %q", want, errText)
			}
		}
	})

	t.Run("cancelled exit 1 with context error", func(t *testing.T) {
		runErr := fmt.Errorf("run: run run-x 在完成前上下文已结束（已 best-effort 请求取消真实在飞步骤，未调用 run.finish，未伪造最终结果）: %w", context.Canceled)
		code, out, errText := cliRunStubbed(t, &workbench.EngineRunResult{
			RunID: "run-x", SessionID: "sess-x", Outcome: workbench.EngineRunCancelled, State: "running", Steps: 2,
			Warnings: []string{"请求取消在飞步骤失败: injected"},
		}, runErr)
		if code != 1 {
			t.Fatalf("cancelled exit = %d, want 1", code)
		}
		if !strings.Contains(out, "run=run-x session=sess-x outcome=cancelled state=running steps=2\n") {
			t.Fatalf("cancelled 事实行缺失: %q", out)
		}
		if !strings.Contains(errText, "context canceled") || !strings.Contains(errText, "未调用 run.finish") {
			t.Fatalf("cancelled 应如实打印 ctx 错误/未 finish 说明: %q", errText)
		}
		if !strings.Contains(errText, "run warning: 请求取消在飞步骤失败: injected") {
			t.Fatalf("取消请求失败应作为真实警告输出: %q", errText)
		}
		if strings.Contains(errText, "run: run: ") {
			t.Fatalf("错误不应重复 run: 前缀: %q", errText)
		}
	})

	t.Run("timeout exit 1 with deadline error", func(t *testing.T) {
		runErr := fmt.Errorf("run: run run-t 在完成前上下文已结束: %w", context.DeadlineExceeded)
		code, out, errText := cliRunStubbed(t, &workbench.EngineRunResult{
			RunID: "run-t", SessionID: "sess-t", Outcome: workbench.EngineRunTimeout, State: "running", Steps: 2,
		}, runErr)
		if code != 1 {
			t.Fatalf("timeout exit = %d, want 1", code)
		}
		if !strings.Contains(out, "run=run-t session=sess-t outcome=timeout state=running steps=2\n") {
			t.Fatalf("timeout 事实行缺失: %q", out)
		}
		if !strings.Contains(errText, "context deadline exceeded") {
			t.Fatalf("timeout 应如实打印 deadline 错误: %q", errText)
		}
	})

	t.Run("lock error passthrough exit 1", func(t *testing.T) {
		runErr := errors.New(`workbench: 获取 engine 数据根单实例锁失败（C:\data-root）: runlock: lock busy (owner=desktop, purpose=engine)`)
		code, out, errText := cliRunStubbed(t, nil, runErr)
		if code != 1 {
			t.Fatalf("锁错误 exit = %d, want 1", code)
		}
		if out != "" {
			t.Fatalf("锁冲突不应打印事实行/伪造结果: %q", out)
		}
		if !strings.Contains(errText, "run: workbench: 获取 engine 数据根单实例锁失败（C:\\data-root）") ||
			!strings.Contains(errText, "owner=desktop") {
			t.Fatalf("锁错误应原样透传（含真实数据根/占用者）: %q", errText)
		}
	})

	t.Run("prefixed run error is not double-prefixed", func(t *testing.T) {
		runErr := errors.New(`run: 提交输入失败: workbench: 默认角色 "coder"（成员 coder.coder，sandbox="workspace-write"）不是只读角色：写角色需工作包/受信写计划，P2 尚未接线，未创建/冻结会话（草稿保留）`)
		code, out, errText := cliRunStubbed(t, nil, runErr)
		if code != 1 {
			t.Fatalf("写角色拒绝 exit = %d, want 1", code)
		}
		if out != "" {
			t.Fatalf("写角色拒绝不应打印事实行/伪造成功: %q", out)
		}
		if !strings.Contains(errText, "写角色需工作包/受信写计划") || strings.Contains(errText, "run: run: ") {
			t.Fatalf("RunEngineTurn 的 run: 前缀应保留且不重复: %q", errText)
		}
	})

	t.Run("completed but close failure is not success", func(t *testing.T) {
		closeErr := errors.New("run: 关闭 engine app 失败: injected close failure")
		code, out, errText := cliRunStubbed(t, &workbench.EngineRunResult{
			RunID: "run-cl", SessionID: "sess-cl", Outcome: workbench.EngineRunCompleted, State: "finished",
			Steps: 1, Finished: true, Final: "real final before close failure",
		}, closeErr)
		if code != 1 {
			t.Fatalf("completed+close error exit = %d, want 1（资源释放失败不得报成功）", code)
		}
		if !strings.Contains(out, "outcome=completed state=finished") || !strings.Contains(out, "real final before close failure") {
			t.Fatalf("真实完成事实仍应打印: %q", out)
		}
		if !strings.Contains(errText, "关闭 engine app 失败: injected close failure") {
			t.Fatalf("Close 错误应透传: %q", errText)
		}
	})

	t.Run("nil result and missing ids are errors", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			res  *workbench.EngineRunResult
		}{
			{"nil result", nil},
			{"missing run id", &workbench.EngineRunResult{SessionID: "sess-x", Outcome: workbench.EngineRunCompleted, State: "finished", Finished: true}},
			{"missing session id", &workbench.EngineRunResult{RunID: "run-x", Outcome: workbench.EngineRunCompleted, State: "finished", Finished: true}},
		} {
			code, out, errText := cliRunStubbed(t, tc.res, nil)
			if code != 1 {
				t.Fatalf("%s exit = %d, want 1", tc.name, code)
			}
			if !strings.Contains(errText, "没有返回真实的 run/session 结果") {
				t.Fatalf("%s 应明确报缺失结果: out=%q err=%q", tc.name, out, errText)
			}
			if strings.Contains(out, "outcome=completed") {
				t.Fatalf("%s 不得打印伪 completed 事实行: %q", tc.name, out)
			}
		}
	})
}

// TestCLISessionsUsesReadOnlyListing 验证 sessions 走只读持久化列表 hook（绝不调用 LocalEngine/run hook）：
// data-root 默认/显式传递、真实字段输出（session/run/missing-run/orphan session-missing）、空提示、
// JSON 输出、读取错误 exit1。不启动 Engine/Runner/模型。
func TestCLISessionsUsesReadOnlyListing(t *testing.T) {
	isolateCLIEnv(t)
	var runCalls atomic.Int64
	swapRunEngineTurn(t, func(context.Context, workbench.EngineRunRequest) (*workbench.EngineRunResult, error) {
		runCalls.Add(1)
		return nil, errors.New("sessions 不应调用 runEngineTurnFn")
	})

	t.Run("explicit data dir lists real fields", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "sessions-data-root")
		created1 := time.Date(2026, 12, 26, 2, 3, 4, 0, time.UTC)
		created2 := created1.Add(time.Hour)
		created3 := created2.Add(time.Hour)
		var gotRoot string
		swapReadEngineSessions(t, func(root string) (workbench.EngineSessionsListing, error) {
			gotRoot = root
			return workbench.EngineSessionsListing{
				DataRoot: root,
				Sessions: []workbench.EngineSessionListing{{
					ID: "sess-a", Dir: `D:\repo-a`, DefaultRole: "analyst", Frozen: true, Closed: false,
					RunIDs: []string{"run-1", "run-2", "run-gone"}, MissingRunIDs: []string{"run-gone"},
					Runs: []workbench.EngineRunListing{
						{ID: "run-1", SessionID: "sess-a", State: "finished", Finished: true, StepCount: 1, CreatedAt: created1},
						{ID: "run-2", SessionID: "sess-a", State: "needs-human", NeedsHuman: true, Reason: "步骤执行失败: quota", StepCount: 2, CreatedAt: created2},
					},
				}},
				OrphanRuns: []workbench.EngineRunListing{
					{ID: "run-orphan", SessionID: "sess-missing", State: "idle", StepCount: 1, CreatedAt: created3},
				},
			}, nil
		})
		var out, errBuf bytes.Buffer
		code := run([]string{"sessions", "-data-dir", "  " + dataDir + "  "}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("sessions exit = %d, want 0; err=%s", code, errBuf.String())
		}
		if gotRoot != dataDir {
			t.Fatalf("sessions 传给只读读取器的 dataRoot = %q, want %q", gotRoot, dataDir)
		}
		stdout := out.String()
		wantLines := []string{
			"data-root: " + dataDir + "\n",
			"session=sess-a dir=D:\\repo-a role=analyst frozen=true closed=false\n",
			"  run=run-1 state=finished finished=true needs-human=false reason=\"\" steps=1 created=2026-12-26T02:03:04Z\n",
			"  run=run-2 state=needs-human finished=false needs-human=true reason=\"步骤执行失败: quota\" steps=2 created=2026-12-26T03:03:04Z\n",
			"  missing-run=run-gone (sessions 引用了该 run，但未找到 runs/run-gone/engine-state.json；不猜测其状态)\n",
			"orphan-runs (session-missing；无对应 sessions/<id>.json 记录):\n",
			"  run=run-orphan session=sess-missing state=idle finished=false needs-human=false reason=\"\" steps=1 created=2026-12-26T04:03:04Z\n",
		}
		prev := -1
		for _, want := range wantLines {
			idx := strings.Index(stdout, want)
			if idx < 0 {
				t.Fatalf("sessions 输出缺少行 %q:\n%s", want, stdout)
			}
			if idx <= prev {
				t.Fatalf("sessions 输出顺序错误（%q 应在先前行之后）:\n%s", want, stdout)
			}
			prev = idx
		}
		if errBuf.Len() != 0 {
			t.Fatalf("sessions 成功不应写 stderr: %q", errBuf.String())
		}
	})

	t.Run("json output round-trips listing", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "json-root")
		created := time.Date(2026, 12, 26, 5, 6, 7, 0, time.UTC)
		wantListing := workbench.EngineSessionsListing{
			DataRoot: dataDir,
			Sessions: []workbench.EngineSessionListing{{
				ID: "sess-j", Dir: "/repos/j", DefaultRole: "analyst", Frozen: true, Closed: true,
				RunIDs: []string{"run-j"}, Runs: []workbench.EngineRunListing{
					{ID: "run-j", SessionID: "sess-j", State: "finished", Finished: true, StepCount: 3, CreatedAt: created},
				},
			}},
			OrphanRuns: []workbench.EngineRunListing{},
		}
		swapReadEngineSessions(t, func(root string) (workbench.EngineSessionsListing, error) {
			l := wantListing
			l.DataRoot = root
			return l, nil
		})
		var out, errBuf bytes.Buffer
		code := run([]string{"sessions", "-data-dir", dataDir, "-json"}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("sessions -json exit = %d, want 0; err=%s", code, errBuf.String())
		}
		var got workbench.EngineSessionsListing
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("sessions -json 输出不是合法 listing JSON: %v\n%s", err, out.String())
		}
		if !reflect.DeepEqual(got, wantListing) {
			t.Fatalf("sessions -json round-trip 不一致:\ngot=%+v\nwant=%+v", got, wantListing)
		}
		if strings.Contains(out.String(), "data-root:") || strings.Contains(out.String(), "session=") {
			t.Fatalf("-json 应只输出 JSON，不混非 JSON 行: %s", out.String())
		}
	})

	t.Run("default data root empty listing gives explicit message", func(t *testing.T) {
		wantRoot, derr := workbench.DefaultEngineDataRoot()
		if derr != nil {
			t.Fatalf("DefaultEngineDataRoot: %v", derr)
		}
		var gotRoot string
		swapReadEngineSessions(t, func(root string) (workbench.EngineSessionsListing, error) {
			gotRoot = root
			return workbench.EngineSessionsListing{
				DataRoot: root, Sessions: []workbench.EngineSessionListing{}, OrphanRuns: []workbench.EngineRunListing{},
			}, nil
		})
		var out, errBuf bytes.Buffer
		code := run([]string{"sessions"}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("sessions(empty) exit = %d, want 0; err=%s", code, errBuf.String())
		}
		if gotRoot != wantRoot {
			t.Fatalf("sessions 默认 dataRoot = %q, want DefaultEngineDataRoot()=%q", gotRoot, wantRoot)
		}
		stdout := out.String()
		if !strings.Contains(stdout, "data-root: "+wantRoot+"\n") {
			t.Fatalf("sessions 应打印 data-root: %q", stdout)
		}
		if !strings.Contains(stdout, "该 data-root 下没有持久化 Engine 会话") {
			t.Fatalf("无会话应明确提示该 data-root 下没有持久化 Engine 会话: %q", stdout)
		}
		for _, forbidden := range []string{"session=", "run=", "当前进程", "最近 Git 工作区"} {
			if strings.Contains(stdout, forbidden) {
				t.Fatalf("空 sessions 不得输出假会话/本地进程信息 %q: %q", forbidden, stdout)
			}
		}
		// JSON 空列表也必须是 [] 而非 null（消费方可稳定解析）。
		out.Reset()
		errBuf.Reset()
		code = run([]string{"sessions", "-json"}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("sessions -json(empty) exit = %d, want 0", code)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
			t.Fatalf("sessions -json(empty) 非法 JSON: %v\n%s", err, out.String())
		}
		if string(raw["sessions"]) != "[]" || string(raw["orphanRuns"]) != "[]" {
			t.Fatalf("空 listing JSON 应为 sessions:[]/orphanRuns:[]，实际 %s", out.String())
		}
	})

	t.Run("read error exits 1 with real path", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "broken-root")
		badPath := filepath.Join(dataDir, "sessions", "bad.json")
		swapReadEngineSessions(t, func(root string) (workbench.EngineSessionsListing, error) {
			return workbench.EngineSessionsListing{DataRoot: root}, fmt.Errorf("workbench: 解析持久会话文件 %s 失败: invalid character 'x'", badPath)
		})
		var out, errBuf bytes.Buffer
		code := run([]string{"sessions", "-data-dir", dataDir}, &out, &errBuf)
		if code != 1 {
			t.Fatalf("sessions 损坏读取 exit = %d, want 1", code)
		}
		if out.Len() != 0 {
			t.Fatalf("读取失败不应输出伪造列表: %q", out.String())
		}
		if !strings.Contains(errBuf.String(), "sessions: ") || !strings.Contains(errBuf.String(), badPath) {
			t.Fatalf("sessions 错误应含前缀与真实路径: %q", errBuf.String())
		}
	})

	if got := runCalls.Load(); got != 0 {
		t.Fatalf("sessions 不得调用 runEngineTurnFn，实际 %d 次", got)
	}
}

// TestCLIHelpDocumentsAwaitingMergeOutcome 锁定 P7e-2 的 help 契约：outcome 列表/退出码包含 awaiting-merge，
// 并说明未发布工作包（ID[status]）、未调用 run.finish、不打印 Final、人工确认合并（待验收/合并卡）后继续；
// P7e-2 修订还锁定 awaiting 条件：存在未发布包、无 running/cancelling、queued 仅在等待未发布依赖（依赖排队
// 不算活跃运行、不取消下游），可运行 queued（无依赖/依赖已 published/依赖包不存在）不判 awaiting。
func TestCLIHelpDocumentsAwaitingMergeOutcome(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"-help"}, &out, &errBuf); code != 0 {
		t.Fatalf("-help exit = %d, stderr=%s", code, errBuf.String())
	}
	help := out.String()
	for _, want := range []string{
		"outcome=<completed|needs-human|pending-questions|awaiting-merge|cancelled|timeout>",
		"awaiting-merge 表示已派发工作包尚未全部合并发布",
		"不调用 run.finish",
		"不打印 Final",
		"不伪造 completed/needs-human",
		"工作包 ID[status]",
		"人工确认合并（待验收/合并卡）后再继续",
		"无 running/cancelling 步骤",
		"剩余 queued 步骤（若有）仅在等待未发布依赖包",
		"排队不算活跃运行，不取消下游 queued",
		"无依赖/依赖已 published/依赖包不存在",
		"继续等待 Engine 推进，不判 awaiting",
		"awaiting-merge/错误/超时/信号=1",
	} {
		if !strings.Contains(help, want) {
			t.Fatalf("帮助文本缺少 P7e-2 awaiting-merge 说明 %q:\n%s", want, help)
		}
	}
}
