package ui

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// m3RoleCreateFake 在通用 m3FakeEngine 基础上模拟真实 Backend 对 save-role-template 的成功刷新：
// 命令成功时把新角色摘要加入投影，供下一帧 View/RoleOptions/角色行显示；失败仍保留原投影。
type m3RoleCreateFake struct {
	*m3FakeEngine
}

func (f *m3RoleCreateFake) Submit(cmd Command) error {
	if err := f.m3FakeEngine.Submit(cmd); err != nil {
		return err
	}
	if cmd.Kind != "save-role-template" {
		return nil
	}
	var members []roleMemberWire
	if err := json.Unmarshal([]byte(cmd.Fields["members"]), &members); err != nil {
		return err
	}
	role := strings.TrimSpace(cmd.Fields["role"])
	schema := strings.TrimSpace(cmd.Fields["schema"])
	if schema == "" {
		schema = "none"
	}
	owns := []string{}
	if raw, ok := cmd.Fields["owns"]; ok && strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &owns); err != nil {
			return err
		}
	}
	summaries := make([]RoleMemberSummary, 0, len(members))
	for _, m := range members {
		summaries = append(summaries, RoleMemberSummary{
			LocalID: m.LocalID, MemberID: role + "." + m.LocalID,
			AgentID: m.Agent, Model: m.Model,
			ModelMode: map[bool]string{true: "pick", false: "follow"}[m.Model != ""],
		})
	}
	f.proj.RoleTemplates = append(f.proj.RoleTemplates, RoleTemplateSummary{
		ID: role, Name: cmd.Fields["name"], Enabled: true, Source: cmd.Fields["scope"],
		Members: summaries, Sandbox: cmd.Fields["sandbox"], Prompt: cmd.Fields["prompt"], Modified: true,
		Approval: "never", Schema: schema, Owns: owns, CustomEditable: true,
	})
	return nil
}

func m3RoleCreateProjection(editable bool) Projection {
	return p7UIProjection(editable)
}

func m3RoleCreateType(t *testing.T, tt *myui.Tester, bump func(), label, text string) {
	t.Helper()
	if err := tt.Focus(label); err != nil {
		t.Fatalf("聚焦 %q 失败: %v", label, err)
	}
	tt.Type(text)
	bump()
}

func m3RoleCreateClick(t *testing.T, tt *myui.Tester, bump func(), label string) {
	t.Helper()
	for i := 0; i < 24; i++ {
		if err := tt.Click(label); err == nil {
			bump()
			return
		}
		// 角色团队在群聊/卡片区之后；1024×768 下点 (800,500) 可能落在“群聊消息流”的内层
		// ScrollView（MaxHeight=380）里被它吞掉滚轮，外层页面不滚动。改在右侧上部滚动区滚动，
		// 保证窄窗和宽窗都能把角色团队滚入视口。
		tt.Scroll(myui.Point{X: 700, Y: 300}, 0, 300)
		tt.Frame()
	}
	rect, ok := tt.Find(label)
	t.Fatalf("滚动后仍无法点击 %q；found=%v rect=%+v texts=%v", label, ok, rect, tt.Texts())
}

// m3RoleCreatePick 打开下拉后立刻点选项；两次点击之间不 bump，避免 ui.Dynamic 重建时把浮层关掉。
func m3RoleCreatePick(t *testing.T, tt *myui.Tester, bump func(), trigger, option string) {
	t.Helper()
	opened := false
	for i := 0; i < 24; i++ {
		if err := tt.Click(trigger); err == nil {
			opened = true
			break
		}
		tt.Scroll(myui.Point{X: 700, Y: 300}, 0, 300)
		tt.Frame()
	}
	if !opened {
		t.Fatalf("滚动后仍无法展开下拉 %q；texts=%v", trigger, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click(option); err != nil {
		t.Fatalf("展开 %q 后无法点击选项 %q: %v；texts=%v", trigger, option, err, tt.Texts())
	}
	bump()
}

// TestM3RoleCreateControllerLifecycle 覆盖新建自定义角色草稿：无命令打开、字段/成员/范围编辑、
// 至少 1 成员保护、保存只发精确 save-role-template、成功清草稿并刷新可选角色、失败保留草稿+Notice、
// 取消/切换会话清空。既有内置编辑不受影响。
func TestM3RoleCreateControllerLifecycle(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: m3RoleCreateProjection(true)}}
	c := NewM3Controller(eng)
	if !c.View().RoleCatalogEditable {
		t.Fatal("engine 后端模拟的 RoleCatalogEditable 应为 true")
	}
	if err := c.OpenNewRoleEditor(); err != nil {
		t.Fatalf("OpenNewRoleEditor: %v", err)
	}
	v := c.View()
	if len(eng.cmds) != 0 {
		t.Fatalf("打开新建角色表单不得发命令：%+v", eng.cmds)
	}
	e := v.RoleEdit
	if e == nil || !e.Create || e.RoleID != "" || e.Name != "" || e.Prompt != "" || e.Dirty ||
		e.Scope != "user" || e.Sandbox != "read-only" || e.Workspace != p7UIWorkspace ||
		e.Approval != "never" || e.Schema != "none" || len(e.Owns) != 0 || e.OwnsText != "" ||
		len(e.Members) != 1 || e.Members[0] != (RoleMemberDraft{AgentID: "dsh-a"}) {
		t.Fatalf("新建角色初始草稿不符：%+v", e)
	}
	if err := c.RemoveRoleMember(0); err == nil || !strings.Contains(err.Error(), "至少需要 1 个成员") {
		t.Fatalf("新建表单不得移除最后一行成员：%v", err)
	}
	if got := c.View().RoleEdit; len(got.Members) != 1 {
		t.Fatalf("移除最后一行被拒后成员应保留：%+v", got.Members)
	}

	for field, value := range map[string]string{
		"role": "security", "name": "安全审阅", "prompt": "你是安全审阅者。\n保留 \"引号\" 与 '''。",
		"sandbox": "workspace-write",
	} {
		if err := c.SetRoleDraftField(field, value); err != nil {
			t.Fatalf("SetRoleDraftField(%s): %v", field, err)
		}
	}
	if err := c.SetRoleMemberField(0, "localId", "lead"); err != nil {
		t.Fatalf("SetRoleMemberField localId: %v", err)
	}
	if err := c.SetRoleMemberField(0, "model", "model-b"); err != nil {
		t.Fatalf("SetRoleMemberField model: %v", err)
	}
	if err := c.AddRoleMember(); err != nil {
		t.Fatalf("AddRoleMember: %v", err)
	}
	e = c.View().RoleEdit
	if len(e.Members) != 2 || e.Members[1] != (RoleMemberDraft{AgentID: "dsh-a"}) {
		t.Fatalf("添加成员应追加空 localId + 首个 available 实例：%+v", e.Members)
	}
	if err := c.SetRoleMemberField(1, "localId", "helper"); err != nil {
		t.Fatalf("SetRoleMemberField(1,localId): %v", err)
	}
	if err := c.SetRoleMemberField(1, "agent", "dsh-b"); err != nil {
		t.Fatalf("SetRoleMemberField(1,agent): %v", err)
	}
	if err := c.SetRoleMemberField(1, "model", "model-c"); err != nil {
		t.Fatalf("SetRoleMemberField(1,model): %v", err)
	}
	if err := c.SetRoleDraftScope("workspace"); err != nil {
		t.Fatalf("SetRoleDraftScope: %v", err)
	}
	if err := c.SetRoleDraftScope("user"); err != nil {
		t.Fatalf("SetRoleDraftScope(user): %v", err)
	}
	if err := c.SetRoleDraftField("unsupported", "x"); err == nil || !strings.Contains(err.Error(), "未知角色字段") {
		t.Fatalf("未知角色字段应拒绝：%v", err)
	}
	if got := c.View().RoleEdit; !got.Dirty || got.RoleID != "security" || got.Name != "安全审阅" ||
		got.Sandbox != "workspace-write" || got.Scope != "user" || len(got.Members) != 2 {
		t.Fatalf("草稿字段/成员未按预期保留：%+v", got)
	}
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("SaveRoleDraft: %v", err)
	}
	if len(eng.cmds) != 1 {
		t.Fatalf("创建保存应只发一条本地模板命令：%+v", eng.cmds)
	}
	cmd := eng.cmds[0]
	if cmd.Kind != "save-role-template" || cmd.SessionID != "" || cmd.Model != "" || cmd.DriverID != "" || cmd.Text != "" {
		t.Fatalf("创建命令形态不符（不得携带会话/Engine 字段）：%+v", cmd)
	}
	wantFields := map[string]string{
		"role": "security", "workspace": p7UIWorkspace, "scope": "user", "name": "安全审阅",
		"prompt": "你是安全审阅者。\n保留 \"引号\" 与 '''。", "sandbox": "workspace-write",
		"members": `[{"localId":"lead","agent":"dsh-a","model":"model-b"},{"localId":"helper","agent":"dsh-b","model":"model-c"}]`,
		"schema":  "none", "owns": "[]",
	}
	if !reflect.DeepEqual(cmd.Fields, wantFields) {
		t.Fatalf("save-role-template 契约不符：got=%+v want=%+v", cmd.Fields, wantFields)
	}
	v = c.View()
	if v.RoleEdit != nil {
		t.Fatalf("保存成功后应清草稿：%+v", v.RoleEdit)
	}
	if !strings.Contains(strings.Join(v.RoleOptions, ","), "security") {
		t.Fatalf("保存后 RoleOptions 应刷新包含 security：%v", v.RoleOptions)
	}
	rt := findRoleTemplateSummary(v.RoleTemplates, "security")
	if rt == nil || rt.Name != "安全审阅" || rt.Source != "user" || !rt.Modified || rt.Sandbox != "workspace-write" ||
		len(rt.Members) != 2 || rt.Members[0].AgentID != "dsh-a" || rt.Members[1].Model != "model-c" ||
		rt.Approval != "never" || rt.Schema != "none" || len(rt.Owns) != 0 {
		t.Fatalf("保存后角色团队投影未刷新：%+v", rt)
	}

	// 内置编辑草稿不允许借 SetRoleDraftField 改模板字段；原有保存命令路径保持不变。
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("OpenRoleEditor(coder): %v", err)
	}
	if err := c.SetRoleDraftField("name", "X"); err == nil || !strings.Contains(err.Error(), "内置角色成员编辑草稿") {
		t.Fatalf("内置编辑草稿不应允许 SetRoleDraftField：%v", err)
	}
	c.CloseRoleEditor()
}

// TestM3RoleCreateFailureKeepsDraftAndCancelSwitchClear 覆盖失败保留 Notice/草稿，以及取消、切换会话清空。
func TestM3RoleCreateFailureKeepsDraftAndCancelSwitchClear(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: m3RoleCreateProjection(true)}}
	c := NewM3Controller(eng)
	if err := c.OpenNewRoleEditor(); err != nil {
		t.Fatalf("OpenNewRoleEditor: %v", err)
	}
	if err := c.SetRoleDraftField("role", "security"); err != nil {
		t.Fatalf("SetRoleDraftField(role): %v", err)
	}
	if err := c.SetRoleDraftField("name", "安全审阅"); err != nil {
		t.Fatalf("SetRoleDraftField(name): %v", err)
	}
	if err := c.SetRoleDraftField("prompt", "保留失败的提示词"); err != nil {
		t.Fatalf("SetRoleDraftField(prompt): %v", err)
	}
	if err := c.SetRoleMemberField(0, "localId", "lead"); err != nil {
		t.Fatalf("SetRoleMemberField localId: %v", err)
	}
	sentinel := errors.New("save-role-template 后端拒绝")
	eng.fail = sentinel
	if err := c.SaveRoleDraft(); !errors.Is(err, sentinel) {
		t.Fatalf("保存失败应返回后端错误：%v", err)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("后端拒绝不应留下成功命令：%+v", eng.cmds)
	}
	v := c.View()
	if v.RoleEdit == nil || v.RoleEdit.RoleID != "security" || v.RoleEdit.Name != "安全审阅" ||
		v.RoleEdit.Prompt != "保留失败的提示词" || !v.RoleEdit.Create {
		t.Fatalf("失败后应保留新建角色草稿与用户输入：%+v", v.RoleEdit)
	}
	if !strings.Contains(v.Notice, sentinel.Error()) {
		t.Fatalf("失败后 Notice 应展示真实错误：%q", v.Notice)
	}
	eng.fail = nil
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("清除故障后重试保存应成功：%v", err)
	}
	if c.View().RoleEdit != nil || len(eng.cmds) != 1 || eng.cmds[0].Kind != "save-role-template" {
		t.Fatalf("重试成功后应清草稿并仅留一条创建命令：draft=%+v cmds=%+v", c.View().RoleEdit, eng.cmds)
	}

	// 取消清空
	eng.cmds = nil
	if err := c.OpenNewRoleEditor(); err != nil {
		t.Fatalf("再次 OpenNewRoleEditor: %v", err)
	}
	_ = c.SetRoleDraftField("role", "temp")
	c.CloseRoleEditor()
	if c.View().RoleEdit != nil || len(eng.cmds) != 0 {
		t.Fatalf("取消应清空草稿且不发命令：draft=%+v cmds=%+v", c.View().RoleEdit, eng.cmds)
	}
	// 切换会话清空
	if err := c.OpenNewRoleEditor(); err != nil {
		t.Fatalf("OpenNewRoleEditor for switch: %v", err)
	}
	_ = c.SetRoleDraftField("name", "待丢弃")
	if err := c.SelectSession("s2"); err != nil {
		t.Fatalf("SelectSession(s2): %v", err)
	}
	if v := c.View(); v.RoleEdit != nil || v.ActiveSessionID != "s2" {
		t.Fatalf("切换会话应清空新建草稿：active=%q draft=%+v", v.ActiveSessionID, v.RoleEdit)
	}
	if err := c.SelectSession("s1"); err != nil {
		t.Fatalf("SelectSession(s1): %v", err)
	}
	if v := c.View(); v.RoleEdit != nil {
		t.Fatalf("切回旧会话不得恢复已丢弃草稿：%+v", v.RoleEdit)
	}
}

// TestM3RoleCreateLocalReadOnly 覆盖 LocalEngine/非能力后端：无入口、控制器拒绝且不建草稿/不发命令；
// 渲染只读说明，不显示可保存的新建按钮。
func TestM3RoleCreateLocalReadOnly(t *testing.T) {
	proj := m3RoleCreateProjection(false)
	eng := &m3FakeEngine{proj: proj}
	c := NewM3Controller(eng)
	if v := c.View(); v.RoleCatalogEditable {
		t.Fatalf("local 模拟投影的 RoleCatalogEditable 应为 false：%+v", v)
	}
	if err := c.OpenNewRoleEditor(); err == nil || !strings.Contains(err.Error(), "不可新建自定义角色") {
		t.Fatalf("LocalEngine 应真实拒绝新建并说明原因：%v", err)
	}
	if c.View().RoleEdit != nil || len(eng.cmds) != 0 {
		t.Fatalf("local 拒绝后不得建草稿/发命令：draft=%+v cmds=%+v", c.View().RoleEdit, eng.cmds)
	}

	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	if _, ok := tt.Find("新建自定义角色"); ok {
		t.Fatalf("local 渲染不应出现新建自定义角色入口；texts=%v", tt.Texts())
	}
	if !tt.HasText("当前后端只读（LocalEngine）") {
		t.Fatalf("local 角色团队卡应说明只读原因；texts=%v", tt.Texts())
	}

	// 真实 LocalEngine 的 Projection 能力同样必须为 false。
	local := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
	if NewM3Controller(local).View().RoleCatalogEditable {
		t.Fatal("真实 LocalEngine 的 RoleCatalogEditable 必须为 false")
	}
}

// TestM3RoleCreateTesterClickAndSave 用 MyGo Tester 真实点击：打开新建表单，填 ID/名称/Prompt/
// 成员 localId，添加第二个成员并选不同实例/模型，点击创建；断言只发新命令、刷新后角色/默认选项出现。
func TestM3RoleCreateTesterClickAndSave(t *testing.T) {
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
	m3RoleCreateClick(t, tt, bump, "新建自定义角色")
	if v := c.View(); v.RoleEdit == nil || !v.RoleEdit.Create {
		t.Fatalf("点击新建后应打开创建草稿：%+v", v.RoleEdit)
	}
	m3RoleCreateType(t, tt, bump, "小写 ID，如 security", "security")
	m3RoleCreateType(t, tt, bump, "角色名称", "安全审阅")
	m3RoleCreateType(t, tt, bump, "该角色的提示词（必填）", "你是安全审阅者。只报告，不修改。")
	m3RoleCreateType(t, tt, bump, "成员1 localId（字母数字_-，最长 32）", "lead")
	m3RoleCreateClick(t, tt, bump, "添加成员")
	if got := c.View().RoleEdit; got == nil || len(got.Members) != 2 {
		t.Fatalf("点击添加成员后应有 2 行：%+v", got)
	}
	m3RoleCreateType(t, tt, bump, "成员2 localId（字母数字_-，最长 32）", "helper")
	m3RoleCreatePick(t, tt, bump, "成员2 · dsh-a（DSH A）", "成员2 · dsh-b（DSH B）")
	m3RoleCreatePick(t, tt, bump, "成员2 · 跟随实例默认", "成员2 · model-c（Model C）")
	edit := c.View().RoleEdit
	if edit == nil || len(edit.Members) != 2 || edit.Members[0].LocalID != "lead" ||
		edit.Members[1].LocalID != "helper" || edit.Members[1].AgentID != "dsh-b" || edit.Members[1].Model != "model-c" {
		t.Fatalf("Tester 点击/键入后角色草稿不符：%+v", edit)
	}

	m3RoleCreateClick(t, tt, bump, "创建角色")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "save-role-template" {
		t.Fatalf("Tester 点击创建应只发一条 save-role-template：%+v", eng.cmds)
	}
	fields := eng.cmds[0].Fields
	if len(fields) != 9 || fields["role"] != "security" || fields["name"] != "安全审阅" ||
		fields["prompt"] != "你是安全审阅者。只报告，不修改。" ||
		fields["sandbox"] != "read-only" || fields["scope"] != "user" || fields["workspace"] != p7UIWorkspace ||
		fields["schema"] != "none" || fields["owns"] != "[]" {
		t.Fatalf("Tester 表单字段未正确进入创建命令：%+v", fields)
	}
	var members []roleMemberWire
	if err := json.Unmarshal([]byte(fields["members"]), &members); err != nil {
		t.Fatalf("Tester 创建命令 members JSON 非法: %v", err)
	}
	wantMembers := []roleMemberWire{
		{LocalID: "lead", Agent: "dsh-a"},
		{LocalID: "helper", Agent: "dsh-b", Model: "model-c"},
	}
	if !reflect.DeepEqual(members, wantMembers) {
		t.Fatalf("Tester 表单成员不符：got=%+v want=%+v", members, wantMembers)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("创建成功后表单应关闭：%+v", v.RoleEdit)
	}
	if !p7UIHasRole(v.RoleTemplates, "security") {
		t.Fatalf("保存刷新后角色团队应出现 security：%+v", v.RoleTemplates)
	}
	found := false
	for _, opt := range v.RoleOptions {
		if opt == "security" {
			found = true
		}
	}
	if !found {
		t.Fatalf("保存刷新后默认角色选项应出现 security：%v", v.RoleOptions)
	}
	if !tt.HasText("安全审阅（security）") {
		t.Fatalf("Tester 刷新后页面应出现新角色行；texts=%v", tt.Texts())
	}
}

// TestM3RoleCreateFullTeamKeepsMergeConfirmFirstClickable 用真实 1584×1067 窗口渲染完整角色团队
// （p7UIProjection(true)：3 个模板、新建入口、真实发现实例）与待确认合并卡：新增内容不得把既有
// “确认合并（需确认）”挤到固定 footer 后面；它必须仍可首次点击打开确认区，随后滚轮可达“确认提交”
// 并完成一次精确 package.merge（只发一次、原因原文进入 payload）。
func TestM3RoleCreateFullTeamKeepsMergeConfirmFirstClickable(t *testing.T) {
	f := newM3P4bFake(m3P4cMergeCard())
	f.proj = p7UIProjection(true)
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

	for _, label := range []string{
		"新建自定义角色", "需求分析师（analyst）", "代码编写者（coder）", "审阅者（reviewer）", "确认合并（需确认）",
	} {
		if !tt.HasText(label) {
			t.Fatalf("完整角色团队 + 合并卡页面缺少 %q；texts=%v", label, tt.Texts())
		}
	}
	mergeRect, ok := tt.Find("确认合并（需确认）")
	sendRect, sendOK := tt.Find("发送")
	if !ok || !sendOK {
		t.Fatalf("完整角色团队下应同时可见合并入口与固定 footer：merge=%v send=%v", ok, sendOK)
	}
	if mergeRect.Y+mergeRect.H > sendRect.Y {
		t.Fatalf("“确认合并（需确认）”应位于 footer 之上而不被遮挡：merge=%+v send=%+v", mergeRect, sendRect)
	}
	// 不滚动、首击即打开确认区（只打开，不发命令）。
	if err := tt.Click("确认合并（需确认）"); err != nil {
		t.Fatalf("完整角色团队下“确认合并（需确认）”必须首击可达：%v；merge=%+v send=%+v", err, mergeRect, sendRect)
	}
	bump()
	if c.View().CardConfirm == nil {
		t.Fatal("首击合并按钮应打开确认区")
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("首击只应打开确认区，不得发送命令：%+v", f.commandCopies())
	}
	assertSendFooterPinnedAtBottom(t, tt, "完整角色团队打开确认区后")
	if _, ok := tt.Find("确认提交"); !ok {
		t.Fatal("打开确认区后应存在“确认提交”")
	}

	// 完整团队内容更长：真实滚轮应仍能把确认区滚进可视区并聚焦原因输入。
	tt.Scroll(myui.Point{X: 800, Y: 500}, 0, 360)
	tt.Frame()
	focused := false
	for i := 0; i < 24; i++ {
		if err := tt.Focus("填写原因…"); err == nil {
			focused = true
			break
		}
		tt.Scroll(myui.Point{X: 800, Y: 500}, 0, 320)
		tt.Frame()
	}
	if !focused {
		t.Fatalf("完整角色团队下滚动后仍无法聚焦原因输入；texts=%v", tt.Texts())
	}
	const reason = "完整角色团队回归：已核对候选摘要，确认合并"
	tt.Type(reason)
	bump()
	if got := c.View().CardConfirm; got == nil || got.Reason != reason {
		t.Fatalf("原因输入未写入确认区：%+v", got)
	}
	submitted := false
	for i := 0; i < 24; i++ {
		if err := tt.Click("确认提交"); err == nil {
			submitted = true
			break
		}
		tt.Scroll(myui.Point{X: 800, Y: 500}, 0, 280)
		tt.Frame()
	}
	if !submitted {
		t.Fatalf("完整角色团队下填写原因后仍无法点击“确认提交”；texts=%v", tt.Texts())
	}
	bump()
	cmds := f.commandCopies()
	if len(cmds) != 1 || cmds[0].Kind != "package.merge" {
		t.Fatalf("完整角色团队下应恰发送一次 package.merge：%+v", cmds)
	}
	var payload struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(cmds[0].Payload, &payload); err != nil {
		t.Fatalf("确认提交 payload 非法：%v (%s)", err, cmds[0].Payload)
	}
	if payload.Reason != reason {
		t.Fatalf("确认提交原因不符：got=%q want=%q", payload.Reason, reason)
	}
}

// TestM3RoleCreateNarrowWindowOpensAndScrollsToForm 在 1024×768 真实桌面尺寸渲染 engine 真形
// 角色团队：需能滚动点击“新建自定义角色”打开表单，再滚动聚焦并输入名称，证明窄窗下创建
// 表单控件可达（不要求整个长表单同屏）。全程不发送保存命令。
func TestM3RoleCreateNarrowWindowOpensAndScrollsToForm(t *testing.T) {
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
	m3RoleCreateClick(t, tt, bump, "新建自定义角色")
	if v := c.View(); v.RoleEdit == nil || !v.RoleEdit.Create || v.RoleEdit.Name != "" {
		t.Fatalf("1024×768 点击新建后应打开空创建草稿：%+v", v.RoleEdit)
	}
	reachedName := false
	for i := 0; i < 24; i++ {
		if err := tt.Focus("角色名称"); err == nil {
			reachedName = true
			break
		}
		tt.Scroll(myui.Point{X: 700, Y: 300}, 0, 300)
		tt.Frame()
	}
	if !reachedName {
		t.Fatalf("1024×768 滚动后仍无法聚焦创建表单“角色名称”；texts=%v", tt.Texts())
	}
	tt.Type("窄窗安全审阅")
	bump()
	if got := c.View().RoleEdit; got == nil || got.Name != "窄窗安全审阅" {
		t.Fatalf("窄窗 Tester 输入未进入创建草稿：%+v", got)
	}
	reachedPrompt := false
	for i := 0; i < 24; i++ {
		if err := tt.Focus("该角色的提示词（必填）"); err == nil {
			reachedPrompt = true
			break
		}
		tt.Scroll(myui.Point{X: 700, Y: 300}, 0, 300)
		tt.Frame()
	}
	if !reachedPrompt {
		t.Fatalf("1024×768 滚动后仍无法聚焦创建表单 Prompt；texts=%v", tt.Texts())
	}
	tt.Type("窄窗下仍可到达角色提示词输入框。")
	bump()
	if got := c.View().RoleEdit; got == nil || got.Prompt != "窄窗下仍可到达角色提示词输入框。" {
		t.Fatalf("窄窗 Tester 输入 prompt 未进入创建草稿：%+v", got)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("仅打开/填写创建表单不得发送任何保存命令：%+v", eng.cmds)
	}
}

func p7UIHasRole(templates []RoleTemplateSummary, id string) bool {
	return findRoleTemplateSummary(templates, id) != nil
}
