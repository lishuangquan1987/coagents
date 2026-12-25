package workbench_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
	"coagents/internal/agent/dsh"
	"coagents/internal/engine"
	"coagents/internal/runlock"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

// appTestEnv 是 OpenEngineApp 集成测试的独立夹具：真实 store/git/Engine，但 Agent 是 Fake FactsAgent、
// 证书是测试内合成的合法 Manifest（不是真实授权证据）；不启动真实模型、窗口或任何真实 driver。
type appTestEnv struct {
	t           *testing.T
	globalDir   string
	dataRoot    string
	repo        string
	entry       string
	driverRoot  string
	manifestDir string
	inst        discovery.Instance
	cert        *calibration.Manifest
	fake        *p3RecordingFactsAgent
}

func newAppTestEnv(t *testing.T, final string) *appTestEnv {
	t.Helper()
	p3IsolateEnv(t)
	env := &appTestEnv{t: t}
	env.globalDir = t.TempDir()
	env.dataRoot = t.TempDir()
	env.repo = initTestRepo(t)
	env.entry = filepath.Join(t.TempDir(), "fake-dsh-openapp.cmd")
	env.inst = p3DSHInstance("inst-openapp-dsh", env.entry)
	env.cert = p3TestCert(t, "dsh", env.entry, p3InstanceVersion)
	env.driverRoot = filepath.Join(t.TempDir(), "drivers")
	env.manifestDir = filepath.Join(t.TempDir(), "calibration-manifests")
	env.fake = &p3RecordingFactsAgent{
		final: final,
		facts: agent.StopFacts{ProcessTreeReaped: true, ClosedOutputs: true},
	}
	return env
}

// options 返回一次 OpenEngineApp 的完整配置：显式 temp 目录 + 注入发现快照/Agent；
// AutoScan=false 保证绝不访问真实驱动/缓存/证书。
func (e *appTestEnv) options() workbench.EngineAppOptions {
	return workbench.EngineAppOptions{
		DataRoot:        e.dataRoot,
		GlobalDir:       e.globalDir,
		DriverRoot:      e.driverRoot,
		ManifestDir:     e.manifestDir,
		Manifests:       map[string]*calibration.Manifest{dsh.Name: e.cert},
		PermissionModes: p3Perms(),
		MissionRef:      "refs/heads/main",
		AutoScan:        false,
		Instances:       []discovery.Instance{e.inst},
		Agents:          map[string]agent.Agent{e.inst.ID: e.fake},
	}
}

// appWaitStep 等待真实 Engine 中的步骤进入 want 状态；与 p2WaitStep 同口径（只放宽等待上限，
// 失败仍打印真实 status/reason/err），但不依赖 fixture 结构。
func appWaitStep(t *testing.T, eng *engine.Engine, runID, stepID, want string) engine.Step {
	t.Helper()
	deadline := time.Now().Add(p2WaitTimeout)
	var last engine.Step
	found := false
	for time.Now().Before(deadline) {
		if run, ok := eng.Projection().Runs[runID]; ok {
			if s, ok := run.Steps[stepID]; ok {
				last, found = *s, true
				if s.Status == want {
					return *s
				}
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !found {
		t.Fatalf("等待步骤 %s 进入 %s 超时：run %s 中没有该步骤", stepID, want, runID)
	}
	t.Fatalf("等待步骤 %s 进入 %s 超时（当前 status=%s reason=%q err=%q）", stepID, want, last.Status, last.Reason, last.Err)
	return engine.Step{}
}

// appOpenAndSubmit 经 workbench Backend（M1Engine 控制面）打开临时 Git 工作区并提交首条输入，
// 返回真实 Engine 的 runID/首步 stepID；ws-1 是首个草稿 ID（与 P2/P3c 测试一致）。
func appOpenAndSubmit(t *testing.T, app *workbench.EngineApp, repo, raw string) (runID, stepID string) {
	t.Helper()
	if err := app.Backend.Submit(ui.Command{Kind: "open-workspace", Workspace: repo}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	if err := app.Backend.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: raw}); err != nil {
		t.Fatalf("submit-input: %v", err)
	}
	ep := app.Engine.Projection()
	sess, ok := ep.Sessions["ws-1"]
	if !ok {
		t.Fatalf("submit-input 后应有冻结会话 ws-1：%+v", ep.Sessions)
	}
	runID = sess.CurrentRunID
	run, ok := ep.Runs[runID]
	if !ok {
		t.Fatalf("会话应关联真实 run %q：%+v", runID, ep.Runs)
	}
	for id, s := range run.Steps {
		if s != nil && s.Kind == engine.StepKindInitial {
			stepID = id
		}
	}
	if stepID == "" {
		t.Fatalf("run %s 缺少 initial 步骤：%+v", runID, run.Steps)
	}
	return runID, stepID
}

// appAssertFeed 验证权威 feed 含首条用户原文（逐字节）与 Fake 成员结果，且来自同一个 run/step。
func appAssertFeed(t *testing.T, b *workbench.Backend, raw, final, runID, stepID string) {
	t.Helper()
	feed, authoritative, err := b.M3SessionFeed("ws-1")
	if err != nil || !authoritative {
		t.Fatalf("M3SessionFeed 应成功且权威：authoritative=%v err=%v", authoritative, err)
	}
	if len(feed) != 2 {
		t.Fatalf("首轮 feed 应为用户原文+成员结果两条，实际 %d：%+v", len(feed), feed)
	}
	userMsg := p2FeedByID(t, feed, "feed-user-"+runID)
	if userMsg.Author != "user" || userMsg.Kind != engine.KindUserInput || userMsg.Body != raw {
		t.Fatalf("用户 feed 应逐字节保留原文：%+v", userMsg)
	}
	resMsg := p2FeedByID(t, feed, "feed-result-"+stepID)
	if resMsg.Author != p2AnalystMember || resMsg.Body != final || resMsg.RunID != runID {
		t.Fatalf("成员结果 feed 应来自 Fake Agent 的 Engine 归约：%+v", resMsg)
	}
}

// appAssertStepArtifactsReadable 验证 prompt 已封存可复制、step 详情（磁盘事件/停止事实）可读。
func appAssertStepArtifactsReadable(t *testing.T, b *workbench.Backend, raw, runID, stepID string) (items int) {
	t.Helper()
	if prompt, ok := b.M3StepPrompt(runID, stepID); !ok || prompt != raw {
		t.Fatalf("M3StepPrompt 应逐字节读回首条原文：ok=%v got=%q want=%q", ok, prompt, raw)
	}
	live, claims, detailItems, total, _ := b.M3StepDetail(runID, p2AnalystMember, stepID, engine.DetailFilterAll, 1, 50)
	if live.Status != "completed" || !live.PromptStored || !claims.AllowViewPrompt {
		t.Fatalf("完成步骤应带封存 prompt 且详情可读：live=%+v claims=%+v", live, claims)
	}
	if total == 0 || len(detailItems) == 0 {
		t.Fatalf("完成步骤应有持久化详情事件：total=%d items=%d", total, len(detailItems))
	}
	return len(detailItems)
}

// appAcquireLockProbe 验证数据根锁当前未被占用（Acquire 成功并立即释放），用于证明 Close/失败清理不泄漏锁。
func appAcquireLockProbe(t *testing.T, dataRoot string) {
	t.Helper()
	lock, err := runlock.Acquire(filepath.Join(dataRoot, ".engine.lock"))
	if err != nil {
		t.Fatalf("数据根锁未释放（应可重新 Acquire）: %v", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("释放探测锁: %v", err)
	}
}

// appAssertNoOpenLeftovers 断言 OpenEngineApp 失败后没有写出任何 run/session、没有在 GlobalDir 留文件、
// 数据根锁已释放，并且 Fake Agent 未被调用。
func appAssertNoOpenLeftovers(t *testing.T, env *appTestEnv) {
	t.Helper()
	runsDir := filepath.Join(env.dataRoot, "runs")
	entries, err := os.ReadDir(runsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("读取 %s 失败: %v", runsDir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("失败启动不应写出任何 run/session：%v", entries)
	}
	globalEntries, err := os.ReadDir(env.globalDir)
	if err != nil {
		t.Fatalf("读取 GlobalDir 失败: %v", err)
	}
	if len(globalEntries) != 0 {
		t.Fatalf("失败启动不应在 GlobalDir 留下文件（如 runs/scope-barriers/locks）：%v", globalEntries)
	}
	appAcquireLockProbe(t, env.dataRoot)
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("无可用驱动启动失败时 Fake Agent 不得被调用，实际 %d", got)
	}
}

// TestDefaultEngineDataRoot 验证默认 engine 数据根以 os.UserConfigDir 为基准、按设计 §14.1 的
// Coagents/coagents 大小写拼上 engine，且只计算路径不创建目录。
func TestDefaultEngineDataRoot(t *testing.T) {
	p3IsolateEnv(t)
	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("os.UserConfigDir: %v", err)
	}
	got, err := workbench.DefaultEngineDataRoot()
	if err != nil {
		t.Fatalf("DefaultEngineDataRoot: %v", err)
	}
	appDir := "coagents"
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		appDir = "Coagents"
	}
	want := filepath.Join(base, appDir, "engine")
	if got != want {
		t.Fatalf("DefaultEngineDataRoot = %q, want %q", got, want)
	}
	if _, err := os.Stat(got); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("DefaultEngineDataRoot 不应创建目录：stat %s err=%v", got, err)
	}
	if strings.Contains(got, filepath.Join("runs")) {
		t.Fatalf("engine 数据根不应指向 LocalEngine 的 runs 归档：%q", got)
	}
}

// TestOpenEngineAppServesEngineFlowAndReloadsOnce 覆盖 P3d 主链路：OpenEngineApp（runlock→store→
// driverboot→AgentRunner/Gate→Engine→Backend）→ open-workspace/submit-input → 权威 feed/详情/封存 prompt →
// Close → 同 DataRoot 再 Open → 会话/事件/feed 可读且 Fake 不再被调用（无自动重跑）→ 不写 LocalEngine runs。
func TestOpenEngineAppServesEngineFlowAndReloadsOnce(t *testing.T) {
	env := newAppTestEnv(t, "openapp final 结果")
	const raw = "engine app 首条\n原文 "
	app, err := workbench.OpenEngineApp(context.Background(), env.options())
	if err != nil {
		t.Fatalf("OpenEngineApp: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = app.Close()
		}
	})
	if app.Engine == nil || app.Backend == nil || app.Store == nil {
		t.Fatalf("EngineApp 应暴露 Engine/Backend/Store：%+v", app)
	}
	if app.Engine.Store() != app.Store {
		t.Fatalf("Engine 与 EngineApp.Store 应指向同一个已打开的 Store")
	}

	// 发现投影：实例字段/状态如实保留（available 来自注入实例本身，不提升 pending），且启动本身不调用 fake。
	p0 := app.Backend.Projection()
	if len(p0.Discovery.Instances) != 1 {
		t.Fatalf("Discovery 投影应含 1 个注入实例：%+v", p0.Discovery)
	}
	di := p0.Discovery.Instances[0]
	if di.ID != env.inst.ID || di.DriverID != dsh.Name || di.Label != env.inst.Label ||
		di.Path != env.entry || di.Version != env.inst.Version ||
		di.Status != agent.AgentAvailable || di.StatusReason != env.inst.StatusReason {
		t.Fatalf("Discovery 投影应逐字段保留启动快照：%+v", di)
	}
	if p0.Discovery.Scanning || p0.Discovery.Skipped || p0.Discovery.Error != "" {
		t.Fatalf("启动快照不应伪装扫描中/跳过或带错误：%+v", p0.Discovery)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("OpenEngineApp 本身不应调用 Agent/Fake，实际 %d", got)
	}

	runID, stepID := appOpenAndSubmit(t, app, env.repo, raw)
	step := appWaitStep(t, app.Engine, runID, stepID, engine.StepDone)
	if step.MemberID != p2AnalystMember || !step.ReadOnly {
		t.Fatalf("首步应为只读默认成员 %s：%+v", p2AnalystMember, step)
	}
	if got := env.fake.requestCount(); got != 1 {
		t.Fatalf("Fake FactsAgent 首条输入应恰好调用 1 次，实际 %d", got)
	}
	appAssertFeed(t, app.Backend, raw, env.fake.final, runID, stepID)
	itemsBefore := appAssertStepArtifactsReadable(t, app.Backend, raw, runID, stepID)

	// 运行时事件确实落在 engine 数据根；LocalEngine 的 `<GlobalDir>/runs` 不得被创建/写入。
	evPath := filepath.Join(env.dataRoot, "runs", runID, "events.jsonl")
	if st, err := os.Stat(evPath); err != nil || st.Size() == 0 {
		t.Fatalf("engine run 事件日志应存在且非空：path=%s err=%v", evPath, err)
	}
	if _, err := os.Stat(filepath.Join(env.globalDir, "runs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenEngineApp 不应创建 LocalEngine 归档目录 <GlobalDir>/runs：stat err=%v", err)
	}

	// Close：释放 loop、ScopeManager、Store 与数据根锁；重复 Close 安全。
	if err := app.Close(); err != nil {
		t.Fatalf("首次 Close: %v", err)
	}
	closed = true
	if err := app.Close(); err != nil {
		t.Fatalf("重复 Close 应安全且返回相同（无错误）结果: %v", err)
	}
	if got := env.fake.requestCount(); got != 1 {
		t.Fatalf("Close 不应触发 Agent：calls=%d", got)
	}
	appAcquireLockProbe(t, env.dataRoot)

	// 同 DataRoot 再 Open：会话/run/step/事件/feed/prompt 全部可读；旧步骤已 done，Fake 不得再被调用。
	reopened, err := workbench.OpenEngineApp(context.Background(), env.options())
	if err != nil {
		t.Fatalf("Close 后以同 DataRoot 重开: %v", err)
	}
	reopenedClosed := false
	t.Cleanup(func() {
		if !reopenedClosed {
			_ = reopened.Close()
		}
	})
	ep2 := reopened.Engine.Projection()
	sess2, ok := ep2.Sessions["ws-1"]
	if !ok || !sess2.Frozen || sess2.CurrentRunID != runID {
		t.Fatalf("重开后应读回冻结会话 ws-1 及其 run %s：%+v", runID, ep2.Sessions)
	}
	run2, ok := ep2.Runs[runID]
	if !ok {
		t.Fatalf("重开后应读回 run %s：%+v", runID, ep2.Runs)
	}
	step2, ok := run2.Steps[stepID]
	if !ok || step2 == nil || step2.Status != engine.StepDone {
		t.Fatalf("重开后旧步骤应仍为 done：%+v", run2.Steps)
	}
	sp2 := p2FindSession(t, reopened.Backend.Projection(), "ws-1")
	if !sp2.Frozen || sp2.Run == nil || sp2.Run.RunID != runID {
		t.Fatalf("重开后 Backend 投影应保留冻结会话与当前 run：%+v", sp2)
	}
	if sp2.Run.Status != "idle" && sp2.Run.Status != "completed" {
		t.Fatalf("重开后旧 run 不应处于运行/取消/待人工：%q", sp2.Run.Status)
	}
	appAssertFeed(t, reopened.Backend, raw, env.fake.final, runID, stepID)
	itemsAfter := appAssertStepArtifactsReadable(t, reopened.Backend, raw, runID, stepID)
	if itemsAfter != itemsBefore {
		t.Fatalf("重开后持久化详情事件应一致：before=%d after=%d", itemsBefore, itemsAfter)
	}
	// 给 loop 一段观察窗口：旧 done 步骤不得被自动重跑，Fake 调用数不得增加。
	time.Sleep(300 * time.Millisecond)
	if got := env.fake.requestCount(); got != 1 {
		t.Fatalf("重开不应自动重跑旧会话/调用 Agent：calls=%d, want=1", got)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("重开实例 Close: %v", err)
	}
	reopenedClosed = true
	appAcquireLockProbe(t, env.dataRoot)
}

// TestOpenEngineAppRejectsSecondInstanceAndReopens 验证同 DataRoot 的第二实例被 ErrLocked 拒绝（含
// owner/path），失败不破坏第一实例；第一实例 Close 后释放锁并可重开、读回旧会话。
func TestOpenEngineAppRejectsSecondInstanceAndReopens(t *testing.T) {
	env := newAppTestEnv(t, "second instance final")
	const raw = "second instance first input"
	app1, err := workbench.OpenEngineApp(context.Background(), env.options())
	if err != nil {
		t.Fatalf("首次 OpenEngineApp: %v", err)
	}
	closed1 := false
	t.Cleanup(func() {
		if !closed1 {
			_ = app1.Close()
		}
	})

	// 未关闭第一实例时第二次 Open 必须失败：ErrLocked + owner/path，且不消耗/不调用 Agent。
	app2, err := workbench.OpenEngineApp(context.Background(), env.options())
	if err == nil {
		_ = app2.Close()
		t.Fatalf("同一 DataRoot 未 Close 时第二次 OpenEngineApp 应失败")
	}
	if app2 != nil {
		t.Fatalf("锁冲突时不应返回可用 EngineApp：%+v", app2)
	}
	if !errors.Is(err, runlock.ErrLocked) {
		t.Fatalf("第二次 Open 错误应包装 runlock.ErrLocked，实际 %v", err)
	}
	for _, want := range []string{".engine.lock", "held by pid", fmt.Sprintf("pid %d", os.Getpid()), `purpose "engine"`} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("锁冲突错误应含 %q（owner/path）：%v", want, err)
		}
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("被锁拒绝的第二实例不应调用 Agent，实际 %d", got)
	}

	// 第一实例仍可正常使用（失败的第二实例未关闭其 Engine/store/锁）。
	runID, stepID := appOpenAndSubmit(t, app1, env.repo, raw)
	appWaitStep(t, app1.Engine, runID, stepID, engine.StepDone)
	if got := env.fake.requestCount(); got != 1 {
		t.Fatalf("第一实例应恰好调用 Agent 一次，实际 %d", got)
	}
	appAssertFeed(t, app1.Backend, raw, env.fake.final, runID, stepID)

	// 第一实例关闭后锁释放；直接 Acquire 探针与重新 Open 都应成功。
	if err := app1.Close(); err != nil {
		t.Fatalf("关闭第一实例: %v", err)
	}
	closed1 = true
	appAcquireLockProbe(t, env.dataRoot)

	reopened, err := workbench.OpenEngineApp(context.Background(), env.options())
	if err != nil {
		t.Fatalf("Close 后重新 OpenEngineApp: %v", err)
	}
	reopenedClosed := false
	t.Cleanup(func() {
		if !reopenedClosed {
			_ = reopened.Close()
		}
	})
	ep := reopened.Engine.Projection()
	sess, ok := ep.Sessions["ws-1"]
	if !ok || !sess.Frozen || sess.CurrentRunID != runID {
		t.Fatalf("重开后应读回第一实例的冻结会话与 run %s：%+v", runID, ep.Sessions)
	}
	if !p2HasSession(reopened.Backend.Projection(), "ws-1") {
		t.Fatalf("重开后 Backend 投影应保留 ws-1")
	}
	appAssertFeed(t, reopened.Backend, raw, env.fake.final, runID, stepID)
	if got := env.fake.requestCount(); got != 1 {
		t.Fatalf("重开不应自动重跑或调用 Agent：calls=%d, want=1", got)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("重开实例 Close: %v", err)
	}
	reopenedClosed = true
	appAcquireLockProbe(t, env.dataRoot)
}

// TestOpenEngineAppFailsClosedWithoutDrivers 验证无可用驱动时 OpenEngineApp fail-fast：
// 返回 ErrNoUsableDriver（列出实例状态/原因与 scan/证书提示），不写 session、不留锁/store/文件、
// 不调用 Fake Agent，随后以注入的可用驱动可成功 Open（证明资源清理完整）。
func TestOpenEngineAppFailsClosedWithoutDrivers(t *testing.T) {
	t.Run("no cache and autoscan disabled", func(t *testing.T) {
		env := newAppTestEnv(t, "should not run")
		opts := env.options()
		opts.Instances = nil // 走磁盘发现：GlobalDir 下无 agents.json 缓存
		opts.Agents = nil
		opts.AutoScan = false
		app, err := workbench.OpenEngineApp(context.Background(), opts)
		if err == nil {
			_ = app.Close()
			t.Fatalf("无发现缓存且 AutoScan=false 时应失败")
		}
		if app != nil {
			t.Fatalf("失败时不应返回 EngineApp：%+v", app)
		}
		if !errors.Is(err, workbench.ErrNoUsableDriver) {
			t.Fatalf("应返回包装 ErrNoUsableDriver 的错误，实际 %v", err)
		}
		for _, want := range []string{"AutoScan=false", "agents.json", "coagents-cli scan", "校准证书"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("无缓存错误应含 %q：%v", want, err)
			}
		}
		appAssertNoOpenLeftovers(t, env)
		// 同一 DataRoot/GlobalDir 在清理后可用注入驱动成功启动（证明 store/锁均已释放）。
		recovered, err := workbench.OpenEngineApp(context.Background(), env.options())
		if err != nil {
			t.Fatalf("失败清理后应以注入驱动重新 Open: %v", err)
		}
		if err := recovered.Close(); err != nil {
			t.Fatalf("recovered Close: %v", err)
		}
		appAcquireLockProbe(t, env.dataRoot)
	})

	t.Run("all instances pending", func(t *testing.T) {
		env := newAppTestEnv(t, "should not run")
		pending := env.inst
		pending.Status = agent.AgentPendingDriver
		pending.StatusReason = "本机 dsh 尚未通过真实模型校准（pending-driver）"
		pending.Missing = []string{"calibration"}
		opts := env.options()
		opts.Agents = nil
		opts.Instances = []discovery.Instance{pending}
		app, err := workbench.OpenEngineApp(context.Background(), opts)
		if err == nil {
			_ = app.Close()
			t.Fatalf("仅 pending 实例时应返回 ErrNoUsableDriver")
		}
		if app != nil {
			t.Fatalf("失败时不应返回 EngineApp：%+v", app)
		}
		if !errors.Is(err, workbench.ErrNoUsableDriver) {
			t.Fatalf("应返回包装 ErrNoUsableDriver 的错误，实际 %v", err)
		}
		for _, want := range []string{pending.Label, pending.ID, "status=pending-driver", "未通过真实模型校准", "缺少: calibration", "coagents-cli scan", "校准证书"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("pending 错误应含 %q：%v", want, err)
			}
		}
		appAssertNoOpenLeftovers(t, env)
	})

	t.Run("empty injected instances", func(t *testing.T) {
		env := newAppTestEnv(t, "should not run")
		opts := env.options()
		opts.Agents = nil
		opts.Instances = []discovery.Instance{} // 非 nil 空快照：跳过磁盘发现
		app, err := workbench.OpenEngineApp(context.Background(), opts)
		if err == nil {
			_ = app.Close()
			t.Fatalf("空实例快照且无 Agent 时应返回 ErrNoUsableDriver")
		}
		if app != nil {
			t.Fatalf("失败时不应返回 EngineApp：%+v", app)
		}
		if !errors.Is(err, workbench.ErrNoUsableDriver) {
			t.Fatalf("应返回包装 ErrNoUsableDriver 的错误，实际 %v", err)
		}
		for _, want := range []string{"发现结果为空", "coagents-cli scan", "校准证书"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("空实例错误应含 %q：%v", want, err)
			}
		}
		appAssertNoOpenLeftovers(t, env)
	})
}

// appCloseFailAgent 是注入的 Agent：Open 不调用它，CloseAgents 按接口调用其 Close 并注入一个错误，
// 用于验证 EngineApp.Close 在关闭错误时仍继续释放 Store/数据根锁并汇总错误。
type appCloseFailAgent struct {
	closes atomic.Int64
}

func (a *appCloseFailAgent) Name() string { return "app-close-fail-agent" }

func (a *appCloseFailAgent) Run(_ context.Context, _ agent.Request, _ chan<- agent.Event) (agent.Result, error) {
	return agent.Result{}, nil
}

func (a *appCloseFailAgent) Close() error {
	a.closes.Add(1)
	return errors.New("injected agent close failure")
}

// TestEngineAppCloseJoinsAgentErrorAndReleasesResources 验证 Close 按 errors.Join 汇总 agent 关闭错误，
// 且仍释放 Store 与数据根锁（失败不导致锁泄漏）；重复 Close 不再调用该 agent，锁释放后可重开。
func TestEngineAppCloseJoinsAgentErrorAndReleasesResources(t *testing.T) {
	env := newAppTestEnv(t, "unused")
	bad := &appCloseFailAgent{}
	opts := env.options()
	opts.Agents = map[string]agent.Agent{env.inst.ID: bad}
	app, err := workbench.OpenEngineApp(context.Background(), opts)
	if err != nil {
		t.Fatalf("OpenEngineApp: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = app.Close()
		}
	})
	closeErr := app.Close()
	closed = true
	if closeErr == nil {
		t.Fatalf("agent Close 失败时 EngineApp.Close 应返回汇总错误")
	}
	for _, want := range []string{"关闭 agent 驱动失败", env.inst.ID, "injected agent close failure"} {
		if !strings.Contains(closeErr.Error(), want) {
			t.Fatalf("Close 汇总错误应含 %q：%v", want, closeErr)
		}
	}
	if got := bad.closes.Load(); got != 1 {
		t.Fatalf("agent Close 应恰好调用一次，实际 %d", got)
	}
	// 即使 agent 关闭失败，Store 与数据根锁也必须已经释放。
	appAcquireLockProbe(t, env.dataRoot)
	if err := app.Close(); err == nil {
		t.Fatalf("重复 Close 应保持返回首次关闭的汇总错误")
	}
	if got := bad.closes.Load(); got != 1 {
		t.Fatalf("重复 Close 不得再次调用 agent.Close，实际 %d", got)
	}
	// 锁已释放：以正常注入 Agent 可重新 Open。
	reopened, err := workbench.OpenEngineApp(context.Background(), env.options())
	if err != nil {
		t.Fatalf("关闭失败后锁仍应已释放、可重新 Open: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("reopened.Close: %v", err)
	}
	appAcquireLockProbe(t, env.dataRoot)
}

// appCloseCountAgent 是仅用于测试清理路径的 Agent：记录 Close 调用次数，不启动任何进程。
type appCloseCountAgent struct {
	closes atomic.Int64
}

func (a *appCloseCountAgent) Name() string { return "app-close-count-agent" }

func (a *appCloseCountAgent) Run(_ context.Context, _ agent.Request, _ chan<- agent.Event) (agent.Result, error) {
	return agent.Result{}, nil
}

func (a *appCloseCountAgent) Close() error {
	a.closes.Add(1)
	return nil
}

// appBlockingFactsAgent 是合作取消的 Fake FactsAgent：RunWithFacts 启动后阻塞到 ctx.Done，记录 ctx
// 已被取消并关闭 done 后返回；不启动真实模型/进程。用于验证 EngineApp.Close 先取消并等待在飞 runner。
type appBlockingFactsAgent struct {
	started  chan struct{}
	done     chan struct{}
	doneOnce sync.Once
	calls    atomic.Int64
	canceled atomic.Bool
}

func (a *appBlockingFactsAgent) Name() string { return "app-blocking-facts" }

func (a *appBlockingFactsAgent) RunWithFacts(ctx context.Context, req agent.Request, _ chan<- agent.Event) (agent.Result, agent.StopFacts, error) {
	a.calls.Add(1)
	if a.started != nil {
		select {
		case a.started <- struct{}{}:
		default:
		}
	}
	<-ctx.Done()
	a.canceled.Store(true)
	a.doneOnce.Do(func() { close(a.done) })
	res := agent.Result{
		SessionID: "app-blocked-" + string(req.MemberID), Err: ctx.Err(),
		ErrKind: agent.ErrKind("cancelled"),
	}
	return res, agent.StopFacts{ObservedAt: time.Now().UTC(), UnknownTools: []string{"unobserved"}}, ctx.Err()
}

func (a *appBlockingFactsAgent) Run(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	res, _, err := a.RunWithFacts(ctx, req, ev)
	return res, err
}

// TestOpenEngineAppBuildAgentsFailureCleansUp 验证 M-2①：注入 available 实例但缺校准证书（BuildAgents
// 构造失败）时 OpenEngineApp 返回明确错误（含实例 ID/证书原因），不返回 App；锁可重取、数据根无
// run/session、GlobalDir 无残留、Fake 未调用；补上证书后同 DataRoot 可重新 Open（真实 dsh Driver 仅
// 构造、不 Run、不启动进程）。
func TestOpenEngineAppBuildAgentsFailureCleansUp(t *testing.T) {
	env := newAppTestEnv(t, "should not run")
	opts := env.options()
	opts.Agents = nil
	opts.Manifests = nil // available dsh 缺与该入口匹配的有效校准证书
	opts.ManifestDir = filepath.Join(t.TempDir(), "empty-calibration")
	app, err := workbench.OpenEngineApp(context.Background(), opts)
	if err == nil {
		_ = app.Close()
		t.Fatalf("available 实例缺证书时 BuildAgents 应失败，OpenEngineApp 不应成功")
	}
	if app != nil {
		t.Fatalf("失败时不应返回 EngineApp：%+v", app)
	}
	for _, want := range []string{"构造 agent 驱动失败", env.inst.ID, "校准证书"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("BuildAgents 失败错误应含 %q：%v", want, err)
		}
	}
	appAssertNoOpenLeftovers(t, env)
	// 同一 DataRoot 补上证书后（不注入 Agents，走真实 BuildAgents 构造）可重新 Open 并正常 Close。
	good := env.options()
	good.Agents = nil
	reopened, err := workbench.OpenEngineApp(context.Background(), good)
	if err != nil {
		t.Fatalf("BuildAgents 失败清理后补证书应可重新 Open: %v", err)
	}
	if reopened.Store == nil || reopened.Engine == nil || reopened.Backend == nil {
		t.Fatalf("重开 EngineApp 不完整：%+v", reopened)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("reopened.Close: %v", err)
	}
	appAcquireLockProbe(t, env.dataRoot)
}

// TestOpenEngineAppEngineStartFailureClosesAgentsAndReleasesResources 验证 M-2②：engine.NewEngine 失败
// （<GlobalDir>/scope-barriers 被普通文件占用）时按逆序清理已构造的 Agent 恰一次、关闭 Store 并释放
// 数据根锁；无 run 写出；修复占用后同 DataRoot 可重新 Open。
func TestOpenEngineAppEngineStartFailureClosesAgentsAndReleasesResources(t *testing.T) {
	env := newAppTestEnv(t, "unused")
	blocker := filepath.Join(env.globalDir, "scope-barriers")
	if err := os.WriteFile(blocker, []byte("occupied by test file"), 0o600); err != nil {
		t.Fatalf("放置 scope-barriers 占用文件: %v", err)
	}
	closer := &appCloseCountAgent{}
	opts := env.options()
	opts.Agents = map[string]agent.Agent{env.inst.ID: closer}
	app, err := workbench.OpenEngineApp(context.Background(), opts)
	if err == nil {
		_ = app.Close()
		t.Fatalf("scope-barriers 被文件占用时 engine.NewEngine 应失败")
	}
	if app != nil {
		t.Fatalf("失败时不应返回 EngineApp：%+v", app)
	}
	if !strings.Contains(err.Error(), "启动 engine 失败") {
		t.Fatalf("错误应标明 engine 启动失败：%v", err)
	}
	if got := closer.closes.Load(); got != 1 {
		t.Fatalf("engine.NewEngine 失败后注入 Agent 应恰好 Close 一次，实际 %d", got)
	}
	appAcquireLockProbe(t, env.dataRoot)
	entries, rerr := os.ReadDir(filepath.Join(env.dataRoot, "runs"))
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		t.Fatalf("读取数据根 runs: %v", rerr)
	}
	if len(entries) != 0 {
		t.Fatalf("engine 启动失败不应写出 run/session：%v", entries)
	}

	if err := os.Remove(blocker); err != nil {
		t.Fatalf("移除 scope-barriers 占用文件: %v", err)
	}
	reopened, err := workbench.OpenEngineApp(context.Background(), env.options())
	if err != nil {
		t.Fatalf("engine 启动失败清理后应可重新 Open: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("reopened.Close: %v", err)
	}
	appAcquireLockProbe(t, env.dataRoot)
}

// TestOpenEngineAppCloseCancelsRunningStepAndReleasesResources 验证 I-1 的集成侧：提交并让 Fake 停在
// 运行中后调用 Close，Engine.Close 应先取消在飞 ctx 并等待 runner goroutine 返回（Fake 被取消且已
// 结束），随后关闭 ACP drivers/Store/数据根锁；Close 返回后锁可重取、同 DataRoot 可重开且不会自动
// 重跑旧步骤。
func TestOpenEngineAppCloseCancelsRunningStepAndReleasesResources(t *testing.T) {
	env := newAppTestEnv(t, "unused")
	blocking := &appBlockingFactsAgent{started: make(chan struct{}, 1), done: make(chan struct{})}
	opts := env.options()
	opts.Agents = map[string]agent.Agent{env.inst.ID: blocking}
	app, err := workbench.OpenEngineApp(context.Background(), opts)
	if err != nil {
		t.Fatalf("OpenEngineApp: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = app.Close()
		}
	})
	appOpenAndSubmit(t, app, env.repo, "blocking first input")
	select {
	case <-blocking.started:
	case <-time.After(p2WaitTimeout):
		t.Fatalf("在飞 Fake FactsAgent 未在超时内启动")
	}
	if got := blocking.calls.Load(); got != 1 {
		t.Fatalf("运行中 Fake 应已调用 1 次，实际 %d", got)
	}

	// Close 必须在有限时间内完成：不能只停 loop 而把在飞 runner 丢在后台。
	closeDone := make(chan error, 1)
	go func() { closeDone <- app.Close() }()
	select {
	case cerr := <-closeDone:
		if cerr != nil {
			t.Fatalf("Close 应取消并等待合作的在飞 runner 后成功返回：%v", cerr)
		}
	case <-time.After(p2WaitTimeout):
		t.Fatalf("Close 在 %s 内未返回：未取消或未等待在飞 runner goroutine", p2WaitTimeout)
	}
	closed = true
	if !blocking.canceled.Load() {
		t.Fatalf("Close 返回前在飞 Agent 的 ctx 应已被取消")
	}
	select {
	case <-blocking.done:
	default:
		t.Fatalf("Close 返回时在飞 Run 尚未返回（Engine.Close 未等待 runner goroutine）")
	}
	if got := blocking.calls.Load(); got != 1 {
		t.Fatalf("Close 不应额外调用 Agent，实际 %d", got)
	}
	appAcquireLockProbe(t, env.dataRoot)

	// 重开：旧会话仍可读、不再自动重跑；锁释放后状态正常。
	reopened, err := workbench.OpenEngineApp(context.Background(), opts)
	if err != nil {
		t.Fatalf("取消在飞步骤后应可重开: %v", err)
	}
	reopenedClosed := false
	t.Cleanup(func() {
		if !reopenedClosed {
			_ = reopened.Close()
		}
	})
	if !p2HasSession(reopened.Backend.Projection(), "ws-1") {
		t.Fatalf("重开后应保留中断会话 ws-1：%+v", reopened.Backend.Projection().Sessions)
	}
	time.Sleep(300 * time.Millisecond)
	if got := blocking.calls.Load(); got != 1 {
		t.Fatalf("重开不应自动重跑旧的中断/在飞步骤：calls=%d, want=1", got)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("reopened.Close: %v", err)
	}
	reopenedClosed = true
	appAcquireLockProbe(t, env.dataRoot)
}
