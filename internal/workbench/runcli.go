package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"coagents/internal/engine"
	"coagents/internal/runlock"
	"coagents/internal/ui"
)

// P5：coagents-cli run 的真实 Engine 路径。
//
// 与桌面一样只经 OpenEngineApp 打开（数据根 .engine.lock → store → driverboot → AgentRunner/Engine → Backend），
// 再经 Backend.Submit 的既有控制面命令创建会话/发起首条输入；不实例化 LocalEngine，不读取或写入
// <GlobalDir>/runs 归档，不绕过只读默认角色限制、写计划/工作包未接线限制或数据根单实例锁。
//
// CLI 语义（不伪造 Engine 状态）：
//   - run.Finished → completed；
//   - run.NeedsHuman → needs-human（不调用 run.finish、不伪称成功）；
//   - run 无 Running/Cancelling 步骤、剩余 Queued 步骤（若有）全部在等待未发布依赖包，且仍有 pending 问题 →
//     pending-questions（不调用 run.finish，由用户经桌面/后续入口回答）；
//   - run 无 Running/Cancelling 步骤、无 pending 问题，剩余 Queued 步骤（若有）全部在等待未发布依赖包，
//     且 RunState.Packages 中存在已派发且尚未全部 PkgPublished 的工作包（PkgPending/PkgRunning/PkgReviewing/
//     PkgAwaitingReview/PkgAwaitingAcceptance/PkgPassed/PkgNeedsHuman/PkgReworking 等任何非 PkgPublished 状态）
//     → awaiting-merge（P7e）：P7d 默认单 coder 多包 depends 链里下游包 initial step 虽仍 StepQueued（等上游
//     PkgPublished）也只是依赖排队，不算活跃运行、不取消它；不调用 run.finish，run 保持未 Finished；由用户经
//     桌面/后续入口人工确认合并（待验收/合并卡）后继续；
//   - run 无 Running/Cancelling/Queued 步骤（runHasInFlightSteps==false）、无 pending 问题、全部包已 PkgPublished
//     或无包且未 Finished/NeedsHuman → 经 Engine.Submit 提交 CmdFinishRun，
//     并以 Publisher/投影确认 Finished、再只读核实 <RunDir>/engine-state.json 已落盘 Finished 后才报告 completed；
//   - ctx 超时/信号取消 → 若已确立 Finished/NeedsHuman/pending-questions/awaiting-merge 则如实返回（不 finish、
//     不取消）；否则仅对真正活跃步骤（Running/Cancelling 或可运行 queued；依赖未发布而 queued 的下游已按
//     awaiting 返回、不取消）best-effort 请求取消并短 grace 观察，不调用 run.finish，返回 cancelled/timeout
//     与 ctx.Err()。
//
// 等待由 engine.WithPublisher 的非阻塞通知驱动，ticker 仅作兜底；回调内不调用 Engine/Backend 方法。

// EngineRunOutcome 是 RunEngineTurn 对本次 run 的最终分类（CLI 退出码依据）。
type EngineRunOutcome string

const (
	// EngineRunCompleted 表示 Engine 中该 run 已真实 Finished，且已从持久化 engine-state.json 只读确认
	// Finished 已落盘（本次 finish 被接受/回放或启动时读到的 Finished 均须通过该确认）。
	EngineRunCompleted EngineRunOutcome = "completed"
	// EngineRunNeedsHuman 表示 Engine 已把该 run 归约为 needs-human（真实失败/停止未证实等）。
	EngineRunNeedsHuman EngineRunOutcome = "needs-human"
	// EngineRunPendingQuestions 表示 run 无 Running/Cancelling 步骤、剩余 Queued 步骤（若有）全部等待未发布
	// 依赖包，但仍有 pending 问题批次；未调用 run.finish，等待用户回答。
	EngineRunPendingQuestions EngineRunOutcome = "pending-questions"
	// EngineRunAwaitingMerge 表示 run 未 Finished/非 NeedsHuman、无 pending 问题；无 Running/Cancelling 步骤，
	// 且剩余 Queued 步骤（若有）全部在等待未发布依赖包（或没有 queued；依赖未发布的排队下游不算活跃运行，
	// 不取消）；同时 RunState.Packages 中存在已派发且尚未全部 PkgPublished 的工作包（例如已审阅通过停在
	// PkgPassed 等待人工确认合并，或 Pending/Running/Reviewing/AwaitingReview/AwaitingAcceptance/NeedsHuman/
	// Reworking 等任何非 Published 状态；P7d 默认单 coder depends 链中下游 WP-2 的 PackageState 可能为
	// PkgRunning 而 initial step 仍 StepQueued）。这是已确立的等待态（error 为 nil）：未调用 run.finish，
	// run 保持未 Finished、持久可恢复；CLI exit1 并提示未发布包与人工确认合并，不把它当作 completed/needs-human。
	// 若所有包已 Published（或无包），或队列中还有可运行步骤（无依赖/依赖已 Published/依赖不存在），则不是
	// awaiting-merge（前者继续既有 finish→completed，后者保持旧等待由 Engine 推进）。
	EngineRunAwaitingMerge EngineRunOutcome = "awaiting-merge"
	// EngineRunCancelled 表示调用方上下文在 run 完成前被取消（如 Ctrl+C/SIGTERM）。
	EngineRunCancelled EngineRunOutcome = "cancelled"
	// EngineRunTimeout 表示调用方上下文在 run 完成前超时（CLI -timeout）。
	EngineRunTimeout EngineRunOutcome = "timeout"
)

// EngineRunRequest 是一次 CLI 同步 Engine 轮次的输入。
type EngineRunRequest struct {
	// Dir 是 Git 工作目录（经 Backend open-workspace 校验，不是 Git 工作树会被如实拒绝）。
	Dir string
	// Role 是默认角色 ID（经 Backend 冻结；写角色/写计划/工作包未接线，会被真实拒绝且不创建会话）。
	Role string
	// Prompt 是首条输入原文（原样交给 Backend；空白会被拒绝）。
	Prompt string
	// Model 与 DriverID 是可选选择器，原样传给 Backend；空表示跟随模板/实例解析。
	Model    string
	DriverID string
	// WorkMerge 是工作包合并模式：空/“manual”=默认，审阅通过后登记待验收等待人工确认合并；
	// “auto”=显式 opt-in，由 Engine 在收齐通过的审阅分片后自动合入 mission，全部包发布后
	// 本入口再按既有完成路径请求 run.finish。其它值在打开 Engine 前直接拒绝。
	WorkMerge string
	// MainMerge 是主分支合并模式：空/“manual”=默认，终验 pass 后也绝不自动合回主分支；
	// “auto”=显式 opt-in（CLI -main auto），冻结 merge 文本写入 work=<work>,main=auto，只有 plan
	// finalVerdict:true 且权威终验逐 AC pass 后才由 Engine 自动把 mission 合回工作区主分支。
	// 其它值在打开 Engine 前直接拒绝；M3 UI 暂未暴露该选择器（当前仅 CLI/直传可 opt-in）。
	MainMerge string
	// App 是 OpenEngineApp 的完整启动配置：DataRoot/GlobalDir/PermissionModes/AutoScan 由 CLI 解析，
	// 测试/嵌入方可注入 Instances/Agents/Manifests/DriverRoot/ManifestDir/MissionRef/Workspaces 等接缝。
	App EngineAppOptions
}

// EngineRunPackage 是 EngineRunResult 中列出的一个真实未发布工作包（ID 与 PackageState.Status 原文）。
type EngineRunPackage struct {
	ID     string
	Status string
}

// EngineRunResult 是一次 RunEngineTurn 观察到的真实 Engine 事实快照；所有字段均来自 Engine.Projection()
// 或 Backend 控制面的真实结果，不合成、不猜测。
type EngineRunResult struct {
	RunID     string
	SessionID string
	// Outcome 是本次分类；即使 Outcome 非 completed，error 也可能为 nil（run 已抵达确定终态/等待态）。
	// 调用方必须同时检查 Outcome 与 error：只有 Completed 且 error==nil 才算成功。Outcome==completed
	// 仅在内存投影与磁盘 engine-state.json 均确认 run.Finished==true 时出现；无法确认落盘时不给 completed。
	Outcome EngineRunOutcome
	// State 是 run.State 的真实归约值（如 finished/needs-human/idle/running）。
	State      string
	Steps      int
	Finished   bool
	NeedsHuman bool
	// Reason 是 run.Reason 原文（needs-human 等的真实诊断，可能为空）。
	Reason string
	// PendingQuestions 是 Questions 中 Status=="pending" 的真实批次数。
	PendingQuestions int
	// AwaitingPackages 列出 RunState.Packages 中 Status != engine.PkgPublished 的已派发包（ID/Status 真实值，
	// 按 PackageOrder 稳定顺序；PackageOrder 未列出的按 ID 升序补末尾；nil 包跳过）。无未发布包时为 []。
	// Outcome==awaiting-merge 时它是未合并判断的真实依据；其它 Outcome 也如实填充（如 needs-human 时未发布包
	// 仍列在此）。CLI 仅在 awaiting-merge 时用 ID[status] 提示人工确认合并。
	AwaitingPackages []EngineRunPackage
	// FinalVerdict* 是 P7f opt-in 自动 analyst 终验的真实状态（来自 RunState 持久化字段，原样暴露给调用方/测试；
	// 未 opt-in 时为零值）。Overall 只有通过权威校验后才是 "pass"；不自动 finish，仍需显式 run.finish。
	FinalVerdictRequested bool
	FinalVerdictStepID    string
	FinalVerdictOverall   string
	FinalVerdictDigest    string
	FinalVerdictReason    string
	// MainMerge* 是 main=auto 的真实结果（来自 RunState 持久化字段；main=manual 或未尝试时为空）。Status 为
	// merged 或 refused/needs-human 等 MergeMain 决策状态；SHA 仅真实合回时非空；Reason 记录拒绝/失败原因。
	MainMergeStatus string
	MainMergeSHA    string
	MainMergeReason string
	// Final 是 StepOrder 中最后一个 Status==done 且 Final 非空的步骤原文（不合成、不跨步骤拼接）。
	// needs-human/pending-questions/awaiting-merge 下它可能仍是真实步骤文本；CLI 只在 completed 时把它作为
	// 结果打印。
	Final string
	// Warnings 是取消请求/清理过程中的非致命诊断（绝不把超时/取消变成成功，也不掩盖真实错误）。
	Warnings []string
}

const (
	engineRunPollInterval = 100 * time.Millisecond
	// engineRunCancelGrace 是 ctx 结束后等待取消真实步骤收口的上限（用独立 cleanup context，不受已结束的 ctx 影响）。
	engineRunCancelGrace = 5 * time.Second
	// engineRunFinishCommandPrefix 是首次 run.finish 的确定性命令 ID 前缀：ID == "cli-finish-"+runID。
	// 仅当该命令被 in-flight 拒绝（Engine 会缓存 rejected 回执）后才使用 -<attempt> 后缀的新 ID 重试。
	engineRunFinishCommandPrefix = "cli-finish-"
	// engineQuestionPending 与 engine 的 questionPending 常量同值（engine 未导出该常量）。
	engineQuestionPending = "pending"
)

// RunEngineTurn 打开 EngineApp（唯一入口 OpenEngineApp），经 Backend 在 Dir 新建/选择工作会话并同步
// 执行一轮首条输入，直到目标 run 抵达真实终态/等待态或 ctx 结束；无论成功、失败、取消、超时都先
// app.Close() 再返回（释放 Engine/Agents/Store/数据根锁）。
//
// 流程：open-workspace → 取 Backend.Projection().ActiveSessionID → submit-input → 在 Engine.Projection()
// 中按 SessionID==active 且提交前不存在定位唯一新 run。写角色/无工作包/锁冲突/无可用驱动等 Backend 或
// OpenEngineApp 的真实错误原样包装返回（errors.Is 保留 runlock.ErrLocked / ErrNoUsableDriver 等）。
//
// 终态/等待态判定优先级：Finished → completed；NeedsHuman → needs-human；无 Running/Cancelling 步骤且剩余
// Queued 步骤（若有）全部在等待未发布依赖包、存在 pending QuestionRequest → pending-questions（不 finish）；
// 同一「仅依赖排队（或 none）」步骤条件且无 pending、RunState.Packages 存在任一非 PkgPublished 的已派发包
// （遍历 PackageOrder/Packages 真实状态；全部 Published 才算完成）→ awaiting-merge（不 finish、不取消依赖
// 排队，run 保持未 Finished）；只有 runHasInFlightSteps==false（无 queued/running/cancelling）、无 pending、全部包
// PkgPublished（或无包）且未 Finished/NeedsHuman 时才提交 engine.CmdFinishRun（ID 确定性 "cli-finish-"+runID，
// FinishRunPayload{RunID:runID}）并在 Publisher/投影确认 Finished 后，再只读读取 <RunDir>/engine-state.json
// 确认 run.Finished 已真实落盘才 completed；若 finish 返回错误而磁盘未确认 Finished（例如先改内存后
// persistRun 失败），返回错误且绝不报告 completed。若 finish 因并发在飞步骤被拒（Engine 缓存 rejected 回执），
// 回到等待循环、在飞行步骤消退后用新尝试 ID 重试，绝不误报成功或把 reject 当成终态。
//
// ctx 检查覆盖多个窄窗：入口（Open 前）；OpenEngineApp 成功后、任何提交前；open-workspace 后、submit-input
// 前；wait 循环顶（终态/等待态检查之后、ctx 取消与 finish 之前）；以及真正 Engine.Submit(CmdFinishRun) 紧前。
// Open 后或提交输入前发现 ctx 已结束：返回 cancelled/timeout 结果 + 包装 ctx.Err（不提交输入），defer Close
// 释放锁。等待态优先于 ctx 取消：ctx 已结束时若已能从真实状态判定 pending-questions/awaiting-merge，同样
// 不 finish、按等待态返回；否则照旧请求取消在飞步骤并返回 cancelled/timeout。
//
// ctx 在 run 完成后结束/运行中结束：语义按 run 真实状态区分——若已确立 Finished/NeedsHuman/pending-questions/
// awaiting-merge（包括恰在 ctx 结束时由投影/取消入口重查发现），如实返回对应终态/等待态，不 finish、不取消；
// 否则若仍有真正活跃步骤（Running/Cancelling 或可运行 queued；依赖未发布的 queued 已按 awaiting 返回，不会
// 取消），经 Backend.Submit cancel 请求真实 step cancel（失败记入 Warnings，不伪装成功），用独立 cleanup
// context 短 grace 观察收口，不调用 run.finish，返回 Outcome cancelled/timeout 与包装 ctx.Err() 的错误
// （errors.Is context.Canceled/DeadlineExceeded）。若上下文结束时 run 已真实 Finished 且磁盘确认落盘，则如实
// 返回 completed。
//
// 返回值：error 非 nil 表示无法确立/完成结果或资源释放失败；needs-human/pending-questions/awaiting-merge 是
// 已确立的非成功 Outcome，error 通常为 nil，调用方按 Outcome 判非成功。成功完成但 app.Close 失败时返回
// completed + 关闭错误（错误不会被吞掉）。
func RunEngineTurn(ctx context.Context, req EngineRunRequest) (result *EngineRunResult, runErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cerr := ctx.Err(); cerr != nil {
		return &EngineRunResult{Outcome: engineRunOutcomeForContext(cerr)},
			fmt.Errorf("run: 引擎轮次启动前上下文已结束: %w", cerr)
	}
	workMerge, werr := normalizeWorkMerge(req.WorkMerge)
	if werr != nil {
		return nil, fmt.Errorf("run: %w", werr)
	}
	req.WorkMerge = workMerge
	mainMerge, merr := normalizeMainMerge(req.MainMerge)
	if merr != nil {
		return nil, fmt.Errorf("run: %w", merr)
	}
	req.MainMerge = mainMerge

	opts := req.App
	notify := make(chan struct{}, 1)
	userObserver := opts.OnProjection
	opts.OnProjection = func(p engine.Projection) {
		// 先调用调用方观察者，再唤醒内部等待者：观察者可能取消 ctx/记录事实，等待者醒来时应能看到其效果，
		// 避免 notify 先到导致等待者在观察者动作前抢先提交命令。两者都必须非阻塞（文档约定）。
		if userObserver != nil {
			userObserver(p)
		}
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	app, oerr := OpenEngineApp(ctx, opts)
	if oerr != nil {
		switch {
		case errors.Is(oerr, runlock.ErrLocked):
			return nil, fmt.Errorf("run: 同一 engine 数据根正被占用，未启动（<DataRoot>/.engine.lock 互斥；请关闭占用该数据根的桌面 -backend engine 或其它 CLI run，或用 -data-dir 指定独立数据根后重试）: %w", oerr)
		case errors.Is(oerr, ErrNoUsableDriver):
			// ErrNoUsableDriver 已带 scan/证书/权限映射提示，保留 sentinel 供调用方判断。
			return nil, fmt.Errorf("run: %w", oerr)
		default:
			return nil, fmt.Errorf("run: 打开 engine 后端失败: %w", oerr)
		}
	}

	// defer 保证成功/失败/取消/超时（含提前 return）都统一释放 Engine/Agents/Store/数据根锁；
	// 关闭错误不吞：与主错误 errors.Join，或作为成功结果的错误返回（CLI 不会把资源释放失败当成功）。
	defer func() {
		if closeErr := app.Close(); closeErr != nil {
			closeErr = fmt.Errorf("run: 关闭 engine app 失败: %w", closeErr)
			if runErr != nil {
				runErr = errors.Join(runErr, closeErr)
			} else {
				runErr = closeErr
			}
		}
	}()
	if cerr := ctx.Err(); cerr != nil {
		// OpenEngineApp 期间（如首次 NewEngine 的投影发布/磁盘恢复）ctx 可能已结束：不再 open-workspace/
		// submit-input，释放锁后如实返回取消/超时。
		return &EngineRunResult{Outcome: engineRunOutcomeForContext(cerr)},
			fmt.Errorf("run: 打开 engine 后端后上下文已结束，未提交任何输入（已释放数据根锁）: %w", cerr)
	}
	return runEngineTurnOnOpenApp(ctx, app, req, notify)
}

// runEngineTurnOnOpenApp 在已打开的 EngineApp 上执行一次同步轮次；不负责 Close（由 RunEngineTurn 统一释放）。
func runEngineTurnOnOpenApp(ctx context.Context, app *EngineApp, req EngineRunRequest, notify <-chan struct{}) (*EngineRunResult, error) {
	if err := app.Backend.Submit(ui.Command{
		Kind: "open-workspace", Workspace: req.Dir, Role: req.Role, Model: req.Model, DriverID: req.DriverID,
	}); err != nil {
		return nil, fmt.Errorf("run: 打开工作区失败: %w", err)
	}
	active := strings.TrimSpace(app.Backend.Projection().ActiveSessionID)
	if active == "" {
		return nil, errors.New("run: 打开工作区后没有活动会话，未提交输入")
	}
	if cerr := ctx.Err(); cerr != nil {
		// ctx 可能在 open-workspace（真实 Git 校验）期间结束：不提交 submit-input，不创建/冻结会话。
		return &EngineRunResult{Outcome: engineRunOutcomeForContext(cerr)},
			fmt.Errorf("run: 提交输入前上下文已结束（未提交输入、未创建/冻结会话）: %w", cerr)
	}

	before := app.Engine.Projection()
	beforeRuns := make(map[string]struct{}, len(before.Runs))
	for id := range before.Runs {
		beforeRuns[id] = struct{}{}
	}
	if err := app.Backend.Submit(ui.Command{
		Kind: "submit-input", SessionID: active, Workspace: req.Dir, Role: req.Role,
		Model: req.Model, DriverID: req.DriverID, WorkMerge: req.WorkMerge, MainMerge: req.MainMerge, Text: req.Prompt,
	}); err != nil {
		return nil, fmt.Errorf("run: 提交输入失败: %w", err)
	}
	// submit-input 成功的 Backend 契约同时包含「本地草稿已移除、active 指向真实冻结会话」；此处复核同一
	// 不变量：若同 ID 草稿仍残留（即使被 Engine 会话投影遮蔽），不能报告成功。
	app.Backend.mu.Lock()
	_, staleDraft := app.Backend.drafts[active]
	app.Backend.mu.Unlock()
	if staleDraft {
		return nil, fmt.Errorf("run: 提交输入成功后本地草稿 %s 仍残留（Backend 未清理），拒绝报告成功", active)
	}

	after := app.Engine.Projection()
	newRunIDs := make([]string, 0, 1)
	for id, run := range after.Runs {
		if run.SessionID != active {
			continue
		}
		if _, existed := beforeRuns[id]; !existed {
			newRunIDs = append(newRunIDs, id)
		}
	}
	sort.Strings(newRunIDs)
	if len(newRunIDs) != 1 {
		return nil, fmt.Errorf("run: 提交输入成功但未能唯一定位本次新建 run（session=%s，新 run 数=%d，ids=%v）", active, len(newRunIDs), newRunIDs)
	}
	return waitEngineRun(ctx, app, active, newRunIDs[0], notify)
}

// waitEngineRun 是通知 + ticker 兜底 + ctx 的等待循环；只在真实终态/等待态或 ctx 结束时返回。
func waitEngineRun(ctx context.Context, app *EngineApp, sessionID, runID string, notify <-chan struct{}) (*EngineRunResult, error) {
	ticker := time.NewTicker(engineRunPollInterval)
	defer ticker.Stop()

	finishAttempts := 0
	for {
		p := app.Engine.Projection()
		run, ok := p.Runs[runID]
		if !ok {
			return nil, fmt.Errorf("run: Engine 投影中找不到本次 run %s", runID)
		}
		if run.Finished {
			return completedRunResult(app, run, nil)
		}
		if run.NeedsHuman {
			res := newEngineRunResult(run, EngineRunNeedsHuman)
			return &res, nil
		}
		inFlight := runHasInFlightSteps(run)
		pending := pendingQuestionCount(run)
		// 等待态判定不看「queued 即活跃」：P7d 默认单 coder 的 depends 链里，下游包 initial step 仍 StepQueued
		// （等待依赖包 published），Task/owner 上游已审阅通过 PkgPassed 待人工合并。只有无 Running/Cancelling 且
		// 所有 Queued 步骤都在等待未发布依赖包（或没有 queued）时，才可判 pending-questions/awaiting-merge；
		// 仍有可运行 queued（无 Depends/依赖全 Published/依赖包不存在）保持旧等待，让 Engine 推进。
		waitingOnly := runOnlyWaitingOnUnpublishedDeps(run)
		if pending > 0 && waitingOnly {
			res := newEngineRunResult(run, EngineRunPendingQuestions)
			return &res, nil
		}
		// P7e：存在已派发且未全部 PkgPublished 的包，且步骤层面只剩等待未发布依赖的 queued（或 none）→
		// awaiting-merge；绝不提交 run.finish，也不取消这些 queued 下游步骤。全部 Published 或无包才继续。
		if runAwaitsPackageMerge(run) {
			res := newEngineRunResult(run, EngineRunAwaitingMerge)
			return &res, nil
		}

		// 终态/等待态之外，若 ctx 已结束（包括在等待 select 中 ctx.Done 与 notify/ticker 同时就绪而选中后者），
		// 必须先走真实取消路径，绝不能在 ctx 结束后再提交 run.finish。已能判定 pending-questions/
		// awaiting-merge 时上面已按等待态返回（不 finish），不会被取消覆盖。
		if ctx.Err() != nil {
			return cancelEngineRun(ctx, app, sessionID, runID, notify)
		}

		if !inFlight {
			// P7f：声明了 finalVerdict:true 的自动 plan 必须等待终验 pass 才允许提交 run.finish。
			// 终验步 queued/running 时已由 inFlight 挡住；这里额外防「全部 published 通知早于终验步创建」的
			// 窗口（此时 inFlight=false、Overall 尚未 pass）：绝不提前 finish，继续等 Engine 补建并推进终验。
			// 合法 fail/无效/缺失由 Engine 归约为 NeedsHuman，循环顶已按 needs-human 返回。
			if runFinalVerdictBlockedReason(run) != "" {
				select {
				case <-notify:
				case <-ticker.C:
				case <-ctx.Done():
				}
				continue
			}
			// 无在飞、无 pending、未 Finished/NeedsHuman：请求 Engine 完成 run。只有投影与磁盘
			// engine-state.json 均确认 Finished 才 completed。
			cmdID := engineRunFinishCommandPrefix + runID
			if finishAttempts > 0 {
				cmdID = fmt.Sprintf("%s%s-%d", engineRunFinishCommandPrefix, runID, finishAttempts)
			}
			payload, merr := json.Marshal(engine.FinishRunPayload{RunID: runID})
			if merr != nil {
				return nil, fmt.Errorf("run: 编码 run.finish payload 失败: %w", merr)
			}
			// 真正提交 finish 紧前再查一次：若 ctx 已结束，回循环顶部让既有终态/等待态（Finished/NeedsHuman/
			// pending-questions/awaiting-merge）优先返回；否则顶部 ctx 检查走 cancelEngineRun 取消语义，绝不在此提交 run.finish。
			if ctx.Err() != nil {
				continue
			}
			cmdRes, cmdErr := app.Engine.Submit(engine.Command{
				ID: cmdID, RunID: runID, Kind: engine.CmdFinishRun, Payload: payload,
			})
			finishAttempts++
			if cmdErr == nil && cmdRes.Accepted {
				// Engine.Submit 返回前已 rebuildProjection；回到循环顶部按投影确认 Finished。
				continue
			}

			// finish 未被接受或返回错误：重读投影判断是否只是状态竞态（如运行中又有步骤被准入）。
			p2 := app.Engine.Projection()
			run2, ok2 := p2.Runs[runID]
			if !ok2 {
				return nil, fmt.Errorf("run: 请求结束 run 后 Engine 投影中找不到 run %s", runID)
			}
			if run2.Finished {
				// 内存投影已 Finished 不代表已落盘（cmdFinishRun 先改内存再 persistRun）：必须只读核实
				// <RunDir>/engine-state.json 的 run.Finished 为 true 才能报告 completed。
				res, confirmErr := completedRunResult(app, run2, nil)
				if confirmErr != nil {
					if cmdErr != nil {
						return nil, errors.Join(
							fmt.Errorf("run: 结束 run %s 失败（run.finish）: %w", runID, cmdErr), confirmErr)
					}
					return nil, confirmErr
				}
				if cmdErr != nil {
					// run.finish 已把状态推进到 Finished 且磁盘确认落盘，但命令收尾返回了真实错误（如 ledger
					// 持久化失败）：事实按 completed 报告，同时不吞掉命令错误。
					return res, fmt.Errorf("run: 结束 run %s 后 Engine 返回错误（状态已 Finished 且已确认持久落盘）: %w", runID, cmdErr)
				}
				return res, nil
			}
			if run2.NeedsHuman {
				res := newEngineRunResult(run2, EngineRunNeedsHuman)
				return &res, nil
			}
			// 步骤层面若仍有 Running/Cancelling 或可运行 queued（无 Depends/依赖已 Published/依赖包不存在），
			// 回等待循环让 Engine 推进（下一次无在飞检查用新尝试 ID，因为被 in-flight 拒绝的回执可能已被
			// Engine ledger 缓存）。只有「仅剩等待未发布依赖的 queued（或 none）」才可判等待态。
			if !runOnlyWaitingOnUnpublishedDeps(run2) {
				continue
			}
			if pendingQuestionCount(run2) > 0 {
				res := newEngineRunResult(run2, EngineRunPendingQuestions)
				return &res, nil
			}
			if runAwaitsPackageMerge(run2) {
				res := newEngineRunResult(run2, EngineRunAwaitingMerge)
				return &res, nil
			}
			// 真实 finish 失败（如持久化失败）：如实返回错误，绝不误报 completed/终态。
			if cmdErr != nil {
				return nil, fmt.Errorf("run: 结束 run %s 失败（run.finish）: %w", runID, cmdErr)
			}
			reason := strings.TrimSpace(cmdRes.Reason)
			if reason == "" {
				reason = "Engine 未说明原因"
			}
			return nil, fmt.Errorf("run: 结束 run %s 被拒绝（status=%s）: %s", runID, cmdRes.Status, reason)
		}

		select {
		case <-notify:
		case <-ticker.C:
		case <-ctx.Done():
			// 不直接进入取消：回循环顶部重读投影，让已确立的 Finished/NeedsHuman/pending-questions/
			// awaiting-merge 优先返回（例如审阅刚 pass 待人工合并时 ctx 结束，应按 awaiting-merge 而不
			// 是 cancelled/timeout，且绝不 finish）。仍无等待/终态时由顶部 ctx 检查走取消路径。
			continue
		}
	}
}

// cancelEngineRun 在 ctx 结束且 run 未完成时先重查已确立的终态/等待态，否则请求取消真正活跃步骤并短 grace
// 观察收口；绝不调用 run.finish，也不取消仅在等待未发布依赖的 queued 下游。
func cancelEngineRun(ctx context.Context, app *EngineApp, sessionID, runID string, notify <-chan struct{}) (*EngineRunResult, error) {
	ctxErr := ctx.Err()
	if ctxErr == nil {
		ctxErr = context.Canceled
	}
	outcome := engineRunOutcomeForContext(ctxErr)

	// 上下文结束的同一瞬间 run 可能已真实 Finished/NeedsHuman，或已落到 pending-questions/awaiting-merge：
	// 已确立的终态/等待态优先如实返回，不误标 cancelled/timeout，也绝不 finish。
	p := app.Engine.Projection()
	if run, ok := p.Runs[runID]; ok {
		if run.Finished {
			res, cerr := completedRunResult(app, run, nil)
			if cerr != nil {
				return nil, errors.Join(cerr, fmt.Errorf("run: run %s 在完成前上下文已结束: %w", runID, ctxErr))
			}
			return res, nil
		}
		if run.NeedsHuman {
			// 与 wait 循环顶一致：NeedsHuman 是 Engine 对 run 的终态分类，不论是否仍有在飞步骤都如实返回；
			// 在飞 attempts 由 RunEngineTurn 的 defer Close 取消并等待，不在该分支伪造成功/继续。
			res := newEngineRunResult(run, EngineRunNeedsHuman)
			return &res, nil
		}
		// 仅当步骤层面只剩等待未发布依赖的 queued（或 none）时，才把 RunState 的未发布包/pending 判为等待态；
		// 仍存在真正在飞（Running/Cancelling 或可运行 queued）时走下面的真实取消路径。依赖排队不触发取消。
		if runOnlyWaitingOnUnpublishedDeps(run) {
			if pendingQuestionCount(run) > 0 {
				res := newEngineRunResult(run, EngineRunPendingQuestions)
				return &res, nil
			}
			if runAwaitsPackageMerge(run) {
				res := newEngineRunResult(run, EngineRunAwaitingMerge)
				return &res, nil
			}
		}
	}

	var warnings []string
	if run, ok := p.Runs[runID]; ok && runHasInFlightSteps(run) {
		// 仍有真正活跃步骤（Running/Cancelling，或可运行 queued；依赖未发布的 queued 已在上面按 awaiting 返回，
		// 不会到达这里被取消）：best-effort 映射为 step.cancel；失败只作真实诊断，不吞成成功。
		if cerr := app.Backend.Submit(ui.Command{
			Kind: "cancel", SessionID: sessionID, Fields: map[string]string{"runId": runID},
		}); cerr != nil {
			warnings = append(warnings, fmt.Sprintf("请求取消在飞步骤失败: %v", cerr))
		}

		// ctx 已结束：用独立 cleanup context 做有界观察（最多 engineRunCancelGrace），
		// 让 Runner 观察到取消并让 Engine 归约真实取消结果，再交给 RunEngineTurn 的 Close。
		grace, cancelGrace := context.WithTimeout(context.Background(), engineRunCancelGrace)
		graceTicker := time.NewTicker(engineRunPollInterval)
	graceLoop:
		for {
			cur := app.Engine.Projection()
			r, ok := cur.Runs[runID]
			if !ok || r.Finished || r.NeedsHuman || !runHasInFlightSteps(r) {
				break graceLoop
			}
			select {
			case <-notify:
			case <-graceTicker.C:
			case <-grace.Done():
				break graceLoop
			}
		}
		graceTicker.Stop()
		cancelGrace()
	}

	final := app.Engine.Projection()
	if run, ok := final.Runs[runID]; ok && run.Finished {
		// 极少数情况下外部/并发方在 grace 内真实完成了 run：仍以真实 Finished（且磁盘确认落盘）为准；
		// 无法确认持久化时不给 completed。
		res, cerr := completedRunResult(app, run, warnings)
		if cerr != nil {
			return nil, errors.Join(cerr, fmt.Errorf("run: run %s 在完成前上下文已结束: %w", runID, ctxErr))
		}
		return res, nil
	}
	res := EngineRunResult{RunID: runID, SessionID: sessionID, Outcome: outcome, Warnings: warnings}
	if run, ok := final.Runs[runID]; ok {
		res = newEngineRunResult(run, outcome)
		res.Warnings = warnings
	}
	return &res, fmt.Errorf("run: run %s 在完成前上下文已结束（已 best-effort 请求取消真实在飞步骤，未调用 run.finish，未伪造最终结果）: %w", runID, ctxErr)
}

// engineRunOutcomeForContext 把 ctx 错误映射为 CLI 分类（超时 → timeout，其它取消 → cancelled）。
func engineRunOutcomeForContext(err error) EngineRunOutcome {
	if errors.Is(err, context.DeadlineExceeded) {
		return EngineRunTimeout
	}
	return EngineRunCancelled
}

// runHasInFlightSteps 严格按 Engine cmdFinishRun 的同口径：仅 queued/running/cancelling 步骤视为在飞。
func runHasInFlightSteps(run engine.RunState) bool {
	for _, s := range run.Steps {
		if s == nil {
			continue
		}
		switch s.Status {
		case engine.StepQueued, engine.StepRunning, engine.StepCancelling:
			return true
		}
	}
	return false
}

// stepWaitsOnUnpublishedPackage 报告一个 queued 步骤是否确实在等待未发布的依赖包：其 Depends 中至少有一个
// 包存在于 run.Packages 且 Status != engine.PkgPublished。无 Depends、依赖全 Published 或依赖包不存在 → false
// （这类 queued 步骤可被 Engine 调度推进，不能当作 awaiting-merge 的阻塞依赖）。
func stepWaitsOnUnpublishedPackage(run engine.RunState, step *engine.Step) bool {
	if step == nil {
		return false
	}
	for _, depID := range step.Depends {
		pkg, ok := run.Packages[depID]
		if ok && pkg != nil && pkg.Status != engine.PkgPublished {
			return true
		}
	}
	return false
}

// runOnlyWaitingOnUnpublishedDeps 报告 run 当前没有 Running/Cancelling 步骤，且所有仍然 Queued 的步骤都在
// 等待未发布的依赖包（没有 Queued 时自然成立）。任一 Queued 步骤无 Depends、依赖全 Published 或依赖包不
// 存在 → false（保持旧等待，让 Engine 推进可运行步骤）；任何 Running/Cancelling → false。
// 这是 P7e-2 修订的等待态判定：P7d 默认单 coder 多包 depends 链里，下游包的 initial step 仍 StepQueued
// 等待上游包 PkgPublished，但并非真正活跃运行；不能因为它 queued 就永不判 awaiting，也不能取消它。
// 调用方仍需自行处理 Finished/NeedsHuman/pending；本 helper 只描述「步骤层面是否只剩等待未发布依赖」。
func runOnlyWaitingOnUnpublishedDeps(run engine.RunState) bool {
	for _, s := range run.Steps {
		if s == nil {
			continue
		}
		switch s.Status {
		case engine.StepRunning, engine.StepCancelling:
			return false
		case engine.StepQueued:
			if !stepWaitsOnUnpublishedPackage(run, s) {
				return false
			}
		}
	}
	return true
}

// runAwaitsPackageMerge 是 awaiting-merge 的真实状态判定：存在未全部 PkgPublished 的已派发包，且步骤层面
// 只剩「等待未发布依赖包的 Queued 步骤」或没有 queued/running/cancelling（runOnlyWaitingOnUnpublishedDeps）。
// 若所有包已 Published → false（全部 Published 后继续既有 finish→completed）；若队列中还有可运行步骤
// （无 Depends/依赖已 Published/依赖包不存在）或存在 Running/Cancelling → false（保持旧等待/不 finish）。
// 调用方须先处理 Finished/NeedsHuman/pending-questions；本 helper 只供等待态判定，不替代 runHasInFlightSteps
// 的 finish 门禁（finish 仍只在 runHasInFlightSteps==false 且全部包 Published/无包时提交）。
func runAwaitsPackageMerge(run engine.RunState) bool {
	if len(unpublishedPackages(run)) == 0 {
		return false
	}
	return runOnlyWaitingOnUnpublishedDeps(run)
}

// pendingQuestionCount 统计该 run 中 Status=="pending" 的问题批次数（真实字段）。
func pendingQuestionCount(run engine.RunState) int {
	n := 0
	for _, q := range run.Questions {
		if q.Status == engineQuestionPending {
			n++
		}
	}
	return n
}

// runFinishBlockedReason 是显式 finish-run（M3“完成本次运行”）的资格判定，只读、无副作用；返回空
// 表示当前 run 可由用户显式请求结束，否则按固定顺序返回真实中文阻断原因（不改 CLI wait 循环）。
// 口径与 Engine cmdFinishRun 的在飞步骤门禁一致，并保守阻断 pending questions / awaiting-merge /
// 人工打回 / 取消未收口等尚未交付完成的 run；CanFinish 仅由此 helper 决定，绝不自动提交 run.finish。
func runFinishBlockedReason(run engine.RunState) string {
	if run.Finished || run.State == "finished" {
		return "本次运行已完成（finished），不能重复结束"
	}
	// P7f opt-in 自动终验门禁：只要声明了 finalVerdict:true 且终验 Overall 未达到 pass，就绝不允许显式结束。
	// 放在 needs-human 之前，使用户看到具体“自动终验未通过/尚未完成”原因；未 opt-in（Requested=false）时
	// 本段恒为空，P54 旧矩阵与所有旧行为完全不变。
	if reason := runFinalVerdictBlockedReason(run); reason != "" {
		return reason
	}
	if run.NeedsHuman || run.State == "needs-human" {
		return "本次运行处于 needs-human（等待人工处理），不能结束"
	}
	if runHasInFlightSteps(run) {
		return "仍有排队、运行中或取消中的步骤（queued/running/cancelling），不能结束本次运行"
	}
	if pendingQuestionCount(run) > 0 {
		return "仍有待回答的问题（pending questions），暂不能结束本次运行"
	}
	if runAwaitsPackageMerge(run) {
		return "仍有未发布的工作包待合并或验收（awaiting-merge），暂不能结束本次运行"
	}
	if run.PendingManualRework != nil {
		return "仍有人工打回或续改待办（PendingManualRework），暂不能结束本次运行"
	}
	if st := runStatus(run); st == "cancelling" || st == "cancelled" {
		return "当前运行取消尚未收口或已取消（" + st + "），不能结束本次运行"
	}
	return ""
}

// runFinalVerdictBlockedReason 是 P7f finish 门禁的唯一判定：FinalVerdictRequested && Overall!="pass" 即阻断；
// 未请求或已 pass 返回空。覆盖终验步尚未建立（发布通知早于创建窗口）、排队/运行中、合法 fail、无效/缺失
// 导致的 needs-human，以及异常 Overall 值；只读、无副作用。即使已 pass 也绝不自动 finish。
func runFinalVerdictBlockedReason(run engine.RunState) string {
	if !run.FinalVerdictRequested || run.FinalVerdictOverall == "pass" {
		return ""
	}
	status := "自动终验尚未完成"
	switch {
	case run.FinalVerdictOverall == "fail":
		status = "自动终验未通过"
		if run.NeedsHuman {
			status += "（已交 needs-human）"
		}
	case run.FinalVerdictOverall != "":
		status = fmt.Sprintf("自动终验状态异常（%q，非合法 pass/fail）", run.FinalVerdictOverall)
	case run.NeedsHuman:
		status = "自动终验未通过或未产生有效结果（已交 needs-human）"
	case run.FinalVerdictStepID == "":
		status = "自动终验尚未完成（终验步骤尚未建立）"
	default:
		status = "自动终验尚未完成（终验步骤尚未完成）"
	}
	reason := "本次运行要求自动终验（finalVerdict），" + status + "，不能结束本次运行"
	if r := strings.TrimSpace(run.FinalVerdictReason); r != "" && !strings.Contains(reason, r) {
		reason += "：" + r
	}
	return reason
}

// lastDoneFinal 按 StepOrder 取最后一个 Status==done 且 Final 非空步骤的 Final 原文；不合成、不裁剪。
func lastDoneFinal(run engine.RunState) string {
	final := ""
	for _, id := range run.StepOrder {
		s := run.Steps[id]
		if s == nil || s.Status != engine.StepDone || s.Final == "" {
			continue
		}
		final = s.Final
	}
	return final
}

// unpublishedPackages 从真实 RunState.Packages/PackageOrder 列出所有 Status != engine.PkgPublished 的已派发包，
// 返回按 PackageOrder 顺序的 {ID,Status}（nil 条目/重复 ID 跳过；PackageOrder 未列出的按 ID 升序补末尾）。
// 仅用于 CLI 的 awaiting-merge 判定/提示，不依赖 UI 投影或卡片。
func unpublishedPackages(run engine.RunState) []EngineRunPackage {
	out := make([]EngineRunPackage, 0)
	seen := make(map[string]struct{}, len(run.Packages))
	for _, id := range run.PackageOrder {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		pkg := run.Packages[id]
		if pkg == nil || pkg.Status == engine.PkgPublished {
			continue
		}
		out = append(out, EngineRunPackage{ID: id, Status: pkg.Status})
	}
	rest := make([]string, 0)
	for id := range run.Packages {
		if _, ok := seen[id]; ok {
			continue
		}
		rest = append(rest, id)
	}
	sort.Strings(rest)
	for _, id := range rest {
		pkg := run.Packages[id]
		if pkg == nil || pkg.Status == engine.PkgPublished {
			continue
		}
		out = append(out, EngineRunPackage{ID: id, Status: pkg.Status})
	}
	return out
}

// newEngineRunResult 从真实 RunState 构建结果（Outcome 由调用方按终态/等待态判定传入）。
func newEngineRunResult(run engine.RunState, outcome EngineRunOutcome) EngineRunResult {
	return EngineRunResult{
		RunID: run.ID, SessionID: run.SessionID, Outcome: outcome, State: run.State,
		Steps: len(run.Steps), Finished: run.Finished, NeedsHuman: run.NeedsHuman,
		Reason: run.Reason, PendingQuestions: pendingQuestionCount(run),
		AwaitingPackages: unpublishedPackages(run), Final: lastDoneFinal(run),
		FinalVerdictRequested: run.FinalVerdictRequested, FinalVerdictStepID: run.FinalVerdictStepID,
		FinalVerdictOverall: run.FinalVerdictOverall, FinalVerdictDigest: run.FinalVerdictDigest,
		FinalVerdictReason: run.FinalVerdictReason,
		MainMergeStatus:    run.MainMergeStatus, MainMergeSHA: run.MainMergeSHA, MainMergeReason: run.MainMergeReason,
	}
}

// confirmPersistedRunFinished 只读核实 <RunDir>/engine-state.json 中 run.Finished 已真实落盘。
// cmdFinishRun 先改内存 st.Finished=true 再 persistRun；内存投影 Finished 不等于磁盘已落盘，报告 completed
// 前必须确认。读取复用只读 sessions 的文件打开（Windows 共享 delete，不阻塞 Engine 原子替换）。
func confirmPersistedRunFinished(app *EngineApp, runID string) error {
	if app == nil || app.Store == nil {
		return errors.New("EngineApp.Store 不可用，无法核实持久化 run 状态")
	}
	path := filepath.Join(app.Store.RunDir(runID), "engine-state.json")
	raw, err := readFileForSessions(path)
	if err != nil {
		return fmt.Errorf("读取持久 run 状态文件 %s 失败: %w", path, err)
	}
	var payload struct {
		Run *engine.RunState `json:"run"`
	}
	if jerr := json.Unmarshal(raw, &payload); jerr != nil {
		return fmt.Errorf("解析持久 run 状态文件 %s 失败: %w", path, jerr)
	}
	if payload.Run == nil || payload.Run.ID != runID {
		return fmt.Errorf("持久 run 状态文件 %s 缺少匹配 run id %q 的 run 对象", path, runID)
	}
	if !payload.Run.Finished {
		return fmt.Errorf("持久 run 状态文件 %s 中的 run %s 尚未落盘 Finished（state=%q finished=%v）",
			path, runID, payload.Run.State, payload.Run.Finished)
	}
	return nil
}

// completedRunResult 仅在内存投影 run.Finished 且磁盘 engine-state.json 亦确认 Finished 时构造 completed 结果。
// 磁盘无法确认（如 finish 的 persistRun 失败而内存已置 Finished）时返回 nil 与错误，调用方不得伪造 completed
// 事实行；CLI 因 res==nil 只打印真实错误并 exit1。
func completedRunResult(app *EngineApp, run engine.RunState, warnings []string) (*EngineRunResult, error) {
	if err := confirmPersistedRunFinished(app, run.ID); err != nil {
		return nil, fmt.Errorf("run: 已观察到 run %s 的内存投影为 Finished，但无法确认已持久落盘 Finished，拒绝报告 completed: %w", run.ID, err)
	}
	res := newEngineRunResult(run, EngineRunCompleted)
	res.Warnings = warnings
	return &res, nil
}
