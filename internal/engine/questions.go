package engine

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"coagents/internal/agent"
)

// 回答续步与回答 feed 的确定性 ID 前缀：同一问题请求永远映射到同一 step/消息，
// 不依赖 e.seq（loadFromDisk 不恢复 seq），崩溃重放/重启后也不会重复建步或写第二条回答。
const (
	questionAnswerStepPrefix = "step-answer-"
	questionAnswerFeedPrefix = "feed-answer-"
)

// answerStepID 返回问题请求对应的回答续步 ID（step-answer-<requestID>）。
func answerStepID(requestID string) string { return questionAnswerStepPrefix + requestID }

// answerFeedMessageID 返回问题请求对应的回答 feed 消息 ID（feed-answer-<requestID>）。
func answerFeedMessageID(requestID string) string { return questionAnswerFeedPrefix + requestID }

// rejectQuestionAnswer 统一生成 questions.answer 的确定性拒绝结果：Accepted=false，Reason 给出真实原因，
// 错误包装 ErrBadCommand，使 handleCommand 不把本次拒绝永久缓存进 ledger（例如 run 繁忙、feed 暂时
// 写失败等状态可在用户操作或故障修复后改变，同一 ID 重试应重新校验而不是永远得到旧的拒绝结果）。
func rejectQuestionAnswer(res CommandResult, cause error, format string, args ...any) (CommandResult, error) {
	res.Accepted = false
	res.Reason = fmt.Sprintf(format, args...)
	if cause != nil {
		return res, fmt.Errorf("%w: %s: %w", ErrBadCommand, res.Reason, cause)
	}
	return res, fmt.Errorf("%w: %s", ErrBadCommand, res.Reason)
}

// questionPendingAnswerable 判断一个 pending 请求的“结构性”可答条件（不依赖其它步骤是否在飞/run 是否结束）：
// 原提问步骤已只读完成且同成员、成员在冻结绑定/角色中且为只读、成员无未证实停止锁、摘要非空、
// 确定性续步 ID 尚未被占用。它供 questionAnswerable（完整判据）与 blocking 闸门共用，后者据此区分
// “暂时不可答（在飞步骤）”与“永久不可答（写成员/缺绑定/续步冲突/成员锁）”。
func questionPendingAnswerable(st *RunState, sess *SessionState, req QuestionRequest) (bool, string) {
	if st == nil {
		return false, "run 不存在，不能回答问题"
	}
	switch req.Status {
	case questionPending:
	case questionAnswered:
		return false, fmt.Sprintf("问题已回答（actionID=%s，续步=%s），仅只读展示，不能再次提交回答", req.AnswerActionID, req.AnswerStepID)
	case questionSuperseded:
		return false, "问题已被同一 run 的新问题批次取代（已过期），不能回答"
	default:
		return false, fmt.Sprintf("问题请求状态 %q 未知，不能回答", req.Status)
	}
	if req.StepID == "" {
		return false, "问题请求缺少原提问步骤，无法确定回答续步的成员与工作树"
	}
	originStep := st.Steps[req.StepID]
	if originStep == nil {
		return false, fmt.Sprintf("问题请求绑定的原提问步骤 %s 不存在，无法确定回答续步", req.StepID)
	}
	if originStep.MemberID != req.MemberID {
		return false, fmt.Sprintf("问题请求成员 %s 与原提问步骤 %s 的成员 %s 不一致", req.MemberID, originStep.ID, originStep.MemberID)
	}
	if !originStep.ReadOnly {
		return false, fmt.Sprintf("原提问步骤 %s 不是只读步骤，拒绝以只读回答续步绕过写权限", originStep.ID)
	}
	if originStep.Status != StepDone {
		return false, fmt.Sprintf("原提问步骤 %s 当前状态为 %s（不是 done），不能在该 run 续步回答", originStep.ID, originStep.Status)
	}
	if req.Digest == "" {
		return false, "问题请求缺少持久化摘要，不能用调用方摘要代替"
	}
	mb, role, err := frozenMember(sess, req.MemberID)
	if err != nil {
		return false, fmt.Sprintf("提问成员 %s 不在冻结会话的成员绑定/角色规则中: %v", req.MemberID, err)
	}
	if !isReadOnlyMember(sess, req.MemberID) {
		return false, fmt.Sprintf("提问成员 %s 的角色沙箱为 %q，不是 read-only；拒绝为写成员建立只读回答续步", req.MemberID, role.Sandbox)
	}
	if mb.Locked {
		return false, fmt.Sprintf("成员 %s 存在未证实停止锁（%s），回答续步暂不能准入；请先处理停止证据/成员锁", req.MemberID, mb.LockReason)
	}
	if st.Steps[answerStepID(req.ID)] != nil {
		return false, fmt.Sprintf("回答续步 ID %s 已被占用（原请求仍为 pending，状态不一致），拒绝覆盖现有步骤", answerStepID(req.ID))
	}
	return true, ""
}

// questionAnswerable 判断某个问题请求此刻是否可由 questions.answer 接受；卡片 claims 与命令 handler 共用
// 同一判据，避免“按钮 enabled 但命令必拒”。true 时 reason 为空；false 时 reason 是给用户看的具体原因。
//
// 在结构性条件之外还要求：run 未结束、没有排队/在飞/取消中步骤。问题通常由无包只读步骤完成后产生，
// 此时 run 为 idle；若仍有在飞步骤则拒绝同 run 续步，避免两个步骤并发搅乱成员后端会话/写域。
// 注意：本判据不复制 canAdmit 的写域墓碑/读域检查；回答被接受后续步仍要过调度器准入，可能因其它
// 未证实停止 tombstone 等安全屏障暂时留在队列（与 session.continue 接受语义一致，见 HANDOFF 限制）。
func questionAnswerable(st *RunState, sess *SessionState, req QuestionRequest) (bool, string) {
	if ok, why := questionPendingAnswerable(st, sess, req); !ok {
		return false, why
	}
	if st.Finished {
		return false, "run 已结束，不能在同一 run 续步回答"
	}
	for _, s := range st.Steps {
		if s == nil {
			continue
		}
		if s.Status == StepQueued || s.Status == StepRunning || s.Status == StepCancelling {
			return false, fmt.Sprintf("run 仍有排队/在飞/取消中步骤 %s（%s），需等待其结束后才能回答，避免与回答续步并发", s.ID, s.Status)
		}
	}
	return true, ""
}

// answersEqual 比较两份答案是否逐 key 原文相等（用于同一 actionID 崩溃重放对账）。
func answersEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// answerFeedRefs 是回答消息的确定性 refs：原提问步骤在首位（供 Store.FeedMessage.StepID 绑定），
// 其余引用显式绑定卡片/请求/摘要/续步/详情；不含 CardRef。
func answerFeedRefs(st *RunState, req QuestionRequest, stepID string) []string {
	return feedRefs(req.StepID, "card:card-"+req.ID, "request:"+req.ID, "digest:"+req.Digest, "answer-step:"+stepID, "detail:"+st.ID)
}

// reconcileAnsweredQuestionAnswer 处理“ledger 缺失但 run 已 answered 且 AnswerActionID==cmd.ID”的崩溃/重放对账：
// 只有摘要、答案原文、AnsweredAt、确定性续步 ID 与步骤字段、以及 feed 消息内容全部一致时才返回原 accepted
// 结果（Duplicate=true），绝不重复写 feed/建步。若续步仍是 StepQueued 但不在调度队列（用于其它持久态场景：
// 历史版本/异常崩溃留下的 answered+queued 但未入队状态，或重启后队列尚未恢复），先确保持久化成功再重新入队，
// 由 handleCommand 启动一次。当前 handler persistRun 失败会回滚内存（请求回 pending），不依赖本分支恢复。
func (e *Engine) reconcileAnsweredQuestionAnswer(cmd Command, p QuestionAnswerPayload, st *RunState, req QuestionRequest, res CommandResult) (CommandResult, error) {
	if p.Digest != req.Digest || !answersEqual(p.Answers, req.Answers) {
		return rejectQuestionAnswer(res, ErrCandidateMismatch, "同一 actionID %s 已记录的回答与本次 payload 不一致（摘要或答案不同），拒绝重复提交", cmd.ID)
	}
	if req.AnsweredAt.IsZero() {
		return rejectQuestionAnswer(res, nil, "回答已记录（actionID=%s）但缺少 AnsweredAt，持久态不一致；拒绝自动对账，请人工核对 engine-state", cmd.ID)
	}
	wantStepID := answerStepID(req.ID)
	if req.AnswerStepID == "" || req.AnswerStepID != wantStepID {
		return rejectQuestionAnswer(res, nil, "回答已记录但 AnswerStepID=%q 不是确定性续步 ID %q，持久态不一致；拒绝自动重复", req.AnswerStepID, wantStepID)
	}
	step := st.Steps[req.AnswerStepID]
	if step == nil || step.Kind != StepKindContinue || step.MemberID != req.MemberID || !step.ReadOnly ||
		step.RunID != st.ID || step.SessionID != st.SessionID || step.WorkPackageID != "" {
		return rejectQuestionAnswer(res, nil, "回答已记录但缺少匹配的只读回答续步 %q（成员/类型/readonly/run/session 不一致），拒绝自动重复；请人工核对 engine-state", req.AnswerStepID)
	}
	// 回答状态已记录必须有同一 ID/正文/refs 的 KindAnswer feed；缺失或内容不符时既不静默接受也不重写，
	// 交人工核对（防止篡改持久态或把缺失的权威用户消息伪装成已存在）。
	expected := FeedProjector{}.User(st.ID, KindAnswer, buildAnswerBody(req, req.Answers), answerFeedRefs(st, req, step.ID))
	expected = feedMessageWithID(expected, answerFeedMessageID(req.ID))
	feedMsgs, ferr := e.feed.Read(st.ID)
	if ferr != nil {
		return rejectQuestionAnswer(res, nil, "读取 run %s 的 feed 校验已记录回答失败: %v；拒绝自动重复", st.ID, ferr)
	}
	foundFeed := false
	for _, m := range feedMsgs {
		if m.ID != expected.ID {
			continue
		}
		if !feedMessageSameContent(m, expected) {
			return rejectQuestionAnswer(res, nil, "回答状态已记录但 feed 消息 %s 的正文/refs 与记录的答案不一致，拒绝自动重复；请人工核对", expected.ID)
		}
		foundFeed = true
		break
	}
	if !foundFeed {
		return rejectQuestionAnswer(res, nil, "回答状态已记录但缺少对应的 feed 消息 %s（可能被人为清理/损坏），拒绝自动重复或补写；请人工核对", expected.ID)
	}
	if step.Status == StepQueued && !e.stepQueuedInQueue(st.ID, step.ID) {
		// 先确保 answered+queued step 持久化成功，再入队；persist 失败时不入队，返回可再次重放的错误。
		if err := e.persistRun(st.ID); err != nil {
			res.Status = "persist-failed"
			res.StepID = step.ID
			return rejectQuestionAnswer(res, err, "回答已记录且续步已存在，但重新入队前持久化 run %s 失败；同一 actionID 可再次重放对账: %v", st.ID, err)
		}
		e.enqueueStep(st, step)
	}
	return CommandResult{
		Accepted: true, Duplicate: true, RunID: st.ID, SessionID: st.SessionID, StepID: step.ID,
		Status: questionAnswered, Reason: "该回答已由同一 actionID 记录（幂等对账），不重复写 feed、不重复建步",
		Data: mustJSON(map[string]string{"requestId": req.ID, "digest": req.Digest, "answerStepId": step.ID}),
	}, nil
}

// stepQueuedInQueue 判断 step 是否已在调度队列中（同一 run/step）。对账重新入队前用它避免重复入队。
func (e *Engine) stepQueuedInQueue(runID, stepID string) bool {
	for _, q := range e.queue {
		if q != nil && q.RunID == runID && q.StepID == stepID {
			return true
		}
	}
	return false
}

// cmdQuestionAnswer 处理 questions.answer：把用户对 pending 问题批次的回答写入原 run 的权威 feed，
// 并在同一 run 为原提问成员建立只读 StepKindContinue（不新建 run、不耗打回轮次）。
//
// 顺序约定：
//  1. 所有可失败校验（RunID/请求归属/摘要/未知 key/阻塞答案/成员只读/run 是否有在飞步骤）先做；
//  2. 校验通过后先写唯一一条 KindAnswer feed（写失败/ID 冲突则整条命令拒绝，不改 Request/不建 step）；
//  3. feed 落盘后才提交内存状态（request answered + 新 step），先 persistRun 成功，再 enqueueStep；
//  4. 持久化失败时**回滚内存**为旧 pending 请求（删除新 step、截断 StepOrder；保留已写 feed），返回
//     error（包装 ErrBadCommand 避免 handleCommand 缓存假失败）：Runner 不启动、不留 answered+queued 僵尸续步。
//     同答案重试（同/新 actionID）走正常 pending 路径（feed Append 同内容幂等）恢复一次；改答案得到
//     feed-write-conflict 提示（不覆盖既有回答）。同一请求换 actionID 回答已持久化 answered 时一律拒绝。
func (e *Engine) cmdQuestionAnswer(cmd Command) (CommandResult, error) {
	var p QuestionAnswerPayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false, Status: "rejected"}, err
	}
	res := CommandResult{Accepted: false, Status: "rejected", RunID: cmd.RunID}
	if strings.TrimSpace(cmd.RunID) == "" {
		return rejectQuestionAnswer(res, nil, "questions.answer 必须携带 Command.RunID；回答只绑定 Command.RunID 指定的 run")
	}
	// 严格按 Command.RunID 定位，不像 e.findRun 那样回落到 active run：错 RunID 必须拒绝且零变更。
	st := e.runs[cmd.RunID]
	if st == nil {
		return rejectQuestionAnswer(res, ErrNotFound, "run %s 不存在", cmd.RunID)
	}
	res.RunID = st.ID
	res.SessionID = st.SessionID
	sess := e.sessions[st.SessionID]
	if sess == nil {
		return rejectQuestionAnswer(res, ErrNotFound, "run %s 的会话 %s 不存在", st.ID, st.SessionID)
	}
	if !sess.Frozen {
		return rejectQuestionAnswer(res, nil, "会话 %s 尚未冻结，不能回答问题", sess.ID)
	}
	if strings.TrimSpace(p.RequestID) == "" {
		return rejectQuestionAnswer(res, nil, "payload.requestId 不能为空；回答必须绑定该 run 的待答请求")
	}
	idx := -1
	for i := range st.Questions {
		if st.Questions[i].ID == p.RequestID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return rejectQuestionAnswer(res, ErrCandidateMismatch, "请求 %s 不属于 run %s（该 run 没有这个待答问题批次）", p.RequestID, st.ID)
	}
	req := st.Questions[idx]

	// 业务幂等闸：已 answered 的请求只允许同一 actionID + 相同摘要/答案对账（ledger 丢失/崩溃重放），
	// 其它任何提交（换 actionID、换答案、换摘要）都拒绝，且不写 feed/不建步。
	if req.Status == questionAnswered {
		if req.AnswerActionID == cmd.ID {
			return e.reconcileAnsweredQuestionAnswer(cmd, p, st, req, res)
		}
		res.Status = questionAnswered
		return rejectQuestionAnswer(res, nil, "请求 %s 已由其它提交回答（actionID=%s，续步=%s），不能再回答", req.ID, req.AnswerActionID, req.AnswerStepID)
	}
	if req.Status == questionSuperseded {
		res.Status = questionSuperseded
		return rejectQuestionAnswer(res, nil, "请求 %s 已被同一 run 的新问题批次取代，不能再回答", req.ID)
	}
	if req.Status != questionPending {
		return rejectQuestionAnswer(res, nil, "请求 %s 状态 %q 未知，不能回答", req.ID, req.Status)
	}

	// 先校验请求/成员/run 工作态，再校验调用方给出的摘要与答案；任何拒绝都不产生状态变更。
	if ok, why := questionAnswerable(st, sess, req); !ok {
		return rejectQuestionAnswer(res, nil, "%s", why)
	}
	if p.Digest != req.Digest {
		return rejectQuestionAnswer(res, ErrCandidateMismatch, "payload.digest 与请求 %s 的持久摘要不一致，拒绝换摘要回答", req.ID)
	}
	known := make(map[string]struct{}, len(req.Questions))
	for _, q := range req.Questions {
		known[q.ID] = struct{}{}
	}
	var unknown []string
	for id := range p.Answers {
		if _, ok := known[id]; !ok {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return rejectQuestionAnswer(res, nil, "answers 含未知问题 key: %s（只接受请求 %s 的问题 ID）", strings.Join(unknown, "、"), req.ID)
	}
	if err := ValidateQuestionAnswers(req.Questions, p.Answers); err != nil {
		return rejectQuestionAnswer(res, nil, "回答未通过校验: %v", err)
	}

	// questionAnswerable 已确认 frozenMember/isReadOnlyMember/原步骤合法；这里取绑定用于构造同成员续步。
	mb, fr, err := frozenMember(sess, req.MemberID)
	if err != nil {
		return rejectQuestionAnswer(res, nil, "提问成员 %s 的冻结绑定无效: %v", req.MemberID, err)
	}
	if !isReadOnlyMember(sess, req.MemberID) {
		return rejectQuestionAnswer(res, nil, "提问成员 %s 不是只读成员，拒绝以只读回答续步", req.MemberID)
	}
	stepID := answerStepID(req.ID)

	now := nowUTC()
	// 权威 handoff 取自 run 的 handoff 目录（与 cmdResumeStep/cmdRetryRework 同源），不采信调用方 payload。
	authority := mustLoadAuthorityHandoff(e.st.RunDir(st.ID))
	plan := agent.ActionPlan{
		ID: "ap-answer-" + req.ID, MemberID: string(req.MemberID),
		WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"},
	}
	spec := StepSpec{
		ID: stepID, RunID: st.ID, SessionID: st.SessionID,
		MemberID: req.MemberID, RoleID: fr.RoleID,
		Cwd: firstNonEmpty(mb.Cwd, sess.Dir), Worktree: firstNonEmpty(mb.Worktree, mb.Cwd, sess.Dir),
		AgentID: mb.AgentID, Driver: mb.Driver, Entry: mb.Entry, EntryVersion: mb.EntryVersion,
		BackendSessionID: mb.BackendSessionID, Prompt: buildAnswerPrompt(req, p.Answers),
		Kind: StepKindContinue, Origin: originForSession(mb.BackendSessionID),
		ReadOnly: true,
		// 角色字段由 fillRoleStepSpec 从冻结会话补齐（RolePrompt/Approval/RoleOwns/Sandbox/Schema/Model）。
		ActionPlan:        plan,
		FrozenRulesDigest: sess.RulesDigest,
		HandoffInput:      authority,
	}
	fillRoleStepSpec(&spec, sess, req.MemberID)
	step := &Step{StepSpec: spec, Status: StepQueued, WriteState: WriteUnknown, CreatedAt: now}

	// 回答 feed 必须先于任何状态/步骤提交：写失败时整条命令不接受、不标 answered、不建 step、不入队。
	msg := FeedProjector{}.User(st.ID, KindAnswer, buildAnswerBody(req, p.Answers), answerFeedRefs(st, req, stepID))
	msg = feedMessageWithID(msg, answerFeedMessageID(req.ID))
	msg.At = now
	if feedErr := e.appendFeedMessage(st, msg, AuthorUser); feedErr != nil {
		if errors.Is(feedErr, ErrFeedIDConflict) {
			// feed 已存在同 ID（feed-answer-<requestID>）但正文/refs 不同的回答：典型于上次回答已写 feed、
			// 但 run 状态持久化未完成（崩溃/persist 失败窗口）。绝不覆盖既有用户回答，也不谎称“未写入 feed”。
			res.Status = "feed-write-conflict"
			return rejectQuestionAnswer(res, feedErr, "请求 %s 的 feed 中已有同 ID（feed-answer-%s）但内容不同的既有回答：可能上次回答已写入 feed 而状态持久化未完成（崩溃/持久化失败窗口）。本次未改动请求状态、未建续步；为避免覆盖既有回答，请核对聊天记录后按当时答案原文重新提交（相同答案可恢复），或人工处理", req.ID, req.ID)
		}
		res.Status = "feed-write-failed"
		return rejectQuestionAnswer(res, feedErr, "回答未写入 run %s 的 feed.jsonl，整条命令不接受、不建续步: %v", st.ID, feedErr)
	}

	// feed 已落盘：提交原请求的 answered 状态与新只读续步（同一 run、同成员、同 session/绑定/worktree/后端会话）。
	// 先保存旧请求与旧 StepOrder 长度：persistRun 失败时完整回滚内存（保留 feed）。否则 handleCommand
	// 的 error 路径会再次 persistRun 成功，把 answered+queued 留在磁盘/内存，而该 step 不在调度队列
	// （UI 只能按最新卡提交，无法用同 actionID 重放），成为永不执行的僵尸续步。
	oldReq := st.Questions[idx]
	oldOrderLen := len(st.StepOrder)
	req.Status = questionAnswered
	req.Answers = cloneAnswers(p.Answers)
	req.AnswerActionID = cmd.ID
	req.AnswerStepID = step.ID
	req.AnsweredAt = now
	st.Questions[idx] = req
	st.Steps[step.ID] = step
	st.StepOrder = append(st.StepOrder, step.ID)
	// 先持久化含 answered+queued step 的 run（engine-state + meta），成功后才把 step 放入调度队列。
	// persist 失败时 handleCommand 的 error 路径仍会调用 scheduleAfterChange：此时队列里没有该 step，
	// Runner 不会被启动；内存回滚后请求仍 pending、卡片仍可答，同答案重试走正常 pending 路径恢复一次，
	// 改答案得到 feed-write-conflict 提示（feed 已写、状态未答的已知窗口，见 HANDOFF）。
	if err := e.persistRun(st.ID); err != nil {
		st.Questions[idx] = oldReq
		delete(st.Steps, step.ID)
		st.StepOrder = st.StepOrder[:oldOrderLen]
		st.State = deriveRunState(st)
		res.Status = "persist-failed"
		res.StepID = step.ID
		return rejectQuestionAnswer(res, err, "回答已写 feed，但持久化 run %s 失败；已回滚内存状态（请求保持 pending、未建续步、未入队、Runner 不会启动）。feed 中已有本次回答：同答案重试（同/新 actionID）可恢复一次，改答案会得到 feed 冲突提示: %v", st.ID, err)
	}
	e.enqueueStep(st, step)
	return CommandResult{
		Accepted: true, RunID: st.ID, SessionID: st.SessionID, StepID: step.ID, Status: questionAnswered,
		Data: mustJSON(map[string]string{"requestId": req.ID, "digest": req.Digest, "answerStepId": step.ID}),
	}, nil
}

// buildAnswerBody 构造 KindAnswer 用户消息正文：逐题保留用户答案原文（不 trim、不改换行），
// 标注 Q-ID、是否阻塞、题面、requestId 与 digest；未填写的非阻塞问题明确写“未填写”，不伪装成已答。
func buildAnswerBody(req QuestionRequest, answers map[string]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "回答提交（requestId: %s，digest: %s）\n", req.ID, req.Digest)
	for _, q := range req.Questions {
		label := "可选"
		if q.Blocking {
			label = "阻塞"
		}
		fmt.Fprintf(&b, "[%s｜%s] %s\n", q.ID, label, q.Text)
		ans, ok := answers[q.ID]
		if !ok || strings.TrimSpace(ans) == "" {
			b.WriteString("（未填写）\n")
			continue
		}
		b.WriteString(ans)
		if !strings.HasSuffix(ans, "\n") {
			b.WriteString("\n")
		}
	}
	b.WriteString("请依据以上回答继续当前任务。")
	return b.String()
}

// buildAnswerPrompt 构造回答续步给原提问成员的 prompt：带原始问题、选项、用户回答原文与继续指示。
// 未填写的非阻塞问题明确标为“未填写”，成员不得把未答问题假称已确认。
func buildAnswerPrompt(req QuestionRequest, answers map[string]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "用户已回答你在上一轮提出的澄清问题（requestId: %s，digest: %s）。\n", req.ID, req.Digest)
	b.WriteString("请基于这些回答继续当前任务；已回答的阻塞问题视为已确认，不要重复提出同一问题。\n\n")
	b.WriteString("问题与回答：\n")
	for _, q := range req.Questions {
		label := "可选"
		if q.Blocking {
			label = "阻塞"
		}
		fmt.Fprintf(&b, "- [%s｜%s] %s\n", q.ID, label, q.Text)
		if len(q.Options) > 0 {
			fmt.Fprintf(&b, "  选项：%s\n", strings.Join(q.Options, " / "))
		}
		ans, ok := answers[q.ID]
		if !ok || strings.TrimSpace(ans) == "" {
			b.WriteString("  用户回答：（未填写）\n")
		} else {
			fmt.Fprintf(&b, "  用户回答：\n%s\n", ans)
		}
	}
	b.WriteString("\n未填写的非阻塞问题表示用户暂无补充；如仍需该信息，可在后续 questions.json 中再次询问并说明原因。\n")
	b.WriteString("请继续完成当前任务。")
	return b.String()
}

// blockingPendingQuestionReason 扫描该会话所有 run 的 QuestionRequest：只有“仍为 pending、带 blocking、
// run 尚未结束且结构性上可答（或只因 run 有在飞步骤而暂时不可答）”的请求才拒绝普通 session.continue，
// 返回真实原因（列出 run/请求/步骤）；没有则返回空串。
//
// 不做无限阻断：run 已结束的 pending 永远不可答；写成员/缺绑定/原步骤非法/成员锁/续步 ID 冲突等结构性
// 不可答请求没有回答出口。若这些也继续阻断，而 run.finish 又不检查 pending questions，会话会永久卡死。
// 仅 blocking 阻断：非 blocking-only 的 pending 问题不阻止用户继续输入。questions.answer 与 stop.abandon 不调用它。
func (e *Engine) blockingPendingQuestionReason(sess *SessionState) string {
	if sess == nil {
		return ""
	}
	runIDs := make([]string, 0, len(e.runs))
	for id, st := range e.runs {
		if st != nil && st.SessionID == sess.ID {
			runIDs = append(runIDs, id)
		}
	}
	sort.Strings(runIDs)
	var refs []string
	for _, id := range runIDs {
		st := e.runs[id]
		for _, req := range st.Questions {
			if req.Status != questionPending {
				continue
			}
			if !req.Blocking && !questionsBlocking(req.Questions) {
				continue
			}
			if st.Finished {
				continue
			}
			if ok, _ := questionPendingAnswerable(st, sess, req); !ok {
				continue
			}
			refs = append(refs, fmt.Sprintf("run %s 的请求 %s（原提问步骤 %s）", id, req.ID, req.StepID))
		}
	}
	if len(refs) == 0 {
		return ""
	}
	return "会话仍有未回答的阻塞问题，拒绝普通 session.continue 开启新 run：请先通过 questions.answer 回答（回答提交成功后即可继续，不必等待续步执行完成）；当前没有放弃问题的命令。待答：" +
		strings.Join(refs, "；")
}
