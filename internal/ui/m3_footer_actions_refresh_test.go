package ui

import (
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestM3FooterFinishButtonSurvivesPeriodicRefresh 覆盖 Round98 真实窗口 O-4：固定 footer 里的
// “完成本次运行/取消运行/发送”按钮曾被 400ms rev ticker 每 tick 重建，UIA 元素 id 每帧变化、
// invoke/click 报 STALE_SNAPSHOT，真实完成运行只能靠 PowerShell UIA FindFirst+Invoke 绕过。
// 取消/完成按钮改为按 m3FooterActionsSignature DynamicOn（发送保持静态 Row 子节点）后，未变化的
// 周期刷新不再替换 ant.Button，按下跨 tick 后抬起仍应触发一次精确 finish-run 命令。
// 注：节点不随 tick 重建由 Tester 实跑验证；UIA 元素 id 在真实窗口稳定为代码推断，本轮未重跑真窗/CUA。
func TestM3FooterFinishButtonSurvivesPeriodicRefresh(t *testing.T) {
	fake := newM3FinishRunFake(m3FinishRunEligible("run-1"))
	fake.setApplyFinish(true)
	c := NewM3Controller(fake)
	rev := myui.NewSignal(0)
	actions := defaultM3Actions(c, M3Actions{})
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, actions, rev)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}

	rect, ok := tt.Find("完成本次运行")
	if !ok {
		t.Fatalf("可结束 run 的 footer 应显示完成本次运行: texts=%v", tt.Texts())
	}
	center := rect.Center()
	tt.PressButton(center, 0, 1)
	bump()
	bump()
	if got := len(fake.commands()); got != 0 {
		t.Fatalf("按下跨 tick 尚未抬起时不得提前发送命令: %+v", fake.commands())
	}
	// 周期刷新期间按钮仍应位于原位（未被重建为不可命中的旧节点）。
	rectMid, ok := tt.Find("完成本次运行")
	if !ok || rectMid.Center() != center {
		t.Fatalf("跨 tick 后完成按钮丢失或移动: ok=%v rect=%+v center=%+v", ok, rectMid, center)
	}
	tt.ReleaseButton(center, 0)
	bump()

	cmds := fake.commands()
	want := Command{Kind: "finish-run", SessionID: "s1", Fields: map[string]string{"runId": "run-1"}}
	if len(cmds) != 1 || !commandEqual(cmds[0], want) {
		t.Fatalf("按下跨两次 tick 后抬起应恰好提交一条精确 finish-run（旧实现丢点击）: got=%+v want=%+v", cmds, want)
	}
	v := c.View()
	active := m3FinishRunActive(v)
	if active == nil || active.Run.Status != "completed" || active.Run.CanFinish || active.Run.FinishReason == "" {
		t.Fatalf("finish 成功后刷新应显示 completed/禁用原因: %+v", active)
	}
	// 完成后状态变化必须让签名变化并重建 footer：按钮禁用且显示真实原因。
	bump()
	if !tt.HasText("完成本次运行") || !tt.HasText("完成本次运行禁用："+active.Run.FinishReason) {
		t.Fatalf("finish 完成后 footer 应显示禁用按钮与真实原因: texts=%v", tt.Texts())
	}
}

// TestM3FooterSendSurvivesHeldAcrossActionStateChange 覆盖审核 M-2：把静态“发送”也放进
// DynamicOn 会让按住发送期间的动作状态变化（这里 run 从 queued 变 failed，取消/完成禁用原因
// 同时变化，签名必变）重建按钮区，旧按下节点被替换→抬起不触发 OnClick、丢一次发送点击。
// 发送必须保持静态 Row 子节点：只重建取消/完成按钮，按住发送跨动作状态变化仍提交原草稿；
// 两次状态的原因文案等宽，保证按钮位置不因布局移动而干扰断言。
func TestM3FooterSendSurvivesHeldAcrossActionStateChange(t *testing.T) {
	queued := &RunProjection{
		RunID: "run-1", Status: "queued", Model: "m", Driver: "d", DriverID: "d",
		CanFinish: false, FinishReason: "仍有排队步骤，不能结束本次运行",
	}
	failed := &RunProjection{
		RunID: "run-1", Status: "failed", Model: "m", Driver: "d", DriverID: "d",
		CanFinish: false, FinishReason: "仍有失败步骤，不能结束本次运行",
	}
	fake := newM3FinishRunFake(queued)
	c := NewM3Controller(fake)
	c.SetDraftInput("draft held send")
	rev := myui.NewSignal(0)
	actions := defaultM3Actions(c, M3Actions{})
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, actions, rev)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	for _, want := range []string{
		"取消运行禁用：当前运行状态为 queued（非正在运行），不能取消",
		"完成本次运行禁用：" + queued.FinishReason,
	} {
		if !tt.HasText(want) {
			t.Fatalf("初始 queued 状态应显示真实禁用原因 %q: texts=%v", want, tt.Texts())
		}
	}
	rect, ok := tt.Find("发送")
	if !ok {
		t.Fatalf("footer 应显示发送按钮: texts=%v", tt.Texts())
	}
	center := rect.Center()
	sigBefore := m3FooterActionsSignature(c.View())

	tt.PressButton(center, 0, 1)
	fake.setRun("s1", failed)
	bump()

	sigAfter := m3FooterActionsSignature(c.View())
	if sigAfter == sigBefore {
		t.Fatalf("前提不成立：run queued→failed 必须改变动作签名，才能复现按钮区重建: %s", sigAfter)
	}
	for _, want := range []string{
		"取消运行禁用：当前运行状态为 failed（非正在运行），不能取消",
		"完成本次运行禁用：" + failed.FinishReason,
	} {
		if !tt.HasText(want) {
			t.Fatalf("状态变化后应显示新禁用原因 %q: texts=%v", want, tt.Texts())
		}
	}
	mid, ok := tt.Find("发送")
	if !ok || mid.Center() != center {
		t.Fatalf("动作状态变化后发送按钮不得丢失或移动（只应重建取消/完成按钮）: ok=%v rect=%+v center=%+v", ok, mid, center)
	}
	if got := len(fake.commands()); got != 0 {
		t.Fatalf("按住发送跨 tick 尚未抬起时不得提前提交命令: %+v", fake.commands())
	}
	tt.ReleaseButton(center, 0)
	bump()

	cmds := fake.commands()
	if len(cmds) != 1 || cmds[0].Kind != "submit-input" || cmds[0].SessionID != "s1" || cmds[0].Text != "draft held send" {
		t.Fatalf("按住发送跨动作状态变化后抬起应恰提交一条原草稿 submit-input（发送被重建的旧实现丢点击）: got=%+v", cmds)
	}
	if got := c.View().DraftInput; got != "" {
		t.Fatalf("发送成功后草稿应清空: %q", got)
	}
}

// commandEqual 比较两个测试 Command（Fields map 用逐键比较，避免 map 不可比较）。
func commandEqual(a, b Command) bool {
	if a.Kind != b.Kind || a.SessionID != b.SessionID || len(a.Fields) != len(b.Fields) {
		return false
	}
	for k, av := range a.Fields {
		if bv, ok := b.Fields[k]; !ok || av != bv {
			return false
		}
	}
	return true
}

// TestM3FooterActionsSignatureTracksOnlyActionState 确认 footer 签名包含动作按钮的全部状态（存在/禁用/原因），
// 但不含草稿文本或无关字段：输入过程中不重建按钮（避免丢焦点/按压），状态变化时必然重建。
func TestM3FooterActionsSignatureTracksOnlyActionState(t *testing.T) {
	v := M3View{
		DraftInput: "draft text should not rebuild footer",
		Buttons: []ActionButton{
			{ID: DetailActionCancel, ActionID: DetailActionCancel, Kind: DetailActionCancel, Label: "取消运行", Disabled: true, Reason: "运行中"},
			{ID: DetailActionFinish, ActionID: DetailActionFinish, Kind: DetailActionFinish, Label: "完成本次运行"},
		},
	}
	base := m3FooterActionsSignature(v)
	v.DraftInput = "changed draft"
	if got := m3FooterActionsSignature(v); got != base {
		t.Fatalf("草稿变化不得改变 footer 签名（否则输入时重建按钮）: base=%s got=%s", base, got)
	}
	v.Notice = "unrelated notice"
	if got := m3FooterActionsSignature(v); got != base {
		t.Fatalf("无关 notice 变化不得改变 footer 签名: base=%s got=%s", base, got)
	}
	changed := v
	changed.Buttons = append([]ActionButton(nil), v.Buttons...)
	changed.Buttons[1].Disabled = true
	changed.Buttons[1].Reason = "仍有在飞步骤，不能结束"
	if got := m3FooterActionsSignature(changed); got == base {
		t.Fatalf("完成按钮 禁用/原因 变化必须改变 footer 签名: %s", got)
	}
	disabledOnly := v
	disabledOnly.Buttons = append([]ActionButton(nil), v.Buttons...)
	disabledOnly.Buttons[1].Disabled = true
	if got := m3FooterActionsSignature(disabledOnly); got == base {
		t.Fatalf("完成按钮仅 Disabled 变化必须改变 footer 签名: %s", got)
	}
	reasonOnly := v
	reasonOnly.Buttons = append([]ActionButton(nil), v.Buttons...)
	reasonOnly.Buttons[1].Reason = "仅原因变化"
	if got := m3FooterActionsSignature(reasonOnly); got == base {
		t.Fatalf("完成按钮仅 Reason 变化必须改变 footer 签名: %s", got)
	}
	removed := v
	removed.Buttons = removed.Buttons[:1]
	if got := m3FooterActionsSignature(removed); got == base {
		t.Fatalf("完成按钮存在/移除变化必须改变 footer 签名: %s", got)
	}
	cancelEnabled := v
	cancelEnabled.Buttons = append([]ActionButton(nil), v.Buttons...)
	cancelEnabled.Buttons[0].Disabled = false
	if got := m3FooterActionsSignature(cancelEnabled); got == base {
		t.Fatalf("取消按钮仅 Disabled 变化必须改变 footer 签名: %s", got)
	}
	cancelChanged := v
	cancelChanged.Buttons = append([]ActionButton(nil), v.Buttons...)
	cancelChanged.Buttons[0].Reason = "另一个真实原因"
	if got := m3FooterActionsSignature(cancelChanged); got == base {
		t.Fatalf("取消按钮原因变化必须改变 footer 签名: %s", got)
	}
}
