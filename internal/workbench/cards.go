package workbench

import (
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

// cardViewFromEngine 把一张 Engine 卡片逐字段、深拷贝地映射为 UI 只读视图。
// 未知 Kind 也保留通用字段；对应 Kind 的嵌套结构为 nil 时结果同样为 nil，不合成占位数据。
// DraftAnswers 是 P4a 不使用的 UI 本地草稿，始终留空。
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
		ArtifactSHA:  r.ArtifactSHA,
		ReviewMember: r.ReviewMember,
		RuleDigest:   r.RuleDigest,
		Verdict:      r.Verdict,
		Summary:      r.Summary,
		Issues:       cloneCardSlice(r.Issues),
		ReviewPassed: r.ReviewPassed,
		Gate:         gateProgressViewFromEngine(r.Gate),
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

// cardButtonsFromEngine 映射后续切片才启用的动作声明：Action/Label/CommandKind/Enabled 原样复制，
// DisabledReason 取 Engine 的 Reason，Dangerous 原样保留；P4a 的 Engine 目前总是返回空集合。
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
