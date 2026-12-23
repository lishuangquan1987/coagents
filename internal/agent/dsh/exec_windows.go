//go:build windows

package dsh

import (
	"context"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

const createNoWindow = 0x08000000

func configureSysProc(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
}

// terminateTree 在 Windows 上结束整个进程树。只有 taskkill /T 或进程 Kill
// 至少一个实际成功才返回 true，绝不把已发出的失败命令当成已投递停止回执。
func terminateTree(cmd *exec.Cmd) bool {
	if cmd.Process == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tk := exec.CommandContext(ctx, "taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
	configureSysProc(tk)
	treeOK := tk.Run() == nil
	killErr := cmd.Process.Kill()
	return treeOK || killErr == nil
}
