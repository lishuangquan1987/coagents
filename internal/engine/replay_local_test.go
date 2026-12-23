package engine_test

import (
	"context"
	"encoding/json"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/acp"
)

// TestReplayHostPermissionAndCancel 验证宿主权限拒绝与取消事实契约（仅 local 回放）。
func TestReplayHostPermissionAndCancel(t *testing.T) {
	called := 0
	h := acp.NewHost(acp.HostConfig{
		Policy:         agent.HostPolicy{WriteFiles: false, RequestPermission: false},
		ApprovalPolicy: "never",
		RequestApproval: func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
			called++
			yes := true
			a.Answer = &yes
			return a, nil
		},
	})
	defer h.Close()

	// read-only/never 下 fs/write_text_file 必须拒绝，绝不回假成功。
	_, herr := h.Handle(context.Background(), "fs/write_text_file", json.RawMessage(`{"path":"should-not-exist.txt","content":"x"}`))
	if herr == nil {
		t.Fatal("write_text_file succeeded despite WriteFiles=false")
	}
	// session/request_permission 在 never 下必须选 reject，不能选 allow。
	reply, herr2 := h.Handle(context.Background(), "session/request_permission", json.RawMessage(`{"sessionId":"s1","toolCall":{"toolCallId":"tc-1","title":"run"},"options":[{"optionId":"allow-1","kind":"allow_once"},{"optionId":"reject-1","kind":"reject_once"}]}`))
	if herr2 != nil {
		t.Fatalf("permission request itself should return protocol outcome, got %v", herr2)
	}
	raw, _ := json.Marshal(reply)
	if called != 0 {
		t.Fatalf("never policy invoked approval callback %d times", called)
	}
	var out struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Outcome.OptionID == "allow-1" || out.Outcome.OptionID == "" && out.Outcome.Outcome != "cancelled" {
		t.Fatalf("never policy approved permission: %s", raw)
	}
}
