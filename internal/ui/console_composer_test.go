package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestConsoleComposerHorizontalDockMeasures 固化 Round108 审核 M-2 的收口：输入坞高度回到规格
// 104–120px 目标、多行输入实际高度 ≥72px、发送按钮仍贴底；使用真实 M3 根视图与默认动作装配。
func TestConsoleComposerHorizontalDockMeasures(t *testing.T) {
	_, c := newM3CLIInventoryTestController(DiscoveryProjection{})
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()

	var ta *myui.AccessInfo
	for _, a := range tt.AccessAll() {
		if strings.Contains(a.Placeholder, "输入下一轮指令") {
			cp := a
			ta = &cp
			break
		}
	}
	if ta == nil {
		t.Fatalf("未找到输入框（placeholder 应为空闲提示）；texts=%v", tt.Texts())
	}
	if ta.Bounds.H < 71.5 {
		t.Fatalf("多行输入高度应 ≥72px：got=%.2f", ta.Bounds.H)
	}
	label, ok := tt.Find("发送消息")
	if !ok {
		t.Fatalf("输入坞缺少“发送消息”标签；texts=%v", tt.Texts())
	}
	send, ok := tt.Find("发送")
	if !ok {
		t.Fatalf("输入坞缺少“发送”按钮；texts=%v", tt.Texts())
	}
	// 输入坞底部在主内容 Row 的 padding(12) 之上；顶部是顶行标签上方 PaddingY 3 处。
	dockH := float32(1067-12) - (label.Y - 3)
	if dockH < 103 || dockH > 121 {
		t.Fatalf("输入坞高度应回到 104–120px 目标（±1 舍入）：got %.1fpx (label=%+v textarea=%+v)", dockH, label, ta.Bounds)
	}
	if gap := float32(1067) - (send.Y + send.H); gap < 0 || gap > 60 {
		t.Fatalf("发送按钮应贴底（0..60px）：gap=%.1f rect=%+v", gap, send)
	}
}

// TestConsoleComposerDockAtTargetViewports 固化审核 I-6 的视口口径：
//   - 目标视口 1584×1067 / 1280×800 的空闲、运行中、完成后输入坞均保持 104–120px、输入框 ≥72px、
//     发送贴底，状态提示在 1280 下不换行增高；
//   - 1024×768（非目标视口）遇两段真实禁用原因/运行提示时允许自适应增高（spec §3 已注明目标视口口径；
//     Round109 审核 I-6 后明确口径并补测），但增高有界（≤170px）、输入框仍 ≥72px、发送贴底、不溢出/遮挡。
func TestConsoleComposerDockAtTargetViewports(t *testing.T) {
	measure := func(t *testing.T, w, h float32, run *RunProjection) (dockH, taH, sendGap float32, texts []string) {
		t.Helper()
		fake := newM3FinishRunFake(run)
		c := NewM3Controller(fake)
		tt := myui.NewTester(func() {
			applyConsoleTheme()
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
		}, w, h)
		defer tt.Close()
		tt.Frame()
		label, ok := tt.Find("发送消息")
		if !ok {
			t.Fatalf("%vx%v 输入坞缺少发送消息标签；texts=%v", w, h, tt.Texts())
		}
		send, ok := tt.Find("发送")
		if !ok {
			t.Fatalf("%vx%v 输入坞缺少发送按钮；texts=%v", w, h, tt.Texts())
		}
		var ta *myui.AccessInfo
		for _, a := range tt.AccessAll() {
			if strings.Contains(a.Placeholder, "输入下一轮指令") || strings.Contains(a.Placeholder, "暂不支持追加排队") {
				cp := a
				ta = &cp
				break
			}
		}
		if ta == nil {
			t.Fatalf("%vx%v 未找到输入框；texts=%v", w, h, tt.Texts())
		}
		return (h - 12) - (label.Y - 3), ta.Bounds.H, h - (send.Y + send.H), tt.Texts()
	}
	running := &RunProjection{RunID: "run-1", Status: "running", Model: "m", Driver: "dsh-native", DriverID: "dsh-native",
		CanFinish: false, FinishReason: "仍有排队、运行中或取消中的步骤（queued/running/cancelling），不能结束本次运行"}
	completed := &RunProjection{RunID: "run-2", Status: "completed", Model: "m", Driver: "dsh-native", DriverID: "dsh-native",
		CanFinish: false, FinishReason: "本次运行已完成（finished），不能重复结束"}
	cases := []struct {
		name       string
		w, h       float32
		run        *RunProjection
		targetDock bool
		needle     string
	}{
		{"1584 running", 1584, 1067, running, true, "运行中 · 暂不支持追加排队，请本轮结束后再发送"},
		{"1280 idle", 1280, 800, nil, true, "当前没有正在运行的任务"},
		{"1280 running", 1280, 800, running, true, "完成本次运行禁用：仍有排队、运行中或取消中的步骤（queued/running/cancelling），不能结束本次运行"},
		{"1280 completed", 1280, 800, completed, true, "完成本次运行禁用：本次运行已完成（finished），不能重复结束"},
		{"1024 completed", 1024, 768, completed, false, "取消运行禁用：当前运行状态为 completed（非正在运行），不能取消"},
		{"1024 running", 1024, 768, running, false, "运行中 · 暂不支持追加排队，请本轮结束后再发送"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dockH, taH, sendGap, texts := measure(t, tc.w, tc.h, tc.run)
			if taH < 71.5 {
				t.Fatalf("输入高度应 ≥72px：got %.2f", taH)
			}
			if sendGap < 0 || sendGap > 60 {
				t.Fatalf("发送按钮应贴底 0..60px：gap=%.1f", sendGap)
			}
			if tc.targetDock && (dockH < 103 || dockH > 121) {
				t.Fatalf("目标视口输入坞应保持 104–120px（±1 舍入）：got %.1fpx", dockH)
			}
			if !tc.targetDock && (dockH < 103 || dockH > 170) {
				t.Fatalf("1024 运行态允许自适应增高但不应失控：got %.1fpx", dockH)
			}
			if !strings.Contains(strings.Join(texts, "\n"), tc.needle) {
				t.Fatalf("状态行应保留真实提示 %q；texts=%v", tc.needle, texts)
			}
		})
	}
}
