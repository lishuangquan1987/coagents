// Package workbench 是真实 internal/engine 到桌面 M3 的适配层（P1a 只读投影 + P1b 读侧 + P2 控制面/命令桥）。
//
// 定位：把由真实 *engine.Engine 公开命令创建并持久化的会话/run 只读映射为 ui.Projection，
// 并实现 ui 的可选只读提供者：
//   - M3SessionFeed：由 engine.Feed.Read 读取会话各 run 的持久 feed.jsonl，作为群聊权威消息；
//   - M3StepDetail：由 engine.DetailReader 按真实 step/filter/page 读取持久详情与真实 prompt 存在性；
//   - M3StepPrompt：由 DetailReader.CopyPrompt 按 step 逐字节读取 sealed prompt 原件；
//   - M3SessionDetail：兼容 P1a 的成员范围详情（合成 stepID 路由标记，读取该成员全部 step 事件）。
//
// P2 起新增本地控制面与命令映射：
//   - 本地草稿（open-workspace/new-session 创建，set-default-role/model/driver/work-merge 仅在未冻结时可改，
//     close-draft 标记关闭）只保存在 Backend 内存，不写入 Engine store/runs；首次有效输入才按
//     roles.LoadAll+roles.Freeze 构建 FrozenRules 并调用 Engine session.start 冻结会话与首个 step；
//   - 已冻结、空闲且默认成员为只读的会话可经 session.continue 续聊（运行中不排队/不续聊）；
//   - cancel 把 run 内 queued/running/cancelling 步骤逐个映射为 step.cancel；finish-run 对当前可结束
//     的 run 显式校验后提交 run.finish；其余写命令仍未接线，返回 ErrCommandNotWired；
//   - RoleTemplates 来自 roles.LoadAll(globalDir, dir) 的真实磁盘加载（按 dir + 目录签名缓存）。
//
// P3c 起，注入 WithDriverBoot 时首条输入前由 driverboot.ResolveBindings 解析/校验全部启用成员的
// 实例绑定（失败不调用 Engine、草稿保留），每次续聊前由 driverboot.ValidateBindings 复核冻结绑定；
// M3StepDetail 的真实 step 路由如实投影该 step 的 StopFacts（Unknown 保留，不伪造停止证明）。
//
// 桌面 M3 的默认启动（-backend engine）使用真实 Engine 与此 Backend；显式 -backend local 才走
// ui.LocalEngine（旧 M1/只读预览）。真实 Runner 由构造 Engine 的调用方经 driverboot 装配。
// 草稿/工作区/最近目录只存在内存，重启不保留；命令 ID 确定性生成，由 Engine 幂等账本与版本号保证重放语义。
//
// 所有权：Backend 不拥有 Engine，也不关闭 Engine；调用方负责在退出时调用 eng.Close()。
// Backend 自身没有常驻文件句柄；每次只读查询都重新读取 Engine 最新投影，并按 ep.Version + 相关文件
// stat 的签名做互斥单值只读缓存（命中返回深拷贝）；文件新增/改写/截断/删除或版本变化即失效。
//
// 已知边界：Engine 的 RunState/Step 不携带 M1 兼容的 driver Caps、退出码与单值模型/驱动，
// 这些字段保守留零/空，绝不伪造；M3StepDetail 在真实 step 路由下用真实 stepID 读取，在空/合成
// 成员范围路由（见 memberScopeStepID）下按该成员全部 step 读取（见 M3StepDetail 与 M3SessionDetail）。
package workbench

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"coagents/internal/agent"
	"coagents/internal/agent/discovery"
	"coagents/internal/driverboot"
	"coagents/internal/engine"
	"coagents/internal/ui"
)

// ErrCommandNotWired 表示该 UI 命令在 P2 workbench 尚未接线到真实 Engine（retry/rework/set-rules/
// update-rules/rescan/skip-scan/add-manual/install-bridge 与未知 Kind）：Submit 返回包装此错误的
// 错误，且不修改 Engine 与本地控制面状态。已接线命令见 Backend.Submit。
var ErrCommandNotWired = errors.New("workbench: command not wired to engine yet")

// 详情 live/claims 的禁用原因：只对 running 的真实 step 开放取消；其余动作/路由明确说明未接线或
// 状态不适用，不把「未接线」伪装成「当前无权」。
const (
	detailPromptScopeReason    = "成员范围详情没有单一真实 step，不能按 step 复制 sealed prompt"
	detailPromptReadOnlyReason = "P1a 兼容成员范围详情未指定真实 step，只读适配不开放 run 级 prompt 复制"
	detailCancelReadOnlyReason = "成员范围详情（P1a 兼容）没有单一真实 step，不能按 step 取消；请打开具体运行中步骤的详情再取消"
	detailCancelMemberScope    = "成员范围详情没有单一真实 step，不能在 step 级取消；请打开具体运行中步骤的详情再取消"
	detailCancelNotRunningFmt  = "仅运行中的真实 step 可取消（当前 step 状态为 %s）"
	detailRetryReadOnlyReason  = "P2 尚未接线详情重试命令（未实现 M3StepActionEngine），重试不可用"
	detailReworkReadOnlyReason = "P2 尚未接线详情打回命令（未实现 M3StepActionEngine），打回不可用"
)

// 编译期确认 Backend 满足 ui 的 M1Engine 与所有只读可选提供者；P1a 的旧接口
// （M3FeedMessages/M3RunPrompt/step 动作）刻意不实现，保持只读 legacy 边界。
var (
	_ ui.M1Engine              = (*Backend)(nil)
	_ ui.M3SessionFeedProvider = (*Backend)(nil)
	_ ui.M3StepDetailProvider  = (*Backend)(nil)
	_ ui.M3StepPromptSource    = (*Backend)(nil)
	_ ui.M3CardsProvider       = (*Backend)(nil)
	_ ui.CardCommandSink       = (*Backend)(nil)
	_ interface {
		M3SessionDetail(runID, memberID string) (ui.DetailLiveState, ui.DetailClaims, []ui.DetailItemView)
	} = (*Backend)(nil)
)

// Backend 是真实 engine.Engine 的 M1/M3 适配器（P1a 投影 + P1b 读侧 + P2 控制面/命令桥）：
// 投影/详情/feed/prompt 只读映射；Submit 把已接线的控制面命令与首条/续聊/取消映射到 Engine。
// 它不拥有 Engine，也不关闭 Engine；调用方负责 eng.Close()。
type Backend struct {
	eng        *engine.Engine
	storeRoot  string
	detailOpts []engine.DetailOption
	// globalDir 是角色模板用户目录（~/.coagents，空=仅内置与工作区覆盖）；missionRef 供 session.start
	// 使用（空=Engine 配置默认）；discovery 是 option 注入的初始发现投影（深拷贝保存/返回）。
	globalDir  string
	missionRef string
	discovery  ui.DiscoveryProjection
	// boot 与 instances 是 P3 驱动预检依赖：boot 非 nil 时，session.start 前用 ResolveBindings 解析
	// 草稿绑定、session.continue 前用 ValidateBindings 复核已冻结绑定；instances 是启动时的 discovery
	// 快照（保存深拷贝，运行期间不刷新）。boot 为 nil 时保持 P2 只读测试语义，完全不触碰绑定。
	boot      *driverboot.Boot
	instances []discovery.Instance

	// submitMu 串行化 Submit：同一时刻只有一个命令在解析、调用 Engine 与更新本地控制面状态，
	// 避免并发提交同一草稿重复冻结，或本地状态与 Engine 事实交错。
	submitMu sync.Mutex
	// attemptSeq 为「缓存失败重放」提供进程内单调的 attempt 序号（须与纳秒时间戳一起使用，避免跨进程
	// 重启复用同一 ledger ID）；只在检测到 res.Duplicate && !res.Accepted && err==nil 时递增使用。
	attemptSeq atomic.Uint64
	// mu 保护本地控制面状态（workspaces/recent/drafts/activeID/lastWarning）；这些事实不写入 Engine。
	mu          sync.Mutex
	workspaces  []string
	recent      []string
	drafts      map[string]*draftSession
	draftOrder  []string
	activeID    string
	lastWarning string
	// roleCacheMu 保护按工作区目录缓存的角色模板摘要（键为 dir；条目带目录签名，磁盘变化即重载）。
	roleCacheMu sync.Mutex
	roleCache   map[string]roleCatalogCacheEntry

	// cacheMu 保护以下单值只读缓存；缓存键包含 Engine 投影版本与真实文件 stat（大小/修改时间/存在性），
	// 命中时返回深拷贝，调用方修改返回值不会污染缓存。读/解析失败的结果不缓存。
	cacheMu         sync.Mutex
	feedCache       feedCacheEntry
	stepDetailCache stepDetailCacheEntry
}

// feedCacheKey 是 M3SessionFeed 单值缓存的完整签名：会话、投影版本、有序 runIDs 与各 run feed.jsonl
// 的 stat（大小+修改时间+存在性）。任一变化都视为不同查询，不能复用旧结果。
type feedCacheKey struct {
	sessionID string
	version   uint64
	runIDs    string
	files     string
}

type feedCacheEntry struct {
	valid    bool
	key      feedCacheKey
	messages []ui.Message
}

// stepDetailCacheKey 是 M3StepDetail 单值缓存的完整签名：查询参数、投影版本、events.jsonl/meta.json
// 的 stat 与 prompts 目录全量条目（名称/大小/修改时间，覆盖 prompt 新增、替换、删除）。
// 归属/step 校验在查缓存之前按最新投影完成，非法路由不会命中或写入缓存。
type stepDetailCacheKey struct {
	runID, memberID, stepID, filter string
	page, pageSize                  int
	version                         uint64
	eventsSig, metaSig, promptsSig  string
}

type stepDetailCacheValue struct {
	live    ui.DetailLiveState
	claims  ui.DetailClaims
	items   []ui.DetailItemView
	total   int
	hasMore bool
}

type stepDetailCacheEntry struct {
	valid bool
	key   stepDetailCacheKey
	value stepDetailCacheValue
}

// statSignature 返回单个文件/路径的真实状态签名（不存在也编码）；stat 失败（非 ErrNotExist）返回
// ok=false，调用方据此绕过缓存并走原始读取语义，绝不把旧缓存当新结果。
func statSignature(path string) (sig string, ok bool) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "missing", true
	}
	if err != nil {
		return "", false
	}
	return fmt.Sprintf("file:%d:%d", info.Size(), info.ModTime().UnixNano()), true
}

// dirEntriesSignature 把目录下全部条目的名称、大小与修改时间编码为签名（ReadDir 已按名称排序）；
// 目录不存在编码为 missing。任一读取/Info 失败返回 ok=false，绕过缓存。它用于 prompts 目录与角色模板
// 目录的轻量变化检测（只 stat/ReadDir，不解析模板内容）。
func dirEntriesSignature(dir string) (sig string, ok bool) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "missing", true
	}
	if err != nil {
		return "", false
	}
	var b strings.Builder
	for _, ent := range entries {
		info, ierr := ent.Info()
		if ierr != nil {
			return "", false
		}
		fmt.Fprintf(&b, "%s|%d|%d;", ent.Name(), info.Size(), info.ModTime().UnixNano())
	}
	return b.String(), true
}

// cloneUIMessages 深拷贝消息切片（含 Refs），保证调用方拿到的缓存结果不与缓存共享可变结构。
func cloneUIMessages(in []ui.Message) []ui.Message {
	out := make([]ui.Message, len(in))
	for i, m := range in {
		out[i] = m
		out[i].Refs = append([]string(nil), m.Refs...)
	}
	return out
}

// cloneDetailLive 深拷贝 DetailLiveState 中的切片字段（Unknown*），其余字段均为值类型。
func cloneDetailLive(in ui.DetailLiveState) ui.DetailLiveState {
	out := in
	out.UnknownTools = append([]string(nil), in.UnknownTools...)
	out.UnknownEffects = append([]string(nil), in.UnknownEffects...)
	out.UnknownScopes = append([]string(nil), in.UnknownScopes...)
	return out
}

// cloneDetailItems 深拷贝详情条目切片；DetailItemView 全部为值字段。
func cloneDetailItems(in []ui.DetailItemView) []ui.DetailItemView {
	out := make([]ui.DetailItemView, len(in))
	copy(out, in)
	return out
}

type backendOptions struct {
	detailOpts []engine.DetailOption
	globalDir  string
	workspaces []string
	discovery  ui.DiscoveryProjection
	missionRef string
	boot       *driverboot.Boot
	instances  []discovery.Instance
}

// Option 配置 Backend 的可选依赖与本地控制面初值。
type Option func(*backendOptions)

// WithDetailOptions 把 engine.NewDetailReader 的只读选项（如测试用 engine.DetailWithModelCaller 计数探针）
// 透传给详情读取器；只影响成员详情读取，不改变投影或任何写能力。
func WithDetailOptions(opts ...engine.DetailOption) Option {
	return func(o *backendOptions) {
		o.detailOpts = append(o.detailOpts, opts...)
	}
}

// WithGlobalDir 设置角色模板的用户目录（如 ~/.coagents）；留空时只读内置模板与工作区覆盖
// （<dir>/.coagents/roles）。它只影响 RoleTemplates 与 session.start 的 FrozenRules 构建。
func WithGlobalDir(dir string) Option {
	return func(o *backendOptions) { o.globalDir = dir }
}

// WithWorkspaces 设置本地控制面的初始工作区列表：去除空白/重复并 Clean，RecentWorkspaces 以同序
// 初始化（首个视为最近）；之后 open-workspace 会把路径追加进 Workspaces 并移到 Recent 最前。
func WithWorkspaces(paths ...string) Option {
	return func(o *backendOptions) { o.workspaces = append(o.workspaces, paths...) }
}

// WithDiscovery 注入初始发现投影（默认零值）；Backend 保存并返回其深拷贝，不与调用方共享切片。
func WithDiscovery(d ui.DiscoveryProjection) Option {
	return func(o *backendOptions) { o.discovery = d }
}

// WithMissionRef 设置 session.start 使用的 MissionRef（空表示沿用 Engine 配置默认）。P2 不接真实
// 驱动，但该引用决定 Engine 的 mission 分支/worktree 上下文，显式传入以保持行为可测。
func WithMissionRef(ref string) Option {
	return func(o *backendOptions) { o.missionRef = ref }
}

// WithDriverBoot 注入真实驱动 bootstrap 与启动时的发现快照：boot 非 nil 时，首条输入冻结前的
// session.start 绑定解析（ResolveBindings）与续聊前的冻结绑定复核（ValidateBindings）由 driverboot
// 完成，失败在调用 Engine/落盘前明确拒绝；instances 保存深拷贝。boot 为 nil（或未注入）时保持 P2
// 只读测试语义：不解析/校验绑定，行为与 P2 完全一致。
func WithDriverBoot(boot *driverboot.Boot, instances []discovery.Instance) Option {
	return func(o *backendOptions) {
		o.boot = boot
		o.instances = cloneDiscoveryInstances(instances)
	}
}

// cloneDiscoveryInstances 深拷贝发现实例切片及其中可变字段，避免调用方后续修改影响 Backend 保存的快照。
func cloneDiscoveryInstances(in []discovery.Instance) []discovery.Instance {
	if in == nil {
		return nil
	}
	out := make([]discovery.Instance, len(in))
	for i, inst := range in {
		out[i] = inst
		out[i].Models = append([]agent.ModelInfo(nil), inst.Models...)
		out[i].Missing = append([]string(nil), inst.Missing...)
		if inst.LastSeenOK != nil {
			seen := *inst.LastSeenOK
			out[i].LastSeenOK = &seen
		}
	}
	return out
}

// New 创建绑定真实 Engine 的 Backend。eng 不能为 nil；storeRoot 是 Engine 的数据根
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
	workspaces := normalizeWorkspacePaths(o.workspaces)
	return &Backend{
		eng: eng, storeRoot: root, detailOpts: o.detailOpts,
		globalDir: cleanOptionalDir(o.globalDir), missionRef: strings.TrimSpace(o.missionRef),
		discovery: cloneDiscovery(o.discovery),
		boot:      o.boot, instances: o.instances,
		workspaces: workspaces, recent: append([]string(nil), workspaces...),
		drafts: map[string]*draftSession{}, roleCache: map[string]roleCatalogCacheEntry{},
	}, nil
}

// Engine 返回 Backend 绑定的真实 Engine；所有权仍归调用方，Backend 不关闭它。
func (b *Backend) Engine() *engine.Engine { return b.eng }

// Submit 实现 ui.M1Engine，把 P2 已接线的命令映射到真实 Engine（submit-input/start → session.start/
// session.continue，cancel → step.cancel，finish-run → run.finish）或本地控制面（open-workspace/new-session/
// set-default-role/set-model/set-driver/set-work-merge/set-main-merge/close-draft）；P7a 起 set-role-members/restore-role-default 只写/删角色模板，
// save-role-template 仅创建新的自定义角色模板（9 字段、可选 schema/owns、默认 none/[] 且创建恒启用），update-role-template 仅编辑
// 既有自定义角色模板（可选 enabled 启停、schema/owns 高级字段；approval 固定不改），delete-role-template 仅删除既有自定义角色模板，
// update-builtin-role-template 仅编辑内置角色的 Name/Prompt/启用停用；
// 文件（不发送 Engine 命令、不改冻结会话/旧 run，见 roles_config.go）；其余命令（retry/rework/
// set-rules/update-rules/rescan/skip-scan/add-manual/install-bridge/未知/空 Kind）返回包装
// ErrCommandNotWired 的错误且不改任何状态。
//
// 所有已接线命令在同一把 submitMu 下串行执行；失败如实返回（Engine error、Accepted=false 的 Status/
// Reason、写角色/运行中/空输入等本地拒绝），不伪装成功、不本地追加消息或伪造 Engine 事实。
func (b *Backend) Submit(cmd ui.Command) error {
	switch cmd.Kind {
	case "open-workspace", "new-session", "set-default-role", "set-model", "set-driver", "set-work-merge", "set-main-merge",
		"close-draft", "submit-input", "start", "cancel", "finish-run", "set-role-members", "restore-role-default",
		"save-role-template", "update-role-template", "delete-role-template", "update-builtin-role-template":
	default:
		return fmt.Errorf("%w: 命令 kind=%q 尚未接线到真实 Engine（P2 已接线 open-workspace/new-session/set-default-role/set-model/set-driver/set-work-merge/set-main-merge/close-draft/submit-input/start/cancel/finish-run）", ErrCommandNotWired, cmd.Kind)
	}
	b.submitMu.Lock()
	defer b.submitMu.Unlock()
	switch cmd.Kind {
	case "open-workspace":
		return b.openWorkspace(cmd)
	case "new-session":
		return b.newSession(cmd)
	case "set-default-role", "set-model", "set-driver", "set-work-merge", "set-main-merge":
		return b.setDraftField(cmd)
	case "close-draft":
		return b.closeDraft(cmd)
	case "submit-input", "start":
		return b.submitInput(cmd)
	case "cancel":
		return b.cancelRun(cmd)
	case "finish-run":
		return b.finishRun(cmd)
	case "set-role-members":
		return b.setRoleMembers(cmd)
	case "restore-role-default":
		return b.restoreRoleDefault(cmd)
	case "save-role-template":
		return b.saveRoleTemplate(cmd)
	case "update-role-template":
		return b.updateRoleTemplate(cmd)
	case "delete-role-template":
		return b.deleteRoleTemplate(cmd)
	case "update-builtin-role-template":
		return b.updateBuiltinRoleTemplate(cmd)
	}
	return fmt.Errorf("%w: 命令 kind=%q 尚未接线到真实 Engine", ErrCommandNotWired, cmd.Kind)
}

// Projection 实现 ui.M1Engine：每次从 eng.Projection() 读取最新 Engine 事实并映射为 ui.Projection，
// 不缓存旧事实；再把本地控制面（草稿/工作区/最近目录/角色模板/告警）合并进同一快照：
//   - Sessions：Engine 会话按 ID 排序在前，本地草稿按创建序在后（同一 ID 已冻结时不重复展示草稿）；
//   - ActiveSessionID：本地 activeID 仍指向存在的草稿或 Engine 会话时优先，否则回退 Engine 活动会话；
//   - Workspaces/RecentWorkspaces：仅来自本地内存状态（Recent 最近在前、去重）；
//   - RoleTemplates：对 active 草稿/Engine 会话的 Dir（否则首个 workspace）真实调用 roles.LoadAll；
//   - Discovery：返回 option 注入值的深拷贝；Notice：最近一次已接受命令的 Warnings（无则空）。
//
// 草稿的 Frozen=false/无 Run 是本地未冻结事实，不会写进 Engine；Engine 的会话/run 字段仍只来自真实投影。
func (b *Backend) Projection() ui.Projection {
	ep := b.eng.Projection()
	ids := make([]string, 0, len(ep.Sessions))
	for id := range ep.Sessions {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	b.mu.Lock()
	workspaces := append([]string(nil), b.workspaces...)
	recent := append([]string(nil), b.recent...)
	drafts := make([]draftSession, 0, len(b.draftOrder))
	for _, id := range b.draftOrder {
		if d := b.drafts[id]; d != nil {
			drafts = append(drafts, *d)
		}
	}
	active := b.localActiveLocked(ep)
	warning := b.lastWarning
	b.mu.Unlock()
	if active == "" {
		active = activeSessionID(ep, ids)
	}

	p := ui.Projection{
		Workspaces:          workspaces,
		RecentWorkspaces:    recent,
		ActiveSessionID:     active,
		Sessions:            make([]ui.SessionProjection, 0, len(ids)+len(drafts)),
		Discovery:           cloneDiscovery(b.discovery),
		RoleCatalogEditable: true,
		BackendKind:         "engine",
		Notice:              warning,
	}
	for _, id := range ids {
		p.Sessions = append(p.Sessions, mapSession(id, ep.Sessions[id], ep.Runs))
	}
	for _, d := range drafts {
		if _, frozen := ep.Sessions[d.ID]; frozen {
			// 同 ID 的 Engine 会话已是权威事实（上次启动已生效但草稿未及清理），不重复展示草稿。
			continue
		}
		workMerge := d.WorkMerge
		if workMerge == "" {
			workMerge = "manual"
		}
		mainMerge := d.MainMerge
		if mainMerge == "" {
			mainMerge = "manual"
		}
		p.Sessions = append(p.Sessions, ui.SessionProjection{
			ID: d.ID, Dir: d.Dir, Frozen: false, DefaultRole: d.DefaultRole,
			Model: d.Model, DriverID: d.DriverID, DefaultInstanceID: d.DriverID, WorkMerge: workMerge, MainMerge: mainMerge, Closed: d.Closed,
		})
	}

	dir := ""
	if active != "" {
		if s, ok := ep.Sessions[active]; ok {
			dir = s.Dir
		} else {
			for _, d := range drafts {
				if d.ID == active {
					dir = d.Dir
					break
				}
			}
		}
	}
	if dir == "" && len(workspaces) > 0 {
		dir = workspaces[0]
	}
	p.RoleTemplates = b.roleCatalog(dir)
	return p
}

// M3SessionFeed 实现 ui.M3SessionFeedProvider：把该会话的持久 feed.jsonl 映射为权威群聊消息。
// 按 SessionState.RunIDs 顺序遍历 run（由 Engine 投影给出），每个 run 经 engine.NewFeed(...).Read
// 读取生产 Feed，再做字段原样映射（ID/RunID/Author/Kind/Role/Summary/Body/Refs/CollapseByDefault/At
// 不修改、不合成、不重排）：同 run 内保持 Feed.Read 顺序，跨 run 按 RunIDs 顺序拼接。
//
// 未知 sessionID、会话无 run 或无 feed 消息时返回空切片、authoritative=true、nil（UI 显示空，不造假）。
// 任一 run 的 feed 读取/解码失败时返回包装错误、authoritative=false、nil；控制器必须先看 err 并显示
// 真实错误，不得把失败当成「无消息」再回退到合成气泡或本地回显。本方法只读磁盘与投影，不调模型/驱动。
//
// 只读缓存：单值缓存键包含 sessionID、投影版本、有序 runIDs 与各 run feed.jsonl 的 stat（大小/修改
// 时间/存在性）。文件新增/截断/改写/删除或 runIDs 变化都会失效；读取/解码错误不缓存并清除同键旧值。
// 命中时返回深拷贝（含 Refs），调用方修改返回值不影响缓存。
func (b *Backend) M3SessionFeed(sessionID string) ([]ui.Message, bool, error) {
	if strings.TrimSpace(sessionID) == "" {
		return []ui.Message{}, true, nil
	}
	ep := b.eng.Projection()
	sess, ok := ep.Sessions[sessionID]
	if !ok {
		return []ui.Message{}, true, nil
	}
	runIDs := append([]string(nil), sess.RunIDs...)
	st := b.eng.Store()
	key := feedCacheKey{sessionID: sessionID, version: ep.Version, runIDs: strings.Join(runIDs, "\x00")}
	var sigs strings.Builder
	sigOK := true
	for _, runID := range runIDs {
		sig, ok := statSignature(filepath.Join(st.RunDir(runID), "feed.jsonl"))
		if !ok {
			sigOK = false
			break
		}
		sigs.WriteString(runID)
		sigs.WriteByte('=')
		sigs.WriteString(sig)
		sigs.WriteByte(';')
	}
	key.files = sigs.String()
	if sigOK {
		b.cacheMu.Lock()
		if b.feedCache.valid && b.feedCache.key == key {
			msgs := cloneUIMessages(b.feedCache.messages)
			b.cacheMu.Unlock()
			return msgs, true, nil
		}
		b.cacheMu.Unlock()
	}
	feed := engine.NewFeed(st)
	out := make([]ui.Message, 0)
	for _, runID := range runIDs {
		raw, err := feed.Read(runID)
		if err != nil {
			b.cacheMu.Lock()
			if b.feedCache.valid && b.feedCache.key == key {
				b.feedCache.valid = false
			}
			b.cacheMu.Unlock()
			return nil, false, fmt.Errorf("workbench: 读取会话 %s 的 run %s feed 失败: %w", sessionID, runID, err)
		}
		for _, m := range raw {
			out = append(out, ui.Message{
				ID:                m.ID,
				RunID:             m.RunID,
				Author:            m.Author,
				Kind:              m.Kind,
				Role:              m.Role,
				Summary:           m.Summary,
				Body:              m.Body,
				Refs:              append([]string(nil), m.Refs...),
				CollapseByDefault: m.CollapseByDefault,
				At:                m.At,
			})
		}
	}
	if sigOK {
		b.cacheMu.Lock()
		b.feedCache = feedCacheEntry{valid: true, key: key, messages: cloneUIMessages(out)}
		b.cacheMu.Unlock()
	}
	return out, true, nil
}

// M3SessionDetail 实现 ui 的可选详情提供者：只读返回某 run 内某成员的最新运行事实、动作 claims
// 与持久化事件条目。runID/memberID 必须非空并精确命中 ep.Runs[runID] 所属会话的冻结成员
// （SessionState.Roles、Bindings、FrozenRules.Roles 同时记录该成员）；未知 run、未知成员或空参数
// 一律返回零值 live/claims 与空 items，绝不回退到活动会话或其它 run，也不读取别的成员事件。
//
// P1a 没有单 step 路由：live.StepID 固定为 runID+":"+memberID 的成员范围路由标记，不是真实
// Engine step ID；因此 items 以 stepID="" 调用 DetailReader（空=该成员在该 run 的全部 step），
// 避免拿合成标记当真实 step 查询而查不到。Caps 全 false；停止证明字段与 Unknown 字段保守留零
// （P3c 的 StopFacts 映射只走 M3StepDetail；此 P1a 成员范围路径没有单一 step 归属，不宣称停止已证实）；
// Allow* 全 false 并附只读原因；本方法不调用模型、不写状态。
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
	// 本 P1a 成员范围路径没有单一 step 归属，保守不宣称停止已证实（P3c 映射见 M3StepDetail/stepDetailLive）。
	return live, readOnlyDetailClaims(), b.memberDetailItems(runID, memberID)
}

// M3StepDetail 实现 ui.M3StepDetailProvider：按真实 run/member/step 与 filter/page/pageSize 读取持久详情。
//
//   - runID 必须命中当前 Engine 投影；memberID 必须是该 run 所属会话的冻结成员（沿用 memberBelongsToRun）；
//     未知/空参数或跨会话成员返回零值 live/claims、空 items、total=0、hasMore=false。
//   - stepID 为真实 step 且属于该 member 时，live 取该 step 的 Status/CancelRequested/Abandoned/
//     Worktree/WorkPackage/Round/Cwd，DetailReader 以该 stepID 过滤；不属于该 member 或未知 step 一律按未知路由返回零值。
//   - stepID 为空或等于 memberScopeStepID(runID, memberID) 的 P1a 合成成员范围标记时，按成员范围处理：
//     DetailReader 以 stepID="" 读取该成员全部 step 的事件，live.StepID 返回合成路由标记、不回写为真实 step；
//     成员范围没有单一 sealed step prompt，复制保持禁用并给出原因。合成标记绝不当作真实 step 查询。
//   - items/total/hasMore 按 DetailReader.Detail 的过滤/分页结果；filter 非法或读取失败、JournalCorrupt=true 时
//     返回空 items、total=0、hasMore=false（不把损坏日志前缀当完整结果）；page/pageSize 由 DetailReader 规范化。
//   - 仅真实 step 的 PromptStored/HasPromptRef 由 DetailReader.CopyPrompt 成功与否决定；AllowViewPrompt 仅在
//     真实 step 的 sealed prompt 可读时为 true。AllowCancel 仅在真实 step 状态为 running 时为 true 且
//     CancelReason 为空（配合同一 step 的 cancel → step.cancel 映射）；其它状态/成员范围取消禁用并说明
//     原因。Retry/Rework 仍为 false 并说明 P2 未接线；PauseSupported/Caps 全 false。P3c 起停止相关字段
//     由该 step 的 StopFacts 如实映射（真实 step 路由取该 step；成员范围取代表步骤的真实 facts；
//     M3SessionDetail 的 P1a 兼容路径仍保守留零）；无 facts 或仍有 Unknown 时保持未证实，绝不把
//     ExitCode=0/部分证据显示为已停止。只读、不调模型。
//
// 只读缓存：每次先按最新投影校验 run/成员/step 归属（非法路由不会命中或写入缓存）；合法路由的缓存键
// 包含查询参数、ep.Version、events.jsonl 与 meta.json 的 stat、prompts 目录全部条目（名称/大小/修改
// 时间，覆盖 prompt 新增/替换/删除）。详情读取错误、JournalCorrupt、stat 失败或非「文件不存在」的 prompt
// 读取错误不缓存；命中时返回 live/items 的深拷贝。任何文件状态变化都会使键变化，绝不复用旧缓存当新结果。
//
// 已知限制：本接口没有 error 返回值，DetailReader 的读取错误或非法 filter 只能表示为空 items、
// total=0、hasMore=false（不伪造，但不带具体错误文案）；如需向 UI 区分展示读取错误，需后续扩展接口。
func (b *Backend) M3StepDetail(runID, memberID, stepID, filter string, page, pageSize int) (ui.DetailLiveState, ui.DetailClaims, []ui.DetailItemView, int, bool) {
	if runID == "" || memberID == "" {
		return ui.DetailLiveState{}, ui.DetailClaims{}, []ui.DetailItemView{}, 0, false
	}
	ep := b.eng.Projection()
	run, ok := ep.Runs[runID]
	if !ok || !memberBelongsToRun(ep, run, memberID) {
		return ui.DetailLiveState{}, ui.DetailClaims{}, []ui.DetailItemView{}, 0, false
	}
	memberScope := stepID == "" || stepID == memberScopeStepID(runID, memberID)
	var step *engine.Step
	queryStep := stepID
	if memberScope {
		step = memberStep(run, memberID)
		queryStep = ""
		stepID = memberScopeStepID(runID, memberID)
	} else {
		s := run.Steps[stepID]
		if s == nil || string(s.MemberID) != memberID {
			return ui.DetailLiveState{}, ui.DetailClaims{}, []ui.DetailItemView{}, 0, false
		}
		step = s
	}

	runDir := b.eng.Store().RunDir(runID)
	eventsSig, okEvents := statSignature(filepath.Join(runDir, "events.jsonl"))
	metaSig, okMeta := statSignature(filepath.Join(runDir, "meta.json"))
	promptsSig, okPrompts := dirEntriesSignature(filepath.Join(runDir, "prompts"))
	sigOK := okEvents && okMeta && okPrompts
	key := stepDetailCacheKey{
		runID: runID, memberID: memberID, stepID: stepID, filter: filter,
		page: page, pageSize: pageSize, version: ep.Version,
		eventsSig: eventsSig, metaSig: metaSig, promptsSig: promptsSig,
	}
	if sigOK {
		b.cacheMu.Lock()
		if b.stepDetailCache.valid && b.stepDetailCache.key == key {
			v := b.stepDetailCache.value
			b.cacheMu.Unlock()
			return cloneDetailLive(v.live), v.claims, cloneDetailItems(v.items), v.total, v.hasMore
		}
		b.cacheMu.Unlock()
	}

	resultCacheable := true
	reader, err := engine.NewDetailReader(b.storeRoot, b.detailOpts...)
	if err != nil {
		resultCacheable = false
		promptErr := fmt.Errorf("打开详情读取器: %w", err)
		allowCancel := !memberScope && step != nil && step.Status == engine.StepRunning
		return stepDetailLive(run, memberID, step, stepID, memberScope, false, engine.DetailMeta{}),
			stepDetailClaims(memberScope, false, promptErr, allowCancel, memberLiveStatus(step)), []ui.DetailItemView{}, 0, false
	}
	defer reader.Close()

	res, derr := reader.Detail(runID, memberID, queryStep, filter, page, pageSize)
	items := []ui.DetailItemView{}
	total, hasMore := 0, false
	var persistedMeta engine.DetailMeta
	if derr == nil && !res.JournalCorrupt {
		items = mapDetailItems(res.Items)
		total = res.Total
		hasMore = res.HasMore
		persistedMeta = res.Meta
	} else {
		resultCacheable = false
	}

	promptOK := false
	var promptErr error
	if !memberScope {
		if _, perr := reader.CopyPrompt(runID, stepID); perr == nil {
			promptOK = true
		} else {
			promptErr = perr
			if !errors.Is(perr, os.ErrNotExist) {
				resultCacheable = false
			}
		}
	}
	live := stepDetailLive(run, memberID, step, stepID, memberScope, promptOK, persistedMeta)
	// 取消能力只对「真实 running step」开放：成员范围/合成路由没有单一 step，queued/done/cancelling/
	// 其它状态不能把 step.cancel 伪装成当前可用的取消入口（UI 仍按 live.Status 禁用并说明原因）。
	allowCancel := !memberScope && step != nil && step.Status == engine.StepRunning
	claims := stepDetailClaims(memberScope, promptOK, promptErr, allowCancel, memberLiveStatus(step))
	if sigOK && resultCacheable {
		b.cacheMu.Lock()
		b.stepDetailCache = stepDetailCacheEntry{
			valid: true, key: key,
			value: stepDetailCacheValue{live: cloneDetailLive(live), claims: claims, items: cloneDetailItems(items), total: total, hasMore: hasMore},
		}
		b.cacheMu.Unlock()
	} else if !resultCacheable {
		b.cacheMu.Lock()
		if b.stepDetailCache.valid && b.stepDetailCache.key == key {
			b.stepDetailCache.valid = false
		}
		b.cacheMu.Unlock()
	}
	return live, claims, items, total, hasMore
}

// M3StepPrompt 实现 ui.M3StepPromptSource：按真实 run/step 读取 SealPrompt 落盘的原始 prompt 完整字节。
// 只接受当前 Engine 投影中真实存在的 run 与 step（合成成员范围标记不会命中 run.Steps）；run、step 不存在
// 或 CopyPrompt 读取/摘要校验失败时返回 false，绝不重新拼接或虚构原文。读取不调模型、不写状态。
func (b *Backend) M3StepPrompt(runID, stepID string) (string, bool) {
	if runID == "" || stepID == "" {
		return "", false
	}
	ep := b.eng.Projection()
	run, ok := ep.Runs[runID]
	if !ok {
		return "", false
	}
	if _, ok := run.Steps[stepID]; !ok {
		return "", false
	}
	reader, err := engine.NewDetailReader(b.storeRoot, b.detailOpts...)
	if err != nil {
		return "", false
	}
	defer reader.Close()
	raw, err := reader.CopyPrompt(runID, stepID)
	if err != nil {
		return "", false
	}
	return raw, true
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
	defaultInstanceID := ""
	if member := defaultMemberID(sess); member != "" {
		defaultInstanceID = sess.Bindings[member].AgentID
	}
	out := ui.SessionProjection{
		ID:                id,
		Dir:               sess.Dir,
		Frozen:            sess.Frozen,
		DefaultRole:       sess.DefaultRole,
		Model:             model,
		DriverID:          driverID,
		DefaultInstanceID: defaultInstanceID,
		WorkMerge:         sess.Merge,
		MainMerge:         sessionMainMerge(sess),
		FrozenSummary:     frozenSummary(sess),
		BackendSessID:     backendSessID,
		Closed:            sess.Closed,
	}
	if run, ok := sessionRun(sess, runs); ok {
		out.Run = mapRun(run)
	}
	return out
}

// sessionMainMerge 读取冻结会话的主分支合回模式（FrozenRules.Merge 的 main 部分）；旧会话无该字段时
// ParseFrozenMerge 返回默认 manual。损坏/无法解析时返回空串让 UI 不渲染/不伪造模式（fail-closed）。
func sessionMainMerge(sess engine.SessionState) string {
	fm, err := engine.FrozenMergeFromRules(sess.FrozenRules)
	if err != nil {
		return ""
	}
	return fm.Main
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
//   - CanFinish/FinishReason 由 runFinishBlockedReason 从真实 run 事实判定（仅 engine 后端填，LocalEngine 零值）。
func mapRun(run engine.RunState) *ui.RunProjection {
	blocked := runFinishBlockedReason(run)
	// 逐条 AC 判定/证据原样深拷贝映射；缺失保持 nil，不猜不补造。
	var verdictItems []ui.VerdictItemView
	if len(run.FinalVerdictItems) > 0 {
		verdictItems = make([]ui.VerdictItemView, len(run.FinalVerdictItems))
		for i, item := range run.FinalVerdictItems {
			verdictItems[i] = ui.VerdictItemView{AC: item.AC, Pass: item.Pass, Evidence: item.Evidence}
		}
	}
	return &ui.RunProjection{
		RunID:        run.ID,
		Status:       runStatus(run),
		Err:          run.Reason,
		CanFinish:    blocked == "",
		FinishReason: blocked,
		// 终验/主分支合回只读事实：Engine 权威校验后的 RunState 字段原样映射；AC 名单深拷贝。
		FinalVerdictRequested: run.FinalVerdictRequested,
		FinalVerdictMember:    string(run.FinalVerdictMember),
		FinalVerdictACs:       append([]string(nil), run.FinalVerdictACs...),
		FinalVerdictStepID:    run.FinalVerdictStepID,
		FinalVerdictOverall:   run.FinalVerdictOverall,
		FinalVerdictReason:    run.FinalVerdictReason,
		FinalVerdictDigest:    run.FinalVerdictDigest,
		FinalVerdictItems:     verdictItems,
		MainMergeStatus:       run.MainMergeStatus,
		MainMergeSHA:          run.MainMergeSHA,
		MainMergeReason:       run.MainMergeReason,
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

// defaultMemberID 定位默认角色实际使用的默认成员：与 buildStartPayload/defaultReadOnlyMember 同口径，
// 取 sess.FrozenRules.Roles 声明顺序中 DefaultRole 的首个启用且 Member!="" 的成员，并确认它同时存在于
// sess.Roles 与 sess.Bindings。不能按 role.role 或字典序猜：analyst/reviewer 可配置多个成员，声明序
// [lead, aaa] 的默认成员是 lead；按字典序取 aaa 会把 aaa 的 pick 模型/实例串给 lead（或让 new-session
// 继承错成员的 Model/DriverID）。声明了该角色候选但会话角色/绑定缺它时返回空（冻结快照已不一致，不
// 跳过它去猜后面的成员或旧启发式）。仅 FrozenRules.Roles 没有该角色声明（旧会话/legacy 夹具）时回退旧
// 启发式（role.role → 字典序首个该角色成员）。
func defaultMemberID(sess engine.SessionState) string {
	role := strings.TrimSpace(sess.DefaultRole)
	if role == "" {
		return ""
	}
	for _, r := range sess.FrozenRules.Roles {
		if r.RoleID != role || r.Disabled {
			continue
		}
		if r.Member == "" {
			continue
		}
		member := string(r.Member)
		if isSessionMember(sess, member) {
			return member
		}
		// 声明序中的候选与实际会话角色/绑定不一致：不猜另一个成员。
		return ""
	}
	return legacyDefaultMemberID(sess, role)
}

func legacyDefaultMemberID(sess engine.SessionState, role string) string {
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

// stepDetailLive 组合真实投影里的 step 事实、持久事件 meta 与真实 prompt 存在性生成详情 live。
// 成员范围（memberScope=true）沿用 P1a 的代表步骤与成员级 Abandoned 语义；真实 step 路由只认该 step
// 自己的 CancelRequested 与 Abandoned（同成员其它 step 的放弃不污染本 step）。
//
// P3c 起把真实 step.StopFacts 如实投影：ProcessTreeReaped/ClosedOutputs 原样复制；ToolsStopped 仅在
// 工具证据非空且 UnknownTools 为空时为真，EffectsStopped 同理；Unknown* 列表复制并驱动 Unknown 标志。
// 成员范围路由取代表步骤的真实 StopFacts（M3SessionDetail 的 P1a 兼容路径仍不映射）。无 StopFacts 时
// 保持零/未证实，绝不因 ExitCode=0 或证据部分存在宣称已停止；Caps 仍保守留零（workbench 未保存 step
// 协商能力，不能把 discovery Caps 当协商结果）。
func stepDetailLive(run engine.RunState, memberID string, step *engine.Step, routeStepID string, memberScope, promptOK bool, persisted engine.DetailMeta) ui.DetailLiveState {
	abandoned := memberAbandoned(run, memberID)
	if !memberScope {
		abandoned = stepAbandoned(run, step)
	}
	live := ui.DetailLiveState{
		RunID:           run.ID,
		MemberID:        memberID,
		StepID:          routeStepID,
		StepMemberID:    memberID,
		Status:          memberLiveStatus(step),
		CancelRequested: step != nil && step.CancelRequested,
		Abandoned:       abandoned,
		Meta:            stepDetailMeta(run, step, persisted),
	}
	if promptOK {
		live.PromptStored = true
		live.HasPromptRef = true
	}
	if step != nil {
		if f := step.StopFacts; f != nil {
			live.ProcessTreeReaped = f.ProcessTreeReaped
			live.ClosedOutputs = f.ClosedOutputs
			live.ToolsStopped = len(f.ToolEvidence) > 0 && len(f.UnknownTools) == 0
			live.EffectsStopped = len(f.EffectEvidence) > 0 && len(f.UnknownEffects) == 0
			live.ToolsUnknown = len(f.UnknownTools) > 0
			live.EffectsUnknown = len(f.UnknownEffects) > 0
			live.UnknownTools = append([]string(nil), f.UnknownTools...)
			live.UnknownEffects = append([]string(nil), f.UnknownEffects...)
			live.UnknownScopes = append([]string(nil), f.UnknownScopes...)
		}
	}
	return live
}

// stepDetailMeta 以真实 step 字段为主，再用 DetailReader 从持久事件/绑定/meta.json 读出的真实事实
// 补齐缺失项（sessionId/branch/耗时等）；两边都没有的事实保持零值，不猜。
func stepDetailMeta(run engine.RunState, step *engine.Step, persisted engine.DetailMeta) ui.DetailMetaView {
	meta := memberDetailMeta(run, step)
	if meta.SessionID == "" {
		meta.SessionID = persisted.SessionID
	}
	if meta.Cwd == "" {
		meta.Cwd = persisted.Cwd
	}
	if meta.Worktree == "" {
		meta.Worktree = persisted.Worktree
	}
	if meta.Branch == "" {
		meta.Branch = persisted.Branch
	}
	if meta.WorkPackage == "" {
		meta.WorkPackage = persisted.WorkPackage
	}
	if meta.Round == 0 && persisted.RoundKnown {
		meta.Round = persisted.Round
	}
	if persisted.DurationKnown {
		meta.DurationMs = persisted.DurationMs
		meta.DurationKnown = true
	}
	return meta
}

// stepAbandoned 只按本 step 的真实放弃事实判断：step 状态为 abandoned，或本 run 的 Abandonment
// 明确指向该 step（MemberID 为空时仍要求 StepID 匹配）。绝不借用其它 step 或其它 run 的记录。
func stepAbandoned(run engine.RunState, step *engine.Step) bool {
	if step == nil {
		return false
	}
	if step.Status == engine.StepAbandoned {
		return true
	}
	for _, ab := range run.Abandonments {
		if ab.StepID != step.ID {
			continue
		}
		if ab.MemberID == "" || string(ab.MemberID) == string(step.MemberID) {
			return true
		}
	}
	return false
}

// stepDetailClaims 生成详情 claims：AllowViewPrompt 仅在真实 step 的 sealed prompt 可读时为 true；
// AllowCancel 仅在真实 running step（allowCancel=true）时为 true 且 CancelReason 留空，其它状态/成员
// 范围一律禁用并说明真实原因；重试/打回仍禁用并说明 P2 未接线；PauseSupported/Caps 全 false。
// 成员范围无单一 step prompt，始终禁用复制并说明原因；真实 step 缺少 prompt 时保留 CopyPrompt 的
// 真实错误说明。
func stepDetailClaims(memberScope, promptOK bool, promptErr error, allowCancel bool, status string) ui.DetailClaims {
	claims := ui.DetailClaims{
		AllowViewPrompt: promptOK,
		AllowCancel:     allowCancel,
		AllowRetry:      false,
		RetryReason:     detailRetryReadOnlyReason,
		AllowRework:     false,
		ReworkReason:    detailReworkReadOnlyReason,
		PauseSupported:  false,
	}
	switch {
	case allowCancel:
		claims.CancelReason = ""
	case memberScope:
		claims.CancelReason = detailCancelMemberScope
	case status == "":
		claims.CancelReason = fmt.Sprintf(detailCancelNotRunningFmt, "idle")
	default:
		claims.CancelReason = fmt.Sprintf(detailCancelNotRunningFmt, status)
	}
	if promptOK {
		return claims
	}
	switch {
	case memberScope:
		claims.PromptReason = detailPromptScopeReason
	case promptErr != nil:
		claims.PromptReason = fmt.Sprintf("该 step 没有可读取的 sealed prompt 原件（%v），不能复制 prompt", promptErr)
	default:
		claims.PromptReason = "该 step 没有可读取的 sealed prompt 原件，不能复制 prompt"
	}
	return claims
}

// mapDetailItems 把 DetailReader 的 DetailEvent 原样映射为 UI 展示条目（seq/kind/origin/phase/body/
// truncated/isDiagnostic 逐项保留），不重新排序或过滤。
func mapDetailItems(evs []engine.DetailEvent) []ui.DetailItemView {
	out := make([]ui.DetailItemView, 0, len(evs))
	for _, ev := range evs {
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
	return out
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

// readOnlyDetailClaims 返回 P1a 成员范围详情的 claims：没有单一真实 step 可操作，取消/重试/打回/
// 复制全部禁用并给出明确原因，避免把适配层缺口误显示为权限不足。Caps 全 false（Engine 不保存 driver
// 协商能力）。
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
		out = append(out, mapDetailItems(res.Items)...)
		if !res.HasMore {
			break
		}
	}
	if out == nil {
		out = []ui.DetailItemView{}
	}
	return out
}
