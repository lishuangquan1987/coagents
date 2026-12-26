package workbench_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/engine"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

const (
	p7eSpecTwoAC = "# 规格\n\n## 验收标准\n\n### AC-1 A 功能\n- src/a.txt 存在\n\n### AC-2 B 功能\n- src/b.txt 存在\n"

	p7eCoderMembers    = `[{"localId":"c1","agent":"dsh-a","model":"model-a"},{"localId":"c2","agent":"dsh-b","model":"model-b"}]`
	p7eReviewerMembers = `[{"localId":"r1","agent":"dsh-a","model":"model-a"},{"localId":"r2","agent":"dsh-b","model":"model-b"}]`
)

type p7ePlanPkg struct {
	ID       string   `json:"id"`
	Goal     string   `json:"goal"`
	Owns     []string `json:"owns"`
	Depends  []string `json:"depends"`
	AC       []string `json:"ac"`
	Assignee string   `json:"assignee"`
}

func p7ePlanJSON(pkgs ...p7ePlanPkg) string {
	for i := range pkgs {
		if pkgs[i].Owns == nil {
			pkgs[i].Owns = []string{}
		}
		if pkgs[i].Depends == nil {
			pkgs[i].Depends = []string{}
		}
		if pkgs[i].AC == nil {
			pkgs[i].AC = []string{}
		}
	}
	raw, err := json.Marshal(struct {
		Packages []p7ePlanPkg `json:"packages"`
	}{pkgs})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func p7eChainPlan() string {
	return p7ePlanJSON(
		p7ePlanPkg{ID: "WP-1", Goal: "实现 A 模块", Owns: []string{"src/a.txt"}, AC: []string{"AC-1"}, Assignee: "coder.c1"},
		p7ePlanPkg{ID: "WP-2", Goal: "实现 B 模块", Owns: []string{"src/b.txt"}, Depends: []string{"WP-1"}, AC: []string{"AC-2"}, Assignee: "coder.c2"},
	)
}

func p7eIndependentPlan() string {
	return p7ePlanJSON(
		p7ePlanPkg{ID: "WP-1", Goal: "独立 A", Owns: []string{"src/a.txt"}, AC: []string{"AC-1"}, Assignee: "coder.c1"},
		p7ePlanPkg{ID: "WP-2", Goal: "独立 B", Owns: []string{"src/b.txt"}, AC: []string{"AC-2"}, Assignee: "coder.c2"},
	)
}

func p7eSinglePlan() string {
	return p7ePlanJSON(p7ePlanPkg{
		ID: "WP-1", Goal: "单包协作", Owns: []string{"src/a.txt"}, AC: []string{"AC-1"}, Assignee: "coder.c1",
	})
}

type p7eReviewMode string

const (
	p7eReviewPass           p7eReviewMode = "pass"
	p7eReviewMissingMeta    p7eReviewMode = "missing-meta"
	p7eReviewEmptyToolchain p7eReviewMode = "empty-toolchain"
	p7eReviewFailRound1     p7eReviewMode = "fail-round1"
)

type p7eCall struct {
	Kind             string
	StepID           string
	MemberID         string
	WorkPackageID    string
	Cwd              string
	Worktree         string
	BackendSessionID string
	Round            int
	ReviewRound      int
	ShardID          string
}

// p7eRunner 是 workbench_test 本地 Fake engine.Runner：在真实 request spec 上写 outbox 工件/真实 git commit，
// 不调用真实 CLI/模型；按测试配置返回 pass、缺 reviewMeta、空 toolchain 或首轮 blocker。
type p7eRunner struct {
	mu        sync.Mutex
	specMD    string
	planJSON  string
	review    p7eReviewMode
	calls     []p7eCall
	analyst   int
	reviewers int
	writers   int
}

func p7eNewRunner(plan string, review p7eReviewMode) *p7eRunner {
	return &p7eRunner{specMD: p7eSpecTwoAC, planJSON: plan, review: review}
}

func (r *p7eRunner) snapshot() []p7eCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]p7eCall(nil), r.calls...)
}

func (r *p7eRunner) writerCallsFor(pkgID string) int {
	n := 0
	for _, c := range r.snapshot() {
		if c.WorkPackageID == pkgID && !strings.HasPrefix(c.Kind, "review") && c.Kind != string(engine.StepKindReview) {
			n++
		}
	}
	return n
}

func (r *p7eRunner) run(_ context.Context, spec engine.StepSpec, _ func(engine.StepEvent)) (engine.StepResult, error) {
	r.mu.Lock()
	r.calls = append(r.calls, p7eCall{
		Kind: string(spec.Kind), StepID: spec.ID, MemberID: string(spec.MemberID), WorkPackageID: spec.WorkPackageID,
		Cwd: spec.Cwd, Worktree: spec.Worktree, BackendSessionID: spec.BackendSessionID,
		Round: spec.Round, ReviewRound: spec.ReviewRound, ShardID: spec.ShardID,
	})
	r.mu.Unlock()
	sid := spec.BackendSessionID
	if sid == "" {
		sid = "backend-" + string(spec.MemberID)
	}
	if spec.WorkPackageID == "" && spec.ReadOnly {
		r.mu.Lock()
		r.analyst++
		r.mu.Unlock()
		if err := p7eWriteAnalystArtifacts(spec, r.specMD, r.planJSON); err != nil {
			return engine.StepResult{SessionID: sid, Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, nil
		}
		return engine.StepResult{SessionID: sid, Final: "analyst artifacts written", ExitCode: 0, Delivered: true, WriteState: engine.WriteNone}, nil
	}
	if spec.Kind == engine.StepKindReview {
		r.mu.Lock()
		r.reviewers++
		r.mu.Unlock()
		raw, err := p7eReviewJSON(r.review, spec)
		if err != nil {
			return engine.StepResult{SessionID: sid, Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, nil
		}
		dir := filepath.Join(spec.Cwd, ".coagents", "outbox", string(spec.MemberID))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return engine.StepResult{SessionID: sid, Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, nil
		}
		if err := os.WriteFile(filepath.Join(dir, "review.json"), []byte(raw), 0o644); err != nil {
			return engine.StepResult{SessionID: sid, Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, nil
		}
		return engine.StepResult{SessionID: sid, Final: "review written " + spec.ShardID, ExitCode: 0, Delivered: true, WriteState: engine.WriteNone}, nil
	}
	if spec.WorkPackageID != "" && !spec.ReadOnly {
		r.mu.Lock()
		r.writers++
		r.mu.Unlock()
		if err := p7eCommitWriter(spec); err != nil {
			return engine.StepResult{SessionID: sid, Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, nil
		}
		return engine.StepResult{SessionID: sid, Final: "done " + spec.WorkPackageID, ExitCode: 0, Delivered: true, WriteState: engine.WriteWritten}, nil
	}
	err := fmt.Errorf("p7e unexpected step kind=%s pkg=%s readOnly=%v", spec.Kind, spec.WorkPackageID, spec.ReadOnly)
	return engine.StepResult{SessionID: sid, Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, nil
}

func p7eWriteAnalystArtifacts(spec engine.StepSpec, specMD, planJSON string) error {
	dir := filepath.Join(spec.Cwd, ".coagents", "outbox", string(spec.MemberID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "spec.md"), []byte(specMD), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "plan.json"), []byte(planJSON), 0o644)
}

func p7eReviewTarget(pkgID string) (files, acs []string) {
	if pkgID == "WP-2" {
		return []string{"src/b.txt"}, []string{"AC-2"}
	}
	return []string{"src/a.txt"}, []string{"AC-1"}
}

func p7eReviewJSON(mode p7eReviewMode, spec engine.StepSpec) (string, error) {
	files, acs := p7eReviewTarget(spec.WorkPackageID)
	verdict := "pass"
	summary := "P7e 真实自动审阅通过 " + spec.WorkPackageID
	issues := []map[string]any{}
	if mode == p7eReviewFailRound1 && spec.ReviewRound <= 1 {
		verdict = "fail"
		summary = "首轮存在 blocker，需要修复"
		issues = []map[string]any{{
			"id": "B-1", "severity": "blocker", "file": files[0], "line": 1, "ac": acs[0],
			"title": "违反 " + acs[0], "detail": "实现不满足 " + acs[0], "suggestion": "修复实现并验证",
		}}
	}
	m := map[string]any{"verdict": verdict, "summary": summary, "issues": issues}
	switch mode {
	case p7eReviewMissingMeta:
		// 故意不写顶层 reviewMeta：合法 pass verdict 也不能成为通过证据。
	case p7eReviewEmptyToolchain:
		m["reviewMeta"] = map[string]any{"files": files, "coveredAcs": acs, "toolchain": "   "}
	default:
		m["reviewMeta"] = map[string]any{"files": files, "coveredAcs": acs, "toolchain": "go1.27.3"}
	}
	raw, err := json.Marshal(m)
	return string(raw), err
}

func p7eCommitWriter(spec engine.StepSpec) error {
	if len(spec.Owns) == 0 {
		return fmt.Errorf("p7e writer package %s has no owns", spec.WorkPackageID)
	}
	rel := strings.TrimPrefix(spec.Owns[0], "./")
	full := filepath.Join(spec.Cwd, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	content := fmt.Sprintf("package %s round %d kind %s step %s\n", spec.WorkPackageID, spec.Round, spec.Kind, spec.ID)
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		return err
	}
	if err := gitTry(spec.Cwd, "add", rel); err != nil {
		return err
	}
	if err := gitTry(spec.Cwd, "commit", "-m", fmt.Sprintf("p7e commit %s round %d", spec.WorkPackageID, spec.Round)); err != nil {
		return err
	}
	odir := filepath.Join(spec.Cwd, ".coagents", "outbox", string(spec.MemberID))
	if err := os.MkdirAll(odir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(odir, "report.md"), []byte(fmt.Sprintf("report %s round %d\n", spec.WorkPackageID, spec.Round)), 0o644)
}

type p7eFixture struct {
	t        *testing.T
	f        *fixture
	roleEnv  *p7RoleEnv
	backend  *workbench.Backend
	m3       *ui.M3Controller
	runner   *p7eRunner
	sid      string
	runID    string
	base     string
	mission  string
	analystM string
}

// p7eStart 经真实 Backend set-role-members 配置 c1/c2 与 r1/r2，真实 M3 OpenWorkspace+SubmitInput 启动首个
// analyst 输入；Engine 注入 p7eRunner，session.start 走默认规范 MissionRef（空）以真实建 mission 分支/worktree。
func p7eStart(t *testing.T, runner *p7eRunner) *p7eFixture {
	t.Helper()
	return p7eStartWithCoderMembers(t, runner, p7eCoderMembers)
}

// p7eStartWithCoderMembers 同 p7eStart，但允许测试只配置一个 coder 成员（同成员多包依赖链用）。
func p7eStartWithCoderMembers(t *testing.T, runner *p7eRunner, coderMembers string) *p7eFixture {
	t.Helper()
	e := newP7RoleEnv(t)
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, engine.RunnerFunc(runner.run))
	f.missionRef = ""
	base := p7eGitOut(t, f.repo, "rev-parse", "HEAD")
	b := p7NewBackend(t, e, f, workbench.WithGlobalDir(e.globalDir), workbench.WithMissionRef(""))
	if err := b.Submit(p7SetMembers("coder", "user", f.repo, coderMembers)); err != nil {
		t.Fatalf("真实 Backend set-role-members coder 失败: %v", err)
	}
	if err := b.Submit(p7SetMembers("reviewer", "user", f.repo, p7eReviewerMembers)); err != nil {
		t.Fatalf("真实 Backend set-role-members reviewer(r1/r2) 失败: %v", err)
	}
	m3 := ui.NewM3Controller(b)
	if err := m3.OpenWorkspace(f.repo); err != nil {
		t.Fatalf("M3Controller.OpenWorkspace: %v", err)
	}
	if err := m3.SubmitInput("P7e 真实 Backend 协作闭环：请分析并交付工作包"); err != nil {
		t.Fatalf("M3Controller.SubmitInput 首条输入冻结/启动失败: %v", err)
	}
	sid := b.Projection().ActiveSessionID
	if sid == "" {
		t.Fatalf("真实 Backend 启动后没有 ActiveSessionID: %+v", b.Projection())
	}
	if err := m3.SelectSession(sid); err != nil {
		t.Fatalf("M3Controller.SelectSession(%q): %v", sid, err)
	}
	runID, rr := p2CurrentRun(t, f, sid)
	if rr.SessionID != sid {
		t.Fatalf("当前 run SessionID=%q 与活动会话 %q 不一致", rr.SessionID, sid)
	}
	f.sessionID, f.runID = sid, runID
	return &p7eFixture{t: t, f: f, roleEnv: e, backend: b, m3: m3, runner: runner, sid: sid, runID: runID, base: base}
}

func (e *p7eFixture) run() engine.RunState {
	e.t.Helper()
	rr, ok := e.f.eng.Projection().Runs[e.runID]
	if !ok {
		e.t.Fatalf("Engine Projection 缺少 run %s", e.runID)
	}
	return rr
}

func p7eWaitRun(t *testing.T, e *p7eFixture, desc string, cond func(engine.RunState) bool) engine.RunState {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var last engine.RunState
	for time.Now().Before(deadline) {
		rr, ok := e.f.eng.Projection().Runs[e.runID]
		if ok {
			last = rr
			if cond(rr) {
				return rr
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待 %s 超时：needsHuman=%v reason=%q packages=%v", desc, last.NeedsHuman, last.Reason, last.PackageOrder)
	return engine.RunState{}
}

func p7eWaitPackages(t *testing.T, e *p7eFixture, n int) engine.RunState {
	t.Helper()
	return p7eWaitRun(t, e, fmt.Sprintf("packages=%d", n), func(rr engine.RunState) bool {
		return len(rr.Packages) == n
	})
}

func p7eWaitPkg(t *testing.T, e *p7eFixture, pkgID, want string) engine.PackageState {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var last engine.PackageState
	found := false
	for time.Now().Before(deadline) {
		rr, ok := e.f.eng.Projection().Runs[e.runID]
		if ok {
			if pkg := rr.Packages[pkgID]; pkg != nil {
				last, found = *pkg, true
				if pkg.Status == want {
					return *pkg
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !found {
		t.Fatalf("等待包 %s 进入 %s 超时：run 中没有该包", pkgID, want)
	}
	t.Fatalf("等待包 %s 进入 %s 超时（当前 status=%q reason=%q）", pkgID, want, last.Status, last.Reason)
	return engine.PackageState{}
}

func p7eWaitPending(t *testing.T, e *p7eFixture, pkgID string) engine.PackageState {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var last engine.PackageState
	for time.Now().Before(deadline) {
		rr, ok := e.f.eng.Projection().Runs[e.runID]
		if ok {
			if pkg := rr.Packages[pkgID]; pkg != nil {
				last = *pkg
				if pkg.Status == engine.PkgPassed && pkg.ReviewPassed && pkg.PendingDigest != "" {
					return last
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待包 %s auto-review pending 超时：status=%q reason=%q needsHuman=%v", pkgID, last.Status, last.Reason, e.run().NeedsHuman)
	return engine.PackageState{}
}

func p7eWaitStep(t *testing.T, e *p7eFixture, stepID, want string) engine.Step {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var last engine.Step
	for time.Now().Before(deadline) {
		if rr, ok := e.f.eng.Projection().Runs[e.runID]; ok {
			if s := rr.Steps[stepID]; s != nil {
				last = *s
				if s.Status == want {
					return *s
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待 step %s 进入 %s 超时：status=%q reason=%q", stepID, want, last.Status, last.Reason)
	return engine.Step{}
}

func p7eStepsOf(rr engine.RunState, pkgID, kind string) []engine.Step {
	out := make([]engine.Step, 0, 2)
	for _, id := range rr.StepOrder {
		s := rr.Steps[id]
		if s != nil && s.WorkPackageID == pkgID && s.Kind == kind {
			out = append(out, *s)
		}
	}
	return out
}

func p7eFindStep(rr engine.RunState, pkgID, kind string) *engine.Step {
	for _, id := range rr.StepOrder {
		if s := rr.Steps[id]; s != nil && s.WorkPackageID == pkgID && s.Kind == kind {
			return s
		}
	}
	return nil
}

func p7eMemberWorktreePath(e *p7eFixture, member string) string {
	return filepath.Join(e.f.repo, ".coagents", "worktrees", e.runID, member)
}

func p7eReadPending(t *testing.T, e *p7eFixture, pkgID string) (engine.PendingCandidate, bool) {
	t.Helper()
	path := filepath.Join(e.f.repo, ".coagents", "audit", e.runID, "pending-"+pkgID+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return engine.PendingCandidate{}, false
		}
		t.Fatalf("读取 pending 文件 %s: %v", path, err)
	}
	var pc engine.PendingCandidate
	if err := json.Unmarshal(raw, &pc); err != nil {
		t.Fatalf("解析 pending 文件 %s: %v", path, err)
	}
	return pc, true
}

func p7eFindMergeCard(v ui.M3View, pkgID string) (ui.CardView, bool) {
	for _, c := range v.Cards {
		if c.Kind == ui.CardKindMerge && c.Merge != nil && c.PackageID == pkgID {
			return c, true
		}
	}
	return ui.CardView{}, false
}

func p7eMergeCards(v ui.M3View) []ui.CardView {
	out := make([]ui.CardView, 0, 2)
	for _, c := range v.Cards {
		if c.Kind == ui.CardKindMerge && c.Merge != nil {
			out = append(out, c)
		}
	}
	return out
}

func p7eEnabledMergePkgIDs(v ui.M3View) []string {
	var out []string
	for _, c := range p7eMergeCards(v) {
		for _, a := range c.Actions {
			if a.Action == "merge" && a.Enabled {
				out = append(out, c.PackageID)
				break
			}
		}
	}
	return out
}

func p7eMergeAction(t *testing.T, card ui.CardView) ui.CardButton {
	t.Helper()
	for _, a := range card.Actions {
		if a.Action == "merge" {
			return a
		}
	}
	t.Fatalf("merge 卡 %s 缺少 merge 动作：%+v", card.ID, card.Actions)
	return ui.CardButton{}
}

func p7eAssertEnabledMergeCard(t *testing.T, card ui.CardView, pkg engine.PackageState, runID string) {
	t.Helper()
	if card.Kind != ui.CardKindMerge || card.PackageID != pkg.ID || card.RunID != runID || card.Merge == nil {
		t.Fatalf("merge 卡绑定不正确：%+v merge=%+v", card, card.Merge)
	}
	if !card.Merge.Pending || card.Merge.Published || card.Merge.ManualOnly || card.Merge.WorkMode != "manual" ||
		card.Merge.CandidateSHA != pkg.PendingCandidateSHA || card.Merge.ExpectedDigest != pkg.PendingDigest {
		t.Fatalf("enabled merge 卡字段与真实 pending 不一致：card=%+v pkg=%+v", card.Merge, pkg)
	}
	a := p7eMergeAction(t, card)
	if !a.Enabled || a.CommandKind != "package.merge" || !a.Dangerous || a.DisabledReason != "" {
		t.Fatalf("merge 卡应有 enabled/dangerous package.merge 动作：%+v", a)
	}
}

func p7eAssertPublishedCard(t *testing.T, card ui.CardView, pkg engine.PackageState) {
	t.Helper()
	if card.Merge == nil || !card.Merge.Published || card.Merge.MergeCommit != pkg.MergeCommit ||
		!card.Merge.Pending || card.Merge.CandidateSHA != pkg.PendingCandidateSHA || card.Merge.ExpectedDigest != pkg.PendingDigest {
		t.Fatalf("published merge 卡字段不正确：card=%+v pkg=%+v", card.Merge, pkg)
	}
	for _, a := range card.Actions {
		if a.Action == "merge" && a.Enabled {
			t.Fatalf("published 包不得再有 enabled merge 动作：%+v", a)
		}
	}
}

// p7eMergeViaM3 经 M3Controller.CardAction(merge)（只建确认）→真实 ConfirmCardAction（经 Backend/Engine 发
// package.merge）执行一次真实合并；断言确认快照、published 状态与只读卡，不直接调用 Engine 合并命令。
func p7eMergeViaM3(t *testing.T, e *p7eFixture, pkgID string) (engine.PackageState, string) {
	t.Helper()
	before := p7eWaitPending(t, e, pkgID)
	card, ok := p7eFindMergeCard(e.m3.View(), pkgID)
	if !ok {
		t.Fatalf("M3 View 缺少包 %s 的 merge 卡：%+v", pkgID, e.m3.View().Cards)
	}
	p7eAssertEnabledMergeCard(t, card, before, e.runID)
	action := p7eMergeAction(t, card)
	e.m3.CardAction(card.ID, action.Action)
	conf := e.m3.View().CardConfirm
	if conf == nil || conf.Action != "merge" || conf.CommandKind != "package.merge" ||
		conf.RunID != e.runID || conf.PackageID != pkgID ||
		conf.CandidateSHA != before.PendingCandidateSHA || conf.ExpectedDigest != before.PendingDigest ||
		!conf.NeedReason || conf.NeedReviewedDiff || conf.ReviewedDiff {
		t.Fatalf("merge 危险确认快照不符合契约：%+v", conf)
	}
	if got := p7eWaitPkg(t, e, pkgID, engine.PkgPassed); got.MergeCommit != "" {
		t.Fatalf("首次 CardAction(merge) 只建确认，不得已经合并：%+v", got)
	}
	e.m3.SetConfirmReason("P7e 已核对精确候选与待验收摘要，确认合并")
	if !e.m3.ConfirmCardAction(card.ID, "merge") {
		t.Fatalf("M3 确认真实 package.merge 失败：notice=%q cardConfirm=%+v", e.m3.View().Notice, e.m3.View().CardConfirm)
	}
	published := p7eWaitPkg(t, e, pkgID, engine.PkgPublished)
	if published.MergeCommit == "" || !published.ReviewPassed || !published.AutoReview {
		t.Fatalf("真实 package.merge 后包状态不正确：%+v", published)
	}
	if v := e.m3.View(); v.CardConfirm != nil || v.Notice != "" {
		t.Fatalf("merge 成功后应清确认/Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
	}
	pubCard, ok := p7eFindMergeCard(e.m3.View(), pkgID)
	if !ok {
		t.Fatalf("merge 成功后 M3 View 缺少只读 published merge 卡：%+v", e.m3.View().Cards)
	}
	p7eAssertPublishedCard(t, pubCard, published)
	return published, published.MergeCommit
}

func p7eCommitContent(rr engine.RunState, pkgID, kind string) string {
	for _, id := range rr.StepOrder {
		s := rr.Steps[id]
		if s != nil && s.WorkPackageID == pkgID && s.Kind == kind {
			return fmt.Sprintf("package %s round %d kind %s step %s\n", pkgID, s.Round, s.Kind, s.ID)
		}
	}
	return ""
}

func p7eAssertMainUntouched(t *testing.T, e *p7eFixture) {
	t.Helper()
	if got := p7eGitOut(t, e.f.repo, "rev-parse", "HEAD"); got != e.base {
		t.Fatalf("main HEAD 应保持初始 base %s，实际 %s", e.base, got)
	}
	if got := p7eGitOut(t, e.f.repo, "symbolic-ref", "-q", "HEAD"); got != "refs/heads/main" {
		t.Fatalf("main 工作树分支应保持 refs/heads/main，实际 %q", got)
	}
	if got := p7eGitOut(t, e.f.repo, "status", "--porcelain"); got != "" {
		t.Fatalf("main 工作树应保持干净，实际 %q", got)
	}
	for _, rel := range []string{"src/a.txt", "src/b.txt"} {
		if _, err := os.Stat(filepath.Join(e.f.repo, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("真实 merge 不得把 %s 写进 main 工作树：err=%v", rel, err)
		}
	}
}

// p7eGitOut 仅用于 P7e 测试的只读 Git 查询：本机 Windows 高负载下 git.exe 偶发把 R6016(runtime) /
// "not enough space for thread data" 噪声混入本应成功的输出；对这类已登记环境噪声做有限重试，不改断言，
// 也不吞真实非零退出/错误输出。写操作（runner 的 add/commit）仍用 gitTry，不经此 helper。
func p7eGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	base := []string{
		"--literal-pathspecs", "-C", dir,
		"-c", "core.hooksPath=" + filepath.Join(os.TempDir(), "coagents-p7e-no-hooks"),
		"-c", "core.autocrlf=false", "-c", "gc.auto=0", "-c", "commit.gpgSign=false",
		"-c", "user.name=p7e-test", "-c", "user.email=p7e-test@local",
	}
	var lastOut string
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		cmd := exec.Command("git", append(base, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		s := strings.TrimSpace(string(out))
		noisy := strings.Contains(s, "R6016") || strings.Contains(s, "not enough space for thread data")
		if err == nil && !noisy {
			return s
		}
		lastOut, lastErr = s, err
		if !noisy {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("p7eGitOut git %v 失败（重试后仍失败）: err=%v out=%s", args, lastErr, lastOut)
	return ""
}
