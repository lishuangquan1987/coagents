// Command coagents-cli 是 Coagents 的命令行运维入口。
// 它直接复用 internal/agent/discovery、dsh/acp 驱动与 UI 共用的本地 M1Engine
// 适配层（ui.LocalEngine），不另搭业务状态机。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"coagents/internal/roles"
	"coagents/internal/ui"
)

const usageText = `Coagents 命令行运维工具

用法:
  coagents-cli scan [-path <manual>] [-vendor <dsh|claude|codex|reasonix>] [-skip] [-json]
      执行真实只读驱动扫描；指定 -path 时只探测手动路径。
      -skip 在扫描进行中立即请求跳过当前批次（不写缓存、不留后台继续写入）。
  coagents-cli probe -path <p> [-vendor <dsh|claude|codex|reasonix>] [-json]
      对单个入口做只读 Probe（--version/--help），不启动模型任务。
  coagents-cli run -dir <git-dir> -role <role> -prompt <text> [-model <id>] [-driver <id>]
      在指定 Git 目录新建会话并同步执行一轮真实任务；无可用驱动/未授权模型时如实报错并返回非零退出码。
      注：当前复杂多角色编排待 internal/engine 接入后挂载，本入口只走已注册的单一驱动 Run 接口。
  coagents-cli sessions
      列出本进程/持久化可见的工作会话与最近工作区（业务会话状态由 Engine 唯一持有）。
  coagents-cli doctor
      检查 git、角色模板、驱动缓存与受管桥接目录状态。

通用选项:
  -help, -h  显示本帮助并退出（退出码 0）
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, usageText)
		return 0
	}
	switch args[0] {
	case "-help", "--help", "-h", "help":
		fmt.Fprint(stdout, usageText)
		return 0
	case "scan":
		return cmdScan(args[1:], stdout, stderr)
	case "probe":
		return cmdProbe(args[1:], stdout, stderr)
	case "run":
		return cmdRun(args[1:], stdout, stderr)
	case "sessions":
		return cmdSessions(args[1:], stdout, stderr)
	case "doctor":
		return cmdDoctor(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "未知子命令 %q\n\n%s", args[0], usageText)
		return 2
	}
}

func parseFlags(fs *flag.FlagSet, args []string, stdout, stderr io.Writer) (bool, int) {
	fs.SetOutput(stdout)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return false, 0
		}
		return false, 2
	}
	return true, 0
}

func cmdScan(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	path := fs.String("path", "", "手动指定 CLI 可执行路径")
	vendor := fs.String("vendor", "dsh", "CLI 厂商类型: dsh|claude|codex|reasonix")
	skip := fs.Bool("skip", false, "扫描进行中时跳过当前批次")
	asJSON := fs.Bool("json", false, "以 JSON 输出结果")
	if ok, code := parseFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	eng := ui.NewLocalEngine(ui.LocalEngineOptions{GlobalDir: os.Getenv("COAGENTS_GLOBAL_DIR")})
	if *skip {
		// 真实启动一个可跳过批次并请求跳过，同步等待该批完全退出后检查未写入新缓存。
		beforeCache, _ := os.Stat(cacheFilePath(eng))
		scanDone := make(chan error, 1)
		go func() {
			rep, err := eng.ScanOnce(context.Background(), "", "")
			if err != nil {
				scanDone <- err
				return
			}
			if !rep.Skipped {
				scanDone <- fmt.Errorf("scanner returned Skipped=false")
			}
			scanDone <- nil
		}()
		// 在批次注册完成（Scanning=true）后发送 skip-scan 并等待收尾完成。
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if eng.Projection().Discovery.Scanning {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		_ = eng.Submit(ui.Command{Kind: "skip-scan"})
		var skipErr error
		select {
		case skipErr = <-scanDone:
		case <-time.After(10 * time.Second):
			skipErr = errors.New("扫描未在等待期限内退出")
		}
		afterCache, statErr := os.Stat(cacheFilePath(eng))
		wroteCache := (beforeCache == nil) != (statErr != nil)
		if !wroteCache && beforeCache != nil && statErr == nil {
			wroteCache = beforeCache.ModTime() != afterCache.ModTime() || beforeCache.Size() != afterCache.Size()
		}
		if skipErr != nil || wroteCache {
			fmt.Fprintf(stderr, "scan -skip 未证实完全跳过（err=%v, cacheChanged=%v）\n", skipErr, wroteCache)
			return 1
		}
		fmt.Fprintln(stdout, "scan skipped: 已跳过当前扫描批次，等待批次退出完成，未写入 agents.json 缓存")
		return 0
	}

	rep, err := eng.ScanOnce(context.Background(), *path, *vendor)
	if *asJSON {
		_ = json.NewEncoder(stdout).Encode(rep)
	} else {
		if rep.CachedHit {
			fmt.Fprintln(stdout, "scan: 命中缓存（未重扫）")
		}
		for _, inst := range rep.Instances {
			fmt.Fprintf(stdout, "[%s] %s (%s) version=%s path=%s reason=%s\n", inst.Status, inst.Label, inst.ID, inst.Version, inst.Path, inst.StatusReason)
		}
		if len(rep.Instances) == 0 {
			fmt.Fprintln(stdout, "scan: 未发现已安装实例")
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "scan error: %v\n", err)
		return 1
	}
	return 0
}

func cacheFilePath(eng *ui.LocalEngine) string {
	return filepath.Join(eng.GlobalDir(), "agents.json")
}

func cmdProbe(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	path := fs.String("path", "", "CLI 可执行路径（必填）")
	vendor := fs.String("vendor", "dsh", "CLI 厂商类型")
	asJSON := fs.Bool("json", false, "以 JSON 输出")
	if ok, code := parseFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if *path == "" {
		fmt.Fprintln(stderr, "probe: 必须指定 -path <可执行文件路径>")
		return 2
	}
	eng := ui.NewLocalEngine(ui.LocalEngineOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := eng.ProbePath(ctx, *vendor, *path)
	if *asJSON {
		_ = json.NewEncoder(stdout).Encode(res)
	} else {
		fmt.Fprintf(stdout, "found=%v status=%s version=%s path=%s caps=%+v err=%s\n", res.Found, res.Status, res.Version, res.Path, res.Caps, res.Err)
	}
	if err != nil {
		fmt.Fprintf(stderr, "probe error: %v\n", err)
		return 1
	}
	if !res.Found {
		return 1
	}
	return 0
}

func cmdRun(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	dir := fs.String("dir", "", "Git 工作目录（必填）")
	role := fs.String("role", "", "默认角色 ID，如 analyst/coder/reviewer（必填）")
	prompt := fs.String("prompt", "", "任务输入内容（必填）")
	model := fs.String("model", "", "显式模型 ID（留空跟随 CLI 默认）")
	driverID := fs.String("driver", "", "驱动实例 ID（留空自动选 available 实例）")
	if ok, code := parseFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if *dir == "" || *role == "" || *prompt == "" {
		fmt.Fprintln(stderr, "run: 必须指定 -dir、-role 与 -prompt（可用 -help 查看示例）")
		return 2
	}
	eng := ui.NewLocalEngine(ui.LocalEngineOptions{})
	if err := eng.Submit(ui.Command{Kind: "open-workspace", Workspace: *dir, Role: *role, Model: *model, DriverID: *driverID}); err != nil {
		fmt.Fprintf(stderr, "run: 打开工作区失败: %v\n", err)
		return 1
	}
	res, err := eng.RunTurn(ui.Command{
		Kind: "submit-input", SessionID: eng.Projection().ActiveSessionID,
		Workspace: *dir, Role: *role, Model: *model, DriverID: *driverID, Text: *prompt,
	})
	if err != nil {
		fmt.Fprintf(stderr, "run 未启动/失败: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "run=%s status=%s driver=%s model=%s exitCode=%d\n%s\n", res.RunID, res.Status, res.Driver, res.Model, res.ExitCode, res.Final)
	if res.Err != "" {
		fmt.Fprintf(stderr, "run diagnostic: %s\n", res.Err)
	}
	if res.Status != "completed" || res.ExitCode != 0 {
		return 1
	}
	return 0
}

func cmdSessions(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sessions", flag.ContinueOnError)
	if ok, code := parseFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	eng := ui.NewLocalEngine(ui.LocalEngineOptions{})
	p := eng.Projection()
	fmt.Fprintln(stdout, "最近 Git 工作区:")
	for _, w := range p.RecentWorkspaces {
		fmt.Fprintf(stdout, "  %s\n", w)
	}
	if len(p.Sessions) == 0 {
		fmt.Fprintln(stdout, "当前进程未启动会话（CLI 单次调用不持有后台 Engine loop；持久会话由 internal/engine 接入后列出）。")
	}
	for _, s := range p.Sessions {
		fmt.Fprintf(stdout, "  session=%s dir=%s role=%s model=%s frozen=%v\n", s.ID, s.Dir, s.DefaultRole, s.Model, s.Frozen)
	}
	return 0
}

func cmdDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	if ok, code := parseFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if out, err := exec.Command("git", "--version").CombinedOutput(); err != nil {
		fmt.Fprintf(stdout, "git: 不可用 (%v)\n", err)
	} else {
		fmt.Fprintf(stdout, "git: %s", out)
	}
	tpls, err := roles.LoadAll("", "")
	if err != nil {
		fmt.Fprintf(stdout, "roles: 内置模板加载失败 %v\n", err)
	} else {
		fmt.Fprintf(stdout, "roles: 已加载 %d 个内置角色模板（analyst/coder/reviewer）\n", len(tpls))
	}
	eng := ui.NewLocalEngine(ui.LocalEngineOptions{})
	p := eng.Projection()
	fmt.Fprintf(stdout, "discovery cache instances: %d\n", len(p.Discovery.Instances))
	fmt.Fprintln(stdout, "managed bridge root: 默认位于用户配置目录 Coagents/drivers（受管安装需真实模型验通证据）")
	return 0
}
