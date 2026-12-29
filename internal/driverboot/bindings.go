package driverboot

import (
	"errors"
	"fmt"
	"strings"

	"coagents/internal/agent"
	"coagents/internal/agent/discovery"
	"coagents/internal/agent/dsh"
	"coagents/internal/roles"
)

// ResolveBindings 把冻结角色与草稿绑定解析为可运行的会话绑定（不修改输入切片）。
//
// 确定性规则：
//  1. 默认成员的实例选择按 role.AgentID → binding.AgentID → binding.ModelChoice.InstanceID →
//     defaultHint 取第一个非空 selector；全空时取 instances 中首个 available（与 LocalEngine 一致）。
//  2. selector 先按实例 ID 精确匹配，否则按驱动种类匹配；同一种类匹配多个实例时拒绝猜测。
//  3. 非默认成员同一优先级，但不使用 defaultHint；全空时继承默认成员已解析的实例。
//  4. 每个成员都要通过状态、校准证书/入口匹配、ACP argv、PermissionModes/Caps.Sandbox、
//     Approval 与模型能力校验；显式 selector 失效不静默退回默认入口。
//  5. 最后用 roles.ValidateEntryBinding 复核角色/成员结构、默认角色、实例策略与 binding 归一化。
func (b *Boot) ResolveBindings(frozen []agent.FrozenRole, bindings []agent.SessionBinding, defaultRole string, defaultMember agent.MemberID, defaultHint string, instances []discovery.Instance) ([]agent.SessionBinding, error) {
	enabled := make(map[agent.MemberID]agent.FrozenRole, len(frozen))
	for _, f := range frozen {
		if !f.Disabled {
			enabled[f.Member] = f
		}
	}
	defaultFrozen, ok := enabled[defaultMember]
	if defaultMember == "" || !ok || defaultFrozen.RoleID != defaultRole {
		return nil, fmt.Errorf("driverboot: 默认成员 %q 不属于启用的默认角色 %q，无法解析默认实例（不猜其他成员或入口）", defaultMember, defaultRole)
	}

	defaultIdx := -1
	for i := range bindings {
		if bindings[i].Member == defaultMember {
			defaultIdx = i
			break
		}
	}
	var defaultInst discovery.Instance
	defaultInstKnown := false
	if defaultIdx >= 0 {
		selector := firstNonEmpty(defaultFrozen.AgentID, bindings[defaultIdx].AgentID, bindings[defaultIdx].ModelChoice.InstanceID, defaultHint)
		inst, err := b.selectInstance(selector, defaultMember, instances)
		if err != nil {
			return nil, err
		}
		defaultInst, defaultInstKnown = inst, true
	}

	resolved := make([]agent.SessionBinding, 0, len(bindings))
	for _, in := range bindings {
		f, ok := enabled[in.Member]
		if !ok {
			// 未知/停用成员的绑定保持原样，让 roles.ValidateEntryBinding 以既有策略明确拒绝。
			resolved = append(resolved, in)
			continue
		}
		var inst discovery.Instance
		if in.Member == defaultMember {
			inst = defaultInst
		} else {
			selector := firstNonEmpty(f.AgentID, in.AgentID, in.ModelChoice.InstanceID)
			if selector != "" {
				got, err := b.selectInstance(selector, in.Member, instances)
				if err != nil {
					return nil, err
				}
				inst = got
			} else {
				if !defaultInstKnown {
					return nil, fmt.Errorf("driverboot: 成员 %s 未显式指定实例，且默认成员 %s 缺少会话绑定，无法继承默认实例", in.Member, defaultMember)
				}
				inst = defaultInst
			}
		}
		out, err := b.checkBinding(f, in, inst, instances)
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, out)
	}
	if err := validateResolved(frozen, resolved, defaultRole, instances); err != nil {
		return nil, err
	}
	return resolved, nil
}

// ValidateBindings 只复核已冻结会话的 binding（不重新解析 selector/不自动换入口）：
// 按 binding.AgentID 找到实例，按第 5 步同等规则复核状态、证书/入口、ACP argv、沙箱/审批/模型，
// 再用 roles.ValidateEntryBinding 复核角色/默认角色/漏绑定等结构；任何失效都列出成员与原因。
//
// 已知不处理：instances 是启动时的 discovery 快照、证书是 Boot 构造时读入内存；运行期间外部刷新
// agents.json、删/换证书文件或入口版本变化不会即时感知（也不自动换入口）；P3 不声称实时复核。
func (b *Boot) ValidateBindings(frozen []agent.FrozenRole, bindings []agent.SessionBinding, defaultRole string, instances []discovery.Instance) error {
	enabled := make(map[agent.MemberID]agent.FrozenRole, len(frozen))
	for _, f := range frozen {
		if !f.Disabled {
			enabled[f.Member] = f
		}
	}
	byID := make(map[string]discovery.Instance, len(instances))
	for _, inst := range instances {
		byID[inst.ID] = inst
	}
	for _, in := range bindings {
		f, ok := enabled[in.Member]
		if !ok {
			// 未知/停用成员由下面的 roles.ValidateEntryBinding 给出既有明确错误。
			continue
		}
		if in.AgentID == "" {
			return fmt.Errorf("driverboot: 成员 %s 的冻结绑定缺少 AgentID，拒绝重新解析 selector", in.Member)
		}
		inst, ok := byID[in.AgentID]
		if !ok {
			return fmt.Errorf("driverboot: 成员 %s 绑定的实例 %s 已不在登记列表中，拒绝运行/换入口", in.Member, in.AgentID)
		}
		if in.Driver != "" && in.Driver != inst.DriverID {
			return fmt.Errorf("driverboot: 成员 %s 绑定的驱动种类 %q 与实例 %s 当前 DriverID %q 不一致，拒绝运行/换入口", in.Member, in.Driver, in.AgentID, inst.DriverID)
		}
		// 已解析的冻结 binding 必须自洽：ModelChoice.InstanceID 归一为同一实例，不能指向别的入口。
		if in.ModelChoice.InstanceID != "" && in.ModelChoice.InstanceID != inst.ID {
			return fmt.Errorf("driverboot: 成员 %s 的 ModelChoice.InstanceID %q 与冻结实例 %s 不一致，拒绝运行/换入口", in.Member, in.ModelChoice.InstanceID, inst.ID)
		}
		if _, err := b.checkBinding(f, in, inst, instances); err != nil {
			return err
		}
	}
	if err := validateResolved(frozen, bindings, defaultRole, instances); err != nil {
		return err
	}
	return nil
}

// selectInstance 按 selector 选实例：空 selector 取首个 available；非空先精确匹配实例 ID，
// 再按驱动种类匹配；匹配到多个一律拒绝，不猜具体入口。状态/证书等由 checkBinding 复核。
func (b *Boot) selectInstance(selector string, member agent.MemberID, instances []discovery.Instance) (discovery.Instance, error) {
	if selector == "" {
		for _, inst := range instances {
			if inst.Status == agent.AgentAvailable {
				return inst, nil
			}
		}
		return discovery.Instance{}, fmt.Errorf("driverboot: 成员 %s 未指定实例且当前没有 available 的驱动实例；实例明细: %s；请先完成真实校准/安装或显式指定可用实例", member, describeInstances(instances))
	}
	var byID []discovery.Instance
	for _, inst := range instances {
		if inst.ID == selector {
			byID = append(byID, inst)
		}
	}
	switch len(byID) {
	case 1:
		return byID[0], nil
	case 0:
	default:
		return discovery.Instance{}, fmt.Errorf("driverboot: 成员 %s 的实例 selector %q 匹配到多个同 ID 实例（%s），拒绝猜测", member, selector, instanceIDs(byID))
	}
	var byKind []discovery.Instance
	for _, inst := range instances {
		if inst.DriverID == selector {
			byKind = append(byKind, inst)
		}
	}
	switch len(byKind) {
	case 0:
		return discovery.Instance{}, fmt.Errorf("driverboot: 成员 %s 的实例 selector %q 未匹配任何实例 ID 或驱动种类（已登记 %d 个实例），拒绝运行且不回退其他入口", member, selector, len(instances))
	case 1:
		return byKind[0], nil
	default:
		return discovery.Instance{}, fmt.Errorf("driverboot: 成员 %s 的实例 selector %q 匹配到多个驱动实例（%s），拒绝猜测具体入口", member, selector, instanceIDs(byKind))
	}
}

// checkBinding 对已选定实例执行第 5 步同等校验并写出归一化 binding。
func (b *Boot) checkBinding(f agent.FrozenRole, in agent.SessionBinding, inst discovery.Instance, instances []discovery.Instance) (agent.SessionBinding, error) {
	member := in.Member
	if inst.Status != agent.AgentAvailable {
		return agent.SessionBinding{}, fmt.Errorf("driverboot: 成员 %s 绑定的实例 %s（%s）当前状态为 %s（%s），拒绝运行（不自动换厂商/驱动）", member, inst.ID, inst.Label, inst.Status, inst.StatusReason)
	}
	switch {
	case inst.DriverID == dsh.Name:
		if b.CertFor(dsh.Name, inst.Path) == nil {
			return agent.SessionBinding{}, fmt.Errorf("driverboot: 成员 %s 绑定的实例 %s（%s）缺少与该入口匹配的有效校准证书（entry=%s；需 CertifiedAvailable 且 EntryArgv[0] 一致），拒绝运行", member, inst.ID, inst.Label, inst.Path)
		}
	case strings.HasPrefix(inst.DriverID, "acp-"):
		argv, source := b.ACPCommandForInstance(inst, instances)
		if len(argv) == 0 {
			return agent.SessionBinding{}, fmt.Errorf("driverboot: 成员 %s 绑定的实例 %s（%s）未配置 ACP 桥接启动命令（driver=%s，source=%s；检查 COAGENTS_ACP_COMMAND/instance.Bridge/受管 active/PATH），拒绝运行", member, inst.ID, inst.Label, inst.DriverID, source)
		}
		if b.CertFor(inst.DriverID, argv[0]) == nil {
			return agent.SessionBinding{}, fmt.Errorf("driverboot: 成员 %s 绑定的实例 %s（%s）缺少与 ACP 入口匹配的有效校准证书（driver=%s，entry=%s，source=%s），拒绝运行", member, inst.ID, inst.Label, inst.DriverID, argv[0], source)
		}
	default:
		return agent.SessionBinding{}, fmt.Errorf("driverboot: 成员 %s 绑定的实例 %s（%s）的驱动种类 %q 不受支持，拒绝运行", member, inst.ID, inst.Label, inst.DriverID)
	}
	// 驱动实际执行任何非空沙箱策略时都要求 Caps.Sandbox（dsh/run.go 与 acp/agent.go 一致门控），
	// dsh 还要求显式 PermissionModes preset 映射；这里与驱动同口径，不把 "unrestricted" 当无约束豁免。
	if f.Sandbox != "" {
		if !inst.Caps.Sandbox {
			return agent.SessionBinding{}, fmt.Errorf("driverboot: 成员 %s 的角色沙箱策略 %q 无法满足：实例 %s（%s）未确认 Caps.Sandbox，拒绝运行", member, f.Sandbox, inst.ID, inst.Label)
		}
		if inst.DriverID == dsh.Name && b.PermissionModes()[string(f.Sandbox)] == "" {
			return agent.SessionBinding{}, fmt.Errorf("driverboot: 成员 %s 的角色沙箱策略 %q 没有显式 PermissionModes preset 映射（dsh 实例 %s），拒绝猜测 preset", member, f.Sandbox, inst.ID)
		}
	}
	if f.Approval == "ask" {
		return agent.SessionBinding{}, fmt.Errorf("driverboot: 成员 %s 的角色 approval=ask，但实例 %s（%s）未启用交互审批通道（P3 未开放 RequestApproval），拒绝运行", member, inst.ID, inst.Label)
	}
	mc, err := normalizeModelChoice(f, in.ModelChoice, inst)
	if err != nil {
		return agent.SessionBinding{}, fmt.Errorf("driverboot: 成员 %s: %w", member, err)
	}
	out := in
	out.AgentID = inst.ID
	out.Driver = inst.DriverID
	out.ModelChoice = mc
	out.ModelObserved.EntryVersion = inst.Version
	return out, nil
}

// normalizeModelChoice 归一模型选择：binding.Mode=="pick"（或 role.Model 为 pick 且 Selected 非空）
// 按 pick 处理并要求实例 ModelOverride 与模型目录；否则按 follow 保留空 Selected；绝不把 pick 改 follow。
func normalizeModelChoice(f agent.FrozenRole, in agent.ModelChoice, inst discovery.Instance) (agent.ModelChoice, error) {
	mode := "follow"
	selected := ""
	switch {
	case in.Mode == "pick":
		mode = "pick"
		selected = in.Selected
	case f.Model.Mode == "pick" && f.Model.Selected != "":
		mode = "pick"
		selected = f.Model.Selected
	}
	if mode == "pick" {
		if selected == "" {
			return agent.ModelChoice{}, errors.New("ModelChoice.Mode=pick 但模型 ID 为空（应使用 follow 跟随默认）")
		}
		if !inst.Caps.ModelOverride {
			return agent.ModelChoice{}, fmt.Errorf("显式模型 %q 不被实例 %s（%s）的 Caps.ModelOverride 支持，拒绝悄悄改 follow", selected, inst.ID, inst.Label)
		}
		if len(inst.Models) > 0 {
			found := false
			for _, m := range inst.Models {
				if m.ID == selected {
					found = true
					break
				}
			}
			if !found {
				return agent.ModelChoice{}, fmt.Errorf("显式模型 %q 不在实例 %s（%s）已探测模型列表中，拒绝悄悄回退默认", selected, inst.ID, inst.Label)
			}
		}
	}
	return agent.ModelChoice{Mode: mode, InstanceID: inst.ID, Selected: selected}, nil
}

func validateResolved(frozen []agent.FrozenRole, bindings []agent.SessionBinding, defaultRole string, instances []discovery.Instance) error {
	if err := roles.ValidateEntryBinding(frozen, bindings, defaultRole, rolesInstances(instances)); err != nil {
		return fmt.Errorf("driverboot: 会话绑定校验失败: %w", err)
	}
	return nil
}

func rolesInstances(instances []discovery.Instance) map[string]roles.Instance {
	out := make(map[string]roles.Instance, len(instances))
	for _, inst := range instances {
		out[inst.ID] = roles.Instance{
			ID:     inst.ID,
			Status: inst.Status,
			Caps:   inst.Caps,
			Models: append([]agent.ModelInfo(nil), inst.Models...),
		}
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func instanceIDs(instances []discovery.Instance) string {
	ids := make([]string, 0, len(instances))
	for _, inst := range instances {
		ids = append(ids, inst.ID)
	}
	return strings.Join(ids, ", ")
}

func describeInstances(instances []discovery.Instance) string {
	if len(instances) == 0 {
		return "（无登记实例）"
	}
	parts := make([]string, 0, len(instances))
	for _, inst := range instances {
		label := inst.Label
		if label == "" {
			label = inst.ID
		}
		parts = append(parts, fmt.Sprintf("%s=%s(%s)", label, inst.Status, inst.StatusReason))
	}
	return strings.Join(parts, "; ")
}
