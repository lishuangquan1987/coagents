// Package engine 实现串行状态归约、写域互斥调度、打回轮次与证据约束交付。
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// 导出错误：供调用方按错误类型判断冲突、幂等冲突与未找到。
var (
	ErrConflict     = errors.New("command version conflict")
	ErrDuplicateID  = errors.New("command id reused with different content")
	ErrNotFound     = errors.New("session, run or step not found")
	ErrFrozenLocked = errors.New("session rules are frozen and immutable")
	ErrEngineClosed = errors.New("engine is closed")
	ErrBadCommand   = errors.New("invalid command")
)

// Config 配置 Engine 的运行依赖。
type Config struct {
	// Store 是正式持久化存储，必填（所有 run 状态与事件先落盘再发布投影）。
	Store *store.Store
	// Runner 在独立协程执行模型/工具调用；必填，nil 会被 NewEngine 拒绝（测试必须显式传 NoopRunner）。
	Runner Runner
	// DisableAutoResumeQueued 为 true 时，重开不会自动执行历史 queued 步骤：一般情形归为
	// interrupted/needs-human 并写确定性 system feed 交人处理；唯一窄豁免是干净 run 中全部 queued
	// 步骤都属于从未启动、等待尚未发布依赖的 initial 工作包步骤——它们保持 queued 并重新入队，但在
	// 依赖 published 前仍被 canAdmit 拒绝，不会在重开时自动执行（详见 canPreserveQueuedForRestart）。
	// 默认 false 保持既有自动重新入队行为。
	DisableAutoResumeQueued bool
	// ScopeDir 是写域墓碑 BarrierStore 目录；默认使用 Store.Root()/scope-barriers。
	// 同一 root 下的多个 Engine/会话共享该目录，保证跨会话 tombstone 互斥。
	ScopeDir string
	// MaxRounds 默认 3：允许 3 次自动打回，第 4 次实际 blocker fail 交人。
	MaxRounds int
	// Repo 是默认仓库路径（可用于 git 祖先核验）。
	Repo string
	// MissionRef 是默认 mission 分支引用。
	MissionRef string
	// MergeMode 是合并策略（auto/manual），默认 auto。
	MergeMode string
}

type engineOptions struct {
	onPublish []func(Projection)
}

// Option 用于定制 Engine 可选行为。
type Option func(*engineOptions)

// WithPublisher 注册投影发布后的观察者。回调在 Engine 串行 loop goroutine 内、持久化完成后执行：
// 禁止在回调内同步调用 e.Submit（会死锁）；如需发命令请用 PostCommand 或另起 goroutine。
func WithPublisher(fn func(Projection)) Option {
	return func(o *engineOptions) {
		if fn != nil {
			o.onPublish = append(o.onPublish, fn)
		}
	}
}

// runnerShutdownTimeout 是 Close 等待在飞 Runner goroutine 退出的上限。
// 不合作的 Runner（不响应 ctx 取消）不能让 Close 无限期阻塞；超时会如实返回错误。
// 设为包内变量便于测试注入较短上限。
var runnerShutdownTimeout = 10 * time.Second

// NoopRunner 是仅用于显式测试的占位实现，不会执行任何外部工具，立即返回空成功。
// 未配置 Runner 时 NewEngine 直接报错，不会静默回退到 NoopRunner。
type NoopRunner struct{}

// Run 立即返回空结果，不写任何产物。
func (NoopRunner) Run(_ context.Context, _ StepSpec, _ func(StepEvent)) (StepResult, error) {
	return StepResult{ExitCode: 0, WriteState: WriteNone}, nil
}

type cmdEnvelope struct {
	cmd  Command
	repl chan cmdReply
}

type cmdReply struct {
	res CommandResult
	err error
}

type extRegistration struct {
	sessionStart func(cmd Command) (SessionState, RunState, error)
	stepComplete func(st *RunState, step *Step, ev StepEvent) (bool, error)
}

// CommandHandlerFunc 处理后续任务注册的自定义命令 Kind，在 Engine loop goroutine 内执行。
// 参数 fn 返回命令结果；需要修改内部状态时通过 e.state / e.runs / e.sessions 直接修改，
// 返回前调用 e.persistRun(runID) 或让 handleCommand 统一持久化。
type CommandHandlerFunc func(e *Engine, cmd Command) (CommandResult, error)

// Engine 是串行归约状态机：唯一 loop goroutine 消费 Command 与 StepEvent。
// 后续模块（review/session/recovery/manual/publication）可在本包内新增方法并访问
// 下列未导出字段（仅在 loop 内或通过 Submit/PostEvent 触达）以及注册扩展回调。
type Engine struct {
	st         *store.Store
	feed       *Feed
	runner     Runner
	maxRounds  int
	repo       string
	missionRef string

	scopes *ScopeManager

	// progressWriteFailures/progressWriteLastError 与 feed 写入失败计数仅 loop goroutine 写，
	// 重建投影时以 Facts 暴露（审计事件也写失败时的可观察兜底）。
	progressWriteFailures  int
	progressWriteLastError string
	feedWriteFailures      int
	feedWriteLastError     string

	cmdCh  chan cmdEnvelope
	evCh   chan StepEvent
	stopCh chan struct{}
	doneCh chan struct{}

	// 仅 loop goroutine 读写的权威状态
	sessions map[string]*SessionState
	runs     map[string]*RunState
	queue    []*queuedJob
	attempts map[string]*attempt
	seq      int

	// 命令幂等账本（同时持久化到各 run 的 engine-state.json 与 meta CommandIDs）
	ledger map[string]ledgerEntry
	// publications 缓存每个 run 的 PublicationManager（仅 loop goroutine 访问），保留同进程动作幂等记录。
	publications map[string]*PublicationManager
	// reviewGates 缓存每个工作包当前候选/基线/冻结审阅配置对应的收齐闸门（仅 loop goroutine 访问）。
	// 分片配置持久化在 PackageState.ReviewShards；内存中的已收分片结果不持久化，重启后需重放全部分片重新收齐。
	reviewGates map[string]*reviewGateState

	// 只读投影缓存，供外部线程无阻塞读取
	projMu sync.RWMutex
	proj   Projection
	vers   uint64

	opts     engineOptions
	handlers map[string]CommandHandlerFunc
	ext      extRegistration

	closeOnce sync.Once
	closeErr  error
	// runnerWG 跟踪 launchStep 启动的在飞 Runner goroutine；Close 停止 loop 后取消并等待它们退出。
	runnerWG sync.WaitGroup

	// disableAutoResumeQueued 来自 Config.DisableAutoResumeQueued，仅 loadFromDisk 恢复时使用。
	disableAutoResumeQueued bool
	// scopeIntentNamespace 仅在本 Engine 显式使用外部 ScopeDir（桌面/CLI engine 后端与 LocalEngine 共享
	// <GlobalDir>/scope-barriers）时非空：以数据根派生的稳定短哈希给写域 IntentID 加命名空间，避免不同
	// -data-dir 各自生成 ws-1-run-1 等相同 step ID 时误撞其它数据根遗留的墓碑。默认 ScopeDir 留在
	// Store.Root()/scope-barriers（目录本身按数据根隔离）时为空，IntentID 保持旧的 "scope-"+step.ID。
	scopeIntentNamespace string
	// legacyScopeSteps 记录本次 NewEngine 从本 store 磁盘载入、ScopeIntentID 尚为空的既有步骤（runID+"\x00"+stepID）。
	// 已启动（StartedAt 非零，可能持有写域预留）的旧步骤允许沿用同仓库的旧 bare/salted IntentID 墓碑；
	// 载入时 StartedAt 为零的旧 queued 步骤只在 reserveScopeTombstone 发现同 run/同成员/同仓库且仍活跃的旧预留
	// （launchStep 已 reserve 旧 ID 但尚未 persist StepRunning/StartedAt 的崩溃窗口）时沿用旧 ID，否则分配新
	// run-scoped IntentID——绝不采用跨 run 或另一数据根的 legacy 墓碑。
	legacyScopeSteps map[string]bool

	// persistRunTestHook 仅供包内测试在 Submit 前注入确定性持久化失败（nil 时生产路径无行为）。
	// 只在 loop goroutine 内读取；测试设置/清除后经 cmdCh 发送命令建立 happens-before。
	persistRunTestHook func(runID string) error
	// mergeOptsTestHook 仅供包内测试在 worktree.Merge 前注入测试选项（例如既有 HookAfterMerge 模拟 merge 后收尾失败），
	// nil 时生产路径无行为；只在 loop goroutine 内读取，测试设置后经命令提交建立 happens-before。
	mergeOptsTestHook mergeOptsHook
	// autoMainMergeTestHook 仅供包内测试模拟“终验 pass 已落盘但 main 合回前进程退出”的崩溃窗口：返回 true
	// 时本次自动 main 合并入口直接跳过（不写 MainMergeStatus/不触碰主分支），随后重开同一数据根由恢复路径补做；
	// nil 时生产路径无行为。
	autoMainMergeTestHook func(st *RunState) bool
}

type ledgerEntry struct {
	Digest string
	Result CommandResult
}

type queuedJob struct {
	RunID  string
	StepID string
	Spec   StepSpec
	Seq    int
}

type attempt struct {
	spec    StepSpec
	cancel  context.CancelFunc
	started bool
}

// New 使用正式 store 构造 Engine。
func New(st *store.Store, runner Runner, opts ...Option) (*Engine, error) {
	return NewEngine(Config{Store: st, Runner: runner}, opts...)
}

// NewEngine 按 Config 构造并启动 Engine loop goroutine；若磁盘已有状态则先恢复只读投影。
func NewEngine(cfg Config, opts ...Option) (*Engine, error) {
	if cfg.Store == nil {
		return nil, errors.New("engine: Config.Store must not be nil")
	}
	if cfg.Runner == nil {
		return nil, errors.New("engine: Config.Runner must not be nil (NoopRunner is only for explicit tests)")
	}
	maxRounds := cfg.MaxRounds
	if maxRounds <= 0 {
		maxRounds = 3
	}
	scopeDir := cfg.ScopeDir
	if scopeDir == "" {
		scopeDir = filepath.Join(cfg.Store.Root(), "scope-barriers")
	}
	scopeNamespace := ""
	if cfg.ScopeDir != "" {
		scopeNamespace = scopeIntentNamespaceForStore(cfg.Store.Root())
	}
	scopes, err := NewScopeManager(scopeDir)
	if err != nil {
		return nil, fmt.Errorf("open scope manager: %w", err)
	}
	e := &Engine{
		st:                   cfg.Store,
		feed:                 NewFeed(cfg.Store),
		runner:               cfg.Runner,
		maxRounds:            maxRounds,
		repo:                 cfg.Repo,
		missionRef:           cfg.MissionRef,
		scopes:               scopes,
		scopeIntentNamespace: scopeNamespace,
		cmdCh:                make(chan cmdEnvelope, 256),
		evCh:                 make(chan StepEvent, 512),
		stopCh:               make(chan struct{}),
		doneCh:               make(chan struct{}),
		sessions:             make(map[string]*SessionState),
		runs:                 make(map[string]*RunState),
		attempts:             make(map[string]*attempt),
		ledger:               make(map[string]ledgerEntry),
		publications:         make(map[string]*PublicationManager),
		reviewGates:          make(map[string]*reviewGateState),
		handlers:             make(map[string]CommandHandlerFunc),
	}
	e.disableAutoResumeQueued = cfg.DisableAutoResumeQueued
	for _, o := range opts {
		o(&e.opts)
	}
	// 生产 workbench.OpenEngineApp 使用真实 *AgentRunner，且不在 NewEngine 返回后再赋 Gate（loadFromDisk
	// 末尾的恢复调度可能在返回前就启动 startup runner）。这里在 loadFromDisk/任何恢复调度前，为尚未配置
	// Gate 的 *AgentRunner 注入同一 ScopeManager 的写域准入门；已有显式 Gate 不覆盖，直接 Runner.Run 的
	// nil Gate fail-closed 语义保持不变（仅 Engine 装配路径补齐）。
	if ar, ok := cfg.Runner.(*AgentRunner); ok && ar != nil && ar.Gate == nil {
		ar.Gate = NewScopeAdmitGate(scopes)
	}
	if err := e.loadFromDisk(); err != nil {
		_ = scopes.Close()
		return nil, err
	}
	e.rebuildProjection()
	go e.loop()
	return e, nil
}

// Store 返回底层正式 Store。
func (e *Engine) Store() *store.Store { return e.st }

// ScopeManager 返回本 Engine 的写域墓碑管理器（跨会话共享磁盘屏障）。
func (e *Engine) ScopeManager() *ScopeManager { return e.scopes }

// RegisterCommandHandler 注册扩展命令 Kind（仅由本包其它文件在启动阶段或受控调用）。
func (e *Engine) RegisterCommandHandler(kind string, fn CommandHandlerFunc) {
	e.projMu.Lock()
	if e.handlers == nil {
		e.handlers = make(map[string]CommandHandlerFunc)
	}
	e.handlers[kind] = fn
	e.projMu.Unlock()
}

// SetExtCallbacks 挂载后续模块（如冻结会话入口、扩展步骤终结归约）的回调；传入 nil 可清除。
func (e *Engine) SetExtCallbacks(
	sessionStart func(cmd Command) (SessionState, RunState, error),
	stepComplete func(st *RunState, step *Step, ev StepEvent) (bool, error),
) {
	e.projMu.Lock()
	e.ext.sessionStart = sessionStart
	e.ext.stepComplete = stepComplete
	e.projMu.Unlock()
}

func (e *Engine) getStepCompleteHook() func(st *RunState, step *Step, ev StepEvent) (bool, error) {
	e.projMu.RLock()
	defer e.projMu.RUnlock()
	return e.ext.stepComplete
}

// PostCommand 供 Engine 内部扩展回调把后续命令异步送回 loop（避免在 loop 内同步 Submit 死锁）。
func (e *Engine) PostCommand(cmd Command) {
	go func() { _, _ = e.Submit(cmd) }()
}

func (e *Engine) getHandler(kind string) CommandHandlerFunc {
	e.projMu.RLock()
	defer e.projMu.RUnlock()
	return e.handlers[kind]
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// Submit 同步提交一条命令给串行 loop，等待其持久化与状态归约完成后返回。
func (e *Engine) Submit(cmd Command) (CommandResult, error) {
	if cmd.ID == "" {
		return CommandResult{}, fmt.Errorf("%w: Command.ID 不能为空", ErrBadCommand)
	}
	repl := make(chan cmdReply, 1)
	select {
	case e.cmdCh <- cmdEnvelope{cmd: cmd, repl: repl}:
	case <-e.doneCh:
		return CommandResult{}, ErrEngineClosed
	}
	select {
	case r := <-repl:
		return r.res, r.err
	case <-e.doneCh:
		return CommandResult{}, ErrEngineClosed
	}
}

// Enqueue 异步提交命令（不等待结果，用于 UI 事件入口）。
func (e *Engine) Enqueue(cmd Command) error {
	if cmd.ID == "" {
		return fmt.Errorf("%w: Command.ID 不能为空", ErrBadCommand)
	}
	select {
	case e.cmdCh <- cmdEnvelope{cmd: cmd, repl: make(chan cmdReply, 1)}:
		return nil
	case <-e.doneCh:
		return ErrEngineClosed
	}
}

// EmitStepEvent 向 Engine 投递一个异步 StepEvent（如外部审查结果或宿主工具观察）。
func (e *Engine) EmitStepEvent(ev StepEvent) error {
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	}
	select {
	case e.evCh <- ev:
		return nil
	case <-e.doneCh:
		return ErrEngineClosed
	}
}

// Projection 返回只读投影快照（深拷贝，外部修改不影响 Engine）。
func (e *Engine) Projection() Projection {
	e.projMu.RLock()
	p := e.proj
	e.projMu.RUnlock()
	return cloneProjection(p)
}

// Close 停止串行 loop，取消并等待所有在飞 Runner goroutine 退出，再关闭 ScopeManager
// （不关闭外部传入的 Store）。若在飞 Runner 在 runnerShutdownTimeout 内未退出，返回明确超时错误。
// 多次调用幂等并返回同一结果。
func (e *Engine) Close() error {
	e.closeOnce.Do(func() {
		// 1. 先停 loop 并等待其退出：此后 attempts 不再被 loop 修改，也不会再启动新的 Runner goroutine。
		close(e.stopCh)
		<-e.doneCh
		// 2. 取消所有仍登记在飞步骤的 context（CancelFunc 幂等）。
		for _, att := range e.attempts {
			if att != nil && att.cancel != nil {
				att.cancel()
			}
		}
		// 3. 等待 Runner goroutine 真正结束：不合作 Runner 可能忽略 ctx，有限等待并如实报超时。
		//    Runner 结束时向已停止的 loop EmitStepEvent 会走 doneCh 分支立即返回，不会阻塞等待。
		runnersDone := make(chan struct{})
		go func() {
			e.runnerWG.Wait()
			close(runnersDone)
		}()
		timer := time.NewTimer(runnerShutdownTimeout)
		select {
		case <-runnersDone:
			timer.Stop()
		case <-timer.C:
			e.closeErr = errors.Join(e.closeErr,
				fmt.Errorf("engine: close: runner goroutines did not exit within %s", runnerShutdownTimeout))
		}
		// 4. Runner 结束（或超时已记录）后再关闭 ScopeManager，避免正常关闭路径上还有在飞步骤访问 scope。
		if e.scopes != nil {
			if err := e.scopes.Close(); err != nil {
				e.closeErr = errors.Join(e.closeErr, fmt.Errorf("engine: close scope manager: %w", err))
			}
		}
	})
	return e.closeErr
}

func (e *Engine) loop() {
	defer close(e.doneCh)
	for {
		select {
		case <-e.stopCh:
			return
		case env := <-e.cmdCh:
			res, err := e.handleCommand(env.cmd)
			e.rebuildProjection()
			if env.repl != nil {
				env.repl <- cmdReply{res: res, err: err}
			}
		case ev := <-e.evCh:
			e.handleStepEvent(ev)
			e.rebuildProjection()
		}
	}
}

// persistRun 把 run 完整业务状态原子写入 runs/<runID>/engine-state.json 并记录事件。
// 必须先于 rebuildProjection 调用，保证任何外部可见投影之前结果已经落盘。
func (e *Engine) persistRun(runID string) error {
	st, ok := e.runs[runID]
	if !ok {
		return fmt.Errorf("%w: run %s", ErrNotFound, runID)
	}
	if e.persistRunTestHook != nil {
		if err := e.persistRunTestHook(runID); err != nil {
			return err
		}
	}
	st.State = deriveRunState(st)
	payload := persistedRun{Run: st, Ledger: e.ledgerSnapshotForRun(runID)}
	// meta.json 同步记录状态、步骤状态与幂等命令账本（LoadMeta 每次从磁盘读取）
	// LoadMeta 失败绝不能静默跳过：否则 engine-state.json 已更新而 meta.json 永远停在旧状态。
	// 先读出并更新 meta，再依次写 engine-state 与 meta（写失败如实向上返回）。
	meta, err := e.st.LoadMeta(runID)
	if err != nil {
		return fmt.Errorf("load run meta for persist: %w", err)
	}
	meta.State = st.State
	meta.NeedsHuman = st.NeedsHuman
	meta.StepStates = make(map[string]string, len(st.Steps))
	for id, s := range st.Steps {
		meta.StepStates[id] = s.Status
	}
	if meta.CommandIDs == nil {
		meta.CommandIDs = map[string]store.CommandRecord{}
	}
	for id, entry := range payload.Ledger {
		b, _ := json.Marshal(entry.Result)
		meta.CommandIDs[id] = store.CommandRecord{
			ActionID: id, CommandDigest: entry.Digest, State: "done", Result: b, UpdatedAt: nowUTC(),
		}
	}
	if err := writeJSONAtomic(filepath.Join(e.st.RunDir(runID), "engine-state.json"), payload); err != nil {
		return fmt.Errorf("persist engine state: %w", err)
	}
	if err := writeJSONAtomic(filepath.Join(e.st.RunDir(runID), "meta.json"), meta); err != nil {
		return fmt.Errorf("persist meta state: %w", err)
	}
	return nil
}

type persistedRun struct {
	Run    *RunState              `json:"run"`
	Ledger map[string]ledgerEntry `json:"ledger"`
}

func (e *Engine) ledgerSnapshotForRun(runID string) map[string]ledgerEntry {
	out := make(map[string]ledgerEntry)
	for k, v := range e.ledger {
		if runID == "" || v.Result.RunID == runID || v.Result.RunID == "" {
			out[k] = v
		}
	}
	return out
}

func (e *Engine) persistSession(sess *SessionState) error {
	path := filepath.Join(e.st.Root(), "sessions", sess.ID+".json")
	if err := writeJSONAtomic(path, sess); err != nil {
		return fmt.Errorf("persist session: %w", err)
	}
	return nil
}

func (e *Engine) loadFromDisk() error {
	// 恢复会话文件
	sdir := filepath.Join(e.st.Root(), "sessions")
	entries, err := os.ReadDir(sdir)
	if err == nil {
		for _, de := range entries {
			if de.IsDir() || filepath.Ext(de.Name()) != ".json" {
				continue
			}
			b, rerr := os.ReadFile(filepath.Join(sdir, de.Name()))
			if rerr != nil {
				return rerr
			}
			var s SessionState
			if json.Unmarshal(b, &s) == nil && s.ID != "" {
				e.sessions[s.ID] = &s
			}
		}
	}
	runsRoot := filepath.Join(e.st.Root(), "runs")
	runs, err := os.ReadDir(runsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	// 本次按 DisableAutoResumeQueued 把旧 queued 归为 interrupted 的 run；全部加载后再写回磁盘。
	convertedQueued := make(map[string]bool)
	// 显式保留为 queued 的窄类依赖等待步骤（仅 DisableAutoResumeQueued=true 且 canPreserveQueuedForRestart）；
	// 只把这些步骤重新入队，其它仍按旧策略转 interrupted 的步骤绝不入队。
	resumableQueued := make(map[string]bool)
	for _, rd := range runs {
		if !rd.IsDir() {
			continue
		}
		p := filepath.Join(runsRoot, rd.Name(), "engine-state.json")
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			continue
		}
		var pr persistedRun
		if json.Unmarshal(b, &pr) != nil || pr.Run == nil {
			continue
		}
		st := pr.Run
		converted := false
		sawRunning, sawInterrupted := false, false
		// 重启后不自动重跑在飞执行：running/cancelling 标 interrupted；queued 默认保持 queued 待准入，
		// 仅在 DisableAutoResumeQueued=true 且 run 尚未 finished 时归为 interrupted 交人工处理。
		for _, s := range st.Steps {
			if s == nil {
				continue
			}
			if s.Status == StepRunning || s.Status == StepCancelling {
				prevStatus := s.Status
				s.Status = StepInterrupted
				st.NeedsHuman = true
				sawRunning = true
				// 真实重启节点：用确定 ID 写 system 说明（已存在同 ID 时由 helper 幂等跳过）。
				_ = e.feedInterruptedStep(st, s, prevStatus)
			} else if s.Status == StepInterrupted {
				// RecoveryService 可能已先把步骤持久化为 interrupted：这里同样保证有确定性 feed 说明；
				// 若该 ID 已有消息（此前转换时写过）则跳过，不重复/不因旧正文不同而冲突。
				st.NeedsHuman = true
				sawInterrupted = true
				_ = e.feedInterruptedStep(st, s, "")
			}
		}
		// finished run 没有自动准入的可能（入队整体跳过），不得把其中残留的 queued 步骤改成
		// interrupted/needs-human：deriveRunState 先看 Finished，run 仍呈 finished，而 feed 却说人工。
		// 干净 awaiting run 中全部为「从未启动、等待未发布依赖」的 initial 包步骤时，保留 queued 以便
		// 重开后用户手工合并依赖即可恢复下游；其余情况维持旧策略全部转 interrupted/needs-human。
		if e.disableAutoResumeQueued && !st.Finished {
			if canPreserveQueuedForRestart(st) {
				for _, s := range queuedStepsInOrder(st) {
					resumableQueued[st.ID+"\x00"+s.ID] = true
				}
			} else {
				for _, s := range queuedStepsInOrder(st) {
					// 禁用自动恢复时旧 queued 不再入队：归为 interrupted/needs-human 并写确定性 system feed，
					// 保证既不自动启动、也不悄悄丢失；step.Reason 覆盖掉旧的排队原因，避免误导人工。
					s.Status = StepInterrupted
					s.Reason = "重启后禁用自动恢复排队步骤：原状态 queued，未自动入队并转为 interrupted；需人工处理后显式恢复"
					st.NeedsHuman = true
					e.markQueuedInterruptedPackage(st, s)
					if ferr := e.feedQueuedNotResumedStep(st, s); ferr != nil {
						return fmt.Errorf("record not-resumed queued step %s: %w", s.ID, ferr)
					}
					converted = true
				}
			}
		}
		// Reason 不能由 map 遍历顺序决定：既有非空原因（如合并/审阅的具体原因）保留；否则按固定优先级汇总，
		// 混合 running/cancelling+queued 时每次重开得到同一文案。
		if st.NeedsHuman && st.Reason == "" {
			switch {
			case sawRunning && converted:
				st.Reason = "重启后存在未完成/排队步骤，已转为 interrupted 交人工处理，禁止自动重跑工具"
			case sawRunning:
				st.Reason = "重启后存在未完成步骤，禁止自动重跑工具"
			case converted:
				st.Reason = "重启后禁用自动恢复排队步骤：历史 queued 步骤已转为 interrupted 交人工处理，不自动运行"
			case sawInterrupted:
				st.Reason = "重启/恢复后存在中断步骤，禁止自动重跑工具"
			}
		}
		if converted {
			convertedQueued[st.ID] = true
		}
		if st.Version > e.vers {
			e.vers = st.Version
		}
		e.runs[st.ID] = st
		for k, v := range pr.Ledger {
			e.ledger[k] = v
		}
	}
	if b, rerr := os.ReadFile(filepath.Join(e.st.Root(), "engine-ledger.json")); rerr == nil {
		var gl map[string]ledgerEntry
		if json.Unmarshal(b, &gl) == nil {
			for k, v := range gl {
				e.ledger[k] = v
			}
		}
	}
	// legacyScopeSteps 必须在任何 startup 恢复调度（advancePendingManualRework / P7f advanceFinalVerdict+
	// scheduleAfterChange）之前初始化：这些路径可能同步启动 Runner，并经由 reserveScopeTombstone/scopeIntentID
	// 查询旧步骤是否可沿用无命名空间 IntentID。原实现放在 NewEngine loadFromDisk 之后，晚于这里的 startup
	// 调度。此时 runs 已全部加载完成，统一初始化覆盖全部 run/step。
	// legacyScopeSteps 不依赖是否显式共享 ScopeDir：默认数据根同样有旧版持久化的未命名空间预留，
	// 载入的既有步骤在首次重新预留时也必须能沿用旧 "scope-"+stepID，而不是被误分到新 run-scoped ID。
	e.legacyScopeSteps = make(map[string]bool)
	for runID, run := range e.runs {
		if run == nil {
			continue
		}
		for stepID, s := range run.Steps {
			if s != nil && s.ScopeIntentID == "" {
				e.legacyScopeSteps[runID+"\x00"+stepID] = true
			}
		}
	}
	// 用正式 store 已校验的冻结快照（sha256 + contentDigest 核验）恢复会话 FrozenRules/RulesDigest。
	// 绝不信任可手改的 sessions/<id>.json 中的规则字节；对不上 store 快照以 store 为准。
	for _, sess := range e.sessions {
		if !sess.Frozen {
			continue
		}
		for _, runID := range sess.RunIDs {
			if sess.ID == "" {
				continue
			}
			snap, serr := e.st.LoadSessionSnapshot(runID)
			if serr != nil || len(snap.FrozenRulesJSON) == 0 {
				continue
			}
			var fr agent.FrozenRules
			if err := json.Unmarshal(snap.FrozenRulesJSON, &fr); err != nil {
				continue
			}
			sess.FrozenRules = fr
			sess.FrozenRulesJSON = append(json.RawMessage(nil), snap.FrozenRulesJSON...)
			sess.RulesDigest = store.DigestBytes(snap.FrozenRulesJSON)
			sess.Roles = make(map[string]agent.FrozenRole, len(fr.Roles))
			for _, r := range fr.Roles {
				sess.Roles[string(r.Member)] = r
			}
			break
		}
	}
	// 只有 DisableAutoResumeQueued=true 才做恢复对账/写回（默认 false 的既有恢复路径不新增磁盘写入）：
	//   - 本次把旧 queued 转 interrupted 的 run：必须写回 engine-state.json 与 meta.json；
	//   - 其它内存已呈 interrupted/needs-human 但 meta.json 仍是旧状态（例如上次在 engine-state 写成功、
	//     meta 写失败后崩溃）的 run：幂等补齐，避免永远停在磁盘不一致。
	// 写回失败（含 LoadMeta 读取/解析失败）必须让 loadFromDisk 返回错误，由 NewEngine 清理资源后失败。
	if e.disableAutoResumeQueued {
		ids := make([]string, 0, len(e.runs))
		for id := range e.runs {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			st := e.runs[id]
			mustWrite := convertedQueued[id]
			if !mustWrite {
				if !runNeedsRecoveryReconcile(st) {
					continue
				}
				meta, merr := e.st.LoadMeta(id)
				if merr != nil {
					return fmt.Errorf("load meta for recovery reconcile of run %s: %w", id, merr)
				}
				if metaMatchesRun(meta, st) {
					continue
				}
			}
			if err := e.persistRun(id); err != nil {
				return fmt.Errorf("persist recovered state for run %s: %w", id, err)
			}
		}
	}
	// 将恢复后仍为 queued 的步骤重新放回调度队列，由 canAdmit 把关依赖/写域/成员锁。
	// DisableAutoResumeQueued=true 时只入队上面显式保留的依赖等待 initial 步骤（其余旧 queued 已转
	// interrupted，绝不再入队）；这些保留步骤在依赖 published 前都会被 canAdmit 拒绝，重开不会自动执行。
	// 用 queuedStepsInOrder 而非仅 StepOrder：保留集合本身也由 queuedStepsInOrder 产生，缺 StepOrder 的
	// queued 步骤也必须一并入队，避免保留成“永不入队”的悬挂状态；默认 false 分支保持既有入队行为不变。
	if e.disableAutoResumeQueued {
		for _, st := range e.runs {
			for _, s := range queuedStepsInOrder(st) {
				if resumableQueued[st.ID+"\x00"+s.ID] {
					e.enqueueStep(st, s)
				}
			}
		}
	} else {
		for _, st := range e.runs {
			for _, id := range st.StepOrder {
				if s := st.Steps[id]; s != nil && s.Status == StepQueued {
					e.enqueueStep(st, s)
				}
			}
		}
	}
	// P4d-2：重启恢复后核对 PendingManualRework 与取消步骤/StopFacts/Scope：
	// 仅当目标步骤全部终结（cancelled/queued-cancel）且停证/Settled 满足时才创建/准入续改步骤；
	// interrupted/abandoned/unknown/未收口墓碑一律 needs-human（不自动重跑旧写者、不重复 resume）。
	// 选择：该推进独立于 DisableAutoResumeQueued —— 历史 queued 续改步骤禁用自动恢复时已被上文转 interrupted→needs-human；
	// 而「等待停证且停证已齐」的人工打回意图在 reopen 时仍自动 resume（不是恢复历史排队步骤，而是完成显式人工打回契约）。
	e.advancePendingManualRework()
	// P7f：重开/恢复时（含生产 workbench.OpenEngineApp 固定的 DisableAutoResumeQueued=true），若 opt-in run
	// 已全部 published 但终验步尚未建立（如发布后崩溃窗口），末尾 advanceFinalVerdict 补建/落盘/入队并在此
	// 立即调度，使“缺终验步”的恢复能补建并推进。
	// 若终验步已存在但落盘为 queued（创建后、enqueue 前崩溃）：默认 DisableAutoResumeQueued=false 时
	// loadFromDisk 已重新入队，这里也立即调度；生产 true 时上文既有策略已把该 queued 终验步转
	// interrupted+needs-human（本分支 hasQueued 不命中），不会自动续跑该队列窗口，也不扩大既有豁免。
	// 仅请求了自动终验且未 finished/needs-human 的 run 进入此分支；未 opt-in 的旧恢复路径行为不变。
	if e.advanceFinalVerdict() || e.hasQueuedFinalVerdictStep() {
		e.scheduleAfterChange()
	}
	// R107：终验 pass 已持久化但 main=auto 合回尚未执行的崩溃窗口，在恢复调度末尾补做一次（幂等）。
	e.replayAutoMainMerges()
	return nil
}

// queuedStepsInOrder 返回 run 中仍为 queued 的步骤，按 StepOrder 的确定性顺序排列；
// StepOrder 缺失的 queued 步骤按 ID 排序补在末尾，避免 map 遍历顺序影响转换后写出的 Reason。
func queuedStepsInOrder(st *RunState) []*Step {
	out := make([]*Step, 0)
	seen := make(map[string]bool, len(st.Steps))
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil || seen[id] || s.Status != StepQueued {
			continue
		}
		seen[id] = true
		out = append(out, s)
	}
	rest := make([]string, 0)
	for id, s := range st.Steps {
		if s != nil && !seen[id] && s.Status == StepQueued {
			rest = append(rest, id)
		}
	}
	sort.Strings(rest)
	for _, id := range rest {
		out = append(out, st.Steps[id])
	}
	return out
}

// markQueuedInterruptedPackage 同步因 DisableAutoResumeQueued 转为 interrupted 的 queued 步骤所属工作包。
// 该步骤从未启动（没有交付/没有代码写入），沿用 failStepLaunch/markPendingReworkNeedsHuman 的失败归约：
// 包标 needs-human 并写明原因、ActiveStepID 保留为该步骤；打回步骤清空 PendingRework 意图且不消耗轮次。
func (e *Engine) markQueuedInterruptedPackage(st *RunState, step *Step) {
	if step.WorkPackageID == "" {
		return
	}
	pkg := st.Packages[step.WorkPackageID]
	if pkg == nil {
		return
	}
	pkg.Status = PkgNeedsHuman
	pkg.Reason = fmt.Sprintf("重启后禁用自动恢复排队步骤：工作包排队步骤 %s（%s，原状态 queued）未自动执行，已转 interrupted 交人工处理",
		step.ID, step.Kind)
	pkg.ActiveStepID = step.ID
	if step.Kind == StepKindRework {
		e.markPendingReworkNeedsHuman(st, step)
		// 队列中的打回从未启动、未消耗轮次，但 run 已 needs-human，canAdmit 会阻止再自动派写者；
		// 不标记 RetryableRework，避免 retry.rework 派出一个永远无法准入的步骤。
		pkg.RetryableRework = false
	}
}

// runNeedsRecoveryReconcile 报告 run 的内存状态是否已含 interrupted/needs-human 事实，需要与 meta.json 对账。
func runNeedsRecoveryReconcile(st *RunState) bool {
	if st.NeedsHuman || st.State == "needs-human" {
		return true
	}
	for _, s := range st.Steps {
		if s != nil && s.Status == StepInterrupted {
			return true
		}
	}
	return false
}

// metaMatchesRun 比较 meta.json 的权威摘要（State/NeedsHuman/StepStates）与内存 run 是否一致。
// 只用于 DisableAutoResumeQueued=true 的恢复对账；不一致时由 persistRun 重写两份文件。
func metaMatchesRun(meta store.Meta, st *RunState) bool {
	if meta.State != deriveRunState(st) || meta.NeedsHuman != st.NeedsHuman {
		return false
	}
	if len(meta.StepStates) != len(st.Steps) {
		return false
	}
	for id, s := range st.Steps {
		if s == nil {
			continue
		}
		if got, ok := meta.StepStates[id]; !ok || got != s.Status {
			return false
		}
	}
	return true
}

func deriveRunState(st *RunState) string {
	if st.Finished {
		return "finished"
	}
	if st.NeedsHuman {
		return "needs-human"
	}
	for _, s := range st.Steps {
		if s.Status == StepRunning || s.Status == StepQueued || s.Status == StepCancelling {
			return "running"
		}
	}
	if st.NeedsHuman {
		return "needs-human"
	}
	return "idle"
}

func (e *Engine) rebuildProjection() {
	proj := Projection{
		Version:  e.vers,
		Sessions: make(map[string]SessionState, len(e.sessions)),
		Runs:     make(map[string]RunState, len(e.runs)),
		Facts:    make(map[string]string),
		CanAct:   true,
		ViewRefs: []string{},
	}
	sessIDs := make([]string, 0, len(e.sessions))
	for id := range e.sessions {
		sessIDs = append(sessIDs, id)
	}
	sort.Strings(sessIDs)
	for _, id := range sessIDs {
		s := e.sessions[id]
		proj.Sessions[id] = cloneSession(*s)
		if s.CurrentRunID != "" {
			proj.SessionID = s.ID
			proj.RunID = s.CurrentRunID
			proj.FrozenRules = s.FrozenRules
			proj.RulesDigest = s.RulesDigest
		}
	}
	for id, st := range e.runs {
		proj.Runs[id] = cloneRun(*st)
		proj.ViewRefs = append(proj.ViewRefs, "runs/"+id+"/meta.json", "runs/"+id+"/events.jsonl")
		for _, ab := range st.Abandonments {
			proj.Abandonments = append(proj.Abandonments, ab)
		}
	}
	// 只读卡片只从内存中的 RunState/SessionState/reviewGates 投影；不执行 Git、不读盘、不调模型。
	proj.Cards = e.buildCards()
	sort.Strings(proj.ViewRefs)
	if len(proj.Sessions) == 0 && len(proj.Runs) == 0 {
		proj.State = "empty"
		proj.Disabled = false
		proj.CanAct = true
	} else if cur := e.activeRunLocked(); cur != nil {
		proj.RunID = cur.ID
		proj.SessionID = cur.SessionID
		proj.State = deriveRunState(cur)
		proj.NeedsHuman = cur.NeedsHuman
		proj.Reason = cur.Reason
		if proj.Reason != "" {
			proj.Disabled = cur.NeedsHuman
		}
		proj.Facts["steps"] = fmt.Sprintf("%d", len(cur.Steps))
	} else {
		proj.State = "idle"
	}
	if e.progressWriteFailures > 0 {
		proj.Facts["events.progress.failed"] = fmt.Sprintf("%d", e.progressWriteFailures)
		proj.Facts["events.progress.lastError"] = e.progressWriteLastError
	}
	if e.feedWriteFailures > 0 {
		proj.Facts["feed.failed.count"] = fmt.Sprintf("%d", e.feedWriteFailures)
		proj.Facts["feed.failed.lastError"] = e.feedWriteLastError
	}
	if e.scopes != nil {
		if ts, err := e.scopes.Store().LoadTombstones(); err == nil {
			for _, t := range ts {
				proj.Tombstones = append(proj.Tombstones, store.Tombstone{
					ID: t.IntentID, DomainKind: "scope", Identity: t.RepoIdentity,
					Reason: string(t.Phase) + ": " + t.Warning, OwnerRunID: t.RunID, Released: t.Phase == ScopePhaseSettled,
				})
			}
		}
	}
	e.projMu.Lock()
	e.proj = cloneProjection(proj)
	e.projMu.Unlock()
	for _, fn := range e.opts.onPublish {
		fn(cloneProjection(proj))
	}
}

func (e *Engine) activeRunLocked() *RunState {
	var best *RunState
	for _, st := range e.runs {
		if best == nil || st.Version > best.Version || (st.Version == best.Version && st.CreatedAt.After(best.CreatedAt)) {
			best = st
		}
	}
	return best
}

func cloneProjection(p Projection) Projection {
	b, err := json.Marshal(p)
	if err != nil {
		return p
	}
	// 必须解码到零值结构：若直接 json.Unmarshal 到 p 的浅拷贝，非 nil map 会被复用，
	// 等于在 Projection() 释放读锁后改写 Engine 已发布的投影 map（并发读/写 map 崩溃）。
	var out Projection
	if err := json.Unmarshal(b, &out); err != nil {
		return p
	}
	return out
}

func cloneSession(s SessionState) SessionState {
	var out SessionState
	b, _ := json.Marshal(s)
	_ = json.Unmarshal(b, &out)
	return out
}

func cloneRun(st RunState) RunState {
	var out RunState
	b, _ := json.Marshal(st)
	_ = json.Unmarshal(b, &out)
	return out
}

func writeJSONAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-engine-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		// Windows 已有目标文件时先备份替换再回滚式清理
		bak := path + ".bak"
		_ = os.Remove(bak)
		if rerr := os.Rename(path, bak); rerr == nil {
			if rerr2 := os.Rename(tmpName, path); rerr2 == nil {
				_ = os.Remove(bak)
				return nil
			}
			_ = os.Rename(bak, path)
		}
		return err
	}
	return nil
}
