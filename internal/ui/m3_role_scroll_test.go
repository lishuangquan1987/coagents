package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// round124RoleProjection 在 p7UIProjection 基础上追加七个工作区级自定义角色（审计助手/安全审阅员/巡检/发布/
// 文档/测试/体验检查），目标“体验检查”排在列表末尾（10 个角色），用于验证在长列表底部打开角色编辑时的滚动定位。
func round124RoleProjection() Projection {
	p := p7UIProjection(true)
	for _, rt := range []RoleTemplateSummary{
		{
			ID: "audit", Name: "审计助手", Source: "workspace",
			Prompt: "你是审计助手，请检查操作流程并给出简明结论。",
		},
		{
			ID: "security", Name: "安全审阅员", Source: "workspace",
			Prompt: "你是安全审阅员，请审阅工作包改动是否存在安全问题并给出结论。",
		},
		{
			ID: "lint", Name: "巡检助手", Source: "workspace",
			Prompt: "你是巡检助手，请只读检查仓库状态并汇报。",
		},
		{
			ID: "deploy", Name: "发布助手", Source: "workspace",
			Prompt: "你是发布助手，请只读核对发布清单并汇报。",
		},
		{
			ID: "docs", Name: "文档助手", Source: "workspace",
			Prompt: "你是文档助手，请只读核对文档一致性并汇报。",
		},
		{
			ID: "test", Name: "测试助手", Source: "workspace",
			Prompt: "你是测试助手，请只读核对测试覆盖并汇报。",
		},
		{
			ID: "uxcheck", Name: "体验检查", Source: "workspace",
			Prompt: "你是体验检查员，请只读检查操作流程的可发现性与一致性，并给出简明结论。",
		},
	} {
		rt.Enabled = true
		rt.Sandbox = "read-only"
		rt.MembersEditable = false
		rt.CustomEditable = true
		rt.Modified = true
		rt.Approval = "never"
		rt.Schema = "none"
		rt.Owns = []string{}
		rt.Members = []RoleMemberSummary{{
			LocalID: "member1", MemberID: rt.ID + ".member1", AgentID: "dsh-a", ModelMode: "follow",
		}}
		p.RoleTemplates = append(p.RoleTemplates, rt)
	}
	return p
}

// assertRound124EditorVisible 断言角色编辑卡已在当前视口内（标题与顶部主操作在底部输入区之上），
// 不需要再滚动找表单；并点击顶部“取消”确认按钮可达且关闭草稿。
func assertRound124EditorVisible(t *testing.T, tt *myui.Tester, c *M3Controller, eng *m3FakeEngine, bump func(), wantRole string, custom bool) {
	t.Helper()
	tt.Frame()
	e := c.View().RoleEdit
	if e == nil || e.RoleID != wantRole || e.Custom != custom || e.Create {
		t.Fatalf("打开 %s 编辑后 RoleEdit 不符：%+v", wantRole, e)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("打开角色编辑/取消不得发送命令：%+v", eng.cmds)
	}
	sendR, ok := tt.Find("发送")
	if !ok {
		t.Fatalf("角色面板底部应保留固定输入区发送按钮；texts=%v", tt.Texts())
	}
	for _, label := range []string{"编辑自定义角色", "保存范围", "保存修改", "取消"} {
		rect, found := tt.Find(label)
		if !found {
			t.Fatalf("打开 %s 编辑后应显示 %q；texts=%v", wantRole, label, tt.Texts())
		}
		if rect.Y < 0 || rect.Y+rect.H > sendR.Y {
			t.Fatalf("打开 %s 编辑后 %q 应首屏可见（自动滚动到编辑卡），不应仍需手动滚动找表单：rect=%+v footerY=%v", wantRole, label, rect, sendR.Y)
		}
	}
	if !tt.HasText("工作区级（workspace，仅当前工作区 .coagents/roles）（不可更改）") {
		t.Fatalf("自定义角色编辑顶部应以只读文本展示当前工作区 scope；texts=%v", tt.Texts())
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("自动滚动后应可直接点击取消：%v", err)
	}
	bump()
	if c.View().RoleEdit != nil {
		t.Fatalf("取消应关闭角色编辑草稿：%+v", c.View().RoleEdit)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("取消不得发送任何命令：%+v", eng.cmds)
	}
}

// TestRound124RoleDockOpensEditorInView：从群聊底部角色坞点击列表下方的自定义角色，面板切到角色并打开
// 该角色编辑后，编辑卡自动滚入视口（标题/只读 scope/保存修改/取消首屏可达），无需用户再滚轮寻找。
func TestRound124RoleDockOpensEditorInView(t *testing.T) {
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
	if !tt.HasText("体验检查（1 个成员）") {
		t.Fatalf("群聊角色坞应显示自定义角色按钮；texts=%v", tt.Texts())
	}
	if err := tt.Click("体验检查（1 个成员）"); err != nil {
		t.Fatalf("点击角色坞自定义角色失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	assertRound124EditorVisible(t, tt, c, eng.m3FakeEngine, bump, "uxcheck", true)
}

// TestRound124RoleDockOpensEditorInView1024：1024×768 下同样从角色坞打开下方自定义角色编辑并自动滚入视口；
// 覆盖 Round123 审核探针曾发现的窄窗顶部条被视口裁切场景。
func TestRound124RoleDockOpensEditorInView1024(t *testing.T) {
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
	if err := tt.Click("体验检查（1 个成员）"); err != nil {
		t.Fatalf("1024 下点击角色坞自定义角色失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	assertRound124EditorVisible(t, tt, c, eng.m3FakeEngine, bump, "uxcheck", true)
}

// TestRound124RoleActivityOpensEditorInView：从群聊“角色动态”卡片的「管理角色 · 体验检查」进入时，
// 同样自动滚到自定义角色编辑卡顶部，首屏直接可操作。
func TestRound124RoleActivityOpensEditorInView(t *testing.T) {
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
	if err := tt.Click("管理角色 · 体验检查"); err != nil {
		t.Fatalf("点击角色动态卡片的体验检查入口失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	assertRound124EditorVisible(t, tt, c, eng.m3FakeEngine, bump, "uxcheck", true)
}

// TestRound124AutoScrollOnlyOnce：自动滚动只消费一次点击意图；用户滚到表单下方继续编辑时，
// 真实的草稿变化（改角色名称，改变 m3RoleTeamsSignature 触发角色区/编辑卡重渲染）不得把视角
// 反复拉回顶部（否则表单填写会被打断）。取消仍可通过既有滚动 helper 完成。
func TestRound124AutoScrollOnlyOnce(t *testing.T) {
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
	before, ok := tt.Find("编辑自定义角色")
	if !ok || before.Y < 0 {
		t.Fatalf("打开编辑后标题应首屏可见：rect=%+v found=%v", before, ok)
	}
	// 模拟用户滚到表单下方继续看字段/成员。
	// 与既有角色 Tester helper 相同的滚动落点（D1 右侧滚动区）；向上滚，编辑标题应随内容移向下方。
	tt.Scroll(myui.Point{X: 700, Y: 300}, 0, -300)
	tt.Frame()
	moved, ok := tt.Find("编辑自定义角色")
	if !ok || moved.Y <= before.Y {
		t.Fatalf("测试应滚动离开编辑卡顶部：before=%+v moved=%+v found=%v", before, moved, ok)
	}
	// 纯 rev bump 不会改变角色团队签名；真正验证“重渲染不拉回”必须改草稿触发编辑卡重建。
	sigBefore := m3RoleTeamsSignature(c.View())
	if err := c.SetRoleDraftField("name", "体验检查（已改）"); err != nil {
		t.Fatalf("SetRoleDraftField(name): %v", err)
	}
	if m3RoleTeamsSignature(c.View()) == sigBefore {
		t.Fatalf("测试没有改变角色区签名，无法验证真实重渲染")
	}
	bump()
	tt.Frame()
	after, ok := tt.Find("编辑自定义角色")
	if !ok || after.Y < moved.Y-1 {
		t.Fatalf("真实草稿编辑触发重渲染后不应再次自动滚回顶部：before=%+v moved=%+v after=%+v found=%v", before, moved, after, ok)
	}
	if e := c.View().RoleEdit; e == nil || e.RoleID != "uxcheck" || e.Name != "体验检查（已改）" {
		t.Fatalf("滚动/重渲染后草稿应保留且反映本次编辑：%+v", e)
	}
	// 草稿已脏：首次点取消只打开二次确认（零命令、草稿保留）；「继续编辑」保留修改，再次取消并「确认放弃并取消」才关闭。
	p46TesterClickScrolling(t, tt, bump, "取消")
	e := c.View().RoleEdit
	if e == nil || !e.Dirty || e.RoleID != "uxcheck" || e.Name != "体验检查（已改）" {
		t.Fatalf("脏草稿首次取消不得直接丢弃修改，应保留原草稿：%+v", e)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("打开/滚动/首次取消确认不得发送命令：%+v", eng.cmds)
	}
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"放弃未保存修改？", "确认放弃并取消", "继续编辑"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("脏草稿取消确认区应显示 %q；texts=%v", want, tt.Texts())
		}
	}
	p46TesterClickScrolling(t, tt, bump, "继续编辑")
	e = c.View().RoleEdit
	if e == nil || !e.Dirty || e.Name != "体验检查（已改）" {
		t.Fatalf("继续编辑应保留全部未保存修改：%+v", e)
	}
	if strings.Contains(strings.Join(tt.Texts(), "\n"), "确认放弃并取消") {
		t.Fatalf("继续编辑后取消确认区应消失：texts=%v", tt.Texts())
	}
	p46TesterClickScrolling(t, tt, bump, "取消")
	p46TesterClickScrolling(t, tt, bump, "确认放弃并取消")
	if c.View().RoleEdit != nil {
		t.Fatalf("确认放弃并取消后应关闭编辑草稿：%+v", c.View().RoleEdit)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("打开/滚动/取消确认/放弃/关闭均不得发送命令：%+v", eng.cmds)
	}
}
