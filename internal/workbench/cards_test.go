package workbench_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

// 编译期确认真实 Backend 满足 ui.M3CardsProvider 与 ui.CardCommandSink（P4b 卡片桥）。
var _ ui.M3CardsProvider = (*workbench.Backend)(nil)
var _ ui.CardCommandSink = (*workbench.Backend)(nil)

// cardsQuestionRaw1 是首轮问题批次：一个 blocking 带选项问题、一个非 blocking 空选项问题。
const cardsQuestionRaw1 = `{"questions":[{"id":"Q-1","text":"是否需要保留旧的导入格式？","options":["保留","不保留"],"blocking":true},{"id":"Q-2","text":"补充说明（可空）","options":[],"blocking":false}]}`

// cardsQuestionRaw2 是同一会话第二轮的新问题批次（无 blocking）。
const cardsQuestionRaw2 = `{"questions":[{"id":"R-1","text":"第二轮是否继续？","options":["继续","停止"],"blocking":false}]}`

// cardsSecondQuestionToken 是第二轮用户输入的标记：Runner 据此选择另一份 questions.json。
const cardsSecondQuestionToken = "第二轮问题"

// cardsNoQuestionsToken 是「完成但不产出 questions.json」步骤的输入标记。
const cardsNoQuestionsToken = "无问题"

// cardsQuestionRunner 是纯本地脚本 Runner：对真实 Engine 的只读步骤，把 questions.json 写进成员
// outbox 白名单（与 Engine 的真实出题路径一致），由 Engine 收集为权威 handoff 并解析成问题卡。
// 不调用模型/CLI/网络，不提交 Git。首轮写 cardsQuestionRaw1；prompt 含 cardsSecondQuestionToken 的
// 续聊轮写 cardsQuestionRaw2；prompt 含 cardsNoQuestionsToken 时不写任何问题文件（保持无卡）。
func cardsQuestionRunner(hits *atomic.Int64) engine.Runner {
	return engine.RunnerFunc(func(_ context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		if hits != nil {
			hits.Add(1)
		}
		if spec.WorkPackageID != "" || !spec.ReadOnly {
			err := fmt.Errorf("cards runner 只允许无包只读步骤: pkg=%q readonly=%v", spec.WorkPackageID, spec.ReadOnly)
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		if strings.Contains(spec.Prompt, cardsNoQuestionsToken) {
			// 真实完成但不产出 questions.json：用于验证「Engine 会话存在但没有卡」不合成占位卡。
			return engine.StepResult{
				SessionID: "backend-" + string(spec.MemberID),
				Final:     "未产出问题",
				ExitCode:  0, Delivered: true, WriteState: engine.WriteNone,
			}, nil
		}
		raw := cardsQuestionRaw1
		if strings.Contains(spec.Prompt, cardsSecondQuestionToken) {
			raw = cardsQuestionRaw2
		}
		root := spec.Worktree
		if root == "" {
			root = spec.Cwd
		}
		dir := filepath.Join(root, ".coagents", "outbox", string(spec.MemberID))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		if err := os.WriteFile(filepath.Join(dir, "questions.json"), []byte(raw), 0o644); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		emit(engine.StepEvent{Kind: engine.EvDelivered, Delivered: true, SessionID: "backend-" + string(spec.MemberID), Cwd: spec.Cwd})
		return engine.StepResult{
			SessionID: "backend-" + string(spec.MemberID),
			Final:     "已输出 questions.json，等待用户回答",
			ExitCode:  0, Delivered: true, WriteState: engine.WriteNone,
		}, nil
	})
}

// cardsQuestionAnswerRunner 是 P4b 回答端到端用的纯本地 Runner：普通步骤把 questions.json 写进 outbox；
// 回答成功后 Engine 在同一 run 建立的只读 Continue 续步（StepID 以 step-answer- 开头，与 Engine 冻结的
// answerStepID 契约一致）只回报完成，不再产出新问题（避免无限出题）；prompt 含 cardsNoQuestionsToken
// 时不产出问题；prompt 含 cardsSecondQuestionToken 的新 run 步骤改写出第二轮问题批次 cardsQuestionRaw2。
func cardsQuestionAnswerRunner(hits *atomic.Int64) engine.Runner {
	return engine.RunnerFunc(func(_ context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		if hits != nil {
			hits.Add(1)
		}
		if spec.WorkPackageID != "" || !spec.ReadOnly {
			err := fmt.Errorf("cards answer runner 只允许无包只读步骤: pkg=%q readonly=%v", spec.WorkPackageID, spec.ReadOnly)
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		backendSession := "backend-" + string(spec.MemberID)
		if strings.HasPrefix(spec.ID, "step-answer-") {
			emit(engine.StepEvent{Kind: engine.EvDelivered, Delivered: true, SessionID: backendSession, Cwd: spec.Cwd})
			return engine.StepResult{SessionID: backendSession, Final: "已收到问题回答，继续完成", ExitCode: 0, Delivered: true, WriteState: engine.WriteNone}, nil
		}
		if strings.Contains(spec.Prompt, cardsNoQuestionsToken) {
			emit(engine.StepEvent{Kind: engine.EvDelivered, Delivered: true, SessionID: backendSession, Cwd: spec.Cwd})
			return engine.StepResult{SessionID: backendSession, Final: "未产出问题", ExitCode: 0, Delivered: true, WriteState: engine.WriteNone}, nil
		}
		raw := cardsQuestionRaw1
		if strings.Contains(spec.Prompt, cardsSecondQuestionToken) {
			raw = cardsQuestionRaw2
		}
		root := spec.Worktree
		if root == "" {
			root = spec.Cwd
		}
		dir := filepath.Join(root, ".coagents", "outbox", string(spec.MemberID))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		if err := os.WriteFile(filepath.Join(dir, "questions.json"), []byte(raw), 0o644); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		emit(engine.StepEvent{Kind: engine.EvDelivered, Delivered: true, SessionID: backendSession, Cwd: spec.Cwd})
		return engine.StepResult{SessionID: backendSession, Final: "已输出 questions.json，等待用户回答", ExitCode: 0, Delivered: true, WriteState: engine.WriteNone}, nil
	})
}

// cardsWaitCardStatus 等待会话内指定卡片进入 want 状态（Engine 在命令/步骤更新后重建投影），返回该卡。
func cardsWaitCardStatus(t *testing.T, f *fixture, sessionID, cardID, want string) engine.Card {
	t.Helper()
	deadline := time.Now().Add(p2WaitTimeout)
	var last *engine.Card
	for time.Now().Before(deadline) {
		for _, c := range cardsForSession(f.eng.Projection(), sessionID) {
			if c.ID != cardID {
				continue
			}
			cc := c
			last = &cc
			if c.Status == want {
				return c
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if last == nil {
		t.Fatalf("等待会话 %s 的卡片 %s 进入 %s 超时：会话中没有该卡", sessionID, cardID, want)
	}
	t.Fatalf("等待卡片 %s 进入 %s 超时（当前 status=%s reason=%q）", cardID, want, last.Status, last.Reason)
	return engine.Card{}
}

func cardsForSession(ep engine.Projection, sessionID string) []engine.Card {
	var out []engine.Card
	for _, c := range ep.Cards {
		if c.SessionID == sessionID {
			out = append(out, c)
		}
	}
	return out
}

// cardsWaitEngineCards 等待真实 Engine 投影中某会话的卡片达到 want 张（Engine 在步骤完成时构建卡片），
// 返回该时刻的 Engine 卡片（按 Engine 原顺序），用于与 Backend.M3Cards 的结果逐项对照。
func cardsWaitEngineCards(t *testing.T, f *fixture, sessionID string, want int) []engine.Card {
	t.Helper()
	deadline := time.Now().Add(p2WaitTimeout)
	var last []engine.Card
	for time.Now().Before(deadline) {
		last = cardsForSession(f.eng.Projection(), sessionID)
		if len(last) == want {
			return last
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("等待会话 %s 的 Engine 卡片达到 %d 张超时（当前 %d 张）", sessionID, want, len(last))
	return nil
}

func cardsReadFeed(t *testing.T, f *fixture, runID string) []byte {
	t.Helper()
	path := filepath.Join(f.eng.Store().RunDir(runID), "feed.jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 run %s 的 feed.jsonl: %v", runID, err)
	}
	return raw
}

// TestBackendM3CardsFiltersSessionAndPreservesFields 用真实 store/git/Engine/脚本 Runner 驱动
// Backend.M3Cards：脚本 Runner 把 questions.json 写进真实 outbox → Engine 收集为权威 handoff 并
// 解析出问题卡。验证：
//   - 只按 Card.SessionID 精确过滤，两会话只返回目标会话的卡，且保持 Engine 顺序（不排序/不去重）；
//   - 顶层字段、QuestionCard 绑定/题面/选项/blocked 摘要等逐字段与源事实一致；P4b 下 pending 可答
//     问题卡带 CanAnswer=true + enabled 的 answer 动作（questions.answer），M3Cards 仍不填 UI 草稿；
//   - 先经 SubmitCardCommand 回答第一轮 blocking 问题（P4b 下 blocking 未答时普通 continue 被 Engine 拒绝），
//     同一会话第二轮续聊产生新 run 的第二张问题卡：两张卡都返回且顺序与 Engine 一致，第一轮题面仍原样保留；
//   - 空/未知/草稿（有或没有其它会话卡）返回空且无 error，不合成 placeholder；
//   - 返回的 []ui.CardView 每次独立：修改一次返回值不影响后续调用、Engine 投影、feed、Runner/模型计数。
func TestBackendM3CardsFiltersSessionAndPreservesFields(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, cardsQuestionAnswerRunner(hits))
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef("refs/heads/main"))

	// 草稿会话：没有 Engine 会话，返回空且无错误。
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace(analyst): %v", err)
	}
	if draft := p2FindSession(t, b.Projection(), "ws-1"); draft.Frozen || draft.Closed {
		t.Fatalf("ws-1 此时应为未冻结草稿: %+v", draft)
	}
	if got, err := b.M3Cards("ws-1"); err != nil || len(got) != 0 {
		t.Fatalf("草稿会话应返回空卡片且无错误，实际 cards=%+v err=%v", got, err)
	}

	// 第一轮：真实 Runner 写 outbox/questions.json → Engine 生成 pending 问题卡。
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "请先澄清需求"}); err != nil {
		t.Fatalf("ws-1 首轮 submit-input: %v", err)
	}
	run1, run1State := p2CurrentRun(t, f, "ws-1")
	step1 := p2StepByKind(t, run1State, engine.StepKindInitial)
	engineCards1 := cardsWaitEngineCards(t, f, "ws-1", 1)
	if engineCards1[0].Kind != engine.CardKindQuestion || engineCards1[0].Question == nil {
		t.Fatalf("首轮真实 Engine 应产生问题卡: %+v", engineCards1[0])
	}
	views1, err := b.M3Cards("ws-1")
	if err != nil {
		t.Fatalf("M3Cards(ws-1) 首轮返回错误: %v", err)
	}
	if len(views1) != 1 {
		t.Fatalf("ws-1 首轮应返回 1 张卡，实际 %d: %+v", len(views1), views1)
	}
	v := views1[0]
	if v.ID != engineCards1[0].ID || v.Kind != engine.CardKindQuestion || v.SessionID != "ws-1" || v.RunID != run1 ||
		v.PackageID != "" || v.StepID != step1.ID || v.MemberID != p2AnalystMember || v.Status != "pending" ||
		!v.Blocking || v.Title != "待回答问题" || v.Summary != "共 2 个问题，其中 1 个阻塞" || v.Reason != "" {
		t.Fatalf("问题卡顶层字段与真实 Engine 事实不一致: %+v（run=%s step=%s）", v, run1, step1.ID)
	}
	if v.Question == nil {
		t.Fatal("问题卡应带 Question 负载")
	}
	q := v.Question
	wantQuestions := []ui.QuestionSpec{
		{ID: "Q-1", Text: "是否需要保留旧的导入格式？", Options: []string{"保留", "不保留"}, Blocking: true},
		{ID: "Q-2", Text: "补充说明（可空）", Options: []string{}, Blocking: false},
	}
	if !reflect.DeepEqual(q.Questions, wantQuestions) {
		t.Fatalf("题面/选项/blocking 应完整保留且选项独立复制: got=%+v want=%+v", q.Questions, wantQuestions)
	}
	if q.RequestID == "" || q.RequestID != engineCards1[0].Question.RequestID || q.Digest != engineCards1[0].Question.Digest {
		t.Fatalf("RequestID/Digest 必须与 Engine 问题卡一致: got=%+v engine=%+v", q, engineCards1[0].Question)
	}
	if q.Digest != engine.QuestionsDigest([]byte(cardsQuestionRaw1)) {
		t.Fatalf("Digest 应绑定首轮 questions.json 原文: got=%s want=%s", q.Digest, engine.QuestionsDigest([]byte(cardsQuestionRaw1)))
	}
	if q.CardID != v.ID || q.SessionID != "ws-1" || q.StepID != step1.ID || q.MemberID != p2AnalystMember || q.RunID != run1 || q.Status != "pending" {
		t.Fatalf("QuestionCard 的绑定字段应取顶层卡片事实: %+v", q)
	}
	// P4b：run 已空闲、无在飞步骤的 pending 问题卡可答；CanAnswer/AnswerReason 与 Actions 必须如实映射 Engine claims。
	if q.Answered || !q.CanAnswer || len(q.Answers) != 0 || q.AnsweredActionID != "" || q.AnswerStepID != "" {
		t.Fatalf("P4b pending 可答问题卡应为 CanAnswer=true 且未回答：%+v", q)
	}
	if q.AnswerReason != engineCards1[0].Question.AnswerReason || q.AnswerReason != "" {
		t.Fatalf("可答问题的 AnswerReason 应为空并如实映射 Engine：got=%q engine=%q", q.AnswerReason, engineCards1[0].Question.AnswerReason)
	}
	if len(engineCards1[0].Actions) != 1 {
		t.Fatalf("前置：P4b Engine 的 pending 问题卡应声明 1 个 answer 动作：%+v", engineCards1[0].Actions)
	}
	if len(v.Actions) != 1 || v.Actions[0].Action != "answer" || v.Actions[0].Label != "提交回答" ||
		v.Actions[0].CommandKind != "questions.answer" || !v.Actions[0].Enabled || v.Actions[0].DisabledReason != "" || v.Actions[0].Dangerous {
		t.Fatalf("P4b 问题卡应只带 enabled 的 answer 动作（questions.answer），字段与 Engine 一致：%+v", v.Actions)
	}
	if v.DraftAnswers != nil || v.Review != nil || v.Approval != nil || v.Merge != nil || v.Abandon != nil {
		t.Fatalf("问题卡不应带草稿或其它 Kind 的负载: %+v", v)
	}

	// 回答第一轮 blocking 问题（真实 questions.answer 经 Backend.SubmitCardCommand）：Q-1 选「保留」，
	// Q-2 用含 cardsNoQuestionsToken 的原文，让 cardsQuestionAnswerRunner 的 step-answer-* 续步不产出新题。
	answerPayload, err := json.Marshal(engine.QuestionAnswerPayload{
		RequestID: q.RequestID, Digest: q.Digest,
		Answers: map[string]string{"Q-1": "保留", "Q-2": cardsNoQuestionsToken + "：回答补充"},
	})
	if err != nil {
		t.Fatalf("编码第一轮 questions.answer payload: %v", err)
	}
	answerCmd := ui.CardCommand{
		ID: "wb-card-questions.answer-ws1-first", SessionID: "ws-1", RunID: run1, Kind: "questions.answer", Payload: answerPayload,
	}
	answerRes, err := b.SubmitCardCommand(context.Background(), answerCmd)
	if err != nil || !answerRes.Accepted || answerRes.Duplicate || answerRes.CommandID != answerCmd.ID || answerRes.Status != "answered" {
		t.Fatalf("第一轮 questions.answer 应被真实 Engine 接受：res=%+v err=%v", answerRes, err)
	}
	answeredCard := cardsWaitCardStatus(t, f, "ws-1", v.ID, "answered")
	if answeredCard.Question == nil || !answeredCard.Question.Answered || answeredCard.Question.CanAnswer ||
		answeredCard.Question.AnsweredActionID != answerCmd.ID || answeredCard.Question.AnswerStepID == "" {
		t.Fatalf("回答后卡片应只读显示 answered/AnswerActionID/AnswerStepID：%+v", answeredCard.Question)
	}
	if len(answeredCard.Actions) != 0 {
		t.Fatalf("answered 问题卡不得再声明任何 Actions：%+v", answeredCard.Actions)
	}
	p2WaitStep(t, f, run1, answeredCard.Question.AnswerStepID, engine.StepDone)
	if got, err := b.M3Cards("ws-1"); err != nil || len(got) != 1 || got[0].Status != "answered" || got[0].Question == nil || !got[0].Question.Answered {
		t.Fatalf("回答续步完成后 M3Cards 应只返回 answered 的同一张卡：cards=%+v err=%v", got, err)
	}

	// 同一会话第二轮续聊：Engine 为新 run 再产生一张 pending 问题卡，第一轮 run 的卡仍保留，
	// 共 2 张；M3Cards 必须按 Engine 顺序把两张都返回并各自绑定真实 run/step/题面。
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: cardsSecondQuestionToken + "：是否继续"}); err != nil {
		t.Fatalf("ws-1 第二轮 submit-input: %v", err)
	}
	run2, run2State := p2CurrentRun(t, f, "ws-1")
	step2 := p2StepByKind(t, run2State, engine.StepKindContinue)
	engineCards2 := cardsWaitEngineCards(t, f, "ws-1", 2)
	views2, err := b.M3Cards("ws-1")
	if err != nil {
		t.Fatalf("M3Cards(ws-1) 第二轮返回错误: %v", err)
	}
	if len(views2) != 2 {
		t.Fatalf("ws-1 第二轮应返回 2 张问题卡，实际 %d: %+v", len(views2), views2)
	}
	for i := range engineCards2 {
		if views2[i].ID != engineCards2[i].ID || views2[i].Kind != engine.CardKindQuestion || views2[i].SessionID != "ws-1" {
			t.Fatalf("M3Cards 必须保持 Engine 卡片顺序（第 %d 张）: got=%+v engine=%+v", i, views2[i], engineCards2[i])
		}
	}
	var oldCard, newCard *ui.CardView
	for i := range views2 {
		switch views2[i].RunID {
		case run1:
			oldCard = &views2[i]
		case run2:
			newCard = &views2[i]
		}
	}
	if oldCard == nil || newCard == nil {
		t.Fatalf("两张问题卡应分别绑定第一轮与第二轮 run: %+v", views2)
	}
	if oldCard.ID != q.CardID || oldCard.Status != "answered" || oldCard.Blocking || oldCard.Title != "已回答问题" {
		t.Fatalf("第一轮问题卡在第二轮后应保留原 ID/Run 并保持 answered 只读：%+v", *oldCard)
	}
	if oldCard.Question == nil || oldCard.Question.RequestID != q.RequestID || oldCard.Question.Digest != q.Digest {
		t.Fatalf("第一轮问题卡必须仍绑定原 RequestID/Digest: %+v", oldCard.Question)
	}
	if !oldCard.Question.Answered || oldCard.Question.CanAnswer || len(oldCard.Actions) != 0 ||
		!reflect.DeepEqual(oldCard.Question.Answers, map[string]string{"Q-1": "保留", "Q-2": cardsNoQuestionsToken + "：回答补充"}) {
		t.Fatalf("第一轮问题卡应只读显示持久 Answers、不再可答且无 Actions：q=%+v actions=%+v", oldCard.Question, oldCard.Actions)
	}
	if !reflect.DeepEqual(oldCard.Question.Questions, wantQuestions) {
		t.Fatalf("第一轮问题卡的题面/选项应保持不变: %+v", oldCard.Question.Questions)
	}
	if newCard.ID == oldCard.ID || newCard.RunID != run2 || newCard.Status != "pending" || newCard.Title != "待回答问题" ||
		newCard.StepID != step2.ID || newCard.Blocking {
		t.Fatalf("第二轮问题卡应绑定新 run/step、保持 pending 且不标 blocking: %+v", *newCard)
	}
	wantQuestions2 := []ui.QuestionSpec{{ID: "R-1", Text: "第二轮是否继续？", Options: []string{"继续", "停止"}, Blocking: false}}
	if newCard.Question == nil || !reflect.DeepEqual(newCard.Question.Questions, wantQuestions2) {
		t.Fatalf("第二轮题面/选项映射错误: %+v", newCard.Question)
	}
	if newCard.Question.Digest != engine.QuestionsDigest([]byte(cardsQuestionRaw2)) {
		t.Fatalf("第二轮 Digest 应绑定第二轮 questions.json: %s", newCard.Question.Digest)
	}
	if newCard.Question.RequestID == q.RequestID {
		t.Fatalf("不同 run 的新问题批次不得复用旧 RequestID: %q", newCard.Question.RequestID)
	}

	// 第二个会话：先建草稿（即使 Engine 已有 ws-1 的卡也只返回空），再经真实命令产生自己的问题卡。
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace 第二条会话: %v", err)
	}
	if draft := p2FindSession(t, b.Projection(), "ws-2"); draft.Frozen || draft.Closed {
		t.Fatalf("ws-2 此时应为未冻结草稿: %+v", draft)
	}
	if got, err := b.M3Cards("ws-2"); err != nil || len(got) != 0 {
		t.Fatalf("有其它会话卡时，草稿会话仍必须返回空且无错误: cards=%+v err=%v", got, err)
	}
	if got, err := b.M3Cards("ws-1"); err != nil || len(got) != 2 {
		t.Fatalf("读取 ws-2 草稿卡不应影响 ws-1 的卡: cards=%d err=%v", len(got), err)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-2", Text: "请先澄清需求"}); err != nil {
		t.Fatalf("ws-2 首轮 submit-input: %v", err)
	}
	runWS2, _ := p2CurrentRun(t, f, "ws-2")
	engineCardsWS2 := cardsWaitEngineCards(t, f, "ws-2", 1)
	viewsWS2, err := b.M3Cards("ws-2")
	if err != nil {
		t.Fatalf("M3Cards(ws-2) 返回错误: %v", err)
	}
	if len(viewsWS2) != 1 {
		t.Fatalf("ws-2 应只返回 1 张自己的问题卡，实际 %d: %+v", len(viewsWS2), viewsWS2)
	}
	if viewsWS2[0].SessionID != "ws-2" || viewsWS2[0].RunID != runWS2 || viewsWS2[0].ID != engineCardsWS2[0].ID ||
		viewsWS2[0].Question == nil || viewsWS2[0].Question.RunID != runWS2 || viewsWS2[0].Question.RequestID == q.RequestID {
		t.Fatalf("ws-2 卡片字段/绑定错误或错误复用了 ws-1 的卡: %+v", viewsWS2[0])
	}
	ws1Again, err := b.M3Cards("ws-1")
	if err != nil || len(ws1Again) != 2 {
		t.Fatalf("ws-2 产生卡后 ws-1 仍应只返回自己的 2 张: cards=%d err=%v", len(ws1Again), err)
	}
	for _, c := range ws1Again {
		if c.SessionID != "ws-1" || c.Question == nil || c.Question.RunID == runWS2 {
			t.Fatalf("ws-1 的返回不应混入 ws-2 的卡: %+v", c)
		}
	}

	// 第三个真实 Engine 会话完成但不产出 questions.json：会话存在且别的会话有卡时，本会话仍返回空。
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace 第三条会话: %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-3", Text: cardsNoQuestionsToken + "：只记录结论"}); err != nil {
		t.Fatalf("ws-3 submit-input: %v", err)
	}
	runWS3, runWS3State := p2CurrentRun(t, f, "ws-3")
	stepWS3 := p2StepByKind(t, runWS3State, engine.StepKindInitial)
	p2WaitStep(t, f, runWS3, stepWS3.ID, engine.StepDone)
	if got := cardsForSession(f.eng.Projection(), "ws-3"); len(got) != 0 {
		t.Fatalf("未产出 questions.json 的 ws-3 不应有 Engine 卡: %+v", got)
	}
	if got, err := b.M3Cards("ws-3"); err != nil || len(got) != 0 {
		t.Fatalf("真实存在但无卡的会话应返回空且无错误，实际 cards=%+v err=%v", got, err)
	}
	if got, err := b.M3Cards("ws-1"); err != nil || len(got) != 2 {
		t.Fatalf("ws-3 无卡不应影响 ws-1 的 2 张卡: cards=%d err=%v", len(got), err)
	}
	if got, err := b.M3Cards("ws-2"); err != nil || len(got) != 1 {
		t.Fatalf("ws-3 无卡不应影响 ws-2 的 1 张卡: cards=%d err=%v", len(got), err)
	}

	// 只读与独立副本：M3Cards 不改 Engine/feed，不调 Runner/模型；修改一次返回值不影响后续调用。
	epBefore := f.eng.Projection()
	versionBefore := epBefore.Version
	hitsBefore := hits.Load()
	modelBefore := f.modelHits.Load()
	feed1Before := cardsReadFeed(t, f, run1)
	feedWS2Before := cardsReadFeed(t, f, runWS2)

	firstCall, err := b.M3Cards("ws-1")
	if err != nil || len(firstCall) != 2 {
		t.Fatalf("首次 M3Cards(ws-1): cards=%d err=%v", len(firstCall), err)
	}
	secondCall, err := b.M3Cards("ws-1")
	if err != nil || len(secondCall) != 2 {
		t.Fatalf("第二次 M3Cards(ws-1): cards=%d err=%v", len(secondCall), err)
	}
	if !reflect.DeepEqual(firstCall, secondCall) {
		t.Fatalf("同一状态下连续两次 M3Cards 应返回相同内容:\nfirst=%+v\nsecond=%+v", firstCall, secondCall)
	}
	// 修改第二次返回的所有引用字段；若返回值与 Engine 投影/后续调用共享内存，第三次会被污染。
	secondCall[0].Title = "篡改标题"
	secondCall[0].Question.Questions[0].Options[0] = "篡改选项"
	secondCall[0].Question.Questions[0].Text = "篡改题干"
	secondCall[0].Question.Answers = map[string]string{"Q-1": "篡改答案"}
	secondCall[0].Actions = []ui.CardButton{{Action: "tamper", Label: "篡改动作"}}
	secondCall[0].DraftAnswers = map[string]string{"Q-1": "篡改草稿"}
	secondCall[0].Review = &ui.ReviewCardView{Verdict: "篡改"}
	thirdCall, err := b.M3Cards("ws-1")
	if err != nil || len(thirdCall) != 2 {
		t.Fatalf("第三次 M3Cards(ws-1): cards=%d err=%v", len(thirdCall), err)
	}
	if !reflect.DeepEqual(firstCall, thirdCall) {
		t.Fatalf("修改一次返回的 []ui.CardView 污染了后续读取:\nfirst=%+v\nthird=%+v", firstCall, thirdCall)
	}
	if thirdCall[0].Question.Questions[0].Options[0] == "篡改选项" {
		t.Fatal("后续读取仍看到被篡改的选项，返回值不是独立副本")
	}
	if !reflect.DeepEqual(epBefore, f.eng.Projection()) {
		t.Fatalf("M3Cards 不应修改 Engine 投影（含 Version/Cards）: before=%+v after=%+v", epBefore, f.eng.Projection())
	}
	if f.eng.Projection().Version != versionBefore {
		t.Fatalf("M3Cards 不应推进 Engine Version: before=%d after=%d", versionBefore, f.eng.Projection().Version)
	}
	if hits.Load() != hitsBefore {
		t.Fatalf("M3Cards 不应调用 Runner: before=%d after=%d", hitsBefore, hits.Load())
	}
	if f.modelHits.Load() != modelBefore {
		t.Fatalf("M3Cards 不应调用模型: before=%d after=%d", modelBefore, f.modelHits.Load())
	}
	if after := cardsReadFeed(t, f, run1); !bytes.Equal(after, feed1Before) {
		t.Fatal("M3Cards 不应改写 feed.jsonl")
	}
	if after := cardsReadFeed(t, f, runWS2); !bytes.Equal(after, feedWS2Before) {
		t.Fatal("M3Cards 不应改写其它会话的 feed.jsonl")
	}

	// 与已提交的 UI 控制器直连（同进程真实 Backend）：M3Controller.View 读取 provider 后得到同样的卡。
	m3 := ui.NewM3Controller(b)
	if err := m3.SelectSession("ws-1"); err != nil {
		t.Fatalf("M3Controller.SelectSession(ws-1): %v", err)
	}
	m3v := m3.View()
	if len(m3v.Cards) != 2 {
		t.Fatalf("M3Controller.View 应经 M3CardsProvider 读到 ws-1 的 2 张卡，实际 %d: %+v", len(m3v.Cards), m3v.Cards)
	}
	for i := range firstCall {
		if m3v.Cards[i].ID != firstCall[i].ID {
			t.Fatalf("M3Controller.View.Cards 应保持 provider 顺序（第 %d 张）: got=%+v provider=%+v", i, m3v.Cards[i], firstCall[i])
		}
	}
}

// TestBackendM3CardsNoProviderForLegacyAndNoFakeCards 覆盖 P4b 后的只读卡片与旧命令边界：
//   - *Backend 实现 ui.M3CardsProvider（另有 backend.go 与文件顶部的编译期断言）；
//   - 无会话/空 session/未知会话/本地草稿/真实完成但未产出 questions.json 的只读步骤都不合成卡，
//     M3Cards 返回空且无 error；
//   - 旧 Submit 白名单未扩张：retry/rework/set-rules/... 以及 P4b+ 卡片命令（questions.answer、
//     package.merge 等）仍包装 ErrCommandNotWired，Engine 投影（含 Version）与草稿不变、不调 Runner；
//   - M3Cards 读取不调用 Runner、不改 Engine Version 与 feed。
func TestBackendM3CardsNoProviderForLegacyAndNoFakeCards(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef("refs/heads/main"))

	// 无任何 Engine 会话：空/空白/未知 session 都返回空且无 error，不消耗 Runner/版本。
	ep0 := f.eng.Projection()
	for _, sid := range []string{"", "   ", "ws-1", "no-such-session"} {
		got, err := b.M3Cards(sid)
		if err != nil || len(got) != 0 {
			t.Fatalf("M3Cards(%q) 空会话应返回空且无错误，实际 cards=%+v err=%v", sid, got, err)
		}
	}
	if !reflect.DeepEqual(ep0, f.eng.Projection()) {
		t.Fatal("空会话 M3Cards 读取不应改变 Engine 投影")
	}
	if hits.Load() != 0 {
		t.Fatalf("空会话 M3Cards 读取不应调用 Runner，实际 %d", hits.Load())
	}

	// 本地草稿：Backend 有会话、Engine 没有；不得伪造卡，也不得让 Runner/Engine 变化。
	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace(analyst): %v", err)
	}
	if draft := p2FindSession(t, b.Projection(), "ws-1"); draft.Frozen || draft.Closed {
		t.Fatalf("ws-1 此时应为未冻结草稿: %+v", draft)
	}
	epDraft := f.eng.Projection()
	if _, ok := epDraft.Sessions["ws-1"]; ok {
		t.Fatal("草稿不应出现在 Engine 会话投影中")
	}
	if got, err := b.M3Cards("ws-1"); err != nil || len(got) != 0 {
		t.Fatalf("草稿会话不得返回任何卡片: cards=%+v err=%v", got, err)
	}

	// 旧 Submit 白名单仍只含 P2 控制面：未接线命令与全部 P4b+ 卡片命令都 ErrCommandNotWired，
	// Engine 投影、草稿、Runner 计数均不变。
	unwired := []string{
		"retry", "rework", "set-rules", "update-rules", "rescan", "skip-scan", "add-manual", "install-bridge",
		"questions.answer", "stop.abandon", "manual.approve", "package.merge", "rework.retry", "manual.rework",
		"unknown-card-kind", "",
	}
	for _, kind := range unwired {
		err := b.Submit(ui.Command{Kind: kind, SessionID: "ws-1", Text: "旧 Submit 不应把 P4b+ 卡片命令接进来"})
		if !errors.Is(err, workbench.ErrCommandNotWired) {
			t.Fatalf("旧 Submit(%q) 应返回包装 ErrCommandNotWired 的错误，实际 %v", kind, err)
		}
	}
	if !reflect.DeepEqual(epDraft, f.eng.Projection()) {
		t.Fatal("未接线的旧 Submit 命令不得改变 Engine 投影")
	}
	if hits.Load() != 0 {
		t.Fatalf("未接线的旧 Submit 命令不得调用 Runner，实际 %d", hits.Load())
	}
	if got, err := b.M3Cards("ws-1"); err != nil || len(got) != 0 {
		t.Fatalf("未接线命令被拒后草稿仍不应有卡片: cards=%+v err=%v", got, err)
	}

	// 真实完成一次只读步骤但不产出 questions.json：Engine 无卡 → M3Cards 仍为空，不合成占位卡。
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "只回答，不产出问题"}); err != nil {
		t.Fatalf("ws-1 首轮 submit-input: %v", err)
	}
	runID, runState := p2CurrentRun(t, f, "ws-1")
	step := p2StepByKind(t, runState, engine.StepKindInitial)
	p2WaitStep(t, f, runID, step.ID, engine.StepDone)
	if hits.Load() != 1 {
		t.Fatalf("真实只读步骤应恰好调用一次 Runner，实际 %d", hits.Load())
	}
	epRun := f.eng.Projection()
	if len(epRun.Cards) != 0 {
		t.Fatalf("未产出 questions.json 的步骤不应让 Engine 生成卡片: %+v", epRun.Cards)
	}
	got, err := b.M3Cards("ws-1")
	if err != nil || len(got) != 0 {
		t.Fatalf("无卡的真实会话不得合成卡: cards=%+v err=%v", got, err)
	}
	if got, err := b.M3Cards("no-such-session"); err != nil || len(got) != 0 {
		t.Fatalf("未知会话在真实 run 存在时仍应返回空: cards=%+v err=%v", got, err)
	}

	// M3Cards 读取不调用 Runner、不推进 Engine Version、不改 feed。
	version := epRun.Version
	feedBefore := cardsReadFeed(t, f, runID)
	for i := 0; i < 2; i++ {
		if got, err := b.M3Cards("ws-1"); err != nil || len(got) != 0 {
			t.Fatalf("第 %d 次 M3Cards(ws-1) 应返回空: cards=%+v err=%v", i+1, got, err)
		}
	}
	if cur := f.eng.Projection(); cur.Version != version || len(cur.Cards) != 0 {
		t.Fatalf("M3Cards 读取不应改变 Version/Cards: version=%d want=%d cards=%+v", cur.Version, version, cur.Cards)
	}
	if hits.Load() != 1 {
		t.Fatalf("M3Cards 读取不应触发 Runner: hits=%d want=1", hits.Load())
	}
	if after := cardsReadFeed(t, f, runID); !bytes.Equal(after, feedBefore) {
		t.Fatal("M3Cards 读取不应改写 feed.jsonl")
	}

	// 有真实 run 后，旧 Submit 的未接线卡片命令仍被拒绝且 Engine/Runner 不变。
	epFinal := f.eng.Projection()
	for _, kind := range []string{"retry", "rework", "questions.answer", "package.merge", "manual.approve"} {
		err := b.Submit(ui.Command{Kind: kind, SessionID: "ws-1", Text: "仍不应发送"})
		if !errors.Is(err, workbench.ErrCommandNotWired) {
			t.Fatalf("有真实 run 后旧 Submit(%q) 仍应返回 ErrCommandNotWired，实际 %v", kind, err)
		}
	}
	if !reflect.DeepEqual(epFinal, f.eng.Projection()) {
		t.Fatal("未接线命令被拒后 Engine 投影必须保持不变")
	}
	if hits.Load() != 1 {
		t.Fatalf("未接线命令被拒后不应调用 Runner: hits=%d want=1", hits.Load())
	}
}

// p4bQuestionAnswerPayload 用 Engine 导出的 payload 类型构造 questions.answer：键名 requestId/digest/answers
// 与 Engine handler 的 JSON tag 完全一致（等价于 controller 生成的内容）。
func p4bQuestionAnswerPayload(t *testing.T, requestID, digest string, answers map[string]string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(engine.QuestionAnswerPayload{RequestID: requestID, Digest: digest, Answers: answers})
	if err != nil {
		t.Fatalf("编码 questions.answer payload: %v", err)
	}
	return raw
}

// p4bAbandonPayload 用小驼峰字段构造 stop.abandon payload（与 controller 一致；Engine ConfirmAbandon 无 tag，
// 依赖 encoding/json 大小写不敏感匹配）：{confirmed, reason, actor, stepId}，不带 At/TombstoneID/ReviewedDiff。
func p4bAbandonPayload(t *testing.T, confirmed bool, reason, actor, stepID string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"confirmed": confirmed, "reason": reason, "actor": actor, "stepId": stepID})
	if err != nil {
		t.Fatalf("编码 stop.abandon payload: %v", err)
	}
	return raw
}

// TestBackendSubmitCardCommandRejectsUnwiredEmptyIDAndCanceledContext 覆盖 workbench 白名单与前置拒绝：
//   - 仅 questions.answer/stop.abandon（P4b）、manual.approve/package.merge（P4c）与 rework.retry
//     （P4d-1 review retry）、manual.rework（P4d-2 人工打回）允许进入 Engine；retry/rework/未知/空 Kind
//     仍返回包装 ErrCommandNotWired 的错误（旧 Submit 白名单不扩张）；
//   - 空 ID（即使 Kind 在白名单）拒绝，绝不自动生成 ID；
//   - 空/空白 RunID 或 SessionID 在调用 Engine 前以普通错误（非 ErrCommandNotWired）拒绝、零回执，
//     空 RunID 绝不能透传给 Engine 的 findRun/active 回退；
//   - 已取消 ctx 在提交前拒绝，不调用 Engine；
//   - 以上都不改 Engine 投影（含 Version/Cards）、不调 Runner、不留下 Engine 会话/命令。
func TestBackendSubmitCardCommandRejectsUnwiredEmptyIDAndCanceledContext(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef("refs/heads/main"))
	ctx := context.Background()
	epBefore := f.eng.Projection()

	// 空 ID：六种白名单 Kind 都不得发送/自动生成 ID。
	wiredKinds := []string{"questions.answer", "stop.abandon", "manual.approve", "package.merge", "rework.retry", "manual.rework"}
	for _, kind := range wiredKinds {
		for _, id := range []string{"", "   "} {
			res, err := b.SubmitCardCommand(ctx, ui.CardCommand{
				ID: id, SessionID: "ws-1", RunID: "run-1", Kind: kind, Payload: json.RawMessage(`{}`),
			})
			if err == nil || !errors.Is(err, workbench.ErrCommandNotWired) {
				t.Fatalf("SubmitCardCommand(kind=%q,id=%q) 空 ID 必须返回包装 ErrCommandNotWired 的错误，实际 %v", kind, id, err)
			}
			if res.Accepted || res.Duplicate || res.CommandID != "" || res.Warnings != nil {
				t.Fatalf("空 ID 拒绝不得伪装成已发送/接受：%+v", res)
			}
		}
	}

	// 空/空白 RunID 或 SessionID：ID/Kind 合法也在调用 Engine 前以普通错误拒绝、零回执。
	// 特别地，空 RunID 绝不能透传：stop.abandon 的 findRun/active 回退会误伤当前活动 run。
	for _, kind := range wiredKinds {
		for _, tc := range []struct {
			name    string
			wantErr string
			edit    func(*ui.CardCommand)
		}{
			{"empty-run", "RunID", func(cmd *ui.CardCommand) { cmd.RunID = "" }},
			{"blank-run", "RunID", func(cmd *ui.CardCommand) { cmd.RunID = "  \t " }},
			{"empty-session", "SessionID", func(cmd *ui.CardCommand) { cmd.SessionID = "" }},
			{"blank-session", "SessionID", func(cmd *ui.CardCommand) { cmd.SessionID = "   " }},
		} {
			cmd := ui.CardCommand{
				ID: "wb-card-binding-" + tc.name + "-" + kind, SessionID: "ws-1", RunID: "run-1",
				Kind: kind, Payload: json.RawMessage(`{}`),
			}
			tc.edit(&cmd)
			res, err := b.SubmitCardCommand(ctx, cmd)
			if err == nil || errors.Is(err, workbench.ErrCommandNotWired) {
				t.Fatalf("%s/%s: 缺少绑定必须返回普通错误（不得混淆 ErrCommandNotWired），实际 %v", tc.name, kind, err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("%s/%s: 错误应明确指出缺少 %s：%v", tc.name, kind, tc.wantErr, err)
			}
			if res.Accepted || res.Duplicate || res.CommandID != "" || len(res.Warnings) != 0 {
				t.Fatalf("%s/%s: 缺少绑定必须零回执且不发送：%+v", tc.name, kind, res)
			}
		}
	}

	// 未接线/未知/空 Kind：即使 ID 非空也拒绝，不调 Engine（manual.rework 已入白名单，不再列于此）。
	unwired := []string{
		"", "retry", "rework", "rework.reject",
		"review.approve", "package.publish", "session.continue", "unknown-card-kind",
	}
	for i, kind := range unwired {
		id := fmt.Sprintf("wb-card-unwired-%d", i)
		res, err := b.SubmitCardCommand(ctx, ui.CardCommand{
			ID: id, SessionID: "ws-1", RunID: "run-1", Kind: kind, Payload: json.RawMessage(`{}`),
		})
		if err == nil || !errors.Is(err, workbench.ErrCommandNotWired) {
			t.Fatalf("SubmitCardCommand(kind=%q) 必须返回包装 ErrCommandNotWired 的错误，实际 %v", kind, err)
		}
		if res.Accepted || res.Duplicate || res.CommandID != id || len(res.Warnings) != 0 {
			t.Fatalf("未接线 Kind=%q 的结果不得伪装接受（仅保留调用方 CommandID）：%+v", kind, res)
		}
	}
	if !reflect.DeepEqual(epBefore, f.eng.Projection()) {
		t.Fatalf("未接线/空 ID 的卡片命令不得改变 Engine 投影：before=%+v after=%+v", epBefore, f.eng.Projection())
	}
	if hits.Load() != 0 || len(f.eng.Projection().Sessions) != 0 {
		t.Fatalf("未接线/空 ID 不得调用 Runner 或创建 Engine 会话：hits=%d sessions=%d", hits.Load(), len(f.eng.Projection().Sessions))
	}

	// 已取消 ctx：白名单 Kind + 非空 ID 也不得提交（错误必须保留 context.Canceled）。
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, kind := range wiredKinds {
		id := "wb-card-canceled-" + kind
		cmd := ui.CardCommand{ID: id, SessionID: "ws-1", RunID: "run-1", Kind: kind, Payload: json.RawMessage(`{}`)}
		res, err := b.SubmitCardCommand(canceledCtx, cmd)
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("已取消 ctx 的 %q 必须返回包装 context.Canceled 的错误，实际 %v", kind, err)
		}
		if res.Accepted || res.Duplicate || res.CommandID != id || len(res.Warnings) != 0 {
			t.Fatalf("ctx 取消不得提交/接受：%+v", res)
		}
	}
	if !reflect.DeepEqual(epBefore, f.eng.Projection()) || hits.Load() != 0 {
		t.Fatalf("ctx 取消不得改变 Engine 或调 Runner：hits=%d", hits.Load())
	}
	// ctx==nil 视为无取消信号（不 panic），但白名单/ID 仍先校验；用未接线 Kind 验证不 panic。
	if _, err := b.SubmitCardCommand(nil, ui.CardCommand{ID: "wb-card-nilctx", Kind: "retry"}); !errors.Is(err, workbench.ErrCommandNotWired) {
		t.Fatalf("nil ctx 仍应先做白名单拒绝，实际 %v", err)
	}
}

// TestBackendSubmitCardCommandStopAbandonRealEngine 用真实 Engine+store+脚本 Runner 验证 P4b 已接线的
// stop.abandon 经 Backend.SubmitCardCommand 的成功/失败/幂等语义：
//   - 未确认/空原因/空 Actor/不存在目标/坏 JSON/错 RunID → 真实错误与真实 Status/Reason，零状态变更，
//     错 RunID 绝不回退活动 run 误伤其步骤；
//   - 合法 payload（小驼峰 key，actor=local-user，原因带首尾空白原文）→ Accepted=true/Status=abandoned，
//     保留 CommandID，Engine 持久化 Abandonment/步骤 abandoned/事件；
//   - 同 ID 同 payload 重放 → Duplicate=true/Accepted=true/同 Status，不追加 Abandonment；
//   - 同 ID 异 payload → ErrDuplicateID，不改状态；全新 ID 同 payload 才是一条新命令（此处不验证重复放弃语义）。
func TestBackendSubmitCardCommandStopAbandonRealEngine(t *testing.T) {
	hits := &atomic.Int64{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	f := newFixtureWithRunner(t, hits, gatedScriptedRunner(hits, started, release))
	f.start()
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef("refs/heads/main"))

	stepID := f.submitPackage("WP-1", "coder.c1", "src/a.txt", "cmd-submit-wp-p4b-abandon")
	select {
	case <-started:
	case <-time.After(waitStepTimeout):
		t.Fatal("等待脚本 Runner 启动超时")
	}
	p2WaitStep(t, f, f.runID, stepID, engine.StepRunning)
	ctx := context.Background()

	// 失败路径：真实拒绝不得改 Engine（含 Version/Cards/步骤/放弃记录）。
	badCases := []struct {
		label          string
		payload        json.RawMessage
		wantStatus     string
		wantReasonPart string
		wantErr        error
	}{
		{"confirmed=false", p4bAbandonPayload(t, false, "原因", "local-user", stepID), "rejected", "显式确认", nil},
		{"blank-reason", p4bAbandonPayload(t, true, "   \t ", "local-user", stepID), "rejected", "显式确认", nil},
		{"blank-actor", p4bAbandonPayload(t, true, "原因", "   ", stepID), "rejected", "显式确认", nil},
		{"unknown-step", p4bAbandonPayload(t, true, "原因", "local-user", "no-such-step"), "", "找不到要放弃", nil},
		{"bad-json", json.RawMessage(`{"confirmed":`), "", "", engine.ErrBadCommand},
	}
	for i, tc := range badCases {
		epBefore := f.eng.Projection()
		cmd := ui.CardCommand{
			ID: fmt.Sprintf("wb-card-stop.abandon-bad-%d-%s", i, tc.label), SessionID: f.sessionID, RunID: f.runID,
			Kind: "stop.abandon", Payload: tc.payload,
		}
		res, err := b.SubmitCardCommand(ctx, cmd)
		if err == nil {
			t.Fatalf("%s: 失败场景必须返回 error", tc.label)
		}
		if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s: 错误应包装 %v，实际 %v", tc.label, tc.wantErr, err)
		}
		if res.Accepted || res.Duplicate {
			t.Fatalf("%s: 失败不得被报告为 Accepted/Duplicate：%+v", tc.label, res)
		}
		if res.CommandID != cmd.ID {
			t.Fatalf("%s: 失败回执仍应保留调用方 CommandID：got=%q want=%q", tc.label, res.CommandID, cmd.ID)
		}
		if tc.wantStatus != "" && res.Status != tc.wantStatus {
			t.Fatalf("%s: 应保留真实 Status=%q：%+v", tc.label, tc.wantStatus, res)
		}
		if tc.wantReasonPart != "" && !strings.Contains(res.Reason, tc.wantReasonPart) {
			t.Fatalf("%s: 应保留真实 Reason（含 %q）：%q", tc.label, tc.wantReasonPart, res.Reason)
		}
		if res.Warnings != nil {
			t.Fatalf("%s: 失败结果不应带告警：%+v", tc.label, res.Warnings)
		}
		if epAfter := f.eng.Projection(); !reflect.DeepEqual(epBefore, epAfter) {
			t.Fatalf("%s: 失败场景不得改变 Engine 投影：before=%+v after=%+v", tc.label, epBefore, epAfter)
		}
		if run := f.eng.Projection().Runs[f.runID]; len(run.Abandonments) != 0 || run.Steps[stepID].Status != engine.StepRunning {
			t.Fatalf("%s: 失败场景不得持久化放弃/改步骤：abandonments=%+v step=%+v", tc.label, run.Abandonments, run.Steps[stepID])
		}
	}
	// 错 RunID：Engine 的 cmdAbandonStop 经 findRun 对未知非空 RunID 会回退 activeRunLocked（会误伤
	// 当前活动 run 的 running 步骤）；workbench 必须在提交 stop.abandon 前核对投影中的 RunID 存在，
	// 以零回执拒绝（包装 ErrNotFound）且不调 Engine，活动 run 的步骤/放弃记录/投影全部不变。
	wrongRun := ui.CardCommand{
		ID: "wb-card-stop.abandon-bad-wrong-run", SessionID: f.sessionID, RunID: "run-does-not-exist",
		Kind: "stop.abandon", Payload: p4bAbandonPayload(t, true, "原因", "local-user", stepID),
	}
	epBeforeWrongRun := f.eng.Projection()
	wrongRes, wrongErr := b.SubmitCardCommand(ctx, wrongRun)
	if wrongErr == nil || !errors.Is(wrongErr, engine.ErrNotFound) {
		t.Fatalf("错 RunID 的 stop.abandon 必须被 workbench 以包装 ErrNotFound 的错误拒绝（不落入 Engine active run 回退），实际 res=%+v err=%v", wrongRes, wrongErr)
	}
	if wrongRes.Accepted || wrongRes.Duplicate || wrongRes.CommandID != "" || wrongRes.Status != "" || wrongRes.Reason != "" || len(wrongRes.Warnings) != 0 {
		t.Fatalf("错 RunID 必须零回执、不伪装接受：%+v", wrongRes)
	}
	if epAfter := f.eng.Projection(); !reflect.DeepEqual(epBeforeWrongRun, epAfter) {
		t.Fatalf("错 RunID 拒绝不得改变活动 run 的 Engine 投影（不误伤其它步骤）：before=%+v after=%+v", epBeforeWrongRun, epAfter)
	}
	if run := f.eng.Projection().Runs[f.runID]; len(run.Abandonments) != 0 || run.Steps[stepID].Status != engine.StepRunning {
		t.Fatalf("错 RunID 的 stop.abandon 不得回退活动 run 放弃其步骤：abandonments=%+v step=%+v", run.Abandonments, run.Steps[stepID])
	}
	// 空/空白 RunID（即使存在活动 run 且 payload 合法）同样必须在 workbench 层拒绝、零回执、不调 Engine，
	// 绝不让 Engine 的 findRun 回退到活动 run。
	for _, runID := range []string{"", "   "} {
		emptyRun := ui.CardCommand{
			ID: "wb-card-stop.abandon-bad-empty-run", SessionID: f.sessionID, RunID: runID,
			Kind: "stop.abandon", Payload: p4bAbandonPayload(t, true, "原因", "local-user", stepID),
		}
		epBeforeEmptyRun := f.eng.Projection()
		emptyRes, emptyErr := b.SubmitCardCommand(ctx, emptyRun)
		if emptyErr == nil || errors.Is(emptyErr, workbench.ErrCommandNotWired) || !strings.Contains(emptyErr.Error(), "RunID") {
			t.Fatalf("RunID=%q 的 stop.abandon 必须由 workbench 以普通错误拒绝（不混淆 ErrCommandNotWired），实际 res=%+v err=%v", runID, emptyRes, emptyErr)
		}
		if emptyRes.Accepted || emptyRes.Duplicate || emptyRes.CommandID != "" || emptyRes.Status != "" || emptyRes.Reason != "" || len(emptyRes.Warnings) != 0 {
			t.Fatalf("RunID=%q 必须零回执、不伪装接受：%+v", runID, emptyRes)
		}
		if epAfter := f.eng.Projection(); !reflect.DeepEqual(epBeforeEmptyRun, epAfter) {
			t.Fatalf("RunID=%q 拒绝不得改变活动 run 的 Engine 投影：before=%+v after=%+v", runID, epBeforeEmptyRun, epAfter)
		}
		if run := f.eng.Projection().Runs[f.runID]; len(run.Abandonments) != 0 || run.Steps[stepID].Status != engine.StepRunning {
			t.Fatalf("RunID=%q 的 stop.abandon 不得回退活动 run 放弃其步骤：abandonments=%+v step=%+v", runID, run.Abandonments, run.Steps[stepID])
		}
	}
	if len(cardsForSession(f.eng.Projection(), f.sessionID)) != 0 {
		t.Fatalf("正常 running 不应产生 abandon 卡：%+v", cardsForSession(f.eng.Projection(), f.sessionID))
	}

	// 成功：小驼峰 key（与 controller payload 一致）、原因保留首尾空白原文。
	rawReason := "  等待过久，人工接管  "
	good := ui.CardCommand{
		ID: "wb-card-stop.abandon-e2e-1", SessionID: f.sessionID, RunID: f.runID,
		Kind: "stop.abandon", Payload: p4bAbandonPayload(t, true, rawReason, "local-user", stepID),
	}
	res, err := b.SubmitCardCommand(ctx, good)
	if err != nil || !res.Accepted || res.Duplicate || res.CommandID != good.ID || res.Status != "abandoned" {
		t.Fatalf("合法 stop.abandon 应被真实 Engine 接受：res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Reason, "已持久化放弃等待决定") {
		t.Fatalf("成功回执应保留 Engine 的真实说明：%q", res.Reason)
	}
	p2WaitStep(t, f, f.runID, stepID, engine.StepAbandoned)
	run := f.eng.Projection().Runs[f.runID]
	if run.Steps[stepID].Status != engine.StepAbandoned || len(run.Abandonments) != 1 {
		t.Fatalf("成功放弃应持久化 abandoned 步骤与 1 条 Abandonment：step=%+v abandonments=%+v", run.Steps[stepID], run.Abandonments)
	}
	ab := run.Abandonments[0]
	if ab.StepID != stepID || ab.Reason != rawReason || ab.Actor != "local-user" || !ab.Confirmed || ab.TombstoneID == "" || ab.Time.IsZero() {
		t.Fatalf("Abandonment 应保留原文原因/local-user/StepID/tombstone/确认：%+v", ab)
	}
	if run.Steps[stepID].CancelRequested {
		t.Fatal("stop.abandon 不应伪造取消请求（本步骤未先请求取消）")
	}

	// 同 ID 同 payload 重放：Engine ledger 幂等 → Duplicate=true/Accepted=true/同 Status，不追加 Abandonment。
	res2, err := b.SubmitCardCommand(ctx, good)
	if err != nil || !res2.Accepted || !res2.Duplicate || res2.CommandID != good.ID || res2.Status != "abandoned" {
		t.Fatalf("同 ID 同 payload 重放应返回 Duplicate 的已接受结果：res=%+v err=%v", res2, err)
	}
	if again := f.eng.Projection().Runs[f.runID]; len(again.Abandonments) != 1 {
		t.Fatalf("幂等重放不得追加 Abandonment：%+v", again.Abandonments)
	}

	// 同 ID 异 payload：ErrDuplicateID，不重复执行，状态不变。
	epBeforeMismatch := f.eng.Projection()
	different := good
	different.Payload = p4bAbandonPayload(t, true, "同一个 ID 换了原因", "local-user", stepID)
	res3, err := b.SubmitCardCommand(ctx, different)
	if err == nil || !errors.Is(err, engine.ErrDuplicateID) {
		t.Fatalf("同 ID 异 payload 必须返回包装 ErrDuplicateID 的错误，实际 %v", err)
	}
	if res3.Accepted || res3.Duplicate || res3.CommandID != good.ID {
		t.Fatalf("同 ID 异 payload 不得被接受：%+v", res3)
	}
	if !reflect.DeepEqual(epBeforeMismatch, f.eng.Projection()) {
		t.Fatal("同 ID 异 payload 拒绝不得改变 Engine 投影")
	}
}

// TestBackendSubmitCardCommandAbandonWarningsBecomeNotice 验证成功但 feed 落盘的 Warnings：
// stop.abandon 业务状态已生效、feed 失败 → Accepted=true + Warnings；workbench 把 Warnings 记录为
// lastWarning → Projection.Notice 展示，返回结果原样带 Warnings；随后失败命令不得覆盖该告警。
func TestBackendSubmitCardCommandAbandonWarningsBecomeNotice(t *testing.T) {
	hits := &atomic.Int64{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	f := newFixtureWithRunner(t, hits, gatedScriptedRunner(hits, started, release))
	f.start()
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef("refs/heads/main"))

	stepID := f.submitPackage("WP-1", "coder.c1", "src/a.txt", "cmd-submit-wp-p4b-warn")
	select {
	case <-started:
	case <-time.After(waitStepTimeout):
		t.Fatal("等待脚本 Runner 启动超时")
	}
	p2WaitStep(t, f, f.runID, stepID, engine.StepRunning)

	// 以目录占用 feed.jsonl 注入坏 feed：放弃决定/步骤状态仍会持久化，但 feed 写入失败只作告警。
	feedPath := filepath.Join(f.st.RunDir(f.runID), "feed.jsonl")
	if err := os.Remove(feedPath); err != nil && !os.IsNotExist(err) {
		t.Fatalf("移除 feed.jsonl: %v", err)
	}
	if err := os.Mkdir(feedPath, 0o700); err != nil {
		t.Fatalf("以目录占用 feed.jsonl 注入写入失败: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(feedPath)
		_ = os.WriteFile(feedPath, nil, 0o600)
	})

	cmd := ui.CardCommand{
		ID: "wb-card-stop.abandon-warn-1", SessionID: f.sessionID, RunID: f.runID,
		Kind: "stop.abandon", Payload: p4bAbandonPayload(t, true, "坏 feed 下的放弃等待", "local-user", stepID),
	}
	res, err := b.SubmitCardCommand(context.Background(), cmd)
	if err != nil {
		t.Fatalf("feed 失败不应把已生效的停止放弃改报错误：%v", err)
	}
	if !res.Accepted || res.Duplicate || res.CommandID != cmd.ID || res.Status != "abandoned" {
		t.Fatalf("坏 feed 时业务应已接受并带真实回执：%+v", res)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "业务操作已生效，但群聊消息未落盘") {
		t.Fatalf("坏 feed 应返回真实 Warnings（业务已生效/消息未落盘）：%+v", res.Warnings)
	}
	if strings.TrimSpace(res.Reason) == "" {
		t.Fatalf("带告警的成功回执仍应保留 Engine Reason：%+v", res)
	}
	p2WaitStep(t, f, f.runID, stepID, engine.StepAbandoned)
	if notice := b.Projection().Notice; notice == "" || !strings.Contains(notice, res.Warnings[0]) {
		t.Fatalf("Warnings 应记录到 lastWarning 并经 Projection.Notice 展示：notice=%q warnings=%q", notice, res.Warnings)
	}
	// 返回的 Warnings 必须是独立副本：调用方篡改不影响已记录的告警。
	recorded := b.Projection().Notice
	res.Warnings[0] = "调用方篡改"
	if got := b.Projection().Notice; got != recorded {
		t.Fatalf("修改返回的 Warnings 不得污染 lastWarning：got=%q want=%q", got, recorded)
	}

	// 恢复可读 feed 后，同一 lastWarning 应经真实 Backend 的 Projection.Notice 进入
	// M3Controller.View().Notice（warnings→lastWarning→Projection.Notice→M3 View 的完整绑定）。
	// 坏 feed 期间 M3 View 会优先展示 feed 读错误，故必须先恢复 feed 才能单独验证告警绑定。
	if err := os.RemoveAll(feedPath); err != nil {
		t.Fatalf("恢复 feed（移除占用目录）: %v", err)
	}
	if err := os.WriteFile(feedPath, nil, 0o600); err != nil {
		t.Fatalf("恢复可读 feed 文件: %v", err)
	}
	m3 := ui.NewM3Controller(b)
	if err := m3.SelectSession(f.sessionID); err != nil {
		t.Fatalf("M3Controller.SelectSession(%s): %v", f.sessionID, err)
	}
	if mv := m3.View(); !strings.Contains(mv.Notice, recorded) {
		t.Fatalf("Warnings 应经 Projection.Notice 进入 M3Controller.View().Notice：got=%q want contains %q", mv.Notice, recorded)
	}

	// 失败命令不改写 lastWarning（沿用 P2：错误不覆盖最近一次成功告警）。
	bad := ui.CardCommand{
		ID: "wb-card-stop.abandon-warn-bad", SessionID: f.sessionID, RunID: f.runID,
		Kind: "stop.abandon", Payload: p4bAbandonPayload(t, false, "未确认", "local-user", stepID),
	}
	if _, err := b.SubmitCardCommand(context.Background(), bad); err == nil {
		t.Fatal("前置：未确认的放弃等待应被拒绝")
	}
	if got := b.Projection().Notice; got != recorded {
		t.Fatalf("失败卡片命令不得改写 lastWarning：got=%q want=%q", got, recorded)
	}
}

// cardsAnswerFeedMessages 读取会话权威 feed 中全部 KindAnswer 消息（按顺序）。
func cardsAnswerFeedMessages(t *testing.T, b *workbench.Backend, sessionID string) []ui.Message {
	t.Helper()
	msgs, authoritative, err := b.M3SessionFeed(sessionID)
	if err != nil || !authoritative {
		t.Fatalf("读取会话 %s 权威 feed 失败：authoritative=%v err=%v", sessionID, authoritative, err)
	}
	var out []ui.Message
	for _, m := range msgs {
		if m.Kind == engine.KindAnswer {
			out = append(out, m)
		}
	}
	return out
}

// TestBackendSubmitCardCommandQuestionsAnswerRealEngine 用真实 Engine+store+脚本 Runner 验证 P4b
// questions.answer 的端到端契约：
//   - 空/错 RunID、错 RequestID、错 Digest、缺 blocking、非法选项、未知 key → 真实 error + Status/Reason，
//     不写 feed、不标 answered、不建续步、Engine 投影不变；
//   - 合法 payload（小驼峰 JSON、答案原文含首尾空白）→ Accepted=true/Status=answered/保留 CommandID；
//     原 run 追加唯一 KindAnswer（Author=user、正文含 Q-ID 与原文），Request 标 answered+AnswerActionID/
//     AnswerStepID/Answers，并在同 run/同只读成员建 StepKindContinue（不新建 run）；
//   - 同 ID 同 payload 重放 → Duplicate=true/Accepted=true/Status=answered，feed/步骤不重复；
//     同 ID 异 payload → ErrDuplicateID；不同 ID 再答已答请求 → Accepted=false/Status=answered/真实原因；
//   - 之后第二轮问题批次经 ui.M3Controller（真实 Backend 作为 CardCommandSink）填写/提交成功；
//     可直接检查真实 Engine 的 answered 状态；刷新后再次 SubmitCardAnswer 被拒绝且不重复写 feed。
func TestBackendSubmitCardCommandQuestionsAnswerRealEngine(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, cardsQuestionAnswerRunner(hits))
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef("refs/heads/main"))
	ctx := context.Background()

	if err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: f.repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace(analyst): %v", err)
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "请先澄清需求"}); err != nil {
		t.Fatalf("ws-1 首轮 submit-input: %v", err)
	}
	run1, run1State := p2CurrentRun(t, f, "ws-1")
	step1 := p2StepByKind(t, run1State, engine.StepKindInitial)
	cards1 := cardsWaitEngineCards(t, f, "ws-1", 1)
	card := cards1[0]
	if card.Kind != engine.CardKindQuestion || card.Question == nil || !card.Question.CanAnswer || card.Question.Answered {
		t.Fatalf("前置：首轮应得到 pending 可答问题卡：%+v", card)
	}
	reqID, digest := card.Question.RequestID, card.Question.Digest
	answers := map[string]string{"Q-1": "保留", "Q-2": "  补充原文  "}

	// 失败场景：真实 Engine 拒绝，无任何状态/feed/步骤变化。
	badCases := []struct {
		label          string
		runID          string
		payload        json.RawMessage
		wantReasonPart string
	}{
		{"wrong-run", "run-no-such", p4bQuestionAnswerPayload(t, reqID, digest, answers), "不存在"},
		{"wrong-request", run1, p4bQuestionAnswerPayload(t, "q-not-in-run", digest, answers), "不属于 run"},
		{"wrong-digest", run1, p4bQuestionAnswerPayload(t, reqID, "forged-digest", answers), "摘要"},
		{"missing-blocking", run1, p4bQuestionAnswerPayload(t, reqID, digest, map[string]string{"Q-2": "只答可选项"}), "阻塞问题 Q-1 尚未回答"},
		{"invalid-option", run1, p4bQuestionAnswerPayload(t, reqID, digest, map[string]string{"Q-1": "可能"}), "不在给定选项中"},
		{"unknown-key", run1, p4bQuestionAnswerPayload(t, reqID, digest, map[string]string{"Q-1": "保留", "Q-EXTRA": "x"}), "未知问题 key"},
	}
	for i, tc := range badCases {
		epBefore := f.eng.Projection()
		cmd := ui.CardCommand{
			ID: fmt.Sprintf("wb-card-questions.answer-bad-%d-%s", i, tc.label), SessionID: "ws-1", RunID: tc.runID,
			Kind: "questions.answer", Payload: tc.payload,
		}
		res, err := b.SubmitCardCommand(ctx, cmd)
		if err == nil {
			t.Fatalf("%s: 失败场景必须返回 error", tc.label)
		}
		if !errors.Is(err, engine.ErrBadCommand) {
			t.Fatalf("%s: 错误应包装 ErrBadCommand，实际 %v", tc.label, err)
		}
		if res.Accepted || res.Duplicate || res.CommandID != cmd.ID || res.Status != "rejected" || res.Warnings != nil {
			t.Fatalf("%s: 应返回真实 rejected 回执且不伪装接受：%+v", tc.label, res)
		}
		if !strings.Contains(res.Reason, tc.wantReasonPart) {
			t.Fatalf("%s: Reason 应含真实原因 %q：%q", tc.label, tc.wantReasonPart, res.Reason)
		}
		if epAfter := f.eng.Projection(); !reflect.DeepEqual(epBefore, epAfter) {
			t.Fatalf("%s: 拒绝不得改变 Engine 投影：before=%+v after=%+v", tc.label, epBefore, epAfter)
		}
		if run := f.eng.Projection().Runs[run1]; run.Questions[0].Status != "pending" || len(run.Abandonments) != 0 {
			t.Fatalf("%s: 拒绝不得改 QuestionRequest 状态：%+v", tc.label, run.Questions[0])
		}
	}
	if got := cardsAnswerFeedMessages(t, b, "ws-1"); len(got) != 0 {
		t.Fatalf("失败场景不得写任何 KindAnswer 消息：%+v", got)
	}
	if p2WaitStep(t, f, run1, step1.ID, engine.StepDone); run1State.Steps[step1.ID] == nil {
		t.Fatal("前置：提问步骤应仍为已完成")
	}

	// 合法 payload：答案原文（保留首尾空白）提交。
	good := ui.CardCommand{
		ID: "wb-card-questions.answer-e2e-first", SessionID: "ws-1", RunID: run1,
		Kind: "questions.answer", Payload: p4bQuestionAnswerPayload(t, reqID, digest, answers),
	}
	res, err := b.SubmitCardCommand(ctx, good)
	if err != nil || !res.Accepted || res.Duplicate || res.CommandID != good.ID || res.Status != "answered" {
		t.Fatalf("合法 questions.answer 应被真实 Engine 接受：res=%+v err=%v", res, err)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("回答成功写入 feed 不应带告警：%+v", res.Warnings)
	}
	answered := cardsWaitCardStatus(t, f, "ws-1", card.ID, "answered")
	if answered.Question == nil || !answered.Question.Answered || answered.Question.CanAnswer ||
		answered.Question.AnsweredActionID != good.ID || answered.Question.AnswerStepID == "" {
		t.Fatalf("回答后问题卡应只读显示 answered/AnswerActionID/AnswerStepID：%+v", answered.Question)
	}
	if !strings.HasPrefix(answered.Question.AnswerStepID, "step-answer-") {
		t.Fatalf("回答续步 ID 应为确定性的 step-answer-<requestId>：%q", answered.Question.AnswerStepID)
	}
	if !reflect.DeepEqual(answered.Question.Answers, answers) {
		t.Fatalf("问题卡 Answers 应保存答案原文（不 trim）：%+v", answered.Question.Answers)
	}
	if len(answered.Actions) != 0 {
		t.Fatalf("answered 问题卡不得再声明 Actions：%+v", answered.Actions)
	}
	answerStep := answered.Question.AnswerStepID
	p2WaitStep(t, f, run1, answerStep, engine.StepDone)

	runAfter := f.eng.Projection().Runs[run1]
	if len(runAfter.Questions) != 1 {
		t.Fatalf("同一 run 应只有 1 个问题请求：%+v", runAfter.Questions)
	}
	req := runAfter.Questions[0]
	if req.Status != "answered" || req.AnswerActionID != good.ID || req.AnswerStepID != answerStep ||
		!reflect.DeepEqual(req.Answers, answers) || req.AnsweredAt.IsZero() {
		t.Fatalf("QuestionRequest 应持久化 answered/AnswerActionID/AnswerStepID/Answers/AnsweredAt：%+v", req)
	}
	cont := runAfter.Steps[answerStep]
	if cont == nil || cont.Kind != engine.StepKindContinue || !cont.ReadOnly || cont.MemberID != step1.MemberID ||
		cont.RunID != run1 || cont.SessionID != "ws-1" || cont.Status != engine.StepDone {
		t.Fatalf("回答成功应在同 run/同只读成员建 Continue 续步：%+v", cont)
	}
	if sess, ok := f.eng.Projection().Sessions["ws-1"]; !ok || len(sess.RunIDs) != 1 {
		t.Fatalf("回答不得新建 run：session=%+v", sess)
	}
	answersFeed := cardsAnswerFeedMessages(t, b, "ws-1")
	if len(answersFeed) != 1 {
		t.Fatalf("回答成功应恰好写 1 条 KindAnswer：%+v", answersFeed)
	}
	ansMsg := answersFeed[0]
	if ansMsg.ID != "feed-answer-"+reqID || ansMsg.Author != "user" || ansMsg.RunID != run1 || ansMsg.Kind != engine.KindAnswer {
		t.Fatalf("KindAnswer 消息应为 user/原 run/确定性 ID：%+v", ansMsg)
	}
	for _, want := range []string{"Q-1", "Q-2", "保留", "  补充原文  "} {
		if !strings.Contains(ansMsg.Body, want) {
			t.Fatalf("KindAnswer 正文应保留 Q-ID 与答案原文（含 %q）：%q", want, ansMsg.Body)
		}
	}
	stepCount := len(runAfter.StepOrder)
	runVersion := runAfter.Version
	if runVersion == 0 {
		t.Fatal("前置：真实 run 应已推进版本")
	}

	// 同 ID 同 payload 重放：ledger Duplicate 结果，不重复写 feed/建步。
	res2, err := b.SubmitCardCommand(ctx, good)
	if err != nil || !res2.Accepted || !res2.Duplicate || res2.CommandID != good.ID || res2.Status != "answered" {
		t.Fatalf("同 ID 同 payload 重放应返回 Duplicate 已接受结果：res=%+v err=%v", res2, err)
	}
	runReplay := f.eng.Projection().Runs[run1]
	if len(runReplay.StepOrder) != stepCount || len(runReplay.Questions) != 1 || runReplay.Questions[0].Status != "answered" {
		t.Fatalf("幂等重放不得追加步骤或重复回答：steps=%d q=%+v", len(runReplay.StepOrder), runReplay.Questions)
	}
	if got := cardsAnswerFeedMessages(t, b, "ws-1"); len(got) != 1 {
		t.Fatalf("幂等重放不得重复写 KindAnswer：%+v", got)
	}

	// 同 ID 异 payload → ErrDuplicateID，不改状态。
	epBeforeMismatch := f.eng.Projection()
	different := good
	different.Payload = p4bQuestionAnswerPayload(t, reqID, digest, map[string]string{"Q-1": "不保留", "Q-2": "换了答案"})
	res3, err := b.SubmitCardCommand(ctx, different)
	if err == nil || !errors.Is(err, engine.ErrDuplicateID) {
		t.Fatalf("同 ID 异 payload 必须返回包装 ErrDuplicateID 的错误，实际 %v", err)
	}
	if res3.Accepted || res3.Duplicate || res3.CommandID != good.ID {
		t.Fatalf("同 ID 异 payload 不得被接受：%+v", res3)
	}
	if !reflect.DeepEqual(epBeforeMismatch, f.eng.Projection()) {
		t.Fatal("同 ID 异 payload 拒绝不得改变 Engine 投影")
	}

	// 不同 ID 再答已答请求 → Accepted=false/Status=answered/真实原因，无副作用。
	late := good
	late.ID = "wb-card-questions.answer-e2e-other-id"
	late.Payload = p4bQuestionAnswerPayload(t, reqID, digest, answers)
	epBeforeLate := f.eng.Projection()
	res4, err := b.SubmitCardCommand(ctx, late)
	if err == nil || !errors.Is(err, engine.ErrBadCommand) {
		t.Fatalf("不同 ID 再答已答请求应返回包装 ErrBadCommand 的错误，实际 %v", err)
	}
	if res4.Accepted || res4.Duplicate || res4.Status != "answered" || !strings.Contains(res4.Reason, "已由其它提交回答") {
		t.Fatalf("不同 ID 再答应保留真实 answered 状态/原因：%+v", res4)
	}
	if !reflect.DeepEqual(epBeforeLate, f.eng.Projection()) {
		t.Fatal("不同 ID 再答已答请求不得改变 Engine 投影")
	}
	if got := cardsAnswerFeedMessages(t, b, "ws-1"); len(got) != 1 {
		t.Fatalf("再答已答请求不得写新 KindAnswer：%+v", got)
	}

	// 第二轮：同一会话在新 run 发起新问题批次；由真实 M3Controller 填写并提交（sink=真实 Backend）。
	if err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: cardsSecondQuestionToken + "：是否继续"}); err != nil {
		t.Fatalf("第二轮 submit-input（回答后不应被 blocking 阻断）：%v", err)
	}
	run2, run2State := p2CurrentRun(t, f, "ws-1")
	step2 := p2StepByKind(t, run2State, engine.StepKindContinue)
	cards2 := cardsWaitEngineCards(t, f, "ws-1", 2)
	var pending *engine.Card
	for i := range cards2 {
		if cards2[i].RunID == run2 && cards2[i].Status == "pending" {
			pending = &cards2[i]
		}
	}
	if pending == nil || pending.Question == nil || !pending.Question.CanAnswer || pending.StepID != step2.ID {
		t.Fatalf("第二轮新 run 应产生 pending 可答问题卡：%+v", cards2)
	}

	m3 := ui.NewM3Controller(b)
	if err := m3.SelectSession("ws-1"); err != nil {
		t.Fatalf("M3Controller.SelectSession(ws-1): %v", err)
	}
	m3v := m3.View()
	m3Card, ok := func() (ui.CardView, bool) {
		for _, c := range m3v.Cards {
			if c.ID == pending.ID {
				return c, true
			}
		}
		return ui.CardView{}, false
	}()
	if !ok || m3Card.Status != "pending" || m3Card.Question == nil || !m3Card.Question.CanAnswer {
		t.Fatalf("M3Controller.View 应经真实 Backend 读取第二轮可答卡：%+v", m3v.Cards)
	}
	m3.SetCardAnswer(pending.ID, "R-1", "继续")
	if !m3.SubmitCardAnswer(pending.ID) {
		t.Fatalf("M3Controller 应通过真实 Backend 提交第二轮 questions.answer：notice=%q", m3.View().Notice)
	}
	answered2 := cardsWaitCardStatus(t, f, "ws-1", pending.ID, "answered")
	if answered2.Question == nil || !answered2.Question.Answered || answered2.Question.CanAnswer ||
		answered2.Question.Answers["R-1"] != "继续" || len(answered2.Actions) != 0 {
		t.Fatalf("第二轮回答应经真实 Engine 持久化为 answered：%+v", answered2)
	}
	if answered2.Question.AnswerStepID == "" || answered2.Question.AnswerStepID == answerStep {
		t.Fatalf("第二轮续步应有独立确定性 ID：%q", answered2.Question.AnswerStepID)
	}
	p2WaitStep(t, f, run2, answered2.Question.AnswerStepID, engine.StepDone)

	// 控制器成功后不本地标 answered；再次提交已被最新 View（answered）拒绝且不重复写 feed。
	m3After := m3.View()
	if m3After.CardConfirm != nil || m3After.Notice != "" {
		t.Fatalf("第二轮回答成功后 Controller 应无确认/错误提示：confirm=%+v notice=%q", m3After.CardConfirm, m3After.Notice)
	}
	if m3.SubmitCardAnswer(pending.ID) {
		t.Fatal("刷新为 answered 后再次 SubmitCardAnswer 必须返回 false")
	}
	if !strings.Contains(m3.View().Notice, "已回答") && !strings.Contains(m3.View().Notice, "不能回答") {
		t.Fatalf("再次提交应给出真实不可答原因：%q", m3.View().Notice)
	}
	if got := cardsAnswerFeedMessages(t, b, "ws-1"); len(got) != 2 {
		t.Fatalf("同一会话两条问题各应恰好一条 KindAnswer（重复点击不得新增）：%d %+v", len(got), got)
	}
	if got := cardsForSession(f.eng.Projection(), "ws-1"); len(got) != 2 {
		t.Fatalf("两轮回答完成后应只有 2 张问题卡（无额外问题批次）：%+v", cardIDsForTest(got))
	}
}

// cardIDsForTest 返回 engine 卡片 ID 列表，仅用于失败信息。
func cardIDsForTest(cards []engine.Card) []string {
	out := make([]string, len(cards))
	for i, c := range cards {
		out[i] = c.ID
	}
	return out
}

func m3CardFromViewForTest(v ui.M3View, id string) ui.CardView {
	for _, c := range v.Cards {
		if c.ID == id {
			return c
		}
	}
	return ui.CardView{}
}

// TestBackendP4bControllerAbandonThroughRealEngine 走完整 P4b abandon 交互链（无 fake）：
// 真实 Engine 的 cancelling/未证实步骤产生 abandon 卡（Actions=abandon enabled/Dangerous）→
// M3Controller.CardAction 只建立确认（不发送）→ 空原因被拒 → SetConfirmReason + ConfirmCardAction →
// 真实 Backend.SubmitCardCommand(stop.abandon) → Engine 持久化 Abandonment/abandoned/原文原因/local-user；
// 刷新后 Controller.View 只读显示 Abandoned 且 StopProven=false，再次确认被拒且不追加记录。
func TestBackendP4bControllerAbandonThroughRealEngine(t *testing.T) {
	hits := &atomic.Int64{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	f := newFixtureWithRunner(t, hits, blockingScriptedRunner(hits, started, release))
	f.start()
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef("refs/heads/main"))

	stepID := f.submitPackage("WP-1", "coder.c1", "src/a.txt", "cmd-submit-wp-p4b-ui-abandon")
	select {
	case <-started:
	case <-time.After(waitStepTimeout):
		t.Fatal("等待脚本 Runner 启动超时")
	}
	p2WaitStep(t, f, f.runID, stepID, engine.StepRunning)

	// 走 P2 已接线的 cancel，让真实 Engine 产生「取消未证实 + cancelling scope tombstone」→ abandon 动作 enabled。
	if err := b.Submit(ui.Command{Kind: "cancel", SessionID: f.sessionID, Fields: map[string]string{"runId": f.runID}}); err != nil {
		t.Fatalf("P2 cancel 应成功请求取消：%v", err)
	}
	card := cardsWaitEngineCards(t, f, f.sessionID, 1)[0]
	if card.Kind != engine.CardKindAbandon || card.Abandon == nil || card.Abandon.Abandoned || card.Abandon.StopProven || card.Status != engine.StepCancelling {
		t.Fatalf("取消未证实的步骤应产生可放弃的 abandon 卡：%+v", card)
	}
	if len(card.Actions) != 1 || card.Actions[0].Action != "abandon" || card.Actions[0].CommandKind != "stop.abandon" ||
		!card.Actions[0].Enabled || !card.Actions[0].Dangerous {
		t.Fatalf("真实 abandon 卡应声明 enabled/Dangerous 的 abandon 动作：%+v", card.Actions)
	}

	c := ui.NewM3Controller(b)
	if err := c.SelectSession(f.sessionID); err != nil {
		t.Fatalf("M3Controller.SelectSession(%s): %v", f.sessionID, err)
	}
	v := c.View()
	if len(v.Cards) != 1 || v.Cards[0].ID != card.ID || len(v.Cards[0].Actions) != 1 || v.Cards[0].Actions[0].Action != "abandon" {
		t.Fatalf("M3Controller.View 应经真实 Backend 读到 abandon 卡：%+v", v.Cards)
	}

	// 首次点击危险动作：只建立确认，不发任何命令/不改 Engine。
	c.CardAction(card.ID, "abandon")
	confirm := c.View().CardConfirm
	if confirm == nil || confirm.CardID != card.ID || confirm.Action != "abandon" || confirm.CommandKind != "stop.abandon" ||
		!confirm.NeedReason || confirm.NeedReviewedDiff || confirm.ReviewedDiff || confirm.Reason != "" {
		t.Fatalf("CardAction(abandon) 应只建立确认视图：%+v", confirm)
	}
	if run := f.eng.Projection().Runs[f.runID]; len(run.Abandonments) != 0 || run.Steps[stepID].Status != engine.StepCancelling {
		t.Fatalf("首次点击不得发送/改变 Engine 状态：abandonments=%+v step=%+v", run.Abandonments, run.Steps[stepID])
	}

	// 空原因：Confirm 被拒、保留确认、仍无 Abandonment。
	if c.ConfirmCardAction(card.ID, "abandon") {
		t.Fatal("空原因不得确认放弃等待")
	}
	if v := c.View(); v.CardConfirm == nil || !strings.Contains(v.Notice, "原因必填") {
		t.Fatalf("空原因应保留确认并 Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
	}
	if run := f.eng.Projection().Runs[f.runID]; len(run.Abandonments) != 0 {
		t.Fatalf("空原因确认不得发送命令：%+v", run.Abandonments)
	}

	// 填写原因原文 + 二次确认 → 真实 stop.abandon 经 Backend/Engine 生效。
	rawReason := "  等待过久，人工接管（UI 确认）  "
	c.SetConfirmReason(rawReason)
	if !c.ConfirmCardAction(card.ID, "abandon") {
		t.Fatalf("填写原因后的二次确认应成功：notice=%q", c.View().Notice)
	}
	p2WaitStep(t, f, f.runID, stepID, engine.StepAbandoned)
	abandonedCard := cardsWaitCardStatus(t, f, f.sessionID, card.ID, engine.StepAbandoned)
	if abandonedCard.Abandon == nil || !abandonedCard.Abandon.Abandoned || abandonedCard.Abandon.StopProven || abandonedCard.Abandon.Warning == "" {
		t.Fatalf("真实放弃后卡片应只读显示 Abandoned 且不假称停止已证实：%+v", abandonedCard.Abandon)
	}
	if len(abandonedCard.Actions) != 1 || abandonedCard.Actions[0].Action != "abandon" || abandonedCard.Actions[0].Enabled || abandonedCard.Actions[0].Reason == "" {
		t.Fatalf("已放弃的 abandon 动作应 disabled 并带真实原因：%+v", abandonedCard.Actions)
	}
	run := f.eng.Projection().Runs[f.runID]
	if len(run.Abandonments) != 1 {
		t.Fatalf("应恰持久化 1 条 Abandonment：%+v", run.Abandonments)
	}
	ab := run.Abandonments[0]
	if ab.Reason != rawReason || ab.Actor != "local-user" || ab.StepID != stepID || ab.TombstoneID == "" || !ab.Confirmed || ab.Time.IsZero() {
		t.Fatalf("Abandonment 应保留原因原文/local-user/StepID/tombstone/确认/时间：%+v", ab)
	}

	// 成功：Controller 清确认，不本地伪造状态；刷新得到的确实是 Engine 的 abandoned/StopProven=false 卡。
	if got := c.View(); got.CardConfirm != nil {
		t.Fatalf("成功后确认区应清空：%+v", got.CardConfirm)
	}
	if got := m3CardFromViewForTest(c.View(), card.ID); got.Status != engine.StepAbandoned || got.Abandon == nil || !got.Abandon.Abandoned || got.Abandon.StopProven {
		t.Fatalf("Controller.View 应如实得到 Engine 的 abandoned/StopProven=false 卡：%+v", got)
	}
	// 再次确认（无待确认）必须拒绝，不追加 Abandonment。
	if c.ConfirmCardAction(card.ID, "abandon") {
		t.Fatal("成功后再次确认不得成功")
	}
	if got := len(f.eng.Projection().Runs[f.runID].Abandonments); got != 1 {
		t.Fatalf("成功后再次确认不得追加 Abandonment：%d", got)
	}
}

// p4cManualApprovePayload 构造 manual.approve 的线上 payload（小驼峰 JSON，字段与 engine.ManualApprovePayload 一致）。
func p4cManualApprovePayload(t *testing.T, packageID, candidate string, reviewedDiff, confirmed bool, reason, actor string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"packageId": packageID, "candidateSha": candidate, "reviewedDiff": reviewedDiff,
		"confirmed": confirmed, "reason": reason, "actor": actor,
	})
	if err != nil {
		t.Fatalf("编码 manual.approve payload: %v", err)
	}
	return raw
}

// p4cPackageMergePayload 构造 package.merge 的线上 payload（小驼峰 JSON，字段与 engine.PackageMergePayload 一致）。
func p4cPackageMergePayload(t *testing.T, packageID, candidate, digest string, confirmed bool, reason, actor string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"packageId": packageID, "candidateSha": candidate, "expectedDigest": digest,
		"confirmed": confirmed, "reason": reason, "actor": actor,
	})
	if err != nil {
		t.Fatalf("编码 package.merge payload: %v", err)
	}
	return raw
}

// TestBackendSubmitCardCommandP4cKindsReachEngineAndPreserveRejections 用真实 Engine（已启动会话/工作包、真实
// Backend）验证 P4c 白名单：manual.approve/package.merge 不再被 workbench 当作 ErrCommandNotWired，而是原样
// 透传 ID/SessionID/RunID/Kind/Payload 进入 Engine handler，并由 Engine 以真实 Status/Reason/错误类型拒绝；
// 不同 payload 维度（packageId/ReviewedDiff/Confirmed/Reason/Actor/candidateSha/expectedDigest）分别触发
// Engine 的真实拒绝，证明这些字段确实被转发；所有拒绝都在任何状态写入前发生，Engine 投影不变、不调 Runner。
// 说明：完整成功的真实 approve→merge（真实提交/分片闸门/真实 Git 合并）需要较重的候选夹具，由独立集成
// 测试覆盖；本测试只验证 workbench 接线/透传/错误保真，不把未完成场景当成成功。
func TestBackendSubmitCardCommandP4cKindsReachEngineAndPreserveRejections(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, scriptedRunner(hits))
	f.start()
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef("refs/heads/main"))
	stepID := f.submitPackage("WP-1", "coder.c1", "src/a.txt", "cmd-submit-wp-p4c-forward")
	p2WaitStep(t, f, f.runID, stepID, engine.StepDone)
	ctx := context.Background()
	epBefore := f.eng.Projection()
	hitsBefore := hits.Load()

	type rejectCase struct {
		label         string
		cmd           ui.CardCommand
		wantErr       error
		wantStatus    string
		wantReason    string
		wantNotReason string
	}
	newCmd := func(id, kind string, payload json.RawMessage) ui.CardCommand {
		return ui.CardCommand{ID: id, SessionID: f.sessionID, RunID: f.runID, Kind: kind, Payload: payload}
	}
	cases := []rejectCase{
		// packageId 透传：Engine 按 payload.packageId 找不到目标工作包（而不是把卡命令当未接线）。
		{"manual.approve unknown package", newCmd("wb-card-manual.approve-forward-pkg", "manual.approve",
			p4cManualApprovePayload(t, "WP-NO-SUCH", "cand-x", true, true, "原因", "local-user")),
			engine.ErrNotFound, "rejected", "找不到 run " + f.runID + " 的工作包 WP-NO-SUCH", ""},
		{"package.merge unknown package", newCmd("wb-card-package.merge-forward-pkg", "package.merge",
			p4cPackageMergePayload(t, "WP-NO-SUCH", "cand-x", "digest-x", true, "原因", "local-user")),
			engine.ErrNotFound, "rejected", "找不到 run " + f.runID + " 的工作包 WP-NO-SUCH", ""},
		// manual.approve 的 ReviewedDiff/Confirmed/Reason/Actor/candidateSha 逐项透传：每一项缺失都由 Engine 给出对应真实原因。
		{"manual.approve reviewedDiff false", newCmd("wb-card-manual.approve-forward-nodiff", "manual.approve",
			p4cManualApprovePayload(t, "WP-1", "cand-x", false, true, "原因", "local-user")),
			engine.ErrBadCommand, "rejected", "manual.approve 必须显式 ReviewedDiff=true", "ErrCommandNotWired"},
		{"manual.approve confirmed false", newCmd("wb-card-manual.approve-forward-noconfirm", "manual.approve",
			p4cManualApprovePayload(t, "WP-1", "cand-x", true, false, "原因", "local-user")),
			engine.ErrBadCommand, "rejected", "manual.approve 必须显式 Confirmed=true", ""},
		{"manual.approve blank reason", newCmd("wb-card-manual.approve-forward-noreason", "manual.approve",
			p4cManualApprovePayload(t, "WP-1", "cand-x", true, true, "   ", "local-user")),
			engine.ErrBadCommand, "rejected", "manual.approve 必须提供非空 Reason", ""},
		{"manual.approve blank actor", newCmd("wb-card-manual.approve-forward-noactor", "manual.approve",
			p4cManualApprovePayload(t, "WP-1", "cand-x", true, true, "原因", "   ")),
			engine.ErrBadCommand, "rejected", "manual.approve 必须提供非空 Actor", ""},
		{"manual.approve blank candidate", newCmd("wb-card-manual.approve-forward-nocand", "manual.approve",
			p4cManualApprovePayload(t, "WP-1", "   ", true, true, "原因", "local-user")),
			engine.ErrCandidateMismatch, "rejected", "manual.approve 必须提供非空 candidateSha", ""},
		{"manual.approve candidate mismatch", newCmd("wb-card-manual.approve-forward-cand", "manual.approve",
			p4cManualApprovePayload(t, "WP-1", "cand-x", true, true, "原因", "local-user")),
			engine.ErrCandidateMismatch, "rejected", "ReviewCandidateSHA", ""},
		// package.merge 的 Confirmed/Actor/candidateSha/expectedDigest 逐项透传。
		{"package.merge confirmed false", newCmd("wb-card-package.merge-forward-noconfirm", "package.merge",
			p4cPackageMergePayload(t, "WP-1", "cand-x", "digest-x", false, "原因", "local-user")),
			engine.ErrBadCommand, "rejected", "package.merge 必须显式 Confirmed=true", ""},
		{"package.merge blank actor", newCmd("wb-card-package.merge-forward-noactor", "package.merge",
			p4cPackageMergePayload(t, "WP-1", "cand-x", "digest-x", true, "原因", "   ")),
			engine.ErrBadCommand, "rejected", "package.merge 必须提供非空 Actor", ""},
		{"package.merge blank candidate/digest", newCmd("wb-card-package.merge-forward-nocand", "package.merge",
			p4cPackageMergePayload(t, "WP-1", "", "", true, "原因", "local-user")),
			engine.ErrCandidateMismatch, "rejected", "package.merge 必须提供非空 candidateSha 与 expectedDigest", ""},
		{"package.merge no registered pending", newCmd("wb-card-package.merge-forward-nopending", "package.merge",
			p4cPackageMergePayload(t, "WP-1", "cand-x", "digest-x", true, "原因", "local-user")),
			engine.ErrCandidateMismatch, "rejected", "尚未登记待验收候选", ""},
	}
	for _, tc := range cases {
		res, err := b.SubmitCardCommand(ctx, tc.cmd)
		if err == nil {
			t.Fatalf("%s: Engine 应拒绝（未注册/缺证据），实际成功：res=%+v", tc.label, res)
		}
		if errors.Is(err, workbench.ErrCommandNotWired) {
			t.Fatalf("%s: P4c Kind 已接线，绝不能返回 ErrCommandNotWired：%v", tc.label, err)
		}
		if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s: 错误应包装 Engine 真实错误 %v：%v", tc.label, tc.wantErr, err)
		}
		if res.Accepted || res.Duplicate {
			t.Fatalf("%s: 失败不得被报告为 Accepted/Duplicate：%+v", tc.label, res)
		}
		if res.CommandID != tc.cmd.ID {
			t.Fatalf("%s: 失败回执应保留调用方 CommandID：got=%q want=%q", tc.label, res.CommandID, tc.cmd.ID)
		}
		if res.Status != tc.wantStatus {
			t.Fatalf("%s: 应保留 Engine 真实 Status=%q：%+v", tc.label, tc.wantStatus, res)
		}
		if !strings.Contains(res.Reason, tc.wantReason) {
			t.Fatalf("%s: Reason 应含真实原因 %q：%q", tc.label, tc.wantReason, res.Reason)
		}
		if tc.wantNotReason != "" && strings.Contains(res.Reason, tc.wantNotReason) {
			t.Fatalf("%s: Reason 不应是未接线文案 %q：%q", tc.label, tc.wantNotReason, res.Reason)
		}
		if len(res.Warnings) != 0 {
			t.Fatalf("%s: 失败结果不应带告警：%+v", tc.label, res.Warnings)
		}
		if strings.Contains(err.Error(), "P4b 仅支持") || strings.Contains(err.Error(), "P4c 仅支持") {
			t.Fatalf("%s: 错误不应是 workbench 未接线文案：%v", tc.label, err)
		}
	}
	// M-1：manual.approve/package.merge 不走 submitEngineCommand 的「缓存失败换新 attempt ID 重试」。
	// 当前 Engine 对 malformed payload 返回包装 ErrBadCommand（ErrBadCommand 不缓存，且 result 带 error），
	// 因此无法经真实 Engine 构造「Duplicate=true && Accepted=false && err==nil」的缓存失败来触达旧换 ID 分支；
	// 这里验证同一 ID 的 malformed payload 重放仍返回真实 ErrBadCommand（不产生 Duplicate 假成功、不二次执行、
	// 不换候选；malformed decode 时 Engine 回执 Status/Reason 可为空，workbench 仍用调用方 ID 回填 CommandID）；
	// 分支选择另由 cards_internal_test.go 的纯判据测试锁定。
	for _, kind := range []string{"manual.approve", "package.merge"} {
		probe := ui.CardCommand{
			ID: "wb-card-bad-payload-probe-" + kind, SessionID: f.sessionID, RunID: f.runID, Kind: kind,
			Payload: json.RawMessage(`{"packageId":`),
		}
		for attempt := 1; attempt <= 2; attempt++ {
			res, err := b.SubmitCardCommand(ctx, probe)
			if err == nil || !errors.Is(err, engine.ErrBadCommand) {
				t.Fatalf("%s malformed payload 第 %d 次应返回包装 ErrBadCommand（不缓存、不换 ID 重试）：res=%+v err=%v", kind, attempt, res, err)
			}
			if res.Accepted || res.Duplicate || res.CommandID != probe.ID || len(res.Warnings) != 0 {
				t.Fatalf("%s malformed payload 第 %d 次不得伪装接受/重放成功：%+v", kind, attempt, res)
			}
		}
	}
	if epAfter := f.eng.Projection(); !reflect.DeepEqual(epBefore, epAfter) {
		t.Fatalf("这些早期拒绝不得改变 Engine 状态：before=%+v after=%+v", epBefore, epAfter)
	}
	if hits.Load() != hitsBefore {
		t.Fatalf("失败命令不得调用 Runner：before=%d after=%d", hitsBefore, hits.Load())
	}
}

// p4cGitOut 在测试夹具中运行真实 git 并返回去除首尾空白的输出；失败立即 Fatal。
func p4cGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	base := []string{
		"--literal-pathspecs", "-C", dir,
		"-c", "core.hooksPath=" + filepath.Join(os.TempDir(), "coagents-p4c-no-hooks"),
		"-c", "core.autocrlf=false", "-c", "gc.auto=0", "-c", "commit.gpgSign=false",
		"-c", "user.name=p4c-test", "-c", "user.email=p4c-test@local",
	}
	cmd := exec.Command("git", append(base, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

// p4cCommitRunner 是真实 manual approve→merge 集成用的纯本地 Runner：在成员 worktree 写入 owns 文件、
// 真实 git add/commit，并返回 WriteWritten（不调用模型/网络/CLI）。写者 worktree 在 start 前由测试预建
// 并绑定到 coder.c1，与真实 driverboot 提供的成员 worktree 形态一致。
func p4cCommitRunner(hits *atomic.Int64) engine.Runner {
	return engine.RunnerFunc(func(_ context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		if hits != nil {
			hits.Add(1)
		}
		if len(spec.Owns) == 0 {
			err := errors.New("p4c runner: step owns 为空")
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		root := spec.Worktree
		if root == "" {
			root = spec.Cwd
		}
		rel := strings.TrimPrefix(spec.Owns[0], "./")
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		if err := os.WriteFile(full, []byte("p4c candidate for "+spec.WorkPackageID+"\n"), 0o644); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		if err := gitTry(root, "add", rel); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		if err := gitTry(root, "commit", "-m", "p4c candidate "+spec.WorkPackageID); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		sid := spec.BackendSessionID
		if sid == "" {
			sid = "sess-" + string(spec.MemberID)
		}
		emit(engine.StepEvent{Kind: engine.EvDelivered, Delivered: true, SessionID: sid, Cwd: root})
		return engine.StepResult{
			SessionID: sid, Final: "done " + spec.WorkPackageID,
			ExitCode: 0, Delivered: true, WriteState: engine.WriteWritten,
		}, nil
	})
}

// p4cWaitPkg 等待指定工作包进入 want 状态，返回该时刻的 Engine 工作包快照。
func p4cWaitPkg(t *testing.T, f *fixture, pkgID, want string) engine.PackageState {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last engine.PackageState
	found := false
	for time.Now().Before(deadline) {
		if run, ok := f.eng.Projection().Runs[f.runID]; ok {
			if pkg := run.Packages[pkgID]; pkg != nil {
				last, found = *pkg, true
				if pkg.Status == want {
					return *pkg
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !found {
		t.Fatalf("等待工作包 %s 进入 %s 超时：run 中没有该工作包", pkgID, want)
	}
	t.Fatalf("等待工作包 %s 进入 %s 超时（当前 status=%q reason=%q）", pkgID, want, last.Status, last.Reason)
	return engine.PackageState{}
}

// p4cApprovePayloadFromView 返回 M3Controller.View 中按 kind 找到的卡片（用于真实 Engine 回读）。
func p4cCardByKindForTest(t *testing.T, v ui.M3View, kind string) ui.CardView {
	t.Helper()
	for _, card := range v.Cards {
		if card.Kind == kind {
			return card
		}
	}
	t.Fatalf("M3Controller.View 缺少 kind=%q 的卡片（当前 ID=%v）", kind, m3P4cViewIDsForTest(v))
	return ui.CardView{}
}

func m3P4cViewIDsForTest(v ui.M3View) []string {
	out := make([]string, 0, len(v.Cards))
	for _, c := range v.Cards {
		out = append(out, c.ID)
	}
	return out
}

// TestBackendP4cManualApproveAndMergeThroughRealEngine 是 P4c 的真实全链路集成（无 fake sink/无 fake state）：
// 真实 store + 真实 Git 仓库/worktree + 脚本 Runner（真实 commit，不调模型）+ 真实 Engine +
// 真实 Backend(ui.M3CardsProvider/CardCommandSink) + 真实 M3Controller。
//
// 流程：work=manual 的 2 分片包只提交 1 个真实 pass 分片（gate 未收齐 → 候选已钉住、PkgReviewing）→ 卡片投影
// 出现 enabled approval/approve → M3Controller.CardAction("approve") 只建确认（不发送）→ 未勾选 ReviewedDiff
// 被拒且 package 不变 → 勾选+原因后 ConfirmCardAction 经真实 Backend 发 manual.approve（UI 生成的真实 payload）→
// Engine 登记 ManualOnly pending、Status=awaiting-acceptance、ReviewPassed 仍 false、不合并 → 刷新后出现 pending
// merge 卡（CandidateSHA/ExpectedDigest/ManualOnly/WorkMode）→ CardAction("merge") 只建确认 → Confirm 经真实
// Backend 发 package.merge（UI 生成的精确 6 键 payload）→ Engine 真实 --no-ff 合并 mission、pkg published、
// ReviewPassed 仍 false、MergeCommit 非空、写域释放/merge feed 真实 → 刷新后 merge 卡只读 published、不再有可点
// 动作，且没有本地伪造状态。
func TestBackendP4cManualApproveAndMergeThroughRealEngine(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, p4cCommitRunner(hits))
	f.missionRef = "" // 走 Engine 默认规范 MissionRef：真实创建 mission 分支与工作树
	// 预建写者 worktree（真实产品由 driverboot/工作树管理提供），并把 coder.c1 的绑定 Cwd 指向它。
	wtPath := filepath.Join(f.repo, ".coagents", "worktrees", f.runID, "coder.c1")
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		t.Fatalf("创建写者 worktree 父目录: %v", err)
	}
	if err := gitTry(f.repo, "worktree", "add", "-b", "coagents/"+f.runID+"/coder.c1", wtPath, "HEAD"); err != nil {
		t.Fatalf("创建写者 worktree: %v", err)
	}
	bindings := testBindings(f.repo)
	for i := range bindings {
		if bindings[i].Member == "coder.c1" {
			bindings[i].Cwd = wtPath
		}
	}
	f.startSession(f.sessionID, f.runID, testRules(), bindings)

	// 提交 1 个 work=manual 包 + 2 个必审只读分片；Runner 在写者 worktree 真实提交候选。
	shardSpecs := []engine.ReviewShardSpec{
		{ShardID: "WP-1-sh-1", Member: agent.MemberID("reviewer.r1"), RequiredAC: []string{"AC-1"}, Sandbox: agent.SandboxPolicy("read-only")},
		{ShardID: "WP-1-sh-2", Member: agent.MemberID("reviewer.r1"), RequiredAC: []string{"AC-1"}, Sandbox: agent.SandboxPolicy("read-only")},
	}
	pkgs := []agent.WorkPackage{{
		ID: "WP-1", Goal: "实现 WP-1", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1",
	}}
	submitPkgs, err := json.Marshal(engine.SubmitPackagesPayload{
		RunID: f.runID, Packages: pkgs, ReviewShards: map[string][]engine.ReviewShardSpec{"WP-1": shardSpecs},
	})
	if err != nil {
		t.Fatalf("编码 SubmitPackagesPayload: %v", err)
	}
	if res, err := f.eng.Submit(engine.Command{
		ID: "p4c-real-submit-packages", RunID: f.runID, Kind: engine.CmdSubmitPackages, Payload: submitPkgs,
	}); err != nil || !res.Accepted {
		t.Fatalf("真实提交 work=manual 工作包/审阅分片失败：res=%+v err=%v", res, err)
	}
	p4cWaitPkg(t, f, "WP-1", engine.PkgAwaitingReview)

	runBeforeReview := f.eng.Projection().Runs[f.runID]
	missionRef := runBeforeReview.MissionRef
	if missionRef == "" {
		t.Fatalf("规范 mission 应已创建：%+v", runBeforeReview)
	}
	missionHead := p4cGitOut(t, f.repo, "rev-parse", missionRef)
	cand := p4cGitOut(t, wtPath, "rev-parse", "HEAD")
	base := p4cGitOut(t, f.repo, "merge-base", missionHead, cand)
	rulesDigest := f.eng.Projection().Sessions[f.sessionID].RulesDigest
	if rulesDigest == "" || base == "" || base == cand {
		t.Fatalf("前置：候选/规则/审计基点不完整：cand=%q base=%q rules=%q", cand, base, rulesDigest)
	}
	passRaw := json.RawMessage(`{"verdict":"pass","summary":"通过","issues":[]}`)
	meta := engine.ShardMeta{
		RunID: f.runID, Member: agent.MemberID("reviewer.r1"),
		Artifact: engine.OID(cand), Base: engine.OID(base), RuleDigest: rulesDigest,
		RequiredAC: []string{"AC-1"},
		Covered: []engine.Coverage{{
			AC: "AC-1", SourceRef: "src/a.txt:1-1", SpanDigest: "sha256:test-span-AC-1", Complete: true,
		}},
		RequiredFiles: []string{"src/a.txt"}, OwnedExact: []string{"src/a.txt"},
		Dependencies: []agent.DomainKey{}, RequiredDomains: []agent.DomainKey{},
		Toolchain: "go1.27.3", Source: "review",
	}
	shardPayload, err := json.Marshal(engine.ReviewSubmitPayload{
		RunID: f.runID, PackageID: "WP-1", ReviewerMember: agent.MemberID("reviewer.r1"),
		ReviewRaw: passRaw, CommitSHA: cand, ShardID: "WP-1-sh-1", ShardMeta: meta,
	})
	if err != nil {
		t.Fatalf("编码 ReviewSubmitPayload: %v", err)
	}
	// 只提交 2 个必需分片中的 1 个：真实 gate 未收齐（不 pass），但候选被 gated 提交真实核验并钉住。
	if res, err := f.eng.Submit(engine.Command{
		ID: "p4c-real-shard-1", RunID: f.runID, Kind: engine.CmdSubmitReview, Payload: shardPayload,
	}); err != nil || !res.Accepted {
		t.Fatalf("真实提交首个审阅分片失败：res=%+v err=%v", res, err)
	}
	pkg := p4cWaitPkg(t, f, "WP-1", engine.PkgReviewing)
	if pkg.ReviewCandidateSHA != cand || pkg.ReviewPassed || pkg.PendingDigest != "" ||
		pkg.PendingCandidateSHA != "" || pkg.Status != engine.PkgReviewing {
		t.Fatalf("未收齐分片后应 PkgReviewing + ReviewCandidateSHA=cand + 无 pending/非 passed：%+v", pkg)
	}

	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef(""))
	c := ui.NewM3Controller(b)
	if err := c.SelectSession(f.sessionID); err != nil {
		t.Fatalf("M3Controller.SelectSession(%s): %v", f.sessionID, err)
	}
	approvalCard := p4cCardByKindForTest(t, c.View(), ui.CardKindApproval)
	if approvalCard.Approval == nil || approvalCard.Approval.CandidateSHA != cand || approvalCard.Approval.PackageID != "WP-1" ||
		approvalCard.PackageID != "WP-1" || approvalCard.RunID != f.runID {
		t.Fatalf("真实 approval 卡应绑定精确候选/Package/Run：%+v", approvalCard)
	}
	var approveBtn *ui.CardButton
	for i := range approvalCard.Actions {
		if approvalCard.Actions[i].Action == "approve" {
			approveBtn = &approvalCard.Actions[i]
		}
	}
	if approveBtn == nil || !approveBtn.Enabled || approveBtn.CommandKind != "manual.approve" || !approveBtn.Dangerous {
		t.Fatalf("未收齐但无 blocker 的 work=manual 候选应给出 enabled approve 动作：%+v", approvalCard.Actions)
	}

	// 首次点击只建确认，不改 Engine 状态。
	c.CardAction(approvalCard.ID, "approve")
	approveConfirm := c.View().CardConfirm
	if approveConfirm == nil || approveConfirm.Action != "approve" || approveConfirm.CommandKind != "manual.approve" ||
		approveConfirm.CandidateSHA != cand || approveConfirm.RunID != f.runID || approveConfirm.PackageID != "WP-1" ||
		approveConfirm.NeedReviewedDiff != true || approveConfirm.ReviewedDiff {
		t.Fatalf("真实 approve 确认快照不符合契约：%+v", approveConfirm)
	}
	if got := p4cWaitPkg(t, f, "WP-1", engine.PkgReviewing); got.PendingDigest != "" || got.Status != engine.PkgReviewing {
		t.Fatalf("首次 CardAction(approve) 不得改 Engine pending/状态：%+v", got)
	}

	approveReason := "  已逐行复核候选 diff，人工放行（真实 Engine 集成）  "
	c.SetConfirmReason(approveReason)
	if c.ConfirmCardAction(approvalCard.ID, "approve") {
		t.Fatal("未勾选 ReviewedDiff 的 approve 在真实链路上必须被 UI 拒绝")
	}
	if got := p4cWaitPkg(t, f, "WP-1", engine.PkgReviewing); got.PendingDigest != "" || got.Status != engine.PkgReviewing {
		t.Fatalf("未勾选 ReviewedDiff 的确认不得发送/改 Engine：%+v", got)
	}
	if v := c.View(); v.CardConfirm == nil || v.CardConfirm.ReviewedDiff || !strings.Contains(v.Notice, "必须勾选已复核差异") {
		t.Fatalf("未勾选拒绝后应保留确认并 Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
	}

	c.SetReviewedDiff(true)
	if !c.ConfirmCardAction(approvalCard.ID, "approve") {
		t.Fatalf("合法 approve 应经真实 Backend/Engine 成功：notice=%q", c.View().Notice)
	}
	approved := p4cWaitPkg(t, f, "WP-1", engine.PkgAwaitingAcceptance)
	if approved.Status != engine.PkgAwaitingAcceptance || !approved.PendingManualOnly || approved.ReviewPassed ||
		approved.PendingDigest == "" || approved.PendingCandidateSHA != cand || approved.ReviewCandidateSHA != cand ||
		approved.ApprovedSHA != "" || approved.MergeCommit != "" {
		t.Fatalf("real manual.approve 应登记 ManualOnly pending、ReviewPassed=false、不合并：%+v", approved)
	}
	if v := c.View(); v.CardConfirm != nil || v.Notice != "" {
		t.Fatalf("approve 成功后应清确认/Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
	}
	pendingDigest := approved.PendingDigest

	// 刷新后出现待确认 merge 卡：精确 Candidate/ExpectedDigest/ManualOnly/WorkMode。
	mergeCard := p4cCardByKindForTest(t, c.View(), ui.CardKindMerge)
	if mergeCard.Merge == nil || mergeCard.Merge.Pending != true || mergeCard.Merge.Published ||
		mergeCard.Merge.CandidateSHA != cand || mergeCard.Merge.ExpectedDigest != pendingDigest ||
		!mergeCard.Merge.ManualOnly || mergeCard.Merge.WorkMode != "manual" ||
		mergeCard.PackageID != "WP-1" || mergeCard.RunID != f.runID {
		t.Fatalf("manual-only pending 后 merge 卡字段不正确：%+v merge=%+v", mergeCard, mergeCard.Merge)
	}
	var mergeBtn *ui.CardButton
	for i := range mergeCard.Actions {
		if mergeCard.Actions[i].Action == "merge" {
			mergeBtn = &mergeCard.Actions[i]
		}
	}
	if mergeBtn == nil || !mergeBtn.Enabled || mergeBtn.CommandKind != "package.merge" || !mergeBtn.Dangerous {
		t.Fatalf("已登记 pending 的 work=manual 合并卡应给出 enabled merge 动作：%+v", mergeCard.Actions)
	}

	// 首次点击只建确认，不合并/不改 Engine。
	c.CardAction(mergeCard.ID, "merge")
	mergeConfirm := c.View().CardConfirm
	if mergeConfirm == nil || mergeConfirm.Action != "merge" || mergeConfirm.CommandKind != "package.merge" ||
		mergeConfirm.RunID != f.runID || mergeConfirm.PackageID != "WP-1" ||
		mergeConfirm.CandidateSHA != cand || mergeConfirm.ExpectedDigest != pendingDigest ||
		!mergeConfirm.NeedReason || mergeConfirm.NeedReviewedDiff || mergeConfirm.ReviewedDiff {
		t.Fatalf("真实 merge 确认快照不符合契约：%+v", mergeConfirm)
	}
	if got := p4cWaitPkg(t, f, "WP-1", engine.PkgAwaitingAcceptance); got.Status != engine.PkgAwaitingAcceptance || got.MergeCommit != "" {
		t.Fatalf("首次 CardAction(merge) 不得改 Engine 状态：%+v", got)
	}
	mergeReason := "  已核对精确候选与摘要，确认人工合并（真实 Engine 集成）  "
	c.SetConfirmReason(mergeReason)
	if !c.ConfirmCardAction(mergeCard.ID, "merge") {
		t.Fatalf("合法 merge 应经真实 Backend/Engine 成功：notice=%q", c.View().Notice)
	}
	published := p4cWaitPkg(t, f, "WP-1", engine.PkgPublished)
	if published.Status != engine.PkgPublished || published.MergeCommit == "" || published.ReviewPassed ||
		!published.PendingManualOnly || published.PendingCandidateSHA != cand || published.PendingDigest != pendingDigest {
		t.Fatalf("manual-only package.merge 成功后应 published/MergeCommit/ReviewPassed=false：%+v", published)
	}
	mergeSHA := published.MergeCommit
	if mergeSHA == missionHead || mergeSHA == cand {
		t.Fatalf("manual merge 应产生新的真实 merge commit：merge=%q missionHead=%q cand=%q", mergeSHA, missionHead, cand)
	}
	// 真实 Git 核验：merge commit 有两个父提交（--no-ff：第一父为 mission HEAD、第二父为候选），候选已入 mission。
	parents := strings.Fields(p4cGitOut(t, f.repo, "rev-list", "--parents", "-n", "1", missionRef))
	if len(parents) != 3 || parents[0] != mergeSHA || parents[1] != missionHead || parents[2] != cand {
		t.Fatalf("真实 Git merge commit parents 不符合 --no-ff(missionHead,candidate)：%v", parents)
	}
	if err := gitTry(f.repo, "merge-base", "--is-ancestor", cand, missionRef); err != nil {
		t.Fatalf("候选提交应已成为 mission 祖先：%v", err)
	}
	// 真实 feed 使用人工合并措辞（不称自动/审查通过）；并包含真实 merge SHA。
	msgs, authoritative, err := b.M3SessionFeed(f.sessionID)
	if err != nil || !authoritative {
		t.Fatalf("读取真实会话 feed 失败：authoritative=%v err=%v", authoritative, err)
	}
	foundMergeFeed := false
	for _, m := range msgs {
		if strings.Contains(m.Body, mergeSHA) && strings.Contains(m.Body, "人工确认发布合并到 mission") {
			foundMergeFeed = true
			if strings.Contains(m.Body, "审查通过") || strings.Contains(m.Body, "自动合并") {
				t.Fatalf("manual-only 合并 feed 不得称审查通过/自动合并：%q", m.Body)
			}
		}
	}
	if !foundMergeFeed {
		t.Fatalf("真实合并后 feed 应含人工合并措辞与 merge SHA %s：%+v", mergeSHA, msgs)
	}
	// 成功后 Controller 清确认与 Notice；刷新后只读显示 published/MergeCommit，绝不本地伪造。
	if v := c.View(); v.CardConfirm != nil || v.Notice != "" {
		t.Fatalf("merge 成功后应清确认/Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
	}
	publishedCard := p4cCardByKindForTest(t, c.View(), ui.CardKindMerge)
	if publishedCard.Merge == nil || !publishedCard.Merge.Published || publishedCard.Merge.MergeCommit != mergeSHA ||
		publishedCard.Merge.Pending != true || publishedCard.Merge.ExpectedDigest != pendingDigest ||
		publishedCard.Merge.CandidateSHA != cand {
		t.Fatalf("刷新后的 merge 卡应只读显示真实 published/MergeCommit：%+v merge=%+v", publishedCard, publishedCard.Merge)
	}
	// published 后 Engine 仍投影 disabled merge 动作（真实原因），UI 不再渲染可点按钮；CardAction 拒绝且不设确认。
	var disabledMerge *ui.CardButton
	for i := range publishedCard.Actions {
		if publishedCard.Actions[i].Action == "merge" {
			disabledMerge = &publishedCard.Actions[i]
		}
	}
	if disabledMerge == nil || disabledMerge.Enabled || strings.TrimSpace(disabledMerge.DisabledReason) == "" {
		t.Fatalf("published 后 Engine 应给出 disabled merge 动作与真实原因：%+v", publishedCard.Actions)
	}
	c.CardAction(publishedCard.ID, "merge")
	if v := c.View(); v.CardConfirm != nil || !strings.Contains(v.Notice, "已发布") {
		t.Fatalf("published 后 CardAction(merge) 不得再建确认，应 Notice 真实已发布原因：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
	}
	if got := p4cWaitPkg(t, f, "WP-1", engine.PkgPublished); got.MergeCommit != mergeSHA || got.Status != engine.PkgPublished {
		t.Fatalf("重新点击不得再次合并/改状态：%+v", got)
	}
	if hits.Load() == 0 {
		t.Fatal("前置：真实 Runner 应至少被写者步骤调用一次")
	}
}

// TestBackendP4cPackageMergeWarningsBecomeNotice 在真实 Engine 的 gated 2/2 收齐（work=manual，自动登记
// PkgPassed+pending）路径上验证 package.merge 成功但附属 feed 落盘失败时的 Warnings 语义：
//   - 真实 Backend.SubmitCardCommand 返回 Accepted=true/Status=published + 非空 Warnings（业务已生效，不是失败）；
//   - Warnings 原样进入返回回执并记录到 lastWarning→Projection.Notice（独立副本，不被调用方篡改污染）；
//   - Engine 的真实合并/ReviewPassed 已生效；恢复 feed 后读侧提示不被误改成成功。
//
// 该用例与 manual-only 链路互为补充：前者是人工复核接管登记后合并，本用例是完整 gate pass 登记后合并。
func TestBackendP4cPackageMergeWarningsBecomeNotice(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, p4cCommitRunner(hits))
	f.missionRef = ""
	wtPath := filepath.Join(f.repo, ".coagents", "worktrees", f.runID, "coder.c1")
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		t.Fatalf("创建写者 worktree 父目录: %v", err)
	}
	if err := gitTry(f.repo, "worktree", "add", "-b", "coagents/"+f.runID+"/coder.c1", wtPath, "HEAD"); err != nil {
		t.Fatalf("创建写者 worktree: %v", err)
	}
	bindings := testBindings(f.repo)
	for i := range bindings {
		if bindings[i].Member == "coder.c1" {
			bindings[i].Cwd = wtPath
		}
	}
	f.startSession(f.sessionID, f.runID, testRules(), bindings)

	shardSpecs := []engine.ReviewShardSpec{
		{ShardID: "WP-2-sh-1", Member: agent.MemberID("reviewer.r1"), RequiredAC: []string{"AC-1"}, Sandbox: agent.SandboxPolicy("read-only")},
		{ShardID: "WP-2-sh-2", Member: agent.MemberID("reviewer.r1"), RequiredAC: []string{"AC-1"}, Sandbox: agent.SandboxPolicy("read-only")},
	}
	pkgs := []agent.WorkPackage{{
		ID: "WP-2", Goal: "实现 WP-2", Owns: []string{"src/b.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1",
	}}
	submitPkgs, err := json.Marshal(engine.SubmitPackagesPayload{
		RunID: f.runID, Packages: pkgs, ReviewShards: map[string][]engine.ReviewShardSpec{"WP-2": shardSpecs},
	})
	if err != nil {
		t.Fatalf("编码 SubmitPackagesPayload: %v", err)
	}
	if res, err := f.eng.Submit(engine.Command{
		ID: "p4c-warn-submit-packages", RunID: f.runID, Kind: engine.CmdSubmitPackages, Payload: submitPkgs,
	}); err != nil || !res.Accepted {
		t.Fatalf("真实提交 work=manual 工作包/审阅分片失败：res=%+v err=%v", res, err)
	}
	p4cWaitPkg(t, f, "WP-2", engine.PkgAwaitingReview)

	run := f.eng.Projection().Runs[f.runID]
	missionRef := run.MissionRef
	missionHead := p4cGitOut(t, f.repo, "rev-parse", missionRef)
	cand := p4cGitOut(t, wtPath, "rev-parse", "HEAD")
	base := p4cGitOut(t, f.repo, "merge-base", missionHead, cand)
	rulesDigest := f.eng.Projection().Sessions[f.sessionID].RulesDigest
	passRaw := json.RawMessage(`{"verdict":"pass","summary":"通过","issues":[]}`)
	meta := engine.ShardMeta{
		RunID: f.runID, Member: agent.MemberID("reviewer.r1"),
		Artifact: engine.OID(cand), Base: engine.OID(base), RuleDigest: rulesDigest,
		RequiredAC: []string{"AC-1"},
		Covered: []engine.Coverage{{
			AC: "AC-1", SourceRef: "src/b.txt:1-1", SpanDigest: "sha256:test-span-AC-1", Complete: true,
		}},
		RequiredFiles: []string{"src/b.txt"}, OwnedExact: []string{"src/b.txt"},
		Dependencies: []agent.DomainKey{}, RequiredDomains: []agent.DomainKey{},
		Toolchain: "go1.27.3", Source: "review",
	}
	// 2/2 分片真实收齐 → gated pass → work=manual 自动登记 pending（PkgPassed、ReviewPassed=true、PendingManualOnly=false）。
	for i, shardID := range []string{"WP-2-sh-1", "WP-2-sh-2"} {
		shardPayload, err := json.Marshal(engine.ReviewSubmitPayload{
			RunID: f.runID, PackageID: "WP-2", ReviewerMember: agent.MemberID("reviewer.r1"),
			ReviewRaw: passRaw, CommitSHA: cand, ShardID: shardID, ShardMeta: meta,
		})
		if err != nil {
			t.Fatalf("编码 shard %d ReviewSubmitPayload: %v", i+1, err)
		}
		res, err := f.eng.Submit(engine.Command{
			ID: fmt.Sprintf("p4c-warn-shard-%d", i+1), RunID: f.runID, Kind: engine.CmdSubmitReview, Payload: shardPayload,
		})
		if err != nil || !res.Accepted {
			t.Fatalf("真实提交第 %d 个审阅分片失败：res=%+v err=%v", i+1, res, err)
		}
	}
	passed := p4cWaitPkg(t, f, "WP-2", engine.PkgPassed)
	if passed.PendingDigest == "" || passed.PendingCandidateSHA != cand || passed.PendingManualOnly ||
		!passed.ReviewPassed || passed.ReviewCandidateSHA != cand || passed.MergeCommit != "" {
		t.Fatalf("gated 2/2 pass 后 work=manual 应 PkgPassed 且登记 pending（ManualOnly=false、ReviewPassed=true）：%+v", passed)
	}
	digest := passed.PendingDigest
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef(""))
	ctx := context.Background()

	// 以目录占用 feed.jsonl 注入真实 feed 写入失败：合并业务应已生效，但附属 feed 落盘只作 Warnings。
	feedPath := filepath.Join(f.st.RunDir(f.runID), "feed.jsonl")
	if err := os.Remove(feedPath); err != nil && !os.IsNotExist(err) {
		t.Fatalf("移除 feed.jsonl: %v", err)
	}
	if err := os.Mkdir(feedPath, 0o700); err != nil {
		t.Fatalf("以目录占用 feed.jsonl 注入写入失败: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(feedPath)
		_ = os.WriteFile(feedPath, nil, 0o600)
	})

	mergeCmd := ui.CardCommand{
		ID: "wb-card-package.merge-warn-real", SessionID: f.sessionID, RunID: f.runID, Kind: "package.merge",
		Payload: p4cPackageMergePayload(t, "WP-2", cand, digest, true, "  坏 feed 下的真实人工合并  ", "local-user"),
	}
	res, err := b.SubmitCardCommand(ctx, mergeCmd)
	if err != nil {
		t.Fatalf("feed 落盘失败不应把已生效的 package.merge 改报错误：%v", err)
	}
	if !res.Accepted || res.Duplicate || res.CommandID != mergeCmd.ID || res.Status != engine.PkgPublished {
		t.Fatalf("坏 feed 时 package.merge 业务应已接受并带真实回执：%+v", res)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "业务操作已生效，但群聊消息未落盘") {
		t.Fatalf("坏 feed 应返回真实 Warnings（业务已生效/消息未落盘）：%+v", res.Warnings)
	}
	if strings.TrimSpace(res.Reason) == "" {
		t.Fatalf("带告警的成功回执仍应保留 Engine Reason：%+v", res)
	}
	notice := b.Projection().Notice
	if notice == "" || !strings.Contains(notice, res.Warnings[0]) {
		t.Fatalf("Warnings 应记录到 lastWarning 并经 Projection.Notice 展示：notice=%q warnings=%q", notice, res.Warnings)
	}
	// 返回的 Warnings 必须是独立副本：调用方篡改不影响已记录的告警。
	res.Warnings[0] = "调用方篡改"
	if got := b.Projection().Notice; got != notice {
		t.Fatalf("修改返回的 Warnings 不得污染 lastWarning：got=%q want=%q", got, notice)
	}
	published := p4cWaitPkg(t, f, "WP-2", engine.PkgPublished)
	if published.MergeCommit == "" || !published.ReviewPassed || published.PendingCandidateSHA != cand || published.PendingDigest != digest {
		t.Fatalf("坏 feed 下业务仍应真实 published/MergeCommit/ReviewPassed 不变：%+v", published)
	}
	parents := strings.Fields(p4cGitOut(t, f.repo, "rev-list", "--parents", "-n", "1", missionRef))
	if len(parents) != 3 || parents[0] != published.MergeCommit || parents[1] != missionHead || parents[2] != cand {
		t.Fatalf("真实 Git merge commit parents 不符合 --no-ff(missionHead,candidate)：%v", parents)
	}
	if err := gitTry(f.repo, "merge-base", "--is-ancestor", cand, missionRef); err != nil {
		t.Fatalf("候选提交应已成为 mission 祖先：%v", err)
	}
	// 恢复可读 feed；业务/告警事实保持（失败命令不会清 lastWarning 的共享语义由既有 P4b 用例覆盖）。
	if err := os.RemoveAll(feedPath); err != nil {
		t.Fatalf("恢复 feed（移除占用目录）: %v", err)
	}
	if err := os.WriteFile(feedPath, nil, 0o600); err != nil {
		t.Fatalf("恢复可读 feed 文件: %v", err)
	}
	if got := b.Projection().Notice; got != notice {
		t.Fatalf("恢复 feed 不得改写最近一次成功告警：got=%q want=%q", got, notice)
	}
}

// p4dRetryPayload 构造与 UI 完全一致的 rework.retry payload：精确 2 键 {runId, packageId}（无
// reviewedDiff/confirmed/reason/actor）。Engine 的 ReworkRetryPayload 无 JSON tag，依赖大小写不敏感匹配。
func p4dRetryPayload(t *testing.T, runID, packageID string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"runId": runID, "packageId": packageID})
	if err != nil {
		t.Fatalf("编码 rework.retry payload: %v", err)
	}
	return raw
}

// TestBackendSubmitCardCommandReworkRetryReachesEngineAndPreservesRejections 用真实 Engine+store+脚本
// Runner 验证 P4d-1 workbench 白名单/透传：
//   - rework.retry 不再被 ErrCommandNotWired 拦截，而是把 ID/SessionID/RunID/Kind/Payload 原样送入
//     Engine 的 cmdRetryRework；Engine 的真实拒绝（非可重试/non-blank packageId/runId 不一致/未知
//     RunID/未知包/坏 payload）原样反映在回执的 Status/Reason/错误类型中；
//   - 同 ID 同 payload 重放由 Engine ledger 返回 Duplicate，不重复执行；同 ID 异 payload 得 ErrDuplicateID；
//   - 这些拒绝不改变 Engine 投影、不调 Runner、不走旧 Submit。
func TestBackendSubmitCardCommandReworkRetryReachesEngineAndPreservesRejections(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, scriptedRunner(hits))
	f.start()
	stepID := f.submitPackage("WP-1", "coder.c1", "src/a.txt", "cmd-submit-wp-p4d-forward")
	p2WaitStep(t, f, f.runID, stepID, engine.StepDone)
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef("refs/heads/main"))
	ctx := context.Background()
	epBefore := f.eng.Projection()
	hitsBefore := hits.Load()

	newCmd := func(id, runID, kind string, payload json.RawMessage) ui.CardCommand {
		return ui.CardCommand{ID: id, SessionID: f.sessionID, RunID: runID, Kind: kind, Payload: payload}
	}
	type rejectCase struct {
		label       string
		cmd         ui.CardCommand
		wantErr     error
		wantStatus  string
		wantReason  string
		wantNotText string
	}
	cases := []rejectCase{
		// kind 已接线 + packageId 透传：Engine 按真实可重试判据拒绝（不存在的包/不可重试包走不同原因）。
		{"non-retryable package reaches handler", newCmd("wb-card-rework.retry-forward-nonretryable", f.runID, "rework.retry",
			p4dRetryPayload(t, f.runID, "WP-1")), nil, "", "该包当前没有未消耗的打回可重试", "ErrCommandNotWired"},
		{"unknown package forwarded", newCmd("wb-card-rework.retry-forward-unknownpkg", f.runID, "rework.retry",
			p4dRetryPayload(t, f.runID, "WP-NO-SUCH")), engine.ErrNotFound, "rejected", "找不到 run " + f.runID + " 的工作包 WP-NO-SUCH", "ErrCommandNotWired"},
		// payload.runId 非空必须等于权威 Command.RunID（RunID 透传/绑定校验）。
		{"payload runId mismatch", newCmd("wb-card-rework.retry-forward-runmismatch", f.runID, "rework.retry",
			p4dRetryPayload(t, "run-other", "WP-1")), engine.ErrCandidateMismatch, "rejected", "不一致", "ErrCommandNotWired"},
		// Command.RunID 透传：未知 RunID 不得回退 active run。
		{"unknown command run id", newCmd("wb-card-rework.retry-forward-unknownrun", "run-no-such", "rework.retry",
			p4dRetryPayload(t, "run-no-such", "WP-1")), engine.ErrNotFound, "rejected", "找不到 run run-no-such，拒绝重试打回", "ErrCommandNotWired"},
		// payload.packageId 为空/空白由 Engine 拒绝（证明 packageId 键确实被转发）。
		{"empty package id", newCmd("wb-card-rework.retry-forward-emptypkg", f.runID, "rework.retry",
			p4dRetryPayload(t, f.runID, "")), engine.ErrBadCommand, "rejected", "必须携带非空 packageId", "ErrCommandNotWired"},
		{"blank package id", newCmd("wb-card-rework.retry-forward-blankpkg", f.runID, "rework.retry",
			p4dRetryPayload(t, f.runID, "   ")), engine.ErrBadCommand, "rejected", "必须携带非空 packageId", "ErrCommandNotWired"},
		// 坏 payload 由 Engine 拒绝（ErrBadCommand；命令摘要先于 handler 解码失败时回执 Status/Reason 可为空，
		// 保持既有 P4c 探针的诚实口径：只断言错误类型/非未接线/不伪装接受）。
		{"malformed payload", newCmd("wb-card-rework.retry-forward-badjson", f.runID, "rework.retry",
			json.RawMessage(`{"packageId":`)), engine.ErrBadCommand, "", "", "ErrCommandNotWired"},
	}
	for _, tc := range cases {
		res, err := b.SubmitCardCommand(ctx, tc.cmd)
		if err == nil {
			t.Fatalf("%s: Engine 应拒绝（非可重试/绑定不符），实际成功：res=%+v", tc.label, res)
		}
		if errors.Is(err, workbench.ErrCommandNotWired) {
			t.Fatalf("%s: rework.retry 已接线，绝不能返回 ErrCommandNotWired：%v", tc.label, err)
		}
		if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s: 错误应包装 Engine 真实错误 %v：%v", tc.label, tc.wantErr, err)
		}
		if res.Accepted || res.Duplicate {
			t.Fatalf("%s: 失败不得被报告为 Accepted/Duplicate：%+v", tc.label, res)
		}
		if res.CommandID != tc.cmd.ID {
			t.Fatalf("%s: 回执应保留调用方 CommandID（ID 透传）：got=%q want=%q", tc.label, res.CommandID, tc.cmd.ID)
		}
		if tc.wantStatus != "" && res.Status != tc.wantStatus {
			t.Fatalf("%s: 应保留 Engine 真实 Status=%q：%+v", tc.label, tc.wantStatus, res)
		}
		if tc.wantReason != "" && !strings.Contains(res.Reason, tc.wantReason) {
			t.Fatalf("%s: Reason 应含真实原因 %q：%q", tc.label, tc.wantReason, res.Reason)
		}
		if strings.Contains(res.Reason, tc.wantNotText) {
			t.Fatalf("%s: Reason 不应是 workbench 未接线文案：%q", tc.label, res.Reason)
		}
		if strings.Contains(err.Error(), "尚未接线") {
			t.Fatalf("%s: 错误不应是 workbench 未接线文案：%v", tc.label, err)
		}
	}
	if epAfter := f.eng.Projection(); !reflect.DeepEqual(epBefore, epAfter) {
		t.Fatalf("这些早期拒绝不得改变 Engine 状态：before=%+v after=%+v", epBefore, epAfter)
	}
	if hits.Load() != hitsBefore {
		t.Fatalf("失败命令不得调用 Runner：before=%d after=%d", hitsBefore, hits.Load())
	}
	// 旧 Submit 白名单不因 P4d 扩张：rework.retry 仍被旧 Submit 拒绝。
	if err := b.Submit(ui.Command{Kind: "rework.retry", SessionID: f.sessionID, Text: "旧路径仍不接线"}); !errors.Is(err, workbench.ErrCommandNotWired) {
		t.Fatalf("旧 Submit(rework.retry) 仍应返回 ErrCommandNotWired，实际 %v", err)
	}
}

// p4dBlockerReviewRaw 构造真实 Engine 非分片审阅的 blocker fail 原文，触发自动打回（Runner 返回 WriteNone）。
func p4dBlockerReviewRaw(t *testing.T) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"verdict": "fail", "summary": "存在阻塞问题",
		"issues": []map[string]any{{
			"id": "B-1", "severity": "blocker", "file": "a.go", "line": 3, "ac": "AC-1",
			"title": "违反 AC-1", "detail": "行为不符", "suggestion": "修复并断言",
		}},
	})
	if err != nil {
		t.Fatalf("编码 blocker fail 审阅原文: %v", err)
	}
	return raw
}

// p4dWriteNoneReworkRunner 在 p4cCommitRunner 基础上让 WP-1 的 rework 步骤只返回 WriteNone（不写代码、
// 不消耗轮次；Engine 将其判定为 RetryableRework=true）；其他步骤仍真实写文件+git commit。
func p4dWriteNoneReworkRunner(hits, reworkCalls *atomic.Int64) engine.Runner {
	base := p4cCommitRunner(hits)
	return engine.RunnerFunc(func(ctx context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		if spec.WorkPackageID == "WP-1" && spec.Kind == engine.StepKindRework {
			if reworkCalls != nil {
				reworkCalls.Add(1)
			}
			if hits != nil {
				hits.Add(1)
			}
			return engine.StepResult{
				SessionID: "sess-rework-write-none", Final: "打回未写代码", ExitCode: 0, Delivered: true, WriteState: engine.WriteNone,
			}, nil
		}
		return base.Run(ctx, spec, emit)
	})
}

// p4dWaitRetryable 等待 WP-1 进入「未消耗且无在飞打回」的可重试态，返回该时刻的工作包快照。
func p4dWaitRetryable(t *testing.T, f *fixture, pkgID string, timeout time.Duration) engine.PackageState {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last engine.PackageState
	found := false
	for time.Now().Before(deadline) {
		if run, ok := f.eng.Projection().Runs[f.runID]; ok {
			if pkg := run.Packages[pkgID]; pkg != nil {
				last, found = *pkg, true
				if pkg.RetryableRework && pkg.PendingRework == nil {
					return *pkg
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !found {
		t.Fatalf("等待 %s 进入可重试态超时：run 中没有该工作包", pkgID)
	}
	t.Fatalf("等待 %s 进入可重试态超时（当前 status=%q retryable=%v pending=%v reason=%q）",
		pkgID, last.Status, last.RetryableRework, last.PendingRework, last.Reason)
	return engine.PackageState{}
}

// p4dReworkStepIDs 返回某包在 run 中所有 rework 类型步骤 ID 集合。
func p4dReworkStepIDs(ep engine.Projection, runID, pkgID string) map[string]struct{} {
	out := map[string]struct{}{}
	run, ok := ep.Runs[runID]
	if !ok {
		return out
	}
	for id, step := range run.Steps {
		if step != nil && step.Kind == engine.StepKindRework && step.WorkPackageID == pkgID {
			out[id] = struct{}{}
		}
	}
	return out
}

// p4dWaitReworkStepCount 等待某包 rework 类型步骤数达到 want（每派一次新打回新增一个步骤 ID）。
func p4dWaitReworkStepCount(t *testing.T, f *fixture, pkgID string, want int) map[string]struct{} {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last map[string]struct{}
	for time.Now().Before(deadline) {
		last = p4dReworkStepIDs(f.eng.Projection(), f.runID, pkgID)
		if len(last) >= want {
			return last
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待 %s 的 rework 步骤数达到 %d 超时：当前 %v", pkgID, want, last)
	return nil
}

// p4dReviewCardForTest 在 M3View 中查找带 retry 动作的 review 卡（真实 Engine 可能同时投影其它卡）。
func p4dReviewCardForTest(t *testing.T, v ui.M3View) (ui.CardView, ui.CardButton) {
	t.Helper()
	for _, card := range v.Cards {
		if card.Kind != ui.CardKindReview {
			continue
		}
		for _, btn := range card.Actions {
			if btn.Action == "retry" {
				return card, btn
			}
		}
	}
	t.Fatalf("M3Controller.View 缺少带 retry 动作的 review 卡（当前卡片 ID=%v）", m3P4cViewIDsForTest(v))
	return ui.CardView{}, ui.CardButton{}
}

// TestBackendP4dReworkRetryThroughRealEngine 是 P4d-1 的真实全链路集成（无 fake sink/无 fake state）：
// 真实 store + 真实 Git 仓库/worktree + 脚本 Runner（初写者真实 commit，rework 返回 WriteNone）+ 真实
// Engine + 真实 Backend(M3CardsProvider/CardCommandSink) + 真实 M3Controller。
//
// 流程：work=manual 的 WP-1 初写者完成 → 提交真实 blocker fail 审阅 → Engine 自动派 rework#1（WriteNone
// 不消耗额度）→ pkg.RetryableRework=true/PendingRework=nil → review 卡给出唯一 enabled retry
// （rework.retry，非危险）→ 直接经 Backend 发送 UI 精确 2 键 payload 两次（同 ID：第一次 Accepted+
// Status=rework-dispatched，坏 feed 时带 Warnings；第二次 Duplicate=true 不重复派步）→ 刷新后 retry 仍
// enabled 且无本地伪造 → M3Controller.CardAction("retry") 直接同步经 Backend 发送（不建确认/不清草稿/
// 不异步）→ Engine 再派新 rework 步骤（新 StepID）→ 刷新后仍是真实 Engine 状态、不本地改卡。
func TestBackendP4dReworkRetryThroughRealEngine(t *testing.T) {
	hits := &atomic.Int64{}
	reworkCalls := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, p4dWriteNoneReworkRunner(hits, reworkCalls))
	f.missionRef = "" // 默认规范 MissionRef：真实创建 mission 分支/工作树
	wtPath := filepath.Join(f.repo, ".coagents", "worktrees", f.runID, "coder.c1")
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		t.Fatalf("创建写者 worktree 父目录: %v", err)
	}
	if err := gitTry(f.repo, "worktree", "add", "-b", "coagents/"+f.runID+"/coder.c1", wtPath, "HEAD"); err != nil {
		t.Fatalf("创建写者 worktree: %v", err)
	}
	bindings := testBindings(f.repo)
	for i := range bindings {
		if bindings[i].Member == "coder.c1" {
			bindings[i].Cwd = wtPath
		}
	}
	f.startSession(f.sessionID, f.runID, testRules(), bindings)

	// 1) 初写者真实提交候选 → PkgAwaitingReview。
	if got := f.submitPackage("WP-1", "coder.c1", "src/a.txt", "p4d-real-submit-pkg"); got == "" {
		t.Fatal("前置：提交 WP-1 未返回步骤 ID")
	}
	p4cWaitPkg(t, f, "WP-1", engine.PkgAwaitingReview)
	cand := p4cGitOut(t, wtPath, "rev-parse", "HEAD")

	// 2) 真实 blocker fail 审阅 → 自动派 rework#1 → Runner 返回 WriteNone → RetryableRework=true。
	reviewPayload, err := json.Marshal(engine.ReviewSubmitPayload{
		RunID: f.runID, PackageID: "WP-1", ReviewerMember: agent.MemberID("reviewer.r1"),
		ReviewRaw: p4dBlockerReviewRaw(t), CommitSHA: cand,
	})
	if err != nil {
		t.Fatalf("编码 ReviewSubmitPayload: %v", err)
	}
	if res, err := f.eng.Submit(engine.Command{
		ID: "p4d-real-blocker-review", RunID: f.runID, Kind: engine.CmdSubmitReview, Payload: reviewPayload,
	}); err != nil || !res.Accepted {
		t.Fatalf("真实提交 blocker fail 审阅失败：res=%+v err=%v", res, err)
	}
	// 等 rework#1 被 Runner 跑完（WriteNone）并进入可重试态；此时恰好 1 个 rework 步骤、0 轮消耗。
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if reworkCalls.Load() >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if reworkCalls.Load() != 1 {
		t.Fatalf("前置：应恰好执行 1 次 WriteNone rework，实际 %d", reworkCalls.Load())
	}
	pkg := p4dWaitRetryable(t, f, "WP-1", 30*time.Second)
	if !pkg.RetryableRework || pkg.PendingRework != nil || pkg.ReworkRounds != 0 || pkg.ReviewPassed {
		t.Fatalf("blocker fail + WriteNone 后应 RetryableRework=true/PendingRework=nil/ReworkRounds=0/ReviewPassed=false：%+v", pkg)
	}
	stepsBefore := p4dWaitReworkStepCount(t, f, "WP-1", 1)
	if len(stepsBefore) != 1 {
		t.Fatalf("前置：可重试态应恰有 1 个 rework 步骤：%v", stepsBefore)
	}

	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef(""))
	ctx := context.Background()
	cardsBefore, err := b.M3Cards(f.sessionID)
	if err != nil {
		t.Fatalf("M3Cards(%s): %v", f.sessionID, err)
	}
	var reviewCard *ui.CardView
	for i := range cardsBefore {
		if cardsBefore[i].Kind == ui.CardKindReview {
			reviewCard = &cardsBefore[i]
			break
		}
	}
	if reviewCard == nil {
		t.Fatalf("真实 Engine 在可重试态应投影 review 卡：%+v", cardsBefore)
	}
	if reviewCard.RunID != f.runID || reviewCard.PackageID != "WP-1" || reviewCard.SessionID != f.sessionID {
		t.Fatalf("review 卡绑定应为 RunID/PackageID/SessionID：%+v", *reviewCard)
	}
	if len(reviewCard.Actions) != 1 {
		t.Fatalf("P4d-1 review 卡应恰有唯一动作（retry）：%+v", reviewCard.Actions)
	}
	retryBtn := reviewCard.Actions[0]
	if retryBtn.Action != "retry" || retryBtn.Label != "重试打回" || retryBtn.CommandKind != "rework.retry" ||
		!retryBtn.Enabled || retryBtn.Dangerous {
		t.Fatalf("可重试态 review 卡应给出 enabled/非危险 retry 动作：%+v", retryBtn)
	}

	// 3) 直发（UI 精确 payload/ID）：坏 feed 时业务仍 Accepted=true + Warnings；Warnings 进 lastWarning。
	feedPath := filepath.Join(f.st.RunDir(f.runID), "feed.jsonl")
	if err := os.Remove(feedPath); err != nil && !os.IsNotExist(err) {
		t.Fatalf("移除 feed.jsonl: %v", err)
	}
	if err := os.Mkdir(feedPath, 0o700); err != nil {
		t.Fatalf("以目录占用 feed.jsonl 注入写入失败: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(feedPath)
		_ = os.WriteFile(feedPath, nil, 0o600)
	})
	directCmd := ui.CardCommand{
		ID: "wb-card-rework.retry-p4d-real-direct", SessionID: f.sessionID, RunID: f.runID, Kind: "rework.retry",
		Payload: p4dRetryPayload(t, f.runID, "WP-1"),
	}
	res, err := b.SubmitCardCommand(ctx, directCmd)
	if err != nil {
		t.Fatalf("坏 feed 不应把已派发的 rework.retry 改报错误：%v", err)
	}
	if !res.Accepted || res.Duplicate || res.CommandID != directCmd.ID || res.Status != "rework-dispatched" {
		t.Fatalf("rework.retry 直发应 Accepted=true/Status=rework-dispatched 并保留 CommandID/回执：%+v", res)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "业务操作已生效，但群聊消息未落盘") {
		t.Fatalf("坏 feed 时 rework.retry 应返回真实 Warnings（业务已生效/消息未落盘）：%+v", res.Warnings)
	}
	notice := b.Projection().Notice
	if notice == "" || !strings.Contains(notice, res.Warnings[0]) {
		t.Fatalf("rework.retry 的 Warnings 应记录到 lastWarning 并经 Projection.Notice 展示：notice=%q warnings=%q", notice, res.Warnings)
	}
	// 返回的 Warnings 必须是独立副本：调用方篡改不影响 lastWarning。
	recorded := notice
	res.Warnings[0] = "调用方篡改"
	if got := b.Projection().Notice; got != recorded {
		t.Fatalf("修改返回的 Warnings 不得污染 lastWarning：got=%q want=%q", got, recorded)
	}
	// 恢复可读 feed（再丢弃旧历史消息不影响本测试的告警/直发断言）。
	if err := os.RemoveAll(feedPath); err != nil {
		t.Fatalf("恢复 feed（移除占用目录）: %v", err)
	}
	if err := os.WriteFile(feedPath, nil, 0o600); err != nil {
		t.Fatalf("恢复可读 feed 文件: %v", err)
	}
	// 同 ID 同 payload 重放：Engine ledger 返回 Duplicate=true，不重复派 rework。
	res2, err := b.SubmitCardCommand(ctx, directCmd)
	if err != nil {
		t.Fatalf("同 ID 同 payload 的 rework.retry 重放不应报错：%v", err)
	}
	if !res2.Duplicate || !res2.Accepted || res2.CommandID != directCmd.ID || res2.Status != "rework-dispatched" {
		t.Fatalf("同 ID 重放应返回 Duplicate=true/Accepted=true/同 Status：%+v", res2)
	}
	// 等 rework#2 被 Runner 跑完并回到可重试态：直发+重放总共只新增 1 个步骤（2 个 rework 步骤）。
	if got := p4dWaitRetryable(t, f, "WP-1", 30*time.Second); !got.RetryableRework || got.PendingRework != nil {
		t.Fatalf("直发 retry 后应再次回到可重试态：%+v", got)
	}
	if got := reworkCalls.Load(); got != 2 {
		t.Fatalf("直发 + Duplicate 重放应只执行 2 次 rework（重放不重复派步），实际 %d", got)
	}
	stepsAfterDirect := p4dWaitReworkStepCount(t, f, "WP-1", 2)
	if len(stepsAfterDirect) != 2 {
		t.Fatalf("直发一次应新增恰好 1 个 rework 步骤：%v", stepsAfterDirect)
	}

	// 4) 真实 M3Controller 链路：View 读取最新 review 卡（retry 仍 enabled）→ CardAction("retry") 直接
	//    同步经 Backend 发送 → Engine 派新 rework 步骤（第三个 rework StepID）。
	m3 := ui.NewM3Controller(b)
	if err := m3.SelectSession(f.sessionID); err != nil {
		t.Fatalf("M3Controller.SelectSession(%s): %v", f.sessionID, err)
	}
	mv := m3.View()
	if mv.CardConfirm != nil || mv.CardSubmitting != nil {
		t.Fatalf("前置：M3 View 不应有残留确认/提交态：confirm=%+v submitting=%+v", mv.CardConfirm, mv.CardSubmitting)
	}
	card, btn := p4dReviewCardForTest(t, mv)
	if card.ID != reviewCard.ID || !btn.Enabled || btn.Dangerous || btn.CommandKind != "rework.retry" {
		t.Fatalf("刷新后的真实 review 卡 retry 动作应仍 enabled/非危险：card=%+v btn=%+v", card, btn)
	}
	// 注意：此前坏 feed 直发的 Warnings 被同 ID 重放（Duplicate）原样带出，lastWarning 仍是那条告警；
	// 下一次成功且无告警的命令（下面的 controller retry）才会把它清空。
	m3.CardAction(card.ID, "retry")
	v := m3.View()
	if v.CardConfirm != nil || v.CardSubmitting != nil {
		t.Fatalf("M3 CardAction(retry) 应同步直发，不建确认/不进入提交态：confirm=%+v submitting=%+v", v.CardConfirm, v.CardSubmitting)
	}
	if v.Notice != "" {
		t.Fatalf("M3 CardAction(retry) 经真实 Backend/Engine 成功后应清 Notice：%q", v.Notice)
	}
	if got := p4dWaitRetryable(t, f, "WP-1", 30*time.Second); !got.RetryableRework || got.PendingRework != nil || got.ReworkRounds != 0 {
		t.Fatalf("Controller retry 后应再次回到可重试态且不消耗轮次：%+v", got)
	}
	if got := reworkCalls.Load(); got != 3 {
		t.Fatalf("Controller retry 应恰好新增 1 次 rework（总计 3），实际 %d", got)
	}
	stepsAfterM3 := p4dWaitReworkStepCount(t, f, "WP-1", 3)
	if len(stepsAfterM3) != 3 {
		t.Fatalf("Controller retry 应新增恰好 1 个 rework 步骤：%v", stepsAfterM3)
	}
	added := 0
	for id := range stepsAfterM3 {
		if _, old := stepsAfterDirect[id]; !old {
			added++
		}
	}
	if added != 1 {
		t.Fatalf("Controller retry 应派发一个新 StepID（旧步骤保留）：added=%d all=%v", added, stepsAfterM3)
	}
	// 5) 刷新后的卡仍来自真实 provider（不本地改卡）：M3 View 的卡与 Backend.M3Cards 完全一致；retry 又
	//    enabled；ReviewPassed 仍为 false（没有伪造通过/发布）。
	afterCards, err := b.M3Cards(f.sessionID)
	if err != nil {
		t.Fatalf("刷新 M3Cards(%s): %v", f.sessionID, err)
	}
	mv2 := m3.View()
	if !reflect.DeepEqual(mv2.Cards, afterCards) {
		t.Fatalf("M3 View 的卡应来自最新 provider（无本地改卡/缓存）：view=%+v provider=%+v", mv2.Cards, afterCards)
	}
	card2, btn2 := p4dReviewCardForTest(t, mv2)
	if card2.ID != card.ID || !btn2.Enabled || btn2.Dangerous || btn2.CommandKind != "rework.retry" {
		t.Fatalf("WriteNone 后真实 Engine 刷新应再次给出 enabled retry：card=%+v btn=%+v", card2, btn2)
	}
	if card2.Review == nil || card2.Review.ReviewPassed {
		t.Fatalf("retry 不应本地伪造审查通过：%+v", card2.Review)
	}
	if got := p4dWaitRetryable(t, f, "WP-1", 30*time.Second); got.ReworkRounds != 0 || got.Status == engine.PkgPublished || got.ReviewPassed {
		t.Fatalf("WriteNone retry 不应消耗轮次/发布/通过：%+v", got)
	}
	if reworkCalls.Load() != 3 || hits.Load() == 0 {
		t.Fatalf("最终 Runner 计数异常：rework=%d hits=%d", reworkCalls.Load(), hits.Load())
	}
}

// p4d2ManualReworkPayload 用 engine.ManualReworkPayload 的真实字段/JSON tag 构造 manual.rework 客户端
// 6 键 payload（runId/packageId/candidateSha/confirmed/reason/actor），保证与 Engine 解码契约一致。
func p4d2ManualReworkPayload(t *testing.T, runID, packageID, candidate string, confirmed bool, reason, actor string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(engine.ManualReworkPayload{
		RunID: runID, PackageID: packageID, CandidateSHA: candidate, Confirmed: confirmed, Reason: reason, Actor: actor,
	})
	if err != nil {
		t.Fatalf("编码 manual.rework payload: %v", err)
	}
	return raw
}

// TestBackendSubmitCardCommandManualReworkReachesEngineAndPreservesRejections 用真实 Engine+store+脚本 Runner
// 验证 P4d-2 workbench 白名单/透传：
//   - manual.rework 不再被 ErrCommandNotWired 拦截，而是把 ID/SessionID/RunID/Kind/Payload 原样送入 Engine
//     的 cmdManualRework；Confirmed/Reason/Actor/candidateSha/packageId/runId 的缺省/错配由 Engine 给出真实
//     Status/Reason/错误类型（rejected + ErrBadCommand/ErrCandidateMismatch/ErrNotFound），透传而非 workbench
//     假装未接线或伪造成功；
//   - 错 RunID/未知包/未知 run 不走 active 回退；payload.runId 非空必须等于权威 Command.RunID；
//   - 状态不在 passed/awaiting-acceptance/needs-human 的包（本夹具为普通初写后的 awaiting-review）由 Engine
//     真实状态闸门拒绝（证明 packageId/candidateSha 确已透传、不是 workbench 预判）；
//   - 同 ID 的 malformed payload 重放不换 ID、不缓存假成功（manual.rework 属危险动作，不走 cached-failure 重试）；
//   - 以上拒绝零副作用：Engine 投影/Runner 调用次数不变；旧 Submit 白名单不扩（manual.rework 仍拒）。
func TestBackendSubmitCardCommandManualReworkReachesEngineAndPreservesRejections(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, scriptedRunner(hits))
	f.start()
	stepID := f.submitPackage("WP-1", "coder.c1", "src/a.txt", "cmd-submit-wp-p4d2-forward")
	p2WaitStep(t, f, f.runID, stepID, engine.StepDone)
	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef("refs/heads/main"))
	ctx := context.Background()
	epBefore := f.eng.Projection()
	hitsBefore := hits.Load()
	runBefore := f.eng.Projection().Runs[f.runID]
	pkgBefore := runBefore.Packages["WP-1"]

	newCmd := func(id, runID, kind string, payload json.RawMessage) ui.CardCommand {
		return ui.CardCommand{ID: id, SessionID: f.sessionID, RunID: runID, Kind: kind, Payload: payload}
	}
	type rejectCase struct {
		label      string
		cmd        ui.CardCommand
		wantErr    error
		wantStatus string
		wantReason []string
	}
	const reason = "  人工打回：修复真实 Engine 拒绝测试原因原文  "
	cases := []rejectCase{
		// 字段级真实拒绝（Engine 解码/校验）：每项都由 Engine 的真实 Status/Reason 表达。
		{"confirmed false", newCmd("wb-card-manual.rework-bad-noconfirm", f.runID, "manual.rework",
			p4d2ManualReworkPayload(t, f.runID, "WP-1", "cand-x", false, reason, "local-user")),
			engine.ErrBadCommand, "rejected", []string{"必须显式 Confirmed=true"}},
		{"blank reason", newCmd("wb-card-manual.rework-bad-noreason", f.runID, "manual.rework",
			p4d2ManualReworkPayload(t, f.runID, "WP-1", "cand-x", true, "   \t ", "local-user")),
			engine.ErrBadCommand, "rejected", []string{"必须提供非空 Reason"}},
		{"blank actor", newCmd("wb-card-manual.rework-bad-noactor", f.runID, "manual.rework",
			p4d2ManualReworkPayload(t, f.runID, "WP-1", "cand-x", true, reason, "   ")),
			engine.ErrBadCommand, "rejected", []string{"必须提供非空 Actor"}},
		{"blank candidate", newCmd("wb-card-manual.rework-bad-nocand", f.runID, "manual.rework",
			p4d2ManualReworkPayload(t, f.runID, "WP-1", "   ", true, reason, "local-user")),
			engine.ErrCandidateMismatch, "rejected", []string{"必须提供非空 candidateSha"}},
		{"blank package id", newCmd("wb-card-manual.rework-bad-emptypkg", f.runID, "manual.rework",
			p4d2ManualReworkPayload(t, f.runID, "   ", "cand-x", true, reason, "local-user")),
			engine.ErrBadCommand, "rejected", []string{"必须携带非空 packageId"}},
		// 未知包/未知 run：透传到 Engine 按 Command.RunID 精确查找，不得回退 active run。
		{"unknown package forwarded", newCmd("wb-card-manual.rework-forward-unknownpkg", f.runID, "manual.rework",
			p4d2ManualReworkPayload(t, f.runID, "WP-NO-SUCH", "cand-x", true, reason, "local-user")),
			engine.ErrNotFound, "rejected", []string{"找不到 run " + f.runID + " 的工作包 WP-NO-SUCH"}},
		{"unknown command run id", newCmd("wb-card-manual.rework-forward-unknownrun", "run-no-such", "manual.rework",
			p4d2ManualReworkPayload(t, "run-no-such", "WP-1", "cand-x", true, reason, "local-user")),
			engine.ErrNotFound, "rejected", []string{"找不到 run run-no-such"}},
		// payload.runId 非空必须等于权威 Command.RunID（Command.RunID 透传/严格绑定）。
		{"payload runId mismatch", newCmd("wb-card-manual.rework-forward-runmismatch", f.runID, "manual.rework",
			p4d2ManualReworkPayload(t, "run-other", "WP-1", "cand-x", true, reason, "local-user")),
			engine.ErrCandidateMismatch, "rejected", []string{"不一致"}},
		// 状态闸门真实拒绝（此夹具普通初写后为 awaiting-review，不在 passed/awaiting-acceptance/needs-human）。
		// 证明 packageId/candidateSha 确实透传到 handler 的包/状态校验，而不是 workbench 的未接线预判。
		{"well-formed rejected by real package state", newCmd("wb-card-manual.rework-forward-state", f.runID, "manual.rework",
			p4d2ManualReworkPayload(t, f.runID, "WP-1", "cand-x", true, reason, "local-user")),
			engine.ErrBadCommand, "rejected", []string{"不可人工打回", "passed/awaiting-acceptance/needs-human"}},
	}
	for _, tc := range cases {
		res, err := b.SubmitCardCommand(ctx, tc.cmd)
		if err == nil {
			t.Fatalf("%s: Engine 应拒绝（字段/绑定/状态不符），实际成功：res=%+v", tc.label, res)
		}
		if errors.Is(err, workbench.ErrCommandNotWired) {
			t.Fatalf("%s: manual.rework 已接线，绝不能返回 ErrCommandNotWired：%v", tc.label, err)
		}
		if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s: 错误应包装 Engine 真实错误 %v：%v", tc.label, tc.wantErr, err)
		}
		if res.Accepted || res.Duplicate {
			t.Fatalf("%s: 失败不得被报告为 Accepted/Duplicate：%+v", tc.label, res)
		}
		if res.CommandID != tc.cmd.ID {
			t.Fatalf("%s: 回执应保留调用方 CommandID（ID 透传）：got=%q want=%q", tc.label, res.CommandID, tc.cmd.ID)
		}
		if tc.wantStatus != "" && res.Status != tc.wantStatus {
			t.Fatalf("%s: 应保留 Engine 真实 Status=%q：%+v", tc.label, tc.wantStatus, res)
		}
		for _, part := range tc.wantReason {
			if !strings.Contains(res.Reason, part) {
				t.Fatalf("%s: Reason 应含 Engine 真实原因 %q：%q", tc.label, part, res.Reason)
			}
		}
		if strings.Contains(res.Reason, "尚未接线") || strings.Contains(err.Error(), "尚未接线") {
			t.Fatalf("%s: 失败不应是 workbench 未接线文案：res=%+v err=%v", tc.label, res, err)
		}
		if len(res.Warnings) != 0 {
			t.Fatalf("%s: 失败结果不应带告警：%+v", tc.label, res.Warnings)
		}
	}
	if epAfter := f.eng.Projection(); !reflect.DeepEqual(epBefore, epAfter) {
		t.Fatalf("这些早期拒绝不得改变 Engine 状态：before=%+v after=%+v", epBefore, epAfter)
	}
	if hits.Load() != hitsBefore {
		t.Fatalf("失败命令不得调用 Runner：before=%d after=%d", hitsBefore, hits.Load())
	}
	if pkgAfter := f.eng.Projection().Runs[f.runID].Packages["WP-1"]; !reflect.DeepEqual(pkgBefore, pkgAfter) {
		t.Fatalf("被拒 manual.rework 不得改工作包（含 PendingManualRework/状态/候选）：before=%+v after=%+v", pkgBefore, pkgAfter)
	}

	// manual.rework 属危险动作，固定只以调用方 actionID 提交一次，不走 submitEngineCommand 的「缓存失败换
	// attempt ID 重试」：同 ID 的 malformed payload 重放两次都返回 Engine 真实 ErrBadCommand（不产生
	// Duplicate 假成功、不换 ID 二次执行；malformed decode 时 Engine 回执 Status/Reason 可为空，仍用调用方 ID）。
	probe := ui.CardCommand{
		ID: "wb-card-bad-payload-probe-manual.rework", SessionID: f.sessionID, RunID: f.runID,
		Kind: "manual.rework", Payload: json.RawMessage(`{"packageId":`),
	}
	for attempt := 1; attempt <= 2; attempt++ {
		res, err := b.SubmitCardCommand(ctx, probe)
		if err == nil || !errors.Is(err, engine.ErrBadCommand) {
			t.Fatalf("manual.rework malformed payload 第 %d 次应返回包装 ErrBadCommand（不缓存、不换 ID 重试）：res=%+v err=%v", attempt, res, err)
		}
		if res.Accepted || res.Duplicate || res.CommandID != probe.ID || len(res.Warnings) != 0 {
			t.Fatalf("manual.rework malformed payload 第 %d 次不得伪装接受/重放成功：%+v", attempt, res)
		}
	}
	// 已取消 ctx：白名单 Kind + 非空 ID 也不得提交（错误必须保留 context.Canceled，零副作用）。
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled := newCmd("wb-card-manual.rework-canceledctx", f.runID, "manual.rework",
		p4d2ManualReworkPayload(t, f.runID, "WP-1", "cand-x", true, reason, "local-user"))
	if res, err := b.SubmitCardCommand(canceledCtx, canceled); err == nil || !errors.Is(err, context.Canceled) ||
		res.Accepted || res.Duplicate || res.CommandID != canceled.ID || len(res.Warnings) != 0 {
		t.Fatalf("已取消 ctx 的 manual.rework 必须返回包装 context.Canceled、零接受：res=%+v err=%v", res, err)
	}
	if epAfter := f.eng.Projection(); !reflect.DeepEqual(epBefore, epAfter) || hits.Load() != hitsBefore {
		t.Fatalf("malformed/ctx 取消的 manual.rework 不得改变 Engine 或调 Runner：hits=%d", hits.Load())
	}
	// 旧 Submit 白名单不因 P4d-2 扩张：manual.rework 在旧路径仍被拒。
	if err := b.Submit(ui.Command{Kind: "manual.rework", SessionID: f.sessionID, Text: "旧路径仍不接线"}); !errors.Is(err, workbench.ErrCommandNotWired) {
		t.Fatalf("旧 Submit(manual.rework) 仍应返回 ErrCommandNotWired，实际 %v", err)
	}
}

// p4d2CommitRunner 为每个步骤在成员 worktree 写 owns 文件并真实 git commit：内容按调用递增，保证初始写者与
// 后续 StepKindResume 都能产生真实的提交 HEAD。StepKindResume 启动后先等待 resumeGate（测试在断言真实在飞
// 状态、Duplicate 与坏 feed 告警之后再释放），让续改步骤保持 running 以便核验 PendingManualRework。
func p4d2CommitRunner(hits *atomic.Int64, resumeGate <-chan struct{}) engine.Runner {
	var commits atomic.Int64
	return engine.RunnerFunc(func(ctx context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		if hits != nil {
			hits.Add(1)
		}
		if spec.Kind == engine.StepKindResume {
			select {
			case <-resumeGate:
			case <-ctx.Done():
				err := ctx.Err()
				return engine.StepResult{Err: err, WriteState: engine.WriteUnknown}, err
			}
		}
		if len(spec.Owns) == 0 {
			err := errors.New("p4d2 runner: step owns 为空")
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		root := spec.Worktree
		if root == "" {
			root = spec.Cwd
		}
		rel := strings.TrimPrefix(spec.Owns[0], "./")
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		content := fmt.Sprintf("p4d2 candidate #%d for %s\n", commits.Add(1), spec.WorkPackageID)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		if err := gitTry(root, "add", rel); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		if err := gitTry(root, "commit", "-m", "p4d2 candidate "+spec.WorkPackageID); err != nil {
			return engine.StepResult{Err: err, ExitCode: 1, WriteState: engine.WriteUnknown}, err
		}
		sid := spec.BackendSessionID
		if sid == "" {
			sid = "sess-" + string(spec.MemberID)
		}
		emit(engine.StepEvent{Kind: engine.EvDelivered, Delivered: true, SessionID: sid, Cwd: root})
		return engine.StepResult{SessionID: sid, Final: "done " + spec.WorkPackageID, ExitCode: 0, Delivered: true, WriteState: engine.WriteWritten}, nil
	})
}

// TestBackendManualReworkAcceptedWaitingOrDispatchedThroughRealEngine 是 P4d-2 workbench 的真实 Engine 受理链路：
// 真实 store/git/脚本 Runner + 真实 Engine + 真实 Backend + 真实 M3Controller（无 fake sink/无 fake 状态）。
//
// 流程：work=manual 的 2 分片包只提交 1 个真实 pass 分片（gate 未收齐但候选已钉住、PkgReviewing）→ 真实
// approval 卡经 M3Controller approve 一次真实 manual.approve → PkgAwaitingAcceptance（ManualOnly pending）→
// 刷新后的 merge 卡必须同时给出 enabled merge 与 enabled rework（P4d-2 多动作共存）→ 注入真实坏 feed
// （以目录占用 feed.jsonl）后经 Backend.SubmitCardCommand 发送与 UI 同构的 6 键 manual.rework → 真实 Engine
// 受理（waiting-stop-evidence 或 rework-dispatched，绝不 ErrCommandNotWired），业务已生效但 feed 失败只作
// Warnings 并记录到 lastWarning→Projection.Notice（独立副本）→ 同 ID 重放得 Duplicate 且不新增续改步骤 →
// 释放被闸门挡住的 StepKindResume：真实提交新 HEAD，完成后 PkgAwaitingReview、ReworkRounds 仍 0、CodeVersion+1、
// 旧候选/待验收绑定清空、PendingManualRework 清空且全程恰好 1 个 StepKindResume；旧 Submit 仍拒 manual.rework。
func TestBackendManualReworkAcceptedWaitingOrDispatchedThroughRealEngine(t *testing.T) {
	hits := &atomic.Int64{}
	resumeGate := make(chan struct{})
	var resumeReleased atomic.Bool
	releaseResume := func() {
		if resumeReleased.CompareAndSwap(false, true) {
			close(resumeGate)
		}
	}
	t.Cleanup(releaseResume)
	f := newFixtureWithRunner(t, hits, p4d2CommitRunner(hits, resumeGate))
	f.missionRef = "" // 走 Engine 默认规范 MissionRef：真实创建 mission 分支与工作树
	// 预建写者 worktree（真实产品由 driverboot/工作树管理提供），并把 coder.c1 的绑定 Cwd 指向它。
	wtPath := filepath.Join(f.repo, ".coagents", "worktrees", f.runID, "coder.c1")
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		t.Fatalf("创建写者 worktree 父目录: %v", err)
	}
	if err := gitTry(f.repo, "worktree", "add", "-b", "coagents/"+f.runID+"/coder.c1", wtPath, "HEAD"); err != nil {
		t.Fatalf("创建写者 worktree: %v", err)
	}
	bindings := testBindings(f.repo)
	for i := range bindings {
		if bindings[i].Member == "coder.c1" {
			bindings[i].Cwd = wtPath
		}
	}
	f.startSession(f.sessionID, f.runID, testRules(), bindings)

	// 提交 1 个 work=manual 包 + 2 个必审只读分片；Runner 在写者 worktree 真实提交候选。
	shardSpecs := []engine.ReviewShardSpec{
		{ShardID: "WP-1-sh-1", Member: agent.MemberID("reviewer.r1"), RequiredAC: []string{"AC-1"}, Sandbox: agent.SandboxPolicy("read-only")},
		{ShardID: "WP-1-sh-2", Member: agent.MemberID("reviewer.r1"), RequiredAC: []string{"AC-1"}, Sandbox: agent.SandboxPolicy("read-only")},
	}
	pkgs := []agent.WorkPackage{{
		ID: "WP-1", Goal: "实现 WP-1", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1",
	}}
	submitPkgs, err := json.Marshal(engine.SubmitPackagesPayload{
		RunID: f.runID, Packages: pkgs, ReviewShards: map[string][]engine.ReviewShardSpec{"WP-1": shardSpecs},
	})
	if err != nil {
		t.Fatalf("编码 SubmitPackagesPayload: %v", err)
	}
	if subRes, err := f.eng.Submit(engine.Command{
		ID: "p4d2-real-submit-packages", RunID: f.runID, Kind: engine.CmdSubmitPackages, Payload: submitPkgs,
	}); err != nil || !subRes.Accepted {
		t.Fatalf("真实提交 work=manual 工作包/审阅分片失败：res=%+v err=%v", subRes, err)
	}
	p4cWaitPkg(t, f, "WP-1", engine.PkgAwaitingReview)

	runBeforeReview := f.eng.Projection().Runs[f.runID]
	missionRef := runBeforeReview.MissionRef
	if missionRef == "" {
		t.Fatalf("规范 mission 应已创建：%+v", runBeforeReview)
	}
	missionHead := p4cGitOut(t, f.repo, "rev-parse", missionRef)
	cand := p4cGitOut(t, wtPath, "rev-parse", "HEAD")
	base := p4cGitOut(t, f.repo, "merge-base", missionHead, cand)
	rulesDigest := f.eng.Projection().Sessions[f.sessionID].RulesDigest
	if rulesDigest == "" || base == "" || base == cand {
		t.Fatalf("前置：候选/规则/审计基点不完整：cand=%q base=%q rules=%q", cand, base, rulesDigest)
	}
	passRaw := json.RawMessage(`{"verdict":"pass","summary":"通过","issues":[]}`)
	meta := engine.ShardMeta{
		RunID: f.runID, Member: agent.MemberID("reviewer.r1"),
		Artifact: engine.OID(cand), Base: engine.OID(base), RuleDigest: rulesDigest,
		RequiredAC: []string{"AC-1"},
		Covered: []engine.Coverage{{
			AC: "AC-1", SourceRef: "src/a.txt:1-1", SpanDigest: "sha256:test-span-AC-1", Complete: true,
		}},
		RequiredFiles: []string{"src/a.txt"}, OwnedExact: []string{"src/a.txt"},
		Dependencies: []agent.DomainKey{}, RequiredDomains: []agent.DomainKey{},
		Toolchain: "go1.27.3", Source: "review",
	}
	shardPayload, err := json.Marshal(engine.ReviewSubmitPayload{
		RunID: f.runID, PackageID: "WP-1", ReviewerMember: agent.MemberID("reviewer.r1"),
		ReviewRaw: passRaw, CommitSHA: cand, ShardID: "WP-1-sh-1", ShardMeta: meta,
	})
	if err != nil {
		t.Fatalf("编码 ReviewSubmitPayload: %v", err)
	}
	// 只提交 2 个必需分片中的 1 个：真实 gate 未收齐（不 pass），但候选被 gated 提交真实核验并钉住。
	if subRes, err := f.eng.Submit(engine.Command{
		ID: "p4d2-real-shard-1", RunID: f.runID, Kind: engine.CmdSubmitReview, Payload: shardPayload,
	}); err != nil || !subRes.Accepted {
		t.Fatalf("真实提交首个审阅分片失败：res=%+v err=%v", subRes, err)
	}
	p4cWaitPkg(t, f, "WP-1", engine.PkgReviewing)

	b := p2Backend(t, f, workbench.WithGlobalDir(t.TempDir()), workbench.WithWorkspaces(f.repo), workbench.WithMissionRef(""))
	c := ui.NewM3Controller(b)
	if err := c.SelectSession(f.sessionID); err != nil {
		t.Fatalf("M3Controller.SelectSession(%s): %v", f.sessionID, err)
	}
	// 真实 M3Controller 路径完成一次 manual.approve，得到 PkgAwaitingAcceptance/ManualOnly pending。
	approvalCard := p4cCardByKindForTest(t, c.View(), ui.CardKindApproval)
	c.CardAction(approvalCard.ID, "approve")
	c.SetConfirmReason("真实集成：人工复核放行")
	c.SetReviewedDiff(true)
	if !c.ConfirmCardAction(approvalCard.ID, "approve") {
		t.Fatalf("合法 approve 应经真实 Backend/Engine 成功：notice=%q", c.View().Notice)
	}
	approved := p4cWaitPkg(t, f, "WP-1", engine.PkgAwaitingAcceptance)
	if approved.Status != engine.PkgAwaitingAcceptance || !approved.PendingManualOnly || approved.ReviewPassed ||
		approved.PendingDigest == "" || approved.PendingCandidateSHA != cand || approved.ReviewCandidateSHA != cand ||
		approved.ApprovedSHA != "" || approved.MergeCommit != "" {
		t.Fatalf("real manual.approve 应登记 ManualOnly pending、ReviewPassed=false、不合并：%+v", approved)
	}
	codeBefore := approved.CodeVersion

	// 刷新后的真实 merge 卡：merge 与 rework 两个危险动作共存（顺序 merge 在前、rework 在后，均 Enabled）。
	mergeCard := p4cCardByKindForTest(t, c.View(), ui.CardKindMerge)
	if len(mergeCard.Actions) != 2 || mergeCard.Actions[0].Action != "merge" || mergeCard.Actions[1].Action != "rework" {
		t.Fatalf("真实 merge 卡应渲染 [merge, rework] 两个危险动作：%+v", mergeCard.Actions)
	}
	mergeBtn, reworkBtn := mergeCard.Actions[0], mergeCard.Actions[1]
	if !mergeBtn.Enabled || mergeBtn.CommandKind != "package.merge" || !mergeBtn.Dangerous {
		t.Fatalf("已登记 pending 的 work=manual 合并卡应给出 enabled merge 动作：%+v", mergeBtn)
	}
	if !reworkBtn.Enabled || reworkBtn.CommandKind != "manual.rework" || reworkBtn.Label != "人工打回" || !reworkBtn.Dangerous {
		t.Fatalf("awaiting-acceptance 的真实 merge 卡应给出 enabled manual.rework 危险动作：%+v", reworkBtn)
	}

	// 注入真实坏 feed：以目录占用 feed.jsonl（与 P4c Warnings 用例同法）；业务受理应生效，feed 失败只作 Warnings。
	feedPath := filepath.Join(f.st.RunDir(f.runID), "feed.jsonl")
	if err := os.Remove(feedPath); err != nil && !os.IsNotExist(err) {
		t.Fatalf("移除 feed.jsonl: %v", err)
	}
	if err := os.Mkdir(feedPath, 0o700); err != nil {
		t.Fatalf("以目录占用 feed.jsonl 注入写入失败: %v", err)
	}
	feedRestored := false
	restoreFeed := func() {
		if feedRestored {
			return
		}
		feedRestored = true
		_ = os.RemoveAll(feedPath)
		_ = os.WriteFile(feedPath, nil, 0o600)
	}
	t.Cleanup(restoreFeed)

	ctx := context.Background()
	const reworkID = "wb-card-manual.rework-real-accepted"
	const reworkReason = "  真实人工打回原因原文（等待/派发链路）  "
	reworkCmd := ui.CardCommand{
		ID: reworkID, SessionID: f.sessionID, RunID: f.runID, Kind: "manual.rework",
		Payload: p4d2ManualReworkPayload(t, f.runID, "WP-1", cand, true, reworkReason, "local-user"),
	}
	res, err := b.SubmitCardCommand(ctx, reworkCmd)
	if err != nil {
		t.Fatalf("合法 manual.rework 应经真实 Backend/Engine 受理（坏 feed 不改报错误）：res=%+v err=%v", res, err)
	}
	if !res.Accepted || res.Duplicate || res.CommandID != reworkID {
		t.Fatalf("首次真实 manual.rework 应 Accepted=true/Duplicate=false/保留 ID：%+v", res)
	}
	if res.Status != "waiting-stop-evidence" && res.Status != "rework-dispatched" {
		t.Fatalf("真实受理应返回 waiting-stop-evidence 或 rework-dispatched：%+v", res)
	}
	if strings.TrimSpace(res.Reason) == "" {
		t.Fatalf("真实受理回执应带真实 Reason：%+v", res)
	}
	feedWarningIdx := -1
	for i, w := range res.Warnings {
		if strings.Contains(w, "业务操作已生效，但群聊消息未落盘") {
			feedWarningIdx = i
			break
		}
	}
	if feedWarningIdx < 0 {
		t.Fatalf("坏 feed 的 manual.rework 已受理回执应带真实 Warnings（业务已生效/消息未落盘）：%+v", res.Warnings)
	}
	feedWarning := res.Warnings[feedWarningIdx]
	notice := b.Projection().Notice
	if notice == "" || !strings.Contains(notice, feedWarning) {
		t.Fatalf("Warnings 应记录到 lastWarning 并经 Projection.Notice 展示：notice=%q warnings=%q", notice, res.Warnings)
	}
	// 返回的 Warnings 必须是独立副本：调用方篡改不影响已记录的 lastWarning。
	res.Warnings[feedWarningIdx] = "调用方篡改"
	if got := b.Projection().Notice; got != notice {
		t.Fatalf("修改返回的 Warnings 不得污染 lastWarning：got=%q want=%q", got, notice)
	}

	// 等待真实续改步骤被创建并启动（resumeGate 让它在 running 状态停住）：核验 PendingManualRework 绑定与
	// “不耗自动打回轮次”，并观察同 ID 重放（Duplicate）不重复创建续改步骤。
	deadline := time.Now().Add(30 * time.Second)
	var resumeStepID string
	var pendingDuringRun *engine.PendingManualRework
	for time.Now().Before(deadline) {
		ep := f.eng.Projection()
		run := ep.Runs[f.runID]
		p := run.PendingManualRework
		if p != nil && p.ResumeStepID != "" {
			if step := run.Steps[p.ResumeStepID]; step != nil && step.Kind == engine.StepKindResume &&
				step.WorkPackageID == "WP-1" && step.Status == engine.StepRunning {
				resumeStepID = p.ResumeStepID
				pendingDuringRun = p
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if resumeStepID == "" || pendingDuringRun == nil {
		t.Fatalf("真实 manual.rework 受理后应自动派发 running 的 StepKindResume（等待 30s 超时）：pending=%+v run=%+v",
			f.eng.Projection().Runs[f.runID].PendingManualRework, f.eng.Projection().Runs[f.runID].Packages["WP-1"])
	}
	if pendingDuringRun.ActionID != reworkID || pendingDuringRun.PackageID != "WP-1" || pendingDuringRun.CandidateSHA != cand ||
		pendingDuringRun.Reason != reworkReason || pendingDuringRun.Actor != "local-user" || pendingDuringRun.Status != "rework-dispatched" {
		t.Fatalf("受理后的 PendingManualRework 应精确绑定 ActionID/PackageID/CandidateSHA/Reason 原文/Actor：%+v", pendingDuringRun)
	}
	if runningPkg := f.eng.Projection().Runs[f.runID].Packages["WP-1"]; runningPkg == nil ||
		(runningPkg.Status != engine.PkgRunning && runningPkg.Status != engine.PkgReworking) || runningPkg.ReworkRounds != 0 {
		t.Fatalf("续改在飞时工作包应处于 running/reworking 且 ReworkRounds 仍为 0（不耗自动轮）：%+v", runningPkg)
	}

	// 恢复可读 feed，然后同 ID 同 payload 重放：Engine ledger 返回 Duplicate（首次结果原样）且不新增续改步骤。
	restoreFeed()
	countResumeSteps := func(ep engine.Projection) int {
		n := 0
		run := ep.Runs[f.runID]
		for _, step := range run.Steps {
			if step != nil && step.Kind == engine.StepKindResume && step.WorkPackageID == "WP-1" {
				n++
			}
		}
		return n
	}
	dup, dupErr := b.SubmitCardCommand(ctx, reworkCmd)
	if dupErr != nil || !dup.Accepted || !dup.Duplicate || dup.CommandID != reworkID {
		t.Fatalf("同 ID 同 payload 重放应返回 Accepted=true/Duplicate=true：dup=%+v err=%v", dup, dupErr)
	}
	if dup.Status != res.Status || dup.Reason != res.Reason {
		t.Fatalf("Duplicate 应原样带回首次受理的 Status/Reason：first=%+v dup=%+v", res, dup)
	}
	if n := countResumeSteps(f.eng.Projection()); n != 1 {
		t.Fatalf("同 ID 重放不得重复派发续改步骤：resumeSteps=%d", n)
	}
	// 旧 Submit 白名单不因 P4d-2 扩张：manual.rework 在旧路径仍被拒。
	if err := b.Submit(ui.Command{Kind: "manual.rework", SessionID: f.sessionID, Text: "旧路径仍不接线"}); !errors.Is(err, workbench.ErrCommandNotWired) {
		t.Fatalf("旧 Submit(manual.rework) 仍应返回 ErrCommandNotWired，实际 %v", err)
	}

	// 释放续改步骤：真实 Runner 写入新内容并提交新 HEAD → 完成走 finishStep default → PkgAwaitingReview。
	releaseResume()
	deadline = time.Now().Add(30 * time.Second)
	var finalRun engine.RunState
	var finalPkg *engine.PackageState
	for time.Now().Before(deadline) {
		ep := f.eng.Projection()
		finalRun = ep.Runs[f.runID]
		if pkgNow := finalRun.Packages["WP-1"]; pkgNow != nil &&
			pkgNow.Status == engine.PkgAwaitingReview && finalRun.PendingManualRework == nil {
			finalPkg = pkgNow
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if finalPkg == nil {
		t.Fatalf("等待续改完成超时（应为 PkgAwaitingReview 且 PendingManualRework 清空）：run=%+v pkg=%+v",
			f.eng.Projection().Runs[f.runID].PendingManualRework, f.eng.Projection().Runs[f.runID].Packages["WP-1"])
	}
	if finalPkg.ReworkRounds != 0 || finalPkg.CodeVersion != codeBefore+1 || finalPkg.ReviewPassed ||
		finalPkg.ReviewCandidateSHA != "" || finalPkg.ApprovedSHA != "" || finalPkg.PendingDigest != "" ||
		finalPkg.PendingCandidateSHA != "" || finalPkg.MergeCommit != "" {
		t.Fatalf("续改完成应不耗自动轮/ReworkRounds=0/CodeVersion+1/清旧候选与待验收绑定：%+v", finalPkg)
	}
	if n := countResumeSteps(engine.Projection{Runs: map[string]engine.RunState{f.runID: finalRun}}); n != 1 {
		t.Fatalf("整条真实链路应恰好创建 1 个 StepKindResume：%d", n)
	}
	if step := finalRun.Steps[resumeStepID]; step == nil || step.Status != engine.StepDone {
		t.Fatalf("续改步骤 %s 应已真实完成：%+v", resumeStepID, step)
	}

	// 续改完成后同 ID 重放仍为 Duplicate（首次结果），且不调 Runner/不新增步骤。
	hitsBeforeReplay := hits.Load()
	replay, replayErr := b.SubmitCardCommand(ctx, reworkCmd)
	if replayErr != nil || !replay.Accepted || !replay.Duplicate || replay.CommandID != reworkID || replay.Status != res.Status {
		t.Fatalf("续改完成后同 ID 重放应 Duplicate 首次受理结果：replay=%+v err=%v", replay, replayErr)
	}
	time.Sleep(50 * time.Millisecond)
	if got := hits.Load(); got != hitsBeforeReplay {
		t.Fatalf("完成后 Duplicate 不得调用 Runner：before=%d after=%d", hitsBeforeReplay, got)
	}
	if n := countResumeSteps(f.eng.Projection()); n != 1 {
		t.Fatalf("完成后 Duplicate 不得新增续改步骤：resumeSteps=%d", n)
	}
}
