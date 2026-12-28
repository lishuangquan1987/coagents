package ui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"coagents/internal/agent"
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
	// Warnings 是业务操作已生效但附属消息落盘失败等非致命告警（与 engine.CommandResult 一致）；
	// 失败结果里也可能带有原因说明，调用方必须原样保留，不能把告警变成成功。
	Warnings []string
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

	// 以下为卡片补充字段：CardID/SessionID/StepID/MemberID 与 CardView 对应，
	// Status 为 pending/answered/superseded；CanAnswer/AnswerReason 由 P4b 的
	// M3Controller 表单（SetCardAnswer/SubmitCardAnswer）与渲染层共同使用。
	CardID           string
	SessionID        string
	StepID           string
	MemberID         string
	Status           string
	CanAnswer        bool
	AnswerReason     string
	AnsweredActionID string
	AnswerStepID     string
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
	// Dangerous 表示该动作必须二次确认：P4c 的 approve/merge、P4b 的 abandon 与 P4d-2 的 manual.rework
	// 都只由 CardAction 打开确认面板，由 ConfirmCardAction 在用户二次确认后才发送。P4d-1 的 review retry
	// 是非危险动作：不进入确认面板，由 CardAction 直接同步发送 rework.retry；未知动作仍不渲染、不发送。
	Dangerous bool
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

// 卡片 Kind 取值（与 Engine 投影的 Card.Kind 一致）；UI 仅据此选择只读展示，不发起动作。
const (
	CardKindQuestion = "question"
	CardKindReview   = "review"
	CardKindApproval = "approval"
	CardKindMerge    = "merge"
	CardKindAbandon  = "abandon"
)

// CardView 是一张只读卡片的展示快照（由实现了 M3CardsProvider 的引擎按会话提供）。
// 它不绑定任何可变业务状态：卡片的新旧、可用性与结论完全来自 provider 字段；
// P4a 展示 Question/Review/Approval/Merge/Abandon 中已有的只读事实；P4b 起
// M3Controller 按 Card.Status/Question.CanAnswer/Actions 决定是否渲染可答控件与
// abandon 确认入口；P4c 起 approval/merge 卡分别按 Engine claims 渲染 approve/merge 确认入口
// 与各自的确认流程；P4d-1 起 review 卡按 Engine claims 渲染非危险 retry（rework.retry）入口，
// 点击直接同步发送；P4d-2 起 approval/merge 卡可按 Engine claims 同时渲染危险 rework
// （manual.rework）确认入口（unknown/未知动作仍不渲染、不发送）。
// DraftAnswers 只承载 M3Controller 的本地回答草稿 overlay，不修改 Question.Answers 的持久值。
type CardView struct {
	ID        string
	Kind      string
	SessionID string
	RunID     string
	PackageID string
	StepID    string
	MemberID  string
	Status    string
	Blocking  bool
	Title     string
	Summary   string
	Reason    string
	Question  *QuestionCard
	Review    *ReviewCardView
	Approval  *ApprovalCardView
	Merge     *MergeCardView
	Abandon   *AbandonCardView
	Actions   []CardButton
	// DraftAnswers 是 P4b 的本地回答草稿 overlay：由 M3Controller.View 把 cardDrafts 拷贝叠加到
	// provider 卡片上得到；无草稿时保持 provider 值（workbench 恒为 nil），不写回 provider。
	DraftAnswers map[string]string
}

// ReviewCardView 是审阅结论卡的只读字段：artifact/member/规则摘要、结论、问题列表与分片闸门进度。
// Gate.Known=false 时只表示本进程无法得知当前分片收齐情况，绝不能据此展示 0/N 或已收齐。
type ReviewCardView struct {
	ArtifactSHA   string
	ReviewMember  string
	ReviewMembers []string
	RuleDigest    string
	Verdict       string
	Summary       string
	Issues        []agent.Issue
	ReviewPassed  bool
	Gate          GateProgressView
}

// GateProgressView 是 ReviewGate 分片收齐进度的只读投影。
// Known=false 时 Shards 必须为空，界面只显示「进度未知」文案，不显示任何计数或「已收齐」。
type GateProgressView struct {
	Known         bool
	Status        string
	Complete      bool
	Approved      bool
	Reason        string
	MissingShards []string
	FailedShards  []string
	HumanShards   []string
	Shards        []ShardProgressView
}

// ShardProgressView 是单个审阅分片的只读进度（不含原始 review 正文/结果）。
type ShardProgressView struct {
	ShardID    string
	Member     string
	RequiredAC []string
	State      string
	Retries    int
	Diagnostic string
}

// ApprovalCardView 是待人工复核放行卡的只读字段（P4a 只展示，不提供批准动作）。
type ApprovalCardView struct {
	PackageID        string
	CandidateSHA     string
	GateComplete     bool
	GatePass         bool
	ManualOnly       bool
	EvidenceRequired bool
	BlockerBlocked   bool
}

// MergeCardView 是待确认合并/已发布结果卡的只读字段；Published=false 时不得声称已合并或已发布。
type MergeCardView struct {
	PackageID      string
	CandidateSHA   string
	ExpectedDigest string
	Pending        bool
	ManualOnly     bool
	MergeCommit    string
	Published      bool
	WorkMode       string
}

// AbandonCardView 是等待停止/放弃等待卡的只读字段；StopProven=false 时不得显示为安全停止。
type AbandonCardView struct {
	StepID        string
	MemberID      string
	StepStatus    string
	StopProven    bool
	Abandoned     bool
	Warning       string
	ScopeIntentID string
	UnknownScopes []string
}

// normalizeCardViews 过滤空卡（空 ID 或没有任何可展示字段）、按 ID 去重并保留 provider 的首次出现顺序，
// 同时深拷贝为不与 provider 共享内存的独立快照。无合法卡时返回 nil，不视为错误。
func normalizeCardViews(raw []CardView) []CardView {
	seen := make(map[string]struct{}, len(raw))
	out := make([]CardView, 0, len(raw))
	for _, c := range raw {
		if strings.TrimSpace(c.ID) == "" || !cardViewHasContent(c) {
			continue
		}
		if _, dup := seen[c.ID]; dup {
			continue
		}
		seen[c.ID] = struct{}{}
		out = append(out, cloneCardView(c))
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// cardViewHasContent 判断卡片是否有可展示内容（至少一个只读字段或对应 Kind 的只读负载）。
// RunID/MemberID/StepID/PackageID 等上下文标识、Actions 与 DraftAnswers 本身不算可展示内容。
func cardViewHasContent(c CardView) bool {
	if strings.TrimSpace(c.Kind) != "" || strings.TrimSpace(c.Status) != "" || c.Blocking ||
		strings.TrimSpace(c.Title) != "" || strings.TrimSpace(c.Summary) != "" || strings.TrimSpace(c.Reason) != "" {
		return true
	}
	return c.Question != nil || c.Review != nil || c.Approval != nil || c.Merge != nil || c.Abandon != nil
}

func cloneCardView(c CardView) CardView {
	out := c
	if c.Question != nil {
		q := cloneQuestionCard(*c.Question)
		out.Question = &q
	}
	if c.Review != nil {
		r := cloneReviewCardView(*c.Review)
		out.Review = &r
	}
	if c.Approval != nil {
		a := *c.Approval
		out.Approval = &a
	}
	if c.Merge != nil {
		m := *c.Merge
		out.Merge = &m
	}
	if c.Abandon != nil {
		a := *c.Abandon
		a.UnknownScopes = cloneSlice(a.UnknownScopes)
		out.Abandon = &a
	}
	out.Actions = cloneSlice(c.Actions)
	out.DraftAnswers = cloneStringMap(c.DraftAnswers)
	return out
}

func cloneQuestionCard(q QuestionCard) QuestionCard {
	out := q
	if q.Questions != nil {
		out.Questions = make([]QuestionSpec, len(q.Questions))
		for i, item := range q.Questions {
			out.Questions[i] = item
			out.Questions[i].Options = cloneSlice(item.Options)
		}
	}
	out.Answers = cloneStringMap(q.Answers)
	return out
}

func cloneReviewCardView(r ReviewCardView) ReviewCardView {
	out := r
	out.ReviewMembers = cloneSlice(r.ReviewMembers)
	out.Issues = cloneSlice(r.Issues)
	out.Gate = cloneGateProgressView(r.Gate)
	return out
}

func cloneGateProgressView(g GateProgressView) GateProgressView {
	out := g
	out.MissingShards = cloneSlice(g.MissingShards)
	out.FailedShards = cloneSlice(g.FailedShards)
	out.HumanShards = cloneSlice(g.HumanShards)
	if g.Shards != nil {
		out.Shards = make([]ShardProgressView, len(g.Shards))
		for i, shard := range g.Shards {
			out.Shards[i] = shard
			out.Shards[i].RequiredAC = cloneSlice(shard.RequiredAC)
		}
	}
	return out
}

func cloneSlice[T any](src []T) []T {
	if src == nil {
		return nil
	}
	out := make([]T, len(src))
	copy(out, src)
	return out
}

func cloneStringMap(src map[string]string) map[string]string {
	if src == nil {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}
