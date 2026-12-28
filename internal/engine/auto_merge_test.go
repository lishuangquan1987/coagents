package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
	"coagents/internal/worktree"
)

// autoGit 在测试夹具中执行真实 git 命令；不调用 t.Fatal，便于 Runner goroutine 复用。
func autoGit(dir string, args ...string) (string, error) {
	// 本机 Windows 高负载下 git.exe 偶发把 R6016(runtime) 噪声混入输出；这是已登记的环境抖动，
	// 仅对本测试夹具的实时 git 子进程做有限重试，不掩盖真实非零退出或对象/权限错误。
	var lastOut string
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		out, err := autoGitOnce(dir, args...)
		if !autoGitNoisyText(out) && (err == nil || !autoGitNoisyText(err.Error())) {
			return out, err
		}
		// 退出码 0 表示命令已经成功；噪声只污染了捕获输出（如 rev-parse 的 OID 或 commit 摘要）。
		// 剥离噪声行后按成功返回，绝不对已成功的写命令（commit/add 等）重试：对已成功 commit 的
		// 第二次调用只会得到 nothing to commit，反而制造假失败。
		if err == nil {
			return autoGitStripNoise(out), nil
		}
		lastOut, lastErr = out, err
		time.Sleep(20 * time.Millisecond)
	}
	return lastOut, lastErr
}

// autoGitNoisyText 识别本机已登记的 Windows git.exe 环境噪声；只用于测试夹具重试/输出清洗，不参与产品判断。
func autoGitNoisyText(s string) bool {
	return strings.Contains(s, "R6016") ||
		strings.Contains(s, "not enough space for thread data") ||
		strings.Contains(s, "0xe06d7363")
}

// autoGitStripNoise 删除噪声行（R6016 运行时/线程空间噪声、0xe06d7363 退出噪声可能混入输出的行），
// 保留命令成功的真实输出（如完整 OID）；不做任何语义改写。
func autoGitStripNoise(out string) string {
	out = strings.ReplaceAll(out, "\r\n", "\n")
	out = strings.ReplaceAll(out, "\r", "\n")
	kept := make([]string, 0, strings.Count(out, "\n")+1)
	for _, line := range strings.Split(out, "\n") {
		if autoGitNoisyText(line) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func autoGitOnce(dir string, args ...string) (string, error) {
	base := []string{
		"--literal-pathspecs", "-C", dir,
		"-c", "core.hooksPath=" + filepath.Join(os.TempDir(), "coagents-auto-merge-no-hooks"),
		"-c", "core.autocrlf=false",
		"-c", "gc.auto=0",
		"-c", "commit.gpgSign=false",
		"-c", "user.name=auto-merge-test", "-c", "user.email=auto-merge-test@local",
	}
	cmd := exec.Command("git", append(base, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	raw := strings.TrimSpace(string(out))
	if err != nil {
		// 把原始输出一并交给 autoGit：进程异常/噪声时常带有本次调用真实输出（如正确 OID），
		// autoGit 才能识别噪声并重试；错误文本与旧格式完全一致。
		return raw, fmt.Errorf("git %v: %w (%s)", args, err, raw)
	}
	return raw, nil
}

func autoGitOK(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := autoGit(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func autoWrite(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

type autoMergeEnv struct {
	repo       string
	base       string
	runID      string
	missionDir string
	missionRef string
	wtPath     string
}

// newAutoMergeEnv 只准备真实仓库与成员 worktree（手工 git worktree add），不预建 mission 分支或 mission-wt：
// mission 分支与工作树必须由 Engine 的 run 初始化路径真实创建。
func newAutoMergeEnv(t *testing.T, runID string, baseFiles map[string]string) *autoMergeEnv {
	t.Helper()
	repo := t.TempDir()
	autoGitOK(t, repo, "init", "-b", "main")
	files := map[string]string{"README.md": "base\n"}
	for rel, content := range baseFiles {
		files[rel] = content
	}
	for rel, content := range files {
		autoWrite(t, repo, rel, content)
	}
	autoGitOK(t, repo, "add", ".")
	autoGitOK(t, repo, "commit", "-m", "base commit")
	base := autoGitOK(t, repo, "rev-parse", "HEAD")

	missionRef := "refs/heads/coagents/" + runID + "/mission"
	missionDir := filepath.Join(repo, ".coagents", "worktrees", runID, "mission-wt")
	wtPath := filepath.Join(repo, ".coagents", "worktrees", runID, "coder.c1")
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		t.Fatal(err)
	}
	autoGitOK(t, repo, "worktree", "add", "-b", "coagents/"+runID+"/coder.c1", wtPath, base)
	return &autoMergeEnv{
		repo: repo, base: base, runID: runID,
		missionDir: missionDir, missionRef: missionRef, wtPath: wtPath,
	}
}

// autoStartEngineOn 在指定 store root 上启动 Engine 与会话；repo 为空时模拟缺少 mission 上下文。
// 返回值包含 *store.Store 以便崩溃重放测试显式关闭后重开。
func autoStartEngineOn(t *testing.T, env *autoMergeEnv, root, workMerge, rulesMerge, repo, missionRef string, runner Runner, extraCoders ...string) (*Engine, string, *store.Store) {
	t.Helper()
	if root == "" {
		root = t.TempDir()
	}
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewEngine(Config{Store: st, Runner: runner, MaxRounds: 3})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	coderIDs := append([]string{"coder.c1"}, extraCoders...)
	fr, bindings := defaultTestRoles(t, coderIDs...)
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
			RunID: env.runID, Dir: env.repo, Cwd: env.wtPath, Repo: repo, MissionRef: missionRef,
			DefaultRole: "coder", GroupName: "grp-" + env.runID,
			WorkMerge: workMerge, MergeConfig: workMerge, MaxRounds: 3,
			FrozenRules: agent.FrozenRules{ID: "fr-" + env.runID, Merge: rulesMerge, Roles: fr},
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

func startAutoMergeEngine(t *testing.T, env *autoMergeEnv, workMerge, rulesMerge, missionRef string, runner Runner, extraCoders ...string) (*Engine, string) {
	t.Helper()
	e, sid, st := autoStartEngineOn(t, env, "", workMerge, rulesMerge, env.repo, missionRef, runner, extraCoders...)
	t.Cleanup(func() {
		_ = e.Close()
		_ = st.Close()
	})
	return e, sid
}

// autoWriterRunner 在真实成员 worktree 写入、git add 并提交，返回 WriteState=written。
func autoWriterRunner(relFor func(StepSpec) string, dataFor func(StepSpec) string) *scriptedRunner {
	r := &scriptedRunner{}
	r.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		rel := strings.TrimPrefix(relFor(spec), "./")
		full := filepath.Join(spec.Cwd, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
		}
		if err := os.WriteFile(full, []byte(dataFor(spec)), 0o644); err != nil {
			return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
		}
		if _, err := autoGit(spec.Cwd, "add", rel); err != nil {
			return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
		}
		if _, err := autoGit(spec.Cwd, "commit", "-m", "commit "+spec.WorkPackageID); err != nil {
			return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
		}
		sid := spec.BackendSessionID
		if sid == "" {
			sid = "sess-" + string(spec.MemberID)
		}
		return StepResult{SessionID: sid, Final: "done " + spec.WorkPackageID, ExitCode: 0, Delivered: true, WriteState: WriteWritten}, nil
	}
	return r
}

func autoNormalRunner() *scriptedRunner {
	return autoWriterRunner(
		func(spec StepSpec) string {
			if len(spec.Owns) > 0 {
				return spec.Owns[0]
			}
			return "src/a.txt"
		},
		func(spec StepSpec) string {
			if spec.Kind == StepKindRework {
				return "package " + spec.WorkPackageID + " rework\n"
			}
			return "package " + spec.WorkPackageID + "\n"
		},
	)
}

func autoShardSpecs(pkgID, member string, count int, acs ...string) []ReviewShardSpec {
	if len(acs) == 0 {
		acs = []string{"AC-1"}
	}
	out := make([]ReviewShardSpec, 0, count)
	for i := 1; i <= count; i++ {
		out = append(out, ReviewShardSpec{
			ShardID:    fmt.Sprintf("%s-sh-%d", pkgID, i),
			Member:     agent.MemberID(member),
			RequiredAC: append([]string(nil), acs...),
			Sandbox:    agent.SandboxPolicy("read-only"),
		})
	}
	return out
}

func autoSubmitPackages(t *testing.T, e *Engine, runID string, shards map[string][]ReviewShardSpec, pkgs ...agent.WorkPackage) {
	t.Helper()
	_, err := e.Submit(Command{
		ID: "pkgs-" + runID + "-" + pkgs[0].ID, RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{RunID: runID, Packages: pkgs, ReviewShards: shards}),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func autoWaitPkgStatus(t *testing.T, e *Engine, runID, pkgID, want string) PackageState {
	t.Helper()
	waitCond(t, 30*time.Second, "package "+pkgID+" status "+want, func() bool {
		return pkgFromProj(e.Projection(), runID, pkgID).Status == want
	})
	return pkgFromProj(e.Projection(), runID, pkgID)
}

func autoRuleDigest(t *testing.T, e *Engine, runID string) string {
	t.Helper()
	sid := "sess-" + runID
	if s, ok := e.Projection().Sessions[sid]; ok && s.RulesDigest != "" {
		return s.RulesDigest
	}
	// Continue 等场景 session ID 不固定时回退到任意当前会话摘要。
	for _, s := range e.Projection().Sessions {
		if s.RulesDigest != "" {
			return s.RulesDigest
		}
	}
	t.Fatal("no frozen session rules digest available")
	return ""
}

func autoTestAuditBase(t *testing.T, env *autoMergeEnv, cand string) string {
	t.Helper()
	missionHead := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
	return autoGitOK(t, env.repo, "merge-base", missionHead, cand)
}

func autoTestMeta(t *testing.T, env *autoMergeEnv, e *Engine, runID, reviewer, cand string, acs, files []string) ShardMeta {
	t.Helper()
	if len(files) == 0 {
		files = []string{"src/a.txt"}
	}
	if len(acs) == 0 {
		acs = []string{"AC-1"}
	}
	covered := make([]Coverage, 0, len(acs))
	for _, ac := range acs {
		covered = append(covered, Coverage{
			AC: ac, SourceRef: files[0] + ":1-1",
			SpanDigest: "sha256:test-span-" + ac, Complete: true,
		})
	}
	return ShardMeta{
		RunID: runID, Member: agent.MemberID(reviewer),
		Artifact: OID(cand), Base: OID(autoTestAuditBase(t, env, cand)),
		RuleDigest:      autoRuleDigest(t, e, runID),
		RequiredAC:      append([]string(nil), acs...),
		Covered:         covered,
		RequiredFiles:   append([]string(nil), files...),
		OwnedExact:      append([]string(nil), files...),
		Dependencies:    []agent.DomainKey{},
		RequiredDomains: []agent.DomainKey{},
		Toolchain:       "go1.27.3",
		Source:          "review",
	}
}

func autoSubmitShardRaw(t *testing.T, e *Engine, runID, pkgID, shardID, reviewer, commitSHA string, raw json.RawMessage, meta ShardMeta, cmdID string) CommandResult {
	t.Helper()
	res, err := e.Submit(Command{
		ID: cmdID, RunID: runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{
			RunID: runID, PackageID: pkgID, ReviewerMember: agent.MemberID(reviewer),
			ReviewRaw: raw, CommitSHA: commitSHA, ShardID: shardID, ShardMeta: meta,
		}),
	})
	if err != nil {
		t.Fatalf("submit shard %s (%s): %v (res=%+v)", shardID, cmdID, err, res)
	}
	return res
}

func autoSubmitAllShards(t *testing.T, env *autoMergeEnv, e *Engine, runID, pkgID, reviewer, cand string, specs []ReviewShardSpec, meta ShardMeta, cmdPrefix string) CommandResult {
	t.Helper()
	var last CommandResult
	for i, spec := range specs {
		last = autoSubmitShardRaw(t, e, runID, pkgID, spec.ShardID, reviewer, cand, passReviewJSON(), meta, fmt.Sprintf("%s-%d", cmdPrefix, i+1))
		if i < len(specs)-1 && last.Status == PkgPublished {
			t.Fatalf("仅提交 %d/%d 个必需分片不得发布: %+v", i+1, len(specs), last)
		}
	}
	return last
}

// autoSubmitLegacyReview 走旧单审路径（仅用于 manual 或验证无真实分片门的 auto 不自动合并）。
func autoSubmitLegacyReview(t *testing.T, e *Engine, runID, pkgID, reviewer, commitSHA, cmdID string) CommandResult {
	t.Helper()
	res, err := e.Submit(Command{
		ID: cmdID, RunID: runID, Kind: CmdSubmitReview,
		Payload: mustJSON(ReviewSubmitPayload{
			RunID: runID, PackageID: pkgID, ReviewerMember: agent.MemberID(reviewer),
			ReviewRaw: passReviewJSON(), CommitSHA: commitSHA,
		}),
	})
	if err != nil {
		t.Fatalf("submit legacy review %s: %v (res=%+v)", cmdID, err, res)
	}
	return res
}

func autoMergeCount(t *testing.T, repo, ref string) string {
	t.Helper()
	return autoGitOK(t, repo, "rev-list", "--merges", "--count", ref)
}

func autoWriterIntentID(t *testing.T, e *Engine, runID, pkgID string) string {
	t.Helper()
	run := e.Projection().Runs[runID]
	for _, id := range run.StepOrder {
		s := run.Steps[id]
		if s == nil || s.WorkPackageID != pkgID || s.ReadOnly || s.Status != StepDone {
			continue
		}
		if s.WriteState == WriteWritten || s.WriteState == WriteNone {
			return scopeIntentID(&Step{ID: s.ID, ScopeIntentID: s.ScopeIntentID})
		}
	}
	t.Fatalf("未找到包 %s 的已完成写者步骤", pkgID)
	return ""
}

func autoAssertWriterScopeUnreleasedAndBlocks(t *testing.T, e *Engine, repo, runID, pkgID string, owns []string) {
	t.Helper()
	intentID := autoWriterIntentID(t, e, runID, pkgID)
	ts, ok, err := e.ScopeManager().Tombstone(intentID)
	if err != nil || !ok {
		t.Fatalf("读取写者预留 %s 失败: ok=%v err=%v", intentID, ok, err)
	}
	if ts.Phase == ScopePhaseSettled || len(unreleasedWriteKeys(ts)) == 0 {
		t.Fatalf("失败后写者预留应仍未释放: %+v", ts)
	}
	identity := canonicalRepoIdentity(&RunState{Repo: repo})
	keys := make([]agent.DomainKey, 0, len(owns))
	for _, o := range owns {
		keys = append(keys, agent.DomainKey{Kind: "path", Identity: identity, Resource: NormalizeScopePath(o)})
	}
	dec := e.ScopeManager().Admit(ScopeRequest{
		Kind: "tool", ToolName: "fs/write_text_file",
		Write:  DomainSet{Complete: true, Keys: keys},
		Frozen: ScopePermission{Sandbox: "workspace-write"},
	})
	if dec.Allowed {
		t.Fatalf("失败后未释放写者预留应阻断冲突写: %+v", dec)
	}
}

func autoAssertWriterScopeReleased(t *testing.T, e *Engine, runID, pkgID string) {
	t.Helper()
	intentID := autoWriterIntentID(t, e, runID, pkgID)
	ts, ok, err := e.ScopeManager().Tombstone(intentID)
	if err != nil || !ok {
		t.Fatalf("读取写者预留 %s 失败: ok=%v err=%v", intentID, ok, err)
	}
	if ts.Phase != ScopePhaseSettled && len(unreleasedWriteKeys(ts)) > 0 {
		t.Fatalf("合并成功落盘后写者预留应已释放: %+v", ts)
	}
}

func autoPublishedEventCount(t *testing.T, e *Engine, runID, pkgID, mergeSHA string) int {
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
		if data["status"] == "published" && data["packageId"] == pkgID && data["mergeCommit"] == mergeSHA {
			n++
		}
	}
	return n
}

func autoMergeEventCount(t *testing.T, e *Engine, runID string) int {
	t.Helper()
	js, err := e.Store().ReadEvents(runID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, rec := range js.Records {
		if rec.Kind == "merge" {
			n++
		}
	}
	return n
}

func TestAutoMergeMergesCandidatePublishesPackageAndReleasesDependents(t *testing.T) {
	env := newAutoMergeEnv(t, "run-auto-ok", nil)
	e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())

	// I5：Engine 在 run 初始化时真实创建了规范 mission 分支与工作树，并持久化创建时基点。
	if fi, err := os.Stat(env.missionDir); err != nil || !fi.IsDir() {
		t.Fatalf("Engine 未创建 mission worktree %s: %v", env.missionDir, err)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base {
		t.Fatalf("新 mission 分支应以仓库 HEAD 为基点: got=%s want=%s", got, env.base)
	}
	if sym := autoGitOK(t, env.missionDir, "symbolic-ref", "-q", "HEAD"); sym != env.missionRef {
		t.Fatalf("mission worktree 未检出规范 mission 分支: %q != %q", sym, env.missionRef)
	}
	runProj := e.Projection().Runs[env.runID]
	if runProj.MissionDir != env.missionDir || runProj.BaseOID != env.base || runProj.MissionRef != env.missionRef {
		t.Fatalf("run 初始化的 mission 上下文未持久化: %+v", runProj)
	}

	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, env.runID,
		map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		agent.WorkPackage{ID: "WP-DEP", Goal: "依赖 WP-1", Owns: []string{"src/dep.txt"}, ACs: []string{"AC-1"}, Depends: []string{"WP-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	for id, s := range e.Projection().Runs[env.runID].Steps {
		if s.WorkPackageID == "WP-DEP" && (s.Status == StepRunning || s.Status == StepDone) {
			t.Fatalf("WP-DEP 在 WP-1 发布前已执行: %s %+v", id, s)
		}
	}
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	// 省略 Base/Artifact/RuleDigest/RunID：必须由已绑定 gate 的规范槽位值补齐；第二个分片命中缓存时同样成立。
	meta.Base, meta.Artifact, meta.RuleDigest, meta.RunID = "", "", "", ""
	// C1：只交 1/2 个必需分片不得通过、不得合并。
	first := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "rev-wp1-sh-1")
	if !first.Accepted || first.Status == PkgPublished || first.Status == PkgPassed {
		t.Fatalf("缺片时不得通过/发布: %+v", first)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	if pkg.Status != PkgReviewing || pkg.MergeCommit != "" || pkg.ReviewPassed {
		t.Fatalf("缺片应保持 reviewing 且不发布: %+v", pkg)
	}
	if !strings.Contains(pkg.Reason, "未收齐") && !strings.Contains(pkg.Reason, "无效") {
		t.Fatalf("缺片原因应明确: %q", pkg.Reason)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("缺片不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}

	// 补第 2 个合法分片：真实收齐通关并自动合并。
	second := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[1].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "rev-wp1-sh-2")
	if !second.Accepted || second.Status != PkgPublished {
		t.Fatalf("收齐 2/2 分片后应自动发布: %+v", second)
	}
	pkg = pkgFromProj(e.Projection(), env.runID, "WP-1")
	if !pkg.ReviewPassed || pkg.Status != PkgPublished || pkg.MergeCommit == "" || pkg.ApprovedSHA != cand || pkg.ReviewMember != "reviewer.main" {
		t.Fatalf("WP-1 未转 published 或未记录真实 merge: %+v", pkg)
	}
	if pkg.MergeCommit != autoGitOK(t, env.repo, "rev-parse", env.missionRef) {
		t.Fatalf("mission ref 未指向 merge commit: pkg=%s ref=%s", pkg.MergeCommit, autoGitOK(t, env.repo, "rev-parse", env.missionRef))
	}
	parents := strings.Fields(autoGitOK(t, env.repo, "rev-list", "--parents", "-n", "1", pkg.MergeCommit))
	if len(parents) != 3 || parents[1] != env.base || parents[2] != cand {
		t.Fatalf("merge commit parents 应为 [base, candidate]: %v", parents)
	}
	if !worktree.IsMergedInto(context.Background(), env.repo, cand, env.missionRef) {
		t.Fatal("候选提交未进入 mission 祖先链")
	}
	merged, err := os.ReadFile(filepath.Join(env.missionDir, "src", "a.txt"))
	if err != nil || string(merged) != "package WP-1\n" {
		t.Fatalf("mission 工作树未包含候选改动: content=%q err=%v", string(merged), err)
	}
	if st := e.Projection().Runs[env.runID]; st.NeedsHuman {
		t.Fatalf("正常自动合并不应 needs-human: %+v", st)
	}
	if n := autoPublishedEventCount(t, e, env.runID, "WP-1", pkg.MergeCommit); n != 1 {
		t.Fatalf("自动发布应追加唯一 published 审计事件，实际 %d", n)
	}
	autoAssertWriterScopeReleased(t, e, env.runID, "WP-1")

	// 发布成功后依赖包 WP-DEP 被放行并真实执行提交。
	waitCond(t, 30*time.Second, "WP-DEP released after WP-1 auto published", func() bool {
		ps := pkgFromProj(e.Projection(), env.runID, "WP-DEP")
		return ps.Status == PkgAwaitingReview && ps.CodeVersion > 0
	})
	if _, err := os.Stat(filepath.Join(env.wtPath, "src", "dep.txt")); err != nil {
		t.Fatalf("依赖包未真实执行写入: %v", err)
	}
}

// TestAutoMergeDependentPackageUsesCandidateMergeBase 覆盖 I1：多包连续自动发布必须按候选 merge-base 审计，
// 不能复用 run 初始 BaseOID；同时验证 FrozenRules.Merge 优先于 RunState.Merge（RunState 为 manual）。
func TestAutoMergeDependentPackageUsesCandidateMergeBase(t *testing.T) {
	env := newAutoMergeEnv(t, "run-dep-chain", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=auto,main=manual", "", autoNormalRunner())
	specsWP1 := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	specsDep := autoShardSpecs("WP-DEP", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, env.runID,
		map[string][]ReviewShardSpec{"WP-1": specsWP1, "WP-DEP": specsDep},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		agent.WorkPackage{ID: "WP-DEP", Goal: "依赖 WP-1 并只改 dep", Owns: []string{"src/dep.txt"}, ACs: []string{"AC-1"}, Depends: []string{"WP-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand1 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta1 := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand1, []string{"AC-1"}, []string{"src/a.txt"})
	res1 := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "reviewer.main", cand1, specsWP1, meta1, "rev-dep-wp1")
	if res1.Status != PkgPublished {
		t.Fatalf("WP-1 应自动发布（FrozenRules.Merge 优先于 RunState.Merge=manual）: %+v", res1)
	}
	pkg1 := pkgFromProj(e.Projection(), env.runID, "WP-1")
	m1 := pkg1.MergeCommit
	if parents := strings.Fields(autoGitOK(t, env.repo, "rev-list", "--parents", "-n", "1", m1)); len(parents) != 3 || parents[1] != env.base || parents[2] != cand1 {
		t.Fatalf("M1 parents 应为 [base, cand1]: %v", parents)
	}

	// WP-DEP 在同一成员 worktree 的 cand1 之上提交；cand2 天然包含 WP-1 改动。
	autoWaitPkgStatus(t, e, env.runID, "WP-DEP", PkgAwaitingReview)
	cand2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	if cand2 == cand1 {
		t.Fatal("WP-DEP 未产生新候选提交")
	}
	autoGitOK(t, env.repo, "merge-base", "--is-ancestor", cand1, cand2)
	autoGitOK(t, env.repo, "cat-file", "-e", cand2+":src/a.txt")
	base2 := autoTestAuditBase(t, env, cand2)
	if base2 != cand1 {
		t.Fatalf("WP-DEP 候选审计基点应为 merge-base(M1,cand2)=cand1，实际 %s", base2)
	}
	if e.Projection().Runs[env.runID].BaseOID != env.base {
		t.Fatalf("run 初始 BaseOID 应保持 %s 不被回填", env.base)
	}
	meta2 := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand2, []string{"AC-1"}, []string{"src/dep.txt"})
	if string(meta2.Base) != cand1 {
		t.Fatalf("分片 Base 应绑定候选 merge-base=cand1，实际 %s", meta2.Base)
	}
	res2 := autoSubmitAllShards(t, env, e, env.runID, "WP-DEP", "reviewer.main", cand2, specsDep, meta2, "rev-dep-wpdep")
	if res2.Status != PkgPublished {
		t.Fatalf("WP-DEP 应基于候选 merge-base 通过范围审计并自动发布: %+v", res2)
	}
	pkg2 := pkgFromProj(e.Projection(), env.runID, "WP-DEP")
	m2 := pkg2.MergeCommit
	parents2 := strings.Fields(autoGitOK(t, env.repo, "rev-list", "--parents", "-n", "1", m2))
	if len(parents2) != 3 || parents2[1] != m1 || parents2[2] != cand2 {
		t.Fatalf("M2 parents 应为 [M1, cand2]: %v", parents2)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != m2 {
		t.Fatalf("mission HEAD 应为 M2: got=%s want=%s", got, m2)
	}
	if got := autoMergeCount(t, env.repo, env.missionRef); got != "2" {
		t.Fatalf("两次自动发布应产生 2 个 merge commit: %s", got)
	}
	if got := autoGitOK(t, env.repo, "rev-list", "--first-parent", "--count", env.missionRef); got != "3" {
		t.Fatalf("mission 第一父链应为 base + M1 + M2: %s", got)
	}
	for _, f := range []string{"src/a.txt", "src/dep.txt"} {
		if _, err := os.Stat(filepath.Join(env.missionDir, f)); err != nil {
			t.Fatalf("mission 工作树缺少 %s: %v", f, err)
		}
	}
	autoAssertWriterScopeReleased(t, e, env.runID, "WP-DEP")
}

func TestManualWorkReviewPassStaysPassedWithoutMerge(t *testing.T) {
	env := newAutoMergeEnv(t, "run-manual", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	autoSubmitPackages(t, e, env.runID, nil,
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	res := autoSubmitLegacyReview(t, e, env.runID, "WP-1", "reviewer.main", cand, "rev-manual-pass")
	if !res.Accepted || res.Status != PkgPassed {
		t.Fatalf("manual pass 应停在 passed: res=%+v", res)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	if !pkg.ReviewPassed || pkg.Status != PkgPassed || pkg.MergeCommit != "" {
		t.Fatalf("manual 不应自动合并: %+v", pkg)
	}
	if pkg.Reason != "审查通过（NormalizedVerdict=pass）" {
		t.Fatalf("manual 保持既有 reason 行为，实际 %q", pkg.Reason)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base {
		t.Fatalf("manual 不得移动 mission: %s != %s", got, env.base)
	}
	if got := autoMergeCount(t, env.repo, env.missionRef); got != "0" {
		t.Fatalf("manual 不应产生 merge commit: count=%s", got)
	}
}

func TestAutoMergeConflictMarksNeedsHumanAndKeepsWork(t *testing.T) {
	env := newAutoMergeEnv(t, "run-conflict", map[string]string{"src/conflict.txt": "base line\n"})
	runner := autoWriterRunner(
		func(spec StepSpec) string { return "src/conflict.txt" },
		func(spec StepSpec) string { return "candidate line\n" },
	)
	e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", runner)
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "改冲突文件", Owns: []string{"src/conflict.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	// mission 在候选之后独立修改同一文件，制造真实 merge 冲突。
	autoWrite(t, env.missionDir, "src/conflict.txt", "mission line\n")
	autoGitOK(t, env.missionDir, "add", "src/conflict.txt")
	autoGitOK(t, env.missionDir, "commit", "-m", "mission side conflicting change")
	missionBefore := autoGitOK(t, env.repo, "rev-parse", env.missionRef)

	meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/conflict.txt"})
	res := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "reviewer.main", cand, specs, meta, "rev-conflict")
	if !res.Accepted || res.Status != PkgNeedsHuman {
		t.Fatalf("冲突应得到 needs-human: res=%+v", res)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	st := e.Projection().Runs[env.runID]
	if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || !pkg.ReviewPassed || pkg.AutoBlockedReason == "" {
		t.Fatalf("冲突包状态错误: %+v", pkg)
	}
	if !st.NeedsHuman || st.Reason == "" || !strings.Contains(pkg.Reason, "合并未完成") {
		t.Fatalf("冲突须标 needs-human 并保留原因: pkg.Reason=%q run=%+v", pkg.Reason, st)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != missionBefore {
		t.Fatalf("冲突后 mission ref 不得移动: %s != %s", got, missionBefore)
	}
	if got := autoMergeCount(t, env.repo, env.missionRef); got != "0" {
		t.Fatalf("冲突不得产生 merge commit: count=%s", got)
	}
	unmerged := autoGitOK(t, env.missionDir, "diff", "--name-only", "--diff-filter=U")
	if !strings.Contains(unmerged, "src/conflict.txt") {
		t.Fatalf("mission 冲突现场未保留: unmerged=%q status=%q", unmerged, autoGitOK(t, env.missionDir, "status", "--porcelain"))
	}
	conflictContent, err := os.ReadFile(filepath.Join(env.missionDir, "src", "conflict.txt"))
	if err != nil || !strings.Contains(string(conflictContent), "<<<<<<<") ||
		!strings.Contains(string(conflictContent), "candidate line") || !strings.Contains(string(conflictContent), "mission line") {
		t.Fatalf("冲突文件内容未保留双方修改: %q err=%v", string(conflictContent), err)
	}
	if got := autoGitOK(t, env.repo, "cat-file", "-t", cand); got != "commit" {
		t.Fatalf("候选提交丢失: %s", got)
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
		t.Fatalf("成员 worktree HEAD 不应被冲突改写: %s != %s", got, cand)
	}
	wtContent, err := os.ReadFile(filepath.Join(env.wtPath, "src", "conflict.txt"))
	if err != nil || string(wtContent) != "candidate line\n" {
		t.Fatalf("成员候选修改未保留: %q err=%v", string(wtContent), err)
	}
	if worktree.IsMergedInto(context.Background(), env.repo, cand, env.missionRef) {
		t.Fatal("冲突候选不得被标记为已合入")
	}
	// I2：合并失败时写者预留未释放，冲突写仍被阻断。
	autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, env.runID, "WP-1", []string{"src/conflict.txt"})
}

func TestAutoMergeRejectsInvalidGateEvidence(t *testing.T) {
	t.Run("CommitSHA mismatch", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-bad-sha", nil)
		e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		// 审核提交声明的批准提交是旧 base，而写者当前候选是 cand。
		res := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[0].ShardID, "reviewer.main", env.base, passReviewJSON(), meta, "rev-bad-sha-1")
		if !res.Accepted || res.Status != PkgNeedsHuman {
			t.Fatalf("CommitSHA 与候选不符应 needs-human: %+v", res)
		}
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || !strings.Contains(pkg.Reason, "候选") {
			t.Fatalf("候选不符应拒绝并说明原因: %+v", pkg)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("候选不符不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
			t.Fatalf("候选提交应保留: %s != %s", got, cand)
		}
	})

	t.Run("stale shard artifact", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-stale-art", nil)
		e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		stale := meta
		stale.Artifact = OID(env.base) // 旧版本审阅产物，不能当作当前候选通过
		first := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), stale, "rev-stale-art-1")
		if !first.Accepted || first.Status == PkgPublished || first.Status == PkgPassed {
			t.Fatalf("旧 Artifact 分片不得通过: %+v", first)
		}
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if pkg.Status != PkgReviewing || pkg.MergeCommit != "" || pkg.ReviewPassed {
			t.Fatalf("旧 Artifact 应仅保持 reviewing 不通过: %+v", pkg)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("旧 Artifact 不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		// 重新提交绑定当前候选的合法分片后仍可收齐合并。
		res := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "reviewer.main", cand, specs, meta, "rev-stale-art-fixed")
		if res.Status != PkgPublished {
			t.Fatalf("旧 Artifact 被拒后提交合法分片应收齐发布: %+v", res)
		}
	})

	t.Run("incomplete coverage declaration", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-bad-cov", nil)
		e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		bad := meta
		bad.RequiredAC = nil
		bad.Covered = nil
		res := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), bad, "rev-bad-cov-1")
		if !res.Accepted || res.Status != PkgNeedsHuman {
			t.Fatalf("缺失 RequiredAC/覆盖声明应 needs-human: %+v", res)
		}
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || pkg.ReviewPassed {
			t.Fatalf("覆盖声明不完整不得通过: %+v", pkg)
		}
		if !strings.Contains(pkg.Reason, "RequiredAC") && !strings.Contains(pkg.Reason, "覆盖") && !strings.Contains(pkg.Reason, "人工") {
			t.Fatalf("应说明覆盖/声明缺失原因: %q", pkg.Reason)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("覆盖声明不完整不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
	})

	t.Run("pass verdict with blocker issue", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-pass-blocker", nil)
		e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		raw := json.RawMessage(`{"verdict":"pass","summary":"声称通过但含阻断","issues":[{"id":"B-1","severity":"blocker","file":"src/a.txt","line":1,"ac":"AC-1","title":"阻断","detail":"未满足","suggestion":"修复"}]}`)
		res := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, raw, meta, "rev-pass-blocker-1")
		if res.Status == PkgPublished || res.Status == PkgPassed {
			t.Fatalf("含 blocker 的 pass 不得自动通过/合并: %+v", res)
		}
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if pkg.Status == PkgPublished || pkg.MergeCommit != "" || pkg.ReviewPassed {
			t.Fatalf("含 blocker 的 pass 不得发布: %+v", pkg)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("含 blocker 的 pass 不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
	})
}

func TestAutoMergeRejectsOutOfScopeCandidate(t *testing.T) {
	env := newAutoMergeEnv(t, "run-outscope", nil)
	runner := autoWriterRunner(
		func(spec StepSpec) string { return "forbidden.txt" },
		func(spec StepSpec) string { return "out of scope\n" },
	)
	e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", runner)
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "越界写", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	res := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "reviewer.main", cand, specs, meta, "rev-outscope")
	if !res.Accepted || res.Status != PkgNeedsHuman {
		t.Fatalf("越界候选应 needs-human: res=%+v", res)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" {
		t.Fatalf("越界候选不得合并: %+v", pkg)
	}
	if !strings.Contains(pkg.Reason, "范围") && !strings.Contains(pkg.Reason, "owns") {
		t.Fatalf("越界候选原因应指出范围/所有权审计失败: %q", pkg.Reason)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("越界候选不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	if got := autoGitOK(t, env.repo, "cat-file", "-t", cand); got != "commit" {
		t.Fatalf("越界候选提交应保留: %s", got)
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
		t.Fatalf("越界候选 worktree 应保留: %s != %s", got, cand)
	}
	if _, err := os.Stat(filepath.Join(env.wtPath, "forbidden.txt")); err != nil {
		t.Fatalf("越界候选文件应保留: %v", err)
	}
	autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, env.runID, "WP-1", []string{"src/a.txt"})
}

func TestAutoMergeDuplicateReviewDoesNotMergeTwice(t *testing.T) {
	env := newAutoMergeEnv(t, "run-idem", nil)
	e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner(), "coder.c2")
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	res := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "reviewer.main", cand, specs, meta, "rev-idem")
	if res.Status != PkgPublished {
		t.Fatalf("首次收齐应自动发布: %+v", res)
	}
	pkg1 := pkgFromProj(e.Projection(), env.runID, "WP-1")
	head1 := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
	total1 := autoGitOK(t, env.repo, "rev-list", "--count", env.missionRef)
	if head1 != pkg1.MergeCommit || autoMergeCount(t, env.repo, env.missionRef) != "1" {
		t.Fatalf("首次合并后 mission 状态不符: head=%s pkg=%+v merges=%s", head1, pkg1, autoMergeCount(t, env.repo, env.missionRef))
	}
	// 1) 与第 2 分片完全相同的命令 ID+payload 重放：命令幂等账本返回首次结果（Duplicate=true），不再执行。
	dupSame := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[1].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "rev-idem-2")
	if !dupSame.Duplicate || dupSame.Status != PkgPublished {
		t.Fatalf("同 ID 重放应幂等返回首次发布结果: %+v", dupSame)
	}
	// 2) 新命令 ID + 不同 SHA + 不同审阅者：已发布包直接幂等返回，不篡改任何发布记录字段。
	mutated := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[0].ShardID, "coder.c2", env.base, passReviewJSON(), meta, "rev-idem-mutated")
	if !mutated.Accepted || mutated.Status != PkgPublished {
		t.Fatalf("已发布包新 review 应幂等返回 published: %+v", mutated)
	}
	pkg2 := pkgFromProj(e.Projection(), env.runID, "WP-1")
	if pkg2.Status != PkgPublished || pkg2.ApprovedSHA != pkg1.ApprovedSHA || pkg2.ReviewMember != pkg1.ReviewMember ||
		pkg2.MergeCommit != pkg1.MergeCommit || pkg2.Reason != pkg1.Reason || pkg2.AutoBlockedReason != pkg1.AutoBlockedReason {
		t.Fatalf("已发布包发布记录被篡改: before=%+v after=%+v", pkg1, pkg2)
	}
	if pkg2.ApprovedSHA != cand || pkg2.ReviewMember != "reviewer.main" || pkg2.MergeCommit != pkg1.MergeCommit {
		t.Fatalf("已发布包关键字段应保持不变: %+v", pkg2)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != head1 {
		t.Fatalf("重复 review 不得移动 mission: %s != %s", got, head1)
	}
	if got := autoMergeCount(t, env.repo, env.missionRef); got != "1" {
		t.Fatalf("重复 review 不得产生第二个 merge commit: count=%s", got)
	}
	if got := autoGitOK(t, env.repo, "rev-list", "--count", env.missionRef); got != total1 {
		t.Fatalf("mission 总历史不得变化: %s != %s", got, total1)
	}
	if n := autoPublishedEventCount(t, e, env.runID, "WP-1", pkg1.MergeCommit); n != 1 {
		t.Fatalf("重复 review 不得追加第二个 published 事件: %d", n)
	}
	// 3) 迟到的普通 review 直接进 applyReview 也不能把已发布包改成 needs-human 或改动发布字段。
	stRun := e.runs[env.runID]
	stPkg := stRun.Packages["WP-1"]
	if err := e.applyReview(stRun, stPkg, "reviewer.main", passReviewJSON()); err != nil {
		t.Fatalf("已发布包迟到普通 review 应无副作用忽略: %v", err)
	}
	if stPkg.Status != PkgPublished || stPkg.ApprovedSHA != cand || stPkg.MergeCommit != pkg1.MergeCommit || stPkg.ReviewMember != "reviewer.main" {
		t.Fatalf("已发布包迟到普通 review 篡改了发布记录: %+v", stPkg)
	}
}

func TestPublishedPackageReviewReplayAfterRestartIsIdempotent(t *testing.T) {
	env := newAutoMergeEnv(t, "run-pub-restart", nil)
	root := t.TempDir()
	e1, _, st1 := autoStartEngineOn(t, env, root, "auto", "work=auto,main=manual", env.repo, "", autoNormalRunner(), "coder.c2")
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e1, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e1, env.runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e1, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	res := autoSubmitAllShards(t, env, e1, env.runID, "WP-1", "reviewer.main", cand, specs, meta, "rev-pub-restart")
	if res.Status != PkgPublished {
		t.Fatalf("首次应发布: %+v", res)
	}
	pkg1 := pkgFromProj(e1.Projection(), env.runID, "WP-1")
	head1 := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
	if err := e1.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	e2, err := NewEngine(Config{Store: st2, Runner: autoNormalRunner(), MaxRounds: 3})
	if err != nil {
		_ = st2.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = e2.Close()
		_ = st2.Close()
	})
	loaded := pkgFromProj(e2.Projection(), env.runID, "WP-1")
	if loaded.Status != PkgPublished || loaded.MergeCommit != pkg1.MergeCommit || loaded.ApprovedSHA != cand ||
		loaded.ReviewMember != "reviewer.main" || len(loaded.ReviewShards) != len(specs) {
		t.Fatalf("重启后发布记录未完整恢复: %+v", loaded)
	}
	mutated := autoSubmitShardRaw(t, e2, env.runID, "WP-1", specs[0].ShardID, "coder.c2", env.base, passReviewJSON(), meta, "rev-pub-restart-mutated")
	if !mutated.Accepted || mutated.Status != PkgPublished {
		t.Fatalf("重启后已发布包新 review 应幂等返回: %+v", mutated)
	}
	pkg2 := pkgFromProj(e2.Projection(), env.runID, "WP-1")
	if pkg2.ApprovedSHA != pkg1.ApprovedSHA || pkg2.ReviewMember != pkg1.ReviewMember ||
		pkg2.MergeCommit != pkg1.MergeCommit || pkg2.Reason != pkg1.Reason || pkg2.Status != PkgPublished {
		t.Fatalf("重启后已发布包记录被篡改: before=%+v after=%+v", pkg1, pkg2)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != head1 || autoMergeCount(t, env.repo, env.missionRef) != "1" {
		t.Fatalf("重启后重复 review 不得再次合并: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
}

func TestAutoMergeWithoutReviewGateStaysPassedWithReason(t *testing.T) {
	env := newAutoMergeEnv(t, "run-no-gate", nil)
	e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
	autoSubmitPackages(t, e, env.runID, nil,
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	res := autoSubmitLegacyReview(t, e, env.runID, "WP-1", "reviewer.main", cand, "rev-no-gate-pass")
	if !res.Accepted || res.Status != PkgPassed {
		t.Fatalf("无真实分片门的 auto 应保守停在 passed: %+v", res)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	st := e.Projection().Runs[env.runID]
	if !pkg.ReviewPassed || pkg.Status != PkgPassed || pkg.MergeCommit != "" {
		t.Fatalf("无真实 gate 不得自动合并: %+v", pkg)
	}
	if !strings.Contains(pkg.Reason, "未接入/未收齐审阅分片，不能自动合并") {
		t.Fatalf("无 gate 原因应明确：未接入/未收齐审阅分片，不能自动合并；实际 %q", pkg.Reason)
	}
	if st.NeedsHuman {
		t.Fatalf("无分片门只是保守不合并，不应误标 run needs-human: %+v", st)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("无真实 gate 不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
}

func TestAutoMergeMissingMissionContextDoesNotMerge(t *testing.T) {
	env := newAutoMergeEnv(t, "run-no-ctx", nil)
	// 会话未提供 Repo：run 初始化不会创建 mission 分支/worktree，也没有任何回填。
	e, _, st := autoStartEngineOn(t, env, "", "auto", "work=auto,main=manual", "", "", autoNormalRunner())
	t.Cleanup(func() {
		_ = e.Close()
		_ = st.Close()
	})
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	run := e.Projection().Runs[env.runID]
	if run.MissionDir != "" || run.BaseOID != "" || run.MissionRef != "" {
		t.Fatalf("缺少 Repo 时不应伪造/回填 mission 上下文: %+v", run)
	}
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := ShardMeta{
		RunID: env.runID, Member: "reviewer.main", Artifact: OID(cand), Base: OID(env.base),
		RuleDigest: autoRuleDigest(t, e, env.runID),
		RequiredAC: []string{"AC-1"}, Covered: []Coverage{{AC: "AC-1", SourceRef: "src/a.txt:1-1", SpanDigest: "sha256:test", Complete: true}},
		RequiredFiles: []string{"src/a.txt"}, OwnedExact: []string{"src/a.txt"},
		Dependencies: []agent.DomainKey{}, RequiredDomains: []agent.DomainKey{},
		Toolchain: "go1.27.3", Source: "review",
	}
	res := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "rev-no-ctx-1")
	if !res.Accepted || res.Status != PkgNeedsHuman {
		t.Fatalf("缺少 mission 上下文时配置分片应保守 needs-human: %+v", res)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || !strings.Contains(pkg.Reason, "Repo") {
		t.Fatalf("缺少 mission 上下文应说明原因且不合并: %+v", pkg)
	}
	if out, gerr := autoGit(env.repo, "rev-parse", env.missionRef); gerr == nil && out == cand {
		t.Fatal("不应在缺少上下文时合入候选")
	}
	if out, gerr := autoGit(env.repo, "show-ref", "--verify", env.missionRef); gerr == nil {
		t.Fatalf("缺少上下文不应创建 mission 分支: %s", out)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", "refs/heads/main"); got != env.base {
		t.Fatalf("main 分支不应被移动: %s != %s", got, env.base)
	}
	if got := autoMergeCount(t, env.repo, "refs/heads/main"); got != "0" {
		t.Fatalf("main 分支不应出现 merge: %s", got)
	}
}

func TestAutoMergeRequiresReadOnlyReviewerAndCommitSHA(t *testing.T) {
	t.Run("non-read-only reviewer", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-bad-rev", nil)
		e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner(), "coder.c2")
		// coder.c2 是 workspace-write 写者角色；分片配置谎称 read-only 让 ReviewGate 通过，自动合并门禁须按冻结角色再次拒绝。
		specs := autoShardSpecs("WP-1", "coder.c2", 2, "AC-1")
		autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, env.runID, "coder.c2", cand, []string{"AC-1"}, []string{"src/a.txt"})
		res := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "coder.c2", cand, specs, meta, "rev-nonro")
		if !res.Accepted || res.Status != PkgNeedsHuman {
			t.Fatalf("实际为非只读角色审阅应 needs-human: %+v", res)
		}
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || (!strings.Contains(pkg.Reason, "read-only") && !strings.Contains(pkg.Reason, "只读")) {
			t.Fatalf("非只读审阅者原因不完整: %+v", pkg)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("非只读审阅不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
			t.Fatalf("候选提交应保留: %s != %s", got, cand)
		}
		autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, env.runID, "WP-1", []string{"src/a.txt"})
	})

	t.Run("missing commit SHA", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-no-sha", nil)
		e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		res := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[0].ShardID, "reviewer.main", "", passReviewJSON(), meta, "rev-no-sha-1")
		if !res.Accepted || res.Status != PkgNeedsHuman {
			t.Fatalf("缺少批准候选 CommitSHA 应 needs-human: %+v", res)
		}
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || !strings.Contains(pkg.Reason, "候选") {
			t.Fatalf("缺少候选 SHA 不得合并并应说明原因: %+v", pkg)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("缺少候选 SHA 不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
	})
}

func TestAutoMergeRequiresCleanWriterWorktree(t *testing.T) {
	env := newAutoMergeEnv(t, "run-dirty-wt", nil)
	e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	autoWrite(t, env.wtPath, "src/a.txt", "uncommitted dirty line\n")
	meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	res := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "reviewer.main", cand, specs, meta, "rev-dirty-wt")
	if !res.Accepted || res.Status != PkgNeedsHuman {
		t.Fatalf("写者 worktree 未提交改动应 needs-human: %+v", res)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || !strings.Contains(pkg.Reason, "未提交改动") {
		t.Fatalf("脏 worktree 应拒绝自动合并并保留原因: %+v", pkg)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("脏 worktree 不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
		t.Fatalf("候选提交应保留: %s != %s", got, cand)
	}
	content, err := os.ReadFile(filepath.Join(env.wtPath, "src", "a.txt"))
	if err != nil || string(content) != "uncommitted dirty line\n" {
		t.Fatalf("未提交现场应保留: %q err=%v", string(content), err)
	}
	autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, env.runID, "WP-1", []string{"src/a.txt"})
}

func TestAutoMergeBlocksOnUnresolvedScopeAndRetriesAfterClosure(t *testing.T) {
	env := newAutoMergeEnv(t, "run-scope-block", nil)
	e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	identity := canonicalRepoIdentity(&RunState{Repo: env.repo})
	key := agent.DomainKey{Kind: "path", Identity: identity, Resource: NormalizeScopePath("src/other.txt")}
	if _, err := e.ScopeManager().Reserve(ScopeIntent{
		IntentID: "external-unresolved-1", Member: "coder.c2", RunID: env.runID,
		RepoIdentity: identity, WriteKeys: []agent.DomainKey{key}, Revision: 1,
	}); err != nil {
		t.Fatalf("reserve blocking scope: %v", err)
	}
	res := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "reviewer.main", cand, specs, meta, "rev-scope")
	if !res.Accepted || res.Status != PkgNeedsHuman {
		t.Fatalf("存在未决写域时应 needs-human: %+v", res)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	st := e.Projection().Runs[env.runID]
	if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || pkg.AutoBlockedReason == "" {
		t.Fatalf("未决写域不得自动合并: %+v", pkg)
	}
	if !strings.Contains(pkg.Reason, "未决写域") && !strings.Contains(pkg.Reason, "external-unresolved-1") {
		t.Fatalf("应说明未决写域阻断原因: %q", pkg.Reason)
	}
	if !st.NeedsHuman {
		t.Fatalf("run 应标 needs-human: %+v", st)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
		t.Fatalf("未决写域不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	// I2：合并失败时本包写者预留也未释放，仍阻断冲突写。
	autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, env.runID, "WP-1", []string{"src/a.txt"})

	// 对未决外部写域补齐具名停止/释放证据后，重提已收齐分片（门禁仍 Approved）应能自动合并并清理本包引起的 run needs-human。
	extTS, ok, err := e.ScopeManager().Tombstone("external-unresolved-1")
	if err != nil || !ok {
		t.Fatalf("读取外部未决预留失败: ok=%v err=%v", ok, err)
	}
	if _, err := e.ScopeManager().ApplyEvidence(ScopeEvidence{
		IntentID: "external-unresolved-1", ScopeRef: DomainScopeRef(key), Kind: "executor-closed",
		Verified: true, Ref: "test-close-external", Revision: extTS.Revision,
	}); err != nil {
		t.Fatalf("关闭外部写域失败: %v", err)
	}
	retry := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[1].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "rev-scope-retry")
	if !retry.Accepted || retry.Status != PkgPublished {
		t.Fatalf("写域闭合后重提已收齐分片应自动发布: %+v", retry)
	}
	pkg = pkgFromProj(e.Projection(), env.runID, "WP-1")
	st = e.Projection().Runs[env.runID]
	if pkg.Status != PkgPublished || pkg.MergeCommit == "" || pkg.AutoBlockedReason != "" {
		t.Fatalf("重试成功后包应 published 且清理阻断记录: %+v", pkg)
	}
	if st.NeedsHuman || st.Reason != "" {
		t.Fatalf("重试成功应清理本包引起的 run needs-human 与旧原因: %+v", st)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != pkg.MergeCommit || autoMergeCount(t, env.repo, env.missionRef) != "1" {
		t.Fatalf("重试成功应只产生一次 merge: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}
	autoAssertWriterScopeReleased(t, e, env.runID, "WP-1")
}

func TestAutoMergeRejectsNonCanonicalMissionRef(t *testing.T) {
	env := newAutoMergeEnv(t, "run-bad-ref", nil)
	// 显式传入 refs/heads/main：Engine 绝不能借 auto 合并改写 main，也不能为其创建 mission 工作树。
	e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "refs/heads/main", autoNormalRunner())
	if fi, err := os.Stat(env.missionDir); err == nil || !os.IsNotExist(err) {
		t.Fatalf("非规范 MissionRef 不应创建 mission worktree: stat=%v err=%v", fi, err)
	}
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := ShardMeta{
		RunID: env.runID, Member: "reviewer.main", Artifact: OID(cand), Base: OID(env.base),
		RuleDigest: autoRuleDigest(t, e, env.runID),
		RequiredAC: []string{"AC-1"}, Covered: []Coverage{{AC: "AC-1", SourceRef: "src/a.txt:1-1", SpanDigest: "sha256:test", Complete: true}},
		RequiredFiles: []string{"src/a.txt"}, OwnedExact: []string{"src/a.txt"},
		Dependencies: []agent.DomainKey{}, RequiredDomains: []agent.DomainKey{},
		Toolchain: "go1.27.3", Source: "review",
	}
	res := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "rev-bad-ref-1")
	if !res.Accepted || res.Status != PkgNeedsHuman {
		t.Fatalf("非规范 MissionRef 必须拒绝自动合并: %+v", res)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || (!strings.Contains(pkg.Reason, "规范 mission") && !strings.Contains(pkg.Reason, "MissionRef")) {
		t.Fatalf("非规范 MissionRef 原因应明确: %+v", pkg)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", "refs/heads/main"); got != env.base {
		t.Fatalf("main 分支不得被移动: %s != %s", got, env.base)
	}
	if got := autoGitOK(t, env.repo, "rev-list", "--count", "refs/heads/main"); got != "1" {
		t.Fatalf("main 历史不得增加: %s", got)
	}
	if _, err := autoGit(env.repo, "show-ref", "--verify", env.missionRef); err == nil {
		t.Fatalf("非规范 MissionRef 不应创建规范 mission 分支 %s", env.missionRef)
	}
	if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
		t.Fatalf("候选提交应保留: %s != %s", got, cand)
	}
}

func TestAutoMergeCrashReplayReconcilesByActionAudit(t *testing.T) {
	env := newAutoMergeEnv(t, "run-crash-replay", nil)
	root := t.TempDir()
	e1, _, st1 := autoStartEngineOn(t, env, root, "auto", "work=auto,main=manual", env.repo, "", autoNormalRunner())
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e1, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e1, env.runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	ruleDigest := autoRuleDigest(t, e1, env.runID)
	if err := e1.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}

	// 模拟“真实 git merge 已成功、PM 审计记录已落，但 Engine 发布状态尚未落盘”：直接用同一确定性 actionID/审计目录执行合并。
	ctx := context.Background()
	wm, err := worktree.NewManager(ctx, env.repo, env.runID, env.base)
	if err != nil {
		t.Fatal(err)
	}
	pm, err := NewPublicationManager(PublicationConfig{
		Repo: env.repo, RunID: env.runID, Manager: wm,
		Merge:       FrozenMerge{Work: "auto", Main: "manual"},
		FrozenRules: &agent.FrozenRules{Merge: "work=auto,main=manual"},
		AuditDir:    filepath.Join(env.repo, ".coagents", "audit", env.runID),
	})
	if err != nil {
		t.Fatal(err)
	}
	actionID := "auto-WP-1-" + shortSHA(cand)
	crashReq := PublicationRequest{
		RunID: env.runID, PackageID: "WP-1",
		CandidateSHA: cand, ApprovedSHA: cand, BaseOID: env.base,
		Owns: []string{"src/a.txt"}, RuleDigest: ruleDigest, ActionID: actionID,
		MissionDir: env.missionDir, MissionRef: env.missionRef,
		Gate:           GateSummary{Complete: true, Pass: true, Artifact: cand},
		ReviewArtifact: cand, IntentConfirmed: true,
	}
	dec, err := pm.AutoMergeWork(ctx, crashReq)
	if err != nil || !dec.Merged || dec.MergeSHA == "" {
		t.Fatalf("模拟合入失败: dec=%+v err=%v", dec, err)
	}
	merged := dec.MergeSHA
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != merged || autoMergeCount(t, env.repo, env.missionRef) != "1" {
		t.Fatalf("预合并后 mission 应只有一个 merge: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
	}

	// 重启 Engine：磁盘上包仍未 published；重放同候选审阅分片应按动作审计 + 真实 parents/tree 对账，只补记不重复 merge。
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	e2, err := NewEngine(Config{Store: st2, Runner: autoNormalRunner(), MaxRounds: 3})
	if err != nil {
		_ = st2.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = e2.Close()
		_ = st2.Close()
	})
	before := pkgFromProj(e2.Projection(), env.runID, "WP-1")
	if before.Status == PkgPublished || before.MergeCommit != "" {
		t.Fatalf("崩溃状态不应已落 published: %+v", before)
	}
	meta := autoTestMeta(t, env, e2, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	res := autoSubmitAllShards(t, env, e2, env.runID, "WP-1", "reviewer.main", cand, specs, meta, "rev-crash-replay")
	if !res.Accepted || res.Status != PkgPublished {
		t.Fatalf("崩溃重放应按对账恢复 published: %+v", res)
	}
	pkg := pkgFromProj(e2.Projection(), env.runID, "WP-1")
	if pkg.Status != PkgPublished || pkg.MergeCommit != merged || pkg.ApprovedSHA != cand || pkg.ReviewMember != "reviewer.main" {
		t.Fatalf("崩溃重放补记字段错误: %+v", pkg)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != merged {
		t.Fatalf("重放不得重新 merge/移动 mission: %s != %s", got, merged)
	}
	if got := autoMergeCount(t, env.repo, env.missionRef); got != "1" {
		t.Fatalf("重放不得产生第二个 merge commit: %s", got)
	}
	if got := autoGitOK(t, env.repo, "rev-list", "--count", env.missionRef); got != "3" {
		t.Fatalf("mission 历史应仍为 base+candidate+merge: %s", got)
	}
	if n := autoPublishedEventCount(t, e2, env.runID, "WP-1", merged); n != 1 {
		t.Fatalf("崩溃重放应只补记唯一 published 事件: %d", n)
	}
	if n := autoMergeEventCount(t, e2, env.runID); n != 1 {
		t.Fatalf("无 PM 事件场景下 merge 审计事件应唯一: %d", n)
	}
	autoAssertWriterScopeReleased(t, e2, env.runID, "WP-1")
}

func TestAutoMergeRejectsExternalMerge(t *testing.T) {
	env := newAutoMergeEnv(t, "run-external-merge", nil)
	e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	// 外部流程把同一候选合入 mission，但没有本动作审计记录：不得认作本动作成功，也不得重复 merge。
	autoGitOK(t, env.missionDir, "merge", "--no-ff", "--no-edit", "-m", "external merge", cand)
	externalHead := autoGitOK(t, env.repo, "rev-parse", env.missionRef)
	if got := autoMergeCount(t, env.repo, env.missionRef); got != "1" {
		t.Fatalf("外部预合并应只产生一个 merge commit: %s", got)
	}
	meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	res := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "reviewer.main", cand, specs, meta, "rev-external")
	if !res.Accepted || res.Status != PkgNeedsHuman {
		t.Fatalf("外部合入但无本动作审计时应 needs-human 对账: %+v", res)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	if pkg.Status != PkgNeedsHuman || pkg.MergeCommit != "" || !strings.Contains(pkg.Reason, "已是 mission 祖先") {
		t.Fatalf("外部合入应阻断重复合并并说明对账: %+v", pkg)
	}
	if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != externalHead {
		t.Fatalf("不得再次移动 mission: %s != %s", got, externalHead)
	}
	if got := autoMergeCount(t, env.repo, env.missionRef); got != "1" {
		t.Fatalf("外部合入后不得出现第二个 merge commit: %s", got)
	}
	autoAssertWriterScopeUnreleasedAndBlocks(t, e, env.repo, env.runID, "WP-1", []string{"src/a.txt"})
}

// TestAutoMergeGateRebuildsAfterReworkCandidate 覆盖 I1：分片 blocker 触发打回生成新候选后，旧 gate 必须按
// 新候选 HEAD/审计基点/槽位配置失效重建，全部新分片收齐后才能 GateApproved 并自动发布。
func TestAutoMergeGateRebuildsAfterReworkCandidate(t *testing.T) {
	env := newAutoMergeEnv(t, "run-rework-gate", nil)
	e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	)
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand1 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta1 := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand1, []string{"AC-1"}, []string{"src/a.txt"})
	res1 := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[0].ShardID, "reviewer.main", cand1, blockerReviewJSON("B-1"), meta1, "rev-rework-block-1")
	if res1.Status == PkgPublished || res1.Status == PkgPassed {
		t.Fatalf("blocker 分片不得通过/发布: %+v", res1)
	}
	if pkg := pkgFromProj(e.Projection(), env.runID, "WP-1"); pkg.ReviewPassed || pkg.MergeCommit != "" {
		t.Fatalf("blocker 后不得保留通过/合并状态: %+v", pkg)
	}
	waitCond(t, 30*time.Second, "rework 生成新候选 cand2", func() bool {
		head, err := autoGit(env.wtPath, "rev-parse", "HEAD")
		return err == nil && head != cand1
	})
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
	cand2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	if cand2 == cand1 {
		t.Fatal("rework 未产生新候选提交")
	}
	meta2 := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand2, []string{"AC-1"}, []string{"src/a.txt"})
	res2 := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "reviewer.main", cand2, specs, meta2, "rev-rework-fixed")
	if !res2.Accepted || res2.Status != PkgPublished {
		t.Fatalf("新候选收齐分片后应 GateApproved 并自动发布: %+v", res2)
	}
	pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
	if pkg.Status != PkgPublished || pkg.ApprovedSHA != cand2 || pkg.MergeCommit == "" {
		t.Fatalf("新候选未正确发布: %+v", pkg)
	}
	parents := strings.Fields(autoGitOK(t, env.repo, "rev-list", "--parents", "-n", "1", pkg.MergeCommit))
	if len(parents) != 3 || parents[1] != env.base || parents[2] != cand2 {
		t.Fatalf("merge commit parents 应为 [base, cand2]: %v", parents)
	}
	merged, err := os.ReadFile(filepath.Join(env.missionDir, "src", "a.txt"))
	if err != nil || string(merged) != "package WP-1 rework\n" {
		t.Fatalf("mission 未合入 rework 后的候选内容: %q err=%v", string(merged), err)
	}
	autoAssertWriterScopeReleased(t, e, env.runID, "WP-1")
}

// TestAutoMergeRecoversNewCandidateAfterFailedMerge 覆盖 I2：自动合并未产生真实 merge 时，新候选不得被旧
// ApprovedSHA 永久卡死；候选变化须解除旧绑定并重建 gate，新候选仍需完整收齐分片与全部门禁后才能发布。
func TestAutoMergeRecoversNewCandidateAfterFailedMerge(t *testing.T) {
	t.Run("out-of-scope failure then fixed candidate", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-fix-outscope", nil)
		runner := autoWriterRunner(
			func(spec StepSpec) string { return "forbidden.txt" },
			func(spec StepSpec) string { return "out of scope\n" },
		)
		e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", runner)
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand1 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta1 := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand1, []string{"AC-1"}, []string{"src/a.txt"})
		res1 := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "reviewer.main", cand1, specs, meta1, "rev-fix-outscope-bad")
		if res1.Status != PkgNeedsHuman {
			t.Fatalf("越界候选应 needs-human: %+v", res1)
		}
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if pkg.ApprovedSHA != cand1 || pkg.MergeCommit != "" {
			t.Fatalf("失败后应记录旧 ApprovedSHA 且未合并: %+v", pkg)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("越界失败不得移动 mission: %s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		// 写者修复：移除越界文件，仅提交 owns 内改动为 cand2。
		if err := os.Remove(filepath.Join(env.wtPath, "forbidden.txt")); err != nil {
			t.Fatal(err)
		}
		autoWrite(t, env.wtPath, "src/a.txt", "fixed in scope\n")
		autoGitOK(t, env.wtPath, "add", "-A")
		autoGitOK(t, env.wtPath, "commit", "-m", "fix out of scope")
		cand2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		if cand2 == cand1 {
			t.Fatal("修复未产生新候选")
		}
		meta2 := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand2, []string{"AC-1"}, []string{"src/a.txt"})
		res2 := autoSubmitAllShards(t, env, e, env.runID, "WP-1", "reviewer.main", cand2, specs, meta2, "rev-fix-outscope-ok")
		if !res2.Accepted || res2.Status != PkgPublished {
			t.Fatalf("修复后的 cand2 重新收齐分片应自动发布: %+v", res2)
		}
		pkg = pkgFromProj(e.Projection(), env.runID, "WP-1")
		st := e.Projection().Runs[env.runID]
		if pkg.Status != PkgPublished || pkg.ApprovedSHA != cand2 || pkg.MergeCommit == "" || pkg.AutoBlockedReason != "" {
			t.Fatalf("cand2 发布状态错误: %+v", pkg)
		}
		if st.NeedsHuman || st.Reason != "" {
			t.Fatalf("修复发布成功应清理本包引起的 run needs-human: %+v", st)
		}
		parents := strings.Fields(autoGitOK(t, env.repo, "rev-list", "--parents", "-n", "1", pkg.MergeCommit))
		if len(parents) != 3 || parents[1] != env.base || parents[2] != cand2 {
			t.Fatalf("merge commit parents 应为 [base, cand2]: %v", parents)
		}
		merged, err := os.ReadFile(filepath.Join(env.missionDir, "src", "a.txt"))
		if err != nil || string(merged) != "fixed in scope\n" {
			t.Fatalf("mission 未合入修复后内容: %q err=%v", string(merged), err)
		}
		if _, err := os.Stat(filepath.Join(env.missionDir, "forbidden.txt")); !os.IsNotExist(err) {
			t.Fatalf("越界文件不得进入 mission: %v", err)
		}
		if _, err := autoGit(env.repo, "cat-file", "-e", cand2+":forbidden.txt"); err == nil {
			t.Fatal("cand2 仍包含越界文件")
		}
		autoAssertWriterScopeReleased(t, e, env.runID, "WP-1")
	})

	t.Run("dirty worktree failure across restart then committed candidate", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-fix-dirty", nil)
		root := t.TempDir()
		e1, _, st1 := autoStartEngineOn(t, env, root, "auto", "work=auto,main=manual", env.repo, "", autoNormalRunner())
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e1, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e1, env.runID, "WP-1", PkgAwaitingReview)
		cand1 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta1 := autoTestMeta(t, env, e1, env.runID, "reviewer.main", cand1, []string{"AC-1"}, []string{"src/a.txt"})
		autoWrite(t, env.wtPath, "src/a.txt", "committed dirty fix\n")
		res1 := autoSubmitAllShards(t, env, e1, env.runID, "WP-1", "reviewer.main", cand1, specs, meta1, "rev-fix-dirty-bad")
		if res1.Status != PkgNeedsHuman {
			t.Fatalf("脏 worktree 应 needs-human: %+v", res1)
		}
		pkg1 := pkgFromProj(e1.Projection(), env.runID, "WP-1")
		if pkg1.ApprovedSHA != cand1 || pkg1.MergeCommit != "" || !strings.Contains(pkg1.Reason, "未提交改动") {
			t.Fatalf("脏 worktree 失败记录错误: %+v", pkg1)
		}
		if err := e1.Close(); err != nil {
			t.Fatal(err)
		}
		if err := st1.Close(); err != nil {
			t.Fatal(err)
		}
		// 写者把修复提交为 cand2（父 cand1），重启后旧 ApprovedSHA 仍持久化在磁盘。
		autoGitOK(t, env.wtPath, "add", "src/a.txt")
		autoGitOK(t, env.wtPath, "commit", "-m", "commit dirty fix")
		cand2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		if cand2 == cand1 {
			t.Fatal("提交修复未产生新候选")
		}
		st2, err := store.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		e2, err := NewEngine(Config{Store: st2, Runner: autoNormalRunner(), MaxRounds: 3})
		if err != nil {
			_ = st2.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = e2.Close()
			_ = st2.Close()
		})
		loaded := pkgFromProj(e2.Projection(), env.runID, "WP-1")
		if loaded.ApprovedSHA != cand1 || loaded.Status != PkgNeedsHuman || loaded.MergeCommit != "" {
			t.Fatalf("重启后应恢复旧 ApprovedSHA 与 needs-human: %+v", loaded)
		}
		if len(loaded.ReviewMembers) != 1 || loaded.ReviewMembers[0] != "reviewer.main" {
			t.Fatalf("旧批准候选的 ReviewMembers 应随批准持久化: %v", loaded.ReviewMembers)
		}
		meta2 := autoTestMeta(t, env, e2, env.runID, "reviewer.main", cand2, []string{"AC-1"}, []string{"src/a.txt"})
		// 新候选仅收齐首个分片时仍不完全批准：此时旧 ApprovedSHA 绑定必须解除，旧的批准审阅成员
		// 也不得继续挂在新候选上（ReviewMembers 只能由新的 GateApproved 重新写入）。
		first := autoSubmitShardRaw(t, e2, env.runID, "WP-1", specs[0].ShardID, "reviewer.main", cand2, passReviewJSON(), meta2, "rev-fix-dirty-ok-1")
		if first.Status == PkgPublished {
			t.Fatalf("仅收齐 %s 时不得发布新候选: %+v", specs[0].ShardID, first)
		}
		cleared := pkgFromProj(e2.Projection(), env.runID, "WP-1")
		if cleared.ApprovedSHA != "" || cleared.ReviewPassed || cleared.ReviewMember != "" || cleared.ReviewMembers != nil {
			t.Fatalf("新候选首个分片必须清除旧批准绑定与 ReviewMembers: %+v", cleared)
		}
		res2 := autoSubmitShardRaw(t, e2, env.runID, "WP-1", specs[1].ShardID, "reviewer.main", cand2, passReviewJSON(), meta2, "rev-fix-dirty-ok-2")
		if !res2.Accepted || res2.Status != PkgPublished {
			t.Fatalf("重启后 cand2 重新收齐分片应自动发布: %+v", res2)
		}
		pkg2 := pkgFromProj(e2.Projection(), env.runID, "WP-1")
		stRun := e2.Projection().Runs[env.runID]
		if pkg2.Status != PkgPublished || pkg2.ApprovedSHA != cand2 || pkg2.MergeCommit == "" || pkg2.AutoBlockedReason != "" {
			t.Fatalf("cand2 发布状态错误: %+v", pkg2)
		}
		if len(pkg2.ReviewMembers) != 1 || pkg2.ReviewMembers[0] != "reviewer.main" {
			t.Fatalf("新候选 GateApproved 后应重新写入本次审阅成员: %v", pkg2.ReviewMembers)
		}
		if stRun.NeedsHuman || stRun.Reason != "" {
			t.Fatalf("发布成功应清理本包引起的 run needs-human: %+v", stRun)
		}
		parents := strings.Fields(autoGitOK(t, env.repo, "rev-list", "--parents", "-n", "1", pkg2.MergeCommit))
		if len(parents) != 3 || parents[1] != env.base || parents[2] != cand2 {
			t.Fatalf("merge commit parents 应为 [base, cand2]: %v", parents)
		}
		merged, err := os.ReadFile(filepath.Join(env.missionDir, "src", "a.txt"))
		if err != nil || string(merged) != "committed dirty fix\n" {
			t.Fatalf("mission 未合入提交后的修复内容: %q err=%v", string(merged), err)
		}
		autoAssertWriterScopeReleased(t, e2, env.runID, "WP-1")
	})
}

// TestAutoMergeRequiredACConsistency 覆盖 I3：分片配置 RequiredAC 必须非空、为 pkg.ACs 子集且并集覆盖全部
// pkg.ACs；不得用 ShardMeta 自报 AC 替代配置，也不得接受自报超集。
func TestAutoMergeRequiredACConsistency(t *testing.T) {
	runReject := func(t *testing.T, runID string, pkgACs []string, specs []ReviewShardSpec, mutateMeta func(*ShardMeta), wantReason ...string) {
		t.Helper()
		env := newAutoMergeEnv(t, runID, nil)
		e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
		autoSubmitPackages(t, e, env.runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: pkgACs, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, env.runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		if mutateMeta != nil {
			mutateMeta(&meta)
		}
		res := autoSubmitShardRaw(t, e, env.runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "ac-"+runID+"-1")
		if !res.Accepted || res.Status != PkgNeedsHuman {
			t.Fatalf("AC 配置/声明不一致应 needs-human: %+v", res)
		}
		pkg := pkgFromProj(e.Projection(), env.runID, "WP-1")
		if pkg.Status != PkgNeedsHuman || pkg.ReviewPassed || pkg.MergeCommit != "" {
			t.Fatalf("AC 不一致不得通过/合并: %+v", pkg)
		}
		matched := false
		for _, w := range wantReason {
			if strings.Contains(pkg.Reason, w) {
				matched = true
			}
		}
		if !matched {
			t.Fatalf("AC 拒绝原因应含 %v，实际 %q", wantReason, pkg.Reason)
		}
		if got := autoGitOK(t, env.repo, "rev-parse", env.missionRef); got != env.base || autoMergeCount(t, env.repo, env.missionRef) != "0" {
			t.Fatalf("AC 不一致不得移动 mission: head=%s merges=%s", got, autoMergeCount(t, env.repo, env.missionRef))
		}
		if got := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); got != cand {
			t.Fatalf("候选提交应保留: %s != %s", got, cand)
		}
	}

	t.Run("empty slot RequiredAC", func(t *testing.T) {
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		specs[0].RequiredAC = nil
		runReject(t, "run-ac-empty", []string{"AC-1"}, specs, nil, "RequiredAC", "自报")
	})
	t.Run("config union misses pkg AC", func(t *testing.T) {
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		runReject(t, "run-ac-miss", []string{"AC-1", "AC-2"}, specs, nil, "未覆盖", "AC-2")
	})
	t.Run("config AC outside pkg ACs", func(t *testing.T) {
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1", "AC-9")
		runReject(t, "run-ac-extra", []string{"AC-1"}, specs, nil, "不在工作包 ACs", "AC-9")
	})
	t.Run("self-reported AC superset rejected", func(t *testing.T) {
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1", "AC-2")
		runReject(t, "run-ac-meta-extra", []string{"AC-1", "AC-2"}, specs, func(m *ShardMeta) {
			m.RequiredAC = []string{"AC-1", "AC-2", "AC-3"}
			m.Covered = append(m.Covered, Coverage{AC: "AC-3", SourceRef: "src/a.txt:1-1", SpanDigest: "sha256:test-span-AC-3", Complete: true})
		}, "AC-3", "未要求", "人工")
	})
}

// TestAutoMergeContinueDerivesCanonicalMissionRef 覆盖 Minor：Continue 新 run 继承上一 run/e.missionRef 的
// 规范 mission 引用时，应按空处理并派生本 run 自己的规范 mission 分支，而不是让 canonical 校验失败。
func TestAutoMergeContinueDerivesCanonicalMissionRef(t *testing.T) {
	env := newAutoMergeEnv(t, "run-continue-new", nil)
	oldRef := "refs/heads/coagents/run-continue-old/mission"
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		return StepResult{SessionID: spec.BackendSessionID, Final: "ok", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
	}
	e, err := NewEngine(Config{Store: st, Runner: runner, MaxRounds: 3, Repo: env.repo, MissionRef: oldRef})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = e.Close()
		_ = st.Close()
	})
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
			RunID: env.runID, Dir: env.repo, Cwd: env.wtPath, Repo: env.repo, MissionRef: "",
			DefaultRole: "coder", GroupName: "grp-" + env.runID,
			WorkMerge: "auto", MergeConfig: "auto", MaxRounds: 3,
			FrozenRules: agent.FrozenRules{ID: "fr-" + env.runID, Merge: "work=auto,main=manual", Roles: fr},
			Bindings:    bindings,
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("start session failed: res=%+v err=%v", res, err)
	}
	want1 := "refs/heads/coagents/" + env.runID + "/mission"
	if got := e.Projection().Runs[env.runID].MissionRef; got != want1 {
		t.Fatalf("首 run 应派生自身规范 mission 分支 %s，实际 %s", want1, got)
	}
	wantDir1 := filepath.Join(env.repo, ".coagents", "worktrees", env.runID, "mission-wt")
	if got := e.Projection().Runs[env.runID].MissionDir; got != wantDir1 {
		t.Fatalf("首 run missionDir 应为 %s，实际 %s", wantDir1, got)
	}
	if _, err := os.Stat(wantDir1); err != nil {
		t.Fatalf("首 run mission worktree 未创建: %v", err)
	}
	// Continue 新 run 仍从 e.missionRef 带入上一 run 的规范引用，应派生新 run 自己的规范分支。
	cres, err := e.ContinueWithPlan(sid, "下一任务", "continue-next-1", agent.ActionPlan{
		ID: "ap-continue-next", MemberID: "coder.c1",
		WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-next"},
	})
	if err != nil || !cres.Accepted {
		t.Fatalf("continue failed: res=%+v err=%v", cres, err)
	}
	run2 := e.Projection().Runs[cres.RunID]
	want2 := "refs/heads/coagents/" + cres.RunID + "/mission"
	if run2.MissionRef != want2 {
		t.Fatalf("Continue 新 run 应派生自身规范 mission 分支 %s，实际 %s", want2, run2.MissionRef)
	}
	wantDir2 := filepath.Join(env.repo, ".coagents", "worktrees", cres.RunID, "mission-wt")
	if run2.MissionDir != wantDir2 {
		t.Fatalf("Continue 新 run missionDir 应为 %s，实际 %s", wantDir2, run2.MissionDir)
	}
	if run2.BaseOID == "" || run2.BaseOID != env.base {
		t.Fatalf("Continue 新 run 应记录创建时基点 %s，实际 %q", env.base, run2.BaseOID)
	}
	if _, err := os.Stat(wantDir2); err != nil {
		t.Fatalf("Continue 新 run mission worktree 未创建: %v", err)
	}
	if out, gerr := autoGit(env.repo, "show-ref", "--verify", oldRef); gerr == nil {
		t.Fatalf("上一 run 的旧 mission 引用不应被创建: %s", out)
	}
}
