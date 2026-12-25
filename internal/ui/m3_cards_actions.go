package ui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// P4 卡片动作/命令协议常量（P4b/P4c 交互 + P4d-1 review retry + P4d-2 manual.rework）。UI 不 import internal/engine：
// 这里固定的是与 Engine 命令协议一致的动作名、命令 Kind 与本地单用户审计标签（只是审计字段，
// 不是安全身份认证）。
const (
	m3CardActionAnswer  = "answer"
	m3CardActionApprove = "approve"
	m3CardActionMerge   = "merge"
	m3CardActionAbandon = "abandon"
	m3CardActionRetry   = "retry"
	m3CardActionRework  = "rework"

	m3CardCommandKindQuestionAnswer = "questions.answer"
	m3CardCommandKindManualApprove  = "manual.approve"
	m3CardCommandKindPackageMerge   = "package.merge"
	m3CardCommandKindAbandonStop    = "stop.abandon"
	m3CardCommandKindReworkRetry    = "rework.retry"
	m3CardCommandKindManualRework   = "manual.rework"

	m3CardActorLocalUser = "local-user"
)

// CardConfirmView 是控制器管理的危险动作二次确认快照（M3View.CardConfirm）。
// 它只在用户点击 CardAction 后出现，记录被确认的目标与当前输入；故意没有 Confirmed 字段：
// 只有 ConfirmCardAction 在重新校验最新卡片/动作/绑定与必填项后，才会把确认写进命令 payload。
//
// P4b/P4c/P4d-2 的四种危险动作会设置它：abandon（放弃等待）、approve（人工复核放行）、merge（确认合并）
// 与 rework（人工打回）。四种动作的 Reason 初始为空且必填；approve 还要求用户显式勾选 ReviewedDiff，
// merge/abandon/rework 不显示也不发送该字段。Review 差异、候选、摘要等绑定值必须在首次点击时冻结并
// 原样展示，确认时重新校验。
//
// StepID/MemberID/StepStatus 是首次 CardAction 时冻结的目标摘要（来源当前最新卡片的
// Card.StepID/Abandon.StepID、Abandon.MemberID、Abandon.StepStatus）：确认区据此展示「对哪个
// 步骤/成员确认」；ConfirmCardAction 必须把最新 View 重新算出的 StepID 与这里的 StepID 比对，
// 不一致即拒绝，绝不把用户没看过的另一个步骤当作确认目标发送。
//
// RunID/PackageID 是首次 CardAction 时冻结的归属目标（P4c 的 approve/merge 必须非空；abandon 也
// 记录非空的 RunID 与卡片 PackageID）；CandidateSHA/ExpectedDigest 冻结被授权的精确候选与
// 预期摘要。ConfirmCardAction 必须用最新 View 重新算出的同名字段逐一比对，任一变化即拒绝发送。
// ManualOnly/WorkMode 只用于确认区展示合并目标事实（不进入任何命令 payload）。
type CardConfirmView struct {
	CardID      string
	Action      string
	Label       string
	CommandKind string
	Title       string
	// RunID 是首次点击时冻结的目标 run（Card.RunID）；确认时必须与最新卡一致。
	RunID string
	// PackageID 是首次点击时冻结的目标工作包（Card.PackageID 与 Approval/Merge.PackageID 一致后的值）。
	PackageID      string
	StepID         string
	MemberID       string
	StepStatus     string
	CandidateSHA   string
	ExpectedDigest string
	// ManualOnly/WorkMode 是 merge（或 rework 的 merge 宿主）目标在首次点击时的只读事实，仅用于确认区展示。
	ManualOnly       bool
	WorkMode         string
	Reason           string
	NeedReason       bool
	NeedReviewedDiff bool
	ReviewedDiff     bool
	Dangerous        bool
}

// m3CardSubmittingText 是异步提交期间确认区/按钮/Notice 统一显示的固定文案（供渲染与测试引用）。
const m3CardSubmittingText = "正在提交…（等待 Engine 合并结果）"

// m3CardSubmittingTextFor 返回某危险动作异步提交期间统一显示的固定文案：approve/merge 仍用既有的
// 「等待 Engine 合并结果」，manual.rework 用「等待 Engine 人工打回结果」（它不执行 Git 合并）。
func m3CardSubmittingTextFor(action string) string {
	if action == m3CardActionRework {
		return "正在提交…（等待 Engine 人工打回结果）"
	}
	return m3CardSubmittingText
}

// m3CardSubmittingNoticeFor 返回异步提交进行中的统一 Notice 错误：action 必须是实际在飞的异步提交动作
// （c.cardSubmitting.view.Action），不能是本次被拒的点击动作；提示等待对应 Engine 结果，且本次重复点击
// 未发送。
func m3CardSubmittingNoticeFor(action string) error {
	return fmt.Errorf("%s，请稍候；本次未重复发送", m3CardSubmittingTextFor(action))
}

// cardSubmittingActionLocked 返回当前在飞异步提交的动作名（无在飞提交时为 ""）；调用方须持有 c.mu。
// 顶层 guard 用它生成与「实际正在提交的动作」一致的 Notice（例如 rework 在飞时点 retry，应提示等待
// 人工打回结果，而不是等待合并结果；approve/merge 在飞时点 rework 则相反）。
func (c *M3Controller) cardSubmittingActionLocked() string {
	if c.cardSubmitting == nil {
		return ""
	}
	return c.cardSubmitting.view.Action
}

// CardSubmittingView 是控制器当前正在异步提交的卡片危险动作快照（M3View.CardSubmitting）。
// 仅 defaultM3Actions 对 approve/merge/rework 的二次确认在非渲染 goroutine 中调用同步核心时非 nil；
// 它只表示「正在提交…」，不是业务成功/发布/打回事实：不本地标 published/approved，不写 feed。
// 字段为首次点击确认时冻结的值；提交结束或会话切换后清空。
type CardSubmittingView struct {
	CardID         string
	Action         string
	Label          string
	CommandKind    string
	RunID          string
	PackageID      string
	CandidateSHA   string
	ExpectedDigest string
	Reason         string
	ReviewedDiff   bool
}

// m3CardSubmitting 是 cardSubmitting 的内部表示：view 供 View 深拷贝暴露；epoch 与 token 指针用于阻止
// 切换会话后的旧 goroutine 把结果/提示写回新会话，或清掉新会话的提交状态。
type m3CardSubmitting struct {
	view  CardSubmittingView
	epoch uint64
}

// m3CardSubmitGuard 标记一次默认层异步提交（approve/merge/rework）；同步 ConfirmCardAction 直接调用时为 nil。
type m3CardSubmitGuard struct {
	epoch uint64
	token *m3CardSubmitting
}

// cloneCardSubmittingViewFrom 深拷贝内部异步提交快照（调用方持有 c.mu）；nil 保持 nil。
func cloneCardSubmittingViewFrom(in *m3CardSubmitting) *CardSubmittingView {
	if in == nil {
		return nil
	}
	out := in.view
	return &out
}

// m3CardQuestionAnswerPayload 是 questions.answer 的线上 payload；字段名必须与
// engine.QuestionAnswerPayload 的 JSON tag 完全一致（requestId/digest/answers）。
type m3CardQuestionAnswerPayload struct {
	RequestID string            `json:"requestId"`
	Digest    string            `json:"digest"`
	Answers   map[string]string `json:"answers"`
}

// m3CardAbandonPayload 是 stop.abandon 的线上 payload。engine.ConfirmAbandon 没有 JSON tag，
// 依赖 encoding/json 的字段名大小写不敏感匹配：这些 key（confirmed/reason/actor/stepId）可被
// Engine 解码到对应字段；At 由 Engine 填、TombstoneID 不发送（StepID 足以定位目标）。
type m3CardAbandonPayload struct {
	Confirmed bool   `json:"confirmed"`
	Reason    string `json:"reason"`
	Actor     string `json:"actor"`
	StepID    string `json:"stepId"`
}

// m3CardManualApprovePayload 是 manual.approve 的线上 payload；字段名必须与
// engine.ManualApprovePayload 的 JSON tag 完全一致。精确 6 键：packageId/candidateSha/
// reviewedDiff/confirmed/reason/actor；不发送 runId（RunID 只在 CardCommand 顶层）或其它键。
type m3CardManualApprovePayload struct {
	PackageID    string `json:"packageId"`
	CandidateSHA string `json:"candidateSha"`
	ReviewedDiff bool   `json:"reviewedDiff"`
	Confirmed    bool   `json:"confirmed"`
	Reason       string `json:"reason"`
	Actor        string `json:"actor"`
}

// m3CardPackageMergePayload 是 package.merge 的线上 payload；字段名必须与
// engine.PackageMergePayload 的 JSON tag 完全一致。精确 6 键：packageId/candidateSha/
// expectedDigest/confirmed/reason/actor；不发送 runId，也不发送 reviewedDiff。
type m3CardPackageMergePayload struct {
	PackageID      string `json:"packageId"`
	CandidateSHA   string `json:"candidateSha"`
	ExpectedDigest string `json:"expectedDigest"`
	Confirmed      bool   `json:"confirmed"`
	Reason         string `json:"reason"`
	Actor          string `json:"actor"`
}

// m3CardReworkRetryPayload 是 rework.retry 的线上 payload；字段名必须与 engine.ReworkRetryPayload
// 的字段（RunID/PackageID，无 JSON tag，依赖 encoding/json 大小写不敏感匹配）对应。精确 2 键：
// runId/packageId；不发送 reviewedDiff/confirmed/reason/actor 等二次确认字段（retry 是非危险动作）。
type m3CardReworkRetryPayload struct {
	RunID     string `json:"runId"`
	PackageID string `json:"packageId"`
}

// m3CardManualReworkPayload 是 manual.rework 的线上 payload；字段名必须与
// engine.ManualReworkPayload 的 JSON tag 完全一致。精确 6 键：runId/packageId/candidateSha/
// confirmed/reason/actor（与计划 ManualReworkPayload 一致，含可选但此处显式发送的 runId，且
// runId 等于 Command.RunID）；不发送 reviewedDiff/expectedDigest/stepId 等无关键。
type m3CardManualReworkPayload struct {
	RunID        string `json:"runId"`
	PackageID    string `json:"packageId"`
	CandidateSHA string `json:"candidateSha"`
	Confirmed    bool   `json:"confirmed"`
	Reason       string `json:"reason"`
	Actor        string `json:"actor"`
}

// m3NonEmpty 返回第一个 TrimSpace 后非空的原文；全空时返回 ""。只用于展示/拒绝原因选择，
// 不会 trim 返回值本身（确认原因/回答必须保持用户原文）。
func m3NonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// m3FindCardView 在最新 provider 视图中按 ID 找卡（保持顺序，取首张）。
func m3FindCardView(cards []CardView, cardID string) (CardView, bool) {
	for _, c := range cards {
		if c.ID == cardID {
			return c, true
		}
	}
	return CardView{}, false
}

// m3CardActionButton 查找某卡上由 Engine 声明的动作；不存在时返回 false。
func m3CardActionButton(c CardView, action string) (CardButton, bool) {
	for _, btn := range c.Actions {
		if btn.Action == action {
			return btn, true
		}
	}
	return CardButton{}, false
}

// m3CardActionKind 是客户端危险动作白名单：approve → manual.approve，merge → package.merge，
// abandon → stop.abandon，rework → manual.rework。answer 只能经 SubmitCardAnswer；retry 走独立的
// 非危险直发路径（m3RetryActionState/submitCardRetry，不在此白名单内）；manual.rework 作为 action 名
// 或未知动作不在此放行。
func m3CardActionKind(action string) (string, bool) {
	switch action {
	case m3CardActionApprove:
		return m3CardCommandKindManualApprove, true
	case m3CardActionMerge:
		return m3CardCommandKindPackageMerge, true
	case m3CardActionAbandon:
		return m3CardCommandKindAbandonStop, true
	case m3CardActionRework:
		return m3CardCommandKindManualRework, true
	}
	return "", false
}

// m3CardActionLabel 返回卡片动作的中文名称（只用于默认按钮/确认区/Notice 文案，不用于业务匹配）。
func m3CardActionLabel(action string) string {
	switch action {
	case m3CardActionApprove:
		return "人工复核放行"
	case m3CardActionMerge:
		return "确认合并"
	case m3CardActionAbandon:
		return "放弃等待"
	case m3CardActionRetry:
		return "重试打回"
	case m3CardActionRework:
		return "人工打回"
	}
	return "确认动作"
}

// m3CardConfirmPrefix 返回确认失败/未发送提示的动作前缀（旧 P4b 的 abandon 文案「确认放弃等待」保持不变）。
func m3CardConfirmPrefix(action string) string {
	switch action {
	case m3CardActionApprove:
		return "确认人工复核放行"
	case m3CardActionMerge:
		return "确认合并"
	case m3CardActionAbandon:
		return "确认放弃等待"
	case m3CardActionRework:
		return "确认人工打回"
	}
	return "确认卡片动作"
}

// m3CardNativeActions 按固定顺序返回某卡型允许渲染的原生危险动作名：
// approval→approve、rework（P4c 的 approve 在前，P4d-2 的 rework 作为附加危险动作）；
// merge→merge、rework；abandon→abandon（P4d-2 rework 只属于 approval/merge 宿主）。
// 其它卡型（question/review/未知）没有原生危险动作；answer 由问题卡提交控件承载，review retry 走独立路径。
func m3CardNativeActions(kind string) []string {
	switch kind {
	case CardKindApproval:
		return []string{m3CardActionApprove, m3CardActionRework}
	case CardKindMerge:
		return []string{m3CardActionMerge, m3CardActionRework}
	case CardKindAbandon:
		return []string{m3CardActionAbandon}
	}
	return nil
}

// m3CardActionReadOnly 判断卡片对某危险动作是否已处于终结只读状态（只读展示、不渲染按钮、不允许确认）：
// abandon 已放弃；merge 已发布（Published=true 或卡片状态 published）；approval 已通过/已发布/待验收；
// rework 只对 published/已终结（published/done/abandoned）只读，approval 宿主另有 approve 的终结态
// （passed/awaiting-acceptance 等），merge 宿主的 passed/awaiting-acceptance/need-human 仍可按 Engine
// claims 启用 rework（人工打回允许在待验收/待人工阶段发起，只有 published/终结才只读）。
func m3CardActionReadOnly(card CardView, action string) bool {
	switch action {
	case m3CardActionAbandon:
		return card.Abandon != nil && card.Abandon.Abandoned
	case m3CardActionApprove:
		return m3ApprovalTerminalStatus(card.Status)
	case m3CardActionMerge:
		return (card.Merge != nil && card.Merge.Published) || strings.TrimSpace(card.Status) == "published"
	case m3CardActionRework:
		status := strings.TrimSpace(card.Status)
		if status == "published" || status == "done" || status == "abandoned" {
			return true
		}
		switch card.Kind {
		case CardKindApproval:
			return m3ApprovalTerminalStatus(status)
		case CardKindMerge:
			return card.Merge != nil && card.Merge.Published
		}
		return true
	}
	return true
}

// m3CardRenderActions 返回渲染层允许显示的卡片动作：
//   - approval 按固定顺序渲染 approve 与附加的危险 rework（各自按 Engine claims 的 Enabled/Reason），
//     merge 按固定顺序渲染 merge 与附加的危险 rework，abandon 仅 abandon（P4c/P4d-2 危险动作，需二次确认）；
//   - review 仅 retry（P4d-1 非危险动作，点击直接提交 rework.retry）：要求 btn.Action=="retry" 且
//     CommandKind 为空或 "rework.retry"；Enabled 且 RunID/PackageID 绑定完整才可点；disabled 时始终
//     渲染禁用按钮（原因取真实 DisabledReason，为空用通用禁用文案）；Enabled 却缺绑定不显示按钮；
//   - 其它动作（answer/unknown）即使 Enabled=true 也不渲染，review 无 retry 动作不渲染；review 永不
//     渲染 rework，question/abandon 永不渲染 rework。
//
// 已终结只读的卡（已放弃/已发布/审批已过或待验收）不渲染按钮；状态校验通过的显示可点按钮；Engine
// 明确禁用且给出真实 DisabledReason 的显示禁用按钮（危险动作无原因不显示）；Enabled 但目标绑定不完整
// 的动作不显示为可点按钮（CardAction 也会拒绝并说明原因）。
func m3CardRenderActions(card CardView) []CardButton {
	if card.Kind == CardKindReview {
		return m3ReviewRetryRenderActions(card)
	}
	var out []CardButton
	for _, action := range m3CardNativeActions(card.Kind) {
		if btn, ok := m3CardRenderDangerAction(card, action); ok {
			out = append(out, btn)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// m3CardRenderDangerAction 返回某卡上一项危险动作是否/如何渲染（m3CardRenderActions 的每动作单元）。
// 危险动作永远按危险交互渲染（忽略 provider 的 Dangerous 误标）；已终结只读/无动作/错 CommandKind/
// 无可用原因不渲染；状态校验通过时渲染按钮（Enabled 或 disabled+真实原因）；Enabled 却目标不完整不
// 显示为可点按钮。
func m3CardRenderDangerAction(card CardView, action string) (CardButton, bool) {
	kind, ok := m3CardActionKind(action)
	if !ok || !m3CardActionHostAllows(card.Kind, action) {
		return CardButton{}, false
	}
	if m3CardActionReadOnly(card, action) {
		return CardButton{}, false
	}
	btn, found := m3CardActionButton(card, action)
	if !found {
		return CardButton{}, false
	}
	if btn.CommandKind != "" && btn.CommandKind != kind {
		return CardButton{}, false
	}
	btn.Dangerous = true
	if _, ready, _ := m3CardActionState(card, action); ready {
		return btn, true
	}
	if btn.Enabled || strings.TrimSpace(btn.DisabledReason) == "" {
		return CardButton{}, false
	}
	return btn, true
}

// m3CardActionHostAllows 报告某卡型是否允许某危险动作（approval: approve/rework；merge: merge/rework；
// abandon: abandon）。
func m3CardActionHostAllows(kind, action string) bool {
	if action == m3CardActionAbandon {
		return kind == CardKindAbandon
	}
	if action == m3CardActionApprove {
		return kind == CardKindApproval
	}
	if action == m3CardActionMerge {
		return kind == CardKindMerge
	}
	if action == m3CardActionRework {
		return kind == CardKindApproval || kind == CardKindMerge
	}
	return false
}

// m3RetryDisabledFallbackReason 是 review retry 被 Engine 禁用但未给出原因时的通用禁用文案：
// 仍然渲染禁用按钮并说明不可用，绝不把它变成可点或静默隐藏。
const m3RetryDisabledFallbackReason = "当前重试打回动作不可用"

// m3ReviewRetryRenderActions 返回 review 卡唯一允许渲染的 retry 动作（见 m3CardRenderActions 规则）。
// retry 永远按非危险动作渲染（即使 provider 误标 Dangerous=true 也不显示「需确认」、不进入确认流程）。
func m3ReviewRetryRenderActions(card CardView) []CardButton {
	btn, found := m3CardActionButton(card, m3CardActionRetry)
	if !found {
		return nil
	}
	if btn.CommandKind != "" && btn.CommandKind != m3CardCommandKindReworkRetry {
		return nil
	}
	btn.Dangerous = false
	if !btn.Enabled {
		btn.DisabledReason = m3NonEmpty(btn.DisabledReason, m3RetryDisabledFallbackReason)
		return []CardButton{btn}
	}
	// Enabled 但缺少 RunID/PackageID 等必需绑定：不显示为可点按钮（CardAction 同样拒绝并给原因）。
	if _, ready, _ := m3RetryActionState(card); !ready {
		return nil
	}
	return []CardButton{btn}
}

// m3QuestionSpecByID 在问题卡中按 ID 找题目。
func m3QuestionSpecByID(q *QuestionCard, questionID string) (QuestionSpec, bool) {
	if q == nil {
		return QuestionSpec{}, false
	}
	for _, item := range q.Questions {
		if item.ID == questionID {
			return item, true
		}
	}
	return QuestionSpec{}, false
}

// m3QuestionUnavailableReason 优先采用 Engine 的 AnswerReason（禁用原因），空时才按状态给兜底文案。
func m3QuestionUnavailableReason(c CardView, fallback string) string {
	if c.Question != nil && strings.TrimSpace(c.Question.AnswerReason) != "" {
		return c.Question.AnswerReason
	}
	switch c.Status {
	case "answered":
		return "问题已回答，不能重复提交"
	case "superseded":
		return "问题已被新的问题批次取代，不能回答"
	}
	return fallback
}

// m3QuestionAnswerable 判断问题卡当前是否允许输入/提交：
//   - 必须是问题卡、有题目负载，且卡片与题目（若有）状态都是 pending；
//   - Question.CanAnswer 必须为 true；
//   - 若 Engine 同时声明了 answer 动作，则该动作必须 Enabled 且 CommandKind（非空时）为
//     questions.answer；声明为 disabled 的动作不会被 CanAnswer 绕过；
//   - 没有任何题目时不提交空回答。
//
// 它只读最新视图的字段，不发起任何 Engine 调用；返回的 reason 用于 Notice/禁用原因展示。
func m3QuestionAnswerable(c CardView) (bool, string) {
	if c.Kind != CardKindQuestion {
		return false, "不是问题卡，不能提交回答"
	}
	q := c.Question
	if q == nil {
		return false, "问题卡缺少问题详情，不能提交回答"
	}
	if c.Status != "pending" || (q.Status != "" && q.Status != "pending") {
		return false, m3QuestionUnavailableReason(c, "问题当前不是待回答状态，不能提交回答")
	}
	if !q.CanAnswer {
		return false, m3QuestionUnavailableReason(c, "当前问题卡不可回答")
	}
	if btn, ok := m3CardActionButton(c, m3CardActionAnswer); ok {
		if !btn.Enabled {
			// 禁用时优先展示 Engine 的 Question.AnswerReason（非空），其次才是动作 DisabledReason。
			return false, m3NonEmpty(m3QuestionUnavailableReason(c, ""), btn.DisabledReason, "回答动作当前不可用")
		}
		if btn.CommandKind != "" && btn.CommandKind != m3CardCommandKindQuestionAnswer {
			return false, fmt.Sprintf("回答动作的命令 %q 不在 P4b 白名单", btn.CommandKind)
		}
	}
	if len(q.Questions) == 0 {
		return false, "问题卡没有可回答的题目"
	}
	return true, ""
}

// m3QuestionAnswers 从草稿构造要提交的 answers：只含卡片真实存在、且 TrimSpace 后非空的问题键；
// 值保持用户输入原文（不 trim、不改写），空白答案不提交（blocking 会先被 ValidateAnswers 拒绝）。
func m3QuestionAnswers(q *QuestionCard, drafts map[string]string) map[string]string {
	if q == nil {
		return map[string]string{}
	}
	answers := make(map[string]string, len(q.Questions))
	for _, item := range q.Questions {
		if item.ID == "" {
			continue
		}
		raw, ok := drafts[item.ID]
		if !ok || strings.TrimSpace(raw) == "" {
			continue
		}
		answers[item.ID] = raw
	}
	return answers
}

// m3QuestionOptionSelected 按校验口径（TrimSpace）判断选项是否为当前选中项；草稿为空时没有选中项。
func m3QuestionOptionSelected(draft, option string) bool {
	d := strings.TrimSpace(draft)
	return d != "" && d == strings.TrimSpace(option)
}

// m3CardActionID 生成稳定的 actionID：覆盖 kind 与所有被授权的绑定值（以 NUL 分隔避免拼接歧义）。
// 同一绑定/同一内容重复点击得到同一 ID（Engine ledger 幂等去重）；任一绑定内容变化得到新 ID。
func m3CardActionID(kind string, parts ...string) string {
	h := sha256.New()
	h.Write([]byte(kind))
	h.Write([]byte{0})
	for _, part := range parts {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return fmt.Sprintf("wb-card-%s-%s", kind, hex.EncodeToString(h.Sum(nil))[:16])
}

// m3QuestionAnswerActionID 生成 questions.answer 的稳定 actionID：
// kind + RunID + CardID + RequestID + Digest + canonical JSON answers（encoding/json 对 map 键排序）。
// 同卡同答案重复点击同 ID；答案/绑定变化换 ID，避免同 ID 不同 payload 的 ErrDuplicateID。
func m3QuestionAnswerActionID(card CardView, q *QuestionCard, answers map[string]string) string {
	canonical, err := json.Marshal(answers)
	if err != nil {
		// map[string]string 的 Marshal 不会失败；保留空对象兜底只为让签名不需要返回 error。
		canonical = []byte("{}")
	}
	return m3CardActionID(m3CardCommandKindQuestionAnswer,
		card.RunID, card.ID, q.RequestID, q.Digest, string(canonical))
}

// m3AbandonActionID 生成 stop.abandon 的稳定 actionID：
// kind + RunID + CardID + StepID + confirmed/actor 协议常量 + 原因原文。
// 同原因重试同 ID、原因变则新 ID；不包含 ReviewedDiff（P4b 不发送该字段）。
func m3AbandonActionID(card CardView, stepID, reason string) string {
	return m3CardActionID(m3CardCommandKindAbandonStop,
		card.RunID, card.ID, stepID, "confirmed=true", "actor="+m3CardActorLocalUser, reason)
}

// m3ManualApproveActionID 生成 manual.approve 的稳定 actionID：
// m3CardActionID("manual.approve", RunID, CardID, PackageID, CandidateSHA, "reviewedDiff=true",
// "confirmed=true", "actor=local-user", Reason原文)。
// 覆盖命令 Kind、归属目标、候选与复核确认常量/原因原文等全部授权绑定；同绑定同内容重复得到同 ID
// （Engine ledger 幂等），改原因/候选/包/RunID 任一换新 ID；不含时间戳或随机数。
func m3ManualApproveActionID(confirm CardConfirmView) string {
	return m3CardActionID(m3CardCommandKindManualApprove,
		confirm.RunID, confirm.CardID, confirm.PackageID, confirm.CandidateSHA,
		"reviewedDiff=true", "confirmed=true", "actor="+m3CardActorLocalUser, confirm.Reason)
}

// m3PackageMergeActionID 生成 package.merge 的稳定 actionID：
// m3CardActionID("package.merge", RunID, CardID, PackageID, CandidateSHA, ExpectedDigest,
// "confirmed=true", "actor=local-user", Reason原文)。
// 覆盖命令 Kind、归属目标、候选/预期摘要与确认常量/原因原文等全部授权绑定；同绑定同内容重复得到同 ID，
// 改原因/候选/摘要/包/RunID 任一换新 ID；不含时间戳或随机数，也不包含 merge 不发送的 ReviewedDiff。
func m3PackageMergeActionID(confirm CardConfirmView) string {
	return m3CardActionID(m3CardCommandKindPackageMerge,
		confirm.RunID, confirm.CardID, confirm.PackageID, confirm.CandidateSHA, confirm.ExpectedDigest,
		"confirmed=true", "actor="+m3CardActorLocalUser, confirm.Reason)
}

// m3ManualReworkActionID 生成 manual.rework 的稳定 actionID：
// m3CardActionID("manual.rework", RunID, CardID, PackageID, CandidateSHA,
// "confirmed=true", "actor=local-user", Reason原文)。
// 覆盖命令 Kind、归属目标、宿主候选绑定与确认常量/原因原文等全部授权绑定；同绑定同内容重复得到同 ID
// （Engine ledger 幂等），改原因/候选/包/RunID 任一换新 ID；不含时间戳或随机数，也不包含 payload 不
// 发送的 ExpectedDigest/ReviewedDiff。
func m3ManualReworkActionID(confirm CardConfirmView) string {
	return m3CardActionID(m3CardCommandKindManualRework,
		confirm.RunID, confirm.CardID, confirm.PackageID, confirm.CandidateSHA,
		"confirmed=true", "actor="+m3CardActorLocalUser, confirm.Reason)
}

// m3ReworkRetryActionID 生成 rework.retry 的稳定 actionID：
// m3CardActionID("rework.retry", RunID, CardID, PackageID)。
// 覆盖命令 Kind、归属 run/卡片/工作包等全部授权绑定；同绑定重复点击得到同 ID（Engine ledger 幂等），
// 改 RunID/CardID/PackageID 任一换新 ID；不含时间戳或随机数，也不含 ReviewedDiff/Reason/Actor。
func m3ReworkRetryActionID(card CardView) string {
	return m3CardActionID(m3CardCommandKindReworkRetry, card.RunID, card.ID, card.PackageID)
}

// m3AbandonStepID 返回放弃等待要提交的 StepID：Card.StepID 与 Abandon.StepID 都非空时必须一致，
// 只有一个非空时用该值；都空则不能确认（不猜 tombstone）。
func m3AbandonStepID(c CardView) (string, bool) {
	stepID := strings.TrimSpace(c.StepID)
	inner := ""
	if c.Abandon != nil {
		inner = strings.TrimSpace(c.Abandon.StepID)
	}
	if stepID != "" && inner != "" && stepID != inner {
		return "", false
	}
	if stepID == "" {
		stepID = inner
	}
	if stepID == "" {
		return "", false
	}
	return stepID, true
}

// m3AbandonTarget 返回放弃等待确认要冻结/展示的目标摘要：StepID 取 Card.StepID 或 Abandon.StepID
// （两者都非空时必须一致）；MemberID/StepStatus 优先取 Abandon 负载，缺失或最小卡时退回顶层卡片字段。
// ok=false 表示不能确定 StepID，调用方必须拒绝确认（不猜目标、不依赖 Engine 的 card ID 命名规则）。
func m3AbandonTarget(card CardView) (stepID, memberID, stepStatus string, ok bool) {
	stepID, ok = m3AbandonStepID(card)
	if !ok {
		return "", "", "", false
	}
	memberID = strings.TrimSpace(card.MemberID)
	stepStatus = strings.TrimSpace(card.Status)
	if card.Abandon != nil {
		if v := strings.TrimSpace(card.Abandon.MemberID); v != "" {
			memberID = v
		}
		if v := strings.TrimSpace(card.Abandon.StepStatus); v != "" {
			stepStatus = v
		}
	}
	return stepID, memberID, stepStatus, true
}

// m3AbandonActionState 校验 abandon 危险动作的当前可提交性（CardAction 与 ConfirmCardAction 共用）：
// 必须是 abandon 卡、已放弃等待的卡不能再次确认、动作存在且 Enabled、命令 Kind 属于 P4c 白名单、
// StepID 可确定（取 Card.StepID 或 Abandon.StepID）。Abandon 只读负载可以缺省——危险动作的权威
// 门槛是 Engine 的 Action.Enabled；有负载时同时拒绝 Abandoned=true 的陈旧 Enabled 声明。
// 返回 reason 是真实禁用/不可用原因。
func m3AbandonActionState(c CardView) (btn CardButton, stepID string, ok bool, reason string) {
	if c.Kind != CardKindAbandon {
		return CardButton{}, "", false, "只有放弃等待卡可提交放弃等待"
	}
	btn, found := m3CardActionButton(c, m3CardActionAbandon)
	if !found {
		return CardButton{}, "", false, "当前卡片没有放弃等待动作"
	}
	if btn.CommandKind != "" && btn.CommandKind != m3CardCommandKindAbandonStop {
		return btn, "", false, fmt.Sprintf("放弃等待动作的命令 %q 不在 P4c 白名单", btn.CommandKind)
	}
	if c.Abandon != nil && c.Abandon.Abandoned {
		return btn, "", false, "已放弃等待，不能重复提交"
	}
	if !btn.Enabled {
		return btn, "", false, m3NonEmpty(btn.DisabledReason, "放弃等待动作当前不可用")
	}
	stepID, _, _, ok = m3AbandonTarget(c)
	if !ok {
		return btn, "", false, "放弃等待卡缺少可确认的 StepID 或 StepID 不一致"
	}
	return btn, stepID, true, ""
}

// m3ApprovalTerminalStatus 判断人工复核卡状态是否已终结为不可再人工放行（只读）：passed（已通过）、
// published（已发布）、awaiting-acceptance（已登记人工待验收，后续走合并确认而非再次放行）、
// done（工作包已结束）。
func m3ApprovalTerminalStatus(status string) bool {
	switch strings.TrimSpace(status) {
	case "passed", "published", "awaiting-acceptance", "done":
		return true
	}
	return false
}

// m3CardPackageID 解析要冻结/提交的 PackageID：Card.PackageID 与负载 PackageID 都非空时必须一致，
// 只有一个非空时用该值，都为空则不能确认（不凭卡 ID/其它字段猜测）。返回去除首尾空白后的值。
func m3CardPackageID(cardPackageID, innerPackageID string) (string, bool) {
	top := strings.TrimSpace(cardPackageID)
	inner := strings.TrimSpace(innerPackageID)
	if top != "" && inner != "" && top != inner {
		return "", false
	}
	if top == "" {
		top = inner
	}
	if top == "" {
		return "", false
	}
	return top, true
}

// m3CardActionTarget 是 CardAction/ConfirmCardAction 从最新 View 解析出的危险动作目标（最新绑定值）。
// Button 为 Engine 声明的动作；其余字段只做冻结/展示/比对，绝不来自调用方输入或本地猜测。
type m3CardActionTarget struct {
	Button         CardButton
	RunID          string
	PackageID      string
	CandidateSHA   string
	ExpectedDigest string
	StepID         string
	MemberID       string
	StepStatus     string
	ManualOnly     bool
	WorkMode       string
}

// m3ApproveActionState 校验人工复核放行（manual.approve）的当前可提交性：
// 必须是 approval 卡、未处于 passed/published/awaiting-acceptance 只读状态、approve 动作存在且 Enabled、
// CommandKind（非空时）为 manual.approve；Approval 负载与 CandidateSHA 非空（绝不凭当前 HEAD 猜候选）；
// RunID/PackageID 由调用方在 m3CardActionState/Confirm 中统一要求非空，PackageID 须与 Card/负载一致。
func m3ApproveActionState(card CardView) (target m3CardActionTarget, ok bool, reason string) {
	if card.Kind != CardKindApproval {
		return m3CardActionTarget{}, false, "只有人工复核卡可提交人工复核放行"
	}
	btn, found := m3CardActionButton(card, m3CardActionApprove)
	if !found {
		return m3CardActionTarget{}, false, "当前卡片没有人工复核放行动作"
	}
	if btn.CommandKind != "" && btn.CommandKind != m3CardCommandKindManualApprove {
		return m3CardActionTarget{Button: btn}, false, fmt.Sprintf("人工复核放行动作的命令 %q 不在 P4c 白名单", btn.CommandKind)
	}
	if m3ApprovalTerminalStatus(card.Status) {
		return m3CardActionTarget{Button: btn}, false, m3NonEmpty(btn.DisabledReason,
			fmt.Sprintf("人工复核卡状态 %q 已不可放行，仅只读展示", card.Status))
	}
	if !btn.Enabled {
		return m3CardActionTarget{Button: btn}, false, m3NonEmpty(btn.DisabledReason, "人工复核放行动作当前不可用")
	}
	if card.Approval == nil {
		return m3CardActionTarget{Button: btn}, false, "人工复核卡缺少候选详情，无法确认 CandidateSHA"
	}
	candidate := card.Approval.CandidateSHA
	if strings.TrimSpace(candidate) == "" {
		return m3CardActionTarget{Button: btn}, false, "人工复核卡缺少 CandidateSHA，不能凭当前 HEAD 猜测"
	}
	// 即使异常 provider 把 blocker 卡标成 Enabled，也不允许人工放行覆盖 blocker/失败分片（Engine 正常
	// claims 已禁用时会先走上面的 DisabledReason 分支，保留 Engine 更具体的原因）。
	if card.Approval.BlockerBlocked {
		return m3CardActionTarget{Button: btn}, false, "人工复核卡存在 blocker/失败分片，人工放行不能覆盖"
	}
	packageID, pkgOK := m3CardPackageID(card.PackageID, card.Approval.PackageID)
	if !pkgOK {
		return m3CardActionTarget{Button: btn}, false, "人工复核卡缺少可确认的 PackageID，或卡片与候选的 PackageID 不一致"
	}
	return m3CardActionTarget{Button: btn, RunID: card.RunID, PackageID: packageID, CandidateSHA: candidate}, true, ""
}

// m3MergeActionState 校验确认合并（package.merge）的当前可提交性：
// 必须是 merge 卡、未 published、merge 动作存在且 Enabled、CommandKind（非空时）为 package.merge；
// Merge 负载非空且 Pending=true、Published=false、WorkMode 必须精确为 "manual"（空/auto 拒绝）；
// CandidateSHA/ExpectedDigest 非空；PackageID 须与 Card/Merge 一致；RunID 由调用方统一要求非空。
func m3MergeActionState(card CardView) (target m3CardActionTarget, ok bool, reason string) {
	if card.Kind != CardKindMerge {
		return m3CardActionTarget{}, false, "只有合并卡可提交确认合并"
	}
	btn, found := m3CardActionButton(card, m3CardActionMerge)
	if !found {
		return m3CardActionTarget{}, false, "当前卡片没有确认合并动作"
	}
	if btn.CommandKind != "" && btn.CommandKind != m3CardCommandKindPackageMerge {
		return m3CardActionTarget{Button: btn}, false, fmt.Sprintf("确认合并动作的命令 %q 不在 P4c 白名单", btn.CommandKind)
	}
	m := card.Merge
	if (m != nil && m.Published) || strings.TrimSpace(card.Status) == "published" {
		return m3CardActionTarget{Button: btn}, false, m3NonEmpty(btn.DisabledReason, "合并已发布，不能重复提交")
	}
	if !btn.Enabled {
		return m3CardActionTarget{Button: btn}, false, m3NonEmpty(btn.DisabledReason, "确认合并动作当前不可用")
	}
	if m == nil {
		return m3CardActionTarget{Button: btn}, false, "合并卡缺少合并详情，无法确认目标候选"
	}
	if !m.Pending {
		return m3CardActionTarget{Button: btn}, false, m3NonEmpty(btn.DisabledReason, "待验收候选尚未登记，不能确认合并")
	}
	if m.WorkMode != "manual" {
		return m3CardActionTarget{Button: btn}, false, fmt.Sprintf("仅 work=manual 支持人工确认合并（当前 WorkMode=%q）；work=auto 由引擎自动合并，不提供人工覆盖", m.WorkMode)
	}
	if strings.TrimSpace(m.CandidateSHA) == "" {
		return m3CardActionTarget{Button: btn}, false, "合并卡缺少 CandidateSHA，不能凭当前 HEAD 猜测"
	}
	if strings.TrimSpace(m.ExpectedDigest) == "" {
		return m3CardActionTarget{Button: btn}, false, "合并卡缺少 ExpectedDigest，无法精确确认待验收候选"
	}
	packageID, pkgOK := m3CardPackageID(card.PackageID, m.PackageID)
	if !pkgOK {
		return m3CardActionTarget{Button: btn}, false, "合并卡缺少可确认的 PackageID，或卡片与合并负载的 PackageID 不一致"
	}
	return m3CardActionTarget{
		Button: btn, RunID: card.RunID, PackageID: packageID,
		CandidateSHA: m.CandidateSHA, ExpectedDigest: m.ExpectedDigest,
		ManualOnly: m.ManualOnly, WorkMode: m.WorkMode,
	}, true, ""
}

// m3ReworkActionState 校验人工打回（manual.rework）危险动作的当前可提交性：
//   - 宿主只能是 approval 或 merge 卡（P4c 互斥下同包至多一张）；rework 动作存在，CommandKind 为空
//     （兼容）或精确为 "manual.rework"；published/已终结只读状态一律拒绝（即使 provider 误标 Enabled）；
//   - Enabled 必须为 true（rework 的可操作性完全由 Engine claims 决定，UI 不另造顺风车；disabled 时保留
//     真实 DisabledReason）；不要求 ExpectedDigest/Pending/ReviewedDiff（merge 宿主的 Pending 与
//     WorkMode 由 Engine claim 处理，UI 只额外要求 WorkMode=="manual" 以防 work=auto 误标）；
//   - 目标 CandidateSHA 只取自宿主卡已知绑定（Approval.CandidateSHA 或 Merge.CandidateSHA），且对应
//     PackageID 负载必须与顶层 PackageID 一致（都空或冲突即拒绝，不猜）；RunID 取顶层且必须非空；
//   - 返回目标中的 ExpectedDigest/ManualOnly/WorkMode 仅用于首次冻结展示与确认时重核，不进 payload。
func m3ReworkActionState(card CardView) (target m3CardActionTarget, ok bool, reason string) {
	if card.Kind != CardKindApproval && card.Kind != CardKindMerge {
		return m3CardActionTarget{}, false, "只有人工复核卡或合并卡可提交人工打回"
	}
	btn, found := m3CardActionButton(card, m3CardActionRework)
	if !found {
		return m3CardActionTarget{}, false, "当前卡片没有人工打回动作"
	}
	if btn.CommandKind != "" && btn.CommandKind != m3CardCommandKindManualRework {
		return m3CardActionTarget{Button: btn}, false,
			fmt.Sprintf("人工打回动作的命令 %q 不在 P4d 白名单（应为 %q）", btn.CommandKind, m3CardCommandKindManualRework)
	}
	if m3CardActionReadOnly(card, m3CardActionRework) {
		return m3CardActionTarget{Button: btn}, false, m3NonEmpty(btn.DisabledReason,
			fmt.Sprintf("卡片状态 %q 已只读，不能人工打回", card.Status))
	}
	if !btn.Enabled {
		return m3CardActionTarget{Button: btn}, false, m3NonEmpty(btn.DisabledReason, "人工打回动作当前不可用")
	}
	target = m3CardActionTarget{Button: btn, RunID: card.RunID}
	switch card.Kind {
	case CardKindApproval:
		if card.Approval == nil {
			return m3CardActionTarget{Button: btn}, false, "人工复核卡缺少候选详情，无法确认人工打回目标"
		}
		if strings.TrimSpace(card.Approval.CandidateSHA) == "" {
			return target, false, "人工复核卡缺少 CandidateSHA，不能凭当前 HEAD 猜测"
		}
		packageID, pkgOK := m3CardPackageID(card.PackageID, card.Approval.PackageID)
		if !pkgOK {
			return target, false, "人工复核卡缺少可确认的 PackageID，或卡片与候选的 PackageID 不一致"
		}
		target.PackageID = packageID
		target.CandidateSHA = card.Approval.CandidateSHA
		target.ManualOnly = card.Approval.ManualOnly
	case CardKindMerge:
		m := card.Merge
		if m == nil {
			return m3CardActionTarget{Button: btn}, false, "合并卡缺少合并详情，无法确认人工打回目标"
		}
		if strings.TrimSpace(m.CandidateSHA) == "" {
			return target, false, "合并卡缺少 CandidateSHA，不能凭当前 HEAD 猜测"
		}
		if m.WorkMode != "manual" {
			return target, false, fmt.Sprintf("仅 work=manual 支持人工打回（当前 WorkMode=%q）；work=auto 不提供人工打回", m.WorkMode)
		}
		packageID, pkgOK := m3CardPackageID(card.PackageID, m.PackageID)
		if !pkgOK {
			return target, false, "合并卡缺少可确认的 PackageID，或卡片与合并负载的 PackageID 不一致"
		}
		target.PackageID = packageID
		target.CandidateSHA = m.CandidateSHA
		target.ExpectedDigest = m.ExpectedDigest
		target.ManualOnly = m.ManualOnly
		target.WorkMode = m.WorkMode
	}
	if strings.TrimSpace(card.RunID) == "" {
		return target, false, "人工打回卡缺少 RunID，不能提交"
	}
	return target, true, ""
}

// m3RetryActionState 校验 review 卡 retry（rework.retry）非危险动作的当前可提交性（CardAction 与渲染共用）：
// 必须是 review 卡、retry 动作存在、CommandKind 为空或 "rework.retry"；Enabled=false 时返回真实
// DisabledReason（为空用通用禁用文案）；Enabled 时要求 RunID 与顶层 PackageID 非空（review 卡缺
// PackageID 不猜包、不读取 Review 负载冒充）。retry 不要求 ReviewedDiff/Reason，也不要求二次确认。
func m3RetryActionState(card CardView) (target m3CardActionTarget, ok bool, reason string) {
	if card.Kind != CardKindReview {
		return m3CardActionTarget{}, false, "只有审阅结论卡可提交重试打回"
	}
	btn, found := m3CardActionButton(card, m3CardActionRetry)
	if !found {
		return m3CardActionTarget{}, false, "当前卡片没有重试打回动作"
	}
	if btn.CommandKind != "" && btn.CommandKind != m3CardCommandKindReworkRetry {
		return m3CardActionTarget{Button: btn}, false,
			fmt.Sprintf("重试打回动作的命令 %q 不在白名单（应为 %q）", btn.CommandKind, m3CardCommandKindReworkRetry)
	}
	target = m3CardActionTarget{Button: btn, RunID: card.RunID, PackageID: card.PackageID}
	if !btn.Enabled {
		return target, false, m3NonEmpty(btn.DisabledReason, m3RetryDisabledFallbackReason)
	}
	if strings.TrimSpace(card.RunID) == "" {
		return target, false, "重试打回卡缺少 RunID，不能提交"
	}
	if strings.TrimSpace(card.PackageID) == "" {
		return target, false, "重试打回卡缺少 PackageID，不能凭卡 ID 或其它字段猜测工作包"
	}
	return target, true, ""
}

// m3CardActionState 是危险动作（approve/merge/abandon/rework）统一的最新状态校验入口（CardAction 与
// ConfirmCardAction 共用）：返回从最新卡片解析出的目标绑定；ok=false 的 reason 是真实不可用原因。
// retry 走非危险直发路径 m3RetryActionState；未知动作返回未接线原因。它只读最新 View 字段，不发起任何调用。
func m3CardActionState(card CardView, action string) (target m3CardActionTarget, ok bool, reason string) {
	switch action {
	case m3CardActionAbandon:
		btn, _, stateOK, stateReason := m3AbandonActionState(card)
		if !stateOK {
			return m3CardActionTarget{Button: btn}, false, stateReason
		}
		stepID, memberID, stepStatus, targetOK := m3AbandonTarget(card)
		if !targetOK {
			return m3CardActionTarget{Button: btn}, false, "放弃等待卡缺少可确认的 StepID 或 StepID 不一致"
		}
		return m3CardActionTarget{
			Button: btn, RunID: card.RunID, PackageID: strings.TrimSpace(card.PackageID),
			StepID: stepID, MemberID: memberID, StepStatus: stepStatus,
		}, true, ""
	case m3CardActionApprove:
		return m3ApproveActionState(card)
	case m3CardActionMerge:
		return m3MergeActionState(card)
	case m3CardActionRework:
		return m3ReworkActionState(card)
	default:
		return m3CardActionTarget{}, false, fmt.Sprintf("P4d 未接线：卡片动作 %q 当前不支持（仅支持 approve/merge/abandon/rework 与 review 的 retry）", action)
	}
}

// m3CardCommandSession 校验卡片确属当前活动会话并返回命令 SessionID：卡片 SessionID 非空时
// 必须等于活动会话；为空时由 controller 填当前活动会话（不把空值当合法 SessionID 发送）。
func m3CardCommandSession(card CardView, active string) (string, error) {
	active = strings.TrimSpace(active)
	if active == "" {
		return "", errors.New("当前没有活动会话，未发送卡片命令")
	}
	if sid := strings.TrimSpace(card.SessionID); sid != "" && sid != active {
		return "", fmt.Errorf("卡片 %q 属于会话 %q，不是当前活动会话 %q，未发送", card.ID, sid, active)
	}
	return active, nil
}

// m3CardCommandFailure 把一次卡片命令回执如实转成错误：err 用 %w 包装并附 Status/Reason；
// 无 err 但 Accepted=false 且非 Duplicate 时同样报错；绝不把失败当成功。
func m3CardCommandFailure(label string, res CardCommandResult, err error) error {
	if err != nil {
		if res.Status != "" || res.Reason != "" {
			return fmt.Errorf("%s 提交失败（status=%q reason=%q commandId=%q）: %w", label, res.Status, res.Reason, res.CommandID, err)
		}
		return fmt.Errorf("%s 提交失败: %w", label, err)
	}
	if !res.Accepted && !res.Duplicate {
		return fmt.Errorf("%s 未被 Engine 接受（status=%q reason=%q commandId=%q）", label, res.Status, res.Reason, res.CommandID)
	}
	return nil
}

// cardSubmitGuardCurrent 报告一次默认层异步提交是否仍属于当前会话 View 与当前提交 token；同步调用（guard==nil）
// 恒为 true。它只读 c.mu 下的状态，不调用 provider/sink。
func (c *M3Controller) cardSubmitGuardCurrent(guard *m3CardSubmitGuard) bool {
	if guard == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionEpoch == guard.epoch && c.cardSubmitting == guard.token
}

// recordCardActionNotice 是危险动作确认的 Notice 写入：同步调用（guard==nil）保持旧语义；异步提交仅在
// 会话 epoch 与当前提交 token 都仍匹配时写入，避免旧会话的 goroutine 完成后把错误/提示污染切换后的会话。
func (c *M3Controller) recordCardActionNotice(guard *m3CardSubmitGuard, err error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if guard != nil && (c.sessionEpoch != guard.epoch || c.cardSubmitting != guard.token) {
		return err
	}
	if err != nil {
		c.notice = err.Error()
	} else {
		c.notice = ""
	}
	return err
}

// finishCardSubmitting 在异步确认核心返回（成功/失败/提前拒绝）后清除本次 submitting 快照。
// 仅当 token 仍是当前异步提交时清除；会话切换时 resetSessionViewLocked 已清空旧 token，因此旧 goroutine
// 不会清掉新会话或新提交的状态。
func (c *M3Controller) finishCardSubmitting(token *m3CardSubmitting) {
	c.mu.Lock()
	if token != nil && c.cardSubmitting == token {
		c.cardSubmitting = nil
	}
	c.mu.Unlock()
}

// currentCardsForActions 为卡片动作取得「最新」卡片：按 M1 当前活动会话重新读取 provider，
// 不复用上一次 View 的快照，也不在持有 c.mu 时调用 provider/M1（避免锁序倒置与递归 View）。
// provider 报错时返回真实错误，由调用方写入 Notice 并拒绝发送。
func (c *M3Controller) currentCardsForActions() (string, []CardView, error) {
	active := c.m1.View().ActiveSessionID
	cards, err := c.sessionCards(active)
	if err != nil {
		return active, nil, err
	}
	// 与 View 同一 overlay 口径：提交/校验必须看到 controller 的最新回答草稿（拷贝合并，不改 provider）。
	c.mu.Lock()
	applyCardDrafts(cards, c.cardDrafts)
	c.mu.Unlock()
	return active, cards, nil
}

// SetCardAnswer 更新某卡某题的回答草稿（原文存储、不 trim、不写 Question.Answers/Exam answers，
// 不发 Engine 命令）。仅当最新 View 中该卡待回答、可回答且该题存在时才写入；否则只记 Notice，
// 不写草稿、不污染其它题。空字符串可用于清空输入框（保留空值；提交时空白答案不发送）。
func (c *M3Controller) SetCardAnswer(cardID, questionID, value string) {
	active, cards, err := c.currentCardsForActions()
	if err != nil {
		_ = c.recordNotice(err)
		return
	}
	card, ok := m3FindCardView(cards, cardID)
	if !ok {
		_ = c.recordNotice(fmt.Errorf("保存回答草稿失败：卡片 %q 已不在当前会话视图中", cardID))
		return
	}
	if _, err := m3CardCommandSession(card, active); err != nil {
		_ = c.recordNotice(err)
		return
	}
	if okAns, reason := m3QuestionAnswerable(card); !okAns {
		_ = c.recordNotice(fmt.Errorf("保存回答草稿被拒绝：%s", m3NonEmpty(reason, "当前问题卡不可回答")))
		return
	}
	if _, exists := m3QuestionSpecByID(card.Question, questionID); !exists {
		_ = c.recordNotice(fmt.Errorf("保存回答草稿被拒绝：问题 %q 不在卡片 %q 中", questionID, cardID))
		return
	}
	c.mu.Lock()
	if c.cardDrafts == nil {
		c.cardDrafts = map[string]map[string]string{}
	}
	if c.cardDrafts[cardID] == nil {
		c.cardDrafts[cardID] = map[string]string{}
	}
	c.cardDrafts[cardID][questionID] = value
	c.notice = ""
	c.mu.Unlock()
}

// SubmitCardAnswer 把某问题卡的当前草稿提交为 questions.answer：
//   - 重新读取最新卡片，要求 still pending、Question.CanAnswer、answer 动作未禁用；
//   - 用 QuestionCard.ValidateAnswers 校验 blocking/选项（失败只记 Notice、保留草稿、不发送）；
//   - payload 为 {requestId: q.RequestID, digest: q.Digest, answers: 原文}，RunID/SessionID 取卡片
//     且 SessionID 必须是当前活动会话；Kind=questions.answer；
//   - actionID 由 m3QuestionAnswerActionID 稳定生成（覆盖卡绑定值、RequestID/Digest 与 canonical
//     answers），同答案重试同 ID 由 Engine 去重，改答案换 ID；
//   - 在锁外同步调用 CardCommandSink.SubmitCardCommand；成功（Accepted 或 Duplicate）只删除该卡
//     草稿并清 Notice，绝不本地标 answered、不改 Question.Answers、不写 feed/气泡；
//     失败/错误保留草稿并 Notice 真实错误，返回 false。没有 sink 时不发送。
func (c *M3Controller) SubmitCardAnswer(cardID string) bool {
	active, cards, err := c.currentCardsForActions()
	if err != nil {
		_ = c.recordNotice(err)
		return false
	}
	card, ok := m3FindCardView(cards, cardID)
	if !ok {
		_ = c.recordNotice(fmt.Errorf("提交回答失败：卡片 %q 已不在当前会话视图中，未发送", cardID))
		return false
	}
	if okAns, reason := m3QuestionAnswerable(card); !okAns {
		_ = c.recordNotice(fmt.Errorf("提交回答被拒绝：%s，未发送", m3NonEmpty(reason, "当前问题卡不可回答")))
		return false
	}
	sessionID, err := m3CardCommandSession(card, active)
	if err != nil {
		_ = c.recordNotice(err)
		return false
	}
	if strings.TrimSpace(card.RunID) == "" {
		_ = c.recordNotice(errors.New("提交回答失败：卡片缺少 RunID，未发送"))
		return false
	}
	q := card.Question
	if strings.TrimSpace(q.RequestID) == "" || strings.TrimSpace(q.Digest) == "" {
		_ = c.recordNotice(errors.New("提交回答失败：问题卡缺少 RequestID/Digest 绑定，未发送"))
		return false
	}
	answers := m3QuestionAnswers(q, card.DraftAnswers)
	if verr := q.ValidateAnswers(answers); verr != nil {
		_ = c.recordNotice(fmt.Errorf("提交回答被拒绝：%w", verr))
		return false
	}
	payload, perr := json.Marshal(m3CardQuestionAnswerPayload{RequestID: q.RequestID, Digest: q.Digest, Answers: answers})
	if perr != nil {
		_ = c.recordNotice(fmt.Errorf("编码回答 payload 失败: %w", perr))
		return false
	}
	sink, ok := c.eng.(CardCommandSink)
	if !ok {
		_ = c.recordNotice(errors.New("提交回答失败：当前引擎未提供卡片命令能力（CardCommandSink），未发送"))
		return false
	}
	cmd := CardCommand{
		ID: m3QuestionAnswerActionID(card, q, answers), SessionID: sessionID, RunID: card.RunID,
		Kind: m3CardCommandKindQuestionAnswer, Payload: payload,
	}
	res, callErr := sink.SubmitCardCommand(context.Background(), cmd)
	if ferr := m3CardCommandFailure("提交回答", res, callErr); ferr != nil {
		_ = c.recordNotice(ferr)
		return false
	}
	c.mu.Lock()
	delete(c.cardDrafts, cardID)
	c.notice = ""
	c.mu.Unlock()
	return true
}

// submitCardRetry 是 P4d-1 review 卡 retry（rework.retry）的非危险直接发送路径：CardAction 已完成
// 最新 View 的卡片/动作存在性检查，这里再校验卡型/动作 Enabled/CommandKind/RunID/顶层 PackageID/
// 会话归属与 sink，然后在 c.mu 外同步调用 CardCommandSink.SubmitCardCommand(context.Background(), …)：
//   - 不建立 pendingConfirm、不要求 ReviewedDiff/Reason、不显示「需确认」、不异步、不自动确认；
//   - payload 精确 2 键 {runId, packageId}（取卡片自身的 RunID/顶层 PackageID），actionID 由
//     m3ReworkRetryActionID 稳定生成（覆盖 rework.retry/RunID/CardID/PackageID）；
//   - 成功（err==nil 且 Accepted 或 Duplicate）只清 Notice，不本地改卡/不本地把 Retryable 置 false/
//     不本地建 PendingRework/不写 feed/不发旧 Submit；失败/错误保留并 Notice 真实 Status/Reason/错误；
//   - 不改动 pendingConfirm/ReviewedDiff/cardDrafts，也不清除其它卡的确认输入。
func (c *M3Controller) submitCardRetry(card CardView, active string) bool {
	label := m3CardActionLabel(m3CardActionRetry)
	if _, ready, reason := m3RetryActionState(card); !ready {
		_ = c.recordNotice(fmt.Errorf("%s未执行：%s", label, reason))
		return false
	}
	sessionID, err := m3CardCommandSession(card, active)
	if err != nil {
		_ = c.recordNotice(err)
		return false
	}
	sink, ok := c.eng.(CardCommandSink)
	if !ok {
		_ = c.recordNotice(fmt.Errorf("%s失败：当前引擎未提供卡片命令能力（CardCommandSink），未发送", label))
		return false
	}
	payload, perr := json.Marshal(m3CardReworkRetryPayload{RunID: card.RunID, PackageID: card.PackageID})
	if perr != nil {
		_ = c.recordNotice(fmt.Errorf("%s失败：编码 payload 失败: %w", label, perr))
		return false
	}
	cmd := CardCommand{
		ID: m3ReworkRetryActionID(card), SessionID: sessionID, RunID: card.RunID,
		Kind: m3CardCommandKindReworkRetry, Payload: payload,
	}
	res, callErr := sink.SubmitCardCommand(context.Background(), cmd)
	if ferr := m3CardCommandFailure(label, res, callErr); ferr != nil {
		_ = c.recordNotice(ferr)
		return false
	}
	c.mu.Lock()
	c.notice = ""
	c.mu.Unlock()
	return true
}

// CardAction 是卡片动作入口：
//   - 危险动作（approve/merge/abandon/rework）：按最新 View 校验卡片/动作存在、卡型与动作白名单、
//     Enabled 与目标绑定（候选/摘要/PackageID/Pending/WorkMode/StepID 等），再只设置待确认快照
//     （pendingConfirm），绝不直接发送命令，也绝不自动勾选 ReviewedDiff；
//   - P4d-1 retry：review 卡的非危险动作，校验通过后直接同步发送 rework.retry（submitCardRetry），
//     不建确认、不要求 Reason/ReviewedDiff、不进入 ConfirmCardAction；
//   - 不存在/已失效/disabled/目标不完整 → Notice 真实原因，不发送、不设确认；
//   - answer 只经 SubmitCardAnswer；manual.rework（作为 action 名）与未知动作未接线 → Notice，即使
//     Enabled=true 也不设置确认、不调用 sink；
//   - approve → pendingConfirm{Reason:"", NeedReason:true, NeedReviewedDiff:true, ReviewedDiff:false,
//     RunID/PackageID/CandidateSHA 从当前最新卡冻结}；merge → NeedReviewedDiff:false，冻结
//     RunID/PackageID/CandidateSHA/ExpectedDigest/ManualOnly/WorkMode；rework → NeedReviewedDiff:false，
//     冻结 RunID/PackageID/CandidateSHA（merge 宿主另冻结 ExpectedDigest/ManualOnly/WorkMode 以重核）；
//     abandon → 保留 P4b 的
//     StepID/MemberID/StepStatus 冻结（并记录 RunID/PackageID 以加强一致校验）。
//   - 取消由 CancelCardConfirm 清空；异步 approve/merge/rework 正在提交期间（CardSubmitting 非 nil）
//     拒绝新的 CardAction（含 retry）并 Notice 实际在飞动作对应的「正在提交…」，避免替换 pendingConfirm/
//     并发重复提交。
func (c *M3Controller) CardAction(cardID, action string) {
	c.mu.Lock()
	inflight := c.cardSubmittingActionLocked()
	c.mu.Unlock()
	if inflight != "" {
		_ = c.recordNotice(m3CardSubmittingNoticeFor(inflight))
		return
	}
	active, cards, err := c.currentCardsForActions()
	if err != nil {
		_ = c.recordNotice(err)
		return
	}
	card, ok := m3FindCardView(cards, cardID)
	if !ok {
		_ = c.recordNotice(fmt.Errorf("卡片动作 %q 未执行：卡片 %q 已不在当前会话视图中", action, cardID))
		return
	}
	if _, found := m3CardActionButton(card, action); !found {
		_ = c.recordNotice(fmt.Errorf("卡片动作 %q 未执行：卡片 %q 当前没有该动作（可能已失效）", action, cardID))
		return
	}
	if action == m3CardActionRetry {
		// retry 是非危险动作：直接同步发送，不建 pendingConfirm、不要求 Reason/ReviewedDiff。
		c.submitCardRetry(card, active)
		return
	}
	if action == m3CardActionAnswer {
		// answer 是已接线的 P4b 动作，但它只经 SubmitCardAnswer（问题卡提交控件）发送，不走危险确认入口。
		_ = c.recordNotice(errors.New("卡片动作 \"answer\" 不由 CardAction 处理；请使用「提交回答」（SubmitCardAnswer），未发送"))
		return
	}
	if _, supported := m3CardActionKind(action); !supported {
		_ = c.recordNotice(fmt.Errorf("P4d 未接线：卡片动作 %q 当前不支持（仅支持 approve/merge/abandon/rework 与 review 的 retry），未发送", action))
		return
	}
	label := m3CardActionLabel(action)
	target, ready, reason := m3CardActionState(card, action)
	if !ready {
		_ = c.recordNotice(fmt.Errorf("%s未执行：%s", label, reason))
		return
	}
	if _, err := m3CardCommandSession(card, active); err != nil {
		_ = c.recordNotice(err)
		return
	}
	if strings.TrimSpace(card.RunID) == "" {
		_ = c.recordNotice(fmt.Errorf("%s未执行：卡片缺少 RunID", label))
		return
	}
	commandKind, _ := m3CardActionKind(action)
	confirm := &CardConfirmView{
		CardID: card.ID, Action: action,
		Label: m3NonEmpty(target.Button.Label, label), CommandKind: commandKind,
		Title: m3CardTitle(card), RunID: card.RunID, PackageID: target.PackageID,
		StepID: target.StepID, MemberID: target.MemberID, StepStatus: target.StepStatus,
		CandidateSHA: target.CandidateSHA, ExpectedDigest: target.ExpectedDigest,
		ManualOnly: target.ManualOnly, WorkMode: target.WorkMode,
		Reason: "", NeedReason: true, NeedReviewedDiff: action == m3CardActionApprove,
		ReviewedDiff: false, Dangerous: true,
	}
	c.mu.Lock()
	c.pendingConfirm = confirm
	c.notice = ""
	c.mu.Unlock()
}

// SetConfirmReason 更新待确认动作的原因原文（不 trim、不自动填默认理由、不发送）。
// 仅当 pendingConfirm 非空且没有异步提交在飞（cardSubmitting==nil）时生效；提交期间输入被冻结。
// 确认时由 ConfirmCardAction 校验 TrimSpace 非空。
func (c *M3Controller) SetConfirmReason(text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pendingConfirm == nil || c.cardSubmitting != nil {
		return
	}
	c.pendingConfirm.Reason = text
}

// SetReviewedDiff 更新待确认动作的复核差异勾选（仅当 pendingConfirm 非空且没有异步提交在飞时生效；
// 只由用户勾选信号调用；提交期间输入被冻结）。
// 仅 manual.approve 要求并发送 ReviewedDiff=true；merge/abandon 的确认不显示 checkbox，也绝不把该值
// 写进 package.merge/stop.abandon payload 或 actionID，更不会因它而改变发送条件。
func (c *M3Controller) SetReviewedDiff(v bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pendingConfirm == nil || c.cardSubmitting != nil {
		return
	}
	c.pendingConfirm.ReviewedDiff = v
}

// CancelCardConfirm 取消待确认动作：清空 pendingConfirm（含 Reason/ReviewedDiff），不发送任何命令，
// 也不改卡片或 Engine 状态。确认面板显示/重渲染/关闭从不自动确认。
// 异步提交进行中（cardSubmitting 非 nil）时忽略取消：命令已发出，必须等待真实结果；提交结束后可再取消。
func (c *M3Controller) CancelCardConfirm() {
	c.mu.Lock()
	if c.cardSubmitting == nil {
		c.pendingConfirm = nil
	}
	c.mu.Unlock()
}

// ConfirmCardAction 提交危险动作的二次确认（approve/merge/abandon/rework）：
//   - 要求 pendingConfirm 存在且匹配 cardID/action；CommandKind 必须与动作白名单对应的 Kind 精确一致；
//   - 四种动作都要求 Reason 原文 TrimSpace 非空；approve 还要求确认快照 ReviewedDiff==true（必须由用户
//     显式勾选），否则 Notice「必须勾选已复核差异」、保留确认、不发送；merge/abandon/rework 忽略
//     ReviewedDiff（不要求、不发送）；
//   - 重新读取最新 View（叠加草稿 overlay），按动作重新校验卡/动作存在、Enabled、卡型、CommandKind、
//     未 abandoned/published/审批已终结，以及目标绑定：approve 的 CandidateSHA、merge 的
//     CandidateSHA/ExpectedDigest、abandon 的 StepID、rework 的 CandidateSHA（及 merge 宿主冻结的
//     ExpectedDigest）；同时要求最新 RunID/PackageID 与首次冻结一致。
//     任一项变化/禁用/卡消失 → Notice 真实原因、保留确认输入、返回 false、不调用 sink；
//   - 在锁外同步调用 CardCommandSink；调用前重新核对 pending 仍是同一确认且 Reason 未变（approve 还要
//     ReviewedDiff 未变；其它冻结绑定相同），变了或已取消 → Notice、false、不发送；
//   - payload 精确：manual.approve 6 键 {packageId,candidateSha,reviewedDiff:true,confirmed:true,reason,actor}；
//     package.merge 6 键 {packageId,candidateSha,expectedDigest,confirmed:true,reason,actor}；
//     stop.abandon 4 键 {confirmed:true,reason,actor,stepId}；manual.rework 6 键
//     {runId,packageId,candidateSha,confirmed:true,reason,actor}（runId 等于 Command.RunID）；
//     均不发送无关键；actionID 分别由 m3ManualApproveActionID/m3PackageMergeActionID/
//     m3AbandonActionID/m3ManualReworkActionID 稳定生成；
//   - 成功（err==nil 且 Accepted 或 Duplicate）清 pendingConfirm 与 Notice，不本地改卡/不本地
//     published/不写 feed/不发旧 Submit；失败/错误保留确认与原因/复核勾选并 Notice 真实错误；
//   - 默认桌面包装层的 approve/merge/rework 异步提交期间（cardSubmitting 非 nil）再次调用会 Notice
//     「正在提交…」并返回 false、sink 零额外调用；同步核心由 ConfirmCardActionAsync 的 goroutine 以
//     内部 guard 调用。
func (c *M3Controller) ConfirmCardAction(cardID, action string) bool {
	c.mu.Lock()
	inflight := c.cardSubmittingActionLocked()
	c.mu.Unlock()
	if inflight != "" {
		_ = c.recordNotice(m3CardSubmittingNoticeFor(inflight))
		return false
	}
	return c.confirmCardActionCore(cardID, action, nil)
}

// ConfirmCardActionAsync 是 defaultM3Actions 的默认二次确认入口：对 approve/merge/rework 的二次确认
// 启动非渲染 goroutine 运行同步核心（approve/merge 的真实 Git 合并最长约 60s；manual.rework 也会取消
// 在飞写者并落盘等待停证，不能阻塞 UI 渲染线程）；abandon 与其它动作仍同步走 ConfirmCardAction。返回
// true 表示「已启动异步提交」（对非 approve/merge/rework 表示同步确认返回 true）；不代表 Engine 已接受，
// 最终结果/错误以 View/Notice 刷新为准。没有待确认、不匹配、已有提交在飞，或快照自身缺原因/勾选/必填
// 绑定（静态前置校验不通过，等同同步确认）时返回 false 并 Notice。
func (c *M3Controller) ConfirmCardActionAsync(cardID, action string) bool {
	if action != m3CardActionApprove && action != m3CardActionMerge && action != m3CardActionRework {
		return c.ConfirmCardAction(cardID, action)
	}
	c.mu.Lock()
	pending := c.pendingConfirm
	if pending == nil || pending.CardID != cardID || pending.Action != action {
		c.mu.Unlock()
		_ = c.recordNotice(fmt.Errorf("没有待确认的卡片动作 %q（卡片 %q），未发送", action, cardID))
		return false
	}
	if c.cardSubmitting != nil {
		inflight := c.cardSubmittingActionLocked()
		c.mu.Unlock()
		_ = c.recordNotice(m3CardSubmittingNoticeFor(inflight))
		return false
	}
	confirm := *pending
	expectedKind, _ := m3CardActionKind(action)
	// 对快照自身的静态前置校验同步做：不合法时等价于同步确认（不走 goroutine、不设 submitting），
	// 返回 false 并 Notice 真实原因。通过后才启动异步核心做最新 View 重校验/sink。
	staticValid := confirm.CommandKind == expectedKind &&
		strings.TrimSpace(confirm.Reason) != "" &&
		(action != m3CardActionApprove || confirm.ReviewedDiff) &&
		strings.TrimSpace(confirm.RunID) != "" &&
		strings.TrimSpace(confirm.PackageID) != "" &&
		strings.TrimSpace(confirm.CandidateSHA) != ""
	if action == m3CardActionMerge {
		staticValid = staticValid && strings.TrimSpace(confirm.ExpectedDigest) != ""
	}
	if !staticValid {
		c.mu.Unlock()
		// 同步核心会复跑同一组校验、保留 pending 并写真实 Notice；不会调用 sink（校验在 sink 之前返回）。
		return c.ConfirmCardAction(cardID, action)
	}
	token := &m3CardSubmitting{
		view: CardSubmittingView{
			CardID: confirm.CardID, Action: confirm.Action, Label: confirm.Label, CommandKind: confirm.CommandKind,
			RunID: confirm.RunID, PackageID: confirm.PackageID, CandidateSHA: confirm.CandidateSHA,
			ExpectedDigest: confirm.ExpectedDigest, Reason: confirm.Reason, ReviewedDiff: confirm.ReviewedDiff,
		},
		epoch: c.sessionEpoch,
	}
	c.cardSubmitting = token
	c.notice = ""
	c.mu.Unlock()
	go func() {
		defer c.finishCardSubmitting(token)
		c.confirmCardActionCore(cardID, action, &m3CardSubmitGuard{epoch: token.epoch, token: token})
	}()
	return true
}

// confirmCardActionCore 是 ConfirmCardAction/ConfirmCardActionAsync 共用的同步核心（既有校验/发送/清理
// 语义不变）。guard==nil 为同步直接调用；非 nil 为默认层异步提交：所有 Notice 与成功清理只在仍属同一
// 会话 epoch 且仍是同一提交 token 时生效，避免切换会话后旧 goroutine 把结果/提示写回新会话。
func (c *M3Controller) confirmCardActionCore(cardID, action string, guard *m3CardSubmitGuard) bool {
	if guard != nil && !c.cardSubmitGuardCurrent(guard) {
		return false
	}
	c.mu.Lock()
	pending := c.pendingConfirm
	if pending == nil || pending.CardID != cardID || pending.Action != action {
		c.mu.Unlock()
		_ = c.recordCardActionNotice(guard, fmt.Errorf("没有待确认的卡片动作 %q（卡片 %q），未发送", action, cardID))
		return false
	}
	confirm := *pending
	c.mu.Unlock()

	expectedKind, supported := m3CardActionKind(action)
	if !supported {
		_ = c.recordCardActionNotice(guard, fmt.Errorf("P4d 未接线：卡片动作 %q 不能通过确认提交，未发送", action))
		return false
	}
	failPrefix := m3CardConfirmPrefix(action)
	if confirm.CommandKind != expectedKind {
		whitelist := "P4c"
		if action == m3CardActionRework {
			whitelist = "P4d"
		}
		_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：待确认命令 %q 不在 %s 白名单（应为 %q），未发送", failPrefix, confirm.CommandKind, whitelist, expectedKind))
		return false
	}
	if strings.TrimSpace(confirm.Reason) == "" {
		_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：原因必填（不能只含空白），未发送", failPrefix))
		return false
	}
	if action == m3CardActionApprove && !confirm.ReviewedDiff {
		_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：必须勾选已复核差异（ReviewedDiff=true），未发送", failPrefix))
		return false
	}
	switch action {
	case m3CardActionApprove:
		if strings.TrimSpace(confirm.RunID) == "" || strings.TrimSpace(confirm.PackageID) == "" || strings.TrimSpace(confirm.CandidateSHA) == "" {
			_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：待确认目标缺少 RunID/PackageID/CandidateSHA，未发送", failPrefix))
			return false
		}
	case m3CardActionMerge:
		if strings.TrimSpace(confirm.RunID) == "" || strings.TrimSpace(confirm.PackageID) == "" ||
			strings.TrimSpace(confirm.CandidateSHA) == "" || strings.TrimSpace(confirm.ExpectedDigest) == "" {
			_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：待确认目标缺少 RunID/PackageID/CandidateSHA/ExpectedDigest，未发送", failPrefix))
			return false
		}
	case m3CardActionRework:
		if strings.TrimSpace(confirm.RunID) == "" || strings.TrimSpace(confirm.PackageID) == "" || strings.TrimSpace(confirm.CandidateSHA) == "" {
			_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：待确认目标缺少 RunID/PackageID/CandidateSHA，未发送", failPrefix))
			return false
		}
	case m3CardActionAbandon:
		if confirm.StepID == "" {
			_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：待确认目标缺少 StepID，未发送", failPrefix))
			return false
		}
	}

	if guard != nil && !c.cardSubmitGuardCurrent(guard) {
		return false
	}
	active, cards, err := c.currentCardsForActions()
	if err != nil {
		_ = c.recordCardActionNotice(guard, err)
		return false
	}
	card, ok := m3FindCardView(cards, cardID)
	if !ok {
		_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：卡片 %q 已不在当前会话视图中，未发送", failPrefix, cardID))
		return false
	}
	if strings.TrimSpace(card.RunID) == "" {
		_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：卡片缺少 RunID，未发送", failPrefix))
		return false
	}
	target, stateOK, reason := m3CardActionState(card, action)
	if !stateOK {
		_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：%s，未发送", failPrefix, reason))
		return false
	}
	// 确认期间归属或目标变化：必须把最新 View 重新算出的目标绑定与首次点击时冻结并展示给用户的
	// confirm 字段逐一比对。任一不一致一律拒绝，保留确认输入并让用户取消后重新确认；绝不能把没展示过
	// 的候选/摘要/步骤/包当作确认目标发送。
	if target.RunID != confirm.RunID {
		_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：目标 RunID 已变化（确认时 %q，最新 %q），未发送；请取消后重新确认",
			failPrefix, confirm.RunID, target.RunID))
		return false
	}
	if confirm.PackageID != "" && target.PackageID != confirm.PackageID {
		_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：目标 PackageID 已变化（确认时 %q，最新 %q），未发送；请取消后重新确认",
			failPrefix, confirm.PackageID, target.PackageID))
		return false
	}
	switch action {
	case m3CardActionAbandon:
		if target.StepID == "" || target.StepID != confirm.StepID {
			_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：目标 StepID 已变化（确认时 %q，最新 %q），未发送；请取消后重新确认",
				failPrefix, confirm.StepID, target.StepID))
			return false
		}
	case m3CardActionApprove:
		if target.CandidateSHA != confirm.CandidateSHA {
			_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：目标 CandidateSHA 已变化（确认时 %q，最新 %q），未发送；请取消后重新确认",
				failPrefix, confirm.CandidateSHA, target.CandidateSHA))
			return false
		}
	case m3CardActionMerge:
		if target.CandidateSHA != confirm.CandidateSHA {
			_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：目标 CandidateSHA 已变化（确认时 %q，最新 %q），未发送；请取消后重新确认",
				failPrefix, confirm.CandidateSHA, target.CandidateSHA))
			return false
		}
		if target.ExpectedDigest != confirm.ExpectedDigest {
			_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：目标 ExpectedDigest 已变化（确认时 %q，最新 %q），未发送；请取消后重新确认",
				failPrefix, confirm.ExpectedDigest, target.ExpectedDigest))
			return false
		}
	case m3CardActionRework:
		if target.CandidateSHA != confirm.CandidateSHA {
			_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：目标 CandidateSHA 已变化（确认时 %q，最新 %q），未发送；请取消后重新确认",
				failPrefix, confirm.CandidateSHA, target.CandidateSHA))
			return false
		}
		if target.ExpectedDigest != confirm.ExpectedDigest {
			_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：目标 ExpectedDigest 已变化（确认时 %q，最新 %q），未发送；请取消后重新确认",
				failPrefix, confirm.ExpectedDigest, target.ExpectedDigest))
			return false
		}
	}
	sessionID, err := m3CardCommandSession(card, active)
	if err != nil {
		_ = c.recordCardActionNotice(guard, err)
		return false
	}
	sink, ok := c.eng.(CardCommandSink)
	if !ok {
		_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：当前引擎未提供卡片命令能力（CardCommandSink），未发送", failPrefix))
		return false
	}

	// 外部调用前再核对一次待确认状态：等待期间用户可能改了原因、勾选、冻结目标或取消了确认，必须按最新
	// 输入提交或拒绝，不能用旧快照发送（尤其危险动作）。merge/abandon 不渲染 ReviewedDiff，也不因它拒绝。
	c.mu.Lock()
	if guard != nil && (c.sessionEpoch != guard.epoch || c.cardSubmitting != guard.token) {
		c.mu.Unlock()
		return false
	}
	cur := c.pendingConfirm
	if cur == nil || cur.CardID != cardID || cur.Action != action ||
		cur.Reason != confirm.Reason ||
		cur.RunID != confirm.RunID || cur.PackageID != confirm.PackageID ||
		cur.CandidateSHA != confirm.CandidateSHA || cur.ExpectedDigest != confirm.ExpectedDigest ||
		cur.StepID != confirm.StepID ||
		(action == m3CardActionApprove && cur.ReviewedDiff != confirm.ReviewedDiff) {
		c.mu.Unlock()
		_ = c.recordCardActionNotice(guard, fmt.Errorf("%s 未发送：确认输入已变化或已取消，请重新确认", failPrefix))
		return false
	}
	reasonRaw := confirm.Reason
	c.mu.Unlock()

	// 到这里最新目标仍与冻结快照完全一致；payload/actionID 只使用已展示并经再次校验的冻结值。
	var payload []byte
	var perr error
	var actionID string
	switch action {
	case m3CardActionApprove:
		payload, perr = json.Marshal(m3CardManualApprovePayload{
			PackageID: confirm.PackageID, CandidateSHA: confirm.CandidateSHA,
			ReviewedDiff: true, Confirmed: true, Reason: reasonRaw, Actor: m3CardActorLocalUser,
		})
		actionID = m3ManualApproveActionID(confirm)
	case m3CardActionMerge:
		payload, perr = json.Marshal(m3CardPackageMergePayload{
			PackageID: confirm.PackageID, CandidateSHA: confirm.CandidateSHA, ExpectedDigest: confirm.ExpectedDigest,
			Confirmed: true, Reason: reasonRaw, Actor: m3CardActorLocalUser,
		})
		actionID = m3PackageMergeActionID(confirm)
	case m3CardActionRework:
		payload, perr = json.Marshal(m3CardManualReworkPayload{
			RunID: confirm.RunID, PackageID: confirm.PackageID, CandidateSHA: confirm.CandidateSHA,
			Confirmed: true, Reason: reasonRaw, Actor: m3CardActorLocalUser,
		})
		actionID = m3ManualReworkActionID(confirm)
	case m3CardActionAbandon:
		payload, perr = json.Marshal(m3CardAbandonPayload{
			Confirmed: true, Reason: reasonRaw, Actor: m3CardActorLocalUser, StepID: confirm.StepID,
		})
		actionID = m3AbandonActionID(card, confirm.StepID, reasonRaw)
	}
	if perr != nil {
		_ = c.recordCardActionNotice(guard, fmt.Errorf("%s失败：编码 payload 失败: %w", failPrefix, perr))
		return false
	}
	cmd := CardCommand{
		ID: actionID, SessionID: sessionID, RunID: confirm.RunID, Kind: expectedKind, Payload: payload,
	}
	res, callErr := sink.SubmitCardCommand(context.Background(), cmd)
	if ferr := m3CardCommandFailure(failPrefix, res, callErr); ferr != nil {
		_ = c.recordCardActionNotice(guard, ferr)
		return false
	}
	c.mu.Lock()
	if guard == nil || (c.sessionEpoch == guard.epoch && c.cardSubmitting == guard.token) {
		if c.pendingConfirm != nil && c.pendingConfirm.CardID == cardID && c.pendingConfirm.Action == action {
			c.pendingConfirm = nil
		}
		c.notice = ""
	}
	c.mu.Unlock()
	return true
}

// applyCardDrafts 把 controller 的回答草稿叠加到已规范化/克隆的 CardView 上（controller 草稿优先），
// 不改 provider 内存，也不触碰 Question.Answers 的持久值；无 controller 草稿的卡保持 provider 值。
func applyCardDrafts(cards []CardView, drafts map[string]map[string]string) {
	if len(drafts) == 0 {
		return
	}
	for i := range cards {
		d := drafts[cards[i].ID]
		if len(d) == 0 {
			continue
		}
		merged := cloneStringMap(cards[i].DraftAnswers)
		if merged == nil {
			merged = make(map[string]string, len(d))
		}
		for k, v := range d {
			merged[k] = v
		}
		cards[i].DraftAnswers = merged
	}
}

// cloneCardConfirmView 复制确认快照，避免 View 调用方修改返回值污染 controller 的待确认输入。
func cloneCardConfirmView(in *CardConfirmView) *CardConfirmView {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}
