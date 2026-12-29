package driverboot

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"coagents/internal/agent/acp"
	"coagents/internal/agent/calibration"
)

// claudeDriverID 是 Claude Code ACP 桥接的具名驱动 ID（与 discovery/calibrate 约定一致）。
const claudeDriverID = "acp-claude"

// LoadClaudeProviderEnv 读取用户既有 Claude settings.json 中 env 对象的字符串值。
// Claude 的 --restricted 模式会忽略 user/project/local settings；而本机 provider 配置
// 常位于该 settings 的 env（API 地址/模型路由/令牌），需要另行传入受限会话的
// _meta.claudeCode.options.env。这里只读取、返回内存中的 map，绝不打印、记录或持久化值。
// settings 文件不存在时返回 nil,nil（仍可能由进程环境或登录凭据提供 provider 配置）；
// 文件存在但不可读/JSON 损坏时返回错误，由调用方 fail-closed，不猜测 provider 配置。
func LoadClaudeProviderEnv() (map[string]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("driverboot: resolve user home for Claude settings: %w", err)
	}
	return loadClaudeProviderEnvAt(filepath.Join(home, ".claude", "settings.json"))
}

func loadClaudeProviderEnvAt(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("driverboot: read Claude settings %s: %w", path, err)
	}
	var doc struct {
		Env map[string]any `json:"env"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("driverboot: parse Claude settings %s: %w", path, err)
	}
	if len(doc.Env) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(doc.Env))
	for name, raw := range doc.Env {
		if name == "" {
			continue
		}
		if value, ok := raw.(string); ok {
			out[name] = value
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// claudeRestrictedEnabled 判定是否对某个 ACP 实例启用 Claude restricted 会话约定：
// 必须同时满足 driverID 为 acp-claude、证书确认 CapSandbox=supported（mode 沙箱不可缺）、
// 且证书额外能力 CapClaudeRestricted=supported。其余驱动/旧证书一律 false，默认行为不变。
func claudeRestrictedEnabled(driverID string, cert *calibration.Manifest, modeSandbox bool) bool {
	if driverID != claudeDriverID || !modeSandbox || cert == nil {
		return false
	}
	// 不只信任调用方传入的 bool：ACPConfigFor 是导出的共享 helper，必须由证书本身再核
	// CapSandbox=supported，避免未来调用方误传 modeSandbox=true 就在无沙箱能力时启用 restricted。
	if !manifestCapabilitySupported(cert, calibration.CapSandbox) {
		return false
	}
	return manifestCapabilitySupported(cert, calibration.CapClaudeRestricted)
}

// ACPConfigFor 按证书构造 ACP 驱动配置（driverboot 与 LocalEngine 共用，避免门控语义漂移）。
// 默认仅设置 Command/ModeSandbox；仅当 claudeRestrictedEnabled 为真时读取既有 Claude provider env、
// 设置 ClaudeRestricted=true 与 ClaudeProviderEnv。读取失败返回错误（fail-closed，不静默无认证运行）。
func ACPConfigFor(driverID string, argv []string, modeSandbox bool, cert *calibration.Manifest) (acp.Config, error) {
	cfg := acp.Config{
		Command:     append([]string(nil), argv...),
		ModeSandbox: modeSandbox,
	}
	if !claudeRestrictedEnabled(driverID, cert, modeSandbox) {
		return cfg, nil
	}
	env, err := LoadClaudeProviderEnv()
	if err != nil {
		return acp.Config{}, fmt.Errorf("driverboot: 启用 Claude restricted 需要读取既有 provider env: %w", err)
	}
	cfg.ClaudeRestricted = true
	cfg.ClaudeProviderEnv = env
	return cfg, nil
}
