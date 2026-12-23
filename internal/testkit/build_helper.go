package testkit

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
)

var (
	helperOnce sync.Once
	helperDir  string
	helperPath string
	helperErr  error
)

// CleanupHelper 删除测试辅助二进制所在临时目录，供调用方 TestMain 在 m.Run 后调用。
func CleanupHelper() {
	if helperDir != "" {
		_ = os.RemoveAll(helperDir)
	}
}

// HelperBinary 编译并返回带 coagents_test_helper 标签的专用测试辅助二进制路径。
// 只在测试代码中调用；结果进程与当前测试二进制相互独立，不污染主包测试列表。
func HelperBinary() (string, error) {
	helperOnce.Do(func() {
		dir, err := os.MkdirTemp("", "coagents-test-helper-*")
		if err != nil {
			helperErr = err
			return
		}
		helperDir = dir
		name := "helper.test.exe"
		if runtime.GOOS != "windows" {
			name = "helper.test"
		}
		out := filepath.Join(dir, name)
		// 定位本仓库的 internal/testkit 目录作为 go test -c 工作目录。
		_, selfFile, _, _ := runtime.Caller(0)
		pkgDir := filepath.Dir(selfFile)
		cmd := exec.Command("go", "test", "-c", "-tags=coagents_test_helper", "-o", out, ".")
		cmd.Dir = pkgDir
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOTOOLCHAIN=local")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			helperErr = fmt.Errorf("build testkit helper binary: %w (%s)", err, stderr.String())
			return
		}
		helperPath = out
	})
	return helperPath, helperErr
}

// HelperArgvFor 返回使用独立 helper 二进制运行指定模式的完整 argv。
func HelperArgvFor(bin, mode string) []string {
	return []string{bin, "-test.run=^TestHelperProcess$", "--", mode}
}
