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
