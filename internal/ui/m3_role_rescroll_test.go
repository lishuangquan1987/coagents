package ui

import (
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestRound126RoleDockReclickSameRoleScrollsAgain 覆盖 Round124 审核 O-1（Round126 修复）：从角色坞打开某角色编辑后，
// 用户滚到表单下方再点同一个角色坞按钮，应立刻把已打开的编辑卡重新滚回首屏可见；不能因为
// View.RoleEdit 值未变（角色区 DynamicOn key 不变）而只设置挂起、等下一次草稿变更才滚动。
// 同时验证再次点击不发送命令、重新打开草稿且仍只有该角色编辑。
func TestRound126RoleDockReclickSameRoleScrollsAgain(t *testing.T) {
	cases := []struct {
		name      string
		dockLabel string
		title     string
		roleID    string
		custom    bool
	}{
		{name: "custom-role", dockLabel: "体验检查（1 个成员）", title: "编辑自定义角色", roleID: "uxcheck", custom: true},
		{name: "builtin-member-editor", dockLabel: "代码编写者（1 个成员）", title: "编辑成员 · 代码编写者（coder）", roleID: "coder", custom: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
			c := NewM3Controller(eng)
			c.SetWindowWidth(1584)
			rev := myui.NewSignal(0)
			tt := myui.NewTester(func() {
				applyConsoleTheme()
				renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
			}, 1584, 1067)
			defer tt.Close()
			tt.Frame()
			bump := func() {
				rev.Update(func(n int) int { return n + 1 })
				tt.Frame()
			}

			// 第一次从角色坞打开：既有 Round124 自动滚动应让标题在首屏顶部。
			if err := tt.Click(tc.dockLabel); err != nil {
				t.Fatalf("第一次点击角色坞 %q 失败：%v；texts=%v", tc.dockLabel, err, tt.Texts())
			}
			bump()
			tt.Frame()
			top, ok := tt.Find(tc.title)
			sendR, sendOK := tt.Find("发送")
			if !ok || !sendOK || top.Y < 0 || top.Y+top.H > sendR.Y {
				t.Fatalf("第一次打开后 %q 应首屏可见：title=%+v found=%v send=%+v sendFound=%v texts=%v", tc.title, top, ok, sendR, sendOK, tt.Texts())
			}
			if e := c.View().RoleEdit; e == nil || e.RoleID != tc.roleID || e.Custom != tc.custom || e.Create {
				t.Fatalf("第一次打开后 RoleEdit 不符：%+v", e)
			}

			// 用户滚到表单下方，标题离开顶部。
			tt.Scroll(myui.Point{X: 700, Y: 300}, 0, -300)
			tt.Frame()
			moved, ok := tt.Find(tc.title)
			if !ok || moved.Y <= top.Y+20 {
				t.Fatalf("测试应滚动离开编辑卡顶部：top=%+v moved=%+v found=%v", top, moved, ok)
			}

			// 不修改任何草稿/视图数据，再次点击同一个角色坞按钮：必须立刻重新滚回顶部。
			if err := tt.Click(tc.dockLabel); err != nil {
				t.Fatalf("再次点击同一角色坞 %q 失败：%v；texts=%v", tc.dockLabel, err, tt.Texts())
			}
			// 关键：不调用 bump()（不递增外层 rev）；仅推进渲染帧让响应式 scrollEpoch Signal 触发角色区
			// 重算与下一帧 ScrollIntoView。若代次是普通字段/依赖 rev tick，这里会保持 moved 位置而失败。
			tt.Frame()
			tt.Frame()
			restored, ok := tt.Find(tc.title)
			sendR, sendOK = tt.Find("发送")
			if !ok || !sendOK {
				t.Fatalf("再次点击后应仍显示 %q 与固定发送区：found=%v sendFound=%v", tc.title, ok, sendOK)
			}
			if restored.Y < -0.5 || restored.Y > top.Y+3 || restored.Y+restored.H > sendR.Y {
				t.Fatalf("再次点击同一角色坞后编辑卡应立即回到首屏顶部（不能等下一次草稿变更）：before=%+v moved=%+v restored=%+v send=%+v", top, moved, restored, sendR)
			}
			cancelR, cancelOK := tt.Find("取消")
			if !cancelOK || cancelR.Y < 0 || cancelR.Y+cancelR.H > sendR.Y {
				t.Fatalf("重新滚回顶部后顶部主操作「取消」应首屏可见：cancel=%+v found=%v send=%+v", cancelR, cancelOK, sendR)
			}
			if e := c.View().RoleEdit; e == nil || e.RoleID != tc.roleID || e.Custom != tc.custom || e.Create {
				t.Fatalf("再次点击后应重新打开同一角色草稿：%+v", e)
			}
			if len(eng.cmds) != 0 {
				t.Fatalf("打开/滚动/再次打开均不得发送命令：%+v", eng.cmds)
			}

			// 回到顶部后可直接点顶部取消（仍是同一个编辑）。
			if err := tt.Click("取消"); err != nil {
				t.Fatalf("重新滚回顶部后应可直接点击取消：%v；texts=%v", err, tt.Texts())
			}
			bump()
			if c.View().RoleEdit != nil {
				t.Fatalf("取消后应关闭角色编辑草稿：%+v", c.View().RoleEdit)
			}
			if len(eng.cmds) != 0 {
				t.Fatalf("取消不得发送任何命令：%+v", eng.cmds)
			}
		})
	}
}
