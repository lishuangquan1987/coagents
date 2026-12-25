package driverboot

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/acp"
	"coagents/internal/agent/discovery"
	"coagents/internal/agent/dsh"
)

// closeAgentsTestAgent 是不持有 ACP 驱动的未知 Agent：验证 CloseAgents 不臆造关闭语义。
type closeAgentsTestAgent struct {
	closes atomic.Int64
}

func (a *closeAgentsTestAgent) Name() string { return "close-agents-test-agent" }

func (a *closeAgentsTestAgent) Run(_ context.Context, _ agent.Request, _ chan<- agent.Event) (agent.Result, error) {
	return agent.Result{}, nil
}

func (a *closeAgentsTestAgent) Close() error {
	a.closes.Add(1)
	return nil
}

// TestCloseAgentsClosesEveryACPMemberDriver 验证 CloseAgents 会逐个关闭 ACP wrapper 按成员创建的
// *acp.Driver（每个恰好一次）、用 errors.Join 汇总所有 driver 的关闭错误，并对 nil/非关闭 Agent 安全。
func TestCloseAgentsClosesEveryACPMemberDriver(t *testing.T) {
	inst := discovery.Instance{ID: "inst-acp-close", Vendor: "claude", DriverID: "acp-claude"}
	acpAgent := newACPInstanceAgent(inst, []string{"acp-bridge"})
	dCoder, err := acpAgent.driverFor("coder.c1")
	if err != nil {
		t.Fatalf("driverFor(coder.c1): %v", err)
	}
	dReviewer, err := acpAgent.driverFor("reviewer.r1")
	if err != nil {
		t.Fatalf("driverFor(reviewer.r1): %v", err)
	}

	var mu sync.Mutex
	closed := map[*acp.Driver]int{}
	acpAgent.closeOne = func(d *acp.Driver) error {
		mu.Lock()
		closed[d]++
		mu.Unlock()
		// 两个 driver 都返回错误，验证 errors.Join 不会只保留第一个。
		return fmt.Errorf("driver close boom %p", d)
	}

	var typedNil *acpInstanceAgent
	agents := map[string]agent.Agent{
		"inst-acp":       acpAgent,
		"inst-dsh":       dsh.NewDriver(dsh.Config{EntryPath: "fake-dsh"}),
		"inst-nil":       nil,
		"inst-typed-nil": typedNil,
	}
	err = CloseAgents(agents)
	if err == nil {
		t.Fatalf("CloseAgents 应汇总 ACP driver 关闭错误")
	}
	for _, want := range []string{"inst-acp", "coder.c1", "reviewer.r1", "driver close boom"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("CloseAgents 错误应含 %q，实际 %v", want, err)
		}
	}
	mu.Lock()
	gotCoder, gotReviewer := closed[dCoder], closed[dReviewer]
	mu.Unlock()
	if gotCoder != 1 || gotReviewer != 1 {
		t.Fatalf("每个按成员创建的 ACP driver 应恰好关闭一次：coder=%d reviewer=%d", gotCoder, gotReviewer)
	}

	// 重复调用安全：不会再次关闭，也不会 panic；首次关闭错误仍被返回。
	if err2 := CloseAgents(agents); err2 == nil {
		t.Fatalf("重复 CloseAgents 应保持返回首次汇总错误")
	}
	mu.Lock()
	againCoder, againReviewer := closed[dCoder], closed[dReviewer]
	mu.Unlock()
	if againCoder != 1 || againReviewer != 1 {
		t.Fatalf("重复 CloseAgents 不得再次关闭 driver：coder=%d reviewer=%d", againCoder, againReviewer)
	}
	if err := CloseAgents(nil); err != nil {
		t.Fatalf("CloseAgents(nil) 应返回 nil，实际 %v", err)
	}
}

// TestCloseAgentsConcurrentCallsCloseEachACPOnlyOnce 验证多个 goroutine 并发调用同一 ACP wrapper
// 的关闭时每个成员 driver 只执行一次，不 panic；dsh 无 Close 被跳过。
func TestCloseAgentsConcurrentCallsCloseEachACPOnlyOnce(t *testing.T) {
	inst := discovery.Instance{ID: "inst-acp-close", Vendor: "claude", DriverID: "acp-claude"}
	acpAgent := newACPInstanceAgent(inst, []string{"acp-bridge"})
	drivers := make([]*acp.Driver, 4)
	for i := range drivers {
		d, err := acpAgent.driverFor(agent.MemberID(fmt.Sprintf("member-%d", i)))
		if err != nil {
			t.Fatalf("driverFor(member-%d): %v", i, err)
		}
		drivers[i] = d
	}
	var closes atomic.Int64
	acpAgent.closeOne = func(*acp.Driver) error {
		closes.Add(1)
		return nil
	}

	agents := map[string]agent.Agent{
		"inst-acp": acpAgent,
		"inst-dsh": dsh.NewDriver(dsh.Config{EntryPath: "fake-dsh"}),
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errCh <- CloseAgents(agents)
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("并发 CloseAgents 不应返回错误: %v", err)
		}
	}
	if got := closes.Load(); got != int64(len(drivers)) {
		t.Fatalf("并发 CloseAgents 后每个 ACP 成员 driver 应只关闭一次：closes=%d want=%d", got, len(drivers))
	}
	if err := acpAgent.Close(); err != nil {
		t.Fatalf("重复 acpInstanceAgent.Close 应返回 nil: %v", err)
	}
}

// TestCloseAgentsHonorsCloserInterface 验证其它实现 Close() error 的 Agent 按接口回收；dsh 无 Close
// 被跳过，nil 值安全。
func TestCloseAgentsHonorsCloserInterface(t *testing.T) {
	extra := &closeAgentsTestAgent{}
	err := CloseAgents(map[string]agent.Agent{
		"unknown":  extra,
		"inst-dsh": dsh.NewDriver(dsh.Config{EntryPath: "fake-dsh"}),
		"inst-nil": nil,
	})
	if err != nil {
		t.Fatalf("CloseAgents 不应返回错误: %v", err)
	}
	if got := extra.closes.Load(); got != 1 {
		t.Fatalf("实现 Close() error 的 Agent 应被按接口关闭一次，实际 %d", got)
	}
	if _, ok := any(dsh.NewDriver(dsh.Config{})).(closer); ok {
		t.Fatalf("dsh.Driver 不应实现 closer（测试前提变更，需显式决定关闭语义）")
	}
}

func TestCloseAgentsReturnsNilWhenOnlyNonCloseableAgents(t *testing.T) {
	agents := map[string]agent.Agent{
		"inst-dsh": dsh.NewDriver(dsh.Config{EntryPath: "fake-dsh"}),
		"inst-nil": nil,
	}
	if err := CloseAgents(agents); err != nil {
		t.Fatalf("仅含无 Close 的 Agent 时 CloseAgents 应返回 nil，实际 %v", err)
	}
}

// TestACPInstanceAgentCloseRejectsNewRunAndDriver 验证 I-1：Close 在锁内先置 closed=true 再关闭已有
// driver；之后 driverFor（同成员/新成员）、RunWithFacts、Run 都明确拒绝，不新建任何 *acp.Driver，
// 不调用旧 driver，重复 Close 仍幂等。测试不启动任何真实 ACP 进程。
func TestACPInstanceAgentCloseRejectsNewRunAndDriver(t *testing.T) {
	inst := discovery.Instance{ID: "inst-acp-closed", Vendor: "claude", DriverID: "acp-claude"}
	a := newACPInstanceAgent(inst, []string{"acp-bridge"})
	existing, err := a.driverFor("coder.c1")
	if err != nil {
		t.Fatalf("关闭前 driverFor(coder.c1): %v", err)
	}
	var closes atomic.Int64
	a.closeOne = func(d *acp.Driver) error {
		// closed 必须先于 driver.Close 生效：关闭回调内再请求新成员也不得新建 driver。
		if d2, derr := a.driverFor("member-created-during-close"); derr == nil || d2 != nil {
			t.Errorf("Close 应在关闭 driver 前置 closed=true；driverFor 仍成功：d=%v err=%v", d2, derr)
		}
		if d != existing {
			t.Errorf("closeOne 关闭了非预期 driver：%p want %p", d, existing)
		}
		closes.Add(1)
		return nil
	}
	if err := a.Close(); err != nil {
		t.Fatalf("首次 Close: %v", err)
	}
	if got := closes.Load(); got != 1 {
		t.Fatalf("已有成员 driver 应关闭一次，实际 %d", got)
	}
	// 再次 Close 幂等：不重新关闭、不新增。
	if err := a.Close(); err != nil {
		t.Fatalf("重复 Close: %v", err)
	}
	if got := closes.Load(); got != 1 {
		t.Fatalf("重复 Close 不应再次关闭 driver，实际 %d", got)
	}

	a.mu.Lock()
	before := len(a.drivers)
	closed := a.closed
	a.mu.Unlock()
	if !closed {
		t.Fatalf("Close 后 closed 状态应为 true")
	}
	for _, member := range []agent.MemberID{"coder.c1", "reviewer.r1", "member-created-during-close"} {
		d, derr := a.driverFor(member)
		if derr == nil || d != nil || !strings.Contains(derr.Error(), "已关闭") {
			t.Fatalf("关闭后 driverFor(%s) 应返回明确错误且不返回 driver：d=%v err=%v", member, d, derr)
		}
		res, facts, rerr := a.RunWithFacts(context.Background(), agent.Request{MemberID: string(member)}, nil)
		if rerr == nil || !strings.Contains(rerr.Error(), "已关闭") {
			t.Fatalf("关闭后 RunWithFacts(%s) 应明确拒绝：res=%+v facts=%+v err=%v", member, res, facts, rerr)
		}
		if res.Final != "" || res.SessionID != "" || !facts.ObservedAt.IsZero() {
			t.Fatalf("关闭后 RunWithFacts(%s) 不应产生结果/事实：res=%+v facts=%+v", member, res, facts)
		}
		if _, rerr := a.Run(context.Background(), agent.Request{MemberID: string(member)}, nil); rerr == nil || !strings.Contains(rerr.Error(), "已关闭") {
			t.Fatalf("关闭后 Run(%s) 应明确拒绝，实际 err=%v", member, rerr)
		}
	}
	a.mu.Lock()
	after := len(a.drivers)
	_, stillThere := a.drivers["coder.c1"]
	a.mu.Unlock()
	if after != before || !stillThere {
		t.Fatalf("关闭后不得新建/替换 driver：len before=%d after=%d existing=%v", before, after, stillThere)
	}
	if got := closes.Load(); got != 1 {
		t.Fatalf("关闭后拒绝的 Run 不应回调 driver.Close，实际 closes=%d", got)
	}
}
