package ui

import (
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestConsoleRoleTeamHeaderAlignsNewButtonRightOnWideViewports 固化 Round110 B2 的角色团队首行布局：
// 1584/1280/1024 宽窗下说明与“新建自定义角色”须同一行、按钮右对齐在内容右缘附近且不重叠；
// 640 非目标视口允许 Wrap（由 reviewer 探针覆盖，不在本测断言）。只测几何，不改业务。
func TestConsoleRoleTeamHeaderAlignsNewButtonRightOnWideViewports(t *testing.T) {
	const intro = "每个角色可配多个成员与实例；模板保存只影响后续新建会话，不改已冻结会话与旧 run。"
	for _, tc := range []struct {
		w, h float32
	}{{1584, 1067}, {1280, 800}, {1024, 768}} {
		fake := &m3FakeEngine{proj: p7UIProjection(true)}
		c := NewM3Controller(fake)
		tt := myui.NewTester(func() {
			applyConsoleTheme()
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
		}, tc.w, tc.h)
		defer tt.Close()
		tt.Frame()
		note, ok := tt.Find(intro)
		if !ok {
			t.Fatalf("%vx%v 未找到角色团队说明；texts=%v", tc.w, tc.h, tt.Texts())
		}
		btn, ok := tt.Find("新建自定义角色")
		if !ok {
			t.Fatalf("%vx%v 未找到新建自定义角色按钮；texts=%v", tc.w, tc.h, tt.Texts())
		}
		dy := btn.Y - note.Y
		if dy < 0 {
			dy = -dy
		}
		if dy > 12 || btn.X <= note.X {
			t.Fatalf("%vx%v 说明与按钮应同一行且按钮在右侧：note=%+v btn=%+v", tc.w, tc.h, note, btn)
		}
		if btn.X < note.X+note.W {
			t.Fatalf("%vx%v 按钮与说明重叠：note=%+v btn=%+v", tc.w, tc.h, note, btn)
		}
		if rightGap := tc.w - (btn.X + btn.W); rightGap < 0 || rightGap > 40 {
			t.Fatalf("%vx%v 按钮应右对齐内容右缘（gap 0..40）：btn=%+v gap=%.1f", tc.w, tc.h, btn, rightGap)
		}
	}
}
