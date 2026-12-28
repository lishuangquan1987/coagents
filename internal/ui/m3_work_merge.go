package ui

import "github.com/lishuangquan1987/mygo-antdesign/v2/ant"

const (
	m3WorkMergeManualLabel = "人工确认合并（manual，默认）"
	m3WorkMergeAutoLabel   = "自动合并入 mission（auto）"
	m3WorkMergeUnknownTail = "（当前值未识别）"

	m3WorkMergeManualHelp = "manual（默认）：审阅通过后登记待确认，由用户确认后合并入本会话 mission 分支。"
	m3WorkMergeAutoHelp   = "auto：审阅通过后由引擎自动合并入本会话 mission 分支；不自动合回主分支，仍受审阅门禁、写域与冲突检查。"
	m3WorkMergeScopeHelp  = "仅本会话；启动冻结后只读，更改需新建会话。"
	m3WorkMergeFrozenHelp = "只读：合并模式在启动冻结后不可更改；仅本会话，更改需新建会话。"
)

// m3WorkMergeItems 生成合并模式下拉项：manual（默认）与 auto（显式 opt-in）中文标签；未知 current
// 追加“<current>（当前值未识别）”保留项，避免控件静默变空（后端只接受 manual|auto）。
func m3WorkMergeItems(current string) []ant.SelectItem[string] {
	items := []ant.SelectItem[string]{
		{Label: m3WorkMergeManualLabel, Value: "manual"},
		{Label: m3WorkMergeAutoLabel, Value: "auto"},
	}
	if current == "" || current == "manual" || current == "auto" {
		return items
	}
	return append(items, ant.SelectItem[string]{Label: current + m3WorkMergeUnknownTail, Value: current})
}
