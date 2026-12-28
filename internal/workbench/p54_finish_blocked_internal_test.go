package workbench

import (
	"strings"
	"testing"
	"time"

	"coagents/internal/engine"
)

// TestP54RunFinishBlockedReasonMatrix 锁定显式 finish-run 资格判定矩阵与固定优先顺序：空=可结束；
// finished/needs-human/in-flight/pending-question/awaiting-merge/PendingManualRework/cancelling/
// cancelled 各自返回真实中文阻断原因；全部包 Published、无包 idle 仍 eligible。
func TestP54RunFinishBlockedReasonMatrix(t *testing.T) {
	mkStep := func(id, status string, depends ...string) *engine.Step {
		return &engine.Step{
			StepSpec: engine.StepSpec{ID: id, Depends: depends},
			Status:   status,
		}
	}
	runWithSteps := func(steps ...*engine.Step) engine.RunState {
		r := engine.RunState{ID: "run-p54", SessionID: "sess-p54", State: "idle"}
		r.Steps = map[string]*engine.Step{}
		for _, s := range steps {
			r.Steps[s.ID] = s
			r.StepOrder = append(r.StepOrder, s.ID)
		}
		return r
	}
	pkgRun := func(status string) engine.RunState {
		return engine.RunState{
			ID: "run-p54", SessionID: "sess-p54", State: "idle",
			PackageOrder: []string{"WP-1"},
			Packages:     map[string]*engine.PackageState{"WP-1": {ID: "WP-1", Status: status}},
		}
	}

	cases := []struct {
		name         string
		run          engine.RunState
		wantEmpty    bool
		wantContains []string
		wantAbsent   []string
	}{
		{name: "eligible idle no packages", run: engine.RunState{ID: "run-p54", SessionID: "sess-p54", State: "idle"}, wantEmpty: true},
		{name: "eligible idle done step", run: runWithSteps(mkStep("s-done", engine.StepDone)), wantEmpty: true},
		{name: "eligible all packages published", run: engine.RunState{
			ID: "run-p54", SessionID: "sess-p54", State: "idle",
			PackageOrder: []string{"WP-1", "WP-2"},
			Packages: map[string]*engine.PackageState{
				"WP-1": {ID: "WP-1", Status: engine.PkgPublished},
				"WP-2": {ID: "WP-2", Status: engine.PkgPublished},
			},
			Steps:     map[string]*engine.Step{"s-done": mkStep("s-done", engine.StepDone)},
			StepOrder: []string{"s-done"},
		}, wantEmpty: true},
		{name: "finished flag", run: engine.RunState{ID: "run-p54", SessionID: "sess-p54", Finished: true, State: "idle"},
			wantContains: []string{"finished", "不能重复结束"}},
		{name: "state finished without flag", run: engine.RunState{ID: "run-p54", SessionID: "sess-p54", State: "finished"},
			wantContains: []string{"finished", "不能重复结束"}},
		{name: "needs human flag", run: engine.RunState{ID: "run-p54", SessionID: "sess-p54", NeedsHuman: true, State: "idle"},
			wantContains: []string{"needs-human", "不能结束"}},
		{name: "state needs human", run: engine.RunState{ID: "run-p54", SessionID: "sess-p54", State: "needs-human"},
			wantContains: []string{"needs-human", "不能结束"}},
		{name: "queued step in flight", run: runWithSteps(mkStep("s-q", engine.StepQueued)),
			wantContains: []string{"排队", "步骤", "queued/running/cancelling"}},
		{name: "running step in flight", run: runWithSteps(mkStep("s-r", engine.StepRunning)),
			wantContains: []string{"运行中", "步骤", "queued/running/cancelling"}},
		{name: "cancelling step in flight", run: runWithSteps(mkStep("s-c", engine.StepCancelling)),
			wantContains: []string{"取消中", "步骤", "queued/running/cancelling"}},
		{name: "queued waiting unpublished still in flight priority", run: func() engine.RunState {
			r := pkgRun(engine.PkgPassed)
			r.Steps = map[string]*engine.Step{"s-q": mkStep("s-q", engine.StepQueued, "WP-1")}
			r.StepOrder = []string{"s-q"}
			return r
		}(), wantContains: []string{"排队", "步骤"}, wantAbsent: []string{"未发布的工作包"}},
		{name: "pending question", run: func() engine.RunState {
			r := engine.RunState{ID: "run-p54", SessionID: "sess-p54", State: "idle"}
			r.Questions = []engine.QuestionRequest{{ID: "q1", Status: "pending"}}
			return r
		}(), wantContains: []string{"待回答的问题", "pending questions"}},
		{name: "awaiting unpublished package merge", run: pkgRun(engine.PkgPassed),
			wantContains: []string{"未发布的工作包", "待合并", "awaiting-merge"}},
		{name: "pending manual rework", run: func() engine.RunState {
			r := engine.RunState{ID: "run-p54", SessionID: "sess-p54", State: "idle"}
			r.PendingManualRework = &engine.PendingManualRework{ActionID: "rework-1", PackageID: "WP-1"}
			return r
		}(), wantContains: []string{"人工打回", "续改", "PendingManualRework"}},
		{name: "settled cancelled step", run: runWithSteps(mkStep("s-cancelled", engine.StepCancelled)),
			wantContains: []string{"已取消", "cancelled", "不能结束"}},
		{name: "unresolved cancel request", run: func() engine.RunState {
			s := mkStep("s-unresolved", engine.StepCancelled)
			s.CancelRequested = true
			s.StartedAt = time.Now()
			return runWithSteps(s)
		}(), wantContains: []string{"取消尚未收口", "cancelling", "不能结束"}},
		{name: "finished priority over in-flight", run: func() engine.RunState {
			r := runWithSteps(mkStep("s-r", engine.StepRunning))
			r.Finished = true
			return r
		}(), wantContains: []string{"finished", "不能重复结束"}, wantAbsent: []string{"排队"}},
		{name: "needs human priority over in-flight", run: func() engine.RunState {
			r := runWithSteps(mkStep("s-r", engine.StepRunning))
			r.NeedsHuman = true
			return r
		}(), wantContains: []string{"needs-human"}, wantAbsent: []string{"排队"}},
		{name: "pending priority over rework", run: func() engine.RunState {
			r := engine.RunState{ID: "run-p54", SessionID: "sess-p54", State: "idle"}
			r.Questions = []engine.QuestionRequest{{ID: "q1", Status: "pending"}}
			r.PendingManualRework = &engine.PendingManualRework{ActionID: "rework-1"}
			return r
		}(), wantContains: []string{"待回答的问题"}, wantAbsent: []string{"人工打回"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runFinishBlockedReason(tc.run)
			if tc.wantEmpty {
				if got != "" {
					t.Fatalf("eligible run 应返回空阻断原因，实际 %q", got)
				}
				return
			}
			if got == "" {
				t.Fatalf("run 应被阻断，实际返回空")
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(got, want) {
					t.Fatalf("阻断原因缺少 %q：%q", want, got)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(got, absent) {
					t.Fatalf("阻断原因不应包含 %q（优先顺序/分类不符）：%q", absent, got)
				}
			}
		})
	}
}
