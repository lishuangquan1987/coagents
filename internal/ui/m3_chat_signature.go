package ui

import (
	"encoding/json"
	"fmt"
)

// m3ChatPanelSignature 汇总 renderM3ChatPanel 渲染读取的全部数据（成员条、群聊气泡、卡片、
// 待确认区、异步提交态、终验/主分支合回字段、Running、气泡宽度相关布局与窗口宽度）。
// 聊天面板的 ui.DynamicOn 只在签名变化时重建；周期 rev 刷新若没有改变这些数据就保持原有节点
// 与交互状态（按钮按压、下拉展开、悬停等）。
func m3ChatPanelSignature(v M3View) string {
	payload := struct {
		Width                 int
		Running               bool
		Layout                LayoutParams
		Members               []MemberBadge
		Bubbles               []BubbleView
		Cards                 []CardView
		CardConfirm           *CardConfirmView
		CardSubmitting        *CardSubmittingView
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
	}{
		Width:                 v.Width,
		Running:               v.Running,
		Layout:                v.Layout,
		Members:               v.Members,
		Bubbles:               v.Bubbles,
		Cards:                 v.Cards,
		CardConfirm:           v.CardConfirm,
		CardSubmitting:        v.CardSubmitting,
		FinalVerdictRequested: v.FinalVerdictRequested,
		FinalVerdictMember:    v.FinalVerdictMember,
		FinalVerdictACs:       v.FinalVerdictACs,
		FinalVerdictStepID:    v.FinalVerdictStepID,
		FinalVerdictOverall:   v.FinalVerdictOverall,
		FinalVerdictReason:    v.FinalVerdictReason,
		FinalVerdictDigest:    v.FinalVerdictDigest,
		FinalVerdictItems:     v.FinalVerdictItems,
		MainMergeStatus:       v.MainMergeStatus,
		MainMergeSHA:          v.MainMergeSHA,
		MainMergeReason:       v.MainMergeReason,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		// 这些字段都是普通数据，实际不可达；未来若出现不可序列化字段，用包含值与错误的保守字符串（不保证每次变化）。
		return fmt.Sprintf("!marshal:%v|%d|%d|%d|%v|%v", err, len(v.Members), len(v.Bubbles), len(v.Cards), v.CardConfirm != nil, v.CardSubmitting != nil)
	}
	return string(raw)
}
