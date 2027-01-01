package workbench

import (
	"testing"

	"coagents/internal/agent"
	"coagents/internal/engine"
)

// TestMapRunCarriesFinalVerdictItemsWithDeepCopy 固化 workbench 只读投影把 Engine 严格校验后持久化的
// 逐条 AC 判定/证据原文（AC/Pass/Evidence）原样映射并深拷贝；缺失/零值保持为空，不补造、不推断。
func TestMapRunCarriesFinalVerdictItemsWithDeepCopy(t *testing.T) {
	run := engine.RunState{
		ID: "run-items", State: "needs-human", NeedsHuman: true,
		FinalVerdictRequested: true,
		FinalVerdictMember:    "analyst.dsh",
		FinalVerdictACs:       []string{"AC-1", "AC-2"},
		FinalVerdictStepID:    "step-final-verdict-run-items",
		FinalVerdictOverall:   "fail",
		FinalVerdictDigest:    "abc123",
		FinalVerdictItems: []agent.VerdictItem{
			{AC: "AC-1", Pass: true, Evidence: "go test ./... 通过，AC-1 已满足"},
			{AC: "AC-2", Pass: false, Evidence: "缺少模块 B，AC-2 未满足"},
		},
	}
	p := mapRun(run)
	if len(p.FinalVerdictItems) != 2 {
		t.Fatalf("mapRun 应映射 2 条逐条判定: %+v", p.FinalVerdictItems)
	}
	if p.FinalVerdictItems[0].AC != "AC-1" || !p.FinalVerdictItems[0].Pass ||
		p.FinalVerdictItems[0].Evidence != "go test ./... 通过，AC-1 已满足" {
		t.Fatalf("第 1 条判定/证据必须原样映射: %+v", p.FinalVerdictItems[0])
	}
	if p.FinalVerdictItems[1].AC != "AC-2" || p.FinalVerdictItems[1].Pass ||
		p.FinalVerdictItems[1].Evidence != "缺少模块 B，AC-2 未满足" {
		t.Fatalf("第 2 条判定/证据必须原样映射（fail 条目不丢）: %+v", p.FinalVerdictItems[1])
	}
	// 投影不得与 Engine RunState 共享 items 切片/元素：后续复用修改不能污染已返回投影。
	run.FinalVerdictItems[0].AC = "MUTATED"
	run.FinalVerdictItems[0].Pass = false
	run.FinalVerdictItems[0].Evidence = "MUTATED"
	if p.FinalVerdictItems[0].AC != "AC-1" || !p.FinalVerdictItems[0].Pass ||
		p.FinalVerdictItems[0].Evidence != "go test ./... 通过，AC-1 已满足" {
		t.Fatalf("mapRun 必须深拷贝 FinalVerdictItems，实际被污染: %+v", p.FinalVerdictItems[0])
	}

	// 零值/旧数据无 items：不伪造任何逐条判定。
	plain := mapRun(engine.RunState{ID: "run-plain", State: "idle"})
	if len(plain.FinalVerdictItems) != 0 {
		t.Fatalf("缺失 items 的 run 不应映射出逐条判定: %+v", plain.FinalVerdictItems)
	}
}
