package acp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
)

// TestRunCrossCwdResumeFailureReportsKnownNoWrites 覆盖 R104 可选 O-4：已绑定会话跨 cwd 续跑在任何
// 会话启动/发送 wire 请求之前被拒，驱动必须给 KnownNoWrites=true 且 helper 进程未启动。
func TestRunCrossCwdResumeFailureReportsKnownNoWrites(t *testing.T) {
	tmp := t.TempDir()
	cwdA := filepath.Join(tmp, "work-a")
	cwdB := filepath.Join(tmp, "work-b")
	if err := os.MkdirAll(cwdA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cwdB, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "wire.jsonl")
	d := newHelperDriver(t, "load-and-events", logPath, nil)
	d.BindSession("sess-bound", cwdA)
	res, err := d.Run(context.Background(), agent.Request{
		SessionID: "sess-bound", Cwd: cwdB, Prompt: "wrong place",
		Approval: agent.ApprovalPolicy("never"), MemberID: "coder.c1",
	}, nil)
	if err == nil && res.Err == nil {
		t.Fatalf("跨 cwd 续跑必须被拒: res=%+v", res)
	}
	if !res.KnownNoWrites {
		t.Fatalf("跨 cwd 续跑在启动会话前被拒，必须证明零任务写入: res=%+v err=%v", res, err)
	}
	errText := ""
	if res.Err != nil {
		errText = res.Err.Error()
	} else if err != nil {
		errText = err.Error()
	}
	if !strings.Contains(strings.ToLower(errText), "cwd") {
		t.Fatalf("错误应指出 cwd 绑定不一致: %s", errText)
	}
	if _, serr := os.Stat(logPath); !os.IsNotExist(serr) {
		t.Fatalf("跨 cwd 续跑被拒不得启动 helper 进程: %v", serr)
	}
}

// TestRunClaudeRestrictedUnsupportedSandboxReportsKnownNoWrites 覆盖 ClaudeRestricted 只支持 read-only/
// workspace-write 的启动前策略拒绝：不发生会话启动/任何模型工具调用，KnownNoWrites=true 且 helper 未启动。
func TestRunClaudeRestrictedUnsupportedSandboxReportsKnownNoWrites(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "wire.jsonl")
	d := newHelperDriver(t, "host-gate-write", logPath, func(c *Config) {
		c.ModeSandbox = true
		c.ClaudeRestricted = true
	})
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: t.TempDir(), Prompt: "x", Approval: "never", Sandbox: "unrestricted", MemberID: "coder.c1",
	}, nil)
	if err == nil && res.Err == nil {
		t.Fatalf("ClaudeRestricted 沙箱策略不受支持必须被拒: res=%+v", res)
	}
	if !res.KnownNoWrites {
		t.Fatalf("启动前 ClaudeRestricted 策略拒绝必须证明零任务写入: res=%+v err=%v", res, err)
	}
	if res.Err == nil || !strings.Contains(res.Err.Error(), "sandbox") {
		t.Fatalf("应指出 sandbox 不支持: res=%+v err=%v", res, err)
	}
	if _, serr := os.Stat(logPath); !os.IsNotExist(serr) {
		t.Fatalf("启动前策略拒绝不得启动 helper 进程: %v", serr)
	}
}
