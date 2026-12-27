package engine

import (
	"testing"
	"time"
)

// qrBaseRun 构造干净 awaiting-merge run：WP-1 done/passed，WP-2 的 initial 从未启动且 queued，依赖 WP-1。
func qrBaseRun() *RunState {
	wp1 := &PackageState{ID: "WP-1", Status: PkgPassed}
	wp2 := &PackageState{ID: "WP-2", Status: PkgRunning}
	wp1Init := &Step{
		StepSpec: StepSpec{ID: "wp1-init", Kind: StepKindInitial, WorkPackageID: "WP-1"},
		Status:   StepDone,
	}
	wp1Review := &Step{
		StepSpec: StepSpec{ID: "wp1-review", Kind: StepKindReview, WorkPackageID: "WP-1", Round: 1},
		Status:   StepDone,
	}
	wp2Init := &Step{
		StepSpec: StepSpec{ID: "wp2-init", Kind: StepKindInitial, WorkPackageID: "WP-2", Depends: []string{"WP-1"}},
		Status:   StepQueued,
	}
	return &RunState{
		ID:           "run-qr",
		Packages:     map[string]*PackageState{"WP-1": wp1, "WP-2": wp2},
		PackageOrder: []string{"WP-1", "WP-2"},
		Steps: map[string]*Step{
			"wp1-init": wp1Init, "wp1-review": wp1Review, "wp2-init": wp2Init,
		},
		StepOrder: []string{"wp1-init", "wp1-review", "wp2-init"},
	}
}

func TestCanPreserveQueuedForRestart(t *testing.T) {
	addQueued := func(st *RunState, id, kind, pkg string, depends []string) *Step {
		s := &Step{
			StepSpec: StepSpec{ID: id, Kind: kind, WorkPackageID: pkg, Depends: depends},
			Status:   StepQueued,
		}
		st.Steps[id] = s
		st.StepOrder = append(st.StepOrder, id)
		return s
	}
	cases := []struct {
		name   string
		want   bool
		mutate func(*RunState)
	}{
		{name: "clean awaiting run with queued dependent initial", want: true, mutate: func(*RunState) {}},
		{name: "three-package chain all queued dependents", want: true, mutate: func(st *RunState) {
			st.Packages["WP-3"] = &PackageState{ID: "WP-3", Status: PkgRunning}
			st.PackageOrder = append(st.PackageOrder, "WP-3")
			addQueued(st, "wp3-init", StepKindInitial, "WP-3", []string{"WP-1", "WP-2"})
		}},
		{name: "partial multi-dependency already published", want: true, mutate: func(st *RunState) {
			st.Packages["WP-1"].Status = PkgPublished
			st.Packages["WP-2"].Status = PkgPassed
			st.Steps["wp2-init"].Status = StepDone
			st.Packages["WP-3"] = &PackageState{ID: "WP-3", Status: PkgRunning}
			addQueued(st, "wp3-init", StepKindInitial, "WP-3", []string{"WP-1", "WP-2"})
		}},
		{name: "no dependencies means not dependency-blocked", want: false, mutate: func(st *RunState) {
			st.Steps["wp2-init"].Depends = nil
		}},
		{name: "dependency already published", want: false, mutate: func(st *RunState) {
			st.Packages["WP-1"].Status = PkgPublished
		}},
		{name: "missing dependency package", want: false, mutate: func(st *RunState) {
			st.Steps["wp2-init"].Depends = []string{"WP-X"}
		}},
		{name: "dependency needs-human", want: false, mutate: func(st *RunState) {
			st.Packages["WP-1"].Status = PkgNeedsHuman
		}},
		{name: "dependency awaiting review is not yet merge-pending", want: false, mutate: func(st *RunState) {
			st.Packages["WP-1"].Status = PkgAwaitingReview
		}},
		{name: "dependency reviewing is not yet merge-pending", want: false, mutate: func(st *RunState) {
			st.Packages["WP-1"].Status = PkgReviewing
		}},
		{name: "unrelated in-progress dependency is not a queued chain member", want: false, mutate: func(st *RunState) {
			st.Packages["WP-1"].Status = PkgRunning
		}},
		{name: "run needs-human", want: false, mutate: func(st *RunState) {
			st.NeedsHuman = true
		}},
		{name: "run finished", want: false, mutate: func(st *RunState) {
			st.Finished = true
		}},
		{name: "pending manual rework", want: false, mutate: func(st *RunState) {
			st.PendingManualRework = &PendingManualRework{}
		}},
		{name: "running sibling", want: false, mutate: func(st *RunState) {
			st.Steps["wp1-review"].Status = StepRunning
		}},
		{name: "interrupted sibling", want: false, mutate: func(st *RunState) {
			st.Steps["wp1-review"].Status = StepInterrupted
		}},
		{name: "queued kind rework", want: false, mutate: func(st *RunState) {
			st.Steps["wp2-init"].Kind = StepKindRework
		}},
		{name: "queued kind resume", want: false, mutate: func(st *RunState) {
			st.Steps["wp2-init"].Kind = StepKindResume
		}},
		{name: "queued initial already started", want: false, mutate: func(st *RunState) {
			st.Steps["wp2-init"].StartedAt = time.Now().UTC()
		}},
		{name: "queued initial delivered", want: false, mutate: func(st *RunState) {
			st.Steps["wp2-init"].Delivered = true
		}},
		{name: "queued initial cancel requested", want: false, mutate: func(st *RunState) {
			st.Steps["wp2-init"].CancelRequested = true
		}},
		{name: "queued initial not first round", want: false, mutate: func(st *RunState) {
			st.Steps["wp2-init"].Round = 1
		}},
		{name: "own package published", want: false, mutate: func(st *RunState) {
			st.Packages["WP-2"].Status = PkgPublished
		}},
		{name: "own package needs-human", want: false, mutate: func(st *RunState) {
			st.Packages["WP-2"].Status = PkgNeedsHuman
		}},
		{name: "legacy manual queued step without work package", want: false, mutate: func(st *RunState) {
			addQueued(st, "manual-queued", StepKindInitial, "", []string{"WP-1"})
		}},
		{name: "mixed good dependent and queued rework", want: false, mutate: func(st *RunState) {
			addQueued(st, "wp2-rework", StepKindRework, "WP-2", []string{"WP-1"})
		}},
		{name: "self dependency", want: false, mutate: func(st *RunState) {
			st.Steps["wp2-init"].Depends = []string{"WP-2"}
		}},
		{name: "queued dependency cycle is not preserved", want: false, mutate: func(st *RunState) {
			// 两个 queued 包互相依赖：旧 legacy 提交无环校验仍可入队，恢复时不能把它从 needs-human 变成静默 running。
			st.Steps["wp2-init"].Depends = []string{"WP-3"}
			st.Packages["WP-3"] = &PackageState{ID: "WP-3", Status: PkgRunning}
			st.PackageOrder = append(st.PackageOrder, "WP-3")
			addQueued(st, "wp3-init", StepKindInitial, "WP-3", []string{"WP-2"})
		}},
		{name: "queued cycle alongside a passed dependency is still rejected", want: false, mutate: func(st *RunState) {
			// WP-2 同时依赖已 PkgPassed 的 WP-1 和会回到 WP-2 的 WP-3：仍必须检测到环。
			st.Steps["wp2-init"].Depends = []string{"WP-1", "WP-3"}
			st.Packages["WP-3"] = &PackageState{ID: "WP-3", Status: PkgRunning}
			st.PackageOrder = append(st.PackageOrder, "WP-3")
			addQueued(st, "wp3-init", StepKindInitial, "WP-3", []string{"WP-2"})
		}},
		{name: "duplicate queued initial steps for one package", want: false, mutate: func(st *RunState) {
			addQueued(st, "wp2-init-2", StepKindInitial, "WP-2", []string{"WP-1"})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := qrBaseRun()
			tc.mutate(st)
			if got := canPreserveQueuedForRestart(st); got != tc.want {
				t.Fatalf("canPreserveQueuedForRestart = %v, want %v", got, tc.want)
			}
		})
	}
}
