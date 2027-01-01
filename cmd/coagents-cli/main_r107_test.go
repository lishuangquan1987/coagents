package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/workbench"
)

// TestR107CLIRunMainFlagThreadsAndPrints 覆盖 CLI -main：默认 manual 不变；显式 auto 原样进入
// EngineRunRequest.MainMerge（同时 -work 默认仍 manual），并打印引擎真实 main-merge 结果。
func TestR107CLIRunMainFlagThreadsAndPrints(t *testing.T) {
	isolateCLIEnv(t)
	dir := filepath.Join(t.TempDir(), "repo")
	var got workbench.EngineRunRequest
	calls := 0
	swapRunEngineTurn(t, func(ctx context.Context, req workbench.EngineRunRequest) (*workbench.EngineRunResult, error) {
		calls++
		got = req
		return &workbench.EngineRunResult{
			RunID: "run-r107-cli", SessionID: "sess-r107-cli", Outcome: workbench.EngineRunCompleted,
			State: "finished", Steps: 3, Finished: true, Final: "done",
			MainMergeStatus: "merged", MainMergeSHA: "0123456789abcdef0123456789abcdef01234567",
		}, nil
	})
	var out, errBuf bytes.Buffer
	code := run([]string{"run", "-dir", dir, "-role", "analyst", "-prompt", "p", "-main", "auto"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("run -main auto exit = %d, want 0; out=%s err=%s", code, out.String(), errBuf.String())
	}
	if calls != 1 {
		t.Fatalf("RunEngineTurn hook 应调用 1 次，实际 %d", calls)
	}
	if got.MainMerge != "auto" {
		t.Fatalf("显式 -main auto 应原样传入 RunEngineTurn.MainMerge，实际 %q", got.MainMerge)
	}
	if got.WorkMerge != "manual" {
		t.Fatalf("-main auto 不应隐式改变 -work 默认 manual，实际 %q", got.WorkMerge)
	}
	if !strings.Contains(out.String(), "main-merge=merged sha=0123456789abcdef0123456789abcdef01234567") {
		t.Fatalf("completed 输出应打印真实 main merge 结果：%s", out.String())
	}
	if errBuf.Len() != 0 {
		t.Fatalf("completed 不应写 stderr：%s", errBuf.String())
	}
}

// TestR107CLIRunRejectsInvalidMainBeforeEngine 覆盖非法 -main 在打开 Engine 前 exit2 且零调用/stdout。
func TestR107CLIRunRejectsInvalidMainBeforeEngine(t *testing.T) {
	isolateCLIEnv(t)
	got := 0
	swapRunEngineTurn(t, func(ctx context.Context, req workbench.EngineRunRequest) (*workbench.EngineRunResult, error) {
		got++
		return &workbench.EngineRunResult{RunID: "should-not", SessionID: "should-not", Outcome: workbench.EngineRunCompleted, State: "finished", Steps: 1, Finished: true}, nil
	})
	dir := filepath.Join(t.TempDir(), "repo")
	validArgs := []string{"run", "-dir", dir, "-role", "analyst", "-prompt", "p"}
	for _, raw := range []string{"", "AUTO", " auto", "auto ", "main", "true"} {
		args := append(append([]string{}, validArgs...), "-main", raw)
		var out, errBuf bytes.Buffer
		code := run(args, &out, &errBuf)
		if code != 2 {
			t.Fatalf("非法 -main %q exit = %d, want 2; out=%s err=%s", raw, code, out.String(), errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "非法 -main") || !strings.Contains(errBuf.String(), "manual") || !strings.Contains(errBuf.String(), "auto") {
			t.Fatalf("非法 -main %q 错误应说明可选值：%s", raw, errBuf.String())
		}
		if out.Len() != 0 {
			t.Fatalf("非法 -main %q 不应有 stdout 结果：%q", raw, out.String())
		}
	}
	if got != 0 {
		t.Fatalf("非法 -main 不得启动 RunEngineTurn，实际调用 %d 次", got)
	}
}
