package ui

import (
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestRound128RoleMemberAdd1024CreateClickable（Round7，关闭 Round127 审核 O1）：1024×768 新建自定义角色时，
// 「添加成员」必须完整位于底部角色坞/发送区上方且可直接点击追加成员。使用 10 个角色（round124RoleProjection）
// 让底部角色坞换行变高，覆盖创建首个自定义角色后（4 模板）及 4~10 角色场景；Add 固定在长表单顶部主操作条
// 下方，不随下方成员区内容/角色坞高度失效。
func TestRound128RoleMemberAdd1024CreateClickable(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1024)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	round123OpenRolesPanel(t, tt, bump)
	if err := tt.Click("新建自定义角色"); err != nil {
		t.Fatalf("1024 点击新建自定义角色失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	tt.Frame()
	e := c.View().RoleEdit
	if e == nil || !e.Create || len(e.Members) != 1 {
		t.Fatalf("1024 新建草稿不符：%+v", e)
	}
	addR, addOK := tt.Find("添加成员")
	dockR, dockOK := tt.Find("管理角色")
	sendR, sendOK := tt.Find("发送")
	if !addOK || !dockOK || !sendOK {
		t.Fatalf("1024 新建首屏应显示添加成员/管理角色/发送：add=%+v(%v) dock=%+v(%v) send=%+v(%v) texts=%v", addR, addOK, dockR, dockOK, sendR, sendOK, tt.Texts())
	}
	if addR.Y < 0 || addR.Y+addR.H > dockR.Y || addR.Y+addR.H > sendR.Y {
		t.Fatalf("1024 新建表单「添加成员」应完整位于底部角色坞/发送区上方：add=%+v dock=%+v send=%+v", addR, dockR, sendR)
	}
	if err := tt.Click("添加成员"); err != nil {
		t.Fatalf("1024 新建表单首屏直接点击添加成员应成功（不得被角色坞遮挡）：%v；add=%+v dock=%+v texts=%v", err, addR, dockR, tt.Texts())
	}
	bump()
	tt.Frame()
	ne := c.View().RoleEdit
	if ne == nil || len(ne.Members) != 2 {
		t.Fatalf("1024 新建点击添加成员后草稿应多一行：%+v", ne)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("添加成员只改本地草稿，不得发命令：%+v", eng.cmds)
	}
}
