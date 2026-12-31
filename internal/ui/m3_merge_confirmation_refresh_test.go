package ui

import (
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestM3MergeConfirmButtonSurvivesPeriodicRefresh 覆盖真实窗口验收发现的“待确认合并卡按钮点不动”：
// 聊天/卡片区曾在 ui.Dynamic 内随 400ms rev tick 整棵重建，ant.Button 的按压态随旧节点被替换，
// 跨过 tick 的按下→抬起不会触发 OnClick（UIA 侧也观察到按钮元素消失、invoke dispatched=false）。
// 卡片区改为按聊天签名 DynamicOn 后，未变化的周期刷新不再重建卡片，按下跨 tick 后仍应打开二次确认区；
// 首次点击只打开确认区、不发送任何 package.merge 命令。
func TestM3MergeConfirmButtonSurvivesPeriodicRefresh(t *testing.T) {
	f := newM3P4bFake(m3P4cMergeCard())
	c := NewM3Controller(f)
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

	rect, ok := tt.Find("确认合并（需确认）")
	if !ok {
		t.Fatalf("merge card button missing; texts=%v", tt.Texts())
	}
	center := rect.Center()
	tt.PressButton(center, 0, 1)
	bump()
	bump()
	tt.ReleaseButton(center, 0)
	bump()

	if c.View().CardConfirm == nil {
		t.Fatalf("periodic refresh during pointer press dropped the merge-card click: CardConfirm=nil; texts=%v", tt.Texts())
	}
	if c.View().CardConfirm.Action != m3CardActionMerge {
		t.Fatalf("first click should open merge confirmation, got %+v", c.View().CardConfirm)
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("first click must only open confirmation, not send commands: %+v", f.commandCopies())
	}
	if !tt.HasText("确认卡片动作：确认合并") || !tt.HasText("确认提交") {
		t.Fatalf("confirmation card not rendered after click; texts=%v", tt.Texts())
	}
}
