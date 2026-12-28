package workbench_test

import (
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"coagents/internal/engine"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

func p52WorkMergeEnv(t *testing.T) (*fixture, *workbench.Backend, *atomic.Int64) {
	t.Helper()
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	b := p2Backend(t, f,
		workbench.WithGlobalDir(t.TempDir()),
		workbench.WithWorkspaces(f.repo),
		workbench.WithMissionRef("refs/heads/main"),
	)
	return f, b, hits
}

func p52OpenWorkMergeDraft(t *testing.T, f *fixture, b *workbench.Backend) {
	t.Helper()
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
}

func p52WaitInitialDone(t *testing.T, f *fixture, sessionID string) {
	t.Helper()
	runID, run := p2CurrentRun(t, f, sessionID)
	step := p2StepByKind(t, run, engine.StepKindInitial)
	p2WaitStep(t, f, runID, step.ID, engine.StepDone)
}

// TestP52WorkMergeDraftSetAndValidation 覆盖 open-workspace 草稿默认 manual、set-work-merge auto→
// projection auto（Engine/Runner/Run 零变化）、manual、空归一 manual、非法矩阵逐案错误含两短语且
// 不改草稿/投影/Engine/Runner，以及 closed/ghost 目标拒绝零副作用。
func TestP52WorkMergeDraftSetAndValidation(t *testing.T) {
	f, b, hits := p52WorkMergeEnv(t)
	p52OpenWorkMergeDraft(t, f, b)
	p0 := b.Projection()
	d := p2FindSession(t, p0, "ws-1")
	if d.WorkMerge != "manual" || d.Frozen || d.Closed || d.Run != nil || d.DefaultRole != "analyst" {
		t.Fatalf("open-workspace 草稿项目应为 manual/未冻结/无 Run：%+v", d)
	}
	epBefore := f.eng.Projection()
	runsBefore := len(epBefore.Runs)
	hitsBefore := hits.Load()

	if err := b.Submit(ui.Command{Kind: "set-work-merge", WorkMerge: "auto"}); err != nil {
		t.Fatalf("set-work-merge auto: %v", err)
	}
	d = p2FindSession(t, b.Projection(), "ws-1")
	if d.WorkMerge != "auto" || d.Frozen || d.Run != nil || d.DefaultRole != "analyst" {
		t.Fatalf("set-work-merge auto 后草稿应仅改 WorkMerge=auto：%+v", d)
	}
	if got := f.eng.Projection(); !reflect.DeepEqual(epBefore, got) {
		t.Fatalf("set-work-merge 不得改 Engine 投影：before=%+v after=%+v", epBefore, got)
	}
	if got := hits.Load(); got != hitsBefore {
		t.Fatalf("set-work-merge 不得调用 Runner：before=%d after=%d", hitsBefore, got)
	}
	if len(f.eng.Projection().Runs) != runsBefore {
		t.Fatalf("set-work-merge 不得创建 run：before=%d after=%d", runsBefore, len(f.eng.Projection().Runs))
	}

	if err := b.Submit(ui.Command{Kind: "set-work-merge", WorkMerge: "manual"}); err != nil {
		t.Fatalf("set-work-merge manual: %v", err)
	}
	if got := p2FindSession(t, b.Projection(), "ws-1").WorkMerge; got != "manual" {
		t.Fatalf("set-work-merge manual 后应为 manual，实际 %q", got)
	}
	// 空串按草稿归一为 manual（与 Backend normalize 契约一致）。
	if err := b.Submit(ui.Command{Kind: "set-work-merge", WorkMerge: "auto"}); err != nil {
		t.Fatalf("set-work-merge auto 第二次: %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "set-work-merge", WorkMerge: ""}); err != nil {
		t.Fatalf("set-work-merge 空串归一 manual: %v", err)
	}
	if got := p2FindSession(t, b.Projection(), "ws-1").WorkMerge; got != "manual" {
		t.Fatalf("set-work-merge 空串应归一 manual，实际 %q", got)
	}
	if err := b.Submit(ui.Command{Kind: "set-work-merge", WorkMerge: "auto"}); err != nil {
		t.Fatalf("非法矩阵前置 set-work-merge auto: %v", err)
	}

	invalid := []string{"bogus", "AUTO", " auto", "manual ", "auto,main=manual", "auto\n", "main"}
	for _, raw := range invalid {
		beforeProj := b.Projection()
		beforeEngine := f.eng.Projection()
		beforeHits := hits.Load()
		err := b.Submit(ui.Command{Kind: "set-work-merge", WorkMerge: raw})
		if err == nil || !strings.Contains(err.Error(), "非法 work 合并模式") ||
			!strings.Contains(err.Error(), "auto 或 manual") {
			t.Fatalf("set-work-merge %q 应被明确拒绝并说明可选值：%v", raw, err)
		}
		if got := b.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("非法 set-work-merge %q 不得改草稿/投影：before=%+v after=%+v", raw, beforeProj, got)
		}
		if got := f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
			t.Fatalf("非法 set-work-merge %q 不得改 Engine：before=%+v after=%+v", raw, beforeEngine, got)
		}
		if got := hits.Load(); got != beforeHits {
			t.Fatalf("非法 set-work-merge %q 不得调用 Runner：before=%d after=%d", raw, beforeHits, got)
		}
		if got := p2FindSession(t, b.Projection(), "ws-1").WorkMerge; got != "auto" {
			t.Fatalf("非法 set-work-merge %q 后既有 auto 必须保留，实际 %q", raw, got)
		}
	}
	if got := f.eng.Projection(); !reflect.DeepEqual(epBefore, got) {
		t.Fatalf("全部草稿 set-work-merge 尝试后 Engine 仍应零变化：before=%+v after=%+v", epBefore, got)
	}
	if got := hits.Load(); got != hitsBefore {
		t.Fatalf("全部草稿 set-work-merge 尝试后 Runner 仍应零调用：before=%d after=%d", hitsBefore, got)
	}

	// closed 草稿：拒绝且不改任何状态。
	if err := b.Submit(ui.Command{Kind: "close-draft", SessionID: "ws-1"}); err != nil {
		t.Fatalf("close-draft ws-1: %v", err)
	}
	beforeClosed := b.Projection()
	beforeEngine := f.eng.Projection()
	if err := b.Submit(ui.Command{Kind: "set-work-merge", WorkMerge: "manual"}); err == nil ||
		!strings.Contains(err.Error(), "已关闭") || !strings.Contains(err.Error(), "不能修改") {
		t.Fatalf("已关闭草稿 set-work-merge 应拒绝并说明已关闭/不能修改：%v", err)
	}
	if got := b.Projection(); !reflect.DeepEqual(beforeClosed, got) {
		t.Fatalf("closed 草稿被拒不得改投影：before=%+v after=%+v", beforeClosed, got)
	}
	if got := f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
		t.Fatalf("closed 草稿被拒不得改 Engine：before=%+v after=%+v", beforeEngine, got)
	}

	// 不存在草稿目标：拒绝且不改任何状态。
	if err := b.Submit(ui.Command{Kind: "set-work-merge", SessionID: "ghost", WorkMerge: "auto"}); err == nil ||
		!strings.Contains(err.Error(), "不存在") {
		t.Fatalf("不存在草稿 set-work-merge 应拒绝并说明不存在：%v", err)
	}
	if got := b.Projection(); !reflect.DeepEqual(beforeClosed, got) {
		t.Fatalf("不存在草稿被拒不得改投影：before=%+v after=%+v", beforeClosed, got)
	}
	if got := f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
		t.Fatalf("不存在草稿被拒不得改 Engine：before=%+v after=%+v", beforeEngine, got)
	}
	if got := hits.Load(); got != hitsBefore {
		t.Fatalf("closed/不存在拒绝均不得调用 Runner：before=%d after=%d", hitsBefore, got)
	}
}

// TestP52WorkMergeNewSessionResetsManualAndInheritsSelection 覆盖活动草稿 auto 后、活动冻结会话 auto
// 后 new-session 均创建 manual 新草稿且 role/model/driver 旧继承保持；open-workspace 新草稿仍 manual。
func TestP52WorkMergeNewSessionResetsManualAndInheritsSelection(t *testing.T) {
	t.Run("from active draft auto", func(t *testing.T) {
		f, b, hits := p52WorkMergeEnv(t)
		p52OpenWorkMergeDraft(t, f, b)
		for _, cmd := range []ui.Command{
			{Kind: "set-default-role", Role: "coder"},
			{Kind: "set-model", Model: "model-inherit"},
			{Kind: "set-driver", DriverID: "drv-inherit"},
			{Kind: "set-work-merge", WorkMerge: "auto"},
		} {
			if err := b.Submit(cmd); err != nil {
				t.Fatalf("draft auto 前置 Submit(%+v): %v", cmd, err)
			}
		}
		p1 := b.Projection()
		if d1 := p2FindSession(t, p1, "ws-1"); d1.WorkMerge != "auto" || d1.DefaultRole != "coder" ||
			d1.Model != "model-inherit" || d1.DriverID != "drv-inherit" {
			t.Fatalf("new-session 前 ws-1 应 auto/coder/model-inherit/drv-inherit：%+v", d1)
		}
		epBefore := f.eng.Projection()
		hitsBefore := hits.Load()
		if err := b.Submit(ui.Command{Kind: "new-session"}); err != nil {
			t.Fatalf("new-session(active draft auto): %v", err)
		}
		p2 := b.Projection()
		if p2.ActiveSessionID != "ws-2" {
			t.Fatalf("new-session 后 active 应为 ws-2，实际 %q", p2.ActiveSessionID)
		}
		d2 := p2FindSession(t, p2, "ws-2")
		if d2.WorkMerge != "manual" || d2.Frozen || d2.Run != nil || d2.Dir != f.repo ||
			d2.DefaultRole != "coder" || d2.Model != "model-inherit" || d2.DriverID != "drv-inherit" {
			t.Fatalf("new-session 新草稿应 manual 且继承活动草稿 role/model/driver：%+v", d2)
		}
		if d1 := p2FindSession(t, p2, "ws-1"); d1.WorkMerge != "auto" || d1.DefaultRole != "coder" {
			t.Fatalf("new-session 不得改旧草稿 ws-1 的 auto：%+v", d1)
		}
		if got := f.eng.Projection(); !reflect.DeepEqual(epBefore, got) {
			t.Fatalf("new-session 草稿路径不得改 Engine：before=%+v after=%+v", epBefore, got)
		}
		if got := hits.Load(); got != hitsBefore {
			t.Fatalf("new-session 草稿路径不得调用 Runner：before=%d after=%d", hitsBefore, got)
		}
		// open-workspace 新草稿仍 manual，不继承活动草稿/新草稿 auto。
		if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "analyst"}); err != nil {
			t.Fatalf("open-workspace after auto: %v", err)
		}
		p3 := b.Projection()
		if p3.ActiveSessionID != "ws-3" {
			t.Fatalf("open-workspace 后 active 应为 ws-3，实际 %q", p3.ActiveSessionID)
		}
		if d3 := p2FindSession(t, p3, "ws-3"); d3.WorkMerge != "manual" || d3.DefaultRole != "analyst" || d3.Frozen {
			t.Fatalf("open-workspace 新草稿应始终 manual：%+v", d3)
		}
	})

	t.Run("from active frozen session auto", func(t *testing.T) {
		f, b, hits := p52WorkMergeEnv(t)
		p52OpenWorkMergeDraft(t, f, b)
		for _, cmd := range []ui.Command{
			{Kind: "set-model", Model: "fixture-model"},
			{Kind: "set-driver", DriverID: "fixture-driver"},
			{Kind: "set-work-merge", WorkMerge: "auto"},
		} {
			if err := b.Submit(cmd); err != nil {
				t.Fatalf("frozen auto 前置 Submit(%+v): %v", cmd, err)
			}
		}
		if err := b.Submit(ui.Command{Kind: "submit-input", Text: "冻结 auto 后新会话应重新 manual"}); err != nil {
			t.Fatalf("draft auto submit-input: %v", err)
		}
		p52WaitInitialDone(t, f, "ws-1")
		pFrozen := b.Projection()
		frozen := p2FindSession(t, pFrozen, "ws-1")
		if !frozen.Frozen || frozen.WorkMerge != "auto" || frozen.DefaultRole != "analyst" ||
			frozen.Model != "fixture-model" || frozen.DriverID != "fixture-driver" {
			t.Fatalf("冻结 ws-1 前置应 auto/analyst/fixture-model/fixture-driver：%+v", frozen)
		}
		epBefore := f.eng.Projection()
		hitsBefore := hits.Load()
		if err := b.Submit(ui.Command{Kind: "new-session"}); err != nil {
			t.Fatalf("new-session(active frozen auto): %v", err)
		}
		p2 := b.Projection()
		if p2.ActiveSessionID != "ws-2" {
			t.Fatalf("new-session 后 active 应为 ws-2，实际 %q", p2.ActiveSessionID)
		}
		d2 := p2FindSession(t, p2, "ws-2")
		if d2.WorkMerge != "manual" || d2.Frozen || d2.Run != nil || d2.Dir != frozen.Dir ||
			d2.DefaultRole != frozen.DefaultRole || d2.Model != frozen.Model || d2.DriverID != frozen.DriverID {
			t.Fatalf("冻结 auto 后 new-session 新草稿应 manual 且继承冻结 role/model/driver：new=%+v frozen=%+v", d2, frozen)
		}
		if got := p2FindSession(t, p2, "ws-1"); !got.Frozen || got.WorkMerge != "auto" {
			t.Fatalf("new-session 不得改旧冻结会话 auto：%+v", got)
		}
		if got := f.eng.Projection(); !reflect.DeepEqual(epBefore, got) {
			t.Fatalf("new-session 于冻结 auto 后不得改 Engine：before=%+v after=%+v", epBefore, got)
		}
		if got := hits.Load(); got != hitsBefore {
			t.Fatalf("new-session 于冻结 auto 后不得调用 Runner：before=%d after=%d", hitsBefore, got)
		}
	})
}

// TestP52WorkMergeSubmitDraftModeAndOverrides 覆盖 submitInput/start 的合并模式语义：
// - 草稿默认 manual + 空 WorkMerge → 冻结 manual，冻结投影 WorkMerge=manual；
// - 草稿 set-work-merge auto + 空 WorkMerge → 冻结 auto（SessionState/FrozenRules/run/投影一致）；
// - 草稿 auto + 显式 WorkMerge=manual → 按显式值覆盖为 manual；
// - start 别名与 submit-input 同语义（草稿 auto + 空 WorkMerge → auto）；
// - 冻结后 set-work-merge 返回 ErrFrozenSession、显式 submit-input WorkMerge 仍被拒，零新 run/Runner/Merge 不变。
func TestP52WorkMergeSubmitDraftModeAndOverrides(t *testing.T) {
	t.Run("default manual draft submits manual then frozen rejects", func(t *testing.T) {
		f, b, hits := p52WorkMergeEnv(t)
		p52OpenWorkMergeDraft(t, f, b)
		if err := b.Submit(ui.Command{Kind: "submit-input", Text: "默认 manual 草稿"}); err != nil {
			t.Fatalf("默认 manual 草稿 submit-input: %v", err)
		}
		ep := f.eng.Projection()
		sess, ok := ep.Sessions["ws-1"]
		if !ok || !sess.Frozen || sess.Merge != "manual" || sess.FrozenRules.Merge != "manual" {
			t.Fatalf("默认草稿提交后冻结会话应 manual：%+v", sess)
		}
		runID, run := p2CurrentRun(t, f, "ws-1")
		if run.Merge != "manual" {
			t.Fatalf("默认草稿提交的 run.Merge 应为 manual，实际 %q", run.Merge)
		}
		p52WaitInitialDone(t, f, "ws-1")
		if got := p2FindSession(t, b.Projection(), "ws-1"); !got.Frozen || got.WorkMerge != "manual" {
			t.Fatalf("冻结投影 WorkMerge 应取真实 manual：%+v", got)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("默认 manual 首轮应恰好调用 Runner 1 次，实际 %d", got)
		}
		// 冻结后 set-work-merge 必须 ErrFrozenSession，零新 run/Runner，Merge/manual 不变。
		beforeEngine := f.eng.Projection()
		beforeProj := b.Projection()
		beforeRuns := len(beforeEngine.Runs)
		beforeHits := hits.Load()
		err := b.Submit(ui.Command{Kind: "set-work-merge", SessionID: "ws-1", WorkMerge: "auto"})
		if !errors.Is(err, ui.ErrFrozenSession) {
			t.Fatalf("冻结会话 set-work-merge 应返回 ErrFrozenSession：%v", err)
		}
		if got := f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
			t.Fatalf("冻结 set-work-merge 被拒不得改 Engine：before=%+v after=%+v", beforeEngine, got)
		}
		if got := b.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("冻结 set-work-merge 被拒不得改投影：before=%+v after=%+v", beforeProj, got)
		}
		if got := len(f.eng.Projection().Runs); got != beforeRuns {
			t.Fatalf("冻结 set-work-merge 被拒不得新增 run：before=%d after=%d", beforeRuns, got)
		}
		if got := hits.Load(); got != beforeHits {
			t.Fatalf("冻结 set-work-merge 被拒不得调用 Runner：before=%d after=%d", beforeHits, got)
		}
		if s := f.eng.Projection().Sessions["ws-1"]; s.Merge != "manual" || s.FrozenRules.Merge != "manual" {
			t.Fatalf("冻结自动模式应保持 manual：%q/%q", s.Merge, s.FrozenRules.Merge)
		}
		_ = runID
	})

	t.Run("draft auto empty WorkMerge submits auto then frozen rejects", func(t *testing.T) {
		f, b, hits := p52WorkMergeEnv(t)
		p52OpenWorkMergeDraft(t, f, b)
		if err := b.Submit(ui.Command{Kind: "set-work-merge", WorkMerge: "auto"}); err != nil {
			t.Fatalf("set-work-merge auto: %v", err)
		}
		if err := b.Submit(ui.Command{Kind: "submit-input", Text: "草稿 auto 空 WorkMerge 应 auto 冻结"}); err != nil {
			t.Fatalf("草稿 auto submit-input（空 WorkMerge）: %v", err)
		}
		ep := f.eng.Projection()
		sess, ok := ep.Sessions["ws-1"]
		if !ok || !sess.Frozen || sess.Merge != "auto" || sess.FrozenRules.Merge != "auto" {
			t.Fatalf("草稿 auto 空 WorkMerge 提交后应冻结 auto：%+v", sess)
		}
		runID, run := p2CurrentRun(t, f, "ws-1")
		if run.Merge != "auto" {
			t.Fatalf("草稿 auto 提交的 run.Merge 应为 auto，实际 %q", run.Merge)
		}
		p52WaitInitialDone(t, f, "ws-1")
		if got := p2FindSession(t, b.Projection(), "ws-1"); !got.Frozen || got.WorkMerge != "auto" {
			t.Fatalf("冻结投影 WorkMerge 应取真实 auto：%+v", got)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("草稿 auto 首轮应恰好调用 Runner 1 次，实际 %d", got)
		}

		// 冻结后 set-work-merge 拒绝。
		beforeEngine := f.eng.Projection()
		beforeProj := b.Projection()
		beforeRuns := len(beforeEngine.Runs)
		beforeHits := hits.Load()
		err := b.Submit(ui.Command{Kind: "set-work-merge", SessionID: "ws-1", WorkMerge: "manual"})
		if !errors.Is(err, ui.ErrFrozenSession) {
			t.Fatalf("冻结会话 set-work-merge 应返回 ErrFrozenSession：%v", err)
		}
		// 冻结后显式 submit-input WorkMerge 仍拒绝（不静默覆盖、不新建 run）。
		err = b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "续聊不改合并模式", WorkMerge: "manual"})
		if err == nil || !strings.Contains(err.Error(), "已冻结") || !strings.Contains(err.Error(), "更改合并模式") {
			t.Fatalf("冻结后显式 submit-input WorkMerge 应拒绝并说明：%v", err)
		}
		if got := f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
			t.Fatalf("冻结 set-work-merge/显式 submit 被拒不得改 Engine：before=%+v after=%+v", beforeEngine, got)
		}
		if got := b.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("冻结 set-work-merge/显式 submit 被拒不得改投影：before=%+v after=%+v", beforeProj, got)
		}
		if got := len(f.eng.Projection().Runs); got != beforeRuns {
			t.Fatalf("冻结拒绝不得新增 run：before=%d after=%d", beforeRuns, got)
		}
		if got := hits.Load(); got != beforeHits {
			t.Fatalf("冻结拒绝不得调用 Runner：before=%d after=%d", beforeHits, got)
		}
		if s := f.eng.Projection().Sessions["ws-1"]; s.Merge != "auto" || s.FrozenRules.Merge != "auto" ||
			f.eng.Projection().Runs[runID].Merge != "auto" {
			t.Fatalf("冻结 auto 会话/规则/run 均应保持 auto：sess=%q rules=%q run=%q", s.Merge, s.FrozenRules.Merge, f.eng.Projection().Runs[runID].Merge)
		}
		if got := p2FindSession(t, b.Projection(), "ws-1"); !got.Frozen || got.WorkMerge != "auto" {
			t.Fatalf("拒绝后冻结投影仍应 auto：%+v", got)
		}
	})

	t.Run("explicit manual overrides draft auto", func(t *testing.T) {
		f, b, hits := p52WorkMergeEnv(t)
		p52OpenWorkMergeDraft(t, f, b)
		if err := b.Submit(ui.Command{Kind: "set-work-merge", WorkMerge: "auto"}); err != nil {
			t.Fatalf("set-work-merge auto: %v", err)
		}
		if err := b.Submit(ui.Command{Kind: "submit-input", Text: "显式 manual 覆盖草稿 auto", WorkMerge: "manual"}); err != nil {
			t.Fatalf("草稿 auto + 显式 manual submit-input: %v", err)
		}
		sess, ok := f.eng.Projection().Sessions["ws-1"]
		if !ok || !sess.Frozen || sess.Merge != "manual" || sess.FrozenRules.Merge != "manual" {
			t.Fatalf("显式 manual 应覆盖草稿 auto：%+v", sess)
		}
		_, run := p2CurrentRun(t, f, "ws-1")
		if run.Merge != "manual" {
			t.Fatalf("显式 manual 覆盖后 run.Merge 应为 manual，实际 %q", run.Merge)
		}
		if got := p2FindSession(t, b.Projection(), "ws-1"); !got.Frozen || got.WorkMerge != "manual" {
			t.Fatalf("显式 manual 覆盖后冻结投影 WorkMerge 应取真实 manual：%+v", got)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("显式 manual 首轮应恰好调用 Runner 1 次，实际 %d", got)
		}
	})

	t.Run("start alias uses draft auto when WorkMerge empty", func(t *testing.T) {
		f, b, hits := p52WorkMergeEnv(t)
		p52OpenWorkMergeDraft(t, f, b)
		if err := b.Submit(ui.Command{Kind: "set-work-merge", WorkMerge: "auto"}); err != nil {
			t.Fatalf("set-work-merge auto: %v", err)
		}
		if err := b.Submit(ui.Command{Kind: "start", Text: "start 别名沿用草稿 auto"}); err != nil {
			t.Fatalf("start 别名（草稿 auto，空 WorkMerge）: %v", err)
		}
		sess, ok := f.eng.Projection().Sessions["ws-1"]
		if !ok || !sess.Frozen || sess.Merge != "auto" || sess.FrozenRules.Merge != "auto" {
			t.Fatalf("start 别名应沿用草稿 auto 冻结：%+v", sess)
		}
		_, run := p2CurrentRun(t, f, "ws-1")
		if run.Merge != "auto" {
			t.Fatalf("start 别名草稿 auto 的 run.Merge 应为 auto，实际 %q", run.Merge)
		}
		if got := p2FindSession(t, b.Projection(), "ws-1"); !got.Frozen || got.WorkMerge != "auto" {
			t.Fatalf("start 别名后冻结投影 WorkMerge 应取真实 auto：%+v", got)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("start 别名首轮应恰好调用 Runner 1 次，实际 %d", got)
		}
	})
}
