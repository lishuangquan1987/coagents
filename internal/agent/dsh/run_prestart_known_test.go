package dsh

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
)

// TestRunWithFactsPrestartValidationFailuresReportKnownNoWrites 覆盖 O-6：模型进程启动前的
// 入口/只读 Probe、manifest、model/resume/approval/sandbox 映射、cwd 校验失败都不可能发生任务写入，
// 驱动必须给 KnownNoWrites=true（Engine 据此把结果归约为 WriteNone 并释放未使用的写域预留）。
func TestRunWithFactsPrestartValidationFailuresReportKnownNoWrites(t *testing.T) {
	exe := fakeCLIPath(t)
	cwd := t.TempDir()
	env := newFakeEnv(t, "")
	applyEnv(t, env)

	cases := []struct {
		name string
		cfg  Config
		req  agent.Request
	}{
		{"missing_entry_or_probe_failure", Config{EntryPath: filepath.Join(t.TempDir(), "no-such-dsh-entry.exe")},
			agent.Request{Cwd: cwd, Prompt: "x", Approval: "never"}},
		{"manifest_validate_mismatch", Config{EntryPath: exe, VerifiedManifest: &calibration.Manifest{}},
			agent.Request{Cwd: cwd, Prompt: "x", Approval: "never"}},
		{"model_override_unsupported", Config{EntryPath: exe},
			agent.Request{Cwd: cwd, Prompt: "x", Approval: "never", Model: "gpt-x"}},
		{"resume_without_cwd", Config{EntryPath: exe},
			agent.Request{Cwd: "", Prompt: "x", Approval: "never", SessionID: "sess-1"}},
		{"approval_ask_unsupported", Config{EntryPath: exe},
			agent.Request{Cwd: cwd, Prompt: "x", Approval: "ask"}},
		{"sandbox_without_permission_mapping", Config{EntryPath: exe},
			agent.Request{Cwd: cwd, Prompt: "x", Approval: "never", Sandbox: "read-only"}},
		{"empty_cwd", Config{EntryPath: exe},
			agent.Request{Cwd: "", Prompt: "x", Approval: "never"}},
		{"cwd_unavailable", Config{EntryPath: exe},
			agent.Request{Cwd: filepath.Join(t.TempDir(), "missing"), Prompt: "x", Approval: "never"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, _, err := NewDriver(tc.cfg).RunWithFacts(context.Background(), tc.req, nil)
			if err == nil && res.Err == nil {
				t.Fatalf("启动前校验失败必须返回错误: %+v", res)
			}
			if !res.KnownNoWrites {
				t.Fatalf("模型进程启动前的 %s 失败必须证明零写入（否则 Engine 会保留未使用写域墓碑）: res=%+v err=%v", tc.name, res, err)
			}
			if runs := runArgvCalls(t, env["COAGENTS_FAKE_DSH_RECORD"]); len(runs) != 0 {
				t.Fatalf("启动前 %s 失败不得启动 headless 模型进程（允许只读 help 探针，记录已过滤）: %q", tc.name, runs)
			}
		})
	}
}

// TestRunWithFactsPostStartFailureStaysUnknown 锁定反向边界：模型进程已成功启动并退出（即使没有写事件），
// 也不能声称零写入；KnownNoWrites 必须为 false，Engine 保持 WriteUnknown。
func TestRunWithFactsPostStartFailureStaysUnknown(t *testing.T) {
	exe := fakeCLIPath(t)
	env := newFakeEnv(t, "exit-nonzero")
	applyEnv(t, env)

	res, facts, err := NewDriver(Config{EntryPath: exe}).RunWithFacts(context.Background(), agent.Request{
		Cwd: t.TempDir(), Prompt: "fail after start", Approval: "never",
	}, nil)
	if err != nil {
		t.Fatalf("RunWithFacts 启动后失败经 res.Err 返回，第二返回值 err 应为 nil: %v", err)
	}
	if res.Err == nil {
		t.Fatalf("启动后退出的非零结果必须带 res.Err: res=%+v err=%v", res, err)
	}
	if res.ExitCode != 7 || !facts.ClosedOutputs {
		t.Fatalf("应观察到真实启动进程 exit7 与关闭输出: res=%+v facts=%+v", res, facts)
	}
	if res.KnownNoWrites {
		t.Fatalf("模型进程已启动后失败不得声称零写入（含 %s）: %+v", strings.TrimSpace(res.Err.Error()), res)
	}
}
