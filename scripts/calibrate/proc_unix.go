//go:build unix

package main

import (
	"os/exec"
	"syscall"
)

// prepareCmd 让子进程独立成进程组，便于超时后按组回收孙进程。
func prepareCmd(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// killProcessTree 终止本进程启动的子进程所在进程组，再由调用方 Wait 回收。
func killProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}
