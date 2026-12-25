package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// TestQuestionAnswerNormalizesOptionWhitespace 覆盖 I3：questions.json 选项按 trim 规范化后再保存/建卡/校验；
// 原始字节与 QuestionsDigest 仍按 raw 校验。带首尾空白的 blocking 问题可答，提交 " 保留 "（原文保存）或
// 规范化后的 "是" 都被接受；trim 后为空的选项仍无效（见 TestCardsQuestionInvalidMarksNeedsHumanWithoutCard）。
func TestQuestionAnswerNormalizesOptionWhitespace(t *testing.T) {
	const (
		runID = "run-qa-opt-ws"
		sid   = "sess-run-qa-opt-ws"
	)
	raw1 := `{"questions":[{"id":"Q-1","text":"带空白的选项？","options":[" 保留 ", " 不保留 "],"blocking":true}]}`
	raw2 := `{"questions":[{"id":"Q-2","text":"第二批带空白选项？","options":["\t是 ", " 否\n"],"blocking":true}]}`
	env := newAutoMergeEnv(t, "env-qa-opt-ws", nil)
	root := t.TempDir()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		raw := ""
		switch call {
		case 1:
			raw = raw1
		case 2:
			raw = raw2
		}
		if raw != "" {
			if err := writeOutboxQuestions(spec, raw); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
			}
		}
		return questionStepSuccess(spec, "已处理 questions.json"), nil
	}
	e, _ := newCardsEngine(t, root, runner)
	first := startQuestionAnswerSession(t, e, env, sid, runID, "read-only", nil, "请先问清楚")
	waitCardStepDone(t, e, runID, first.StepID)

	p := e.Projection()
	req := p.Runs[runID].Questions[0]
	if req.Digest != QuestionsDigest([]byte(raw1)) {
		t.Fatalf("QuestionsDigest 仍必须按 raw 原始字节计算（规范化选项不得改摘要）: got=%s want=%s", req.Digest, QuestionsDigest([]byte(raw1)))
	}
	if !reflect.DeepEqual(req.Questions[0].Options, []string{"保留", "不保留"}) {
		t.Fatalf("保存的选项必须已 TrimSpace 规范化: %+v", req.Questions[0].Options)
	}
	card, ok := cardByID(p.Cards, "card-"+req.ID)
	if !ok || card.Question == nil || !card.Question.CanAnswer || card.Question.AnswerReason != "" {
		t.Fatalf("带空白选项的 blocking 问题应可答: %+v", card.Question)
	}
	if !reflect.DeepEqual(card.Question.Questions[0].Options, []string{"保留", "不保留"}) {
		t.Fatalf("卡片选项必须使用规范化后的值（UI 表单校验同一选项集）: %+v", card.Question.Questions[0].Options)
	}
	if len(card.Actions) != 1 || card.Actions[0].Action != CardActionAnswer || !card.Actions[0].Enabled {
		t.Fatalf("应声明 enabled answer 动作: %+v", card.Actions)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// 提交带首尾空白的答案原文：按 trim 后与规范化选项比较（" 保留 " → "保留"），Answers 保存原文不 trim。
	cmd1 := answerCommand(t, "qa-opt-ws-1", sid, runID, req.ID, req.Digest, map[string]string{"Q-1": " 保留 "})
	res1, err := e.Submit(cmd1)
	if err != nil || !res1.Accepted || res1.Status != questionAnswered {
		t.Fatalf("选项已规范化后，带空白的答案原文应被接受: res=%+v err=%v", res1, err)
	}
	if got := e.Projection().Runs[runID].Questions[0]; !reflect.DeepEqual(got.Answers, map[string]string{"Q-1": " 保留 "}) {
		t.Fatalf("Answers 必须保存用户原文（不 trim）: %+v", got.Answers)
	}
	msg, found := findFeedMessage(t, e, runID, "feed-answer-"+req.ID)
	if !found || !strings.Contains(msg.Body, " 保留 ") || !strings.Contains(msg.Body, "保留") {
		t.Fatalf("回答 feed 必须保留用户答案原文: %q", msg.Body)
	}
	waitCardStepDone(t, e, runID, res1.StepID) // call 2 → raw2

	p2 := e.Projection()
	qs := p2.Runs[runID].Questions
	if len(qs) != 2 || qs[0].Status != questionAnswered {
		t.Fatalf("前置：应追加第二批问题且旧请求保持 answered: %+v", qs)
	}
	req2 := qs[1]
	if req2.Digest != QuestionsDigest([]byte(raw2)) {
		t.Fatalf("第二批 Digest 必须按 raw2: got=%s", req2.Digest)
	}
	if !reflect.DeepEqual(req2.Questions[0].Options, []string{"是", "否"}) {
		t.Fatalf("第二批选项应规范化为 [是 否]（含 tab/换行）: %+v", req2.Questions[0].Options)
	}
	if c2, ok := cardByID(p2.Cards, "card-"+req2.ID); !ok || c2.Question == nil || !c2.Question.CanAnswer ||
		!reflect.DeepEqual(c2.Question.Questions[0].Options, []string{"是", "否"}) {
		t.Fatalf("第二批问题卡应可答且展示规范化选项: %+v", c2.Question)
	}
	// 提交规范化后的选项文本 "是"（不带空白）也被接受。
	res2, err := e.Submit(answerCommand(t, "qa-opt-ws-2", sid, runID, req2.ID, req2.Digest, map[string]string{"Q-2": "是"}))
	if err != nil || !res2.Accepted || res2.Status != questionAnswered {
		t.Fatalf("规范化后的选项文本应被接受: res=%+v err=%v", res2, err)
	}
	waitCardStepDone(t, e, runID, res2.StepID)
	if got := e.Projection().Runs[runID].Questions[1]; got.Status != questionAnswered || got.Answers["Q-2"] != "是" {
		t.Fatalf("第二批应 answered 且保存答案: %+v", got)
	}
	if countAnswerFeedMessages(t, e, runID, req.ID) != 1 || countAnswerFeedMessages(t, e, runID, req2.ID) != 1 {
		t.Fatal("每个请求只能有一条回答 feed")
	}
}

// countAnswerFeedMessages 统计 run feed 中指定 request 的回答消息条数。
func countAnswerFeedMessages(t *testing.T, e *Engine, runID, requestID string) int {
	t.Helper()
	msgs, err := e.feed.Read(runID)
	if err != nil {
		t.Fatalf("read feed: %v", err)
	}
	n := 0
	for _, m := range msgs {
		if m.ID == answerFeedMessageID(requestID) {
			n++
		}
	}
	return n
}

// TestBlockingQuestionGateExitsForUnanswerableAndFinishedRuns 覆盖 I1：
//   - 写成员只读步骤产出的 blocking pending 永远不可答（CanAnswer=false，questions.answer 拒）→ 不得永久阻断 continue；
//   - 正常可答的只读成员 blocking pending 仍阻断 continue；run.finish（不检查 pending）成功后该 pending 永远不可答 →
//     questions.answer 拒且不再阻断 continue，会话有明确出口而不是永久卡死；
//   - 暂时不可答（run 有在飞步骤）仍阻断 continue（见 TestQuestionCardClaimsMatchAnswerability 的在飞断言）。
func TestBlockingQuestionGateExitsForUnanswerableAndFinishedRuns(t *testing.T) {
	t.Run("write_member_pending_does_not_deadlock_continue", func(t *testing.T) {
		const (
			runID = "run-qa-gate-write"
			sid   = "sess-run-qa-gate-write"
		)
		raw := `{"questions":[{"id":"Q-1","text":"可写成员问的阻塞问题？","options":["继续"],"blocking":true}]}`
		env := newAutoMergeEnv(t, "env-qa-gate-write", nil)
		root := t.TempDir()
		runner := &scriptedRunner{}
		runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if call == 1 {
				if err := writeOutboxQuestions(spec, raw); err != nil {
					return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
				}
			}
			return questionStepSuccess(spec, "done"), nil
		}
		e, _ := newCardsEngine(t, root, runner)
		started := startQuestionAnswerSession(t, e, env, sid, runID, "workspace-write", nil, "")
		if started.Status != "started" {
			t.Fatalf("无输入 session.start 应返回 started: %+v", started)
		}
		sub, err := e.Submit(Command{
			ID: "qa-gate-write-step", RunID: runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{
				RunID: runID, StepID: "qa-gate-write-s1", MemberID: "analyst.analyst",
				Cwd: env.wtPath, Worktree: env.wtPath, Kind: StepKindContinue, ReadOnly: true,
				Prompt: "请提出一个澄清问题",
				ActionPlan: agent.ActionPlan{
					ID: "ap-qa-gate-write", MemberID: "analyst.analyst",
					WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"},
				},
			}),
		})
		if err != nil || !sub.Accepted {
			t.Fatalf("提交只读步骤失败: res=%+v err=%v", sub, err)
		}
		waitCardStepDone(t, e, runID, "qa-gate-write-s1")
		req := e.Projection().Runs[runID].Questions[0]
		card, ok := cardByID(e.Projection().Cards, "card-"+req.ID)
		if !ok || card.Question == nil || card.Question.CanAnswer || card.Question.AnswerReason == "" {
			t.Fatalf("写成员的 blocking 问题应不可答: %+v", card.Question)
		}
		// 该请求永远不可答（写成员）；continue 不得被它永久阻断。
		cont := Command{
			ID: "qa-gate-write-cont-1", SessionID: sid, Kind: CmdContinue,
			Payload: mustJSON(ContinuePayload{
				UserInput: "继续新任务", MemberID: "analyst.analyst",
				ActionPlan: agent.ActionPlan{
					ID: "ap-qa-gate-write-cont", MemberID: "analyst.analyst",
					WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "trusted-read-only"},
				},
			}),
		}
		cres, cerr := e.Submit(cont)
		if cerr != nil || !cres.Accepted || cres.RunID != sid+"-run-2" {
			t.Fatalf("结构性不可答的写成员 blocking pending 不应永久阻断 continue: res=%+v err=%v", cres, cerr)
		}
		waitCardStepDone(t, e, cres.RunID, cres.StepID)
		p := e.Projection()
		if len(p.Runs) != 2 {
			t.Fatalf("continue 应新建第 2 个 run: %d", len(p.Runs))
		}
		if len(p.Runs[runID].Questions) != 1 || p.Runs[runID].Questions[0].Status != questionPending {
			t.Fatalf("旧 run 的不可答 pending 应保持历史（不伪造 answered）: %+v", p.Runs[runID].Questions)
		}
	})

	t.Run("finished_run_pending_does_not_block_continue", func(t *testing.T) {
		const (
			runID = "run-qa-gate-finish"
			sid   = "sess-run-qa-gate-finish"
		)
		raw := `{"questions":[{"id":"Q-1","text":"阻塞问题：是否继续？","options":["继续","停止"],"blocking":true}]}`
		env := newAutoMergeEnv(t, "env-qa-gate-finish", nil)
		root := t.TempDir()
		runner := &scriptedRunner{}
		runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if call == 1 {
				if err := writeOutboxQuestions(spec, raw); err != nil {
					return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
				}
			}
			return questionStepSuccess(spec, "done"), nil
		}
		e, _ := newCardsEngine(t, root, runner)
		first := startQuestionAnswerSession(t, e, env, sid, runID, "read-only", nil, "请先问清楚")
		waitCardStepDone(t, e, runID, first.StepID)
		req := e.Projection().Runs[runID].Questions[0]
		cont := Command{
			ID: "qa-gate-finish-cont-1", SessionID: sid, Kind: CmdContinue,
			Payload: mustJSON(ContinuePayload{UserInput: "继续", MemberID: "analyst.analyst"}),
		}
		// 正常可答的 blocking pending 仍必须阻断 continue（不削弱原有保护）。
		cres, cerr := e.Submit(cont)
		if cerr == nil || !errors.Is(cerr, ErrBadCommand) || cres.Accepted || cres.Status != "blocked-by-question" {
			t.Fatalf("正常可答的 blocking pending 必须阻断 continue: res=%+v err=%v", cres, cerr)
		}
		if len(e.Projection().Runs) != 1 || len(runner.snapshotCalls()) != 1 {
			t.Fatalf("blocking 拒绝不得建 run/启动 Runner: runs=%d calls=%d", len(e.Projection().Runs), len(runner.snapshotCalls()))
		}
		if _, cached := e.ledger[cont.ID]; cached {
			t.Fatal("blocking 拒绝不应被缓存进 ledger")
		}

		// run.finish 不检查 pending questions：合法结束 run 后该 pending 永远不可答（Card CanAnswer=false）。
		fin, ferr := e.Submit(Command{
			ID: "qa-gate-finish-run", RunID: runID, Kind: CmdFinishRun,
			Payload: mustJSON(FinishRunPayload{RunID: runID}),
		})
		if ferr != nil || !fin.Accepted {
			t.Fatalf("前置：run.finish 不检查 pending questions，应成功: res=%+v err=%v", fin, ferr)
		}
		p := e.Projection()
		if !p.Runs[runID].Finished || len(p.Runs[runID].Questions) != 1 || p.Runs[runID].Questions[0].Status != questionPending {
			t.Fatalf("run.finish 不得清除/改写 pending 问题（历史保留）: finished=%v q=%+v", p.Runs[runID].Finished, p.Runs[runID].Questions)
		}
		card, ok := cardByID(p.Cards, "card-"+req.ID)
		if !ok || card.Question == nil || card.Question.CanAnswer || card.Question.AnswerReason == "" ||
			!strings.Contains(card.Question.AnswerReason, "已结束") || len(card.Actions) != 1 || card.Actions[0].Enabled {
			t.Fatalf("run 结束后 pending 卡必须不可答并说明 run 已结束: question=%+v actions=%+v", card.Question, card.Actions)
		}
		assertCardsClaimsP4b(t, p.Cards)
		// run 结束后 questions.answer 被拒（不再有回答出口）；不缓存、不改状态。
		before := e.Projection()
		ares, aerr := e.Submit(answerCommand(t, "qa-gate-finish-answer", sid, runID, req.ID, req.Digest, map[string]string{"Q-1": "继续"}))
		if aerr == nil || !errors.Is(aerr, ErrBadCommand) || ares.Accepted || ares.Reason == "" || !strings.Contains(ares.Reason, "已结束") {
			t.Fatalf("run 结束后 questions.answer 必须明确拒绝: res=%+v err=%v", ares, aerr)
		}
		if after := e.Projection(); !reflect.DeepEqual(before.Runs[runID], after.Runs[runID]) || !reflect.DeepEqual(before.Cards, after.Cards) {
			t.Fatal("run 结束后的回答拒绝不得改动 run/cards")
		}
		if _, cached := e.ledger["qa-gate-finish-answer"]; cached {
			t.Fatal("run 已结束的拒绝不应被缓存进 ledger")
		}

		// 现在 continue 必须放行（否则会话永久卡死）：同一个此前被拒的 cont.ID 重新执行成功。
		cres2, cerr2 := e.Submit(cont)
		if cerr2 != nil || !cres2.Accepted || cres2.RunID != sid+"-run-2" || cres2.StepID == "" {
			t.Fatalf("run 结束后不可答的 blocking pending 不得再阻断 continue: res=%+v err=%v", cres2, cerr2)
		}
		if len(e.Projection().Runs) != 2 {
			t.Fatalf("continue 应新建第 2 个 run: %d", len(e.Projection().Runs))
		}
		waitCardStepDone(t, e, cres2.RunID, cres2.StepID)
		// 旧 run 的 pending 仍保留历史且不可答（不伪造 answered）。
		old := e.Projection().Runs[runID]
		if len(old.Questions) != 1 || old.Questions[0].Status != questionPending || old.Questions[0].AnswerActionID != "" {
			t.Fatalf("旧 run 的 pending 应保持原状: %+v", old.Questions)
		}
	})
}

// qaPersistFailEnv 封装 I2 的“handler persistRun 一次瞬时失败”夹具：真实读只读会话 + 真实 pending 问题。
type qaPersistFailEnv struct {
	env         *autoMergeEnv
	runID       string
	sid         string
	e           *Engine
	runner      *scriptedRunner
	req         QuestionRequest
	answers     map[string]string
	stepID      string
	beforeCalls int
}

// newQAPersistFailEnv 建立含一个 pending blocking 问题的只读会话，返回可注入一次 persist 失败的夹具。
func newQAPersistFailEnv(t *testing.T, runID, sid string) *qaPersistFailEnv {
	t.Helper()
	raw := `{"questions":[{"id":"Q-1","text":"持久化失败测试？","options":["继续","停止"],"blocking":true}]}`
	env := newAutoMergeEnv(t, "env-"+runID, nil)
	root := t.TempDir()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if call == 1 {
			if err := writeOutboxQuestions(spec, raw); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
			}
		}
		return questionStepSuccess(spec, "done"), nil
	}
	e, _ := newCardsEngine(t, root, runner)
	first := startQuestionAnswerSession(t, e, env, sid, runID, "read-only", nil, "请先问清楚")
	waitCardStepDone(t, e, runID, first.StepID)
	req := e.Projection().Runs[runID].Questions[0]
	return &qaPersistFailEnv{
		env: env, runID: runID, sid: sid, e: e, runner: runner, req: req,
		answers: map[string]string{"Q-1": "继续"}, stepID: answerStepID(req.ID),
		beforeCalls: len(runner.snapshotCalls()),
	}
}

// failNextPersistOnce 让下一次 persistRun 失败一次（模拟真实持久化瞬时失败）；返回清理函数。
func (f *qaPersistFailEnv) failNextPersistOnce(injected error) (restore func()) {
	fired := false
	f.e.persistRunTestHook = func(string) error {
		if !fired {
			fired = true
			return injected
		}
		return nil
	}
	return func() { f.e.persistRunTestHook = nil }
}

// assertRolledBack 断言 persist 失败后内存/卡片/调度队列完整回滚到“pending 可答、无续步、feed 仍一条”：
// 这是 I2 残余的修复点——不留 answered+queued 但不在队列的僵尸续步（否则 UI 只能按最新卡提交，无法重放，
// run.finish 也会被 falsely 拒绝）。
func (f *qaPersistFailEnv) assertRolledBack(t *testing.T, cmd Command) {
	t.Helper()
	proj := f.e.Projection()
	run := proj.Runs[f.runID]
	q := run.Questions[0]
	if q.Status != questionPending || q.AnswerActionID != "" || q.AnswerStepID != "" || !q.AnsweredAt.IsZero() || len(q.Answers) != 0 {
		t.Fatalf("persist 失败后必须回滚为 pending（不得留 answered/对账字段/答案）: %+v", q)
	}
	if _, exists := run.Steps[f.stepID]; exists {
		t.Fatalf("persist 失败回滚后不得留下回答续步 %s", f.stepID)
	}
	if len(run.Steps) != 1 || len(run.StepOrder) != 1 || run.StepOrder[0] == f.stepID {
		t.Fatalf("persist 失败回滚后 Steps/StepOrder 应恢复为仅初始步骤: order=%v steps=%d", run.StepOrder, len(run.Steps))
	}
	if run.State != "idle" {
		t.Fatalf("persist 失败回滚后 run.State 应回 idle（不得 running）: %q", run.State)
	}
	if f.e.stepQueuedInQueue(f.runID, f.stepID) || len(f.e.queue) != 0 {
		t.Fatalf("persist 失败回滚后续步不得在调度队列: inQueue=%v queueLen=%d", f.e.stepQueuedInQueue(f.runID, f.stepID), len(f.e.queue))
	}
	if got := len(f.runner.snapshotCalls()); got != f.beforeCalls {
		t.Fatalf("persist 失败时绝不能启动续步 Runner: before=%d after=%d", f.beforeCalls, got)
	}
	if got := countAnswerFeedMessages(t, f.e, f.runID, f.req.ID); got != 1 {
		t.Fatalf("persist 失败回滚必须保留已写的那一条回答 feed（不重复/不删除），实际 %d", got)
	}
	card, ok := cardByID(proj.Cards, "card-"+f.req.ID)
	if !ok || card.Question == nil || !card.Question.CanAnswer || card.Question.AnswerReason != "" {
		t.Fatalf("persist 失败回滚后卡片应保持 pending/CanAnswer=true/AnswerReason 空（UI 可再次提交）: %+v", card.Question)
	}
	if len(card.Actions) != 1 || card.Actions[0].Action != CardActionAnswer || card.Actions[0].CommandKind != CmdQuestionAnswer || !card.Actions[0].Enabled {
		t.Fatalf("persist 失败回滚后应声明 enabled answer 动作: %+v", card.Actions)
	}
	assertCardsClaimsP4b(t, proj.Cards)
	if _, cached := f.e.ledger[cmd.ID]; cached {
		t.Fatalf("persist 失败不应被缓存进 ledger（同 ID 重试必须重新执行）: %s", cmd.ID)
	}
}

// assertChangedAnswersConflict 断言改答案重试得到 I4 的 feed 冲突提示（不覆盖既有回答/不改状态），仍 pending 可重试。
func (f *qaPersistFailEnv) assertChangedAnswersConflict(t *testing.T, cmd Command) {
	t.Helper()
	res, err := f.e.Submit(cmd)
	if err == nil || !errors.Is(err, ErrFeedIDConflict) || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "feed-write-conflict" || res.Reason == "" {
		t.Fatalf("改答案重试必须得到 feed-write-conflict（不覆盖既有回答）: res=%+v err=%v", res, err)
	}
	for _, want := range []string{"既有回答", "按当时答案原文重新提交", "相同答案可恢复"} {
		if !strings.Contains(res.Reason, want) {
			t.Fatalf("feed 冲突 Reason 缺少 %q: %q", want, res.Reason)
		}
	}
	f.assertRolledBack(t, cmd)
}

// TestQuestionAnswerPersistFailureDoesNotStartRunner 覆盖 I2（含错误路径回滚残留）：
//   - handler persistRun 一次瞬时失败：Accepted=false/Status=persist-failed/StepID/ErrBadCommand+根因（不缓存）；
//     内存完整回滚为 pending（卡片 CanAnswer=true/Actions 有 enabled answer、无续步、StepOrder 不增长、queue 空、
//     run.State=idle），Runner 不启动，feed 仍只有写入的那一条；
//   - 改答案重试（同 ID/新 ID）→ feed-write-conflict（I4 文案），仍 pending 可重试；
//   - 同答案重试（同 ID 或新 ID）→ 走正常 pending 路径（feed Append 同内容幂等）恢复一次：Accepted=true、
//     Runner 恰好启动一次、step 只一个、feed 仍一条；之后同 ID 重放走 ledger Duplicate；
//   - run.finish 在 persist 失败回滚后不再被僵尸 queued step 拒绝。
func TestQuestionAnswerPersistFailureDoesNotStartRunner(t *testing.T) {
	t.Run("same_id_same_answers_recovers_after_rollback", func(t *testing.T) {
		f := newQAPersistFailEnv(t, "run-qa-persist-same", "sess-run-qa-persist-same")
		cmd := answerCommand(t, "qa-persist-1", f.sid, f.runID, f.req.ID, f.req.Digest, f.answers)
		injected := errors.New("injected engine-state persist failure")
		restore := f.failNextPersistOnce(injected)
		res, err := f.e.Submit(cmd)
		restore()
		if err == nil || !errors.Is(err, ErrBadCommand) || !errors.Is(err, injected) {
			t.Fatalf("persist 失败应返回 ErrBadCommand 包装的真实持久化错误: res=%+v err=%v", res, err)
		}
		if res.Accepted || res.Status != "persist-failed" || res.StepID != f.stepID || res.Reason == "" || !strings.Contains(res.Reason, "已回滚") {
			t.Fatalf("persist 失败结果字段/文案不符（须说明已回滚）：%+v", res)
		}
		f.assertRolledBack(t, cmd)

		// 改答案重试（同 ID / 新 ID）：feed 已有原回答 → 明确冲突、保留 pending、不覆盖既有回答、不启动 Runner。
		f.assertChangedAnswersConflict(t, answerCommand(t, cmd.ID, f.sid, f.runID, f.req.ID, f.req.Digest, map[string]string{"Q-1": "停止"}))
		f.assertChangedAnswersConflict(t, answerCommand(t, "qa-persist-conflict-new", f.sid, f.runID, f.req.ID, f.req.Digest, map[string]string{"Q-1": "停止"}))

		// 同 ID 同答案重试：正常 pending 路径（非 Duplicate），feed Append 同内容幂等 → 恢复成功一次。
		rec, rerr := f.e.Submit(cmd)
		if rerr != nil || !rec.Accepted || rec.Duplicate || rec.Status != questionAnswered || rec.StepID != f.stepID {
			t.Fatalf("回滚后同 ID 同答案重试应恢复成功一次（非 Duplicate）: res=%+v err=%v", rec, rerr)
		}
		waitCardStepDone(t, f.e, f.runID, f.stepID)
		if got := len(f.runner.snapshotCalls()); got != f.beforeCalls+1 {
			t.Fatalf("恢复后 Runner 应恰好启动一次: before=%d after=%d", f.beforeCalls, got)
		}
		final := f.e.Projection()
		run := final.Runs[f.runID]
		if len(run.Steps) != 2 || len(run.StepOrder) != 2 || run.StepOrder[1] != f.stepID {
			t.Fatalf("恢复后应只有一个回答续步（共 2 步）: order=%v steps=%d", run.StepOrder, len(run.Steps))
		}
		fq := run.Questions[0]
		if fq.Status != questionAnswered || fq.AnswerActionID != cmd.ID || fq.AnswerStepID != f.stepID || !reflect.DeepEqual(fq.Answers, f.answers) {
			t.Fatalf("恢复后 answered 对账字段/答案不符: %+v", fq)
		}
		if got := countAnswerFeedMessages(t, f.e, f.runID, f.req.ID); got != 1 {
			t.Fatalf("恢复后回答 feed 必须仍只有一条，实际 %d", got)
		}
		assertCardsClaimsP4b(t, final.Cards)

		// 恢复后同 ID 重放走 ledger Duplicate；不重复启动 Runner/写 feed/建步。
		rep, rerr2 := f.e.Submit(cmd)
		if rerr2 != nil || !rep.Accepted || !rep.Duplicate || rep.StepID != f.stepID {
			t.Fatalf("恢复后同 ID 重放应走 ledger Duplicate: res=%+v err=%v", rep, rerr2)
		}
		if got := len(f.runner.snapshotCalls()); got != f.beforeCalls+1 {
			t.Fatalf("ledger 重放不得再次启动 Runner: %d", got)
		}
		if countAnswerFeedMessages(t, f.e, f.runID, f.req.ID) != 1 {
			t.Fatal("ledger 重放不得重复写回答 feed")
		}
	})

	t.Run("new_id_same_answers_recovers_after_rollback", func(t *testing.T) {
		f := newQAPersistFailEnv(t, "run-qa-persist-new", "sess-run-qa-persist-new")
		cmd := answerCommand(t, "qa-persist-original", f.sid, f.runID, f.req.ID, f.req.Digest, f.answers)
		injected := errors.New("injected engine-state persist failure")
		restore := f.failNextPersistOnce(injected)
		res, err := f.e.Submit(cmd)
		restore()
		if err == nil || !errors.Is(err, ErrBadCommand) || !errors.Is(err, injected) || res.Accepted || res.Status != "persist-failed" {
			t.Fatalf("persist 失败结果不符: res=%+v err=%v", res, err)
		}
		f.assertRolledBack(t, cmd)
		// 改答案（同 ID / 新 ID）→ 冲突，仍 pending 可重试。
		f.assertChangedAnswersConflict(t, answerCommand(t, cmd.ID, f.sid, f.runID, f.req.ID, f.req.Digest, map[string]string{"Q-1": "停止"}))
		f.assertChangedAnswersConflict(t, answerCommand(t, "qa-persist-new-conflict", f.sid, f.runID, f.req.ID, f.req.Digest, map[string]string{"Q-1": "停止"}))

		// 新 ID + 同答案重试：同样走正常 pending 路径恢复一次（不要求同 ID）。
		rec := answerCommand(t, "qa-persist-new-ok", f.sid, f.runID, f.req.ID, f.req.Digest, f.answers)
		recRes, rerr := f.e.Submit(rec)
		if rerr != nil || !recRes.Accepted || recRes.Duplicate || recRes.Status != questionAnswered || recRes.StepID != f.stepID {
			t.Fatalf("回滚后新 ID 同答案重试应恢复成功一次: res=%+v err=%v", recRes, rerr)
		}
		waitCardStepDone(t, f.e, f.runID, f.stepID)
		if got := len(f.runner.snapshotCalls()); got != f.beforeCalls+1 {
			t.Fatalf("恢复后 Runner 应恰好启动一次: before=%d after=%d", f.beforeCalls, got)
		}
		run := f.e.Projection().Runs[f.runID]
		if len(run.Steps) != 2 || run.Questions[0].Status != questionAnswered || run.Questions[0].AnswerActionID != rec.ID ||
			run.Questions[0].AnswerStepID != f.stepID || !reflect.DeepEqual(run.Questions[0].Answers, f.answers) {
			t.Fatalf("新 ID 恢复后 answered/答案/actionID 不符: q=%+v steps=%d", run.Questions[0], len(run.Steps))
		}
		if got := countAnswerFeedMessages(t, f.e, f.runID, f.req.ID); got != 1 {
			t.Fatalf("新 ID 恢复后回答 feed 必须仍只有一条，实际 %d", got)
		}
		assertCardsClaimsP4b(t, f.e.Projection().Cards)

		// 已 recovered 后：先前冲突用的不同答案 ID 重试 → 已答拒绝（Status=answered，不触达 feed/不启动 Runner）。
		afterRes, afterErr := f.e.Submit(answerCommand(t, "qa-persist-new-conflict", f.sid, f.runID, f.req.ID, f.req.Digest, map[string]string{"Q-1": "停止"}))
		if afterErr == nil || !errors.Is(afterErr, ErrBadCommand) || afterRes.Accepted || afterRes.Status != questionAnswered ||
			!strings.Contains(afterRes.Reason, "已由其它提交回答") || errors.Is(afterErr, ErrFeedIDConflict) {
			t.Fatalf("恢复后异答案必须按已答拒绝（不再触达 feed 冲突）: res=%+v err=%v", afterRes, afterErr)
		}
		if got := len(f.runner.snapshotCalls()); got != f.beforeCalls+1 {
			t.Fatalf("已答拒绝不得再次启动 Runner: %d", got)
		}
		if countAnswerFeedMessages(t, f.e, f.runID, f.req.ID) != 1 {
			t.Fatal("已答拒绝不得新增回答 feed")
		}
		// 同 ID（新 ID）重放走 ledger Duplicate。
		rep, rerr2 := f.e.Submit(rec)
		if rerr2 != nil || !rep.Accepted || !rep.Duplicate || rep.StepID != f.stepID {
			t.Fatalf("恢复后同 ID 重放应走 ledger Duplicate: res=%+v err=%v", rep, rerr2)
		}
		if got := len(f.runner.snapshotCalls()); got != f.beforeCalls+1 {
			t.Fatalf("ledger 重放不得再次启动 Runner: %d", got)
		}
	})

	t.Run("run_finish_not_blocked_by_zombie_after_rollback", func(t *testing.T) {
		f := newQAPersistFailEnv(t, "run-qa-persist-finish", "sess-run-qa-persist-finish")
		cmd := answerCommand(t, "qa-persist-finish-answer", f.sid, f.runID, f.req.ID, f.req.Digest, f.answers)
		restore := f.failNextPersistOnce(errors.New("injected engine-state persist failure"))
		res, err := f.e.Submit(cmd)
		restore()
		if err == nil || res.Accepted || res.Status != "persist-failed" {
			t.Fatalf("persist 失败结果不符: res=%+v err=%v", res, err)
		}
		f.assertRolledBack(t, cmd)
		// 修复前：answered+queued 僵尸 step 让 run.finish 报“仍有排队或在飞步骤”拒绝；回滚后应正常结束。
		fin, ferr := f.e.Submit(Command{
			ID: "qa-persist-finish-run", RunID: f.runID, Kind: CmdFinishRun,
			Payload: mustJSON(FinishRunPayload{RunID: f.runID}),
		})
		if ferr != nil || !fin.Accepted {
			t.Fatalf("persist 失败回滚后 run.finish 不应被僵尸 queued step 拒绝: res=%+v err=%v", fin, ferr)
		}
		if p := f.e.Projection(); !p.Runs[f.runID].Finished {
			t.Fatalf("run.finish 后 run 应 finished: %+v", p.Runs[f.runID].State)
		}
	})
}

// qaCrashWindow 是 I4 的持久化崩溃窗口夹具：回答 feed 已写，但 run 状态两次持久化均失败后关闭重开；
// 重开后请求仍 pending（AnswerActionID 空）、没有续步、ledger 无原命令，而 feed 已有原回答消息。
type qaCrashWindow struct {
	root        string
	runID       string
	sid         string
	e           *Engine
	req         QuestionRequest
	answers     map[string]string
	originalCmd Command
	runner      *scriptedRunner
}

// openQuestionAnswerFeedConflictWindow 构造上述窗口并返回重开后的 Engine（调用方负责读/提交断言）。
func openQuestionAnswerFeedConflictWindow(t *testing.T, runID, sid string) *qaCrashWindow {
	t.Helper()
	raw := `{"questions":[{"id":"Q-1","text":"崩溃窗口问题？","options":["是","否"],"blocking":true}]}`
	env := newAutoMergeEnv(t, "env-"+runID, nil)
	root := t.TempDir()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if call == 1 {
			if err := writeOutboxQuestions(spec, raw); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
			}
		}
		return questionStepSuccess(spec, "done"), nil
	}
	e, st := newCardsEngine(t, root, runner)
	first := startQuestionAnswerSession(t, e, env, sid, runID, "read-only", nil, "请先问清楚")
	waitCardStepDone(t, e, runID, first.StepID)
	req := e.Projection().Runs[runID].Questions[0]
	answers := map[string]string{"Q-1": "是"}
	cmd := answerCommand(t, "qa-crash-1", sid, runID, req.ID, req.Digest, answers)

	// 让 handler persistRun 与 handleCommand error 路径的 persistRun 都失败（真实持久化失败窗口）。
	e.persistRunTestHook = func(string) error { return errors.New("injected persistent failure (all persists)") }
	res, err := e.Submit(cmd)
	if err == nil || res.Accepted || res.Status != "persist-failed" {
		t.Fatalf("持久化持续失败时应返回 Accepted=false/Status=persist-failed: res=%+v err=%v", res, err)
	}
	if got := len(runner.snapshotCalls()); got != 1 {
		t.Fatalf("持久化失败窗口不得启动回答续步 Runner: calls=%d", got)
	}
	if countAnswerFeedMessages(t, e, runID, req.ID) != 1 {
		t.Fatal("前置：回答 feed 必须已写入（在状态持久化之前）")
	}
	// 此刻 handler 已回滚内存（请求仍 pending、无续步），feed 已写；再次 persist 仍失败 → 关闭重开磁盘仍是 pending。
	e.persistRunTestHook = nil
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	runner2 := &scriptedRunner{}
	runner2.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		return questionStepSuccess(spec, "恢复后的续步完成"), nil
	}
	e2, err := NewEngine(Config{Store: st2, Runner: runner2, MaxRounds: 3})
	if err != nil {
		t.Fatalf("NewEngine after crash reopen: %v", err)
	}
	t.Cleanup(func() {
		_ = e2.Close()
		_ = st2.Close()
	})
	// 重开前置：状态仍 pending/无续步/无 ledger，但 feed 已有原回答消息 → 就是冲突窗口。
	if _, has := e2.ledger[cmd.ID]; has {
		t.Fatalf("前置：两次持久化都失败后重开，ledger 不应含原命令 %s", cmd.ID)
	}
	p := e2.Projection()
	q := p.Runs[runID].Questions[0]
	if q.Status != questionPending || q.AnswerActionID != "" || q.AnswerStepID != "" || !q.AnsweredAt.IsZero() {
		t.Fatalf("前置：重开后应为 pending（状态未落盘）: %+v", q)
	}
	if len(p.Runs[runID].Steps) != 1 {
		t.Fatalf("前置：重开后不应有回答续步: %d", len(p.Runs[runID].Steps))
	}
	if card, ok := cardByID(p.Cards, "card-"+req.ID); !ok || card.Question == nil || !card.Question.CanAnswer {
		t.Fatalf("前置：pending 卡应显示可答（窗口可见）: %+v", card.Question)
	}
	if countAnswerFeedMessages(t, e2, runID, req.ID) != 1 {
		t.Fatal("前置：重开后 feed 应已含一条原回答消息（状态却仍 pending）")
	}
	return &qaCrashWindow{root: root, runID: runID, sid: sid, e: e2, req: req, answers: answers, originalCmd: cmd, runner: runner2}
}

// TestQuestionAnswerFeedConflictCrashWindowRecovery 覆盖 I4：状态 pending 但 feed 已有同 ID 异内容的回答时：
//   - 不同答案重试 → 明确“已有既有回答/请按当时答案原文重试/或人工处理”的拒绝（Status=feed-write-conflict，
//     errors.Is ErrFeedIDConflict+ErrBadCommand），不改状态、不建 step、不动既有 feed、不启动 Runner；
//   - 相同答案用原 ID 或新 ID 重试 → 恢复成功一次（不重复写 feed/不重复建 step），之后同 ID 重放走 ledger Duplicate。
func TestQuestionAnswerFeedConflictCrashWindowRecovery(t *testing.T) {
	t.Run("different_answers_rejected_then_same_id_same_answers_recovers", func(t *testing.T) {
		const (
			runID = "run-qa-crash-same"
			sid   = "sess-run-qa-crash-same"
		)
		w := openQuestionAnswerFeedConflictWindow(t, runID, sid)
		before := w.e.Projection()
		beforeMsgs, err := w.e.feed.Read(runID)
		if err != nil {
			t.Fatalf("read feed: %v", err)
		}
		conflict := answerCommand(t, "qa-crash-conflict", sid, runID, w.req.ID, w.req.Digest, map[string]string{"Q-1": "否"})
		cres, cerr := w.e.Submit(conflict)
		if cerr == nil || !errors.Is(cerr, ErrFeedIDConflict) || !errors.Is(cerr, ErrBadCommand) {
			t.Fatalf("不同答案撞既有回答 feed 必须返回 ErrFeedIDConflict+ErrBadCommand: res=%+v err=%v", cres, cerr)
		}
		if cres.Accepted || cres.Status != "feed-write-conflict" || cres.Reason == "" {
			t.Fatalf("冲突结果应 Accepted=false/Status=feed-write-conflict/有 Reason: %+v", cres)
		}
		for _, want := range []string{"已有同 ID", "既有回答", "核对聊天记录", "按当时答案原文重新提交", "相同答案可恢复", "本次未改动请求状态"} {
			if !strings.Contains(cres.Reason, want) {
				t.Fatalf("冲突 Reason 必须准确说明既有回答/恢复方式/未改状态，缺少 %q: %q", want, cres.Reason)
			}
		}
		if strings.Contains(cres.Reason, "未写入 run") || strings.Contains(cres.Reason, "回答未写入") {
			t.Fatalf("冲突 Reason 不得谎称回答未写入 feed（实际已有既有回答）: %q", cres.Reason)
		}
		after := w.e.Projection()
		if !reflect.DeepEqual(before.Runs[runID], after.Runs[runID]) || !reflect.DeepEqual(before.Cards, after.Cards) {
			t.Fatalf("feed 冲突拒绝不得改动 run/cards（pending 必须保持可重试）: before=%+v after=%+v", before.Runs[runID], after.Runs[runID])
		}
		if cur := after.Runs[runID].Questions[0]; cur.Status != questionPending || cur.AnswerActionID != "" || len(after.Runs[runID].Steps) != 1 {
			t.Fatalf("feed 冲突拒绝不得标 answered/建 step: %+v steps=%d", cur, len(after.Runs[runID].Steps))
		}
		if msgs, _ := w.e.feed.Read(runID); len(msgs) != len(beforeMsgs) {
			t.Fatalf("feed 冲突拒绝不得追加/覆盖回答消息: before=%d after=%d", len(beforeMsgs), len(msgs))
		}
		if _, cached := w.e.ledger[conflict.ID]; cached {
			t.Fatal("feed 冲突拒绝不应被缓存进 ledger（同 ID 恢复后应可成功）")
		}
		if got := len(w.runner.snapshotCalls()); got != 0 {
			t.Fatalf("feed 冲突拒绝不得启动 Runner: %d", got)
		}
		if after.Version != before.Version {
			t.Fatalf("feed 冲突拒绝不得推进版本: before=%d after=%d", before.Version, after.Version)
		}

		// 相同答案、同一原始 ID 重试：feed Append 幂等（同内容）→ 恢复成功一次。
		rec, rerr := w.e.Submit(w.originalCmd)
		if rerr != nil || !rec.Accepted || rec.Duplicate || rec.Status != questionAnswered || rec.StepID != answerStepID(w.req.ID) {
			t.Fatalf("相同答案用原 ID 重试应恢复成功一次（非 Duplicate）: res=%+v err=%v", rec, rerr)
		}
		waitCardStepDone(t, w.e, runID, rec.StepID)
		got := w.e.Projection().Runs[runID]
		if len(got.Questions) != 1 || got.Questions[0].Status != questionAnswered || got.Questions[0].AnswerActionID != w.originalCmd.ID ||
			!reflect.DeepEqual(got.Questions[0].Answers, w.answers) {
			t.Fatalf("恢复后 answered/答案/actionID 不符: %+v", got.Questions)
		}
		if len(got.Steps) != 2 || countAnswerFeedMessages(t, w.e, runID, w.req.ID) != 1 {
			t.Fatalf("恢复后应恰好多一个续步、回答 feed 仍一条: steps=%d feed=%d", len(got.Steps), countAnswerFeedMessages(t, w.e, runID, w.req.ID))
		}
		if calls := len(w.runner.snapshotCalls()); calls != 1 {
			t.Fatalf("恢复后回答续步 Runner 应恰好启动一次: %d", calls)
		}
		// 再次同 ID 重放：ledger Duplicate=true，不再重复。
		rep, rerr2 := w.e.Submit(w.originalCmd)
		if rerr2 != nil || !rep.Accepted || !rep.Duplicate || rep.StepID != rec.StepID {
			t.Fatalf("恢复后同 ID 重放应走 ledger Duplicate: res=%+v err=%v", rep, rerr2)
		}
		if calls := len(w.runner.snapshotCalls()); calls != 1 {
			t.Fatalf("ledger 重放不得再次启动 Runner: %d", calls)
		}
		if countAnswerFeedMessages(t, w.e, runID, w.req.ID) != 1 {
			t.Fatal("ledger 重放不得重复写回答 feed")
		}
	})

	t.Run("different_answers_rejected_then_new_id_same_answers_recovers", func(t *testing.T) {
		const (
			runID = "run-qa-crash-newid"
			sid   = "sess-run-qa-crash-newid"
		)
		w := openQuestionAnswerFeedConflictWindow(t, runID, sid)
		conflict := answerCommand(t, "qa-crash-conflict-2", sid, runID, w.req.ID, w.req.Digest, map[string]string{"Q-1": "否"})
		if cres, cerr := w.e.Submit(conflict); cerr == nil || !errors.Is(cerr, ErrFeedIDConflict) || cres.Accepted || cres.Status != "feed-write-conflict" {
			t.Fatalf("不同答案应被明确冲突拒绝: res=%+v err=%v", cres, cerr)
		}
		// 相同答案、新 ID 重试：同样恢复成功一次。
		recoverNew := answerCommand(t, "qa-crash-recover-new", sid, runID, w.req.ID, w.req.Digest, w.answers)
		rec, rerr := w.e.Submit(recoverNew)
		if rerr != nil || !rec.Accepted || rec.Duplicate || rec.Status != questionAnswered || rec.StepID != answerStepID(w.req.ID) {
			t.Fatalf("相同答案用新 ID 重试应恢复成功一次: res=%+v err=%v", rec, rerr)
		}
		waitCardStepDone(t, w.e, runID, rec.StepID)
		got := w.e.Projection().Runs[runID]
		if len(got.Questions) != 1 || got.Questions[0].Status != questionAnswered || got.Questions[0].AnswerActionID != recoverNew.ID ||
			!reflect.DeepEqual(got.Questions[0].Answers, w.answers) {
			t.Fatalf("新 ID 恢复后 answered/actionID 不符: %+v", got.Questions)
		}
		if len(got.Steps) != 2 || countAnswerFeedMessages(t, w.e, runID, w.req.ID) != 1 {
			t.Fatalf("新 ID 恢复后应恰好多一个续步、回答 feed 仍一条: steps=%d", len(got.Steps))
		}
		if calls := len(w.runner.snapshotCalls()); calls != 1 {
			t.Fatalf("新 ID 恢复后 Runner 应恰好启动一次: %d", calls)
		}
		// 已恢复后再用不同答案（任何 ID）→ 已答拒绝（不再触达 feed）。
		after := answerCommand(t, "qa-crash-after-recover", sid, runID, w.req.ID, w.req.Digest, map[string]string{"Q-1": "否"})
		ares, aerr := w.e.Submit(after)
		if aerr == nil || !errors.Is(aerr, ErrBadCommand) || ares.Accepted || ares.Status != questionAnswered {
			t.Fatalf("恢复后异答案必须按已答拒绝: res=%+v err=%v", ares, aerr)
		}
		if calls := len(w.runner.snapshotCalls()); calls != 1 {
			t.Fatalf("已答拒绝不得再次启动 Runner: %d", calls)
		}
	})
}

// startCoderMemberSession 在既有 Engine 上以指定 coder 成员启动一个会话/run（无首条输入，仅建 run）。
func startCoderMemberSession(t *testing.T, e *Engine, env *autoMergeEnv, runID, sid, memberID string) {
	t.Helper()
	fr, bindings := defaultTestRoles(t, strings.TrimPrefix(memberID, "coder."))
	for i := range bindings {
		bindings[i].Cwd = env.wtPath
	}
	res, err := e.Submit(Command{
		ID: "start-" + runID, SessionID: sid, Kind: CmdSessionStart,
		Payload: mustJSON(StartSessionPayload{
			RunID: runID, Dir: env.repo, Cwd: env.wtPath, Repo: env.repo,
			DefaultRole: "coder", GroupName: "grp-" + runID,
			WorkMerge: "manual", MergeConfig: "manual", MaxRounds: 3,
			FrozenRules: agent.FrozenRules{ID: "fr-" + runID, Merge: "manual", Roles: fr},
			Bindings:    bindings,
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("start coder session %s failed: res=%+v err=%v", runID, res, err)
	}
}

// submitCoderStep 在指定 run 提交一个写步骤（不等待状态转换）。
func submitCoderStep(t *testing.T, e *Engine, runID, stepID, memberID, wt, owns, prompt string) {
	t.Helper()
	res, err := e.Submit(Command{
		ID: "submit-" + stepID, RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: stepID, MemberID: agent.MemberID(memberID),
			Cwd: wt, Worktree: wt, Owns: []string{owns}, Prompt: prompt,
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("提交阻塞步骤 %s 失败: res=%+v err=%v", stepID, res, err)
	}
}

// submitBlockingCoderStep 在指定 run 提交一个会阻塞在 ctx.Done 的写步骤并等它 running。
func submitBlockingCoderStep(t *testing.T, e *Engine, runID, stepID, memberID, wt, owns, prompt string) {
	t.Helper()
	submitCoderStep(t, e, runID, stepID, memberID, wt, owns, prompt)
	waitCond(t, 30*time.Second, "step "+stepID+" running", func() bool {
		return stepByID(e.Projection(), runID, stepID).Status == StepRunning
	})
}

// TestAbandonStopStrictBindingRejectsWrongRunAndStep 覆盖 S1/I5：
//   - 非空未知 RunID、空 RunID、错误/空 StepID、另一 run 的 StepID、与目标 intent 不一致的 TombstoneID 一律拒绝；
//   - 绝不回退 active run 或任意 cancelling/interrupted 步骤（用两个不同会话/成员的 cancelling 步骤做对照：
//     旧实现会因 findRun 回落/步骤扫描误放弃其中一个）；拒绝为 ErrBadCommand（不缓存）且零变更；
//   - 严格绑定后合法路径（正确 RunID+StepID 指向 cancelling 步骤）仍接受并只改目标 run。
func TestAbandonStopStrictBindingRejectsWrongRunAndStep(t *testing.T) {
	envA := newAutoMergeEnv(t, "env-qa-strict-a", nil)
	envB := newAutoMergeEnv(t, "env-qa-strict-b", nil)
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		<-ctx.Done()
		<-release
		return StepResult{Err: ctx.Err(), WriteState: WriteUnknown}, nil
	})
	e, err := NewEngine(Config{Store: st, Runner: runner, MaxRounds: 3})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() {
		_ = e.Close()
		_ = st.Close()
	})
	runA, sidA := envA.runID, "sess-"+envA.runID
	runB, sidB := envB.runID, "sess-"+envB.runID
	startCoderMemberSession(t, e, envA, runA, sidA, "coder.c1")
	startCoderMemberSession(t, e, envB, runB, sidB, "coder.c2")

	const stepA, stepB = "qa-strict-a1", "qa-strict-b1"
	submitBlockingCoderStep(t, e, runA, stepA, "coder.c1", envA.wtPath, "src/a.txt", "A run 等待取消")
	cancelA, err := e.Submit(Command{ID: "qa-strict-cancel-a", RunID: runA, Kind: CmdCancelStep, Payload: mustJSON(CancelPayload{RunID: runA, StepID: stepA})})
	if err != nil || !cancelA.Accepted {
		t.Fatalf("取消 A 失败: res=%+v err=%v", cancelA, err)
	}
	waitCond(t, 30*time.Second, "A step cancelling", func() bool {
		return stepByID(e.Projection(), runA, stepA).Status == StepCancelling
	})
	// B 与 A 不同会话/不同 repo/不同成员，可并发 running 后取消（不同 domain 屏障不互相阻塞）。
	submitBlockingCoderStep(t, e, runB, stepB, "coder.c2", envB.wtPath, "src/b.txt", "B run 等待取消")
	cancelB, err := e.Submit(Command{ID: "qa-strict-cancel-b", RunID: runB, Kind: CmdCancelStep, Payload: mustJSON(CancelPayload{RunID: runB, StepID: stepB})})
	if err != nil || !cancelB.Accepted {
		t.Fatalf("取消 B 失败: res=%+v err=%v", cancelB, err)
	}
	waitCond(t, 30*time.Second, "B step cancelling", func() bool {
		return stepByID(e.Projection(), runB, stepB).Status == StepCancelling
	})
	// 当前 active run 是 B（最后推进版本）；A、B 各有一个 cancelling 步骤。
	beforeA := e.Projection().Runs[runA]
	beforeB := e.Projection().Runs[runB]

	reject := func(label string, cmd Command, wantErr error, wantReasonPart string) {
		t.Helper()
		res, err := e.Submit(cmd)
		if err == nil || !errors.Is(err, ErrBadCommand) {
			t.Fatalf("%s: 必须拒绝并包装 ErrBadCommand（不缓存）: res=%+v err=%v", label, res, err)
		}
		if wantErr != nil && !errors.Is(err, wantErr) {
			t.Fatalf("%s: 应保留 %v: %v", label, wantErr, err)
		}
		if res.Accepted || res.Reason == "" || (wantReasonPart != "" && !strings.Contains(res.Reason, wantReasonPart)) {
			t.Fatalf("%s: 拒绝结果必须有 Accepted=false 与真实 Reason（含 %q）: %+v", label, wantReasonPart, res)
		}
		afterA := e.Projection().Runs[runA]
		afterB := e.Projection().Runs[runB]
		if !reflect.DeepEqual(beforeA, afterA) || !reflect.DeepEqual(beforeB, afterB) {
			t.Fatalf("%s: 拒绝必须零变更（两个 run 都不能被误伤）\nA before=%+v after=%+v\nB before=%+v after=%+v", label, beforeA, afterA, beforeB, afterB)
		}
		if len(afterA.Abandonments) != 0 || len(afterB.Abandonments) != 0 {
			t.Fatalf("%s: 拒绝不得追加 Abandonment: A=%d B=%d", label, len(afterA.Abandonments), len(afterB.Abandonments))
		}
		if _, cached := e.ledger[cmd.ID]; cached {
			t.Fatalf("%s: 严格绑定拒绝不应被缓存进 ledger: %s", label, cmd.ID)
		}
	}
	abandon := func(id, runID, stepID string, extra map[string]any) Command {
		payload := map[string]any{"confirmed": true, "reason": "外部任务已人工接管", "actor": "local-user", "stepId": stepID}
		for k, v := range extra {
			payload[k] = v
		}
		return Command{ID: id, RunID: runID, Kind: CmdAbandonStop, Payload: mustJSON(payload)}
	}
	// 1) 非空未知 RunID + 活动 run（B）的合法 StepID：旧 findRun 回落 active 会误放弃 B；必须拒绝。
	reject("wrong non-empty RunID", abandon("qa-strict-wrong-run", "run-does-not-exist", stepB, nil), ErrNotFound, "")
	// 2) A run + B 的 StepID：旧逻辑找不到 B 会回退扫描 A 的 cancelling 步骤并误放弃 A；必须拒绝。
	reject("step of another run", abandon("qa-strict-other-step-1", runA, stepB, nil), ErrNotFound, "")
	// 3) B run + A 的 StepID：同理不得回退 B 自己的 cancelling 步骤。
	reject("step of another run (reverse)", abandon("qa-strict-other-step-2", runB, stepA, nil), ErrNotFound, "")
	// 4) 不存在的 StepID：保留“找不到要放弃”原因子串（workbench cards_test 依赖），不得回退到 cancelling 步骤。
	reject("missing step", abandon("qa-strict-missing-step", runA, "no-such-step", nil), ErrNotFound, "找不到要放弃")
	// 5) 空 RunID / 空 StepID 一并拒绝（与 questions.answer 对称；全仓调用方均显式传两者）。
	reject("empty RunID", abandon("qa-strict-empty-run", "", stepA, nil), nil, "RunID")
	reject("empty StepID", abandon("qa-strict-empty-step", runA, "", nil), nil, "StepID")
	// 6) payload.TombstoneID 与目标步骤 intent 不一致 → 拒绝（不得把另一 intent/墓碑当目标）。
	reject("foreign tombstone id", abandon("qa-strict-foreign-ts", runA, stepA, map[string]any{"tombstoneId": "scope-some-other-step"}), nil, "TombstoneID")

	// 合法路径：正确 RunID+StepID 的 cancelling 步骤仍接受；只改 A，B 不受影响。
	legal := abandon("qa-strict-legal", runA, stepA, nil)
	lres, lerr := e.Submit(legal)
	if lerr != nil || !lres.Accepted || lres.Status != "abandoned" || lres.StepID != stepA || lres.RunID != runA {
		t.Fatalf("合法 stop.abandon 应接受并只指向 runA/stepA: res=%+v err=%v", lres, lerr)
	}
	p := e.Projection()
	ra, rb := p.Runs[runA], p.Runs[runB]
	if len(ra.Abandonments) != 1 || ra.Abandonments[0].StepID != stepA || ra.Steps[stepA].Status != StepAbandoned {
		t.Fatalf("合法放弃后 runA 应有唯一 Abandonment 且 step 转 abandoned: %+v step=%+v", ra.Abandonments, ra.Steps[stepA])
	}
	if len(rb.Abandonments) != 0 || rb.Steps[stepB].Status != StepCancelling {
		t.Fatalf("合法放弃 runA 不得影响 runB: ab=%+v step=%+v", rb.Abandonments, rb.Steps[stepB])
	}
	if ts, ok, terr := e.scopes.Tombstone(scopeIntentID(e.runs[runA].Steps[stepA])); terr != nil || !ok || ts.Phase != ScopePhaseAbandoned {
		t.Fatalf("runA 的 scope 墓碑应为 abandoned: ts=%+v ok=%v err=%v", ts, ok, terr)
	}
	if ts, ok, terr := e.scopes.Tombstone(scopeIntentID(e.runs[runB].Steps[stepB])); terr != nil || !ok || ts.Phase != ScopePhaseCancelling {
		t.Fatalf("runB 的 scope 墓碑应保持 cancelling: ts=%+v ok=%v err=%v", ts, ok, terr)
	}
}

// TestAbandonStopRejectsNonAbandonableTargets 覆盖 S2：handler 的“可放弃”状态门槛。
//   - done 步骤：拒绝且不改 tombstone（其后只读步骤仍可调度，验证写域未被永久阻断）；
//   - 已证实停止的 cancelled（及 cancelling 期间收齐完整 StopFacts 的 TOCTOU 窗口）：拒绝，tombstone 保持可放行；
//   - 已 abandoned（Running 放弃后）或已有 Abandonment（cancelled 未证实放弃后）重复放弃：拒绝且不追加；
//   - queued-cancel（从未启动、WriteNone）：拒绝；
//   - 合法：Running 直接放弃、cancelled 未证实、interrupted（重启中断）仍接受（保留既有更宽 handler 语义）。
func TestAbandonStopRejectsNonAbandonableTargets(t *testing.T) {
	t.Run("done_step_rejected_and_readonly_continuation_still_schedulable", func(t *testing.T) {
		env := newAutoMergeEnv(t, "env-qa-gate-done", nil)
		runner := &scriptedRunner{}
		runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			return StepResult{SessionID: spec.BackendSessionID, Final: "done " + spec.ID, ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		}
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		runID := env.runID
		const stepID = "qa-gate-done-s1"
		submitCoderStep(t, e, runID, stepID, "coder.c1", env.wtPath, "src/a.txt", "完成后被误放弃")
		waitCardStepDone(t, e, runID, stepID)
		step := e.runs[runID].Steps[stepID]
		tsBefore, ok, terr := e.scopes.Tombstone(scopeIntentID(step))
		if terr != nil || !ok {
			t.Fatalf("前置：done 步骤应有 scope 墓碑: ok=%v err=%v", ok, terr)
		}
		if !allTombstoneKeysReleased(tsBefore) {
			t.Fatalf("前置：done 步骤（WriteNone）应已释放全部写键（或已 settled），实际 phase=%s released=%v", tsBefore.Phase, tsBefore.ReleasedScopes)
		}
		beforeRun := e.Projection().Runs[runID]
		beforeEvents, _ := e.Store().ReadEvents(runID)
		res, err := e.Submit(Command{
			ID: "qa-gate-done-abandon", RunID: runID, Kind: CmdAbandonStop,
			Payload: mustJSON(ConfirmAbandon{Confirmed: true, Reason: "误放弃已完成步骤", Actor: "local-user", StepID: stepID}),
		})
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" || res.Reason == "" ||
			!strings.Contains(res.Reason, "已不可放弃") {
			t.Fatalf("done 步骤必须被可放弃门槛拒绝: res=%+v err=%v", res, err)
		}
		if _, cached := e.ledger["qa-gate-done-abandon"]; cached {
			t.Fatal("状态门槛拒绝不应被缓存进 ledger")
		}
		p := e.Projection()
		if !reflect.DeepEqual(beforeRun, p.Runs[runID]) {
			t.Fatalf("done 步骤拒绝不得改 run: before=%+v after=%+v", beforeRun, p.Runs[runID])
		}
		if ts, ok, terr := e.scopes.Tombstone(scopeIntentID(step)); terr != nil || !ok || ts.Phase == ScopePhaseAbandoned || !allTombstoneKeysReleased(ts) {
			t.Fatalf("done 步骤拒绝不得把已释放写键的 tombstone 改为 abandoned: ts=%+v ok=%v err=%v", ts, ok, terr)
		}
		if afterEvents, _ := e.Store().ReadEvents(runID); len(afterEvents.Records) != len(beforeEvents.Records) {
			t.Fatalf("done 步骤拒绝不得写事件: before=%d after=%d", len(beforeEvents.Records), len(afterEvents.Records))
		}
		if countAbandonFeed(t, e, runID, stepID) != 0 {
			t.Fatal("done 步骤拒绝不得写放弃 feed")
		}
		// 关键回归：其后只读步骤仍可调度（若 tombstone 被旧实现改为 abandoned，canAdmit 会以“存在未证实停止 tombstone”永久阻断）。
		review, err := e.Submit(Command{
			ID: "qa-gate-done-review", RunID: runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{
				RunID: runID, StepID: "qa-gate-done-review", MemberID: "reviewer.main",
				Cwd: env.repo, Worktree: env.repo, Kind: StepKindContinue, ReadOnly: true,
				Prompt: "完成后只读复核",
				ActionPlan: agent.ActionPlan{
					ID: "ap-qa-gate-done-review", MemberID: "reviewer.main",
					WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"},
				},
			}),
		})
		if err != nil || !review.Accepted {
			t.Fatalf("提交只读复核步骤失败: res=%+v err=%v", review, err)
		}
		waitCardStepDone(t, e, runID, "qa-gate-done-review")
	})

	t.Run("proven_stopped_cancelled_rejected", func(t *testing.T) {
		env := newAutoMergeEnv(t, "env-qa-gate-proven", nil)
		release := make(chan struct{})
		var releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(release) })
		const provenStepID = "qa-gate-proven-s1"
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			if spec.ID == provenStepID {
				<-ctx.Done()
				<-release
				return StepResult{Err: ctx.Err(), WriteState: WriteNone, StopFacts: provenStop()}, nil
			}
			return StepResult{SessionID: spec.BackendSessionID, Final: "done", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		})
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		runID := env.runID
		submitBlockingCoderStep(t, e, runID, provenStepID, "coder.c1", env.wtPath, "src/a.txt", "取消后回报完整停止事实")
		cancelRes, err := e.Submit(Command{ID: "qa-gate-proven-cancel", RunID: runID, Kind: CmdCancelStep, Payload: mustJSON(CancelPayload{RunID: runID, StepID: provenStepID})})
		if err != nil || !cancelRes.Accepted {
			t.Fatalf("取消失败: res=%+v err=%v", cancelRes, err)
		}
		releaseOnce.Do(func() { close(release) }) // Runner 返回 provenStop() + WriteNone
		waitCond(t, 30*time.Second, "proven step cancelled", func() bool {
			s := stepByID(e.Projection(), runID, provenStepID)
			return s.Status == StepCancelled && s.StopFacts != nil && s.StopFacts.ProvenStopped()
		})
		step := e.runs[runID].Steps[provenStepID]
		if step.WriteState != WriteNone || step.StopFacts == nil || !step.StopFacts.ProvenStopped() {
			t.Fatalf("前置：应为已证实停止（ProvenStopped + WriteNone）: write=%q facts=%+v", step.WriteState, step.StopFacts)
		}
		tsBefore, ok, terr := e.scopes.Tombstone(scopeIntentID(step))
		if terr != nil || !ok {
			t.Fatalf("前置：应有 scope 墓碑: ok=%v err=%v", ok, terr)
		}
		if tsBefore.Phase == ScopePhaseAbandoned {
			t.Fatalf("前置：已证实停止的墓碑不应已是 abandoned: %+v", tsBefore)
		}
		if !allTombstoneKeysReleased(tsBefore) {
			t.Fatalf("前置：完整 StopFacts + TryReleaseScope 后墓碑写键应已全部释放: phase=%s released=%v", tsBefore.Phase, tsBefore.ReleasedScopes)
		}
		beforeRun := e.Projection().Runs[runID]
		beforeEvents, _ := e.Store().ReadEvents(runID)
		res, err := e.Submit(Command{
			ID: "qa-gate-proven-abandon", RunID: runID, Kind: CmdAbandonStop,
			Payload: mustJSON(ConfirmAbandon{Confirmed: true, Reason: "停止已证实仍尝试放弃", Actor: "local-user", StepID: provenStepID}),
		})
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" ||
			!strings.Contains(res.Reason, "已证实停止") {
			t.Fatalf("已证实停止的 cancelled 步骤必须拒绝放弃（含 TOCTOU 窗口）: res=%+v err=%v", res, err)
		}
		if _, cached := e.ledger["qa-gate-proven-abandon"]; cached {
			t.Fatal("已证实停止拒绝不应被缓存进 ledger")
		}
		p := e.Projection()
		if !reflect.DeepEqual(beforeRun, p.Runs[runID]) {
			t.Fatalf("已证实停止拒绝不得改 run: before=%+v after=%+v", beforeRun, p.Runs[runID])
		}
		tsAfter, ok, terr := e.scopes.Tombstone(scopeIntentID(step))
		if terr != nil || !ok || tsAfter.Phase != tsBefore.Phase {
			t.Fatalf("已证实停止拒绝不得改 tombstone 阶段: before=%s after=%s ok=%v err=%v", tsBefore.Phase, tsAfter.Phase, ok, terr)
		}
		if afterEvents, _ := e.Store().ReadEvents(runID); len(afterEvents.Records) != len(beforeEvents.Records) {
			t.Fatalf("已证实停止拒绝不得写事件: before=%d after=%d", len(beforeEvents.Records), len(afterEvents.Records))
		}
		if countAbandonFeed(t, e, runID, provenStepID) != 0 {
			t.Fatal("已证实停止拒绝不得写放弃 feed")
		}
		// 写域未被永久阻断：随后只读复核步骤仍能调度完成（旧实现会把它永久挡住）。
		review, err := e.Submit(Command{
			ID: "qa-gate-proven-review", RunID: runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{
				RunID: runID, StepID: "qa-gate-proven-review", MemberID: "reviewer.main",
				Cwd: env.repo, Worktree: env.repo, Kind: StepKindContinue, ReadOnly: true,
				Prompt: "已证实停止后只读复核",
				ActionPlan: agent.ActionPlan{
					ID: "ap-qa-gate-proven-review", MemberID: "reviewer.main",
					WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"},
				},
			}),
		})
		if err != nil || !review.Accepted {
			t.Fatalf("提交只读复核步骤失败: res=%+v err=%v", review, err)
		}
		waitCardStepDone(t, e, runID, "qa-gate-proven-review")
	})

	t.Run("repeat_after_abandon_on_running_rejected", func(t *testing.T) {
		env := newAutoMergeEnv(t, "env-qa-gate-repeat-run", nil)
		release := make(chan struct{})
		var releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(release) })
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			<-ctx.Done()
			<-release
			return StepResult{Err: ctx.Err(), WriteState: WriteUnknown}, nil
		})
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		runID := env.runID
		const stepID = "qa-gate-repeat-run-s1"
		submitBlockingCoderStep(t, e, runID, stepID, "coder.c1", env.wtPath, "src/a.txt", "运行中直接放弃")
		// 合法保留：对尚未请求取消的 Running 步骤直接 stop.abandon 仍接受（workbench 既有契约）。
		first, err := e.Submit(Command{
			ID: "qa-gate-repeat-run-ab1", RunID: runID, Kind: CmdAbandonStop,
			Payload: mustJSON(ConfirmAbandon{Confirmed: true, Reason: "直接放弃运行中步骤", Actor: "local-user", StepID: stepID}),
		})
		if err != nil || !first.Accepted || first.Status != "abandoned" {
			t.Fatalf("Running 步骤直接放弃应被接受（handler 保持较宽语义）: res=%+v err=%v", first, err)
		}
		p := e.Projection()
		if p.Runs[runID].Steps[stepID].Status != StepAbandoned || len(p.Runs[runID].Abandonments) != 1 {
			t.Fatalf("前置：Running 放弃后应为 abandoned 且有 1 条 Abandonment: %+v", p.Runs[runID].Abandonments)
		}
		beforeRun := p.Runs[runID]
		beforeEvents, _ := e.Store().ReadEvents(runID)
		feedCount := countAbandonFeed(t, e, runID, stepID)
		tsBefore, _, _ := e.scopes.Tombstone(scopeIntentID(e.runs[runID].Steps[stepID]))
		second, err := e.Submit(Command{
			ID: "qa-gate-repeat-run-ab2", RunID: runID, Kind: CmdAbandonStop,
			Payload: mustJSON(ConfirmAbandon{Confirmed: true, Reason: "重复放弃", Actor: "local-user", StepID: stepID}),
		})
		if err == nil || !errors.Is(err, ErrBadCommand) || second.Accepted || second.Status != "rejected" || !strings.Contains(second.Reason, "abandoned") {
			t.Fatalf("已 abandoned 步骤的重复放弃必须拒绝: res=%+v err=%v", second, err)
		}
		if _, cached := e.ledger["qa-gate-repeat-run-ab2"]; cached {
			t.Fatal("重复放弃拒绝不应被缓存进 ledger")
		}
		p2 := e.Projection()
		if !reflect.DeepEqual(beforeRun, p2.Runs[runID]) {
			t.Fatalf("重复放弃拒绝不得改 run: before=%+v after=%+v", beforeRun, p2.Runs[runID])
		}
		if afterEvents, _ := e.Store().ReadEvents(runID); len(afterEvents.Records) != len(beforeEvents.Records) {
			t.Fatalf("重复放弃拒绝不得写事件: before=%d after=%d", len(beforeEvents.Records), len(afterEvents.Records))
		}
		if got := countAbandonFeed(t, e, runID, stepID); got != feedCount || got != 1 {
			t.Fatalf("重复放弃拒绝不得追加放弃 feed: before=%d after=%d", feedCount, got)
		}
		if tsAfter, _, _ := e.scopes.Tombstone(scopeIntentID(e.runs[runID].Steps[stepID])); tsAfter.Phase != tsBefore.Phase {
			t.Fatalf("重复放弃拒绝不得改 tombstone: before=%s after=%s", tsBefore.Phase, tsAfter.Phase)
		}
	})

	t.Run("repeat_after_abandon_on_cancelled_unproven_rejected", func(t *testing.T) {
		env := newAutoMergeEnv(t, "env-qa-gate-repeat-cancel", nil)
		release := make(chan struct{})
		var releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(release) })
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			<-ctx.Done()
			<-release
			return StepResult{Err: ctx.Err(), WriteState: WriteUnknown}, nil
		})
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		runID := env.runID
		const stepID = "qa-gate-repeat-cancel-s1"
		submitBlockingCoderStep(t, e, runID, stepID, "coder.c1", env.wtPath, "src/a.txt", "未证实停止后放弃")
		if _, err := e.Submit(Command{ID: "qa-gate-repeat-cancel-cancel", RunID: runID, Kind: CmdCancelStep, Payload: mustJSON(CancelPayload{RunID: runID, StepID: stepID})}); err != nil {
			t.Fatalf("取消失败: %v", err)
		}
		releaseOnce.Do(func() { close(release) })
		waitCond(t, 30*time.Second, "cancelled unproven", func() bool {
			return stepByID(e.Projection(), runID, stepID).Status == StepCancelled
		})
		first, err := e.Submit(Command{
			ID: "qa-gate-repeat-cancel-ab1", RunID: runID, Kind: CmdAbandonStop,
			Payload: mustJSON(ConfirmAbandon{Confirmed: true, Reason: "取消后仍无停止事实，放弃等待", Actor: "local-user", StepID: stepID}),
		})
		if err != nil || !first.Accepted || first.Status != "abandoned" {
			t.Fatalf("取消未证实停止步骤应可放弃: res=%+v err=%v", first, err)
		}
		beforeRun := e.Projection().Runs[runID]
		if beforeRun.Steps[stepID].Status != StepCancelled || len(beforeRun.Abandonments) != 1 {
			t.Fatalf("前置：cancelled 未证实放弃后 step 仍 cancelled、Abandonment=1: %+v", beforeRun.Abandonments)
		}
		second, err := e.Submit(Command{
			ID: "qa-gate-repeat-cancel-ab2", RunID: runID, Kind: CmdAbandonStop,
			Payload: mustJSON(ConfirmAbandon{Confirmed: true, Reason: "重复放弃", Actor: "local-user", StepID: stepID}),
		})
		if err == nil || !errors.Is(err, ErrBadCommand) || second.Accepted || second.Status != "rejected" || !strings.Contains(second.Reason, "Abandonment") {
			t.Fatalf("已有 Abandonment 的步骤重复放弃必须拒绝: res=%+v err=%v", second, err)
		}
		p2 := e.Projection()
		if !reflect.DeepEqual(beforeRun, p2.Runs[runID]) {
			t.Fatalf("重复放弃拒绝不得改 run: before=%+v after=%+v", beforeRun, p2.Runs[runID])
		}
		if got := countAbandonFeed(t, e, runID, stepID); got != 1 {
			t.Fatalf("重复放弃拒绝不得追加放弃 feed: %d", got)
		}
	})

	t.Run("queued_cancel_rejected", func(t *testing.T) {
		env := newAutoMergeEnv(t, "env-qa-gate-queued", nil)
		release := make(chan struct{})
		var releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(release) })
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			<-ctx.Done()
			<-release
			return StepResult{Err: ctx.Err(), WriteState: WriteUnknown}, nil
		})
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
		runID := env.runID
		const runA, queuedB = "qa-gate-queued-a", "qa-gate-queued-b"
		submitBlockingCoderStep(t, e, runID, runA, "coder.c1", env.wtPath, "src/a.txt", "占住 coder.c1")
		// B 同成员 → 排队在 runA 之后，从未启动。
		bres, err := e.Submit(Command{
			ID: "qa-gate-queued-submit-b", RunID: runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{
				RunID: runID, StepID: queuedB, MemberID: "coder.c1",
				Cwd: env.wtPath, Worktree: env.wtPath, Owns: []string{"src/b.txt"}, Prompt: "排队步骤",
			}),
		})
		if err != nil || !bres.Accepted {
			t.Fatalf("提交排队步骤失败: res=%+v err=%v", bres, err)
		}
		waitCond(t, 30*time.Second, "queued step B", func() bool {
			return stepByID(e.Projection(), runID, queuedB).Status == StepQueued
		})
		if _, err := e.Submit(Command{ID: "qa-gate-queued-cancel-b", RunID: runID, Kind: CmdCancelStep, Payload: mustJSON(CancelPayload{RunID: runID, StepID: queuedB})}); err != nil {
			t.Fatalf("取消排队步骤失败: %v", err)
		}
		waitCond(t, 30*time.Second, "queued step B cancelled", func() bool {
			return stepByID(e.Projection(), runID, queuedB).Status == StepCancelled
		})
		step := e.runs[runID].Steps[queuedB]
		if !step.StartedAt.IsZero() || step.WriteState != WriteNone {
			t.Fatalf("前置：排队取消应为从未启动 + WriteNone: started=%v write=%q", step.StartedAt, step.WriteState)
		}
		beforeRun := e.Projection().Runs[runID]
		res, err := e.Submit(Command{
			ID: "qa-gate-queued-abandon", RunID: runID, Kind: CmdAbandonStop,
			Payload: mustJSON(ConfirmAbandon{Confirmed: true, Reason: "排队取消后尝试放弃", Actor: "local-user", StepID: queuedB}),
		})
		if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Status != "rejected" || !strings.Contains(res.Reason, "排队取消") {
			t.Fatalf("排队取消（从未启动）不得被放弃: res=%+v err=%v", res, err)
		}
		if !reflect.DeepEqual(beforeRun, e.Projection().Runs[runID]) {
			t.Fatalf("排队取消拒绝不得改 run: before=%+v after=%+v", beforeRun, e.Projection().Runs[runID])
		}
		if countAbandonFeed(t, e, runID, queuedB) != 0 {
			t.Fatal("排队取消拒绝不得写放弃 feed")
		}
	})

	t.Run("interrupted_step_still_accepted", func(t *testing.T) {
		env := newAutoMergeEnv(t, "env-qa-gate-interrupted", nil)
		root := t.TempDir()
		st, err := store.Open(root)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			<-ctx.Done()
			return StepResult{Err: ctx.Err(), WriteState: WriteUnknown}, nil
		})
		e, err := NewEngine(Config{Store: st, Runner: runner, MaxRounds: 3})
		if err != nil {
			_ = st.Close()
			t.Fatalf("NewEngine: %v", err)
		}
		runID := env.runID
		sid := "sess-" + runID
		fr, bindings := defaultTestRoles(t, "c1")
		for i := range bindings {
			bindings[i].Cwd = env.wtPath
		}
		started, err := e.Submit(Command{
			ID: "start-" + runID, SessionID: sid, Kind: CmdSessionStart,
			Payload: mustJSON(StartSessionPayload{
				RunID: runID, Dir: env.repo, Cwd: env.wtPath, Repo: env.repo,
				DefaultRole: "coder", GroupName: "grp-" + runID,
				WorkMerge: "manual", MergeConfig: "manual", MaxRounds: 3,
				FrozenRules: agent.FrozenRules{ID: "fr-" + runID, Merge: "manual", Roles: fr},
				Bindings:    bindings,
			}),
		})
		if err != nil || !started.Accepted {
			t.Fatalf("start failed: res=%+v err=%v", started, err)
		}
		const stepID = "qa-gate-interrupted-s1"
		submitBlockingCoderStep(t, e, runID, stepID, "coder.c1", env.wtPath, "src/a.txt", "重启中断前运行中")
		// Close 取消 Runner 但 loop 已停，终结事件不被归约：磁盘仍是 running；重开时 loadFromDisk 归为 interrupted。
		if err := e.Close(); err != nil {
			t.Fatalf("Close engine: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close store: %v", err)
		}
		st2, err := store.Open(root)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		calls := 0
		e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
			calls++
			return StepResult{}, fmt.Errorf("重开后不得自动调用模型")
		}), MaxRounds: 3})
		if err != nil {
			_ = st2.Close()
			t.Fatalf("NewEngine after reopen: %v", err)
		}
		t.Cleanup(func() {
			_ = e2.Close()
			_ = st2.Close()
		})
		p := e2.Projection()
		step := stepByID(p, runID, stepID)
		if step.Status != StepInterrupted {
			t.Fatalf("前置：重开后 running 步骤应为 interrupted: %q", step.Status)
		}
		// 卡片 claims 仍保守：interrupted 无真实取消请求/墓碑 → disabled。
		if card, ok := cardByID(p.Cards, "card-abandon-"+runID+"-"+stepID); !ok || card.Abandon == nil || len(card.Actions) != 1 || card.Actions[0].Enabled {
			t.Fatalf("interrupted 卡动作应 disabled（handler 比卡片宽）: ok=%v actions=%+v", ok, card.Actions)
		}
		// handler 保持较宽语义：interrupted 仍可显式放弃（不要求 CancelRequested/tombstone cancelling）。
		res, err := e2.Submit(Command{
			ID: "qa-gate-interrupted-abandon", RunID: runID, Kind: CmdAbandonStop,
			Payload: mustJSON(ConfirmAbandon{Confirmed: true, Reason: "重启中断后人工放弃等待", Actor: "local-user", StepID: stepID}),
		})
		if err != nil || !res.Accepted || res.Status != "abandoned" || res.StepID != stepID {
			t.Fatalf("interrupted 步骤的合法放弃应被接受: res=%+v err=%v", res, err)
		}
		p2 := e2.Projection()
		if p2.Runs[runID].Steps[stepID].Status != StepAbandoned || len(p2.Runs[runID].Abandonments) != 1 {
			t.Fatalf("interrupted 放弃后应为 abandoned + 1 条 Abandonment: step=%+v ab=%+v", p2.Runs[runID].Steps[stepID].Status, p2.Runs[runID].Abandonments)
		}
		if ts, ok, terr := e2.scopes.Tombstone(scopeIntentID(e2.runs[runID].Steps[stepID])); terr != nil || !ok || ts.Phase != ScopePhaseAbandoned {
			t.Fatalf("interrupted 放弃后 tombstone 应为 abandoned 且保留: ts=%+v ok=%v err=%v", ts, ok, terr)
		}
		if calls != 0 {
			t.Fatalf("interrupted 放弃路径不得调用 Runner: %d", calls)
		}
	})
}

// countAbandonFeed 统计 run feed 中该步骤的放弃 system 消息条数。
func countAbandonFeed(t *testing.T, e *Engine, runID, stepID string) int {
	t.Helper()
	msgs, err := e.feed.Read(runID)
	if err != nil {
		t.Fatalf("read feed: %v", err)
	}
	n := 0
	for _, m := range msgs {
		if strings.HasPrefix(m.ID, "feed-system-abandon-"+stepID+"-") {
			n++
		}
	}
	return n
}
