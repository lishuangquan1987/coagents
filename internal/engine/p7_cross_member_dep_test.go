package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// TestP7CrossMemberDependentWorktreeSeesUpstreamPublishedChanges 回归 Round80 发现的产品缺口：
// P7d 每成员 worktree 都从 run base 创建；跨成员依赖包 WP-2（coder.c2，depends WP-1）在 WP-1
// 经 coder.c1 自动提交/双审阅/自动合并 published 后才放行，但 coder.c2 的 worktree 仍停在 base，
// 因而看不到 WP-1 已合并的 src/a.txt。WP-2 启动前必须把成员 worktree 安全快进到 mission HEAD
// （HEAD 是 mission 祖先、clean、分支匹配），使它真正能基于上游已发布改动工作；否则拒绝启动交人。
func TestP7CrossMemberDependentWorktreeSeesUpstreamPublishedChanges(t *testing.T) {
	const runID = "run-p7-cross-member-dep-sync"
	roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	plan := p7PlanJSONReviewAll(true,
		p7PkgSpec{ID: "WP-1", Goal: "实现 A 模块", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		p7PkgSpec{ID: "WP-2", Goal: "实现依赖 A 的 B 模块", Owns: []string{"src/b.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}, Assignee: "coder.c2"},
	)
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, map[string]p7TestReviewCfg{
		"WP-1": {Files: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
		"WP-2": {Files: []string{"src/b.txt"}, ACs: []string{"AC-2"}},
	})
	baseFn := runner.fn
	upstreamVisible := false
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.WorkPackageID == "WP-2" && !spec.ReadOnly && spec.Kind == StepKindInitial {
			body, err := os.ReadFile(filepath.Join(spec.Worktree, "src", "a.txt"))
			if err != nil {
				return StepResult{
					Err:      fmt.Errorf("跨成员依赖 WP-2 启动时看不到 WP-1 已合并的 src/a.txt（worktree=%s）: %w", spec.Worktree, err),
					ExitCode: 1, WriteState: WriteUnknown,
				}, nil
			}
			if got := strings.TrimSpace(string(body)); got != "package WP-1" {
				return StepResult{
					Err:      fmt.Errorf("WP-2 看到的上游 src/a.txt 内容不符: %q", got),
					ExitCode: 1, WriteState: WriteUnknown,
				}, nil
			}
			upstreamVisible = true
		}
		return baseFn(call, spec, emit)
	}

	fx := startP7PlanDispatchAutoFixture(t, runID, roles, runner)
	deadline := time.Now().Add(90 * time.Second)
	var rr RunState
	for {
		rr = p7Run(fx.e, runID)
		p1, p2 := rr.Packages["WP-1"], rr.Packages["WP-2"]
		if p1 != nil && p2 != nil && p1.Status == PkgPublished && p2.Status == PkgPublished {
			break
		}
		if rr.NeedsHuman {
			t.Fatalf("real cross-member dependent launch must not needs-human: reason=%q p1=%+v p2=%+v", rr.Reason, p1, p2)
		}
		if time.Now().After(deadline) {
			t.Fatalf("cross-member dependent packages did not reach published: needHuman=%v reason=%q p1=%+v p2=%+v", rr.NeedsHuman, rr.Reason, p1, p2)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !upstreamVisible {
		t.Fatal("WP-2 writer never observed WP-1's published src/a.txt")
	}
	wp2 := rr.Packages["WP-2"]
	if wp2.MergeCommit == "" || !wp2.ReviewPassed || wp2.ApprovedSHA == "" || !strings.Contains(wp2.Reason, "已自动合入 mission") {
		t.Fatalf("WP-2 must pass gated review and auto-merge after seeing upstream: %+v", wp2)
	}
	if got := strings.TrimSpace(autoGitOK(t, fx.env.repo, "show", "refs/heads/coagents/"+runID+"/mission:src/b.txt")); got != "package WP-2" {
		t.Fatalf("mission src/b.txt mismatch: %q", got)
	}
	if got := strings.TrimSpace(autoGitOK(t, fx.env.repo, "show", "refs/heads/coagents/"+runID+"/mission:src/a.txt")); got != "package WP-1" {
		t.Fatalf("mission src/a.txt mismatch: %q", got)
	}
	// coder.c2 分支必须包含 WP-1 合并提交成为祖先（不是从旧 base 单独分叉）。
	mission := autoGitOK(t, fx.env.repo, "rev-parse", "refs/heads/coagents/"+runID+"/mission")
	wp1Merge := rr.Packages["WP-1"].MergeCommit
	if wp1Merge == "" {
		t.Fatal("WP-1 must have auto merge commit")
	}
	if _, err := autoGit(fx.env.repo, "merge-base", "--is-ancestor", wp1Merge, wp2.ApprovedSHA); err != nil {
		t.Fatalf("WP-2 approved candidate %s must descend from WP-1 merge %s: %v", wp2.ApprovedSHA, wp1Merge, err)
	}
	if _, err := autoGit(fx.env.repo, "merge-base", "--is-ancestor", wp2.ApprovedSHA, mission); err != nil {
		t.Fatalf("WP-2 approved candidate must be ancestor of mission %s: %v", mission, err)
	}
}

// startP7PlanDispatchAutoFixture 与 startP7PlanDispatchFixture 同源，但以 work=auto 启动，
// 覆盖 P7 plan 自动派发 + 自动审阅 + 自动合并整条真实 Engine/git 路径。
func startP7PlanDispatchAutoFixture(t *testing.T, runID string, roles []agent.FrozenRole, runner *scriptedRunner) *p7Fixture {
	t.Helper()
	env := newP7PlanTestEnv(t, runID)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewEngine(Config{Store: st, Runner: runner, MaxRounds: 3})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = e.Close()
		_ = st.Close()
	})
	bindings := make([]agent.SessionBinding, 0, len(roles))
	for _, r := range roles {
		bindings = append(bindings, agent.SessionBinding{
			Member: r.Member, AgentID: r.AgentID, Driver: "fixture",
			SessionID: agent.SessionID("backend-" + string(r.Member)),
			Cwd:       env.initDir, ModelObserved: agent.ModelObserved{EntryVersion: "v1.0.0"},
		})
	}
	sid := "sess-" + runID
	res, err := e.Submit(Command{
		ID: "start-" + runID, SessionID: sid, Kind: CmdSessionStart,
		Payload: mustJSON(StartSessionPayload{
			RunID: runID, Dir: env.repo, Cwd: env.initDir, Repo: env.repo,
			DefaultRole: "analyst", GroupName: "p7-" + runID,
			WorkMerge: "auto", MergeConfig: "auto", MaxRounds: 3,
			FrozenRules: agent.FrozenRules{ID: "fr-" + runID, Merge: "work=auto,main=manual", Roles: roles},
			Bindings:    bindings, UserInput: "请产出 spec.md 与 plan.json", MemberID: "analyst.analyst",
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("start P7 auto fixture %s failed: res=%+v err=%v", runID, res, err)
	}
	return &p7Fixture{t: t, env: env, e: e, st: st, sid: sid, runID: runID, runner: runner, analystStepID: res.StepID}
}

// TestSyncDependentMemberWorktreeBeforeLaunchFailClosed 固化依赖 worktree 快进同步的安全边界：
// 干净且 HEAD 是 mission 祖先时快进到 mission（看到上游文件）；脏 worktree、非规范分支/分离 HEAD、
// 存在未合并本地提交（HEAD 非 mission 祖先）、依赖尚未 published 均拒绝启动并保留原 HEAD/现场。
func TestSyncDependentMemberWorktreeBeforeLaunchFailClosed(t *testing.T) {
	setup := func(t *testing.T) (*Engine, *RunState, *Step, string, string) {
		t.Helper()
		const runID = "run-sync-boundary"
		env := newP7PlanTestEnv(t, runID)
		// 在 initDir 上构造一个模拟“WP-1 已自动合并”的 mission 提交（包含 src/a.txt）。
		autoWrite(t, env.initDir, "src/a.txt", "package WP-1\n")
		autoGitOK(t, env.initDir, "add", ".")
		autoGitOK(t, env.initDir, "commit", "-m", "merged WP-1")
		missionOID := autoGitOK(t, env.initDir, "rev-parse", "HEAD")
		autoGitOK(t, env.repo, "update-ref", env.missionRef, missionOID)
		wt := filepath.Join(env.repo, ".coagents", "worktrees", runID, "coder.c2")
		branch := "coagents/" + runID + "/coder.c2"
		autoGitOK(t, env.repo, "worktree", "add", "-b", branch, wt, env.base)
		e := &Engine{repo: env.repo, missionRef: env.missionRef}
		st := &RunState{
			ID: runID, Repo: env.repo, MissionRef: env.missionRef,
			Packages: map[string]*PackageState{
				"WP-1": {ID: "WP-1", Status: PkgPublished},
				"WP-2": {ID: "WP-2", AutoReview: true, Depends: []string{"WP-1"}},
			},
		}
		step := &Step{StepSpec: StepSpec{
			ID: "step-WP-2-initial", RunID: runID, MemberID: "coder.c2", WorkPackageID: "WP-2",
			Kind: StepKindInitial, Worktree: wt, Cwd: wt,
		}}
		return e, st, step, wt, missionOID
	}

	t.Run("clean ancestor fast-forwards to mission", func(t *testing.T) {
		e, st, step, wt, missionOID := setup(t)
		if err := e.syncDependentMemberWorktreeBeforeLaunch(st, step); err != nil {
			t.Fatalf("clean ancestor worktree must fast-forward: %v", err)
		}
		if got := autoGitOK(t, wt, "rev-parse", "HEAD"); got != missionOID {
			t.Fatalf("worktree HEAD after sync = %s, want mission %s", got, missionOID)
		}
		body, err := os.ReadFile(filepath.Join(wt, "src", "a.txt"))
		if err != nil || strings.TrimSpace(string(body)) != "package WP-1" {
			t.Fatalf("upstream file not visible after sync: body=%q err=%v", body, err)
		}
	})

	t.Run("dirty worktree rejected without moving HEAD", func(t *testing.T) {
		e, st, step, wt, _ := setup(t)
		base := autoGitOK(t, wt, "rev-parse", "HEAD")
		autoWrite(t, wt, "untracked-dirty.txt", "dirty\n")
		err := e.syncDependentMemberWorktreeBeforeLaunch(st, step)
		if err == nil || !strings.Contains(err.Error(), "未提交/未跟踪") {
			t.Fatalf("dirty worktree must be rejected with clear reason: %v", err)
		}
		if got := autoGitOK(t, wt, "rev-parse", "HEAD"); got != base {
			t.Fatalf("dirty worktree HEAD must not move: got %s want %s", got, base)
		}
	})

	t.Run("detached head rejected", func(t *testing.T) {
		e, st, step, wt, _ := setup(t)
		base := autoGitOK(t, wt, "rev-parse", "HEAD")
		autoGitOK(t, wt, "checkout", "--detach", "HEAD")
		err := e.syncDependentMemberWorktreeBeforeLaunch(st, step)
		if err == nil || !strings.Contains(err.Error(), "规范成员分支") {
			t.Fatalf("detached HEAD must be rejected: %v", err)
		}
		if got := autoGitOK(t, wt, "rev-parse", "HEAD"); got != base {
			t.Fatalf("detached HEAD must not move: got %s want %s", got, base)
		}
	})

	t.Run("unmerged local commit rejected", func(t *testing.T) {
		e, st, step, wt, _ := setup(t)
		autoWrite(t, wt, "local-unmerged.txt", "local\n")
		autoGitOK(t, wt, "add", "local-unmerged.txt")
		autoGitOK(t, wt, "commit", "-m", "unmerged local candidate")
		localHead := autoGitOK(t, wt, "rev-parse", "HEAD")
		err := e.syncDependentMemberWorktreeBeforeLaunch(st, step)
		if err == nil || !strings.Contains(err.Error(), "不是 mission") {
			t.Fatalf("non-ancestor HEAD must be rejected: %v", err)
		}
		if got := autoGitOK(t, wt, "rev-parse", "HEAD"); got != localHead {
			t.Fatalf("unmerged local HEAD must be preserved: got %s want %s", got, localHead)
		}
	})

	t.Run("dependency not published rejected", func(t *testing.T) {
		e, st, step, wt, _ := setup(t)
		st.Packages["WP-1"].Status = PkgPassed
		base := autoGitOK(t, wt, "rev-parse", "HEAD")
		err := e.syncDependentMemberWorktreeBeforeLaunch(st, step)
		if err == nil || !strings.Contains(err.Error(), "尚未发布") {
			t.Fatalf("unpublished dependency must be rejected: %v", err)
		}
		if got := autoGitOK(t, wt, "rev-parse", "HEAD"); got != base {
			t.Fatalf("unpublished dependency must not move HEAD: got %s want %s", got, base)
		}
	})

	t.Run("pre-candidate recovery kinds also fast-forward", func(t *testing.T) {
		for _, kind := range []string{StepKindColdStart, StepKindContinue} {
			e, st, step, wt, missionOID := setup(t)
			step.Kind = kind
			if err := e.syncDependentMemberWorktreeBeforeLaunch(st, step); err != nil {
				t.Fatalf("pre-candidate %s recovery must fast-forward: %v", kind, err)
			}
			if got := autoGitOK(t, wt, "rev-parse", "HEAD"); got != missionOID {
				t.Fatalf("%s recovery HEAD=%s, want mission %s", kind, got, missionOID)
			}
		}
	})

	t.Run("post-candidate resume is not fast-forwarded", func(t *testing.T) {
		e, st, step, wt, _ := setup(t)
		base := autoGitOK(t, wt, "rev-parse", "HEAD")
		step.Kind = StepKindResume
		st.Packages["WP-2"].CodeVersion = 1 // 已有候选/已完成写者：不属于首启同步范围
		autoWrite(t, wt, "unmerged-after-candidate.txt", "ahead\n")
		if err := e.syncDependentMemberWorktreeBeforeLaunch(st, step); err != nil {
			t.Fatalf("post-candidate resume must not be touched by first-launch sync: %v", err)
		}
		if got := autoGitOK(t, wt, "rev-parse", "HEAD"); got != base {
			t.Fatalf("post-candidate resume HEAD changed: got %s want %s", got, base)
		}
	})
}

// TestP7SameMemberDependentAutoChainStillCompletes 回归 Round79 已验证过的同成员自动依赖链：
// coder.c1 的 WP-1 自动合并后，WP-2（同成员、depends WP-1、work=auto）仍必须完成；新的快进同步
// 会把共享 worktree 从 WP-1 候选快进到含 WP-1 合并提交的 mission HEAD，WP-2 候选必须以该合并为祖先，
// 最终两包都 published 且 mission 同时含两份 owns 文件。
func TestP7SameMemberDependentAutoChainStillCompletes(t *testing.T) {
	const runID = "run-p7-same-member-auto-sync"
	roles := p7BaseRoles([]string{"c1"}, []string{"r1", "r2"})
	plan := p7PlanJSONReviewAll(true,
		p7PkgSpec{ID: "WP-1", Goal: "实现 A 模块", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		p7PkgSpec{ID: "WP-2", Goal: "实现 B 模块", Owns: []string{"src/b.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}, Assignee: "coder.c1"},
	)
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, map[string]p7TestReviewCfg{
		"WP-1": {Files: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
		"WP-2": {Files: []string{"src/b.txt"}, ACs: []string{"AC-2"}},
	})
	fx := startP7PlanDispatchAutoFixture(t, runID, roles, runner)
	deadline := time.Now().Add(90 * time.Second)
	var rr RunState
	for {
		rr = p7Run(fx.e, runID)
		p1, p2 := rr.Packages["WP-1"], rr.Packages["WP-2"]
		if p1 != nil && p2 != nil && p1.Status == PkgPublished && p2.Status == PkgPublished {
			break
		}
		if rr.NeedsHuman {
			t.Fatalf("same-member automatic dependent chain must not needs-human: reason=%q p1=%+v p2=%+v", rr.Reason, p1, p2)
		}
		if time.Now().After(deadline) {
			t.Fatalf("same-member automatic dependent chain did not reach published: needHuman=%v reason=%q p1=%+v p2=%+v", rr.NeedsHuman, rr.Reason, p1, p2)
		}
		time.Sleep(100 * time.Millisecond)
	}
	wp1, wp2 := rr.Packages["WP-1"], rr.Packages["WP-2"]
	if wp1.MergeCommit == "" || wp2.MergeCommit == "" || !wp2.ReviewPassed {
		t.Fatalf("both same-member packages must auto-merge with gated review: wp1=%+v wp2=%+v", wp1, wp2)
	}
	if _, err := autoGit(fx.env.repo, "merge-base", "--is-ancestor", wp1.MergeCommit, wp2.ApprovedSHA); err != nil {
		t.Fatalf("WP-2 candidate %s must descend from WP-1 merge %s (fast-forward sync): %v", wp2.ApprovedSHA, wp1.MergeCommit, err)
	}
	missionRef := "refs/heads/coagents/" + runID + "/mission"
	for file, want := range map[string]string{"src/a.txt": "package WP-1", "src/b.txt": "package WP-2"} {
		if got := strings.TrimSpace(autoGitOK(t, fx.env.repo, "show", missionRef+":"+file)); got != want {
			t.Fatalf("mission %s = %q, want %q", file, got, want)
		}
	}
}

// TestP7DependentInitialResumeRunsWorktreeSyncBeforeLaunch 回归 Round80 审核 I-1：
// 依赖包 initial 因脏 worktree 被 sync fail-closed 为 needs-human 后，清理现场并通过公开命令
// step.resume 恢复时，新的 StepKindResume 写者仍必须先在 launchStep 同步上游已发布 mission，
// 不得绕过同步直接在旧 coder.c2 worktree（缺 src/a.txt）启动。同时覆盖 launchStep 级失败现场：
// needs-human、stage=sync-dependent-worktree、Runner 0 次、HEAD 仍为 base、无写域预留。
func TestP7DependentInitialResumeRunsWorktreeSyncBeforeLaunch(t *testing.T) {
	const runID = "run-p7-dep-resume-sync"
	roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	plan := p7PlanJSONReviewAll(true,
		p7PkgSpec{ID: "WP-1", Goal: "实现 A 模块", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		p7PkgSpec{ID: "WP-2", Goal: "实现依赖 A 的 B 模块", Owns: []string{"src/b.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}, Assignee: "coder.c2"},
	)
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, map[string]p7TestReviewCfg{
		"WP-1": {Files: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
		"WP-2": {Files: []string{"src/b.txt"}, ACs: []string{"AC-2"}},
	})
	baseFn := runner.fn
	var wp2InitialCalls, wp2ResumeCalls atomic.Int32
	var resumeUpstreamSeen atomic.Bool
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.WorkPackageID == "WP-1" && !spec.ReadOnly && spec.Kind == StepKindInitial {
			// 在 WP-1 持有成员/coder.c2 等依赖期间，给 coder.c2 独立 worktree 放一个未跟踪脏文件，
			// 使 WP-1 合并后 WP-2 initial 的 sync 必然 fail-closed。
			c2wt := filepath.Join(filepath.Dir(spec.Worktree), "coder.c2")
			if err := os.WriteFile(filepath.Join(c2wt, "untracked-dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
				return StepResult{Err: fmt.Errorf("inject coder.c2 dirty file: %w", err), ExitCode: 1, WriteState: WriteUnknown}, nil
			}
		}
		if spec.WorkPackageID == "WP-2" && !spec.ReadOnly && spec.Kind == StepKindInitial {
			wp2InitialCalls.Add(1)
		}
		if spec.WorkPackageID == "WP-2" && !spec.ReadOnly && spec.Kind == StepKindResume {
			wp2ResumeCalls.Add(1)
			body, err := os.ReadFile(filepath.Join(spec.Worktree, "src", "a.txt"))
			if err != nil {
				return StepResult{
					Err:      fmt.Errorf("step.resume 在旧 coder.c2 worktree 启动：看不到 WP-1 merge 的 src/a.txt: %w", err),
					ExitCode: 1, WriteState: WriteUnknown,
				}, nil
			}
			if got := strings.TrimSpace(string(body)); got != "package WP-1" {
				return StepResult{Err: fmt.Errorf("step.resume 看到的上游 src/a.txt 内容不符: %q", got), ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			res, err := baseFn(call, spec, emit)
			if err == nil && res.Err == nil {
				resumeUpstreamSeen.Store(true)
			}
			return res, err
		}
		return baseFn(call, spec, emit)
	}

	fx := startP7PlanDispatchAutoFixture(t, runID, roles, runner)
	wp2StepID := ""
	deadline := time.Now().Add(120 * time.Second)
	for {
		rr := p7Run(fx.e, runID)
		for _, sid := range rr.StepOrder {
			s := rr.Steps[sid]
			if s != nil && s.WorkPackageID == "WP-2" && s.Kind == StepKindInitial {
				wp2StepID = sid
				if s.Status == StepNeedsHuman {
					goto failedInitial
				}
			}
		}
		if rr.NeedsHuman && wp2StepID != "" {
			t.Fatalf("WP-2 initial must fail on sync dirty worktree before Runner: needsHuman=%v reason=%q steps=%+v", rr.NeedsHuman, rr.Reason, rr.Steps[wp2StepID])
		}
		if time.Now().After(deadline) {
			t.Fatalf("WP-2 dirty initial did not reach needs-human: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
		}
		time.Sleep(100 * time.Millisecond)
	}

failedInitial:
	rr := p7Run(fx.e, runID)
	wp2Init := rr.Steps[wp2StepID]
	if wp2Init == nil || wp2Init.Status != StepNeedsHuman || wp2Init.WriteState != WriteNone {
		t.Fatalf("dirty dependent initial must be sync fail-closed needs-human/WriteNone: %+v", wp2Init)
	}
	if !strings.Contains(wp2Init.Err, "未提交/未跟踪") || !strings.Contains(wp2Init.Err, "sync") && !strings.Contains(wp2Init.Err, "同步") {
		t.Fatalf("WP-2 initial needs-human reason must report dirty worktree sync failure: %q", wp2Init.Err)
	}
	if rr.Packages["WP-1"] == nil || rr.Packages["WP-1"].Status != PkgPublished {
		t.Fatalf("WP-1 must have published before WP-2 was attempted: %+v", rr.Packages["WP-1"])
	}
	if got := wp2InitialCalls.Load(); got != 0 {
		t.Fatalf("sync failure must happen before Runner: WP-2 initial runner calls=%d", got)
	}
	if _, ok, err := fx.e.scopes.Tombstone(scopeIntentID(wp2Init)); err != nil || ok {
		t.Fatalf("sync failure must not reserve writer scope: ok=%v err=%v", ok, err)
	}
	foundStage := false
	for _, ev := range p7RunEvents(t, fx.e, runID, "step.failed") {
		if ev.StepID == wp2StepID && strings.Contains(string(ev.Data), "sync-dependent-worktree") {
			foundStage = true
		}
	}
	if !foundStage {
		t.Fatal("step.failed audit for WP-2 initial must carry stage=sync-dependent-worktree")
	}
	c2wt := filepath.Join(filepath.Dir(wp2Init.Worktree), "coder.c2")
	if got := autoGitOK(t, wp2Init.Worktree, "rev-parse", "HEAD"); got != fx.env.base {
		t.Fatalf("failed sync must leave coder.c2 HEAD at base: got %s want %s", got, fx.env.base)
	}
	dirtyPath := filepath.Join(c2wt, "untracked-dirty.txt")
	if err := os.Remove(dirtyPath); err != nil {
		t.Fatalf("clean injected dirty file: %v", err)
	}
	if st := strings.TrimSpace(autoGitOK(t, wp2Init.Worktree, "status", "--porcelain", "--untracked-files=all")); st != "" {
		t.Fatalf("coder.c2 worktree must be clean before resume: %q", st)
	}
	res, err := fx.e.Submit(Command{
		ID: "resume-wp2-after-sync-failure", RunID: runID, Kind: CmdResumeStep,
		Payload: mustJSON(ResumePayload{RunID: runID, StepID: wp2StepID}),
	})
	if err != nil || !res.Accepted || res.Status != "queued" {
		t.Fatalf("step.resume after cleaning dirty worktree must be accepted/queued: res=%+v err=%v", res, err)
	}
	resumeID := res.StepID
	if resumeID == "" {
		t.Fatalf("step.resume must return the new resume step id: %+v", res)
	}
	deadline = time.Now().Add(120 * time.Second)
	for {
		rr = p7Run(fx.e, runID)
		p1, p2 := rr.Packages["WP-1"], rr.Packages["WP-2"]
		if p1 != nil && p2 != nil && p1.Status == PkgPublished && p2.Status == PkgPublished {
			break
		}
		if rs := rr.Steps[resumeID]; rs != nil && (rs.Status == StepFailed || rs.Status == StepNeedsHuman) {
			t.Fatalf("resume writer must sync before running and must not fail on missing upstream: %+v", rs)
		}
		if time.Now().After(deadline) {
			t.Fatalf("step.resume dependent path did not reach both published: needsHuman=%v reason=%q wp2=%+v", rr.NeedsHuman, rr.Reason, rr.Packages["WP-2"])
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := wp2InitialCalls.Load(); got != 0 {
		t.Fatalf("original WP-2 initial Runner calls must remain 0: %d", got)
	}
	if got := wp2ResumeCalls.Load(); got != 1 {
		t.Fatalf("resume Runner calls=%d, want 1", got)
	}
	if !resumeUpstreamSeen.Load() {
		t.Fatal("resume writer never observed WP-1's published src/a.txt after sync")
	}
	wp2 := rr.Packages["WP-2"]
	if wp2.ApprovedSHA == "" || wp2.MergeCommit == "" || !wp2.ReviewPassed {
		t.Fatalf("WP-2 after resume must complete gated review/auto-merge: %+v", wp2)
	}
	if _, err := autoGit(fx.env.repo, "merge-base", "--is-ancestor", rr.Packages["WP-1"].MergeCommit, wp2.ApprovedSHA); err != nil {
		t.Fatalf("resume candidate %s must descend from WP-1 merge %s: %v", wp2.ApprovedSHA, rr.Packages["WP-1"].MergeCommit, err)
	}
	missionRef := "refs/heads/coagents/" + runID + "/mission"
	for file, want := range map[string]string{"src/a.txt": "package WP-1", "src/b.txt": "package WP-2"} {
		if got := strings.TrimSpace(autoGitOK(t, fx.env.repo, "show", missionRef+":"+file)); got != want {
			t.Fatalf("mission %s = %q, want %q", file, got, want)
		}
	}
}
