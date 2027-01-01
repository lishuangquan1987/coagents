package ui

import (
	"fmt"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// renderConsoleComposer 渲染固定贴底的输入坞（横向紧凑布局）：
//   - 顶行：小号“发送消息”标签 + 队列/运行态动态提示 + 取消/完成禁用原因（各自 DynamicOn 签名）；
//   - 主行：多行输入（Grow、最小宽 240、最小高 72；4 行 ≈82px） + 右侧动作列（发送、取消运行、完成本次运行，
//     底对齐）。整坞高度目标 104–120px（paddingY3 + 顶行 + gap2 + 4 行输入；实测约 118px）。
//
// 保持既有信号/刷新不变量：TextArea 只构建一次，placeholder 仍绑定 initial（动态运行提示在顶行显示，
// 不重建控件）；“发送”仍是静态按钮（跨动作状态变化不丢按压），取消/完成按钮仍只在各自 DynamicOn
// 内按 m3FooterActionsSignature 重建；按钮顺序/回调语义不变。
func renderConsoleComposer(initial M3View, snapshot func() M3View, actions M3Actions, promptSig *ui.Signal[string]) {
	ui.Column().Style(
		style.Width(style.Fill), style.PaddingX(12), style.PaddingY(3), style.Gap(2),
		style.Background(consoleBgSurface), style.Radius(10), style.BorderWidth(1), style.BorderColor(consoleBorder),
	).Children(func() {
		// 顶行状态提示：所有提示按文本自然换行，不占多行固定高度；运行态内容与控制器真实拒绝语义一致。
		ui.Row().Style(style.Gap(10), style.Wrap(true), style.Align(style.Center)).Children(func() {
			ant.Paragraph("发送消息", ant.TextSecondary()).Style(style.FontSize(12), style.FontWeight(600), style.TextColor(consoleTextPrimary))
			ui.Dynamic(func() {
				v := snapshot()
				if v.DraftInput != promptSig.Peek() {
					promptSig.Set(v.DraftInput)
				}
				if len(v.QueuedInputs) > 0 {
					ant.Paragraph(fmt.Sprintf("待发送 %d 条消息（运行中追加尚未接线，不会自动发送）", len(v.QueuedInputs)), ant.TextSecondary()).Style(style.FontSize(12))
				}
				// 运行态与空闲态的输入提示不同，而 TextArea 的 placeholder 只能构建期绑定 initial
				// （重建会丢焦点/草稿信号）；因此仅在当前真实提示与 initial 不同时显示动态提示：
				// 空闲初始不重复，运行中/运行结束后立即可见真实文案。
				// 运行态始终显示提示（即便建窗时已处于 running、initial 也是运行文案）；空闲仅在
				// placeholder 与 initial 不同（运行→空闲）时显示，避免空闲初始重复。
				if v.Layout.InputPlaceholder != "" && (v.Layout.InputPlaceholder != initial.Layout.InputPlaceholder || v.Running) {
					ant.Paragraph(v.Layout.InputPlaceholder, ant.TextSecondary()).Style(style.FontSize(12))
				}
			})
			ui.DynamicOn(func() string { return m3FooterActionsSignature(snapshot()) }, func(string) {
				v := snapshot()
				cancelBtn, cancelOK := detailActionButton(v.Buttons, DetailActionCancel)
				if !cancelOK {
					// 空闲无 run 时取消按钮仍保留禁用态；给一行短原因，避免无解释的灰按钮。
					ant.Paragraph("当前没有正在运行的任务", ant.TextSecondary()).Style(style.FontSize(12))
				} else if cancelBtn.Disabled && cancelBtn.Reason != "" {
					ant.Paragraph("取消运行禁用："+cancelBtn.Reason, ant.TextSecondary()).Style(style.FontSize(12))
				}
			})
			ui.DynamicOn(func() string { return m3FooterActionsSignature(snapshot()) }, func(string) {
				v := snapshot()
				finishBtn, finishOK := detailActionButton(v.Buttons, DetailActionFinish)
				if finishOK && finishBtn.Disabled && finishBtn.Reason != "" {
					ant.Paragraph("完成本次运行禁用："+finishBtn.Reason, ant.TextSecondary()).Style(style.FontSize(12))
				}
			})
		})

		// 主行：输入在左并自适应占满，动作列在右并底对齐；窄窗下 Wrap 允许动作列换到下一行而不碰撞。
		ui.Row().Style(style.Width(style.Fill), style.Gap(10), style.Align(style.End), style.Wrap(true)).Children(func() {
			ant.TextArea(promptSig, ant.TextAreaRows(4), ant.Placeholder(initial.Layout.InputPlaceholder), ant.OnChange(func() {
				if actions.SetDraftInput != nil {
					actions.SetDraftInput(promptSig.Peek())
				}
			})).Style(style.Grow(1), style.MinWidth(240), style.MinHeight(72))
			ui.Column().Style(style.Gap(6), style.Align(style.End)).Children(func() {
				ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
					// “发送”保持静态 Row 子节点（跨 tick 动作状态变化不重建，按压不丢）；取消/完成按钮
					// 仍在 DynamicOn 内按签名重建，且按钮顺序与既有行为一致。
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
						ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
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
}
