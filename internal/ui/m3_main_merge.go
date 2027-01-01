package ui

import "github.com/lishuangquan1987/mygo-antdesign/v2/ant"

const (
	m3MainMergeManualLabel = "不自动合回主分支（manual，默认）"
	m3MainMergeAutoLabel   = "终验通过后自动合回主分支（auto）"
	m3MainMergeUnknownTail = "（当前值未识别）"

	m3MainMergeManualHelp = "manual（默认）：终验通过后不自动合回主分支；需要时由用户在 Git 中人工处理。"
	m3MainMergeAutoHelp   = "auto：仅当自动 plan 顶层显式 finalVerdict:true 且 Engine 权威终验逐 AC pass 后，才自动把 mission 合回工作区当前主分支；未启用终验/终验未通过/需人工时不自动合回，仍受 main 目录干净、原 HEAD 未漂移等门禁约束。"
	m3MainMergeScopeHelp  = "仅本会话；默认 manual；启动冻结后只读，更改需新建会话。"
	m3MainMergeFrozenHelp = "只读：主分支合回模式在启动冻结后不可更改；仅本会话，更改需新建会话。"
)

// m3MainMergeItems 生成主分支合回模式下拉项：manual（默认）与 auto（显式 opt-in）；未知 current
// 追加“<current>（当前值未识别）”保留项，避免控件静默变空（后端只接受 manual|auto）。
func m3MainMergeItems(current string) []ant.SelectItem[string] {
	items := []ant.SelectItem[string]{
		{Label: m3MainMergeManualLabel, Value: "manual"},
		{Label: m3MainMergeAutoLabel, Value: "auto"},
	}
	if current == "" || current == "manual" || current == "auto" {
		return items
	}
	return append(items, ant.SelectItem[string]{Label: current + m3MainMergeUnknownTail, Value: current})
}
