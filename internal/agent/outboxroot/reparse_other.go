//go:build !windows

package outboxroot

import "os"

// isReparseOrSymlink 识别 POSIX 符号链接/特殊重解析项。
func isReparseOrSymlink(path string, fi os.FileInfo) bool {
	if fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeIrregular != 0 {
		return true
	}
	if target, err := os.Readlink(path); err == nil && target != "" {
		return true
	}
	return false
}
