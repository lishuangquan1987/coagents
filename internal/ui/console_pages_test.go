package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

func consoleStageByLabel(t *testing.T, items []consoleStageItem, label string) consoleStageItem {
	t.Helper()
	for _, it := range items {
		if it.Label == label {
			return it
		}
	}
	t.Fatalf("阶段条缺少 %q；items=%+v", label, items)
	return consoleStageItem{}
}

// TestConsoleStageItemsDeriveFromRealFieldsOnly 固化阶段条只读派生：缺失数据一律 wait/未提供，
// 不把 review 卡冒充终验通过，也不在只有 running 时虚构审阅/合并完成。
func TestConsoleStageItemsDeriveFromRealFieldsOnly(t *testing.T) {
	empty := m3ConsoleStageItems(M3View{})
	for _, label := range []string{"设置", "计划", "执行/审阅", "合并", "终验", "完成"} {
		if got := consoleStageByLabel(t, empty, label); got.State != consoleStageWait || strings.Contains(got.Detail, "通过") || strings.Contains(got.Detail, "已合并") {
			t.Fatalf("空视图 %s 应为中性未提供，不得虚构进度：%+v", label, got)
		}
	}

	reviewPending := CardView{ID: "rev-pending", Kind: CardKindReview, RunID: "run-1", PackageID: "pkg-b", Status: "incomplete",
		Review: &ReviewCardView{Verdict: "incomplete"}}
	reviewFailed := CardView{ID: "rev-failed", Kind: CardKindReview, RunID: "run-1", PackageID: "pkg-b", Status: "fail",
		Review: &ReviewCardView{Verdict: "fail", ReviewPassed: false}}
	mergePending := CardView{ID: "merge-pending", Kind: CardKindMerge, RunID: "run-1", PackageID: "pkg-b", Status: "awaiting-acceptance",
		Merge: &MergeCardView{PackageID: "pkg-b", Pending: true, ManualOnly: true}}
	mergeMerged := CardView{ID: "merge-done", Kind: CardKindMerge, RunID: "run-1", PackageID: "pkg-b", Status: "published",
		Merge: &MergeCardView{PackageID: "pkg-b", Published: true, MergeCommit: "abc123"}}
	approval := CardView{ID: "ap-1", Kind: CardKindApproval, RunID: "run-1", PackageID: "pkg-c", Status: "need-human",
		Approval: &ApprovalCardView{PackageID: "pkg-c", ManualOnly: true}}

	draft := M3View{ActiveSessionID: "s1", Sessions: []SessionView{{ID: "s1", Dir: `E:\repo`, Frozen: false, Run: RunView{Present: true, RunID: "run-1", Status: "idle"}}},
		Cards: []CardView{reviewPending, mergePending, approval}}
	items := m3ConsoleStageItems(draft)
	if got := consoleStageByLabel(t, items, "设置"); got.State != consoleStageActive || got.Detail != "草稿 · 可编辑规则" {
		t.Fatalf("草稿会话设置应为 active 草稿：%+v", got)
	}
	if got := consoleStageByLabel(t, items, "计划"); got.State != consoleStageDone || !strings.Contains(got.Detail, "可见 2 个工作包") {
		t.Fatalf("有 pkg-b/pkg-c 卡时计划应显示可见包数据：%+v", got)
	}
	if got := consoleStageByLabel(t, items, "执行/审阅"); got.State != consoleStageWarning || !strings.Contains(got.Detail, "审阅未收齐") {
		t.Fatalf("incomplete/pending review 应显示未收齐警示，而非活动“审阅中”：%+v", got)
	}
	if got := consoleStageByLabel(t, items, "合并"); got.State != consoleStageActive || !strings.Contains(got.Detail, "待确认合并") {
		t.Fatalf("pending merge 应为待确认合并：%+v", got)
	}
	if got := consoleStageByLabel(t, items, "终验"); got.State != consoleStageWait || got.Detail != "未提供" {
		t.Fatalf("无终验字段时必须为未提供：%+v", got)
	}

	running := M3View{Running: true, Sessions: []SessionView{{ID: "s1", Frozen: true, Run: RunView{Present: true, Status: "running"}}}}
	if got := consoleStageByLabel(t, m3ConsoleStageItems(running), "执行/审阅"); got.State != consoleStageActive || got.Detail != "执行中" {
		t.Fatalf("无 review 卡且运行中只能显示执行中，不得虚构审阅结论：%+v", got)
	}
	if got := consoleStageByLabel(t, m3ConsoleStageItems(running), "终验"); got.State != consoleStageWait || got.Detail != "未提供" {
		t.Fatalf("运行中也不得虚构终验：%+v", got)
	}
	if got := consoleStageByLabel(t, m3ConsoleStageItems(running), "合并"); got.State != consoleStageWait {
		t.Fatalf("无 merge 卡时合并不得显示完成：%+v", got)
	}

	finished := M3View{ActiveSessionID: "s1", Frozen: true,
		Sessions: []SessionView{{ID: "s1", Frozen: true, Run: RunView{Present: true, RunID: "run-1", Status: "completed"}}},
		Cards:    []CardView{reviewFailed, mergeMerged, approval}}
	items = m3ConsoleStageItems(finished)
	if got := consoleStageByLabel(t, items, "设置"); got.State != consoleStageDone || got.Detail != "规则已冻结" {
		t.Fatalf("冻结会话设置应为已冻结：%+v", got)
	}
	if got := consoleStageByLabel(t, items, "执行/审阅"); got.State != consoleStageError || got.Detail != "1 项未通过" {
		t.Fatalf("失败 review 应为未通过：%+v", got)
	}
	if got := consoleStageByLabel(t, items, "合并"); got.State != consoleStageDone || got.Detail != "1 项已合并" {
		t.Fatalf("已发布 merge 应为已合并：%+v", got)
	}
	if got := consoleStageByLabel(t, items, "完成"); got.State != consoleStageDone || got.Detail != "本次运行已完成" {
		t.Fatalf("completed run 应显示本次运行已完成：%+v", got)
	}
	if got := consoleStageByLabel(t, items, "终验"); got.State != consoleStageWait || got.Detail != "未提供" {
		t.Fatalf("review/merge 数据不得冒充终验通过：%+v", got)
	}
}

// TestConsolePageTabsFilterCardsWithoutCommands 验证五个页面签：默认“对话”保留全部卡片与既有能力；
// 工作包/审阅/合并只显示对应真实 Kind；终验如实显示空态；切签不发送任何命令。
func TestConsolePageTabsFilterCardsWithoutCommands(t *testing.T) {
	fake := newM3P4bFake(m3P4CardsFixture()...)
	c := NewM3Controller(fake)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()

	// 阶段条与页签均出现；计数来自真实卡片（审阅 1、合并 1、工作包=approval+abandon=2）。
	for _, want := range []string{"设置", "计划", "执行/审阅", "合并", "终验", "完成", "对话", "工作包 2", "审阅 1", "合并 1"} {
		if !tt.HasText(want) {
			t.Fatalf("默认视图缺少阶段/页签文本 %q；texts=%v", want, tt.Texts())
		}
	}
	// 默认对话：现有全部卡片仍可见（不破坏既有合并/审阅/问题/人工动作可达性）。
	for _, want := range []string{"待确认合并", "审阅摘要（卡片）", "需人工复核候选", "已请求取消写者"} {
		if !tt.HasText(want) {
			t.Fatalf("默认对话页应保留全部卡片 %q；texts=%v", want, tt.Texts())
		}
	}
	if !tt.HasText("待回答阻塞问题 1 个") || !tt.HasText("查看问题") {
		t.Fatalf("存在 pending 阻塞问题时应显示常驻阻塞提示；texts=%v", tt.Texts())
	}

	clickTab := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatalf("点击页签 %q 失败：%v；texts=%v", label, err, tt.Texts())
		}
		tt.Frame()
	}

	clickTab("审阅 1")
	if !tt.HasText("待回答阻塞问题 1 个") || !tt.HasText("查看问题") {
		t.Fatalf("审阅页仍应常驻阻塞问题提示与入口；texts=%v", tt.Texts())
	}
	if !tt.HasText("审阅摘要（卡片）") {
		t.Fatalf("审阅页应显示 review 卡；texts=%v", tt.Texts())
	}
	for _, unwanted := range []string{"候选已登记，等待确认", "需人工复核候选", "已请求取消写者"} {
		if tt.HasText(unwanted) {
			t.Fatalf("审阅页不应显示非 review 卡 %q；texts=%v", unwanted, tt.Texts())
		}
	}

	clickTab("合并 1")
	if !tt.HasText("待回答阻塞问题 1 个") || !tt.HasText("查看问题") {
		t.Fatalf("合并页仍应常驻阻塞问题提示与入口；texts=%v", tt.Texts())
	}
	if !tt.HasText("待确认合并") || !tt.HasText("确认合并（需确认）") {
		t.Fatalf("合并页应显示 merge 卡及其既有确认入口；texts=%v", tt.Texts())
	}
	if tt.HasText("审阅摘要（卡片）") || tt.HasText("需人工复核候选") {
		t.Fatalf("合并页不应显示 review/approval 卡；texts=%v", tt.Texts())
	}

	clickTab("工作包 2")
	if !tt.HasText("待回答阻塞问题 1 个") || !tt.HasText("查看问题") {
		t.Fatalf("工作包页仍应常驻阻塞问题提示与入口；texts=%v", tt.Texts())
	}
	if !tt.HasText("需人工复核候选") || !tt.HasText("已请求取消写者") {
		t.Fatalf("工作包页应显示 approval/abandon 门禁卡；texts=%v", tt.Texts())
	}
	if tt.HasText("审阅摘要（卡片）") || tt.HasText("候选已登记，等待确认") {
		t.Fatalf("工作包页不应显示 review/merge 卡；texts=%v", tt.Texts())
	}

	clickTab("终验")
	if !tt.HasText("待回答阻塞问题 1 个") || !tt.HasText("查看问题") {
		t.Fatalf("终验空态仍应常驻阻塞问题提示与入口；texts=%v", tt.Texts())
	}
	if !tt.HasText("尚无终验结论") {
		t.Fatalf("无终验数据时终验页应显示设计化空态；texts=%v", tt.Texts())
	}
	for _, unwanted := range []string{"审阅摘要（卡片）", "候选已登记，等待确认", "需人工复核候选", "已请求取消写者"} {
		if tt.HasText(unwanted) {
			t.Fatalf("终验空态不得显示其它卡片 %q；texts=%v", unwanted, tt.Texts())
		}
	}
	// I-5：在非对话签通过常驻入口直接回到问题所在对话，不丢阻塞主操作。
	if err := tt.Click("查看问题"); err != nil {
		t.Fatalf("阻塞提示“查看问题”应可点击：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("需要澄清") || !tt.HasText("采用哪个方案？") {
		t.Fatalf("查看问题应回到对话页并显示问题卡；texts=%v", tt.Texts())
	}
	if tt.HasText("尚无终验结论") {
		t.Fatalf("查看问题后不应仍停留在终验空态；texts=%v", tt.Texts())
	}

	clickTab("对话")
	for _, want := range []string{"待确认合并", "审阅摘要（卡片）", "需人工复核候选", "已请求取消写者"} {
		if !tt.HasText(want) {
			t.Fatalf("切回对话页应恢复全部卡片 %q；texts=%v", want, tt.Texts())
		}
	}
	if len(fake.commandCopies()) != 0 {
		t.Fatalf("页面签切换只应本地过滤，不得发送任何命令：%+v", fake.commandCopies())
	}
}

// TestConsoleStageRealEnumsCurrentRunAndNeedsHuman 固化审核 I-1/I-2/I-3/I-4/I-7/M-1：
// 只用当前 run 卡片；真实审阅枚举（incomplete/need-human/unknown/未确认 pass）；needs-human/
// interrupted/cancelling/closed failed；合并仅 Published+MergeCommit 才完成，未证实/部分合并/需人工
// 不冒充正常完成；abandon 无包卡不冒充计划数据。
func TestConsoleStageRealEnumsCurrentRunAndNeedsHuman(t *testing.T) {
	reviewIncomplete := CardView{ID: "r-inc", Kind: CardKindReview, RunID: "run-2", PackageID: "pkg-b", Status: "incomplete",
		Review: &ReviewCardView{Verdict: "incomplete"}}
	run1Pass := CardView{ID: "r1-pass", Kind: CardKindReview, RunID: "run-1", PackageID: "pkg-old", Status: "pass",
		Review: &ReviewCardView{Verdict: "pass", ReviewPassed: true}}
	run1Merged := CardView{ID: "m1-done", Kind: CardKindMerge, RunID: "run-1", PackageID: "pkg-old", Status: "published",
		Merge: &MergeCardView{PackageID: "pkg-old", Published: true, MergeCommit: "old-commit"}}
	withRun := func(runID, status string, cards ...CardView) M3View {
		return M3View{ActiveSessionID: "s1", Frozen: true,
			Sessions: []SessionView{{ID: "s1", Frozen: true, Run: RunView{Present: true, RunID: runID, Status: status}}},
			Cards:    cards}
	}
	badge := func(items []consoleStageItem, label string) consoleStageItem {
		return consoleStageByLabel(t, items, label)
	}

	// I-1：当前 run=run-2（running）；历史 run-1 的 pass/merged 卡不得让阶段条显示通过/已合并。
	items := m3ConsoleStageItems(withRun("run-2", "running", run1Pass, run1Merged))
	if got := badge(items, "执行/审阅"); got.State != consoleStageActive || got.Detail != "执行中" {
		t.Fatalf("历史 run 的 pass review 不得影响当前 run：%+v", got)
	}
	if got := badge(items, "合并"); got.State != consoleStageWait || got.Detail != "未提供" {
		t.Fatalf("历史 run 的已合并卡不得影响当前 run：%+v", got)
	}
	if got := badge(items, "计划"); got.State != consoleStageWait || got.Detail != "未提供" {
		t.Fatalf("历史 run 的旧包不得计入当前可见工作包：%+v", got)
	}
	if got := badge(m3ConsoleStageItems(withRun("run-2", "running", run1Pass, run1Merged, reviewIncomplete)), "执行/审阅"); got.State != consoleStageWarning || got.Detail != "审阅未收齐 · 1 项" {
		t.Fatalf("当前 run 的 incomplete 应为未收齐警示：%+v", got)
	}

	// I-2：真实枚举映射。pass 仅 ReviewPassed=true 才算通过；incomplete/need-human/unknown 不得“审阅中”。
	realEnum := []struct {
		name       string
		card       CardView
		wantState  consoleStageState
		wantDetail string
	}{
		{"incomplete", reviewIncomplete, consoleStageWarning, "审阅未收齐 · 1 项"},
		{"need-human", CardView{ID: "r-nh", Kind: CardKindReview, RunID: "run-2", Status: "need-human", Review: &ReviewCardView{Verdict: "incomplete"}}, consoleStageWarning, "需人工 · 1 项"},
		{"unknown", CardView{ID: "r-unk", Kind: CardKindReview, RunID: "run-2", Status: "unknown", Review: &ReviewCardView{Verdict: "unknown"}}, consoleStageWait, "审阅状态未知 · 1 项"},
		{"pass-without-confirm", CardView{ID: "r-raw-pass", Kind: CardKindReview, RunID: "run-2", Status: "pass", Review: &ReviewCardView{Verdict: "pass", ReviewPassed: false}}, consoleStageWarning, "审阅待确认 · 1 项"},
		{"pass-confirmed", CardView{ID: "r-pass", Kind: CardKindReview, RunID: "run-2", Status: "pass", Review: &ReviewCardView{Verdict: "pass", ReviewPassed: true}}, consoleStageDone, "1 项审阅通过"},
	}
	for _, tc := range realEnum {
		got := badge(m3ConsoleStageItems(withRun("run-2", "running", tc.card)), "执行/审阅")
		if got.State != tc.wantState || got.Detail != tc.wantDetail {
			t.Fatalf("%s: got %+v want state=%v detail=%q", tc.name, got, tc.wantState, tc.wantDetail)
		}
	}
	// 即使 run 已完成，incomplete 仍不得显示活动“审阅中”。
	nhMerge := CardView{ID: "m-nh", Kind: CardKindMerge, RunID: "run-3", PackageID: "pkg-b", Status: "needs-human",
		Merge: &MergeCardView{PackageID: "pkg-b", Pending: true, WorkMode: "manual"}}
	nhItems := m3ConsoleStageItems(withRun("run-3", "needs-human", nhMerge))
	if got := badge(nhItems, "执行/审阅"); got.State != consoleStageWarning || got.Detail != "需人工处理" {
		t.Fatalf("needs-human 且无 review 卡应显示需人工处理：%+v", got)
	}
	if got := badge(nhItems, "合并"); got.State != consoleStageWarning || got.Detail != "合并需人工 · 1 项" {
		t.Fatalf("needs-human merge 不得显示普通待确认：%+v", got)
	}
	if got := badge(nhItems, "完成"); got.State != consoleStageWarning || got.Detail != "需人工处理" {
		t.Fatalf("needs-human run 完成阶段应警示需人工：%+v", got)
	}
	for _, tc := range []struct{ status, wantDetail string }{
		{"interrupted", "上次运行中断（停止未证实）"},
		{"cancelling", "取消中 · 停止未证实"},
	} {
		got := badge(m3ConsoleStageItems(withRun("run-4", tc.status)), "执行/审阅")
		gotDone := badge(m3ConsoleStageItems(withRun("run-4", tc.status)), "完成")
		if got.State != consoleStageWarning || got.Detail != tc.wantDetail || gotDone.State != consoleStageWarning || gotDone.Detail != tc.wantDetail {
			t.Fatalf("%s 应显式警示：exec=%+v done=%+v", tc.status, got, gotDone)
		}
	}
	closedFailed := withRun("run-5", "failed")
	closedFailed.Sessions[0].Closed = true
	if got := badge(m3ConsoleStageItems(closedFailed), "完成"); got.State != consoleStageWarning || got.Detail != "已关闭 · 上次运行失败" {
		t.Fatalf("已关闭但上次运行失败不得显示绿色完成：%+v", got)
	}

	// I-4：Published 无 MergeCommit 不是已合并；merged+pending 同时展示而非只报 done。
	publishedOnly := CardView{ID: "m-pub", Kind: CardKindMerge, RunID: "run-6", PackageID: "pkg-b", Status: "published",
		Merge: &MergeCardView{PackageID: "pkg-b", Published: true, MergeCommit: ""}}
	if got := badge(m3ConsoleStageItems(withRun("run-6", "completed", publishedOnly)), "合并"); got.State != consoleStageWarning || got.Detail != "1 项已发布 · 合并未证实" {
		t.Fatalf("Published 无 commit 不得报已合并：%+v", got)
	}
	partial := CardView{ID: "m-pending", Kind: CardKindMerge, RunID: "run-6", PackageID: "pkg-c", Status: "awaiting-acceptance",
		Merge: &MergeCardView{PackageID: "pkg-c", Pending: true, ManualOnly: true}}
	mergedNow := CardView{ID: "m-merged-now", Kind: CardKindMerge, RunID: "run-6", PackageID: "pkg-a", Status: "published",
		Merge: &MergeCardView{PackageID: "pkg-a", Published: true, MergeCommit: "commit-now"}}
	if got := badge(m3ConsoleStageItems(withRun("run-6", "completed", mergedNow, partial)), "合并"); got.State != consoleStageActive || got.Detail != "已合并 1 · 待确认 1" {
		t.Fatalf("部分合并且有待确认时应同时展示：%+v", got)
	}
	mergedSecond := CardView{ID: "m-merged-second", Kind: CardKindMerge, RunID: "run-6", PackageID: "pkg-d", Status: "published",
		Merge: &MergeCardView{PackageID: "pkg-d", Published: true, MergeCommit: "commit-d"}}
	if got := badge(m3ConsoleStageItems(withRun("run-6", "completed", mergedNow, mergedSecond)), "合并"); got.State != consoleStageDone || got.Detail != "2 项已合并" {
		t.Fatalf("多个包全部已合并应为 done「2 项已合并」：%+v", got)
	}
	unregistered := CardView{ID: "m-legacy", Kind: CardKindMerge, RunID: "run-6", PackageID: "pkg-e", Status: "passed",
		Merge: &MergeCardView{PackageID: "pkg-e", Published: false, Pending: false}}
	if got := badge(m3ConsoleStageItems(withRun("run-6", "completed", unregistered)), "合并"); got.State != consoleStageWarning || got.Detail != "1 项待登记 · 不可确认" {
		t.Fatalf("不可识别的 merge 桶不得静默未提供：%+v", got)
	}
	if got := badge(m3ConsoleStageItems(withRun("run-6", "completed", mergedNow, unregistered)), "合并"); got.State != consoleStageWarning || got.Detail != "已合并 1 · 待登记 1" {
		t.Fatalf("已合并+待登记混合应 warning 并同时展示：%+v", got)
	}

	// I-7：只有无 PackageID 的 abandon 等待停止卡时，计划阶段不得声称已产出工作包。
	abandonOnly := CardView{ID: "ab-1", Kind: CardKindAbandon, RunID: "run-7", Status: "cancelling",
		Abandon: &AbandonCardView{StepID: "step-w", StepStatus: "cancelling", StopProven: false}}
	if got := badge(m3ConsoleStageItems(withRun("run-7", "cancelling", abandonOnly)), "计划"); got.State != consoleStageWait || got.Detail != "未提供" {
		t.Fatalf("无包 abandon 卡不得冒充计划数据：%+v", got)
	}
}
