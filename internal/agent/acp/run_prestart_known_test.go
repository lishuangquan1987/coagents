package acp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
)

// TestRunPrestartPolicyAndResumeFailuresReportKnownNoWrites 覆盖 O-6：模型会话进程启动前的
// approval/sandbox 策略、resume 绑定与 startSession 启动失败均无任务写入，必须给 KnownNoWrites=true；
// 这些路径不得启动 helper 进程（日志文件不存在）。
func TestRunPrestartPolicyAndResumeFailuresReportKnownNoWrites(t *testing.T) {
	cwd := t.TempDir()
	t.Run("approval_ask_unsupported", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "wire.jsonl")
		d := newHelperDriver(t, "host-gate-write", logPath, nil)
		res, err := d.Run(context.Background(), agent.Request{
			Cwd: cwd, Prompt: "x", Approval: "ask", MemberID: "coder.c1",
		}, nil)
		if err == nil || res.Err == nil || !strings.Contains(res.Err.Error(), "approval=ask") {
			t.Fatalf("approval=ask 必须在启动前被拒: res=%+v err=%v", res, err)
		}
		if !res.KnownNoWrites {
			t.Fatalf("启动前 approval 策略拒绝必须证明零写入: %+v", res)
		}
		if _, serr := os.Stat(logPath); !os.IsNotExist(serr) {
			t.Fatalf("启动前拒绝不得启动 helper 进程: %v", serr)
		}
	})
	t.Run("sandbox_unsupported", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "wire.jsonl")
		d := newHelperDriver(t, "host-gate-write", logPath, nil)
		res, err := d.Run(context.Background(), agent.Request{
			Cwd: cwd, Prompt: "x", Approval: "never", MemberID: "coder.c1", Sandbox: "read-only",
		}, nil)
		if err == nil || res.Err == nil || !strings.Contains(res.Err.Error(), "sandbox") {
			t.Fatalf("沙箱策略不支持必须在启动前被拒: res=%+v err=%v", res, err)
		}
		if !res.KnownNoWrites {
			t.Fatalf("启动前沙箱策略拒绝必须证明零写入: %+v", res)
		}
		if _, serr := os.Stat(logPath); !os.IsNotExist(serr) {
			t.Fatalf("启动前拒绝不得启动 helper 进程: %v", serr)
		}
	})
	t.Run("resume_unknown_binding", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "wire.jsonl")
		d := newHelperDriver(t, "host-gate-write", logPath, nil)
		res, err := d.Run(context.Background(), agent.Request{
			Cwd: cwd, Prompt: "x", Approval: "never", SessionID: "unknown-session", MemberID: "coder.c1",
		}, nil)
		if err == nil || res.Err == nil || !strings.Contains(res.Err.Error(), "cwd binding is unknown") {
			t.Fatalf("未知 resume 绑定必须在启动前被拒: res=%+v err=%v", res, err)
		}
		if !res.KnownNoWrites {
			t.Fatalf("启动前 resume 绑定拒绝必须证明零写入: %+v", res)
		}
		if _, serr := os.Stat(logPath); !os.IsNotExist(serr) {
			t.Fatalf("启动前拒绝不得启动 helper 进程: %v", serr)
		}
	})
	t.Run("start_session_failure", func(t *testing.T) {
		d := NewDriver(Config{
			Command:          []string{filepath.Join(t.TempDir(), "no-such-acp-entry.exe")},
			HandshakeTimeout: time.Second,
		})
		t.Cleanup(func() { _ = d.Close() })
		res, err := d.Run(context.Background(), agent.Request{
			Cwd: cwd, Prompt: "x", Approval: "never", MemberID: "coder.c1",
		}, nil)
		if err == nil || res.Err == nil || !strings.Contains(res.Err.Error(), "start acp entry") {
			t.Fatalf("子进程启动失败应返回 start 错误: res=%+v err=%v", res, err)
		}
		if !res.KnownNoWrites {
			t.Fatalf("模型会话进程未能启动时必须证明零写入: %+v", res)
		}
	})
}

// TestRunOutboxPrepareFailureStaysUnknown 锁定保守边界：只读 outbox 根 Prepare 失败不细分失败点，统一保守
// 保持 Unknown（部分准备可能已 mkdir 引擎管理目录，状态不确定）；即使模型进程未启动也不得声称 KnownNoWrites。
func TestRunOutboxPrepareFailureStaysUnknown(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "wire.jsonl")
	d := newHelperDriver(t, "host-gate-write", logPath, func(c *Config) {
		c.ReadOnlyOutboxRoot = true
		c.ClaudeRestricted = true
		c.ModeSandbox = true
	})
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: t.TempDir(), Prompt: "x", MemberID: "..", Approval: "never", Sandbox: "read-only",
	}, nil)
	if err == nil && res.Err == nil {
		t.Fatal("非法 member outbox 准备必须失败")
	}
	if res.KnownNoWrites {
		t.Fatalf("outbox Prepare 失败统一保守 Unknown（不细分失败点）: %+v", res)
	}
	if _, serr := os.Stat(logPath); !os.IsNotExist(serr) {
		t.Fatalf("outbox 准备失败不得启动 helper 进程: %v", serr)
	}
}

// TestRunOutboxDirectoryReadyThenStartFailureStaysKnownNoWrites 锁定口径：只读 outbox 根准备成功仅创建引擎管理的
// .coagents/outbox/<member> 目录（不计模型任务写入）；随后模型会话进程启动失败、未启动任何模型/工具，仍可证明零
// 任务写入 → KnownNoWrites=true。Prepare 失败本身统一保守 false 见上一测试。
func TestRunOutboxDirectoryReadyThenStartFailureStaysKnownNoWrites(t *testing.T) {
	repo := t.TempDir()
	d := NewDriver(Config{
		Command:            []string{filepath.Join(t.TempDir(), "no-such-acp-entry.exe")},
		HandshakeTimeout:   time.Second,
		ReadOnlyOutboxRoot: true,
		ClaudeRestricted:   true,
		ModeSandbox:        true,
	})
	t.Cleanup(func() { _ = d.Close() })
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: repo, Prompt: "x", Approval: "never", Sandbox: "read-only", MemberID: "coder.c1",
	}, nil)
	if err == nil || res.Err == nil || !strings.Contains(res.Err.Error(), "start acp entry") {
		t.Fatalf("辅助目录就绪后子进程启动失败应返回 start 错误: res=%+v err=%v", res, err)
	}
	outDir := filepath.Join(repo, ".coagents", "outbox", "coder.c1")
	if fi, serr := os.Stat(outDir); serr != nil || !fi.IsDir() {
		t.Fatalf("outbox 根准备成功应仅创建引擎管理目录: %s (%v)", outDir, serr)
	}
	if !res.KnownNoWrites {
		t.Fatalf("模型会话/工具未启动、仅创建引擎管理 outbox 目录时仍应证明零任务写入: %+v", res)
	}
}

// TestRunPostStartHandshakeFailureStaysUnknown 锁定反向边界：会话子进程已成功启动后握手失败，不得声称零写入。
func TestRunPostStartHandshakeFailureStaysUnknown(t *testing.T) {
	d := NewDriver(Config{
		Command:          []string{os.Args[0], "-test.run=^$"},
		HandshakeTimeout: time.Second,
	})
	t.Cleanup(func() { _ = d.Close() })
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: t.TempDir(), Prompt: "x", Approval: "never", MemberID: "coder.c1",
	}, nil)
	if err == nil && res.Err == nil {
		t.Fatalf("子进程启动后立即退出、握手失败必须返回错误: res=%+v", res)
	}
	if res.KnownNoWrites {
		t.Fatalf("模型会话进程已启动，握手失败不得声称零写入: %+v", res)
	}
}
