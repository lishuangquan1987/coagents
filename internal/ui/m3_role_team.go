package ui

import (
	"encoding/json"
	"errors"
	"fmt"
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
	RoleID    string
	Name      string
	Prompt    string
	Sandbox   string
	Workspace string
	Scope     string // "user" | "workspace"
	Members   []RoleMemberDraft
	Create    bool
	Dirty     bool
}

// roleEditDraft 是 controller 持有的角色成员编辑草稿；editor 的控件信号只做展示，权威输入在此。
type roleEditDraft struct {
	RoleID    string
	Name      string
	Prompt    string
	Sandbox   string
	Workspace string
	Scope     string
	Members   []RoleMemberDraft
	Create    bool
	Dirty     bool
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

// OpenRoleEditor 从当前 M1 投影的角色摘要打开本地成员编辑草稿（不发送命令、不改投影/模板文件）。
// 角色不存在或当前后端不可编辑（MembersEditable=false，如 LocalEngine）时记录提示并返回错误、不建草稿。
// 初始 scope 按当前生效来源选择：Source=workspace → workspace，否则 user；Workspace 记录当前活动工作区。
func (c *M3Controller) OpenRoleEditor(roleID string) error {
	roleID = strings.TrimSpace(roleID)
	m1v := c.m1.View()
	rt := findRoleTemplateSummary(m1v.RoleTemplates, roleID)
	if rt == nil {
		return c.recordNotice(fmt.Errorf("未找到角色模板 %q，无法编辑成员", roleID))
	}
	if !rt.MembersEditable {
		return c.recordNotice(fmt.Errorf("角色模板 %q 当前不可编辑：仅 engine 后端且仅内置 analyst/coder/reviewer 可配置成员（LocalEngine 只读），未发送任何命令", roleID))
	}
	scope := "user"
	if rt.Source == "workspace" {
		scope = "workspace"
	}
	draft := &roleEditDraft{
		RoleID: rt.ID, Name: rt.Name, Sandbox: rt.Sandbox,
		Workspace: roleTeamWorkspace(m1v), Scope: scope,
		Members: make([]RoleMemberDraft, 0, len(rt.Members)),
	}
	for _, m := range rt.Members {
		draft.Members = append(draft.Members, RoleMemberDraft{LocalID: m.LocalID, AgentID: m.AgentID, Model: m.Model})
	}
	// 打开编辑器是新的本地操作：清掉之前遗留的本地错误提示，使 Notice 反映本次操作。
	c.m1.clearLocalNotice()
	c.mu.Lock()
	c.roleEdit = draft
	c.notice = ""
	c.mu.Unlock()
	return nil
}

// OpenNewRoleEditor 打开“新建自定义角色”的本地草稿（不持久化、不发命令、不写文件）。
// 仅 RoleCatalogEditable=true 的 engine 后端允许；LocalEngine 明确记录只读原因且不建草稿。
// 初始为 1 个成员空行（默认选首个 available 实例）、Sandbox=read-only、Scope=user，
// 名称/ID/Prompt 待用户填写；保存由 save-role-template 后端校验后落盘。
func (c *M3Controller) OpenNewRoleEditor() error {
	m1v := c.m1.View()
	if !m1v.RoleCatalogEditable {
		return c.recordNotice(errors.New("当前后端不可新建自定义角色：仅 engine 后端可配置角色模板，LocalEngine 只读；未发送任何命令"))
	}
	instances := c.eng.Projection().Discovery.Instances
	draft := &roleEditDraft{
		Create: true, Workspace: roleTeamWorkspace(m1v), Scope: "user", Sandbox: "read-only",
		Members: []RoleMemberDraft{{AgentID: firstAvailableInstanceID(instances)}},
	}
	c.m1.clearLocalNotice()
	c.mu.Lock()
	c.roleEdit = draft
	c.notice = ""
	c.mu.Unlock()
	return nil
}

// CloseRoleEditor 丢弃本地成员草稿（不发送命令、不改投影）；失败保存留下的 M1 提示按 M1 既有语义在下一次成功命令/切会话时清除。
func (c *M3Controller) CloseRoleEditor() {
	c.mu.Lock()
	c.roleEdit = nil
	c.notice = ""
	c.mu.Unlock()
}

// AddRoleMember 在草稿尾部追加一个空 localId 成员；若存在 available 实例则默认选中首个可用实例
// （仍是草稿，用户可在实例下拉中修改；无可用实例时 AgentID 留空，保存由后端如实拒绝）。
func (c *M3Controller) AddRoleMember() error {
	instances := c.eng.Projection().Discovery.Instances
	agentID := firstAvailableInstanceID(instances)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.roleEdit == nil {
		return c.roleEditNoticeLocked(errors.New("尚未打开角色成员编辑器，无法添加成员"))
	}
	c.roleEdit.Members = append(c.roleEdit.Members, RoleMemberDraft{AgentID: agentID})
	c.roleEdit.Dirty = true
	return nil
}

// RemoveRoleMember 按当前草稿下标移除一个成员（允许暂时删到空列表；空列表保存由后端如实拒绝）。
func (c *M3Controller) RemoveRoleMember(index int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.roleEdit == nil {
		return c.roleEditNoticeLocked(errors.New("尚未打开角色成员编辑器，无法移除成员"))
	}
	if index < 0 || index >= len(c.roleEdit.Members) {
		return c.roleEditNoticeLocked(fmt.Errorf("成员下标 %d 超出范围（当前 %d 个成员）", index, len(c.roleEdit.Members)))
	}
	if c.roleEdit.Create && len(c.roleEdit.Members) <= 1 {
		return c.roleEditNoticeLocked(errors.New("新建自定义角色至少需要 1 个成员，不能移除最后一行"))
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
	if scope != "user" && scope != "workspace" {
		return c.roleEditNoticeLocked(fmt.Errorf("保存范围 %q 非法（仅支持 user|workspace）", scope))
	}
	c.roleEdit.Scope = scope
	c.roleEdit.Dirty = true
	return nil
}

// roleMemberWire 是发往 Backend set-role-members 的 Fields["members"] JSON 元素精确形态。
// SetRoleDraftField 修改“新建自定义角色”草稿的 role/name/prompt/sandbox 字段；只改本地草稿，
// 不校验/不持久化（由 save-role-template 后端同源校验决定能否保存）。内置成员编辑草稿不允许改这些字段。
func (c *M3Controller) SetRoleDraftField(field, value string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.roleEdit == nil {
		return c.roleEditNoticeLocked(errors.New("尚未打开角色编辑器，无法修改角色字段"))
	}
	if !c.roleEdit.Create {
		return c.roleEditNoticeLocked(errors.New("当前为内置角色成员编辑草稿，仅支持修改成员与保存范围"))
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
		return c.roleEditNoticeLocked(fmt.Errorf("未知角色字段 %q（仅支持 role/name/prompt/sandbox）", field))
	}
	c.notice = ""
	c.roleEdit.Dirty = true
	return nil
}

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

// SaveRoleDraft 把当前草稿组为一条精确的 ui.Command{Kind:"set-role-members", Fields:{role,workspace,scope,members}}
// 交给 M1 SendCommand（只写角色模板，不发 Engine 命令、不做本地投影更新）。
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
		Workspace: d.Workspace, Scope: d.Scope, Create: d.Create, Dirty: d.Dirty,
	}
	draft.Members = append([]RoleMemberDraft(nil), d.Members...)
	c.mu.Unlock()

	if draft.Create {
		if !m1v.RoleCatalogEditable {
			return c.recordNotice(errors.New("当前后端不可新建自定义角色：仅 engine 后端可配置角色模板，LocalEngine 只读；未发送保存命令"))
		}
		raw, err := encodeRoleMemberWire(draft.Members)
		if err != nil {
			return c.recordNotice(fmt.Errorf("编码角色成员草稿失败: %w", err))
		}
		c.mu.Lock()
		c.notice = ""
		c.mu.Unlock()
		cmd := Command{Kind: "save-role-template", Fields: map[string]string{
			"role": draft.RoleID, "workspace": draft.Workspace, "scope": draft.Scope,
			"name": draft.Name, "prompt": draft.Prompt, "sandbox": draft.Sandbox, "members": raw,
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
func (c *M3Controller) RestoreRoleDefault(roleID, scope string) error {
	roleID = strings.TrimSpace(roleID)
	scope = strings.TrimSpace(scope)
	switch scope {
	case "", "user", "workspace":
	default:
		return c.recordNotice(fmt.Errorf("恢复默认 scope %q 非法（仅支持 user|workspace|空=effective）", scope))
	}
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
		Workspace: d.Workspace, Scope: d.Scope,
		Members: append([]RoleMemberDraft(nil), d.Members...), Create: d.Create, Dirty: d.Dirty,
	}
}
