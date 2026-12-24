package engine

import (
	"path/filepath"
	"strings"

	"coagents/internal/agent"
)

// NewScopeAdmitGate 把 ScopeManager.Admit 适配为驱动侧 agent.AdmitGate 窄接口。
// 依赖方向：engine 实现 agent 包定义的接口，internal/agent 及 acp/dsh 子包不反向依赖 engine。
// 驱动在每次真实执行 tool/RPC/进程/模型回合前调用；拒绝时驱动绝不执行该动作并如实上报。
//
// 域表示换算：ACP 宿主的 DescribeHostActionIn 输出使用「绝对规范路径」键；
// engine 预留（scopeIntentForStep/defaultActionPlan）使用「仓库相对路径 + 规范仓库身份」键。
// 适配器把 cwd 之内的绝对路径键换算为仓库相对键，使工具级写键能精确对照步骤预留边界；
// cwd 之外的绝对键保留原样参与保守比对（宿主侧 resolveAllowedPath 已保证写入根内）。
func NewScopeAdmitGate(m *ScopeManager) agent.AdmitGate {
	return agent.AdmitGateFunc(func(req agent.GateRequest) agent.GateDecision {
		plan := req.Plan
		sreq := ScopeRequest{
			Plan:  plan,
			Read:  gateDomainSetToEngine(plan.ReadKeys, req.Cwd, req.RepoIdentity),
			Write: gateDomainSetToEngine(plan.WriteKeys, req.Cwd, req.RepoIdentity),
			// 与 scopeIntentForStep 的 Reserve Revision=1 保持同一声明 revision 源。
			ScopeRevision: DefaultToolProfile(plan.EntryProfile).Revision,
			Member:        req.Member,
			RunID:         req.RunID,
			SessionID:     req.SessionID,
			IntentID:      req.IntentID,
			Kind:          req.Kind,
			ToolName:      firstNonEmpty(req.Tool, plan.Tool),
			Frozen:        ScopePermission{Sandbox: req.Frozen.Sandbox, ReadOnly: req.Frozen.ReadOnly},
			RepoIdentity:  req.RepoIdentity,
		}
		dec := m.Admit(sreq)
		return agent.GateDecision{
			Allowed:   dec.Allowed,
			Status:    dec.Status,
			Reasons:   dec.Reasons,
			Conflicts: dec.Conflicts,
			Evidence:  dec.Evidence,
		}
	})
}

// gateDomainSetToEngine 换算一个声明域集合；Unknown（Complete=false）原样保留拒绝语义。
func gateDomainSetToEngine(set agent.DomainSet, cwd, repoIdentity string) agent.DomainSet {
	if !set.Complete {
		return agent.DomainSet{
			Complete:       false,
			UnknownCause:   set.UnknownCause,
			EvidenceRef:    set.EvidenceRef,
			DeclarationRef: set.DeclarationRef,
		}
	}
	out := agent.DomainSet{Complete: true, EvidenceRef: set.EvidenceRef, DeclarationRef: set.DeclarationRef}
	for _, k := range set.Keys {
		out.Keys = append(out.Keys, gateKeyToEngine(k, cwd, repoIdentity))
	}
	return out
}

// gateKeyToEngine 把宿主绝对路径键换算为 engine 规范的仓库相对键。
func gateKeyToEngine(k agent.DomainKey, cwd, repoIdentity string) agent.DomainKey {
	if k.Kind != "path" {
		return k
	}
	res := k.Resource
	if res != "" && (filepath.IsAbs(res) || filepath.VolumeName(res) != "") {
		if cwd != "" {
			if rel, err := filepath.Rel(cwd, res); err == nil && !filepath.IsAbs(rel) &&
				rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return agent.DomainKey{Kind: "path", Identity: repoIdentity, Resource: filepath.ToSlash(filepath.Clean(rel))}
			}
		}
		// cwd 之外的绝对路径：保留原键参与保守比对（Admit 按完整键判定冲突）。
		return agent.DomainKey{Kind: "path", Identity: k.Identity, Resource: res}
	}
	if k.Identity == "" && repoIdentity != "" {
		return agent.DomainKey{Kind: "path", Identity: repoIdentity, Resource: NormalizeScopePath(res)}
	}
	return agent.DomainKey{Kind: "path", Identity: k.Identity, Resource: NormalizeScopePath(res)}
}
