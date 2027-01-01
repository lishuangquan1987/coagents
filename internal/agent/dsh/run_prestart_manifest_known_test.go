package dsh

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
)

// certifiedTestManifest 返回一份仅用于本地测试的证书清单：证据字段自洽、可通过 Validate 与
// CertifiedAvailable，所有摘要都是占位字符串，不代表任何真实模型回执（与 calibration 包测试夹具同形）。
func certifiedTestManifest(exe string) calibration.Manifest {
	return calibration.Manifest{
		Driver:     "dsh",
		Tool:       "deepseek-harness",
		Version:    "0.3.0-rc.4",
		VendorCLI:  "0.3.0-rc.4",
		Runtime:    "node",
		OS:         "windows",
		Arch:       "amd64",
		EntryArgv:  []string{exe},
		Digests:    map[string]string{"entrySHA256": "sha256:entry-placeholder"},
		CapturedAt: time.Date(2026, 12, 23, 13, 0, 0, 0, time.UTC),
		Capabilities: map[string]calibration.Capability{
			calibration.CapJSONStream: {
				Tested: true, Source: calibration.SourceCanary, Profile: "headless-json",
				RequestDigest: "sha256:req-json", ReplyDigest: "sha256:reply-json", State: calibration.StateSupported,
			},
			calibration.CapModelProgress: {
				Tested: true, Source: calibration.SourceCanary, Profile: "headless-json",
				RequestDigest: "sha256:req-progress", ReplyDigest: "sha256:reply-progress", State: calibration.StateSupported,
			},
			calibration.CapResume: {
				Tested: true, Source: calibration.SourceCanary, Profile: "headless-json",
				RequestDigest: "sha256:req-resume", ReplyDigest: "sha256:reply-resume", State: calibration.StateSupported,
			},
			calibration.CapOutputSchema: {
				Tested: true, Source: calibration.SourceNegotiation, Profile: "headless-json",
				RequestDigest: "sha256:req-schema", ReplyDigest: "sha256:reply-schema", State: calibration.StateSupported,
			},
			calibration.CapIntermediateAsk: {
				Tested: true, Source: calibration.SourceNegotiation, Profile: "headless-json",
				RequestDigest: "sha256:req-ask", ReplyDigest: "sha256:reply-ask", State: calibration.StateSupported,
			},
			calibration.CapSandbox: {
				Tested: true, Source: calibration.SourceCanary, Profile: "headless-json",
				ReplyDigest: "sha256:reply-sandbox-missing", State: calibration.StateUnsupported,
			},
			calibration.CapApproval: {
				Tested: true, Source: calibration.SourceNegotiation, Profile: "headless-json",
				RequestDigest: "sha256:req-approval", ReplyDigest: "sha256:reply-approval", State: calibration.StateSupported,
			},
		},
		Fallbacks:          map[string]string{calibration.CapSandbox: calibration.FallbackStop},
		Fixtures:           []string{"initialize.json", "progress.json"},
		CertificationStage: calibration.StageRealEntryVerified,
		ModelEntitlement:   true,
	}
}

func assertPrestartManifestFailure(t *testing.T, exe, rec string, m calibration.Manifest) agent.Result {
	t.Helper()
	res, _, err := NewDriver(Config{EntryPath: exe, VerifiedManifest: &m}).RunWithFacts(context.Background(), agent.Request{
		Cwd: t.TempDir(), Prompt: "x", Approval: "never",
	}, nil)
	if err == nil && res.Err == nil {
		t.Fatalf("清单校验失败必须返回错误: res=%+v", res)
	}
	if !res.KnownNoWrites {
		t.Fatalf("模型进程启动前的清单校验失败必须证明零任务写入: res=%+v err=%v", res, err)
	}
	if runs := runArgvCalls(t, rec); len(runs) != 0 {
		t.Fatalf("清单校验失败不得启动 headless 模型进程: %q", runs)
	}
	return res
}

// TestRunWithFactsPrestartCertifiedManifestFailuresReportKnownNoWrites 覆盖 R104 可选 O-1：即使清单通过
// Validate，EntryArgv[0]/实测 Version/PatchDigest 不匹配或 CertifiedAvailable 未通过，均发生在 cmd.Start 之前，
// 必须保持 KnownNoWrites=true 且不启动任何 headless 模型进程。
func TestRunWithFactsPrestartCertifiedManifestFailuresReportKnownNoWrites(t *testing.T) {
	exe := fakeCLIPath(t)
	env := newFakeEnv(t, "")
	applyEnv(t, env)
	rec := env["COAGENTS_FAKE_DSH_RECORD"]

	t.Run("entry_argv_mismatch", func(t *testing.T) {
		m := certifiedTestManifest(exe)
		m.EntryArgv = []string{filepath.Join(t.TempDir(), "other-dsh-entry.exe")}
		res := assertPrestartManifestFailure(t, exe, rec, m)
		if !errors.Is(res.Err, ErrManifestMismatch) {
			t.Fatalf("EntryArgv 不匹配应返回 ErrManifestMismatch: %v", res.Err)
		}
	})

	t.Run("version_mismatch", func(t *testing.T) {
		m := certifiedTestManifest(exe)
		m.Version = "9.9.9"
		res := assertPrestartManifestFailure(t, exe, rec, m)
		if !strings.Contains(res.Err.Error(), "Version") && !strings.Contains(res.Err.Error(), "broken") {
			t.Fatalf("版本不匹配应指出 Version 或 broken: %v", res.Err)
		}
	})

	t.Run("patch_digest_mismatch", func(t *testing.T) {
		patch := filepath.Join(t.TempDir(), "provider-overlay.yml")
		if err := os.WriteFile(patch, []byte("providers:\n  y:\n    apiKeyEnv: TEST_KEY\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		m := certifiedTestManifest(exe)
		m.EntryArgv = []string{exe, "--patch", patch}
		m.Digests["dshPatchSHA256"] = "sha256:" + strings.Repeat("0", 64)
		// 带 --patch 的固定参数若直接探测会被 fakecli 视为 broken；先以无清单只读 Probe 预热缓存，
		// 再注入证书，使 Run 不重新探测而直接走到 Version/PatchDigest 启动前复核分支。
		d := NewDriver(Config{EntryPath: exe})
		if _, perr := d.Probe(context.Background(), agent.ProbeRequest{Path: exe}); perr != nil {
			t.Fatalf("预热只读 Probe 失败: %v", perr)
		}
		d.cfg.VerifiedManifest = &m
		res, _, err := d.RunWithFacts(context.Background(), agent.Request{
			Cwd: t.TempDir(), Prompt: "x", Approval: "never",
		}, nil)
		if err == nil && res.Err == nil {
			t.Fatalf("--patch 摘要不匹配必须失败: res=%+v", res)
		}
		if !res.KnownNoWrites {
			t.Fatalf("PatchDigest 启动前校验失败必须证明零任务写入: res=%+v err=%v", res, err)
		}
		if res.Err == nil || !errors.Is(res.Err, ErrManifestMismatch) || !strings.Contains(res.Err.Error(), "dshPatchSHA256") {
			t.Fatalf("--patch overlay 摘要不匹配应返回 ErrManifestMismatch 并指出 dshPatchSHA256: res=%+v err=%v", res, err)
		}
		if runs := runArgvCalls(t, rec); len(runs) != 0 {
			t.Fatalf("PatchDigest 校验失败不得启动 headless 模型进程: %q", runs)
		}
	})

	t.Run("certified_available_failure", func(t *testing.T) {
		m := certifiedTestManifest(exe)
		m.CertificationStage = calibration.StageProtocolOnly
		m.ModelEntitlement = false
		res := assertPrestartManifestFailure(t, exe, rec, m)
		if !strings.Contains(res.Err.Error(), "CertifiedAvailable") {
			t.Fatalf("未认证清单应指出 CertifiedAvailable: %v", res.Err)
		}
	})
}
