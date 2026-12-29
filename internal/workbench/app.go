package workbench

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
	"coagents/internal/driverboot"
	"coagents/internal/engine"
	"coagents/internal/runlock"
	"coagents/internal/store"
	"coagents/internal/ui"
)

// P3d：OpenEngineApp 是 -backend engine（及库调用方）的唯一启动入口。
// 启动顺序固定为 runlock(.engine.lock) → store.Open → driverboot 发现/构造 Agent → AgentRunner → Engine →
// workbench.New；任何一步失败都按逆序清理已打开资源并返回错误，绝不回退 NoopRunner 或静默空跑。
// 本文件不调用 LocalEngine/SessionService/RecoveryService；默认不注册 Engine publisher（OnProjection
// 为 nil 时行为不变），仅当调用方显式设置 EngineAppOptions.OnProjection 时经 engine.WithPublisher 注册
// （只做非阻塞通知，禁止回调内同步调用 Engine/Backend）。恢复只走 engine.NewEngine 内部的 loadFromDisk，
// 且以 DisableAutoResumeQueued 禁止重启自动续跑旧 queued 步骤；仅干净等待未发布依赖的 initial 工作包
// 步骤可保持 queued（依赖发布前仍不准入），供重开后人工合并依赖再恢复下游。

// ErrNoUsableDriver 表示启动时没有任何可用的 agent 驱动（发现缓存为空、实例均不可用或未注入 Agent）。
// OpenEngineApp 在 len(agents)==0 时返回包装该 sentinel 的错误并列出实例状态/原因；不会创建会话或
// 回退到 NoopRunner。cmd 层据此明确非零退出。
var ErrNoUsableDriver = errors.New("workbench: no usable agent driver")

// EngineAppOptions 配置 EngineApp 启动所需的目录、证书、权限映射与测试接缝。
type EngineAppOptions struct {
	// DataRoot 是 engine 运行数据根；为空时使用 DefaultEngineDataRoot()。测试必须显式传临时目录。
	DataRoot string
	// GlobalDir 是全局配置目录（~/.coagents）；为空时使用 discovery.GlobalDir()。
	GlobalDir string
	// DriverRoot 是受管驱动目录；为空时由 driverboot.New 按 OS 用户配置目录推导。
	DriverRoot string
	// ManifestDir 是校准清单目录；为空时由 driverboot.New 使用默认位置。
	ManifestDir string
	// Manifests 是显式注入的已校准驱动证书（键为 driverID）；为空时只从 ManifestDir 加载。
	Manifests map[string]*calibration.Manifest
	// PermissionModes 是调用方显式核实的 dsh 权限 preset 映射；未声明的键不猜测默认值。
	PermissionModes map[string]string
	// MissionRef 是 session.start 使用的 mission 引用；空表示沿用 Engine 配置默认。
	MissionRef string
	// AutoScan 为 true 时启动即按「无缓存才扫描」发现驱动；false 时只读完整缓存。
	AutoScan bool
	// Workspaces 是本地控制面的初始工作区列表（同 WithWorkspaces）。
	Workspaces []string
	// Instances 是测试/嵌入接缝：非 nil 时跳过磁盘发现，直接使用该发现快照。
	Instances []discovery.Instance
	// Agents 是测试/嵌入接缝：非 nil 时跳过 driverboot.BuildAgents，直接注册这些 Agent（键为实例 ID）。
	// 真实启动（cmd 不设置）必须经 BuildAgents 校验实例/证书/argv，任何可用实例构造失败都不会静默跳过。
	Agents map[string]agent.Agent
	// OnProjection 可选：注册到 engine.WithPublisher 的投影观察者（nil 时不注册，行为不变）。回调在
	// Engine 串行 loop goroutine 内、持久化完成后执行；禁止在回调内同步调用 Engine/Backend（会死锁），
	// 只应做非阻塞通知，需要发命令时另起 goroutine。P5 的 CLI run 用它做终态等待的主通知通道。
	OnProjection func(engine.Projection)
}

// EngineApp 是 engine 后端的已打开运行时：持有 Engine、workbench Backend、Store 与数据根锁。
// 所有权：Engine/Backend/Store 的生命周期都归 EngineApp，调用方必须在退出前统一调用 Close，
// 不要单独提前 Close Store 或 Engine（Engine 后续持久化会失败）；Close 之后同 DataRoot 才可再次 Open。
type EngineApp struct {
	// Engine 是 engine 后端的串行归约引擎；生命周期归 EngineApp，请统一用 Close，不要单独提前 Close。
	Engine *engine.Engine
	// Backend 是绑定同一 Engine 的 workbench 控制面；生命周期归 EngineApp，由 Close 统一释放。
	Backend *Backend
	// Store 是 Engine 使用的正式持久化 Store；生命周期归 EngineApp，请统一用 Close，不要单独提前
	// Close（Engine 后续持久化会失败，或与 Engine.Close 的等待顺序冲突）。
	Store *store.Store

	boot   *driverboot.Boot
	agents map[string]agent.Agent
	lock   *runlock.Lock

	closeOnce sync.Once
	closeErr  error
}

// DefaultEngineDataRoot 返回 engine 后端默认运行数据根：os.UserConfigDir() 下的
// "Coagents/engine"（Windows、macOS）；Linux/类 Unix 按设计 §14.1 使用小写 "coagents/engine"。
// 只计算路径，不创建目录，也不使用 store.DataRoot() 的旧运行数据根布局。
func DefaultEngineDataRoot() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("workbench: 解析用户配置目录失败: %w", err)
	}
	base = strings.TrimSpace(base)
	if base == "" {
		return "", errors.New("workbench: 用户配置目录为空，无法确定 engine 数据根")
	}
	return filepath.Join(base, engineDataDirName(runtime.GOOS), "engine"), nil
}

// engineDataDirName 按设计 §14.1 的三端表决定运行数据根下的应用目录大小写。
func engineDataDirName(goos string) string {
	switch goos {
	case "windows", "darwin":
		return "Coagents"
	default:
		return "coagents"
	}
}

// OpenEngineApp 按 runlock → store → driverboot → AgentRunner/Engine → Backend 的顺序启动 engine 后端。
// DataRoot 默认取 DefaultEngineDataRoot()，GlobalDir 默认取 discovery.GlobalDir()；DriverRoot/ManifestDir
// 留空时由 driverboot.New 按默认规则解析。DataRoot 的 .engine.lock 由本函数持有到 Close，冲突返回
// 包装 runlock.ErrLocked 的错误（含 owner/path）且不打开 store（同一 DataRoot 第二实例被拒绝）。
// 无可用驱动返回 ErrNoUsableDriver。
// 成功后 Engine 的 loop 已启动但无自动续跑任务；AgentRunner.Gate 在返回前已注入 ScopeManager 准入门。
// Close 顺序固定为 Engine（取消并等待在飞 runner）→ ACP agents → Store → 数据根锁。
func OpenEngineApp(ctx context.Context, cfg EngineAppOptions, opts ...Option) (*EngineApp, error) {
	dataRoot := strings.TrimSpace(cfg.DataRoot)
	if dataRoot == "" {
		var err error
		dataRoot, err = DefaultEngineDataRoot()
		if err != nil {
			return nil, err
		}
	}
	dataRoot = filepath.Clean(dataRoot)

	globalDir := strings.TrimSpace(cfg.GlobalDir)
	if globalDir == "" {
		gd, err := discovery.GlobalDir()
		if err != nil {
			return nil, fmt.Errorf("workbench: 解析全局配置目录失败: %w", err)
		}
		globalDir = gd
	}
	globalDir = filepath.Clean(globalDir)

	// 1) 数据根单实例锁：失败时不打开 store；错误保留 ErrLocked 与 owner/path 诊断。
	lock, err := runlock.AcquireWithPurpose(filepath.Join(dataRoot, ".engine.lock"), "engine")
	if err != nil {
		return nil, fmt.Errorf("workbench: 获取 engine 数据根单实例锁失败（%s）: %w", dataRoot, err)
	}

	// 2) 正式 store；失败只释放锁。
	st, err := store.Open(dataRoot)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("workbench: 打开 engine 数据根 %s 失败: %w", dataRoot, err),
			cleanupEngineAppResources(nil, nil, nil, lock),
		)
	}

	// 3) 驱动 bootstrap（证书/权限映射/argv 发现与 LocalEngine 共用同一实现）。
	boot := driverboot.New(driverboot.Options{
		GlobalDir:       globalDir,
		DriverRoot:      cfg.DriverRoot,
		PermissionModes: cfg.PermissionModes,
		Manifests:       cfg.Manifests,
		ManifestDir:     cfg.ManifestDir,
	})

	// 4) 发现实例；注入快照（含非 nil 空切片）时跳过磁盘发现。
	instances := cfg.Instances
	if instances == nil {
		discovered, derr := boot.Discover(ctx, cfg.AutoScan)
		if derr != nil {
			if !cfg.AutoScan {
				// 无完整缓存且不扫描：按无可用驱动 fail-fast，列出原因与 scan/证书提示。
				mainErr := fmt.Errorf("%w: AutoScan=false 且没有完整的发现缓存，无法确定本机驱动实例（%w）\n%s",
					ErrNoUsableDriver, derr, noUsableDriverHint())
				return nil, errors.Join(mainErr, cleanupEngineAppResources(nil, nil, st, lock))
			}
			return nil, errors.Join(
				fmt.Errorf("workbench: 发现本机 agent 驱动失败: %w", derr),
				cleanupEngineAppResources(nil, nil, st, lock),
			)
		}
		instances = discovered
	}

	// 5) 构造或使用注入的 Agent；可用实例构造失败立即报错，不静默跳过。
	agents := cfg.Agents
	if agents == nil {
		built, berr := boot.BuildAgents(instances)
		if berr != nil {
			return nil, errors.Join(
				fmt.Errorf("workbench: 构造 agent 驱动失败: %w", berr),
				cleanupEngineAppResources(nil, nil, st, lock),
			)
		}
		agents = built
	}
	if len(agents) == 0 {
		return nil, errors.Join(
			noUsableDriverError(instances),
			cleanupEngineAppResources(nil, nil, st, lock),
		)
	}

	// 6) AgentRunner + 真实 Engine；显式 ScopeDir 与 LocalEngine 共享 tombstone 目录，
	//    DisableAutoResumeQueued=true 不自动执行旧 queued 步骤；干净 awaiting run 的未启动依赖 initial
	//    步骤保持 queued，依赖发布前被 canAdmit 拒绝，用户重开后手工合并依赖可继续下游。
	runner := engine.NewAgentRunner(agents)
	engineOpts := make([]engine.Option, 0, 1)
	if cfg.OnProjection != nil {
		engineOpts = append(engineOpts, engine.WithPublisher(cfg.OnProjection))
	}
	eng, err := engine.NewEngine(engine.Config{
		Store:                   st,
		Runner:                  runner,
		ScopeDir:                filepath.Join(globalDir, "scope-barriers"),
		MissionRef:              cfg.MissionRef,
		DisableAutoResumeQueued: true,
	}, engineOpts...)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("workbench: 启动 engine 失败: %w", err),
			cleanupEngineAppResources(nil, agents, st, lock),
		)
	}
	// runner 恒为 engine.NewAgentRunner(agents)（*AgentRunner）。NewEngine 已在 loadFromDisk/任何 startup 恢复
	// 调度前为其注入同一 ScopeManager 的写域准入门；此处不得在返回后再写 runner.Gate——startup runner 的
	// goroutine 可能已经启动，后置写接口字段会与 AgentRunner.Run 的无锁读取构成数据竞态。AgentRunner
	// 无 Gate 直接 fail-closed 的语义不变。

	// 7) workbench Backend：复用同一个 Engine（不二次加载），保留 P3c 的驱动预检快照。
	backendOpts := []Option{
		WithGlobalDir(globalDir),
		WithDiscovery(discoveryProjection(instances)),
		WithMissionRef(cfg.MissionRef),
		WithWorkspaces(cfg.Workspaces...),
		WithDriverBoot(boot, instances),
	}
	backendOpts = append(backendOpts, opts...)
	backend, err := New(eng, dataRoot, backendOpts...)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("workbench: 创建 engine backend 失败: %w", err),
			cleanupEngineAppResources(eng, agents, st, lock),
		)
	}

	return &EngineApp{
		Engine:  eng,
		Backend: backend,
		Store:   st,
		boot:    boot,
		agents:  agents,
		lock:    lock,
	}, nil
}

// Close 按 Engine → ACP agents → Store → 数据根锁的固定顺序释放资源，并用 errors.Join 汇总全部错误。
// Engine.Close 会取消在飞 attempts 并有限等待 runner goroutines 退出（超时返回错误）；本函数等它返回
// 后才调用 driverboot.CloseAgents，先让在飞 ACP Run 收敛，再关闭 ACP 每成员 driver 的活动会话。
// dsh.Driver 没有 Close，其子进程依赖 RunWithFacts 对 ctx 取消的进程树回收，因此同样必须先等 Engine
// 取消/等待生效。若 Engine.Close 超时返回错误，仍继续释放 CloseAgents/Store/数据根锁并 errors.Join，
// 不吞错也不跳过后续资源。
// 即使任一步失败也继续释放后续资源；重复或并发调用安全（只执行一次，返回首次关闭的汇总错误）。
// Close 不删除任何数据，完成后同一 DataRoot 可重新 OpenEngineApp。
func (a *EngineApp) Close() error {
	if a == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		a.closeErr = cleanupEngineAppResources(a.Engine, a.agents, a.Store, a.lock)
	})
	return a.closeErr
}

// cleanupEngineAppResources 按资源获取的逆序释放（Engine → agents → Store → 数据根锁）：Engine.Close
// 负责取消并等待在飞 runner，返回后才关闭 ACP drivers；nil 资源跳过，每一步错误都继续后续步骤并汇总。
func cleanupEngineAppResources(eng *engine.Engine, agents map[string]agent.Agent, st *store.Store, lock *runlock.Lock) error {
	var errs []error
	if eng != nil {
		if err := eng.Close(); err != nil {
			errs = append(errs, fmt.Errorf("workbench: 关闭 engine 失败: %w", err))
		}
	}
	if err := driverboot.CloseAgents(agents); err != nil {
		errs = append(errs, fmt.Errorf("workbench: 关闭 agent 驱动失败: %w", err))
	}
	if st != nil {
		if err := st.Close(); err != nil {
			errs = append(errs, fmt.Errorf("workbench: 关闭 store 失败: %w", err))
		}
	}
	if lock != nil {
		if err := lock.Release(); err != nil {
			errs = append(errs, fmt.Errorf("workbench: 释放 engine 数据根锁失败: %w", err))
		}
	}
	return errors.Join(errs...)
}

// noUsableDriverHint 是 ErrNoUsableDriver 的统一处置提示：重新发现 + 证书/权限映射，不猜默认值。
func noUsableDriverHint() string {
	return "请先运行 `coagents-cli scan` 重新发现本机驱动，并确认驱动校准证书（calibration）有效、" +
		"dsh 权限映射（COAGENTS_DSH_PERMISSION_MODES）已显式配置；未声明 preset 时不会猜测默认值。"
}

// noUsableDriverError 构造列出全部实例状态/原因的 ErrNoUsableDriver 包装错误。
func noUsableDriverError(instances []discovery.Instance) error {
	var b strings.Builder
	if len(instances) == 0 {
		b.WriteString("没有可用的 agent 驱动实例（发现结果为空）")
	} else {
		b.WriteString("没有可用的 agent 驱动实例（当前无法构造或未注入任何 Agent）：")
		for _, inst := range instances {
			label := inst.Label
			if label == "" {
				label = inst.ID
			}
			if label == "" {
				label = "(未命名实例)"
			}
			fmt.Fprintf(&b, "\n- %s（ID=%q driver=%q）: status=%s", label, inst.ID, inst.DriverID, inst.Status)
			reason := inst.StatusReason
			if reason == "" {
				reason = inst.Err
			}
			if reason != "" {
				fmt.Fprintf(&b, "；%s", reason)
			}
			if len(inst.Missing) > 0 {
				fmt.Fprintf(&b, "；缺少: %s", strings.Join(inst.Missing, ", "))
			}
		}
	}
	fmt.Fprintf(&b, "\n%s", noUsableDriverHint())
	return fmt.Errorf("%w: %s", ErrNoUsableDriver, b.String())
}

// discoveryProjection 把启动时的 discovery 快照映射为 ui.DiscoveryProjection：逐字段保留实例状态/
// 原因/能力/模型/缺失项，不提升 pending/broken 为 available；运行期间不刷新（Scanning/Skipped/Epoch
// 保持零值，Status 说明这是启动快照）。
func discoveryProjection(instances []discovery.Instance) ui.DiscoveryProjection {
	out := ui.DiscoveryProjection{
		Status:    fmt.Sprintf("启动时读取到 %d 个驱动实例（运行期间不自动刷新）", len(instances)),
		Instances: make([]ui.DriverInstance, 0, len(instances)),
	}
	for _, inst := range instances {
		out.Instances = append(out.Instances, ui.DriverInstance{
			ID:           inst.ID,
			Vendor:       inst.Vendor,
			DriverID:     inst.DriverID,
			Label:        inst.Label,
			Path:         inst.Path,
			Version:      inst.Version,
			Status:       inst.Status,
			StatusReason: inst.StatusReason,
			Bridge:       inst.Bridge,
			FixAction:    inst.FixAction,
			Missing:      append([]string(nil), inst.Missing...),
			Models:       append([]agent.ModelInfo(nil), inst.Models...),
			Caps:         inst.Caps,
		})
	}
	return out
}
