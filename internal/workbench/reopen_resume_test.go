package workbench_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"coagents/internal/engine"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

func reopenPendingMergeCard(t *testing.T, b *workbench.Backend, sessionID, packageID string) ui.CardView {
	t.Helper()
	cards, err := b.M3Cards(sessionID)
	if err != nil {
		t.Fatalf("M3Cards(%s): %v", sessionID, err)
	}
	for _, c := range cards {
		if c.Merge == nil || !c.Merge.Pending || c.Merge.Published || c.Merge.PackageID != packageID {
			continue
		}
		for _, a := range c.Actions {
			if a.Action == "merge" && a.Enabled && a.CommandKind == engine.CmdPackageMerge {
				return c
			}
		}
	}
	t.Fatalf("M3Cards(%s) 中没有 %s 的 enabled pending merge 卡: %+v", sessionID, packageID, cards)
	return ui.CardView{}
}

func reopenSubmitMerge(t *testing.T, b *workbench.Backend, sessionID, runID, packageID, commandID string) ui.CardCommandResult {
	t.Helper()
	card := reopenPendingMergeCard(t, b, sessionID, packageID)
	if card.SessionID != sessionID || card.RunID != runID || card.Merge == nil {
		t.Fatalf("%s merge 卡归属不匹配: card.SessionID=%q RunID=%q Merge=%+v", packageID, card.SessionID, card.RunID, card.Merge)
	}
	payload, err := json.Marshal(struct {
		PackageID      string `json:"packageId"`
		CandidateSHA   string `json:"candidateSha"`
		ExpectedDigest string `json:"expectedDigest"`
		Confirmed      bool   `json:"confirmed"`
		Reason         string `json:"reason"`
		Actor          string `json:"actor"`
	}{
		PackageID:      card.Merge.PackageID,
		CandidateSHA:   card.Merge.CandidateSHA,
		ExpectedDigest: card.Merge.ExpectedDigest,
		Confirmed:      true,
		Reason:         fmt.Sprintf("重开恢复测试：已核对 %s 待验收候选与摘要，确认合并", packageID),
		Actor:          "local-user",
	})
	if err != nil {
		t.Fatalf("编码 %s package.merge payload: %v", packageID, err)
	}
	res, err := b.SubmitCardCommand(context.Background(), ui.CardCommand{
		ID: commandID, SessionID: sessionID, RunID: runID, Kind: engine.CmdPackageMerge, Payload: payload,
	})
	if err != nil {
		t.Fatalf("%s package.merge 返回错误: err=%v res=%+v", packageID, err, res)
	}
	if !res.Accepted || res.Duplicate || res.Status != "published" {
		t.Fatalf("%s package.merge 应恰被接受一次并发布: %+v", packageID, res)
	}
	return res
}

// TestReopenAwaitingMergeResumesDownstreamAfterManualMerge 覆盖真实 OpenEngineApp 重开场景：
// RunEngineTurn 在 WP-1 待人工合并/WP-2 queued 时退出后，重新经 OpenEngineApp（DisableAutoResumeQueued=true）
// 打开同一数据根，WP-2 的未启动依赖 initial 必须仍为 queued（不自动执行），WP-1 仍 passed；
// 随后经真实 Backend.SubmitCardCommand 确认合并 WP-1，Engine 必须自动放行/执行 WP-2 写者、自动提交、
// 自动审阅至 pending；再确认合并 WP-2，最终两包 published、5 步 done、无 needs-human。
func TestReopenAwaitingMergeResumesDownstreamAfterManualMerge(t *testing.T) {
	env := newAppTestEnv(t, "should not be used")
	ag := newP7eCLIMultiAgent()
	opts := p5OptionsWithAgent(env, ag)
	opts.MissionRef = ""

	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	res, err := workbench.RunEngineTurn(ctx, workbench.EngineRunRequest{
		Dir: env.repo, Role: "analyst",
		Prompt: "请产出两包 depends 链并在 WP-1 待人工合并时退出（重开恢复测试）",
		App:    opts,
	})
	if err != nil || res == nil || res.Outcome != workbench.EngineRunAwaitingMerge {
		t.Fatalf("首轮应真实返回 awaiting-merge: err=%v res=%+v", err, res)
	}
	if res.RunID == "" || res.SessionID == "" {
		t.Fatalf("awaiting-merge 结果缺少 run/session: %+v", res)
	}
	if got := ag.totalCalls(); got != 3 {
		t.Fatalf("首轮应恰调用 analyst/WP-1 writer/WP-1 reviewer 3 次，实际 %d", got)
	}

	reopened, oerr := workbench.OpenEngineApp(context.Background(), opts)
	if oerr != nil {
		t.Fatalf("awaiting-merge 后重开 OpenEngineApp 失败: %v", oerr)
	}
	defer func() {
		if reopened != nil {
			_ = reopened.Close()
		}
	}()

	run, ok := reopened.Engine.Projection().Runs[res.RunID]
	if !ok {
		t.Fatalf("重开后找不到 run %s", res.RunID)
	}
	if run.Finished || run.NeedsHuman {
		t.Fatalf("重开后干净 awaiting run 不应 finished/needs-human: %+v", run)
	}
	wp1, wp2 := run.Packages["WP-1"], run.Packages["WP-2"]
	if wp1 == nil || wp1.Status != engine.PkgPassed || !wp1.ReviewPassed || wp1.PendingDigest == "" || wp1.PendingCandidateSHA == "" {
		t.Fatalf("重开后 WP-1 应保持 passed/pending: %+v", wp1)
	}
	if wp2 == nil || wp2.Status != engine.PkgRunning {
		t.Fatalf("重开后 WP-2 在等待依赖时 PackageState 应保持 running: %+v", wp2)
	}
	wp2Step := p7eFindInitialStep(run, "WP-2")
	if wp2Step == nil {
		t.Fatalf("重开后缺少 WP-2 initial 步骤: StepOrder=%v", run.StepOrder)
	}
	if wp2Step.Status != engine.StepQueued || wp2Step.CancelRequested {
		t.Fatalf("重开后 WP-2 未启动依赖 initial 应保持 queued 且未取消（不得转 interrupted）: %+v", wp2Step)
	}
	if len(run.Steps) != 4 {
		t.Fatalf("重开本身不应派发新步骤，应仍为 4 步: %d", len(run.Steps))
	}
	// 重开不得自动启动 WP-2：无依赖发布时仍 queued，Fake Agent 调用数不能增加。
	time.Sleep(150 * time.Millisecond)
	if got := ag.totalCalls(); got != 3 {
		t.Fatalf("重开本身不得自动执行 WP-2（Agent 调用应从 3 不变），实际 %d", got)
	}

	// 真实 Backend 提交 WP-1 package.merge。
	reopenSubmitMerge(t, reopened.Backend, res.SessionID, res.RunID, "WP-1", "reopen-resume-merge-WP-1")

	// 等待 WP-2 由真实 Engine 调度器自动放行、写者/审阅者完成并登记 pending。
	deadline := time.Now().Add(30 * time.Second)
	var latest engine.RunState
	for {
		latest = reopened.Engine.Projection().Runs[res.RunID]
		p := latest.Packages["WP-2"]
		if p != nil && p.Status == engine.PkgPassed && p.ReviewPassed && p.PendingDigest != "" && p.PendingCandidateSHA != "" {
			break
		}
		if latest.NeedsHuman || latest.Finished {
			t.Fatalf("重开合并 WP-1 后 WP-2 未正常 pending，反而 needs-human/finished: run=%+v WP-2=%+v", latest, p)
		}
		if time.Now().After(deadline) {
			t.Fatalf("重开合并 WP-1 后 WP-2 未自动执行并审阅通过（calls: analyst=%d coder=%d reviewer=%d）: run=%+v WP-2=%+v",
				ag.callCount("analyst.analyst"), ag.callCount("coder.coder"), ag.callCount("reviewer.reviewer"), latest, p)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := ag.callCount("analyst.analyst"); got != 1 {
		t.Fatalf("WP-2 自动执行不应重跑 analyst: %d", got)
	}
	if got := ag.callCount("coder.coder"); got != 2 {
		t.Fatalf("重开合并 WP-1 后应自动执行同成员 WP-2 writer（coder 总计 2 次），实际 %d", got)
	}
	if got := ag.callCount("reviewer.reviewer"); got != 2 {
		t.Fatalf("WP-2 应自动派发真实 reviewer（总计 2 次），实际 %d", got)
	}
	wp2 = latest.Packages["WP-2"]
	if wp2.CodeVersion != 1 || wp2.ReviewCandidateSHA != wp2.PendingCandidateSHA || wp2.PendingDigest == "" {
		t.Fatalf("WP-2 应经真实写者/审阅者生成新候选并登记 pending: %+v", wp2)
	}
	if got := len(latest.Steps); got != 5 {
		t.Fatalf("WP-2 写者+审阅者完成后应共 5 步，实际 %d", got)
	}
	// 等 WP-2 审阅步骤落盘完成、run 回 idle 后再确认第二次合并。
	idleDeadline := time.Now().Add(10 * time.Second)
	for {
		latest = reopened.Engine.Projection().Runs[res.RunID]
		if latest.State == "idle" && !latest.NeedsHuman && !latest.Finished {
			break
		}
		if time.Now().After(idleDeadline) {
			t.Fatalf("WP-2 passed 后 run 应回到 idle 再合并: state=%q needsHuman=%v", latest.State, latest.NeedsHuman)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 真实 Backend 提交 WP-2 package.merge，完成整条重开恢复链。
	reopenSubmitMerge(t, reopened.Backend, res.SessionID, res.RunID, "WP-2", "reopen-resume-merge-WP-2")
	pubDeadline := time.Now().Add(15 * time.Second)
	for {
		latest = reopened.Engine.Projection().Runs[res.RunID]
		p1, p2 := latest.Packages["WP-1"], latest.Packages["WP-2"]
		if p1 != nil && p1.Status == engine.PkgPublished && p1.MergeCommit != "" &&
			p2 != nil && p2.Status == engine.PkgPublished && p2.MergeCommit != "" && p2.MergeCommit != p1.MergeCommit {
			break
		}
		if latest.NeedsHuman || latest.Finished {
			t.Fatalf("WP-2 合并后 run 不应 needs-human/finished: %+v", latest)
		}
		if time.Now().After(pubDeadline) {
			t.Fatalf("WP-2 package.merge 后两包未 published: WP-1=%+v WP-2=%+v", p1, p2)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if latest.NeedsHuman || latest.Finished {
		t.Fatalf("最终应未 needs-human/未自动 finished（awaiting manual finish 可显式结束）: %+v", latest)
	}
	for _, id := range latest.StepOrder {
		if s := latest.Steps[id]; s == nil || s.Status != engine.StepDone {
			t.Fatalf("最终所有 5 步均应 done: step=%s", id)
		}
	}
	if got := ag.totalCalls(); got != 5 {
		t.Fatalf("整条重开恢复链应恰调用 Agent 5 次（analyst+2 writer+2 reviewer），实际 %d", got)
	}
	p5AssertNoFinishCommands(t, env.dataRoot, res.RunID)

	if cerr := reopened.Close(); cerr != nil {
		t.Fatalf("reopened.Close: %v", cerr)
	}
	reopened = nil
	appAcquireLockProbe(t, env.dataRoot)
}
