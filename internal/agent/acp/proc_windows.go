//go:build windows

package acp

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

func configureACPCommand(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// CREATE_NO_WINDOW 防止 ACP/终端子进程弹出黑窗（§7.5）。
	cmd.SysProcAttr.CreationFlags |= 0x08000000
}

func killOwnedTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	// taskkill /T 杀掉整个进程树，避免孤儿孙进程继续产生副作用。
	tk := exec.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
	tk.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000}
	if err := tk.Run(); err == nil {
		return nil
	}
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}
