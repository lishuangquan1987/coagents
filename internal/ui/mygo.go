package ui

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// Actions 汇总桌面控件回调；回调只把用户意图交给 Controller，由 Controller 向 M1Engine 发命令。
type Actions struct {
	OpenWorkspace func(path string)
	OpenRecent    func(path string)
	SelectSession func(id string)
	NewSession    func()
	CloseDraft    func()
	SetRole       func(role string)
	SetModel      func(model string)
	SetDriver     func(driverID string)
	SetInput      func(text string)
	SubmitInput   func(text string)
	ContinueRun   func(text string)
	Cancel        func()
	SkipScan      func()
	Rescan        func()
	AddManual     func(vendor, path string)
	InstallBridge func(instanceID string)
}

// NewWindowContent 返回供 mygo.WindowOptions.Content 使用的原生视图函数（静态投影渲染）。
func NewWindowContent(controller *Controller) func() {
	actions := actionsFromController(controller)
	return func() {
		applyConsoleTheme()
		v := controller.View()
		renderRoot(&v, actions, nil, controller)
	}
}

func actionsFromController(controller *Controller) Actions {
	return Actions{
		OpenWorkspace: func(p string) { _ = controller.OpenWorkspace(p) },
		OpenRecent:    func(p string) { _ = controller.OpenRecentWorkspace(p) },
		SelectSession: func(id string) { controller.SelectSession(id) },
		NewSession:    func() { _ = controller.NewSession() },
		CloseDraft:    func() { _ = controller.CloseDraft() },
		SetRole:       func(r string) { _ = controller.SetDraftRole(r) },
		SetModel:      func(m string) { _ = controller.SetDraftModel(m) },
		SetDriver:     func(d string) { _ = controller.SetDraftDriver(d) },
		SetInput:      func(t string) { controller.SetDraftInput(t) },
		SubmitInput:   func(t string) { _ = controller.SubmitInput(t) },
		ContinueRun:   func(t string) { _ = controller.ContinueRun(t) },
		Cancel:        func() { _ = controller.Cancel() },
		SkipScan:      func() { _ = controller.SkipScan() },
		Rescan:        func() { _ = controller.Rescan() },
		AddManual:     func(v, p string) { _ = controller.AddManualPath(v, p) },
		InstallBridge: func(id string) { _ = controller.InstallBridge(id) },
	}
}

// RenderDesktop 用 mygo-antdesign 控件把只读投影 View 渲染为一棵控件树。
// 它是纯静态投影渲染（不自行轮询 Engine）；传入 rev 信号时仅读取 rev 建立信号依赖，
// 用于一次性渲染检查或由调用方持有刷新信号的场景。窗口实时刷新请用 RunDesktopApp。
func RenderDesktop(view *View, actions Actions, rev ...*ui.Signal[int]) {
	var sig *ui.Signal[int]
	if len(rev) > 0 {
		sig = rev[0]
	}
	renderRoot(view, actions, sig, nil)
}

func buildDesktopView(controller *Controller, actions Actions, getWin func() *mygo.Window, stopCh chan struct{}) func() {
	var once sync.Once
	return func() {
		applyConsoleTheme()
		rev := ui.NewSignal(0)
		if getWin != nil && stopCh != nil {
			once.Do(func() {
				// 后台驱动/扫描事件经 win.Update 在主线程写信号，避免跨 goroutine 直接写信号；
				// 窗口关闭后通过 stopCh 退出轮询 goroutine，不泄漏。
				go func() {
					t := time.NewTicker(400 * time.Millisecond)
					defer t.Stop()
					for {
						select {
						case <-stopCh:
							return
						case <-t.C:
							if win := getWin(); win != nil {
								win.Update(func() { rev.Update(func(n int) int { return n + 1 }) })
							}
						}
					}
				}()
			})
		}
		v := controller.View()
		renderRoot(&v, actions, rev, controller)
	}
}

func renderRoot(initial *View, actions Actions, rev *ui.Signal[int], controller *Controller) {
	repoSig := ui.NewSignal(initial.Workspace)
	roleSig := ui.NewSignal(initial.Draft.Role)
	modelSig := ui.NewSignal(initial.Draft.Model)
	driverSig := ui.NewSignal(initial.Draft.DriverID)
	promptSig := ui.NewSignal(initial.Draft.Input)
	manualPathSig := ui.NewSignal("")
	manualVendorSig := ui.NewSignal("dsh")
	tabSig := ui.NewSignal(0)

	snapshot := func() View {
		if rev != nil {
			_ = rev.Get()
		}
		return *initial
	}
	if controller != nil {
		snapshot = func() View {
			if rev != nil {
				_ = rev.Get()
			}
			return controller.View()
		}
	}

	ui.Column().Style(style.Padding(12), style.Gap(10), style.Width(style.Fill), style.Height(style.Fill), style.Background(consoleBgCanvas)).Children(func() {
		ant.Title("Coagents · M1 工作会话", ant.H3)
		ui.Row().Style(style.Gap(12), style.Grow(1)).Children(func() {
			// 左侧：工作区、最近打开、会话列表与新建/取消草稿。
			ui.Column().Style(style.Width(300), style.Gap(8)).Children(func() {
				ant.Card("工作区", func() {
					ui.Column().Style(style.Gap(6)).Children(func() {
						ant.TextInput(repoSig, ant.Placeholder("Git 仓库路径"))
						ant.Button("打开工作区", ant.Primary(), ant.OnClick(func() {
							if actions.OpenWorkspace != nil {
								actions.OpenWorkspace(repoSig.Peek())
							}
						}))
						ui.Dynamic(func() {
							v := snapshot()
							if v.Notice != "" {
								ant.Alert("提示", ant.AlertType(ant.StatusWarning), ant.AlertDescription(v.Notice))
							}
							if len(v.RecentWorkspaces) > 0 {
								ant.Paragraph("最近 Git 工作区", ant.TextSecondary())
								for _, p := range v.RecentWorkspaces {
									dir := p
									ant.Button(dir, ant.OnClick(func() {
										repoSig.Set(dir)
										if actions.OpenRecent != nil {
											actions.OpenRecent(dir)
										}
									}))
								}
							}
						})
					})
				})

				ant.Card("工作会话", func() {
					ui.Column().Style(style.Gap(6)).Children(func() {
						ui.Row().Style(style.Gap(6)).Children(func() {
							ant.Button("新建会话", ant.Primary(), ant.OnClick(func() {
								if actions.NewSession != nil {
									actions.NewSession()
								}
							}))
							ant.Button("取消未启动草稿", ant.Danger(), ant.OnClick(func() {
								if actions.CloseDraft != nil {
									actions.CloseDraft()
								}
							}))
						})
						ui.Dynamic(func() {
							v := snapshot()
							for _, s := range v.Sessions {
								sess := s
								if sess.Closed {
									continue
								}
								label := fmt.Sprintf("%s · %s · %s", sess.ID, sess.DefaultRole, sess.Model)
								if sess.Frozen {
									label += " [已冻结]"
								}
								if sess.ID == v.ActiveSessionID {
									ant.Button("▶ "+label, ant.Primary(), ant.OnClick(func() {
										if actions.SelectSession != nil {
											actions.SelectSession(sess.ID)
										}
									}))
								} else {
									ant.Button(label, ant.OnClick(func() {
										if actions.SelectSession != nil {
											actions.SelectSession(sess.ID)
										}
									}))
								}
							}
							if len(v.Sessions) == 0 {
								ant.Paragraph("尚未打开工作会话。非 Git 目录只提示手动 git init，不会自动执行。", ant.TextSecondary())
							}
						})
					})
				})
			})

			// 右侧：对话运行页与扫描/设置页。
			ui.Column().Style(style.Grow(1), style.Gap(8)).Children(func() {
				ant.Tabs(tabSig, []ant.TabItem{ant.Tab("对话与运行"), ant.Tab("扫描、驱动与设置")})
				ui.Dynamic(func() {
					switch tabSig.Get() {
					case 0:
						renderRunPanel(controller, snapshot, roleSig, modelSig, driverSig, promptSig, actions)
					default:
						renderDiscoveryPanel(snapshot, manualVendorSig, manualPathSig, actions)
					}
				})
			})
		})
	})
}

func renderRunPanel(controller *Controller, snapshot func() View, roleSig, modelSig, driverSig, promptSig *ui.Signal[string], actions Actions) {
	ui.Column().Style(style.Gap(8)).Children(func() {
		// 会话规则选择器只在未冻结时开放；冻结后只读展示 Engine 投影中的固定值。
		ui.DynamicOn(func() string {
			v := snapshot()
			opts := strings.Join(v.RoleOptions, ",")
			drvs := make([]string, 0, len(v.Discovery.Instances))
			for _, d := range v.Discovery.Instances {
				drvs = append(drvs, d.ID+":"+string(d.Status))
			}
			return fmt.Sprintf("%s|%t|%s|%s", v.ActiveSessionID, v.RoleSelectorsReadOnly, opts, strings.Join(drvs, ","))
		}, func(string) {
			v := snapshot()
			if roleSig.Peek() != v.Draft.Role {
				roleSig.Set(v.Draft.Role)
			}
			if modelSig.Peek() != v.Draft.Model {
				modelSig.Set(v.Draft.Model)
			}
			driverOpts := []string{""}
			for _, d := range v.Discovery.Instances {
				driverOpts = append(driverOpts, d.ID)
			}
			roleOpts := v.RoleOptions
			if len(roleOpts) == 0 {
				roleOpts = []string{""}
			}

			ant.Card("会话规则（启动后只读冻结）", func() {
				ui.Column().Style(style.Gap(6)).Children(func() {
					if v.ActiveSession == nil {
						ant.Alert("未选择工作会话", ant.AlertType(ant.StatusInfo), ant.AlertDescription("请先在左侧打开一个 Git 仓库目录。"))
						return
					}
					if v.ActiveSession.Frozen {
						ant.Alert("规则已冻结 · 选择器只读", ant.AlertType(ant.StatusInfo), ant.AlertDescription(v.ActiveSession.FrozenSummary))
						ant.Paragraph(fmt.Sprintf("默认 role=%s · 模型=%s · 驱动=%s", v.ActiveSession.DefaultRole, modelLabel(v.ActiveSession.Model), modelLabel(v.ActiveSession.DriverID)), ant.TextSecondary())
						return
					}
					if v.RoleRepairHint != "" {
						ant.Alert("无可用角色模板", ant.AlertType(ant.StatusWarning), ant.AlertDescription(v.RoleRepairHint))
					}
					ui.Row().Style(style.Gap(8)).Children(func() {
						ant.Paragraph("默认角色", ant.TextSecondary())
						ant.Select(roleSig, roleOpts, ant.Disabled(v.RoleSelectorsReadOnly), ant.OnChange(func() {
							if actions.SetRole != nil {
								actions.SetRole(roleSig.Peek())
							}
						}))
					})
					ui.Row().Style(style.Gap(8)).Children(func() {
						ant.Paragraph("默认模型", ant.TextSecondary())
						ant.TextInput(modelSig, ant.Placeholder("留空跟随 CLI 默认"), ant.Disabled(v.RoleSelectorsReadOnly), ant.OnChange(func() {
							if actions.SetModel != nil {
								actions.SetModel(modelSig.Peek())
							}
						}))
					})
					ui.Row().Style(style.Gap(8)).Children(func() {
						ant.Paragraph("驱动实例", ant.TextSecondary())
						ant.Select(driverSig, driverOpts, ant.Disabled(v.RoleSelectorsReadOnly), ant.OnChange(func() {
							if actions.SetDriver != nil {
								actions.SetDriver(driverSig.Peek())
							}
						}))
					})
				})
			})
		})

		// 运行状态、事件、结果与退出码。
		ui.Dynamic(func() {
			v := snapshot()
			ant.Card("运行状态", func() {
				ui.Column().Style(style.Gap(6)).Children(func() {
					if v.ActiveSession == nil || !v.ActiveSession.Run.Present {
						ant.Paragraph("空闲：首条有效输入将冻结当前角色/模型/驱动规则并开始第一轮运行。", ant.TextSecondary())
						return
					}
					r := v.ActiveSession.Run
					typ := ant.StatusInfo
					if strings.Contains(r.StatusText, "未证实") || r.Err != "" {
						typ = ant.StatusWarning
					}
					ant.Alert(r.StatusText, ant.AlertType(typ), ant.AlertDescription(r.Err))
					exitText := "运行中/未返回"
					if r.HasExitCode {
						exitText = fmt.Sprintf("%d", r.ExitCode)
					}
					ant.Paragraph(fmt.Sprintf("Run: %s · 驱动: %s · 模型: %s · 退出码: %s", r.RunID, r.Driver, r.Model, exitText))
					ui.Row().Style(style.Gap(8)).Children(func() {
						ant.Button(r.ContinueLabel, ant.OnClick(func() {
							if actions.ContinueRun != nil {
								actions.ContinueRun(promptSig.Peek())
							}
						}))
						ant.Button("取消（请求停止）", ant.Danger(), ant.OnClick(func() {
							if actions.Cancel != nil {
								actions.Cancel()
							}
						}))
					})
					if r.Final != "" {
						ant.Divider(ant.DividerText("结果输出"))
						ant.Paragraph(r.Final)
					}
					ant.Divider(ant.DividerText(fmt.Sprintf("事件流（%d 条）", len(r.Events))))
					maxEv := len(r.Events)
					start := 0
					if maxEv > 30 {
						start = maxEv - 30
					}
					for _, ev := range r.Events[start:] {
						mark := ""
						if ev.Truncated {
							mark = " [已截断]"
						}
						ant.Paragraph(fmt.Sprintf("#%d [%s] %s%s", ev.Seq, ev.Kind, ev.Text, mark), ant.TextSecondary())
					}
				})
			})
		})

		// 底部输入区。
		ant.Card("发送消息", func() {
			ui.Column().Style(style.Gap(6)).Children(func() {
				ui.Dynamic(func() {
					v := snapshot()
					if v.Notice != "" {
						ant.Alert("操作反馈", ant.AlertType(ant.StatusWarning), ant.AlertDescription(v.Notice))
					}
				})
				ant.TextArea(promptSig, ant.TextAreaRows(3), ant.Placeholder("输入任务说明…（首条有效输入将冻结会话规则）"), ant.OnChange(func() {
					if actions.SetInput != nil {
						actions.SetInput(promptSig.Peek())
					}
				}))
				ant.Button("发送输入", ant.Primary(), ant.OnClick(func() {
					text := promptSig.Peek()
					ok := false
					if controller != nil {
						ok = controller.SubmitInput(text) == nil
					} else if actions.SubmitInput != nil {
						actions.SubmitInput(text)
						ok = true
					}
					// 只有 Engine 真正接受命令才清空输入框；失败时保留草稿，错误已显示在顶部提示。
					if ok {
						promptSig.Set("")
					}
				}))
			})
		})
	})
}

func renderDiscoveryPanel(snapshot func() View, vendorSig, pathSig *ui.Signal[string], actions Actions) {
	ui.Column().Style(style.Gap(8)).Children(func() {
		ant.Card("驱动扫描与手动入口", func() {
			ui.Column().Style(style.Gap(6)).Children(func() {
				ui.Dynamic(func() {
					v := snapshot()
					d := v.Discovery
					typ := ant.StatusInfo
					if d.Skipped || d.Error != "" {
						typ = ant.StatusWarning
					}
					ant.Alert(d.StatusText, ant.AlertType(typ), ant.AlertDescription(d.Error))
					ui.Row().Style(style.Gap(8)).Children(func() {
						ant.Button("跳过本批扫描", ant.Disabled(!d.CanSkip), ant.OnClick(func() {
							if actions.SkipScan != nil {
								actions.SkipScan()
							}
						}))
						ant.Button("重新扫描", ant.Primary(), ant.OnClick(func() {
							if actions.Rescan != nil {
								actions.Rescan()
							}
						}))
					})
					ant.Paragraph("跳过会立即取消当前批次，不写缓存、不留后台继续写入；重新扫描由你显式发起。", ant.TextSecondary())
				})
				ui.Row().Style(style.Gap(8)).Children(func() {
					ant.Select(vendorSig, []string{"dsh", "claude", "codex", "reasonix"})
					ant.TextInput(pathSig, ant.Placeholder("手动指定 CLI 可执行路径"))
					ant.Button("添加并重探路径", ant.OnClick(func() {
						if actions.AddManual != nil {
							actions.AddManual(vendorSig.Peek(), pathSig.Peek())
						}
					}))
				})
			})
		})

		ant.Card("已登记驱动实例", func() {
			ui.Column().Style(style.Gap(6)).Children(func() {
				ui.Dynamic(func() {
					v := snapshot()
					if len(v.Discovery.Instances) == 0 {
						ant.Paragraph("暂无已登记实例（0 家可用，不会伪造可用状态）。可点击重新扫描或手动添加路径。", ant.TextSecondary())
					}
					for _, inst := range v.Discovery.Instances {
						dv := inst
						ui.Column().Style(style.Gap(2)).Children(func() {
							ui.Row().Style(style.Gap(8)).Children(func() {
								ant.Paragraph(dv.Label, ant.TextSecondary())
								ant.Tag(string(dv.Status))
								if dv.Usable {
									ant.Tag("可用")
								}
							})
							ant.Paragraph(fmt.Sprintf("版本 %s · 路径 %s · 驱动 %s", dv.Version, dv.Path, dv.DriverID), ant.TextSecondary())
							if dv.StatusReason != "" {
								ant.Paragraph(dv.StatusReason, ant.TextSecondary())
							}
							if !dv.Usable {
								ui.Row().Style(style.Gap(8)).Children(func() {
									if dv.CanInstallBridge {
										ant.Button("安装桥接/修复入口", ant.Primary(), ant.OnClick(func() {
											if actions.InstallBridge != nil {
												actions.InstallBridge(dv.ID)
											}
										}))
									} else if dv.StatusReason != "" {
										ant.Button("查看修复说明", ant.OnClick(func() {
											if actions.InstallBridge != nil {
												actions.InstallBridge(dv.ID)
											}
										}))
									}
								})
							}
						})
					}
				})
			})
		})
	})
}

// RunDesktopApp 通过 mygo-antdesign 控件渲染真实桌面窗口并进入主循环。
// 仅由 cmd/coagents 主入口调用；普通测试不得调用本函数。
func RunDesktopApp(title string, controller *Controller) error {
	mygo.App.SetLocale("zh-Hans")
	var win *mygo.Window
	stopCh := make(chan struct{})
	mygo.App.WhenReady(func() {
		win = mygo.NewWindow(mygo.WindowOptions{
			Title:     title,
			Width:     1280,
			Height:    860,
			MinWidth:  960,
			MinHeight: 640,
			Content:   ui.View(buildDesktopView(controller, actionsFromController(controller), func() *mygo.Window { return win }, stopCh)),
		})
		win.OnClosed(func() { close(stopCh) })
	})
	return mygo.App.Run()
}

// M3Actions 汇总 M3 群聊桌面视图的控件回调（供 RenderM3Desktop 纯渲染使用）。
type M3Actions struct {
	OpenWorkspace func(path string)
	// ChooseWorkspaceFolder 让用户从原生目录选择器选一个本机文件夹并返回路径；ok=false 表示取消/失败，不打开。
	ChooseWorkspaceFolder func(current string) (path string, ok bool)
	NewSession            func()
	NewSessionInWorkspace func(workspace string)
	SelectSession         func(sessionID string)
	SelectRole            func(role string)
	SelectModel           func(model string)
	SelectDriver          func(instanceID string)
	SelectWorkMerge       func(mode string)
	ToggleFold            func(messageID string)
	OpenMember            func(memberID string)
	OpenBubble            func(messageID string)
	CloseDetail           func()
	DetailFilter          func(filter string)
	DetailPrevPage        func()
	DetailNextPage        func()
	DetailAction          func(actionID string)
	RunAction             func(actionID string)
	SetDraftInput         func(text string)
	SubmitInput           func(text string) bool
	Cancel                func()
	// CopyEngineLaunch 仅在本地只读后端引导中点击“复制启动命令”时调用；默认装配写系统剪贴板，
	// 不提交 Engine 命令、不切换后端、不改草稿/会话/投影。
	CopyEngineLaunch func()
	// 卡片交互回调：回答草稿/提交走 questions.answer；危险动作（approve/merge/abandon/rework）先进入
	// 控制器内联确认区、二次确认后才发送 manual.approve/package.merge/stop.abandon/manual.rework；
	// 取消确认/改原因/勾选复核不发命令（ReviewedDiff 仅 approve 必选）。
	// 默认装配（defaultM3Actions）里 ConfirmCardAction 指向 ConfirmCardActionAsync：approve/merge/rework
	// 在非渲染 goroutine 提交（M3View.CardSubmitting 展示等待态），abandon 仍同步；调用方自定义回调时原样保留。
	SetCardAnswer     func(cardID, questionID, value string)
	SubmitCardAnswer  func(cardID string) bool
	CardAction        func(cardID, action string)
	SetConfirmReason  func(text string)
	SetReviewedDiff   func(v bool)
	ConfirmCardAction func(cardID, action string) bool
	CancelCardConfirm func()
	// 角色团队成员配置回调（P7a/Round46/Round47）：只把用户意图交给 M3Controller 本地草稿/待确认快照或
	// Backend 局部模板命令（set-role-members/restore-role-default/save-role-template/
	// update-role-template/delete-role-template/update-builtin-role-template），不改冻结会话规则、不发 Engine 命令。
	// SaveRoleDraft 返回 true 仅表示命令被接受；成功后由下一次 View 的真实投影更新角色行。
	OpenRoleEditor            func(roleID string)
	OpenBuiltinTemplateEditor func(roleID string)
	CloseRoleEditor           func()
	OpenNewRoleEditor         func()
	SetRoleDraftField         func(field, value string)
	AddRoleMember             func()
	RemoveRoleMember          func(index int)
	SetRoleMemberField        func(index int, field, value string)
	SetRoleDraftScope         func(scope string)
	SaveRoleDraft             func() bool
	RestoreRoleDefault        func(roleID, scope string)
	RequestDeleteCustomRole   func(roleID string)
	ConfirmDeleteCustomRole   func()
	CancelDeleteCustomRole    func()
}

// RenderM3Desktop 用 mygo-antdesign v2 控件把 M3View 渲染为保留模式控件树。
// 传入可选 rev 信号时读取它以建立动态依赖；普通测试无需调用本函数。
func RenderM3Desktop(view *M3View, actions M3Actions, rev ...*ui.Signal[int]) {
	var sig *ui.Signal[int]
	if len(rev) > 0 {
		sig = rev[0]
	}
	renderM3Root(*view, nil, defaultM3Actions(nil, actions), sig)
}

// NewM3WindowContent 返回供 mygo.WindowOptions.Content 使用的 M3 视图构造函数。
func NewM3WindowContent(c *M3Controller) func() {
	return func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}
}

func buildM3DesktopView(c *M3Controller, getWin func() *mygo.Window, stopCh chan struct{}) func() {
	return func() {
		applyConsoleTheme()
		rev := ui.NewSignal(0)
		go func() {
			t := time.NewTicker(400 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-t.C:
					if win := getWin(); win != nil {
						w, _ := win.Size()
						win.Update(func() {
							if w > 0 && c.View().Width != w {
								c.SetWindowWidth(w)
							}
							rev.Update(func(n int) int { return n + 1 })
						})
					}
				}
			}
		}()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}
}

func defaultM3Actions(c *M3Controller, in M3Actions) M3Actions {
	if c == nil {
		return in
	}
	if in.OpenWorkspace == nil {
		in.OpenWorkspace = func(p string) { _ = c.OpenWorkspace(p) }
	}
	if in.ChooseWorkspaceFolder == nil {
		in.ChooseWorkspaceFolder = func(current string) (string, bool) {
			return m3PickWorkspaceFolder(c, current, mygo.Dialog.Open)
		}
	}
	if in.NewSession == nil {
		in.NewSession = func() { _ = c.NewSession() }
	}
	if in.NewSessionInWorkspace == nil {
		in.NewSessionInWorkspace = func(workspace string) { _ = c.NewSessionInWorkspace(workspace) }
	}
	if in.SelectSession == nil {
		in.SelectSession = func(id string) { _ = c.SelectSession(id) }
	}
	if in.SelectRole == nil {
		in.SelectRole = func(r string) { _ = c.SetDefaultRole(r) }
	}
	if in.SelectModel == nil {
		in.SelectModel = func(m string) { _ = c.SetDefaultModel(m) }
	}
	if in.SelectDriver == nil {
		in.SelectDriver = func(id string) { _ = c.SelectDefaultDriver(id) }
	}
	if in.SelectWorkMerge == nil {
		in.SelectWorkMerge = func(m string) { _ = c.SetDefaultWorkMerge(m) }
	}
	if in.ToggleFold == nil {
		in.ToggleFold = c.ToggleFold
	}
	if in.OpenMember == nil {
		in.OpenMember = c.OpenMember
	}
	if in.OpenBubble == nil {
		in.OpenBubble = c.OpenBubble
	}
	if in.CloseDetail == nil {
		in.CloseDetail = c.CloseDetail
	}
	if in.DetailFilter == nil {
		in.DetailFilter = c.SetDetailFilter
	}
	if in.DetailPrevPage == nil {
		in.DetailPrevPage = func() { c.SetDetailPage(maxInt(1, c.View().DetailView.Page-1)) }
	}
	if in.DetailNextPage == nil {
		in.DetailNextPage = func() { c.SetDetailPage(c.View().DetailView.Page + 1) }
	}
	if in.DetailAction == nil {
		// 默认桌面装配：复制 prompt 真实写入系统剪贴板；普通测试不会调用到本函数。
		c.ensureClipboard(mygoClipboardWriter)
		in.DetailAction = func(actionID string) { _ = c.DetailAction(actionID) }
	}
	if in.RunAction == nil {
		in.RunAction = func(actionID string) { _ = c.RunAction(actionID) }
	}
	if in.CopyEngineLaunch == nil {
		in.CopyEngineLaunch = func() {
			c.ensureClipboard(mygoClipboardWriter)
			_ = c.CopyEngineLaunchCommand()
		}
	}
	if in.SetDraftInput == nil {
		in.SetDraftInput = c.SetDraftInput
	}
	if in.SubmitInput == nil {
		in.SubmitInput = func(text string) bool { return c.SubmitInput(text) == nil }
	}
	if in.Cancel == nil {
		// 底栏取消与运行页按钮走同一 RunAction 校验：非 running/无按钮状态时拒绝且不发送 cancel 命令。
		in.Cancel = func() { _ = c.RunAction(DetailActionCancel) }
	}
	if in.SetCardAnswer == nil {
		in.SetCardAnswer = c.SetCardAnswer
	}
	if in.SubmitCardAnswer == nil {
		in.SubmitCardAnswer = c.SubmitCardAnswer
	}
	if in.CardAction == nil {
		in.CardAction = c.CardAction
	}
	if in.SetConfirmReason == nil {
		in.SetConfirmReason = c.SetConfirmReason
	}
	if in.SetReviewedDiff == nil {
		in.SetReviewedDiff = c.SetReviewedDiff
	}
	if in.ConfirmCardAction == nil {
		// 默认桌面包装层：approve/merge/rework 的非渲染 goroutine 提交由 ConfirmCardActionAsync 负责；abandon 仍同步。
		in.ConfirmCardAction = c.ConfirmCardActionAsync
	}
	if in.CancelCardConfirm == nil {
		in.CancelCardConfirm = c.CancelCardConfirm
	}
	if in.OpenRoleEditor == nil {
		in.OpenRoleEditor = func(id string) { _ = c.OpenRoleEditor(id) }
	}
	if in.OpenBuiltinTemplateEditor == nil {
		in.OpenBuiltinTemplateEditor = func(id string) { _ = c.OpenBuiltinTemplateEditor(id) }
	}
	if in.OpenNewRoleEditor == nil {
		in.OpenNewRoleEditor = func() { _ = c.OpenNewRoleEditor() }
	}
	if in.SetRoleDraftField == nil {
		in.SetRoleDraftField = func(field, value string) { _ = c.SetRoleDraftField(field, value) }
	}
	if in.CloseRoleEditor == nil {
		in.CloseRoleEditor = c.CloseRoleEditor
	}
	if in.AddRoleMember == nil {
		in.AddRoleMember = func() { _ = c.AddRoleMember() }
	}
	if in.RemoveRoleMember == nil {
		in.RemoveRoleMember = func(i int) { _ = c.RemoveRoleMember(i) }
	}
	if in.SetRoleMemberField == nil {
		in.SetRoleMemberField = func(i int, field, value string) { _ = c.SetRoleMemberField(i, field, value) }
	}
	if in.SetRoleDraftScope == nil {
		in.SetRoleDraftScope = func(scope string) { _ = c.SetRoleDraftScope(scope) }
	}
	if in.SaveRoleDraft == nil {
		in.SaveRoleDraft = func() bool { return c.SaveRoleDraft() == nil }
	}
	if in.RestoreRoleDefault == nil {
		in.RestoreRoleDefault = func(roleID, scope string) { _ = c.RestoreRoleDefault(roleID, scope) }
	}
	if in.RequestDeleteCustomRole == nil {
		in.RequestDeleteCustomRole = func(roleID string) { _ = c.RequestDeleteCustomRole(roleID) }
	}
	if in.ConfirmDeleteCustomRole == nil {
		in.ConfirmDeleteCustomRole = func() { _ = c.ConfirmDeleteCustomRole() }
	}
	if in.CancelDeleteCustomRole == nil {
		in.CancelDeleteCustomRole = c.CancelDeleteCustomRole
	}
	return in
}

// mygoClipboardWriter 把文本写入系统剪贴板并返回真实写入错误。
// 仅由 defaultM3Actions 在真实桌面装配中注入；普通测试不会执行到这里，也不会触碰真实剪贴板。
// mygo 剪贴板在应用未就绪时会 panic；若在非主线程的未就绪测试里调用 onMain 会永久排队阻塞，所以先检查
// App.IsReady()，未就绪立即返回 error，不进入剪贴板 API；recover 仅作兜底。
// 系统剪贴板是平台文本通道，不是 prompt 原字节归档：Windows CF_UNICODETEXT 等平台约定可能规范化行尾
// （如 CRLF），读回字节不保证与 prompt 归档逐字节一致；原字节以 prompt.txt 为准，驱动输入也使用同一原文。
func mygoClipboardWriter(text string) (err error) {
	if !mygo.App.IsReady() {
		return errors.New("系统剪贴板不可用：mygo 应用尚未就绪（只能在桌面主循环启动后写入）")
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("系统剪贴板当前不可用: %v", r)
		}
	}()
	return mygo.Clipboard.Write(transfer.TextData(text))
}

func renderM3Root(initial M3View, controller *M3Controller, actions M3Actions, rev *ui.Signal[int]) {
	repoSig := ui.NewSignal(initial.Workspace)
	roleSig := ui.NewSignal(initial.DefaultRole)
	modelSig := ui.NewSignal(initial.Model)
	instanceSig := ui.NewSignal(initial.DefaultInstanceID)
	workMergeSig := ui.NewSignal(initial.WorkMerge)
	promptSig := ui.NewSignal(initial.DraftInput)
	filterSig := ui.NewSignal("all")
	// 卡片输入信号在整棵控件树生命周期内复用（不是每次 snapshot 新建），避免 ui.Dynamic
	// 重跑时丢失自由文本回答/确认原因；值由 View 的草稿/确认快照同步，变化经 M3Actions 回控制器。
	cardSigs := newM3CardSignals()
	// 角色成员编辑器的控件信号同样在整棵树生命周期内复用（按草稿下标），每次渲染从 View.RoleEdit 单向回填。
	roleSigs := newM3RoleTeamSignals()

	snapshot := func() M3View {
		if rev != nil {
			_ = rev.Get()
		}
		if controller != nil {
			return controller.View()
		}
		return initial
	}

	ui.Column().Style(style.Width(style.Fill), style.Height(style.Fill), style.Background(consoleBgCanvas), style.Gap(0)).Children(func() {
		renderConsoleTopbar(snapshot)
		// 内容区 Row 只负责把左侧工作区栏与右侧聊天区并排；右列内部仍是“顶部/中部 Grow(1) ScrollView +
		// 固定底部输入面板”，保持 footer 贴底关系；顶栏在内容 Row 之外，不参与内部滚动。
		ui.Row().Style(style.Padding(12), style.Gap(12), style.Width(style.Fill), style.Grow(1)).Children(func() {
			renderM3WorkspaceSidebar(actions, repoSig, snapshot)
			// 右侧聊天区保持原有“顶部/中部一个 Grow(1) ScrollView + 固定底部输入面板”的结构；
			// 外层 Row 只负责把左侧工作区栏与右侧聊天区并排，不改变 footer 的贴底关系。
			ui.Column().Style(style.Grow(1), style.Height(style.Fill), style.Gap(8)).Children(func() {
				// 顶部区 + 中部内容放进一个 Grow(1) 的 ScrollView：卡片/确认区/审阅详情/消息增长时只滚动该区域，
				// 流末“发送消息”输入面板留在 ScrollView 外固定贴底。若把 Overflow 放到根 Column（整页滚动），Grow(1)
				// 会失效、默认/短页 footer 上移；若只滚中部 Row，真实 E2E7 的 header+角色团队占满高度后中部位高被压成 0。
				// 因此滚动区域 = 顶部到中部内容，footer 独立贴底；TestM3RootDefaultFooterStaysPinnedAtBottom /
				// TestM3RootMergeConfirmReachableInRealWindowSize 固化两种状态。
				ui.ScrollView().Style(style.Width(style.Fill), style.Grow(1), style.Gap(8)).Children(func() {
					ui.Row().Style(style.Gap(10), style.Align(style.Center)).Children(func() {
						ant.Title("M3 群聊工作台", ant.H3)
						ant.Tag("M3", ant.TagPrimary())
						ui.Dynamic(func() {
							v := snapshot()
							if v.Frozen {
								ant.Tag("规则已冻结", ant.TagPrimary())
							} else {
								ant.Tag("规则未冻结 · 可编辑", ant.TagSuccess())
							}
						})
					})
					// 本地只读后端全局引导：仅真实 LocalEngine 显示，位于右侧滚动区顶部（header 后、当前工作区/
					// Notice 前）；只读说明 + engine 启动命令 + 可选复制按钮，不自动切换/不 relaunch/不改默认后端。
					ui.Dynamic(func() {
						v := snapshot()
						if v.BackendKind != "local" {
							return
						}
						cmd := m3EngineLaunchCommand(v)
						consoleCard(m3LocalBackendTitle, func() {
							ui.Column().Style(style.Gap(4), style.Width(style.Fill)).Children(func() {
								ant.Paragraph(m3LocalBackendCapability)
								ant.Paragraph(m3LocalBackendHowTo, ant.TextSecondary())
								if cmd != "" {
									ant.Paragraph("engine 后端启动命令：", ant.TextSecondary())
									ant.Paragraph(cmd, ant.TextStrong())
								}
								if actions.CopyEngineLaunch != nil {
									ant.Button(m3LocalBackendCopyLabel, ant.OnClick(func() {
										if actions.CopyEngineLaunch != nil {
											actions.CopyEngineLaunch()
										}
									}))
								}
							})
						})
					})
					// 右侧聊天顶部只显示当前活动工作区；工作区打开与全部会话的展示/新建/切换都在左侧栏，
					// 会话切换仍只做本地导航，不发业务命令。
					ui.Dynamic(func() {
						v := snapshot()
						if v.Workspace == "" {
							return
						}
						ui.Row().Style(style.Gap(8), style.Align(style.Center), style.Wrap(true)).Children(func() {
							ant.Paragraph("当前工作区："+m3WorkspaceName(v.Workspace), ant.TextStrong())
							ant.Paragraph(v.Workspace, ant.TextSecondary())
						})
					})
					ui.Dynamic(func() {
						v := snapshot()
						if v.StopBanner != "" {
							ant.Alert("停止未证实警告", ant.AlertType(ant.StatusWarning), ant.AlertDescription(v.StopBanner))
						}
						if v.Notice != "" {
							ant.Alert("提示", ant.AlertType(ant.StatusInfo), ant.AlertDescription(v.Notice))
						}
					})

					// 会话规则选择器：未冻结可编辑并提交命令，冻结后只读。
					ui.DynamicOn(func() string {
						v := snapshot()
						return m3SessionSelectorSignature(v)
					}, func(string) {
						v := snapshot()
						if roleSig.Peek() != v.DefaultRole {
							roleSig.Set(v.DefaultRole)
						}
						if modelSig.Peek() != v.Model {
							modelSig.Set(v.Model)
						}
						if instanceSig.Peek() != v.DefaultInstanceID {
							instanceSig.Set(v.DefaultInstanceID)
						}
						if workMergeSig.Peek() != v.WorkMerge {
							workMergeSig.Set(v.WorkMerge)
						}
						roleOpts := append([]string(nil), v.RoleOptions...)
						if len(roleOpts) == 0 {
							roleOpts = []string{v.DefaultRole}
						}
						consoleCard("会话规则与选择器", func() {
							ui.Column().Style(style.Width(style.Fill), style.Gap(8)).Children(func() {
								ui.Row().Style(style.Width(style.Fill), style.Gap(16), style.Wrap(true)).Children(func() {
									consoleField("默认角色", 160, func() {
										ant.Select(roleSig, roleOpts, ant.Disabled(!v.CanEditSelectors), ant.OnChange(func() {
											if actions.SelectRole != nil {
												actions.SelectRole(roleSig.Peek())
											}
										})).Style(style.Width(style.Fill))
									})
									consoleField("模型", 280, func() {
										ant.TextInput(modelSig, ant.Placeholder("留空跟随 CLI 默认"), ant.Disabled(!v.CanEditSelectors), ant.OnChange(func() {
											if actions.SelectModel != nil {
												actions.SelectModel(modelSig.Peek())
											}
										})).Style(style.Width(style.Fill))
									})
									consoleField("默认 agent（实例）", 280, func() {
										ant.SelectOf(instanceSig, m3DefaultAgentInstanceOptions(v.DiscoveryInstances, v.DefaultInstanceID),
											ant.Placeholder(m3DefaultAgentFollowLabel),
											ant.Disabled(!v.CanEditSelectors || v.ActiveSessionID == "" || !m3DefaultAgentHasAvailable(v.DiscoveryInstances)),
											ant.OnChange(func() {
												if actions.SelectDriver != nil {
													actions.SelectDriver(instanceSig.Peek())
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
										ant.SelectOf(workMergeSig, m3WorkMergeItems(v.WorkMerge), ant.Disabled(!v.CanEditSelectors), ant.OnChange(func() {
											if actions.SelectWorkMerge != nil {
												actions.SelectWorkMerge(workMergeSig.Peek())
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
							})
						})
					})

					// 中部：窄窗整页 page 模式时群聊让位给整页详情；宽窗为群聊 + 右侧 drawer。
					ui.DynamicOn(func() string {
						v := snapshot()
						return fmt.Sprintf("%s|%t", v.DetailPresentation, v.DetailOpen)
					}, func(string) {
						ui.Row().Style(style.Gap(12), style.Grow(1)).Children(func() {
							// 群聊/卡片区用 DynamicOn 跟随聊天签名：周期 rev 刷新只更新 ticker 其它区域，
							// 未变的聊天/待确认合并卡不重建 ant.Button/ant.Select 等内部交互信号；
							// 否则按压跨 tick 的重建会被丢掉（真实窗口“确认合并（需确认）”点不动），
							// 卡片按钮/选择器也会出现与角色团队相同的悬停闪烁与状态重置。
							ui.DynamicOn(func() string { return m3ChatPanelSignature(snapshot()) }, func(string) {
								v := snapshot()
								if v.DetailOpen && v.DetailPresentation == DetailPresentationPage {
									return
								}
								renderM3ChatPanel(v, actions, cardSigs)
							})
							ui.Dynamic(func() {
								v := snapshot()
								if !v.DetailOpen {
									return
								}
								if v.DetailPresentation == DetailPresentationPage {
									ui.Column().Style(style.Grow(1), style.Width(style.Fill), style.Gap(8)).Children(func() {
										renderM3DetailPanel(snapshot(), filterSig, actions)
									})
								} else {
									ui.Column().Style(style.Width(380), style.Gap(8)).Children(func() {
										renderM3DetailPanel(snapshot(), filterSig, actions)
									})
								}
							})
						})
					})

					// 角色团队配置卡：展示每角色真实成员/来源/可用实例；仅 MembersEditable=true 的 engine 后端显示
					// 编辑/恢复入口。编辑为 controller 本地草稿，保存只组 set-role-members 局部命令，不改冻结会话。
					// 放在群聊/卡片区之后而非规则选择器之后：完整角色团队（3 个模板 + 新建入口 + 每行编辑/恢复）
					// 会在 1584×1067 首屏把待确认合并的“确认合并（需确认）”推到固定 footer 下，破坏既有首击可达；
					// 与“本机 Agent CLI”总览同理，配置类长内容让位于当前会话/卡片，滚动区仍可随时滚到。
					// 用 DynamicOn 只跟随角色团队签名：周期 rev 刷新群聊/进度时不重建本区 ant.Select，
					// 否则其内部 hover/focus/open 信号会被重置，悬停边框闪烁且下拉刚打开就收起。
					ui.DynamicOn(func() string { return m3RoleTeamsSignature(snapshot()) }, func(string) {
						v := snapshot()
						renderM3RoleTeams(v, actions, roleSigs)
					})

					// 本机 Agent CLI 全局只读总览：复用发现投影，展示全部实例（含不可用）与真实扫描状态；
					// 无按钮、无新命令。放在群聊/卡片区之后、固定 footer 之前的右侧滚动区：若放在规则/角色团队前，
					// 空态卡也会把首屏合并确认入口挤出可视区；放到末段既不改变既有卡片首击，也可随时滚到查看。
					ui.Dynamic(func() {
						v := snapshot()
						renderM3CLIInventory(v)
					})

				})

				// 底部输入框：只有提交成功才清空输入框，失败保留草稿。
				consoleCard("发送消息", func() {
					ui.Column().Style(style.Gap(6)).Children(func() {
						ui.Dynamic(func() {
							v := snapshot()
							if v.DraftInput != promptSig.Peek() {
								promptSig.Set(v.DraftInput)
							}
							if len(v.QueuedInputs) > 0 {
								ant.Paragraph(fmt.Sprintf("待发送 %d 条消息（运行中追加尚未接线，不会自动发送）", len(v.QueuedInputs)), ant.TextSecondary())
							}
							// 运行态与空闲态的输入提示不同，而 TextArea 的 placeholder 只能在构建期绑定
							// initial（重建会丢焦点/草稿信号）；因此仅在当前真实提示与 initial 不同时
							// 显示动态提示行：空闲初始不重复，运行中/运行结束后立即可见真实文案。
							if v.Layout.InputPlaceholder != "" && v.Layout.InputPlaceholder != initial.Layout.InputPlaceholder {
								ant.Paragraph(v.Layout.InputPlaceholder, ant.TextSecondary())
							}
						})
						ant.TextArea(promptSig, ant.TextAreaRows(2), ant.Placeholder(initial.Layout.InputPlaceholder), ant.OnChange(func() {
							if actions.SetDraftInput != nil {
								actions.SetDraftInput(promptSig.Peek())
							}
						}))
						// footer 动作区拆成三部分：禁用原因两段各自 DynamicOn（同签名），发送按钮保持静态 Row 子节点，
						// 只有取消运行/完成本次运行按钮在 DynamicOn 内按签名重建。周期 rev 刷新不重建按钮（O-4）；
						// 且动作状态变化（run 完成/禁用原因变化）会改签名——若把“发送”也放进 DynamicOn，按住发送期间
						// 状态变化导致重建会丢一次点击（审核 M-2）；静态发送在旧版可跨该变化成功提交，必须保留。
						ui.DynamicOn(func() string { return m3FooterActionsSignature(snapshot()) }, func(string) {
							v := snapshot()
							cancelBtn, cancelOK := detailActionButton(v.Buttons, DetailActionCancel)
							if !cancelOK {
								// 空闲无 run 时取消按钮仍保留禁用态；给一行短原因，避免无解释的灰按钮。
								ant.Paragraph("当前没有正在运行的任务", ant.TextSecondary())
							} else if cancelBtn.Disabled && cancelBtn.Reason != "" {
								ant.Paragraph("取消运行禁用："+cancelBtn.Reason, ant.TextSecondary())
							}
						})
						ui.DynamicOn(func() string { return m3FooterActionsSignature(snapshot()) }, func(string) {
							v := snapshot()
							finishBtn, finishOK := detailActionButton(v.Buttons, DetailActionFinish)
							if finishOK && finishBtn.Disabled && finishBtn.Reason != "" {
								ant.Paragraph("完成本次运行禁用："+finishBtn.Reason, ant.TextSecondary())
							}
						})
						// 禁用原因放在按钮行上方：长原因可占满 footer 宽度并向上扩展，按钮行始终贴底；避免
						// 1024×768 下多条多行原因把按钮行撑高后“发送/取消运行/完成本次运行”离底超过阈值。
						ui.Row().Style(style.Gap(8)).Children(func() {
							ant.Button("发送", ant.Primary(), ant.OnClick(func() {
								text := promptSig.Peek()
								ok := false
								if actions.SubmitInput != nil {
									ok = actions.SubmitInput(text)
								}
								if ok {
									promptSig.Set("")
									if actions.SetDraftInput != nil {
										actions.SetDraftInput("")
									}
								}
							}))
							ui.DynamicOn(func() string { return m3FooterActionsSignature(snapshot()) }, func(string) {
								v := snapshot()
								cancelBtn, cancelOK := detailActionButton(v.Buttons, DetailActionCancel)
								cancelDisabled := !cancelOK || cancelBtn.Disabled
								finishBtn, finishOK := detailActionButton(v.Buttons, DetailActionFinish)
								ui.Row().Style(style.Gap(8)).Children(func() {
									ant.Button("取消运行", ant.Danger(), ant.Disabled(cancelDisabled), ant.OnClick(func() {
										if actions.RunAction != nil {
											actions.RunAction(DetailActionCancel)
										} else if actions.Cancel != nil {
											actions.Cancel()
										}
									}))
									if finishOK {
										ant.Button("完成本次运行", ant.Disabled(finishBtn.Disabled), ant.OnClick(func() {
											if actions.RunAction != nil {
												actions.RunAction(DetailActionFinish)
											}
										}))
									}
								})
							})
						})
					})
				})
			})
		})
	})
}

// m3SessionLabel 生成会话条按钮的纯文本标签：会话 ID、生命周期状态（已关闭/已冻结/草稿）与可选 run 状态。
// active 标识由按钮主色样式表达，不写入标签；文案只陈述投影事实，不改变 M1 的会话/冻结语义。
func m3SessionLabel(s SessionView) string {
	label := s.ID
	switch {
	case s.Closed:
		label += "·已关闭"
	case s.Frozen:
		label += "·已冻结"
	default:
		label += "·草稿"
	}
	if s.Run.Status != "" {
		label += "·" + s.Run.Status
	}
	return label
}

func renderM3ChatPanel(v M3View, actions M3Actions, cardSigs *m3CardSignals) {
	ui.Column().Style(style.Grow(1), style.Gap(8)).Children(func() {
		// 成员头像横条：点击头像打开该成员详情。
		if len(v.Members) > 0 {
			ui.Row().Style(style.Gap(10)).Children(func() {
				for _, mb := range v.Members {
					member := mb
					ui.Column().Style(style.Gap(2)).Children(func() {
						ant.Avatar(member.Label, ant.AvatarSize(ant.Middle)).OnClick(func() {
							if actions.OpenMember != nil {
								actions.OpenMember(member.MemberID)
							}
						})
						ant.Button(member.Label, ant.ButtonText(), ant.Size(ant.Small), ant.OnClick(func() {
							if actions.OpenMember != nil {
								actions.OpenMember(member.MemberID)
							}
						}))
					})
				}
			})
		}
		// 卡片区：位于成员头像条之后、群聊消息流之前；无卡且无待确认区时完全不建节点
		// （无「空卡片」占位）。P4b 渲染 pending+CanAnswer 问题回答控件；P4c 渲染 approval/merge/
		// abandon 的需确认入口与二次确认区；P4d-1 渲染 review 的非危险 retry 直发按钮（不进入确认区）；
		// P4d-2 渲染 approval/merge 的附加危险 rework（manual.rework）需确认入口（可与 approve/merge 共存）；
		// 仅作为 action 名的 "manual.rework"、无 rework 动作与未知动作不渲染、不发送。
		if m3ShouldRenderCards(v.Cards) || v.CardConfirm != nil {
			renderM3Cards(v, actions, cardSigs)
		}
		consoleCard("群聊消息流", func() {
			ui.ScrollView().Style(style.Width(style.Fill), style.MaxHeight(380)).Children(func() {
				ui.Column().Style(style.Gap(8), style.Padding(4)).Children(func() {
					for _, b := range v.Bubbles {
						bub := b
						renderM3Bubble(bub, v.Layout.BubbleMaxWidth, actions)
					}
					if len(v.Bubbles) == 0 {
						ant.Paragraph("暂无群聊消息：在底部输入任务说明后发送首条指令。", ant.TextSecondary())
					}
				})
			})
		})
	})
}

func renderM3Bubble(b BubbleView, maxW int, actions M3Actions) {
	m := b.Message
	if m.Author == "system" {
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

	memberID := m.Author
	if maxW <= 0 {
		maxW = 640
	}
	ui.Row().Style(style.Gap(8), style.Align(style.Start)).Children(func() {
		if memberID != "user" {
			ant.Avatar(b.AuthorName, ant.AvatarSize(ant.Small)).OnClick(func() {
				if actions.OpenMember != nil {
					actions.OpenMember(memberID)
				}
			})
		}
		ui.Column().Style(style.Gap(2), style.MaxWidth(maxW)).Children(func() {
			ui.Row().Style(style.Gap(6)).Children(func() {
				if memberID != "user" {
					ant.Button(b.AuthorName, ant.ButtonText(), ant.Size(ant.Small), ant.OnClick(func() {
						if actions.OpenMember != nil {
							actions.OpenMember(memberID)
						}
					}))
				} else {
					ant.Paragraph(b.AuthorName, ant.TextStrong())
				}
				ant.Paragraph(fmt.Sprintf("run=%s · %s", m.RunID, m.Kind), ant.TextSecondary())
			})
			consoleCard("", func() {
				if b.Summary != "" && b.Summary != b.BodyText {
					ant.Paragraph(b.Summary, ant.TextStrong())
				}
				ant.Paragraph(b.BodyText)
				if len(b.Refs) > 0 {
					ant.Paragraph("refs: "+strings.Join(b.Refs, ", "), ant.TextSecondary())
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
					if memberID != "user" && actions.OpenBubble != nil {
						ant.Button("查看详情", ant.Size(ant.Small), ant.OnClick(func() {
							actions.OpenBubble(m.ID)
						}))
					}
				})
			}).Style(style.Background(consoleBgRaised))
		})
	})
}

func renderM3DetailPanel(v M3View, filterSig *ui.Signal[string], actions M3Actions) {
	consoleCard(v.DetailTitle, func() {
		ui.Column().Style(style.Gap(6), style.Width(style.Fill)).Children(func() {
			ui.Row().Style(style.Gap(8)).Children(func() {
				ant.Button("← 返回群聊", ant.Primary(), ant.OnClick(func() {
					if actions.CloseDetail != nil {
						actions.CloseDetail()
					}
				}))
				ant.Tag(v.DetailPresentation, ant.TagPrimary())
			})
			ant.Paragraph(fmt.Sprintf("模式=%s · RunID=%s · MemberID=%s · StepID=%s", v.DetailPresentation, v.DetailView.RunID, v.DetailView.MemberID, v.DetailView.StepID), ant.TextSecondary())
			if v.DetailView.Meta.Cwd != "" {
				ant.Paragraph("cwd: "+v.DetailView.Meta.Cwd, ant.TextSecondary())
			}
			ant.Alert(v.DetailView.Stop.Label, ant.AlertType(alertTypeForSeverity(v.DetailView.Stop.Severity)), ant.AlertDescription(v.DetailView.Stop.WarningBanner))

			filterOpts := append([]string(nil), v.DetailView.FilterOptions...)
			if len(filterOpts) == 0 {
				filterOpts = []string{"all", "tool", "text", "error"}
			}
			ant.Select(filterSig, filterOpts, ant.OnChange(func() {
				if actions.DetailFilter != nil {
					actions.DetailFilter(filterSig.Peek())
				}
			}))
			ui.Row().Style(style.Gap(6)).Children(func() {
				ant.Button("上一页", ant.Size(ant.Small), ant.OnClick(func() {
					if actions.DetailPrevPage != nil {
						actions.DetailPrevPage()
					}
				}))
				ant.Paragraph(fmt.Sprintf("第 %d 页（共 %d 条）", v.DetailView.Page, v.DetailView.Total), ant.TextSecondary())
				ant.Button("下一页", ant.Size(ant.Small), ant.OnClick(func() {
					if actions.DetailNextPage != nil {
						actions.DetailNextPage()
					}
				}))
			})

			// 详情动作按钮（固定 4 个，无「暂停」），禁用时显示原因文本。
			ui.Row().Style(style.Gap(6)).Children(func() {
				for _, b := range v.DetailView.Actions {
					btn := b
					if btn.Hidden {
						continue
					}
					ant.Button(btn.Label, ant.Disabled(btn.Disabled), ant.Size(ant.Small), ant.OnClick(func() {
						if actions.DetailAction != nil {
							actions.DetailAction(btn.ID)
						}
					}))
				}
			})
			for _, b := range v.DetailView.Actions {
				if b.Disabled && b.Reason != "" {
					ant.Paragraph(b.Label+" 禁用："+b.Reason, ant.TextWarning())
				}
			}
			ui.ScrollView().Style(style.Width(style.Fill), style.MaxHeight(300)).Children(func() {
				ui.Column().Style(style.Gap(4)).Children(func() {
					for _, it := range v.DetailView.Items {
						mark := ""
						if it.Truncated {
							mark = " [已截断]"
						}
						if it.IsDiagnostic {
							mark += " [仅诊断]"
						}
						ant.Paragraph(fmt.Sprintf("#%d [%s] %s%s", it.Seq, it.Kind, it.Body, mark), ant.TextSecondary())
					}
				})
			})
		})
	})
}

func alertTypeForSeverity(sev string) ant.Status {
	switch sev {
	case "ok":
		return ant.StatusSuccess
	case "danger":
		return ant.StatusError
	default:
		return ant.StatusWarning
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// RunM3DesktopApp 通过 mygo-antdesign v2 渲染 M3 群聊桌面窗口并进入主循环。
// 仅由 cmd/coagents 主入口调用；普通测试不得调用本函数。
func RunM3DesktopApp(title string, c *M3Controller) error {
	mygo.App.SetLocale("zh-Hans")
	var win *mygo.Window
	stopCh := make(chan struct{})
	mygo.App.WhenReady(func() {
		win = mygo.NewWindow(mygo.WindowOptions{
			Title:     title,
			Width:     1280,
			Height:    860,
			MinWidth:  640,
			MinHeight: 560,
			Content:   ui.View(buildM3DesktopView(c, func() *mygo.Window { return win }, stopCh)),
		})
		win.OnClosed(func() { close(stopCh) })
	})
	return mygo.App.Run()
}
