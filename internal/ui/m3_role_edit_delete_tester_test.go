package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

func p46TesterFocus(t *testing.T, tt *myui.Tester, label string) {
	t.Helper()
	for i := 0; i < 30; i++ {
		if err := tt.Focus(label); err == nil {
			return
		}
		var delta float32 = 300
		if rect, ok := tt.Find(label); ok && rect.Y < 0 {
			delta = -300
		}
		tt.Scroll(myui.Point{X: 700, Y: 300}, 0, delta)
		tt.Frame()
	}
	t.Fatalf("滚动后仍无法聚焦 %q；texts=%v", label, tt.Texts())
}

// p46TesterClickScrolling 支持上下双向滚动（角色团队在聊天区之后，关闭长编辑表单后目标行可能在视口上方）。
func p46TesterClickScrolling(t *testing.T, tt *myui.Tester, bump func(), label string) {
	t.Helper()
	for i := 0; i < 40; i++ {
		if err := tt.Click(label); err == nil {
			bump()
			return
		}
		var delta float32 = 300
		if rect, ok := tt.Find(label); ok {
			if rect.Y < 80 {
				// 固定顶栏 + 内容内边距覆盖窗口顶部（48px 顶栏 + 12px 内容 padding）；标签被滚到该区域时
				// Tester.Find 仍可见但点击会被顶栏/滚动裁剪挡住。用较小步长向上滚回安全可视区。
				delta = -120
			} else if rect.Y > 560 {
				delta = 200
			}
		}
		tt.Scroll(myui.Point{X: 700, Y: 300}, 0, delta)
		tt.Frame()
	}
	rect, ok := tt.Find(label)
	t.Fatalf("双向滚动后仍无法点击 %q；found=%v rect=%+v texts=%v", label, ok, rect, tt.Texts())
}

func p46TesterPick(t *testing.T, tt *myui.Tester, bump func(), trigger, option string) {
	t.Helper()
	opened := false
	for i := 0; i < 30; i++ {
		if err := tt.Click(trigger); err == nil {
			opened = true
			break
		}
		var delta float32 = 300
		if rect, ok := tt.Find(trigger); ok && rect.Y < 0 {
			delta = -300
		}
		tt.Scroll(myui.Point{X: 700, Y: 300}, 0, delta)
		tt.Frame()
	}
	if !opened {
		t.Fatalf("双向滚动后仍无法展开下拉 %q；texts=%v", trigger, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click(option); err != nil {
		t.Fatalf("展开 %q 后无法点击选项 %q: %v；texts=%v", trigger, option, err, tt.Texts())
	}
	bump()
}

func p46TesterAppend(t *testing.T, tt *myui.Tester, bump func(), label, suffix string) {
	t.Helper()
	p46TesterFocus(t, tt, label)
	tt.Key(0, myui.KeyEnd)
	tt.Type(suffix)
	bump()
}

// p46TesterCustomFirstProjection 把自定义 security 排在 RoleTemplates 首位供 Tester 点击定位，同时保留
// 全部 3 个内置角色用于同页渲染/后续“编辑成员”回归。Round47 起内置行也出现同名“编辑角色”按钮，
// 而 Tester.Click 命中首个匹配；本测目标是自定义路径，故把目标角色放首位（按钮生成顺序不变）。
func p46TesterCustomFirstProjection(t *testing.T) Projection {
	t.Helper()
	proj := p46UIProjection(true)
	security := p46UIFindRole(t, proj.RoleTemplates, "security")
	ordered := make([]RoleTemplateSummary, 0, len(proj.RoleTemplates))
	ordered = append(ordered, security)
	for _, rt := range proj.RoleTemplates {
		if rt.ID != "security" {
			ordered = append(ordered, rt)
		}
	}
	proj.RoleTemplates = ordered
	return proj
}

// p46TesterClickCustomEditScrolling 在完整 3 内置 + 自定义同页时，先把自定义 security 行滚回视口上部
// 再点“编辑角色”：Round49 高级表单变长后保存会停在页底，Tester.Click 会先命中可见的内置同名按钮，
// 因此测试需先把自定义行滚到可达位置（生产按钮/顺序未变）。
func p46TesterClickCustomEditScrolling(t *testing.T, tt *myui.Tester, bump func()) {
	t.Helper()
	const anchor = "安全审阅（security）"
	for i := 0; i < 60; i++ {
		rect, ok := tt.Find(anchor)
		if ok && rect.Y >= 60 && rect.Y <= 500 {
			break
		}
		delta := float32(200)
		if ok && rect.Y < 60 {
			delta = -200
		}
		tt.Scroll(myui.Point{X: 700, Y: 300}, 0, delta)
		tt.Frame()
	}
	if rect, ok := tt.Find(anchor); !ok || rect.Y < 0 || rect.Y > 600 {
		t.Fatalf("滚动后安全审阅自定义行仍不在可达区域：found=%v rect=%+v texts=%v", ok, rect, tt.Texts())
	}
	p46TesterClickScrolling(t, tt, bump, "编辑角色")
}

// TestP46RoleCustomTesterEditAndDelete 用 MyGo Tester 在 1584×1067 真实尺寸完成：滚动点击“编辑角色”→
// 表单追加名称/Prompt 文本并选 sandbox→点击“保存修改”发精确 update；随后点击“删除角色”只开确认区、
// 点“取消”零命令清空；再次请求并点“确认删除”发精确 delete、清空待确认并让角色行/选项消失。
func TestP46RoleCustomTesterEditAndDelete(t *testing.T) {
	eng := newM3RoleEditDeleteFake(p46TesterCustomFirstProjection(t))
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
	if e := c.View().RoleEdit; e == nil || !e.Custom || e.RoleID != "security" ||
		e.Name != "安全审阅" || e.Prompt != "旧的安全审阅提示词。" || e.Scope != "user" {
		t.Fatalf("Tester 点击编辑角色后自定义草稿不符：%+v", e)
	}
	if len(eng.submitAttempts) != 0 {
		t.Fatalf("仅打开编辑表单不得发命令：%+v", eng.submitAttempts)
	}
	if !tt.HasText("编辑自定义角色") {
		t.Fatalf("自定义编辑表单应显示标题“编辑自定义角色”；texts=%v", tt.Texts())
	}
	editorTexts := strings.Join(tt.Texts(), "\n")
	scopeOnce := m3RoleScopeText("user") + "（不可更改）"
	if got := strings.Count(editorTexts, scopeOnce); got != 1 {
		t.Fatalf("自定义编辑器 scope 只读展示应去重为恰好 1 处（保留底部保存范围），实际 %d 处；texts=%v", got, editorTexts)
	}
	if strings.Contains(editorTexts, "作用域："+m3RoleScopeText("user")) {
		t.Fatalf("自定义编辑器顶部重复的“作用域：...”段应已删除；texts=%v", editorTexts)
	}

	p46TesterAppend(t, tt, bump, "角色名称", "（Tester改）")
	p46TesterAppend(t, tt, bump, "该角色的提示词（必填）", " 已通过 Tester 追加。")
	p46TesterPick(t, tt, bump, "只读（read-only）", "可写（workspace-write）")
	e := c.View().RoleEdit
	if e == nil || e.Name != "安全审阅（Tester改）" || e.Prompt != "旧的安全审阅提示词。 已通过 Tester 追加。" ||
		e.Sandbox != "workspace-write" || e.RoleID != "security" || e.Scope != "user" {
		t.Fatalf("Tester 键入/选择后的自定义草稿不符：%+v", e)
	}
	if len(eng.submitAttempts) != 0 {
		t.Fatalf("填写自定义编辑表单不得发命令：%+v", eng.submitAttempts)
	}

	p46TesterClickScrolling(t, tt, bump, "保存修改")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "update-role-template" {
		t.Fatalf("Tester 点击保存修改应发恰一条 update-role-template：%+v", eng.cmds)
	}
	fields := eng.cmds[0].Fields
	if len(fields) != 10 || fields["role"] != "security" || fields["scope"] != "user" ||
		fields["workspace"] != p7UIWorkspace ||
		fields["name"] != "安全审阅（Tester改）" ||
		fields["prompt"] != "旧的安全审阅提示词。 已通过 Tester 追加。" ||
		fields["sandbox"] != "workspace-write" ||
		fields["enabled"] != "true" ||
		fields["schema"] != "none" ||
		fields["owns"] != "[]" ||
		!strings.Contains(fields["members"], `"localId":"lead"`) ||
		!strings.Contains(fields["members"], `"localId":"audit"`) {
		t.Fatalf("Tester 保存修改命令字段不符：%+v", fields)
	}
	if c.View().RoleEdit != nil {
		t.Fatalf("Tester 保存成功后应关闭编辑表单：%+v", c.View().RoleEdit)
	}
	rt := p46UIFindRole(t, c.View().RoleTemplates, "security")
	if rt.Name != "安全审阅（Tester改）" || rt.Prompt != "旧的安全审阅提示词。 已通过 Tester 追加。" ||
		rt.Sandbox != "workspace-write" || !rt.CustomEditable {
		t.Fatalf("Tester 保存后刷新摘要不符：%+v", rt)
	}
	if !tt.HasText("安全审阅（Tester改）（security）") {
		t.Fatalf("Tester 保存后页面角色行应显示新名称；texts=%v", tt.Texts())
	}

	// 删除按钮只设置待确认（零新命令），确认区显示角色名/ID/scope/影响说明与按钮。
	p46TesterClickScrolling(t, tt, bump, "删除角色")
	v := c.View()
	if v.RoleDelete == nil || v.RoleDelete.RoleID != "security" ||
		v.RoleDelete.Name != "安全审阅（Tester改）" || v.RoleDelete.Scope != "user" || v.RoleDelete.Workspace != p7UIWorkspace {
		t.Fatalf("Tester 点击删除角色后的待确认快照不符：%+v", v.RoleDelete)
	}
	if len(eng.submitAttempts) != 1 || len(eng.cmds) != 1 {
		t.Fatalf("点击删除角色只应设待确认，不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
	deleteTexts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"删除自定义角色", "安全审阅（Tester改）（security）", "用户级（user", "确认删除", "已冻结会话/旧 run 不受影响"} {
		if !strings.Contains(deleteTexts, want) {
			t.Fatalf("删除确认区缺少 %q；texts=%v", want, deleteTexts)
		}
	}
	p46TesterClickScrolling(t, tt, bump, "取消")
	if c.View().RoleDelete != nil {
		t.Fatalf("Tester 点击取消后待确认应清空：%+v", c.View().RoleDelete)
	}
	if len(eng.submitAttempts) != 1 || len(eng.cmds) != 1 {
		t.Fatalf("取消删除不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}

	p46TesterClickScrolling(t, tt, bump, "删除角色")
	if c.View().RoleDelete == nil {
		t.Fatal("再次点击删除角色应重新设置待确认")
	}
	p46TesterClickScrolling(t, tt, bump, "确认删除")
	if len(eng.cmds) != 2 || eng.cmds[1].Kind != "delete-role-template" {
		t.Fatalf("Tester 点击确认删除应发恰一条 delete-role-template：%+v", eng.cmds)
	}
	wantDelete := map[string]string{"role": "security", "workspace": p7UIWorkspace, "scope": "user"}
	if !reflectFieldsEqual(eng.cmds[1].Fields, wantDelete) {
		t.Fatalf("Tester 确认删除命令字段不符：got=%+v want=%+v", eng.cmds[1].Fields, wantDelete)
	}
	v = c.View()
	if v.RoleDelete != nil {
		t.Fatalf("删除成功后待确认应清空：%+v", v.RoleDelete)
	}
	if findRoleTemplateSummary(v.RoleTemplates, "security") != nil || p46UIHasString(v.RoleOptions, "security") {
		t.Fatalf("Tester 删除成功后 security 应消失：templates=%+v opts=%v", v.RoleTemplates, v.RoleOptions)
	}
	if tt.HasText("安全审阅（Tester改）（security）") || tt.HasText("删除自定义角色") {
		t.Fatalf("Tester 删除后页面不应残留角色行/确认区；texts=%v", tt.Texts())
	}
	if got := p7UIHasCmd(eng.cmds, "restore-role-default"); len(got) != 0 {
		t.Fatalf("自定义删除不得误发 restore-role-default：%+v", got)
	}

	// Minor1/旧表单回归：内置角色仍打开既有成员编辑表单（非 Custom），保存范围仍是可选控件而非只读 scope 段。
	p46TesterClickScrolling(t, tt, bump, "编辑成员")
	if e := c.View().RoleEdit; e == nil || e.Custom || e.Create ||
		(e.RoleID != "analyst" && e.RoleID != "coder" && e.RoleID != "reviewer") {
		t.Fatalf("内置角色仍应打开旧成员编辑草稿而非自定义表单：%+v", e)
	}
	builtinTexts := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(builtinTexts, "保存范围") || strings.Contains(builtinTexts, "（不可更改）") {
		t.Fatalf("内置成员编辑表单应保留旧“保存范围”可选控件且无自定义只读段；texts=%v", builtinTexts)
	}
	p46TesterClickScrolling(t, tt, bump, "取消")
	if c.View().RoleEdit != nil || len(eng.cmds) != 2 {
		t.Fatalf("关闭内置编辑表单不得发命令：edit=%+v cmds=%+v", c.View().RoleEdit, eng.cmds)
	}
}

func reflectFieldsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// TestP46CustomRoleNarrowWindowActionsReachable 在 1024×768 下验证自定义角色行“编辑角色/删除角色”
// 及删除确认区仍可滚动到达；本测不保存/删除，只确认入口与待确认可达、零命令。
func TestP46CustomRoleNarrowWindowActionsReachable(t *testing.T) {
	eng := newM3RoleEditDeleteFake(p46TesterCustomFirstProjection(t))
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
	if e := c.View().RoleEdit; e == nil || !e.Custom || e.RoleID != "security" {
		t.Fatalf("1024×768 点击编辑角色后草稿不符：%+v", e)
	}
	p46TesterClickScrolling(t, tt, bump, "取消")
	if c.View().RoleEdit != nil {
		t.Fatalf("关闭自定义编辑草稿后应为空：%+v", c.View().RoleEdit)
	}
	p46TesterClickScrolling(t, tt, bump, "删除角色")
	if c.View().RoleDelete == nil {
		t.Fatal("1024×768 点击删除角色后应有待确认快照")
	}
	if !tt.HasText("确认删除") || !tt.HasText("取消") {
		t.Fatalf("1024×768 删除确认区按钮应可达；texts=%v", tt.Texts())
	}
	p46TesterClickScrolling(t, tt, bump, "取消")
	if c.View().RoleDelete != nil {
		t.Fatalf("1024×768 取消删除后待确认应为空：%+v", c.View().RoleDelete)
	}
	if len(eng.submitAttempts) != 0 || len(eng.cmds) != 0 {
		t.Fatalf("未保存/未确认删除的窄窗操作不得发命令：attempts=%+v cmds=%+v", eng.submitAttempts, eng.cmds)
	}
}

// TestP46CustomRoleLayoutKeepsMergeConfirmFirstClick 用完整自定义角色行（编辑角色/删除角色/新建入口）
// + 待确认合并卡在 1584×1067 验证既有合并确认仍位于 footer 之上且首击可达、不发送命令；footer 仍贴底。
func TestP46CustomRoleLayoutKeepsMergeConfirmFirstClick(t *testing.T) {
	f := newM3P4bFake(m3P4cMergeCard())
	f.proj = p46UIProjection(true)
	c := NewM3Controller(f)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{ConfirmCardAction: c.ConfirmCardAction}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	for _, label := range []string{"新建自定义角色", "编辑角色", "删除角色", "确认合并（需确认）"} {
		if !tt.HasText(label) {
			t.Fatalf("完整自定义角色团队页面缺少 %q；texts=%v", label, tt.Texts())
		}
	}
	mergeRect, ok := tt.Find("确认合并（需确认）")
	sendRect, sendOK := tt.Find("发送")
	if !ok || !sendOK {
		t.Fatalf("应同时存在合并入口与 footer：merge=%v send=%v", ok, sendOK)
	}
	if mergeRect.Y+mergeRect.H > sendRect.Y {
		t.Fatalf("自定义角色行不得把合并确认推到 footer 下：merge=%+v send=%+v", mergeRect, sendRect)
	}
	if err := tt.Click("确认合并（需确认）"); err != nil {
		t.Fatalf("含自定义角色行的完整团队下合并确认必须首击可达：%v", err)
	}
	bump()
	if c.View().CardConfirm == nil || len(f.commandCopies()) != 0 {
		t.Fatalf("首击合并只应打开确认区且不发送命令：confirm=%+v cmds=%+v", c.View().CardConfirm, f.commandCopies())
	}
	assertSendFooterPinnedAtBottom(t, tt, "含自定义角色行打开合并确认后")
}
