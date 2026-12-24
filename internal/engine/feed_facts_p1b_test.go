package engine

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/store"
)

// TestFeedAppendConflictProtectionAndErrorWrapping 验证同 ID 语义相同幂等、语义不同返回 ErrFeedIDConflict
// 且不写行；appendFeedMessage 用 %w 保留根因并记 feed.failed。
func TestFeedAppendConflictProtectionAndErrorWrapping(t *testing.T) {
	st := openFeedTestStore(t)
	feed := NewFeed(st)
	runID := "run-feed-conflict-protect"
	origAt := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	orig := Message{
		ID: "same-id", RunID: runID, Author: AuthorUser, Kind: KindUserInput,
		Body: "原始正文\n保留换行", Refs: []string{"step-1", "detail:" + runID}, At: origAt,
	}
	saved, err := feed.Append(orig)
	if err != nil {
		t.Fatalf("Append orig: %v", err)
	}
	feedPath := filepath.Join(st.RunDir(runID), "feed.jsonl")
	before, err := os.ReadFile(feedPath)
	if err != nil {
		t.Fatalf("read feed before: %v", err)
	}

	// 同语义内容、不同派生字段/时间：幂等返回旧消息，不写行、不改旧值。
	again := saved
	again.At = origAt.Add(3 * time.Hour)
	again.Summary = "另一标题"
	again.CollapseByDefault = false
	got, err := feed.Append(again)
	if err != nil {
		t.Fatalf("同语义同 ID 重放应幂等: %v", err)
	}
	if got.ID != "same-id" || got.Body != orig.Body || !got.At.Equal(origAt) {
		t.Fatalf("同 ID 幂等应返回已有旧消息: %+v", got)
	}
	if after, _ := os.ReadFile(feedPath); !bytes.Equal(before, after) {
		t.Fatal("同语义幂等 Append 不应写文件")
	}

	conflicts := []struct {
		name string
		mut  func(*Message)
	}{
		{"body", func(m *Message) { m.Body = "不同正文" }},
		{"author", func(m *Message) { m.Author = AuthorSystem }},
		{"kind", func(m *Message) { m.Kind = KindSystem }},
		{"role", func(m *Message) { m.Role = "coder" }},
		{"refs", func(m *Message) { m.Refs = []string{"step-1", "detail:" + runID, "event:9"} }},
	}
	for _, tc := range conflicts {
		m := orig
		m.Body = orig.Body
		m.Refs = append([]string(nil), orig.Refs...)
		tc.mut(&m)
		if _, err := feed.Append(m); err == nil {
			t.Fatalf("%s: 同 ID 不同语义必须报错而非静默返回旧消息", tc.name)
		} else if !errors.Is(err, ErrFeedIDConflict) {
			t.Fatalf("%s: 错误必须包装 ErrFeedIDConflict: %v", tc.name, err)
		}
		if after, _ := os.ReadFile(feedPath); !bytes.Equal(before, after) {
			t.Fatalf("%s: 冲突 Append 不得写文件", tc.name)
		}
	}
	if msgs := readFeedProduction(t, st, runID); len(msgs) != 1 || msgs[0].Body != orig.Body {
		t.Fatalf("冲突尝试后消息数量/内容被改: %+v", msgs)
	}

	// appendFeedMessage 对冲突必须保留根因（ErrFeedIDConflict）并写 feed.failed 审计。
	e := &Engine{st: st, feed: feed}
	conflictMsg := Message{ID: "same-id", RunID: runID, Author: AuthorUser, Kind: KindUserInput, Body: "冲突正文", Refs: orig.Refs}
	err = e.appendFeedMessage(&RunState{ID: runID}, conflictMsg, AuthorUser)
	if err == nil || !errors.Is(err, errFeedWrite) || !errors.Is(err, ErrFeedIDConflict) {
		t.Fatalf("appendFeedMessage 必须用 %%w 同时保留 errFeedWrite 与根因 ErrFeedIDConflict: %v", err)
	}
	if e.feedWriteFailures != 1 || e.feedWriteLastError == "" {
		t.Fatalf("feed 写入失败计数/原因未记录: count=%d last=%q", e.feedWriteFailures, e.feedWriteLastError)
	}
	if after, _ := os.ReadFile(feedPath); !bytes.Equal(before, after) {
		t.Fatal("appendFeedMessage 冲突失败不得改写 feed.jsonl")
	}
	js, jerr := st.ReadEvents(runID)
	if jerr != nil {
		t.Fatalf("ReadEvents: %v", jerr)
	}
	foundAudit := false
	for _, rec := range js.Records {
		if rec.Kind == "feed.failed" && strings.Contains(rec.Body, "same-id") {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatal("appendFeedMessage 冲突失败必须留下 feed.failed 审计")
	}
}

// TestFeedReviewApprovedAndAbandonFactIDs 验证不同候选/不同分片内容的 approved 事实与同对象不同
// reason/actor 的 abandon 事实各有不同确定 ID；相同事实重放仍幂等。
func TestFeedReviewApprovedAndAbandonFactIDs(t *testing.T) {
	st := openFeedTestStore(t)
	e := &Engine{st: st, feed: NewFeed(st)}
	runID := "run-feed-fact-ids"
	run := &RunState{ID: runID, Steps: map[string]*Step{}, StepOrder: []string{"w1"}}
	run.Steps["w1"] = &Step{StepSpec: StepSpec{ID: "w1", WorkPackageID: "WP-1"}, Status: StepDone}
	pkg := &PackageState{ID: "WP-1", Assignee: "coder.c1", ActiveStepID: "w1"}
	candA := strings.Repeat("a", 40)
	candB := strings.Repeat("b", 40)
	fragsA := []ReviewFragment{
		{ShardID: "sh-1", Member: "reviewer.main", Artifact: OID(candA), Base: "base-a", RuleDigest: "rule-a", Source: "review", Raw: []byte(`{"verdict":"pass","n":1}`)},
		{ShardID: "sh-2", Member: "reviewer.main", Artifact: OID(candA), Base: "base-a", RuleDigest: "rule-a", Source: "review", Raw: []byte(`{"verdict":"pass","n":2}`)},
	}
	mustAppend := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("feed append failed: %v", err)
		}
	}
	mustAppend(e.feedReviewApproved(run, pkg, fragsA, candA))
	mustAppend(e.feedReviewApproved(run, pkg, fragsA, candB))
	fragsChanged := append([]ReviewFragment(nil), fragsA...)
	fragsChanged[0].Raw = []byte(`{"verdict":"pass","n":9}`)
	mustAppend(e.feedReviewApproved(run, pkg, fragsChanged, candB))
	// 与第二次完全相同的候选+分片事实重放：同 ID/同正文，幂等不增行。
	msgs := readFeedProduction(t, st, runID)
	approvedBefore := 0
	for _, m := range msgs {
		if strings.HasPrefix(m.ID, "feed-system-review-approved-WP-1-r0-") {
			approvedBefore++
		}
	}
	if approvedBefore != 3 {
		t.Fatalf("approved 事实应有 3 条不同消息，实际 %d: %v", approvedBefore, feedMessageIDs(msgs))
	}
	mustAppend(e.feedReviewApproved(run, pkg, fragsA, candB))
	msgs = readFeedProduction(t, st, runID)
	appr := make([]Message, 0, 3)
	for _, m := range msgs {
		if strings.HasPrefix(m.ID, "feed-system-review-approved-WP-1-r0-") {
			appr = append(appr, m)
		}
	}
	if len(appr) != 3 {
		t.Fatalf("approved 重放不得增行: %v", feedMessageIDs(msgs))
	}
	if appr[0].ID == appr[1].ID || appr[1].ID == appr[2].ID || appr[0].ID == appr[2].ID {
		t.Fatalf("不同 approved 事实不得共用 ID: %v / %v / %v", appr[0].ID, appr[1].ID, appr[2].ID)
	}
	if !strings.Contains(appr[0].Body, shortSHA(candA)) || !strings.Contains(appr[1].Body, shortSHA(candB)) || !strings.Contains(appr[2].Body, shortSHA(candB)) {
		t.Fatalf("approved 正文应含真实候选: %q / %q / %q", appr[0].Body, appr[1].Body, appr[2].Body)
	}
	for i, want := range []string{candA, candB, candB} {
		if !feedHasRef(appr[i], "artifact:"+want) {
			t.Fatalf("第 %d 条 approved 应带已核验候选 artifact:%s, refs=%v", i, want, appr[i].Refs)
		}
		feedAssertRefFirst(t, appr[i], "w1")
		if appr[i].Author != AuthorSystem || appr[i].Kind != KindSystem {
			t.Fatalf("approved 必须 system 作者: %+v", appr[i])
		}
	}

	// abandon：同一对象不同 reason/actor 是不同事实；同一决定重放幂等。
	abA := Abandonment{StepID: "w1", TombstoneID: "scope-w1", Reason: "用户放弃等待 A", Actor: "human-1", MemberID: "coder.c1"}
	abReason := abA
	abReason.Reason = "用户放弃等待 B"
	abActor := abA
	abActor.Actor = "human-2"
	mustAppend(e.feedAbandon(run, abA))
	mustAppend(e.feedAbandon(run, abA))
	mustAppend(e.feedAbandon(run, abReason))
	mustAppend(e.feedAbandon(run, abActor))
	msgs = readFeedProduction(t, st, runID)
	abMsgs := make([]Message, 0, 3)
	for _, m := range msgs {
		if strings.HasPrefix(m.ID, "feed-system-abandon-w1-") {
			abMsgs = append(abMsgs, m)
		}
	}
	if len(abMsgs) != 3 {
		t.Fatalf("abandon 事实应有 3 条（同决定重放不增行），实际 %d: %v", len(abMsgs), feedMessageIDs(msgs))
	}
	seenIDs := map[string]bool{}
	for _, m := range abMsgs {
		if seenIDs[m.ID] {
			t.Fatalf("abandon 事实 ID 重复: %s", m.ID)
		}
		seenIDs[m.ID] = true
		if m.Author != AuthorSystem || m.Kind != KindSystem {
			t.Fatalf("abandon 必须 system 作者: %+v", m)
		}
		feedAssertRefFirst(t, m, "w1")
		if !feedHasRef(m, "tombstone:scope-w1") || !feedHasRef(m, "detail:"+runID) {
			t.Fatalf("abandon refs 缺少真实 tombstone/detail: %v", m.Refs)
		}
		for _, r := range m.Refs {
			if strings.HasPrefix(r, "event:") {
				t.Fatalf("abandon refs 不应含随重放变化的事件序号（否则同决定无法幂等）: %v", m.Refs)
			}
		}
	}
	bodies := map[string]bool{}
	for _, m := range abMsgs {
		bodies[m.Body] = true
	}
	if len(bodies) != 3 || !strings.Contains(abMsgs[0].Body, "用户放弃等待 A") || !strings.Contains(abMsgs[1].Body, "用户放弃等待 B") || !strings.Contains(abMsgs[2].Body, "human-2") {
		t.Fatalf("abandon 正文应分别保留真实 reason/actor: %q / %q / %q", abMsgs[0].Body, abMsgs[1].Body, abMsgs[2].Body)
	}
}

// TestEngineFeedInterruptedAlreadyMarkedOnReopen 验证 RecoveryService 已先把步骤持久化为 interrupted
// 时 NewEngine 仍按确定性 ID 补发 system 说明；重复重开不重复、不冲突。
func TestEngineFeedInterruptedAlreadyMarkedOnReopen(t *testing.T) {
	st := openFeedTestStore(t)
	runID := "run-feed-interrupted-persisted"
	if err := st.CreateRun(runID, store.Meta{RunID: runID, State: "need-human"}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	writePersistedRunForRecovery(t, st, RunState{
		ID: runID, SessionID: "sess-int", State: "needs-human",
		Steps: map[string]*Step{
			"s1": {StepSpec: StepSpec{ID: "s1", RunID: runID, MemberID: "coder.c1", RoleID: "coder", Kind: StepKindInitial}, Status: StepInterrupted},
		},
		StepOrder: []string{"s1"},
	})
	e1, err := NewEngine(Config{Store: st, Runner: NoopRunner{}})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if !e1.Projection().Runs[runID].NeedsHuman {
		t.Fatalf("已中断步骤加载后 run 应 needs-human: %+v", e1.Projection().Runs[runID])
	}
	msgs := readFeedProduction(t, st, runID)
	if len(msgs) != 1 {
		t.Fatalf("已持久化 interrupted 步骤应补发 1 条 feed 说明，实际 %v", feedMessageIDs(msgs))
	}
	msg := msgs[0]
	if msg.ID != "feed-system-step-interrupted-s1" || msg.Author != AuthorSystem || msg.Kind != KindSystem {
		t.Fatalf("interrupted 系统消息 ID/作者/类型错误: %+v", msg)
	}
	if !strings.Contains(msg.Body, "处于 interrupted") || !strings.Contains(msg.Body, "禁止自动重跑工具") {
		t.Fatalf("已恢复 interrupted 的系统说明不准确: %q", msg.Body)
	}
	feedAssertRefFirst(t, msg, "s1")
	if err := e1.Close(); err != nil {
		t.Fatalf("Close e1: %v", err)
	}
	// 再次重开：同 ID 已有消息 → 跳过，不重复/不因正文不同冲突。
	e2, err := NewEngine(Config{Store: st, Runner: NoopRunner{}})
	if err != nil {
		t.Fatalf("NewEngine 2: %v", err)
	}
	defer e2.Close()
	msgs2 := readFeedProduction(t, st, runID)
	if len(msgs2) != 1 || msgs2[0].ID != msg.ID || msgs2[0].Body != msg.Body {
		t.Fatalf("第二次重开不得重复/改写 interrupted 消息: %v", feedMessageIDs(msgs2))
	}
}
