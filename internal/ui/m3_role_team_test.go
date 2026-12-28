package ui

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/agent"
)

const p7UIWorkspace = `E:\repo`

// p7UIProjection 构造 M3 角色团队测试投影：3 个角色（builtin/user/workspace 三种来源，含真实成员摘要）
// 与 5 个发现实例（2 available 支持模型覆盖、1 available 不支持覆盖、pending-driver、broken）。
// editable 控制 MembersEditable/RoleCatalogEditable：true 模拟 workbench.Backend（engine 后端），false 模拟 LocalEngine。
func p7UIProjection(editable bool) Projection {
	return Projection{
		ActiveSessionID: "s1", RoleCatalogEditable: editable,
		Sessions: []SessionProjection{
			{ID: "s1", Dir: p7UIWorkspace, Frozen: true, DefaultRole: "analyst"},
			{ID: "s2", Dir: `E:\repo2`, Frozen: false, DefaultRole: "analyst"},
		},
		RoleTemplates: []RoleTemplateSummary{
			{
				ID: "analyst", Name: "需求分析师", Enabled: true, Source: "builtin", Sandbox: "read-only",
				MembersEditable: editable, Modified: false,
				Members: []RoleMemberSummary{
					{LocalID: "analyst", MemberID: "analyst.analyst", AgentID: "dsh-a", Model: "", ModelMode: "follow"},
				},
			},
			{
				ID: "coder", Name: "代码编写者", Enabled: true, Source: "user", Sandbox: "workspace-write",
				MembersEditable: editable, Modified: true,
				Members: []RoleMemberSummary{
					{LocalID: "c1", MemberID: "coder.c1", AgentID: "dsh-a", Model: "model-a", ModelMode: "pick"},
				},
			},
			{
				ID: "reviewer", Name: "审阅者", Enabled: true, Source: "workspace", Sandbox: "read-only",
				MembersEditable: editable, Modified: true,
				Members: []RoleMemberSummary{
					{LocalID: "r1", MemberID: "reviewer.r1", AgentID: "dsh-b", Model: "", ModelMode: "follow"},
				},
			},
		},
		Discovery: DiscoveryProjection{Instances: []DriverInstance{
			{
				ID: "dsh-a", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH A", Status: agent.AgentAvailable,
				Caps:    agent.Caps{JSONStream: true, Resume: true, Sandbox: true, ModelOverride: true},
				Models:  []agent.ModelInfo{{ID: "model-a", Name: "Model A"}, {ID: "model-b", Name: "Model B"}},
				Missing: []string{"none"},
			},
			{
				ID: "dsh-b", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH B", Status: agent.AgentAvailable,
				Caps:    agent.Caps{JSONStream: true, Resume: true, Sandbox: true, ModelOverride: true},
				Models:  []agent.ModelInfo{{ID: "model-b", Name: "Model B"}, {ID: "model-c", Name: "Model C"}},
				Missing: []string{"none"},
			},
			{
				ID: "dsh-follow", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH Follow", Status: agent.AgentAvailable,
				Caps:   agent.Caps{JSONStream: true, Resume: true, Sandbox: true, ModelOverride: false},
				Models: []agent.ModelInfo{{ID: "model-a", Name: "Model A"}},
			},
			{
				ID: "dsh-pending", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH Pending",
				Status: agent.AgentPendingDriver, StatusReason: "等待校准",
			},
			{
				ID: "dsh-broken", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH Broken",
				Status: agent.AgentBroken, StatusReason: "入口损坏",
			},
		}},
	}
}

func p7UIHasCmd(cmds []Command, kind string) []Command {
	out := make([]Command, 0)
	for _, c := range cmds {
		if c.Kind == kind {
			out = append(out, c)
		}
	}
	return out
}

// TestM3ViewCarriesRoleTeamsAndDiscoveryInstances 验证 M3View 携带 M1 的角色摘要（含成员/sandbox/可编辑/
// 覆盖标记）、发现实例原始投影与 RoleEdit 草稿；各切片与投影/缓存互不共享底层数组（深拷贝）。
func TestM3ViewCarriesRoleTeamsAndDiscoveryInstances(t *testing.T) {
	proj := p7UIProjection(true)
	eng := &m3FakeEngine{proj: proj}
	c := NewM3Controller(eng)
	v := c.View()

	if len(v.RoleTemplates) != 3 {
		t.Fatalf("M3View 应携带 3 个角色摘要：%+v", v.RoleTemplates)
	}
	coder := p7UIFindRole(t, v.RoleTemplates, "coder")
	if coder.Name != "代码编写者" || !coder.Enabled || coder.Error != "" || coder.Source != "user" ||
		coder.Sandbox != "workspace-write" || !coder.MembersEditable || !coder.Modified {
		t.Fatalf("coder 摘要字段未完整映射到 M3View：%+v", coder)
	}
	wantMembers := []RoleMemberSummary{{LocalID: "c1", MemberID: "coder.c1", AgentID: "dsh-a", Model: "model-a", ModelMode: "pick"}}
	if !reflect.DeepEqual(coder.Members, wantMembers) {
		t.Fatalf("coder 成员摘要不正确：got=%+v want=%+v", coder.Members, wantMembers)
	}
	if rt := p7UIFindRole(t, v.RoleTemplates, "reviewer"); rt.Source != "workspace" || !rt.Modified || rt.Sandbox != "read-only" ||
		len(rt.Members) != 1 || rt.Members[0].MemberID != "reviewer.r1" || rt.Members[0].ModelMode != "follow" || rt.Members[0].Model != "" {
		t.Fatalf("reviewer 摘要应按 workspace/follow 映射：%+v", rt)
	}
	if rt := p7UIFindRole(t, v.RoleTemplates, "analyst"); rt.Source != "builtin" || rt.Modified || len(rt.Members) != 1 ||
		rt.Members[0].LocalID != "analyst" || rt.Members[0].AgentID != "dsh-a" {
		t.Fatalf("analyst 摘要应按 builtin 映射：%+v", rt)
	}

	if len(v.DiscoveryInstances) != 5 || !reflect.DeepEqual(v.DiscoveryInstances, proj.Discovery.Instances) {
		t.Fatalf("M3View.DiscoveryInstances 应携带全部发现实例（含 pending/broken 与真实原因）：%+v", v.DiscoveryInstances)
	}
	if v.RoleEdit != nil {
		t.Fatalf("未打开编辑器时 RoleEdit 必须为 nil：%+v", v.RoleEdit)
	}
	if v.Workspace != p7UIWorkspace {
		t.Fatalf("M3View.Workspace 应为活动会话目录 %q，实际 %q", p7UIWorkspace, v.Workspace)
	}

	// 深拷贝：调用方篡改返回值不得污染投影、fake engine 或下一次 View。
	v.RoleTemplates[1].Members[0].LocalID = "MUTATED"
	v.DiscoveryInstances[0].Models[0].ID = "MUTATED"
	v.DiscoveryInstances[0].Missing[0] = "MUTATED"
	if eng.proj.RoleTemplates[1].Members[0].LocalID != "c1" || eng.proj.Discovery.Instances[0].Models[0].ID != "model-a" ||
		eng.proj.Discovery.Instances[0].Missing[0] != "none" {
		t.Fatal("M3View 返回值与注入投影共享了可变切片")
	}
	v2 := c.View()
	if rt := p7UIFindRole(t, v2.RoleTemplates, "coder"); rt.Members[0].LocalID != "c1" || rt.Members[0].Model != "model-a" {
		t.Fatalf("下一次 View 的成员摘要不应受上次返回值篡改影响：%+v", rt)
	}
	if v2.DiscoveryInstances[0].Models[0].ID != "model-a" || v2.DiscoveryInstances[0].Missing[0] != "none" {
		t.Fatalf("下一次 View 的发现实例不应受篡改影响：%+v", v2.DiscoveryInstances[0])
	}

	// M1 View 同样逐字段深拷贝 Members，不只复制摘要结构体。
	m1c := NewController(eng)
	m1v := m1c.View()
	m1v.RoleTemplates[1].Members[0].LocalID = "MUTATED-M1"
	if m1c.View().RoleTemplates[1].Members[0].LocalID != "c1" {
		t.Fatal("M1 View.RoleTemplates.Members 必须是独立深拷贝")
	}
	if eng.proj.RoleTemplates[1].Members[0].LocalID != "c1" {
		t.Fatal("M1 View 返回值篡改不得污染 Engine 投影")
	}
}

func p7UIFindRole(t *testing.T, templates []RoleTemplateSummary, roleID string) RoleTemplateSummary {
	t.Helper()
	for _, rt := range templates {
		if rt.ID == roleID {
			return rt
		}
	}
	t.Fatalf("RoleTemplates 缺少 %s：%+v", roleID, templates)
	return RoleTemplateSummary{}
}

// TestM3RoleEditControllerDraftLifecycle 覆盖 M3Controller 角色编辑草稿状态机：
// Open（从投影拷贝成员/来源选 scope）、Add/Remove/SetRoleMemberField（含实例改变清理无效模型）、
// SetRoleDraftScope、Save 发精确 set-role-members 命令并成功清 draft（不本地改投影）、失败保留 draft+Notice、
// RestoreRoleDefault 发精确 restore-role-default 命令、非法参数/越界不发命令；全程不发其它 Kind（Engine 命令）。
func TestM3RoleEditControllerDraftLifecycle(t *testing.T) {
	eng := &m3FakeEngine{proj: p7UIProjection(true)}
	c := NewM3Controller(eng)

	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("OpenRoleEditor(coder): %v", err)
	}
	v := c.View()
	if v.RoleEdit == nil {
		t.Fatal("OpenRoleEditor 后 View.RoleEdit 应非 nil")
	}
	e := v.RoleEdit
	if e.RoleID != "coder" || e.Name != "代码编写者" || e.Sandbox != "workspace-write" ||
		e.Workspace != p7UIWorkspace || e.Scope != "user" || e.Dirty {
		t.Fatalf("草稿初始字段应按投影生成（Source=user → scope=user，Dirty=false）：%+v", e)
	}
	if !reflect.DeepEqual(e.Members, []RoleMemberDraft{{LocalID: "c1", AgentID: "dsh-a", Model: "model-a"}}) {
		t.Fatalf("草稿成员应从投影摘要逐字段拷贝：%+v", e.Members)
	}
	// 打开编辑器本身不得发任何命令。
	if len(eng.cmds) != 0 {
		t.Fatalf("打开角色编辑器不应发送命令：%+v", eng.cmds)
	}

	if err := c.AddRoleMember(); err != nil {
		t.Fatalf("AddRoleMember: %v", err)
	}
	e = c.View().RoleEdit
	if len(e.Members) != 2 || e.Members[1] != (RoleMemberDraft{LocalID: "", AgentID: "dsh-a", Model: ""}) || !e.Dirty {
		t.Fatalf("AddRoleMember 应追加默认选中首个 available 实例的空 localId 成员并标 Dirty：%+v", e)
	}
	if err := c.SetRoleMemberField(1, "localId", "c2"); err != nil {
		t.Fatalf("SetRoleMemberField(localId): %v", err)
	}
	if err := c.SetRoleMemberField(1, "model", "model-b"); err != nil {
		t.Fatalf("SetRoleMemberField(model): %v", err)
	}
	if got := c.View().RoleEdit.Members[1]; got != (RoleMemberDraft{LocalID: "c2", AgentID: "dsh-a", Model: "model-b"}) {
		t.Fatalf("修改 localId/model 应回写草稿：%+v", got)
	}
	// 切到不支持 Caps.ModelOverride 的实例：模型必须清空为 follow（避免保留必被后端拒绝的草稿）。
	if err := c.SetRoleMemberField(1, "agent", "dsh-follow"); err != nil {
		t.Fatalf("SetRoleMemberField(agent dsh-follow): %v", err)
	}
	if got := c.View().RoleEdit.Members[1]; got.AgentID != "dsh-follow" || got.Model != "" {
		t.Fatalf("切到不支持 ModelOverride 的实例应清空旧模型：%+v", got)
	}
	if err := c.SetRoleMemberField(1, "agent", "dsh-b"); err != nil {
		t.Fatalf("SetRoleMemberField(agent dsh-b): %v", err)
	}
	if err := c.SetRoleMemberField(1, "model", "model-c"); err != nil {
		t.Fatalf("SetRoleMemberField(model model-c): %v", err)
	}
	// 切回 dsh-a：model-c 不在其已探测目录 → 清空模型。
	if err := c.SetRoleMemberField(1, "agent", "dsh-a"); err != nil {
		t.Fatalf("SetRoleMemberField(agent dsh-a): %v", err)
	}
	if got := c.View().RoleEdit.Members[1]; got.AgentID != "dsh-a" || got.Model != "" {
		t.Fatalf("切到模型目录不含当前 pick 的实例应清空模型：%+v", got)
	}
	if err := c.SetRoleMemberField(1, "model", "model-b"); err != nil {
		t.Fatalf("重设 model-b: %v", err)
	}
	// 保留用户输入的大小写；改成员 0 的 localId/model 后按 index 移除成员 0，验证 index-based 语义。
	if err := c.SetRoleMemberField(0, "localId", "C1-Main"); err != nil {
		t.Fatalf("改成员 0 localId: %v", err)
	}
	if err := c.SetRoleMemberField(0, "model", "model-b"); err != nil {
		t.Fatalf("改成员 0 model: %v", err)
	}
	if got := c.View().RoleEdit.Members[0]; got != (RoleMemberDraft{LocalID: "C1-Main", AgentID: "dsh-a", Model: "model-b"}) {
		t.Fatalf("成员 0 草稿应为 C1-Main/model-b：%+v", got)
	}
	if err := c.RemoveRoleMember(0); err != nil {
		t.Fatalf("RemoveRoleMember(0): %v", err)
	}
	e = c.View().RoleEdit
	if len(e.Members) != 1 || e.Members[0] != (RoleMemberDraft{LocalID: "c2", AgentID: "dsh-a", Model: "model-b"}) {
		t.Fatalf("按 index 移除成员 0 后应只留下原成员 1：%+v", e.Members)
	}
	if err := c.SetRoleDraftScope("workspace"); err != nil {
		t.Fatalf("SetRoleDraftScope(workspace): %v", err)
	}
	if got := c.View().RoleEdit.Scope; got != "workspace" {
		t.Fatalf("SetRoleDraftScope 应更新草稿 Scope：%q", got)
	}
	// 非法参数不得改草稿/发命令。
	if err := c.SetRoleDraftScope("bogus"); err == nil || !strings.Contains(err.Error(), "scope") && !strings.Contains(err.Error(), "保存范围") {
		t.Fatalf("非法 scope 应报错：%v", err)
	}
	if got := c.View().RoleEdit.Scope; got != "workspace" {
		t.Fatalf("非法 scope 不得改草稿：%q", got)
	}
	if err := c.SetRoleMemberField(9, "localId", "x"); err == nil || !strings.Contains(err.Error(), "超出范围") {
		t.Fatalf("越界成员下标应报错：%v", err)
	}
	if err := c.SetRoleMemberField(0, "bogus", "x"); err == nil || !strings.Contains(err.Error(), "未知角色成员字段") {
		t.Fatalf("未知成员字段应报错：%v", err)
	}
	if err := c.RemoveRoleMember(-1); err == nil {
		t.Fatal("负下标 RemoveRoleMember 应报错")
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("打开/编辑/非法参数都不得发送任何命令：%+v", eng.cmds)
	}
	// 改 localId 前又清过一次 notice：当前 View.Notice 应为空。
	beforeTemplates := cloneRoleTemplateSummaries(c.View().RoleTemplates)

	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("SaveRoleDraft 应成功：%v", err)
	}
	if len(eng.cmds) != 1 {
		t.Fatalf("保存应恰好发送 1 条命令：%+v", eng.cmds)
	}
	cmd := eng.cmds[0]
	if cmd.Kind != "set-role-members" {
		t.Fatalf("保存命令 Kind 必须为 set-role-members：%q", cmd.Kind)
	}
	wantFields := map[string]string{
		"role":      "coder",
		"workspace": p7UIWorkspace,
		"scope":     "workspace",
		"members":   `[{"localId":"c2","agent":"dsh-a","model":"model-b"}]`,
	}
	if !reflect.DeepEqual(cmd.Fields, wantFields) {
		t.Fatalf("保存 Fields 必须精确：\ngot=%+v\nwant=%+v", cmd.Fields, wantFields)
	}
	if cmd.SessionID != "" || cmd.Text != "" || cmd.Model != "" {
		t.Fatalf("角色保存命令不应携带 Engine 会话/文本/模型字段：%+v", cmd)
	}
	v = c.View()
	if v.RoleEdit != nil {
		t.Fatalf("保存成功后必须清空本地 draft：%+v", v.RoleEdit)
	}
	if v.Notice != "" {
		t.Fatalf("保存成功后不应残留错误 Notice：%q", v.Notice)
	}
	if !reflect.DeepEqual(beforeTemplates, cloneRoleTemplateSummaries(v.RoleTemplates)) {
		t.Fatalf("保存成功不得在本地改 RoleTemplates 投影（应由下一次真实投影刷新）：\nbefore=%+v\nafter=%+v", beforeTemplates, v.RoleTemplates)
	}

	// 失败路径：重新打开 → 修改 → 命令返回错误：保留草稿（含修改）+ View.Notice 显示真实错误，不发新命令。
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("重新 OpenRoleEditor: %v", err)
	}
	if err := c.AddRoleMember(); err != nil {
		t.Fatalf("AddRoleMember(失败路径): %v", err)
	}
	if err := c.SetRoleMemberField(1, "localId", "c3"); err != nil {
		t.Fatalf("SetRoleMemberField(c3): %v", err)
	}
	eng.fail = errors.New(`workbench: 成员 "c3" 的实例不存在："ghost"（已登记 0 个实例）`)
	cmdsBeforeFail := len(eng.cmds)
	err := c.SaveRoleDraft()
	if err == nil || !strings.Contains(err.Error(), "实例不存在") {
		t.Fatalf("后端拒绝时 SaveRoleDraft 必须返回真实错误：%v", err)
	}
	if len(eng.cmds) != cmdsBeforeFail {
		t.Fatalf("失败提交不应被记为成功命令（fake 不追加失败命令）：%d → %d", cmdsBeforeFail, len(eng.cmds))
	}
	v = c.View()
	if v.RoleEdit == nil || len(v.RoleEdit.Members) != 2 || v.RoleEdit.Members[1].LocalID != "c3" || !v.RoleEdit.Dirty {
		t.Fatalf("保存失败必须保留草稿及用户修改：%+v", v.RoleEdit)
	}
	if !strings.Contains(v.Notice, `实例不存在："ghost"`) {
		t.Fatalf("保存失败必须把真实错误暴露到 View.Notice：%q", v.Notice)
	}
	// 修复后重试成功：草稿清空、命令携带修复后的成员（含原始 c1 与 c3）。
	eng.fail = nil
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("失败后重试保存应成功：%v", err)
	}
	if len(eng.cmds) != cmdsBeforeFail+1 {
		t.Fatalf("重试成功应新增 1 条命令：%d", len(eng.cmds)-cmdsBeforeFail)
	}
	retry := eng.cmds[len(eng.cmds)-1]
	if retry.Kind != "set-role-members" ||
		retry.Fields["members"] != `[{"localId":"c1","agent":"dsh-a","model":"model-a"},{"localId":"c3","agent":"dsh-a","model":""}]` ||
		retry.Fields["scope"] != "user" {
		t.Fatalf("重试保存应携带修复后的完整成员与初始 scope：%+v", retry.Fields)
	}
	if c.View().RoleEdit != nil || c.View().Notice != "" {
		t.Fatalf("重试成功后应清空 draft 与错误 Notice：%+v", c.View())
	}

	// RestoreRoleDefault：精确 restore-role-default 命令（scope/workspace/role 全来自当前视图与参数）。
	eng.cmds = nil
	if err := c.RestoreRoleDefault("reviewer", ""); err != nil {
		t.Fatalf("RestoreRoleDefault(reviewer): %v", err)
	}
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "restore-role-default" ||
		!reflect.DeepEqual(eng.cmds[0].Fields, map[string]string{"role": "reviewer", "scope": "", "workspace": p7UIWorkspace}) {
		t.Fatalf("恢复默认应发精确 restore-role-default 命令：%+v", eng.cmds)
	}
	if got := c.View(); got.RoleEdit != nil || got.Notice != "" {
		t.Fatalf("恢复成功后不应残留 draft/Notice：%+v", got)
	}
	// 非法恢复 scope 不得发命令。
	if err := c.RestoreRoleDefault("reviewer", "bogus"); err == nil || !strings.Contains(err.Error(), "scope") {
		t.Fatalf("非法恢复 scope 应报错：%v", err)
	}
	if len(eng.cmds) != 1 {
		t.Fatalf("非法恢复参数不得发命令：%+v", eng.cmds)
	}
	// 全程只有 set-role-members/restore-role-default 两个局部 Kind，没有 Engine 命令。
	for _, got := range eng.cmds {
		if got.Kind != "set-role-members" && got.Kind != "restore-role-default" {
			t.Fatalf("角色编辑不应发送其它命令：%+v", got)
		}
	}
}

// TestM3RoleEditDraftSurvivesViewRefresh 锁定 editor 信号/草稿的生命周期：多次 View（含投影刷新/角色摘要
// 变化）不得覆盖正在编辑的本地草稿；保存携带的是草稿而非最新投影；切换会话（SelectSession）清空草稿。
func TestM3RoleEditDraftSurvivesViewRefresh(t *testing.T) {
	eng := &m3FakeEngine{proj: p7UIProjection(true)}
	c := NewM3Controller(eng)
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("OpenRoleEditor(coder): %v", err)
	}
	if err := c.AddRoleMember(); err != nil {
		t.Fatalf("AddRoleMember: %v", err)
	}
	if err := c.SetRoleMemberField(1, "localId", "draft-c2"); err != nil {
		t.Fatalf("SetRoleMemberField(localId): %v", err)
	}
	if err := c.SetRoleMemberField(1, "model", "model-b"); err != nil {
		t.Fatalf("SetRoleMemberField(model): %v", err)
	}
	wantDraft := RoleEditView{
		RoleID: "coder", Name: "代码编写者", Sandbox: "workspace-write", Workspace: p7UIWorkspace, Scope: "user",
		Members: []RoleMemberDraft{
			{LocalID: "c1", AgentID: "dsh-a", Model: "model-a"},
			{LocalID: "draft-c2", AgentID: "dsh-a", Model: "model-b"},
		},
		Dirty: true,
	}
	for i := 0; i < 3; i++ {
		v := c.View()
		if v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, wantDraft) {
			t.Fatalf("第 %d 次 View 刷新不应丢失/覆盖草稿：got=%+v want=%+v", i+1, v.RoleEdit, wantDraft)
		}
	}
	// 模拟投影随刷新变化（例如另一次保存/磁盘模板变化）：RoleTemplates 更新为投影新成员，但草稿必须保留。
	eng.proj.RoleTemplates[1].Members = []RoleMemberSummary{
		{LocalID: "projection-new", MemberID: "coder.projection-new", AgentID: "dsh-b", Model: "model-c", ModelMode: "pick"},
	}
	eng.proj.Notice = "投影刷新提示"
	v := c.View()
	if v.RoleEdit == nil || !reflect.DeepEqual(*v.RoleEdit, wantDraft) {
		t.Fatalf("投影/RoleTemplates 刷新不得覆盖正在编辑的草稿：got=%+v want=%+v", v.RoleEdit, wantDraft)
	}
	if rt := p7UIFindRole(t, v.RoleTemplates, "coder"); len(rt.Members) != 1 || rt.Members[0].LocalID != "projection-new" {
		t.Fatalf("RoleTemplates 应如实反映最新投影（不能因草稿而滞留旧值）：%+v", rt)
	}
	// 保存发给后端的是草稿（不是刷新后的投影）；成功清 draft，投影仍保持真实最新值不本地改写。
	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("SaveRoleDraft: %v", err)
	}
	last := eng.cmds[len(eng.cmds)-1]
	if last.Kind != "set-role-members" || last.Fields["members"] !=
		`[{"localId":"c1","agent":"dsh-a","model":"model-a"},{"localId":"draft-c2","agent":"dsh-a","model":"model-b"}]` {
		t.Fatalf("保存应发送本地草稿成员而非刷新后的投影：%+v", last.Fields)
	}
	afterSave := c.View()
	if afterSave.RoleEdit != nil {
		t.Fatalf("保存成功后应清空 draft：%+v", afterSave.RoleEdit)
	}
	if rt := p7UIFindRole(t, afterSave.RoleTemplates, "coder"); len(rt.Members) != 1 || rt.Members[0].LocalID != "projection-new" {
		t.Fatalf("保存成功不得本地改投影：%+v", rt)
	}

	// 重新打开后修改草稿，切换会话 → 草稿清空（不带旧编辑到新会话）；切回后可从真实投影重新打开。
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("重开 coder 编辑器: %v", err)
	}
	if err := c.AddRoleMember(); err != nil {
		t.Fatalf("重开后 AddRoleMember: %v", err)
	}
	if err := c.SelectSession("s2"); err != nil {
		t.Fatalf("SelectSession(s2): %v", err)
	}
	afterSwitch := c.View()
	if afterSwitch.ActiveSessionID != "s2" || afterSwitch.RoleEdit != nil {
		t.Fatalf("切换会话应清空旧会话的角色草稿：active=%q roleEdit=%+v", afterSwitch.ActiveSessionID, afterSwitch.RoleEdit)
	}
	if afterSwitch.Workspace != `E:\repo2` {
		t.Fatalf("切换会话后 Workspace 应跟随 s2：%q", afterSwitch.Workspace)
	}
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("切回后 OpenRoleEditor: %v", err)
	}
	if got := c.View().RoleEdit; got == nil || got.Workspace != `E:\repo2` || len(got.Members) != 1 || got.Members[0].LocalID != "projection-new" {
		t.Fatalf("切回后应从当前投影重新打开草稿（Workspace=s2/Dir、成员=projection-new）：%+v", got)
	}
	c.CloseRoleEditor()
	if c.View().RoleEdit != nil {
		t.Fatal("CloseRoleEditor 应清空草稿")
	}
}

// TestM3RoleEditOpenUsesFirstWorkspaceWhenNoActiveSession 覆盖无活动会话但已有配置工作区的启动态：
// Backend.roleCatalog 用 workspaces[0] 加载 RoleTemplates，而 View.Workspace 为空；打开编辑器/恢复默认
// 应把同一个首个工作区带给后端（否则 workspace 覆盖的编辑/恢复会以空 workspace 被拒或 no-op）。
func TestM3RoleEditOpenUsesFirstWorkspaceWhenNoActiveSession(t *testing.T) {
	eng := &m3FakeEngine{proj: p7UIProjection(true)}
	eng.proj.ActiveSessionID = ""
	eng.proj.Sessions = nil
	eng.proj.Workspaces = []string{`E:\repo`, `E:\repo2`}
	c := NewM3Controller(eng)
	if v := c.View(); v.Workspace != "" {
		t.Fatalf("夹具前提：无活动会话时 M3View.Workspace 为空：%+v", v)
	}
	if m1v := c.m1.View(); len(m1v.Workspaces) != 2 {
		t.Fatalf("夹具前提：M1 视图应保留两个配置工作区：%+v", m1v.Workspaces)
	}
	if err := c.OpenRoleEditor("reviewer"); err != nil {
		t.Fatalf("无活动会话时仍应能打开角色成员编辑器：%v", err)
	}
	e := c.View().RoleEdit
	if e == nil || e.RoleID != "reviewer" || e.Workspace != `E:\repo` || e.Scope != "workspace" {
		t.Fatalf("无活动会话打开 workspace 来源角色时应回退 Workspace=首个工作区：%+v", e)
	}
	c.CloseRoleEditor()
	if err := c.RestoreRoleDefault("reviewer", ""); err != nil {
		t.Fatalf("RestoreRoleDefault(reviewer) 无活动会话: %v", err)
	}
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "restore-role-default" || eng.cmds[0].Fields["workspace"] != `E:\repo` {
		t.Fatalf("无活动会话恢复默认应携带首个工作区，避免删除 no-op：%+v", eng.cmds)
	}
}

// TestM3RoleEditControllerRefusesNonEditableBackend 验证 MembersEditable=false（LocalEngine 零值）时：
// 不打开编辑器、不保存、不恢复默认、不发任何命令、显示明确原因；渲染 helper 也不产生可编辑/恢复入口。
// 打开后后端变为不可编辑时，保存必须拒绝并保留草稿、不发命令。
func TestM3RoleEditControllerRefusesNonEditableBackend(t *testing.T) {
	eng := &m3FakeEngine{proj: p7UIProjection(false)}
	c := NewM3Controller(eng)
	err := c.OpenRoleEditor("coder")
	if err == nil || !strings.Contains(err.Error(), "不可编辑") || !strings.Contains(err.Error(), "仅 engine 后端") {
		t.Fatalf("MembersEditable=false 时 OpenRoleEditor 应拒绝并说明原因：%v", err)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("不可编辑后端不得建立草稿：%+v", v.RoleEdit)
	}
	if !strings.Contains(v.Notice, "不可编辑") {
		t.Fatalf("拒绝应体现在 View.Notice：%q", v.Notice)
	}
	if err := c.SaveRoleDraft(); err == nil {
		t.Fatal("没有草稿时 SaveRoleDraft 应报错")
	}
	if err := c.RestoreRoleDefault("coder", ""); err == nil || !strings.Contains(err.Error(), "不可恢复默认") {
		t.Fatalf("MembersEditable=false 时 RestoreRoleDefault 应拒绝：%v", err)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("不可编辑后端上不得发送任何命令：%+v", eng.cmds)
	}
	for _, rt := range v.RoleTemplates {
		canEdit, canRestore := m3RoleRowActions(rt)
		if canEdit || canRestore {
			t.Fatalf("MembersEditable=false 的角色 %s 不应产生编辑/恢复入口：edit=%v restore=%v", rt.ID, canEdit, canRestore)
		}
		if !strings.Contains(m3RoleTeamSummary(rt), rt.Members[0].MemberID) {
			t.Fatalf("只读角色 %s 仍应展示真实成员摘要：%q", rt.ID, m3RoleTeamSummary(rt))
		}
	}

	// 打开后后端变为不可编辑（例如投影切换为只读后端）：保存必须拒绝、保留已编辑草稿、不发命令。
	eng2 := &m3FakeEngine{proj: p7UIProjection(true)}
	c2 := NewM3Controller(eng2)
	if err := c2.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("OpenRoleEditor: %v", err)
	}
	if err := c2.AddRoleMember(); err != nil {
		t.Fatalf("AddRoleMember: %v", err)
	}
	if err := c2.SetRoleMemberField(1, "localId", "kept"); err != nil {
		t.Fatalf("SetRoleMemberField: %v", err)
	}
	eng2.proj.RoleTemplates[1].MembersEditable = false
	err = c2.SaveRoleDraft()
	if err == nil || !strings.Contains(err.Error(), "不可编辑") {
		t.Fatalf("草稿打开后后端变为不可编辑时保存应拒绝：%v", err)
	}
	if len(eng2.cmds) != 0 {
		t.Fatalf("不可编辑时保存不得发送命令：%+v", eng2.cmds)
	}
	v2 := c2.View()
	if v2.RoleEdit == nil || len(v2.RoleEdit.Members) != 2 || v2.RoleEdit.Members[1].LocalID != "kept" {
		t.Fatalf("拒绝保存应保留草稿：%+v", v2.RoleEdit)
	}
	if !strings.Contains(v2.Notice, "不可编辑") {
		t.Fatalf("拒绝原因应体现在 Notice：%q", v2.Notice)
	}
}

// TestM3RoleEditDraftClearedOnNewSessionAndOpenWorkspace 锁定 roleEdit 的会话级生命周期：新建会话成功
// 与打开工作区成功都走 resetSessionViewLocked 清空角色草稿（不把旧编辑带到新会话）；无效目录的
// OpenWorkspace（M1 只记录本地提示、未发命令）不清正在编辑的草稿。
func TestM3RoleEditDraftClearedOnNewSessionAndOpenWorkspace(t *testing.T) {
	eng := &m3FakeEngine{proj: p7UIProjection(true)}
	c := NewM3Controller(eng)
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("OpenRoleEditor(coder): %v", err)
	}
	if err := c.AddRoleMember(); err != nil {
		t.Fatalf("AddRoleMember: %v", err)
	}
	if err := c.NewSession(); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if v := c.View(); v.RoleEdit != nil {
		t.Fatalf("NewSession 成功后应清空 roleEdit：%+v", v.RoleEdit)
	}
	if got := p7UIHasCmd(eng.cmds, "new-session"); len(got) != 1 {
		t.Fatalf("NewSession 应发 1 条 new-session 命令：%+v", eng.cmds)
	}

	if err := c.OpenRoleEditor("reviewer"); err != nil {
		t.Fatalf("OpenRoleEditor(reviewer): %v", err)
	}
	if err := c.AddRoleMember(); err != nil {
		t.Fatalf("AddRoleMember(reviewer): %v", err)
	}
	repo := initGitRepo(t)
	if err := c.OpenWorkspace(repo); err != nil {
		t.Fatalf("OpenWorkspace(valid git repo): %v", err)
	}
	if v := c.View(); v.RoleEdit != nil {
		t.Fatalf("OpenWorkspace 成功后应清空 roleEdit：%+v", v.RoleEdit)
	}
	if got := p7UIHasCmd(eng.cmds, "open-workspace"); len(got) != 1 || got[0].Workspace != repo {
		t.Fatalf("OpenWorkspace 应发 1 条携带仓库路径的 open-workspace 命令：%+v", eng.cmds)
	}

	// 无效目录：M1 只记录本地错误提示（不发 open-workspace 命令、不改 active），不得清掉正在编辑的草稿。
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("再次 OpenRoleEditor(coder): %v", err)
	}
	if err := c.AddRoleMember(); err != nil {
		t.Fatalf("再次 AddRoleMember: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "missing-repo")
	if err := c.OpenWorkspace(missing); err != nil {
		t.Fatalf("M3.OpenWorkspace 对不存在目录按既有语义只记录 Notice 并返回 nil，实际: %v", err)
	}
	v := c.View()
	if v.RoleEdit == nil || len(v.RoleEdit.Members) != 2 {
		t.Fatalf("无效目录未成功打开工作区，不应清空正在编辑的角色草稿：%+v", v.RoleEdit)
	}
	if !strings.Contains(v.Notice, "目录不存在") {
		t.Fatalf("无效目录应保留 M1 的真实本地提示：%q", v.Notice)
	}
	if len(p7UIHasCmd(eng.cmds, "open-workspace")) != 1 {
		t.Fatalf("无效目录不得发送 open-workspace 命令：%+v", eng.cmds)
	}
}

// TestM3RoleTeamRenderHelpers 用纯 helper 锁定内联渲染的标签/选项语义：来源中文标签、成员摘要
// （成员 → 实例（模型/跟随默认））、仅 available 实例进入下拉、模型下拉首项“跟随实例默认”且不支持
// ModelOverride 的实例不列模型；MembersEditable=false/加载失败的角色不产生可编辑/恢复动作。
func TestM3RoleTeamRenderHelpers(t *testing.T) {
	if got := m3RoleSourceLabel("builtin"); got != "内置" {
		t.Fatalf("source builtin label: %q", got)
	}
	if got := m3RoleSourceLabel("user"); got != "用户覆盖" {
		t.Fatalf("source user label: %q", got)
	}
	if got := m3RoleSourceLabel("workspace"); got != "工作区覆盖" {
		t.Fatalf("source workspace label: %q", got)
	}
	if got := m3RoleSourceLabel(""); got != "未标注来源" {
		t.Fatalf("source empty label: %q", got)
	}
	if got := m3RoleSourceLabel("custom-src"); got != "custom-src" {
		t.Fatalf("未知来源应原样展示：%q", got)
	}

	pick := RoleMemberSummary{LocalID: "c1", MemberID: "coder.c1", AgentID: "dsh-a", Model: "model-a", ModelMode: "pick"}
	if got := m3RoleMemberSummary(pick); got != "coder.c1 → dsh-a（模型 model-a）" {
		t.Fatalf("pick 成员摘要不符合约定：%q", got)
	}
	follow := RoleMemberSummary{LocalID: "c2", MemberID: "coder.c2", AgentID: "dsh-b", ModelMode: "follow"}
	if got := m3RoleMemberSummary(follow); got != "coder.c2 → dsh-b（跟随实例默认）" {
		t.Fatalf("follow 成员摘要不符合约定：%q", got)
	}
	if got := m3RoleMemberSummary(RoleMemberSummary{LocalID: "x"}); got != "x → 未指定实例（跟随实例默认）" {
		t.Fatalf("缺 MemberID/AgentID 时应如实显示缺省：%q", got)
	}
	if got := m3RoleMemberSummary(RoleMemberSummary{}); !strings.Contains(got, "未命名成员") || !strings.Contains(got, "未指定实例") {
		t.Fatalf("全空成员应明确标注缺省：%q", got)
	}
	team := RoleTemplateSummary{Members: []RoleMemberSummary{pick, follow}}
	if got := m3RoleTeamSummary(team); got != "成员 2：coder.c1 → dsh-a（模型 model-a） · coder.c2 → dsh-b（跟随实例默认）" {
		t.Fatalf("团队摘要行不符合约定：%q", got)
	}
	if got := m3RoleTeamSummary(RoleTemplateSummary{Error: "解析失败"}); got != "模板加载失败：解析失败" {
		t.Fatalf("加载失败角色应展示真实错误：%q", got)
	}
	if got := m3RoleTeamSummary(RoleTemplateSummary{}); !strings.Contains(got, "未加载") {
		t.Fatalf("无成员应标注未加载：%q", got)
	}

	actions := []struct {
		name          string
		rt            RoleTemplateSummary
		edit, restore bool
	}{
		{name: "editable builtin", rt: RoleTemplateSummary{ID: "analyst", Source: "builtin", MembersEditable: true}, edit: true, restore: false},
		{name: "editable user", rt: RoleTemplateSummary{ID: "coder", Source: "user", MembersEditable: true}, edit: true, restore: true},
		{name: "editable workspace", rt: RoleTemplateSummary{ID: "reviewer", Source: "workspace", MembersEditable: true}, edit: true, restore: true},
		{name: "editable empty source", rt: RoleTemplateSummary{ID: "x", Source: "", MembersEditable: true}, edit: true, restore: false},
		{name: "non-editable user", rt: RoleTemplateSummary{ID: "coder", Source: "user", MembersEditable: false}, edit: false, restore: false},
		{name: "custom security non-editable", rt: RoleTemplateSummary{ID: "security", Source: "user", MembersEditable: false}, edit: false, restore: false},
		{name: "load error even editable", rt: RoleTemplateSummary{ID: "analyst", Source: "user", MembersEditable: true, Error: "boom"}, edit: false, restore: false},
	}
	for _, a := range actions {
		edit, restore := m3RoleRowActions(a.rt)
		if edit != a.edit || restore != a.restore {
			t.Fatalf("%s: actions edit=%v restore=%v，want edit=%v restore=%v", a.name, edit, restore, a.edit, a.restore)
		}
	}

	proj := p7UIProjection(true)
	instItems := m3RoleInstanceOptions(proj.Discovery.Instances)
	wantInst := []string{"dsh-a（DSH A）", "dsh-b（DSH B）", "dsh-follow（DSH Follow）"}
	if len(instItems) != len(wantInst) {
		t.Fatalf("实例选项应只列 3 个 available 实例：%+v", instItems)
	}
	for i, want := range wantInst {
		if instItems[i].Label != want || instItems[i].Value != []string{"dsh-a", "dsh-b", "dsh-follow"}[i] {
			t.Fatalf("实例选项[%d] 应为 %q：%+v", i, want, instItems[i])
		}
	}
	if text := m3RoleUnavailableInstancesText(nil); !strings.Contains(text, "没有已登记实例") {
		t.Fatalf("无任何实例的提示应明确：%q", text)
	}
	if text := m3RoleUnavailableInstancesText(proj.Discovery.Instances[3:]); !strings.Contains(text, "没有 available 实例") ||
		!strings.Contains(text, "dsh-pending（pending-driver：等待校准）") || !strings.Contains(text, "dsh-broken（broken：入口损坏）") {
		t.Fatalf("无可用实例时应列出真实状态/原因：%q", text)
	}

	// 模型下拉：首项固定「跟随实例默认」=空串；仅支持覆盖的实例列目录；当前值不在目录时仍显示为当前值。
	checkModelOpts := func(name string, agentID, current string, want []antSelectItem) {
		t.Helper()
		got := m3RoleModelOptions(proj.Discovery.Instances, agentID, current)
		if len(got) != len(want) {
			t.Fatalf("%s: 模型选项数量 got=%d want=%d：%+v", name, len(got), len(want), got)
		}
		for i, w := range want {
			if got[i].Label != w.label || got[i].Value != w.value {
				t.Fatalf("%s: 模型选项[%d] got={%q,%q} want={%q,%q}", name, i, got[i].Label, got[i].Value, w.label, w.value)
			}
		}
	}
	checkModelOpts("dsh-a follow", "dsh-a", "", []antSelectItem{
		{"跟随实例默认", ""}, {"model-a（Model A）", "model-a"}, {"model-b（Model B）", "model-b"},
	})
	checkModelOpts("dsh-b 当前已在目录", "dsh-b", "model-b", []antSelectItem{
		{"跟随实例默认", ""}, {"model-b（Model B）", "model-b"}, {"model-c（Model C）", "model-c"},
	})
	checkModelOpts("dsh-a 当前值不在目录", "dsh-a", "custom-x", []antSelectItem{
		{"跟随实例默认", ""}, {"model-a（Model A）", "model-a"}, {"model-b（Model B）", "model-b"}, {"custom-x（当前值）", "custom-x"},
	})
	checkModelOpts("不支持 ModelOverride 只列跟随", "dsh-follow", "", []antSelectItem{{"跟随实例默认", ""}})
	checkModelOpts("不支持 ModelOverride 的当前旧值", "dsh-follow", "legacy-x", []antSelectItem{
		{"跟随实例默认", ""}, {"legacy-x（当前值）", "legacy-x"},
	})
	checkModelOpts("未知实例当前值", "ghost", "m1", []antSelectItem{{"跟随实例默认", ""}, {"m1（当前值）", "m1"}})

	scopeItems := m3RoleScopeItems()
	if len(scopeItems) != 2 || scopeItems[0].Value != "user" || scopeItems[1].Value != "workspace" ||
		!strings.Contains(scopeItems[0].Label, "用户级") || !strings.Contains(scopeItems[1].Label, "仅本工作区") {
		t.Fatalf("保存范围下拉应映射用户级/仅本工作区：%+v", scopeItems)
	}

	// 控件信号按草稿下标保留/扩缩：值回填由草稿主导，Add/Remove 后下标对齐。
	sigs := newM3RoleTeamSignals()
	sigs.retain(2)
	first := sigs.rows[0]
	first.localID.Set("keep-me")
	sigs.retain(1)
	if len(sigs.rows) != 1 || sigs.rows[0] != first || sigs.rows[0].localID.Peek() != "keep-me" {
		t.Fatalf("retain 缩小时应保留前 N 行信号（不重建）：%+v", sigs.rows)
	}
	sigs.retain(3)
	if len(sigs.rows) != 3 || sigs.rows[2] == nil || sigs.rows[2].localID.Peek() != "" {
		t.Fatalf("retain 扩行应分配空值信号：%+v", sigs.rows)
	}
	if sigs.scope.Peek() != "user" {
		t.Fatalf("初始 scope 信号应为 user：%q", sigs.scope.Peek())
	}
}

// antSelectItem 是测试内对 ant.SelectItem[string] 的精简镜像，避免测试依赖控件库泛型细节。
type antSelectItem struct {
	label string
	value string
}
