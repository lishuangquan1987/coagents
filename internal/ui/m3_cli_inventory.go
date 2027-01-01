package ui

import (
	"fmt"
	"strings"

	"coagents/internal/agent"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// m3CLIInventoryCounts 按当前发现投影统计已登记实例数及其中真实 available 的实例数；
// 其余状态（含空值/未知）一律不计为可用。
func m3CLIInventoryCounts(instances []DriverInstance) (registered, available int) {
	for _, inst := range instances {
		if inst.Status == agent.AgentAvailable {
			available++
		}
	}
	return len(instances), available
}

// m3CLIInventoryLabel 返回实例名称：Label 为空时回退 ID，两者都为空才标“未命名实例”。
func m3CLIInventoryLabel(inst DriverInstance) string {
	if label := strings.TrimSpace(inst.Label); label != "" {
		return label
	}
	if id := strings.TrimSpace(inst.ID); id != "" {
		return id
	}
	return "未命名实例"
}

// m3CLIInventoryField 返回字段的展示值：空值只陈述“未提供”，不补造版本、路径或标识。
func m3CLIInventoryField(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "未提供"
	}
	return value
}

// m3CLIInventoryStatusLabel 把发现层状态映射为中文标签；未知/空状态如实回退，不推断为可用。
func m3CLIInventoryStatusLabel(status agent.AgentStatus) string {
	switch status {
	case agent.AgentAvailable:
		return "可用"
	case agent.AgentBroken:
		return "不可用"
	case agent.AgentPendingDriver:
		return "待驱动"
	case agent.AgentUninstalled:
		return "未安装"
	case "":
		return "状态未知"
	default:
		return "未知状态（" + string(status) + "）"
	}
}

// m3CLIInventoryStatusTag 给真实状态配语义色；未知/未安装只提示，不伪装成可用或损坏。
func m3CLIInventoryStatusTag(status agent.AgentStatus) ant.TagOption {
	switch status {
	case agent.AgentAvailable:
		return ant.TagSuccess()
	case agent.AgentBroken:
		return ant.TagError()
	default:
		return ant.TagWarning()
	}
}

// m3CLIInventoryIdentityLine 展示实例 ID、厂商与驱动 ID；缺失字段按“未提供”回退。
func m3CLIInventoryIdentityLine(inst DriverInstance) string {
	return "实例 ID：" + m3CLIInventoryField(inst.ID) +
		" · 厂商：" + m3CLIInventoryField(inst.Vendor) +
		" · 驱动：" + m3CLIInventoryField(inst.DriverID)
}

// m3CLIInventoryVersionPathLine 展示版本与路径；空值不回退到命令行或推测值。
func m3CLIInventoryVersionPathLine(inst DriverInstance) string {
	return "版本：" + m3CLIInventoryField(inst.Version) +
		" · 路径：" + m3CLIInventoryField(inst.Path)
}

// m3CLIInventoryReasonLine 展示不可用原因；可用实例的 StatusReason 只作说明；不可用却无原因时明确“未提供”。
func m3CLIInventoryReasonLine(inst DriverInstance) string {
	reason := strings.TrimSpace(inst.StatusReason)
	if reason == "" {
		if inst.Status == agent.AgentAvailable {
			return ""
		}
		return "原因：未提供"
	}
	if inst.Status == agent.AgentAvailable {
		return "说明：" + reason
	}
	return "原因：" + reason
}

// m3CLIInventoryDiscoveryLine 汇总扫描中/已跳过/错误/无扫描状态等真实发现层状态；
// 不改写原文、不把无状态记录说成已扫描。
func m3CLIInventoryDiscoveryLine(v M3View) string {
	parts := make([]string, 0, 4)
	if v.DiscoveryScanning {
		parts = append(parts, "扫描中")
	}
	if v.DiscoverySkipped {
		parts = append(parts, "已跳过本批扫描")
	}
	if status := strings.TrimSpace(v.DiscoveryStatus); status != "" {
		parts = append(parts, status)
	}
	if errText := strings.TrimSpace(v.DiscoveryError); errText != "" {
		parts = append(parts, "扫描错误："+errText)
	}
	if len(parts) == 0 {
		parts = append(parts, "尚无扫描状态记录（仅展示当前投影）")
	}
	return "发现状态：" + strings.Join(parts, "；")
}

// renderM3CLIInventory 渲染默认 M3 的全局只读“本机 Agent CLI”总览：列出发现层全部已登记实例
// （含不可用）及真实扫描状态；不提供按钮、不发命令、不触发探测，也不改写投影。
func renderM3CLIInventory(v M3View) {
	registered, available := m3CLIInventoryCounts(v.DiscoveryInstances)
	consoleCard("本机 Agent CLI", func() {
		ui.Column().Style(style.Gap(6), style.Width(style.Fill)).Children(func() {
			ant.Paragraph(fmt.Sprintf("已登记 %d 个实例，可用 %d 个。清单来自当前发现投影；只有状态为可用的实例才具备被会话或角色成员选用的资格；本卡不伪造可用性、不触发探测。", registered, available), ant.TextStrong())
			if v.DiscoveryError != "" {
				ant.Paragraph(m3CLIInventoryDiscoveryLine(v), ant.TextWarning())
			} else {
				ant.Paragraph(m3CLIInventoryDiscoveryLine(v), ant.TextSecondary())
			}
			if registered == 0 {
				ant.Paragraph("暂无已登记实例（0 个可用）。可由 Coagents 的发现扫描或显式入口登记本机 CLI；本卡只展示当前发现投影，不代表本机全部已安装 CLI。", ant.TextSecondary())
				return
			}
			ant.Paragraph("以下列出全部已登记实例（含不可用）；原因、版本、路径为空时如实标注“未提供”。", ant.TextSecondary())
			for _, inst := range v.DiscoveryInstances {
				inst := inst
				ui.Column().Style(
					style.Gap(2), style.Width(style.Fill), style.PaddingX(10), style.PaddingY(6),
					style.Background(consoleBgRaised), style.Radius(8), style.BorderWidth(1), style.BorderColor(consoleBorder),
				).Children(func() {
					ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
						ant.Paragraph(m3CLIInventoryLabel(inst), ant.TextStrong())
						ant.Tag(m3CLIInventoryStatusLabel(inst.Status), m3CLIInventoryStatusTag(inst.Status))
					})
					ant.Paragraph(m3CLIInventoryIdentityLine(inst), ant.TextSecondary())
					ant.Paragraph(m3CLIInventoryVersionPathLine(inst), ant.TextSecondary())
					if line := m3CLIInventoryReasonLine(inst); line != "" {
						if inst.Status == agent.AgentAvailable {
							ant.Paragraph(line, ant.TextSecondary())
						} else {
							ant.Paragraph(line, ant.TextWarning())
						}
					}
				})
			}
		})
	})
}
