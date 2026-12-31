package ui

import (
	"encoding/json"
	"fmt"
)

// m3ChatPanelSignature 汇总 renderM3ChatPanel 渲染读取的全部数据（成员条、群聊气泡、卡片、
// 待确认区、异步提交态、气泡宽度相关布局与窗口宽度）。聊天面板的 ui.DynamicOn 只在签名变化时
// 重建；周期 rev 刷新若没有改变这些数据就保持原有节点与交互状态（按钮按压、下拉展开、悬停等）。
func m3ChatPanelSignature(v M3View) string {
	payload := struct {
		Width          int
		Layout         LayoutParams
		Members        []MemberBadge
		Bubbles        []BubbleView
		Cards          []CardView
		CardConfirm    *CardConfirmView
		CardSubmitting *CardSubmittingView
	}{
		Width:          v.Width,
		Layout:         v.Layout,
		Members:        v.Members,
		Bubbles:        v.Bubbles,
		Cards:          v.Cards,
		CardConfirm:    v.CardConfirm,
		CardSubmitting: v.CardSubmitting,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		// 这些字段都是普通数据，实际不可达；未来若出现不可序列化字段，用包含值与错误的保守字符串（不保证每次变化）。
		return fmt.Sprintf("!marshal:%v|%d|%d|%d|%v|%v", err, len(v.Members), len(v.Bubbles), len(v.Cards), v.CardConfirm != nil, v.CardSubmitting != nil)
	}
	return string(raw)
}
