//go:build windows

package proc_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent/proc"
	"coagents/internal/testkit"
)

// TestGrandchildProcessReapedTargetOS 在 Windows 上用 Job Object 实测孙进程随取消被回收。
func TestGrandchildProcessReapedTargetOS(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pids.txt")
	ready := filepath.Join(dir, "ready")
	bin, err := testkit.HelperBinary()
	if err != nil {
		t.Fatal(err)
	}
	env := testkit.HelperEnv(os.Environ(), "COAGENTS_PID_FILE="+pidFile, "COAGENTS_READY="+ready)
	ex, err := proc.Start(context.Background(), dir, env, testkit.HelperArgvFor(bin, "hold-tree")...)
	if err != nil {
		t.Fatal(err)
	}
	waitForFileText(t, ready, "ready")
	pids := readPIDs(t, pidFile)
	if len(pids) < 2 {
		t.Fatalf("expected parent and grandchild PIDs, got %v", pids)
	}
	grandchild := pids[len(pids)-1]
	if !proc.ProcessAliveForTest(grandchild) {
		t.Fatalf("grandchild %d was not alive before cancel", grandchild)
	}
	if err := ex.Cancel(); err != nil {
		t.Fatalf("Cancel did not confirm tree reap: %v", err)
	}
	if proc.ProcessAliveForTest(grandchild) {
		t.Fatalf("grandchild %d survived Job Object cancellation", grandchild)
	}
	facts := ex.StopFacts()
	if !facts.ProcessTreeReaped {
		t.Fatalf("ProcessTreeReaped false after confirmed Job reap: %+v", facts)
	}
	if facts.ProvenStopped() {
		t.Fatal("external tool/effect scopes proved stopped by process reap alone")
	}
}

// TestUnknownWriterScopeCannotReleaseByParentExit 验证父进程退出但孙进程仍存活时，未证实写域不能被释放。
func TestUnknownWriterScopeCannotReleaseByParentExit(t *testing.T) {
	dir := t.TempDir()
	side := filepath.Join(dir, "side-effect.txt")
	pidFile := filepath.Join(dir, "pids.txt")
	bin, err := testkit.HelperBinary()
	if err != nil {
		t.Fatal(err)
	}
	env := testkit.HelperEnv(os.Environ(), "COAGENTS_SIDE_EFFECT="+side, "COAGENTS_PID_FILE="+pidFile)
	ex, err := proc.Start(context.Background(), dir, env, testkit.HelperArgvFor(bin, "unknown-side-effect")...)
	if err != nil {
		t.Fatal(err)
	}
	exitErr, _ := ex.Wait()
	if exitErr != nil {
		t.Fatalf("direct parent expected exit 0, got %v", exitErr)
	}
	pids := readPIDs(t, pidFile)
	orphan := pids[0]
	defer func() { _ = proc.KillTestPID(orphan) }()

	if !proc.ProcessAliveForTest(orphan) {
		t.Fatalf("expected orphan grandchild %d still alive after parent exit", orphan)
	}
	facts := ex.StopFacts()
	proc.ExcludeScope(&facts, "path:external-side-effect")
	if facts.ProcessTreeReaped {
		t.Fatal("ProcessTreeReaped true while grandchild process is still alive")
	}
	if facts.ProvenStopped() {
		t.Fatal("parent exit proved unknown writer scope stopped")
	}
	if ok, _ := proc.ActivityMarker(side); !ok {
		t.Fatal("expected side-effect artifact written by parent")
	}
	// 显式回收遗留孙进程后，进程树标志才可被更新核验（外部副作用仍 unknown）。
	_ = proc.KillTestPID(orphan)
}

func waitForFileText(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("file %s did not contain %q before timeout", path, want)
}

func readPIDs(t *testing.T, path string) []int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []int
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pid, err := strconv.Atoi(line)
		if err == nil {
			out = append(out, pid)
		}
	}
	return out
}
