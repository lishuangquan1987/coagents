package proc_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent/proc"
	"coagents/internal/testkit"
)

func mustHelperArgv(t *testing.T, mode string) []string {
	t.Helper()
	bin, err := testkit.HelperBinary()
	if err != nil {
		t.Fatal(err)
	}
	return testkit.HelperArgvFor(bin, mode)
}

func TestReadLargeEventAndSeparateStderr(t *testing.T) {
	ex, err := proc.Start(context.Background(), "", nil, mustHelperArgv(t, "bounded-streams")...)
	if err != nil {
		t.Fatal(err)
	}
	exitErr, out := ex.Wait()
	if exitErr != nil {
		t.Fatalf("helper exited with error: %v", exitErr)
	}
	if !strings.HasSuffix(string(out.Stderr.Data), "stderr-tail-marker") {
		t.Fatalf("stderr tail not observed: %d stderr bytes, tail=%q", len(out.Stderr.Data), tail(out.Stderr.Data, 32))
	}
	lines := strings.Split(strings.TrimRight(string(out.Stdout.Data), "\n"), "\n")
	if len(lines) != 2 || len(out.Stdout.Data) <= 2*1024*1024 {
		t.Fatalf("expected 2 large JSON events >2MiB total on stdout, got lines=%d bytes=%d", len(lines), len(out.Stdout.Data))
	}
	if !strings.Contains(lines[0], `"seq":0`) || !strings.Contains(lines[1], `"seq":1`) || out.Stdout.LimitErr != nil {
		t.Fatalf("large stdout events truncated or out of order: first=%d last=%d limitErr=%v", len(lines[0]), len(lines[1]), out.Stdout.LimitErr)
	}
	// 验证单条 >1 MiB 行不被 stream.ReadLine 默认限制截断：单独跑大帧 helper 或直接验证 ReadLine。
	large := strings.Repeat("汉", 400_000) + "\nTAIL\n"
	l1, err := proc.ReadLine(strings.NewReader(large), 2<<20)
	if err != nil || len(l1.Bytes) != 1_200_000 {
		t.Fatalf("ReadLine truncated >1MiB line: bytes=%d err=%v", len(l1.Bytes), err)
	}
	l2, err := proc.ReadLine(l1.Remainder, 2<<20)
	if err != nil || string(l2.Bytes) != "TAIL" {
		t.Fatalf("ReadLine remainder broken: %q %v", l2.Bytes, err)
	}
}

func TestCancelReapsOwnedProcessTree(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pids.txt")
	ready := filepath.Join(t.TempDir(), "ready")
	env := testkit.HelperEnv(os.Environ(), "COAGENTS_PID_FILE="+pidFile, "COAGENTS_READY="+ready)
	ex, err := proc.Start(context.Background(), "", env, mustHelperArgv(t, "hold-tree")...)
	if err != nil {
		t.Fatal(err)
	}
	// 等 helper 真正拉起孙进程并写好 ready。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(ready); err == nil && strings.Contains(string(b), "ready") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("helper did not record pids: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected parent and grandchild pids, got %q", string(b))
	}
	if err := ex.Cancel(); err != nil {
		t.Fatalf("cancel failed to confirm owned tree reap: %v", err)
	}
	facts := ex.StopFacts()
	if !facts.ProcessTreeReaped {
		t.Fatalf("ProcessTreeReaped not set after confirmed cancel: %+v", facts)
	}
	// StopFacts 必须对工具/副作用/范围保持未证实（进程回收不证明外部副作用停）。
	if facts.ProvenStopped() {
		t.Fatalf("process reap alone proved full stop: %+v", facts)
	}
	// 核对记录的孙进程 PID 确实已不存在（结合句柄内 ActiveProcesses==0 与无残留进程）。
	lastPID, _ := strconv.Atoi(strings.TrimSpace(lines[len(lines)-1]))
	if proc.ProcessAliveForTest(lastPID) {
		t.Fatalf("grandchild PID %d is still running after tree cancel", lastPID)
	}
}

func TestDirectChildExitIsNotToolOrEffectStop(t *testing.T) {
	dir := t.TempDir()
	side := filepath.Join(dir, "effect.txt")
	pidFile := filepath.Join(dir, "pids.txt")
	env := testkit.HelperEnv(os.Environ(), "COAGENTS_SIDE_EFFECT="+side, "COAGENTS_PID_FILE="+pidFile)
	ex, err := proc.Start(context.Background(), dir, env, mustHelperArgv(t, "unknown-side-effect")...)
	if err != nil {
		t.Fatal(err)
	}
	// 父进程直接 os.Exit(0) 退出，但遗留的孙进程仍在睡眠、副作用文件已经写出。
	exitErr, _ := ex.Wait()
	if exitErr != nil {
		t.Fatalf("direct child exit 0 expected, got %v", exitErr)
	}
	facts := ex.StopFacts()
	// 直接子进程已退出，但孙进程仍在跑、外部副作用未证明停止：ProcessTreeReaped 与 ProvenStopped 必须为 false。
	if facts.ProcessTreeReaped || facts.ProvenStopped() {
		t.Fatalf("direct child exit was mistaken for tree/tool/effect stop: %+v", facts)
	}
	marker, _ := proc.ActivityMarker(side)
	if !marker {
		t.Fatal("external marker written by helper not found")
	}
	// 收尾清理本次测试起的孤儿孙进程（在 t.Cleanup 注册，不依赖它证明规则）。
	t.Cleanup(func() {
		if b, err := os.ReadFile(pidFile); err == nil {
			for _, s := range strings.Split(strings.TrimSpace(string(b)), "\n") {
				pid, _ := strconv.Atoi(strings.TrimSpace(s))
				if pid > 0 {
					_ = proc.KillTestPID(pid)
				}
			}
		}
	})
}

func TestUnknownScopeKeepsTombstone(t *testing.T) {
	// 走真实进程执行拿 StopFacts，再叠加未闭合写域 tombstone。
	ex, err := proc.Start(context.Background(), "", nil, mustHelperArgv(t, "bounded-streams")...)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = ex.Wait()
	facts := ex.StopFacts()
	scope := "deps:external-effect"
	proc.ExcludeScope(&facts, scope)
	if facts.ProvenStopped() {
		t.Fatal("unknown scope tombstone was ignored by ProvenStopped")
	}
	// 追加其它 scope 或再次写入同一 scope 都不会清掉原有 tombstone。
	proc.ExcludeScope(&facts, scope)
	proc.ExcludeScope(&facts, "deps:other")
	found := false
	for _, s := range facts.UnknownScopes {
		if s == scope {
			found = true
		}
	}
	if !found || !slices.Contains(facts.UnknownScopes, "deps:other") {
		t.Fatalf("existing tombstone was dropped or mutated: %+v", facts.UnknownScopes)
	}
}

func tail(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	return b[len(b)-n:]
}
