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

// CardCommand 是 UI 发往唯一 Engine 的命令载荷（不 import internal/engine，避免并发编译耦合）。
type CardCommand struct {
	ID        string
	SessionID string
	RunID     string
	Kind      string
	Payload   json.RawMessage
}

// CardCommandResult 是 Engine 命令的同步回执。
type CardCommandResult struct {
	CommandID string
	Accepted  bool
	Duplicate bool
	Status    string
	Reason    string
}

// CardCommandSink 是交互卡片向唯一 Engine 发送命令的入口，由 Engine 适配器实现。
type CardCommandSink interface {
	SubmitCardCommand(ctx context.Context, cmd CardCommand) (CardCommandResult, error)
}

// QuestionSpec 是 UI 侧消费的问题结构（由 Engine 适配器从 agent.Question 转换）。
type QuestionSpec struct {
	ID       string
	Text     string
	Options  []string
	Blocking bool
}

// QuestionCard 绑定具体 questions.json 版本（Digest）与 RequestID 的问题卡。
type QuestionCard struct {
	RunID     string
	RequestID string
	Digest    string
	Questions []QuestionSpec
	Answered  bool
	Answers   map[string]string
}

// BuildQuestionCard 由 questions.json 原始字节与 RequestID 构造绑定版本的问题卡。
func BuildQuestionCard(runID, requestID string, raw []byte) (QuestionCard, error) {
	if requestID == "" {
		return QuestionCard{}, errors.New("RequestID 不能为空，问题卡必须绑定具体请求")
	}
	var doc struct {
		Questions []struct {
			ID       string   `json:"id"`
			Text     string   `json:"text"`
			Options  []string `json:"options"`
			Blocking bool     `json:"blocking"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return QuestionCard{}, fmt.Errorf("解析 questions.json: %w", err)
	}
	sum := sha256.Sum256(raw)
	card := QuestionCard{
		RunID:     runID,
		RequestID: requestID,
		Digest:    hex.EncodeToString(sum[:]),
		Answers:   map[string]string{},
	}
	for _, q := range doc.Questions {
		card.Questions = append(card.Questions, QuestionSpec{
			ID: q.ID, Text: q.Text, Options: append([]string(nil), q.Options...), Blocking: q.Blocking,
		})
	}
	return card, nil
}

// ValidateAnswers 校验选项合法性与阻塞问题是否齐全（纯本地表单校验，不修改业务状态）。
func (c *QuestionCard) ValidateAnswers(answers map[string]string) error {
	for _, q := range c.Questions {
		ans, ok := answers[q.ID]
		trimmed := strings.TrimSpace(ans)
		if q.Blocking && (!ok || trimmed == "") {
			return fmt.Errorf("阻塞问题 %s 未回答，不能提交拆解", q.ID)
		}
		if trimmed == "" {
			continue
		}
		if len(q.Options) > 0 {
			matched := false
			for _, opt := range q.Options {
				if opt == trimmed {
					matched = true
					break
				}
			}
			if !matched {
				return fmt.Errorf("问题 %s 的答案 %q 不在可选 ID 列表内", q.ID, ans)
			}
		}
	}
	return nil
}

// QuestionSubmission 是一次回答提交（携带动作幂等 ID、RequestID、Digest 与答案）。
type QuestionSubmission struct {
	ActionID  string
	RequestID string
	Digest    string
	Answers   map[string]string
}

// AnswerReceipt 是 Engine 受理回答后返回的回执记录。
type AnswerReceipt struct {
	ActionID  string
	RequestID string
	Result    CardCommandResult
}

// ReviewClaims 是 Engine 下发的 review/verdict 卡按钮权限与闸门事实。
type ReviewClaims struct {
	CanRework      bool
	CanApprove     bool
	CanMerge       bool
	MergePolicy    string
	GateComplete   bool
	MissingReasons map[string]string
}

// CardButton 是卡片上的一个操作按钮，Enabled 与 DisabledReason 完全来自 Engine claims。
type CardButton struct {
	Action         string
	Label          string
	CommandKind    string
	Enabled        bool
	DisabledReason string
}

// ReviewCard 绑定具体 artifact SHA、member 与规则摘要，不随新 HEAD 自动改绑。
type ReviewCard struct {
	RunID        string
	Member       string
	ArtifactSHA  string
	RuleDigest   string
	Buttons      []CardButton
	LastActionID string
	LastAccepted bool
	LastReason   string
}

// BuildReviewCard 按 Engine claims 构造绑定原快照 artifact 的结论卡片。
func BuildReviewCard(runID, member, artifactSHA, ruleDigest string, claims ReviewClaims) ReviewCard {
	c := ReviewCard{RunID: runID, Member: member, ArtifactSHA: artifactSHA, RuleDigest: ruleDigest}
	c.RefreshClaims(claims)
	return c
}

// RefreshClaims 只刷新按钮可用性，绝不改绑卡片上的 ArtifactSHA。
func (c *ReviewCard) RefreshClaims(claims ReviewClaims) {
	c.Buttons = []CardButton{
		buildButton("rework", "打回", "review.rework", claims.CanRework, claims),
		buildButton("approve", "通过", "review.approve", claims.CanApprove, claims),
		buildButton("merge", "合并", "review.merge", claims.CanMerge, claims),
	}
}

func buildButton(action, label, kind string, allowed bool, claims ReviewClaims) CardButton {
	b := CardButton{Action: action, Label: label, CommandKind: kind, Enabled: allowed}
	if !allowed {
		if reason := claims.MissingReasons[action]; reason != "" {
			b.DisabledReason = reason
		} else if !claims.GateComplete {
			b.DisabledReason = "审阅闸门未收齐或缺少必要证据"
		} else {
			b.DisabledReason = "当前策略或权限不允许该操作"
		}
	}
	return b
}

// PressButton 点击按钮：disabled 直接拒绝；可用则发送绑定原 artifact 的 Engine 命令，
// 卡片自身不写入 approved/pending 业务状态，只记录 Engine 回执是否接受。
func (c *ReviewCard) PressButton(ctx context.Context, action, actionID string, sink CardCommandSink) (CardCommandResult, error) {
	var btn *CardButton
	for i := range c.Buttons {
		if c.Buttons[i].Action == action {
			btn = &c.Buttons[i]
			break
		}
	}
	if btn == nil {
		return CardCommandResult{}, fmt.Errorf("未知卡片动作 %q", action)
	}
	if !btn.Enabled {
		return CardCommandResult{}, fmt.Errorf("操作 %s 当前不可用：%s", action, btn.DisabledReason)
	}
	if actionID == "" {
		return CardCommandResult{}, errors.New("动作 ActionID 不能为空")
	}
	payload, err := json.Marshal(map[string]string{
		"artifact":   c.ArtifactSHA,
		"member":     c.Member,
		"ruleDigest": c.RuleDigest,
		"action":     action,
	})
	if err != nil {
		return CardCommandResult{}, fmt.Errorf("编码卡片动作参数: %w", err)
	}
	res, err := sink.SubmitCardCommand(ctx, CardCommand{
		ID: actionID, RunID: c.RunID, Kind: btn.CommandKind, Payload: payload,
	})
	if err != nil {
		c.LastReason = err.Error()
		return res, fmt.Errorf("提交卡片动作 %s: %w", action, err)
	}
	c.LastActionID = actionID
	c.LastAccepted = res.Accepted
	c.LastReason = res.Reason
	return res, nil
}
