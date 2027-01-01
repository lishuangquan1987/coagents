package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

func consoleItemsView(overall string, acs []string, items ...VerdictItemView) M3View {
	return M3View{
		FinalVerdictRequested: true,
		FinalVerdictOverall:   overall,
		FinalVerdictACs:       acs,
		FinalVerdictItems:     items,
	}
}

// TestConsoleVerdictItemsConsistency 固化逐条 AC 明细与权威总体结论/AC 名单/证据的一致性判定：
// 只有数量、集合、证据和 pass/fail 语义全部吻合才允许展示明细；任一缺失、重复、越界、矛盾或异常
// 状态都必须 fail-closed 返回 false（UI 只显示异常警示）。
func TestConsoleVerdictItemsConsistency(t *testing.T) {
	pass1 := VerdictItemView{AC: "AC-1", Pass: true, Evidence: "ev1"}
	pass2 := VerdictItemView{AC: "AC-2", Pass: true, Evidence: "ev2"}
	fail1 := VerdictItemView{AC: "AC-1", Pass: false, Evidence: "missing"}
	fail2 := VerdictItemView{AC: "AC-2", Pass: false, Evidence: "missing"}
	cases := []struct {
		name string
		v    M3View
		want bool
	}{
		{"pass all pass", consoleItemsView("pass", []string{"AC-1", "AC-2"}, pass1, pass2), true},
		{"pass trimmed ac/evidence still match", consoleItemsView("pass", []string{" AC-1 ", "AC-2"}, VerdictItemView{AC: " AC-1 ", Pass: true, Evidence: "  ev1  "}, pass2), true},
		{"fail mixed pass/fail", consoleItemsView("fail", []string{"AC-1", "AC-2"}, pass1, fail2), true},
		{"fail all fail", consoleItemsView("fail", []string{"AC-1", "AC-2"}, fail1, fail2), true},
		{"pass but one item fail", consoleItemsView("pass", []string{"AC-1", "AC-2"}, pass1, VerdictItemView{AC: "AC-2", Pass: false, Evidence: "ev2"}), false},
		{"fail but all items pass", consoleItemsView("fail", []string{"AC-1", "AC-2"}, pass1, pass2), false},
		{"missing one item", consoleItemsView("pass", []string{"AC-1", "AC-2"}, pass1), false},
		{"extra item beyond ac list", consoleItemsView("pass", []string{"AC-1", "AC-2"}, pass1, pass2, VerdictItemView{AC: "AC-3", Pass: true, Evidence: "ev3"}), false},
		{"duplicate item ac", consoleItemsView("pass", []string{"AC-1", "AC-2"}, pass1, VerdictItemView{AC: "AC-1", Pass: true, Evidence: "ev1-again"}), false},
		{"unknown ac", consoleItemsView("pass", []string{"AC-1", "AC-2"}, pass1, VerdictItemView{AC: "AC-X", Pass: true, Evidence: "evx"}), false},
		{"empty item ac", consoleItemsView("pass", []string{"AC-1", "AC-2"}, pass1, VerdictItemView{AC: "  ", Pass: true, Evidence: "ev2"}), false},
		{"duplicate ac in list", consoleItemsView("pass", []string{"AC-1", "AC-1"}, pass1, VerdictItemView{AC: "AC-1", Pass: true, Evidence: "ev1-again"}), false},
		{"empty evidence", consoleItemsView("pass", []string{"AC-1", "AC-2"}, pass1, VerdictItemView{AC: "AC-2", Pass: true, Evidence: "   "}), false},
		{"empty ac list", consoleItemsView("pass", nil, pass1), false},
		{"unknown overall", consoleItemsView("weird", []string{"AC-1"}, VerdictItemView{AC: "AC-1", Pass: true, Evidence: "ev"}), false},
		{"overall pass without requested", func() M3View {
			v := consoleItemsView("pass", []string{"AC-1"}, VerdictItemView{AC: "AC-1", Pass: true, Evidence: "ev"})
			v.FinalVerdictRequested = false
			return v
		}(), false},
		{"items without overall", func() M3View {
			v := consoleItemsView("", []string{"AC-1"}, VerdictItemView{AC: "AC-1", Pass: true, Evidence: "ev"})
			v.FinalVerdictOverall = ""
			return v
		}(), false},
		{"nil items", consoleItemsView("pass", []string{"AC-1"}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := m3ConsoleVerdictItemsConsistent(tc.v); got != tc.want {
				t.Fatalf("m3ConsoleVerdictItemsConsistent = %v, want %v (view=%+v)", got, tc.want, tc.v)
			}
		})
	}
}

// TestConsoleVerdictItemsOnlyDataIsAnomalous：只有逐条明细却无权威总体结论/请求状态时，M3 必须把它当作
// 真实存在但不一致的终验数据（进入终验页、状态异常），而不是空态或“待终验”；明细卡只显示异常警示。
func TestConsoleVerdictItemsOnlyDataIsAnomalous(t *testing.T) {
	v := M3View{FinalVerdictItems: []VerdictItemView{{AC: "AC-1", Pass: true, Evidence: "无来源的通过证据"}}}
	if !m3ConsoleVerdictFieldPresent(v) || !m3ConsoleHasVerdictData(v) {
		t.Fatalf("只有 items 的数据必须被识别为终验数据，而不是空态: %+v", v)
	}
	if overall, anomalous := m3ConsoleVerdictClassification(v); overall != "" || !anomalous {
		t.Fatalf("只有 items 无总体结论必须判为 anomalous: overall=%q anomalous=%v", overall, anomalous)
	}
	if detail, state := m3ConsoleVerdictStage(v); detail != "状态异常" || state != consoleStageWarning {
		t.Fatalf("只有 items 时阶段应为状态异常/warning，实际 %q/%v（不得待终验）", detail, state)
	}
	if tag, _ := m3ConsoleVerdictTag(v); tag != "状态异常" {
		t.Fatalf("只有 items 时标签应为状态异常，实际 %q（不得通过/待终验）", tag)
	}

	eng := &m3StubEngine{proj: p7UIProjection(true)}
	eng.proj.Sessions[0].Run = &RunProjection{
		RunID: "run-items-only", Status: "completed", FinalVerdictRequested: false,
		FinalVerdictItems: []VerdictItemView{{AC: "AC-1", Pass: true, Evidence: "无来源的通过证据"}},
	}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1584)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	if err := tt.Click("终验"); err != nil {
		t.Fatalf("点击终验页签失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	for _, want := range []string{"终验与验收", "状态异常", "总体结论：状态异常", "逐条 AC 验收"} {
		if !tt.HasText(want) {
			t.Fatalf("只有 items 的异常页缺少 %q；texts=%v", want, tt.Texts())
		}
	}
	if tt.HasText("尚无终验结论") || tt.HasText("待终验") || tt.HasText("总体结论：通过") {
		t.Fatalf("只有 items 时不得显示空态/待终验/通过；texts=%v", tt.Texts())
	}
	consoleDetailRevealDown(t, tt, "逐条 AC 验收", 1584)
	warn := "逐条 AC 结果：状态异常（明细与总体结论/AC 名单/证据不一致，未展示逐条判定）"
	if !tt.HasText(warn) {
		t.Fatalf("只有 items 的异常页缺少异常警示；texts=%v", tt.Texts())
	}
	consoleVerdictVisible(t, tt, warn)
	if tt.HasText("证据：无来源的通过证据") {
		t.Fatalf("只有 items 且无权威总体结论时不得展示明细证据；texts=%v", tt.Texts())
	}
	if len(eng.commands()) != 0 {
		t.Fatalf("异常终验页展示不得发送 Engine 命令：%+v", eng.commands())
	}
}

// TestConsoleVerdictControllerViewCopiesAndClearsItems：M3Controller.View 深拷贝逐条判定/证据，
// 投影后续修改不污染视图；无活动 run 时归零，不沿用旧 items。
func TestConsoleVerdictControllerViewCopiesAndClearsItems(t *testing.T) {
	p := consoleVerdictProjection("fail", "digest-items", "")
	rp := p.Sessions[0].Run
	rp.FinalVerdictACs = []string{"AC-1", "AC-2"}
	rp.FinalVerdictItems = []VerdictItemView{
		{AC: "AC-1", Pass: true, Evidence: "ev-1"},
		{AC: "AC-2", Pass: false, Evidence: "ev-2"},
	}
	eng := &m3StubEngine{proj: p}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1584)
	v := c.View()
	if len(v.FinalVerdictItems) != 2 || v.FinalVerdictItems[0].AC != "AC-1" || !v.FinalVerdictItems[0].Pass ||
		v.FinalVerdictItems[0].Evidence != "ev-1" || v.FinalVerdictItems[1].AC != "AC-2" ||
		v.FinalVerdictItems[1].Pass || v.FinalVerdictItems[1].Evidence != "ev-2" {
		t.Fatalf("M3View 应复制活动 RunProjection 的逐条判定/证据: %+v", v.FinalVerdictItems)
	}
	// 修改投影切片内的元素（不只是重排切片）也不得污染已取出的 M3View。
	rp.FinalVerdictItems[0].AC = "MUTATED"
	rp.FinalVerdictItems[0].Pass = false
	rp.FinalVerdictItems[0].Evidence = "MUTATED"
	if v.FinalVerdictItems[0].AC != "AC-1" || !v.FinalVerdictItems[0].Pass || v.FinalVerdictItems[0].Evidence != "ev-1" {
		t.Fatalf("M3View 逐条判定/证据必须是独立深拷贝，不能与投影共享: %+v", v.FinalVerdictItems)
	}
	eng.proj.Sessions[0].Run = nil
	v2 := c.View()
	if len(v2.FinalVerdictItems) != 0 {
		t.Fatalf("无活动 run 时逐条判定/证据必须归零，不沿用旧 run: %+v", v2.FinalVerdictItems)
	}
}

// TestConsoleVerdictChatSignatureTracksItems：逐条判定的 AC/通过标记/证据原文任一变化都必须改变
// 聊天面板签名（停在终验页时周期 rev 才会重绘）；相同数据副本签名稳定。
func TestConsoleVerdictChatSignatureTracksItems(t *testing.T) {
	base := M3View{
		Width: 1584, Running: false,
		FinalVerdictRequested: true, FinalVerdictOverall: "fail",
		FinalVerdictACs: []string{"AC-1", "AC-2"},
		FinalVerdictItems: []VerdictItemView{
			{AC: "AC-1", Pass: true, Evidence: "ev-1"},
			{AC: "AC-2", Pass: false, Evidence: "ev-2"},
		},
	}
	baseSig := m3ChatPanelSignature(base)
	same := base
	same.FinalVerdictItems = []VerdictItemView{
		{AC: "AC-1", Pass: true, Evidence: "ev-1"},
		{AC: "AC-2", Pass: false, Evidence: "ev-2"},
	}
	if got := m3ChatPanelSignature(same); got != baseSig {
		t.Fatalf("相同逐条判定/证据数据应产生相同签名: base=%q same=%q", baseSig, got)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*M3View)
	}{
		{"evidence", func(v *M3View) { v.FinalVerdictItems[1].Evidence = "ev-2-changed" }},
		{"ac", func(v *M3View) { v.FinalVerdictItems[1].AC = "AC-3" }},
		{"pass", func(v *M3View) { v.FinalVerdictItems[1].Pass = true }},
		{"item added", func(v *M3View) {
			v.FinalVerdictItems = append(v.FinalVerdictItems, VerdictItemView{AC: "AC-3", Pass: true, Evidence: "ev-3"})
		}},
		{"items cleared", func(v *M3View) { v.FinalVerdictItems = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := base
			changed.FinalVerdictItems = append([]VerdictItemView(nil), base.FinalVerdictItems...)
			tc.mutate(&changed)
			if m3ChatPanelSignature(changed) == baseSig {
				t.Fatalf("%s 变化必须改变 m3ChatPanelSignature", tc.name)
			}
		})
	}
}

// TestConsoleVerdictItemsAbsentKeepsC4Layout：合法 pass 但无逐条 items（C4/旧数据）时，终验页保持
// C4 外观：不出现「逐条 AC 验收」卡/明细/证据，也不伪造任何逐条结果。
func TestConsoleVerdictItemsAbsentKeepsC4Layout(t *testing.T) {
	eng := &m3StubEngine{proj: consoleVerdictProjection("pass", "digest-c4", "")}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1584)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	if err := tt.Click("终验"); err != nil {
		t.Fatalf("点击终验页签失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	for _, want := range []string{"终验与验收", "总体结论：通过（7 条 AC 全部通过）", "AC：AC-1、AC-2、AC-3、AC-4、AC-5、AC-6、AC-7"} {
		if !tt.HasText(want) {
			t.Fatalf("无 items 的 C4 终验页缺少 %q；texts=%v", want, tt.Texts())
		}
		consoleVerdictVisible(t, tt, want)
	}
	for _, unwanted := range []string{"逐条 AC 验收", "逐条 AC 结果", "证据："} {
		if tt.HasText(unwanted) {
			t.Fatalf("无 items 时不得显示 %q（保持 C4 外观）；texts=%v", unwanted, tt.Texts())
		}
	}
	if len(eng.commands()) != 0 {
		t.Fatalf("终验页展示不得发送 Engine 命令：%+v", eng.commands())
	}
}

// consoleItemsVisibleExact 返回可访问名称精确等于 name 且裁剪后真实可见的元素；用于证明
// 逐条 AC/通过/未通过标签（ant.Tag/Text）本身可见，而不只是主卡摘要里出现相同文字。
func consoleItemsVisibleExact(tt *myui.Tester, name string) []myui.AccessInfo {
	var out []myui.AccessInfo
	for _, a := range tt.AccessAll() {
		if a.Name == name && a.Bounds.W > 0 && a.Bounds.H > 0 {
			out = append(out, a)
		}
	}
	return out
}

// consoleItemsTagAboveEvidence 证明某个“通过/未通过”标签真实可见且位于对应证据段落上方（同一条目列内），
// 防止把主卡总体标签误当成逐条标签。gap 允许标签底边到证据顶边的行距。
func consoleItemsTagAboveEvidence(t *testing.T, tt *myui.Tester, tag, evidence string) {
	t.Helper()
	ev := consoleDetailAccess(t, tt, "证据："+evidence)
	if ev.Bounds.W <= 0 || ev.Bounds.H <= 0 {
		t.Fatalf("证据 %q 未真实可见（bounds=%+v）", evidence, ev.Bounds)
	}
	for _, tagInfo := range consoleItemsVisibleExact(tt, tag) {
		if tagInfo.Bounds.Y+tagInfo.Bounds.H <= ev.Bounds.Y+1 && ev.Bounds.Y-(tagInfo.Bounds.Y+tagInfo.Bounds.H) <= 16 {
			return
		}
	}
	t.Fatalf("条目证据 %q 上方 16px 内缺少可见的「%s」标签；texts=%v", evidence, tag, tt.Texts())
}

// TestConsoleVerdictItemsTabShowsPassPerACResults：1584×1067 Tester 下切到终验页，合法 pass 且 items
// 完整一致时，主卡保持 C4 结构，下方新增独立「逐条 AC 验收」卡：3 条 AC 标签、通过标签、证据原文逐条
// 真实可见（裁剪 Bounds），与对应 AC 一行；全程零 Engine 命令。
func TestConsoleVerdictItemsTabShowsPassPerACResults(t *testing.T) {
	p := consoleVerdictProjection("pass", "digest-items-pass", "")
	rp := p.Sessions[0].Run
	rp.FinalVerdictACs = []string{"AC-1", "AC-2", "AC-3"}
	evidence := []string{"go test ./... 全部通过", "模块 B 与需求逐项比对通过", "README 已更新并核对"}
	rp.FinalVerdictItems = []VerdictItemView{
		{AC: "AC-1", Pass: true, Evidence: evidence[0]},
		{AC: "AC-2", Pass: true, Evidence: evidence[1]},
		{AC: "AC-3", Pass: true, Evidence: evidence[2]},
	}
	eng := &m3StubEngine{proj: p}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1584)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	if err := tt.Click("终验"); err != nil {
		t.Fatalf("点击终验页签失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	for _, want := range []string{"终验与验收", "总体结论：通过（3 条 AC 全部通过）", "逐条 AC 验收"} {
		if !tt.HasText(want) {
			t.Fatalf("pass 逐条明细页缺少 %q；texts=%v", want, tt.Texts())
		}
	}
	consoleVerdictVisible(t, tt, "终验与验收")
	consoleVerdictVisible(t, tt, "总体结论：通过（3 条 AC 全部通过）")
	consoleDetailRevealDown(t, tt, "逐条 AC 验收", 1584)
	consoleVerdictVisible(t, tt, "逐条 AC 验收")
	header := "逐条 AC 结果：共 3 条（判定与证据原文来自权威 verdict.json）"
	if !tt.HasText(header) {
		t.Fatalf("逐条 AC 卡缺少条数/来源说明 %q；texts=%v", header, tt.Texts())
	}
	consoleVerdictVisible(t, tt, header)
	for i, ev := range evidence {
		ac := "AC-" + string(rune('1'+i))
		if len(consoleItemsVisibleExact(tt, ac)) == 0 {
			t.Fatalf("逐条 AC 标签 %q 未真实可见；texts=%v", ac, tt.Texts())
		}
		consoleItemsTagAboveEvidence(t, tt, "通过", ev)
	}
	if tt.HasText("未通过") || tt.HasText("状态异常") {
		t.Fatalf("合法 pass 明细不得显示未通过/状态异常；texts=%v", tt.Texts())
	}
	if len(eng.commands()) != 0 {
		t.Fatalf("逐条 AC 展示不得发送 Engine 命令：%+v", eng.commands())
	}
}

// TestConsoleVerdictItemsTabShowsFailMixedResults：合法 fail（AC-1/AC-3 通过、AC-2 未通过）时，
// 逐条卡同时真实展示通过与未通过标签及证据原文；总体未通过与逐条失败一致，不冒充全部通过。
func TestConsoleVerdictItemsTabShowsFailMixedResults(t *testing.T) {
	p := consoleVerdictProjection("fail", "digest-items-fail", "verdict.json overall=fail")
	rp := p.Sessions[0].Run
	rp.MainMergeStatus = "needs-human"
	rp.MainMergeSHA = ""
	rp.MainMergeReason = "main worktree dirty"
	rp.FinalVerdictACs = []string{"AC-1", "AC-2", "AC-3"}
	ev1, ev2, ev3 := "go test ./... 全部用例通过", "缺少模块 B 的实现，未满足", "README 已更新并核对"
	rp.FinalVerdictItems = []VerdictItemView{
		{AC: "AC-1", Pass: true, Evidence: ev1},
		{AC: "AC-2", Pass: false, Evidence: ev2},
		{AC: "AC-3", Pass: true, Evidence: ev3},
	}
	eng := &m3StubEngine{proj: p}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1584)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	if err := tt.Click("终验"); err != nil {
		t.Fatalf("点击终验页签失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	for _, want := range []string{"未通过", "总体结论：未通过", "逐条 AC 验收"} {
		if !tt.HasText(want) {
			t.Fatalf("fail 逐条明细页缺少 %q；texts=%v", want, tt.Texts())
		}
	}
	consoleDetailRevealDown(t, tt, "逐条 AC 验收", 1584)
	consoleVerdictVisible(t, tt, "逐条 AC 验收")
	for i, ev := range []string{ev1, ev2, ev3} {
		ac := "AC-" + string(rune('1'+i))
		if len(consoleItemsVisibleExact(tt, ac)) == 0 {
			t.Fatalf("逐条 AC 标签 %q 未真实可见；texts=%v", ac, tt.Texts())
		}
		wantTag := "通过"
		if i == 1 {
			wantTag = "未通过"
		}
		consoleItemsTagAboveEvidence(t, tt, wantTag, ev)
	}
	if tt.HasText("总体结论：通过") || tt.HasText("全部通过") || tt.HasText("状态异常") {
		t.Fatalf("fail 逐条明细不得显示总体通过/全部通过/状态异常；texts=%v", tt.Texts())
	}
	if len(eng.commands()) != 0 {
		t.Fatalf("逐条 AC 展示不得发送 Engine 命令：%+v", eng.commands())
	}
}

// TestConsoleVerdictItemsMismatchFailClosed：Overall=pass 但 items 含未通过条目（矛盾数据）时，
// 主卡仍如实反映权威 Overall，但逐条卡只显示异常警示，不展示任何逐条通过/未通过标签或证据原文，
// 避免把矛盾明细展示成可信通过；零 Engine 命令。
func TestConsoleVerdictItemsMismatchFailClosed(t *testing.T) {
	cases := []struct {
		name    string
		overall string
		edit    func(rp *RunProjection)
	}{
		{"pass overall but one item fails", "pass", func(rp *RunProjection) {
			rp.FinalVerdictACs = []string{"AC-1", "AC-2", "AC-3"}
			rp.FinalVerdictItems = []VerdictItemView{
				{AC: "AC-1", Pass: true, Evidence: "可信证据一"},
				{AC: "AC-2", Pass: false, Evidence: "矛盾证据二：未通过却总体 pass"},
				{AC: "AC-3", Pass: true, Evidence: "可信证据三"},
			}
		}},
		{"pass overall but item missing", "pass", func(rp *RunProjection) {
			rp.FinalVerdictACs = []string{"AC-1", "AC-2"}
			rp.FinalVerdictItems = []VerdictItemView{{AC: "AC-1", Pass: true, Evidence: "仅一条证据"}}
		}},
		{"fail overall but all items pass", "fail", func(rp *RunProjection) {
			rp.FinalVerdictACs = []string{"AC-1", "AC-2"}
			rp.FinalVerdictItems = []VerdictItemView{
				{AC: "AC-1", Pass: true, Evidence: "全通过证据一"},
				{AC: "AC-2", Pass: true, Evidence: "全通过证据二"},
			}
		}},
	}
	warn := "逐条 AC 结果：状态异常（明细与总体结论/AC 名单/证据不一致，未展示逐条判定）"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := consoleVerdictProjection(tc.overall, "digest-mismatch", "")
			tc.edit(p.Sessions[0].Run)
			eng := &m3StubEngine{proj: p}
			c := NewM3Controller(eng)
			c.SetWindowWidth(1584)
			tt := myui.NewTester(func() {
				applyConsoleTheme()
				renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
			}, 1584, 1067)
			defer tt.Close()
			tt.Frame()
			if err := tt.Click("终验"); err != nil {
				t.Fatalf("点击终验页签失败：%v；texts=%v", err, tt.Texts())
			}
			tt.Frame()
			if !tt.HasText(warn) || !tt.HasText("逐条 AC 验收") {
				t.Fatalf("矛盾明细必须显示逐条卡与异常警示；texts=%v", tt.Texts())
			}
			consoleDetailRevealDown(t, tt, "逐条 AC 验收", 1584)
			consoleVerdictVisible(t, tt, warn)
			// 主卡保持 C4 的权威总体结论，不被逐条矛盾数据改写。
			if official := "总体结论：通过（2 条 AC 全部通过）"; strings.HasPrefix(tc.name, "pass overall but item missing") && !tt.HasText(official) {
				t.Fatalf("主卡应保持真实总体结论 %q；texts=%v", official, tt.Texts())
			}
			for _, forbidden := range []string{"证据：", "证据原文来自", "矛盾证据二", "仅一条证据", "全通过证据一"} {
				if tt.HasText(forbidden) {
					t.Fatalf("矛盾明细不得展示证据/逐条正文 %q；texts=%v", forbidden, tt.Texts())
				}
			}
			// 逐条卡被替换为警示后不得出现任何逐条标签：整页可见的精确标签只可能来自固定主卡/阶段条
			// （pass 时主卡“通过”1 个；fail 时阶段条“未通过”+主卡“未通过”共 2 个；均不含逐条标签）。
			if tc.overall == "pass" {
				if n := len(consoleItemsVisibleExact(tt, "未通过")); n != 0 {
					t.Fatalf("整体 pass 的矛盾明细不得出现任何可见未通过标签，实际 %d", n)
				}
				// 主卡本身有一个“通过”标签；逐条卡被替换为警示后不应再有额外通过标签。
				if n := len(consoleItemsVisibleExact(tt, "通过")); n != 1 {
					t.Fatalf("整体 pass 的矛盾明细只应有主卡 1 个通过标签，实际 %d（逐条标签不得展示）", n)
				}
			} else {
				if n := len(consoleItemsVisibleExact(tt, "未通过")); n != 2 {
					t.Fatalf("整体 fail 的矛盾明细只应有阶段条+主卡 2 个未通过标签，实际 %d（逐条标签不得展示）", n)
				}
				if n := len(consoleItemsVisibleExact(tt, "通过")); n != 0 {
					t.Fatalf("整体 fail 的矛盾明细不得出现任何逐条通过标签，实际 %d", n)
				}
			}
			if len(eng.commands()) != 0 {
				t.Fatalf("异常明细展示不得发送 Engine 命令：%+v", eng.commands())
			}
		})
	}
}

// TestConsoleVerdictItemsLongEvidenceWrapsAndInnerScrolls：超长无空格证据不截断原文、不横向溢出，
// 在卡片内限高滚动区换行显示；在滚动区上滚轮后内容确实向上移动（内部滚动生效），且不误滚主页面。
func TestConsoleVerdictItemsLongEvidenceWrapsAndInnerScrolls(t *testing.T) {
	// 约 4300+ 字符无空格证据：12px 换行后高度应明显超过 320 限高，从而真正触发内层滚动。
	long := "无空格长证据" + strings.Repeat("abcdefghijklmnopqrstuvwxyz0123456789", 120)
	p := consoleVerdictProjection("pass", "digest-long", "")
	rp := p.Sessions[0].Run
	rp.FinalVerdictACs = []string{"AC-1"}
	rp.FinalVerdictItems = []VerdictItemView{{AC: "AC-1", Pass: true, Evidence: long}}
	eng := &m3StubEngine{proj: p}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1584)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	if err := tt.Click("终验"); err != nil {
		t.Fatalf("点击终验页签失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	consoleDetailRevealDown(t, tt, "逐条 AC 验收", 1584)
	header := "逐条 AC 结果：共 1 条（判定与证据原文来自权威 verdict.json）"
	// 继续滚主页面（滚轮点选在卡片上方的主滚动区），直到卡片内滚动区/证据进入视口。
	evName := "证据：" + long
	var ev myui.AccessInfo
	for i := 0; i < 12; i++ {
		ev = consoleDetailAccess(t, tt, evName)
		if ev.Bounds.W > 0 && ev.Bounds.H > 0 {
			break
		}
		tt.Scroll(myui.Point{X: 1404, Y: 150}, 0, 160)
		tt.Frame()
	}
	if ev.Bounds.W <= 0 || ev.Bounds.H <= 0 {
		t.Fatalf("长证据在卡内滚动区不可见（clipped=%+v unclipped=%+v）", ev.Bounds, ev.UnclippedBounds)
	}
	// 超长无空格文本必须 BreakAll 换行且不横向溢出窗口（1584 宽）。仅断言布局矩形，不打印证据原文。
	if ev.UnclippedBounds.W <= 0 || ev.UnclippedBounds.X < 0 || ev.UnclippedBounds.X+ev.UnclippedBounds.W > 1584.5 {
		t.Fatalf("长证据横向溢出窗口: unclipped=%+v", ev.UnclippedBounds)
	}
	if ev.UnclippedBounds.H <= 320 {
		t.Fatalf("测试前提不成立：长证据应超过内层滚动区 320 限高，实际 UnclippedBounds.H=%v", ev.UnclippedBounds.H)
	}
	if ev.Bounds.H > 320.5 {
		t.Fatalf("长证据可见高度应被内层滚动区限制在 320 内，实际 clipped=%+v", ev.Bounds)
	}
	hdrBefore := consoleDetailAccess(t, tt, header).Bounds
	beforeY := ev.UnclippedBounds.Y
	// 在证据当前可见区域中心滚动：应命中内层 ScrollView（内容上移），外层主页面不动。
	tt.Scroll(myui.Point{X: ev.Bounds.X + ev.Bounds.W/2, Y: ev.Bounds.Y + ev.Bounds.H/2}, 0, 180)
	tt.Frame()
	evAfter := consoleDetailAccess(t, tt, evName)
	hdrAfter := consoleDetailAccess(t, tt, header).Bounds
	if !(evAfter.UnclippedBounds.Y < beforeY-1) {
		t.Fatalf("卡内滚动区滚轮后长证据未向上移动：beforeY=%v afterY=%v", beforeY, evAfter.UnclippedBounds.Y)
	}
	if hdrAfter.Y < hdrBefore.Y-0.5 || hdrAfter.Y > hdrBefore.Y+0.5 {
		t.Fatalf("在内层滚动区滚动不应移动外层主页面卡片标题：beforeY=%v afterY=%v", hdrBefore.Y, hdrAfter.Y)
	}
	if len(eng.commands()) != 0 {
		t.Fatalf("长证据展示/滚动不得发送 Engine 命令：%+v", eng.commands())
	}
}
