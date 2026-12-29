package acp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"coagents/internal/agent"
)

// RequestApprovalFunc 向用户/上层询问一次审批，返回绑定后的 Approval（含 Answer）。
type RequestApprovalFunc func(ctx context.Context, a agent.Approval) (agent.Approval, error)

// NewApprovalID 由 toolCallId、scope 与规范化参数摘要生成绑定 ID。
// 语义相同的 JSON（空白/键序不同）产生相同 ID；工具、参数值或作用域任一变化即换 ID。
func NewApprovalID(toolCallID, scope string, rawInput json.RawMessage) string {
	canon := canonicalJSON(rawInput)
	sum := sha256.Sum256([]byte(toolCallID + "\x00" + scope + "\x00" + string(canon)))
	return "appr-" + hex.EncodeToString(sum[:16])
}

func canonicalJSON(raw json.RawMessage) []byte {
	if len(bytes.TrimSpace(raw)) == 0 {
		return []byte("null")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return raw
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return b
}

// Approver 执行权限策略与审批绑定校验；任何未明确批准的路径都走向拒绝或取消。
type Approver struct {
	cb RequestApprovalFunc
}

// NewApprover 创建权限决策器。
func NewApprover(cb RequestApprovalFunc) *Approver {
	return &Approver{cb: cb}
}

type permOption struct {
	OptionID string `json:"optionId"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
}

type permRequest struct {
	SessionID string `json:"sessionId"`
	ToolCall  struct {
		ToolCallID string          `json:"toolCallId"`
		Title      string          `json:"title"`
		Kind       string          `json:"kind"`
		RawInput   json.RawMessage `json:"rawInput"`
		Locations  []struct {
			Path string `json:"path"`
		} `json:"locations"`
	} `json:"toolCall"`
	Options []permOption `json:"options"`
}

type permOutcome struct {
	Outcome struct {
		Outcome  string `json:"outcome"`
		OptionID string `json:"optionId,omitempty"`
	} `json:"outcome"`
}

func selectedOutcome(optionID string) permOutcome {
	var o permOutcome
	o.Outcome.Outcome = "selected"
	o.Outcome.OptionID = optionID
	return o
}

func cancelledOutcome() permOutcome {
	var o permOutcome
	o.Outcome.Outcome = "cancelled"
	return o
}

func chooseOption(opts []permOption, kinds ...string) (string, bool) {
	for _, k := range kinds {
		for _, o := range opts {
			if o.Kind == k && o.OptionID != "" {
				return o.OptionID, true
			}
		}
	}
	return "", false
}

func rejectOrCancel(opts []permOption) permOutcome {
	if id, ok := chooseOption(opts, "reject_once", "reject_always"); ok {
		return selectedOutcome(id)
	}
	return cancelledOutcome()
}

// HandlePermission 处理 session/request_permission。
// 原则：never、HostPolicy.RequestPermission=false、auto 均不替用户批准工具权限；
// ask 仅在回调返回答案、Answer 非 nil 且 ApprovalID 与本次绑定一致时才允许选 allow_once。
func (a *Approver) HandlePermission(ctx context.Context, policy agent.HostPolicy, roleApproval agent.ApprovalPolicy, params json.RawMessage) (any, *agent.HostError) {
	return a.handlePermission(ctx, policy, roleApproval, params, nil)
}

// handlePermission 是 HandlePermission 的内部实现；override 是 Driver 在只读 outbox 模式
// 注入的窄白名单（仅批准自有 outbox 白名单文件的一次 edit）。override 返回 true 时仍只选
// allow_once，绝不升级为 allow_always；override=false/缺失走原 never/ask/reject 逻辑。
func (a *Approver) handlePermission(ctx context.Context, policy agent.HostPolicy, roleApproval agent.ApprovalPolicy, params json.RawMessage, override func(json.RawMessage) bool) (any, *agent.HostError) {
	var req permRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return nil, &agent.HostError{Code: CodeInvalidParams, Message: "invalid session/request_permission params: " + err.Error()}
	}
	if override != nil && override(params) {
		if optID, ok := chooseOption(req.Options, "allow_once"); ok {
			return selectedOutcome(optID), nil
		}
		return cancelledOutcome(), nil
	}
	// scope 纳入 sessionId，防止不同会话间复用同一 ApprovalID。
	scope := req.SessionID + "\x00" + strings.Join(policy.WritableRoots, "\x00")
	id := NewApprovalID(req.ToolCall.ToolCallID, scope, req.ToolCall.RawInput)
	policyStr := string(roleApproval)
	if policyStr == "" {
		policyStr = "ask"
	}

	rec := agent.Approval{
		ID:      id,
		Request: req.ToolCall.Title,
		Action:  req.ToolCall.Kind,
		Scope:   scope,
		Policy:  policyStr,
	}

	if !policy.RequestPermission || policyStr == "never" || policyStr == "auto" {
		// 不替用户自动批准；有拒绝选项则明确拒绝，否则按协议取消本次权限请求。
		return rejectOrCancel(req.Options), nil
	}
	if policyStr != "ask" || a.cb == nil {
		return rejectOrCancel(req.Options), nil
	}

	askCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		askCtx, cancel = context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
	}
	answered, err := a.cb(askCtx, rec)
	if err != nil || answered.Answer == nil || answered.ID == "" || answered.ID != id {
		// 超时、未回答、回调错误或篡改 ApprovalID 均不得视为批准。
		return rejectOrCancel(req.Options), nil
	}
	if *answered.Answer {
		if optID, ok := chooseOption(req.Options, "allow_once"); ok {
			return selectedOutcome(optID), nil
		}
		// 入口未提供 allow_once 时不擅自升级为 allow_always。
		return cancelledOutcome(), nil
	}
	return rejectOrCancel(req.Options), nil
}
