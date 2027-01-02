package ui

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"coagents/internal/agent"
)

// RoleMemberDraft 是 M3 角色成员编辑器中的一个本地成员草稿（不持久化、不自动写回投影）。
type RoleMemberDraft struct {
	LocalID string
	AgentID string
	Model   string
}

// RoleEditView 是 M3 角色成员编辑器当前草稿的只读快照；由 controller 本地状态导出，
// 成功保存/恢复或切换会话后清空。Workspace 是打开编辑器时记录的当前工作区路径（可为空=无活动会话）。
type RoleEditView struct {
	RoleID          string
	Name            string
	Prompt          string
	Sandbox         string
	Approval        string
	Schema          string
	Owns            []string
	OwnsText        string
	Workspace       string
	Scope           string // "user" | "workspace"
	Members         []RoleMemberDraft
	Create          bool
	Custom          bool
	BuiltinTemplate bool
	Enabled         bool
	Dirty           bool
}

// roleEditDraft 是 controller 持有的角色成员编辑草稿；editor 的控件信号只做展示，权威输入在此。
type roleEditDraft struct {
	RoleID          string
	Name            string
	Prompt          string
	Sandbox         string
	Approval        string
	Schema          string
	Owns            []string
	OwnsText        string
	Workspace       string
	Scope           string
	Members         []RoleMemberDraft
	Create          bool
	Custom          bool
	BuiltinTemplate bool
	Enabled         bool
	Dirty           bool
}

// RoleDeleteView 是控制器本地“删除自定义角色”待确认快照（不是投影事实）：Request 只设置它、
// 不发命令；Confirm 发送 delete-role-template，成功/取消/切换会话等清空；失败保留供重试。
type RoleDeleteView struct {
	RoleID    string
	Name      string
	Scope     string // "user" | "workspace"
	Workspace string
}

// m3RoleTeamsSignature 是角色团队区的重绘 key：只覆盖本区实际读取的视图字段（目录可编辑标记、
// 角色模板、发现实例、删除确认、当前角色编辑草稿），不包含群聊气泡、卡片、运行按钮、详情等无关内容。
// 若不从整页 rev 的无条件重建中隔离，每次周期刷新都会重建 ant.Select：其内部 hover/focus/open 信号
// 被新实例替换，表现为悬停边框闪烁、下拉刚展开就被收起。签名随本区数据变化，仍会及时更新。
func m3RoleTeamsSignature(v M3View) string {
	key := struct {
		RoleCatalogEditable bool
		RoleTemplates       []RoleTemplateSummary
		DiscoveryInstances  []DriverInstance
		RoleDelete          *RoleDeleteView
		RoleEdit            *RoleEditView
	}{v.RoleCatalogEditable, v.RoleTemplates, v.DiscoveryInstances, v.RoleDelete, v.RoleEdit}
	b, err := json.Marshal(key)
	if err != nil {
		// 这些字段都是普通数据，实际不可达；未来若出现不可序列化字段，用包含值与错误的保守字符串（不保证每次变化）。
		return fmt.Sprintf("!marshal:%v|%d|%d|%v|%v", err, len(v.RoleTemplates), len(v.DiscoveryInstances), v.RoleDelete, v.RoleEdit)
	}
	return string(b)
}

// m3RoleTeamsRenderSignature 在视图签名之外读取 UI-only 的响应式滚动请求代次：点击角色坞/角色动态/
// 角色行打开同一个已打开角色时视图值可能完全不变，仅靠 m3RoleTeamsSignature 不会触发 DynamicOn
// 重渲染，编辑卡就不会消费挂起滚动。读取 scrollEpoch Signal 使该闭包订阅点击递增，本区只在这种情况下
// 立即重渲染一次；命令/投影/草稿语义不变。
func m3RoleTeamsRenderSignature(v M3View, sigs *m3RoleTeamSignals) string {
	base := m3RoleTeamsSignature(v)
	if sigs == nil {
		return base
	}
	var epoch uint64
	if sigs.scrollEpoch != nil {
		epoch = sigs.scrollEpoch.Get()
	}
	return fmt.Sprintf("%s|scroll:%d", base, epoch)
}

// cloneDriverInstances 深拷贝发现实例切片（含 Missing/Models），M3View.DiscoveryInstances 不与投影共享底层数组。
func cloneDriverInstances(in []DriverInstance) []DriverInstance {
	if in == nil {
		return nil
	}
	out := make([]DriverInstance, len(in))
	for i, inst := range in {
		out[i] = inst
		out[i].Missing = append([]string(nil), inst.Missing...)
		out[i].Models = append([]agent.ModelInfo(nil), inst.Models...)
	}
	return out
}

func findRoleTemplateSummary(templates []RoleTemplateSummary, roleID string) *RoleTemplateSummary {
	for i := range templates {
		if templates[i].ID == roleID {
			return &templates[i]
		}
	}
	return nil
}

func firstAvailableInstanceID(instances []DriverInstance) string {
	for _, inst := range instances {
		if inst.Status == agent.AgentAvailable {
			return inst.ID
		}
	}
	return ""
}

// guardDirtyRoleDraftLocked 在已有未保存（Dirty）草稿时保护本地输入：清待确认删除/旧提示，按入口设置
// 冲突 Notice 并返回 true，调用方不得重建草稿（零命令）。newRole=true 表示“新建自定义角色”入口；
// 其余按目标 roleID + wantBuiltinTemplate 区分同视图重开（静默保留供重滚）、同角色跨视图与跨角色/新建草稿。
// 调用方须持有 c.mu。校验顺序上先于目标存在/可编辑性/能力判断：即使点的是已失效目标，也优先说明脏草稿
// 仍被保留、需先保存/取消，且同样清掉旧待确认删除，避免 Notice 与真实状态不一致。
func (c *M3Controller) guardDirtyRoleDraftLocked(roleID string, wantBuiltinTemplate, newRole bool) bool {
	if c.roleEdit == nil || !c.roleEdit.Dirty {
		return false
	}
	c.roleDelete = nil
	c.notice = ""
	switch {
	case newRole:
		c.notice = "当前有未保存的角色草稿；请先保存或取消，再新建自定义角色（已保留当前草稿，未发送命令）"
	case c.roleEdit.Create || c.roleEdit.RoleID != roleID:
		c.notice = "当前有未保存的角色草稿；请先保存或取消，再打开其它角色（已保留当前草稿，未发送命令）"
	case wantBuiltinTemplate && !c.roleEdit.BuiltinTemplate:
		c.notice = "当前角色有未保存的成员修改；请先保存或取消，再切换到内置角色编辑（已保留当前草稿，未发送命令）"
	case !wantBuiltinTemplate && c.roleEdit.BuiltinTemplate:
		c.notice = "当前角色有未保存的内置角色修改；请先保存或取消，再切换到成员编辑（已保留当前草稿，未发送命令）"
	}
	return true
}

// roleTeamWorkspace 返回角色团队卡对应的当前工作区目录：优先活动会话/草稿的 Dir（View.Workspace），
// 无活动会话时取首个工作区——与 Backend.roleCatalog 无活动会话时用 workspaces[0] 加载 RoleTemplates 的
// 口径一致，避免从该工作区覆盖打开编辑器/恢复默认时把空 workspace 发给后端被拒或 no-op。
func roleTeamWorkspace(m1v View) string {
	if m1v.Workspace != "" {
		return m1v.Workspace
	}
	if len(m1v.Workspaces) > 0 {
		return m1v.Workspaces[0]
	}
	return ""
}

// roleModelSelectableOnInstance 判断模型是否可作为该实例的 pick 草稿：实例须支持 Caps.ModelOverride；
// 实例探测到模型目录时必须是列表内 ID；目录为空且支持覆盖时允许任意非空字符串（与后端/驱动预检同口径）。
func roleModelSelectableOnInstance(instances []DriverInstance, agentID, model string) bool {
	if model == "" {
		return true
	}
	var inst *DriverInstance
	for i := range instances {
		if instances[i].ID == agentID {
			inst = &instances[i]
			break
		}
	}
	if inst == nil || !inst.Caps.ModelOverride {
		return false
	}
	if len(inst.Models) > 0 {
		for _, m := range inst.Models {
			if m.ID == model {
				return true
			}
		}
		return false
	}
	return true
}

func (c *M3Controller) roleEditNoticeLocked(err error) error {
	c.notice = err.Error()
	return err
}

// OpenRoleEditor 从当前 M1 投影的角色摘要打开本地编辑草稿（不发送命令、不改投影/模板文件）。
//   - 内置角色（MembersEditable=true）：沿用既有成员编辑草稿（Custom=false，只改成员/保存范围）；
//   - 自定义角色（CustomEditable=true 且来源 user|workspace）：Round46/Round48/Round49 全字段草稿
//     （Custom=true，populate Name/Prompt/Sandbox/Enabled/Approval/Schema/Owns/Scope/Workspace/Members，
//     ID 与 scope 在草稿中不可改；Approval 空归 never、Schema 空归 none、Owns 深拷贝）；
//   - 不存在/加载错误/local 等不可编辑后端：记录原因并返回错误、不建草稿、零命令。
//
// 初始 scope 按当前生效来源选择：Source=workspace → workspace，否则 user；Workspace 记录当前活动工作区。
// 若已有未保存（Dirty）草稿：同角色同视图再次打开保留原草稿供外层重滚；同角色跨视图（内置模板↔成员编辑）
// 保留原草稿并提示先保存/取消；不同角色或当前是未保存的新建草稿时保留原草稿并提示，不重建覆盖（零命令）。
func (c *M3Controller) OpenRoleEditor(roleID string) error {
	roleID = strings.TrimSpace(roleID)
	// 脏草稿优先于目标校验：点失效/加载失败目标也保留原稿并说明现状，同时清旧提示与待确认删除。
	c.m1.clearLocalNotice()
	c.mu.Lock()
	if c.guardDirtyRoleDraftLocked(roleID, false, false) {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	m1v := c.m1.View()
	rt := findRoleTemplateSummary(m1v.RoleTemplates, roleID)
	if rt == nil {
		return c.recordNotice(fmt.Errorf("未找到角色模板 %q，无法编辑成员", roleID))
	}
	if rt.Error != "" {
		return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可编辑：模板加载失败（%s），未发送任何命令", roleID, rt.Error))
	}
	members := make([]RoleMemberDraft, 0, len(rt.Members))
	for _, m := range rt.Members {
		members = append(members, RoleMemberDraft{LocalID: m.LocalID, AgentID: m.AgentID, Model: m.Model})
	}
	var draft *roleEditDraft
	switch {
	case rt.CustomEditable && (rt.Source == "user" || rt.Source == "workspace"):
		owns := append([]string(nil), rt.Owns...)
		draft = &roleEditDraft{
			RoleID: rt.ID, Name: rt.Name, Prompt: rt.Prompt, Sandbox: rt.Sandbox, Enabled: rt.Enabled,
			Approval: normalizeRoleApproval(rt.Approval), Schema: normalizeRoleSchema(rt.Schema),
			Owns: owns, OwnsText: strings.Join(owns, "\n"),
			Workspace: roleTeamWorkspace(m1v), Scope: rt.Source, Members: members, Custom: true,
		}
	case rt.MembersEditable:
		scope := "user"
		if rt.Source == "workspace" {
			scope = "workspace"
		}
		draft = &roleEditDraft{
			RoleID: rt.ID, Name: rt.Name, Sandbox: rt.Sandbox,
			Workspace: roleTeamWorkspace(m1v), Scope: scope, Members: members,
		}
	default:
		if rt.CustomEditable {
			return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可编辑：自定义角色来源 %q 不是 user/workspace（仅 engine 后端的自定义角色可编辑），未发送任何命令", roleID, rt.Source))
		}
		return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可编辑：仅 engine 后端可编辑自定义角色或配置内置 analyst/coder/reviewer 成员（LocalEngine 只读），未发送任何命令", roleID))
	}
	c.mu.Lock()
	c.roleEdit = draft
	c.roleDelete = nil
	c.notice = ""
	c.mu.Unlock()
	return nil
}

// OpenBuiltinTemplateEditor 打开“编辑内置角色”独立全字段草稿（零命令）：仅 engine 后端成功加载的内置
// analyst/coder/reviewer（MembersEditable && !CustomEditable && Error==""）可用。populate Name/Prompt/
// Enabled/Sandbox/Scope/Workspace/Members 以及只读高级字段 Approval/Schema/Owns/OwnsText
// （缺省摘要分别归一 never/none/空）；LocalEngine/自定义/错误/不存在拒绝并记录 Notice。已有未保存草稿时
// 同角色同视图重开保留、成员视图切换保留并提示；不同角色/未保存的新建草稿同样保留并提示（零命令）。
func (c *M3Controller) OpenBuiltinTemplateEditor(roleID string) error {
	roleID = strings.TrimSpace(roleID)
	c.m1.clearLocalNotice()
	c.mu.Lock()
	if c.guardDirtyRoleDraftLocked(roleID, true, false) {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	m1v := c.m1.View()
	rt := findRoleTemplateSummary(m1v.RoleTemplates, roleID)
	if rt == nil {
		return c.recordNotice(fmt.Errorf("未找到角色模板 %q，无法编辑内置角色", roleID))
	}
	if rt.Error != "" {
		return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可编辑：模板加载失败（%s），未发送任何命令", roleID, rt.Error))
	}
	if !m3RoleBuiltinTemplateActions(*rt) {
		if rt.CustomEditable {
			return c.recordNotice(fmt.Errorf("角色模板 %q 不是内置角色，不能用内置角色编辑器编辑；自定义角色请使用“编辑角色”，未发送任何命令", roleID))
		}
		return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可编辑：仅 engine 后端内置 analyst/coder/reviewer 可编辑内置角色名称/Prompt/启停（LocalEngine 只读），未发送任何命令", roleID))
	}
	members := make([]RoleMemberDraft, 0, len(rt.Members))
	for _, m := range rt.Members {
		members = append(members, RoleMemberDraft{LocalID: m.LocalID, AgentID: m.AgentID, Model: m.Model})
	}
	scope := "user"
	if rt.Source == "workspace" {
		scope = "workspace"
	}
	draft := &roleEditDraft{
		RoleID: rt.ID, Name: rt.Name, Prompt: rt.Prompt, Sandbox: rt.Sandbox, Enabled: rt.Enabled,
		Approval: normalizeRoleApproval(rt.Approval), Schema: normalizeRoleSchema(rt.Schema),
		Owns: append([]string(nil), rt.Owns...), OwnsText: strings.Join(rt.Owns, "\n"),
		Workspace: roleTeamWorkspace(m1v), Scope: scope, Members: members, BuiltinTemplate: true,
	}
	c.mu.Lock()
	c.roleEdit = draft
	c.roleDelete = nil
	c.notice = ""
	c.mu.Unlock()
	return nil
}

// OpenNewRoleEditor 打开“新建自定义角色”的本地草稿（不持久化、不发命令、不写文件）。
// 仅 RoleCatalogEditable=true 的 engine 后端允许；LocalEngine 明确记录只读原因且不建草稿。
// 初始为 1 个成员空行（默认选首个 available 实例）、Sandbox=read-only、Scope=user，
// Approval=never（只读固定）、Schema=none、Owns=[]/OwnsText=""；名称/ID/Prompt 待用户填写；
// 保存由 save-role-template 后端校验后落盘。已有未保存草稿（含新建草稿本身）时不重新开始，只保留草稿并
// 提示先保存/取消（零命令）；干净草稿/无草稿仍按既有路径打开。
func (c *M3Controller) OpenNewRoleEditor() error {
	c.m1.clearLocalNotice()
	c.mu.Lock()
	if c.guardDirtyRoleDraftLocked("", false, true) {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	m1v := c.m1.View()
	if !m1v.RoleCatalogEditable {
		return c.recordNotice(errors.New("当前后端不可新建自定义角色：仅 engine 后端可配置角色模板，LocalEngine 只读；未发送任何命令"))
	}
	instances := c.eng.Projection().Discovery.Instances
	draft := &roleEditDraft{
		Create: true, Workspace: roleTeamWorkspace(m1v), Scope: "user", Sandbox: "read-only",
		Approval: "never", Schema: "none", Owns: []string{}, OwnsText: "",
		Members: []RoleMemberDraft{{AgentID: firstAvailableInstanceID(instances)}},
	}
	c.mu.Lock()
	c.roleEdit = draft
	c.roleDelete = nil
	c.notice = ""
	c.mu.Unlock()
	return nil
}

// CloseRoleEditor 丢弃本地角色编辑草稿并清掉待确认删除快照（不发送命令、不改投影）；失败保存留下的 M1 提示按
// M1 既有语义在下一次成功命令/切会话时清除。
func (c *M3Controller) CloseRoleEditor() {
	c.mu.Lock()
	c.roleEdit = nil
	c.roleDelete = nil
	c.notice = ""
	c.mu.Unlock()
}

// AddRoleMember 在草稿尾部追加一个空 localId 成员；若存在 available 实例则默认选中首个可用实例
// （空 localId 在保存时自动补成唯一 memberN；用户可在实例下拉中修改；无可用实例时 AgentID 留空，
// 保存由后端如实拒绝）。
func (c *M3Controller) AddRoleMember() error {
	instances := c.eng.Projection().Discovery.Instances
	agentID := firstAvailableInstanceID(instances)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.roleEdit == nil {
		return c.roleEditNoticeLocked(errors.New("尚未打开角色成员编辑器，无法添加成员"))
	}
	if c.roleEdit.BuiltinTemplate {
		return c.roleEditNoticeLocked(errors.New("内置角色模板编辑不修改成员，请使用“编辑成员”配置成员"))
	}
	c.roleEdit.Members = append(c.roleEdit.Members, RoleMemberDraft{AgentID: agentID})
	c.roleEdit.Dirty = true
	return nil
}

// roleMembersWithDefaultLocalIDs 为 localId 留空的成员生成唯一 memberN，返回新切片、不修改入参。
// 这是成员编辑器的易用性兜底：新增成员默认不再逼用户先发明一个合法 ID，保存时才补；已有 ID 原样
// 保留（非法/重复仍交后端如实拒绝），生成时大小写不敏感避开已有 ID，序号取最小可用值并随保存稳定。
func roleMembersWithDefaultLocalIDs(members []RoleMemberDraft) []RoleMemberDraft {
	out := append([]RoleMemberDraft(nil), members...)
	used := make(map[string]bool, len(out))
	for _, m := range out {
		if id := strings.TrimSpace(m.LocalID); id != "" {
			used[strings.ToLower(id)] = true
		}
	}
	next := 1
	for i := range out {
		if strings.TrimSpace(out[i].LocalID) != "" {
			continue
		}
		for {
			candidate := fmt.Sprintf("member%d", next)
			next++
			if used[candidate] {
				continue
			}
			used[candidate] = true
			out[i].LocalID = candidate
			break
		}
	}
	return out
}

// RemoveRoleMember 按当前草稿下标移除一个成员。内置成员编辑允许暂时删到空列表（空列表保存由后端如实拒绝）；
// 新建或编辑自定义角色（Create||Custom）不允许删最后一行，保证自定义模板始终至少保留 1 个成员。
func (c *M3Controller) RemoveRoleMember(index int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.roleEdit == nil {
		return c.roleEditNoticeLocked(errors.New("尚未打开角色成员编辑器，无法移除成员"))
	}
	if c.roleEdit.BuiltinTemplate {
		return c.roleEditNoticeLocked(errors.New("内置角色模板编辑不修改成员，请使用“编辑成员”配置成员"))
	}
	if index < 0 || index >= len(c.roleEdit.Members) {
		return c.roleEditNoticeLocked(fmt.Errorf("成员下标 %d 超出范围（当前 %d 个成员）", index, len(c.roleEdit.Members)))
	}
	if (c.roleEdit.Create || c.roleEdit.Custom) && len(c.roleEdit.Members) <= 1 {
		return c.roleEditNoticeLocked(errors.New("自定义角色至少需要 1 个成员，不能移除最后一行"))
	}
	c.roleEdit.Members = append(c.roleEdit.Members[:index], c.roleEdit.Members[index+1:]...)
	c.roleEdit.Dirty = true
	return nil
}

// SetRoleMemberField 按草稿下标修改 localId/agent/model；实例改变且旧 pick 模型不在新实例可用目录
// （或新实例不支持 Caps.ModelOverride、已不在发现列表）时清空该成员模型为 follow。只改本地草稿。
func (c *M3Controller) SetRoleMemberField(index int, field, value string) error {
	instances := c.eng.Projection().Discovery.Instances
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.roleEdit == nil {
		return c.roleEditNoticeLocked(errors.New("尚未打开角色成员编辑器，无法修改成员"))
	}
	if c.roleEdit.BuiltinTemplate {
		return c.roleEditNoticeLocked(errors.New("内置角色模板编辑不修改成员，请使用“编辑成员”配置成员"))
	}
	if index < 0 || index >= len(c.roleEdit.Members) {
		return c.roleEditNoticeLocked(fmt.Errorf("成员下标 %d 超出范围（当前 %d 个成员）", index, len(c.roleEdit.Members)))
	}
	m := &c.roleEdit.Members[index]
	switch field {
	case "localId":
		m.LocalID = value
	case "agent":
		m.AgentID = value
		if m.Model != "" && !roleModelSelectableOnInstance(instances, value, m.Model) {
			m.Model = ""
		}
	case "model":
		m.Model = value
	default:
		return c.roleEditNoticeLocked(fmt.Errorf("未知角色成员字段 %q（仅支持 localId|agent|model）", field))
	}
	c.notice = ""
	c.roleEdit.Dirty = true
	return nil
}

// SetRoleDraftScope 修改草稿保存范围：user（~/.coagents/roles）或 workspace（当前工作区 .coagents/roles）。
func (c *M3Controller) SetRoleDraftScope(scope string) error {
	scope = strings.TrimSpace(scope)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.roleEdit == nil {
		return c.roleEditNoticeLocked(errors.New("尚未打开角色成员编辑器，无法修改保存范围"))
	}
	if c.roleEdit.Custom {
		return c.roleEditNoticeLocked(errors.New("自定义角色的作用域（scope）不可更改：ID/scope 固定，仅支持修改名称、Prompt、Sandbox 与成员"))
	}
	if scope != "user" && scope != "workspace" {
		return c.roleEditNoticeLocked(fmt.Errorf("保存范围 %q 非法（仅支持 user|workspace）", scope))
	}
	c.roleEdit.Scope = scope
	c.roleEdit.Dirty = true
	return nil
}

// SetRoleDraftField 修改新建自定义角色草稿的 role/name/prompt/sandbox/schema/owns，或编辑自定义角色
// 草稿的 name/prompt/sandbox/enabled/schema/owns；只改本地草稿，不校验/不持久化（由后端同源校验决定
// 能否保存）。新建草稿恒启用且默认 approval=never/schema=none/owns=[]，不接受 enabled；新建与编辑
// 均禁止改 approval（只读固定）；编辑自定义角色草稿禁止改 role/roleID（ID 不可变）；owns 路径合法性
// 留给后端保存拒绝。内置成员编辑草稿旧拒绝文案不变；BuiltinTemplate 支持 name/prompt/enabled，
// schema/approval/owns 仅由职责固定、只读展示，setter 明确拒绝。
func (c *M3Controller) SetRoleDraftField(field, value string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.roleEdit == nil {
		return c.roleEditNoticeLocked(errors.New("尚未打开角色编辑器，无法修改角色字段"))
	}
	if c.roleEdit.BuiltinTemplate {
		switch field {
		case "name":
			c.roleEdit.Name = value
		case "prompt":
			c.roleEdit.Prompt = value
		case "enabled":
			if value != "true" && value != "false" {
				return c.roleEditNoticeLocked(fmt.Errorf("内置角色启用状态 %q 非法（仅支持精确的 true|false）", value))
			}
			c.roleEdit.Enabled = value == "true"
		case "role", "roleID":
			return c.roleEditNoticeLocked(errors.New("内置角色的角色 ID 不可更改；内置角色模板仅支持修改 name/prompt/enabled"))
		case "sandbox":
			return c.roleEditNoticeLocked(errors.New("内置角色 sandbox 由职责固定，不可在此表单编辑；仅支持修改 name/prompt/enabled"))
		case "approval", "schema", "owns":
			return c.roleEditNoticeLocked(fmt.Errorf("内置角色高级字段 %s 由职责固定，只读展示，不可编辑（不在此表单编辑；仅支持 name/prompt/enabled）", field))
		default:
			return c.roleEditNoticeLocked(fmt.Errorf("未知角色字段 %q（内置角色模板仅支持 name/prompt/enabled）", field))
		}
		c.notice = ""
		c.roleEdit.Dirty = true
		return nil
	}
	if !c.roleEdit.Create && !c.roleEdit.Custom {
		return c.roleEditNoticeLocked(errors.New("当前为内置角色成员编辑草稿，仅支持修改成员与保存范围"))
	}
	if c.roleEdit.Custom && (field == "role" || field == "roleID") {
		return c.roleEditNoticeLocked(errors.New("自定义角色的角色 ID 不可更改：ID/scope 固定，仅支持修改名称、Prompt、Sandbox、启用状态、成员、schema 与 owns"))
	}
	if field == "enabled" {
		if !c.roleEdit.Custom {
			return c.roleEditNoticeLocked(errors.New("新建自定义角色始终启用，不支持修改启用状态；仅编辑已有自定义角色可切换启用/停用"))
		}
		if value != "true" && value != "false" {
			return c.roleEditNoticeLocked(fmt.Errorf("自定义角色启用状态 %q 非法（仅支持精确的 true|false）", value))
		}
		c.roleEdit.Enabled = value == "true"
		c.notice = ""
		c.roleEdit.Dirty = true
		return nil
	}
	if field == "approval" {
		return c.roleEditNoticeLocked(errors.New("审批策略（approval）只读固定，不可编辑：交互审批通道尚未开放，ask 会被启动预检拒绝"))
	}
	if field == "schema" || field == "owns" {
		if field == "schema" {
			switch value {
			case "none", "review", "verdict", "questions", "plan":
				c.roleEdit.Schema = value
			default:
				return c.roleEditNoticeLocked(fmt.Errorf("自定义角色输出 Schema %q 非法（仅支持精确 none|review|verdict|questions|plan）", value))
			}
		} else {
			c.roleEdit.OwnsText = value
			c.roleEdit.Owns = parseRoleOwnsDraftInput(value)
		}
		c.notice = ""
		c.roleEdit.Dirty = true
		return nil
	}
	switch field {
	case "role", "roleID":
		c.roleEdit.RoleID = value
	case "name":
		c.roleEdit.Name = value
	case "prompt":
		c.roleEdit.Prompt = value
	case "sandbox":
		c.roleEdit.Sandbox = value
	default:
		allowed := "role/name/prompt/sandbox/schema/owns"
		if c.roleEdit.Custom {
			allowed = "name/prompt/sandbox/enabled/schema/owns"
		}
		return c.roleEditNoticeLocked(fmt.Errorf("未知角色字段 %q（仅支持 %s）", field, allowed))
	}
	c.notice = ""
	c.roleEdit.Dirty = true
	return nil
}

// parseRoleOwnsDraftInput 把自定义角色表单里的 owns 人类输入拆为路径列表：按换行或 ASCII 逗号分隔、
// trim 每段并忽略空段；空输入返回空切片（保存时编码为 []）。不在此校验 outbox 合法性/上限，由后端保存拒绝。
func parseRoleOwnsDraftInput(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '\n' || r == ','
	})
	owns := make([]string, 0, len(parts))
	for _, part := range parts {
		if own := strings.TrimSpace(part); own != "" {
			owns = append(owns, own)
		}
	}
	return owns
}

// normalizeRoleApproval 把自定义角色摘要里缺失的 approval 归一为只读展示值 never；非空值原样展示，
// 便于已有文件中的 ask 被如实显示并说明预检会拒绝，而不是伪装成 never。
func normalizeRoleApproval(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "never"
	}
	return raw
}

// normalizeRoleSchema 把自定义角色摘要里缺失的 schema 归一为 none；非空值原样展示。
func normalizeRoleSchema(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "none"
	}
	return raw
}

// roleMemberWire 是发往 Backend 的 Fields["members"] JSON 元素精确形态。
type roleMemberWire struct {
	LocalID string `json:"localId"`
	Agent   string `json:"agent"`
	Model   string `json:"model"`
}

func encodeRoleMemberWire(members []RoleMemberDraft) (string, error) {
	wire := make([]roleMemberWire, 0, len(members))
	for _, m := range members {
		wire = append(wire, roleMemberWire{LocalID: m.LocalID, Agent: m.AgentID, Model: m.Model})
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// encodeRoleOwnsWire 把解析后的 owns 草稿编码为 JSON 字符串数组；nil 也编码为 [] 而不是 null。
func encodeRoleOwnsWire(owns []string) (string, error) {
	if owns == nil {
		owns = []string{}
	}
	raw, err := json.Marshal(owns)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// SaveRoleDraft 把当前草稿组为一条精确 ui.Command 交给 M1 SendCommand（只写角色模板，不发 Engine 命令、
// 不做本地投影更新）：新建 → save-role-template（9 字段，含 schema/owns）；自定义编辑 → update-role-template（10 字段，
// 含 enabled/schema/owns）；
// 内置角色模板 → update-builtin-role-template（6 字段 role/workspace/scope/name/prompt/enabled）；
// 内置成员 → set-role-members（role/workspace/scope/members）。
// 成功清空草稿；命令失败保留草稿并让 M1 本地错误成为 View.Notice。当前后端不可编辑/无草稿时不发命令。
func (c *M3Controller) SaveRoleDraft() error {
	m1v := c.m1.View()
	c.mu.Lock()
	d := c.roleEdit
	if d == nil {
		c.mu.Unlock()
		return c.recordNotice(errors.New("尚未打开角色成员编辑器，无法保存"))
	}
	draft := roleEditDraft{
		RoleID: d.RoleID, Name: d.Name, Prompt: d.Prompt, Sandbox: d.Sandbox,
		Approval: d.Approval, Schema: d.Schema, OwnsText: d.OwnsText,
		Workspace: d.Workspace, Scope: d.Scope, Create: d.Create, Custom: d.Custom,
		BuiltinTemplate: d.BuiltinTemplate, Enabled: d.Enabled, Dirty: d.Dirty,
	}
	// localId 留空不再直接送到后端报非法：保存时自动补成唯一 memberN，用户仍可自定义短 ID。
	draft.Members = roleMembersWithDefaultLocalIDs(d.Members)
	draft.Owns = append([]string(nil), d.Owns...)
	c.mu.Unlock()

	if draft.Create {
		if !m1v.RoleCatalogEditable {
			return c.recordNotice(errors.New("当前后端不可新建自定义角色：仅 engine 后端可配置角色模板，LocalEngine 只读；未发送保存命令"))
		}
		raw, err := encodeRoleMemberWire(draft.Members)
		if err != nil {
			return c.recordNotice(fmt.Errorf("编码角色成员草稿失败: %w", err))
		}
		ownsRaw, err := encodeRoleOwnsWire(draft.Owns)
		if err != nil {
			return c.recordNotice(fmt.Errorf("编码角色产出白名单草稿失败: %w", err))
		}
		c.mu.Lock()
		c.notice = ""
		c.mu.Unlock()
		cmd := Command{Kind: "save-role-template", Fields: map[string]string{
			"role": draft.RoleID, "workspace": draft.Workspace, "scope": draft.Scope,
			"name": draft.Name, "prompt": draft.Prompt, "sandbox": draft.Sandbox, "members": raw,
			"schema": normalizeRoleSchema(draft.Schema), "owns": ownsRaw,
		}}
		if err := c.m1.SendCommand(cmd); err != nil {
			return err
		}
		c.mu.Lock()
		if c.roleEdit == d {
			c.roleEdit = nil
		}
		c.mu.Unlock()
		return nil
	}

	rt := findRoleTemplateSummary(m1v.RoleTemplates, draft.RoleID)
	if draft.Custom {
		if rt == nil || rt.Error != "" || !rt.CustomEditable || rt.Source != draft.Scope {
			return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可编辑：仅 engine 后端的自定义角色可更新，且目标来源/作用域须保持一致（LocalEngine 只读或角色已变化），未发送保存命令", draft.RoleID))
		}
		raw, err := encodeRoleMemberWire(draft.Members)
		if err != nil {
			return c.recordNotice(fmt.Errorf("编码角色成员草稿失败: %w", err))
		}
		ownsRaw, err := encodeRoleOwnsWire(draft.Owns)
		if err != nil {
			return c.recordNotice(fmt.Errorf("编码角色产出白名单草稿失败: %w", err))
		}
		c.mu.Lock()
		c.notice = ""
		c.mu.Unlock()
		cmd := Command{Kind: "update-role-template", Fields: map[string]string{
			"role": draft.RoleID, "workspace": draft.Workspace, "scope": draft.Scope,
			"name": draft.Name, "prompt": draft.Prompt, "sandbox": draft.Sandbox, "members": raw,
			"enabled": strconv.FormatBool(draft.Enabled),
			"schema":  draft.Schema, "owns": ownsRaw,
		}}
		if err := c.m1.SendCommand(cmd); err != nil {
			return err // 失败保留草稿；M1 已把真实错误写入 localNotice → View.Notice
		}
		c.mu.Lock()
		if c.roleEdit == d {
			c.roleEdit = nil
		}
		if c.roleDelete != nil && c.roleDelete.RoleID == draft.RoleID &&
			c.roleDelete.Scope == draft.Scope && c.roleDelete.Workspace == draft.Workspace {
			c.roleDelete = nil
		}
		c.mu.Unlock()
		return nil
	}
	if draft.BuiltinTemplate {
		if rt == nil || rt.Error != "" || !rt.MembersEditable || rt.CustomEditable {
			return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可编辑：仅 engine 后端成功加载的内置 analyst/coder/reviewer 可编辑内置角色模板（LocalEngine 只读或角色已变化），未发送保存命令", draft.RoleID))
		}
		c.mu.Lock()
		c.notice = ""
		c.mu.Unlock()
		cmd := Command{Kind: "update-builtin-role-template", Fields: map[string]string{
			"role": draft.RoleID, "workspace": draft.Workspace, "scope": draft.Scope,
			"name": draft.Name, "prompt": draft.Prompt, "enabled": strconv.FormatBool(draft.Enabled),
		}}
		if err := c.m1.SendCommand(cmd); err != nil {
			return err // 失败保留草稿；M1 已把真实错误写入 localNotice → View.Notice
		}
		c.mu.Lock()
		if c.roleEdit == d {
			c.roleEdit = nil
		}
		c.mu.Unlock()
		return nil
	}
	if rt == nil || !rt.MembersEditable {
		return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可编辑：仅 engine 后端且仅内置 analyst/coder/reviewer 可配置成员（LocalEngine 只读），未发送保存命令", draft.RoleID))
	}
	raw, err := encodeRoleMemberWire(draft.Members)
	if err != nil {
		return c.recordNotice(fmt.Errorf("编码角色成员草稿失败: %w", err))
	}
	// 清掉本地校验提示，让本次保存的真实结果（成功或 M1 错误）成为唯一 Notice 来源。
	c.mu.Lock()
	c.notice = ""
	c.mu.Unlock()
	cmd := Command{Kind: "set-role-members", Fields: map[string]string{
		"role": draft.RoleID, "workspace": draft.Workspace, "scope": draft.Scope, "members": raw,
	}}
	if err := c.m1.SendCommand(cmd); err != nil {
		return err // 失败保留草稿；M1 已把真实错误写入 localNotice → View.Notice
	}
	c.mu.Lock()
	if c.roleEdit == d {
		c.roleEdit = nil
	}
	c.mu.Unlock()
	return nil
}

// RestoreRoleDefault 发送精确的 ui.Command{Kind:"restore-role-default", Fields:{role,scope,workspace}}；
// scope 可为 user|workspace|空=effective。成功不清本地投影（由下一次 View 读真实投影），若当前草稿正是
// 该角色则一并关闭；失败不改草稿、真实错误由 M1 Notice 展示。不可编辑后端（LocalEngine）拒绝发命令。
// 若当前有未保存草稿会因「恢复默认」被丢弃（同角色草稿，或未保存的新建草稿可能占用该 ID），则保留草稿并
// 提示先保存/取消，不发命令；编辑其它角色时的脏草稿不受影响，仍可恢复该内置角色默认。
func (c *M3Controller) RestoreRoleDefault(roleID, scope string) error {
	roleID = strings.TrimSpace(roleID)
	scope = strings.TrimSpace(scope)
	switch scope {
	case "", "user", "workspace":
	default:
		return c.recordNotice(fmt.Errorf("恢复默认 scope %q 非法（仅支持 user|workspace|空=effective）", scope))
	}
	// 先于目标校验判断是否会被恢复默认清掉脏草稿（仅 Create 或同 RoleID）：优先给出未保存提示，零命令；
	// 其它角色的脏草稿不阻止恢复该内置默认（草稿保留），之后仍按目标真实状态校验/发送。
	c.mu.Lock()
	if c.roleEdit != nil && c.roleEdit.Dirty {
		if c.roleEdit.Create {
			c.notice = "当前有未保存的新建角色草稿；请先保存或取消，再恢复默认（已保留当前草稿，未发送任何命令）"
			c.mu.Unlock()
			return nil
		}
		if c.roleEdit.RoleID == roleID {
			c.notice = "当前角色有未保存修改；请先保存或取消，再恢复默认（已保留当前草稿，未发送任何命令）"
			c.mu.Unlock()
			return nil
		}
	}
	c.mu.Unlock()
	m1v := c.m1.View()
	rt := findRoleTemplateSummary(m1v.RoleTemplates, roleID)
	if rt == nil {
		return c.recordNotice(fmt.Errorf("未找到角色模板 %q，无法恢复默认", roleID))
	}
	if !rt.MembersEditable {
		return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可恢复默认：仅 engine 后端且仅内置 analyst/coder/reviewer 可配置成员（LocalEngine 只读），未发送任何命令", roleID))
	}
	c.mu.Lock()
	c.notice = ""
	c.mu.Unlock()
	cmd := Command{Kind: "restore-role-default", Fields: map[string]string{
		"role": roleID, "scope": scope, "workspace": roleTeamWorkspace(m1v),
	}}
	if err := c.m1.SendCommand(cmd); err != nil {
		return err
	}
	c.mu.Lock()
	if c.roleEdit != nil && c.roleEdit.RoleID == roleID {
		c.roleEdit = nil
	}
	c.mu.Unlock()
	return nil
}

// roleEditViewLocked 导出当前草稿的深拷贝快照；无草稿返回 nil。调用方须持有 c.mu。
func (c *M3Controller) roleEditViewLocked() *RoleEditView {
	d := c.roleEdit
	if d == nil {
		return nil
	}
	return &RoleEditView{
		RoleID: d.RoleID, Name: d.Name, Prompt: d.Prompt, Sandbox: d.Sandbox,
		Approval: d.Approval, Schema: d.Schema, Owns: append([]string(nil), d.Owns...), OwnsText: d.OwnsText,
		Workspace: d.Workspace, Scope: d.Scope,
		Members: append([]RoleMemberDraft(nil), d.Members...), Create: d.Create, Custom: d.Custom,
		BuiltinTemplate: d.BuiltinTemplate, Enabled: d.Enabled, Dirty: d.Dirty,
	}
}

// roleDeleteViewLocked 导出待确认删除快照的深拷贝；无待确认返回 nil。调用方须持有 c.mu。
func (c *M3Controller) roleDeleteViewLocked() *RoleDeleteView {
	d := c.roleDelete
	if d == nil {
		return nil
	}
	return &RoleDeleteView{RoleID: d.RoleID, Name: d.Name, Scope: d.Scope, Workspace: d.Workspace}
}

// RequestDeleteCustomRole 只设置“删除自定义角色”的本地待确认快照（零命令、零文件改动）。
// 仅 engine 后端成功加载的 user/workspace 自定义角色可请求；内置/local/不存在/错误行拒绝并记录 Notice。
func (c *M3Controller) RequestDeleteCustomRole(roleID string) error {
	roleID = strings.TrimSpace(roleID)
	m1v := c.m1.View()
	rt := findRoleTemplateSummary(m1v.RoleTemplates, roleID)
	if rt == nil {
		return c.recordNotice(fmt.Errorf("未找到角色模板 %q，无法删除", roleID))
	}
	if rt.Error != "" {
		return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可删除：模板加载失败（%s），未发送任何命令", roleID, rt.Error))
	}
	if !rt.CustomEditable {
		if rt.Source == "builtin" || rt.MembersEditable {
			return c.recordNotice(fmt.Errorf("角色模板 %q 为内置角色或已由内置路径管理，不可删除；内置角色只可编辑成员或恢复默认，未发送任何命令", roleID))
		}
		return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可删除：仅 engine 后端的自定义角色可删除（LocalEngine 只读），未发送任何命令", roleID))
	}
	if rt.Source != "user" && rt.Source != "workspace" {
		return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可删除：自定义角色来源 %q 不是 user/workspace，未发送任何命令", roleID, rt.Source))
	}
	workspace := roleTeamWorkspace(m1v)
	if rt.Source == "workspace" && workspace == "" {
		return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可删除：无法确定它所属的已打开工作区，未发送任何命令", roleID))
	}
	snapshot := &RoleDeleteView{RoleID: rt.ID, Name: rt.Name, Scope: rt.Source, Workspace: workspace}
	c.m1.clearLocalNotice()
	c.mu.Lock()
	c.roleDelete = snapshot
	c.notice = ""
	c.mu.Unlock()
	return nil
}

// ConfirmDeleteCustomRole 发送精确 delete-role-template；发送前按最新投影复核角色仍可删除且来源/作用域
// 与快照一致（local/内置/角色消失/来源变化拒绝且零命令）。成功清待确认并关闭匹配的编辑草稿；失败保留
// 待确认与真实 Notice。删除只走模板命令，不触碰 builtin restore 或 Engine/冻结会话。
func (c *M3Controller) ConfirmDeleteCustomRole() error {
	m1v := c.m1.View()
	c.mu.Lock()
	snap := c.roleDelete
	if snap == nil {
		c.mu.Unlock()
		return c.recordNotice(errors.New("当前没有待确认删除的自定义角色，未发送任何命令"))
	}
	snapshot := *snap
	c.mu.Unlock()

	rt := findRoleTemplateSummary(m1v.RoleTemplates, snapshot.RoleID)
	switch {
	case rt == nil || rt.Error != "":
		return c.recordNotice(fmt.Errorf("待删除的角色模板 %q 已不存在或加载失败，未发送删除命令", snapshot.RoleID))
	case !rt.CustomEditable:
		return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可删除：仅 engine 后端的自定义角色可删除（LocalEngine 只读），未发送删除命令", snapshot.RoleID))
	case (rt.Source != "user" && rt.Source != "workspace") || rt.Source != snapshot.Scope:
		return c.recordNotice(fmt.Errorf("待删除角色 %q 的生效来源/作用域已变化（原为 %s，当前 %s），未发送删除命令；请取消后重新选择", snapshot.RoleID, snapshot.Scope, rt.Source))
	}
	c.mu.Lock()
	if c.roleDelete == nil || *c.roleDelete != snapshot {
		c.mu.Unlock()
		return c.recordNotice(errors.New("待确认删除状态已变化，未发送删除命令"))
	}
	c.notice = ""
	c.mu.Unlock()
	cmd := Command{Kind: "delete-role-template", Fields: map[string]string{
		"role": snapshot.RoleID, "workspace": snapshot.Workspace, "scope": snapshot.Scope,
	}}
	if err := c.m1.SendCommand(cmd); err != nil {
		return err // 失败保留待确认；M1 真实错误经 View.Notice 展示
	}
	c.mu.Lock()
	if c.roleDelete != nil && *c.roleDelete == snapshot {
		c.roleDelete = nil
	}
	if c.roleEdit != nil && !c.roleEdit.Create && c.roleEdit.RoleID == snapshot.RoleID &&
		c.roleEdit.Scope == snapshot.Scope && c.roleEdit.Workspace == snapshot.Workspace {
		c.roleEdit = nil
	}
	c.mu.Unlock()
	return nil
}

// CancelDeleteCustomRole 只清除本地待确认删除快照（零命令、不改文件/草稿）并清掉本地提示。
func (c *M3Controller) CancelDeleteCustomRole() {
	c.m1.clearLocalNotice()
	c.mu.Lock()
	c.roleDelete = nil
	c.notice = ""
	c.mu.Unlock()
}
