package workbench

import (
	"context"
	"fmt"
	"strings"

	"coagents/internal/engine"
	"coagents/internal/ui"
)

// M3Cards 实现 ui.M3CardsProvider：把 Engine 投影中属于 sessionID 的只读卡片按原顺序映射为
// ui.CardView。每次调用都重新读取 eng.Projection()，不缓存旧卡；不读 feed/事件/磁盘/prompt，
// 不调用模型，也不调用 Engine.Submit（本方法没有任何写副作用）。
//
// 空 sessionID、未知会话，以及没有 Engine 会话的本地草稿一律返回 nil,nil：草稿的卡片只存在于
// 调用方本地，Engine 投影里即使出现同名/怪 Card 也不回显。会话真实存在但没有卡时同样返回空。
// 过滤只按 Card.SessionID 精确匹配，保持 Engine 给出的卡片顺序（不排序、不去重，由 UI 规范化）。
// P4a 的投影读取没有错误路径，因此 error 恒为 nil；保留该返回值仅为满足接口与未来真实读取失败。
func (b *Backend) M3Cards(sessionID string) ([]ui.CardView, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	ep := b.eng.Projection()
	if _, ok := ep.Sessions[sessionID]; !ok {
		return nil, nil
	}
	if len(ep.Cards) == 0 {
		return nil, nil
	}
	var out []ui.CardView
	for _, c := range ep.Cards {
		if c.SessionID != sessionID {
			continue
		}
		out = append(out, cardViewFromEngine(c))
	}
	return out, nil
}

// SubmitCardCommand 实现 ui.CardCommandSink：把 P4b/P4c/P4d 交互卡片命令转成一条 engine.Command
// 交给真实 Engine。白名单仅 questions.answer、stop.abandon（P4b）、manual.approve、package.merge（P4c）、
// rework.retry（P4d-1 review retry）、manual.rework（P4d-2 人工打回）：retry/rework/未知或空 Kind 一律
// 返回包装 ErrCommandNotWired 的错误，不调用 Engine，也不改任何投影或本地状态（旧 Submit 的白名单同样
// 不因 P4 扩张，manual.rework/rework.retry 在旧 Submit 仍拒）。
//
// 语义：
//   - cmd.ID 是调用方确定的幂等键（actionID），为空时直接拒绝，绝不自动生成新 ID；
//   - RunID 与 SessionID 必须非空（TrimSpace 后）：Engine 以 RunID 绑定目标步骤/请求，空值没有可绑定的
//     目标（Engine 也会拒绝），空 SessionID 无法表达当前活动会话；两者为空时在调用 Engine 前以普通错误
//     拒绝（零回执），不与「未接线」的 ErrCommandNotWired 混淆；
//   - stop.abandon 在提交前还会核对 RunID 确实存在于 Engine 投影作为纵深防御（Engine 的 cmdAbandonStop
//     已严格按 RunID/StepID 绑定）；不存在则零回执拒绝（包装 engine.ErrNotFound，不调 Engine）；
//     questions.answer 由 Engine 严格按 RunID 绑定并自行以真实 Status/Reason 拒绝，保持透传；
//   - SessionID/RunID/Kind/Payload 原样透传（Engine 以 RunID 为权威，SessionID 由 controller 填当前会话）；
//   - 与 P2 Submit 共用 b.submitMu 串行，且不持 b.mu 调用 Engine（避免锁序反转）；
//   - ctx 只用于提交前/等锁后的取消检查；Engine.Submit 同步且不接受 ctx，提交后不回滚；
//   - questions.answer/stop.abandon/rework.retry 经 submitEngineCommand 提交（仅对「缓存失败重复」换一次
//     attempt ID，同 P2 I1）：rework.retry 是非危险、可安全重放的快速重试命令，允许该兜底重试；
//     manual.approve/package.merge/manual.rework 是危险的真实 Git/人工放行/人工打回动作，**禁用**该自动换
//     ID 重试，只用原 actionID 调一次 b.eng.Submit，由 Engine 的 ledger/对账按原 ID 处理（绝不凭新 ID 重放）。
//     再用 finishCommand 把 Accepted=false/err 如实返回：不把失败变成功、不吞错误；已接受命令的
//     Warnings 记录到 lastWarning（成功且无告警时清空），并原样放进返回结果；
//   - 不本地更新任何业务状态、卡片、草稿或回执，答案/放弃结果完全由下一次 Engine 投影刷新体现。
func (b *Backend) SubmitCardCommand(ctx context.Context, cmd ui.CardCommand) (ui.CardCommandResult, error) {
	out := ui.CardCommandResult{CommandID: cmd.ID}
	switch cmd.Kind {
	case engine.CmdQuestionAnswer:
	case engine.CmdAbandonStop:
	case engine.CmdManualApprove:
	case engine.CmdPackageMerge:
	case engine.CmdRetryRework:
	case engine.CmdManualRework:
	default:
		return out, fmt.Errorf("%w: 卡片命令 kind=%q 尚未接线（已支持 questions.answer/stop.abandon/manual.approve/package.merge/rework.retry/manual.rework；retry/rework 等仍未接线）", ErrCommandNotWired, cmd.Kind)
	}
	if strings.TrimSpace(cmd.ID) == "" {
		// 空/纯空白 ID 连可回执的命令身份都没有：返回零回执，不回显空白 ID，绝不自动生成。
		return ui.CardCommandResult{}, fmt.Errorf("%w: 卡片命令 kind=%q 的 ID 不能为空（actionID 必须由调用方确定，workbench 不生成）", ErrCommandNotWired, cmd.Kind)
	}
	if strings.TrimSpace(cmd.RunID) == "" {
		// 空 RunID 绝不能透传给 Engine：卡片命令必须显式绑定目标 run（Engine 也会严格拒绝空 RunID）。
		return ui.CardCommandResult{}, fmt.Errorf("workbench: 卡片命令 id=%q kind=%q 缺少 RunID（Engine 以 RunID 绑定目标 run，拒绝回退活动 run）", cmd.ID, cmd.Kind)
	}
	if strings.TrimSpace(cmd.SessionID) == "" {
		// SessionID 由 controller 填当前活动会话；空值无法证明卡片归属，不得把空会话当合法绑定。
		return ui.CardCommandResult{}, fmt.Errorf("workbench: 卡片命令 id=%q kind=%q 缺少 SessionID（必须由调用方填当前活动会话）", cmd.ID, cmd.Kind)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return out, fmt.Errorf("workbench: 卡片命令 kind=%q 提交前已取消，未发送: %w", cmd.Kind, err)
		}
	}

	b.submitMu.Lock()
	defer b.submitMu.Unlock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return out, fmt.Errorf("workbench: 卡片命令 kind=%q 等待串行提交期间已取消，未发送: %w", cmd.Kind, err)
		}
	}
	// Engine 的 cmdAbandonStop 已严格按 RunID/StepID 绑定；workbench 仍在只读投影中预先核对 RunID 确实
	// 存在作为纵深防御（避免把未知目标的命令送进 Engine；也保持回执前零副作用）。不存在则零回执拒绝
	// （包装 engine.ErrNotFound，不冒充未接线）。空/空白 RunID 已在上方拒绝；questions.answer 由 Engine
	// handler 严格按 RunID 绑定并自行以真实 Status/Reason 拒绝，故保持原样透传。rework.retry/
	// manual.approve/package.merge 也由 Engine handler 严格按 RunID 与真实状态（manual 动作还含真实
	// Git）重验后以真实 Status/Reason 拒绝，保持原样透传、不在此伪造任何预判。
	if cmd.Kind == engine.CmdAbandonStop {
		if _, ok := b.eng.Projection().Runs[cmd.RunID]; !ok {
			return ui.CardCommandResult{}, fmt.Errorf("workbench: 卡片命令 kind=%q 的 RunID %q 不存在，未发送（拒绝回退活动 run）: %w", cmd.Kind, cmd.RunID, engine.ErrNotFound)
		}
	}
	engineCmd := engine.Command{
		ID: cmd.ID, SessionID: cmd.SessionID, RunID: cmd.RunID, Kind: cmd.Kind, Payload: cmd.Payload,
	}
	var res engine.CommandResult
	var err error
	if cardCommandUsesCachedFailureRetry(cmd.Kind) {
		res, err = b.submitEngineCommand(engineCmd)
	} else {
		// 危险动作（manual.approve/package.merge/manual.rework）绝不走 submitEngineCommand 的「缓存失败换新 attempt ID 重试」：
		// 失败对账由 Engine handler 按原 actionID 的 ledger/pending/审计/Git 证据完成，换新 ID 可能绕过幂等/对账。
		// 仅原样提交一次；重复成功由 ledger 返回 Duplicate，同 ID 异内容由 Engine 返回 ErrDuplicateID。
		res, err = b.eng.Submit(engineCmd)
	}
	out = ui.CardCommandResult{
		CommandID: res.CommandID,
		Accepted:  res.Accepted,
		Duplicate: res.Duplicate,
		Status:    res.Status,
		Reason:    res.Reason,
		Warnings:  append([]string(nil), res.Warnings...),
	}
	if out.CommandID == "" {
		// 未进入 ledger 的 ErrBadCommand（如未知 Kind/payload 解析失败）会丢掉 res.CommandID；
		// 回执仍标明调用方这次提交的 ID，便于定位失败命令，不代表 Engine 已接受或登记。
		out.CommandID = cmd.ID
	}
	if cerr := b.finishCommand("card command "+cmd.Kind, res, err); cerr != nil {
		return out, cerr
	}
	return out, nil
}

// cardCommandUsesCachedFailureRetry 报告某卡片命令是否允许复用 submitEngineCommand 的「已缓存失败结果
// 重复时换一次新 attempt ID 重试」。**仅** manual.approve/package.merge/manual.rework 属危险动作返回 false
// （必须始终以调用方确定的同一 actionID 提交并由 Engine 按原 ID 对账/幂等）；questions.answer/stop.abandon
// （P4b）与 rework.retry（P4d-1 非危险、可安全重放）返回 true。
func cardCommandUsesCachedFailureRetry(kind string) bool {
	switch kind {
	case engine.CmdManualApprove, engine.CmdPackageMerge, engine.CmdManualRework:
		return false
	case engine.CmdQuestionAnswer, engine.CmdAbandonStop, engine.CmdRetryRework:
		return true
	default:
		return true
	}
}

// cardViewFromEngine 把一张 Engine 卡片逐字段、深拷贝地映射为 UI 只读视图。
// 未知 Kind 也保留通用字段；对应 Kind 的嵌套结构为 nil 时结果同样为 nil，不合成占位数据。
// DraftAnswers 是 M3Controller 维护的 UI 本地草稿，workbench 映射不填、始终留空（由 UI overlay）。
func cardViewFromEngine(c engine.Card) ui.CardView {
	out := ui.CardView{
		ID:        c.ID,
		Kind:      c.Kind,
		SessionID: c.SessionID,
		RunID:     c.RunID,
		PackageID: c.PackageID,
		StepID:    c.StepID,
		MemberID:  c.MemberID,
		Status:    c.Status,
		Blocking:  c.Blocking,
		Title:     c.Title,
		Summary:   c.Summary,
		Reason:    c.Reason,
		Actions:   cardButtonsFromEngine(c.Actions),
	}
	if c.Question != nil {
		out.Question = questionCardFromEngine(c, *c.Question)
	}
	if c.Review != nil {
		out.Review = reviewCardViewFromEngine(*c.Review)
	}
	if c.Approval != nil {
		out.Approval = &ui.ApprovalCardView{
			PackageID:        c.Approval.PackageID,
			CandidateSHA:     c.Approval.CandidateSHA,
			GateComplete:     c.Approval.GateComplete,
			GatePass:         c.Approval.GatePass,
			ManualOnly:       c.Approval.ManualOnly,
			EvidenceRequired: c.Approval.EvidenceRequired,
			BlockerBlocked:   c.Approval.BlockerBlocked,
		}
	}
	if c.Merge != nil {
		out.Merge = &ui.MergeCardView{
			PackageID:      c.Merge.PackageID,
			CandidateSHA:   c.Merge.CandidateSHA,
			ExpectedDigest: c.Merge.ExpectedDigest,
			Pending:        c.Merge.Pending,
			ManualOnly:     c.Merge.ManualOnly,
			MergeCommit:    c.Merge.MergeCommit,
			Published:      c.Merge.Published,
			WorkMode:       c.Merge.WorkMode,
		}
	}
	if c.Abandon != nil {
		out.Abandon = &ui.AbandonCardView{
			StepID:        c.Abandon.StepID,
			MemberID:      c.Abandon.MemberID,
			StepStatus:    c.Abandon.StepStatus,
			StopProven:    c.Abandon.StopProven,
			Abandoned:     c.Abandon.Abandoned,
			Warning:       c.Abandon.Warning,
			ScopeIntentID: c.Abandon.ScopeIntentID,
			UnknownScopes: cloneCardStrings(c.Abandon.UnknownScopes),
		}
	}
	return out
}

// questionCardFromEngine 映射问题卡：CardID/SessionID/StepID/MemberID/RunID/Status 取顶层卡片事实，
// 题面/选项/回答状态取 QuestionCardData；选项与 Answers 均复制，避免与 Engine 投影共享内存。
func questionCardFromEngine(c engine.Card, q engine.QuestionCardData) *ui.QuestionCard {
	out := &ui.QuestionCard{
		RunID:            c.RunID,
		RequestID:        q.RequestID,
		Digest:           q.Digest,
		Answered:         q.Answered,
		Answers:          cloneCardStringMap(q.Answers),
		CardID:           c.ID,
		SessionID:        c.SessionID,
		StepID:           c.StepID,
		MemberID:         c.MemberID,
		Status:           c.Status,
		CanAnswer:        q.CanAnswer,
		AnswerReason:     q.AnswerReason,
		AnsweredActionID: q.AnsweredActionID,
		AnswerStepID:     q.AnswerStepID,
	}
	if q.Questions != nil {
		out.Questions = make([]ui.QuestionSpec, len(q.Questions))
		for i, item := range q.Questions {
			out.Questions[i] = ui.QuestionSpec{
				ID:       item.ID,
				Text:     item.Text,
				Options:  cloneCardStrings(item.Options),
				Blocking: item.Blocking,
			}
		}
	}
	return out
}

// reviewCardViewFromEngine 映射审阅卡：结论字段原样保留，Issues 与 Gate 的各切片均深拷贝；
// Gate.Known=false 时的空 Shards 也照原样返回，绝不补计数或改写 Complete/Approved 等矛盾值。
func reviewCardViewFromEngine(r engine.ReviewCardData) *ui.ReviewCardView {
	return &ui.ReviewCardView{
		ArtifactSHA:   r.ArtifactSHA,
		ReviewMember:  r.ReviewMember,
		ReviewMembers: cloneCardStrings(r.ReviewMembers),
		RuleDigest:    r.RuleDigest,
		Verdict:       r.Verdict,
		Summary:       r.Summary,
		Issues:        cloneCardSlice(r.Issues),
		ReviewPassed:  r.ReviewPassed,
		Gate:          gateProgressViewFromEngine(r.Gate),
	}
}

// gateProgressViewFromEngine 映射分片收齐进度：Known/Status/Complete/Approved/Reason 原样复制，
// Missing/Failed/Human 与每个分片的 RequiredAC 都复制为独立切片。
func gateProgressViewFromEngine(g engine.GateProgress) ui.GateProgressView {
	out := ui.GateProgressView{
		Known:         g.Known,
		Status:        g.Status,
		Complete:      g.Complete,
		Approved:      g.Approved,
		Reason:        g.Reason,
		MissingShards: cloneCardStrings(g.MissingShards),
		FailedShards:  cloneCardStrings(g.FailedShards),
		HumanShards:   cloneCardStrings(g.HumanShards),
	}
	if g.Shards != nil {
		out.Shards = make([]ui.ShardProgressView, len(g.Shards))
		for i, s := range g.Shards {
			out.Shards[i] = ui.ShardProgressView{
				ShardID:    s.ShardID,
				Member:     s.Member,
				RequiredAC: cloneCardStrings(s.RequiredAC),
				State:      s.State,
				Retries:    s.Retries,
				Diagnostic: s.Diagnostic,
			}
		}
	}
	return out
}

// cardButtonsFromEngine 映射 Engine 按真实 claims 下发的动作声明：Action/Label/CommandKind/Enabled 原样复制，
// DisabledReason 取 Engine 的 Reason，Dangerous 原样保留；是否属于 P4c 白名单/能否渲染由 UI 决定。
func cardButtonsFromEngine(actions []engine.CardAction) []ui.CardButton {
	if actions == nil {
		return nil
	}
	out := make([]ui.CardButton, len(actions))
	for i, a := range actions {
		out[i] = ui.CardButton{
			Action:         a.Action,
			Label:          a.Label,
			CommandKind:    a.CommandKind,
			Enabled:        a.Enabled,
			DisabledReason: a.Reason,
			Dangerous:      a.Dangerous,
		}
	}
	return out
}

// cloneCardStrings 深拷贝字符串切片；保留 nil 与空切片的区别，调用方修改结果不影响原切片。
func cloneCardStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// cloneCardStringMap 深拷贝 answers 映射；nil 保持 nil，空映射保持非 nil 空映射。
func cloneCardStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// cloneCardSlice 深拷贝值类型切片（Issue 全部为值字段），保留 nil/空的区别。
func cloneCardSlice[T any](in []T) []T {
	if in == nil {
		return nil
	}
	out := make([]T, len(in))
	copy(out, in)
	return out
}
