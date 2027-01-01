package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/outboxroot"
)

// ErrSandboxUnsupported 表示角色要求的沙箱策略无法映射到已协商的 ACP 入口沙箱能力。
var ErrSandboxUnsupported = errors.New("acp: sandbox policy cannot be enforced by entry")

// ErrApprovalUnsupported 表示 ACP 运行与交互审批不能安全组合：ACP 的
// session/request_permission 批准由入口按自身语义执行，无法把批准后的工具调用约束在
// 冻结沙箱或 WritableRoots 内（实测 Codex 批准后可在 read-only/工作区根之外写文件）。
// 且真实 Codex 在 empty/unrestricted（与 ModeSandbox 无关）以及 ModeSandbox 的 full/empty/
// unrestricted 下会落到 auto_review/never 模式，不调用审批回调就执行工具（实测写出 probe.txt）。
// 因此所有 ACP Run 中 effective approval=ask 都在启动会话前拒绝。
var ErrApprovalUnsupported = errors.New("acp: interactive approval cannot be bounded to the frozen sandbox")

// Config 配置共享 ACP Driver。
type Config struct {
	Command          []string
	Env              []string
	HostPolicy       agent.HostPolicy
	ApprovalPolicy   agent.ApprovalPolicy
	RequestApproval  RequestApprovalFunc
	MCPServers       []map[string]any
	HandshakeTimeout time.Duration
	// ModeSandbox 表示校准证书已确认该入口可用 ACP 会话模式强制沙箱。
	// true 时 Run 在 session/new|load 后、session/prompt 前用 session/set_mode 选择精确模式，
	// 找不到精确模式或 set_mode 失败都在发送 prompt 前按 ErrSandboxUnsupported 拒绝。
	ModeSandbox bool
	// ClaudeRestricted 开启 Claude ACP 的 opt-in restricted 会话约定：
	// session/new|load 的 _meta.claudeCode.options 强制 allowDangerouslySkipPermissions=false、
	// extraArgs.restricted=null（SDK 生成 --restricted），并可携带 ClaudeProviderEnv。
	// 该模式下只接受 read-only/workspace-write 两种沙箱，分别映射到 vendor 的 default/acceptEdits；
	// full/unrestricted/empty 在启动子进程前拒绝。默认 false，不改变既有精确模式映射。
	ClaudeRestricted bool
	// ClaudeProviderEnv 仅在 ClaudeRestricted=true 时经 _meta.claudeCode.options.env 传给适配器
	// （restricted 忽略 user/project/local settings，provider 配置需另行提供）。值不得写入日志或事件。
	ClaudeProviderEnv map[string]string
	// ReadOnlyOutboxRoot 仅 driverboot.BuildAgents（Engine/M3）在 ClaudeRestricted 时开启：
	// read-only 角色仍以仓库为 cwd（可读仓库），但仅对写入自有成员 outbox 白名单文件的
	// session/request_permission（单次 edit，file_path/locations 全部命中白名单）自动选 allow_once；
	// 其它权限请求仍拒绝，Approval=ask 仍在 wire 前拒绝。LocalEngine 不开启（不传 Owns/不收集 outbox）。
	ReadOnlyOutboxRoot bool
	// TraceFrame 可选接收原始 JSON-RPC 帧（direction 为 "stdin"/"stdout"），供 calibrate 采集
	// real-entry 证据；默认 nil，生产不设。回调可能从读/写 goroutine 并发调用，须自行同步；
	// raw 仅回调期间有效，持久化前必须复制并脱敏（session/new、session/load 的 _meta 可能含 provider env）。
	TraceFrame func(direction string, raw []byte)
}

// runSession 是一次独立运行的全部可变状态；每次 Run/Handshake 各自持有实例，互不共享进程字段。
type runSession struct {
	cmd        *exec.Cmd
	client     *Client
	host       *Host
	cancel     context.CancelFunc
	procDone   chan struct{}
	stderrTail *boundedBuffer
	reaped     atomic.Bool
	started    bool
}

// Driver 是共享 ACP 驱动（实现 agent.Agent）。
// Caps 仅来自 initialize 协商与实际会话配置项；不用一个大布尔值替代各项能力。
type Driver struct {
	cfg Config

	runMu sync.Mutex // 同实例 Run 串行执行，避免入口侧会话互踩

	mu         sync.Mutex
	caps       agent.Caps
	active     *runSession
	sessions   map[string]string // sessionID -> canonical cwd
	lastCancel agent.StopFacts
}

// NewDriver 创建 ACP 驱动。
func NewDriver(cfg Config) *Driver {
	return &Driver{
		cfg:        cfg,
		sessions:   make(map[string]string),
		lastCancel: agent.NewStopFacts(),
	}
}

// Name 返回驱动名。
func (d *Driver) Name() string { return "acp" }

// CommandLine 返回入口实际 argv 的副本。
func (d *Driver) CommandLine() []string { return append([]string(nil), d.cfg.Command...) }

// Caps 返回最近一次协商得到的能力。
func (d *Driver) Caps() agent.Caps {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.caps
}

// LastStopFacts 返回最近一次取消或运行记录的停止事实。
func (d *Driver) LastStopFacts() agent.StopFacts {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastCancel
}

func (d *Driver) setLastStopFacts(f agent.StopFacts) {
	d.mu.Lock()
	d.lastCancel = f
	d.mu.Unlock()
}

func (d *Driver) setActive(s *runSession) {
	d.mu.Lock()
	d.active = s
	d.mu.Unlock()
}

// BindSession 记录 session 与原 cwd 的绑定（供续跑前核验 cwd 一致）。
func (d *Driver) BindSession(sessionID, cwd string) {
	if sessionID == "" || cwd == "" {
		return
	}
	abs, err := canonicalPath(cwd)
	if err != nil {
		return
	}
	d.mu.Lock()
	d.sessions[sessionID] = abs
	d.mu.Unlock()
}

func (d *Driver) lookupSessionCwd(sessionID string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.sessions[sessionID]
	return c, ok
}

func sameCwd(a, b string) bool {
	return strings.TrimRight(a, string(filepath.Separator)) == strings.TrimRight(b, string(filepath.Separator))
}

// Close 回收当前仍在运行的活动会话。
func (d *Driver) Close() error {
	d.mu.Lock()
	s := d.active
	d.mu.Unlock()
	if s != nil {
		s.teardown()
	}
	return nil
}

func waitTimeout(done <-chan struct{}, timeout time.Duration) bool {
	if done == nil {
		return false
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// gateContext 是一次运行内传给宿主 Host 的准入门上下文（来自 Engine 注入的 Request）。
type gateContext struct {
	gate   agent.AdmitGate
	runID  string
	intent string
	member string
	frozen agent.GatePermission
	// repoIdentity 沿 Request.RepoIdentity 透传给宿主逐工具门（见 gate.go 说明）。
	repoIdentity string
}

// startSession 启动一个 ACP 入口子进程与独立 JSON-RPC Client，并挂接本轮专属 Host。
// 所有 procDone 与回收逻辑只闭包捕获本次局部变量，绝不跨会话操作其它 Run 的进程。
func (d *Driver) startSession(ctx context.Context, cwd string, policy agent.HostPolicy, apprPol agent.ApprovalPolicy, gc gateContext, allowPermission func(json.RawMessage) bool) (*runSession, error) {
	if len(d.cfg.Command) == 0 || strings.TrimSpace(d.cfg.Command[0]) == "" {
		return nil, errors.New("acp command is empty")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	procCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, d.cfg.Command[0], d.cfg.Command[1:]...)
	cmd.Dir = cwd
	if len(d.cfg.Env) > 0 {
		cmd.Env = d.cfg.Env
	}
	configureACPCommand(cmd)
	cmd.Cancel = func() error { return killOwnedTree(cmd) }
	cmd.WaitDelay = 5 * time.Second

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}

	sess := &runSession{
		cmd:        cmd,
		cancel:     cancel,
		procDone:   make(chan struct{}),
		stderrTail: &boundedBuffer{limit: 64 * 1024},
	}
	sess.host = NewHost(HostConfig{
		Policy:            policy,
		ApprovalPolicy:    apprPol,
		RequestApproval:   d.cfg.RequestApproval,
		AllowPermission:   allowPermission,
		MaxTerminalOutput: 1 << 20,
		Cwd:               cwd,
		Gate:              gc.gate,
		RunID:             gc.runID,
		IntentID:          gc.intent,
		Member:            gc.member,
		RepoIdentity:      gc.repoIdentity,
		Frozen:            gc.frozen,
	})

	if err := cmd.Start(); err != nil {
		cancel()
		sess.host.Close()
		return nil, fmt.Errorf("start acp entry: %w", err)
	}
	sess.started = true

	go func(out io.Reader, tail *boundedBuffer) {
		_, _ = io.Copy(tail, out)
	}(stderr, sess.stderrTail)

	localDone := sess.procDone
	go func(localCmd *exec.Cmd, s *runSession, done chan struct{}) {
		_ = localCmd.Wait()
		s.reaped.Store(true)
		close(done)
	}(cmd, sess, localDone)

	cli := NewClient(stdout, stdin)
	cli.SetCloser(stdin)
	cli.SetRequestHandler(sess.host.Handle)
	if d.cfg.TraceFrame != nil {
		cli.SetTrace(d.cfg.TraceFrame)
	}
	cli.SetOnExit(func(err error) {
		// 对端断流时清理本会话宿主打开的终端子进程。
		sess.host.Close()
	})
	sess.client = cli
	return sess, nil
}

// teardown 回收本会话子进程与连接；只有真实观察到已启动进程退出时才返回 true。
func (s *runSession) teardown() bool {
	if s == nil {
		return false
	}
	if s.client != nil {
		_ = s.client.Close()
	}
	if s.host != nil {
		s.host.Close()
	}
	if !s.started || s.cmd == nil || s.procDone == nil {
		return false
	}
	if s.cancel != nil {
		s.cancel()
	}
	if waitTimeout(s.procDone, 300*time.Millisecond) {
		return s.reaped.Load()
	}
	_ = killOwnedTree(s.cmd)
	_ = waitTimeout(s.procDone, 5*time.Second)
	return s.reaped.Load()
}

type initializeResult struct {
	ProtocolVersion   int `json:"protocolVersion"`
	AgentCapabilities struct {
		LoadSession         bool `json:"loadSession"`
		SessionCapabilities struct {
			Resume json.RawMessage `json:"resume"`
		} `json:"sessionCapabilities"`
	} `json:"agentCapabilities"`
}

// initializeWithPolicy 在本会话的 Client 上执行 initialize 协商，按本轮实际生效的宿主策略声明 clientCapabilities。
func (d *Driver) initializeWithPolicy(ctx context.Context, cli *Client, policy agent.HostPolicy) (agent.Caps, bool, bool, error) {
	params := map[string]any{
		"protocolVersion": 1,
		"clientInfo": map[string]any{
			"name":    "coagents",
			"version": "0.1.0",
		},
		"clientCapabilities": map[string]any{
			"fs": map[string]any{
				"readTextFile":  policy.ReadFiles,
				"writeTextFile": policy.WriteFiles,
			},
			"terminal": policy.Terminal,
		},
	}
	raw, err := cli.Call(ctx, "initialize", params)
	if err != nil {
		return agent.Caps{}, false, false, fmt.Errorf("acp initialize failed: %w", err)
	}
	var ir initializeResult
	if err := json.Unmarshal(raw, &ir); err != nil {
		return agent.Caps{}, false, false, fmt.Errorf("parse initialize result: %w", err)
	}
	if ir.ProtocolVersion != 1 {
		return agent.Caps{}, false, false, fmt.Errorf("unsupported acp protocolVersion %d (expected 1)", ir.ProtocolVersion)
	}
	resumeRaw := bytes.TrimSpace(ir.AgentCapabilities.SessionCapabilities.Resume)
	resumeCap := len(resumeRaw) > 0 && !bytes.Equal(resumeRaw, []byte("null")) && !bytes.Equal(resumeRaw, []byte("false"))
	caps := agent.Caps{
		JSONStream:      true,
		Resume:          ir.AgentCapabilities.LoadSession || resumeCap,
		OutputSchema:    false, // ACP 标准未声明 output-schema，永不猜测
		Sandbox:         false, // 未核验到入口强制沙箱前永不声称 Sandbox 能力
		ModelOverride:   false, // 仅在会话响应给出 category=="model" 的 configOption 时为 true
		IntermediateAsk: policy.RequestPermission,
	}
	d.mu.Lock()
	d.caps = caps
	d.mu.Unlock()
	return caps, ir.AgentCapabilities.LoadSession, resumeCap, nil
}

// Handshake 启动入口执行一次 initialize 协商后回收该探测进程；不与 Run 共享子进程或 Client。
// Run 已对任何 effective approval=ask 做 fail-closed 并强制关闭 request-permission 通道，
// 因此 Handshake 也不广告 IntermediateAsk（即使 cfg.HostPolicy.RequestPermission=true），避免过度宣称。
func (d *Driver) Handshake(ctx context.Context) (agent.Caps, error) {
	hsPolicy := d.cfg.HostPolicy
	hsPolicy.RequestPermission = false
	sess, err := d.startSession(ctx, "", hsPolicy, d.effectiveApprovalPolicy("", ""), gateContext{}, nil)
	if err != nil {
		return agent.Caps{}, err
	}
	defer sess.teardown()
	initTimeout := d.cfg.HandshakeTimeout
	if initTimeout <= 0 {
		initTimeout = 20 * time.Second
	}
	hsCtx, hsCancel := context.WithTimeout(ctx, initTimeout)
	defer hsCancel()
	caps, _, _, err := d.initializeWithPolicy(hsCtx, sess.client, hsPolicy)
	return caps, err
}

// Cancel 向当前活动会话发送 session/cancel 通知并回收子进程。
// 从未启动进程时不伪报 ProcessTreeReaped/ClosedOutputs；Requested 按契约只由引擎写入，保持 false。
func (d *Driver) Cancel(ctx context.Context, sessionID string) (agent.StopFacts, error) {
	facts := agent.NewStopFacts()
	facts.ObservedAt = time.Now()

	d.mu.Lock()
	sess := d.active
	d.mu.Unlock()
	if sess == nil || !sess.started || sess.client == nil {
		d.setLastStopFacts(facts)
		return facts, nil
	}

	sid := sessionID
	notifyErrCh := make(chan error, 1)
	go func() {
		notifyErrCh <- sess.client.Notify("session/cancel", map[string]any{"sessionId": sid})
	}()
	select {
	case nerr := <-notifyErrCh:
		facts.DeliveryReceipt = nerr == nil
	case <-ctx.Done():
		return facts, ctx.Err()
	}

	// 取消必须同时回收子进程，但回收进程不等于远端工具/副作用已停止。
	reaped := sess.teardown()
	facts.ProcessTreeReaped = reaped
	facts.ClosedOutputs = reaped
	d.mu.Lock()
	if d.active == sess {
		d.active = nil
	}
	d.mu.Unlock()
	d.setLastStopFacts(facts)
	return facts, nil
}

type configOption struct {
	ID           string `json:"id"`
	Category     string `json:"category"`
	CurrentValue string `json:"currentValue"`
	Options      []struct {
		Value string `json:"value"`
	} `json:"options"`
}

type modeInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type sessionModes struct {
	CurrentModeID  string     `json:"currentModeId"`
	AvailableModes []modeInfo `json:"availableModes"`
}

type sessionConfigResult struct {
	SessionID     string         `json:"sessionId"`
	ConfigOptions []configOption `json:"configOptions"`
	Modes         sessionModes   `json:"modes"`
}

// sandboxModeID 把 coagents 的沙箱策略映射到 ACP 会话模式 ID。
// 只使用明确、无歧义的精确模式名；不把 Claude 的 plan 或 Reasonix 的 normal 猜成只读沙箱。
func sandboxModeID(policy agent.SandboxPolicy) string {
	switch policy {
	case agent.SandboxPolicy("read-only"):
		return "read-only"
	case agent.SandboxPolicy("workspace-write"):
		return "workspace-write"
	case agent.SandboxPolicy("full"):
		return "agent-full-access"
	default:
		return ""
	}
}

func availableSandboxMode(policy agent.SandboxPolicy, modes sessionModes) (string, bool) {
	id := sandboxModeID(policy)
	if id == "" {
		return "", false
	}
	for _, m := range modes.AvailableModes {
		if m.ID == id {
			return id, true
		}
	}
	return "", false
}

// sandboxModeID 返回本次 Driver 的沙箱模式映射。默认沿用精确厂商模式；仅当显式开启
// ClaudeRestricted 时，才在 --restricted 约定下把 read-only/workspace-write 映射到 Claude
// 适配器的 default/acceptEdits，full 返回空（不支持，绝不映射 bypassPermissions 等绕过模式）。
func (d *Driver) sandboxModeID(policy agent.SandboxPolicy) string {
	if d.cfg.ClaudeRestricted {
		switch policy {
		case agent.SandboxPolicy("read-only"):
			return "default"
		case agent.SandboxPolicy("workspace-write"):
			return "acceptEdits"
		default:
			return ""
		}
	}
	return sandboxModeID(policy)
}

// availableSandboxMode 是 Driver 级版本：按 d.sandboxModeID 精确匹配会话实际暴露的模式。
func (d *Driver) availableSandboxMode(policy agent.SandboxPolicy, modes sessionModes) (string, bool) {
	id := d.sandboxModeID(policy)
	if id == "" {
		return "", false
	}
	for _, m := range modes.AvailableModes {
		if m.ID == id {
			return id, true
		}
	}
	return "", false
}

// claudeRestrictedMeta 构造 restricted 会话的 _meta.claudeCode.options。
// 未开启时返回 nil，不向任何会话注入 Claude 专属字段。返回副本，调用方修改不影响配置。
func (d *Driver) claudeRestrictedMeta() map[string]any {
	if !d.cfg.ClaudeRestricted {
		return nil
	}
	opts := map[string]any{
		"allowDangerouslySkipPermissions": false,
		"extraArgs":                       map[string]any{"restricted": nil},
	}
	if len(d.cfg.ClaudeProviderEnv) > 0 {
		env := make(map[string]string, len(d.cfg.ClaudeProviderEnv))
		for name, value := range d.cfg.ClaudeProviderEnv {
			if name != "" {
				env[name] = value
			}
		}
		if len(env) > 0 {
			opts["env"] = env
		}
	}
	return map[string]any{"claudeCode": map[string]any{"options": opts}}
}

func findModelConfigOption(opts []configOption) (string, []string, bool) {
	for _, o := range opts {
		if o.Category != "model" || o.ID == "" || len(o.Options) == 0 {
			continue
		}
		vals := make([]string, 0, len(o.Options))
		for _, v := range o.Options {
			if v.Value != "" {
				vals = append(vals, v.Value)
			}
		}
		if len(vals) > 0 {
			return o.ID, vals, true
		}
	}
	return "", nil, false
}

type sessionUpdateParams struct {
	SessionID string          `json:"sessionId"`
	Update    json.RawMessage `json:"update"`
}

type sessionUpdateBody struct {
	SessionUpdate string          `json:"sessionUpdate"`
	Content       json.RawMessage `json:"content"`
	ToolCallID    string          `json:"toolCallId"`
	Title         string          `json:"title"`
}

func textFromContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var c struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &c); err == nil {
		return c.Text
	}
	return ""
}

func (d *Driver) effectiveApprovalPolicy(reqApproval agent.ApprovalPolicy, roleApproval agent.ApprovalPolicy) agent.ApprovalPolicy {
	if reqApproval != "" {
		return reqApproval
	}
	if roleApproval != "" {
		return roleApproval
	}
	if d.cfg.ApprovalPolicy != "" {
		return d.cfg.ApprovalPolicy
	}
	return "ask"
}

func effectiveSandboxPolicy(reqSandbox, roleSandbox agent.SandboxPolicy) agent.SandboxPolicy {
	if reqSandbox != "" {
		return reqSandbox
	}
	return roleSandbox
}

// narrowRootsToCwd 将宿主写根限制在本轮 cwd 内，绝不扩大原有 HostPolicy.WritableRoots。
func narrowRootsToCwd(roots []string, cwdAbs string) []string {
	if len(roots) == 0 {
		return nil
	}
	var out []string
	cwdInRoot := false
	for _, r := range roots {
		cr, err := canonicalPath(r)
		if err != nil {
			continue
		}
		if pathWithin(cr, cwdAbs) {
			out = append(out, cr)
		}
		if pathWithin(cwdAbs, cr) {
			cwdInRoot = true
		}
	}
	if len(out) == 0 && cwdInRoot {
		// cwd 本身位于允许根内部：本轮写权限收窄到 cwd。
		out = append(out, cwdAbs)
	}
	return out
}

// Run 执行一轮 ACP 会话：
//   - 沙箱：req.Sandbox（空则 req.Role.Sandbox）非空且入口未声明强制沙箱能力时，按 §7.2 在启动前拒绝（ErrSandboxUnsupported）。
//   - 审批：req.Approval > req.Role.Approval > Config.ApprovalPolicy（缺省按 ask）；每轮构造专属 Host 实例，互不污染。
//     所有 ACP Run 中不安全的交互审批组合（effective approval=ask，含缺省/req/role/Config）在启动会话前按 ErrApprovalUnsupported 拒绝。
//   - 新会话：initialize -> session/new -> session/prompt；续跑：校验绑定 cwd 一致且 Caps.Resume 后 session/load 或 session/resume。
func (d *Driver) Run(ctx context.Context, req agent.Request, ev chan<- agent.Event) (res agent.Result, err error) {
	res.KnownNoWrites = true // 模型会话启动前的校验/策略/resume/启动失败确定无任务写入；startSession 成功后立即清除
	// 同实例串行 Run，同时保证 Cancel 只作用于当前 active runSession。
	d.runMu.Lock()
	defer d.runMu.Unlock()

	// 每次 Run 开始即重置停止事实，避免上一次取消的 DeliveryReceipt/ProcessTreeReaped 残留到本次。
	initialFacts := agent.NewStopFacts()
	initialFacts.ObservedAt = time.Now()
	d.setLastStopFacts(initialFacts)

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		res.Err = err
		return res, err
	}

	cwd := req.Cwd
	if cwd == "" {
		cwd, err = filepath.Abs(".")
		if err != nil {
			res.Err = err
			return res, err
		}
	}
	cwdAbs, err := canonicalPath(cwd)
	if err != nil {
		res.Err = err
		return res, err
	}

	// 生效审批与沙箱策略
	effApproval := d.effectiveApprovalPolicy(req.Approval, req.Role.Approval)
	effSandbox := effectiveSandboxPolicy(req.Sandbox, req.Role.Sandbox)

	// I4：模型回合（实际启动入口子进程）之前先过写域准入门；拒绝时绝不启动进程，也不发任何 wire 请求。
	gc := gateContext{
		gate: req.Gate, runID: req.RunID, intent: req.IntentID, member: req.MemberID,
		repoIdentity: req.RepoIdentity,
		frozen:       agent.GatePermission{Sandbox: effSandbox, ReadOnly: effSandbox == agent.SandboxPolicy("read-only")},
	}
	if req.Gate != nil {
		dec := req.Gate.AdmitAction(agent.GateRequest{
			IntentID: req.IntentID, RunID: req.RunID, SessionID: req.SessionID, Member: req.MemberID,
			Kind: "model", Tool: req.Plan.Tool, Plan: req.Plan, Cwd: cwdAbs, RepoIdentity: req.RepoIdentity,
			Frozen: gc.frozen,
		})
		if !dec.Allowed {
			res.ErrKind = agent.ErrScopeBlocked
			res.Err = fmt.Errorf("acp: scope gate denied model turn before session start (%s): %s", dec.Status, strings.Join(dec.Reasons, "; "))
			res.KnownNoWrites = true // 门拒绝发生在启动子进程/发送 wire 请求之前，确定没有发生任何写入
			return res, res.Err
		}
	}

	runPolicy := d.cfg.HostPolicy
	runPolicy.WritableRoots = narrowRootsToCwd(runPolicy.WritableRoots, cwdAbs)
	runPolicy.ApprovalID = ""

	// §7.2：不能映射角色沙箱约束则停止，绝不以 Host WriteFiles 开关冒充入口强制沙箱。
	// ModeSandbox=true 表示入口的精确 mode 能力已经校准证书确认；仍须在本次 session/new|load 后
	// 核对实际 modes 并在 session/prompt 前完成 set_mode，故允许先建立会话（绝不发送 prompt）。
	// unrestricted 明确表示不要求沙箱约束，不能当成需要强制沙箱。
	if effSandbox != "" && effSandbox != "unrestricted" && !d.Caps().Sandbox && !d.cfg.ModeSandbox {
		err := fmt.Errorf("%w: requested sandbox %q but negotiated Caps.Sandbox=false", ErrSandboxUnsupported, effSandbox)
		res.Err = err
		return res, err
	}
	if effSandbox == "read-only" {
		// 纵深防御：即便未来协商到沙箱能力，也只读角色在宿主侧同样关闭写文件与终端。
		runPolicy.WriteFiles = false
		runPolicy.Terminal = false
	}
	// approval=ask 不能安全用于任何 ACP Run：受限沙箱下批准后工具可越出冻结沙箱/写根（实测
	// RO/WW 可写 outside）；empty/unrestricted（与 ModeSandbox 无关）以及 ModeSandbox 的 full/
	// empty/unrestricted 下可落到 Codex 的 auto_review/never 模式，不调用回调就写文件（实测
	// approvals=0）。在启动子进程/发任何 wire 请求前拒绝；旧 fake host-bridge 的 ask 兼容也收回。
	if effApproval == "ask" {
		err := fmt.Errorf("%w: sandbox %q (modeSandbox=%t) cannot be combined with approval=ask; ACP permission approval is not bounded to the frozen sandbox or writable roots, and real Codex may auto-approve without consulting the callback", ErrApprovalUnsupported, effSandbox, d.cfg.ModeSandbox)
		res.Err = err
		return res, err
	}
	// 纵深防御：Run 不再支持 ask（任何沙箱/ModeSandbox 组合），不广告/不接受 request_permission
	// 批准通道；即使未来有人绕过上面的检查，Approver 也只能拒绝或取消。
	runPolicy.RequestPermission = false
	// Claude restricted 会话只覆盖 read-only/workspace-write；其余策略无法映射到受限模式，
	// 在启动子进程/发送任何 wire 请求前按不支持拒绝（绝不把 full/unrestricted 当成受限）。
	if d.cfg.ClaudeRestricted && effSandbox != "read-only" && effSandbox != "workspace-write" {
		err := fmt.Errorf("%w: Claude restricted mode only supports sandbox \"read-only\" or \"workspace-write\", got %q", ErrSandboxUnsupported, effSandbox)
		res.Err = err
		return res, err
	}

	// 续跑前置校验：在启动子进程/发送任何 wire 请求之前拒绝跨 cwd 或未知绑定。
	resuming := req.SessionID != ""
	if resuming {
		boundCwd, ok := d.lookupSessionCwd(req.SessionID)
		if !ok {
			err := fmt.Errorf("cannot resume session %q: cwd binding is unknown", req.SessionID)
			res.Err = err
			return res, err
		}
		if !sameCwd(boundCwd, cwdAbs) {
			err := fmt.Errorf("refuse cross-cwd resume: session %q bound to cwd %q, got %q", req.SessionID, boundCwd, cwdAbs)
			res.Err = err
			return res, err
		}
	}

	// 只读角色 outbox 白名单模式：仅 Engine/M3 装配的 ClaudeRestricted（已验证 --restricted 下
	// 仅 cwd 内可读、越界写被拒；此处 cwd 保持仓库根以保留仓库读取）。不移动 cwd，只准备并
	// 校验成员 outbox 目录，随后把「自有 outbox 白名单文件的单次 edit」注入 Host 权限覆盖；
	// 其它权限请求和 Approval=ask 仍走原有拒绝路径。角色 Owns 为空时无白名单可批准。
	runtimeNote := ""
	var allowPermission func(json.RawMessage) bool
	if d.cfg.ReadOnlyOutboxRoot && d.cfg.ClaudeRestricted && d.cfg.ModeSandbox &&
		effSandbox == agent.SandboxPolicy("read-only") && effApproval == agent.ApprovalPolicy("never") {
		root, oerr := outboxroot.Prepare(cwdAbs, req.MemberID, req.Role.Owns)
		if oerr != nil {
			err := fmt.Errorf("acp: 只读 outbox 模式准备成员目录失败: %w", oerr)
			res.KnownNoWrites = false // outbox 目录准备失败（可能已建/部分建引擎管理目录，状态不确定）保守保持 Unknown
			res.Err = err
			return res, err
		}
		// 准备成功仅创建引擎管理的 .coagents/outbox/<member> 目录，不计模型任务写入；之后 startSession 失败仍保持 true。
		runtimeNote = readOnlyOutboxPermissionNote(root)
		if len(root.AllowedPaths()) > 0 {
			allowPermission = func(params json.RawMessage) bool {
				return allowReadOnlyOutboxPermission(params, root, cwdAbs)
			}
		}
	}

	sess, err := d.startSession(ctx, cwdAbs, runPolicy, effApproval, gc, allowPermission)
	if err != nil {
		res.Err = err
		return res, err
	}
	res.KnownNoWrites = false // 模型会话进程已启动：此后的握手/输出/退出/取消失败均不再能证明零写入，保持保守 Unknown
	d.setActive(sess)
	defer func() {
		sess.teardown()
		d.mu.Lock()
		if d.active == sess {
			d.active = nil
		}
		d.mu.Unlock()
	}()

	cli := sess.client

	// I6：notifyHandler 运行在 readLoop 上，只做非阻塞队列投递；
	// 有界队列满时累计 dropped 计数，由独立转发 goroutine 负责向调用方 ev 通道投递，绝不卡住 readLoop。
	var finalMu sync.Mutex
	var finalBuf bytes.Buffer
	evQueue := make(chan agent.Event, 256)
	var dropped atomic.Int64
	var seqCounter atomic.Int64

	pushEvent := func(e agent.Event) {
		e.Seq = int(seqCounter.Add(1))
		e.At = time.Now()
		select {
		case evQueue <- e:
		default:
			dropped.Add(1)
		}
	}

	forwardDone := make(chan struct{})
	forwardCtx, forwardCancel := context.WithCancel(context.Background())
	go func() {
		defer close(forwardDone)
		// evQueue 在进程生命周期内不关闭：readLoop 可能在取出旧 handler 后才恢复执行并迟到发送，
		// 不 close channel 可彻底消除 send-on-closed-channel 崩溃窗口；退出统一由 forwardCtx 驱动。
		for {
			select {
			case e := <-evQueue:
				if ev == nil {
					continue
				}
				select {
				case ev <- e:
				case <-forwardCtx.Done():
					// 取消与投递同时就绪时先尝试最后一次非阻塞投递；仅缓冲满/无接收方才计 dropped，
					// 避免已从队列取出的事件在退出时无记录地丢失。
					select {
					case ev <- e:
					default:
						dropped.Add(1)
					}
					return
				}
			case <-forwardCtx.Done():
				return
			}
		}
	}()

	finishEvents := func() {
		cli.SetNotifyHandler(nil)
		forwardCancel()
		<-forwardDone
		// 收到 prompt 回复时，此前通知均已按序入队；停转发后把队列中剩余事件按序非阻塞投递给 ev。
		// 调用方未消费/缓冲已满则计 dropped 并继续，绝不阻塞 Run。drain 期间到达的迟到通知会随队列
		// 尝试投递（有容量则送达），drain 结束时仍在队列的事件由下方 remaining 计入 dropped；
		// remaining 读取后才到的迟到通知仍属既有未计数窗口（非本轮引入）。
		for {
			select {
			case e := <-evQueue:
				if ev == nil {
					continue
				}
				select {
				case ev <- e:
				default:
					dropped.Add(1)
				}
			default:
				return
			}
		}
	}
	defer forwardCancel()

	notifyHandler := func(method string, params json.RawMessage) {
		if method != "session/update" {
			return
		}
		var sp sessionUpdateParams
		if json.Unmarshal(params, &sp) != nil {
			return
		}
		var ub sessionUpdateBody
		if json.Unmarshal(sp.Update, &ub) != nil {
			return
		}
		switch ub.SessionUpdate {
		case "agent_message_chunk":
			t := textFromContent(ub.Content)
			if t != "" {
				finalMu.Lock()
				finalBuf.WriteString(t)
				finalMu.Unlock()
				pushEvent(agent.Event{Kind: agent.EventText, Text: t, Data: sp.Update})
			}
		case "agent_thought_chunk":
			pushEvent(agent.Event{Kind: agent.EventThinking, Text: textFromContent(ub.Content), Data: sp.Update})
		case "tool_call":
			pushEvent(agent.Event{Kind: agent.EventToolCall, Text: ub.Title, Tool: ub.ToolCallID, Data: sp.Update})
		case "tool_call_update":
			pushEvent(agent.Event{Kind: agent.EventToolResult, Tool: ub.ToolCallID, Data: sp.Update})
		case "plan":
			pushEvent(agent.Event{Kind: agent.EventPlan, Data: sp.Update})
		}
	}

	emitStatus := func(text string) {
		if ev != nil {
			select {
			case ev <- agent.Event{Kind: agent.EventStatus, Seq: int(seqCounter.Add(1)), At: time.Now(), Text: text}:
			default:
			}
		}
	}

	// ctx 取消时：先发 session/cancel 通知（通过缓冲 channel 回传 Notify 的真实返回 error）再回收进程。
	runDone := make(chan struct{})
	cancelReceiptCh := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			cancelReceiptCh <- cli.Notify("session/cancel", map[string]any{"sessionId": req.SessionID})
			sess.teardown()
		case <-runDone:
		}
	}()

	defer func() {
		close(runDone)
		// 若发生过取消，按真实 Notify 回执与实际进程回收结果记录 StopFacts。
		facts := agent.NewStopFacts()
		facts.ObservedAt = time.Now()
		if ctx.Err() != nil {
			select {
			case nerr := <-cancelReceiptCh:
				facts.DeliveryReceipt = nerr == nil
			case <-time.After(2 * time.Second):
				facts.DeliveryReceipt = false
			}
		}
		if reaped := sess.teardown(); reaped {
			facts.ProcessTreeReaped = true
			facts.ClosedOutputs = true
		}
		// I4：本轮内任何宿主动作被准入门拒绝时，整轮结果必须如实失败（scope-blocked），
		// 绝不因模型正常结束回合而吞掉拒绝继续当作成功。例外：权限协商 RPC 本身无共享副作用
		// （其声明为完整空域，真正的工具仍逐个过门），单独的 request_permission 拒绝是审批通道
		// 受限的诚实信号，不升级为整轮失败。
		if sess.host != nil {
			var hardDenials, softDenials []hostGateDenial
			for _, dd := range sess.host.GateDenials() {
				if dd.Method == "session/request_permission" {
					softDenials = append(softDenials, dd)
					continue
				}
				hardDenials = append(hardDenials, dd)
			}
			if len(softDenials) > 0 {
				parts := make([]string, 0, len(softDenials))
				for _, dd := range softDenials {
					parts = append(parts, dd.Method+"("+dd.Decision.Status+"): "+strings.Join(dd.Decision.Reasons, "; "))
				}
				if ev != nil {
					select {
					case ev <- agent.Event{Kind: agent.EventError, Text: "acp: permission negotiation denied by scope gate (non-fatal): " + strings.Join(parts, " | ")}:
					default:
					}
				}
			}
			if len(hardDenials) > 0 {
				parts := make([]string, 0, len(hardDenials))
				for _, dd := range hardDenials {
					parts = append(parts, dd.Method+"("+dd.Decision.Status+"): "+strings.Join(dd.Decision.Reasons, "; "))
				}
				denialErr := fmt.Errorf("acp: scope gate denied %d host action(s): scope-blocked; %s", len(hardDenials), strings.Join(parts, " | "))
				res.Err = errors.Join(res.Err, denialErr)
				res.ErrKind = agent.ErrScopeBlocked
				err = errors.Join(err, denialErr)
				if ev != nil {
					select {
					case ev <- agent.Event{Kind: agent.EventError, Text: denialErr.Error()}:
					default:
					}
				}
			}
		}
		d.setLastStopFacts(facts)
	}()

	initTimeout := d.cfg.HandshakeTimeout
	if initTimeout <= 0 {
		initTimeout = 20 * time.Second
	}
	hsCtx, hsCancel := context.WithTimeout(ctx, initTimeout)
	caps, canLoad, canResumeMethod, err := d.initializeWithPolicy(hsCtx, cli, runPolicy)
	hsCancel()
	if err != nil {
		finishEvents()
		res.Err = err
		return res, err
	}

	if resuming && !caps.Resume {
		err := fmt.Errorf("ACP agent did not negotiate resume (loadSession=false); cannot resume session %q", req.SessionID)
		pushEvent(agent.Event{Kind: agent.EventError, Text: err.Error()})
		finishEvents()
		res.Err = err
		return res, err
	}

	mcpServers := d.cfg.MCPServers
	if mcpServers == nil {
		mcpServers = []map[string]any{}
	}

	sessionID := ""
	modelOptID := ""
	var modelValues []string
	var modes sessionModes
	restrictedMeta := d.claudeRestrictedMeta()
	if resuming {
		resumeMethod := "session/load"
		if !canLoad && canResumeMethod {
			resumeMethod = "session/resume"
		}
		loadParams := map[string]any{
			"sessionId":  req.SessionID,
			"cwd":        cwdAbs,
			"mcpServers": mcpServers,
		}
		if restrictedMeta != nil {
			loadParams["_meta"] = restrictedMeta
		}
		raw, loadErr := cli.Call(ctx, resumeMethod, loadParams)
		if loadErr != nil {
			err := fmt.Errorf("%s failed: %w", resumeMethod, loadErr)
			pushEvent(agent.Event{Kind: agent.EventError, Text: err.Error()})
			finishEvents()
			res.Err = err
			return res, err
		}
		sessionID = req.SessionID
		var sr sessionConfigResult
		_ = json.Unmarshal(raw, &sr)
		modelOptID, modelValues, _ = findModelConfigOption(sr.ConfigOptions)
		modes = sr.Modes
	} else {
		newParams := map[string]any{
			"cwd":        cwdAbs,
			"mcpServers": mcpServers,
		}
		if restrictedMeta != nil {
			newParams["_meta"] = restrictedMeta
		}
		newRaw, newErr := cli.Call(ctx, "session/new", newParams)
		if newErr != nil {
			err := fmt.Errorf("session/new failed: %w", newErr)
			pushEvent(agent.Event{Kind: agent.EventError, Text: err.Error()})
			finishEvents()
			res.Err = err
			return res, err
		}
		var nr sessionConfigResult
		if err := json.Unmarshal(newRaw, &nr); err != nil || nr.SessionID == "" {
			if err == nil {
				err = errors.New("session/new response missing sessionId")
			}
			err := fmt.Errorf("session/new invalid response: %w", err)
			res.Err = err
			finishEvents()
			return res, err
		}
		sessionID = nr.SessionID
		modelOptID, modelValues, _ = findModelConfigOption(nr.ConfigOptions)
		modes = nr.Modes
	}
	if modelOptID != "" {
		caps.ModelOverride = true
		d.mu.Lock()
		d.caps.ModelOverride = true
		d.mu.Unlock()
	}

	d.BindSession(sessionID, cwdAbs)
	pushEvent(agent.Event{Kind: agent.EventSession, Data: json.RawMessage(fmt.Sprintf(`{"sessionId":%q}`, sessionID))})

	if req.Model != "" {
		if !caps.ModelOverride || modelOptID == "" {
			err := fmt.Errorf("model override %q unsupported: ACP agent did not negotiate model configOptions", req.Model)
			pushEvent(agent.Event{Kind: agent.EventError, Text: err.Error()})
			finishEvents()
			res.Err = err
			return res, err
		}
		inList := false
		for _, v := range modelValues {
			if v == req.Model {
				inList = true
				break
			}
		}
		if len(modelValues) > 0 && !inList {
			err := fmt.Errorf("model %q is not in negotiated model options %v", req.Model, modelValues)
			pushEvent(agent.Event{Kind: agent.EventError, Text: err.Error()})
			finishEvents()
			res.Err = err
			return res, err
		}
		if _, mErr := cli.Call(ctx, "session/set_config_option", map[string]any{
			"sessionId": sessionID,
			"configId":  modelOptID,
			"value":     req.Model,
		}); mErr != nil {
			err := fmt.Errorf("session/set_config_option failed: %w", mErr)
			pushEvent(agent.Event{Kind: agent.EventError, Text: err.Error()})
			finishEvents()
			res.Err = err
			return res, err
		}
	}

	// mode 沙箱：证书可能声明支持，但本次会话必须实际暴露精确模式并成功 set_mode；
	// 否则在 session/prompt 之前拒绝，绝不降级成 HostPolicy 写开关或默认放行。
	if effSandbox != "" && effSandbox != "unrestricted" && d.cfg.ModeSandbox {
		modeID, ok := d.availableSandboxMode(effSandbox, modes)
		if !ok {
			err := fmt.Errorf("%w: requested sandbox %q but ACP session did not expose mode %q", ErrSandboxUnsupported, effSandbox, d.sandboxModeID(effSandbox))
			pushEvent(agent.Event{Kind: agent.EventError, Text: err.Error()})
			finishEvents()
			res.Err = err
			return res, err
		}
		if _, mErr := cli.Call(ctx, "session/set_mode", map[string]any{
			"sessionId": sessionID,
			"modeId":    modeID,
		}); mErr != nil {
			err := fmt.Errorf("%w: session/set_mode %q failed: %v", ErrSandboxUnsupported, modeID, mErr)
			pushEvent(agent.Event{Kind: agent.EventError, Text: err.Error()})
			finishEvents()
			res.Err = err
			return res, err
		}
		// 单个 mode 成功只证明该策略可用；布尔 Caps.Sandbox 只有在本次会话同时暴露
		// read-only 与 workspace-write（内置角色所需）时才置 true，避免过度宣称其它策略。
		if _, roOK := d.availableSandboxMode(agent.SandboxPolicy("read-only"), modes); roOK {
			if _, wwOK := d.availableSandboxMode(agent.SandboxPolicy("workspace-write"), modes); wwOK {
				caps.Sandbox = true
				d.mu.Lock()
				d.caps.Sandbox = true
				d.mu.Unlock()
			}
		}
	}

	// 只捕获本轮 session/prompt 之后的通知：session/load 可能在响应前回放历史更新，
	// 不能把旧历史文本/工具事件混入本轮 Final/events（ACP 在 load 响应前回放）。
	cli.SetNotifyHandler(notifyHandler)

	// 角色提示词与本轮 prompt 合并（只读 outbox 模式在二者间插入运行目录/白名单说明），
	// 随后才是 JSON Schema 降级说明。runtimeNote 为空时与旧拼接结果逐字节一致。
	parts := make([]string, 0, 3)
	if req.Role.Prompt != "" {
		parts = append(parts, req.Role.Prompt)
	}
	if runtimeNote != "" {
		parts = append(parts, runtimeNote)
	}
	parts = append(parts, req.Prompt)
	promptText := strings.Join(parts, "\n\n")
	if len(req.Schema) > 0 && !caps.OutputSchema {
		// §7.2 降级：在提示词里要求输出 JSON（不虚构 outputSchema 参数），由引擎从 Final 提取校验。
		promptText = promptText + "\n\nRespond with a single JSON object matching this JSON Schema:\n" + string(req.Schema)
	}

	promptRaw, pErr := cli.Call(ctx, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt": []map[string]any{
			{"type": "text", "text": promptText},
		},
	})

	// 收到 prompt 回复说明此前通知均已入队：停转发后按序非阻塞投递队列内事件（容量不足/未消费计 dropped），再以 remaining 统计此时仍留在队列的未投递事件；remaining 读取后才到的迟到通知为既有未计数窗口。
	finishEvents()
	// 队列中因调用方不消费而未能投递的事件也算 dropped，如实报告事件流不完整。
	remaining := len(evQueue)
	if n := dropped.Load() + int64(remaining); n > 0 {
		emitStatus(fmt.Sprintf("events dropped: %d", n))
	}

	finalMu.Lock()
	res.Final = finalBuf.String()
	finalMu.Unlock()
	res.SessionID = sessionID

	if pErr != nil {
		if ctx.Err() != nil {
			res.Err = ctx.Err()
			return res, res.Err
		}
		res.Err = pErr
		return res, pErr
	}

	var pr struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(promptRaw, &pr)

	pushFinal := func(kind agent.EventKind, text string) {
		if ev == nil {
			return
		}
		select {
		case ev <- agent.Event{Kind: kind, Seq: int(seqCounter.Add(1)), At: time.Now(), Text: text, Data: promptRaw}:
		default:
		}
	}

	switch pr.StopReason {
	case "end_turn":
		res.ExitCode = 0
		res.Err = nil
		pushFinal(agent.EventFinal, res.Final)
	case "cancelled":
		err := errors.New("session/prompt stopped with reason=cancelled")
		res.Err = err
		res.ExitCode = 1
		pushFinal(agent.EventError, err.Error())
	default:
		err := fmt.Errorf("session/prompt stopReason=%q", pr.StopReason)
		res.Err = err
		res.ExitCode = 1
		pushFinal(agent.EventError, err.Error())
	}
	return res, nil
}
