package ui

import (
	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// R108 深色智能体任务控制台设计令牌（见 docs/superpowers/specs/2027-01-01-dark-agent-operations-console-design.md）。
// 所有入口经 applyConsoleTheme 应用；渲染代码只引用本文件令牌/helper，不散落主题 hex。
// consoleBgOverlay / consoleBorderStrong / consoleTextMuted 预留给 B/C 切片弹层、强调边与
// 占位/元信息；本轮 12px 说明与路径改用 secondary 以满足 AA 对比度，故它们暂未消费。
var (
	consoleBgCanvas      = style.Hex("#0B0E14")
	consoleBgSidebar     = style.Hex("#0E121A")
	consoleBgSurface     = style.Hex("#121722")
	consoleBgRaised      = style.Hex("#18202E")
	consoleBgOverlay     = style.Hex("#1C2535")
	consoleBorder        = style.Hex("#202838")
	consoleBorderStrong  = style.Hex("#2C3648")
	consoleTextPrimary   = style.Hex("#E8EDF5")
	consoleTextSecondary = style.Hex("#A3ADBD")
	consoleTextMuted     = style.Hex("#6F7B8F")
	consoleAccent        = style.Hex("#4C8DFF")
	consoleSuccess       = style.Hex("#37D39A")
	consoleWarning       = style.Hex("#F0B65A")
	consoleDanger        = style.Hex("#F2727F")
	consoleInfo          = style.Hex("#58B7FF")
)

// consoleAntToken 集中定义深色任务控制台主题：控件颜色仍由 ant 从 ui.Theme 派生（遵守主题单一真源），
// 仅在此调整 AntToken 的暗色语义色与紧凑度量，不在各渲染函数中写主题颜色。
func consoleAntToken() *ant.AntToken {
	t := ant.Dark(ant.WithPrimary(consoleAccent), ant.WithFontSize(13), ant.WithRadius(8), ant.WithDensity(ant.Compact))
	t.BgLayout = consoleBgCanvas
	t.BgContainer = consoleBgSurface
	t.Border = consoleBorder
	t.Text = consoleTextPrimary
	t.TextSecondary = consoleTextSecondary
	t.Success = consoleSuccess
	t.Warning = consoleWarning
	t.Error = consoleDanger
	t.Info = consoleInfo
	return t
}

func applyConsoleTheme() { ant.Apply(consoleAntToken()) }

// consoleCard 是控制台统一面板：紧凑内边距、暗色 surface、细描边。业务标题/内容仍由调用方提供，
// 不改变卡片内可见事实与动作；opts 追加在默认紧凑档之后，便于需要时覆盖。
func consoleCard(title string, body func(), opts ...ant.CardOption) ui.Element {
	all := make([]ant.CardOption, 0, len(opts)+1)
	all = append(all, ant.CardSize(ant.Small))
	all = append(all, opts...)
	return ant.Card(title, body, all...).Style(
		style.Background(consoleBgSurface),
		style.Radius(10),
		style.BorderWidth(1),
		style.BorderColor(consoleBorder),
	)
}

// consoleField 是规则表单的字段单元：小号次要标签在上、控件在下并占满该字段宽度，
// 避免窄窗下标签被挤成单字竖排。只做布局，不承载输入状态。
func consoleField(label string, width float32, control func()) {
	ui.Column().Style(style.Width(width), style.Gap(4)).Children(func() {
		// 12px 标签用 secondary（on surface 7.9:1），不用 muted（4.19:1，低于 AA 正文）。
		ant.Paragraph(label, ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary))
		control()
	})
}
