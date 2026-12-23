package ui

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/style"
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
		ant.Apply(ant.Light())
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
		ant.Apply(ant.Light())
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

	ui.Column().Style(style.Padding(12), style.Gap(10), style.Width(style.Fill), style.Height(style.Fill)).Children(func() {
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
