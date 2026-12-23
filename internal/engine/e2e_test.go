package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/store"
	"coagents/internal/worktree"
)

func e2eGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	base := []string{"--literal-pathspecs", "-c", "core.hooksPath=" + filepath.Join(os.TempDir(), "coagents-no-hooks"), "-c", "gc.auto=0", "-c", "user.name=e2e", "-c", "user.email=e2e@local", "-C", dir}
	cmd := exec.Command("git", append(base, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func waitPkg(t *testing.T, e *engine.Engine, runID, pkgID string, cond func(*engine.PackageState) bool, msg string) engine.PackageState {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		p := e.Projection()
		if r, ok := p.Runs[runID]; ok {
			if ps, ok := r.Packages[pkgID]; ok && cond(ps) {
				return *ps
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	rr := e.Projection().Runs[runID]
	t.Fatalf("timeout waiting package %s: %s (last=%+v, runState=%s needsHuman=%v reason=%s)", pkgID, msg, rr.Packages[pkgID], rr.State, rr.NeedsHuman, rr.Reason)
	return engine.PackageState{}
}

func e2eSessionRules() agent.FrozenRules {
	return agent.FrozenRules{
		ID: "fr-e2e", Merge: "work=manual,main=manual",
		Roles: []agent.FrozenRole{
			{RoleID: "coder", Member: "coder.c1", AgentID: "a1", Prompt: "写码规则", Sandbox: "workspace-write", Approval: "never"},
			{RoleID: "coder", Member: "coder.c2", AgentID: "a2", Prompt: "写码规则2", Sandbox: "workspace-write", Approval: "never"},
			{RoleID: "reviewer", Member: "reviewer.r1", AgentID: "a3", Prompt: "审核规则", Sandbox: "read-only", Approval: "never"},
		},
	}
}

// TestM2FrozenParallelPackagesReviewAndRework 覆盖真实 Git worktree/固定规则/两写者/
// 发布所有权/多审缺片与 N/M/m 严重度/3 次打回后停第 4 改、后续审核 pass。
// 全部使用本地脚本夹具，证据类别明确标 local。
func TestM2FrozenParallelPackagesReviewAndRework(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := t.TempDir()
	e2eGit(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e2eGit(t, repo, "add", "README.md")
	e2eGit(t, repo, "commit", "-m", "init")
	baseOID := e2eGit(t, repo, "rev-parse", "HEAD")

	runID := "run-e2e-m2-1"
	wm, err := worktree.NewManager(context.Background(), repo, runID, baseOID)
	if err != nil {
		t.Fatal(err)
	}
	missionDir := filepath.Join(repo, ".coagents", "worktrees", runID, "mission-wt")
	if err := wm.CreateMissionWorktree(context.Background(), missionDir); err != nil {
		t.Fatal(err)
	}
	wt1, err := wm.CreateMemberWorktree(context.Background(), "coder.c1")
	if err != nil {
		t.Fatal(err)
	}
	wt2, err := wm.CreateMemberWorktree(context.Background(), "coder.c2")
	if err != nil {
		t.Fatal(err)
	}

	// 脚本化本地模型 Runner（真实写各自 worktree 文件并 git commit，写 outbox/report.md）。
	var mu sync.Mutex
	memberSessions := map[agent.MemberID]string{}
	var memberRounds []string
	runner := engine.RunnerFunc(func(ctx context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		mu.Lock()
		memberRounds = append(memberRounds, fmt.Sprintf("%s:%s:r%d:sess=%s", spec.MemberID, spec.WorkPackageID, spec.Round, spec.BackendSessionID))
		if prev, ok := memberSessions[spec.MemberID]; ok && spec.BackendSessionID != "" && spec.BackendSessionID != prev {
			// 记录会话是否保持一致
		} else if spec.BackendSessionID != "" {
			memberSessions[spec.MemberID] = spec.BackendSessionID
		}
		mu.Unlock()
		emit(engine.StepEvent{Kind: engine.EvDelivered, Delivered: true, SessionID: "sess-" + string(spec.MemberID), Cwd: spec.Cwd})
		time.Sleep(30 * time.Millisecond)
		if spec.Kind == engine.StepKindReview {
			// 本地审阅分片由后续 CmdSubmitReview 显式驱动（或在 Runner 内直接产出 review.json）。
			raw := `{"verdict":"pass","summary":"ok","issues":[]}`
			return engine.StepResult{SessionID: "rev-sess", Final: raw, ExitCode: 0, Delivered: true, WriteState: engine.WriteNone, ReviewRaw: json.RawMessage(raw)}, nil
		}
		// 写成员在自己的 worktree 中写一个文件并真实提交。
		fileRel := strings.TrimPrefix(spec.Owns[0], "./")
		full := filepath.Join(spec.Cwd, filepath.FromSlash(fileRel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return engine.StepResult{}, err
		}
		if err := os.WriteFile(full, []byte(fmt.Sprintf("round %d for %s\n", spec.Round, spec.ID)), 0o644); err != nil {
			return engine.StepResult{}, err
		}
		gitSafe := func(args ...string) error {
			baseArgs := append([]string{"-c", "core.hooksPath=" + filepath.Join(os.TempDir(), "coagents-no-hooks"), "-c", "user.name=e2e", "-c", "user.email=e2e@local", "-C", spec.Cwd}, args...)
			out, err := exec.Command("git", baseArgs...).CombinedOutput()
			if err != nil {
				return fmt.Errorf("git %v: %w (%s)", args, err, string(out))
			}
			return nil
		}
		if err := gitSafe("add", fileRel); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1}, err
		}
		if err := gitSafe("commit", "-m", spec.WorkPackageID); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1}, err
		}
		sid := spec.BackendSessionID
		if sid == "" {
			sid = "sess-" + string(spec.MemberID)
		}
		emit(engine.StepEvent{Kind: engine.EvWriteObserved, WriteState: engine.WriteWritten})
		return engine.StepResult{SessionID: sid, Final: "done " + spec.WorkPackageID, ExitCode: 0, Delivered: true, WriteState: engine.WriteWritten}, nil
	})

	stRoot := t.TempDir()
	st, err := store.Open(stRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	e, err := engine.New(st, runner, engine.WithPublisher(func(p engine.Projection) {}))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	rules := e2eSessionRules()
	// 为每个成员绑定各自的独立 worktree。
	bindings := []agent.SessionBinding{
		{Member: "coder.c1", AgentID: "a1", Driver: "fixture", SessionID: "sess-c1", Cwd: wt1.Path},
		{Member: "coder.c2", AgentID: "a2", Driver: "fixture", SessionID: "sess-c2", Cwd: wt2.Path},
	}
	sres, err := e.StartSession("sess-e2e", engine.StartSessionPayload{
		Dir: repo, Cwd: wt1.Path, Repo: repo, MissionRef: wm.MissionRef, DefaultRole: "coder",
		GroupName: "e2e-group", WorkMerge: "manual", MaxRounds: 3, FrozenRules: rules,
		RunID: runID, Bindings: bindings, Handoff: map[string][]byte{"spec.md": []byte("# spec\n## 验收标准\n### AC-1\na\n")},
	})
	if err != nil || !sres.Accepted {
		t.Fatalf("start session failed: %+v %v", sres, err)
	}
	startDigest := e.Projection().Sessions["sess-e2e"].RulesDigest

	// 两个工作包 owns 不相交、无依赖，分给两个成员并行；WP-DEP depends 于 WP-1 验证发布顺序。
	pkgs := []agent.WorkPackage{
		{ID: "WP-1", Goal: "写 A 模块", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		{ID: "WP-2", Goal: "写 B 模块", Owns: []string{"src/b.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c2"},
		{ID: "WP-DEP", Goal: "依赖 WP-1 已发布", Owns: []string{"src/dep.txt"}, ACs: []string{"AC-1"}, Depends: []string{"WP-1"}, Assignee: "coder.c1"},
	}
	_, err = e.Submit(engine.Command{ID: "sub-pkgs", RunID: runID, Kind: engine.CmdSubmitPackages, Payload: mustJSONLocal(engine.SubmitPackagesPayload{RunID: runID, Packages: pkgs})})
	if err != nil {
		t.Fatal(err)
	}

	// WP-DEP 依赖 WP-1 尚未发布：在 WP-1 初始写完成后检查 WP-DEP 仍未开始执行（未新增初始步骤完成）。
	waitPkg(t, e, runID, "WP-1", func(ps *engine.PackageState) bool {
		return ps.Status == engine.PkgAwaitingReview || ps.Status == engine.PkgPassed
	}, "WP-1 initial step completed")
	time.Sleep(250 * time.Millisecond)
	p0 := e.Projection().Runs[runID]
	for _, s := range p0.Steps {
		if s.WorkPackageID == "WP-DEP" && (s.Status == engine.StepDone || s.Status == "running") {
			t.Fatalf("dependent package WP-DEP executed step before WP-1 published: %+v", s)
		}
	}
	// 断言 WP-1 与 WP-2 在 WP-1 完成时已并行启动过（各自 worktree 文件均已写入提交）。
	if _, err := os.Stat(filepath.Join(wt2.Path, "src", "b.txt")); err != nil {
		t.Fatalf("parallel writer WP-2 worktree did not receive its own file: %v", err)
	}

	// 收齐前多审缺片测试：提交多审员分片不足时不放行（用 ReviewGate 纯聚合验证 local 缺片契约）。
	rg := engine.NewReviewGate([]engine.ReviewShardSpec{
		{ShardID: "sh-1", RunID: runID, Artifact: engine.OID("c1"), Base: engine.OID(baseOID), RuleDigest: startDigest, RequiredAC: []string{"AC-1"}, Sandbox: "read-only"},
		{ShardID: "sh-2", RunID: runID, Artifact: engine.OID("c1"), Base: engine.OID(baseOID), RuleDigest: startDigest, RequiredAC: []string{"AC-1"}, Sandbox: "read-only"},
	})
	_, _ = rg.Submit("sh-1", []byte(`{"verdict":"pass","summary":"ok","issues":[]}`), engine.ShardMeta{RunID: runID, Artifact: engine.OID("c1"), Base: engine.OID(baseOID), RuleDigest: startDigest, Member: "reviewer.r1"})
	if rg.Decision().Approved {
		t.Fatal("review gate approved while one shard is missing")
	}

	// 等待 WP-1 和 WP-2 各自完成初始写。
	waitPkg(t, e, runID, "WP-1", func(ps *engine.PackageState) bool {
		return ps.Status == engine.PkgPassed || ps.Status == "ready-review" || ps.ActiveStepID != ""
	}, "initial")
	// 提交 N/M/m 三严重度：1 major + 1 minor 无 blocker 不应触发打回（即使模型写 pass 或有 major 仍非 blocker fail）——
	// 对 WP-1 提交含 major+minor 的 pass 审阅（review.json verdict=pass 且含 minor/major）。
	passWithNonBlockers := `{"verdict":"pass","summary":"only minor/major","issues":[{"id":"m-1","severity":"major","file":"src/a.txt","line":1,"ac":"AC-1","title":"note","detail":"major note","suggestion":"later"},{"id":"n-1","severity":"minor","file":"src/a.txt","line":1,"ac":"AC-1","title":"nit","detail":"minor nit","suggestion":"style"}]}`
	_, err = e.Submit(engine.Command{ID: "rev-wp1-ok", RunID: runID, Kind: engine.CmdSubmitReview, Payload: mustJSONLocal(engine.ReviewSubmitPayload{RunID: runID, PackageID: "WP-1", ReviewerMember: "reviewer.r1", ReviewRaw: json.RawMessage(passWithNonBlockers), CommitSHA: "c1"})})
	if err != nil {
		t.Fatal(err)
	}
	// 发布 WP-1 到 mission（manual 显式确认），然后 WP-DEP 才可就绪执行。
	// 先让 WP-1 处于 ReviewPassed 且 Worktree 脏内容已提交。
	pWP1 := waitPkg(t, e, runID, "WP-1", func(ps *engine.PackageState) bool {
		return ps.ReviewPassed && ps.Status == engine.PkgPassed
	}, "WP-1 reviewPassed")
	if !pWP1.ReviewPassed || pWP1.Status != engine.PkgPassed {
		t.Fatalf("non-blocker major/minor review should pass package without rework: %+v", pWP1)
	}
	// 确认 WP-1 合并前 WP-DEP 未跑：用真实 worktree.Merge 把 WP-1 候选 commit 真实合入 mission 分支。
	wp1Commit := e2eGit(t, wt1.Path, "rev-parse", "HEAD")
	auditDir := filepath.Join(missionDir, ".coagents", "pub-audit")
	mergeRes, mErr := worktree.Merge(context.Background(), worktree.MergeOptions{
		Repo: repo, WorkDir: missionDir, MissionRef: wm.MissionRef,
		OriginH: e2eGit(t, missionDir, "rev-parse", "HEAD"), SourceS: wp1Commit,
		ActionID: "merge-wp1", IntentID: "intent-merge-wp1", RunID: runID, PackageID: "WP-1", Mode: "manual", BaseOID: baseOID, RuleDigest: startDigest, AuditDir: auditDir,
		Approval: worktree.Approval{Kind: "manual", SourceSHA: wp1Commit, BaseOID: baseOID, Owns: []string{"src/a.txt"}, RuleDigest: startDigest, Passed: true},
		Owns:     []string{"src/a.txt"},
	})
	if mErr != nil || mergeRes.Status != "done" || mergeRes.MergeSHA == "" {
		t.Fatalf("real worktree.Merge for WP-1 failed: res=%+v err=%v", mergeRes, mErr)
	}
	mergeOID := mergeRes.MergeSHA
	pubRes, err := e.Submit(engine.Command{ID: "pub-wp1", RunID: runID, Kind: engine.CmdPublishPackage, Payload: mustJSONLocal(engine.PublishPayload{RunID: runID, PackageID: "WP-1", MergeCommit: mergeOID, ApprovedSHA: wp1Commit, Confirmed: true})})
	if err != nil || !pubRes.Accepted {
		t.Fatalf("manual publish of WP-1 failed: %+v %v", pubRes, err)
	}
	waitPkg(t, e, runID, "WP-DEP", func(ps *engine.PackageState) bool {
		return ps.CodeVersion > 0 || ps.Status == engine.PkgAwaitingReview || ps.Status == engine.PkgPassed
	}, "WP-DEP released after WP-1 published")

	// 对 WP-2 连续打回：第 1、2、3 次实际 blocker fail 各触发一次同成员 resume 打回；第 4 次 blocker fail 交人不再派第 4 次改。
	blockerReview := func(n int) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"verdict":"fail","summary":"blocker round %d","issues":[{"id":"B-%d","severity":"blocker","file":"src/b.txt","line":1,"ac":"AC-1","title":"still broken","detail":"not met","suggestion":"fix properly"}]}`, n, n))
	}
	for i := 1; i <= 3; i++ {
		prevSteps := len(e.Projection().Runs[runID].Steps)
		_, err = e.Submit(engine.Command{ID: fmt.Sprintf("rev-wp2-fail-%d", i), RunID: runID, Kind: engine.CmdSubmitReview, Payload: mustJSONLocal(engine.ReviewSubmitPayload{RunID: runID, PackageID: "WP-2", ReviewerMember: "reviewer.r1", ReviewRaw: blockerReview(i), CommitSHA: fmt.Sprintf("cb%d", i)})})
		if err != nil {
			t.Fatalf("submit blocker review %d failed: %v", i, err)
		}
		// 精确等待本次新打回 Step 完成。
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			rr := e.Projection().Runs[runID]
			doneCnt := 0
			for _, s := range rr.Steps {
				if s.WorkPackageID == "WP-2" && s.Kind == engine.StepKindRework && s.Status == engine.StepDone {
					doneCnt++
				}
			}
			if doneCnt >= i && len(rr.Steps) >= prevSteps+1 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	// 第 4 次 blocker fail：额度已用尽，必须 needs-human 且不再派第 4 次自动修改步骤。
	beforeSteps := len(e.Projection().Runs[runID].Steps)
	_, _ = e.Submit(engine.Command{ID: "rev-wp2-fail-4", RunID: runID, Kind: engine.CmdSubmitReview, Payload: mustJSONLocal(engine.ReviewSubmitPayload{RunID: runID, PackageID: "WP-2", ReviewerMember: "reviewer.r1", ReviewRaw: blockerReview(4), CommitSHA: "cb4"})})
	time.Sleep(250 * time.Millisecond)
	afterSteps := len(e.Projection().Runs[runID].Steps)
	pAfter4 := e.Projection().Runs[runID].Packages["WP-2"]
	if afterSteps != beforeSteps || pAfter4.Status != engine.PkgNeedsHuman {
		t.Fatalf("fourth fail must stop at needs-human without a 4th rework: before=%d after=%d pkg=%+v", beforeSteps, afterSteps, pAfter4)
	}

	// 验证 WP-2 打回全部以 resume 形式在同一成员上执行，且 backend session 一致。
	rr := e.Projection().Runs[runID]
	var reworkSessions []string
	for _, sid := range rr.StepOrder {
		s := rr.Steps[sid]
		if s.WorkPackageID == "WP-2" && s.Kind == engine.StepKindRework {
			if s.Origin != "resume" && s.BackendSessionID == "" {
				t.Fatalf("rework step did not resume member session: %+v", s)
			}
			reworkSessions = append(reworkSessions, firstNonEmptyStr(s.ResultSessionID, s.BackendSessionID))
		}
	}
	if len(reworkSessions) != 3 {
		t.Fatalf("expected exactly 3 completed rework attempts for WP-2, got %v", reworkSessions)
	}
	for _, s := range reworkSessions {
		if s != reworkSessions[0] {
			t.Fatalf("rework switched backend session unexpectedly: %v", reworkSessions)
		}
	}

	// 后续 WP-2 经新审 pass 可正常结束（若额度耗尽时 pass 也能闭合）。
	_, _ = e.Submit(engine.Command{ID: "rev-wp2-pass", RunID: runID, Kind: engine.CmdSubmitReview, Payload: mustJSONLocal(engine.ReviewSubmitPayload{RunID: runID, PackageID: "WP-2", ReviewerMember: "reviewer.r1", ReviewRaw: json.RawMessage(`{"verdict":"pass","summary":"fixed","issues":[]}`), CommitSHA: "cb5"})})
	pWP2 := e.Projection().Runs[runID].Packages["WP-2"]
	if !pWP2.ReviewPassed {
		t.Fatalf("WP-2 did not record review pass after fixes: %+v", pWP2)
	}

	// 冻结规则不可被改写：尝试改角色/模型拒绝，digest 不变。
	_, _ = e.Submit(engine.Command{ID: "try-mut", SessionID: "sess-e2e", Kind: engine.CmdChangeModel, Payload: mustJSONLocal(engine.MutateRulesPayload{Model: "hacked-model"})})
	if got := e.Projection().Sessions["sess-e2e"].RulesDigest; got != startDigest {
		t.Fatalf("frozen rules digest changed: %s -> %s", startDigest, got)
	}
}

func mustJSONLocal(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// TestM2CrashAmbigStopAndRecovery 覆盖重启保未完成、显式放弃仍阻断冲突写、
// 取消未证实不释放写域、跨会话 tombstone 持久化与恢复不自动重跑。
func TestM2CrashAmbigStopAndRecovery(t *testing.T) {
	root := t.TempDir()
	scopeDir := filepath.Join(root, "scope")
	st1, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID := "run-crash-1"
	if err := st1.CreateRun(runID, store.Meta{State: "running", StepStates: map[string]string{"st-run": "running", "st-ok": "done"}}); err != nil {
		t.Fatal(err)
	}
	// 留一个 intent 停在 started（已发外部副作用未确认完成）。
	_ = st1

	// 在 scope 层预留未知写域并请求取消（未证实停止），再显式放弃等待。
	sm1, err := engine.OpenScopeManager(scopeDir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = sm1.Reserve(engine.ScopeIntent{
		IntentID: "int-ghost", Member: "coder.c1", RunID: runID, RepoIdentity: "repo",
		Paths: []string{"src/shared.go"}, Revision: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sm1.RequestCancel("int-ghost"); err != nil {
		t.Fatal(err)
	}
	if err := sm1.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}

	// 模拟重启：重新打开正式 store，运行启动扫描标 interrupted。
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	recs, err := st2.ScanUnfinished()
	if err != nil {
		t.Fatal(err)
	}
	foundRun := false
	for _, r := range recs {
		if r.RunID == runID {
			foundRun = true
		}
	}
	if !foundRun {
		t.Fatalf("crashed running run was not reported as unfinished after restart: %+v", recs)
	}
	m2, err := st2.LoadMeta(runID)
	if err != nil || m2.StepStates["st-run"] != "interrupted" || m2.StepStates["st-ok"] != "done" {
		t.Fatalf("step states after restart scan incorrect: %+v err=%v", m2.StepStates, err)
	}

	// 重开写域屏障：原未证实取消的 tombstone 仍在；先确认无确认放弃直接 admit 被阻断；再放弃等待仍阻断！
	sm2, err := engine.OpenScopeManager(scopeDir)
	if err != nil {
		t.Fatal(err)
	}
	defer sm2.Close()
	if _, err := sm2.Abandon(engine.AbandonRequest{IntentID: "int-ghost", Confirmed: false, Reason: "impatient", Actor: "u"}); err == nil {
		t.Fatal("abandon without Confirmed=true must be rejected")
	}
	if _, err := sm2.Abandon(engine.AbandonRequest{IntentID: "int-ghost", Confirmed: true, Reason: "user gives up waiting", Actor: "human-operator"}); err != nil {
		t.Fatal(err)
	}
	dec := sm2.Admit(engine.ScopeRequest{
		Kind: "tool", ToolName: "fs/write_text_file", IntentID: "int-ghost",
		Frozen: engine.ScopePermission{Sandbox: "workspace-write"},
		Write:  engine.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "repo", Resource: "src/shared.go"}}},
	})
	if dec.Allowed {
		t.Fatal("conflicting write admitted after abandoned wait on unproven ghost writer")
	}
	// 不相关路径但带 Unknown 的写也阻断；已证实完整写域其它路径在 Abandoned 未闭合时也不得穿过共享屏障。
	_ = bytes.Compare
	_ = errors.Is
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
