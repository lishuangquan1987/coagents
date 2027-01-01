package dsh

import (
	"context"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/discovery"
)

// TestProbeColdHeadlessHelpBeyondLegacy15sTimeout 覆盖 Round98 O-5：fresh 冷启动
// `--profile headless --help` 曾耗时约 10.7s，接近旧统一 15s probeTimeout；把可运行入口误标 broken
// 后 Driver 会缓存 broken 并拒绝 Run。修复把 help/headless help 上界拆为 30s（version 仍 15s），
// 直探/Run 路径（ctx 无 deadline）可实际获得该上界。用 testdata/fakecli 的 headless help 延迟 15.5s
// 跨过旧 15s 边界：旧实现 timeout→Broken；新实现应完成 help 校验并判为未校准 pending-driver、两个入口 Compatible。
func TestProbeColdHeadlessHelpBeyondLegacy15sTimeout(t *testing.T) {
	exe := fakeCLIPath(t)
	env := newFakeEnv(t, "")
	env["COAGENTS_FAKE_DSH_HEADLESS_HELP_DELAY"] = "15500ms"
	applyEnv(t, env)

	d := NewDriver(Config{EntryPath: exe})
	start := time.Now()
	p, err := d.Probe(context.Background(), agent.ProbeRequest{Path: exe})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Probe 应通过 Status 报告结果而非返回 error: %v", err)
	}
	if elapsed < 15*time.Second {
		t.Fatalf("测试前置：headless help 延迟必须跨过旧 15s 边界，实际 elapsed=%s", elapsed)
	}
	if p.Status == agent.AgentBroken {
		t.Fatalf("冷启动 headless help 约 10.7s 级（这里模拟 %s）不得被标 broken: status=%s err=%q", elapsed, p.Status, p.Err)
	}
	if strings.Contains(p.Err, "headless --help 失败") {
		t.Fatalf("headless help 不应超时失败: %q", p.Err)
	}
	if !p.Found || p.Version != "0.3.0-rc.4" || !p.HandshakeOK {
		t.Fatalf("Probe 应完成版本与 help 握手: %+v", p)
	}
	if len(p.Entries) == 0 {
		t.Fatal("Probe 应返回 cli/native-dsh 入口")
	}
	for _, e := range p.Entries {
		if !e.Compatible || len(e.Missing) != 0 {
			t.Fatalf("入口应兼容且无必需缺失: %+v", e)
		}
	}
}

// TestDiscoveryStartupScanSlowHeadlessHelp 覆盖真实桌面启动路径：Round103 起 discovery 按厂商给预算——
// DSH 默认 DSHVersionTimeout=75s 包住整个 Probe（BatchTimeout=80s），其它厂商仍 VersionTimeout=20s。
// 20.5s 慢 headless help 越过旧 discovery 20s 外层总上限（也越过旧 probe 15s 边界）：旧 discovery+旧 probe
// 在 15s 内层超时、仅旧 discovery 在 20s 外层“探测超时”，均 broken；新实现经真实默认 StartupScan 应完成
// help 校验并判未校准 pending-driver。
func TestDiscoveryStartupScanSlowHeadlessHelp(t *testing.T) {
	exe := fakeCLIPath(t)
	env := newFakeEnv(t, "")
	env["COAGENTS_FAKE_DSH_HEADLESS_HELP_DELAY"] = "20500ms"
	applyEnv(t, env)

	var got agent.ProbeResult
	var probeErr error
	s := discovery.NewScanner(discovery.Options{
		GlobalDir: t.TempDir(),
		Candidates: []discovery.Candidate{{
			ID: "dsh-cold-scan", Vendor: "dsh", DriverID: "dsh-native", Path: exe, Source: "path",
		}},
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			got, probeErr = NewDriver(Config{EntryPath: exe}).Probe(ctx, agent.ProbeRequest{Path: exe})
			return got, probeErr
		}),
	})
	start := time.Now()
	rep, err := s.StartupScan(context.Background())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("StartupScan: %v", err)
	}
	if elapsed < 20*time.Second {
		t.Fatalf("测试前置：headless help 延迟必须跨过旧 discovery 20s 外层上限，实际 elapsed=%s", elapsed)
	}
	if len(rep.Instances) != 1 {
		t.Fatalf("instances=%d want 1: %+v", len(rep.Instances), rep.Instances)
	}
	inst := rep.Instances[0]
	if inst.Status == agent.AgentBroken || strings.Contains(inst.StatusReason, "探测超时") {
		t.Fatalf("默认启动扫描 20.5s 慢 help 不得被误标 broken/超时: status=%s reason=%q probeErr=%v", inst.Status, inst.StatusReason, probeErr)
	}
	if inst.Status != agent.AgentPendingDriver {
		t.Fatalf("未校准入口应保持 pending-driver, got status=%s reason=%s", inst.Status, inst.StatusReason)
	}
	if probeErr != nil || got.Status == agent.AgentBroken || !got.HandshakeOK || got.Version != "0.3.0-rc.4" {
		t.Fatalf("Probe 应完成版本/help 握手: err=%v got=%+v", probeErr, got)
	}
	if inst.Version != "0.3.0-rc.4" {
		t.Fatalf("扫描实例应保留版本: %q", inst.Version)
	}
}
