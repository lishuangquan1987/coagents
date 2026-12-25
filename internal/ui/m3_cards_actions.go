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

// P4b 卡片动作/命令协议常量。UI 不 import internal/engine：这里固定的是与 Engine 命令协议一致的
// 动作名、命令 Kind 与本地单用户审计标签（只是审计字段，不是安全身份认证）。
const (
	m3CardActionAnswer  = "answer"
	m3CardActionAbandon = "abandon"

	m3CardCommandKindQuestionAnswer = "questions.answer"
	m3CardCommandKindAbandonStop    = "stop.abandon"

	m3CardActorLocalUser = "local-user"
)

// CardConfirmView 是控制器管理的危险动作二次确认快照（M3View.CardConfirm）。
// 它只在用户点击 CardAction 后出现，记录被确认的目标与当前输入；故意没有 Confirmed 字段：
// 只有 ConfirmCardAction 在重新校验最新卡片/动作/绑定与必填项后，才会把确认写进命令 payload。
//
// P4b 仅 abandon 会设置它：NeedReason=true、NeedReviewedDiff=false、Reason 初始为空。
// ReviewedDiff 与 CandidateSHA/ExpectedDigest 只供后续 P4c 危险动作（approve/merge）复用同一
// 确认框架；P4b 的放弃等待 payload 绝不包含 ReviewedDiff。
//
// StepID/MemberID/StepStatus 是首次 CardAction 时冻结的目标摘要（来源当前最新卡片的
// Card.StepID/Abandon.StepID、Abandon.MemberID、Abandon.StepStatus）：确认区据此展示「对哪个
// 步骤/成员确认」；ConfirmCardAction 必须把最新 View 重新算出的 StepID 与这里的 StepID 比对，
// 不一致即拒绝，绝不把用户没看过的另一个步骤当作确认目标发送。
type CardConfirmView struct {
	CardID           string
	Action           string
	Label            string
	CommandKind      string
	Title            string
	StepID           string
	MemberID         string
	StepStatus       string
	CandidateSHA     string
	ExpectedDigest   string
	Reason           string
	NeedReason       bool
	NeedReviewedDiff bool
	ReviewedDiff     bool
	Dangerous        bool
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

// m3P4bCardActionKind 是 P4b 客户端白名单：只有 abandon → stop.abandon。
// approve/merge/retry/rework/answer 等绝不在此放行（即使服务端误标 Enabled=true）。
func m3P4bCardActionKind(action string) (string, bool) {
	if action == m3CardActionAbandon {
		return m3CardCommandKindAbandonStop, true
	}
	return "", false
}

// m3P4bCardActions 返回 P4b 原生渲染的卡片动作（仅 abandon）。
// answer 由问题卡的提交控件承载；approve/merge/retry/rework 属 P4c/P4d，即使 Enabled=true
// 也不在 P4b 渲染或发送。已放弃等待或无法确定 StepID 的卡不渲染按钮（只读展示）；命令 Kind
// 与白名单不符的动作不当作已支持动作渲染。
func m3P4bCardActions(card CardView) []CardButton {
	if card.Kind != CardKindAbandon {
		return nil
	}
	if card.Abandon != nil && card.Abandon.Abandoned {
		return nil
	}
	btn, ok := m3CardActionButton(card, m3CardActionAbandon)
	if !ok {
		return nil
	}
	if btn.CommandKind != "" && btn.CommandKind != m3CardCommandKindAbandonStop {
		return nil
	}
	if _, ok := m3AbandonStepID(card); !ok {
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
// 必须是 abandon 卡、已放弃等待的卡不能再次确认、动作存在且 Enabled、命令 Kind 属于 P4b 白名单、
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
		return btn, "", false, fmt.Sprintf("放弃等待动作的命令 %q 不在 P4b 白名单", btn.CommandKind)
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

// CardAction 是危险动作入口（P4b 仅 abandon）：先按最新 View 校验卡片/动作存在、Enabled 与 P4b
// 白名单，再只设置待确认快照（pendingConfirm），绝不直接发送命令。
//   - 不存在/已失效/disabled → Notice 真实原因，不发送、不设确认；
//   - approve/merge/retry/rework/answer 等未接线动作 → Notice「P4b 未接线」，即使 Enabled=true
//     也不设置确认、不调用 sink；
//   - abandon Enabled → pendingConfirm{Reason:"", NeedReason:true, NeedReviewedDiff:false,
//     StepID/MemberID/StepStatus 从当前最新卡冻结}，等待 SetConfirmReason + ConfirmCardAction；
//     取消由 CancelCardConfirm 清空。
func (c *M3Controller) CardAction(cardID, action string) {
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
	if action == m3CardActionAnswer {
		// answer 是已接线的 P4b 动作，但它只经 SubmitCardAnswer（问题卡提交控件）发送，不走危险确认入口。
		_ = c.recordNotice(errors.New("卡片动作 \"answer\" 不由 CardAction 处理；请使用「提交回答」（SubmitCardAnswer），未发送"))
		return
	}
	if action != m3CardActionAbandon {
		_ = c.recordNotice(fmt.Errorf("P4b 未接线：卡片动作 %q 当前不支持（仅支持 abandon），未发送", action))
		return
	}
	abandonBtn, _, ok, reason := m3AbandonActionState(card)
	if !ok {
		_ = c.recordNotice(fmt.Errorf("放弃等待未执行：%s", reason))
		return
	}
	stepID, memberID, stepStatus, targetOK := m3AbandonTarget(card)
	if !targetOK || stepID == "" {
		_ = c.recordNotice(errors.New("放弃等待未执行：卡片缺少可确认的 StepID"))
		return
	}
	if _, err := m3CardCommandSession(card, active); err != nil {
		_ = c.recordNotice(err)
		return
	}
	if strings.TrimSpace(card.RunID) == "" {
		_ = c.recordNotice(errors.New("放弃等待未执行：卡片缺少 RunID"))
		return
	}
	confirm := &CardConfirmView{
		CardID: card.ID, Action: action,
		Label: m3NonEmpty(abandonBtn.Label, "放弃等待"), CommandKind: m3CardCommandKindAbandonStop,
		Title: m3CardTitle(card), Reason: "",
		StepID: stepID, MemberID: memberID, StepStatus: stepStatus,
		NeedReason: true, NeedReviewedDiff: false, ReviewedDiff: false, Dangerous: true,
	}
	c.mu.Lock()
	c.pendingConfirm = confirm
	c.notice = ""
	c.mu.Unlock()
}

// SetConfirmReason 更新待确认动作的原因原文（不 trim、不自动填默认理由、不发送）。
// 仅当 pendingConfirm 非空时生效；确认时由 ConfirmCardAction 校验 TrimSpace 非空。
func (c *M3Controller) SetConfirmReason(text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pendingConfirm == nil {
		return
	}
	c.pendingConfirm.Reason = text
}

// SetReviewedDiff 更新待确认动作的复核差异勾选（仅当 pendingConfirm 非空时生效；仅为 P4c 预留）。
// P4b abandon 的 NeedReviewedDiff=false，ConfirmCardAction 绝不把它写进 stop.abandon payload。
func (c *M3Controller) SetReviewedDiff(v bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pendingConfirm == nil {
		return
	}
	c.pendingConfirm.ReviewedDiff = v
}

// CancelCardConfirm 取消待确认动作：清空 pendingConfirm（含 Reason/ReviewedDiff），不发送任何命令，
// 也不改卡片或 Engine 状态。确认面板显示/重渲染/关闭从不自动确认。
func (c *M3Controller) CancelCardConfirm() {
	c.mu.Lock()
	c.pendingConfirm = nil
	c.mu.Unlock()
}

// ConfirmCardAction 提交危险动作的二次确认（P4b 仅 abandon）：
//   - 要求 pendingConfirm 存在且匹配 cardID/action；再次核对 P4b 白名单；
//   - 重新读取最新 View，要求卡片/abandon 动作仍存在且 Enabled、未 Abandoned、StepID 可确定；
//     最新 StepID 必须等于首次点击时冻结并展示的 confirm.StepID（同卡改绑到另一步也拒绝）；
//     状态变化/禁用/卡消失/StepID 不一致一律拒绝且不发送（保留确认输入，便于状态恢复后重试或用户取消）；
//   - 必填原因 TrimSpace 后非空（原文入 payload，不 trim）；为空保留确认、Notice、返回 false；
//   - payload 为 {confirmed:true, reason:原文, actor:"local-user", stepId:...}（绝不带 ReviewedDiff），
//     Kind=stop.abandon，RunID/SessionID 取卡片，actionID 由 m3AbandonActionID 稳定生成；
//   - 在锁外同步调用 CardCommandSink；成功（Accepted 或 Duplicate）清 pendingConfirm 与 Notice，
//     不本地改卡片/abandoned 状态；失败/错误保留确认并 Notice 真实错误，不自动重试/循环。
func (c *M3Controller) ConfirmCardAction(cardID, action string) bool {
	c.mu.Lock()
	pending := c.pendingConfirm
	if pending == nil || pending.CardID != cardID || pending.Action != action {
		c.mu.Unlock()
		_ = c.recordNotice(fmt.Errorf("没有待确认的卡片动作 %q（卡片 %q），未发送", action, cardID))
		return false
	}
	confirm := *pending
	c.mu.Unlock()

	if _, supported := m3P4bCardActionKind(action); !supported || action != m3CardActionAbandon {
		_ = c.recordNotice(fmt.Errorf("P4b 未接线：卡片动作 %q 不能通过确认提交，未发送", action))
		return false
	}
	if confirm.CommandKind != m3CardCommandKindAbandonStop {
		_ = c.recordNotice(fmt.Errorf("确认放弃等待失败：待确认命令 %q 不在 P4b 白名单，未发送", confirm.CommandKind))
		return false
	}
	if confirm.StepID == "" {
		_ = c.recordNotice(errors.New("确认放弃等待失败：待确认目标缺少 StepID，未发送"))
		return false
	}
	// abandon 的确认原因永远必填（不依赖将来确认视图是否误设 NeedReason=false）；其它危险动作按其 NeedReason。
	if (action == m3CardActionAbandon || confirm.NeedReason) && strings.TrimSpace(confirm.Reason) == "" {
		_ = c.recordNotice(errors.New("确认放弃等待失败：原因必填（不能只含空白），未发送"))
		return false
	}

	active, cards, err := c.currentCardsForActions()
	if err != nil {
		_ = c.recordNotice(err)
		return false
	}
	card, ok := m3FindCardView(cards, cardID)
	if !ok {
		_ = c.recordNotice(fmt.Errorf("确认放弃等待失败：卡片 %q 已不在当前会话视图中，未发送", cardID))
		return false
	}
	_, latestStepID, stateOK, reason := m3AbandonActionState(card)
	if !stateOK {
		_ = c.recordNotice(fmt.Errorf("确认放弃等待失败：%s，未发送", reason))
		return false
	}
	// 确认期间卡片/步骤变化：必须把最新 View 重新算出的 StepID 与首次点击时冻结并展示给用户的
	// confirm.StepID 比对。不一致（同卡 ID 下 StepID/Abandon.StepID 被改绑到另一步骤）一律拒绝，
	// 保留确认输入并让用户取消后重新确认；绝不能把没展示过的步骤当作确认目标发送。
	if latestStepID == "" || latestStepID != confirm.StepID {
		_ = c.recordNotice(fmt.Errorf("确认放弃等待失败：目标 StepID 已变化（确认时 %q，最新 %q），未发送；请取消后重新确认",
			confirm.StepID, latestStepID))
		return false
	}
	sessionID, err := m3CardCommandSession(card, active)
	if err != nil {
		_ = c.recordNotice(err)
		return false
	}
	if strings.TrimSpace(card.RunID) == "" {
		_ = c.recordNotice(errors.New("确认放弃等待失败：卡片缺少 RunID，未发送"))
		return false
	}
	sink, ok := c.eng.(CardCommandSink)
	if !ok {
		_ = c.recordNotice(errors.New("确认放弃等待失败：当前引擎未提供卡片命令能力（CardCommandSink），未发送"))
		return false
	}

	// 外部调用前再核对一次待确认输入：等待期间用户可能改了原因或取消了确认，必须按最新输入
	// 提交或拒绝，不能用旧快照发送（尤其危险动作）。
	c.mu.Lock()
	if c.pendingConfirm == nil || c.pendingConfirm.CardID != cardID || c.pendingConfirm.Action != action ||
		c.pendingConfirm.Reason != confirm.Reason {
		c.mu.Unlock()
		_ = c.recordNotice(errors.New("确认放弃等待未发送：确认输入已变化或已取消，请重新确认"))
		return false
	}
	reasonRaw := confirm.Reason
	c.mu.Unlock()

	// 到这里 latestStepID == confirm.StepID；payload/actionID 使用已确认冻结的 confirm.StepID。
	confirmedStepID := confirm.StepID
	payload, perr := json.Marshal(m3CardAbandonPayload{
		Confirmed: true, Reason: reasonRaw, Actor: m3CardActorLocalUser, StepID: confirmedStepID,
	})
	if perr != nil {
		_ = c.recordNotice(fmt.Errorf("确认放弃等待失败：编码 payload 失败: %w", perr))
		return false
	}
	cmd := CardCommand{
		ID: m3AbandonActionID(card, confirmedStepID, reasonRaw), SessionID: sessionID, RunID: card.RunID,
		Kind: m3CardCommandKindAbandonStop, Payload: payload,
	}
	res, callErr := sink.SubmitCardCommand(context.Background(), cmd)
	if ferr := m3CardCommandFailure("确认放弃等待", res, callErr); ferr != nil {
		_ = c.recordNotice(ferr)
		return false
	}
	c.mu.Lock()
	if c.pendingConfirm != nil && c.pendingConfirm.CardID == cardID && c.pendingConfirm.Action == action {
		c.pendingConfirm = nil
	}
	c.notice = ""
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
