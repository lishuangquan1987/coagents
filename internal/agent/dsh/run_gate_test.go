package dsh

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"coagents/internal/agent"
)

// gateRecorder 记录每次 AdmitAction 请求；allow=false 时统一拒绝。
type gateRecorder struct {
	mu    sync.Mutex
	calls []agent.GateRequest
	allow bool
}

func (g *gateRecorder) AdmitAction(req agent.GateRequest) agent.GateDecision {
	g.mu.Lock()
	g.calls = append(g.calls, req)
	g.mu.Unlock()
	if g.allow {
		return agent.GateDecision{Allowed: true, Status: "admitted", Evidence: "test gate allow"}
	}
	return agent.GateDecision{Allowed: false, Status: "blocked", Reasons: []string{"存在 Cancelling 墓碑，禁止模型回合"}}
}

func (g *gateRecorder) snapshotCalls() []agent.GateRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]agent.GateRequest(nil), g.calls...)
}

func gateTestPlan() agent.ActionPlan {
	return agent.ActionPlan{
		ID: "ap-1", MemberID: "coder.c1", EntryProfile: "package-owns", Operation: "write",
		WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{
			{Kind: "path", Identity: "repo-x", Resource: "pkg/a.go"},
		}},
	}
}

// 模型回合（进程启动）前必须先过写域准入门；拒绝时不得解析入口、不得启动进程。
func TestRunWithFactsGateDeniesModelTurnBeforeProcessStart(t *testing.T) {
	d := NewDriver(Config{EntryPath: filepath.Join(t.TempDir(), "no-such-dsh-entry")})
	g := &gateRecorder{}
	req := agent.Request{
		Cwd: t.TempDir(), MemberID: "coder.c1",
		RunID: "run-9", IntentID: "scope-9", RepoIdentity: "repo-x",
		Plan: gateTestPlan(), Gate: g,
	}
	res, _, err := d.RunWithFacts(context.Background(), req, nil)
	if err == nil {
		t.Fatal("准入门拒绝必须返回错误")
	}
	if res.Err == nil || res.ErrKind != agent.ErrScopeBlocked {
		t.Fatalf("结果必须为 scope-blocked 失败: %+v", res)
	}
	if !res.KnownNoWrites {
		t.Fatalf("启动前准入门拒绝必须明确证明零写入（否则 Engine 会保留未使用墓碑）: %+v", res)
	}
	if !strings.Contains(err.Error(), "scope gate denied") {
		t.Fatalf("错误必须结构化携带准入门拒绝原因: %v", err)
	}
	// 关键证据：拒绝发生在入口探测/解析之前，而不是「入口未找到」的常规失败路径。
	if strings.Contains(err.Error(), "入口未找到") || strings.Contains(err.Error(), "Probe") {
		t.Fatalf("拒绝必须先于入口探测与进程启动: %v", err)
	}
	calls := g.snapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("准入门应被恰好调用 1 次，实际 %d", len(calls))
	}
	got := calls[0]
	if got.Kind != "model" {
		t.Fatalf("模型回合准入门 Kind 应为 model: %+v", got)
	}
	if got.IntentID != "scope-9" || got.RunID != "run-9" || got.Member != "coder.c1" {
		t.Fatalf("准入门请求缺少步骤上下文: %+v", got)
	}
	if got.Plan.ID != "ap-1" || len(got.Plan.WriteKeys.Keys) != 1 || got.Plan.WriteKeys.Keys[0].Resource != "pkg/a.go" {
		t.Fatalf("准入门请求必须携带步骤 ActionPlan: %+v", got.Plan)
	}
	if got.Cwd != req.Cwd || got.RepoIdentity != "repo-x" {
		t.Fatalf("准入门请求 cwd/repoIdentity 透传错误: %+v", got)
	}
	if got.Frozen.ReadOnly {
		t.Fatalf("非只读请求不得标记 ReadOnly: %+v", got.Frozen)
	}
}

// 准入门放行时按原有路径继续（入口缺失走常规探测失败，而不是被门短路）。
func TestRunWithFactsGateAllowsProceedsToNormalPath(t *testing.T) {
	d := NewDriver(Config{EntryPath: filepath.Join(t.TempDir(), "no-such-dsh-entry")})
	g := &gateRecorder{allow: true}
	req := agent.Request{
		Cwd: t.TempDir(), MemberID: "coder.c1",
		RunID: "run-9", IntentID: "scope-9", RepoIdentity: "repo-x",
		Plan: gateTestPlan(), Gate: g,
	}
	_, _, err := d.RunWithFacts(context.Background(), req, nil)
	if err == nil {
		t.Fatal("入口缺失必须按常规路径失败")
	}
	if strings.Contains(err.Error(), "scope gate denied") {
		t.Fatalf("放行后不得再出现准入门拒绝: %v", err)
	}
	if !strings.Contains(err.Error(), "入口未找到") && !strings.Contains(err.Error(), "Probe") {
		t.Fatalf("放行后应进入入口探测常规失败: %v", err)
	}
	if len(g.snapshotCalls()) != 1 {
		t.Fatal("放行路径同样必须先过准入门")
	}
}
