package driverboot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
)

func TestProbeCandidateDSHStaysPendingWithoutCert(t *testing.T) {
	stub := writeDSHStub(t, t.TempDir(), testDSHVersion)
	boot := New(Options{GlobalDir: t.TempDir(), PermissionModes: map[string]string{"read-only": "ro"}})
	res, err := boot.ProbeCandidate(context.Background(), "dsh", "dsh-native", stub)
	if err != nil {
		t.Fatalf("ProbeCandidate: %v", err)
	}
	if res.Status == agent.AgentAvailable || res.Status != agent.AgentPendingDriver {
		t.Fatalf("dsh without cert status = %q, want pending-driver (not available)", res.Status)
	}
	if res.RuntimeOK {
		t.Fatalf("dsh without cert must not be runnable: runtime=%v", res.RuntimeOK)
	}
	if !res.Found || res.Version != testDSHVersion {
		t.Fatalf("fake dsh entry not observed as expected: %+v", res)
	}
}

func TestProbeCandidateDSHUsesOnlyMatchingCert(t *testing.T) {
	stub := writeDSHStub(t, t.TempDir(), testDSHVersion)
	cert := testCert(t, "dsh", stub, testDSHVersion)
	boot := New(Options{
		GlobalDir:       t.TempDir(),
		PermissionModes: map[string]string{"read-only": "ro"},
		Manifests:       map[string]*calibration.Manifest{"dsh-native": cert},
	})
	res, err := boot.ProbeCandidate(context.Background(), "dsh", "dsh-native", stub)
	if err != nil {
		t.Fatalf("ProbeCandidate: %v", err)
	}
	if res.Status != agent.AgentAvailable || !res.RuntimeOK || !res.HandshakeOK {
		t.Fatalf("dsh with matching cert should be available: %+v", res)
	}

	other := writeDSHStub(t, t.TempDir(), testDSHVersion)
	res2, err := boot.ProbeCandidate(context.Background(), "dsh", "dsh-native", other)
	if err != nil {
		t.Fatalf("ProbeCandidate(other entry): %v", err)
	}
	if res2.Status == agent.AgentAvailable {
		t.Fatalf("cert for another entry must not make this entry available: %+v", res2)
	}
}

func TestProbeCandidateACPNeverClaimsAvailableWithoutHandshake(t *testing.T) {
	bin := newACPBin(t)
	cli := writeVersionStub(t, filepath.Join(bin, "fixture-cli"), "fixture-cli 1.2.3")
	bridge := writeVersionStub(t, filepath.Join(bin, "fixture-acp"), "fixture-bridge 4.5.6")
	t.Setenv("PATH", probePATH(bin))
	t.Setenv("COAGENTS_ACP_COMMAND", "")

	boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir()})
	res, err := boot.ProbeCandidate(context.Background(), "fixture", "acp-fixture", cli)
	if err != nil {
		t.Fatalf("ProbeCandidate(ACP): %v", err)
	}
	if res.Status == agent.AgentAvailable || res.Status != agent.AgentPendingDriver {
		t.Fatalf("ACP probe must never claim available without handshake: status=%q", res.Status)
	}
	if res.HandshakeOK {
		t.Fatalf("ACP probe must keep HandshakeOK=false until a real handshake/calibration exists")
	}
	if !res.Found || !res.RuntimeOK || res.Version != "fixture-cli 1.2.3" {
		t.Fatalf("ACP CLI probe facts: %+v", res)
	}
	var acpEntry *agent.EntryInfo
	for i := range res.Entries {
		if res.Entries[i].Kind == "acp" {
			acpEntry = &res.Entries[i]
			break
		}
	}
	if acpEntry == nil || !acpEntry.Compatible || acpEntry.Version != "fixture-bridge 4.5.6" {
		t.Fatalf("ACP bridge entry facts: %+v (bridge path %s)", res.Entries, bridge)
	}
	if !strings.Contains(res.Err, "尚未通过真实模型校准证书验证") {
		t.Fatalf("ACP probe must explain missing calibration, got %q", res.Err)
	}

	// 找不到桥接时仍为 pending-driver，且不伪造可用入口。
	t.Setenv("PATH", probePATH(""))
	res2, err := boot.ProbeCandidate(context.Background(), "fixture", "acp-fixture", cli)
	if err != nil {
		t.Fatalf("ProbeCandidate(ACP missing bridge): %v", err)
	}
	if res2.Status != agent.AgentPendingDriver || res2.RuntimeOK {
		t.Fatalf("missing bridge must stay pending: %+v", res2)
	}
	if !strings.Contains(res2.Err, "missing acp bridge") {
		t.Fatalf("missing bridge error = %q", res2.Err)
	}

	// 假 CLI 不存在时归为 uninstalled，不能标 available。
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	res3, err := boot.ProbeCandidate(context.Background(), "fixture", "acp-fixture", missing)
	if err != nil {
		t.Fatalf("ProbeCandidate(ACP uninstalled): %v", err)
	}
	if res3.Status != agent.AgentUninstalled || res3.HandshakeOK {
		t.Fatalf("missing CLI should be uninstalled: %+v", res3)
	}

	if _, statErr := os.Stat(bridge); statErr != nil {
		t.Fatalf("bridge fixture vanished: %v", statErr)
	}
}

func TestProbeCandidateReasonixBuiltinACP(t *testing.T) {
	bin := newACPBin(t)
	cli := writeReasonixStub(t, bin, "1.38.11")
	t.Setenv("PATH", probePATH(bin))
	t.Setenv("COAGENTS_ACP_COMMAND", "")

	boot := New(Options{GlobalDir: t.TempDir(), DriverRoot: t.TempDir()})
	res, err := boot.ProbeCandidate(context.Background(), "reasonix", "acp-reasonix", cli)
	if err != nil {
		t.Fatalf("ProbeCandidate(reasonix built-in): %v", err)
	}
	if res.Status != agent.AgentPendingDriver || res.HandshakeOK || !res.RuntimeOK {
		t.Fatalf("built-in reasonix acp must be pending-driver until calibration: %+v", res)
	}
	if !res.Found || !strings.Contains(res.Version, "1.38.11") {
		t.Fatalf("reasonix CLI version facts: %+v", res)
	}
	var acpEntry *agent.EntryInfo
	for i := range res.Entries {
		if res.Entries[i].Kind == "acp" {
			acpEntry = &res.Entries[i]
			break
		}
	}
	if acpEntry == nil || !acpEntry.Required || !acpEntry.Compatible || !strings.Contains(acpEntry.Exec, "acp") ||
		!strings.Contains(acpEntry.Version, "1.38.11") {
		t.Fatalf("built-in ACP entry facts: %+v", res.Entries)
	}
	if !strings.Contains(res.Err, "内置 ACP 入口") || !strings.Contains(res.Err, "尚未通过真实模型校准证书验证") {
		t.Fatalf("built-in ACP probe must explain missing calibration, got %q", res.Err)
	}
	if strings.Contains(res.Err, "missing acp bridge") {
		t.Fatalf("built-in ACP must not be reported as a missing bridge: %q", res.Err)
	}

	// 没有 acp 子命令的未知 CLI 即使放在 reasonix 候选位置也不能被当内置入口；
	// 它没有 .cmd 后缀帮助匹配，但 ProbeCandidate 仍按 --version 探测。
	plain := writeVersionStub(t, filepath.Join(t.TempDir(), "plain-cli"), "plain-cli 1.0.0")
	res2, err := boot.ProbeCandidate(context.Background(), "reasonix", "acp-reasonix", plain)
	if err != nil {
		t.Fatalf("ProbeCandidate(reasonix without builtin): %v", err)
	}
	if res2.RuntimeOK || !strings.Contains(res2.Err, "missing acp bridge") {
		t.Fatalf("CLI without ACP subcommand must not be accepted as built-in bridge: %+v", res2)
	}
}
