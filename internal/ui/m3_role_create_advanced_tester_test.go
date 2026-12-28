package ui

import (
	"reflect"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// p50CreateTesterType 用双向滚动 helper 聚焦并键入创建表单控件，避免长表单在窄窗/新增长度下
// 依赖控件始终在视口内（不删断言/不绕过真实输入）。
func p50CreateTesterType(t *testing.T, tt *myui.Tester, bump func(), label, text string) {
	t.Helper()
	p46TesterFocus(t, tt, label)
	tt.Type(text)
	bump()
}

// TestP50CreateRoleAdvancedTester1584 用 MyGo Tester 在 1584×1067 实际走完整创建流程：
// 新建→看到输出 Schema/只读审批 never/owns（默认 none/[]）且无启用状态→填 ID/名称/Prompt→
// 选 verdict→逐键输入 owns 第一项+逗号→Frame+bump 重渲染保留分隔符/Owns 1 项→输入第二项→
// 填成员 localId→创建角色；断言精确 9 字段（schema verdict/owns 两项 JSON、无 enabled/approval）
// 与 fake 摘要/角色行/RoleOptions。
func TestP50CreateRoleAdvancedTester1584(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: m3RoleCreateProjection(true)}}
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	p46TesterClickScrolling(t, tt, bump, "新建自定义角色")
	e := c.View().RoleEdit
	if e == nil || !e.Create || e.Enabled || e.Approval != "never" || e.Schema != "none" ||
		len(e.Owns) != 0 || e.OwnsText != "" {
		t.Fatalf("1584 打开 Create 后默认高级字段不符：%+v", e)
	}
	editorTexts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"新建自定义角色", "输出 Schema", "无（none）", "审批策略", "当前 Approval：never",
		"固定/不可编辑", "交互审批通道尚未开放", "ask 会被启动预检拒绝",
		"产出白名单（owns）", p49OwnsFallbackText, "保存范围", "创建角色",
	} {
		if !strings.Contains(editorTexts, want) {
			t.Fatalf("1584 Create 高级表单缺少 %q；texts=%s", want, editorTexts)
		}
	}
	if _, ok := tt.Find(p49OwnsPlaceholder); !ok {
		t.Fatalf("1584 Create owns 控件应显示带留空默认说明的 placeholder；texts=%s", editorTexts)
	}
	for _, unwanted := range []string{"启用状态", "启用（新会话可选）", "停用（新会话不可选）"} {
		if strings.Contains(editorTexts, unwanted) {
			t.Fatalf("1584 Create 表单不应显示启用/停用控件文案 %q；texts=%s", unwanted, editorTexts)
		}
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("仅打开 Create 不得发命令：%+v", eng.cmds)
	}

	p50CreateTesterType(t, tt, bump, "小写 ID，如 security", "security")
	p50CreateTesterType(t, tt, bump, "角色名称", "安全审阅")
	p50CreateTesterType(t, tt, bump, "该角色的提示词（必填）", "你是安全审阅者。")
	p46TesterPick(t, tt, bump, "无（none）", "终验结论（verdict）")
	if e = c.View().RoleEdit; e == nil || e.Schema != "verdict" || e.Approval != "never" || !e.Create {
		t.Fatalf("1584 Create 选 verdict 后草稿不符：%+v", e)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("1584 Create 仅选 Schema 不得发命令：%+v", eng.cmds)
	}

	// 逐键输入 owns：第一项 + 逗号 → Frame+bump 强制重渲染 → 仍保留逗号与 1 项 → 第二项 → 2 项。
	p46TesterFocus(t, tt, p49OwnsPlaceholder)
	tt.Type("outbox/report.md")
	tt.Frame()
	tt.Type(",")
	tt.Frame()
	bump()
	e = c.View().RoleEdit
	if e == nil || e.OwnsText != "outbox/report.md," || !reflect.DeepEqual(e.Owns, []string{"outbox/report.md"}) {
		t.Fatalf("1584 Create 逐键逗号重渲染后应保留分隔符且 Owns 1 项：%+v", e)
	}
	tt.Type(" outbox/verdict.json")
	bump()
	e = c.View().RoleEdit
	wantOwns := []string{"outbox/report.md", "outbox/verdict.json"}
	if e == nil || e.OwnsText != "outbox/report.md, outbox/verdict.json" ||
		!reflect.DeepEqual(e.Owns, wantOwns) || e.Schema != "verdict" {
		t.Fatalf("1584 Create 逐键输入第二项后应解析为两项且保留 raw OwnsText：%+v", e)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("1584 Create 本地高级输入不得发命令：%+v", eng.cmds)
	}
	p50CreateTesterType(t, tt, bump, "成员1 localId（字母数字_-，最长 32）", "lead")
	p46TesterClickScrolling(t, tt, bump, "创建角色")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "save-role-template" {
		t.Fatalf("1584 Create 高级保存应恰发一条 save-role-template：%+v", eng.cmds)
	}
	fields := eng.cmds[0].Fields
	if len(fields) != 9 || fields["role"] != "security" || fields["workspace"] != p7UIWorkspace ||
		fields["scope"] != "user" || fields["name"] != "安全审阅" ||
		fields["prompt"] != "你是安全审阅者。" || fields["sandbox"] != "read-only" ||
		fields["schema"] != "verdict" || fields["owns"] != `["outbox/report.md","outbox/verdict.json"]` ||
		!strings.Contains(fields["members"], `"localId":"lead"`) ||
		!strings.Contains(fields["members"], `"agent":"dsh-a"`) {
		t.Fatalf("1584 Create 高级保存命令字段不符：%+v", fields)
	}
	if _, ok := fields["enabled"]; ok {
		t.Fatalf("1584 Create 成功命令不得携带 enabled：%+v", fields)
	}
	if _, ok := fields["approval"]; ok {
		t.Fatalf("1584 Create 成功命令不得携带 approval：%+v", fields)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("1584 Create 高级保存成功后应关闭表单：%+v", v.RoleEdit)
	}
	rt := p46UIFindRole(t, v.RoleTemplates, "security")
	if !rt.Enabled || !rt.CustomEditable || rt.Name != "安全审阅" || rt.Prompt != "你是安全审阅者。" ||
		rt.Sandbox != "read-only" || rt.Source != "user" || rt.Approval != "never" ||
		rt.Schema != "verdict" || !reflect.DeepEqual(rt.Owns, wantOwns) || !rt.Modified {
		t.Fatalf("1584 Create 高级保存后 fake 摘要不符：%+v", rt)
	}
	if !p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("1584 Create 高级保存后 RoleOptions 应含 security：%v", v.RoleOptions)
	}
	if tt.HasText("编辑自定义角色") {
		t.Fatalf("1584 Create 保存后编辑表单应关闭；texts=%v", tt.Texts())
	}
}

// TestP50CreateRoleAdvancedTester1024 在 1024×768 窄窗用双向滚动 helper 实际操作 Create 高级控件并保存：
// 填必填字段 → 选 questions → 输入 comma 分隔 owns 两项 → 填成员 localId → 创建角色；
// 断言 9 字段/摘要/ RoleOptions，并证明表单变长后窄窗高级控件与提交按钮仍可达。
func TestP50CreateRoleAdvancedTester1024(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: m3RoleCreateProjection(true)}}
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	p46TesterClickScrolling(t, tt, bump, "新建自定义角色")
	if e := c.View().RoleEdit; e == nil || !e.Create || e.Schema != "none" || e.Approval != "never" ||
		len(e.Owns) != 0 || e.OwnsText != "" {
		t.Fatalf("1024×768 打开 Create 默认高级字段不符：%+v", e)
	}
	if !tt.HasText("输出 Schema") || !tt.HasText("审批策略") || !tt.HasText("产出白名单（owns）") ||
		!tt.HasText(p49OwnsFallbackText) {
		t.Fatalf("1024×768 Create 应渲染高级控件/留空回退说明；texts=%v", tt.Texts())
	}
	p50CreateTesterType(t, tt, bump, "小写 ID，如 security", "narrow")
	p50CreateTesterType(t, tt, bump, "角色名称", "窄窗高级新建")
	p50CreateTesterType(t, tt, bump, "该角色的提示词（必填）", "窄窗下创建高级字段仍可达。")
	p46TesterPick(t, tt, bump, "无（none）", "澄清问题（questions）")
	if e := c.View().RoleEdit; e == nil || e.Schema != "questions" || e.Approval != "never" || !e.Create {
		t.Fatalf("1024×768 Create 选 questions 后草稿不符：%+v", e)
	}
	p46TesterFocus(t, tt, p49OwnsPlaceholder)
	tt.Type("outbox/report.md, outbox/spec.md")
	bump()
	wantOwns := []string{"outbox/report.md", "outbox/spec.md"}
	if e := c.View().RoleEdit; e == nil || !reflect.DeepEqual(e.Owns, wantOwns) ||
		e.OwnsText != "outbox/report.md, outbox/spec.md" || e.Schema != "questions" {
		t.Fatalf("1024×768 Create 输入 owns 后草稿不符：%+v", e)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("1024×768 Create 本地高级输入不得发命令：%+v", eng.cmds)
	}
	p50CreateTesterType(t, tt, bump, "成员1 localId（字母数字_-，最长 32）", "lead")
	p46TesterClickScrolling(t, tt, bump, "创建角色")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "save-role-template" {
		t.Fatalf("1024×768 Create 高级保存应恰发一条 save-role-template：%+v", eng.cmds)
	}
	fields := eng.cmds[0].Fields
	if len(fields) != 9 || fields["role"] != "narrow" || fields["name"] != "窄窗高级新建" ||
		fields["prompt"] != "窄窗下创建高级字段仍可达。" || fields["schema"] != "questions" ||
		fields["owns"] != `["outbox/report.md","outbox/spec.md"]` ||
		!strings.Contains(fields["members"], `"localId":"lead"`) {
		t.Fatalf("1024×768 Create 高级保存命令字段不符：%+v", fields)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("1024×768 Create 高级保存成功后应关闭表单：%+v", v.RoleEdit)
	}
	rt := p46UIFindRole(t, v.RoleTemplates, "narrow")
	if !rt.Enabled || !rt.CustomEditable || rt.Name != "窄窗高级新建" || rt.Approval != "never" ||
		rt.Schema != "questions" || !reflect.DeepEqual(rt.Owns, wantOwns) {
		t.Fatalf("1024×768 Create 高级保存后 fake 摘要不符：%+v", rt)
	}
	if !p46UIHasString(v.RoleOptions, "narrow") {
		t.Fatalf("1024×768 Create 高级保存后 RoleOptions 应含 narrow：%v", v.RoleOptions)
	}
}

// TestP50CreateRoleOwnsKeyEnterKeepsRawAcrossRerender 在 1584×1067 真 Tester 中验证 Create 的 owns
// TextArea 同样保留 KeyEnter 真换行：输入第一项→KeyEnter→Frame+bump 强重渲染后 raw 仍含尾部换行且
// Owns 1 项→输入第二项→两项且 raw 含真换行；全程仅本地草稿、零命令。
func TestP50CreateRoleOwnsKeyEnterKeepsRawAcrossRerender(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: m3RoleCreateProjection(true)}}
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	p46TesterClickScrolling(t, tt, bump, "新建自定义角色")
	p46TesterFocus(t, tt, p49OwnsPlaceholder)
	tt.Type("outbox/report.md")
	tt.Frame()
	tt.Key(0, myui.KeyEnter)
	tt.Frame()
	bump()
	e := c.View().RoleEdit
	if e == nil || !e.Create || e.OwnsText != "outbox/report.md\n" ||
		!reflect.DeepEqual(e.Owns, []string{"outbox/report.md"}) {
		t.Fatalf("Create KeyEnter 真换行重渲染后 raw 应保留尾部换行且 Owns 1 项：%+v", e)
	}
	tt.Type("outbox/verdict.json")
	bump()
	e = c.View().RoleEdit
	wantOwns := []string{"outbox/report.md", "outbox/verdict.json"}
	if e == nil || e.OwnsText != "outbox/report.md\noutbox/verdict.json" ||
		!reflect.DeepEqual(e.Owns, wantOwns) || e.Schema != "none" {
		t.Fatalf("Create KeyEnter 换行后第二项应分开解析并保留真换行：%+v", e)
	}
	if len(eng.cmds) != 0 || c.View().Notice != "" {
		t.Fatalf("Create owns 换行逐键输入不得发命令/Notice：cmds=%+v notice=%q", eng.cmds, c.View().Notice)
	}
}
