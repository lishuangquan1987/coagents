//go:build !windows

package proc

import (
	"errors"
	"io"
	"os/exec"
	"syscall"
	"time"
)

type treeControl struct {
	pgid   int
	stdout io.ReadCloser
	stderr io.ReadCloser
}

func (t *treeControl) stdoutR() io.ReadCloser { return t.stdout }
func (t *treeControl) stderrR() io.ReadCloser { return t.stderr }

func launch(dir string, env []string, argv []string) (*exec.Cmd, *treeControl, StartRecord, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, StartRecord{}, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, StartRecord{}, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, StartRecord{}, err
	}
	pgid := cmd.Process.Pid
	start := StartRecord{PID: pgid, Affiliation: "unix-pgroup"}
	return cmd, &treeControl{pgid: pgid, stdout: stdout, stderr: stderr}, start, nil
}

func (t *treeControl) terminate() error {
	// SIGTERM 给正常清理机会；未退出后由 SIGKILL 兜底。
	_ = syscall.Kill(-t.pgid, syscall.SIGTERM)
	time.Sleep(200 * time.Millisecond)
	_ = syscall.Kill(-t.pgid, syscall.SIGKILL)
	return nil
}

func (t *treeControl) treeActive() bool {
	err := syscall.Kill(-t.pgid, 0)
	if err == nil {
		// 信号 0 成功说明进程组内仍存在进程（可能是僵尸尚未被 init 回收）。
		return true
	}
	return !errors.Is(err, syscall.ESRCH)
}

func killProcessForTest(pid int) error {
	return syscall.Kill(pid, syscall.SIGKILL)
}

func processAliveForTest(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}
