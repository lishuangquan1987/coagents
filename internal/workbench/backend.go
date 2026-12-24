// Package workbench 是真实 internal/engine 到桌面 M3 只读投影的适配层（P1a 最小首切片）。
//
// 定位：把由真实 *engine.Engine 公开命令创建并持久化的会话/run 只读映射为 ui.Projection，
// 并通过 ui 的可选详情提供者方法集（M3SessionDetail）从持久化 events.jsonl 读取成员范围的事件。
// 它不是默认生产后端：桌面/CLI 运行路径仍由 ui.LocalEngine 提供；本包 P1a 只读，不接写命令、
// 不实现群聊 feed、prompt 复制与 step 动作，所有 Submit 一律返回 ErrCommandNotWired。
//
// 所有权：Backend 不拥有 Engine，也不关闭 Engine；调用方负责在退出时调用 eng.Close()。
// Backend 自身没有常驻文件句柄，每次只读查询都重新读取 Engine 最新投影或磁盘上的持久事件。
//
// 已知边界：Engine 的 RunState/Step 不携带 M1 兼容的 driver Caps、退出码、停止证明与单值模型/驱动，
// 这些字段保守留零/空，绝不伪造；详情 live.StepID 是成员范围路由标记而非真实 step ID，
// 因此详情事件按该成员在本 run 的全部持久化事件读取（见 M3SessionDetail）。
package workbench

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/ui"
)

// ErrCommandNotWired 表示 workbench 只读切片（P1a）尚未把 UI 命令接到真实 Engine：
// 所有 Submit 调用都以包装此错误的错误拒绝，且不修改任何状态。
var ErrCommandNotWired = errors.New("workbench: command not wired to engine yet")

// 详情 live/claims 的只读原因：P1a 不开放任何动作，也不把「未接线」伪装成「当前无权」。
const (
	detailPromptReadOnlyReason = "P1a 只读适配：未实现 M3PromptSource，且 Engine 命令路径尚未 seal prompt 原件，复制 prompt 未接线"
	detailCancelReadOnlyReason = "P1a 只读适配：Submit 一律返回 ErrCommandNotWired，取消动作未接线"
	detailRetryReadOnlyReason  = "P1a 只读适配：未实现 M3StepActionEngine，step 重试未接线"
	detailReworkReadOnlyReason = "P1a 只读适配：未实现 M3StepActionEngine，step 打回未接线"
)

// 编译期确认 Backend 满足 ui 的 M1Engine 与可选详情提供者（ui 内未导出的 m3LiveDetailProvider 方法集）。
var (
	_ ui.M1Engine = (*Backend)(nil)
	_ interface {
		M3SessionDetail(runID, memberID string) (ui.DetailLiveState, ui.DetailClaims, []ui.DetailItemView)
	} = (*Backend)(nil)
)

// Backend 是真实 engine.Engine 的只读 M1/M3 适配器（P1a）：投影只读映射，Submit 一律拒绝。
// 它不拥有 Engine，也不关闭 Engine；调用方负责 eng.Close()。
type Backend struct {
	eng        *engine.Engine
	storeRoot  string
	detailOpts []engine.DetailOption
}

type backendOptions struct {
	detailOpts []engine.DetailOption
}

// Option 配置 Backend 的可选只读依赖；目前仅用于透传详情读取器选项。
type Option func(*backendOptions)

// WithDetailOptions 把 engine.NewDetailReader 的只读选项（如测试用 engine.DetailWithModelCaller 计数探针）
// 透传给详情读取器；只影响成员详情读取，不改变投影或任何写能力。
func WithDetailOptions(opts ...engine.DetailOption) Option {
	return func(o *backendOptions) {
		o.detailOpts = append(o.detailOpts, opts...)
	}
}

// New 创建绑定真实 Engine 的只读 Backend。eng 不能为 nil；storeRoot 是 Engine 的数据根
// （必须与 eng.Store().Root() 相同，详情读取器据此读取 runs/<runID>/events.jsonl）。New 不修改
// Engine，也不接管其所有权；调用方负责 eng.Close()。
func New(eng *engine.Engine, storeRoot string, opts ...Option) (*Backend, error) {
	if eng == nil {
		return nil, errors.New("workbench: engine 不能为空")
	}
	if strings.TrimSpace(storeRoot) == "" {
		return nil, errors.New("workbench: storeRoot 不能为空")
	}
	root := filepath.Clean(storeRoot)
	if st := eng.Store(); st != nil {
		if engRoot := filepath.Clean(st.Root()); engRoot != root {
			return nil, fmt.Errorf("workbench: storeRoot %q 与 engine 数据根 %q 不一致", root, engRoot)
		}
	}
	var o backendOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return &Backend{eng: eng, storeRoot: root, detailOpts: o.detailOpts}, nil
}

// Engine 返回 Backend 绑定的真实 Engine；所有权仍归调用方，Backend 不关闭它。
func (b *Backend) Engine() *engine.Engine { return b.eng }

// Submit 实现 ui.M1Engine，但 P1a 是只读切片：一律返回包装 ErrCommandNotWired 的错误（携带
// cmd.Kind），不调用 Engine、不修改任何状态。命令接线留待 P1b 逐项实现。
func (b *Backend) Submit(cmd ui.Command) error {
	return fmt.Errorf("%w: 命令 kind=%q 尚未接线到真实 Engine（P1a 只读适配）", ErrCommandNotWired, cmd.Kind)
}

// Projection 实现 ui.M1Engine：每次从 eng.Projection() 读取最新事实并映射为 ui.Projection，
// 不缓存旧事实。只映射 Engine 真实拥有的会话/run 事实；控制面字段（Workspaces/RecentWorkspaces/
// RoleTemplates/Discovery/Notice）与群聊 feed 尚未接线，保持零值，不伪造。
func (b *Backend) Projection() ui.Projection {
	ep := b.eng.Projection()
	ids := make([]string, 0, len(ep.Sessions))
	for id := range ep.Sessions {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	p := ui.Projection{
		ActiveSessionID: activeSessionID(ep, ids),
		Sessions:        make([]ui.SessionProjection, 0, len(ids)),
	}
	for _, id := range ids {
		p.Sessions = append(p.Sessions, mapSession(id, ep.Sessions[id], ep.Runs))
	}
	return p
}

// M3SessionDetail 实现 ui 的可选详情提供者：只读返回某 run 内某成员的最新运行事实、动作 claims
// 与持久化事件条目。runID/memberID 必须非空并精确命中 ep.Runs[runID] 所属会话的冻结成员
// （SessionState.Roles、Bindings、FrozenRules.Roles 同时记录该成员）；未知 run、未知成员或空参数
// 一律返回零值 live/claims 与空 items，绝不回退到活动会话或其它 run，也不读取别的成员事件。
//
// P1a 没有单 step 路由：live.StepID 固定为 runID+":"+memberID 的成员范围路由标记，不是真实
// Engine step ID；因此 items 以 stepID="" 调用 DetailReader（空=该成员在该 run 的全部 step），
// 避免拿合成标记当真实 step 查询而查不到。Caps 全 false；停止证明字段与 Unknown 字段保守留零，
// Engine 的 M1 兼容停止事实尚未映射；Allow* 全 false 并附只读原因；本方法不调用模型、不写状态。
func (b *Backend) M3SessionDetail(runID, memberID string) (ui.DetailLiveState, ui.DetailClaims, []ui.DetailItemView) {
	if runID == "" || memberID == "" {
		return ui.DetailLiveState{}, ui.DetailClaims{}, nil
	}
	ep := b.eng.Projection()
	run, ok := ep.Runs[runID]
	if !ok || !memberBelongsToRun(ep, run, memberID) {
		return ui.DetailLiveState{}, ui.DetailClaims{}, nil
	}
	step := memberStep(run, memberID)
	live := ui.DetailLiveState{
		RunID:           run.ID,
		MemberID:        memberID,
		StepID:          memberScopeStepID(run.ID, memberID),
		StepMemberID:    memberID,
		Status:          memberLiveStatus(step),
		CancelRequested: step != nil && step.CancelRequested,
		Abandoned:       memberAbandoned(run, memberID),
		Meta:            memberDetailMeta(run, step),
	}
	// Caps 全 false：Engine 不保存 driver 协商能力，不能把 M1 的 Resume/Sandbox 等当作事实。
	// PromptStored/HasPromptRef 留 false：P1a 的 Engine 命令路径尚未调用 SealPrompt，不存在
	// 可引用的 prompt 原件（且 live.StepID 不是真实 step ID）。
	// ProcessTreeReaped/ClosedOutputs/ToolsStopped/EffectsStopped 与 Unknown* 留零：
	// Engine 的停止事实是 per-step StopFacts，与 M1 兼容字段尚不完整映射，保守不宣称停止已证实。
	return live, readOnlyDetailClaims(), b.memberDetailItems(runID, memberID)
}

func activeSessionID(ep engine.Projection, sortedIDs []string) string {
	if ep.RunID != "" {
		if run, ok := ep.Runs[ep.RunID]; ok {
			if _, ok := ep.Sessions[run.SessionID]; ok {
				return run.SessionID
			}
		}
	}
	if ep.SessionID != "" {
		if _, ok := ep.Sessions[ep.SessionID]; ok {
			return ep.SessionID
		}
	}
	if len(sortedIDs) > 0 {
		return sortedIDs[0]
	}
	return ""
}

func mapSession(id string, sess engine.SessionState, runs map[string]engine.RunState) ui.SessionProjection {
	model, driverID, backendSessID := defaultMemberFacts(sess)
	out := ui.SessionProjection{
		ID:            id,
		Dir:           sess.Dir,
		Frozen:        sess.Frozen,
		DefaultRole:   sess.DefaultRole,
		Model:         model,
		DriverID:      driverID,
		FrozenSummary: frozenSummary(sess),
		BackendSessID: backendSessID,
		Closed:        sess.Closed,
	}
	if run, ok := sessionRun(sess, runs); ok {
		out.Run = mapRun(run)
	}
	return out
}

// sessionRun 选择会话当前 run：优先 SessionState.CurrentRunID（必须真实存在于投影 Runs），
// 否则取 SessionState.RunIDs 中最后一个存在的 run；都没有则无 run（Run=nil），不猜。
func sessionRun(sess engine.SessionState, runs map[string]engine.RunState) (engine.RunState, bool) {
	if sess.CurrentRunID != "" {
		if run, ok := runs[sess.CurrentRunID]; ok {
			return run, true
		}
	}
	for i := len(sess.RunIDs) - 1; i >= 0; i-- {
		if run, ok := runs[sess.RunIDs[i]]; ok {
			return run, true
		}
	}
	return engine.RunState{}, false
}

// mapRun 只映射 Engine 真实拥有且语义明确的字段；其余保守留零：
//   - Caps 全 false：Engine 不保存 driver 协商能力，不能伪造 Resume/Sandbox 等；
//   - Final 留空：多成员 run 没有单一「群聊答案」，不从某一步的 Final 合成；
//   - Events 留空：多成员事件由 M3SessionDetail 按成员读取，不混成单成员摘要；
//   - 停止字段全部零值：Engine 的 M1 兼容停止字段尚不完整映射，不置 Stopped/StopProven；
//   - ExitCode/HasExitCode 零值：RunState 不记录统一退出码；
//   - Model/Driver 留空：一个 run 可含多个成员/模型，不猜单值；SessionProjection 上已映射默认成员事实。
//   - Err 取 run.Reason（真实引擎原因，空则空）。
func mapRun(run engine.RunState) *ui.RunProjection {
	return &ui.RunProjection{
		RunID:  run.ID,
		Status: runStatus(run),
		Err:    run.Reason,
	}
}

// runStatus 从真实 Run/Step 事实保守映射，参考 engine.deriveRunState：
//   - Finished（或 State=finished）→ completed；
//   - 存在未闭合的取消/放弃等待事实（StepCancelling；已取消但停止未证实；StepAbandoned 或
//     run.Abandonments 非空）→ cancelling：取消已请求或已放弃等待，停止未证实，绝不放开新写者；
//   - NeedsHuman（或 State=needs-human）→ needs-human，不冒充 failed/completed；
//   - 仍有 running/queued step → running；
//   - 仅剩已证实停止（或从未启动）的已取消步骤 → cancelled；
//   - 其余 → idle。
//
// ui.RunProjection 没有 CancelRequested/Abandoned 字段；Engine 在已取消/已放弃步骤的停止未证实时
// 仍把 run.State 归约为 idle（deriveRunState 不统计 StepAbandoned）。若直接映射 idle，M1 界面无法
// 带出「取消已请求/已放弃等待 · 停止未证实」且会放开新写者，因此这里按 Engine finishStep 的同一
// 停止证明口径保守映射为 cancelling：即使同时有 NeedsHuman 或其它 running/queued 步骤，也优先保留
// 未闭合停止状态。绝不在没有真实 running/queued/取消事实时标 running，也不宣称停止已证实。
func runStatus(run engine.RunState) string {
	if run.Finished || run.State == "finished" {
		return "completed"
	}
	var running, queued, cancelling, unresolvedCancel, cancelled, abandoned bool
	for _, s := range run.Steps {
		if s == nil {
			continue
		}
		switch s.Status {
		case engine.StepRunning:
			running = true
		case engine.StepQueued:
			queued = true
		case engine.StepCancelling:
			cancelling = true
		case engine.StepAbandoned:
			abandoned = true
		case engine.StepCancelled:
			if s.CancelRequested && !stepCancelSettled(s) {
				unresolvedCancel = true
			} else {
				cancelled = true
			}
		}
	}
	if len(run.Abandonments) > 0 {
		abandoned = true
	}
	// 未闭合的取消/放弃等待优先：不得被 NeedsHuman 或其它在飞/排队步骤掩盖成可写状态。
	if cancelling || unresolvedCancel || abandoned {
		return "cancelling"
	}
	if run.NeedsHuman || run.State == "needs-human" {
		return "needs-human"
	}
	switch {
	case running || queued:
		return "running"
	case cancelled:
		return "cancelled"
	default:
		return "idle"
	}
}

// stepCancelSettled 判断已取消步骤是否不再需要展示「取消已请求 · 停止未证实」：从未启动的排队步骤
// 没有待证副作用；已启动步骤要求 StopFacts 满足 ProvenStopped 且未观察到写入（与 finishStep 取消
// 分支的 stopProven 判定一致：写入已发生时写域仍未闭合，保守继续视为未证实）。
func stepCancelSettled(s *engine.Step) bool {
	if s.StartedAt.IsZero() {
		return true
	}
	return s.StopFacts != nil && s.StopFacts.ProvenStopped() && s.WriteState != engine.WriteWritten
}

// defaultMemberID 按默认角色定位默认成员：优先 role.role 成员，否则排序后第一个该角色成员；
// 找不到时返回空，不拿其它角色成员冒充。
func defaultMemberID(sess engine.SessionState) string {
	role := strings.TrimSpace(sess.DefaultRole)
	if role == "" {
		return ""
	}
	self := role + "." + role
	if isSessionMember(sess, self) {
		return self
	}
	for _, id := range sortedMemberIDs(sess) {
		if r, ok := sess.Roles[id]; ok && r.RoleID == role {
			return id
		}
	}
	return ""
}

func sortedMemberIDs(sess engine.SessionState) []string {
	ids := make([]string, 0, len(sess.Roles))
	for id, r := range sess.Roles {
		if id != "" && string(r.Member) == id {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// isSessionMember 要求成员同时存在于冻结角色与绑定中，且 Member 字段与 ID 一致。
func isSessionMember(sess engine.SessionState, memberID string) bool {
	if memberID == "" {
		return false
	}
	if r, ok := sess.Roles[memberID]; !ok || string(r.Member) != memberID {
		return false
	}
	if b, ok := sess.Bindings[memberID]; !ok || string(b.MemberID) != memberID {
		return false
	}
	return true
}

// defaultMemberFacts 从默认角色成员的 FrozenRole/Binding 推导 SessionProjection 的 Model、
// DriverID 与 BackendSessID；字段缺失时留空，不猜。
func defaultMemberFacts(sess engine.SessionState) (model, driverID, backendSessID string) {
	member := defaultMemberID(sess)
	if member == "" {
		return "", "", ""
	}
	if role, ok := sess.Roles[member]; ok {
		model = explicitModel(role.Model)
	}
	bind, ok := sess.Bindings[member]
	if !ok {
		return model, "", ""
	}
	if model == "" {
		model = explicitModel(bind.Model)
	}
	return model, bind.Driver, bind.BackendSessionID
}

// explicitModel 只在冻结选择明确给出非 follow 的 selected 模型时返回模型名；跟随默认返回空，不猜。
func explicitModel(mc agent.ModelChoice) string {
	if mc.Mode == "follow" {
		return ""
	}
	return strings.TrimSpace(mc.Selected)
}

func frozenSummary(sess engine.SessionState) string {
	if !sess.Frozen {
		return ""
	}
	role := sess.DefaultRole
	if role == "" {
		role = "未记录"
	}
	parts := []string{"冻结规则", "默认角色 " + role, fmt.Sprintf("成员 %d", len(sess.Roles))}
	if sess.Merge != "" {
		parts = append(parts, "合并 "+sess.Merge)
	}
	if sess.RulesDigest != "" {
		parts = append(parts, "摘要 "+shortDigest(sess.RulesDigest))
	}
	return strings.Join(parts, " · ")
}

func shortDigest(digest string) string {
	const max = 12
	if len(digest) > max {
		return digest[:max]
	}
	return digest
}

// memberBelongsToRun 校验 memberID 是该 run 所属会话的冻结成员。Engine 自身的 frozenMember 只核对
// SessionState.Roles 与 Bindings；这里更严格地三处同时核对（Roles、Bindings、FrozenRules.Roles），
// 任一处缺失即视为不属于该 run，避免为未知/半恢复成员返回 live 或读取他人数据。
func memberBelongsToRun(ep engine.Projection, run engine.RunState, memberID string) bool {
	if memberID == "" {
		return false
	}
	sess, ok := ep.Sessions[run.SessionID]
	if !ok || !isSessionMember(sess, memberID) {
		return false
	}
	for _, r := range sess.FrozenRules.Roles {
		if string(r.Member) == memberID {
			return true
		}
	}
	return false
}

// memberScopeStepID 是 P1a 的成员范围路由标记，不是真实 Engine step ID。
func memberScopeStepID(runID, memberID string) string {
	return runID + ":" + memberID
}

// memberStep 取该成员在 run 中的代表步骤：运行中的步骤最能代表当前事实，因此优先最后登记的
// StepRunning/StepCancelling；没有才回退最后登记的 StepQueued；再没有才回退最后登记的任意步骤
// （如已完成/已取消/已放弃）。同一成员在飞时后续步骤只会在队列里，绝不能用后来登记的 queued
// 步骤覆盖正在运行/取消中的步骤。只用于描述成员当前状态与元信息。
func memberStep(run engine.RunState, memberID string) *engine.Step {
	var runningOrCancelling, queued, latest *engine.Step
	for _, id := range run.StepOrder {
		s := run.Steps[id]
		if s == nil || string(s.MemberID) != memberID {
			continue
		}
		latest = s
		switch s.Status {
		case engine.StepRunning, engine.StepCancelling:
			runningOrCancelling = s
		case engine.StepQueued:
			queued = s
		}
	}
	if runningOrCancelling != nil {
		return runningOrCancelling
	}
	if queued != nil {
		return queued
	}
	return latest
}

// memberLiveStatus 只映射真实步骤状态；没有步骤时是 idle，不把 run 的 running 挪给无步骤成员。
func memberLiveStatus(step *engine.Step) string {
	if step == nil {
		return "idle"
	}
	switch step.Status {
	case engine.StepQueued:
		return "queued"
	case engine.StepRunning:
		return "running"
	case engine.StepCancelling:
		return "cancelling"
	case engine.StepDone:
		return "completed"
	case engine.StepFailed:
		return "failed"
	case engine.StepCancelled:
		return "cancelled"
	case engine.StepNeedsHuman:
		return "needs-human"
	case engine.StepInterrupted:
		return "interrupted"
	case engine.StepAbandoned:
		return "abandoned"
	default:
		if step.Status == "" {
			return "idle"
		}
		return step.Status
	}
}

func memberDetailMeta(run engine.RunState, step *engine.Step) ui.DetailMetaView {
	meta := ui.DetailMetaView{Cwd: run.Cwd}
	if step == nil {
		return meta
	}
	if step.Cwd != "" {
		meta.Cwd = step.Cwd
	}
	meta.Worktree = step.Worktree
	meta.WorkPackage = step.WorkPackageID
	meta.Round = step.Round
	return meta
}

// memberAbandoned 只按本 run 的 Run.Abandonments 映射，绝不回退到跨 run 聚合的
// Projection.Abandonments：聚合列表没有 RunID，且不同 run 允许出现同名 StepID，按 StepID 回退
// 会把别的 run 里同成员同 StepID 的放弃等待误算到本 run 成员头上。Abandonment.MemberID 为空时
// 仅当其 StepID 属于本 run 的该成员步骤才计入。
func memberAbandoned(run engine.RunState, memberID string) bool {
	for _, ab := range run.Abandonments {
		if string(ab.MemberID) == memberID {
			return true
		}
		if ab.MemberID == "" && stepBelongsToMember(run, ab.StepID, memberID) {
			return true
		}
	}
	return false
}

func stepBelongsToMember(run engine.RunState, stepID, memberID string) bool {
	if stepID == "" {
		return false
	}
	s := run.Steps[stepID]
	return s != nil && string(s.MemberID) == memberID
}

// readOnlyDetailClaims 返回 P1a 的只读 claims：不开放任何动作并给出明确「未接线」原因，
// 避免把适配层缺口误显示为权限不足。Caps 全 false（Engine 不保存 driver 协商能力）。
func readOnlyDetailClaims() ui.DetailClaims {
	return ui.DetailClaims{
		AllowViewPrompt: false,
		PromptReason:    detailPromptReadOnlyReason,
		AllowCancel:     false,
		CancelReason:    detailCancelReadOnlyReason,
		AllowRetry:      false,
		RetryReason:     detailRetryReadOnlyReason,
		AllowRework:     false,
		ReworkReason:    detailReworkReadOnlyReason,
		PauseSupported:  false,
	}
}

// memberDetailItems 从持久化 events.jsonl 读取该成员在该 run 内的全部事件（stepID="" 表示全部
// step；按 seq 升序逐页读取，每页 engine.DetailMaxPageSize，直到无更多）。只读、不调用模型；
// 任一步读取失败，或 DetailReader 报告 JournalCorrupt（只读到损坏点之前的合法前缀）时返回空
// items：返回类型没有完整性/损坏标记，不能把损坏日志的前缀当作该成员完整事件展示。
func (b *Backend) memberDetailItems(runID, memberID string) []ui.DetailItemView {
	reader, err := engine.NewDetailReader(b.storeRoot, b.detailOpts...)
	if err != nil {
		return nil
	}
	defer reader.Close()
	var out []ui.DetailItemView
	for page := 1; ; page++ {
		res, derr := reader.Detail(runID, memberID, "", engine.DetailFilterAll, page, engine.DetailMaxPageSize)
		if derr != nil {
			return nil
		}
		if res.JournalCorrupt {
			return nil
		}
		for _, ev := range res.Items {
			out = append(out, ui.DetailItemView{
				Seq:          ev.Seq,
				Kind:         ev.Kind,
				Origin:       ev.Origin,
				Phase:        ev.Phase,
				Body:         ev.Body,
				Truncated:    ev.Truncated,
				IsDiagnostic: ev.IsDiagnostic,
			})
		}
		if !res.HasMore {
			break
		}
	}
	if out == nil {
		out = []ui.DetailItemView{}
	}
	return out
}
