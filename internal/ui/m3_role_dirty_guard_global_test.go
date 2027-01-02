package ui

import (
	"reflect"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestRound130RoleDirtyDraftGuardsOtherOpenPaths（新 Goal Round9，补全未保存草稿保护）：Round129 只保护
// 同角色重开与内置两视图切换；本轮覆盖仍会静默丢改动的路径：不同角色编辑入口、新建、以及恢复默认。
// 已有未保存草稿时这些操作必须保留原草稿并给出明确 Notice、零命令；显式 Close/取消后仍可正常切换/新建。
func TestRound130RoleDirtyDraftGuardsOtherOpenPaths(t *testing.T) {
	t.Run("custom dirty blocks other role, new and builtin-template opens", func(t *testing.T) {
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
		c := NewM3Controller(eng)
		if err := c.OpenRoleEditor("security"); err != nil {
			t.Fatalf("打开 security 失败：%v", err)
		}
		if err := c.SetRoleDraftField("name", "安全审阅（未保存）"); err != nil {
			t.Fatalf("修改 security 名称失败：%v", err)
		}
		want := *c.View().RoleEdit
		if !want.Dirty || want.Name != "安全审阅（未保存）" {
			t.Fatalf("夹具前提：security 草稿应为 Dirty：%+v", want)
		}

		if err := c.OpenRoleEditor("coder"); err != nil {
			t.Fatalf("切换到其它角色应被本地保护拦下并正常返回：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "未保存的角色草稿") ||
			!strings.Contains(v.Notice, "打开其它角色") {
			t.Fatalf("脏 custom 草稿时打开其它角色应保留原草稿并提示：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if err := c.OpenNewRoleEditor(); err != nil {
			t.Fatalf("新建应被本地保护拦下并正常返回：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "再新建自定义角色") {
			t.Fatalf("脏 custom 草稿时新建应保留原草稿并提示：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if err := c.OpenBuiltinTemplateEditor("coder"); err != nil {
			t.Fatalf("内置模板入口应被本地保护拦下并正常返回：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "未保存的角色草稿") {
			t.Fatalf("脏 custom 草稿时打开内置模板编辑应保留原草稿并提示：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("被拦下的打开/新建/切模板入口全程不得发送命令：%+v", eng.cmds)
		}

		// 显式取消（丢弃草稿）后，既有的不同角色切换恢复正常且是新草稿。
		c.CloseRoleEditor()
		if c.View().RoleEdit != nil {
			t.Fatalf("CloseRoleEditor 后应清除草稿：%+v", c.View().RoleEdit)
		}
		if err := c.OpenRoleEditor("coder"); err != nil {
			t.Fatalf("取消后打开 coder: %v", err)
		}
		if e := c.View().RoleEdit; e == nil || e.RoleID != "coder" || e.Dirty {
			t.Fatalf("取消后打开 coder 应为干净的新草稿：%+v", e)
		}
	})

	t.Run("create dirty blocks switching, restarting, builtin editor and restore", func(t *testing.T) {
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
		c := NewM3Controller(eng)
		if err := c.OpenNewRoleEditor(); err != nil {
			t.Fatalf("打开新建失败：%v", err)
		}
		for field, value := range map[string]string{"role": "newrole", "name": "未保存的新角色", "prompt": "不要丢"} {
			if err := c.SetRoleDraftField(field, value); err != nil {
				t.Fatalf("SetRoleDraftField(%s): %v", field, err)
			}
		}
		if err := c.AddRoleMember(); err != nil {
			t.Fatalf("新建草稿 AddRoleMember: %v", err)
		}
		want := *c.View().RoleEdit
		if !want.Create || !want.Dirty || want.Name != "未保存的新角色" || len(want.Members) != 2 {
			t.Fatalf("夹具前提：新建草稿应为 Dirty 且含 2 成员：%+v", want)
		}

		if err := c.OpenRoleEditor("security"); err != nil {
			t.Fatalf("新建草稿打开角色应被拦下并正常返回：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "未保存的角色草稿") {
			t.Fatalf("脏新建草稿时打开已有角色不得覆盖：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if err := c.OpenNewRoleEditor(); err != nil {
			t.Fatalf("再次新建应被拦下并正常返回：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "再新建自定义角色") {
			t.Fatalf("脏新建草稿再次点新建不得重置为空草稿：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if err := c.OpenBuiltinTemplateEditor("coder"); err != nil {
			t.Fatalf("新建草稿切内置模板应被拦下并正常返回：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "未保存的角色草稿") {
			t.Fatalf("脏新建草稿时打开内置模板编辑不得覆盖：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if err := c.RestoreRoleDefault("coder", ""); err != nil {
			t.Fatalf("新建草稿时恢复默认应被拦下并正常返回：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "未保存的新建角色草稿") {
			t.Fatalf("脏新建草稿时恢复默认不得清草稿/发命令：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("新建草稿保护路径全程不得发送命令：%+v", eng.cmds)
		}

		// 显式取消后重新新建回到默认干净草稿。
		c.CloseRoleEditor()
		if err := c.OpenNewRoleEditor(); err != nil {
			t.Fatalf("取消后重新新建：%v", err)
		}
		if e := c.View().RoleEdit; e == nil || !e.Create || e.Dirty || e.Name != "" || e.RoleID != "" || len(e.Members) != 1 {
			t.Fatalf("取消后重新新建应为干净默认草稿：%+v", e)
		}
	})

	t.Run("builtin dirty blocks switching and new, same-view reclick keeps silently", func(t *testing.T) {
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
		c := NewM3Controller(eng)
		if err := c.OpenRoleEditor("coder"); err != nil {
			t.Fatalf("打开 coder 失败：%v", err)
		}
		if err := c.AddRoleMember(); err != nil {
			t.Fatalf("coder 添加成员失败：%v", err)
		}
		want := *c.View().RoleEdit
		if err := c.OpenRoleEditor("security"); err != nil {
			t.Fatalf("内置脏草稿切其它角色应被拦下并正常返回：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "未保存的角色草稿") {
			t.Fatalf("内置脏草稿时打开其它角色应保留原草稿并提示：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if err := c.OpenNewRoleEditor(); err != nil {
			t.Fatalf("内置脏草稿新建应被拦下并正常返回：%v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "再新建自定义角色") {
			t.Fatalf("内置脏草稿时新建应保留原草稿并提示：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		// 同一编辑器再次点击是重滚/继续编辑，不是冲突：保留草稿并清掉上一次拦下提示。
		if err := c.OpenRoleEditor("coder"); err != nil {
			t.Fatalf("同视图重击 coder: %v", err)
		}
		if v := c.View(); v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || v.Notice != "" {
			t.Fatalf("同视图重击应保留脏草稿并清旧冲突提示：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("内置脏草稿保护/同视图重击全程不得发送命令：%+v", eng.cmds)
		}
	})
}

// TestRound130RestoreRoleDefaultPreservesDirtyDraft：编辑内置角色（模板或成员视图）未保存时点「恢复默认」，
// 或新建草稿未保存时恢复任一内置默认，都会丢弃/清空草稿：必须拦下、保留草稿、给出 Notice、零命令。
// 编辑其它角色的脏草稿（如 custom security）时恢复内置 coder 默认不会丢该草稿，仍允许发送精确 restore 命令。
func TestRound130RestoreRoleDefaultPreservesDirtyDraft(t *testing.T) {
	t.Run("builtin template dirty", func(t *testing.T) {
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
		c := NewM3Controller(eng)
		if err := c.OpenBuiltinTemplateEditor("coder"); err != nil {
			t.Fatalf("打开内置模板编辑失败：%v", err)
		}
		if err := c.SetRoleDraftField("prompt", "未保存的内置提示词"); err != nil {
			t.Fatalf("修改内置 Prompt 失败：%v", err)
		}
		want := *c.View().RoleEdit
		if err := c.RestoreRoleDefault("coder", ""); err != nil {
			t.Fatalf("脏内置模板恢复默认应被拦下并正常返回：%v", err)
		}
		v := c.View()
		if v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "当前角色有未保存修改") ||
			!strings.Contains(v.Notice, "再恢复默认") {
			t.Fatalf("脏内置模板恢复默认应保留草稿并提示：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("被拦下的恢复默认不得发送 restore 命令：%+v", eng.cmds)
		}
	})

	t.Run("builtin member dirty", func(t *testing.T) {
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
		c := NewM3Controller(eng)
		if err := c.OpenRoleEditor("coder"); err != nil {
			t.Fatalf("打开 coder 成员编辑失败：%v", err)
		}
		if err := c.AddRoleMember(); err != nil {
			t.Fatalf("添加成员失败：%v", err)
		}
		want := *c.View().RoleEdit
		if err := c.RestoreRoleDefault("coder", ""); err != nil {
			t.Fatalf("脏成员草稿恢复默认应被拦下并正常返回：%v", err)
		}
		v := c.View()
		if v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) || !strings.Contains(v.Notice, "当前角色有未保存修改") {
			t.Fatalf("脏成员草稿恢复默认应保留草稿并提示：edit=%+v notice=%q", v.RoleEdit, v.Notice)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("被拦下的恢复默认不得发送 restore 命令：%+v", eng.cmds)
		}
	})

	t.Run("other-role dirty draft does not block restore and survives", func(t *testing.T) {
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
		c := NewM3Controller(eng)
		if err := c.OpenRoleEditor("security"); err != nil {
			t.Fatalf("打开 security 失败：%v", err)
		}
		if err := c.SetRoleDraftField("name", "安全审阅（未保存草稿）"); err != nil {
			t.Fatalf("修改 security 名称失败：%v", err)
		}
		want := *c.View().RoleEdit
		if err := c.RestoreRoleDefault("coder", ""); err != nil {
			t.Fatalf("恢复 coder 默认不应被 security 的脏草稿拦下：%v", err)
		}
		v := c.View()
		if v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, want) {
			t.Fatalf("恢复其它角色默认后 security 脏草稿应原样保留：edit=%+v", v.RoleEdit)
		}
		if got := p7UIHasCmd(eng.cmds, "restore-role-default"); len(got) != 1 || got[0].Fields["role"] != "coder" {
			t.Fatalf("恢复其它角色默认应发送精确 restore coder 命令：%+v", eng.cmds)
		}
	})
}

// TestRound130RoleDockCrossRoleClickKeepsDirtyEditorInView（Tester 1584×1067）：在自定义角色里改了名称
// 未保存，回群聊后再点角色坞的另一个角色：不得切走丢稿；角色面板应重新打开并滚回原脏角色编辑卡（含
// 未保存提示），顶部显示拦下原因 Notice；干净态显示「草稿未改动」，改后显示「未保存修改」，全程零命令。
func TestRound130RoleDockCrossRoleClickKeepsDirtyEditorInView(t *testing.T) {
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

	if err := tt.Click("体验检查（1 个成员）"); err != nil {
		t.Fatalf("从角色坞打开体验检查失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	tt.Frame()
	if !tt.HasText("草稿未改动") || tt.HasText("未保存修改") {
		t.Fatalf("刚打开未改动的草稿应显示干净状态（草稿未改动、未保存修改不出现）：texts=%v", tt.Texts())
	}
	if err := c.SetRoleDraftField("name", "体验检查（未保存草稿）"); err != nil {
		t.Fatalf("修改体验检查名称失败：%v", err)
	}
	bump()
	tt.Frame()
	if !tt.HasText("未保存修改") {
		t.Fatalf("改草稿后应显示未保存修改提示：texts=%v", tt.Texts())
	}

	// 回群聊（草稿仍在），再点角色坞的另一个角色：应被拦下并回到仍打开的体验检查编辑器。
	if err := tt.Click("群聊"); err != nil {
		t.Fatalf("返回群聊失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	if err := tt.Click("代码编写者（1 个成员）"); err != nil {
		t.Fatalf("点击另一个角色坞按钮失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	tt.Frame()
	title, titleOK := tt.Find("编辑自定义角色")
	sendR, sendOK := tt.Find("发送")
	if !titleOK || !sendOK || title.Y < -0.5 || title.Y+title.H > sendR.Y {
		t.Fatalf("跨角色点击被拦下后应滚回原脏角色编辑卡首屏可见：title=%+v found=%v send=%+v found=%v texts=%v", title, titleOK, sendR, sendOK, tt.Texts())
	}
	joined := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(joined, "当前有未保存的角色草稿；请先保存或取消，再打开其它角色") {
		t.Fatalf("角色面板应显示跨角色拦截原因 Notice：texts=%v", tt.Texts())
	}
	if !tt.HasText("未保存修改") {
		t.Fatalf("滚回原编辑卡后未保存提示应可见：texts=%v", tt.Texts())
	}
	e := c.View().RoleEdit
	if e == nil || e.RoleID != "uxcheck" || !e.Custom || !e.Dirty || e.Name != "体验检查（未保存草稿）" {
		t.Fatalf("跨角色点击不得丢/改原自定义草稿：%+v", e)
	}
	if !strings.Contains(c.View().Notice, "当前有未保存的角色草稿") {
		t.Fatalf("跨角色点击应保留拦截 Notice：%q", c.View().Notice)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("打开/改草稿/跨角色被拦下全程不得发送命令：%+v", eng.cmds)
	}
}

// TestRound130OrphanDirtyDraftRemainsVisibleAndCancellable（reviewer-r130 边界 major）：正在编辑自定义角色
// 且未保存时，若外部投影移除了该角色（如模板被外部删除/来源变化），编辑卡不能因没有匹配角色行而消失；
// 角色面板顶部应保留孤儿编辑卡与「角色已不存在」说明，其它角色入口仍被守卫拦下且原稿不丢，点「取消」
// 后能正常打开其它角色（零命令，保存仍会被后端校验拒绝）。
func TestRound130OrphanDirtyDraftRemainsVisibleAndCancellable(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
	c := NewM3Controller(eng)
	if err := c.OpenRoleEditor("uxcheck"); err != nil {
		t.Fatalf("打开体验检查失败：%v", err)
	}
	if err := c.SetRoleDraftField("name", "体验检查（未保存草稿）"); err != nil {
		t.Fatalf("修改体验检查名称失败：%v", err)
	}
	// 模拟外部投影移除 uxcheck（其它 9 个角色仍在），草稿仍本地保留且 Dirty。
	filtered := make([]RoleTemplateSummary, 0, len(eng.proj.RoleTemplates))
	for _, rt := range eng.proj.RoleTemplates {
		if rt.ID != "uxcheck" {
			filtered = append(filtered, rt)
		}
	}
	eng.proj.RoleTemplates = filtered
	if findRoleTemplateSummary(c.View().RoleTemplates, "uxcheck") != nil || c.View().RoleEdit == nil || !c.View().RoleEdit.Dirty {
		t.Fatalf("夹具前提：投影应移除 uxcheck 而本地脏草稿保留：edit=%+v", c.View().RoleEdit)
	}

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
	if err := tt.Click("管理角色"); err != nil {
		t.Fatalf("进入角色面板失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	tt.Frame()
	joined := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(joined, "角色已不存在") || !strings.Contains(joined, "未保存草稿仍保留在下方") {
		t.Fatalf("孤儿脏草稿应显示角色已不存在说明与脱困指引：texts=%v", tt.Texts())
	}
	title, titleOK := tt.Find("编辑自定义角色")
	sendR, sendOK := tt.Find("发送")
	if !titleOK || !sendOK || title.Y < -0.5 || title.Y+title.H > sendR.Y {
		t.Fatalf("孤儿脏草稿编辑卡应首屏可见：title=%+v found=%v send=%+v found=%v texts=%v", title, titleOK, sendR, sendOK, tt.Texts())
	}
	if !tt.HasText("未保存修改") {
		t.Fatalf("孤儿脏草稿仍应显示未保存修改提示：texts=%v", tt.Texts())
	}

	// 其它角色入口仍被守卫拦下：原孤儿草稿保留并提示先保存/取消（零命令）。
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("孤儿脏草稿打开其它角色应被拦下并正常返回：%v", err)
	}
	e := c.View().RoleEdit
	if e == nil || e.RoleID != "uxcheck" || !e.Dirty || e.Name != "体验检查（未保存草稿）" ||
		!strings.Contains(c.View().Notice, "未保存的角色草稿") {
		t.Fatalf("孤儿脏草稿打开其它角色不得覆盖原稿：edit=%+v notice=%q", e, c.View().Notice)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("进入角色面板/孤儿提示/被拦下打开不得发送命令：%+v", eng.cmds)
	}

	// 孤儿脏草稿同样受取消确认保护：首次「取消」只显示放弃确认并保留草稿；「确认放弃并取消」才清掉
	// 孤儿草稿与拦截 Notice，之后能正常打开其它角色（干净新草稿）。全程零命令。
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("孤儿编辑卡「取消」应可直接点击：%v；texts=%v", err, tt.Texts())
	}
	bump()
	tt.Frame()
	e = c.View().RoleEdit
	if e == nil || e.RoleID != "uxcheck" || !e.Dirty || e.Name != "体验检查（未保存草稿）" {
		t.Fatalf("孤儿脏草稿首次取消不得直接丢弃，应保留等待确认：%+v", e)
	}
	joined = strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"放弃未保存修改？", "确认放弃并取消", "继续编辑"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("孤儿脏草稿取消确认区应显示 %q；texts=%v", want, tt.Texts())
		}
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("孤儿草稿首次取消确认不得发送命令：%+v", eng.cmds)
	}
	p46TesterClickScrolling(t, tt, bump, "确认放弃并取消")
	if c.View().RoleEdit != nil || c.View().Notice != "" {
		t.Fatalf("确认放弃后孤儿草稿与 Notice 应清空：edit=%+v notice=%q", c.View().RoleEdit, c.View().Notice)
	}
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("取消孤儿草稿后打开 coder 失败：%v", err)
	}
	if e := c.View().RoleEdit; e == nil || e.RoleID != "coder" || e.Dirty {
		t.Fatalf("取消孤儿草稿后应能打开其它角色干净草稿：%+v", e)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("孤儿草稿取消/切换全程不得发送命令：%+v", eng.cmds)
	}
}
