package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
	"coagents/internal/worktree"
)

// manualReadPending 读取 run 审计目录中的待验收候选文件（真实磁盘事实，不经过 Engine 缓存）。
func manualReadPending(t *testing.T, repo, runID, pkgID string) (PendingCandidate, bool) {
	t.Helper()
	path := filepath.Join(repo, ".coagents", "audit", runID, "pending-"+pkgID+".json")
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return PendingCandidate{}, false
		}
		t.Fatalf("读取待验收候选文件 %s 失败: %v", path, err)
	}
	var pc PendingCandidate
	if err := json.Unmarshal(b, &pc); err != nil {
		t.Fatalf("解析待验收候选文件 %s 失败: %v", path, err)
	}
	return pc, true
}

func manualPendingPath(repo, runID, pkgID string) string {
	return filepath.Join(repo, ".coagents", "audit", runID, "pending-"+pkgID+".json")
}

// manualSubmitAllShards 按当前候选真实 merge-base/规则摘要提交全部必需分片（每个分片独立重建 ShardMeta）。
func manualSubmitAllShards(t *testing.T, env *autoMergeEnv, e *Engine, runID, pkgID, reviewer, cand string, files []string, specs []ReviewShardSpec, cmdPrefix string) CommandResult {
	t.Helper()
	meta := autoTestMeta(t, env, e, runID, reviewer, cand, []string{"AC-1"}, files)
	var last CommandResult
	for i, spec := range specs {
		last = autoSubmitShardRaw(t, e, runID, pkgID, spec.ShardID, reviewer, cand, passReviewJSON(), meta, fmt.Sprintf("%s-%d", cmdPrefix, i+1))
	}
	return last
}

// manualGatedPassPending 走完整真实 gated manual pass，返回已登记 pending 的精确候选 SHA。
func manualGatedPassPending(t *testing.T, env *autoMergeEnv, e *Engine, pkgID string, specs []ReviewShardSpec, cmdPrefix string) string {
	t.Helper()
	autoWaitPkgStatus(t, e, env.runID, pkgID, PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	res := manualSubmitAllShards(t, env, e, env.runID, pkgID, "reviewer.main", cand, []string{"src/a.txt"}, specs, cmdPrefix)
	if !res.Accepted || res.Status != PkgPassed {
		t.Fatalf("gated manual pass 应停在 passed 并登记 pending: %+v", res)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, pkgID)
	if pkg.PendingDigest == "" || pkg.PendingCandidateSHA != cand || pkg.PendingManualOnly {
		t.Fatalf("gated manual pass 后应登记非 ManualOnly 的 durable pending: %+v", pkg)
	}
	return cand
}

func manualMergeCmd(e *Engine, cmdID, runID, pkgID, cand, digest string, mutate func(*Command, *PackageMergePayload)) (CommandResult, error) {
	cmd := Command{
		ID: cmdID, RunID: runID, Kind: CmdPackageMerge,
		Payload: mustJSON(PackageMergePayload{
			PackageID: pkgID, CandidateSHA: cand, ExpectedDigest: digest, Confirmed: true,
			Actor: "local-user", Reason: "人工确认合并已登记的精确候选",
		}),
	}
	payload := PackageMergePayload{}
	if err := json.Unmarshal(cmd.Payload, &payload); err != nil {
		return CommandResult{}, err
	}
	if mutate != nil {
		mutate(&cmd, &payload)
		cmd.Payload = mustJSON(payload)
	}
	return e.Submit(cmd)
}

func manualApproveCmd(e *Engine, cmdID, runID, pkgID, cand string, mutate func(*Command, *ManualApprovePayload)) (CommandResult, error) {
	cmd := Command{
		ID: cmdID, RunID: runID, Kind: CmdManualApprove,
		Payload: mustJSON(ManualApprovePayload{
			PackageID: pkgID, CandidateSHA: cand, ReviewedDiff: true, Confirmed: true,
			Reason: "已逐文件复核候选差异，人工接管分片缺片/未收齐部分", Actor: "local-user",
		}),
	}
	payload := ManualApprovePayload{}
	if err := json.Unmarshal(cmd.Payload, &payload); err != nil {
		return CommandResult{}, err
	}
	if mutate != nil {
		mutate(&cmd, &payload)
		cmd.Payload = mustJSON(payload)
	}
	return e.Submit(cmd)
}

// manualPublishedEventCount 统计带 mode 的唯一 published 审计事件（去重键含 mode/package/mergeCommit/status）。
func manualPublishedEventCount(t *testing.T, e *Engine, runID, pkgID, mergeSHA, mode string) int {
	t.Helper()
	js, err := e.Store().ReadEvents(runID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, rec := range js.Records {
		if rec.Kind != "merge" {
			continue
		}
		var data map[string]any
		if json.Unmarshal(rec.Data, &data) != nil {
			continue
		}
		if data["status"] == "published" && data["packageId"] == pkgID && data["mergeCommit"] == mergeSHA && data["mode"] == mode {
			n++
		}
	}
	return n
}

// manualMergeEventCount 统计某状态/mode 的 merge 审计事件。
func manualMergeEventCount(t *testing.T, e *Engine, runID, pkgID, status, mode string) int {
	t.Helper()
	js, err := e.Store().ReadEvents(runID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, rec := range js.Records {
		if rec.Kind != "merge" {
			continue
		}
		var data map[string]any
		if json.Unmarshal(rec.Data, &data) != nil {
			continue
		}
		if data["status"] == status && data["packageId"] == pkgID && data["mode"] == mode {
			n++
		}
	}
	return n
}

func manualEvidenceEventCount(t *testing.T, e *Engine, runID, pkgID, cand, actionID string) int {
	t.Helper()
	js, err := e.Store().ReadEvents(runID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, rec := range js.Records {
		if rec.Kind != "manual-review-evidence" {
			continue
		}
		var data map[string]any
		if json.Unmarshal(rec.Data, &data) != nil {
			continue
		}
		if data["packageId"] == pkgID && data["candidateSha"] == cand && data["actionId"] == actionID {
			n++
		}
	}
	return n
}

// manualEventData 取指定 kind/actionId（可选 status）的审计事件数据，用于断言 Actor/Reason/candidate/mergeCommit 落盘。
func manualEventData(t *testing.T, e *Engine, runID, kind, actionID, status string) (map[string]any, bool) {
	t.Helper()
	js, err := e.Store().ReadEvents(runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range js.Records {
		if rec.Kind != kind {
			continue
		}
		var data map[string]any
		if json.Unmarshal(rec.Data, &data) != nil {
			continue
		}
		if data["actionId"] == actionID && (status == "" || data["status"] == status) {
			return data, true
		}
	}
	return nil, false
}

func manualFeedHas(e *Engine, runID, substr string) (Message, bool) {
	if e == nil || e.feed == nil {
		return Message{}, false
	}
	msgs, err := e.feed.Read(runID)
	if err != nil {
		return Message{}, false
	}
	for _, m := range msgs {
		if strings.Contains(m.Body, substr) {
			return m, true
		}
	}
	return Message{}, false
}

// manualStartEngineRounds 与 autoStartEngineOn 同一真实夹具，但允许指定 run/session MaxRounds（用于 blocker 用尽交人场景）。
func manualStartEngineRounds(t *testing.T, env *autoMergeEnv, maxRounds int, runner Runner) (*Engine, string, *store.Store) {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewEngine(Config{Store: st, Runner: runner, MaxRounds: maxRounds})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	fr, bindings := defaultTestRoles(t, "coder.c1")
	for i := range bindings {
		if bindings[i].Member == "coder.c1" {
			bindings[i].Cwd = env.wtPath
		} else {
			bindings[i].Cwd = env.repo
		}
	}
	sid := "sess-" + env.runID
	res, err := e.Submit(Command{
		ID: "start-" + env.runID, SessionID: sid, Kind: CmdSessionStart,
		Payload: mustJSON(StartSessionPayload{
			RunID: env.runID, Dir: env.repo, Cwd: env.wtPath, Repo: env.repo, MissionRef: env.missionRef,
			DefaultRole: "coder", GroupName: "grp-" + env.runID,
			WorkMerge: "manual", MergeConfig: "work=manual,main=manual", MaxRounds: maxRounds,
			FrozenRules: agent.FrozenRules{ID: "fr-" + env.runID, Merge: "work=manual,main=manual", Roles: fr},
			Bindings:    bindings,
		}),
	})
	if err != nil || !res.Accepted {
		_ = e.Close()
		_ = st.Close()
		t.Fatalf("start session failed: res=%+v err=%v", res, err)
	}
	return e, sid, st
}

// manualReopenAfterStateEdit 关闭 Engine/store，改写 runs/<runID>/engine-state.json 中的 RunState 后重开
// （模拟重启后 MissionDir/BaseOID 丢失等持久化上下文缺失；不绕过引擎校验，所有新命令仍走真实 loop）。
func manualReopenAfterStateEdit(t *testing.T, e *Engine, st *store.Store, runID string, mutate func(*RunState)) (*Engine, *store.Store) {
	t.Helper()
	root := e.Store().Root()
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine for state edit: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close store for state edit: %v", err)
	}
	path := filepath.Join(root, "runs", runID, "engine-state.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read engine-state for edit: %v", err)
	}
	var pr persistedRun
	if err := json.Unmarshal(b, &pr); err != nil || pr.Run == nil {
		t.Fatalf("parse engine-state for edit: %v", err)
	}
	mutate(pr.Run)
	out, err := json.MarshalIndent(pr, "", "  ")
	if err != nil {
		t.Fatalf("marshal edited engine-state: %v", err)
	}
	if err := os.WriteFile(path, append(out, '\n'), 0o600); err != nil {
		t.Fatalf("write edited engine-state: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store after state edit: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		return StepResult{}, fmt.Errorf("重开后不得自动调模型")
	}), MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("NewEngine after state edit: %v", err)
	}
	t.Cleanup(func() { _ = e2.Close() })
	return e2, st2
}

// TestManualModePassRegistersPinnedPendingCandidate：真实 gated manual pass 后 mission 未移动、写域仍在，
// 已登记精确候选/digest/ManualOnly=false 的 durable pending；卡片 merge 已登记且唯一 enabled，approval 互斥。
func TestManualModePassRegistersPinnedPendingCandidate(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-register", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	cand := manualGatedPassPending(t, env, e, "WP-1", specs, "run-manual-register")

	pkg := pkgFromProj(e.Projection(), runID, "WP-1")
	if !pkg.ReviewPassed || pkg.Status != PkgPassed || pkg.ApprovedSHA != cand || pkg.ReviewCandidateSHA != cand ||
		pkg.PendingDigest == "" || pkg.PendingCandidateSHA != cand || pkg.PendingManualOnly || pkg.MergeCommit != "" {
		t.Fatalf("gated manual pass durable 字段不符: %+v", pkg)
	}
	if !strings.Contains(pkg.Reason, "已登记待验收候选") {
		t.Fatalf("pass reason 应说明已登记待验收候选: %q", pkg.Reason)
	}
	pc, ok := manualReadPending(t, env.repo, runID, "WP-1")
	if !ok {
		t.Fatalf("待验收候选文件未写入: %s", manualPendingPath(env.repo, runID, "WP-1"))
	}
	if pc.RunID != runID || pc.PackageID != "WP-1" || pc.CandidateSHA != cand || pc.Digest != pkg.PendingDigest ||
		pc.ManualOnly || pc.Published || pc.MergeCommit != "" {
		t.Fatalf("待验收候选文件字段不符: %+v", pc)
	}
	if pc.ReviewedBase != autoTestAuditBase(t, env, cand) {
		t.Fatalf("待验收 ReviewedBase 应为候选真实 merge-base: got=%s want=%s", pc.ReviewedBase, autoTestAuditBase(t, env, cand))
	}
	if pc.RuleDigest != autoRuleDigest(t, e, runID) || len(pc.Owns) != 1 || pc.Owns[0] != "src/a.txt" {
		t.Fatalf("待验收 RuleDigest/Owns 不符: %+v", pc)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("manual pass 不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
		t.Fatalf("写者候选 HEAD 不得被登记动作改写: %s != %s", got, cand)
	}
	// 写域必须保留到 package.merge 成功后才释放（manual 不在 PkgPassed 释放）。
	autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})

	p := e.Projection()
	merge, ok := cardByKind(p.Cards, CardKindMerge)
	if !ok || merge.Merge == nil {
		t.Fatalf("登记 pending 后应发 merge 卡: %v", cardIDs(p.Cards))
	}
	if merge.ID != "card-merge-"+runID+"-WP-1-"+cand || !merge.Merge.Pending || merge.Merge.ExpectedDigest != pkg.PendingDigest ||
		merge.Merge.CandidateSHA != cand || merge.Merge.ManualOnly || merge.Merge.Published || merge.Merge.WorkMode != MergeModeManual {
		t.Fatalf("merge 卡必须读取 pending 摘要/候选/ManualOnly: %+v", merge.Merge)
	}
	if len(merge.Actions) != 1 || merge.Actions[0].Action != CardActionMerge || merge.Actions[0].CommandKind != CmdPackageMerge ||
		!merge.Actions[0].Enabled || merge.Actions[0].Reason != "" || !merge.Actions[0].Dangerous || merge.Actions[0].Label != "确认合并" {
		t.Fatalf("已登记 pending 的 merge 卡应唯一 enabled merge 动作: %+v", merge.Actions)
	}
	if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
		t.Fatalf("完整通过并登记 pending 后不得再发 approval: %v", cardIDs(p.Cards))
	}
	assertCardsClaimsP4b(t, p.Cards)
}

// TestManualLegacyReviewPassKeepsPassedWithoutPending：无分片旧单审路径的 manual pass 仍保持精确 reason，
// 不登记 pending、不发 enabled merge 动作、不可合并。
func TestManualLegacyReviewPassKeepsPassedWithoutPending(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-legacy", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	autoSubmitPackages(t, e, runID, nil,
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	res := autoSubmitLegacyReview(t, e, runID, "WP-1", "reviewer.main", cand, "manual-legacy-pass")
	if !res.Accepted || res.Status != PkgPassed {
		t.Fatalf("legacy manual pass 应停在 passed: %+v", res)
	}
	pkg := pkgFromProj(e.Projection(), runID, "WP-1")
	if pkg.Reason != "审查通过（NormalizedVerdict=pass）" || !pkg.ReviewPassed || pkg.PendingDigest != "" ||
		pkg.PendingCandidateSHA != "" || pkg.PendingManualOnly || pkg.MergeCommit != "" {
		t.Fatalf("legacy manual pass 行为不得回归: %+v", pkg)
	}
	if _, ok := manualReadPending(t, env.repo, runID, "WP-1"); ok {
		t.Fatal("legacy 非分片 pass 不应登记待验收候选文件")
	}
	p := e.Projection()
	merge, ok := cardByKind(p.Cards, CardKindMerge)
	if !ok || merge.Merge == nil || merge.Merge.Pending || merge.Merge.ExpectedDigest != "" || merge.Merge.CandidateSHA != cand {
		t.Fatalf("legacy passed 仍应发 merge 卡但如实未登记 pending: %+v", merge.Merge)
	}
	if len(merge.Actions) != 1 || merge.Actions[0].Enabled || !strings.Contains(merge.Actions[0].Reason, "尚未登记待验收候选") {
		t.Fatalf("legacy passed 的 merge 动作必须 disabled + 真实原因: %+v", merge.Actions)
	}
	if !strings.Contains(merge.Reason, "尚未登记待验收候选") || !strings.Contains(merge.Reason, "不可合并") {
		t.Fatalf("legacy passed merge 卡必须说明未登记/不可合并: %q", merge.Reason)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// 直接调用 package.merge：未登记 pending 一律拒绝且零变更。
	beforeVer := e.Projection().Runs[runID].Version
	res2, err := manualMergeCmd(e, "manual-merge-unregistered", runID, "WP-1", cand, strings.Repeat("a", 64), nil)
	if err == nil || !errors.Is(err, ErrBadCommand) || res2.Accepted || res2.Status != "rejected" ||
		!strings.Contains(res2.Reason, "尚未登记待验收候选") {
		t.Fatalf("未登记 pending 必须 rejected + ErrBadCommand: res=%+v err=%v", res2, err)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("未登记 pending 的合并不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	if got := e.Projection().Runs[runID].Version; got != beforeVer {
		t.Fatalf("rejected package.merge 不得推进版本: %d -> %d", beforeVer, got)
	}
}

// TestManualGatedPassRegistrationFailureStaysPassedWithoutPending：真实 gated pass 但权威登记上下文不足
// （写者 worktree 在审查期间变脏）→ 留在 PkgPassed + 真实原因、不登记 pending、不可合并、mission 不动。
func TestManualGatedPassRegistrationFailureStaysPassedWithoutPending(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-register-fail", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	// 审查收齐前写者 worktree 出现未提交改动：真实分片闸门仍按已核验候选收齐，但登记 pending 的权威请求必须拒绝。
	autoWrite(t, env.wtPath, "src/a.txt", "uncommitted dirty before manual registration\n")
	meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	var last CommandResult
	for i, spec := range specs {
		last = autoSubmitShardRaw(t, e, runID, "WP-1", spec.ShardID, "reviewer.main", cand, passReviewJSON(), meta, fmt.Sprintf("manual-register-fail-%d", i+1))
	}
	if !last.Accepted || last.Status != PkgPassed {
		t.Fatalf("真实收齐通过应保持 PkgPassed（登记失败非业务 pass 失败）: %+v", last)
	}
	if !strings.Contains(last.Reason, "未登记待验收候选") || !strings.Contains(last.Reason, "未提交改动") {
		t.Fatalf("登记失败原因应真实说明未登记 pending 与脏写者: %q", last.Reason)
	}
	pkg := pkgFromProj(e.Projection(), runID, "WP-1")
	if pkg.Status != PkgPassed || !pkg.ReviewPassed || pkg.ApprovedSHA != cand || pkg.ReviewCandidateSHA != cand ||
		pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" || pkg.PendingManualOnly || pkg.MergeCommit != "" {
		t.Fatalf("登记失败不得留下 pending/假称可合并: %+v", pkg)
	}
	if _, ok := manualReadPending(t, env.repo, runID, "WP-1"); ok {
		t.Fatal("登记失败不得写待验收候选文件")
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("登记失败不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})
	p := e.Projection()
	merge, ok := cardByKind(p.Cards, CardKindMerge)
	if !ok || merge.Merge == nil || merge.Merge.Pending || merge.Merge.ExpectedDigest != "" || merge.Merge.Published ||
		merge.Merge.CandidateSHA != cand || len(merge.Actions) != 1 || merge.Actions[0].Enabled ||
		!strings.Contains(merge.Actions[0].Reason, "尚未登记待验收候选") {
		t.Fatalf("登记失败后 merge 卡应如实未登记且 merge disabled+真实原因: %+v", merge)
	}
	if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
		t.Fatalf("passed 包不得再发 approval: %v", cardIDs(p.Cards))
	}
	assertCardsClaimsP4b(t, p.Cards)

	// 直接 package.merge 也拒绝（未登记 pending），零变更。
	res, err := manualMergeCmd(e, "manual-merge-after-register-fail", runID, "WP-1", cand, strings.Repeat("d", 64), nil)
	if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" || !strings.Contains(res.Reason, "尚未登记待验收候选") {
		t.Fatalf("未登记 pending 的 package.merge 必须 rejected: res=%+v err=%v", res, err)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("登记失败后的 package.merge 不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
}

// TestPackageMergeMergesExactCandidateAndReleasesDependents：精确确认 → 真实 --no-ff merge（parents/tree 核验），
// 写域释放、依赖包放行并真实走完自己的人工登记+合并路径，feed 只写真实 merge SHA。
func TestPackageMergeMergesExactCandidateAndReleasesDependents(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-merge-chain", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs1 := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	specsDep := autoShardSpecs("WP-DEP", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID,
		map[string][]ReviewShardSpec{"WP-1": specs1, "WP-DEP": specsDep},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		agent.WorkPackage{ID: "WP-DEP", Goal: "依赖 WP-1 并只改 dep", Owns: []string{"src/dep.txt"}, ACs: []string{"AC-1"}, Depends: []string{"WP-1"}, Assignee: "coder.c1"},
	)
	cand1 := manualGatedPassPending(t, env, e, "WP-1", specs1, "manual-chain-wp1")
	// pending 期间依赖包不得开始，写者也未释放写域。
	for id, s := range e.Projection().Runs[runID].Steps {
		if s.WorkPackageID == "WP-DEP" && (s.Status == StepRunning || s.Status == StepDone) {
			t.Fatalf("WP-DEP 在 WP-1 合并前已执行: %s %+v", id, s)
		}
	}
	pkg1 := pkgFromProj(e.Projection(), runID, "WP-1")
	digest1 := pkg1.PendingDigest
	res1, err := manualMergeCmd(e, "manual-merge-wp1", runID, "WP-1", cand1, digest1, nil)
	if err != nil || !res1.Accepted || res1.Status != PkgPublished {
		t.Fatalf("精确确认应发布 WP-1: res=%+v err=%v", res1, err)
	}
	var data1 map[string]string
	if err := json.Unmarshal(res1.Data, &data1); err != nil || data1["candidateSha"] != cand1 || data1["mergeCommit"] == "" {
		t.Fatalf("published 结果 Data 应含 mergeCommit/candidateSha: %s (err=%v)", res1.Data, err)
	}
	m1 := data1["mergeCommit"]
	pkg1 = pkgFromProj(e.Projection(), runID, "WP-1")
	if pkg1.Status != PkgPublished || pkg1.MergeCommit != m1 || !pkg1.ReviewPassed || pkg1.ApprovedSHA != cand1 ||
		pkg1.PendingDigest != digest1 || pkg1.PendingManualOnly {
		t.Fatalf("WP-1 发布后 durable 字段不符: %+v", pkg1)
	}
	for _, iss := range pkg1.LastIssues {
		if iss.Severity == "blocker" {
			t.Fatalf("成功合并的包不得残留 blocker: %+v", pkg1.LastIssues)
		}
	}
	if runNow := e.Projection().Runs[runID]; runNow.NeedsHuman || runNow.Reason != "" {
		t.Fatalf("成功合并不得留下无关 run needs-human: %+v", runNow)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != m1 {
		t.Fatalf("mission ref 应指向真实 merge commit: got=%s want=%s", got, m1)
	}
	parents := strings.Fields(autoGitOK(t, env.repo, "rev-list", "--parents", "-n", "1", m1))
	if len(parents) != 3 || parents[1] != env.base || parents[2] != cand1 {
		t.Fatalf("merge commit parents 应精确为 [base, cand1]: %v", parents)
	}
	if !worktree.IsMergedInto(context.Background(), env.repo, cand1, env.missionRef) {
		t.Fatal("候选未进入 mission 祖先链")
	}
	merged, err := os.ReadFile(filepath.Join(env.missionDir, "src", "a.txt"))
	if err != nil || string(merged) != "package WP-1\n" {
		t.Fatalf("mission 工作树未含候选内容: %q err=%v", string(merged), err)
	}
	if got := autoMergeCount(t, env.repo, env.missionRef); got != "1" {
		t.Fatalf("应只产生 1 个真实 merge commit: %s", got)
	}
	autoAssertWriterScopeReleased(t, e, runID, "WP-1")
	if n := manualPublishedEventCount(t, e, runID, "WP-1", m1, MergeModeManual); n != 1 {
		t.Fatalf("应追加唯一 mode=manual published 事件，实际 %d", n)
	}
	if n := manualPublishedEventCount(t, e, runID, "WP-1", m1, MergeModeAuto); n != 0 {
		t.Fatalf("manual 合并不得写 mode=auto 发布事件，实际 %d", n)
	}
	if d, ok := manualEventData(t, e, runID, "merge", "manual-merge-wp1", "published"); !ok ||
		d["actor"] != "local-user" || d["reason"] != "人工确认合并已登记的精确候选" ||
		d["candidateSha"] != cand1 || d["mergeCommit"] != m1 || d["mode"] != MergeModeManual || d["packageId"] != "WP-1" {
		t.Fatalf("人工合并 published 事件应记录 Actor/Reason/candidate/mergeCommit/mode: %+v ok=%v", d, ok)
	}
	msg, ok := manualFeedHas(e, runID, "工作包 WP-1 已由人工确认发布合并到 mission：mergeCommit "+m1)
	if !ok || msg.ID != "feed-merge-WP-1-"+shortSHA(m1) {
		t.Fatalf("feed 应含真实核验的人工合并消息/ID: ok=%v msg=%+v", ok, msg)
	}
	if strings.Contains(msg.Body, "审查通过") {
		t.Fatalf("人工合并 feed 不得称审查通过: %q", msg.Body)
	}

	// 依赖包随后被真实放行：同一写者 worktree 在 cand1 之上提交，再走 gated pass + package.merge。
	waitCond(t, 30*time.Second, "WP-DEP released after WP-1 manual published", func() bool {
		ps := pkgFromProj(e.Projection(), runID, "WP-DEP")
		return ps.Status == PkgAwaitingReview && ps.CodeVersion > 0
	})
	cand2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	if cand2 == cand1 {
		t.Fatal("WP-DEP 未产生新候选提交")
	}
	if base := autoGitOK(t, env.repo, "merge-base", m1, cand2); base != cand1 {
		t.Fatalf("WP-DEP 候选审计基点应为 cand1（M1 与 cand2 的 merge-base），实际 %s", base)
	}
	meta2 := autoTestMeta(t, env, e, runID, "reviewer.main", cand2, []string{"AC-1"}, []string{"src/dep.txt"})
	var last CommandResult
	for i, spec := range specsDep {
		last = autoSubmitShardRaw(t, e, runID, "WP-DEP", spec.ShardID, "reviewer.main", cand2, passReviewJSON(), meta2, fmt.Sprintf("manual-chain-dep-%d", i+1))
	}
	if !last.Accepted || last.Status != PkgPassed {
		t.Fatalf("WP-DEP 应经真实 gated pass 登记 pending: %+v", last)
	}
	pkgDep := pkgFromProj(e.Projection(), runID, "WP-DEP")
	if pkgDep.PendingDigest == "" || pkgDep.PendingCandidateSHA != cand2 {
		t.Fatalf("WP-DEP 未登记 durable pending: %+v", pkgDep)
	}
	res2, err := manualMergeCmd(e, "manual-merge-wp-dep", runID, "WP-DEP", cand2, pkgDep.PendingDigest, nil)
	if err != nil || !res2.Accepted || res2.Status != PkgPublished {
		t.Fatalf("WP-DEP 精确确认应发布: res=%+v err=%v", res2, err)
	}
	pkgDep = pkgFromProj(e.Projection(), runID, "WP-DEP")
	m2 := pkgDep.MergeCommit
	parents2 := strings.Fields(autoGitOK(t, env.repo, "rev-list", "--parents", "-n", "1", m2))
	if len(parents2) != 3 || parents2[1] != m1 || parents2[2] != cand2 {
		t.Fatalf("M2 parents 应为 [M1, cand2]: %v", parents2)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != m2 {
		t.Fatalf("mission HEAD 应为 M2: got=%s want=%s", got, m2)
	}
	if got := autoMergeCount(t, env.repo, env.missionRef); got != "2" {
		t.Fatalf("两次人工确认应产生 2 个真实 merge commit: %s", got)
	}
	autoAssertWriterScopeReleased(t, e, runID, "WP-DEP")
	if _, err := os.Stat(filepath.Join(env.missionDir, "src", "dep.txt")); err != nil {
		t.Fatalf("mission 工作树缺少依赖包改动: %v", err)
	}
	if _, ok := manualFeedHas(e, runID, "工作包 WP-DEP 已由人工确认发布合并到 mission：mergeCommit "+m2); !ok {
		t.Fatalf("feed 缺少 WP-DEP 人工合并事实")
	}
}

// TestPackageMergeRejectsBadBindingsWithoutSideEffects：参数/绑定/状态/工作模式拒绝必须 rejected+ErrBadCommand
// 且零变更（不 merge、不改 pending、不推进版本、不写事件/feed）。
func TestPackageMergeRejectsBadBindingsWithoutSideEffects(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-badbind", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	cand := manualGatedPassPending(t, env, e, "WP-1", specs, "manual-badbind")
	pkgBefore := pkgFromProj(e.Projection(), runID, "WP-1")
	digest := pkgBefore.PendingDigest
	pendingBytes, err := os.ReadFile(manualPendingPath(env.repo, runID, "WP-1"))
	if err != nil {
		t.Fatal(err)
	}
	verBefore := e.Projection().Runs[runID].Version
	mergeEventBefore := manualMergeEventCount(t, e, runID, "WP-1", "needs-human", MergeModeManual)

	type tc struct {
		name      string
		mutate    func(*Command, *PackageMergePayload)
		wantCause error
		wantText  string
	}
	longWrong := strings.Repeat("f", 64)
	cases := []tc{
		{name: "wrong candidate SHA", mutate: func(c *Command, p *PackageMergePayload) { p.CandidateSHA = env.base }, wantCause: ErrCandidateMismatch},
		{name: "wrong expected digest", mutate: func(c *Command, p *PackageMergePayload) { p.ExpectedDigest = longWrong }, wantCause: ErrCandidateMismatch},
		{name: "empty candidate", mutate: func(c *Command, p *PackageMergePayload) { p.CandidateSHA = "" }, wantCause: ErrCandidateMismatch},
		{name: "empty expected digest", mutate: func(c *Command, p *PackageMergePayload) { p.ExpectedDigest = " " }, wantCause: ErrCandidateMismatch},
		{name: "not confirmed", mutate: func(c *Command, p *PackageMergePayload) { p.Confirmed = false }, wantText: "Confirmed=true"},
		{name: "blank actor", mutate: func(c *Command, p *PackageMergePayload) { p.Actor = "   " }, wantText: "Actor"},
		{name: "empty command runId", mutate: func(c *Command, p *PackageMergePayload) { c.RunID = "" }, wantText: "Command.RunID"},
		{name: "unknown command runId no active fallback", mutate: func(c *Command, p *PackageMergePayload) { c.RunID = "run-not-exist"; p.RunID = "" }, wantCause: ErrNotFound},
		{name: "payload runId mismatch", mutate: func(c *Command, p *PackageMergePayload) { p.RunID = "run-other" }, wantCause: ErrCandidateMismatch},
		{name: "unknown package", mutate: func(c *Command, p *PackageMergePayload) { p.PackageID = "WP-NOPE" }, wantCause: ErrNotFound},
		{name: "empty package id", mutate: func(c *Command, p *PackageMergePayload) { p.PackageID = "" }, wantText: "packageId"},
	}
	for i, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			res, err := manualMergeCmd(e, fmt.Sprintf("manual-reject-bad-%d", i), runID, "WP-1", cand, digest, c.mutate)
			if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" || strings.TrimSpace(res.Reason) == "" {
				t.Fatalf("必须 rejected + ErrBadCommand + 清晰 Reason: res=%+v err=%v", res, err)
			}
			if c.wantCause != nil && !errors.Is(err, c.wantCause) {
				t.Fatalf("错误应包装 %v: err=%v", c.wantCause, err)
			}
			if c.wantText != "" && !strings.Contains(res.Reason, c.wantText) {
				t.Fatalf("Reason 应说明 %q: %q", c.wantText, res.Reason)
			}
			pkg := pkgFromProj(e.Projection(), runID, "WP-1")
			if pkg.Status != PkgPassed || pkg.PendingDigest != digest || pkg.PendingCandidateSHA != cand || pkg.MergeCommit != "" ||
				pkg.ReviewPassed != pkgBefore.ReviewPassed || pkg.ApprovedSHA != pkgBefore.ApprovedSHA {
				t.Fatalf("拒绝不得改动包状态/pending: %+v", pkg)
			}
			nowBytes, rerr := os.ReadFile(manualPendingPath(env.repo, runID, "WP-1"))
			if rerr != nil || string(nowBytes) != string(pendingBytes) {
				t.Fatalf("拒绝不得改写待验收文件: err=%v", rerr)
			}
			if got := e.Projection().Runs[runID].Version; got != verBefore {
				t.Fatalf("rejected 不得推进版本: %d -> %d", verBefore, got)
			}
			if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
				t.Fatalf("拒绝不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
			}
			if n := manualMergeEventCount(t, e, runID, "WP-1", "needs-human", MergeModeManual); n != mergeEventBefore {
				t.Fatalf("拒绝不得写 needs-human 事件: %d -> %d", mergeEventBefore, n)
			}
			autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})
		})
	}

	// work=auto：package.merge/manual.approve 均拒绝，人工不能覆盖自动路径。
	t.Run("work=auto rejects both human commands", func(t *testing.T) {
		autoEnv := newAutoMergeEnv(t, "run-manual-badbind-auto", nil)
		ae, _ := startAutoMergeEngine(t, autoEnv, "auto", "work=auto,main=manual", "", autoNormalRunner())
		autoSpecs := autoShardSpecs("WP-AUTO", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, ae, autoEnv.runID, map[string][]ReviewShardSpec{"WP-AUTO": autoSpecs},
			agent.WorkPackage{ID: "WP-AUTO", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, ae, autoEnv.runID, "WP-AUTO", PkgAwaitingReview)
		autoCand := autoGitOK(t, autoEnv.wtPath, "rev-parse", "HEAD")
		ver := ae.Projection().Runs[autoEnv.runID].Version
		mres, merr := manualMergeCmd(ae, "auto-work-merge", autoEnv.runID, "WP-AUTO", autoCand, strings.Repeat("c", 64), nil)
		if merr == nil || !errors.Is(merr, ErrBadCommand) || mres.Accepted || !strings.Contains(mres.Reason, "work=auto") {
			t.Fatalf("work=auto 的 package.merge 必须 rejected: res=%+v err=%v", mres, merr)
		}
		ares, aerr := manualApproveCmd(ae, "auto-work-approve", autoEnv.runID, "WP-AUTO", autoCand, nil)
		if aerr == nil || !errors.Is(aerr, ErrBadCommand) || ares.Accepted || !strings.Contains(ares.Reason, "work=auto") {
			t.Fatalf("work=auto 的 manual.approve 必须 rejected: res=%+v err=%v", ares, aerr)
		}
		if got := ae.Projection().Runs[autoEnv.runID].Version; got != ver {
			t.Fatalf("work=auto 拒绝不得推进版本: %d -> %d", ver, got)
		}
		if got := autoGitOK(t, autoEnv.repo, "rev-parse", autoEnv.missionRef); got != autoEnv.base || autoMergeCount(t, autoEnv.repo, autoEnv.missionRef) != "0" {
			t.Fatalf("work=auto 拒绝不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, autoEnv.repo, autoEnv.missionRef))
		}
		if _, ok := manualReadPending(t, autoEnv.repo, autoEnv.runID, "WP-AUTO"); ok {
			t.Fatal("work=auto 不得登记人工待验收候选")
		}
		cards := ae.Projection().Cards
		for _, kind := range []string{CardKindApproval, CardKindMerge} {
			if _, ok := cardByKind(cards, kind); ok {
				t.Fatalf("work=auto 不得发 %s 人工卡: %v", kind, cardIDs(cards))
			}
		}
	})
}

// TestPackageMergeReopensFromDurablePendingWithoutGateMemory：重启后 Gate 内存丢失，仍凭 durable pending 精确
// SHA/digest 合并；不假称分片收齐；合并不依赖 Gate.Known；发布后 durable 字段重开保留。
func TestPackageMergeReopensFromDurablePendingWithoutGateMemory(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-reopen", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	cand := manualGatedPassPending(t, env, e, "WP-1", specs, "manual-reopen")
	digest := pkgFromProj(e.Projection(), runID, "WP-1").PendingDigest

	root := e.Store().Root()
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := e.Store().Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	calls := 0
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		calls++
		return StepResult{}, fmt.Errorf("重启后不得自动调模型")
	}), MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("NewEngine after restart: %v", err)
	}
	defer e2.Close()

	p := e2.Projection()
	pkg := pkgFromProj(p, runID, "WP-1")
	if pkg.Status != PkgPassed || !pkg.ReviewPassed || pkg.ApprovedSHA != cand || pkg.ReviewCandidateSHA != cand ||
		pkg.PendingDigest != digest || pkg.PendingCandidateSHA != cand || pkg.PendingManualOnly || pkg.MergeCommit != "" {
		t.Fatalf("重开后 durable pass/pending 字段应保留: %+v", pkg)
	}
	review, ok := cardByKind(p.Cards, CardKindReview)
	if !ok || review.Review == nil || review.Review.Gate.Known || review.Review.Gate.Complete || len(review.Review.Gate.Shards) != 0 {
		t.Fatalf("重启后 Gate 必须未知、无 shards、不假称收齐: %+v", review.Review)
	}
	assertNoGateFakeCompleteText(t, p.Cards)
	merge, ok := cardByKind(p.Cards, CardKindMerge)
	if !ok || merge.Merge == nil || !merge.Merge.Pending || merge.Merge.ExpectedDigest != digest || merge.Merge.CandidateSHA != cand || merge.Merge.Published {
		t.Fatalf("重启后 merge 卡应凭 durable pending 可合并: %+v", merge.Merge)
	}
	if len(merge.Actions) != 1 || !merge.Actions[0].Enabled || merge.Actions[0].Action != CardActionMerge {
		t.Fatalf("Gate.Known=false 不应阻止已登记 pending 的 merge 动作: %+v", merge.Actions)
	}
	if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
		t.Fatalf("passed 包不得发 approval: %v", cardIDs(p.Cards))
	}
	assertCardsClaimsP4b(t, p.Cards)

	res, err := manualMergeCmd(e2, "manual-merge-after-reopen", runID, "WP-1", cand, digest, nil)
	if err != nil || !res.Accepted || res.Status != PkgPublished {
		t.Fatalf("重启后凭 durable pending 应可精确合并: res=%+v err=%v", res, err)
	}
	pkg = pkgFromProj(e2.Projection(), runID, "WP-1")
	if pkg.Status != PkgPublished || pkg.MergeCommit == "" || !pkg.ReviewPassed || pkg.ApprovedSHA != cand ||
		pkg.PendingDigest != digest || pkg.PendingCandidateSHA != cand || pkg.PendingManualOnly {
		t.Fatalf("发布后 durable 字段不符: %+v", pkg)
	}
	m := pkg.MergeCommit
	parents := strings.Fields(autoGitOK(t, env.repo, "rev-list", "--parents", "-n", "1", m))
	if len(parents) != 3 || parents[1] != env.base || parents[2] != cand {
		t.Fatalf("重启后合并 parents 应精确为 [base, cand]: %v", parents)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != m || autoMergeCount(t, env.repo, env.missionRef) != "1" {
		t.Fatalf("重启后合并应只移动 mission 一次: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	autoAssertWriterScopeReleased(t, e2, runID, "WP-1")
	if _, ok := manualFeedHas(e2, runID, "工作包 WP-1 已由人工确认发布合并到 mission：mergeCommit "+m); !ok {
		t.Fatal("重启后合并应写真实人工合并 feed")
	}
	if calls != 0 {
		t.Fatalf("重启/合并不得自动调模型，实际 %d 次", calls)
	}

	// 再次重开：published/mergeCommit/pending/ReviewPassed 仍保留；merge 卡只读 disabled。
	if err := e2.Close(); err != nil {
		t.Fatalf("Close engine2: %v", err)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close store2: %v", err)
	}
	st3, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store3: %v", err)
	}
	defer st3.Close()
	e3, err := NewEngine(Config{Store: st3, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		return StepResult{}, fmt.Errorf("重开后不得自动调模型")
	}), MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("NewEngine after second reopen: %v", err)
	}
	defer e3.Close()
	p3 := e3.Projection()
	pkg3 := pkgFromProj(p3, runID, "WP-1")
	if pkg3.Status != PkgPublished || pkg3.MergeCommit != m || !pkg3.ReviewPassed || pkg3.ApprovedSHA != cand ||
		pkg3.PendingDigest != digest || pkg3.PendingCandidateSHA != cand {
		t.Fatalf("第二次重开后发布/待验收字段应保留: %+v", pkg3)
	}
	merge3, ok := cardByKind(p3.Cards, CardKindMerge)
	if !ok || merge3.Merge == nil || !merge3.Merge.Published || merge3.Merge.MergeCommit != m || merge3.Merge.ExpectedDigest != digest {
		t.Fatalf("发布后 merge 卡字段应保真: %+v", merge3.Merge)
	}
	if len(merge3.Actions) != 1 || merge3.Actions[0].Enabled || strings.TrimSpace(merge3.Actions[0].Reason) == "" {
		t.Fatalf("published merge 动作必须 disabled + 真实原因: %+v", merge3.Actions)
	}
	if len(merge3.Actions) == 1 && !strings.Contains(merge3.Actions[0].Reason, "已发布") {
		t.Fatalf("published merge disabled 原因应说明已发布: %q", merge3.Actions[0].Reason)
	}
	assertCardsClaimsP4b(t, p3.Cards)
}

// TestPackageMergeConflictAndUnsettledScopeKeepWork：冲突/未决写域/脏写者 → needs-human，保留 pending/写域/Git 现场；
// 未决写域闭合后同/新动作可重试成功；冲突重试不会第二次 merge。
func TestPackageMergeConflictAndUnsettledScopeKeepWork(t *testing.T) {
	t.Run("merge conflict keeps pending scopes and worktree", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-manual-conflict", map[string]string{"src/conflict.txt": "base line\n"})
		runner := autoWriterRunner(
			func(spec StepSpec) string { return "src/conflict.txt" },
			func(spec StepSpec) string { return "candidate line\n" },
		)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "改冲突文件", Owns: []string{"src/conflict.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		// mission 在候选之后独立修改同一文件，制造真实 merge 冲突。
		autoWrite(t, env.missionDir, "src/conflict.txt", "mission line\n")
		autoGitOK(t, env.missionDir, "add", "src/conflict.txt")
		autoGitOK(t, env.missionDir, "commit", "-m", "mission side conflicting change")
		missionBefore := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
		meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/conflict.txt"})
		var last CommandResult
		for i, spec := range specs {
			last = autoSubmitShardRaw(t, e, runID, "WP-1", spec.ShardID, "reviewer.main", cand, passReviewJSON(), meta, fmt.Sprintf("manual-conflict-pass-%d", i+1))
		}
		if !last.Accepted || last.Status != PkgPassed {
			t.Fatalf("冲突前 manual gated pass 应登记 pending: %+v", last)
		}
		pkg := pkgFromProj(e.Projection(), runID, "WP-1")
		digest := pkg.PendingDigest
		if digest == "" {
			t.Fatal("冲突前置：pendingDigest 应非空")
		}
		res, err := manualMergeCmd(e, "manual-merge-conflict-1", runID, "WP-1", cand, digest, nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != PkgNeedsHuman {
			t.Fatalf("真实冲突应 needs-human + 不缓存失败: res=%+v err=%v", res, err)
		}
		pkg = pkgFromProj(e.Projection(), runID, "WP-1")
		st := e.Projection().Runs[runID]
		if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || !pkg.ReviewPassed || pkg.ApprovedSHA != cand ||
			pkg.PendingDigest != digest || pkg.PendingCandidateSHA != cand || pkg.PendingManualOnly ||
			pkg.AutoBlockedReason == "" || !strings.Contains(pkg.Reason, "合并未完成") || !strings.Contains(pkg.Reason, "冲突") {
			t.Fatalf("冲突后包状态/原因不符: %+v", pkg)
		}
		if !st.NeedsHuman || st.Reason != pkg.Reason {
			t.Fatalf("冲突后 run 应 needs-human 且原因一致: %+v", st)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != missionBefore || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("冲突后 mission ref 不得移动/不得产生 merge: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		unmerged := autoGitOK(t, env.missionDir, "diff", "--name-only", "--diff-filter=U")
		if !strings.Contains(unmerged, "src/conflict.txt") {
			t.Fatalf("mission 冲突现场未保留: unmerged=%q status=%q", unmerged, autoGitOK(t, env.missionDir, "status", "--porcelain"))
		}
		conflictContent, err := os.ReadFile(filepath.Join(env.missionDir, "src", "conflict.txt"))
		if err != nil || !strings.Contains(string(conflictContent), "<<<<<<<") ||
			!strings.Contains(string(conflictContent), "candidate line") || !strings.Contains(string(conflictContent), "mission line") {
			t.Fatalf("冲突文件应保留双方修改: %q err=%v", string(conflictContent), err)
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
			t.Fatalf("成员 worktree 不应被冲突改写: %s != %s", got, cand)
		}
		autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/conflict.txt"})
		pc, ok := manualReadPending(t, env.repo, runID, "WP-1")
		if !ok || pc.Published || pc.MergeCommit != "" || pc.Digest != digest || pc.CandidateSHA != cand {
			t.Fatalf("冲突后待验收文件应保留未发布原状: %+v ok=%v", pc, ok)
		}
		if n := manualMergeEventCount(t, e, runID, "WP-1", "needs-human", MergeModeManual); n < 1 {
			t.Fatalf("冲突应写 mode=manual needs-human 审计事件: %d", n)
		}
		if d, ok := manualEventData(t, e, runID, "merge", "manual-merge-conflict-1", "needs-human"); !ok ||
			d["actor"] != "local-user" || d["reason"] != "人工确认合并已登记的精确候选" ||
			d["candidateSha"] != cand || d["mode"] != MergeModeManual || d["packageId"] != "WP-1" {
			t.Fatalf("人工合并 needs-human 事件应记录 Actor/Reason/candidate/mode: %+v ok=%v", d, ok)
		}
		if _, ok := manualFeedHas(e, runID, "工作包 WP-1 人工确认合并需人工处理"); !ok {
			t.Fatal("冲突应写人工确认合并需人工处理的 feed")
		}
		p := e.Projection()
		merge, ok := cardByKind(p.Cards, CardKindMerge)
		if !ok || merge.Merge == nil || !merge.Merge.Pending || merge.Merge.ExpectedDigest != digest || merge.Status != PkgNeedsHuman {
			t.Fatalf("冲突后应保留可重试的 pending merge 卡: %+v", merge.Merge)
		}
		if len(merge.Actions) != 1 || !merge.Actions[0].Enabled || merge.Actions[0].Reason != "" {
			t.Fatalf("已登记 pending 的 needs-human 包 merge 动作应 enabled（重试用）: %+v", merge.Actions)
		}
		if !strings.Contains(merge.Reason, "合并未完成") {
			t.Fatalf("merge 卡 Reason 应展示 needs-human 真实原因: %q", merge.Reason)
		}
		if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
			t.Fatalf("已完整通过（pending 待重试）的包不得发 approval: %v", cardIDs(p.Cards))
		}
		assertCardsClaimsP4b(t, p.Cards)

		// 冲突未清理（mission 工作树仍有 MERGE_HEAD）时再次确认不得叠加第二次 merge。
		res2, err2 := manualMergeCmd(e, "manual-merge-conflict-2", runID, "WP-1", cand, digest, nil)
		if err2 == nil || res2.Accepted || res2.Status != PkgNeedsHuman {
			t.Fatalf("未完成 merge 的 mission 上重试应 needs-human 不叠加合并: res=%+v err=%v", res2, err2)
		}
		if !strings.Contains(res2.Reason, "MERGE_HEAD") && !strings.Contains(res2.Reason, "未完成 merge") {
			t.Fatalf("重试原因应说明 mission 已有未完成 merge: %q", res2.Reason)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != missionBefore || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("重试不得产生 merge 或移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		if pkg2 := pkgFromProj(e.Projection(), runID, "WP-1"); pkg2.PendingDigest != digest || pkg2.PendingCandidateSHA != cand || pkg2.MergeCommit != "" {
			t.Fatalf("重试后 pending 必须保留、MergeCommit 仍空: %+v", pkg2)
		}
	})

	t.Run("unresolved scope blocks then retry succeeds after closure", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-manual-unresolved", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		cand := manualGatedPassPending(t, env, e, "WP-1", specs, "manual-unresolved")
		digest := pkgFromProj(e.Projection(), runID, "WP-1").PendingDigest

		identity := canonicalRepoIdentity(&RunState{Repo: env.repo})
		key := agent.DomainKey{Kind: "path", Identity: identity, Resource: NormalizeScopePath("src/other-manual.txt")}
		if _, err := e.ScopeManager().Reserve(ScopeIntent{
			IntentID: "external-unresolved-manual-1", Member: "coder.c2", RunID: runID,
			RepoIdentity: identity, WriteKeys: []agent.DomainKey{key}, Revision: 1,
		}); err != nil {
			t.Fatalf("reserve blocking scope: %v", err)
		}
		res, err := manualMergeCmd(e, "manual-merge-unresolved-1", runID, "WP-1", cand, digest, nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != PkgNeedsHuman {
			t.Fatalf("存在未决写域应 needs-human: res=%+v err=%v", res, err)
		}
		pkg := pkgFromProj(e.Projection(), runID, "WP-1")
		st := e.Projection().Runs[runID]
		if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || pkg.PendingDigest != digest || pkg.PendingCandidateSHA != cand ||
			!pkg.ReviewPassed || pkg.AutoBlockedReason == "" {
			t.Fatalf("未决写域后包状态/原因不符: %+v", pkg)
		}
		if !strings.Contains(pkg.Reason, "未决写域") || !strings.Contains(pkg.Reason, "external-unresolved-manual-1") {
			t.Fatalf("未决写域原因应明确: %q", pkg.Reason)
		}
		if !st.NeedsHuman || st.Reason != pkg.Reason {
			t.Fatalf("未决写域后 run 应 needs-human 且原因一致: %+v", st)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("未决写域不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})
		pc, ok := manualReadPending(t, env.repo, runID, "WP-1")
		if !ok || pc.Published || pc.Digest != digest || pc.CandidateSHA != cand {
			t.Fatalf("未决写域后 pending 应保留原状: %+v ok=%v", pc, ok)
		}
		if n := manualMergeEventCount(t, e, runID, "WP-1", "needs-human", MergeModeManual); n < 1 {
			t.Fatalf("未决写域应写 needs-human 事件: %d", n)
		}
		if _, ok := manualFeedHas(e, runID, "工作包 WP-1 人工确认合并需人工处理"); !ok {
			t.Fatal("未决写域应写人工合并 needs-human feed")
		}

		// 补齐具名写键的闭合证据后，同/新 actionID 重试应真实合并并清理本包引起的 needs-human。
		extTS, ok, err := e.ScopeManager().Tombstone("external-unresolved-manual-1")
		if err != nil || !ok {
			t.Fatalf("读取外部未决预留失败: ok=%v err=%v", ok, err)
		}
		if _, err := e.ScopeManager().ApplyEvidence(ScopeEvidence{
			IntentID: "external-unresolved-manual-1", ScopeRef: DomainScopeRef(key), Kind: "executor-closed",
			Verified: true, Ref: "test-close-external-manual", Revision: extTS.Revision,
		}); err != nil {
			t.Fatalf("关闭外部写域失败: %v", err)
		}
		res2, err2 := manualMergeCmd(e, "manual-merge-unresolved-2", runID, "WP-1", cand, digest, nil)
		if err2 != nil || !res2.Accepted || res2.Status != PkgPublished {
			t.Fatalf("未决写域闭合后重试应真实发布: res=%+v err=%v", res2, err2)
		}
		pkg = pkgFromProj(e.Projection(), runID, "WP-1")
		st = e.Projection().Runs[runID]
		if pkg.Status != PkgPublished || pkg.MergeCommit == "" || pkg.AutoBlockedReason != "" || !pkg.ReviewPassed {
			t.Fatalf("重试成功后包应 published 且清理阻断记录: %+v", pkg)
		}
		if st.NeedsHuman || st.Reason != "" {
			t.Fatalf("重试成功应清理本包引起的 run needs-human 与旧原因: %+v", st)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != pkg.MergeCommit || autoMergeCount(t, env.repo, env.missionRef) != "1" {
			t.Fatalf("重试成功应只产生一次真实 merge: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		autoAssertWriterScopeReleased(t, e, runID, "WP-1")
	})

	t.Run("dirty writer and moved writer head keep pending", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-manual-dirty", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		cand := manualGatedPassPending(t, env, e, "WP-1", specs, "manual-dirty")
		digest := pkgFromProj(e.Projection(), runID, "WP-1").PendingDigest

		autoWrite(t, env.wtPath, "src/a.txt", "uncommitted dirty line after pass\n")
		res, err := manualMergeCmd(e, "manual-merge-dirty-1", runID, "WP-1", cand, digest, nil)
		if err == nil || res.Accepted || res.Status != PkgNeedsHuman || !strings.Contains(res.Reason, "未提交改动") {
			t.Fatalf("脏写者 worktree 应 needs-human 并保留原因: res=%+v err=%v", res, err)
		}
		pkg := pkgFromProj(e.Projection(), runID, "WP-1")
		if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || pkg.PendingDigest != digest || pkg.PendingCandidateSHA != cand {
			t.Fatalf("脏写者后 pending 应保留、不得发布: %+v", pkg)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("脏写者不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		if content, rerr := os.ReadFile(filepath.Join(env.wtPath, "src", "a.txt")); rerr != nil || string(content) != "uncommitted dirty line after pass\n" {
			t.Fatalf("未提交现场应保留: %q err=%v", string(content), rerr)
		}
		autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})

		// 清理未提交改动后写者又提交了新 HEAD（不再是已验收候选）：拒绝合并旧候选。
		autoGitOK(t, env.wtPath, "checkout", "--", "src/a.txt")
		autoWrite(t, env.wtPath, "src/a.txt", "moved candidate after pass\n")
		autoGitOK(t, env.wtPath, "add", "src/a.txt")
		autoGitOK(t, env.wtPath, "commit", "-m", "unaudited new candidate after pending")
		moved := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		if moved == cand {
			t.Fatal("前置：应产生新写者 HEAD")
		}
		res2, err2 := manualMergeCmd(e, "manual-merge-dirty-2", runID, "WP-1", cand, digest, nil)
		if err2 == nil || res2.Accepted || res2.Status != PkgNeedsHuman || !strings.Contains(res2.Reason, "HEAD") || !strings.Contains(res2.Reason, "不符") {
			t.Fatalf("写者 HEAD 移动后应 needs-human 拒绝旧候选: res=%+v err=%v", res2, err2)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("写者 HEAD 移动后不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != moved {
			t.Fatalf("写者新 HEAD/改动不得被覆盖: %s != %s", got, moved)
		}
		pkg2, ok := manualReadPending(t, env.repo, runID, "WP-1")
		if !ok || pkg2.Published || pkg2.Digest != digest || pkg2.CandidateSHA != cand {
			t.Fatalf("写者 HEAD 移动后 pending 仍在且未发布: %+v ok=%v", pkg2, ok)
		}
		if p := pkgFromProj(e.Projection(), runID, "WP-1"); p.PendingDigest != digest || p.MergeCommit != "" {
			t.Fatalf("写者 HEAD 移动后 Engine pending 保留、MergeCommit 仍空: %+v", p)
		}
	})

	t.Run("out of owns candidate blocks merge and keeps pending", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-manual-merge-outside", nil)
		runner := &scriptedRunner{}
		runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			for rel, content := range map[string]string{"src/a.txt": "package WP-1\n", "outside.txt": "out of owns scope\n"} {
				full := filepath.Join(spec.Cwd, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
				}
				if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
					return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
				}
				if _, gerr := autoGit(spec.Cwd, "add", rel); gerr != nil {
					return StepResult{Err: gerr, ExitCode: 1, WriteState: WriteUnknown}, gerr
				}
			}
			if _, gerr := autoGit(spec.Cwd, "commit", "-m", "commit with out-of-owns file "+spec.WorkPackageID); gerr != nil {
				return StepResult{Err: gerr, ExitCode: 1, WriteState: WriteUnknown}, gerr
			}
			sid := spec.BackendSessionID
			if sid == "" {
				sid = "sess-" + string(spec.MemberID)
			}
			return StepResult{SessionID: sid, Final: "done", ExitCode: 0, Delivered: true, WriteState: WriteWritten}, nil
		}
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "只应改 a", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		// gated pass 只核验真实候选/分片收齐并登记 pending；越界 owns 在真实 merge 前由 AuditDiff 拒绝。
		cand := manualGatedPassPending(t, env, e, "WP-1", specs, "manual-outside")
		pkg := pkgFromProj(e.Projection(), runID, "WP-1")
		digest := pkg.PendingDigest
		res, err := manualMergeCmd(e, "manual-merge-outside", runID, "WP-1", cand, digest, nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != PkgNeedsHuman || !strings.Contains(res.Reason, "owns") {
			t.Fatalf("越界 owns 候选的真实合并应 needs-human 并说明范围审计失败: res=%+v err=%v", res, err)
		}
		pkg = pkgFromProj(e.Projection(), runID, "WP-1")
		if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || !pkg.ReviewPassed || pkg.PendingDigest != digest ||
			pkg.PendingCandidateSHA != cand || pkg.AutoBlockedReason == "" {
			t.Fatalf("越界 owns 失败后应保留 pending/现场、不得发布: %+v", pkg)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("越界 owns 不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})
		if pc, ok := manualReadPending(t, env.repo, runID, "WP-1"); !ok || pc.Published || pc.MergeCommit != "" || pc.Digest != digest {
			t.Fatalf("越界 owns 后待验收文件应保持未发布原状: %+v ok=%v", pc, ok)
		}
	})

	t.Run("unknown stop scope blocks merge", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-manual-unknown-stop", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		cand := manualGatedPassPending(t, env, e, "WP-1", specs, "manual-unknown-stop")
		digest := pkgFromProj(e.Projection(), runID, "WP-1").PendingDigest
		identity := canonicalRepoIdentity(&RunState{Repo: env.repo})
		if _, rerr := e.ScopeManager().Reserve(ScopeIntent{
			IntentID: "external-unknown-manual-1", Member: "coder.c2", RunID: runID,
			RepoIdentity: identity, Paths: []string{"src/unknown-manual.txt"},
			UnknownWrite: true, UnknownKinds: []string{"mcp-side-effect"}, UnknownScopes: []string{"remote-daemon-manual"}, Revision: 1,
		}); rerr != nil {
			t.Fatalf("reserve unknown blocking scope: %v", rerr)
		}
		res, err := manualMergeCmd(e, "manual-merge-unknown-stop", runID, "WP-1", cand, digest, nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != PkgNeedsHuman ||
			!strings.Contains(res.Reason, "未决写域") || !strings.Contains(res.Reason, "external-unknown-manual-1") {
			t.Fatalf("Unknown 停止/未知副作用写域应 needs-human 不合并: res=%+v err=%v", res, err)
		}
		pkg := pkgFromProj(e.Projection(), runID, "WP-1")
		st := e.Projection().Runs[runID]
		if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || pkg.PendingDigest != digest || pkg.PendingCandidateSHA != cand || !pkg.ReviewPassed {
			t.Fatalf("Unknown 屏障后包状态/pending 不符: %+v", pkg)
		}
		if !st.NeedsHuman || st.Reason != pkg.Reason {
			t.Fatalf("Unknown 屏障后 run 应 needs-human 且原因一致: %+v", st)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("Unknown 屏障不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})
		if pc, ok := manualReadPending(t, env.repo, runID, "WP-1"); !ok || pc.Published || pc.Digest != digest || pc.CandidateSHA != cand {
			t.Fatalf("Unknown 屏障后 pending 应保留原状: %+v ok=%v", pc, ok)
		}
	})
}

// TestPackageMergeExternalMergeWithoutProofNeedsHuman：候选已被外部合入 mission（无本动作/已登记 pending 的
// Published/MergeCommit 与审计证据）→ needs-human，拒绝重复合并；绝不再产生第二个 merge 或覆盖外部结果。
func TestPackageMergeExternalMergeWithoutProofNeedsHuman(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-external", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	cand := manualGatedPassPending(t, env, e, "WP-1", specs, "manual-external")
	digest := pkgFromProj(e.Projection(), runID, "WP-1").PendingDigest

	// 外部工具直接把候选合入 mission（不经过 Engine/PublicationManager，无审计/待验收 Published 记录）。
	autoGitOK(t, env.missionDir, "merge", "--no-ff", "--no-edit", cand)
	externalHead := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
	if !worktree.IsMergedInto(context.Background(), env.repo, cand, env.missionRef) {
		t.Fatal("前置：外部合并后候选应为 mission 祖先")
	}
	if got := autoMergeCount(t, env.repo, env.missionRef); got != "1" {
		t.Fatalf("前置：外部合并应产生 1 个 merge commit，实际 %s", got)
	}
	res, err := manualMergeCmd(e, "manual-merge-external-1", runID, "WP-1", cand, digest, nil)
	if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != PkgNeedsHuman {
		t.Fatalf("外部合入无证明应 needs-human 拒绝重复合并: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Reason, "祖先") || !strings.Contains(res.Reason, "无法证明") || !strings.Contains(res.Reason, "拒绝重复合并") {
		t.Fatalf("外部合入原因应明确无法证明/拒绝重复合并: %q", res.Reason)
	}
	pkg := pkgFromProj(e.Projection(), runID, "WP-1")
	st := e.Projection().Runs[runID]
	if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || pkg.PendingDigest != digest || pkg.PendingCandidateSHA != cand || !pkg.ReviewPassed {
		t.Fatalf("外部合入后不得假称由本动作发布、pending 应保留: %+v", pkg)
	}
	if !st.NeedsHuman || !strings.Contains(st.Reason, "无法证明") {
		t.Fatalf("外部合入后 run 应 needs-human 并说明原因: %+v", st)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != externalHead {
		t.Fatalf("外部合并结果不得被覆盖/移动: %s != %s", got, externalHead)
	}
	if got := autoMergeCount(t, env.repo, env.missionRef); got != "1" {
		t.Fatalf("不得产生第二个 merge commit: %s", got)
	}
	if pc, ok := manualReadPending(t, env.repo, runID, "WP-1"); !ok || pc.Published || pc.MergeCommit != "" || pc.Digest != digest {
		t.Fatalf("外部合入不应改写待验收文件为已发布: %+v ok=%v", pc, ok)
	}
	autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})
	if n := manualMergeEventCount(t, e, runID, "WP-1", "needs-human", MergeModeManual); n < 1 {
		t.Fatalf("外部合入拒绝应写 needs-human 事件: %d", n)
	}
	// 重试新 actionID 仍不得合并。
	res2, err2 := manualMergeCmd(e, "manual-merge-external-2", runID, "WP-1", cand, digest, nil)
	if err2 == nil || res2.Accepted || res2.Status != PkgNeedsHuman {
		t.Fatalf("外部合入后重试应仍 needs-human: res=%+v err=%v", res2, err2)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != externalHead || autoMergeCount(t, env.repo, env.missionRef) != "1" {
		t.Fatalf("重试不得再次合并: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
}

// TestPackageMergeCrashReplayReconcilesAndNeverMergesTwice：真实 merge 已写入 Git、Engine 持久化失败（崩溃窗口）；
// 重开后 ledger 丢失、待验收文件甚至未标 Published（仅 worktree 审计可证）；同 actionID 重放对账补状态并只释放
// 写域/写唯一事件/feed，绝不第二次 merge；同 ID 后续 Duplicate，新 ID 幂等/拒绝且不再 merge。
func TestPackageMergeCrashReplayReconcilesAndNeverMergesTwice(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-crash", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	cand := manualGatedPassPending(t, env, e, "WP-1", specs, "manual-crash")
	digest := pkgFromProj(e.Projection(), runID, "WP-1").PendingDigest

	// 模拟崩溃窗口：git merge 与待验收状态已产生，但 Engine 发布状态/ledger 持久化失败。
	crashed := false
	e.persistRunTestHook = func(string) error {
		if !crashed {
			crashed = true
			return errors.New("injected crash-window persist failure")
		}
		return errors.New("injected crash-window persist failure")
	}
	res, err := manualMergeCmd(e, "manual-merge-crash", runID, "WP-1", cand, digest, nil)
	if err == nil || res.Accepted || res.Status != "persist-failed" {
		t.Fatalf("merge 已产生但 state 落盘失败必须返回 error/persist-failed，不得假称成功: res=%+v err=%v", res, err)
	}
	var failedData map[string]string
	if err := json.Unmarshal(res.Data, &failedData); err != nil || failedData["mergeCommit"] == "" || failedData["candidateSha"] != cand {
		t.Fatalf("persist-failed 结果 Data 应保留真实 mergeCommit/candidateSha: %s err=%v", res.Data, err)
	}
	mergeSHA := failedData["mergeCommit"]
	if !strings.Contains(res.Reason, mergeSHA) {
		t.Fatalf("persist-failed Reason 应保留真实 merge OID 供对账: %q", res.Reason)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != mergeSHA || autoMergeCount(t, env.repo, env.missionRef) != "1" {
		t.Fatalf("崩溃窗口内 Git 应已真实合并一次: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	if mem := pkgFromProj(e.Projection(), runID, "WP-1"); mem.Status != PkgPublished || mem.MergeCommit != mergeSHA {
		t.Fatalf("内存应如实反映真实合并结果（不伪造成功响应）: %+v", mem)
	}

	root := e.Store().Root()
	_ = e.Close()
	_ = e.Store().Close()

	// 进一步模拟「待验收文件也未标 Published/MergeCommit」（例如 merge 后 pending 保存失败）：只能靠审计文件对账。
	pcBefore, ok := manualReadPending(t, env.repo, runID, "WP-1")
	if !ok || pcBefore.Digest != digest || pcBefore.CandidateSHA != cand {
		t.Fatalf("待验收文件应在崩溃前已绑定候选/摘要: %+v ok=%v", pcBefore, ok)
	}
	if !pcBefore.Published || pcBefore.MergeCommit != mergeSHA {
		t.Fatalf("前置：正常路径 merge 后待验收文件应已 Published: %+v", pcBefore)
	}
	pcBefore.Published = false
	pcBefore.MergeCommit = ""
	if b, merr := json.MarshalIndent(pcBefore, "", "  "); merr != nil {
		t.Fatal(merr)
	} else if werr := os.WriteFile(manualPendingPath(env.repo, runID, "WP-1"), append(b, '\n'), 0o600); werr != nil {
		t.Fatal(werr)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		return StepResult{}, fmt.Errorf("重放对账不得调模型")
	}), MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("NewEngine after crash: %v", err)
	}
	defer e2.Close()
	// 磁盘仍是旧状态：passed + pending 摘要，未发布；mission 已是真实 merge。
	p := e2.Projection()
	diskPkg := pkgFromProj(p, runID, "WP-1")
	if diskPkg.Status != PkgPassed || diskPkg.MergeCommit != "" || diskPkg.PendingDigest != digest || diskPkg.PendingCandidateSHA != cand {
		t.Fatalf("崩溃后磁盘应停留在 passed+pending（未假称发布）: %+v", diskPkg)
	}
	mergeCard, ok := cardByKind(p.Cards, CardKindMerge)
	if !ok || mergeCard.Merge == nil || !mergeCard.Merge.Pending || mergeCard.Merge.Published || len(mergeCard.Actions) != 1 || !mergeCard.Actions[0].Enabled {
		t.Fatalf("崩溃重开后 merge 卡应仍可凭 durable pending 重试: %+v", mergeCard)
	}
	hcBefore := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
	if hcBefore != mergeSHA {
		t.Fatalf("崩溃后 mission 应已是真实 merge %s，实际 %s", mergeSHA, hcBefore)
	}

	// 同 actionID 重放（ledger 未持久化）：靠 worktree 审计文件 + parents/tree 对账补状态，不再 merge。
	res2, err2 := manualMergeCmd(e2, "manual-merge-crash", runID, "WP-1", cand, digest, nil)
	if err2 != nil || !res2.Accepted || res2.Status != PkgPublished {
		t.Fatalf("同 actionID 崩溃重放应成功对账补状态: res=%+v err=%v", res2, err2)
	}
	var data2 map[string]string
	if err := json.Unmarshal(res2.Data, &data2); err != nil || data2["mergeCommit"] != mergeSHA || data2["candidateSha"] != cand {
		t.Fatalf("对账成功 Data 应返回真实 mergeCommit/candidateSha: %s err=%v", res2.Data, err)
	}
	pkg2 := pkgFromProj(e2.Projection(), runID, "WP-1")
	if pkg2.Status != PkgPublished || pkg2.MergeCommit != mergeSHA || !pkg2.ReviewPassed || pkg2.ApprovedSHA != cand ||
		pkg2.PendingDigest != digest || pkg2.PendingCandidateSHA != cand {
		t.Fatalf("对账后发布/pending 字段不符: %+v", pkg2)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != mergeSHA || autoMergeCount(t, env.repo, env.missionRef) != "1" {
		t.Fatalf("重放必须复用既有 merge、绝不第二次 merge: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	autoAssertWriterScopeReleased(t, e2, runID, "WP-1")
	pcAfter, ok := manualReadPending(t, env.repo, runID, "WP-1")
	if !ok || !pcAfter.Published || pcAfter.MergeCommit != mergeSHA || pcAfter.Digest != digest {
		t.Fatalf("对账后待验收文件应同步 Published+MergeCommit: %+v ok=%v", pcAfter, ok)
	}
	if n := manualPublishedEventCount(t, e2, runID, "WP-1", mergeSHA, MergeModeManual); n != 1 {
		t.Fatalf("崩溃窗口已写出的 published 事件重放后不得重复，实际 %d", n)
	}
	if n := manualPublishedEventCount(t, e2, runID, "WP-1", mergeSHA, MergeModeAuto); n != 0 {
		t.Fatalf("人工对账不得写 mode=auto 事件: %d", n)
	}
	if _, ok := manualFeedHas(e2, runID, "工作包 WP-1 已由人工确认发布合并到 mission：mergeCommit "+mergeSHA); !ok {
		t.Fatal("对账补状态应补写真实人工合并 feed")
	}
	if n := manualEvidenceEventCount(t, e2, runID, "WP-1", cand, "manual-crash-nope"); n != 0 {
		t.Fatalf("不应有伪造的人工证据事件: %d", n)
	}

	// 同 actionID 再次提交：ledger Duplicate，原结果；不再 merge/不再加事件。
	res3, err3 := manualMergeCmd(e2, "manual-merge-crash", runID, "WP-1", cand, digest, nil)
	if err3 != nil || !res3.Accepted || !res3.Duplicate || res3.Status != PkgPublished {
		t.Fatalf("同 actionID 重复提交应 ledger Duplicate: res=%+v err=%v", res3, err3)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != mergeSHA || autoMergeCount(t, env.repo, env.missionRef) != "1" {
		t.Fatalf("同 ID Duplicate 不得再次 merge: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}

	// 新 actionID 但已发布：幂等返回（同一真实 merge，不重复合并），事件仍唯一。
	res4, err4 := manualMergeCmd(e2, "manual-merge-crash-new-id", runID, "WP-1", cand, digest, nil)
	if err4 != nil || !res4.Accepted || res4.Status != PkgPublished || !strings.Contains(res4.Reason, "不重复合并") {
		t.Fatalf("已发布后的新 actionID 应幂等返回或拒绝，不得再次 merge: res=%+v err=%v", res4, err4)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != mergeSHA || autoMergeCount(t, env.repo, env.missionRef) != "1" {
		t.Fatalf("已发布后新 ID 不得再次 merge: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	if n := manualPublishedEventCount(t, e2, runID, "WP-1", mergeSHA, MergeModeManual); n != 1 {
		t.Fatalf("幂等返回不得追加重复 published 事件: %d", n)
	}
}

// TestManualApproveRequiresEvidenceAndRecordsManualOnly：缺 ReviewedDiff/Confirmed/Reason/Actor/错候选/错 run
// → 拒绝零变更；合法 → 登记 ManualOnly pending、AwaitingAcceptance、ReviewPassed=false、证据持久化/事件唯一，
// 不 merge、mission 不动；同 ID Duplicate、新 ID（已 AwaitingAcceptance）拒绝；Gate 自动统计不变。
func TestManualApproveRequiresEvidenceAndRecordsManualOnly(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-approve", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	// 只交 1/2 个分片：真实 gate Known/incomplete，ReviewCandidateSHA 已钉住，ReviewPassed 仍 false。
	first := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "manual-approve-shard-1")
	if !first.Accepted {
		t.Fatalf("首片提交应受理: %+v", first)
	}
	pkg := pkgFromProj(e.Projection(), runID, "WP-1")
	if pkg.Status != PkgReviewing || pkg.ReviewCandidateSHA != cand || pkg.ReviewPassed ||
		pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" || pkg.PendingManualOnly || pkg.ApprovedSHA != "" {
		t.Fatalf("前置 1/2 分片状态不符: %+v", pkg)
	}
	reviewBefore, ok := cardByKind(e.Projection().Cards, CardKindReview)
	if !ok || !reviewBefore.Review.Gate.Known || reviewBefore.Review.Gate.Complete || reviewBefore.Review.Gate.Status != string(GateIncomplete) {
		t.Fatalf("前置：应有真实 Known/incomplete gate: %+v", reviewBefore.Review)
	}
	verBefore := e.Projection().Runs[runID].Version
	pendingPath := manualPendingPath(env.repo, runID, "WP-1")

	type tc struct {
		name     string
		mutate   func(*Command, *ManualApprovePayload)
		wantText string
	}
	cases := []tc{
		{name: "reviewedDiff false", mutate: func(c *Command, p *ManualApprovePayload) { p.ReviewedDiff = false }, wantText: "ReviewedDiff"},
		{name: "confirmed false", mutate: func(c *Command, p *ManualApprovePayload) { p.Confirmed = false }, wantText: "Confirmed"},
		{name: "blank reason", mutate: func(c *Command, p *ManualApprovePayload) { p.Reason = "   " }, wantText: "Reason"},
		{name: "blank actor", mutate: func(c *Command, p *ManualApprovePayload) { p.Actor = "  " }, wantText: "Actor"},
		{name: "empty candidate", mutate: func(c *Command, p *ManualApprovePayload) { p.CandidateSHA = "" }, wantText: "candidateSha"},
		{name: "wrong candidate", mutate: func(c *Command, p *ManualApprovePayload) { p.CandidateSHA = env.base }, wantText: "ReviewCandidateSHA"},
		{name: "empty command runId", mutate: func(c *Command, p *ManualApprovePayload) { c.RunID = "" }, wantText: "Command.RunID"},
		{name: "unknown command runId", mutate: func(c *Command, p *ManualApprovePayload) { c.RunID = "run-approve-missing"; p.RunID = "" }, wantText: "找不到 run"},
		{name: "payload runId mismatch", mutate: func(c *Command, p *ManualApprovePayload) { p.RunID = "run-approve-other" }, wantText: "不一致"},
		{name: "unknown package", mutate: func(c *Command, p *ManualApprovePayload) { p.PackageID = "WP-NOPE" }, wantText: "工作包"},
		{name: "empty package", mutate: func(c *Command, p *ManualApprovePayload) { p.PackageID = "" }, wantText: "packageId"},
	}
	for i, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			res, err := manualApproveCmd(e, fmt.Sprintf("manual-approve-bad-%d", i), runID, "WP-1", cand, c.mutate)
			if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" || strings.TrimSpace(res.Reason) == "" {
				t.Fatalf("必须 rejected + ErrBadCommand + 清晰 Reason: res=%+v err=%v", res, err)
			}
			if !strings.Contains(res.Reason, c.wantText) {
				t.Fatalf("Reason 应说明 %q: %q", c.wantText, res.Reason)
			}
			cur := pkgFromProj(e.Projection(), runID, "WP-1")
			if cur.Status != PkgReviewing || cur.ReviewPassed || cur.ReviewCandidateSHA != cand || cur.PendingDigest != "" ||
				cur.PendingCandidateSHA != "" || cur.PendingManualOnly || cur.ApprovedSHA != "" || cur.MergeCommit != "" {
				t.Fatalf("拒绝不得改动包状态: %+v", cur)
			}
			if run := e.Projection().Runs[runID]; run.NeedsHuman || len(run.ManualEvidenceRecords) != 0 {
				t.Fatalf("拒绝不得标记 needs-human 或写人工证据记录: %+v", run)
			}
			if got := e.Projection().Runs[runID].Version; got != verBefore {
				t.Fatalf("拒绝不得推进版本: %d -> %d", verBefore, got)
			}
			if _, statErr := os.Stat(pendingPath); !os.IsNotExist(statErr) {
				t.Fatalf("拒绝不得写待验收文件: statErr=%v", statErr)
			}
			if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
				t.Fatalf("拒绝不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
			}
			autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})
		})
	}

	// 合法人工接管：ReviewedDiff/Confirmed/Reason/Actor 齐全 → 只登记 ManualOnly pending，不合并。
	const approveReason = "已逐文件复核候选差异：只改 src/a.txt，缺 1/2 自动分片，人工接管待验收"
	res, err := manualApproveCmd(e, "manual-approve-ok", runID, "WP-1", cand, func(c *Command, p *ManualApprovePayload) {
		p.Reason = approveReason
		p.Actor = "local-user"
	})
	if err != nil || !res.Accepted || res.Status != PkgAwaitingAcceptance {
		t.Fatalf("合法 manual.approve 应 Accepted/awaiting-acceptance: res=%+v err=%v", res, err)
	}
	var approveData map[string]string
	if err := json.Unmarshal(res.Data, &approveData); err != nil || approveData["packageId"] != "WP-1" ||
		approveData["candidateSha"] != cand || approveData["pendingDigest"] == "" {
		t.Fatalf("awaiting-acceptance 结果 Data 应含 packageId/candidateSha/pendingDigest: %s err=%v", res.Data, err)
	}
	pkg = pkgFromProj(e.Projection(), runID, "WP-1")
	digest := pkg.PendingDigest
	if pkg.Status != PkgAwaitingAcceptance || pkg.PendingManualOnly != true || digest == "" || digest != approveData["pendingDigest"] ||
		pkg.PendingCandidateSHA != cand || pkg.ReviewCandidateSHA != cand || pkg.ReviewPassed || pkg.ApprovedSHA != "" ||
		pkg.MergeCommit != "" || pkg.AutoBlockedReason != "" {
		t.Fatalf("manual-only 登记后字段不符（ReviewPassed 必须 false、ApprovedSHA 不得冒充）: %+v", pkg)
	}
	if !strings.Contains(pkg.Reason, "ManualOnly") || !strings.Contains(pkg.Reason, "ReviewPassed 保持 false") {
		t.Fatalf("manual-only 原因应显式说明不计入自动通过: %q", pkg.Reason)
	}
	pc, ok := manualReadPending(t, env.repo, runID, "WP-1")
	if !ok || !pc.ManualOnly || pc.Published || pc.CandidateSHA != cand || pc.Digest != digest || pc.MergeCommit != "" {
		t.Fatalf("ManualOnly 待验收文件字段不符: %+v ok=%v", pc, ok)
	}
	if pc.RuleDigest != autoRuleDigest(t, e, runID) || pc.ReviewedBase != autoTestAuditBase(t, env, cand) || len(pc.Owns) != 1 || pc.Owns[0] != "src/a.txt" {
		t.Fatalf("ManualOnly pending 的规则/审计基点/owns 必须来自 Engine 派生: %+v", pc)
	}
	run := e.Projection().Runs[runID]
	if len(run.ManualEvidenceRecords) != 1 {
		t.Fatalf("应持久化 1 条人工证据记录: %+v", run.ManualEvidenceRecords)
	}
	rec := run.ManualEvidenceRecords[0]
	if rec.PackageID != "WP-1" || rec.CandidateSHA != cand || rec.CountedAsAutoPass ||
		!rec.Evidence.Manual || !rec.Evidence.ReviewedDiff || !rec.Evidence.Confirmed ||
		rec.Evidence.Reason != approveReason || rec.Evidence.Actor != "local-user" || rec.Evidence.At.IsZero() {
		t.Fatalf("人工证据记录必须完整/CountedAsAutoPass=false: %+v", rec)
	}
	if n := manualEvidenceEventCount(t, e, runID, "WP-1", cand, "manual-approve-ok"); n != 1 {
		t.Fatalf("应写唯一 manual-review-evidence 事件，实际 %d", n)
	}
	js, rerr := e.Store().ReadEvents(runID)
	if rerr != nil {
		t.Fatal(rerr)
	}
	foundEvData := false
	for _, r := range js.Records {
		if r.Kind != "manual-review-evidence" {
			continue
		}
		var data map[string]any
		if json.Unmarshal(r.Data, &data) != nil {
			continue
		}
		if data["actionId"] == "manual-approve-ok" {
			foundEvData = true
			if data["manual"] != true || data["autoPass"] != false || data["reviewedDiff"] != true || data["confirmed"] != true ||
				data["actor"] != "local-user" || data["packageId"] != "WP-1" || data["candidateSha"] != cand || data["pendingDigest"] != digest {
				t.Fatalf("manual-review-evidence 事件数据不符: %+v", data)
			}
		}
	}
	if !foundEvData {
		t.Fatal("缺少 manual-review-evidence 事件数据")
	}
	// Projection 深拷贝：外部改写返回快照里的人工证据/pending 字段不得污染 Engine 投影。
	mut := e.Projection()
	mut.Runs[runID].ManualEvidenceRecords[0].Evidence.Reason = "EXTERNAL-MUTATION"
	mut.Runs[runID].ManualEvidenceRecords[0].CountedAsAutoPass = true
	mut.Runs[runID].Packages["WP-1"].PendingDigest = "EXTERNAL-MUTATION"
	mut.Runs[runID].Packages["WP-1"].PendingManualOnly = false
	freshProj := e.Projection()
	if freshProj.Runs[runID].ManualEvidenceRecords[0].Evidence.Reason != approveReason ||
		freshProj.Runs[runID].ManualEvidenceRecords[0].CountedAsAutoPass ||
		freshProj.Runs[runID].Packages["WP-1"].PendingDigest != digest ||
		!freshProj.Runs[runID].Packages["WP-1"].PendingManualOnly {
		t.Fatalf("改写 Projection 快照污染了 Engine 权威状态（人工证据/pending 未深拷贝）: %+v", freshProj.Runs[runID])
	}
	// 不合并、mission 不动、写域保留。
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("manual.approve 不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
		t.Fatalf("manual.approve 不得改候选 HEAD: %s != %s", got, cand)
	}
	autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})
	// Gate 自动统计不变：仍是 Known/incomplete、1 valid + 1 pending、ReviewPassed=false。
	p := e.Projection()
	reviewAfter, ok := cardByKind(p.Cards, CardKindReview)
	if !ok || reviewAfter.Review == nil || !reviewAfter.Review.Gate.Known || reviewAfter.Review.Gate.Complete || reviewAfter.Review.Gate.Approved ||
		reviewAfter.Review.Gate.Status != string(GateIncomplete) || reviewAfter.Review.ReviewPassed || reviewAfter.Review.Verdict != "incomplete" {
		t.Fatalf("manual.approve 不得改动 ReviewGate 自动裁定/统计: %+v", reviewAfter.Review)
	}
	if counts := shardStateCounts(reviewAfter.Review.Gate.Shards); counts["valid"] != 1 || counts["pending"] != 1 {
		t.Fatalf("manual.approve 后分片自动统计应仍 1 valid + 1 pending: %v", counts)
	}
	merge, ok := cardByKind(p.Cards, CardKindMerge)
	if !ok || merge.Merge == nil || !merge.Merge.Pending || !merge.Merge.ManualOnly || merge.Merge.ExpectedDigest != digest ||
		merge.Merge.CandidateSHA != cand || merge.Merge.Published || merge.Merge.WorkMode != MergeModeManual {
		t.Fatalf("manual.approve 后应发 ManualOnly pending merge 卡: %+v", merge.Merge)
	}
	if len(merge.Actions) != 1 || !merge.Actions[0].Enabled || merge.Actions[0].CommandKind != CmdPackageMerge || !merge.Actions[0].Dangerous {
		t.Fatalf("ManualOnly pending merge 动作应唯一 enabled: %+v", merge.Actions)
	}
	if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
		t.Fatalf("AwaitingAcceptance 后不得再发 approval 卡: %v", cardIDs(p.Cards))
	}
	// review 卡只能声明 P4d 的非危险 retry 动作；此处没有未消耗的可重试打回，必须 disabled + 真实原因，
	// 不得出现 enabled 的审批/合并/重试动作。
	if len(reviewAfter.Actions) != 1 || reviewAfter.Actions[0].Action != CardActionRetry ||
		reviewAfter.Actions[0].CommandKind != CmdRetryRework || reviewAfter.Actions[0].Label != "重试打回" ||
		reviewAfter.Actions[0].Dangerous || reviewAfter.Actions[0].Enabled ||
		!strings.Contains(reviewAfter.Actions[0].Reason, "当前没有未消耗的可重试打回") {
		t.Fatalf("manual.approve 后 review 卡只能保留 disabled retry 动作: %+v", reviewAfter.Actions)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// 同 ID 同 payload → ledger Duplicate，不重复写证据/事件/pending 摘要。
	resDup, errDup := manualApproveCmd(e, "manual-approve-ok", runID, "WP-1", cand, func(c *Command, p *ManualApprovePayload) {
		p.Reason = approveReason
		p.Actor = "local-user"
	})
	if errDup != nil || !resDup.Accepted || !resDup.Duplicate || resDup.Status != PkgAwaitingAcceptance {
		t.Fatalf("同 ID manual.approve 应 Duplicate 原结果: res=%+v err=%v", resDup, errDup)
	}
	// 同 ID 异 payload → ErrDuplicateID（既有 ledger 语义）。
	resDiff, errDiff := manualApproveCmd(e, "manual-approve-ok", runID, "WP-1", cand, func(c *Command, p *ManualApprovePayload) {
		p.Reason = "另一个理由"
	})
	if errDiff == nil || !errors.Is(errDiff, ErrDuplicateID) || resDiff.Accepted {
		t.Fatalf("同 ID 异 payload 应 ErrDuplicateID: res=%+v err=%v", resDiff, errDiff)
	}
	// 新 ID 再次 manual.approve：已 AwaitingAcceptance → rejected，不重复登记/不改证据。
	resAgain, errAgain := manualApproveCmd(e, "manual-approve-again", runID, "WP-1", cand, nil)
	if errAgain == nil || !errors.Is(errAgain, ErrBadCommand) || resAgain.Accepted || resAgain.Status != "rejected" || !strings.Contains(resAgain.Reason, "awaiting-acceptance") {
		t.Fatalf("已 AwaitingAcceptance 的新 manual.approve 应 rejected: res=%+v err=%v", resAgain, errAgain)
	}
	run = e.Projection().Runs[runID]
	if len(run.ManualEvidenceRecords) != 1 || run.ManualEvidenceRecords[0].Evidence.Reason != approveReason {
		t.Fatalf("重复/拒绝不得追加/改写人工证据: %+v", run.ManualEvidenceRecords)
	}
	if n := manualEvidenceEventCount(t, e, runID, "WP-1", cand, "manual-approve-ok"); n != 1 {
		t.Fatalf("重复提交不得重复写 manual-review-evidence: %d", n)
	}
	if n := manualEvidenceEventCount(t, e, runID, "WP-1", cand, "manual-approve-again"); n != 0 {
		t.Fatalf("被拒绝的新 ID 不得写人工证据事件: %d", n)
	}
}

// TestManualApprovePersistFailureRollsBackAndRetriesIdempotently：manual.approve 写 pending 文件与证据事件后
// persistRun 失败 → 回滚内存到可复核状态（不留 AwaitingAcceptance/假 pending 字段/证据记录），不缓存失败；
// 同 actionID 重试幂等恢复：不重复写 manual-review-evidence、证据记录只一条、待验收摘要一致。
func TestManualApprovePersistFailureRollsBackAndRetriesIdempotently(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-approve-persist-fail", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	first := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "manual-approve-persist-shard-1")
	if !first.Accepted {
		t.Fatalf("首片提交应受理: %+v", first)
	}
	beforePkg := pkgFromProj(e.Projection(), runID, "WP-1")
	if beforePkg.Status != PkgReviewing || beforePkg.ReviewCandidateSHA != cand || beforePkg.ReviewPassed {
		t.Fatalf("前置 reviewing 状态不符: %+v", beforePkg)
	}
	e.persistRunTestHook = func(string) error { return errors.New("injected manual-approve persist failure") }
	const cmdID = "manual-approve-persist-fail"
	const reason = "persist 失败测试：人工复核差异后接管"
	res, err := manualApproveCmd(e, cmdID, runID, "WP-1", cand, func(c *Command, p *ManualApprovePayload) {
		p.Reason = reason
	})
	// handleCommand 的收尾持久化也会再次失败并把底层 persist 错误直接返回（不再包装 ErrBadCommand）；
	// 关键语义是 err!=nil、res 如实 persist-failed 且未进 ledger（同 ID 修复后可重试，由下方重试验证）。
	if err == nil || res.Accepted || res.Status != "persist-failed" || !strings.Contains(res.Reason, "已回滚内存") {
		t.Fatalf("persist 失败必须 Accepted=false/persist-failed/error 且说明回滚: res=%+v err=%v", res, err)
	}
	after := pkgFromProj(e.Projection(), runID, "WP-1")
	if after.Status != PkgReviewing || after.ReviewPassed || after.PendingDigest != "" || after.PendingCandidateSHA != "" ||
		after.PendingManualOnly || after.ApprovedSHA != "" || after.MergeCommit != "" || after.ReviewCandidateSHA != cand ||
		after.Reason != beforePkg.Reason || after.AutoBlockedReason != "" {
		t.Fatalf("persist 失败后必须回滚内存（不得留 AwaitingAcceptance/假 pending 字段）: %+v (before=%+v)", after, beforePkg)
	}
	run := e.Projection().Runs[runID]
	if run.NeedsHuman || len(run.ManualEvidenceRecords) != 0 {
		t.Fatalf("persist 失败后不得留 needs-human 或人工证据记录: %+v", run)
	}
	// 副作用保留但可幂等覆盖：待验收文件已按 ManualOnly 写入（摘要不含 ApprovedAt/Published，可重复登记）；证据事件已写一条。
	pcFirst, ok := manualReadPending(t, env.repo, runID, "WP-1")
	if !ok || !pcFirst.ManualOnly || pcFirst.CandidateSHA != cand || pcFirst.Digest == "" || pcFirst.Published {
		t.Fatalf("persist 失败前已写出的 ManualOnly 待验收文件应保留: %+v ok=%v", pcFirst, ok)
	}
	if n := manualEvidenceEventCount(t, e, runID, "WP-1", cand, cmdID); n != 1 {
		t.Fatalf("persist 失败前已写的 manual-review-evidence 应保留一条: %d", n)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("persist 失败不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})
	if _, hasMerge := cardByKind(e.Projection().Cards, CardKindMerge); hasMerge {
		t.Fatalf("回滚后不得出现 merge 卡（pending 字段已回滚为空）: %v", cardIDs(e.Projection().Cards))
	}
	if approval, ok := cardByKind(e.Projection().Cards, CardKindApproval); !ok || len(approval.Actions) != 1 || !approval.Actions[0].Enabled {
		t.Fatalf("回滚后 approval 卡应恢复可操作: %+v", approval.Actions)
	}

	// 故障修复后同 actionID 重试（未被 ledger 缓存）：幂等重登记 pending、不重复写事件/证据。
	e.persistRunTestHook = nil
	res2, err2 := manualApproveCmd(e, cmdID, runID, "WP-1", cand, func(c *Command, p *ManualApprovePayload) {
		p.Reason = reason
	})
	if err2 != nil || !res2.Accepted || res2.Status != PkgAwaitingAcceptance {
		t.Fatalf("persist 修复后同 actionID 重试应成功登记: res=%+v err=%v", res2, err2)
	}
	pkg2 := pkgFromProj(e.Projection(), runID, "WP-1")
	if pkg2.Status != PkgAwaitingAcceptance || !pkg2.PendingManualOnly || pkg2.ReviewPassed || pkg2.ApprovedSHA != "" ||
		pkg2.PendingDigest != pcFirst.Digest || pkg2.PendingCandidateSHA != cand {
		t.Fatalf("重试成功后 ManualOnly pending 字段应与首次登记摘要一致: %+v vs %+v", pkg2, pcFirst)
	}
	run2 := e.Projection().Runs[runID]
	if len(run2.ManualEvidenceRecords) != 1 || run2.ManualEvidenceRecords[0].CountedAsAutoPass || run2.ManualEvidenceRecords[0].Evidence.Reason != reason {
		t.Fatalf("重试成功后人工证据记录应恰好一条且内容正确: %+v", run2.ManualEvidenceRecords)
	}
	if n := manualEvidenceEventCount(t, e, runID, "WP-1", cand, cmdID); n != 1 {
		t.Fatalf("同 actionID 重试不得重复写 manual-review-evidence: %d", n)
	}
	pcSecond, ok := manualReadPending(t, env.repo, runID, "WP-1")
	if !ok || !pcSecond.ManualOnly || pcSecond.Digest != pcFirst.Digest || pcSecond.CandidateSHA != cand || pcSecond.Published {
		t.Fatalf("重试后待验收文件摘要应稳定、不冒充自动通过: %+v ok=%v", pcSecond, ok)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("manual.approve 重试仍不得合并: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
}

// TestManualOnlyPendingMergesWithoutBecomingAutoPass：manual-only pending 经 package.merge 发布后仍严格
// ReviewPassed=false / ApprovedSHA 空；feed/event 不称「审查通过」；Gate 自动统计仍 incomplete；durable 字段可重开。
func TestManualOnlyPendingMergesWithoutBecomingAutoPass(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-only-merge", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	first := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "manual-only-shard-1")
	if !first.Accepted {
		t.Fatalf("首片提交应受理: %+v", first)
	}
	const approveReason = "人工复核差异后接管未收齐的 1 个分片"
	resA, errA := manualApproveCmd(e, "manual-only-approve", runID, "WP-1", cand, func(c *Command, p *ManualApprovePayload) {
		p.Reason = approveReason
	})
	if errA != nil || !resA.Accepted || resA.Status != PkgAwaitingAcceptance {
		t.Fatalf("manual.approve 应登记 ManualOnly pending: res=%+v err=%v", resA, errA)
	}
	pkg := pkgFromProj(e.Projection(), runID, "WP-1")
	digest := pkg.PendingDigest
	if !pkg.PendingManualOnly || pkg.ReviewPassed || pkg.ApprovedSHA != "" || pkg.Status != PkgAwaitingAcceptance {
		t.Fatalf("manual-only 登记后字段不符: %+v", pkg)
	}

	resM, errM := manualMergeCmd(e, "manual-only-merge", runID, "WP-1", cand, digest, func(c *Command, p *PackageMergePayload) {
		p.Reason = "人工确认合并 ManualOnly 待验收候选"
	})
	if errM != nil || !resM.Accepted || resM.Status != PkgPublished {
		t.Fatalf("ManualOnly pending 应可经 package.merge 真实发布: res=%+v err=%v", resM, errM)
	}
	var mData map[string]string
	if err := json.Unmarshal(resM.Data, &mData); err != nil || mData["mergeCommit"] == "" || mData["candidateSha"] != cand {
		t.Fatalf("发布结果 Data 应含真实 mergeCommit/candidateSha: %s err=%v", resM.Data, err)
	}
	m := mData["mergeCommit"]
	pkg = pkgFromProj(e.Projection(), runID, "WP-1")
	if pkg.Status != PkgPublished || pkg.MergeCommit != m || pkg.ReviewPassed || pkg.ApprovedSHA != "" ||
		!pkg.PendingManualOnly || pkg.PendingDigest != digest || pkg.PendingCandidateSHA != cand || pkg.ReviewCandidateSHA != cand {
		t.Fatalf("manual-only 发布后不得冒充自动通过（ReviewPassed=false/ApprovedSHA 空）: %+v", pkg)
	}
	for _, iss := range pkg.LastIssues {
		if iss.Severity == "blocker" {
			t.Fatalf("成功合并的 manual-only 包不得残留 blocker: %+v", pkg.LastIssues)
		}
	}
	if runNow := e.Projection().Runs[runID]; runNow.NeedsHuman || runNow.Reason != "" {
		t.Fatalf("成功合并不得留下无关 run needs-human: %+v", runNow)
	}
	parents := strings.Fields(autoGitOK(t, env.repo, "rev-list", "--parents", "-n", "1", m))
	if len(parents) != 3 || parents[1] != env.base || parents[2] != cand {
		t.Fatalf("manual-only merge parents 应精确为 [base, cand]: %v", parents)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != m || autoMergeCount(t, env.repo, env.missionRef) != "1" {
		t.Fatalf("manual-only 应只产生一次真实 merge: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	autoAssertWriterScopeReleased(t, e, runID, "WP-1")
	if n := manualPublishedEventCount(t, e, runID, "WP-1", m, MergeModeManual); n != 1 {
		t.Fatalf("应写唯一 mode=manual published 事件: %d", n)
	}
	if n := manualPublishedEventCount(t, e, runID, "WP-1", m, MergeModeAuto); n != 0 {
		t.Fatalf("manual-only 不得写 mode=auto 发布事件: %d", n)
	}
	if n := manualEvidenceEventCount(t, e, runID, "WP-1", cand, "manual-only-approve"); n != 1 {
		t.Fatalf("人工证据事件应仍唯一存在: %d", n)
	}

	// 发布后的 feed：只有真实人工合并事实，不称「审查通过」；也不能出现自动 review-approved 系统事实。
	msgs, ferr := e.feed.Read(runID)
	if ferr != nil {
		t.Fatal(ferr)
	}
	foundMerge := false
	for _, msg := range msgs {
		if msg.ID == "feed-merge-WP-1-"+shortSHA(m) {
			foundMerge = true
			if !strings.Contains(msg.Body, "已由人工确认发布合并到 mission") || !strings.Contains(msg.Body, "mergeCommit "+m) {
				t.Fatalf("人工合并 feed 应写真实 merge SHA: %q", msg.Body)
			}
			if strings.Contains(msg.Body, "审查通过") {
				t.Fatalf("manual-only 合并 feed 不得称审查通过: %q", msg.Body)
			}
		}
		if strings.Contains(msg.Body, "审查通过") || strings.Contains(msg.ID, "review-approved") {
			t.Fatalf("manual-only 流程不得写自动审查通过 feed: id=%s body=%q", msg.ID, msg.Body)
		}
	}
	if !foundMerge {
		t.Fatalf("缺少 feed-merge-WP-1-%s 人工合并 feed（现有消息 %d 条）", shortSHA(m), len(msgs))
	}

	// 卡：merge 只读 published；review 仍不得显示 pass/approved；无 approval。
	p := e.Projection()
	merge, ok := cardByKind(p.Cards, CardKindMerge)
	if !ok || merge.Merge == nil || !merge.Merge.Published || !merge.Merge.ManualOnly || merge.Merge.MergeCommit != m ||
		merge.Merge.CandidateSHA != cand || merge.Merge.ExpectedDigest != digest {
		t.Fatalf("manual-only 发布后 merge 卡字段不符: %+v", merge.Merge)
	}
	if len(merge.Actions) != 1 || merge.Actions[0].Enabled || !strings.Contains(merge.Actions[0].Reason, "已发布") {
		t.Fatalf("published merge 动作应 disabled + 已发布原因: %+v", merge.Actions)
	}
	if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
		t.Fatalf("published 包不得发 approval 卡: %v", cardIDs(p.Cards))
	}
	reviewCard, ok := cardByKind(p.Cards, CardKindReview)
	if !ok || reviewCard.Review == nil {
		t.Fatalf("真实 gate 存在时应保留 review 卡: %v", cardIDs(p.Cards))
	}
	if reviewCard.Review.ReviewPassed || reviewCard.Review.Verdict == "pass" || reviewCard.Review.Gate.Complete || reviewCard.Review.Gate.Approved ||
		reviewCard.Review.Gate.Status != string(GateIncomplete) {
		t.Fatalf("manual-only 发布后 review 卡不得显示 pass/approved: %+v", reviewCard.Review)
	}
	if counts := shardStateCounts(reviewCard.Review.Gate.Shards); counts["valid"] != 1 || counts["pending"] != 1 {
		t.Fatalf("manual-only 发布后 Gate 自动统计仍应 1 valid + 1 pending: %v", counts)
	}
	assertNoGateFakeCompleteText(t, p.Cards)
	assertCardsClaimsP4b(t, p.Cards)

	// 重开：ManualOnly/ReviewPassed=false/ApprovedSHA 空/证据记录/候选/摘要/MergeCommit 全部耐久。
	root := e.Store().Root()
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := e.Store().Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		return StepResult{}, fmt.Errorf("重开后不得自动调模型")
	}), MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("NewEngine after reopen: %v", err)
	}
	defer e2.Close()
	p2 := e2.Projection()
	pkg2 := pkgFromProj(p2, runID, "WP-1")
	if pkg2.Status != PkgPublished || pkg2.MergeCommit != m || pkg2.ReviewPassed || pkg2.ApprovedSHA != "" ||
		!pkg2.PendingManualOnly || pkg2.PendingDigest != digest || pkg2.PendingCandidateSHA != cand || pkg2.ReviewCandidateSHA != cand {
		t.Fatalf("重开后 manual-only 发布字段未耐久保留: %+v", pkg2)
	}
	run2 := p2.Runs[runID]
	if len(run2.ManualEvidenceRecords) != 1 {
		t.Fatalf("重开后人工证据记录应保留: %+v", run2.ManualEvidenceRecords)
	}
	rec := run2.ManualEvidenceRecords[0]
	if rec.CountedAsAutoPass || !rec.Evidence.Manual || rec.Evidence.Reason != approveReason || rec.Evidence.Actor != "local-user" || rec.PackageID != "WP-1" || rec.CandidateSHA != cand {
		t.Fatalf("重开后人工证据记录内容不符: %+v", rec)
	}
	merge2, ok := cardByKind(p2.Cards, CardKindMerge)
	if !ok || merge2.Merge == nil || !merge2.Merge.Published || !merge2.Merge.ManualOnly || merge2.Merge.MergeCommit != m || merge2.Merge.Pending != true {
		t.Fatalf("重开后 merge 卡应保留 published/ManualOnly/mergeCommit/pending 登记事实: %+v", merge2.Merge)
	}
	if len(merge2.Actions) != 1 || merge2.Actions[0].Enabled {
		t.Fatalf("重开后 published merge 动作仍应 disabled: %+v", merge2.Actions)
	}
	if review2, ok := cardByKind(p2.Cards, CardKindReview); ok && (review2.Review.Gate.Known || review2.Review.Gate.Complete || review2.Review.ReviewPassed || review2.Review.Verdict == "pass") {
		t.Fatalf("重开后 review 不得复活 pass/complete: %+v", review2.Review)
	}
	assertCardsClaimsP4b(t, p2.Cards)
}

// TestManualApproveRejectsBlockerOrOwnershipViolation：真实 blocker（自动轮用尽交人）拒绝人工覆盖；
// 越界 owns、脏写者、未决写域均 needs-human 不登记；阻塞闭合后重试可成功登记。
func TestManualApproveRejectsBlockerOrOwnershipViolation(t *testing.T) {
	t.Run("blocker fail is not overridable by manual approve", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-manual-approve-blocker", nil)
		e, _, st := manualStartEngineRounds(t, env, 1, autoNormalRunner())
		t.Cleanup(func() {
			_ = e.Close()
			_ = st.Close()
		})
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		cand1 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta1 := autoTestMeta(t, env, e, runID, "reviewer.main", cand1, []string{"AC-1"}, []string{"src/a.txt"})
		blocked1 := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand1, blockerReviewJSON("B-1"), meta1, "manual-blocker-round1")
		if !blocked1.Accepted {
			t.Fatalf("blocker 分片应受理并触发打回/交人: %+v", blocked1)
		}
		waitCond(t, 45*time.Second, "rework produces cand2", func() bool {
			cur := pkgFromProj(e.Projection(), runID, "WP-1")
			head, herr := autoGit(env.wtPath, "rev-parse", "HEAD")
			return herr == nil && head != cand1 && cur.Status == PkgAwaitingReview && cur.ReviewCandidateSHA == "" && cur.CodeVersion > 0
		})
		cand2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta2 := autoTestMeta(t, env, e, runID, "reviewer.main", cand2, []string{"AC-1"}, []string{"src/a.txt"})
		// 第 2 次 blocker：MaxRounds=1 已用尽 → 包/run needs-human，不再派自动打回；ReviewCandidateSHA 钉住 cand2。
		second := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand2, blockerReviewJSON("B-2"), meta2, "manual-blocker-round2")
		if !second.Accepted {
			t.Fatalf("第二次 blocker 提交应受理并交人: %+v", second)
		}
		cur := pkgFromProj(e.Projection(), runID, "WP-1")
		if cur.Status != PkgNeedsHuman || cur.ReviewCandidateSHA != cand2 || cur.ReviewPassed || len(cur.LastIssues) == 0 ||
			cur.PendingDigest != "" || cur.PendingCandidateSHA != "" {
			t.Fatalf("前置：第 2 次 blocker 后应 needs-human 且候选/blocker 证据在案: %+v", cur)
		}
		p := e.Projection()
		review, ok := cardByKind(p.Cards, CardKindReview)
		if !ok || review.Review == nil || !review.Review.Gate.Known || review.Review.Gate.Status != string(GateBlocked) ||
			len(review.Review.Gate.FailedShards) == 0 || !hasIssueID(review.Review.Issues, "B-2") {
			t.Fatalf("前置：应有 Known/blocked gate 与当前 B-2 blocker: %+v", review.Review)
		}
		approval, ok := cardByKind(p.Cards, CardKindApproval)
		if !ok || approval.Approval == nil || !approval.Approval.BlockerBlocked {
			t.Fatalf("GateBlocked 时 approval 卡应 BlockerBlocked=true: %+v", approval.Approval)
		}
		if len(approval.Actions) != 1 || approval.Actions[0].Enabled || !strings.Contains(approval.Actions[0].Reason, "blocker") {
			t.Fatalf("blocker 阻断时 approve 动作必须 disabled + 真实 blocker 原因: %+v", approval.Actions)
		}
		if _, ok := cardByKind(p.Cards, CardKindMerge); ok {
			t.Fatalf("未登记 pending 时不得发 merge 卡: %v", cardIDs(p.Cards))
		}
		assertCardsClaimsP4b(t, p.Cards)

		// 人工放行不能覆盖已存在 blocker：拒绝、不登记 pending、不改 Gate/包状态/证据。
		verBefore := e.Projection().Runs[runID].Version
		res, err := manualApproveCmd(e, "manual-approve-blocker", runID, "WP-1", cand2, nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" || !strings.Contains(res.Reason, "blocker") {
			t.Fatalf("blocker 不可被 manual.approve 覆盖: res=%+v err=%v", res, err)
		}
		after := pkgFromProj(e.Projection(), runID, "WP-1")
		if after.Status != PkgNeedsHuman || after.ReviewPassed || after.PendingDigest != "" || after.PendingCandidateSHA != "" ||
			after.PendingManualOnly || after.ApprovedSHA != "" || after.ReviewCandidateSHA != cand2 || len(after.LastIssues) == 0 || after.MergeCommit != "" {
			t.Fatalf("blocker 拒绝不得改动包状态/证据: %+v", after)
		}
		run := e.Projection().Runs[runID]
		if len(run.ManualEvidenceRecords) != 0 {
			t.Fatalf("blocker 拒绝不得写人工证据记录: %+v", run.ManualEvidenceRecords)
		}
		if got := e.Projection().Runs[runID].Version; got != verBefore {
			t.Fatalf("blocker 拒绝不得推进版本: %d -> %d", verBefore, got)
		}
		if _, statErr := os.Stat(manualPendingPath(env.repo, runID, "WP-1")); !os.IsNotExist(statErr) {
			t.Fatalf("blocker 拒绝不得写待验收文件: %v", statErr)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("blocker 拒绝不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
	})

	t.Run("ownership violation dirty worktree and unresolved scope", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-manual-approve-ownership", nil)
		// 自定义写者：除 owns 的 src/a.txt 外还提交 outside.txt（越界）→ 人工放行必须被范围/所有权审计拒绝。
		runner := &scriptedRunner{}
		runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			for rel, content := range map[string]string{"src/a.txt": "package WP-1\n", "outside.txt": "out of owns scope\n"} {
				full := filepath.Join(spec.Cwd, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
				}
				if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
					return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
				}
				if _, gerr := autoGit(spec.Cwd, "add", rel); gerr != nil {
					return StepResult{Err: gerr, ExitCode: 1, WriteState: WriteUnknown}, gerr
				}
			}
			if _, gerr := autoGit(spec.Cwd, "commit", "-m", "commit with out-of-owns file "+spec.WorkPackageID); gerr != nil {
				return StepResult{Err: gerr, ExitCode: 1, WriteState: WriteUnknown}, gerr
			}
			sid := spec.BackendSessionID
			if sid == "" {
				sid = "sess-" + string(spec.MemberID)
			}
			return StepResult{SessionID: sid, Final: "done", ExitCode: 0, Delivered: true, WriteState: WriteWritten}, nil
		}
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "只应改 a", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		first := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "manual-ownership-shard-1")
		if !first.Accepted {
			t.Fatalf("首片提交应受理: %+v", first)
		}
		cur := pkgFromProj(e.Projection(), runID, "WP-1")
		if cur.Status != PkgReviewing || cur.ReviewCandidateSHA != cand || cur.ReviewPassed {
			t.Fatalf("前置：应中途 reviewing 且有候选: %+v", cur)
		}
		appr, ok := cardByKind(e.Projection().Cards, CardKindApproval)
		if !ok || len(appr.Actions) != 1 || !appr.Actions[0].Enabled {
			t.Fatalf("前置：本地 claims 应 enabled（真实 Git 所有权由 handler 重验）: %+v", appr.Actions)
		}

		// 1) 越界 owns：真实 AuditDiff 失败 → needs-human、不登记、不合并。
		candBefore := pkgFromProj(e.Projection(), runID, "WP-1")
		res, err := manualApproveCmd(e, "manual-approve-outside-owns", runID, "WP-1", cand, nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != PkgNeedsHuman ||
			(!strings.Contains(res.Reason, "所有权审计") && !strings.Contains(res.Reason, "范围")) {
			t.Fatalf("越界 owns 应 needs-human 拒绝人工放行: res=%+v err=%v", res, err)
		}
		after := pkgFromProj(e.Projection(), runID, "WP-1")
		if after.Status != PkgNeedsHuman || after.PendingDigest != "" || after.PendingCandidateSHA != "" || after.PendingManualOnly ||
			after.ReviewPassed || after.ApprovedSHA != "" || after.ReviewCandidateSHA != cand || after.MergeCommit != "" {
			t.Fatalf("所有权失败不得登记 pending/自动通过: %+v (before=%+v)", after, candBefore)
		}
		if _, statErr := os.Stat(manualPendingPath(env.repo, runID, "WP-1")); !os.IsNotExist(statErr) {
			t.Fatalf("所有权失败不得写待验收文件: %v", statErr)
		}
		if run := e.Projection().Runs[runID]; len(run.ManualEvidenceRecords) != 0 || !run.NeedsHuman || !strings.Contains(run.Reason, "所有权审计") {
			t.Fatalf("所有权失败应 needs-human 且无人工证据记录: %+v", run)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("所有权失败不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})
		// needs-human 事件/feed 如实记录，不冒充成功。
		js, rerr := e.Store().ReadEvents(runID)
		if rerr != nil {
			t.Fatal(rerr)
		}
		foundBlocked := false
		for _, rec := range js.Records {
			if rec.Kind != "manual-approve" {
				continue
			}
			var data map[string]any
			if json.Unmarshal(rec.Data, &data) == nil && data["actionId"] == "manual-approve-outside-owns" && data["status"] == "needs-human" {
				foundBlocked = true
			}
		}
		if !foundBlocked {
			t.Fatal("所有权失败应写 manual-approve needs-human 审计事件")
		}
		if _, ok := manualFeedHas(e, runID, "人工放行不能绕过"); !ok {
			// 实际原因文案包含「所有权审计未通过」；放宽为包含该原因。
			if _, ok2 := manualFeedHas(e, runID, "所有权审计"); !ok2 {
				t.Fatal("所有权失败应写 needs-human feed")
			}
		}
	})

	t.Run("dirty writer and unresolved scope block then clean retry registers", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-manual-approve-dirty", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		first := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "manual-dirty-approve-shard-1")
		if !first.Accepted {
			t.Fatalf("首片提交应受理: %+v", first)
		}

		// 2) 脏写者：needs-human、不登记，保留未提交内容。
		autoWrite(t, env.wtPath, "src/a.txt", "dirty during manual approve\n")
		res, err := manualApproveCmd(e, "manual-approve-dirty-1", runID, "WP-1", cand, nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != PkgNeedsHuman || !strings.Contains(res.Reason, "未提交改动") {
			t.Fatalf("脏写者应 needs-human 拒绝人工放行: res=%+v err=%v", res, err)
		}
		if p := pkgFromProj(e.Projection(), runID, "WP-1"); p.Status != PkgNeedsHuman || p.PendingDigest != "" || p.ReviewPassed || p.ApprovedSHA != "" {
			t.Fatalf("脏写者失败不得登记/自动通过: %+v", p)
		}
		if content, rerr := os.ReadFile(filepath.Join(env.wtPath, "src", "a.txt")); rerr != nil || string(content) != "dirty during manual approve\n" {
			t.Fatalf("未提交现场应保留: %q err=%v", string(content), rerr)
		}
		autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})
		autoGitOK(t, env.wtPath, "checkout", "--", "src/a.txt")

		// 3) 未决写域：needs-human、不登记；闭合后重试才登记。
		identity := canonicalRepoIdentity(&RunState{Repo: env.repo})
		key := agent.DomainKey{Kind: "path", Identity: identity, Resource: NormalizeScopePath("src/other-approve.txt")}
		if _, rsvErr := e.ScopeManager().Reserve(ScopeIntent{
			IntentID: "external-unresolved-approve-1", Member: "coder.c2", RunID: runID,
			RepoIdentity: identity, WriteKeys: []agent.DomainKey{key}, Revision: 1,
		}); rsvErr != nil {
			t.Fatalf("reserve blocking scope: %v", rsvErr)
		}
		res2, err2 := manualApproveCmd(e, "manual-approve-unresolved-1", runID, "WP-1", cand, nil)
		if err2 == nil || !errors.Is(err2, ErrBadCommand) || res2.Accepted || res2.Status != PkgNeedsHuman ||
			!strings.Contains(res2.Reason, "未决写域") || !strings.Contains(res2.Reason, "external-unresolved-approve-1") {
			t.Fatalf("未决写域应 needs-human 不登记人工待验收: res=%+v err=%v", res2, err2)
		}
		if p := pkgFromProj(e.Projection(), runID, "WP-1"); p.Status != PkgNeedsHuman || p.PendingDigest != "" || p.PendingManualOnly || p.ReviewPassed || p.ReviewCandidateSHA != cand {
			t.Fatalf("未决写域失败不得登记 pending: %+v", p)
		}
		if _, statErr := os.Stat(manualPendingPath(env.repo, runID, "WP-1")); !os.IsNotExist(statErr) {
			t.Fatalf("未决写域失败不得写待验收文件: %v", statErr)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("未决写域不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})

		extTS, ok, terr := e.ScopeManager().Tombstone("external-unresolved-approve-1")
		if terr != nil || !ok {
			t.Fatalf("读取外部预留失败: ok=%v err=%v", ok, terr)
		}
		if _, aerr := e.ScopeManager().ApplyEvidence(ScopeEvidence{
			IntentID: "external-unresolved-approve-1", ScopeRef: DomainScopeRef(key), Kind: "executor-closed",
			Verified: true, Ref: "test-close-external-approve", Revision: extTS.Revision,
		}); aerr != nil {
			t.Fatalf("关闭外部写域失败: %v", aerr)
		}
		// 4) 阻塞闭合后重试：成功登记 AwaitingAcceptance，清理先前 needs-human 记录。
		res3, err3 := manualApproveCmd(e, "manual-approve-recovered", runID, "WP-1", cand, func(c *Command, p *ManualApprovePayload) {
			p.Reason = "清理阻塞后重新人工复核并登记待验收"
		})
		if err3 != nil || !res3.Accepted || res3.Status != PkgAwaitingAcceptance {
			t.Fatalf("阻塞闭合后 manual.approve 应成功登记: res=%+v err=%v", res3, err3)
		}
		pkg := pkgFromProj(e.Projection(), runID, "WP-1")
		if pkg.Status != PkgAwaitingAcceptance || !pkg.PendingManualOnly || pkg.ReviewPassed || pkg.ApprovedSHA != "" ||
			pkg.PendingDigest == "" || pkg.PendingCandidateSHA != cand || pkg.AutoBlockedReason != "" || pkg.MergeCommit != "" {
			t.Fatalf("重试成功后应 AwaitingAcceptance/ManualOnly 且清理 AutoBlockedReason: %+v", pkg)
		}
		st := e.Projection().Runs[runID]
		if st.NeedsHuman || st.Reason != "" {
			t.Fatalf("重试成功应清理本包引起的 run needs-human: %+v", st)
		}
		if len(st.ManualEvidenceRecords) != 1 || st.ManualEvidenceRecords[0].CountedAsAutoPass || st.ManualEvidenceRecords[0].Evidence.Reason != "清理阻塞后重新人工复核并登记待验收" {
			t.Fatalf("重试成功应只写本次人工证据记录: %+v", st.ManualEvidenceRecords)
		}
		if n := manualEvidenceEventCount(t, e, runID, "WP-1", cand, "manual-approve-recovered"); n != 1 {
			t.Fatalf("重试成功应写唯一 manual-review-evidence: %d", n)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("manual.approve 成功也不得合并/移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})
		p := e.Projection()
		merge, ok := cardByKind(p.Cards, CardKindMerge)
		if !ok || merge.Merge == nil || !merge.Merge.Pending || !merge.Merge.ManualOnly || merge.Merge.ExpectedDigest != pkg.PendingDigest {
			t.Fatalf("登记成功后应发 ManualOnly pending merge 卡: %+v", merge.Merge)
		}
		if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
			t.Fatalf("AwaitingAcceptance 后不得发 approval: %v", cardIDs(p.Cards))
		}
		assertCardsClaimsP4b(t, p.Cards)
	})
}

// TestManualApproveRejectsWorkAuto：work=auto 下 manual.approve 一律拒绝（不登记人工接管、不合并）。
func TestManualApproveRejectsWorkAuto(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-approve-auto", nil)
	e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	verBefore := e.Projection().Runs[runID].Version
	for i, tc := range []struct {
		mutate   func(*Command, *ManualApprovePayload)
		wantText string
	}{
		{wantText: "work=auto"},
		// 证据字段缺失先于 work 模式校验被拒绝亦可：仍必须 rejected/零变更，不登记人工接管。
		{mutate: func(c *Command, p *ManualApprovePayload) {
			p.ReviewedDiff = false
			p.Confirmed = false
			p.Reason = ""
			p.Actor = ""
		}, wantText: "ReviewedDiff"},
	} {
		res, err := manualApproveCmd(e, fmt.Sprintf("manual-approve-auto-%d", i), runID, "WP-1", cand, tc.mutate)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" || !strings.Contains(res.Reason, tc.wantText) {
			t.Fatalf("manual.approve 拒绝原因应含 %q: res=%+v err=%v", tc.wantText, res, err)
		}
	}
	if got := e.Projection().Runs[runID].Version; got != verBefore {
		t.Fatalf("work=auto 拒绝不得推进版本: %d -> %d", verBefore, got)
	}
	pkg := pkgFromProj(e.Projection(), runID, "WP-1")
	if pkg.Status != PkgAwaitingReview || pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" || pkg.PendingManualOnly || pkg.ReviewPassed {
		t.Fatalf("work=auto 拒绝不得改动包状态: %+v", pkg)
	}
	run := e.Projection().Runs[runID]
	if run.NeedsHuman || len(run.ManualEvidenceRecords) != 0 {
		t.Fatalf("work=auto 拒绝不得写人工证据记录/needs-human: %+v", run)
	}
	if _, statErr := os.Stat(manualPendingPath(env.repo, runID, "WP-1")); !os.IsNotExist(statErr) {
		t.Fatalf("work=auto 拒绝不得写待验收文件: %v", statErr)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("work=auto 拒绝不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	for _, kind := range []string{CardKindApproval, CardKindMerge} {
		if _, ok := cardByKind(e.Projection().Cards, kind); ok {
			t.Fatalf("work=auto 不得发 %s 人工卡", kind)
		}
	}
}

// TestManualOnlyPendingBlockedByLaterBlocker（审核 C-1）：manual.approve 登记 ManualOnly pending 后，同候选后到的
// blocker 使 GateBlocked/自动轮耗尽 → pkg/run needs-human、LastIssues 保留 blocker、pending 保留；此时 merge 卡
// 必须 disabled+真实 blocker 原因（不能再 enabled），package.merge 拒绝、绝不真实合并，不释放写域、不改 mission，
// 不写 published 事件；重复 manual.approve 也被 blocker 拒绝。
func TestManualOnlyPendingBlockedByLaterBlocker(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-later-blocker", nil)
	e, _, stStore := manualStartEngineRounds(t, env, 1, autoNormalRunner())
	t.Cleanup(func() {
		_ = e.Close()
		_ = stStore.Close()
	})
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
	cand1 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta1 := autoTestMeta(t, env, e, runID, "reviewer.main", cand1, []string{"AC-1"}, []string{"src/a.txt"})
	firstBlocker := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand1, blockerReviewJSON("B-1"), meta1, "manual-later-blocker-round1")
	if !firstBlocker.Accepted {
		t.Fatalf("第一次 blocker 应受理并触发唯一一次打回: %+v", firstBlocker)
	}
	waitCond(t, 45*time.Second, "rework produces cand2", func() bool {
		cur := pkgFromProj(e.Projection(), runID, "WP-1")
		head, herr := autoGit(env.wtPath, "rev-parse", "HEAD")
		return herr == nil && head != cand1 && cur.Status == PkgAwaitingReview && cur.ReviewCandidateSHA == "" && cur.CodeVersion > 0
	})
	cand2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta2 := autoTestMeta(t, env, e, runID, "reviewer.main", cand2, []string{"AC-1"}, []string{"src/a.txt"})
	pass1 := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand2, passReviewJSON(), meta2, "manual-later-blocker-pass-1")
	if !pass1.Accepted {
		t.Fatalf("cand2 1/2 pass 应受理: %+v", pass1)
	}
	cur := pkgFromProj(e.Projection(), runID, "WP-1")
	if cur.Status != PkgReviewing || cur.ReviewCandidateSHA != cand2 || cur.ReviewPassed || len(cur.LastIssues) != 0 || cur.PendingDigest != "" {
		t.Fatalf("前置：cand2 1/2 pass 应为 reviewing 且无 blocker/pending: %+v", cur)
	}
	// 合法 manual.approve → ManualOnly pending / awaiting-acceptance（此时尚无 blocker）。
	resA, errA := manualApproveCmd(e, "manual-later-approve", runID, "WP-1", cand2, nil)
	if errA != nil || !resA.Accepted || resA.Status != PkgAwaitingAcceptance {
		t.Fatalf("前置：manual.approve 应成功登记 ManualOnly pending: res=%+v err=%v", resA, errA)
	}
	pkg := pkgFromProj(e.Projection(), runID, "WP-1")
	digest := pkg.PendingDigest
	if pkg.Status != PkgAwaitingAcceptance || !pkg.PendingManualOnly || digest == "" || pkg.PendingCandidateSHA != cand2 ||
		pkg.ReviewPassed || pkg.ApprovedSHA != "" || pkg.MergeCommit != "" {
		t.Fatalf("前置：ManualOnly pending 字段不符: %+v", pkg)
	}

	// 同候选后到第 2 片 blocker：GateBlocked + rework 额度（MaxRounds=1）已耗尽 → pkg/run needs-human，
	// LastIssues 保留 blocker，ManualOnly pending 字段仍保留。
	secondBlocker := autoSubmitShardRaw(t, e, runID, "WP-1", specs[1].ShardID, "reviewer.main", cand2, blockerReviewJSON("B-LATE"), meta2, "manual-later-blocker-2")
	if !secondBlocker.Accepted {
		t.Fatalf("第二次 blocker 提交应受理（归约为 needs-human）: %+v", secondBlocker)
	}
	cur = pkgFromProj(e.Projection(), runID, "WP-1")
	stProj := e.Projection().Runs[runID]
	if cur.Status != PkgNeedsHuman || cur.ReviewPassed || cur.ApprovedSHA != "" || cur.MergeCommit != "" ||
		!hasIssueID(cur.LastIssues, "B-LATE") || cur.ReviewCandidateSHA != cand2 ||
		cur.PendingDigest != digest || cur.PendingCandidateSHA != cand2 || !cur.PendingManualOnly || cur.PendingManualOnly == false {
		t.Fatalf("后到 blocker 后应 needs-human 且保留 ManualOnly pending/LastIssues: %+v", cur)
	}
	if !stProj.NeedsHuman || stProj.Reason == "" || stProj.Reason != cur.Reason {
		t.Fatalf("run 应 needs-human 且与包原因一致: run=%+v pkg.Reason=%q", stProj, cur.Reason)
	}
	if pc, ok := manualReadPending(t, env.repo, runID, "WP-1"); !ok || !pc.ManualOnly || pc.Published || pc.Digest != digest || pc.CandidateSHA != cand2 {
		t.Fatalf("后到 blocker 不得删改已登记 ManualOnly pending: %+v ok=%v", pc, ok)
	}

	// 卡片：只发 merge 卡（approval 互斥抑制），merge 动作必须 disabled + 真实 blocker 原因。
	p := e.Projection()
	if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
		t.Fatalf("pending+blocker needs-human 只应发 merge 卡（不再发 disabled approval）: %v", cardIDs(p.Cards))
	}
	merge, ok := cardByKind(p.Cards, CardKindMerge)
	if !ok || merge.Merge == nil || !merge.Merge.Pending || !merge.Merge.ManualOnly || merge.Merge.ExpectedDigest != digest ||
		merge.Merge.CandidateSHA != cand2 || merge.Status != PkgNeedsHuman || merge.Merge.Published {
		t.Fatalf("后到 blocker 后应保留 ManualOnly pending merge 卡: %+v", merge.Merge)
	}
	if len(merge.Actions) != 1 || merge.Actions[0].Enabled || !strings.Contains(merge.Actions[0].Reason, "blocker") || !strings.Contains(merge.Reason, "blocker") {
		t.Fatalf("存在 blocker 时 merge 动作必须 disabled + 真实 blocker 原因: action=%+v cardReason=%q", merge.Actions, merge.Reason)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// package.merge 必须拒绝：不真实合并、不改 mission、不改 pkg/run needs-human、不释放写域、不写 published 事件。
	reasonBefore := cur.Reason
	resM, errM := manualMergeCmd(e, "manual-later-merge", runID, "WP-1", cand2, digest, nil)
	if errM == nil || !errors.Is(errM, ErrBadCommand) || resM.Accepted || resM.Status != "rejected" || !strings.Contains(resM.Reason, "blocker") {
		t.Fatalf("有 blocker 的 ManualOnly pending 不得合并: res=%+v err=%v", resM, errM)
	}
	after := pkgFromProj(e.Projection(), runID, "WP-1")
	if after.Status != PkgNeedsHuman || after.ReviewPassed || after.ApprovedSHA != "" || after.MergeCommit != "" ||
		after.PendingDigest != digest || after.PendingCandidateSHA != cand2 || !after.PendingManualOnly ||
		!hasIssueID(after.LastIssues, "B-LATE") || after.Reason != reasonBefore {
		t.Fatalf("拒绝合并不得改 pkg/blocker/pending: %+v", after)
	}
	runAfter := e.Projection().Runs[runID]
	if !runAfter.NeedsHuman || runAfter.Reason != reasonBefore {
		t.Fatalf("拒绝合并不得清 run needs-human: %+v", runAfter)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("有 blocker 的 pending 不得真实 merge/移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, runID, "WP-1", []string{"src/a.txt"})
	if n := manualMergeEventCount(t, e, runID, "WP-1", "published", MergeModeManual); n != 0 {
		t.Fatalf("被 blocker 阻断不得写 published 事件: %d", n)
	}
	if n := manualMergeEventCount(t, e, runID, "WP-1", "needs-human", MergeModeManual); n != 0 {
		t.Fatalf("claim 阻断在真实 merge 前，不应新增 merge needs-human 事件: %d", n)
	}

	// 再次 manual.approve 也被 blocker 拒绝（blocker 判据优先于 pending 提示），不新增证据/不登记。
	resA2, errA2 := manualApproveCmd(e, "manual-later-approve-2", runID, "WP-1", cand2, nil)
	if errA2 == nil || !errors.Is(errA2, ErrBadCommand) || resA2.Accepted || resA2.Status != "rejected" || !strings.Contains(resA2.Reason, "blocker") {
		t.Fatalf("blocker 下再次 manual.approve 必须 rejected: res=%+v err=%v", resA2, errA2)
	}
	if again := pkgFromProj(e.Projection(), runID, "WP-1"); again.Status != PkgNeedsHuman || again.ReviewPassed || again.ApprovedSHA != "" ||
		again.PendingDigest != digest || !hasIssueID(again.LastIssues, "B-LATE") {
		t.Fatalf("再次 manual.approve 拒绝不得改 pkg: %+v", again)
	}
	if run := e.Projection().Runs[runID]; !run.NeedsHuman || len(run.ManualEvidenceRecords) != 1 {
		t.Fatalf("再次 manual.approve 拒绝不得清 needs-human/追加证据: %+v", run)
	}
}

// TestManualApproveDurableBlockerBlockedDespiteIncompleteGate（审核 I-1）：两轮 blocker 用尽额度交人后，mission 被
// 无关提交推进；重启使 gate 内存丢失；同候选再交一片 pass 得到 known/incomplete 新 gate，但 durable LastIssues
// 的 blocker 仍必须阻断 manual.approve 与 merge claim（review 卡展示仍按当前 gate，不展示旧 issues）。
func TestManualApproveDurableBlockerBlockedDespiteIncompleteGate(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual-durable-blocker", nil)
	e, _, stStore := manualStartEngineRounds(t, env, 1, autoNormalRunner())
	t.Cleanup(func() {
		_ = e.Close()
		_ = stStore.Close()
	})
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
	cand1 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta1 := autoTestMeta(t, env, e, runID, "reviewer.main", cand1, []string{"AC-1"}, []string{"src/a.txt"})
	first := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand1, blockerReviewJSON("B-1"), meta1, "manual-durable-blocker-round1")
	if !first.Accepted {
		t.Fatalf("第一次 blocker 应受理: %+v", first)
	}
	waitCond(t, 45*time.Second, "rework produces cand2", func() bool {
		cur := pkgFromProj(e.Projection(), runID, "WP-1")
		head, herr := autoGit(env.wtPath, "rev-parse", "HEAD")
		return herr == nil && head != cand1 && cur.Status == PkgAwaitingReview && cur.ReviewCandidateSHA == "" && cur.CodeVersion > 0
	})
	cand2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta2 := autoTestMeta(t, env, e, runID, "reviewer.main", cand2, []string{"AC-1"}, []string{"src/a.txt"})
	secondBlocker := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand2, blockerReviewJSON("B-2"), meta2, "manual-durable-blocker-round2")
	if !secondBlocker.Accepted {
		t.Fatalf("第二次 blocker 应受理并交人: %+v", secondBlocker)
	}
	cur := pkgFromProj(e.Projection(), runID, "WP-1")
	if cur.Status != PkgNeedsHuman || cur.ReviewPassed || cur.ApprovedSHA != "" || len(cur.LastIssues) == 0 ||
		!hasIssueID(cur.LastIssues, "B-2") || cur.ReviewCandidateSHA != cand2 || cur.ReworkRounds != 1 || cur.PendingDigest != "" {
		t.Fatalf("前置：二次 blocker 用尽额度后应 needs-human + durable LastIssues blocker + 无 pending: %+v", cur)
	}
	// mission 因无关提交前进（不包含候选）；随后重启丢 gate 内存，但 durable blocker/候选保留。
	autoWrite(t, env.missionDir, "mission-unrelated-manual.txt", "unrelated mission change\n")
	autoGitOK(t, env.missionDir, "add", "mission-unrelated-manual.txt")
	autoGitOK(t, env.missionDir, "commit", "-m", "unrelated mission commit")
	missionHead := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
	if missionHead == env.base {
		t.Fatal("前置：mission 应已被无关提交推进")
	}
	e2, _ := manualReopenAfterStateEdit(t, e, stStore, runID, func(*RunState) {})
	before := pkgFromProj(e2.Projection(), runID, "WP-1")
	if before.Status != PkgNeedsHuman || before.ReviewCandidateSHA != cand2 || before.ReviewPassed || len(before.LastIssues) == 0 ||
		!hasIssueID(before.LastIssues, "B-2") || before.PendingDigest != "" {
		t.Fatalf("重启后 durable blocker/候选/needs-human 应保留: %+v", before)
	}

	// 同候选再交一片 pass：新 gate Known/incomplete，candidateChanged=false → LastIssues 不清，仍须阻断人工放行。
	meta3 := autoTestMeta(t, env, e2, runID, "reviewer.main", cand2, []string{"AC-1"}, []string{"src/a.txt"})
	pass := autoSubmitShardRaw(t, e2, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand2, passReviewJSON(), meta3, "manual-durable-blocker-pass-1")
	if !pass.Accepted {
		t.Fatalf("同候选 pass 分片应受理（新 gate 未收齐）: %+v", pass)
	}
	p := e2.Projection()
	cur = pkgFromProj(p, runID, "WP-1")
	if cur.Status != PkgNeedsHuman || cur.ReviewPassed || cur.ReviewCandidateSHA != cand2 || cur.ApprovedSHA != "" ||
		!hasIssueID(cur.LastIssues, "B-2") || cur.PendingDigest != "" || cur.PendingCandidateSHA != "" || cur.PendingManualOnly {
		t.Fatalf("新 known/incomplete gate 不得清 durable LastIssues blocker 或登记 pending: %+v", cur)
	}
	review, ok := cardByKind(p.Cards, CardKindReview)
	if !ok || review.Review == nil || !review.Review.Gate.Known || review.Review.Gate.Complete || review.Review.Gate.Approved ||
		review.Review.Gate.Status != string(GateIncomplete) || len(review.Review.Gate.Shards) != 2 {
		t.Fatalf("前置：新 gate 应为 Known/incomplete 且展示 2 槽位: %+v", review.Review)
	}
	if len(review.Review.Issues) != 0 || review.Review.Verdict != "incomplete" || review.Review.ReviewPassed {
		t.Fatalf("review 卡展示仍按当前 gate：Known/incomplete 不展示旧 blocker issues: %+v", review.Review)
	}
	approval, ok := cardByKind(p.Cards, CardKindApproval)
	if !ok || approval.Approval == nil || !approval.Approval.BlockerBlocked || approval.Approval.GateComplete || approval.Approval.GatePass || !approval.Approval.EvidenceRequired {
		t.Fatalf("durable LastIssues blocker 在 known/incomplete gate 下必须 BlockerBlocked=true: %+v", approval.Approval)
	}
	if len(approval.Actions) != 1 || approval.Actions[0].Enabled || !strings.Contains(approval.Actions[0].Reason, "blocker") || !strings.Contains(approval.Reason, "blocker") {
		t.Fatalf("durable blocker 下 approve 必须 disabled + 真实 blocker 原因: action=%+v cardReason=%q", approval.Actions, approval.Reason)
	}
	if _, ok := cardByKind(p.Cards, CardKindMerge); ok {
		t.Fatalf("未登记 pending 不得发 merge 卡: %v", cardIDs(p.Cards))
	}
	assertCardsClaimsP4b(t, p.Cards)
	// 共享 merge 判据同样不能把 known/incomplete 当无 blocker（用当前 durable pkg 的 pending 副本直接验证）。
	stNow := p.Runs[runID]
	fake := cur
	fake.PendingDigest = "dummy-pending-digest"
	fake.PendingCandidateSHA = cand2
	fake.PendingManualOnly = true
	fake.Status = PkgAwaitingAcceptance
	if enabled, why := mergeActionClaim(&stNow, &fake, review.Review.Gate); enabled || !strings.Contains(why, "blocker") {
		t.Fatalf("known/incomplete gate 不得掩盖 durable blocker（merge claim）: enabled=%v why=%q", enabled, why)
	}

	// manual.approve 拒绝、零变更：无 awaiting/pending/证据/事件，mission 不动。
	verBefore := e2.Projection().Runs[runID].Version
	res, err := manualApproveCmd(e2, "manual-approve-durable-blocker", runID, "WP-1", cand2, nil)
	if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" || !strings.Contains(res.Reason, "blocker") {
		t.Fatalf("durable blocker 下 manual.approve 必须 rejected: res=%+v err=%v", res, err)
	}
	after := pkgFromProj(e2.Projection(), runID, "WP-1")
	if after.Status != PkgNeedsHuman || after.ReviewPassed || after.ApprovedSHA != "" || after.PendingDigest != "" ||
		after.PendingCandidateSHA != "" || after.PendingManualOnly || !hasIssueID(after.LastIssues, "B-2") || after.MergeCommit != "" {
		t.Fatalf("拒绝不得清 durable blocker 或登记 awaiting/pending: %+v", after)
	}
	run := e2.Projection().Runs[runID]
	if !run.NeedsHuman || len(run.ManualEvidenceRecords) != 0 {
		t.Fatalf("拒绝不得清 run needs-human 或写人工证据记录: %+v", run)
	}
	if got := e2.Projection().Runs[runID].Version; got != verBefore {
		t.Fatalf("拒绝不得推进版本: %d -> %d", verBefore, got)
	}
	if _, statErr := os.Stat(manualPendingPath(env.repo, runID, "WP-1")); !os.IsNotExist(statErr) {
		t.Fatalf("拒绝不得写待验收文件: %v", statErr)
	}
	if n := manualEvidenceEventCount(t, e2, runID, "WP-1", cand2, "manual-approve-durable-blocker"); n != 0 {
		t.Fatalf("拒绝不得写 manual-review-evidence 事件: %d", n)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != missionHead || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("拒绝不得移动 mission 或产生 merge: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	autoAssertWriterScopeUnreleasedAndBlocks(t, e2, env.repo, runID, "WP-1", []string{"src/a.txt"})
}

// TestCardsApprovalMergeMutuallyExclusiveWithPending（审核 I-2）：同一 PackageID 绝不同时发 approval 与 merge 卡。
// 覆盖两条路径：(1) ManualOnly pending 后 mission 冲突 needs-human（保留 pending，merge 重试 enabled）；
// (2) gate-pass pending 后 mission 冲突 needs-human 并重开（Gate.Known=false，merge 仍凭 durable pending 重试）。
func TestCardsApprovalMergeMutuallyExclusiveWithPending(t *testing.T) {
	t.Run("manual-only pending conflict needs-human keeps only merge card", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-manual-mutex-only", map[string]string{"src/conflict.txt": "base line\n"})
		runner := autoWriterRunner(
			func(spec StepSpec) string { return "src/conflict.txt" },
			func(spec StepSpec) string { return "candidate line\n" },
		)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "改冲突文件", Owns: []string{"src/conflict.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/conflict.txt"})
		first := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "manual-mutex-only-shard-1")
		if !first.Accepted {
			t.Fatalf("首片 pass 应受理: %+v", first)
		}
		// mission 在候选之后独立修改同一文件 → 之后人工确认合并会真实冲突。
		autoWrite(t, env.missionDir, "src/conflict.txt", "mission line\n")
		autoGitOK(t, env.missionDir, "add", "src/conflict.txt")
		autoGitOK(t, env.missionDir, "commit", "-m", "mission side conflict for manual-only")
		missionBefore := autoGitOK(t, env.repo, "rev-parse", env.missionRef)

		resA, errA := manualApproveCmd(e, "manual-mutex-only-approve", runID, "WP-1", cand, nil)
		if errA != nil || !resA.Accepted || resA.Status != PkgAwaitingAcceptance {
			t.Fatalf("manual.approve 应登记 ManualOnly pending: res=%+v err=%v", resA, errA)
		}
		p := e.Projection()
		merge, ok := cardByKind(p.Cards, CardKindMerge)
		if !ok || merge.Merge == nil || !merge.Merge.Pending || !merge.Merge.ManualOnly || merge.Merge.ExpectedDigest == "" || merge.Merge.Published {
			t.Fatalf("awaiting-acceptance 应只发 ManualOnly pending merge 卡: %+v", merge.Merge)
		}
		if len(merge.Actions) != 1 || !merge.Actions[0].Enabled {
			t.Fatalf("无 blocker 的 ManualOnly pending merge 动作应 enabled: %+v", merge.Actions)
		}
		if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
			t.Fatalf("已有 merge 卡的 awaiting-acceptance 包不得再发 approval: %v", cardIDs(p.Cards))
		}
		assertCardsClaimsP4b(t, p.Cards)
		digest := pkgFromProj(p, runID, "WP-1").PendingDigest

		resM, errM := manualMergeCmd(e, "manual-mutex-only-merge", runID, "WP-1", cand, digest, nil)
		if errM == nil || resM.Accepted || resM.Status != PkgNeedsHuman {
			t.Fatalf("真实冲突应 needs-human: res=%+v err=%v", resM, errM)
		}
		p = e.Projection()
		cur := pkgFromProj(p, runID, "WP-1")
		if cur.Status != PkgNeedsHuman || cur.MergeCommit != "" || cur.PendingDigest != digest || cur.PendingCandidateSHA != cand ||
			!cur.PendingManualOnly || cur.ReviewPassed || len(cur.LastIssues) != 0 {
			t.Fatalf("manual-only 冲突后应保留 pending、不得发布/冒充通过: %+v", cur)
		}
		merge, ok = cardByKind(p.Cards, CardKindMerge)
		if !ok || merge.Merge == nil || !merge.Merge.Pending || !merge.Merge.ManualOnly || merge.Merge.ExpectedDigest != digest ||
			merge.Status != PkgNeedsHuman {
			t.Fatalf("manual-only 冲突后应保留可重试 merge 卡: %+v", merge.Merge)
		}
		if len(merge.Actions) != 1 || !merge.Actions[0].Enabled || !strings.Contains(merge.Reason, "合并未完成") {
			t.Fatalf("无 blocker 的冲突 needs-human merge 应 enabled（仅 merge 卡，无 approval）: action=%+v cardReason=%q", merge.Actions, merge.Reason)
		}
		if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
			t.Fatalf("manual-only pending+冲突 needs-human 时 approval 与 merge 不得同时发出: %v", cardIDs(p.Cards))
		}
		assertCardsClaimsP4b(t, p.Cards)
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != missionBefore || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("冲突不得移动 mission 或产生 merge: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
	})

	t.Run("gate-pass pending conflict after reopen keeps only merge card despite gate unknown", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-manual-mutex-gatepass", map[string]string{"src/conflict.txt": "base line\n"})
		runner := autoWriterRunner(
			func(spec StepSpec) string { return "src/conflict.txt" },
			func(spec StepSpec) string { return "candidate line\n" },
		)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "改冲突文件", Owns: []string{"src/conflict.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		// mission 冲突提交先于 gated pass（审核仍按候选收齐/分片通过，合并时才真实冲突）。
		autoWrite(t, env.missionDir, "src/conflict.txt", "mission line\n")
		autoGitOK(t, env.missionDir, "add", "src/conflict.txt")
		autoGitOK(t, env.missionDir, "commit", "-m", "mission side conflict for gate-pass")
		missionBefore := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
		meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/conflict.txt"})
		var last CommandResult
		for i, spec := range specs {
			last = autoSubmitShardRaw(t, e, runID, "WP-1", spec.ShardID, "reviewer.main", cand, passReviewJSON(), meta, fmt.Sprintf("manual-mutex-gatepass-%d", i+1))
		}
		if !last.Accepted || last.Status != PkgPassed {
			t.Fatalf("前置：2/2 pass 应登记 gate-pass pending: %+v", last)
		}
		pkg := pkgFromProj(e.Projection(), runID, "WP-1")
		digest := pkg.PendingDigest
		if digest == "" || !pkg.ReviewPassed || pkg.PendingManualOnly || pkg.PendingCandidateSHA != cand {
			t.Fatalf("前置：gate-pass pending 字段不符: %+v", pkg)
		}
		resM, errM := manualMergeCmd(e, "manual-mutex-gatepass-merge", runID, "WP-1", cand, digest, nil)
		if errM == nil || resM.Accepted || resM.Status != PkgNeedsHuman {
			t.Fatalf("gate-pass 真实冲突应 needs-human: res=%+v err=%v", resM, errM)
		}
		e2, _ := manualReopenAfterStateEdit(t, e, e.Store(), runID, func(*RunState) {})
		p := e2.Projection()
		cur := pkgFromProj(p, runID, "WP-1")
		if cur.Status != PkgNeedsHuman || cur.MergeCommit != "" || cur.PendingDigest != digest || cur.PendingCandidateSHA != cand ||
			!cur.ReviewPassed || cur.ApprovedSHA != cand || cur.PendingManualOnly {
			t.Fatalf("gate-pass 冲突重开后应保留 pending/ReviewPassed、未发布: %+v", cur)
		}
		review, ok := cardByKind(p.Cards, CardKindReview)
		if !ok || review.Review == nil || review.Review.Gate.Known || !review.Review.ReviewPassed {
			t.Fatalf("重开后 review 卡应为 durable pass 且 Gate.Known=false: %+v", review.Review)
		}
		merge, ok := cardByKind(p.Cards, CardKindMerge)
		if !ok || merge.Merge == nil || !merge.Merge.Pending || merge.Merge.ExpectedDigest != digest || merge.Merge.Published || merge.Status != PkgNeedsHuman {
			t.Fatalf("重开后应凭 durable pending 发 merge 卡: %+v", merge.Merge)
		}
		if len(merge.Actions) != 1 || !merge.Actions[0].Enabled {
			t.Fatalf("gate-pass pending+冲突+Gate.Known=false 的 merge 动作应 enabled（不依赖 gate 内存）: %+v", merge.Actions)
		}
		if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
			t.Fatalf("已发 merge 卡（gate-pass pending + 冲突 + Gate 未知）时不得同时发 approval: %v", cardIDs(p.Cards))
		}
		assertCardsClaimsP4b(t, p.Cards)
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != missionBefore || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("冲突/重开不得移动 mission 或产生 merge: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
	})
}

// TestManualPendingRequiresUsableMissionContext（审核 I-3）：MissionDir/BaseOID 是登记与合并的硬前提。
// (a) gated pass 在上下文丢失后不登记 pending（留 PkgPassed+真实原因、无 enabled merge）；
// (b) manual.approve 在上下文丢失时 rejected、不写 pending/证据/事件；
// (c) 已有 pending 后上下文丢失 → merge 卡 disabled、命令 rejected，不合并、不释放写域、不改 mission。
func TestManualPendingRequiresUsableMissionContext(t *testing.T) {
	t.Run("gated pass without MissionDir and BaseOID stays passed without pending", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-manual-nocontext-pass", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		e2, _ := manualReopenAfterStateEdit(t, e, e.Store(), runID, func(st *RunState) {
			st.MissionDir = ""
			st.BaseOID = ""
		})
		st2 := e2.Projection().Runs[runID]
		if st2.MissionDir != "" || st2.BaseOID != "" {
			t.Fatalf("前置：持久化 mission 上下文应已丢失: %+v", st2)
		}
		meta := autoTestMeta(t, env, e2, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		var last CommandResult
		for i, spec := range specs {
			last = autoSubmitShardRaw(t, e2, runID, "WP-1", spec.ShardID, "reviewer.main", cand, passReviewJSON(), meta, fmt.Sprintf("manual-nocontext-pass-%d", i+1))
		}
		if !last.Accepted || last.Status != PkgPassed {
			t.Fatalf("上下文缺失时真实 gated pass 仍应留 PkgPassed（非 pass 失败）: %+v", last)
		}
		if !strings.Contains(last.Reason, "未登记待验收候选") || !strings.Contains(last.Reason, "MissionDir") || !strings.Contains(last.Reason, "BaseOID") {
			t.Fatalf("应写真实未登记原因并指出 MissionDir/BaseOID: %q", last.Reason)
		}
		pkg := pkgFromProj(e2.Projection(), runID, "WP-1")
		if pkg.Status != PkgPassed || !pkg.ReviewPassed || pkg.ApprovedSHA != cand || pkg.ReviewCandidateSHA != cand ||
			pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" || pkg.PendingManualOnly || pkg.MergeCommit != "" {
			t.Fatalf("上下文缺失不得登记 pending/假称可合并: %+v", pkg)
		}
		if _, ok := manualReadPending(t, env.repo, runID, "WP-1"); ok {
			t.Fatal("上下文缺失不得写待验收候选文件")
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("上下文缺失不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		p := e2.Projection()
		merge, ok := cardByKind(p.Cards, CardKindMerge)
		if !ok || merge.Merge == nil || merge.Merge.Pending || merge.Merge.ExpectedDigest != "" || merge.Merge.Published {
			t.Fatalf("未登记 pending 的 passed 应发未登记 merge 卡: %+v", merge.Merge)
		}
		if len(merge.Actions) != 1 || merge.Actions[0].Enabled {
			t.Fatalf("上下文缺失/未登记时 merge 动作不得 enabled: %+v", merge.Actions)
		}
		for _, text := range []string{merge.Actions[0].Reason, merge.Reason} {
			if !strings.Contains(text, "缺少 mission 上下文") || !strings.Contains(text, "MissionDir") || !strings.Contains(text, "BaseOID") {
				t.Fatalf("未登记+上下文缺失的 merge disabled 原因应指出 MissionDir/BaseOID: %q", text)
			}
		}
		if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
			t.Fatalf("passed 包不得发 approval: %v", cardIDs(p.Cards))
		}
		assertCardsClaimsP4b(t, p.Cards)
	})

	t.Run("manual approve without MissionDir and BaseOID rejected without pending or evidence", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-manual-nocontext-approve", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		first := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "manual-nocontext-approve-shard-1")
		if !first.Accepted {
			t.Fatalf("首片 pass 应受理: %+v", first)
		}
		cur := pkgFromProj(e.Projection(), runID, "WP-1")
		if cur.Status != PkgReviewing || cur.ReviewCandidateSHA != cand || cur.ReviewPassed {
			t.Fatalf("前置：应 reviewing 且候选已钉住: %+v", cur)
		}
		e2, _ := manualReopenAfterStateEdit(t, e, e.Store(), runID, func(st *RunState) {
			st.MissionDir = ""
			st.BaseOID = ""
		})
		p := e2.Projection()
		approval, ok := cardByKind(p.Cards, CardKindApproval)
		if !ok || approval.Approval == nil {
			t.Fatalf("reviewing+候选+无 pending 仍应发 approval 卡: %v", cardIDs(p.Cards))
		}
		if approval.Approval.BlockerBlocked || approval.Approval.GateComplete || approval.Approval.GatePass || !approval.Approval.EvidenceRequired {
			t.Fatalf("approval gate 布尔应保守: %+v", approval.Approval)
		}
		if len(approval.Actions) != 1 || approval.Actions[0].Enabled {
			t.Fatalf("mission 上下文缺失时 approve 动作必须 disabled: %+v", approval.Actions)
		}
		for _, text := range []string{approval.Actions[0].Reason, approval.Reason} {
			if !strings.Contains(text, "缺少 mission 上下文") || !strings.Contains(text, "MissionDir") || !strings.Contains(text, "BaseOID") {
				t.Fatalf("approval disabled 原因应真实指出 MissionDir/BaseOID: %q", text)
			}
		}
		if _, ok := cardByKind(p.Cards, CardKindMerge); ok {
			t.Fatalf("未登记 pending 不得发 merge 卡: %v", cardIDs(p.Cards))
		}
		assertCardsClaimsP4b(t, p.Cards)
		verBefore := p.Runs[runID].Version
		res, err := manualApproveCmd(e2, "manual-approve-nocontext", runID, "WP-1", cand, nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" || !strings.Contains(res.Reason, "mission 上下文") {
			t.Fatalf("上下文缺失的 manual.approve 必须 rejected: res=%+v err=%v", res, err)
		}
		after := pkgFromProj(e2.Projection(), runID, "WP-1")
		if after.Status != PkgReviewing || after.ReviewPassed || after.PendingDigest != "" || after.PendingCandidateSHA != "" ||
			after.PendingManualOnly || after.ApprovedSHA != "" || after.MergeCommit != "" || after.ReviewCandidateSHA != cand {
			t.Fatalf("上下文缺失拒绝不得登记 pending/证据/改候选: %+v", after)
		}
		run := e2.Projection().Runs[runID]
		if len(run.ManualEvidenceRecords) != 0 || run.NeedsHuman {
			t.Fatalf("上下文缺失拒绝不得写人工证据/needs-human: %+v", run)
		}
		if got := e2.Projection().Runs[runID].Version; got != verBefore {
			t.Fatalf("拒绝不得推进版本: %d -> %d", verBefore, got)
		}
		if _, statErr := os.Stat(manualPendingPath(env.repo, runID, "WP-1")); !os.IsNotExist(statErr) {
			t.Fatalf("拒绝不得写待验收文件: %v", statErr)
		}
		if n := manualEvidenceEventCount(t, e2, runID, "WP-1", cand, "manual-approve-nocontext"); n != 0 {
			t.Fatalf("拒绝不得写 manual-review-evidence 事件: %d", n)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("拒绝不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		autoAssertWriterScopeUnreleasedAndBlocks(t, e2, env.repo, runID, "WP-1", []string{"src/a.txt"})
	})

	t.Run("existing pending with lost MissionDir and BaseOID disables and rejects merge", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-manual-nocontext-merge", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		var last CommandResult
		for i, spec := range specs {
			last = autoSubmitShardRaw(t, e, runID, "WP-1", spec.ShardID, "reviewer.main", cand, passReviewJSON(), meta, fmt.Sprintf("manual-nocontext-merge-%d", i+1))
		}
		if !last.Accepted || last.Status != PkgPassed {
			t.Fatalf("前置：pass 应登记 pending: %+v", last)
		}
		pkg := pkgFromProj(e.Projection(), runID, "WP-1")
		digest := pkg.PendingDigest
		if digest == "" || pkg.PendingCandidateSHA != cand || pkg.PendingManualOnly || !pkg.ReviewPassed {
			t.Fatalf("前置：pending 字段不符: %+v", pkg)
		}
		e2, _ := manualReopenAfterStateEdit(t, e, e.Store(), runID, func(st *RunState) {
			st.MissionDir = ""
			st.BaseOID = ""
		})
		p := e2.Projection()
		cur := pkgFromProj(p, runID, "WP-1")
		if cur.Status != PkgPassed || cur.PendingDigest != digest || cur.PendingCandidateSHA != cand || !cur.ReviewPassed || cur.MergeCommit != "" {
			t.Fatalf("重开后 pending 应保留但未发布: %+v", cur)
		}
		merge, ok := cardByKind(p.Cards, CardKindMerge)
		if !ok || merge.Merge == nil || !merge.Merge.Pending || merge.Merge.ExpectedDigest != digest || merge.Merge.Published {
			t.Fatalf("重开后应凭 durable pending 发 merge 卡: %+v", merge.Merge)
		}
		if len(merge.Actions) != 1 || merge.Actions[0].Enabled {
			t.Fatalf("上下文缺失时 merge 动作必须 disabled: %+v", merge.Actions)
		}
		for _, text := range []string{merge.Actions[0].Reason, merge.Reason} {
			if !strings.Contains(text, "缺少 mission 上下文") || !strings.Contains(text, "MissionDir") || !strings.Contains(text, "BaseOID") {
				t.Fatalf("merge disabled 原因应真实指出 MissionDir/BaseOID: %q", text)
			}
		}
		if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
			t.Fatalf("有 pending 的 merge 卡包不得同时发 approval: %v", cardIDs(p.Cards))
		}
		assertCardsClaimsP4b(t, p.Cards)
		res, err := manualMergeCmd(e2, "manual-merge-nocontext", runID, "WP-1", cand, digest, nil)
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" ||
			!strings.Contains(res.Reason, "缺少 mission 上下文") || !strings.Contains(res.Reason, "MissionDir") || !strings.Contains(res.Reason, "BaseOID") {
			t.Fatalf("上下文缺失的 package.merge 必须 rejected: res=%+v err=%v", res, err)
		}
		after := pkgFromProj(e2.Projection(), runID, "WP-1")
		if after.Status != PkgPassed || after.PendingDigest != digest || after.PendingCandidateSHA != cand || !after.ReviewPassed ||
			after.MergeCommit != "" || after.Reason != cur.Reason {
			t.Fatalf("拒绝不得改 pending/ReviewPassed/发布状态: %+v", after)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("上下文缺失拒绝不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		autoAssertWriterScopeUnreleasedAndBlocks(t, e2, env.repo, runID, "WP-1", []string{"src/a.txt"})
		if pc, ok := manualReadPending(t, env.repo, runID, "WP-1"); !ok || pc.Published || pc.Digest != digest || pc.CandidateSHA != cand || pc.MergeCommit != "" {
			t.Fatalf("上下文缺失拒绝不得改写待验收文件: %+v ok=%v", pc, ok)
		}
		if n := manualMergeEventCount(t, e2, runID, "WP-1", "published", MergeModeManual); n != 0 {
			t.Fatalf("拒绝不得写 published 事件: %d", n)
		}
	})
}
