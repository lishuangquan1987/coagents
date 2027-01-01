package dsh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
)

const (
	// probeVersionTimeout 用于 --version：轻量探针（实测约 1.4s），保留 15s 上界以快速识别无法执行入口。
	probeVersionTimeout = 15 * time.Second
	// probeHelpTimeout 用于 --help / --profile headless --help：R98 fresh 冷启动实测 headless help 约 10.7s，
	// 旧统一 15s 余量过小会误标 broken 并缓存；Run 直探 ctx 无 deadline 可得 30s。Round103 discovery 按厂商给预算：
	// DSH 整次探针默认 DSHVersionTimeout=75s（15+30+30）、BatchTimeout=80s；UI addManual/coagents-cli probe 外层
	// VendorProbeTimeout=77s。健康 ≤30s help 各路径均可获 30s 上界；三条全挂 WaitDelay≤2s 极端 ~81s 会先到上述上界并仍 broken。
	probeHelpTimeout = 30 * time.Second
)

var versionRe = regexp.MustCompile(`\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?`)

// Probe 只查版本与帮助文本（--version、--help、--profile headless --help）。
// 它从不启动模型任务，也不读取厂商认证文件。
func (d *Driver) Probe(ctx context.Context, req agent.ProbeRequest) (agent.ProbeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	entry := d.resolveEntry(req.Path, req.Entry)
	out := agent.ProbeResult{Path: entry}

	versionText, err := runReadOnly(ctx, probeVersionTimeout, entry, "--version")
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			out.Status = agent.AgentUninstalled
		} else {
			// 路径存在但 --version 执行失败：观察到实例但不可运行，不能归为未安装。
			out.Found = true
			out.Status = agent.AgentBroken
		}
		out.Err = fmt.Sprintf("入口版本探测失败（%s --version）: %v", entry, err)
		d.rememberProbe(entry, out)
		return out, nil
	}
	out.Found = true
	out.Version = parseVersion(versionText)
	out.Path = resolvedPath(entry)

	// 顶层 help 只作命令面佐证；原生 headless 选项以 --profile headless --help 为准。
	_, topHelpErr := runReadOnly(ctx, probeHelpTimeout, entry, "--help")
	helpText, headlessHelpErr := runReadOnly(ctx, probeHelpTimeout, entry, "--profile", "headless", "--help")
	if topHelpErr != nil {
		out.Err = fmt.Sprintf("dsh --help 失败: %v", topHelpErr)
	}
	if headlessHelpErr != nil {
		out.Err = strings.TrimSpace(out.Err + fmt.Sprintf("; headless --help 失败: %v", headlessHelpErr))
	}

	flags := parseHelpFlags(helpText)
	// §7.2 降级：--json 与 --session-id 是能力位，不是入口可运行的硬前置。
	// 缺它们时 EntryInfo 仍 Compatible（只要 headless help 命令面本身可用），
	// 能力缺失写入诊断 Err 供 UI 展示，但不进入 Required Missing 使 Classify 变 broken。
	requiredMissing := []string{}
	capNotes := []string{}
	if !flags["--json"] {
		capNotes = append(capNotes, "缺少 --json（Caps.JSONStream=false，降级为结束后读取纯文本输出）")
	}
	if !flags["--session-id"] {
		capNotes = append(capNotes, "缺少 --session-id（Caps.Resume=false，无法续会话）")
	}
	if !flags["--approval-policy"] {
		// approval-policy 非必需阻断项：never 审批在无该 flag 的旧版由默认非交互行为决定，
		// 但这里保守记录能力说明而不阻断 headless 入口兼容判定。
		capNotes = append(capNotes, "缺少 --approval-policy 说明")
	}
	cliOK := out.Version != "" && topHelpErr == nil
	headlessOK := headlessHelpErr == nil && out.Version != ""

	cliEntry := agent.EntryInfo{
		Kind: "cli", Version: out.Version, Exec: entry, Required: true, Compatible: cliOK,
	}
	if !cliOK {
		cliEntry.Missing = []string{"--version/--help 可执行性"}
	}
	nativeEntry := agent.EntryInfo{
		Kind: "native-dsh", Version: out.Version, Exec: entry, Required: true,
		Compatible: headlessOK, Missing: requiredMissing,
	}
	out.Entries = []agent.EntryInfo{cliEntry, nativeEntry}
	if headlessOK && len(capNotes) > 0 {
		out.Err = joinNote(out.Err, "能力降级："+strings.Join(capNotes, "；"))
	}

	caps := agent.Caps{
		JSONStream: flags["--json"],
		Resume:     flags["--session-id"],
		// 0.3.0-rc.4 无 --output-schema / --model / --sandbox；help 也不证明运行期模型能力。
		OutputSchema:    false,
		Sandbox:         false,
		ModelOverride:   false,
		IntermediateAsk: false,
	}
	// Caps.Sandbox 表示「沙箱约束已具备经验证的映射依据」：
	//   (a) 调用方已在 Config.PermissionModes 显式声明非空映射（视为已授权 preset），且 help 有 --permission-mode；或
	//   (b) 校准清单以 canary/negotiation 证明 CapSandbox supported。
	// Run 执行具体沙箱请求时还会要求该沙箱键在 PermissionModes 中有非空映射（或清单 sandbox supported）。
	if flags["--permission-mode"] {
		if len(d.cfg.PermissionModes) > 0 || d.manifestCapabilitySupported(calibration.CapSandbox) {
			caps.Sandbox = true
		}
	}
	out.Caps = caps

	if !cliOK || !headlessOK {
		out.Status = agent.AgentBroken
		if out.Err == "" {
			out.Err = "必需 headless 入口不兼容（--version 或 --profile headless --help 失败）"
		}
		d.rememberProbe(entry, out)
		d.rememberProbe(out.Path, out)
		return out, nil
	}

	// 原生 CLI 无模型会话握手；这里 HandshakeOK 仅表示「入口命令面/help 校验握手通过」，
	// 是否可标 available 仍由 RuntimeOK（是否具备真实模型校准证据）决定（§5.1.3）。
	out.HandshakeOK = true

	// 校验校准清单与当前入口组合：Validate 失败、EntryArgv[0] 或 Version 不一致均标 broken。
	m := d.cfg.VerifiedManifest
	if m != nil {
		if err := m.Validate(); err != nil {
			out.RuntimeOK = false
			out.HandshakeOK = false
			out.Status = agent.AgentBroken
			out.Err = fmt.Sprintf("%v: manifest Validate: %v", ErrManifestMismatch, err)
			d.rememberProbe(entry, out)
			return out, nil
		}
		if len(m.EntryArgv) == 0 || !sameEntry(m.EntryArgv[0], out.Path) {
			out.RuntimeOK = false
			out.HandshakeOK = false
			out.Status = agent.AgentBroken
			out.Err = fmt.Sprintf("%v: manifest EntryArgv[0]=%v 与实测入口 %s 不一致", ErrManifestMismatch, m.EntryArgv, out.Path)
			d.rememberProbe(entry, out)
			return out, nil
		}
		if m.Version != "" && m.Version != out.Version {
			out.RuntimeOK = false
			out.HandshakeOK = false
			out.Status = agent.AgentBroken
			out.Err = fmt.Sprintf("%v: manifest Version=%s 与实测版本 %s 不一致", ErrManifestMismatch, m.Version, out.Version)
			d.rememberProbe(entry, out)
			return out, nil
		}
		if err := verifyManifestPatchDigest(m); err != nil {
			out.RuntimeOK = false
			out.HandshakeOK = false
			out.Status = agent.AgentBroken
			out.Err = err.Error()
			d.rememberProbe(entry, out)
			return out, nil
		}
		if err := m.CertifiedAvailable(); err != nil {
			// 未通过真实校准的清单阻止 Run（见 Run 门控），因此缓存中不保留可运行 Caps。
			out.Caps.Sandbox = false
			out.RuntimeOK = false
			out.Status = agent.AgentPendingDriver
			out.Err = fmt.Sprintf("已安装入口 %s（版本 %s，命令面兼容），但未达到真实模型校准条件: %v", out.Path, out.Version, err)
			d.rememberProbe(entry, out)
			return out, nil
		}
		// 校准清单若明确给出某能力 unsupported，则以真实反例结论收窄 Caps。
		applyManifestCapabilities(&out.Caps, m)
		out.RuntimeOK = true
		out.Status = agent.AgentAvailable
		out.Err = ""
		d.rememberProbe(entry, out)
		return out, nil
	}

	d.rememberProbe(entry, out)
	out.RuntimeOK = false
	out.Status = agent.AgentPendingDriver
	out.Err = joinNote(out.Err, "已安装入口且版本/help 校验通过，待真实模型运行校准确认（缺 VerifiedManifest），不能标 available")
	return out, nil
}

func (d *Driver) manifestCapabilitySupported(key string) bool {
	m := d.cfg.VerifiedManifest
	if m == nil {
		return false
	}
	c, ok := m.Capabilities[key]
	return ok && c.Tested && c.State == calibration.StateSupported
}

func applyManifestCapabilities(caps *agent.Caps, m *calibration.Manifest) {
	// 原生 headless 命令面没有 --model / --output-schema / 交互审批时，即使清单误标
	// supported 也不能开启对应 Caps（Run 仍按命令面安全门拒绝）。
	caps.ModelOverride = false
	caps.OutputSchema = false
	caps.IntermediateAsk = false
	for key, dst := range map[string]*bool{
		calibration.CapJSONStream: &caps.JSONStream,
		calibration.CapResume:     &caps.Resume,
	} {
		if c, ok := m.Capabilities[key]; ok && c.Tested && c.State == calibration.StateUnsupported {
			*dst = false
		}
	}
}

func runReadOnly(ctx context.Context, timeout time.Duration, entry string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, entry, args...)
	configureSysProc(cmd)
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = nil
	var stdout, stderr boundedBuffer
	stdout.limit = 1 << 20
	stderr.limit = 256 << 10
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 512 {
			msg = msg[:512]
		}
		if msg != "" {
			return stdout.String(), fmt.Errorf("%w: %s", err, msg)
		}
		return stdout.String(), err
	}
	return stdout.String(), nil
}

func joinNote(base, note string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return note
	}
	return base + "；" + note
}

func parseVersion(text string) string {
	m := versionRe.FindString(text)
	if m != "" {
		return m
	}
	return strings.TrimSpace(strings.SplitN(text, "\n", 2)[0])
}

func resolvedPath(entry string) string {
	if p, err := exec.LookPath(entry); err == nil {
		return p
	}
	return entry
}

// parseHelpFlags 从 commander 风格的选项行提取 --flag 名称。
// 只识别行首空白后的 "-x, --long" 或 "--long" 选项定义，不匹配示例正文里的提及。
func parseHelpFlags(help string) map[string]bool {
	flags := make(map[string]bool)
	for _, line := range strings.Split(help, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "-") {
			continue
		}
		fields := strings.Fields(trimmed)
		for _, f := range fields {
			f = strings.TrimRight(f, ",")
			if strings.HasPrefix(f, "--") {
				name, _, _ := strings.Cut(f, "=")
				flags[name] = true
			}
		}
	}
	return flags
}

type boundedBuffer struct {
	buf      bytes.Buffer
	limit    int
	exceeded bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.limit > 0 {
		rem := b.limit - b.buf.Len()
		if rem < 0 {
			rem = 0
		}
		if len(p) > rem {
			b.exceeded = true
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	} else {
		b.buf.Write(p)
	}
	return n, nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }
