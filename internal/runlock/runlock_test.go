package runlock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ownerOnDisk 是测试侧对锁文件 JSON 的可观察断言结构（不依赖未导出实现类型）。
type ownerOnDisk struct {
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"startedAt"`
	Exe       string    `json:"exe"`
	Purpose   string    `json:"purpose"`
}

func readOwnerOnDisk(t *testing.T, lockPath string) ownerOnDisk {
	t.Helper()
	b, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("读取锁文件元数据 %s: %v", lockPath, err)
	}
	var meta ownerOnDisk
	if err := json.Unmarshal(b, &meta); err != nil {
		t.Fatalf("锁文件元数据不是合法 JSON: %v (raw=%q)", err, string(b))
	}
	return meta
}

// TestAcquireIsExclusiveAndReleases 验证同路径第二次 Acquire 被 ErrLocked 拒绝并可读 owner，
// Release 后可重新获取、重复 Release 安全、并发 Release 安全、不同路径互不影响、锁文件不删除。
func TestAcquireIsExclusiveAndReleases(t *testing.T) {
	root := t.TempDir()
	lockPath := filepath.Join(root, "nested", "locks", "desktop.lock")
	otherPath := filepath.Join(root, "nested", "locks", "other.lock")

	first, err := AcquireWithPurpose(lockPath, "test-suite")
	if err != nil {
		t.Fatalf("首次 Acquire 应成功: %v", err)
	}
	defer func() { _ = first.Release() }()
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("Acquire 应在不存在的父目录下创建锁文件: %v", err)
	}

	meta := readOwnerOnDisk(t, lockPath)
	if meta.PID != os.Getpid() {
		t.Fatalf("锁文件 owner.pid = %d, want 当前进程 %d", meta.PID, os.Getpid())
	}
	if meta.StartedAt.IsZero() {
		t.Fatalf("锁文件 owner.startedAt 未写入: %+v", meta)
	}
	if meta.Exe == "" {
		t.Fatalf("锁文件 owner.exe 未写入: %+v", meta)
	}
	if meta.Purpose != "test-suite" {
		t.Fatalf("锁文件 owner.purpose = %q, want test-suite", meta.Purpose)
	}

	// 同进程第二个句柄也必须被 OS 锁挡住。
	second, err := Acquire(lockPath)
	if err == nil {
		if second != nil {
			_ = second.Release()
		}
		t.Fatal("锁被占用时第二次 Acquire 必须失败")
	}
	if second != nil {
		t.Fatalf("失败时不应返回可用 Lock: %+v", second)
	}
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("第二次 Acquire 错误应包装 ErrLocked，实际 %v", err)
	}
	for _, want := range []string{lockPath, strconv.Itoa(os.Getpid()), "test-suite"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("ErrLocked 错误应附带 %q: %v", want, err)
		}
	}
	if got := readOwnerOnDisk(t, lockPath); got.PID != os.Getpid() {
		t.Fatalf("冲突时锁文件 owner 被破坏: %+v", got)
	}

	// 不同路径互不影响。
	other, err := Acquire(otherPath)
	if err != nil {
		t.Fatalf("不同路径 Acquire 不应受已持有锁影响: %v", err)
	}
	if _, err := os.Stat(otherPath); err != nil {
		t.Fatalf("不同路径锁文件未创建: %v", err)
	}

	// 显式 Release 后可重新获取同一路径；重复 Release 安全返回 nil。
	if err := first.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("重复 Release 应安全返回 nil: %v", err)
	}
	again, err := Acquire(lockPath)
	if err != nil {
		t.Fatalf("Release 后重新 Acquire 应成功: %v", err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("Release 不得删除锁文件: %v", err)
	}
	if err := again.Release(); err != nil {
		t.Fatalf("再次 Release: %v", err)
	}
	if err := other.Release(); err != nil {
		t.Fatalf("Release other: %v", err)
	}
}

// TestReleaseConcurrentIsSafe 验证多 goroutine 同时 Release 同一 Lock 都不会报错，且只释放一次、之后可重取。
func TestReleaseConcurrentIsSafe(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "concurrent.lock")
	l, err := Acquire(lockPath)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	const n = 16
	start := make(chan struct{})
	errCh := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errCh <- l.Release()
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("并发 Release 应全部安全返回 nil: %v", err)
		}
	}
	// 只用一次 Release 真正解锁；并发 Release 后必须可重新获取。
	l2, err := Acquire(lockPath)
	if err != nil {
		t.Fatalf("并发 Release 后重新 Acquire 应成功: %v", err)
	}
	if err := l2.Release(); err != nil {
		t.Fatalf("Release l2: %v", err)
	}
	var nilLock *Lock
	if err := nilLock.Release(); err != nil {
		t.Fatalf("nil Lock.Release 应安全返回 nil: %v", err)
	}
}

const (
	runlockHelperEnv   = "GO_WANT_RUNLOCK_HELPER"
	runlockHelperLock  = "RUNLOCK_HELPER_LOCK"
	runlockHelperReady = "RUNLOCK_HELPER_READY"
)

// TestRunlockHelperProcess 不是普通测试：仅作为跨进程子进程入口，被父测试用 -test.run 显式启动。
func TestRunlockHelperProcess(t *testing.T) {
	if os.Getenv(runlockHelperEnv) != "1" {
		return
	}
	lockPath := os.Getenv(runlockHelperLock)
	readyPath := os.Getenv(runlockHelperReady)
	l, err := AcquireWithPurpose(lockPath, "runlock-helper")
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper acquire:", err)
		os.Exit(2)
	}
	if err := os.WriteFile(readyPath, []byte("ready\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "helper ready:", err)
		_ = l.Release()
		os.Exit(3)
	}
	// 阻塞直到父进程关闭 stdin；随后故意不调用 Release 直接退出，验证 OS 会自动释放锁。
	buf := make([]byte, 1)
	_, _ = os.Stdin.Read(buf)
	os.Exit(0)
}

// TestAcquireExcludesAnotherProcessAndReleasesOnExit 验证锁真正跨进程独占、
// 冲突错误含另一进程的 owner 元数据，并在持锁进程退出（未显式 Release）后自动释放。
func TestAcquireExcludesAnotherProcessAndReleasesOnExit(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "cross-process.lock")
	readyPath := filepath.Join(filepath.Dir(lockPath), "helper.ready")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunlockHelperProcess$")
	cmd.Env = append(os.Environ(),
		runlockHelperEnv+"=1",
		runlockHelperLock+"="+lockPath,
		runlockHelperReady+"="+readyPath,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 helper 进程: %v", err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	waitExited := false
	stopHelper := func() {
		_ = stdin.Close()
		if waitExited {
			return
		}
		select {
		case <-waitDone:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			select {
			case <-waitDone:
			case <-time.After(5 * time.Second):
			}
		}
		waitExited = true
	}
	defer stopHelper()

	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, statErr := os.Stat(readyPath); statErr == nil {
			break
		}
		select {
		case werr := <-waitDone:
			waitExited = true
			t.Fatalf("helper 在持有锁前退出: %v; stderr=%s", werr, stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 helper 获取锁超时; stderr=%s", stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}

	// helper 已持锁；本进程 Acquire 必须返回 ErrLocked 并带上 helper 的 owner 信息。
	l, conflictErr := Acquire(lockPath)
	if conflictErr == nil {
		if l != nil {
			_ = l.Release()
		}
		t.Fatal("另一进程持锁时 Acquire 必须失败")
	}
	if l != nil {
		t.Fatalf("失败时不应返回可用 Lock: %+v", l)
	}
	if !errors.Is(conflictErr, ErrLocked) {
		t.Fatalf("跨进程冲突错误应包装 ErrLocked，实际 %v", conflictErr)
	}
	meta := readOwnerOnDisk(t, lockPath)
	if meta.PID != cmd.Process.Pid {
		t.Fatalf("锁文件 owner.pid = %d, want helper pid %d", meta.PID, cmd.Process.Pid)
	}
	if meta.Purpose != "runlock-helper" {
		t.Fatalf("锁文件 owner.purpose = %q, want runlock-helper", meta.Purpose)
	}
	for _, want := range []string{lockPath, strconv.Itoa(cmd.Process.Pid), "runlock-helper"} {
		if !strings.Contains(conflictErr.Error(), want) {
			t.Fatalf("ErrLocked 错误应附带 %q: %v", want, conflictErr)
		}
	}

	// 关闭 helper 的 stdin 让其退出（helper 不调用 Release）：OS 应在进程退出后自动释放锁。
	if err := stdin.Close(); err != nil {
		t.Fatalf("关闭 helper stdin: %v", err)
	}
	select {
	case werr := <-waitDone:
		waitExited = true
		if werr != nil {
			t.Fatalf("helper 退出: %v; stderr=%s", werr, stderr.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("关闭 stdin 后 helper 未退出; stderr=%s", stderr.String())
	}
	reacquired, err := Acquire(lockPath)
	if err != nil {
		t.Fatalf("持锁进程退出后 Acquire 应自动成功: %v", err)
	}
	if err := reacquired.Release(); err != nil {
		t.Fatalf("Release reacquired: %v", err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("锁文件应在释放后保留: %v", err)
	}
}
