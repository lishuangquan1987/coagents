package acp

import (
	"context"
	"testing"
	"time"

	"coagents/internal/agent"
)

// TestReplayACPProtocolLifecycle 回放 ACP initialize -> session/new -> session/prompt/update -> 终态生命周期。
// 仅证明本地协议客户端行为，证据类别 local。
func TestReplayACPProtocolLifecycle(t *testing.T) {
	d := newHelperDriver(t, "host-bridge", t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	caps, err := d.Handshake(ctx)
	if err != nil {
		t.Fatalf("initialize handshake failed: %v", err)
	}
	_ = caps
	res, runErr := d.Run(ctx, agent.Request{
		MemberID: "reviewer.reviewer", Cwd: t.TempDir(), Prompt: "检查变更",
		Role: agent.RoleSpec{Prompt: "只读审核"}, Approval: "never",
	}, nil)
	if runErr != nil || res.Err != nil || res.Final == "" {
		t.Fatalf("replay ACP lifecycle failed: %+v err=%v", res, runErr)
	}
}
