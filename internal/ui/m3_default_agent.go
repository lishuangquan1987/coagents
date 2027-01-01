package ui

import (
	"fmt"
	"strings"

	"coagents/internal/agent"

	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// m3DefaultAgentFollowLabel 是默认实例下拉中“跟随默认”的显示文案（值恒为空串）。
const m3DefaultAgentFollowLabel = "跟随默认（默认角色首成员）"

// m3DefaultAgentInstanceOptions 生成默认 agent/实例下拉项：首项为空值“跟随默认”，其后仅列
// available 实例；若当前 draft 已指定的实例不可用或未登记，则保留一个带真实状态/原因的“当前值”
// 项，避免控件静默变空或自动换入口（是否合法仍由启动预检裁决）。
func m3DefaultAgentInstanceOptions(instances []DriverInstance, current string) []ant.SelectItem[string] {
	items := []ant.SelectItem[string]{{Label: m3DefaultAgentFollowLabel, Value: ""}}
	items = append(items, m3RoleInstanceOptions(instances)...)
	if current == "" {
		return items
	}
	for _, item := range items {
		if item.Value == current {
			return items
		}
	}
	label := current + "（当前值未登记）"
	if inst := findDriverInstance(instances, current); inst != nil {
		label = current + "（当前值不可用：" + string(inst.Status)
		if reason := strings.TrimSpace(inst.StatusReason); reason != "" {
			label += "：" + reason
		}
		label += "）"
	}
	return append(items, ant.SelectItem[string]{Label: label, Value: current})
}

// m3DefaultAgentHasAvailable 报告当前发现投影里是否存在可选实例。
func m3DefaultAgentHasAvailable(instances []DriverInstance) bool {
	for _, inst := range instances {
		if inst.Status == agent.AgentAvailable {
			return true
		}
	}
	return false
}

// m3DefaultAgentUnavailableText 描述默认实例下拉无 available 可选项时的真实原因。
func m3DefaultAgentUnavailableText(instances []DriverInstance) string {
	if len(instances) == 0 {
		return "当前没有已登记实例，无法选择默认 agent；请先在本机 Agent CLI 中重新扫描或添加可用入口。"
	}
	parts := make([]string, 0, len(instances))
	for _, inst := range instances {
		desc := inst.ID + "（" + string(inst.Status)
		if reason := strings.TrimSpace(inst.StatusReason); reason != "" {
			desc += "：" + reason
		}
		parts = append(parts, desc+"）")
	}
	return "当前没有 available 实例，默认 agent 暂不可选（不会自动换入口）；已登记实例真实状态：" + strings.Join(parts, "；")
}

// m3DefaultAgentCurrentUnavailableText 在已有显式默认实例不可用/未登记时给出真实提示；可用或未选时为空。
func m3DefaultAgentCurrentUnavailableText(instances []DriverInstance, current string) string {
	if current == "" {
		return ""
	}
	inst := findDriverInstance(instances, current)
	if inst == nil {
		return fmt.Sprintf("当前默认实例 %q 未登记，启动前请改选可用实例；不会自动换入口。", current)
	}
	if inst.Status == agent.AgentAvailable {
		return ""
	}
	reason := ""
	if trimmed := strings.TrimSpace(inst.StatusReason); trimmed != "" {
		reason = "：" + trimmed
	}
	return fmt.Sprintf("当前默认实例 %s 不可用（%s%s），启动前请改选可用实例；不会自动换入口。", current, inst.Status, reason)
}

// m3SessionSelectorSignature 是“会话规则与选择器”动态区的重绘签名：显式覆盖角色、合并模式、
// 主分支合回模式、模型、默认实例与发现实例状态/模型目录变化都要重建控件，避免下拉值与真实投影脱节。
func m3SessionSelectorSignature(v M3View) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%t|%s|%s|%s|%s|%s|%s|%s", v.ActiveSessionID, v.CanEditSelectors, v.WorkMerge, v.MainMerge, v.DefaultRole, v.Model, v.DriverID, v.DefaultInstanceID, strings.Join(v.RoleOptions, "\x01"))
	for _, inst := range v.DiscoveryInstances {
		fmt.Fprintf(&b, "\x00%s|%s|%s|%s|%t", inst.ID, inst.Label, inst.Status, inst.StatusReason, inst.Caps.ModelOverride)
		for _, m := range inst.Models {
			b.WriteString("\x02" + m.ID + "|" + m.Name)
		}
	}
	return b.String()
}
