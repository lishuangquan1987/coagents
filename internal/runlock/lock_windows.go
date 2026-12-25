//go:build windows

package runlock

import (
	"os"

	"golang.org/x/sys/windows"
)

// lockOffset 是锁定的字节偏移（1 GiB，参照 SQLite 锁定 PENDING_BYTE 的做法），远离 owner 元数据所在的文件前部。
// Windows 的字节范围锁对其它句柄的读写是强制性的：若锁住第 0 字节，冲突方（甚至只是读取元数据的诊断路径）
// 会被锁挡住而读不到 owner。锁在 EOF 之后的高偏移处同样有效（LockFileEx 允许超过文件末尾的范围），
// 因此锁文件前部的元数据仍可被普通 os.ReadFile 读取。
const (
	lockOffset uint64 = 0x40000000
	lockLength uint32 = 1
)

func lockOverlapped() *windows.Overlapped {
	ol := new(windows.Overlapped)
	ol.Offset = uint32(lockOffset & 0xffffffff)
	ol.OffsetHigh = uint32(lockOffset >> 32)
	return ol
}

// tryLockFile 尝试以非阻塞方式获取独占字节范围锁；冲突返回 (false, nil)，其它失败返回错误。
func tryLockFile(f *os.File) (bool, error) {
	err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, lockLength, 0, lockOverlapped(),
	)
	if err == nil {
		return true, nil
	}
	if err == windows.ERROR_LOCK_VIOLATION {
		return false, nil
	}
	return false, err
}

// unlockFile 释放与 tryLockFile 相同偏移/长度的锁。
func unlockFile(f *os.File) error {
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, lockLength, 0, lockOverlapped())
}
