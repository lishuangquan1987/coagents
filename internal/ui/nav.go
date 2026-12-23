package ui

import "strconv"

// NarrowWidthThreshold 是详情面板由右侧抽屉切换为整页路由的窗口宽度阈值（像素）。
// 窗口宽度小于该阈值时详情以完整可用整页（page）展示，而不是隐藏控件或缩成省略菜单。
const NarrowWidthThreshold = 960

// DetailRoute 是成员详情面板的稳定路由；Key 仅由 (runID, memberID, stepID) 决定。
type DetailRoute struct {
	RunID    string
	MemberID string
	StepID   string
	Key      string
}

// NavAction 是详情导航或返回群聊的导航动作。
type NavAction struct {
	Kind     string // "open-detail" 或 "back-to-chat"
	Label    string
	RunID    string
	MemberID string
	StepID   string
	RouteKey string
}

// DetailPage 是窄窗整页（或宽窗抽屉）承载的完整可用详情页面投影。
type DetailPage struct {
	Route         DetailRoute
	RunID         string
	MemberID      string
	StepID        string
	Title         string
	Mode          string // "page" 或 "drawer"
	Hidden        bool   // 窄窗下始终为 false，功能控件绝不因窄窗隐藏
	Meta          DetailMetaView
	Filter        string
	FilterOptions []string
	Page          int
	PageSize      int
	Total         int
	HasMore       bool
	Items         []DetailItemView
	Actions       []ActionButton
	Stop          DetailStopStatus
	BackLabel     string
	BackAction    NavAction
}

// NavState 是详情导航投影：宽窗为 drawer（右侧抽屉），窄窗为 page（完整整页路由）。
type NavState struct {
	Width      int
	Mode       string // "page" | "drawer"
	InDetail   bool
	Route      DetailRoute
	ChatRunID  string // 返回群聊时回到的原 run 会话
	Page       DetailPage
	BackAction NavAction
}

// DetailNav 是 NavState 的别名，便于按详情导航语义引用。
type DetailNav = NavState

// DetailRouteKey 由 (runID, memberID, stepID) 生成稳定路由键；头像、名称或摘要 ref 点击均走同一键。
// 使用 JSON 数组编码三个分量，避免分隔符碰撞导致串键。
func DetailRouteKey(runID, memberID, stepID string) string {
	return strconv.Quote(runID) + "|" + strconv.Quote(memberID) + "|" + strconv.Quote(stepID)
}

// OpenDetailNav 按窗口宽度生成详情导航投影：窄窗（width < NarrowWidthThreshold）Mode="page"，
// 宽窗 Mode="drawer"，两者都携带完整可用的详情字段与动作按钮。
func OpenDetailNav(width int, runID, memberID, stepID string, live DetailLiveState, claims DetailClaims) NavState {
	mode := "drawer"
	if width < NarrowWidthThreshold {
		mode = "page"
	}
	route := DetailRoute{
		RunID: runID, MemberID: memberID, StepID: stepID,
		Key: DetailRouteKey(runID, memberID, stepID),
	}
	back := NavAction{
		Kind: "back-to-chat", Label: "返回群聊",
		RunID: runID, MemberID: memberID, StepID: stepID, RouteKey: route.Key,
	}
	dv := BuildDetailView(live, claims)
	page := DetailPage{
		Route:         route,
		RunID:         runID,
		MemberID:      memberID,
		StepID:        stepID,
		Title:         "成员详情 · " + memberID,
		Mode:          mode,
		Hidden:        false,
		Meta:          dv.Meta,
		Filter:        dv.Filter,
		FilterOptions: append([]string(nil), dv.FilterOptions...),
		Page:          dv.Page,
		PageSize:      dv.PageSize,
		Total:         dv.Total,
		HasMore:       dv.HasMore,
		Items:         append([]DetailItemView(nil), dv.Items...),
		Actions:       append([]ActionButton(nil), dv.Actions...),
		Stop:          dv.Stop,
		BackLabel:     back.Label,
		BackAction:    back,
	}
	return NavState{
		Width: width, Mode: mode, InDetail: true,
		Route: route, ChatRunID: runID, Page: page, BackAction: back,
	}
}

// HandleAction 处理导航动作：点击「返回群聊」回到原 run 群聊会话。
func (n NavState) HandleAction(a NavAction) NavState {
	if a.Kind == "back-to-chat" {
		runID := a.RunID
		if runID == "" {
			runID = n.ChatRunID
		}
		n.InDetail = false
		n.ChatRunID = runID
	}
	return n
}
