package ui

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// 页面签下标。仅本地导航状态，不写回控制器、不触发任何 Engine/Backend 命令。
const (
	consoleTabChat = iota
	consoleTabWork
	consoleTabReview
	consoleTabMerge
	consoleTabVerdict
)

var consoleTabNames = [...]string{"对话", "工作包", "审阅", "合并", "终验"}

// m3ConsoleActiveSession 从只读投影中取当前活动会话；WorkspaceGroups 作为 Sessions 的回退来源。
func m3ConsoleActiveSession(v M3View) (SessionView, bool) {
	for _, s := range v.Sessions {
		if s.ID == v.ActiveSessionID {
			return s, true
		}
	}
	for _, g := range v.WorkspaceGroups {
		for _, s := range g.Sessions {
			if s.ID == v.ActiveSessionID {
				return s, true
			}
		}
	}
	return SessionView{}, false
}

func m3CardsOfKind(cards []CardView, kind string) []CardView {
	out := make([]CardView, 0, len(cards))
	for _, c := range cards {
		if c.Kind == kind {
			out = append(out, c)
		}
	}
	return out
}

func m3ReviewCardPassed(c CardView) bool {
	return c.Review != nil && c.Review.ReviewPassed
}

func m3ReviewCardFailed(c CardView) bool {
	switch strings.ToLower(strings.TrimSpace(c.Status)) {
	case "fail", "failed", "blocked", "rejected":
		return true
	}
	if c.Review == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(c.Review.Verdict)) {
	case "fail", "failed", "blocked", "rejected":
		return true
	default:
		return false
	}
}

// m3ReviewCardOutcome 按真实枚举归类：pass/fail/incomplete/need-human/unknown 来自 Engine；
// 原始 verdict=pass 但尚未形成 ReviewPassed 时绝不能算已通过（与卡片渲染口径一致）。
func m3ReviewCardOutcome(c CardView) string {
	if m3ReviewCardFailed(c) {
		return "fail"
	}
	status := strings.ToLower(strings.TrimSpace(c.Status))
	verdict := ""
	passed := false
	if c.Review != nil {
		verdict = strings.ToLower(strings.TrimSpace(c.Review.Verdict))
		passed = c.Review.ReviewPassed
	}
	if passed {
		return "pass"
	}
	switch status {
	case "needs-human", "need-human":
		return "needs-human"
	case "incomplete", "pending":
		return "incomplete"
	case "unknown":
		return "unknown"
	}
	switch verdict {
	case "needs-human", "need-human":
		return "needs-human"
	case "incomplete", "pending":
		return "incomplete"
	case "unknown":
		return "unknown"
	}
	if status == "pass" || status == "passed" || status == "approved" || verdict == "pass" || verdict == "passed" || verdict == "approved" {
		return "unconfirmed-pass"
	}
	return "unknown"
}

func m3MergeCardMerged(c CardView) bool {
	return c.Merge != nil && c.Merge.Published && strings.TrimSpace(c.Merge.MergeCommit) != ""
}

func m3MergeCardPending(c CardView) bool {
	if c.Merge != nil && c.Merge.Pending {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(c.Status)) {
	case "pending", "awaiting-acceptance":
		return true
	default:
		return false
	}
}

// m3MergeCardBucket 区分真实合并事实：仅 Published+MergeCommit 才已合并；Published 无 commit
// 只是“发布未证实”（旧 package.publish）；needs-human 优先，不冒充普通待确认。
func m3MergeCardBucket(c CardView) string {
	status := strings.ToLower(strings.TrimSpace(c.Status))
	switch status {
	case "needs-human", "need-human", "blocked", "failed":
		return "needs-human"
	}
	if m3MergeCardMerged(c) {
		return "merged"
	}
	if c.Merge != nil && c.Merge.Published {
		return "published-unverified"
	}
	if m3MergeCardPending(c) {
		return "pending"
	}
	return "unknown"
}

// consoleStageState 是阶段条展示状态；不表示虚构的业务进度，只描述由真实字段得出的当前事实。
type consoleStageState int

const (
	consoleStageWait consoleStageState = iota
	consoleStageActive
	consoleStageDone
	consoleStageError
	consoleStageWarning
)

type consoleStageItem struct {
	Label  string
	Detail string
	State  consoleStageState
}

func consoleStageColor(st consoleStageState) style.Color {
	switch st {
	case consoleStageDone:
		return consoleSuccess
	case consoleStageActive:
		return consoleInfo
	case consoleStageError:
		return consoleDanger
	case consoleStageWarning:
		return consoleWarning
	default:
		return consoleTextSecondary
	}
}

// m3ConsoleCurrentRunID 返回当前活动会话的当前 run ID；若活动 run 无 ID，回退 ChatRunID。
// 阶段条只看当前 run 的卡片，避免同一会话历史 run 的 review/merge/包卡冒充当前进度。
func m3ConsoleCurrentRunID(v M3View) string {
	if active, ok := m3ConsoleActiveSession(v); ok && active.Run.Present {
		if id := strings.TrimSpace(active.Run.RunID); id != "" {
			return id
		}
	}
	return strings.TrimSpace(v.ChatRunID)
}

func m3ConsoleRunCards(v M3View) []CardView {
	id := m3ConsoleCurrentRunID(v)
	if id == "" {
		return nil
	}
	out := make([]CardView, 0, len(v.Cards))
	for _, c := range v.Cards {
		if strings.TrimSpace(c.RunID) == id {
			out = append(out, c)
		}
	}
	return out
}

// m3ConsoleStageItems 只从 M3View 的现有真实字段派生阶段事实：
//   - 只使用当前活动 run 的卡片（m3ConsoleRunCards），历史 run 的 review/merge/包卡不冒充当前进度；
//   - 设置：活动会话是否存在、规则是否冻结（草稿 vs 已冻结）；
//   - 计划：仅以当前 run 卡片的非空 PackageID 去重计数（abandon/无包卡不冒充包数据）；
//   - 执行/审阅：按真实枚举 pass/fail/incomplete/need-human/unknown；仅 ReviewPassed=true 才算通过；
//     incomplete 是“未收齐”警示而非“审阅中”；无 review 卡时按当前 run 的真实状态显示执行/人工/停止未证实；
//   - 合并：仅 Published 且 MergeCommit 非空才算已合并；Published 无 commit 是“合并未证实”；needs-human 优先；
//   - 终验：只读 FinalVerdict* 字段（Engine 权威校验后映射）：只在 Overall 真实为 pass/fail 时显示通过/未通过，
//     未产出/原因/运行中如实显示待终验/需人工/终验中，无字段保持“未提供”；
//   - 完成：只认会话 Closed 或当前 run 的 completed/failed/cancelled/needs-human/interrupted/cancelling 事实。
//
// 任何缺失/未知数据都为 wait，不填假进度。
func m3ConsoleStageItems(v M3View) []consoleStageItem {
	active, hasActive := m3ConsoleActiveSession(v)
	runStatus := ""
	if hasActive {
		runStatus = strings.ToLower(strings.TrimSpace(active.Run.Status))
	}
	if runStatus == "" && v.Running {
		runStatus = "running"
	}
	running := v.Running || runStatus == "running" || runStatus == "cancelling"
	cards := m3ConsoleRunCards(v)

	setting := consoleStageItem{Label: "设置", Detail: "未开始", State: consoleStageWait}
	if hasActive || v.ActiveSessionID != "" || v.Frozen {
		if v.Frozen || (hasActive && active.Frozen) {
			setting.Detail, setting.State = "规则已冻结", consoleStageDone
		} else {
			setting.Detail, setting.State = "草稿 · 可编辑规则", consoleStageActive
		}
	}

	// 计划：仅当前 run 中真实出现的 PackageID；无包卡不推断已产出计划。
	plan := consoleStageItem{Label: "计划", Detail: "未提供", State: consoleStageWait}
	pkgIDs := make(map[string]struct{}, len(cards))
	for _, c := range cards {
		if id := strings.TrimSpace(c.PackageID); id != "" {
			pkgIDs[id] = struct{}{}
		}
	}
	if len(pkgIDs) > 0 {
		plan.Detail, plan.State = fmt.Sprintf("可见 %d 个工作包", len(pkgIDs)), consoleStageDone
	}

	reviews := m3CardsOfKind(cards, CardKindReview)
	exec := consoleStageItem{Label: "执行/审阅", Detail: "未提供", State: consoleStageWait}
	if len(reviews) > 0 {
		counts := map[string]int{}
		for _, c := range reviews {
			counts[m3ReviewCardOutcome(c)]++
		}
		switch {
		case counts["fail"] > 0:
			exec.Detail, exec.State = fmt.Sprintf("%d 项未通过", counts["fail"]), consoleStageError
		case counts["needs-human"] > 0:
			exec.Detail, exec.State = fmt.Sprintf("需人工 · %d 项", counts["needs-human"]), consoleStageWarning
		case counts["incomplete"] > 0:
			exec.Detail, exec.State = fmt.Sprintf("审阅未收齐 · %d 项", counts["incomplete"]), consoleStageWarning
		case counts["unconfirmed-pass"] > 0:
			exec.Detail, exec.State = fmt.Sprintf("审阅待确认 · %d 项", counts["unconfirmed-pass"]), consoleStageWarning
		case counts["unknown"] > 0:
			exec.Detail, exec.State = fmt.Sprintf("审阅状态未知 · %d 项", counts["unknown"]), consoleStageWait
		default:
			exec.Detail, exec.State = fmt.Sprintf("%d 项审阅通过", counts["pass"]), consoleStageDone
		}
	} else {
		switch runStatus {
		case "needs-human":
			exec.Detail, exec.State = "需人工处理", consoleStageWarning
		case "interrupted":
			exec.Detail, exec.State = "上次运行中断（停止未证实）", consoleStageWarning
		case "cancelling":
			exec.Detail, exec.State = "取消中 · 停止未证实", consoleStageWarning
		case "failed":
			exec.Detail, exec.State = "运行失败", consoleStageError
		case "cancelled", "canceled":
			exec.Detail, exec.State = "运行已取消", consoleStageError
		default:
			if running {
				exec.Detail, exec.State = "执行中", consoleStageActive
			}
		}
	}

	merges := m3CardsOfKind(cards, CardKindMerge)
	merge := consoleStageItem{Label: "合并", Detail: "未提供", State: consoleStageWait}
	if len(merges) > 0 {
		counts := map[string]int{}
		for _, c := range merges {
			counts[m3MergeCardBucket(c)]++
		}
		needHuman, merged, pending, unverified, unknown := counts["needs-human"], counts["merged"], counts["pending"], counts["published-unverified"], counts["unknown"]
		switch {
		case needHuman > 0:
			merge.Detail, merge.State = fmt.Sprintf("合并需人工 · %d 项", needHuman), consoleStageWarning
		case merged > 0 && pending == 0 && unverified == 0 && unknown == 0:
			merge.Detail, merge.State = fmt.Sprintf("%d 项已合并", merged), consoleStageDone
		case merged == 0 && pending == 0 && unverified == 0 && unknown > 0:
			merge.Detail, merge.State = fmt.Sprintf("%d 项待登记 · 不可确认", unknown), consoleStageWarning
		case merged == 0 && pending > 0 && unverified == 0:
			merge.Detail, merge.State = fmt.Sprintf("%d 项待确认合并", pending), consoleStageActive
		case merged == 0 && unverified > 0 && pending == 0 && unknown == 0:
			merge.Detail, merge.State = fmt.Sprintf("%d 项已发布 · 合并未证实", unverified), consoleStageWarning
		default:
			parts := make([]string, 0, 4)
			if merged > 0 {
				parts = append(parts, fmt.Sprintf("已合并 %d", merged))
			}
			if pending > 0 {
				parts = append(parts, fmt.Sprintf("待确认 %d", pending))
			}
			if unverified > 0 {
				parts = append(parts, fmt.Sprintf("未证实 %d", unverified))
			}
			if unknown > 0 {
				parts = append(parts, fmt.Sprintf("待登记 %d", unknown))
			}
			merge.Detail = strings.Join(parts, " · ")
			if unverified > 0 || unknown > 0 {
				merge.State = consoleStageWarning
			} else {
				merge.State = consoleStageActive
			}
		}
	}

	// 终验：只读 FinalVerdict*（Engine ValidateVerdict 后的 Overall/Digest/AC 名单）；无字段→未提供，
	// 绝不从 review 卡冒充终验通过。
	verdictDetail, verdictState := m3ConsoleVerdictStage(v)
	verdict := consoleStageItem{Label: "终验", Detail: verdictDetail, State: verdictState}

	done := consoleStageItem{Label: "完成", Detail: "未完成", State: consoleStageWait}
	if hasActive {
		switch {
		case active.Closed:
			switch runStatus {
			case "failed":
				done.Detail, done.State = "已关闭 · 上次运行失败", consoleStageWarning
			case "needs-human":
				done.Detail, done.State = "已关闭 · 需人工处理", consoleStageWarning
			case "cancelled", "canceled":
				done.Detail, done.State = "已关闭 · 上次运行已取消", consoleStageWarning
			case "interrupted", "cancelling":
				done.Detail, done.State = "已关闭 · 停止未证实", consoleStageWarning
			default:
				done.Detail, done.State = "会话已关闭", consoleStageDone
			}
		case runStatus == "completed":
			done.Detail, done.State = "本次运行已完成", consoleStageDone
		case runStatus == "failed":
			done.Detail, done.State = "运行失败", consoleStageError
		case runStatus == "cancelled" || runStatus == "canceled":
			done.Detail, done.State = "运行已取消", consoleStageError
		case runStatus == "needs-human":
			done.Detail, done.State = "需人工处理", consoleStageWarning
		case runStatus == "interrupted":
			done.Detail, done.State = "上次运行中断（停止未证实）", consoleStageWarning
		case runStatus == "cancelling":
			done.Detail, done.State = "取消中 · 停止未证实", consoleStageWarning
		}
	}

	return []consoleStageItem{setting, plan, exec, merge, verdict, done}
}

// renderConsoleStageStrip 渲染只读阶段条：色点 + 标签 + 真实派生事实，随 rev 刷新；
// 无输入控件，不影响 DynamicOn 信号复用。
func renderConsoleStageStrip(snapshot func() M3View) {
	ui.Dynamic(func() {
		v := snapshot()
		items := m3ConsoleStageItems(v)
		ui.Row().Style(style.Width(style.Fill), style.Gap(14), style.Wrap(true), style.Align(style.Center), style.PaddingX(2)).Children(func() {
			for _, it := range items {
				item := it
				ui.Row().Style(style.Gap(6), style.Align(style.Center)).Children(func() {
					ui.Box().Style(style.Width(7), style.Height(7), style.Radius(4), style.Background(consoleStageColor(item.State))).Children(func() {})
					ant.Paragraph(item.Label, ant.TextSecondary()).Style(style.FontSize(12), style.FontWeight(600), style.TextColor(consoleTextPrimary))
					ant.Paragraph(item.Detail, ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleStageColor(item.State)))
				})
			}
		})
	})
}

func m3ConsoleTabCounts(cards []CardView) map[int]int {
	counts := map[int]int{
		consoleTabReview: len(m3CardsOfKind(cards, CardKindReview)),
		consoleTabMerge:  len(m3CardsOfKind(cards, CardKindMerge)),
	}
	for _, c := range cards {
		if c.Kind == CardKindApproval || c.Kind == CardKindAbandon {
			counts[consoleTabWork]++
		}
	}
	return counts
}

// m3ConsoleTabLabel 仅当有真实卡片计数时在页签名后附计数，否则只显示页签名。
func m3ConsoleTabLabel(index int, cards []CardView) string {
	base := consoleTabNames[index]
	if n := m3ConsoleTabCounts(cards)[index]; n > 0 {
		return fmt.Sprintf("%s %d", base, n)
	}
	return base
}

func m3ConsoleTabItems(cards []CardView) []ant.TabItem {
	items := make([]ant.TabItem, len(consoleTabNames))
	for i := range consoleTabNames {
		items[i] = ant.Tab(m3ConsoleTabLabel(i, cards))
	}
	return items
}

// m3CardsForConsoleTab 把现有卡片按真实 Kind 归入页签：
//   - 对话：默认页，保持全部卡片与群聊消息流（既有行为不变）；
//   - 工作包：当前 M3View 只有 approval/abandon 这类包/步骤门禁卡，归入此签；
//   - 审阅：review 卡；合并：merge 卡；终验：不归卡片，由终验数据面按 FinalVerdict*/MainMerge* 渲染（无数据为空态）。
//
// 不把 review 卡冒充终验；终验卡片过滤保持 nil，真实终验/主分支合回数据由 renderConsoleVerdict 展示。
func m3CardsForConsoleTab(cards []CardView, tab int) []CardView {
	switch tab {
	case consoleTabWork:
		out := make([]CardView, 0, len(cards))
		for _, c := range cards {
			if c.Kind == CardKindApproval || c.Kind == CardKindAbandon {
				out = append(out, c)
			}
		}
		return out
	case consoleTabReview:
		return m3CardsOfKind(cards, CardKindReview)
	case consoleTabMerge:
		return m3CardsOfKind(cards, CardKindMerge)
	case consoleTabVerdict:
		return nil
	default:
		out := make([]CardView, len(cards))
		copy(out, cards)
		return out
	}
}

func m3ConsoleTabEmptyCopy(tab int) (title, desc string) {
	switch tab {
	case consoleTabWork:
		return "尚无工作包门禁卡片", "人工复核或等待停止卡片出现后，会在这里展示。"
	case consoleTabReview:
		return "尚无审阅结论", "审阅结论到达后，会在这里展示通过、未通过或待定状态。"
	case consoleTabMerge:
		return "尚无合并事项", "待确认合并或已发布结果会在这里展示。"
	case consoleTabVerdict:
		return "尚无终验结论", "终验产出后会在这里展示总体结论、AC 覆盖与摘要。"
	default:
		return "尚无群聊消息", "在底部输入任务说明后发送首条指令。"
	}
}

// m3ConsoleBlockingQuestionCount 统计当前 pending 问题卡中的阻塞问题数（优先按子问题 Blocking；
// 无子问题结构时回退整卡 Blocking）。已回答/已过期问题不计入。
func m3ConsoleBlockingQuestionCount(cards []CardView) int {
	total := 0
	for _, c := range cards {
		if c.Kind != CardKindQuestion || c.Status != "pending" {
			continue
		}
		if c.Question != nil && len(c.Question.Questions) > 0 {
			n := 0
			for _, q := range c.Question.Questions {
				if q.Blocking {
					n++
				}
			}
			if n > 0 {
				total += n
				continue
			}
		}
		if c.Blocking {
			total++
		}
	}
	return total
}

// renderConsoleBlockingQuestionBanner 在所有页面签上方常驻阻塞问题提示：问题卡主操作在“对话”签，
// 停留在其它签时也始终可见阻塞事实与“查看问题”入口（只切换本地页签，不发命令）。
func renderConsoleBlockingQuestionBanner(v M3View, tabSig *ui.Signal[int]) {
	n := m3ConsoleBlockingQuestionCount(v.Cards)
	if n == 0 {
		return
	}
	ui.Row().Style(
		style.Width(style.Fill), style.Gap(8), style.Wrap(true), style.Align(style.Center),
		style.PaddingX(10), style.PaddingY(5), style.Background(consoleBgRaised),
		style.Radius(8), style.BorderWidth(1), style.BorderColor(consoleWarning),
	).Children(func() {
		ui.Box().Style(style.Width(7), style.Height(7), style.Radius(4), style.Background(consoleWarning)).Children(func() {})
		ant.Paragraph(fmt.Sprintf("待回答阻塞问题 %d 个：当前运行等待澄清。", n), ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleWarning))
		ant.Button("查看问题", ant.Size(ant.Small), ant.OnClick(func() {
			tabSig.Set(consoleTabChat)
		}))
	})
}

func renderConsoleTabs(tabSig *ui.Signal[int], v M3View) {
	ant.Tabs(tabSig, m3ConsoleTabItems(v.Cards), ant.TabsWrap(), ant.TabsSize(ant.Small))
}

func renderConsoleTabEmpty(tab int) {
	title, desc := m3ConsoleTabEmptyCopy(tab)
	consoleCard("", func() {
		ui.Column().Style(style.Width(style.Fill), style.Gap(4), style.PaddingY(8), style.Align(style.Center)).Children(func() {
			ant.Paragraph(title, ant.TextStrong())
			ant.Paragraph(desc, ant.TextSecondary())
		})
	})
}
