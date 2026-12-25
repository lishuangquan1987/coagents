//go:build !windows

package runlock

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// tryLockFile 用非阻塞独占 flock 尝试加锁；被占用返回 (false, nil)，其它失败返回错误。
// flock 属于打开文件描述，不阻止其它进程读取 owner 元数据；进程退出/崩溃时内核自动释放。
func tryLockFile(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return false, nil
	}
	return false, err
}

// unlockFile 释放 flock 锁。
func unlockFile(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_UN)
}
