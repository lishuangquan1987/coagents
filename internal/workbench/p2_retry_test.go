package workbench_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/engine"
	"coagents/internal/store"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

// p2FailStoreRenameOnce 通过 store.Hooks.BeforeRename 对指定 run 的某个目标文件注入一次写失败；
// 返回命中计数（应恰为 1）。测试结束/显式清除后恢复无 hook。
func p2FailStoreRenameOnce(t *testing.T, f *fixture, baseName, runID string) *atomic.Int64 {
	t.Helper()
	var hits atomic.Int64
	f.st.SetHooks(store.Hooks{BeforeRename: func(path string) error {
		if filepath.Base(path) != baseName {
			return nil
		}
		if !strings.Contains(filepath.ToSlash(path), "/"+runID+"/") {
			return nil
		}
		if hits.Add(1) == 1 {
			return errors.New("workbench test: injected BeforeRename failure for " + runID + "/" + baseName)
		}
		return nil
	}})
	t.Cleanup(func() { f.st.SetHooks(store.Hooks{}) })
	return &hits
}

// TestP2StartTransientFailureKeepsDraftThenRetrySucceeds 覆盖 I2（session.start 失败回滚）的 workbench
// 集成 + I1（缓存失败重试）的 start 路径：
//   - 首次 session.start 在 prepareRun 写新 run 的 meta.json 时经 store hook 失败一次 → SubmitInput 返回错误；
//     Engine 回滚后 Projection 无 ws-1 session/run/run 目录、Runner 0，Backend Projection 仍显示 ws-1 未冻结
//     草稿（ActiveSessionID=ws-1、Frozen=false、Run=nil，不出现同 ID 僵尸冻结会话遮蔽 draft）；
//   - 清除 hook 后原样重试同一文本/SessionID：首次用确定性 ID 命中 Engine 缓存的失败结果（Duplicate=true、
//     Accepted=false、err=nil），workbench 换新鲜 attempt ID 重提一次 → 成功且只创建 1 个 run/1 次 Runner；
//     feed 用户原文+结果、sealed prompt 逐字节、M3StepPrompt/DetailReader 可读回。
func TestP2StartTransientFailureKeepsDraftThenRetrySucceeds(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	b := p2Backend(t, f,
		workbench.WithGlobalDir(t.TempDir()),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
	)
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	raw := "失败后重试的首条\n原文 "
	epBefore := f.eng.Projection()
	renameHits := p2FailStoreRenameOnce(t, f, "meta.json", "ws-1-run-1")
	err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: raw})
	if err == nil {
		t.Fatal("注入新 run meta 写失败后 SubmitInput 必须返回错误")
	}
	if !strings.Contains(err.Error(), "injected BeforeRename failure") {
		t.Fatalf("错误应保留注入的 store 写失败根因，实际 %v", err)
	}
	if got := renameHits.Load(); got != 1 {
		t.Fatalf("BeforeRename 注入应恰命中目标 run 的 meta.json 一次，实际 %d", got)
	}

	// I2：Engine 必须回滚本次新建的 session/run/磁盘状态；Projection 不得留下同 ID 僵尸冻结会话。
	epFail := f.eng.Projection()
	if epFail.Version != epBefore.Version {
		t.Fatalf("失败的 session.start 不得推进 Engine Version：before=%d after=%d", epBefore.Version, epFail.Version)
	}
	if _, ok := epFail.Sessions["ws-1"]; ok {
		t.Fatalf("失败后 Engine Projection 不得留下僵尸 session ws-1：%+v", epFail.Sessions)
	}
	if len(epFail.Sessions) != 0 || len(epFail.Runs) != 0 {
		t.Fatalf("失败后 Engine Projection 应为空（sessions=%v runs=%v）", epFail.Sessions, epFail.Runs)
	}
	if _, err := os.Stat(filepath.Join(f.storeRoot, "runs", "ws-1-run-1")); !os.IsNotExist(err) {
		t.Fatalf("失败后不应留下 run 目录 runs/ws-1-run-1（僵尸磁盘残留，stat err=%v）", err)
	}
	if _, err := os.Stat(filepath.Join(f.storeRoot, "sessions", "ws-1.json")); !os.IsNotExist(err) {
		t.Fatalf("失败后不应留下 session 文件 sessions/ws-1.json（stat err=%v）", err)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("失败的 session.start 不得触发 Runner，实际 %d", got)
	}
	// workbench 侧：失败后仍是 ws-1 草稿（draft 保留、内容不变），而不是被僵尸冻结会话遮蔽。
	pFail := b.Projection()
	if pFail.ActiveSessionID != "ws-1" || len(pFail.Sessions) != 1 {
		t.Fatalf("失败后 Projection 应仍只有草稿 ws-1（不得出现僵尸冻结会话）：active=%q sessions=%+v", pFail.ActiveSessionID, pFail.Sessions)
	}
	dFail := p2FindSession(t, pFail, "ws-1")
	if dFail.Frozen || dFail.Closed || dFail.Run != nil || dFail.DefaultRole != "analyst" {
		t.Fatalf("失败后 ws-1 应仍是未冻结、无 run 的草稿，默认角色保留：%+v", dFail)
	}
	if dFail.ID != pFail.Sessions[0].ID {
		t.Fatalf("草稿应是唯一会话：%+v", pFail.Sessions)
	}

	// 清除注入故障，原样重试同一文本/同一 SessionID：
	// 第一次用原确定性 ID 会命中 Engine ledger 缓存的失败结果（Duplicate=true/Accepted=false/err=nil），
	// workbench 仅在此时换新鲜 attempt ID 重提一次；成功只建 1 个 run、只执行 1 次 Runner。
	f.st.SetHooks(store.Hooks{})
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: raw}); err != nil {
		t.Fatalf("清除故障后原样重试 SubmitInput 应成功（缓存失败重放须换新 attempt ID）: %v", err)
	}
	runID, runState := p2CurrentRun(t, f, "ws-1")
	step := p2StepByKind(t, runState, engine.StepKindInitial)
	p2WaitStep(t, f, runID, step.ID, engine.StepDone)
	epOK := f.eng.Projection()
	if len(epOK.Sessions) != 1 || len(epOK.Runs) != 1 {
		t.Fatalf("重试成功后应恰有 1 个 session、1 个 run（不得重复建 run）：sessions=%d runs=%d", len(epOK.Sessions), len(epOK.Runs))
	}
	sess, ok := epOK.Sessions["ws-1"]
	if !ok || !sess.Frozen || len(sess.RunIDs) != 1 || sess.RunIDs[0] != "ws-1-run-1" || sess.CurrentRunID != "ws-1-run-1" {
		t.Fatalf("重试成功后 ws-1 应为单个 run 的冻结会话：%+v", sess)
	}
	runOK := epOK.Runs[runID]
	if len(runOK.StepOrder) != 1 {
		t.Fatalf("重试成功后首个 run 应只有一个 initial step：%v", runOK.StepOrder)
	}
	stepOK := runOK.Steps[step.ID]
	if stepOK == nil || stepOK.Kind != engine.StepKindInitial || stepOK.Status != engine.StepDone || stepOK.MemberID != p2AnalystMember || stepOK.Prompt != raw {
		t.Fatalf("重试成功的首步应完成且 prompt 逐字节等于原文：%+v", stepOK)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("失败重试只应实际执行 1 次 Runner，实际 %d", got)
	}
	msgs, auth, ferr := b.M3SessionFeed("ws-1")
	if ferr != nil || !auth || len(msgs) != 2 {
		t.Fatalf("重试成功后权威 feed 应为 2 条：auth=%v err=%v msgs=%d", auth, ferr, len(msgs))
	}
	if u := p2FeedByID(t, msgs, "feed-user-"+runID); u.Author != "user" || u.Body != raw {
		t.Fatalf("重试成功后用户 feed 应逐字节保留原文：%+v", u)
	}
	if r := p2FeedByID(t, msgs, "feed-result-"+step.ID); r.Author != p2AnalystMember || r.Body != "done initial" {
		t.Fatalf("重试成功后结果 feed 应来自真实 Engine：%+v", r)
	}
	if got, ok := b.M3StepPrompt(runID, step.ID); !ok || got != raw {
		t.Fatalf("重试成功后 sealed prompt 应逐字节可读：ok=%v got=%q", ok, got)
	}
	pOK := b.Projection()
	if pOK.ActiveSessionID != "ws-1" || len(pOK.Sessions) != 1 {
		t.Fatalf("重试成功后 Projection 应只有同 ID 冻结会话：active=%q sessions=%+v", pOK.ActiveSessionID, pOK.Sessions)
	}
	if s := p2FindSession(t, pOK, "ws-1"); !s.Frozen || s.Run == nil || s.Run.RunID != runID || s.Run.Status != "idle" {
		t.Fatalf("重试成功后 Projection 应映射冻结会话与 idle run：%+v", s)
	}
}

// TestP2ContinueTransientFailureRetryCreatesSingleRun 覆盖 I1 的 session.continue 路径：
// 首次续聊在新 run 的 meta 写（store hook）失败一次 → SubmitInput 返回错误，RunIDs/Runs/Runner 均不新增；
// 清除 hook 后原样重试同文本 → 命中缓存失败结果后换尝试 ID 重提一次 → 成功且只追加一个 run、Runner 一次；
// 两 run 共存、feed 用户原文/结果、sealed prompt、旧 run 不受影响。
func TestP2ContinueTransientFailureRetryCreatesSingleRun(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	b := p2Backend(t, f,
		workbench.WithGlobalDir(t.TempDir()),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
	)
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	raw1 := "首轮输入\n"
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: raw1}); err != nil {
		t.Fatalf("首条 SubmitInput: %v", err)
	}
	run1, run1State := p2CurrentRun(t, f, "ws-1")
	step1 := p2StepByKind(t, run1State, engine.StepKindInitial)
	p2WaitStep(t, f, run1, step1.ID, engine.StepDone)
	if got := hits.Load(); got != 1 {
		t.Fatalf("前置：首轮应执行 1 次 Runner，实际 %d", got)
	}

	epBefore := f.eng.Projection()
	raw2 := "第二轮失败后重试\r\n原文 "
	renameHits := p2FailStoreRenameOnce(t, f, "meta.json", "ws-1-run-2")
	err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: raw2})
	if err == nil {
		t.Fatal("注入续聊新 run meta 写失败后 SubmitInput 必须返回错误")
	}
	if !strings.Contains(err.Error(), "injected BeforeRename failure") {
		t.Fatalf("错误应保留注入的 store 写失败根因，实际 %v", err)
	}
	if got := renameHits.Load(); got != 1 {
		t.Fatalf("BeforeRename 注入应恰命中 ws-1-run-2/meta.json 一次，实际 %d", got)
	}

	// 失败不新增第二个 run，不执行 Runner，不推进 Version；本地仍为冻结空闲 ws-1。
	epFail := f.eng.Projection()
	if epFail.Version != epBefore.Version {
		t.Fatalf("失败的 session.continue 不得推进 Engine Version：before=%d after=%d", epBefore.Version, epFail.Version)
	}
	sessFail := epFail.Sessions["ws-1"]
	if len(sessFail.RunIDs) != 1 || sessFail.RunIDs[0] != run1 || sessFail.CurrentRunID != run1 {
		t.Fatalf("失败的续聊不得追加 run：runIDs=%v current=%q", sessFail.RunIDs, sessFail.CurrentRunID)
	}
	if len(epFail.Runs) != 1 {
		t.Fatalf("失败的续聊不得在投影中留下第二个 run：%v", epFail.Runs)
	}
	if _, ok := epFail.Runs["ws-1-run-2"]; ok {
		t.Fatal("失败的续聊不得留下 ws-1-run-2 投影")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("失败的续聊不得执行 Runner：before=1 after=%d", got)
	}
	pFail := b.Projection()
	if pFail.ActiveSessionID != "ws-1" || len(pFail.Sessions) != 1 {
		t.Fatalf("失败的续聊后 Projection 应仍为 ws-1：%+v", pFail)
	}
	if run := p2FindSession(t, pFail, "ws-1").Run; run == nil || run.RunID != run1 || run.Status != "idle" {
		t.Fatalf("失败的续聊后应仍显示首个已完成 run（idle）：%+v", run)
	}

	// 清除故障后原样重试同文本：命中缓存失败 → 新 attempt ID 重提一次 → 成功且只新增 1 个 run。
	f.st.SetHooks(store.Hooks{})
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: raw2}); err != nil {
		t.Fatalf("清除故障后原样重试续聊应成功（缓存失败重放须换新 attempt ID）: %v", err)
	}
	epOK := f.eng.Projection()
	sessOK := epOK.Sessions["ws-1"]
	if len(sessOK.RunIDs) != 2 || sessOK.RunIDs[0] != run1 || sessOK.RunIDs[1] != "ws-1-run-2" || sessOK.CurrentRunID != "ws-1-run-2" {
		t.Fatalf("重试成功后应恰追加一个 run ws-1-run-2：runIDs=%v current=%q", sessOK.RunIDs, sessOK.CurrentRunID)
	}
	if len(epOK.Runs) != 2 {
		t.Fatalf("重试成功后应共有 2 个 run，实际 %d：%v", len(epOK.Runs), epOK.Runs)
	}
	run2 := epOK.Runs["ws-1-run-2"]
	if len(run2.StepOrder) != 1 {
		t.Fatalf("重试成功的续聊 run 应只有一个 continue step：%v", run2.StepOrder)
	}
	step2 := run2.Steps[run2.StepOrder[0]]
	if step2.Kind != engine.StepKindContinue || step2.MemberID != p2AnalystMember || step2.Prompt != raw2 {
		t.Fatalf("重试成功的续聊步骤应为 analyst 的 continue 且 prompt 逐字节等于原文：%+v", step2)
	}
	p2WaitStep(t, f, run2.ID, step2.ID, engine.StepDone)
	epEnd := f.eng.Projection()
	if len(epEnd.Runs) != 2 || len(epEnd.Sessions["ws-1"].RunIDs) != 2 {
		t.Fatalf("重试后不得再产生第三个 run：runs=%d runIDs=%v", len(epEnd.Runs), epEnd.Sessions["ws-1"].RunIDs)
	}
	if s := epEnd.Runs[run1].Steps[step1.ID]; s == nil || s.Status != engine.StepDone {
		t.Fatalf("重试续聊不得改动旧 run 的完成步骤：%+v", s)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("两轮实际执行应恰为 2 次 Runner（失败重试不重复执行），实际 %d", got)
	}

	msgs, auth, ferr := b.M3SessionFeed("ws-1")
	if ferr != nil || !auth || len(msgs) != 4 {
		t.Fatalf("两轮权威 feed 应共 4 条：auth=%v err=%v msgs=%d", auth, ferr, len(msgs))
	}
	if u := p2FeedByID(t, msgs, "feed-user-ws-1-run-2"); u.Author != "user" || u.Kind != engine.KindUserInput || u.Body != raw2 {
		t.Fatalf("重试续聊的用户 feed 应逐字节保留原文：%+v", u)
	}
	if r := p2FeedByID(t, msgs, "feed-result-"+step2.ID); r.Author != p2AnalystMember || r.Body != "done continue" || r.RunID != "ws-1-run-2" {
		t.Fatalf("重试续聊的结果 feed 应来自真实 Engine：%+v", r)
	}
	if got, ok := b.M3StepPrompt("ws-1-run-2", step2.ID); !ok || got != raw2 {
		t.Fatalf("重试续聊的 sealed prompt 应逐字节可读：ok=%v got=%q", ok, got)
	}
	if got := p2FeedByID(t, msgs, "feed-user-"+run1).Body; got != raw1 {
		t.Fatalf("重试续聊不得改动 run1 的 feed 原文：%q", got)
	}
}

// TestP2CancelTransientFailureRetrySucceeds 覆盖 I1 的 cancel 路径：取消首次失败后原样重试成功且不重复执行。
//
// 注入方式说明：cancel 的 store.BeforeRename 只会命中 AddTombstone（位于 scope 已 RequestCancel 之后），
// 若在那里失败会留下 scope Cancelling，Engine 的 reserveScopeTombstone 重试会拒绝复用墓碑（属 Engine 的
// cancel 原子性边界，不在 workbench 范围）。因此这里在取消前给 Engine 的 BarrierStore 正式 store 设置一次性
// BeforeWriteIntent 失败 hook（通过已导出的 ScopeManager().Store().FormalStore()，不改 Engine 代码）：首次
// cancel 在 reserveScopeTombstone 写 scope 意图之前失败，磁盘/内存/scope 均未推进、无 Cancelling 残留；
// 清除 hook 后原样重试 → 原确定性 ID 命中 Engine 缓存失败结果，workbench 换新 attempt ID 重提一次 → 成功；
// 步骤仍只有 1 个、Runner 仍只执行 1 次，保持 cancelling/未伪停证。
func TestP2CancelTransientFailureRetrySucceeds(t *testing.T) {
	hits := &atomic.Int64{}
	gateToken := "P2-GATE-CANCEL-RETRY"
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var once sync.Once
	releaseRunner := func() { once.Do(func() { close(release) }) }
	defer releaseRunner()
	f := newFixtureWithRunner(t, hits, p2GatedRunner(hits, started, p2Gate{token: gateToken, release: release}))
	b := p2Backend(t, f,
		workbench.WithGlobalDir(t.TempDir()),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
	)
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace(role=analyst): %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "阻塞的只读步骤 " + gateToken}); err != nil {
		t.Fatalf("submit-input(gated analyst): %v", err)
	}
	run1, runState := p2CurrentRun(t, f, "ws-1")
	step := p2StepByKind(t, runState, engine.StepKindInitial)
	if step.MemberID != p2AnalystMember || step.RoleID != "analyst" {
		t.Fatalf("前置：应为只读 analyst 成员的步骤：%+v", step)
	}
	p2WaitStep(t, f, run1, step.ID, engine.StepRunning)
	select {
	case <-started:
	case <-time.After(p2WaitTimeout):
		t.Fatal("等待 gated Runner 启动超时")
	}

	// 首次取消：BarrierStore 的 Reserve 在写任何 scope 意图之前失败一次 → 明确返回错误，状态不推进。
	barrier := f.eng.ScopeManager().Store().FormalStore()
	var reserveFail atomic.Int64
	barrier.SetHooks(store.Hooks{BeforeWriteIntent: func() error {
		if reserveFail.Add(1) == 1 {
			return errors.New("workbench test: injected barrier BeforeWriteIntent failure")
		}
		return nil
	}})
	t.Cleanup(func() { barrier.SetHooks(store.Hooks{}) })
	epBefore := f.eng.Projection()
	err := b.Submit(ui.Command{Kind: "cancel", SessionID: "ws-1", Fields: map[string]string{"runId": run1}})
	if err == nil {
		t.Fatal("注入 scope 预留意图写失败后 cancel 必须返回错误")
	}
	if !strings.Contains(err.Error(), "injected barrier BeforeWriteIntent failure") {
		t.Fatalf("取消错误应保留注入的 scope 意图写失败根因，实际 %v", err)
	}
	if got := reserveFail.Load(); got != 1 {
		t.Fatalf("BarrierStore BeforeWriteIntent 注入应恰命中一次，实际 %d", got)
	}
	// 失败发生在 reserveScopeTombstone 内、scope/内存/磁盘均未推进：投影必须仍是 running 且无取消请求。
	epMid := f.eng.Projection()
	if epMid.Version != epBefore.Version {
		t.Fatalf("失败的 cancel 不得推进 Engine Version：before=%d after=%d", epBefore.Version, epMid.Version)
	}
	if s := epMid.Runs[run1].Steps[step.ID]; s == nil || s.Status != engine.StepRunning || s.CancelRequested {
		t.Fatalf("scope 预留失败后步骤应仍为 running 且未取消：%+v", s)
	}
	if len(epMid.Runs) != 1 || len(epMid.Runs[run1].StepOrder) != 1 {
		t.Fatalf("失败的 cancel 不得新建 run/step：runs=%d stepOrder=%v", len(epMid.Runs), epMid.Runs[run1].StepOrder)
	}
	pMid := b.Projection()
	if r := p2FindSession(t, pMid, "ws-1").Run; r == nil || r.Status != "running" || r.Stopped || r.StopEvidence != "" {
		t.Fatalf("scope 预留失败后 Projection 应仍为 running、无取消/停证：%+v", r)
	}
	if liveMid, claimsMid, _, _, _ := b.M3StepDetail(run1, p2AnalystMember, step.ID, engine.DetailFilterAll, 1, 50); liveMid.Status != "running" || !claimsMid.AllowCancel {
		t.Fatalf("scope 预留失败后 running 详情应仍允许取消：live=%+v claims=%+v", liveMid, claimsMid)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("取消失败尝试不得完成/重复执行 Runner，实际 %d", got)
	}

	// 清除故障后原样重试：确定性 ID 命中 Engine 缓存的失败结果 → 换新 attempt ID 重提一次 → 成功。
	barrier.SetHooks(store.Hooks{})
	if err := b.Submit(ui.Command{Kind: "cancel", SessionID: "ws-1", Fields: map[string]string{"runId": run1}}); err != nil {
		t.Fatalf("清除故障后原样重试 cancel 应成功（缓存失败重放须换新 attempt ID）: %v", err)
	}
	epAfter := f.eng.Projection()
	if s := epAfter.Runs[run1].Steps[step.ID]; s == nil || s.Status != engine.StepCancelling || !s.CancelRequested {
		t.Fatalf("重试成功后真实步骤应为 cancelling/CancelRequested：%+v", s)
	}
	if len(epAfter.Runs) != 1 || len(epAfter.Runs[run1].StepOrder) != 1 {
		t.Fatalf("取消失败重试不得新建 run/step：runs=%d stepOrder=%v", len(epAfter.Runs), epAfter.Runs[run1].StepOrder)
	}
	if s := epAfter.Runs[run1].Steps[step.ID]; s.StopFacts != nil && s.StopFacts.ProvenStopped() {
		t.Fatalf("取消请求不得伪造停止证明：%+v", s.StopFacts)
	}
	pAfter := b.Projection()
	if r := p2FindSession(t, pAfter, "ws-1").Run; r == nil || r.Status != "cancelling" || r.Stopped || r.StopEvidence != "" ||
		r.ProcessTreeReaped || r.OutputsClosed || r.ToolsStopped || r.EffectsStopped {
		t.Fatalf("重试成功后 Projection 应保守映射 cancelling、无伪停证：%+v", r)
	}
	live, claims, _, _, _ := b.M3StepDetail(run1, p2AnalystMember, step.ID, engine.DetailFilterAll, 1, 50)
	if live.Status != "cancelling" || claims.AllowCancel || strings.TrimSpace(claims.CancelReason) == "" {
		t.Fatalf("cancelling step 详情应禁用取消并说明原因：live=%+v claims=%+v", live, claims)
	}

	releaseRunner()
	p2WaitStep(t, f, run1, step.ID, engine.StepCancelled)
	if s := f.eng.Projection().Runs[run1].Steps[step.ID]; s.StopFacts != nil && s.StopFacts.ProvenStopped() {
		t.Fatalf("取消终态也不得伪造 ProvenStopped：%+v", s.StopFacts)
	}
	if run := p2FindSession(t, b.Projection(), "ws-1").Run; run == nil || run.Status != "cancelling" || run.Stopped {
		t.Fatalf("取消终态（停止未证实）应仍显示 cancelling：%+v", run)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("取消失败重试不得重复执行步骤：Runner 应恰调用 1 次，实际 %d", got)
	}
}

// TestP2StartFeedFailureReconcilesDraftWithFrozenSession 覆盖「session.start 返回错误但 Engine 保留
// 冻结 needs-human 会话」的 workbench 行为（首条输入 feed 写失败，与 session.continue 同约定）：
// store hook 在 Freeze 快照写前把新 run 的 feed.jsonl 换成目录 → 首次 submit-input 返回错误；
// 断言 Runner 0 次、Engine 确有 ws-1 冻结会话与 needs-human run/step；Backend Projection 显示该真实
// 冻结会话（active=ws-1、仅此一个会话、Run.Status=needs-human）。草稿已从本地草稿表删除由同包 internal
// 测试 TestP2SubmitInputFeedFailureConsumesSupersededDraftAndKeepsOthers 直接断言（外部 Projection 会
// 跳过同 ID 草稿，无法单独证明删除发生）。
func TestP2StartFeedFailureReconcilesDraftWithFrozenSession(t *testing.T) {
	var hits atomic.Int64
	f := newFixtureWithRunner(t, &hits, continueAwareRunner(&hits))
	b := p2Backend(t, f,
		workbench.WithGlobalDir(t.TempDir()),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
	)
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	raw := "首条输入 feed 写失败后仍须显示真实 needs-human 会话\n"
	feedPath := filepath.Join(f.storeRoot, "runs", "ws-1-run-1", "feed.jsonl")
	var injectHits atomic.Int64
	f.st.SetHooks(store.Hooks{BeforeRename: func(path string) error {
		if !strings.Contains(filepath.ToSlash(path), "/snapshots/") {
			return nil
		}
		if injectHits.Add(1) != 1 {
			return nil
		}
		if err := os.Remove(feedPath); err != nil {
			return fmt.Errorf("workbench test: 注入 feed 写失败（移除空 feed.jsonl）: %w", err)
		}
		if err := os.MkdirAll(feedPath, 0o700); err != nil {
			return fmt.Errorf("workbench test: 注入 feed 写失败（目录占用）: %w", err)
		}
		return nil
	}})
	err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: raw})
	f.st.SetHooks(store.Hooks{})
	if err == nil {
		t.Fatal("首条输入 feed 写失败时 SubmitInput 必须返回错误，不得表现为成功")
	}
	if got := injectHits.Load(); got != 1 {
		t.Fatalf("feed 写失败注入应恰命中目标 run 的 snapshot 写前钩子一次，实际 %d", got)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("feed 写失败不得启动 Runner，实际调用 %d 次", got)
	}

	ep := f.eng.Projection()
	sess, ok := ep.Sessions["ws-1"]
	if !ok || !sess.Frozen || len(sess.RunIDs) != 1 || sess.RunIDs[0] != "ws-1-run-1" {
		t.Fatalf("Engine 应保留本次冻结会话 ws-1 与首个 run：%+v", ep.Sessions)
	}
	run, ok := ep.Runs["ws-1-run-1"]
	if !ok || !run.NeedsHuman || run.State != "needs-human" || len(run.StepOrder) != 1 {
		t.Fatalf("Engine run 应如实为 needs-human 且含首步：%+v", ep.Runs)
	}
	if s := run.Steps[run.StepOrder[0]]; s == nil || s.Status != engine.StepNeedsHuman || s.CancelRequested {
		t.Fatalf("首步应如实为 needs-human 且未请求取消：%+v", s)
	}

	// workbench 对账：草稿已真实冻结为 Engine 会话，Projection 只能显示这一个真实会话（active=ws-1），
	// 并保留 needs-human 事实；不把仍留着的草稿显示成可编辑草稿。
	p := b.Projection()
	if p.ActiveSessionID != "ws-1" || len(p.Sessions) != 1 {
		t.Fatalf("feed 写失败后 Projection 应只有一个真实冻结会话 ws-1（active=ws-1）：active=%q sessions=%+v", p.ActiveSessionID, p.Sessions)
	}
	s := p2FindSession(t, p, "ws-1")
	if !s.Frozen || s.Closed || s.Run == nil || s.Run.RunID != "ws-1-run-1" || s.Run.Status != "needs-human" {
		t.Fatalf("Projection 应映射真实冻结 needs-human 会话/run，而不是未冻结草稿：%+v", s)
	}
}
