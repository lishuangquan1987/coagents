package driverboot

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"coagents/internal/agent"
	"coagents/internal/agent/acp"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
	"coagents/internal/agent/dsh"
)

// factsAgent 是 P3 可选事实能力的结构契约：Run 同时返回本轮保守停止事实。
// 这里用本地接口断言而不 import 具体命名，保持 driverboot 仅依赖 agent 叶子契约。
type factsAgent interface {
	RunWithFacts(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, agent.StopFacts, error)
}

var (
	_ agent.Agent = (*acpInstanceAgent)(nil)
	_ factsAgent  = (*acpInstanceAgent)(nil)
)

// BuildAgents 为 discovery 快照中每个 available 实例构造 Agent；key 为实例 ID（即 AgentRunner 的查找键）。
// 仅 available 实例进入结果；任何 available 实例无法构造都立即返回带实例 ID/原因的 error，不静默跳过或换厂商。
func (b *Boot) BuildAgents(instances []discovery.Instance) (map[string]agent.Agent, error) {
	agents := make(map[string]agent.Agent)
	for _, inst := range instances {
		if inst.Status != agent.AgentAvailable {
			continue
		}
		if inst.ID == "" {
			return nil, fmt.Errorf("driverboot: available 实例缺少 ID（driver=%q path=%q），拒绝构造驱动", inst.DriverID, inst.Path)
		}
		switch {
		case inst.DriverID == dsh.Name:
			cert := b.CertFor(dsh.Name, inst.Path)
			if cert == nil {
				return nil, fmt.Errorf("driverboot: 实例 %s（%s）缺少与该入口匹配的有效校准证书（entry=%s），拒绝构造驱动", inst.ID, inst.Label, inst.Path)
			}
			agents[inst.ID] = dsh.NewDriver(dsh.Config{
				EntryPath:          inst.Path,
				PermissionModes:    b.PermissionModes(),
				VerifiedManifest:   cert,
				ReadOnlyOutboxRoot: true,
			})
		case strings.HasPrefix(inst.DriverID, "acp-"):
			argv, source := b.ACPCommandForInstance(inst, instances)
			if len(argv) == 0 {
				return nil, fmt.Errorf("driverboot: 实例 %s（%s）未配置驱动 %s 的 ACP 桥接启动命令（source=%s；检查 COAGENTS_ACP_COMMAND/instance.Bridge/受管 active/PATH），拒绝构造驱动", inst.ID, inst.Label, inst.DriverID, source)
			}
			cert := b.CertFor(inst.DriverID, argv[0])
			if cert == nil {
				return nil, fmt.Errorf("driverboot: 实例 %s（%s）缺少与 ACP 入口匹配的有效校准证书（driver=%s，entry=%s，source=%s），拒绝构造驱动", inst.ID, inst.Label, inst.DriverID, argv[0], source)
			}
			ag := newACPInstanceAgent(inst, argv)
			// 证书确认 CapSandbox supported 才允许入口经 session/set_mode 强制沙箱；
			// 运行时仍会在本次会话核对 modes 并在 prompt 前完成 set_mode。
			ag.modeSandbox = manifestCapabilitySupported(cert, calibration.CapSandbox)
			// 仅当 acp-claude + CapSandbox + CapClaudeRestricted 均为 supported 时，
			// ACPConfigFor 才启用 Claude restricted 并读取既有 provider env（值不落日志）。
			cfg, cfgErr := ACPConfigFor(inst.DriverID, argv, ag.modeSandbox, cert)
			if cfgErr != nil {
				return nil, fmt.Errorf("driverboot: 实例 %s（%s）构造 ACP 驱动配置失败: %w", inst.ID, inst.Label, cfgErr)
			}
			if cfg.ClaudeRestricted {
				// Engine/M3 的只读角色采用逐次白名单 edit 批准（cwd 仍为仓库根以保留仓库读取）；
				// 仅 Claude restricted 具备真实受限证据，其它 ACP 驱动不开放该通道。LocalEngine
				// 不经过 BuildAgents 的 acpInstanceAgent，保持默认（不传 Owns/不收集 outbox）。
				cfg.ReadOnlyOutboxRoot = true
			}
			ag.driverConfig = cfg
			agents[inst.ID] = ag
		default:
			return nil, fmt.Errorf("driverboot: available 实例 %s（%s）的驱动种类 %q 不受支持，拒绝构造驱动", inst.ID, inst.Label, inst.DriverID)
		}
	}
	return agents, nil
}

// acpInstanceAgent 是一个 ACP discovery 实例的 Agent。acp.Driver 的 runMu/active/lastCancel
// 都是单值，不能跨成员共享；因此按 MemberID 持有独立 *acp.Driver，RunWithFacts 在 Run 前绑定
// 请求的 session/cwd、Run 后取回该成员 driver 的 LastStopFacts，避免跨成员串扰。
// 每个 member 得到不同 driver 指针是硬要求；同一 member 的多次 Run 仍由 driver 自身串行化。
type acpInstanceAgent struct {
	inst discovery.Instance
	argv []string
	// modeSandbox 仅来自与该入口匹配的已认证清单 CapSandbox=supported；默认 false。
	modeSandbox bool
	// driverConfig 由 BuildAgents 通过 ACPConfigFor 按证书构造（含可选 ClaudeRestricted/provider env）；
	// 仅测试直接 newACPInstanceAgent 时可零值，driverFor 回退到 Command+ModeSandbox。
	driverConfig acp.Config

	mu      sync.Mutex
	drivers map[agent.MemberID]*acp.Driver
	// closed 由 Close 在 mu 内置 true；此后 driverFor/RunWithFacts 明确拒绝，绝不再新建或运行驱动。
	closed bool

	// closeOne 是测试接缝：nil 时直接调用 *acp.Driver.Close；仅用于观测逐成员关闭行为。
	closeOne  func(*acp.Driver) error
	closeOnce sync.Once
	closeErr  error
}

func newACPInstanceAgent(inst discovery.Instance, argv []string) *acpInstanceAgent {
	return &acpInstanceAgent{
		inst:    inst,
		argv:    append([]string(nil), argv...),
		drivers: make(map[agent.MemberID]*acp.Driver),
	}
}

// Name 返回实例的驱动种类 ID（发现实例为空时退回 "acp"）。
func (a *acpInstanceAgent) Name() string {
	if a.inst.DriverID != "" {
		return a.inst.DriverID
	}
	return "acp"
}

// driverFor 为 member 懒创建独立 driver；与 LocalEngine 一致只传 Command，
// HostPolicy/Approval/RequestApproval 保持零值，不静默扩大 ACP 权限面。
// Close 之后返回明确错误且不新建 driver（closed 与 drivers 同受 mu 保护）。
func (a *acpInstanceAgent) driverFor(member agent.MemberID) (*acp.Driver, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, fmt.Errorf("driverboot: ACP 实例 %s（%s）已关闭，拒绝为 member %s 新建/获取驱动", a.inst.ID, a.inst.Label, member)
	}
	if d := a.drivers[member]; d != nil {
		return d, nil
	}
	cfg := a.driverConfig
	if len(cfg.Command) == 0 {
		cfg = acp.Config{Command: append([]string(nil), a.argv...), ModeSandbox: a.modeSandbox}
	} else {
		cfg.Command = append([]string(nil), cfg.Command...)
		if cfg.ClaudeProviderEnv != nil {
			env := make(map[string]string, len(cfg.ClaudeProviderEnv))
			for k, v := range cfg.ClaudeProviderEnv {
				env[k] = v
			}
			cfg.ClaudeProviderEnv = env
		}
	}
	d := acp.NewDriver(cfg)
	a.drivers[member] = d
	return d, nil
}

// RunWithFacts 按成员取独立 driver：先 BindSession(req.SessionID, req.Cwd)（与
// LocalEngine.startRun 的 resume 绑定一致），Run 后立即取该 driver 的 LastStopFacts。
// Close 之后入口即被 driverFor 拒绝并返回错误，不创建任何 *acp.Driver、不调用旧 driver。
func (a *acpInstanceAgent) RunWithFacts(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, agent.StopFacts, error) {
	d, err := a.driverFor(agent.MemberID(req.MemberID))
	if err != nil {
		return agent.Result{}, agent.StopFacts{}, err
	}
	if req.SessionID != "" {
		d.BindSession(req.SessionID, req.Cwd)
	}
	res, err := d.Run(ctx, req, ev)
	facts := d.LastStopFacts()
	return res, facts, err
}

// Run 实现 agent.Agent：委托 RunWithFacts 并丢弃事实（AgentRunner 优先使用 FactsAgent 路径）。
func (a *acpInstanceAgent) Run(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	res, _, err := a.RunWithFacts(ctx, req, ev)
	return res, err
}

// Close 先在 mu 内置 closed=true（此后 driverFor/RunWithFacts 明确拒绝且不新建驱动），再快照并关闭
// 该实例下所有按成员懒创建的 *acp.Driver，汇总各 driver 的错误。重复或并发调用安全且最多执行一次
// （sync.Once 已执行后的重复 Close 直接返回首次汇总错误）；nil 接收者安全返回 nil。
// 生产装配由 Engine.Close 取消并等待在飞 runner 退出后再调用本函数；若绕过该顺序在 Run 进行中并发
// Close，已开始 Run 的 driver 会被 Close 拆除活动会话，而新的 Run 入口一律被 closed 拒绝。
func (a *acpInstanceAgent) Close() error {
	if a == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		a.mu.Lock()
		a.closed = true
		members := make([]agent.MemberID, 0, len(a.drivers))
		for member, d := range a.drivers {
			if d != nil {
				members = append(members, member)
			}
		}
		sort.Slice(members, func(i, j int) bool { return members[i] < members[j] })
		drivers := make([]*acp.Driver, len(members))
		for i, member := range members {
			drivers[i] = a.drivers[member]
		}
		a.mu.Unlock()

		var errs []error
		for i, member := range members {
			closeOne := a.closeOne
			if closeOne == nil {
				closeOne = func(d *acp.Driver) error { return d.Close() }
			}
			if err := closeOne(drivers[i]); err != nil {
				errs = append(errs, fmt.Errorf("driverboot: 关闭 ACP 驱动失败（实例=%s member=%s）: %w", a.inst.ID, member, err))
			}
		}
		a.closeErr = errors.Join(errs...)
	})
	return a.closeErr
}

// closer 是可由 CloseAgents 回收的 Agent 关闭能力；当前只有按成员持有 *acp.Driver 的
// acpInstanceAgent 实现。dsh.Driver 等没有 Close 的 Agent 被跳过，不臆造关闭语义。
// 外部 Agent 若实现 Close() error，须自行保证幂等/并发安全：每次 CloseAgents 调用都会调用其 Close。
type closer interface {
	Close() error
}

// CloseAgents 遍历 agents，对实现 Close() error 的 Agent（ACP 实例包装）关闭其所有按成员创建的
// *acp.Driver 并汇总错误（errors.Join）；nil map/值安全。内置 acpInstanceAgent 的关闭幂等且并发安全；
// 外部实现 Close() error 的 Agent 须自行幂等——每次调用 CloseAgents 都会调用其 Close。
// 没有 Close 的 Agent（dsh 及普通 Agent）被跳过，不臆造关闭语义。
// 调用方须先停止 Engine 的 loop（Engine.Close），再调用本函数，确保没有新的 Run 正在创建驱动。
func CloseAgents(agents map[string]agent.Agent) error {
	ids := make([]string, 0, len(agents))
	for id := range agents {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var errs []error
	for _, id := range ids {
		ag := agents[id]
		if ag == nil {
			continue
		}
		c, ok := ag.(closer)
		if !ok {
			continue
		}
		if err := c.Close(); err != nil {
			errs = append(errs, fmt.Errorf("driverboot: 关闭 agent %s 失败: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// manifestCapabilitySupported 只认可已测试且 state=supported 的证书能力；
// unknown/unsupported 或缺失一律返回 false，不能用来开启运行时能力。
func manifestCapabilitySupported(m *calibration.Manifest, key string) bool {
	if m == nil {
		return false
	}
	c, ok := m.Capabilities[key]
	return ok && c.Tested && c.State == calibration.StateSupported
}
