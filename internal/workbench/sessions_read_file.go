//go:build !windows

package workbench

import "os"

// readFileForSessions 在非 Windows 平台直接只读打开目标文件；Engine 的原子 rename 不受读取影响。
func readFileForSessions(path string) ([]byte, error) {
	return os.ReadFile(path)
}
