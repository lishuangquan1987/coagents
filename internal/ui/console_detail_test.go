package ui

import (
	"fmt"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// newM3DetailRenderController 构造可渲染的详情夹具：真实控制器状态（OpenMember 路由/标题）+ 受控 provider items。
// 与 Round113 人工截图探针同一夹具；不依赖真实模型/产品门。
func newM3DetailRenderController(w int, items []DetailItemView) (*m3DetailEngine, *M3Controller) {
	eng := &m3DetailEngine{
		m3StubEngine: &m3StubEngine{proj: p7UIProjection(true)},
		live: DetailLiveState{
			RunID: "run-1", MemberID: "analyst.a1", StepID: "run-1:analyst.a1:step-2", Status: "completed",
		},
		claims: DetailClaims{AllowRetry: true, AllowRework: false},
		items:  items,
	}
	c := NewM3Controller(eng)
	c.SetWindowWidth(w)
	c.OpenMember("analyst.a1")
	return eng, c
}

// consoleDetailAccess 按可访问名称找详情元素（精确匹配优先，其次包含匹配），返回带裁剪 Bounds 的可访问信息；
// 不把未裁剪的 Find 布局矩形当作“可见”。
func consoleDetailAccess(t *testing.T, tt *myui.Tester, text string) myui.AccessInfo {
	t.Helper()
	var fallback *myui.AccessInfo
	for _, a := range tt.AccessAll() {
		if a.Name == text {
			return a
		}
		hay := a.Name + "\n" + a.Value + "\n" + a.Description + "\n" + a.Placeholder
		if fallback == nil && strings.Contains(hay, text) {
			cp := a
			fallback = &cp
		}
	}
	if fallback != nil {
		return *fallback
	}
	t.Fatalf("详情缺少可访问文本 %q；texts=%v", text, tt.Texts())
	return myui.AccessInfo{}
}

// consoleDetailVisibleRect 要求元素在真实视口裁剪后仍可见（AccessInfo.Bounds 由滚动容器/底部输入坞裁剪，
// 完全不可见时 W/H 为 0），返回裁剪后的矩形；用于替代只查布局存在的 tt.Find/HasText。
func consoleDetailVisibleRect(t *testing.T, tt *myui.Tester, text string) myui.Rect {
	t.Helper()
	a := consoleDetailAccess(t, tt, text)
	if a.Bounds.W <= 0 || a.Bounds.H <= 0 {
		t.Fatalf("详情 %q 仅存在于布局中，被滚动视口或底部输入坞裁剪不可见（layout=%+v）", text, a.UnclippedBounds)
	}
	return a.Bounds
}

// consoleDetailFullyVisible 判断元素是否完整（未被裁剪到只剩一部分）显示在视口内。
func consoleDetailFullyVisible(t *testing.T, tt *myui.Tester, text string) bool {
	t.Helper()
	a := consoleDetailAccess(t, tt, text)
	return a.Bounds.W > 0 && a.Bounds.H > 0 &&
		a.Bounds.W >= a.UnclippedBounds.W-0.5 && a.Bounds.H >= a.UnclippedBounds.H-0.5
}

// consoleDetailRevealDown 在主滚动区向下滚（滚轮点避开条目内部滚动区与底部输入坞），直到目标完整可见。
func consoleDetailRevealDown(t *testing.T, tt *myui.Tester, text string, w float32) {
	t.Helper()
	for i := 0; i < 20; i++ {
		if consoleDetailFullyVisible(t, tt, text) {
			return
		}
		tt.Scroll(myui.Point{X: w - 180, Y: 150}, 0, 180)
		tt.Frame()
	}
	a := consoleDetailAccess(t, tt, text)
	t.Fatalf("主滚动区向下滚动后 %q 仍未能完整可见：bounds=%+v unclipped=%+v", text, a.Bounds, a.UnclippedBounds)
}

// consoleDetailRevealTop 在主滚动区向上滚，直到头部返回按钮完整可见，便于真实点击。
func consoleDetailRevealTop(t *testing.T, tt *myui.Tester, w float32) {
	t.Helper()
	for i := 0; i < 20; i++ {
		if consoleDetailFullyVisible(t, tt, "← 返回群聊") {
			return
		}
		tt.Scroll(myui.Point{X: w - 180, Y: 150}, 0, -240)
		tt.Frame()
	}
	a := consoleDetailAccess(t, tt, "← 返回群聊")
	t.Fatalf("主滚动区向上滚动后返回按钮仍未能完整可见：bounds=%+v unclipped=%+v", a.Bounds, a.UnclippedBounds)
}

// TestConsoleDetailDrawerLayoutFactsAndActions：1584/1024 宽窗下详情抽屉（360px）顶部对齐、紧凑呈现：
// 人类可读的呈现方式/运行/成员/步骤元信息（不再出现“模式=”调试串）、筛选与分页控制、动作按钮和完整禁用原因、
// 条目卡片（序号/kind/标记/正文），超长无空格正文 BreakAll 不横向溢出；首屏用裁剪后的 AccessInfo.Bounds
// 证明头部真正可见，条目/禁用原因经主滚动区滚动后逐一证明完整可见；返回群聊仍只关闭本地详情，全程零 Engine 命令。
func TestConsoleDetailDrawerLayoutFactsAndActions(t *testing.T) {
	const longOutput = "bash-output-without-spaces-abcdefghijklmnopqrstuvwxyz0123456789-ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-abcdefghijklmnopqrstuvwxyz0123456789"
	items := []DetailItemView{
		{Seq: 1, Kind: "text", Body: "这是第一轮分析的结论摘要，用于确认正文在抽屉内清晰可读。"},
		{Seq: 2, Kind: "tool", Body: "bash: go test ./internal/ui -run TestConsoleDetail -count=1"},
		{Seq: 3, Kind: "tool", Body: longOutput, Truncated: true, IsDiagnostic: true},
	}
	for _, tc := range []struct{ w, h float32 }{{1584, 1067}, {1024, 768}} {
		// 360px 抽屉贴在右侧内容区右缘：其内容左边界随窗口宽度变化（1024 约 652+，1584 约 1212+）。
		minX := tc.w - 380
		eng, c := newM3DetailRenderController(int(tc.w), items)
		rev := myui.NewSignal(0)
		before := c.View()
		if !before.DetailOpen || before.DetailPresentation != DetailPresentationDrawer || before.DetailTitle == "" {
			t.Fatalf("%dx%d 前置应打开 drawer 详情：open=%v presentation=%q title=%q", int(tc.w), int(tc.h), before.DetailOpen, before.DetailPresentation, before.DetailTitle)
		}
		if len(eng.commands()) != 0 {
			t.Fatalf("%dx%d OpenMember 不应发送 Engine 命令：%+v", int(tc.w), int(tc.h), eng.commands())
		}
		tt := myui.NewTester(func() {
			applyConsoleTheme()
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
		}, tc.w, tc.h)
		defer tt.Close()
		tt.Frame()
		bump := func() {
			rev.Update(func(n int) int { return n + 1 })
			tt.Frame()
		}

		// 首屏：头部/元信息/筛选/分页/动作按钮真实可见（裁剪后 Bounds），调试键名被人类可读标签替代。
		for _, want := range []string{
			"成员详情 · analyst.a1", "右侧抽屉", "← 返回群聊",
			"运行 run-1", "成员 analyst.a1", "步骤 run-1:analyst.a1:step-2",
			"筛选", "第 1 页（共 3 条）", "上一页", "下一页",
		} {
			if !tt.HasText(want) {
				t.Fatalf("%dx%d 详情缺少 %q；texts=%v", int(tc.w), int(tc.h), want, tt.Texts())
			}
			r := consoleDetailVisibleRect(t, tt, want)
			if want != "成员详情 · analyst.a1" && r.X < minX-0.5 {
				t.Fatalf("%dx%d %q 应在右侧抽屉内（x>=%.0f）：%+v", int(tc.w), int(tc.h), want, minX, r)
			}
		}
		for _, stale := range []string{"模式=", "RunID=", "MemberID=", "StepID=", "cwd: "} {
			if tt.HasText(stale) {
				t.Fatalf("%dx%d 详情不应再呈现调试串 %q；texts=%v", int(tc.w), int(tc.h), stale, tt.Texts())
			}
		}

		// 真实 View 中 4 个动作全部保留、全部禁用且各有真实原因；按钮本身可见，原因原文存在于布局中。
		shown := 0
		var disabledReasons []string
		for _, a := range before.DetailView.Actions {
			if a.Hidden {
				continue
			}
			shown++
			if !a.Disabled || strings.TrimSpace(a.Reason) == "" {
				t.Fatalf("%dx%d 夹具动作 %q 应为真实 Disabled+Reason：%+v", int(tc.w), int(tc.h), a.Label, a)
			}
			btn := consoleDetailVisibleRect(t, tt, a.Label)
			if btn.X < minX-0.5 {
				t.Fatalf("%dx%d 动作按钮 %q 应在抽屉内可见：%+v", int(tc.w), int(tc.h), a.Label, btn)
			}
			want := a.Label + " 禁用：" + a.Reason
			if !tt.HasText(want) {
				t.Fatalf("%dx%d 详情禁用原因原文丢失 %q；texts=%v", int(tc.w), int(tc.h), want, tt.Texts())
			}
			disabledReasons = append(disabledReasons, want)
		}
		if shown != 4 || len(disabledReasons) != 4 {
			t.Fatalf("%dx%d 详情应有恰好 4 个禁用动作与 4 条原因：shown=%d reasons=%d", int(tc.w), int(tc.h), shown, len(disabledReasons))
		}

		// 条目事实：序号/kind/标记/正文分离呈现且全部保留（此视口高度下条目区首屏可能被底部输入坞裁剪）。
		for _, want := range []string{"本页 3 条 · 共 3 条", "#1", "[text]", items[0].Body, "#2", "[tool]", items[1].Body, "#3", "[已截断]", "[仅诊断]"} {
			if !tt.HasText(want) {
				t.Fatalf("%dx%d 详情条目事实丢失 %q；texts=%v", int(tc.w), int(tc.h), want, tt.Texts())
			}
		}
		// 超长无空格正文：布局宽度受 360px 抽屉约束；经主滚动区滚动后完整可见且长输出不横向溢出。
		longLayout, ok := tt.Find(longOutput)
		if !ok {
			t.Fatalf("%dx%d 超长输出正文缺失；texts=%v", int(tc.w), int(tc.h), tt.Texts())
		}
		if longLayout.X < minX-0.5 || longLayout.X+longLayout.W > tc.w+0.5 || longLayout.W > 360 {
			t.Fatalf("%dx%d 超长无空格正文应换行约束在 360px 抽屉内：%+v", int(tc.w), int(tc.h), longLayout)
		}
		consoleDetailRevealDown(t, tt, longOutput, tc.w)
		longRect := consoleDetailVisibleRect(t, tt, longOutput)
		if longRect.W > 360 || longRect.X < minX-0.5 || longRect.X+longRect.W > tc.w+0.5 {
			t.Fatalf("%dx%d 滚动后超长正文仍应在抽屉内：%+v", int(tc.w), int(tc.h), longRect)
		}
		for _, want := range []string{"本页 3 条 · 共 3 条", "#1", "[text]", items[0].Body, "#2", "[tool]", items[1].Body, "#3", "[已截断]", "[仅诊断]"} {
			r := consoleDetailVisibleRect(t, tt, want)
			if r.X < minX-0.5 || r.X+r.W > tc.w+0.5 {
				t.Fatalf("%dx%d 滚动后条目 %q 应在抽屉内可见：%+v", int(tc.w), int(tc.h), want, r)
			}
		}
		for _, want := range disabledReasons {
			r := consoleDetailVisibleRect(t, tt, want)
			if r.X < minX-0.5 || r.X+r.W > tc.w+0.5 {
				t.Fatalf("%dx%d 滚动后禁用原因 %q 应在抽屉内可见：%+v", int(tc.w), int(tc.h), want, r)
			}
		}

		// 返回群聊：先滚回顶部让头部完整可见后真实点击；仅关闭本地详情，零 Engine 命令。
		consoleDetailRevealTop(t, tt, tc.w)
		if err := tt.Click("← 返回群聊"); err != nil {
			t.Fatalf("%dx%d 点击“← 返回群聊”失败：%v；texts=%v", int(tc.w), int(tc.h), err, tt.Texts())
		}
		bump()
		after := c.View()
		if after.DetailOpen {
			t.Fatalf("%dx%d 点击返回群聊后详情应关闭", int(tc.w), int(tc.h))
		}
		if tt.HasText("← 返回群聊") {
			t.Fatalf("%dx%d 关闭详情并刷新后不应仍渲染返回按钮；texts=%v", int(tc.w), int(tc.h), tt.Texts())
		}
		if len(eng.commands()) != 0 {
			t.Fatalf("%dx%d 查看/关闭详情不得发送 Engine 命令：%+v", int(tc.w), int(tc.h), eng.commands())
		}
		if after.ChatRunID != before.ChatRunID || after.ActiveSessionID != before.ActiveSessionID || after.DraftInput != before.DraftInput {
			t.Fatalf("%dx%d 关闭详情不得改会话/草稿：before=%+v after=%+v", int(tc.w), int(tc.h), before, after)
		}
	}
}

// TestConsoleDetailEmptyItemsShowsHonestEmptyState：无条目时显示诚实空态（当前筛选/分页下没有可展示的条目），
// 空 StepID 明确显示“步骤 未提供”；首屏头部真实可见，条目标题与空态经滚动后真实可见，且不伪造成条目。
func TestConsoleDetailEmptyItemsShowsHonestEmptyState(t *testing.T) {
	eng, c := newM3DetailRenderController(1024, nil)
	// 空 StepID 也应如实显示“步骤 未提供”，而同行的真实 RunID/MemberID 保留。
	eng.live.StepID = ""
	c.OpenMember("analyst.a1")
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	for _, want := range []string{
		"成员详情 · analyst.a1", "右侧抽屉", "← 返回群聊", "运行 run-1", "成员 analyst.a1", "步骤 未提供",
		"筛选", "第 1 页（共 0 条）",
	} {
		if !tt.HasText(want) {
			t.Fatalf("空条目详情缺少 %q；texts=%v", want, tt.Texts())
		}
		consoleDetailVisibleRect(t, tt, want)
	}
	for _, want := range []string{"本页 0 条 · 共 0 条", "当前筛选与分页下没有可展示的条目。"} {
		if !tt.HasText(want) {
			t.Fatalf("空条目详情缺少 %q；texts=%v", want, tt.Texts())
		}
	}
	for _, absent := range []string{"#1", "[text]", "[已截断]", "[仅诊断]"} {
		if tt.HasText(absent) {
			t.Fatalf("空条目详情不应虚构/残留条目文本 %q；texts=%v", absent, tt.Texts())
		}
	}
	// 1024 高度下空态在首屏底部输入坞下方，经主滚动区滚动后应真实可见（不是只存在布局里）。
	consoleDetailRevealDown(t, tt, "当前筛选与分页下没有可展示的条目。", 1024)
	consoleDetailVisibleRect(t, tt, "本页 0 条 · 共 0 条")
	if len(eng.commands()) != 0 {
		t.Fatalf("空条目渲染不得发送 Engine 命令：%+v", eng.commands())
	}
}

// TestConsoleDetailPageModeAt640：最小窗 640×560 下详情为整页模式（page）。从“未打开详情”的真实路径打开：
// 外层 DynamicOn 自动把主滚动区滚到整页详情顶部，首屏无需手动滚动即可真实点击“← 返回群聊”；返回后自动回到
// 群聊顶部。再次打开后滚动可完整看到条目与超长无空格正文（换行不横向溢出）；全程零 Engine 命令。
func TestConsoleDetailPageModeAt640(t *testing.T) {
	longOutput := "output-without-any-spaces-" + strings.Repeat("abcdefghijklmnopqrstuvwxyz0123456789", 4)
	items := []DetailItemView{
		{Seq: 1, Kind: "text", Body: "整页模式下的分析摘要正文。"},
		{Seq: 2, Kind: "tool", Body: longOutput, Truncated: true},
	}
	eng, c := newM3DetailRenderController(640, items)
	c.CloseDetail()
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 640, 560)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	if c.View().DetailOpen {
		t.Fatal("640 前置详情应处于关闭状态，模拟真实打开路径")
	}

	// 真实路径：先渲染控制台，再由控制器打开成员详情并驱动一帧刷新。
	c.OpenMember("analyst.a1")
	bump()
	tt.Frame()
	if v := c.View(); !v.DetailOpen || v.DetailPresentation != DetailPresentationPage {
		t.Fatalf("640 打开后应为整页详情：open=%v presentation=%q", v.DetailOpen, v.DetailPresentation)
	}
	for _, want := range []string{
		"成员详情 · analyst.a1", "整页详情", "← 返回群聊", "运行 run-1", "成员 analyst.a1",
		"筛选", "第 1 页（共 2 条）", "上一页", "下一页", "复制 prompt", "取消", "重试", "打回",
	} {
		if !tt.HasText(want) {
			t.Fatalf("640 整页详情缺少 %q；texts=%v", want, tt.Texts())
		}
		consoleDetailVisibleRect(t, tt, want)
	}
	if tt.HasText("右侧抽屉") {
		t.Fatalf("640 整页详情不应显示“右侧抽屉”标签：texts=%v", tt.Texts())
	}
	for _, stale := range []string{"模式=", "RunID=", "MemberID=", "StepID=", "cwd: "} {
		if tt.HasText(stale) {
			t.Fatalf("640 整页详情不应呈现调试串 %q：texts=%v", stale, tt.Texts())
		}
	}
	// 首屏未手动滚动即可真实点击返回群聊（此前 HEAD 需先滚主列数步，见 reviewer-r113 I-1）。
	if err := tt.Click("← 返回群聊"); err != nil {
		t.Fatalf("640 首屏直接点击“← 返回群聊”失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	after := c.View()
	if after.DetailOpen {
		t.Fatal("640 点击返回群聊后详情应关闭")
	}
	if tt.HasText("← 返回群聊") {
		t.Fatalf("640 关闭详情刷新后不应仍渲染返回按钮；texts=%v", tt.Texts())
	}
	// 返回后主滚动区自动回到群聊顶部，标题真实可见（不会停在已消失的详情位置）。
	consoleDetailVisibleRect(t, tt, "M3 群聊工作台")
	if len(eng.commands()) != 0 {
		t.Fatalf("640 打开/返回详情不得发送 Engine 命令：%+v", eng.commands())
	}

	// 再次打开：同一条自动滚动路径；随后向下滚动验证整页条目与长正文。
	c.OpenMember("analyst.a1")
	bump()
	tt.Frame()
	consoleDetailVisibleRect(t, tt, "← 返回群聊")
	for _, want := range []string{"本页 2 条 · 共 2 条", "#1", "[text]", items[0].Body, "#2", "[已截断]"} {
		if !tt.HasText(want) {
			t.Fatalf("640 整页详情缺少条目事实 %q；texts=%v", want, tt.Texts())
		}
	}
	consoleDetailRevealDown(t, tt, longOutput, 640)
	longRect := consoleDetailVisibleRect(t, tt, longOutput)
	if longRect.X < 0 || longRect.X+longRect.W > 640.5 || longRect.W > 600 {
		t.Fatalf("640 整页模式下超长无空格正文应换行不横向溢出：%+v", longRect)
	}
	for _, want := range []string{"本页 2 条 · 共 2 条", "#1", "[text]", items[0].Body, "#2", "[已截断]"} {
		consoleDetailVisibleRect(t, tt, want)
	}
	// 周期 rev 刷新（真实窗口每 400ms）不得把用户滚到的位置重新拉回详情顶部。
	bump()
	if !consoleDetailFullyVisible(t, tt, longOutput) {
		t.Fatal("640 周期 rev 刷新后滚动位置应保持，长正文不应被自动滚回顶部")
	}
	consoleDetailRevealTop(t, tt, 640)
	if err := tt.Click("← 返回群聊"); err != nil {
		t.Fatalf("640 滚动回顶部后点击返回失败：%v", err)
	}
	bump()
	if c.View().DetailOpen {
		t.Fatal("640 第二次返回后详情应关闭")
	}
	if len(eng.commands()) != 0 {
		t.Fatalf("640 整页详情渲染不得发送 Engine 命令：%+v", eng.commands())
	}
}

// TestConsoleDetailControlsDriveController：在 1584×1067 抽屉内用真实点击驱动分页/筛选接线：
// 下一页 → 第 2 页（共 3 条）且本页 0 条 · 共 3 条（诚实空态）；上一页回第 1 页 3 条；展开筛选下拉选 tool
// → Filter=tool、第 1 页（共 2 条）、本页 2 条。所有文案与条目通过裁剪后 Bounds 确认可见；全程零 Engine 命令。
func TestConsoleDetailControlsDriveController(t *testing.T) {
	eng, c := newM3DetailRenderController(1584, consoleDetailPreviewItems())
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	checkVisible := func(wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !tt.HasText(want) {
				t.Fatalf("详情控件测试缺少 %q；texts=%v", want, tt.Texts())
			}
			consoleDetailVisibleRect(t, tt, want)
		}
	}
	checkVisible("第 1 页（共 3 条）", "本页 3 条 · 共 3 条", "下一页")

	if err := tt.Click("下一页"); err != nil {
		t.Fatalf("点击“下一页”失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	dv := c.View().DetailView
	if dv.Page != 2 || dv.Total != 3 || len(dv.Items) != 0 {
		t.Fatalf("下一页后应为 Page=2/Total=3/Items=0：%+v", dv)
	}
	checkVisible("第 2 页（共 3 条）", "本页 0 条 · 共 3 条", "当前筛选与分页下没有可展示的条目。")
	if tt.HasText("#1") || tt.HasText("[已截断]") {
		t.Fatalf("第 2 页空页不应残留上一页条目文本：texts=%v", tt.Texts())
	}

	if err := tt.Click("上一页"); err != nil {
		t.Fatalf("点击“上一页”失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	dv = c.View().DetailView
	if dv.Page != 1 || dv.Total != 3 || len(dv.Items) != 3 || dv.Filter != "all" {
		t.Fatalf("上一页后应回 Page=1/Total=3/Items=3/Filter=all：%+v", dv)
	}
	checkVisible("第 1 页（共 3 条）", "本页 3 条 · 共 3 条", "#1", "#3")

	// 真实下拉：点当前触发值 all 展开，再点选项 tool；两次点击之间不 bump，避免浮层被重建关掉。
	if err := tt.Click("all"); err != nil {
		t.Fatalf("展开筛选下拉失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("tool"); err != nil {
		t.Fatalf("点击筛选选项 tool 失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	dv = c.View().DetailView
	if dv.Filter != "tool" || dv.Page != 1 || dv.Total != 2 || len(dv.Items) != 2 {
		t.Fatalf("选择 tool 后应为 Filter=tool/Page=1/Total=2/Items=2：%+v", dv)
	}
	checkVisible("第 1 页（共 2 条）", "本页 2 条 · 共 2 条")
	for _, it := range dv.Items {
		checkVisible(fmt.Sprintf("#%d", it.Seq), it.Body)
	}
	if tt.HasText("#1") {
		t.Fatalf("tool 筛选结果应排除 text 条目 #1：texts=%v", tt.Texts())
	}
	if len(eng.commands()) != 0 {
		t.Fatalf("分页/筛选交互不得发送 Engine 命令：%+v", eng.commands())
	}
}

// TestConsoleDetailHelperLabelsAndWrapping 直接覆盖新增小 helper 的边界口径：
// 呈现方式标签、空元信息“未提供”、以及正文 BreakAll 仅在超长无空格 token（>28 rune）时启用。
func TestConsoleDetailHelperLabelsAndWrapping(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{DetailPresentationDrawer, "右侧抽屉"},
		{DetailPresentationPage, "整页详情"},
		{"", "详情"},
		{"   ", "详情"},
		{"custom-mode", "custom-mode"},
	} {
		if got := m3DetailPresentationLabel(tc.in); got != tc.want {
			t.Errorf("m3DetailPresentationLabel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, tc := range []struct{ in, want string }{
		{"", "未提供"},
		{"   ", "未提供"},
		{"run-1", "run-1"},
		{"  run-1  ", "  run-1  "},
	} {
		if got := m3DetailValue(tc.in); got != tc.want {
			t.Errorf("m3DetailValue(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"empty", "", false},
		{"spaces", " \t\n ", false},
		{"short sentence", "这是第一轮分析的结论摘要，用于确认正文在抽屉内清晰可读。", false},
		{"normal command", "bash: go test ./internal/ui -run TestConsoleDetail -count=1", false},
		{"28 runes token", strings.Repeat("a", 28), false},
		{"29 runes token", strings.Repeat("a", 29), true},
		{"28 CJK runes", strings.Repeat("测", 28), false},
		{"29 CJK runes", strings.Repeat("测", 29), true},
		{"28 emoji", strings.Repeat("🙂", 28), false},
		{"29 emoji", strings.Repeat("🙂", 29), true},
		{"long hyphenated token with spaces", "prefix " + strings.Repeat("ab-cd", 10) + " suffix", true},
		{"long token after short", "ok " + strings.Repeat("x", 40), true},
	} {
		if got := m3DetailBodyBreakAll(tc.body); got != tc.want {
			t.Errorf("m3DetailBodyBreakAll(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// consoleDetailPreviewItems 是 Tester 详情预览/证据用的确定性条目夹具（与 C3 人工截图和测试同一数据形状）：
// text 摘要、正常命令工具输出、超长无空格并带截断+仅诊断标记的工具输出。
func consoleDetailPreviewItems() []DetailItemView {
	return []DetailItemView{
		{Seq: 1, Kind: "text", Body: "这是第一轮分析的结论摘要，用于确认正文在抽屉内清晰可读。"},
		{Seq: 2, Kind: "tool", Body: "bash: go test ./internal/ui -run TestConsoleDetail -count=1"},
		{Seq: 3, Kind: "tool", Body: "bash-output-without-spaces-abcdefghijklmnopqrstuvwxyz0123456789-ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-abcdefghijklmnopqrstuvwxyz0123456789", Truncated: true, IsDiagnostic: true},
	}
}
