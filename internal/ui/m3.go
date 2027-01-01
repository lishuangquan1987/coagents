package ui

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// DetailPresentation 模式常量：宽窗右侧抽屉 drawer，窄窗整页路由 page。
const (
	DetailPresentationDrawer = "drawer"
	DetailPresentationPage   = "page"
)

// m3DetailPageSize 是 M3 详情每页条数的默认值（与 BuildDetailView 的初始 PageSize 一致）。
const m3DetailPageSize = 50

// MemberBadge 是群聊顶部头像条中的一个成员标识。
type MemberBadge struct {
	MemberID string
	Label    string
	Role     string
	Initial  string
}

// M3View 是 M3 桌面群聊主视图的只读投影：聚合 M1 会话/冻结/运行事实、
// 群聊气泡、成员头像条与成员详情导航（drawer 或整页 page）。
type M3View struct {
	Width   int
	Layout  LayoutParams
	Bubbles []BubbleView
	Members []MemberBadge
	// Cards 是当前活动会话的只读卡片快照（来自可选 M3CardsProvider）。
	// 无 provider、无卡或读取失败时为 nil；每次 View 都重新读取，不缓存旧卡。
	// P4b 起 Card.DraftAnswers 叠加控制器本次本地草稿，CardConfirm 为待二次确认的危险动作；
	// 两者都不是 Engine 持久事实，成功与否以下一次 provider 刷新为准。
	Cards []CardView
	// CardConfirm 是控制器持有的危险动作待确认快照（approve/merge/abandon/rework）；无待确认时为 nil。
	// 它保留用户的确认输入便于失败后重试；对应卡片消失/动作禁用时 ConfirmCardAction 会重新校验并拒绝发送。
	CardConfirm *CardConfirmView
	// CardSubmitting 是默认桌面包装层当前正在异步提交的 approve/merge/rework 确认快照；无异步提交时为 nil。
	// 它只表示「正在提交…」，不是业务成功/发布/打回事实；提交结束或会话切换后清空。
	// 同步调用 ConfirmCardAction 的测试/直接调用方不会设置它；旧调用方不读取时为 nil。
	CardSubmitting *CardSubmittingView
	// Sessions 是当前 M1 视图的全部工作会话（含未冻结草稿、已冻结/已关闭会话及其 Run 状态），
	// 沿用 M1 SessionView 的字段语义与投影顺序，供 M3 会话条只读渲染和本地切换使用。
	Sessions []SessionView
	// WorkspaceGroups 是按工作区分组的全部会话（M1 Workspaces 顺序，其后追加仅存在于会话的目录），
	// 供左侧栏以“工作区 → 会话”层级渲染；Path 是工作区目录、Name 是短名、Active 是当前活动工作区。
	// 它是只读派生视图，不改变 M1/M3 既有的活动会话、草稿或命令语义。
	WorkspaceGroups    []WorkspaceGroupView
	DetailOpen         bool
	DetailPresentation string // "drawer" | "page"
	Detail             NavState
	DetailView         DetailView
	DetailPage         DetailPage
	DetailTitle        string
	Frozen             bool
	DefaultRole        string
	WorkMerge          string // 仅 engine 后端支持时非空：草稿 manual/auto，冻结真实 Merge；LocalEngine 恒空
	MainMerge          string // 仅 engine 后端支持时非空：草稿 manual/auto（默认 manual），冻结真实 main 模式；LocalEngine 恒空
	RoleOptions        []string
	Model              string
	DriverID           string
	DefaultInstanceID  string // 默认角色首成员的当前实例：冻结为解析结果，草稿为显式选择（空=跟随默认）
	DraftInput         string
	Notice             string
	StopBanner         string
	CanEditSelectors   bool
	Buttons            []ActionButton
	ChatRunID          string
	ActiveSessionID    string
	Workspace          string
	Running            bool
	QueuedInputs       []QueuedInput
	InputPlaceholder   string
	MemberScopedEvents string // 详情面板当前过滤的成员/事件范围说明
	// RoleTemplates 是当前活动工作区的角色模板摘要（含成员、sandbox、可编辑/覆盖标记），深拷贝自 M1 视图。
	// DiscoveryInstances 是发现层全部实例（含不可用实例的真实状态/原因）；“本机 Agent CLI”总览展示全部，
	// 角色成员编辑器只列 available 选项。
	// DiscoveryScanning/DiscoverySkipped/DiscoveryStatus/DiscoveryError 是发现层只读状态（值拷贝自投影），
	// 仅用于“本机 Agent CLI”总览展示扫描中/跳过/错误等真实状态；不新增扫描或探测能力。
	// RoleEdit 是 controller 本地的角色编辑草稿（新建/内置成员/自定义角色全字段/Round47 内置角色模板字段，不持久化、不改投影）；无草稿时为 nil。
	// RoleDelete 是 controller 本地“删除自定义角色”待确认快照；无待确认时为 nil。两者都不是投影事实。
	RoleTemplates       []RoleTemplateSummary
	RoleCatalogEditable bool   // 仅 engine 后端可新建/编辑/删除自定义角色与编辑内置角色模板；LocalEngine 为 false
	BackendKind         string // 从 M1 View 复制的只读后端类别；仅用于本地只读后端引导显示
	DiscoveryInstances  []DriverInstance
	DiscoveryScanning   bool
	DiscoverySkipped    bool
	DiscoveryStatus     string
	DiscoveryError      string
	RoleEdit            *RoleEditView
	RoleDelete          *RoleDeleteView
	// FinalVerdict*/MainMerge* 来自当前活动会话 RunProjection 的只读终验/主分支合回事实（Engine 校验后归一）。
	// 无请求/无数据/LocalEngine 时保持零值，终验页与阶段条不伪造结论。
	FinalVerdictRequested bool
	FinalVerdictMember    string
	FinalVerdictACs       []string
	FinalVerdictStepID    string
	FinalVerdictOverall   string
	FinalVerdictReason    string
	FinalVerdictDigest    string
	FinalVerdictItems     []VerdictItemView
	MainMergeStatus       string
	MainMergeSHA          string
	MainMergeReason       string
}

// M3Controller 协调 M1 会话命令、群聊展示状态（折叠/草稿/排队）与成员详情导航。
// 所有业务规则与冻结状态仍只由 M1Engine 决定；本类型不 import mygo 或 internal/engine。
// 引擎可选择实现 M3SessionFeedProvider（权威 feed）、M3StepDetailProvider（真实 step 详情）、
// M3StepPromptSource（sealed step prompt）、M3CardsProvider（卡片）、CardCommandSink（P4b 卡片命令）
// 与既有 M3StepActionEngine；
// 未实现时沿用 legacy 路径（Cards 为空，不渲染卡片区）。
type M3Controller struct {
	mu                sync.Mutex
	eng               M1Engine
	m1                *Controller
	inbox             *ChatInbox
	messages          []Message
	width             int
	detailOpen        bool
	nav               NavState
	detailLive        DetailLiveState
	detailClaims      DetailClaims
	detailItems       []DetailItemView
	detailFilterField string
	detailPageField   int
	// feedNotice 记录最近一次权威 feed 读取失败的真实错误提示；读取成功/回退 legacy 时清空。
	feedNotice string
	chatRunID  string
	notice     string
	// clipboard 由桌面装配注入系统剪贴板；测试注入内存写入器，普通测试不会触碰真实剪贴板。
	clipboard func(string) error
	// lastCopiedRunID/lastCopiedPrompt 只记录最近一次真实成功写入剪贴板的原文，失败不更新。
	lastCopiedRunID  string
	lastCopiedPrompt string
	// cardDrafts 是按 cardID → questionID 保存的问题回答草稿（原文，不写 Question.Answers/Exam，
	// 不发 Engine 命令）；仅由 SetCardAnswer 写入、成功回答/切换会话/新建/打开工作区时清空。
	cardDrafts map[string]map[string]string
	// pendingConfirm 是危险动作的待二次确认状态（approve/merge/abandon/rework）；View 以 CardConfirm 拷贝暴露。
	// 第一次 CardAction 只设置它不发送；CancelCardConfirm 或成功确认后清空。
	pendingConfirm *CardConfirmView
	// cardSubmitting 是默认层异步确认（approve/merge/rework）的提交快照，受 c.mu 保护；非 nil 时拒绝重复确认，
	// 忽略输入修改/取消，View 以 CardSubmitting 深拷贝暴露；提交结束或 resetSessionViewLocked 清空。
	cardSubmitting *m3CardSubmitting
	// sessionEpoch 在 resetSessionViewLocked 时递增；切换会话前启动的异步确认完成后据此不把结果写回新会话。
	sessionEpoch uint64
	// roleEdit 是角色编辑器的本地草稿（P7a 内置成员；Round45 新建；Round46 自定义全字段；Round47 内置角色名称/Prompt/启用停用）；仅由角色编辑方法修改，保存/恢复/取消/切换会话时清空。
	// 它不是投影事实，保存成功后不本地改 RoleTemplates，下一次 View 读真实投影。
	roleEdit *roleEditDraft
	// roleDelete 是删除自定义角色的本地待确认快照；Request 只设置，Confirm 成功后清，失败保留；取消/切换会话/Close 清。
	roleDelete *RoleDeleteView
}

// NewM3Controller 创建绑定 M1Engine 的 M3 桌面控制器。
func NewM3Controller(eng M1Engine) *M3Controller {
	c := &M3Controller{
		eng:               eng,
		m1:                NewController(eng),
		inbox:             NewChatInbox(""),
		width:             1280,
		detailFilterField: "all",
		detailPageField:   1,
	}
	// 重开/恢复后活动会话已有最新 run 时，让聊天路由初始即指向它（不触发任何引擎动作）。
	if p := eng.Projection(); p.ActiveSessionID != "" {
		if sess, ok := findSessionProjection(p, p.ActiveSessionID); ok && sess.Run != nil && sess.Run.RunID != "" {
			c.chatRunID = sess.Run.RunID
			c.inbox.RunID = sess.Run.RunID
		}
	}
	return c
}

// Engine 返回注入的 M1Engine。
func (c *M3Controller) Engine() M1Engine { return c.eng }

// SetWindowWidth 更新窗口宽度；若详情已打开，按新宽度在 drawer/page 间切换，
// 并保留当前选中成员、过滤条件与页码。
func (c *M3Controller) SetWindowWidth(w int) {
	if w <= 0 {
		w = 1024
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.width = w
	if c.detailOpen {
		c.rebuildDetailLocked()
	}
}

// SetMessages 更新群聊消息流（通常由 feed.jsonl 投影转换而来，不解析正文充当命令）。
func (c *M3Controller) SetMessages(msgs []Message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.messages = append([]Message(nil), msgs...)
	for i := range c.messages {
		c.messages[i].Refs = append([]string(nil), msgs[i].Refs...)
	}
	lastRun := ""
	for i := len(c.messages) - 1; i >= 0; i-- {
		if c.messages[i].RunID != "" {
			lastRun = c.messages[i].RunID
			break
		}
	}
	if lastRun != "" {
		c.inbox.RunID = lastRun
		if !c.detailOpen {
			c.chatRunID = lastRun
		}
	}
}

// OpenMemberDetail 打开指定成员、指定 step 的详情（宽窗 drawer / 窄窗 page）。
// 详情路由严格限定在 (runID, memberID, stepID)，过滤其它成员的事件不属于此路由。
// 这是公开注入入口：同样按引擎实际可选能力做归一化，无能力引擎不会出现 enabled 的 copy/retry/rework。
func (c *M3Controller) OpenMemberDetail(memberID, stepID, runID string, live DetailLiveState, claims DetailClaims) {
	live.RunID, live.MemberID, live.StepID = runID, memberID, stepID
	live, claims = c.normalizeDetailProjection(live, claims)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.detailLive = live
	c.detailClaims = claims
	c.detailOpen = true
	c.detailItems = nil
	c.detailFilterField = "all"
	c.detailPageField = 1
	c.inbox.RunID = runID
	c.chatRunID = runID
	// 先按目标三元组初始化路由，再统一由 rebuildDetailLocked 计算分页与过滤。
	c.nav = OpenDetailNav(c.width, runID, memberID, stepID, live, claims)
	c.rebuildDetailLocked()
}

// firstDetailRef 取消息 Refs 中第一个非标记引用（跳过 detail:/artifact: 标记）作为 stepID。
func firstDetailRef(refs []string) string {
	for _, ref := range refs {
		if strings.TrimSpace(ref) == "" || strings.HasPrefix(ref, "detail:") || strings.HasPrefix(ref, "artifact:") {
			continue
		}
		return ref
	}
	return ""
}

// sessionFeed 读取引擎可选实现的权威会话 feed。authoritative=true 时返回的副本是该会话群聊唯一真相：
// 调用方只能展示它，不能再叠加 c.messages 回显或合成的 Final 气泡。err 非空时返回包装错误且
// authoritative 为 false；调用方必须先看 err，不得据此回退到合成消息。authoritative=false 且 err==nil
// 表示引擎没有声明权威性，沿用 legacy 历史/本地消息路径。
func (c *M3Controller) sessionFeed(sessionID string) ([]Message, bool, error) {
	provider, ok := c.eng.(M3SessionFeedProvider)
	if !ok {
		return nil, false, nil
	}
	raw, authoritative, err := provider.M3SessionFeed(sessionID)
	if err != nil {
		return nil, false, fmt.Errorf("读取会话 %q 的群聊 feed 失败: %w", sessionID, err)
	}
	if !authoritative {
		return nil, false, nil
	}
	out := make([]Message, 0, len(raw))
	for _, m := range raw {
		cp := m
		cp.Refs = append([]string(nil), m.Refs...)
		out = append(out, cp)
	}
	return out, true, nil
}

// sessionCards 读取可选 M3CardsProvider 为指定会话返回的只读卡片：每次 View 都 fresh 读取，不缓存。
// 未实现 provider 时返回 nil；读取失败返回包装后的真实错误（调用方写入 Notice），绝不回退旧卡或合成卡。
func (c *M3Controller) sessionCards(sessionID string) ([]CardView, error) {
	provider, ok := c.eng.(M3CardsProvider)
	if !ok {
		return nil, nil
	}
	raw, err := provider.M3Cards(sessionID)
	if err != nil {
		return nil, fmt.Errorf("读取会话 %q 的卡片失败: %w", sessionID, err)
	}
	// 过滤空卡/空 ID，按 ID 去重保留 provider 顺序，并深拷贝隔离 provider 的可变内存。
	return normalizeCardViews(raw), nil
}

// visibleMessages 返回当前群聊可见的全部消息：
//   - 引擎实现权威 feed（authoritative=true）时只返回 feed 消息（保持顺序/ID/Refs），不混入本地回显或合成气泡；
//     feed 读取失败时记录真实错误提示并返回空，不退回合成；
//   - 否则沿用 legacy 路径：当前活动会话的恢复历史（仅当该会话是恢复会话时）前置于外部注入的 c.messages，
//     再加上当前活动会话的引擎输出气泡。
//
// 引擎气泡只存在于投影/View 中，OpenBubble/OpenMessageDetail 必须能解析它们，否则点击成员/气泡无反应。
func (c *M3Controller) visibleMessages(p Projection, activeSessionID string) []Message {
	feed, authoritative, feedErr := c.sessionFeed(activeSessionID)
	if feedErr != nil {
		c.mu.Lock()
		c.feedNotice = feedErr.Error()
		c.mu.Unlock()
		return nil
	}
	c.mu.Lock()
	c.feedNotice = ""
	c.mu.Unlock()
	if authoritative {
		return feed
	}
	history := c.historyMessages(activeSessionID)
	c.mu.Lock()
	local := make([]Message, len(c.messages))
	for i, m := range c.messages {
		local[i] = m
		local[i].Refs = append([]string(nil), m.Refs...)
	}
	c.mu.Unlock()
	out := mergeReopenFeed(history, local)
	for _, em := range engineRunMessages(p, activeSessionID) {
		exists := false
		for _, m := range out {
			if m.ID == em.ID {
				exists = true
				break
			}
		}
		if !exists {
			out = append(out, em)
		}
	}
	return out
}

// historyMessages 取引擎在某会话下恢复的群聊历史（只读副本），供当前活动会话使用：
// 传空会话、非恢复会话（如 NewSession/OpenWorkspace 新建的会话）或引擎未实现 M3FeedProvider 时返回 nil，
// 绝不把旧恢复会话的历史带入新会话。
func (c *M3Controller) historyMessages(sessionID string) []Message {
	if sessionID == "" {
		return nil
	}
	provider, ok := c.eng.(M3FeedProvider)
	if !ok {
		return nil
	}
	raw := provider.M3FeedMessages(sessionID)
	out := make([]Message, 0, len(raw))
	for _, m := range raw {
		cp := m
		cp.Refs = append([]string(nil), m.Refs...)
		out = append(out, cp)
	}
	return out
}

// mergeReopenFeed 把恢复历史前置于本进程消息：与历史 ID 相同的本地消息不重复追加（历史优先），
// 其余消息保持各自原有顺序。不改写传入切片。
func mergeReopenFeed(history, local []Message) []Message {
	out := make([]Message, 0, len(history)+len(local))
	seen := make(map[string]bool, len(history)+len(local))
	appendUnique := func(m Message) {
		if m.ID != "" {
			if seen[m.ID] {
				return
			}
			seen[m.ID] = true
		}
		out = append(out, m)
	}
	for _, m := range history {
		appendUnique(m)
	}
	for _, m := range local {
		appendUnique(m)
	}
	return out
}

func (c *M3Controller) findVisibleMessage(messageID string) (Message, bool) {
	p := c.eng.Projection()
	m1v := c.m1.View()
	for _, m := range c.visibleMessages(p, m1v.ActiveSessionID) {
		if m.ID == messageID {
			return m, true
		}
	}
	return Message{}, false
}

// OpenMessageDetail 点击带 refs 的成员气泡时打开该气泡所属成员的详情。
// stepID 取 Refs 中第一个非标记引用（跳过 detail:/artifact: 标记），runID 取消息所属 run。
func (c *M3Controller) OpenMessageDetail(messageID string, live DetailLiveState, claims DetailClaims) {
	target, ok := c.findVisibleMessage(messageID)
	if !ok {
		c.mu.Lock()
		c.notice = "未找到对应群聊消息：" + messageID
		c.mu.Unlock()
		return
	}
	stepID := firstDetailRef(target.Refs)
	if stepID == "" {
		stepID = live.StepID
	}
	runID := target.RunID
	if runID == "" {
		runID = live.RunID
	}
	memberID := target.Author
	if m3NonMemberAuthor(memberID) {
		c.mu.Lock()
		c.notice = "该消息非成员发言，无成员详情"
		c.mu.Unlock()
		return
	}
	c.OpenMemberDetail(memberID, stepID, runID, live, claims)
}

// m3NonMemberAuthor 判断作者/成员标识是否不是可打开成员详情的成员：空、system、user 都不是群成员。
// OpenMessageDetail/OpenMember/OpenBubble 统一据此拒绝，避免为 system/user 打开 ghost 详情。
func m3NonMemberAuthor(author string) bool {
	return author == "" || author == "system" || author == "user"
}

// OpenMember 供头像点击直接调用：先校验成员标识（system/user/空不是成员，只记录提示不打开详情），
// 再优先解析当前活动会话的最新 run（以及该 run 的可见消息）；若当前 run 没有该成员的消息，
// 则从全部可见 feed 消息中取该成员最近的一条（例如续聊 run2 后点击 run1 的 coder 头像）作为
// 详情路由 run/step；仍找不到时回退当前 run + 空 step。最后按 Engine 可选的只读快照解析实时状态与
// claims 后打开成员详情。
func (c *M3Controller) OpenMember(memberID string) {
	if m3NonMemberAuthor(memberID) {
		c.recordNotice(errors.New("该消息非成员发言，无成员详情"))
		return
	}
	p := c.eng.Projection()
	m1v := c.m1.View()
	msgs := c.visibleMessages(p, m1v.ActiveSessionID)
	c.mu.Lock()
	runID := ""
	if sess, ok := findSessionProjection(p, m1v.ActiveSessionID); ok && sess.Run != nil {
		runID = sess.Run.RunID
	}
	if runID == "" {
		runID = c.chatRunID
	}
	c.mu.Unlock()
	stepID := ""
	found := false
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Author != memberID || m.RunID == "" {
			continue
		}
		if runID != "" && m.RunID != runID {
			continue
		}
		runID = m.RunID
		stepID = firstDetailRef(m.Refs)
		found = true
		break
	}
	if !found {
		// 当前 run 没有该成员发言（例如延续 run2 只有 analyst）：在全部可见消息里从后往前找该成员
		// 最近一条带 run 的消息，用它的 run/refs 打开历史 run 的真实 step 详情。
		for i := len(msgs) - 1; i >= 0; i-- {
			m := msgs[i]
			if m.Author != memberID || m.RunID == "" {
				continue
			}
			runID = m.RunID
			stepID = firstDetailRef(m.Refs)
			break
		}
	}
	live, claims := c.resolveMemberLive(memberID, runID, stepID)
	if stepID == "" {
		stepID = live.StepID
	}
	if runID == "" {
		runID = live.RunID
	}
	c.OpenMemberDetail(memberID, stepID, runID, live, claims)
}

// OpenBubble 供群聊气泡点击直接调用：成员气泡打开其成员详情，refs 取消息自带引用；
// 引擎生成的输出气泡同样按可见消息解析，并绑定其所属 run。
func (c *M3Controller) OpenBubble(messageID string) {
	target, ok := c.findVisibleMessage(messageID)
	if !ok {
		return
	}
	if m3NonMemberAuthor(target.Author) {
		c.recordNotice(errors.New("该消息非成员发言，无成员详情"))
		return
	}
	stepID := firstDetailRef(target.Refs)
	live, claims := c.resolveMemberLive(target.Author, target.RunID, stepID)
	if stepID == "" {
		stepID = live.StepID
	}
	runID := target.RunID
	if runID == "" {
		runID = live.RunID
	}
	c.OpenMemberDetail(target.Author, stepID, runID, live, claims)
}

func (c *M3Controller) resolveMemberLive(memberID, runID, stepID string) (DetailLiveState, DetailClaims) {
	// 优先使用按真实 step/filter/page 查询的详情提供者；它返回的 items 是当前页，后续打开详情时
	// View 会按路由与当前过滤/页码重新查询。
	if provider, ok := c.eng.(M3StepDetailProvider); ok {
		live, claims, items, _, _ := provider.M3StepDetail(runID, memberID, stepID, "all", 1, m3DetailPageSize)
		if live.RunID != "" {
			live.RunID, live.MemberID = runID, memberID
			if stepID != "" {
				live.StepID = stepID
			}
			live, claims = c.normalizeDetailProjection(live, claims)
			c.mu.Lock()
			c.detailItems = append([]DetailItemView(nil), items...)
			c.mu.Unlock()
			return live, claims
		}
		c.mu.Lock()
		c.detailItems = nil
		c.mu.Unlock()
	} else if provider, ok := c.eng.(m3LiveDetailProvider); ok {
		live, claims, items := provider.M3SessionDetail(runID, memberID)
		if live.RunID != "" {
			if stepID != "" {
				live.StepID = stepID
			}
			live, claims = c.normalizeDetailProjection(live, claims)
			c.mu.Lock()
			c.detailItems = append([]DetailItemView(nil), items...)
			c.mu.Unlock()
			return live, claims
		}
	}
	live := DetailLiveState{RunID: runID, MemberID: memberID, StepID: stepID, StepMemberID: memberID, Status: "idle"}
	// 引擎没有给出可信详情（run 不存在、member 不属于该 run 或引擎未实现只读快照）时不乐观放行任何动作，
	// 由归一化进一步补齐能力原因。
	claims := DetailClaims{
		PromptReason: "未找到该 run/成员可用的详情投影（run 不存在、成员不属于该 run 或引擎未提供只读快照），不能复制 prompt",
		CancelReason: "未找到该 run/成员可用的详情投影（run 不存在、成员不属于该 run 或引擎未提供只读快照），不能取消",
		RetryReason:  "未找到该 run/成员可用的详情投影（run 不存在、成员不属于该 run 或引擎未提供只读快照），不能重试",
		ReworkReason: "未找到该 run/成员可用的详情投影（run 不存在、成员不属于该 run 或引擎未提供只读快照），不能打回",
	}
	return c.normalizeDetailProjection(live, claims)
}

// normalizeDetailProjection 把 live/claims 与控制器实际可用的可选能力对齐：
// 引擎未实现 M3StepActionEngine 时 retry/rework 一律不可用并补齐能力原因（无论原 claims 真假）；
// 引擎既未实现 M3PromptSource 也未实现 M3StepPromptSource 时 copy 一律不可用并补齐原因。
// 仅实现 M3StepPromptSource（没有 run 级 prompt 回退）时，空 step 或 runID:memberID 合成成员范围路由
// 不能按 step 读取 sealed prompt，因此 copy 也一律不可用；即便 live 误置 PromptStored 也不得乐观放行。
// 所有公开入口（OpenMemberDetail/OpenMessageDetail/OpenMember/OpenBubble 与 View 刷新）都经过这里，
// 无能力引擎绝不会在任何公开路径显示 enabled 的 copy/retry/rework；AvailableDetailActions 仍是纯投影函数。
func (c *M3Controller) normalizeDetailProjection(live DetailLiveState, claims DetailClaims) (DetailLiveState, DetailClaims) {
	if _, ok := c.eng.(M3StepActionEngine); !ok {
		claims.AllowRetry = false
		if claims.RetryReason == "" {
			claims.RetryReason = "当前引擎未提供可用的 step 重试能力"
		}
		claims.AllowRework = false
		if claims.ReworkReason == "" {
			claims.ReworkReason = "当前引擎未提供可用的 step 打回能力"
		}
	}
	_, hasRunPrompt := c.eng.(M3PromptSource)
	_, hasStepPrompt := c.eng.(M3StepPromptSource)
	if !hasRunPrompt && !hasStepPrompt {
		claims.AllowViewPrompt = false
		if claims.PromptReason == "" {
			claims.PromptReason = "当前引擎未提供可用的 prompt 原文读取能力"
		}
		live.PromptStored = false
		live.HasPromptRef = false
	} else if hasStepPrompt && !hasRunPrompt && !m3RealStepRoute(live.RunID, live.MemberID, live.StepID) {
		claims.AllowViewPrompt = false
		if claims.PromptReason == "" {
			claims.PromptReason = "当前详情路由不是真实 step，无法按 step 读取 sealed prompt 原文"
		}
		live.PromptStored = false
		live.HasPromptRef = false
	}
	return live, claims
}

// m3RealStepRoute 判断详情路由是否指向真实 step：空 stepID 或 runID:memberID 合成成员范围标记都不是真实 step。
// 合成标记由 P1a 的成员范围详情使用，绝不能当成真实 step 去读 step prompt 或事件。
func m3RealStepRoute(runID, memberID, stepID string) bool {
	if stepID == "" {
		return false
	}
	if runID != "" && memberID != "" && stepID == runID+":"+memberID {
		return false
	}
	return true
}

// detailNoFactsClaims 是详情路由没有任何可信运行事实时使用的保守 claims：所有动作禁用并说明原因。
func detailNoFactsClaims() DetailClaims {
	return DetailClaims{
		PromptReason: "当前详情路由没有可用的运行事实（run 不存在或成员不属于该 run），不能复制 prompt",
		CancelReason: "当前详情路由没有可用的运行事实（run 不存在或成员不属于该 run），不能取消",
		RetryReason:  "当前详情路由没有可用的运行事实（run 不存在或成员不属于该 run），不能重试",
		ReworkReason: "当前详情路由没有可用的运行事实（run 不存在或成员不属于该 run），不能打回",
	}
}

// CloseDetail 关闭详情面板回到原群聊会话；不清空输入草稿。
func (c *M3Controller) CloseDetail() {
	c.HandleNavAction(NavAction{Kind: "back-to-chat", RunID: c.chatRunIDSnapshot()})
}

func (c *M3Controller) chatRunIDSnapshot() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.chatRunID
}

// HandleNavAction 处理详情导航动作（如返回群聊 back-to-chat）。
func (c *M3Controller) HandleNavAction(a NavAction) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if a.Kind == "back-to-chat" {
		c.detailOpen = false
		c.nav = c.nav.HandleAction(a)
		if c.nav.ChatRunID != "" {
			c.chatRunID = c.nav.ChatRunID
		}
		c.nav.Mode = detailModeForWidth(c.width)
		c.nav.Page.Mode = c.nav.Mode
		return
	}
	if a.Kind == "open-detail" {
		c.detailOpen = true
		c.detailLive.RunID = a.RunID
		c.detailLive.MemberID = a.MemberID
		c.detailLive.StepID = a.StepID
		c.nav = OpenDetailNav(c.width, a.RunID, a.MemberID, a.StepID, c.detailLive, c.detailClaims)
		c.rebuildDetailLocked()
	}
}

// SetDetailFilter 切换详情过滤类型（all/tool/text/error），切回第 1 页。
// 引擎实现 M3StepDetailProvider 时只更新查询状态，下一次 View 才按新过滤条件重新查询后端；
// legacy 引擎仍立即本地过滤已缓存的条目。
func (c *M3Controller) SetDetailFilter(filter string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if filter == "" {
		filter = "all"
	}
	c.detailFilterField = filter
	c.detailPageField = 1
	if _, ok := c.eng.(M3StepDetailProvider); !ok {
		c.rebuildDetailLocked()
	}
}

// SetDetailPage 设置详情当前页码（从 1 开始）。
// 引擎实现 M3StepDetailProvider 时只更新查询状态，下一次 View 才按新页码重新查询后端。
func (c *M3Controller) SetDetailPage(page int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if page < 1 {
		page = 1
	}
	c.detailPageField = page
	if _, ok := c.eng.(M3StepDetailProvider); !ok {
		c.rebuildDetailLocked()
	}
}

// SetDetailItems 设置当前成员/step 的原始事件条目（来自 events.jsonl 只读投影），
// 不改变当前成员路由、过滤条件或选中页码。
func (c *M3Controller) SetDetailItems(items []DetailItemView) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.detailItems = append([]DetailItemView(nil), items...)
	if c.detailOpen {
		c.rebuildDetailLocked()
	}
}

// SetDraftInput 更新本地输入草稿（不发 Engine 命令）。
func (c *M3Controller) SetDraftInput(text string) { c.m1.SetDraftInput(text) }

// SelectSession 在已投影的会话间做纯本地导航，不调用 Engine.Submit：
// 未知或已失效的会话只记录提示并保持当前活动会话与展示状态；切换到有效目标且活动会话确实变化时，
// 清空旧会话的群聊/详情/运行路由等展示状态以及旧会话遗留的 M1 本地错误提示（不碰 Engine Projection.Notice），
// 但保留 M1Controller 按会话隔离的草稿输入与选择器草稿。
// 目标已是当前活动会话时返回 nil 且不重置任何状态，避免无谓丢失当前详情或提示。
func (c *M3Controller) SelectSession(sessionID string) error {
	if _, ok := findSessionProjection(c.eng.Projection(), sessionID); !ok {
		return c.recordNotice(fmt.Errorf("未找到会话 %q", sessionID))
	}
	before := c.m1.View().ActiveSessionID
	c.m1.SelectSession(sessionID)
	after := c.m1.View().ActiveSessionID
	// 校验通过后目标可能在两次投影读取之间被引擎移除：M1 仍停留在原活动会话，按失效 ID 拒绝且不重置。
	if after != sessionID {
		return c.recordNotice(fmt.Errorf("未找到会话 %q", sessionID))
	}
	if after == before {
		return nil
	}
	// 旧会话的 M1 本地错误（如驱动不可用、冻结规则修改被拒）不属于新会话，先清 M1 本地提示再重置 M3 展示；
	// 只清本地提示，不触碰 Engine Projection.Notice。锁序：先释放 m1.mu，再取 c.mu（与既有路径一致）。
	c.m1.clearLocalNotice()
	c.mu.Lock()
	c.resetSessionViewLocked()
	c.notice = ""
	c.mu.Unlock()
	return nil
}

// SetDefaultRole 修改未冻结会话的默认角色并提交 M1Engine.Submit；冻结后拒绝。
func (c *M3Controller) SetDefaultRole(role string) error { return c.m1.SetDraftRole(role) }

// SetDefaultWorkMerge 修改未冻结会话的合并模式（manual|auto）并提交 M1Engine.Submit；冻结后拒绝。
func (c *M3Controller) SetDefaultWorkMerge(mode string) error { return c.m1.SetDraftWorkMerge(mode) }

// SetDefaultMainMerge 修改未冻结会话的主分支合回模式（manual|auto）并提交 M1Engine.Submit；冻结后拒绝。
func (c *M3Controller) SetDefaultMainMerge(mode string) error { return c.m1.SetDraftMainMerge(mode) }

// SetDefaultModel 修改未冻结会话的默认模型并提交 M1Engine.Submit；冻结后拒绝。
func (c *M3Controller) SetDefaultModel(model string) error { return c.m1.SetDraftModel(model) }

// SetDefaultDriver 修改未冻结会话的驱动实例并提交 M1Engine.Submit；冻结后拒绝。
func (c *M3Controller) SetDefaultDriver(driverID string) error { return c.m1.SetDraftDriver(driverID) }

// SelectDefaultDriver 是 M3“默认 agent（实例）”下拉的入口：只走未冻结草稿命令 set-driver，
// 并在切到无法承载当前 draft Model 的实例时先把模型清为跟随默认（set-model ""）。
// 清除失败则不切换实例；实例切换失败则尽力恢复原模型，失败时返回合并错误并在 Notice 展示。
// 冻结会话、无活动草稿/会话由本方法先返回错误（无活动会话不再沿用 M1 drafts[""] 的本地写入边界），
// 持久化失败由 M1/Engine 拒绝；均不发后续命令、不改本地草稿。
func (c *M3Controller) SelectDefaultDriver(driverID string) error {
	m1v := c.m1.View()
	if m1v.ActiveSession == nil || m1v.ActiveSessionID == "" {
		return c.recordNotice(ErrNoSession)
	}
	oldModel := m1v.Draft.Model
	instances := c.eng.Projection().Discovery.Instances
	if oldModel != "" && strings.TrimSpace(driverID) != "" && !roleModelSelectableOnInstance(instances, driverID, oldModel) {
		if err := c.m1.SetDraftModel(""); err != nil {
			return err
		}
		if err := c.m1.SetDraftDriver(driverID); err != nil {
			if rerr := c.m1.SetDraftModel(oldModel); rerr != nil {
				return c.m1.recordError(errors.Join(err, fmt.Errorf("恢复原会话模型 %q 失败: %w", oldModel, rerr)))
			}
			// 回滚命令成功会清掉 M1 本地提示；这里保留原始失败，避免用户误以为切换成功。
			return c.m1.recordError(err)
		}
		return nil
	}
	return c.m1.SetDraftDriver(driverID)
}

// ToggleFold 切换某条消息的本地折叠状态（按消息 ID 记忆）。
func (c *M3Controller) ToggleFold(messageID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inbox.ToggleFold(messageID)
}

// SubmitInput 在会话空闲时向 Engine 提交本轮输入。运行中（running/cancelling）不本地接收：
// 运行中追加/排队投递尚未接线到 Engine，本地排队永不送达，因此直接返回明确错误并保留草稿与现有
// 队列/路由状态，不调用 Engine.Submit、不追加 Queued、不清空草稿、不修改 chatRunID/inbox.RunID。
// 引擎以权威 feed 为群聊唯一真相时，提交成功后不在本地追加用户气泡，等待 feed 轮询体现；
// 权威 feed 读取失败时同样不伪造本地用户气泡，只显示真实错误提示。
func (c *M3Controller) SubmitInput(text string) error {
	p := c.eng.Projection()
	m1v := c.m1.View()
	if strings.TrimSpace(text) == "" {
		text = m1v.Draft.Input
	}
	if strings.TrimSpace(text) == "" {
		return c.recordNotice(errors.New("输入内容为空，未提交"))
	}
	running := false
	runID := c.chatRunIDSnapshot()
	if sess, ok := findSessionProjection(p, m1v.ActiveSessionID); ok && sess.Run != nil {
		runID = sess.Run.RunID
		running = sess.Run.Status == "running" || sess.Run.Status == "cancelling"
	}
	c.mu.Lock()
	if running {
		c.mu.Unlock()
		return c.recordNotice(errors.New("任务仍在运行，运行中追加/排队投递尚未接线，未提交；草稿已保留，请等本轮结束后发送"))
	}
	c.mu.Unlock()

	if err := c.m1.SubmitInput(text); err != nil {
		return c.recordNotice(err)
	}
	// 运行已由引擎接受：从最新投影读取本次实际产生的 runID（第二次及以后 run 不能沿用旧 runID，
	// 否则 OpenMember/OpenBubble 会拿旧 run 去查严格版详情而得到空结果）。
	latestRunID := runID
	m1vAfter := c.m1.View()
	if sess, ok := findSessionProjection(c.eng.Projection(), m1vAfter.ActiveSessionID); ok && sess.Run != nil && sess.Run.RunID != "" {
		latestRunID = sess.Run.RunID
	}
	_, feedAuthoritative, feedErr := c.sessionFeed(m1vAfter.ActiveSessionID)
	c.mu.Lock()
	if feedErr != nil {
		c.feedNotice = feedErr.Error()
	} else {
		c.feedNotice = ""
		if !feedAuthoritative {
			c.messages = append(c.messages, Message{
				ID: fmt.Sprintf("local-user-%d", time.Now().UTC().UnixNano()), RunID: latestRunID,
				Author: "user", Kind: "user-input", Body: text, At: time.Now().UTC(),
			})
		}
	}
	if latestRunID != "" {
		c.chatRunID = latestRunID
		c.inbox.RunID = latestRunID
	}
	c.notice = ""
	c.mu.Unlock()
	return nil
}

// Cancel 请求取消当前活动会话正在运行的 run：与运行页取消按钮走同一 RunAction 校验，
// 非 running、无活动会话或无按钮时一律拒绝，不绕过按钮状态直接发命令。
func (c *M3Controller) Cancel() error {
	return c.RunAction(DetailActionCancel)
}

// SetClipboard 注入剪贴板写入器：桌面装配用 mygo 系统剪贴板，测试注入内存写入器。
// 未注入时复制动作返回明确错误，不会假装复制成功。传入 nil 撤销当前注入；之后若再经过
// defaultM3Actions 桌面装配，ensureClipboard 会重新安装系统剪贴板写入器。
func (c *M3Controller) SetClipboard(write func(string) error) {
	c.mu.Lock()
	c.clipboard = write
	c.mu.Unlock()
}

// ensureClipboard 仅在当前未注入写入器时安装桌面默认实现，测试预先 SetClipboard 的写入器优先。
func (c *M3Controller) ensureClipboard(write func(string) error) {
	if write == nil {
		return
	}
	c.mu.Lock()
	if c.clipboard == nil {
		c.clipboard = write
	}
	c.mu.Unlock()
}

// CopyEngineLaunchCommand 把当前本地只读后端引导展示的 engine 后端启动命令写入已注入剪贴板。
// 重新读取最新 View：非 local 或不提供命令时明确拒绝且不触碰剪贴板；nil 写入器/写入失败保留原因；
// 成功只设置本地 Notice，不改 m1 草稿/会话/投影，不 SendCommand，不改任何后端/run 状态或 prompt 复制记录。
func (c *M3Controller) CopyEngineLaunchCommand() error {
	v := c.View()
	if v.BackendKind != "local" {
		return c.recordNotice(errors.New("当前不是本地只读后端（LocalEngine），没有可复制的 engine 启动命令，未复制"))
	}
	cmd := m3EngineLaunchCommand(v)
	if cmd == "" {
		return c.recordNotice(errors.New("当前没有可复制的 engine 启动命令，未复制"))
	}
	c.mu.Lock()
	write := c.clipboard
	c.mu.Unlock()
	if write == nil {
		return c.recordNotice(errors.New("未配置剪贴板写入器，未复制 engine 启动命令"))
	}
	if err := write(cmd); err != nil {
		return c.recordNotice(fmt.Errorf("写入剪贴板失败，未复制 engine 启动命令: %w", err))
	}
	c.mu.Lock()
	c.notice = fmt.Sprintf("已复制 engine 启动命令（%d 字节）：请退出本窗口后在终端运行。", len(cmd))
	c.mu.Unlock()
	return nil
}

// CopiedPrompt 返回最近一次写入器真实成功接收的 prompt 原文；仅当该 run 是最近一次成功复制的 run 时 ok 为真。
// 注意：这里记录的是交给注入写入器的原文。prompt 归档与驱动输入保持原字节；真实系统剪贴板遵循平台文本约定
// （例如 Windows CF_UNICODETEXT 可能把行尾规范为 CRLF），因此本方法不等同于从 OS 剪贴板读回的字节。
func (c *M3Controller) CopiedPrompt(runID string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastCopiedRunID == "" || c.lastCopiedRunID != runID {
		return "", false
	}
	return c.lastCopiedPrompt, true
}

// DetailAction 是详情面板动作按钮的统一入口：始终按最新 View().DetailView.Actions 重新校验，
// 未知或已禁用按钮只记录提示并返回错误，不发送任何命令；通过校验后按动作分派到真实能力：
//   - copy-prompt：真实 step 路由优先经 M3StepPromptSource 读取 sealed prompt 原文；没有该来源或
//     读取失败时回退 M3PromptSource；仍不可用则拒绝。成功时原样写入注入的剪贴板；
//   - cancel：只针对详情路由 run 所属会话提交真实 cancel 命令，不碰其它 run；
//   - retry/rework：仅在按钮 enabled 时经 M3StepActionEngine 转发真实 DetailCommand。
func (c *M3Controller) DetailAction(actionID string) error {
	v := c.View()
	if !v.DetailOpen {
		return c.recordNotice(errors.New("详情面板未打开，未执行任何动作"))
	}
	btn, ok := detailActionButton(v.DetailView.Actions, actionID)
	if !ok {
		return c.recordNotice(fmt.Errorf("未知的详情动作按钮 %q", actionID))
	}
	cmd, err := BuildDetailCommand(btn, v.DetailView.RunID, v.DetailView.MemberID, v.DetailView.StepID)
	if err != nil {
		return c.recordNotice(err)
	}
	switch btn.ID {
	case DetailActionCopyPrompt:
		return c.copyDetailPrompt(cmd)
	case DetailActionCancel:
		return c.cancelDetailRun(cmd)
	case DetailActionRetry, DetailActionRework:
		return c.submitDetailStepAction(cmd)
	default:
		return c.recordNotice(fmt.Errorf("未知的详情动作按钮 %q", btn.ID))
	}
}

// RunAction 是运行页动作按钮的统一入口：按最新 View().Buttons 校验；取消提交活动会话的真实 cancel 命令。
// 运行级 retry/rework 没有引擎能力契约而始终禁用，被调用时一律拒绝，不伪造成功。
func (c *M3Controller) RunAction(actionID string) error {
	v := c.View()
	btn, ok := detailActionButton(v.Buttons, actionID)
	if !ok {
		switch actionID {
		case DetailActionCancel:
			return c.recordNotice(errors.New("当前没有正在运行的任务，未发送取消"))
		case DetailActionFinish:
			return c.recordNotice(errors.New("当前没有可结束的运行或引擎不提供完成能力，未发送完成命令"))
		}
		return c.recordNotice(fmt.Errorf("未知的运行页动作 %q", actionID))
	}
	if btn.Disabled || btn.Hidden {
		return c.recordNotice(fmt.Errorf("按钮 %s 当前不可用：%s", btn.ID, btn.Reason))
	}
	switch btn.ID {
	case DetailActionCancel:
		return c.cancelActiveRun(v)
	case DetailActionFinish:
		return c.finishActiveRun(v)
	case DetailActionRetry, DetailActionRework:
		return c.recordNotice(fmt.Errorf("当前引擎未提供可用的运行级%s能力，未发送命令", btn.Label))
	default:
		return c.recordNotice(fmt.Errorf("未知的运行页动作 %q", btn.ID))
	}
}

func detailActionButton(btns []ActionButton, id string) (ActionButton, bool) {
	for _, b := range btns {
		if b.ID == id || b.ActionID == id || b.Kind == id {
			return b, true
		}
	}
	return ActionButton{}, false
}

func (c *M3Controller) copyDetailPrompt(cmd DetailCommand) error {
	stepSrc, hasStep := c.eng.(M3StepPromptSource)
	runSrc, hasRun := c.eng.(M3PromptSource)
	if !hasStep && !hasRun {
		return c.recordNotice(errors.New("当前引擎未提供可用的 prompt 原文读取能力，未复制"))
	}
	var prompt string
	readOK := false
	var lastErr error
	if hasStep && m3RealStepRoute(cmd.RunID, cmd.MemberID, cmd.StepID) {
		if p, ok := stepSrc.M3StepPrompt(cmd.RunID, cmd.StepID); ok {
			prompt, readOK = p, true
		} else {
			lastErr = fmt.Errorf("读取 run %s step %s 的 sealed prompt 原文失败", cmd.RunID, cmd.StepID)
		}
	}
	if !readOK && hasRun {
		if p, ok := runSrc.M3RunPrompt(cmd.RunID); ok {
			prompt, readOK = p, true
		} else {
			lastErr = fmt.Errorf("读取 run %s 的 prompt 原文失败", cmd.RunID)
		}
	}
	if !readOK {
		if lastErr != nil {
			return c.recordNotice(fmt.Errorf("%w，未复制", lastErr))
		}
		// 只有 step 源且当前路由不是真实 step，没有可回退的 run 级 prompt 来源。
		return c.recordNotice(fmt.Errorf("当前详情路由无法读取 run %s step %s 的 sealed prompt 原文，未复制", cmd.RunID, cmd.StepID))
	}
	c.mu.Lock()
	write := c.clipboard
	c.mu.Unlock()
	if write == nil {
		return c.recordNotice(errors.New("未配置剪贴板写入器，未复制 prompt"))
	}
	if err := write(prompt); err != nil {
		return c.recordNotice(fmt.Errorf("写入剪贴板失败，未复制 prompt: %w", err))
	}
	c.mu.Lock()
	// 记录的是交给写入器的原文；系统剪贴板读回值遵循平台文本约定（Windows CF_UNICODETEXT 会规范行尾），
	// 因此不声称默认 OS 剪贴板逐字节等同归档。
	c.lastCopiedRunID = cmd.RunID
	c.lastCopiedPrompt = prompt
	c.notice = fmt.Sprintf("已复制 run %s 的 prompt 原文（%d 字节）", cmd.RunID, len(prompt))
	c.mu.Unlock()
	return nil
}

func (c *M3Controller) cancelDetailRun(cmd DetailCommand) error {
	sid, run, ok := sessionForRun(c.eng.Projection(), cmd.RunID)
	if !ok {
		return c.recordNotice(fmt.Errorf("详情路由的 run %s 不属于当前会话投影，未发送取消", cmd.RunID))
	}
	if run.Status != "running" {
		return c.recordNotice(fmt.Errorf("run %s 当前状态为 %s（非运行中），未发送取消", cmd.RunID, run.Status))
	}
	if err := c.m1.SendCommand(Command{Kind: "cancel", SessionID: sid, Fields: map[string]string{"runId": cmd.RunID}}); err != nil {
		return c.recordNotice(err)
	}
	c.recordNotice(nil)
	return nil
}

func (c *M3Controller) cancelActiveRun(v M3View) error {
	sid := v.ActiveSessionID
	if sid == "" {
		return c.recordNotice(errors.New("当前没有可取消的运行"))
	}
	sess, ok := findSessionProjection(c.eng.Projection(), sid)
	if !ok || sess.Run == nil || sess.Run.RunID == "" {
		return c.recordNotice(errors.New("活动会话的运行已变化，未发送取消"))
	}
	runID := sess.Run.RunID
	if sess.Run.Status != "running" {
		return c.recordNotice(fmt.Errorf("run %s 当前状态为 %s（非运行中），未发送取消", runID, sess.Run.Status))
	}
	if err := c.m1.SendCommand(Command{Kind: "cancel", SessionID: sid, Fields: map[string]string{"runId": runID}}); err != nil {
		return c.recordNotice(err)
	}
	c.recordNotice(nil)
	return nil
}

// finishActiveRun 显式请求结束当前 run：重读最新投影与当前活动会话，校验旧 View 的 run 未变化、
// 当前会话仍是 v.ActiveSessionID、当前 run 仍存在且 CanFinish；任一变化只记 Notice、零命令。
// 通过后经 M1 发精确 finish-run{SessionID, Fields:runId}；不本地改 Status/Finished，等 Engine 刷新。
func (c *M3Controller) finishActiveRun(v M3View) error {
	sid := v.ActiveSessionID
	if sid == "" {
		return c.recordNotice(errors.New("当前没有可结束的运行，未发送完成命令"))
	}
	if freshActive := c.m1.View().ActiveSessionID; freshActive != sid {
		return c.recordNotice(fmt.Errorf("活动会话已变化（旧 %s，当前 %s），未发送完成命令", sid, freshActive))
	}
	sess, ok := findSessionProjection(c.eng.Projection(), sid)
	if !ok || sess.Run == nil || sess.Run.RunID == "" {
		return c.recordNotice(errors.New("活动会话的运行已变化或不存在，未发送完成命令"))
	}
	runID := sess.Run.RunID
	observed := ""
	for _, s := range v.Sessions {
		if s.ID == sid && s.Run.Present && s.Run.RunID != "" {
			observed = s.Run.RunID
			break
		}
	}
	if observed == "" {
		observed = v.ChatRunID
	}
	if observed == "" {
		return c.recordNotice(errors.New("旧视图没有可结束的运行，未发送完成命令"))
	}
	if observed != runID {
		return c.recordNotice(fmt.Errorf("当前 run 已变化（旧 %s，当前 %s），未发送完成命令", observed, runID))
	}
	if !sess.Run.CanFinish {
		reason := strings.TrimSpace(sess.Run.FinishReason)
		if reason == "" {
			reason = "当前运行不可结束"
		}
		return c.recordNotice(fmt.Errorf("run %s 当前不可结束：%s，未发送完成命令", runID, reason))
	}
	if err := c.m1.SendCommand(Command{Kind: "finish-run", SessionID: sid, Fields: map[string]string{"runId": runID}}); err != nil {
		return c.recordNotice(err)
	}
	c.recordNotice(nil)
	return nil
}

func (c *M3Controller) submitDetailStepAction(cmd DetailCommand) error {
	engine, ok := c.eng.(M3StepActionEngine)
	if !ok {
		return c.recordNotice(fmt.Errorf("当前引擎未提供可用的 step 动作 %s 能力，未发送命令", cmd.ActionID))
	}
	if err := engine.SubmitDetailAction(cmd); err != nil {
		return c.recordNotice(fmt.Errorf("详情动作 %s 提交失败: %w", cmd.ActionID, err))
	}
	c.recordNotice(nil)
	return nil
}

func sessionForRun(p Projection, runID string) (string, *RunProjection, bool) {
	if runID == "" {
		return "", nil, false
	}
	for _, s := range p.Sessions {
		if s.Run != nil && s.Run.RunID == runID {
			return s.ID, s.Run, true
		}
	}
	return "", nil, false
}

// resetSessionViewLocked 在切换工作区/新建会话成功后清空 M3 的会话级展示状态：
// 关闭旧详情、清空旧群聊与 chatRunID/inbox，避免把旧 run 的按钮、详情或取消入口带到新会话。
// 卡片不在此缓存：M3View.Cards 每次都由 View 按当前活动会话重新读取 provider，切换后旧会话卡片自然不再出现；
// 旧会话的卡片草稿、待确认动作（含已输入原因/复核勾选）与进行中的异步提交状态一并清空，并递增
// sessionEpoch：切换前启动的异步确认完成后不会再清掉/改写新会话的确认或写回 Notice。
func (c *M3Controller) resetSessionViewLocked() {
	c.detailOpen = false
	c.detailLive = DetailLiveState{}
	c.detailClaims = DetailClaims{}
	c.detailItems = nil
	c.detailFilterField = "all"
	c.detailPageField = 1
	c.feedNotice = ""
	c.chatRunID = ""
	c.inbox = NewChatInbox("")
	c.messages = nil
	c.cardDrafts = nil
	c.pendingConfirm = nil
	c.roleEdit = nil
	c.roleDelete = nil
	c.sessionEpoch++
	c.cardSubmitting = nil
	mode := detailModeForWidth(c.width)
	c.nav = NavState{Width: c.width, Mode: mode, ChatRunID: ""}
	c.nav.Page.Mode = mode
}

// OpenWorkspace 打开工作区并提交 M1Engine 命令；真正切换成功后清空旧会话的群聊/详情/runID 显示。
func (c *M3Controller) OpenWorkspace(path string) error {
	before := c.m1.View().ActiveSessionID
	if err := c.m1.OpenWorkspace(path); err != nil {
		return c.recordNotice(err)
	}
	m1vAfter := c.m1.View()
	after := m1vAfter.ActiveSessionID
	c.mu.Lock()
	// 活动会话变化，或校验已通过（无本地错误提示）但引擎替身未改活动 ID 时，都清空旧会话展示；
	// 无效目录/非 Git 路径由 M1 OpenWorkspace 记为本地提示（Notice 非空）且活动会话未变，于是不清空已有群聊。
	if after != "" && (after != before || m1vAfter.Notice == "") {
		c.resetSessionViewLocked()
	}
	c.notice = ""
	c.mu.Unlock()
	return nil
}

// NewSession 新建独立工作会话；成功后清空旧会话的群聊/详情/runID，旧 run 不再显示也不再是取消目标。
func (c *M3Controller) NewSession() error {
	if err := c.m1.NewSession(); err != nil {
		return c.recordNotice(err)
	}
	c.mu.Lock()
	c.resetSessionViewLocked()
	c.notice = ""
	c.mu.Unlock()
	return nil
}

// NewSessionInWorkspace 在指定工作区目录下新建独立工作会话（未启动草稿），成功后清空旧会话的
// 群聊/详情/runID 显示。工作区目录来自左侧工作区分组；合法性与原子性仍由 M1Engine/后端校验。
func (c *M3Controller) NewSessionInWorkspace(workspace string) error {
	if err := c.m1.NewSessionInWorkspace(workspace); err != nil {
		return c.recordNotice(err)
	}
	c.mu.Lock()
	c.resetSessionViewLocked()
	c.notice = ""
	c.mu.Unlock()
	return nil
}

func (c *M3Controller) recordNotice(err error) error {
	c.mu.Lock()
	if err != nil {
		c.notice = err.Error()
	} else {
		c.notice = ""
	}
	c.mu.Unlock()
	return err
}

func detailModeForWidth(w int) string {
	if w < NarrowWidthThreshold {
		return DetailPresentationPage
	}
	return DetailPresentationDrawer
}

func (c *M3Controller) rebuildDetailLocked() {
	// 实现 M3StepDetailProvider 的引擎按真实 step/filter/page 在 View 中重新查询，本地不缓存
	// 完整事件集、也不做二次过滤/切片；这里只同步路由、模式与当前过滤/页码状态。
	if _, ok := c.eng.(M3StepDetailProvider); ok {
		c.rebuildProviderDetailRouteLocked()
		return
	}
	mode := detailModeForWidth(c.width)
	runID := c.nav.Route.RunID
	if runID == "" {
		runID = c.chatRunID
	}
	memberID := c.nav.Route.MemberID
	if memberID == "" {
		memberID = c.detailLive.MemberID
	}
	stepID := c.nav.Route.StepID
	if stepID == "" {
		stepID = c.detailLive.StepID
	}
	live := c.detailLive
	live.RunID, live.MemberID, live.StepID = runID, memberID, stepID
	c.detailLive = live
	nav := OpenDetailNav(c.width, runID, memberID, stepID, live, c.detailClaims)

	items := filterDetailItems(c.detailItems, c.detailFilterField)
	total := len(items)
	pageSize := nav.Page.PageSize
	if pageSize <= 0 {
		pageSize = 50
	}
	page := c.detailPageField
	if page < 1 {
		page = 1
	}
	start := (page - 1) * pageSize
	if start > total {
		start = total
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	nav.Page.Filter = c.detailFilterField
	if nav.Page.Filter == "" {
		nav.Page.Filter = "all"
	}
	nav.Page.Total = total
	nav.Page.HasMore = end < total
	nav.Page.Items = append([]DetailItemView(nil), items[start:end]...)
	nav.Page.Page = page
	nav.Mode = mode
	nav.Page.Mode = mode
	nav.ChatRunID = c.chatRunID
	nav.Width = c.width
	c.nav = nav
}

// rebuildProviderDetailRouteLocked 为 M3StepDetailProvider 引擎重建详情导航骨架：路由/模式/实时
// live 由当前状态生成，过滤与页码保留查询状态；items/total/hasMore 留给下一次 View 的 provider 结果填写。
func (c *M3Controller) rebuildProviderDetailRouteLocked() {
	mode := detailModeForWidth(c.width)
	runID := c.nav.Route.RunID
	if runID == "" {
		runID = c.chatRunID
	}
	memberID := c.nav.Route.MemberID
	if memberID == "" {
		memberID = c.detailLive.MemberID
	}
	stepID := c.nav.Route.StepID
	if stepID == "" {
		stepID = c.detailLive.StepID
	}
	live := c.detailLive
	if live.RunID != "" {
		live.RunID, live.MemberID, live.StepID = runID, memberID, stepID
	}
	c.detailLive = live
	nav := OpenDetailNav(c.width, runID, memberID, stepID, live, c.detailClaims)
	nav.Page.Filter = c.detailFilterField
	if nav.Page.Filter == "" {
		nav.Page.Filter = "all"
	}
	nav.Page.Page = c.detailPageField
	if nav.Page.Page < 1 {
		nav.Page.Page = 1
	}
	nav.Page.PageSize = m3DetailPageSize
	nav.Mode = mode
	nav.Page.Mode = mode
	nav.ChatRunID = c.chatRunID
	nav.Width = c.width
	c.nav = nav
}

func filterDetailItems(items []DetailItemView, filter string) []DetailItemView {
	if filter == "" || filter == "all" {
		return append([]DetailItemView(nil), items...)
	}
	out := make([]DetailItemView, 0, len(items))
	for _, it := range items {
		switch filter {
		case "tool":
			if it.Kind == "tool_call" || it.Kind == "tool_result" || it.Kind == "command" || it.Kind == "tool" {
				out = append(out, it)
			}
		case "text":
			if it.Kind == "thinking" || it.Kind == "text" {
				out = append(out, it)
			}
		case "error":
			if it.Kind == "stderr" || it.Kind == "error" || it.Kind == "exit" && it.IsDiagnostic {
				out = append(out, it)
			}
		default:
			out = append(out, it)
		}
	}
	return out
}

// View 返回当前 M3 只读视图投影。
func (c *M3Controller) View() M3View {
	p := c.eng.Projection()
	m1v := c.m1.View()
	feedMsgs, feedAuthoritative, feedErr := c.sessionFeed(m1v.ActiveSessionID)
	// 卡片按 M3 当前活动会话 fresh 读取；无 provider 时为 nil，读取失败时保留真实错误供 Notice 展示。
	cards, cardsErr := c.sessionCards(m1v.ActiveSessionID)
	var history []Message
	if feedErr == nil && !feedAuthoritative {
		history = c.historyMessages(m1v.ActiveSessionID)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if feedErr != nil {
		c.feedNotice = feedErr.Error()
	} else {
		c.feedNotice = ""
	}
	// provider 返回的卡片已在 sessionCards 里规范化并深拷贝；这里在 c.mu 内叠加 controller 的回答
	// 草稿（draft 优先、复制新 map，不改 provider 内存与 Question.Answers 持久值）并拷贝待确认快照。
	applyCardDrafts(cards, c.cardDrafts)
	confirmView := cloneCardConfirmView(c.pendingConfirm)
	submittingView := cloneCardSubmittingViewFrom(c.cardSubmitting)

	width := c.width
	if width <= 0 {
		width = 1024
	}
	activeSess, _ := findSessionProjection(p, m1v.ActiveSessionID)
	running := false
	if activeSess.Run != nil && (activeSess.Run.Status == "running" || activeSess.Run.Status == "cancelling") {
		running = true
	}
	layout := ComputeLayout(width, running)
	mode := detailModeForWidth(width)
	layout.DetailMode = mode
	layout.Narrow = mode == DetailPresentationPage

	// 群聊气泡：权威 feed 引擎只展示 provider 返回的消息，不混入本地 c.messages，也不合成 Final 气泡；
	// 读取权威 feed 失败时同样返回空群聊并保留真实错误提示，不退回合成消息。
	// legacy 引擎：本次构造时恢复的历史在前（旧），本进程 c.messages 在后（新），ID 重复只保留历史；
	// lead/analyst 保留全文，coder/reviewer 只展示摘要行 + refs。
	var localMsgs, engineMsgs []Message
	if feedErr == nil && feedAuthoritative {
		localMsgs = feedMsgs
	} else if feedErr == nil {
		localMsgs = mergeReopenFeed(history, c.messages)
		// 把本地 Engine 真实运行输出合并成群聊气泡（不覆盖外部 SetMessages 注入的消息）。
		engineMsgs = engineRunMessages(p, m1v.ActiveSessionID)
	}
	bubbles := c.inbox.Bubbles(localMsgs)
	for i := range bubbles {
		b := &bubbles[i]
		m := b.Message
		role := m.Role
		if role == "" {
			role, _, _ = strings.Cut(m.Author, ".")
		}
		switch {
		case m.Author == "system":
			b.AuthorName = "系统"
		case m.Author == "user":
			b.AuthorName = "我"
			b.BodyText = m.Body
		case role == "analyst" || strings.HasPrefix(m.Author, "analyst."):
			if b.Collapsed {
				// ChatInbox 已给出前 3 行预览；完整全文始终在 Message.Body。
			} else {
				b.BodyText = m.Body
			}
		default:
			// coder / reviewer 等其它成员：摘要行 + refs，不展开成长正文。
			summary := m.Summary
			if summary == "" {
				summary = firstLine(m.Body)
			}
			b.Summary = summary
			b.BodyText = summary
		}
	}

	for _, em := range engineMsgs {
		exists := false
		for _, b := range bubbles {
			if b.Message.ID == em.ID {
				exists = true
				break
			}
		}
		if exists {
			continue
		}
		eb := c.inbox.Bubbles([]Message{em})[0]
		if eb.Message.Author != "system" && eb.Message.Author != "user" {
			eb.BodyText = em.Body
		}
		bubbles = append(bubbles, eb)
	}

	// 若详情已打开且 Engine 暴露只读运行快照/step 详情，则按最新 live/claims/items 重算详情视图。
	// 实现 M3StepDetailProvider 时传入当前路由 stepID、过滤、页码与页大小，直接采用后端返回的
	// items/total/hasMore，不在本地二次过滤或切片；否则走 legacy M3SessionDetail + 本地过滤/分页。
	// 路由 run 已不在引擎投影中（或 member 不属于该 run）时同样覆盖旧 live/claims，并给出明确的不可用原因，
	// 避免沿用过期能力或把 ghost 路由显示成可操作。
	// provider 查询保持在 c.mu 内，使路由/过滤/页码与返回结果的校验和应用原子一致；workbench 读侧缓存
	// 命中时单次成本已降到低毫秒级，未将查询拆到锁外（避免并发切换路由时的快照失效重查复杂度）。
	if c.detailOpen {
		runID := c.nav.Route.RunID
		if runID == "" {
			runID = c.chatRunID
		}
		memberID := c.nav.Route.MemberID
		stepID := c.nav.Route.StepID
		if stepID == "" {
			stepID = c.detailLive.StepID
		}
		if provider, ok := c.eng.(M3StepDetailProvider); ok {
			filter := c.detailFilterField
			if filter == "" {
				filter = "all"
			}
			page := c.detailPageField
			if page < 1 {
				page = 1
			}
			pageSize := c.nav.Page.PageSize
			if pageSize <= 0 {
				pageSize = m3DetailPageSize
			}
			live, claims, items, total, hasMore := provider.M3StepDetail(runID, memberID, stepID, filter, page, pageSize)
			// 越界页（后端返回空页）不当作正常空页展示：按 provider 的真实 total/pageSize 夹回末页后重查一次。
			// 仅在空页时触发，不改变正常分页（含 provider 自报 hasMore/items 的情形）。
			if page > 1 && len(items) == 0 {
				maxPage := 1
				if total > 0 {
					maxPage = (total + pageSize - 1) / pageSize
					if maxPage < 1 {
						maxPage = 1
					}
				}
				if page > maxPage {
					page = maxPage
					live, claims, items, total, hasMore = provider.M3StepDetail(runID, memberID, stepID, filter, page, pageSize)
					c.detailPageField = page
				}
			}
			if live.RunID == "" {
				live = DetailLiveState{}
				claims = detailNoFactsClaims()
				items = nil
				total = 0
				hasMore = false
			} else {
				live.RunID, live.MemberID = runID, memberID
				if stepID != "" {
					live.StepID = stepID
				} else if live.StepID != "" {
					// 路由 stepID 为空时，实现可为成员范围返回稳定的合成路由标记；据此固定后续路由。
					stepID = live.StepID
				}
			}
			live, claims = c.normalizeDetailProjection(live, claims)
			c.detailLive, c.detailClaims = live, claims
			c.detailItems = append([]DetailItemView(nil), items...)
			c.rebuildProviderDetailRouteLocked()
			c.nav.Page.Filter = filter
			c.nav.Page.Page = page
			c.nav.Page.PageSize = pageSize
			c.nav.Page.Total = total
			c.nav.Page.HasMore = hasMore
			c.nav.Page.Items = append([]DetailItemView(nil), items...)
		} else if provider, ok := c.eng.(m3LiveDetailProvider); ok {
			live, claims, items := provider.M3SessionDetail(c.nav.Route.RunID, c.nav.Route.MemberID)
			if live.RunID != "" {
				live.RunID, live.MemberID = c.nav.Route.RunID, c.nav.Route.MemberID
				// 路由 stepID 为空（如点击无 refs 的引擎气泡）时保留引擎投影给出的 stepID，否则按钮会因缺 step 无法构造命令。
				if c.nav.Route.StepID != "" {
					live.StepID = c.nav.Route.StepID
				}
			} else {
				live = DetailLiveState{}
				claims = detailNoFactsClaims()
				items = nil
			}
			live, claims = c.normalizeDetailProjection(live, claims)
			c.detailLive, c.detailClaims, c.detailItems = live, claims, items
			c.rebuildDetailLocked()
		}
	}

	members := buildMemberBadges(append(append([]Message(nil), localMsgs...), engineMsgs...))

	v := M3View{
		Width:               width,
		Layout:              layout,
		Bubbles:             bubbles,
		Members:             members,
		Cards:               cards,
		CardConfirm:         confirmView,
		CardSubmitting:      submittingView,
		Sessions:            append([]SessionView(nil), m1v.Sessions...),
		WorkspaceGroups:     m3BuildWorkspaceGroups(m1v.Workspaces, m1v.Sessions, m1v.Workspace),
		DetailOpen:          c.detailOpen,
		DetailPresentation:  mode,
		Detail:              c.nav,
		DetailView:          BuildDetailView(c.detailLive, c.detailClaims),
		DetailTitle:         c.nav.Page.Title,
		DefaultRole:         m1v.Draft.Role,
		WorkMerge:           m1v.Draft.WorkMerge,
		MainMerge:           m1v.Draft.MainMerge,
		RoleOptions:         append([]string(nil), m1v.RoleOptions...),
		Model:               m1v.Draft.Model,
		DefaultInstanceID:   m1v.Draft.DriverID,
		CanEditSelectors:    !m1v.RoleSelectorsReadOnly,
		DraftInput:          m1v.Draft.Input,
		ChatRunID:           c.chatRunID,
		ActiveSessionID:     m1v.ActiveSessionID,
		Workspace:           m1v.Workspace,
		Running:             running,
		QueuedInputs:        append([]QueuedInput(nil), c.inbox.Queued...),
		InputPlaceholder:    layout.InputPlaceholder,
		RoleTemplates:       cloneRoleTemplateSummaries(m1v.RoleTemplates),
		RoleCatalogEditable: m1v.RoleCatalogEditable,
		BackendKind:         m1v.BackendKind,
		DiscoveryInstances:  cloneDriverInstances(p.Discovery.Instances),
		DiscoveryScanning:   p.Discovery.Scanning,
		DiscoverySkipped:    p.Discovery.Skipped,
		DiscoveryStatus:     p.Discovery.Status,
		DiscoveryError:      p.Discovery.Error,
		RoleEdit:            c.roleEditViewLocked(),
		RoleDelete:          c.roleDeleteViewLocked(),
	}
	if v.ChatRunID == "" {
		v.ChatRunID = c.inbox.RunID
	}
	if v.DetailTitle == "" {
		v.DetailTitle = "成员详情 · " + c.nav.Route.MemberID
	}
	v.Detail.Mode = mode
	v.Detail.InDetail = c.detailOpen
	v.DetailPage = c.nav.Page
	v.DetailPage.Mode = mode
	v.DetailPage.Hidden = false
	v.DetailView.MemberID = c.nav.Route.MemberID
	v.DetailView.RunID = c.nav.Route.RunID
	v.DetailView.StepID = c.nav.Route.StepID
	v.DetailView.Filter = c.nav.Page.Filter
	v.DetailView.Page = c.nav.Page.Page
	v.DetailView.Total = c.nav.Page.Total
	v.DetailView.HasMore = c.nav.Page.HasMore
	v.DetailView.PageSize = c.nav.Page.PageSize
	v.DetailView.Items = append([]DetailItemView(nil), c.nav.Page.Items...)
	v.Detail.Page = v.DetailPage
	if c.detailOpen {
		v.DetailView.Actions = c.nav.Page.Actions
		v.DetailView.Stop = c.nav.Page.Stop
		v.MemberScopedEvents = fmt.Sprintf("run=%s · member=%s · step=%s（仅本成员范围）", v.DetailView.RunID, v.DetailView.MemberID, v.DetailView.StepID)
	}

	if m1v.ActiveSession != nil {
		s := *m1v.ActiveSession
		v.Frozen = s.Frozen
		v.Model = s.Model
		v.DriverID = s.DriverID
		if s.Frozen {
			v.DefaultRole = s.DefaultRole
			v.WorkMerge = s.WorkMerge
			v.MainMerge = s.MainMerge
			v.Model = s.Model
			v.DriverID = s.DriverID
			if s.DefaultInstanceID != "" {
				v.DefaultInstanceID = s.DefaultInstanceID
			} else {
				v.DefaultInstanceID = s.DriverID
			}
			v.CanEditSelectors = false
		}
		r := s.Run
		stopProven := r.StopProven
		// 没有运行投影（如新建会话后）不虚构取消/重试/打回按钮，避免把旧 run 的操作入口带到新会话。
		if r.Present {
			v.Buttons = []ActionButton{
				buildRunCancelButton(r),
				buildRunTakeoverButton(DetailActionRetry, "重试", r, stopProven),
				buildRunTakeoverButton(DetailActionRework, "打回", r, stopProven),
			}
			if r.CanFinish || r.FinishReason != "" {
				v.Buttons = append(v.Buttons, buildRunFinishButton(r))
			}
		}
		if !stopProven && r.Present && r.Status == "interrupted" {
			v.StopBanner = "上次运行在应用重启时中断，停止未证实，不会自动重跑"
		} else if !stopProven && r.Present && (r.CancelRequested || strings.Contains(r.StatusText, "未证实") || r.Status == "cancelling" || hasClosedOutputsUnproven(activeSess)) {
			v.StopBanner = "停止未证实：输出关闭/取消请求不代表进程树、工具或外部副作用已停止"
		} else if !stopProven && r.Present && hasClosedOutputsUnproven(activeSess) {
			v.StopBanner = "停止未证实：输出已关闭，但工具/副作用证据未闭合"
		}
	}
	// 终验/主分支合回只读事实直接取当前活动会话的真实 RunProjection（M1 RunView 不新增字段）；
	// 无活动 run 或 legacy 引擎时归零，避免沿用上一会话/旧 run 的结论。
	if activeSess.Run != nil {
		rp := activeSess.Run
		v.FinalVerdictRequested = rp.FinalVerdictRequested
		v.FinalVerdictMember = rp.FinalVerdictMember
		v.FinalVerdictACs = append([]string(nil), rp.FinalVerdictACs...)
		v.FinalVerdictStepID = rp.FinalVerdictStepID
		v.FinalVerdictOverall = rp.FinalVerdictOverall
		v.FinalVerdictReason = rp.FinalVerdictReason
		v.FinalVerdictDigest = rp.FinalVerdictDigest
		v.FinalVerdictItems = append([]VerdictItemView(nil), rp.FinalVerdictItems...)
		v.MainMergeStatus = rp.MainMergeStatus
		v.MainMergeSHA = rp.MainMergeSHA
		v.MainMergeReason = rp.MainMergeReason
	}

	// 提示合并顺序保持既有语义：本地 notice → feed 读取错误 → 卡片读取错误；三者都为空才回落到 M1 投影提示。
	noticeParts := make([]string, 0, 3)
	for _, part := range []string{c.notice, c.feedNotice, noticeOrEmpty(cardsErr)} {
		if part != "" {
			noticeParts = append(noticeParts, part)
		}
	}
	if len(noticeParts) > 0 {
		v.Notice = strings.Join(noticeParts, "；")
	} else {
		v.Notice = m1v.Notice
	}
	return v
}

func noticeOrEmpty(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// m3LiveDetailProvider 由暴露真实成员运行详情的 Engine（如 LocalEngine）可选实现。
type m3LiveDetailProvider interface {
	M3SessionDetail(runID, memberID string) (DetailLiveState, DetailClaims, []DetailItemView)
}

// M3FeedProvider 由能从持久归档恢复群聊历史的引擎（如 LocalEngine）可选实现。
// M3FeedMessages 按会话返回本次构造时从磁盘恢复的历史消息（按时间顺序，旧在前；不匹配/未恢复的会话返回 nil）：
// 每个恢复 run 一条用户原文与一条结果（有 Final 时为成员结果，无 Final 的中断/失败 run 为诚实摘要或系统说明）。
// 它只包含构造前已存在的内容，本进程新产生的 run（含 NewSession/OpenWorkspace 新建会话）由 M3Controller 的
// c.messages/engineRunMessages 提供；M3Controller 只对当前活动会话取历史，按消息 ID 去重（历史优先）
// 并保持「历史在前、当前在后」的顺序。
type M3FeedProvider interface {
	M3FeedMessages(sessionID string) []Message
}

// M3PromptSource 由持久化运行 prompt 原文的引擎可选实现；复制动作据此逐字节读取原文，
// 不裁剪、不重新拼接上下文。未实现该接口的引擎不会得到可用的复制按钮。
// 实现 M3StepPromptSource 的引擎优先按 step 读取 sealed prompt 原文，失败时才回退本接口。
type M3PromptSource interface {
	M3RunPrompt(runID string) (string, bool)
}

// M3SessionFeedProvider 由以持久 feed 为会话群聊唯一真相的引擎可选实现（如真实 Engine 的 workbench 读侧）。
// M3SessionFeed 返回该会话按展示顺序排列的全部消息（旧在前，保持 ID/Refs/At 等原值）与权威标志：
//   - authoritative=true 且 err==nil：这份 feed 是该会话群聊唯一真相，M3Controller 只展示它，
//     不再叠加本地 c.messages 回显或合成的 engineRunMessages Final 气泡；
//   - authoritative=false 且 err==nil：引擎未声明权威，控制器沿用 legacy 恢复历史/本地消息/合成气泡路径；
//   - err!=nil：读取失败或 feed 不可用。控制器必须先看 err，展示真实错误提示并返回空群聊，
//     绝不据此回退到合成假消息。错误应保留原始错误（可用 %w 包装）。
//
// 未知 sessionID 或无 feed 消息时返回空切片、true、nil（UI 显示空，不伪造）。
type M3SessionFeedProvider interface {
	M3SessionFeed(sessionID string) (messages []Message, authoritative bool, err error)
}

// M3CardsProvider 由能提供当前会话只读卡片的引擎可选实现（如真实 Engine 的 workbench 读侧）。
// M3Cards 只返回 SessionID 匹配该会话的卡片快照：不读群聊 feed、不调用模型、不改业务状态。
// 未知/无卡会话返回空切片与 nil 错误；读取失败返回真实错误，UI 显示错误并置空卡片，不回退旧卡或合成卡。
type M3CardsProvider interface {
	M3Cards(sessionID string) ([]CardView, error)
}

// M3StepDetailProvider 由能按真实 step/filter/page 读取持久化详情的引擎可选实现。
// M3StepDetail 按 runID/memberID/stepID 与当前 filter 查询第 page 页（pageSize 条），返回该页的
// live/claims、items、匹配总数 total 与是否还有更后页 hasMore。M3Controller.View 在详情打开时
// 直接采用这些结果更新详情视图，不在本地再次过滤或切片（否则 total/页码会与后端错位）。
// 未知 run/member/step 应返回零值 live/claims、空 items、total=0、hasMore=false，不伪造事件或能力。
// stepID 为空或等于 runID:memberID 的合成成员范围标记时表示成员范围（实现按该成员全部 step 读取）。
type M3StepDetailProvider interface {
	M3StepDetail(runID, memberID, stepID, filter string, page, pageSize int) (live DetailLiveState, claims DetailClaims, items []DetailItemView, total int, hasMore bool)
}

// M3StepPromptSource 由能按 step 读取 sealed prompt 原件的引擎可选实现（如 workbench 读侧）。
// M3StepPrompt 返回该 run 指定真实 step 持久化的 prompt 完整原始字节（不裁剪、不重新拼接），
// 不存在或不可读时返回 false。M3Controller 复制时只在真实 step 路由下优先调用它；读取失败且
// 没有 M3PromptSource 可回退时拒绝复制并给出原因，绝不虚构原文。
type M3StepPromptSource interface {
	M3StepPrompt(runID, stepID string) (string, bool)
}

// M3StepActionEngine 由真实支持 step 级重试/打回的引擎可选实现。
// M3Controller 只在按钮按最新 live/claims 校验通过后，把携带 run/member/step/actionID 的
// DetailCommand 原样转发给它；未实现该接口的引擎（包括 LocalEngine）不会出现 enabled 的 retry/rework。
type M3StepActionEngine interface {
	SubmitDetailAction(cmd DetailCommand) error
}

// engineRunMessages 把本地单成员运行的真实输出投影为群聊消息，不伪造工具摘要。
func engineRunMessages(p Projection, activeID string) []Message {
	sess, ok := findSessionProjection(p, activeID)
	if !ok || sess.Run == nil || sess.Run.RunID == "" || strings.TrimSpace(sess.Run.Final) == "" {
		return nil
	}
	r := sess.Run
	role := sess.DefaultRole
	if role == "" {
		role = "analyst"
	}
	return []Message{{
		ID: "engine-run-" + r.RunID, RunID: r.RunID, Author: role + "." + role, Role: role,
		Kind: "result", Summary: modelLabel(role), Body: r.Final, At: time.Now().UTC(),
	}}
}

func (c *M3Controller) engineRunMessagesCached(p Projection) []Message {
	return engineRunMessages(p, p.ActiveSessionID)
}

func hasClosedOutputsUnproven(s SessionProjection) bool {
	return s.Run != nil && s.Run.OutputsClosed && !(s.Run.ProcessTreeReaped && s.Run.ToolsStopped && s.Run.EffectsStopped)
}

// buildRunCancelButton 只在 run 真正处于 running 且尚无完整停止证据时启用取消；
// cancelling/completed/failed/cancelled 或 StopProven 已成立时禁用并说明原因。
func buildRunCancelButton(r RunView) ActionButton {
	b := ActionButton{ID: DetailActionCancel, ActionID: DetailActionCancel, Kind: DetailActionCancel, Label: "取消（请求停止）"}
	switch {
	case !r.Present:
		b.Disabled = true
		b.Reason = "当前没有正在运行且需要取消的任务"
	case r.StopProven:
		b.Disabled = true
		b.Reason = "已有完整停止证据，无需重复取消"
	case r.Status != "running":
		b.Disabled = true
		b.Reason = fmt.Sprintf("当前运行状态为 %s（非正在运行），不能取消", r.Status)
	}
	return b
}

// buildRunFinishButton 构造“完成本次运行”按钮：仅当前 run 有显式 finish-run 资格时可用；
// 否则禁用并保留真实 FinishReason（空则保守说明）。不用于 DetailView，RunAction 独立分派。
func buildRunFinishButton(r RunView) ActionButton {
	b := ActionButton{ID: DetailActionFinish, ActionID: DetailActionFinish, Kind: DetailActionFinish, Label: "完成本次运行"}
	if r.CanFinish {
		return b
	}
	b.Disabled = true
	b.Reason = r.FinishReason
	if b.Reason == "" {
		b.Reason = "当前运行不可结束"
	}
	return b
}

// buildRunTakeoverButton 构造运行页的重试/打回按钮：当前没有任何引擎提供运行级重试/打回能力契约，
// 所以即使停止证据齐全也保持禁用并说明原因，不留下可点击的空操作。
func buildRunTakeoverButton(id, label string, r RunView, stopProven bool) ActionButton {
	b := ActionButton{ID: id, ActionID: id, Kind: id, Label: label}
	b.Disabled = true
	switch {
	case !r.Present:
		b.Reason = "当前没有可" + label + "的运行"
	case r.Status == "running":
		b.Reason = "停止未证实：运行尚未结束，且当前引擎未提供可用的运行级" + label + "能力"
	case !stopProven:
		b.Reason = "停止未证实：需进程树回收、工具与外部副作用均停止后才可" + label + "；当前引擎未提供可用的运行级" + label + "能力"
	default:
		b.Reason = "当前引擎未提供可用的运行级" + label + "能力（成员详情中的 step 动作也需引擎明确支持）"
	}
	return b
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func buildMemberBadges(msgs []Message) []MemberBadge {
	type entry struct {
		b     MemberBadge
		first int
	}
	var list []entry
	seen := map[string]bool{}
	for i, m := range msgs {
		if m.Author == "" || m.Author == "system" || m.Author == "user" || seen[m.Author] {
			continue
		}
		seen[m.Author] = true
		role := m.Role
		if role == "" {
			role, _, _ = strings.Cut(m.Author, ".")
		}
		_, short, _ := strings.Cut(m.Author, ".")
		label := m.Author
		if short != "" {
			label = short
		}
		runes := []rune(short)
		if len(runes) == 0 {
			runes = []rune(m.Author)
		}
		initial := string(runes[0])
		list = append(list, entry{
			b:     MemberBadge{MemberID: m.Author, Label: label, Role: role, Initial: initial},
			first: i,
		})
	}
	sort.SliceStable(list, func(i, j int) bool {
		ri, rj := memberRoleRank(list[i].b.Role), memberRoleRank(list[j].b.Role)
		if ri != rj {
			return ri < rj
		}
		return list[i].first < list[j].first
	})
	out := make([]MemberBadge, len(list))
	for i, e := range list {
		out[i] = e.b
	}
	return out
}

func memberRoleRank(role string) int {
	switch role {
	case "analyst":
		return 0
	case "coder":
		return 1
	case "reviewer":
		return 2
	default:
		return 3
	}
}
