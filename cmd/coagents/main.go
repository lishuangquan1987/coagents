// Command coagents 启动 Coagents 原生桌面主窗口（默认 M3 群聊工作台，mygo-antdesign v2）。
// M3 默认使用真实 Engine 后端（-backend engine）；-backend local 仅保留为显式选择的旧 M1/只读预览。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"coagents/internal/agent/discovery"
	"coagents/internal/driverboot"
	"coagents/internal/runlock"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

const (
	backendLocal  = "local"
	backendEngine = "engine"
)

const (
	m3DesktopTitle = "Coagents — 多智能体群聊工作台"
	m1DesktopTitle = "Coagents — 多智能体工作台"
)

// exitError 是带退出码的命令行错误：2 为用法/参数组合错误，1 为其它启动或环境错误。
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

// cliConfig 是解析环境后的完整桌面启动配置。
type cliConfig struct {
	backend         string
	dir             string
	scan            bool
	m1              bool
	dataDir         string
	globalDir       string
	permissionModes map[string]string
}

// cliFlags 是纯 flag 值（尚未做 backend 组合校验与环境解析）。
type cliFlags struct {
	backend string
	dir     string
	scan    bool
	m1      bool
	dataDir string
}

// usageText 返回 coagents 的帮助文本（默认 engine、显式 -backend local 只读预览说明与全部 flag）。
func usageText() string {
	fs, _ := newFlagSet()
	var b strings.Builder
	b.WriteString("用法: coagents [flags]\n\n")
	b.WriteString("Coagents 原生桌面工作台。默认使用真实 Engine 后端（-backend engine；多角色调度/持久化 feed），\n")
	b.WriteString("需要可用校准驱动；无可用驱动时启动失败（exit 1）。\n")
	b.WriteString("-backend local 仅为显式 opt-in 的旧 M1/只读预览，不支持配置角色成员或真实协同。\n\n")
	b.WriteString("桌面单实例锁：<GlobalDir>/locks/desktop.lock（local/engine 两种后端都会获取；同一 GlobalDir 的第二实例拒绝启动，exit 1）。\n\n")
	b.WriteString("Flags:\n")
	fs.SetOutput(&b)
	fs.PrintDefaults()
	return b.String()
}

// newFlagSet 注册 coagents 的全部 flag；输出丢弃，由 run 统一打印错误与用法。
func newFlagSet() (*flag.FlagSet, *cliFlags) {
	f := &cliFlags{}
	fs := flag.NewFlagSet("coagents", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	fs.StringVar(&f.backend, "backend", backendEngine, "后端：engine（默认，真实 Engine；需要可用校准驱动）或 local（显式只读预览/旧 M1）")
	fs.StringVar(&f.dataDir, "data-dir", "", "engine 后端的数据根（默认 <用户配置目录>/Coagents/engine，Linux 为 coagents/engine；仅 -backend engine 使用）")
	fs.StringVar(&f.dir, "dir", "", "启动后自动打开的 Git 工作区目录（可选）")
	fs.BoolVar(&f.m1, "m1", false, "使用旧版 M1 单页视图（须同时指定 -backend local；默认启动 M3 群聊工作台）")
	fs.BoolVar(&f.scan, "scan", true, "首次无 agents.json 缓存时自动扫描本地 agent 驱动")
	return fs, f
}

// parseCLI 解析 flag、校验 -backend 与 -m1 的组合，并解析 COAGENTS_GLOBAL_DIR /
// COAGENTS_DSH_PERMISSION_MODES（空全局目录回退 discovery.GlobalDir()，空权限映射为 nil）。
// 用法与 backend/组合错误返回 code=2 的 exitError；环境/目录解析错误返回普通 error（exit 1）。
// 不做任何 UI/磁盘初始化，便于纯函数测试。
func parseCLI(args []string, getenv func(string) string) (cliConfig, error) {
	fs, f := newFlagSet()
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cliConfig{}, err
		}
		return cliConfig{}, &exitError{code: 2, err: err}
	}
	if fs.NArg() > 0 {
		return cliConfig{}, &exitError{code: 2, err: fmt.Errorf("不接受位置参数: %s", strings.Join(fs.Args(), " "))}
	}
	switch f.backend {
	case backendLocal, backendEngine:
	default:
		return cliConfig{}, &exitError{code: 2, err: fmt.Errorf("-backend 只接受 local 或 engine，收到 %q", f.backend)}
	}
	if f.m1 && f.backend == backendEngine {
		return cliConfig{}, &exitError{code: 2, err: errors.New("-m1 仅支持 -backend local；请显式指定 -backend local -m1 启动旧版 M1 视图（默认 engine 仅提供 M3）")}
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	globalDir := strings.TrimSpace(getenv("COAGENTS_GLOBAL_DIR"))
	if globalDir == "" {
		gd, err := discovery.GlobalDir()
		if err != nil {
			return cliConfig{}, fmt.Errorf("解析全局配置目录失败（COAGENTS_GLOBAL_DIR 为空）: %w", err)
		}
		globalDir = gd
	}
	modes, err := driverboot.ParsePermissionModes(getenv("COAGENTS_DSH_PERMISSION_MODES"))
	if err != nil {
		return cliConfig{}, fmt.Errorf("无效的 COAGENTS_DSH_PERMISSION_MODES: %w", err)
	}
	return cliConfig{
		backend:         f.backend,
		dir:             f.dir,
		scan:            f.scan,
		m1:              f.m1,
		dataDir:         f.dataDir,
		globalDir:       globalDir,
		permissionModes: modes,
	}, nil
}

// exitCode 把错误映射为进程退出码：nil/Help 为 0，带 exitError 取其 code，其它为 1。
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	return 1
}

// main 统一退出：run 负责正常 defer 释放桌面锁与 Engine app，避免 log.Fatalf 绕过清理。
func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

// run 解析参数并运行桌面后端；返回进程退出码。用法错误打印错误+用法（exit 2），启动/环境错误
// 打印错误（exit 1）；-h/--help 只打印用法（exit 0）。
func run(args []string, output io.Writer) int {
	cfg, err := parseCLI(args, os.Getenv)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(output, usageText())
			return 0
		}
		fmt.Fprintf(output, "coagents: %v\n", err)
		if code := exitCode(err); code == 2 {
			fmt.Fprint(output, usageText())
		}
		return exitCode(err)
	}
	if err := runApp(cfg, output); err != nil {
		fmt.Fprintf(output, "coagents: %v\n", err)
		return exitCode(err)
	}
	return 0
}

// runApp 先取 <GlobalDir>/locks/desktop.lock（两种后端都取；失败原样返回含 owner/path 的错误），再启动
// 选定后端；defer 逆序释放 Engine app（engine→agents→store→数据根锁）与桌面锁。启动失败返回 error 由
// run 打印并非零退出，所有已取锁/资源都由 defer 释放（绝不调用 log.Fatalf 绕过 defer）。
func runApp(cfg cliConfig, output io.Writer) (err error) {
	desktopLockPath := filepath.Join(cfg.globalDir, "locks", "desktop.lock")
	lock, lerr := runlock.AcquireWithPurpose(desktopLockPath, "desktop")
	if lerr != nil {
		return fmt.Errorf("获取桌面单实例锁失败（%s）: %w", desktopLockPath, lerr)
	}
	defer func() {
		if rerr := lock.Release(); rerr != nil {
			err = errors.Join(err, fmt.Errorf("释放桌面单实例锁失败: %w", rerr))
		}
	}()

	if cfg.backend == backendEngine {
		app, oerr := workbench.OpenEngineApp(context.Background(), workbench.EngineAppOptions{
			DataRoot:        cfg.dataDir,
			GlobalDir:       cfg.globalDir,
			PermissionModes: cfg.permissionModes,
			AutoScan:        cfg.scan,
		})
		if oerr != nil {
			return fmt.Errorf("coagents Engine 后端启动失败: %w", oerr)
		}
		defer func() {
			if cerr := app.Close(); cerr != nil {
				err = errors.Join(err, fmt.Errorf("关闭 engine app 失败: %w", cerr))
			}
		}()
		m3 := ui.NewM3Controller(app.Backend)
		if cfg.dir != "" {
			if werr := m3.OpenWorkspace(cfg.dir); werr != nil {
				// 不伪成功：错误既记录到 stderr，也已由 M3Controller 写入界面 Notice；继续显示界面。
				fmt.Fprintf(output, "coagents: 打开初始工作区 %q 失败（界面会显示错误提示）: %v\n", cfg.dir, werr)
			}
		}
		if derr := ui.RunM3DesktopApp(m3DesktopTitle, m3); derr != nil {
			return fmt.Errorf("coagents M3 desktop exited: %w", derr)
		}
		return nil
	}

	// 显式 -backend local：仅保留旧 M1/只读预览的 LocalEngine 逻辑，不默认进入。
	local := ui.NewLocalEngine(ui.LocalEngineOptions{
		AutoScan:        cfg.scan,
		GlobalDir:       cfg.globalDir,
		PermissionModes: cfg.permissionModes,
	})
	local.Start()
	ctrl := ui.NewController(local)
	if cfg.dir != "" {
		if werr := ctrl.OpenWorkspace(cfg.dir); werr != nil {
			// 既有行为：窗口继续显示，LocalEngine 的本地提示仍在界面可见；这里只补日志不静默吞错。
			fmt.Fprintf(output, "coagents: 打开初始工作区 %q 失败（界面会显示错误提示）: %v\n", cfg.dir, werr)
		}
	}
	if !cfg.m1 {
		m3 := ui.NewM3Controller(local)
		if derr := ui.RunM3DesktopApp(m3DesktopTitle, m3); derr != nil {
			return fmt.Errorf("coagents M3 desktop exited: %w", derr)
		}
		return nil
	}
	if derr := ui.RunDesktopApp(m1DesktopTitle, ctrl); derr != nil {
		return fmt.Errorf("coagents desktop exited: %w", derr)
	}
	return nil
}
