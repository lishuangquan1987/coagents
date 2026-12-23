//go:build darwin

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
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(ready); err == nil && strings.Contains(string(b), "ready") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	pids := darwinPIDs(t, pidFile)
	if len(pids) < 2 {
		t.Fatalf("expected parent and grandchild PIDs, got %v", pids)
	}
	if err := ex.Cancel(); err != nil {
		t.Fatalf("Cancel failed on macOS process group: %v", err)
	}
	if proc.ProcessAliveForTest(pids[len(pids)-1]) {
		t.Fatalf("grandchild %d still alive after macOS process group cancel", pids[len(pids)-1])
	}
	// macOS 上无法对脱离进程组的远程/daemon 副作用提供完整可观测范围，StopFacts 必须保守不证完全停止。
	if facts := ex.StopFacts(); facts.ProvenStopped() {
		t.Fatal("macOS process group reap must not claim full external effect stop")
	}
}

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
	if err, _ := ex.Wait(); err != nil {
		t.Fatal(err)
	}
	pids := darwinPIDs(t, pidFile)
	orphan := pids[0]
	defer func() { _ = proc.KillTestPID(orphan) }()
	facts := ex.StopFacts()
	if facts.ProcessTreeReaped || facts.ProvenStopped() {
		t.Fatalf("orphan grandchild still alive after parent exit: %+v", facts)
	}
}

func darwinPIDs(t *testing.T, path string) []int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []int
	for _, s := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if v, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			out = append(out, v)
		}
	}
	return out
}
