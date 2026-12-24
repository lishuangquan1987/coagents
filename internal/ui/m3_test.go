package ui

import (
	"strings"
	"testing"

	"coagents/internal/agent"
)

type m3FakeEngine struct {
	proj Projection
	cmds []Command
	fail error
}

func (f *m3FakeEngine) Submit(cmd Command) error {
	if f.fail != nil {
		return f.fail
	}
	f.cmds = append(f.cmds, cmd)
	if cmd.Kind == "submit-input" {
		for i := range f.proj.Sessions {
			if f.proj.Sessions[i].ID == cmd.SessionID || (cmd.SessionID == "" && f.proj.Sessions[i].ID == f.proj.ActiveSessionID) {
				f.proj.Sessions[i].Frozen = true
				f.proj.Sessions[i].DefaultRole = cmd.Role
				f.proj.Sessions[i].Model = cmd.Model
				f.proj.Sessions[i].DriverID = cmd.DriverID
			}
		}
	}
	return nil
}

func (f *m3FakeEngine) Projection() Projection { return f.proj }

// m3ActionCapableFake 在 m3FakeEngine 上显式实现 M3PromptSource 与 M3StepActionEngine：
// 手工注入 enabled claims 的投影层测试必须由真正声明能力的引擎承载，否则控制器会按诚实语义禁用相关按钮。
type m3ActionCapableFake struct {
	*m3FakeEngine
}

func (f *m3ActionCapableFake) M3RunPrompt(runID string) (string, bool) {
	return "prompt for " + runID, true
}

func (f *m3ActionCapableFake) SubmitDetailAction(cmd DetailCommand) error { return nil }

func TestM3ChatViewRendersFullLeadAndSummaryBubbles(t *testing.T) {
	eng := &m3FakeEngine{}
	c := NewM3Controller(eng)

	leadBody := "spec.md 第 1 版\n" + strings.TrimSpace(strings.Repeat("完整正文行：目标、约束与验收标准不可被摘要替换。\n", 12)) + "\n结尾签名段 LEAD-FULL-TAIL"
	leadShort := "澄清问题：是否保留兼容旧配置？\n补充说明第二行"
	msgs := []Message{
		{ID: "m-sys", RunID: "run-1", Author: "system", Kind: "system", Body: "已跳过驱动自动扫描", Summary: "扫描跳过"},
		{ID: "m-lead-1", RunID: "run-1", Author: "analyst.analyst", Role: "analyst", Kind: "spec", Summary: "spec.md · 第 1 版", Body: leadBody, CollapseByDefault: true, Refs: []string{"step-lead-1"}},
		{ID: "m-lead-2", RunID: "run-1", Author: "analyst.analyst", Role: "analyst", Kind: "clarify", Body: leadShort},
		{ID: "m-coder", RunID: "run-1", Author: "coder.coder-1", Role: "coder", Kind: "coder-result", Summary: "WP-1 完成 · commit abc123 · 2 个文件 · 自测通过", Body: "WP-1 完成 · commit abc123", Refs: []string{"step-coder-1"}},
		{ID: "m-rev", RunID: "run-1", Author: "reviewer.r1", Role: "reviewer", Kind: "review-result", Summary: "审查未通过：1 blocker、0 major、2 minor", Body: "审查未通过：1 blocker、0 major、2 minor", Refs: []string{"step-rev-1"}},
		{ID: "m-user", RunID: "run-1", Author: "user", Kind: "user-input", Body: "请实现 M3 桌面"},
	}
	c.SetMessages(msgs)

	v := c.View()
	if len(v.Bubbles) != len(msgs) {
		t.Fatalf("气泡数应与消息一致：got %d want %d", len(v.Bubbles), len(msgs))
	}

	// 系统消息：明确系统来源，不冒用成员身份。
	if v.Bubbles[0].AuthorName != "系统" || v.Bubbles[0].Message.Author != "system" {
		t.Fatalf("系统消息必须标为系统来源：%+v", v.Bubbles[0])
	}

	// lead 全文保留在 Message.Body；默认折叠只预览前 3 行，ToggleFold 后 BodyText 为完整全文。
	leadBubble := v.Bubbles[1]
	if leadBubble.Message.Body != leadBody || !strings.Contains(leadBubble.Message.Body, "LEAD-FULL-TAIL") {
		t.Fatalf("lead 气泡 Message.Body 必须保留完整全文")
	}
	if !leadBubble.Collapsed || !leadBubble.CanToggle || strings.Contains(leadBubble.BodyText, "LEAD-FULL-TAIL") {
		t.Fatalf("长 lead 正文默认折叠且只显示预览：collapsed=%v bodyText=%q", leadBubble.Collapsed, leadBubble.BodyText)
	}
	c.ToggleFold("m-lead-1")
	afterExpand := c.View().Bubbles[1]
	if afterExpand.Collapsed || afterExpand.BodyText != leadBody {
		t.Fatalf("展开后 BodyText 必须等于完整全文：collapsed=%v len=%d wantLen=%d", afterExpand.Collapsed, len(afterExpand.BodyText), len(leadBody))
	}
	// 短 lead 正文也不降级为纯摘要，完整显示全文。
	if got := c.View().Bubbles[2]; got.BodyText != leadShort || got.Message.Body != leadShort {
		t.Fatalf("短 lead 消息正文不应被摘要替代：%+v", got)
	}

	// coder/reviewer 只展示摘要行 + refs，不把正文冒充全文。
	for _, idx := range []int{3, 4} {
		b := v.Bubbles[idx]
		if b.Summary == "" || b.BodyText != b.Summary || len(b.Refs) == 0 {
			t.Fatalf("coder/reviewer 气泡只应显示摘要行与 refs：%+v", b)
		}
	}

	// 头像/成员列表按固定角色顺序（analyst 在前，coder 其次，reviewer 最后），同名成员去重，不含 system/user。
	if len(v.Members) != 3 {
		t.Fatalf("成员头像条应去重且不含系统/用户：%+v", v.Members)
	}
	wantOrder := []string{"analyst.analyst", "coder.coder-1", "reviewer.r1"}
	for i, id := range wantOrder {
		if v.Members[i].MemberID != id || v.Members[i].Label == "" {
			t.Fatalf("成员顺序不符合固定角色顺序：index=%d got=%+v want=%s", i, v.Members[i], id)
		}
	}
}

func TestM3AvatarAndBubbleClickOpenMemberScopedDetail(t *testing.T) {
	eng := &m3FakeEngine{proj: Projection{
		ActiveSessionID: "s1",
		Sessions:        []SessionProjection{{ID: "s1", Dir: `E:\repo`}},
	}}
	c := NewM3Controller(eng)
	c.SetWindowWidth(NarrowWidthThreshold + 200)
	c.SetDraftInput("尚未发送的草稿内容")
	c.SetMessages([]Message{
		{ID: "m-coder", RunID: "run-9", Author: "coder.c1", Role: "coder", Summary: "WP-2 完成", Body: "WP-2 完成", Refs: []string{"step-2", "ev-2"}},
	})

	live := DetailLiveState{
		RunID: "run-9", MemberID: "coder.c1", StepID: "step-2", StepMemberID: "coder.c1",
		Status: "running", PromptStored: true,
	}
	claims := DetailClaims{AllowViewPrompt: true, AllowCancel: true, AllowRetry: true, AllowRework: true}

	// 点击头像打开成员详情。
	c.OpenMemberDetail("coder.c1", "step-2", "run-9", live, claims)
	v := c.View()
	if !v.DetailOpen || v.Detail.Mode != "drawer" {
		t.Fatalf("宽窗下应打开 drawer 详情：open=%v mode=%s", v.DetailOpen, v.Detail.Mode)
	}
	if v.Detail.Route.MemberID != "coder.c1" || v.Detail.Route.RunID != "run-9" || v.Detail.Route.StepID != "step-2" || v.Detail.Route.Key == "" {
		t.Fatalf("详情路由未绑定目标成员：%+v", v.Detail.Route)
	}
	if strings.Contains(v.Detail.Route.Key, "reviewer") || v.DetailView.MemberID != "coder.c1" {
		t.Fatalf("详情必须限定在目标成员，不混入其它成员：%+v", v.Detail)
	}
	if v.DetailTitle != "成员详情 · coder.c1" && !strings.Contains(v.DetailTitle, "coder.c1") {
		t.Fatalf("详情标题应包含成员标识：%q", v.DetailTitle)
	}
	// M3View.DetailView 含分页/过滤/动作按钮字段且无「暂停」。
	ids := map[string]bool{}
	for _, b := range v.DetailView.Actions {
		ids[b.ID] = true
		if b.ID == "pause" || b.Kind == "pause" || b.Label == "暂停" {
			t.Fatalf("详情面板绝不能出现「暂停」按钮：%+v", b)
		}
	}
	for _, want := range []string{DetailActionCopyPrompt, DetailActionCancel, DetailActionRetry, DetailActionRework} {
		if !ids[want] {
			t.Fatalf("详情动作缺少 %s：%+v", want, v.DetailView.Actions)
		}
	}
	if v.DetailView.Filter == "" || len(v.DetailView.FilterOptions) == 0 || v.DetailView.Page != 1 {
		t.Fatalf("详情视图应含过滤与分页状态：%+v", v.DetailView)
	}

	// 消息（带 refs）点击同样打开该成员详情；draft 在打开/关闭详情之间不丢。
	c.OpenMessageDetail("m-coder", live, claims)
	if !c.View().DetailOpen || c.View().Detail.Route.StepID != "step-2" {
		t.Fatalf("带 refs 的消息点击应打开对应成员详情：%+v", c.View().Detail)
	}
	c.HandleNavAction(v.Detail.BackAction)
	v = c.View()
	if v.DetailOpen || v.Detail.InDetail {
		t.Fatalf("返回群聊动作后应关闭详情：open=%v", v.DetailOpen)
	}
	if v.DraftInput != "尚未发送的草稿内容" || v.ChatRunID != "run-9" {
		t.Fatalf("关闭详情后应回到原群聊会话且不丢输入草稿：draft=%q chatRunID=%q", v.DraftInput, v.ChatRunID)
	}
	c.CloseDetail()
	if c.View().DetailOpen {
		t.Fatal("CloseDetail 后详情应保持关闭")
	}
}

func TestM3ActionButtonsBindFrozenAndStopEvidence(t *testing.T) {
	eng := &m3ActionCapableFake{m3FakeEngine: &m3FakeEngine{proj: Projection{
		ActiveSessionID: "s1",
		RoleTemplates: []RoleTemplateSummary{
			{ID: "analyst", Enabled: true},
			{ID: "coder", Enabled: true},
		},
		Sessions: []SessionProjection{{
			ID: "s1", Dir: `E:\repo`, Frozen: false, DefaultRole: "analyst", Model: "m-old", DriverID: "d1",
			Run: &RunProjection{RunID: "run-1", Status: "cancelling", OutputsClosed: true, StopEvidence: "cancel-sent"},
		}},
	}}}
	c := NewM3Controller(eng)
	v := c.View()
	if v.Frozen || !v.CanEditSelectors {
		t.Fatalf("未冻结会话选择器应可编辑：frozen=%v canEdit=%v", v.Frozen, v.CanEditSelectors)
	}
	if len(v.RoleOptions) == 0 || v.DefaultRole != "analyst" {
		t.Fatalf("默认角色与可选角色列表不正确：role=%q options=%v", v.DefaultRole, v.RoleOptions)
	}

	// 未冻结时触发选择器修改 -> 发 M1Engine.Submit 命令。
	if err := c.SetDefaultRole("coder"); err != nil {
		t.Fatalf("SetDefaultRole: %v", err)
	}
	if err := c.SetDefaultModel("m-new"); err != nil {
		t.Fatalf("SetDefaultModel: %v", err)
	}
	if len(eng.cmds) != 2 || eng.cmds[0].Kind != "set-default-role" || eng.cmds[0].Role != "coder" || eng.cmds[1].Kind != "set-model" || eng.cmds[1].Model != "m-new" {
		t.Fatalf("未冻结选择器修改应提交 Engine 命令：%+v", eng.cmds)
	}
	if v = c.View(); v.DefaultRole != "coder" || !v.CanEditSelectors {
		t.Fatalf("未冻结草稿角色应更新且仍可编辑：role=%q", v.DefaultRole)
	}

	// Engine 投影 Frozen=true 后选择器只读禁用，提交修改被拒绝且不发新命令。
	eng.proj.Sessions[0].Frozen = true
	eng.proj.Sessions[0].DefaultRole = "analyst"
	nCmds := len(eng.cmds)
	v = c.View()
	if !v.Frozen || v.CanEditSelectors {
		t.Fatalf("Engine Frozen=true 后选择器必须只读禁用：frozen=%v canEdit=%v", v.Frozen, v.CanEditSelectors)
	}
	if err := c.SetDefaultRole("coder"); err == nil {
		t.Fatal("冻结后修改默认角色必须返回错误")
	}
	if len(eng.cmds) != nCmds {
		t.Fatalf("冻结后拒绝的选择器修改不应发送 Engine 命令")
	}

	// 运行页按钮：输出关闭但副作用未证实时仍提示「停止未证实」。
	foundBanner := false
	for _, b := range v.Buttons {
		if strings.Contains(b.Reason, "停止未证实") || strings.Contains(b.Label, "停止未证实") {
			foundBanner = true
		}
	}
	if v.StopBanner == "" || !strings.Contains(v.StopBanner, "停止未证实") {
		t.Fatalf("输出关闭但工具/副作用未证实时必须有「停止未证实」警告：StopBanner=%q", v.StopBanner)
	}
	_ = foundBanner

	// 详情动作按钮按实时 claims 与停止事实计算：停止未证实时重试/打回禁用带原因。
	live := DetailLiveState{
		RunID: "run-1", MemberID: "coder.c1", StepID: "st-1", Status: "cancelling",
		ClosedOutputs: true, CancelRequested: true,
	}
	claims := DetailClaims{AllowViewPrompt: true, AllowCancel: true, AllowRetry: true, AllowRework: true}
	c.OpenMemberDetail("coder.c1", "st-1", "run-1", live, claims)
	for _, b := range c.View().DetailView.Actions {
		if (b.ID == DetailActionRetry || b.ID == DetailActionRework) && (!b.Disabled || !strings.Contains(b.Reason, "停止未证实")) {
			t.Fatalf("停止未证实时 %s 必须禁用并给出原因：%+v", b.ID, b)
		}
	}

	// 传入完整停止证据 + Caps 后重试/打回启用；权限收紧后立即禁用。
	live.Status = "cancelled"
	live.ProcessTreeReaped = true
	live.ToolsStopped = true
	live.EffectsStopped = true
	live.CancelRequested = false
	live.Caps = agent.Caps{Resume: true}
	c.OpenMemberDetail("coder.c1", "st-1", "run-1", live, claims)
	for _, b := range c.View().DetailView.Actions {
		if b.ID == DetailActionRetry && b.Disabled {
			t.Fatalf("停止证据齐全且有权限时重试应可用：%+v", b)
		}
	}
	claims.AllowRework = false
	c.OpenMemberDetail("coder.c1", "st-1", "run-1", live, claims)
	for _, b := range c.View().DetailView.Actions {
		if b.ID == DetailActionRework && (!b.Disabled || b.Reason == "") {
			t.Fatalf("claims 撤销打回权限后打回必须禁用并注明原因：%+v", b)
		}
	}
}

func TestM3WindowWidthSwitchesDrawerAndFullPage(t *testing.T) {
	c := NewM3Controller(&m3FakeEngine{})
	c.SetWindowWidth(NarrowWidthThreshold + 100)
	live := DetailLiveState{
		RunID: "run-5", MemberID: "reviewer.r2", StepID: "step-9", StepMemberID: "reviewer.r2",
		Status: "completed", PromptStored: true,
		ProcessTreeReaped: true, ClosedOutputs: true, ToolsStopped: true, EffectsStopped: true,
	}
	claims := DetailClaims{AllowViewPrompt: true, AllowRetry: true, AllowRework: true}
	c.SetDraftInput("切窗口宽度时保留草稿")

	c.OpenMemberDetail("reviewer.r2", "step-9", "run-5", live, claims)
	v := c.View()
	if v.DetailPresentation != "drawer" {
		t.Fatalf("宽窗应为 drawer，实际 %s", v.DetailPresentation)
	}

	// 调整详情页码（通过分页接口）以验证宽度切换不丢页码。
	c.SetDetailFilter("tool")
	c.SetDetailPage(3)

	c.SetWindowWidth(NarrowWidthThreshold - 1)
	v = c.View()
	if v.DetailPresentation != "page" || v.Layout.DetailMode != "page" {
		t.Fatalf("窄窗应切换为整页 page：got %s layout=%s", v.DetailPresentation, v.Layout.DetailMode)
	}
	if !v.DetailOpen || v.DetailView.Hidden || v.DetailPage.Hidden {
		t.Fatalf("窄窗整页详情必须可见且不隐藏控件：open=%v hidden=%v", v.DetailOpen, v.DetailView.Hidden)
	}
	if v.Detail.Route.MemberID != "reviewer.r2" || v.DetailView.MemberID != "reviewer.r2" {
		t.Fatalf("宽度切换不得丢失当前选中成员：%+v", v.Detail.Route)
	}
	if v.DetailView.Page != 3 || v.Detail.Page.Page != 3 {
		t.Fatalf("宽度切换不得丢失当前页码：DetailView.Page=%d DetailPage.Page=%d", v.DetailView.Page, v.DetailPage.Page)
	}
	if v.DetailPage.BackAction.Kind != "back-to-chat" && v.Detail.BackAction.Kind != "back-to-chat" {
		t.Fatalf("窄窗整页详情必须提供返回群聊按钮动作：%+v", v.DetailPage.BackAction)
	}
	if v.DraftInput != "切窗口宽度时保留草稿" {
		t.Fatalf("宽度切换不得清空草稿：%q", v.DraftInput)
	}

	// 再切回宽窗，仍为原成员、原页码与 drawer。
	c.SetWindowWidth(NarrowWidthThreshold)
	v = c.View()
	if v.DetailPresentation != "drawer" || v.Detail.Route.MemberID != "reviewer.r2" || v.DetailView.Page != 3 || v.DetailView.Filter != "tool" {
		t.Fatalf("切回宽窗后应保持 drawer 且不丢成员/页码/过滤：%+v", v)
	}
}
