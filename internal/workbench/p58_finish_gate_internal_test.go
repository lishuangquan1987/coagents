package workbench

import (
	"strings"
	"testing"

	"coagents/internal/engine"
)

// TestP58RunFinishBlockedReasonFinalVerdictGateMatrix 锁定 P7f opt-in 终验 finish 门禁矩阵：
// FinalVerdictRequested && FinalVerdictOverall!="pass" 一律阻断（终验步尚未建立/尚未完成/fail/无效 needs-human/
// 异常状态），原因必须含自动终验（finalVerdict）与不能结束/真实 FinalVerdictReason；Overall=="pass" 且旧检查均
// 满足时 eligible（仍不自动 finish）；未 opt-in 的旧行为（needs-human/finished/其他阻断及 eligible）完全不变。
// 同时验证 ui.RunProjection CanFinish/FinishReason 由同一 helper 得出（M3 finish-run 同源门禁）。
func TestP58RunFinishBlockedReasonFinalVerdictGateMatrix(t *testing.T) {
	publishedRun := func() engine.RunState {
		return engine.RunState{
			ID: "run-p58-gate", SessionID: "sess-p58-gate", State: "idle",
			FinalVerdictRequested: true,
			PackageOrder:          []string{"WP-1"},
			Packages: map[string]*engine.PackageState{"WP-1": {
				ID: "WP-1", Status: engine.PkgPublished, ReviewPassed: true, ApprovedSHA: "cand", MergeCommit: "merge",
			}},
		}
	}
	withRequested := func(mut func(*engine.RunState)) engine.RunState {
		r := publishedRun()
		mut(&r)
		return r
	}

	cases := []struct {
		name         string
		run          engine.RunState
		wantEmpty    bool
		wantContains []string
	}{
		{
			name:         "requested but final verdict step not yet created (publisher notification window)",
			run:          withRequested(func(r *engine.RunState) {}),
			wantContains: []string{"自动终验", "finalVerdict", "尚未完成", "终验步骤尚未建立", "不能结束"},
		},
		{
			name: "requested and final verdict step pending",
			run: withRequested(func(r *engine.RunState) {
				r.FinalVerdictStepID = "step-final-verdict-run-p58-gate"
				r.Steps = map[string]*engine.Step{r.FinalVerdictStepID: {
					StepSpec: engine.StepSpec{ID: r.FinalVerdictStepID}, Status: engine.StepQueued,
				}}
				r.StepOrder = []string{r.FinalVerdictStepID}
			}),
			wantContains: []string{"自动终验", "尚未完成", "终验步骤尚未完成", "不能结束"},
		},
		{
			name: "requested and final verdict incomplete invalid/missing => needs human",
			run: withRequested(func(r *engine.RunState) {
				r.NeedsHuman = true
				r.Reason = "自动终验结果无效：缺少 verdict.json"
				r.FinalVerdictReason = r.Reason
				r.FinalVerdictStepID = "step-final-verdict-run-p58-gate"
			}),
			wantContains: []string{"自动终验", "needs-human", "终验未通过或未产生有效结果", "缺少 verdict.json", "不能结束"},
		},
		{
			name: "requested and valid fail => blocked with failed AC reason",
			run: withRequested(func(r *engine.RunState) {
				r.NeedsHuman = true
				r.FinalVerdictOverall = "fail"
				r.FinalVerdictReason = "自动终验未通过：失败 AC：AC-2"
				r.Reason = r.FinalVerdictReason
			}),
			wantContains: []string{"自动终验", "未通过", "needs-human", "AC-2", "不能结束"},
		},
		{
			name: "requested overall fail without needs-human flag still blocked (defense in depth)",
			run: withRequested(func(r *engine.RunState) {
				r.FinalVerdictOverall = "fail"
				r.FinalVerdictReason = "自动终验未通过：失败 AC：AC-1"
			}),
			wantContains: []string{"自动终验", "未通过", "AC-1", "不能结束"},
		},
		{
			name: "requested overall anomalous value is fail closed",
			run: withRequested(func(r *engine.RunState) {
				r.FinalVerdictOverall = "maybe"
				r.FinalVerdictReason = "异常值"
			}),
			wantContains: []string{"自动终验", "状态异常", "maybe", "不能结束"},
		},
		{
			name: "requested and pass is eligible (does not auto finish; helper is pure)",
			run: withRequested(func(r *engine.RunState) {
				r.FinalVerdictOverall = "pass"
				r.FinalVerdictDigest = "digest"
				r.FinalVerdictStepID = "step-final-verdict-run-p58-gate"
			}),
			wantEmpty: true,
		},
		{
			name: "requested and pass still respects old pending questions blocker",
			run: withRequested(func(r *engine.RunState) {
				r.FinalVerdictOverall = "pass"
				r.Questions = []engine.QuestionRequest{{ID: "Q-1", Status: "pending"}}
			}),
			wantContains: []string{"待回答的问题", "pending questions"},
		},
		{
			name: "requested and pass still respects old in-flight blocker",
			run: withRequested(func(r *engine.RunState) {
				r.FinalVerdictOverall = "pass"
				r.Steps = map[string]*engine.Step{"s-run": {StepSpec: engine.StepSpec{ID: "s-run"}, Status: engine.StepRunning}}
				r.StepOrder = []string{"s-run"}
			}),
			wantContains: []string{"queued/running/cancelling", "不能结束"},
		},
		{
			name: "unrequested old needs human wording fully unchanged",
			run: func() engine.RunState {
				r := publishedRun()
				r.FinalVerdictRequested = false
				r.NeedsHuman = true
				r.Reason = "legacy needs human"
				return r
			}(),
			wantContains: []string{"needs-human", "不能结束"},
		},
		{
			name: "unrequested old finished wording fully unchanged",
			run: func() engine.RunState {
				r := publishedRun()
				r.FinalVerdictRequested = false
				r.Finished = true
				return r
			}(),
			wantContains: []string{"finished", "不能重复结束"},
		},
		{
			name: "unrequested all packages published stays eligible as before",
			run: func() engine.RunState {
				r := publishedRun()
				r.FinalVerdictRequested = false
				return r
			}(),
			wantEmpty: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runFinishBlockedReason(tc.run)
			if tc.wantEmpty {
				if got != "" {
					t.Fatalf("eligible run 应返回空阻断原因，实际 %q", got)
				}
			} else {
				if got == "" {
					t.Fatal("run 应被阻断，实际返回空")
				}
				for _, want := range tc.wantContains {
					if !strings.Contains(got, want) {
						t.Fatalf("阻断原因缺少 %q：%q", want, got)
					}
				}
			}
			// mapRun 的 CanFinish/FinishReason 必须与同一门禁同源（M3 finish-run 走 runFinishBlockedReason）。
			proj := mapRun(tc.run)
			if tc.wantEmpty {
				if !proj.CanFinish || proj.FinishReason != "" {
					t.Fatalf("mapRun 应 CanFinish=true/FinishReason 空: %+v", proj)
				}
			} else if proj.CanFinish || proj.FinishReason != got {
				t.Fatalf("mapRun 的 CanFinish/FinishReason 必须与 runFinishBlockedReason 同源: proj=%+v reason=%q", proj, got)
			}
		})
	}

	// 终验通过后仅“可结束”，绝不意味着自动 Finished：这里只验证纯 helper / mapRun 与 run 状态未被改。
	passed := publishedRun()
	passed.FinalVerdictOverall = "pass"
	if reason := runFinalVerdictBlockedReason(passed); reason != "" {
		t.Fatalf("pass 后 runFinalVerdictBlockedReason 应为空: %q", reason)
	}
	if passed.Finished {
		t.Fatal("自动终验 helper 不得改 Finished")
	}
	if reason := runFinalVerdictBlockedReason(withRequested(func(r *engine.RunState) {})); reason == "" {
		t.Fatal("requested 且未 pass 时 runFinalVerdictBlockedReason 必须非空")
	}

	// EngineRunResult 暴露真实终验字段（只读映射，不新增 UI 生产字段）。
	res := newEngineRunResult(withRequested(func(r *engine.RunState) {
		r.FinalVerdictOverall = "pass"
		r.FinalVerdictDigest = "digest-p58"
		r.FinalVerdictStepID = "step-final-verdict-run-p58-gate"
	}), EngineRunCompleted)
	if !res.FinalVerdictRequested || res.FinalVerdictOverall != "pass" || res.FinalVerdictDigest != "digest-p58" || res.FinalVerdictStepID != "step-final-verdict-run-p58-gate" {
		t.Fatalf("EngineRunResult 应如实暴露终验状态: %+v", res)
	}
}
