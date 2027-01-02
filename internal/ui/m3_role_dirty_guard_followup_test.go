package ui

import (
	"reflect"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestRound131DirtyDraftConflictPrecedesTargetValidation（Round10，收尾 Round130 评审 Minor①）：Dirty 守卫
// 必须先于目标存在/模板错误/能力校验——脏草稿点已消失或加载失败的目标，也应优先说明未保存草稿仍保留、
// 清掉旧待确认删除与旧提示，而不是只报目标错误（旧待确认删除残留/Notice 与真实可继续状态不一致）。
func TestRound131DirtyDraftConflictPrecedesTargetValidation(t *testing.T) {
	t.Run("custom dirty: missing and error targets keep draft and clear stale delete", func(t *testing.T) {
		proj := round124RoleProjection()
		for i := range proj.RoleTemplates {
			if proj.RoleTemplates[i].ID == "audit" {
				proj.RoleTemplates[i].Error = "模拟模板加载失败"
			}
		}
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: proj}}
		c := NewM3Controller(eng)
		if err := c.OpenRoleEditor("security"); err != nil {
			t.Fatalf("打开 security 失败：%v", err)
		}
		if err := c.SetRoleDraftField("name", "安全审阅（未保存）"); err != nil {
			t.Fatalf("修改 security 名称失败：%v", err)
		}
		want := *c.View().RoleEdit
		// 先留下一个同目标待确认删除与旧错误提示，验证被拦下的打开会清掉它们。
		if err := c.RequestDeleteCustomRole("security"); err != nil || c.View().RoleDelete == nil {
			t.Fatalf("夹具前提：应能留下待确认删除：err=%v delete=%+v", err, c.View().RoleDelete)
		}

		// 已消失目标（不在投影）：旧实现先报“未找到角色模板”，不清待确认删除；新实现优先给出未保存草稿说明。
		if err := c.OpenRoleEditor("ghost"); err != nil {
			t.Fatalf("脏草稿点消失目标应被本地守卫拦下并正常返回：%v", err)
		}
		v := c.View()
		if v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || v.RoleDelete != nil ||
			!strings.Contains(v.Notice, "未保存的角色草稿") || !strings.Contains(v.Notice, "打开其它角色") ||
			strings.Contains(v.Notice, "未找到角色模板") {
			t.Fatalf("脏草稿点消失目标应优先说明未保存并清旧 pending：edit=%+v delete=%+v notice=%q", v.RoleEdit, v.RoleDelete, v.Notice)
		}

		// 加载失败目标（投影中 Error 行）：同样不得让目标错误盖过“脏草稿已保留”的真实状态。
		if err := c.RequestDeleteCustomRole("security"); err != nil || c.View().RoleDelete == nil {
			t.Fatalf("夹具前提2：应能再次留下待确认删除：err=%v delete=%+v", err, c.View().RoleDelete)
		}
		if err := c.OpenRoleEditor("audit"); err != nil {
			t.Fatalf("脏草稿点错误目标应被本地守卫拦下并正常返回：%v", err)
		}
		v = c.View()
		if v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || v.RoleDelete != nil ||
			!strings.Contains(v.Notice, "未保存的角色草稿") || strings.Contains(v.Notice, "模板加载失败") {
			t.Fatalf("脏草稿点错误目标应优先说明未保存并清旧 pending：edit=%+v delete=%+v notice=%q", v.RoleEdit, v.RoleDelete, v.Notice)
		}

		// 内置模板入口点消失/错误目标也先走脏草稿保护；新建入口同样保留原稿并给出新建冲突理由。
		if err := c.OpenBuiltinTemplateEditor("ghost"); err != nil {
			t.Fatalf("脏草稿切内置模板消失目标应被拦下：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "未保存的角色草稿") ||
			strings.Contains(v.Notice, "未找到角色模板") {
			t.Fatalf("脏草稿切内置模板消失目标应优先说明未保存：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if err := c.OpenBuiltinTemplateEditor("audit"); err != nil {
			t.Fatalf("脏草稿切内置模板错误目标应被拦下：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "未保存的角色草稿") ||
			strings.Contains(v.Notice, "模板加载失败") {
			t.Fatalf("脏草稿切内置模板错误目标应优先说明未保存：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if err := c.OpenNewRoleEditor(); err != nil {
			t.Fatalf("脏草稿新建应被拦下：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "再新建自定义角色") {
			t.Fatalf("脏草稿新建应保留原稿并提示新建冲突：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("上述被拦下的打开/切换/新建全程不得发送命令：%+v", eng.cmds)
		}
	})

	t.Run("dirty create: missing targets still get unsaved-draft notice", func(t *testing.T) {
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
		c := NewM3Controller(eng)
		if err := c.OpenNewRoleEditor(); err != nil {
			t.Fatalf("打开新建失败：%v", err)
		}
		if err := c.SetRoleDraftField("name", "未保存的新角色"); err != nil {
			t.Fatalf("修改新建名称失败：%v", err)
		}
		want := *c.View().RoleEdit
		if err := c.OpenRoleEditor("ghost"); err != nil {
			t.Fatalf("脏新建草稿点消失角色应被拦下：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "未保存的角色草稿") ||
			strings.Contains(v.Notice, "未找到角色模板") {
			t.Fatalf("脏新建草稿点消失角色应优先说明未保存：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if err := c.OpenBuiltinTemplateEditor("ghost"); err != nil {
			t.Fatalf("脏新建草稿点消失内置角色应被拦下：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "未保存的角色草稿") ||
			strings.Contains(v.Notice, "未找到角色模板") {
			t.Fatalf("脏新建草稿点消失内置角色应优先说明未保存：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("脏新建草稿保护路径不得发送命令：%+v", eng.cmds)
		}
	})

	t.Run("restore default: same-role dirty precedence over target error; other-role dirty still validates target", func(t *testing.T) {
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
		c := NewM3Controller(eng)
		if err := c.OpenBuiltinTemplateEditor("coder"); err != nil {
			t.Fatalf("打开内置 coder 模板编辑失败：%v", err)
		}
		if err := c.SetRoleDraftField("prompt", "未保存的内置提示词"); err != nil {
			t.Fatalf("修改内置 Prompt 失败：%v", err)
		}
		want := *c.View().RoleEdit
		// 让 coder 投影变为加载失败：同角色脏草稿的恢复默认应先说明未保存，而不是目标模板错误。
		for i := range eng.proj.RoleTemplates {
			if eng.proj.RoleTemplates[i].ID == "coder" {
				eng.proj.RoleTemplates[i].Error = "模拟内置模板加载失败"
			}
		}
		if err := c.RestoreRoleDefault("coder", ""); err != nil {
			t.Fatalf("脏同角色恢复对应被拦下并正常返回：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "当前角色有未保存修改") ||
			strings.Contains(v.Notice, "模板加载失败") {
			t.Fatalf("同角色脏草稿应优先说明未保存再恢复默认：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("被拦下的恢复默认不得发送命令：%+v", eng.cmds)
		}

		// 编辑其它角色（custom security）脏草稿时，恢复默认不会因该草稿被拦，仍按目标真实状态校验：
		// 目标不存在 → 报未找到角色模板、零命令、security 草稿保留（旧实现/本轮均不应丢稿）。
		c.CloseRoleEditor()
		if err := c.OpenRoleEditor("security"); err != nil {
			t.Fatalf("打开 security 失败：%v", err)
		}
		if err := c.SetRoleDraftField("name", "安全审阅（未保存）"); err != nil {
			t.Fatalf("修改 security 名称失败：%v", err)
		}
		wantSec := *c.View().RoleEdit
		err := c.RestoreRoleDefault("ghost", "")
		if err == nil || !strings.Contains(err.Error(), "未找到角色模板") {
			t.Fatalf("其它角色脏草稿时恢复默认仍应校验目标存在性：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, wantSec) || !strings.Contains(v.Notice, "未找到角色模板") ||
			!strings.Contains(v.Notice, "ghost") || len(eng.cmds) != 0 {
			t.Fatalf("目标缺失拒绝不得丢其它角色草稿/发命令：edit=%+v notice=%q cmds=%+v", v.RoleEdit, v.Notice, eng.cmds)
		}
	})
}

// TestRound131RoleSignalsEffectiveScrollTargetUsesLiveView（Round10，收尾 Round130 评审 Minor②）：
// 角色行/新建/恢复回调由渲染时的 v 闭包构成，草稿在未刷新前变脏时旧 v 仍是干净的；Tester 模拟“脏草稿尚未
// 刷新一帧”时点击角色行「编辑成员」与「新建自定义角色」：守卫拦下后都应滚回原 uxcheck 编辑卡（而非留在
// 被拒目标），与实时 snapshot 的 dock 场景一致；这是旧实现只改 dock 时会失败的路径。
func TestRound131RoleSignalsEffectiveScrollTargetUsesLiveView(t *testing.T) {
	newTester := func(t *testing.T) (*m3RoleCreateFake, *M3Controller, *myui.Tester, func()) {
		t.Helper()
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
		c := NewM3Controller(eng)
		c.SetWindowWidth(1584)
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			applyConsoleTheme()
			renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
		}, 1584, 1067)
		t.Cleanup(tt.Close)
		tt.Frame()
		bump := func() {
			rev.Update(func(n int) int { return n + 1 })
			tt.Frame()
		}
		return eng, c, tt, bump
	}

	t.Run("stale role-row edit-member click scrolls back to dirty editor", func(t *testing.T) {
		eng, c, tt, bump := newTester(t)
		if err := tt.Click("体验检查（1 个成员）"); err != nil {
			t.Fatalf("从角色坞打开体验检查失败：%v；texts=%v", err, tt.Texts())
		}
		bump()
		tt.Frame()
		// 草稿变脏但不 bump：控件树仍是干净渲染时的回调闭包（旧 v 为干净草稿）。
		if err := c.SetRoleDraftField("name", "体验检查（未保存草稿）"); err != nil {
			t.Fatalf("修改体验检查名称失败：%v", err)
		}
		// 向上滚到其它角色行的「编辑成员」可见并点击；该回调由旧渲染闭包生成。
		p46TesterClickScrolling(t, tt, bump, "编辑成员")
		tt.Frame()
		tt.Frame()
		bump()
		tt.Frame()
		title, ok := tt.Find("编辑自定义角色")
		sendR, sendOK := tt.Find("发送")
		if !ok || !sendOK || title.Y < -0.5 || title.Y+title.H > sendR.Y {
			t.Fatalf("脏草稿未刷新时点角色行编辑成员被拦下后应滚回原 uxcheck 编辑卡：title=%+v found=%v send=%+v found=%v texts=%v", title, ok, sendR, sendOK, tt.Texts())
		}
		if !strings.Contains(c.View().Notice, "当前有未保存的角色草稿") || !tt.HasText("未保存修改") {
			t.Fatalf("应保留拦截 Notice 与未保存提示：notice=%q texts=%v", c.View().Notice, tt.Texts())
		}
		if e := c.View().RoleEdit; e == nil || e.RoleID != "uxcheck" || !e.Dirty || e.Name != "体验检查（未保存草稿）" {
			t.Fatalf("角色行入口被拦下不得覆盖原 uxcheck 草稿：%+v", e)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("打开/脏草稿/被拦下全程不得发送命令：%+v", eng.cmds)
		}
	})

	t.Run("stale new-role click scrolls back to dirty editor", func(t *testing.T) {
		eng, c, tt, bump := newTester(t)
		if err := tt.Click("体验检查（1 个成员）"); err != nil {
			t.Fatalf("从角色坞打开体验检查失败：%v；texts=%v", err, tt.Texts())
		}
		bump()
		tt.Frame()
		// 不 bump 地弄脏草稿：下面「新建自定义角色」按钮仍是干净渲染时的旧闭包 v。
		if err := c.SetRoleDraftField("name", "体验检查（未保存草稿）"); err != nil {
			t.Fatalf("修改体验检查名称失败：%v", err)
		}
		// 滚动到顶部「新建自定义角色」按钮可见（只 Frame，不 bump，不刷新旧闭包）。
		visible := false
		for i := 0; i < 80; i++ {
			r, ok := tt.Find("新建自定义角色")
			if ok && r.Y >= 80 && r.Y+r.H <= 900 {
				visible = true
				break
			}
			delta := float32(300)
			if ok && r.Y < 80 {
				delta = -120
			} else if ok && r.Y > 600 {
				delta = 200
			}
			tt.Scroll(myui.Point{X: 700, Y: 300}, 0, delta)
			tt.Frame()
		}
		if !visible {
			t.Fatalf("应能滚动到新建自定义角色按钮：texts=%v", tt.Texts())
		}
		if err := tt.Click("新建自定义角色"); err != nil {
			t.Fatalf("点击新建自定义角色失败：%v；texts=%v", err, tt.Texts())
		}
		bump()
		tt.Frame()
		tt.Frame()
		title, ok := tt.Find("编辑自定义角色")
		sendR, sendOK := tt.Find("发送")
		if !ok || !sendOK || title.Y < -0.5 || title.Y+title.H > sendR.Y {
			t.Fatalf("脏草稿未刷新时点新建被拦下后应滚回原 uxcheck 编辑卡：title=%+v found=%v send=%+v found=%v texts=%v", title, ok, sendR, sendOK, tt.Texts())
		}
		if !strings.Contains(c.View().Notice, "再新建自定义角色") {
			t.Fatalf("新建被拦下应给出新建冲突 Notice：%q", c.View().Notice)
		}
		if e := c.View().RoleEdit; e == nil || e.Create || e.RoleID != "uxcheck" || !e.Dirty || e.Name != "体验检查（未保存草稿）" {
			t.Fatalf("新建被拦下不得替换原 uxcheck 草稿：%+v", e)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("打开/脏草稿/新建被拦下全程不得发送命令：%+v", eng.cmds)
		}
	})
}
