package workbench_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/engine"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

// 编译期确认真实 Backend 满足 ui.M3CardsProvider（P4a 只读卡片桥）。
var _ ui.M3CardsProvider = (*workbench.Backend)(nil)

// cardsQuestionRaw1 是首轮问题批次：一个 blocking 带选项问题、一个非 blocking 空选项问题。
const cardsQuestionRaw1 = `{"questions":[{"id":"Q-1","text":"是否需要保留旧的导入格式？","options":["保留","不保留"],"blocking":true},{"id":"Q-2","text":"补充说明（可空）","options":[],"blocking":false}]}`

// cardsQuestionRaw2 是同一会话第二轮的新问题批次（无 blocking）。
const cardsQuestionRaw2 = `{"questions":[{"id":"R-1","text":"第二轮是否继续？","options":["继续","停止"],"blocking":false}]}`

// cardsSecondQuestionToken 是第二轮用户输入的标记：Runner 据此选择另一份 questions.json。
const cardsSecondQuestionToken = "第二轮问题"

// cardsNoQuestionsToken 是「完成但不产出 questions.json」步骤的输入标记。
const cardsNoQuestionsToken = "无问题"

// cardsQuestionRunner 是纯本地脚本 Runner：对真实 Engine 的只读步骤，把 questions.json 写进成员
// outbox 白名单（与 Engine P4a 的真实出题路径一致），由 Engine 收集为权威 handoff 并解析成问题卡。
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
//   - 顶层字段、QuestionCard 绑定/题面/选项/blocked 摘要等逐字段与源事实一致；P4a 无 Actions/草稿；
//   - 同一会话第二轮续聊产生新 run 的第二张问题卡：两张卡都返回且顺序与 Engine 一致，第一轮题面仍原样保留；
//   - 空/未知/草稿（有或没有其它会话卡）返回空且无 error，不合成 placeholder；
//   - 返回的 []ui.CardView 每次独立：修改一次返回值不影响后续调用、Engine 投影、feed、Runner/模型计数。
func TestBackendM3CardsFiltersSessionAndPreservesFields(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, cardsQuestionRunner(hits))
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
	if q.Answered || q.CanAnswer || len(q.Answers) != 0 || q.AnsweredActionID != "" || q.AnswerStepID != "" {
		t.Fatalf("P4a pending 问题卡不得显示已答或可答: %+v", q)
	}
	if q.AnswerReason != engineCards1[0].Question.AnswerReason || !strings.Contains(q.AnswerReason, "P4b") || !strings.Contains(q.AnswerReason, "未接线") {
		t.Fatalf("AnswerReason 应如实映射 Engine 的 P4a 只读原因: %q", q.AnswerReason)
	}
	if len(v.Actions) != 0 {
		t.Fatalf("P4a 卡片不应产生任何 Actions: %+v", v.Actions)
	}
	if v.DraftAnswers != nil || v.Review != nil || v.Approval != nil || v.Merge != nil || v.Abandon != nil {
		t.Fatalf("问题卡不应带草稿或其它 Kind 的负载: %+v", v)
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
	if oldCard.ID != q.CardID || oldCard.Status != "pending" || !oldCard.Blocking || oldCard.Title != "待回答问题" {
		t.Fatalf("第一轮问题卡在第二轮后应保留原 ID/Run/字段: %+v", *oldCard)
	}
	if oldCard.Question == nil || oldCard.Question.RequestID != q.RequestID || oldCard.Question.Digest != q.Digest {
		t.Fatalf("第一轮问题卡必须仍绑定原 RequestID/Digest: %+v", oldCard.Question)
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

// TestBackendM3CardsNoProviderForLegacyAndNoFakeCards 覆盖 P4a 只读边界：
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
		err := b.Submit(ui.Command{Kind: kind, SessionID: "ws-1", Text: "P4a 不应把卡片命令接进旧 Submit"})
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
