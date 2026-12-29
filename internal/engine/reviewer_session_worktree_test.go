package engine

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// sessionBoundReviewRunner 模拟 DSH 原生会话把只读审阅工作目录（<worktree>/.coagents/outbox/<member>）
// 记录进 session：同一 reviewer 成员跨不同 coder worktree 续用旧 session 会被真实 DSH 拒绝
// （"session ... was recorded in ..., not ..."）。写者/审稿 else 分支沿用 P7c 真实 outbox/git 行为。
type sessionBoundReviewRunner struct {
	release      <-chan struct{}
	specDoc      string
	plan         string
	mu           sync.Mutex
	analystCalls int
	reviewSeq    int
	// worktreeBySession 记录每个审阅后端 session 首次/最近一次使用的工作树（真实 DSH 的 cwd 绑定）。
	worktreeBySession map[string]string
}

func (r *sessionBoundReviewRunner) run(_ int, spec StepSpec, _ func(StepEvent)) (StepResult, error) {
	sid := spec.BackendSessionID
	if sid == "" {
		sid = "backend-" + string(spec.MemberID)
	}
	switch {
	case spec.WorkPackageID == "" && spec.ReadOnly:
		r.mu.Lock()
		r.analystCalls++
		call := r.analystCalls
		r.mu.Unlock()
		if call == 1 {
			<-r.release
		}
		if err := p7cWriteAnalystArtifacts(spec, p7AnalystWrite{Spec: r.specDoc, Plan: r.plan}); err != nil {
			return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
		}
		return StepResult{SessionID: "analyst-session", Final: "analyst artifacts written", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
	case spec.Kind == StepKindReview:
		r.mu.Lock()
		if r.worktreeBySession == nil {
			r.worktreeBySession = map[string]string{}
		}
		wt := firstNonEmpty(spec.Worktree, spec.Cwd)
		if spec.BackendSessionID != "" {
			if recorded, ok := r.worktreeBySession[spec.BackendSessionID]; ok && !sameDirPath(recorded, wt) {
				r.mu.Unlock()
				return StepResult{
					SessionID: spec.BackendSessionID,
					Err:       fmt.Errorf("dsh: exit 1: session %q was recorded in %q, not %q", spec.BackendSessionID, recorded, wt),
					ExitCode:  1, WriteState: WriteUnknown,
				}, nil
			}
			sid = spec.BackendSessionID
			r.worktreeBySession[sid] = wt
		} else {
			r.reviewSeq++
			sid = fmt.Sprintf("review-session-%d", r.reviewSeq)
			r.worktreeBySession[sid] = wt
		}
		r.mu.Unlock()
		files := append([]string(nil), spec.Owns...)
		acs := []string{"AC-1"}
		if strings.HasPrefix(spec.ShardID, "WP-2") {
			acs = []string{"AC-2"}
		}
		raw := p7cReviewJSON("pass", "session-bound review pass", nil, p7cMeta(files, acs, "go1.27.3"))
		if err := p7cWriteReviewOutbox(spec, raw); err != nil {
			return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
		}
		return StepResult{SessionID: sid, Final: raw, ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
	case spec.WorkPackageID != "" && !spec.ReadOnly:
		if err := p7cCommitWriter(spec); err != nil {
			return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
		}
		return StepResult{SessionID: sid, Final: "done " + spec.WorkPackageID, ExitCode: 0, Delivered: true, WriteState: WriteWritten}, nil
	default:
		return StepResult{Err: fmt.Errorf("unexpected session-bound review step kind=%s pkg=%s readonly=%v", spec.Kind, spec.WorkPackageID, spec.ReadOnly), ExitCode: 1, WriteState: WriteUnknown}, nil
	}
}

// TestP7AutoReviewMultiPackageReviewerSessionsIsolatedByWorktree 回归 Round77 真实 E2E 暴露的缺口：
// 2 个独立包分配给 2 个 coder 成员（各自 worktree），2 个 reviewer 成员 reviewAll 各审两包。真实 DSH
// 只读 outbox 根模式会把 reviewer 的后端会话记录到 <worktree>/.coagents/outbox/<member>；同一 reviewer
// 成员转到另一包的 coder worktree 时若继承旧 BackendSessionID，续跑会被 DSH 拒绝 "session was recorded
// in ... not ..."，把包打成 needs-human。Engine 必须按会话实际使用过的 worktree 判断复用：跨 worktree
// 新开审阅 session，同 worktree 才可续跑（Round76 已有 package re-review 路径）。
func TestP7AutoReviewMultiPackageReviewerSessionsIsolatedByWorktree(t *testing.T) {
	const runID = "run-p7c-multi-pkg-reviewer-sessions"
	roles := p7cRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	plan := p7PlanJSONReviewAll(true,
		p7PkgSpec{ID: "WP-1", Goal: "A 模块", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
		p7PkgSpec{ID: "WP-2", Goal: "B 模块", Owns: []string{"src/b.txt"}, ACs: []string{"AC-2"}},
	)
	release := make(chan struct{})
	sb := &sessionBoundReviewRunner{release: release, specDoc: p7SpecTwoAC, plan: plan}
	runner := &scriptedRunner{}
	runner.fn = sb.run
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	// 真实生产成员从空 reviewer 会话起步（fixture 预置的 backend-<member> 只用于其它测试）；保留 coder 绑定
	// 预设会话以沿用既有写者行为，reviewer 初始清空后只能由审阅步骤真实创建。
	sess := fx.e.sessions[fx.sid]
	if sess == nil {
		close(release)
		t.Fatalf("fixture session %s missing", fx.sid)
	}
	for _, m := range []string{"reviewer.r1", "reviewer.r2"} {
		mb := sess.Bindings[m]
		mb.BackendSessionID = ""
		sess.Bindings[m] = mb
	}
	close(release)

	waitCond(t, 90*time.Second, "two independent packages pass reviewAll with reviewers switching worktrees", func() bool {
		rr := p7Run(fx.e, runID)
		if rr.NeedsHuman || len(rr.Packages) != 2 {
			return false
		}
		for _, id := range []string{"WP-1", "WP-2"} {
			p := rr.Packages[id]
			if p == nil || p.Status != PkgPassed || !p.ReviewPassed || p.PendingDigest == "" {
				return false
			}
		}
		return true
	})
	rr := p7Run(fx.e, runID)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("two-package reviewAll must not leave needs-human: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	reviews := make([]Step, 0, 4)
	for _, pkgID := range []string{"WP-1", "WP-2"} {
		reviews = append(reviews, p7cStepsOf(rr, pkgID, StepKindReview)...)
	}
	if len(reviews) != 4 {
		t.Fatalf("expected 4 review steps (2 packages x 2 reviewers), got %d", len(reviews))
	}
	for _, m := range []string{"reviewer.r1", "reviewer.r2"} {
		var mine []Step
		for _, s := range reviews {
			if string(s.MemberID) == m {
				mine = append(mine, s)
			}
		}
		if len(mine) != 2 {
			t.Fatalf("reviewer %s must review both packages, got %d steps", m, len(mine))
		}
		a, b := mine[0], mine[1]
		if a.Status != StepDone || b.Status != StepDone {
			t.Fatalf("reviewer %s steps must both be done: %s=%s %s=%s", m, a.ID, a.Status, b.ID, b.Status)
		}
		if a.Worktree == "" || b.Worktree == "" || sameDirPath(a.Worktree, b.Worktree) {
			t.Fatalf("reviewer %s must review two different coder worktrees: %q / %q", m, a.Worktree, b.Worktree)
		}
		if a.ResultSessionID == "" || b.ResultSessionID == "" {
			t.Fatalf("reviewer %s review steps must record real result session IDs: %q / %q", m, a.ResultSessionID, b.ResultSessionID)
		}
		if a.ResultSessionID == b.ResultSessionID {
			t.Fatalf("reviewer %s must NOT resume one session across different worktrees: %q", m, a.ResultSessionID)
		}
		sb.mu.Lock()
		recordedA, okA := sb.worktreeBySession[a.ResultSessionID]
		recordedB, okB := sb.worktreeBySession[b.ResultSessionID]
		sb.mu.Unlock()
		if !okA || !okB || !sameDirPath(recordedA, a.Worktree) || !sameDirPath(recordedB, b.Worktree) {
			t.Fatalf("reviewer %s sessions must bind their own worktrees: %s->%q(want %q) %s->%q(want %q)", m, a.ResultSessionID, recordedA, a.Worktree, b.ResultSessionID, recordedB, b.Worktree)
		}
	}
	// 两包各自收齐 2 个 reviewer 分片并登记 pending。
	for _, pkgID := range []string{"WP-1", "WP-2"} {
		p := rr.Packages[pkgID]
		if p == nil || len(p.ReviewShards) != 2 || len(p.ReviewMembers) != 2 {
			t.Fatalf("%s must collect both reviewer shards: shards=%d members=%v", pkgID, len(p.ReviewShards), p.ReviewMembers)
		}
	}
}

// TestReviewSessionReusableForWorktree 固化纯判定边界：找不到历史会话（初始绑定）可复用；同一 worktree
// 可复用（同包 re-review 保持上下文）；不同 worktree 必须新开；失败/未完成步骤即使回传同一 SessionID
// 也不算历史记录（只认 StepDone 步骤的 ResultSessionID）。
func TestReviewSessionReusableForWorktree(t *testing.T) {
	const sid = "session-A"
	st := &RunState{StepOrder: []string{"done-c1", "failed-c2"}, Steps: map[string]*Step{}}
	st.Steps["done-c1"] = &Step{StepSpec: StepSpec{ID: "done-c1", MemberID: "reviewer.r1", Worktree: `C:\wt\coder.c1`}, Status: StepDone, ResultSessionID: sid}
	// 真实 DSH 失败回执会带回请求所用的旧 SessionID：failed 步骤的 Worktree 只是“尝试位置”，绝不能
	// 被后续反向扫描当成该 session 的实际记录位（attempt1: failed WP-1-sh2 rsid=session-65be... in coder.c1，
	// 但 DSH 报错证明 session 实际 recorded in coder.c2）。
	st.Steps["failed-c2"] = &Step{StepSpec: StepSpec{ID: "failed-c2", MemberID: "reviewer.r1", Worktree: `C:\wt\coder.c2`, BackendSessionID: sid}, Status: StepFailed, ResultSessionID: sid}
	if !reviewSessionReusableForWorktree(st, "reviewer.r1", sid, `C:\wt\coder.c1`, "") {
		t.Fatal("same worktree must reuse recorded reviewer session for re-review")
	}
	if reviewSessionReusableForWorktree(st, "reviewer.r1", sid, `C:\wt\coder.c2`, "") {
		t.Fatal("different worktree must not reuse reviewer session")
	}
	if !reviewSessionReusableForWorktree(st, "reviewer.r1", "prebound-session", `C:\wt\coder.c2`, "") {
		t.Fatal("session with no recorded step history (initial frozen binding) may be reused")
	}
	if reviewSessionReusableForWorktree(st, "reviewer.r1", "", `C:\wt\coder.c1`, "") {
		t.Fatal("empty session must never be reusable; caller should start a new session")
	}
	// 即便传入的本步自己的 BackendSessionID 匹配自身，也不能算历史记录（跳过 excludeStepID）。
	if !reviewSessionReusableForWorktree(st, "reviewer.r1", "prebound-session", `C:\wt\coder.c2`, "failed-c2") {
		t.Fatal("excluded current step must not self-certify")
	}
	// failed 步骤回传同一 sid 也不得覆盖更早 Done 步骤的真实记录位置：c2 永远不可复用该 sid。
	if got := reviewSessionRecordedWorktree(st, "reviewer.r1", sid, ""); !sameDirPath(got, `C:\wt\coder.c1`) {
		t.Fatalf("failed attempt in c2 must not override done session worktree c1: got %q", got)
	}
	// 若只有 failed 步骤使用该 sid（无 Done 记录），视为无历史，不得以失败尝试位置证明复用。
	onlyFailed := &RunState{StepOrder: []string{"failed-c2"}, Steps: map[string]*Step{"failed-c2": st.Steps["failed-c2"]}}
	if got := reviewSessionRecordedWorktree(onlyFailed, "reviewer.r1", sid, ""); got != "" {
		t.Fatalf("failed-only session must have no recorded worktree: got %q", got)
	}
}
