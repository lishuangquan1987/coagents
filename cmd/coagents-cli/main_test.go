package main

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestCLIHelpAndSubcommandFlags(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"-help"}, &out, &errBuf); code != 0 {
		t.Fatalf("-help exit code = %d, want 0; stderr=%s", code, errBuf.String())
	}
	for _, want := range []string{"scan", "probe", "run", "sessions", "doctor", "git init", "-dir"} {
		if want == "git init" {
			continue
		}
		if !strings.Contains(out.String(), want) {
			t.Fatalf("help text missing %q:\n%s", want, out.String())
		}
	}

	// 子命令 -h 同样返回 0。
	out.Reset()
	if code := run([]string{"scan", "-h"}, &out, &errBuf); code != 0 {
		t.Fatalf("scan -h exit = %d", code)
	}
	// 缺少必填参数必须非零退出，绝不触发真实模型。
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"run", "-dir", t.TempDir()}, &out, &errBuf); code == 0 {
		t.Fatal("run with missing role/prompt unexpectedly succeeded")
	}
	// probe 无 -path 返回参数错误。
	if code := run([]string{"probe"}, &out, &errBuf); code == 0 {
		t.Fatal("probe without -path unexpectedly succeeded")
	}
	// doctor 不触发模型，正常退出 0。
	out.Reset()
	if code := run([]string{"doctor"}, &out, &errBuf); code != 0 {
		t.Fatalf("doctor exit = %d, stderr=%s", code, errBuf.String())
	}
	// scan -skip 真实跳过且不写缓存。
	skipGlobal := t.TempDir()
	t.Setenv("COAGENTS_GLOBAL_DIR", skipGlobal)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"scan", "-skip"}, &out, &errBuf); code != 0 {
		t.Fatalf("scan -skip exit = %d, out=%s err=%s", code, out.String(), errBuf.String())
	}
	if _, err := os.Stat(skipGlobal + "/agents.json"); !os.IsNotExist(err) {
		t.Fatalf("scan -skip wrote agents.json cache: err=%v", err)
	}
	// 扫描手动不存在的路径：只读探测，不伪造可用，不崩溃。
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"scan", "-path", `C:\nonexistent\coagents-missing-cli-xyz.exe`, "-vendor", "dsh"}, &out, &errBuf); code != 0 {
		t.Fatalf("scan manual missing path exit = %d, stderr=%s", code, errBuf.String())
	}
	if strings.Contains(out.String(), "[available]") {
		t.Fatalf("missing manual path must not be reported available: %s", out.String())
	}
}

func TestCLIBinaryHelpExitZero(t *testing.T) {
	exe := t.TempDir() + "/coagents-cli-test.exe"
	build := exec.Command("go", "build", "-o", exe, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build cli failed: %v\n%s", err, out)
	}
	out, err := exec.Command(exe, "-help").CombinedOutput()
	if err != nil {
		t.Fatalf("binary -help failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "Coagents") {
		t.Fatalf("unexpected help output: %s", out)
	}
}
