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
}

// NewM3Controller 创建绑定 M1Engine 的 M3 桌面控制器。
func NewM3Controller(eng M1Engine) *M3Controller {
	return &M3Controller{
		eng:               eng,
		m1:                NewController(eng),
		inbox:             NewChatInbox(""),
		width:             1280,
		detailFilterField: "all",
		detailPageField:   1,
	}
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
func (c *M3Controller) OpenMemberDetail(memberID, stepID, runID string, live DetailLiveState, claims DetailClaims) {
	c.mu.Lock()
	defer c.mu.Unlock()
	live.RunID, live.MemberID, live.StepID = runID, memberID, stepID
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

// OpenMessageDetail 点击带 refs 的成员气泡时打开该气泡所属成员的详情。
// stepID 取 Refs 中第一个非标记引用（跳过 detail:/artifact: 标记），runID 取消息所属 run。
func (c *M3Controller) OpenMessageDetail(messageID string, live DetailLiveState, claims DetailClaims) {
	c.mu.Lock()
	var target *Message
	for i := range c.messages {
		if c.messages[i].ID == messageID {
			m := c.messages[i]
			target = &m
			break
		}
	}
	c.mu.Unlock()
	if target == nil {
		c.mu.Lock()
		c.notice = "未找到对应群聊消息：" + messageID
		c.mu.Unlock()
		return
	}
	stepID := ""
	for _, ref := range target.Refs {
		if strings.TrimSpace(ref) == "" || strings.HasPrefix(ref, "detail:") || strings.HasPrefix(ref, "artifact:") {
			continue
		}
		stepID = ref
		break
	}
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

// OpenMember 供头像点击直接调用：按 Engine 可选的只读快照（或已有消息 refs）解析
// 当前 run/step 的实时状态与 claims 后打开该成员详情。
func (c *M3Controller) OpenMember(memberID string) {
	c.mu.Lock()
	runID := c.chatRunID
	stepID := ""
	for _, m := range c.messages {
		if m.Author == memberID && m.RunID != "" {
			runID = m.RunID
			for _, ref := range m.Refs {
				if ref != "" && !strings.HasPrefix(ref, "detail:") && !strings.HasPrefix(ref, "artifact:") {
					stepID = ref
					break
				}
			}
		}
	}
	c.mu.Unlock()
	live, claims := c.resolveMemberLive(memberID, runID, stepID)
	if stepID == "" {
		stepID = live.StepID
	}
	if runID == "" {
		runID = live.RunID
	}
	c.OpenMemberDetail(memberID, stepID, runID, live, claims)
}

// OpenBubble 供群聊气泡点击直接调用：成员气泡打开其成员详情，refs 取消息自带引用。
func (c *M3Controller) OpenBubble(messageID string) {
	c.mu.Lock()
	var target *Message
	for i := range c.messages {
		if c.messages[i].ID == messageID {
			m := c.messages[i]
			target = &m
			break
		}
	}
	c.mu.Unlock()
	if target == nil {
		return
	}
	stepID := ""
	for _, ref := range target.Refs {
		if ref != "" && !strings.HasPrefix(ref, "detail:") && !strings.HasPrefix(ref, "artifact:") {
			stepID = ref
			break
		}
	}
	live, claims := c.resolveMemberLive(target.Author, target.RunID, stepID)
	if stepID == "" {
		stepID = live.StepID
	}
	c.OpenMemberDetail(target.Author, stepID, target.RunID, live, claims)
}

func (c *M3Controller) resolveMemberLive(memberID, runID, stepID string) (DetailLiveState, DetailClaims) {
	if provider, ok := c.eng.(m3LiveDetailProvider); ok {
		live, claims, items := provider.M3SessionDetail(runID, memberID)
		if live.RunID != "" {
			if stepID != "" {
				live.StepID = stepID
			}
			c.mu.Lock()
			c.detailItems = items
			c.mu.Unlock()
			return live, claims
		}
	}
	live := DetailLiveState{RunID: runID, MemberID: memberID, StepID: stepID, StepMemberID: memberID, Status: "idle"}
	claims := DetailClaims{AllowViewPrompt: true, AllowRetry: true, AllowRework: true}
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
	c.mu.Lock()
	c.messages = append(c.messages, Message{
		ID: fmt.Sprintf("local-user-%d", time.Now().UTC().UnixNano()), RunID: runID,
		Author: "user", Kind: "user-input", Body: text, At: time.Now().UTC(),
	})
	if runID != "" {
		c.chatRunID = runID
	}
	c.notice = ""
	c.mu.Unlock()
	return nil
}

// Cancel 请求取消当前会话运行；是否真正停止只按 Engine 停止事实判定。
func (c *M3Controller) Cancel() error {
	if err := c.m1.Cancel(); err != nil {
		return c.recordNotice(err)
	}
	return nil
}

// OpenWorkspace 透传 M1 控制器的工作区打开入口（仅校验并提交命令）。
func (c *M3Controller) OpenWorkspace(path string) error { return c.m1.OpenWorkspace(path) }

// NewSession 透传 M1 控制器的新建会话入口。
func (c *M3Controller) NewSession() error { return c.m1.NewSession() }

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

	// 群聊气泡：lead 保留全文，coder/reviewer 只展示摘要行 + refs。
	bubbles := c.inbox.Bubbles(c.messages)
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
	if c.detailOpen {
		if provider, ok := c.eng.(m3LiveDetailProvider); ok {
			live, claims, items := provider.M3SessionDetail(c.nav.Route.RunID, c.nav.Route.MemberID)
			if live.RunID != "" {
				stepID := c.nav.Route.StepID
				live.RunID, live.MemberID, live.StepID = c.nav.Route.RunID, c.nav.Route.MemberID, stepID
				c.detailLive, c.detailClaims = live, claims
				c.detailItems = items
				c.rebuildDetailLocked()
			}
		}
	}

	members := buildMemberBadges(append(append([]Message(nil), c.messages...), engineMsgs...))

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
		v.Buttons = []ActionButton{
			buildRunCancelButton(r),
			buildRunTakeoverButton(DetailActionRetry, "重试", r, stopProven),
			buildRunTakeoverButton(DetailActionRework, "打回", r, stopProven),
		}
		if !stopProven && r.Present && (r.CancelRequested || strings.Contains(r.StatusText, "未证实") || r.Status == "cancelling" || hasClosedOutputsUnproven(activeSess)) {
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

func buildRunCancelButton(r RunView) ActionButton {
	b := ActionButton{ID: DetailActionCancel, ActionID: DetailActionCancel, Kind: DetailActionCancel, Label: "取消（请求停止）"}
	if !r.Present || r.Status == "completed" || r.Status == "succeeded" || r.Status == "failed" || (r.CancelRequested && r.StopProven) {
		b.Disabled = true
		b.Reason = "当前没有正在运行且需要取消的任务"
	}
	return b
}

func buildRunTakeoverButton(id, label string, r RunView, stopProven bool) ActionButton {
	b := ActionButton{ID: id, ActionID: id, Kind: id, Label: label}
	if !r.Present || r.Status == "running" || !stopProven {
		b.Disabled = true
		b.Reason = "停止未证实：需进程树回收、工具与外部副作用均停止后才可" + label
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
