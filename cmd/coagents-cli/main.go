// Command coagents-cli 是 Coagents 的命令行运维入口。
//
// P5 起 run/sessions 走真实 internal/engine：run 唯一经 workbench.OpenEngineApp（数据根 .engine.lock →
// store → driverboot → AgentRunner/Engine → Backend）新建会话并等待真实终态，sessions 只读
// <DataRoot>/sessions 与 runs 的持久事实；两者都不再使用 ui.LocalEngine，也不读写 LocalEngine 的
// <GlobalDir>/runs 归档。scan/probe/doctor 仍保留原控制面实现（LocalEngine/discovery）。
// 桌面 coagents 的 M3 默认使用真实 Engine（-backend engine），不因本工具而改变；-backend local 仅为显式只读预览/旧 M1。
// P7e 起：若自动派发的工作包尚未全部合并发布（例如已审阅通过停在 PkgPassed 等待人工确认合并），run 返回
// outcome=awaiting-merge（不调用 run.finish、不误报 completed、不打印 Final），stderr 列出未发布包
// ID[status] 并提示通过桌面/后续入口人工确认合并；exit 非零。awaiting 条件：存在未发布包、无
// running/cancelling 步骤、剩余 queued 步骤（若有）全部在等待未发布依赖包（P7d 默认单 coder depends 链里
// 下游 queued 步骤只是依赖排队，不算活跃运行、不取消）；仅当无 queued/running/cancelling 步骤、无 pending
// 问题、全部包 PkgPublished（或无包）时才走既有 finish→completed。默认 -work manual（人工确认合并），
// -work auto 为显式 opt-in：审阅通过后由 Engine 自动合入 mission，全部包发布后由本入口 finish。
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
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"coagents/internal/agent/discovery"
	"coagents/internal/driverboot"
	"coagents/internal/roles"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

const usageText = `Coagents 命令行运维工具

用法:
  coagents-cli scan [-path <manual>] [-vendor <dsh|claude|codex|reasonix>] [-skip] [-json]
      执行真实只读驱动扫描；指定 -path 时只探测手动路径。
      -skip 在扫描进行中立即请求跳过当前批次（不写缓存、不留后台继续写入）。
  coagents-cli probe -path <p> [-vendor <dsh|claude|codex|reasonix>] [-json]
      对单个入口做只读 Probe（--version/--help），不启动模型任务。
  coagents-cli run -dir <git-dir> -role <role> -prompt <text> [-model <id>] [-driver <id>] [-work manual|auto]
                   [-data-dir <dir>] [-scan=true|false] [-timeout <duration>]
      经真实 internal/engine（workbench.OpenEngineApp）在指定 Git 目录新建会话并同步执行一轮任务。
      -role 必须是启用的只读默认角色；写角色/工作包/写计划尚未接线，控制面会如实拒绝（exit 1，不创建会话）。
      -data-dir 为空时使用与桌面 coagents -backend engine 相同的默认 Engine 数据根
        （<用户配置目录>/Coagents/engine；Linux 为 coagents/engine）。
      同根 <DataRoot>/.engine.lock 互斥：桌面 Engine 或其它 CLI run 占用同根时如实失败并给数据根/占用诊断，
        可关闭占用或改用 -data-dir 指定独立数据根；不同数据根可并行；run 不读写 <GlobalDir>/runs 的 LocalEngine 归档。
      -scan 默认 true（无完整发现缓存时自动扫描本机驱动）；false 只读缓存。
      COAGENTS_GLOBAL_DIR 为空时沿用默认全局目录；COAGENTS_DSH_PERMISSION_MODES 同桌面语义（非法值 exit 1）。
      -work 合并模式默认 manual：审阅通过后登记待验收/合并卡，等人工确认合并；auto 为显式 opt-in：
        审阅通过后 Engine 自动合入 mission；全部包 published 后才按既有路径 run.finish→completed。
        auto 不绕过审阅门禁/写域/冲突检查：审阅未过、冲突或 needs-human 仍非成功退出；其它值 exit 2。
      -timeout 默认 30m，0 表示无限；超时/中断会 best-effort 请求取消真实在飞步骤、不调用 run.finish，exit 非零。
      输出：run=<runID> session=<sessionID> outcome=<completed|needs-human|pending-questions|awaiting-merge|cancelled|timeout>
        state=<run.State> steps=<n>，completed 时随后打印最后一个完成步骤的真实 Final；needs-human 只打印真实
        Reason 到 stderr，pending-questions 不伪造 Final 且不结束 run（需在桌面/后续入口回答）。
        awaiting-merge 表示已派发工作包尚未全部合并发布（如已审阅通过待人工确认合并/待验收/审阅中/失败等非
        published 状态）：不调用 run.finish、不打印 Final、不伪造 completed/needs-human；stderr 列出未发布
        工作包 ID[status]（N 个），请通过桌面/后续入口人工确认合并（待验收/合并卡）后再继续，run 保持未完成。
        判定条件：存在未发布包、无 running/cancelling 步骤、剩余 queued 步骤（若有）仅在等待未发布依赖包（依赖
        排队不算活跃运行，不取消下游 queued）；若仍有可运行 queued（无依赖/依赖已 published/依赖包不存在）则
        继续等待 Engine 推进，不判 awaiting。
      退出码：completed=0；needs-human/pending-questions/awaiting-merge/错误/超时/信号=1；参数错误=2；-h=0。
  coagents-cli sessions [-data-dir <dir>] [-json]
      只读列出该 Engine 数据根下持久化的会话与 run（sessions/*.json 与 runs/*/engine-state.json）。
      不启动 Engine/Runner、不调用模型、不取 .engine.lock、不修改/迁移任何文件，可与运行中的桌面/CLI Engine 并发读取。
      -data-dir 为空时同 run 默认共享 Engine 数据根。无持久会话时明确提示该 data-root 没有持久化 Engine 会话；
      损坏/不可读 JSON 如实报错（exit 1）；无对应会话记录的 run 列在 orphan-runs（session-missing），不丢弃。
  coagents-cli doctor
      检查 git、角色模板、驱动缓存与受管桥接目录状态。

通用选项:
  -help, -h  显示本帮助并退出（退出码 0）

说明:
  桌面 coagents 的 M3 默认使用真实 Engine（-backend engine）；-backend local 仅为显式只读预览/旧 M1，不能配置角色成员。
  scan/probe/doctor 保持原控制面实现与语义不变（仅 run/sessions 走真实 Engine）。
`

// runEngineTurnFn/readEngineSessionsFn 是 CLI 测试接缝：生产默认分别指向 workbench.RunEngineTurn 与
// workbench.ReadEngineSessions；测试可替换以验证参数/上下文/输出/退出码映射（不启动真实 Engine）。
var (
	runEngineTurnFn      = workbench.RunEngineTurn
	readEngineSessionsFn = workbench.ReadEngineSessions
)

func main() {
	// 信号（Ctrl+C/SIGTERM）取消传给 RunEngineTurn 的上下文；RunEngineTurn 会请求取消真实在飞步骤并释放锁。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runWithContext(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run 保持既有测试入口：无信号的可测试上下文（timeout 仍由 cmdRun 的 -timeout 实施）。
func run(args []string, stdout, stderr io.Writer) int {
	return runWithContext(context.Background(), args, stdout, stderr)
}

// runWithContext 是带父上下文的入口：main 传 signal.NotifyContext 的 ctx；run 传 Background。
func runWithContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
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
		return cmdRun(ctx, args[1:], stdout, stderr)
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
	ctx, cancel := context.WithTimeout(context.Background(), discovery.VendorProbeTimeout(*vendor))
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

func cmdRun(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	dir := fs.String("dir", "", "Git 工作目录（必填）")
	role := fs.String("role", "", "只读默认角色 ID，如 analyst（必填；写角色未接线，会被拒绝）")
	prompt := fs.String("prompt", "", "任务输入内容（必填）")
	model := fs.String("model", "", "显式模型 ID（留空跟随模板/实例默认）")
	driverID := fs.String("driver", "", "驱动实例 ID（留空自动选 available 实例）")
	work := fs.String("work", "manual", "工作包合并模式：manual（默认，审阅通过后等待人工确认合并）| auto（审阅通过后自动合入 mission）")
	mainMode := fs.String("main", "manual", "主分支合并模式：manual（默认，终验后绝不自动合回工作区主分支）| auto（需 plan finalVerdict:true 且权威终验逐 AC pass 后自动把 mission 合回工作区当前分支）")
	dataDir := fs.String("data-dir", "", "engine 数据根（空=与桌面 -backend engine 相同的默认数据根）")
	scan := fs.Bool("scan", true, "无完整发现缓存时自动扫描本机 agent 驱动")
	timeout := fs.Duration("timeout", 30*time.Minute, "本轮超时（0 表示无限）")
	if ok, code := parseFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	// 必填只判「trim 后为空」：空白 -dir/-role/-prompt 属参数错误（exit 2，不启动引擎）；
	// 传给 Backend/EngineRunRequest 的原文仍保持用户输入（不在 CLI 层裁剪/改写）。
	if strings.TrimSpace(*dir) == "" || strings.TrimSpace(*role) == "" || strings.TrimSpace(*prompt) == "" {
		fmt.Fprintln(stderr, "run: 必须指定 -dir、-role 与 -prompt（可用 -help 查看示例）")
		return 2
	}
	if *timeout < 0 {
		fmt.Fprintf(stderr, "run: -timeout 不能为负数（收到 %s；0 表示无限）\n", timeout.String())
		return 2
	}
	if *work != "manual" && *work != "auto" {
		fmt.Fprintf(stderr, "run: 非法 -work %q（只允许 manual 或 auto；默认 manual）\n", *work)
		return 2
	}
	if *mainMode != "manual" && *mainMode != "auto" {
		fmt.Fprintf(stderr, "run: 非法 -main %q（只允许 manual 或 auto；默认 manual）\n", *mainMode)
		return 2
	}
	modes, perr := driverboot.ParsePermissionModes(os.Getenv("COAGENTS_DSH_PERMISSION_MODES"))
	if perr != nil {
		fmt.Fprintf(stderr, "run: 无效的 COAGENTS_DSH_PERMISSION_MODES: %v\n", perr)
		return 1
	}
	dataRoot := strings.TrimSpace(*dataDir)
	if dataRoot == "" {
		var derr error
		dataRoot, derr = workbench.DefaultEngineDataRoot()
		if derr != nil {
			fmt.Fprintf(stderr, "run: 解析默认 engine 数据根失败: %v\n", derr)
			return 1
		}
	}
	// COAGENTS_GLOBAL_DIR 为空时传空，由 OpenEngineApp 按 discovery.GlobalDir() 解析默认值。
	globalDir := strings.TrimSpace(os.Getenv("COAGENTS_GLOBAL_DIR"))

	runCtx := ctx
	if *timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	res, err := runEngineTurnFn(runCtx, workbench.EngineRunRequest{
		Dir: *dir, Role: *role, Prompt: *prompt, Model: *model, DriverID: *driverID, WorkMerge: *work, MainMerge: *mainMode,
		App: workbench.EngineAppOptions{
			DataRoot: dataRoot, GlobalDir: globalDir, PermissionModes: modes, AutoScan: *scan,
		},
	})

	if res != nil && res.RunID != "" && res.SessionID != "" {
		fmt.Fprintf(stdout, "run=%s session=%s outcome=%s state=%s steps=%d\n",
			res.RunID, res.SessionID, res.Outcome, res.State, res.Steps)
		if res.MainMergeStatus != "" {
			line := "main-merge=" + res.MainMergeStatus
			if res.MainMergeSHA != "" {
				line += " sha=" + res.MainMergeSHA
			}
			if res.MainMergeReason != "" {
				line += " reason=" + res.MainMergeReason
			}
			fmt.Fprintln(stdout, line)
		}
		for _, w := range res.Warnings {
			fmt.Fprintf(stderr, "run warning: %s\n", w)
		}
		switch res.Outcome {
		case workbench.EngineRunCompleted:
			// 只在真实 completed 时打印完成步骤的真实 Final（最后一个非空）；不合成。
			if res.Final != "" {
				fmt.Fprintln(stdout, res.Final)
			}
		case workbench.EngineRunNeedsHuman:
			if res.Reason != "" {
				fmt.Fprintf(stderr, "run needs-human: %s\n", res.Reason)
			} else {
				fmt.Fprintln(stderr, "run needs-human: Engine 把本次 run 归约为 needs-human（未提供 Reason）")
			}
			if res.PendingQuestions > 0 {
				fmt.Fprintf(stderr, "run: 仍有 %d 个待答问题等待回答；needs-human 需先处理后再继续\n", res.PendingQuestions)
			}
		case workbench.EngineRunPendingQuestions:
			fmt.Fprintf(stderr, "run pending-questions: %d 个待答问题等待回答；未调用 run.finish，请通过桌面/后续入口回答后继续\n", res.PendingQuestions)
			if res.Reason != "" {
				fmt.Fprintf(stderr, "run reason: %s\n", res.Reason)
			}
		case workbench.EngineRunAwaitingMerge:
			// 不打印 Final、不报 completed/needs-human：工作包尚未全部合并发布，run 仍未完成。
			if *work == "auto" {
				// auto 不提供人工 merge 卡：未发布可能是未过审/阻断/冲突等真实原因，不能误导用户去找待验收卡。
				fmt.Fprintf(stderr, "run awaiting-merge: %d 个工作包尚未自动合并发布：%s；-work auto 不会绕过审阅门禁/写域/冲突检查，当前未满足自动发布条件；未调用 run.finish，run 保持未完成。请查看未发布包状态，处理后重试或通过桌面/后续入口继续。\n",
					len(res.AwaitingPackages), formatAwaitingPackages(res.AwaitingPackages))
			} else {
				fmt.Fprintf(stderr, "run awaiting-merge: %d 个工作包尚未合并发布：%s；未调用 run.finish，run 保持未完成。请通过桌面/后续入口人工确认合并（待验收/合并卡）后再继续。\n",
					len(res.AwaitingPackages), formatAwaitingPackages(res.AwaitingPackages))
			}
		case workbench.EngineRunCancelled, workbench.EngineRunTimeout:
			if res.Reason != "" {
				fmt.Fprintf(stderr, "run reason: %s\n", res.Reason)
			}
		}
	}
	if err != nil {
		writeRunError(stderr, err)
		return 1
	}
	if res == nil || res.RunID == "" || res.SessionID == "" {
		fmt.Fprintln(stderr, "run: 没有返回真实的 run/session 结果，不能判定成功")
		return 1
	}
	if res.Outcome != workbench.EngineRunCompleted {
		return 1
	}
	return 0
}

// formatAwaitingPackages 把 RunEngineTurn 返回的真实未发布包列表渲染为 "ID[status]、..."；
// 空列表时诚实说明 Engine 未返回包明细（不编造包名/状态）。
func formatAwaitingPackages(pkgs []workbench.EngineRunPackage) string {
	if len(pkgs) == 0 {
		return "（Engine 未返回未发布包明细）"
	}
	parts := make([]string, 0, len(pkgs))
	for _, p := range pkgs {
		parts = append(parts, fmt.Sprintf("%s[%s]", p.ID, p.Status))
	}
	return strings.Join(parts, "、")
}

// writeRunError 打印 run 错误：workbench.RunEngineTurn 的错误已带 "run: " 前缀，避免重复前缀；
// 其它（含测试钩子）错误补 "run: "。完整错误文本保留（含真实原因/数据根/占用者）。
func writeRunError(stderr io.Writer, err error) {
	msg := err.Error()
	if strings.HasPrefix(msg, "run: ") {
		fmt.Fprintln(stderr, msg)
		return
	}
	fmt.Fprintf(stderr, "run: %s\n", msg)
}

func cmdSessions(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sessions", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "engine 数据根（空=与 run/桌面 -backend engine 相同的默认数据根）")
	asJSON := fs.Bool("json", false, "以 JSON 输出只读列表")
	if ok, code := parseFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	dataRoot := strings.TrimSpace(*dataDir)
	if dataRoot == "" {
		var derr error
		dataRoot, derr = workbench.DefaultEngineDataRoot()
		if derr != nil {
			fmt.Fprintf(stderr, "sessions: 解析默认 engine 数据根失败: %v\n", derr)
			return 1
		}
	}
	// 只读持久化列表：ReadEngineSessions 不打开 Engine、不取锁、不启动 Runner、不改任何文件。
	listing, err := readEngineSessionsFn(dataRoot)
	if err != nil {
		fmt.Fprintf(stderr, "sessions: %v\n", err)
		return 1
	}
	if *asJSON {
		if encErr := json.NewEncoder(stdout).Encode(listing); encErr != nil {
			fmt.Fprintf(stderr, "sessions: 写出 JSON 失败: %v\n", encErr)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "data-root: %s\n", dataRoot)
	if len(listing.Sessions) == 0 {
		fmt.Fprintln(stdout, "该 data-root 下没有持久化 Engine 会话（仅列真实 <DataRoot>/sessions 持久数据，不输出本地进程假会话）。")
	}
	for _, s := range listing.Sessions {
		fmt.Fprintf(stdout, "session=%s dir=%s role=%s frozen=%t closed=%t\n", s.ID, s.Dir, s.DefaultRole, s.Frozen, s.Closed)
		for _, r := range s.Runs {
			printEngineRunListing(stdout, "  ", r, "")
		}
		for _, rid := range s.MissingRunIDs {
			fmt.Fprintf(stdout, "  missing-run=%s (sessions 引用了该 run，但未找到 runs/%s/engine-state.json；不猜测其状态)\n", rid, rid)
		}
	}
	if len(listing.OrphanRuns) > 0 {
		fmt.Fprintln(stdout, "orphan-runs (session-missing；无对应 sessions/<id>.json 记录):")
		for _, r := range listing.OrphanRuns {
			printEngineRunListing(stdout, "  ", r, r.SessionID)
		}
	}
	return 0
}

// printEngineRunListing 打印真实 run 字段；sessionID 仅在 orphan（session-missing）区附加，标明真实 SessionID。
func printEngineRunListing(w io.Writer, indent string, r workbench.EngineRunListing, sessionID string) {
	sessionPart := ""
	if sessionID != "" {
		sessionPart = " session=" + sessionID
	}
	fmt.Fprintf(w, "%srun=%s%s state=%s finished=%t needs-human=%t reason=%q steps=%d created=%s\n",
		indent, r.ID, sessionPart, r.State, r.Finished, r.NeedsHuman, r.Reason, r.StepCount,
		r.CreatedAt.Format(time.RFC3339))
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
