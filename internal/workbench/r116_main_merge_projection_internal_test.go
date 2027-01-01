package workbench

import (
	"testing"

	"coagents/internal/agent"
	"coagents/internal/engine"
)

// TestMapSessionCarriesMainMergeFromFrozenRules 固化冻结会话投影：main 模式来自 FrozenRules.Merge
// （会话的 WorkMerge 仍只取 sess.Merge 的 work 值）；旧/空规则按 ParseFrozenMerge 默认 manual；
// 损坏配置返回空让 UI 不渲染不伪造（fail-closed），不把 main=auto 误报为 manual。
func TestMapSessionCarriesMainMergeFromFrozenRules(t *testing.T) {
	cases := []struct {
		name     string
		merge    string
		rules    string
		wantWork string
		wantMain string
	}{
		{"default legacy empty rules", "manual", "", "manual", "manual"},
		{"manual work manual main", "manual", "work=manual,main=manual", "manual", "manual"},
		{"manual work auto main", "manual", "work=manual,main=auto", "manual", "auto"},
		{"auto work auto main", "auto", "work=auto,main=auto", "auto", "auto"},
		{"shorthand auto keeps main manual", "auto", "auto", "auto", "manual"},
		{"invalid main hides instead of guessing", "manual", "work=manual,main=weird", "manual", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := engine.SessionState{
				ID: "s-1", Dir: `E:\repo`, Frozen: true, DefaultRole: "analyst", Merge: tc.merge,
				FrozenRules: agent.FrozenRules{Merge: tc.rules},
			}
			got := mapSession("s-1", sess, nil)
			if got.WorkMerge != tc.wantWork || got.MainMerge != tc.wantMain {
				t.Fatalf("mapSession WorkMerge/MainMerge = %q/%q, want %q/%q", got.WorkMerge, got.MainMerge, tc.wantWork, tc.wantMain)
			}
		})
	}
}
