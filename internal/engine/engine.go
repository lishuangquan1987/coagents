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
	// Runner 在独立协程执行模型/工具调用；为 nil 时使用 NoopRunner（立即返回空成功）。
	Runner Runner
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

// NoopRunner 是未配置 Runner 时的占位实现，不会执行任何外部工具。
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
	runner := cfg.Runner
	if runner == nil {
		runner = NoopRunner{}
	}
	maxRounds := cfg.MaxRounds
	if maxRounds <= 0 {
		maxRounds = 3
	}
	scopeDir := cfg.ScopeDir
	if scopeDir == "" {
		scopeDir = filepath.Join(cfg.Store.Root(), "scope-barriers")
	}
	scopes, err := NewScopeManager(scopeDir)
	if err != nil {
		return nil, fmt.Errorf("open scope manager: %w", err)
	}
	e := &Engine{
		st:           cfg.Store,
		feed:         NewFeed(cfg.Store),
		runner:       runner,
		maxRounds:    maxRounds,
		repo:         cfg.Repo,
		missionRef:   cfg.MissionRef,
		scopes:       scopes,
		cmdCh:        make(chan cmdEnvelope, 256),
		evCh:         make(chan StepEvent, 512),
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
		sessions:     make(map[string]*SessionState),
		runs:         make(map[string]*RunState),
		attempts:     make(map[string]*attempt),
		ledger:       make(map[string]ledgerEntry),
		publications: make(map[string]*PublicationManager),
		reviewGates:  make(map[string]*reviewGateState),
		handlers:     make(map[string]CommandHandlerFunc),
	}
	for _, o := range opts {
		o(&e.opts)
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

// Close 停止串行 loop，等待退出后关闭 ScopeManager（不关闭外部传入的 Store）。
func (e *Engine) Close() error {
	e.closeOnce.Do(func() {
		close(e.stopCh)
		<-e.doneCh
		if e.scopes != nil {
			_ = e.scopes.Close()
		}
	})
	return nil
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
	st.State = deriveRunState(st)
	payload := persistedRun{Run: st, Ledger: e.ledgerSnapshotForRun(runID)}
	if err := writeJSONAtomic(filepath.Join(e.st.RunDir(runID), "engine-state.json"), payload); err != nil {
		return fmt.Errorf("persist engine state: %w", err)
	}
	// meta.json 同步记录状态、步骤状态与幂等命令账本（LoadMeta 每次从磁盘读取）
	if meta, err := e.st.LoadMeta(runID); err == nil {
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
		if err := writeJSONAtomic(filepath.Join(e.st.RunDir(runID), "meta.json"), meta); err != nil {
			return fmt.Errorf("persist meta state: %w", err)
		}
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
		// 重启后不自动重跑在飞执行：running/cancelling 标 interrupted；queued 保持 queued 待准入
		for _, s := range st.Steps {
			if s.Status == StepRunning || s.Status == StepCancelling {
				prevStatus := s.Status
				s.Status = StepInterrupted
				st.NeedsHuman = true
				st.Reason = "重启后存在未完成步骤，禁止自动重跑工具"
				// 真实重启节点：用确定 ID 写 system 说明（已存在同 ID 时由 helper 幂等跳过）。
				_ = e.feedInterruptedStep(st, s, prevStatus)
			} else if s.Status == StepInterrupted {
				// RecoveryService 可能已先把步骤持久化为 interrupted：这里同样保证有确定性 feed 说明；
				// 若该 ID 已有消息（此前转换时写过）则跳过，不重复/不因旧正文不同而冲突。
				st.NeedsHuman = true
				if st.Reason == "" {
					st.Reason = "重启/恢复后存在中断步骤，禁止自动重跑工具"
				}
				_ = e.feedInterruptedStep(st, s, "")
			}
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
	// 将恢复后仍为 queued 的步骤重新放回调度队列，由 canAdmit 把关依赖/写域/成员锁。
	for _, st := range e.runs {
		for _, id := range st.StepOrder {
			if s := st.Steps[id]; s != nil && s.Status == StepQueued {
				e.enqueueStep(st, s)
			}
		}
	}
	return nil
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
