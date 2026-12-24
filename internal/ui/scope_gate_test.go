package ui

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
)

// recordingScopeGate 记录每次 AdmitAction 请求并放行，用于断言 LocalEngine 的 Request 注入。
type recordingScopeGate struct {
	mu    sync.Mutex
	calls []agent.GateRequest
}

func (g *recordingScopeGate) AdmitAction(req agent.GateRequest) agent.GateDecision {
	g.mu.Lock()
	g.calls = append(g.calls, req)
	g.mu.Unlock()
	return agent.GateDecision{Allowed: true, Status: "admitted", Evidence: "test gate allow"}
}

func (g *recordingScopeGate) snapshotCalls() []agent.GateRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]agent.GateRequest(nil), g.calls...)
}

// 桌面/CLI 真实路径接线：LocalEngine 构造的驱动轮次请求必须携带写域准入门与轮次上下文。
// 用不存在的 dsh 入口让轮次快速如实失败，不启动任何真实模型任务。
func TestLocalEngineRunRequestCarriesScopeGate(t *testing.T) {
	repo := initGitRepo(t)
	globalDir := t.TempDir()
	gate := &recordingScopeGate{}
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: gate})

	eng.mu.Lock()
	eng.proj.Discovery.Instances = []DriverInstance{{
		ID: "dsh-missing", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH",
		Path: filepath.Join(t.TempDir(), "no-such-dsh.exe"), Status: agent.AgentAvailable,
		Caps: agent.Caps{Sandbox: true},
	}}
	eng.mu.Unlock()

	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	sid := eng.Projection().ActiveSessionID
	if err := eng.Submit(Command{Kind: "submit-input", SessionID: sid, Text: "第一条输入"}); err != nil {
		t.Fatalf("首条有效输入应冻结并启动轮次: %v", err)
	}
	// 只读角色（analyst）的诚实声明是完整空写域：按冻结权限不宣告任何写键。
	waitRunFinished(t, eng, sid)
	p, _ := findSessionProjection(eng.Projection(), sid)
	if p.Run == nil || p.Run.Status != "failed" || p.Run.Err == "" {
		t.Fatalf("入口缺失必须如实失败并保留诊断: %+v", p.Run)
	}
	calls := gate.snapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("首个驱动轮次必须恰好过一次准入门: %d", len(calls))
	}
	got := calls[0]
	if got.Kind != "model" || got.RunID == "" || got.Member != "analyst" {
		t.Fatalf("模型回合准入门上下文错误: %+v", got)
	}
	if !got.Plan.WriteKeys.Complete || len(got.Plan.WriteKeys.Keys) != 0 {
		t.Fatalf("只读角色的 M1 轮次必须声明完整空写域: %+v", got.Plan.WriteKeys)
	}
	if !strings.EqualFold(filepath.Clean(got.RepoIdentity), filepath.Clean(repo)) {
		t.Fatalf("RepoIdentity 应为规范工作区路径: got=%q want=%q", got.RepoIdentity, repo)
	}

	// 工作区可写角色（coder）：声明会话工作区为有限写域（Kind=repo）。
	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "coder"}); err != nil {
		t.Fatalf("open-workspace coder: %v", err)
	}
	sid2 := eng.Projection().ActiveSessionID
	if err := eng.Submit(Command{Kind: "submit-input", SessionID: sid2, Text: "第一条输入"}); err != nil {
		t.Fatalf("coder 首条有效输入应冻结并启动轮次: %v", err)
	}
	waitRunFinished(t, eng, sid2)
	calls = gate.snapshotCalls()
	if len(calls) != 2 {
		t.Fatalf("第二个驱动轮次必须同样过准入门: %d", len(calls))
	}
	got2 := calls[1]
	if got2.Member != "coder" || !got2.Plan.WriteKeys.Complete ||
		len(got2.Plan.WriteKeys.Keys) != 1 || got2.Plan.WriteKeys.Keys[0].Kind != "repo" ||
		!strings.EqualFold(filepath.Clean(got2.Plan.WriteKeys.Keys[0].Identity), filepath.Clean(repo)) {
		t.Fatalf("可写角色的 M1 轮次必须把会话工作区声明为有限写域（Kind=repo）: %+v", got2.Plan)
	}
}

func waitRunFinished(t *testing.T, eng *LocalEngine, sid string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if s, ok := findSessionProjection(eng.Projection(), sid); ok && s.Run != nil && s.Run.Status != "running" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("轮次未在等待期限内结束: sid=%s", sid)
}

// 默认装配必须自动构造准入门；显式拆掉门（等价装配方未配置）时启动驱动轮次必须 fail-closed 拒绝，
// 不冻结会话、不创建运行投影。
func TestLocalEngineWithoutGateRefusesDriverTurn(t *testing.T) {
	repo := initGitRepo(t)
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
	if eng.gate == nil {
		t.Fatal("默认 NewLocalEngine 装配必须构造写域准入门（cmd 两二进制共用此构造点）")
	}

	eng.mu.Lock()
	eng.gate = nil
	eng.proj.Discovery.Instances = []DriverInstance{{
		ID: "dsh-1", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH",
		Path: filepath.Join(t.TempDir(), "no-such-dsh.exe"), Status: agent.AgentAvailable,
	}}
	eng.mu.Unlock()

	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	sid := eng.Projection().ActiveSessionID
	err := eng.Submit(Command{Kind: "submit-input", SessionID: sid, Text: "第一条输入"})
	if err == nil || !strings.Contains(err.Error(), "准入门") {
		t.Fatalf("未配置准入门时必须拒绝启动驱动轮次: err=%v", err)
	}
	if s, ok := findSessionProjection(eng.Projection(), sid); ok {
		if s.Frozen {
			t.Fatal("拒绝启动不得冻结会话（首条输入未生效）")
		}
		if s.Run != nil {
			t.Fatal("拒绝启动不得创建运行投影")
		}
	}
}
