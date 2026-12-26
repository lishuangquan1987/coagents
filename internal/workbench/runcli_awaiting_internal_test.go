package workbench

import (
	"reflect"
	"testing"

	"coagents/internal/engine"
)

// TestRunEngineTurnAwaitingMergePackagesClassification 是 P7e-2 的辅助单测：不发 Engine/不写盘，直接锁定
// unpublishedPackages / newEngineRunResult 对真实 RunState.Packages/PackageOrder 的分类：
//   - 任何非 PkgPublished 状态（pending/running/reviewing/awaiting-review/awaiting-acceptance/passed/needs-human/
//     reworking/done）都算未发布；只有 PkgPublished 排除；
//   - 顺序按 PackageOrder 稳定、重复 ID 去重、PackageOrder 未列出的按 ID 升序补末尾、nil 包跳过；
//   - 全部 Published 或无包时未发布列表为空（应走既有 finish→completed 路径，不走 awaiting-merge）；
//   - newEngineRunResult 从真实 run 填充 AwaitingPackages（其它 Outcome 也如实填充）。
func TestRunEngineTurnAwaitingMergePackagesClassification(t *testing.T) {
	run := engine.RunState{
		ID: "run-p7e-classify", SessionID: "sess-p7e-classify", State: "idle",
		PackageOrder: []string{
			"P-passed", "P-published", "P-passed", "P-running", "P-reworking", "P-reviewing", "P-awaiting",
			"P-awaiting-acceptance", "P-needs-human", "P-nil",
		},
		Packages: map[string]*engine.PackageState{
			"P-passed":              {ID: "P-passed", Status: engine.PkgPassed},
			"P-published":           {ID: "P-published", Status: engine.PkgPublished},
			"P-running":             {ID: "P-running", Status: engine.PkgRunning},
			"P-reworking":           {ID: "P-reworking", Status: engine.PkgReworking},
			"P-reviewing":           {ID: "P-reviewing", Status: engine.PkgReviewing},
			"P-awaiting":            {ID: "P-awaiting", Status: engine.PkgAwaitingReview},
			"P-awaiting-acceptance": {ID: "P-awaiting-acceptance", Status: engine.PkgAwaitingAcceptance},
			"P-needs-human":         {ID: "P-needs-human", Status: engine.PkgNeedsHuman},
			"P-nil":                 nil,
			// PackageOrder 未列出：按 ID 升序补末尾（P-map-done < P-map-only < P-map-published）。
			"P-map-only":      {ID: "P-map-only", Status: engine.PkgPending},
			"P-map-done":      {ID: "P-map-done", Status: engine.PkgDone},
			"P-map-published": {ID: "P-map-published", Status: engine.PkgPublished},
		},
	}
	want := []EngineRunPackage{
		{ID: "P-passed", Status: engine.PkgPassed},
		{ID: "P-running", Status: engine.PkgRunning},
		{ID: "P-reworking", Status: engine.PkgReworking},
		{ID: "P-reviewing", Status: engine.PkgReviewing},
		{ID: "P-awaiting", Status: engine.PkgAwaitingReview},
		{ID: "P-awaiting-acceptance", Status: engine.PkgAwaitingAcceptance},
		{ID: "P-needs-human", Status: engine.PkgNeedsHuman},
		{ID: "P-map-done", Status: engine.PkgDone},
		{ID: "P-map-only", Status: engine.PkgPending},
	}
	got := unpublishedPackages(run)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unpublishedPackages 分类/顺序错误:\ngot =%+v\nwant=%+v", got, want)
	}
	if again := unpublishedPackages(run); !reflect.DeepEqual(again, want) {
		t.Fatalf("unpublishedPackages 应稳定可重复: %+v", again)
	}
	for _, outcome := range []EngineRunOutcome{EngineRunAwaitingMerge, EngineRunNeedsHuman, EngineRunCompleted} {
		res := newEngineRunResult(run, outcome)
		if !reflect.DeepEqual(res.AwaitingPackages, want) {
			t.Fatalf("newEngineRunResult(%q) 应如实填充 AwaitingPackages:\ngot =%+v\nwant=%+v", outcome, res.AwaitingPackages, want)
		}
		if res.Outcome != outcome {
			t.Fatalf("newEngineRunResult 应保留传入 Outcome %q，实际 %q", outcome, res.Outcome)
		}
	}

	// 全部包 Published：未发布列表为空 → waitEngineRun 不落 awaiting-merge，继续既有 finish→completed 路径。
	allPublished := engine.RunState{
		ID: "run-p7e-all-published", SessionID: "sess-p7e-all-published", State: "idle",
		PackageOrder: []string{"P-1", "P-2"},
		Packages: map[string]*engine.PackageState{
			"P-1": {ID: "P-1", Status: engine.PkgPublished},
			"P-2": {ID: "P-2", Status: engine.PkgPublished},
		},
	}
	if got := unpublishedPackages(allPublished); len(got) != 0 {
		t.Fatalf("全部包 PkgPublished 时未发布列表必须为空: %+v", got)
	}
	resAll := newEngineRunResult(allPublished, EngineRunCompleted)
	if len(resAll.AwaitingPackages) != 0 {
		t.Fatalf("全部包 Published 的 completed 结果不应列出 AwaitingPackages: %+v", resAll.AwaitingPackages)
	}
	if resAll.AwaitingPackages == nil {
		t.Fatal("无未发布包时 AwaitingPackages 应为空切片（[]）而非 nil，避免调用方把 nil/空混淆")
	}

	// 无包：同样不 awaiting，走既有 finish→completed（P5 无包回归实跑覆盖真实路径）。
	noPackages := engine.RunState{ID: "run-p7e-no-packages", SessionID: "sess-p7e-no-packages", State: "idle"}
	if got := unpublishedPackages(noPackages); len(got) != 0 {
		t.Fatalf("无包 run 的未发布列表必须为空: %+v", got)
	}
	resNone := newEngineRunResult(noPackages, EngineRunCompleted)
	if len(resNone.AwaitingPackages) != 0 {
		t.Fatalf("无包 completed 结果不应列出 AwaitingPackages: %+v", resNone.AwaitingPackages)
	}
}

// TestRunEngineTurnAwaitingMergeDependencyQueueClassification 锁定 P7e-2 修订的等待态 helper 条件（不发 Engine）：
//   - stepWaitsOnUnpublishedPackage：Queued 步骤 Depends 中至少一个包存在于 run.Packages 且非 PkgPublished 才 true；
//     无 Depends、依赖全 Published、依赖包不存在或 nil 条目都 false；
//   - runOnlyWaitingOnUnpublishedDeps：无 Running/Cancelling，且所有 Queued 都等待未发布依赖（无 Queued 时 true）；
//     同一 run 混合可运行 queued（无依赖）时 false，可运行步骤不能被误判 awaiting；
//   - runAwaitsPackageMerge：存在未发布包 且 runOnlyWaitingOnUnpublishedDeps；全部 Published 或无包时 false（继续
//     既有 finish→completed 路径），即使队列仅剩等待已 Published 依赖的 queued 也不判 awaiting。
func TestRunEngineTurnAwaitingMergeDependencyQueueClassification(t *testing.T) {
	mkPkg := func(id, status string) *engine.PackageState {
		return &engine.PackageState{ID: id, Status: status}
	}
	mkStep := func(id, pkgID, status string, depends ...string) *engine.Step {
		return &engine.Step{
			StepSpec: engine.StepSpec{ID: id, WorkPackageID: pkgID, Depends: depends},
			Status:   status,
		}
	}
	mkRun := func(order []string, pkgs map[string]*engine.PackageState, steps ...*engine.Step) engine.RunState {
		r := engine.RunState{ID: "run-p7e-queue", PackageOrder: order, Packages: pkgs,
			Steps: make(map[string]*engine.Step), StepOrder: make([]string, 0, len(steps))}
		for _, s := range steps {
			r.Steps[s.ID] = s
			r.StepOrder = append(r.StepOrder, s.ID)
		}
		return r
	}

	cases := []struct {
		name          string
		run           engine.RunState
		wantStepWaits map[string]bool
		wantWaiting   bool
		wantAwaits    bool
	}{
		{
			name: "queued waits on unpublished dep",
			run: mkRun([]string{"WP-1", "WP-2"},
				map[string]*engine.PackageState{"WP-1": mkPkg("WP-1", engine.PkgPassed), "WP-2": mkPkg("WP-2", engine.PkgRunning)},
				mkStep("s-wp2", "WP-2", engine.StepQueued, "WP-1")),
			wantStepWaits: map[string]bool{"s-wp2": true},
			wantWaiting:   true, wantAwaits: true,
		},
		{
			name: "queued without depends is runnable",
			run: mkRun([]string{"WP-1"},
				map[string]*engine.PackageState{"WP-1": mkPkg("WP-1", engine.PkgPassed)},
				mkStep("s-nodep", "WP-2", engine.StepQueued)),
			wantStepWaits: map[string]bool{"s-nodep": false},
			wantWaiting:   false, wantAwaits: false,
		},
		{
			name: "queued depends on published package is runnable",
			run: mkRun([]string{"WP-1", "WP-2"},
				map[string]*engine.PackageState{"WP-1": mkPkg("WP-1", engine.PkgPublished), "WP-2": mkPkg("WP-2", engine.PkgPassed)},
				mkStep("s-wp2", "WP-2", engine.StepQueued, "WP-1")),
			wantStepWaits: map[string]bool{"s-wp2": false},
			wantWaiting:   false, wantAwaits: false,
		},
		{
			name: "queued depends on missing package is runnable",
			run: mkRun([]string{"WP-2"},
				map[string]*engine.PackageState{"WP-2": mkPkg("WP-2", engine.PkgRunning)},
				mkStep("s-wp2", "WP-2", engine.StepQueued, "WP-NOPE")),
			wantStepWaits: map[string]bool{"s-wp2": false},
			wantWaiting:   false, wantAwaits: false,
		},
		{
			name: "queued depends on nil package entry is runnable",
			run: mkRun([]string{"WP-1", "WP-2"},
				map[string]*engine.PackageState{"WP-1": nil, "WP-2": mkPkg("WP-2", engine.PkgRunning)},
				mkStep("s-wp2", "WP-2", engine.StepQueued, "WP-1")),
			wantStepWaits: map[string]bool{"s-wp2": false},
			wantWaiting:   false, wantAwaits: false,
		},
		{
			name: "running step blocks awaiting",
			run: mkRun([]string{"WP-1", "WP-2"},
				map[string]*engine.PackageState{"WP-1": mkPkg("WP-1", engine.PkgPassed), "WP-2": mkPkg("WP-2", engine.PkgRunning)},
				mkStep("s-wp2", "WP-2", engine.StepQueued, "WP-1"),
				mkStep("s-live", "WP-3", engine.StepRunning)),
			wantStepWaits: map[string]bool{"s-wp2": true, "s-live": false},
			wantWaiting:   false, wantAwaits: false,
		},
		{
			name: "cancelling step blocks awaiting",
			run: mkRun([]string{"WP-1", "WP-2"},
				map[string]*engine.PackageState{"WP-1": mkPkg("WP-1", engine.PkgPassed), "WP-2": mkPkg("WP-2", engine.PkgRunning)},
				mkStep("s-wp2", "WP-2", engine.StepQueued, "WP-1"),
				mkStep("s-cancel", "WP-3", engine.StepCancelling)),
			wantStepWaits: map[string]bool{"s-wp2": true, "s-cancel": false},
			wantWaiting:   false, wantAwaits: false,
		},
		{
			name: "three package chain waits on root unpublished",
			run: mkRun([]string{"WP-1", "WP-2", "WP-3"},
				map[string]*engine.PackageState{
					"WP-1": mkPkg("WP-1", engine.PkgPending),
					"WP-2": mkPkg("WP-2", engine.PkgRunning),
					"WP-3": mkPkg("WP-3", engine.PkgRunning),
				},
				mkStep("s-wp2", "WP-2", engine.StepQueued, "WP-1"),
				mkStep("s-wp3", "WP-3", engine.StepQueued, "WP-2")),
			wantStepWaits: map[string]bool{"s-wp2": true, "s-wp3": true},
			wantWaiting:   true, wantAwaits: true,
		},
		{
			name: "mixed depends with one unpublished dep waits",
			run: mkRun([]string{"WP-1", "WP-2"},
				map[string]*engine.PackageState{"WP-1": mkPkg("WP-1", engine.PkgPublished), "WP-2": mkPkg("WP-2", engine.PkgPassed)},
				mkStep("s-wp2", "WP-2", engine.StepQueued, "WP-1", "WP-2")),
			wantStepWaits: map[string]bool{"s-wp2": true},
			wantWaiting:   true, wantAwaits: true,
		},
		{
			name: "mixed queue with runnable queued is not awaiting",
			run: mkRun([]string{"WP-1", "WP-2", "WP-3"},
				map[string]*engine.PackageState{
					"WP-1": mkPkg("WP-1", engine.PkgPassed),
					"WP-2": mkPkg("WP-2", engine.PkgRunning),
					"WP-3": mkPkg("WP-3", engine.PkgRunning),
				},
				mkStep("s-wait", "WP-2", engine.StepQueued, "WP-1"),
				mkStep("s-ready", "WP-3", engine.StepQueued)),
			wantStepWaits: map[string]bool{"s-wait": true, "s-ready": false},
			wantWaiting:   false, wantAwaits: false,
		},
		{
			name: "all published with done steps does not await",
			run: mkRun([]string{"WP-1", "WP-2"},
				map[string]*engine.PackageState{"WP-1": mkPkg("WP-1", engine.PkgPublished), "WP-2": mkPkg("WP-2", engine.PkgPublished)},
				mkStep("s-wp2", "WP-2", engine.StepDone, "WP-1")),
			wantStepWaits: map[string]bool{"s-wp2": false},
			wantWaiting:   true, wantAwaits: false,
		},
		{
			name: "all published with queued depends on published does not await",
			run: mkRun([]string{"WP-1", "WP-2"},
				map[string]*engine.PackageState{"WP-1": mkPkg("WP-1", engine.PkgPublished), "WP-2": mkPkg("WP-2", engine.PkgPublished)},
				mkStep("s-wp2", "WP-2", engine.StepQueued, "WP-1")),
			wantStepWaits: map[string]bool{"s-wp2": false},
			wantWaiting:   false, wantAwaits: false,
		},
		{
			name: "unpublished passed package with no queued steps awaits",
			run: mkRun([]string{"WP-1"},
				map[string]*engine.PackageState{"WP-1": mkPkg("WP-1", engine.PkgPassed)},
				mkStep("s-review", "WP-1", engine.StepDone)),
			wantStepWaits: map[string]bool{"s-review": false},
			wantWaiting:   true, wantAwaits: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for stepID, want := range tc.wantStepWaits {
				if got := stepWaitsOnUnpublishedPackage(tc.run, tc.run.Steps[stepID]); got != want {
					t.Fatalf("stepWaitsOnUnpublishedPackage(%s) = %v, want %v (step=%+v run.Packages=%+v)",
						stepID, got, want, tc.run.Steps[stepID], tc.run.Packages)
				}
			}
			if got := runOnlyWaitingOnUnpublishedDeps(tc.run); got != tc.wantWaiting {
				t.Fatalf("runOnlyWaitingOnUnpublishedDeps = %v, want %v (steps=%+v)", got, tc.wantWaiting, tc.run.Steps)
			}
			if got := runAwaitsPackageMerge(tc.run); got != tc.wantAwaits {
				t.Fatalf("runAwaitsPackageMerge = %v, want %v (unpublished=%+v waiting=%v)",
					got, tc.wantAwaits, unpublishedPackages(tc.run), tc.wantWaiting)
			}
		})
	}

	// 全部 Published 且无剩余步骤：未发布列表为空，runAwaitsPackageMerge 必须 false（继续既有 finish→completed）。
	allPublishedDone := mkRun([]string{"WP-1", "WP-2"},
		map[string]*engine.PackageState{"WP-1": mkPkg("WP-1", engine.PkgPublished), "WP-2": mkPkg("WP-2", engine.PkgPublished)},
		mkStep("s-1", "WP-1", engine.StepDone), mkStep("s-2", "WP-2", engine.StepDone))
	if got := unpublishedPackages(allPublishedDone); len(got) != 0 {
		t.Fatalf("全部 Published 时 unpublishedPackages 应为空: %+v", got)
	}
	if !runOnlyWaitingOnUnpublishedDeps(allPublishedDone) {
		t.Fatal("无 queued/running/cancelling 时 runOnlyWaitingOnUnpublishedDeps 应自然为 true")
	}
	if runAwaitsPackageMerge(allPublishedDone) {
		t.Fatal("全部 Published 时即使无剩余步骤也不得判 awaiting-merge（应走 finish→completed）")
	}
	// 无包无步骤：同样不 awaiting。
	if runAwaitsPackageMerge(engine.RunState{}) {
		t.Fatal("无包 runAwaitsPackageMerge 必须 false")
	}
}
