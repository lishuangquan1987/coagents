package workbench_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	myui "github.com/egoist/mygo/ui"

	"coagents/internal/engine"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

const (
	p55WindowWidth  = 1024
	p55WindowHeight = 768
)

func p55FindButton(btns []ui.ActionButton, id string) (ui.ActionButton, bool) {
	for _, b := range btns {
		if b.ID == id || b.ActionID == id || b.Kind == id {
			return b, true
		}
	}
	return ui.ActionButton{}, false
}

func p55M3SessionRun(v ui.M3View, sessionID string) ui.RunView {
	for _, s := range v.Sessions {
		if s.ID == sessionID {
			return s.Run
		}
	}
	return ui.RunView{}
}

// p55BackendSessionRun 从真实 Backend.Projection 取活动会话的 *RunProjection（未映射成 RunView），
// 用于分别校验 Backend 原生 CanFinish/FinishReason 与 M3 View 传播后的 RunView。
func p55BackendSessionRun(p ui.Projection, sessionID string) *ui.RunProjection {
	for _, s := range p.Sessions {
		if s.ID == sessionID {
			return s.Run
		}
	}
	return nil
}

func p55CurrentRunID(sess engine.SessionState) string {
	if sess.CurrentRunID != "" {
		return sess.CurrentRunID
	}
	if len(sess.RunIDs) > 0 {
		return sess.RunIDs[len(sess.RunIDs)-1]
	}
	return ""
}

// p55AllStepsDone 要求至少 3 个步骤且全部真实 done；任何 nil/非 done 步骤都不算完成。
func p55AllStepsDone(run engine.RunState) bool {
	if len(run.Steps) != 3 {
		return false
	}
	for _, stepID := range run.StepOrder {
		s := run.Steps[stepID]
		if s == nil || s.Status != engine.StepDone {
			return false
		}
	}
	return len(run.StepOrder) == len(run.Steps)
}

func p55DurableRun(t *testing.T, dataRoot, runID string) workbench.EngineRunListing {
	t.Helper()
	listing, err := workbench.ReadEngineSessions(dataRoot)
	if err != nil {
		t.Fatalf("ReadEngineSessions(%s): %v", dataRoot, err)
	}
	for _, sess := range listing.Sessions {
		for _, run := range sess.Runs {
			if run.ID == runID {
				return run
			}
		}
	}
	t.Fatalf("ReadEngineSessions 未读到持久 run %s：%+v", runID, listing)
	return workbench.EngineRunListing{}
}

func p55AssertAgentCalls(t *testing.T, ag *p7eCLIAgent, stage string) {
	t.Helper()
	if got := ag.callCount("analyst.analyst"); got != 1 {
		t.Fatalf("%s：analyst fake 应恰好调用 1 次，实际 %d", stage, got)
	}
	if got := ag.callCount("coder.coder"); got != 1 {
		t.Fatalf("%s：coder fake 应恰好调用 1 次，实际 %d", stage, got)
	}
	if got := ag.callCount("reviewer.reviewer"); got != 1 {
		t.Fatalf("%s：reviewer fake 应恰好调用 1 次，实际 %d", stage, got)
	}
	if got := ag.totalCalls(); got != 3 {
		t.Fatalf("%s：Fake Agent 总调用应恰为 3，实际 %d", stage, got)
	}
}

// p55AssertTesterLayoutAt1024 断言真实 Tester 在 1024×768 下旧发送/取消/新建在窗口内可点、“发送”贴底；
// requireFinish 时还要求“完成本次运行”在窗口内可点。它只读取 Tester 布局结果，不调用 controller。
func p55AssertTesterLayoutAt1024(t *testing.T, tt *myui.Tester, stage string, requireFinish bool) myui.Rect {
	t.Helper()
	send, ok := tt.Find("发送")
	if !ok {
		t.Fatalf("%s：找不到底部“发送”按钮；texts=%v", stage, tt.Texts())
	}
	gap := float32(p55WindowHeight) - (send.Y + send.H)
	if gap < 0 || gap > 60 {
		t.Fatalf("%s：“发送”未贴底：rect=%+v 窗口高 %d 距底 %.1fpx", stage, send, p55WindowHeight, gap)
	}
	labels := []string{"发送", "取消运行", "新建会话"}
	if requireFinish {
		labels = append(labels, "完成本次运行")
	}
	for _, label := range labels {
		r, found := tt.Find(label)
		if !found || r.X < 0 || r.Y < 0 || r.X+r.W > p55WindowWidth || r.Y+r.H > p55WindowHeight {
			t.Fatalf("%s：%q 必须在 1024×768 窗口内可点：found=%v rect=%+v", stage, label, found, r)
		}
	}
	if !requireFinish {
		return myui.Rect{}
	}
	finish, _ := tt.Find("完成本次运行")
	return finish
}

// TestP55M3RealChainAutoMergeThenTesterFinishesRun 是真实同进程全链：
// 真实 MyGo Tester 渲染 ui.NewM3WindowContent（真实 renderM3Root/defaultM3Actions）→ 真实 M3Controller
// → 真实 workbench.Backend → 真实 OpenEngineApp 的 Engine/store/git/worktree（仅 Agent 为 Fake）。
// 本测试通过 Tester 点击“发送”触发 work=auto 自动派发/实现/审阅/真实合并；全部 Published 后 Tester 点击
// “完成本次运行”走真实 defaultM3Actions→M3Controller.RunAction→Backend.finishRun→Engine.run.finish；
// 断言 Engine/磁盘/Backend/M3 视图 completed、ledger 恰增一条 wb-run.finish、Agent 仍恰 3 次、禁用重击零变化。
func TestP55M3RealChainAutoMergeThenTesterFinishesRun(t *testing.T) {
	env := newAppTestEnv(t, "should not be used")
	ag := newP7eCLIAgent()
	opts := p5OptionsWithAgent(env, ag)
	// 空 MissionRef 才允许 auto plan 使用规范 mission 派生；非空 refs/heads/main 会被自动派发拒绝。
	opts.MissionRef = ""
	const prompt = "P55 真实 M3 同进程：work=auto 自动派发、实现、审阅并合并后，由 Tester 点击完成本次运行"
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	app, err := workbench.OpenEngineApp(ctx, opts)
	if err != nil {
		t.Fatalf("OpenEngineApp: %v", err)
	}
	appClosed := false
	t.Cleanup(func() {
		if !appClosed {
			_ = app.Close()
		}
	})
	if app.Engine == nil || app.Backend == nil {
		t.Fatalf("EngineApp 应暴露真实 Engine/Backend：%+v", app)
	}

	m3 := ui.NewM3Controller(app.Backend)
	// NewM3WindowContent 真实调用 renderM3Root/defaultM3Actions，但它固定向 renderM3Root 传 nil revision；
	// 只读 controller.View() 的 Dynamic 不订阅信号，Tester.Frame() 单独调用不会让旧快照刷新（当前桌面
	// 实际走 buildM3DesktopView 的 400ms ticker bump rev 做增量刷新，不走此 helper）。测试侧用
	// DynamicOn(rev.Get) 包裹真实 NewM3WindowContent，每次状态变化 bump rev 后 tt.Frame() 重跑同一真实
	// 构造函数（整树重建）以模拟 ticker 的刷新触发；不修改生产代码、不 mock Backend/Engine/Tester。
	rev := myui.NewSignal(0)
	content := ui.NewM3WindowContent(m3)
	tt := myui.NewTester(func() {
		myui.DynamicOn(func() int { return rev.Get() }, func(int) { content() })
	}, p55WindowWidth, p55WindowHeight)
	ttClosed := false
	t.Cleanup(func() {
		if !ttClosed {
			tt.Close()
		}
	})
	refresh := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	tt.Frame()

	// 1) 真实 Backend open-workspace：得到未冻结草稿与工作区视图。
	if err := m3.OpenWorkspace(env.repo); err != nil {
		t.Fatalf("m3.OpenWorkspace(%q): %v", env.repo, err)
	}
	refresh()
	v := m3.View()
	if want := env.repo; v.Workspace != want {
		t.Fatalf("打开工作区后 View.Workspace 应为 %q：%+v", want, v)
	}
	if v.ActiveSessionID != "ws-1" {
		t.Fatalf("打开工作区后应得到活动草稿 ws-1：active=%q sessions=%+v", v.ActiveSessionID, v.Sessions)
	}
	if v.Frozen {
		t.Fatalf("打开工作区只应创建未冻结草稿，不应已冻结：%+v", v)
	}

	// 2) 真实 set-work-merge auto 草稿 opt-in（未冻结），随后把 prompt 写入 controller 草稿输入。
	if err := m3.SetDefaultWorkMerge("auto"); err != nil {
		t.Fatalf("m3.SetDefaultWorkMerge(auto): %v", err)
	}
	refresh()
	v = m3.View()
	if v.WorkMerge != "auto" || v.Frozen {
		t.Fatalf("发送前应为未冻结草稿且 WorkMerge=auto：frozen=%v workMerge=%q", v.Frozen, v.WorkMerge)
	}
	m3.SetDraftInput(prompt)
	refresh()
	if got := m3.View().DraftInput; got != prompt {
		t.Fatalf("SetDraftInput 后 View.DraftInput 应保留原文：got=%q", got)
	}

	// 3) 真实 Tester 在 1024×768 点击“发送”：走默认动作→M3Controller.SubmitInput→Backend→Engine。
	_ = p55AssertTesterLayoutAt1024(t, tt, "发送前", false)
	if err := tt.Click("发送"); err != nil {
		t.Fatalf("Tester 点击“发送”失败：%v texts=%v", err, tt.Texts())
	}
	refresh()
	epAfterSend := app.Engine.Projection()
	sessAfterSend, ok := epAfterSend.Sessions["ws-1"]
	if !ok {
		t.Fatalf("Tester 点击发送后 Engine 应创建真实会话 ws-1：sessions=%+v", epAfterSend.Sessions)
	}
	if !sessAfterSend.Frozen || sessAfterSend.Merge != "auto" || sessAfterSend.FrozenRules.Merge != "auto" {
		t.Fatalf("发送后会话应冻结且 Merge/FrozenRules.Merge=auto：%+v", sessAfterSend)
	}
	runID := p55CurrentRunID(sessAfterSend)
	if runID == "" {
		t.Fatalf("发送后会话应有真实 current run：%+v", sessAfterSend)
	}

	// 4) 轮询真实 Engine/Backend/M3 状态。每轮 bump rev + tt.Frame() 重跑真实内容构造函数模拟桌面刷新；
	// 不手动提交任何命令，等待 Engine 自动 analyst→coder→reviewer→自动合并使 WP-1 Published。
	pollDeadline := time.Now().Add(90 * time.Second)
	var (
		run          engine.RunState
		haveRun      bool
		sess         engine.SessionState
		sessOK       bool
		pkg          *engine.PackageState
		bRun         *ui.RunProjection
		mRun         ui.RunView
		m3View       ui.M3View
		finishButton ui.ActionButton
		finishOK     bool
	)
	for {
		refresh()
		ep := app.Engine.Projection()
		sess, sessOK = ep.Sessions["ws-1"]
		run, haveRun = ep.Runs[runID]
		pkg = run.Packages["WP-1"]
		bRun = p55BackendSessionRun(app.Backend.Projection(), "ws-1")
		m3View = m3.View()
		mRun = p55M3SessionRun(m3View, "ws-1")
		finishButton, finishOK = p55FindButton(m3View.Buttons, ui.DetailActionFinish)
		ready := haveRun && sessOK && sess.CurrentRunID == runID &&
			run.State == "idle" && !run.Finished && !run.NeedsHuman && p55AllStepsDone(run) &&
			pkg != nil && pkg.Status == engine.PkgPublished && pkg.MergeCommit != "" &&
			bRun != nil && bRun.RunID == runID && bRun.Status == "idle" && bRun.CanFinish && bRun.FinishReason == "" &&
			mRun.RunID == runID && mRun.Status == "idle" && mRun.CanFinish && mRun.FinishReason == "" &&
			finishOK && !finishButton.Disabled && !finishButton.Hidden
		if ready {
			break
		}
		if err := ctx.Err(); err != nil {
			t.Fatalf("等待自动合并/可结束状态时 context 结束：%v；run=%+v pkg=%+v bRun=%+v mRun=%+v finish=%+v ok=%v",
				err, run, pkg, bRun, mRun, finishButton, finishOK)
		}
		if time.Now().After(pollDeadline) {
			t.Fatalf("90s 内未到达 idle/Published/CanFinish：haveRun=%v state=%q finished=%v needsHuman=%v steps=%d pkg=%+v bRun=%+v mRun=%+v finish=%+v ok=%v agent=%d",
				haveRun, run.State, run.Finished, run.NeedsHuman, len(run.Steps), pkg, bRun, mRun, finishButton, finishOK, ag.totalCalls())
		}
		time.Sleep(40 * time.Millisecond)
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("完成后 context 不应已结束：%v run=%+v pkg=%+v", err, run, pkg)
	}
	if got := len(sess.RunIDs); got != 1 {
		t.Fatalf("一次 Tester 发送应只产生 1 个真实 run：RunIDs=%v runID=%s", sess.RunIDs, runID)
	}
	if run.SessionID != "ws-1" || run.ID != runID || run.Merge != "auto" {
		t.Fatalf("Engine run 标识/自动合并模式不符：run=%+v", run)
	}
	if len(run.PackageOrder) != 1 || run.PackageOrder[0] != "WP-1" {
		t.Fatalf("PackageOrder 应恰为 [WP-1]：%v", run.PackageOrder)
	}
	if pkg.Status != engine.PkgPublished || !pkg.AutoReview || !pkg.ReviewPassed ||
		pkg.ReworkRounds != 0 || pkg.CodeVersion != 1 {
		t.Fatalf("WP-1 应自动审阅通过且经真实自动合并 Published（无人工 pending/rework）：%+v", pkg)
	}
	if pkg.ApprovedSHA == "" || pkg.MergeCommit == "" || pkg.MergeCommit == pkg.ApprovedSHA {
		t.Fatalf("自动合并应有独立真实 merge commit 与批准候选 SHA：%+v", pkg)
	}
	if pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" {
		t.Fatalf("work=auto 不应登记人工待验收 pending：%+v", pkg)
	}
	if run.MissionRef == "" || run.MissionDir == "" || run.BaseOID == "" || run.BaseOID == pkg.MergeCommit {
		t.Fatalf("自动合并应建立规范 mission 上下文且产生新提交：ref=%q dir=%q base=%q merge=%q",
			run.MissionRef, run.MissionDir, run.BaseOID, pkg.MergeCommit)
	}
	if code := p7eGitExitCode(t, env.repo, "cat-file", "-e", pkg.ApprovedSHA+"^{commit}"); code != 0 {
		t.Fatalf("批准候选 %s 应存在于真实仓库（git cat-file exit=%d）", pkg.ApprovedSHA, code)
	}
	if code := p7eGitExitCode(t, env.repo, "merge-base", "--is-ancestor", pkg.ApprovedSHA, run.MissionRef); code != 0 {
		t.Fatalf("批准候选 %s 应已合入 mission %s（git merge-base exit=%d）", pkg.ApprovedSHA, run.MissionRef, code)
	}
	if missionHead := p7eGitOut(t, env.repo, "rev-parse", run.MissionRef); missionHead != pkg.MergeCommit {
		t.Fatalf("mission 头应等于持久 MergeCommit：head=%q merge=%q", missionHead, pkg.MergeCommit)
	}
	parents := strings.Fields(p7eGitOut(t, env.repo, "rev-list", "--parents", "-n", "1", pkg.MergeCommit))
	if len(parents) != 3 || parents[0] != pkg.MergeCommit ||
		!((parents[1] == run.BaseOID && parents[2] == pkg.ApprovedSHA) ||
			(parents[1] == pkg.ApprovedSHA && parents[2] == run.BaseOID)) {
		t.Fatalf("自动合并提交应为含 base(%s)+候选(%s)两父的真实 merge commit，rev-list=%v",
			run.BaseOID, pkg.ApprovedSHA, parents)
	}
	p55AssertAgentCalls(t, ag, "自动合并完成时")
	mergeCommitBefore := pkg.MergeCommit
	approvedSHABefore := pkg.ApprovedSHA

	// 5) 自动合并完成且 Tester 显示可用“完成本次运行”：按钮在 1024×768 窗内，旧控件可达。
	refresh()
	if !tt.HasText("完成本次运行") {
		t.Fatalf("自动合并后可结束态应显示“完成本次运行”：texts=%v", tt.Texts())
	}
	_ = p55AssertTesterLayoutAt1024(t, tt, "自动合并后可结束态", true)
	ledgerBefore := p5LedgerKeys(t, env.dataRoot)
	for key := range ledgerBefore {
		if strings.Contains(key, "run.finish") || strings.HasPrefix(key, "cli-finish-") {
			t.Fatalf("点击完成前不应已有任何 run.finish 账本项：%q（ledger=%v）", key, ledgerBefore)
		}
	}
	callsBeforeFinish := ag.totalCalls()

	// 6) Tester 真实点击“完成本次运行”：默认动作→M3Controller.RunAction→Backend.finishRun→Engine.run.finish。
	if err := tt.Click("完成本次运行"); err != nil {
		t.Fatalf("Tester 点击可用的“完成本次运行”失败：%v texts=%v", err, tt.Texts())
	}
	refresh()
	epAfterFinish := app.Engine.Projection()
	finishedRun, ok := epAfterFinish.Runs[runID]
	if !ok || !finishedRun.Finished || finishedRun.State != "finished" || finishedRun.NeedsHuman {
		t.Fatalf("Tester 点击完成后真实 Engine run 必须 Finished=true/State=finished/非 needs-human：ok=%v run=%+v", ok, finishedRun)
	}
	if p := finishedRun.Packages["WP-1"]; p == nil || p.MergeCommit != mergeCommitBefore || p.ApprovedSHA != approvedSHABefore {
		t.Fatalf("finish 不得改动已自动合并的 WP-1 事实：got=%+v wantMerge=%q wantApproved=%q", p, mergeCommitBefore, approvedSHABefore)
	}
	durable := p55DurableRun(t, env.dataRoot, runID)
	if !durable.Finished || durable.State != "finished" || durable.SessionID != "ws-1" {
		t.Fatalf("ReadEngineSessions 应从磁盘读到同 run finished：%+v", durable)
	}
	bRunAfter := p55BackendSessionRun(app.Backend.Projection(), "ws-1")
	if bRunAfter == nil || bRunAfter.RunID != runID || bRunAfter.Status != "completed" || bRunAfter.CanFinish ||
		!strings.Contains(bRunAfter.FinishReason, "finished") {
		t.Fatalf("点击完成后 Backend run 应为 completed/CanFinish=false/FinishReason 含 finished：%+v", bRunAfter)
	}
	m3ViewAfter := m3.View()
	mRunAfter := p55M3SessionRun(m3ViewAfter, "ws-1")
	if mRunAfter.RunID != runID || mRunAfter.Status != "completed" || mRunAfter.CanFinish ||
		!strings.Contains(mRunAfter.FinishReason, "finished") {
		t.Fatalf("点击完成后 M3 View run 应同步 completed/禁用/含 finished：%+v", mRunAfter)
	}
	finishAfter, finishAfterOK := p55FindButton(m3ViewAfter.Buttons, ui.DetailActionFinish)
	if !finishAfterOK || !finishAfter.Disabled || !strings.Contains(finishAfter.Reason, "finished") {
		t.Fatalf("完成后保留禁用 finish 按钮及真实 finished 原因：ok=%v btn=%+v", finishAfterOK, finishAfter)
	}
	ledgerAfter := p5LedgerKeys(t, env.dataRoot)
	if len(ledgerAfter) != len(ledgerBefore)+1 {
		t.Fatalf("点击完成应使 Engine ledger 恰增 1 键：before=%d after=%d keys=%v", len(ledgerBefore), len(ledgerAfter), ledgerAfter)
	}
	added := make([]string, 0, 1)
	for key := range ledgerAfter {
		if _, ok := ledgerBefore[key]; !ok {
			added = append(added, key)
		}
	}
	if len(added) != 1 || !strings.HasPrefix(added[0], "wb-run.finish-ws-1-v") {
		t.Fatalf("新增 ledger 键应恰为 Backend finish-run 的 wb-run.finish-ws-1-v* 命令：added=%v", added)
	}
	p5AssertNoFinishCommands(t, env.dataRoot, runID)
	p55AssertAgentCalls(t, ag, "finish 点击后")
	if got := ag.totalCalls(); got != callsBeforeFinish {
		t.Fatalf("完成本 run 不得调用 Agent：before=%d after=%d", callsBeforeFinish, got)
	}

	// 7) 再 Frame：显示禁用真实原因、旧控件/布局保持；再次点击禁用按钮后 Engine/Backend/ledger/Agent 零变化。
	refresh()
	disabledText := "完成本次运行禁用：" + mRunAfter.FinishReason
	if !tt.HasText(disabledText) {
		t.Fatalf("完成后应显示 %q：texts=%v", disabledText, tt.Texts())
	}
	_ = p55AssertTesterLayoutAt1024(t, tt, "完成后禁用态", true)
	engineBeforeDisabledClick := app.Engine.Projection()
	backendBeforeDisabledClick := app.Backend.Projection()
	ledgerBeforeDisabledClick := p5LedgerKeys(t, env.dataRoot)
	callsBeforeDisabledClick := ag.totalCalls()
	_ = tt.Click("完成本次运行") // 禁用按钮不应触发任何业务动作；Tester 是否返回 disabled 错误不作强假设。
	refresh()
	if got := app.Engine.Projection(); !reflect.DeepEqual(engineBeforeDisabledClick, got) {
		t.Fatalf("完成后再次点击禁用按钮不得改 Engine：before=%+v after=%+v", engineBeforeDisabledClick, got)
	}
	if got := app.Backend.Projection(); !reflect.DeepEqual(backendBeforeDisabledClick, got) {
		t.Fatalf("完成后再次点击禁用按钮不得改 Backend：before=%+v after=%+v", backendBeforeDisabledClick, got)
	}
	if got := p5LedgerKeys(t, env.dataRoot); !reflect.DeepEqual(ledgerBeforeDisabledClick, got) {
		t.Fatalf("完成后再次点击禁用按钮不得改 ledger：before=%v after=%v", ledgerBeforeDisabledClick, got)
	}
	if got := ag.totalCalls(); got != callsBeforeDisabledClick {
		t.Fatalf("再次点击禁用按钮不得调用 Agent：before=%d after=%d", callsBeforeDisabledClick, got)
	}
	_ = p55AssertTesterLayoutAt1024(t, tt, "再次点击禁用按钮后", true)

	// 8) 可选持久化复开：先关闭 Tester/App（释放锁），同 DataRoot 重开读回 finished/completed/auto，
	// 不重跑 Agent，最后再次 Close 并核验锁已释放。
	tt.Close()
	ttClosed = true
	if err := app.Close(); err != nil {
		t.Fatalf("完成链路后 Close EngineApp: %v", err)
	}
	appClosed = true
	appAcquireLockProbe(t, env.dataRoot)
	reopenCtx, reopenCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer reopenCancel()
	reopened, err := workbench.OpenEngineApp(reopenCtx, opts)
	if err != nil {
		t.Fatalf("完成后同 DataRoot 重开 OpenEngineApp: %v", err)
	}
	reopenedClosed := false
	t.Cleanup(func() {
		if !reopenedClosed {
			_ = reopened.Close()
		}
	})
	epReopened := reopened.Engine.Projection()
	runReopened, ok := epReopened.Runs[runID]
	if !ok || !runReopened.Finished || runReopened.State != "finished" || runReopened.Merge != "auto" {
		t.Fatalf("重开后 Engine 应读回 finished/merge=auto 的 run %s：ok=%v run=%+v", runID, ok, runReopened)
	}
	sessReopened, ok := epReopened.Sessions["ws-1"]
	if !ok || !sessReopened.Frozen || sessReopened.CurrentRunID != runID || sessReopened.Merge != "auto" {
		t.Fatalf("重开后应读回冻结会话 ws-1 及 run %s：%+v", runID, sessReopened)
	}
	bRunReopened := p55BackendSessionRun(reopened.Backend.Projection(), "ws-1")
	if bRunReopened == nil || bRunReopened.RunID != runID || bRunReopened.Status != "completed" || bRunReopened.CanFinish ||
		!strings.Contains(bRunReopened.FinishReason, "finished") {
		t.Fatalf("重开后 Backend 投影应为 completed/不可结束：%+v", bRunReopened)
	}
	time.Sleep(200 * time.Millisecond)
	p55AssertAgentCalls(t, ag, "重开读回完成事实后")
	if err := reopened.Close(); err != nil {
		t.Fatalf("重开实例 Close: %v", err)
	}
	reopenedClosed = true
	appAcquireLockProbe(t, env.dataRoot)
}
