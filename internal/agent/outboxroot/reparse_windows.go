//go:build windows

package outboxroot

import (
	"os"
	"syscall"
)

// isReparseOrSymlink 识别 Windows 符号链接、目录 junction 及其他重解析点。
// 普通 os.Lstat 对 junction 不一定给 ModeSymlink，必须看 reparse-point 文件属性；
// os.Readlink 作为第二道兜底（当前 Go 版本对 junction 可读到目标）。
func isReparseOrSymlink(path string, fi os.FileInfo) bool {
	if fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeIrregular != 0 {
		return true
	}
	if data, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok {
		if data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return true
		}
	}
	if target, err := os.Readlink(path); err == nil && target != "" {
		return true
	}
	return false
}
