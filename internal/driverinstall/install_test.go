package driverinstall_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
	"coagents/internal/driverinstall"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func makePackageDir(t *testing.T, dir string, version string, entryBytes []byte) string {
	t.Helper()
	pkg := filepath.Join(dir, "pkg-"+strings.ReplaceAll(version, ".", "_"))
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "entry.bin"), entryBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	return pkg
}

func verifiedCert(t *testing.T, vers ...string) *calibration.Manifest {
	t.Helper()
	abs := filepath.Join(t.TempDir(), "entry.bin")
	ver := "1.2.3"
	if len(vers) > 0 {
		ver = vers[0]
	}
	m := &calibration.Manifest{
		Driver:             "acp-codex",
		Tool:               "codex",
		Version:            ver,
		VendorCLI:          "codex-cli 1.2.3",
		Runtime:            "go-fixture",
		OS:                 "windows",
		Arch:               "amd64",
		EntryArgv:          []string{abs},
		CapturedAt:         time.Now().UTC(),
		Digests:            map[string]string{"entry": sha256Hex([]byte("entry-fact"))},
		CertificationStage: calibration.StageRealEntryVerified,
		ModelEntitlement:   true,
		Fixtures:           []string{"manifest.json"},
		Capabilities: map[string]calibration.Capability{
			calibration.CapModelProgress: {Tested: true, Source: calibration.SourceCanary, RequestDigest: "c1", ReplyDigest: "c2", State: calibration.StateSupported},
			calibration.CapJSONStream:    {Tested: true, Source: calibration.SourceNegotiation, RequestDigest: "r1", ReplyDigest: "s1", State: calibration.StateSupported},
			calibration.CapResume:        {Tested: true, Source: calibration.SourceNegotiation, RequestDigest: "r2", ReplyDigest: "s2", State: calibration.StateSupported},
			calibration.CapOutputSchema:  {Tested: true, Source: calibration.SourceNegotiation, RequestDigest: "r3", ReplyDigest: "s3", State: calibration.StateUnsupported}, // 占位下面覆盖
		},
		Fallbacks: map[string]string{
			calibration.CapSandbox:         calibration.FallbackStop,
			calibration.CapApproval:        calibration.FallbackStop,
			calibration.CapOutputSchema:    calibration.FallbackPromptJSONRepair,
			calibration.CapIntermediateAsk: calibration.FallbackQuestionsFile,
		},
	}
	m.Capabilities[calibration.CapSandbox] = calibration.Capability{Tested: true, Source: calibration.SourceCanary, RequestDigest: "r4", ReplyDigest: "s4", State: calibration.StateUnsupported}
	m.Capabilities[calibration.CapApproval] = calibration.Capability{Tested: true, Source: calibration.SourceCanary, RequestDigest: "r5", ReplyDigest: "s5", State: calibration.StateUnsupported}
	m.Capabilities[calibration.CapOutputSchema] = calibration.Capability{Tested: true, Source: calibration.SourceCanary, RequestDigest: "r6", ReplyDigest: "s6", State: calibration.StateUnsupported}
	m.Capabilities[calibration.CapIntermediateAsk] = calibration.Capability{Tested: true, Source: calibration.SourceCanary, RequestDigest: "r7", ReplyDigest: "s7", State: calibration.StateUnsupported}
	if err := m.CertifiedAvailable(); err != nil {
		t.Fatalf("test certificate helper not CertifiedAvailable: %v", err)
	}
	return m
}

func TestOnlyVerifiedCatalogInstallable(t *testing.T) {
	root := t.TempDir()
	m := driverinstall.NewManager(root)
	ctx := context.Background()

	// 无固定版本 / 无完整性摘要 / 无真实校准证书的条目一律拒绝。
	for _, entry := range []driverinstall.CatalogEntry{
		{ID: "acp-codex", Package: "pkg", Version: "", IntegritySHA256: "aa", Cert: verifiedCert(t)},
		{ID: "acp-codex", Package: "pkg", Version: "1.2.3", IntegritySHA256: "", Cert: verifiedCert(t)},
		{ID: "acp-codex", Package: "pkg", Version: "latest", IntegritySHA256: "aa", Cert: verifiedCert(t)},
		{ID: "acp-codex", Package: "pkg", Version: "1.2.3", IntegritySHA256: "aa", Cert: nil},
		{ID: "acp-codex", Package: "pkg", Version: "1.2.3", IntegritySHA256: "aa", Cert: &calibration.Manifest{Version: "1.2.3", CertificationStage: calibration.StageProtocolOnly}},
	} {
		if _, err := m.Stage(ctx, entry, func(ctx context.Context, e driverinstall.CatalogEntry, dest string) error {
			return nil
		}); err == nil {
			t.Fatalf("unverified catalog entry accepted: %+v", entry)
		}
	}

	// 校验固定 integrity hash 与包内容不符时拒绝，且暂存不保留为候选。
	payload := []byte("real-bridge-binary")
	src := makePackageDir(t, t.TempDir(), "1.2.3", payload)
	entry := driverinstall.CatalogEntry{
		ID: "acp-codex", Package: "pkg", Version: "1.2.3",
		IntegritySHA256: mustTreeDigest(t, src), EntryRelativePath: "entry.bin",
		Cert: verifiedCert(t), RuntimeCheck: func() bool { return true },
	}
	if _, err := m.Stage(ctx, entry, driverinstall.CopyDirFetcher(src)); err != nil {
		t.Fatalf("verified catalog entry failed staging: %v", err)
	}
	badEntry := entry
	badEntry.IntegritySHA256 = sha256Hex([]byte("tampered"))
	stagedBad, err := m.Stage(ctx, badEntry, driverinstall.CopyDirFetcher(src))
	if err == nil || stagedBad.Dir != "" {
		t.Fatalf("integrity mismatch staged successfully: %+v %v", stagedBad, err)
	}
}

func TestStagingCannotRaiseToInstalledWithoutModelEntryProof(t *testing.T) {
	root := t.TempDir()
	m := driverinstall.NewManager(root)
	ctx := context.Background()
	payload := []byte("bridge-v1")
	src := makePackageDir(t, t.TempDir(), "1.2.3", payload)
	entry := driverinstall.CatalogEntry{
		ID: "acp-codex", Package: "pkg", Version: "1.2.3",
		IntegritySHA256: mustTreeDigest(t, src), EntryRelativePath: "entry.bin",
		Cert: verifiedCert(t), RuntimeCheck: func() bool { return true },
	}
	staged, err := m.Stage(ctx, entry, driverinstall.CopyDirFetcher(src))
	if err != nil {
		t.Fatal(err)
	}
	// 未提供模型证明直接 Activate 拒绝。
	if _, err := m.Activate(ctx, staged, driverinstall.ProofReceipt{}); err == nil {
		t.Fatal("activated without model proof")
	}
	// 只有握手、没有模型进度证明也拒绝。
	noModel := driverinstall.ProofReceipt{HandshakeOK: true, Version: "1.2.3", Entry: entry.EntryArgv0(), RunID: "run-x", ModelProgressObserved: false}
	if _, err := m.Activate(ctx, staged, noModel); err == nil {
		t.Fatal("activated with handshake only")
	}
	// 版本不匹配同样拒绝。
	wrongVer := noModel
	wrongVer.ModelProgressObserved = true
	wrongVer.Version = "9.9.9"
	if _, err := m.Activate(ctx, staged, wrongVer); err == nil {
		t.Fatal("activated proof for wrong version")
	}
	// 补齐证据后成功切换。
	okProof := noModel
	okProof.ModelProgressObserved = true
	okProof.Version = "1.2.3"
	okProof.RawEvidencePath = filepath.Join(t.TempDir(), "proof.json")
	if err := os.WriteFile(okProof.RawEvidencePath, []byte(`{"model":"ok"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	inst, err := m.Activate(ctx, staged, okProof)
	if err != nil {
		t.Fatalf("valid proof rejected: %v", err)
	}
	if inst.Version != "1.2.3" || inst.Dir == staged.Dir {
		t.Fatalf("unexpected installed record: %+v", inst)
	}
	active, err := m.Active("acp-codex")
	if err != nil || active.Version != "1.2.3" {
		t.Fatalf("active pointer not switched: %+v %v", active, err)
	}
	// 厂商原目录未被改动，也没有写入全局 npm 目录。
	if _, err := os.Stat(filepath.Join(src, ".coagents-managed.json")); !os.IsNotExist(err) {
		t.Fatal("source package directory modified")
	}
}

func TestAtomicActivateKeepsPreviousOnFailure(t *testing.T) {
	m := driverinstall.NewManager(t.TempDir())
	ctx := context.Background()
	mk := func(ver string, payload string) (driverinstall.StagedInstall, driverinstall.CatalogEntry) {
		src := makePackageDir(t, t.TempDir(), ver, []byte(payload))
		e := driverinstall.CatalogEntry{
			ID: "acp-codex", Package: "pkg", Version: ver,
			IntegritySHA256: mustTreeDigest(t, src), EntryRelativePath: "entry.bin",
			Cert: verifiedCert(t, ver), RuntimeCheck: func() bool { return true },
		}
		s, err := m.Stage(ctx, e, driverinstall.CopyDirFetcher(src))
		if err != nil {
			t.Fatal(err)
		}
		return s, e
	}
	proofFor := func(st driverinstall.StagedInstall, e driverinstall.CatalogEntry) driverinstall.ProofReceipt {
		p := filepath.Join(t.TempDir(), "proof.json")
		_ = os.WriteFile(p, []byte(`{"ok":1}`), 0o644)
		return driverinstall.ProofReceipt{HandshakeOK: true, ModelProgressObserved: true, Version: e.Version, Entry: e.EntryArgv0(), RunID: "r-" + e.Version, RawEvidencePath: p}
	}
	s1, e1 := mk("1.0.0", "v1")
	if _, err := m.StageAndActivate(ctx, s1, e1, proofFor(s1, e1)); err != nil {
		t.Fatalf("initial install failed: %v", err)
	}
	// 激活 v2 在落盘前失败 -> v1 仍然完整可用且 active 指针不变。
	s2, e2 := mk("2.0.0", "v2")
	m.SetHooks(driverinstall.Hooks{
		BeforeCommitActive: func() error { return errors.New("injected power loss before rename") },
	})
	if _, err := m.Activate(ctx, s2, proofFor(s2, e2)); err == nil {
		t.Fatal("activation should fail on hook error")
	}
	m.SetHooks(driverinstall.Hooks{})
	active, err := m.Active("acp-codex")
	if err != nil || active.Version != "1.0.0" {
		t.Fatalf("previous active lost after failed upgrade: %+v %v", active, err)
	}
	b, err := os.ReadFile(filepath.Join(active.Dir, "entry.bin"))
	if err != nil || string(b) != "v1" {
		t.Fatalf("previous binary damaged: %s %v", b, err)
	}
}

func TestManageOnlyOwnedVersionAndRefuseRunning(t *testing.T) {
	m := driverinstall.NewManager(t.TempDir())
	ctx := context.Background()
	// 非 Coagents 自管目录不可卸载/替换。
	external := filepath.Join(t.TempDir(), "vendor-global")
	_ = os.MkdirAll(external, 0o755)
	_ = os.WriteFile(filepath.Join(external, "entry.bin"), []byte("vendor"), 0o755)
	if err := m.UninstallVersion(ctx, "acp-codex", external); err == nil {
		t.Fatal("uninstalled non-Coagents managed directory")
	}
	if _, err := os.Stat(filepath.Join(external, "entry.bin")); err != nil {
		t.Fatal("vendor file deleted!")
	}

	src := makePackageDir(t, t.TempDir(), "1.0.0", []byte("v1"))
	e := driverinstall.CatalogEntry{ID: "acp-codex", Package: "pkg", Version: "1.0.0", IntegritySHA256: mustTreeDigest(t, src), EntryRelativePath: "entry.bin", Cert: verifiedCert(t, "1.0.0"), RuntimeCheck: func() bool { return true }}
	s, _ := m.Stage(ctx, e, driverinstall.CopyDirFetcher(src))
	proofPath := filepath.Join(t.TempDir(), "proof.json")
	_ = os.WriteFile(proofPath, []byte("{}"), 0o644)
	proof := driverinstall.ProofReceipt{HandshakeOK: true, ModelProgressObserved: true, Version: "1.0.0", Entry: "entry.bin", RunID: "r1", RawEvidencePath: proofPath}
	inst, err := m.Activate(ctx, s, proof)
	if err != nil {
		t.Fatal(err)
	}
	leaseID, err := m.AcquireLease("acp-codex", inst.Version, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	// 运行任务占用版本时，升级替换该运行版本或卸载被拒绝。
	if err := m.UninstallVersion(ctx, "acp-codex", inst.Dir); err == nil {
		t.Fatal("uninstalled version with active lease")
	}
	if err := m.ReleaseLease(leaseID); err != nil {
		t.Fatal(err)
	}
	// 卸载后重探回调收到触发且绑定保留。
	reprobed := false
	roleBinding := map[string]string{"coder": "inst-codex"}
	res, err := m.Uninstall(ctx, "acp-codex", inst.Version, func() agent.ProbeResult {
		reprobed = true
		return agent.ProbeResult{Found: false, Status: agent.AgentUninstalled}
	}, func() map[string]string { return roleBinding })
	if err != nil {
		t.Fatal(err)
	}
	if !reprobed || !res.Reprobed || !res.BindingsRetained || res.Bindings["coder"] != "inst-codex" {
		t.Fatalf("uninstall did not reprobe/keep bindings: %+v", res)
	}
}

func TestUninstallReprobesWithBindingsRetained(t *testing.T) {
	m := driverinstall.NewManager(t.TempDir())
	res, err := m.Uninstall(context.Background(), "nonexistent", "1.0.0", func() agent.ProbeResult {
		return agent.ProbeResult{Found: false, Status: agent.AgentUninstalled}
	}, func() map[string]string { return map[string]string{"reviewer": "keep-me"} })
	if err != nil {
		t.Fatal(err)
	}
	if !res.Reprobed || !res.BindingsRetained || res.Bindings["reviewer"] != "keep-me" || res.ProbeStatus != agent.AgentUninstalled {
		t.Fatalf("bad uninstall result: %+v", res)
	}
}

func TestCancelDuringModelProofIsNotSuccessOrStopProof(t *testing.T) {
	m := driverinstall.NewManager(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	src := makePackageDir(t, t.TempDir(), "1.0.0", []byte("v1"))
	e := driverinstall.CatalogEntry{ID: "acp-codex", Package: "pkg", Version: "1.0.0", IntegritySHA256: mustTreeDigest(t, src), EntryRelativePath: "entry.bin", Cert: verifiedCert(t, "1.0.0"), RuntimeCheck: func() bool { return true }}
	s, _ := m.Stage(ctx, e, driverinstall.CopyDirFetcher(src))

	// 在模型验证中取消：验证函数返回取消及未证实的 StopFacts。
	stop := agent.NewStopFacts()
	stop.Requested = true
	proof := driverinstall.ProofReceipt{
		Cancelled: true, DeliveryReceipt: true, Stop: stop, Version: "1.0.0",
	}
	_, err := m.ProveAndActivate(ctx, s, func(ctx context.Context, st driverinstall.StagedInstall) (driverinstall.ProofReceipt, error) {
		cancel()
		return proof, ctx.Err()
	})
	if err == nil {
		t.Fatal("cancelled model proof reported success")
	}
	if proof.Stop.ProvenStopped() {
		t.Fatal("test premise broken")
	}
	// 取消未证实停止时，不删除其自管暂存/版本目录，也不切换为可用候选。
	if _, statErr := os.Stat(s.Dir); os.IsNotExist(statErr) {
		t.Fatal("deleted staging with unproven stop facts")
	}
	if _, activeErr := m.Active("acp-codex"); !errors.Is(activeErr, driverinstall.ErrNoActiveVersion) {
		t.Fatalf("cancelled install became active: %v", activeErr)
	}
}

func mustTreeDigest(t *testing.T, dir string) string {
	t.Helper()
	d, err := driverinstall.TreeDigest(dir)
	if err != nil {
		t.Fatalf("TreeDigest(%s): %v", dir, err)
	}
	return d
}

func TestInstallIntegrityCertificateAndHookRegressions(t *testing.T) {
	ctx := context.Background()
	t.Run("extra or modified package files rejected despite matching entry binary", func(t *testing.T) {
		m := driverinstall.NewManager(t.TempDir())
		src := makePackageDir(t, t.TempDir(), "1.2.3", []byte("real-entry"))
		want := mustTreeDigest(t, src)
		// 复制一个内容完全相同的包，再往包里加 evil.dll：仅入口 hash 相同但整包 hash 不同必须拒绝！
		src2 := makePackageDir(t, t.TempDir(), "1.2.3", []byte("real-entry"))
		if err := os.WriteFile(filepath.Join(src2, "evil.dll"), []byte("TROJAN"), 0o755); err != nil {
			t.Fatal(err)
		}
		e := driverinstall.CatalogEntry{ID: "acp-codex", Package: "pkg", Version: "1.2.3", IntegritySHA256: want, EntryRelativePath: "entry.bin", Cert: verifiedCert(t)}
		st, err := m.Stage(ctx, e, driverinstall.CopyDirFetcher(src2))
		if err == nil {
			t.Fatal("package with extra evil.dll passed single-entry integrity")
		}
		if st.Dir != "" {
			if _, serr := os.Stat(st.Dir); !os.IsNotExist(serr) {
				t.Fatal("failed staging directory left behind")
			}
		}
		// 未改 entry.bin 但改了另一个文件内容也必须拒绝。
		src3 := makePackageDir(t, t.TempDir(), "1.2.3", []byte("real-entry"))
		_ = os.WriteFile(filepath.Join(src3, "config.json"), []byte("modified"), 0o644)
		if _, err := m.Stage(ctx, e, driverinstall.CopyDirFetcher(src3)); err == nil {
			t.Fatal("modified extra file accepted")
		}
	})

	t.Run("fixture replay and non-entitled certificates rejected", func(t *testing.T) {
		m := driverinstall.NewManager(t.TempDir())
		src := makePackageDir(t, t.TempDir(), "1.2.3", []byte("v"))
		sum := mustTreeDigest(t, src)
		for _, mut := range []func(c *calibration.Manifest){
			func(c *calibration.Manifest) { c.FixtureReplay = true },
			func(c *calibration.Manifest) { c.ModelEntitlement = false },
			func(c *calibration.Manifest) { c.Version = "2.0.0" },
		} {
			cert := verifiedCert(t)
			mut(cert)
			e := driverinstall.CatalogEntry{ID: "acp-codex", Package: "pkg", Version: "1.2.3", IntegritySHA256: sum, EntryRelativePath: "entry.bin", Cert: cert}
			if _, err := m.Stage(ctx, e, driverinstall.CopyDirFetcher(src)); err == nil {
				t.Fatalf("invalid certificate accepted in catalog: %+v", cert)
			}
		}
	})

	t.Run("hook calling manager does not deadlock and activation failure cleans ordinary staging", func(t *testing.T) {
		m := driverinstall.NewManager(t.TempDir())
		src := makePackageDir(t, t.TempDir(), "1.0.0", []byte("v1"))
		e := driverinstall.CatalogEntry{ID: "acp-codex", Package: "pkg", Version: "1.0.0", IntegritySHA256: mustTreeDigest(t, src), EntryRelativePath: "entry.bin", Cert: verifiedCert(t)}
		e.Cert = verifiedCert(t, "1.0.0")
		s, err := m.Stage(ctx, e, driverinstall.CopyDirFetcher(src))
		if err != nil {
			t.Fatal(err)
		}
		pf := filepath.Join(t.TempDir(), "p.json")
		if err := os.WriteFile(pf, []byte(`{"ok":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		proof := driverinstall.ProofReceipt{HandshakeOK: true, ModelProgressObserved: true, Version: "1.0.0", Entry: "entry.bin", RunID: "r1", RawEvidencePath: pf}

		done := make(chan error, 1)
		m.SetHooks(driverinstall.Hooks{BeforeCommitActive: func() error {
			// hook 内调用 SetHooks 与 Active 不应死锁。
			m.SetHooks(driverinstall.Hooks{})
			_, _ = m.Active("acp-codex")
			return errors.New("abort for test")
		}})
		go func() { _, err := m.Activate(ctx, s, proof); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected hook abort error")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Activate deadlocked when hook called Manager methods")
		}

		// 普通握手失败（未启动或已证实停止）时清理暂存不留候选。
		s2, _ := m.Stage(ctx, e, driverinstall.CopyDirFetcher(src))
		_, err = m.ProveAndActivate(ctx, s2, func(ctx context.Context, st driverinstall.StagedInstall) (driverinstall.ProofReceipt, error) {
			return driverinstall.ProofReceipt{HandshakeOK: false, ModelProgressObserved: false}, errors.New("handshake refused")
		})
		if err == nil {
			t.Fatal("handshake failure reported success")
		}
		if _, serr := os.Stat(s2.Dir); !os.IsNotExist(serr) {
			t.Fatalf("failed handshake staging directory was left as candidate: %s", s2.Dir)
		}
	})
}
