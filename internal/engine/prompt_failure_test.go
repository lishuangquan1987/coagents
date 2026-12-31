package engine

import (
	"context"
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

// sealFailureForbiddenIntents 返回 prompt 封存失败时该步绝不应预留的 IntentID：新 run-scoped ID、
// 旧 bare ID 以及共享 ScopeDir 下的旧 salted ID（review-r98 M-1：只查旧 bare 会假通过）。
func sealFailureForbiddenIntents(e *Engine, runID, stepID string) []string {
	out := []string{runScopedScopeIntentID(e.scopeIntentNamespace, runID, stepID), "scope-" + stepID}
	if e.scopeIntentNamespace != "" {
		out = append(out, "scope-"+e.scopeIntentNamespace+"-"+stepID)
	}
	return out
}

// TestEngineSealPromptFailureDoesNotStartRunner 用 store.BeforeRename 钩子可靠注入 prompt 封存失败：
// Runner 不得启动（计数 0），步骤/包/run 如实 needs-human、不占写域墓碑，审计+feed.system 可查，重开一致。
func TestEngineSealPromptFailureDoesNotStartRunner(t *testing.T) {
	sealFailHook := func(substr string) func(string) error {
		return func(path string) error {
			if strings.Contains(filepath.ToSlash(path), "/prompts/") {
				return errors.New(substr)
			}
			return nil
		}
	}

	t.Run("initial_package_step", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-seal-fail-initial", nil)
		runner := &scriptedRunner{fn: func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			return StepResult{}, errors.New("seal 失败时 Runner 绝不能被调用")
		}}
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		root := e.Store().Root()
		st := e.Store()
		hookMsg := "injected initial prompt seal failure"
		st.SetHooks(store.Hooks{BeforeRename: sealFailHook(hookMsg)})

		res, err := e.Submit(Command{
			ID: "pkgs-seal-fail-initial", RunID: env.runID, Kind: CmdSubmitPackages,
			Payload: mustJSON(SubmitPackagesPayload{
				RunID: env.runID,
				Packages: []agent.WorkPackage{{
					ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1",
				}},
				Prompts: map[string]string{"WP-1": "seal 失败时不能启动的 prompt"},
			}),
		})
		st.SetHooks(store.Hooks{})
		if err != nil || !res.Accepted {
			t.Fatalf("packages.submit 应被受理并如实归约启动失败: res=%+v err=%v", res, err)
		}
		if calls := runner.snapshotCalls(); len(calls) != 0 {
			t.Fatalf("seal 失败时不得启动 Runner，实际调用 %d 次", len(calls))
		}
		proj := e.Projection()
		runProj := proj.Runs[env.runID]
		var stepID string
		for _, id := range runProj.StepOrder {
			if s := runProj.Steps[id]; s != nil && s.WorkPackageID == "WP-1" && s.Kind == StepKindInitial {
				stepID = s.ID
			}
		}
		if stepID == "" {
			t.Fatal("找不到被归约的初始步骤")
		}
		step := stepByID(proj, env.runID, stepID)
		if step.Status != StepNeedsHuman || step.Status == StepDone || step.Status == StepRunning {
			t.Fatalf("seal 失败步骤必须如实 needs-human（不得 running/done）: %+v", step)
		}
		if !strings.Contains(step.Err, "封存 step "+stepID+" 原始 prompt 失败") || !strings.Contains(step.Err, hookMsg) {
			t.Fatalf("步骤 Err 缺少包装后的真实 seal 失败原因: %q", step.Err)
		}
		if step.WriteState != WriteNone || step.Delivered || step.FinishedAt.IsZero() {
			t.Fatalf("未启动 Runner 的步骤状态字段不准确: %+v", step)
		}
		if !runProj.NeedsHuman || !strings.Contains(runProj.Reason, hookMsg) {
			t.Fatalf("run 必须标 needs-human 且保留原因: %+v", runProj)
		}
		pkg := pkgFromProj(proj, env.runID, "WP-1")
		if pkg.Status != PkgNeedsHuman || !strings.Contains(pkg.Reason, hookMsg) {
			t.Fatalf("包必须如实 needs-human 且保留原因: %+v", pkg)
		}

		// 不占用写域：scope 屏障与 store run 墓碑均不应有本步预留。
		// 不占用写域：既不能有本步应分配的 run-scoped 预留，也不能有旧 bare/salted 预留
		// （只查旧 bare 会在新 ID 方案下假通过，review-r98 M-1）。
		for _, intentID := range sealFailureForbiddenIntents(e, env.runID, stepID) {
			if ts, ok, terr := e.ScopeManager().Tombstone(intentID); terr != nil || ok {
				t.Fatalf("seal 失败不得占用写域预留 %q: ok=%v ts=%+v err=%v", intentID, ok, ts, terr)
			}
		}
		if meta, merr := st.LoadMeta(env.runID); merr == nil && len(meta.Tombstones) != 0 {
			t.Fatalf("seal 失败不得新增 run tombstone: %+v", meta.Tombstones)
		}
		if _, serr := os.Stat(filepath.Join(root, "runs", env.runID, "prompts", stepID+".txt")); !os.IsNotExist(serr) {
			t.Fatalf("seal 失败后不应存在 prompt 原件: %v", serr)
		}
		js, jerr := st.ReadEvents(env.runID)
		if jerr != nil {
			t.Fatalf("ReadEvents: %v", jerr)
		}
		sawFailed, sawSealed, sawStarted, sawCompleted := false, false, false, false
		for _, rec := range js.Records {
			if rec.StepID != stepID {
				continue
			}
			switch rec.Kind {
			case "step.failed":
				sawFailed = true
				if !strings.Contains(rec.Body, hookMsg) {
					t.Fatalf("step.failed 审计正文缺少真实原因: %q", rec.Body)
				}
				var data map[string]string
				if err := json.Unmarshal(rec.Data, &data); err != nil || data["stage"] != "seal-prompt" {
					t.Fatalf("step.failed 审计 Data 应标记 seal-prompt 阶段: %s err=%v", rec.Data, err)
				}
			case "prompt.sealed":
				sawSealed = true
			case "step.started":
				sawStarted = true
			case "step.completed":
				sawCompleted = true
			}
		}
		if !sawFailed || sawSealed || sawStarted || sawCompleted {
			t.Fatalf("seal 失败审计事件不符合预期: failed=%v sealed=%v started=%v completed=%v", sawFailed, sawSealed, sawStarted, sawCompleted)
		}
		msgs := readFeedProduction(t, st, env.runID)
		fm := feedMessageByID(t, msgs, "feed-system-step-needs-human-"+stepID)
		if fm.Author != AuthorSystem || fm.Kind != KindSystem {
			t.Fatalf("seal 失败通知必须作者 system: %+v", fm)
		}
		if !strings.Contains(fm.Body, "未能启动") || !strings.Contains(fm.Body, hookMsg) {
			t.Fatalf("seal 失败系统消息正文不准确: %q", fm.Body)
		}
		feedAssertRefFirst(t, fm, stepID)

		// 重开：钩子已随旧 Store 关闭消失；新 Engine 不得自动重跑，步骤/run/feed 状态一致。
		if err := e.Close(); err != nil {
			t.Fatalf("Close engine: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close store: %v", err)
		}
		st2, err := store.Open(root)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		defer st2.Close()
		reopenCalls := 0
		e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
			reopenCalls++
			return StepResult{}, errors.New("seal 失败后重开禁止自动重跑")
		})})
		if err != nil {
			t.Fatalf("reopen engine: %v", err)
		}
		defer e2.Close()
		time.Sleep(200 * time.Millisecond)
		if reopenCalls != 0 {
			t.Fatalf("seal 失败重开后不得调用 Runner，实际 %d 次", reopenCalls)
		}
		proj2 := e2.Projection()
		step2 := stepByID(proj2, env.runID, stepID)
		if step2.Status != StepNeedsHuman || !strings.Contains(step2.Err, hookMsg) {
			t.Fatalf("重开后 seal 失败步骤状态不一致: %+v", step2)
		}
		if !proj2.Runs[env.runID].NeedsHuman {
			t.Fatalf("重开后 run 应保持 needs-human: %+v", proj2.Runs[env.runID])
		}
		msgs2 := readFeedProduction(t, st2, env.runID)
		fm2 := feedMessageByID(t, msgs2, "feed-system-step-needs-human-"+stepID)
		if fm2.Body != fm.Body || fm2.Author != fm.Author || strings.Join(fm2.Refs, "|") != strings.Join(fm.Refs, "|") {
			t.Fatalf("重开后 seal 失败系统消息不一致:\n got=%+v\nwant=%+v", fm2, fm)
		}
	})

	t.Run("rework_step", func(t *testing.T) {
		env := newAutoMergeEnv(t, "run-seal-fail-rework", nil)
		writeRunner := autoNormalRunner()
		runner := &scriptedRunner{}
		runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			return writeRunner.Run(context.Background(), spec, emit)
		}
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		autoSubmitPackages(t, e, env.runID, nil,
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		)
		autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		root := e.Store().Root()
		st := e.Store()
		hookMsg := "injected rework prompt seal failure"
		st.SetHooks(store.Hooks{BeforeRename: sealFailHook(hookMsg)})

		res, err := e.Submit(Command{
			ID: "seal-fail-rework-review-1", RunID: env.runID, Kind: CmdSubmitReview,
			Payload: mustJSON(ReviewSubmitPayload{
				RunID: env.runID, PackageID: "WP-1", ReviewerMember: "reviewer.main",
				ReviewRaw: blockerReviewJSON("B-1"), CommitSHA: cand,
			}),
		})
		st.SetHooks(store.Hooks{})
		if err == nil || res.Accepted {
			t.Fatalf("打回步骤 prompt seal 失败时 review 命令必须返回失败: res=%+v err=%v", res, err)
		}
		if calls := runner.snapshotCalls(); len(calls) != 1 {
			t.Fatalf("仅初始写步骤可启动 Runner；打回 seal 失败后不得再调用，实际 %d 次", len(calls))
		}
		proj := e.Projection()
		runProj := proj.Runs[env.runID]
		var reworkStepID string
		for _, id := range runProj.StepOrder {
			if s := runProj.Steps[id]; s != nil && s.WorkPackageID == "WP-1" && s.Kind == StepKindRework {
				reworkStepID = s.ID
			}
		}
		if reworkStepID == "" {
			t.Fatal("打回步骤应已登记并如实归约，而不是缺失")
		}
		rw := stepByID(proj, env.runID, reworkStepID)
		if rw.Status != StepNeedsHuman {
			t.Fatalf("seal 失败的打回步骤必须 needs-human，不能停留在 queued/running/done: %+v", rw)
		}
		if !strings.Contains(rw.Err, hookMsg) {
			t.Fatalf("打回步骤 Err 缺少真实 seal 失败原因: %q", rw.Err)
		}
		pkg := pkgFromProj(proj, env.runID, "WP-1")
		if pkg.Status != PkgNeedsHuman || !strings.Contains(pkg.Reason, hookMsg) || pkg.PendingRework != nil {
			t.Fatalf("打回启动失败后包必须 needs-human 且不遗留 PendingRework: %+v", pkg)
		}
		if !runProj.NeedsHuman {
			t.Fatalf("打回启动失败后 run 必须 needs-human: %+v", runProj)
		}
		for _, intentID := range sealFailureForbiddenIntents(e, env.runID, reworkStepID) {
			if ts, ok, terr := e.ScopeManager().Tombstone(intentID); terr != nil || ok {
				t.Fatalf("打回 seal 失败不得占用新写域预留 %q: ok=%v ts=%+v err=%v", intentID, ok, ts, terr)
			}
		}
		if _, serr := os.Stat(filepath.Join(root, "runs", env.runID, "prompts", reworkStepID+".txt")); !os.IsNotExist(serr) {
			t.Fatalf("seal 失败后不应存在打回 prompt 原件: %v", serr)
		}
		js, jerr := st.ReadEvents(env.runID)
		if jerr != nil {
			t.Fatalf("ReadEvents: %v", jerr)
		}
		sawReworkFailed, sawReworkStarted := false, false
		for _, rec := range js.Records {
			if rec.StepID != reworkStepID {
				continue
			}
			if rec.Kind == "step.failed" && strings.Contains(rec.Body, hookMsg) {
				sawReworkFailed = true
			}
			if rec.Kind == "step.started" {
				sawReworkStarted = true
			}
		}
		if !sawReworkFailed || sawReworkStarted {
			t.Fatalf("打回 seal 失败审计不符合预期: failed=%v started=%v", sawReworkFailed, sawReworkStarted)
		}
		msgs := readFeedProduction(t, st, env.runID)
		feedMessageByIDPrefix(t, msgs, "feed-review-WP-1-r0-fail-")
		reworkFailed := feedMessageByID(t, msgs, "feed-system-step-needs-human-"+reworkStepID)
		if reworkFailed.Author != AuthorSystem || !strings.Contains(reworkFailed.Body, hookMsg) {
			t.Fatalf("打回启动失败系统消息不准确: %+v", reworkFailed)
		}
		var sawReworkDispatchNotice, sawReworkFailNotice bool
		for _, m := range msgs {
			if strings.HasPrefix(m.ID, "feed-system-rework-failed-WP-1-") {
				sawReworkFailNotice = true
			}
			if m.ID == "feed-system-rework-WP-1-r1-"+reworkStepID {
				sawReworkDispatchNotice = true
			}
			if strings.HasPrefix(m.ID, "feed-result-"+reworkStepID) {
				t.Fatalf("未启动的打回步骤不得有成员结果消息: %+v", m)
			}
		}
		if sawReworkDispatchNotice || !sawReworkFailNotice {
			t.Fatalf("打回未派发时不得写已派发通知，应写 rework-failed 系统消息: dispatch=%v failed=%v ids=%v", sawReworkDispatchNotice, sawReworkFailNotice, feedMessageIDs(msgs))
		}
	})
}
