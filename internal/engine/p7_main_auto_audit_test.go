package engine

import (
	"encoding/json"
	"strings"
	"testing"

	"coagents/internal/store"
)

// r107AuditCountByAction 只统计本 run 中 Data.actionId 匹配的 main merge 审计事件。
func r107AuditCountByAction(t *testing.T, st *store.Store, runID, actionID string) int {
	t.Helper()
	js, err := st.ReadEvents(runID)
	if err != nil {
		t.Fatalf("ReadEvents(%s): %v", runID, err)
	}
	n := 0
	for _, rec := range js.Records {
		if rec.Kind != "merge" || !strings.HasPrefix(rec.Body, "main merge ") {
			continue
		}
		var data map[string]any
		if json.Unmarshal(rec.Data, &data) != nil {
			continue
		}
		if id, _ := data["actionId"].(string); id == actionID {
			n++
		}
	}
	return n
}

// TestR107MainMergeAuditBackfilledOnceAndDeduped 回归 reviewer-r107 M-1：库层 MergeMain 在审计点前提前返回
// 错误（或 helper 前置失败）时 merge 审计事件仍由 recordAutoMainMerge 按 ActionID 补记恰一条；重复收尾不
// 重复补记；库层已经写过同 ActionID 事件时绝不二次追加。使用真实 Store/Feed 与持久化路径，不伪造 Git 合并。
func TestR107MainMergeAuditBackfilledOnceAndDeduped(t *testing.T) {
	const runID = "run-r107-audit-backfill"
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.CreateRun(runID, store.Meta{RunID: runID, State: "idle"}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	rs := &RunState{
		ID: runID, SessionID: "sess-audit", State: "idle", CreatedAt: nowUTC(),
		Packages: map[string]*PackageState{}, Steps: map[string]*Step{},
		MissionRef:    "refs/heads/coagents/" + runID + "/mission",
		MainTargetRef: "refs/heads/main", MainBaseHead: "base-oid",
		FinalVerdictStepID: "step-final-verdict-" + runID, FinalVerdictMember: "analyst.analyst",
	}
	// 仅 loop 使用的内存态直接构造一个极小 Engine：recordAutoMainMerge 只依赖 st/feed/runs/persistRun。
	e := &Engine{st: st, feed: NewFeed(st), runs: map[string]*RunState{runID: rs}, ledger: map[string]ledgerEntry{}}

	// 1) 模拟库层在 AppendEvent 之前提前 return：无任何 merge 事件 -> helper 必须补记一条 refused。
	const actionA = "main-auto-test-backfill-A"
	if err := e.recordAutoMainMerge(rs, PublishNeedsHuman, "", "simulated early error before PM audit", false, "", actionA); err != nil {
		t.Fatalf("recordAutoMainMerge backfill: %v", err)
	}
	if got := r107AuditCountByAction(t, st, runID, actionA); got != 1 {
		t.Fatalf("库层审计前提前返回时 helper 应补记恰一条 merge 事件，实际 %d", got)
	}
	ev, _ := st.ReadEvents(runID)
	if len(ev.Records) == 0 || ev.Records[len(ev.Records)-1].Body != "main merge refused" {
		t.Fatalf("补记事件应为 main merge refused，实际 %+v", ev.Records)
	}
	// 2) 同 ActionID 收尾重放（相同状态/原因/告警）：必须识别人工已有事件，不重复追加、feed 幂等。
	if err := e.recordAutoMainMerge(rs, PublishNeedsHuman, "", "simulated early error before PM audit", false, "", actionA); err != nil {
		t.Fatalf("recordAutoMainMerge replay: %v", err)
	}
	if got := r107AuditCountByAction(t, st, runID, actionA); got != 1 {
		t.Fatalf("同 ActionID 重放不得重复 merge 事件，实际 %d", got)
	}
	// 3) 库层正常写到审计点后（模拟已有同 actionId 的 done 事件）：helper 收尾不得再追加。
	const actionB = "main-auto-test-prewritten-B"
	if _, err := st.AppendEvent(runID, store.EventRecord{
		Kind: "merge", Body: "main merge done",
		Data: mustJSON(map[string]any{"actionId": actionB, "status": "done", "commit": "merge-sha"}),
	}); err != nil {
		t.Fatalf("seed PM-style audit: %v", err)
	}
	if err := e.recordAutoMainMerge(rs, PublishMerged, "merge-sha", "", true, "", actionB); err != nil {
		t.Fatalf("recordAutoMainMerge after PM audit: %v", err)
	}
	if got := r107AuditCountByAction(t, st, runID, actionB); got != 1 {
		t.Fatalf("库层已写同 ActionID 事件时不得重复追加，实际 %d", got)
	}
}
