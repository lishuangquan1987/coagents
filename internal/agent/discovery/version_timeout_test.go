package discovery_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/discovery"
)

// TestDefaultVersionTimeoutAllowsSlowDSHProbe 锁定真实扫描回归：DSH 探针需连续跑三次 CLI，
// 与多个 ACP 握手并发时可能超过旧 8s 默认预算而被误标 broken；默认预算必须容纳 9s 的慢探针。
func TestDefaultVersionTimeoutAllowsSlowDSHProbe(t *testing.T) {
	dir := t.TempDir()
	prober := discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
		select {
		case <-time.After(9 * time.Second):
			return agent.ProbeResult{
				Found: true, Path: path, Version: "0.4.0-alpha.1",
				RuntimeOK: true, HandshakeOK: true, Status: agent.AgentAvailable,
				Entries: []agent.EntryInfo{{Kind: "cli", Version: "0.4.0-alpha.1", Exec: path, Required: true, Compatible: true}},
			}, nil
		case <-ctx.Done():
			return agent.ProbeResult{}, ctx.Err()
		}
	})
	s := discovery.NewScanner(discovery.Options{
		GlobalDir: dir,
		Candidates: []discovery.Candidate{{
			ID: "dsh-slow", Vendor: "dsh", DriverID: "dsh-native", Path: "C:/fake/dsh.cmd", Source: "path",
		}},
		Prober: prober,
	})
	rep, err := s.Scan(context.Background(), false)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(rep.Instances) != 1 {
		t.Fatalf("instances=%d want 1: %+v", len(rep.Instances), rep.Instances)
	}
	inst := rep.Instances[0]
	if inst.Status == agent.AgentBroken || strings.Contains(inst.StatusReason, "探测超时") {
		t.Fatalf("9s slow probe must not be misclassified as timeout/broken under default version timeout: %+v", inst)
	}
	if inst.Status != agent.AgentPendingDriver {
		t.Fatalf("without certificate slow probe should stay pending-driver, got status=%s reason=%s", inst.Status, inst.StatusReason)
	}
	if inst.Version != "0.4.0-alpha.1" {
		t.Fatalf("slow probe version lost: %q", inst.Version)
	}
}

// TestVendorProbeBudgetDefaults 锁定按厂商预算：DSH 整次 75s、批默认 80s，其它厂商保持 20s。
func TestVendorProbeBudgetDefaults(t *testing.T) {
	if discovery.DSHVersionTimeout < 75*time.Second {
		t.Fatalf("DSHVersionTimeout=%s want >= 75s (15+30+30)", discovery.DSHVersionTimeout)
	}
	if discovery.BatchTimeout < discovery.DSHVersionTimeout {
		t.Fatalf("BatchTimeout=%s must cover DSHVersionTimeout=%s", discovery.BatchTimeout, discovery.DSHVersionTimeout)
	}
	if discovery.VersionTimeout != 20*time.Second {
		t.Fatalf("non-DSH VersionTimeout=%s want 20s (unchanged)", discovery.VersionTimeout)
	}
	if got := discovery.VendorVersionTimeout("dsh"); got != discovery.DSHVersionTimeout {
		t.Fatalf("VendorVersionTimeout(dsh)=%s want %s", got, discovery.DSHVersionTimeout)
	}
	if got := discovery.VendorVersionTimeout("codex"); got != discovery.VersionTimeout {
		t.Fatalf("VendorVersionTimeout(codex)=%s want %s", got, discovery.VersionTimeout)
	}
	if got := discovery.VendorProbeTimeout("dsh"); got < discovery.DSHVersionTimeout+time.Second {
		t.Fatalf("VendorProbeTimeout(dsh)=%s must cover whole probe + slack", got)
	}
	if got := discovery.VendorProbeTimeout("codex"); got < discovery.VersionTimeout+time.Second {
		t.Fatalf("VendorProbeTimeout(codex)=%s must cover whole probe + slack", got)
	}
}

// TestPerVendorVersionTimeout 证明 probeOne 按候选 vendor 取预算（不是所有厂商共用同一超时）：
// dsh 300ms 内 120ms 慢探针完成→pending-driver；codex 50ms 预算下 120ms 探针超时→broken。
func TestPerVendorVersionTimeout(t *testing.T) {
	prober := discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
		select {
		case <-time.After(120 * time.Millisecond):
			return agent.ProbeResult{
				Found: true, Path: path, Version: "0.4.0-alpha.1",
				RuntimeOK: true, HandshakeOK: true, Status: agent.AgentAvailable,
				Entries: []agent.EntryInfo{{Kind: "cli", Version: "0.4.0-alpha.1", Exec: path, Required: true, Compatible: true}},
			}, nil
		case <-ctx.Done():
			return agent.ProbeResult{}, ctx.Err()
		}
	})
	s := discovery.NewScanner(discovery.Options{
		GlobalDir: t.TempDir(),
		Candidates: []discovery.Candidate{
			{ID: "dsh-slow", Vendor: "dsh", DriverID: "dsh-native", Path: "C:/fake/dsh.cmd", Source: "path"},
			{ID: "codex-short", Vendor: "codex", DriverID: "acp-codex", Path: "C:/fake/codex.exe", Source: "path"},
		},
		Prober: prober,
		VendorVersionTimeouts: map[string]time.Duration{
			"dsh":   300 * time.Millisecond,
			"codex": 50 * time.Millisecond,
		},
		BatchTimeout: 2 * time.Second,
	})
	rep, err := s.Scan(context.Background(), false)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	byID := map[string]discovery.Instance{}
	for _, inst := range rep.Instances {
		byID[inst.ID] = inst
	}
	dsh, codex := byID["dsh-slow"], byID["codex-short"]
	if dsh.Status == agent.AgentBroken || dsh.Status != agent.AgentPendingDriver || dsh.Version != "0.4.0-alpha.1" {
		t.Fatalf("dsh 300ms 预算内 120ms 探针应 pending-driver 且保留版本: %+v", dsh)
	}
	if codex.Status != agent.AgentBroken {
		t.Fatalf("codex 50ms 预算下 120ms 探针应 broken: %+v", codex)
	}
	if !strings.Contains(codex.StatusReason, "超时") && !strings.Contains(codex.StatusReason, "deadline") {
		t.Fatalf("codex broken 原因应表明超时: %q", codex.StatusReason)
	}
}
