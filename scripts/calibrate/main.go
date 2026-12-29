// Command calibrate 提供本地入口校准计划探查（-mode plan）与显式受控证据采集（-mode capture）。
//
// 安全边界：
//   - plan 只运行 PATH 上入口的 --version/--help（限时、只读），绝不调用模型、绝不读取凭证文件、绝不安装包。
//   - capture 必须显式指定 -driver、绝对 -entry 与全新/空的 -evidence 目录；拒绝覆盖非空目录。
//   - capture 未加 -authorize-model 时只做协议 initialize/help/version 等无模型探查，写 CertificationStage=protocol-only、
//     ModelEntitlement=false，绝不把静态帮助写成 supported/available。
//   - 仅 dsh 与 acp-claude（restricted）在显式 -authorize-model 且全部真实模型/续跑/沙箱/反例探测
//     都取得确定证据时，才写 CertificationStage=real-entry-verified；任一失败保持 protocol-only。
//     其它 ACP 驱动仍只做 initialize/单次 canary。
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"coagents/internal/agent/calibration"
	"coagents/internal/driverboot"
)

const (
	versionTimeout = 8 * time.Second
	probeTimeout   = 5 * time.Second
	// Reasonix 等 ACP 桥在 session/new 时会加载技能/会话状态，实测可达 8–14s；
	// 与 initialize 的 5s 分开给 30s，避免把慢启动误判为 canary 失败。
	acpSessionNewTimeout = 30 * time.Second
	modelTimeout         = 90 * time.Second
	maxOutputBytes       = 4 << 20
)

type familySpec struct {
	id           string // 厂商名
	tool         string // Manifest.Tool
	driverID     string // 建议的具名驱动 id
	cliNames     []string
	bridgeNames  []string // PATH 上的 ACP bridge 可执行候选
	knownDeps    []string
	sourceURLs   []string
	requiredCaps []string
}

var families = []familySpec{
	{
		id:       "DeepSeek Harness",
		tool:     "deepseek-harness",
		driverID: "dsh",
		cliNames: []string{"dsh", "deepseek"},
		knownDeps: []string{
			"Node 运行时（随 DSH 发行包或系统 Node 提供）",
			"dsh launcher（--profile headless）或上游 deepseek exec 命令面（两者不互猜参数）",
		},
		sourceURLs: []string{"https://harness-ds.com/zh-cn/blog/dsh-headless-json-session"},
		requiredCaps: []string{
			"jsonStream: --json JSONL 的 session/text/final/error 原始帧与退出码",
			"resume: --session-id 同 cwd 续跑、未知 id 拒绝、跨 cwd 拒绝（需真实会话证据）",
			"outputSchema: --output-schema 缺失时的 prompt-json-repair 降级证据",
			"sandbox/approval: --permission-mode 与 --approval-policy 实际映射；未证明权限约束则 sandbox=stop",
			"cancel/stop: 中止请求与进程/工具停止事实分离记录",
		},
	},
	{
		id:          "Claude Code",
		tool:        "claude",
		driverID:    "acp-claude",
		cliNames:    []string{"claude"},
		bridgeNames: []string{"claude-agent-acp", "claude-code-acp"},
		knownDeps: []string{
			"Claude Code CLI（厂商自行安装）",
			"官方维护、基于 Claude Agent SDK 的 ACP 入口（@zed-industries/claude-agent-acp 等，仅作线索，不自动下载）",
			"Node 运行时；ACP 入口版本与 Claude CLI/SDK 版本组合须一起核验",
		},
		sourceURLs: []string{"https://github.com/agentclientprotocol/claude-agent-acp"},
		requiredCaps: []string{
			"ACP initialize 协商 protocolVersion 与 agentCapabilities（loadSession / promptCapabilities / mcpCapabilities）",
			"session/new 与续跑/加载（session/load 或实测 resume 途径）、session/prompt、session/update、session/cancel",
			"model/mode 列表与设置途径（只用实际协商字段，不解析 slash 自然语言）",
			"宿主请求：fs/read_text_file、fs/write_text_file、terminal/create、output、wait_for_exit、kill、release",
			"session/request_permission 与拒绝路径；工具权限不能用提示词替代",
		},
	},
	{
		id:          "Codex",
		tool:        "codex",
		driverID:    "acp-codex",
		cliNames:    []string{"codex"},
		bridgeNames: []string{"codex-acp"},
		knownDeps: []string{
			"Codex CLI（厂商自行安装）",
			"codex-acp 适配器（zed-industries/codex-acp，仅作版本校准线索，不自动下载）",
			"Node 运行时（若 ACP 适配器为 Node 包）",
		},
		sourceURLs: []string{"https://github.com/zed-industries/codex-acp"},
		requiredCaps: []string{
			"ACP initialize 协商与 Codex CLI / codex-acp 精确版本组合",
			"session/new、续跑/loadSession、session/prompt、session/update、session/cancel",
			"model/mode 选项协商与 sandbox/approval 映射证据",
			"宿主 fs/terminal 请求与 session/request_permission 真实成功/失败帧",
		},
	},
	{
		id:          "Reasonix",
		tool:        "reasonix",
		driverID:    "acp-reasonix",
		cliNames:    []string{"reasonix"},
		bridgeNames: []string{"reasonix-acp"},
		knownDeps: []string{
			"Reasonix CLI（厂商自行安装）",
			"自带 ACP 入口/子命令（具体命令以实测 --help 为准，不凭旧版或其它产品猜测）",
			"对应运行时依赖（以 --version/--help 实测为准）",
		},
		sourceURLs: []string{"https://github.com/esengine/DeepSeek-Reasonix/blob/main-v2/docs/ACP.md"},
		requiredCaps: []string{
			"Reasonix 自带 ACP 入口命令行与 --version 实际输出",
			"ACP initialize 协商、session/new、续跑、prompt/update/cancel",
			"权限/沙箱、宿主 fs/terminal、request_permission 与模型/模式选项证据",
		},
	},
}

func main() {
	mode := flag.String("mode", "plan", "运行模式：plan（只读探查 PATH）或 capture（受控采集到独立目录）")
	driver := flag.String("driver", "", "capture 的具名驱动 id（如 dsh / acp-claude / acp-codex / acp-reasonix）")
	entry := flag.String("entry", "", "capture 的绝对可执行入口路径")
	evidence := flag.String("evidence", "", "capture 的证据输出目录（必须不存在或为空目录）")
	authorizeModel := flag.Bool("authorize-model", false, "显式授权向真实入口发送一次非破坏模型测试提示（不授权时不发送任何模型提示）")
	dshPatch := flag.String("dsh-patch", "", "仅 dsh：绑定到入口固定参数的 headless provider 配置 overlay YAML 绝对路径（不含凭据值；复制入证据并写入 EntryArgv）")
	flag.Parse()

	var err error
	switch *mode {
	case "plan":
		err = runPlan(os.Stdout)
	case "capture":
		err = runCapture(captureOptions{
			driver:         *driver,
			entry:          *entry,
			evidence:       *evidence,
			authorizeModel: *authorizeModel,
			dshPatch:       *dshPatch,
		}, os.Stdout)
	default:
		err = fmt.Errorf("未知 -mode %q（只支持 plan 或 capture）", *mode)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "calibrate: %v\n", err)
		os.Exit(1)
	}
}

// ---------- plan 模式 ----------

type commandObservation struct {
	Argv     []string `json:"argv"`
	ExitCode int      `json:"exitCode"`
	TimedOut bool     `json:"timedOut"`
	Stdout   string   `json:"stdout"`
	Stderr   string   `json:"stderr"` // 已截断并脱敏，仅含帮助/版本输出
	Err      string   `json:"err,omitempty"`
}

func runPlan(out io.Writer) error {
	home, _ := os.UserHomeDir()
	fmt.Fprintln(out, "Coagents 本地入口校准计划（-mode plan：只读探查，不调用模型、不读凭证文件、不安装任何包）")
	fmt.Fprintf(out, "OS/Arch: %s/%s\n", runtime.GOOS, runtime.GOARCH)
	fmt.Fprintln(out, "判定口径：下方「实测事实」仅来自本次 --version/--help 的只读输出；其余一律列为 BLOCKED 缺口，绝不据此标 available 或 real-entry-verified。")

	for _, fam := range families {
		fmt.Fprintf(out, "\n================ %s（tool=%s，driver 候选=%s） ================\n", fam.id, fam.tool, fam.driverID)

		fmt.Fprintln(out, "[PATH 入口发现与实测只读事实]")
		foundCLI := map[string]string{}
		for _, name := range fam.cliNames {
			p, err := exec.LookPath(name)
			if err != nil {
				fmt.Fprintf(out, "  - %s: 未在 PATH 找到 (BLOCKED: 入口缺失)\n", name)
				continue
			}
			foundCLI[name] = p
			obsVer := runReadonlyCommand(home, p, "--version")
			fmt.Fprintf(out, "  - %s: 路径=%s\n", name, p)
			fmt.Fprintf(out, "      %s --version => exit=%d timedOut=%v 输出=%q\n", name, obsVer.ExitCode, obsVer.TimedOut, firstLine(obsVer.Stdout))
			obsHelp := runReadonlyCommand(home, p, "--help")
			fmt.Fprintf(out, "      %s --help => exit=%d timedOut=%v 首行=%q\n", name, obsHelp.ExitCode, obsHelp.TimedOut, firstLine(obsHelp.Stdout))
			if fam.tool == "deepseek-harness" {
				printDSHFlags(out, home, p)
			}
		}

		if len(fam.bridgeNames) > 0 {
			fmt.Fprintln(out, "[ACP Bridge 候选（PATH）]")
			bridgeFound := false
			for _, b := range fam.bridgeNames {
				if p, err := exec.LookPath(b); err == nil {
					bridgeFound = true
					obsVer := runReadonlyCommand(home, p, "--version")
					obsHelp := runReadonlyCommand(home, p, "--help")
					fmt.Fprintf(out, "  - 实测发现 %s: 路径=%s, --version=%q (exit=%d), --help 首行=%q\n", b, p, firstLine(obsVer.Stdout), obsVer.ExitCode, firstLine(obsHelp.Stdout))
				} else {
					fmt.Fprintf(out, "  - 候选 %s: 未在 PATH 找到\n", b)
				}
			}
			if !bridgeFound {
				fmt.Fprintln(out, "  - 结论: PATH 上没有已安装的独立 ACP bridge 可执行文件；npx 临时包名只是外部线索，本工具绝不执行 npx/npm 安装。")
			}
		}

		fmt.Fprintln(out, "[已知依赖（来自设计 §5.1/§7 声明，非本机安装事实）]")
		for _, d := range fam.knownDeps {
			fmt.Fprintf(out, "  - %s\n", d)
		}
		fmt.Fprintln(out, "[所需捕获（必须真实入口采集，静态 help 不算）]")
		for _, r := range fam.requiredCaps {
			fmt.Fprintf(out, "  - %s\n", r)
		}
		fmt.Fprintln(out, "[剩余缺口 / BLOCKED]")
		gaps := computeFamilyGaps(fam, foundCLI)
		for _, g := range gaps {
			fmt.Fprintf(out, "  - BLOCKED: %s\n", g)
		}
		fmt.Fprintln(out, "  - 来源校准线索（非现场证据）: "+strings.Join(fam.sourceURLs, ", "))
	}

	fmt.Fprintln(out, "\n总结：当前 -mode plan 结果只对应 local-format / 只读探查事实；所有四家的 ModelEntitlement 与 real-entry-verified 均未取得（BLOCKED）。")
	return nil
}

func printDSHFlags(out io.Writer, home, entry string) {
	obs := runReadonlyCommand(home, entry, "headless", "--help")
	text := obs.Stdout + "\n" + obs.Stderr
	fmt.Fprintf(out, "      %s headless --help => exit=%d timedOut=%v Usage=%q\n", entry, obs.ExitCode, obs.TimedOut, firstLine(text))
	flags := []string{"--json", "--session-id", "--permission-mode", "--approval-policy", "--add-dir", "--model", "--output-schema", "--sandbox", "resume <id>"}
	var present, absent []string
	for _, f := range flags {
		if strings.Contains(text, f) {
			present = append(present, f)
		} else {
			absent = append(absent, f)
		}
	}
	fmt.Fprintf(out, "      帮助文本实测出现选项: %s\n", strings.Join(present, ", "))
	fmt.Fprintf(out, "      帮助文本未出现（不可据此猜测支持）: %s\n", strings.Join(absent, ", "))
	// 额外探查上游 deepseek exec --help 或 dsh --profile headless --help（只读 help）。
	obsProfile := runReadonlyCommand(home, entry, "--profile", "headless", "--help")
	fmt.Fprintf(out, "      %s --profile headless --help => exit=%d timedOut=%v 首行=%q\n", entry, obsProfile.ExitCode, obsProfile.TimedOut, firstLine(obsProfile.Stdout+"\n"+obsProfile.Stderr))
}

func computeFamilyGaps(fam familySpec, foundCLI map[string]string) []string {
	var gaps []string
	if len(foundCLI) == 0 {
		gaps = append(gaps, fmt.Sprintf("%s 厂商 CLI 未在 PATH 找到，无法核验 CLI 版本与帮助", fam.id))
	}
	if fam.driverID != "dsh" {
		anyBridge := false
		for _, b := range fam.bridgeNames {
			if _, err := exec.LookPath(b); err == nil {
				anyBridge = true
			}
		}
		if !anyBridge {
			gaps = append(gaps, fmt.Sprintf("缺已安装可核验的 ACP bridge 入口（候选 %s 均不在 PATH）；不能凭 npx 包名假定可运行", strings.Join(fam.bridgeNames, ", ")))
		}
	}
	gaps = append(gaps,
		"未获用户对真实模型提示的显式授权：ModelEntitlement=false（BLOCKED，不读取凭证文件自行取权）",
		"未取得本次真实模型进度回执与取消证据，CertificationStage 不能标 real-entry-verified",
		"未写入 contracts/fixtures 正式证据集，也未登记验收台账 real-entry case（禁止用 plan 结果替代）",
	)
	return gaps
}

func runReadonlyCommand(home string, entry string, args ...string) commandObservation {
	ctx, cancel := context.WithTimeout(context.Background(), versionTimeout)
	defer cancel()

	argv := append([]string{entry}, args...)
	cmd := exec.CommandContext(ctx, entry, args...)
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr limitedBuffer
	stdout.limit, stderr.limit = maxOutputBytes, 64*1024
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Stdin = nil
	prepareCmd(cmd)
	cmd.Cancel = func() error {
		killProcessTree(cmd)
		return nil
	}

	err := cmd.Run()
	obs := commandObservation{
		Argv:     argv,
		ExitCode: -1,
		TimedOut: errors.Is(ctx.Err(), context.DeadlineExceeded),
		Stdout:   string(calibration.RedactFrame(stdout.Bytes(), home)),
		Stderr:   string(calibration.RedactFrame(stderr.Bytes(), home)),
	}
	if cmd.ProcessState != nil {
		obs.ExitCode = cmd.ProcessState.ExitCode()
	}
	if err != nil {
		obs.Err = err.Error()
	}
	return obs
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		return len(p), nil
	}
	if len(p) > remaining {
		p = p[:remaining]
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte { return b.buf.Bytes() }

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	var nonEmpty []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l != "" {
			nonEmpty = append(nonEmpty, l)
		}
		if len(nonEmpty) >= 2 {
			break
		}
	}
	out := strings.Join(nonEmpty, " | ")
	if len(out) > 240 {
		cut := 240
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out = out[:cut] + "..."
	}
	return out
}

// ---------- capture 模式 ----------

type captureOptions struct {
	driver         string
	entry          string
	evidence       string
	authorizeModel bool
	dshPatch       string
}

type frameRecord struct {
	Name      string `json:"name"`
	Direction string `json:"direction"` // command | stdout | stderr | stdin
	Content   []byte `json:"content"`
}

func runCapture(opts captureOptions, out io.Writer) error {
	if strings.TrimSpace(opts.driver) == "" {
		return fmt.Errorf("capture 模式必须显式传入 -driver <d>")
	}
	if strings.TrimSpace(opts.entry) == "" || !filepath.IsAbs(opts.entry) {
		return fmt.Errorf("capture 模式必须传入绝对路径 -entry（当前为 %q）", opts.entry)
	}
	info, err := os.Stat(opts.entry)
	if err != nil || info.IsDir() {
		return fmt.Errorf("入口不可执行或不存在: %s (%v)", opts.entry, err)
	}
	if strings.TrimSpace(opts.evidence) == "" {
		return fmt.Errorf("capture 模式必须传入独立 -evidence <unique-dir>")
	}
	evAbs, err := filepath.Abs(opts.evidence)
	if err != nil {
		return fmt.Errorf("解析 -evidence 路径失败: %w", err)
	}
	// 旧证据目录不回改：只要目录存在且非空即拒绝覆盖。
	if entries, statErr := os.ReadDir(evAbs); statErr == nil {
		if len(entries) > 0 {
			return fmt.Errorf("证据目录 %s 非空，拒绝覆盖；新版本/新运行请另建独立证据目录", evAbs)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("检查证据目录失败: %w", statErr)
	}
	dshPatchArg := ""
	var dshPatchBytes []byte
	if strings.TrimSpace(opts.dshPatch) != "" {
		if opts.driver != "dsh" {
			return fmt.Errorf("-dsh-patch 只适用于 -driver dsh，当前 driver=%q", opts.driver)
		}
		patchAbs, absErr := filepath.Abs(opts.dshPatch)
		if absErr != nil {
			return fmt.Errorf("解析 -dsh-patch 路径失败: %w", absErr)
		}
		patchInfo, statErr := os.Stat(patchAbs)
		if statErr != nil || patchInfo.IsDir() {
			return fmt.Errorf("-dsh-patch 必须是可读的普通文件: %s (%v)", patchAbs, statErr)
		}
		dshPatchBytes, err = os.ReadFile(patchAbs)
		if err != nil {
			return fmt.Errorf("读取 -dsh-patch 失败: %w", err)
		}
		if len(dshPatchBytes) == 0 {
			return fmt.Errorf("-dsh-patch 文件为空: %s", patchAbs)
		}
		if err := validateDSHPatchNoInlineSecrets(dshPatchBytes); err != nil {
			return fmt.Errorf("-dsh-patch 安全检查失败: %w", err)
		}
		dshPatchArg = patchAbs
	}

	home, _ := os.UserHomeDir()
	fam := matchFamily(opts.driver)
	stage := calibration.StageProtocolOnly
	modelEntitlement := false
	acpArgs := acpEntryArgs(opts.driver, opts.entry)

	// 1. 只读版本与帮助。
	verObs := runReadonlyCommand(home, opts.entry, "--version")
	helpArgs := []string{"--help"}
	if opts.driver == "dsh" {
		helpArgs = []string{"headless", "--help"}
	}
	helpObs := runReadonlyCommand(home, opts.entry, helpArgs...)

	version := extractConcreteVersion(verObs.Stdout)
	if version == "" {
		// 兜底再从帮助首行找版本号；仍找不到则拒绝生成证书（绝不写 unknown/latest）。
		version = extractConcreteVersion(helpObs.Stdout)
	}
	if version == "" {
		return fmt.Errorf("无法从 --version/--help 提取具体版本（exit=%d），拒绝写 unknown 版本清单；原始输出已保留在内存未落盘", verObs.ExitCode)
	}

	var frames []frameRecord
	fixtures := []string{}
	usedNames := map[string]int{}
	// 所有写入 evidence 目录的协议帧/文本一律经过 addFrame 脱敏，杜绝旁路落盘。
	addFrame := func(name, dir string, content []byte) []byte {
		redacted := calibration.RedactFrame(content, home)
		if usedNames[name] > 0 {
			ext := filepath.Ext(name)
			base := strings.TrimSuffix(name, ext)
			for n := usedNames[name] + 1; ; n++ {
				cand := fmt.Sprintf("%s-%d%s", base, n, ext)
				if usedNames[cand] == 0 {
					name = cand
					break
				}
			}
		}
		usedNames[name]++
		frames = append(frames, frameRecord{Name: name, Direction: dir, Content: redacted})
		fixtures = append(fixtures, name)
		return redacted
	}
	addFrame("version-stdout.txt", "stdout", []byte(verObs.Stdout))
	addFrame("help-stdout.txt", "stdout", []byte(helpObs.Stdout))
	if helpObs.Stderr != "" {
		addFrame("help-stderr.txt", "stderr", []byte(helpObs.Stderr))
	}
	if dshPatchArg != "" {
		// 上面已拒绝疑似内联凭据键；provider 配置只应含 apiKeyEnv 等环境变量名与路由/模型字段。
		// 仍按统一脱敏管线复制进证据；不要依赖 RedactFrame 覆盖 YAML camelCase 凭据键。
		addFrame("dsh-provider-patch.yml", "config", dshPatchBytes)
	}
	topHelpText := ""
	if opts.driver == "dsh" {
		// dsh launcher 顶层 --help 单独留档，避免把 launcher 与 headless profile 混淆。
		topHelp := runReadonlyCommand(home, opts.entry, "--help")
		addFrame("launcher-help-stdout.txt", "stdout", []byte(topHelp.Stdout))
		topHelpText = topHelp.Stdout + "\n" + topHelp.Stderr
	}

	caps := map[string]calibration.Capability{}
	fallbacks := map[string]string{}
	bridgeField := ""
	vendorCLIVersion := ""
	var dshNotes []string
	var acpNotes []string

	// 2. ACP 驱动做只读 initialize 握手（不声明 fs/terminal 宿主能力，绝不发 prompt，除非显式 -authorize-model）。
	isACP := strings.HasPrefix(opts.driver, "acp-")
	if isACP {
		// acp-claude 的 -authorize-model 由下方完整 real-entry runner 执行（含独立 initialize 握手）；
		// 这里只做无模型 initialize 以取得 agentInfo/版本。其它 ACP 保持既有单次 canary。
		probeModel := opts.authorizeModel && opts.driver != "acp-claude"
		argv := append([]string{opts.entry}, acpArgs...)
		res := probeACP(argv, opts.driver, probeModel, home, addFrame)
		// VendorCLI 只填厂商 CLI 自身版本；ACP 入口/桥接版本写 Bridge，二者不混写。
		// 内置 Reasonix acp 入口本身即厂商 CLI，版本取本次入口，避免从 PATH 命中另一个版本；
		// 外部桥接（Claude/Codex）仍从 PATH 的厂商 CLI 获取自身版本。
		if len(acpArgs) > 0 {
			vendorCLIVersion = version
		} else {
			for _, cliName := range fam.cliNames {
				if cliPath, lookErr := exec.LookPath(cliName); lookErr == nil {
					cliVerObs := runReadonlyCommand(home, cliPath, "--version")
					if cv := extractConcreteVersion(cliVerObs.Stdout); cv != "" {
						vendorCLIVersion = cv
						break
					}
				}
			}
		}
		bridgeField = "ACP entry version: " + version
		if len(acpArgs) > 0 {
			bridgeField = "built-in reasonix acp; " + bridgeField
		}
		if res.agentInfoVersion != "" {
			bridgeField += fmt.Sprintf("; agentInfo: %s %s", res.agentName, res.agentInfoVersion)
		}
		if res.initOK {
			// initialize 只证明协议协商存在；loadSession 等远端能力位也必须由后续真实会话证据验证，这里仍保守记 unknown/negotiation。
			caps[calibration.CapResume] = calibration.Capability{
				Tested:        false,
				Source:        calibration.SourceNegotiation,
				Profile:       res.agentName,
				RequestDigest: res.initReqDigest,
				ReplyDigest:   res.initReplyDigest,
				State:         calibration.StateUnknown,
			}
		}
		if res.modelProgress {
			modelEntitlement = true
			caps[calibration.CapModelProgress] = calibration.Capability{
				Tested:        true,
				Source:        calibration.SourceCanary,
				Profile:       res.agentName,
				RequestDigest: res.promptReqDigest,
				ReplyDigest:   res.promptReplyDigest,
				State:         calibration.StateSupported,
			}
		}
		if opts.driver == "acp-claude" && opts.authorizeModel {
			if !res.initOK {
				acpNotes = append(acpNotes, "ACP real-entry 未运行：initialize 未成功；保持 protocol-only")
			} else if providerEnv, envErr := driverboot.LoadClaudeProviderEnv(); envErr != nil {
				// 错误文本只含路径/解析原因，不拼接 settings 内容；绝不打印 env 值。
				acpNotes = append(acpNotes, "ACP real-entry 未运行：读取既有 Claude provider env 失败（值未打印），保持 protocol-only: "+envErr.Error())
			} else {
				real := runACPClaudeRestrictedCertification(argv, res.agentName, providerEnv, addFrame)
				for k, c := range real.caps {
					caps[k] = c
				}
				for k, fb := range real.fallbacks {
					fallbacks[k] = fb
				}
				if real.modelEntitlement {
					modelEntitlement = true
				}
				if real.certified {
					stage = calibration.StageRealEntryVerified
				}
				acpNotes = append(acpNotes, real.notes...)
			}
		}
	} else {
		// 原生入口本身即厂商 CLI。
		vendorCLIVersion = version
		// 非 ACP（如 dsh）：静态 help 只作线索，一律标 unknown + help-static，绝不写 supported。
		helpText := helpObs.Stdout + "\n" + helpObs.Stderr
		for _, pair := range [][2]string{
			{calibration.CapJSONStream, "--json"},
			{calibration.CapResume, "--session-id"},
			{calibration.CapOutputSchema, "--output-schema"},
			{calibration.CapSandbox, "--permission-mode"},
			{calibration.CapModelOverride, "--model"},
			{calibration.CapApproval, "--approval-policy"},
			{calibration.CapIntermediateAsk, "approval"},
		} {
			src := calibration.SourceUnverified
			state := calibration.StateUnknown
			if strings.Contains(helpText, pair[1]) {
				src = calibration.SourceHelpStatic
			}
			caps[pair[0]] = calibration.Capability{Tested: false, Source: src, State: state}
		}
		// dsh 默认只记录协议/帮助事实；显式 -authorize-model 时运行真实模型/续跑/沙箱/反例探测，
		// 只有全部取得确定结论才升级为 real-entry-verified（见 dsh_real.go）。
		if opts.driver == "dsh" && opts.authorizeModel {
			dshHelp := helpObs.Stdout + "\n" + helpObs.Stderr + "\n" + topHelpText
			fixedArgs := []string(nil)
			if dshPatchArg != "" {
				fixedArgs = []string{"--patch", dshPatchArg}
			}
			real := runDSHRealCertification(opts.entry, fixedArgs, dshHelp, addFrame)
			for k, c := range real.caps {
				caps[k] = c
			}
			for k, fb := range real.fallbacks {
				fallbacks[k] = fb
			}
			if real.modelEntitlement {
				modelEntitlement = true
			}
			if real.certified {
				stage = calibration.StageRealEntryVerified
			}
			dshNotes = real.notes
		}
	}

	// 填充尚未记录的已知能力键为 unknown，保证下游 Caps 映射不会把缺键当成 false 否定事实。
	for _, k := range []string{
		calibration.CapJSONStream, calibration.CapResume, calibration.CapOutputSchema,
		calibration.CapSandbox, calibration.CapModelOverride, calibration.CapIntermediateAsk, calibration.CapApproval,
	} {
		if _, ok := caps[k]; !ok {
			caps[k] = calibration.Capability{Tested: false, Source: calibration.SourceUnverified, State: calibration.StateUnknown}
		}
	}

	entrySHA := ""
	if f, err := os.Open(opts.entry); err == nil {
		h := sha256.New()
		_, _ = io.Copy(h, f)
		_ = f.Close()
		entrySHA = "sha256:" + hex.EncodeToString(h.Sum(nil))
	}
	digests := map[string]string{}
	if entrySHA != "" {
		digests["entrySHA256"] = entrySHA
	}
	digests["versionHelpDigest"] = digestBytes([]byte(verObs.Stdout + "\x00" + helpObs.Stdout))
	if len(dshPatchBytes) > 0 {
		digests["dshPatchSHA256"] = digestBytes(dshPatchBytes)
	}

	toolName := fam.tool
	if toolName == "" {
		toolName = opts.driver
	}
	runtimeName := detectRuntimeFromPath(opts.entry)
	m := calibration.Manifest{
		Driver:             opts.driver,
		Tool:               toolName,
		Version:            version,
		VendorCLI:          vendorCLIVersion,
		Runtime:            runtimeName,
		Bridge:             bridgeField,
		OS:                 runtime.GOOS,
		Arch:               runtime.GOARCH,
		EntryArgv:          append(append([]string{opts.entry}, acpArgs...), dshPatchFixedArgs(opts.driver, dshPatchArg)...),
		Digests:            digests,
		SourceURLs:         fam.sourceURLs,
		CapturedAt:         time.Now().UTC(),
		Capabilities:       caps,
		Fallbacks:          fallbacks,
		Fixtures:           fixtures,
		CertificationStage: stage,
		ModelEntitlement:   modelEntitlement,
	}
	if err := m.Validate(); err != nil {
		return fmt.Errorf("生成的 capture manifest 未通过自检，拒绝写入: %w", err)
	}
	if stage == calibration.StageRealEntryVerified {
		// 只有真实证书阶段才要求 CertifiedAvailable；在写证据前真实调用校验，
		// 避免状态打印只是依据 stage 布尔而未经证书级断言（旧实现此处未调用）。
		if err := m.CertifiedAvailable(); err != nil {
			return fmt.Errorf("生成的 capture manifest 声称 real-entry-verified 但未通过 CertifiedAvailable: %w", err)
		}
	}

	// 3. 全部校验通过后创建目录并写入脱敏帧与 manifest.json（使用 O_EXCL 防并发覆盖）。
	if err := os.MkdirAll(evAbs, 0o755); err != nil {
		return fmt.Errorf("创建证据目录失败: %w", err)
	}
	for _, fr := range frames {
		p := filepath.Join(evAbs, fr.Name)
		if err := writeExclusive(p, fr.Content); err != nil {
			return fmt.Errorf("写入证据帧 %s 失败: %w", fr.Name, err)
		}
	}
	manifestJSON, err := marshalManifest(m)
	if err != nil {
		return err
	}
	if err := writeExclusive(filepath.Join(evAbs, "manifest.json"), manifestJSON); err != nil {
		return fmt.Errorf("写入 manifest.json 失败: %w", err)
	}

	fmt.Fprintf(out, "capture 完成（证据目录: %s）\n", evAbs)
	fmt.Fprintf(out, "  入口: %s（版本 %s）\n", opts.entry, version)
	fmt.Fprintf(out, "  CertificationStage: %s\n", m.CertificationStage)
	fmt.Fprintf(out, "  ModelEntitlement: %t\n", m.ModelEntitlement)
	for _, note := range dshNotes {
		fmt.Fprintf(out, "  - %s\n", note)
	}
	for _, note := range acpNotes {
		fmt.Fprintf(out, "  - %s\n", note)
	}
	if stage == calibration.StageRealEntryVerified {
		fmt.Fprintln(out, "  状态: 本清单通过 CertifiedAvailable 校验（real-entry-verified）；仍需独立验收台账登记，acceptance-check 不因本清单自动 PASS。")
	} else {
		fmt.Fprintln(out, "  状态: 未认证 available / real-entry-verified。剩余缺口 BLOCKED：需要完整 ACP 会话/宿主请求/权限/取消/沙箱证据及用户授权的模型进度回执核验，并经独立验收台账登记。")
	}
	if !opts.authorizeModel {
		fmt.Fprintln(out, "  安全说明: 未传 -authorize-model，本次仅执行 --version/--help 与协议 initialize 等无模型探查，未发送任何模型 prompt。")
	}
	return nil
}

// dshPatchFixedArgs 把 dsh overlay 绑定为入口后的固定参数；实际运行由 dsh 驱动的 manifestFixedArgs 原样前置。
func dshPatchFixedArgs(driver, patchAbs string) []string {
	if driver != "dsh" || strings.TrimSpace(patchAbs) == "" {
		return nil
	}
	return []string{"--patch", patchAbs}
}

// acpEntryArgs 按实测的内置入口补子命令参数：Reasonix CLI 只有 `reasonix acp` 才是 stdio ACP 服务，
// 直接运行 reasonix 是交互式 CLI。仅在入口 basename 为 reasonix（忽略 .cmd/.exe 等扩展）时追加 "acp"，
// 不把独立 reasonix-acp 桥接或其它入口改写。
func acpEntryArgs(driver, entry string) []string {
	if driver != "acp-reasonix" {
		return nil
	}
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(entry), filepath.Ext(entry)))
	if base == "reasonix" {
		return []string{"acp"}
	}
	return nil
}

func writeExclusive(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(data)
	return err
}

func marshalManifest(m calibration.Manifest) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func matchFamily(driverID string) familySpec {
	for _, f := range families {
		if f.driverID == driverID || f.tool == driverID {
			return f
		}
	}
	return familySpec{}
}

var concreteVersionRe = regexp.MustCompile(`v?\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?`)

func extractConcreteVersion(out string) string {
	// 只接受匹配 x.y.z 数字版本号的 token，绝不把 "Usage: ..." 等首行散文当版本。
	return concreteVersionRe.FindString(out)
}

func detectRuntimeFromPath(entry string) string {
	ext := strings.ToLower(filepath.Ext(entry))
	switch ext {
	case ".exe":
		return "native-binary"
	case ".cmd", ".bat", ".ps1":
		return "script-wrapper(node-or-native)"
	case "":
		return "posix-script-or-binary"
	default:
		return ext
	}
}

func digestBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// acpProbeResult 汇总一次协议探查的脱敏帧。
type acpProbeResult struct {
	initOK            bool
	agentName         string
	agentInfoVersion  string
	initReqDigest     string
	initReplyDigest   string
	modelProgress     bool
	promptReqDigest   string
	promptReplyDigest string
}

type frameSink func(name, dir string, content []byte) []byte

// probeACP 与 stdio ACP 入口 argv 做一次 initialize 握手；仅在 authorizeModel=true 时发送最小测试 prompt。
// argv 可含内置子命令（如 reasonix.exe acp）；协议读取均带超时，宿主能力全部声明 false，
// 防止对端在无交互宿主时尝试写文件或起终端。
func probeACP(argv []string, driverID string, authorizeModel bool, _ string, sink frameSink) acpProbeResult {
	res := acpProbeResult{}
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		sink("acp-error.txt", "stderr", []byte("missing ACP entry argv"))
		return res
	}
	initCtx, initCancel := context.WithTimeout(context.Background(), probeTimeout)
	defer initCancel()

	cmd := exec.Command(argv[0], argv[1:]...)
	prepareCmd(cmd)
	cmd.WaitDelay = 2 * time.Second
	cmd.Stderr = io.Discard
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		sink("acp-error.txt", "stderr", []byte("StdinPipe: "+err.Error()))
		return res
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		sink("acp-error.txt", "stderr", []byte("StdoutPipe: "+err.Error()))
		return res
	}
	if err := cmd.Start(); err != nil {
		sink("acp-error.txt", "stderr", []byte("Start: "+err.Error()))
		return res
	}

	pendingCancelSession := ""
	frameSeq := 0
	nextFrameName := func(prefix, method string) string {
		frameSeq++
		return fmt.Sprintf("acp-%03d-%s-%s.json", frameSeq, prefix, sanitizeFilename(method))
	}
	defer func() {
		// 若模型 prompt 仍在未完成状态退出，回收前先尽力发 session/cancel，再关 stdin 并杀进程树。
		if pendingCancelSession != "" {
			body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": pendingCancelSession}})
			sink(nextFrameName("req", "session/cancel"), "stdin", append(body, '\n'))
			_, _ = stdinPipe.Write(append(body, '\n'))
		}
		reapProbeCmd(cmd, stdinPipe)
	}()

	lines := make(chan []byte, 64)
	probeDone := make(chan struct{})
	defer close(probeDone)
	go func() {
		defer close(lines)
		br := bufio.NewReaderSize(stdoutPipe, 256*1024)
		for {
			line, err := br.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				cp := append([]byte(nil), line...)
				// 阻塞投递（仅随生命周期结束或读取结束退出），绝不 default 静默丢协议行。
				select {
				case lines <- cp:
				case <-probeDone:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	var lastRxRed []byte

	sendWithTimeout := func(callCtx context.Context, timeout time.Duration, id int, method string, params any, isNotif bool, onRx func(raw, red []byte)) (json.RawMessage, bool, []byte) {
		reqBody, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if isNotif {
			reqBody, _ = json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
		}
		reqRed := sink(nextFrameName("req", method), "stdin", append(append([]byte(nil), reqBody...), '\n'))
		if _, err := stdinPipe.Write(append(reqBody, '\n')); err != nil {
			return nil, false, reqRed
		}
		if isNotif {
			return nil, true, reqRed
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for {
			select {
			case <-callCtx.Done():
				return nil, false, reqRed
			case <-timer.C:
				return nil, false, reqRed
			case line, ok := <-lines:
				if !ok {
					return nil, false, reqRed
				}
				lineName := nextFrameName("rx", method)
				// 非 JSON 行用 .txt 后缀而不是 .json。
				trimmedLine := bytes.TrimSpace(line)
				if len(trimmedLine) == 0 || (trimmedLine[0] != '{' && trimmedLine[0] != '[') {
					lineName = strings.TrimSuffix(lineName, ".json") + ".txt"
				}
				redLine := sink(lineName, "stdout", line)
				lastRxRed = redLine
				if onRx != nil {
					onRx(line, redLine)
				}
				var msg struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Result json.RawMessage `json:"result"`
					Error  any             `json:"error"`
				}
				if json.Unmarshal(line, &msg) != nil {
					continue
				}
				if msg.Method != "" {
					// 对端发来的反向请求/通知：calibrate 不充当真实宿主，按协议回 method not found，绝不假成功。
					if len(msg.ID) > 0 && string(msg.ID) != "null" {
						errResp := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"calibrate probe does not handle host-side requests"}}`+"\n", msg.ID)
						_, _ = stdinPipe.Write([]byte(errResp))
						// 不只靠对端 id 命名：加 frameSeq 自增序号，sink 另有重名冲突兜底，避免 O_EXCL 冲突。
						sink(fmt.Sprintf("acp-host-request-rejected-%d.json", frameSeq), "stdin", []byte(errResp))
					}
					continue
				}
				var respID int
				if len(msg.ID) == 0 || json.Unmarshal(msg.ID, &respID) != nil || respID != id {
					continue // 非本次请求的响应，保留原帧但不误配 id
				}
				if msg.Error != nil {
					return msg.Result, false, reqRed
				}
				return msg.Result, true, reqRed
			}
		}
	}
	send := func(id int, method string, params any) (json.RawMessage, bool, []byte) {
		return sendWithTimeout(initCtx, probeTimeout, id, method, params, false, nil)
	}

	initReq := map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
		"clientInfo": map[string]any{"name": "coagents-calibrate", "version": "0.1.0"},
	}
	initResult, ok, initReqRed := send(1, "initialize", initReq)
	if !ok {
		sink("acp-init-failed.txt", "stderr", []byte("ACP initialize 未在超时内成功响应"))
		return res
	}
	res.initOK = true
	res.initReqDigest = digestBytes(initReqRed)
	res.initReplyDigest = digestBytes(lastRxRed)
	res.agentName = driverID
	var initStruct struct {
		AgentInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"agentInfo"`
	}
	if json.Unmarshal(initResult, &initStruct) == nil && initStruct.AgentInfo.Name != "" {
		res.agentName = initStruct.AgentInfo.Name
	}
	res.agentInfoVersion = initStruct.AgentInfo.Version

	if authorizeModel {
		// 仅在用户显式授权时发送一次非破坏只读提示，用于观察真实模型进度回执。
		// cwd 使用独立临时目录，不在用户当前仓库 cwd 启动模型会话；帧内由 RedactFrame 脱敏。
		cwd, mkErr := os.MkdirTemp("", "coagents-cal-cwd-*")
		if mkErr != nil {
			return res
		}
		defer os.RemoveAll(cwd)
		sess, ok, _ := sendWithTimeout(context.Background(), acpSessionNewTimeout, 2, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}, false, nil)
		if !ok {
			return res
		}
		var s struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(sess, &s) != nil || s.SessionID == "" {
			return res
		}

		// 模型 prompt 使用独立 90s 模型超时（与 initialize 的 5s 分开）。
		modelCtx, modelCancel := context.WithTimeout(context.Background(), modelTimeout)
		defer modelCancel()
		pendingCancelSession = s.SessionID
		var transcript bytes.Buffer
		sawModelOutput := false
		onPromptRx := func(raw, red []byte) {
			transcript.Write(red)
			transcript.WriteByte('\n')
			var n struct {
				Method string `json:"method"`
				Params struct {
					Update struct {
						SessionUpdate string `json:"sessionUpdate"`
						Type          string `json:"type"`
						Content       struct {
							Text string `json:"text"`
						} `json:"content"`
						Text string `json:"text"`
					} `json:"update"`
					Text string `json:"text"`
				} `json:"params"`
			}
			if json.Unmarshal(raw, &n) == nil && n.Method == "session/update" {
				kind := n.Params.Update.SessionUpdate
				if kind == "" {
					kind = n.Params.Update.Type
				}
				text := n.Params.Update.Content.Text
				if text == "" {
					text = n.Params.Update.Text
				}
				if strings.TrimSpace(text) != "" && (kind == "agent_message_chunk" || kind == "agent_thought_chunk" || kind == "text" || kind == "") {
					sawModelOutput = true
				}
			}
		}
		promptResult, promptOK, promptReqRed := sendWithTimeout(modelCtx, modelTimeout, 3, "session/prompt", map[string]any{
			"sessionId": s.SessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "Reply with the single word PONG. Do not call any tools."}},
		}, false, onPromptRx)

		if !promptOK {
			// 模型验证超时/出错：先发送 session/cancel 通知，再由 defer 关 stdin + 回收整个进程树。
			cancelCtx, cancelTimeout := context.WithTimeout(context.Background(), 2*time.Second)
			sendWithTimeout(cancelCtx, 2*time.Second, 0, "session/cancel", map[string]any{"sessionId": s.SessionID}, true, nil)
			cancelTimeout()
			pendingCancelSession = ""
			return res
		}
		pendingCancelSession = ""
		var pr struct {
			StopReason string `json:"stopReason"`
		}
		if len(promptResult) > 0 && json.Unmarshal(promptResult, &pr) != nil {
			return res
		}
		// modelProgress=true 必须同时满足：非空模型正文/思考进度、prompt 响应非 error、stopReason 正常结束。
		normalStop := pr.StopReason == "end_turn" || (pr.StopReason == "" && sawModelOutput)
		if sawModelOutput && normalStop {
			res.modelProgress = true
			res.promptReqDigest = digestBytes(promptReqRed)
			// ReplyDigest 哈希包含模型正文进度帧与最终响应，而不只是 stopReason。
			prRed, _ := json.Marshal(pr)
			transcript.Write(prRed)
			res.promptReplyDigest = digestBytes(transcript.Bytes())
		}
	}
	return res
}

func reapProbeCmd(cmd *exec.Cmd, stdin io.Closer) {
	if stdin != nil {
		_ = stdin.Close()
	}
	killProcessTree(cmd)
	_ = cmd.Wait()
}

// runDSHModelCanary 仅在用户显式 -authorize-model 时运行一次最小 headless JSON 提示，并抽取脱敏 JSONL 事件。
// 运行前先检查实测 help 文本确认 --json / --approval-policy / --profile 选项真实存在，绝不猜参数。
func runDSHModelCanary(entry, _ string, helpText string, sink frameSink) (bool, string, string) {
	for _, flagName := range []string{"--json", "--approval-policy"} {
		if !strings.Contains(helpText, flagName) {
			sink("dsh-canary-unsupported.txt", "stderr", []byte(fmt.Sprintf("拒绝运行模型 canary：实测 headless help 文本未包含必需选项 %s，unsupported，不猜参数\n", flagName)))
			return false, "", ""
		}
	}
	if !strings.Contains(helpText, "--profile") && !strings.Contains(helpText, "profile headless") {
		sink("dsh-canary-unsupported.txt", "stderr", []byte("拒绝运行模型 canary：实测 help 文本未证明支持 --profile headless 用法，unsupported，不猜参数\n"))
		return false, "", ""
	}
	tmpDir, err := os.MkdirTemp("", "coagents-calibrate-cwd-*")
	if err != nil {
		return false, "", ""
	}
	defer os.RemoveAll(tmpDir)

	args := []string{"--profile", "headless", "--json", "--approval-policy", "never", "Reply with the single word PONG. Do not call any tools."}
	ctx, cancel := context.WithTimeout(context.Background(), modelTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, entry, args...)
	cmd.Dir = tmpDir
	cmd.WaitDelay = 5 * time.Second
	prepareCmd(cmd)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return false, "", ""
	}
	cmd.Cancel = func() error {
		// 模型验证超时先关闭 stdin，再回收整个子进程树。
		_ = stdinPipe.Close()
		killProcessTree(cmd)
		return nil
	}
	var stdout, stderr limitedBuffer
	stdout.limit, stderr.limit = maxOutputBytes, 64*1024
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	_ = stdinPipe.Close()
	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}

	reqRaw := []byte(strings.Join(append([]string{entry}, args...), " ") + "\n")
	reqRedacted := sink("dsh-canary-request.txt", "stdin", reqRaw)
	outRedacted := sink("dsh-canary-stdout.jsonl", "stdout", stdout.Bytes())
	if len(stderr.Bytes()) > 0 {
		sink("dsh-canary-stderr.txt", "stderr", stderr.Bytes())
	}

	// 判定真实回执：退出码 0、至少一行合法 JSON，且事件类型包含 final（或 result/stopReason），而非只有 stderr 报错。
	sawJSON := false
	sawFinal := false
	for _, line := range bytes.Split(outRedacted, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var obj map[string]any
		if json.Unmarshal(line, &obj) != nil {
			continue
		}
		sawJSON = true
		t, _ := obj["type"].(string)
		if t == "final" || t == "result" || obj["final"] != nil {
			sawFinal = true
		}
	}
	ok := runErr == nil && exitCode == 0 && sawJSON && sawFinal
	return ok, digestBytes(reqRedacted), digestBytes(outRedacted)
}

func sanitizeFilename(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if len(out) > 40 {
		out = out[:40]
	}
	return out
}
