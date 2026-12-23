package discovery

import (
	"fmt"
	"strings"

	"coagents/internal/agent"
)

// ResolveNewSessionDefault 解析新建会话默认展示项。
// 入口明确报告的默认优先；无明确默认时取列表第一项非空模型，并在备注说明这是选择偏好而非 CLI 确认的默认。
// follow 原态本身不会被改写为 Selected；pick 在模型不可用时返回空并给出禁用说明，不偷偷换成别的模型。
func ResolveNewSessionDefault(choice agent.ModelChoice, catalog []agent.ModelInfo, caps agent.Caps) (string, string) {
	if choice.Mode == "pick" && strings.TrimSpace(choice.Selected) != "" {
		if !caps.ModelOverride {
			return "", "入口不支持按轮覆盖模型，显式选择无法发送，禁用替换不隐式回退"
		}
		return choice.Selected, "用户显式选择的模型（启动前仍须核对模型目录有效性）"
	}
	for _, m := range catalog {
		if m.IsDefault && m.ID != "" {
			return m.ID, "入口明确报告的默认模型"
		}
	}
	for _, m := range catalog {
		if m.ID != "" {
			return m.ID, "入口未报告明确默认，按规则取候选列表第一项（仅新建选择偏好，非 CLI 确认默认）"
		}
	}
	return "", "跟随入口自身配置的默认模型（未提供非空候选列表）"
}

// UpdateModels 在成功探测到某实例的模型目录后更新其缓存（nil 或空目录表示探测失败/无目录）。
// 更新失败只返回错误通过返回值为 void 的包装不便上报，故同时提供错误日志记录到实例 StatusReason 而不吞掉状态变化。
func (s *Scanner) UpdateModels(instanceID string, catalog []agent.ModelInfo, caps agent.Caps) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modelCaps[instanceID] = caps
	if len(catalog) == 0 {
		delete(s.modelCatalog, instanceID)
	} else {
		s.modelCatalog[instanceID] = append([]agent.ModelInfo(nil), catalog...)
	}
	for i := range s.lastInstances {
		if s.lastInstances[i].ID == instanceID {
			if len(catalog) > 0 {
				s.lastInstances[i].Models = append([]agent.ModelInfo(nil), catalog...)
			}
			s.lastInstances[i].Caps = caps
		}
	}
	if cf, err := s.loadCacheLocked(); err == nil {
		for i := range cf.Instances {
			if cf.Instances[i].ID == instanceID {
				if len(catalog) > 0 {
					cf.Instances[i].Models = append([]agent.ModelInfo(nil), catalog...)
				}
				cf.Instances[i].Caps = caps
			}
		}
		if err := s.writeCacheAtomic(cf); err != nil {
			for i := range s.lastInstances {
				if s.lastInstances[i].ID == instanceID {
					s.lastInstances[i].StatusReason = "模型目录缓存写入失败: " + redactDiagnostic(err.Error())
				}
			}
		}
	}
}

// ModelChoiceFor 返回某实例当前的模型选择原态及其可用性状态（不修改原态）。
func (s *Scanner) ModelChoiceFor(instanceID string, catalog []agent.ModelInfo, caps agent.Caps) (agent.ModelChoice, ModelChoiceState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modelCaps[instanceID] = caps
	catalogKnown := false
	if catalog != nil {
		s.modelCatalog[instanceID] = append([]agent.ModelInfo(nil), catalog...)
	}
	if len(s.modelCatalog[instanceID]) > 0 {
		catalogKnown = true
	} else if catalog == nil {
		// 缓存里如果有已验证过的模型目录也可用；否则视为未知。
		for _, inst := range s.lastInstances {
			if inst.ID == instanceID && len(inst.Models) > 0 {
				s.modelCatalog[instanceID] = append([]agent.ModelInfo(nil), inst.Models...)
				catalogKnown = true
			}
		}
		if !catalogKnown {
			if cf, err := s.loadCacheLocked(); err == nil {
				for _, inst := range cf.Instances {
					if inst.ID == instanceID && len(inst.Models) > 0 {
						s.modelCatalog[instanceID] = append([]agent.ModelInfo(nil), inst.Models...)
						catalogKnown = true
					}
				}
			}
		}
	}
	choice := agent.ModelChoice{Mode: "follow", InstanceID: instanceID, Selected: ""}
	if saved, ok := s.modelChoices[instanceID]; ok && saved.Choice.InstanceID != "" {
		choice = saved.Choice
		choice.InstanceID = instanceID
		if choice.Mode == "" {
			choice.Mode = "follow"
		}
	}
	st := s.modelStateLocked(choice, caps, catalogKnown)
	return choice, st
}

func (s *Scanner) modelStateLocked(choice agent.ModelChoice, caps agent.Caps, catalogKnown bool) ModelChoiceState {
	st := ModelChoiceState{Choice: choice}
	// 模型目录未知/探测失败：默认 follow 原态仍保留，但禁用非默认模型替换（Disabled 字段即「禁用模型替换」）。
	if !catalogKnown {
		st.Disabled = true
		st.Reason = "模型目录未知或探测失败，仅保留默认跟随项，禁用非默认模型替换"
		return st
	}
	if choice.Mode == "follow" || choice.Selected == "" {
		return st
	}
	if !caps.ModelOverride {
		st.Disabled = true
		st.Reason = "入口未提供模型覆盖能力（Caps.ModelOverride=false），禁用非默认模型选择"
		return st
	}
	cat := s.modelCatalog[choice.InstanceID]
	if len(cat) == 0 {
		st.Disabled = true
		st.Reason = "模型目录未知或探测失败，禁用替换，保留显式原值不隐式回退"
		return st
	}
	found := false
	for _, m := range cat {
		if m.ID == choice.Selected {
			found = true
			break
		}
	}
	if !found {
		st.Disabled = true
		st.Reason = fmt.Sprintf("已选模型 %q 不在当前入口模型目录中，保持原记录待用户处理，不隐式回退", choice.Selected)
	}
	return st
}

// SelectModel 记录用户在实例上的显式模型选择或 follow 原态，并持久化到用户偏好。
func (s *Scanner) SelectModel(instanceID string, choice agent.ModelChoice) (ModelChoiceState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	choice.InstanceID = instanceID
	if choice.Mode == "" {
		if choice.Selected != "" {
			choice.Mode = "pick"
		} else {
			choice.Mode = "follow"
		}
	}
	caps := s.modelCaps[instanceID]
	catalog, catalogKnown := s.modelCatalog[instanceID]
	if choice.Mode == "pick" && strings.TrimSpace(choice.Selected) != "" {
		if catalogKnown && !caps.ModelOverride {
			return ModelChoiceState{Choice: choice, Disabled: true, Reason: "该入口不支持模型覆盖"}, fmt.Errorf("instance %s does not support model override", instanceID)
		}
		if !catalogKnown || len(catalog) == 0 {
			return ModelChoiceState{Choice: choice, Disabled: true, Reason: "模型目录未知或探测失败，禁用替换，不隐式选择清单外模型"}, fmt.Errorf("model catalog for instance %s is unknown", instanceID)
		}
		found := false
		for _, m := range catalog {
			if m.ID == choice.Selected {
				found = true
				break
			}
		}
		if !found {
			return ModelChoiceState{Choice: choice, Disabled: true, Reason: "所选模型 ID 不在入口提供的模型目录中"}, fmt.Errorf("model %q is not in the verified catalog for %s", choice.Selected, instanceID)
		}
	} else {
		choice.Mode = "follow"
		choice.Selected = ""
	}
	st := s.modelStateLocked(choice, caps, catalogKnown)
	// persistModelChoiceLocked 内部在写盘成功后才更新 s.modelChoices，保证失败时内存与磁盘一致。
	if err := s.persistModelChoiceLocked(instanceID, st); err != nil {
		return st, err
	}
	return st, nil
}
