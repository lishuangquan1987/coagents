package ui

import (
	"fmt"
	"strconv"
	"strings"

	"coagents/internal/agent"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// m3RoleSourceLabel 把模板来源映射为中文标签；未知来源原样展示，不猜。
func m3RoleSourceLabel(source string) string {
	switch source {
	case "builtin":
		return "内置"
	case "user":
		return "用户覆盖"
	case "workspace":
		return "工作区覆盖"
	case "":
		return "未标注来源"
	default:
		return source
	}
}

// m3RoleRowActions 返回内置角色行的成员编辑/恢复动作：仅 MembersEditable=true、非自定义能力且模板
// 成功加载的 engine 后端可编辑；仅存在覆盖（Source!=builtin）时可恢复默认。自定义角色由
// m3RoleCustomActions 负责“编辑角色/删除角色”；LocalEngine（零值能力）不产生任何入口。
func m3RoleRowActions(rt RoleTemplateSummary) (canEdit, canRestore bool) {
	if rt.Error != "" || !rt.MembersEditable || rt.CustomEditable {
		return false, false
	}
	return true, rt.Source != "" && rt.Source != "builtin"
}

// m3RoleCustomActions 返回自定义角色行的“编辑角色/删除角色”动作：仅成功加载、CustomEditable=true 且
// 来源为 user/workspace 的 engine 后端自定义角色。LocalEngine/内置/加载错误行均不产生这些入口。
func m3RoleCustomActions(rt RoleTemplateSummary) (canEdit, canDelete bool) {
	if rt.Error != "" || !rt.CustomEditable || (rt.Source != "user" && rt.Source != "workspace") {
		return false, false
	}
	return true, true
}

// m3RoleBuiltinTemplateActions 判断角色是否可打开“编辑内置角色”模板表单：仅 engine 后端成功加载的
// 内置 analyst/coder/reviewer（MembersEditable && !CustomEditable && Error==""）；LocalEngine/自定义/
// 错误行均不可用。成员编辑/恢复默认仍由 m3RoleRowActions 保持旧语义。
func m3RoleBuiltinTemplateActions(rt RoleTemplateSummary) bool {
	return rt.Error == "" && rt.MembersEditable && !rt.CustomEditable
}

// m3RoleScopeText 只读展示自定义角色作用域；scope 本身不可在编辑表单中切换。
func m3RoleScopeText(scope string) string {
	switch scope {
	case "user":
		return "用户级（user，全局 ~/.coagents/roles）"
	case "workspace":
		return "工作区级（workspace，仅当前工作区 .coagents/roles）"
	default:
		return scope
	}
}

// m3RoleMemberSummary 生成单成员摘要：coder.coder-1 → dsh-1（模型 model-a / 跟随实例默认）。
func m3RoleMemberSummary(m RoleMemberSummary) string {
	member := m.MemberID
	if member == "" {
		member = m.LocalID
	}
	if member == "" {
		member = "（未命名成员）"
	}
	agent := m.AgentID
	if agent == "" {
		agent = "未指定实例"
	}
	model := "跟随实例默认"
	if m.Model != "" {
		model = "模型 " + m.Model
	}
	return fmt.Sprintf("%s → %s（%s）", member, agent, model)
}

// m3RoleTeamSummary 生成角色成员摘要行（模板加载失败时为真实错误）。
func m3RoleTeamSummary(rt RoleTemplateSummary) string {
	if rt.Error != "" {
		return "模板加载失败：" + rt.Error
	}
	if len(rt.Members) == 0 {
		return "成员：未加载"
	}
	parts := make([]string, 0, len(rt.Members))
	for _, m := range rt.Members {
		parts = append(parts, m3RoleMemberSummary(m))
	}
	return fmt.Sprintf("成员 %d：%s", len(rt.Members), strings.Join(parts, " · "))
}

func m3RoleSandboxLabel(sandbox string) string {
	switch sandbox {
	case "read-only":
		return "只读"
	case "workspace-write":
		return "可写（workspace-write）"
	case "":
		return "未声明 sandbox"
	default:
		return sandbox
	}
}

func m3RoleSourceTag(source string) ant.TagOption {
	switch source {
	case "builtin":
		return ant.TagSuccess()
	case "user":
		return ant.TagCyan()
	case "workspace":
		return ant.TagPrimary()
	default:
		return ant.TagWarning()
	}
}

func findDriverInstance(instances []DriverInstance, id string) *DriverInstance {
	for i := range instances {
		if instances[i].ID == id {
			return &instances[i]
		}
	}
	return nil
}

// m3RoleInstanceOptions 只列出 Status=available 的实例作为可选项（ID 为值，label 附带真名）；不可用实例
// 不被当作可选项，避免用户从编辑器选出后端必拒的成员。
func m3RoleInstanceOptions(instances []DriverInstance) []ant.SelectItem[string] {
	items := make([]ant.SelectItem[string], 0, len(instances))
	for _, inst := range instances {
		if inst.Status != agent.AgentAvailable {
			continue
		}
		label := inst.ID
		if inst.Label != "" && inst.Label != inst.ID {
			label = inst.ID + "（" + inst.Label + "）"
		}
		items = append(items, ant.SelectItem[string]{Label: label, Value: inst.ID})
	}
	return items
}

// m3RoleMemberInstanceOptions 在可用实例之外，为当前成员已选但不可用/未登记的实例保留一个带真实状态
// 的「当前值」选项（与 m3RoleModelOptions 同口径）：既不静默改值，也不让下拉看起来像没选实例；
// 该值是否可保存仍由后端同源预检裁决。当前值可用或为空时与 m3RoleInstanceOptions 完全一致。
func m3RoleMemberInstanceOptions(instances []DriverInstance, current string) []ant.SelectItem[string] {
	items := m3RoleInstanceOptions(instances)
	if current == "" {
		return items
	}
	for _, it := range items {
		if it.Value == current {
			return items
		}
	}
	suffix := "未登记"
	if inst := findDriverInstance(instances, current); inst != nil {
		suffix = string(inst.Status)
		if reason := strings.TrimSpace(inst.StatusReason); reason != "" {
			suffix += "：" + reason
		}
	}
	return append(items, ant.SelectItem[string]{Label: current + "（当前值 · " + suffix + "）", Value: current})
}

// m3RoleMemberInstanceIssue 返回当前成员实例不可保存的真实原因（空串=实例可用或尚未选择）。只用于
// 编辑区的可读提示，不参与保存判断；不把不可用实例伪装成可用选项。
func m3RoleMemberInstanceIssue(instances []DriverInstance, agentID string) string {
	if agentID == "" {
		return ""
	}
	inst := findDriverInstance(instances, agentID)
	if inst == nil {
		return "未在本机登记"
	}
	if inst.Status == agent.AgentAvailable {
		return ""
	}
	issue := string(inst.Status)
	if reason := strings.TrimSpace(inst.StatusReason); reason != "" {
		issue += "：" + reason
	}
	return "不可用（" + issue + "）"
}

// m3RoleModelOptions 生成模型下拉：首项「跟随实例默认」=空值；实例支持 Caps.ModelOverride 时列出已探测
// 模型；当前值不在目录中时仍作为独立选项展示（不静默改值，是否合法由后端同源预检裁决）。
func m3RoleModelOptions(instances []DriverInstance, agentID, current string) []ant.SelectItem[string] {
	items := []ant.SelectItem[string]{{Label: "跟随实例默认", Value: ""}}
	seen := map[string]bool{"": true}
	inst := findDriverInstance(instances, agentID)
	if inst != nil && inst.Caps.ModelOverride {
		for _, m := range inst.Models {
			if seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			label := m.ID
			if m.Name != "" && m.Name != m.ID {
				label = m.ID + "（" + m.Name + "）"
			}
			items = append(items, ant.SelectItem[string]{Label: label, Value: m.ID})
		}
	}
	if current != "" && !seen[current] {
		items = append(items, ant.SelectItem[string]{Label: current + "（当前值）", Value: current})
	}
	return items
}

func m3RoleScopeItems() []ant.SelectItem[string] {
	return []ant.SelectItem[string]{
		{Label: "用户级（~/.coagents/roles）", Value: "user"},
		{Label: "仅本工作区（.coagents/roles）", Value: "workspace"},
	}
}

// m3RoleUnavailableInstancesText 描述没有 available 实例时的真实状态/原因（不伪造可用性）。
func m3RoleUnavailableInstancesText(instances []DriverInstance) string {
	if len(instances) == 0 {
		return "没有已登记实例：请先在“扫描、驱动与设置”中重新扫描、修复或校准可用 CLI。"
	}
	parts := make([]string, 0, len(instances))
	for _, inst := range instances {
		if reason := strings.TrimSpace(inst.StatusReason); reason != "" {
			parts = append(parts, fmt.Sprintf("%s（%s：%s）", inst.ID, inst.Status, reason))
		} else {
			parts = append(parts, fmt.Sprintf("%s（%s）", inst.ID, inst.Status))
		}
	}
	return "当前没有 available 实例，不能保存新成员；已登记实例真实状态：" + strings.Join(parts, "；")
}

// m3RoleMemberSignals 是一行成员编辑控件的信号（在整棵控件树生命周期复用，不每次 snapshot 新建）。
type m3RoleMemberSignals struct {
	localID *ui.Signal[string]
	agent   *ui.Signal[string]
	model   *ui.Signal[string]
}

// m3RoleTeamSignals 是角色成员编辑区的输入信号集合：按草稿下标复用，由 View.RoleEdit 单向回填；
// 与 cardSigs 同理，ui.Dynamic 重跑时不能丢失用户正在输入的自由文本与选择。
type m3RoleTeamSignals struct {
	rows     []*m3RoleMemberSignals
	scope    *ui.Signal[string]
	roleID   *ui.Signal[string]
	name     *ui.Signal[string]
	prompt   *ui.Signal[string]
	sandbox  *ui.Signal[string]
	enabled  *ui.Signal[string]
	schema   *ui.Signal[string]
	approval *ui.Signal[string]
	ownsText *ui.Signal[string]

	// pendingScrollRole 是本次 UI 点击要打开的角色编辑：只由角色坞/角色动态/角色行点击写入，
	// 下一次渲染到该角色编辑器时把编辑卡滚入视口并清零。它不是业务状态，不参与投影/命令/持久化。
	pendingScrollRole string
	// pendingRestore* 是“恢复默认”的 UI-only 待确认快照：首次点击只记录角色/生效层/工作区并请求重绘，
	// 不发送命令；确认时用最新视图校验上下文一致后才调用既有 RestoreRoleDefault。角色消失、来源/工作区
	// 变化或打开编辑草稿时清除，避免在已变化的上下文里误删覆盖。
	pendingRestoreRole      string
	pendingRestoreSource    string
	pendingRestoreWorkspace string
	// pendingDiscardKey 是“取消（放弃未保存修改）”的 UI-only 待确认编辑器 key（新建固定 "create"、
	// 编辑 "role:<ID>"；空串=无待确认，不能把默认空值当成匹配新建草稿的空 RoleID）。脏草稿首次点取消
	// 只设置它并请求重绘（零命令）；确认区「继续编辑」保留草稿，「确认放弃并取消」才调用既有
	// CloseRoleEditor。草稿变干净/切换编辑器/关闭时由渲染校验清除；干净草稿取消仍直接关闭。
	pendingDiscardKey string
	// scrollEpoch 是 UI-only 的响应式滚动请求代次：每次点击角色入口（即使打开的是同一个已打开角色、
	// View.RoleEdit 值完全没变）都以 Signal.Update 递增，立即通知角色区 DynamicOn 重算签名并重渲染；
	// 否则签名不变不会重跑编辑卡，挂起要等下一次 rev tick/草稿修改才生效。
	scrollEpoch *ui.Signal[uint64]
	// view 是外层群聊根的最新视图读取器（snapshot）：角色行/新建/恢复按钮的渲染闭包可能持有草稿变脏前
	// 的旧 v（点击与重绘之间存在一帧间隙），回调时改读 view 才能把被拦下的入口滚回当前仍打开的脏编辑器。
	// 仅布局层使用，不是业务状态；未接线（直接 renderM3RoleTeams 的单元测试）时回退为点击参数。
	view func() M3View
}

func newM3RoleTeamSignals() *m3RoleTeamSignals {
	return &m3RoleTeamSignals{
		scope: ui.NewSignal("user"), roleID: ui.NewSignal(""), name: ui.NewSignal(""),
		prompt: ui.NewSignal(""), sandbox: ui.NewSignal("read-only"), enabled: ui.NewSignal("true"),
		schema: ui.NewSignal("none"), approval: ui.NewSignal("never"), ownsText: ui.NewSignal(""),
		scrollEpoch: ui.NewSignal[uint64](0),
	}
}

// requestScroll 记录一次角色入口点击的滚动目标并响应式递增 UI-only 代次，保证同一角色已打开且
// 视图值未变时角色区立即重渲染一次来消费挂起（无需等下一个 rev tick）；不发送命令、不修改投影。
func (s *m3RoleTeamSignals) requestScroll(roleID string) {
	if s == nil {
		return
	}
	s.pendingScrollRole = roleID
	if s.scrollEpoch != nil {
		s.scrollEpoch.Update(func(n uint64) uint64 { return n + 1 })
	}
}

// refresh 仅递增 UI-only 渲染代次，让角色区立即重算签名并消费 pendingRestore* 等本地展示状态；
// 不发送命令、不改草稿/投影。
func (s *m3RoleTeamSignals) refresh() {
	if s != nil && s.scrollEpoch != nil {
		s.scrollEpoch.Update(func(n uint64) uint64 { return n + 1 })
	}
}

// clearRestoreConfirm 只丢弃“恢复默认”的本地待确认快照，零命令。
func (s *m3RoleTeamSignals) clearRestoreConfirm() {
	if s == nil {
		return
	}
	s.pendingRestoreRole, s.pendingRestoreSource, s.pendingRestoreWorkspace = "", "", ""
}

// clearDiscardConfirm 只丢弃“取消脏草稿”的本地待确认标记，零命令、不改草稿。
func (s *m3RoleTeamSignals) clearDiscardConfirm() {
	if s != nil {
		s.pendingDiscardKey = ""
	}
}

// m3RoleEditDiscardKey 返回角色编辑草稿的丢弃确认身份：新建草稿（恒 Create=true）没有稳定 RoleID，
// 用固定 "create"；已有角色按 RoleID。空 RoleID 的异常非新建草稿返回空串（不进入待确认状态）。
func m3RoleEditDiscardKey(edit *RoleEditView) string {
	if edit == nil {
		return ""
	}
	if edit.Create {
		return "create"
	}
	if edit.RoleID == "" {
		return ""
	}
	return "role:" + edit.RoleID
}

// latestView 返回点击时最新的 M3View：根布局通过 view 接线（可能已领先渲染闭包一帧）；未接线回退参数。
func (s *m3RoleTeamSignals) latestView(fallback M3View) M3View {
	if s != nil && s.view != nil {
		return s.view()
	}
	return fallback
}

// effectiveScrollTarget 在点击时读取最新视图（若已由根布局接线），修正渲染闭包捕获旧草稿状态的问题；
// 未接线时等价于直接使用 requested，不改变既有 caller 行为。
func (s *m3RoleTeamSignals) effectiveScrollTarget(requested string) string {
	if s == nil || s.view == nil {
		return requested
	}
	return m3RoleEditEffectiveScrollTarget(s.view(), requested)
}

// m3RoleEditEffectiveScrollTarget 返回角色入口点击后应滚入视口的编辑卡所属角色：当前有未保存且非新建的
// 角色草稿时，打开其它角色会被 controller 拦下并保留原草稿，因此重滚目标应回到仍打开的原角色，
// 而不是被拒绝的目标（否则用户只看到提示却找不到编辑器）。新建草稿固定渲染在角色团队卡顶部，无需重滚。
func m3RoleEditEffectiveScrollTarget(v M3View, requested string) string {
	if v.RoleEdit != nil && v.RoleEdit.Dirty && !v.RoleEdit.Create && v.RoleEdit.RoleID != "" && v.RoleEdit.RoleID != requested {
		return v.RoleEdit.RoleID
	}
	return requested
}

// retain 把行信号数量对齐到当前草稿成员数：成员少时丢弃尾部，多时补新信号；值每次渲染从草稿同步。
func (s *m3RoleTeamSignals) retain(n int) {
	if n < 0 {
		n = 0
	}
	if n < len(s.rows) {
		s.rows = s.rows[:n]
	}
	for len(s.rows) < n {
		s.rows = append(s.rows, &m3RoleMemberSignals{
			localID: ui.NewSignal(""),
			agent:   ui.NewSignal(""),
			model:   ui.NewSignal(""),
		})
	}
}

// renderM3RoleTeams 在群聊/卡片区之后渲染内联角色团队卡：每角色展示名称/ID、来源、sandbox、覆盖/
// 停用标记、真实成员摘要与管理入口。engine 内置行有「编辑角色」（Name/Prompt/启停）、「编辑成员」/
// 「恢复默认」；自定义行有「编辑角色/删除角色」；LocalEngine 的只读态由卡片级说明统一提示，
// 不再在每个角色行重复同一段长说明。
func renderM3RoleTeams(v M3View, actions M3Actions, sigs *m3RoleTeamSignals) {
	if sigs == nil {
		sigs = newM3RoleTeamSignals()
	}
	if v.RoleEdit == nil {
		// 编辑器未打开（打开被拒/已保存/已取消）时丢弃挂起滚动，避免下一次无关打开被旧目标带着滚。
		sigs.pendingScrollRole = ""
		sigs.clearDiscardConfirm()
	}
	if sigs.pendingRestoreRole != "" {
		// 待确认上下文必须仍与当前视图一致（角色仍存在且可恢复、生效层与工作区未变），否则丢弃，
		// 由用户重新点击“恢复默认”在最新上下文下确认；不改投影、不发命令。
		rt := findRoleTemplateSummary(v.RoleTemplates, sigs.pendingRestoreRole)
		canRestore := false
		if rt != nil {
			_, canRestore = m3RoleRowActions(*rt)
		}
		if rt == nil || !canRestore || rt.Source != sigs.pendingRestoreSource || v.Workspace != sigs.pendingRestoreWorkspace {
			sigs.clearRestoreConfirm()
		}
	}
	deleteInRow := v.RoleDelete != nil && findRoleTemplateSummary(v.RoleTemplates, v.RoleDelete.RoleID) != nil
	consoleCard("角色团队（多成员 / 多实例）", func() {
		ui.Column().Style(style.Gap(6), style.Width(style.Fill)).Children(func() {
			ui.Row().Style(style.Width(style.Fill), style.Gap(10), style.Wrap(true), style.Align(style.Center)).Children(func() {
				ant.Paragraph("每个角色可配多个成员与实例；模板保存只影响后续新建会话，不改已冻结会话与旧 run。", ant.TextSecondary()).Style(style.Grow(1), style.MinWidth(280))
				if v.RoleCatalogEditable {
					ant.Button("新建自定义角色", ant.Primary(), ant.OnClick(func() {
						sigs.clearRestoreConfirm()
						sigs.requestScroll(sigs.effectiveScrollTarget(""))
						if actions.OpenNewRoleEditor != nil {
							actions.OpenNewRoleEditor()
						}
					}))
				}
			})
			if !v.RoleCatalogEditable {
				ant.Paragraph("当前后端只读（LocalEngine）：角色模板仅展示，切换 engine 后端后才可配置。", ant.TextSecondary())
			}
			if v.RoleEdit != nil && v.RoleEdit.Create {
				renderM3RoleEditor(v, *v.RoleEdit, actions, sigs)
			}
			if v.RoleDelete != nil && !deleteInRow {
				renderM3RoleDeleteConfirm(*v.RoleDelete, actions)
			}
			// 未保存草稿可能所属角色已被外部投影移除/改名来源：此时没有匹配角色行可挂编辑器，
			// 该脏草稿又会被各入口保护拦下；必须在顶部保留编辑卡并说明现状，让用户可查看内容并
			// 通过「取消」脱困（保存仍由后端校验拒绝），不能形成只能切会话的孤岛。
			if v.RoleEdit != nil && !v.RoleEdit.Create && findRoleTemplateSummary(v.RoleTemplates, v.RoleEdit.RoleID) == nil {
				ant.Alert("角色已不存在", ant.AlertType(ant.StatusWarning), ant.AlertDescription(fmt.Sprintf(
					"角色 %q 已不在当前角色列表中（可能被外部删除，或来源/作用域已变化）。未保存草稿仍保留在下方，可复制其中内容；保存会被后端拒绝，点「取消」后可打开其它角色。", v.RoleEdit.RoleID)))
				renderM3RoleEditor(v, *v.RoleEdit, actions, sigs)
			}
			if len(v.RoleTemplates) == 0 {
				ant.Paragraph("当前没有可展示的角色模板。", ant.TextSecondary())
				return
			}
			for _, rt := range v.RoleTemplates {
				renderM3RoleRow(v, rt, actions, sigs)
			}
		})
	})
}

func renderM3RoleRow(v M3View, rt RoleTemplateSummary, actions M3Actions, sigs *m3RoleTeamSignals) {
	canEdit, canRestore := m3RoleRowActions(rt)
	canCustomEdit, canCustomDelete := m3RoleCustomActions(rt)
	name := rt.Name
	if name == "" {
		name = rt.ID
	}
	ui.Column().Style(
		style.Gap(4), style.Width(style.Fill), style.PaddingX(10), style.PaddingY(6),
		style.Background(consoleBgRaised), style.Radius(8), style.BorderWidth(1), style.BorderColor(consoleBorder),
	).Children(func() {
		ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
			ant.Paragraph(fmt.Sprintf("%s（%s）", name, rt.ID), ant.TextStrong())
			ant.Tag(m3RoleSourceLabel(rt.Source), m3RoleSourceTag(rt.Source))
			if rt.Sandbox != "" {
				ant.Tag(m3RoleSandboxLabel(rt.Sandbox), ant.TagCyan())
			}
			if rt.Modified {
				ant.Tag("已覆盖")
			}
			if !rt.Enabled {
				ant.Tag("已停用", ant.TagWarning())
			}
		})
		if rt.Error != "" {
			ant.Alert("角色模板加载失败", ant.AlertType(ant.StatusWarning), ant.AlertDescription(rt.Error))
		} else {
			ant.Paragraph(m3RoleTeamSummary(rt), ant.TextSecondary()).Style(style.FontSize(12))
		}
		if canCustomEdit {
			ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
				ant.Button("编辑角色", ant.OnClick(func() {
					if actions.OpenRoleEditor != nil {
						sigs.clearRestoreConfirm()
						sigs.requestScroll(sigs.effectiveScrollTarget(rt.ID))
						actions.OpenRoleEditor(rt.ID)
					}
				}))
				if canCustomDelete {
					ant.Button("删除角色", ant.Danger(), ant.OnClick(func() {
						if actions.RequestDeleteCustomRole != nil {
							actions.RequestDeleteCustomRole(rt.ID)
						}
					}))
				}
			})
		} else if canEdit {
			ui.Row().Style(style.Gap(6)).Children(func() {
				if m3RoleBuiltinTemplateActions(rt) {
					ant.Button("编辑角色", ant.OnClick(func() {
						if actions.OpenBuiltinTemplateEditor != nil {
							sigs.clearRestoreConfirm()
							sigs.requestScroll(sigs.effectiveScrollTarget(rt.ID))
							actions.OpenBuiltinTemplateEditor(rt.ID)
						}
					}))
				}
				ant.Button("编辑成员", ant.OnClick(func() {
					if actions.OpenRoleEditor != nil {
						sigs.clearRestoreConfirm()
						sigs.requestScroll(sigs.effectiveScrollTarget(rt.ID))
						actions.OpenRoleEditor(rt.ID)
					}
				}))
				if canRestore && sigs.pendingRestoreRole != rt.ID {
					ant.Button("恢复默认", ant.OnClick(func() {
						fresh := sigs.latestView(v)
						sigs.clearRestoreConfirm()
						if m3RoleRestoreDirtyBlocked(fresh.RoleEdit, rt.ID) {
							// 既有脏草稿保护只拦新建草稿或目标角色自身脏稿：直接交给 controller 拦下并提示，
							// 不打开确认、不发命令。其它角色脏稿不阻止恢复该角色（仍应走确认）。
							sigs.requestScroll(sigs.effectiveScrollTarget(rt.ID))
							if actions.RestoreRoleDefault != nil {
								actions.RestoreRoleDefault(rt.ID, "")
							}
							return
						}
						sigs.pendingRestoreRole, sigs.pendingRestoreSource, sigs.pendingRestoreWorkspace = rt.ID, rt.Source, fresh.Workspace
						sigs.refresh()
					}))
				}
			})
		}
		if canRestore && sigs.pendingRestoreRole == rt.ID {
			renderM3RoleRestoreConfirm(v, rt, actions, sigs)
		}
		if v.RoleDelete != nil && v.RoleDelete.RoleID == rt.ID {
			renderM3RoleDeleteConfirm(*v.RoleDelete, actions)
		}
		if v.RoleEdit != nil && !v.RoleEdit.Create && v.RoleEdit.RoleID == rt.ID {
			renderM3RoleEditor(v, *v.RoleEdit, actions, sigs)
		}
	})
}

// renderM3RoleRestoreConfirm 渲染内置角色“恢复默认”的本地二次确认区：首次点击只设置 pendingRestore*，
// 这里展示角色名/ID、当前生效覆盖层与工作区，并如实说明只删生效层（工作区优先于用户覆盖，可能回落）。
// 确认才调用既有 RestoreRoleDefault；确认前用最新视图重新校验上下文/dirty，取消零命令。不是投影事实。
func renderM3RoleRestoreConfirm(v M3View, rt RoleTemplateSummary, actions M3Actions, sigs *m3RoleTeamSignals) {
	name := rt.Name
	if name == "" {
		name = rt.ID
	}
	ui.Column().Style(
		style.Width(style.Fill), style.Gap(4), style.Padding(8),
		style.Background(consoleBgSurface), style.Radius(8), style.BorderWidth(1), style.BorderColor(consoleBorder),
	).Children(func() {
		ant.Paragraph(fmt.Sprintf("待恢复默认：%s（%s）", name, rt.ID), ant.TextStrong())
		ant.Paragraph("当前生效覆盖层："+m3RoleScopeText(rt.Source), ant.TextStrong())
		if strings.TrimSpace(v.Workspace) != "" {
			ant.Paragraph("当前工作区："+v.Workspace, ant.TextSecondary())
		}
		ant.Paragraph("确认后只删除该角色在当前生效层的覆盖文件（存在工作区覆盖时先删工作区层；否则删用户层）。若更低层仍有覆盖，会回落到该层并继续生效，可再次恢复默认。其它角色、其它层文件、已冻结会话与旧 run 不受影响；不调用 Engine。", ant.TextSecondary())
		ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
			ant.Button("确认恢复默认", ant.Danger(), ant.OnClick(func() {
				fresh := sigs.latestView(v)
				roleID := rt.ID
				source := sigs.pendingRestoreSource
				workspace := sigs.pendingRestoreWorkspace
				if m3RoleRestoreDirtyBlocked(fresh.RoleEdit, roleID) {
					// 待确认期间出现新建/同角色脏草稿：走既有保护，只提示不发送；待确认状态清除。
					// 其它角色脏稿不阻止恢复该角色。
					sigs.clearRestoreConfirm()
					if actions.RestoreRoleDefault != nil {
						actions.RestoreRoleDefault(roleID, "")
					}
					sigs.refresh()
					return
				}
				freshRT := findRoleTemplateSummary(fresh.RoleTemplates, roleID)
				stillRestorable := false
				if freshRT != nil {
					_, stillRestorable = m3RoleRowActions(*freshRT)
				}
				if freshRT == nil || !stillRestorable || freshRT.Source != source || fresh.Workspace != workspace {
					// 上下文已变化（角色/覆盖层/工作区）：不发送，丢弃旧确认，回到最新视图重新选择。
					sigs.clearRestoreConfirm()
					sigs.refresh()
					return
				}
				sigs.clearRestoreConfirm()
				if actions.RestoreRoleDefault != nil {
					actions.RestoreRoleDefault(roleID, "")
				}
				sigs.refresh()
			}))
			ant.Button("取消", ant.OnClick(func() {
				sigs.clearRestoreConfirm()
				sigs.refresh()
			}))
		})
	})
}

// m3RoleRestoreDirtyBlocked 与 controller.RestoreRoleDefault 的脏草稿保护同口径：仅新建草稿或目标角色
// 自身脏稿会阻止恢复默认；其它角色的脏稿保留但不阻止，不能被确认流程误当作阻断而绕过二次确认。
func m3RoleRestoreDirtyBlocked(edit *RoleEditView, roleID string) bool {
	return edit != nil && edit.Dirty && (edit.Create || edit.RoleID == roleID)
}

// renderM3RoleDeleteConfirm 渲染删除自定义角色的本地二次确认区：展示角色名/ID/作用域及影响范围，
// 只有“确认删除”才由 controller 发精确 delete-role-template；“取消”只清待确认，零命令。
func renderM3RoleDeleteConfirm(d RoleDeleteView, actions M3Actions) {
	name := d.Name
	if name == "" {
		name = d.RoleID
	}
	consoleCard("删除自定义角色", func() {
		ui.Column().Style(style.Gap(6), style.Width(style.Fill)).Children(func() {
			ant.Paragraph(fmt.Sprintf("待删除角色：%s（%s）", name, d.RoleID), ant.TextStrong())
			ant.Paragraph("作用域："+m3RoleScopeText(d.Scope), ant.TextStrong())
			if d.Workspace != "" {
				ant.Paragraph("当前工作区："+d.Workspace, ant.TextSecondary())
			}
			ant.Paragraph("确认后将只删除该角色在目标层的模板文件（对应 .coagents/roles：user 全局目录或当前工作区目录）；其它角色、其它层文件、已冻结会话/旧 run 不受影响，之后新会话不再可选该角色。该操作只写/删模板文件，不调用 Engine。", ant.TextSecondary())
			ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
				ant.Button("确认删除", ant.Danger(), ant.OnClick(func() {
					if actions.ConfirmDeleteCustomRole != nil {
						actions.ConfirmDeleteCustomRole()
					}
				}))
				ant.Button("取消", ant.OnClick(func() {
					if actions.CancelDeleteCustomRole != nil {
						actions.CancelDeleteCustomRole()
					}
				}))
			})
		})
	})
}

// renderM3RoleEnabledControl 渲染启用/停用选择与影响说明：自定义编辑与内置模板编辑共用同一
// sigs.enabled 信号与选项文案；新建角色不渲染（创建恒启用）。tail 说明重新启用/恢复默认的差异。
func renderM3RoleEnabledControl(edit RoleEditView, actions M3Actions, sigs *m3RoleTeamSignals, tail string) {
	ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
		ant.Paragraph("启用状态", ant.TextSecondary())
		wantEnabled := strconv.FormatBool(edit.Enabled)
		if sigs.enabled.Peek() != wantEnabled {
			sigs.enabled.Set(wantEnabled)
		}
		ant.SelectOf(sigs.enabled, []ant.SelectItem[string]{
			{Label: "启用（新会话可选）", Value: "true"},
			{Label: "停用（新会话不可选）", Value: "false"},
		}, ant.OnChange(func() {
			if actions.SetRoleDraftField != nil {
				actions.SetRoleDraftField("enabled", sigs.enabled.Peek())
			}
		}))
	})
	ant.Paragraph("停用后新会话不再可选该角色；已冻结会话/旧 run 不受影响。"+tail, ant.TextSecondary())
}

// m3RoleSchemaItems 是自定义角色输出 Schema 的固定选项（中文标签同时带英文值）。
func m3RoleSchemaItems() []ant.SelectItem[string] {
	return []ant.SelectItem[string]{
		{Label: "无（none）", Value: "none"},
		{Label: "审阅结论（review）", Value: "review"},
		{Label: "终验结论（verdict）", Value: "verdict"},
		{Label: "澄清问题（questions）", Value: "questions"},
		{Label: "工作计划（plan）", Value: "plan"},
	}
}

// renderM3RoleAdvancedFields 渲染在新建自定义角色与既有自定义角色编辑器中：输出 Schema 可编辑、
// 审批策略只读固定（Create 为 never）、产出白名单（owns）自由输入；三者共用 m3RoleTeamSignals，由
// View.RoleEdit 单向回填。内置模板/内置成员不调用本函数；内置模板使用下面的只读 helper，不创建输入控件。
func renderM3RoleAdvancedFields(edit RoleEditView, actions M3Actions, sigs *m3RoleTeamSignals) {
	ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
		ant.Paragraph("输出 Schema", ant.TextSecondary())
		wantSchema := normalizeRoleSchema(edit.Schema)
		if sigs.schema.Peek() != wantSchema {
			sigs.schema.Set(wantSchema)
		}
		ant.SelectOf(sigs.schema, m3RoleSchemaItems(), ant.OnChange(func() {
			if actions.SetRoleDraftField != nil {
				actions.SetRoleDraftField("schema", sigs.schema.Peek())
			}
		}))
	})
	ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
		ant.Paragraph("审批策略", ant.TextSecondary())
		wantApproval := normalizeRoleApproval(edit.Approval)
		if sigs.approval.Peek() != wantApproval {
			sigs.approval.Set(wantApproval)
		}
		ant.Paragraph("当前 Approval："+sigs.approval.Peek()+"（固定/不可编辑：交互审批通道尚未开放，ask 会被启动预检拒绝）", ant.TextSecondary())
	})
	ui.Column().Style(style.Gap(2), style.Width(style.Fill)).Children(func() {
		ant.Paragraph("产出白名单（owns）", ant.TextSecondary())
		// 以原始输入 OwnsText 为权威回填，避免重渲染把用户刚输入的尾部换行/逗号/空格按解析列表
		// 规范化成无分隔符文本；Owns 仍是保存时编码用的解析结果。
		wantOwns := edit.OwnsText
		if sigs.ownsText.Peek() != wantOwns {
			sigs.ownsText.Set(wantOwns)
		}
		ant.TextArea(sigs.ownsText, ant.TextAreaRows(2), ant.Placeholder("每行一个 outbox/ 白名单路径（可留空；留空=沿用引擎默认白名单，也支持逗号分隔）"), ant.OnChange(func() {
			if actions.SetRoleDraftField != nil {
				actions.SetRoleDraftField("owns", sigs.ownsText.Peek())
			}
		}))
	})
	ant.Paragraph("留空=沿用引擎默认白名单（通常 outbox/report.md；reviewer 角色为 outbox/review.json）；清空不等于禁用 outbox 输出。", ant.TextSecondary())
	ant.Paragraph("高级字段只写该自定义角色模板，仅影响之后新建/冻结的会话；不将自定义角色变成 analyst/coder/reviewer 工作流角色，也不改动已冻结会话/旧 run。", ant.TextSecondary())
}

// m3RoleSchemaDisplay 把 schema 值映射为与可编辑 Select 相同的中文标签；未知值原样展示。
func m3RoleSchemaDisplay(raw string) string {
	raw = normalizeRoleSchema(raw)
	for _, item := range m3RoleSchemaItems() {
		if item.Value == raw {
			return item.Label
		}
	}
	return raw
}

// m3RoleOwnsDisplay 用中文顿号连接内置角色只读 owns；空列表明确显示“无（空）”。
func m3RoleOwnsDisplay(owns []string) string {
	if len(owns) == 0 {
		return "无（空）"
	}
	return strings.Join(owns, "、")
}

// renderM3RoleBuiltinAdvancedReadOnly 只读展示内置角色由职责固定的 schema/approval/owns 真值：
// 仅 Paragraph，不读取/写入编辑信号，不渲染 Select/TextArea；保存仍由 6 字段命令保留原值。
func renderM3RoleBuiltinAdvancedReadOnly(edit RoleEditView) {
	ant.Paragraph("高级字段（只读）", ant.TextStrong())
	ant.Paragraph("Schema（只读）："+m3RoleSchemaDisplay(edit.Schema), ant.TextSecondary())
	ant.Paragraph("Approval（只读）："+normalizeRoleApproval(edit.Approval)+"（固定，不可编辑；ask 当前会被启动预检拒绝）", ant.TextSecondary())
	ant.Paragraph("owns（只读）："+m3RoleOwnsDisplay(edit.Owns), ant.TextSecondary())
	ant.Paragraph("内置角色的 schema/approval/owns 由职责固定，只读展示，不在此表单编辑；保存保留原值。", ant.TextSecondary())
}

// m3RoleEditorSaveLabel 返回当前角色编辑表单的主操作文案（新建/自定义/内置模板/成员编辑四种路径）。
func m3RoleEditorSaveLabel(edit RoleEditView) string {
	switch {
	case edit.Create:
		return "创建角色"
	case edit.Custom || edit.BuiltinTemplate:
		return "保存修改"
	default:
		return "保存成员"
	}
}

// m3RoleEditorLongForm 标记需要首屏主操作条的长表单：新建自定义角色、编辑自定义角色、编辑内置角色。
// 成员编辑表单较短，保持原底部操作区不变。
func m3RoleEditorLongForm(edit RoleEditView) bool {
	return edit.Create || edit.Custom || edit.BuiltinTemplate
}

// renderM3RoleScopeControl 渲染保存范围控件：自定义角色只读展示；新建/内置/成员编辑可选 user|workspace。
// 调用方须先把 sigs.scope 与 edit.Scope 同步，避免重渲染后显示旧值。
func renderM3RoleScopeControl(edit RoleEditView, actions M3Actions, sigs *m3RoleTeamSignals) {
	ant.Paragraph("保存范围", ant.TextSecondary())
	if edit.Custom {
		ant.Paragraph(m3RoleScopeText(edit.Scope)+"（不可更改）", ant.TextStrong())
		return
	}
	ant.SelectOf(sigs.scope, m3RoleScopeItems(), ant.OnChange(func() {
		if actions.SetRoleDraftScope != nil {
			actions.SetRoleDraftScope(sigs.scope.Peek())
		}
	}))
}

// renderM3RoleCommitButtons 渲染主保存与取消按钮；长表单在首屏顶部和表单底部各有一份，同一动作。
// 脏草稿点「取消」先进入本地二次确认（pendingDiscardKey）：待确认期间这里不渲染保存/取消，避免
// 误保存或第二次取消；干净草稿取消仍直接关闭。取消点击取 latestView，刚输入尚未重绘的脏稿也会被保护。
func renderM3RoleCommitButtons(v M3View, edit RoleEditView, actions M3Actions, sigs *m3RoleTeamSignals) {
	editKey := m3RoleEditDiscardKey(&edit)
	if sigs != nil && sigs.pendingDiscardKey != "" && sigs.pendingDiscardKey == editKey && edit.Dirty {
		return
	}
	ant.Button(m3RoleEditorSaveLabel(edit), ant.Primary(), ant.OnClick(func() {
		if actions.SaveRoleDraft != nil {
			_ = actions.SaveRoleDraft()
		}
	}))
	ant.Button("取消", ant.OnClick(func() {
		if sigs == nil {
			if actions.CloseRoleEditor != nil {
				actions.CloseRoleEditor()
			}
			return
		}
		fresh := sigs.latestView(v)
		if fresh.RoleEdit == nil || !fresh.RoleEdit.Dirty {
			sigs.clearDiscardConfirm()
			if actions.CloseRoleEditor != nil {
				actions.CloseRoleEditor()
			}
			return
		}
		if key := m3RoleEditDiscardKey(fresh.RoleEdit); key != "" {
			sigs.pendingDiscardKey = key
		}
		sigs.refresh()
	}))
}

// renderM3RoleDiscardConfirm 渲染“取消脏草稿”的本地确认区：只说明后果与两个选择，不发送命令。
// 「确认放弃并取消」再次用最新视图确认该角色草稿仍脏才调用既有 CloseRoleEditor；「继续编辑」只清待确认。
func renderM3RoleDiscardConfirm(v M3View, edit RoleEditView, actions M3Actions, sigs *m3RoleTeamSignals) {
	ui.Column().Style(
		style.Width(style.Fill), style.Gap(4), style.Padding(8),
		style.Background(consoleBgSurface), style.Radius(8), style.BorderWidth(1), style.BorderColor(consoleBorder),
	).Children(func() {
		ant.Paragraph("放弃未保存修改？", ant.TextStrong())
		ant.Paragraph("取消后将丢弃当前角色草稿（尚未写入模板，丢弃后不可恢复）。如仍需保留修改，请点「继续编辑」。", ant.TextSecondary())
		ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
			ant.Button("确认放弃并取消", ant.Danger(), ant.OnClick(func() {
				editKey := sigs.pendingDiscardKey
				sigs.clearDiscardConfirm()
				fresh := sigs.latestView(v)
				if fresh.RoleEdit != nil && fresh.RoleEdit.Dirty && m3RoleEditDiscardKey(fresh.RoleEdit) == editKey {
					if actions.CloseRoleEditor != nil {
						actions.CloseRoleEditor()
					}
				}
				sigs.refresh()
			}))
			ant.Button("继续编辑", ant.OnClick(func() {
				sigs.clearDiscardConfirm()
				sigs.refresh()
			}))
		})
	})
}

// renderM3RoleEditorTopActions 为长表单提供首屏主操作条：保存范围与保存/取消不必滚到表单底部才可见。
// 底部仍保留保存/取消（编辑完可直接点），不改变任何按钮文案、回调、草稿或后端语义。
func renderM3RoleEditorTopActions(v M3View, edit RoleEditView, actions M3Actions, sigs *m3RoleTeamSignals) {
	if !m3RoleEditorLongForm(edit) {
		return
	}
	ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
		renderM3RoleScopeControl(edit, actions, sigs)
		renderM3RoleCommitButtons(v, edit, actions, sigs)
	})
}

// renderM3RoleEditDraftStatus 在编辑卡顶部展示草稿状态：Dirty 由 controller 草稿 setter 维护，界面此前
// 仅靠按钮/标题无法看出是否有未保存修改；提示行不取代保存/取消，也不改命令语义。
// 状态行在干净/脏两种状态下都渲染同一子元素结构、只换标签/文案：若首键后才插入新行，会改变控件树并让
// 正在逐键输入的字段丢焦点（P49/P50 owns 逐键测试实测）；常驻行避免编辑时布局跳动。
func renderM3RoleEditDraftStatus(edit RoleEditView) {
	ui.Row().Style(style.Width(style.Fill), style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
		status := "草稿未改动：保存前修改只留在本地草稿。"
		if edit.Dirty {
			ant.Tag("未保存修改", ant.TagWarning())
			status = "保存或取消前不会写入角色模板；再次打开同一角色会保留当前草稿。"
		} else {
			ant.Tag("草稿未改动")
		}
		ant.Paragraph(status, ant.TextSecondary()).Style(style.FontSize(12))
	})
}

// renderM3RoleEditor 渲染当前角色的内联编辑区：新建/编辑自定义角色显示名称/Prompt/Sandbox/成员/
// 输出 Schema/只读审批策略/owns 白名单（编辑已有自定义角色另有启用/停用；ID/作用域只读不可改；
// 新建 ID 可填、恒启用且 approval 固定 never，schema/owns 可在创建时选填默认 none/[]）；内置角色保持
// 既有成员编辑，内置模板编辑显示名称/Prompt/启用停用（Sandbox 只读、无成员区、高级字段只读展示不可编辑）。
// 每成员一行 localId / 可用实例 / 模型 / 移除。长表单（新建/自定义/内置模板）在说明下方有首屏主操作条
// （保存范围+保存/取消），底部仍保留保存/取消；新建/自定义的成员区排在高级字段（schema/owns）之前。
// 「添加成员」入口：新建/自定义长表单固定在顶部主操作条下方（不随下方成员行/角色坞滚动或换行失效），
// 长表单成员区标题行不再重复显示；内置成员短表单在成员区标题行显示。成员行/高级字段按内容滚动，
// 底部保留保存范围（短表单）或保存/取消（长表单顶部条原样）。信号从 View.RoleEdit 单向回填并回写草稿。
func renderM3RoleEditor(v M3View, edit RoleEditView, actions M3Actions, sigs *m3RoleTeamSignals) {
	instItems := m3RoleInstanceOptions(v.DiscoveryInstances)
	title := "编辑成员 · " + edit.RoleID
	if edit.Create {
		title = "新建自定义角色"
	} else if edit.Custom {
		title = "编辑自定义角色"
	} else if edit.BuiltinTemplate {
		title = "编辑内置角色"
	} else if edit.Name != "" && edit.Name != edit.RoleID {
		title = "编辑成员 · " + edit.Name + "（" + edit.RoleID + "）"
	}
	card := consoleCard(title, func() {
		ui.Column().Style(style.Gap(6), style.Width(style.Fill)).Children(func() {
			editKey := m3RoleEditDiscardKey(&edit)
			if sigs.pendingDiscardKey != "" && (sigs.pendingDiscardKey != editKey || !edit.Dirty) {
				// 草稿已保存/关闭/换了角色：丢弃确认上下文失效，静默清除（零命令）。
				sigs.clearDiscardConfirm()
			}
			renderM3RoleEditDraftStatus(edit)
			if sigs.pendingDiscardKey != "" && sigs.pendingDiscardKey == editKey && edit.Dirty {
				renderM3RoleDiscardConfirm(v, edit, actions, sigs)
			}
			if sigs.scope.Peek() != edit.Scope {
				sigs.scope.Set(edit.Scope)
			}
			if edit.Create || edit.Custom {
				if edit.Create {
					ant.Paragraph("创建新的自定义角色（名称/Prompt/Sandbox/成员；schema/owns 可选，默认 none/[]；approval 固定只读 never）；保存只写角色模板文件，不调用 Engine、不改已冻结会话/旧 run，仅影响下一次新建会话；创建后可在角色行继续编辑或删除。", ant.TextSecondary())
				} else {
					ant.Paragraph("只修改名称/Prompt/Sandbox/启用状态、成员与高级字段（schema/owns）；角色 ID 与作用域（scope）不可更改。保存只写角色模板文件，不调用 Engine、不改已冻结会话/旧 run；仅影响下一次新建会话。", ant.TextSecondary())
				}
				renderM3RoleEditorTopActions(v, edit, actions, sigs)
				// 长表单把「添加成员」紧贴首屏主操作条下方：底部角色坞在角色数多时可能换行变高，
				// 成员标题行在 1024×768 可能仍被遮挡；顶部入口不依赖下方滚动位置，始终首屏可点。
				ui.Row().Style(style.Width(style.Fill), style.Align(style.Center)).Children(func() {
					ant.Button("添加成员", ant.OnClick(func() {
						if actions.AddRoleMember != nil {
							actions.AddRoleMember()
						}
					}))
				})
				if sigs.roleID.Peek() != edit.RoleID {
					sigs.roleID.Set(edit.RoleID)
				}
				if sigs.name.Peek() != edit.Name {
					sigs.name.Set(edit.Name)
				}
				if sigs.prompt.Peek() != edit.Prompt {
					sigs.prompt.Set(edit.Prompt)
				}
				if sigs.sandbox.Peek() != edit.Sandbox {
					sigs.sandbox.Set(edit.Sandbox)
				}
				ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
					ant.Paragraph("角色 ID", ant.TextSecondary())
					if edit.Create {
						ant.TextInput(sigs.roleID, ant.Placeholder("小写 ID，如 security"), ant.OnChange(func() {
							if actions.SetRoleDraftField != nil {
								actions.SetRoleDraftField("role", sigs.roleID.Peek())
							}
						}))
					} else {
						ant.Paragraph(edit.RoleID, ant.TextStrong())
					}
					ant.Paragraph("名称", ant.TextSecondary())
					ant.TextInput(sigs.name, ant.Placeholder("角色名称"), ant.OnChange(func() {
						if actions.SetRoleDraftField != nil {
							actions.SetRoleDraftField("name", sigs.name.Peek())
						}
					}))
				})
				ui.Column().Style(style.Gap(2), style.Width(style.Fill)).Children(func() {
					ant.Paragraph("Prompt", ant.TextSecondary())
					// 3 行：紧凑首屏，让顶部添加成员入口与成员区在 1024×768 尽量多露出（添加成员本身固定在顶部）；
					// Prompt 仍可滚动输入与完整保存，不影响已冻结会话/后端语义。
					ant.TextArea(sigs.prompt, ant.TextAreaRows(3), ant.Placeholder("该角色的提示词（必填）"), ant.OnChange(func() {
						if actions.SetRoleDraftField != nil {
							actions.SetRoleDraftField("prompt", sigs.prompt.Peek())
						}
					}))
				})
				ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
					ant.Paragraph("Sandbox", ant.TextSecondary())
					ant.SelectOf(sigs.sandbox, []ant.SelectItem[string]{
						{Label: "只读（read-only）", Value: "read-only"},
						{Label: "可写（workspace-write）", Value: "workspace-write"},
					}, ant.Placeholder("选择 sandbox"), ant.OnChange(func() {
						if actions.SetRoleDraftField != nil {
							actions.SetRoleDraftField("sandbox", sigs.sandbox.Peek())
						}
					}))
				})
				if edit.Custom {
					renderM3RoleEnabledControl(edit, actions, sigs, "可重新启用。")
				}
				renderM3RoleMembers(v, edit, actions, sigs, instItems)
				if edit.Custom || edit.Create {
					renderM3RoleAdvancedFields(edit, actions, sigs)
				}
			} else if edit.BuiltinTemplate {
				ant.Paragraph("只修改名称/Prompt/启用状态与保存范围；角色 ID/Sandbox 固定，成员由“编辑成员”配置。保存只写角色模板文件，不调用 Engine、不改已冻结会话/旧 run；仅影响下一次新建会话。", ant.TextSecondary())
				renderM3RoleEditorTopActions(v, edit, actions, sigs)
				if sigs.roleID.Peek() != edit.RoleID {
					sigs.roleID.Set(edit.RoleID)
				}
				if sigs.name.Peek() != edit.Name {
					sigs.name.Set(edit.Name)
				}
				if sigs.prompt.Peek() != edit.Prompt {
					sigs.prompt.Set(edit.Prompt)
				}
				if sigs.sandbox.Peek() != edit.Sandbox {
					sigs.sandbox.Set(edit.Sandbox)
				}
				ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
					ant.Paragraph("角色 ID", ant.TextSecondary())
					ant.Paragraph(edit.RoleID, ant.TextStrong())
					ant.Paragraph("名称", ant.TextSecondary())
					ant.TextInput(sigs.name, ant.Placeholder("角色名称"), ant.OnChange(func() {
						if actions.SetRoleDraftField != nil {
							actions.SetRoleDraftField("name", sigs.name.Peek())
						}
					}))
				})
				ui.Column().Style(style.Gap(2), style.Width(style.Fill)).Children(func() {
					ant.Paragraph("Prompt", ant.TextSecondary())
					ant.TextArea(sigs.prompt, ant.TextAreaRows(4), ant.Placeholder("该角色的提示词（必填）"), ant.OnChange(func() {
						if actions.SetRoleDraftField != nil {
							actions.SetRoleDraftField("prompt", sigs.prompt.Peek())
						}
					}))
				})
				ui.Row().Style(style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
					ant.Paragraph("Sandbox", ant.TextSecondary())
					ant.Paragraph(m3RoleSandboxLabel(edit.Sandbox)+"（内置角色沙箱由职责固定，不可在此修改）", ant.TextSecondary())
				})
				renderM3RoleBuiltinAdvancedReadOnly(edit)
				renderM3RoleEnabledControl(edit, actions, sigs, "可重新启用或恢复默认。")
			} else {
				ant.Paragraph("只修改成员选择；保存时保留当前生效模板的 prompt/owns/sandbox/schema/approval 等其余字段。现有成员按原始 localId 显示。", ant.TextSecondary())
				renderM3RoleMembers(v, edit, actions, sigs, instItems)
			}
			if edit.BuiltinTemplate {
				ant.Paragraph("成员由“编辑成员”配置；此内置角色模板编辑不修改成员/Sandbox/schema/approval。", ant.TextSecondary())
			}
			ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
				if !m3RoleEditorLongForm(edit) {
					renderM3RoleScopeControl(edit, actions, sigs)
				}
				renderM3RoleCommitButtons(v, edit, actions, sigs)
			})
		})
	})
	// 从角色坞/角色动态/角色行点击打开编辑时，角色行可能在视口外：编辑卡一挂载就把它滚到
	// 滚动区顶部（MyGo 会在下一帧布局后完成），首屏直接落到标题与主操作条，用户不必自己找编辑区。
	// 仅消费一次挂起目标；直接由 controller 打开/草稿重渲染不会触发滚动，避免编辑中反复跳回顶部。
	if pending := sigs.pendingScrollRole; pending != "" {
		sigs.pendingScrollRole = ""
		if pending == edit.RoleID {
			card.ScrollIntoView(ui.ScrollIntoViewOptions{Align: style.Start})
		}
	}
}

// renderM3RoleMembers 渲染成员区：内置成员短表单在标题行提供「添加成员」（长表单的添加入口在顶部主操作条
// 下方，标题行不再重复）；成员区在新建/编辑自定义角色中先于高级字段（schema/owns），行内逐成员编辑
// localId/实例/模型/移除，下方成员行与高级字段可滚动。只消费 controller 既有 AddRoleMember/Remove...
// 草稿回调，不改保存命令或权限语义。
func renderM3RoleMembers(v M3View, edit RoleEditView, actions M3Actions, sigs *m3RoleTeamSignals, instItems []ant.SelectItem[string]) {
	ui.Row().Style(style.Width(style.Fill), style.Gap(8), style.Wrap(true), style.Align(style.Center)).Children(func() {
		ant.Paragraph(fmt.Sprintf("成员（%d）", len(edit.Members)), ant.TextStrong())
		// 标题行只提示多成员与每行可配的实例/模型；留空自动生成 ID 的细节由下方统一说明，避免重复同一句。
		ant.Paragraph("可添加多个成员/实例；每行可选实例与模型", ant.TextSecondary()).Style(style.FontSize(12))
		ui.Row().Style(style.Grow(1)).Children(func() {})
		if !m3RoleEditorLongForm(edit) {
			ant.Button("添加成员", ant.OnClick(func() {
				if actions.AddRoleMember != nil {
					actions.AddRoleMember()
				}
			}))
		}
	})
	if len(edit.Members) == 0 {
		ant.Paragraph("当前没有成员行：至少需要 1 个成员，空列表保存会被后端拒绝并保留草稿。", ant.TextWarning())
	}
	ant.Paragraph("成员 ID 可留空，保存时会自动生成（如 member1）；也可按需改成易读的短 ID。", ant.TextSecondary()).Style(style.FontSize(12))
	sigs.retain(len(edit.Members))
	for i, m := range edit.Members {
		idx := i
		member := m
		row := sigs.rows[i]
		if row.localID.Peek() != member.LocalID {
			row.localID.Set(member.LocalID)
		}
		if row.agent.Peek() != member.AgentID {
			row.agent.Set(member.AgentID)
		}
		if row.model.Peek() != member.Model {
			row.model.Set(member.Model)
		}
		modelItems := m3RoleModelOptions(v.DiscoveryInstances, member.AgentID, member.Model)
		// 逐行保留成员当前实例（即使已不可用/未登记），并显示真实状态；可用实例列表/顺序不变。
		baseRowInstItems := m3RoleMemberInstanceOptions(v.DiscoveryInstances, member.AgentID)
		rowInstItems := baseRowInstItems
		rowModelItems := modelItems
		localPlaceholder := "字母数字_-，最长 32"
		if edit.Create || edit.Custom {
			// 新建/编辑自定义角色表单允许新增多行；给每行选项加成员序号，既便于区分当前行，也让测试/无障碍标签唯一。
			localPlaceholder = fmt.Sprintf("成员%d localId（字母数字_-，最长 32）", idx+1)
			rowInstItems = make([]ant.SelectItem[string], len(baseRowInstItems))
			for j, it := range baseRowInstItems {
				it.Label = fmt.Sprintf("成员%d · %s", idx+1, it.Label)
				rowInstItems[j] = it
			}
			rowModelItems = make([]ant.SelectItem[string], len(modelItems))
			for j, it := range modelItems {
				it.Label = fmt.Sprintf("成员%d · %s", idx+1, it.Label)
				rowModelItems[j] = it
			}
		}
		ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
			ant.Paragraph(fmt.Sprintf("#%d localId", idx+1), ant.TextSecondary())
			ant.TextInput(row.localID, ant.Placeholder(localPlaceholder), ant.OnChange(func() {
				if actions.SetRoleMemberField != nil {
					actions.SetRoleMemberField(idx, "localId", row.localID.Peek())
				}
			}))
			ant.Paragraph("实例", ant.TextSecondary())
			if len(instItems) == 0 {
				ant.Paragraph("无可用实例", ant.TextWarning())
			} else {
				ant.SelectOf(row.agent, rowInstItems, ant.Placeholder("选择可用实例"), ant.OnChange(func() {
					if actions.SetRoleMemberField != nil {
						actions.SetRoleMemberField(idx, "agent", row.agent.Peek())
					}
				}))
			}
			ant.Paragraph("模型", ant.TextSecondary())
			ant.SelectOf(row.model, rowModelItems, ant.Placeholder("跟随实例默认"), ant.OnChange(func() {
				if actions.SetRoleMemberField != nil {
					actions.SetRoleMemberField(idx, "model", row.model.Peek())
				}
			}))
			ant.Button("移除", ant.Size(ant.Small), ant.Danger(), ant.Disabled((edit.Create || edit.Custom) && len(edit.Members) <= 1), ant.OnClick(func() {
				if actions.RemoveRoleMember != nil {
					actions.RemoveRoleMember(idx)
				}
			}))
		})
		if issue := m3RoleMemberInstanceIssue(v.DiscoveryInstances, member.AgentID); issue != "" {
			label := fmt.Sprintf("#%d", idx+1)
			if local := strings.TrimSpace(member.LocalID); local != "" {
				label += " " + local
			}
			ant.Paragraph(fmt.Sprintf("%s：当前实例 %s %s；保存前请改选可用实例。", label, member.AgentID, issue), ant.TextWarning()).Style(style.FontSize(12))
		}
	}
	if len(instItems) == 0 {
		ant.Paragraph(m3RoleUnavailableInstancesText(v.DiscoveryInstances), ant.TextWarning())
	}
}
