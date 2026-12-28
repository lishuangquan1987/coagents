package ui

import (
	"reflect"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

const (
	p49OwnsPlaceholder  = "每行一个 outbox/ 白名单路径（可留空；留空=沿用引擎默认白名单，也支持逗号分隔）"
	p49OwnsFallbackText = "留空=沿用引擎默认白名单（通常 outbox/report.md；reviewer 角色为 outbox/review.json）；清空不等于禁用 outbox 输出。"
)

// p49TesterProjection 在自定义角色排在首位（保留全部内置行）的夹具上补齐真实高级摘要：
// Approval=never、Schema=none、Owns=[]，供 Tester 验证新控件的初始值/输入/保存。
func p49TesterProjection(t *testing.T) Projection {
	t.Helper()
	p := p46TesterCustomFirstProjection(t)
	for i := range p.RoleTemplates {
		if p.RoleTemplates[i].ID == "security" {
			p.RoleTemplates[i].Approval = "never"
			p.RoleTemplates[i].Schema = "none"
			p.RoleTemplates[i].Owns = []string{}
		}
	}
	return p
}

// TestP49CustomRoleAdvancedTester1584 用 MyGo Tester 在 1584×1067 打开自定义 security 编辑表单：
// 检查输出 Schema/只读审批策略/owns 控件与旧 Sandbox/成员/启用/保存范围并存 → 选 verdict → 输入 owns
// → 保存修改；断言精确 10 字段（schema=verdict、owns 为 JSON 数组）、fake 投影更新、RoleOptions 保持。
func TestP49CustomRoleAdvancedTester1584(t *testing.T) {
	eng := newM3RoleEditDeleteFake(p49TesterProjection(t))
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

	p46TesterClickScrolling(t, tt, bump, "编辑角色")
	e := c.View().RoleEdit
	if e == nil || !e.Custom || e.Create || e.BuiltinTemplate || !e.Enabled ||
		e.Approval != "never" || e.Schema != "none" || len(e.Owns) != 0 || e.Dirty {
		t.Fatalf("Tester 打开自定义高级编辑器后草稿不符：%+v", e)
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("仅打开编辑器不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	editorTexts := strings.Join(tt.Texts(), "\n")
	if _, ok := tt.Find(p49OwnsPlaceholder); !ok {
		t.Fatalf("1584 owns 控件应显示含留空默认说明的 placeholder %q；texts=%s", p49OwnsPlaceholder, editorTexts)
	}
	for _, want := range []string{
		"编辑自定义角色", "只读（read-only）", "启用状态", "启用（新会话可选）",
		"输出 Schema", "无（none）",
		"审批策略", "当前 Approval：never", "固定/不可编辑", "交互审批通道尚未开放", "ask 会被启动预检拒绝",
		"产出白名单（owns）",
		p49OwnsFallbackText,
		"高级字段只写该自定义角色模板", "不将自定义角色变成 analyst/coder/reviewer 工作流角色",
		"#1 localId", "添加成员", "保存范围", "（不可更改）", "保存修改", "取消",
	} {
		if !strings.Contains(editorTexts, want) {
			t.Fatalf("1584 自定义高级编辑器缺少 %q；texts=%s", want, editorTexts)
		}
	}

	p46TesterPick(t, tt, bump, "无（none）", "终验结论（verdict）")
	e = c.View().RoleEdit
	if e == nil || e.Schema != "verdict" || e.Approval != "never" || !e.Custom || !e.Enabled {
		t.Fatalf("Tester 选择 verdict 后草稿不符：%+v", e)
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("仅选择 Schema 不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}

	p46TesterFocus(t, tt, p49OwnsPlaceholder)
	tt.Type("outbox/report.md, outbox/verdict.json")
	bump()
	e = c.View().RoleEdit
	wantOwns := []string{"outbox/report.md", "outbox/verdict.json"}
	if e == nil || !reflect.DeepEqual(e.Owns, wantOwns) || e.Schema != "verdict" || e.Approval != "never" {
		t.Fatalf("Tester 输入 owns（逗号分隔）后草稿不符：%+v", e)
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("仅输入 owns 不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}

	p46TesterClickScrolling(t, tt, bump, "保存修改")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-role-template" {
		t.Fatalf("Tester 高级保存应恰发一条 update-role-template：%+v", eng.cmds)
	}
	fields := eng.cmds[0].Fields
	if len(fields) != 10 || fields["role"] != "security" || fields["scope"] != "user" ||
		fields["workspace"] != p7UIWorkspace || fields["name"] != "安全审阅" ||
		fields["prompt"] != "旧的安全审阅提示词。" || fields["sandbox"] != "read-only" ||
		fields["enabled"] != "true" || fields["schema"] != "verdict" ||
		fields["owns"] != `["outbox/report.md","outbox/verdict.json"]` ||
		!strings.Contains(fields["members"], `"localId":"lead"`) ||
		!strings.Contains(fields["members"], `"localId":"audit"`) {
		t.Fatalf("Tester 高级保存命令字段不符：%+v", fields)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("高级保存成功后应关闭编辑表单：%+v", v.RoleEdit)
	}
	rt := p46UIFindRole(t, v.RoleTemplates, "security")
	if !rt.Enabled || !rt.CustomEditable || rt.MembersEditable || rt.Name != "安全审阅" ||
		rt.Approval != "never" || rt.Schema != "verdict" || !reflect.DeepEqual(rt.Owns, wantOwns) {
		t.Fatalf("Tester 高级保存后 fake 摘要不符：%+v", rt)
	}
	if !p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("Tester 高级保存后启用角色应仍在 RoleOptions：%v", v.RoleOptions)
	}
	if tt.HasText("编辑自定义角色") || !tt.HasText("安全审阅（security）") {
		t.Fatalf("高级保存后应关闭表单并保留角色行；texts=%v", tt.Texts())
	}
}

// TestP49CustomRoleAdvancedTester1024 在 1024×768 窄窗用双向滚动 helper 实际操作新控件：
// 打开自定义编辑器 → 输出 Schema 选 questions → 聚焦 owns 并输入逗号分隔两路径 → 保存修改；
// 断言精确 10 字段、fake 摘要更新、RoleOptions 保持；不用删断言绕过。
func TestP49CustomRoleAdvancedTester1024(t *testing.T) {
	eng := newM3RoleEditDeleteFake(p49TesterProjection(t))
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

	p46TesterClickScrolling(t, tt, bump, "编辑角色")
	e := c.View().RoleEdit
	if e == nil || !e.Custom || e.RoleID != "security" || e.Approval != "never" || e.Schema != "none" || len(e.Owns) != 0 {
		t.Fatalf("1024×768 打开自定义高级编辑器后草稿不符：%+v", e)
	}
	if !tt.HasText("输出 Schema") || !tt.HasText("审批策略") || !tt.HasText("产出白名单（owns）") {
		t.Fatalf("1024×768 应渲染输出 Schema/审批策略/产出白名单控件；texts=%v", tt.Texts())
	}
	if !tt.HasText(p49OwnsFallbackText) {
		t.Fatalf("1024×768 应显示 owns 留空回退默认白名单说明；texts=%v", tt.Texts())
	}
	p46TesterPick(t, tt, bump, "无（none）", "澄清问题（questions）")
	e = c.View().RoleEdit
	if e == nil || e.Schema != "questions" || !e.Custom || e.Approval != "never" {
		t.Fatalf("1024×768 选择 questions 后草稿不符：%+v", e)
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("1024×768 仅选 Schema 不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	p46TesterFocus(t, tt, p49OwnsPlaceholder)
	tt.Type("outbox/report.md, outbox/spec.md")
	bump()
	e = c.View().RoleEdit
	wantOwns := []string{"outbox/report.md", "outbox/spec.md"}
	if e == nil || !reflect.DeepEqual(e.Owns, wantOwns) || e.Schema != "questions" || e.Approval != "never" {
		t.Fatalf("1024×768 输入 owns 后草稿不符：%+v", e)
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("1024×768 仅输入 owns 不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	p46TesterClickScrolling(t, tt, bump, "保存修改")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-role-template" {
		t.Fatalf("1024×768 高级保存应恰发一条 update-role-template：%+v", eng.cmds)
	}
	fields := eng.cmds[0].Fields
	if len(fields) != 10 || fields["role"] != "security" || fields["scope"] != "user" ||
		fields["workspace"] != p7UIWorkspace || fields["name"] != "安全审阅" ||
		fields["prompt"] != "旧的安全审阅提示词。" || fields["sandbox"] != "read-only" ||
		fields["enabled"] != "true" || fields["schema"] != "questions" ||
		fields["owns"] != `["outbox/report.md","outbox/spec.md"]` {
		t.Fatalf("1024×768 高级保存命令字段不符：%+v", fields)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("1024×768 高级保存成功后应关闭编辑表单：%+v", v.RoleEdit)
	}
	rt := p46UIFindRole(t, v.RoleTemplates, "security")
	if !rt.Enabled || !rt.CustomEditable || rt.Name != "安全审阅" || rt.Approval != "never" ||
		rt.Schema != "questions" || !reflect.DeepEqual(rt.Owns, wantOwns) {
		t.Fatalf("1024×768 高级保存后 fake 摘要不符：%+v", rt)
	}
	if !p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("1024×768 高级保存后启用角色应仍在 RoleOptions：%v", v.RoleOptions)
	}
}

// TestP51CreateShowsEditableAdvancedBuiltinShowsReadOnlyAdvanced 用 1584×1067 Tester 验证 Create 仍
// 显示可编辑高级区（默认 none/never/[]）且不显示启用状态；内置模板编辑自 Round51 起只读显示
// schema/approval/owns 真值（高级字段（只读）标题/值/说明），不出现可编辑高级控件标签或 placeholder，
// 仍保留启用状态与只读 Sandbox。
func TestP51CreateShowsEditableAdvancedBuiltinShowsReadOnlyAdvanced(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: p7UIProjection(true)}}
		c := NewM3Controller(eng)
		if err := c.OpenNewRoleEditor(); err != nil {
			t.Fatalf("OpenNewRoleEditor: %v", err)
		}
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
		}, 1584, 1067)
		defer tt.Close()
		tt.Frame()
		for _, want := range []string{
			"新建自定义角色", "保存范围", "创建角色", "输出 Schema", "审批策略",
			"当前 Approval：never", "固定/不可编辑", "产出白名单（owns）", "无（none）",
		} {
			if !tt.HasText(want) {
				t.Fatalf("新建自定义角色表单应显示 %q；texts=%v", want, tt.Texts())
			}
		}
		for _, unwanted := range []string{"启用状态", "启用（新会话可选）", "停用（新会话不可选）"} {
			if tt.HasText(unwanted) {
				t.Fatalf("新建自定义角色表单仍不应显示启停控件文案 %q；texts=%v", unwanted, tt.Texts())
			}
		}
	})
	t.Run("builtin template", func(t *testing.T) {
		eng := newM3BuiltinRoleEditFake(p47UIProjection(true))
		c := NewM3Controller(eng)
		if err := c.OpenBuiltinTemplateEditor("coder"); err != nil {
			t.Fatalf("OpenBuiltinTemplateEditor(coder): %v", err)
		}
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
		}, 1584, 1067)
		defer tt.Close()
		tt.Frame()
		texts := strings.Join(tt.Texts(), "\n")
		for _, want := range []string{
			"编辑内置角色", "高级字段（只读）", "Schema（只读）：无（none）",
			"Approval（只读）：never（固定，不可编辑；ask 当前会被启动预检拒绝）",
			"owns（只读）：outbox/report.md",
			"内置角色的 schema/approval/owns 由职责固定，只读展示，不在此表单编辑；保存保留原值。",
			"启用状态", "内置角色沙箱由职责固定，不可在此修改",
		} {
			if !strings.Contains(texts, want) {
				t.Fatalf("内置模板编辑应显示只读高级区/启用控件/只读 Sandbox，缺少 %q；texts=%s", want, texts)
			}
		}
		for _, unwanted := range []string{"输出 Schema", "审批策略", "产出白名单（owns）", "编辑自定义角色"} {
			if _, ok := tt.Find(unwanted); ok {
				t.Fatalf("内置模板只读编辑不应出现可编辑高级/自定义控件 %q；texts=%s", unwanted, texts)
			}
			if strings.Contains(texts, unwanted) {
				t.Fatalf("内置模板只读编辑文本不应含可编辑/自定义文案 %q；texts=%s", unwanted, texts)
			}
		}
		if _, ok := tt.Find(p49OwnsPlaceholder); ok {
			t.Fatalf("内置模板只读编辑不应存在 owns 可编辑 placeholder；texts=%s", texts)
		}
		if !tt.HasText("高级字段（只读）") {
			t.Fatalf("内置模板只读高级区应可见；texts=%s", texts)
		}
	})
}

// TestP49OwnsTextKeepsSeparatorsAcrossRerender 覆盖审核 I-1 的真实逐键路径（1584×1067）：
// 先逐键输入第一项再输入分隔符，强制重渲染（Frame+bump）后断言原始 OwnsText 与解析 Owns 均未丢分隔符，
// 再逐键输入第二项并保存，命令 owns 必须是两项 JSON 而非拼接成单路径。逗号与 KeyEnter 真换行分别用独立
// Tester 会话实测；若 KeyEnter 在 TextArea 中插入真换行，则同时验证换行路径。
func TestP49OwnsTextKeepsSeparatorsAcrossRerender(t *testing.T) {
	t.Run("comma then second item", func(t *testing.T) {
		eng := newM3RoleEditDeleteFake(p49TesterProjection(t))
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
		p46TesterClickScrolling(t, tt, bump, "编辑角色")
		p46TesterFocus(t, tt, p49OwnsPlaceholder)
		if e := c.View().RoleEdit; e == nil || e.OwnsText != "" || len(e.Owns) != 0 {
			t.Fatalf("逐键测试初始 owns 草稿应为空：%+v", e)
		}

		tt.Type("outbox/report.md")
		tt.Frame()
		e := c.View().RoleEdit
		if e == nil || e.OwnsText != "outbox/report.md" || !reflect.DeepEqual(e.Owns, []string{"outbox/report.md"}) {
			t.Fatalf("逐键输入第一项后草稿不符：%+v", e)
		}

		// 单独输入逗号后强制重渲染：原始尾部逗号不得被 canonical join 覆写。
		tt.Type(",")
		tt.Frame()
		bump()
		e = c.View().RoleEdit
		if e == nil || e.OwnsText != "outbox/report.md," {
			t.Fatalf("重渲染后 OwnsText 必须保留刚输入的尾部逗号：%+v", e)
		}
		if !reflect.DeepEqual(e.Owns, []string{"outbox/report.md"}) {
			t.Fatalf("仅输入分隔符后解析 Owns 应仍为 1 项（空段忽略）：%+v", e.Owns)
		}
		if c.View().Notice != "" || len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
			t.Fatalf("逐键输入不得发命令或产生 Notice：notice=%q attempts=%+v cmds=%+v",
				c.View().Notice, eng.submitAttempts, eng.cmds)
		}

		// 再输入第二项：若分隔符被吞，这里会拼成一个 outbox/report.md outbox/verdict.json 单路径。
		tt.Type(" outbox/verdict.json")
		bump()
		e = c.View().RoleEdit
		wantOwns := []string{"outbox/report.md", "outbox/verdict.json"}
		if e == nil || !reflect.DeepEqual(e.Owns, wantOwns) ||
			e.OwnsText != "outbox/report.md, outbox/verdict.json" {
			t.Fatalf("逗号逐键后第二项应与第一项分开解析：draft=%+v", e)
		}
		p46TesterClickScrolling(t, tt, bump, "保存修改")
		if len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-role-template" ||
			eng.cmds[0].Fields["owns"] != `["outbox/report.md","outbox/verdict.json"]` ||
			len(eng.cmds[0].Fields) != 10 {
			t.Fatalf("逐键逗号保存命令 owns 应为两项 JSON 数组：%+v", eng.cmds)
		}
		rt := p46UIFindRole(t, c.View().RoleTemplates, "security")
		if !reflect.DeepEqual(rt.Owns, wantOwns) {
			t.Fatalf("逐键逗号保存后 fake 摘要 Owns 应两项：%+v", rt)
		}
	})

	t.Run("KeyEnter newline then second item", func(t *testing.T) {
		eng := newM3RoleEditDeleteFake(p49TesterProjection(t))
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
		p46TesterClickScrolling(t, tt, bump, "编辑角色")
		p46TesterFocus(t, tt, p49OwnsPlaceholder)
		tt.Type("outbox/report.md")
		tt.Frame()
		tt.Key(0, myui.KeyEnter)
		tt.Frame()
		bump()
		e := c.View().RoleEdit
		if e == nil || !strings.Contains(e.OwnsText, "\n") {
			t.Fatalf("Tester KeyEnter 在 TextArea 应插入真换行并保留于 OwnsText；got=%q", e.OwnsText)
		}
		if e.OwnsText != "outbox/report.md\n" {
			t.Fatalf("KeyEnter 后 OwnsText 应保留尾部换行：%q", e.OwnsText)
		}
		if !reflect.DeepEqual(e.Owns, []string{"outbox/report.md"}) {
			t.Fatalf("KeyEnter 尾部换行后 Owns 应仍为 1 项：%+v", e.Owns)
		}
		tt.Type("outbox/verdict.json")
		bump()
		e = c.View().RoleEdit
		wantOwns := []string{"outbox/report.md", "outbox/verdict.json"}
		if e == nil || !reflect.DeepEqual(e.Owns, wantOwns) ||
			e.OwnsText != "outbox/report.md\noutbox/verdict.json" {
			t.Fatalf("KeyEnter 换行后第二项应分开解析（真换行保留）：draft=%+v", e)
		}
		p46TesterClickScrolling(t, tt, bump, "保存修改")
		if len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-role-template" ||
			eng.cmds[0].Fields["owns"] != `["outbox/report.md","outbox/verdict.json"]` ||
			len(eng.cmds[0].Fields) != 10 {
			t.Fatalf("KeyEnter 逐键保存命令 owns 应为两项 JSON 数组：%+v", eng.cmds)
		}
		rt := p46UIFindRole(t, c.View().RoleTemplates, "security")
		if !reflect.DeepEqual(rt.Owns, wantOwns) {
			t.Fatalf("KeyEnter 逐键保存后 fake 摘要 Owns 应两项：%+v", rt)
		}
	})
}

// TestP49AskApprovalReadOnlyDisplay 可选验证：摘要 Approval=="ask" 时只读段落原样显示 ask，并说明
// 固定/不可编辑、交互审批通道尚未开放、ask 会被启动预检拒绝；编辑器不提供 approval 输入控件。
func TestP49AskApprovalReadOnlyDisplay(t *testing.T) {
	p := p49TesterProjection(t)
	for i := range p.RoleTemplates {
		if p.RoleTemplates[i].ID == "security" {
			p.RoleTemplates[i].Approval = "ask"
			p.RoleTemplates[i].Schema = "review"
			p.RoleTemplates[i].Owns = []string{"outbox/report.md"}
		}
	}
	eng := newM3RoleEditDeleteFake(p)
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
	p46TesterClickScrolling(t, tt, bump, "编辑角色")
	e := c.View().RoleEdit
	if e == nil || !e.Custom || e.Approval != "ask" || e.Schema != "review" ||
		!reflect.DeepEqual(e.Owns, []string{"outbox/report.md"}) || e.OwnsText != "outbox/report.md" {
		t.Fatalf("Approval==ask 摘要应原样 populate：%+v", e)
	}
	texts := strings.Join(tt.Texts(), "\n")
	wantApprovalText := "当前 Approval：ask（固定/不可编辑：交互审批通道尚未开放，ask 会被启动预检拒绝）"
	if !strings.Contains(texts, wantApprovalText) {
		t.Fatalf("Approval==ask 只读段落应原样展示并说明预检拒绝；缺少 %q；texts=%s", wantApprovalText, texts)
	}
	if _, ok := tt.Find("当前 Approval：ask（固定/不可编辑：交互审批通道尚未开放，ask 会被启动预检拒绝）"); !ok {
		t.Fatalf("审批策略只读段落应可见；texts=%s", texts)
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("仅打开 ask 摘要编辑器不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
}
