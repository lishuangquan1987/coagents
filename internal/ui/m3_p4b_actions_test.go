package ui

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// m3P4bFake 在 m3CardsSwitchFake 之上实现 CardCommandSink：记录每次卡片命令及其 ctx，
// 默认返回 Accepted=true（不改变 provider 的卡片），测试可注入拒绝/错误/告警回执。
// 它同时保留 M3CardsProvider / 权威空 feed / 会话切换（NewSession/OpenWorkspace）行为。
type m3P4bFake struct {
	*m3CardsSwitchFake
	mu       sync.Mutex
	commands []CardCommand
	respond  func(cmd CardCommand) (CardCommandResult, error)
	// cardsHook 在 M3Cards 读取完成、返回给 controller 之前执行；用于在 ConfirmCardAction
	// 「取初始快照 → 重读最新 View → 调用 sink」之间模拟用户改原因/取消确认（覆盖发送前重校验分支）。
	cardsHook func()
}

func newM3P4bFake(cards ...CardView) *m3P4bFake {
	f := &m3P4bFake{m3CardsSwitchFake: &m3CardsSwitchFake{m3CardsTestFake: &m3CardsTestFake{
		m3FakeEngine: &m3FakeEngine{proj: m3SessionsTestProjection()},
	}}}
	f.setCardsFor("s1", cards)
	return f
}

// M3Cards 覆盖嵌入 fake 的 M3Cards：先按会话读卡，再执行一次性测试钩子（若设置）。
func (f *m3P4bFake) M3Cards(sessionID string) ([]CardView, error) {
	f.mu.Lock()
	hook := f.cardsHook
	f.mu.Unlock()
	cards, err := f.m3CardsSwitchFake.M3Cards(sessionID)
	if hook != nil {
		hook()
	}
	return cards, err
}

func (f *m3P4bFake) setCardsHook(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cardsHook = fn
}

func (f *m3P4bFake) SubmitCardCommand(_ context.Context, cmd CardCommand) (CardCommandResult, error) {
	f.mu.Lock()
	f.commands = append(f.commands, cmd)
	respond := f.respond
	f.mu.Unlock()
	if respond != nil {
		res, err := respond(cmd)
		if res.CommandID == "" {
			res.CommandID = cmd.ID
		}
		return res, err
	}
	return CardCommandResult{CommandID: cmd.ID, Accepted: true}, nil
}

func (f *m3P4bFake) setRespond(fn func(cmd CardCommand) (CardCommandResult, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.respond = fn
}

func (f *m3P4bFake) commandCopies() []CardCommand {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]CardCommand, len(f.commands))
	copy(out, f.commands)
	return out
}

// m3P4bNoSinkFake 只有 M3CardsProvider、没有 CardCommandSink：控制器必须拒绝提交并保留草稿。
type m3P4bNoSinkFake struct{ *m3CardsTestFake }

// m3P4bQuestionCard 是一张真实 P4b Engine 会投影的「pending 且可答」问题卡：
// Q-1 为必答选项题，Q-2 为可选自由文本题；answer 动作 enabled、CommandKind=questions.answer。
func m3P4bQuestionCard() CardView {
	return CardView{
		ID: "card-q-1", Kind: CardKindQuestion, SessionID: "s1", RunID: "run-1", StepID: "step-q", MemberID: "analyst.a1",
		Status: "pending", Blocking: true, Title: "待回答问题", Summary: "共 2 个问题，其中 1 个阻塞", Reason: "回答后继续原任务",
		Question: &QuestionCard{
			RunID: "run-1", RequestID: "q-1", Digest: "digest-q-1",
			Questions: []QuestionSpec{
				{ID: "q1", Text: "采用哪个方案？", Options: []string{"方案A", "方案B"}, Blocking: true},
				{ID: "q2", Text: "补充说明？", Blocking: false},
			},
			Answers: map[string]string{},
			CardID:  "card-q-1", SessionID: "s1", StepID: "step-q", MemberID: "analyst.a1",
			Status: "pending", CanAnswer: true, AnswerReason: "",
		},
		Actions: []CardButton{{
			Action: "answer", Label: "提交回答", CommandKind: "questions.answer", Enabled: true, Dangerous: false,
		}},
	}
}

// m3P4bAbandonCard 是一张真实 P4b Engine 会投影的「取消中、停止未证实、可放弃等待」卡。
func m3P4bAbandonCard() CardView {
	return CardView{
		ID: "card-abandon-run-1-step-w", Kind: CardKindAbandon, SessionID: "s1", RunID: "run-1", StepID: "step-w", MemberID: "coder.c1",
		Status: "cancelling", Blocking: true, Title: "等待停止证据", Summary: "已请求取消写者", Reason: "停止未证实",
		Abandon: &AbandonCardView{
			StepID: "step-w", MemberID: "coder.c1", StepStatus: "cancelling", StopProven: false, Abandoned: false,
			Warning: "取消请求已发出，停止仍待证实", ScopeIntentID: "intent-w",
		},
		Actions: []CardButton{{
			Action: "abandon", Label: "放弃等待", CommandKind: "stop.abandon", Enabled: true, Dangerous: true,
		}},
	}
}

// m3P4bMixedActionCards 模拟服务端在一张卡上混发多种动作且全部标 Enabled=true：
//   - merge/approve/abandon 是 P4c 危险动作，渲染/确认各自卡型允许的危险动作（P4d-2 起 approval/merge
//     可与 rework 共存；本夹具只放入主动作，未额外放 rework）；
//   - review 的 retry 是 P4d-1 已接线的非危险动作（渲染唯一 retry、点击直接同步发送 rework.retry）；
//   - rework（manual.rework）在 P4d-2 已接线，但只属于 approval/merge 宿主：review 卡上的 rework
//     不渲染、不确认、不发送（Notice 真实卡型原因）；unknown 仍按未接线拒绝。
func m3P4bMixedActionCards() []CardView {
	return []CardView{
		{
			ID: "card-merge-mixed", Kind: CardKindMerge, SessionID: "s1", RunID: "run-1", PackageID: "pkg-a",
			Status: "pending", Title: "待确认合并",
			Merge: &MergeCardView{PackageID: "pkg-a", CandidateSHA: "cand-merge", ExpectedDigest: "digest-merge", Pending: true, WorkMode: "manual"},
			Actions: []CardButton{{
				Action: "merge", Label: "确认合并", CommandKind: "package.merge", Enabled: true, Dangerous: true,
			}},
		},
		{
			ID: "card-approval-mixed", Kind: CardKindApproval, SessionID: "s1", RunID: "run-1", PackageID: "pkg-b",
			Status: "need-human", Title: "待人工复核",
			Approval: &ApprovalCardView{PackageID: "pkg-b", CandidateSHA: "cand-approval", EvidenceRequired: true},
			Actions: []CardButton{{
				Action: "approve", Label: "人工复核放行", CommandKind: "manual.approve", Enabled: true, Dangerous: true,
			}},
		},
		{
			ID: "card-review-mixed", Kind: CardKindReview, SessionID: "s1", RunID: "run-1", PackageID: "pkg-c",
			Status: "incomplete", Title: "审阅结论", Review: &ReviewCardView{Verdict: "incomplete"},
			Actions: []CardButton{
				{Action: "retry", Label: "重试打回", CommandKind: "rework.retry", Enabled: true},
				{Action: "rework", Label: "打回", CommandKind: "manual.rework", Enabled: true, Dangerous: true},
				{Action: "unknown", Label: "未知", CommandKind: "whatever", Enabled: true, Dangerous: true},
			},
		},
	}
}

func m3TestViewCard(t *testing.T, v M3View, id string) CardView {
	t.Helper()
	card, ok := m3FindCardView(v.Cards, id)
	if !ok {
		t.Fatalf("View.Cards 缺少卡片 %q：%+v", id, m3P4CardIDs(v.Cards))
	}
	return card
}

func m3TestDecodeQuestionPayload(t *testing.T, payload json.RawMessage) m3CardQuestionAnswerPayload {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatalf("questions.answer payload 不是合法 JSON 对象: %v (%s)", err, payload)
	}
	for _, key := range []string{"requestId", "digest", "answers"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("questions.answer payload 缺少精确字段 %q: %s", key, payload)
		}
	}
	if len(raw) != 3 {
		t.Fatalf("questions.answer payload 应恰有 3 个字段（requestId/digest/answers），不得夹带其它键：%s", payload)
	}
	for key := range raw {
		switch key {
		case "requestId", "digest", "answers":
		default:
			t.Fatalf("questions.answer payload 不应包含字段 %q：%s", key, payload)
		}
	}
	var p m3CardQuestionAnswerPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		t.Fatalf("解析 questions.answer payload: %v", err)
	}
	return p
}

func m3TestDecodeAbandonPayload(t *testing.T, payload json.RawMessage) (bool, string, string, string, map[string]json.RawMessage) {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatalf("stop.abandon payload 不是合法 JSON 对象: %v (%s)", err, payload)
	}
	var confirmed bool
	var reason, actor, stepID string
	if v, ok := raw["confirmed"]; ok {
		if err := json.Unmarshal(v, &confirmed); err != nil {
			t.Fatalf("confirmed 字段不是 bool: %v (%s)", err, v)
		}
	}
	_ = json.Unmarshal(raw["reason"], &reason)
	_ = json.Unmarshal(raw["actor"], &actor)
	_ = json.Unmarshal(raw["stepId"], &stepID)
	return confirmed, reason, actor, stepID, raw
}

// TestM3QuestionAnswerUsesCardBoundValuesAndStableActionID 覆盖：
// 草稿原文/选项写入、不污染 Question.Answers；payload 的 kind/run/session 与精确字段名；
// 只提交非空且属于该卡的答案原文（不 trim）；稳定 actionID（同答案同 ID、改答案换 ID）；
// 成功只清草稿、不本地标 answered/不写 feed 气泡；重复提交走同 ID 幂等。
func TestM3QuestionAnswerUsesCardBoundValuesAndStableActionID(t *testing.T) {
	f := newM3P4bFake(m3P4bQuestionCard())
	c := NewM3Controller(f)

	if ok, why := m3QuestionAnswerable(m3P4bQuestionCard()); !ok {
		t.Fatalf("前置：可答问题卡应可提交：%s", why)
	}
	if got := c.View().Cards[0].DraftAnswers; len(got) != 0 {
		t.Fatalf("初始不应有草稿：%+v", got)
	}

	c.SetCardAnswer("card-q-1", "q1", "方案A")
	rawFree := "  保留原文\n第二行  "
	c.SetCardAnswer("card-q-1", "q2", rawFree)
	v := c.View()
	if got := v.Cards[0].DraftAnswers; got["q1"] != "方案A" || got["q2"] != rawFree {
		t.Fatalf("View 应叠加草稿原文：got=%+v want q1=方案A q2=%q", got, rawFree)
	}
	if len(v.Cards[0].Question.Answers) != 0 {
		t.Fatalf("草稿不得写入 Question.Answers 持久值：%+v", v.Cards[0].Question.Answers)
	}
	if v.Notice != "" {
		t.Fatalf("有效草稿更新不应留错误提示：%q", v.Notice)
	}

	// 不存在的题目不得写入，也不能污染已有草稿。
	c.SetCardAnswer("card-q-1", "not-a-question", "污染")
	v = c.View()
	if got := v.Cards[0].DraftAnswers; len(got) != 2 || got["not-a-question"] != "" || got["q1"] != "方案A" || got["q2"] != rawFree {
		t.Fatalf("不存在的题目不得写入草稿或污染其它题：%+v", got)
	}
	if !strings.Contains(v.Notice, "not-a-question") {
		t.Fatalf("无效草稿更新应给出真实提示：%q", v.Notice)
	}

	if !c.SubmitCardAnswer("card-q-1") {
		t.Fatalf("SubmitCardAnswer 应成功：notice=%q", c.View().Notice)
	}
	cmds := f.commandCopies()
	if len(cmds) != 1 {
		t.Fatalf("应恰好发送 1 条卡片命令，实际 %d：%+v", len(cmds), cmds)
	}
	cmd := cmds[0]
	if cmd.Kind != "questions.answer" || cmd.RunID != "run-1" || cmd.SessionID != "s1" {
		t.Fatalf("命令 kind/run/session 必须取卡片绑定值：%+v", cmd)
	}
	payload := m3TestDecodeQuestionPayload(t, cmd.Payload)
	wantAnswers := map[string]string{"q1": "方案A", "q2": rawFree}
	if payload.RequestID != "q-1" || payload.Digest != "digest-q-1" || !reflect.DeepEqual(payload.Answers, wantAnswers) {
		t.Fatalf("payload 必须用卡片自身 RequestID/Digest 与答案原文：got=%+v want=%+v", payload, wantAnswers)
	}
	wantID := m3QuestionAnswerActionID(m3P4bQuestionCard(), m3P4bQuestionCard().Question, wantAnswers)
	if cmd.ID != wantID || !strings.HasPrefix(cmd.ID, "wb-card-questions.answer-") {
		t.Fatalf("actionID 应为覆盖绑定值与 canonical answers 的稳定 ID：got=%q want=%q", cmd.ID, wantID)
	}

	// 成功：只清该卡草稿/Notice，不本地标 answered、不写 Question.Answers、不追加任何气泡/旧 Submit。
	v = c.View()
	if v.Notice != "" {
		t.Fatalf("成功提交后应清空本地 Notice：%q", v.Notice)
	}
	if got := v.Cards[0].DraftAnswers; len(got) != 0 {
		t.Fatalf("成功提交后该卡草稿应清除：%+v", got)
	}
	if v.Cards[0].Status != "pending" || v.Cards[0].Question.Answered || len(v.Cards[0].Question.Answers) != 0 {
		t.Fatalf("成功提交不得在本地把卡片/问题改成 answered：status=%q q=%+v", v.Cards[0].Status, v.Cards[0].Question)
	}
	if len(v.Bubbles) != 0 {
		t.Fatalf("回答成功不得本地追加用户气泡/消息：%+v", v.Bubbles)
	}
	if len(f.m3FakeEngine.cmds) != 0 {
		t.Fatalf("回答不得走旧 Submit(ui.Command)：%+v", f.m3FakeEngine.cmds)
	}

	// 同答案再次提交（provider 仍 pending）：相同 actionID → Engine 去重幂等。
	c.SetCardAnswer("card-q-1", "q1", "方案A")
	c.SetCardAnswer("card-q-1", "q2", rawFree)
	if !c.SubmitCardAnswer("card-q-1") {
		t.Fatalf("同答案重试应成功：notice=%q", c.View().Notice)
	}
	cmds = f.commandCopies()
	if len(cmds) != 2 || cmds[1].ID != cmds[0].ID || cmds[1].RunID != cmds[0].RunID || !reflect.DeepEqual(cmds[1].Payload, cmds[0].Payload) {
		t.Fatalf("同卡同答案重复提交应得到相同 ID 与 payload：first=%+v second=%+v", cmds[0], cmds[1])
	}

	// 改答案 → 新 actionID，新 payload；未再写的 q2 不再提交。
	c.SetCardAnswer("card-q-1", "q1", "方案B")
	if !c.SubmitCardAnswer("card-q-1") {
		t.Fatalf("改答案后提交应成功：notice=%q", c.View().Notice)
	}
	cmds = f.commandCopies()
	if len(cmds) != 3 {
		t.Fatalf("应发送第 3 条命令，实际 %d", len(cmds))
	}
	if cmds[2].ID == cmds[0].ID {
		t.Fatalf("答案变化必须换 actionID：%q", cmds[2].ID)
	}
	payload3 := m3TestDecodeQuestionPayload(t, cmds[2].Payload)
	if !reflect.DeepEqual(payload3.Answers, map[string]string{"q1": "方案B"}) {
		t.Fatalf("改答案后只应提交新的非空草稿：%+v", payload3.Answers)
	}
	if cmds[2].ID != m3QuestionAnswerActionID(m3P4bQuestionCard(), m3P4bQuestionCard().Question, map[string]string{"q1": "方案B"}) {
		t.Fatalf("新答案 actionID 应按新 canonical answers 生成：%q", cmds[2].ID)
	}
}

// TestM3QuestionAnswerValidationAndFailureKeepDraft 覆盖：
// blocking 缺失/非法选项 → 本地 ValidateAnswers 拒绝、不发送、保留草稿；
// sink 返回 Accepted=false+真实 Status/Reason/Warnings 或 error → 返回 false、保留草稿、Notice 含真实原因；
// 空白答案不进入 answers；非 blocking-only 可空答（ValidateAnswers 语义）；
// 之后成功才清草稿并清 Notice。
func TestM3QuestionAnswerValidationAndFailureKeepDraft(t *testing.T) {
	t.Run("blocking missing sends nothing and keeps notice", func(t *testing.T) {
		f := newM3P4bFake(m3P4bQuestionCard())
		c := NewM3Controller(f)
		if c.SubmitCardAnswer("card-q-1") {
			t.Fatal("必答题未回答时不得提交")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("校验失败不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if !strings.Contains(v.Notice, "阻塞问题 q1 未回答") {
			t.Fatalf("Notice 应含本地校验真实原因：%q", v.Notice)
		}
		if len(v.Cards[0].DraftAnswers) != 0 {
			t.Fatalf("校验失败不应凭空产生草稿：%+v", v.Cards[0].DraftAnswers)
		}
	})

	t.Run("invalid option keeps draft and never sends", func(t *testing.T) {
		f := newM3P4bFake(m3P4bQuestionCard())
		c := NewM3Controller(f)
		c.SetCardAnswer("card-q-1", "q1", "方案C")
		if c.SubmitCardAnswer("card-q-1") {
			t.Fatal("非法选项不得提交")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("非法选项不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if !strings.Contains(v.Notice, "不在可选 ID 列表内") {
			t.Fatalf("Notice 应含选项校验真实原因：%q", v.Notice)
		}
		if got := v.Cards[0].DraftAnswers; got["q1"] != "方案C" {
			t.Fatalf("校验失败必须保留用户草稿原文：%+v", got)
		}
	})

	t.Run("sink rejection and error keep draft and surface real reason", func(t *testing.T) {
		f := newM3P4bFake(m3P4bQuestionCard())
		c := NewM3Controller(f)
		c.SetCardAnswer("card-q-1", "q1", "方案A")

		f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
			return CardCommandResult{
				CommandID: cmd.ID, Accepted: false, Duplicate: false, Status: "answered",
				Reason: "请求 q-1 已由其它提交回答", Warnings: []string{"告警不应被当成功"},
			}, nil
		})
		if c.SubmitCardAnswer("card-q-1") {
			t.Fatal("Accepted=false 必须失败")
		}
		v := c.View()
		for _, want := range []string{`status="answered"`, "请求 q-1 已由其它提交回答", "commandId"} {
			if !strings.Contains(v.Notice, want) {
				t.Fatalf("失败 Notice 应为真实原因 %q：%q", want, v.Notice)
			}
		}
		if got := v.Cards[0].DraftAnswers; got["q1"] != "方案A" {
			t.Fatalf("Accepted=false 必须保留草稿：%+v", got)
		}
		if v.Cards[0].Status != "pending" || v.Cards[0].Question.Answered {
			t.Fatalf("失败不得本地改变卡片状态：%+v", v.Cards[0])
		}

		f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
			return CardCommandResult{CommandID: cmd.ID, Accepted: false, Status: "rejected", Reason: "Engine 拒绝"}, errors.New("transport down")
		})
		if c.SubmitCardAnswer("card-q-1") {
			t.Fatal("sink 返回 error 必须失败")
		}
		v = c.View()
		for _, want := range []string{"Engine 拒绝", "transport down"} {
			if !strings.Contains(v.Notice, want) {
				t.Fatalf("error 失败 Notice 应保留真实原因 %q：%q", want, v.Notice)
			}
		}
		if got := v.Cards[0].DraftAnswers; got["q1"] != "方案A" {
			t.Fatalf("error 失败必须保留草稿：%+v", got)
		}
		if len(f.commandCopies()) != 2 {
			t.Fatalf("两次尝试应各发一次（不自动重试）：%d", len(f.commandCopies()))
		}

		// 恢复成功后草稿才清空，Notice 清空；之前失败未写业务状态。
		f.setRespond(nil)
		if !c.SubmitCardAnswer("card-q-1") {
			t.Fatalf("sink 恢复后应成功：notice=%q", c.View().Notice)
		}
		v = c.View()
		if v.Notice != "" || len(v.Cards[0].DraftAnswers) != 0 || v.Cards[0].Question.Answered {
			t.Fatalf("成功后应清草稿/Notice 且不本地标 answered：notice=%q card=%+v", v.Notice, v.Cards[0])
		}
	})

	t.Run("whitespace draft omitted but original text preserved for non-empty", func(t *testing.T) {
		f := newM3P4bFake(m3P4bQuestionCard())
		c := NewM3Controller(f)
		c.SetCardAnswer("card-q-1", "q1", "  方案A  ")
		c.SetCardAnswer("card-q-1", "q2", "   \t  ")
		if !c.SubmitCardAnswer("card-q-1") {
			t.Fatalf("TrimSpace 后合法的选项应可提交：notice=%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("应发送 1 条命令：%d", len(cmds))
		}
		payload := m3TestDecodeQuestionPayload(t, cmds[0].Payload)
		if !reflect.DeepEqual(payload.Answers, map[string]string{"q1": "  方案A  "}) {
			t.Fatalf("answers 只含非空原文、不 trim 值、不含空白题：%+v", payload.Answers)
		}
	})

	t.Run("non blocking only card may submit empty answers", func(t *testing.T) {
		card := m3P4bQuestionCard()
		card.Blocking = false
		card.Question.Questions = []QuestionSpec{{ID: "opt", Text: "可选说明？", Blocking: false}}
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		if !c.SubmitCardAnswer("card-q-1") {
			t.Fatalf("非 blocking-only 问题沿用 ValidateAnswers 可空答跳过：notice=%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("应发送 1 条空 answers 命令：%d", len(cmds))
		}
		payload := m3TestDecodeQuestionPayload(t, cmds[0].Payload)
		if payload.Answers == nil || len(payload.Answers) != 0 {
			t.Fatalf("空答应发送空 answers 对象（非 nil/非含空值）：%+v", payload.Answers)
		}
	})
}

// TestM3CardAnswerRejectsNonAnswerableAndNoSink 覆盖 CanAnswer=false/answer 动作禁用/answered/superseded/
// 无题目/无 sink/会话不匹配：SetCardAnswer 不写草稿、SubmitCardAnswer 返回 false 且绝不调用 sink。
func TestM3CardAnswerRejectsNonAnswerableAndNoSink(t *testing.T) {
	base := func() CardView { return m3P4bQuestionCard() }

	cases := []struct {
		name        string
		mutate      func(c *CardView)
		wantNotice  string
		wantDraftOK bool
	}{
		{
			name: "answered card",
			mutate: func(c *CardView) {
				c.Status = "answered"
				c.Question.Status = "answered"
				c.Question.Answered = true
				c.Question.CanAnswer = false
				c.Question.AnswerReason = "问题已回答，仅只读展示"
				c.Actions = nil
			},
			wantNotice: "问题已回答",
		},
		{
			name: "superseded card",
			mutate: func(c *CardView) {
				c.Status = "superseded"
				c.Question.CanAnswer = false
				c.Question.AnswerReason = "问题已被新问题批次取代，不能回答"
				c.Actions = nil
			},
			wantNotice: "不能回答",
		},
		{
			name: "pending with CanAnswer false and disabled answer action",
			mutate: func(c *CardView) {
				c.Question.CanAnswer = false
				c.Question.AnswerReason = "run 有在飞步骤，暂不能回答"
				c.Actions[0].Enabled = false
				c.Actions[0].DisabledReason = "run 有在飞步骤，暂不能回答"
			},
			wantNotice: "run 有在飞步骤",
		},
		{
			name: "pending with CanAnswer true but disabled answer action",
			mutate: func(c *CardView) {
				c.Actions[0].Enabled = false
				c.Actions[0].DisabledReason = "回答动作被显式禁用"
			},
			wantNotice: "回答动作被显式禁用",
		},
		{
			name: "answer action has non whitelisted command kind",
			mutate: func(c *CardView) {
				c.Actions[0].CommandKind = "manual.approve"
			},
			wantNotice: "不在 P4b 白名单",
		},
		{
			name: "question status disagrees with card status",
			mutate: func(c *CardView) {
				c.Question.Status = "answered"
			},
			wantNotice: "不能提交回答",
		},
		{
			name: "missing question payload",
			mutate: func(c *CardView) {
				c.Question = nil
			},
			wantNotice: "缺少问题详情",
		},
		{
			name: "no questions",
			mutate: func(c *CardView) {
				c.Question.Questions = nil
			},
			wantNotice: "没有可回答的题目",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			card := base()
			tc.mutate(&card)
			f := newM3P4bFake(card)
			c := NewM3Controller(f)
			if ok, _ := m3QuestionAnswerable(card); ok {
				t.Fatalf("前置：该卡片不应可回答：%+v", card)
			}
			c.SetCardAnswer("card-q-1", "q1", "方案A")
			v := c.View()
			if len(v.Cards[0].DraftAnswers) != 0 {
				t.Fatalf("不可回答卡不得写入草稿：%+v", v.Cards[0].DraftAnswers)
			}
			if !strings.Contains(v.Notice, tc.wantNotice) {
				t.Fatalf("SetCardAnswer 应给出真实原因 %q：%q", tc.wantNotice, v.Notice)
			}
			if c.SubmitCardAnswer("card-q-1") {
				t.Fatal("不可回答卡不得提交成功")
			}
			if len(f.commandCopies()) != 0 {
				t.Fatalf("不可回答卡不得调用 sink：%+v", f.commandCopies())
			}
			if !strings.Contains(c.View().Notice, tc.wantNotice) {
				t.Fatalf("SubmitCardAnswer 应给出真实原因 %q：%q", tc.wantNotice, c.View().Notice)
			}
		})
	}

	t.Run("answered card after provider refresh cannot be resubmitted", func(t *testing.T) {
		card := base()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.SetCardAnswer("card-q-1", "q1", "方案A")
		if !c.SubmitCardAnswer("card-q-1") {
			t.Fatal("前置：首次提交应成功")
		}
		// 模拟 Engine 刷新：同一 ID 的卡变成已答。
		answered := base()
		answered.Status = "answered"
		answered.Question.Status = "answered"
		answered.Question.Answered = true
		answered.Question.CanAnswer = false
		answered.Question.AnswerReason = "问题已回答，仅只读展示"
		answered.Question.Answers = map[string]string{"q1": "方案A"}
		answered.Actions = nil
		f.setCardsFor("s1", []CardView{answered})
		before := len(f.commandCopies())
		if c.SubmitCardAnswer("card-q-1") {
			t.Fatal("已回答卡不得再次提交")
		}
		if len(f.commandCopies()) != before {
			t.Fatalf("已回答卡不得调用 sink：before=%d after=%d", before, len(f.commandCopies()))
		}
		v := c.View()
		if !strings.Contains(v.Notice, "问题已回答") || !reflect.DeepEqual(v.Cards[0].Question.Answers, map[string]string{"q1": "方案A"}) {
			t.Fatalf("已回答卡应只读显示持久 Answers 并给出真实原因：notice=%q q=%+v", v.Notice, v.Cards[0].Question)
		}
	})

	t.Run("can answer without answer action and empty card session filled from active session", func(t *testing.T) {
		card := base()
		card.Actions = nil
		card.SessionID = ""
		card.Question.SessionID = ""
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.SetCardAnswer("card-q-1", "q1", "方案A")
		if !c.SubmitCardAnswer("card-q-1") {
			t.Fatalf("CanAnswer=true 且未声明 answer 动作应允许提交：notice=%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 || cmds[0].SessionID != "s1" {
			t.Fatalf("卡片 SessionID 为空时 controller 必须填当前活动会话（不发送空 SessionID）：%+v", cmds)
		}
	})

	t.Run("no sink rejects and keeps draft", func(t *testing.T) {
		eng := &m3P4bNoSinkFake{m3CardsTestFake: &m3CardsTestFake{m3FakeEngine: &m3FakeEngine{proj: m3SessionsTestProjection()}}}
		eng.setCardsFor("s1", []CardView{m3P4bQuestionCard()})
		c := NewM3Controller(eng)
		c.SetCardAnswer("card-q-1", "q1", "方案A")
		if c.SubmitCardAnswer("card-q-1") {
			t.Fatal("无 CardCommandSink 时不得提交成功")
		}
		v := c.View()
		if !strings.Contains(v.Notice, "CardCommandSink") {
			t.Fatalf("无 sink 必须给出真实原因：%q", v.Notice)
		}
		if got := v.Cards[0].DraftAnswers; got["q1"] != "方案A" {
			t.Fatalf("无 sink 失败必须保留草稿：%+v", got)
		}
		if v.Cards[0].Status != "pending" || v.Cards[0].Question.Answered {
			t.Fatalf("无 sink 不得本地改状态：%+v", v.Cards[0])
		}
	})

	t.Run("card with another session id is refused", func(t *testing.T) {
		card := m3P4bQuestionCard()
		card.SessionID = "s2"
		card.Question.SessionID = "s2"
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.SetCardAnswer("card-q-1", "q1", "方案A")
		if c.SubmitCardAnswer("card-q-1") {
			t.Fatal("卡片 SessionID 非当前活动会话时不得发送")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("会话不匹配不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if len(v.Cards[0].DraftAnswers) != 0 || !strings.Contains(v.Notice, "不是当前活动会话") {
			t.Fatalf("会话不匹配应拒绝写草稿并 Notice：drafts=%+v notice=%q", v.Cards[0].DraftAnswers, v.Notice)
		}
	})

	t.Run("empty run id refuses without sink", func(t *testing.T) {
		for _, runID := range []string{"", "   "} {
			card := m3P4bQuestionCard()
			card.RunID = runID
			card.Question.RunID = runID
			f := newM3P4bFake(card)
			c := NewM3Controller(f)
			c.SetCardAnswer("card-q-1", "q1", "方案A")
			if c.SubmitCardAnswer("card-q-1") {
				t.Fatalf("RunID=%q 为空/空白时不得提交", runID)
			}
			if len(f.commandCopies()) != 0 {
				t.Fatalf("RunID=%q 不得调用 sink：%+v", runID, f.commandCopies())
			}
			v := c.View()
			if !strings.Contains(v.Notice, "RunID") {
				t.Fatalf("RunID=%q 应 Notice 缺少 RunID：%q", runID, v.Notice)
			}
			if got := v.Cards[0].DraftAnswers; got["q1"] != "方案A" {
				t.Fatalf("RunID=%q 拒发应保留草稿：%+v", runID, got)
			}
			if v.Cards[0].Status != "pending" || v.Cards[0].Question.Answered {
				t.Fatalf("RunID=%q 拒发不得改卡片状态：%+v", runID, v.Cards[0])
			}
		}
	})

	t.Run("empty request id or digest refuses without sink", func(t *testing.T) {
		cases := []struct {
			name        string
			requestID   string
			digest      string
			wantNotices []string
		}{
			{name: "empty request id", requestID: "", digest: "digest-q-1", wantNotices: []string{"RequestID/Digest"}},
			{name: "blank request id", requestID: "   ", digest: "digest-q-1", wantNotices: []string{"RequestID/Digest"}},
			{name: "empty digest", requestID: "q-1", digest: "", wantNotices: []string{"RequestID/Digest"}},
			{name: "blank digest", requestID: "q-1", digest: "  ", wantNotices: []string{"RequestID/Digest"}},
			{name: "both empty", requestID: "", digest: "", wantNotices: []string{"RequestID/Digest"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				card := m3P4bQuestionCard()
				card.Question.RequestID = tc.requestID
				card.Question.Digest = tc.digest
				f := newM3P4bFake(card)
				c := NewM3Controller(f)
				c.SetCardAnswer("card-q-1", "q1", "方案A")
				if c.SubmitCardAnswer("card-q-1") {
					t.Fatalf("RequestID=%q/Digest=%q 为空/空白时不得提交", tc.requestID, tc.digest)
				}
				if len(f.commandCopies()) != 0 {
					t.Fatalf("缺少绑定字段不得调用 sink：%+v", f.commandCopies())
				}
				v := c.View()
				for _, want := range tc.wantNotices {
					if !strings.Contains(v.Notice, want) {
						t.Fatalf("Notice 应含 %q：%q", want, v.Notice)
					}
				}
				if got := v.Cards[0].DraftAnswers; got["q1"] != "方案A" {
					t.Fatalf("拒发必须保留草稿：%+v", got)
				}
				if v.Cards[0].Status != "pending" || v.Cards[0].Question.Answered {
					t.Fatalf("拒发不得改卡片状态：%+v", v.Cards[0])
				}
			})
		}
	})
}

// TestM3CardAnswerSuccessClearsOnlyThatCardsDraft 验证成功只删除被提交卡的草稿，其它卡/其它题不受影响。
func TestM3CardAnswerSuccessClearsOnlyThatCardsDraft(t *testing.T) {
	second := m3P4bQuestionCard()
	second.ID = "card-q-2"
	second.Question.CardID = "card-q-2"
	second.Question.RequestID = "q-2"
	second.Question.Digest = "digest-q-2"
	second.Question.Questions = []QuestionSpec{{ID: "q1", Text: "第二张卡的问题？", Blocking: false}}
	second.Summary = "共 1 个问题，其中 0 个阻塞"
	second.Blocking = false
	f := newM3P4bFake(m3P4bQuestionCard(), second)
	c := NewM3Controller(f)

	c.SetCardAnswer("card-q-1", "q1", "方案A")
	c.SetCardAnswer("card-q-1", "q2", "第一张卡备注")
	c.SetCardAnswer("card-q-2", "q1", "第二张卡答案")
	if !c.SubmitCardAnswer("card-q-1") {
		t.Fatalf("第一张卡提交应成功：notice=%q", c.View().Notice)
	}
	v := c.View()
	if got := m3TestViewCard(t, v, "card-q-1").DraftAnswers; len(got) != 0 {
		t.Fatalf("被提交卡的草稿应清空：%+v", got)
	}
	if got := m3TestViewCard(t, v, "card-q-2").DraftAnswers; got["q1"] != "第二张卡答案" {
		t.Fatalf("其它卡的草稿必须保留：%+v", got)
	}
	cmds := f.commandCopies()
	if len(cmds) != 1 {
		t.Fatalf("只应发送第一张卡的命令：%d", len(cmds))
	}
	payload := m3TestDecodeQuestionPayload(t, cmds[0].Payload)
	if !reflect.DeepEqual(payload.Answers, map[string]string{"q1": "方案A", "q2": "第一张卡备注"}) {
		t.Fatalf("第一张卡的 payload 只含其草稿：%+v", payload.Answers)
	}
}

// TestM3DangerousCardActionRequiresSecondConfirm 覆盖 abandon 的完整二次确认：
// 首次 CardAction 只建确认不发命令；空/空白原因不能确认；ReviewedDiff 不进入 stop.abandon payload；
// 确认后成功清确认且不本地改卡；同原因重试同 ID、改原因换 ID；取消不清卡片/不发命令。
func TestM3DangerousCardActionRequiresSecondConfirm(t *testing.T) {
	f := newM3P4bFake(m3P4bAbandonCard())
	c := NewM3Controller(f)

	c.CardAction("card-abandon-run-1-step-w", "abandon")
	if len(f.commandCopies()) != 0 {
		t.Fatalf("首次点击危险动作绝不能直接发送命令：%+v", f.commandCopies())
	}
	v := c.View()
	if v.CardConfirm == nil {
		t.Fatal("首次点击 abandon 应建立待确认视图")
	}
	confirm := *v.CardConfirm
	if confirm.CardID != "card-abandon-run-1-step-w" || confirm.Action != "abandon" ||
		confirm.Label != "放弃等待" || confirm.CommandKind != "stop.abandon" ||
		confirm.StepID != "step-w" || confirm.MemberID != "coder.c1" || confirm.StepStatus != "cancelling" ||
		!confirm.NeedReason || confirm.NeedReviewedDiff || confirm.ReviewedDiff ||
		confirm.Reason != "" || !confirm.Dangerous {
		t.Fatalf("确认视图字段错误：%+v", confirm)
	}
	// 确认区目标摘要必须展示 StepID/成员/步骤状态：多张 abandon 卡共用「等待停止证据」标题时靠这些字段区分。
	targetText := strings.Join(m3CardConfirmTargetLines(confirm), "\n")
	for _, want := range []string{"目标卡片：等待停止证据", "StepID：step-w", "成员：coder.c1", "步骤状态：cancelling"} {
		if !strings.Contains(targetText, want) {
			t.Fatalf("确认区目标摘要应含 %q：\n%s", want, targetText)
		}
	}
	// View 暴露的是副本：修改返回值不得污染 controller 的待确认输入。
	v.CardConfirm.Reason = "篡改确认输入"
	if got := c.View().CardConfirm; got == nil || got.Reason != "" {
		t.Fatalf("View.CardConfirm 必须是副本：%+v", got)
	}

	// 空原因 / 仅空白原因：拒绝且不发送、保留确认。
	if c.ConfirmCardAction("card-abandon-run-1-step-w", "abandon") {
		t.Fatal("空原因不得确认放弃等待")
	}
	if !strings.Contains(c.View().Notice, "原因必填") || c.View().CardConfirm == nil {
		t.Fatalf("空原因应 Notice 真实原因并保留确认：notice=%q confirm=%+v", c.View().Notice, c.View().CardConfirm)
	}
	c.SetConfirmReason("   \t  ")
	if c.ConfirmCardAction("card-abandon-run-1-step-w", "abandon") {
		t.Fatal("仅空白原因不得确认放弃等待")
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("空原因/空白原因不得调用 sink：%+v", f.commandCopies())
	}

	// 仅 ReviewedDiff=true 不能绕过必填原因，也不把它写进 payload。
	c.SetReviewedDiff(true)
	if got := c.View().CardConfirm; got == nil || !got.ReviewedDiff {
		t.Fatalf("SetReviewedDiff 应更新当前确认视图：%+v", got)
	}
	if c.ConfirmCardAction("card-abandon-run-1-step-w", "abandon") {
		t.Fatal("未填原因时即使 ReviewedDiff=true 也不得确认")
	}

	rawReason := "  等待过久，人工接管  "
	c.SetConfirmReason(rawReason)
	if !c.ConfirmCardAction("card-abandon-run-1-step-w", "abandon") {
		t.Fatalf("填写原因后确认应成功：notice=%q", c.View().Notice)
	}
	cmds := f.commandCopies()
	if len(cmds) != 1 {
		t.Fatalf("确认后应恰好发送 1 条命令，实际 %d：%+v", len(cmds), cmds)
	}
	cmd := cmds[0]
	if cmd.Kind != "stop.abandon" || cmd.RunID != "run-1" || cmd.SessionID != "s1" {
		t.Fatalf("放弃等待命令 kind/run/session 错误：%+v", cmd)
	}
	confirmed, reason, actor, stepID, raw := m3TestDecodeAbandonPayload(t, cmd.Payload)
	if !confirmed || reason != rawReason || actor != "local-user" || stepID != "step-w" {
		t.Fatalf("stop.abandon payload 必须为 confirmed/原因原文/local-user/stepId：confirmed=%v reason=%q actor=%q stepId=%q", confirmed, reason, actor, stepID)
	}
	for key := range raw {
		switch key {
		case "confirmed", "reason", "actor", "stepId":
		default:
			t.Fatalf("stop.abandon payload 不应包含字段 %q（不得带 ReviewedDiff/At/TombstoneID）：%s", key, cmd.Payload)
		}
	}
	if len(raw) != 4 {
		t.Fatalf("stop.abandon payload 应恰有 4 个字段：%s", cmd.Payload)
	}
	if want := m3AbandonActionID(m3P4bAbandonCard(), "step-w", rawReason); cmd.ID != want || !strings.HasPrefix(cmd.ID, "wb-card-stop.abandon-") {
		t.Fatalf("actionID 应覆盖 run/card/step/confirmed/actor/原因原文：got=%q want=%q", cmd.ID, want)
	}

	// 成功：清 pendingConfirm/Notice，不本地改卡片为 abandoned、不追气泡/旧 Submit。
	v = c.View()
	if v.CardConfirm != nil || v.Notice != "" {
		t.Fatalf("确认成功后应清空确认区与 Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
	}
	card := m3TestViewCard(t, v, "card-abandon-run-1-step-w")
	if card.Abandon == nil || card.Abandon.Abandoned || card.Status != "cancelling" {
		t.Fatalf("成功不得本地把卡片改成 abandoned/cancelled：%+v", card)
	}
	if len(v.Bubbles) != 0 || len(f.m3FakeEngine.cmds) != 0 {
		t.Fatalf("放弃等待不得本地写气泡/旧 Submit：bubbles=%+v submit=%+v", v.Bubbles, f.m3FakeEngine.cmds)
	}
	// 成功后再点一次确认（无待确认）必须拒绝且不重复发送。
	if c.ConfirmCardAction("card-abandon-run-1-step-w", "abandon") {
		t.Fatal("确认成功后再次 Confirm 不得成功")
	}
	if len(f.commandCopies()) != 1 {
		t.Fatalf("无待确认时不得再次发送：%d", len(f.commandCopies()))
	}

	// 同原因重试 → 相同 actionID（provider 仍显示可放弃，模拟刷新延迟）。
	c.CardAction("card-abandon-run-1-step-w", "abandon")
	if got := c.View().CardConfirm; got == nil || got.Reason != "" || got.ReviewedDiff {
		t.Fatalf("新的确认应从空原因/未复核开始：%+v", got)
	}
	c.SetConfirmReason(rawReason)
	if !c.ConfirmCardAction("card-abandon-run-1-step-w", "abandon") {
		t.Fatalf("同原因重试应成功：notice=%q", c.View().Notice)
	}
	cmds = f.commandCopies()
	if len(cmds) != 2 || cmds[1].ID != cmds[0].ID || !reflect.DeepEqual(cmds[1].Payload, cmds[0].Payload) {
		t.Fatalf("同原因重试必须得到相同 ID 与 payload：first=%+v second=%+v", cmds[0], cmds[1])
	}

	// 原因变化 → 新 actionID。
	c.CardAction("card-abandon-run-1-step-w", "abandon")
	c.SetConfirmReason(rawReason + "（补充）")
	if !c.ConfirmCardAction("card-abandon-run-1-step-w", "abandon") {
		t.Fatalf("改原因后确认应成功：notice=%q", c.View().Notice)
	}
	cmds = f.commandCopies()
	if len(cmds) != 3 || cmds[2].ID == cmds[0].ID {
		t.Fatalf("原因变化必须换 actionID：%+v", cmds)
	}

	// 取消：清确认（含原因/复核）且不发任何命令；再次 CardAction 得到全新确认。
	c.CardAction("card-abandon-run-1-step-w", "abandon")
	c.SetConfirmReason("将被取消的原因")
	c.SetReviewedDiff(true)
	beforeCancel := len(f.commandCopies())
	c.CancelCardConfirm()
	if c.View().CardConfirm != nil {
		t.Fatalf("CancelCardConfirm 应清空确认区：%+v", c.View().CardConfirm)
	}
	if len(f.commandCopies()) != beforeCancel {
		t.Fatalf("取消确认不得发送任何命令：before=%d after=%d", beforeCancel, len(f.commandCopies()))
	}
	c.CardAction("card-abandon-run-1-step-w", "abandon")
	if got := c.View().CardConfirm; got == nil || got.Reason != "" || got.ReviewedDiff {
		t.Fatalf("取消后重新打开确认应重置原因/复核：%+v", got)
	}
}

// TestM3ConfirmFailureKeepsConfirmAndRealNotice 验证确认提交失败（Engine 拒绝/error）时保留确认输入与
// 真实 Notice，不自动重试；状态恢复后同一确认可由用户再次点击成功。
func TestM3ConfirmFailureKeepsConfirmAndRealNotice(t *testing.T) {
	f := newM3P4bFake(m3P4bAbandonCard())
	c := NewM3Controller(f)
	c.CardAction("card-abandon-run-1-step-w", "abandon")
	c.SetConfirmReason("等待过久，先尝试确认")
	f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
		return CardCommandResult{
			CommandID: cmd.ID, Accepted: false, Status: "rejected", Reason: "目标 tombstone 已被其它决定处理",
			Warnings: []string{"warning-not-success"},
		}, nil
	})
	if c.ConfirmCardAction("card-abandon-run-1-step-w", "abandon") {
		t.Fatal("Accepted=false 的确认必须失败")
	}
	v := c.View()
	for _, want := range []string{"status=\"rejected\"", "目标 tombstone 已被其它决定处理", "commandId"} {
		if !strings.Contains(v.Notice, want) {
			t.Fatalf("确认失败 Notice 应保留真实原因 %q：%q", want, v.Notice)
		}
	}
	if v.CardConfirm == nil || v.CardConfirm.Reason != "等待过久，先尝试确认" {
		t.Fatalf("确认失败必须保留确认区与原因输入：%+v", v.CardConfirm)
	}
	if len(f.commandCopies()) != 1 {
		t.Fatalf("失败不得自动重试：%d", len(f.commandCopies()))
	}
	if got := m3TestViewCard(t, v, "card-abandon-run-1-step-w"); got.Abandon.Abandoned {
		t.Fatal("失败不得本地标 abandoned")
	}

	f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
		return CardCommandResult{}, errors.New("engine connection lost")
	})
	if c.ConfirmCardAction("card-abandon-run-1-step-w", "abandon") {
		t.Fatal("error 的确认必须失败")
	}
	v = c.View()
	if !strings.Contains(v.Notice, "engine connection lost") || v.CardConfirm == nil || v.CardConfirm.Reason != "等待过久，先尝试确认" {
		t.Fatalf("error 必须保留确认并 Notice 真实错误：notice=%q confirm=%+v", v.Notice, v.CardConfirm)
	}
	if len(f.commandCopies()) != 2 {
		t.Fatalf("两次失败应恰各提交一次：%d", len(f.commandCopies()))
	}

	f.setRespond(nil)
	if !c.ConfirmCardAction("card-abandon-run-1-step-w", "abandon") {
		t.Fatalf("用户再次确认应成功：notice=%q", c.View().Notice)
	}
	if c.View().CardConfirm != nil || c.View().Notice != "" || len(f.commandCopies()) != 3 {
		t.Fatalf("成功后应清确认/Notice 并只多一条命令：confirm=%+v notice=%q cmds=%d", c.View().CardConfirm, c.View().Notice, len(f.commandCopies()))
	}
}

// TestM3CardActionOnlyP4bWhitelistAndEnabled 覆盖 CardAction 的防御边界：
// 已接线危险动作 abandon/approve/merge/rework 首次点击只建确认、不发命令；review retry（P4d-1）直接发送且
// 只渲染唯一非危险动作；review 宿主的 rework、unknown、answer 即使 Enabled=true 也不建确认/不发命令；
// disabled abandon 给真实原因；Abandoned/CommandKind 不符/缺 StepID 均拒绝；不存在的卡/动作拒绝。
func TestM3CardActionOnlyP4bWhitelistAndEnabled(t *testing.T) {
	abandoned := m3P4bAbandonCard()
	abandoned.ID = "card-abandon-abandoned"
	abandoned.Abandon.Abandoned = true
	abandoned.Abandon.Warning = "已放弃等待：保留墓碑与写域阻断"
	abandoned.Actions[0].Enabled = false
	abandoned.Actions[0].DisabledReason = "已放弃等待，不能重复提交"

	disabled := m3P4bAbandonCard()
	disabled.ID = "card-abandon-disabled"
	disabled.Abandon.StepStatus = "cancelled"
	disabled.Status = "cancelled"
	disabled.Actions[0].Enabled = false
	disabled.Actions[0].DisabledReason = "停止证据已证实，无需放弃等待；仅只读展示"

	mismatch := m3P4bAbandonCard()
	mismatch.ID = "card-abandon-mismatch"
	mismatch.Actions[0].CommandKind = "manual.approve"

	noStep := m3P4bAbandonCard()
	noStep.ID = "card-abandon-nostep"
	noStep.StepID = ""
	noStep.Abandon.StepID = ""

	cards := append([]CardView{m3P4bAbandonCard(), abandoned, disabled, mismatch, noStep}, m3P4bMixedActionCards()...)
	f := newM3P4bFake(cards...)
	c := NewM3Controller(f)

	// review 宿主上的 rework（P4d-2 只属于 approval/merge 宿主）与未知动作即使 Enabled=true 也不确认、不发送。
	for _, tc := range []struct{ cardID, action, want string }{
		{"card-review-mixed", "rework", "只有人工复核卡或合并卡可提交人工打回"},
		{"card-review-mixed", "unknown", "P4d 未接线"},
	} {
		c.CardAction(tc.cardID, tc.action)
		if c.View().CardConfirm != nil {
			t.Fatalf("未接线动作 %s/%s 不得设置确认：%+v", tc.cardID, tc.action, c.View().CardConfirm)
		}
		if !strings.Contains(c.View().Notice, tc.want) {
			t.Fatalf("未接线动作 %s/%s 应 Notice %q：%q", tc.cardID, tc.action, tc.want, c.View().Notice)
		}
	}
	// P4c 已接线的 merge/approve：Enabled 时首次 CardAction 也只建立确认、不发送；Cancel 后无残留。
	for _, tc := range []struct{ cardID, action, kind string }{
		{"card-merge-mixed", "merge", "package.merge"},
		{"card-approval-mixed", "approve", "manual.approve"},
	} {
		c.CardAction(tc.cardID, tc.action)
		confirm := c.View().CardConfirm
		if confirm == nil || confirm.CardID != tc.cardID || confirm.Action != tc.action ||
			confirm.CommandKind != tc.kind || confirm.Reason != "" || confirm.ReviewedDiff {
			t.Fatalf("P4c 动作 %s/%s 应只建立确认：%+v", tc.cardID, tc.action, confirm)
		}
		c.CancelCardConfirm()
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("CardAction 只建立确认，不得调用 sink：%+v", f.commandCopies())
	}
	for _, tc := range []struct{ cardID, action, kind string }{
		{"card-merge-mixed", "merge", "package.merge"},
		{"card-approval-mixed", "approve", "manual.approve"},
	} {
		card := m3TestViewCard(t, c.View(), tc.cardID)
		got := m3CardRenderActions(card)
		if len(got) != 1 || got[0].Action != tc.action || got[0].CommandKind != tc.kind || !got[0].Dangerous {
			t.Fatalf("P4c 应渲染 %s 的 %s 动作：%+v", tc.cardID, tc.action, got)
		}
	}
	// P4d-1：review 卡只渲染唯一非危险 retry（rework.retry）；rework（manual.rework）虽已接线但只属于
	// approval/merge 宿主，review 卡不渲染；unknown 不渲染。
	reviewMixed := m3TestViewCard(t, c.View(), "card-review-mixed")
	if got := m3CardRenderActions(reviewMixed); len(got) != 1 || got[0].Action != "retry" || got[0].CommandKind != "rework.retry" || got[0].Dangerous {
		t.Fatalf("review 卡应只渲染唯一非危险 retry：%+v", got)
	}

	// 不存在的卡/动作。
	c.CardAction("card-no-such", "abandon")
	if c.View().CardConfirm != nil || !strings.Contains(c.View().Notice, "已不在当前会话视图") {
		t.Fatalf("不存在的卡不得设确认：confirm=%+v notice=%q", c.View().CardConfirm, c.View().Notice)
	}
	c.CardAction("card-abandon-run-1-step-w", "merge")
	if c.View().CardConfirm != nil || !strings.Contains(c.View().Notice, "当前没有该动作") {
		t.Fatalf("卡上未声明的动作不得设确认：confirm=%+v notice=%q", c.View().CardConfirm, c.View().Notice)
	}
	// Question 的 answer 动作不由 CardAction 处理（走 SubmitCardAnswer）。
	f.setCardsFor("s1", append([]CardView{m3P4bQuestionCard()}, cards...))
	c.CardAction("card-q-1", "answer")
	if c.View().CardConfirm != nil || !strings.Contains(c.View().Notice, "SubmitCardAnswer") {
		t.Fatalf("CardAction(answer) 不得设确认/发送：confirm=%+v notice=%q", c.View().CardConfirm, c.View().Notice)
	}

	// disabled abandon：真实 DisabledReason、不设确认。
	c.CardAction("card-abandon-disabled", "abandon")
	if c.View().CardConfirm != nil || !strings.Contains(c.View().Notice, "停止证据已证实，无需放弃等待；仅只读展示") {
		t.Fatalf("disabled abandon 应 Notice 真实 DisabledReason：confirm=%+v notice=%q", c.View().CardConfirm, c.View().Notice)
	}
	// 已放弃（即使服务端误标 Enabled=true）：拒绝、不设确认。
	c.CardAction("card-abandon-abandoned", "abandon")
	if c.View().CardConfirm != nil || !strings.Contains(c.View().Notice, "已放弃等待") {
		t.Fatalf("Abandoned 卡不得再次确认：confirm=%+v notice=%q", c.View().CardConfirm, c.View().Notice)
	}
	// CommandKind 与 P4c 白名单不符：拒绝、不设确认，也不作为可支持动作渲染。
	c.CardAction("card-abandon-mismatch", "abandon")
	if c.View().CardConfirm != nil || !strings.Contains(c.View().Notice, "不在 P4c 白名单") {
		t.Fatalf("CommandKind 不符的 abandon 不得确认：confirm=%+v notice=%q", c.View().CardConfirm, c.View().Notice)
	}
	if got := m3CardRenderActions(mismatch); len(got) != 0 {
		t.Fatalf("CommandKind 不符的 abandon 不应渲染为已支持动作：%+v", got)
	}
	// 缺 StepID：无法安全绑定目标，拒绝。
	c.CardAction("card-abandon-nostep", "abandon")
	if c.View().CardConfirm != nil || !strings.Contains(c.View().Notice, "StepID") {
		t.Fatalf("缺 StepID 的 abandon 不得设确认：confirm=%+v notice=%q", c.View().CardConfirm, c.View().Notice)
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("以上被拒动作均不得调用 sink：%+v", f.commandCopies())
	}

	// 没有 pendingConfirm 时的 Confirm/mismatch：拒绝且不发送。
	if c.ConfirmCardAction("card-abandon-run-1-step-w", "abandon") {
		t.Fatal("无待确认动作时 Confirm 必须失败")
	}
	c.CardAction("card-abandon-run-1-step-w", "abandon")
	c.SetConfirmReason("正确原因")
	if c.ConfirmCardAction("card-abandon-run-1-step-w", "merge") || c.ConfirmCardAction("other-card", "abandon") {
		t.Fatal("cardID/action 不匹配的 Confirm 必须失败")
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("不匹配的确认不得调用 sink（原确认仍保留）：%+v", f.commandCopies())
	}
	if got := c.View().CardConfirm; got == nil || got.Action != "abandon" || got.CardID != "card-abandon-run-1-step-w" {
		t.Fatalf("不匹配的 Confirm 不得破坏已存在的确认：%+v", got)
	}
}

// TestM3ConfirmRevalidatesLatestView 验证确认期间卡片/动作变化：disabled、卡消失、Abandoned、会话变化
// 都必须拒绝确认且不发送，同时保留确认输入供状态恢复后重试。
func TestM3ConfirmRevalidatesLatestView(t *testing.T) {
	const cardID = "card-abandon-run-1-step-w"
	const reason = "确认期间状态变化测试"

	setup := func(t *testing.T) (*m3P4bFake, *M3Controller) {
		t.Helper()
		f := newM3P4bFake(m3P4bAbandonCard())
		c := NewM3Controller(f)
		c.CardAction(cardID, "abandon")
		c.SetConfirmReason(reason)
		return f, c
	}

	t.Run("action disabled while confirming", func(t *testing.T) {
		f, c := setup(t)
		disabled := m3P4bAbandonCard()
		disabled.Actions[0].Enabled = false
		disabled.Actions[0].DisabledReason = "状态已变化：停止已证实，无需放弃"
		f.setCardsFor("s1", []CardView{disabled})
		if c.ConfirmCardAction(cardID, "abandon") {
			t.Fatal("确认期间动作被禁用必须拒绝发送")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("disabled 新状态不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if !strings.Contains(v.Notice, "状态已变化：停止已证实，无需放弃") {
			t.Fatalf("Notice 应含最新禁用原因：%q", v.Notice)
		}
		if v.CardConfirm == nil || v.CardConfirm.Reason != reason {
			t.Fatalf("最新状态拒绝后应保留确认输入：%+v", v.CardConfirm)
		}
		// 状态恢复后，用户再次确认（同 ID/原因）应成功。
		f.setCardsFor("s1", []CardView{m3P4bAbandonCard()})
		if !c.ConfirmCardAction(cardID, "abandon") {
			t.Fatalf("状态恢复后确认应成功：notice=%q", c.View().Notice)
		}
		if len(f.commandCopies()) != 1 || c.View().CardConfirm != nil {
			t.Fatalf("恢复后应发送一次并清确认：cmds=%d confirm=%+v", len(f.commandCopies()), c.View().CardConfirm)
		}
	})

	t.Run("card disappears while confirming", func(t *testing.T) {
		f, c := setup(t)
		f.setCardsFor("s1", nil)
		// 用另一张无关卡占位，确保是「确认的卡不在最新 View」而非 provider 报错。
		f.setCardsFor("s1", []CardView{m3P4bQuestionCard()})
		if c.ConfirmCardAction(cardID, "abandon") {
			t.Fatal("确认期间卡消失必须拒绝发送")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("卡消失后不得调用 sink：%+v", f.commandCopies())
		}
		if v := c.View(); !strings.Contains(v.Notice, "已不在当前会话视图") || v.CardConfirm == nil || v.CardConfirm.Reason != reason {
			t.Fatalf("卡消失应 Notice 并保留确认：notice=%q confirm=%+v", v.Notice, v.CardConfirm)
		}
		f.setCardsFor("s1", []CardView{m3P4bAbandonCard()})
		if !c.ConfirmCardAction(cardID, "abandon") {
			t.Fatalf("卡恢复后确认应成功：notice=%q", c.View().Notice)
		}
	})

	t.Run("card becomes abandoned while confirming", func(t *testing.T) {
		f, c := setup(t)
		abandoned := m3P4bAbandonCard()
		abandoned.Abandon.Abandoned = true
		abandoned.Abandon.Warning = "已放弃等待：保留墓碑与写域阻断"
		abandoned.Actions[0].Enabled = false
		abandoned.Actions[0].DisabledReason = "已放弃等待，不能重复提交"
		f.setCardsFor("s1", []CardView{abandoned})
		if c.ConfirmCardAction(cardID, "abandon") {
			t.Fatal("确认期间卡已放弃等待必须拒绝发送")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("已放弃卡不得调用 sink：%+v", f.commandCopies())
		}
		if v := c.View(); !strings.Contains(v.Notice, "已放弃等待") || v.CardConfirm == nil {
			t.Fatalf("已放弃卡应 Notice 并保留确认：notice=%q confirm=%+v", v.Notice, v.CardConfirm)
		}
	})

	t.Run("card session changes while confirming", func(t *testing.T) {
		f, c := setup(t)
		moved := m3P4bAbandonCard()
		moved.SessionID = "s2"
		f.setCardsFor("s1", []CardView{moved})
		if c.ConfirmCardAction(cardID, "abandon") {
			t.Fatal("确认期间卡 SessionID 不再匹配活动会话必须拒绝发送")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("会话不匹配不得调用 sink：%+v", f.commandCopies())
		}
		if v := c.View(); !strings.Contains(v.Notice, "不是当前活动会话") || v.CardConfirm == nil {
			t.Fatalf("会话不匹配应 Notice 并保留确认：notice=%q confirm=%+v", v.Notice, v.CardConfirm)
		}
	})

	t.Run("step id changes under the same card id while confirming", func(t *testing.T) {
		f, c := setup(t)
		// 同 card ID，但最新 View 把目标改绑到 step-2（Card.StepID 与 Abandon.StepID 都改）：真实 Engine
		// 换 step 会换 cardID，这里专门验证不是仅靠 cardID 规则，而是显式比对确认时冻结的 StepID。
		moved := m3P4bAbandonCard()
		moved.StepID = "step-2"
		moved.Abandon.StepID = "step-2"
		f.setCardsFor("s1", []CardView{moved})
		if c.ConfirmCardAction(cardID, "abandon") {
			t.Fatal("确认期间同卡 StepID 改绑到另一步骤必须拒绝发送")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("StepID 不一致不得调用 sink（绝不能发送旧/新任一目标的 payload）：%+v", f.commandCopies())
		}
		v := c.View()
		if !strings.Contains(v.Notice, "StepID 已变化") {
			t.Fatalf("Notice 应说明目标 StepID 已变化：%q", v.Notice)
		}
		if v.CardConfirm == nil || v.CardConfirm.StepID != "step-w" || v.CardConfirm.Reason != reason {
			t.Fatalf("StepID 不一致拒绝后应保留原确认目标与原因：%+v", v.CardConfirm)
		}
		// 恢复原目标后，同一确认（原因未变）再次点击应成功，payload/actionID 用已确认的 step-w。
		f.setCardsFor("s1", []CardView{m3P4bAbandonCard()})
		if !c.ConfirmCardAction(cardID, "abandon") {
			t.Fatalf("恢复同一 StepID 后确认应成功：notice=%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("恢复后应恰发送 1 条命令：%d", len(cmds))
		}
		confirmed, gotReason, _, gotStepID, _ := m3TestDecodeAbandonPayload(t, cmds[0].Payload)
		if !confirmed || gotReason != reason || gotStepID != "step-w" {
			t.Fatalf("payload 必须使用已展示/已确认的原 StepID 与原因：confirmed=%v reason=%q stepId=%q", confirmed, gotReason, gotStepID)
		}
		if wantID := m3AbandonActionID(m3P4bAbandonCard(), "step-w", reason); cmds[0].ID != wantID {
			t.Fatalf("actionID 应基于已确认的 step-w：got=%q want=%q", cmds[0].ID, wantID)
		}
	})

	t.Run("only abandon payload step id changes while confirming", func(t *testing.T) {
		f, c := setup(t)
		moved := m3P4bAbandonCard()
		moved.Abandon.StepID = "step-2" // 顶层 Card.StepID 仍是 step-w：最新卡自身 StepID 不一致
		f.setCardsFor("s1", []CardView{moved})
		if c.ConfirmCardAction(cardID, "abandon") {
			t.Fatal("确认期间 Abandon.StepID 改绑（与 Card.StepID 不一致）必须拒绝发送")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("StepID 不一致不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if v.CardConfirm == nil || v.CardConfirm.StepID != "step-w" {
			t.Fatalf("拒绝后应保留原确认目标：%+v", v.CardConfirm)
		}
		if !strings.Contains(v.Notice, "StepID") {
			t.Fatalf("Notice 应说明 StepID 不一致：%q", v.Notice)
		}
	})

	t.Run("reason changed before send is not sent stale, then retry succeeds with new reason", func(t *testing.T) {
		f, c := setup(t)
		newReason := "确认期间改成了新原因"
		// ConfirmCardAction 流程：取 pendingConfirm 快照 → 重读最新 View（此处触发 hook 改原因）→ 发送前
		// 重校验。hook 在 provider 读卡后同步调用 SetConfirmReason，模拟用户在等待/重读期间改了原因。
		f.setCardsHook(func() {
			f.setCardsHook(nil)
			c.SetConfirmReason(newReason)
		})
		if c.ConfirmCardAction(cardID, "abandon") {
			t.Fatal("待确认原因在提交前变化时必须拒绝发送旧快照")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("重校验失败不得调用 sink（旧原因/被改后的原因都不应发送）：%+v", f.commandCopies())
		}
		v := c.View()
		if v.CardConfirm == nil || v.CardConfirm.Reason != newReason {
			t.Fatalf("应保留确认与最新原因输入：%+v", v.CardConfirm)
		}
		if !strings.Contains(v.Notice, "确认输入已变化") {
			t.Fatalf("Notice 应说明确认输入已变化/未发送：%q", v.Notice)
		}
		// 用户再次点击确认（hook 已清）：同一 pendingConfirm 用最新原因成功，payload/actionID 为新原因。
		if !c.ConfirmCardAction(cardID, "abandon") {
			t.Fatalf("重试确认应成功：notice=%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("重试成功应恰发送 1 条命令：%d", len(cmds))
		}
		if _, gotReason, _, gotStepID, _ := m3TestDecodeAbandonPayload(t, cmds[0].Payload); gotReason != newReason || gotStepID != "step-w" {
			t.Fatalf("payload 应使用最新原因与原确认 StepID：reason=%q stepId=%q", gotReason, gotStepID)
		}
		if wantID := m3AbandonActionID(m3P4bAbandonCard(), "step-w", newReason); cmds[0].ID != wantID {
			t.Fatalf("actionID 应按最新原因生成：got=%q want=%q", cmds[0].ID, wantID)
		}
		if c.View().CardConfirm != nil {
			t.Fatalf("成功后应清确认：%+v", c.View().CardConfirm)
		}
	})

	t.Run("cancelled before send is not sent and cannot be retried", func(t *testing.T) {
		f, c := setup(t)
		f.setCardsHook(func() {
			f.setCardsHook(nil)
			c.CancelCardConfirm()
		})
		if c.ConfirmCardAction(cardID, "abandon") {
			t.Fatal("确认在发送前被取消时必须拒绝发送")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("取消后不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if v.CardConfirm != nil {
			t.Fatalf("取消后应清空确认：%+v", v.CardConfirm)
		}
		if !strings.Contains(v.Notice, "确认输入已变化或已取消") {
			t.Fatalf("Notice 应说明确认已变化或取消：%q", v.Notice)
		}
		if c.ConfirmCardAction(cardID, "abandon") {
			t.Fatal("取消后再次 Confirm 必须失败（无待确认）")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("取消后再次 Confirm 不得调用 sink：%+v", f.commandCopies())
		}
	})
}

// TestM3P4bDraftsAndConfirmClearedOnSessionSwitch 覆盖：成功的 SelectSession 切换、NewSession、
// 成功 OpenWorkspace 都清空草稿与待确认（含原因/复核）；未知/失效会话、已处于 active、失败 OpenWorkspace
// 不清；切回旧会话时旧草稿/确认不再出现。
func TestM3P4bDraftsAndConfirmClearedOnSessionSwitch(t *testing.T) {
	s2 := m3P4bQuestionCard()
	s2.ID = "card-q-s2"
	s2.SessionID = "s2"
	s2.RunID = "run-2"
	s2.Question.CardID = "card-q-s2"
	s2.Question.SessionID = "s2"
	s2.Question.RunID = "run-2"
	s2.Question.RequestID = "q-s2"
	s2.Question.Digest = "digest-q-s2"
	s2.Question.Questions = []QuestionSpec{{ID: "q1", Text: "B 会话问题？", Options: []string{"是", "否"}, Blocking: true}}
	s2.Actions = []CardButton{{Action: "answer", Label: "提交回答", CommandKind: "questions.answer", Enabled: true}}

	f := newM3P4bFake(m3P4bQuestionCard(), m3P4bAbandonCard())
	f.setCardsFor("s2", []CardView{s2})
	c := NewM3Controller(f)
	seed := func(t *testing.T) {
		t.Helper()
		c.SetCardAnswer("card-q-1", "q1", "方案A")
		c.CardAction("card-abandon-run-1-step-w", "abandon")
		c.SetConfirmReason("待确认原因")
		c.SetReviewedDiff(true)
		v := c.View()
		if v.CardConfirm == nil || v.CardConfirm.Reason != "待确认原因" || v.Cards[0].DraftAnswers["q1"] != "方案A" {
			t.Fatalf("前置：草稿/确认未建立：drafts=%+v confirm=%+v", v.Cards[0].DraftAnswers, v.CardConfirm)
		}
	}
	assertCleared := func(t *testing.T, label string) {
		t.Helper()
		c.mu.Lock()
		drafts := c.cardDrafts
		confirm := c.pendingConfirm
		c.mu.Unlock()
		if len(drafts) != 0 || confirm != nil {
			t.Fatalf("%s 后内部草稿/确认应清空：drafts=%+v confirm=%+v", label, drafts, confirm)
		}
	}

	// 未知/失效会话与同 active：不清。
	seed(t)
	if err := c.SelectSession("no-such-session"); err == nil {
		t.Fatal("未知会话应报错")
	}
	if v := c.View(); v.CardConfirm == nil || v.Cards[0].DraftAnswers["q1"] != "方案A" {
		t.Fatalf("未知会话不得清空草稿/确认：confirm=%+v drafts=%+v", v.CardConfirm, v.Cards[0].DraftAnswers)
	}
	if err := c.SelectSession("s1"); err != nil {
		t.Fatalf("同 active SelectSession(s1) 应成功：%v", err)
	}
	if v := c.View(); v.CardConfirm == nil || v.Cards[0].DraftAnswers["q1"] != "方案A" {
		t.Fatalf("同 active 切换不得清空草稿/确认：confirm=%+v drafts=%+v", v.CardConfirm, v.Cards[0].DraftAnswers)
	}

	// 失败 OpenWorkspace（非 Git 目录）：不清。
	badPath := filepath.Join(t.TempDir(), "not-a-repo")
	if err := c.OpenWorkspace(badPath); err != nil {
		t.Fatalf("无效 OpenWorkspace 以提示返回 nil：%v", err)
	}
	if v := c.View(); v.ActiveSessionID != "s1" || v.CardConfirm == nil || v.Cards[0].DraftAnswers["q1"] != "方案A" {
		t.Fatalf("失败的 OpenWorkspace 不得清空草稿/确认：active=%q confirm=%+v drafts=%+v", v.ActiveSessionID, v.CardConfirm, v.Cards[0].DraftAnswers)
	}

	// 成功 SelectSession 到 s2：清草稿/确认；s2 不显示 s1 草稿。
	if err := c.SelectSession("s2"); err != nil {
		t.Fatalf("SelectSession(s2): %v", err)
	}
	assertCleared(t, "SelectSession")
	v := c.View()
	if v.ActiveSessionID != "s2" || v.CardConfirm != nil {
		t.Fatalf("切到 s2 后应无旧确认：active=%q confirm=%+v", v.ActiveSessionID, v.CardConfirm)
	}
	if len(v.Cards) != 1 || v.Cards[0].ID != "card-q-s2" || len(v.Cards[0].DraftAnswers) != 0 {
		t.Fatalf("s2 不得显示 s1 草稿或旧卡：%+v", v.Cards)
	}
	if err := c.SelectSession("s1"); err != nil {
		t.Fatalf("切回 s1: %v", err)
	}
	if v := c.View(); v.CardConfirm != nil || len(m3TestViewCard(t, v, "card-q-1").DraftAnswers) != 0 {
		t.Fatalf("切回 s1 后旧草稿/确认不得恢复：confirm=%+v drafts=%+v", v.CardConfirm, m3TestViewCard(t, v, "card-q-1").DraftAnswers)
	}

	// NewSession：清草稿/确认，切到无卡新会话；切回 s1 旧草稿/确认不恢复。
	seed(t)
	if err := c.NewSession(); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	assertCleared(t, "NewSession")
	v = c.View()
	if v.ActiveSessionID == "" || v.ActiveSessionID == "s1" || v.CardConfirm != nil || v.Cards != nil {
		t.Fatalf("NewSession 后应切到无卡新会话且无旧确认：active=%q confirm=%+v cards=%+v", v.ActiveSessionID, v.CardConfirm, v.Cards)
	}
	if err := c.SelectSession("s1"); err != nil {
		t.Fatalf("NewSession 后切回 s1: %v", err)
	}
	if v := c.View(); v.CardConfirm != nil || len(m3TestViewCard(t, v, "card-q-1").DraftAnswers) != 0 {
		t.Fatalf("NewSession 后切回 s1 旧草稿/确认不得恢复：confirm=%+v", v.CardConfirm)
	}

	// 成功 OpenWorkspace：清草稿/确认；切回 s1 不恢复。
	seed(t)
	repo := initGitRepo(t)
	if err := c.OpenWorkspace(repo); err != nil {
		t.Fatalf("OpenWorkspace(repo): %v", err)
	}
	assertCleared(t, "OpenWorkspace")
	v = c.View()
	if v.ActiveSessionID == "" || v.ActiveSessionID == "s1" || v.CardConfirm != nil {
		t.Fatalf("成功 OpenWorkspace 后应切到新会话且无旧确认：active=%q confirm=%+v", v.ActiveSessionID, v.CardConfirm)
	}
	if err := c.SelectSession("s1"); err != nil {
		t.Fatalf("OpenWorkspace 后切回 s1: %v", err)
	}
	if v := c.View(); v.CardConfirm != nil || len(m3TestViewCard(t, v, "card-q-1").DraftAnswers) != 0 {
		t.Fatalf("OpenWorkspace 后切回 s1 旧草稿/确认不得恢复：confirm=%+v", v.CardConfirm)
	}
}

// TestM3P4bViewOverlaysDraftsAndConfirmCopies 验证 View 的草稿 overlay：
// controller 草稿优先于 provider DraftAnswers（合并为新 map）、不动 Question.Answers、无草稿保持 nil；
// View 返回的草稿/确认都是副本，调用方篡改不污染 provider/controller。
func TestM3P4bViewOverlaysDraftsAndConfirmCopies(t *testing.T) {
	providerBase := map[string]string{"q1": "provider-草稿", "q2": "provider-保留"}
	card := m3P4bQuestionCard()
	card.Question.Answers = map[string]string{"q1": "历史持久答案"}
	card.DraftAnswers = providerBase
	f := newM3P4bFake(card, m3P4bAbandonCard())
	c := NewM3Controller(f)

	// 无 controller 草稿：provider 草稿原样（深拷贝）暴露，且确认在无 CardAction 时为空。
	v := c.View()
	if v.CardConfirm != nil {
		t.Fatalf("未点击危险动作时不应有确认：%+v", v.CardConfirm)
	}
	if got := m3TestViewCard(t, v, "card-q-1").DraftAnswers; !reflect.DeepEqual(got, providerBase) {
		t.Fatalf("无 controller 草稿时应保持 provider 草稿：%+v", got)
	}

	// controller 草稿优先：q1 覆盖 provider，q2 保留 provider 值；每次 View 都得到独立的 map。
	c.SetCardAnswer("card-q-1", "q1", "用户-草稿")
	v = c.View()
	ucard := m3TestViewCard(t, v, "card-q-1")
	want := map[string]string{"q1": "用户-草稿", "q2": "provider-保留"}
	if !reflect.DeepEqual(ucard.DraftAnswers, want) {
		t.Fatalf("draft 必须优先于 provider 且合并保留未覆盖项：%+v", ucard.DraftAnswers)
	}
	if !reflect.DeepEqual(ucard.Question.Answers, map[string]string{"q1": "历史持久答案"}) {
		t.Fatalf("草稿 overlay 不得改 Question.Answers 持久值：%+v", ucard.Question.Answers)
	}
	if !reflect.DeepEqual(providerBase, map[string]string{"q1": "provider-草稿", "q2": "provider-保留"}) {
		t.Fatalf("View overlay 不得修改 provider 的草稿 map：%+v", providerBase)
	}
	ucard.DraftAnswers["q1"] = "篡改"
	ucard.Question.Answers["q1"] = "篡改持久"
	v2 := c.View()
	ucard2 := m3TestViewCard(t, v2, "card-q-1")
	if ucard2.DraftAnswers["q1"] != "用户-草稿" || ucard2.DraftAnswers["q2"] != "provider-保留" {
		t.Fatalf("修改 View 的 DraftAnswers 不得污染后续 View/controller 草稿：%+v", ucard2.DraftAnswers)
	}
	if ucard2.Question.Answers["q1"] != "历史持久答案" || providerBase["q1"] != "provider-草稿" {
		t.Fatalf("修改 View 的 Question.Answers 不得污染 provider：q=%+v base=%+v", ucard2.Question.Answers, providerBase)
	}

	// 确认快照副本。
	c.CardAction("card-abandon-run-1-step-w", "abandon")
	c.SetConfirmReason("原始原因")
	v = c.View()
	if v.CardConfirm == nil || v.CardConfirm.Reason != "原始原因" {
		t.Fatalf("待确认应暴露原始原因：%+v", v.CardConfirm)
	}
	v.CardConfirm.Reason = "篡改原因"
	v.CardConfirm.ReviewedDiff = true
	if got := c.View().CardConfirm; got == nil || got.Reason != "原始原因" || got.ReviewedDiff {
		t.Fatalf("修改 View.CardConfirm 不得污染 controller：%+v", got)
	}

	// 仅当卡片在视图中时草稿才叠加；其它卡的草稿不串卡。
	c.SetCardAnswer("card-q-1", "q2", "仅 q2")
	other := m3TestViewCard(t, c.View(), "card-abandon-run-1-step-w")
	if other.DraftAnswers != nil {
		t.Fatalf("其他卡不应带草稿：%+v", other.DraftAnswers)
	}
}

// TestDefaultM3ActionsWiresP4bCallbacks 验证 defaultM3Actions 在 c!=nil 时补齐全部 P4b 回调并路由到
// 控制器（c==nil 时保持入参不变、不 panic）；回答/确认路径确实通过回调走通。
func TestDefaultM3ActionsWiresP4bCallbacks(t *testing.T) {
	if got := defaultM3Actions(nil, M3Actions{}); got.SetCardAnswer != nil || got.SubmitCardAnswer != nil ||
		got.CardAction != nil || got.SetConfirmReason != nil || got.SetReviewedDiff != nil ||
		got.ConfirmCardAction != nil || got.CancelCardConfirm != nil {
		t.Fatalf("c==nil 时不应注入 P4b 回调：%+v", got)
	}
	custom := M3Actions{SetCardAnswer: func(string, string, string) {}}
	if got := defaultM3Actions(nil, custom); got.SetCardAnswer == nil {
		t.Fatal("c==nil 时应原样保留调用方回调")
	}

	f := newM3P4bFake(m3P4bQuestionCard(), m3P4bAbandonCard())
	c := NewM3Controller(f)
	a := defaultM3Actions(c, M3Actions{})
	if a.SetCardAnswer == nil || a.SubmitCardAnswer == nil || a.CardAction == nil || a.SetConfirmReason == nil ||
		a.SetReviewedDiff == nil || a.ConfirmCardAction == nil || a.CancelCardConfirm == nil {
		t.Fatalf("defaultM3Actions 必须补齐全部 P4b 回调：%+v", a)
	}

	a.SetCardAnswer("card-q-1", "q1", "方案A")
	if got := c.View().Cards[0].DraftAnswers["q1"]; got != "方案A" {
		t.Fatalf("SetCardAnswer 回调应写入草稿：%q", got)
	}
	if !a.SubmitCardAnswer("card-q-1") {
		t.Fatalf("SubmitCardAnswer 回调应提交成功：notice=%q", c.View().Notice)
	}
	if len(f.commandCopies()) != 1 || f.commandCopies()[0].Kind != "questions.answer" {
		t.Fatalf("SubmitCardAnswer 回调应经 sink 发送 questions.answer：%+v", f.commandCopies())
	}

	a.CardAction("card-abandon-run-1-step-w", "abandon")
	a.SetConfirmReason("回调确认原因")
	a.SetReviewedDiff(true)
	if v := c.View(); v.CardConfirm == nil || v.CardConfirm.Reason != "回调确认原因" || !v.CardConfirm.ReviewedDiff {
		t.Fatalf("确认回调应更新控制器确认视图：%+v", v.CardConfirm)
	}
	a.CancelCardConfirm()
	if c.View().CardConfirm != nil {
		t.Fatal("CancelCardConfirm 回调应清空确认")
	}
	a.CardAction("card-abandon-run-1-step-w", "abandon")
	a.SetConfirmReason("回调确认原因2")
	if !a.ConfirmCardAction("card-abandon-run-1-step-w", "abandon") {
		t.Fatalf("ConfirmCardAction 回调应提交成功：notice=%q", c.View().Notice)
	}
	cmds := f.commandCopies()
	if len(cmds) != 2 || cmds[1].Kind != "stop.abandon" || c.View().CardConfirm != nil {
		t.Fatalf("ConfirmCardAction 回调应发送 stop.abandon 并清确认：cmds=%+v confirm=%+v", cmds, c.View().CardConfirm)
	}
}

// TestM3CardActionConfirmMinimalAbandonCardWithoutPayload 验证危险动作的权威门槛是 Engine 的
// Action.Enabled 与可确定的 StepID（Card.StepID 或 Abandon.StepID）：只有最小 abandon 卡（无 Abandon
// 只读负载）时仍可按 Enabled 动作打开确认并提交 stepId；而 Abandoned=true 的陈旧 Enabled 声明被拒绝。
func TestM3CardActionConfirmMinimalAbandonCardWithoutPayload(t *testing.T) {
	card := CardView{
		ID: "card-abandon-minimal", Kind: CardKindAbandon, SessionID: "s1", RunID: "run-1", StepID: "step-min",
		Status: "cancelling", Title: "等待停止证据",
		Actions: []CardButton{{
			Action: "abandon", Label: "放弃等待", CommandKind: "stop.abandon", Enabled: true, Dangerous: true,
		}},
	}
	if got := m3CardRenderActions(card); len(got) != 1 || got[0].Action != "abandon" {
		t.Fatalf("最小 abandon 卡（无 Abandon 负载但 StepID 可确定）应渲染 enabled abandon 动作：%+v", got)
	}
	if _, stepID, ok, why := m3AbandonActionState(card); !ok || stepID != "step-min" {
		t.Fatalf("最小 abandon 卡应可确认且取 Card.StepID：ok=%v stepID=%q why=%q", ok, stepID, why)
	}

	f := newM3P4bFake(card)
	c := NewM3Controller(f)
	c.CardAction(card.ID, "abandon")
	if confirm := c.View().CardConfirm; confirm == nil || confirm.CardID != card.ID || confirm.Action != "abandon" ||
		!confirm.NeedReason || confirm.StepID != "step-min" || confirm.StepStatus != "cancelling" {
		t.Fatalf("最小 abandon 卡应能打开确认区：%+v", confirm)
	}
	if targetText := strings.Join(m3CardConfirmTargetLines(*c.View().CardConfirm), "\n"); !strings.Contains(targetText, "StepID：step-min") {
		t.Fatalf("最小 abandon 卡确认区也应展示 StepID：%s", targetText)
	}
	c.SetConfirmReason("等待过久，放弃等待")
	if !c.ConfirmCardAction(card.ID, "abandon") {
		t.Fatalf("填写原因后应可确认最小 abandon 卡：notice=%q", c.View().Notice)
	}
	cmds := f.commandCopies()
	if len(cmds) != 1 || cmds[0].Kind != "stop.abandon" {
		t.Fatalf("应发送 1 条 stop.abandon：%+v", cmds)
	}
	confirmed, reason, actor, stepID, _ := m3TestDecodeAbandonPayload(t, cmds[0].Payload)
	if !confirmed || reason != "等待过久，放弃等待" || actor != "local-user" || stepID != "step-min" {
		t.Fatalf("最小 abandon 卡 payload 应取 Card.StepID：%v %q %q %q", confirmed, reason, actor, stepID)
	}

	// Abandoned=true 时即使动作被误标 Enabled=true 也只能只读、不得确认或发送。
	abandoned := card
	abandoned.ID = "card-abandon-minimal-abandoned"
	abandoned.Abandon = &AbandonCardView{StepID: "step-min", Abandoned: true, Warning: "已放弃等待：保留墓碑与写域阻断"}
	if got := m3CardRenderActions(abandoned); len(got) != 0 {
		t.Fatalf("Abandoned=true 的卡不得渲染动作按钮：%+v", got)
	}
	f.setCardsFor("s1", []CardView{abandoned})
	c2 := NewM3Controller(f)
	c2.CardAction(abandoned.ID, "abandon")
	if c2.View().CardConfirm != nil || !strings.Contains(c2.View().Notice, "已放弃等待") {
		t.Fatalf("Abandoned=true 的卡不得确认：confirm=%+v notice=%q", c2.View().CardConfirm, c2.View().Notice)
	}
	before := len(f.commandCopies())
	if c2.ConfirmCardAction(abandoned.ID, "abandon") {
		t.Fatal("Abandoned=true 的卡不得确认成功")
	}
	if len(f.commandCopies()) != before {
		t.Fatalf("Abandoned=true 的卡确认不得调用 sink：before=%d after=%d", before, len(f.commandCopies()))
	}
}

// TestM3P4bRenderingHelpersOnlyExposeWiredInteractiveControls 用纯 helper 检查渲染边界：
// 仅 pending+CanAnswer（且未声明 disabled answer 动作）的问题卡可交互；approval→approve、merge→merge、
// abandon→abandon（危险需确认）；review→retry（P4d-1 非危险，Enabled 才可点）；review 宿主的 rework/
// 未知动作即使 Enabled=true 也不渲染；禁用原因来自真实字段；草稿/选项 helper 按原文/trim 口径。
func TestM3P4bRenderingHelpersOnlyExposeWiredInteractiveControls(t *testing.T) {
	fixture := m3P4CardsFixture()
	// 夹具：approval 的 approve、merge 的 merge、abandon 的 abandon 是合法需确认交互；
	// review 的 retry 是 P4d-1 合法非危险直发交互；question（CanAnswer=false）无原生动作按钮。
	for i, card := range fixture {
		got := m3CardRenderActions(card)
		switch card.ID {
		case "card-merge-run-1-pkg-a":
			if len(got) != 1 || got[0].Action != "merge" || got[0].CommandKind != "package.merge" || !got[0].Dangerous {
				t.Fatalf("fixture[%d] merge 卡应渲染唯一的 merge 动作：%+v", i, got)
			}
		case "card-approval-run-1-pkg-c":
			if len(got) != 1 || got[0].Action != "approve" || got[0].CommandKind != "manual.approve" || !got[0].Dangerous {
				t.Fatalf("fixture[%d] approval 卡应渲染唯一的 approve 动作：%+v", i, got)
			}
		case "card-abandon-run-1-step-w":
			if len(got) != 1 || got[0].Action != "abandon" || got[0].CommandKind != "stop.abandon" || !got[0].Dangerous {
				t.Fatalf("fixture[%d] abandon 卡应渲染唯一的 abandon 动作：%+v", i, got)
			}
		case "card-review-run-1-pkg-b-incomplete":
			if len(got) != 1 || got[0].Action != "retry" || got[0].CommandKind != "rework.retry" || got[0].Dangerous {
				t.Fatalf("fixture[%d] review 卡应渲染唯一的非危险 retry 动作：%+v", i, got)
			}
		default:
			if len(got) != 0 {
				t.Fatalf("fixture[%d] %q 不应渲染任何卡片动作按钮：%+v", i, card.ID, got)
			}
		}
	}
	qcard := fixture[1]
	if ok, why := m3QuestionAnswerable(qcard); ok || why == "" {
		t.Fatalf("CanAnswer=false 的问题卡必须不可答且给出原因：ok=%v why=%q", ok, why)
	}

	// 合法可答问题卡：可回答但 answer 动作由提交控件承载、不额外渲染成按钮。
	canAnswer := m3P4bQuestionCard()
	if ok, why := m3QuestionAnswerable(canAnswer); !ok {
		t.Fatalf("pending+CanAnswer=true 且 answer enabled 应可答：%s", why)
	}
	if got := m3CardRenderActions(canAnswer); len(got) != 0 {
		t.Fatalf("answer 不应作为额外动作按钮渲染（只由提交控件承载）：%+v", got)
	}
	// 选项选中态来自 DraftAnswers（trim 口径），空草稿无选中项。
	if !m3QuestionOptionSelected("方案A", "方案A") || !m3QuestionOptionSelected(" 方案A ", "方案A") || m3QuestionOptionSelected("方案B", "方案A") || m3QuestionOptionSelected("", "方案A") {
		t.Fatal("m3QuestionOptionSelected 应按 trim 口径匹配草稿且空草稿不选中")
	}

	// disabled answer 动作（即使 CanAnswer=true）不得绕过：不可答 + 动作真实原因。
	disabledAnswer := m3P4bQuestionCard()
	disabledAnswer.Actions[0].Enabled = false
	disabledAnswer.Actions[0].DisabledReason = "回答动作暂不可用：run 有在飞步骤"
	if ok, why := m3QuestionAnswerable(disabledAnswer); ok || !strings.Contains(why, "run 有在飞步骤") {
		t.Fatalf("disabled answer 动作必须不可答并给真实原因：ok=%v why=%q", ok, why)
	}
	// CanAnswer=false 时优先展示 Question.AnswerReason。
	noAnswer := m3P4bQuestionCard()
	noAnswer.Question.CanAnswer = false
	noAnswer.Question.AnswerReason = "run 正在运行，暂不能回答"
	noAnswer.Actions[0].Enabled = false
	noAnswer.Actions[0].DisabledReason = "禁用动作原因"
	if ok, why := m3QuestionAnswerable(noAnswer); ok || why != "run 正在运行，暂不能回答" {
		t.Fatalf("CanAnswer=false 应展示 AnswerReason：ok=%v why=%q", ok, why)
	}

	// 已接线动作渲染：merge/approve 危险动作；review 只渲染 retry（非危险直发），review 宿主的 rework/unknown 不渲染。
	for _, card := range m3P4bMixedActionCards() {
		got := m3CardRenderActions(card)
		switch card.ID {
		case "card-merge-mixed":
			if len(got) != 1 || got[0].Action != "merge" {
				t.Fatalf("merge 卡的 P4c merge 动作应渲染：%+v", got)
			}
		case "card-approval-mixed":
			if len(got) != 1 || got[0].Action != "approve" {
				t.Fatalf("approval 卡的 P4c approve 动作应渲染：%+v", got)
			}
		case "card-review-mixed":
			if len(got) != 1 || got[0].Action != "retry" || got[0].CommandKind != "rework.retry" || got[0].Dangerous {
				t.Fatalf("review 卡的 P4d-1 retry 动作应渲染，manual.rework/unknown 不渲染：%+v", got)
			}
		default:
			if len(got) != 0 {
				t.Fatalf("%q 的未接线动作不得渲染：%+v", card.ID, got)
			}
		}
	}
	// abandon 卡上同时混入 merge/approve/rework 时只渲染 abandon。
	mixed := m3P4bAbandonCard()
	mixed.Actions = append(mixed.Actions,
		CardButton{Action: "merge", Label: "合并", CommandKind: "package.merge", Enabled: true, Dangerous: true},
		CardButton{Action: "approve", Label: "放行", CommandKind: "manual.approve", Enabled: true, Dangerous: true},
		CardButton{Action: "retry", Label: "重试", CommandKind: "rework.retry", Enabled: true},
	)
	if got := m3CardRenderActions(mixed); len(got) != 1 || got[0].Action != "abandon" {
		t.Fatalf("abandon 卡只应渲染该卡型白名单动作：%+v", got)
	}

	// Abandoned 卡只读（不渲染按钮）；disabled abandon 渲染禁用按钮 + 真实原因；CommandKind 不符不渲染。
	abandoned := m3P4bAbandonCard()
	abandoned.Abandon.Abandoned = true
	if got := m3CardRenderActions(abandoned); len(got) != 0 {
		t.Fatalf("已放弃等待卡不应渲染动作按钮：%+v", got)
	}
	disabledAbandon := m3P4bAbandonCard()
	disabledAbandon.Actions[0].Enabled = false
	disabledAbandon.Actions[0].DisabledReason = "停止证据已证实，无需放弃等待；仅只读展示"
	if got := m3CardRenderActions(disabledAbandon); len(got) != 1 {
		t.Fatalf("disabled abandon 应渲染为禁用按钮（可显示原因）：%+v", got)
	}
	if _, _, ok, reason := m3AbandonActionState(disabledAbandon); ok || !strings.Contains(reason, "停止证据已证实") {
		t.Fatalf("disabled abandon 应返回真实原因：ok=%v reason=%q", ok, reason)
	}
	badKind := m3P4bAbandonCard()
	badKind.Actions[0].CommandKind = "manual.approve"
	if got := m3CardRenderActions(badKind); len(got) != 0 {
		t.Fatalf("CommandKind 不符的 abandon 不得渲染为已支持动作：%+v", got)
	}
	if _, _, ok, reason := m3AbandonActionState(badKind); ok || !strings.Contains(reason, "不在 P4c 白名单") {
		t.Fatalf("CommandKind 不符应拒绝且给出原因：ok=%v reason=%q", ok, reason)
	}

	// m3QuestionAnswers 只含真实题目 ID 的非空原文值，不 trim、不夹带未知键。
	q := m3P4bQuestionCard().Question
	answers := m3QuestionAnswers(q, map[string]string{
		"q1": " 方案A ", "q2": "   ", "unknown": "不应提交",
	})
	if !reflect.DeepEqual(answers, map[string]string{"q1": " 方案A "}) {
		t.Fatalf("m3QuestionAnswers 应过滤空值/未知键并保留原文：%+v", answers)
	}
	// nil 题目（防御分支）不 panic、返回非 nil 空 answers。
	if got := m3QuestionAnswers(nil, map[string]string{"q": "x"}); got == nil || len(got) != 0 {
		t.Fatalf("m3QuestionAnswers(nil) 应返回空 map 且不 panic：%#v", got)
	}

	// m3CardSignals.retain：按当前 cards/confirm 清理陈旧 key（长会话 map 不只增）；
	// 只保留当前可答无选项题的文本信号，以及当前 pendingConfirm 的原因/复核信号。
	sigs := newM3CardSignals()
	_ = sigs.questionText("card-old", "q")
	_ = sigs.confirmReason("card-old", "abandon")
	_ = sigs.reviewedDiff("card-old", "abandon")
	sigs.retain(nil, nil)
	if len(sigs.texts) != 0 || len(sigs.confirmReasons) != 0 || len(sigs.reviewedDiffs) != 0 {
		t.Fatalf("retain(nil,nil) 应清空旧信号：texts=%d reasons=%d diffs=%d", len(sigs.texts), len(sigs.confirmReasons), len(sigs.reviewedDiffs))
	}
	keep := m3P4bQuestionCard()
	_ = sigs.questionText(keep.ID, "q1") // 选项题：不渲染文本输入，不应保留
	_ = sigs.questionText(keep.ID, "q2") // 自由文本：应保留
	sigs.retain([]CardView{keep}, nil)
	if _, ok := sigs.texts[m3CardSignalKey(keep.ID, "q1")]; ok {
		t.Fatal("retain 不应保留选项题的文本信号")
	}
	if _, ok := sigs.texts[m3CardSignalKey(keep.ID, "q2")]; !ok {
		t.Fatal("retain 应保留可答自由文本题的信号")
	}
	confirm := &CardConfirmView{CardID: keep.ID, Action: "abandon"}
	_ = sigs.confirmReason(keep.ID, "abandon")
	_ = sigs.reviewedDiff(keep.ID, "abandon")
	sigs.retain([]CardView{keep}, confirm)
	if len(sigs.confirmReasons) != 1 || len(sigs.reviewedDiffs) != 1 {
		t.Fatalf("retain 应保留当前 confirm 的原因/复核信号：reasons=%d diffs=%d", len(sigs.confirmReasons), len(sigs.reviewedDiffs))
	}
	sigs.retain([]CardView{keep}, nil)
	if len(sigs.confirmReasons) != 0 || len(sigs.reviewedDiffs) != 0 {
		t.Fatalf("confirm 清空后 retain 应清理原因/复核信号：reasons=%d diffs=%d", len(sigs.confirmReasons), len(sigs.reviewedDiffs))
	}
}
