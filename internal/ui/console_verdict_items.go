package ui

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// m3ConsoleVerdictItemsConsistent 判断逐条 AC 判定/证据是否与权威总体结论和 AC 名单一致：
// 正常 pass/fail（非 anomalous）；条目数与清洗后的 AC 名单相同且名单本身无重复；每项 AC 属于名单、
// 不重复、证据去空白后非空；pass 时全部通过，fail 时至少一项未通过。Engine 只在 ValidateVerdict
// 通过后写这份数据，任何缺失/矛盾都必须 fail-closed 当作状态异常，绝不展示假的通过明细。
func m3ConsoleVerdictItemsConsistent(v M3View) bool {
	overall, anomalous := m3ConsoleVerdictClassification(v)
	if anomalous || (overall != "pass" && overall != "fail") {
		return false
	}
	if len(v.FinalVerdictItems) == 0 {
		return false
	}
	acs := m3ConsoleVerdictACs(v.FinalVerdictACs)
	if len(acs) == 0 || len(v.FinalVerdictItems) != len(acs) {
		return false
	}
	allowed := make(map[string]bool, len(acs))
	for _, ac := range acs {
		if allowed[ac] {
			// 名单里出现重复 AC：条目数无法与唯一集合对应，不能按“一致”展示。
			return false
		}
		allowed[ac] = true
	}
	seen := make(map[string]bool, len(v.FinalVerdictItems))
	anyFail := false
	for _, it := range v.FinalVerdictItems {
		ac := strings.TrimSpace(it.AC)
		if ac == "" || !allowed[ac] || seen[ac] {
			return false
		}
		seen[ac] = true
		if strings.TrimSpace(it.Evidence) == "" {
			return false
		}
		if !it.Pass {
			anyFail = true
		}
	}
	if overall == "pass" {
		return !anyFail
	}
	return anyFail
}

// renderConsoleVerdictItems 在终验卡之后渲染独立「逐条 AC 验收」只读卡；没有逐条明细（旧数据/
// C4 投影）时不渲染，保持既有外观。明细与总体结论/AC 名单/证据不一致时只显示异常警示，不展示
// 通过/未通过标签或证据原文，避免把矛盾数据展示成可信判定。无回调/命令。
func renderConsoleVerdictItems(v M3View) {
	if len(v.FinalVerdictItems) == 0 {
		return
	}
	if !m3ConsoleVerdictItemsConsistent(v) {
		consoleCard("逐条 AC 验收", func() {
			ant.Paragraph("逐条 AC 结果：状态异常（明细与总体结论/AC 名单/证据不一致，未展示逐条判定）", ant.TextWarning()).
				Style(style.FontSize(12), style.TextColor(consoleWarning), style.BreakAll(true), style.MaxWidth(style.Fill))
		})
		return
	}
	items := v.FinalVerdictItems
	consoleCard("逐条 AC 验收", func() {
		ui.Column().Style(style.Width(style.Fill), style.Gap(8)).Children(func() {
			ant.Paragraph(fmt.Sprintf("逐条 AC 结果：共 %d 条（判定与证据原文来自权威 verdict.json）", len(items)), ant.TextSecondary()).
				Style(style.FontSize(12), style.TextColor(consoleTextSecondary), style.BreakAll(true), style.MaxWidth(style.Fill))
			// 证据可能很长：限制卡片内滚动高度，避免把整页拉得过长；不截断原文。
			ui.ScrollView().Style(style.Width(style.Fill), style.MaxHeight(320)).Children(func() {
				ui.Column().Style(style.Width(style.Fill), style.Gap(10)).Children(func() {
					for _, it := range items {
						ac := strings.TrimSpace(it.AC)
						ui.Column().Style(style.Width(style.Fill), style.Gap(3)).Children(func() {
							ui.Row().Style(style.Gap(8), style.Align(style.Center), style.Wrap(true)).Children(func() {
								ant.Tag(ac, ant.TagPrimary())
								if it.Pass {
									ant.Tag("通过", ant.TagSuccess())
								} else {
									ant.Tag("未通过", ant.TagError())
								}
							})
							ant.Paragraph("证据："+strings.TrimSpace(it.Evidence), ant.TextSecondary()).
								Style(style.FontSize(12), style.TextColor(consoleTextSecondary), style.BreakAll(true), style.MaxWidth(style.Fill))
						})
					}
				})
			})
		})
	})
}
