package ui

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// D1 群聊优先布局的面板标识。面板只是 UI 本地显示状态，不写会话草稿、不发 Engine 命令。
const (
	m3GroupPanelChat     = "chat"
	m3GroupPanelSettings = "settings"
	m3GroupPanelRoles    = "roles"
)

// m3GroupSelectorSignals 是设置面板中会话规则选择器复用的控件信号；与旧布局同一组语义，
// C7 的拒绝回同步/回滚重同步逻辑在 renderM3GroupSelectorCard 中保持一致。
type m3GroupSelectorSignals struct {
	roleSig         *ui.Signal[string]
	modelSig        *ui.Signal[string]
	instanceSig     *ui.Signal[string]
	workMergeSig    *ui.Signal[string]
	mainMergeSig    *ui.Signal[string]
	selectorRebuild *ui.Signal[int]
}

func newM3GroupSelectorSignals(initial M3View) *m3GroupSelectorSignals {
	return &m3GroupSelectorSignals{
		roleSig:         ui.NewSignal(initial.DefaultRole),
		modelSig:        ui.NewSignal(initial.Model),
		instanceSig:     ui.NewSignal(initial.DefaultInstanceID),
		workMergeSig:    ui.NewSignal(initial.WorkMerge),
		mainMergeSig:    ui.NewSignal(initial.MainMerge),
		selectorRebuild: ui.NewSignal(0),
	}
}

// m3RoleActivitySignals 是群聊「角色动态」的 UI-only 折叠状态：默认展开（呈现不变）；用户只收起某个
// 多成员角色的逐成员行/其它活动以给群聊首屏腾空间。epoch 仅用于点击后立即触发聊天区 DynamicOn 重绘，
// 状态不进入投影/命令/持久化，也不随投影刷新重建：只要根控件树存活（切会话、面板往返、rev tick）就
// 按 roleID 保持折叠；仅根控件树重建（重新进入/重建界面）时复原为展开。角色临时变为单成员或加载失败
// 时不显示折叠控件，但保留的折叠标记会在它恢复为多成员时继续生效。
type m3RoleActivitySignals struct {
	collapsed map[string]bool
	epoch     *ui.Signal[uint64]
}

func newM3RoleActivitySignals() *m3RoleActivitySignals {
	return &m3RoleActivitySignals{collapsed: map[string]bool{}, epoch: ui.NewSignal[uint64](0)}
}

// toggle 切换指定角色的折叠展示并递增重绘代次；只改本地 UI 状态，零命令、不改草稿/投影。
func (s *m3RoleActivitySignals) toggle(roleID string) {
	if s == nil || roleID == "" {
		return
	}
	if s.collapsed == nil {
		s.collapsed = map[string]bool{}
	}
	s.collapsed[roleID] = !s.collapsed[roleID]
	if s.epoch != nil {
		s.epoch.Update(func(n uint64) uint64 { return n + 1 })
	}
}

// renderM3GroupRoot 渲染 D1 群聊优先布局：左侧按既有工作区分组展示项目→会话，右侧默认是群聊；
// 其余设置收进顶栏「设置」，角色增删改查/成员配置由底部「角色」坞进入。面板切换仅是本地信号，
// 不改变既有 M3Controller/M1/Engine/workbench 命令、草稿、冻结与权限语义；旧 renderM3Root 保留为
// 旧布局兼容/回归入口，生产与预览使用本入口。
func renderM3GroupRoot(initial M3View, controller *M3Controller, actions M3Actions, rev *ui.Signal[int]) {
	repoSig := ui.NewSignal(initial.Workspace)
	promptSig := ui.NewSignal(initial.DraftInput)
	filterSig := ui.NewSignal("all")
	tabSig := ui.NewSignal(consoleTabChat)
	panelSig := ui.NewSignal(m3GroupPanelChat)
	cardSigs := newM3CardSignals()
	roleSigs := newM3RoleTeamSignals()
	actSigs := newM3RoleActivitySignals()
	selSigs := newM3GroupSelectorSignals(initial)

	snapshot := func() M3View {
		if rev != nil {
			_ = rev.Get()
		}
		if controller != nil {
			return controller.View()
		}
		return initial
	}

	openRoles := func(roleID string) {
		roleSigs.clearRestoreConfirm()
		panelSig.Set(m3GroupPanelRoles)
		if roleID != "" && actions.OpenRoleEditor != nil {
			roleSigs.requestScroll(roleSigs.effectiveScrollTarget(roleID))
			actions.OpenRoleEditor(roleID)
		}
	}
	// 角色行/新建/恢复按钮在回调时通过该最新视图读取器计算有效重滚目标（闭包里的 v 可能旧一帧）。
	roleSigs.view = snapshot

	ui.Column().Style(style.Width(style.Fill), style.Height(style.Fill), style.Background(consoleBgCanvas), style.Gap(0)).Children(func() {
		renderM3GroupTopbar(snapshot, panelSig)
		ui.DynamicOn(func() string {
			if m3ConsoleOnboardingActive(snapshot()) {
				return "onboarding"
			}
			return "console"
		}, func(key string) {
			if key == "onboarding" {
				renderConsoleOnboarding(repoSig, actions, snapshot)
				return
			}
			ui.Row().Style(style.Padding(12), style.Gap(12), style.Width(style.Fill), style.Grow(1)).Children(func() {
				renderM3GroupProjectSidebar(actions, snapshot)
				ui.Column().Style(style.Grow(1), style.Height(style.Fill), style.Gap(8)).Children(func() {
					ui.DynamicOn(func() string { return panelSig.Get() }, func(key string) {
						switch key {
						case m3GroupPanelSettings:
							renderM3GroupSettingsPanel(snapshot, actions, controller, repoSig, selSigs, panelSig)
						case m3GroupPanelRoles:
							renderM3GroupRolesPanel(snapshot, actions, roleSigs, panelSig)
						default:
							renderM3GroupChatWorkspace(snapshot, actions, cardSigs, tabSig, filterSig, openRoles, actSigs)
						}
					})
					renderM3GroupRoleDock(snapshot, actions, roleSigs, panelSig)
					renderConsoleComposer(initial, snapshot, actions, promptSig)
				})
			})
		})
	})
}

// renderM3GroupTopbar 沿用 48px 深色顶栏与既有后端/运行标签，增加本地「群聊」「设置」面板按钮；
// 「设置」只切换本地面板，不触发任何业务命令。顶栏 Row 与面板按钮保持静态/按面板键 DynamicOn：
// 400ms rev tick 只更新工作区/标签文字，不替换 ant.Button 节点（否则按下跨 tick 会丢点击；R120 真窗发现）。
func renderM3GroupTopbar(snapshot func() M3View, panelSig *ui.Signal[string]) {
	ui.Row().Style(
		style.Width(style.Fill), style.Height(48), style.PaddingX(16), style.Gap(12),
		style.Align(style.Center), style.Background(consoleBgSidebar),
		style.BorderWidth(1), style.BorderColor(consoleBorder),
	).Children(func() {
		ant.Title("Coagents", ant.H4)
		ant.Paragraph("· 智能体任务控制台", ant.TextSecondary())
		ui.Dynamic(func() {
			v := snapshot()
			if v.Workspace != "" {
				ant.Paragraph("项目："+m3WorkspaceName(v.Workspace), ant.TextStrong())
			}
		})
		ui.Row().Style(style.Grow(1)).Children(func() {})
		// 仅 onboarding/console 状态或面板切换时重建按钮；周期 tick 不改 key，按钮节点保持稳定。
		ui.DynamicOn(func() string {
			v := snapshot()
			return fmt.Sprintf("%t|%s", m3ConsoleOnboardingActive(v), panelSig.Get())
		}, func(string) {
			v := snapshot()
			if m3ConsoleOnboardingActive(v) {
				return
			}
			// 面板键已由 DynamicOn 的 key 观察；回调体里用 Peek 读取当前值，避免在组件体写 Get 的告警。
			active := panelSig.Peek()
			if active == m3GroupPanelChat {
				ant.Button("群聊", ant.Primary(), ant.OnClick(func() { panelSig.Set(m3GroupPanelChat) }))
			} else {
				ant.Button("群聊", ant.OnClick(func() { panelSig.Set(m3GroupPanelChat) }))
			}
			if active == m3GroupPanelSettings {
				ant.Button("设置", ant.Primary(), ant.OnClick(func() { panelSig.Set(m3GroupPanelSettings) }))
			} else {
				ant.Button("设置", ant.OnClick(func() { panelSig.Set(m3GroupPanelSettings) }))
			}
		})
		ui.Dynamic(func() {
			v := snapshot()
			switch v.BackendKind {
			case "engine":
				ant.Tag("Engine 后端", ant.TagPrimary())
			case "local":
				ant.Tag("本地只读")
			default:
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

// renderM3GroupProjectSidebar 渲染左侧「项目」栏：只读既有 WorkspaceGroups（工作区=当前真实项目分组，
// 不新增后端 Project 实体），保留既有 WorkspaceGroup 的会话切换与新建会话回调。工作区打开入口
// 收进顶部「设置」，侧栏默认只展示项目及其会话，贴近群聊草图。
func renderM3GroupProjectSidebar(actions M3Actions, snapshot func() M3View) {
	ui.Column().Style(
		style.Width(280), style.Height(style.Fill), style.Gap(10), style.Padding(12),
		style.Background(consoleBgSidebar), style.Radius(10), style.BorderWidth(1), style.BorderColor(consoleBorder),
	).Children(func() {
		ant.Title("项目", ant.H4)
		ant.Paragraph("按工作区归组；选择会话进入群聊。", ant.TextSecondary()).Style(style.FontSize(12))
		ui.ScrollView().Style(style.Width(style.Fill), style.Grow(1)).Children(func() {
			ui.Column().Style(style.Width(style.Fill), style.Gap(8)).Children(func() {
				ui.DynamicOn(func() string { return m3WorkspaceSidebarKey(snapshot()) }, func(string) {
					v := snapshot()
					if len(v.WorkspaceGroups) == 0 {
						ant.Paragraph("尚未打开项目。请在顶部「设置」中打开工作区。", ant.TextSecondary())
						return
					}
					for _, group := range v.WorkspaceGroups {
						renderM3WorkspaceGroup(v.ActiveSessionID, group, actions)
					}
				})
			})
		})
		ant.Paragraph("打开/切换工作区：顶部「设置」", ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextMuted))
	})
}

// renderM3GroupPanelHeader 是设置/角色面板共用的标题与返回群聊操作。
func renderM3GroupPanelHeader(title, desc string, panelSig *ui.Signal[string]) {
	ui.Column().Style(style.Width(style.Fill), style.Gap(4)).Children(func() {
		ui.Row().Style(style.Width(style.Fill), style.Gap(8), style.Align(style.Center)).Children(func() {
			ant.Title(title, ant.H3)
			ui.Row().Style(style.Grow(1)).Children(func() {})
			ant.Button("返回群聊", ant.OnClick(func() { panelSig.Set(m3GroupPanelChat) }))
		})
		ant.Paragraph(desc, ant.TextSecondary()).Style(style.FontSize(12))
	})
}

// renderM3GroupRoleDock 渲染底部输入框上方的角色行：只读展示每个角色及其真实成员数，点击角色
// 或「管理角色」打开角色面板（增删改查/成员与实例编辑复用既有 renderM3RoleTeams）。
// 点击具体角色还会打开其编辑草稿；roleSigs.requestScroll 记录目标并响应式递增 UI-only 代次，
// 让编辑卡挂载时滚入视口（下方角色、甚至已打开的同角色重击都能立即可见）。
func renderM3GroupRoleDock(snapshot func() M3View, actions M3Actions, roleSigs *m3RoleTeamSignals, panelSig *ui.Signal[string]) {
	ui.DynamicOn(func() string { return m3GroupRoleDockSignature(snapshot()) }, func(string) {
		v := snapshot()
		ui.Column().Style(
			style.Width(style.Fill), style.PaddingX(6), style.PaddingY(4), style.Gap(4),
			style.Background(consoleBgSurface), style.Radius(8), style.BorderWidth(1), style.BorderColor(consoleBorder),
		).Children(func() {
			ui.Row().Style(style.Width(style.Fill), style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
				ant.Paragraph("角色", ant.TextStrong()).Style(style.FontSize(12))
				if len(v.RoleTemplates) == 0 {
					ant.Paragraph("暂无已加载的角色模板", ant.TextSecondary()).Style(style.FontSize(12))
				}
				for _, rt := range v.RoleTemplates {
					t := rt
					label := fmt.Sprintf("%s（%d 个成员）", m3GroupRoleNameOf(t), len(t.Members))
					if strings.TrimSpace(t.Error) != "" {
						// 模板加载失败时成员数是未知而非 0：不把 0 当真实成员数展示。
						label = fmt.Sprintf("%s（加载失败）", m3GroupRoleNameOf(t))
					} else if !t.Enabled {
						label += " · 已停用"
					}
					ant.Button(label, ant.Size(ant.Small), ant.OnClick(func() {
						roleSigs.clearRestoreConfirm()
						panelSig.Set(m3GroupPanelRoles)
						if actions.OpenRoleEditor != nil {
							roleSigs.requestScroll(roleSigs.effectiveScrollTarget(t.ID))
							actions.OpenRoleEditor(t.ID)
						}
					}))
				}
				ui.Row().Style(style.Grow(1)).Children(func() {})
				ant.Button("管理角色", ant.ButtonText(), ant.Size(ant.Small), ant.OnClick(func() {
					panelSig.Set(m3GroupPanelRoles)
				}))
			})
		})
	})
}

func m3GroupRoleDockSignature(v M3View) string {
	var b strings.Builder
	for _, rt := range v.RoleTemplates {
		fmt.Fprintf(&b, "%s|%s|%q|%t|%d;", rt.ID, rt.Name, rt.Error, rt.Enabled, len(rt.Members))
	}
	return b.String()
}

// renderM3GroupRolesPanel 渲染角色面板：角色 CRUD、成员与 agent/模型配置全部复用既有角色团队
// 组件与信号，保存/删除仍走既有 controller 草稿及局部命令，不在布局层发明任何命令。
func renderM3GroupRolesPanel(snapshot func() M3View, actions M3Actions, roleSigs *m3RoleTeamSignals, panelSig *ui.Signal[string]) {
	ui.Column().Style(style.Grow(1), style.Width(style.Fill), style.Gap(8)).Children(func() {
		renderM3GroupPanelHeader("角色", "角色的增删改查、成员与 agent/模型配置都集中在这里；模板保存只影响后续新建会话，不改已冻结会话与旧 run。", panelSig)
		// 保存/删除/恢复等角色拒绝由 controller 写入全局 Notice；角色面板必须与设置/群聊一样显示真实错误，
		// 否则默认布局下失败会静默。
		ui.Dynamic(func() {
			v := snapshot()
			if v.StopBanner != "" {
				ant.Alert("停止未证实警告", ant.AlertType(ant.StatusWarning), ant.AlertDescription(v.StopBanner))
			}
			if v.Notice != "" {
				ant.Alert("提示", ant.AlertType(ant.StatusInfo), ant.AlertDescription(v.Notice))
			}
		})
		ui.ScrollView().Style(style.Width(style.Fill), style.Grow(1), style.Gap(8)).Children(func() {
			ui.Column().Style(style.Width(style.Fill), style.Gap(8)).Children(func() {
				ui.DynamicOn(func() string { return m3RoleTeamsRenderSignature(snapshot(), roleSigs) }, func(string) {
					renderM3RoleTeams(snapshot(), actions, roleSigs)
				})
			})
		})
	})
}

// renderM3GroupSettingsPanel 渲染顶部「设置」面板：本地后端只读引导、工作区打开/切换、会话规则与
// 选择器（与 C7 相同的信号/回调/回同步逻辑）、本机 Agent CLI 总览。角色与成员不在设置中，移入「角色」。
func renderM3GroupSettingsPanel(snapshot func() M3View, actions M3Actions, controller *M3Controller, repoSig *ui.Signal[string], selSigs *m3GroupSelectorSignals, panelSig *ui.Signal[string]) {
	ui.Column().Style(style.Grow(1), style.Width(style.Fill), style.Gap(8)).Children(func() {
		renderM3GroupPanelHeader("设置", "这里收纳其余设置：工作区、会话规则与选择器、本机 Agent CLI；角色与成员在群聊底部「角色」中管理。", panelSig)
		ui.Dynamic(func() {
			v := snapshot()
			if v.StopBanner != "" {
				ant.Alert("停止未证实警告", ant.AlertType(ant.StatusWarning), ant.AlertDescription(v.StopBanner))
			}
			if v.Notice != "" {
				ant.Alert("提示", ant.AlertType(ant.StatusInfo), ant.AlertDescription(v.Notice))
			}
		})
		ui.ScrollView().Style(style.Width(style.Fill), style.Grow(1), style.Gap(8)).Children(func() {
			ui.Column().Style(style.Width(style.Fill), style.Gap(8)).Children(func() {
				ui.Dynamic(func() {
					renderConsoleLocalBackendGuide(snapshot(), actions)
				})
				consoleCard("工作区", func() {
					ui.Column().Style(style.Width(style.Fill), style.Gap(6)).Children(func() {
						ant.Paragraph("打开或切换工作区（项目）；仅打开真实 Git 工作区，不自动 git init。", ant.TextSecondary()).Style(style.FontSize(12))
						ui.Row().Style(style.Width(style.Fill), style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
							ant.TextInput(repoSig, ant.Placeholder("Git 工作区目录")).Style(style.Grow(1), style.MinWidth(220))
							if actions.ChooseWorkspaceFolder != nil {
								ant.Button("选择文件夹…", ant.OnClick(func() {
									path, ok := actions.ChooseWorkspaceFolder(repoSig.Peek())
									applyPickedWorkspaceFolder(repoSig, actions, path, ok)
								}))
							}
							ant.Button("打开工作区", ant.Primary(), ant.OnClick(func() {
								if actions.OpenWorkspace != nil {
									actions.OpenWorkspace(repoSig.Peek())
								}
							}))
						})
						ui.Dynamic(func() {
							v := snapshot()
							if v.Workspace == "" {
								return
							}
							ant.Paragraph("当前工作区："+v.Workspace, ant.TextSecondary()).Style(style.FontSize(12))
						})
					})
				})
				renderM3GroupSelectorCard(snapshot, actions, controller, selSigs)
				ui.Dynamic(func() {
					renderM3CLIInventory(snapshot())
				})
			})
		})
	})
}

// renderM3GroupSelectorCard 与旧布局共用同一「会话规则与选择器」卡内容；C7 的拒绝/回滚/控制器清空
// 模型后按 controller.View() 回同步并递增 selectorRebuild 的行为原样保留，不新增命令或信号语义。
func renderM3GroupSelectorCard(snapshot func() M3View, actions M3Actions, controller *M3Controller, sigs *m3GroupSelectorSignals) {
	ui.DynamicOn(func() string {
		v := snapshot()
		return fmt.Sprintf("%s|%d", m3SessionSelectorSignature(v), sigs.selectorRebuild.Get())
	}, func(string) {
		v := snapshot()
		if sigs.roleSig.Peek() != v.DefaultRole {
			sigs.roleSig.Set(v.DefaultRole)
		}
		if sigs.modelSig.Peek() != v.Model {
			sigs.modelSig.Set(v.Model)
		}
		if sigs.instanceSig.Peek() != v.DefaultInstanceID {
			sigs.instanceSig.Set(v.DefaultInstanceID)
		}
		if sigs.workMergeSig.Peek() != v.WorkMerge {
			sigs.workMergeSig.Set(v.WorkMerge)
		}
		if sigs.mainMergeSig.Peek() != v.MainMerge {
			sigs.mainMergeSig.Set(v.MainMerge)
		}
		roleOpts := append([]string(nil), v.RoleOptions...)
		if len(roleOpts) == 0 {
			roleOpts = []string{v.DefaultRole}
		}
		consoleCard("会话规则与选择器", func() {
			ui.Column().Style(style.Width(style.Fill), style.Gap(8)).Children(func() {
				ui.Row().Style(style.Width(style.Fill), style.Gap(16), style.Wrap(true)).Children(func() {
					consoleField("默认角色", 160, func() {
						ant.Select(sigs.roleSig, roleOpts, ant.Disabled(!v.CanEditSelectors), ant.OnChange(func() {
							if actions.SelectRole != nil {
								actions.SelectRole(sigs.roleSig.Peek())
							}
							if controller != nil {
								sigs.roleSig.Set(controller.View().DefaultRole)
								sigs.selectorRebuild.Update(func(n int) int { return n + 1 })
							}
						})).Style(style.Width(style.Fill))
					})
					consoleField("模型", 280, func() {
						ant.TextInput(sigs.modelSig, ant.Placeholder("留空跟随 CLI 默认"), ant.Disabled(!v.CanEditSelectors), ant.OnChange(func() {
							if actions.SelectModel != nil {
								actions.SelectModel(sigs.modelSig.Peek())
							}
							if controller != nil {
								if real := controller.View().Model; real != sigs.modelSig.Peek() {
									sigs.modelSig.Set(real)
									sigs.selectorRebuild.Update(func(n int) int { return n + 1 })
								}
							}
						})).Style(style.Width(style.Fill))
					})
					consoleField("默认 agent（实例）", 280, func() {
						ant.SelectOf(sigs.instanceSig, m3DefaultAgentInstanceOptions(v.DiscoveryInstances, v.DefaultInstanceID),
							ant.Placeholder(m3DefaultAgentFollowLabel),
							ant.Disabled(!v.CanEditSelectors || v.ActiveSessionID == "" || !m3DefaultAgentHasAvailable(v.DiscoveryInstances)),
							ant.OnChange(func() {
								if actions.SelectDriver != nil {
									actions.SelectDriver(sigs.instanceSig.Peek())
								}
								if controller != nil {
									cv := controller.View()
									sigs.instanceSig.Set(cv.DefaultInstanceID)
									if sigs.modelSig.Peek() != cv.Model {
										sigs.modelSig.Set(cv.Model)
									}
									sigs.selectorRebuild.Update(func(n int) int { return n + 1 })
								}
							})).Style(style.Width(style.Fill))
					})
				})
				if !v.CanEditSelectors {
					ant.Paragraph("只读；仅本会话默认角色首成员，不改模板/旧会话。", ant.TextSecondary())
				} else if v.ActiveSessionID == "" {
					ant.Paragraph("尚未打开工作区/活动草稿，默认 agent 暂不可选；请先打开工作区。", ant.TextSecondary())
				} else if !m3DefaultAgentHasAvailable(v.DiscoveryInstances) {
					ant.Paragraph(m3DefaultAgentUnavailableText(v.DiscoveryInstances), ant.TextWarning())
				} else if msg := m3DefaultAgentCurrentUnavailableText(v.DiscoveryInstances, v.DefaultInstanceID); msg != "" {
					ant.Paragraph(msg, ant.TextWarning())
				} else {
					ant.Paragraph("仅本会话默认角色首成员；不改模板/旧会话。", ant.TextSecondary())
				}
				if v.WorkMerge != "" {
					consoleField("合并模式", 260, func() {
						ant.SelectOf(sigs.workMergeSig, m3WorkMergeItems(v.WorkMerge), ant.Disabled(!v.CanEditSelectors), ant.OnChange(func() {
							if actions.SelectWorkMerge != nil {
								actions.SelectWorkMerge(sigs.workMergeSig.Peek())
							}
							if controller != nil {
								sigs.workMergeSig.Set(controller.View().WorkMerge)
								sigs.selectorRebuild.Update(func(n int) int { return n + 1 })
							}
						})).Style(style.Width(style.Fill))
					})
					ant.Paragraph(m3WorkMergeManualHelp, ant.TextSecondary())
					ant.Paragraph(m3WorkMergeAutoHelp, ant.TextSecondary())
					if !v.CanEditSelectors {
						ant.Paragraph(m3WorkMergeFrozenHelp, ant.TextSecondary())
					} else {
						ant.Paragraph(m3WorkMergeScopeHelp, ant.TextSecondary())
					}
				}
				if v.MainMerge != "" {
					consoleField("主分支合回", 260, func() {
						ant.SelectOf(sigs.mainMergeSig, m3MainMergeItems(v.MainMerge), ant.Disabled(!v.CanEditSelectors), ant.OnChange(func() {
							if actions.SelectMainMerge != nil {
								actions.SelectMainMerge(sigs.mainMergeSig.Peek())
							}
							if controller != nil {
								sigs.mainMergeSig.Set(controller.View().MainMerge)
								sigs.selectorRebuild.Update(func(n int) int { return n + 1 })
							}
						})).Style(style.Width(style.Fill))
					})
					ant.Paragraph(m3MainMergeManualHelp, ant.TextSecondary())
					ant.Paragraph(m3MainMergeAutoHelp, ant.TextSecondary())
					if !v.CanEditSelectors {
						ant.Paragraph(m3MainMergeFrozenHelp, ant.TextSecondary())
					} else {
						ant.Paragraph(m3MainMergeScopeHelp, ant.TextSecondary())
					}
				}
			})
		})
	})
}

// renderM3GroupChatWorkspace 渲染默认群聊主区：阶段条/提示在上，卡片与消息流在中；宽窗详情仍为
// 右侧抽屉、窄窗仍为整页详情，复用既有 renderM3DetailPanel 与 CloseDetail/筛选/分页回调。
func renderM3GroupChatWorkspace(snapshot func() M3View, actions M3Actions, cardSigs *m3CardSignals, tabSig *ui.Signal[int], filterSig *ui.Signal[string], openRoles func(roleID string), actSigs *m3RoleActivitySignals) {
	// 稳定锚点：窄窗整页详情打开时滚到详情头；离开整页时回到主区顶部（与旧根相同语义）。
	var topAnchor, detailAnchor ui.Element
	lastDetailMode := ""
	ui.ScrollView().Style(style.Width(style.Fill), style.Grow(1), style.Gap(8)).Children(func() {
		ui.Column().Style(style.Width(style.Fill), style.Gap(8)).Children(func() {
			topAnchor = ui.Column().Style(style.Width(style.Fill), style.Gap(8))
			topAnchor.Children(func() {
				ui.Dynamic(func() {
					v := snapshot()
					ui.Row().Style(style.Gap(10), style.Align(style.Center), style.Wrap(true)).Children(func() {
						ant.Title("群聊", ant.H3)
						ant.Tag("M3", ant.TagPrimary())
						if v.Frozen {
							ant.Tag("规则已冻结", ant.TagPrimary())
						} else {
							ant.Tag("规则未冻结 · 可编辑", ant.TagSuccess())
						}
						if v.Workspace != "" {
							ant.Paragraph("当前项目："+m3WorkspaceName(v.Workspace), ant.TextStrong())
						}
					})
				})
				renderConsoleStageStrip(snapshot)
				ui.Dynamic(func() {
					v := snapshot()
					if v.StopBanner != "" {
						ant.Alert("停止未证实警告", ant.AlertType(ant.StatusWarning), ant.AlertDescription(v.StopBanner))
					}
					if v.Notice != "" {
						ant.Alert("提示", ant.AlertType(ant.StatusInfo), ant.AlertDescription(v.Notice))
					}
				})
			})
			ui.DynamicOn(func() string {
				v := snapshot()
				return fmt.Sprintf("%s|%t", v.DetailPresentation, v.DetailOpen)
			}, func(key string) {
				ui.Row().Style(style.Gap(12), style.Grow(1), style.Align(style.Start)).Children(func() {
					ui.DynamicOn(func() string {
						return fmt.Sprintf("%d|%s|%d", tabSig.Get(), m3GroupChatRenderSignature(snapshot()), actSigs.epoch.Get())
					}, func(string) {
						v := snapshot()
						if v.DetailOpen && v.DetailPresentation == DetailPresentationPage {
							return
						}
						renderM3GroupChatContent(v, actions, cardSigs, tabSig, openRoles, actSigs)
					})
					if cur := snapshot(); cur.DetailOpen && cur.DetailPresentation == DetailPresentationPage {
						detailAnchor = ui.Column().Style(style.Grow(1), style.Width(style.Fill), style.Gap(8))
						detailAnchor.Children(func() {
							ui.Dynamic(func() {
								v := snapshot()
								if !v.DetailOpen || v.DetailPresentation != DetailPresentationPage {
									return
								}
								renderM3DetailPanel(v, filterSig, actions)
							})
						})
					} else {
						ui.Dynamic(func() {
							v := snapshot()
							if !v.DetailOpen || v.DetailPresentation == DetailPresentationPage {
								return
							}
							ui.Column().Style(style.Width(360), style.Gap(8)).Children(func() {
								renderM3DetailPanel(v, filterSig, actions)
							})
						})
					}
				})
				if key == DetailPresentationPage+"|true" {
					detailAnchor.ScrollIntoView(ui.ScrollIntoViewOptions{Align: style.Start})
				} else if lastDetailMode == DetailPresentationPage+"|true" {
					// 返回群聊/切回宽窗时回到主区顶部，避免停在已消失的详情位置。
					topAnchor.ScrollIntoView(ui.ScrollIntoViewOptions{Align: style.Start})
				}
				lastDetailMode = key
			})
		})
	})
}

// m3GroupChatRenderSignature 在既有聊天签名外补齐新群聊渲染实际读取的角色目录/默认角色/默认实例/
// 实例标签字段：真实 Backend 按工作区返回不同 RoleTemplates，切换会话时角色动态与气泡 tag 必须
// 随投影更新，而不是等切换签页才刷新。纯展示签名，不参与业务判断。
func m3GroupChatRenderSignature(v M3View) string {
	var b strings.Builder
	b.WriteString(m3ChatPanelSignature(v))
	fmt.Fprintf(&b, "|dr=%s|di=%s", v.DefaultRole, v.DefaultInstanceID)
	for _, rt := range v.RoleTemplates {
		fmt.Fprintf(&b, "|rt=%s/%s/%t/%q/%d", rt.ID, rt.Name, rt.Enabled, rt.Error, len(rt.Members))
		for _, m := range rt.Members {
			// LocalID 是角色动态里成员的短标签（优先于 MemberID 点后段）；只改 LocalID 也应刷新角色动态。
			fmt.Fprintf(&b, ":%s/%s/%s/%s", m.LocalID, m.MemberID, m.AgentID, m.Model)
		}
	}
	for _, inst := range v.DiscoveryInstances {
		fmt.Fprintf(&b, "|in=%s/%s", inst.ID, inst.Label)
	}
	return b.String()
}

// renderM3GroupChatContent 渲染群聊签页签/角色动态/卡片/消息流；非对话签沿用既有按真实 Kind
// 过滤、终验与空态逻辑。消息流外层滚动高度放宽，配合全页群聊布局。
func renderM3GroupChatContent(v M3View, actions M3Actions, cardSigs *m3CardSignals, tabSig *ui.Signal[int], openRoles func(roleID string), actSigs *m3RoleActivitySignals) {
	tab := tabSig.Get()
	ui.Column().Style(style.Grow(1), style.Width(style.Fill), style.Gap(8)).Children(func() {
		renderConsoleBlockingQuestionBanner(v, tabSig)
		renderConsoleTabs(tabSig, v)
		if tab != consoleTabChat {
			fv := v
			fv.Cards = m3CardsForConsoleTab(v.Cards, tab)
			if tab == consoleTabVerdict && m3ConsoleHasVerdictData(v) {
				renderConsoleVerdict(v)
				if fv.CardConfirm != nil || fv.CardSubmitting != nil {
					renderM3Cards(fv, actions, cardSigs)
				}
				return
			}
			if len(fv.Cards) > 0 || fv.CardConfirm != nil || fv.CardSubmitting != nil {
				renderM3Cards(fv, actions, cardSigs)
			} else {
				renderConsoleTabEmpty(tab)
			}
			return
		}
		renderM3GroupRoleActivity(v, openRoles, actSigs)
		if m3ShouldRenderCards(v.Cards) || v.CardConfirm != nil {
			renderM3Cards(v, actions, cardSigs)
		}
		consoleCard("群聊消息流", func() {
			ui.ScrollView().Style(style.Width(style.Fill), style.MaxHeight(520)).Children(func() {
				ui.Column().Style(style.Gap(8), style.Padding(4)).Children(func() {
					for _, b := range v.Bubbles {
						bub := b
						renderM3GroupBubble(v, bub, v.Layout.BubbleMaxWidth, actions)
					}
					if len(v.Bubbles) == 0 {
						ant.Paragraph("暂无群聊消息：在底部输入任务说明后发送首条指令。", ant.TextSecondary())
					}
				})
			})
		})
	})
}

// renderM3GroupRoleActivity 展示每个角色的真实最新群聊活动（只读派生自当前 Bubbles），并把
// 管理入口放回角色处。无消息的角色如实显示「暂无活动记录」，不推测/伪造运行中状态。
func renderM3GroupRoleActivity(v M3View, openRoles func(roleID string), actSigs *m3RoleActivitySignals) {
	if actSigs == nil {
		actSigs = newM3RoleActivitySignals()
	}
	if len(v.RoleTemplates) == 0 {
		return
	}
	consoleCard("角色动态", func() {
		ui.Column().Style(style.Width(style.Fill), style.Gap(8)).Children(func() {
			ant.Paragraph("来自本会话群聊的最新真实消息；多成员角色按成员分别列出各自最新一条，没有记录的角色/成员显示暂无活动，不推测正在执行的状态。", ant.TextSecondary()).Style(style.FontSize(12))
			// 卡片顶部对齐：多成员角色的卡片会因逐成员记录而更高，避免单成员卡片被垂直居中显得错位。
			ui.Row().Style(style.Width(style.Fill), style.Gap(8), style.Wrap(true), style.Align(style.Start)).Children(func() {
				for _, rt := range v.RoleTemplates {
					t := rt
					name := m3GroupRoleNameOf(t)
					canCollapse := strings.TrimSpace(t.Error) == "" && len(t.Members) > 1
					collapsed := canCollapse && actSigs.collapsed[t.ID]
					latest := m3GroupRoleLatestActivity(v, t.ID)
					if latest == "" {
						latest = "暂无活动记录"
					}
					ui.Column().Style(
						style.Grow(1), style.MinWidth(220), style.Gap(4), style.Padding(8),
						style.Background(consoleBgRaised), style.Radius(8), style.BorderWidth(1), style.BorderColor(consoleBorder),
					).Children(func() {
						ui.Row().Style(style.Gap(6), style.Align(style.Center), style.Wrap(true)).Children(func() {
							ant.Paragraph(name, ant.TextStrong())
							if strings.TrimSpace(t.Error) != "" {
								// 成员未知（模板加载失败）不是 0 个成员；显示真实错误摘要，不显示“暂无活动”。
								ant.Tag("加载失败", ant.TagWarning())
							} else {
								ant.Tag(fmt.Sprintf("%d 个成员", len(t.Members)), ant.TagPrimary())
							}
							if !t.Enabled {
								ant.Tag("已停用", ant.TagWarning())
							}
							if canCollapse {
								label := "收起成员"
								if collapsed {
									label = "展开成员"
								}
								ant.Button(label, ant.ButtonText(), ant.Size(ant.Small), ant.AriaLabel(label+"："+name),
									ant.OnClick(func() {
										actSigs.toggle(t.ID)
									}))
							}
						})
						if strings.TrimSpace(t.Error) != "" {
							ant.Paragraph("角色模板加载失败："+m3GroupTruncate(strings.TrimSpace(t.Error), 42), ant.TextWarning()).Style(style.FontSize(12))
						} else if len(t.Members) > 1 && collapsed {
							// 收起只影响逐成员行/其它活动的展示：保留角色名/成员数/停用标签/管理入口，并明确
							// 还有被收起的信息；不改变任何真实活动派生、不推测运行状态、零命令/零投影变更。
							ant.Paragraph(fmt.Sprintf("已收起 %d 个成员动态：展开可查看各自最新与其它活动（如有）。", len(t.Members)), ant.TextSecondary()).Style(style.FontSize(12))
						} else if len(t.Members) > 1 {
							// 多成员角色按真实成员逐行给出各自最新一条（作者精确匹配 MemberID）；不把某成员的活动
							// 归给其它成员，也不因角色最新一条而掩盖其余成员的最近记录。
							for _, mem := range t.Members {
								memberLatest := m3GroupRoleMemberLatestActivity(v, t.ID, mem.MemberID)
								if memberLatest == "" {
									memberLatest = "暂无活动记录"
								}
								ant.Paragraph(m3GroupRoleMemberLabel(mem)+"："+memberLatest, ant.TextSecondary()).Style(style.FontSize(12))
							}
							if other := m3GroupRoleOtherActivity(v, t.ID, t.Members); other != "" {
								// 角色级/已不在当前成员列表的作者消息仍如实展示，不伪装成某个现存成员的活动。
								ant.Paragraph("其它活动："+other, ant.TextSecondary()).Style(style.FontSize(12))
							}
						} else {
							ant.Paragraph("最新："+latest, ant.TextSecondary()).Style(style.FontSize(12))
						}
						ant.Button("管理角色 · "+name, ant.ButtonText(), ant.Size(ant.Small), ant.OnClick(func() {
							if openRoles != nil {
								openRoles(t.ID)
							}
						}))
					})
				}
			})
		})
	})
}

func m3GroupRoleNameOf(rt RoleTemplateSummary) string {
	name := strings.TrimSpace(rt.Name)
	if name != "" {
		return name
	}
	return rt.ID
}

func m3GroupRoleName(v M3View, roleID string) string {
	for _, rt := range v.RoleTemplates {
		if rt.ID == roleID {
			return m3GroupRoleNameOf(rt)
		}
	}
	if roleID != "" {
		return roleID
	}
	return "角色"
}

func m3GroupRoleBubbleBelongsToRole(b BubbleView, roleID string) bool {
	m := b.Message
	if m.Author == "user" || m.Author == "system" {
		return false
	}
	role := m.Role
	if role == "" {
		role, _, _ = strings.Cut(m.Author, ".")
	}
	return role == roleID
}

func m3GroupBubbleActivityText(b BubbleView) string {
	text := strings.TrimSpace(b.Summary)
	if text == "" {
		text = strings.TrimSpace(firstLine(b.BodyText))
	}
	if text == "" {
		text = strings.TrimSpace(firstLine(b.Message.Body))
	}
	if text == "" {
		return "（无正文）"
	}
	return m3GroupTruncate(text, 42)
}

// m3GroupRoleLatestActivity 只从真实群聊气泡派生该角色最近一条非用户/非系统消息；截断为单行短摘要。
// 单成员角色仍使用这条角色级摘要（既有呈现不变）；多成员角色改按成员分别计算（见下）。
func m3GroupRoleLatestActivity(v M3View, roleID string) string {
	for i := len(v.Bubbles) - 1; i >= 0; i-- {
		b := v.Bubbles[i]
		if !m3GroupRoleBubbleBelongsToRole(b, roleID) {
			continue
		}
		return m3GroupBubbleActivityText(b)
	}
	return ""
}

// m3GroupRoleMemberLabel 是成员在角色动态里的短标签：优先 localId（与群聊气泡作者短名一致），
// 缺失时退回 MemberID 的点后段或完整 MemberID；不伪造实例/模型信息。
func m3GroupRoleMemberLabel(mem RoleMemberSummary) string {
	if local := strings.TrimSpace(mem.LocalID); local != "" {
		return local
	}
	if _, short, ok := strings.Cut(mem.MemberID, "."); ok {
		if short = strings.TrimSpace(short); short != "" {
			return short
		}
	}
	if id := strings.TrimSpace(mem.MemberID); id != "" {
		return id
	}
	return "未命名成员"
}

// m3GroupRoleMemberLatestActivity 只接受「属于该角色且 Author 精确等于该成员 MemberID」的真实消息；
// 角色级/其它成员/其它角色的消息都不计入（不会把 coder.c2 的进度错归给 coder.c1，也不会把畸形旧数据
// Author=coder.c1、Role=reviewer 的消息同时算进 coder.c1 与 reviewer）。没有记录返回空。
func m3GroupRoleMemberLatestActivity(v M3View, roleID, memberID string) string {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return ""
	}
	for i := len(v.Bubbles) - 1; i >= 0; i-- {
		b := v.Bubbles[i]
		if !m3GroupRoleBubbleBelongsToRole(b, roleID) {
			continue
		}
		if strings.TrimSpace(b.Message.Author) != memberID {
			continue
		}
		return m3GroupBubbleActivityText(b)
	}
	return ""
}

// m3GroupRoleOtherActivity 返回该角色最近一条不能归属到当前成员列表的消息（如角色级汇总、已移除成员
// 或旧作者格式）；只作为“其它活动”展示，不冒充现存成员的活动。没有则返回空。
func m3GroupRoleOtherActivity(v M3View, roleID string, members []RoleMemberSummary) string {
	known := make(map[string]bool, len(members))
	for _, mem := range members {
		if id := strings.TrimSpace(mem.MemberID); id != "" {
			known[id] = true
		}
	}
	for i := len(v.Bubbles) - 1; i >= 0; i-- {
		b := v.Bubbles[i]
		if !m3GroupRoleBubbleBelongsToRole(b, roleID) {
			continue
		}
		if known[strings.TrimSpace(b.Message.Author)] {
			continue
		}
		return m3GroupBubbleActivityText(b)
	}
	return ""
}

func m3GroupTruncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// renderM3GroupBubble 是群聊优先布局的气泡：面向用户的「角色：成员（实例）」标签替代技术
// run=/kind 串；角色名取真实模板名，成员/实例仅在投影可对应时显示，不拼造不存在的实例。
func renderM3GroupBubble(v M3View, b BubbleView, maxW int, actions M3Actions) {
	m := b.Message
	if m.Author == "system" {
		// 系统事件保持既有语义：居中系统标签/正文/折叠，不伪装成角色，也不提供必然失败的成员/详情动作。
		ui.Row().Style(style.Justify(style.Center), style.Gap(6)).Children(func() {
			ant.Tag("系统", ant.TagWarning())
			ant.Paragraph(b.BodyText, ant.TextSecondary())
			if b.CanToggle {
				label := "展开"
				if !b.Collapsed {
					label = "收起"
				}
				ant.Button(label, ant.Size(ant.Small), ant.OnClick(func() {
					if actions.ToggleFold != nil {
						actions.ToggleFold(m.ID)
					}
				}))
			}
		})
		return
	}
	if maxW <= 0 {
		maxW = 720
	}
	ui.Row().Style(style.Gap(10), style.Align(style.Start)).Children(func() {
		if m.Author != "user" {
			ant.Avatar(m3GroupAvatarInitial(m, b), ant.AvatarSize(ant.Small)).OnClick(func() {
				if actions.OpenMember != nil {
					actions.OpenMember(m.Author)
				}
			})
		}
		ui.Column().Style(style.Gap(4), style.MaxWidth(maxW)).Children(func() {
			ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
				if m.Author == "user" {
					ant.Paragraph("我", ant.TextStrong())
				} else {
					label := m3GroupBubbleAuthor(v, b)
					ant.Button(label, ant.ButtonText(), ant.Size(ant.Small), ant.OnClick(func() {
						if actions.OpenMember != nil {
							actions.OpenMember(m.Author)
						}
					}))
					if inst := m3GroupBubbleInstance(v, b); inst != "" {
						ant.Tag(inst, ant.TagCyan())
					}
				}
			})
			consoleCard("", func() {
				if b.Summary != "" && b.Summary != b.BodyText {
					ant.Paragraph(b.Summary, ant.TextStrong())
				}
				ant.Paragraph(b.BodyText)
				if len(b.Refs) > 0 {
					ant.Paragraph("引用："+strings.Join(b.Refs, ", "), ant.TextSecondary()).Style(style.FontSize(12))
				}
				ui.Row().Style(style.Gap(6)).Children(func() {
					if b.CanToggle {
						label := "展开全文"
						if !b.Collapsed {
							label = "收起"
						}
						ant.Button(label, ant.Size(ant.Small), ant.OnClick(func() {
							if actions.ToggleFold != nil {
								actions.ToggleFold(m.ID)
							}
						}))
					}
					if m.Author != "user" && actions.OpenBubble != nil {
						ant.Button("查看详情", ant.Size(ant.Small), ant.OnClick(func() {
							actions.OpenBubble(m.ID)
						}))
					}
				})
			}).Style(style.Background(consoleBgRaised))
		})
	})
}

func m3GroupAvatarInitial(m Message, b BubbleView) string {
	_, short, _ := strings.Cut(m.Author, ".")
	label := short
	if label == "" {
		label = b.AuthorName
	}
	if label == "" {
		label = m.Author
	}
	r := []rune(label)
	if len(r) == 0 {
		return "?"
	}
	return string(r[0])
}

func m3GroupBubbleRole(m Message) string {
	role := strings.TrimSpace(m.Role)
	if role == "" {
		role, _, _ = strings.Cut(m.Author, ".")
	}
	return role
}

func m3GroupBubbleAuthor(v M3View, b BubbleView) string {
	m := b.Message
	role := m3GroupBubbleRole(m)
	name := m3GroupRoleName(v, role)
	member := ""
	_, short, _ := strings.Cut(m.Author, ".")
	if short != "" {
		member = short
	} else if m.Author != "" {
		member = m.Author
	}
	if member == "" {
		return name
	}
	return name + "：" + member
}

// m3GroupBubbleInstance 仅用真实角色成员映射或当前默认实例给出 agent/实例标签；找不到时不显示。
func m3GroupBubbleInstance(v M3View, b BubbleView) string {
	m := b.Message
	role := m3GroupBubbleRole(m)
	for _, rt := range v.RoleTemplates {
		if rt.ID != role {
			continue
		}
		for _, mem := range rt.Members {
			if mem.MemberID == m.Author {
				return m3GroupInstanceText(v, mem.AgentID, mem.Model)
			}
		}
	}
	if role != "" && role == v.DefaultRole && v.DefaultInstanceID != "" {
		return m3GroupInstanceText(v, v.DefaultInstanceID, "")
	}
	return ""
}

func m3GroupInstanceText(v M3View, instanceID, model string) string {
	instanceID = strings.TrimSpace(instanceID)
	model = strings.TrimSpace(model)
	parts := make([]string, 0, 2)
	if instanceID != "" {
		label := instanceID
		if inst := findDriverInstance(v.DiscoveryInstances, instanceID); inst != nil && strings.TrimSpace(inst.Label) != "" {
			label = inst.Label
		}
		parts = append(parts, label)
	}
	if model != "" {
		parts = append(parts, model)
	}
	return strings.Join(parts, " · ")
}
