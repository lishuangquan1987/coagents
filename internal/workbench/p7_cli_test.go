package workbench_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/workbench"
)

const (
	// p7eCLISpec 是满足 verdict.IndexSpecACs 的真实 spec（### AC-1 小节），供 auto plan 校验 KnownACs。
	p7eCLISpec = "# 规格\n\n## 验收标准\n\n### AC-1 A 功能\n- src/a.txt 存在\n"
	// p7eCLIPlan 是单包 plan：assignee 留空由自动派发选冻结 coder（内置 coder.coder）；auto review 单分片。
	p7eCLIPlan = `{"packages":[{"id":"WP-1","goal":"实现 A 模块","owns":["src/a.txt"],"depends":[],"ac":["AC-1"],"assignee":""}]}`
	// p7eCLIMultiSpec 是两包 depends 链（WP-1→WP-2）的真实 spec：AC-1 与 AC-2 各自成立。
	p7eCLIMultiSpec = "# 规格\n\n## 验收标准\n\n### AC-1 A 功能\n- src/a.txt 存在\n\n### AC-2 B 功能\n- src/b.txt 存在\n"
	// p7eCLIMultiPlan 是两包 depends 链 plan：assignee 都留空 → 默认内置单 coder.coder 承接两个包
	// （P7d 强制同成员多包 depends 链）；WP-2 initial step 因依赖 WP-1 未 published 而保持 queued。
	p7eCLIMultiPlan = `{"packages":[{"id":"WP-1","goal":"实现 A 模块","owns":["src/a.txt"],"depends":[],"ac":["AC-1"],"assignee":""},{"id":"WP-2","goal":"实现 B 模块","owns":["src/b.txt"],"depends":["WP-1"],"ac":["AC-2"],"assignee":""}]}`
)

// p7eCLIAgent 是 P7e-2 CLI 等待语义的真实本地 Fake Agent（实现 agent.Agent，不启动模型/CLI/网络）：
//   - analyst.analyst：向 outbox 写真实 spec.md + plan.json → 触发 Engine P7b 自动派包与 P7d 每成员 worktree；
//   - coder.coder：在成员 worktree 按 req.Plan.WriteKeys 声明的 owns 路径（排除 outbox）真实写文件、真实
//     git commit（每包一次，含文件路径/包 ID）+ 写 outbox/report.md，并发写工具事件让真实 AgentRunner 观察到
//     WriteState=written（自动审阅派发要求写者写入已证实）；单包与多包 depends 链（只派到 WP-1 写者）共用此逻辑；
//   - reviewer.reviewer：按 prompt 的「工作包 ID: WP-x」从 plan 取该包 owns/ACs，在同一 worktree 写合法
//     outbox/review.json（pass + reviewMeta files/coveredAcs/toolchain）→ P7c 自动收齐/gated pass → manual
//     合并登记 pending（PkgPassed + PendingDigest），不自动合并。
//
// 其他成员/角色一律返回错误（让不预期路径 needs-human 暴露而不是假通过）。
type p7eCLIAgent struct {
	mu       sync.Mutex
	calls    map[string]int
	spec     string
	plan     string
	packages map[string]agent.Package
	pkgByOwn map[string]string
}

func newP7eCLIAgent() *p7eCLIAgent {
	return newP7eCLIAgentWith(p7eCLISpec, p7eCLIPlan)
}

// newP7eCLIMultiAgent 返回两包 depends 链（WP-1→WP-2、默认单 coder）场景的 fake Agent。
func newP7eCLIMultiAgent() *p7eCLIAgent {
	return newP7eCLIAgentWith(p7eCLIMultiSpec, p7eCLIMultiPlan)
}

func newP7eCLIAgentWith(spec, plan string) *p7eCLIAgent {
	a := &p7eCLIAgent{
		calls: make(map[string]int), spec: spec, plan: plan,
		packages: make(map[string]agent.Package), pkgByOwn: make(map[string]string),
	}
	var p agent.Plan
	if err := json.Unmarshal([]byte(plan), &p); err == nil {
		for _, wp := range p.Packages {
			pkg := agent.Package(wp)
			a.packages[pkg.ID] = pkg
			for _, own := range pkg.Owns {
				a.pkgByOwn[filepath.ToSlash(own)] = pkg.ID
			}
		}
	}
	return a
}

func (a *p7eCLIAgent) Name() string { return "p7e-cli-fixture-agent" }

func (a *p7eCLIAgent) record(member string) {
	a.mu.Lock()
	a.calls[member]++
	a.mu.Unlock()
}

func (a *p7eCLIAgent) callCount(member string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls[member]
}

func (a *p7eCLIAgent) totalCalls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	total := 0
	for _, n := range a.calls {
		total += n
	}
	return total
}

func (a *p7eCLIAgent) Run(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	member := string(req.MemberID)
	a.record(member)
	sid := "p7e-backend-" + member

	switch member {
	case "analyst.analyst":
		if req.Sandbox != agent.SandboxPolicy("read-only") {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e fixture analyst 期望 read-only，实际 %q", req.Sandbox)
		}
		outbox := filepath.Join(req.Cwd, ".coagents", "outbox", member)
		if err := os.MkdirAll(outbox, 0o755); err != nil {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e analyst mkdir outbox: %w", err)
		}
		if err := os.WriteFile(filepath.Join(outbox, "spec.md"), []byte(a.spec), 0o644); err != nil {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e analyst 写 spec.md: %w", err)
		}
		if err := os.WriteFile(filepath.Join(outbox, "plan.json"), []byte(a.plan), 0o644); err != nil {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e analyst 写 plan.json: %w", err)
		}
		return agent.Result{SessionID: sid, Final: "analyst wrote spec.md+plan.json", ExitCode: 0}, nil

	case "coder.coder":
		if req.Sandbox != agent.SandboxPolicy("workspace-write") {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e fixture coder 期望 workspace-write，实际 %q", req.Sandbox)
		}
		// 写者 ActionPlan 的 path 写键 = 本包 owns（outbox 交付不在其中；仍防御性排除 .coagents/）。
		owns := make([]string, 0, len(req.Plan.WriteKeys.Keys))
		for _, k := range req.Plan.WriteKeys.Keys {
			if k.Kind != "path" {
				continue
			}
			rel := filepath.ToSlash(k.Resource)
			if rel == "" || strings.HasPrefix(rel, ".coagents/") {
				continue
			}
			owns = append(owns, rel)
		}
		if len(owns) == 0 {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e fixture coder 未从 ActionPlan 得到任何 owns 路径: %+v", req.Plan.WriteKeys.Keys)
		}
		pkgID := a.pkgByOwn[owns[0]]
		if pkgID == "" {
			pkgID = "WP-1"
		}
		for _, rel := range owns {
			full := filepath.Join(req.Cwd, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				return agent.Result{ExitCode: 1}, fmt.Errorf("p7e coder mkdir %s: %w", filepath.Dir(rel), err)
			}
			content := fmt.Sprintf("P7e-2 CLI awaiting-merge fixture: %s (%s)\n", rel, pkgID)
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				return agent.Result{ExitCode: 1}, fmt.Errorf("p7e coder 写 %s: %w", rel, err)
			}
		}
		// 真实 git commit 到成员分支（成员 worktree 的 HEAD）：候选提交供自动审阅/待合并登记。
		if err := gitTry(req.Cwd, append([]string{"add", "--"}, owns...)...); err != nil {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e coder git add: %w", err)
		}
		if err := gitTry(req.Cwd, "commit", "-m", fmt.Sprintf("feat(%s): implement owns %s", pkgID, strings.Join(owns, ","))); err != nil {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e coder git commit: %w", err)
		}
		outbox := filepath.Join(req.Cwd, ".coagents", "outbox", member)
		if err := os.MkdirAll(outbox, 0o755); err != nil {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e coder mkdir outbox: %w", err)
		}
		report := fmt.Sprintf("# %s 报告\n\n已实现 %s 并提交。\n", pkgID, strings.Join(owns, "、"))
		if err := os.WriteFile(filepath.Join(outbox, "report.md"), []byte(report), 0o644); err != nil {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e coder 写 report.md: %w", err)
		}
		// 让真实 AgentRunner 观察到写工具调用 → StepResult.WriteState=WriteWritten（P7c 自动审阅派发前置）。
		select {
		case ev <- agent.Event{Kind: agent.EventToolCall, Tool: "fs/write_text_file"}:
		case <-ctx.Done():
			return agent.Result{ExitCode: 1}, ctx.Err()
		}
		return agent.Result{SessionID: sid, Final: "coder committed " + pkgID, ExitCode: 0}, nil

	case "reviewer.reviewer":
		if req.Sandbox != agent.SandboxPolicy("read-only") {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e fixture reviewer 期望 read-only，实际 %q", req.Sandbox)
		}
		outbox := filepath.Join(req.Cwd, ".coagents", "outbox", member)
		if err := os.MkdirAll(outbox, 0o755); err != nil {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e reviewer mkdir outbox: %w", err)
		}
		// 从 prompt 的真实「工作包 ID: WP-x」定位本包（审阅 prompt 由 Engine 按包构造；不靠文件系统猜测）。
		pkgID := ""
		for _, line := range strings.Split(req.Prompt, "\n") {
			if strings.HasPrefix(line, "工作包 ID: ") {
				pkgID = strings.TrimSpace(strings.TrimPrefix(line, "工作包 ID: "))
				break
			}
		}
		pkg, pok := a.packages[pkgID]
		if !pok || len(pkg.Owns) == 0 || len(pkg.ACs) == 0 {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e fixture reviewer 无法从 prompt/plan 定位工作包: pkg=%q prompt=%q", pkgID, req.Prompt)
		}
		// 合法 pass 审阅 + 真实 reviewMeta（files 为本包 owns；coveredAcs 覆盖本包 RequiredAC；toolchain 非空）。
		review := map[string]any{
			"verdict": "pass",
			"summary": fmt.Sprintf("P7e-2 CLI fixture: %s 满足 %s（真实提交仅有 %s）", pkg.ID, strings.Join(pkg.ACs, "、"), strings.Join(pkg.Owns, "、")),
			"issues":  []any{},
			"reviewMeta": map[string]any{
				"files":      append([]string(nil), pkg.Owns...),
				"coveredAcs": append([]string(nil), pkg.ACs...),
				"toolchain":  "go1.27.3-fixture-test",
			},
		}
		raw, merr := json.Marshal(review)
		if merr != nil {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e reviewer 编码 review.json: %w", merr)
		}
		if err := os.WriteFile(filepath.Join(outbox, "review.json"), raw, 0o644); err != nil {
			return agent.Result{ExitCode: 1}, fmt.Errorf("p7e reviewer 写 review.json: %w", err)
		}
		return agent.Result{SessionID: sid, Final: "reviewer wrote review.json", ExitCode: 0}, nil
	}
	return agent.Result{ExitCode: 1}, fmt.Errorf("p7e fixture 未知成员/角色: member=%q sandbox=%q", member, req.Sandbox)
}

// p7eGitExitCode 在 dir 运行真实 git 并返回退出码（用于验证候选尚未合入 mission 分支）。
func p7eGitExitCode(t *testing.T, dir string, args ...string) int {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	t.Fatalf("运行 git %v 失败（非退出码错误）: %v\n%s", args, err, out)
	return -1
}

// TestRunEngineTurnAwaitingMergeDoesNotFinish 是 P7e-2 主 E2E：真实 RunEngineTurn + 真实 Engine/Backend/git +
// Fake Agent 触发 P7b 自动派包 → P7d 每成员 worktree → 写者真实提交 → P7c 自动审阅 pass → manual 合并登记
// pending（PkgPassed + PendingDigest），此时 run 无在飞、无 pending questions 但包未全部 PkgPublished。
// 必须返回 Outcome=awaiting-merge（error nil）、绝不提交 run.finish（ledger 无 cli-finish-*）、run 保持未
// Finished/未 NeedsHuman、未合并入 mission；结果列出真实未发布包 WP-1[passed]；不假报 completed。
// 重开真实 EngineApp 读取持久包事实（PkgPassed/ReviewPassed/PendingDigest/PendingCandidateSHA）并确认
// 无自动续跑；随后清理关闭释放锁。
func TestRunEngineTurnAwaitingMergeDoesNotFinish(t *testing.T) {
	env := newAppTestEnv(t, "should not be used")
	ag := newP7eCLIAgent()
	opts := p5OptionsWithAgent(env, ag)
	// P7d 每成员 worktree + manual pending 登记需要规范 mission 上下文（BaseOID/MissionDir）；空 MissionRef
	// 让 Engine 按 run 派生规范 mission 分支。非规范 refs/heads/main 会拒绝自动派发，故此处必须为空。
	opts.MissionRef = ""

	const prompt = "请先产出 spec.md 与 plan.json，再自动派发实现与审阅（P7e-2 awaiting-merge）"
	res, err := workbench.RunEngineTurn(context.Background(), workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst", Prompt: prompt, App: opts,
	})
	if err != nil {
		t.Fatalf("awaiting-merge 是已确立等待态，不应作为调用错误返回: err=%v res=%+v", err, res)
	}
	if res == nil {
		t.Fatal("RunEngineTurn 未返回结果")
	}
	if res.Outcome != workbench.EngineRunAwaitingMerge {
		t.Fatalf("Outcome = %q, want awaiting-merge（res=%+v）", res.Outcome, res)
	}
	if res.Outcome == workbench.EngineRunCompleted || res.Outcome == workbench.EngineRunNeedsHuman {
		t.Fatalf("未合并协作包不得被当作 completed/needs-human: %+v", res)
	}
	if res.Finished {
		t.Fatalf("awaiting-merge 时 run 必须保持未 Finished: %+v", res)
	}
	if res.NeedsHuman {
		t.Fatalf("awaiting-merge 不是 needs-human（不得伪造 NeedsHuman）: %+v", res)
	}
	if res.State != "idle" {
		t.Fatalf("step 全部结束且未 needs-human 时 run.State 应为 idle，实际 %q（res=%+v）", res.State, res)
	}
	if res.PendingQuestions != 0 {
		t.Fatalf("本场景无 pending questions，实际 %d", res.PendingQuestions)
	}
	if res.RunID == "" || res.SessionID == "" {
		t.Fatalf("awaiting-merge 结果应含真实 run/session: %+v", res)
	}
	if len(res.AwaitingPackages) != 1 || res.AwaitingPackages[0].ID != "WP-1" || res.AwaitingPackages[0].Status != engine.PkgPassed {
		t.Fatalf("AwaitingPackages 应列出真实未发布包 WP-1[%s]（PkgPassed 待人工合并）: %+v", engine.PkgPassed, res.AwaitingPackages)
	}
	if res.Reason != "" {
		t.Fatalf("awaiting-merge 不应伪造成 needs-human Reason: %q", res.Reason)
	}
	// Final 只可能是真实 Done 步骤原文（这里 reviewer 的 Final），CLI 不会把它打印为完成答案；关键是 Outcome
	// 不是 completed。仍断言它来自真实 reviewer 输出而不是伪造的完成文本。
	if res.Final != "reviewer wrote review.json" {
		t.Fatalf("Result.Final 应为真实最后 Done 步骤原文（不得伪造 completed 文本）: %q", res.Final)
	}
	if got := ag.callCount("analyst.analyst"); got != 1 {
		t.Fatalf("analyst fake 应恰好调用 1 次，实际 %d", got)
	}
	if got := ag.callCount("coder.coder"); got != 1 {
		t.Fatalf("coder fake 应恰好调用 1 次（真实提交 WP-1），实际 %d", got)
	}
	if got := ag.callCount("reviewer.reviewer"); got != 1 {
		t.Fatalf("reviewer fake 应恰好调用 1 次（自动审阅单分片），实际 %d", got)
	}
	if got := ag.totalCalls(); got != 3 {
		t.Fatalf("整个 awaiting 流程应只调用 Agent 3 次（analyst/coder/reviewer），实际 %d", got)
	}

	// 最关键：绝不提交 run.finish（确定性 ID 与任何后缀尝试都不存在）。
	p5AssertNoFinishCommands(t, env.dataRoot, res.RunID)

	// 只读持久事实：run 未 Finished、未 NeedsHuman、State=idle，真实 3 步（analyst/writer/review）。
	listing, lerr := workbench.ReadEngineSessions(env.dataRoot)
	if lerr != nil {
		t.Fatalf("ReadEngineSessions: %v", lerr)
	}
	if len(listing.Sessions) != 1 || len(listing.Sessions[0].Runs) != 1 {
		t.Fatalf("应恰有 1 会话/1 run: %+v", listing)
	}
	persisted := listing.Sessions[0].Runs[0]
	if persisted.ID != res.RunID || persisted.SessionID != res.SessionID {
		t.Fatalf("持久 run ID/session 与结果不一致: %+v vs %+v", persisted, res)
	}
	if persisted.Finished || persisted.NeedsHuman || persisted.State != "idle" || persisted.StepCount != 3 {
		t.Fatalf("持久 run 应为未 Finished/未 NeedsHuman/idle/3 步（awaiting-merge 保持可恢复）: %+v", persisted)
	}

	// 重开真实 EngineApp 检查 RunState 包事实：PkgPassed、ReviewPassed、PendingDigest/PendingCandidateSHA 真实
	// 非空，候选确实未合入 mission（手工 merge 卡仍待用户确认）；重开不得自动续跑 Agent。
	reopened, oerr := workbench.OpenEngineApp(context.Background(), opts)
	if oerr != nil {
		t.Fatalf("awaiting-merge 后应可重新 Open（锁释放、持久可恢复）: %v", oerr)
	}
	ep := reopened.Engine.Projection()
	run, ok := ep.Runs[res.RunID]
	if !ok {
		_ = reopened.Close()
		t.Fatalf("重开后应存在持久 run %s", res.RunID)
	}
	if run.Finished || run.NeedsHuman {
		_ = reopened.Close()
		t.Fatalf("重开后 run 应仍未 Finished/未 NeedsHuman: %+v", run)
	}
	if len(run.PackageOrder) != 1 || run.PackageOrder[0] != "WP-1" {
		_ = reopened.Close()
		t.Fatalf("重开后 PackageOrder 应含 WP-1: %v", run.PackageOrder)
	}
	pkg := run.Packages["WP-1"]
	if pkg == nil {
		_ = reopened.Close()
		t.Fatal("重开后应有真实持久包 WP-1")
	}
	if pkg.Status != engine.PkgPassed {
		_ = reopened.Close()
		t.Fatalf("WP-1 应为 PkgPassed（已审阅通过、manual 合并待人工确认），实际 status=%q reason=%q", pkg.Status, pkg.Reason)
	}
	if !pkg.AutoReview || !pkg.ReviewPassed {
		_ = reopened.Close()
		t.Fatalf("WP-1 应为 AutoReview=true 且 ReviewPassed=true: %+v", pkg)
	}
	if pkg.PendingDigest == "" || pkg.PendingCandidateSHA == "" || pkg.ApprovedSHA == "" {
		_ = reopened.Close()
		t.Fatalf("待人工合并登记应有真实 PendingDigest/PendingCandidateSHA/ApprovedSHA: %+v", pkg)
	}
	if pkg.PendingManualOnly {
		_ = reopened.Close()
		t.Fatalf("gated pass 的待合并登记不应标 PendingManualOnly（那是人工复核接管的另一路径）: %+v", pkg)
	}
	if pkg.PendingCandidateSHA != pkg.ApprovedSHA {
		_ = reopened.Close()
		t.Fatalf("PendingCandidateSHA 应与审阅通过的 ApprovedSHA 一致: %+v", pkg)
	}
	// 真实 Git：候选提交存在但尚未合入规范 mission 分支（awaiting-merge 语义 = 已审阅待人工合并）。
	if run.MissionRef == "" || run.MissionDir == "" || run.BaseOID == "" {
		_ = reopened.Close()
		t.Fatalf("规范 mission 上下文应已建立（MissionRef/MissionDir/BaseOID 非空）: ref=%q dir=%q base=%q", run.MissionRef, run.MissionDir, run.BaseOID)
	}
	if code := p7eGitExitCode(t, env.repo, "cat-file", "-e", pkg.PendingCandidateSHA+"^{commit}"); code != 0 {
		_ = reopened.Close()
		t.Fatalf("候选提交 %s 应存在于真实仓库（git cat-file exit=%d）", pkg.PendingCandidateSHA, code)
	}
	if code := p7eGitExitCode(t, env.repo, "merge-base", "--is-ancestor", pkg.PendingCandidateSHA, run.MissionRef); code == 0 {
		_ = reopened.Close()
		t.Fatalf("awaiting-merge 时候选 %s 不得已合入 mission %s", pkg.PendingCandidateSHA, run.MissionRef)
	} else if code != 1 {
		_ = reopened.Close()
		t.Fatalf("git merge-base --is-ancestor 意外退出码 %d（mission=%s candidate=%s）", code, run.MissionRef, pkg.PendingCandidateSHA)
	}
	if got := ag.totalCalls(); got != 3 {
		_ = reopened.Close()
		t.Fatalf("重开不得自动续跑 awaiting-merge 的 Agent（总计应仍为 3），实际 %d", got)
	}
	if cerr := reopened.Close(); cerr != nil {
		t.Fatalf("reopened.Close: %v", cerr)
	}
	appAcquireLockProbe(t, env.dataRoot)
}

// TestRunEngineTurnAutoMergeFinishesRun 是 work=auto 的生产入口闭环 E2E：真实 RunEngineTurn 经
// Backend session.start 写入 WorkMerge/FrozenRules.Merge=auto → analyst/coder/reviewer 三真实步骤 →
// ReviewGate 收齐通过由 Engine 自动合并入规范 mission 分支（非人工登记 pending）→ 全部包 published 后
// 既有等待循环提交 run.finish 并只读确认落盘 → Outcome=completed/Finished=true。默认 manual 的
// awaiting-merge 行为由既有测试继续覆盖。断言真实 Git 合并提交、mission 头、候选祖先、无人工 pending、
// 重开后合并模式/发布事实一致且不重跑 Agent、ledger 确有 cli-finish 且数据根锁已释放。
func TestRunEngineTurnAutoMergeFinishesRun(t *testing.T) {
	env := newAppTestEnv(t, "should not be used")
	ag := newP7eCLIAgent()
	opts := p5OptionsWithAgent(env, ag)
	opts.MissionRef = ""
	const prompt = "请先产出 spec.md 与 plan.json，再自动派发实现与审阅（work=auto 自动合并并完成）"
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	res, err := workbench.RunEngineTurn(ctx, workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst", Prompt: prompt, WorkMerge: "auto", App: opts,
	})
	if err != nil {
		t.Fatalf("work=auto 全流程应完成，err=%v res=%+v", err, res)
	}
	if ctx.Err() != nil {
		t.Fatalf("应在 deadline 前完成，ctx.Err=%v res=%+v", ctx.Err(), res)
	}
	if res == nil {
		t.Fatal("RunEngineTurn 未返回结果")
	}
	if res.Outcome != workbench.EngineRunCompleted || !res.Finished || res.NeedsHuman {
		t.Fatalf("work=auto 自动合并全部发布后应 completed/Finished/非 needs-human，实际 %+v", res)
	}
	if res.State != "finished" || res.Steps != 3 || res.PendingQuestions != 0 || len(res.AwaitingPackages) != 0 {
		t.Fatalf("completed 结果应有 3 步/finished/无等待包/pending：%+v", res)
	}
	if res.RunID == "" || res.SessionID == "" || res.Final != "reviewer wrote review.json" {
		t.Fatalf("completed 结果应带真实 run/session 与最后 Done 步骤原文: %+v", res)
	}
	if got := ag.callCount("analyst.analyst"); got != 1 {
		t.Fatalf("analyst fake 应恰好调用 1 次，实际 %d", got)
	}
	if got := ag.callCount("coder.coder"); got != 1 {
		t.Fatalf("coder fake 应恰好调用 1 次（真实提交 WP-1），实际 %d", got)
	}
	if got := ag.callCount("reviewer.reviewer"); got != 1 {
		t.Fatalf("reviewer fake 应恰好调用 1 次（自动审阅单分片），实际 %d", got)
	}
	if got := ag.totalCalls(); got != 3 {
		t.Fatalf("自动合并完成流程应只调用 Agent 3 次，实际 %d", got)
	}
	if _, ok := p5LedgerKeys(t, env.dataRoot)["cli-finish-"+res.RunID]; !ok {
		t.Fatalf("全部包自动合并发布后应真实提交确定性 cli-finish-%s 命令", res.RunID)
	}

	reopened, oerr := workbench.OpenEngineApp(context.Background(), opts)
	if oerr != nil {
		t.Fatalf("completed 后应可重新 Open（数据根锁已释放、状态已落盘）: %v", oerr)
	}
	ep := reopened.Engine.Projection()
	run, ok := ep.Runs[res.RunID]
	if !ok {
		_ = reopened.Close()
		t.Fatalf("重开后应存在持久 run %s", res.RunID)
	}
	sess, ok := ep.Sessions[res.SessionID]
	if !ok || !sess.Frozen {
		_ = reopened.Close()
		t.Fatalf("重开后应存在冻结会话 %s: %+v", res.SessionID, ep.Sessions)
	}
	if sess.Merge != "auto" || sess.FrozenRules.Merge != "auto" {
		_ = reopened.Close()
		t.Fatalf("冻结会话应保留 WorkMerge/FrozenRules.Merge=auto，实际 sess=%q rules=%q", sess.Merge, sess.FrozenRules.Merge)
	}
	if !run.Finished || run.NeedsHuman || run.State != "finished" || run.Merge != "auto" {
		_ = reopened.Close()
		t.Fatalf("重开后持久 run 应为 finished/非 needs-human/merge=auto: %+v", run)
	}
	if len(run.PackageOrder) != 1 || run.PackageOrder[0] != "WP-1" {
		_ = reopened.Close()
		t.Fatalf("重开后 PackageOrder 应含 WP-1: %v", run.PackageOrder)
	}
	pkg := run.Packages["WP-1"]
	if pkg == nil {
		_ = reopened.Close()
		t.Fatal("重开后应有真实持久包 WP-1")
	}
	if pkg.Status != engine.PkgPublished || !pkg.AutoReview || !pkg.ReviewPassed || pkg.ReworkRounds != 0 || pkg.CodeVersion != 1 {
		_ = reopened.Close()
		t.Fatalf("WP-1 应自动审阅通过且已 published（无 rework）：%+v", pkg)
	}
	if pkg.ApprovedSHA == "" || pkg.MergeCommit == "" || pkg.MergeCommit == pkg.ApprovedSHA {
		_ = reopened.Close()
		t.Fatalf("自动合并应有独立真实 merge commit 与批准候选 SHA：%+v", pkg)
	}
	if pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" {
		_ = reopened.Close()
		t.Fatalf("work=auto 不应登记人工待验收 pending（那是 manual 路径）：%+v", pkg)
	}
	if run.MissionRef == "" || run.MissionDir == "" || run.BaseOID == "" || run.BaseOID == pkg.MergeCommit {
		_ = reopened.Close()
		t.Fatalf("自动合并应建立规范 mission 上下文且产生新提交: ref=%q dir=%q base=%q merge=%q", run.MissionRef, run.MissionDir, run.BaseOID, pkg.MergeCommit)
	}
	if code := p7eGitExitCode(t, env.repo, "cat-file", "-e", pkg.ApprovedSHA+"^{commit}"); code != 0 {
		_ = reopened.Close()
		t.Fatalf("批准候选 %s 应存在于真实仓库（git cat-file exit=%d）", pkg.ApprovedSHA, code)
	}
	if code := p7eGitExitCode(t, env.repo, "merge-base", "--is-ancestor", pkg.ApprovedSHA, run.MissionRef); code != 0 {
		_ = reopened.Close()
		t.Fatalf("批准候选 %s 应已合入 mission %s（git merge-base exit=%d）", pkg.ApprovedSHA, run.MissionRef, code)
	}
	missionHead := p7eGitOut(t, env.repo, "rev-parse", run.MissionRef)
	if missionHead != pkg.MergeCommit {
		_ = reopened.Close()
		t.Fatalf("mission 头应等于持久 MergeCommit：head=%q merge=%q", missionHead, pkg.MergeCommit)
	}
	parents := strings.Fields(p7eGitOut(t, env.repo, "rev-list", "--parents", "-n", "1", pkg.MergeCommit))
	if len(parents) != 3 || parents[0] != pkg.MergeCommit {
		_ = reopened.Close()
		t.Fatalf("自动合并提交应为含 base+候选两父的真实 merge commit，rev-list=%v", parents)
	}
	if got := ag.totalCalls(); got != 3 {
		_ = reopened.Close()
		t.Fatalf("重开/读取完成事实不得重跑 Agent（总计应仍为 3），实际 %d", got)
	}
	if cerr := reopened.Close(); cerr != nil {
		t.Fatalf("reopened.Close: %v", cerr)
	}
	appAcquireLockProbe(t, env.dataRoot)
}

// TestRunEngineTurnRejectsInvalidWorkMergeBeforeOpen 覆盖 work 模式在打开 Engine 前 fail closed：
// 非 auto/manual 值返回错误且不返回结果、不创建数据根目录、不获取锁/不启动 Agent。
func TestRunEngineTurnRejectsInvalidWorkMergeBeforeOpen(t *testing.T) {
	missingRoot := filepath.Join(t.TempDir(), "not-opened")
	for _, raw := range []string{"bogus", "AUTO", " auto", "manual ", "auto,main=manual"} {
		res, err := workbench.RunEngineTurn(context.Background(), workbench.EngineRunRequest{
			Dir: "unused-repo", Role: "analyst", Prompt: "unused", WorkMerge: raw,
			App: workbench.EngineAppOptions{DataRoot: missingRoot},
		})
		if err == nil || !strings.Contains(err.Error(), "非法 work 合并模式") || !strings.Contains(err.Error(), "auto 或 manual") {
			t.Fatalf("WorkMerge=%q 应被拒绝并说明可选值，err=%v res=%+v", raw, err, res)
		}
		if res != nil {
			t.Fatalf("WorkMerge=%q 拒绝时不得返回结果: %+v", raw, res)
		}
	}
	if _, statErr := os.Stat(missingRoot); !os.IsNotExist(statErr) {
		t.Fatalf("非法 WorkMerge 必须在 OpenEngineApp 前拒绝，不得创建数据根目录（stat err=%v）", statErr)
	}
}

// p7eFindInitialStep 按真实 StepOrder 找到指定工作包的 initial 步骤（找不到返回 nil）。
func p7eFindInitialStep(run engine.RunState, pkgID string) *engine.Step {
	for _, stepID := range run.StepOrder {
		s := run.Steps[stepID]
		if s != nil && s.WorkPackageID == pkgID && s.Kind == engine.StepKindInitial {
			return s
		}
	}
	return nil
}

// TestRunEngineTurnAwaitingMergeMultiPackageDependsChain 是 P7e-2 修订的真实多包依赖链回归：
// 真实 RunEngineTurn + 真实 Engine/Backend/git + Fake Agent，默认内置单 coder 承接两包
// WP-1→WP-2 depends 链（assignee 均留空）。WP-1 审阅 pass 成 PkgPassed 待人工合并后，WP-2 的 initial step
// 仍 StepQueued（等待依赖包 WP-1 published），PackageState 仍 PkgRunning —— 这不是活跃运行，不得当作在飞把
// awaiting-merge 拖到 ctx deadline，也不得让取消路径取消该 queued 下游步骤。
// 使用 30s deadline：旧逻辑会把 queued 当在飞、一直等到超时（并取消 WP-2），修后应在 ~8–12s 内返回。
func TestRunEngineTurnAwaitingMergeMultiPackageDependsChain(t *testing.T) {
	env := newAppTestEnv(t, "should not be used")
	ag := newP7eCLIMultiAgent()
	opts := p5OptionsWithAgent(env, ag)
	opts.MissionRef = ""
	// 捕获真实的已发布投影（Engine 在 scheduleAfterChange 之后 rebuildProjection 并回调 OnProjection）：
	// awaiting 判定时刻 WP-2 initial 仍 queued、未请求取消、Reason 是真实依赖包等待原因（不是审阅互斥旧原因）。
	var obsMu sync.Mutex
	var obsFound, obsCancel bool
	var obsStatus, obsReason string
	opts.OnProjection = func(p engine.Projection) {
		for _, r := range p.Runs {
			s := p7eFindInitialStep(r, "WP-2")
			pkg := r.Packages["WP-1"]
			if s == nil || s.Status != engine.StepQueued || s.CancelRequested || !strings.Contains(s.Reason, "依赖包 WP-1 尚未") ||
				pkg == nil || pkg.Status != engine.PkgPassed {
				continue
			}
			obsMu.Lock()
			obsFound, obsCancel, obsStatus, obsReason = true, s.CancelRequested, s.Status, s.Reason
			obsMu.Unlock()
			return
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := workbench.RunEngineTurn(ctx, workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst",
		Prompt: "请先产出 spec.md 与两包 depends 链 plan.json，再自动派发实现与审阅（P7e-2 多包 awaiting-merge）",
		App:    opts,
	})
	if err != nil {
		t.Fatalf("多包 depends 链 awaiting-merge 是已确立等待态，不应返回错误（更不得是 timeout）: err=%v res=%+v", err, res)
	}
	if ctx.Err() != nil {
		t.Fatalf("应在 30s deadline 前返回 awaiting-merge（旧逻辑会等超时并取消 WP-2）: ctx.Err=%v res=%+v", ctx.Err(), res)
	}
	if res == nil {
		t.Fatal("RunEngineTurn 未返回结果")
	}
	if res.Outcome != workbench.EngineRunAwaitingMerge {
		t.Fatalf("Outcome = %q, want awaiting-merge（不得为 completed/needs-human/timeout/cancelled；res=%+v）", res.Outcome, res)
	}
	if res.Finished || res.NeedsHuman || res.PendingQuestions != 0 {
		t.Fatalf("多包 awaiting-merge 结果应为未 Finished/未 NeedsHuman/无 pending questions: %+v", res)
	}
	if res.RunID == "" || res.SessionID == "" {
		t.Fatalf("awaiting-merge 结果应含真实 run/session: %+v", res)
	}
	wantPkgs := []workbench.EngineRunPackage{
		{ID: "WP-1", Status: engine.PkgPassed},
		{ID: "WP-2", Status: engine.PkgRunning},
	}
	if len(res.AwaitingPackages) != len(wantPkgs) {
		t.Fatalf("AwaitingPackages 应按 PackageOrder 列出两个真实未发布包 %+v，实际 %+v", wantPkgs, res.AwaitingPackages)
	}
	for i, want := range wantPkgs {
		if res.AwaitingPackages[i] != want {
			t.Fatalf("AwaitingPackages[%d] = %+v, want %+v（WP-2 PackageState 仍 running，即使 initial step queued）", i, res.AwaitingPackages[i], want)
		}
	}
	if res.Final != "reviewer wrote review.json" {
		t.Fatalf("Result.Final 应为真实最后 Done 步骤（WP-1 reviewer）原文，不得伪造: %q", res.Final)
	}
	if got := ag.callCount("analyst.analyst"); got != 1 {
		t.Fatalf("analyst fake 应恰好调用 1 次，实际 %d", got)
	}
	if got := ag.callCount("coder.coder"); got != 1 {
		t.Fatalf("默认单 coder 只应执行 WP-1 写者一次（WP-2 仍依赖排队、无 WP-2 writer），实际 %d", got)
	}
	if got := ag.callCount("reviewer.reviewer"); got != 1 {
		t.Fatalf("reviewer fake 应恰好调用 1 次（仅 WP-1 自动审阅），实际 %d", got)
	}
	if got := ag.totalCalls(); got != 3 {
		t.Fatalf("整个多包 awaiting 流程只应调用 Agent 3 次（analyst+WP-1 writer+WP-1 reviewer），实际 %d", got)
	}
	obsMu.Lock()
	foundObs, cancelObs, statusObs, reasonObs := obsFound, obsCancel, obsStatus, obsReason
	obsMu.Unlock()
	if !foundObs {
		t.Fatal("OnProjection 未在 awaiting 判定前观察到真实投影：WP-2 initial StepQueued / CancelRequested=false / Reason 含依赖包 WP-1 尚未")
	}
	if statusObs != engine.StepQueued || cancelObs {
		t.Fatalf("已发布投影中 WP-2 initial 应 StepQueued 且未请求取消: status=%q cancelRequested=%v reason=%q", statusObs, cancelObs, reasonObs)
	}
	if !strings.Contains(reasonObs, "依赖包 WP-1 尚未") {
		t.Fatalf("已发布投影中 WP-2 queued 原因应为真实依赖等待原因（含依赖包 WP-1 尚未），实际 %q", reasonObs)
	}
	p5AssertNoFinishCommands(t, env.dataRoot, res.RunID)

	// 只读持久事实：run 未 Finished/未 NeedsHuman，真实 4 步（analyst/WP-1 writer/WP-1 review/WP-2 initial）。
	listing, lerr := workbench.ReadEngineSessions(env.dataRoot)
	if lerr != nil {
		t.Fatalf("ReadEngineSessions: %v", lerr)
	}
	if len(listing.Sessions) != 1 || len(listing.Sessions[0].Runs) != 1 {
		t.Fatalf("应恰有 1 会话/1 run: %+v", listing)
	}
	persisted := listing.Sessions[0].Runs[0]
	if persisted.ID != res.RunID || persisted.SessionID != res.SessionID {
		t.Fatalf("持久 run ID/session 与结果不一致: %+v vs %+v", persisted, res)
	}
	if persisted.Finished || persisted.NeedsHuman || persisted.StepCount != 4 {
		t.Fatalf("持久 run 应为未 Finished/未 NeedsHuman/4 步（awaiting-merge 保持可恢复、WP-2 仍 queued）: %+v", persisted)
	}

	// 重开前直接只读 engine-state.json 核实持久事实：run 未 Finished/未 NeedsHuman；WP-1 仍 PkgPassed 且有
	// pending 登记；WP-2 PackageState 仍 PkgRunning、其 initial 步骤仍 StepQueued、CancelRequested=false、
	// Reason 是真实依赖等待原因。重开后干净 awaiting run 的未启动依赖 initial 应保持 queued（见下）；
	// 先在此核实重开前的磁盘事实。
	stateRaw, rerr := os.ReadFile(filepath.Join(env.dataRoot, "runs", res.RunID, "engine-state.json"))
	if rerr != nil {
		t.Fatalf("读取持久 engine-state.json 失败: %v", rerr)
	}
	var statePayload struct {
		Run *engine.RunState `json:"run"`
	}
	if jerr := json.Unmarshal(stateRaw, &statePayload); jerr != nil {
		t.Fatalf("解析持久 engine-state.json 失败: %v", jerr)
	}
	diskRun := statePayload.Run
	if diskRun == nil || diskRun.ID != res.RunID {
		t.Fatalf("持久 engine-state.json 缺少匹配 run %s: %+v", res.RunID, diskRun)
	}
	if diskRun.Finished || diskRun.NeedsHuman {
		t.Fatalf("重开前持久 run 应未 Finished/未 NeedsHuman: %+v", diskRun)
	}
	if len(diskRun.Steps) != 4 || len(diskRun.StepOrder) != 4 {
		t.Fatalf("重开前持久 run 应恰有 4 步（无 WP-2 writer）: steps=%d order=%v", len(diskRun.Steps), diskRun.StepOrder)
	}
	diskPkg1 := diskRun.Packages["WP-1"]
	diskPkg2 := diskRun.Packages["WP-2"]
	if diskPkg1 == nil || diskPkg1.Status != engine.PkgPassed || !diskPkg1.AutoReview || !diskPkg1.ReviewPassed ||
		diskPkg1.PendingDigest == "" || diskPkg1.PendingCandidateSHA == "" || diskPkg1.ApprovedSHA == "" {
		t.Fatalf("重开前持久 WP-1 应为已审阅通过待人工合并（PkgPassed/AutoReview/ReviewPassed/pending 真）: %+v", diskPkg1)
	}
	if diskPkg2 == nil || diskPkg2.Status != engine.PkgRunning {
		t.Fatalf("重开前持久 WP-2 PackageState 应仍为 PkgRunning: %+v", diskPkg2)
	}
	diskWP2Step := p7eFindInitialStep(*diskRun, "WP-2")
	if diskWP2Step == nil {
		t.Fatalf("重开前持久 run 应有 WP-2 initial 步骤: StepOrder=%v", diskRun.StepOrder)
	}
	if diskWP2Step.Status != engine.StepQueued {
		t.Fatalf("重开前持久 WP-2 initial 步骤应仍 StepQueued（不得被 awaiting 取消），实际 status=%q cancelRequested=%v reason=%q",
			diskWP2Step.Status, diskWP2Step.CancelRequested, diskWP2Step.Reason)
	}
	if diskWP2Step.CancelRequested {
		t.Fatalf("持久 WP-2 queued 步骤不得带 CancelRequested: %+v", diskWP2Step)
	}
	// engine delivery 先 persistRun 再 scheduleAfterChange，因此磁盘 Reason 可能仍是上一条真实调度原因
	// （WP-1 审阅步骤在飞时的同 worktree 审阅互斥）；等待依赖原因已由上面的已发布投影（OnProjection）核实。
	if diskWP2Step.Reason == "" {
		t.Fatalf("持久 WP-2 queued 步骤应带真实调度原因（非空），实际空")
	}

	// 重开真实 EngineApp：WP-1 仍是已审阅通过待人工合并（pending 真）；OpenEngineApp 的
	// DisableAutoResumeQueued=true 对“干净 awaiting run 中全部 queued 都是从未启动、等待未发布依赖的
	// initial 工作包步骤”保留 queued（选择性恢复，见 engine.canPreserveQueuedForRestart），但重开本身绝不
	// 自动执行 WP-2、绝不把 run 标 Finished、也绝不取消该步骤；Agent 仍只调用 3 次（无 WP-2 writer）。
	// 后续由用户显式合并 WP-1 后调度器才放行 WP-2（完整重开→合并→下游执行由
	// TestReopenAwaitingMergeResumesDownstreamAfterManualMerge 覆盖）。
	reopened, oerr := workbench.OpenEngineApp(context.Background(), opts)
	if oerr != nil {
		t.Fatalf("多包 awaiting-merge 后应可重新 Open（锁释放、持久可恢复）: %v", oerr)
	}
	ep := reopened.Engine.Projection()
	run, ok := ep.Runs[res.RunID]
	if !ok {
		_ = reopened.Close()
		t.Fatalf("重开后应存在持久 run %s", res.RunID)
	}
	if run.Finished {
		_ = reopened.Close()
		t.Fatalf("重开后 run 绝不得 Finished: %+v", run)
	}
	if len(run.PackageOrder) != 2 || run.PackageOrder[0] != "WP-1" || run.PackageOrder[1] != "WP-2" {
		_ = reopened.Close()
		t.Fatalf("重开后 PackageOrder 应为 [WP-1 WP-2]: %v", run.PackageOrder)
	}
	if got := len(run.Steps); got != 4 {
		_ = reopened.Close()
		t.Fatalf("重开后应恰有 4 个真实步骤（无 WP-2 writer 被派发）: %d", got)
	}
	pkg1 := run.Packages["WP-1"]
	pkg2 := run.Packages["WP-2"]
	if pkg1 == nil || pkg2 == nil {
		_ = reopened.Close()
		t.Fatalf("重开后应存在真实持久包 WP-1/WP-2: WP-1=%+v WP-2=%+v", pkg1, pkg2)
	}
	if pkg1.Status != engine.PkgPassed || !pkg1.AutoReview || !pkg1.ReviewPassed {
		_ = reopened.Close()
		t.Fatalf("WP-1 应为 PkgPassed/AutoReview/ReviewPassed（等待人工合并）: %+v", pkg1)
	}
	if pkg1.PendingDigest == "" || pkg1.PendingCandidateSHA == "" || pkg1.ApprovedSHA == "" {
		_ = reopened.Close()
		t.Fatalf("WP-1 待人工合并登记应有真实 PendingDigest/PendingCandidateSHA/ApprovedSHA: %+v", pkg1)
	}
	wp2Step := p7eFindInitialStep(run, "WP-2")
	if wp2Step == nil {
		_ = reopened.Close()
		t.Fatalf("重开后应有 WP-2 initial 步骤: StepOrder=%v", run.StepOrder)
	}
	if wp2Step.CancelRequested {
		_ = reopened.Close()
		t.Fatalf("awaiting-merge 不得请求取消依赖排队的 WP-2 步骤: %+v", wp2Step)
	}
	if wp2Step.Status != engine.StepQueued {
		_ = reopened.Close()
		t.Fatalf("重开后干净 awaiting run 的 WP-2 未启动依赖 initial 应选择性保持 queued（不得转 interrupted/running/done/cancelled），实际 status=%q cancelRequested=%v reason=%q",
			wp2Step.Status, wp2Step.CancelRequested, wp2Step.Reason)
	}
	if run.NeedsHuman {
		_ = reopened.Close()
		t.Fatalf("重开后按窄豁免保留 WP-2 queued 的 awaiting run 不应标 needs-human: state=%q reason=%q", run.State, run.Reason)
	}
	if pkg2.Status != engine.PkgRunning {
		_ = reopened.Close()
		t.Fatalf("重开后 WP-2 仍 queued 时 PackageState 应仍为 PkgRunning，实际 status=%q reason=%q", pkg2.Status, pkg2.Reason)
	}
	p5AssertNoFinishCommands(t, env.dataRoot, res.RunID)
	if got := ag.totalCalls(); got != 3 {
		_ = reopened.Close()
		t.Fatalf("重开不得自动续跑多包 awaiting-merge 的 Agent（总计应仍为 3），实际 %d", got)
	}
	if cerr := reopened.Close(); cerr != nil {
		t.Fatalf("reopened.Close: %v", cerr)
	}
	appAcquireLockProbe(t, env.dataRoot)
}

// TestRunEngineTurnAwaitingMergePrecedesContextCancel 覆盖 P7e-2 的优先级/取消语义：
// 在「包已审阅通过 PkgPassed、无在飞步骤、无 pending questions、run 未 Finished」的投影上取消 ctx
// （OnProjection 观察者先于内部 notify 执行）。此时已能从真实状态判定 awaiting-merge：必须按等待态返回
// （error nil、Outcome=awaiting-merge），不得因 ctx 已结束而改报 timeout/cancelled 或提交 run.finish；
// 真实未发布包与持久未 Finished 仍成立。仅当无法判定 awaiting（例如仍有在飞步骤）时才走既有取消路径。
func TestRunEngineTurnAwaitingMergePrecedesContextCancel(t *testing.T) {
	env := newAppTestEnv(t, "should not be used")
	ag := newP7eCLIAgent()
	opts := p5OptionsWithAgent(env, ag)
	opts.MissionRef = ""

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var triggered atomic.Bool
	opts.OnProjection = func(p engine.Projection) {
		for _, r := range p.Runs {
			if r.Finished || r.NeedsHuman || len(r.Packages) == 0 {
				continue
			}
			unsettled := false
			for _, s := range r.Steps {
				if s == nil {
					continue
				}
				if s.Status == engine.StepQueued || s.Status == engine.StepRunning || s.Status == engine.StepCancelling {
					unsettled = true
				}
			}
			for _, q := range r.Questions {
				if q.Status == "pending" {
					unsettled = true
				}
			}
			if unsettled {
				continue
			}
			passed := false
			for _, pkg := range r.Packages {
				if pkg != nil && pkg.Status == engine.PkgPassed {
					passed = true
				}
			}
			if !passed {
				continue
			}
			// 投影已是「PkgPassed + 无在飞 + 无 pending」：取消 ctx，等待者必须在 cancel 路径之前识别 awaiting。
			if triggered.CompareAndSwap(false, true) {
				cancel()
			}
			return
		}
	}

	res, err := workbench.RunEngineTurn(ctx, workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst", Prompt: "审阅通过待合并时取消 ctx（仍应 awaiting-merge）", App: opts,
	})
	if !triggered.Load() {
		t.Fatal("测试前提未成立：未在 PkgPassed/无在飞/无 pending 的真实投影上触发 ctx 取消")
	}
	if err != nil {
		t.Fatalf("ctx 已结束但真实状态已可判定 awaiting-merge 时应返回等待态（error nil），实际 err=%v res=%+v", err, res)
	}
	if res == nil {
		t.Fatal("RunEngineTurn 未返回结果")
	}
	if res.Outcome != workbench.EngineRunAwaitingMerge {
		t.Fatalf("Outcome = %q, want awaiting-merge（等待态优先于 ctx 取消；不得误报 cancelled/timeout）", res.Outcome)
	}
	if res.Finished || res.NeedsHuman || res.State != "idle" || res.PendingQuestions != 0 {
		t.Fatalf("awaiting-merge 结果事实应保持真实未完成/idle/无 pending: %+v", res)
	}
	if len(res.AwaitingPackages) != 1 || res.AwaitingPackages[0].ID != "WP-1" || res.AwaitingPackages[0].Status != engine.PkgPassed {
		t.Fatalf("应列出真实未发布包 WP-1[passed]: %+v", res.AwaitingPackages)
	}
	if got := ag.totalCalls(); got != 3 {
		t.Fatalf("Agent 应恰好调用 3 次（analyst/coder/reviewer），实际 %d", got)
	}
	p5AssertNoFinishCommands(t, env.dataRoot, res.RunID)

	listing, lerr := workbench.ReadEngineSessions(env.dataRoot)
	if lerr != nil {
		t.Fatalf("ReadEngineSessions: %v", lerr)
	}
	if len(listing.Sessions) != 1 || len(listing.Sessions[0].Runs) != 1 || listing.Sessions[0].Runs[0].Finished {
		t.Fatalf("ctx 取消于 awaiting 时 run 仍不得 Finished: %+v", listing)
	}
	appAcquireLockProbe(t, env.dataRoot)
}
