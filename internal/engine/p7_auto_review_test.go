package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
	"coagents/internal/verdict"
)

// P7c 测试夹具：沿用 P7b 的真实 Engine/git、P7d 每成员 worktree fixture 与 auto_merge 旧 helper；
// 新增 reviewer 步骤的真实 outbox/review.json（含 reviewMeta）输出，覆盖自动派审 + gated 提交全链路。

type p7cReviewOutput struct {
	OutboxJSON string // 写到 .coagents/outbox/<member>/review.json（经真实 outbox 收集/schema 校验）
	ReviewRaw  string // 直接随 StepResult.ReviewRaw 返回（用于测试不落 outbox 的协议非法 raw）
	Final      string
}

// p7cRoles 在 P7b 冻结角色基础上给 reviewer 补真实内置 review schema（与生产 roles.Freeze 一致）。
func p7cRoles(coders, reviewers []string) []agent.FrozenRole {
	roles := p7BaseRoles(coders, reviewers)
	sc, err := verdict.SchemaByName("review")
	if err != nil {
		panic(err)
	}
	for i := range roles {
		if roles[i].RoleID == "reviewer" && len(roles[i].Schema) == 0 {
			roles[i].Schema = append(json.RawMessage(nil), sc...)
		}
	}
	return roles
}

func p7cWriteAnalystArtifacts(spec StepSpec, w p7AnalystWrite) error {
	dir := filepath.Join(spec.Cwd, ".coagents", "outbox", string(spec.MemberID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	files := []struct{ name, body string }{
		{"spec.md", w.Spec}, {"plan.json", w.Plan}, {"questions.json", w.Questions},
	}
	for _, f := range files {
		if f.body == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, f.name), []byte(f.body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func p7cWriteReviewOutbox(spec StepSpec, raw string) error {
	if raw == "" {
		return nil
	}
	dir := filepath.Join(spec.Cwd, ".coagents", "outbox", string(spec.MemberID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "review.json"), []byte(raw), 0o644)
}

func p7cCommitWriter(spec StepSpec) error {
	if len(spec.Owns) == 0 {
		return fmt.Errorf("writer package %s has no owns", spec.WorkPackageID)
	}
	rel := strings.TrimPrefix(spec.Owns[0], "./")
	full := filepath.Join(spec.Cwd, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	// 内容包含 Kind/StepID：人工 rework 续改的 Round 可能与首轮同为 0，仍需真实产生新提交以推进候选。
	content := fmt.Sprintf("package %s round %d kind %s step %s\n", spec.WorkPackageID, spec.Round, spec.Kind, spec.ID)
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		return err
	}
	if _, err := autoGit(spec.Cwd, "add", rel); err != nil {
		return err
	}
	if _, err := autoGit(spec.Cwd, "commit", "-m", fmt.Sprintf("commit %s round %d", spec.WorkPackageID, spec.Round)); err != nil {
		return err
	}
	odir := filepath.Join(spec.Cwd, ".coagents", "outbox", string(spec.MemberID))
	if err := os.MkdirAll(odir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(odir, "report.md"), []byte(fmt.Sprintf("report %s round %d\n", spec.WorkPackageID, spec.Round)), 0o644)
}

// p7cRunner 与 P7b p7DispatchRunner 同构，但 reviewer 步骤会真实写 outbox/review.json（或返回 ReviewRaw），
// 而不是返回错误；writer 步骤按 Round 写入不同内容并真实提交，用于验证 rework 新候选/新 ReviewRound。
func p7cRunner(analyst func(call int, spec StepSpec) p7AnalystWrite, review func(call int, spec StepSpec) p7cReviewOutput) *scriptedRunner {
	r := &scriptedRunner{}
	var mu sync.Mutex
	analystCalls, reviewCalls := 0, 0
	r.fn = func(_ int, spec StepSpec, _ func(StepEvent)) (StepResult, error) {
		sid := spec.BackendSessionID
		if sid == "" {
			sid = "backend-" + string(spec.MemberID)
		}
		if spec.WorkPackageID == "" && spec.ReadOnly {
			mu.Lock()
			analystCalls++
			call := analystCalls
			mu.Unlock()
			if err := p7cWriteAnalystArtifacts(spec, analyst(call, spec)); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			return StepResult{SessionID: sid, Final: "analyst artifacts written", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		}
		if spec.Kind == StepKindReview {
			mu.Lock()
			reviewCalls++
			call := reviewCalls
			mu.Unlock()
			out := review(call, spec)
			if err := p7cWriteReviewOutbox(spec, out.OutboxJSON); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			return StepResult{
				SessionID: sid, Final: out.Final, ReviewRaw: json.RawMessage(out.ReviewRaw),
				ExitCode: 0, Delivered: true, WriteState: WriteNone,
			}, nil
		}
		if spec.WorkPackageID != "" && !spec.ReadOnly {
			if err := p7cCommitWriter(spec); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			return StepResult{SessionID: sid, Final: "done " + spec.WorkPackageID, ExitCode: 0, Delivered: true, WriteState: WriteWritten}, nil
		}
		return StepResult{Err: fmt.Errorf("P7c unexpected step kind=%s pkg=%s readOnly=%v", spec.Kind, spec.WorkPackageID, spec.ReadOnly), ExitCode: 1, WriteState: WriteUnknown}, nil
	}
	return r
}

// p7cReviewJSON 构造带可选 reviewMeta 的合法 review JSON（issues 为 nil 时输出 []）。
func p7cReviewJSON(verdictStr, summary string, issues []map[string]any, meta map[string]any) string {
	m := map[string]any{"verdict": verdictStr, "summary": summary, "issues": issues}
	if issues == nil {
		m["issues"] = []any{}
	}
	if meta != nil {
		m["reviewMeta"] = meta
	}
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func p7cMeta(files, acs []string, toolchain string) map[string]any {
	return map[string]any{"files": files, "coveredAcs": acs, "toolchain": toolchain}
}

func p7cBlockingIssue() []map[string]any {
	return []map[string]any{{
		"id": "B-1", "severity": "blocker", "file": "src/a.txt", "line": 1, "ac": "AC-1",
		"title": "违反 AC-1", "detail": "实现不满足 AC-1", "suggestion": "修复实现并验证",
	}}
}

func p7cStepsOf(rr RunState, pkgID, kind string) []Step {
	out := make([]Step, 0, 2)
	for _, id := range rr.StepOrder {
		s := rr.Steps[id]
		if s != nil && s.WorkPackageID == pkgID && s.Kind == kind {
			out = append(out, *s)
		}
	}
	return out
}

func p7cWaitPkg(t *testing.T, fx *p7Fixture, desc string, cond func(pkg PackageState, run RunState) bool) (PackageState, RunState) {
	t.Helper()
	waitCond(t, 60*time.Second, desc, func() bool {
		rr := p7Run(fx.e, fx.runID)
		ps := rr.Packages["WP-1"]
		return ps != nil && cond(*ps, rr)
	})
	rr := p7Run(fx.e, fx.runID)
	return *rr.Packages["WP-1"], rr
}

func p7cWaitNeedsHuman(t *testing.T, fx *p7Fixture, desc string) (PackageState, RunState) {
	t.Helper()
	return p7cWaitPkg(t, fx, desc, func(ps PackageState, rr RunState) bool {
		return ps.Status == PkgNeedsHuman && rr.NeedsHuman
	})
}

func p7cAction(card Card, action string) (CardAction, bool) {
	for _, a := range card.Actions {
		if a.Action == action {
			return a, true
		}
	}
	return CardAction{}, false
}

// p7cStartSingle 用真实 P7b analyst→plan 派发路径启动一个 AutoReview 单包场景（WP-1、coder.c1、reviewer.r1）。
func p7cStartSingle(t *testing.T, runID, spec string, acs []string, review func(call int, spec StepSpec) p7cReviewOutput) *p7Fixture {
	t.Helper()
	roles := p7cRoles([]string{"c1"}, []string{"r1"})
	plan := p7PlanJSON(p7PkgSpec{ID: "WP-1", Goal: "P7c 自动审阅包", Owns: []string{"src/a.txt"}, ACs: acs})
	runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: spec, Plan: plan}
		}
		return p7AnalystWrite{}
	}, review)
	return startP7PlanDispatchFixture(t, runID, roles, runner)
}

// TestP7AutoReviewDispatchedOnlyForWrittenAutoReviewPackage 覆盖 P7c 派发前提：
//   - 写者 WriteWritten 且 Done/非只读/本包 → 自动派发恰好一个只读 review step（绑定 shard.Member、Cwd/Worktree=写者
//     worktree、ShardID/ReviewRound、空写 ActionPlan、reviewer RolePrompt/Schema、OutboxOwns=["outbox/review.json"]）；
//   - 写者 WriteNone / WriteUnknown → fail-closed needs-human（不派审、不启动 reviewer、不假通过）。
func TestP7AutoReviewDispatchedOnlyForWrittenAutoReviewPackage(t *testing.T) {
	t.Run("WriteWritten dispatches exactly one bound read-only review step", func(t *testing.T) {
		const runID = "run-p7c-dispatch-written"
		passRaw := p7cReviewJSON("pass", "满足 AC-1", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1"}, "go1.27.3"))
		fx := p7cStartSingle(t, runID, p7SpecAC1, []string{"AC-1"}, func(call int, _ StepSpec) p7cReviewOutput {
			if call == 1 {
				return p7cReviewOutput{OutboxJSON: passRaw}
			}
			return p7cReviewOutput{}
		})
		_ = p7WaitPackages(t, fx.e, runID, 1)
		// 写入者必须先真实提交并完成，才有 review step。
		_ = p7WaitPackageStepStatus(t, fx.e, runID, "WP-1", StepKindInitial, StepDone)
		pkg, rr := p7cWaitPkg(t, fx, "WP-1 pending after auto review", func(ps PackageState, rr RunState) bool {
			return ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed
		})
		if rr.NeedsHuman || rr.Reason != "" {
			t.Fatalf("valid auto review must not leave needs-human: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
		}
		if pkg.AutoReview != true || pkg.CodeVersion != 1 || len(pkg.ReviewShards) != 1 {
			t.Fatalf("auto review package core fields mismatch: %+v", pkg)
		}
		reviews := p7cStepsOf(rr, "WP-1", StepKindReview)
		if len(reviews) != 1 {
			t.Fatalf("WriteWritten must dispatch exactly one review step, got %d", len(reviews))
		}
		rs := reviews[0]
		if rs.ID != "review-WP-1-v1-WP-1-sh1" || rs.Status != StepDone || rs.Kind != StepKindReview {
			t.Fatalf("review step identity/status mismatch: %+v", rs.StepSpec)
		}
		if rs.MemberID != "reviewer.r1" || rs.RoleID != "reviewer" || !rs.ReadOnly || !rs.TargetReview {
			t.Fatalf("review step member/role/readonly/targetReview mismatch: %+v", rs.StepSpec)
		}
		if rs.ShardID != "WP-1-sh1" || rs.ReviewRound != 1 || rs.Round != 1 || rs.WorkPackageID != "WP-1" {
			t.Fatalf("review step shard/round/package mismatch: %+v", rs.StepSpec)
		}
		if rs.Cwd != fx.env.wtPath || rs.Worktree != fx.env.wtPath {
			t.Fatalf("review step Cwd/Worktree must be candidate writer worktree %s (not reviewer binding): cwd=%s wt=%s", fx.env.wtPath, rs.Cwd, rs.Worktree)
		}
		if rs.AgentID != "inst-r1" || rs.Driver != "fixture" || rs.BackendSessionID != "backend-reviewer.r1" || rs.Origin != "resume" {
			t.Fatalf("review step member binding/origin mismatch: %+v", rs.StepSpec)
		}
		if rs.ActionPlan.MemberID != "reviewer.r1" || !rs.ActionPlan.WriteKeys.Complete || len(rs.ActionPlan.WriteKeys.Keys) != 0 || rs.ActionPlan.ReadKeys.Complete {
			t.Fatalf("review step must have empty trusted write ActionPlan and Unknown read domain: %+v", rs.ActionPlan)
		}
		if len(rs.Owns) != 1 || rs.Owns[0] != "src/a.txt" {
			t.Fatalf("review step owns must mirror package owns: %v", rs.Owns)
		}
		if len(rs.OutboxOwns) != 1 || rs.OutboxOwns[0] != "outbox/review.json" {
			t.Fatalf("review step OutboxOwns mismatch: %v", rs.OutboxOwns)
		}
		if rs.Sandbox != "read-only" || rs.RolePrompt == "" || len(rs.Schema) == 0 {
			t.Fatalf("review step must carry frozen reviewer role prompt/schema/sandbox: sandbox=%q rolePromptLen=%d schemaLen=%d", rs.Sandbox, len(rs.RolePrompt), len(rs.Schema))
		}
		sess := fx.e.Projection().Sessions[fx.sid]
		if rs.FrozenRulesDigest == "" || rs.FrozenRulesDigest != sess.RulesDigest {
			t.Fatalf("review step must bind frozen rules digest: %q != %q", rs.FrozenRulesDigest, sess.RulesDigest)
		}
		for _, want := range []string{
			"工作包 WP-1", "Goal: P7c 自动审阅包", "- src/a.txt", "RequiredAC", "- AC-1",
			".coagents/handoff/spec.md", "当前 HEAD", "只读审阅", ".coagents/outbox/reviewer.r1/review.json",
			"reviewMeta", "coveredAcs", "toolchain", "files", "needs-human",
		} {
			if !strings.Contains(rs.Prompt, want) {
				t.Fatalf("review prompt missing %q:\n%s", want, rs.Prompt)
			}
		}
		for _, banned := range []string{"ShardMeta", "在线", "模型"} {
			if strings.Contains(rs.Prompt, banned) {
				t.Fatalf("review prompt must not claim %q:\n%s", banned, rs.Prompt)
			}
		}
		// 全 run 只有 analyst/写者/一个 review step；无 review 自激、无额外包步骤。
		if len(rr.StepOrder) != 3 {
			t.Fatalf("expected analyst + writer + 1 review step only, got %v", rr.StepOrder)
		}
		if got := len(p7cStepsOf(rr, "WP-1", StepKindReview)); got != 1 {
			t.Fatalf("no review self-trigger should add extra review steps: %d", got)
		}
	})

	for _, tc := range []struct {
		name      string
		state     string
		wantState string
	}{
		{name: "WriteNone fails closed without review", state: WriteNone, wantState: "none"},
		{name: "WriteUnknown fails closed without review", state: WriteUnknown, wantState: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID := "run-p7c-dispatch-" + tc.wantState
			roles := p7cRoles([]string{"c1"}, []string{"r1"})
			plan := p7PlanJSON(p7PkgSpec{ID: "WP-1", Goal: "未证实写入包", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}})
			runner := &scriptedRunner{}
			runner.fn = func(_ int, spec StepSpec, _ func(StepEvent)) (StepResult, error) {
				sid := spec.BackendSessionID
				if sid == "" {
					sid = "backend-" + string(spec.MemberID)
				}
				if spec.WorkPackageID == "" && spec.ReadOnly {
					if err := p7cWriteAnalystArtifacts(spec, p7AnalystWrite{Spec: p7SpecAC1, Plan: plan}); err != nil {
						return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
					}
					return StepResult{SessionID: sid, Final: "analyst done", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
				}
				if spec.WorkPackageID != "" && !spec.ReadOnly {
					// 写者声称完成但没有可证实的写入（不提交/不写代码）。
					return StepResult{SessionID: sid, Final: "writer claims done", ExitCode: 0, Delivered: true, WriteState: tc.state}, nil
				}
				return StepResult{Err: fmt.Errorf("unexpected step %s %s", spec.Kind, spec.WorkPackageID), ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			fx := startP7PlanDispatchFixture(t, runID, roles, runner)
			pkg, rr := p7cWaitNeedsHuman(t, fx, "unproven writer needs-human")
			wantReason := fmt.Sprintf("自动审阅未派发：写者写入未证实(WriteState=%s)", tc.wantState)
			if pkg.Reason != wantReason {
				t.Fatalf("fail-closed reason mismatch: want %q got %q", wantReason, pkg.Reason)
			}
			if pkg.AutoBlockedReason != wantReason || rr.Reason != wantReason || !rr.NeedsHuman {
				t.Fatalf("fail-closed must set run/package needs-human with same real reason: pkg=%q autoBlocked=%q run=%q", pkg.Reason, pkg.AutoBlockedReason, rr.Reason)
			}
			if pkg.ReviewPassed || pkg.ApprovedSHA != "" || pkg.ReviewCandidateSHA != "" || pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" || pkg.MergeCommit != "" {
				t.Fatalf("unproven write must not reach pass/pending/merge: %+v", pkg)
			}
			if len(p7cStepsOf(rr, "WP-1", StepKindReview)) != 0 {
				t.Fatalf("unproven writer must not dispatch a review step: %v", rr.StepOrder)
			}
			if pkg.CodeVersion != 1 || pkg.Status != PkgNeedsHuman {
				t.Fatalf("unproven writer package state mismatch: %+v", pkg)
			}
			if calls := runner.snapshotCalls(); len(calls) != 2 {
				t.Fatalf("unproven writer must launch only analyst+writer (no reviewer): calls=%d", len(calls))
			}
			feeds := p7FeedWithPrefix(t, fx.e, runID, "feed-system-needs-human-auto-review-")
			if len(feeds) == 0 || !strings.Contains(feeds[0].Body, wantReason) {
				t.Fatalf("fail-closed should emit auto-review needs-human system feed: %+v", feeds)
			}
			if _, ok := cardByKind(fx.e.Projection().Cards, CardKindMerge); ok {
				t.Fatal("unproven writer must not produce a merge card")
			}
		})
	}
}

// TestP7AutoReviewShardedPackageNeverCallsLegacyApplyReview 守门：AutoReview=true + ReviewShards>0 的 review step
// 完成必须走 submitAutoShardReview → cmdSubmitReviewGated，不能走 legacy applyReview（否则会被 sharded 检查置
// needs-human）。以真实通过结果与旧文案缺失共同证明。
func TestP7AutoReviewShardedPackageNeverCallsLegacyApplyReview(t *testing.T) {
	const runID = "run-p7c-not-legacy"
	passRaw := p7cReviewJSON("pass", "sharded 自动审阅通过", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1"}, "go1.27.3"))
	fx := p7cStartSingle(t, runID, p7SpecAC1, []string{"AC-1"}, func(call int, _ StepSpec) p7cReviewOutput {
		if call == 1 {
			return p7cReviewOutput{OutboxJSON: passRaw}
		}
		return p7cReviewOutput{}
	})
	pkg, rr := p7cWaitPkg(t, fx, "sharded auto review passes through gate", func(ps PackageState, rr RunState) bool {
		return ps.Status == PkgPassed && ps.PendingDigest != ""
	})
	if rr.NeedsHuman || strings.Contains(pkg.Reason, "必须通过 review.submit") || strings.Contains(pkg.Reason, "普通 review 不能直接通过") {
		t.Fatalf("AutoReview sharded review must not fall into legacy sharded-needs-human: needsHuman=%v pkgStatus=%s reason=%q runReason=%q", rr.NeedsHuman, pkg.Status, pkg.Reason, rr.Reason)
	}
	if !pkg.ReviewPassed || pkg.ApprovedSHA == "" || pkg.ReviewCandidateSHA == "" || len(pkg.ReviewShards) != 1 {
		t.Fatalf("sharded auto review must pass through real gate: %+v", pkg)
	}
}

// TestP7AutoReviewGatePassRegistersManualPendingAndMergeCard 覆盖核心成功路径：fake reviewer 写带真实 reviewMeta 的
// outbox/review.json → review 完成 → gated pass → PkgPassed/ReviewPassed/ApprovedSHA/ReviewCandidateSHA/Pending* 真实、
// ManualOnly=false、merge 卡 enabled（Actions [merge,rework] 且 dangerous）；work=manual 不合并 mission。
func TestP7AutoReviewGatePassRegistersManualPendingAndMergeCard(t *testing.T) {
	const runID = "run-p7c-pass"
	acs := []string{"AC-1", "AC-2"}
	files := []string{"src/a.txt"}
	passRaw := p7cReviewJSON("pass", "满足 AC-1/AC-2", nil, p7cMeta(files, acs, "go1.27.3"))
	roles := p7cRoles([]string{"c1"}, []string{"r1"})
	plan := p7PlanJSON(p7PkgSpec{ID: "WP-1", Goal: "自动审阅通过待合并", Owns: []string{"src/a.txt"}, ACs: acs})
	runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
		return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
	}, func(call int, _ StepSpec) p7cReviewOutput {
		if call == 1 {
			return p7cReviewOutput{OutboxJSON: passRaw}
		}
		return p7cReviewOutput{}
	})
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	pkg, rr := p7cWaitPkg(t, fx, "WP-1 passed with manual pending", func(ps PackageState, rr RunState) bool {
		return ps.Status == PkgPassed && ps.PendingDigest != "" && ps.PendingCandidateSHA != "" && ps.ReviewPassed && !rr.NeedsHuman
	})
	cand := autoGitOK(t, fx.env.wtPath, "rev-parse", "HEAD")
	if pkg.Status != PkgPassed || !pkg.ReviewPassed || pkg.PendingManualOnly || pkg.MergeCommit != "" {
		t.Fatalf("pass/pending fields mismatch: %+v", pkg)
	}
	if pkg.ApprovedSHA != cand || pkg.ReviewCandidateSHA != cand || pkg.PendingCandidateSHA != cand {
		t.Fatalf("durable candidate binding mismatch: cand=%s approved=%s reviewCand=%s pendingCand=%s", cand, pkg.ApprovedSHA, pkg.ReviewCandidateSHA, pkg.PendingCandidateSHA)
	}
	if pkg.PendingDigest == "" || pkg.ReviewMember != "reviewer.r1" || len(pkg.LastIssues) != 0 {
		t.Fatalf("pending digest/review member/last issues mismatch: %+v", pkg)
	}
	if len(pkg.ReviewMembers) != 1 || pkg.ReviewMembers[0] != "reviewer.r1" {
		t.Fatalf("single-shard GateApproved must expose its reviewer through ReviewMembers too: %v", pkg.ReviewMembers)
	}
	if pkg.AutoReview != true || pkg.CodeVersion != 1 || pkg.ReworkRounds != 0 || len(pkg.ReviewShards) != 1 || pkg.ReviewShards[0].RequiredAC[1] != "AC-2" {
		t.Fatalf("auto review state mismatch: %+v", pkg)
	}
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("pass must not leave needs-human: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	// work=manual：通过只登记待验收候选，绝不自动合并/移动 mission。
	if got := autoGitOK(t, fx.env.repo, "rev-parse", fx.env.missionRef); got != fx.env.base || autoMergeCount(t, fx.env.repo, fx.env.missionRef) != "0" {
		t.Fatalf("manual work must not auto-merge on pass: mission=%s base=%s merges=%s", got, fx.env.base, autoMergeCount(t, fx.env.repo, fx.env.missionRef))
	}
	reviews := p7cStepsOf(rr, "WP-1", StepKindReview)
	if len(reviews) != 1 || reviews[0].Status != StepDone {
		t.Fatalf("expected one done review step: %+v", reviews)
	}
	// review 卡保留真实收齐进度；merge 卡 enabled，动作精确 [merge,rework] 且 dangerous。
	cards := fx.e.Projection().Cards
	rc, ok := cardByKind(cards, CardKindReview)
	if !ok || rc.Review == nil || !rc.Review.ReviewPassed || rc.Review.ArtifactSHA != cand {
		t.Fatalf("review card must reflect real pass/candidate: %+v", rc)
	}
	if !rc.Review.Gate.Known || !rc.Review.Gate.Complete || !rc.Review.Gate.Approved || len(rc.Review.Gate.Shards) != 1 ||
		rc.Review.Gate.Shards[0].ShardID != "WP-1-sh1" || rc.Review.Gate.Shards[0].State != string(ShardSlotValid) {
		t.Fatalf("review card gate progress must be real complete/approved for 1 shard: %+v", rc.Review.Gate)
	}
	if len(rc.Review.ReviewMembers) != 1 || rc.Review.ReviewMembers[0] != "reviewer.r1" || rc.Review.ReviewMember != "reviewer.r1" {
		t.Fatalf("single-shard review card must propagate ReviewMembers and legacy ReviewMember: %+v", rc.Review)
	}
	mc, ok := cardByKind(cards, CardKindMerge)
	if !ok || mc.Status != PkgPassed || mc.Merge == nil {
		t.Fatalf("expected enabled merge card for pending PkgPassed: %+v", mc)
	}
	if !mc.Merge.Pending || mc.Merge.ManualOnly || mc.Merge.ExpectedDigest != pkg.PendingDigest || mc.Merge.CandidateSHA != cand || mc.Merge.Published || mc.Merge.MergeCommit != "" {
		t.Fatalf("merge card pending fields mismatch: %+v", mc.Merge)
	}
	if len(mc.Actions) != 2 || mc.Actions[0].Action != CardActionMerge || mc.Actions[1].Action != CardActionRework {
		t.Fatalf("merge card actions must be exactly [merge, rework]: %+v", mc.Actions)
	}
	if !mc.Actions[0].Enabled || !mc.Actions[0].Dangerous || mc.Actions[0].CommandKind != CmdPackageMerge {
		t.Fatalf("merge action must be enabled+dangerous+package.merge: %+v", mc.Actions[0])
	}
	if mc.Actions[1].CommandKind != CmdManualRework || !mc.Actions[1].Dangerous {
		t.Fatalf("merge card rework action must be dangerous manual.rework: %+v", mc.Actions[1])
	}
}

// TestP7AutoReviewMissingOrInvalidMetaNeverPasses 覆盖 reviewMeta 契约拒绝矩阵：缺 reviewMeta / 空 files /
// 缺 coveredAcs / 少覆盖 RequiredAC / 未知 AC / 空 toolchain / 非法 review schema / 无 review.json。
// 全部必须 PkgNeedsHuman 真实原因、无 pending/passed/ApprovedSHA、无 merge/approve enabled 卡、不派 rework/复审。
func TestP7AutoReviewMissingOrInvalidMetaNeverPasses(t *testing.T) {
	missingCovered := map[string]any{"files": []string{"src/a.txt"}, "toolchain": "go1.27.3"}
	cases := []struct {
		name       string
		spec       string
		acs        []string
		out        p7cReviewOutput
		wantReason []string
	}{
		{
			name: "missing reviewMeta", spec: p7SpecTwoAC, acs: []string{"AC-1", "AC-2"},
			out:        p7cReviewOutput{OutboxJSON: p7cReviewJSON("pass", "无 meta", nil, nil)},
			wantReason: []string{"自动审阅 reviewMeta 无效", "缺少顶层 reviewMeta"},
		},
		{
			name: "empty reviewMeta.files", spec: p7SpecTwoAC, acs: []string{"AC-1", "AC-2"},
			out:        p7cReviewOutput{OutboxJSON: p7cReviewJSON("pass", "空 files", nil, p7cMeta([]string{}, []string{"AC-1", "AC-2"}, "go1.27.3"))},
			wantReason: []string{"reviewMeta.files 为空"},
		},
		{
			name: "missing reviewMeta.coveredAcs", spec: p7SpecTwoAC, acs: []string{"AC-1", "AC-2"},
			out:        p7cReviewOutput{OutboxJSON: p7cReviewJSON("pass", "缺 coveredAcs", nil, missingCovered)},
			wantReason: []string{"reviewMeta.coveredAcs 为空"},
		},
		{
			name: "coveredAcs misses a required AC", spec: p7SpecTwoAC, acs: []string{"AC-1", "AC-2"},
			out:        p7cReviewOutput{OutboxJSON: p7cReviewJSON("pass", "少覆盖", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1"}, "go1.27.3"))},
			wantReason: []string{"未覆盖本分片全部 RequiredAC", "缺少: AC-2"},
		},
		{
			name: "coveredAcs has unknown AC", spec: p7SpecTwoAC, acs: []string{"AC-1", "AC-2"},
			out:        p7cReviewOutput{OutboxJSON: p7cReviewJSON("pass", "未知 AC", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1", "AC-2", "AC-9"}, "go1.27.3"))},
			wantReason: []string{"未要求/未知的 AC", "AC-9"},
		},
		{
			name: "empty toolchain", spec: p7SpecTwoAC, acs: []string{"AC-1", "AC-2"},
			out:        p7cReviewOutput{OutboxJSON: p7cReviewJSON("pass", "空 toolchain", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1", "AC-2"}, "   "))},
			wantReason: []string{"reviewMeta.toolchain 为空"},
		},
		{
			name: "invalid review schema via ReviewRaw without outbox", spec: p7SpecTwoAC, acs: []string{"AC-1", "AC-2"},
			out:        p7cReviewOutput{ReviewRaw: `{"verdict":"maybe","summary":"非法 verdict","issues":[]}`},
			wantReason: []string{"自动审阅 review.json 协议校验失败", "verdict"},
		},
		{
			name: "no review.json produced", spec: p7SpecTwoAC, acs: []string{"AC-1", "AC-2"},
			out:        p7cReviewOutput{},
			wantReason: []string{"自动审阅者未产出 review.json"},
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID := fmt.Sprintf("run-p7c-meta-%d", i)
			roles := p7cRoles([]string{"c1"}, []string{"r1"})
			plan := p7PlanJSON(p7PkgSpec{ID: "WP-1", Goal: "reviewMeta 拒绝用例", Owns: []string{"src/a.txt"}, ACs: tc.acs})
			runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
				return p7AnalystWrite{Spec: tc.spec, Plan: plan}
			}, func(call int, _ StepSpec) p7cReviewOutput {
				if call == 1 {
					return tc.out
				}
				return p7cReviewOutput{}
			})
			fx := startP7PlanDispatchFixture(t, runID, roles, runner)
			pkg, rr := p7cWaitNeedsHuman(t, fx, "invalid meta fails closed needs-human")
			for _, want := range tc.wantReason {
				if !strings.Contains(pkg.Reason, want) {
					t.Fatalf("needs-human reason missing %q: %q", want, pkg.Reason)
				}
			}
			if rr.Reason != pkg.Reason || pkg.AutoBlockedReason != pkg.Reason {
				t.Fatalf("fail needs-human must be consistent run/pkg/autoBlocked: pkg=%q run=%q autoBlocked=%q", pkg.Reason, rr.Reason, pkg.AutoBlockedReason)
			}
			if pkg.ReviewPassed || pkg.ApprovedSHA != "" || pkg.ReviewCandidateSHA != "" ||
				pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" || pkg.PendingManualOnly || pkg.MergeCommit != "" {
				t.Fatalf("invalid meta must never leave pass/pending/candidate/merge evidence: %+v", pkg)
			}
			if pkg.Status != PkgNeedsHuman || pkg.CodeVersion != 1 || pkg.ReworkRounds != 0 {
				t.Fatalf("invalid meta package state mismatch: %+v", pkg)
			}
			reviews := p7cStepsOf(rr, "WP-1", StepKindReview)
			if len(reviews) != 1 || reviews[0].Status != StepDone {
				t.Fatalf("invalid meta must not re-dispatch review: %+v", reviews)
			}
			if reworks := p7cStepsOf(rr, "WP-1", StepKindRework); len(reworks) != 0 {
				t.Fatalf("invalid meta must not dispatch rework: %+v", reworks)
			}
			if calls := runner.snapshotCalls(); len(calls) != 3 {
				t.Fatalf("invalid meta must not launch extra reviewer/writer: calls=%d", len(calls))
			}
			feeds := p7FeedWithPrefix(t, fx.e, runID, "feed-system-needs-human-auto-review-")
			found := false
			for _, m := range feeds {
				if strings.Contains(m.Body, tc.wantReason[0]) {
					found = true
				}
			}
			if !found {
				t.Fatalf("invalid meta must emit auto-review needs-human feed with real reason %q: %+v", tc.wantReason[0], feeds)
			}
			// 旧 review/approval/merge 不得因既有旧候选/HEAD 冒充通过：本地 claim 必须 disabled，无 merge 卡。
			rrCopy := rr
			pkgCopy := *rr.Packages["WP-1"]
			if ok, why := approvalActionClaim(&rrCopy, &pkgCopy, GateProgress{}); ok {
				t.Fatalf("approval must not be enabled after invalid meta: %s", why)
			}
			if ok, why := mergeActionClaim(&rrCopy, &pkgCopy, GateProgress{}); ok {
				t.Fatalf("merge claim must not be enabled after invalid meta: %s", why)
			}
			if _, ok := cardByKind(fx.e.Projection().Cards, CardKindMerge); ok {
				t.Fatal("invalid meta must not produce a merge card")
			}
			for _, c := range fx.e.Projection().Cards {
				for _, a := range c.Actions {
					if a.Enabled && (a.Action == CardActionApprove || a.Action == CardActionMerge) {
						t.Fatalf("invalid meta must not enable approve/merge action in card %+v", c)
					}
				}
			}
		})
	}
}

// TestP7AutoReviewFailureRoundTripsReworkAndNewReview 覆盖 blocker fail 的自动闭环：reviewMeta 合法但 review fail
// + blocker → gated GateBlocked → 既有自动 StepKindRework（同 assignee/worktree/backend session）→ rework 真实新 HEAD →
// CodeVersion++ → 新 review step（ReviewRound=2、ID 不同）→ pass → 第二轮 gate 收齐 1/1 并登记 pending/merge 卡。
func TestP7AutoReviewFailureRoundTripsReworkAndNewReview(t *testing.T) {
	const runID = "run-p7c-rework"
	files := []string{"src/a.txt"}
	failRaw := p7cReviewJSON("fail", "存在 blocker", p7cBlockingIssue(), p7cMeta(files, []string{"AC-1"}, "go1.27.3"))
	passRaw := p7cReviewJSON("pass", "修复后满足 AC-1", nil, p7cMeta(files, []string{"AC-1"}, "go1.27.3"))
	roles := p7cRoles([]string{"c1"}, []string{"r1"})
	plan := p7PlanJSON(p7PkgSpec{ID: "WP-1", Goal: "失败打回再通过", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}})
	runner := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
		return p7AnalystWrite{Spec: p7SpecAC1, Plan: plan}
	}, func(call int, spec StepSpec) p7cReviewOutput {
		switch spec.ReviewRound {
		case 1:
			return p7cReviewOutput{OutboxJSON: failRaw}
		case 2:
			return p7cReviewOutput{OutboxJSON: passRaw}
		default:
			return p7cReviewOutput{OutboxJSON: passRaw}
		}
	})
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	pkg, rr := p7cWaitPkg(t, fx, "blocker fail -> rework -> new pass -> pending", func(ps PackageState, rr RunState) bool {
		return ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed && ps.ReworkRounds == 1 && ps.CodeVersion == 2 && !rr.NeedsHuman
	})
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("successful rework+repass must not leave needs-human: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	reviews := p7cStepsOf(rr, "WP-1", StepKindReview)
	if len(reviews) != 2 {
		t.Fatalf("expected two review steps (round 1 fail, round 2 pass), got %d", len(reviews))
	}
	if reviews[0].ID != "review-WP-1-v1-WP-1-sh1" || reviews[0].ReviewRound != 1 || reviews[0].Status != StepDone {
		t.Fatalf("round1 review step mismatch: %+v", reviews[0].StepSpec)
	}
	if reviews[1].ID != "review-WP-1-v2-WP-1-sh1" || reviews[1].ReviewRound != 2 || reviews[1].Round != 2 || reviews[1].Status != StepDone {
		t.Fatalf("round2 review step mismatch: %+v", reviews[1].StepSpec)
	}
	for _, rs := range reviews {
		if rs.MemberID != "reviewer.r1" || rs.ShardID != "WP-1-sh1" || rs.WorkPackageID != "WP-1" || rs.Cwd != fx.env.wtPath || rs.Worktree != fx.env.wtPath || !rs.ReadOnly || !rs.TargetReview {
			t.Fatalf("review step binding mismatch: %+v", rs.StepSpec)
		}
		if !rs.ActionPlan.WriteKeys.Complete || len(rs.ActionPlan.WriteKeys.Keys) != 0 {
			t.Fatalf("review step write ActionPlan must stay empty: %+v", rs.ActionPlan)
		}
	}
	reworks := p7cStepsOf(rr, "WP-1", StepKindRework)
	if len(reworks) != 1 {
		t.Fatalf("expected exactly one automatic rework step, got %d", len(reworks))
	}
	rw := reworks[0]
	initials := p7cStepsOf(rr, "WP-1", StepKindInitial)
	if len(initials) != 1 {
		t.Fatalf("expected one initial writer step, got %d", len(initials))
	}
	if rw.MemberID != "coder.c1" || rw.RoleID != "coder" || rw.ReadOnly || rw.TargetReview {
		t.Fatalf("rework step member/role flags mismatch: %+v", rw.StepSpec)
	}
	wantReworkScope := scopeIntentID(&initials[0])
	if rw.ScopeIntentID != wantReworkScope {
		t.Fatalf("rework must inherit the initial writer's active scope reservation: got %q want %q", rw.ScopeIntentID, wantReworkScope)
	}
	scopeTomb, scopeOK, scopeErr := fx.e.scopes.Tombstone(rw.ScopeIntentID)
	if scopeErr != nil || !scopeOK {
		t.Fatalf("inherited rework scope tombstone missing: ok=%v err=%v", scopeOK, scopeErr)
	}
	admitKeys := []agent.DomainKey{{Kind: "path", Identity: canonicalRepoIdentity(&rr), Resource: "src/a.txt"}}
	admitKeys = append(admitKeys, outboxDomainKeys(&rr, &rw)...)
	scopeDec := fx.e.scopes.Admit(ScopeRequest{
		IntentID: rw.ScopeIntentID, ScopeRevision: scopeTomb.Revision, Member: string(rw.MemberID), RunID: rr.ID,
		Kind: "tool", ToolName: "write", Plan: rw.ActionPlan, Frozen: ScopePermission{Sandbox: "workspace-write"},
		Write: agent.DomainSet{Complete: true, Keys: admitKeys},
	})
	if !scopeDec.Allowed {
		t.Fatalf("rework write/outbox under inherited scope reservation must be admitted: %+v", scopeDec)
	}
	if rw.Worktree != fx.env.wtPath || rw.Cwd != fx.env.wtPath || rw.BackendSessionID != initials[0].BackendSessionID || rw.BackendSessionID != "backend-coder.c1" {
		t.Fatalf("rework must reuse same assignee/worktree/backend session as initial writer: rw=%+v initial=%+v", rw.StepSpec, initials[0].StepSpec)
	}
	if rw.ReworkAttempt != 1 || rw.Round != 1 || rw.Status != StepDone || rw.WriteState != WriteWritten {
		t.Fatalf("rework attempt/status mismatch: %+v", rw)
	}
	if !rw.ActionPlan.WriteKeys.Complete || len(rw.ActionPlan.WriteKeys.Keys) != 1 || rw.ActionPlan.WriteKeys.Keys[0].Resource != "src/a.txt" {
		t.Fatalf("rework must keep trusted owns write plan: %+v", rw.ActionPlan)
	}
	// 两轮真实提交：base < writer round0 < rework round1；ApprovedSHA/Pending 永远绑定第二轮真实 HEAD。
	commits := strings.Fields(autoGitOK(t, fx.env.wtPath, "rev-list", "HEAD"))
	if len(commits) != 3 || commits[2] != fx.env.base || commits[0] == commits[1] {
		t.Fatalf("expected base + initial commit + rework commit history: %v (base=%s)", commits, fx.env.base)
	}
	cand := commits[0]
	if pkg.ApprovedSHA != cand || pkg.ReviewCandidateSHA != cand || pkg.PendingCandidateSHA != cand || pkg.PendingManualOnly {
		t.Fatalf("round2 durable candidate binding mismatch: cand=%s pkg=%+v", cand, pkg)
	}
	if pkg.PendingDigest == "" || pkg.ReviewMember != "reviewer.r1" || pkg.LastIssues != nil || pkg.RetryableRework || pkg.PendingRework != nil {
		t.Fatalf("round2 pending/review state mismatch: %+v", pkg)
	}
	if pkg.ReworkRounds != 1 || pkg.CodeVersion != 2 || pkg.AutoReview != true {
		t.Fatalf("round counters mismatch: %+v", pkg)
	}
	if got := autoGitOK(t, fx.env.repo, "rev-parse", fx.env.missionRef); got != fx.env.base {
		t.Fatalf("manual pass after rework must not move mission: %s != %s", got, fx.env.base)
	}
	// 第二轮 review 卡 gate 必须真实收齐 1/1；merge 卡 enabled。
	rc, ok := cardByKind(fx.e.Projection().Cards, CardKindReview)
	if !ok || rc.Review == nil || !rc.Review.ReviewPassed || rc.Review.ArtifactSHA != cand || !rc.Review.Gate.Known || !rc.Review.Gate.Complete || !rc.Review.Gate.Approved || len(rc.Review.Gate.Shards) != 1 || rc.Review.Gate.Shards[0].ShardID != "WP-1-sh1" {
		t.Fatalf("round2 review card must show real 1/1 complete approved gate: %+v", rc.Review)
	}
	mc, ok := cardByKind(fx.e.Projection().Cards, CardKindMerge)
	if !ok || mc.Merge == nil || !mc.Merge.Pending || mc.Merge.CandidateSHA != cand {
		t.Fatalf("round2 merge card must bind real new candidate: %+v", mc)
	}
	if a, ok := p7cAction(mc, CardActionMerge); !ok || !a.Enabled || !a.Dangerous {
		t.Fatalf("round2 merge action must be enabled/dangerous: %+v", mc.Actions)
	}
}

// p7cSyntheticSession 构造只供 dispatchAutoReviews 单测使用的最小冻结会话（无 loop）。
func p7cSyntheticSession(id string, roles []agent.FrozenRole) *SessionState {
	sess := &SessionState{
		ID: id, Frozen: true, RulesDigest: "rules-" + id,
		FrozenRules: agent.FrozenRules{ID: "fr-" + id, Roles: roles},
		Roles:       map[string]agent.FrozenRole{}, Bindings: map[string]MemberBinding{},
	}
	for _, r := range roles {
		sess.Roles[string(r.Member)] = r
		sess.Bindings[string(r.Member)] = MemberBinding{
			MemberID: r.Member, AgentID: r.AgentID, Driver: "fixture", Cwd: "shared-wt", Worktree: "shared-wt",
		}
	}
	return sess
}

// p7cSyntheticAutoPkg 构造一个 AwaitingReview 的 AutoReview 包 + 已真实写入的 synthetic writer step。
func p7cSyntheticAutoPkg(st *RunState, id, reviewer string) (*PackageState, *Step) {
	ps := &PackageState{
		ID: id, Goal: "轮转包 " + id, Owns: []string{"src/" + id + ".txt"}, ACs: []string{"AC-1"},
		Assignee: "coder.c1", Status: PkgAwaitingReview, AutoReview: true, Worktree: "shared-wt", CodeVersion: 1,
		ReviewShards: []ReviewShardSpec{{
			ShardID: id + "-sh1", Member: agent.MemberID(reviewer),
			RequiredAC: []string{"AC-1"}, Sandbox: agent.SandboxPolicy("read-only"), RoleID: "reviewer",
		}},
	}
	writer := &Step{
		StepSpec: StepSpec{ID: "step-pkg-" + id + "-1", RunID: st.ID, WorkPackageID: id, MemberID: "coder.c1", RoleID: "coder", Worktree: "shared-wt", Cwd: "shared-wt"},
		Status:   StepDone, WriteState: WriteWritten,
	}
	st.Packages[id] = ps
	st.Steps[writer.ID] = writer
	st.StepOrder = append(st.StepOrder, writer.ID)
	return ps, writer
}

// TestP7AutoReviewRotationAcrossPackages 覆盖多包多 reviewer 轮转/确定性 ID 与按 ReviewRound 去重：
// 两包分别派对应 shard.Member reviewer，ReviewRound=CodeVersion、ID 不同；重复调用 dispatchAutoReviews 不追加 step/queue。
func TestP7AutoReviewRotationAcrossPackages(t *testing.T) {
	const runID = "run-p7c-rotation"
	const sid = "sess-p7c-rotation"
	roles := p7cRoles([]string{"c1"}, []string{"r1", "r2"})
	sess := p7cSyntheticSession(sid, roles)
	e := &Engine{sessions: map[string]*SessionState{sid: sess}}
	st := &RunState{
		ID: runID, SessionID: sid, Cwd: "shared-wt", Repo: "repo", MaxRounds: 3,
		Packages: map[string]*PackageState{}, Steps: map[string]*Step{},
	}
	p1, w1 := p7cSyntheticAutoPkg(st, "WP-1", "reviewer.r1")
	p2, w2 := p7cSyntheticAutoPkg(st, "WP-2", "reviewer.r2")
	e.dispatchAutoReviews(st, p1, w1)
	e.dispatchAutoReviews(st, p2, w2)
	if p1.Status != PkgReviewing || p2.Status != PkgReviewing {
		t.Fatalf("both auto packages should enter reviewing: p1=%s p2=%s", p1.Status, p2.Status)
	}
	r1steps := p7cStepsOf(*st, "WP-1", StepKindReview)
	r2steps := p7cStepsOf(*st, "WP-2", StepKindReview)
	if len(r1steps) != 1 || len(r2steps) != 1 {
		t.Fatalf("each package must get exactly one review step: r1=%d r2=%d", len(r1steps), len(r2steps))
	}
	s1, s2 := r1steps[0], r2steps[0]
	if s1.ID != "review-WP-1-v1-WP-1-sh1" || s2.ID != "review-WP-2-v1-WP-2-sh1" || s1.ID == s2.ID {
		t.Fatalf("review step IDs must be deterministic and distinct: %q vs %q", s1.ID, s2.ID)
	}
	if s1.MemberID != "reviewer.r1" || s2.MemberID != "reviewer.r2" {
		t.Fatalf("reviewer rotation across packages mismatch: %s / %s", s1.MemberID, s2.MemberID)
	}
	if s1.ShardID != "WP-1-sh1" || s2.ShardID != "WP-2-sh1" || s1.ReviewRound != 1 || s2.ReviewRound != 1 {
		t.Fatalf("shard/round binding mismatch: %+v / %+v", s1.StepSpec, s2.StepSpec)
	}
	if s1.Cwd != "shared-wt" || s2.Cwd != "shared-wt" || !s1.ReadOnly || !s2.ReadOnly || !s1.TargetReview || !s2.TargetReview {
		t.Fatalf("review steps must bind shared writer worktree/read-only/targetReview: %+v / %+v", s1.StepSpec, s2.StepSpec)
	}
	if s1.ActionPlan.MemberID != "reviewer.r1" || s2.ActionPlan.MemberID != "reviewer.r2" || !s1.ActionPlan.WriteKeys.Complete || len(s1.ActionPlan.WriteKeys.Keys) != 0 {
		t.Fatalf("review step ActionPlan mismatch: %+v / %+v", s1.ActionPlan, s2.ActionPlan)
	}
	if s1.RoleID != "reviewer" || s2.RoleID != "reviewer" || len(s1.Schema) == 0 || len(s2.Schema) == 0 || s1.OutboxOwns[0] != "outbox/review.json" || s2.OutboxOwns[0] != "outbox/review.json" {
		t.Fatalf("reviewer role prompt/schema/outbox binding mismatch: %+v / %+v", s1.StepSpec, s2.StepSpec)
	}
	if p1.ActiveStepID != s1.ID || p2.ActiveStepID != s2.ID {
		t.Fatalf("package ActiveStepID must point at its review step: p1=%s p2=%s", p1.ActiveStepID, p2.ActiveStepID)
	}
	if len(e.queue) != 2 {
		t.Fatalf("expected two queued review jobs, got %d", len(e.queue))
	}
	// 重复触发（同 CodeVersion 已有 review step，任意状态）→ 不重复派、不改 ActiveStepID/队列。
	queueSeq := e.seq
	e.dispatchAutoReviews(st, p1, w1)
	e.dispatchAutoReviews(st, p2, w2)
	if got := len(p7cStepsOf(*st, "WP-1", StepKindReview)); got != 1 {
		t.Fatalf("re-dispatch must not add WP-1 review steps: %d", got)
	}
	if got := len(p7cStepsOf(*st, "WP-2", StepKindReview)); got != 1 {
		t.Fatalf("re-dispatch must not add WP-2 review steps: %d", got)
	}
	if len(e.queue) != 2 || e.seq != queueSeq || p1.ActiveStepID != s1.ID || p2.ActiveStepID != s2.ID {
		t.Fatalf("re-dispatch must be a no-op: queue=%d seq=%d/%d active=%s/%s", len(e.queue), e.seq, queueSeq, p1.ActiveStepID, p2.ActiveStepID)
	}
}

// TestP7AutoReviewDispatchValidatesShardReviewer 覆盖派发前对每个 shard.Member 的冻结 reviewer 校验：
// 空/不在冻结会话/被禁用/非 reviewer 角色/非只读 reviewer → 整包 needs-human 真实原因、零 review step、不部分派。
func TestP7AutoReviewDispatchValidatesShardReviewer(t *testing.T) {
	cases := []struct {
		name       string
		member     string
		mutate     func(roles []agent.FrozenRole) []agent.FrozenRole
		wantReason []string
	}{
		{name: "empty shard member", member: "", mutate: nil, wantReason: []string{"未绑定审阅成员"}},
		{name: "member not frozen", member: "reviewer.r9", mutate: nil, wantReason: []string{"不在冻结会话中"}},
		{name: "reviewer disabled", member: "reviewer.r1", mutate: func(roles []agent.FrozenRole) []agent.FrozenRole {
			for i := range roles {
				if roles[i].Member == "reviewer.r1" {
					roles[i].Disabled = true
				}
			}
			return roles
		}, wantReason: []string{"被禁用"}},
		{name: "member is read-only analyst not reviewer", member: "analyst.analyst", mutate: nil, wantReason: []string{"不是冻结 reviewer 成员", "analyst"}},
		{name: "reviewer sandbox not read-only", member: "reviewer.r1", mutate: func(roles []agent.FrozenRole) []agent.FrozenRole {
			for i := range roles {
				if roles[i].Member == "reviewer.r1" {
					roles[i].Sandbox = "workspace-write"
				}
			}
			return roles
		}, wantReason: []string{"不是 read-only", "workspace-write"}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID := fmt.Sprintf("run-p7c-badrev-%d", i)
			roles := p7cRoles([]string{"c1"}, []string{"r1"})
			if tc.mutate != nil {
				roles = tc.mutate(roles)
			}
			sess := p7cSyntheticSession("sess-"+runID, roles)
			// 用真实 store/feed 的最小 Engine 承接 fail 的 system feed（无 loop goroutine）。
			e := p7NewRejectAuditEngine(t, runID)
			e.sessions = map[string]*SessionState{sess.ID: sess}
			e.queue = []*queuedJob{{RunID: runID, StepID: "sentinel", Seq: 7}}
			e.seq = 7
			st := &RunState{ID: runID, SessionID: sess.ID, Cwd: "shared-wt", MaxRounds: 3, Packages: map[string]*PackageState{}, Steps: map[string]*Step{}}
			pkg, writer := p7cSyntheticAutoPkg(st, "WP-1", tc.member)
			e.dispatchAutoReviews(st, pkg, writer)
			if pkg.Status != PkgNeedsHuman || !st.NeedsHuman {
				t.Fatalf("invalid shard reviewer must fail closed needs-human: pkg=%s runNeedsHuman=%v", pkg.Status, st.NeedsHuman)
			}
			for _, want := range tc.wantReason {
				if !strings.Contains(pkg.Reason, want) {
					t.Fatalf("invalid shard reviewer reason missing %q: %q", want, pkg.Reason)
				}
			}
			if pkg.AutoBlockedReason != pkg.Reason || st.Reason != pkg.Reason {
				t.Fatalf("fail reason must be consistent pkg/run/autoBlocked: pkg=%q autoBlocked=%q run=%q", pkg.Reason, pkg.AutoBlockedReason, st.Reason)
			}
			if pq := p7cStepsOf(*st, "WP-1", StepKindReview); len(pq) != 0 {
				t.Fatalf("invalid shard reviewer must not create review steps: %+v", pq)
			}
			if len(e.queue) != 1 || e.queue[0].StepID != "sentinel" || e.seq != 7 {
				t.Fatalf("invalid shard reviewer must not enqueue: queue=%+v seq=%d", e.queue, e.seq)
			}
			if pkg.ReviewPassed || pkg.ApprovedSHA != "" || pkg.PendingDigest != "" || pkg.ReviewCandidateSHA != "" {
				t.Fatalf("invalid shard reviewer must not forge pass/pending: %+v", pkg)
			}
			feeds := p7FeedWithPrefix(t, e, runID, "feed-system-needs-human-auto-review-")
			if len(feeds) == 0 || !strings.Contains(feeds[0].Body, tc.wantReason[0]) {
				t.Fatalf("expected auto-review needs-human feed with real reason: %+v", feeds)
			}
		})
	}
}

// TestP7AutoReviewLegacyPackagesUnchanged 守门旧 AutoReview=false 包：writer 完成后仍 PkgAwaitingReview、无自动
// review step、无 plan 事件/feed；手工 CmdSubmitReview（legacy 无 shard 与手工 gated 有 shard）照旧工作。
func TestP7AutoReviewLegacyPackagesUnchanged(t *testing.T) {
	t.Run("AutoReview=false with shards stays AwaitingReview until manual gated submit", func(t *testing.T) {
		runID := "run-p7c-legacy-gated"
		env := newAutoMergeEnv(t, runID, nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		specs := autoShardSpecs("WP-1", "reviewer.main", 1, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "旧 gated 包", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		pkg := autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		if pkg.AutoReview {
			t.Fatalf("legacy CmdSubmitPackages package must keep AutoReview=false: %+v", pkg)
		}
		rr := p7Run(e, runID)
		if reviews := p7cStepsOf(rr, "WP-1", StepKindReview); len(reviews) != 0 {
			t.Fatalf("AutoReview=false package must not auto-dispatch review steps: %+v", reviews)
		}
		for _, id := range rr.StepOrder {
			if s := rr.Steps[id]; s != nil && s.Kind == StepKindReview {
				t.Fatalf("legacy AutoReview=false package must have no review step: %+v", s.StepSpec)
			}
		}
		if len(rr.Packages) != 1 || pkg.Status != PkgAwaitingReview || len(pkg.ReviewShards) != 1 {
			t.Fatalf("legacy sharded package state mismatch before manual review: %+v", pkg)
		}
		if got := p7RunEvents(t, e, runID, "plan.dispatched"); len(got) != 0 {
			t.Fatalf("legacy package must not emit plan.dispatched: %+v", got)
		}
		if got := p7FeedWithPrefix(t, e, runID, "feed-system-needs-human-auto-review-"); len(got) != 0 {
			t.Fatalf("legacy package must not emit auto-review needs-human feed: %+v", got)
		}
		// 手工 gated 提交旧路径仍工作：通过真实 reviewer.main 提交唯一 shard → PkgPassed/pending；不由自动路径代填。
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		res := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "p7c-legacy-gated-submit")
		if !res.Accepted || res.Status != PkgPassed {
			t.Fatalf("legacy manual gated submit should pass to pending: %+v", res)
		}
		pkg = pkgFromProj(e.Projection(), runID, "WP-1")
		if pkg.AutoReview || !pkg.ReviewPassed || pkg.PendingDigest == "" || pkg.PendingCandidateSHA != cand || pkg.PendingManualOnly {
			t.Fatalf("legacy manual gated pass fields mismatch: %+v", pkg)
		}
		if reviews := p7cStepsOf(p7Run(e, runID), "WP-1", StepKindReview); len(reviews) != 0 {
			t.Fatalf("legacy manual gated submit must not invent review steps: %+v", reviews)
		}
	})

	t.Run("AutoReview=false without shards keeps legacy single-review pass", func(t *testing.T) {
		runID := "run-p7c-legacy-noshard"
		env := newAutoMergeEnv(t, runID, nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		autoSubmitPackages(t, e, runID, nil,
			agent.WorkPackage{ID: "WP-1", Goal: "旧无 shard 包", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		pkg := autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		if pkg.AutoReview || len(pkg.ReviewShards) != 0 || len(p7cStepsOf(p7Run(e, runID), "WP-1", StepKindReview)) != 0 {
			t.Fatalf("legacy package without AutoReview/shards mismatch: %+v", pkg)
		}
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		res := autoSubmitLegacyReview(t, e, runID, "WP-1", "reviewer.main", cand, "p7c-legacy-noshard-review")
		if !res.Accepted || res.Status != PkgPassed {
			t.Fatalf("legacy single review should pass: %+v", res)
		}
		pkg = pkgFromProj(e.Projection(), runID, "WP-1")
		if pkg.AutoReview || !pkg.ReviewPassed || pkg.PendingDigest != "" || pkg.ReviewCandidateSHA != "" {
			t.Fatalf("legacy no-shard pass must stay legacy (no pending, no review candidate): %+v", pkg)
		}
	})
}

// TestP7AutoReviewShardMetaMapsRealSpecSpans 覆盖 reviewMeta → ShardMeta 的纯映射：Coverage 使用权威 spec
// IndexSpecACs 的真实 span 行号/原文摘要；RequiredAC 由配置强制；files/toolchain 原样映射；Dependencies/
// RequiredDomains 为显式非 nil 空数组；未知/未覆盖 AC 与缺失 files/toolchain 都拒绝（不代填）。
func TestP7AutoReviewShardMetaMapsRealSpecSpans(t *testing.T) {
	specBytes := []byte(p7SpecTwoAC)
	spans, err := verdict.IndexSpecACs(specBytes)
	if err != nil || len(spans) != 2 {
		t.Fatalf("index spec ACs: spans=%d err=%v", len(spans), err)
	}
	shard := ReviewShardSpec{ShardID: "WP-1-sh1", Member: "reviewer.r1", RequiredAC: []string{"AC-1", "AC-2"}, Sandbox: "read-only"}
	rm := &autoReviewMeta{Files: []string{"src/a.txt", "src/b.txt"}, CoveredACs: []string{"AC-2", "AC-1"}, Toolchain: "go1.27.3"}
	meta, err := buildAutoReviewShardMeta(rm, shard, specBytes)
	if err != nil {
		t.Fatalf("build auto shard meta: %v", err)
	}
	if strings.Join(meta.RequiredAC, ",") != "AC-1,AC-2" || strings.Join(meta.RequiredFiles, ",") != "src/a.txt,src/b.txt" ||
		strings.Join(meta.OwnedExact, ",") != "src/a.txt,src/b.txt" || meta.Toolchain != "go1.27.3" || meta.Source != "review" {
		t.Fatalf("objective meta mapping mismatch: %+v", meta)
	}
	if meta.Dependencies == nil || meta.RequiredDomains == nil || len(meta.Dependencies) != 0 || len(meta.RequiredDomains) != 0 {
		t.Fatalf("Dependencies/RequiredDomains must be explicit non-nil empty slices: deps=%#v domains=%#v", meta.Dependencies, meta.RequiredDomains)
	}
	if len(meta.Covered) != 2 {
		t.Fatalf("expected coverage for both covered ACs, got %+v", meta.Covered)
	}
	byAC := map[string]Coverage{}
	for _, c := range meta.Covered {
		byAC[c.AC] = c
	}
	for _, ac := range []string{"AC-1", "AC-2"} {
		var span verdict.ACSpan
		for _, sp := range spans {
			if sp.ID == ac {
				span = sp
			}
		}
		c := byAC[ac]
		wantRef := fmt.Sprintf("spec.md:%d-%d", span.StartLine, span.EndLine)
		wantDigest := storeDigestForP7cTest(span.Raw)
		if c.SourceRef != wantRef || c.SpanDigest != wantDigest || !c.Complete {
			t.Fatalf("coverage %s must map real spec span: want ref=%s digest=%s got %+v", ac, wantRef, wantDigest, c)
		}
		if !strings.Contains(string(span.Raw), "### "+ac) {
			t.Fatalf("test setup: span raw for %s should include its heading: %q", ac, string(span.Raw))
		}
	}
	// 少覆盖/未知 AC/缺 spec AC 都返回真实错误。
	if _, err := buildAutoReviewShardMeta(&autoReviewMeta{Files: []string{"src/a.txt"}, CoveredACs: []string{"AC-1"}, Toolchain: "go1.27.3"}, shard, specBytes); err == nil || !strings.Contains(err.Error(), "缺少: AC-2") {
		t.Fatalf("missing coverage must reject with missing AC: %v", err)
	}
	if _, err := buildAutoReviewShardMeta(&autoReviewMeta{Files: []string{"src/a.txt"}, CoveredACs: []string{"AC-1", "AC-2", "AC-9"}, Toolchain: "go1.27.3"}, shard, specBytes); err == nil || !strings.Contains(err.Error(), "AC-9") {
		t.Fatalf("unknown covered AC must reject: %v", err)
	}
	if _, err := buildAutoReviewShardMeta(&autoReviewMeta{Files: []string{"src/a.txt"}, CoveredACs: []string{"AC-1"}, Toolchain: "go1.27.3"}, ReviewShardSpec{ShardID: "s", RequiredAC: []string{"AC-3"}}, []byte(p7SpecTwoAC)); err == nil || !strings.Contains(err.Error(), "缺少本分片必审 AC") {
		t.Fatalf("required AC absent from spec must reject: %v", err)
	}
}

// storeDigestForP7cTest 避免测试直接依赖 store.DigestBytes 的输出细节时犯拼写错误；语义等同 sha256 hex。
func storeDigestForP7cTest(b []byte) string {
	return store.DigestBytes(b)
}

// TestP7AutoReviewStaleRoundNeverSubmits 覆盖：AutoReview 包的 review step 轮次与当前 CodeVersion 不符时，
// 即使 raw 是合法 pass + reviewMeta 也必须 fail-closed needs-human，绝不能把旧轮审阅归约成当前候选 pass。
func TestP7AutoReviewStaleRoundNeverSubmits(t *testing.T) {
	const runID = "run-p7c-stale-round"
	e := p7NewRejectAuditEngine(t, runID)
	pkg := &PackageState{
		ID: "WP-1", Assignee: "coder.c1", Status: PkgReviewing, AutoReview: true, CodeVersion: 2,
		ReviewShards: []ReviewShardSpec{{ShardID: "WP-1-sh1", Member: "reviewer.r1", RequiredAC: []string{"AC-1"}, Sandbox: "read-only"}},
	}
	st := &RunState{ID: runID, SessionID: "sess-stale", Packages: map[string]*PackageState{pkg.ID: pkg}, Steps: map[string]*Step{}}
	step := &Step{
		StepSpec: StepSpec{
			ID: "review-WP-1-v1-WP-1-sh1", WorkPackageID: "WP-1", Kind: StepKindReview,
			MemberID: "reviewer.r1", ShardID: "WP-1-sh1", ReviewRound: 1, ReadOnly: true,
		},
		Status: StepDone,
	}
	raw := []byte(p7cReviewJSON("pass", "stale round pass", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1"}, "go1.27.3")))
	e.submitAutoShardReview(st, pkg, step, raw)
	if pkg.Status != PkgNeedsHuman || !st.NeedsHuman || !strings.Contains(pkg.Reason, "轮次不匹配") {
		t.Fatalf("stale review round must fail closed: pkgStatus=%s pkgReason=%q runNeedsHuman=%v runReason=%q",
			pkg.Status, pkg.Reason, st.NeedsHuman, st.Reason)
	}
	if pkg.ReviewPassed || pkg.ApprovedSHA != "" || pkg.ReviewCandidateSHA != "" || pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" {
		t.Fatalf("stale review round must not register pass/pending: %+v", pkg)
	}
	if st.Reason != pkg.Reason || pkg.AutoBlockedReason != pkg.Reason {
		t.Fatalf("stale review fail must record consistent real cause: runReason=%q pkgReason=%q autoBlocked=%q", st.Reason, pkg.Reason, pkg.AutoBlockedReason)
	}
}

// TestP7AutoReviewFailurePreservesUnrelatedRunNeedsHuman 覆盖多包场景：自动审阅 fail-closed 只拥有本包原因，
// 不覆盖其它包/无关的 run 级 needs-human；当 run 级原因正是本包此前原因时才替换为本次真实原因。
func TestP7AutoReviewFailurePreservesUnrelatedRunNeedsHuman(t *testing.T) {
	const runID = "run-p7c-reason-owner"
	e := p7NewRejectAuditEngine(t, runID)
	st := &RunState{
		ID: runID, SessionID: "sess-owner", NeedsHuman: true, Reason: "其它包的真实阻断原因",
		Packages: map[string]*PackageState{}, Steps: map[string]*Step{},
	}
	pkg := &PackageState{
		ID: "WP-1", Assignee: "coder.c1", Status: PkgAwaitingReview, Reason: "执行完成，等待审查",
		AutoReview: true, CodeVersion: 1,
		ReviewShards: []ReviewShardSpec{{ShardID: "WP-1-sh1", Member: "reviewer.r1", RequiredAC: []string{"AC-1"}, Sandbox: "read-only"}},
	}
	st.Packages[pkg.ID] = pkg
	first := "自动审阅未派发：写者写入未证实(WriteState=none)"
	e.failAutoReview(st, pkg, first)
	if pkg.Status != PkgNeedsHuman || pkg.Reason != first || pkg.AutoBlockedReason != first || !st.NeedsHuman {
		t.Fatalf("package failure must record its own real cause: pkg=%+v runNeedsHuman=%v", pkg, st.NeedsHuman)
	}
	if st.Reason != "其它包的真实阻断原因" {
		t.Fatalf("unrelated run-level needs-human reason must be preserved, got %q", st.Reason)
	}
	// 本包原因成为 run 级原因（例如其它包已恢复）后，本包新的失败原因可以替换它。
	st.Reason = pkg.AutoBlockedReason
	second := "自动审阅未派发：写者写入未证实(WriteState=unknown)"
	e.failAutoReview(st, pkg, second)
	if st.Reason != second || pkg.Reason != second || pkg.AutoBlockedReason != second {
		t.Fatalf("package-owned run reason must be replaced by newer real cause: run=%q pkg=%+v", st.Reason, pkg)
	}
}

const (
	// p7cSpecNextAC1 是派发后 analyst 续步写的新 spec：AC-1 正文/行号变化，但 root 权威 spec 不变。
	p7cSpecNextAC1 = "# 规格 v2\n\n## 验收标准\n\n### AC-1 A 功能（新版口径）\n- src/a.txt 存在并满足新版说明\n- 新版第二行判定\n"
	// p7cSpecDropAC1 是派发后 analyst 续步写的另一版 spec：去掉 AC-1（root 仍含 AC-1）。
	p7cSpecDropAC1 = "# 规格 v2\n\n## 验收标准\n\n### AC-2 B 功能\n- 新规格不再包含 AC-1\n"
	// p7cSpecChangeNote 是 I-1a 中 analyst 只读续步写自己 outbox 的 spec 内容（与初始不同字节）。
	p7cSpecChangeNote = "# 规格\n\n## 验收标准\n\n### AC-1 A 功能\n- src/a.txt 存在\n- 续步补充说明（不进入权威 handoff）\n"
)

// p7cSinglePkgPlanJSON 与 p7cStartSingle 相同的单包计划（WP-1/ACs），供需要自定义 analyst 续步的测试共用。
func p7cSinglePkgPlanJSON(acs []string) string {
	return p7PlanJSON(p7PkgSpec{ID: "WP-1", Goal: "P7c 自动审阅包", Owns: []string{"src/a.txt"}, ACs: acs})
}

// p7cStartSingleCustom 与 p7cStartSingle 同构，但允许 analyst 回调在后续调用（如 CmdSubmitStep 续步）写新 artifact。
func p7cStartSingleCustom(t *testing.T, runID, spec string, acs []string, analyst func(call int, spec StepSpec) p7AnalystWrite, review func(call int, spec StepSpec) p7cReviewOutput) *p7Fixture {
	t.Helper()
	roles := p7cRoles([]string{"c1"}, []string{"r1"})
	plan := p7cSinglePkgPlanJSON(acs)
	runner := p7cRunner(func(call int, s StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: spec, Plan: plan}
		}
		if analyst != nil {
			return analyst(call, s)
		}
		return p7AnalystWrite{}
	}, review)
	return startP7PlanDispatchFixture(t, runID, roles, runner)
}

// p7cSubmitAnalystContinueCmd 通过 Engine 公共 CmdSubmitStep 提交 analyst 只读续步（不等待其启动/完成）。
// worktree 显式指定该续步的工作目录：P7d 每成员 worktree 下 analyst 续步若需与候选 review 同 worktree 互斥
// （或复现/验证该 worktree 内的 outbox 变化）必须显式指定候选成员 worktree，而不是成员冻结的 init worktree。
func p7cSubmitAnalystContinueCmd(t *testing.T, e *Engine, runID, stepID, prompt, worktree string) CommandResult {
	t.Helper()
	res, err := e.Submit(Command{
		ID: "p7c-cmd-" + stepID, RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: stepID, MemberID: "analyst.analyst",
			Cwd: worktree, Worktree: worktree, Kind: StepKindContinue, Prompt: prompt, ReadOnly: true,
			ActionPlan: agent.ActionPlan{ID: "ap-" + stepID, MemberID: "analyst.analyst", WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"}},
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("submit analyst continue %s failed: res=%+v err=%v", stepID, res, err)
	}
	return res
}

// p7cSubmitAnalystContinue 提交并等待 analyst 只读续步完成。
func p7cSubmitAnalystContinue(t *testing.T, e *Engine, runID, stepID, prompt, worktree string) Step {
	t.Helper()
	p7cSubmitAnalystContinueCmd(t, e, runID, stepID, prompt, worktree)
	st := p7WaitStepTerminal(t, e, runID, stepID)
	if st.Status != StepDone {
		t.Fatalf("analyst continue %s should complete done: %+v", stepID, st.StepSpec)
	}
	return st
}

// p7cManualReworkRound 走真实 manual.rework 人工打回：从已登记 pending 的通过候选受理、等待原会话续改
// （StepKindResume）真实完成并产生新候选提交；返回续改步骤与新 HEAD。
func p7cManualReworkRound(t *testing.T, fx *p7Fixture, cand, cmdID string) (Step, string) {
	t.Helper()
	res, err := manualReworkCmd(fx.e, cmdID, fx.runID, "WP-1", cand, "人工打回：进入下一轮审阅", nil)
	if err != nil || !res.Accepted {
		t.Fatalf("manual rework %s failed: res=%+v err=%v", cmdID, res, err)
	}
	var resume Step
	waitCond(t, 60*time.Second, "manual rework resume done", func() bool {
		rr := p7Run(fx.e, fx.runID)
		steps := manualReworkSteps(rr, "WP-1", StepKindResume)
		if len(steps) != 1 {
			return false
		}
		resume = steps[0]
		return resume.Status == StepDone
	})
	if resume.Status != StepDone {
		t.Fatalf("manual resume should complete done: %+v", resume.StepSpec)
	}
	head := autoGitOK(t, fx.env.wtPath, "rev-parse", "HEAD")
	if head == cand {
		t.Fatalf("manual resume must produce a new candidate commit: unchanged %s", head)
	}
	return resume, head
}

// p7cGateFragments 在 Engine loop 内读取当前包的 ReviewGate 裁定分片，供断言真实 Coverage SpanDigest/SourceRef。
func p7cGateFragments(t *testing.T, e *Engine, runID, pkgID, cmdID string) []ReviewFragment {
	t.Helper()
	kind := "test.p7c.inspect-gate-" + cmdID
	e.RegisterCommandHandler(kind, func(e *Engine, _ Command) (CommandResult, error) {
		gs := e.reviewGates[reviewGateKey(runID, pkgID)]
		if gs == nil || gs.gate == nil {
			return CommandResult{Accepted: false, RunID: runID, Reason: "review gate missing"}, nil
		}
		return CommandResult{Accepted: true, RunID: runID, Data: mustJSON(gs.gate.Decision().Fragments)}, nil
	})
	res, err := e.Submit(Command{ID: "p7c-inspect-" + cmdID, RunID: runID, Kind: kind, Payload: mustJSON(map[string]string{"runId": runID})})
	if err != nil || !res.Accepted {
		t.Fatalf("inspect review gate failed: res=%+v err=%v", res, err)
	}
	var frags []ReviewFragment
	if err := json.Unmarshal(res.Data, &frags); err != nil {
		t.Fatalf("decode review gate fragments: %v (data=%s)", err, string(res.Data))
	}
	return frags
}

// p7cQuarantinedReviewBytes 返回 runDir/outbox-quarantine 下所有被隔离的旧 outbox 文件字节（不存在则空）。
func p7cQuarantinedReviewBytes(t *testing.T, e *Engine, runID string) [][]byte {
	t.Helper()
	root := filepath.Join(e.st.RunDir(runID), "outbox-quarantine")
	var out [][]byte
	err := filepath.Walk(root, func(path string, info os.FileInfo, werr error) error {
		if werr != nil {
			if os.IsNotExist(werr) {
				return nil
			}
			return werr
		}
		if info.IsDir() {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		out = append(out, b)
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("walk quarantine dir: %v", err)
	}
	return out
}

func p7cContainsBytes(list [][]byte, want []byte) bool {
	for _, b := range list {
		if string(b) == string(want) {
			return true
		}
	}
	return false
}

// TestP7AutoReviewMutuallyExcludesConcurrentAnalystContinue 覆盖 I-1a：review 在飞时经 Engine 公共
// CmdSubmitStep 提交合法 analyst 只读续步（只写自己 outbox spec.md），续步必须保持 Queued 直到 review Done；
// review 不因 foreign-outbox 误归因 needs-human、不锁 reviewer，最终 pass+pending 正确。
func TestP7AutoReviewMutuallyExcludesConcurrentAnalystContinue(t *testing.T) {
	const runID = "run-p7c-i1-analyst"
	plan := p7cSinglePkgPlanJSON([]string{"AC-1"})
	passRaw := p7cReviewJSON("pass", "满足 root AC-1", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1"}, "go1.27.3"))
	reviewStarted := make(chan struct{})
	releaseReview := make(chan struct{})
	var reviewOnce sync.Once
	reviewFn := func(call int, _ StepSpec) p7cReviewOutput {
		if call == 1 {
			reviewOnce.Do(func() { close(reviewStarted) })
			<-releaseReview
		}
		return p7cReviewOutput{OutboxJSON: passRaw}
	}
	analystFn := func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecAC1, Plan: plan}
		}
		// 后续 analyst 续步只在完成时改写自己 outbox 的 spec.md；若与 review 并发会被 foreignBefore 误归因。
		return p7AnalystWrite{Spec: p7cSpecChangeNote}
	}
	base := p7cRunner(analystFn, reviewFn)
	wrapped := &scriptedRunner{}
	var mu sync.Mutex
	inFlight, maxInFlight := 0, 0
	startedByStep := map[string]int{}
	wrapped.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		startedByStep[spec.ID]++
		mu.Unlock()
		defer func() {
			mu.Lock()
			inFlight--
			mu.Unlock()
		}()
		return base.fn(call, spec, emit)
	}
	roles := p7cRoles([]string{"c1"}, []string{"r1"})
	fx := startP7PlanDispatchFixture(t, runID, roles, wrapped)
	select {
	case <-reviewStarted:
	case <-time.After(60 * time.Second):
		t.Fatal("review step did not start")
	}
	waitCond(t, 30*time.Second, "review step visible running while blocked", func() bool {
		rs := p7Run(fx.e, runID).Steps["review-WP-1-v1-WP-1-sh1"]
		return rs != nil && rs.Status == StepRunning
	})
	const contStepID = "p7c-i1-analyst-continue"
	p7cSubmitAnalystContinueCmd(t, fx.e, runID, contStepID, "只读续步：更新自己的 spec 说明", fx.env.wtPath)
	rrQueued := p7Run(fx.e, runID)
	cont := rrQueued.Steps[contStepID]
	if cont == nil || cont.Status != StepQueued {
		t.Fatalf("analyst read-only continue must stay queued while review in flight (not concurrent): %+v", cont)
	}
	if !strings.Contains(cont.Reason, "互斥") {
		t.Fatalf("queued analyst continue should record the real review-worktree mutex reason, got %q", cont.Reason)
	}
	mu.Lock()
	startedBeforeRelease := startedByStep[contStepID]
	mu.Unlock()
	if startedBeforeRelease != 0 {
		t.Fatalf("analyst continue must not start while review in flight: starts=%d", startedBeforeRelease)
	}
	close(releaseReview)
	p7cWaitPkg(t, fx, "review pass pending after release", func(ps PackageState, rr RunState) bool {
		return ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed
	})
	contDone := p7WaitStepTerminal(t, fx.e, runID, contStepID)
	if contDone.Status != StepDone {
		t.Fatalf("analyst continue should complete after review done: %+v", contDone.StepSpec)
	}
	rr := p7Run(fx.e, runID)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("valid review + later analyst continue must not leave needs-human: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	pkg := rr.Packages["WP-1"]
	cand := autoGitOK(t, fx.env.wtPath, "rev-parse", "HEAD")
	if pkg == nil || pkg.Status != PkgPassed || !pkg.ReviewPassed || pkg.PendingDigest == "" || pkg.PendingCandidateSHA != cand || pkg.ReviewCandidateSHA != cand || pkg.ApprovedSHA != cand {
		t.Fatalf("review pass/pending must be real and bound to candidate %s: %+v", cand, pkg)
	}
	rs := rr.Steps["review-WP-1-v1-WP-1-sh1"]
	if rs == nil || rs.Status != StepDone {
		t.Fatalf("review step must end done without needs-human: %+v", rs)
	}
	sess := fx.e.Projection().Sessions[fx.sid]
	if b, ok := sess.Bindings["reviewer.r1"]; !ok || b.Locked {
		t.Fatalf("reviewer.r1 must not be locked after valid review: ok=%v binding=%+v", ok, b)
	}
	mu.Lock()
	gotMax, contStarts := maxInFlight, startedByStep[contStepID]
	mu.Unlock()
	if gotMax != 1 || contStarts != 1 {
		t.Fatalf("same-worktree steps must not run concurrently: maxInFlight=%d analystStarts=%d", gotMax, contStarts)
	}
	if evs := p7RunEvents(t, fx.e, runID, "outbox.rejected"); len(evs) != 0 {
		t.Fatalf("no foreign-outbox misattribution should occur: %+v", evs)
	}
	if feeds := p7FeedWithPrefix(t, fx.e, runID, "feed-system-needs-human-auto-review-"); len(feeds) != 0 {
		t.Fatalf("review must not emit auto-review needs-human feed: %+v", feeds)
	}
}

// TestP7AutoReviewMultiShardReviewsRunSerially 覆盖 I-1b：同 worktree 多 shard AutoReview review 必须串行，
// 第一片通过但未收齐时包保持 Reviewing（不假 passed/pending），第二片完成后真实 gated pass 登记 pending。
func TestP7AutoReviewMultiShardReviewsRunSerially(t *testing.T) {
	const runID = "run-p7c-i1-multishard"
	roles := p7cRoles([]string{"c1"}, []string{"r1", "r2"})
	plan := p7cSinglePkgPlanJSON([]string{"AC-1"})
	writerStarted := make(chan struct{})
	releaseWriter := make(chan struct{})
	var writerOnce sync.Once
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	releaseSecond := make(chan struct{})
	var firstOnce, secondOnce sync.Once
	var reviewMu sync.Mutex
	reviewInFlight, reviewMax := 0, 0
	reviewFn := func(call int, spec StepSpec) p7cReviewOutput {
		reviewMu.Lock()
		reviewInFlight++
		if reviewInFlight > reviewMax {
			reviewMax = reviewInFlight
		}
		reviewMu.Unlock()
		defer func() {
			reviewMu.Lock()
			reviewInFlight--
			reviewMu.Unlock()
		}()
		switch call {
		case 1:
			firstOnce.Do(func() { close(firstStarted) })
			<-releaseFirst
		case 2:
			secondOnce.Do(func() { close(secondStarted) })
			<-releaseSecond
		}
		return p7cReviewOutput{OutboxJSON: p7cReviewJSON("pass", "multi shard pass "+spec.ShardID, nil,
			p7cMeta([]string{"src/a.txt"}, []string{"AC-1"}, "go1.27.3"))}
	}
	base := p7cRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecAC1, Plan: plan}
		}
		return p7AnalystWrite{}
	}, reviewFn)
	wrapped := &scriptedRunner{}
	wrapped.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.WorkPackageID == "WP-1" && !spec.ReadOnly && spec.Kind == StepKindInitial {
			writerOnce.Do(func() { close(writerStarted) })
			<-releaseWriter
		}
		return base.fn(call, spec, emit)
	}
	fx := startP7PlanDispatchFixture(t, runID, roles, wrapped)
	select {
	case <-writerStarted:
	case <-time.After(60 * time.Second):
		t.Fatal("writer did not start")
	}
	// 在写者完成前（因此 dispatchAutoReviews 尚未运行）为同包追加第二个只读 shard（不同 reviewer）。
	fx.e.RegisterCommandHandler("test.p7c.add-second-shard", func(e *Engine, _ Command) (CommandResult, error) {
		st := e.runs[runID]
		pkg := st.Packages["WP-1"]
		if pkg == nil {
			return CommandResult{Accepted: false, RunID: runID, Reason: "WP-1 missing"}, nil
		}
		pkg.ReviewShards = append(pkg.ReviewShards, ReviewShardSpec{
			ShardID: "WP-1-sh2", Member: "reviewer.r2", RequiredAC: []string{"AC-1"}, Sandbox: agent.SandboxPolicy("read-only"),
		})
		return CommandResult{Accepted: true, RunID: runID}, nil
	})
	addRes, addErr := fx.e.Submit(Command{
		ID: "p7c-add-second-shard-" + runID, RunID: runID, Kind: "test.p7c.add-second-shard",
		Payload: mustJSON(map[string]string{"runId": runID}),
	})
	if addErr != nil || !addRes.Accepted {
		t.Fatalf("append second shard failed: res=%+v err=%v", addRes, addErr)
	}
	if got := len(p7Run(fx.e, runID).Packages["WP-1"].ReviewShards); got != 2 {
		t.Fatalf("precondition: package must have 2 shards before writer completes, got %d", got)
	}
	close(releaseWriter)
	select {
	case <-firstStarted:
	case <-time.After(60 * time.Second):
		t.Fatal("first review did not start")
	}
	waitCond(t, 30*time.Second, "one shard review running and the other queued", func() bool {
		rr := p7Run(fx.e, runID)
		rv1, rv2 := rr.Steps["review-WP-1-v1-WP-1-sh1"], rr.Steps["review-WP-1-v1-WP-1-sh2"]
		if rv1 == nil || rv2 == nil {
			return false
		}
		running, queued := 0, 0
		for _, s := range []*Step{rv1, rv2} {
			switch s.Status {
			case StepRunning:
				running++
			case StepQueued:
				queued++
			}
		}
		return running == 1 && queued == 1
	})
	rr := p7Run(fx.e, runID)
	rv1, rv2 := rr.Steps["review-WP-1-v1-WP-1-sh1"], rr.Steps["review-WP-1-v1-WP-1-sh2"]
	if rv1 == nil || rv2 == nil {
		t.Fatalf("both shard review steps must exist: %v", rr.StepOrder)
	}
	running, queued := 0, 0
	var queuedStep *Step
	for _, s := range []*Step{rv1, rv2} {
		switch s.Status {
		case StepRunning:
			running++
		case StepQueued:
			queued++
			queuedStep = s
		default:
			t.Fatalf("unexpected shard review status: %s %+v", s.ID, s.StepSpec)
		}
	}
	if running != 1 || queued != 1 {
		t.Fatalf("exactly one review shard may be in flight in the candidate worktree: running=%d queued=%d", running, queued)
	}
	if queuedStep == nil || !strings.Contains(queuedStep.Reason, "互斥") {
		t.Fatalf("queued second shard must carry the real worktree mutex reason: %+v", queuedStep)
	}
	close(releaseFirst)
	select {
	case <-secondStarted:
	case <-time.After(60 * time.Second):
		t.Fatal("second review shard did not start after first completed")
	}
	waitCond(t, 30*time.Second, "first shard done, package Reviewing while second runs", func() bool {
		mid := p7Run(fx.e, runID)
		midPkg := mid.Packages["WP-1"]
		s1 := mid.Steps["review-WP-1-v1-WP-1-sh1"]
		s2 := mid.Steps["review-WP-1-v1-WP-1-sh2"]
		return midPkg != nil && midPkg.Status == PkgReviewing &&
			s1 != nil && s1.Status == StepDone && s2 != nil && s2.Status == StepRunning
	})
	// 第一片已 pass 但 gate 未收齐：必须保持 Reviewing，不得假 passed/pending/needs-human。
	mid := p7Run(fx.e, runID)
	midPkg := mid.Packages["WP-1"]
	if midPkg == nil || midPkg.Status != PkgReviewing || midPkg.ReviewPassed || midPkg.PendingDigest != "" || midPkg.PendingCandidateSHA != "" || mid.NeedsHuman {
		t.Fatalf("after first of two shards package must stay Reviewing without pass/pending: pkg=%+v runNeedsHuman=%v reason=%q", midPkg, mid.NeedsHuman, mid.Reason)
	}
	if s1 := mid.Steps["review-WP-1-v1-WP-1-sh1"]; s1 == nil || s1.Status != StepDone {
		t.Fatalf("first shard review should be done while second runs: %+v", s1)
	}
	if s2 := mid.Steps["review-WP-1-v1-WP-1-sh2"]; s2 == nil || s2.Status != StepRunning {
		t.Fatalf("second shard review should be running: %+v", s2)
	}
	close(releaseSecond)
	pkg, fin := p7cWaitPkg(t, fx, "second shard pass registers pending", func(ps PackageState, rr RunState) bool {
		return ps.Status == PkgPassed && ps.PendingDigest != "" && ps.PendingCandidateSHA != "" && ps.ReviewPassed
	})
	if fin.NeedsHuman || fin.Reason != "" {
		t.Fatalf("two valid shard reviews must not leave needs-human: %q", fin.Reason)
	}
	cand := autoGitOK(t, fx.env.wtPath, "rev-parse", "HEAD")
	if pkg.PendingCandidateSHA != cand || pkg.ReviewCandidateSHA != cand || pkg.ApprovedSHA != cand || pkg.CodeVersion != 1 {
		t.Fatalf("final multi-shard pass must bind candidate %s at round 1: %+v", cand, pkg)
	}
	reviewMu.Lock()
	gotMax := reviewMax
	reviewMu.Unlock()
	if gotMax != 1 {
		t.Fatalf("multi-shard reviews in same worktree overlapped: maxConcurrentReviews=%d", gotMax)
	}
	frags := p7cGateFragments(t, fx.e, runID, "WP-1", "i1-multishard")
	if len(frags) != 2 {
		t.Fatalf("gate should collect both shard fragments for pass: %d", len(frags))
	}
	seen := map[string]bool{}
	for _, f := range frags {
		if !seen[f.ShardID] {
			seen[f.ShardID] = true
		}
		if f.Source != "review" || len(f.Covered) != 1 || f.Covered[0].AC != "AC-1" || f.Covered[0].SpanDigest == "" {
			t.Fatalf("shard fragment coverage invalid: %+v", f)
		}
	}
	if !seen["WP-1-sh1"] || !seen["WP-1-sh2"] {
		t.Fatalf("gate fragments must cover both shards: %+v", seen)
	}
}

func p7cExpectedCoverage(t *testing.T, specText, ac string) (string, string) {
	t.Helper()
	spans, err := verdict.IndexSpecACs([]byte(specText))
	if err != nil {
		t.Fatalf("IndexSpecACs on test spec failed: %v", err)
	}
	for _, sp := range spans {
		if sp.ID == ac {
			return fmt.Sprintf("spec.md:%d-%d", sp.StartLine, sp.EndLine), store.DigestBytes(sp.Raw)
		}
	}
	t.Fatalf("test spec has no %s span", ac)
	return "", ""
}

func p7cCoverageFor(t *testing.T, frag ReviewFragment, ac string) Coverage {
	t.Helper()
	for _, c := range frag.Covered {
		if c.AC == ac {
			return c
		}
	}
	t.Fatalf("fragment %s missing Coverage for %s: %+v", frag.ShardID, ac, frag.Covered)
	return Coverage{}
}

// TestP7AutoReviewCoverageUsesDispatchAuthorityRootSpec 覆盖 I-2a/I-2b：首轮 pass 后 analyst 续步改写 spec
// （改 AC-1 正文/行号或去掉 AC-1），manual.rework→resume 产生 CodeVersion=2；第二轮 Coverage 必须来自派发时
// root 权威 spec（与 worktree .coagents/handoff/spec.md 一致），第二轮按 root 合法 pass 不被误拒。
func TestP7AutoReviewCoverageUsesDispatchAuthorityRootSpec(t *testing.T) {
	for _, tc := range []struct {
		name, runID, nextSpec string
	}{
		{"changed AC-1 wording in later analyst artifact still maps root coverage", "run-p7c-i2-changed", p7cSpecNextAC1},
		{"later analyst artifact dropping AC-1 is ignored by coverage", "run-p7c-i2-drop", p7cSpecDropAC1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := p7cReviewJSON("pass", "满足 root AC-1", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1"}, "go1.27.3"))
			analyst := func(call int, _ StepSpec) p7AnalystWrite {
				if call == 1 {
					return p7AnalystWrite{Spec: p7SpecAC1, Plan: p7cSinglePkgPlanJSON([]string{"AC-1"})}
				}
				return p7AnalystWrite{Spec: tc.nextSpec}
			}
			review := func(_ int, _ StepSpec) p7cReviewOutput { return p7cReviewOutput{OutboxJSON: raw} }
			fx := p7cStartSingleCustom(t, tc.runID, p7SpecAC1, []string{"AC-1"}, analyst, review)
			firstPkg, firstRun := p7cWaitPkg(t, fx, "first round pending", func(ps PackageState, rr RunState) bool {
				return ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed
			})
			if firstRun.NeedsHuman || firstPkg.CodeVersion != 1 {
				t.Fatalf("first round must pass at CodeVersion 1: pkg=%+v runNeedsHuman=%v", firstPkg, firstRun.NeedsHuman)
			}
			cand1 := autoGitOK(t, fx.env.wtPath, "rev-parse", "HEAD")
			p7cSubmitAnalystContinue(t, fx.e, tc.runID, "p7c-i2-cont-"+tc.runID, "只读续步补充 spec 说明", fx.env.wtPath)
			// analyst 续步确实更新了自己的 outbox artifact（若误用 latest artifact，第二轮 Coverage 会随之漂移）。
			if got, err := os.ReadFile(filepath.Join(fx.env.wtPath, ".coagents", "outbox", "analyst.analyst", "spec.md")); err != nil || string(got) != tc.nextSpec {
				t.Fatalf("analyst continue should write later spec artifact to own outbox: err=%v got=%q", err, string(got))
			}
			if got := p7ReadRunHandoff(t, fx.e, tc.runID, "spec.md"); string(got) != p7SpecAC1 {
				t.Fatalf("dispatch-time root authority spec must not change after analyst continue: %q", string(got))
			}
			_, head2 := p7cManualReworkRound(t, fx, cand1, "p7c-i2-rework-"+tc.runID)
			pkg, rr := p7cWaitPkg(t, fx, "second round auto review pass pending", func(ps PackageState, rr RunState) bool {
				return ps.Status == PkgPassed && ps.ReviewPassed && ps.CodeVersion == 2 &&
					ps.PendingCandidateSHA == head2 && ps.PendingDigest != ""
			})
			if rr.NeedsHuman || rr.Reason != "" {
				t.Fatalf("valid second round review against root authority must not leave needs-human: %q", rr.Reason)
			}
			rv2 := p7WaitStepTerminal(t, fx.e, tc.runID, "review-WP-1-v2-WP-1-sh1")
			if rv2.Status != StepDone || rv2.ReviewRound != 2 {
				t.Fatalf("second auto review step must be done at ReviewRound 2: %+v", rv2.StepSpec)
			}
			if got := p7ReadRunHandoff(t, fx.e, tc.runID, "spec.md"); string(got) != p7SpecAC1 {
				t.Fatalf("root authority spec changed during second round: %q", string(got))
			}
			if got, err := os.ReadFile(filepath.Join(fx.env.wtPath, ".coagents", "handoff", "spec.md")); err != nil || string(got) != p7SpecAC1 {
				t.Fatalf("worktree handoff spec must equal dispatch-time root authority: err=%v got=%q", err, string(got))
			}
			frags := p7cGateFragments(t, fx.e, tc.runID, "WP-1", "i2-"+tc.runID)
			if len(frags) != 1 {
				t.Fatalf("second round gate should have exactly one fragment: %d", len(frags))
			}
			cov := p7cCoverageFor(t, frags[0], "AC-1")
			rootRef, rootDigest := p7cExpectedCoverage(t, p7SpecAC1, "AC-1")
			if cov.SourceRef != rootRef || cov.SpanDigest != rootDigest || !cov.Complete {
				t.Fatalf("second round Coverage must map dispatch-time root spec span: want ref=%s digest=%s got %+v", rootRef, rootDigest, cov)
			}
			nextSpans, nerr := verdict.IndexSpecACs([]byte(tc.nextSpec))
			if nerr != nil {
				t.Fatalf("parse later spec: %v", nerr)
			}
			for _, sp := range nextSpans {
				if sp.ID == "AC-1" {
					nextRef, nextDigest := p7cExpectedCoverage(t, tc.nextSpec, "AC-1")
					if cov.SourceRef == nextRef || cov.SpanDigest == nextDigest {
						t.Fatalf("second round Coverage must not use later analyst artifact span: ref=%s digest=%s nextRef=%s nextDigest=%s", cov.SourceRef, cov.SpanDigest, nextRef, nextDigest)
					}
				}
			}
			if pkg.CodeVersion != 2 || pkg.ApprovedSHA != head2 || pkg.ReviewCandidateSHA != head2 {
				t.Fatalf("second pass must bind new candidate %s at CodeVersion 2: %+v", head2, pkg)
			}
		})
	}
}

// TestP7AutoReviewAuthorityRootSpecMissingOrCorruptFailsClosed 覆盖 I-2c：派发后即使存在合法的新 analyst
// artifact，root 权威 spec 缺失或损坏时第二轮必须 needs-human，绝不回退 latest artifact 伪造 Coverage/pass。
func TestP7AutoReviewAuthorityRootSpecMissingOrCorruptFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, runID string
		corrupt     bool
	}{
		{"missing root spec fails closed without latest artifact fallback", "run-p7c-i2-root-missing", false},
		{"corrupt root spec fails closed without latest artifact fallback", "run-p7c-i2-root-corrupt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := p7cReviewJSON("pass", "满足 root AC-1", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1"}, "go1.27.3"))
			analyst := func(call int, _ StepSpec) p7AnalystWrite {
				if call == 1 {
					return p7AnalystWrite{Spec: p7SpecAC1, Plan: p7cSinglePkgPlanJSON([]string{"AC-1"})}
				}
				// 后续 artifact 是合法的 AC-1 新 spec：若实现错误回退 latest artifact，第二轮会被假放行。
				return p7AnalystWrite{Spec: p7cSpecNextAC1}
			}
			review := func(_ int, _ StepSpec) p7cReviewOutput { return p7cReviewOutput{OutboxJSON: raw} }
			fx := p7cStartSingleCustom(t, tc.runID, p7SpecAC1, []string{"AC-1"}, analyst, review)
			_, firstRun := p7cWaitPkg(t, fx, "first round pending", func(ps PackageState, rr RunState) bool {
				return ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed
			})
			if firstRun.NeedsHuman {
				t.Fatalf("first round must pass before root corruption: %q", firstRun.Reason)
			}
			cand1 := autoGitOK(t, fx.env.wtPath, "rev-parse", "HEAD")
			p7cSubmitAnalystContinue(t, fx.e, tc.runID, "p7c-i2-root-cont-"+tc.runID, "只读续步更新 spec artifact", fx.env.wtPath)
			authDir := p7Run(fx.e, tc.runID).HandoffDir
			if authDir == "" {
				authDir = filepath.Join(fx.e.st.RunDir(tc.runID), "handoff")
			}
			rootSpec := filepath.Join(authDir, "spec.md")
			if tc.corrupt {
				if err := os.WriteFile(rootSpec, []byte("# 损坏\n\n没有验收标准章节\n"), 0o644); err != nil {
					t.Fatalf("corrupt root spec: %v", err)
				}
			} else if err := os.Remove(rootSpec); err != nil {
				t.Fatalf("remove root spec: %v", err)
			}
			_, head2 := p7cManualReworkRound(t, fx, cand1, "p7c-i2-root-rework-"+tc.runID)
			rv2 := p7WaitStepTerminal(t, fx.e, tc.runID, "review-WP-1-v2-WP-1-sh1")
			if rv2.Status != StepDone || rv2.ReviewRound != 2 {
				t.Fatalf("second review step should complete done at ReviewRound 2 (then fail meta): %+v", rv2.StepSpec)
			}
			waitCond(t, 45*time.Second, "second round root spec failure needs-human", func() bool {
				rr := p7Run(fx.e, tc.runID)
				ps := rr.Packages["WP-1"]
				return rr.NeedsHuman && ps != nil && ps.Status == PkgNeedsHuman
			})
			rr := p7Run(fx.e, tc.runID)
			pkg := rr.Packages["WP-1"]
			if pkg.CodeVersion != 2 || pkg.ReviewPassed || pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" ||
				pkg.ReviewCandidateSHA != "" || pkg.ApprovedSHA != "" {
				t.Fatalf("root spec failure must not pass/register pending or bind new candidate: %+v (head2=%s)", pkg, head2)
			}
			if !strings.Contains(pkg.Reason, "自动审阅 reviewMeta 无效") || !strings.Contains(pkg.Reason, "spec.md") {
				t.Fatalf("root spec failure reason must identify authority spec error: %q", pkg.Reason)
			}
			if pkg.AutoBlockedReason != pkg.Reason || rr.Reason != pkg.Reason {
				t.Fatalf("root spec failure needs-human reasons must be consistent: pkg=%q auto=%q run=%q", pkg.Reason, pkg.AutoBlockedReason, rr.Reason)
			}
			if _, ok := cardByKind(fx.e.Projection().Cards, CardKindMerge); ok {
				t.Fatal("root spec failure must not produce merge card")
			}
			if got, err := os.ReadFile(filepath.Join(fx.env.wtPath, ".coagents", "outbox", "analyst.analyst", "spec.md")); err != nil || string(got) != p7cSpecNextAC1 {
				t.Fatalf("test precondition: valid later analyst artifact must exist: err=%v got=%q", err, string(got))
			}
			if tc.corrupt {
				if got, err := os.ReadFile(filepath.Join(fx.env.wtPath, ".coagents", "handoff", "spec.md")); err != nil || !strings.Contains(string(got), "损坏") {
					t.Fatalf("corrupt root spec should be the worktree authority copied for round 2: err=%v got=%q", err, string(got))
				}
			}
		})
	}
}

// TestP7AutoReviewIdenticalReviewJSONRecollectedPerRound 覆盖 I-3a/I-3b：首轮 pass+pending → manual.rework →
// resume 新提交 → 第二轮同 reviewer 写字节完全相同的合法 review.json 必须重新收集并真实 gated pass（pending
// 更新到新候选）；第二轮完全不写则必须 needs-human，绝不复用首轮旧 pass。
func TestP7AutoReviewIdenticalReviewJSONRecollectedPerRound(t *testing.T) {
	t.Run("identical bytes on second round are recollected and pass pending", func(t *testing.T) {
		const runID = "run-p7c-i3-identical"
		raw := p7cReviewJSON("pass", "同一份合法 pass 字节", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1"}, "go1.27.3"))
		fx := p7cStartSingle(t, runID, p7SpecAC1, []string{"AC-1"}, func(_ int, _ StepSpec) p7cReviewOutput {
			return p7cReviewOutput{OutboxJSON: raw}
		})
		firstPkg, _ := p7cWaitPkg(t, fx, "first round pending", func(ps PackageState, rr RunState) bool {
			return ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed
		})
		firstDigest := firstPkg.PendingDigest
		cand1 := autoGitOK(t, fx.env.wtPath, "rev-parse", "HEAD")
		_, head2 := p7cManualReworkRound(t, fx, cand1, "p7c-i3-identical-rework")
		pkg, rr := p7cWaitPkg(t, fx, "second round identical review pass pending", func(ps PackageState, rr RunState) bool {
			return ps.Status == PkgPassed && ps.ReviewPassed && ps.CodeVersion == 2 &&
				ps.PendingCandidateSHA == head2 && ps.PendingDigest != ""
		})
		if rr.NeedsHuman || rr.Reason != "" {
			t.Fatalf("identical-bytes second round review must not be misreported as missing output: %q", rr.Reason)
		}
		rv2 := p7Run(fx.e, runID).Steps["review-WP-1-v2-WP-1-sh1"]
		if rv2 == nil || rv2.Status != StepDone || rv2.ReviewRound != 2 {
			t.Fatalf("second review step should be done at ReviewRound 2: %+v", rv2)
		}
		if len(rv2.Artifacts) == 0 {
			t.Fatalf("identical bytes rewritten in round 2 must be recollected as a new artifact: %+v", rv2.Artifacts)
		}
		found := false
		for _, a := range rv2.Artifacts {
			if a.Name == "review.json" {
				found = true
				if a.SHA256 != store.DigestBytes([]byte(raw)) {
					t.Fatalf("recollected review.json digest mismatch: %+v", a)
				}
			}
		}
		if !found {
			t.Fatalf("round 2 artifacts must include review.json: %+v", rv2.Artifacts)
		}
		if pkg.CodeVersion != 2 || pkg.ApprovedSHA != head2 || pkg.ReviewCandidateSHA != head2 || pkg.PendingCandidateSHA != head2 {
			t.Fatalf("second pass must be real and bind new candidate %s: %+v", head2, pkg)
		}
		if pkg.PendingDigest == firstDigest {
			t.Fatalf("pending digest must be refreshed for the new candidate: old=%s new=%s", firstDigest, pkg.PendingDigest)
		}
		if p7cQuarantinedReviewBytes(t, fx.e, runID) == nil {
			t.Fatal("old round outbox review.json must be quarantined (audit preserved)")
		}
		if !p7cContainsBytes(p7cQuarantinedReviewBytes(t, fx.e, runID), []byte(raw)) {
			t.Fatalf("quarantine should preserve the previous round review.json bytes: %+v", p7cQuarantinedReviewBytes(t, fx.e, runID))
		}
		if got, err := os.ReadFile(filepath.Join(fx.env.wtPath, ".coagents", "outbox", "reviewer.r1", "review.json")); err != nil || string(got) != raw {
			t.Fatalf("round 2 reviewer outbox should contain its freshly written review.json: err=%v got=%q", err, string(got))
		}
		if _, ok := cardByKind(fx.e.Projection().Cards, CardKindMerge); !ok {
			t.Fatal("successful second round pass should expose merge card")
		}
	})

	t.Run("no write on second round fails closed without reusing old pass", func(t *testing.T) {
		const runID = "run-p7c-i3-nowrite"
		raw := p7cReviewJSON("pass", "首轮合法 pass 不得复用", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1"}, "go1.27.3"))
		fx := p7cStartSingle(t, runID, p7SpecAC1, []string{"AC-1"}, func(call int, _ StepSpec) p7cReviewOutput {
			if call == 1 {
				return p7cReviewOutput{OutboxJSON: raw}
			}
			return p7cReviewOutput{} // 第二轮完全不写任何 outbox
		})
		_, _ = p7cWaitPkg(t, fx, "first round pending", func(ps PackageState, rr RunState) bool {
			return ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed
		})
		cand1 := autoGitOK(t, fx.env.wtPath, "rev-parse", "HEAD")
		_, head2 := p7cManualReworkRound(t, fx, cand1, "p7c-i3-nowrite-rework")
		var rv2 *Step
		waitCond(t, 45*time.Second, "second review step done at ReviewRound 2", func() bool {
			rv2 = p7Run(fx.e, runID).Steps["review-WP-1-v2-WP-1-sh1"]
			return rv2 != nil && rv2.Status == StepDone
		})
		if rv2 == nil || rv2.ReviewRound != 2 {
			t.Fatalf("second review step should complete done at ReviewRound 2: %+v", rv2)
		}
		waitCond(t, 45*time.Second, "second round no-write fails closed", func() bool {
			rr := p7Run(fx.e, runID)
			ps := rr.Packages["WP-1"]
			return rr.NeedsHuman && ps != nil && ps.Status == PkgNeedsHuman && ps.Reason != ""
		})
		rr := p7Run(fx.e, runID)
		pkg := rr.Packages["WP-1"]
		rv2 = rr.Steps["review-WP-1-v2-WP-1-sh1"]
		if rv2 == nil {
			t.Fatal("missing second round review step")
		}
		for _, a := range rv2.Artifacts {
			if a.Name == "review.json" {
				t.Fatalf("no-write round must not produce review.json artifact: %+v", rv2.Artifacts)
			}
		}
		if pkg.Reason != "自动审阅者未产出 review.json" || pkg.AutoBlockedReason != pkg.Reason || rr.Reason != pkg.Reason {
			t.Fatalf("no-write round must fail with missing-output reason: pkg=%q auto=%q run=%q", pkg.Reason, pkg.AutoBlockedReason, rr.Reason)
		}
		if pkg.CodeVersion != 2 || pkg.ReviewPassed || pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" ||
			pkg.ReviewCandidateSHA != "" || pkg.ApprovedSHA != "" || pkg.ApprovedSHA == head2 {
			t.Fatalf("no-write round must not reuse old pass/pending or approve new candidate %s: %+v", head2, pkg)
		}
		if _, err := os.Stat(filepath.Join(fx.env.wtPath, ".coagents", "outbox", "reviewer.r1", "review.json")); !os.IsNotExist(err) {
			t.Fatalf("quarantined old review.json must not remain in outbox when round 2 writes nothing: err=%v", err)
		}
		quarantined := p7cQuarantinedReviewBytes(t, fx.e, runID)
		if !p7cContainsBytes(quarantined, []byte(raw)) {
			t.Fatalf("old pass bytes must be preserved only in quarantine, not reused: %+v", quarantined)
		}
		if _, ok := cardByKind(fx.e.Projection().Cards, CardKindMerge); ok {
			t.Fatal("no-write round must not expose merge card / fake pending")
		}
	})
}

// TestP7AutoReviewQuarantineOnlyAutoReviewReviewSteps 覆盖 I-3c：旧 AutoReview=false review step、非 review
// 步骤、或非 review 的 AutoReview 步骤都不隔离 outbox；只有 AutoReview 包的 review step 才移动旧 review.json。
func TestP7AutoReviewQuarantineOnlyAutoReviewReviewSteps(t *testing.T) {
	const runID = "run-p7c-i3-quarantine-scope"
	e := p7NewRejectAuditEngine(t, runID)
	workDir := t.TempDir()
	outbox := filepath.Join(workDir, ".coagents", "outbox", "reviewer.r1", "review.json")
	if err := os.MkdirAll(filepath.Dir(outbox), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outbox, []byte("legacy-pass-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := &RunState{ID: runID, Packages: map[string]*PackageState{"WP-1": {ID: "WP-1", AutoReview: false}}}
	reviewStep := &Step{StepSpec: StepSpec{ID: "review-WP-1-v1-WP-1-sh1", WorkPackageID: "WP-1", Kind: StepKindReview, MemberID: "reviewer.r1"}}
	nonReviewStep := &Step{StepSpec: StepSpec{ID: "step-pkg-WP-1-1", WorkPackageID: "WP-1", Kind: StepKindInitial, MemberID: "coder.c1"}}
	// legacy AutoReview=false review step：不隔离（旧行为不变）。
	if err := e.quarantineAutoReviewOutbox(st, reviewStep, workDir); err != nil {
		t.Fatalf("quarantine legacy review should be no-op: %v", err)
	}
	if _, err := os.Stat(outbox); err != nil {
		t.Fatalf("legacy review outbox must remain unchanged: %v", err)
	}
	if got := p7cQuarantinedReviewBytes(t, e, runID); len(got) != 0 {
		t.Fatalf("legacy AutoReview=false must not quarantine anything: %+v", got)
	}
	// AutoReview=true 但非 review step：不隔离。
	st.Packages["WP-1"].AutoReview = true
	if err := e.quarantineAutoReviewOutbox(st, nonReviewStep, workDir); err != nil {
		t.Fatalf("quarantine non-review should be no-op: %v", err)
	}
	if _, err := os.Stat(outbox); err != nil {
		t.Fatalf("non-review step must not quarantine review outbox: %v", err)
	}
	// AutoReview=true 的 review step：旧 review.json 移到 quarantine（保留审计），重复调用无源文件幂等。
	if err := e.quarantineAutoReviewOutbox(st, reviewStep, workDir); err != nil {
		t.Fatalf("quarantine AutoReview review step: %v", err)
	}
	if _, err := os.Stat(outbox); !os.IsNotExist(err) {
		t.Fatalf("AutoReview review step must move old outbox review.json away: err=%v", err)
	}
	if got := p7cQuarantinedReviewBytes(t, e, runID); !p7cContainsBytes(got, []byte("legacy-pass-bytes")) {
		t.Fatalf("AutoReview review step must preserve old bytes in quarantine: %+v", got)
	}
	if err := e.quarantineAutoReviewOutbox(st, reviewStep, workDir); err != nil {
		t.Fatalf("second quarantine with no source must be idempotent no-op: %v", err)
	}
	// 同一步再次产生旧文件时目标已存在，必须使用安全后缀而不覆盖已保留的审计字节。
	if err := os.WriteFile(outbox, []byte("second-old-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.quarantineAutoReviewOutbox(st, reviewStep, workDir); err != nil {
		t.Fatalf("quarantine with existing destination should use suffix: %v", err)
	}
	got := p7cQuarantinedReviewBytes(t, e, runID)
	if !p7cContainsBytes(got, []byte("legacy-pass-bytes")) || !p7cContainsBytes(got, []byte("second-old-bytes")) {
		t.Fatalf("quarantine suffix collision must preserve both old files: %+v", got)
	}
}

// p7cInstallQuarantineHooks 临时替换 quarantine 底层文件操作以在不依赖真实多盘的情况下模拟跨卷 rename/写/删失败；
// t.Cleanup 恢复默认实现（os.Rename/writeFileAtomic/os.Remove）。
func p7cInstallQuarantineHooks(t *testing.T, rename func(string, string) error, write func(string, []byte) error, remove func(string) error) {
	t.Helper()
	origRename, origWrite, origRemove := autoReviewQuarantineRename, autoReviewQuarantineWriteFile, autoReviewQuarantineRemoveSource
	if rename != nil {
		autoReviewQuarantineRename = rename
	}
	if write != nil {
		autoReviewQuarantineWriteFile = write
	}
	if remove != nil {
		autoReviewQuarantineRemoveSource = remove
	}
	t.Cleanup(func() {
		autoReviewQuarantineRename = origRename
		autoReviewQuarantineWriteFile = origWrite
		autoReviewQuarantineRemoveSource = origRemove
	})
}

// TestP7AutoReviewCrossVolumeQuarantineFallback 覆盖 I-4：rename 失败（Windows 跨卷 EXDEV 等价注入）必须回退
// 读源→原子写 dst→字节校验→删源；写/校验/删失败必须 fail-closed 且保留源。全链路用注入 rename 失败验证：
// 第二轮同字节 review.json 仍能重收集 pass，第二轮不写仍准确 needs-human 且不复用旧 pass。
func TestP7AutoReviewCrossVolumeQuarantineFallback(t *testing.T) {
	t.Run("move helper: rename failure falls back to verified copy and remove", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "worktree", ".coagents", "outbox", "reviewer.r1", "review.json")
		dst := filepath.Join(dir, "runDir", "outbox-quarantine", "WP-1", "step", "review.json")
		want := []byte(`{"verdict":"pass","old":true}`)
		if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(src, want, 0o644); err != nil {
			t.Fatal(err)
		}
		renameCalls := 0
		p7cInstallQuarantineHooks(t, func(string, string) error {
			renameCalls++
			return errors.New("simulated EXDEV: The system cannot move the file to a different disk drive.")
		}, nil, nil)
		if err := moveAutoReviewOutboxFile(src, dst); err != nil {
			t.Fatalf("rename failure must fall back to verified copy+remove: %v", err)
		}
		if renameCalls != 1 {
			t.Fatalf("helper should try rename first exactly once: %d", renameCalls)
		}
		if _, err := os.Stat(src); !os.IsNotExist(err) {
			t.Fatalf("verified quarantine copy must remove source: err=%v", err)
		}
		got, err := os.ReadFile(dst)
		if err != nil || string(got) != string(want) {
			t.Fatalf("quarantine destination bytes mismatch: err=%v got=%q want=%q", err, string(got), string(want))
		}
	})

	t.Run("move helper: write failure cleans partial destination and preserves source", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.json")
		dst := filepath.Join(dir, "dst", "review.json")
		want := []byte("source-bytes-must-survive")
		if err := os.WriteFile(src, want, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		writeCalls := 0
		p7cInstallQuarantineHooks(t, func(string, string) error {
			return errors.New("simulated EXDEV")
		}, func(path string, _ []byte) error {
			writeCalls++
			if err := os.WriteFile(path, []byte("partial-destination"), 0o644); err != nil {
				return err
			}
			return errors.New("injected quarantine write failure")
		}, nil)
		err := moveAutoReviewOutboxFile(src, dst)
		if err == nil || !strings.Contains(err.Error(), "write destination") || !strings.Contains(err.Error(), "injected quarantine write failure") {
			t.Fatalf("write failure must be returned with real cause: %v", err)
		}
		if writeCalls != 1 {
			t.Fatalf("fallback write should be attempted once: %d", writeCalls)
		}
		if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
			t.Fatalf("failed write must clean partial destination: err=%v", statErr)
		}
		got, rerr := os.ReadFile(src)
		if rerr != nil || string(got) != string(want) {
			t.Fatalf("write failure must preserve original source: err=%v got=%q", rerr, string(got))
		}
	})

	t.Run("move helper: verify mismatch cleans destination and preserves source", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.json")
		dst := filepath.Join(dir, "dst", "review.json")
		want := []byte("source-bytes-for-verify")
		if err := os.WriteFile(src, want, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		p7cInstallQuarantineHooks(t, func(string, string) error {
			return errors.New("simulated EXDEV")
		}, func(path string, _ []byte) error {
			return os.WriteFile(path, []byte("corrupted-copy-bytes"), 0o644)
		}, nil)
		err := moveAutoReviewOutboxFile(src, dst)
		if err == nil || !strings.Contains(err.Error(), "verify destination") || !strings.Contains(err.Error(), "differ") {
			t.Fatalf("verify mismatch must fail closed: %v", err)
		}
		if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
			t.Fatalf("verify mismatch must clean unchecked destination: err=%v", statErr)
		}
		got, rerr := os.ReadFile(src)
		if rerr != nil || string(got) != string(want) {
			t.Fatalf("verify mismatch must preserve source: err=%v got=%q", rerr, string(got))
		}
	})

	t.Run("move helper: remove failure returns error with source and verified destination preserved", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.json")
		dst := filepath.Join(dir, "dst", "review.json")
		want := []byte("source-bytes-remove-fails")
		if err := os.WriteFile(src, want, 0o644); err != nil {
			t.Fatal(err)
		}
		p7cInstallQuarantineHooks(t, func(string, string) error {
			return errors.New("simulated EXDEV")
		}, nil, func(string) error {
			return errors.New("injected remove failure")
		})
		err := moveAutoReviewOutboxFile(src, dst)
		if err == nil || !strings.Contains(err.Error(), "remove source") || !strings.Contains(err.Error(), "injected remove failure") {
			t.Fatalf("remove failure must fail closed with real cause: %v", err)
		}
		gotSrc, serr := os.ReadFile(src)
		gotDst, derr := os.ReadFile(dst)
		if serr != nil || string(gotSrc) != string(want) || derr != nil || string(gotDst) != string(want) {
			t.Fatalf("remove failure must preserve both source and verified destination: srcErr=%v dstErr=%v", serr, derr)
		}
	})

	t.Run("rename failure: identical second-round bytes still recollect and pass pending", func(t *testing.T) {
		const runID = "run-p7c-i4-identical"
		raw := p7cReviewJSON("pass", "跨卷回退后同字节仍须重收集", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1"}, "go1.27.3"))
		fx := p7cStartSingle(t, runID, p7SpecAC1, []string{"AC-1"}, func(_ int, _ StepSpec) p7cReviewOutput {
			return p7cReviewOutput{OutboxJSON: raw}
		})
		_, _ = p7cWaitPkg(t, fx, "first round pending", func(ps PackageState, rr RunState) bool {
			return ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed
		})
		cand1 := autoGitOK(t, fx.env.wtPath, "rev-parse", "HEAD")
		var mu sync.Mutex
		renameCalls := 0
		p7cInstallQuarantineHooks(t, func(string, string) error {
			mu.Lock()
			renameCalls++
			mu.Unlock()
			return errors.New("simulated EXDEV: The system cannot move the file to a different disk drive.")
		}, nil, nil)
		_, head2 := p7cManualReworkRound(t, fx, cand1, "p7c-i4-identical-rework")
		pkg, rr := p7cWaitPkg(t, fx, "cross-volume fallback second round pass pending", func(ps PackageState, rr RunState) bool {
			return ps.Status == PkgPassed && ps.ReviewPassed && ps.CodeVersion == 2 &&
				ps.PendingCandidateSHA == head2 && ps.PendingDigest != ""
		})
		if rr.NeedsHuman || rr.Reason != "" {
			t.Fatalf("cross-volume fallback must not block second round review: %q", rr.Reason)
		}
		rv2 := rr.Steps["review-WP-1-v2-WP-1-sh1"]
		if rv2 == nil || rv2.Status != StepDone || rv2.ReviewRound != 2 {
			t.Fatalf("second round review step should be done at ReviewRound 2: %+v", rv2)
		}
		foundArtifact := false
		for _, a := range rv2.Artifacts {
			if a.Name == "review.json" && a.SHA256 == store.DigestBytes([]byte(raw)) {
				foundArtifact = true
			}
		}
		if !foundArtifact {
			t.Fatalf("identical bytes rewritten after cross-volume fallback must be recollected: %+v", rv2.Artifacts)
		}
		if pkg.CodeVersion != 2 || pkg.ApprovedSHA != head2 || pkg.ReviewCandidateSHA != head2 || pkg.PendingCandidateSHA != head2 {
			t.Fatalf("second pass must bind new candidate %s: %+v", head2, pkg)
		}
		mu.Lock()
		calls := renameCalls
		mu.Unlock()
		if calls == 0 {
			t.Fatal("test injection should have forced rename path to fail")
		}
		quarantined := p7cQuarantinedReviewBytes(t, fx.e, runID)
		if !p7cContainsBytes(quarantined, []byte(raw)) {
			t.Fatalf("fallback copy must preserve old review bytes in quarantine: %+v", quarantined)
		}
		if got, err := os.ReadFile(filepath.Join(fx.env.wtPath, ".coagents", "outbox", "reviewer.r1", "review.json")); err != nil || string(got) != raw {
			t.Fatalf("round 2 reviewer outbox should hold freshly written bytes: err=%v got=%q", err, string(got))
		}
	})

	t.Run("rename failure: no second-round write still fails closed without reusing old pass", func(t *testing.T) {
		const runID = "run-p7c-i4-nowrite"
		raw := p7cReviewJSON("pass", "跨卷回退不得复用首轮旧 pass", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1"}, "go1.27.3"))
		fx := p7cStartSingle(t, runID, p7SpecAC1, []string{"AC-1"}, func(call int, _ StepSpec) p7cReviewOutput {
			if call == 1 {
				return p7cReviewOutput{OutboxJSON: raw}
			}
			return p7cReviewOutput{}
		})
		_, _ = p7cWaitPkg(t, fx, "first round pending", func(ps PackageState, rr RunState) bool {
			return ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed
		})
		cand1 := autoGitOK(t, fx.env.wtPath, "rev-parse", "HEAD")
		p7cInstallQuarantineHooks(t, func(string, string) error {
			return errors.New("simulated EXDEV: The system cannot move the file to a different disk drive.")
		}, nil, nil)
		_, head2 := p7cManualReworkRound(t, fx, cand1, "p7c-i4-nowrite-rework")
		_ = p7WaitStepTerminal(t, fx.e, runID, "review-WP-1-v2-WP-1-sh1")
		waitCond(t, 45*time.Second, "cross-volume fallback no-write second round fails closed", func() bool {
			rr := p7Run(fx.e, runID)
			ps := rr.Packages["WP-1"]
			return rr.NeedsHuman && ps != nil && ps.Status == PkgNeedsHuman && ps.Reason == "自动审阅者未产出 review.json"
		})
		rr := p7Run(fx.e, runID)
		pkg := rr.Packages["WP-1"]
		if pkg.AutoBlockedReason != pkg.Reason || rr.Reason != pkg.Reason {
			t.Fatalf("no-write failure reasons must be consistent: pkg=%q auto=%q run=%q", pkg.Reason, pkg.AutoBlockedReason, rr.Reason)
		}
		if pkg.CodeVersion != 2 || pkg.ReviewPassed || pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" ||
			pkg.ReviewCandidateSHA != "" || pkg.ApprovedSHA != "" || pkg.ApprovedSHA == head2 {
			t.Fatalf("cross-volume fallback no-write must not reuse old pass/pending or approve new candidate %s: %+v", head2, pkg)
		}
		if _, err := os.Stat(filepath.Join(fx.env.wtPath, ".coagents", "outbox", "reviewer.r1", "review.json")); !os.IsNotExist(err) {
			t.Fatalf("old review.json must be moved out of outbox even via fallback: err=%v", err)
		}
		if !p7cContainsBytes(p7cQuarantinedReviewBytes(t, fx.e, runID), []byte(raw)) {
			t.Fatalf("old pass bytes must be preserved only in quarantine: %+v", p7cQuarantinedReviewBytes(t, fx.e, runID))
		}
		if _, ok := cardByKind(fx.e.Projection().Cards, CardKindMerge); ok {
			t.Fatal("cross-volume fallback no-write must not expose merge card")
		}
	})
}

// TestP7AutoReviewLaunchFailureMarksPackageNeedsHuman 覆盖 I-4 伴随项：AutoReview review step launch 失败
// （此处注入跨卷 rename 失败 + quarantine 写失败）时，包必须归约为 needs-human + 真实错误，run/step 既有
// NeedsHuman/原因保留，pkg.ActiveStepID 仍指向失败 review step；不假 pass/pending，旧 outbox 保留。
func TestP7AutoReviewLaunchFailureMarksPackageNeedsHuman(t *testing.T) {
	const runID = "run-p7c-i4-launch-fail"
	raw := p7cReviewJSON("pass", "首轮合法 pass，用于第二轮 launch 失败", nil, p7cMeta([]string{"src/a.txt"}, []string{"AC-1"}, "go1.27.3"))
	fx := p7cStartSingle(t, runID, p7SpecAC1, []string{"AC-1"}, func(_ int, _ StepSpec) p7cReviewOutput {
		return p7cReviewOutput{OutboxJSON: raw}
	})
	_, _ = p7cWaitPkg(t, fx, "first round pending", func(ps PackageState, rr RunState) bool {
		return ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed
	})
	cand1 := autoGitOK(t, fx.env.wtPath, "rev-parse", "HEAD")
	p7cInstallQuarantineHooks(t, func(string, string) error {
		return errors.New("simulated EXDEV: The system cannot move the file to a different disk drive.")
	}, func(string, []byte) error {
		return errors.New("injected quarantine write failure")
	}, nil)
	_, head2 := p7cManualReworkRound(t, fx, cand1, "p7c-i4-launch-fail-rework")
	waitCond(t, 45*time.Second, "auto review launch failure reduces package needs-human", func() bool {
		rr := p7Run(fx.e, runID)
		ps := rr.Packages["WP-1"]
		return rr.NeedsHuman && ps != nil && ps.Status == PkgNeedsHuman && ps.Reason != ""
	})
	rr := p7Run(fx.e, runID)
	pkg := rr.Packages["WP-1"]
	rv2 := rr.Steps["review-WP-1-v2-WP-1-sh1"]
	if rv2 == nil {
		t.Fatalf("second round review step must exist after launch failure: %v", rr.StepOrder)
	}
	if rv2.Status != StepNeedsHuman || rv2.Err == "" {
		t.Fatalf("auto review launch failure must keep step NeedsHuman with real Err: %+v", rv2.StepSpec)
	}
	errText := rv2.Err
	if !strings.Contains(errText, "quarantine previous auto-review outbox") || !strings.Contains(errText, "injected quarantine write failure") {
		t.Fatalf("unexpected launch failure reason: %q", errText)
	}
	if !rr.NeedsHuman || rr.Reason != errText {
		t.Fatalf("run must keep NeedsHuman with original launch error: needsHuman=%v reason=%q want=%q", rr.NeedsHuman, rr.Reason, errText)
	}
	if pkg.Status != PkgNeedsHuman || pkg.Reason != errText || pkg.AutoBlockedReason != errText {
		t.Fatalf("AutoReview launch failure must reduce package to NeedsHuman with real error: status=%s reason=%q auto=%q want=%q", pkg.Status, pkg.Reason, pkg.AutoBlockedReason, errText)
	}
	if pkg.ActiveStepID != "review-WP-1-v2-WP-1-sh1" {
		t.Fatalf("failed review step should remain package active step id: %q", pkg.ActiveStepID)
	}
	if pkg.CodeVersion != 2 || pkg.ReviewPassed || pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" ||
		pkg.ReviewCandidateSHA != "" || pkg.ApprovedSHA != "" || pkg.ApprovedSHA == head2 {
		t.Fatalf("launch failure must not pass/pending or approve candidate %s: %+v", head2, pkg)
	}
	if !rv2.StartedAt.IsZero() || len(rv2.Artifacts) != 0 {
		t.Fatalf("review runner must not have started after quarantine launch failure: startedAt=%v artifacts=%+v", rv2.StartedAt, rv2.Artifacts)
	}
	if got, err := os.ReadFile(filepath.Join(fx.env.wtPath, ".coagents", "outbox", "reviewer.r1", "review.json")); err != nil || string(got) != raw {
		t.Fatalf("launch failure before verified quarantine must preserve old outbox source: err=%v got=%q", err, string(got))
	}
	if got := p7cQuarantinedReviewBytes(t, fx.e, runID); len(got) != 0 {
		t.Fatalf("failed quarantine must not leave a destination copy: %+v", got)
	}
	if _, ok := cardByKind(fx.e.Projection().Cards, CardKindMerge); ok {
		t.Fatal("launch failure must not expose merge card")
	}
}

// TestP7AutoReviewLaunchFailureScopeOnlyAutoReviewReviewStep 覆盖归约 helper 的边界：legacy AutoReview=false
// review step 与非 review 步骤不被改变；只有 AutoReview 包的 review step 才更新包状态，且不改 run 原因。
func TestP7AutoReviewLaunchFailureScopeOnlyAutoReviewReviewStep(t *testing.T) {
	st := &RunState{ID: "run-p7c-i4-scope", Packages: map[string]*PackageState{
		"WP-1": {ID: "WP-1", Status: PkgReviewing, ActiveStepID: "review-legacy", AutoReview: false},
	}}
	pkg := st.Packages["WP-1"]
	legacyReview := &Step{StepSpec: StepSpec{ID: "review-legacy", WorkPackageID: "WP-1", Kind: StepKindReview}}
	recordAutoReviewLaunchFailure(st, legacyReview, "launch boom")
	if pkg.Status != PkgReviewing || pkg.Reason != "" || pkg.AutoBlockedReason != "" || st.NeedsHuman || st.Reason != "" {
		t.Fatalf("legacy AutoReview=false review launch failure must keep old behavior: pkg=%+v run=%+v", pkg, st)
	}
	pkg.AutoReview = true
	nonReview := &Step{StepSpec: StepSpec{ID: "step-non-review", WorkPackageID: "WP-1", Kind: StepKindInitial}}
	recordAutoReviewLaunchFailure(st, nonReview, "launch boom")
	if pkg.Status != PkgReviewing || pkg.Reason != "" || pkg.AutoBlockedReason != "" || st.NeedsHuman || st.Reason != "" {
		t.Fatalf("AutoReview non-review launch failure must not be touched: pkg=%+v run=%+v", pkg, st)
	}
	pkg.ActiveStepID = "review-auto"
	autoReview := &Step{StepSpec: StepSpec{ID: "review-auto", WorkPackageID: "WP-1", Kind: StepKindReview}}
	recordAutoReviewLaunchFailure(st, autoReview, "launch boom")
	if pkg.Status != PkgNeedsHuman || pkg.Reason != "launch boom" || pkg.AutoBlockedReason != "launch boom" || pkg.ActiveStepID != "review-auto" {
		t.Fatalf("AutoReview review launch failure must reduce only package state: pkg=%+v", pkg)
	}
	if st.NeedsHuman || st.Reason != "" {
		t.Fatalf("helper must not change run/step existing fields: run=%+v", st)
	}
}
