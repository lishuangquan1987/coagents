package dsh

import (
	"testing"
	"time"

	"coagents/internal/agent/discovery"
)

// TestDiscoveryDSHBudgetCoversDSHProbeTimeouts 锁定 discovery 与 dsh 的跨包预算一致：
// DSH 整次探针 75s 必须不小于 version 15s + help 30s + headless help 30s；默认批预算需覆盖整次探针。
func TestDiscoveryDSHBudgetCoversDSHProbeTimeouts(t *testing.T) {
	want := probeVersionTimeout + 2*probeHelpTimeout
	if discovery.DSHVersionTimeout < want {
		t.Fatalf("discovery.DSHVersionTimeout=%s < dsh 最坏探针 %s", discovery.DSHVersionTimeout, want)
	}
	if discovery.BatchTimeout < discovery.DSHVersionTimeout {
		t.Fatalf("discovery.BatchTimeout=%s < DSHVersionTimeout=%s", discovery.BatchTimeout, discovery.DSHVersionTimeout)
	}
	if got := discovery.VendorVersionTimeout("dsh"); got != discovery.DSHVersionTimeout {
		t.Fatalf("VendorVersionTimeout(dsh)=%s want %s", got, discovery.DSHVersionTimeout)
	}
	if got := discovery.VendorProbeTimeout("dsh"); got < discovery.DSHVersionTimeout+time.Second {
		t.Fatalf("VendorProbeTimeout(dsh)=%s 未覆盖整次探针+收尾余量", got)
	}
	if got := discovery.VendorVersionTimeout("codex"); got != discovery.VersionTimeout {
		t.Fatalf("非 DSH 厂商预算应保持 VersionTimeout=%s，got %s", discovery.VersionTimeout, got)
	}
}
