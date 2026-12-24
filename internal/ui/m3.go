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
	Width              int
	Layout             LayoutParams
	Bubbles            []BubbleView
	Members            []MemberBadge
	DetailOpen         bool
	DetailPresentation string // "drawer" | "page"
	Detail             NavState
	DetailView         DetailView
	DetailPage         DetailPage
	DetailTitle        string
	Frozen             bool
	DefaultRole        string
	RoleOptions        []string
	Model              string
	DriverID           string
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
}

// M3Controller 协调 M1 会话命令、群聊本地展示状态（折叠/草稿/排队）与成员详情导航。
// 所有业务规则与冻结状态仍只由 M1Engine 决定；本类型不 import mygo 或 internal/engine。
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
	chatRunID         string
	notice            string
	// clipboard 由桌面装配注入系统剪贴板；测试注入内存写入器，普通测试不会触碰真实剪贴板。
	clipboard func(string) error
	// lastCopiedRunID/lastCopiedPrompt 只记录最近一次真实成功写入剪贴板的原文，失败不更新。
	lastCopiedRunID  string
	lastCopiedPrompt string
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

// visibleMessages 返回当前群聊可见的全部消息：当前活动会话的历史（仅当该会话是恢复会话时）
// 前置于外部注入的 c.messages，再加上当前活动会话的引擎输出气泡。
// 引擎气泡只存在于投影/View 中，OpenBubble/OpenMessageDetail 必须能解析它们，否则点击成员/气泡无反应。
func (c *M3Controller) visibleMessages(p Projection, activeSessionID string) []Message {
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
	if memberID == "" || memberID == "system" || memberID == "user" {
		c.mu.Lock()
		c.notice = "该消息非成员发言，无成员详情"
		c.mu.Unlock()
		return
	}
	c.OpenMemberDetail(memberID, stepID, runID, live, claims)
}

// OpenMember 供头像点击直接调用：优先解析当前活动会话的最新 run（以及该 run 的引擎气泡），
// 再按 Engine 可选的只读快照解析实时状态与 claims 后打开该成员详情。
func (c *M3Controller) OpenMember(memberID string) {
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
		break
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
	if provider, ok := c.eng.(m3LiveDetailProvider); ok {
		live, claims, items := provider.M3SessionDetail(runID, memberID)
		if live.RunID != "" {
			if stepID != "" {
				live.StepID = stepID
			}
			live, claims = c.normalizeDetailProjection(live, claims)
			c.mu.Lock()
			c.detailItems = items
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
// 引擎未实现 M3PromptSource 时 copy 一律不可用并补齐原因。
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
	if _, ok := c.eng.(M3PromptSource); !ok {
		claims.AllowViewPrompt = false
		if claims.PromptReason == "" {
			claims.PromptReason = "当前引擎未提供可用的 prompt 原文读取能力"
		}
		live.PromptStored = false
		live.HasPromptRef = false
	}
	return live, claims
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
func (c *M3Controller) SetDetailFilter(filter string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if filter == "" {
		filter = "all"
	}
	c.detailFilterField = filter
	c.detailPageField = 1
	c.rebuildDetailLocked()
}

// SetDetailPage 设置详情当前页码（从 1 开始）。
func (c *M3Controller) SetDetailPage(page int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if page < 1 {
		page = 1
	}
	c.detailPageField = page
	c.rebuildDetailLocked()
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

// SetDefaultRole 修改未冻结会话的默认角色并提交 M1Engine.Submit；冻结后拒绝。
func (c *M3Controller) SetDefaultRole(role string) error { return c.m1.SetDraftRole(role) }

// SetDefaultModel 修改未冻结会话的默认模型并提交 M1Engine.Submit；冻结后拒绝。
func (c *M3Controller) SetDefaultModel(model string) error { return c.m1.SetDraftModel(model) }

// SetDefaultDriver 修改未冻结会话的驱动实例并提交 M1Engine.Submit；冻结后拒绝。
func (c *M3Controller) SetDefaultDriver(driverID string) error { return c.m1.SetDraftDriver(driverID) }

// ToggleFold 切换某条消息的本地折叠状态（按消息 ID 记忆）。
func (c *M3Controller) ToggleFold(messageID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inbox.ToggleFold(messageID)
}

// SubmitInput 在会话空闲时向 Engine 提交本轮输入；运行中遵循 ChatInbox 排队语义，
// 把输入放入本地排队队列（不冒充实时插话，也不因排队就清空 Engine 冻结规则）。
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
		c.inbox.Queued = append(c.inbox.Queued, QueuedInput{
			ID: fmt.Sprintf("queued-%d", time.Now().UTC().UnixNano()), Text: text,
			QueuedAt: time.Now().UTC(), Status: "queued",
		})
		c.mu.Unlock()
		c.m1.SetDraftInput("")
		c.mu.Lock()
		c.notice = "任务进行中：消息已加入排队队列，不会实时插话"
		c.mu.Unlock()
		return nil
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
	c.mu.Lock()
	c.messages = append(c.messages, Message{
		ID: fmt.Sprintf("local-user-%d", time.Now().UTC().UnixNano()), RunID: latestRunID,
		Author: "user", Kind: "user-input", Body: text, At: time.Now().UTC(),
	})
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
//   - copy-prompt：经 M3PromptSource 读取 prompt 原文并原样写入注入的剪贴板；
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
		if actionID == DetailActionCancel {
			return c.recordNotice(errors.New("当前没有正在运行的任务，未发送取消"))
		}
		return c.recordNotice(fmt.Errorf("未知的运行页动作 %q", actionID))
	}
	if btn.Disabled || btn.Hidden {
		return c.recordNotice(fmt.Errorf("按钮 %s 当前不可用：%s", btn.ID, btn.Reason))
	}
	switch btn.ID {
	case DetailActionCancel:
		return c.cancelActiveRun(v)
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
	src, ok := c.eng.(M3PromptSource)
	if !ok {
		return c.recordNotice(errors.New("当前引擎未提供可用的 prompt 原文读取能力，未复制"))
	}
	prompt, ok := src.M3RunPrompt(cmd.RunID)
	if !ok {
		return c.recordNotice(fmt.Errorf("读取 run %s 的 prompt 原文失败，未复制", cmd.RunID))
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
func (c *M3Controller) resetSessionViewLocked() {
	c.detailOpen = false
	c.detailLive = DetailLiveState{}
	c.detailClaims = DetailClaims{}
	c.detailItems = nil
	c.detailFilterField = "all"
	c.detailPageField = 1
	c.chatRunID = ""
	c.inbox = NewChatInbox("")
	c.messages = nil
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
	history := c.historyMessages(m1v.ActiveSessionID)

	c.mu.Lock()
	defer c.mu.Unlock()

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

	// 群聊气泡：本次构造时恢复的历史在前（旧），本进程 c.messages 在后（新），ID 重复只保留历史；
	// lead/analyst 保留全文，coder/reviewer 只展示摘要行 + refs。
	localMsgs := mergeReopenFeed(history, c.messages)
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

	// 把本地 Engine 真实运行输出合并成群聊气泡（不覆盖外部 SetMessages 注入的消息）。
	engineMsgs := engineRunMessages(p, m1v.ActiveSessionID)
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

	// 若详情已打开且 Engine 暴露只读成员运行快照，则按最新 live/claims 重算按钮与停止标签（保留过滤与页码）。
	// 路由 run 已不在引擎投影中（或 member 不属于该 run）时同样覆盖旧 live/claims，并给出明确的不可用原因，
	// 避免沿用过期能力或把 ghost 路由显示成可操作。
	if c.detailOpen {
		if provider, ok := c.eng.(m3LiveDetailProvider); ok {
			live, claims, items := provider.M3SessionDetail(c.nav.Route.RunID, c.nav.Route.MemberID)
			if live.RunID != "" {
				live.RunID, live.MemberID = c.nav.Route.RunID, c.nav.Route.MemberID
				// 路由 stepID 为空（如点击无 refs 的引擎气泡）时保留引擎投影给出的 stepID，否则按钮会因缺 step 无法构造命令。
				if c.nav.Route.StepID != "" {
					live.StepID = c.nav.Route.StepID
				}
			} else {
				live = DetailLiveState{}
				claims = DetailClaims{
					PromptReason: "当前详情路由没有可用的运行事实（run 不存在或成员不属于该 run），不能复制 prompt",
					CancelReason: "当前详情路由没有可用的运行事实（run 不存在或成员不属于该 run），不能取消",
					RetryReason:  "当前详情路由没有可用的运行事实（run 不存在或成员不属于该 run），不能重试",
					ReworkReason: "当前详情路由没有可用的运行事实（run 不存在或成员不属于该 run），不能打回",
				}
				items = nil
			}
			live, claims = c.normalizeDetailProjection(live, claims)
			c.detailLive, c.detailClaims, c.detailItems = live, claims, items
			c.rebuildDetailLocked()
		}
	}

	members := buildMemberBadges(append(append([]Message(nil), localMsgs...), engineMsgs...))

	v := M3View{
		Width:              width,
		Layout:             layout,
		Bubbles:            bubbles,
		Members:            members,
		DetailOpen:         c.detailOpen,
		DetailPresentation: mode,
		Detail:             c.nav,
		DetailView:         BuildDetailView(c.detailLive, c.detailClaims),
		DetailTitle:        c.nav.Page.Title,
		DefaultRole:        m1v.Draft.Role,
		RoleOptions:        append([]string(nil), m1v.RoleOptions...),
		CanEditSelectors:   !m1v.RoleSelectorsReadOnly,
		DraftInput:         m1v.Draft.Input,
		ChatRunID:          c.chatRunID,
		ActiveSessionID:    m1v.ActiveSessionID,
		Workspace:          m1v.Workspace,
		Running:            running,
		QueuedInputs:       append([]QueuedInput(nil), c.inbox.Queued...),
		InputPlaceholder:   layout.InputPlaceholder,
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
			v.Model = s.Model
			v.DriverID = s.DriverID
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
		}
		if !stopProven && r.Present && r.Status == "interrupted" {
			v.StopBanner = "上次运行在应用重启时中断，停止未证实，不会自动重跑"
		} else if !stopProven && r.Present && (r.CancelRequested || strings.Contains(r.StatusText, "未证实") || r.Status == "cancelling" || hasClosedOutputsUnproven(activeSess)) {
			v.StopBanner = "停止未证实：输出关闭/取消请求不代表进程树、工具或外部副作用已停止"
		} else if !stopProven && r.Present && hasClosedOutputsUnproven(activeSess) {
			v.StopBanner = "停止未证实：输出已关闭，但工具/副作用证据未闭合"
		}
	}

	if c.notice != "" {
		v.Notice = c.notice
	} else {
		v.Notice = m1v.Notice
	}
	return v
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
type M3PromptSource interface {
	M3RunPrompt(runID string) (string, bool)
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
