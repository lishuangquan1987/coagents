package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestRound137DirtyCancelRequiresConfirmationTester（新 Goal Round16，未保存草稿取消保护）：编辑自定义角色
// 改脏后首次点「取消」只打开行内确认（零命令、草稿/修改保留、保存/取消按钮隐藏）；「继续编辑」保留草稿并
// 恢复按钮；再次取消并「确认放弃并取消」才关闭草稿，全程零命令。干净草稿取消仍一键关闭（另测）。
func TestRound137DirtyCancelRequiresConfirmationTester(t *testing.T) {
	proj := p46TesterCustomFirstProjection(t)
	eng := newM3RoleEditDeleteFake(proj)
	c := NewM3Controller(eng)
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
	p46TesterClickScrolling(t, tt, bump, "安全审阅（2 个成员）")
	if e := c.View().RoleEdit; e == nil || !e.Custom || e.RoleID != "security" {
		t.Fatalf("应从角色坞打开自定义 security 编辑草稿：%+v", e)
	}
	if err := c.SetRoleDraftField("name", "安全审阅（已改）"); err != nil {
		t.Fatalf("SetRoleDraftField(name): %v", err)
	}
	bump()
	if e := c.View().RoleEdit; e == nil || !e.Dirty || e.Name != "安全审阅（已改）" {
		t.Fatalf("草稿应已变脏且反映改名：%+v", e)
	}

	p46TesterClickScrolling(t, tt, bump, "取消")
	if len(eng.cmds) != 0 {
		t.Fatalf("脏草稿首次点取消不得发送任何命令：%+v", eng.cmds)
	}
	e := c.View().RoleEdit
	if e == nil || !e.Dirty || e.RoleID != "security" || e.Name != "安全审阅（已改）" {
		t.Fatalf("脏草稿首次取消不得直接丢弃，应保留修改等待确认：%+v", e)
	}
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"放弃未保存修改？",
		"取消后将丢弃当前角色草稿（尚未写入模板，丢弃后不可恢复）。如仍需保留修改，请点「继续编辑」。",
		"确认放弃并取消",
		"继续编辑",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("脏草稿取消确认区应显示 %q；texts=%v", want, tt.Texts())
		}
	}
	if _, ok := tt.Find("保存修改"); ok {
		t.Fatalf("待确认放弃期间应隐藏保存按钮，避免误保存：texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("取消"); ok {
		t.Fatalf("待确认放弃期间应隐藏原取消按钮，避免重复/歧义：texts=%v", tt.Texts())
	}

	// 继续编辑：保留草稿与全部修改，确认区消失，保存/取消按钮回来，零命令。
	p46TesterClickScrolling(t, tt, bump, "继续编辑")
	e = c.View().RoleEdit
	if e == nil || !e.Dirty || e.RoleID != "security" || e.Name != "安全审阅（已改）" {
		t.Fatalf("继续编辑应保留全部未保存修改：%+v", e)
	}
	joined = strings.Join(tt.Texts(), "\n")
	if strings.Contains(joined, "放弃未保存修改？") || strings.Contains(joined, "确认放弃并取消") {
		t.Fatalf("继续编辑后确认区应消失：texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("保存修改"); !ok {
		t.Fatalf("继续编辑后保存按钮应恢复：texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("取消"); !ok {
		t.Fatalf("继续编辑后取消按钮应恢复：texts=%v", tt.Texts())
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("继续编辑不得发送命令：%+v", eng.cmds)
	}

	// 再次取消→确认放弃：才关闭草稿，仍零命令。
	p46TesterClickScrolling(t, tt, bump, "取消")
	if e := c.View().RoleEdit; e == nil || !e.Dirty {
		t.Fatalf("再次取消仍应先进入确认、保留脏草稿：%+v", e)
	}
	p46TesterClickScrolling(t, tt, bump, "确认放弃并取消")
	if e := c.View().RoleEdit; e != nil {
		t.Fatalf("确认放弃并取消后应关闭草稿：%+v", e)
	}
	joined = strings.Join(tt.Texts(), "\n")
	if strings.Contains(joined, "放弃未保存修改？") || strings.Contains(joined, "确认放弃并取消") {
		t.Fatalf("确认放弃后确认区应消失：texts=%v", tt.Texts())
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("确认放弃/关闭草稿不得发送命令：%+v", eng.cmds)
	}
}

// TestRound137CleanCancelRemainsOneClickTester：干净草稿点「取消」仍一键关闭、不出现放弃确认（旧行为护栏）。
func TestRound137CleanCancelRemainsOneClickTester(t *testing.T) {
	proj := p46TesterCustomFirstProjection(t)
	eng := newM3RoleEditDeleteFake(proj)
	c := NewM3Controller(eng)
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
	p46TesterClickScrolling(t, tt, bump, "安全审阅（2 个成员）")
	if e := c.View().RoleEdit; e == nil || e.Dirty || e.RoleID != "security" {
		t.Fatalf("应打开干净的自定义 security 编辑草稿：%+v", e)
	}
	p46TesterClickScrolling(t, tt, bump, "取消")
	if e := c.View().RoleEdit; e != nil {
		t.Fatalf("干净草稿取消应一键关闭，不应被确认拦下：%+v", e)
	}
	if joined := strings.Join(tt.Texts(), "\n"); strings.Contains(joined, "放弃未保存修改？") || strings.Contains(joined, "确认放弃并取消") {
		t.Fatalf("干净草稿取消不应出现放弃确认：texts=%v", tt.Texts())
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("干净草稿取消不得发送命令：%+v", eng.cmds)
	}
}

// TestRound137DirtyCancelUsesLatestView：渲染树还是干净快照时，controller 草稿已被改成脏（尚未 bump）；
// 点「取消」必须经 latestView 看到最新脏稿并进入确认，而不是按旧快照直接关闭丢修改（零命令）。
func TestRound137DirtyCancelUsesLatestView(t *testing.T) {
	proj := p46TesterCustomFirstProjection(t)
	eng := newM3RoleEditDeleteFake(proj)
	c := NewM3Controller(eng)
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
	p46TesterClickScrolling(t, tt, bump, "安全审阅（2 个成员）")
	if e := c.View().RoleEdit; e == nil || e.Dirty || e.RoleID != "security" {
		t.Fatalf("应打开干净的自定义 security 编辑草稿：%+v", e)
	}
	// 直接改 controller 草稿但不 bump：点击时渲染树仍是干净旧快照。
	if err := c.SetRoleDraftField("name", "安全审阅（未重绘）"); err != nil {
		t.Fatalf("SetRoleDraftField(name): %v", err)
	}
	p46TesterClickScrolling(t, tt, bump, "取消")
	if len(eng.cmds) != 0 {
		t.Fatalf("最新脏稿取消不得发送命令：%+v", eng.cmds)
	}
	e := c.View().RoleEdit
	if e == nil || !e.Dirty || e.RoleID != "security" || e.Name != "安全审阅（未重绘）" {
		t.Fatalf("最新脏稿点取消不得被旧渲染快照误关，应保留修改等待确认：%+v", e)
	}
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"放弃未保存修改？", "确认放弃并取消", "继续编辑"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("未重绘脏稿也应按最新视图进入取消确认并显示 %q；texts=%v", want, tt.Texts())
		}
	}
}

// TestRound137DirtyCancelCreateDraftGuarded：新建自定义角色草稿的 RoleID 为空；变脏后保存/取消按钮不得
// 被待确认状态误吞（曾因空 pending 与空 RoleID 相等触发，P50 逐键测试发现），点取消仍须二次确认；
// 该编辑器 key 固定为 create，与已有角色的 role:<ID> 隔离。零命令、可继续编辑或确认放弃。
func TestRound137DirtyCancelCreateDraftGuarded(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: m3RoleCreateProjection(true)}}
	c := NewM3Controller(eng)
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
	round123OpenRolesPanel(t, tt, bump)
	if err := tt.Click("新建自定义角色"); err != nil {
		t.Fatalf("打开新建自定义角色失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	e := c.View().RoleEdit
	if e == nil || !e.Create || e.RoleID != "" || e.Dirty {
		t.Fatalf("应打开空的干净新建草稿（RoleID 为空）：%+v", e)
	}
	if err := c.SetRoleDraftField("name", "新建草稿已改"); err != nil {
		t.Fatalf("SetRoleDraftField(name): %v", err)
	}
	bump()
	e = c.View().RoleEdit
	if e == nil || !e.Create || e.RoleID != "" || !e.Dirty || e.Name != "新建草稿已改" {
		t.Fatalf("新建草稿应已变脏且仍为空 RoleID：%+v", e)
	}
	// 关键回归：空 RoleID 新建草稿变脏后，保存/取消按钮仍必须存在，不能被 pendingDiscard 误吞。
	if _, ok := tt.Find("创建角色"); !ok {
		t.Fatalf("新建草稿变脏后保存按钮（创建角色）应保持可见可用：texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("取消"); !ok {
		t.Fatalf("新建草稿变脏后取消按钮应保持可见：texts=%v", tt.Texts())
	}
	if joined := strings.Join(tt.Texts(), "\n"); strings.Contains(joined, "放弃未保存修改？") || strings.Contains(joined, "确认放弃并取消") {
		t.Fatalf("尚未点取消前不应显示放弃确认区：texts=%v", tt.Texts())
	}

	p46TesterClickScrolling(t, tt, bump, "取消")
	if len(eng.cmds) != 0 {
		t.Fatalf("新建脏草稿取消确认不得发命令：%+v", eng.cmds)
	}
	e = c.View().RoleEdit
	if e == nil || !e.Create || !e.Dirty || e.Name != "新建草稿已改" {
		t.Fatalf("新建脏草稿首次取消应先确认并保留草稿：%+v", e)
	}
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"放弃未保存修改？", "确认放弃并取消", "继续编辑"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("新建脏草稿取消确认区应显示 %q；texts=%v", want, tt.Texts())
		}
	}
	p46TesterClickScrolling(t, tt, bump, "继续编辑")
	if e := c.View().RoleEdit; e == nil || !e.Create || !e.Dirty || e.Name != "新建草稿已改" {
		t.Fatalf("新建草稿继续编辑应保留修改：%+v", e)
	}
	if _, ok := tt.Find("创建角色"); !ok {
		t.Fatalf("继续编辑后创建角色按钮应恢复：texts=%v", tt.Texts())
	}
	p46TesterClickScrolling(t, tt, bump, "取消")
	p46TesterClickScrolling(t, tt, bump, "确认放弃并取消")
	if e := c.View().RoleEdit; e != nil {
		t.Fatalf("确认放弃新建脏草稿后应关闭编辑器：%+v", e)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("新建草稿取消/继续/确认放弃全程不得发命令：%+v", eng.cmds)
	}
}
