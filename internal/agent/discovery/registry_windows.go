//go:build windows

package discovery

import (
	"fmt"
	"os"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

const regQueryValue = 0x0001

// readRegistryPath 用标准库 syscall 纯 Go 读取 HKCU/HKLM 的 PATH 环境变量，不经过子进程。
func readRegistryPath(subkey string, currentUser bool) (string, error) {
	root := syscall.Handle(syscall.HKEY_LOCAL_MACHINE)
	if currentUser {
		root = syscall.Handle(syscall.HKEY_CURRENT_USER)
	}
	keyPath, err := syscall.UTF16PtrFromString(subkey)
	if err != nil {
		return "", err
	}
	var h syscall.Handle
	if err := syscall.RegOpenKeyEx(root, keyPath, 0, regQueryValue, &h); err != nil {
		return "", fmt.Errorf("open registry key %s: %w", subkey, err)
	}
	defer syscall.RegCloseKey(h)

	name, err := syscall.UTF16PtrFromString("Path")
	if err != nil {
		return "", err
	}
	var bufLen uint32 = 32768
	buf := make([]uint16, bufLen)
	if err := syscall.RegQueryValueEx(h, name, nil, nil, (*byte)(unsafe.Pointer(&buf[0])), &bufLen); err != nil {
		// 尝试小写 "PATH" 名称。
		alt, _ := syscall.UTF16PtrFromString("PATH")
		if err2 := syscall.RegQueryValueEx(h, alt, nil, nil, (*byte)(unsafe.Pointer(&buf[0])), &bufLen); err2 != nil {
			return "", err
		}
	}
	if bufLen < 2 {
		return "", nil
	}
	n := int(bufLen / 2)
	for n > 0 && buf[n-1] == 0 {
		n--
	}
	// HKLM/HKCU 的 Path 常为 REG_EXPAND_SZ（含 %USERPROFILE% 等变量），需展开环境变量。
	return os.ExpandEnv(string(utf16.Decode(buf[:n]))), nil
}
