package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// startR107MainAutoFixture 与 startP58Fixture 同构，但按 mainMode 冻结 work=auto,main=<mode>。
// 仅 Runner 为脚本化 fake；两包依赖链、auto plan/review/work merge 均走真实 Engine+git。
func startR107MainAutoFixture(t *testing.T, runID, plan string, script *p58VerdictScript, mainMode string, beforeStart ...func(*Engine)) *p58Fixture {
	t.Helper()
	env := newP7PlanTestEnv(t, runID)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	roles := p58Roles([]string{"c1"}, []string{"r1"})
	runner := newP58Runner(p7SpecTwoAC, plan, script)
	e, err := NewEngine(Config{Store: st, Runner: runner, MaxRounds: 3})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	for _, fn := range beforeStart {
		fn(e)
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
	mergeRaw := "work=auto,main=" + mainMode
	res, err := e.Submit(Command{
		ID: "start-" + runID, SessionID: sid, Kind: CmdSessionStart,
		Payload: mustJSON(StartSessionPayload{
			RunID: runID, Dir: env.repo, Cwd: env.initDir, Repo: env.repo,
			DefaultRole: "analyst", GroupName: "r107-" + runID,
			WorkMerge: "auto", MergeConfig: mergeRaw, MaxRounds: 3,
			FrozenRules: agent.FrozenRules{ID: "fr-" + runID, Merge: mergeRaw, Roles: roles},
			Bindings:    bindings, UserInput: "请产出 spec.md 与 plan.json 并启用自动终验", MemberID: "analyst.analyst",
		}),
	})
	if err != nil || !res.Accepted {
		_ = e.Close()
		_ = st.Close()
		t.Fatalf("start R107 fixture %s failed: res=%+v err=%v", runID, res, err)
	}
	return &p58Fixture{env: env, e: e, st: st, sid: sid, runID: runID}
}

func r107PlanWithTwoPackages(finalVerdict bool) string {
	return p58PlanJSON(finalVerdict,
		p7PkgSpec{ID: "WP-1", Goal: "实现 A 模块", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}},
		p7PkgSpec{ID: "WP-2", Goal: "实现 B 模块", Owns: []string{"src/b.txt"}, Depends: []string{"WP-1"}, ACs: []string{"AC-2"}},
	)
}

func r107PassScript() *p58VerdictScript {
	return &p58VerdictScript{fn: func(_ int, _ StepSpec) (string, bool) {
		return p58PassVerdict("AC-1", "AC-2"), true
	}}
}

func r107MainEvents(t *testing.T, st *store.Store, runID string) []store.EventRecord {
	t.Helper()
	js, err := st.ReadEvents(runID)
	if err != nil {
		t.Fatalf("ReadEvents(%s): %v", runID, err)
	}
	out := make([]store.EventRecord, 0)
	for _, rec := range js.Records {
		if rec.Kind == "merge" && strings.HasPrefix(rec.Body, "main merge ") {
			out = append(out, rec)
		}
	}
	return out
}

func r107MainHead(t *testing.T, repo string) string {
	t.Helper()
	return strings.TrimSpace(autoGitOK(t, repo, "rev-parse", "refs/heads/main"))
}

// r107PersistedRunFields 读取真实持久化的 engine-state.json run 对象（map 形式，保持红测在旧实现上可编译：
// 旧实现缺这些字段时断言自然失败，而不是靠新字段导致编译错误）。
func r107PersistedRunFields(t *testing.T, st *store.Store, runID string) map[string]any {
	t.Helper()
	path := filepath.Join(st.RunDir(runID), "engine-state.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read persisted run state %s: %v", path, err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("decode persisted run state %s: %v", path, err)
	}
	run, ok := root["run"].(map[string]any)
	if !ok {
		t.Fatalf("persisted run state %s 缺少 run 对象", path)
	}
	return run
}

func r107StringField(t *testing.T, fields map[string]any, key string) string {
	t.Helper()
	raw, ok := fields[key]
	if !ok {
		return ""
	}
	s, ok := raw.(string)
	if !ok {
		t.Fatalf("persisted run 字段 %s 不是字符串: %T", key, raw)
	}
	return s
}

// TestR107AutoMainMergeAfterFinalVerdictPass 覆盖 main=auto 生产闭环：真实 Engine/git 两包自动审阅发布
// → 权威终验 pass → 自动把 mission 合回工作区主分支（--no-ff、两父=原主 HEAD 与 mission HEAD、主 checkout
// 真实出现改动）→ 不自动 Finished、显式 run.finish 仍生效；终验 pass 后重复调度不得二次合并。
func TestR107AutoMainMergeAfterFinalVerdictPass(t *testing.T) {
	const runID = "run-r107-auto-main-pass"
	f := startR107MainAutoFixture(t, runID, r107PlanWithTwoPackages(true), r107PassScript(), "auto")
	waitCond(t, 90*time.Second, "r107 auto main pass/needs-human", func() bool {
		rr := p7Run(f.e, runID)
		return rr.FinalVerdictOverall == "pass" || rr.NeedsHuman
	})
	rr := p7Run(f.e, runID)
	if rr.NeedsHuman || rr.FinalVerdictOverall != "pass" || rr.FinalVerdictDigest == "" {
		t.Fatalf("main=auto 合法终验 pass 后不应 needs-human: needsHuman=%v reason=%q overall=%q", rr.NeedsHuman, rr.Reason, rr.FinalVerdictOverall)
	}
	mainHead := r107MainHead(t, f.env.repo)
	if mainHead == f.env.base {
		t.Fatalf("main=auto 且终验 pass 后主分支必须前进（仍为 base %s；main=auto 未接入或未执行）", f.env.base)
	}
	if mainHead == rr.BaseOID {
		t.Fatalf("主分支不得只停在 mission 创建基点 %s", rr.BaseOID)
	}
	state := r107PersistedRunFields(t, f.st, runID)
	if got := r107StringField(t, state, "mainTargetRef"); got != "refs/heads/main" {
		t.Fatalf("冻结主分支目标应记录为 refs/heads/main，实际 %q", got)
	}
	if got := r107StringField(t, state, "mainBaseHead"); got != f.env.base {
		t.Fatalf("冻结主分支原 HEAD 应记录 base %s，实际 %q", f.env.base, got)
	}
	if got := r107StringField(t, state, "mainDir"); !sameDirPath(got, f.env.repo) {
		t.Fatalf("主 checkout 目录应记录 %s，实际 %q", f.env.repo, got)
	}
	if got := r107StringField(t, state, "mainMergeStatus"); got != PublishMerged {
		t.Fatalf("mainMergeStatus 应为 %q，实际 %q", PublishMerged, got)
	}
	if got := r107StringField(t, state, "mainMergeSha"); got != mainHead {
		t.Fatalf("mainMergeSha 应为真实 main HEAD %s，实际 %q", mainHead, got)
	}
	if got := r107StringField(t, state, "mainMergeReason"); got != "" {
		t.Fatalf("成功 main 合并不应留失败原因，实际 %q", got)
	}
	parents := strings.Fields(autoGitOK(t, f.env.repo, "rev-list", "--parents", "-n", "1", mainHead))
	missionHead := strings.TrimSpace(autoGitOK(t, f.env.repo, "rev-parse", f.env.missionRef))
	if len(parents) != 3 || parents[1] != f.env.base {
		t.Fatalf("main 合并提交必须为 --no-ff 两父（原主 HEAD=%s + mission HEAD=%s），实际 rev-list=%v", f.env.base, missionHead, parents)
	}
	foundMission := false
	for _, p := range parents[1:] {
		if p == missionHead {
			foundMission = true
		}
	}
	if !foundMission {
		t.Fatalf("main 合并提交 %s 的第二父必须是 mission HEAD %s，实际 parents=%v", mainHead, missionHead, parents)
	}
	for _, rel := range []string{"src/a.txt", "src/b.txt"} {
		if _, err := os.Stat(filepath.Join(f.env.repo, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("主 checkout 未出现已合并文件 %s: %v", rel, err)
		}
	}
	if rr.Finished {
		t.Fatal("main=auto 合回成功也不得自动 Finished（显式 run.finish 语义不变）")
	}
	ev := r107MainEvents(t, f.st, runID)
	if len(ev) != 1 {
		t.Fatalf("应恰好一条 main merge 审计事件，实际 %d: %+v", len(ev), ev)
	}
	// 幂等：终验 pass 后重复调度/恢复探针不得再次合并或重复事件。
	f.e.scheduleAfterChange()
	time.Sleep(250 * time.Millisecond)
	if got := r107MainHead(t, f.env.repo); got != mainHead {
		t.Fatalf("重复调度后主分支不得再前进: got=%s want=%s", got, mainHead)
	}
	if got := len(r107MainEvents(t, f.st, runID)); got != 1 {
		t.Fatalf("重复调度不得重复写 main merge 事件: got=%d", got)
	}
	res, err := f.e.Submit(Command{
		ID: "finish-" + runID, RunID: runID, Kind: CmdFinishRun,
		Payload: mustJSON(FinishRunPayload{RunID: runID}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("main=auto 合回后显式 run.finish 应接受: res=%+v err=%v", res, err)
	}
	if final := p7Run(f.e, runID); !final.Finished {
		t.Fatalf("显式 run.finish 后应 Finished: %+v", final)
	}
}

// TestR107AutoMainMergeDirtyMainRefuses 覆盖 main=auto 的主工作目录保护：主 checkout 有未提交改动时绝不合并，
// 主 HEAD 不变、run 归约 needs-human、保留终验 pass 审计事实并写 main merge 审计事件。
func TestR107AutoMainMergeDirtyMainRefuses(t *testing.T) {
	const runID = "run-r107-auto-main-dirty"
	f := startR107MainAutoFixture(t, runID, r107PlanWithTwoPackages(true), r107PassScript(), "auto")
	autoWrite(t, f.env.repo, "dirty-main.txt", "user edit\n")
	waitCond(t, 90*time.Second, "r107 dirty main verdict/needs-human", func() bool {
		rr := p7Run(f.e, runID)
		return rr.FinalVerdictOverall == "pass" || rr.NeedsHuman
	})
	rr := p7Run(f.e, runID)
	if !rr.NeedsHuman || rr.FinalVerdictOverall != "pass" {
		t.Fatalf("主工作目录脏时 main=auto 必须 needs-human 且保留终验 pass 事实: needsHuman=%v overall=%q reason=%q", rr.NeedsHuman, rr.FinalVerdictOverall, rr.Reason)
	}
	if !strings.Contains(rr.Reason, "main=auto") && !strings.Contains(rr.Reason, "主工作目录存在未提交改动") {
		t.Fatalf("needs-human 原因须说明 main=auto 因主工作目录脏未合并，实际 %q", rr.Reason)
	}
	if got := r107MainHead(t, f.env.repo); got != f.env.base {
		t.Fatalf("主工作目录脏时不得合并，主 HEAD 应仍为 base %s，实际 %s", f.env.base, got)
	}
	if rr.Finished {
		t.Fatal("main 合并被拒时不得 Finished")
	}
	state := r107PersistedRunFields(t, f.st, runID)
	if got := r107StringField(t, state, "mainMergeStatus"); got != PublishRefused {
		t.Fatalf("主工作目录脏拒绝 mainMergeStatus 应为 %q，实际 %q", PublishRefused, got)
	}
	if got := r107StringField(t, state, "mainMergeSha"); got != "" {
		t.Fatalf("被拒时 mainMergeSha 必须为空，实际 %q", got)
	}
	if got := r107StringField(t, state, "mainMergeReason"); !strings.Contains(got, "主工作目录存在未提交改动") {
		t.Fatalf("mainMergeReason 应记录主工作目录脏原因，实际 %q", got)
	}
	ev := r107MainEvents(t, f.st, runID)
	if len(ev) != 1 || !strings.Contains(ev[0].Body, "refused") {
		t.Fatalf("主工作目录脏拒绝必须写一条 main merge refused 审计事件，实际 %+v", ev)
	}
	if _, err := os.Stat(filepath.Join(f.env.repo, "src", "b.txt")); err == nil {
		t.Fatal("主 checkout 不应出现未合并的 src/b.txt")
	}
}

// TestR107MainManualDefaultUntouched 回归 main=manual（默认）不变：终验 pass 后 main 分支绝不自动前进。
func TestR107MainManualDefaultUntouched(t *testing.T) {
	const runID = "run-r107-main-manual"
	f := startR107MainAutoFixture(t, runID, r107PlanWithTwoPackages(true), r107PassScript(), "manual")
	rr := p58WaitFinalVerdict(t, f, runID, "pass")
	if rr.NeedsHuman || rr.FinalVerdictOverall != "pass" {
		t.Fatalf("main=manual 终验 pass 不应 needs-human: needsHuman=%v overall=%q reason=%q", rr.NeedsHuman, rr.FinalVerdictOverall, rr.Reason)
	}
	if got := r107MainHead(t, f.env.repo); got != f.env.base {
		t.Fatalf("main=manual 下终验 pass 后主分支不得自动前进: got=%s want base=%s", got, f.env.base)
	}
	if ev := r107MainEvents(t, f.st, runID); len(ev) != 0 {
		t.Fatalf("main=manual 不应写 main merge 审计事件: %+v", ev)
	}
	if rr.Finished {
		t.Fatal("main=manual 下终验 pass 仍不得自动 Finished")
	}
	state := r107PersistedRunFields(t, f.st, runID)
	if got := r107StringField(t, state, "mainMergeStatus"); got != "" {
		t.Fatalf("main=manual 不得记录 mainMergeStatus，实际 %q", got)
	}
	if got := r107StringField(t, state, "mainTargetRef"); got != "refs/heads/main" {
		t.Fatalf("main=manual 也应记录目标分支审计快照，实际 %q", got)
	}
	if got := r107StringField(t, state, "mainBaseHead"); got != f.env.base {
		t.Fatalf("main=manual 也应记录原主 HEAD 审计快照，实际 %q", got)
	}
}

// TestR107AutoMainRequiresFinalVerdictOptIn 回归门禁：冻结 main=auto 但 plan 未声明 finalVerdict:true 时
// 无权威终验通过事实，绝不自动合回主分支。
func TestR107AutoMainRequiresFinalVerdictOptIn(t *testing.T) {
	const runID = "run-r107-main-no-verdict"
	f := startR107MainAutoFixture(t, runID, r107PlanWithTwoPackages(false), r107PassScript(), "auto")
	waitCond(t, 90*time.Second, "r107 packages published without final verdict", func() bool {
		rr := p7Run(f.e, runID)
		return rr.Packages["WP-1"] != nil && rr.Packages["WP-2"] != nil &&
			rr.Packages["WP-1"].Status == PkgPublished && rr.Packages["WP-2"].Status == PkgPublished
	})
	time.Sleep(250 * time.Millisecond)
	rr := p7Run(f.e, runID)
	if rr.NeedsHuman {
		t.Fatalf("未声明 finalVerdict 的 main=auto 不应因旧行为 needs-human: %q", rr.Reason)
	}
	if rr.FinalVerdictOverall != "" || rr.FinalVerdictStepID != "" {
		t.Fatalf("未 opt-in finalVerdict 不应创建/完成终验: overall=%q step=%q", rr.FinalVerdictOverall, rr.FinalVerdictStepID)
	}
	if got := r107MainHead(t, f.env.repo); got != f.env.base {
		t.Fatalf("没有终验逐 AC pass 时 main=auto 绝不得合回主分支: got=%s base=%s", got, f.env.base)
	}
	if ev := r107MainEvents(t, f.st, runID); len(ev) != 0 {
		t.Fatalf("没有终验 pass 不应写 main merge 事件: %+v", ev)
	}
	state := r107PersistedRunFields(t, f.st, runID)
	if got := r107StringField(t, state, "mainMergeStatus"); got != "" {
		t.Fatalf("没有终验 pass 时不得写 mainMergeStatus，实际 %q", got)
	}
}
