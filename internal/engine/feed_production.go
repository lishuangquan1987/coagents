package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
	"coagents/internal/verdict"
	"coagents/internal/worktree"
)

// errFeedWrite 标记群聊消息未能写入 feed.jsonl。调用方按错误类型区分业务失败与仅 feed 落盘失败；
// 后者已经写过 feed.failed 审计事件，不能再把既有业务归约改成 needs-human。
var errFeedWrite = errors.New("feed message not persisted")

// mergeFeedError 在存在主业务错误时优先返回主错误；feedErr 已经以 feed.failed 审计事件留痕，
// 不遮蔽主错误，也不让 errors.Is(err, errFeedWrite) 把主错误误判成纯 feed 失败。
func mergeFeedError(primary, feedErr error) error {
	if primary != nil {
		return primary
	}
	return feedErr
}

// feedKeyHash 返回稳定 8 位十六进制业务键哈希，用于带长原因文本的确定性消息 ID。
func feedKeyHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

// feedFactHash 对多个事实分量做长度前缀的稳定 sha256 哈希（返回 16 位十六进制），
// 保证同一事实重放同 ID、不同事实不会共用同一确定性消息 ID。
func feedFactHash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s|", len(p), p)
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:8])
}

// feedOutcomeWarning 返回业务已生效但 feed 未落盘时随 CommandResult.Warnings 返回的准确告警。
func feedOutcomeWarning(feedErr error) string {
	return "业务操作已生效，但群聊消息未落盘：" + feedErr.Error()
}

// addFeedWarning 把后置 feed 失败追加为告警；调用方仅在业务已生效且无业务错误时使用。
func addFeedWarning(res CommandResult, feedErr error) CommandResult {
	if feedErr != nil {
		res.Warnings = append(res.Warnings, feedOutcomeWarning(feedErr))
	}
	return res
}

// feedHasMessage 判断该 run 是否已有指定 ID 的消息；feed 损坏/读取失败时按已存在处理，
// 避免在不可读日志上盲目追加同名但正文不同的事实。
func (e *Engine) feedHasMessage(runID, id string) bool {
	msgs, err := e.feed.Read(runID)
	if err != nil {
		return true
	}
	for _, m := range msgs {
		if m.ID == id {
			return true
		}
	}
	return false
}

// feedEventRef 把 events.jsonl 的真实序号转成引用；序号未知（0）时不伪造。
func feedEventRef(seq uint64) string {
	if seq == 0 {
		return ""
	}
	return fmt.Sprintf("event:%d", seq)
}

// feedRefs 构造以真实 stepID 开头（存在时）的引用列表，丢弃空串。
func feedRefs(stepID string, rest ...string) []string {
	out := make([]string, 0, len(rest)+1)
	if stepID != "" {
		out = append(out, stepID)
	}
	for _, r := range rest {
		if r != "" {
			out = append(out, r)
		}
	}
	return out
}

func feedMessageWithID(m Message, id string) Message {
	m.ID = id
	return m
}

// appendFeedMessage 是生产路径写 feed.jsonl 的唯一入口。成功时消息已 fsync 落盘；
// 失败时尝试写一条 feed.failed 审计事件（不递归写 feed、不无限重试），并返回包装 errFeedWrite
// 且用 multi-%w 保留底层根因（如 ErrFeedIDConflict/损坏错误）的错误；审计失败用 errors.Join 保留双错误。
func (e *Engine) appendFeedMessage(st *RunState, msg Message, auditMember string) error {
	if msg.RunID == "" {
		msg.RunID = st.ID
	}
	if msg.At.IsZero() {
		msg.At = nowUTC()
	}
	if _, err := e.feed.Append(msg); err != nil {
		e.feedWriteFailures++
		e.feedWriteLastError = err.Error()
		auditStepID := ""
		if len(msg.Refs) > 0 && msg.Refs[0] != "" && !strings.Contains(msg.Refs[0], ":") {
			auditStepID = msg.Refs[0]
		}
		audit := store.EventRecord{
			Kind:     "feed.failed",
			StepID:   auditStepID,
			MemberID: auditMember,
			Body:     fmt.Sprintf("群聊消息 %s（%s，作者 %s）未落盘：%v", msg.ID, msg.Kind, msg.Author, err),
			Data: mustJSON(map[string]any{
				"runId": st.ID, "messageId": msg.ID, "kind": msg.Kind, "author": msg.Author, "error": err.Error(),
			}),
		}
		if _, aerr := e.st.AppendEvent(st.ID, audit); aerr != nil {
			e.feedWriteLastError = err.Error() + "；审计事件 feed.failed 也未落盘: " + aerr.Error()
			base := fmt.Errorf("%w: append feed message %s: %w", errFeedWrite, msg.ID, err)
			return errors.Join(base, fmt.Errorf("record feed.failed audit: %w", aerr))
		}
		return fmt.Errorf("%w: append feed message %s: %w", errFeedWrite, msg.ID, err)
	}
	return nil
}

// feedUserInput 把 Continue 的用户原话逐字节写入群聊（Body=UserInput，不 trim、不改行尾/空白）。
func (e *Engine) feedUserInput(st *RunState, step *Step, userInput string) error {
	m := FeedProjector{}.User(st.ID, KindUserInput, userInput, feedRefs(step.ID, "detail:"+st.ID))
	m = feedMessageWithID(m, "feed-user-"+st.ID)
	return e.appendFeedMessage(st, m, AuthorUser)
}

// packageFeedStepRef 返回该工作包当前/最近真实有效的步骤 ID，用于 feed 消息详情路由；跳过尚未启动的
// queued 步骤与已取消 step（如被新 pass 撤销的排队打回），优先 ActiveStepID，找不到时返回空串，不虚构。
func packageFeedStepRef(st *RunState, pkg *PackageState) string {
	if pkg != nil {
		if pkg.ActiveStepID != "" {
			if s := st.Steps[pkg.ActiveStepID]; s != nil && s.Status != StepQueued && s.Status != StepCancelled {
				return pkg.ActiveStepID
			}
		}
		for i := len(st.StepOrder) - 1; i >= 0; i-- {
			s := st.Steps[st.StepOrder[i]]
			if s != nil && s.WorkPackageID == pkg.ID && s.Status != StepQueued && s.Status != StepCancelled {
				return s.ID
			}
		}
		// 全部步骤都未真实产出时退回任何真实已登记步骤 ID，仍不虚构。
		if pkg.ActiveStepID != "" && st.Steps[pkg.ActiveStepID] != nil {
			return pkg.ActiveStepID
		}
		for i := len(st.StepOrder) - 1; i >= 0; i-- {
			s := st.Steps[st.StepOrder[i]]
			if s != nil && s.WorkPackageID == pkg.ID {
				return s.ID
			}
		}
	}
	return ""
}

// restorePackageActiveStep 在新 pass 撤销排队打回后，把 ActiveStepID 恢复到最近一个真实非 queued/cancelled 的步骤。
func restorePackageActiveStep(st *RunState, pkg *PackageState) {
	if pkg == nil {
		return
	}
	for i := len(st.StepOrder) - 1; i >= 0; i-- {
		s := st.Steps[st.StepOrder[i]]
		if s != nil && s.WorkPackageID == pkg.ID && s.Status != StepQueued && s.Status != StepCancelled {
			pkg.ActiveStepID = s.ID
			return
		}
	}
}

// writeStateFact 原样返回已记录的写入观察状态，不把未知写成 none。
func writeStateFact(step *Step) string {
	if step.WriteState == "" {
		return WriteUnknown
	}
	return step.WriteState
}

// stepOutcomeDetail 汇总步骤自身已持久化的事实（Err/Reason/退出码），不解析模型散文。
func stepOutcomeDetail(step *Step, exitCode int) string {
	parts := make([]string, 0, 3)
	if step.Err != "" {
		parts = append(parts, "错误："+step.Err)
	}
	if step.Reason != "" {
		parts = append(parts, "说明："+step.Reason)
	}
	if exitCode != 0 {
		parts = append(parts, fmt.Sprintf("退出码 %d", exitCode))
	}
	return strings.Join(parts, "；")
}

// feedStepStatus 写入以 system 为作者的步骤状态消息；ID 由状态键与真实 stepID 确定，重复写入幂等。
func (e *Engine) feedStepStatus(st *RunState, step *Step, eventSeq uint64, statusKey, body string) error {
	refs := feedRefs(step.ID, feedEventRef(eventSeq), "detail:"+st.ID)
	m := FeedProjector{}.System(st.ID, "step-"+statusKey, body, refs)
	m = feedMessageWithID(m, "feed-system-step-"+statusKey+"-"+step.ID)
	return e.appendFeedMessage(st, m, string(step.MemberID))
}

// feedStepDone 在步骤真实完成后写成员结果消息：
//   - 工作包步骤用引擎已知事实（包、步骤、写入状态、产物数），不编造 commit/文件数/自测结论；
//   - 非包步骤（analyst/lead/continue 等）用 Lead 全文保留 Final 原文；
//   - Final 为空时写 system 说明，不伪造文本。
func (e *Engine) feedStepDone(st *RunState, step *Step, eventSeq uint64) error {
	pkg := st.Packages[step.WorkPackageID]
	if step.WorkPackageID != "" && pkg != nil {
		detail := fmt.Sprintf("步骤 %s 完成（成员 %s，轮次 %d，写入状态 %s）", step.ID, step.MemberID, step.Round, writeStateFact(step))
		if step.Reason != "" {
			detail += "；" + step.Reason
		}
		if len(step.Artifacts) > 0 {
			detail += fmt.Sprintf("；收集 outbox 产物 %d 个", len(step.Artifacts))
		}
		fact := CoderResultFact{
			WorkPackage: pkg.ID, StepID: step.ID, EventID: feedEventRef(eventSeq),
			ExtraLine: detail,
		}
		m := FeedProjector{}.CoderResult(st.ID, string(step.MemberID), fact)
		m = feedMessageWithID(m, "feed-result-"+step.ID)
		return e.appendFeedMessage(st, m, string(step.MemberID))
	}
	if step.Final != "" {
		role := step.RoleID
		if role == "" {
			role, _, _ = strings.Cut(string(step.MemberID), ".")
		}
		refs := feedRefs(step.ID, feedEventRef(eventSeq), "detail:"+st.ID)
		m := FeedProjector{}.Lead(st.ID, string(step.MemberID), role, KindSpec, "", step.Final, refs)
		m = feedMessageWithID(m, "feed-result-"+step.ID)
		return e.appendFeedMessage(st, m, string(step.MemberID))
	}
	body := fmt.Sprintf("步骤 %s（成员 %s，类型 %s）已完成，但未返回最终文本", step.ID, step.MemberID, step.Kind)
	return e.feedStepStatus(st, step, eventSeq, "done", body)
}

// feedStepFailure 以 system 作者记录失败/需人工的步骤，正文来自 Step.Err/Reason/退出码与状态，不冒用成员。
func (e *Engine) feedStepFailure(st *RunState, step *Step, eventSeq uint64, exitCode int, bodyOverride string) error {
	key := "failed"
	label := "失败"
	if step.Status == StepNeedsHuman || step.Status == StepInterrupted {
		key = "needs-human"
		label = "需人工处理"
	}
	body := bodyOverride
	if body == "" {
		body = fmt.Sprintf("步骤 %s（成员 %s，类型 %s）%s", step.ID, step.MemberID, step.Kind, label)
		if detail := stepOutcomeDetail(step, exitCode); detail != "" {
			body += "：" + detail
		}
		if pkg := st.Packages[step.WorkPackageID]; pkg != nil && pkg.Status == PkgNeedsHuman && pkg.Reason != "" && !strings.Contains(body, pkg.Reason) {
			body += fmt.Sprintf("；工作包 %s 状态 needs-human：%s", pkg.ID, pkg.Reason)
		}
	}
	return e.feedStepStatus(st, step, eventSeq, key, body)
}

// feedStepCancelled 写取消系统消息，如实区分停止证明完整与未证实停止两种后果。
func (e *Engine) feedStepCancelled(st *RunState, step *Step, eventSeq uint64, stopProven bool) error {
	body := fmt.Sprintf("步骤 %s（成员 %s，类型 %s）已取消", step.ID, step.MemberID, step.Kind)
	if step.Err != "" {
		body += "：" + step.Err
	}
	if stopProven {
		body += "；停止证明完整，已按规则释放写域/成员锁"
	} else {
		body += "；未证实工具/副作用已停止，保留写域阻断与成员锁"
	}
	if pkg := st.Packages[step.WorkPackageID]; pkg != nil && pkg.Status == PkgNeedsHuman && pkg.Reason != "" {
		body += fmt.Sprintf("；工作包 %s 状态 needs-human：%s", pkg.ID, pkg.Reason)
	}
	return e.feedStepStatus(st, step, eventSeq, "cancelled", body)
}

// feedColdStart 记录会话过期后创建冷启动步骤这一系统事实（旧步骤如失败则不再重复写失败消息）。
func (e *Engine) feedColdStart(st *RunState, oldStep, coldStep *Step) error {
	body := fmt.Sprintf("步骤 %s 的后端会话已过期；已按同一冻结上下文创建冷启动步骤 %s 继续执行（不保留旧会话上下文，不自动重放旧工具）",
		oldStep.ID, coldStep.ID)
	refs := feedRefs(oldStep.ID, coldStep.ID, "detail:"+st.ID)
	m := FeedProjector{}.System(st.ID, "cold-start", body, refs)
	m = feedMessageWithID(m, "feed-system-step-cold-start-"+oldStep.ID)
	return e.appendFeedMessage(st, m, string(oldStep.MemberID))
}

// reviewIssueFacts 从已验证 review 的真实 issues 统计严重度与 ID，不采信模型自评计数。
func reviewIssueFacts(issues []agent.Issue) (blocker, major, minor int, ids []string) {
	for _, iss := range issues {
		switch iss.Severity {
		case "blocker":
			blocker++
		case "major":
			major++
		case "minor":
			minor++
		}
		if iss.ID != "" {
			ids = append(ids, iss.ID)
		}
	}
	return blocker, major, minor, ids
}

func artifactRef(artifact string) string {
	if artifact == "" {
		return ""
	}
	return "artifact:" + artifact
}

func feedDistinctMembers(ms []agent.MemberID) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		if m == "" || seen[string(m)] {
			continue
		}
		seen[string(m)] = true
		out = append(out, string(m))
	}
	sort.Strings(out)
	return out
}

// feedReviewResult 用 ReviewResult 投影写 reviewer 成员事实消息（pass/fail 计数来自验证结果）。
// artifact 只在调用方核验过（合法 OID 且等于候选 HEAD / gated 已验证候选）时传入，绝不把命令载荷当已验证事实。
// aggregateMembers 多于 1 位时写成 system 聚合消息而非冒充某一位 reviewer 的个人结论。
// 消息 ID 的确定性键覆盖 pkg/round/verdict/审阅者集合/artifact/stepID/summary/规范化 issues JSON/计数：
// 同一事实重放同 ID 幂等，不同事实不同 ID，不再同轮碰撞被静默去重。
func (e *Engine) feedReviewResult(st *RunState, pkg *PackageState, reviewer agent.MemberID, res *verdict.ReviewResult, artifact string, aggregateMembers []agent.MemberID) error {
	blocker, major, minor, ids := reviewIssueFacts(res.Review.Issues)
	verdictLabel := res.NormalizedVerdict
	if verdictLabel != "pass" && verdictLabel != "fail" {
		verdictLabel = "fail"
	}
	stepID := packageFeedStepRef(st, pkg)
	members := feedDistinctMembers(aggregateMembers)
	issuesJSON, _ := json.Marshal(res.Review.Issues)
	factKey := feedFactHash(
		pkg.ID, fmt.Sprintf("r%d", pkg.ReworkRounds), verdictLabel, string(reviewer),
		artifact, stepID, res.Review.Summary, string(issuesJSON),
		fmt.Sprintf("%d/%d/%d", blocker, major, minor), strings.Join(members, "\x1f"),
	)
	id := fmt.Sprintf("feed-review-%s-r%d-%s-%s", pkg.ID, pkg.ReworkRounds, verdictLabel, factKey)
	if len(members) > 1 {
		body := fmt.Sprintf("工作包 %s 审查结论 %s（%d 位审阅者聚合）：%d blocker、%d major、%d minor；审阅成员：%s",
			pkg.ID, verdictLabel, len(members), blocker, major, minor, strings.Join(members, "、"))
		if len(ids) > 0 {
			body += "；问题：" + strings.Join(ids, "、")
		}
		refs := feedRefs(stepID, artifactRef(artifact), "detail:"+st.ID)
		m := FeedProjector{}.System(st.ID, "review-"+verdictLabel, body, refs)
		m = feedMessageWithID(m, id)
		return e.appendFeedMessage(st, m, string(pkg.Assignee))
	}
	fact := ReviewFact{
		Verdict: verdictLabel, Blocker: blocker, Major: major, Minor: minor,
		Artifact: artifact, Member: string(reviewer), StepID: stepID, IssueIDs: ids,
	}
	if ValidMessageAuthor(string(reviewer)) {
		m := FeedProjector{}.ReviewResult(st.ID, string(reviewer), fact)
		m = feedMessageWithID(m, id)
		return e.appendFeedMessage(st, m, string(reviewer))
	}
	// 没有合法成员 ID 时以 system 说明同一真实结论，不伪造成员作者。
	body := fmt.Sprintf("工作包 %s 审查结论 %s：%d blocker、%d major、%d minor", pkg.ID, verdictLabel, blocker, major, minor)
	if len(ids) > 0 {
		body += "；问题：" + strings.Join(ids, "、")
	}
	m := FeedProjector{}.System(st.ID, "review-"+verdictLabel, body, feedRefs(stepID, "detail:"+st.ID))
	m = feedMessageWithID(m, id)
	return e.appendFeedMessage(st, m, string(reviewer))
}

// feedNeedsHuman 以 system 作者记录“工作包/执行进入 needs-human”这一真实状态变化，原因来自真实错误文本；
// 确定 ID 含 cause/pkg/round/stepID/reason 哈希，同一原因重复调用幂等，不同原因各自成行。
func (e *Engine) feedNeedsHuman(st *RunState, pkg *PackageState, cause, reason string) error {
	if reason == "" {
		return nil
	}
	stepID := packageFeedStepRef(st, pkg)
	key := "run"
	body := "需人工处理：" + reason
	if pkg != nil {
		key = fmt.Sprintf("%s-r%d", pkg.ID, pkg.ReworkRounds)
		body = fmt.Sprintf("工作包 %s 需人工处理：%s", pkg.ID, reason)
	}
	m := FeedProjector{}.System(st.ID, cause, body, feedRefs(stepID, "detail:"+st.ID))
	m = feedMessageWithID(m, fmt.Sprintf("feed-system-needs-human-%s-%s-%s", cause, key, feedFactHash(cause, key, stepID, reason)))
	auditMember := ""
	if pkg != nil {
		auditMember = string(pkg.Assignee)
	}
	return e.appendFeedMessage(st, m, auditMember)
}

// feedNeedsHumanUnlessExplained 用于兜底分支：若 feed 里已有 system 消息包含同一真实原因（如
// feedReworkFailed/feedAutoMergeNeedsHuman 等具体消息），不再追加同义 needs-human 消息；否则补发。
func (e *Engine) feedNeedsHumanUnlessExplained(st *RunState, pkg *PackageState, cause, reason string) error {
	if reason == "" {
		return nil
	}
	msgs, err := e.feed.Read(st.ID)
	if err != nil {
		return nil // feed 不可读/损坏：不盲目追加，原错误路径已返回/审计
	}
	for _, m := range msgs {
		if m.Author == AuthorSystem && strings.Contains(m.Body, reason) {
			return nil
		}
	}
	return e.feedNeedsHuman(st, pkg, cause, reason)
}

// feedReviewNeedsHuman 记录审查结果协议语义无效需人工这一系统事实。
func (e *Engine) feedReviewNeedsHuman(st *RunState, pkg *PackageState, reason string) error {
	stepID := packageFeedStepRef(st, pkg)
	body := fmt.Sprintf("工作包 %s 审查结果协议语义无效，需人工处理：%s", pkg.ID, reason)
	m := FeedProjector{}.System(st.ID, "review-needs-human", body, feedRefs(stepID, "detail:"+st.ID))
	// ID 判别键包含真实 step ref：同轮不同审阅步骤出现同一原因时不会因 refs 不同而 ID 冲突。
	m = feedMessageWithID(m, fmt.Sprintf("feed-system-review-needs-human-%s-r%d-%s", pkg.ID, pkg.ReworkRounds, feedFactHash(reason, stepID)))
	return e.appendFeedMessage(st, m, string(pkg.Assignee))
}

// feedReworkDispatched 记录已真实派发打回这一系统事实（打回派发以真实新步骤为准）。
func (e *Engine) feedReworkDispatched(st *RunState, pkg *PackageState, step *Step, issues []agent.Issue) error {
	blocker, major, minor, ids := reviewIssueFacts(issues)
	body := fmt.Sprintf("工作包 %s 审查未通过（%d blocker、%d major、%d minor），已派第 %d 轮打回给成员 %s：步骤 %s",
		pkg.ID, blocker, major, minor, step.Round, pkg.Assignee, step.ID)
	if len(ids) > 0 {
		body += "；问题：" + strings.Join(ids, "、")
	}
	m := FeedProjector{}.System(st.ID, "rework", body, feedRefs(step.ID, "detail:"+st.ID))
	// 业务键包含真实新步骤 ID：同一轮的可重试打回（rework.retry）会派新步骤，必须各自成行；
	// 对同一新步骤的重复通知仍由相同 ID 幂等。
	m = feedMessageWithID(m, fmt.Sprintf("feed-system-rework-%s-r%d-%s", pkg.ID, step.Round, step.ID))
	return e.appendFeedMessage(st, m, string(pkg.Assignee))
}

// feedReworkExhausted 记录自动打回额度用尽、不再派下一轮自动修改这一系统事实。
func (e *Engine) feedReworkExhausted(st *RunState, pkg *PackageState) error {
	body := fmt.Sprintf("工作包 %s 已用满 %d 次自动打回额度，本次 blocker fail 不再派第 %d 次自动修改，需人工处理",
		pkg.ID, st.MaxRounds, st.MaxRounds+1)
	m := FeedProjector{}.System(st.ID, "rework-exhausted", body, feedRefs(packageFeedStepRef(st, pkg), "detail:"+st.ID))
	m = feedMessageWithID(m, fmt.Sprintf("feed-system-rework-exhausted-%s-r%d-%s", pkg.ID, pkg.ReworkRounds, feedFactHash(fmt.Sprintf("%d", st.MaxRounds))))
	return e.appendFeedMessage(st, m, string(pkg.Assignee))
}

// feedReworkFailed 记录打回无法派生这一系统事实，原因是真实错误文本。
func (e *Engine) feedReworkFailed(st *RunState, pkg *PackageState, reason string) error {
	body := fmt.Sprintf("工作包 %s 的打回无法派生：%s", pkg.ID, reason)
	stepID := packageFeedStepRef(st, pkg)
	m := FeedProjector{}.System(st.ID, "rework-failed", body, feedRefs(stepID, "detail:"+st.ID))
	m = feedMessageWithID(m, fmt.Sprintf("feed-system-rework-failed-%s-r%d-%s", pkg.ID, pkg.ReworkRounds, feedFactHash(reason, stepID)))
	return e.appendFeedMessage(st, m, string(pkg.Assignee))
}

// verifiedCandidateArtifact 只有命令载荷声明的 CommitSHA 是合法 40 位 OID 且等于该包候选写者 worktree
// 当前 HEAD（真实核验通过）时才返回该 SHA；否则返回空串，feed 不写 artifact 事实，避免把未核验载荷当证据。
func (e *Engine) verifiedCandidateArtifact(st *RunState, pkg *PackageState, declared string) string {
	sha := strings.TrimSpace(declared)
	if !isHexGitOID(sha) || pkg == nil {
		return ""
	}
	wt, _ := packageCandidateWriter(st, pkg)
	if wt == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	head, err := gitRevParse(ctx, wt, "HEAD")
	if err != nil || head != sha {
		return ""
	}
	return sha
}

// verifiedManualMergeSHA 核验人工发布命令载荷中的 mergeCommit：合法完整 OID、对象可解析为同一 commit，
// 且确为当前 mission 分支祖先（已合入）。缺少 repo/mission 上下文或任一核验失败都返回 false，
// 绝不把命令载荷当作已合入证据；既有业务字段语义不改。
func (e *Engine) verifiedManualMergeSHA(st *RunState, sha string) bool {
	sha = strings.TrimSpace(sha)
	if !isHexGitOID(sha) {
		return false
	}
	repo := firstNonEmpty(st.Repo, e.repo)
	missionRef := firstNonEmpty(st.MissionRef, e.missionRef)
	if repo == "" || missionRef == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resolved, err := gitRevParse(ctx, repo, sha+"^{commit}")
	if err != nil || resolved != sha {
		return false
	}
	return worktree.IsMergedInto(ctx, repo, sha, missionRef)
}

func reviewFragmentsFactKey(cand string, fragments []ReviewFragment) string {
	parts := make([]string, 0, len(fragments))
	for _, f := range fragments {
		sum := sha256.Sum256(f.Raw)
		parts = append(parts, fmt.Sprintf("%s|%s|%s|%s|%s|%s|%x",
			f.ShardID, f.Member, f.Artifact, f.Base, f.RuleDigest, f.Source, sum))
	}
	sort.Strings(parts)
	return feedFactHash(append([]string{cand}, parts...)...)
}

// feedReviewApproved 记录多审分片收齐通过这一系统事实（不是单个 reviewer 的成员消息）。
// ID 纳入候选 SHA 与全部 fragment（成员/分片/artifacts/base/规则/来源/原始字节摘要）的稳定哈希；
// cand 为 gated 已核验候选，非空时作为 artifact ref 写入，不写未核验 SHA。
func (e *Engine) feedReviewApproved(st *RunState, pkg *PackageState, fragments []ReviewFragment, cand string) error {
	members := make([]string, 0, len(fragments))
	seen := map[string]bool{}
	for _, f := range fragments {
		if f.Member != "" && !seen[string(f.Member)] {
			seen[string(f.Member)] = true
			members = append(members, string(f.Member))
		}
	}
	// ID 的分片键排序后与顺序无关，正文成员也排序，保证同一事实（无论分片列出顺序）同 ID 同正文。
	sort.Strings(members)
	body := fmt.Sprintf("工作包 %s 审阅分片已收齐并通过（%d 个分片；审阅成员：%s）", pkg.ID, len(fragments), strings.Join(members, "、"))
	if cand != "" {
		body += "；候选 " + shortSHA(cand)
	}
	refs := feedRefs(packageFeedStepRef(st, pkg), artifactRef(cand), "detail:"+st.ID)
	m := FeedProjector{}.System(st.ID, "review-approved", body, refs)
	candKey := shortSHA(cand)
	if candKey == "" {
		candKey = "nocand"
	}
	m = feedMessageWithID(m, fmt.Sprintf("feed-system-review-approved-%s-r%d-%s-%s", pkg.ID, pkg.ReworkRounds, candKey, reviewFragmentsFactKey(cand, fragments)))
	return e.appendFeedMessage(st, m, string(pkg.Assignee))
}

// feedMergePublished 记录合并/人工确认发布事实。
// manual=true 时只有在真实 Git 核验通过（OID 存在且已为 mission 祖先）后才写 merge: ref 并宣称已合并；
// 未核验或非法载荷绝不写 merge ref/不宣称已合入；空 mergeCommit 保持诚实说明。
// manual=false 的 mergeSHA 来自 PublicationManager 真实合并结果，保留 merge ref 与自动合并措辞。
func (e *Engine) feedMergePublished(st *RunState, pkg *PackageState, mergeSHA, candidate string, manual bool) error {
	key := shortSHA(mergeSHA)
	if key == "" {
		key = "unrecorded"
	}
	body := ""
	refs := make([]string, 0, 4)
	if manual {
		switch {
		case mergeSHA == "":
			body = fmt.Sprintf("工作包 %s 已由人工确认发布（未记录 mergeCommit，不假称已合入具体提交）", pkg.ID)
		case e.verifiedManualMergeSHA(st, mergeSHA):
			key = shortSHA(mergeSHA)
			body = fmt.Sprintf("工作包 %s 已由人工确认发布合并到 mission：mergeCommit %s", pkg.ID, mergeSHA)
			refs = feedRefs(packageFeedStepRef(st, pkg), mergeRef(mergeSHA), "detail:"+st.ID)
		default:
			key = "unverified-" + shortSHA(mergeSHA)
			body = fmt.Sprintf("工作包 %s 已由人工确认发布；命令载荷 mergeCommit %s 未经 Git 核验（或核验失败），不作为已合入证据", pkg.ID, mergeSHA)
			refs = feedRefs(packageFeedStepRef(st, pkg), "detail:"+st.ID)
		}
		if len(refs) == 0 {
			refs = feedRefs(packageFeedStepRef(st, pkg), "detail:"+st.ID)
		}
	} else {
		body = fmt.Sprintf("工作包 %s 已自动合并入 mission：mergeCommit %s（候选 %s）", pkg.ID, mergeSHA, shortSHA(candidate))
		refs = feedRefs(packageFeedStepRef(st, pkg), mergeRef(mergeSHA), "detail:"+st.ID)
	}
	m := FeedProjector{}.System(st.ID, "merge-published", body, refs)
	m = feedMessageWithID(m, "feed-merge-"+pkg.ID+"-"+key)
	return e.appendFeedMessage(st, m, string(pkg.Assignee))
}

func mergeRef(mergeSHA string) string {
	if mergeSHA == "" {
		return ""
	}
	return "merge:" + mergeSHA
}

// feedAutoMergeNeedsHuman 记录自动合并未完成需人工的系统事实；原因来自真实合并/闸门结果。
func (e *Engine) feedAutoMergeNeedsHuman(st *RunState, pkg *PackageState, reason string) error {
	body := fmt.Sprintf("工作包 %s 自动合并需人工处理：%s", pkg.ID, reason)
	stepID := packageFeedStepRef(st, pkg)
	// 自动合并未完成时 pkg.MergeCommit 未经确认已合入，不写 merge: ref，避免把疑似提交当已合入证据。
	refs := feedRefs(stepID, "detail:"+st.ID)
	m := FeedProjector{}.System(st.ID, "merge-needs-human", body, refs)
	// ID 判别键含轮次与真实 step ref：同包不同轮/不同步骤的同文原因不会因 refs 不同而冲突。
	m = feedMessageWithID(m, fmt.Sprintf("feed-system-merge-needs-human-%s-r%d-%s", pkg.ID, pkg.ReworkRounds, feedFactHash(reason, stepID)))
	return e.appendFeedMessage(st, m, string(pkg.Assignee))
}

// feedManualMergeNeedsHuman 记录 work=manual 人工确认合并未完成需人工的系统事实；措辞不称自动合并，
// 原因来自真实合并/写域/对账结果，不写未核验的 merge: ref。
func (e *Engine) feedManualMergeNeedsHuman(st *RunState, pkg *PackageState, reason string) error {
	body := fmt.Sprintf("工作包 %s 人工确认合并需人工处理：%s", pkg.ID, reason)
	stepID := packageFeedStepRef(st, pkg)
	refs := feedRefs(stepID, "detail:"+st.ID)
	m := FeedProjector{}.System(st.ID, "manual-merge-needs-human", body, refs)
	m = feedMessageWithID(m, fmt.Sprintf("feed-system-manual-merge-needs-human-%s-r%d-%s", pkg.ID, pkg.ReworkRounds, feedFactHash(reason, stepID)))
	return e.appendFeedMessage(st, m, string(pkg.Assignee))
}

// feedQueuedCancel 记录排队步骤从未启动即被取消（无 Runner 执行，不产生步骤终结事件）。
func (e *Engine) feedQueuedCancel(st *RunState, step *Step) error {
	body := fmt.Sprintf("步骤 %s（成员 %s，类型 %s）在排队阶段已取消，未启动执行", step.ID, step.MemberID, step.Kind)
	return e.feedStepStatus(st, step, 0, "cancelled", body)
}

// feedInterruptedStep 记录重启/恢复发现的 interrupted 步骤，禁止自动重跑这一系统事实。
// 确定 ID 使同一步骤幂等；若已有该 ID 消息则跳过，避免已恢复为 interrupted（丢失原状态信息）时
// 用不同正文重发造成 ID 冲突/重复。prevStatus 为空表示步骤在加载前已被恢复流程标记为 interrupted。
func (e *Engine) feedInterruptedStep(st *RunState, step *Step, prevStatus string) error {
	id := "feed-system-step-interrupted-" + step.ID
	if e.feedHasMessage(st.ID, id) {
		return nil
	}
	body := ""
	if prevStatus != "" {
		body = fmt.Sprintf("步骤 %s（成员 %s，类型 %s）因进程重启中断，需人工处理（原状态 %s）；禁止自动重跑工具",
			step.ID, step.MemberID, step.Kind, prevStatus)
	} else {
		body = fmt.Sprintf("步骤 %s（成员 %s，类型 %s）处于 interrupted（重启/恢复已中断），需人工处理；禁止自动重跑工具",
			step.ID, step.MemberID, step.Kind)
	}
	return e.feedStepStatus(st, step, 0, "interrupted", body)
}

// feedQueuedNotResumedStep 记录重启后因 DisableAutoResumeQueued 而未重新入队的原 queued 步骤：
// 它不是在执行中被中断，而是不再自动恢复排队执行，已交人工处理。消息 ID 与 feedInterruptedStep
// 相同，保证同一步骤后续重开（已是 interrupted）不会追加第二条措辞不同的消息。
// 这里不能走 feedHasMessage：它把 feed 读错误当成“消息已存在”，会让损坏 feed 上的新中断说明
// 静默丢失且以后无法补写；必须传播读错误，由 loadFromDisk 拒绝本次恢复。
func (e *Engine) feedQueuedNotResumedStep(st *RunState, step *Step) error {
	id := "feed-system-step-interrupted-" + step.ID
	msgs, err := e.feed.Read(st.ID)
	if err != nil {
		return fmt.Errorf("read feed before recording interrupted queued step %s: %w", step.ID, err)
	}
	for _, m := range msgs {
		if m.ID == id {
			return nil
		}
	}
	body := fmt.Sprintf("步骤 %s（成员 %s，类型 %s）重启后不再自动恢复排队执行（原状态 queued），已转为 interrupted 交人工处理；禁止自动重跑工具",
		step.ID, step.MemberID, step.Kind)
	return e.feedStepStatus(st, step, 0, "interrupted", body)
}

// feedAbandon 记录显式放弃等待这一系统事实；保留真实 tombstone 与操作者/原因。
// Refs 不纳入每次命令新产生的审计事件序号：同一决定（step/tombstone/reason/actor 相同）重放必须
// 语义完全一致才能幂等；不同 reason/actor 由确定 ID 的判别哈希区分成不同消息。
func (e *Engine) feedAbandon(st *RunState, ab Abandonment) error {
	key := ab.StepID
	if key == "" {
		key = ab.TombstoneID
	}
	refs := make([]string, 0, 4)
	if ab.StepID != "" {
		refs = append(refs, ab.StepID)
	}
	refs = append(refs, "tombstone:"+ab.TombstoneID, "detail:"+st.ID)
	body := fmt.Sprintf("已放弃等待：%s（操作者：%s", ab.Reason, ab.Actor)
	if ab.StepID != "" {
		body += "；步骤：" + ab.StepID
	}
	body += fmt.Sprintf("；tombstone %s 保留，不消除写域阻断）", ab.TombstoneID)
	m := FeedProjector{}.System(st.ID, "abandon", body, refs)
	// 同对象不同 reason/actor 是不同的放弃事实，ID 纳入判别哈希；同一决定重放仍同 ID 幂等。
	m = feedMessageWithID(m, "feed-system-abandon-"+key+"-"+feedFactHash(ab.StepID, ab.TombstoneID, ab.Reason, ab.Actor))
	return e.appendFeedMessage(st, m, string(ab.MemberID))
}

// feedReviewEmptyOutput 记录审阅步骤完成但无 review.json 内容这一系统事实。
func (e *Engine) feedReviewEmptyOutput(st *RunState, pkg *PackageState, step *Step, eventSeq uint64) error {
	body := fmt.Sprintf("审阅步骤 %s 已完成，但没有可校验的 review.json 输出；工作包 %s 未产生新的审查结论", step.ID, pkg.ID)
	refs := feedRefs(step.ID, feedEventRef(eventSeq), "detail:"+st.ID)
	m := FeedProjector{}.System(st.ID, "review-empty", body, refs)
	m = feedMessageWithID(m, "feed-system-review-empty-"+step.ID)
	return e.appendFeedMessage(st, m, string(step.MemberID))
}
