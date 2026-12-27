package ui

import (
	"encoding/json"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// assertSendFooterPinnedAtBottom 断言“发送”按钮仍在真实窗口底部：当前根 Column 固定高度，顶部+中部内容放进
// 一个 Grow(1) ScrollView，footer 留在 ScrollView 外贴底。若改回整页滚动或去掉 ScrollView 的 Grow(1)，footer
// 会上移/随内容滚走，此断言会失败。
func assertSendFooterPinnedAtBottom(t *testing.T, tt *myui.Tester, stage string) {
	t.Helper()
	const windowHeight = 1067
	send, ok := tt.Find("发送")
	if !ok {
		t.Fatalf("%s：找不到底部“发送”按钮", stage)
	}
	gap := windowHeight - (send.Y + send.H)
	if gap < 0 || gap > 60 {
		t.Fatalf("%s：发送面板未贴底：发送按钮 rect=%+v，窗口高 %d，距底 %.1fpx（期望 0..60px）", stage, send, windowHeight, gap)
	}
}

// TestM3RootDefaultFooterStaysPinnedAtBottom 固化默认空页 footer 贴底：根 Column 保持固定高度，顶部+中部外层
// ScrollView 的 Grow(1) 撑满 footer 之外的空间。若改为整页滚动，空页“发送”按钮上移约 265px，此测试失败。
func TestM3RootDefaultFooterStaysPinnedAtBottom(t *testing.T) {
	tt := myui.NewTester(func() { renderM3Root(M3View{}, nil, M3Actions{}, nil) }, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	assertSendFooterPinnedAtBottom(t, tt, "默认空页")
}

// TestM3RootMergeConfirmReachableInRealWindowSize 用 MyGo 官方 Tester 以真实桌面窗口尺寸渲染完整 M3 页面，
// 覆盖真窗发现的布局问题：1584×1067 下合并确认区（必填原因与确认提交/取消）曾溢出到窗口底部及固定输入面板
// 之外，滚轮不能把主内容滚到该区域，导致真实用户无法完成二次确认。测试从“待确认合并”卡开始，经点击打开确认区、
// 滚轮滚动、聚焦原因输入并输入、点击“确认提交”，断言控制器收到原因并只发送一次 package.merge。
func TestM3RootMergeConfirmReachableInRealWindowSize(t *testing.T) {
	f := newM3P4bFake(m3P4cMergeCard())
	c := NewM3Controller(f)
	const cardID = "card-merge-run-1-pkg-b-cand"
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{ConfirmCardAction: c.ConfirmCardAction}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}

	// 首次点击合并只打开确认区，不发送命令。滚动前确认区在窗口下方不可达，正重现真窗问题。
	if err := tt.Click("确认合并（需确认）"); err != nil {
		t.Fatalf("点击“确认合并（需确认）”失败: %v", err)
	}
	bump()
	if c.View().CardConfirm == nil {
		t.Fatal("真实点击合并按钮应只打开确认区")
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("首次点击只应打开确认区，不得发送命令: %+v", f.commandCopies())
	}
	assertSendFooterPinnedAtBottom(t, tt, "打开确认区后（滚动前）")
	if _, ok := tt.Find("确认提交"); !ok {
		t.Fatal("打开确认区后应存在“确认提交”")
	}

	// 滚轮向下滚完整页面（MyGo Tester 的正 DY 为向下），确认提交必须变得可点击。
	scrolled := false
	for i := 0; i < 16; i++ {
		tt.Scroll(myui.Point{X: 800, Y: 500}, 0, 360)
		if err := tt.Click("确认提交"); err == nil {
			scrolled = true
			break
		}
	}
	if !scrolled {
		t.Fatalf("1584x1067 真实窗口尺寸下，向下滚动后仍无法点击“确认提交”（确认区溢出且不可达）；texts=%v", tt.Texts())
	}
	assertSendFooterPinnedAtBottom(t, tt, "确认区滚动后")
	// 这次点击发生在未填原因时，应被控制器拒绝且不发送命令、保留确认区。
	bump()
	if len(f.commandCopies()) != 0 {
		t.Fatalf("原因为空时点击确认提交不得发送命令: %+v", f.commandCopies())
	}
	if v := c.View(); v.CardConfirm == nil || v.CardConfirm.Reason != "" {
		t.Fatalf("原因为空被拒后应保留确认区: %+v", v.CardConfirm)
	}

	// 填原因后再次确认提交：滚动/聚焦使输入框可达（MyGo Tester 真实 TextInput 事件，不经系统键盘）。
	if err := tt.Focus("填写原因…"); err != nil {
		t.Fatalf("聚焦“填写原因…”失败: %v", err)
	}
	const reason = "真实窗口尺寸回归：已核对精确候选与摘要，确认合并"
	tt.Type(reason)
	bump()
	if got := c.View().CardConfirm; got == nil || got.Reason != reason {
		t.Fatalf("输入原因未写入确认区: %+v", got)
	}
	submitted := false
	for i := 0; i < 12; i++ {
		if err := tt.Click("确认提交"); err == nil {
			submitted = true
			break
		}
		tt.Scroll(myui.Point{X: 800, Y: 500}, 0, 260)
	}
	if !submitted {
		t.Fatalf("填写原因后滚到确认提交仍不可点击: %v", tt.Texts())
	}
	bump()
	cmds := f.commandCopies()
	if len(cmds) != 1 {
		t.Fatalf("填写原因后应恰发送一次 package.merge，实际 %d: %+v", len(cmds), cmds)
	}
	if cmds[0].Kind != "package.merge" {
		t.Fatalf("确认提交命令类型不符: %+v", cmds[0])
	}
	var payload struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(cmds[0].Payload, &payload); err != nil {
		t.Fatalf("确认提交 payload 不是合法 JSON: %v (%s)", err, cmds[0].Payload)
	}
	if payload.Reason != reason {
		t.Fatalf("确认提交 payload 原因不符: got=%q want=%q", payload.Reason, reason)
	}
}
