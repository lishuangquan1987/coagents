package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Message 是 UI 消费的群聊消息只读 DTO（由调用方从 Engine 消息投影转换，不反向依赖 internal/engine）。
type Message struct {
	ID                string
	RunID             string
	Author            string
	Kind              string
	Role              string
	Summary           string
	Body              string
	Refs              []string
	CollapseByDefault bool
	At                time.Time
}

// BubbleView 是一条气泡的纯展示结构；BodyText 只作文字/Markdown 展示，绝不解析为命令。
type BubbleView struct {
	Message    Message
	AuthorName string
	BodyText   string
	Collapsed  bool
	CanToggle  bool
	Summary    string
	Refs       []string
}

// QueuedInput 是运行期间进入 inbox 排队的输入；不冒充实时插话。
type QueuedInput struct {
	ID          string
	Text        string
	QueuedAt    time.Time
	Status      string // 固定为 "queued"
	BaseVersion uint64
}

// ChatInbox 是运行页群聊的 UI 本地展示状态（折叠、排队队列、已受理回执），不重建业务 reducer。
type ChatInbox struct {
	RunID        string
	Role         string
	Model        string
	Expanded     map[string]bool
	Queued       []QueuedInput
	answered     map[string]AnswerReceipt
	actionResult map[string]CardCommandResult
	engineState  map[string]string
}

// NewChatInbox 创建绑定指定 run 的本地展示状态容器。
func NewChatInbox(runID string) *ChatInbox {
	return &ChatInbox{
		RunID:        runID,
		Expanded:     map[string]bool{},
		answered:     map[string]AnswerReceipt{},
		actionResult: map[string]CardCommandResult{},
		engineState:  map[string]string{},
	}
}

func (c *ChatInbox) ensureMaps() {
	if c.Expanded == nil {
		c.Expanded = map[string]bool{}
	}
	if c.answered == nil {
		c.answered = map[string]AnswerReceipt{}
	}
	if c.actionResult == nil {
		c.actionResult = map[string]CardCommandResult{}
	}
	if c.engineState == nil {
		c.engineState = map[string]string{}
	}
}

// ToggleFold 切换本地消息展开状态（按 message ID 记忆，不改持久 Message）。
func (c *ChatInbox) ToggleFold(messageID string) {
	c.ensureMaps()
	c.Expanded[messageID] = !c.Expanded[messageID]
}

// Bubbles 把持久 Message 投影成本地气泡展示（折叠只影响 BodyText，正文只作纯文本/Markdown 展示）。
func (c *ChatInbox) Bubbles(messages []Message) []BubbleView {
	c.ensureMaps()
	out := make([]BubbleView, 0, len(messages))
	for _, m := range messages {
		canToggle := m.CollapseByDefault || shouldCollapseLocal(m.Body)
		collapsed := canToggle && !c.Expanded[m.ID]
		bodyText := m.Body
		if collapsed {
			lines := strings.Split(m.Body, "\n")
			if len(lines) > 3 {
				lines = lines[:3]
			}
			bodyText = strings.Join(lines, "\n")
			runes := []rune(bodyText)
			// 单行超长正文同样折叠到预览长度（如 120 字），完整全文始终在 Message.Body 保留。
			if len(runes) > 120 {
				bodyText = string(runes[:120])
			}
		}
		name := m.Author
		if m.Author == "user" {
			name = "我"
		} else if m.Author == "system" {
			name = "系统"
		}
		out = append(out, BubbleView{
			Message: m, AuthorName: name, BodyText: bodyText,
			Collapsed: collapsed, CanToggle: canToggle, Summary: m.Summary, Refs: append([]string(nil), m.Refs...),
		})
	}
	return out
}

func shouldCollapseLocal(body string) bool {
	return strings.Count(body, "\n")+1 > 6 || len([]rune(body)) > 600
}

// SubmitAnswers 提交问题卡回答：只有 Engine 返回 Accepted 才记为已回答；
// 同一 ActionID 重复提交幂等返回首次回执且不重复追加用户回答气泡；
// 过期 RequestID/Digest（发给 Engine 判定拒绝）或 Engine 拒绝均不假完成。
func (c *ChatInbox) SubmitAnswers(ctx context.Context, card *QuestionCard, sub QuestionSubmission, sink CardCommandSink, out *[]Message) (CardCommandResult, bool, error) {
	c.ensureMaps()
	if card == nil || sink == nil {
		return CardCommandResult{}, false, errors.New("问题卡或命令通道不能为空")
	}
	if sub.ActionID == "" {
		return CardCommandResult{}, false, errors.New("回答动作 ActionID 不能为空")
	}
	if prev, ok := c.actionResult[sub.ActionID]; ok {
		return prev, false, nil
	}
	if err := card.ValidateAnswers(sub.Answers); err != nil {
		return CardCommandResult{}, false, err
	}
	// 强制绑定卡片自身的 RequestID/Digest（绝不采用调用方 sub 里其它卡的 RequestID，防止跨卡混用或 Refs 矛盾）；
	// 若这张卡本身已过期，由 Engine 对绑定的旧 digest/RequestID 返回 Accepted=false 拒绝。
	reqID := card.RequestID
	digest := card.Digest
	payload, err := json.Marshal(map[string]any{
		"requestId": reqID,
		"digest":    digest,
		"answers":   sub.Answers,
	})
	if err != nil {
		return CardCommandResult{}, false, fmt.Errorf("编码回答参数: %w", err)
	}
	res, err := sink.SubmitCardCommand(ctx, CardCommand{
		ID: sub.ActionID, RunID: card.RunID, Kind: "questions.answer", Payload: payload,
	})
	if err != nil {
		// 传输/瞬时错误不写入幂等结果账本，允许同一 ActionID 重试。
		return res, false, fmt.Errorf("提交问题回答: %w", err)
	}
	c.actionResult[sub.ActionID] = res
	if !res.Accepted {
		return res, false, nil
	}
	// 只有 Engine 接受才落本地回执、标 answered 并追加一条用户全文气泡。
	c.answered[sub.ActionID] = AnswerReceipt{ActionID: sub.ActionID, RequestID: reqID, Result: res}
	card.Answered = true
	card.Answers = map[string]string{}
	var lines []string
	for _, q := range card.Questions {
		if v, ok := sub.Answers[q.ID]; ok && strings.TrimSpace(v) != "" {
			card.Answers[q.ID] = v
			lines = append(lines, fmt.Sprintf("%s（%s）：%s", q.ID, q.Text, v))
		}
	}
	for k, v := range sub.Answers {
		if _, known := card.Answers[k]; !known {
			card.Answers[k] = v
			lines = append(lines, fmt.Sprintf("%s：%s", k, v))
		}
	}
	if out != nil {
		*out = append(*out, Message{
			ID: "answer-" + sub.ActionID, RunID: card.RunID, Author: "user", Kind: "answer",
			Body: strings.Join(lines, "\n"), Refs: []string{card.RequestID, card.Digest}, At: time.Now().UTC(),
		})
	}
	return res, true, nil
}

// SubmitOrQueue 在运行中把输入放入排队队列（不发送 Engine 运行命令、不改冻结角色/模型）；
// 仅在当前无运行中 step 且 inboxVersion >= minInboxVersion 时才向 Engine 提交新 run 输入。
func (c *ChatInbox) SubmitOrQueue(ctx context.Context, text, actionID string, runActive bool, inboxVersion, minInboxVersion uint64, sink CardCommandSink, out *[]Message) (queued bool, err error) {
	c.ensureMaps()
	if strings.TrimSpace(text) == "" {
		return false, errors.New("输入内容为空")
	}
	if runActive || inboxVersion < minInboxVersion {
		c.Queued = append(c.Queued, QueuedInput{
			ID: actionID, Text: text, Status: "queued", BaseVersion: inboxVersion, QueuedAt: time.Now().UTC(),
		})
		return true, nil
	}
	if err := c.sendNewRunInput(ctx, actionID, text, sink); err != nil {
		return false, err
	}
	if out != nil {
		*out = append(*out, userInputMessage(c.RunID, actionID, text))
	}
	return false, nil
}

// FlushQueued 在当前 run 空闲且到达可接受 inbox 版本时，按序提交排队输入给 Engine。
// 传入 runActive=true（推荐显式传）时若 run 仍在运行一律不发送；为防误用默认在存在未结束状态时也谨慎只按参数判断。
func (c *ChatInbox) FlushQueued(ctx context.Context, inboxVersion, minInboxVersion uint64, sink CardCommandSink, out *[]Message, runActive ...bool) (int, error) {
	c.ensureMaps()
	isActive := len(runActive) > 0 && runActive[0]
	if isActive || inboxVersion < minInboxVersion || len(c.Queued) == 0 {
		return 0, nil
	}
	sent := 0
	for _, q := range c.Queued {
		if err := c.sendNewRunInput(ctx, q.ID, q.Text, sink); err != nil {
			c.Queued = append([]QueuedInput(nil), c.Queued[sent:]...)
			return sent, err
		}
		sent++
		if out != nil {
			*out = append(*out, userInputMessage(c.RunID, q.ID, q.Text))
		}
	}
	c.Queued = nil
	return sent, nil
}

func (c *ChatInbox) sendNewRunInput(ctx context.Context, actionID, text string, sink CardCommandSink) error {
	if actionID == "" {
		actionID = fmt.Sprintf("inbox-%d", time.Now().UTC().UnixNano())
	}
	payload, err := json.Marshal(map[string]string{
		"text": text, "role": c.Role, "model": c.Model,
	})
	if err != nil {
		return fmt.Errorf("编码排队输入: %w", err)
	}
	res, err := sink.SubmitCardCommand(ctx, CardCommand{
		ID: actionID, RunID: c.RunID, Kind: "run.continue", Payload: payload,
	})
	if err != nil {
		return fmt.Errorf("提交新 run 输入: %w", err)
	}
	if !res.Accepted {
		return fmt.Errorf("Engine 拒绝新 run 输入：%s", res.Reason)
	}
	return nil
}

func userInputMessage(runID, actionID, text string) Message {
	return Message{
		ID: "user-" + actionID, RunID: runID, Author: "user", Kind: "user-input",
		Body: text, At: time.Now().UTC(),
	}
}

// BusinessStatus 只返回来自 Engine 投影同步的业务状态；本地输入无法写入 pending/approved。
func (c *ChatInbox) BusinessStatus(key string) string {
	return c.engineState[key]
}

// ObserveEngineState 从 Engine 投影同步只读业务状态（唯一写入口）。
func (c *ChatInbox) ObserveEngineState(states map[string]string) {
	c.ensureMaps()
	for k, v := range states {
		c.engineState[k] = v
	}
}

// LocalDraftPreview 把本地输入作为纯展示草稿返回；pending/approved 业务状态只能由 ObserveEngineState 写入。
func (c *ChatInbox) LocalDraftPreview(text string) string {
	return strings.Clone(text)
}
