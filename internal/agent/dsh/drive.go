// Package dsh 实现 DeepSeek Harness 原生 --profile headless CLI 驱动。
//
// 能力判据遵循 docs/design.md §5.1.3、§7.1–7.3、§7.5、§8.2：
//   - Probe 只执行 --version 与 --help / --profile headless --help，绝不启动模型任务或读取认证文件；
//     help 可读只说明已安装入口命令面兼容，缺真实模型校准证书（CertifiedAvailable）时状态为 pending-driver。
//   - 不猜未声明的参数：--model、--output-schema、--sandbox 均不发送；结构化输出按 §7.2 降级到提示词要求。
//   - 权限 preset 名因机器配置而异，绝不猜测；PermissionModes 中的非空映射视为调用方显式授权的
//     preset 名（Config.PermissionModes 注释），未声明沙箱映射时一律拒绝运行沙箱受限请求。
//   - Prompt 通过 stdin（task 参数 "-"）传入，避免 Windows .cmd %* / commander flag 解析导致注入或截断。
//   - 会话过期只认 resume 运行中、非零退出且顶层 error 帧 code 为受信会话不存在错误码
//     （默认 session_not_found / session_expired，可用 Config.SessionNotFoundCodes 增补），绝不从自然语言猜测。
//     已知事实：0.3.0-rc.4 对未知 session 实际输出 {"type":"error","message":"session \"...\" does not exist..."}
//     （无顶层 code，exit 1）；为避免从英文散文误判导致错误自动冷启重放写请求，默认不自动冷启、交用户处理（§8.2 fail-safe）。
package dsh

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
)

// Name 是注册到 discovery 与 Engine 的稳定驱动 ID。
const Name = "dsh-native"

var (
	// ErrModelOverrideUnsupported 表示入口不支持按轮覆盖模型且请求显式指定了模型。
	ErrModelOverrideUnsupported = errors.New("dsh: model override is not supported by this entry")
	// ErrUnsupportedSandbox 表示无法保证请求要求的沙箱权限策略。
	ErrUnsupportedSandbox = errors.New("dsh: required sandbox policy is not verified")
	// ErrApprovalUnsupported 表示 headless 入口无交互审批通道而请求要求 ask。
	ErrApprovalUnsupported = errors.New("dsh: interactive approval is not supported in headless mode")
	// ErrResumeUnsupported 表示入口或校准清单不支持按 session-id 续跑。
	ErrResumeUnsupported = errors.New("dsh: resume is not supported by this entry")
	// ErrManifestMismatch 表示校准清单与当前探测/运行入口组合不一致。
	ErrManifestMismatch = errors.New("dsh: calibration manifest does not match this entry")
)

// Config 配置入口定位、显式权限 preset 映射与校准清单。
type Config struct {
	// EntryPath 是 dsh 可执行入口路径；为空时回退到 PATH 上的 dsh。
	EntryPath string
	// PermissionModes 显式声明沙箱策略（如 read-only、workspace-write）到
	// --permission-mode preset 名的映射。调用方把 preset 名放入此表即表示已核实
	// 该 preset 在用户机器配置中存在且权限语义与沙箱策略相符；未声明的键绝不猜测。
	PermissionModes map[string]string
	// ReadOnlyOutboxRoot 让只读步骤以成员 outbox 目录作为 DSH 进程的会话工作目录，
	// 并使用显式映射的 workspace-write preset：DSH 的沙箱工作根因此只剩该成员 outbox，
	// 仓库仍是只读的，但 read-only 角色可以交付 spec/plan/review 等 outbox 文件。
	// 仅应给会收集/校验 outbox 的 Engine/M3 装配（driverboot.BuildAgents）开启；LocalEngine
	// 不传 Role.Owns、也不收集 outbox，必须保持 false（沿用原只读行为）。
	// 开启时 read-only 与 workspace-write 两个 preset 都必须显式配置（前者满足角色绑定校验，
	// 后者是实际传给 DSH 的 preset）；每次运行逐层拒绝重解析点并精确校验 outbox 目录，
	// 未配置或路径异常时拒绝运行，不回退到无约束写入。
	ReadOnlyOutboxRoot bool
	// VerifiedManifest 是任务 2 的校准清单。只有同时通过 Validate、
	// CertifiedAvailable 且 EntryArgv[0]、Version 与本入口一致时，Probe 才给 available。
	// 非 nil 但未通过 CertifiedAvailable 的清单会阻止 Run 执行模型任务。
	VerifiedManifest *calibration.Manifest
	// SessionNotFoundCodes 可增补受信的「会话不存在/已过期」结构化错误码（映射到 true 生效）。
	// 默认受信码为 session_not_found、session_expired；只匹配 error 帧顶层 code，从不匹配文本。
	SessionNotFoundCodes map[string]bool
}

// Driver 通过 DeepSeek Harness 原生 headless CLI 执行单轮任务。
// 缓存的 Probe 能力/版本仅按规范化入口路径记录，不持有跨任务运行态。
type Driver struct {
	cfg Config

	mu           sync.Mutex
	probeByEntry map[string]cachedProbe
}

type cachedProbe struct {
	caps    agent.Caps
	version string
	found   bool
	broken  bool
}

// New 返回使用默认配置的 Driver。
func New() *Driver { return NewDriver(Config{}) }

// NewDriver 返回按 cfg 配置的 Driver，并复制 PermissionModes 防止调用方后续修改。
func NewDriver(cfg Config) *Driver {
	cp := cfg
	if cfg.PermissionModes != nil {
		cp.PermissionModes = make(map[string]string, len(cfg.PermissionModes))
		for k, v := range cfg.PermissionModes {
			cp.PermissionModes[k] = v
		}
	}
	if cfg.SessionNotFoundCodes != nil {
		cp.SessionNotFoundCodes = make(map[string]bool, len(cfg.SessionNotFoundCodes))
		for k, v := range cfg.SessionNotFoundCodes {
			cp.SessionNotFoundCodes[k] = v
		}
	}
	return &Driver{cfg: cp, probeByEntry: make(map[string]cachedProbe)}
}

// Name 返回 "dsh-native"。
func (d *Driver) Name() string { return Name }

func (d *Driver) rememberProbe(entry string, p agent.ProbeResult) {
	cp := cachedProbe{caps: p.Caps, version: p.Version, found: p.Found, broken: p.Status == agent.AgentBroken}
	key := canonicalPath(entry)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.probeByEntry[key] = cp
}

func (d *Driver) cachedProbeFor(entry string) (cachedProbe, bool) {
	key := canonicalPath(entry)
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.probeByEntry[key]
	return c, ok
}

// resolveEntry 按显式请求路径 > 配置路径 > 校准清单入口 > PATH 顺序定位 CLI。
func (d *Driver) resolveEntry(candidates ...string) string {
	for _, c := range candidates {
		if strings.TrimSpace(c) != "" {
			return c
		}
	}
	if d.cfg.EntryPath != "" {
		return d.cfg.EntryPath
	}
	if d.cfg.VerifiedManifest != nil && len(d.cfg.VerifiedManifest.EntryArgv) > 0 && d.cfg.VerifiedManifest.EntryArgv[0] != "" {
		return d.cfg.VerifiedManifest.EntryArgv[0]
	}
	if p, err := exec.LookPath("dsh"); err == nil {
		return p
	}
	return "dsh"
}

func canonicalPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if resolved, err := exec.LookPath(p); err == nil {
		if abs, err := filepath.Abs(resolved); err == nil {
			p = abs
		} else {
			p = resolved
		}
	}
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

func sameEntry(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	return canonicalPath(a) == canonicalPath(b)
}

// manifestFixedArgs 返回校准清单中绑定在可执行文件后的固定参数（如 --profile headless）。
func manifestFixedArgs(m *calibration.Manifest) []string {
	if m == nil || len(m.EntryArgv) <= 1 {
		return nil
	}
	return append([]string(nil), m.EntryArgv[1:]...)
}

// verifyManifestPatchDigest 在运行前复核 EntryArgv 中 --patch 指向的 overlay 字节仍与清单的
// dshPatchSHA256 一致：清单不能只绑定一个可变的外部 provider 配置文件。发现改动立即拒绝运行。
func verifyManifestPatchDigest(m *calibration.Manifest) error {
	if m == nil {
		return nil
	}
	fixed := manifestFixedArgs(m)
	patchArgs := 0
	for i := 0; i < len(fixed); i++ {
		if fixed[i] != "--patch" {
			continue
		}
		patchArgs++
		if i+1 >= len(fixed) {
			return fmt.Errorf("%w: EntryArgv 的 --patch 缺少文件路径", ErrManifestMismatch)
		}
		patchPath := fixed[i+1]
		want := strings.TrimSpace(m.Digests["dshPatchSHA256"])
		if want == "" {
			return fmt.Errorf("%w: EntryArgv 含 --patch 但清单缺少 dshPatchSHA256，无法绑定 overlay", ErrManifestMismatch)
		}
		data, err := os.ReadFile(patchPath)
		if err != nil {
			return fmt.Errorf("%w: 读取 dsh provider overlay %s 失败: %v", ErrManifestMismatch, patchPath, err)
		}
		sum := sha256.Sum256(data)
		got := "sha256:" + hex.EncodeToString(sum[:])
		if !strings.EqualFold(got, want) {
			return fmt.Errorf("%w: dsh provider overlay %s 的 sha256 与清单 dshPatchSHA256 不一致（文件在认证后被改动？）", ErrManifestMismatch, patchPath)
		}
		i++
	}
	if patchArgs > 1 {
		return fmt.Errorf("%w: EntryArgv 含多个 --patch；本清单只绑定一个 provider overlay", ErrManifestMismatch)
	}
	return nil
}

func envForChild() []string { return os.Environ() }

var (
	_ agent.Agent      = (*Driver)(nil)
	_ agent.Discoverer = (*Driver)(nil)
)
