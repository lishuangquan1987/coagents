package ui

import (
	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// renderConsoleTopbar 渲染 48px 深色顶栏：品牌、当前工作区短名、后端类型与运行状态。
// 只读 M3View，不触发业务命令；动态值经 snapshot（rev 依赖）刷新，不含输入控件，重建不丢焦点。
func renderConsoleTopbar(snapshot func() M3View) {
	ui.Dynamic(func() {
		v := snapshot()
		ui.Row().Style(
			style.Width(style.Fill), style.Height(48), style.PaddingX(16), style.Gap(12),
			style.Align(style.Center), style.Background(consoleBgSidebar),
			style.BorderWidth(1), style.BorderColor(consoleBorder),
		).Children(func() {
			ant.Title("Coagents", ant.H4)
			ant.Paragraph("· 智能体任务控制台", ant.TextSecondary())
			if v.Workspace != "" {
				ant.Paragraph("工作区："+m3WorkspaceName(v.Workspace), ant.TextStrong())
			}
			ui.Row().Style(style.Grow(1)).Children(func() {})
			switch v.BackendKind {
			case "engine":
				ant.Tag("Engine 后端", ant.TagPrimary())
			case "local":
				ant.Tag("本地只读")
			default:
				// BackendKind 空值只出现在旧调用/测试 fake：不得冒充真实 LocalEngine。
				ant.Tag("后端未识别")
			}
			if v.Running {
				ant.Tag("运行中", ant.TagSuccess())
			} else {
				ant.Tag("空闲")
			}
		})
	})
}
