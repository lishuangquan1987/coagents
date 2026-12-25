package ui

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"coagents/internal/agent"
)

// m3CardsTestFake 在 m3FakeEngine 上同时实现 M3CardsProvider 与 M3SessionFeedProvider：
// cards 按 sessionID 返回（可注入 nil/错误/重复/空卡），feed 默认权威且为空（可注入错误）。
// M3Cards 故意只复制切片壳、与 fake 存储共享元素内部的指针/切片/映射，用来验证控制器的深拷贝。
type m3CardsTestFake struct {
	*m3FakeEngine
	mu        sync.Mutex
	cards     map[string][]CardView
	cardsErr  error
	cardCalls []string
	feedErr   error
}

func (f *m3CardsTestFake) M3Cards(sessionID string) ([]CardView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cardCalls = append(f.cardCalls, sessionID)
	if f.cardsErr != nil {
		return nil, f.cardsErr
	}
	src := f.cards[sessionID]
	out := make([]CardView, len(src))
	copy(out, src)
	return out, nil
}

func (f *m3CardsTestFake) M3SessionFeed(sessionID string) ([]Message, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.feedErr != nil {
		return nil, false, f.feedErr
	}
	return nil, true, nil
}

func (f *m3CardsTestFake) setCardsFor(sessionID string, cards []CardView) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cards == nil {
		f.cards = map[string][]CardView{}
	}
	f.cards[sessionID] = cards
}

func (f *m3CardsTestFake) setCardsErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cardsErr = err
}

func (f *m3CardsTestFake) setFeedErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.feedErr = err
}

func (f *m3CardsTestFake) cardCallsCopy() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cardCalls...)
}

// m3CardsSwitchFake 模拟真实 Engine：new-session/open-workspace 成功后把活动会话切到新会话
// （新会话没有卡片），同时记录 Submit 的 Kind 以便断言 SelectSession 不触发提交。
type m3CardsSwitchFake struct {
	*m3CardsTestFake
}

func (f *m3CardsSwitchFake) Submit(cmd Command) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, cmd)
	switch cmd.Kind {
	case "new-session":
		f.proj.Sessions = append(f.proj.Sessions, SessionProjection{
			ID: "s-new", Dir: cmd.Workspace, DefaultRole: "analyst",
		})
		f.proj.ActiveSessionID = "s-new"
	case "open-workspace":
		f.proj.Sessions = append(f.proj.Sessions, SessionProjection{
			ID: "s-opened", Dir: cmd.Workspace, DefaultRole: "analyst",
		})
		f.proj.ActiveSessionID = "s-opened"
	}
	return nil
}

const (
	m3P4ActionSentinel  = "执行动作："
	m3P4DraftSentinel   = "草稿内容不应显示"
	m3P4HTMLSentinel    = "<b>不应渲染</b>"
	m3P4SuggestSentinel = "建议不应渲染"
)

// m3P4CardsFixture 每次返回一份全新的五类卡（顺序故意不是 Engine 的固定种类顺序，用于验证保 provider 顺序）。
// Actions/DraftAnswers 填了哨兵值，用于验证「只读事实文本」helper 不展示动作 label 或 provider 草稿：
// merge→merge、approval→approve、abandon→abandon 的 Enabled 危险动作是合法交互（首次点击只打开确认，
// 不直接发送）；review→retry 是 P4d-1 非危险直发动作（不进入确认）；question 的 CanAnswer=false 必须
// 保持只读（可答语义见 m3_p4b_actions_test.go）。
func m3P4CardsFixture() []CardView {
	return []CardView{
		{
			ID: "card-merge-run-1-pkg-a", Kind: CardKindMerge, SessionID: "s1", RunID: "run-1", PackageID: "pkg-a",
			Status: "pending", Blocking: false, Title: "待确认合并", Summary: "候选已登记，等待确认",
			Reason: "合并尚未执行",
			Merge: &MergeCardView{
				PackageID: "pkg-a", CandidateSHA: "cand-merge-sha", ExpectedDigest: "digest-merge",
				Pending: true, ManualOnly: true, MergeCommit: "", Published: false, WorkMode: "manual",
			},
			Actions: []CardButton{{
				Action: "merge", Label: m3P4ActionSentinel + "确认合并", CommandKind: "package.merge",
				Enabled: true, Dangerous: true,
			}},
		},
		{
			ID: "card-q-q-1", Kind: CardKindQuestion, SessionID: "s1", RunID: "run-1", StepID: "step-q", MemberID: "analyst.a1",
			Status: "pending", Blocking: true, Title: "需要澄清", Summary: "2 个问题待回答",
			Reason: "回答后继续原任务",
			Question: &QuestionCard{
				RunID: "run-1", RequestID: "q-1", Digest: "digest-q",
				Questions: []QuestionSpec{
					{ID: "q1", Text: "采用哪个方案？", Options: []string{"方案A", "方案B"}, Blocking: true},
					{ID: "q2", Text: "补充说明？", Blocking: false},
				},
				Answers: map[string]string{},
				CardID:  "card-q-q-1", SessionID: "s1", StepID: "step-q", MemberID: "analyst.a1",
				Status: "pending", CanAnswer: false, AnswerReason: "P4a 只读，回答将在 P4b 接线",
			},
			Actions: []CardButton{{
				Action: "answer", Label: m3P4ActionSentinel + "提交回答", CommandKind: "questions.answer",
				Enabled: false, DisabledReason: "P4a 只读", Dangerous: false,
			}},
			DraftAnswers: map[string]string{"q1": m3P4DraftSentinel},
		},
		{
			ID: "card-abandon-run-1-step-w", Kind: CardKindAbandon, SessionID: "s1", RunID: "run-1", StepID: "step-w", MemberID: "coder.c1",
			Status: "cancelling", Blocking: true, Title: "等待停止证实", Summary: "已请求取消写者",
			Reason: "停止未证实",
			Abandon: &AbandonCardView{
				StepID: "step-w", MemberID: "coder.c1", StepStatus: "cancelling", StopProven: false,
				Abandoned: false, Warning: "取消请求已发出，停止仍待证实", ScopeIntentID: "intent-w",
				UnknownScopes: []string{"src/a.go", "src/b.go"},
			},
			Actions: []CardButton{{
				Action: "abandon", Label: m3P4ActionSentinel + "放弃等待", CommandKind: "stop.abandon",
				Enabled: true, Dangerous: true,
			}},
		},
		{
			ID: "card-review-run-1-pkg-b-incomplete", Kind: CardKindReview, SessionID: "s1", RunID: "run-1", PackageID: "pkg-b",
			Status: "incomplete", Blocking: false, Title: "审阅结论", Summary: "审阅摘要（卡片）",
			Reason: "分片尚未收齐",
			Review: &ReviewCardView{
				ArtifactSHA: "abcdef1234567890", ReviewMember: "reviewer.r1", RuleDigest: "rule-digest-1",
				Verdict: "incomplete", Summary: "审阅摘要（review）", ReviewPassed: false,
				Issues: []agent.Issue{{
					ID: "issue-1", Severity: "blocker", File: "internal/x.go", Line: 12, AC: "AC-1",
					Title: "问题标题", Detail: m3P4HTMLSentinel, Suggestion: m3P4SuggestSentinel,
				}},
				Gate: GateProgressView{
					Known: true, Status: "incomplete", Complete: false, Approved: false,
					Reason:        "缺少 shard-2",
					MissingShards: []string{"shard-2"}, FailedShards: []string{"shard-3"}, HumanShards: []string{"shard-4"},
					Shards: []ShardProgressView{
						{ShardID: "shard-1", Member: "reviewer.r1", RequiredAC: []string{"AC-1"}, State: "valid", Retries: 1, Diagnostic: "通过"},
						{ShardID: "shard-2", Member: "reviewer.r2", RequiredAC: []string{"AC-2", "AC-3"}, State: "missing", Retries: 0, Diagnostic: "尚未提交"},
					},
				},
			},
			Actions: []CardButton{{
				Action: "retry", Label: m3P4ActionSentinel + "重试打回", CommandKind: "rework.retry",
				Enabled: true, Dangerous: false,
			}},
		},
		{
			ID: "card-approval-run-1-pkg-c", Kind: CardKindApproval, SessionID: "s1", RunID: "run-1", PackageID: "pkg-c",
			Status: "need-human", Blocking: true, Title: "待人工复核", Summary: "需人工复核候选",
			Reason: "分片缺失，需人工复核",
			Approval: &ApprovalCardView{
				PackageID: "pkg-c", CandidateSHA: "cand-approval-sha", GateComplete: false,
				GatePass: false, ManualOnly: true, EvidenceRequired: true, BlockerBlocked: false,
			},
			Actions: []CardButton{{
				Action: "approve", Label: m3P4ActionSentinel + "人工复核放行", CommandKind: "manual.approve",
				Enabled: true, Dangerous: true,
			}},
		},
	}
}

func m3P4CardIDs(cards []CardView) []string {
	ids := make([]string, len(cards))
	for i, c := range cards {
		ids[i] = c.ID
	}
	return ids
}

// TestM3ViewUsesCardsProviderOnlyWhenPresent 覆盖 P4a 的 provider 读取语义：
// 有 provider 时全量字段/顺序原样进入 M3View.Cards，空 ID/空卡被过滤、重复 ID 保留首张；
// 读取失败时 Cards 置空且 Notice 带真实错误、不回退旧卡；无 provider（legacy）时 Cards 为空；
// 每次 View 都 fresh 读取 provider，且读取过程不触发任何 Engine.Submit。
func TestM3ViewUsesCardsProviderOnlyWhenPresent(t *testing.T) {
	t.Run("provider present returns fields order dedup and filters empty cards", func(t *testing.T) {
		fixture := m3P4CardsFixture()
		raw := []CardView{
			fixture[0],
			{ID: "   "},
			{},
			{ID: "card-context-only", SessionID: "s1", RunID: "run-1", MemberID: "analyst.a1"},
			fixture[1],
			fixture[1], // 重复 ID：保留首张
			{ID: "card-actions-only", Actions: []CardButton{{Action: "answer", Label: "x"}}},
			fixture[2],
			fixture[3],
			fixture[4],
		}
		eng := &m3CardsTestFake{m3FakeEngine: &m3FakeEngine{proj: m3SessionsTestProjection()}}
		eng.setCardsFor("s1", raw)
		c := NewM3Controller(eng)

		beforeCmds := len(eng.cmds)
		v := c.View()
		if got := len(eng.cmds); got != beforeCmds {
			t.Fatalf("View 读取卡片不得向 Engine.Submit 发命令：before=%d after=%d cmds=%+v", beforeCmds, got, eng.cmds)
		}
		want := m3P4CardsFixture()
		if !reflect.DeepEqual(v.Cards, want) {
			t.Fatalf("View.Cards 必须完整保留 provider 字段与顺序（过滤空卡/空 ID、按 ID 去重保首张）：\n got=%+v\nwant=%+v", v.Cards, want)
		}
		if got := m3P4CardIDs(v.Cards); !reflect.DeepEqual(got, []string{
			"card-merge-run-1-pkg-a", "card-q-q-1", "card-abandon-run-1-step-w",
			"card-review-run-1-pkg-b-incomplete", "card-approval-run-1-pkg-c",
		}) {
			t.Fatalf("卡片顺序必须保持 provider 首次出现顺序（不排序）：%v", got)
		}
		if calls := eng.cardCallsCopy(); !reflect.DeepEqual(calls, []string{"s1"}) {
			t.Fatalf("M3Cards 必须按当前活动会话调用：%v", calls)
		}
		if v.Notice != "" {
			t.Fatalf("正常卡片读取不应产生 Notice：%q", v.Notice)
		}
	})

	t.Run("provider is read fresh and view does not share mutable memory", func(t *testing.T) {
		eng := &m3CardsTestFake{m3FakeEngine: &m3FakeEngine{proj: m3SessionsTestProjection()}}
		eng.setCardsFor("s1", m3P4CardsFixture())
		c := NewM3Controller(eng)

		first := c.View()
		if !reflect.DeepEqual(first.Cards, m3P4CardsFixture()) {
			t.Fatalf("首次 View 应返回完整卡片：%+v", first.Cards)
		}
		// 深度修改调用方拿到的视图：不得污染 provider 存储或后续 View。
		first.Cards[0].ID = "mutated-id"
		first.Cards[0].Merge.CandidateSHA = "mutated"
		first.Cards[0].Actions[0].Enabled = false
		first.Cards[1].Question.Questions[0].Options[0] = "mutated"
		first.Cards[1].Question.Answers["q1"] = "mutated"
		first.Cards[1].DraftAnswers["q1"] = "mutated"
		first.Cards[2].Abandon.UnknownScopes[0] = "mutated"
		first.Cards[3].Review.Issues[0].Title = "mutated"
		first.Cards[3].Review.Gate.MissingShards[0] = "mutated"
		first.Cards[3].Review.Gate.Shards[1].RequiredAC[0] = "mutated"
		first.Cards[4].Approval.CandidateSHA = "mutated"

		if again := c.View().Cards; !reflect.DeepEqual(again, m3P4CardsFixture()) {
			t.Fatalf("修改上一次 View 的卡片不得影响后续 View（必须深拷贝隔离 provider 内存）：\n got=%+v", again)
		}
		// provider 内容变化后再次 View 必须看到新快照，不能缓存旧卡。
		eng.setCardsFor("s1", m3P4CardsFixture()[:1])
		if got := c.View().Cards; len(got) != 1 || got[0].ID != "card-merge-run-1-pkg-a" {
			t.Fatalf("每次 View 都必须 fresh 读取 provider（不缓存旧卡）：%+v", got)
		}
		if calls := eng.cardCallsCopy(); len(calls) != 3 {
			t.Fatalf("每次 View 应各调用一次 M3Cards：%v", calls)
		}
	})

	t.Run("provider error empties cards and surfaces real error in notice", func(t *testing.T) {
		eng := &m3CardsTestFake{m3FakeEngine: &m3FakeEngine{proj: m3SessionsTestProjection()}}
		eng.setCardsFor("s1", m3P4CardsFixture())
		c := NewM3Controller(eng)
		if got := c.View().Cards; len(got) != len(m3P4CardsFixture()) {
			t.Fatalf("前置：首次 View 应有卡片：%+v", got)
		}
		sentinel := errors.New("cards storage unavailable ZZZ")
		eng.setCardsErr(sentinel)
		v := c.View()
		if v.Cards != nil {
			t.Fatalf("provider 报错时 Cards 必须为空，不得回退旧卡：%+v", v.Cards)
		}
		if !strings.Contains(v.Notice, sentinel.Error()) || !strings.Contains(v.Notice, "卡片") {
			t.Fatalf("provider 错误必须保留真实错误并写入 Notice：%q", v.Notice)
		}
		// 错误消失后下一轮 View 恢复 fresh provider 结果，不被旧错误或旧卡粘住。
		eng.setCardsErr(nil)
		again := c.View()
		if !reflect.DeepEqual(again.Cards, m3P4CardsFixture()) {
			t.Fatalf("错误消失后应重新读取到 provider 卡片：%+v", again.Cards)
		}
		if again.Notice != "" {
			t.Fatalf("卡片读取成功后不应残留错误提示：%q", again.Notice)
		}
	})

	t.Run("provider empty or only invalid cards is not an error", func(t *testing.T) {
		eng := &m3CardsTestFake{m3FakeEngine: &m3FakeEngine{proj: m3SessionsTestProjection()}}
		c := NewM3Controller(eng)
		if v := c.View(); v.Cards != nil || v.Notice != "" {
			t.Fatalf("provider 返回 nil 卡片应得到空 Cards 且无错误：cards=%+v notice=%q", v.Cards, v.Notice)
		}
		eng.setCardsFor("s1", []CardView{
			{ID: ""},
			{ID: "card-context-only", SessionID: "s1", RunID: "run-1"},
			{ID: "card-actions-only", Actions: []CardButton{{Action: "answer", Label: "x"}}},
		})
		v := c.View()
		if v.Cards != nil || v.Notice != "" {
			t.Fatalf("只含空卡/空 ID 时也应得到空 Cards 且不报错：cards=%+v notice=%q", v.Cards, v.Notice)
		}
	})

	t.Run("no cards provider keeps legacy view and cards empty", func(t *testing.T) {
		eng := &m3FakeEngine{proj: m3SessionsTestProjection()}
		if _, ok := any(eng).(M3CardsProvider); ok {
			t.Fatal("m3FakeEngine 不应实现 M3CardsProvider")
		}
		c := NewM3Controller(eng)
		v := c.View()
		if v.Cards != nil {
			t.Fatalf("无 provider 的 legacy 引擎 Cards 必须为空：%+v", v.Cards)
		}
		if v.ActiveSessionID != "s1" || v.Notice != "" {
			t.Fatalf("无 provider 不应改变既有活动会话/提示：active=%q notice=%q", v.ActiveSessionID, v.Notice)
		}
	})

	t.Run("card error merges with local and feed notices in order", func(t *testing.T) {
		eng := &m3CardsTestFake{m3FakeEngine: &m3FakeEngine{proj: m3SessionsTestProjection()}}
		eng.setCardsFor("s1", m3P4CardsFixture())
		eng.setFeedErr(errors.New("feed boom FFF"))
		c := NewM3Controller(eng)
		// 触发一个本地 notice，验证三种来源的合并与顺序：local → feed → cards。
		if err := c.SelectSession("s-missing"); err == nil {
			t.Fatal("前置：未知会话应报错")
		}
		eng.setCardsErr(errors.New("cards boom CCC"))
		v := c.View()
		if v.Cards != nil {
			t.Fatalf("卡片错误时 Cards 必须为空：%+v", v.Cards)
		}
		for _, want := range []string{"未找到会话", "s-missing", "feed boom FFF", "cards boom CCC"} {
			if !strings.Contains(v.Notice, want) {
				t.Fatalf("合并后的 Notice 应包含 %q：%q", want, v.Notice)
			}
		}
		localIdx := strings.Index(v.Notice, "未找到会话")
		feedIdx := strings.Index(v.Notice, "feed boom FFF")
		cardsIdx := strings.Index(v.Notice, "cards boom CCC")
		if localIdx < 0 || feedIdx < localIdx || cardsIdx < feedIdx {
			t.Fatalf("Notice 合并顺序应为本地 → feed → 卡片：%q", v.Notice)
		}
	})
}

// TestM3CardsClearedOnSessionSwitch 覆盖会话切换与新建/打开工作区后卡片不串会话：
// SelectSession 后只显示新活动会话的卡片（切回重新获取）；未知/消失会话不切换状态、不清当前卡；
// NewSession/OpenWorkspace 成功后旧卡不再出现；失败的 OpenWorkspace 不清当前卡。
func TestM3CardsClearedOnSessionSwitch(t *testing.T) {
	fixtureA := m3P4CardsFixture()
	cardB := CardView{
		ID: "card-q-s2", Kind: CardKindQuestion, SessionID: "s2", RunID: "run-2", StepID: "step-s2", MemberID: "analyst.b1",
		Status: "pending", Title: "B 会话问题", Summary: "B 的只读卡片",
		Question: &QuestionCard{
			RunID: "run-2", RequestID: "q-s2", Digest: "digest-s2",
			Questions: []QuestionSpec{{ID: "bq1", Text: "B 的问题？"}},
			Status:    "pending", CardID: "card-q-s2", SessionID: "s2",
		},
	}
	eng := &m3CardsSwitchFake{m3CardsTestFake: &m3CardsTestFake{
		m3FakeEngine: &m3FakeEngine{proj: m3SessionsTestProjection()},
	}}
	eng.setCardsFor("s1", fixtureA)
	eng.setCardsFor("s2", []CardView{cardB})
	c := NewM3Controller(eng)

	v := c.View()
	if v.ActiveSessionID != "s1" || !reflect.DeepEqual(v.Cards, m3P4CardsFixture()) {
		t.Fatalf("前置：A 会话应显示 A 的卡片：active=%q cards=%+v", v.ActiveSessionID, v.Cards)
	}
	cmdsBefore := len(eng.cmds)

	if err := c.SelectSession("s2"); err != nil {
		t.Fatalf("SelectSession(s2): %v", err)
	}
	if got := len(eng.cmds); got != cmdsBefore {
		t.Fatalf("SelectSession 是纯本地导航，不得调用 Engine.Submit：before=%d after=%d cmds=%+v", cmdsBefore, got, eng.cmds)
	}
	v = c.View()
	if v.ActiveSessionID != "s2" || !reflect.DeepEqual(v.Cards, []CardView{cardB}) {
		t.Fatalf("切到 B 后只能显示 B 的卡片：active=%q cards=%+v", v.ActiveSessionID, v.Cards)
	}
	if got := m3CardDisplayText(v.Cards[0]); strings.Contains(got, "A 会话") || strings.Contains(m3CardDisplayText(m3P4CardsFixture()[0]), "B 的问题") {
		t.Fatalf("B 的卡片不得泄漏 A 的内容：%q", got)
	}
	for _, card := range v.Cards {
		if card.SessionID != "s2" {
			t.Fatalf("切换后不得保留 A 的卡片（SessionID 不匹配）：%+v", card)
		}
	}

	// 同一活动会话的再次选择是 no-op，卡片保持 B。
	if err := c.SelectSession("s2"); err != nil {
		t.Fatalf("SelectSession(s2) 同 active: %v", err)
	}
	if got := c.View(); got.ActiveSessionID != "s2" || !reflect.DeepEqual(got.Cards, []CardView{cardB}) {
		t.Fatalf("同 active 的 SelectSession 不应改变卡片状态：active=%q cards=%+v", got.ActiveSessionID, got.Cards)
	}

	// 切回 A：重新从 provider 获取 A 的卡片。
	if err := c.SelectSession("s1"); err != nil {
		t.Fatalf("SelectSession(s1): %v", err)
	}
	if got := c.View(); got.ActiveSessionID != "s1" || !reflect.DeepEqual(got.Cards, m3P4CardsFixture()) {
		t.Fatalf("切回 A 应重新获取 A 的卡片：active=%q cards=%+v", got.ActiveSessionID, got.Cards)
	}

	// 未知会话：不切换、不清当前卡，只提示错误。
	if err := c.SelectSession("s-missing"); err == nil {
		t.Fatal("未知会话必须报错")
	}
	v = c.View()
	if v.ActiveSessionID != "s1" || !reflect.DeepEqual(v.Cards, m3P4CardsFixture()) {
		t.Fatalf("未知会话不得切换状态或清空当前卡片：active=%q cards=%+v", v.ActiveSessionID, v.Cards)
	}
	if !strings.Contains(v.Notice, "未找到会话") {
		t.Fatalf("未知会话应在 Notice 中提示：%q", v.Notice)
	}

	// 会话在两次读取之间消失（已失效 ID）：同样不切换、不清当前卡。
	eng.mu.Lock()
	kept := make([]SessionProjection, 0, len(eng.proj.Sessions))
	for _, sess := range eng.proj.Sessions {
		if sess.ID != "s2" {
			kept = append(kept, sess)
		}
	}
	eng.proj.Sessions = kept
	eng.mu.Unlock()
	if err := c.SelectSession("s2"); err == nil {
		t.Fatal("已失效会话必须报错")
	}
	v = c.View()
	if v.ActiveSessionID != "s1" || !reflect.DeepEqual(v.Cards, m3P4CardsFixture()) {
		t.Fatalf("已失效会话不得切换状态或清空当前卡片：active=%q cards=%+v", v.ActiveSessionID, v.Cards)
	}
	if !strings.Contains(v.Notice, `"s2"`) {
		t.Fatalf("已失效会话应在 Notice 中指出目标 ID：%q", v.Notice)
	}

	// NewSession：活动会话切到无卡的新会话，旧卡不残留；切回 A 重新获取。
	if err := c.NewSession(); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	v = c.View()
	if v.ActiveSessionID == "" || v.ActiveSessionID == "s1" {
		t.Fatalf("NewSession 后应切到新会话：%q", v.ActiveSessionID)
	}
	if v.Cards != nil {
		t.Fatalf("NewSession 后的无卡新会话不得残留旧卡：%+v", v.Cards)
	}
	if calls := eng.cardCallsCopy(); len(calls) == 0 || calls[len(calls)-1] != v.ActiveSessionID {
		t.Fatalf("NewSession 后应使用新活动会话调用 M3Cards：calls=%v active=%q", calls, v.ActiveSessionID)
	}
	if err := c.SelectSession("s1"); err != nil {
		t.Fatalf("NewSession 后切回 A：%v", err)
	}
	if got := c.View(); got.ActiveSessionID != "s1" || !reflect.DeepEqual(got.Cards, m3P4CardsFixture()) {
		t.Fatalf("NewSession 后切回 A 应重新获取 A 的卡片：active=%q cards=%+v", got.ActiveSessionID, got.Cards)
	}

	// 失败的 OpenWorkspace（非 Git 目录）不清当前卡、不切会话。
	badPath := filepath.Join(t.TempDir(), "not-a-repo")
	if err := c.OpenWorkspace(badPath); err != nil {
		t.Fatalf("M1 OpenWorkspace 无效目录以提示返回 nil：%v", err)
	}
	v = c.View()
	if v.ActiveSessionID != "s1" || !reflect.DeepEqual(v.Cards, m3P4CardsFixture()) {
		t.Fatalf("失败的 OpenWorkspace 不得切换或清空当前卡片：active=%q cards=%+v", v.ActiveSessionID, v.Cards)
	}
	if !strings.Contains(v.Notice, "目录不存在") {
		t.Fatalf("失败的 OpenWorkspace 应保留真实提示：%q", v.Notice)
	}

	// 成功的 OpenWorkspace 切到新会话：旧卡不残留；再切回 A 重新获取。
	repo := initGitRepo(t)
	if err := c.OpenWorkspace(repo); err != nil {
		t.Fatalf("OpenWorkspace(repo): %v", err)
	}
	v = c.View()
	if v.ActiveSessionID == "" || v.ActiveSessionID == "s1" {
		t.Fatalf("OpenWorkspace 后应切到新会话：%q", v.ActiveSessionID)
	}
	if v.Cards != nil {
		t.Fatalf("OpenWorkspace 后的无卡会话不得残留旧卡：%+v", v.Cards)
	}
	if calls := eng.cardCallsCopy(); len(calls) == 0 || calls[len(calls)-1] != v.ActiveSessionID {
		t.Fatalf("OpenWorkspace 后应使用新活动会话调用 M3Cards：calls=%v active=%q", calls, v.ActiveSessionID)
	}
	if err := c.SelectSession("s1"); err != nil {
		t.Fatalf("OpenWorkspace 后切回 A：%v", err)
	}
	if got := c.View(); got.ActiveSessionID != "s1" || !reflect.DeepEqual(got.Cards, m3P4CardsFixture()) {
		t.Fatalf("OpenWorkspace 后切回 A 应重新获取 A 的卡片：active=%q cards=%+v", got.ActiveSessionID, got.Cards)
	}
}

// TestM3CardsReadOnlyTextNeverClaimsUnprovenState 用纯文案 helper 检查只读渲染不承诺未知/未成立的状态：
// Gate.Known=false 只显示未知说明（忽略伪造的已收齐字段与分片）；Published=false 不称已合并/已发布；
// StopProven=false 显示写域阻断警告；ReviewPassed=false 不称审查通过；Actions/DraftAnswers 不被展示。
func TestM3CardsReadOnlyTextNeverClaimsUnprovenState(t *testing.T) {
	t.Run("unknown gate never shows counts collected shards or approved status", func(t *testing.T) {
		card := m3P4CardsFixture()[3]
		card.Review.ReviewPassed = false
		card.Review.Verdict = "incomplete"
		// 故意塞入与 Known=false 矛盾的字段：渲染必须忽略它们，只给未知说明 + Reason。
		card.Review.Gate = GateProgressView{
			Known: false, Status: "approved", Complete: true, Approved: true,
			Reason:        "重启后 ReviewGate 内存丢失",
			MissingShards: []string{"SECRET-MISSING-SHARD"},
			Shards: []ShardProgressView{
				{ShardID: "SECRET-SHARD-ID", Member: "secret-member", RequiredAC: []string{"SECRET-AC"}, State: "valid", Retries: 2, Diagnostic: "SECRET-DIAG"},
				{ShardID: "SECRET-SHARD-2", Member: "secret-member-2", State: "valid", Retries: 1},
			},
		}
		text := m3CardDisplayText(card)
		if !strings.Contains(text, m3CardGateUnknownText) {
			t.Fatalf("Known=false 必须显示未知文案 %q：\n%s", m3CardGateUnknownText, text)
		}
		for _, banned := range []string{
			"0/2", "已收齐", "分片裁定：", "分片收齐：是", "通过：是",
			"SECRET-SHARD", "secret-member", "SECRET-AC", "SECRET-DIAG", "SECRET-MISSING-SHARD",
			"approved", "审阅已通过", "审查通过",
		} {
			if strings.Contains(text, banned) {
				t.Fatalf("Known=false 不得显示 %q（不得显示计数/已收齐/伪造状态或分片）：\n%s", banned, text)
			}
		}
		if !strings.Contains(text, "分片说明：重启后 ReviewGate 内存丢失") {
			t.Fatalf("Known=false 仍应保留真实 Reason：\n%s", text)
		}
	})

	t.Run("known incomplete gate shows real progress and issues", func(t *testing.T) {
		card := m3P4CardsFixture()[3]
		text := m3CardDisplayText(card)
		for _, want := range []string{
			"ArtifactSHA：abcdef1234567890",
			"审阅成员：reviewer.r1",
			"规则摘要：rule-digest-1",
			"审阅摘要：审阅摘要（review）",
			"结论：incomplete",
			"审阅问题：blocker | internal/x.go:12 | 问题标题 | AC=AC-1",
			"分片裁定：incomplete（收齐：否，通过：否）",
			"分片说明：缺少 shard-2",
			"缺失分片：shard-2",
			"失败分片：shard-3",
			"待人工分片：shard-4",
			"分片 shard-1 · member=reviewer.r1 · state=valid · AC=AC-1 · retries=1 · 诊断=通过",
			"分片 shard-2 · member=reviewer.r2 · state=missing · AC=AC-2,AC-3 · retries=0 · 诊断=尚未提交",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("Known=true 的审阅卡应显示 %q：\n%s", want, text)
			}
		}
		for _, banned := range []string{"已收齐", "0/2", "审查通过", "审阅已通过（历史结论）", m3P4HTMLSentinel, m3P4SuggestSentinel, m3P4ActionSentinel} {
			if strings.Contains(text, banned) {
				t.Fatalf("未成立/不可展示的内容不应出现 %q：\n%s", banned, text)
			}
		}
	})

	t.Run("known complete gate and passed review are shown as true only when true", func(t *testing.T) {
		card := m3P4CardsFixture()[3]
		card.Status = "approved"
		card.Review.Verdict = "pass"
		card.Review.ReviewPassed = true
		card.Review.Gate = GateProgressView{
			Known: true, Status: "approved", Complete: true, Approved: true, Reason: "全部分片通过",
			Shards: []ShardProgressView{{ShardID: "shard-1", Member: "reviewer.r1", State: "valid", Retries: 0}},
		}
		text := m3CardDisplayText(card)
		for _, want := range []string{
			"分片裁定：approved（收齐：是，通过：是）",
			"结论：pass",
			"审阅已通过（历史结论）",
			"分片 shard-1 · member=reviewer.r1 · state=valid · retries=0",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("真实收齐/通过时应显示 %q：\n%s", want, text)
			}
		}
	})

	t.Run("unpublished merge never claims merged and shows unregistered pending reason", func(t *testing.T) {
		card := m3P4CardsFixture()[0]
		card.Reason = "尚未登记待验收候选，P4c 接线"
		card.Merge = &MergeCardView{PackageID: "pkg-a", Pending: false, ManualOnly: true, WorkMode: "manual"}
		text := m3CardDisplayText(card)
		for _, want := range []string{
			"CandidateSHA：（未提供）", "ExpectedDigest：未登记", "待验收候选已登记：否",
			"ManualOnly：是", "WorkMode：manual", "合并状态：尚未发布",
			"原因：尚未登记待验收候选，P4c 接线",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("未发布/未登记合并卡应显示 %q：\n%s", want, text)
			}
		}
		for _, banned := range []string{"已合并", "已发布", "MergeCommit", m3P4ActionSentinel} {
			if strings.Contains(text, banned) {
				t.Fatalf("Published=false 不得显示 %q：\n%s", banned, text)
			}
		}
	})

	t.Run("published merge shows merge commit and pending fields", func(t *testing.T) {
		card := m3P4CardsFixture()[0]
		card.Merge.Published = true
		card.Merge.MergeCommit = "merge-commit-xyz"
		text := m3CardDisplayText(card)
		for _, want := range []string{
			"CandidateSHA：cand-merge-sha", "ExpectedDigest：digest-merge",
			"待验收候选已登记：是", "ManualOnly：是", "WorkMode：manual",
			"合并状态：已发布", "MergeCommit：merge-commit-xyz",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("已发布合并卡应显示 %q：\n%s", want, text)
			}
		}
		if strings.Contains(text, "尚未发布") || strings.Contains(text, m3P4ActionSentinel) {
			t.Fatalf("已发布卡不应再显示未发布或动作：\n%s", text)
		}
	})

	t.Run("unproven stop warns that write scope stays blocked", func(t *testing.T) {
		card := m3P4CardsFixture()[2]
		text := m3CardDisplayText(card)
		for _, want := range []string{
			"StepID：step-w", "MemberID：coder.c1", "步骤状态：cancelling",
			"停止已证实：否", "已放弃等待：否", "停止未证实，写域仍阻断",
			"警告：取消请求已发出，停止仍待证实", "ScopeIntentID：intent-w",
			"未知写域：src/a.go、src/b.go",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("未证实停止的 abandon 卡应显示 %q：\n%s", want, text)
			}
		}
		for _, banned := range []string{"停止已证实：是", "安全停止", m3P4ActionSentinel} {
			if strings.Contains(text, banned) {
				t.Fatalf("StopProven=false 不得显示 %q：\n%s", banned, text)
			}
		}
	})

	t.Run("proven stop and abandoned warning are read only", func(t *testing.T) {
		card := m3P4CardsFixture()[2]
		card.Abandon.StopProven = true
		card.Abandon.Abandoned = true
		card.Abandon.Warning = "已放弃等待：保留墓碑与写域阻断"
		text := m3CardDisplayText(card)
		for _, want := range []string{
			"停止已证实：是", "已放弃等待：是", "警告：已放弃等待：保留墓碑与写域阻断",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("已证实停止/已放弃应显示 %q：\n%s", want, text)
			}
		}
		if strings.Contains(text, "停止未证实，写域仍阻断") || strings.Contains(text, m3P4ActionSentinel) {
			t.Fatalf("StopProven=true 不应显示未证实警告或动作：\n%s", text)
		}
	})

	t.Run("approval shows candidate gate flags evidence manual-only and blocker", func(t *testing.T) {
		card := m3P4CardsFixture()[4]
		text := m3CardDisplayText(card)
		for _, want := range []string{
			"PackageID：pkg-c", "CandidateSHA：cand-approval-sha",
			"分片收齐：否", "分片通过：否", "ManualOnly：是", "需人工复核证据：是",
			"存在阻塞性审阅问题：否", "原因：分片缺失，需人工复核",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("approval 卡应显示 %q：\n%s", want, text)
			}
		}
		if strings.Contains(text, m3P4ActionSentinel) || strings.Contains(text, "人工复核不可绕过") {
			t.Fatalf("approval 只读卡不应显示动作或未成立的 blocker 文案：\n%s", text)
		}
		card.Approval.BlockerBlocked = true
		text = m3CardDisplayText(card)
		if !strings.Contains(text, "存在阻塞性审阅问题：是") || !strings.Contains(text, "存在阻塞项：人工复核不可绕过") {
			t.Fatalf("BlockerBlocked=true 应如实提示不可绕过：\n%s", text)
		}
	})

	t.Run("question with CanAnswer false stays read-only and never creates P4b inputs or actions", func(t *testing.T) {
		card := m3P4CardsFixture()[1]
		text := m3CardDisplayText(card)
		for _, want := range []string{
			"问题", "待回答", "阻塞", "2 个问题待回答",
			"[q1] 采用哪个方案？（阻塞）", "选项（只读）：方案A / 方案B",
			"[q2] 补充说明？", "原因：回答后继续原任务",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("question 卡应只读显示 %q：\n%s", want, text)
			}
		}
		for _, banned := range []string{
			m3P4ActionSentinel, "提交回答", "输入框", m3P4DraftSentinel,
		} {
			if strings.Contains(text, banned) {
				t.Fatalf("CanAnswer=false 的问题卡只读文本不得显示动作 label/输入/草稿 %q：\n%s", banned, text)
			}
		}
		// P4b 语义：CanAnswer=false（即使只有 disabled 的 answer 动作）不得渲染可答控件，且只读文本
		// helper 永远不承担交互；可答控件只在 m3QuestionAnswerable=true 时由 renderM3QuestionControls 创建。
		if ok, why := m3QuestionAnswerable(card); ok || !strings.Contains(why, "P4a") {
			t.Fatalf("CanAnswer=false 的问题卡不得可答，应展示 AnswerReason：ok=%v why=%q", ok, why)
		}
		if got := m3CardRenderActions(card); len(got) != 0 {
			t.Fatalf("问题卡的 answer 不得渲染为额外动作按钮（只由提交控件承载）：%+v", got)
		}
		// 同一张卡改成 P4b 合法可答状态后，控制器谓词放行，但仍不额外渲染 answer 动作按钮；
		// 实际输入/提交控件由 renderM3QuestionControls（OnChange→SetCardAnswer、OnClick→SubmitCardAnswer）
		// 渲染，交互路径由 m3_p4b_actions_test.go 的 fake CardCommandSink 覆盖。
		answerable := m3P4CardsFixture()[1]
		answerable.Question.CanAnswer = true
		answerable.Question.AnswerReason = ""
		answerable.Actions[0].Enabled = true
		answerable.Actions[0].DisabledReason = ""
		answerable.DraftAnswers = nil
		if ok, why := m3QuestionAnswerable(answerable); !ok {
			t.Fatalf("pending+CanAnswer=true+answer enabled 应可回答：%s", why)
		}
		if got := m3CardRenderActions(answerable); len(got) != 0 {
			t.Fatalf("可答问题卡的 answer 不应重复渲染为动作按钮：%+v", got)
		}
		if got := m3CardDisplayText(answerable); strings.Contains(got, m3P4ActionSentinel) {
			t.Fatalf("只读文本 helper 不得因可答而包含动作 label：\n%s", got)
		}

		card.Question.Answered = true
		card.Question.Status = "answered"
		card.Status = "answered"
		card.Question.AnswerReason = "问题已回答，仅只读展示"
		card.Question.Answers = map[string]string{"q1": "方案A", "q2": "补充说明原文", "extra": "额外回答"}
		card.DraftAnswers = map[string]string{"q1": "DRAFT-IGNORED"}
		text = m3CardDisplayText(card)
		for _, want := range []string{
			"已回答", "  已答：方案A", "  已答：补充说明原文", "已答 extra：额外回答",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("已答问题应只读显示 %q：\n%s", want, text)
			}
		}
		if strings.Contains(text, "DRAFT-IGNORED") || strings.Contains(text, m3P4ActionSentinel) {
			t.Fatalf("回答只读展示不得混入草稿或动作：\n%s", text)
		}
		if ok, why := m3QuestionAnswerable(card); ok || !strings.Contains(why, "已回答") {
			t.Fatalf("answered 卡不得再可答：ok=%v why=%q", ok, why)
		}
		if got := m3CardRenderActions(card); len(got) != 0 {
			t.Fatalf("answered 问题卡不得渲染任何 P4b 动作：%+v", got)
		}
	})

	t.Run("question with no payload shows reason and empty card says so without faking", func(t *testing.T) {
		noPayload := CardView{
			ID: "card-q-nopayload", Kind: CardKindQuestion, Status: "pending", Title: "问题卡",
			Reason: "尚未提供问题原文",
		}
		text := m3CardDisplayText(noPayload)
		if !strings.Contains(text, "原因：尚未提供问题原文") {
			t.Fatalf("无题时应显示真实 Reason：\n%s", text)
		}
		if strings.Contains(text, "已答") || strings.Contains(text, "未提供问题内容") {
			t.Fatalf("无题负载时不得合成问题或回答：\n%s", text)
		}
		empty := CardView{
			ID: "card-q-empty", Kind: CardKindQuestion, Status: "pending", Title: "问题卡",
			Question: &QuestionCard{Status: "pending"},
		}
		if got := m3CardDisplayText(empty); !strings.Contains(got, "未提供问题内容") {
			t.Fatalf("空问题列表且无 Reason 时应如实说明未提供问题内容：\n%s", got)
		}
	})

	t.Run("actions drafts and html detail never leak into read-only text", func(t *testing.T) {
		for _, card := range m3P4CardsFixture() {
			text := m3CardDisplayText(card)
			for _, banned := range []string{m3P4ActionSentinel, m3P4DraftSentinel, m3P4HTMLSentinel, m3P4SuggestSentinel, "javascript:"} {
				if strings.Contains(text, banned) {
					t.Fatalf("卡片 %s 的只读文本不得包含 %q：\n%s", card.ID, banned, text)
				}
			}
			// 各卡型只渲染唯一已接线动作：merge→merge、approval→approve、abandon→abandon（危险，首次
			// 点击只打开确认）；review→retry（P4d-1 非危险直发）；question 没有可渲染的卡片动作按钮。
			actions := m3CardRenderActions(card)
			want := map[string]struct {
				action, kind string
				dangerous    bool
			}{
				"card-merge-run-1-pkg-a":             {"merge", "package.merge", true},
				"card-approval-run-1-pkg-c":          {"approve", "manual.approve", true},
				"card-abandon-run-1-step-w":          {"abandon", "stop.abandon", true},
				"card-review-run-1-pkg-b-incomplete": {"retry", "rework.retry", false},
			}
			if exp, ok := want[card.ID]; ok {
				if len(actions) != 1 || actions[0].Action != exp.action || actions[0].CommandKind != exp.kind || actions[0].Dangerous != exp.dangerous {
					t.Fatalf("卡片 %s 应渲染唯一的 %s 入口（dangerous=%v）：%+v", card.ID, exp.action, exp.dangerous, actions)
				}
				continue
			}
			if len(actions) != 0 {
				t.Fatalf("卡片 %s 不应渲染任何可交互动作：%+v", card.ID, actions)
			}
		}
		// P4b 起 provider 草稿由 View overlay 后供回答控件显示，但绝不能被当成持久 Answers 展示；
		// 只读文本 helper 仍不读取 DraftAnswers。
		card := m3P4CardsFixture()[1]
		card.DraftAnswers = map[string]string{"q1": "P4B-DRAFT-SENTINEL"}
		if got := m3CardDisplayText(card); strings.Contains(got, "P4B-DRAFT-SENTINEL") {
			t.Fatalf("只读文本 helper 不得展示草稿：\n%s", got)
		}
	})

	t.Run("titles and tags fall back by kind and mark blocking", func(t *testing.T) {
		cases := map[string]string{
			CardKindQuestion: "问题卡", CardKindReview: "审阅结论", CardKindApproval: "人工复核",
			CardKindMerge: "合并确认", CardKindAbandon: "等待停止证实", "": "卡片",
		}
		for kind, want := range cases {
			if got := m3CardTitle(CardView{ID: "c", Kind: kind}); got != want {
				t.Fatalf("kind=%q 标题兜底应为 %q，got=%q", kind, want, got)
			}
		}
		if got := m3CardTitle(CardView{ID: "c", Kind: CardKindQuestion, Title: "自定义标题"}); got != "自定义标题" {
			t.Fatalf("Card.Title 非空时应优先使用：%q", got)
		}
		tags := m3CardTags(CardView{ID: "c", Kind: CardKindQuestion, Status: "pending", Blocking: true})
		var labels []string
		for _, tag := range tags {
			labels = append(labels, tag.Label)
			if tag.Color == nil {
				t.Fatalf("标签 %q 必须带语义颜色", tag.Label)
			}
		}
		if !reflect.DeepEqual(labels, []string{"问题", "待回答", "阻塞"}) {
			t.Fatalf("question 卡应按 Kind/状态/Blocking 生成标签：%v", labels)
		}
		reviewTags := m3CardTags(CardView{ID: "r", Kind: CardKindReview, Review: &ReviewCardView{Verdict: "incomplete"}})
		if len(reviewTags) < 2 || reviewTags[1].Label != "结论：incomplete" {
			t.Fatalf("review 卡应带结论标签：%+v", reviewTags)
		}
	})

	t.Run("render guard only true when cards exist", func(t *testing.T) {
		if m3ShouldRenderCards(nil) || m3ShouldRenderCards([]CardView{}) {
			t.Fatal("无卡时不得渲染卡片区/空占位")
		}
		if !m3ShouldRenderCards([]CardView{{ID: "card-any"}}) {
			t.Fatal("有卡片时应渲染卡片区")
		}
	})
}
