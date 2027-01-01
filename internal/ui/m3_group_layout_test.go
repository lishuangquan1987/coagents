package ui

import (
	"errors"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

func m3GroupTextsContain(texts []string, want string) bool {
	for _, text := range texts {
		if strings.Contains(text, want) {
			return true
		}
	}
	return false
}

// m3GroupLayoutStaticView 返回确定性展示夹具；其中 Bubbles 是测试用视觉样本消息，不是真实 DSH 运行输出。
// 目的仅是断言新群聊标签/角色动态/无 run=；真实 controller 投影路径另由同文件 controller 测试覆盖。
func m3GroupLayoutStaticView() M3View {
	return M3View{
		Width:            1584,
		DefaultRole:      "analyst",
		ActiveSessionID:  "s1",
		Workspace:        p7UIWorkspace,
		RoleOptions:      []string{"analyst", "coder", "reviewer"},
		CanEditSelectors: true,
		RoleTemplates: []RoleTemplateSummary{
			{
				ID: "analyst", Name: "需求分析者", Enabled: true, Source: "builtin",
				Members: []RoleMemberSummary{{LocalID: "analyst", MemberID: "analyst.analyst", AgentID: "dsh-a", ModelMode: "follow"}},
			},
			{
				ID: "coder", Name: "代码编写者", Enabled: true, Source: "builtin",
				Members: []RoleMemberSummary{{LocalID: "c1", MemberID: "coder.c1", AgentID: "dsh-a", Model: "model-a", ModelMode: "pick"}},
			},
			{
				ID: "reviewer", Name: "代码审核者", Enabled: true, Source: "builtin",
				Members: []RoleMemberSummary{{LocalID: "r1", MemberID: "reviewer.r1", AgentID: "dsh-b", ModelMode: "follow"}},
			},
		},
		DiscoveryInstances: []DriverInstance{
			{ID: "dsh-a", Label: "DSH A"},
			{ID: "dsh-b", Label: "DSH B"},
		},
		Bubbles: []BubbleView{
			{
				Message:    Message{ID: "u1", RunID: "run-d1", Author: "user", Kind: "user-input", Body: "写一个计算器"},
				AuthorName: "我", BodyText: "写一个计算器",
			},
			{
				Message:    Message{ID: "a1", RunID: "run-d1", Author: "analyst.analyst", Role: "analyst", Kind: "spec", Body: "需求已明确：四则运算、历史记录与桌面窗口。"},
				AuthorName: "analyst.analyst", BodyText: "需求已明确：四则运算、历史记录与桌面窗口。",
			},
			{
				Message:    Message{ID: "c1", RunID: "run-d1", Author: "coder.c1", Role: "coder", Kind: "coder-result", Summary: "计算器核心与界面实现中", Body: "计算器完整正文"},
				AuthorName: "coder.c1", BodyText: "计算器核心与界面实现中", Summary: "计算器核心与界面实现中",
			},
			{
				Message:    Message{ID: "r1", RunID: "run-d1", Author: "reviewer.r1", Role: "reviewer", Kind: "review", Summary: "正在核对边界条件与历史记录。", Body: "审阅完整正文"},
				AuthorName: "reviewer.r1", BodyText: "正在核对边界条件与历史记录。", Summary: "正在核对边界条件与历史记录。",
			},
		},
	}
}

func TestM3GroupLayoutDefaultChatThenSettingsAndRoles(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: p7UIProjection(true)}}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1584)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	t.Cleanup(tt.Close)
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	texts := tt.Texts()
	for _, want := range []string{"项目", "群聊", "设置", "角色动态", "角色", "管理角色"} {
		if !m3GroupTextsContain(texts, want) {
			t.Fatalf("默认群聊布局应包含 %q；texts=%v", want, texts)
		}
	}
	for _, hidden := range []string{"会话规则与选择器", "角色团队（多成员 / 多实例）", "本机 Agent CLI"} {
		if m3GroupTextsContain(texts, hidden) {
			t.Fatalf("默认群聊视图不应直接铺开 %q；texts=%v", hidden, texts)
		}
	}

	if err := tt.Click("设置"); err != nil {
		t.Fatalf("点击顶部设置失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	texts = tt.Texts()
	for _, want := range []string{"设置", "返回群聊", "工作区", "打开工作区", "会话规则与选择器", "默认角色", "模型", "默认 agent（实例）", "本机 Agent CLI"} {
		if !m3GroupTextsContain(texts, want) {
			t.Fatalf("设置面板应包含 %q；texts=%v", want, texts)
		}
	}
	if m3GroupTextsContain(texts, "角色团队（多成员 / 多实例）") {
		t.Fatalf("设置面板不应包含角色团队编辑器；texts=%v", texts)
	}

	if err := tt.Click("返回群聊"); err != nil {
		t.Fatalf("点击返回群聊失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if !m3GroupTextsContain(tt.Texts(), "角色动态") || m3GroupTextsContain(tt.Texts(), "会话规则与选择器") {
		t.Fatalf("返回后应回到群聊且设置不可见；texts=%v", tt.Texts())
	}

	if err := tt.Click("管理角色"); err != nil {
		t.Fatalf("点击底部管理角色失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	texts = tt.Texts()
	for _, want := range []string{"角色", "返回群聊", "角色团队（多成员 / 多实例）", "需求分析师（analyst）", "新建自定义角色", "编辑角色", "编辑成员"} {
		if !m3GroupTextsContain(texts, want) {
			t.Fatalf("角色面板应包含 %q；texts=%v", want, texts)
		}
	}
	if m3GroupTextsContain(texts, "会话规则与选择器") {
		t.Fatalf("角色面板不应同时显示会话规则与选择器；texts=%v", texts)
	}

	if err := tt.Click("编辑成员"); err != nil {
		t.Fatalf("角色面板点击编辑成员失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	if v := c.View(); v.RoleEdit == nil || v.RoleEdit.RoleID != "analyst" {
		t.Fatalf("角色面板编辑成员应打开既有成员草稿：%+v", v.RoleEdit)
	}
	if !m3GroupTextsContain(tt.Texts(), "保存成员") {
		t.Fatalf("成员编辑表单应出现保存成员；texts=%v", tt.Texts())
	}

	// 从顶部群聊回到默认布局，再点击底部具体角色按钮：应进入角色面板并打开该角色成员编辑器。
	if err := tt.Click("群聊"); err != nil {
		t.Fatalf("点击顶部群聊失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	if err := tt.Click("需求分析师（1 个成员）"); err != nil {
		t.Fatalf("点击角色坞需求分析师失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	if v := c.View(); v.RoleEdit == nil || v.RoleEdit.RoleID != "analyst" {
		t.Fatalf("点击角色坞具体角色应打开该角色成员编辑：%+v", v.RoleEdit)
	}
	if !m3GroupTextsContain(tt.Texts(), "保存成员") {
		t.Fatalf("从角色坞进入后应显示成员编辑器；texts=%v", tt.Texts())
	}
}

func TestM3GroupLayoutBubblesShowRoleMemberInstanceAndLatestActivity(t *testing.T) {
	v := m3GroupLayoutStaticView()
	var openedRole string
	actions := M3Actions{OpenRoleEditor: func(roleID string) { openedRole = roleID }}
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(v, nil, actions, nil)
	}, 1584, 1067)
	t.Cleanup(tt.Close)
	tt.Frame()
	texts := tt.Texts()
	joined := strings.Join(texts, "\n")
	for _, want := range []string{
		"需求分析者：analyst", "代码编写者：c1", "代码审核者：r1",
		"DSH A", "model-a", "DSH B",
		"最新：需求已明确：四则运算、历史记录与桌面窗口。",
		"最新：计算器核心与界面实现中",
		"最新：正在核对边界条件与历史记录。",
		"写一个计算器",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("群聊应显示 %q；texts=%v", want, texts)
		}
	}
	if strings.Contains(joined, "run=") {
		t.Fatalf("群聊优先布局不应把 run=/kind 技术串直接显示给用户；texts=%v", texts)
	}
	if err := tt.Click("管理角色 · 代码编写者"); err != nil {
		t.Fatalf("点击角色动态管理按钮失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if openedRole != "coder" {
		t.Fatalf("角色动态管理按钮应把真实角色 ID 交给既有 OpenRoleEditor，got=%q", openedRole)
	}
	if !m3GroupTextsContain(tt.Texts(), "角色团队（多成员 / 多实例）") {
		t.Fatalf("点击角色动态管理后应进入角色面板；texts=%v", tt.Texts())
	}
}

func TestM3GroupLayoutNarrowWindowKeepsRoleDockAndComposer(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: p7UIProjection(true)}}
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	t.Cleanup(tt.Close)
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	bump()
	texts := tt.Texts()
	for _, want := range []string{"设置", "群聊", "角色动态", "需求分析师（1 个成员）", "管理角色", "发送"} {
		if !m3GroupTextsContain(texts, want) {
			t.Fatalf("1024 默认群聊应包含 %q；texts=%v", want, texts)
		}
	}
	if m3GroupTextsContain(texts, "会话规则与选择器") || m3GroupTextsContain(texts, "角色团队（多成员 / 多实例）") {
		t.Fatalf("1024 默认群聊不应直接铺开设置/角色团队；texts=%v", texts)
	}
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("1024 点击设置失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if !m3GroupTextsContain(tt.Texts(), "会话规则与选择器") {
		t.Fatalf("1024 设置面板应可显示会话规则与选择器；texts=%v", tt.Texts())
	}
	if err := tt.Click("返回群聊"); err != nil {
		t.Fatalf("1024 设置面板返回群聊失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("管理角色"); err != nil {
		t.Fatalf("1024 点击管理角色失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if !m3GroupTextsContain(tt.Texts(), "角色团队（多成员 / 多实例）") {
		t.Fatalf("1024 角色面板应显示角色团队；texts=%v", tt.Texts())
	}
}

func TestM3GroupLayoutPublicRenderDesktopUsesGroupRoot(t *testing.T) {
	v := m3GroupLayoutStaticView()
	actions := M3Actions{}
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		RenderM3Desktop(&v, actions)
	}, 1584, 1067)
	t.Cleanup(tt.Close)
	tt.Frame()
	texts := tt.Texts()
	if !m3GroupTextsContain(texts, "设置") || !m3GroupTextsContain(texts, "角色动态") || !m3GroupTextsContain(texts, "管理角色") {
		t.Fatalf("公开 RenderM3Desktop 应渲染 D1 群聊布局；texts=%v", texts)
	}
	for _, hidden := range []string{"会话规则与选择器", "角色团队（多成员 / 多实例）", "本机 Agent CLI"} {
		if m3GroupTextsContain(texts, hidden) {
			t.Fatalf("RenderM3Desktop 默认不应铺开 %q；texts=%v", hidden, texts)
		}
	}
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("RenderM3Desktop 点击设置失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if !m3GroupTextsContain(tt.Texts(), "会话规则与选择器") {
		t.Fatalf("RenderM3Desktop 设置面板应显示会话规则与选择器；texts=%v", tt.Texts())
	}
}

func TestM3GroupLayoutSettingsModelTypingAcceptedAndRejected(t *testing.T) {
	// 成功输入：设置面板内模型输入走真实 controller/actions，不因布局迁移丢焦点或丢草稿。
	eng, c := newM3DefaultAgentUIEnv(false)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	t.Cleanup(tt.Close)
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("设置面板打开失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	if err := tt.Focus("留空跟随 CLI 默认"); err != nil {
		t.Fatalf("设置面板聚焦模型输入框失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Type("x")
	bump()
	got := selectorInputVisibleValue(t, tt, "留空跟随 CLI 默认")
	if got == "model-a" || !strings.Contains(got, "model-a") || !strings.Contains(got, "x") {
		t.Fatalf("D1 设置面板成功输入模型后应保留 model-a+x，实际 %q；texts=%v", got, tt.Texts())
	}
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "set-model" || eng.cmds[0].Model != got {
		t.Fatalf("D1 设置面板成功输入应只发一条与输入框一致的 set-model：cmds=%+v input=%q", eng.cmds, got)
	}
	if v := c.View(); v.Model != got || c.m1.View().Draft.Model != got {
		t.Fatalf("D1 设置面板成功后 M3/M1 模型应为 %q：view=%q draft=%q", got, v.Model, c.m1.View().Draft.Model)
	}

	// 拒绝输入：同一新布局设置面板仍按 C7 规则回同步模型并显示 Notice，零成功命令、草稿保持旧值。
	eng2, c2 := newM3DefaultAgentUIEnv(false)
	eng2.failKind = "set-model"
	eng2.failErr = errors.New("后端拒绝：模型不可用")
	rev2 := myui.NewSignal(0)
	tt2 := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c2.View(), c2, defaultM3Actions(c2, M3Actions{}), rev2)
	}, 1584, 1067)
	t.Cleanup(tt2.Close)
	tt2.Frame()
	if err := tt2.Click("设置"); err != nil {
		t.Fatalf("D1 拒绝用例打开设置失败：%v；texts=%v", err, tt2.Texts())
	}
	tt2.Frame()
	if err := tt2.Focus("留空跟随 CLI 默认"); err != nil {
		t.Fatalf("D1 拒绝用例聚焦模型输入框失败：%v；texts=%v", err, tt2.Texts())
	}
	tt2.Type("x")
	rev2.Update(func(n int) int { return n + 1 })
	tt2.Frame()
	after := selectorInputVisibleValue(t, tt2, "留空跟随 CLI 默认")
	if after != "model-a" {
		t.Fatalf("D1 设置面板被拒绝后模型输入框应回真实旧值 model-a，实际 %q；texts=%v", after, tt2.Texts())
	}
	if len(eng2.cmds) != 0 {
		t.Fatalf("D1 设置面板被拒绝后不应有成功命令：%+v", eng2.cmds)
	}
	if v := c2.View(); v.Model != "model-a" || c2.m1.View().Draft.Model != "model-a" {
		t.Fatalf("D1 设置面板被拒绝后 View/Draft 应保持 model-a：view=%q draft=%q", v.Model, c2.m1.View().Draft.Model)
	}
	selectorNoticeVisible(t, tt2, "后端拒绝")
}

func TestM3GroupLayoutSystemMessageStaysSystemEvent(t *testing.T) {
	_, c := newM3DefaultAgentUIEnv(false)
	c.SetMessages([]Message{{ID: "sys-1", RunID: "run-1", Author: "system", Kind: "system", Body: "系统事件：自动扫描已跳过"}})
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	t.Cleanup(tt.Close)
	tt.Frame()
	texts := tt.Texts()
	if !tt.HasText("系统") || !tt.HasText("系统事件：自动扫描已跳过") {
		t.Fatalf("system 事件应保留居中「系统」标签与正文；texts=%v", texts)
	}
	if tt.HasText("system：system") {
		t.Fatalf("system 消息不应被伪装成角色作者：texts=%v", texts)
	}
	if tt.HasText("查看详情") {
		t.Fatalf("system 事件不应提供必然失败的查看详情操作；texts=%v", texts)
	}
	_ = tt.Click("系统")
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()
	if v := c.View(); v.DetailOpen || strings.Contains(v.Notice, "非成员") {
		t.Fatalf("点击系统标签不应触发成员详情或非成员 Notice：open=%v notice=%q", v.DetailOpen, v.Notice)
	}
}

func TestM3GroupLayoutRolePanelShowsSaveRejectionNotice(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: p7UIProjection(true)}}
	const sentinel = "REVIEW_SENTINEL_ROLE_SAVE_REJECTED"
	eng.fail = errors.New(sentinel)
	c := NewM3Controller(eng)
	c.SetWindowWidth(1584)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	t.Cleanup(tt.Close)
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	if err := tt.Click("管理角色"); err != nil {
		t.Fatalf("点击管理角色失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	if err := tt.Click("编辑成员"); err != nil {
		t.Fatalf("点击编辑成员失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	if err := tt.Click("保存成员"); err != nil {
		t.Fatalf("点击保存成员失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	v := c.View()
	if v.RoleEdit == nil {
		t.Fatalf("保存失败应保留成员编辑草稿：%+v", v.RoleEdit)
	}
	if !strings.Contains(v.Notice, sentinel) {
		t.Fatalf("保存失败应写入真实 Notice：%q", v.Notice)
	}
	selectorNoticeVisible(t, tt, sentinel)
	if len(eng.cmds) != 0 {
		t.Fatalf("保存拒绝不应记录成功命令：%+v", eng.cmds)
	}
}

func TestM3GroupLayoutRoleDynamicRefreshesWhenRoleCatalogChangesOnSessionSwitch(t *testing.T) {
	eng, c := newM3DefaultAgentUIEnv(false)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	t.Cleanup(tt.Close)
	tt.Frame()
	if !tt.HasText("管理角色 · 需求分析师") || !tt.HasText("需求分析师（1 个成员）") {
		t.Fatalf("初始群聊应显示旧角色目录；texts=%v", tt.Texts())
	}
	if err := c.SelectSession("s1"); err != nil {
		t.Fatalf("SelectSession(s1): %v", err)
	}
	// 模拟真实 Backend 切到另一个工作区后返回的仅一个角色目录（非新命令/非伪造状态）。
	eng.proj.ActiveSessionID = "s1"
	eng.proj.Sessions[0].DefaultRole = "security"
	eng.proj.RoleTemplates = []RoleTemplateSummary{{
		ID: "security", Name: "安全审阅者", Enabled: true, Source: "user", Sandbox: "read-only",
		MembersEditable: true,
		Members:         []RoleMemberSummary{{LocalID: "sec", MemberID: "security.sec", AgentID: "dsh-b"}},
	}}
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()
	texts := tt.Texts()
	if !m3GroupTextsContain(texts, "安全审阅者（1 个成员）") || !m3GroupTextsContain(texts, "管理角色 · 安全审阅者") {
		t.Fatalf("切会话/角色目录变化后角色坞与角色动态都应即时刷新：texts=%v", texts)
	}
	for _, stale := range []string{"管理角色 · 需求分析师", "需求分析师（1 个成员）", "管理角色 · 代码编写者"} {
		if m3GroupTextsContain(texts, stale) {
			t.Fatalf("角色目录已变但群聊仍显示旧角色 %q；texts=%v", stale, texts)
		}
	}
}

func TestM3GroupLayoutRoleTemplateErrorShownInsteadOfZeroMembers(t *testing.T) {
	v := M3View{
		Width: 1584, BackendKind: "engine", RoleCatalogEditable: true,
		Workspace: p7UIWorkspace, ActiveSessionID: "s1",
		RoleTemplates: []RoleTemplateSummary{{
			ID: "analyst", Name: "需求分析者", Enabled: true, Error: "模板 TOML 解析失败：缺少 prompt 字段",
		}},
	}
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(v, nil, M3Actions{}, nil)
	}, 1584, 1067)
	t.Cleanup(tt.Close)
	tt.Frame()
	texts := tt.Texts()
	for _, want := range []string{"需求分析者（加载失败）", "加载失败", "角色模板加载失败：模板 TOML 解析失败：缺少 prompt 字段"} {
		if !m3GroupTextsContain(texts, want) {
			t.Fatalf("模板加载失败时应显示真实错误 %q；texts=%v", want, texts)
		}
	}
	for _, bad := range []string{"需求分析者（0 个成员）", "0 个成员", "最新：暂无活动记录"} {
		if m3GroupTextsContain(texts, bad) {
			t.Fatalf("成员未知时不应显示 %q；texts=%v", bad, texts)
		}
	}
}

func TestM3GroupLayoutOnboardingHidesInertPanelButtons(t *testing.T) {
	v := M3View{BackendKind: "local"}
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(v, nil, M3Actions{}, nil)
	}, 1024, 768)
	t.Cleanup(tt.Close)
	tt.Frame()
	for _, label := range []string{"设置", "群聊"} {
		if _, ok := tt.Find(label); ok {
			t.Fatalf("onboarding 期间不应显示无效的面板按钮 %q；texts=%v", label, tt.Texts())
		}
	}
}

func TestM3GroupLayoutPageDetailAutoScrollsAt640(t *testing.T) {
	items := []DetailItemView{
		{Seq: 1, Kind: "text", Body: "640 新群聊整页详情的真实点击样本。"},
		{Seq: 2, Kind: "tool", Body: "bash-output-without-spaces-abcdefghijklmnopqrstuvwxyz0123456789", Truncated: true},
	}
	eng, c := newM3DetailRenderController(640, items)
	c.SetMessages([]Message{{ID: "bub-1", RunID: "run-1", Author: "analyst.a1", Role: "analyst", Kind: "text", Body: "点开详情的群聊样本消息"}})
	c.CloseDetail()
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 640, 560)
	t.Cleanup(tt.Close)
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	if c.View().DetailOpen {
		t.Fatal("640 前置详情应关闭，模拟真实从群聊打开路径")
	}
	clicked := false
	for i := 0; i < 24; i++ {
		if err := tt.Click("查看详情"); err == nil {
			clicked = true
			break
		}
		// 滚轮点在标题/阶段条附近的主滚动区，避开群聊消息流的内层 ScrollView。
		tt.Scroll(myui.Point{X: 460, Y: 150}, 0, 180)
		tt.Frame()
	}
	if !clicked {
		rect, ok := tt.Find("查看详情")
		t.Fatalf("640 滚动后未能点击群聊样本气泡的查看详情；found=%v rect=%+v texts=%v", ok, rect, tt.Texts())
	}
	bump()
	if v := c.View(); !v.DetailOpen || v.DetailPresentation != DetailPresentationPage {
		t.Fatalf("640 从群聊查看详情应为整页：open=%v presentation=%q notice=%q", v.DetailOpen, v.DetailPresentation, v.Notice)
	}
	for _, want := range []string{"成员详情 · analyst.a1", "整页详情", "← 返回群聊"} {
		if !tt.HasText(want) {
			t.Fatalf("640 新群聊整页详情缺少 %q；texts=%v", want, tt.Texts())
		}
		consoleDetailVisibleRect(t, tt, want)
	}
	if err := tt.Click("← 返回群聊"); err != nil {
		t.Fatalf("640 详情打开后首屏直接点击返回群聊失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	if c.View().DetailOpen {
		t.Fatal("640 点击返回后详情应关闭")
	}
	if !tt.HasText("角色动态") {
		t.Fatalf("640 返回后应回到群聊；texts=%v", tt.Texts())
	}
	consoleDetailVisibleRect(t, tt, "角色动态")
	if len(eng.commands()) != 0 {
		t.Fatalf("640 群聊打开/返回详情不得发送 Engine 命令：%+v", eng.commands())
	}
}

// TestM3GroupLayoutTopbarButtonsSurvivePeriodicRefresh 回归 R120 真窗发现：顶栏「设置」「群聊」
// 曾在 ui.Dynamic 内随 400ms rev tick 重建 ant.Button，按下跨 tick 后抬起丢点击/UIA id 不稳。
// 改为静态 Row + 按 onboarding/panel 键 DynamicOn 后，未变的 tick 不应替换按钮；按跨 tick 抬起仍生效。
func TestM3GroupLayoutTopbarButtonsSurvivePeriodicRefresh(t *testing.T) {
	v := m3GroupLayoutStaticView()
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(v, nil, M3Actions{}, rev)
	}, 1584, 1067)
	t.Cleanup(tt.Close)
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	rect, ok := tt.Find("设置")
	if !ok {
		t.Fatalf("顶栏缺少设置按钮；texts=%v", tt.Texts())
	}
	center := rect.Center()
	tt.PressButton(center, 0, 1)
	bump()
	bump()
	rectMid, ok := tt.Find("设置")
	if !ok || rectMid.Center() != center {
		t.Fatalf("周期 tick 后设置按钮丢失或移动：ok=%v rect=%+v center=%+v；texts=%v", ok, rectMid, center, tt.Texts())
	}
	if tt.HasText("会话规则与选择器") {
		t.Fatalf("按下跨 tick 尚未抬起时不应提前打开设置面板；texts=%v", tt.Texts())
	}
	tt.ReleaseButton(center, 0)
	bump()
	if !tt.HasText("会话规则与选择器") || !tt.HasText("返回群聊") {
		t.Fatalf("设置按钮按下跨 tick 后抬起应打开设置面板；texts=%v", tt.Texts())
	}
	if tt.HasText("角色动态") {
		t.Fatalf("打开设置后不应仍显示群聊角色动态；texts=%v", tt.Texts())
	}

	// 同一规则用于返回群聊按钮：按下期间跨 tick，抬起后必须回到默认群聊。
	rect2, ok := tt.Find("群聊")
	if !ok {
		t.Fatalf("顶栏缺少群聊按钮；texts=%v", tt.Texts())
	}
	center2 := rect2.Center()
	tt.PressButton(center2, 0, 1)
	bump()
	bump()
	tt.ReleaseButton(center2, 0)
	bump()
	if !tt.HasText("角色动态") || tt.HasText("会话规则与选择器") {
		t.Fatalf("群聊按钮按下跨 tick 后抬起应返回群聊；texts=%v", tt.Texts())
	}
}
