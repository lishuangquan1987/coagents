package driverboot

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"

	"coagents/internal/agent"
	"coagents/internal/agent/dsh"
)

// ProbeCandidate 对单个候选做只读版本/入口探测，绝不启动模型任务或读取凭据。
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
	bridgePath, lookErr := exec.LookPath(bridgeName)
	cliEntry := agent.EntryInfo{Kind: "cli", Version: res.Version, Exec: path, Required: false, Compatible: true}
	if lookErr != nil {
		res.RuntimeOK = false
		res.Status = agent.AgentPendingDriver
		res.Entries = []agent.EntryInfo{
			cliEntry,
			{Kind: "acp", Exec: bridgeName, Required: true, Compatible: false, Missing: []string{bridgeName + " ACP bridge"}},
		}
		res.Err = "missing acp bridge: " + bridgeName
		return res, nil
	}
	// 找到桥接也只证明程序存在；未经真实模型校准证书时不标 available。
	res.RuntimeOK = true
	res.HandshakeOK = false
	res.Status = agent.AgentPendingDriver
	res.Entries = []agent.EntryInfo{
		cliEntry,
		{Kind: "acp", Version: bridgeProbeVersion(ctx, bridgePath), Exec: bridgePath, Required: true, Compatible: true},
	}
	res.Err = "已找到 ACP 桥接，尚未通过真实模型校准证书验证"
	return res, nil
}
