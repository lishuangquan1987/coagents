package agent

import "coagents/internal/agent/calibration"

// DriverRegistration 描述一个已注册驱动的身份和可选的真实校准证书。
// 只有在证书通过 CertifiedAvailable 且入口/版本与证书一致时，扫描器才可把实例标为 available。
type DriverRegistration struct {
	ID         string                // 稳定驱动 id，如 "dsh-native" 或 "acp-codex"
	Vendor     string                // 厂商类别："dsh" | "claude" | "codex" | "reasonix"
	Label      string                // 用户可读名称
	Cert       *calibration.Manifest // 通过任务 2 真实校准的证书；nil 表示未校准
	BridgeName string                // ACP 入口所需桥接名称（原生 dsh 可为空）
	BridgeHint string                // 缺桥接时的修复提示或受管安装入口标识
	Discoverer Discoverer            // 驱动的实际 Probe 实现
}
