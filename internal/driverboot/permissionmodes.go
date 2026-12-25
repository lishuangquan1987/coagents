package driverboot

import (
	"fmt"
	"strings"
)

// ParsePermissionModes 解析 COAGENTS_DSH_PERMISSION_MODES：逗号分隔的 sandbox=preset 列表，键值两侧
// 允许空白。空字符串或纯空白返回 (nil, nil)；空项、缺 '=' 或多于一个 '='、空键、空 preset、重复键
// 均返回错误（map 为 nil），绝不猜测默认 preset 或静默丢弃非法条目。显式声明的未知键原样保留。
func ParsePermissionModes(raw string) (map[string]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	modes := make(map[string]string)
	for i, part := range strings.Split(raw, ",") {
		entryNo := i + 1
		entry := strings.TrimSpace(part)
		if entry == "" {
			return nil, fmt.Errorf("第 %d 项为空（格式: read-only=<preset>,workspace-write=<preset>）", entryNo)
		}
		if strings.Count(entry, "=") != 1 {
			return nil, fmt.Errorf("第 %d 项 %q 格式非法（必须恰好一个 '='，格式: sandbox=preset）", entryNo, entry)
		}
		key, value, _ := strings.Cut(entry, "=")
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "" {
			return nil, fmt.Errorf("第 %d 项缺少 sandbox 键（格式: sandbox=preset）", entryNo)
		}
		if value == "" {
			return nil, fmt.Errorf("第 %d 项键 %q 的 preset 值为空，拒绝猜测默认值", entryNo, key)
		}
		if _, dup := modes[key]; dup {
			return nil, fmt.Errorf("键 %q 重复声明，拒绝猜测采用哪一个 preset", key)
		}
		modes[key] = value
	}
	return modes, nil
}
