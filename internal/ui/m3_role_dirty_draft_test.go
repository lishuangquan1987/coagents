package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestRound129RoleDockReclickPreservesDirtyDraft（新 Goal Round8，角色配置 UX 续修）：用户已在角色编辑器里
// 改动但尚未保存时，从底部角色坞再次点击同一个角色，不得静默重建草稿丢弃输入；应保留草稿、重新滚回
// 编辑卡顶部，并显示「未保存修改」提示。全程零命令。覆盖自定义角色完整编辑器与内置 coder 成员编辑器。
func TestRound129RoleDockReclickPreservesDirtyDraft(t *testing.T) {
	cases := []struct {
		name       string
		dockLabel  string
		title      string
		roleID     string
		custom     bool
		makeDirty  func(t *testing.T, c *M3Controller)
		checkDraft func(t *testing.T, c *M3Controller, eng *m3RoleCreateFake)
	}{
		{
			name:      "custom-role",
			dockLabel: "体验检查（1 个成员）",
			title:     "编辑自定义角色",
			roleID:    "uxcheck",
			custom:    true,
			makeDirty: func(t *testing.T, c *M3Controller) {
				if err := c.SetRoleDraftField("name", "体验检查（未保存草稿）"); err != nil {
					t.Fatalf("修改自定义角色名称失败：%v", err)
				}
			},
			checkDraft: func(t *testing.T, c *M3Controller, _ *m3RoleCreateFake) {
				e := c.View().RoleEdit
				if e == nil || e.RoleID != "uxcheck" || !e.Custom || !e.Dirty || e.Name != "体验检查（未保存草稿）" {
					t.Fatalf("再次点击同一自定义角色应保留未保存草稿与名称：%+v", e)
				}
			},
		},
		{
			name:      "builtin-member-editor",
			dockLabel: "代码编写者（1 个成员）",
			title:     "编辑成员 · 代码编写者（coder）",
			roleID:    "coder",
			custom:    false,
			makeDirty: func(t *testing.T, c *M3Controller) {
				if err := c.AddRoleMember(); err != nil {
					t.Fatalf("内置成员编辑添加成员失败：%v", err)
				}
			},
			checkDraft: func(t *testing.T, c *M3Controller, _ *m3RoleCreateFake) {
				e := c.View().RoleEdit
				if e == nil || e.RoleID != "coder" || e.Custom || e.BuiltinTemplate || !e.Dirty || len(e.Members) != 2 {
					t.Fatalf("再次点击同一内置成员编辑器应保留新增的成员行：%+v", e)
				}
			},
		},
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

			if err := tt.Click(tc.dockLabel); err != nil {
				t.Fatalf("首次从角色坞打开 %q 失败：%v；texts=%v", tc.dockLabel, err, tt.Texts())
			}
			bump()
			tt.Frame()
			top, ok := tt.Find(tc.title)
			if !ok || top.Y < 0 {
				t.Fatalf("首次打开后编辑标题应首屏可见：top=%+v found=%v texts=%v", top, ok, tt.Texts())
			}

			// 不保存，直接修改草稿，触发「未保存修改」提示。
			tc.makeDirty(t, c)
			bump()
			tt.Frame()
			dirtyTag, dirtyOK := tt.Find("未保存修改")
			sendR, sendOK := tt.Find("发送")
			if !dirtyOK || !sendOK || dirtyTag.Y < 0 || dirtyTag.Y+dirtyTag.H > sendR.Y {
				// 先不用 Fatal：继续走「滚下去再点同一角色」，确保红测也能暴露旧实现静默重建草稿。
				t.Errorf("草稿改动后编辑卡顶部应显示未保存修改提示：tag=%+v found=%v send=%+v found=%v texts=%v", dirtyTag, dirtyOK, sendR, sendOK, tt.Texts())
			}

			// 模拟用户滚到表单下方，再次点击同一个角色坞按钮：只能重滚，不能重建覆盖脏草稿。
			tt.Scroll(myui.Point{X: 700, Y: 300}, 0, -300)
			tt.Frame()
			moved, movedOK := tt.Find(tc.title)
			if !movedOK || moved.Y <= top.Y+20 {
				t.Fatalf("测试应滚动离开编辑卡顶部：top=%+v moved=%+v found=%v", top, moved, movedOK)
			}
			if err := tt.Click(tc.dockLabel); err != nil {
				t.Fatalf("脏草稿时再次点击同一角色坞 %q 失败：%v；texts=%v", tc.dockLabel, err, tt.Texts())
			}
			tt.Frame()
			tt.Frame()
			restored, restoredOK := tt.Find(tc.title)
			if !restoredOK || restored.Y < -0.5 || restored.Y > top.Y+3 {
				t.Fatalf("脏草稿时再次点击同一角色坞后编辑卡应重新滚回首屏顶部：top=%+v moved=%+v restored=%+v found=%v", top, moved, restored, restoredOK)
			}
			if !tt.HasText("未保存修改") {
				t.Errorf("重新滚回后仍未保存提示应继续可见；texts=%v", tt.Texts())
			}
			tc.checkDraft(t, c, eng)
			if len(eng.cmds) != 0 {
				t.Fatalf("打开/编辑/再次点击保留草稿全程不得发送命令：%+v", eng.cmds)
			}
		})
	}
}

// TestRound129RoleEditSwitchPreservesDirtyDraft：同一内置角色在「内置角色编辑器」与「成员编辑器」两种视图间
// 切换时，若当前草稿未保存，也不得静默覆盖：保留原草稿并给出先保存/取消的 Notice；关闭草稿后重新打开
// 才回到投影默认（Dirty=false）。全部零命令。
func TestRound129RoleEditSwitchPreservesDirtyDraft(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
	c := NewM3Controller(eng)
	if err := c.OpenBuiltinTemplateEditor("coder"); err != nil {
		t.Fatalf("打开内置角色编辑器失败：%v", err)
	}
	if err := c.SetRoleDraftField("prompt", "未保存的内置提示词"); err != nil {
		t.Fatalf("修改内置角色 Prompt 失败：%v", err)
	}
	// 此时从角色坞/「编辑成员」入口打开同角色成员编辑：应保留模板草稿并提示先保存/取消。
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("同角色成员入口应保留草稿并正常返回：%v", err)
	}
	if e := c.View().RoleEdit; e == nil || !e.BuiltinTemplate || !e.Dirty || e.Prompt != "未保存的内置提示词" {
		t.Fatalf("切到成员编辑不得覆盖未保存的内置角色草稿：%+v", e)
	}
	if v := c.View(); !strings.Contains(v.Notice, "未保存的内置角色修改") {
		t.Fatalf("切到成员编辑应提示先保存/取消而非静默丢改动：notice=%q", v.Notice)
	}

	// 取消内置模板草稿后改走成员编辑：新增成员行（Dirty）；再点「编辑角色」打开内置模板编辑器。
	c.CloseRoleEditor()
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("重新打开内置成员编辑失败：%v", err)
	}
	if err := c.AddRoleMember(); err != nil {
		t.Fatalf("内置成员编辑添加成员失败：%v", err)
	}
	if err := c.OpenBuiltinTemplateEditor("coder"); err != nil {
		t.Fatalf("同角色内置模板入口应保留草稿并正常返回：%v", err)
	}
	if e := c.View().RoleEdit; e == nil || e.BuiltinTemplate || !e.Dirty || len(e.Members) != 2 {
		t.Fatalf("切到内置角色编辑不得覆盖未保存的成员草稿：%+v", e)
	}
	if v := c.View(); !strings.Contains(v.Notice, "未保存的成员修改") {
		t.Fatalf("切到内置角色编辑应提示先保存/取消而非静默丢改动：notice=%q", v.Notice)
	}

	// 关闭草稿是明确的丢弃动作：之后重新打开内置模板编辑器应回到投影默认且不脏。
	c.CloseRoleEditor()
	if err := c.OpenBuiltinTemplateEditor("coder"); err != nil {
		t.Fatalf("关闭后重新打开内置模板编辑失败：%v", err)
	}
	e := c.View().RoleEdit
	if e == nil || !e.BuiltinTemplate || e.Dirty || e.Prompt == "未保存的内置提示词" {
		t.Fatalf("关闭草稿后重新打开应回到投影默认（不保留旧输入、Dirty=false）：%+v", e)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("打开/编辑/保留脏草稿/关闭/重开全程不得发送命令：%+v", eng.cmds)
	}
}
