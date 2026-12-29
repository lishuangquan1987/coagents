package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// P7b 测试夹具：真实 Engine + 真实 git 仓库/每成员 worktree（P7d 自动派发创建；fixture 初始是独立 init/analyst worktree）
// + 脚本化 fake runner（真实写文件/提交），
// 复用 auto_merge_test.go 的 autoGit/newAutoMergeEnv 与 engine_test.go 的 scriptedRunner/waitCond。

const (
	p7SpecAC1   = "# 规格\n\n## 验收标准\n\n### AC-1 A 功能\n- src/a.txt 存在\n"
	p7SpecTwoAC = "# 规格\n\n## 验收标准\n\n### AC-1 A 功能\n- src/a.txt 存在\n\n### AC-2 B 功能\n- src/b.txt 存在\n"
	p7SpecNoAC  = "# 规格\n\n本规格没有验收标准章节。\n"

	p7BlockingQuestionsRaw = `{"questions":[{"id":"Q-1","text":"是否保留旧导入格式？","options":["保留","不保留"],"blocking":true}]}`

	p7RetryPrompt = "上一次 plan 未通过校验，请根据 spec.md 重写并写出 plan.json。"
)

type p7AnalystWrite struct {
	Spec      string
	Plan      string
	Questions string
}

type p7PkgSpec struct {
	ID       string
	Goal     string
	Owns     []string
	Depends  []string
	ACs      []string
	Assignee string
}

// p7PlanJSON 生成真实 plan.json 文本（字段名与内置 analyst 约定一致：id/goal/owns/depends/ac/assignee）。
func p7PlanJSON(pkgs ...p7PkgSpec) string {
	parts := make([]string, 0, len(pkgs))
	for _, p := range pkgs {
		owns, depends, acs := p.Owns, p.Depends, p.ACs
		if owns == nil {
			owns = []string{}
		}
		if depends == nil {
			depends = []string{}
		}
		if acs == nil {
			acs = []string{}
		}
		b, err := json.Marshal(struct {
			ID       string   `json:"id"`
			Goal     string   `json:"goal"`
			Owns     []string `json:"owns"`
			Depends  []string `json:"depends"`
			AC       []string `json:"ac"`
			Assignee string   `json:"assignee"`
		}{p.ID, p.Goal, owns, depends, acs, p.Assignee})
		if err != nil {
			panic(err)
		}
		parts = append(parts, string(b))
	}
	return `{"packages":[` + strings.Join(parts, ",") + `]}`
}

func p7PlanJSONReviewAll(reviewAll bool, pkgs ...p7PkgSpec) string {
	if !reviewAll {
		return p7PlanJSON(pkgs...)
	}
	return strings.TrimSuffix(p7PlanJSON(pkgs...), "}") + `,"reviewAll":true}`
}

func p7TwoPackagePlan() string {
	return p7PlanJSON(
		p7PkgSpec{ID: "WP-1", Goal: "实现 A 模块", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
		p7PkgSpec{ID: "WP-2", Goal: "实现 B 模块", Owns: []string{"src/b.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}},
	)
}

func p7FrozenRole(roleID, member, sandbox, agentID string, owns []string) agent.FrozenRole {
	return agent.FrozenRole{
		RoleID: roleID, Member: agent.MemberID(member), AgentID: agentID,
		Prompt: "你是" + roleID + "角色，按职责工作。", Sandbox: agent.SandboxPolicy(sandbox), Approval: "never",
		Owns: append([]string(nil), owns...),
	}
}

// p7BaseRoles 构造冻结规则：analyst 只读并允许 spec/plan/questions outbox；coder 可写但 outbox 仅 report.md；
// reviewer 只读且 outbox 仅 review.json（与内置角色 owns 约定一致）。
func p7BaseRoles(coders, reviewers []string) []agent.FrozenRole {
	roles := []agent.FrozenRole{
		p7FrozenRole("analyst", "analyst.analyst", "read-only", "inst-analyst",
			[]string{"outbox/spec.md", "outbox/plan.json", "outbox/questions.json"}),
	}
	for _, c := range coders {
		roles = append(roles, p7FrozenRole("coder", "coder."+c, "workspace-write", "inst-"+c, []string{"outbox/report.md"}))
	}
	for _, r := range reviewers {
		roles = append(roles, p7FrozenRole("reviewer", "reviewer."+r, "read-only", "inst-"+r, []string{"outbox/review.json"}))
	}
	return roles
}

// p7TestReviewCfg 是 P7b 测试 runner 在 P7c 自动派审启用后为 review step 提供的合法 reviewMeta 声明（按包）。
type p7TestReviewCfg struct {
	Files         []string
	ACs           []string
	Toolchain     string
	FailOnceShard string // 仅该 shard 首次审阅返回 blocker fail；后续轮次/其它 shard 正常 pass
}

// p7DispatchRunner 生成脚本化 runner：analyst 只读无包步骤按调用序号写 outbox/spec.md|plan.json|questions.json；
// 包写者步骤在各自成员 worktree 的 owns[0] 写入并真实 git commit + 写成员 outbox/report.md；P7c 起写者完成会触发自动
// 审阅，review step 按可选 reviewPlans 写出合法 outbox/review.json（含 reviewMeta）；未配置 review 计划的 review step
// 仍以错误返回（用于防空派审/假通过）。
func p7DispatchRunner(analyst func(call int, spec StepSpec) p7AnalystWrite, reviewPlans ...map[string]p7TestReviewCfg) *scriptedRunner {
	r := &scriptedRunner{}
	var reviewPlan map[string]p7TestReviewCfg
	if len(reviewPlans) > 0 {
		reviewPlan = reviewPlans[0]
	}
	var mu sync.Mutex
	analystCalls := 0
	failedOnceShard := ""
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
			w := analyst(call, spec)
			dir := filepath.Join(spec.Cwd, ".coagents", "outbox", string(spec.MemberID))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			files := []struct{ name, body string }{
				{"spec.md", w.Spec}, {"plan.json", w.Plan}, {"questions.json", w.Questions},
			}
			for _, f := range files {
				if f.body == "" {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, f.name), []byte(f.body), 0o644); err != nil {
					return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
				}
			}
			return StepResult{SessionID: sid, Final: "analyst artifacts written", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		}
		if spec.Kind == StepKindReview {
			cfg, ok := reviewPlan[spec.WorkPackageID]
			if !ok {
				return StepResult{Err: fmt.Errorf("P7b 测试 runner 未给 review step 配置 reviewMeta: pkg=%s shard=%s", spec.WorkPackageID, spec.ShardID), ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			files := append([]string(nil), cfg.Files...)
			if len(files) == 0 {
				files = append([]string(nil), spec.Owns...)
			}
			toolchain := cfg.Toolchain
			if toolchain == "" {
				toolchain = "go1.27.3-test"
			}
			verdictStr, summary := "pass", "P7 测试审阅通过 "+spec.WorkPackageID
			issues := []any{}
			mu.Lock()
			if cfg.FailOnceShard != "" && spec.ShardID == cfg.FailOnceShard && failedOnceShard != spec.ShardID {
				failedOnceShard = spec.ShardID
				verdictStr, summary = "fail", "P7 测试审阅 blocker "+spec.ShardID
				issues = []any{map[string]any{
					"id": "B-1", "severity": "blocker", "file": files[0], "line": 1, "ac": cfg.ACs[0],
					"title": "reviewAll 测试注入 blocker", "detail": "首轮 shard 发现可复现 blocker",
					"suggestion": "按测试约定修正后重审",
				}}
			}
			mu.Unlock()
			raw, merr := json.Marshal(map[string]any{
				"verdict": verdictStr, "summary": summary, "issues": issues,
				"reviewMeta": map[string]any{
					"files": files, "coveredAcs": append([]string(nil), cfg.ACs...), "toolchain": toolchain,
				},
			})
			if merr != nil {
				return StepResult{Err: merr, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			odir := filepath.Join(spec.Cwd, ".coagents", "outbox", string(spec.MemberID))
			if err := os.MkdirAll(odir, 0o755); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			if err := os.WriteFile(filepath.Join(odir, "review.json"), raw, 0o644); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			return StepResult{SessionID: sid, Final: "review written", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		}
		if spec.WorkPackageID != "" && !spec.ReadOnly {
			if len(spec.Owns) == 0 {
				return StepResult{Err: fmt.Errorf("writer package %s has no owns", spec.WorkPackageID), ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			rel := strings.TrimPrefix(spec.Owns[0], "./")
			full := filepath.Join(spec.Cwd, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			content := "package " + spec.WorkPackageID + "\n"
			if spec.Kind == StepKindRework {
				content = fmt.Sprintf("package %s rework attempt %d\n", spec.WorkPackageID, spec.ReworkAttempt)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			if _, err := autoGit(spec.Cwd, "add", rel); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			if _, err := autoGit(spec.Cwd, "commit", "-m", "commit "+spec.WorkPackageID); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			odir := filepath.Join(spec.Cwd, ".coagents", "outbox", string(spec.MemberID))
			if err := os.MkdirAll(odir, 0o755); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			if err := os.WriteFile(filepath.Join(odir, "report.md"), []byte("done "+spec.WorkPackageID+"\n"), 0o644); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
			}
			return StepResult{SessionID: sid, Final: "done " + spec.WorkPackageID, ExitCode: 0, Delivered: true, WriteState: WriteWritten}, nil
		}
		return StepResult{Err: fmt.Errorf("P7b 不应自动派发此步骤: kind=%s pkg=%s readOnly=%v", spec.Kind, spec.WorkPackageID, spec.ReadOnly), ExitCode: 1, WriteState: WriteUnknown}, nil
	}
	return r
}

type p7Fixture struct {
	t             *testing.T
	env           *p7TestEnv
	e             *Engine
	st            *store.Store
	sid           string
	runID         string
	runner        *scriptedRunner
	analystStepID string
}

// startP7PlanDispatchFixture 用真实 session.start（首条输入）建立 analyst 只读 initial 步骤；冻结绑定先指向一个
// 独立的 init/analyst worktree（不预建任何成员 worktree）：P7d 自动派发时再为最终被分配的非只读 coder 成员创建
// coagents/<run>/<member> 的每成员 worktree；env.wtPath 仍是 coder.c1 的成员 worktree 期望路径。MissionRef 留空
// 由 Engine 派生本 run 规范 mission。
func startP7PlanDispatchFixture(t *testing.T, runID string, roles []agent.FrozenRole, runner *scriptedRunner) *p7Fixture {
	t.Helper()
	env := newP7PlanTestEnv(t, runID)
	return startP7PlanDispatchFixtureOnEnv(t, runID, env, roles, runner)
}

// startP7PlanDispatchFixtureOnEnv 与 startP7PlanDispatchFixture 相同，但由测试先准备 env（例如预置冲突分支/
// 既有 worktree 以注入失败）；session/analyst 绑定仍指向 env.initDir，不改 frozen rules/digest。
func startP7PlanDispatchFixtureOnEnv(t *testing.T, runID string, env *p7TestEnv, roles []agent.FrozenRole, runner *scriptedRunner) *p7Fixture {
	t.Helper()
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
			WorkMerge: "manual", MergeConfig: "manual", MaxRounds: 3,
			FrozenRules: agent.FrozenRules{ID: "fr-" + runID, Merge: "work=manual,main=manual", Roles: roles},
			Bindings:    bindings, UserInput: "请产出 spec.md 与 plan.json", MemberID: "analyst.analyst",
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("start P7 fixture %s failed: res=%+v err=%v", runID, res, err)
	}
	return &p7Fixture{t: t, env: env, e: e, st: st, sid: sid, runID: runID, runner: runner, analystStepID: res.StepID}
}

func p7Run(e *Engine, runID string) RunState {
	return e.Projection().Runs[runID]
}

func p7WaitStepTerminal(t *testing.T, e *Engine, runID, stepID string) Step {
	t.Helper()
	waitCond(t, 45*time.Second, "step "+stepID+" terminal", func() bool {
		s := stepByID(e.Projection(), runID, stepID)
		switch s.Status {
		case StepDone, StepNeedsHuman, StepFailed, StepCancelled, StepAbandoned, StepInterrupted:
			return true
		}
		return false
	})
	return stepByID(e.Projection(), runID, stepID)
}

func p7WaitPackages(t *testing.T, e *Engine, runID string, n int) RunState {
	t.Helper()
	waitCond(t, 45*time.Second, fmt.Sprintf("run %s packages=%d", runID, n), func() bool {
		return len(e.Projection().Runs[runID].Packages) == n
	})
	return p7Run(e, runID)
}

func p7WaitPackageStepStatus(t *testing.T, e *Engine, runID, pkgID, kind, status string) string {
	t.Helper()
	found := ""
	waitCond(t, 45*time.Second, fmt.Sprintf("%s %s step status %s", pkgID, kind, status), func() bool {
		rr := p7Run(e, runID)
		for _, id := range rr.StepOrder {
			s := rr.Steps[id]
			if s != nil && s.WorkPackageID == pkgID && s.Kind == kind && s.Status == status {
				found = id
				return true
			}
		}
		return false
	})
	return found
}

func p7RunEvents(t *testing.T, e *Engine, runID, kind string) []store.EventRecord {
	t.Helper()
	js, err := e.st.ReadEvents(runID)
	if err != nil {
		t.Fatalf("read events for %s: %v", runID, err)
	}
	var out []store.EventRecord
	for _, ev := range js.Records {
		if ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

func p7FeedWithPrefix(t *testing.T, e *Engine, runID, prefix string) []Message {
	t.Helper()
	msgs, err := e.feed.Read(runID)
	if err != nil {
		t.Fatalf("read feed for %s: %v", runID, err)
	}
	var out []Message
	for _, m := range msgs {
		if strings.HasPrefix(m.ID, prefix) {
			out = append(out, m)
		}
	}
	return out
}

func p7ReadRunHandoff(t *testing.T, e *Engine, runID, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.st.RunDir(runID), "handoff", name))
	if err != nil {
		t.Fatalf("read run handoff %s: %v", name, err)
	}
	return b
}

func p7PackageStep(t *testing.T, rr RunState, pkgID, kind string) Step {
	t.Helper()
	for _, id := range rr.StepOrder {
		s := rr.Steps[id]
		if s != nil && s.WorkPackageID == pkgID && s.Kind == kind {
			return *s
		}
	}
	t.Fatalf("missing %s step for package %s", kind, pkgID)
	return Step{}
}

// TestP7PlanDispatchCreatesPackagesFromAnalystArtifacts 覆盖：真实 analyst 只读 initial 步骤写 spec.md+plan.json
// → finishStep 内自动校验/写权威 root handoff/注册 2 个串行包（AutoReview、单 shard 轮转）、包 prompt、事件/feed、
// 首包真实启动而第二包等待依赖发布；同时验证本 run 走规范 mission 上下文（供 P7c gate 使用）。
func TestP7PlanDispatchCreatesPackagesFromAnalystArtifacts(t *testing.T) {
	const runID = "run-p7-create"
	roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	spec := p7SpecTwoAC
	plan := p7PlanJSON(
		p7PkgSpec{ID: "WP-1", Goal: "实现 A 模块", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
		p7PkgSpec{ID: "WP-2", Goal: "实现 B 模块", Owns: []string{"src/b.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-1", "AC-2"}},
	)
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: spec, Plan: plan}
		}
		return p7AnalystWrite{}
	}, map[string]p7TestReviewCfg{
		"WP-1": {Files: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
		"WP-2": {Files: []string{"src/b.txt"}, ACs: []string{"AC-1", "AC-2"}},
	})
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	analystStep := p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
	if analystStep.Status != StepDone {
		t.Fatalf("analyst initial step should be done: %+v", analystStep)
	}
	rr := p7WaitPackages(t, fx.e, runID, 2)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("valid plan must not leave needs-human: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	// WP-2 依赖 WP-1，唯一可先启动的是 WP-1；等它真实提交完成，断言 WP-2 仍因依赖未发布而排队。
	wp1StepID := p7WaitPackageStepStatus(t, fx.e, runID, "WP-1", StepKindInitial, StepDone)
	waitCond(t, 45*time.Second, "WP-2 queued with dependency reason", func() bool {
		rr := p7Run(fx.e, runID)
		s := p7PackageStep(t, rr, "WP-2", StepKindInitial)
		return s.Status == StepQueued && strings.Contains(s.Reason, "依赖包 WP-1")
	})
	// P7c 起 WP-1 写者 WriteWritten 后自动派审并由真实 gated pass 登记 manual pending；WP-2 仍等在依赖发布。
	if reviewStep := p7WaitStepTerminal(t, fx.e, runID, "review-WP-1-v1-WP-1-sh1"); reviewStep.Status != StepDone {
		t.Fatalf("P7c auto review for WP-1 should complete done: %+v", reviewStep)
	}
	waitCond(t, 45*time.Second, "WP-1 auto review pass registers manual pending", func() bool {
		rr := p7Run(fx.e, runID)
		ps := rr.Packages["WP-1"]
		return !rr.NeedsHuman && ps != nil && ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed
	})
	rr = p7Run(fx.e, runID)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("valid plan must not leave needs-human after WP-1 completes: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	if rr.MissionRef != "refs/heads/coagents/"+runID+"/mission" || rr.MissionDir == "" || !isHexGitOID(rr.BaseOID) {
		t.Fatalf("P7 fixture must run with canonical mission context: missionRef=%q missionDir=%q baseOID=%q", rr.MissionRef, rr.MissionDir, rr.BaseOID)
	}
	if len(rr.PackageOrder) != 2 || rr.PackageOrder[0] != "WP-1" || rr.PackageOrder[1] != "WP-2" {
		t.Fatalf("package order must follow plan order: %v", rr.PackageOrder)
	}
	if len(rr.StepOrder) != 4 {
		t.Fatalf("expected analyst + 2 package initial steps + 1 auto review step for WP-1 (P7c), got %v", rr.StepOrder)
	}
	reviewsWP1 := p7cStepsOf(rr, "WP-1", StepKindReview)
	if len(reviewsWP1) != 1 || reviewsWP1[0].ID != "review-WP-1-v1-WP-1-sh1" || reviewsWP1[0].MemberID != "reviewer.r1" ||
		reviewsWP1[0].ShardID != "WP-1-sh1" || reviewsWP1[0].ReviewRound != 1 || reviewsWP1[0].Status != StepDone {
		t.Fatalf("WP-1 must get exactly one real auto review step bound to its shard: %+v", reviewsWP1)
	}
	if got := p7cStepsOf(rr, "WP-2", StepKindReview); len(got) != 0 {
		t.Fatalf("WP-2 must not get a review step before its writer runs: %+v", got)
	}

	// 权威 handoff root：原字节与 artifact SHA 一致；公共读取不混入 members/。
	rootSpec := p7ReadRunHandoff(t, fx.e, runID, "spec.md")
	rootPlan := p7ReadRunHandoff(t, fx.e, runID, "plan.json")
	if string(rootSpec) != spec || string(rootPlan) != plan {
		t.Fatalf("root handoff must preserve exact artifact bytes")
	}
	auth := readAuthorityHandoff(fx.e.st.RunDir(runID))
	if len(auth) != 2 || !bytes.Equal(auth["spec.md"], []byte(spec)) || !bytes.Equal(auth["plan.json"], []byte(plan)) {
		t.Fatalf("readAuthorityHandoff must expose only root spec/plan originals: keys=%v", keysOfBytesMap(auth))
	}
	artByName := map[string]ArtifactRecord{}
	for _, a := range analystStep.Artifacts {
		artByName[a.Name] = a
	}
	for name, want := range map[string]string{"spec.md": spec, "plan.json": plan} {
		a, ok := artByName[name]
		if !ok {
			t.Fatalf("analyst step artifacts missing %s: %+v", name, analystStep.Artifacts)
		}
		if a.StepID != fx.analystStepID || a.SHA256 != store.DigestBytes([]byte(want)) {
			t.Fatalf("artifact %s record mismatch: %+v", name, a)
		}
		if !strings.Contains(filepath.ToSlash(a.Path), "/handoff/members/analyst.analyst/") {
			t.Fatalf("artifact %s path must be the authoritative member copy: %s", name, a.Path)
		}
	}

	// 包状态：goal/owns/ac/depends/assignee/AutoReview/单 shard 轮转。
	p1, p2 := rr.Packages["WP-1"], rr.Packages["WP-2"]
	if p1 == nil || p2 == nil {
		t.Fatalf("missing packages: %v", rr.PackageOrder)
	}
	if p1.Goal != "实现 A 模块" || len(p1.Owns) != 1 || p1.Owns[0] != "src/a.txt" || len(p1.Depends) != 0 || len(p1.ACs) != 1 || p1.ACs[0] != "AC-1" {
		t.Fatalf("WP-1 fields mismatch: %+v", p1)
	}
	if p2.Goal != "实现 B 模块" || len(p2.Owns) != 1 || p2.Owns[0] != "src/b.txt" || len(p2.Depends) != 1 || p2.Depends[0] != "WP-1" || len(p2.ACs) != 2 {
		t.Fatalf("WP-2 fields mismatch: %+v", p2)
	}
	if p1.Assignee != "coder.c1" || p2.Assignee != "coder.c2" {
		t.Fatalf("empty assignees must round-robin by package index: WP-1=%s WP-2=%s", p1.Assignee, p2.Assignee)
	}
	if p1.Status != PkgPassed || p1.PendingDigest == "" || !p1.ReviewPassed || p2.Status == PkgPublished {
		t.Fatalf("WP-1 should pass auto review into manual pending; WP-2 must not be published: WP-1=%s pending=%q WP-2=%s", p1.Status, p1.PendingDigest, p2.Status)
	}
	wantWorktrees := map[string]string{"WP-1": fx.env.wtPath, "WP-2": p7MemberWorktreePath(fx.env, "coder.c2")}
	for _, pkg := range []*PackageState{p1, p2} {
		if !pkg.AutoReview {
			t.Fatalf("auto-dispatched package %s must set AutoReview=true", pkg.ID)
		}
		if len(pkg.ReviewShards) != 1 {
			t.Fatalf("auto-dispatched package %s must have exactly one review shard: %+v", pkg.ID, pkg.ReviewShards)
		}
		if pkg.Worktree != wantWorktrees[pkg.ID] {
			t.Fatalf("package %s worktree must be its member worktree %s, got %s", pkg.ID, wantWorktrees[pkg.ID], pkg.Worktree)
		}
	}
	sh1, sh2 := p1.ReviewShards[0], p2.ReviewShards[0]
	if sh1.ShardID != "WP-1-sh1" || sh1.Member != "reviewer.r1" || sh1.Sandbox != "read-only" || sh1.RoleID != "reviewer" || sh1.AllowReassign {
		t.Fatalf("WP-1 shard mismatch: %+v", sh1)
	}
	if sh2.ShardID != "WP-2-sh1" || sh2.Member != "reviewer.r2" || sh2.Sandbox != "read-only" || sh2.RoleID != "reviewer" || sh2.AllowReassign {
		t.Fatalf("WP-2 shard mismatch: %+v", sh2)
	}
	if len(sh1.RequiredAC) != 1 || sh1.RequiredAC[0] != "AC-1" || len(sh2.RequiredAC) != 2 || sh2.RequiredAC[0] != "AC-1" || sh2.RequiredAC[1] != "AC-2" {
		t.Fatalf("shard RequiredAC must equal package ACs: sh1=%v sh2=%v", sh1.RequiredAC, sh2.RequiredAC)
	}
	for _, sh := range []ReviewShardSpec{sh1, sh2} {
		if sh.RunID != "" || sh.Artifact != "" || sh.Base != "" || sh.RuleDigest != "" || sh.Toolchain != "" || sh.ACP || sh.HostReadOnlyEnforced {
			t.Fatalf("gate-resolved shard fields (RunID/Artifact/Base/RuleDigest/Toolchain/ACP) must stay empty in P7b: %+v", sh)
		}
	}
	// 修改返回的 shard 副本不得影响状态切片（独立副本）。
	sh1.RequiredAC[0] = "MUTATED"
	if got := p7Run(fx.e, runID).Packages["WP-1"].ReviewShards[0].RequiredAC[0]; got != "AC-1" {
		t.Fatal("projection shard copy must be independent from test mutation")
	}

	// 包步骤：真实受信 ActionPlan（只写 owns）、成员/角色/Cwd/Worktree/ReadOnly/prompt。
	step1 := stepByID(fx.e.Projection(), runID, wp1StepID)
	step2 := p7PackageStep(t, p7Run(fx.e, runID), "WP-2", StepKindInitial)
	if step1.MemberID != "coder.c1" || step1.RoleID != "coder" || step1.ReadOnly {
		t.Fatalf("WP-1 step member/role/readOnly mismatch: %+v", step1.StepSpec)
	}
	if step1.Cwd != fx.env.wtPath || step1.Worktree != fx.env.wtPath {
		t.Fatalf("WP-1 step must run in coder.c1 member worktree: cwd=%s wt=%s", step1.Cwd, step1.Worktree)
	}
	if step1.Kind != StepKindInitial || step1.WorkPackageID != "WP-1" || len(step1.Owns) != 1 || step1.Owns[0] != "src/a.txt" {
		t.Fatalf("WP-1 step kind/package/owns mismatch: %+v", step1.StepSpec)
	}
	if !step1.ActionPlan.WriteKeys.Complete || len(step1.ActionPlan.WriteKeys.Keys) != 1 || step1.ActionPlan.WriteKeys.Keys[0].Resource != "src/a.txt" {
		t.Fatalf("WP-1 step ActionPlan must be trusted owns write keys: %+v", step1.ActionPlan)
	}
	if len(step1.OutboxOwns) != 1 || step1.OutboxOwns[0] != "outbox/report.md" {
		t.Fatalf("WP-1 step OutboxOwns mismatch: %v", step1.OutboxOwns)
	}
	if step1.FrozenRulesDigest == "" || step1.FrozenRulesDigest != fx.e.Projection().Sessions[fx.sid].RulesDigest {
		t.Fatalf("WP-1 step must carry frozen rules digest: %q", step1.FrozenRulesDigest)
	}
	if step2.MemberID != "coder.c2" || step2.RoleID != "coder" || step2.ReadOnly || step2.Kind != StepKindInitial {
		t.Fatalf("WP-2 step member/role/readOnly/kind mismatch: %+v", step2.StepSpec)
	}
	if step2.Cwd != wantWorktrees["WP-2"] || step2.Worktree != wantWorktrees["WP-2"] {
		t.Fatalf("WP-2 step must run in coder.c2 member worktree %s: cwd=%s wt=%s", wantWorktrees["WP-2"], step2.Cwd, step2.Worktree)
	}
	if !step2.ActionPlan.WriteKeys.Complete || len(step2.ActionPlan.WriteKeys.Keys) != 1 || step2.ActionPlan.WriteKeys.Keys[0].Resource != "src/b.txt" {
		t.Fatalf("WP-2 step ActionPlan mismatch: %+v", step2.ActionPlan)
	}
	prompt1 := step1.Prompt
	for _, want := range []string{
		"执行成员 coder.c1（角色 coder）", "ID: WP-1", "Goal: 实现 A 模块", "- src/a.txt", "- AC-1",
		".coagents/handoff/spec.md", ".coagents/handoff/plan.json", ".coagents/outbox/coder.c1/report.md",
		"只修改上面 owns 内的路径", "不伪造测试结果", "commit message 必须包含工作包 ID（WP-1）",
		"reviewer.r1（实例 inst-r1）", "reviewer.r2（实例 inst-r2）", "coder.c2（实例 inst-c2）", "analyst.analyst（实例 inst-analyst）",
	} {
		if !strings.Contains(prompt1, want) {
			t.Fatalf("WP-1 prompt missing %q:\n%s", want, prompt1)
		}
	}
	for _, banned := range []string{"已合并", "模型", "在线", "测试通过"} {
		if strings.Contains(prompt1, banned) {
			t.Fatalf("WP-1 prompt must not claim unverified facts (%q):\n%s", banned, prompt1)
		}
	}
	if !strings.Contains(step2.Prompt, "启动时依赖已发布") || !strings.Contains(step2.Prompt, "Depends（启动时依赖已发布；依赖包未进入 published 前本步骤不会被准入）: WP-1") {
		t.Fatalf("WP-2 prompt must state real depends semantics:\n%s", step2.Prompt)
	}
	if !strings.Contains(step2.Prompt, ".coagents/outbox/coder.c2/report.md") || !strings.Contains(step2.Prompt, "执行成员 coder.c2（角色 coder）") {
		t.Fatalf("WP-2 prompt must name its own member outbox/identity:\n%s", step2.Prompt)
	}

	// 审计：plan.dispatched 事件 + 确定性 system feed；Data 为真实摘要/分配。
	evs := p7RunEvents(t, fx.e, runID, "plan.dispatched")
	if len(evs) != 1 {
		t.Fatalf("expected exactly one plan.dispatched event, got %d", len(evs))
	}
	if evs[0].StepID != fx.analystStepID {
		t.Fatalf("plan.dispatched must bind the analyst step: %+v", evs[0])
	}
	var data autoPlanDispatchedData
	if err := json.Unmarshal(evs[0].Data, &data); err != nil {
		t.Fatalf("decode plan.dispatched data: %v", err)
	}
	if data.PlanDigest != store.DigestBytes([]byte(plan)) || data.SpecDigest != store.DigestBytes([]byte(spec)) {
		t.Fatalf("audit digests mismatch: %+v", data)
	}
	if strings.Join(data.PkgIDs, ",") != "WP-1,WP-2" || strings.Join(data.Assignees, ",") != "coder.c1,coder.c2" ||
		strings.Join(data.Reviewers, ",") != "reviewer.r1,reviewer.r2" || strings.Join(data.ShardIDs, ",") != "WP-1-sh1,WP-2-sh1" ||
		strings.Join(data.KnownACs, ",") != "AC-1,AC-2" || strings.Join(data.CoderMemberIDs, ",") != "coder.c1,coder.c2" ||
		strings.Join(data.ReviewerMemberIDs, ",") != "reviewer.r1,reviewer.r2" {
		t.Fatalf("audit data mismatch: %+v", data)
	}
	dispatchedFeed := p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-dispatched-")
	if len(dispatchedFeed) != 1 {
		t.Fatalf("expected exactly one deterministic plan-dispatched feed message, got %d", len(dispatchedFeed))
	}
	wantFeedID := "feed-system-plan-dispatched-" + runID + "-" + store.DigestBytes([]byte(plan))[:12]
	if dispatchedFeed[0].ID != wantFeedID || dispatchedFeed[0].Author != AuthorSystem {
		t.Fatalf("dispatched feed ID/author mismatch: %+v (want ID %s)", dispatchedFeed[0], wantFeedID)
	}
	for _, want := range []string{"自动派发", "WP-1→coder.c1", "WP-1-sh1→reviewer.r1", "WP-2-sh1→reviewer.r2", "AutoReview=true", "审阅尚未执行"} {
		if !strings.Contains(dispatchedFeed[0].Body, want) {
			t.Fatalf("dispatched feed missing %q: %s", want, dispatchedFeed[0].Body)
		}
	}
	if got := p7RunEvents(t, fx.e, runID, "plan.rejected"); len(got) != 0 {
		t.Fatalf("valid plan must not emit plan.rejected: %+v", got)
	}
	if got := p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-rejected-"); len(got) != 0 {
		t.Fatalf("valid plan must not emit rejected feed: %+v", got)
	}
}

// TestP7PlanDispatchRejectsInvalidPlansWithoutSideEffects 是拒绝矩阵：每种无效输入都必须 needs-human 真实原因、
// 零包零步骤、root handoff 未写、不启动包 runner、只发一条确定性 plan.rejected（语法非法 JSON 由 outbox 收集层
// 拒绝并写 outbox.rejected）。末尾验证同一 run 用 analyst 续步重写有效 spec/plan 后可成功派发。
func TestP7PlanDispatchRejectsInvalidPlansWithoutSideEffects(t *testing.T) {
	validPlan := p7TwoPackagePlan()
	nonReadOnlyReviewers := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	for i := range nonReadOnlyReviewers {
		if nonReadOnlyReviewers[i].Member == "reviewer.r1" {
			nonReadOnlyReviewers[i].Sandbox = "workspace-write"
		}
	}
	disabledCoders := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	for i := range disabledCoders {
		if disabledCoders[i].RoleID == "coder" {
			disabledCoders[i].Disabled = true
		}
	}
	disabledReviewers := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	for i := range disabledReviewers {
		if disabledReviewers[i].RoleID == "reviewer" {
			disabledReviewers[i].Disabled = true
		}
	}
	cases := []struct {
		name              string
		roles             []agent.FrozenRole
		write             p7AnalystWrite
		wantReason        []string
		collectorRejected bool
	}{
		{
			name: "missing spec artifact", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write: p7AnalystWrite{Plan: validPlan}, wantReason: []string{"spec.md", "KnownACs"},
		},
		{
			name: "spec without AC section", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write: p7AnalystWrite{Spec: p7SpecNoAC, Plan: validPlan}, wantReason: []string{"验收标准", "KnownACs"},
		},
		{
			name: "unknown AC", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write:      p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(p7PkgSpec{ID: "WP-1", Goal: "未知 AC", Owns: []string{"src/a.txt"}, ACs: []string{"AC-9"}})},
			wantReason: []string{"未知验收标准", "AC-9"},
		},
		{
			name: "syntactically invalid JSON plan", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: `{"packages": [`}, wantReason: []string{"不是合法 JSON", "schema 校验失败"},
			collectorRejected: true,
		},
		{
			name: "empty packages array", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON()}, wantReason: []string{"plan.json 校验失败", "至少包含一个工作包"},
		},
		{
			name: "empty AC list", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write:      p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(p7PkgSpec{ID: "WP-1", Goal: "空 AC", Owns: []string{"src/a.txt"}, ACs: []string{}})},
			wantReason: []string{"AC 列表为空"},
		},
		{
			name: "assignee is non-coder reviewer", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write:      p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(p7PkgSpec{ID: "WP-1", Goal: "非 coder", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "reviewer.r1"})},
			wantReason: []string{"assignee", "coder", "reviewer.r1"},
		},
		{
			name: "assignee unknown coder", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write:      p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(p7PkgSpec{ID: "WP-1", Goal: "未知 coder", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.nobody"})},
			wantReason: []string{"assignee", "coder", "coder.nobody"},
		},
		{
			name: "invalid package ID", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write:      p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(p7PkgSpec{ID: "../evil", Goal: "非法包 ID", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}})},
			wantReason: []string{"工作包 ID", "../evil"},
		},
		{
			name: "package IDs differ only by case", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(
				p7PkgSpec{ID: "WP-1", Goal: "大小写 1", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
				p7PkgSpec{ID: "wp-1", Goal: "大小写 2", Owns: []string{"src/b.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}},
			)},
			wantReason: []string{"大小写", "WP-1", "wp-1"},
		},
		{
			name: "owns differ only by case", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(
				p7PkgSpec{ID: "WP-1", Goal: "大小写 A", Owns: []string{"src/A.txt"}, ACs: []string{"AC-1"}},
				p7PkgSpec{ID: "WP-2", Goal: "大小写 a", Owns: []string{"src/a.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}},
			)},
			wantReason: []string{"owns", "重叠", "大小写"},
		},
		{
			name: "overlapping owns equal", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(
				p7PkgSpec{ID: "WP-1", Goal: "重叠 1", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
				p7PkgSpec{ID: "WP-2", Goal: "重叠 2", Owns: []string{"src/a.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}},
			)},
			wantReason: []string{"owns", "重叠"},
		},
		{
			name: "overlapping owns prefix", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(
				p7PkgSpec{ID: "WP-1", Goal: "父目录", Owns: []string{"src/a"}, ACs: []string{"AC-1"}},
				p7PkgSpec{ID: "WP-2", Goal: "子目录", Owns: []string{"src/a/b.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}},
			)},
			wantReason: []string{"owns", "前缀包含"},
		},
		{
			// P7d：不同成员独立包已合法；保留拒绝断言改为显式同成员独立包（同成员 worktree 候选叠加会越界）。
			name: "same-member independent packages violate per-member depends chain", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(
				p7PkgSpec{ID: "WP-1", Goal: "同成员独立 1", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
				p7PkgSpec{ID: "WP-2", Goal: "同成员独立 2", Owns: []string{"src/b.txt"}, ACs: []string{"AC-2"}, Assignee: "coder.c1"},
			)},
			wantReason: []string{"同成员", "coder.c1", "WP-2", "WP-1", "depends"},
		},
		{
			// P7d：空 assignee 轮转到同一成员后，后包必须（传递）依赖同成员前序所有包；WP-3 依赖 WP-1 但未依赖 WP-2。
			name: "chain skips a prior same-member package", roles: p7BaseRoles([]string{"c1"}, []string{"r1", "r2"}),
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(
				p7PkgSpec{ID: "WP-1", Goal: "链 1", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
				p7PkgSpec{ID: "WP-2", Goal: "链 2", Owns: []string{"src/b.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}},
				p7PkgSpec{ID: "WP-3", Goal: "链 3", Owns: []string{"src/c.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-1"}},
			)},
			wantReason: []string{"同成员", "coder.c1", "WP-3", "WP-2", "depends"},
		},
		{
			name: "depends on missing package", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write:      p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(p7PkgSpec{ID: "WP-1", Goal: "缺依赖", Owns: []string{"src/a.txt"}, Depends: []string{"WP-X"}, ACs: []string{"AC-1"}})},
			wantReason: []string{"依赖不存在", "WP-X"},
		},
		{
			name: "cycle unreachable from first package", roles: p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"}),
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(
				p7PkgSpec{ID: "WP-1", Goal: "无环根", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
				p7PkgSpec{ID: "WP-2", Goal: "环 2", Owns: []string{"src/b.txt"}, Depends: []string{"WP-3"}, ACs: []string{"AC-2"}},
				p7PkgSpec{ID: "WP-3", Goal: "环 3", Owns: []string{"src/c.txt"}, Depends: []string{"WP-2"}, ACs: []string{"AC-1"}},
			)},
			wantReason: []string{"依赖存在环", "WP-2", "WP-3"},
		},
		{
			name: "no coder members", roles: p7BaseRoles(nil, []string{"r1", "r2"}),
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: validPlan}, wantReason: []string{"coder"},
		},
		{
			name: "no reviewer members", roles: p7BaseRoles([]string{"c1", "c2"}, nil),
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: validPlan}, wantReason: []string{"reviewer"},
		},
		{
			name: "reviewer sandbox is not read-only", roles: nonReadOnlyReviewers,
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: validPlan}, wantReason: []string{"read-only", "reviewer.r1", "workspace-write"},
		},
		{
			name: "disabled coders are not eligible", roles: disabledCoders,
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: validPlan}, wantReason: []string{"coder", "可用"},
		},
		{
			name: "disabled reviewers are not eligible", roles: disabledReviewers,
			write: p7AnalystWrite{Spec: p7SpecTwoAC, Plan: validPlan}, wantReason: []string{"reviewer", "可用"},
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID := fmt.Sprintf("run-p7-rej-%d", i)
			runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
				if call == 1 {
					return tc.write
				}
				return p7AnalystWrite{}
			})
			fx := startP7PlanDispatchFixture(t, runID, tc.roles, runner)
			step := p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
			if step.Status != StepDone && step.Status != StepNeedsHuman {
				t.Fatalf("analyst step should be done (hook rejection) or needs-human (collector rejection), got %s", step.Status)
			}
			waitCond(t, 30*time.Second, "run needs-human after invalid plan", func() bool {
				return p7Run(fx.e, runID).NeedsHuman
			})
			rr := p7Run(fx.e, runID)
			for _, want := range tc.wantReason {
				if !strings.Contains(rr.Reason, want) {
					t.Fatalf("needs-human reason missing %q: %q", want, rr.Reason)
				}
			}
			if len(rr.Packages) != 0 || len(rr.PackageOrder) != 0 {
				t.Fatalf("rejected plan must create zero packages: %v", rr.PackageOrder)
			}
			if len(rr.Steps) != 1 || len(rr.StepOrder) != 1 || rr.StepOrder[0] != fx.analystStepID {
				t.Fatalf("rejected plan must create zero package steps; steps=%v", rr.StepOrder)
			}
			for _, name := range []string{"spec.md", "plan.json"} {
				if _, err := os.Stat(filepath.Join(fx.e.st.RunDir(runID), "handoff", name)); !os.IsNotExist(err) {
					t.Fatalf("rejected plan must not write root handoff/%s (stat err=%v)", name, err)
				}
			}
			if calls := runner.snapshotCalls(); len(calls) != 1 {
				t.Fatalf("rejected plan must not launch any package runner; calls=%d %+v", len(calls), calls)
			}
			if got := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(got) != 0 {
				t.Fatalf("rejected plan must not emit plan.dispatched: %+v", got)
			}
			if got := p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-dispatched-"); len(got) != 0 {
				t.Fatalf("rejected plan must not emit plan-dispatched feed: %+v", got)
			}
			if tc.collectorRejected {
				if got := p7RunEvents(t, fx.e, runID, "plan.rejected"); len(got) != 0 {
					t.Fatalf("collector-rejected JSON plan must not reach plan.rejected hook: %+v", got)
				}
				if got := p7RunEvents(t, fx.e, runID, "outbox.rejected"); len(got) != 1 {
					t.Fatalf("collector-rejected plan must emit one outbox.rejected: %+v", got)
				}
				if got := p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-rejected-"); len(got) != 0 {
					t.Fatalf("collector-rejected plan must not emit plan-rejected feed: %+v", got)
				}
			} else {
				evs := p7RunEvents(t, fx.e, runID, "plan.rejected")
				if len(evs) != 1 || evs[0].StepID != fx.analystStepID || !strings.Contains(evs[0].Body, strings.TrimPrefix(rr.Reason, planRejectedReasonPrefix)) {
					t.Fatalf("expected one plan.rejected event bound to analyst step with real cause: %+v", evs)
				}
				if !strings.HasPrefix(rr.Reason, planRejectedReasonPrefix) {
					t.Fatalf("hook rejection reason must carry prefix %q: %q", planRejectedReasonPrefix, rr.Reason)
				}
				if rr.PlanRejectedReason != rr.Reason {
					t.Fatalf("hook rejection must record its exact reason for precise retry cleanup: planRejectedReason=%q reason=%q", rr.PlanRejectedReason, rr.Reason)
				}
				feeds := p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-rejected-")
				if len(feeds) != 1 || feeds[0].Author != AuthorSystem || !strings.Contains(feeds[0].Body, strings.TrimPrefix(rr.Reason, planRejectedReasonPrefix)) {
					t.Fatalf("expected one deterministic plan-rejected system feed: %+v", feeds)
				}
				if got := p7RunEvents(t, fx.e, runID, "outbox.rejected"); len(got) != 0 {
					t.Fatalf("semantic rejection must not pretend outbox rejection: %+v", got)
				}
			}
		})
	}

	t.Run("retry with repaired artifacts in same run succeeds after rejection", func(t *testing.T) {
		const runID = "run-p7-retry"
		roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
		badPlan := p7PlanJSON(p7PkgSpec{ID: "WP-BAD", Goal: "上一次的无效包", Owns: []string{"src/bad.txt"}, ACs: []string{"AC-9"}})
		goodPlan := p7TwoPackagePlan()
		runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
			if call == 1 {
				return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: badPlan}
			}
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: goodPlan}
		}, map[string]p7TestReviewCfg{
			"WP-1": {Files: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
			"WP-2": {Files: []string{"src/b.txt"}, ACs: []string{"AC-2"}},
		})
		fx := startP7PlanDispatchFixture(t, runID, roles, runner)
		p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
		waitCond(t, 30*time.Second, "first invalid plan leaves needs-human", func() bool {
			rr := p7Run(fx.e, runID)
			return rr.NeedsHuman && len(rr.Packages) == 0
		})
		const retryStepID = "step-p7-retry-continue"
		res, err := fx.e.Submit(Command{
			ID: "p7-retry-submit", RunID: runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{
				RunID: runID, StepID: retryStepID, MemberID: "analyst.analyst",
				Kind: StepKindContinue, Prompt: p7RetryPrompt, ReadOnly: true,
				ActionPlan: agent.ActionPlan{ID: "ap-p7-retry", MemberID: "analyst.analyst", WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"}},
			}),
		})
		if err != nil || !res.Accepted {
			t.Fatalf("submit analyst retry step failed: res=%+v err=%v", res, err)
		}
		retryStep := p7WaitStepTerminal(t, fx.e, runID, retryStepID)
		if retryStep.Status != StepDone {
			t.Fatalf("analyst retry step should be done: %+v", retryStep)
		}
		rr := p7WaitPackages(t, fx.e, runID, 2)
		if rr.NeedsHuman || rr.Reason != "" {
			t.Fatalf("valid retry plan must clear only the stale plan-rejection needs-human: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
		}
		if rr.PlanRejectedReason != "" {
			t.Fatalf("successful retry must clear stale PlanRejectedReason: %q", rr.PlanRejectedReason)
		}
		if strings.Join(rr.PackageOrder, ",") != "WP-1,WP-2" || rr.Packages["WP-BAD"] != nil {
			t.Fatalf("retry must dispatch only the newest valid plan's packages: %v", rr.PackageOrder)
		}
		if got := p7ReadRunHandoff(t, fx.e, runID, "plan.json"); string(got) != goodPlan {
			t.Fatalf("root plan must be the latest valid artifact bytes")
		}
		if evs := p7RunEvents(t, fx.e, runID, "plan.rejected"); len(evs) != 1 {
			t.Fatalf("expected one historical plan.rejected event, got %d", len(evs))
		}
		if evs := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(evs) != 1 {
			t.Fatalf("expected one plan.dispatched event after retry, got %d", len(evs))
		}
		if msgs := p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-rejected-"); len(msgs) != 1 {
			t.Fatalf("expected one historical rejected feed, got %d", len(msgs))
		}
		if msgs := p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-dispatched-"); len(msgs) != 1 {
			t.Fatalf("expected one dispatched feed after retry, got %d", len(msgs))
		}
	})
}

// TestP7PlanDispatchDefersOnBlockingQuestionsAndDispatchesAfterAnswer 覆盖：analyst 同一步写出 spec/plan 与
// blocking questions → 不派发；questions.answer 续步不重写 spec/plan → 从跨步骤最近 analyst 已收集 artifact
// 校验并派发；旧 pending blocking 已 answered 后不再阻止。
func TestP7PlanDispatchDefersOnBlockingQuestionsAndDispatchesAfterAnswer(t *testing.T) {
	const runID = "run-p7-defer"
	roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	spec := p7SpecTwoAC
	plan := p7TwoPackagePlan()
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: spec, Plan: plan, Questions: p7BlockingQuestionsRaw}
		}
		// 回答续步刻意不写 spec/plan：必须能跨步骤找到最近已收集 artifact。
		return p7AnalystWrite{}
	}, map[string]p7TestReviewCfg{
		"WP-1": {Files: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
		"WP-2": {Files: []string{"src/b.txt"}, ACs: []string{"AC-2"}},
	})
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	first := p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
	if first.Status != StepDone {
		t.Fatalf("analyst initial step should be done: %+v", first)
	}
	var req QuestionRequest
	waitCond(t, 30*time.Second, "pending blocking question with deferred plan", func() bool {
		rr := p7Run(fx.e, runID)
		if len(rr.Questions) != 1 || rr.Questions[0].Status != questionPending || !rr.Questions[0].Blocking {
			return false
		}
		req = rr.Questions[0]
		return len(rr.Packages) == 0
	})
	rr := p7Run(fx.e, runID)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("deferring on pending blocking questions must not mark needs-human: %+v", rr.Reason)
	}
	if len(rr.Packages) != 0 || len(rr.StepOrder) != 1 {
		t.Fatalf("blocking pending questions must defer dispatch (0 packages, 1 step): pkgs=%v steps=%v", rr.PackageOrder, rr.StepOrder)
	}
	for _, name := range []string{"spec.md", "plan.json"} {
		if _, err := os.Stat(filepath.Join(fx.e.st.RunDir(runID), "handoff", name)); !os.IsNotExist(err) {
			t.Fatalf("deferred dispatch must not write root handoff/%s (stat err=%v)", name, err)
		}
	}
	if got := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(got) != 0 {
		t.Fatalf("deferred dispatch must not emit plan.dispatched: %+v", got)
	}
	if got := p7RunEvents(t, fx.e, runID, "plan.rejected"); len(got) != 0 {
		t.Fatalf("deferred dispatch must not emit plan.rejected: %+v", got)
	}
	if got := p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-dispatched-"); len(got) != 0 {
		t.Fatalf("deferred dispatch must not emit dispatched feed: %+v", got)
	}

	ansRes, err := fx.e.Submit(Command{
		ID: "p7-answer-q1", RunID: runID, Kind: CmdQuestionAnswer,
		Payload: mustJSON(QuestionAnswerPayload{RequestID: req.ID, Digest: req.Digest, Answers: map[string]string{"Q-1": "保留"}}),
	})
	if err != nil || !ansRes.Accepted || ansRes.StepID == "" {
		t.Fatalf("questions.answer failed: res=%+v err=%v", ansRes, err)
	}
	contStep := p7WaitStepTerminal(t, fx.e, runID, ansRes.StepID)
	if contStep.Status != StepDone || contStep.Kind != StepKindContinue {
		t.Fatalf("answer continue step should be done/continue: %+v", contStep.StepSpec)
	}
	if len(contStep.Artifacts) != 0 {
		t.Fatalf("test setup expects continue step to write no new artifacts: %+v", contStep.Artifacts)
	}
	rr = p7WaitPackages(t, fx.e, runID, 2)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("dispatch after answer must succeed: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	if len(rr.Questions) != 1 || rr.Questions[0].Status != questionAnswered {
		t.Fatalf("blocking question should be answered: %+v", rr.Questions)
	}
	if p1 := rr.Packages["WP-1"]; p1 == nil || p1.Assignee != "coder.c1" || !p1.AutoReview || len(p1.ReviewShards) != 1 || p1.ReviewShards[0].Member != "reviewer.r1" {
		t.Fatalf("dispatched WP-1 from cross-step artifacts mismatch: %+v", p1)
	}
	if got := p7ReadRunHandoff(t, fx.e, runID, "spec.md"); string(got) != spec {
		t.Fatalf("root spec.md must equal the cross-step collected artifact bytes")
	}
	if got := p7ReadRunHandoff(t, fx.e, runID, "plan.json"); string(got) != plan {
		t.Fatalf("root plan.json must equal the cross-step collected artifact bytes")
	}
	evs := p7RunEvents(t, fx.e, runID, "plan.dispatched")
	if len(evs) != 1 || evs[0].StepID != ansRes.StepID {
		t.Fatalf("plan.dispatched must be emitted once when the answer continue step completes: %+v", evs)
	}
	if msgs := p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-dispatched-"); len(msgs) != 1 {
		t.Fatalf("expected one dispatched feed after answer, got %d", len(msgs))
	}
}

// TestP7PlanDispatchIsIdempotent 覆盖：已有包后 analyst 再完成一个写全新（甚至无效）spec/plan 的续步，
// 必须完全不验证、不写 root、不派新包、不追加事件/feed；已有包/步骤/权威 handoff 字节不变。
func TestP7PlanDispatchIsIdempotent(t *testing.T) {
	const runID = "run-p7-idem"
	roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	spec := p7SpecTwoAC
	plan := p7TwoPackagePlan()
	secondSpec := "# 新规格\n\n## 验收标准\n\n### AC-9 不应被采用\n- 无\n"
	secondPlan := p7PlanJSON(p7PkgSpec{ID: "WP-9", Goal: "不该被派发", Owns: []string{"src/z.txt"}, ACs: []string{"AC-9"}})
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: spec, Plan: plan}
		}
		return p7AnalystWrite{Spec: secondSpec, Plan: secondPlan}
	}, map[string]p7TestReviewCfg{
		"WP-1": {Files: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
		"WP-2": {Files: []string{"src/b.txt"}, ACs: []string{"AC-2"}},
	})
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
	p7WaitPackages(t, fx.e, runID, 2)
	// 等 WP-1 写者真实完成并被 P7c 自动审阅通过（只读审阅 step 终结、包登记 manual pending），
	// 确保快照包含这条合法 review step，且 analyst 续步（读域 Unknown）在 WP-1 不再 running 后可获准启动。
	p7WaitPackageStepStatus(t, fx.e, runID, "WP-1", StepKindInitial, StepDone)
	p7WaitStepTerminal(t, fx.e, runID, "review-WP-1-v1-WP-1-sh1")
	waitCond(t, 45*time.Second, "WP-1 auto review pass registers manual pending", func() bool {
		rr := p7Run(fx.e, runID)
		ps := rr.Packages["WP-1"]
		return !rr.NeedsHuman && ps != nil && ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed
	})
	rootBefore := p7ReadRunHandoff(t, fx.e, runID, "plan.json")
	specBefore := p7ReadRunHandoff(t, fx.e, runID, "spec.md")
	stepsBefore := len(p7Run(fx.e, runID).StepOrder)
	evBefore := len(p7RunEvents(t, fx.e, runID, "plan.dispatched"))
	feedBefore := len(p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-dispatched-"))
	const contID = "step-p7-idem-continue"
	res, err := fx.e.Submit(Command{
		ID: "p7-idem-continue", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: contID, MemberID: "analyst.analyst",
			Kind: StepKindContinue, Prompt: "请再输出一份新计划（引擎已有包，应忽略）。", ReadOnly: true,
			ActionPlan: agent.ActionPlan{ID: "ap-p7-idem", MemberID: "analyst.analyst", WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"}},
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("submit second analyst step failed: res=%+v err=%v", res, err)
	}
	cont := p7WaitStepTerminal(t, fx.e, runID, contID)
	if cont.Status != StepDone {
		t.Fatalf("second analyst step should complete: %+v", cont.StepSpec)
	}
	// 续步确实收集了新的 spec.md/plan.json artifact（证明 hook 是被触发的，只是 len(Packages)>0 提前返回）。
	names := map[string]bool{}
	for _, a := range cont.Artifacts {
		names[a.Name] = true
	}
	if !names["spec.md"] || !names["plan.json"] {
		t.Fatalf("second analyst step should have collected new artifacts to prove hook ran: %+v", cont.Artifacts)
	}
	rr := p7Run(fx.e, runID)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("already-dispatched run must skip validation of later plans (no needs-human): needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	if len(rr.Packages) != 2 || rr.Packages["WP-9"] != nil {
		t.Fatalf("already-dispatched run must not add packages: %v", rr.PackageOrder)
	}
	if len(rr.StepOrder) != stepsBefore+1 {
		t.Fatalf("second analyst step must add only its own step (no package steps): before=%d after=%d %v", stepsBefore, len(rr.StepOrder), rr.StepOrder)
	}
	for _, id := range rr.StepOrder {
		if s := rr.Steps[id]; s != nil && s.WorkPackageID == "WP-9" {
			t.Fatalf("idempotency violated: package WP-9 step created: %+v", s)
		}
	}
	if got := p7ReadRunHandoff(t, fx.e, runID, "plan.json"); !bytes.Equal(got, rootBefore) || string(got) != plan {
		t.Fatalf("root plan.json must not be overwritten after packages exist")
	}
	if got := p7ReadRunHandoff(t, fx.e, runID, "spec.md"); !bytes.Equal(got, specBefore) || string(got) != spec {
		t.Fatalf("root spec.md must not be overwritten after packages exist")
	}
	if got := len(p7RunEvents(t, fx.e, runID, "plan.dispatched")); got != evBefore || got != 1 {
		t.Fatalf("plan.dispatched event count must stay 1, got %d (before %d)", got, evBefore)
	}
	if got := len(p7RunEvents(t, fx.e, runID, "plan.rejected")); got != 0 {
		t.Fatalf("later invalid plan must not be validated/rejected when packages exist: %d", got)
	}
	if got := len(p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-dispatched-")); got != feedBefore || got != 1 {
		t.Fatalf("plan-dispatched feed count must stay 1, got %d (before %d)", got, feedBefore)
	}
	if got := len(p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-rejected-")); got != 0 {
		t.Fatalf("later invalid plan must not emit rejected feed when packages exist: %d", got)
	}
}

// TestP7PlanDispatchCoderRoundRobinAndExplicitAssignee 覆盖：空 assignee 按包索引对冻结 coder 顺序轮转；
// 显式 assignee 保留；轮转不按“已分配计数”；不改写 plan.json 原件；prompt 使用实际分配成员及其 outbox。
func TestP7PlanDispatchCoderRoundRobinAndExplicitAssignee(t *testing.T) {
	const runID = "run-p7-coders"
	roles := p7BaseRoles([]string{"c1", "c2", "c3"}, []string{"r1", "r2"})
	plan := p7PlanJSON(
		p7PkgSpec{ID: "WP-1", Goal: "包 1", Owns: []string{"src/p1.txt"}, ACs: []string{"AC-1"}},
		p7PkgSpec{ID: "WP-2", Goal: "包 2", Owns: []string{"src/p2.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-1"}, Assignee: "coder.c3"},
		p7PkgSpec{ID: "WP-3", Goal: "包 3", Owns: []string{"src/p3.txt"}, Depends: []string{"WP-2"}, ACs: []string{"AC-1"}},
		p7PkgSpec{ID: "WP-4", Goal: "包 4", Owns: []string{"src/p4.txt"}, Depends: []string{"WP-3"}, ACs: []string{"AC-1"}},
	)
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecAC1, Plan: plan}
		}
		return p7AnalystWrite{}
	}, map[string]p7TestReviewCfg{
		"WP-1": {Files: []string{"src/p1.txt"}, ACs: []string{"AC-1"}},
		"WP-2": {Files: []string{"src/p2.txt"}, ACs: []string{"AC-1"}},
		"WP-3": {Files: []string{"src/p3.txt"}, ACs: []string{"AC-1"}},
		"WP-4": {Files: []string{"src/p4.txt"}, ACs: []string{"AC-1"}},
	})
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
	rr := p7WaitPackages(t, fx.e, runID, 4)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("valid multi-coder plan must dispatch: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	wantAssignees := map[string]string{
		"WP-1": "coder.c1", // index 0 % 3
		"WP-2": "coder.c3", // 显式 coder.c3 保留（索引 1 的轮转本是 c2）
		"WP-3": "coder.c3", // index 2 % 3
		"WP-4": "coder.c1", // index 3 % 3（按包索引，而非已分配计数）
	}
	for _, id := range []string{"WP-1", "WP-2", "WP-3", "WP-4"} {
		ps := rr.Packages[id]
		if ps == nil || ps.Assignee != agent.MemberID(wantAssignees[id]) {
			t.Fatalf("package %s assignee mismatch: want %s got %+v", id, wantAssignees[id], ps)
		}
		if !ps.AutoReview || len(ps.ReviewShards) != 1 {
			t.Fatalf("package %s must be auto review with one shard: %+v", id, ps)
		}
		step := p7PackageStep(t, rr, id, StepKindInitial)
		member := wantAssignees[id]
		if step.MemberID != agent.MemberID(member) || step.RoleID != "coder" {
			t.Fatalf("package %s step member/role mismatch: %s/%s", id, step.MemberID, step.RoleID)
		}
		if !strings.Contains(step.Prompt, "执行成员 "+member+"（角色 coder）") ||
			!strings.Contains(step.Prompt, ".coagents/outbox/"+member+"/report.md") {
			t.Fatalf("package %s prompt must name actual assignee and its outbox:\n%s", id, step.Prompt)
		}
	}
	if got := p7ReadRunHandoff(t, fx.e, runID, "plan.json"); got == nil || string(got) != plan {
		t.Fatalf("plan.json original bytes must be preserved (empty assignees not rewritten)")
	}
	if !strings.Contains(plan, `"assignee":""`) || strings.Count(plan, `"assignee":""`) != 3 {
		t.Fatalf("test plan should contain three empty assignees to prove non-rewrite: %s", plan)
	}
	if !strings.Contains(string(p7ReadRunHandoff(t, fx.e, runID, "spec.md")), "### AC-1") {
		t.Fatalf("root spec.md must be the real analyst artifact")
	}
}

// TestP7PlanDispatchReviewerRotationOneShardPerPackage 覆盖：每包恰 1 个 shard（<pkgID>-sh1），Member 按包索引
// 对冻结 reviewer 列表轮转，RequiredAC=包 ACs 独立副本，Sandbox=read-only，RoleID=reviewer；P7c 起 WP-1 写者
// 完成后按其轮转 reviewer/shard 自动派 1 个只读 review step，其余包仍因依赖待发布而排队、尚未派审。
func TestP7PlanDispatchReviewerRotationOneShardPerPackage(t *testing.T) {
	const runID = "run-p7-reviewers"
	roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2", "r3"})
	plan := p7PlanJSON(
		p7PkgSpec{ID: "WP-1", Goal: "审阅轮转 1", Owns: []string{"src/p1.txt"}, ACs: []string{"AC-1"}},
		p7PkgSpec{ID: "WP-2", Goal: "审阅轮转 2", Owns: []string{"src/p2.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}},
		p7PkgSpec{ID: "WP-3", Goal: "审阅轮转 3", Owns: []string{"src/p3.txt"}, Depends: []string{"WP-2"}, ACs: []string{"AC-1", "AC-2"}},
		p7PkgSpec{ID: "WP-4", Goal: "审阅轮转 4", Owns: []string{"src/p4.txt"}, Depends: []string{"WP-3"}, ACs: []string{"AC-1"}},
	)
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, map[string]p7TestReviewCfg{
		"WP-1": {Files: []string{"src/p1.txt"}, ACs: []string{"AC-1"}},
		"WP-2": {Files: []string{"src/p2.txt"}, ACs: []string{"AC-2"}},
		"WP-3": {Files: []string{"src/p3.txt"}, ACs: []string{"AC-1", "AC-2"}},
		"WP-4": {Files: []string{"src/p4.txt"}, ACs: []string{"AC-1"}},
	})
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
	rr := p7WaitPackages(t, fx.e, runID, 4)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("valid plan must dispatch: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	// 等 WP-1 写者完成并被自动只读审阅通过，再断言最终步骤集（避免与异步 review step 创建竞态）。
	p7WaitPackageStepStatus(t, fx.e, runID, "WP-1", StepKindInitial, StepDone)
	reviewStep := p7WaitStepTerminal(t, fx.e, runID, "review-WP-1-v1-WP-1-sh1")
	if reviewStep.Status != StepDone {
		t.Fatalf("WP-1 auto review step should complete done: %+v", reviewStep)
	}
	waitCond(t, 45*time.Second, "WP-1 auto review pass registers manual pending", func() bool {
		rr := p7Run(fx.e, runID)
		ps := rr.Packages["WP-1"]
		return !rr.NeedsHuman && ps != nil && ps.Status == PkgPassed && ps.PendingDigest != "" && ps.ReviewPassed
	})
	rr = p7Run(fx.e, runID)
	wantReviewer := map[string]string{"WP-1": "reviewer.r1", "WP-2": "reviewer.r2", "WP-3": "reviewer.r3", "WP-4": "reviewer.r1"}
	wantACs := map[string][]string{
		"WP-1": {"AC-1"}, "WP-2": {"AC-2"}, "WP-3": {"AC-1", "AC-2"}, "WP-4": {"AC-1"},
	}
	for _, id := range []string{"WP-1", "WP-2", "WP-3", "WP-4"} {
		ps := rr.Packages[id]
		if ps == nil || len(ps.ReviewShards) != 1 {
			t.Fatalf("package %s must have exactly one review shard: %+v", id, ps)
		}
		sh := ps.ReviewShards[0]
		if sh.ShardID != id+"-sh1" || sh.Member != agent.MemberID(wantReviewer[id]) || sh.RoleID != "reviewer" {
			t.Fatalf("package %s shard rotation/ID mismatch: %+v", id, sh)
		}
		if sh.Sandbox != agent.SandboxPolicy("read-only") || sh.AllowReassign || sh.ACP || sh.HostReadOnlyEnforced {
			t.Fatalf("package %s shard sandbox/reassign flags mismatch: %+v", id, sh)
		}
		if sh.RunID != "" || sh.Artifact != "" || sh.Base != "" || sh.RuleDigest != "" || sh.Toolchain != "" {
			t.Fatalf("package %s shard gate-resolved fields must be empty in P7b: %+v", id, sh)
		}
		if strings.Join(sh.RequiredAC, ",") != strings.Join(wantACs[id], ",") {
			t.Fatalf("package %s shard RequiredAC mismatch: want %v got %v", id, wantACs[id], sh.RequiredAC)
		}
		// RequiredAC 必须是独立副本，而非与 PackageState.ACs 共享底层数组。
		sh.RequiredAC[0] = "MUTATED"
		if got := p7Run(fx.e, runID).Packages[id].ReviewShards[0].RequiredAC[0]; got != wantACs[id][0] {
			t.Fatalf("package %s shard RequiredAC must be a deep copy", id)
		}
	}
	// 共 analyst + 4 个包 initial + WP-1 的 1 个自动只读 review step；WP-2/3/4 尚未写、不派审。
	var reviews []*Step
	for _, id := range rr.StepOrder {
		if s := rr.Steps[id]; s != nil && s.Kind == StepKindReview {
			reviews = append(reviews, s)
		}
	}
	if len(reviews) != 1 {
		t.Fatalf("expected exactly one auto review step (WP-1) with dependents still queued, got %d: %v", len(reviews), rr.StepOrder)
	}
	rs := reviews[0]
	if rs.ID != "review-WP-1-v1-WP-1-sh1" || rs.WorkPackageID != "WP-1" || rs.ShardID != "WP-1-sh1" ||
		rs.ReviewRound != 1 || rs.MemberID != "reviewer.r1" || rs.RoleID != "reviewer" || rs.Status != StepDone ||
		!rs.ReadOnly || rs.Worktree != p7PackageStep(t, rr, "WP-1", StepKindInitial).Worktree {
		t.Fatalf("WP-1 auto review step binding mismatch: %+v", rs.StepSpec)
	}
	for _, id := range []string{"WP-2", "WP-3", "WP-4"} {
		for _, rid := range rr.StepOrder {
			if s := rr.Steps[rid]; s != nil && s.Kind == StepKindReview && s.WorkPackageID == id {
				t.Fatalf("dependents must not be auto-reviewed before writer done/publish: %+v", s)
			}
		}
	}
	if len(rr.StepOrder) != 6 {
		t.Fatalf("expected analyst + 4 package initial + 1 WP-1 review step, got %v", rr.StepOrder)
	}
	evs := p7RunEvents(t, fx.e, runID, "plan.dispatched")
	if len(evs) != 1 {
		t.Fatalf("expected one plan.dispatched event, got %d", len(evs))
	}
	var data autoPlanDispatchedData
	if err := json.Unmarshal(evs[0].Data, &data); err != nil {
		t.Fatalf("decode plan.dispatched data: %v", err)
	}
	if strings.Join(data.Reviewers, ",") != "reviewer.r1,reviewer.r2,reviewer.r3,reviewer.r1" ||
		strings.Join(data.ShardIDs, ",") != "WP-1-sh1,WP-2-sh1,WP-3-sh1,WP-4-sh1" {
		t.Fatalf("audit reviewers/shardIDs rotation mismatch: %+v", data)
	}
}

// TestP7PlanDispatchRejectsTamperedArtifactSHA 覆盖：artifact 权威副本在收集后被篡改，SHA256 与 ArtifactRecord
// 不一致时必须拒绝派发（needs-human 真实原因、0 包 0 root），绝不以篡改内容派包。先用 blocking question 延迟派发，
// 在回答续步前篡改已收集的成员副本。
func TestP7PlanDispatchRejectsTamperedArtifactSHA(t *testing.T) {
	const runID = "run-p7-tamper"
	roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	plan := p7TwoPackagePlan()
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan, Questions: p7BlockingQuestionsRaw}
		}
		return p7AnalystWrite{}
	})
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	first := p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
	if first.Status != StepDone {
		t.Fatalf("analyst initial step should be done: %+v", first)
	}
	var req QuestionRequest
	waitCond(t, 30*time.Second, "blocking question defers dispatch", func() bool {
		rr := p7Run(fx.e, runID)
		if len(rr.Questions) != 1 || rr.Questions[0].Status != questionPending || len(rr.Packages) != 0 {
			return false
		}
		req = rr.Questions[0]
		return true
	})
	var planPath string
	for _, a := range first.Artifacts {
		if a.Name == "plan.json" {
			planPath = a.Path
		}
	}
	if planPath == "" {
		t.Fatalf("analyst step missing plan.json artifact: %+v", first.Artifacts)
	}
	if err := os.WriteFile(planPath, []byte(plan+"\n"), 0o644); err != nil {
		t.Fatalf("tamper authoritative member copy: %v", err)
	}
	ansRes, err := fx.e.Submit(Command{
		ID: "p7-tamper-answer", RunID: runID, Kind: CmdQuestionAnswer,
		Payload: mustJSON(QuestionAnswerPayload{RequestID: req.ID, Digest: req.Digest, Answers: map[string]string{"Q-1": "保留"}}),
	})
	if err != nil || !ansRes.Accepted {
		t.Fatalf("questions.answer failed: res=%+v err=%v", ansRes, err)
	}
	p7WaitStepTerminal(t, fx.e, runID, ansRes.StepID)
	waitCond(t, 30*time.Second, "tampered artifact leaves needs-human", func() bool {
		return p7Run(fx.e, runID).NeedsHuman
	})
	rr := p7Run(fx.e, runID)
	for _, want := range []string{"SHA256", "不一致", "plan.json"} {
		if !strings.Contains(rr.Reason, want) {
			t.Fatalf("tamper rejection reason missing %q: %q", want, rr.Reason)
		}
	}
	if len(rr.Packages) != 0 || len(rr.PackageOrder) != 0 {
		t.Fatalf("tampered artifact must not create packages: %v", rr.PackageOrder)
	}
	for _, name := range []string{"spec.md", "plan.json"} {
		if _, err := os.Stat(filepath.Join(fx.e.st.RunDir(runID), "handoff", name)); !os.IsNotExist(err) {
			t.Fatalf("tampered artifact must not write root handoff/%s (stat err=%v)", name, err)
		}
	}
	if evs := p7RunEvents(t, fx.e, runID, "plan.rejected"); len(evs) != 1 || !strings.Contains(evs[0].Body, "SHA256") {
		t.Fatalf("expected one plan.rejected event with SHA reason: %+v", evs)
	}
	if msgs := p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-rejected-"); len(msgs) != 1 {
		t.Fatalf("expected one rejected feed for tampered artifact, got %d", len(msgs))
	}
	if evs := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(evs) != 0 {
		t.Fatalf("tampered artifact must not emit plan.dispatched: %+v", evs)
	}
}

// p7SubmitAnalystContinue 通过真实 CmdSubmitStep 追加一个 analyst 只读续步并等待其终结。
func p7SubmitAnalystContinue(t *testing.T, fx *p7Fixture, cmdID, stepID, prompt string) Step {
	t.Helper()
	res, err := fx.e.Submit(Command{
		ID: cmdID, RunID: fx.runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: fx.runID, StepID: stepID, MemberID: "analyst.analyst",
			Kind: StepKindContinue, Prompt: prompt, ReadOnly: true,
			ActionPlan: agent.ActionPlan{ID: "ap-" + stepID, MemberID: "analyst.analyst", WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"}},
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("submit analyst continue step %s failed: res=%+v err=%v", stepID, res, err)
	}
	return p7WaitStepTerminal(t, fx.e, fx.runID, stepID)
}

// TestP7PlanDispatchNeedsHumanBarrier 覆盖 I-1/I-2 的真实流程：
// a) 同一步合法 spec/plan + 语义无效 questions.json（questions 归约置 needs-human 但返回 nil）不得派发；
// b) 既有非本机制 needs-human（invalid questions）后再追加 analyst 续步写合法 spec/plan 不得派发、不得改原因；
// c) invalid questions → invalid plan 续步 → valid plan 续步 仍保持 needs-human 与原 questions 原因（I-2 三步 probe）。
func TestP7PlanDispatchNeedsHumanBarrier(t *testing.T) {
	t.Run("same-step invalid questions with valid spec and plan does not dispatch", func(t *testing.T) {
		const runID = "run-p7-nh-same"
		roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
		runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
			if call == 1 {
				return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7TwoPackagePlan(), Questions: `{"questions":[]}`}
			}
			return p7AnalystWrite{}
		})
		fx := startP7PlanDispatchFixture(t, runID, roles, runner)
		if step := p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID); step.Status != StepDone {
			t.Fatalf("analyst step should still be done when questions.json is semantically invalid: %+v", step)
		}
		waitCond(t, 30*time.Second, "same-step invalid questions leave needs-human", func() bool {
			return p7Run(fx.e, runID).NeedsHuman
		})
		rr := p7Run(fx.e, runID)
		for _, want := range []string{"questions.json 无效", "问题列表为空"} {
			if !strings.Contains(rr.Reason, want) {
				t.Fatalf("needs-human reason must be the real questions failure (%q missing): %q", want, rr.Reason)
			}
		}
		if rr.PlanRejectedReason != "" || strings.Contains(rr.Reason, planRejectedReasonPrefix) {
			t.Fatalf("invalid questions must block plan validation before any plan rejection is recorded: reason=%q planRejected=%q", rr.Reason, rr.PlanRejectedReason)
		}
		if len(rr.Packages) != 0 || len(rr.PackageOrder) != 0 {
			t.Fatalf("needs-human questions must prevent auto-dispatch (zero packages): %v", rr.PackageOrder)
		}
		if len(rr.Steps) != 1 || len(rr.StepOrder) != 1 || rr.StepOrder[0] != fx.analystStepID {
			t.Fatalf("needs-human questions must prevent any package step: %v", rr.StepOrder)
		}
		if len(rr.Questions) != 0 {
			t.Fatalf("semantic invalid questions must not create pending questions: %+v", rr.Questions)
		}
		for _, name := range []string{"spec.md", "plan.json"} {
			if _, err := os.Stat(filepath.Join(fx.e.st.RunDir(runID), "handoff", name)); !os.IsNotExist(err) {
				t.Fatalf("blocked dispatch must not write root handoff/%s (stat err=%v)", name, err)
			}
		}
		if calls := runner.snapshotCalls(); len(calls) != 1 {
			t.Fatalf("blocked dispatch must not launch any package writer; calls=%d", len(calls))
		}
		if evs := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(evs) != 0 {
			t.Fatalf("blocked dispatch must not emit plan.dispatched: %+v", evs)
		}
		if evs := p7RunEvents(t, fx.e, runID, "plan.rejected"); len(evs) != 0 {
			t.Fatalf("needs-human barrier must return before validating/recording plan rejection: %+v", evs)
		}
		for _, prefix := range []string{"feed-system-plan-dispatched-", "feed-system-plan-rejected-"} {
			if msgs := p7FeedWithPrefix(t, fx.e, runID, prefix); len(msgs) != 0 {
				t.Fatalf("blocked dispatch must not emit %s feed: %+v", prefix, msgs)
			}
		}
	})

	t.Run("prior questions needs-human blocks later valid plan continuation", func(t *testing.T) {
		const runID = "run-p7-nh-prior"
		roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
		runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
			if call == 1 {
				return p7AnalystWrite{Questions: `{"questions":[]}`}
			}
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7TwoPackagePlan()}
		})
		fx := startP7PlanDispatchFixture(t, runID, roles, runner)
		p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
		waitCond(t, 30*time.Second, "prior invalid questions leave needs-human", func() bool {
			return p7Run(fx.e, runID).NeedsHuman
		})
		prior := p7Run(fx.e, runID)
		if !strings.Contains(prior.Reason, "questions.json 无效") {
			t.Fatalf("setup: expected questions-invalid reason, got %q", prior.Reason)
		}
		const contID = "step-p7-nh-prior-continue"
		cont := p7SubmitAnalystContinue(t, fx, "p7-nh-prior-submit", contID, p7RetryPrompt)
		if cont.Status != StepDone {
			t.Fatalf("analyst continuation should complete as a normal read-only step: %+v", cont)
		}
		rr := p7Run(fx.e, runID)
		if !rr.NeedsHuman || !strings.Contains(rr.Reason, "questions.json 无效") {
			t.Fatalf("prior non-plan needs-human must remain after a later valid plan: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
		}
		if rr.Reason != prior.Reason {
			t.Fatalf("prior needs-human reason must not be rewritten by the blocked plan: before=%q after=%q", prior.Reason, rr.Reason)
		}
		if rr.PlanRejectedReason != "" || strings.Contains(rr.Reason, planRejectedReasonPrefix) {
			t.Fatalf("blocked plan must not be recorded as this mechanism's rejection: reason=%q planRejected=%q", rr.Reason, rr.PlanRejectedReason)
		}
		if len(rr.Packages) != 0 || len(rr.PackageOrder) != 0 || len(rr.StepOrder) != 2 {
			t.Fatalf("blocked plan must not dispatch packages/steps: pkgs=%v steps=%v", rr.PackageOrder, rr.StepOrder)
		}
		for _, name := range []string{"spec.md", "plan.json"} {
			if _, err := os.Stat(filepath.Join(fx.e.st.RunDir(runID), "handoff", name)); !os.IsNotExist(err) {
				t.Fatalf("blocked plan continuation must not write root handoff/%s (stat err=%v)", name, err)
			}
		}
		if calls := runner.snapshotCalls(); len(calls) != 2 {
			t.Fatalf("only the two analyst steps should have run; no writer calls: calls=%d", len(calls))
		}
		if evs := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(evs) != 0 {
			t.Fatalf("blocked plan continuation must not emit plan.dispatched: %+v", evs)
		}
		if evs := p7RunEvents(t, fx.e, runID, "plan.rejected"); len(evs) != 0 {
			t.Fatalf("needs-human barrier must not validate/record the blocked plan: %+v", evs)
		}
		for _, prefix := range []string{"feed-system-plan-dispatched-", "feed-system-plan-rejected-"} {
			if msgs := p7FeedWithPrefix(t, fx.e, runID, prefix); len(msgs) != 0 {
				t.Fatalf("blocked plan continuation must not emit %s feed: %+v", prefix, msgs)
			}
		}
	})

	t.Run("invalid questions then invalid plan then valid plan stays needs-human", func(t *testing.T) {
		const runID = "run-p7-nh-three"
		roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
		runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
			switch call {
			case 1:
				return p7AnalystWrite{Questions: `{"questions":[]}`}
			case 2:
				return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7PlanJSON(p7PkgSpec{ID: "WP-BAD", Goal: "无效 plan", Owns: []string{"src/bad.txt"}, ACs: []string{"AC-9"}})}
			default:
				return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7TwoPackagePlan()}
			}
		})
		fx := startP7PlanDispatchFixture(t, runID, roles, runner)
		p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
		waitCond(t, 30*time.Second, "questions needs-human", func() bool { return p7Run(fx.e, runID).NeedsHuman })
		prior := p7Run(fx.e, runID)
		if !strings.Contains(prior.Reason, "questions.json 无效") {
			t.Fatalf("setup: expected questions-invalid reason, got %q", prior.Reason)
		}
		bad := p7SubmitAnalystContinue(t, fx, "p7-nh-three-submit-bad", "step-p7-nh-three-bad", "写一份无效 plan")
		if bad.Status != StepDone {
			t.Fatalf("invalid-plan analyst step should complete: %+v", bad)
		}
		mid := p7Run(fx.e, runID)
		if !mid.NeedsHuman || !strings.Contains(mid.Reason, "questions.json 无效") || mid.Reason != prior.Reason {
			t.Fatalf("invalid plan step must not overwrite prior questions needs-human: needsHuman=%v reason=%q", mid.NeedsHuman, mid.Reason)
		}
		if mid.PlanRejectedReason != "" || strings.Contains(mid.Reason, planRejectedReasonPrefix) || len(mid.Packages) != 0 {
			t.Fatalf("invalid plan step must be blocked by needs-human before validation/rejection: reason=%q planRejected=%q pkgs=%v", mid.Reason, mid.PlanRejectedReason, mid.PackageOrder)
		}
		good := p7SubmitAnalystContinue(t, fx, "p7-nh-three-submit-good", "step-p7-nh-three-good", p7RetryPrompt)
		if good.Status != StepDone {
			t.Fatalf("valid-plan analyst step should complete: %+v", good)
		}
		rr := p7Run(fx.e, runID)
		if !rr.NeedsHuman || !strings.Contains(rr.Reason, "questions.json 无效") || rr.Reason != prior.Reason {
			t.Fatalf("valid plan must not clear prior questions needs-human: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
		}
		if rr.PlanRejectedReason != "" {
			t.Fatalf("blocked plans must not leave a plan-rejection marker: %q", rr.PlanRejectedReason)
		}
		if len(rr.Packages) != 0 || len(rr.PackageOrder) != 0 || len(rr.StepOrder) != 3 {
			t.Fatalf("three-step probe must stay zero-package: pkgs=%v steps=%v", rr.PackageOrder, rr.StepOrder)
		}
		for _, name := range []string{"spec.md", "plan.json"} {
			if _, err := os.Stat(filepath.Join(fx.e.st.RunDir(runID), "handoff", name)); !os.IsNotExist(err) {
				t.Fatalf("three-step probe must not write root handoff/%s (stat err=%v)", name, err)
			}
		}
		if calls := runner.snapshotCalls(); len(calls) != 3 {
			t.Fatalf("only the three analyst steps should have run; writerCalls must stay 0: calls=%d", len(calls))
		}
		if evs := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(evs) != 0 {
			t.Fatalf("three-step probe must not emit plan.dispatched: %+v", evs)
		}
		if evs := p7RunEvents(t, fx.e, runID, "plan.rejected"); len(evs) != 0 {
			t.Fatalf("three-step probe must not validate/record blocked plans: %+v", evs)
		}
		for _, prefix := range []string{"feed-system-plan-dispatched-", "feed-system-plan-rejected-"} {
			if msgs := p7FeedWithPrefix(t, fx.e, runID, prefix); len(msgs) != 0 {
				t.Fatalf("three-step probe must not emit %s feed: %+v", prefix, msgs)
			}
		}
	})
}

// p7NewRejectAuditEngine 构造仅用于直接单测 rejectAutoPlan 的最小 Engine（真实 store/feed，无 loop goroutine）。
func p7NewRejectAuditEngine(t *testing.T, runID string) *Engine {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.CreateRun(runID, store.Meta{RunID: runID}); err != nil {
		t.Fatal(err)
	}
	return &Engine{st: st, feed: NewFeed(st)}
}

// TestP7PlanDispatchRejectAutoPlanReasonOwnership 直接覆盖 I-2 的 rejectAutoPlan 归属语义：
// 已有其它 needs-human 时保留原 Reason（追加本次拒绝说明）、不登记 PlanRejectedReason；此前正是本机制拒绝原文时
// 可被本次新拒绝取代；原本非 needs-human 时本次拒绝拥有 Reason 并登记 PlanRejectedReason。
func TestP7PlanDispatchRejectAutoPlanReasonOwnership(t *testing.T) {
	t.Run("other needs-human reason is preserved and not owned", func(t *testing.T) {
		const runID = "run-p7-reject-other"
		e := p7NewRejectAuditEngine(t, runID)
		prior := "questions.json 无效: 问题列表为空"
		run := &RunState{ID: runID, SessionID: "sess-x", NeedsHuman: true, Reason: prior,
			Packages: map[string]*PackageState{}, Steps: map[string]*Step{}}
		step := &Step{StepSpec: StepSpec{ID: "step-reject-other", MemberID: "analyst.analyst"}}
		e.rejectAutoPlan(run, step, "plan-digest", "", "plan.json 校验失败: 未知验收标准")
		if !run.NeedsHuman {
			t.Fatal("rejectAutoPlan must keep needs-human")
		}
		if !strings.Contains(run.Reason, prior) {
			t.Fatalf("original other needs-human reason must be preserved: %q", run.Reason)
		}
		if !strings.Contains(run.Reason, planRejectedReasonPrefix) || !strings.Contains(run.Reason, "未知验收标准") {
			t.Fatalf("plan rejection explanation should be appended: %q", run.Reason)
		}
		if run.PlanRejectedReason != "" {
			t.Fatalf("mixed/other needs-human must not be recorded as plan-owned rejection: %q", run.PlanRejectedReason)
		}
		evs := p7RunEvents(t, e, runID, "plan.rejected")
		if len(evs) != 1 || !strings.Contains(evs[0].Body, "原 st.Reason 已保留") {
			t.Fatalf("expected one plan.rejected event documenting preserved prior reason: %+v", evs)
		}
		var data map[string]any
		if err := json.Unmarshal(evs[0].Data, &data); err != nil {
			t.Fatalf("decode rejected event data: %v", err)
		}
		if v, _ := data["priorNeedsHumanPreserved"].(bool); !v {
			t.Fatalf("rejected event data should mark priorNeedsHumanPreserved: %v", data)
		}
		feeds := p7FeedWithPrefix(t, e, runID, "feed-system-plan-rejected-")
		if len(feeds) != 1 || !strings.Contains(feeds[0].Body, "原 st.Reason 已保留") || !strings.Contains(feeds[0].Body, "未知验收标准") {
			t.Fatalf("expected one rejected feed with real cause and preserved-prior note: %+v", feeds)
		}
	})

	t.Run("prior self-owned plan rejection can be replaced", func(t *testing.T) {
		const runID = "run-p7-reject-self"
		e := p7NewRejectAuditEngine(t, runID)
		oldReason := planRejectedReasonPrefix + "旧的 plan 错误"
		run := &RunState{ID: runID, SessionID: "sess-x", NeedsHuman: true, Reason: oldReason, PlanRejectedReason: oldReason,
			Packages: map[string]*PackageState{}, Steps: map[string]*Step{}}
		step := &Step{StepSpec: StepSpec{ID: "step-reject-self", MemberID: "analyst.analyst"}}
		e.rejectAutoPlan(run, step, "", "", "新的 plan 错误")
		want := planRejectedReasonPrefix + "新的 plan 错误"
		if !run.NeedsHuman || run.Reason != want || run.PlanRejectedReason != want {
			t.Fatalf("self-owned old plan rejection should be replaced by new reason: needsHuman=%v reason=%q planRejected=%q", run.NeedsHuman, run.Reason, run.PlanRejectedReason)
		}
		if strings.Contains(run.Reason, "旧的 plan 错误") {
			t.Fatalf("old self-owned reason should be replaced, not appended: %q", run.Reason)
		}
		if evs := p7RunEvents(t, e, runID, "plan.rejected"); len(evs) != 1 || strings.Contains(evs[0].Body, "原 st.Reason 已保留") {
			t.Fatalf("self-owned rejection should be recorded as owned, not as preserved prior reason: %+v", evs)
		}
	})

	t.Run("non needs-human rejection owns the reason", func(t *testing.T) {
		const runID = "run-p7-reject-fresh"
		e := p7NewRejectAuditEngine(t, runID)
		run := &RunState{ID: runID, SessionID: "sess-x", Packages: map[string]*PackageState{}, Steps: map[string]*Step{}}
		step := &Step{StepSpec: StepSpec{ID: "step-reject-fresh", MemberID: "analyst.analyst"}}
		e.rejectAutoPlan(run, step, "", "", "缺 spec")
		want := planRejectedReasonPrefix + "缺 spec"
		if !run.NeedsHuman || run.Reason != want || run.PlanRejectedReason != want {
			t.Fatalf("fresh rejection must own Reason and PlanRejectedReason: needsHuman=%v reason=%q planRejected=%q", run.NeedsHuman, run.Reason, run.PlanRejectedReason)
		}
		if evs := p7RunEvents(t, e, runID, "plan.rejected"); len(evs) != 1 {
			t.Fatalf("expected one plan.rejected event, got %+v", evs)
		}
	})
}

// TestP7PlanDispatchIgnoresAnalystStepWithoutPlanArtifact 是“无 plan.json 即不触发”的守护测试：
// analyst 只写 spec.md 与非阻塞 questions.json（没有 plan.json）时旧行为完全不变——question 照常 pending 可答，
// 无 needs-human、无包、无步骤、root 无 handoff、无 plan 事件/feed、无额外 runner 调用。
func TestP7PlanDispatchIgnoresAnalystStepWithoutPlanArtifact(t *testing.T) {
	const runID = "run-p7-noplan"
	const nonBlockingQuestion = `{"questions":[{"id":"Q-2","text":"补充说明（可空）","options":[],"blocking":false}]}`
	roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecAC1, Questions: nonBlockingQuestion}
		}
		return p7AnalystWrite{}
	})
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	step := p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
	if step.Status != StepDone {
		t.Fatalf("analyst step without plan.json should complete normally: %+v", step)
	}
	waitCond(t, 30*time.Second, "non-blocking question pending without plan", func() bool {
		rr := p7Run(fx.e, runID)
		return len(rr.Questions) == 1 && rr.Questions[0].Status == questionPending && !rr.Questions[0].Blocking
	})
	rr := p7Run(fx.e, runID)
	if rr.NeedsHuman || rr.Reason != "" || rr.PlanRejectedReason != "" {
		t.Fatalf("no plan.json must silently keep old behavior (no needs-human): needsHuman=%v reason=%q planRejected=%q", rr.NeedsHuman, rr.Reason, rr.PlanRejectedReason)
	}
	if len(rr.Packages) != 0 || len(rr.PackageOrder) != 0 {
		t.Fatalf("no plan.json must create zero packages: %v", rr.PackageOrder)
	}
	if len(rr.Steps) != 1 || len(rr.StepOrder) != 1 || rr.StepOrder[0] != fx.analystStepID {
		t.Fatalf("no plan.json must create zero package steps: %v", rr.StepOrder)
	}
	q := rr.Questions[0]
	if q.MemberID != "analyst.analyst" || q.Blocking || len(q.Questions) != 1 || q.Questions[0].ID != "Q-2" {
		t.Fatalf("legacy non-blocking question handling must be intact: %+v", q)
	}
	for _, name := range []string{"spec.md", "plan.json"} {
		if _, err := os.Stat(filepath.Join(fx.e.st.RunDir(runID), "handoff", name)); !os.IsNotExist(err) {
			t.Fatalf("no plan.json must not write root handoff/%s (stat err=%v)", name, err)
		}
	}
	if calls := runner.snapshotCalls(); len(calls) != 1 {
		t.Fatalf("no plan.json must not launch package writers: calls=%d", len(calls))
	}
	if evs := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(evs) != 0 {
		t.Fatalf("no plan.json must not emit plan.dispatched: %+v", evs)
	}
	if evs := p7RunEvents(t, fx.e, runID, "plan.rejected"); len(evs) != 0 {
		t.Fatalf("no plan.json must not emit plan.rejected: %+v", evs)
	}
	for _, prefix := range []string{"feed-system-plan-dispatched-", "feed-system-plan-rejected-"} {
		if msgs := p7FeedWithPrefix(t, fx.e, runID, prefix); len(msgs) != 0 {
			t.Fatalf("no plan.json must not emit %s feed: %+v", prefix, msgs)
		}
	}
}

// p7BindingsForRoles 为全部冻结角色生成同一 worktree 的绑定（供旧 session.start.Packages 用例；P7d 自动派发
// fixture 直接用 startP7PlanDispatchFixtureOnEnv 绑定独立 init/analyst worktree）。
func p7BindingsForRoles(roles []agent.FrozenRole, wtPath string) []agent.SessionBinding {
	bindings := make([]agent.SessionBinding, 0, len(roles))
	for _, r := range roles {
		bindings = append(bindings, agent.SessionBinding{
			Member: r.Member, AgentID: r.AgentID, Driver: "fixture",
			SessionID: agent.SessionID("backend-" + string(r.Member)),
			Cwd:       wtPath, ModelObserved: agent.ModelObserved{EntryVersion: "v1.0.0"},
		})
	}
	return bindings
}

// TestP7PlanDispatchLegacyPackagePathsKeepAutoReviewFalse 覆盖旧显式派发路径（CmdSubmitPackages 与
// session.start.Packages）完全不进入自动 plan 派发语义：AutoReview 保持 false、ReviewShards 为空/原样、
// 无 plan.dispatched/rejected 事件/feed、无自动 review step，写者按旧流程走。
func TestP7PlanDispatchLegacyPackagePathsKeepAutoReviewFalse(t *testing.T) {
	t.Run("CmdSubmitPackages", func(t *testing.T) {
		const runID = "run-p7-legacy-cmd"
		roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
		runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
			if call == 1 {
				return p7AnalystWrite{Spec: p7SpecAC1}
			}
			return p7AnalystWrite{}
		})
		fx := startP7PlanDispatchFixture(t, runID, roles, runner)
		p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
		waitCond(t, 30*time.Second, "no auto packages before legacy submit", func() bool {
			rr := p7Run(fx.e, runID)
			return len(rr.Packages) == 0 && !rr.NeedsHuman
		})
		res, err := fx.e.Submit(Command{
			ID: "p7-legacy-cmd-submit", RunID: runID, Kind: CmdSubmitPackages,
			Payload: mustJSON(SubmitPackagesPayload{RunID: runID, Packages: []agent.WorkPackage{
				{ID: "WP-LEGACY", Goal: "旧显式包", Owns: []string{"src/legacy.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
			}}),
		})
		if err != nil || !res.Accepted {
			t.Fatalf("legacy CmdSubmitPackages failed: res=%+v err=%v", res, err)
		}
		p7WaitPackages(t, fx.e, runID, 1)
		wpStepID := p7WaitPackageStepStatus(t, fx.e, runID, "WP-LEGACY", StepKindInitial, StepDone)
		rr := p7Run(fx.e, runID)
		ps := rr.Packages["WP-LEGACY"]
		if ps == nil {
			t.Fatal("legacy package missing")
		}
		if ps.AutoReview {
			t.Fatalf("legacy CmdSubmitPackages package must keep AutoReview=false: %+v", ps)
		}
		if len(ps.ReviewShards) != 0 {
			t.Fatalf("legacy package without configured shards must keep ReviewShards empty: %+v", ps.ReviewShards)
		}
		if ps.Status != PkgAwaitingReview || ps.Assignee != "coder.c1" {
			t.Fatalf("legacy package should follow old AwaitingReview flow: %+v", ps)
		}
		step := stepByID(fx.e.Projection(), runID, wpStepID)
		if step.ReadOnly || step.MemberID != "coder.c1" || step.WorkPackageID != "WP-LEGACY" {
			t.Fatalf("legacy package step mismatch: %+v", step.StepSpec)
		}
		for _, id := range rr.StepOrder {
			if s := rr.Steps[id]; s != nil && s.Kind == StepKindReview {
				t.Fatalf("legacy non-AutoReview package must not get auto review steps: %+v", s)
			}
		}
		if evs := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(evs) != 0 {
			t.Fatalf("legacy CmdSubmitPackages must not emit plan.dispatched: %+v", evs)
		}
		if evs := p7RunEvents(t, fx.e, runID, "plan.rejected"); len(evs) != 0 {
			t.Fatalf("legacy CmdSubmitPackages must not emit plan.rejected: %+v", evs)
		}
		for _, prefix := range []string{"feed-system-plan-dispatched-", "feed-system-plan-rejected-"} {
			if msgs := p7FeedWithPrefix(t, fx.e, runID, prefix); len(msgs) != 0 {
				t.Fatalf("legacy CmdSubmitPackages must not emit %s feed: %+v", prefix, msgs)
			}
		}
	})

	t.Run("session.start.Packages", func(t *testing.T) {
		const runID = "run-p7-legacy-start"
		env := newAutoMergeEnv(t, runID, nil)
		st, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
			return p7AnalystWrite{}
		})
		e, err := NewEngine(Config{Store: st, Runner: runner, MaxRounds: 3})
		if err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = e.Close()
			_ = st.Close()
		})
		roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
		bindings := p7BindingsForRoles(roles, env.wtPath)
		res, err := e.Submit(Command{
			ID: "start-" + runID, SessionID: "sess-" + runID, Kind: CmdSessionStart,
			Payload: mustJSON(StartSessionPayload{
				RunID: runID, Dir: env.repo, Cwd: env.wtPath, Repo: env.repo,
				DefaultRole: "analyst", GroupName: "p7-" + runID,
				WorkMerge: "manual", MergeConfig: "manual", MaxRounds: 3,
				FrozenRules: agent.FrozenRules{ID: "fr-" + runID, Merge: "work=manual,main=manual", Roles: roles},
				Bindings:    bindings,
				Packages: []agent.WorkPackage{
					{ID: "WP-START", Goal: "旧 start 包", Owns: []string{"src/start.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
				},
			}),
		})
		if err != nil || !res.Accepted {
			t.Fatalf("legacy session.start.Packages failed: res=%+v err=%v", res, err)
		}
		p7WaitPackages(t, e, runID, 1)
		p7WaitPackageStepStatus(t, e, runID, "WP-START", StepKindInitial, StepDone)
		rr := p7Run(e, runID)
		ps := rr.Packages["WP-START"]
		if ps == nil || ps.AutoReview || len(ps.ReviewShards) != 0 || ps.Status != PkgAwaitingReview {
			t.Fatalf("session.start.Packages package must keep legacy AutoReview=false/empty shards/AwaitingReview: %+v", ps)
		}
		for _, id := range rr.StepOrder {
			if s := rr.Steps[id]; s != nil && s.Kind == StepKindReview {
				t.Fatalf("legacy session.start.Packages must not get auto review steps: %+v", s)
			}
		}
		if evs := p7RunEvents(t, e, runID, "plan.dispatched"); len(evs) != 0 {
			t.Fatalf("legacy session.start.Packages must not emit plan.dispatched: %+v", evs)
		}
		if evs := p7RunEvents(t, e, runID, "plan.rejected"); len(evs) != 0 {
			t.Fatalf("legacy session.start.Packages must not emit plan.rejected: %+v", evs)
		}
		for _, prefix := range []string{"feed-system-plan-dispatched-", "feed-system-plan-rejected-"} {
			if msgs := p7FeedWithPrefix(t, e, runID, prefix); len(msgs) != 0 {
				t.Fatalf("legacy session.start.Packages must not emit %s feed: %+v", prefix, msgs)
			}
		}
	})
}

// p7PromptSession 为 buildPackagePrompt 单测构造带冻结角色/绑定/角色表的最小会话。
func p7PromptSession(roles []agent.FrozenRole) *SessionState {
	sess := &SessionState{
		ID: "sess-prompt", FrozenRules: agent.FrozenRules{ID: "fr-prompt", Roles: roles},
		Roles: map[string]agent.FrozenRole{}, Bindings: map[string]MemberBinding{},
	}
	for _, r := range roles {
		sess.Roles[string(r.Member)] = r
		sess.Bindings[string(r.Member)] = MemberBinding{MemberID: r.Member, AgentID: r.AgentID}
	}
	return sess
}

// TestP7PlanDispatchPackagePromptListsActualOutboxWhitelist 覆盖 M-4：prompt 的 outbox 白名单句与交付目标来自
// 真实 outboxOwnsFor（与 fillRoleStepSpec 同源），而不是硬编码 report.md；自定义 coder owns 只有 summary/notes 时
// 必须如实列出且不再要求写 report.md。
func TestP7PlanDispatchPackagePromptListsActualOutboxWhitelist(t *testing.T) {
	customRoles := []agent.FrozenRole{
		p7FrozenRole("coder", "coder.x", "workspace-write", "inst-x", []string{"outbox/summary.md", "outbox/notes.md"}),
		p7FrozenRole("reviewer", "reviewer.r", "read-only", "inst-r", []string{"outbox/review.json"}),
	}
	sess := p7PromptSession(customRoles)
	wp := agent.WorkPackage{ID: "WP-P", Goal: "提示词白名单", Owns: []string{"src/p.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.x"}
	prompt := buildPackagePrompt(sess, wp, "coder.x")
	for _, want := range []string{
		"执行成员 coder.x（角色 coder）",
		"把变更与验证摘要写到 .coagents/outbox/coder.x/summary.md",
		"角色 outbox 白名单仅允许：.coagents/outbox/coder.x/summary.md、.coagents/outbox/coder.x/notes.md；",
		"写到白名单外的 outbox 文件或其它成员目录会被拒绝",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("custom-owns prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, ".coagents/outbox/coder.x/report.md") {
		t.Fatalf("custom-owns prompt must not hardcode a report.md that is outside the real whitelist:\n%s", prompt)
	}

	base := p7BaseRoles([]string{"c1"}, []string{"r1"})
	sess2 := p7PromptSession(base)
	wp2 := agent.WorkPackage{ID: "WP-Q", Goal: "默认白名单", Owns: []string{"src/q.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"}
	prompt2 := buildPackagePrompt(sess2, wp2, "coder.c1")
	for _, want := range []string{
		"把变更与验证摘要写到 .coagents/outbox/coder.c1/report.md",
		"角色 outbox 白名单仅允许：.coagents/outbox/coder.c1/report.md；",
	} {
		if !strings.Contains(prompt2, want) {
			t.Fatalf("default coder prompt missing %q:\n%s", want, prompt2)
		}
	}
	if strings.Contains(prompt2, ".coagents/outbox/coder.c1/summary.md") {
		t.Fatalf("default coder prompt must not list outbox files outside the real whitelist:\n%s", prompt2)
	}
}

// TestP7PlanDispatchHandoffWriteFailureRejectsWithoutPackages 覆盖 M-2 handoff 写失败注入：
// 通过把 root handoff/spec.md 预占为非空目录使 writeAuthorityHandoff 失败（真实引擎/git/runner）。
// 必须 needs-human 真实原因、0 包 0 包步骤、不启动写者、无 plan.dispatched；plan.rejected 事件/feed 如实记录；
// root 可能已有 plan.json 残留（设计允许）但不被冒认。
func TestP7PlanDispatchHandoffWriteFailureRejectsWithoutPackages(t *testing.T) {
	const runID = "run-p7-handofffail"
	roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			startOnce.Do(func() { close(started) })
			<-release
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: p7TwoPackagePlan()}
		}
		return p7AnalystWrite{}
	})
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	<-started
	blockDir := filepath.Join(fx.e.st.RunDir(runID), "handoff", "spec.md")
	if err := os.MkdirAll(blockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blockDir, "blocker"), []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	close(release)
	step := p7WaitStepTerminal(t, fx.e, runID, fx.analystStepID)
	if step.Status != StepDone {
		t.Fatalf("analyst step should finish done even when handoff write is rejected: %+v", step)
	}
	waitCond(t, 30*time.Second, "handoff write failure leaves needs-human", func() bool {
		return p7Run(fx.e, runID).NeedsHuman
	})
	rr := p7Run(fx.e, runID)
	for _, want := range []string{"写入权威 handoff", "未派发任何工作包"} {
		if !strings.Contains(rr.Reason, want) {
			t.Fatalf("handoff failure reason missing %q: %q", want, rr.Reason)
		}
	}
	if rr.PlanRejectedReason != rr.Reason {
		t.Fatalf("handoff failure rejection should be plan-owned (entry was not needs-human): reason=%q planRejected=%q", rr.Reason, rr.PlanRejectedReason)
	}
	if len(rr.Packages) != 0 || len(rr.PackageOrder) != 0 {
		t.Fatalf("handoff failure must create zero packages: %v", rr.PackageOrder)
	}
	if len(rr.Steps) != 1 || len(rr.StepOrder) != 1 {
		t.Fatalf("handoff failure must create zero package steps: %v", rr.StepOrder)
	}
	if calls := runner.snapshotCalls(); len(calls) != 1 {
		t.Fatalf("handoff failure must not launch any writer; calls=%d", len(calls))
	}
	if fi, err := os.Stat(blockDir); err != nil || !fi.IsDir() {
		t.Fatalf("test setup expected occupied spec.md directory to remain: fi=%v err=%v", fi, err)
	}
	if evs := p7RunEvents(t, fx.e, runID, "plan.dispatched"); len(evs) != 0 {
		t.Fatalf("handoff failure must not emit plan.dispatched: %+v", evs)
	}
	if evs := p7RunEvents(t, fx.e, runID, "plan.rejected"); len(evs) != 1 || !strings.Contains(evs[0].Body, "写入权威 handoff") {
		t.Fatalf("handoff failure should emit one plan.rejected event with real cause: %+v", evs)
	}
	if msgs := p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-rejected-"); len(msgs) != 1 || !strings.Contains(msgs[0].Body, "写入权威 handoff") {
		t.Fatalf("handoff failure should emit one rejected system feed: %+v", msgs)
	}
	if msgs := p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-dispatched-"); len(msgs) != 0 {
		t.Fatalf("handoff failure must not emit dispatched feed: %+v", msgs)
	}
}

// TestP7PlanDispatchRegisterFailureRollsBackMemory 覆盖 M-2 register 失败回滚（白盒单测防御分支）：
// 构造 corder.c2 有冻结规则/绑定但缺 sess.Roles 的损坏会话，使 ValidatePlan 通过且第一包登记成功、第二包
// frozenMember 失败；断言内存新增（包/步骤/队列/seq）回滚、零包零新步、needs-human 真实原因、根 handoff 残留可接受。
func TestP7PlanDispatchRegisterFailureRollsBackMemory(t *testing.T) {
	const runID = "run-p7-regrollback"
	const sid = "sess-p7-regrollback"
	env := newP7PlanTestEnv(t, runID)
	e := p7NewRejectAuditEngine(t, runID)
	runDir := e.st.RunDir(runID)
	memberDir := filepath.Join(runDir, "handoff", "members", "analyst.analyst")
	if err := os.MkdirAll(memberDir, 0o700); err != nil {
		t.Fatal(err)
	}
	specBytes := []byte(p7SpecTwoAC)
	planBytes := []byte(p7PlanJSON(
		p7PkgSpec{ID: "WP-1", Goal: "回滚包 1", Owns: []string{"src/r1.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		p7PkgSpec{ID: "WP-2", Goal: "回滚包 2", Owns: []string{"src/r2.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}, Assignee: "coder.c2"},
	))
	specPath := filepath.Join(memberDir, "spec.md")
	planPath := filepath.Join(memberDir, "plan.json")
	if err := os.WriteFile(specPath, specBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planPath, planBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	sess := &SessionState{
		ID: sid, FrozenRules: agent.FrozenRules{ID: "fr-rollback", Roles: roles},
		Roles: map[string]agent.FrozenRole{}, Bindings: map[string]MemberBinding{},
		RulesDigest: "rules-p7-rollback",
	}
	for _, r := range roles {
		sess.Bindings[string(r.Member)] = MemberBinding{
			MemberID: r.Member, AgentID: r.AgentID, Driver: "fixture", Cwd: runDir, Worktree: runDir,
		}
		if r.Member == "coder.c2" {
			continue // 故意损坏：FrozenRules/Bindings 有 coder.c2，但 sess.Roles 缺它 → 第二包 register 必败
		}
		sess.Roles[string(r.Member)] = r
	}
	e.sessions = map[string]*SessionState{sid: sess}
	e.queue = []*queuedJob{{RunID: runID, StepID: "sentinel-queued", Seq: 7}}
	e.seq = 42
	const analystStepID = "step-p7-rollback-analyst"
	analystStep := &Step{
		StepSpec: StepSpec{ID: analystStepID, RunID: runID, SessionID: sid, MemberID: "analyst.analyst", RoleID: "analyst", ReadOnly: true},
		Status:   StepDone, WriteState: WriteNone,
		Artifacts: []ArtifactRecord{
			{Name: "spec.md", Path: specPath, SHA256: store.DigestBytes(specBytes), Size: int64(len(specBytes)), StepID: analystStepID},
			{Name: "plan.json", Path: planPath, SHA256: store.DigestBytes(planBytes), Size: int64(len(planBytes)), StepID: analystStepID},
		},
	}
	run := &RunState{
		ID: runID, SessionID: sid, State: "running", Repo: env.repo, BaseOID: env.base, Cwd: env.repo,
		HandoffDir: filepath.Join(runDir, "handoff"),
		Packages:   map[string]*PackageState{}, Steps: map[string]*Step{analystStepID: analystStep}, StepOrder: []string{analystStepID},
	}
	e.maybeDispatchPlanFromAnalystStep(run, analystStep)
	if !run.NeedsHuman {
		t.Fatal("register failure must set needs-human")
	}
	for _, want := range []string{"创建工作包失败", "已回滚", "不在冻结会话的组绑定与角色规则中"} {
		if !strings.Contains(run.Reason, want) {
			t.Fatalf("register failure reason missing %q: %q", want, run.Reason)
		}
	}
	if run.PlanRejectedReason != run.Reason {
		t.Fatalf("register failure rejection should own its reason: reason=%q planRejected=%q", run.Reason, run.PlanRejectedReason)
	}
	if len(run.Packages) != 0 || len(run.PackageOrder) != 0 {
		t.Fatalf("register failure must roll back all packages: %v", run.PackageOrder)
	}
	if len(run.Steps) != 1 || len(run.StepOrder) != 1 || run.StepOrder[0] != analystStepID {
		t.Fatalf("register failure must roll back all newly added steps: steps=%v", run.StepOrder)
	}
	if len(e.queue) != 1 || e.queue[0].StepID != "sentinel-queued" || e.seq != 42 {
		t.Fatalf("register failure must restore queue and seq: queue=%+v seq=%d", e.queue, e.seq)
	}
	// 设计允许：handoff 已写后 register 失败的 root 残留；内存已回滚、不得冒认成功。
	if got, err := os.ReadFile(filepath.Join(runDir, "handoff", "spec.md")); err != nil || !bytes.Equal(got, specBytes) {
		t.Fatalf("expected accepted root handoff residual after register failure: err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(runDir, "handoff", "plan.json")); err != nil || !bytes.Equal(got, planBytes) {
		t.Fatalf("expected accepted root plan residual after register failure: err=%v", err)
	}
	if evs := p7RunEvents(t, e, runID, "plan.dispatched"); len(evs) != 0 {
		t.Fatalf("register failure must not emit plan.dispatched: %+v", evs)
	}
	if evs := p7RunEvents(t, e, runID, "plan.rejected"); len(evs) != 1 || !strings.Contains(evs[0].Body, "创建工作包失败") {
		t.Fatalf("register failure should emit one plan.rejected event with real cause: %+v", evs)
	}
	if msgs := p7FeedWithPrefix(t, e, runID, "feed-system-plan-rejected-"); len(msgs) != 1 {
		t.Fatalf("register failure should emit one rejected feed: %+v", msgs)
	}
	// P7d：本次已创建的 member worktree/branch 在 register 失败后被清理；mission 分支保留（不由失败清理删除）。
	for _, member := range []string{"coder.c1", "coder.c2"} {
		if _, err := os.Stat(p7MemberWorktreePath(env, member)); !os.IsNotExist(err) {
			t.Fatalf("register failure must clean member %s worktree: stat err=%v", member, err)
		}
		branch := "coagents/" + runID + "/" + member
		if _, err := autoGit(env.repo, "show-ref", "--verify", "--hash", "refs/heads/"+branch); err == nil {
			t.Fatalf("register failure must clean newly created member branch %s", branch)
		}
	}
	if got := autoGitOK(t, env.repo, "rev-parse", "--verify", "refs/heads/coagents/"+runID+"/mission"); got != env.base {
		t.Fatalf("mission branch must remain at initial base %s after cleanup, got %s", env.base, got)
	}
}

func p7EligibilitySession(roles []agent.FrozenRole, bound map[string]bool) *SessionState {
	sess := &SessionState{
		ID: "sess-elig", FrozenRules: agent.FrozenRules{ID: "fr-elig", Roles: roles},
		Bindings: map[string]MemberBinding{}, Roles: map[string]agent.FrozenRole{},
	}
	for _, r := range roles {
		if bound[string(r.Member)] {
			sess.Bindings[string(r.Member)] = MemberBinding{MemberID: r.Member, AgentID: r.AgentID}
		}
	}
	return sess
}

func p7MemberCSV(ids []agent.MemberID) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, string(id))
	}
	return strings.Join(parts, ",")
}

// TestP7PlanDispatchEligibilityFiltersDisabledAndUnboundMembers 覆盖 M-3 的 coder/reviewer disabled/缺 binding：
// 仅 enabled、角色 ID 匹配、sandbox 合规且有冻结绑定的成员进入分配列表；缺失/停用/只读 coder 被排除；
// 启用 reviewer 非 read-only 直接报错。顺序按 FrozenRules.Roles 保序。
func TestP7PlanDispatchEligibilityFiltersDisabledAndUnboundMembers(t *testing.T) {
	all := func(roles []agent.FrozenRole) map[string]bool {
		m := make(map[string]bool, len(roles))
		for _, r := range roles {
			m[string(r.Member)] = true
		}
		return m
	}
	base := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
	t.Run("all bound and enabled", func(t *testing.T) {
		sess := p7EligibilitySession(base, all(base))
		coders, err := autoPlanCoderIDs(sess)
		if err != nil || p7MemberCSV(coders) != "coder.c1,coder.c2" {
			t.Fatalf("coder eligibility mismatch: ids=%v err=%v", coders, err)
		}
		reviewers, err := autoPlanReviewerIDs(sess)
		if err != nil || p7MemberCSV(reviewers) != "reviewer.r1,reviewer.r2" {
			t.Fatalf("reviewer eligibility mismatch: ids=%v err=%v", reviewers, err)
		}
	})
	t.Run("missing coder bindings reject empty coder list", func(t *testing.T) {
		sess := p7EligibilitySession(base, map[string]bool{"analyst.analyst": true, "reviewer.r1": true, "reviewer.r2": true})
		if ids, err := autoPlanCoderIDs(sess); err == nil || !strings.Contains(err.Error(), "coder") || len(ids) != 0 {
			t.Fatalf("unbound coders must reject with coder reason: ids=%v err=%v", ids, err)
		}
	})
	t.Run("missing reviewer bindings reject empty reviewer list", func(t *testing.T) {
		sess := p7EligibilitySession(base, map[string]bool{"analyst.analyst": true, "coder.c1": true, "coder.c2": true})
		if ids, err := autoPlanReviewerIDs(sess); err == nil || !strings.Contains(err.Error(), "reviewer") || len(ids) != 0 {
			t.Fatalf("unbound reviewers must reject with reviewer reason: ids=%v err=%v", ids, err)
		}
	})
	t.Run("disabled members are excluded", func(t *testing.T) {
		roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1", "r2"})
		for i := range roles {
			if roles[i].Member == "coder.c1" || roles[i].Member == "reviewer.r1" {
				roles[i].Disabled = true
			}
		}
		sess := p7EligibilitySession(roles, all(roles))
		coders, err := autoPlanCoderIDs(sess)
		if err != nil || p7MemberCSV(coders) != "coder.c2" {
			t.Fatalf("disabled/missing coder should leave only c2: ids=%v err=%v", coders, err)
		}
		reviewers, err := autoPlanReviewerIDs(sess)
		if err != nil || p7MemberCSV(reviewers) != "reviewer.r2" {
			t.Fatalf("disabled/missing reviewer should leave only r2: ids=%v err=%v", reviewers, err)
		}
	})
	t.Run("read-only coder is excluded and all read-only coders reject", func(t *testing.T) {
		roles := p7BaseRoles([]string{"c1", "c2"}, []string{"r1"})
		for i := range roles {
			if roles[i].Member == "coder.c1" {
				roles[i].Sandbox = "read-only"
			}
		}
		sess := p7EligibilitySession(roles, all(roles))
		coders, err := autoPlanCoderIDs(sess)
		if err != nil || p7MemberCSV(coders) != "coder.c2" {
			t.Fatalf("read-only coder.c1 should be excluded: ids=%v err=%v", coders, err)
		}
		for i := range roles {
			if roles[i].Member == "coder.c2" {
				roles[i].Sandbox = "read-only"
			}
		}
		onlyReadOnly := p7EligibilitySession(roles, all(roles))
		if ids, err := autoPlanCoderIDs(onlyReadOnly); err == nil || len(ids) != 0 {
			t.Fatalf("all read-only coders must reject: ids=%v err=%v", ids, err)
		}
	})
	t.Run("enabled non-read-only reviewer always rejects", func(t *testing.T) {
		roles := p7BaseRoles([]string{"c1"}, []string{"r1", "r2"})
		for i := range roles {
			if roles[i].Member == "reviewer.r1" {
				roles[i].Sandbox = "workspace-write"
			}
		}
		sess := p7EligibilitySession(roles, all(roles))
		if ids, err := autoPlanReviewerIDs(sess); err == nil || !strings.Contains(err.Error(), "read-only") ||
			!strings.Contains(err.Error(), "reviewer.r1") || !strings.Contains(err.Error(), "workspace-write") || len(ids) != 0 {
			t.Fatalf("non-read-only enabled reviewer must reject with real sandbox: ids=%v err=%v", ids, err)
		}
	})
}

func keysOfBytesMap(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestP7PlanDispatchReviewAllCreatesFullACShardPerReviewer 验证 P7f 可选冗余多审阅切片：
// plan.json 顶层 reviewAll=true 时，单个包为全部 2 个可用只读 reviewer 各建 1 个全量 AC 分片
// （WP-1-sh1→reviewer.r1、WP-1-sh2→reviewer.r2，RequiredAC 均为完整 AC-1/AC-2）；两片真实经自动派发、
// 串行审阅并全部由既有 gated gate 收齐后才 pass/pending；审计/feed 明示 reviewAll=true 与全部分片。
// 默认 reviewAll=false 的单分片轮转由既有 plan 测试继续覆盖。
func TestP7PlanDispatchReviewAllCreatesFullACShardPerReviewer(t *testing.T) {
	const runID = "run-p7-review-all"
	roles := p7BaseRoles([]string{"c1"}, []string{"r1", "r2"})
	spec := p7SpecTwoAC
	plan := p7PlanJSONReviewAll(true, p7PkgSpec{
		ID: "WP-1", Goal: "实现全部规则", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1", "AC-2"},
	})
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: spec, Plan: plan}
		}
		return p7AnalystWrite{}
	}, map[string]p7TestReviewCfg{
		"WP-1": {Files: []string{"src/a.txt"}, ACs: []string{"AC-1", "AC-2"}},
	})
	// 纯 builder 断言（不经 Projection 克隆）：多包×多 reviewer 的全量 AC、shard 顺序及每个 shard 独立
	// backing array；同时验证构造出的每个 shard 只读且 RequiredAC 不别名包 ACs 或兄弟 shard。
	probeRoles := make(map[string]agent.FrozenRole, len(roles))
	for _, r := range roles {
		probeRoles[string(r.Member)] = r
	}
	probeSess := &SessionState{Roles: probeRoles}
	probePkgs := []agent.WorkPackage{
		{ID: "WP-1", ACs: []string{"AC-1", "AC-2"}},
		{ID: "WP-2", ACs: []string{"AC-2"}},
	}
	probe := buildAutoReviewShards(probeSess, probePkgs, []agent.MemberID{"reviewer.r1", "reviewer.r2"}, true)
	if len(probe["WP-1"]) != 2 || len(probe["WP-2"]) != 2 ||
		probe["WP-1"][0].ShardID != "WP-1-sh1" || probe["WP-1"][1].Member != "reviewer.r2" ||
		probe["WP-2"][0].ShardID != "WP-2-sh1" || probe["WP-2"][1].ShardID != "WP-2-sh2" {
		t.Fatalf("pure builder multi-package order mismatch: WP-1=%+v WP-2=%+v", probe["WP-1"], probe["WP-2"])
	}
	if len(probe["WP-2"][1].RequiredAC) != 1 || probe["WP-2"][1].RequiredAC[0] != "AC-2" {
		t.Fatalf("pure builder WP-2 shard must carry WP-2 full ACs only: %+v", probe["WP-2"][1])
	}
	if &probe["WP-1"][0].RequiredAC[0] == &probe["WP-1"][1].RequiredAC[0] ||
		&probe["WP-1"][0].RequiredAC[0] == &probePkgs[0].ACs[0] {
		t.Fatalf("RequiredAC must not alias sibling shard or source package ACs: %+v", probe["WP-1"])
	}
	probe["WP-1"][0].RequiredAC[0] = "MUTATED"
	if probe["WP-1"][1].RequiredAC[0] != "AC-1" || probePkgs[0].ACs[0] != "AC-1" {
		t.Fatalf("mutating one shard RequiredAC must not change sibling/package ACs: sibling=%v source=%v", probe["WP-1"][1].RequiredAC, probePkgs[0].ACs)
	}
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	rr := p7WaitPackages(t, fx.e, runID, 1)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("reviewAll plan dispatch must not leave needs-human: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	waitCond(t, 60*time.Second, "WP-1 multi-reviewer pass registers manual pending", func() bool {
		cur := p7Run(fx.e, runID)
		ps := cur.Packages["WP-1"]
		return !cur.NeedsHuman && ps != nil && ps.Status == PkgPassed && ps.ReviewPassed &&
			ps.PendingDigest != "" && ps.PendingCandidateSHA != "" && ps.ApprovedSHA == ps.PendingCandidateSHA
	})
	rr = p7Run(fx.e, runID)
	pkg := rr.Packages["WP-1"]
	if pkg == nil || pkg.CodeVersion != 1 || pkg.ReworkRounds != 0 || len(pkg.ReviewShards) != 2 {
		t.Fatalf("reviewAll must create exactly two full-AC shards for two available reviewers: %+v", pkg)
	}
	wantMembers := []agent.MemberID{"reviewer.r1", "reviewer.r2"}
	if !reflect.DeepEqual(pkg.ReviewMembers, wantMembers) || pkg.ReviewMember != "reviewer.r2" {
		t.Fatalf("reviewAll gate pass must record every approving reviewer in ReviewMembers (shard order) while preserving last-shard ReviewMember: members=%v single=%q", pkg.ReviewMembers, pkg.ReviewMember)
	}
	rcard, rok := cardByKind(fx.e.Projection().Cards, CardKindReview)
	if !rok || rcard.Review == nil || rcard.Review.ReviewMember != "reviewer.r2" ||
		!reflect.DeepEqual(rcard.Review.ReviewMembers, []string{"reviewer.r1", "reviewer.r2"}) {
		t.Fatalf("review card must expose all approving ReviewMembers while preserving single ReviewMember: %+v", rcard.Review)
	}
	for i, sh := range pkg.ReviewShards {
		if sh.ShardID != fmt.Sprintf("WP-1-sh%d", i+1) || sh.Member != wantMembers[i] ||
			sh.RoleID != "reviewer" || sh.Sandbox != agent.SandboxPolicy("read-only") || sh.AllowReassign {
			t.Fatalf("reviewAll shard %d mismatch: %+v", i, sh)
		}
		if len(sh.RequiredAC) != 2 || sh.RequiredAC[0] != "AC-1" || sh.RequiredAC[1] != "AC-2" {
			t.Fatalf("reviewAll shard %s must require the package's full ACs, got %v", sh.ShardID, sh.RequiredAC)
		}
		if sh.RunID != "" || sh.Artifact != "" || sh.Base != "" || sh.RuleDigest != "" {
			t.Fatalf("reviewAll shard must keep gate-resolved fields empty: %+v", sh)
		}
	}
	// 修改 projection 返回副本不得影响权威状态（每个分片 RequiredAC 独立副本）。
	pkg.ReviewShards[0].RequiredAC[0] = "MUTATED"
	if got := p7Run(fx.e, runID).Packages["WP-1"].ReviewShards[0].RequiredAC[0]; got != "AC-1" {
		t.Fatalf("projection shard copy must be independent, state got %q", got)
	}
	reviews := p7cStepsOf(rr, "WP-1", StepKindReview)
	if len(reviews) != 2 {
		t.Fatalf("reviewAll must dispatch one review step per shard, got %d: %+v", len(reviews), reviews)
	}
	for i, rv := range reviews {
		if rv.ShardID != fmt.Sprintf("WP-1-sh%d", i+1) || rv.MemberID != wantMembers[i] ||
			rv.Status != StepDone || rv.Kind != StepKindReview || rv.ReviewRound != 1 || rv.RoleID != "reviewer" {
			t.Fatalf("reviewAll review step %d mismatch: %+v", i, rv)
		}
	}
	frags := p7cGateFragments(t, fx.e, runID, "WP-1", "r37-review-all")
	if len(frags) != 2 {
		t.Fatalf("gated pass must have collected both shard fragments, got %d: %+v", len(frags), frags)
	}
	seenFrag := map[string]agent.MemberID{}
	for _, f := range frags {
		if f.Source != "review" || f.ShardID == "" || f.Member == "" || len(f.Covered) != 2 {
			t.Fatalf("reviewAll fragment invalid: %+v", f)
		}
		seenFrag[f.ShardID] = f.Member
	}
	if seenFrag["WP-1-sh1"] != "reviewer.r1" || seenFrag["WP-1-sh2"] != "reviewer.r2" {
		t.Fatalf("reviewAll gate fragments must cover both distinct reviewers: %+v", seenFrag)
	}
	evs := p7RunEvents(t, fx.e, runID, "plan.dispatched")
	if len(evs) != 1 {
		t.Fatalf("reviewAll plan must emit exactly one plan.dispatched event, got %d", len(evs))
	}
	var data autoPlanDispatchedData
	if err := json.Unmarshal(evs[0].Data, &data); err != nil {
		t.Fatalf("decode plan.dispatched data: %v", err)
	}
	if strings.Join(data.Reviewers, ",") != "reviewer.r1,reviewer.r2" ||
		strings.Join(data.ShardIDs, ",") != "WP-1-sh1,WP-1-sh2" ||
		strings.Join(data.ReviewerMemberIDs, ",") != "reviewer.r1,reviewer.r2" {
		t.Fatalf("reviewAll audit must list every shard and reviewer in order: %+v", data)
	}
	feed := p7FeedWithPrefix(t, fx.e, runID, "feed-system-plan-dispatched-")
	if len(feed) != 1 {
		t.Fatalf("reviewAll must emit exactly one plan-dispatched feed, got %d", len(feed))
	}
	for _, want := range []string{"reviewAll=true", "全部 2 个可用 reviewer", "所有分片均须通过", "WP-1-sh1→reviewer.r1", "WP-1-sh2→reviewer.r2"} {
		if !strings.Contains(feed[0].Body, want) {
			t.Fatalf("reviewAll feed missing %q: %s", want, feed[0].Body)
		}
	}
}

// TestP7PlanDispatchReviewAllBlockerTriggersReworkAndReevaluatesShards 验证 reviewAll 多分片下的失败闭环：
// 首轮 sh1 真实 blocker fail 必须先触发自动 rework（不能因 sh2 尚缺结果/尚在排队而假 pass）；rework 写者提交
// 新候选后，第二轮必须重新派发并收齐两个分片（review-WP-1-v2-WP-1-sh1/sh2），两片均 pass 后才进入 pending；
// 全程无 needs-human，最终 ReworkRounds=1。该测也固化旧轮次排队分片不得污染新候选门禁的语义：Round39 起
// 新候选产生时旧轮 queued 分片直接 queued-cancel（不启动），防止它在 rework 后启动却带旧 ReviewRound 完成时
// 把当前轮误判 needs-human（E2E20 暴露的竞态；过期结果直接提交仍由 submitAutoShardReview fail-closed）。
func TestP7PlanDispatchReviewAllBlockerTriggersReworkAndReevaluatesShards(t *testing.T) {
	const runID = "run-p7-review-all-rework"
	roles := p7BaseRoles([]string{"c1"}, []string{"r1", "r2"})
	plan := p7PlanJSONReviewAll(true, p7PkgSpec{
		ID: "WP-1", Goal: "实现全部规则", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1", "AC-2"},
	})
	runner := p7DispatchRunner(func(call int, _ StepSpec) p7AnalystWrite {
		if call == 1 {
			return p7AnalystWrite{Spec: p7SpecTwoAC, Plan: plan}
		}
		return p7AnalystWrite{}
	}, map[string]p7TestReviewCfg{
		"WP-1": {Files: []string{"src/a.txt"}, ACs: []string{"AC-1", "AC-2"}, FailOnceShard: "WP-1-sh1"},
	})
	fx := startP7PlanDispatchFixture(t, runID, roles, runner)
	rr := p7WaitPackages(t, fx.e, runID, 1)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("reviewAll plan dispatch must not leave needs-human: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	// 45s 在综合定向并行负载下曾超时（正常 10-16s）；放宽到 90s 只避免负载误伤，断言语义不变。
	deadline := time.Now().Add(90 * time.Second)
	for {
		cur := p7Run(fx.e, runID)
		ps := cur.Packages["WP-1"]
		if !cur.NeedsHuman && ps != nil && ps.Status == PkgPassed && ps.ReviewPassed &&
			ps.PendingDigest != "" && ps.ReworkRounds == 1 {
			break
		}
		if time.Now().After(deadline) {
			for _, sid := range cur.StepOrder {
				if st := cur.Steps[sid]; st != nil {
					t.Logf("TIMEOUT step=%s kind=%s shard=%s round=%d status=%s reason=%q err=%q", st.ID, st.Kind, st.ShardID, st.ReviewRound, st.Status, st.Reason, st.Err)
				}
			}
			t.Fatalf("reviewAll first-round blocker did not reach second-round pending: runState=%s needsHuman=%v reason=%q pkg=%+v", cur.State, cur.NeedsHuman, cur.Reason, ps)
		}
		time.Sleep(200 * time.Millisecond)
	}
	rr = p7Run(fx.e, runID)
	if rr.NeedsHuman || rr.Reason != "" {
		t.Fatalf("reviewAll blocker→rework→second-round pass must not leave needs-human: needsHuman=%v reason=%q", rr.NeedsHuman, rr.Reason)
	}
	pkg := rr.Packages["WP-1"]
	if pkg == nil || pkg.ReworkRounds != 1 || pkg.CodeVersion != 2 || pkg.Status != PkgPassed ||
		!pkg.ReviewPassed || pkg.PendingDigest == "" || pkg.ApprovedSHA == "" || pkg.ReviewCandidateSHA != pkg.ApprovedSHA {
		t.Fatalf("reviewAll rework final package state mismatch: %+v", pkg)
	}
	if !reflect.DeepEqual(pkg.ReviewMembers, []agent.MemberID{"reviewer.r1", "reviewer.r2"}) || pkg.ReviewMember != "reviewer.r2" {
		t.Fatalf("rework second-round pass must expose both approving reviewers in ReviewMembers and keep last-shard ReviewMember: members=%v single=%q", pkg.ReviewMembers, pkg.ReviewMember)
	}
	reworkSteps := p7cStepsOf(rr, "WP-1", StepKindRework)
	if len(reworkSteps) != 1 || reworkSteps[0].Status != StepDone {
		t.Fatalf("reviewAll blocker must produce exactly one completed auto rework step: %+v", reworkSteps)
	}
	allReviews := p7cStepsOf(rr, "WP-1", StepKindReview)
	seenRoundShard := map[string]string{}
	var staleSh2 *Step
	for _, rv := range allReviews {
		seenRoundShard[fmt.Sprintf("v%d:%s", rv.ReviewRound, rv.ShardID)] = rv.Status
		if rv.ReviewRound == 1 && rv.ShardID == "WP-1-sh2" {
			staleSh2 = rr.Steps[rv.ID]
		}
	}
	// v1 sh1 真实失败并触发 rework；v1 sh2 在 sh1 完成时仍排队，未被准入。新候选产生后旧轮 queued 分片
	// 必须取消而不启动（否则它会在 rework 后审阅新 HEAD 却带旧 ReviewRound，完成时把当前轮误判 needs-human）。
	wantStatus := map[string]string{
		"v1:WP-1-sh1": StepDone,
		"v1:WP-1-sh2": StepCancelled,
		"v2:WP-1-sh1": StepDone,
		"v2:WP-1-sh2": StepDone,
	}
	for key, want := range wantStatus {
		if seenRoundShard[key] != want {
			t.Fatalf("reviewAll rework 旧轮 queued 分片应取消、新轮两分片应完成：%s=%q want=%q all=%v", key, seenRoundShard[key], want, seenRoundShard)
		}
	}
	if staleSh2 == nil {
		t.Fatal("应保留旧轮 v1 的 sh2 审阅步骤记录（queued-cancel）")
	}
	if staleSh2.WriteState != WriteNone || !staleSh2.CancelRequested || !staleSh2.StartedAt.IsZero() || staleSh2.ResultSessionID != "" ||
		!strings.Contains(staleSh2.Reason, "已被新候选轮次 v2 取代") || !strings.Contains(staleSh2.Reason, "在排队阶段取消，未启动执行") {
		t.Fatalf("旧轮 v1 sh2 必须是从未启动的 queued-cancel（无 Runner/无写/无会话），不能留下旧结果或替代第二轮重审：%+v", staleSh2)
	}
	msgs := readFeedProduction(t, fx.st, runID)
	cancelMsg := feedMessageByID(t, msgs, "feed-system-step-cancelled-"+staleSh2.ID)
	if cancelMsg.Kind != "system" || cancelMsg.Author != "system" || !strings.Contains(cancelMsg.Body, "旧候选审阅轮次 v1") || !strings.Contains(cancelMsg.Body, "在排队阶段取消，未启动执行") {
		t.Fatalf("旧轮 queued-cancel 应留下真实 system feed 说明：%+v", cancelMsg)
	}
	// 新候选第二轮必须完整由两个新分片重新审阅，旧轮结果不得计入。
	v2 := p7cStepsOf(rr, "WP-1", StepKindReview)
	round2 := 0
	for _, rv := range v2 {
		if rv.ReviewRound == 2 {
			round2++
		}
	}
	if round2 != 2 {
		t.Fatalf("second-round candidate must get two fresh shard reviews, got %d of %d reviews: %+v", round2, len(v2), v2)
	}
	frags := p7cGateFragments(t, fx.e, runID, "WP-1", "r37-review-all-rework")
	if len(frags) != 2 {
		t.Fatalf("final gated pass must collect exactly the second round's two shard fragments, got %d: %+v", len(frags), frags)
	}
	seenFrag := map[string]agent.MemberID{}
	for _, f := range frags {
		seenFrag[f.ShardID] = f.Member
	}
	if seenFrag["WP-1-sh1"] != "reviewer.r1" || seenFrag["WP-1-sh2"] != "reviewer.r2" {
		t.Fatalf("final second-round fragments must cover both reviewers: %+v", seenFrag)
	}
}
