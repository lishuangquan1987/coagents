package ui

import (
	"fmt"
	"sort"
	"strings"

	"coagents/internal/agent"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// m3CardGateUnknownText 是 ReviewGate 分片进度未知时唯一的进度文案：
// 只说明当前进程无法得知收齐情况，不显示任何计数（如 0/N）或「已收齐」。
const m3CardGateUnknownText = "分片收齐进度未知（重启/候选变更，需重收）"

// m3ShouldRenderCards 仅在有卡片时渲染卡片区；无卡时完全不建节点，不显示空占位。
func m3ShouldRenderCards(cards []CardView) bool {
	return len(cards) > 0
}

// m3CardSignals 在一次 renderM3Root 控件树生命周期内按 cardID/questionID 与 cardID/action 复用输入信号：
// ui.Dynamic 每次 snapshot 都会重跑渲染函数，若每次新建 Signal 会丢失用户正在输入的内容与焦点。
// 信号只保存控件当前文本，不承载业务事实；值变化通过 M3Actions 交给控制器草稿。
type m3CardSignals struct {
	texts          map[string]*ui.Signal[string]
	confirmReasons map[string]*ui.Signal[string]
	reviewedDiffs  map[string]*ui.Signal[bool]
}

func newM3CardSignals() *m3CardSignals {
	return &m3CardSignals{
		texts:          map[string]*ui.Signal[string]{},
		confirmReasons: map[string]*ui.Signal[string]{},
		reviewedDiffs:  map[string]*ui.Signal[bool]{},
	}
}

func m3CardSignalKey(cardID, sub string) string { return cardID + "\x00" + sub }

func (s *m3CardSignals) questionText(cardID, questionID string) *ui.Signal[string] {
	key := m3CardSignalKey(cardID, questionID)
	sig := s.texts[key]
	if sig == nil {
		sig = ui.NewSignal("")
		s.texts[key] = sig
	}
	return sig
}

func (s *m3CardSignals) confirmReason(cardID, action string) *ui.Signal[string] {
	key := m3CardSignalKey(cardID, action)
	sig := s.confirmReasons[key]
	if sig == nil {
		sig = ui.NewSignal("")
		s.confirmReasons[key] = sig
	}
	return sig
}

func (s *m3CardSignals) reviewedDiff(cardID, action string) *ui.Signal[bool] {
	key := m3CardSignalKey(cardID, action)
	sig := s.reviewedDiffs[key]
	if sig == nil {
		sig = ui.NewSignal(false)
		s.reviewedDiffs[key] = sig
	}
	return sig
}

// retain 丢弃当前视图已不存在/不再渲染的卡片的输入信号，避免长会话中 map 只增不减：
//   - 文本信号只为「pending 且可答、无 Options」的问题保留（与 renderM3QuestionControls 的输入集合一致）；
//   - 确认原因/复核信号只为当前 pendingConfirm（View.CardConfirm 非空）保留——确认失败/陈旧时
//     pendingConfirm 仍在、View.CardConfirm 仍非空，所以已输入原因不会被误删；
//   - controller 的 cardDrafts/pendingConfirm 才是权威输入；信号被清后下一次渲染会按 View 重建并回填。
func (s *m3CardSignals) retain(cards []CardView, confirm *CardConfirmView) {
	if s == nil {
		return
	}
	keepText := make(map[string]struct{})
	for _, card := range cards {
		if card.Kind != CardKindQuestion || card.Status != "pending" || card.Question == nil {
			continue
		}
		if ok, _ := m3QuestionAnswerable(card); !ok {
			continue
		}
		for _, q := range card.Question.Questions {
			if len(q.Options) == 0 {
				keepText[m3CardSignalKey(card.ID, q.ID)] = struct{}{}
			}
		}
	}
	for key := range s.texts {
		if _, ok := keepText[key]; !ok {
			delete(s.texts, key)
		}
	}
	keepConfirm := ""
	if confirm != nil {
		keepConfirm = m3CardSignalKey(confirm.CardID, confirm.Action)
	}
	for key := range s.confirmReasons {
		if key != keepConfirm {
			delete(s.confirmReasons, key)
		}
	}
	for key := range s.reviewedDiffs {
		if key != keepConfirm {
			delete(s.reviewedDiffs, key)
		}
	}
}

// renderM3Cards 按 provider 顺序渲染卡片与控制器待确认区。
// 只读事实来自 Card 的只读字段；P4b 对 pending+CanAnswer 的问题卡渲染回答控件；P4c/P4d-2 对 approval 的
// approve、merge 的 merge、abandon 的 abandon 与 approval/merge 的附加 rework 渲染「需确认」入口（首次
// 点击只走 actions.CardAction 建立对应动作的确认，不发送），并在 v.CardConfirm 非空时渲染二次确认区
// （异步提交期间按 v.CardSubmitting 禁用按钮/输入并显示对应「正在提交…」文案）；P4d-1 对 review 的
// retry 渲染非危险直发按钮（不显示「需确认」，点击直接走 actions.CardAction 同步提交 rework.retry）；
// answer 由问题提交控件承载；manual.rework 作为 action 名与未知动作不渲染也不执行。sigs 为 nil 时临时
// 创建（仅 RenderM3Desktop 静态快照）。
func renderM3Cards(v M3View, actions M3Actions, sigs *m3CardSignals) {
	if sigs == nil {
		sigs = newM3CardSignals()
	}
	// 每次快照按当前 cards/confirm 清理陈旧信号 key；controller 草稿/确认才是权威输入来源。
	sigs.retain(v.Cards, v.CardConfirm)
	for _, card := range v.Cards {
		renderM3Card(card, v.CardSubmitting, actions, sigs)
	}
	if v.CardConfirm != nil {
		renderM3CardConfirm(*v.CardConfirm, v.CardSubmitting, actions, sigs)
	} else if v.CardSubmitting != nil {
		// 提交完成与 pending 清空之间/或 provider 暂未刷新时仍展示等待态，避免没有任何反馈。
		renderM3CardSubmitting(*v.CardSubmitting)
	}
}

func renderM3Card(card CardView, submitting *CardSubmittingView, actions M3Actions, sigs *m3CardSignals) {
	ant.Card(m3CardTitle(card), func() {
		ui.Column().Style(style.Gap(4), style.Width(style.Fill)).Children(func() {
			ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
				for _, tag := range m3CardTags(card) {
					ant.Tag(tag.Label, tag.Color)
				}
			})
			if card.Summary != "" {
				ant.Paragraph(card.Summary, ant.TextStrong())
			}
			if card.Reason != "" {
				ant.Paragraph("原因："+card.Reason, ant.TextSecondary())
			}
			// 可回答的问题卡：题面、选项/输入与提交按钮由交互区统一渲染，不再重复只读题面行。
			if card.Kind == CardKindQuestion && card.Status == "pending" && card.Question != nil {
				if ok, _ := m3QuestionAnswerable(card); ok {
					renderM3QuestionControls(card, actions, sigs)
					return
				}
			}
			for _, line := range m3CardBodyLines(card) {
				ant.Paragraph(line)
			}
			// 不可回答的 pending 问题卡保留只读题面，并显示禁用的提交按钮与真实的 AnswerReason。
			if card.Kind == CardKindQuestion && card.Status == "pending" && card.Question != nil {
				renderM3QuestionDisabled(card)
				return
			}
			switch card.Kind {
			case CardKindReview:
				renderM3CardRetryAction(card, actions)
			case CardKindApproval, CardKindMerge, CardKindAbandon:
				renderM3CardDangerAction(card, submitting, actions)
			}
		})
	}, ant.CardSize(ant.Small), ant.CardBordered(true))
}

// m3QuestionHeading 生成问题互动区的题目标题：包含题号（如有）与原文题面；空题面明确说明。
// 它不拼 blocking/选项等附加文案——blocking 由独立标签表达，选项由独立按钮表达。
func m3QuestionHeading(q QuestionSpec) string {
	text := strings.TrimSpace(q.Text)
	if text == "" {
		text = "（题目文本为空）"
	}
	if q.ID != "" {
		text = "[" + q.ID + "] " + text
	}
	return text
}

// renderM3QuestionControls 渲染可回答 pending 问题卡：每题题面+blocking 标记、选项按钮（选中态来自
// View.Card.DraftAnswers）或自由文本输入，底部一个「提交回答」按钮调用 actions.SubmitCardAnswer。
// 选项点击写草稿 SetCardAnswer(cardID, qID, option)；文本输入 OnChange 写原文草稿。所有 Engine
// 校验/提交/状态变化都在控制器里发生，这里不直接调用 sink、不改任何业务状态。
func renderM3QuestionControls(card CardView, actions M3Actions, sigs *m3CardSignals) {
	q := card.Question
	for _, item := range q.Questions {
		question := item
		ui.Column().Style(style.Gap(4)).Children(func() {
			ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
				ant.Paragraph(m3QuestionHeading(question))
				if question.Blocking {
					ant.Tag("阻塞", ant.TagWarning())
				} else {
					ant.Tag("可选", ant.TagCyan())
				}
			})
			if len(question.Options) > 0 {
				draft := ""
				if card.DraftAnswers != nil {
					draft = card.DraftAnswers[question.ID]
				}
				ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
					for _, opt := range question.Options {
						option := opt
						selected := m3QuestionOptionSelected(draft, option)
						label := option
						if selected {
							label = "✓ " + option
						}
						click := ant.OnClick(func() {
							if actions.SetCardAnswer != nil {
								actions.SetCardAnswer(card.ID, question.ID, option)
							}
						})
						if selected {
							ant.Button(label, ant.Primary(), click)
						} else {
							ant.Button(label, ant.ButtonText(), click)
						}
					}
				})
			} else {
				sig := sigs.questionText(card.ID, question.ID)
				// 以 View 的草稿为准同步信号：成功提交/会话切换清空草稿后，残留的输入文本也会被清掉；
				// 用户输入时 OnChange 已先更新信号并写入控制器草稿，下一次快照两者相同，不会覆盖光标内容。
				if want := card.DraftAnswers[question.ID]; sig.Peek() != want {
					sig.Set(want)
				}
				ant.TextArea(sig, ant.TextAreaRows(2), ant.Placeholder("输入回答（原文提交）"), ant.OnChange(func() {
					if actions.SetCardAnswer != nil {
						actions.SetCardAnswer(card.ID, question.ID, sig.Peek())
					}
				}))
			}
		})
	}
	ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
		ant.Button("提交回答", ant.Primary(), ant.OnClick(func() {
			if actions.SubmitCardAnswer != nil {
				actions.SubmitCardAnswer(card.ID)
			}
		}))
		ant.Paragraph("提交前由界面校验 blocking/选项；成功后清空草稿并等待 Engine 刷新真实状态。", ant.TextSecondary())
	})
}

// renderM3QuestionDisabled 渲染 pending 但当前不可回答（CanAnswer=false 或 answer 动作禁用）的问题卡：
// 不显示任何输入或可点提交，只显示禁用的「提交回答」按钮与真实禁用原因（优先 Question.AnswerReason）。
func renderM3QuestionDisabled(card CardView) {
	_, reason := m3QuestionAnswerable(card)
	reason = m3NonEmpty(reason, "当前问题卡不可回答")
	ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
		ant.Button("提交回答", ant.Primary(), ant.Disabled(true))
		ant.Paragraph("回答不可用："+reason, ant.TextSecondary())
	})
}

// renderM3CardRetryAction 渲染 review 卡的 P4d-1 retry（rework.retry）入口：只取 m3CardRenderActions
// 允许的唯一 retry 动作；retry 是非危险动作，不显示「需确认」，点击直接调用 actions.CardAction(card.ID,
// btn.Action) 由控制器同步发送，不建确认区。Enabled 且绑定完整时显示可点按钮（label 优先用 Engine 的
// btn.Label）；disabled 时显示禁用按钮 + 真实 DisabledReason（为空用通用禁用文案）；Enabled 但缺绑定/
// 无动作/错误 CommandKind 不渲染。这里只接线回调，不直接调用 sink、不改任何业务状态。
func renderM3CardRetryAction(card CardView, actions M3Actions) {
	buttons := m3CardRenderActions(card)
	if len(buttons) == 0 {
		return
	}
	btn := buttons[0]
	label := m3NonEmpty(btn.Label, m3CardActionLabel(btn.Action))
	if btn.Enabled {
		ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
			ant.Button(label, ant.Primary(), ant.OnClick(func() {
				if actions.CardAction != nil {
					actions.CardAction(card.ID, btn.Action)
				}
			}))
			ant.Paragraph("点击后直接提交重试打回，结果以 Engine 刷新为准。", ant.TextSecondary())
		})
		return
	}
	_, _, reason := m3RetryActionState(card)
	reason = m3NonEmpty(reason, btn.DisabledReason, m3RetryDisabledFallbackReason)
	ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
		ant.Button(label, ant.Disabled(true))
		ant.Paragraph("重试打回不可用："+reason, ant.TextSecondary())
	})
}

// renderM3CardDangerAction 渲染 approval/merge/abandon 卡的 Engine 危险动作入口：遍历
// m3CardRenderActions 返回的全部动作按钮（approval 为 approve + rework、merge 为 merge + rework、
// abandon 仅 abandon；顺序保持既有主动作在前、rework 在后），每个动作各自独立渲染/禁用/给出真实原因；
// 其它动作（answer/retry/unknown）一律不渲染。状态校验通过时显示「需确认」按钮，点击只调用
// actions.CardAction(card.ID, action) 打开对应动作的确认区，绝不直接发送或自动勾选 ReviewedDiff；
// disabled 时显示禁用按钮与真实原因（无原因或目标不完整不显示按钮）；已放弃/已发布/审批已终结的卡
// 只读展示（m3CardRenderActions 返回空）。异步提交中（CardSubmitting 同卡）：正在提交的动作显示禁用
// 的「正在提交…」入口；同卡其它危险动作也禁用（controller 的顶层 guard 会拒绝重入），避免误导可点。
func renderM3CardDangerAction(card CardView, submitting *CardSubmittingView, actions M3Actions) {
	buttons := m3CardRenderActions(card)
	if len(buttons) == 0 {
		return
	}
	for _, btn := range buttons {
		renderM3CardDangerActionButton(card, btn, submitting, actions)
	}
}

// renderM3CardDangerActionButton 渲染单张卡上的单个危险动作按钮（见 renderM3CardDangerAction）。
func renderM3CardDangerActionButton(card CardView, btn CardButton, submitting *CardSubmittingView, actions M3Actions) {
	label := m3NonEmpty(btn.Label, m3CardActionLabel(btn.Action))
	// 该卡动作正在异步提交：显示禁用的「正在提交…」按钮，禁止重复点击（controller 也会拒绝重入）。
	if m3CardDangerActionSubmitting(card, btn, submitting) {
		ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
			ant.Button(label+"（需确认）", ant.Danger(), ant.Disabled(true))
			ant.Paragraph(m3CardSubmittingTextFor(btn.Action), ant.TextSecondary())
		})
		return
	}
	// 同卡其它危险动作正在异步提交：本动作同样禁用并说明等待（controller 顶层 guard 本会拒绝）。
	if submitting != nil && submitting.CardID == card.ID {
		ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
			ant.Button(label+"（需确认）", ant.Danger(), ant.Disabled(true))
			ant.Paragraph("同卡片其它动作"+m3CardSubmittingTextFor(submitting.Action)+"，请稍候。", ant.TextSecondary())
		})
		return
	}
	_, ready, reason := m3CardActionState(card, btn.Action)
	actionLabel := m3CardActionLabel(btn.Action)
	if !ready {
		ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
			ant.Button(label+"（需确认）", ant.Danger(), ant.Disabled(true))
			ant.Paragraph(actionLabel+"不可用："+m3NonEmpty(reason, btn.DisabledReason, "当前动作不可用"), ant.TextSecondary())
		})
		return
	}
	ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
		ant.Button(label+"（需确认）", ant.Danger(), ant.OnClick(func() {
			if actions.CardAction != nil {
				actions.CardAction(card.ID, btn.Action)
			}
		}))
		ant.Paragraph("首次点击只打开确认区，不发送命令；需填写原因并再次确认。", ant.TextSecondary())
	})
}

// m3CardConfirmTargetLines 生成确认区展示的目标摘要（纯文本、可测）：「目标卡片」标题 + 各动作的精确目标。
//   - abandon 保留 StepID/成员/步骤状态（多个 abandon 卡常共用同一标题，必须靠它们区分确认目标）；
//   - approve 展示 exact CandidateSHA 与必须勾选「我已复核差异」的人工复核提示；
//   - merge 展示 exact CandidateSHA/ExpectedDigest/ManualOnly/WorkMode；
//   - rework 展示 exact CandidateSHA（merge 宿主另展示冻结的 ExpectedDigest/ManualOnly/WorkMode）与
//     「人工打回需填原因、无需 ReviewedDiff」提示；
//   - 四种动作都展示首次点击时冻结的 RunID/PackageID（非空时）。
//
// 展示内容即用户实际授权的目标；ConfirmCardAction 会逐项与最新 View 重算值比对，任一变化即拒绝发送。
func m3CardConfirmTargetLines(c CardConfirmView) []string {
	lines := make([]string, 0, 8)
	if title := strings.TrimSpace(c.Title); title != "" {
		lines = append(lines, "目标卡片："+title)
	}
	appendBinding := func(label, value string) {
		if strings.TrimSpace(value) != "" {
			lines = append(lines, label+"："+value)
		}
	}
	appendBinding("RunID", c.RunID)
	appendBinding("PackageID", c.PackageID)
	switch c.Action {
	case m3CardActionApprove:
		appendBinding("CandidateSHA", c.CandidateSHA)
		lines = append(lines, "人工复核：必须勾选「我已复核差异」（ReviewedDiff=true）")
	case m3CardActionMerge:
		appendBinding("CandidateSHA", c.CandidateSHA)
		appendBinding("ExpectedDigest", c.ExpectedDigest)
		lines = append(lines, "ManualOnly："+m3BoolText(c.ManualOnly))
		lines = append(lines, "WorkMode："+m3NonEmpty(c.WorkMode, "（未提供）"))
	case m3CardActionRework:
		appendBinding("CandidateSHA", c.CandidateSHA)
		appendBinding("ExpectedDigest", c.ExpectedDigest)
		if c.WorkMode != "" {
			lines = append(lines,
				"ManualOnly："+m3BoolText(c.ManualOnly),
				"WorkMode："+c.WorkMode,
			)
		}
		lines = append(lines, "人工打回：必须填写原因（按原文提交）；无需勾选 ReviewedDiff（manual.rework 不发送该字段）")
	case m3CardActionAbandon:
		parts := make([]string, 0, 3)
		if id := strings.TrimSpace(c.StepID); id != "" {
			parts = append(parts, "StepID："+id)
		}
		if member := strings.TrimSpace(c.MemberID); member != "" {
			parts = append(parts, "成员："+member)
		}
		if status := strings.TrimSpace(c.StepStatus); status != "" {
			parts = append(parts, "步骤状态："+status)
		}
		if len(parts) > 0 {
			lines = append(lines, strings.Join(parts, " · "))
		}
	default:
		appendBinding("StepID", c.StepID)
		appendBinding("CandidateSHA", c.CandidateSHA)
		appendBinding("ExpectedDigest", c.ExpectedDigest)
	}
	return lines
}

// renderM3CardConfirm 渲染控制器持有的危险动作确认区（approve/merge/abandon/rework）：Alert 警告 +
// 目标摘要（m3CardConfirmTargetLines）+ CommandKind/动作 + 必填原因 TextArea（OnChange →
// SetConfirmReason）+ 仅 approve 的 ReviewedDiff Checkbox（OnChange → SetReviewedDiff）+ 确认/取消按钮。
// 确认按钮只调用 ConfirmCardAction，由控制器重新校验最新卡片/动作/冻结目标（候选/摘要/步骤/RunID/
// PackageID）/原因/复核勾选后才发送；取消只调用 CancelCardConfirm，不发任何命令。重渲染/关闭/超时
// 不会自动确认或自动勾选；merge/abandon/rework 不渲染 checkbox，也绝不发送 ReviewedDiff。
// submitting 非 nil 且匹配当前确认时（默认层异步 approve/merge/rework 提交中）：显示对应「正在提交…」
// Alert，禁用原因/复核输入与确认/取消按钮；是否完成以下一次 View 刷新为准。
func renderM3CardConfirm(confirm CardConfirmView, submitting *CardSubmittingView, actions M3Actions, sigs *m3CardSignals) {
	label := m3NonEmpty(confirm.Label, m3CardActionLabel(confirm.Action))
	isSubmitting := m3CardConfirmSubmitting(confirm, submitting)
	submittingText := m3CardSubmittingTextFor(confirm.Action)
	ant.Card("确认卡片动作："+label, func() {
		ui.Column().Style(style.Gap(6), style.Width(style.Fill)).Children(func() {
			ant.Alert("危险动作需要二次确认", ant.AlertType(ant.StatusWarning), ant.AlertDescription(
				"此操作只会在点击「确认提交」后发送；取消、关闭或重渲染都不会自动确认。"))
			if isSubmitting {
				ant.Alert(submittingText, ant.AlertType(ant.StatusWarning), ant.AlertDescription(
					"命令已发出，正在等待 Engine 结果；提交期间按钮与输入已禁用，请勿重复点击，结果以下一次刷新为准。"))
			}
			for _, line := range m3CardConfirmTargetLines(confirm) {
				ant.Paragraph(line, ant.TextStrong())
			}
			ant.Paragraph("动作：" + label + "（action=" + confirm.Action + "）")
			if confirm.CommandKind != "" {
				ant.Paragraph("确认后提交命令：" + confirm.CommandKind)
			}
			switch confirm.Action {
			case m3CardActionApprove:
				ant.Paragraph("提示：人工复核放行只登记 ManualOnly 待验收候选与人工证据，不冒充自动审查通过，也不会直接合并；登记成功后仍需另行确认合并。", ant.TextSecondary())
				ant.Paragraph("提示：必须勾选「我已复核差异」并填写原因；未勾选时点击确认会被拒绝且不会发送。", ant.TextSecondary())
			case m3CardActionMerge:
				ant.Paragraph("提示：确认合并会按以上精确 CandidateSHA 与 ExpectedDigest 执行一次真实 Git 合并；是否已发布以下一次 Engine 刷新为准，不在本地标记。", ant.TextSecondary())
			case m3CardActionRework:
				ant.Paragraph("提示：人工打回会先取消该包在飞的写者并等待停止证据，再由 Engine 决定是否派发同成员的续改步骤；是否生效以下一次 Engine 刷新为准，不在本地标记成功。", ant.TextSecondary())
				ant.Paragraph("提示：人工打回必须填写原因；不要求也不发送 ReviewedDiff（无需勾选「我已复核差异」）。", ant.TextSecondary())
			case m3CardActionAbandon:
				ant.Paragraph("提示：放弃等待只保留墓碑与写域阻断，不等于停止已证实；提交后是否生效以下一次 Engine 刷新为准。", ant.TextSecondary())
			}
			ant.Paragraph("操作者标签固定为 local-user（本地单用户审计标签，非安全身份认证）。", ant.TextSecondary())
			if confirm.NeedReason {
				sig := sigs.confirmReason(confirm.CardID, confirm.Action)
				if sig.Peek() != confirm.Reason {
					sig.Set(confirm.Reason)
				}
				ant.Paragraph("原因（必填，按原文提交）", ant.TextStrong())
				ant.TextArea(sig, ant.TextAreaRows(2), ant.Placeholder("填写原因…"), ant.Disabled(isSubmitting), ant.OnChange(func() {
					if actions.SetConfirmReason != nil {
						actions.SetConfirmReason(sig.Peek())
					}
				}))
				if strings.TrimSpace(confirm.Reason) == "" {
					ant.Paragraph("原因不能为空或只含空白；此时点击确认会被拒绝且不会发送。", ant.TextSecondary())
				}
			}
			// ReviewedDiff 只属于 approve：必须由真实复选信号写入，默认 false、不自动勾选；merge/abandon/rework
			// 即使确认快照误标 NeedReviewedDiff 也不渲染 checkbox，确认时忽略该值。
			if confirm.Action == m3CardActionApprove {
				sig := sigs.reviewedDiff(confirm.CardID, confirm.Action)
				if sig.Peek() != confirm.ReviewedDiff {
					sig.Set(confirm.ReviewedDiff)
				}
				ant.Checkbox(sig, "我已复核差异（必选）", ant.Disabled(isSubmitting), ant.OnChange(func() {
					if actions.SetReviewedDiff != nil {
						actions.SetReviewedDiff(sig.Peek())
					}
				}))
				if !confirm.ReviewedDiff {
					ant.Paragraph("必须勾选已复核差异（ReviewedDiff=true）；未勾选时点击确认会被拒绝且不会发送。", ant.TextSecondary())
				}
			}
			ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
				confirmLabel := "确认提交"
				if isSubmitting {
					confirmLabel = "正在提交…"
				}
				ant.Button(confirmLabel, ant.Danger(), ant.Disabled(isSubmitting), ant.OnClick(func() {
					if actions.ConfirmCardAction != nil {
						actions.ConfirmCardAction(confirm.CardID, confirm.Action)
					}
				}))
				ant.Button("取消", ant.Disabled(isSubmitting), ant.OnClick(func() {
					if actions.CancelCardConfirm != nil {
						actions.CancelCardConfirm()
					}
				}))
			})
		})
	}, ant.CardSize(ant.Small), ant.CardBordered(true))
}

// m3CardConfirmSubmitting 报告确认区是否处于异步提交中（仅当提交快照与当前确认同卡同动作）；
// 渲染据此显示「正在提交…（等待 Engine 合并结果）」并禁用输入与确认/取消按钮（纯 helper 可测）。
func m3CardConfirmSubmitting(confirm CardConfirmView, submitting *CardSubmittingView) bool {
	return submitting != nil && submitting.CardID == confirm.CardID && submitting.Action == confirm.Action
}

// m3CardDangerActionSubmitting 报告某卡的动作按钮是否处于异步提交中（同卡同动作）；渲染据此显示禁用的
// 「正在提交…（等待 Engine 合并结果）」入口，避免重复点击。
func m3CardDangerActionSubmitting(card CardView, btn CardButton, submitting *CardSubmittingView) bool {
	return submitting != nil && submitting.CardID == card.ID && submitting.Action == btn.Action
}

// m3CardSubmittingLines 生成「正在提交…」区域的纯文本（可测）：按动作的等待文案（approve/merge 仍为
// 「等待 Engine 合并结果」，rework 为「等待 Engine 人工打回结果」）+ 动作 + 目标卡片 ID + 已冻结的
// 候选/摘要。它只用于渲染/测试，不参与发送或业务状态。
func m3CardSubmittingLines(sub CardSubmittingView) []string {
	lines := []string{m3CardSubmittingTextFor(sub.Action)}
	label := m3NonEmpty(sub.Label, m3CardActionLabel(sub.Action))
	lines = append(lines, "动作："+label+"（action="+sub.Action+"）")
	if id := strings.TrimSpace(sub.CardID); id != "" {
		lines = append(lines, "目标卡片ID："+id)
	}
	if candidate := strings.TrimSpace(sub.CandidateSHA); candidate != "" {
		lines = append(lines, "CandidateSHA："+candidate)
	}
	if digest := strings.TrimSpace(sub.ExpectedDigest); digest != "" {
		lines = append(lines, "ExpectedDigest："+digest)
	}
	return lines
}

// renderM3CardSubmitting 在 CardConfirm 已清但 CardSubmitting 尚未清的短暂窗口渲染纯等待态（无按钮）：
// 显示按动作的「正在提交…」等待文案与已冻结目标；不提供确认/取消，也不本地标成功。
func renderM3CardSubmitting(sub CardSubmittingView) {
	label := m3NonEmpty(sub.Label, m3CardActionLabel(sub.Action))
	ant.Card("正在提交："+label, func() {
		ui.Column().Style(style.Gap(6), style.Width(style.Fill)).Children(func() {
			ant.Alert(m3CardSubmittingTextFor(sub.Action), ant.AlertType(ant.StatusWarning), ant.AlertDescription(
				"命令已发出，正在等待 Engine 结果；结果以下一次刷新为准。"))
			for _, line := range m3CardSubmittingLines(sub)[1:] {
				ant.Paragraph(line, ant.TextStrong())
			}
		})
	}, ant.CardSize(ant.Small), ant.CardBordered(true))
}

// m3CardTagView 是卡片左上角只读标签的文案与颜色。
type m3CardTagView struct {
	Label string
	Color ant.TagOption
}

// m3CardTags 汇总一张卡片展示的 Kind/状态/结论/阻塞标签；不含任何动作。
func m3CardTags(c CardView) []m3CardTagView {
	tags := []m3CardTagView{{Label: m3CardKindLabel(c.Kind), Color: m3CardKindColor(c)}}
	if strings.TrimSpace(c.Status) != "" {
		tags = append(tags, m3CardTagView{Label: m3CardStatusLabel(c), Color: m3CardStatusColor(c.Status)})
	}
	if c.Blocking {
		tags = append(tags, m3CardTagView{Label: "阻塞", Color: ant.TagWarning()})
	}
	if c.Kind == CardKindReview && c.Review != nil {
		if verdict := strings.TrimSpace(c.Review.Verdict); verdict != "" {
			tags = append(tags, m3CardTagView{
				Label: "结论：" + verdict,
				Color: m3VerdictColor(verdict, c.Review.ReviewPassed),
			})
		}
		if c.Review.ReviewPassed {
			// ReviewPassed 是持久的历史结论，不表示当前进程的分片已收齐。
			tags = append(tags, m3CardTagView{Label: "审阅已通过（历史结论）", Color: ant.TagSuccess()})
		}
	}
	return tags
}

func m3CardTitle(c CardView) string {
	if title := strings.TrimSpace(c.Title); title != "" {
		return title
	}
	switch c.Kind {
	case CardKindQuestion:
		return "问题卡"
	case CardKindReview:
		return "审阅结论"
	case CardKindApproval:
		return "人工复核"
	case CardKindMerge:
		return "合并确认"
	case CardKindAbandon:
		return "等待停止证实"
	default:
		return "卡片"
	}
}

func m3CardKindLabel(kind string) string {
	switch kind {
	case CardKindQuestion:
		return "问题"
	case CardKindReview:
		return "审阅"
	case CardKindApproval:
		return "人工复核"
	case CardKindMerge:
		return "合并"
	case CardKindAbandon:
		return "等待停止"
	default:
		if k := strings.TrimSpace(kind); k != "" {
			return k
		}
		return "卡片"
	}
}

func m3CardStatusLabel(c CardView) string {
	if c.Kind == CardKindQuestion {
		switch c.Status {
		case "pending":
			return "待回答"
		case "answered":
			return "已回答"
		case "superseded":
			return "已过期"
		}
	}
	switch c.Status {
	case "pending":
		return "待处理"
	case "answered":
		return "已回答"
	case "superseded":
		return "已过期"
	default:
		return c.Status
	}
}

func m3CardKindColor(c CardView) ant.TagOption {
	switch c.Kind {
	case CardKindQuestion:
		return ant.TagPrimary()
	case CardKindReview:
		if c.Review != nil {
			return m3VerdictColor(c.Review.Verdict, c.Review.ReviewPassed)
		}
		return ant.TagWarning()
	case CardKindMerge:
		return ant.TagPrimary()
	case CardKindApproval, CardKindAbandon:
		return ant.TagWarning()
	default:
		return ant.TagCyan()
	}
}

func m3CardStatusColor(status string) ant.TagOption {
	switch status {
	case "pass", "approved", "published", "complete", "completed", "answered":
		return ant.TagSuccess()
	case "fail", "failed", "blocked", "rejected":
		return ant.TagError()
	case "pending", "incomplete", "need-human", "unknown", "superseded", "cancelling", "interrupted":
		return ant.TagWarning()
	default:
		return ant.TagCyan()
	}
}

func m3VerdictColor(verdict string, reviewPassed bool) ant.TagOption {
	switch verdict {
	case "pass":
		if reviewPassed {
			return ant.TagSuccess()
		}
		// 只有原始 verdict、尚未形成 ReviewPassed 时不能显示为已通过结论。
		return ant.TagWarning()
	case "fail":
		return ant.TagError()
	case "incomplete", "need-human", "unknown":
		return ant.TagWarning()
	default:
		return ant.TagCyan()
	}
}

// m3CardDisplayText 汇总一张卡片实际展示的全部只读文字（标题/标签/摘要/原因/正文行），
// 不包含 Actions/DraftAnswers；只用于文案断言与只读性核对，不参与业务状态。
func m3CardDisplayText(c CardView) string {
	parts := []string{m3CardTitle(c)}
	for _, tag := range m3CardTags(c) {
		parts = append(parts, tag.Label)
	}
	if c.Summary != "" {
		parts = append(parts, c.Summary)
	}
	if c.Reason != "" {
		parts = append(parts, "原因："+c.Reason)
	}
	parts = append(parts, m3CardBodyLines(c)...)
	return strings.Join(parts, "\n")
}

// m3CardBodyLines 按 Kind 生成只读正文行；所有字段都按不可信文本原样展示，
// 不解析 HTML、不执行其中内容，也不根据任何 UI 文案推导业务结论。
func m3CardBodyLines(c CardView) []string {
	switch c.Kind {
	case CardKindQuestion:
		return m3QuestionCardLines(c)
	case CardKindReview:
		return m3ReviewCardLines(c)
	case CardKindApproval:
		return m3ApprovalCardLines(c)
	case CardKindMerge:
		return m3MergeCardLines(c)
	case CardKindAbandon:
		return m3AbandonCardLines(c)
	default:
		return nil
	}
}

func m3QuestionCardLines(c CardView) []string {
	q := c.Question
	if q == nil {
		return nil
	}
	lines := make([]string, 0, len(q.Questions)*3)
	seen := make(map[string]bool, len(q.Questions))
	for _, item := range q.Questions {
		seen[item.ID] = true
		text := strings.TrimSpace(item.Text)
		if text == "" {
			text = "（题目文本为空）"
		}
		if item.ID != "" {
			text = "[" + item.ID + "] " + text
		}
		if item.Blocking {
			text += "（阻塞）"
		}
		lines = append(lines, text)
		if len(item.Options) > 0 {
			lines = append(lines, "  选项（只读）："+strings.Join(item.Options, " / "))
		}
		if ans, ok := q.Answers[item.ID]; ok {
			if ans == "" {
				lines = append(lines, "  已答：（空）")
			} else {
				lines = append(lines, "  已答："+ans)
			}
		}
	}
	// 题目列表之外的答案也如实展示（按键排序保证稳定文案），不丢弃已有回答。
	var extraKeys []string
	for key := range q.Answers {
		if !seen[key] {
			extraKeys = append(extraKeys, key)
		}
	}
	sort.Strings(extraKeys)
	for _, key := range extraKeys {
		if ans := q.Answers[key]; ans == "" {
			lines = append(lines, "已答 "+key+"：（空）")
		} else {
			lines = append(lines, "已答 "+key+"："+ans)
		}
	}
	if len(q.Questions) == 0 && len(lines) == 0 && strings.TrimSpace(c.Summary) == "" && strings.TrimSpace(c.Reason) == "" {
		lines = append(lines, "未提供问题内容")
	}
	return lines
}

func m3ReviewCardLines(c CardView) []string {
	r := c.Review
	if r == nil {
		return nil
	}
	lines := make([]string, 0, 8+len(r.Issues))
	if r.ArtifactSHA != "" {
		lines = append(lines, "ArtifactSHA："+r.ArtifactSHA)
	}
	if len(r.ReviewMembers) > 0 {
		lines = append(lines, "审阅成员："+strings.Join(r.ReviewMembers, "、"))
	} else if r.ReviewMember != "" {
		lines = append(lines, "审阅成员："+r.ReviewMember)
	}
	if r.RuleDigest != "" {
		lines = append(lines, "规则摘要："+r.RuleDigest)
	}
	if r.Summary != "" && r.Summary != c.Summary {
		lines = append(lines, "审阅摘要："+r.Summary)
	}
	for _, issue := range r.Issues {
		if line := m3IssueLine(issue); line != "" {
			lines = append(lines, line)
		}
	}
	lines = append(lines, m3GateLines(r.Gate)...)
	return lines
}

// m3IssueLine 只展示 severity/file:line/title/ac；Detail/Suggestion 原文不进入 UI，
// 更不会被当作 HTML 或命令执行。
func m3IssueLine(issue agent.Issue) string {
	parts := make([]string, 0, 4)
	if severity := strings.TrimSpace(issue.Severity); severity != "" {
		parts = append(parts, severity)
	}
	file := strings.TrimSpace(issue.File)
	location := file
	switch {
	case file != "" && issue.Line > 0:
		location = fmt.Sprintf("%s:%d", file, issue.Line)
	case file == "" && issue.Line > 0:
		location = fmt.Sprintf("line %d", issue.Line)
	}
	if location != "" {
		parts = append(parts, location)
	}
	if title := strings.TrimSpace(issue.Title); title != "" {
		parts = append(parts, title)
	}
	if ac := strings.TrimSpace(issue.AC); ac != "" {
		parts = append(parts, "AC="+ac)
	}
	if len(parts) == 0 {
		return ""
	}
	return "审阅问题：" + strings.Join(parts, " | ")
}

// m3GateLines 只按 Gate.Known 分支展示分片进度：
//   - Known=false：只显示未知说明（可附 Reason），完全忽略 Status/Complete/Approved/Shards，
//     因此不会显示 0/N、已收齐或任何伪造的收齐结论；
//   - Known=true：展示真实状态、收齐/通过标志、原因与缺失/失败/人工/逐分片进度。
func m3GateLines(g GateProgressView) []string {
	if !g.Known {
		lines := []string{m3CardGateUnknownText}
		if reason := strings.TrimSpace(g.Reason); reason != "" {
			lines = append(lines, "分片说明："+reason)
		}
		return lines
	}
	lines := make([]string, 0, 6+len(g.Shards))
	status := strings.TrimSpace(g.Status)
	if status == "" {
		status = "unknown"
	}
	lines = append(lines, fmt.Sprintf("分片裁定：%s（收齐：%s，通过：%s）",
		status, m3BoolText(g.Complete), m3BoolText(g.Approved)))
	if reason := strings.TrimSpace(g.Reason); reason != "" {
		lines = append(lines, "分片说明："+reason)
	}
	if len(g.MissingShards) > 0 {
		lines = append(lines, "缺失分片："+strings.Join(g.MissingShards, "、"))
	}
	if len(g.FailedShards) > 0 {
		lines = append(lines, "失败分片："+strings.Join(g.FailedShards, "、"))
	}
	if len(g.HumanShards) > 0 {
		lines = append(lines, "待人工分片："+strings.Join(g.HumanShards, "、"))
	}
	for _, shard := range g.Shards {
		parts := make([]string, 0, 6)
		if id := strings.TrimSpace(shard.ShardID); id != "" {
			parts = append(parts, "分片 "+id)
		}
		if shard.Member != "" {
			parts = append(parts, "member="+shard.Member)
		}
		if shard.State != "" {
			parts = append(parts, "state="+shard.State)
		}
		if len(shard.RequiredAC) > 0 {
			parts = append(parts, "AC="+strings.Join(shard.RequiredAC, ","))
		}
		parts = append(parts, fmt.Sprintf("retries=%d", shard.Retries))
		if diagnostic := strings.TrimSpace(shard.Diagnostic); diagnostic != "" {
			parts = append(parts, "诊断="+diagnostic)
		}
		lines = append(lines, strings.Join(parts, " · "))
	}
	return lines
}

func m3ApprovalCardLines(c CardView) []string {
	a := c.Approval
	if a == nil {
		return nil
	}
	lines := make([]string, 0, 8)
	if a.PackageID != "" {
		lines = append(lines, "PackageID："+a.PackageID)
	}
	if a.CandidateSHA != "" {
		lines = append(lines, "CandidateSHA："+a.CandidateSHA)
	}
	lines = append(lines,
		"分片收齐："+m3BoolText(a.GateComplete),
		"分片通过："+m3BoolText(a.GatePass),
		"ManualOnly："+m3BoolText(a.ManualOnly),
		"需人工复核证据："+m3BoolText(a.EvidenceRequired),
		"存在阻塞性审阅问题："+m3BoolText(a.BlockerBlocked),
	)
	if a.BlockerBlocked {
		lines = append(lines, "存在阻塞项：人工复核不可绕过")
	}
	return lines
}

func m3MergeCardLines(c CardView) []string {
	m := c.Merge
	if m == nil {
		return nil
	}
	lines := make([]string, 0, 8)
	if m.PackageID != "" {
		lines = append(lines, "PackageID："+m.PackageID)
	}
	if m.CandidateSHA != "" {
		lines = append(lines, "CandidateSHA："+m.CandidateSHA)
	} else {
		lines = append(lines, "CandidateSHA：（未提供）")
	}
	if m.ExpectedDigest != "" {
		lines = append(lines, "ExpectedDigest："+m.ExpectedDigest)
	} else {
		lines = append(lines, "ExpectedDigest：未登记")
	}
	lines = append(lines,
		"待验收候选已登记："+m3BoolText(m.Pending),
		"ManualOnly："+m3BoolText(m.ManualOnly),
	)
	if m.WorkMode != "" {
		lines = append(lines, "WorkMode："+m.WorkMode)
	} else {
		lines = append(lines, "WorkMode：（未提供）")
	}
	if m.Published {
		lines = append(lines, "合并状态：已发布")
		if m.MergeCommit != "" {
			lines = append(lines, "MergeCommit："+m.MergeCommit)
		} else {
			lines = append(lines, "MergeCommit：（未提供）")
		}
	} else {
		// Published=false 时只陈述尚未发布，不显示 MergeCommit，也不使用「已合并」等肯定文案。
		lines = append(lines, "合并状态：尚未发布")
	}
	return lines
}

func m3AbandonCardLines(c CardView) []string {
	a := c.Abandon
	if a == nil {
		return nil
	}
	lines := make([]string, 0, 10)
	if a.StepID != "" {
		lines = append(lines, "StepID："+a.StepID)
	}
	if a.MemberID != "" {
		lines = append(lines, "MemberID："+a.MemberID)
	}
	if a.StepStatus != "" {
		lines = append(lines, "步骤状态："+a.StepStatus)
	}
	lines = append(lines,
		"停止已证实："+m3BoolText(a.StopProven),
		"已放弃等待："+m3BoolText(a.Abandoned),
	)
	if !a.StopProven {
		lines = append(lines, "停止未证实，写域仍阻断")
	}
	if a.Warning != "" {
		lines = append(lines, "警告："+a.Warning)
	}
	if a.ScopeIntentID != "" {
		lines = append(lines, "ScopeIntentID："+a.ScopeIntentID)
	}
	if len(a.UnknownScopes) > 0 {
		lines = append(lines, "未知写域："+strings.Join(a.UnknownScopes, "、"))
	}
	return lines
}

func m3BoolText(b bool) string {
	if b {
		return "是"
	}
	return "否"
}
