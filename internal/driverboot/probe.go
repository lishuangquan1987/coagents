package driverboot

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/acp"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
	"coagents/internal/agent/dsh"
)

// ProbeCandidate 对单个候选做只读版本/入口探测，绝不启动模型任务或读取凭据。
// ACP 只有在该 driver 的匹配 real-entry 校准证书存在时才执行 initialize Handshake；
// 无证书时仍只做只读 --version/--help/桥接存在探测并保持 pending-driver。
func (b *Boot) ProbeCandidate(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
	if vendor == "dsh" || driverID == dsh.Name {
		cert := b.CertFor(dsh.Name, path)
		pm := b.PermissionModes()
		d := dsh.NewDriver(dsh.Config{EntryPath: path, PermissionModes: pm, VerifiedManifest: cert})
		return d.Probe(ctx, agent.ProbeRequest{Path: path})
	}
	// ACP 系：先确认厂商 CLI 可执行与版本，再确认所需 ACP 桥接是否在本机存在。
	cliProbe := exec.CommandContext(ctx, path, "--version")
	out, err := cliProbe.Output()
	res := agent.ProbeResult{Path: path}
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			res.Status = agent.AgentUninstalled
			res.Err = err.Error()
			return res, nil
		}
		res.Found = true
		res.Status = agent.AgentBroken
		res.Err = err.Error()
		return res, nil
	}
	res.Found = true
	res.Version = strings.TrimSpace(string(out))
	bridgeName := bridgeExecutableForVendor(vendor)
	cliEntry := agent.EntryInfo{Kind: "cli", Version: res.Version, Exec: path, Required: false, Compatible: true}
	// 与 BuildAgents/LocalEngine 使用同一解析优先级：env → 受管 active → PATH 标准桥 → 内置 reasonix acp。
	// instance.Bridge 不在候选探测输入内（BuildAgents/实际绑定仍用完整实例列表）。
	argv, source := b.ACPCommandForInstance(discovery.Instance{DriverID: driverID, Path: path}, nil)
	isBuiltin := strings.Contains(source, "built-in")
	if len(argv) > 0 && isBuiltin && !builtinACPHelpAvailable(ctx, argv[0]) {
		// ACPCommandForInstance 的内置回落按“厂商 + 文件存在”返回；候选探测必须用真实
		// acp --help 确认该入口声明了 ACP 子命令，不能把普通 reasonix CLI 当桥。
		argv = nil
		isBuiltin = false
	}
	if len(argv) == 0 {
		res.RuntimeOK = false
		res.Status = agent.AgentPendingDriver
		res.Entries = []agent.EntryInfo{
			cliEntry,
			{Kind: "acp", Exec: bridgeName, Required: true, Compatible: false, Missing: []string{bridgeName + " ACP bridge"}},
		}
		res.Err = "missing acp bridge: " + bridgeName
		return res, nil
	}
	if isBuiltin {
		res.RuntimeOK = true
		res.HandshakeOK = false
		res.Status = agent.AgentPendingDriver
		res.Entries = []agent.EntryInfo{
			cliEntry,
			{Kind: "acp", Version: res.Version, Exec: argv[0] + " acp", Required: true, Compatible: true},
		}
		res.Err = "已找到内置 ACP 入口（reasonix acp），尚未通过真实模型校准证书验证"
	} else {
		// 找到桥接也只证明程序存在；未经真实模型校准证书时不标 available。
		res.RuntimeOK = true
		res.HandshakeOK = false
		res.Status = agent.AgentPendingDriver
		res.Entries = []agent.EntryInfo{
			cliEntry,
			{Kind: "acp", Version: bridgeProbeVersion(ctx, argv[0]), Exec: argv[0], Required: true, Compatible: true},
		}
		res.Err = "已找到 ACP 桥接，尚未通过真实模型校准证书验证"
	}

	cert := b.CertFor(driverID, argv[0])
	if cert == nil || cert.CertifiedAvailable() != nil {
		return res, nil
	}

	// 证书匹配入口后才做只读 initialize 握手（不发送 session/prompt，不启动模型任务）。
	// 握手失败只把候选留 pending-driver，绝不凭证书伪造 available。
	const handshakeTimeout = 6 * time.Second
	d := acp.NewDriver(acp.Config{
		Command:          append([]string(nil), argv...),
		ModeSandbox:      manifestCapabilitySupported(cert, calibration.CapSandbox),
		HandshakeTimeout: handshakeTimeout,
	})
	hsCtx, hsCancel := context.WithTimeout(ctx, handshakeTimeout)
	caps, hsErr := d.Handshake(hsCtx)
	hsCancel()
	_ = d.Close()
	if hsErr != nil {
		res.HandshakeOK = false
		res.Status = agent.AgentPendingDriver
		res.Err = "ACP handshake failed: " + hsErr.Error()
		return res, nil
	}
	res.HandshakeOK = true
	res.RuntimeOK = true
	res.Status = agent.AgentAvailable
	res.Err = ""
	res.Caps = caps
	// 实例 Caps 只从匹配证书确认的 supported 能力开启；Sandbox 依赖校准证书的
	// CapSandbox=supported（mode 沙箱），不能被 initialize 的默认 false 或猜测覆盖。
	res.Caps.Sandbox = manifestCapabilitySupported(cert, calibration.CapSandbox)
	res.Caps.OutputSchema = false
	if c, ok := cert.Capabilities[calibration.CapJSONStream]; ok && c.Tested && c.State == calibration.StateUnsupported {
		res.Caps.JSONStream = false
	}
	if c, ok := cert.Capabilities[calibration.CapResume]; ok && c.Tested && c.State == calibration.StateUnsupported {
		res.Caps.Resume = false
	}
	return res, nil
}

// builtinACPHelpAvailable 只读执行 `<path> acp --help`，确认该入口实际声明了 ACP 子命令。
// 有的 CLI（实测 reasonix.exe）把 Go flag 的 usage 写到 stderr 并以 2 退出，因此按合并输出
// 是否含 "usage of acp" 判断，不把非零 help 退出误当成没有子命令，也不执行任何模型调用。
func builtinACPHelpAvailable(ctx context.Context, path string) bool {
	vctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(vctx, path, "acp", "--help").CombinedOutput()
	return strings.Contains(strings.ToLower(string(out)), "usage of acp")
}
