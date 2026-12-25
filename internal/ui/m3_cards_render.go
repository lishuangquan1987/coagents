package ui

import (
	"fmt"
	"sort"
	"strings"

	"coagents/internal/agent"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// m3CardGateUnknownText 是 ReviewGate 分片进度未知时唯一的进度文案：
// 只说明当前进程无法得知收齐情况，不显示任何计数（如 0/N）或「已收齐」。
const m3CardGateUnknownText = "分片收齐进度未知（重启/候选变更，需重收）"

// m3ShouldRenderCards 仅在有卡片时渲染卡片区；无卡时完全不建节点，不显示空占位。
func m3ShouldRenderCards(cards []CardView) bool {
	return len(cards) > 0
}

// renderM3Cards 把只读卡片按 provider 顺序渲染为独立 ant.Card。
// P4a 只展示 Summary/Reason/只读字段文本：不读取或渲染 Actions、DraftAnswers，
// 不创建 Button/TextInput/TextArea 等任何可操作控件（输入与动作由 P4b/P4c 接线）。
func renderM3Cards(cards []CardView) {
	for _, card := range cards {
		renderM3Card(card)
	}
}

func renderM3Card(card CardView) {
	ant.Card(m3CardTitle(card), func() {
		ui.Column().Style(style.Gap(4), style.Width(style.Fill)).Children(func() {
			ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
				for _, tag := range m3CardTags(card) {
					ant.Tag(tag.Label, tag.Color)
				}
			})
			if card.Summary != "" {
				ant.Paragraph(card.Summary, ant.TextStrong())
			}
			if card.Reason != "" {
				ant.Paragraph("原因："+card.Reason, ant.TextSecondary())
			}
			for _, line := range m3CardBodyLines(card) {
				ant.Paragraph(line)
			}
		})
	}, ant.CardSize(ant.Small), ant.CardBordered(true))
}

// m3CardTagView 是卡片左上角只读标签的文案与颜色。
type m3CardTagView struct {
	Label string
	Color ant.TagOption
}

// m3CardTags 汇总一张卡片展示的 Kind/状态/结论/阻塞标签；不含任何动作。
func m3CardTags(c CardView) []m3CardTagView {
	tags := []m3CardTagView{{Label: m3CardKindLabel(c.Kind), Color: m3CardKindColor(c)}}
	if strings.TrimSpace(c.Status) != "" {
		tags = append(tags, m3CardTagView{Label: m3CardStatusLabel(c), Color: m3CardStatusColor(c.Status)})
	}
	if c.Blocking {
		tags = append(tags, m3CardTagView{Label: "阻塞", Color: ant.TagWarning()})
	}
	if c.Kind == CardKindReview && c.Review != nil {
		if verdict := strings.TrimSpace(c.Review.Verdict); verdict != "" {
			tags = append(tags, m3CardTagView{
				Label: "结论：" + verdict,
				Color: m3VerdictColor(verdict, c.Review.ReviewPassed),
			})
		}
		if c.Review.ReviewPassed {
			// ReviewPassed 是持久的历史结论，不表示当前进程的分片已收齐。
			tags = append(tags, m3CardTagView{Label: "审阅已通过（历史结论）", Color: ant.TagSuccess()})
		}
	}
	return tags
}

func m3CardTitle(c CardView) string {
	if title := strings.TrimSpace(c.Title); title != "" {
		return title
	}
	switch c.Kind {
	case CardKindQuestion:
		return "问题卡"
	case CardKindReview:
		return "审阅结论"
	case CardKindApproval:
		return "人工复核"
	case CardKindMerge:
		return "合并确认"
	case CardKindAbandon:
		return "等待停止证实"
	default:
		return "卡片"
	}
}

func m3CardKindLabel(kind string) string {
	switch kind {
	case CardKindQuestion:
		return "问题"
	case CardKindReview:
		return "审阅"
	case CardKindApproval:
		return "人工复核"
	case CardKindMerge:
		return "合并"
	case CardKindAbandon:
		return "等待停止"
	default:
		if k := strings.TrimSpace(kind); k != "" {
			return k
		}
		return "卡片"
	}
}

func m3CardStatusLabel(c CardView) string {
	if c.Kind == CardKindQuestion {
		switch c.Status {
		case "pending":
			return "待回答"
		case "answered":
			return "已回答"
		case "superseded":
			return "已过期"
		}
	}
	switch c.Status {
	case "pending":
		return "待处理"
	case "answered":
		return "已回答"
	case "superseded":
		return "已过期"
	default:
		return c.Status
	}
}

func m3CardKindColor(c CardView) ant.TagOption {
	switch c.Kind {
	case CardKindQuestion:
		return ant.TagPrimary()
	case CardKindReview:
		if c.Review != nil {
			return m3VerdictColor(c.Review.Verdict, c.Review.ReviewPassed)
		}
		return ant.TagWarning()
	case CardKindMerge:
		return ant.TagPrimary()
	case CardKindApproval, CardKindAbandon:
		return ant.TagWarning()
	default:
		return ant.TagCyan()
	}
}

func m3CardStatusColor(status string) ant.TagOption {
	switch status {
	case "pass", "approved", "published", "complete", "completed", "answered":
		return ant.TagSuccess()
	case "fail", "failed", "blocked", "rejected":
		return ant.TagError()
	case "pending", "incomplete", "need-human", "unknown", "superseded", "cancelling", "interrupted":
		return ant.TagWarning()
	default:
		return ant.TagCyan()
	}
}

func m3VerdictColor(verdict string, reviewPassed bool) ant.TagOption {
	switch verdict {
	case "pass":
		if reviewPassed {
			return ant.TagSuccess()
		}
		// 只有原始 verdict、尚未形成 ReviewPassed 时不能显示为已通过结论。
		return ant.TagWarning()
	case "fail":
		return ant.TagError()
	case "incomplete", "need-human", "unknown":
		return ant.TagWarning()
	default:
		return ant.TagCyan()
	}
}

// m3CardDisplayText 汇总一张卡片实际展示的全部只读文字（标题/标签/摘要/原因/正文行），
// 不包含 Actions/DraftAnswers；只用于文案断言与只读性核对，不参与业务状态。
func m3CardDisplayText(c CardView) string {
	parts := []string{m3CardTitle(c)}
	for _, tag := range m3CardTags(c) {
		parts = append(parts, tag.Label)
	}
	if c.Summary != "" {
		parts = append(parts, c.Summary)
	}
	if c.Reason != "" {
		parts = append(parts, "原因："+c.Reason)
	}
	parts = append(parts, m3CardBodyLines(c)...)
	return strings.Join(parts, "\n")
}

// m3CardBodyLines 按 Kind 生成只读正文行；所有字段都按不可信文本原样展示，
// 不解析 HTML、不执行其中内容，也不根据任何 UI 文案推导业务结论。
func m3CardBodyLines(c CardView) []string {
	switch c.Kind {
	case CardKindQuestion:
		return m3QuestionCardLines(c)
	case CardKindReview:
		return m3ReviewCardLines(c)
	case CardKindApproval:
		return m3ApprovalCardLines(c)
	case CardKindMerge:
		return m3MergeCardLines(c)
	case CardKindAbandon:
		return m3AbandonCardLines(c)
	default:
		return nil
	}
}

func m3QuestionCardLines(c CardView) []string {
	q := c.Question
	if q == nil {
		return nil
	}
	lines := make([]string, 0, len(q.Questions)*3)
	seen := make(map[string]bool, len(q.Questions))
	for _, item := range q.Questions {
		seen[item.ID] = true
		text := strings.TrimSpace(item.Text)
		if text == "" {
			text = "（题目文本为空）"
		}
		if item.ID != "" {
			text = "[" + item.ID + "] " + text
		}
		if item.Blocking {
			text += "（阻塞）"
		}
		lines = append(lines, text)
		if len(item.Options) > 0 {
			lines = append(lines, "  选项（只读）："+strings.Join(item.Options, " / "))
		}
		if ans, ok := q.Answers[item.ID]; ok {
			if ans == "" {
				lines = append(lines, "  已答：（空）")
			} else {
				lines = append(lines, "  已答："+ans)
			}
		}
	}
	// 题目列表之外的答案也如实展示（按键排序保证稳定文案），不丢弃已有回答。
	var extraKeys []string
	for key := range q.Answers {
		if !seen[key] {
			extraKeys = append(extraKeys, key)
		}
	}
	sort.Strings(extraKeys)
	for _, key := range extraKeys {
		if ans := q.Answers[key]; ans == "" {
			lines = append(lines, "已答 "+key+"：（空）")
		} else {
			lines = append(lines, "已答 "+key+"："+ans)
		}
	}
	if len(q.Questions) == 0 && len(lines) == 0 && strings.TrimSpace(c.Summary) == "" && strings.TrimSpace(c.Reason) == "" {
		lines = append(lines, "未提供问题内容")
	}
	return lines
}

func m3ReviewCardLines(c CardView) []string {
	r := c.Review
	if r == nil {
		return nil
	}
	lines := make([]string, 0, 8+len(r.Issues))
	if r.ArtifactSHA != "" {
		lines = append(lines, "ArtifactSHA："+r.ArtifactSHA)
	}
	if r.ReviewMember != "" {
		lines = append(lines, "审阅成员："+r.ReviewMember)
	}
	if r.RuleDigest != "" {
		lines = append(lines, "规则摘要："+r.RuleDigest)
	}
	if r.Summary != "" && r.Summary != c.Summary {
		lines = append(lines, "审阅摘要："+r.Summary)
	}
	for _, issue := range r.Issues {
		if line := m3IssueLine(issue); line != "" {
			lines = append(lines, line)
		}
	}
	lines = append(lines, m3GateLines(r.Gate)...)
	return lines
}

// m3IssueLine 只展示 severity/file:line/title/ac；Detail/Suggestion 原文不进入 UI，
// 更不会被当作 HTML 或命令执行。
func m3IssueLine(issue agent.Issue) string {
	parts := make([]string, 0, 4)
	if severity := strings.TrimSpace(issue.Severity); severity != "" {
		parts = append(parts, severity)
	}
	file := strings.TrimSpace(issue.File)
	location := file
	switch {
	case file != "" && issue.Line > 0:
		location = fmt.Sprintf("%s:%d", file, issue.Line)
	case file == "" && issue.Line > 0:
		location = fmt.Sprintf("line %d", issue.Line)
	}
	if location != "" {
		parts = append(parts, location)
	}
	if title := strings.TrimSpace(issue.Title); title != "" {
		parts = append(parts, title)
	}
	if ac := strings.TrimSpace(issue.AC); ac != "" {
		parts = append(parts, "AC="+ac)
	}
	if len(parts) == 0 {
		return ""
	}
	return "审阅问题：" + strings.Join(parts, " | ")
}

// m3GateLines 只按 Gate.Known 分支展示分片进度：
//   - Known=false：只显示未知说明（可附 Reason），完全忽略 Status/Complete/Approved/Shards，
//     因此不会显示 0/N、已收齐或任何伪造的收齐结论；
//   - Known=true：展示真实状态、收齐/通过标志、原因与缺失/失败/人工/逐分片进度。
func m3GateLines(g GateProgressView) []string {
	if !g.Known {
		lines := []string{m3CardGateUnknownText}
		if reason := strings.TrimSpace(g.Reason); reason != "" {
			lines = append(lines, "分片说明："+reason)
		}
		return lines
	}
	lines := make([]string, 0, 6+len(g.Shards))
	status := strings.TrimSpace(g.Status)
	if status == "" {
		status = "unknown"
	}
	lines = append(lines, fmt.Sprintf("分片裁定：%s（收齐：%s，通过：%s）",
		status, m3BoolText(g.Complete), m3BoolText(g.Approved)))
	if reason := strings.TrimSpace(g.Reason); reason != "" {
		lines = append(lines, "分片说明："+reason)
	}
	if len(g.MissingShards) > 0 {
		lines = append(lines, "缺失分片："+strings.Join(g.MissingShards, "、"))
	}
	if len(g.FailedShards) > 0 {
		lines = append(lines, "失败分片："+strings.Join(g.FailedShards, "、"))
	}
	if len(g.HumanShards) > 0 {
		lines = append(lines, "待人工分片："+strings.Join(g.HumanShards, "、"))
	}
	for _, shard := range g.Shards {
		parts := make([]string, 0, 6)
		if id := strings.TrimSpace(shard.ShardID); id != "" {
			parts = append(parts, "分片 "+id)
		}
		if shard.Member != "" {
			parts = append(parts, "member="+shard.Member)
		}
		if shard.State != "" {
			parts = append(parts, "state="+shard.State)
		}
		if len(shard.RequiredAC) > 0 {
			parts = append(parts, "AC="+strings.Join(shard.RequiredAC, ","))
		}
		parts = append(parts, fmt.Sprintf("retries=%d", shard.Retries))
		if diagnostic := strings.TrimSpace(shard.Diagnostic); diagnostic != "" {
			parts = append(parts, "诊断="+diagnostic)
		}
		lines = append(lines, strings.Join(parts, " · "))
	}
	return lines
}

func m3ApprovalCardLines(c CardView) []string {
	a := c.Approval
	if a == nil {
		return nil
	}
	lines := make([]string, 0, 8)
	if a.PackageID != "" {
		lines = append(lines, "PackageID："+a.PackageID)
	}
	if a.CandidateSHA != "" {
		lines = append(lines, "CandidateSHA："+a.CandidateSHA)
	}
	lines = append(lines,
		"分片收齐："+m3BoolText(a.GateComplete),
		"分片通过："+m3BoolText(a.GatePass),
		"ManualOnly："+m3BoolText(a.ManualOnly),
		"需人工复核证据："+m3BoolText(a.EvidenceRequired),
		"存在阻塞性审阅问题："+m3BoolText(a.BlockerBlocked),
	)
	if a.BlockerBlocked {
		lines = append(lines, "存在阻塞项：人工复核不可绕过")
	}
	return lines
}

func m3MergeCardLines(c CardView) []string {
	m := c.Merge
	if m == nil {
		return nil
	}
	lines := make([]string, 0, 8)
	if m.PackageID != "" {
		lines = append(lines, "PackageID："+m.PackageID)
	}
	if m.CandidateSHA != "" {
		lines = append(lines, "CandidateSHA："+m.CandidateSHA)
	} else {
		lines = append(lines, "CandidateSHA：（未提供）")
	}
	if m.ExpectedDigest != "" {
		lines = append(lines, "ExpectedDigest："+m.ExpectedDigest)
	} else {
		lines = append(lines, "ExpectedDigest：未登记")
	}
	lines = append(lines,
		"待验收候选已登记："+m3BoolText(m.Pending),
		"ManualOnly："+m3BoolText(m.ManualOnly),
	)
	if m.WorkMode != "" {
		lines = append(lines, "WorkMode："+m.WorkMode)
	} else {
		lines = append(lines, "WorkMode：（未提供）")
	}
	if m.Published {
		lines = append(lines, "合并状态：已发布")
		if m.MergeCommit != "" {
			lines = append(lines, "MergeCommit："+m.MergeCommit)
		} else {
			lines = append(lines, "MergeCommit：（未提供）")
		}
	} else {
		// Published=false 时只陈述尚未发布，不显示 MergeCommit，也不使用「已合并」等肯定文案。
		lines = append(lines, "合并状态：尚未发布")
	}
	return lines
}

func m3AbandonCardLines(c CardView) []string {
	a := c.Abandon
	if a == nil {
		return nil
	}
	lines := make([]string, 0, 10)
	if a.StepID != "" {
		lines = append(lines, "StepID："+a.StepID)
	}
	if a.MemberID != "" {
		lines = append(lines, "MemberID："+a.MemberID)
	}
	if a.StepStatus != "" {
		lines = append(lines, "步骤状态："+a.StepStatus)
	}
	lines = append(lines,
		"停止已证实："+m3BoolText(a.StopProven),
		"已放弃等待："+m3BoolText(a.Abandoned),
	)
	if !a.StopProven {
		lines = append(lines, "停止未证实，写域仍阻断")
	}
	if a.Warning != "" {
		lines = append(lines, "警告："+a.Warning)
	}
	if a.ScopeIntentID != "" {
		lines = append(lines, "ScopeIntentID："+a.ScopeIntentID)
	}
	if len(a.UnknownScopes) > 0 {
		lines = append(lines, "未知写域："+strings.Join(a.UnknownScopes, "、"))
	}
	return lines
}

func m3BoolText(b bool) string {
	if b {
		return "是"
	}
	return "否"
}
