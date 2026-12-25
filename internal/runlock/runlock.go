// Package runlock 提供基于 OS 文件锁的跨进程单实例互斥。
//
// 锁由操作系统持有：进程正常退出或崩溃后自动释放，不依赖删除锁文件或 PID 心跳。
// 锁文件不删除（避免删除与重取之间的竞态）；owner 元数据只用于冲突诊断，不参与互斥正确性。
package runlock

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ErrLocked 表示锁已被占用（包括同进程另一个句柄或另一个进程）。
var ErrLocked = errors.New("coagents: instance lock already held")

// ownerMetadata 是锁文件内的持有者诊断信息；可读性/内容不参与锁的正确性。
type ownerMetadata struct {
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"startedAt"`
	Exe       string    `json:"exe,omitempty"`
	Purpose   string    `json:"purpose,omitempty"`
}

// Lock 是一个已获取的独占文件锁句柄。Release 幂等且可并发调用。
type Lock struct {
	file     *os.File
	path     string
	mu       sync.Mutex
	released bool
}

// Acquire 对 lockPath 获取跨进程独占锁（OS 文件锁；进程退出/崩溃自动释放）。
// 父目录不存在时会先创建。成功后在锁文件内写入 owner 元数据（pid、startedAt、exe；
// best-effort，不参与正确性）；若锁已被占用，返回包装 ErrLocked 的错误并尽量附带
// 持锁者元数据与锁路径。
func Acquire(lockPath string) (*Lock, error) {
	return acquire(lockPath, "")
}

// AcquireWithPurpose 与 Acquire 相同，并把 purpose 写入 owner 元数据用于冲突诊断。
func AcquireWithPurpose(lockPath, purpose string) (*Lock, error) {
	return acquire(lockPath, purpose)
}

func acquire(lockPath, purpose string) (*Lock, error) {
	if strings.TrimSpace(lockPath) == "" {
		return nil, errors.New("runlock: lock path must not be empty")
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("runlock: create lock directory for %s: %w", lockPath, err)
	}
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("runlock: open lock file %s: %w", lockPath, err)
	}
	locked, err := tryLockFile(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("runlock: lock %s: %w", lockPath, err)
	}
	if !locked {
		// 冲突时尽量读出当前持有者供命令行/日志诊断；元数据不可读不影响 ErrLocked 语义。
		meta, ok := readOwner(f)
		_ = f.Close()
		if ok {
			return nil, fmt.Errorf("%w: lock %s held by pid %d since %s (exe %q, purpose %q)",
				ErrLocked, lockPath, meta.PID, meta.StartedAt.UTC().Format(time.RFC3339), meta.Exe, meta.Purpose)
		}
		return nil, fmt.Errorf("%w: lock %s", ErrLocked, lockPath)
	}
	l := &Lock{file: f, path: lockPath}
	meta := ownerMetadata{PID: os.Getpid(), StartedAt: time.Now().UTC(), Purpose: purpose}
	if exe, exeErr := os.Executable(); exeErr == nil {
		meta.Exe = exe
	}
	// 元数据只是诊断信息：写失败不能让已获得的锁被误报为失败或泄漏；下一次成功获取会重写。
	_ = writeOwner(f, meta)
	return l, nil
}

// Release 释放锁并关闭锁文件句柄。未持锁、nil 接收者或重复调用都安全返回 nil。
// 锁文件本身保留，不删除。
func (l *Lock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released || l.file == nil {
		return nil
	}
	l.released = true
	f := l.file
	l.file = nil
	unlockErr := unlockFile(f)
	closeErr := f.Close()
	var errs []error
	if unlockErr != nil {
		errs = append(errs, fmt.Errorf("runlock: unlock %s: %w", l.path, unlockErr))
	}
	if closeErr != nil {
		errs = append(errs, fmt.Errorf("runlock: close lock file %s: %w", l.path, closeErr))
	}
	return errors.Join(errs...)
}

// writeOwner 把 owner 元数据整体重写到文件前部（短内容覆盖旧内容前先截断，避免残留字节）。
// 调用方持有锁，且同一时间最多一个写者。
func writeOwner(f *os.File, meta ownerMetadata) error {
	b, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.WriteAt(b, 0); err != nil {
		return err
	}
	return f.Sync()
}

// readOwner 尽力读取锁文件中的 owner 元数据；空文件、半截 JSON 或非本包格式都按不可读处理。
func readOwner(f *os.File) (ownerMetadata, bool) {
	var meta ownerMetadata
	b, err := io.ReadAll(io.NewSectionReader(f, 0, 64*1024))
	if err != nil {
		return meta, false
	}
	if err := json.Unmarshal(b, &meta); err != nil || meta.PID <= 0 {
		return meta, false
	}
	return meta, true
}
