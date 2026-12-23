package calibration

import (
	"path/filepath"
	"testing"
	"time"
)

// validManifest 返回一份仅用于本地测试构造的、证据自洽的真实入口清单。
// 所有摘要值都是测试占位字符串，不代表任何真实模型回执。
func validManifest(t *testing.T) Manifest {
	t.Helper()
	abs := filepath.Join(t.TempDir(), "dsh.exe")
	return Manifest{
		Driver:    "dsh",
		Tool:      "deepseek-harness",
		Version:   "0.3.0-rc.4",
		VendorCLI: "0.3.0-rc.4",
		Runtime:   "node",
		OS:        "windows",
		Arch:      "amd64",
		EntryArgv: []string{abs, "--profile", "headless"},
		Digests: map[string]string{
			"entrySHA256": "sha256:entry-placeholder",
		},
		CapturedAt: time.Date(2026, 12, 23, 13, 0, 0, 0, time.UTC),
		Capabilities: map[string]Capability{
			CapJSONStream: {
				Tested:        true,
				Source:        SourceCanary,
				Profile:       "headless-json",
				RequestDigest: "sha256:req-placeholder",
				ReplyDigest:   "sha256:reply-placeholder",
				State:         StateSupported,
			},
			CapModelProgress: {
				Tested:        true,
				Source:        SourceCanary,
				Profile:       "headless-json",
				RequestDigest: "sha256:req-progress",
				ReplyDigest:   "sha256:reply-progress",
				State:         StateSupported,
			},
			CapResume: {
				Tested:        true,
				Source:        SourceCanary,
				Profile:       "headless-json",
				RequestDigest: "sha256:req-resume",
				ReplyDigest:   "sha256:reply-resume",
				State:         StateSupported,
			},
			CapOutputSchema: {
				Tested:        true,
				Source:        SourceNegotiation,
				Profile:       "headless-json",
				RequestDigest: "sha256:req-schema",
				ReplyDigest:   "sha256:reply-schema",
				State:         StateSupported,
			},
			CapIntermediateAsk: {
				Tested:        true,
				Source:        SourceNegotiation,
				Profile:       "headless-json",
				RequestDigest: "sha256:req-ask",
				ReplyDigest:   "sha256:reply-ask",
				State:         StateSupported,
			},
			CapSandbox: {
				Tested:      true,
				Source:      SourceCanary,
				Profile:     "headless-json",
				ReplyDigest: "sha256:reply-sandbox-missing",
				State:       StateUnsupported,
			},
			CapApproval: {
				Tested:        true,
				Source:        SourceNegotiation,
				Profile:       "headless-json",
				RequestDigest: "sha256:req-approval",
				ReplyDigest:   "sha256:reply-approval",
				State:         StateSupported,
			},
		},
		Fallbacks: map[string]string{
			CapSandbox: FallbackStop,
		},
		Fixtures:           []string{"initialize.json", "progress.json"},
		CertificationStage: StageRealEntryVerified,
		ModelEntitlement:   true,
	}
}

func TestManifestRequiresConcreteEntryAndVersion(t *testing.T) {
	base := validManifest(t)
	if err := base.Validate(); err != nil {
		t.Fatalf("基线合法清单应通过 Validate，却失败: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*Manifest)
	}{
		{"空 EntryArgv", func(m *Manifest) { m.EntryArgv = nil }},
		{"空入口路径", func(m *Manifest) { m.EntryArgv[0] = "   " }},
		{"相对入口路径", func(m *Manifest) { m.EntryArgv[0] = "dsh" }},
		{"裸文件名入口", func(m *Manifest) { m.EntryArgv[0] = "dsh.exe" }},
		{"空 Version", func(m *Manifest) { m.Version = "" }},
		{"Version 为 latest", func(m *Manifest) { m.Version = "latest" }},
		{"Version 为 unknown", func(m *Manifest) { m.Version = "UNKNOWN" }},
		{"空 Driver", func(m *Manifest) { m.Driver = "" }},
		{"空 Tool", func(m *Manifest) { m.Tool = "" }},
		{"空 OS", func(m *Manifest) { m.OS = "" }},
		{"空 Arch", func(m *Manifest) { m.Arch = "" }},
		{"零 CapturedAt", func(m *Manifest) { m.CapturedAt = time.Time{} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := validManifest(t)
			m.EntryArgv = append([]string(nil), base.EntryArgv...)
			tc.mutate(&m)
			if err := m.Validate(); err == nil {
				t.Fatalf("%s: Validate 未拒绝", tc.name)
			}
		})
	}
}

func TestNoStaticSourceClaimsAvailable(t *testing.T) {
	m := validManifest(t)
	m.Capabilities[CapJSONStream] = Capability{
		Tested:        true,
		Source:        SourceHelpStatic,
		Profile:       "headless-json",
		RequestDigest: "sha256:help",
		ReplyDigest:   "sha256:help-out",
		State:         StateSupported,
	}
	if err := m.Validate(); err == nil {
		t.Fatal("help-static 来源不能声明 supported，Validate 必须拒绝")
	}
	if err := m.CertifiedAvailable(); err == nil {
		t.Fatal("help-static 来源不能通过 CertifiedAvailable")
	}

	// 即使其它字段都齐全，certificationStage 为 local-format/protocol-only 也不得标 available。
	for _, stage := range []string{StageLocalFormat, StageProtocolOnly, "available"} {
		m2 := validManifest(t)
		m2.CertificationStage = stage
		if err := m2.CertifiedAvailable(); err == nil {
			t.Fatalf("阶段 %q 不得通过 CertifiedAvailable", stage)
		}
	}
}

func TestCapabilityRequiresNegotiationOrCanary(t *testing.T) {
	m := validManifest(t)
	cap0 := m.Capabilities[CapJSONStream]

	cases := []struct {
		name string
		cap  Capability
	}{
		{"help-static 不支持声明 supported", Capability{Tested: true, Source: SourceHelpStatic, RequestDigest: "r", ReplyDigest: "p", State: StateSupported}},
		{"Source 为空不支持声明 supported", Capability{Tested: true, Source: "", RequestDigest: "r", ReplyDigest: "p", State: StateSupported}},
		{"Tested=false 不能声明 supported", Capability{Tested: false, Source: SourceNegotiation, RequestDigest: "r", ReplyDigest: "p", State: StateSupported}},
		{"缺 RequestDigest", Capability{Tested: true, Source: SourceNegotiation, RequestDigest: "", ReplyDigest: "p", State: StateSupported}},
		{"缺 ReplyDigest", Capability{Tested: true, Source: SourceNegotiation, RequestDigest: "r", ReplyDigest: "", State: StateSupported}},
		{"非法 State", Capability{Tested: true, Source: SourceNegotiation, RequestDigest: "r", ReplyDigest: "p", State: "available"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mc := validManifest(t)
			mc.Capabilities[CapJSONStream] = tc.cap
			if err := mc.Validate(); err == nil {
				t.Fatalf("%s: Validate 未拒绝", tc.name)
			}
		})
	}

	// negotiation 与 canary 两种来源各自合法；Digests 为空表示未绑定入口组合，不支持 supported。
	mNeg := validManifest(t)
	neg := cap0
	neg.Source = SourceNegotiation
	mNeg.Capabilities[CapJSONStream] = neg
	if err := mNeg.Validate(); err != nil {
		t.Fatalf("negotiation 来源证据齐全应合法: %v", err)
	}
	mNoDigest := mNeg
	mNoDigest.Digests = map[string]string{}
	if err := mNoDigest.Validate(); err == nil {
		t.Fatal("Digests 为空未绑定入口组合时必须拒绝 supported")
	}

	mUnknown := validManifest(t)
	mUnknown.CertificationStage = StageProtocolOnly
	mUnknown.ModelEntitlement = false
	mUnknown.Capabilities[CapResume] = Capability{Tested: false, Source: SourceUnverified, State: StateUnknown}
	if err := mUnknown.Validate(); err != nil {
		t.Fatalf("未验证能力标 unknown 应当允许: %v", err)
	}
}

func TestUnsupportedCapabilityHasSafeFallback(t *testing.T) {
	m := validManifest(t)
	if err := m.Validate(); err != nil {
		t.Fatalf("基线含安全降级的不支持项应通过: %v", err)
	}

	cases := []struct {
		name     string
		key      string
		cap      Capability
		fallback string
	}{
		{"缺 Fallback 映射", CapOutputSchema, Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:counterexample", State: StateUnsupported}, ""},
		{"Tested=false 不能声明 unsupported", CapOutputSchema, Capability{Tested: false, Source: SourceCanary, ReplyDigest: "sha256:x", State: StateUnsupported}, FallbackPromptJSONRepair},
		{"help-static 不能证明 unsupported", CapOutputSchema, Capability{Tested: true, Source: SourceHelpStatic, ReplyDigest: "sha256:x", State: StateUnsupported}, FallbackPromptJSONRepair},
		{"缺真实反例 ReplyDigest", CapOutputSchema, Capability{Tested: true, Source: SourceCanary, ReplyDigest: "", State: StateUnsupported}, FallbackPromptJSONRepair},
		{"unverified 不能证明 unsupported", CapOutputSchema, Capability{Tested: true, Source: SourceUnverified, ReplyDigest: "sha256:x", State: StateUnsupported}, FallbackPromptJSONRepair},
		{"任意 foo 来源不能证明 unsupported", CapOutputSchema, Capability{Tested: true, Source: "foo", ReplyDigest: "sha256:x", State: StateUnsupported}, FallbackPromptJSONRepair},
		{"空 Source 不能证明 unsupported", CapOutputSchema, Capability{Tested: true, Source: "", ReplyDigest: "sha256:x", State: StateUnsupported}, FallbackPromptJSONRepair},
		{"outputSchema 降级 ignore-and-continue", CapOutputSchema, Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:x", State: StateUnsupported}, "ignore-and-continue"},
		{"resume 不能偷偷自动续跑", CapResume, Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:x", State: StateUnsupported}, "auto-resume"},
		{"resume 不能无条件 rewrite", CapResume, Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:x", State: StateUnsupported}, "rewrite"},
		{"modelOverride 降级必须 cli-default-model", CapModelOverride, Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:x", State: StateUnsupported}, "prompt-json-repair"},
		{"intermediateAsk 降级必须 questions-file", CapIntermediateAsk, Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:x", State: StateUnsupported}, "wait-for-exit-stdout"},
		{"jsonStream 降级必须 wait-for-exit-stdout", CapJSONStream, Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:x", State: StateUnsupported}, "manual-merge"},
		{"未知能力不允许 default-allow", "customCap", Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:x", State: StateUnsupported}, "default-allow"},
		{"未知能力不允许 ignore", "customCap", Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:x", State: StateUnsupported}, "ignore"},
		{"sandbox 降级 approve-all", CapSandbox, Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:x", State: StateUnsupported}, "approve-all"},
		{"sandbox 降级 default-allow", CapSandbox, Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:x", State: StateUnsupported}, "default-allow"},
		{"approval 降级 approve-all", CapApproval, Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:x", State: StateUnsupported}, "approve-all"},
		{"approval 降级 default-allow", CapApproval, Capability{Tested: true, Source: SourceNegotiation, ReplyDigest: "sha256:x", State: StateUnsupported}, "default-allow"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mc := validManifest(t)
			mc.Capabilities[tc.key] = tc.cap
			if tc.fallback == "" {
				delete(mc.Fallbacks, tc.key)
			} else {
				mc.Fallbacks[tc.key] = tc.fallback
			}
			if err := mc.Validate(); err == nil {
				t.Fatalf("%s: Validate 未拒绝", tc.name)
			}
		})
	}

	// outputSchema 的 unsupported 配 prompt-json-repair 是设计 §7.2 允许的安全降级。
	okSchema := validManifest(t)
	okSchema.Capabilities[CapOutputSchema] = Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:counterexample", State: StateUnsupported}
	okSchema.Fallbacks[CapOutputSchema] = FallbackPromptJSONRepair
	if err := okSchema.Validate(); err != nil {
		t.Fatalf("outputSchema 缺 schema 支持走 prompt-json-repair 应合法: %v", err)
	}
	// approval/sandbox 缺位必须停止或明确拒绝，不能批准放行。
	for _, key := range []string{CapSandbox, CapApproval} {
		for _, fb := range []string{FallbackStop, FallbackRefuse, "deny"} {
			okPerm := validManifest(t)
			okPerm.Capabilities[key] = Capability{Tested: true, Source: SourceNegotiation, ReplyDigest: "sha256:perm", State: StateUnsupported}
			okPerm.Fallbacks[key] = fb
			if err := okPerm.Validate(); err != nil {
				t.Fatalf("%s 降级为 %s 应合法: %v", key, fb, err)
			}
		}
	}
	// resume 缺失允许冷启动 handoff / manual-merge / 交人停止类降级。
	for _, fb := range []string{FallbackColdStartHandoff, FallbackManualMerge, FallbackStop, FallbackRefuse} {
		okResume := validManifest(t)
		okResume.Capabilities[CapResume] = Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:no-resume", State: StateUnsupported}
		okResume.Fallbacks[CapResume] = fb
		if err := okResume.Validate(); err != nil {
			t.Fatalf("resume 降级为 %s 应合法: %v", fb, err)
		}
	}
	// 未知能力键的 unsupported 若使用非批准类明确人工处理动作则允许。
	okCustom := validManifest(t)
	okCustom.Capabilities["customCap"] = Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:custom", State: StateUnsupported}
	okCustom.Fallbacks["customCap"] = "manual-handoff"
	if err := okCustom.Validate(); err != nil {
		t.Fatalf("未知能力的非批准降级应合法: %v", err)
	}
}

func TestCapabilitySelfConsistencyAndCanaryBinding(t *testing.T) {
	// StateUnknown 若 Tested=true 且 Source 为空，自相矛盾必须拒绝。
	m := validManifest(t)
	m.Capabilities[CapResume] = Capability{Tested: true, Source: "", State: StateUnknown}
	if err := m.Validate(); err == nil {
		t.Fatal("Tested=true + unknown + 空 Source 必须被 Validate 拒绝")
	}
	m2 := validManifest(t)
	m2.Capabilities[CapResume] = Capability{Tested: false, Source: SourceUnverified, State: StateUnknown}
	if err := m2.Validate(); err != nil {
		t.Fatalf("未测试的 unknown 应合法: %v", err)
	}

	// 仅有无关键 canary supported 不能支撑 ModelEntitlement=true。
	m3 := validManifest(t)
	delete(m3.Capabilities, CapModelProgress)
	if err := m3.Validate(); err == nil {
		t.Fatal("缺 modelProgress canary 证据时 ModelEntitlement=true 必须拒绝")
	}
	m4 := validManifest(t)
	mp := m4.Capabilities[CapModelProgress]
	mp.Source = SourceNegotiation
	m4.Capabilities[CapModelProgress] = mp
	if err := m4.CertifiedAvailable(); err == nil {
		t.Fatal("modelProgress 仅 negotiation 来源不能通过 CertifiedAvailable")
	}
}

func TestFixtureDoesNotProveModelEntitlement(t *testing.T) {
	m := validManifest(t)
	m.FixtureReplay = true
	if err := m.CertifiedAvailable(); err == nil {
		t.Fatal("FixtureReplay=true 时 CertifiedAvailable 必须拒绝")
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("FixtureReplay 清单本身格式合法，Validate 不应误拒: %v", err)
	}

	// ModelEntitlement=true 但没有任何 canary 模型进度/实测证据（只有静态或协商）也不能证明可用。
	noCanary := validManifest(t)
	for k, c := range noCanary.Capabilities {
		c.Source = SourceNegotiation
		noCanary.Capabilities[k] = c
	}
	if err := noCanary.CertifiedAvailable(); err == nil {
		t.Fatal("缺少真实 canary 模型证据时 ModelEntitlement 不能通过 CertifiedAvailable")
	}
}

func TestIncompleteRealEntryRefusesCertificate(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Manifest)
	}{
		{"ModelEntitlement=false", func(m *Manifest) { m.ModelEntitlement = false }},
		{"Fixtures 为空", func(m *Manifest) { m.Fixtures = nil }},
		{"jsonStream unknown 且无降级", func(m *Manifest) {
			m.Capabilities[CapJSONStream] = Capability{Tested: false, Source: SourceUnverified, State: StateUnknown}
		}},
		{"sandbox unknown 证据不全", func(m *Manifest) {
			m.Capabilities[CapSandbox] = Capability{Tested: false, Source: SourceUnverified, State: StateUnknown}
		}},
		{"resume unknown 证据不全", func(m *Manifest) {
			m.Capabilities[CapResume] = Capability{Tested: false, Source: SourceUnverified, State: StateUnknown}
		}},
		{"outputSchema unknown 证据不全", func(m *Manifest) {
			m.Capabilities[CapOutputSchema] = Capability{Tested: false, Source: SourceUnverified, State: StateUnknown}
		}},
		{"intermediateAsk unknown 证据不全", func(m *Manifest) {
			m.Capabilities[CapIntermediateAsk] = Capability{Tested: false, Source: SourceUnverified, State: StateUnknown}
		}},
		{"Validate 本身不通过", func(m *Manifest) { m.Version = "unknown" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := validManifest(t)
			tc.mutate(&m)
			if err := m.CertifiedAvailable(); err == nil {
				t.Fatalf("%s: CertifiedAvailable 未拒绝", tc.name)
			}
			if err := m.ValidateCertificate(); err == nil {
				t.Fatalf("%s: ValidateCertificate 未拒绝", tc.name)
			}
		})
	}

	// jsonStream unsupported 但有明确安全降级 + 其它真实证据齐全，可证明该入口的已知边界。
	withFallback := validManifest(t)
	withFallback.Capabilities[CapJSONStream] = Capability{Tested: true, Source: SourceCanary, ReplyDigest: "sha256:non-json", State: StateUnsupported}
	withFallback.Fallbacks[CapJSONStream] = FallbackWaitForExitStdout
	if err := withFallback.CertifiedAvailable(); err != nil {
		t.Fatalf("jsonStream 有真实反例及安全降级不应被误拒: %v", err)
	}
}
