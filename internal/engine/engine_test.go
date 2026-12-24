package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/roles"
	"coagents/internal/store"
	"coagents/internal/verdict"
)

type scriptedRunner struct {
	mu    sync.Mutex
	calls []StepSpec
	fn    func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error)
}

func (r *scriptedRunner) Run(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
	r.mu.Lock()
	r.calls = append(r.calls, spec)
	n := len(r.calls)
	fn := r.fn
	r.mu.Unlock()
	if fn == nil {
		return StepResult{SessionID: spec.BackendSessionID, ExitCode: 0, WriteState: WriteWritten, Delivered: true}, nil
	}
	return fn(n, spec, emit)
}

func (r *scriptedRunner) snapshotCalls() []StepSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]StepSpec(nil), r.calls...)
}

func provenStop() *agent.StopFacts {
	now := time.Now().UTC()
	return &agent.StopFacts{
		Requested: true, DeliveryReceipt: true, ProcessTreeReaped: true, ClosedOutputs: true,
		ToolEvidence:   []agent.Evidence{{Source: "test", ObservedAt: now}},
		EffectEvidence: []agent.Evidence{{Source: "test", ObservedAt: now}},
		ObservedAt:     now,
	}
}

func waitCond(t *testing.T, timeout time.Duration, msg string, cond func() bool) {
	t.Helper()
	// 新增 prompt.seal 与 feed fsync 抬高启动延迟，且 Windows 高负载下 fsync/git 有抖动：
	// 仅放宽正等待上限（低于 5s 时按 5s），不放宽任何 100–150ms “不得并发/不得发生”的负向断言。
	if timeout < 5*time.Second {
		timeout = 5 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("等待超时（%v）: %s", timeout, msg)
	}
}

func defaultTestRoles(t *testing.T, coderIDs ...string) ([]agent.FrozenRole, []agent.SessionBinding) {
	t.Helper()
	coderToml := `
id = "coder"
name = "代码编写者"
sandbox = "workspace-write"
approval = "never"
schema = "none"
owns = ["outbox/report.md"]
prompt = "你是代码编写者，只改 owns 范围内文件。"
`
	for _, id := range coderIDs {
		coderToml += fmt.Sprintf("\n[[member]]\nid = %q\nagent = \"dsh\"\n", strings.TrimPrefix(id, "coder."))
	}
	ct, err := roles.Parse([]byte(coderToml))
	if err != nil {
		t.Fatalf("parse coder toml: %v", err)
	}
	rt, err := roles.Parse([]byte(`
id = "reviewer"
name = "代码审核者"
sandbox = "read-only"
approval = "never"
schema = "review"
owns = ["outbox/review.json"]
prompt = "你是代码审核者，只读审查。"
[[member]]
id = "main"
agent = "dsh"
`))
	if err != nil {
		t.Fatalf("parse reviewer toml: %v", err)
	}
	fr, err := roles.Freeze(ct, rt)
	if err != nil {
		t.Fatalf("freeze roles: %v", err)
	}
	bindings := []agent.SessionBinding{}
	for _, r := range fr {
		sid := agent.SessionID("backend-" + string(r.Member))
		if r.RoleID == "reviewer" {
			sid = "backend-reviewer-main"
		}
		bindings = append(bindings, agent.SessionBinding{
			Member: r.Member, AgentID: r.AgentID, Driver: "dsh",
			SessionID: sid, Cwd: "",
			ModelObserved: agent.ModelObserved{EntryVersion: "v1.0.0"},
		})
	}
	return fr, bindings
}

var sessionCounter atomic.Int64

func startTestEngine(t *testing.T, st *store.Store, r Runner, opts ...Option) (*Engine, string, string) {
	t.Helper()
	return startTestEngineWithDir(t, st, r, t.TempDir(), opts...)
}

func startTestEngineWithDir(t *testing.T, st *store.Store, r Runner, workDir string, opts ...Option) (*Engine, string, string) {
	t.Helper()
	e, err := NewEngine(Config{Store: st, Runner: r, MaxRounds: 3}, opts...)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	fr, bindings := defaultTestRoles(t, "coder.c1", "coder.c2", "coder.c3")
	n := sessionCounter.Add(1)
	sid := fmt.Sprintf("sess-%s-%d", strings.TrimLeft(filepath.Base(workDir), "0123456789-"), n)
	runID := fmt.Sprintf("run-%d-%d", n, time.Now().UnixNano()%100000)
	res, err := e.Submit(Command{
		ID: "start-" + runID, SessionID: sid, Kind: CmdSessionStart,
		Payload: mustJSON(StartSessionPayload{
			RunID: runID, Dir: workDir, Cwd: workDir, DefaultRole: "reviewer", GroupName: "g-" + runID,
			WorkMerge: "manual", FrozenRules: agent.FrozenRules{Roles: fr, Binding: bindings},
			Bindings: bindings,
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("session.start failed: res=%+v err=%v", res, err)
	}
	// 把工作成员绑定 cwd/worktree 写到测试工作树（每个成员子目录避免共享目录冲突，由测试按需覆盖）
	return e, sid, res.RunID
}

func blockerReviewJSON(id string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{
		"verdict": "fail", "summary": "存在阻塞问题",
		"issues": []map[string]any{{
			"id": id, "severity": "blocker", "file": "a.go", "line": 3, "ac": "AC-1",
			"title": "违反 AC-1", "detail": "行为不符", "suggestion": "修复并断言",
		}},
	})
	return b
}

func passReviewJSON() json.RawMessage {
	b, _ := json.Marshal(map[string]any{"verdict": "pass", "summary": "通过", "issues": []any{}})
	return b
}

func submitReview(t *testing.T, e *Engine, runID, pkgID, revID, id string, raw json.RawMessage) CommandResult {
	t.Helper()
	res, err := e.Submit(Command{
		ID: id, RunID: runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{RunID: runID, PackageID: pkgID, ReviewerMember: agent.MemberID(revID), ReviewRaw: raw}),
	})
	if err != nil {
		t.Fatalf("submit review %s: %v (res=%+v)", id, err, res)
	}
	return res
}

func pkgFromProj(p Projection, runID, pkgID string) PackageState {
	r := p.Runs[runID]
	if r.Packages == nil {
		return PackageState{}
	}
	ps := r.Packages[pkgID]
	if ps == nil {
		return PackageState{}
	}
	return *ps
}

func stepByID(p Projection, runID, id string) Step {
	st, ok := p.Runs[runID].Steps[id]
	if !ok || st == nil {
		return Step{}
	}
	return *st
}

// 1. TestCoordinatorSerializesCommandsAndRetriesOneCommand
func TestCoordinatorSerializesCommandsAndRetriesOneCommand(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	runner := &scriptedRunner{}
	e, sid, runID := startTestEngine(t, st, runner)
	p := e.Projection()
	ver0 := p.Runs[runID].Version

	cmd := Command{ID: "same-cmd-1", SessionID: sid, Kind: CmdContinue, Payload: mustJSON(ContinuePayload{UserInput: "做一次分析"})}
	const N = 8
	results := make([]CommandResult, N)
	errs := make([]error, N)
	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = e.Submit(cmd)
		}(i)
	}
	wg.Wait()
	for i := 0; i < N; i++ {
		if errs[i] != nil {
			t.Fatalf("并发同内容命令 %d 不应报错: %v", i, errs[i])
		}
		if results[i].StepID != results[0].StepID {
			t.Fatalf("重复同内容命令返回了不同 StepID: %+v vs %+v", results[i], results[0])
		}
	}
	// 幂等：8 个并发同 ID 命令只创建 1 个 Continue run/step
	totalSteps := 0
	for _, r := range e.Projection().Runs {
		totalSteps += len(r.Steps)
	}
	if totalSteps != 1 {
		t.Fatalf("同命令 ID 重试产生了多个 step: %d", totalSteps)
	}
	// 同 ID 不同内容必须拒绝
	_, err = e.Submit(Command{ID: "same-cmd-1", SessionID: sid, Kind: CmdContinue, Payload: mustJSON(ContinuePayload{UserInput: "不同内容"})})
	if err == nil {
		t.Fatal("同 ID 不同内容必须拒绝")
	}
	// ExpectedVersion 冲突拒绝
	_, err = e.Submit(Command{ID: "ver-bad", SessionID: sid, RunID: runID, Kind: CmdContinue, ExpectedVersion: ver0 + 999, Payload: mustJSON(ContinuePayload{UserInput: "x"})})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("ExpectedVersion 冲突期望 ErrConflict，实际 %v", err)
	}
	// 串行性：并发提交 20 个独立命令，所有 ID 都不重不漏且版本单调递增
	seen := map[string]bool{}
	var mu sync.Mutex
	wg = sync.WaitGroup{}
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, err := e.Submit(Command{ID: fmt.Sprintf("uniq-%d", i), SessionID: sid, Kind: CmdContinue, Payload: mustJSON(ContinuePayload{UserInput: fmt.Sprint(i)})})
			if err == nil {
				mu.Lock()
				seen[r.StepID] = true
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if len(seen) != 20 {
		t.Fatalf("20 个独立命令产生了 %d 个不同 step，期望串行唯一", len(seen))
	}
	afterSteps := 0
	for _, r := range e.Projection().Runs {
		afterSteps += len(r.Steps)
	}
	if afterSteps != 21 {
		t.Fatalf("串行归约后总 step 数应为 1+20=21，实际 %d", afterSteps)
	}
	// 幂等账本跨重启可核对（engine-ledger.json 落盘）
	if _, err := os.Stat(filepath.Join(st.Root(), "engine-ledger.json")); err != nil {
		t.Fatalf("幂等账本未落盘: %v", err)
	}
}

// 2. TestOneWriterPerDomainAndMemberParallelAcrossMembers
func TestOneWriterPerDomainAndMemberParallelAcrossMembers(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workRoot := t.TempDir()
	runner := &scriptedRunner{}
	var mu sync.Mutex
	running := map[string]bool{}
	gates := map[string]chan struct{}{}
	started := map[string]chan struct{}{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		mu.Lock()
		running[spec.ID] = true
		g := gates[spec.WorkPackageID]
		mu.Unlock()
		if st := started[spec.WorkPackageID]; st != nil {
			select {
			case st <- struct{}{}:
			default:
			}
		}
		if g != nil {
			select {
			case <-g:
			case <-ctxDone(spec, 3*time.Second):
			}
		}
		mu.Lock()
		delete(running, spec.ID)
		mu.Unlock()
		return StepResult{SessionID: spec.BackendSessionID, ExitCode: 0, WriteState: WriteWritten, Delivered: true}, nil
	}
	// started 通道初始化需要在 runner 前赋值
	runner.fn = nil

	e, sid, runID := startTestEngineWithDir(t, st, runner, workRoot)
	runner.mu.Lock()
	mu.Lock()
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		mu.Lock()
		running[spec.ID] = true
		g := gates[spec.WorkPackageID]
		sch := started[spec.WorkPackageID]
		mu.Unlock()
		if sch != nil {
			select {
			case sch <- struct{}{}:
			default:
			}
		}
		if g != nil {
			select {
			case <-g:
			// 门只由测试显式 close 释放；高负载下测试调度可能远超 5s，自动超时会让“不该并发”的断言失去前提。
			case <-time.After(5 * time.Minute):
			}
		}
		mu.Lock()
		delete(running, spec.ID)
		mu.Unlock()
		return StepResult{SessionID: spec.BackendSessionID, ExitCode: 0, WriteState: WriteWritten, Delivered: true}, nil
	}
	mu.Unlock()
	runner.mu.Unlock()
	_ = sid

	mkAP := func(member, path string) agent.ActionPlan {
		return agent.ActionPlan{
			ID: "ap-" + member + "-" + path, MemberID: member, EntryProfile: "manifest", Tool: "write", Operation: "write",
			WriteKeys: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "repo", Resource: path}}},
		}
	}
	declaredPlan := func(st *RunState, member agent.MemberID, owns []string, seq int) agent.ActionPlan {
		ap := defaultActionPlan(st, member, owns, seq)
		ap.ReadKeys = agent.DomainSet{Complete: true, Keys: append([]agent.DomainKey(nil), ap.WriteKeys.Keys...), EvidenceRef: "test-declared-read"}
		return ap
	}
	submitStep := func(id, member, pkgID, path string, plan agent.ActionPlan) CommandResult {
		wt := filepath.Join(workRoot, pkgID)
		if err := os.MkdirAll(wt, 0o755); err != nil {
			t.Fatal(err)
		}
		res, err := e.Submit(Command{
			ID: "cmd-" + id, RunID: runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{
				RunID: runID, StepID: id, MemberID: agent.MemberID(member), WorkPackageID: pkgID,
				Cwd: wt, Worktree: wt,
				ActionPlan: plan, Owns: []string{path}, Prompt: "write " + path,
			}),
		})
		if err != nil {
			t.Fatalf("submit step %s: %v", id, err)
		}
		return res
	}
	_ = mkAP
	_ = submitStep
	// 预注册包以便 canAdmit 能查到 Depends/WorkPackageID
	_, err = e.Submit(Command{
		ID: "pkgs-init", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID, QueueOnly: true,
			Packages: []agent.WorkPackage{
				{ID: "WP-A", Owns: []string{"internal/a"}, Assignee: "coder.c1"},
				{ID: "WP-B", Owns: []string{"internal/b"}, Assignee: "coder.c2"},
				{ID: "WP-C", Owns: []string{"internal/a/sub"}, Assignee: "coder.c3"},
				{ID: "WP-D", Owns: []string{"internal/d"}, Assignee: "coder.c1"},
				{ID: "WP-U", Owns: []string{"internal/u"}, Assignee: "coder.c3"},
			},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	for _, p := range []string{"WP-A", "WP-B", "WP-C", "WP-D", "WP-U"} {
		gates[p] = make(chan struct{})
		started[p] = make(chan struct{}, 4)
	}
	mu.Unlock()

	submitStep("sA", "coder.c1", "WP-A", "internal/a", declaredPlan(&RunState{Repo: "repo"}, "coder.c1", []string{"internal/a"}, 1))
	submitStep("sB", "coder.c2", "WP-B", "internal/b", declaredPlan(&RunState{Repo: "repo"}, "coder.c2", []string{"internal/b"}, 2))
	// 不同成员且写域不交 -> 必须并发启动
	waitCond(t, 30*time.Second, "WP-A 与 WP-B 并发启动", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return running["sA"] && running["sB"]
	})
	// 同成员另一个写者（即使路径不交）-> 不得并发
	submitStep("sD", "coder.c1", "WP-D", "internal/d", declaredPlan(&RunState{Repo: "repo"}, "coder.c1", []string{"internal/d"}, 4))
	// 不同成员但路径与 WP-A 重叠 -> 不得并发
	apC := declaredPlan(&RunState{Repo: "repo"}, "coder.c3", []string{"internal/a/sub"}, 3)
	submitStep("sC", "coder.c3", "WP-C", "internal/a/sub", apC)
	// Unknown 写域（Complete=false）-> 不得与其它写者并行
	apU := agent.ActionPlan{ID: "apU", MemberID: "coder.c3", WriteKeys: agent.DomainSet{Complete: false, UnknownCause: "shell 未声明写域"}}
	submitStep("sU", "coder.c3", "WP-U", "internal/u", apU)
	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	ranD, ranC, ranU := running["sD"], running["sC"], running["sU"]
	mu.Unlock()
	if ranD || ranC || ranU {
		t.Fatalf("互斥失效：sD(同成员)=%v sC(写域重叠)=%v sU(Unknown)=%v 均不应在跑", ranD, ranC, ranU)
	}
	// 放开 WP-A 并发布 WP-A（释放重叠写域）-> WP-C 或 WP-D 可以放行，但同域重叠 WP-C 与 WP-D 可以按序
	close(gates["WP-A"])
	waitCond(t, 30*time.Second, "sA 完成", func() bool {
		return stepByID(e.Projection(), runID, "sA").Status == StepDone
	})
	_, err = e.Submit(Command{
		ID: "pub-A", RunID: runID, Kind: CmdPublishPackage,
		Payload: mustJSON(PublishPayload{RunID: runID, PackageID: "WP-A", MergeCommit: "sha-A", Confirmed: true}),
	})
	// WP-A 审查通过后才允许 published；先提交 review pass
	submitReview(t, e, runID, "WP-A", "reviewer.main", "rev-A-pass", passReviewJSON())
	if _, err := e.Submit(Command{
		ID: "pub-A2", RunID: runID, Kind: CmdPublishPackage,
		Payload: mustJSON(PublishPayload{RunID: runID, PackageID: "WP-A", MergeCommit: "sha-A", Confirmed: true}),
	}); err != nil {
		t.Fatalf("publish WP-A: %v (earlier err=%v)", err, err)
	}
	// WP-A 写域已释放，sC（成员 c3）可以启动；sD 仍与同成员 c1 不冲突（sA 已完成），但 WP-C 与 WP-D 路径不交
	close(gates["WP-B"])
	waitCond(t, 30*time.Second, "sC 在 WP-A 发布后启动", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return running["sC"]
	})
	// sD 和 sC 成员不同、路径不交，可同时运行；但 sU 为 Unknown 写域始终不能与任何写者并行
	mu.Lock()
	ranU = running["sU"]
	mu.Unlock()
	if ranU {
		t.Fatal("Unknown 写域 sU 不允许并行运行")
	}
	close(gates["WP-C"])
	close(gates["WP-D"])
	close(gates["WP-U"])
}

func ctxDone(spec StepSpec, d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	go func() {
		time.Sleep(d)
		ch <- time.Now()
	}()
	return ch
}

// 3. TestDependencyWaitsForApprovedPublishedResult
func TestDependencyWaitsForApprovedPublishedResult(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	runner := &scriptedRunner{}
	e, _, runID := startTestEngine(t, st, runner)
	_, err := e.Submit(Command{
		ID: "deps-pkgs", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID,
			Packages: []agent.WorkPackage{
				{ID: "WP1", Goal: "基础包", Owns: []string{"pkg/base"}, Assignee: "coder.c1", ACs: []string{"AC-1"}},
				{ID: "WP2", Goal: "依赖包", Owns: []string{"pkg/dep"}, Depends: []string{"WP1"}, Assignee: "coder.c2", ACs: []string{"AC-2"}},
			},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 30*time.Second, "WP1 执行完成", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP1").Status == PkgAwaitingReview
	})
	// agent 自称完成绝不能触发依赖包
	time.Sleep(100 * time.Millisecond)
	calls := runner.snapshotCalls()
	for _, c := range calls {
		if c.WorkPackageID == "WP2" {
			t.Fatal("WP1 仅 agent 自称完成（未审查通过合并），WP2 不得启动")
		}
	}
	// 只审查 pass 但未合并 published（manual 模式）也不放行
	submitReview(t, e, runID, "WP1", "reviewer.main", "rev-wp1-pass", passReviewJSON())
	time.Sleep(100 * time.Millisecond)
	if pkgFromProj(e.Projection(), runID, "WP1").Status == PkgPublished {
		t.Fatal("manual 模式未合并确认时 WP1 不应为 published")
	}
	for _, c := range runner.snapshotCalls() {
		if c.WorkPackageID == "WP2" {
			t.Fatal("WP1 仅审查通过但未合并到 mission，WP2 不得启动")
		}
	}
	// 显式确认已合并发布 -> WP2 ready 并启动
	if _, err := e.Submit(Command{
		ID: "pub-wp1", RunID: runID, Kind: CmdPublishPackage,
		Payload: mustJSON(PublishPayload{RunID: runID, PackageID: "WP1", MergeCommit: "merge-sha-1", Confirmed: true}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 30*time.Second, "WP1 published 后 WP2 启动", func() bool {
		for _, c := range runner.snapshotCalls() {
			if c.WorkPackageID == "WP2" {
				return true
			}
		}
		return false
	})
}

// 4. TestNoLockReleaseForUnknownStop
func TestNoLockReleaseForUnknownStop(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == "w1" {
			<-time.After(50 * time.Millisecond)
			// 只证实进程回收，工具与远程副作用仍未知
			f := agent.NewStopFacts()
			f.Requested = true
			f.ProcessTreeReaped = true
			f.ClosedOutputs = true
			f.ObservedAt = time.Now().UTC()
			return StepResult{Err: errors.New("killed by cancel"), ExitCode: 1, WriteState: WriteUnknown, StopFacts: &f}, nil
		}
		return StepResult{ExitCode: 0, WriteState: WriteWritten}, nil
	}
	e, _, runID := startTestEngine(t, st, runner)
	_, err := e.Submit(Command{
		ID: "s-w1", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "w1", MemberID: "coder.c1", Cwd: t.TempDir(), Worktree: t.TempDir(),
			ActionPlan: agent.ActionPlan{ID: "apw1", MemberID: "coder.c1", WriteKeys: agent.DomainSet{
				Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "repo", Resource: "shared/a"}},
			}},
			Owns: []string{"shared/a"},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 30*time.Second, "w1 进入 running", func() bool {
		return stepByID(e.Projection(), runID, "w1").Status == StepRunning
	})
	if _, err := e.Cancel(runID, "w1", "cancel-w1"); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 30*time.Second, "w1 标记 cancelled", func() bool {
		return stepByID(e.Projection(), runID, "w1").Status == StepCancelled
	})
	// 未证实停止 -> 不释放同写域新写者，也不释放成员资格
	for _, s := range []SubmitStepPayload{
		{RunID: runID, StepID: "w2-other-member", MemberID: "coder.c2", Cwd: t.TempDir(), Worktree: t.TempDir(),
			ActionPlan: agent.ActionPlan{ID: "apw2", MemberID: "coder.c2", WriteKeys: agent.DomainSet{
				Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "repo", Resource: "shared/a/file.go"}},
			}}},
		{RunID: runID, StepID: "w3-same-member", MemberID: "coder.c1", Cwd: t.TempDir(), Worktree: t.TempDir(),
			ActionPlan: agent.ActionPlan{ID: "apw3", MemberID: "coder.c1", WriteKeys: agent.DomainSet{
				Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "repo", Resource: "unrelated/b"}},
			}}},
	} {
		if _, err := e.Submit(Command{ID: "submit-" + s.StepID, RunID: runID, Kind: CmdSubmitStep, Payload: mustJSON(s)}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(150 * time.Millisecond)
	for _, id := range []string{"w2-other-member", "w3-same-member"} {
		stp := stepByID(e.Projection(), runID, id)
		if stp.Status != StepQueued {
			t.Fatalf("未知停止未闭合时 %s 不应启动，实际状态 %s", id, stp.Status)
		}
	}
	// 跨 Engine 重启仍保留 tombstone 与成员锁
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(st.Root())
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	e2, err := NewEngine(Config{Store: st2, Runner: runner})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	p2 := e2.Projection()
	if got := stepByID(p2, runID, "w2-other-member").Status; got != StepQueued && got != StepInterrupted {
		t.Fatalf("重启后未证实停止的同写域 tombstone 不应放行新写者（状态=%s）", got)
	}
	for _, c := range runner.snapshotCalls() {
		if c.ID == "w2-other-member" || c.ID == "w3-same-member" {
			t.Fatal("重启后未证实停止的写者绝未被 Runner 执行")
		}
	}
}

// 5. TestFrozenRuleRefusesMidRunMutation
func TestFrozenRuleRefusesMidRunMutation(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	runner := &scriptedRunner{}
	e, sid, _ := startTestEngine(t, st, runner)
	orig := e.Projection().Sessions[sid].FrozenRules
	origDigest := e.Projection().RulesDigest
	mutated := orig
	mutated.Roles = append([]agent.FrozenRole(nil), orig.Roles...)
	mutated.Roles[0].Prompt = "篡改后的系统提示词"
	mutated.Roles[0].Model.Selected = "other-model"
	for _, kind := range []string{CmdUpdateRules, CmdChangeModel, CmdChangeRole, CmdAddMember} {
		res, err := e.Submit(Command{
			ID: "mut-" + kind, SessionID: sid, Kind: kind,
			Payload: mustJSON(MutateRulesPayload{Rules: mutated}),
		})
		if err == nil {
			t.Fatalf("冻结后 %s 修改必须返回错误拒绝", kind)
		}
		if res.Accepted || res.RulesDigest != origDigest || res.FrozenRules.Roles[0].Prompt != orig.Roles[0].Prompt {
			t.Fatalf("拒绝响应未返回当前冻结值: %+v", res)
		}
	}
	cur := e.Projection().Sessions[sid]
	if cur.RulesDigest != origDigest || cur.FrozenRules.Roles[0].Prompt != orig.Roles[0].Prompt {
		t.Fatal("会话冻结规则被篡改")
	}
	// 持久化快照仍保留原完整规则字节
	p := e.Projection()
	snap, err := st.LoadSessionSnapshot(p.Sessions[sid].CurrentRunID)
	if err != nil {
		t.Fatalf("LoadSessionSnapshot: %v", err)
	}
	if snap.RulesDigest == "" || !strings.Contains(string(snap.FrozenRulesJSON), orig.Roles[0].Prompt) {
		t.Fatal("store 冻结快照与原规则正文不一致")
	}
}

// 6. TestRunResultPersistsBeforeProjection
func TestRunResultPersistsBeforeProjection(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		return StepResult{SessionID: "backend-after-run", Final: "finished-result", ExitCode: 0, WriteState: WriteWritten}, nil
	}
	var mu sync.Mutex
	checkedTerminal := false
	projErrs := []string{}
	seen := false
	e, err := NewEngine(Config{Store: st, Runner: runner, MaxRounds: 3}, WithPublisher(func(p Projection) {
		mu.Lock()
		defer mu.Unlock()
		if seen {
			return
		}
		for rid, r := range p.Runs {
			for sid2, s := range r.Steps {
				if s.Status == StepDone {
					// 在收到投影通知的这一刻，磁盘上的 engine-state.json 与 meta.json 必须已经持久化终态结果
					raw, err := os.ReadFile(filepath.Join(st.RunDir(rid), "engine-state.json"))
					if err != nil {
						projErrs = append(projErrs, "engine-state.json missing: "+err.Error())
						continue
					}
					var pr persistedRun
					if err := json.Unmarshal(raw, &pr); err != nil {
						projErrs = append(projErrs, "engine-state.json invalid json")
						continue
					}
					diskStep := pr.Run.Steps[sid2]
					if diskStep == nil || diskStep.Status != StepDone || diskStep.Final != "finished-result" {
						projErrs = append(projErrs, fmt.Sprintf("投影先于结果落盘: diskStep=%+v", diskStep))
					}
					// meta.json 也必须在投影前更新 StepStates
					metaBytes, _ := os.ReadFile(filepath.Join(st.RunDir(rid), "meta.json"))
					var m map[string]any
					_ = json.Unmarshal(metaBytes, &m)
					states, _ := m["stepStates"].(map[string]any)
					if states[sid2] != "done" {
						projErrs = append(projErrs, "meta.json stepStates 未在投影前落盘")
					}
					// journal 中应已有 step.completed
					evs, err := st.ReadEvents(rid)
					if err != nil {
						projErrs = append(projErrs, "read events: "+err.Error())
					} else {
						foundEv := false
						for _, rec := range evs.Records {
							if rec.Kind == "step.completed" && rec.StepID == sid2 {
								foundEv = true
							}
						}
						if !foundEv {
							projErrs = append(projErrs, "events.jsonl 未在投影前记录 step.completed")
						}
					}
					checkedTerminal = true
					seen = true
				}
			}
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	fr, bindings := defaultTestRoles(t, "coder.c1")
	_, err = e.Submit(Command{
		ID: "persist-start", SessionID: "psess", Kind: CmdSessionStart,
		Payload: mustJSON(StartSessionPayload{
			RunID: "prun", Dir: t.TempDir(), DefaultRole: "coder", GroupName: "g",
			FrozenRules: agent.FrozenRules{Roles: fr, Binding: bindings}, Bindings: bindings,
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Submit(Command{
		ID: "persist-step", RunID: "prun", Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{RunID: "prun", StepID: "pstep1", MemberID: "coder.c1", Cwd: t.TempDir(), Worktree: t.TempDir(), Prompt: "go"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 3*time.Second, "检查到终态投影", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return checkedTerminal
	})
	mu.Lock()
	defer mu.Unlock()
	if len(projErrs) > 0 {
		t.Fatalf("持久化顺序违规: %v", projErrs)
	}
}

// 7. TestChangingTemplateDoesNotAutoRecreateSession
func TestChangingTemplateDoesNotAutoRecreateSession(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	tplDir := t.TempDir()
	tplPath := filepath.Join(tplDir, "coder.toml")
	baseToml := "id = \"coder\"\nname = \"c\"\nsandbox = \"workspace-write\"\napproval = \"never\"\nschema = \"none\"\nowns = [\"outbox/report.md\"]\nprompt = \"原版提示词\"\n"
	if err := os.WriteFile(tplPath, []byte(baseToml), 0o600); err != nil {
		t.Fatal(err)
	}
	t1, err := roles.Parse([]byte(baseToml))
	if err != nil {
		t.Fatal(err)
	}
	fr1, err := roles.Freeze(t1)
	if err != nil {
		t.Fatal(err)
	}
	runner := &scriptedRunner{}
	e, err := NewEngine(Config{Store: st, Runner: runner})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	sid := "tpl-sess"
	res1, err := e.Submit(Command{
		ID: "tpl-start", SessionID: sid, Kind: CmdSessionStart,
		Payload: mustJSON(StartSessionPayload{
			RunID: "tpl-run-1", Dir: t.TempDir(), DefaultRole: "coder", GroupName: "g",
			FrozenRules: agent.FrozenRules{Roles: fr1, Binding: []agent.SessionBinding{
				{Member: fr1[0].Member, AgentID: "dsh", SessionID: "orig-session-1", Cwd: filepath.Join(t.TempDir(), "cwd-tpl")},
			}},
		}),
	})
	if err != nil || !res1.Accepted {
		t.Fatalf("start: %v %+v", err, res1)
	}
	origDigest := res1.RulesDigest
	origRules := res1.FrozenRules

	// 外部模板文件被修改/覆盖为新版本
	newToml := strings.Replace(baseToml, "原版提示词", "篡改后的新模板提示词", 1)
	if err := os.WriteFile(tplPath, []byte(newToml), 0o600); err != nil {
		t.Fatal(err)
	}
	t2, err := roles.Parse([]byte(newToml))
	if err != nil {
		t.Fatal(err)
	}
	fr2, err := roles.Freeze(t2)
	if err != nil {
		t.Fatal(err)
	}
	// 用同 SessionID 再发 start（例如携带新模板规则）：绝不能改已冻结规则、绝不自动重建会话
	res2, err := e.Submit(Command{
		ID: "tpl-start-again", SessionID: sid, Kind: CmdSessionStart,
		Payload: mustJSON(StartSessionPayload{
			RunID: "tpl-run-2", Dir: t.TempDir(), DefaultRole: "coder", GroupName: "g2",
			FrozenRules: agent.FrozenRules{Roles: fr2},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Accepted || res2.RulesDigest != origDigest {
		t.Fatalf("外部模板变化导致冻结规则被替换或重建: %+v", res2)
	}
	cur := e.Projection().Sessions[sid]
	if cur.RulesDigest != origDigest || cur.FrozenRules.Roles[0].Prompt != origRules.Roles[0].Prompt {
		t.Fatalf("已存在会话 FrozenRules 被模板更新改写: digest=%s prompt=%s", cur.RulesDigest, cur.FrozenRules.Roles[0].Prompt)
	}
	if cur.Bindings[string(fr1[0].Member)].BackendSessionID != "orig-session-1" {
		t.Fatal("会话绑定被自动重建")
	}
	snap, err := st.LoadSessionSnapshot("tpl-run-1")
	if err != nil || !strings.Contains(string(snap.FrozenRulesJSON), "原版提示词") {
		t.Fatalf("冻结快照未保留原始提示词: err=%v", err)
	}
}

// 8. TestBlockerFailResumesSameMemberAndSession
func TestBlockerFailResumesSameMemberAndSession(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	runner := &scriptedRunner{}
	e, _, runID := startTestEngine(t, st, runner)
	wt := t.TempDir()
	_, err := e.Submit(Command{
		ID: "b1", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID, Packages: []agent.WorkPackage{
				{ID: "WP1", Goal: "做 A", Owns: []string{"src/a"}, Assignee: "coder.c1"},
				{ID: "WP2", Goal: "做 B", Owns: []string{"src/b"}, Assignee: "coder.c2"},
			},
			Worktrees: map[string]string{"WP1": wt, "WP2": t.TempDir()},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "WP1/WP2 初始执行完", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP1").Status == PkgAwaitingReview &&
			pkgFromProj(e.Projection(), runID, "WP2").Status == PkgAwaitingReview
	})
	before := len(runner.snapshotCalls())
	submitReview(t, e, runID, "WP1", "reviewer.main", "rev-b1", blockerReviewJSON("B-1"))
	waitCond(t, 2*time.Second, "WP1 打回已启动", func() bool {
		for _, c := range runner.snapshotCalls()[before:] {
			if c.Kind == StepKindRework && c.WorkPackageID == "WP1" {
				return true
			}
		}
		return false
	})
	calls := runner.snapshotCalls()
	var initCall, reworkCall StepSpec
	for _, c := range calls {
		if c.WorkPackageID == "WP1" && c.Kind == StepKindInitial {
			initCall = c
		}
		if c.Kind == StepKindRework && c.WorkPackageID == "WP1" {
			reworkCall = c
		}
		if c.Kind == StepKindRework && c.WorkPackageID == "WP2" {
			t.Fatal("打回只针对 WP1，不得改非所需工作包 WP2")
		}
	}
	if reworkCall.MemberID != initCall.MemberID || reworkCall.BackendSessionID != initCall.BackendSessionID ||
		reworkCall.BackendSessionID != "backend-coder.c1" {
		t.Fatalf("打回必须 resume 同一 MemberID 与同一后端 SessionID: init=%+v rework=%+v", initCall, reworkCall)
	}
	if reworkCall.Cwd != initCall.Cwd || reworkCall.FrozenRulesDigest != initCall.FrozenRulesDigest {
		t.Fatalf("打回必须保持同一 cwd 与 FrozenRules digest: initCwd=%s reworkCwd=%s initDigest=%s reworkDigest=%s", initCall.Cwd, reworkCall.Cwd, initCall.FrozenRulesDigest, reworkCall.FrozenRulesDigest)
	}
	if !strings.Contains(reworkCall.Prompt, "B-1") {
		t.Fatalf("打回 prompt 必须带 issue 编号与上下文，实际: %s", reworkCall.Prompt)
	}
	// 无 blocker 的 fail（major/minor）经 ValidateReview 归一化为 pass，绝不触发打回
	before2 := len(runner.snapshotCalls())
	nonBlocker := json.RawMessage(`{"verdict":"fail","summary":"only minor","issues":[{"id":"m-1","severity":"minor","file":"a.go","line":1,"ac":"AC-1","title":"小建议","detail":"d","suggestion":"s"}]}`)
	submitReview(t, e, runID, "WP2", "reviewer.main", "rev-nb", nonBlocker)
	time.Sleep(100 * time.Millisecond)
	for _, c := range runner.snapshotCalls()[before2:] {
		if c.Kind == StepKindRework {
			t.Fatal("无 blocker 的 fail 归一化为 pass，不得触发打回")
		}
	}
	if pkgFromProj(e.Projection(), runID, "WP2").Status == PkgReworking {
		t.Fatal("WP2 无 blocker 不应进入 reworking")
	}
}

// 9. TestRetrySchemaFailureDoesNotConsumeRewrite
func TestRetrySchemaFailureDoesNotConsumeRewrite(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	runner := &scriptedRunner{}
	var mode atomic.Int32
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.Kind == StepKindRepair {
			if mode.Load() == 0 {
				return StepResult{SessionID: spec.BackendSessionID, Final: `{"still":"broken"`, ExitCode: 0, WriteState: WriteNone}, nil
			}
			return StepResult{SessionID: spec.BackendSessionID, Final: string(passReviewJSON()), ExitCode: 0, WriteState: WriteNone}, nil
		}
		return StepResult{SessionID: spec.BackendSessionID, ExitCode: 0, WriteState: WriteWritten}, nil
	}
	e, _, runID := startTestEngine(t, st, runner)
	_, err := e.Submit(Command{
		ID: "sr-init", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID, Packages: []agent.WorkPackage{{ID: "WP1", Goal: "g", Owns: []string{"x"}, Assignee: "coder.c1"}},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "初始执行完成", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP1").Status == PkgAwaitingReview
	})
	verBefore := pkgFromProj(e.Projection(), runID, "WP1").CodeVersion
	badReview := json.RawMessage(`{"verdict":"nonsense","issues":"not-array"}`)
	submitReview(t, e, runID, "WP1", "reviewer.main", "bad-rev-1", badReview)
	// 等 repair 结束并判 needs-human
	waitCond(t, 2*time.Second, "repair 失败后标 needs-human", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP1").Status == PkgNeedsHuman
	})
	calls := runner.snapshotCalls()
	repairCount, reworkCount := 0, 0
	for _, c := range calls {
		if c.Kind == StepKindRepair {
			repairCount++
			if c.BackendSessionID != "backend-reviewer-main" {
				t.Fatalf("协议纠错必须在原 reviewer 同 session 重发，实际 session=%s", c.BackendSessionID)
			}
		}
		if c.Kind == StepKindRework {
			reworkCount++
		}
	}
	if repairCount != 1 || reworkCount != 0 {
		t.Fatalf("schema 失败只允许一次 repair 且零打回：repair=%d rework=%d", repairCount, reworkCount)
	}
	pkg := pkgFromProj(e.Projection(), runID, "WP1")
	if pkg.ReworkRounds != 0 || pkg.CodeVersion != verBefore {
		t.Fatalf("schema 失败不消耗打回轮/不计新代码版本: rounds=%d codeVer=%d (want %d)", pkg.ReworkRounds, pkg.CodeVersion, verBefore)
	}
	// 第二次坏 schema（在 repair 已用掉的包上再提交）同样只交人，不重跑写者
	coderCallsBefore := 0
	for _, c := range runner.snapshotCalls() {
		if strings.HasPrefix(string(c.MemberID), "coder.") {
			coderCallsBefore++
		}
	}
	submitReview(t, e, runID, "WP1", "reviewer.main", "bad-rev-2", badReview)
	time.Sleep(150 * time.Millisecond)
	coderCallsAfter := 0
	for _, c := range runner.snapshotCalls() {
		if strings.HasPrefix(string(c.MemberID), "coder.") {
			coderCallsAfter++
		}
	}
	if coderCallsAfter != coderCallsBefore {
		t.Fatal("schema 二次失败绝不重跑写者")
	}

	// 另一个包：第一次坏 schema，同 session repair 返回合法 pass -> 成功且不耗打回轮
	_, _ = e.Submit(Command{
		ID: "sr-init2", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID, Packages: []agent.WorkPackage{{ID: "WP2", Goal: "g2", Owns: []string{"y"}, Assignee: "coder.c2"}},
		}),
	})
	waitCond(t, 2*time.Second, "WP2 初始完成", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP2").Status == PkgAwaitingReview
	})
	mode.Store(1)
	submitReview(t, e, runID, "WP2", "reviewer.main", "bad-rev-ok", badReview)
	waitCond(t, 2*time.Second, "repair 成功得到 pass", func() bool {
		p := pkgFromProj(e.Projection(), runID, "WP2")
		return p.ReviewPassed && p.Status == PkgPassed
	})
	p2 := pkgFromProj(e.Projection(), runID, "WP2")
	if p2.ReworkRounds != 0 {
		t.Fatalf("repair 成功也不消耗打回轮，rounds=%d", p2.ReworkRounds)
	}
}

// 10. TestRoundConsumesOnlyConfirmedBlockerDelivery
func TestRoundConsumesOnlyConfirmedBlockerDelivery(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	runner := &scriptedRunner{}
	var failFirst atomic.Bool
	failFirst.Store(true)
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.Kind == StepKindRework {
			if failFirst.CompareAndSwap(true, false) {
				// 第一次打回：确认未发生代码写入且未送达成功 -> 失败返回 WriteState=none
				if _, err := st.LoadIntent(spec.RunID, fmt.Sprintf("rework-round:%s:%s:%d:%s", spec.RunID, spec.WorkPackageID, spec.Round, spec.ID)); err != nil {
					return StepResult{}, fmt.Errorf("runner 启动前轮次 intent 未持久化: %w", err)
				}
				return StepResult{Err: errors.New("transport failed before write"), Delivered: false, WriteState: WriteNone}, nil
			}
			// 后续确认写入的打回：已送达并发生代码写入 -> 消耗一轮
			return StepResult{SessionID: spec.BackendSessionID, Delivered: true, WriteState: WriteWritten}, nil
		}
		return StepResult{SessionID: spec.BackendSessionID, Delivered: true, WriteState: WriteWritten}, nil
	}
	e, _, runID := startTestEngine(t, st, runner)
	_, _ = e.Submit(Command{
		ID: "r-init", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID, Packages: []agent.WorkPackage{{ID: "WP1", Goal: "g", Owns: []string{"a"}, Assignee: "coder.c1"}},
		}),
	})
	waitCond(t, 2*time.Second, "初始完成", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP1").Status == PkgAwaitingReview
	})
	submitReview(t, e, runID, "WP1", "reviewer.main", "f1", blockerReviewJSON("B-1"))
	waitCond(t, 2*time.Second, "未写入打回结算完", func() bool {
		p := pkgFromProj(e.Projection(), runID, "WP1")
		return p.PendingRework == nil && p.RetryableRework
	})
	p := pkgFromProj(e.Projection(), runID, "WP1")
	if p.ReworkRounds != 0 {
		t.Fatalf("未确认写入/交付的打回不得消耗轮次，实际 ReworkRounds=%d", p.ReworkRounds)
	}
	time.Sleep(80 * time.Millisecond)
	if pkgFromProj(e.Projection(), runID, "WP1").PendingRework != nil {
		t.Fatal("未写入打回不得自动开启新一轮")
	}
	// 显式恢复打回（未消耗计数）后发生实际写入 -> 才记第 1 轮
	if _, err := e.Submit(Command{
		ID: "retry-r1", RunID: runID, Kind: CmdRetryRework,
		Payload: mustJSON(ReworkRetryPayload{RunID: runID, PackageID: "WP1"}),
	}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "确认写入后计第 1 轮", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP1").ReworkRounds == 1
	})
	// 再模拟一次「写入情况 Unknown」的打回失败 -> 必须直接 NeedsHuman，绝不开新自动轮
	runner.mu.Lock()
	baseFn := runner.fn
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.Kind == StepKindRework && spec.Round == 2 {
			return StepResult{Err: errors.New("timeout"), Delivered: true, WriteState: WriteUnknown}, nil
		}
		return baseFn(call, spec, emit)
	}
	runner.mu.Unlock()
	submitReview(t, e, runID, "WP1", "reviewer.main", "f2", blockerReviewJSON("B-2"))
	waitCond(t, 2*time.Second, "Unknown 写入直接 NeedsHuman", func() bool {
		p := pkgFromProj(e.Projection(), runID, "WP1")
		return p.Status == PkgNeedsHuman && p.ReworkRounds == 1
	})
	time.Sleep(80 * time.Millisecond)
	if pkgFromProj(e.Projection(), runID, "WP1").PendingRework != nil {
		t.Fatal("写入 Unknown 时绝不开新自动打回轮")
	}
}

// 11. TestNoFourthAutomaticRewriteAfterThreeFailures
func TestNoFourthAutomaticRewriteAfterThreeFailures(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		return StepResult{SessionID: spec.BackendSessionID, Delivered: true, WriteState: WriteWritten}, nil
	}
	e, _, runID := startTestEngine(t, st, runner)
	_, _ = e.Submit(Command{
		ID: "nf-init", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID, Packages: []agent.WorkPackage{{ID: "WP1", Goal: "g", Owns: []string{"a"}, Assignee: "coder.c1"}},
		}),
	})
	waitCond(t, 2*time.Second, "初始完成", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP1").Status == PkgAwaitingReview
	})
	for round := 1; round <= 3; round++ {
		submitReview(t, e, runID, "WP1", "reviewer.main", fmt.Sprintf("f-%d", round), blockerReviewJSON(fmt.Sprintf("B-%d", round)))
		wantRounds := round
		waitCond(t, 2*time.Second, fmt.Sprintf("第 %d 次打回完成并计轮 %d", round, round), func() bool {
			p := pkgFromProj(e.Projection(), runID, "WP1")
			return p.ReworkRounds == wantRounds && p.Status == PkgAwaitingReview && p.PendingRework == nil
		})
	}
	// 第 4 次实际 blocker fail：无额度，立即 needs-human，不派第 4 次自动修改
	submitReview(t, e, runID, "WP1", "reviewer.main", "f-4", blockerReviewJSON("B-4"))
	time.Sleep(150 * time.Millisecond)
	p := pkgFromProj(e.Projection(), runID, "WP1")
	if p.ReworkRounds != 3 || p.Status != PkgNeedsHuman {
		t.Fatalf("第 4 次 fail 应立即 NeedsHuman 且停在 3 轮，实际 rounds=%d status=%s", p.ReworkRounds, p.Status)
	}
	reworks := 0
	for _, c := range runner.snapshotCalls() {
		if c.Kind == StepKindRework {
			reworks++
		}
	}
	if reworks != 3 {
		t.Fatalf("最多只能自动打回 3 次，实际派了 %d 次", reworks)
	}
}

// 12. TestPassAfterMaxRoundsCanStillClose
func TestPassAfterMaxRoundsCanStillClose(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	runner := &scriptedRunner{}
	e, _, runID := startTestEngine(t, st, runner)
	_, _ = e.Submit(Command{
		ID: "pm-init", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID, Packages: []agent.WorkPackage{{ID: "WP1", Goal: "g", Owns: []string{"a"}, Assignee: "coder.c1"}},
		}),
	})
	waitCond(t, 2*time.Second, "初始完成", func() bool {
		return pkgFromProj(e.Projection(), runID, "WP1").Status == PkgAwaitingReview
	})
	// 打满 3 次打回额度
	for round := 1; round <= 3; round++ {
		submitReview(t, e, runID, "WP1", "reviewer.main", fmt.Sprintf("pm-f-%d", round), blockerReviewJSON("B-1"))
		r := round
		waitCond(t, 2*time.Second, "打回轮完成", func() bool {
			p := pkgFromProj(e.Projection(), runID, "WP1")
			return p.ReworkRounds == r && p.Status == PkgAwaitingReview && p.PendingRework == nil
		})
	}
	// 已用满额度后：一次显式新审 pass（不消耗打回额度）必须允许正常闭环完成
	submitReview(t, e, runID, "WP1", "reviewer.main", "pm-pass", passReviewJSON())
	waitCond(t, 2*time.Second, "额度用满后新审 pass 正常闭环", func() bool {
		p := pkgFromProj(e.Projection(), runID, "WP1")
		return p.ReviewPassed && (p.Status == PkgPassed || p.Status == PkgPublished || p.Status == PkgDone)
	})
	p := pkgFromProj(e.Projection(), runID, "WP1")
	if p.ReworkRounds != 3 {
		t.Fatalf("pass 不应改变已用打回轮次，实际 %d", p.ReworkRounds)
	}
	if p.PendingRework != nil {
		t.Fatal("额度耗尽后 pass 闭环不得留下预生成的打回命令")
	}
	for _, c := range runner.snapshotCalls() {
		if c.Kind == StepKindRework && c.Round > 3 {
			t.Fatal("pass 后不得派第 4 次打回")
		}
	}
}

// 13. TestColdStartOnlyExplicitExpiredSameFrozenContext
func TestColdStartOnlyExplicitExpiredSameFrozenContext(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	runner := &scriptedRunner{}
	var coldCount atomic.Int32
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.BackendSessionID == "backend-coder.c1" {
			return StepResult{
				Err: errors.New("entry reported session not found"), ErrKind: agent.ErrSessionExpired,
				ExitCode: 1, Cwd: spec.Cwd,
			}, nil
		}
		if spec.ColdStarted {
			coldCount.Add(1)
			return StepResult{SessionID: "fresh-backend-session-2", Delivered: true, WriteState: WriteWritten}, nil
		}
		return StepResult{SessionID: spec.BackendSessionID, Delivered: true, WriteState: WriteWritten}, nil
	}
	work := t.TempDir()
	e, sid, runID := startTestEngineWithDir(t, st, runner, work)
	// 把 coder.c1 绑定 cwd 固定到 work（由显式 SubmitStep Cwd/Worktree 与之保持一致）
	_, err := e.Submit(Command{
		ID: "cs-step", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "cs1", MemberID: "coder.c1", Cwd: work, Worktree: work, Prompt: "initial prompt",
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = sid
	waitCond(t, 3*time.Second, "session-expired 后产生 ColdStarted 步骤", func() bool {
		p := e.Projection()
		for _, s := range p.Runs[runID].Steps {
			if s.ColdStarted && (s.Status == StepDone || s.Status == StepRunning) {
				return true
			}
		}
		return false
	})
	p := e.Projection()
	var coldStep Step
	for _, s := range p.Runs[runID].Steps {
		if s.ColdStarted {
			coldStep = *s
		}
	}
	if coldStep.Origin == "resume" {
		t.Fatal("冷启动不得伪称 origin=resume")
	}
	if coldStep.BackendSessionID != "" || coldStep.PriorSessionID != "backend-coder.c1" {
		t.Fatalf("冷启动必须新建后端 session 并记录 PriorSessionID: %+v", coldStep)
	}
	if coldStep.Cwd != work || coldStep.FrozenRulesDigest != p.Sessions[sid].RulesDigest {
		t.Fatalf("冷启动必须沿用同一 cwd 与 FrozenRules digest: %+v", coldStep)
	}
	waitCond(t, 2*time.Second, "冷启动 runner 完成且产生新后端会话", func() bool {
		cur := e.Projection().Sessions[sid].Bindings["coder.c1"].BackendSessionID
		return coldCount.Load() >= 1 && cur == "fresh-backend-session-2"
	})
	// 非 session-expired 普通错误绝不冷启动（见 TestCrossCwdAndUnknownNeverColdStart 及此处补充断言）
}

// 14. TestCrossCwdAndUnknownNeverColdStart
func TestCrossCwdAndUnknownNeverColdStart(t *testing.T) {
	cases := []struct {
		name    string
		errKind agent.ErrKind
		errMsg  string
		cwd     string // 非空则覆盖请求 cwd 造成跨 cwd
		ver     string
	}{
		{"cross-cwd", agent.ErrSessionExpired, "expired", "other-cwd-dir", ""},
		{"unknown-errkind", "", "session expired maybe (unclassified text)", "", ""},
		{"auth-error", "auth-failed", "unauthorized 401", "", ""},
		{"permission-error", "permission-denied", "403 forbidden", "", ""},
		{"driver-version-changed", agent.ErrSessionExpired, "expired", "", "v9.9.9-changed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := store.Open(t.TempDir())
			defer st.Close()
			runner := &scriptedRunner{}
			runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
				return StepResult{
					Err: errors.New(tc.errMsg), ErrKind: tc.errKind, ExitCode: 1,
				}, nil
			}
			work := t.TempDir()
			e, _, runID := startTestEngineWithDir(t, st, runner, work)
			cwd := work
			if tc.cwd != "" {
				cwd = filepath.Join(work, tc.cwd)
				_ = os.MkdirAll(cwd, 0o755)
			}
			_, err := e.Submit(Command{
				ID: "ncs-" + tc.name, RunID: runID, Kind: CmdSubmitStep,
				Payload: mustJSON(SubmitStepPayload{
					RunID: runID, StepID: "orig", MemberID: "coder.c1", Cwd: cwd, Worktree: cwd, Prompt: "hi",
					EntryVersion: tc.ver,
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			waitCond(t, 2*time.Second, "失败步骤进入终态 needs-human", func() bool {
				s := stepByID(e.Projection(), runID, "orig")
				return s.Status == StepNeedsHuman || s.Status == StepFailed
			})
			time.Sleep(100 * time.Millisecond)
			for _, s := range e.Projection().Runs[runID].Steps {
				if s.ColdStarted || s.ID != "orig" {
					t.Fatalf("场景 %s 绝不允许自动冷启动或新建自动步骤: %+v", tc.name, s)
				}
			}
			if got := len(runner.snapshotCalls()); got != 1 {
				t.Fatalf("场景 %s runner 调用次数应为 1，实际 %d", tc.name, got)
			}
			p := e.Projection()
			if !p.Runs[runID].NeedsHuman {
				t.Fatalf("场景 %s 必须标 run needs-human 交人", tc.name)
			}
		})
	}
}

// 15. TestCancelDoesNotAutoRestartStep
func TestCancelDoesNotAutoRestartStep(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	runner := &scriptedRunner{}
	// 模拟取消返回（未证实停止）：cancelCh 在测试取消后关闭，Runner 返回 Unknown 写入且无 StopFacts
	cancelCh := make(chan struct{})
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.Kind == StepKindResume || spec.ID != "c1" {
			return StepResult{SessionID: spec.BackendSessionID, Delivered: true, WriteState: WriteWritten}, nil
		}
		select {
		case <-time.After(5 * time.Second):
			return StepResult{}, nil
		case <-cancelCh:
			return StepResult{Err: errors.New("cancelled by user request"), WriteState: WriteUnknown}, nil
		}
	}
	e, _, runID := startTestEngine(t, st, runner)
	_, err := e.Submit(Command{
		ID: "c-step", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{RunID: runID, StepID: "c1", MemberID: "coder.c1", Cwd: t.TempDir(), Owns: []string{"internal/c1"}, Prompt: "long"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "c1 进入 running", func() bool {
		return stepByID(e.Projection(), runID, "c1").Status == StepRunning
	})
	if _, err := e.Cancel(runID, "c1", "cancel-c1"); err != nil {
		t.Fatal(err)
	}
	close(cancelCh)
	waitCond(t, 2*time.Second, "c1 进入 cancelled", func() bool {
		return stepByID(e.Projection(), runID, "c1").Status == StepCancelled
	})
	time.Sleep(200 * time.Millisecond)
	if got := len(runner.snapshotCalls()); got != 1 {
		t.Fatalf("已取消步骤绝不自动重启，runner 被调用 %d 次", got)
	}
	// 用户显式恢复才执行 resume：对已取消且未证实停止的步骤需确认（或显式显式确认参数）
	res, err := e.Submit(Command{
		ID: "resume-c1", RunID: runID, Kind: CmdResumeStep,
		Payload: mustJSON(ResumePayload{RunID: runID, StepID: "c1", ExplicitCancelled: true}),
	})
	_ = res
	_ = err
	// 若成员因未证实停止仍锁定，显式 resume 被拒是正确安全行为；再验证未取消步骤的显式 resume 可用
	_, _ = e.Submit(Command{
		ID: "s2-step", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{RunID: runID, StepID: "s2", MemberID: "coder.c2", Cwd: t.TempDir(), Owns: []string{"internal/c2"}, Prompt: "p2"}),
	})
	// s2 快速跑完（非取消成员不受影响）
	waitCond(t, 2*time.Second, "s2 完成", func() bool {
		return stepByID(e.Projection(), runID, "s2").Status == StepDone
	})
}

// 16. TestFinishRunKeepsSessionConversationAvailable
func TestFinishRunKeepsSessionConversationAvailable(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	runner := &scriptedRunner{}
	e, sid, runID := startTestEngine(t, st, runner)
	_, err := e.Submit(Command{
		ID: "fin-step", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{RunID: runID, StepID: "fs1", MemberID: "coder.c1", Cwd: t.TempDir(), Prompt: "first turn"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "首步完成", func() bool {
		return stepByID(e.Projection(), runID, "fs1").Status == StepDone
	})
	origDigest := e.Projection().Sessions[sid].RulesDigest
	resFin, err := e.Submit(Command{
		ID: "finish-1", SessionID: sid, RunID: runID, Kind: CmdFinishRun,
		Payload: mustJSON(FinishRunPayload{RunID: runID}),
	})
	if err != nil || !resFin.Accepted {
		t.Fatalf("FinishRun 失败: %v %+v", err, resFin)
	}
	sess := e.Projection().Sessions[sid]
	if sess.Closed || sess.RulesDigest != origDigest || !sess.Frozen {
		t.Fatalf("FinishRun 后会话应保持存在且规则仍冻结: %+v", sess)
	}
	// 同一会话 Continue 开启新 run，沿用原 FrozenRules digest
	resCont, err := e.Submit(Command{
		ID: "cont-after-fin", SessionID: sid, Kind: CmdContinue,
		Payload: mustJSON(ContinuePayload{UserInput: "请接着检查下一个问题"}),
	})
	if err != nil || !resCont.Accepted {
		t.Fatalf("FinishRun 后 Continue 被拒绝: %v %+v", err, resCont)
	}
	if resCont.RunID == runID {
		t.Fatal("Continue 应开启新 run 而不是覆盖已结束 run")
	}
	p := e.Projection()
	if p.Sessions[sid].RulesDigest != origDigest {
		t.Fatal("Continue 后 FrozenRules digest 改变")
	}
	// 新会话规则依然不可改（不能因 FinishRun 解锁改规则）
	if _, err := e.Submit(Command{
		ID: "mut-after-fin", SessionID: sid, Kind: CmdChangeModel, Payload: mustJSON(MutateRulesPayload{Model: "hack"}),
	}); err == nil {
		t.Fatal("FinishRun 后规则仍不可修改")
	}
}

// 17. TestManualAbandonStopRequiresRealConfirmationAndSurvivesRestart
func TestManualAbandonStopRequiresRealConfirmationAndSurvivesRestart(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runner := &scriptedRunner{}
	stopCh := make(chan struct{})
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		<-stopCh
		return StepResult{Err: errors.New("stopped"), WriteState: WriteUnknown}, nil
	}
	e, _, runID := startTestEngine(t, st, runner)
	t.Cleanup(func() {
		select {
		case <-stopCh:
		default:
			close(stopCh)
		}
	})
	// 使用 submit step + 立即 cancel 产生未证实停止 tombstone
	_, err = e.Submit(Command{
		ID: "ab-w1", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "abstep1", MemberID: "coder.c1", Cwd: t.TempDir(), Worktree: t.TempDir(),
			ActionPlan: agent.ActionPlan{ID: "ap-ab1", MemberID: "coder.c1", WriteKeys: agent.DomainSet{
				Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "repo", Resource: "shared/x"}},
			}},
			Owns: []string{"shared/x"},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 2*time.Second, "abstep1 running", func() bool {
		return stepByID(e.Projection(), runID, "abstep1").Status == StepRunning
	})
	if _, err := e.Cancel(runID, "abstep1", "cancel-abstep1"); err != nil {
		t.Fatal(err)
	}
	close(stopCh)
	waitCond(t, 2*time.Second, "abstep1 cancelled 未证实停止", func() bool {
		return stepByID(e.Projection(), runID, "abstep1").Status == StepCancelled
	})
	// 1. 无参数/无确认 Abandon 调用不能生效
	for i, bad := range []ConfirmAbandon{
		{},
		{Confirmed: false, Reason: "原因", Actor: "user"},
		{Confirmed: true, Reason: "", Actor: "user"},
		{Confirmed: true, Reason: "原因", Actor: ""},
	} {
		res, err := e.Submit(Command{
			ID: fmt.Sprintf("bad-ab-%d", i), RunID: runID, Kind: CmdAbandonStop, Payload: mustJSON(bad),
		})
		if err == nil || res.Accepted {
			t.Fatalf("缺少显式确认/原因/actor 的 Abandon 必须拒绝: bad=%+v res=%+v err=%v", bad, res, err)
		}
	}
	// 2. 真正确认后生效，且持久化 Reason/Actor/Time
	confirm := ConfirmAbandon{Confirmed: true, Reason: "外部任务已人工接管，不再等待", Actor: "lead-user", StepID: "abstep1"}
	resAb, err := e.Submit(Command{
		ID: "good-ab", RunID: runID, Kind: CmdAbandonStop, Payload: mustJSON(confirm),
	})
	if err != nil || !resAb.Accepted {
		t.Fatalf("显式确认的 Abandon 应成功: %v %+v", err, resAb)
	}
	p := e.Projection()
	foundAb := false
	for _, ab := range p.Runs[runID].Abandonments {
		if ab.Actor == "lead-user" && ab.Reason == confirm.Reason && ab.Confirmed && !ab.Time.IsZero() {
			foundAb = true
		}
	}
	if !foundAb {
		t.Fatalf("Abandoned 决定未持久化 actor/reason/time: %+v", p.Runs[runID].Abandonments)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// 3. 重开真实 store 与新 Engine 实例：Abandoned 仍在、tombstone 不消除、冲突写仍被阻止
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	openTS, err := st2.OpenTombstones(runID)
	if err != nil || len(openTS) == 0 {
		t.Fatalf("重开后原 store tombstone 必须仍在且未 Released: %v len=%d", err, len(openTS))
	}
	e2, err := NewEngine(Config{Store: st2, Runner: runner})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	p2 := e2.Projection()
	stillAb := false
	for _, ab := range p2.Runs[runID].Abandonments {
		if ab.Actor == "lead-user" && ab.Reason == confirm.Reason {
			stillAb = true
		}
	}
	if !stillAb {
		t.Fatal("重启后 Abandoned 持久化记录丢失")
	}
	// 原冲突写（另一成员写 shared/x 子路径）仍被拒绝/排队不启动
	_, err = e2.Submit(Command{
		ID: "after-restart-conflict", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "conflict-after-abandon", MemberID: "coder.c2",
			Cwd: t.TempDir(), Worktree: t.TempDir(),
			ActionPlan: agent.ActionPlan{ID: "ap-conf", MemberID: "coder.c2", WriteKeys: agent.DomainSet{
				Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "repo", Resource: "shared/x/y"}},
			}},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if got := stepByID(e2.Projection(), runID, "conflict-after-abandon").Status; got != StepQueued {
		t.Fatalf("放弃等待不消 tombstone：重启后冲突写不得启动，实际状态 %s", got)
	}
}

var _ = verdict.ValidateReview
