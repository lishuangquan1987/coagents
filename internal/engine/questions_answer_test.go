package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/roles"
	"coagents/internal/store"
)

// answerQuestionsRoles 构造只读（或按 sandbox 指定的可写）analyst 主成员：只允许写 outbox/questions.json。
// sandbox 参数用于生成“可写成员也能拿到 pending 问题”的真实场景（验证回答成员必须是只读角色）。
func answerQuestionsRoles(t *testing.T, cwd, sandbox string) ([]agent.FrozenRole, []agent.SessionBinding) {
	t.Helper()
	rt, err := roles.Parse([]byte(fmt.Sprintf(`
id = "analyst"
name = "需求分析师"
sandbox = %q
approval = "never"
schema = "none"
owns = ["outbox/questions.json"]
prompt = "你是需求分析师，需要澄清时写入 outbox/questions.json。"
[[member]]
id = "analyst"
agent = "dsh"
`, sandbox)))
	if err != nil {
		t.Fatalf("parse analyst role: %v", err)
	}
	fr, err := roles.Freeze(rt)
	if err != nil {
		t.Fatalf("freeze analyst role: %v", err)
	}
	bindings := make([]agent.SessionBinding, 0, len(fr))
	for _, r := range fr {
		bindings = append(bindings, agent.SessionBinding{
			Member: r.Member, AgentID: r.AgentID, Driver: "dsh",
			SessionID: agent.SessionID("backend-" + string(r.Member)),
			Cwd:       cwd, ModelObserved: agent.ModelObserved{EntryVersion: "v1.0.0"},
		})
	}
	return fr, bindings
}

// startQuestionAnswerSession 用真实 session.start 建立只读（或 sandbox 指定）analyst 会话；
// 可带权威 handoff 与首条输入（首条输入会创建只读 initial 步骤）。
func startQuestionAnswerSession(t *testing.T, e *Engine, env *autoMergeEnv, sid, runID, sandbox string, handoff map[string][]byte, input string) CommandResult {
	t.Helper()
	fr, bindings := answerQuestionsRoles(t, env.wtPath, sandbox)
	p := StartSessionPayload{
		RunID: runID, Dir: env.repo, Cwd: env.wtPath, Repo: env.repo,
		DefaultRole: "analyst", GroupName: "grp-" + runID,
		WorkMerge: "manual", MergeConfig: "manual", MaxRounds: 3,
		FrozenRules: agent.FrozenRules{ID: "fr-" + runID, Merge: "manual", Roles: fr},
		Bindings:    bindings, Handoff: handoff,
	}
	if input != "" {
		p.UserInput = input
		p.MemberID = "analyst.analyst"
	}
	res, err := e.Submit(Command{ID: "start-" + runID, SessionID: sid, Kind: CmdSessionStart, Payload: mustJSON(p)})
	if err != nil || !res.Accepted {
		t.Fatalf("start question session %s failed: res=%+v err=%v", runID, res, err)
	}
	return res
}

// writeOutboxQuestions 在真实成员 worktree 的 outbox 写入 questions.json（不提交、不调用 Git）。
func writeOutboxQuestions(spec StepSpec, raw string) error {
	dir := filepath.Join(spec.Cwd, ".coagents", "outbox", string(spec.MemberID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "questions.json"), []byte(raw), 0o644)
}

// questionStepSuccess 返回无包只读步骤的正常结果（WriteState=none，表示未发生代码写入）。
func questionStepSuccess(spec StepSpec, final string) StepResult {
	sid := spec.BackendSessionID
	if sid == "" {
		sid = "backend-" + string(spec.MemberID)
	}
	return StepResult{SessionID: sid, Final: final, ExitCode: 0, Delivered: true, WriteState: WriteNone}
}

// findFeedMessage 按 ID 从真实 feed.jsonl 读取消息；找不到返回 ok=false。
func findFeedMessage(t *testing.T, e *Engine, runID, id string) (Message, bool) {
	t.Helper()
	msgs, err := e.feed.Read(runID)
	if err != nil {
		t.Fatalf("read feed %s: %v", runID, err)
	}
	for _, m := range msgs {
		if m.ID == id {
			return m, true
		}
	}
	return Message{}, false
}

// answerCommand 构造一条 questions.answer 命令（payload 走真实 JSON 编码，锁住 requestId/digest/answers 契约）。
func answerCommand(t *testing.T, id, sid, runID, requestID, digest string, answers map[string]string) Command {
	t.Helper()
	return Command{
		ID: id, SessionID: sid, RunID: runID, Kind: CmdQuestionAnswer,
		Payload: mustJSON(QuestionAnswerPayload{RequestID: requestID, Digest: digest, Answers: answers}),
	}
}

// TestQuestionAnswerBoundToRequestDigestAndValidatesBlocking 覆盖 §6 P4b Engine 首行：
// 错 RunID/RequestID/Digest、未知 key、缺 blocking、非法 option、superseded → 拒绝且零变更；
// 合法 → answered + 唯一 KindAnswer feed + 同 run 同成员只读 StepKindContinue（同 session/绑定/worktree/handoff、
// 无新 run、不耗 rounds）；续步由 Runner 完成后新问题批次 supersede 旧 pending；重开后 Questions 持久且可答。
func TestQuestionAnswerBoundToRequestDigestAndValidatesBlocking(t *testing.T) {
	const (
		runID = "run-qa-bind"
		sid   = "sess-run-qa-bind"
	)
	raw1 := `{"questions":[{"id":"Q-1","text":"是否保留旧导入格式？","options":["保留","不保留"],"blocking":true},{"id":"Q-2","text":"补充说明（可空）","options":[],"blocking":false}]}`
	raw2 := `{"questions":[{"id":"Q-3","text":"第二批：还有其他要求吗？","options":[],"blocking":false}]}`
	env := newAutoMergeEnv(t, "env-qa-bind", nil)
	root := t.TempDir()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.WorkPackageID != "" || !spec.ReadOnly {
			return StepResult{Err: fmt.Errorf("questions runner 只允许无包只读步骤: pkg=%q readonly=%v", spec.WorkPackageID, spec.ReadOnly), ExitCode: 1, WriteState: WriteUnknown}, nil
		}
		raw := raw1
		if call >= 2 {
			raw = raw2
		}
		if err := writeOutboxQuestions(spec, raw); err != nil {
			return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
		}
		return questionStepSuccess(spec, "已处理 questions.json"), nil
	}
	e, st := newCardsEngine(t, root, runner)
	handoff := map[string][]byte{"spec.md": []byte("# 权威 handoff：回答后继续执行既有任务\n")}
	first := startQuestionAnswerSession(t, e, env, sid, runID, "read-only", handoff, "请先澄清需求")
	questionStepID := first.StepID
	waitCardStepDone(t, e, runID, questionStepID)

	p := e.Projection()
	if len(p.Runs) != 1 || len(p.Runs[runID].Questions) != 1 {
		t.Fatalf("前置：应只有 1 个 run、1 个问题请求: runs=%d questions=%+v", len(p.Runs), p.Runs[runID].Questions)
	}
	req := p.Runs[runID].Questions[0]
	if req.Status != questionPending || !req.Blocking || req.MemberID != "analyst.analyst" || req.StepID != questionStepID {
		t.Fatalf("前置 pending 请求字段不符: %+v", req)
	}
	// P4b claims：pending、只读成员、run 空闲 → CanAnswer=true，唯一 enabled answer 动作。
	qc, ok := cardByID(p.Cards, "card-"+req.ID)
	if !ok || qc.Question == nil || !qc.Question.CanAnswer || qc.Question.AnswerReason != "" ||
		len(qc.Actions) != 1 || qc.Actions[0].Action != CardActionAnswer || !qc.Actions[0].Enabled || qc.Actions[0].Dangerous {
		t.Fatalf("前置 pending 卡应为可回答 claims: %+v actions=%+v", qc.Question, qc.Actions)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// 每个拒绝都必须 Accepted=false、ErrBadCommand（不缓存假失败），并且 run/cards/feed/runner 全部零变更。
	assertRejected := func(label string, cmd Command, alsoIs ...error) {
		t.Helper()
		before := e.Projection()
		beforeMsgs, rerr := e.feed.Read(runID)
		if rerr != nil {
			t.Fatalf("%s: 读前置 feed: %v", label, rerr)
		}
		beforeCalls := len(runner.snapshotCalls())
		beforeEvents, everr := e.Store().ReadEvents(runID)
		if everr != nil {
			t.Fatalf("%s: 读前置事件: %v", label, everr)
		}
		res, err := e.Submit(cmd)
		if err == nil {
			t.Fatalf("%s: 应拒绝，实际成功: %+v", label, res)
		}
		if !errors.Is(err, ErrBadCommand) {
			t.Fatalf("%s: 拒绝必须包装 ErrBadCommand（避免永久缓存假失败）: %v", label, err)
		}
		for _, target := range alsoIs {
			if !errors.Is(err, target) {
				t.Fatalf("%s: 拒绝应保留真实原因 %v: %v", label, target, err)
			}
		}
		if res.Accepted || res.Reason == "" {
			t.Fatalf("%s: 拒绝结果必须 Accepted=false 且有真实 Reason: %+v", label, res)
		}
		after := e.Projection()
		if !reflect.DeepEqual(before.Runs[runID], after.Runs[runID]) {
			t.Fatalf("%s: 拒绝不得改动 run 状态\nbefore=%+v\nafter=%+v", label, before.Runs[runID], after.Runs[runID])
		}
		if !reflect.DeepEqual(before.Cards, after.Cards) {
			t.Fatalf("%s: 拒绝不得改动卡片 claims: before=%+v after=%+v", label, before.Cards, after.Cards)
		}
		if before.Version != after.Version {
			t.Fatalf("%s: 拒绝不得推进版本: before=%d after=%d", label, before.Version, after.Version)
		}
		if afterMsgs, _ := e.feed.Read(runID); len(afterMsgs) != len(beforeMsgs) {
			t.Fatalf("%s: 拒绝不得写 feed: before=%d after=%d", label, len(beforeMsgs), len(afterMsgs))
		}
		if gotCalls := len(runner.snapshotCalls()); gotCalls != beforeCalls {
			t.Fatalf("%s: 拒绝不得启动 Runner: before=%d after=%d", label, beforeCalls, gotCalls)
		}
		afterEvents, _ := e.Store().ReadEvents(runID)
		if len(afterEvents.Records) != len(beforeEvents.Records) {
			t.Fatalf("%s: 拒绝不得写事件: before=%d after=%d", label, len(beforeEvents.Records), len(afterEvents.Records))
		}
		if _, cached := e.ledger[cmd.ID]; cached {
			t.Fatalf("%s: 确定性拒绝不应进入持久 ledger（否则同 ID 重试会永久失败）: %s", label, cmd.ID)
		}
	}
	// 选项按 helper 的 trim 语义比较（" 保留 " 可匹配选项 "保留"），但保存/写入 feed 保留原文不 trim。
	validAnswers := map[string]string{"Q-1": " 保留 ", "Q-2": "原文  两空格\n第二行"}
	validPayload := func() QuestionAnswerPayload {
		return QuestionAnswerPayload{RequestID: req.ID, Digest: req.Digest, Answers: validAnswers}
	}
	withPayload := func(id string, mutate func(*QuestionAnswerPayload)) Command {
		p := validPayload()
		mutate(&p)
		return Command{ID: id, SessionID: sid, RunID: runID, Kind: CmdQuestionAnswer, Payload: mustJSON(p)}
	}

	// 1) RunID 必须严格绑定：为空不得回落 active run；错误 RunID 明确 ErrNotFound。
	emptyRunCmd := withPayload("qa-bad-no-run", func(*QuestionAnswerPayload) {})
	emptyRunCmd.RunID = ""
	assertRejected("空 RunID（严格绑定）", emptyRunCmd)
	wrongRunCmd := withPayload("qa-bad-run", func(*QuestionAnswerPayload) {})
	wrongRunCmd.RunID = "run-does-not-exist"
	assertRejected("错误 RunID", wrongRunCmd, ErrNotFound)

	// 2) RequestID 必须非空且属于该 run；摘要必须等于持久化 req.Digest（不接受换摘要）。
	assertRejected("空 RequestID", withPayload("qa-bad-no-request", func(p *QuestionAnswerPayload) { p.RequestID = "" }))
	assertRejected("错误 RequestID", withPayload("qa-bad-request", func(p *QuestionAnswerPayload) { p.RequestID = "q-0000000000000000" }), ErrCandidateMismatch)
	assertRejected("空 Digest", withPayload("qa-bad-empty-digest", func(p *QuestionAnswerPayload) { p.Digest = "" }), ErrCandidateMismatch)
	assertRejected("错误 Digest", withPayload("qa-bad-digest", func(p *QuestionAnswerPayload) { p.Digest = strings.Repeat("0", 64) }), ErrCandidateMismatch)
	assertRejected("过长 Digest", withPayload("qa-bad-digest-long", func(p *QuestionAnswerPayload) { p.Digest = req.Digest + "0" }), ErrCandidateMismatch)

	// 3) 未知 key 一律拒绝（即使额外 key 的答案看起来“合法”）。
	assertRejected("未知 answer key", withPayload("qa-bad-unknown-key", func(p *QuestionAnswerPayload) {
		p.Answers = map[string]string{"Q-1": "保留", "Q-2": "补充", "Q-9": "不在题面里的 key"}
	}))
	assertRejected("空 key", withPayload("qa-bad-empty-key", func(p *QuestionAnswerPayload) {
		p.Answers = map[string]string{"Q-1": "保留", "": "x"}
	}))

	// 4) ValidateQuestionAnswers：blocking 必答（trim 后非空）、选项必须精确匹配；非 blocking 可空。
	assertRejected("缺 blocking 答案", withPayload("qa-bad-missing-blocking", func(p *QuestionAnswerPayload) {
		p.Answers = map[string]string{"Q-2": "只回答可选项"}
	}))
	assertRejected("blocking 仅空白", withPayload("qa-bad-blank-blocking", func(p *QuestionAnswerPayload) {
		p.Answers = map[string]string{"Q-1": "   \t\n", "Q-2": "补充"}
	}))
	assertRejected("非法 option", withPayload("qa-bad-option", func(p *QuestionAnswerPayload) {
		p.Answers = map[string]string{"Q-1": "不确定", "Q-2": "补充"}
	}))
	// 空 answers 对 blocking 请求必须拒绝。
	assertRejected("空 answers", withPayload("qa-bad-empty-answers", func(p *QuestionAnswerPayload) { p.Answers = nil }))

	// 所有拒绝之后仍是原 pending 请求、原卡、原 feed、Runner 只跑过初始步骤。
	still := e.Projection()
	if still.Runs[runID].Questions[0].Status != questionPending || still.Runs[runID].Questions[0].AnswerActionID != "" ||
		len(still.Runs[runID].Steps) != 1 || len(runner.snapshotCalls()) != 1 {
		t.Fatalf("全部拒绝后状态必须保持原 pending + 仅初始步骤: q=%+v steps=%d calls=%d",
			still.Runs[runID].Questions[0], len(still.Runs[runID].Steps), len(runner.snapshotCalls()))
	}

	// 合法回答：blocking 全答、非 blocking 原文（含首尾空白）保留；选项按 trim 比较。
	cmd := answerCommand(t, "qa-valid-1", sid, runID, req.ID, req.Digest, validAnswers)
	res, err := e.Submit(cmd)
	if err != nil || !res.Accepted {
		t.Fatalf("合法回答应被接受: res=%+v err=%v", res, err)
	}
	wantStepID := answerStepID(req.ID)
	if res.Status != questionAnswered || res.StepID != wantStepID || res.RunID != runID || res.SessionID != sid || res.Duplicate {
		t.Fatalf("合法回答结果字段不符: %+v", res)
	}
	var data map[string]string
	if err := json.Unmarshal(res.Data, &data); err != nil || data["requestId"] != req.ID || data["digest"] != req.Digest || data["answerStepId"] != wantStepID {
		t.Fatalf("回答结果 Data 应含 requestId/digest/answerStepId: %s err=%v", res.Data, err)
	}

	after := e.Projection()
	if len(after.Runs) != 1 {
		t.Fatalf("回答不得新建 run: runs=%v", after.Runs)
	}
	if after.Sessions[sid].CurrentRunID != runID || len(after.Sessions[sid].RunIDs) != 1 {
		t.Fatalf("回答必须留在同一 run: session=%+v", after.Sessions[sid])
	}
	ar := after.Runs[runID]
	if len(ar.Steps) != 2 || len(ar.StepOrder) != 2 || ar.StepOrder[1] != wantStepID {
		t.Fatalf("应为同 run 新增唯一回答续步: steps=%d order=%v", len(ar.Steps), ar.StepOrder)
	}
	ansReq := ar.Questions[0]
	if ansReq.Status != questionAnswered || ansReq.AnswerActionID != cmd.ID || ansReq.AnswerStepID != wantStepID || ansReq.AnsweredAt.IsZero() {
		t.Fatalf("answered 状态/对账字段不符: %+v", ansReq)
	}
	if !reflect.DeepEqual(ansReq.Answers, validAnswers) {
		t.Fatalf("Answers 必须原样保存（不 trim）: got=%#v want=%#v", ansReq.Answers, validAnswers)
	}
	if ansReq.Digest != req.Digest || len(ansReq.Questions) != 2 {
		t.Fatalf("answered 不得改摘要/题面: %+v", ansReq)
	}
	if len(ar.Packages) != 0 || len(ar.Abandonments) != 0 || ar.NeedsHuman {
		t.Fatalf("回答续步不得动 package/rounds/abandonments/needs-human: %+v", ar)
	}
	step := ar.Steps[wantStepID]
	if step == nil {
		t.Fatalf("缺少回答续步 %s", wantStepID)
	}
	if step.Kind != StepKindContinue || step.ReworkAttempt != 0 || step.Round != 0 || step.WorkPackageID != "" {
		t.Fatalf("回答续步必须是同 run 的 StepKindContinue（不打回、不耗轮、不挂包）: %+v", step.StepSpec)
	}
	if step.MemberID != req.MemberID || step.SessionID != sid || step.StepSpec.RunID != runID || step.RoleID != "analyst" {
		t.Fatalf("回答续步必须同成员/同 run/同会话/同角色: %+v", step.StepSpec)
	}
	if !step.ReadOnly {
		t.Fatalf("回答续步必须 ReadOnly=true: %+v", step.StepSpec)
	}
	if step.ActionPlan.MemberID != string(req.MemberID) || !step.ActionPlan.WriteKeys.Complete || len(step.ActionPlan.WriteKeys.Keys) != 0 ||
		step.ActionPlan.WriteKeys.EvidenceRef != "read-only-role" || step.ActionPlan.ID != "ap-answer-"+req.ID {
		t.Fatalf("回答续步必须是受信空写只读计划: %+v", step.ActionPlan)
	}
	if step.Cwd != env.wtPath || step.Worktree != env.wtPath || step.BackendSessionID != "backend-analyst.analyst" || step.Origin != "resume" {
		t.Fatalf("回答续步应沿用原提问成员的绑定 cwd/worktree/后端 session/resume 语义: cwd=%q wt=%q backend=%q origin=%q",
			step.Cwd, step.Worktree, step.BackendSessionID, step.Origin)
	}
	if step.FrozenRulesDigest != after.Sessions[sid].RulesDigest || step.RolePrompt == "" || step.Sandbox != "read-only" {
		t.Fatalf("回答续步应沿用冻结规则/角色字段: digest=%q sandbox=%q rolePrompt=%q", step.FrozenRulesDigest, step.Sandbox, step.RolePrompt)
	}
	if !reflect.DeepEqual(step.HandoffInput, handoff) {
		t.Fatalf("回答续步 HandoffInput 必须来自权威 handoff（不采信调用方 payload）: got=%q want=%q", step.HandoffInput, handoff)
	}
	if !strings.Contains(step.Prompt, req.ID) || !strings.Contains(step.Prompt, req.Digest) ||
		!strings.Contains(step.Prompt, "是否保留旧导入格式？") || !strings.Contains(step.Prompt, validAnswers["Q-2"]) ||
		!strings.Contains(step.Prompt, "继续") {
		t.Fatalf("回答续步 prompt 必须含请求/原始问题/回答原文/继续指示: %q", step.Prompt)
	}
	if step.ActionPlan.ApprovalID != "" || step.Approval != "never" {
		t.Fatalf("回答续步不应携带调用方审批/计划授权: plan=%+v approval=%q", step.ActionPlan, step.Approval)
	}

	// feed：唯一一条 KindAnswer（Author=user、确定性 ID、原文、refs 绑定），不写 CardRef。
	msg, found := findFeedMessage(t, e, runID, "feed-answer-"+req.ID)
	if !found {
		t.Fatalf("缺少确定性回答消息 feed-answer-%s", req.ID)
	}
	if msg.Author != AuthorUser || msg.Kind != KindAnswer || msg.RunID != runID {
		t.Fatalf("回答消息作者/类型错误: %+v", msg)
	}
	if !strings.Contains(msg.Body, req.ID) || !strings.Contains(msg.Body, req.Digest) ||
		!strings.Contains(msg.Body, "Q-1") || !strings.Contains(msg.Body, "Q-2") ||
		!strings.Contains(msg.Body, validAnswers["Q-2"]) || !strings.Contains(msg.Body, "保留") {
		t.Fatalf("回答消息正文必须保留 requestId/digest/题号/答案原文: %q", msg.Body)
	}
	if len(msg.Refs) == 0 || msg.Refs[0] != questionStepID {
		t.Fatalf("回答消息首 ref 必须绑定原提问步骤: %v", msg.Refs)
	}
	for _, want := range []string{"card:card-" + req.ID, "request:" + req.ID, "digest:" + req.Digest, "answer-step:" + wantStepID, "detail:" + runID} {
		has := false
		for _, r := range msg.Refs {
			if r == want {
				has = true
			}
		}
		if !has {
			t.Fatalf("回答消息 refs 缺少 %q: %v", want, msg.Refs)
		}
	}
	rawFeed, err := e.Store().ReadFeed(runID)
	if err != nil {
		t.Fatalf("ReadFeed: %v", err)
	}
	var answerRows int
	for _, rm := range rawFeed {
		if rm.ID == "feed-answer-"+req.ID {
			answerRows++
			if rm.CardRef != "" {
				t.Fatalf("回答消息不得写 CardRef（P4 不接线 feed 卡片引用）: %+v", rm)
			}
			if rm.StepID != questionStepID || rm.Member != AuthorUser || rm.Kind != KindAnswer {
				t.Fatalf("回答 feed 行应绑定原步骤/KindAnswer/Author user: %+v", rm)
			}
		}
	}
	if answerRows != 1 {
		t.Fatalf("同一请求只能有一条回答消息，实际 %d", answerRows)
	}

	// 续步被真实 Runner 执行并完成（call 2）：同成员、同后端 session、同 worktree 继续 → 新批次问题到来。
	waitCardStepDone(t, e, runID, wantStepID)
	calls := runner.snapshotCalls()
	if len(calls) != 2 {
		t.Fatalf("回答续步应由 Runner 执行一次，实际调用 %d 次", len(calls))
	}
	call := calls[1]
	if call.ID != wantStepID || call.MemberID != req.MemberID || call.SessionID != sid ||
		call.Kind != StepKindContinue || !call.ReadOnly || call.BackendSessionID != "backend-analyst.analyst" ||
		!reflect.DeepEqual(call.HandoffInput, handoff) {
		t.Fatalf("Runner 收到的回答续步 spec 不符: %+v", call)
	}

	// 新批次：旧 answered 保持不变，新 pending 追加；旧卡仍 answered 且无动作，新卡 pending 可答。
	next := e.Projection()
	qs := next.Runs[runID].Questions
	if len(qs) != 2 {
		t.Fatalf("回答续步完成后应追加新问题批次（共 2 条），实际 %d: %+v", len(qs), qs)
	}
	if qs[0].ID != req.ID || qs[0].Status != questionAnswered || qs[0].AnswerActionID != cmd.ID || qs[0].AnswerStepID != wantStepID ||
		!reflect.DeepEqual(qs[0].Answers, validAnswers) || qs[0].AnsweredAt.IsZero() {
		t.Fatalf("新批次不得改动已 answered 的旧请求: %+v", qs[0])
	}
	req2 := qs[1]
	if req2.ID == req.ID || req2.Status != questionPending || req2.StepID != wantStepID || req2.MemberID != req.MemberID ||
		req2.Blocking || req2.Digest != QuestionsDigest([]byte(raw2)) {
		t.Fatalf("新批次请求字段不符: %+v", req2)
	}
	if oldCard, ok := cardByID(next.Cards, "card-"+req.ID); !ok || oldCard.Status != questionAnswered || oldCard.Question == nil ||
		oldCard.Question.CanAnswer || oldCard.Question.AnswerReason == "" || len(oldCard.Actions) != 0 {
		t.Fatalf("旧 answered 卡不得可再答/不得有 enabled 动作: %+v", oldCard)
	}
	newCard, ok := cardByID(next.Cards, "card-"+req2.ID)
	if !ok || newCard.Question == nil || !newCard.Question.CanAnswer || newCard.Question.AnswerReason != "" ||
		len(newCard.Actions) != 1 || newCard.Actions[0].Action != CardActionAnswer || !newCard.Actions[0].Enabled {
		t.Fatalf("新 pending 卡应可回答且声明 enabled answer 动作: %+v actions=%+v", newCard.Question, newCard.Actions)
	}
	assertCardsClaimsP4b(t, next.Cards)
	if stepProj := next.Runs[runID].Steps[wantStepID]; stepProj.Status != StepDone || stepProj.WriteState != WriteNone {
		t.Fatalf("回答续步完成状态不符: %+v", stepProj)
	}
	// 新 step 完成后的真实 feed（step.done 系统消息）存在，且回答消息仍只有一条。
	feedMsgs, err := e.feed.Read(runID)
	if err != nil {
		t.Fatalf("read feed: %v", err)
	}
	var sawAnswer, sawStepDone bool
	for _, m := range feedMsgs {
		if m.ID == "feed-answer-"+req.ID {
			sawAnswer = true
		}
		if m.ID == "feed-result-"+wantStepID && m.Author == "analyst.analyst" && m.Body == "已处理 questions.json" {
			sawStepDone = true
		}
	}
	if !sawAnswer || !sawStepDone {
		t.Fatalf("续步完成 feed 缺失: answer=%v stepDone=%v", sawAnswer, sawStepDone)
	}

	// 重开真实 store/Engine：answered 与新 pending 均持久；重启后 pending 仍可答、answered 不回退。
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
	defer st2.Close()
	runner2 := &scriptedRunner{}
	runner2.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		return questionStepSuccess(spec, "重启后继续完成"), nil
	}
	e2, err := NewEngine(Config{Store: st2, Runner: runner2, MaxRounds: 3})
	if err != nil {
		t.Fatalf("NewEngine after reopen: %v", err)
	}
	defer e2.Close()
	rp := e2.Projection()
	rqs := rp.Runs[runID].Questions
	if len(rqs) != 2 || rqs[0].Status != questionAnswered || rqs[0].AnswerActionID != cmd.ID || rqs[0].AnswerStepID != wantStepID ||
		!reflect.DeepEqual(rqs[0].Answers, validAnswers) || rqs[0].AnsweredAt.IsZero() ||
		rqs[1].Status != questionPending || rqs[1].ID != req2.ID || rqs[1].Digest != req2.Digest {
		t.Fatalf("重开后 Questions 必须保持 answered/pending 与答案: %+v", rqs)
	}
	if _, ok := cardByID(rp.Cards, "card-"+req.ID); !ok {
		t.Fatalf("重开后旧 answered 卡应保留: %v", cardIDs(rp.Cards))
	}
	if nc, ok := cardByID(rp.Cards, "card-"+req2.ID); !ok || nc.Question == nil || !nc.Question.CanAnswer {
		t.Fatalf("重开后新 pending 卡应仍可答: %+v", nc)
	}
	assertCardsClaimsP4b(t, rp.Cards)

	res2, err := e2.Submit(answerCommand(t, "qa-valid-after-reopen", sid, runID, req2.ID, req2.Digest, map[string]string{"Q-3": "重启后补充"}))
	if err != nil || !res2.Accepted || res2.Status != questionAnswered || res2.StepID != answerStepID(req2.ID) {
		t.Fatalf("重启后 pending 请求应仍可答: res=%+v err=%v", res2, err)
	}
	waitCardStepDone(t, e2, runID, res2.StepID)
	rp = e2.Projection()
	if len(rp.Runs[runID].Questions) != 2 || rp.Runs[runID].Questions[0].Status != questionAnswered ||
		rp.Runs[runID].Questions[1].Status != questionAnswered || rp.Runs[runID].Questions[1].AnswerActionID != "qa-valid-after-reopen" {
		t.Fatalf("重启后回答落盘状态不符: %+v", rp.Runs[runID].Questions)
	}
	if _, ok := cardByID(rp.Cards, "card-"+req2.ID); !ok {
		t.Fatalf("重启后第二轮 answered 卡应保留: %v", cardIDs(rp.Cards))
	}
	assertCardsClaimsP4b(t, rp.Cards)
}

// TestQuestionAnswerSupersededRejectedWithoutSideEffects 覆盖 superseded 请求不能被回答：
// 真实路径先产生第一批 pending，再追加同 run 第二批只读步骤 → 第一批 superseded；回答旧请求被拒绝且零变更；
// 回答新 pending 仍可成功（证明拒绝不是全局坏掉）。
func TestQuestionAnswerSupersededRejectedWithoutSideEffects(t *testing.T) {
	const (
		runID = "run-qa-superseded"
		sid   = "sess-run-qa-superseded"
	)
	raw1 := `{"questions":[{"id":"Q-1","text":"第一批问题？","options":["是","否"],"blocking":true}]}`
	raw2 := `{"questions":[{"id":"Q-2","text":"第二批问题？","options":[],"blocking":true}]}`
	env := newAutoMergeEnv(t, "env-qa-superseded", nil)
	root := t.TempDir()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		raw := ""
		switch {
		case call == 1:
			raw = raw1
		case spec.ID == "qa-batch-2":
			raw = raw2
		}
		if raw != "" {
			if err := writeOutboxQuestions(spec, raw); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
			}
		}
		return questionStepSuccess(spec, "第二批问题已产出"), nil
	}
	e, _ := newCardsEngine(t, root, runner)
	first := startQuestionAnswerSession(t, e, env, sid, runID, "read-only", nil, "第一批问题")
	waitCardStepDone(t, e, runID, first.StepID)

	// 同 run 追加第二批只读步骤（真实 outbox → 权威 handoff → supersede 旧 pending）。
	second, err := e.Submit(Command{
		ID: "qa-supersede-batch-2", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "qa-batch-2", MemberID: "analyst.analyst",
			Cwd: env.wtPath, Worktree: env.wtPath, Kind: StepKindContinue, ReadOnly: true,
			Prompt: "请提出第二批问题",
			ActionPlan: agent.ActionPlan{
				ID: "ap-qa-batch-2", MemberID: "analyst.analyst",
				WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"},
			},
		}),
	})
	if err != nil || !second.Accepted {
		t.Fatalf("提交第二批只读步骤失败: res=%+v err=%v", second, err)
	}
	waitCardStepDone(t, e, runID, "qa-batch-2")

	p := e.Projection()
	qs := p.Runs[runID].Questions
	if len(qs) != 2 || qs[0].Status != questionSuperseded || qs[1].Status != questionPending {
		t.Fatalf("前置：应为 [superseded, pending]，实际 %+v", qs)
	}
	old := qs[0]
	if oc, ok := cardByID(p.Cards, "card-"+old.ID); !ok || oc.Question == nil || oc.Question.CanAnswer || len(oc.Actions) != 0 || oc.Question.AnswerReason == "" {
		t.Fatalf("superseded 旧卡不可答、无 enabled 动作且给出原因: %+v", oc)
	}
	before := e.Projection()
	beforeMsgs, _ := e.feed.Read(runID)
	beforeCalls := len(runner.snapshotCalls())
	res, err := e.Submit(answerCommand(t, "qa-answer-superseded", sid, runID, old.ID, old.Digest, map[string]string{"Q-1": "是"}))
	if err == nil || !errors.Is(err, ErrBadCommand) {
		t.Fatalf("回答过期请求必须 ErrBadCommand 拒绝: res=%+v err=%v", res, err)
	}
	if res.Accepted || res.Status != questionSuperseded || res.Reason == "" || !strings.Contains(res.Reason, "取代") {
		t.Fatalf("过期请求拒绝结果应 Accepted=false/Status=superseded/明确原因: %+v", res)
	}
	after := e.Projection()
	if !reflect.DeepEqual(before.Runs[runID], after.Runs[runID]) || !reflect.DeepEqual(before.Cards, after.Cards) {
		t.Fatalf("回答过期请求不得改动 run/cards: before=%+v after=%+v", before.Runs[runID], after.Runs[runID])
	}
	if afterMsgs, _ := e.feed.Read(runID); len(afterMsgs) != len(beforeMsgs) {
		t.Fatalf("回答过期请求不得写 feed: before=%d after=%d", len(beforeMsgs), len(afterMsgs))
	}
	if len(runner.snapshotCalls()) != beforeCalls {
		t.Fatalf("回答过期请求不得启动 Runner")
	}
	if _, cached := e.ledger["qa-answer-superseded"]; cached {
		t.Fatal("过期拒绝不应被缓存进 ledger")
	}

	// 新 pending 仍可答。
	newReq := qs[1]
	okRes, err := e.Submit(answerCommand(t, "qa-answer-new-batch", sid, runID, newReq.ID, newReq.Digest, map[string]string{"Q-2": "可以"}))
	if err != nil || !okRes.Accepted || okRes.Status != questionAnswered || okRes.StepID != answerStepID(newReq.ID) {
		t.Fatalf("新 pending 批次应仍可回答: res=%+v err=%v", okRes, err)
	}
	waitCardStepDone(t, e, runID, okRes.StepID)
	if got := e.Projection().Runs[runID].Questions; len(got) != 2 || got[0].Status != questionSuperseded || got[1].Status != questionAnswered {
		t.Fatalf("回答新批次后旧 superseded 不应复活，新批次 answered: %+v", got)
	}
}

// TestQuestionAnswerIdempotentLedgerAndReplay 覆盖 §6 P4b Engine 幂等/重放：
// 同 ID 同 payload → Duplicate=true 仅一次 feed/step；同 ID 异 payload → ErrDuplicateID；不同 ID 回答已答 → 拒绝；
// ledger 丢失但 run 已 answered 且 AnswerActionID 相同 → 幂等返回同一 accepted 结果（不重复 feed/step）；
// 从磁盘删除 ledger 后重启重放同样不重复；重启后 answered 状态与卡片 claim 保持。
func TestQuestionAnswerIdempotentLedgerAndReplay(t *testing.T) {
	const (
		runID = "run-qa-idem"
		sid   = "sess-run-qa-idem"
	)
	raw := `{"questions":[{"id":"Q-1","text":"是否继续？","options":["是","否"],"blocking":true}]}`
	env := newAutoMergeEnv(t, "env-qa-idem", nil)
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
	cmd := answerCommand(t, "qa-idem-1", sid, runID, req.ID, req.Digest, answers)
	res, err := e.Submit(cmd)
	if err != nil || !res.Accepted || res.Status != questionAnswered {
		t.Fatalf("首次回答应成功: res=%+v err=%v", res, err)
	}
	stepID := res.StepID
	waitCardStepDone(t, e, runID, stepID)

	feedAfterFirst, err := e.feed.Read(runID)
	if err != nil {
		t.Fatalf("read feed: %v", err)
	}
	projAfterFirst := e.Projection()
	stepsAfterFirst := len(projAfterFirst.Runs[runID].Steps)
	callsAfterFirst := len(runner.snapshotCalls())
	answeredAt := projAfterFirst.Runs[runID].Questions[0].AnsweredAt

	// 1) 同 ID 同 payload：ledger 返回首结果 Duplicate=true，不重复写 feed/不重复建 step/不重跑 Runner。
	replay, err := e.Submit(cmd)
	if err != nil || !replay.Accepted || !replay.Duplicate || replay.Status != questionAnswered || replay.StepID != stepID {
		t.Fatalf("同 ID 同 payload 重放应返回 Duplicate=true 的原 accepted 结果: res=%+v err=%v", replay, err)
	}
	if msgs, _ := e.feed.Read(runID); len(msgs) != len(feedAfterFirst) {
		t.Fatalf("同 ID 重放不得写 feed: before=%d after=%d", len(feedAfterFirst), len(msgs))
	}
	if got := e.Projection(); len(got.Runs[runID].Steps) != stepsAfterFirst || got.Runs[runID].Questions[0].AnsweredAt != answeredAt ||
		len(runner.snapshotCalls()) != callsAfterFirst {
		t.Fatalf("同 ID 重放不得新建 step/重复执行/改 answered 时间: steps=%d calls=%d", len(got.Runs[runID].Steps), len(runner.snapshotCalls()))
	}

	// 2) 同 ID 异 payload：ErrDuplicateID，无副作用（包括答案/摘要变化）。
	other := answerCommand(t, "qa-idem-1", sid, runID, req.ID, req.Digest, map[string]string{"Q-1": "否"})
	if res2, err2 := e.Submit(other); err2 == nil || !errors.Is(err2, ErrDuplicateID) || res2.Accepted {
		t.Fatalf("同 ID 异 payload 必须 ErrDuplicateID 且不接受: res=%+v err=%v", res2, err2)
	}
	otherDigest := answerCommand(t, "qa-idem-1", sid, runID, req.ID, strings.Repeat("a", 64), answers)
	if res2, err2 := e.Submit(otherDigest); err2 == nil || !errors.Is(err2, ErrDuplicateID) {
		t.Fatalf("同 ID 换摘要也必须 ErrDuplicateID: res=%+v err=%v", res2, err2)
	}
	if got := e.Projection().Runs[runID].Questions[0]; !reflect.DeepEqual(got.Answers, answers) || got.AnswerActionID != "qa-idem-1" {
		t.Fatalf("同 ID 异 payload 不得改已记录答案/actionID: %+v", got)
	}

	// 3) 新 ID 回答已答请求：Accepted=false、Status=answered、明确原因（不重复 feed/step），且不缓存进 ledger。
	newID := answerCommand(t, "qa-idem-other", sid, runID, req.ID, req.Digest, answers)
	if res2, err2 := e.Submit(newID); err2 == nil || !errors.Is(err2, ErrBadCommand) || res2.Accepted ||
		res2.Status != questionAnswered || !strings.Contains(res2.Reason, "已由其它提交回答") {
		t.Fatalf("不同 ID 回答已答请求必须拒绝并说明: res=%+v err=%v", res2, err2)
	}
	if msgs, _ := e.feed.Read(runID); len(msgs) != len(feedAfterFirst) {
		t.Fatalf("不同 ID 拒绝不得写 feed: before=%d after=%d", len(feedAfterFirst), len(msgs))
	}
	if len(e.Projection().Runs[runID].Steps) != stepsAfterFirst || len(runner.snapshotCalls()) != callsAfterFirst {
		t.Fatalf("不同 ID 拒绝不得新建 step/重跑 Runner")
	}
	if _, cached := e.ledger["qa-idem-other"]; cached {
		t.Fatal("已答拒绝不应被缓存进 ledger")
	}

	// 4) 业务幂等闸：内存 ledger 丢失，但 run 已 answered 且 AnswerActionID==cmd.ID：
	//    同 ID + 相同答案/摘要应返回原 accepted 结果（幂等对账），不重复写 feed/建步；不同答案则拒绝。
	delete(e.ledger, cmd.ID)
	reconciled, err := e.Submit(cmd)
	if err != nil || !reconciled.Accepted || !reconciled.Duplicate || reconciled.Status != questionAnswered || reconciled.StepID != stepID {
		t.Fatalf("ledger 丢失后同 actionID 重放应对账返回原 accepted 结果: res=%+v err=%v", reconciled, err)
	}
	if msgs, _ := e.feed.Read(runID); len(msgs) != len(feedAfterFirst) {
		t.Fatalf("ledger 丢失重放不得重复写 feed: before=%d after=%d", len(feedAfterFirst), len(msgs))
	}
	if len(e.Projection().Runs[runID].Steps) != stepsAfterFirst || len(runner.snapshotCalls()) != callsAfterFirst {
		t.Fatalf("ledger 丢失重放不得新建 step/重跑 Runner")
	}
	delete(e.ledger, cmd.ID)
	tampered := answerCommand(t, "qa-idem-1", sid, runID, req.ID, req.Digest, map[string]string{"Q-1": "否"})
	if res2, err2 := e.Submit(tampered); err2 == nil || !errors.Is(err2, ErrBadCommand) || res2.Accepted {
		t.Fatalf("ledger 丢失但同 actionID 换了答案必须拒绝而不是幂等成功: res=%+v err=%v", res2, err2)
	}
	if got := e.Projection().Runs[runID].Questions[0]; !reflect.DeepEqual(got.Answers, answers) {
		t.Fatalf("对账失败不得改写已记录答案: %+v", got.Answers)
	}

	// 5) 重启前从磁盘上删除该命令的 ledger 条目（模拟 ledger 未落盘的崩溃）：重开后同 ID 重放仍幂等、无重复。
	if _, err := e.feed.Read(runID); err != nil {
		t.Fatalf("read feed before reopen: %v", err)
	}
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	stripCommandLedger(t, root, runID, cmd.ID)

	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	calls := 0
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		calls++
		return StepResult{}, fmt.Errorf("重放对账不得重跑 Runner")
	}), MaxRounds: 3})
	if err != nil {
		t.Fatalf("NewEngine after reopen: %v", err)
	}
	defer e2.Close()
	rp := e2.Projection()
	if len(rp.Runs[runID].Questions) != 1 || rp.Runs[runID].Questions[0].Status != questionAnswered ||
		!reflect.DeepEqual(rp.Runs[runID].Questions[0].Answers, answers) || rp.Runs[runID].Questions[0].AnswerActionID != cmd.ID ||
		rp.Runs[runID].Questions[0].AnswerStepID != stepID {
		t.Fatalf("重开后 answered 状态与对账字段应保持: %+v", rp.Runs[runID].Questions)
	}
	if _, has := e2.ledger[cmd.ID]; has {
		t.Fatalf("前置：磁盘 ledger 中 %s 应已删除", cmd.ID)
	}
	replay2, err := e2.Submit(cmd)
	if err != nil || !replay2.Accepted || !replay2.Duplicate || replay2.Status != questionAnswered || replay2.StepID != stepID {
		t.Fatalf("重启且 ledger 缺失时同 actionID 重放应对账返回原 accepted 结果: res=%+v err=%v", replay2, err)
	}
	if msgs, err := e2.feed.Read(runID); err != nil || len(msgs) != len(feedAfterFirst) {
		t.Fatalf("重启重放不得重复写 feed: before=%d after=%d err=%v", len(feedAfterFirst), len(msgs), err)
	}
	if gotSteps := len(e2.Projection().Runs[runID].Steps); gotSteps != stepsAfterFirst {
		t.Fatalf("重启重放不得新建 step: before=%d after=%d", stepsAfterFirst, gotSteps)
	}
	if calls != 0 {
		t.Fatalf("重启重放不得启动 Runner，实际 %d 次", calls)
	}
	if card, ok := cardByID(e2.Projection().Cards, "card-"+req.ID); !ok || card.Question == nil || card.Question.CanAnswer ||
		len(card.Actions) != 0 || card.Question.AnswerReason == "" {
		t.Fatalf("重开后 answered 卡不得可再答/不得含 enabled 动作: %+v", card)
	}
	assertCardsClaimsP4b(t, e2.Projection().Cards)
	// 重启后换新 ID 仍拒绝。
	if res3, err3 := e2.Submit(answerCommand(t, "qa-idem-after-reopen", sid, runID, req.ID, req.Digest, answers)); err3 == nil || res3.Accepted || res3.Status != questionAnswered {
		t.Fatalf("重启后不同 ID 回答已答请求仍应拒绝: res=%+v err=%v", res3, err3)
	}
}

// stripCommandLedger 从磁盘的 engine-state.json 与 engine-ledger.json 中删除指定命令的 ledger 条目，
// 用于模拟“回答已生效并落盘，但 ledger 尚未落盘”的崩溃窗口（不修改 run 业务状态）。
func stripCommandLedger(t *testing.T, root, runID, commandID string) {
	t.Helper()
	statePath := filepath.Join(root, "runs", runID, "engine-state.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read engine-state: %v", err)
	}
	var pr persistedRun
	if err := json.Unmarshal(raw, &pr); err != nil || pr.Run == nil {
		t.Fatalf("decode engine-state: %v", err)
	}
	delete(pr.Ledger, commandID)
	if pr.Run.Questions[0].Status != questionAnswered || pr.Run.Questions[0].AnswerActionID == "" {
		t.Fatalf("前置：engine-state 中回答未落盘: %+v", pr.Run.Questions[0])
	}
	if err := writeJSONAtomic(statePath, pr); err != nil {
		t.Fatalf("write stripped engine-state: %v", err)
	}
	ledgerPath := filepath.Join(root, "engine-ledger.json")
	lraw, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("read engine-ledger: %v", err)
	}
	var gl map[string]ledgerEntry
	if err := json.Unmarshal(lraw, &gl); err != nil {
		t.Fatalf("decode engine-ledger: %v", err)
	}
	delete(gl, commandID)
	if err := writeJSONAtomic(ledgerPath, gl); err != nil {
		t.Fatalf("write stripped engine-ledger: %v", err)
	}
}

// TestQuestionAnswerFeedFailureDoesNotAccept 覆盖 §6 P4b Engine feed 写失败：
// 真实坏 feed（目录占用 feed.jsonl）→ Accepted=false、真实错误、不标 answered、不建 step、不启动 Runner；
// 恢复 feed 后同一 ID 重试成功一次（证明失败未被缓存为永久假失败），且回答消息只有一条。
func TestQuestionAnswerFeedFailureDoesNotAccept(t *testing.T) {
	const (
		runID = "run-qa-feedfail"
		sid   = "sess-run-qa-feedfail"
	)
	raw := `{"questions":[{"id":"Q-1","text":"是否允许继续？","options":["允许","不允许"],"blocking":true}]}`
	env := newAutoMergeEnv(t, "env-qa-feedfail", nil)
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
	beforeProj := e.Projection()
	beforeCalls := len(runner.snapshotCalls())
	answers := map[string]string{"Q-1": "允许"}

	feedPath := breakFeedWithDirectory(t, e.Store(), runID)
	cmd := answerCommand(t, "qa-feed-fail-1", sid, runID, req.ID, req.Digest, answers)
	res, err := e.Submit(cmd)
	if err == nil {
		t.Fatalf("feed 写失败时命令必须返回错误: %+v", res)
	}
	if !errors.Is(err, ErrBadCommand) || !errors.Is(err, errFeedWrite) {
		t.Fatalf("feed 失败错误应同时保留 ErrBadCommand（不缓存）与 errFeedWrite 根因: %v", err)
	}
	if res.Accepted || res.Status != "feed-write-failed" || res.Reason == "" || !strings.Contains(res.Reason, "feed") {
		t.Fatalf("feed 写失败必须 Accepted=false/Status=feed-write-failed/真实原因: %+v", res)
	}
	after := e.Projection()
	if !reflect.DeepEqual(beforeProj.Runs[runID], after.Runs[runID]) {
		t.Fatalf("feed 写失败不得改动 Request/Step/run 状态（不得标 answered/建 step）:\nbefore=%+v\nafter=%+v", beforeProj.Runs[runID], after.Runs[runID])
	}
	if after.Runs[runID].Questions[0].Status != questionPending || after.Runs[runID].Questions[0].AnswerActionID != "" ||
		after.Runs[runID].Questions[0].AnswerStepID != "" || after.Runs[runID].Questions[0].AnsweredAt.IsZero() == false ||
		len(after.Runs[runID].Steps) != len(beforeProj.Runs[runID].Steps) {
		t.Fatalf("feed 写失败不得留下 answered 字段/新 step: %+v", after.Runs[runID].Questions[0])
	}
	if !reflect.DeepEqual(beforeProj.Cards, after.Cards) {
		t.Fatalf("feed 写失败不得改变卡片 claims: before=%+v after=%+v", beforeProj.Cards, after.Cards)
	}
	if after.Version != beforeProj.Version {
		t.Fatalf("feed 写失败不得推进版本: before=%d after=%d", beforeProj.Version, after.Version)
	}
	if got := len(runner.snapshotCalls()); got != beforeCalls {
		t.Fatalf("feed 写失败不得启动 Runner: before=%d after=%d", beforeCalls, got)
	}
	if _, cached := e.ledger[cmd.ID]; cached {
		t.Fatal("feed 写失败的拒绝不应被缓存进 ledger（否则修复故障后同 ID 永久失败）")
	}
	// 真实 feed.failed 审计存在（P1b 语义），回答消息本身确未落盘（路径是目录，ReadFeed 报错）。
	events, err := e.Store().ReadEvents(runID)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	sawFailed := false
	for _, rec := range events.Records {
		if rec.Kind == "feed.failed" && strings.Contains(rec.Body, "feed-answer-"+req.ID) {
			sawFailed = true
		}
	}
	if !sawFailed {
		t.Fatalf("feed 写失败必须留下真实 feed.failed 审计（消息 ID feed-answer-%s）", req.ID)
	}
	if _, rerr := e.feed.Read(runID); rerr == nil {
		t.Fatal("前置：feed 路径被目录占用时 Read 必须失败（回答消息确未落盘）")
	}

	// 恢复 feed 路径：同一 ID 重试必须成功一次（非缓存假失败），恰好一条回答消息、一个续步。
	restoreEmptyFeedFile(t, feedPath)
	res2, err := e.Submit(cmd)
	if err != nil || !res2.Accepted || res2.Duplicate || res2.Status != questionAnswered || res2.StepID != answerStepID(req.ID) {
		t.Fatalf("故障恢复后同一 ID 重试应成功一次（非 Duplicate/非缓存失败）: res=%+v err=%v", res2, err)
	}
	waitCardStepDone(t, e, runID, res2.StepID)
	feedMsgs, err := e.feed.Read(runID)
	if err != nil {
		t.Fatalf("read feed after recovery: %v", err)
	}
	var answerCount int
	for _, m := range feedMsgs {
		if m.ID == "feed-answer-"+req.ID {
			answerCount++
		}
	}
	if answerCount != 1 {
		t.Fatalf("恢复后回答消息应恰好一条，实际 %d", answerCount)
	}
	if got := e.Projection().Runs[runID]; len(got.Steps) != len(beforeProj.Runs[runID].Steps)+1 || got.Questions[0].Status != questionAnswered {
		t.Fatalf("恢复后应只建一个回答续步并标 answered: steps=%d q=%+v", len(got.Steps), got.Questions[0])
	}
	if gotCalls := len(runner.snapshotCalls()); gotCalls != beforeCalls+1 {
		t.Fatalf("恢复后回答续步只应启动一次 Runner: before=%d after=%d", beforeCalls, gotCalls)
	}
	// 再重放同 ID：ledger Duplicate=true 且不再写 feed。
	feedBeforeReplay := len(feedMsgs)
	replay, err := e.Submit(cmd)
	if err != nil || !replay.Duplicate || !replay.Accepted || replay.StepID != res2.StepID {
		t.Fatalf("恢复后重放应走 ledger Duplicate: res=%+v err=%v", replay, err)
	}
	if msgs, _ := e.feed.Read(runID); len(msgs) != feedBeforeReplay {
		t.Fatalf("重放不得再写 feed: before=%d after=%d", feedBeforeReplay, len(msgs))
	}
}

// TestPendingBlockingQuestionBlocksContinue 覆盖 §7.2 推荐决定：
// 会话存在 pending blocking 问题 → 普通 session.continue 拒绝且不建 run/不启动；
// questions.answer 同 run 续步不受阻塞；回答接受后续步完成即可继续；非 blocking-only pending 不阻断；
// 扫描覆盖会话所有 run（旧 run 的 blocking pending 也阻断当前会话 continue）。
func TestPendingBlockingQuestionBlocksContinue(t *testing.T) {
	t.Run("blocking_pending_rejects_continue_until_answered", func(t *testing.T) {
		const (
			runID = "run-qa-blockcont"
			sid   = "sess-run-qa-blockcont"
		)
		raw := `{"questions":[{"id":"Q-1","text":"阻塞问题：是否继续？","options":["继续","停止"],"blocking":true},{"id":"Q-2","text":"可选补充","options":[],"blocking":false}]}`
		env := newAutoMergeEnv(t, "env-qa-blockcont", nil)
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
		first := startQuestionAnswerSession(t, e, env, sid, runID, "read-only", nil, "请先澄清")
		waitCardStepDone(t, e, runID, first.StepID)
		req := e.Projection().Runs[runID].Questions[0]
		before := e.Projection()
		beforeCalls := len(runner.snapshotCalls())

		cont := Command{ID: "qa-cont-blocked-1", SessionID: sid, Kind: CmdContinue,
			Payload: mustJSON(ContinuePayload{UserInput: "绕过问题继续", MemberID: "analyst.analyst"})}
		cres, cerr := e.Submit(cont)
		if cerr == nil || !errors.Is(cerr, ErrBadCommand) {
			t.Fatalf("blocking pending 时 session.continue 必须 ErrBadCommand 拒绝: res=%+v err=%v", cres, cerr)
		}
		if cres.Accepted || cres.Status != "blocked-by-question" || cres.Reason == "" ||
			!strings.Contains(cres.Reason, "阻塞问题") || !strings.Contains(cres.Reason, req.ID) || !strings.Contains(cres.Reason, runID) ||
			!strings.Contains(cres.Reason, "questions.answer") {
			t.Fatalf("拒绝原因应指明阻塞问题/请求/run/先回答: %+v", cres)
		}
		after := e.Projection()
		if len(after.Runs) != 1 || len(after.Sessions[sid].RunIDs) != 1 || after.Sessions[sid].CurrentRunID != runID {
			t.Fatalf("拒绝不得新建 run: runs=%d session=%+v", len(after.Runs), after.Sessions[sid])
		}
		if !reflect.DeepEqual(before.Runs[runID], after.Runs[runID]) || !reflect.DeepEqual(before.Cards, after.Cards) {
			t.Fatalf("拒绝不得改动原 run/cards")
		}
		if got := len(runner.snapshotCalls()); got != beforeCalls {
			t.Fatalf("拒绝不得启动 Runner: before=%d after=%d", beforeCalls, got)
		}
		if _, cached := e.ledger[cont.ID]; cached {
			t.Fatal("blocking 拒绝不应被缓存进 ledger（回答后同 ID 应可重试成功）")
		}

		// questions.answer 的同 run 续步不受阻断；回答后同 ID 的 continue 应恢复成功。
		ansRes, err := e.Submit(answerCommand(t, "qa-blockcont-answer", sid, runID, req.ID, req.Digest, map[string]string{"Q-1": "继续"}))
		if err != nil || !ansRes.Accepted || ansRes.Status != questionAnswered {
			t.Fatalf("blocking pending 时 questions.answer 仍应可接受: res=%+v err=%v", ansRes, err)
		}
		waitCardStepDone(t, e, runID, ansRes.StepID)
		if qs := e.Projection().Runs[runID].Questions; len(qs) != 1 || qs[0].Status != questionAnswered {
			t.Fatalf("回答后请求应 answered 且无新阻塞: %+v", qs)
		}
		cres2, cerr2 := e.Submit(cont)
		if cerr2 != nil || !cres2.Accepted || cres2.RunID != sid+"-run-2" || cres2.StepID == "" {
			t.Fatalf("回答并完成续步后同 ID continue 应恢复成功: res=%+v err=%v", cres2, cerr2)
		}
		if len(e.Projection().Runs) != 2 {
			t.Fatalf("continue 成功后应新建第 2 个 run: %d", len(e.Projection().Runs))
		}
		waitCardStepDone(t, e, cres2.RunID, cres2.StepID)
		if gotCalls := len(runner.snapshotCalls()); gotCalls != beforeCalls+2 {
			t.Fatalf("回答续步 + 新 run 步骤各应调用一次 Runner: before=%d after=%d", beforeCalls, gotCalls)
		}
	})

	t.Run("non_blocking_only_does_not_block_but_older_run_blocking_still_does", func(t *testing.T) {
		const (
			runID = "run-qa-nonblock"
			sid   = "sess-run-qa-nonblock"
		)
		rawNB := `{"questions":[{"id":"Q-NB","text":"可选问题：如何命名？","options":[],"blocking":false}]}`
		rawBlock := `{"questions":[{"id":"Q-OLD","text":"旧 run 的阻塞问题","options":["A","B"],"blocking":true}]}`
		env := newAutoMergeEnv(t, "env-qa-nonblock", nil)
		root := t.TempDir()
		runner := &scriptedRunner{}
		runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			raw := ""
			switch {
			case call == 1:
				raw = rawNB
			case spec.ID == "qa-old-run-batch-2":
				raw = rawBlock
			}
			if raw != "" {
				if err := writeOutboxQuestions(spec, raw); err != nil {
					return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
				}
			}
			return questionStepSuccess(spec, "done"), nil
		}
		e, _ := newCardsEngine(t, root, runner)
		first := startQuestionAnswerSession(t, e, env, sid, runID, "read-only", nil, "先提出非阻塞问题")
		waitCardStepDone(t, e, runID, first.StepID)
		req := e.Projection().Runs[runID].Questions[0]
		if req.Blocking || req.Status != questionPending {
			t.Fatalf("前置：应为非阻塞 pending: %+v", req)
		}
		// 非 blocking-only pending 不阻断普通 continue。
		cont1 := Command{ID: "qa-nonblock-cont-1", SessionID: sid, Kind: CmdContinue,
			Payload: mustJSON(ContinuePayload{UserInput: "先继续", MemberID: "analyst.analyst"})}
		c1, e1 := e.Submit(cont1)
		if e1 != nil || !c1.Accepted || c1.RunID != sid+"-run-2" {
			t.Fatalf("非 blocking-only pending 不应阻断 continue: res=%+v err=%v", c1, e1)
		}
		waitCardStepDone(t, e, c1.RunID, c1.StepID)
		if len(e.Projection().Runs) != 2 {
			t.Fatalf("continue 应新建第 2 个 run: %d", len(e.Projection().Runs))
		}

		// 在旧 run（run1，已非 current）追加一个会产生 blocking 批次的只读步骤；
		// 会话 current run 仍是 run2，但 scan 覆盖会话所有 run → continue 必须被旧 run 的 blocking 阻断。
		batch, berr := e.Submit(Command{
			ID: "qa-old-run-batch-2", RunID: runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{
				RunID: runID, StepID: "qa-old-run-batch-2", MemberID: "analyst.analyst",
				Cwd: env.wtPath, Worktree: env.wtPath, Kind: StepKindContinue, ReadOnly: true,
				Prompt: "旧 run 再问一个阻塞问题",
				ActionPlan: agent.ActionPlan{
					ID: "ap-qa-old-run-batch-2", MemberID: "analyst.analyst",
					WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"},
				},
			}),
		})
		if berr != nil || !batch.Accepted {
			t.Fatalf("在旧 run 追加只读步骤失败: res=%+v err=%v", batch, berr)
		}
		waitCardStepDone(t, e, runID, "qa-old-run-batch-2")
		oldQs := e.Projection().Runs[runID].Questions
		if len(oldQs) != 2 || oldQs[1].Status != questionPending || !oldQs[1].Blocking {
			t.Fatalf("前置：旧 run 应新增 blocking pending: %+v", oldQs)
		}
		if e.Projection().Sessions[sid].CurrentRunID != sid+"-run-2" {
			t.Fatalf("前置：会话 current run 应为 run2: %s", e.Projection().Sessions[sid].CurrentRunID)
		}
		runsBefore := len(e.Projection().Runs)
		cont2 := Command{ID: "qa-nonblock-cont-2", SessionID: sid, Kind: CmdContinue,
			Payload: mustJSON(ContinuePayload{UserInput: "再次继续", MemberID: "analyst.analyst"})}
		c2, e2 := e.Submit(cont2)
		if e2 == nil || !errors.Is(e2, ErrBadCommand) || c2.Accepted || c2.Status != "blocked-by-question" {
			t.Fatalf("旧 run 的 blocking pending 必须阻断会话 continue: res=%+v err=%v", c2, e2)
		}
		if !strings.Contains(c2.Reason, runID) || !strings.Contains(c2.Reason, oldQs[1].ID) || !strings.Contains(c2.Reason, "阻塞问题") {
			t.Fatalf("拒绝原因应指明旧 run 与阻塞请求: %q", c2.Reason)
		}
		if len(e.Projection().Runs) != runsBefore {
			t.Fatalf("拒绝不得新建第 3 个 run: before=%d after=%d", runsBefore, len(e.Projection().Runs))
		}
	})
}

// TestQuestionAnswerRejectsWriteMemberAndMissingBinding 覆盖“错误成员”：
// 可写成员（sandbox=workspace-write）的只读步骤产出 pending 问题 → 卡片不可答、action disabled、命令拒绝且零变更；
// 缺失冻结绑定/角色时 questionAnswerable 也拒绝（卡片 claims 与 handler 共用判据）。
func TestQuestionAnswerRejectsWriteMemberAndMissingBinding(t *testing.T) {
	const (
		runID = "run-qa-writemember"
		sid   = "sess-run-qa-writemember"
	)
	raw := `{"questions":[{"id":"Q-1","text":"可写成员问的问题？","options":["是"],"blocking":true}]}`
	env := newAutoMergeEnv(t, "env-qa-writemember", nil)
	root := t.TempDir()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if err := writeOutboxQuestions(spec, raw); err != nil {
			return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
		}
		return questionStepSuccess(spec, "done"), nil
	}
	e, _ := newCardsEngine(t, root, runner)
	// 无首条输入 → 只有 run，无初始步骤；再提交一个 ReadOnly=true 的只读步骤（成员本身可写）。
	started := startQuestionAnswerSession(t, e, env, sid, runID, "workspace-write", nil, "")
	if started.Status != "started" {
		t.Fatalf("无输入 session.start 应返回 started: %+v", started)
	}
	sub, err := e.Submit(Command{
		ID: "qa-writemember-step", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "qa-writemember-s1", MemberID: "analyst.analyst",
			Cwd: env.wtPath, Worktree: env.wtPath, Kind: StepKindContinue, ReadOnly: true,
			Prompt: "请提出一个澄清问题",
			ActionPlan: agent.ActionPlan{
				ID: "ap-qa-writemember", MemberID: "analyst.analyst",
				WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"},
			},
		}),
	})
	if err != nil || !sub.Accepted {
		t.Fatalf("提交只读步骤失败: res=%+v err=%v", sub, err)
	}
	waitCardStepDone(t, e, runID, "qa-writemember-s1")
	p := e.Projection()
	if len(p.Runs[runID].Questions) != 1 || p.Runs[runID].Questions[0].Status != questionPending {
		t.Fatalf("前置：可写成员的只读步骤也应产生 pending 问题（用于验证回答成员限制）: %+v", p.Runs[runID].Questions)
	}
	req := p.Runs[runID].Questions[0]
	if req.MemberID != "analyst.analyst" || !req.Blocking {
		t.Fatalf("前置请求字段不符: %+v", req)
	}
	card, ok := cardByID(p.Cards, "card-"+req.ID)
	if !ok || card.Question == nil || card.Question.CanAnswer || card.Question.AnswerReason == "" ||
		!strings.Contains(card.Question.AnswerReason, "read-only") ||
		len(card.Actions) != 1 || card.Actions[0].Enabled || card.Actions[0].Reason != card.Question.AnswerReason {
		t.Fatalf("可写成员的问题卡必须不可答/disabled 并说明非只读原因: question=%+v actions=%+v", card.Question, card.Actions)
	}
	assertCardsClaimsP4b(t, p.Cards)

	before := e.Projection()
	beforeMsgs, _ := e.feed.Read(runID)
	res, err := e.Submit(answerCommand(t, "qa-writemember-answer", sid, runID, req.ID, req.Digest, map[string]string{"Q-1": "是"}))
	if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Reason == "" || !strings.Contains(res.Reason, "read-only") {
		t.Fatalf("为可写成员建立只读回答续步必须拒绝: res=%+v err=%v", res, err)
	}
	after := e.Projection()
	if !reflect.DeepEqual(before.Runs[runID], after.Runs[runID]) || !reflect.DeepEqual(before.Cards, after.Cards) {
		t.Fatalf("错误成员拒绝不得改动 run/cards")
	}
	if msgs, _ := e.feed.Read(runID); len(msgs) != len(beforeMsgs) {
		t.Fatalf("错误成员拒绝不得写 feed: before=%d after=%d", len(beforeMsgs), len(msgs))
	}
	if len(runner.snapshotCalls()) != 1 {
		t.Fatalf("错误成员拒绝不得启动 Runner: %d", len(runner.snapshotCalls()))
	}

	// 缺失绑定/角色：questionAnswerable 必须拒绝（handler 也走同一判据）。
	sessCopy := cloneSession(*e.sessions[sid])
	delete(sessCopy.Bindings, string(req.MemberID))
	if ok, why := questionAnswerable(e.runs[runID], &sessCopy, req); ok || !strings.Contains(why, "不在冻结会话") {
		t.Fatalf("缺失绑定/角色时 questionAnswerable 应拒绝: ok=%v why=%q", ok, why)
	}
	sessCopy2 := cloneSession(*e.sessions[sid])
	delete(sessCopy2.Roles, string(req.MemberID))
	if ok, why := questionAnswerable(e.runs[runID], &sessCopy2, req); ok || !strings.Contains(why, "不在冻结会话") {
		t.Fatalf("缺失角色时 questionAnswerable 应拒绝: ok=%v why=%q", ok, why)
	}
}

// TestQuestionCardClaimsMatchAnswerability 覆盖 P4b 卡片 claims 与命令接受判据的一致性：
// pending 空闲 → CanAnswer=true/enabled；run 有在飞步骤 → pending 卡 CanAnswer=false + disabled answer 动作
// 且同 payload 的命令被拒绝（零变更、不缓存）；在飞步骤完成 → 恢复可答，同 ID 重试成功；answered 后卡无 enabled 动作。
func TestQuestionCardClaimsMatchAnswerability(t *testing.T) {
	const (
		runID = "run-qa-claims"
		sid   = "sess-run-qa-claims"
	)
	raw := `{"questions":[{"id":"Q-1","text":"claims 对齐问题？","options":["A","B"],"blocking":true}]}`
	env := newAutoMergeEnv(t, "env-qa-claims", nil)
	root := t.TempDir()
	started := make(chan struct{})
	var startedOnce sync.Once
	release := make(chan struct{})
	var releaseOnce sync.Once
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.ID == "qa-busy-step" {
			startedOnce.Do(func() { close(started) })
			<-release
			return questionStepSuccess(spec, "busy step done"), nil
		}
		if spec.ID == "step-"+runID+"-1" {
			if err := writeOutboxQuestions(spec, raw); err != nil {
				return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, err
			}
		}
		return questionStepSuccess(spec, "done"), nil
	})
	e, _ := newCardsEngine(t, root, runner)
	defer func() { releaseOnce.Do(func() { close(release) }) }()
	first := startQuestionAnswerSession(t, e, env, sid, runID, "read-only", nil, "请先问清楚")
	waitCardStepDone(t, e, runID, first.StepID)
	req := e.Projection().Runs[runID].Questions[0]
	if c, ok := cardByID(e.Projection().Cards, "card-"+req.ID); !ok || c.Question == nil || !c.Question.CanAnswer ||
		len(c.Actions) != 1 || !c.Actions[0].Enabled {
		t.Fatalf("空闲时 pending 卡应 CanAnswer=true/enabled: question=%+v actions=%+v", c.Question, c.Actions)
	}
	// 共享判据（卡片 claims 与 handler 同源）边角：
	//   - 成员存在未证实停止锁时 canAdmit 会拒只读续步 → 判据不可答并给出锁原因（不让用户对必被卡的步骤作答）；
	//   - 确定性续步 ID 已被占用（pending+已有 step 的状态不一致）→ 判据不可答，handler 同判据拒绝。
	sessLocked := cloneSession(*e.sessions[sid])
	lockedMB := sessLocked.Bindings[string(req.MemberID)]
	lockedMB.Locked = true
	lockedMB.LockedStepID = "qa-lock-owner"
	lockedMB.LockReason = "取消后未证实工具/副作用已停止"
	sessLocked.Bindings[string(req.MemberID)] = lockedMB
	if ok, why := questionAnswerable(e.runs[runID], &sessLocked, req); ok || !strings.Contains(why, "未证实停止锁") {
		t.Fatalf("成员未证实停止锁定时 questionAnswerable 应拒绝: ok=%v why=%q", ok, why)
	}
	collide := cloneRun(*e.runs[runID])
	collide.Steps[answerStepID(req.ID)] = &Step{
		StepSpec: StepSpec{ID: answerStepID(req.ID), RunID: runID, SessionID: sid, MemberID: req.MemberID, Kind: StepKindContinue, ReadOnly: true},
		Status:   StepDone,
	}
	if ok, why := questionAnswerable(&collide, e.sessions[sid], req); ok || !strings.Contains(why, "已被占用") {
		t.Fatalf("续步 ID 已被占用时 questionAnswerable 应拒绝: ok=%v why=%q", ok, why)
	}

	// 同 run 追加一个会阻塞的在飞步骤（同成员）→ 问题仍 pending，但卡片不可答且命令拒绝。
	busy, err := e.Submit(Command{
		ID: "qa-busy-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "qa-busy-step", MemberID: "analyst.analyst",
			Cwd: env.wtPath, Worktree: env.wtPath, Kind: StepKindContinue, ReadOnly: true,
			Prompt: "一个仍在执行的只读步骤",
			ActionPlan: agent.ActionPlan{
				ID: "ap-qa-busy", MemberID: "analyst.analyst",
				WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"},
			},
		}),
	})
	if err != nil || !busy.Accepted {
		t.Fatalf("提交在飞步骤失败: res=%+v err=%v", busy, err)
	}
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("等待被阻塞的只读步骤启动超时")
	}
	waitCond(t, 30*time.Second, "qa-busy-step running", func() bool {
		return stepByID(e.Projection(), runID, "qa-busy-step").Status == StepRunning
	})
	p := e.Projection()
	card, ok := cardByID(p.Cards, "card-"+req.ID)
	if !ok || card.Question == nil || card.Question.CanAnswer || card.Question.AnswerReason == "" ||
		!strings.Contains(card.Question.AnswerReason, "在飞") ||
		len(card.Actions) != 1 || card.Actions[0].Action != CardActionAnswer || card.Actions[0].Enabled ||
		card.Actions[0].Reason != card.Question.AnswerReason {
		t.Fatalf("run 有在飞步骤时 pending 卡必须 CanAnswer=false + disabled answer 动作并给一致原因: question=%+v actions=%+v", card.Question, card.Actions)
	}
	assertCardsClaimsP4b(t, p.Cards)

	before := e.Projection()
	beforeMsgs, _ := e.feed.Read(runID)
	cmd := answerCommand(t, "qa-busy-answer", sid, runID, req.ID, req.Digest, map[string]string{"Q-1": "A"})
	res, err := e.Submit(cmd)
	if err == nil || !errors.Is(err, ErrBadCommand) || res.Accepted || res.Reason == "" || !strings.Contains(res.Reason, "在飞") {
		t.Fatalf("run 有在飞步骤时 questions.answer 必须拒绝且说明原因: res=%+v err=%v", res, err)
	}
	after := e.Projection()
	if !reflect.DeepEqual(before.Runs[runID], after.Runs[runID]) || !reflect.DeepEqual(before.Cards, after.Cards) {
		t.Fatalf("在飞拒绝不得改动 run/cards")
	}
	if msgs, _ := e.feed.Read(runID); len(msgs) != len(beforeMsgs) {
		t.Fatalf("在飞拒绝不得写 feed: before=%d after=%d", len(beforeMsgs), len(msgs))
	}
	if _, cached := e.ledger[cmd.ID]; cached {
		t.Fatal("在飞拒绝不应被缓存进 ledger")
	}
	// 暂时不可答（run 有在飞步骤）但结构上可答的 blocking pending 仍必须阻断普通 continue：
	// 否则“等待在飞步骤结束”期间用户可绕过待答问题开新 run（I1 的正常阻塞保护不能削弱）。
	cont, contErr := e.Submit(Command{
		ID: "qa-busy-continue", SessionID: sid, Kind: CmdContinue,
		Payload: mustJSON(ContinuePayload{UserInput: "绕过待答问题", MemberID: "analyst.analyst"}),
	})
	if contErr == nil || !errors.Is(contErr, ErrBadCommand) || cont.Accepted || cont.Status != "blocked-by-question" ||
		!strings.Contains(cont.Reason, req.ID) || !strings.Contains(cont.Reason, "questions.answer") {
		t.Fatalf("run 有在飞步骤时正常 blocking pending 仍应阻断 continue: res=%+v err=%v", cont, contErr)
	}
	if len(e.Projection().Runs) != 1 {
		t.Fatalf("blocking 拒绝不得新建 run: %d", len(e.Projection().Runs))
	}
	if _, cached := e.ledger["qa-busy-continue"]; cached {
		t.Fatal("blocking 拒绝不应被缓存进 ledger")
	}

	// 放行在飞步骤 → run 空闲 → 卡恢复可答；同 ID 重试成功。
	releaseOnce.Do(func() { close(release) })
	waitCardStepDone(t, e, runID, "qa-busy-step")
	p2 := e.Projection()
	if c, ok := cardByID(p2.Cards, "card-"+req.ID); !ok || c.Question == nil || !c.Question.CanAnswer || c.Question.AnswerReason != "" ||
		len(c.Actions) != 1 || !c.Actions[0].Enabled {
		t.Fatalf("在飞步骤完成后 pending 卡应恢复可答: question=%+v actions=%+v", c.Question, c.Actions)
	}
	assertCardsClaimsP4b(t, p2.Cards)
	res2, err := e.Submit(cmd)
	if err != nil || !res2.Accepted || res2.Duplicate || res2.Status != questionAnswered || res2.StepID != answerStepID(req.ID) {
		t.Fatalf("在飞解除后同 ID 重试应成功: res=%+v err=%v", res2, err)
	}
	waitCardStepDone(t, e, runID, res2.StepID)
	p3 := e.Projection()
	answered, ok := cardByID(p3.Cards, "card-"+req.ID)
	if !ok || answered.Question == nil || answered.Question.CanAnswer || answered.Question.AnswerReason == "" ||
		!strings.Contains(answered.Question.AnswerReason, "已回答") || len(answered.Actions) != 0 {
		t.Fatalf("answered 卡必须不可答/无 enabled 动作并说明已回答: question=%+v actions=%+v", answered.Question, answered.Actions)
	}
	assertCardsClaimsP4b(t, p3.Cards)
}

// TestAbandonCardUsesExistingStopAbandonWithConfirm 覆盖 §6 P4b Engine abandon 行：
// 真实取消未证实 → abandon 卡声明 enabled dangerous 的 stop.abandon；缺 Confirmed/Reason/Actor → 拒绝零变更；
// 小驼峰 payload（workbench 实际编码）确认成功 → 复用 cmdAbandonStop：Abandoned/Warning 持久、tombstone/锁/写域不消除；
// 已 Abandoned 卡只剩 disabled 动作；重开后仍保留且 disabled。
func TestAbandonCardUsesExistingStopAbandonWithConfirm(t *testing.T) {
	env := newAutoMergeEnv(t, "env-qa-abandon", nil)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		<-release
		return StepResult{Err: ctx.Err(), WriteState: WriteUnknown}, nil
	})
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	runID := env.runID
	const stepID = "qa-abandon-s1"
	submit, err := e.Submit(Command{
		ID: "qa-abandon-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: stepID, MemberID: "coder.c1",
			Cwd: env.wtPath, Worktree: env.wtPath, Owns: []string{"src/a.txt"},
			Prompt: "写一个等待取消的任务，用于真实放弃等待确认",
		}),
	})
	if err != nil || !submit.Accepted {
		t.Fatalf("提交可取消步骤失败: res=%+v err=%v", submit, err)
	}
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("等待 Runner 启动超时")
	}
	waitCond(t, 30*time.Second, "step running", func() bool {
		return stepByID(e.Projection(), runID, stepID).Status == StepRunning
	})
	if _, err := e.Submit(Command{
		ID: "qa-abandon-cancel", RunID: runID, Kind: CmdCancelStep,
		Payload: mustJSON(CancelPayload{RunID: runID, StepID: stepID}),
	}); err != nil {
		t.Fatalf("step.cancel 失败: %v", err)
	}
	waitCond(t, 30*time.Second, "step cancelling", func() bool {
		return stepByID(e.Projection(), runID, stepID).Status == StepCancelling
	})
	abandonCardID := "card-abandon-" + runID + "-" + stepID
	card, ok := cardByID(e.Projection().Cards, abandonCardID)
	if !ok || card.Abandon == nil {
		t.Fatalf("cancelling 未证实停止应发 abandon 卡: %v", cardIDs(e.Projection().Cards))
	}
	if card.Abandon.StopProven || card.Abandon.Abandoned {
		t.Fatalf("真实取消未证实停止的卡不得假称 StopProven/Abandoned: %+v", card.Abandon)
	}
	if len(card.Actions) != 1 || card.Actions[0].Action != CardActionAbandon || card.Actions[0].CommandKind != CmdAbandonStop ||
		!card.Actions[0].Enabled || !card.Actions[0].Dangerous || card.Actions[0].Label != "放弃等待" || card.Actions[0].Reason != "" {
		t.Fatalf("真实取消未证实停止应 enabled dangerous 的 stop.abandon 动作（含真实 tombstone）: %+v", card.Actions)
	}
	assertCardsClaimsP4b(t, e.Projection().Cards)
	if ts, ok, err := e.scopes.Tombstone(scopeIntentID(e.runs[runID].Steps[stepID])); err != nil || !ok || ts.Phase != ScopePhaseCancelling {
		t.Fatalf("前置：应有 cancelling 的真实 scope 墓碑: ts=%+v ok=%v err=%v", ts, ok, err)
	}

	// 缺确认/原因/Actor：全部拒绝且零变更（既有 cmdAbandonStop 的 plain error 会被 ledger 缓存，这是既有语义；
	// 这里每个坏 payload 用独立 ID，并断言无状态变化）。
	badPayloads := map[string]string{
		"qa-abandon-bad-unconfirmed": `{"confirmed":false,"reason":"外部任务已接管","actor":"local-user","stepId":"` + stepID + `"}`,
		"qa-abandon-bad-reason":      `{"confirmed":true,"reason":"   ","actor":"local-user","stepId":"` + stepID + `"}`,
		"qa-abandon-bad-actor":       `{"confirmed":true,"reason":"外部任务已接管","actor":"","stepId":"` + stepID + `"}`,
		"qa-abandon-bad-empty":       `{}`,
	}
	before := e.Projection()
	beforeMsgs, _ := e.feed.Read(runID)
	beforeEvents, _ := e.Store().ReadEvents(runID)
	for id, payload := range badPayloads {
		res, err := e.Submit(Command{ID: id, RunID: runID, Kind: CmdAbandonStop, Payload: json.RawMessage(payload)})
		if err == nil || res.Accepted {
			t.Fatalf("缺确认/原因/actor 的放弃必须拒绝（%s）: res=%+v err=%v", id, res, err)
		}
	}
	after := e.Projection()
	if !reflect.DeepEqual(before.Runs[runID], after.Runs[runID]) || !reflect.DeepEqual(before.Cards, after.Cards) {
		t.Fatalf("坏放弃命令不得改动 run/cards: before=%+v after=%+v", before.Runs[runID], after.Runs[runID])
	}
	if msgs, _ := e.feed.Read(runID); len(msgs) != len(beforeMsgs) {
		t.Fatalf("坏放弃命令不得写 feed: before=%d after=%d", len(beforeMsgs), len(msgs))
	}
	if evs, _ := e.Store().ReadEvents(runID); len(evs.Records) != len(beforeEvents.Records) {
		t.Fatalf("坏放弃命令不得写事件: before=%d after=%d", len(beforeEvents.Records), len(evs.Records))
	}
	if got := len(e.Projection().Runs[runID].Abandonments); got != 0 {
		t.Fatalf("坏放弃命令不得追加 Abandonment: %d", got)
	}

	// 放行 Runner：取消返回但无停止事实 → cancelled 仍未证实，卡片仍 enabled。
	releaseOnce.Do(func() { close(release) })
	waitCond(t, 45*time.Second, "step cancelled without stop facts", func() bool {
		return stepByID(e.Projection(), runID, stepID).Status == StepCancelled
	})
	p := e.Projection()
	card, ok = cardByID(p.Cards, abandonCardID)
	if !ok || card.Abandon == nil || card.Abandon.StopProven || card.Abandon.Abandoned || card.Status != StepCancelled {
		t.Fatalf("未证实停止的 cancelled 卡不得显示安全停止/已放弃: %+v", card.Abandon)
	}
	if len(card.Actions) != 1 || !card.Actions[0].Enabled || !card.Actions[0].Dangerous || card.Actions[0].Action != CardActionAbandon {
		t.Fatalf("cancelled 未证实停止（真实取消 + cancelling tombstone）仍应 enabled 放弃动作: %+v", card.Actions)
	}

	// 真实 stop.abandon：payload 用 workbench 实际发送的小驼峰字段（无 At/TombstoneID）。
	const abandonReason = "外部任务已人工接管，不再等待自动停止证据"
	confirm := Command{
		ID: "qa-abandon-confirm", RunID: runID, Kind: CmdAbandonStop,
		Payload: mustJSON(map[string]any{"confirmed": true, "actor": "local-user", "reason": abandonReason, "stepId": stepID}),
	}
	abRes, err := e.Submit(confirm)
	if err != nil || !abRes.Accepted {
		t.Fatalf("小驼峰 ConfirmAbandon payload 应被真实 stop.abandon 接受: res=%+v err=%v", abRes, err)
	}
	if abRes.Status != "abandoned" || abRes.StepID != stepID || abRes.RunID != runID || abRes.Reason == "" {
		t.Fatalf("放弃结果字段不符: %+v", abRes)
	}
	waitCond(t, 30*time.Second, "abandon card reflects abandoned decision", func() bool {
		cp := e.Projection()
		cc, ok := cardByID(cp.Cards, abandonCardID)
		return ok && cc.Abandon != nil && cc.Abandon.Abandoned
	})
	p = e.Projection()
	card, ok = cardByID(p.Cards, abandonCardID)
	if !ok || card.Abandon == nil {
		t.Fatalf("放弃后卡应保留在同一 ID: %v", cardIDs(p.Cards))
	}
	if !card.Abandon.Abandoned || card.Abandon.StopProven || card.Abandon.StepStatus != StepCancelled || card.Status != StepCancelled {
		t.Fatalf("放弃后必须保留真实 cancelled/StopProven=false：%+v", card.Abandon)
	}
	for _, want := range []string{"用户放弃等待", abandonReason, "local-user", "原写域", "停止未证实"} {
		if !strings.Contains(card.Abandon.Warning, want) {
			t.Fatalf("Abandoned 卡 Warning 应保留真实原因/操作者/阻断说明，缺少 %q: %q", want, card.Abandon.Warning)
		}
	}
	if card.Reason != card.Abandon.Warning {
		t.Fatalf("卡 Reason 应保留同一 Warning: %q != %q", card.Reason, card.Abandon.Warning)
	}
	if len(card.Actions) != 1 || card.Actions[0].Action != CardActionAbandon || card.Actions[0].CommandKind != CmdAbandonStop ||
		card.Actions[0].Enabled || !card.Actions[0].Dangerous || card.Actions[0].Reason == "" {
		t.Fatalf("已 Abandoned 卡只能有 disabled 的 abandon 动作并带真实原因: %+v", card.Actions)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// 既有 cmdAbandonStop 语义：Abandonment 持久化、tombstone 不消除、成员锁/写域阻断保留、事件/feed 齐全。
	run := p.Runs[runID]
	if len(run.Abandonments) != 1 {
		t.Fatalf("应持久化唯一 Abandonment: %+v", run.Abandonments)
	}
	ab := run.Abandonments[0]
	if ab.StepID != stepID || ab.TombstoneID == "" || ab.Reason != abandonReason || ab.Actor != "local-user" || !ab.Confirmed || ab.Time.IsZero() || ab.MemberID != "coder.c1" {
		t.Fatalf("Abandonment 字段不符: %+v", ab)
	}
	if !strings.Contains(ab.TombstoneID, stepID) {
		t.Fatalf("Abandonment.TombstoneID 应绑定真实 scope intent: %q", ab.TombstoneID)
	}
	ts, hasTS, terr := e.scopes.Tombstone(ab.TombstoneID)
	if terr != nil || !hasTS {
		t.Fatalf("放弃后 scope tombstone 必须保留（不得消除）: has=%v err=%v", hasTS, terr)
	}
	if ts.Phase != ScopePhaseAbandoned || ts.AbandonReason != abandonReason || ts.AbandonActor != "local-user" || len(ts.WriteKeys) == 0 {
		t.Fatalf("scope tombstone 应为 abandoned 且保留原写键/原因/操作者: %+v", ts)
	}
	storeTS := mustLoadStoreTombstones(e.Store(), runID)
	foundStoreTS := false
	for _, tsv := range storeTS {
		if strings.HasPrefix(tsv.ID, ab.TombstoneID) {
			foundStoreTS = true
			if tsv.Released {
				t.Fatalf("放弃不得释放 store 墓碑: %+v", tsv)
			}
		}
	}
	if !foundStoreTS {
		t.Fatalf("放弃后 store meta 墓碑应保留: %+v", storeTS)
	}
	sb := e.sessions[run.SessionID].Bindings["coder.c1"]
	if !sb.Locked || sb.LockedStepID != stepID {
		t.Fatalf("放弃等待不得解除未证实停止的成员锁: %+v", sb)
	}
	events, err := e.Store().ReadEvents(runID)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	sawStopAbandoned := false
	for _, rec := range events.Records {
		if rec.Kind == "stop.abandoned" && strings.Contains(rec.Body, abandonReason) {
			sawStopAbandoned = true
		}
	}
	if !sawStopAbandoned {
		t.Fatal("放弃等待应写 stop.abandoned 审计事件")
	}
	feedMsgs, err := e.feed.Read(runID)
	if err != nil {
		t.Fatalf("read feed: %v", err)
	}
	sawAbandonFeed := false
	for _, m := range feedMsgs {
		if m.Kind == KindSystem && strings.HasPrefix(m.ID, "feed-system-abandon-"+stepID+"-") {
			sawAbandonFeed = true
			for _, want := range []string{"已放弃等待", abandonReason, "local-user", "tombstone", "保留"} {
				if !strings.Contains(m.Body, want) {
					t.Fatalf("放弃 feed 正文缺少 %q: %q", want, m.Body)
				}
			}
		}
	}
	if !sawAbandonFeed {
		t.Fatal("放弃等待应写 system feed（含真实原因/操作者/tombstone 保留）")
	}

	// 重开真实 store/Engine：Abandoned/Warning/墓碑/锁/disabled claims 持久，不自动重跑模型。
	root := e.Store().Root()
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := e.Store().Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	calls := 0
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		calls++
		return StepResult{}, fmt.Errorf("重开后不得自动调用模型")
	}), MaxRounds: 3})
	if err != nil {
		t.Fatalf("NewEngine after reopen: %v", err)
	}
	defer e2.Close()
	p2 := e2.Projection()
	card2, ok := cardByID(p2.Cards, abandonCardID)
	if !ok || card2.Abandon == nil || !card2.Abandon.Abandoned || card2.Abandon.StopProven ||
		card2.Abandon.StepStatus != StepCancelled || card2.Status != StepCancelled {
		t.Fatalf("重开后 Abandoned/Warning 应保持、绝不显示 StopProven: %+v", card2.Abandon)
	}
	for _, want := range []string{"用户放弃等待", abandonReason, "local-user", "原写域", "停止未证实"} {
		if !strings.Contains(card2.Abandon.Warning, want) {
			t.Fatalf("重开后 Warning 丢失 %q: %q", want, card2.Abandon.Warning)
		}
	}
	if len(card2.Actions) != 1 || card2.Actions[0].Enabled || card2.Actions[0].Reason == "" {
		t.Fatalf("重开后已 Abandoned 卡仍只能 disabled: %+v", card2.Actions)
	}
	assertCardsClaimsP4b(t, p2.Cards)
	if ts2, ok2, err2 := e2.scopes.Tombstone(ab.TombstoneID); err2 != nil || !ok2 || ts2.Phase != ScopePhaseAbandoned {
		t.Fatalf("重开后 abandoned tombstone 应保留: ts=%+v ok=%v err=%v", ts2, ok2, err2)
	}
	if calls != 0 {
		t.Fatalf("重开后不得自动调用模型: %d", calls)
	}
}
