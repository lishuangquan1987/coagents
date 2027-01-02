package ui

import (
	"strings"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// m3ConsoleOnboardingActive 判定是否应显示“首次启动”空工作区引导。只有已识别后端
// （local / engine）且尚无任何工作区、会话，并且未处于冻结/运行/详情/待确认/角色草稿等
// 已枚举状态时成立；未知或空后端（旧调用与测试 fake）以及任何已有工作区、会话、群聊、
// 卡片或排队输入的状态一律保留既有控制台。CLI 扫描状态/角色目录/草稿文本等非工作区信息
// 在空态不展示（打开工作区后由控制台按真实投影恢复，登记残余）；不把空投影冒充 LocalEngine。
// Notice/StopBanner 允许存在，打开失败时仍留在引导页显示真实错误。
func m3ConsoleOnboardingActive(v M3View) bool {
	if v.BackendKind != "local" && v.BackendKind != "engine" {
		return false
	}
	if strings.TrimSpace(v.Workspace) != "" || v.ActiveSessionID != "" || v.ChatRunID != "" {
		return false
	}
	if len(v.WorkspaceGroups) > 0 || len(v.Sessions) > 0 || len(v.Cards) > 0 || len(v.Bubbles) > 0 || len(v.QueuedInputs) > 0 {
		return false
	}
	if v.Frozen || v.Running || v.DetailOpen || v.CardConfirm != nil || v.CardSubmitting != nil || v.RoleEdit != nil || v.RoleDelete != nil {
		return false
	}
	return true
}

// renderConsoleLocalBackendGuide 渲染 LocalEngine 只读引导（紧凑 amber callout）：
// 只读说明 + 精确 engine 启动命令 + 可选复制按钮；不自动切换/不 relaunch/不改默认后端。
// 既有工作台与首次启动引导共用同一实现，文本、顺序与回调语义只此一份。
func renderConsoleLocalBackendGuide(v M3View, actions M3Actions) {
	if v.BackendKind != "local" {
		return
	}
	cmd := m3EngineLaunchCommand(v)
	ui.Column().Style(
		style.Width(style.Fill), style.Gap(4), style.PaddingX(12), style.PaddingY(8),
		style.Background(consoleBgRaised), style.Radius(10), style.BorderWidth(1), style.BorderColor(consoleBorder),
	).Children(func() {
		ui.Row().Style(style.Gap(6), style.Align(style.Center)).Children(func() {
			ui.Box().Style(style.Width(7), style.Height(7), style.Radius(4), style.Background(consoleWarning)).Children(func() {})
			ant.Paragraph(m3LocalBackendTitle, ant.TextStrong()).Style(style.FontSize(13), style.TextColor(consoleWarning))
		})
		ant.Paragraph(m3LocalBackendCapability, ant.TextSecondary()).Style(style.FontSize(12))
		ant.Paragraph(m3LocalBackendHowTo, ant.TextSecondary()).Style(style.FontSize(12))
		if cmd != "" {
			ant.Paragraph("engine 后端启动命令：", ant.TextSecondary()).Style(style.FontSize(12))
			ant.Paragraph(cmd, ant.TextStrong()).Style(style.Font("monospace"))
		}
		if actions.CopyEngineLaunch != nil {
			ant.Button(m3LocalBackendCopyLabel, ant.Size(ant.Small), ant.OnClick(func() {
				if actions.CopyEngineLaunch != nil {
					actions.CopyEngineLaunch()
				}
			}))
		}
	})
}

// renderConsoleOnboardingBanner 是空态内的紧凑提示条（标题 + 真实错误正文）：沿用控制台 callout 的
// raised 表面与语义色点。正文显式 BreakAll，避免默认 Ant Alert 对长路径/无空格错误无法换行而横向溢出
// （最小窗口 640×560 下曾复现）；文本仍原样显示，不替换、不截断。
func renderConsoleOnboardingBanner(title, body string, accent style.Color) {
	ui.Column().Style(
		style.Width(style.Fill), style.Gap(4), style.PaddingX(12), style.PaddingY(8),
		style.Background(consoleBgRaised), style.Radius(10),
		style.BorderWidth(1), style.BorderColor(consoleBorder),
	).Children(func() {
		ui.Row().Style(style.Gap(6), style.Align(style.Center)).Children(func() {
			ui.Box().Style(style.Width(7), style.Height(7), style.Radius(4), style.Background(accent)).Children(func() {})
			ant.Paragraph(title, ant.TextStrong()).Style(style.FontSize(13), style.TextColor(accent))
		})
		ant.Paragraph(body, ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary), style.BreakAll(true))
	})
}

// renderConsoleOnboarding 渲染无工作区时的居中引导卡：一句话价值说明 + 三步协作流程
// （打开 Git 工作区 → 配置角色/实例 → 发起会话）+ 工作区目录输入 /「选择文件夹…」/
// 「打开工作区」。engine 后端显示完整三步说明；显式 -backend local 的 LocalEngine 预览后端只把第 1 步作为本窗口可执行
// 动作，第 2/3 步显式标注“需 engine 后端”并指向下方启动命令，不暗示当前窗口可配置角色或协同运行。
// LocalEngine 额外展示只读引导与精确启动命令（等宽）；错误经真实 Notice 在卡片顶部就近显示，
// 保证最小窗口 640×560 点击打开失败时首屏可见。所有业务操作只经 M3Actions 回调到 Controller，
// 不在此修改投影或发送 Engine 命令。
func renderConsoleOnboarding(repoSig *ui.Signal[string], actions M3Actions, snapshot func() M3View) {
	local := snapshot().BackendKind == "local"
	lead := "打开一个本地文件夹建立工作区，配置角色与成员，再发起会话让多个本机 CLI 智能体协同完成工作。"
	steps := []struct {
		no, title, desc string
		needsEngine     bool
	}{
		{"01", "打开 Git 工作区", "选择或输入一个 Git 仓库目录；打开后自动建立草稿会话。", false},
		{"02", "配置角色与成员", "在角色团队中新建角色，为角色添加多个本机 CLI 实例与模型。", false},
		{"03", "发起协同会话", "发送任务后各角色按工作包执行、审阅与合并，共同完成目标。", false},
	}
	if local {
		lead = "打开一个本地文件夹建立工作区，开始本地只读使用；配置角色与多 CLI 协同需改用 engine 后端（见下方启动命令）。"
		steps[1].desc = "退出本窗口后用下方命令启动 engine 后端，再新建角色并添加本机 CLI 实例与模型。"
		steps[1].needsEngine = true
		steps[2].desc = "在 engine 后端中发送任务，各角色按工作包执行、审阅与合并。"
		steps[2].needsEngine = true
	}
	ui.ScrollView().Style(style.Width(style.Fill), style.Grow(1)).Children(func() {
		ui.Column().Style(
			style.Width(style.Fill), style.MinHeight(style.Fill), style.Padding(24),
			style.Align(style.Center), style.Justify(style.Center),
		).Children(func() {
			ui.Column().Style(
				style.Width(style.Fill), style.MaxWidth(760), style.Gap(14),
				style.Padding(24), style.Background(consoleBgSurface),
				style.Radius(14), style.BorderWidth(1), style.BorderColor(consoleBorder),
			).Children(func() {
				ant.Tag("开始使用", ant.TagPrimary())
				ant.Title("从一个 Git 工作区开始", ant.H2)
				ant.Paragraph(lead, ant.TextSecondary()).Style(style.FontSize(14))
				// 打开失败的真实错误放在标题/说明之后、步骤之前：最小窗口 640×560 首屏可见，不需先滚动。
				ui.Dynamic(func() {
					v := snapshot()
					if v.StopBanner != "" {
						renderConsoleOnboardingBanner("停止未证实警告", v.StopBanner, consoleWarning)
					}
					if v.Notice != "" {
						renderConsoleOnboardingBanner("提示", v.Notice, consoleInfo)
					}
				})

				ui.Row().Style(style.Width(style.Fill), style.Gap(10), style.Wrap(true), style.Align(style.Stretch)).Children(func() {
					for _, step := range steps {
						s := step
						ui.Column().Style(
							style.Grow(1), style.MinWidth(190), style.Gap(4), style.Padding(12),
							style.Background(consoleBgRaised), style.Radius(10),
							style.BorderWidth(1), style.BorderColor(consoleBorder),
						).Children(func() {
							ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
								ant.Tag(s.no, ant.TagPrimary())
								if s.needsEngine {
									ant.Tag("需 engine 后端", ant.TagWarning())
								}
							})
							ant.Paragraph(s.title, ant.TextStrong()).Style(style.FontSize(14))
							ant.Paragraph(s.desc, ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary))
						})
					}
				})

				ui.Box().Style(style.Width(style.Fill), style.Height(1), style.Background(consoleBorder)).Children(func() {})

				ui.Column().Style(style.Width(style.Fill), style.Gap(6)).Children(func() {
					ant.Paragraph("工作区目录（Git 仓库）", ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary))
					ant.TextInput(repoSig, ant.Placeholder("Git 工作区目录")).Style(style.Width(style.Fill))
					ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
						if actions.ChooseWorkspaceFolder != nil {
							ant.Button("选择文件夹…", ant.OnClick(func() {
								path, ok := actions.ChooseWorkspaceFolder(repoSig.Peek())
								applyPickedWorkspaceFolder(repoSig, actions, path, ok)
							}))
						}
						if actions.OpenWorkspace != nil {
							ant.Button("打开工作区", ant.Primary(), ant.OnClick(func() {
								actions.OpenWorkspace(repoSig.Peek())
							}))
						}
					})
					ant.Paragraph("打开后自动创建草稿会话，可在左侧切换工作区与会话。", ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary))
				})

				ui.Dynamic(func() {
					v := snapshot()
					renderConsoleLocalBackendGuide(v, actions)
				})
			})
		})
	})
}
