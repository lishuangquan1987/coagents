package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/worktree"
)

func t13ProvenStopFacts() agent.StopFacts {
	return agent.StopFacts{
		Requested: true, DeliveryReceipt: true, ProcessTreeReaped: true, ClosedOutputs: true,
		ToolEvidence:   []agent.Evidence{{Source: "entry", TestID: "t1", Entry: "dsh", Version: "1", Artifact: "art1", ObservedAt: time.Now().UTC()}},
		EffectEvidence: []agent.Evidence{{Source: "effect", TestID: "e1", Entry: "dsh", Version: "1", Artifact: "eff1", ObservedAt: time.Now().UTC()}},
		ObservedAt:     time.Now().UTC(),
	}
}

func TestManualApproveDoesNotOverridePermissionsOrConflict(t *testing.T) {
	ctx := context.Background()
	// 1. 缺 ReviewedDiff=true：人工证据拒绝接管缺片/过期分片。
	env := t13Setup(t, "r-man-guard")
	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer sm.Close()
	pm, err := NewPublicationManager(PublicationConfig{Repo: env.repo, RunID: env.runID, Manager: env.wm, Scope: sm})
	if err != nil {
		t.Fatal(err)
	}
	ma, err := NewManualActions(ManualActionsConfig{Publication: pm, Scope: sm})
	if err != nil {
		t.Fatal(err)
	}
	cand, _ := env.candidate(t, "coder-g", "src/g.txt", "g1\n")
	// 让 Gate 为 incomplete（模拟缺片），用 ReviewedDiff=false 的人工证据尝试 approve。
	noDiff, err := ma.ManualApprove(ctx, ManualApproveRequest{
		PackageID: "wp-g", CandidateSHA: cand, ApprovedSHA: cand,
		BaseOID: env.base, Owns: []string{"src"}, MissionDir: env.missionDir, ActionID: "ma-1",
		Gate: GateSummary{Complete: false, Pass: false, Artifact: cand},
		ManualEvidence: ManualReviewEvidence{
			Manual: true, ReviewedDiff: false, Confirmed: true, Reason: "trust me", Actor: "alice",
		},
	})
	if noDiff.Merged || noDiff.Status != PublishRefused || err == nil {
		t.Fatalf("缺 ReviewedDiff=true 的人工接管必须拒绝: %+v %v", noDiff, err)
	}

	// 2. 即便 ReviewedDiff=true 且自动 gate 未收齐，owns 越界仍拒绝（权限/所有权不跳过）。
	overCand, overWT := env.candidate(t, "coder-o", "outside/secret.txt", "secret\n")
	overDec, _ := ma.ManualApprove(ctx, ManualApproveRequest{
		PackageID: "wp-o", CandidateSHA: overCand, ApprovedSHA: overCand,
		BaseOID: env.base, Owns: []string{"src"}, MissionDir: env.missionDir, ActionID: "ma-2",
		Branch: "coagents/" + env.runID + "/coder-o", MemberWorktree: overWT,
		Gate: GateSummary{Complete: false, Pass: false, Artifact: overCand},
		ManualEvidence: ManualReviewEvidence{
			Manual: true, ReviewedDiff: true, Confirmed: true, Reason: "人工复核过差异", Actor: "alice",
		},
	})
	if overDec.Merged || !overDec.NeedsHuman {
		t.Fatalf("人工 approve 不得越过 owns 越界审计: %+v", overDec)
	}
	if got := t13Git(t, overWT, "rev-parse", "HEAD"); got != overCand {
		t.Fatalf("越界拒绝后原候选工作应保留: %s", got)
	}

	// 3. read-only 沙箱权限不可跳过。
	roDec, _ := ma.ManualApprove(ctx, ManualApproveRequest{
		PackageID: "wp-g", CandidateSHA: cand, ApprovedSHA: cand,
		BaseOID: env.base, Owns: []string{"src"}, MissionDir: env.missionDir,
		ActionID: "ma-3",
		Sandbox:  "read-only",
		ManualEvidence: ManualReviewEvidence{
			Manual: true, ReviewedDiff: true, Confirmed: true, Reason: "try override ro", Actor: "alice",
		},
	})
	if roDec.Merged || !roDec.NeedsHuman {
		t.Fatalf("read-only 权限不可被人工 approve 跳过: %+v", roDec)
	}

	// 4. 真实 Git 冲突：即使人工 ReviewedDiff=true 复核过，也不能越过合并冲突，冲突现场保留。
	t13Write(t, env.missionDir, "conflict-shared.txt", "mission line\n")
	t13Git(t, env.missionDir, "add", "conflict-shared.txt")
	t13Git(t, env.missionDir, "commit", "-m", "mission conflict base")
	mwC, err := env.wm.CreateMemberWorktreeAt(ctx, "coder-conf", env.base)
	if err != nil {
		t.Fatal(err)
	}
	t13Write(t, mwC.Path, "conflict-shared.txt", "candidate line\n")
	t13Git(t, mwC.Path, "add", "conflict-shared.txt")
	t13Git(t, mwC.Path, "commit", "-m", "cand conflict edit")
	confSHA := t13Git(t, mwC.Path, "rev-parse", "HEAD")
	// 注意：conflict-shared.txt 在 base 不存在，Mission 和 Candidate 同时新增同名文件不同内容 -> add/add 冲突。
	cDec, cErr := ma.ManualApprove(ctx, ManualApproveRequest{
		PackageID: "wp-conf", CandidateSHA: confSHA, ApprovedSHA: confSHA,
		BaseOID: env.base, Owns: []string{"conflict-shared.txt"},
		MissionDir: env.missionDir, MissionRef: env.wm.MissionRef,
		Branch: mwC.Branch, MemberWorktree: mwC.Path, ActionID: "ma-4",
		Gate: GateSummary{Complete: false, Pass: false, Artifact: env.base},
		ManualEvidence: ManualReviewEvidence{
			Manual: true, ReviewedDiff: true, Confirmed: true, Reason: "人工已复核 diff", Actor: "bob",
		},
	})
	if cDec.Merged || !cDec.NeedsHuman || !errors.Is(cErr, worktree.ErrNeedsHuman) {
		t.Fatalf("人工 approve 不得跳过合并冲突检查: dec=%+v err=%v", cDec, cErr)
	}
	if !strings.Contains(cDec.Reason, "冲突") {
		t.Fatalf("冲突原因应说明冲突现场保留: %s", cDec.Reason)
	}
	// 人工证据已登记为 Manual 且 CountedAsAutoPass=false（不混入自动 pass 统计）。
	evs := ma.ManualEvidences()
	if len(evs) != 1 || evs[0].CountedAsAutoPass || !evs[0].Evidence.Manual {
		t.Fatalf("人工证据必须单独登记且不计入自动 pass: %+v", evs)
	}
}

func TestReworkNeedsStopEvidenceBeforeWriterStarts(t *testing.T) {
	ctx := context.Background()
	env := t13Setup(t, "r-rework-stop")
	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer sm.Close()
	// 预留一个在飞写者写域。
	_, err = sm.Reserve(ScopeIntent{
		IntentID: "rw-intent-1", Member: "coder.1", RunID: env.runID,
		RepoIdentity: env.repo, Paths: []string{"src/rw.go"}, Revision: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	pm, err := NewPublicationManager(PublicationConfig{Repo: env.repo, RunID: env.runID, Manager: env.wm, Scope: sm})
	if err != nil {
		t.Fatal(err)
	}
	ma, err := NewManualActions(ManualActionsConfig{Publication: pm, Scope: sm})
	if err != nil {
		t.Fatal(err)
	}
	cand, _ := env.candidate(t, "coder.1", "src/rw.go", "v1\n")

	rw, err := ma.ManualRework(ctx, ManualReworkRequest{
		PackageID: "wp-rw", CandidateSHA: cand, ActionID: "rw-act-1",
		Reason: "人工检查发现问题", Actor: "alice", Confirmed: true,
		InFlightIntentIDs: []string{"rw-intent-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 未获停止证据：不 resume 新写者，但已发起取消请求并收集到停止事实。
	if rw.CanResumeWriter || rw.Status != "waiting-stop-evidence" {
		t.Fatalf("未获实证停止证明前不得 resume 新写者: %+v", rw)
	}
	if len(rw.CancelRequested) != 1 || rw.CancelRequested[0] != "rw-intent-1" || rw.StopFacts["rw-intent-1"].Requested != true {
		t.Fatalf("应先记录在飞写者取消请求与停止事实: %+v", rw)
	}
	// 人工打回不消耗自动轮次。
	if rw.ReworkRounds != 0 || rw.ConsumesAutoRound {
		t.Fatalf("人工打回不得消耗自动打回轮次: %+v", rw)
	}
	// 只有进程退出（缺工具/副作用证据）也不能 resume。
	// 注意不往 StopFacts.UnknownScopes 写持久字符串（RecordStopFacts 对 Unknown 列表取并集，写入后不可撤销）。
	weakFacts := t13ProvenStopFacts()
	weakFacts.ToolEvidence = nil
	weakFacts.EffectEvidence = nil
	if _, err := sm.RecordStopFacts("rw-intent-1", weakFacts); err != nil {
		t.Fatal(err)
	}
	rwWeak, _ := ma.ManualRework(ctx, ManualReworkRequest{
		PackageID: "wp-rw", CandidateSHA: cand, ActionID: "rw-act-1b",
		Reason: "仍未证明副作用停止", Actor: "alice", Confirmed: true,
		InFlightIntentIDs: []string{"rw-intent-1"},
	})
	if rwWeak.CanResumeWriter {
		t.Fatal("仅有部分事实而未覆盖全部副作用/写域时不得 resume")
	}

	// 补齐覆盖全部写域的整域释放证据：executor-closed 覆盖 src/rw.go。
	// 先只释放写键而不给完整 StopFacts：即便写键 Released 仍处 Cancelling，严格停证不满足不得 resume。
	key := DomainKey{Kind: "path", Identity: env.repo, Resource: "src/rw.go"}
	if _, err := sm.ApplyEvidence(ScopeEvidence{
		IntentID: "rw-intent-1", ScopeRef: DomainScopeRef(key), Kind: "executor-closed",
		Verified: true, Ref: "evidence://executor/closed-1", Revision: 1,
	}); err != nil {
		t.Fatal(err)
	}
	rwReleasedOnly, err := ma.ManualRework(ctx, ManualReworkRequest{
		PackageID: "wp-rw", CandidateSHA: cand, ActionID: "rw-act-1c",
		Reason: "仅释放写键但停证未齐", Actor: "alice", Confirmed: true,
		InFlightIntentIDs: []string{"rw-intent-1"},
	})
	if err != nil || rwReleasedOnly.CanResumeWriter {
		t.Fatalf("未给完整 StopFacts 时即便写键释放也不得 resume（否则与 Cancelling 阻断矛盾）: %+v %v", rwReleasedOnly, err)
	}

	// 补齐真实完整停证（不含 "unobserved" 占位），再通过 ScopeManager 收口 Settled。
	fullFacts := t13ProvenStopFacts()
	fullFacts.UnknownTools = nil
	fullFacts.UnknownEffects = nil
	fullFacts.UnknownScopes = nil
	if _, err := sm.RecordStopFacts("rw-intent-1", fullFacts); err != nil {
		t.Fatal(err)
	}
	rwOK, err := ma.ManualRework(ctx, ManualReworkRequest{
		PackageID: "wp-rw", CandidateSHA: cand, ActionID: "rw-act-1d",
		Reason: "写者已证实停止", Actor: "alice", Confirmed: true,
		InFlightIntentIDs: []string{"rw-intent-1"},
	})
	if err != nil || !rwOK.CanResumeWriter {
		t.Fatalf("拿到实证停止证据后应允许同原 member resume: %+v %v", rwOK, err)
	}
	// 端到端一致性：ManualRework 说 CanResumeWriter=true，真实 ScopeManager.Admit 写该路径必须 Allowed=true。
	admitDec := sm.Admit(ScopeRequest{
		Kind: "tool", ToolName: "fs/write_text_file", Member: "coder.1", RunID: env.runID,
		Write:  DomainSet{Complete: true, Keys: []DomainKey{key}},
		Frozen: ScopePermission{Sandbox: "workspace-write"},
	})
	if !admitDec.Allowed {
		t.Fatalf("CanResumeWriter=true 但真实 ScopeManager.Admit 仍阻断写目标路径: %+v", admitDec)
	}
	tsAfter, _, err := sm.Tombstone("rw-intent-1")
	if err != nil || tsAfter.Phase != ScopePhaseSettled {
		t.Fatalf("可 resume 时 tombstone 应已收口为 Settled: %+v err=%v", tsAfter, err)
	}
	// 下一次自动 review 判 fail 才按容量计实际轮次。
	n, err := ma.RecordAutomaticBlockerFail("wp-rw", 3)
	if err != nil || n != 1 {
		t.Fatalf("自动 blocker fail 应计第 1 轮，不受人工打回影响: n=%d err=%v", n, err)
	}
}

func TestAbandonedWaitStillWarnsAndBlocksConflict(t *testing.T) {
	env := t13Setup(t, "r-abandon")
	dir := t.TempDir()
	sm, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = sm.Reserve(ScopeIntent{
		IntentID: "ab-intent", Member: "m-ab", RunID: env.runID,
		RepoIdentity: env.repo, Paths: []string{"src/shared.go"},
		UnknownScopes: []string{"remote-daemon"}, Revision: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	pm, err := NewPublicationManager(PublicationConfig{Repo: env.repo, RunID: env.runID, Manager: env.wm, Scope: sm})
	if err != nil {
		t.Fatal(err)
	}
	ma, err := NewManualActions(ManualActionsConfig{Publication: pm, Scope: sm})
	if err != nil {
		t.Fatal(err)
	}
	// 缺 Confirmed 拒绝。
	if _, aErr := ma.AbandonWait(AbandonRequest{IntentID: "ab-intent", Reason: "x", Actor: "alice"}); aErr == nil {
		t.Fatal("未显式 Confirmed 的 Abandon 必须拒绝")
	}
	ts, err := ma.AbandonWait(AbandonRequest{
		IntentID: "ab-intent", Confirmed: true, Reason: "用户决定不等了", Actor: "alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if ts.Phase != ScopePhaseAbandoned || ts.Warning == "" {
		t.Fatalf("Abandoned 后必须保留墓碑阶段与警告: %+v", ts)
	}
	// 关闭并重开 ScopeManager 证明持久化而非进程内布尔。
	sm.Close()
	sm2, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer sm2.Close()
	tsDisk, ok, err := sm2.Tombstone("ab-intent")
	if err != nil || !ok || tsDisk.Warning == "" || tsDisk.Phase != ScopePhaseAbandoned {
		t.Fatalf("重启后 Abandoned 墓碑与警告仍在: ok=%v ts=%+v err=%v", ok, tsDisk, err)
	}
	// 冲突写仍被阻断（即便不重叠路径也因 Unknown 屏障阻断发布）。
	pm2, err := NewPublicationManager(PublicationConfig{Repo: env.repo, RunID: env.runID, Manager: env.wm, Scope: sm2})
	if err != nil {
		t.Fatal(err)
	}
	ma2, err := NewManualActions(ManualActionsConfig{Publication: pm2, Scope: sm2})
	if err != nil {
		t.Fatal(err)
	}
	dec := ma2.CheckScopeAdmission(ScopeRequest{
		Kind: "tool", ToolName: "fs/write_text_file", RunID: "other-run",
		Write:  DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: env.repo, Resource: "src/shared.go"}}},
		Frozen: ScopePermission{Sandbox: "workspace-write"},
	})
	if dec.Allowed || dec.Status == ScopeAdmitted {
		t.Fatalf("Abandoned 后冲突写必须仍被阻断: %+v", dec)
	}
	pubDec := ma2.CheckScopeAdmission(ScopeRequest{
		Kind: "publish", RunID: "other-run",
		Write:  DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: env.repo, Resource: "other/file.go"}}},
		Frozen: ScopePermission{Sandbox: "workspace-write"},
	})
	if pubDec.Allowed {
		t.Fatalf("Abandoned 后 Unknown 屏障下发布仍须阻断: %+v", pubDec)
	}
}

func TestPublishedReworkCreatesNewCommitWithoutChangingHistory(t *testing.T) {
	ctx := context.Background()
	env := t13Setup(t, "r-pub-rework")
	pm, err := NewPublicationManager(PublicationConfig{
		Repo: env.repo, RunID: env.runID, Manager: env.wm,
		Merge: FrozenMerge{Work: "auto", Main: "manual"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cand, memberWT := env.candidate(t, "coder-p", "src/pub.txt", "published v1\n")
	pubDec, err := pm.AutoMergeWork(ctx, PublicationRequest{
		RunID: env.runID, PackageID: "wp-p", CandidateSHA: cand, ApprovedSHA: cand,
		BaseOID: env.base, Owns: []string{"src"}, RuleDigest: "rule-p",
		MissionDir: env.missionDir, MissionRef: env.wm.MissionRef,
		Branch: "coagents/" + env.runID + "/coder-p", MemberWorktree: memberWT,
		IntentConfirmed: true,
		Gate:            GateSummary{Complete: true, Pass: true, Artifact: cand},
	})
	if err != nil || !pubDec.Merged {
		t.Fatalf("前置发布合并失败: %+v %v", pubDec, err)
	}
	publishedCommit := pubDec.MergeSHA
	missionRefBefore := t13Git(t, env.repo, "rev-parse", env.wm.MissionRef)
	historyBefore := t13Git(t, env.repo, "rev-list", env.wm.MissionRef)
	countBefore := len(strings.Fields(historyBefore))

	ma, err := NewManualActions(ManualActionsConfig{Publication: pm})
	if err != nil {
		t.Fatal(err)
	}
	rw, err := ma.ManualRework(ctx, ManualReworkRequest{
		PackageID: "wp-p", CandidateSHA: cand, ActionID: "pub-rw-1",
		Reason: "已发布版本发现回归，需要修正", Actor: "carol", Confirmed: true,
		Published: true, MissionDir: env.missionDir,
		FixFiles:   map[string]string{"src/pub.txt": "published v2 fixed\n"},
		FixMessage: "fix: published rework correction",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rw.FixCommit == "" || rw.FixCommit == publishedCommit {
		t.Fatalf("已发布版本打回必须生成新的修正提交: %+v", rw)
	}
	// 修正提交必须落在明确分支 ref 上，且 ResumeBase 指向该修正提交。
	if rw.FixRef == "" || rw.ResumeBase != rw.FixCommit {
		t.Fatalf("修正提交不得悬空：ResumeBase 应等于 FixCommit(%s)，实际 ResumeBase=%s FixRef=%q", rw.FixCommit, rw.ResumeBase, rw.FixRef)
	}
	if got := t13Git(t, env.repo, "rev-parse", rw.FixRef); got != rw.FixCommit {
		t.Fatalf("修正分支 ref %s 应指向 %s，实际 %s", rw.FixRef, rw.FixCommit, got)
	}
	// 新修正提交的祖先链仍包含原已发布 commit；修正 commit 直接 parent 是原 mission HEAD。
	if !worktree.IsMergedInto(ctx, env.repo, publishedCommit, rw.FixCommit) {
		t.Fatalf("修正 commit %s 的祖先链必须包含原已发布 commit %s", rw.FixCommit, publishedCommit)
	}
	parents := t13Git(t, env.repo, "rev-list", "--parents", "-n", "1", rw.FixCommit)
	if !strings.Contains(parents, publishedCommit) {
		t.Fatalf("修正 commit 应以原 mission HEAD 为 parent 而非重写: %s", parents)
	}
	// 原 mission ref 未被 force 改写回旧值（指向历史之前 ref 的子代方向推进才安全）。
	if got := t13Git(t, env.repo, "rev-parse", env.wm.MissionRef); got != missionRefBefore {
		t.Fatalf("ManualRework 不隐式 force 改写 mission ref: got=%s want=%s", got, missionRefBefore)
	}
	// 显式推进 mission ref 到修正 commit（fast-forward），历史记录原封不动保留且数量增加。
	t13Git(t, env.repo, "update-ref", env.wm.MissionRef, rw.FixCommit, missionRefBefore)
	if !worktree.IsMergedInto(ctx, env.repo, publishedCommit, env.wm.MissionRef) {
		t.Fatal("原已发布 commit OID 必须在新 mission 历史可达")
	}
	historyAfter := strings.Fields(t13Git(t, env.repo, "rev-list", env.wm.MissionRef))
	if len(historyAfter) != countBefore+1 {
		t.Fatalf("历史应在原记录上追加 1 个提交而非替换：before=%d after=%d", countBefore, len(historyAfter))
	}
	// 自动轮次未被人工打回增加。
	if rw.ReworkRounds != 0 || ma.AutoRounds("wp-p") != 0 {
		t.Fatalf("已发布人工打回不应消耗自动轮次: %+v", rw)
	}
	// 同一 ActionID 幂等重提：返回首次结果且不新建第二个 commit。
	rwAgain, err := ma.ManualRework(ctx, ManualReworkRequest{
		PackageID: "wp-p", CandidateSHA: cand, ActionID: "pub-rw-1",
		Reason: "已发布版本发现回归，需要修正", Actor: "carol", Confirmed: true,
		Published: true, MissionDir: env.missionDir,
		FixFiles:   map[string]string{"src/pub.txt": "published v2 fixed\n"},
		FixMessage: "fix: published rework correction",
	})
	if err != nil || rwAgain.FixCommit != rw.FixCommit || rwAgain.FixRef != rw.FixRef {
		t.Fatalf("同 ActionID 重提应幂等返回首次修正结果: %+v err=%v", rwAgain, err)
	}
	// 空 ActionID 拒绝。
	if _, e1 := ma.ManualRework(ctx, ManualReworkRequest{PackageID: "wp-p", CandidateSHA: cand, Reason: "r", Actor: "a", Confirmed: true}); e1 == nil {
		t.Fatal("空 ActionID 的人工打回必须返回错误")
	}
	if _, e2 := ma.ManualApprove(ctx, ManualApproveRequest{PackageID: "wp-p", CandidateSHA: cand, BaseOID: env.base, Owns: []string{"src"}}); e2 == nil {
		t.Fatal("空 ActionID 的人工 approve 必须返回错误")
	}
}

func TestWorkManualPendingRequiresGateOrManualEvidence(t *testing.T) {
	env := t13Setup(t, "r-man-pending")
	pm, err := NewPublicationManager(PublicationConfig{
		Repo: env.repo, RunID: env.runID, Manager: env.wm,
		Merge: FrozenMerge{Work: "manual", Main: "manual"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cand, _ := env.candidate(t, "coder-wm", "src/wm.txt", "v1\n")
	base := PublicationRequest{
		RunID: env.runID, PackageID: "wp-wm", CandidateSHA: cand, ApprovedSHA: cand,
		BaseOID: env.base, Owns: []string{"src"},
	}
	// Gate.Complete=false 即便 Pass=true 也不能冒充自动审阅通过登记。
	r1 := base
	r1.Gate = GateSummary{Complete: false, Pass: true, Artifact: cand}
	if d, _ := pm.PublishWork(context.Background(), r1); d.Pending != nil {
		t.Fatalf("未收齐 Gate 无人工证据不得登记为已审待验收: %+v", d)
	}
	// 无效人工证据（ReviewedDiff=false）同样拒绝。
	r2 := base
	r2.ManualEvidence = &ManualReviewEvidence{Manual: true, ReviewedDiff: false, Confirmed: true}
	if d, _ := pm.PublishWork(context.Background(), r2); d.Pending != nil {
		t.Fatalf("ReviewedDiff=false 不得登记人工候选: %+v", d)
	}
	// 合法人工证据：允许登记且 ManualOnly=true。
	r3 := base
	r3.ManualEvidence = &ManualReviewEvidence{Manual: true, ReviewedDiff: true, Confirmed: true, Reason: "看过 diff", Actor: "u"}
	d3, err := pm.PublishWork(context.Background(), r3)
	if err != nil || d3.Pending == nil || !d3.Pending.ManualOnly {
		t.Fatalf("合法人工证据应登记且 ManualOnly=true: %+v err=%v", d3, err)
	}
	// 完整 Gate pass：ManualOnly=false。
	r4 := base
	r4.Gate = GateSummary{Complete: true, Pass: true, Artifact: cand}
	d4, err := pm.PublishWork(context.Background(), r4)
	if err != nil || d4.Pending == nil || d4.Pending.ManualOnly {
		t.Fatalf("完整 Gate pass 登记应 ManualOnly=false: %+v err=%v", d4, err)
	}
}
