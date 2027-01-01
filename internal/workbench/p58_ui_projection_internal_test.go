package workbench

import (
	"testing"

	"coagents/internal/engine"
)

// TestMapRunCarriesFinalVerdictAndMainMerge 固化 workbench 只读投影把 Engine 已校验的终验/主分支合回事实
// 原样映射到 ui.RunProjection，且 AC 名单深拷贝；不新增业务推断（missing/unknown 字段保持零值）。
func TestMapRunCarriesFinalVerdictAndMainMerge(t *testing.T) {
	run := engine.RunState{
		ID: "run-v", State: "finished", Finished: true,
		FinalVerdictRequested: true,
		FinalVerdictMember:    "analyst.dsh",
		FinalVerdictACs:       []string{"AC-1", "AC-2"},
		FinalVerdictStepID:    "step-final-verdict-run-v",
		FinalVerdictOverall:   "pass",
		FinalVerdictDigest:    "2d21ae84591b0f2bb3f96907aea88222ae74589ce019a4592fc4ef87804525e2",
		MainMergeStatus:       "merged",
		MainMergeSHA:          "316ff2a21db7a38916b640d992f18f142985e318",
	}
	p := mapRun(run)
	if !p.FinalVerdictRequested || p.FinalVerdictMember != "analyst.dsh" || len(p.FinalVerdictACs) != 2 ||
		p.FinalVerdictACs[0] != "AC-1" || p.FinalVerdictACs[1] != "AC-2" ||
		p.FinalVerdictStepID != "step-final-verdict-run-v" || p.FinalVerdictOverall != "pass" ||
		p.FinalVerdictDigest != run.FinalVerdictDigest || p.FinalVerdictReason != "" ||
		p.MainMergeStatus != "merged" || p.MainMergeSHA != run.MainMergeSHA || p.MainMergeReason != "" {
		t.Fatalf("mapRun 终验/主分支字段映射不符: %+v", p)
	}
	// 投影不得与 Engine RunState 共享 AC 切片：Engine 后续复用/修改不能污染已返回视图数据。
	run.FinalVerdictACs[0] = "MUTATED"
	if p.FinalVerdictACs[0] != "AC-1" {
		t.Fatalf("mapRun 应深拷贝 FinalVerdictACs，实际被改动: %+v", p.FinalVerdictACs)
	}

	// 未请求/零值 run 不伪造任何终验或合回字段。
	plain := mapRun(engine.RunState{ID: "run-plain", State: "idle"})
	if plain.FinalVerdictRequested || plain.FinalVerdictOverall != "" || plain.FinalVerdictDigest != "" ||
		plain.FinalVerdictStepID != "" || plain.FinalVerdictReason != "" || plain.FinalVerdictMember != "" ||
		len(plain.FinalVerdictACs) != 0 || plain.MainMergeStatus != "" || plain.MainMergeSHA != "" || plain.MainMergeReason != "" {
		t.Fatalf("零值 run 不应映射出终验/合回数据: %+v", plain)
	}
}

// TestMapRunCarriesFinalVerdictFailureAndMainMergeReason 覆盖终验未通过/需人工与主分支合回失败原因原样映射，
// 不把 fail/refused/needs-human 改写成 pass/merged。
func TestMapRunCarriesFinalVerdictFailureAndMainMergeReason(t *testing.T) {
	run := engine.RunState{
		ID: "run-fail", State: "needs-human", NeedsHuman: true,
		FinalVerdictRequested: true,
		FinalVerdictMember:    "analyst.dsh",
		FinalVerdictACs:       []string{"AC-1"},
		FinalVerdictStepID:    "step-final-verdict-run-fail",
		FinalVerdictOverall:   "fail",
		FinalVerdictReason:    "verdict.json overall=fail",
		FinalVerdictDigest:    "abc123",
		MainMergeStatus:       "needs-human",
		MainMergeReason:       "main worktree dirty",
	}
	p := mapRun(run)
	if p.FinalVerdictOverall != "fail" || p.FinalVerdictReason != run.FinalVerdictReason || p.FinalVerdictDigest != "abc123" ||
		p.MainMergeStatus != "needs-human" || p.MainMergeReason != "main worktree dirty" || p.MainMergeSHA != "" {
		t.Fatalf("fail/needs-human 字段必须原样映射: %+v", p)
	}
}
