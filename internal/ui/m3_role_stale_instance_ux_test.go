package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestRound134StaleMemberInstanceVisibleInCustomEditor（Round13，角色成员配置陈旧实例 UX）：
// 自定义角色成员的实例已不可用/未登记时，编辑器不得让当前值凭空消失：下拉保留带真实状态/原因的
// 「当前值」选项，行下给出可操作的提示；可用实例仍照常可选，改选后对应提示消失、草稿只改该成员。
func TestRound134StaleMemberInstanceVisibleInCustomEditor(t *testing.T) {
	proj := p46TesterCustomFirstProjection(t)
	for i := range proj.RoleTemplates {
		if proj.RoleTemplates[i].ID != "security" {
			continue
		}
		proj.RoleTemplates[i].Members = []RoleMemberSummary{
			{LocalID: "lead", MemberID: "security.lead", AgentID: "dsh-broken", Model: "model-a", ModelMode: "pick"},
			{LocalID: "audit", MemberID: "security.audit", AgentID: "ghost", Model: "", ModelMode: "follow"},
		}
	}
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
	e := c.View().RoleEdit
	if e == nil || e.RoleID != "security" || len(e.Members) != 2 {
		t.Fatalf("应从角色坞打开自定义角色 security 的成员编辑草稿：edit=%+v", e)
	}
	if e.Members[0].AgentID != "dsh-broken" || e.Members[1].AgentID != "ghost" {
		t.Fatalf("打开陈旧实例角色的编辑器不得静默改值：%+v", e.Members)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("仅打开编辑器/查看提示不得发送命令：%+v", eng.cmds)
	}
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"#1 lead：当前实例 dsh-broken 不可用（broken：入口损坏）；保存前请改选可用实例。",
		"#2 audit：当前实例 ghost 未在本机登记；保存前请改选可用实例。",
		"成员1 · dsh-broken（当前值 · broken：入口损坏）",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("自定义成员编辑器应显示 %q；texts=%v", want, tt.Texts())
		}
	}
	if strings.Contains(joined, "dsh-broken（DSH Broken）") {
		t.Fatalf("已不可用实例只应作为当前值展示，不应伪装成可用选项：%v", tt.Texts())
	}
	// 点开当前值下拉：可用实例仍照常可选；改选可用实例后该行恢复无警告、草稿只改选定成员。
	p46TesterClickScrolling(t, tt, bump, "成员1 · dsh-broken（当前值 · broken：入口损坏）")
	joined = strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"成员1 · dsh-a（DSH A）", "成员1 · dsh-b（DSH B）"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("展开成员实例下拉后应仍列出可用实例 %q；texts=%v", want, tt.Texts())
		}
	}
	if err := tt.Click("成员1 · dsh-a（DSH A）"); err != nil {
		t.Fatalf("应能从陈旧实例改选可用实例：%v；texts=%v", err, tt.Texts())
	}
	bump()
	e = c.View().RoleEdit
	if e == nil || len(e.Members) != 2 || e.Members[0].AgentID != "dsh-a" || e.Members[1].AgentID != "ghost" {
		t.Fatalf("改选后草稿应只把第 1 个成员实例改为 dsh-a，第 2 个陈旧成员保持原值：%+v", e)
	}
	joined = strings.Join(tt.Texts(), "\n")
	if strings.Contains(joined, "#1 lead：当前实例") {
		t.Fatalf("改选可用实例后第 1 行陈旧实例提示应消失：%v", tt.Texts())
	}
	if strings.Contains(joined, "成员1 · dsh-broken（当前值 · broken：入口损坏）") {
		t.Fatalf("改选可用实例后第 1 行的陈旧当前值标记应消失：%v", tt.Texts())
	}
	if !strings.Contains(joined, "成员1 · dsh-a（DSH A）") {
		t.Fatalf("改选后第 1 行实例下拉应显示已选可用实例：%v", tt.Texts())
	}
	if !strings.Contains(joined, "#2 audit：当前实例 ghost 未在本机登记；保存前请改选可用实例。") {
		t.Fatalf("改选第 1 行不得影响第 2 行仍如实提示未登记实例；texts=%v", tt.Texts())
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("改选草稿字段不应发送命令：%+v", eng.cmds)
	}
}

// TestRound134StaleMemberInstanceVisibleInBuiltinShortForm：内置角色成员短表单也保留不可用实例的
// 当前值及真实状态，不让该字段看似未选择；可用实例仍列在选项中。
func TestRound134StaleMemberInstanceVisibleInBuiltinShortForm(t *testing.T) {
	proj := p46TesterCustomFirstProjection(t)
	for i := range proj.RoleTemplates {
		if proj.RoleTemplates[i].ID != "analyst" {
			continue
		}
		proj.RoleTemplates[i].Members = []RoleMemberSummary{
			{LocalID: "analyst", MemberID: "analyst.analyst", AgentID: "dsh-pending", Model: "", ModelMode: "follow"},
		}
	}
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
	p46TesterClickScrolling(t, tt, bump, "需求分析师（1 个成员）")
	e := c.View().RoleEdit
	if e == nil || e.RoleID != "analyst" || len(e.Members) != 1 || e.Members[0].AgentID != "dsh-pending" {
		t.Fatalf("应从角色坞打开内置 analyst 的成员短表单且不静默改值：edit=%+v", e)
	}
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"#1 analyst：当前实例 dsh-pending 不可用（pending-driver：等待校准）；保存前请改选可用实例。",
		"dsh-pending（当前值 · pending-driver：等待校准）",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("内置成员短表单应显示 %q；texts=%v", want, tt.Texts())
		}
	}
	p46TesterClickScrolling(t, tt, bump, "dsh-pending（当前值 · pending-driver：等待校准）")
	if joined := strings.Join(tt.Texts(), "\n"); !strings.Contains(joined, "dsh-a（DSH A）") {
		t.Fatalf("内置成员短表单展开后应仍可选可用实例 dsh-a：texts=%v", tt.Texts())
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("仅查看/展开实例下拉不得发送命令：%+v", eng.cmds)
	}
}

// TestRound134AvailableMemberInstanceHasNoStaleMarker：成员实例可用时选项/提示保持既有口径，
// 不出现「当前值」标记或陈旧实例警告（防止对正常配置过度提示）。
func TestRound134AvailableMemberInstanceHasNoStaleMarker(t *testing.T) {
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
	e := c.View().RoleEdit
	if e == nil || e.RoleID != "security" || len(e.Members) != 2 || e.Members[0].AgentID != "dsh-a" || e.Members[1].AgentID != "dsh-b" {
		t.Fatalf("应打开可用实例配置的自定义角色成员草稿：edit=%+v", e)
	}
	joined := strings.Join(tt.Texts(), "\n")
	for _, bad := range []string{"当前实例", "（当前值 · ", "保存前请改选可用实例"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("实例均可用时不应出现陈旧实例提示 %q：texts=%v", bad, tt.Texts())
		}
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("仅打开编辑器不得发送命令：%+v", eng.cmds)
	}
}
