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
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/store"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

const waitStepTimeout = 10 * time.Second

func gitTry(dir string, args ...string) error {
	base := []string{
		"--literal-pathspecs",
		"-c", "core.hooksPath=" + filepath.Join(os.TempDir(), "coagents-no-hooks"),
		"-c", "gc.auto=0",
		"-c", "user.name=workbench-test",
		"-c", "user.email=workbench@local",
		"-C", dir,
	}
	cmd := exec.Command("git", append(base, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %v: %w (%s)", args, err, string(out))
	}
	return nil
}

func initTestRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := t.TempDir()
	if err := gitTry(repo, "init", "-b", "main"); err != nil {
		t.Fatalf("初始化临时 Git 仓库失败: %v", err)
	}
	// 空初始提交即可让真实 Engine 的 Git 基点查询成立；P1a 不验证提交内容，减少外部 git 进程开销。
	if err := gitTry(repo, "commit", "--allow-empty", "-m", "init"); err != nil {
		t.Fatalf("创建初始提交失败: %v", err)
	}
	return repo
}

// testRules 返回含多角色成员（两个 coder、reviewer、analyst）的冻结规则；
// coder.c1 显式选中 fixture-model，其余成员跟随默认，用于验证 Model 只按真实选择映射。
func testRules() agent.FrozenRules {
	return agent.FrozenRules{
		ID: "fr-workbench", Merge: "work=manual,main=manual",
		Roles: []agent.FrozenRole{
			{RoleID: "coder", Member: "coder.c1", AgentID: "fixture", Prompt: "写码规则", Sandbox: "workspace-write", Approval: "never", Model: agent.ModelChoice{Mode: "pick", InstanceID: "fixture-inst", Selected: "fixture-model"}},
			{RoleID: "coder", Member: "coder.c2", AgentID: "fixture", Prompt: "写码规则2", Sandbox: "workspace-write", Approval: "never", Model: agent.ModelChoice{Mode: "follow", InstanceID: "fixture-inst"}},
			{RoleID: "reviewer", Member: "reviewer.r1", AgentID: "fixture", Prompt: "审核规则", Sandbox: "read-only", Approval: "never", Model: agent.ModelChoice{Mode: "follow", InstanceID: "fixture-inst"}},
			{RoleID: "analyst", Member: "analyst.a1", AgentID: "fixture", Prompt: "分析规则", Sandbox: "read-only", Approval: "never", Model: agent.ModelChoice{Mode: "follow", InstanceID: "fixture-inst"}},
		},
	}
}

func testBindings(repo string) []agent.SessionBinding {
	return []agent.SessionBinding{
		{Member: "coder.c1", AgentID: "fixture", Driver: "fixture-driver", SessionID: "backend-c1", Cwd: repo, ModelChoice: agent.ModelChoice{Mode: "pick", InstanceID: "fixture-inst", Selected: "fixture-model"}},
		{Member: "coder.c2", AgentID: "fixture", Driver: "fixture-driver", SessionID: "backend-c2", Cwd: repo, ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "fixture-inst"}},
		{Member: "reviewer.r1", AgentID: "fixture", Driver: "fixture-driver", SessionID: "backend-r1", Cwd: repo, ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "fixture-inst"}},
		{Member: "analyst.a1", AgentID: "fixture", Driver: "fixture-driver", SessionID: "backend-a1", Cwd: repo, ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "fixture-inst"}},
	}
}

// scriptedRunner 是纯本地脚本化 Runner：把 spec.Owns[0] 写进成员 worktree，并回报送达与写入观察，
// 返回确定的终态观察；不调用真实模型、CLI 或网络。P1a 只验证只读投影/详情，不涉及审查、合并与发布，
// 因此脚本步骤不做额外 git commit（保留真实临时 Git 仓库供 Engine 的 mission/worktree 初始化），
// 以减少外部 git 进程抖动。hits 记录 Runner 被调用次数供只读测试比对。
func scriptedRunner(hits *atomic.Int64) engine.Runner {
	return engine.RunnerFunc(func(_ context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		if hits != nil {
			hits.Add(1)
		}
		if len(spec.Owns) == 0 {
			err := errors.New("fixture runner: step owns 为空")
			return engine.StepResult{Err: err}, err
		}
		emit(engine.StepEvent{Kind: engine.EvDelivered, Delivered: true, SessionID: "sess-" + string(spec.MemberID), Cwd: spec.Cwd})
		rel := strings.TrimPrefix(spec.Owns[0], "./")
		full := filepath.Join(spec.Cwd, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return engine.StepResult{Err: err}, err
		}
		if err := os.WriteFile(full, []byte("fixture write for "+spec.WorkPackageID+"\n"), 0o644); err != nil {
			return engine.StepResult{Err: err}, err
		}
		emit(engine.StepEvent{Kind: engine.EvWriteObserved, WriteState: engine.WriteWritten})
		return engine.StepResult{
			SessionID: "sess-" + string(spec.MemberID), Final: "done " + spec.WorkPackageID,
			ExitCode: 0, Delivered: true, WriteState: engine.WriteWritten,
		}, nil
	})
}

// gatedScriptedRunner 在调用脚本化 Runner 前阻塞，直到 release 关闭或 ctx 被 Engine 取消，
// 用于观察运行中/取消中的真实投影（响应取消，返回 ctx 错误，不产生停止证明）。
func gatedScriptedRunner(hits *atomic.Int64, started chan<- struct{}, release <-chan struct{}) engine.Runner {
	base := scriptedRunner(hits)
	return engine.RunnerFunc(func(ctx context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
			err := ctx.Err()
			return engine.StepResult{Err: err, WriteState: engine.WriteUnknown}, err
		}
		return base.Run(ctx, spec, emit)
	})
}

// blockingScriptedRunner 阻塞在 release 上且不响应 ctx 取消，用于观察步骤停留在 StepRunning/
// StepCancelling 期间（同成员后续 queued 步骤、取消中的详情/状态映射）的真实投影，
// 而不让取消立即把步骤推进到终态。
func blockingScriptedRunner(hits *atomic.Int64, started chan<- struct{}, release <-chan struct{}) engine.Runner {
	base := scriptedRunner(hits)
	return engine.RunnerFunc(func(ctx context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return base.Run(ctx, spec, emit)
	})
}

// failingScriptedRunner 对指定工作包返回确定失败（不写文件、不 emit 成功事件），其余工作包仍走脚本化成功路径；
// 用于经真实 Engine 命令得到 needs-human 运行事实。
func failingScriptedRunner(hits *atomic.Int64, failPkgID string) engine.Runner {
	base := scriptedRunner(hits)
	return engine.RunnerFunc(func(ctx context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		if spec.WorkPackageID == failPkgID {
			if hits != nil {
				hits.Add(1)
			}
			err := errors.New("fixture runner: 脚本步骤故意失败")
			return engine.StepResult{Err: err, ErrKind: "fixture-failure", ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		return base.Run(ctx, spec, emit)
	})
}

type fixture struct {
	t          *testing.T
	repo       string
	storeRoot  string
	st         *store.Store
	eng        *engine.Engine
	backend    *workbench.Backend
	sessionID  string
	runID      string
	missionRef string
	runnerHits *atomic.Int64
	modelHits  *atomic.Int64
	publishes  *atomic.Int64
	modelProbe func(prompt string) (string, error)
}

func newFixture(t *testing.T) *fixture {
	hits := &atomic.Int64{}
	return newFixtureWithRunner(t, hits, scriptedRunner(hits))
}

func newFixtureWithRunner(t *testing.T, hits *atomic.Int64, runner engine.Runner) *fixture {
	t.Helper()
	f := &fixture{
		t: t, sessionID: "sess-workbench", runID: "run-workbench-1",
		// 多数单测显式走 Engine 的非规范 MissionRef 分支（跳过 mission 分支/工作树创建，不是默认流程）；
		// 规范 MissionRef 的默认流程由 TestBackendProjectionSmokeWithCanonicalMissionWorktree 单独覆盖。
		missionRef: "refs/heads/main",
		runnerHits: hits, modelHits: &atomic.Int64{}, publishes: &atomic.Int64{},
	}
	f.repo = initTestRepo(t)
	f.storeRoot = t.TempDir()
	st, err := store.Open(f.storeRoot)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f.st = st
	// WithPublisher 计数真实 Engine loop 的投影发布回调；只读详情/投影读取期间应保持不变。
	eng, err := engine.New(st, runner, engine.WithPublisher(func(engine.Projection) { f.publishes.Add(1) }))
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	f.eng = eng
	// 所有夹具都把可选模型探针经 WithDetailOptions 注入 Backend 的 DetailReader 选项；
	// 正常读取路径不应调用它。modelProbe 单独保存供测试做“计数探针机制自检”。
	f.modelProbe = func(string) (string, error) {
		f.modelHits.Add(1)
		return "", errors.New("只读适配不应调用模型")
	}
	backend, err := workbench.New(eng, f.storeRoot, workbench.WithDetailOptions(engine.DetailWithModelCaller(f.modelProbe)))
	if err != nil {
		t.Fatalf("workbench.New: %v", err)
	}
	f.backend = backend
	return f
}

func (f *fixture) start() {
	f.t.Helper()
	f.startSession(f.sessionID, f.runID, testRules(), testBindings(f.repo))
}

func (f *fixture) startSession(sessionID, runID string, rules agent.FrozenRules, bindings []agent.SessionBinding) {
	f.t.Helper()
	res, err := f.eng.StartSession(sessionID, engine.StartSessionPayload{
		RunID: runID, Dir: f.repo, Cwd: f.repo, Repo: f.repo, DefaultRole: "coder",
		// MissionRef 默认是显式非规范引用 "refs/heads/main"：这是 Engine initRunMission 明示的
		// “非规范显式引用”分支，只做 Git 基点查询，不创建 mission 分支/worktree，不是默认规范流程。
		// 多数 P1a 单测只读投影/详情、不涉及发布/合并，用该分支减少无关 git worktree 开销；
		// 规范 MissionRef 的默认流程（真实创建 mission 分支/工作树）另由冒烟测试覆盖。
		MissionRef: f.missionRef,
		GroupName:  "group-" + sessionID, WorkMerge: "manual", MaxRounds: 3,
		FrozenRules: rules, Bindings: bindings,
	})
	if err != nil || !res.Accepted || res.RunID != runID || res.SessionID != sessionID {
		f.t.Fatalf("StartSession(%s) 失败: res=%+v err=%v", sessionID, res, err)
	}
}

func (f *fixture) submitPackageBatch(runID, cmdID string, pkgs []agent.WorkPackage) []string {
	f.t.Helper()
	payload, err := json.Marshal(engine.SubmitPackagesPayload{RunID: runID, Packages: pkgs})
	if err != nil {
		f.t.Fatal(err)
	}
	res, err := f.eng.Submit(engine.Command{ID: cmdID, RunID: runID, Kind: engine.CmdSubmitPackages, Payload: payload})
	if err != nil || !res.Accepted || len(res.StepIDs) != len(pkgs) {
		f.t.Fatalf("提交工作包批（%s）失败: res=%+v err=%v", cmdID, res, err)
	}
	return res.StepIDs
}

func (f *fixture) submitPackage(pkgID, assignee, owns, cmdID string) string {
	f.t.Helper()
	ids := f.submitPackageBatch(f.runID, cmdID, []agent.WorkPackage{{
		ID: pkgID, Goal: "实现 " + pkgID, Owns: []string{owns}, ACs: []string{"AC-1"}, Assignee: assignee,
	}})
	return ids[0]
}

// submitStep 通过真实 CmdSubmitStep 在指定 run 上提交一个显式 StepID 的步骤；
// 用于跨 run 同名 StepID 隔离测试等需要控制 StepID 的场景。
func (f *fixture) submitStep(runID, sessionID, stepID, memberID, owns, prompt, cmdID string) string {
	f.t.Helper()
	payload, err := json.Marshal(engine.SubmitStepPayload{
		RunID: runID, StepID: stepID, MemberID: agent.MemberID(memberID), Prompt: prompt, Owns: []string{owns},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	res, err := f.eng.Submit(engine.Command{
		ID: cmdID, RunID: runID, SessionID: sessionID, MemberID: agent.MemberID(memberID),
		Kind: engine.CmdSubmitStep, Payload: payload,
	})
	if err != nil || !res.Accepted || res.StepID != stepID {
		f.t.Fatalf("提交步骤 %s 失败: res=%+v err=%v", stepID, res, err)
	}
	return stepID
}

func (f *fixture) completeTwoPackages() (stepC1, stepC2 string) {
	f.t.Helper()
	stepC1 = f.submitPackage("WP-1", "coder.c1", "src/a.txt", "cmd-submit-wp-1")
	f.waitStep(f.runID, stepC1, engine.StepDone)
	stepC2 = f.submitPackage("WP-2", "coder.c2", "src/b.txt", "cmd-submit-wp-2")
	f.waitStep(f.runID, stepC2, engine.StepDone)
	return stepC1, stepC2
}

func (f *fixture) waitStep(runID, stepID, want string) engine.Step {
	f.t.Helper()
	deadline := time.Now().Add(waitStepTimeout)
	var last engine.Step
	found := false
	for time.Now().Before(deadline) {
		if run, ok := f.eng.Projection().Runs[runID]; ok {
			if s, ok := run.Steps[stepID]; ok {
				last, found = *s, true
				if s.Status == want {
					return *s
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !found {
		f.t.Fatalf("等待步骤 %s 进入 %s 超时：run %s 中没有该步骤", stepID, want, runID)
	}
	f.t.Fatalf("等待步骤 %s 进入 %s 超时（当前 status=%s reason=%q err=%q）", stepID, want, last.Status, last.Reason, last.Err)
	return engine.Step{}
}

func (f *fixture) directDetail(runID, memberID string) engine.DetailResult {
	f.t.Helper()
	reader, err := engine.NewDetailReader(f.storeRoot)
	if err != nil {
		f.t.Fatalf("NewDetailReader: %v", err)
	}
	defer reader.Close()
	res, err := reader.Detail(runID, memberID, "", engine.DetailFilterAll, 1, 500)
	if err != nil {
		f.t.Fatalf("Detail(%s, %s): %v", runID, memberID, err)
	}
	return res
}

// directAllDetail 用直接 DetailReader 逐页读到 HasMore=false，返回该成员全部事件（供 >500 分页对照）。
func (f *fixture) directAllDetail(runID, memberID string) []engine.DetailEvent {
	f.t.Helper()
	reader, err := engine.NewDetailReader(f.storeRoot)
	if err != nil {
		f.t.Fatalf("NewDetailReader: %v", err)
	}
	defer reader.Close()
	var out []engine.DetailEvent
	for page := 1; ; page++ {
		res, err := reader.Detail(runID, memberID, "", engine.DetailFilterAll, page, 500)
		if err != nil {
			f.t.Fatalf("Detail(%s, %s, page=%d): %v", runID, memberID, page, err)
		}
		out = append(out, res.Items...)
		if !res.HasMore {
			break
		}
	}
	return out
}

func wantDetailItemsEqual(t *testing.T, label string, got []ui.DetailItemView, want []engine.DetailEvent) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: items 数量不一致 got=%d want=%d", label, len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Seq != w.Seq || g.Kind != w.Kind || g.Origin != w.Origin || g.Phase != w.Phase ||
			g.Body != w.Body || g.Truncated != w.Truncated || g.IsDiagnostic != w.IsDiagnostic {
			t.Fatalf("%s: 第 %d 项与 DetailReader 不一致 got=%+v want=%+v", label, i, g, w)
		}
	}
}

func assertReadOnlyClaims(t *testing.T, label string, claims ui.DetailClaims) {
	t.Helper()
	if claims.AllowViewPrompt || claims.AllowCancel || claims.AllowRetry || claims.AllowRework || claims.PauseSupported {
		t.Fatalf("%s: P1a claims 不得放开任何动作: %+v", label, claims)
	}
	if claims.Caps != (agent.Caps{}) {
		t.Fatalf("%s: P1a claims.Caps 必须全 false，不能伪造 driver 能力: %+v", label, claims.Caps)
	}
	for name, reason := range map[string]string{
		"PromptReason": claims.PromptReason, "CancelReason": claims.CancelReason,
		"RetryReason": claims.RetryReason, "ReworkReason": claims.ReworkReason,
	} {
		if strings.TrimSpace(reason) == "" {
			t.Fatalf("%s: claims.%s 必须说明只读适配未接线原因: %+v", label, name, claims)
		}
	}
}

func assertNoEnabledDetailActions(t *testing.T, label string, actions []ui.ActionButton) {
	t.Helper()
	if len(actions) != 4 {
		t.Fatalf("%s: 期望 4 个详情动作（copy/cancel/retry/rework），得到 %d: %+v", label, len(actions), actions)
	}
	seen := map[string]bool{}
	for _, b := range actions {
		seen[b.ID] = true
		if !b.Disabled {
			t.Fatalf("%s: 只读适配下动作 %q 必须 disabled: %+v", label, b.ID, b)
		}
		if strings.TrimSpace(b.Reason) == "" {
			t.Fatalf("%s: 只读适配下动作 %q 必须带禁用原因: %+v", label, b.ID, b)
		}
	}
	for _, id := range []string{ui.DetailActionCopyPrompt, ui.DetailActionCancel, ui.DetailActionRetry, ui.DetailActionRework} {
		if !seen[id] {
			t.Fatalf("%s: 缺少详情动作 %s: %+v", label, id, actions)
		}
	}
}
