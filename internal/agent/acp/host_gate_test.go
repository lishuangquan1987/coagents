package acp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"coagents/internal/agent"
)

// fakeGate 是准入门测试夹具：记录每次 AdmitAction 请求，按工具名返回拒绝判定，其余放行。
type fakeGate struct {
	mu     sync.Mutex
	calls  []agent.GateRequest
	denied map[string]agent.GateDecision
}

func (g *fakeGate) AdmitAction(req agent.GateRequest) agent.GateDecision {
	g.mu.Lock()
	g.calls = append(g.calls, req)
	g.mu.Unlock()
	if d, ok := g.denied[req.Tool]; ok {
		return d
	}
	return agent.GateDecision{Allowed: true, Status: "admitted", Evidence: "fake-gate allow"}
}

func (g *fakeGate) snapshotCalls() []agent.GateRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]agent.GateRequest(nil), g.calls...)
}

func gateDeny(status string, reasons ...string) agent.GateDecision {
	return agent.GateDecision{Allowed: false, Status: status, Reasons: reasons}
}

// recordingGate 记录每次门请求并放行，用于锁定 Request→gateContext→HostConfig→逐工具门请求的装配链。
type recordingGate struct {
	mu    sync.Mutex
	calls []agent.GateRequest
}

func (g *recordingGate) AdmitAction(req agent.GateRequest) agent.GateDecision {
	g.mu.Lock()
	g.calls = append(g.calls, req)
	g.mu.Unlock()
	return agent.GateDecision{Allowed: true, Status: "admitted", Evidence: "recording-gate allow"}
}

func (g *recordingGate) snapshotCalls() []agent.GateRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]agent.GateRequest(nil), g.calls...)
}

func mustJSONRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// 准入门必须在宿主真正执行工具之前调用，拒绝时不得产生任何副作用且错误结构化。
func TestHostGateRunsAdmitBeforeToolExecution(t *testing.T) {
	root := t.TempDir()
	existing := filepath.Join(root, "existing.txt")
	if err := os.WriteFile(existing, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "blocked.txt")

	gate := &fakeGate{denied: map[string]agent.GateDecision{
		"fs/write_text_file": gateDeny("blocked", "存在 Cancelling 墓碑，禁止共享写入"),
		"fs/read_text_file":  gateDeny("blocked", "存在 Cancelling 墓碑，禁止共享读取"),
	}}
	h := NewHost(HostConfig{
		Policy:   agent.HostPolicy{ReadFiles: true, WriteFiles: true, WritableRoots: []string{root}},
		Cwd:      root,
		Gate:     gate,
		RunID:    "run-1",
		IntentID: "scope-step-1",
		Member:   "coder.c1",
		Frozen:   agent.GatePermission{Sandbox: "workspace-write"},
	})
	defer h.Close()

	_, herr := h.Handle(context.Background(), "fs/write_text_file",
		mustJSONRaw(t, map[string]any{"path": target, "content": "must-not-land"}))
	if herr == nil {
		t.Fatal("被准入门拒绝的 fs/write_text_file 必须返回 HostError")
	}
	if herr.Code != CodeUnsupported {
		t.Fatalf("拒绝错误码应为 CodeUnsupported(-32000)，得到 %d", herr.Code)
	}
	if !strings.Contains(herr.Message, "scope-blocked") || !strings.Contains(herr.Message, "Cancelling") {
		t.Fatalf("拒绝错误必须结构化携带 scope-blocked 与原因: %q", herr.Message)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("拒绝后文件不得被写入: %v", err)
	}

	if _, herr := h.Handle(context.Background(), "fs/read_text_file",
		mustJSONRaw(t, map[string]any{"path": existing})); herr == nil || !strings.Contains(herr.Message, "scope-blocked") {
		t.Fatalf("被拒绝的 fs/read_text_file 必须返回 scope-blocked HostError: %+v", herr)
	}

	calls := gate.snapshotCalls()
	if len(calls) != 2 {
		t.Fatalf("准入门应被恰好调用 2 次（先 Admit 后执行/拒绝），实际 %d", len(calls))
	}
	writeReq := calls[0]
	if writeReq.Kind != "tool" || writeReq.Tool != "fs/write_text_file" {
		t.Fatalf("工具调用准入门 Kind/Tool 错误: %+v", writeReq)
	}
	if writeReq.IntentID != "scope-step-1" || writeReq.RunID != "run-1" || writeReq.Member != "coder.c1" {
		t.Fatalf("准入门请求缺少步骤上下文: %+v", writeReq)
	}
	if writeReq.Frozen.Sandbox != "workspace-write" {
		t.Fatalf("准入门请求必须携带冻结权限: %+v", writeReq.Frozen)
	}
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(writeReq.Args, &args); err != nil || args.Path != target {
		t.Fatalf("准入门请求必须携带原始工具参数: err=%v args=%s", err, writeReq.Args)
	}
	if !writeReq.Plan.WriteKeys.Complete || len(writeReq.Plan.WriteKeys.Keys) != 1 {
		t.Fatalf("写工具的 ActionPlan.WriteKeys 应为 Complete 且含单键: %+v", writeReq.Plan.WriteKeys)
	}
	if got := writeReq.Plan.WriteKeys.Keys[0]; got.Kind != "path" || !strings.EqualFold(got.Resource, target) {
		t.Fatalf("写键应指向实际目标文件: %+v", got)
	}

	denials := h.GateDenials()
	if len(denials) != 2 {
		t.Fatalf("宿主应记录 2 次准入门拒绝，实际 %d", len(denials))
	}
	if denials[0].Method != "fs/write_text_file" || denials[0].Decision.Allowed {
		t.Fatalf("拒绝记录错误: %+v", denials[0])
	}
}

// 准入门放行时工具正常执行，且调用参数携带与实际执行一致的 ActionPlan。
func TestHostGateAllowsAdmittedToolExecution(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "hello.txt")
	gate := &fakeGate{}
	h := NewHost(HostConfig{
		Policy:   agent.HostPolicy{ReadFiles: true, WriteFiles: true, WritableRoots: []string{root}},
		Cwd:      root,
		Gate:     gate,
		IntentID: "scope-step-1",
		Frozen:   agent.GatePermission{Sandbox: "workspace-write"},
	})
	defer h.Close()

	if _, herr := h.Handle(context.Background(), "fs/write_text_file",
		mustJSONRaw(t, map[string]any{"path": target, "content": "from-agent"})); herr != nil {
		t.Fatalf("放行的写工具必须执行成功: %+v", herr)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "from-agent" {
		t.Fatalf("放行后文件内容错误: err=%v data=%q", err, data)
	}
	if _, herr := h.Handle(context.Background(), "fs/read_text_file",
		mustJSONRaw(t, map[string]any{"path": target})); herr != nil {
		t.Fatalf("放行的读工具必须执行成功: %+v", herr)
	}

	calls := gate.snapshotCalls()
	if len(calls) != 2 {
		t.Fatalf("准入门应被调用 2 次，实际 %d", len(calls))
	}
	writePlan := calls[0].Plan
	if writePlan.Tool != "fs/write_text_file" || writePlan.EntryProfile != "acp-host" {
		t.Fatalf("放行调用参数必须携带 DescribeHostAction 输出的 ActionPlan: %+v", writePlan)
	}
	if len(writePlan.WriteKeys.Keys) != 1 || !strings.EqualFold(writePlan.WriteKeys.Keys[0].Resource, target) {
		t.Fatalf("放行写键应与实际写入路径一致: %+v", writePlan.WriteKeys.Keys)
	}
	readPlan := calls[1].Plan
	if len(readPlan.ReadKeys.Keys) != 1 || !strings.EqualFold(readPlan.ReadKeys.Keys[0].Resource, target) {
		t.Fatalf("放行读键应与实际读取路径一致: %+v", readPlan.ReadKeys.Keys)
	}
}

// terminal/create 在准入门拒绝时绝不启动进程；放行时命令真实执行。
func TestHostGateDeniesTerminalCreateBeforeProcessStart(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "terminal-ran.txt")

	newTerminalParams := func() json.RawMessage {
		return mustJSONRaw(t, map[string]any{
			"command": os.Args[0],
			"args":    []string{"-test.run=^$"},
			"cwd":     root,
			"env": []map[string]string{
				{"name": "GO_ACP_GATE_MARKER", "value": marker},
			},
		})
	}

	gate := &fakeGate{denied: map[string]agent.GateDecision{
		"terminal/create": gateDeny("blocked", "terminal 进程域 Unknown 且存在 Cancelling 屏障"),
	}}
	h := NewHost(HostConfig{
		Policy: agent.HostPolicy{Terminal: true, WritableRoots: []string{root}},
		Cwd:    root,
		Gate:   gate,
		Frozen: agent.GatePermission{Sandbox: "workspace-write"},
	})
	defer h.Close()

	if _, herr := h.Handle(context.Background(), "terminal/create", newTerminalParams()); herr == nil {
		t.Fatal("被拒绝的 terminal/create 必须返回 HostError")
	} else if !strings.Contains(herr.Message, "scope-blocked") {
		t.Fatalf("拒绝错误必须携带 scope-blocked: %q", herr.Message)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("拒绝后命令不得被执行（标记文件不应存在）: %v", err)
	}
	calls := gate.snapshotCalls()
	if len(calls) != 1 || calls[0].Tool != "terminal/create" {
		t.Fatalf("terminal/create 必须先过准入门: %+v", calls)
	}
	if calls[0].Plan.WriteKeys.Complete {
		t.Fatal("terminal/create 的声明写域必须是 Unknown（Complete=false）")
	}

	// 放行对照组：同一命令真实执行并写出标记文件。
	allowHost := NewHost(HostConfig{
		Policy: agent.HostPolicy{Terminal: true, WritableRoots: []string{root}},
		Cwd:    root,
		Gate:   &fakeGate{},
		Frozen: agent.GatePermission{Sandbox: "workspace-write"},
	})
	defer allowHost.Close()
	res, herr := allowHost.Handle(context.Background(), "terminal/create", newTerminalParams())
	if herr != nil {
		t.Fatalf("放行的 terminal/create 必须执行: %+v", herr)
	}
	tid := extractTerminalID(t, res)
	if tid == "" {
		t.Fatalf("terminal/create 缺少 terminalId: %v", res)
	}
	if _, herr := allowHost.Handle(context.Background(), "terminal/wait_for_exit",
		mustJSONRaw(t, map[string]any{"terminalId": tid})); herr != nil {
		t.Fatalf("wait_for_exit 失败: %+v", herr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("放行后标记文件应存在: %v", err)
	}
}

// 驱动会话内发生准入门拒绝时：宿主对驱动返回结构化错误，整轮结果如实失败（ErrKind=scope-blocked），
// 不伪造成功，且文件未被写入。
func TestDriverRunReportsScopeBlockedOnHostDenial(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "work")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(tmp, "wire.jsonl")

	gate := &fakeGate{denied: map[string]agent.GateDecision{
		"fs/write_text_file": gateDeny("blocked", "存在 Cancelling 墓碑，禁止共享写入"),
	}}
	d := newHelperDriver(t, "host-gate-write", logPath, func(c *Config) {
		c.HostPolicy = agent.HostPolicy{ReadFiles: true, WriteFiles: true, WritableRoots: []string{root}}
		c.Env = append(c.Env, "GO_ACP_TEST_ROOT="+root)
	})

	evCh := make(chan agent.Event, 16)
	// 不设 Sandbox：入口未协商 Caps.Sandbox 时沙箱请求会在启动前被 §7.2 拒绝，
	// 这里要验证的是「宿主动作被准入门拒绝」的驱动级上报路径。
	req := agent.Request{
		Cwd: root, Prompt: "try blocked write", MemberID: "coder.c1",
		Approval: agent.ApprovalPolicy("never"),
		Gate:     gate, RunID: "run-1", IntentID: "scope-step-1",
	}
	res, err := d.Run(context.Background(), req, evCh)
	close(evCh)
	var sawDenialEvent bool
	for ev := range evCh {
		if ev.Kind == agent.EventError && strings.Contains(ev.Text, "scope-blocked") {
			sawDenialEvent = true
		}
	}
	if err == nil || res.Err == nil {
		t.Fatalf("准入门拒绝必须使整轮结果失败: err=%v res.Err=%v", err, res.Err)
	}
	if res.ErrKind != agent.ErrScopeBlocked {
		t.Fatalf("ErrKind 应为 scope-blocked，实际 %q（err=%v）", res.ErrKind, res.Err)
	}
	if res.KnownNoWrites {
		t.Fatalf("启动后宿主工具级拒绝不得声称零写入（执行已开始，写入状态必须保守 Unknown）: %+v", res)
	}
	if !strings.Contains(res.Err.Error(), "scope-blocked") {
		t.Fatalf("整轮错误必须携带 scope-blocked 原因: %v", res.Err)
	}
	if _, serr := os.Stat(filepath.Join(root, "gate-blocked.txt")); !os.IsNotExist(serr) {
		t.Fatalf("被拒绝的写不得落盘: %v", serr)
	}
	if !sawDenialEvent {
		t.Fatal("事件流必须包含携带 scope-blocked 的错误观察")
	}
	denied := false
	for _, r := range readLogRecords(t, logPath) {
		if r.Tag == "GATE-WRITE-RESULT" && strings.Contains(string(r.Raw), "scope-blocked") {
			denied = true
		}
	}
	if !denied {
		t.Fatal("驱动会话（fake agent）必须收到结构化 scope-blocked 错误而不是成功结果")
	}
}

// 模型回合在启动子进程/发送 wire 请求之前被写域准入门拒绝：结果必须明确证明零写入（KnownNoWrites），
// 且不得启动 helper 进程。Engine 据此把步骤归约为 WriteNone 并释放未使用的写域预留（O-1）。
func TestDriverPrestartGateDenialReportsKnownNoWrites(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "wire.jsonl")
	gate := &fakeGate{denied: map[string]agent.GateDecision{
		"model-turn": gateDeny("blocked", "存在 Cancelling 墓碑，禁止模型回合"),
	}}
	d := newHelperDriver(t, "host-gate-write", logPath, nil)
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: tmp, Prompt: "should never start", MemberID: "coder.c1",
		Approval: agent.ApprovalPolicy("never"), Gate: gate,
		RunID: "run-1", IntentID: "scope-step-1",
		Plan: agent.ActionPlan{ID: "ap-model", MemberID: "coder.c1", Tool: "model-turn"},
	}, nil)
	if err == nil || res.Err == nil {
		t.Fatalf("启动前准入门拒绝必须返回错误: err=%v res=%+v", err, res)
	}
	if res.ErrKind != agent.ErrScopeBlocked {
		t.Fatalf("ErrKind 应为 scope-blocked，实际 %q（err=%v）", res.ErrKind, res.Err)
	}
	if !res.KnownNoWrites {
		t.Fatalf("启动前准入门拒绝必须证明零写入: %+v", res)
	}
	if !strings.Contains(res.Err.Error(), "before session start") {
		t.Fatalf("拒绝必须发生在启动会话/进程之前: %v", res.Err)
	}
	if _, serr := os.Stat(logPath); !os.IsNotExist(serr) {
		t.Fatalf("启动前被拒时不得启动 helper 进程（日志应不存在）: %v", serr)
	}
	calls := gate.snapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("准入门应被恰好调用 1 次，实际 %d", len(calls))
	}
	if calls[0].Kind != "model" || calls[0].IntentID != "scope-step-1" || calls[0].Member != "coder.c1" {
		t.Fatalf("启动前准入门请求上下文不正确: %+v", calls[0])
	}
}

// 驱动级全链路装配锁定：Request.RepoIdentity/IntentID 必须经 gateContext→HostConfig 传到
// 宿主逐工具门请求（Kind=tool）。该装配点曾断链导致真实写路径恒拒，此测试防止复发。
func TestDriverRunCarriesRepoIdentityIntoHostToolGateRequests(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "work")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(tmp, "wire.jsonl")
	const wantRepo = "repo-identity-e2e"
	const wantIntent = "scope-identity-e2e"
	gate := &recordingGate{}
	d := newHelperDriver(t, "host-gate-identity", logPath, func(c *Config) {
		c.HostPolicy = agent.HostPolicy{ReadFiles: true, WriteFiles: true, WritableRoots: []string{root}}
		c.Env = append(c.Env, "GO_ACP_TEST_ROOT="+root)
	})
	evCh := make(chan agent.Event, 8)
	req := agent.Request{
		Cwd: root, Prompt: "identity probe", MemberID: "coder.c1",
		Approval: agent.ApprovalPolicy("never"),
		Gate:     gate, RunID: "run-1", IntentID: wantIntent, RepoIdentity: wantRepo,
	}
	res, err := d.Run(context.Background(), req, evCh)
	close(evCh)
	if err != nil || res.Err != nil {
		t.Fatalf("放行门下驱动轮必须成功: err=%v res.Err=%v", err, res.Err)
	}
	if _, serr := os.Stat(filepath.Join(root, "identity-probe.txt")); serr != nil {
		t.Fatalf("放行门下探测写应落盘: %v", serr)
	}
	found := false
	for _, r := range gate.snapshotCalls() {
		if r.Kind == "tool" && r.Tool == "fs/write_text_file" &&
			r.RepoIdentity == wantRepo && r.IntentID == wantIntent && r.Member == "coder.c1" {
			found = true
		}
	}
	if !found {
		t.Fatal("宿主逐工具门请求未携带 Request.RepoIdentity/IntentID（gateContext→HostConfig 装配断链）")
	}
}
