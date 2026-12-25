// Package driverboot 承载 LocalEngine 与 Engine 共用的真实驱动 bootstrap：
// 校准证书加载与入口匹配、只读探测、dsh 权限 preset 映射、ACP 桥接 argv 发现、
// Agent 构造与冻结会话的成员绑定解析/复核。
//
// 依赖方向只向下（agent/*、driverinstall、roles），不依赖 ui/engine/workbench；
// 两条运行路径必须共用这里的证书/argv/权限语义，避免规则漂移。
package driverboot

import (
	"context"
	"os"
	"path/filepath"

	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
)

// Options 配置驱动 bootstrap 的目录、显式权限 preset 映射与校准证书来源。
type Options struct {
	// GlobalDir 是全局配置目录（~/.coagents）；留空时取 discovery.GlobalDir()，失败回退 <Temp>/.coagents。
	GlobalDir string
	// DriverRoot 是 Coagents 受管驱动目录（driverinstall.Manager root）；留空时按 OS 数据目录推导。
	DriverRoot string
	// PermissionModes 是调用方已核实存在的 dsh 沙箱 preset 显式映射；未声明绝不猜测。
	PermissionModes map[string]string
	// Manifests 是已通过校准的驱动证书（键为 driverID，如 "dsh-native"）。
	Manifests map[string]*calibration.Manifest
	// ManifestDir 指定校准清单目录（加载根 manifest.json 与一级子目录 manifest.json，不递归更深层）；
	// 留空时同时检查 <GlobalDir>/calibration 与 ~/.coagents/calibration。
	ManifestDir string
}

// Boot 是一次驱动 bootstrap 的不可变快照（目录、证书、权限映射构造后只读），可被多个 goroutine 并发读取。
// 证书只在构造时读入内存：之后磁盘上新增、删除或替换证书不会被实时感知（P3 启动快照限制）。
type Boot struct {
	globalDir       string
	driverRoot      string
	certs           map[string]*calibration.Manifest
	permissionModes map[string]string
}

// New 解析默认目录并加载当前已存在且 CertifiedAvailable 的校准证书；不生成或改写任何证书文件。
func New(opts Options) *Boot {
	globalDir := opts.GlobalDir
	if globalDir == "" {
		if d, err := discovery.GlobalDir(); err == nil {
			globalDir = d
		} else {
			globalDir = filepath.Join(os.TempDir(), ".coagents")
		}
	}
	driverRoot := opts.DriverRoot
	if driverRoot == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			base = os.TempDir()
		}
		driverRoot = filepath.Join(base, "Coagents", "drivers")
	}
	return &Boot{
		globalDir:       globalDir,
		driverRoot:      driverRoot,
		certs:           loadCalibrationManifests(opts.Manifests, opts.ManifestDir, globalDir),
		permissionModes: copyPermissionModes(opts.PermissionModes),
	}
}

// GlobalDir 返回解析后的全局配置目录。
func (b *Boot) GlobalDir() string { return b.globalDir }

// DriverRoot 返回解析后的受管驱动目录。
func (b *Boot) DriverRoot() string { return b.driverRoot }

// CertFor 返回 driverID 对应的校准证书，但只接受与该入口路径一致的证书；
// 其他入口的证书绝不冒用（entryPath 为空时沿用既有语义只按 driverID 查）。
func (b *Boot) CertFor(driverID, entryPath string) *calibration.Manifest {
	m := b.certs[driverID]
	if m == nil {
		return nil
	}
	if len(m.EntryArgv) == 0 || m.EntryArgv[0] == "" {
		return nil
	}
	// 只把与目标入口路径一致的证书传给驱动；其他入口的证书绝不冒用。
	if entryPath != "" && !sameFilePath(m.EntryArgv[0], entryPath) {
		return nil
	}
	return m
}

// PermissionModes 返回调用方显式授权映射的副本（空值已过滤）；修改返回值不影响 Boot。
func (b *Boot) PermissionModes() map[string]string {
	return copyPermissionModes(b.permissionModes)
}

func copyPermissionModes(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

// Scanner 返回使用本 Boot 证书与默认探针的发现扫描器；prober 非 nil 时按调用方注入（测试/调用方接缝）。
func (b *Boot) Scanner(cands []discovery.Candidate, prober discovery.Prober) *discovery.Scanner {
	if prober == nil {
		prober = discovery.ProberFunc(b.ProbeCandidate)
	}
	certs := make(map[string]*calibration.Manifest, len(b.certs))
	for k, m := range b.certs {
		certs[k] = m
	}
	return discovery.NewScanner(discovery.Options{
		GlobalDir:  b.globalDir,
		Candidates: cands,
		Prober:     prober,
		Certs:      certs,
	})
}

// Discover 按启动规则读取驱动实例：autoScan=true 先收集候选再走 StartupScan（有效完整缓存直接使用，
// 否则真实扫描）；autoScan=false 只读完整缓存，不收集候选、不触发扫描。
// 无完整缓存且不扫描时返回错误与空实例，由调用方给出明确原因。
// 已知不处理：启动时抓取的 discovery 快照在运行期间不自动刷新（rescan 未接线）；
// 外部修改 agents.json/缓存或安装状态变化不会实时感知。
func (b *Boot) Discover(ctx context.Context, autoScan bool) ([]discovery.Instance, error) {
	if autoScan {
		cands, _ := discovery.CollectCandidates(ctx, discovery.DefaultSourceOptions())
		rep, err := b.Scanner(cands, nil).StartupScan(ctx)
		if err != nil {
			return nil, err
		}
		return rep.Instances, nil
	}
	cf, err := b.Scanner(nil, nil).LoadCache()
	if err != nil {
		return nil, err
	}
	return cf.Instances, nil
}
