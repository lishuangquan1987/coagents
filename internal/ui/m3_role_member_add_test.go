package ui

import (
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestRound127RoleMemberAddVisibleFirstScreen（Round6/7 UX）：新建自定义角色、编辑自定义角色、编辑内置角色成员
// 三类表单在 1584×1067 首屏都能直接点「添加成员」追加成员（零命令）。最终 Round128 布局：新建/自定义长表单
// 的添加按钮固定在顶部主操作条下方（不依赖下方成员区/角色坞高度）；内置成员短表单的添加按钮在成员区标题行。
// 长表单成员区仍排在高级字段（schema/owns）之前。旧代码中 custom/create 的高级字段先于成员区、添加成员在
// 表单底部（4 成员时首屏不可达），红测成立。
func TestRound127RoleMemberAddVisibleFirstScreen(t *testing.T) {
	cases := []struct {
		name         string
		open         func(t *testing.T, tt *myui.Tester, c *M3Controller, bump func())
		wantTitle    string
		custom       bool
		checkAdv     bool
		extraMembers int
	}{
		{
			name: "edit-custom-role",
			open: func(t *testing.T, tt *myui.Tester, c *M3Controller, bump func()) {
				if err := tt.Click("体验检查（4 个成员）"); err != nil {
					t.Fatalf("从角色坞打开体验检查失败：%v；texts=%v", err, tt.Texts())
				}
				bump()
			},
			wantTitle: "编辑自定义角色", custom: true, checkAdv: true, extraMembers: 3,
		},
		{
			name: "create-custom-role",
			open: func(t *testing.T, tt *myui.Tester, c *M3Controller, bump func()) {
				round123OpenRolesPanel(t, tt, bump)
				if err := tt.Click("新建自定义角色"); err != nil {
					t.Fatalf("点击新建自定义角色失败：%v；texts=%v", err, tt.Texts())
				}
				bump()
			},
			wantTitle: "新建自定义角色", checkAdv: true,
		},
		{
			name: "edit-builtin-member-editor",
			open: func(t *testing.T, tt *myui.Tester, c *M3Controller, bump func()) {
				if err := tt.Click("代码编写者（1 个成员）"); err != nil {
					t.Fatalf("从角色坞打开代码编写者成员编辑失败：%v；texts=%v", err, tt.Texts())
				}
				bump()
			},
			wantTitle: "编辑成员 · 代码编写者（coder）", custom: false, checkAdv: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proj := round124RoleProjection()
			if tc.extraMembers > 0 {
				// 再给体验检查追加 3 个成员（共 4 行）：旧布局中「添加成员」在高级字段+全部成员行之后，
				// 首屏不可达；最终布局 Add 固定在长表单顶部主操作条下方（成员区仍先于高级字段），4 行成员时仍首屏可见。
				for i := range proj.RoleTemplates {
					if proj.RoleTemplates[i].ID != "uxcheck" {
						continue
					}
					for j := 0; j < tc.extraMembers; j++ {
						id := "member" + string(rune('2'+j))
						proj.RoleTemplates[i].Members = append(proj.RoleTemplates[i].Members, RoleMemberSummary{
							LocalID: id, MemberID: "uxcheck." + id, AgentID: "dsh-a", ModelMode: "follow",
						})
					}
				}
			}
			eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: proj}}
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
			tc.open(t, tt, c, bump)
			tt.Frame()
			e := c.View().RoleEdit
			if e == nil || e.Create != (tc.wantTitle == "新建自定义角色") || e.Custom != tc.custom {
				t.Fatalf("打开后草稿不符：%+v", e)
			}
			titleR, ok := tt.Find(tc.wantTitle)
			sendR, sendOK := tt.Find("发送")
			addR, addOK := tt.Find("添加成员")
			if !ok || !sendOK || !addOK {
				t.Fatalf("首屏应有标题/发送/添加成员：title=%+v(%v) send=%+v(%v) add=%+v(%v) texts=%v", titleR, ok, sendR, sendOK, addR, addOK, tt.Texts())
			}
			if titleR.Y < 0 || titleR.Y+titleR.H > sendR.Y {
				t.Fatalf("编辑标题应在首屏：title=%+v send=%+v", titleR, sendR)
			}
			if addR.Y < 0 || addR.Y+addR.H > sendR.Y {
				t.Fatalf("%s：「添加成员」入口应首屏可见（长表单在顶部主操作条下方、内置成员在标题行；在固定发送区之上），不需要滚到高级字段/成员列表/表单底部：add=%+v send=%+v texts=%v", tc.name, addR, sendR, tt.Texts())
			}
			if tc.checkAdv {
				if scopeR, scopeOK := tt.Find("保存范围"); !scopeOK || scopeR.Y >= addR.Y {
					t.Fatalf("%s：顶部保存范围应仍在「添加成员」入口之前：scope=%+v(%v) add=%+v", tc.name, scopeR, scopeOK, addR)
				}
				if schemaR, schemaOK := tt.Find("输出 Schema"); !schemaOK || addR.Y >= schemaR.Y {
					t.Fatalf("%s：成员区（标题/成员行）仍应先于高级字段（输出 Schema），先配置成员再调整高级字段：add=%+v schema=%+v(%v) texts=%v", tc.name, addR, schemaR, schemaOK, tt.Texts())
				}
			}
			before := len(e.Members)
			if err := tt.Click("添加成员"); err != nil {
				t.Fatalf("%s：首屏直接点击添加成员失败：%v；texts=%v", tc.name, err, tt.Texts())
			}
			bump()
			tt.Frame()
			ne := c.View().RoleEdit
			if ne == nil || len(ne.Members) != before+1 {
				t.Fatalf("%s：添加成员后草稿应多一行（%d→%d）：%+v", tc.name, before, before+1, ne)
			}
			if len(eng.cmds) != 0 {
				t.Fatalf("%s：添加成员只改本地草稿，不得发命令：%+v", tc.name, eng.cmds)
			}
		})
	}
}
