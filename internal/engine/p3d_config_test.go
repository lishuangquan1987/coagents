package engine

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// TestNewEngineRejectsNilRunner 验证 Runner==nil 时 NewEngine/New 在打开 ScopeManager、启动 loop
// 之前就 fail-closed：不返回 Engine、不创建 scope 目录，同一 store 之后仍可用显式 NoopRunner 正常打开。
func TestNewEngineRejectsNilRunner(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	scopeDir := filepath.Join(st.Root(), "scope-barriers")

	cases := []struct {
		name string
		open func() (*Engine, error)
	}{
		{"NewEngine", func() (*Engine, error) { return NewEngine(Config{Store: st, Runner: nil}) }},
		{"New", func() (*Engine, error) { return New(st, nil) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, err := tc.open()
			if err == nil {
				if e != nil {
					_ = e.Close()
				}
				t.Fatal("Runner==nil 时必须返回错误，不得静默使用 NoopRunner")
			}
			if e != nil {
				t.Fatalf("失败时不应返回 Engine: %+v", e)
			}
			if !strings.Contains(err.Error(), "Runner") || !strings.Contains(err.Error(), "must not be nil") {
				t.Fatalf("错误应明确指向 Config.Runner 必填，实际 %v", err)
			}
			if _, statErr := os.Stat(scopeDir); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("Runner 校验必须先于打开 ScopeManager：%s 不应存在（stat err=%v）", scopeDir, statErr)
			}
		})
	}

	// 失败尝试不得损坏 store 或留下阻塞资源：显式 NoopRunner 仍能正常构造并 Close。
	explicit, err := New(st, NoopRunner{})
	if err != nil {
		t.Fatalf("显式 NoopRunner 应可正常打开同一 store: %v", err)
	}
	if explicit == nil {
		t.Fatal("显式 NoopRunner 应返回 Engine")
	}
	if err := explicit.Close(); err != nil {
		t.Fatalf("Close 显式 NoopRunner Engine: %v", err)
	}
	if _, statErr := os.Stat(scopeDir); statErr != nil {
		t.Fatalf("成功构造后 ScopeManager 应已创建 scope 目录: %v", statErr)
	}
}

func readPersistedRunP3d(t *testing.T, st *store.Store, runID string) RunState {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(st.RunDir(runID), "engine-state.json"))
	if err != nil {
		t.Fatalf("读取持久化 run %s: %v", runID, err)
	}
	var pr persistedRun
	if err := json.Unmarshal(b, &pr); err != nil || pr.Run == nil {
		t.Fatalf("解析持久化 run %s: err=%v", runID, err)
	}
	return *pr.Run
}

func countFeedIDP3d(msgs []Message, id string) int {
	n := 0
	for _, m := range msgs {
		if m.ID == id {
			n++
		}
	}
	return n
}

// TestDisableAutoResumeQueued 验证 DisableAutoResumeQueued=true 时重开不自动入队旧 queued 步骤：
// 步骤归为 interrupted/needs-human，原因与确定性 system feed 如实落盘；依赖随后发布、提交新命令
// 都不会启动旧步骤；再次重开保持状态且不重复追加 feed。默认 false 的既有行为由
// TestEngineHardeningQueuedStepSurvivesReopen 回归。
func TestDisableAutoResumeQueued(t *testing.T) {
	const (
		pkgID  = "DEP"
		waitID = "p3d-waiting"
		newID  = "p3d-new"
		feedID = "feed-system-step-interrupted-" + waitID
	)

	root := t.TempDir()
	st1, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	runner1 := &scriptedRunner{}
	e1, sid, runID := startTestEngine(t, st1, runner1)
	digest := e1.Projection().Sessions[sid].RulesDigest

	if _, err := e1.Submit(Command{
		ID: "p3d-packages", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID, QueueOnly: true,
			Packages: []agent.WorkPackage{{ID: pkgID, Goal: "dependency", Owns: []string{"internal/dep"}, Assignee: "coder.c1"}},
		}),
	}); err != nil {
		t.Fatalf("提交依赖包: %v", err)
	}
	if _, err := e1.Submit(Command{
		ID: "p3d-queued", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: waitID, MemberID: "coder.c2",
			Cwd: t.TempDir(), Owns: []string{"internal/waiting"}, Depends: []string{pkgID}, Prompt: "wait",
		}),
	}); err != nil {
		t.Fatalf("提交排队步骤: %v", err)
	}
	queued := stepByID(e1.Projection(), runID, waitID)
	if queued.Status != StepQueued || !strings.Contains(queued.Reason, pkgID) {
		t.Fatalf("前置：未发布依赖应让步骤保持 queued，实际 status=%s reason=%s", queued.Status, queued.Reason)
	}
	if calls := runner1.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("前置：依赖未发布的排队步骤不应启动，实际调用 %+v", calls)
	}
	if err := e1.Close(); err != nil {
		t.Fatalf("关闭 Engine 1: %v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("关闭 Store 1: %v", err)
	}

	// 以 DisableAutoResumeQueued=true 重开。
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("重开 store: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	runner2 := &scriptedRunner{}
	e2, err := NewEngine(Config{Store: st2, Runner: runner2, MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		_ = st2.Close()
		t.Fatalf("NewEngine(DisableAutoResumeQueued=true): %v", err)
	}
	t.Cleanup(func() { _ = e2.Close() })
	proj := e2.Projection()
	if proj.Sessions[sid].RulesDigest != digest {
		t.Fatalf("重开不得改变冻结规则摘要：want=%s got=%s", digest, proj.Sessions[sid].RulesDigest)
	}
	got := stepByID(proj, runID, waitID)
	if got.Status != StepInterrupted {
		t.Fatalf("旧 queued 步骤应归为 interrupted，实际 status=%s reason=%s", got.Status, got.Reason)
	}
	if !strings.Contains(got.Reason, "禁用自动恢复") || !strings.Contains(got.Reason, "queued") {
		t.Fatalf("步骤原因应如实说明禁用自动恢复/原 queued，实际 %q", got.Reason)
	}
	runProj := proj.Runs[runID]
	if !runProj.NeedsHuman || !strings.Contains(runProj.Reason, "禁用自动恢复") {
		t.Fatalf("run 应标 needs-human 并说明原因，实际 needsHuman=%v reason=%q", runProj.NeedsHuman, runProj.Reason)
	}
	if proj.State != "needs-human" || !proj.NeedsHuman || !strings.Contains(proj.Reason, "禁用自动恢复") {
		t.Fatalf("投影应反映 needs-human 与禁用自动恢复原因，实际 state=%q needsHuman=%v reason=%q", proj.State, proj.NeedsHuman, proj.Reason)
	}
	if len(runner2.snapshotCalls()) != 0 {
		t.Fatalf("重开不得自动启动旧 queued 步骤，Runner 调用 %+v", runner2.snapshotCalls())
	}
	claim := func(msgs []Message, when string) {
		t.Helper()
		msg := feedMessageByID(t, msgs, feedID)
		if msg.Author != AuthorSystem || msg.Kind != KindSystem {
			t.Fatalf("%s：中断说明应为 system 消息，实际 author=%q kind=%q", when, msg.Author, msg.Kind)
		}
		for _, want := range []string{waitID, "coder.c2", "initial", "queued", "不再自动恢复", "人工", "禁止自动重跑工具"} {
			if !strings.Contains(msg.Body, want) {
				t.Fatalf("%s：中断说明正文缺少 %q：%q", when, want, msg.Body)
			}
		}
		feedAssertRefFirst(t, msg, waitID)
	}
	msgs := readFeedProduction(t, st2, runID)
	claim(msgs, "首次禁用自动恢复重开")
	if n := countFeedIDP3d(msgs, feedID); n != 1 {
		t.Fatalf("首次重开应恰好 1 条旧 queued 中断说明，实际 %d（ids=%v）", n, feedMessageIDs(msgs))
	}

	// 持久化写回：engine-state.json 与 meta.json 都必须如实反映 interrupted/needs-human，而不是停在旧 queued。
	persisted := readPersistedRunP3d(t, st2, runID)
	persistedStep := persisted.Steps[waitID]
	if persistedStep == nil || persistedStep.Status != StepInterrupted {
		t.Fatalf("engine-state.json 的旧 queued 步骤应落盘为 interrupted: %+v", persistedStep)
	}
	if !persisted.NeedsHuman || !strings.Contains(persisted.Reason, "禁用自动恢复") {
		t.Fatalf("engine-state.json 的 run 应落盘 needs-human/原因: needsHuman=%v reason=%q", persisted.NeedsHuman, persisted.Reason)
	}
	meta, err := st2.LoadMeta(runID)
	if err != nil {
		t.Fatalf("LoadMeta: %v", err)
	}
	if meta.StepStates[waitID] != StepInterrupted || !meta.NeedsHuman {
		t.Fatalf("meta.json 应记录 step=interrupted、NeedsHuman=true，实际 step=%q needsHuman=%v", meta.StepStates[waitID], meta.NeedsHuman)
	}
	if meta.State != "needs-human" {
		t.Fatalf("meta.json run state 应为 needs-human，实际 %q", meta.State)
	}

	// 依赖随后发布（旧 queued 若仍在调度队列此时已可准入），旧步骤仍不得启动。
	submitReview(t, e2, runID, pkgID, "reviewer.main", "p3d-dep-pass", passReviewJSON())
	if _, err := e2.Submit(Command{
		ID: "p3d-dep-publish", RunID: runID, Kind: CmdPublishPackage,
		Payload: mustJSON(PublishPayload{RunID: runID, PackageID: pkgID, MergeCommit: "sha-DEP", Confirmed: true}),
	}); err != nil {
		t.Fatalf("发布依赖包: %v", err)
	}
	if calls := runner2.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("依赖发布后旧 queued 仍不得自动启动，实际调用 %+v", calls)
	}
	if got := stepByID(e2.Projection(), runID, waitID); got.Status != StepInterrupted {
		t.Fatalf("依赖发布后旧 queued 应仍为 interrupted，实际 status=%s", got.Status)
	}

	// 再提交一个无关的新步骤：只有新步骤运行，旧 queued 保持 interrupted。
	if _, err := e2.Submit(Command{
		ID: "p3d-new-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: newID, MemberID: "coder.c3",
			Cwd: t.TempDir(), Owns: []string{"internal/new"}, Prompt: "unrelated new work",
		}),
	}); err != nil {
		t.Fatalf("提交无关新步骤: %v", err)
	}
	waitCond(t, 5*time.Second, "无关新步骤运行完成", func() bool {
		return stepByID(e2.Projection(), runID, newID).Status == StepDone
	})
	calls := runner2.snapshotCalls()
	if len(calls) != 1 || calls[0].ID != newID {
		t.Fatalf("只应运行新提交步骤 %s，实际调用 %+v", newID, calls)
	}
	if got := stepByID(e2.Projection(), runID, waitID); got.Status != StepInterrupted {
		t.Fatalf("提交新命令后旧 queued 应仍为 interrupted，实际 status=%s", got.Status)
	}
	claim(readFeedProduction(t, st2, runID), "发布并运行新步骤后")

	if err := e2.Close(); err != nil {
		t.Fatalf("关闭 Engine 2: %v", err)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("关闭 Store 2: %v", err)
	}

	// 再次以 true 重开：持久化的 interrupted 状态保持，Runner 仍 0 次，feed 不重复追加。
	st3, err := store.Open(root)
	if err != nil {
		t.Fatalf("第二次重开 store: %v", err)
	}
	defer st3.Close()
	runner3 := &scriptedRunner{}
	e3, err := NewEngine(Config{Store: st3, Runner: runner3, MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("第二次 NewEngine(true): %v", err)
	}
	defer e3.Close()
	got = stepByID(e3.Projection(), runID, waitID)
	if got.Status != StepInterrupted || !strings.Contains(got.Reason, "禁用自动恢复") {
		t.Fatalf("再次重开应保持 interrupted 与原原因，实际 status=%s reason=%q", got.Status, got.Reason)
	}
	if len(runner3.snapshotCalls()) != 0 {
		t.Fatalf("再次重开不得自动启动旧步骤，实际调用 %+v", runner3.snapshotCalls())
	}
	finalMsgs := readFeedProduction(t, st3, runID)
	claim(finalMsgs, "再次重开")
	if n := countFeedIDP3d(finalMsgs, feedID); n != 1 {
		t.Fatalf("再次重开不得重复追加中断说明，实际 %d 条（ids=%v）", n, feedMessageIDs(finalMsgs))
	}
}
