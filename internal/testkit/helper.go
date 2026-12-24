package testkit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestHelperProcess is invoked by proc tests; it runs real child processes,
// never substitutes for an installed agent CLI or a model.

// HelperProcess runs the fixture protocol when TestHelperProcess is explicitly selected.
func HelperProcess(_ *testing.T) {
	helperProcess()
}

func helperProcess() {
	mode := os.Getenv("COAGENTS_HELPER_MODE")
	if i := indexArg(os.Args, "--"); i >= 0 && i+1 < len(os.Args) {
		mode = os.Args[i+1]
	}
	switch mode {
	case "record-pid":
		record(os.Getenv("COAGENTS_PID_FILE"), fmt.Sprintf("%d\n", os.Getpid()))
	case "hold-tree":
		runTree(false)
	case "exit-family":
		runTree(true)
	case "bounded-streams":
		for i := 0; i < 2; i++ {
			writeEvent(i)
		}
		if _, err := os.Stderr.WriteString(strings.Repeat("E", 128) + "stderr-tail-marker"); err != nil {
			os.Exit(3)
		}
	case "tree-member":
		// 不能用 select{}：测试二进制里全部 goroutine 阻塞会触发 Go 死锁检测器
		// 直接崩溃进程，使「孙进程存活」断言与进程退出竞速。定时器让运行时
		// 保持存活，进程只在被显式回收（Job Object/kill）时退出。
		for {
			time.Sleep(time.Hour)
		}
	case "unknown-side-effect":
		release := os.Getenv("COAGENTS_RELEASE")
		record(release, "started")
		// 子进程持有 stdout；父进程在读完标记后立即退出，不清理子进程。
		child := ownCommand("hold-output")
		child.Stdout, child.Stderr = nil, nil
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		record(os.Getenv("COAGENTS_PID_FILE"), fmt.Sprintf("%d\n%d\n", child.Process.Pid, os.Getpid()))
		record(os.Getenv("COAGENTS_SIDE_EFFECT"), "written-externally")
		record(release, "parent-exiting")
		os.Exit(0)
	case "hold-output":
		time.Sleep(time.Minute)
	case "wait-for-file":
		for {
			if _, err := os.Stat(os.Getenv("COAGENTS_RELEASE")); err == nil {
				os.Exit(0)
			}
			time.Sleep(10 * time.Millisecond)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown helper mode %q\n", mode)
		os.Exit(2)
	}
	os.Exit(0)
}

func runTree(parentExits bool) {
	record(os.Getenv("COAGENTS_PID_FILE"), fmt.Sprintf("%d\n", os.Getpid()))
	child := ownCommand("tree-member")
	if err := child.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	record(os.Getenv("COAGENTS_PID_FILE"), fmt.Sprintf("%d\n", child.Process.Pid))
	if parentExits {
		record(os.Getenv("COAGENTS_READY"), "ready")
		os.Exit(0)
	}
	fmt.Fprintln(os.Stdout, "tree-started")
	record(os.Getenv("COAGENTS_READY"), "ready")
	select {}
}

func ownCommand(mode string) *exec.Cmd {
	var cmd *exec.Cmd
	if mode == "tree-member" {
		cmd = exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "--", "tree-member")
	} else {
		cmd = exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
	}
	cmd.Env = append(os.Environ(), "COAGENTS_TEST_HELPER=1", "COAGENTS_HELPER_MODE="+mode)
	return cmd
}

func record(path, value string) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	_, err = f.WriteString(value + "\n")
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

func indexArg(args []string, want string) int {
	for i, arg := range args {
		if arg == want {
			return i
		}
	}
	return -1
}

// BoundedStreamsFixture lines carry both decoded text and its exact raw line.
type BoundedStreamsFixture struct {
	Seq        int    `json:"seq"`
	Payload    string `json:"payload"`
	PayloadSHA string `json:"payloadSha256"`
	Last       bool   `json:"last"`
}

func writeEvent(seq int) {
	payload := strings.Repeat("汉", 358_000)
	digest := sha256.Sum256([]byte(payload))
	evidence, err := json.Marshal(BoundedStreamsFixture{Seq: seq, Payload: payload, PayloadSHA: hex.EncodeToString(digest[:]), Last: true})
	if err != nil || len(evidence) <= 1024*1024 {
		os.Exit(2)
	}
	if _, err := os.Stdout.Write(append(evidence, '\n')); err != nil {
		os.Exit(2)
	}
}
