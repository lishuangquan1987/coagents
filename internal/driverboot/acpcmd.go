package driverboot

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"coagents/internal/agent/discovery"
	"coagents/internal/driverinstall"
)

// ACPCommand 按既有优先级解析 ACP 桥接启动 argv：
// 显式环境变量 → 实例 Bridge → 受管 active 目录 → PATH 标准桥接名；无候选时返回 nil/"none"。
//
// 已知不处理（P3 保持既有行为，不扩大范围）：
//   - COAGENTS_ACP_COMMAND 沿用 strings.Fields 拆 argv：含空格的桥接路径会被拆错
//     （与 LocalEngine 旧行为一致；ACP 尚未开放，P3 不修）。
//   - 受管桥接只读 Active() 指针，不调用 driverinstall.AcquireLease：运行期间桥接仍可能被
//     替换/卸载；租约接线留待 P3d/后续。
func (b *Boot) ACPCommand(driverID string, instances []discovery.Instance) (argv []string, source string) {
	// 1. 显式环境变量覆盖（完整 argv，用户自己负责桥接参数）。
	if raw := os.Getenv("COAGENTS_ACP_COMMAND"); raw != "" {
		return strings.Fields(raw), "env:COAGENTS_ACP_COMMAND"
	}
	for _, d := range instances {
		if d.DriverID != driverID {
			continue
		}
		// 2. 实例投影中记录的桥接路径/命令（Bridge 为可执行路径或 PATH 中桥接名时）。
		if d.Bridge != "" {
			if info, err := os.Stat(d.Bridge); err == nil && !info.IsDir() {
				return []string{d.Bridge}, "instance.Bridge"
			}
			if p, err := exec.LookPath(d.Bridge); err == nil {
				return []string{p}, "instance.Bridge(PATH)"
			}
		}
	}
	// 3. Coagents 受管目录中已激活的桥接版本入口（只读 active/<id>.json）。
	mgr := driverinstall.NewManager(b.driverRoot)
	for _, candID := range []string{driverID, "acp-bridge"} {
		if active, err := mgr.Active(candID); err == nil {
			if p := findBridgeEntryInDir(active.Dir); p != "" {
				return []string{p}, "managed:" + candID
			}
		}
	}
	// 4. 标准 ACP 桥接名在 PATH 中可找到时（不拿厂商裸 CLI 冒充 ACP 服务）。
	vendor := strings.TrimPrefix(driverID, "acp-")
	if vendor != driverID {
		for _, name := range []string{bridgeExecutableForVendor(vendor), "acp-" + vendor} {
			if p, err := exec.LookPath(name); err == nil {
				return []string{p}, "path:" + name
			}
		}
	}
	return nil, "none"
}

func findBridgeEntryInDir(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := strings.ToLower(ent.Name())
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".json") {
			continue
		}
		if strings.Contains(name, "acp") || strings.Contains(name, "bridge") {
			if strings.HasSuffix(name, ".exe") || strings.HasSuffix(name, ".cmd") || strings.HasSuffix(name, ".bat") || !strings.Contains(name, ".") {
				return filepath.Join(dir, ent.Name())
			}
		}
	}
	return ""
}

func bridgeExecutableForVendor(vendor string) string {
	switch vendor {
	case "claude":
		return "claude-agent-acp"
	case "codex":
		return "codex-acp"
	default:
		return vendor + "-acp"
	}
}

func bridgeProbeVersion(ctx context.Context, path string) string {
	vctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vctx, path, "--version").CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
