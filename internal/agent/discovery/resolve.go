package discovery

import (
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"coagents/internal/agent"
)

var (
	bearerPattern = regexp.MustCompile(`(?i)((?:authorization|proxy-authorization)\s*[:=]\s*)(?:bearer|basic|digest)\s+[^\s,;]+`)
	secretKV      = regexp.MustCompile(`(?i)(cookie|set-cookie|x-auth-token|x-access-token|api[_-]?key|access[_-]?token|refresh[_-]?token|session[_-]?token|auth[_-]?token|token|secret|password)\s*[:=]\s*"?[^\s,;"]+"?`)
)

func redactDiagnostic(s string) string {
	s = bearerPattern.ReplaceAllString(s, "${1}<redacted>")
	return secretKV.ReplaceAllString(s, "${1}=<redacted>")
}

func isNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, exec.ErrNotFound)
}

// classifyProbe 按 §5.1.3 互斥状态词汇分类。
// certs 为该 driverID 的真实校准证书验证结果（nil 或 false 表示尚无通过任务 2 的真实组合证书）。
func classifyProbe(p agent.ProbeResult, probeErr error, timedOut bool, driverID string, certVerified bool, prev *Instance, at time.Time) Instance {
	inst := Instance{
		UpdatedAt:    at,
		Vendor:       vendorFromDriver(driverID),
		DriverID:     driverID,
		StatusReason: redactDiagnostic(p.Err),
		Err:          redactDiagnostic(p.Err),
		Version:      p.Version,
		Path:         p.Path,
		Caps:         p.Caps,
		Models:       append([]agent.ModelInfo(nil), p.Models...),
	}
	if prev != nil {
		inst.LastSeenOK = prev.LastSeenOK
		if prev.Version != "" {
			inst.LastSeenOK = &CachedKnown{Version: prev.Version, Path: prev.Path, At: prev.UpdatedAt}
		}
	}

	if timedOut {
		inst.Status = agent.AgentBroken
		inst.StatusReason = "探测超时（本次数据不完整，不证明 CLI 或工具已停止）"
		inst.FixAction = "rescan"
		preserveLastKnown(&inst, prev)
		return inst
	}
	if probeErr != nil {
		if isNotFoundErr(probeErr) {
			inst.Status = agent.AgentUninstalled
			inst.StatusReason = "明确未找到指定入口文件（重扫确认）"
			preserveLastKnown(&inst, prev)
			return inst
		}
		// 权限/瞬态错误不标成 uninstalled 冒充已卸载，原因写入 Err 并保留已知安装版本事实。
		inst.Status = agent.AgentBroken
		inst.StatusReason = redactDiagnostic(probeErr.Error())
		inst.Err = redactDiagnostic(probeErr.Error())
		inst.FixAction = "rescan"
		preserveLastKnown(&inst, prev)
		return inst
	}
	// 未找到：仅在明确卸载声明或正常退出重扫确实没找到时更新 uninstalled，否则保守按权限/探测不完整保留上次。
	if !p.Found || p.Status == agent.AgentUninstalled {
		lowerErr := strings.ToLower(p.Err)
		isPermissionErr := strings.Contains(lowerErr, "permission") || strings.Contains(lowerErr, "access is denied") || strings.Contains(lowerErr, "eacces") || strings.Contains(p.Err, "拒绝访问") || strings.Contains(p.Err, "权限")
		if isPermissionErr {
			inst.Status = agent.AgentBroken
			inst.StatusReason = redactDiagnostic(p.Err)
			inst.FixAction = "rescan"
			preserveLastKnown(&inst, prev)
			return inst
		}
		inst.Status = agent.AgentUninstalled
		inst.StatusReason = "重扫未找到既有实例"
		preserveLastKnown(&inst, prev)
		return inst
	}
	if inst.Path == "" {
		inst.Path = prevPath(prev)
	}
	if inst.Version == "" {
		inst.Version = prevVersion(prev)
	}

	// 分类必需入口的缺失项：区分 CLI、ACP 桥接与运行环境。
	missingBridge := false
	missingOther := false
	incompatibleHard := false
	hasRequired := false
	for _, e := range p.Entries {
		if !e.Required {
			continue
		}
		hasRequired = true
		if len(e.Missing) > 0 {
			inst.Missing = append(inst.Missing, e.Missing...)
			for _, m := range e.Missing {
				if strings.Contains(strings.ToLower(m), "bridge") || strings.Contains(strings.ToLower(m), "acp") || e.Kind == "acp" {
					missingBridge = true
				} else {
					missingOther = true
				}
			}
		} else if !e.Compatible && (e.Version != "" || e.Kind == "acp") {
			incompatibleHard = true
		}
	}
	if incompatibleHard || p.Status == agent.AgentBroken {
		inst.Status = agent.AgentBroken
		if inst.StatusReason == "" {
			inst.StatusReason = "必需入口或版本组合不兼容"
		}
		inst.FixAction = "rescan"
		return inst
	}

	// 原生 DSH 不需要 ACP 桥接；只有非 native 驱动且确认缺桥接时才指向 ACP 桥接安装。
	needsBridge := driverID != "dsh-native" && (missingBridge || (!p.RuntimeOK && p.Status == agent.AgentPendingDriver && inst.Err == "missing acp bridge"))
	if needsBridge || (!p.RuntimeOK && missingOther) || (hasRequired && !allRequiredCompatible(p.Entries) && missingBridge) {
		inst.Status = agent.AgentPendingDriver
		if missingBridge || driverID != "dsh-native" {
			inst.Bridge = "acp-bridge"
			inst.FixAction = "install-bridge"
		} else {
			inst.FixAction = "manual-path"
		}
		if inst.StatusReason == "" {
			inst.StatusReason = "CLI 已找到，缺少可运行桥接或运行依赖（" + strings.Join(inst.Missing, ", ") + "）"
		}
		return inst
	}

	// 只读发现/入口可用不等于模型可用；available 仅在握手+运行时成功且该驱动组合持有通过任务 2 的真实校准证书时成立。
	if p.HandshakeOK && p.RuntimeOK && certVerified && (p.Status == agent.AgentAvailable || p.Status == "") {
		inst.Status = agent.AgentAvailable
		inst.StatusReason = "驱动握手、运行时与校准证书均已确认"
		return inst
	}
	inst.Status = agent.AgentPendingDriver
	inst.FixAction = "rescan"
	if inst.StatusReason == "" {
		inst.StatusReason = "已安装、待运行确认（驱动未通过真实模型校准证书验证或未做本次握手）"
	}
	return inst
}

func vendorFromDriver(driverID string) string {
	switch driverID {
	case "dsh-native":
		return "dsh"
	case "acp-claude":
		return "claude"
	case "acp-codex":
		return "codex"
	case "acp-reasonix":
		return "reasonix"
	}
	return driverID
}

func allRequiredCompatible(entries []agent.EntryInfo) bool {
	found := false
	for _, e := range entries {
		if e.Required {
			found = true
			if !e.Compatible {
				return false
			}
		}
	}
	return found
}

func preserveLastKnown(inst *Instance, prev *Instance) {
	if prev == nil {
		return
	}
	if inst.Path == "" {
		inst.Path = prev.Path
	}
	if inst.Version == "" {
		inst.Version = prev.Version
	}
	if len(inst.Models) == 0 {
		inst.Models = append([]agent.ModelInfo(nil), prev.Models...)
	}
	if prev.LastSeenOK != nil {
		inst.LastSeenOK = prev.LastSeenOK
	}
}

func prevPath(p *Instance) string {
	if p == nil {
		return ""
	}
	return p.Path
}

func prevVersion(p *Instance) string {
	if p == nil {
		return ""
	}
	return p.Version
}
