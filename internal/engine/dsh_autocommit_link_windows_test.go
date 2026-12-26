//go:build windows

package engine

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// makeAutoCommitLink 用真实 Windows 目录 junction（mklink /J）构造仓库路径别名。
func makeAutoCommitLink(t *testing.T, link, target string) {
	t.Helper()
	if _, err := os.Lstat(link); err == nil {
		t.Fatalf("link path already exists: %s", link)
	}
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("mklink /J unavailable in this environment: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	t.Cleanup(func() {
		// 只删 junction 本身；不要递归进入目标仓库。
		_ = exec.Command("cmd", "/c", "rmdir", link).Run()
	})
	// Lstat 对 junction 可能报告为符号链接/重解析条目（IsDir=false），只确认该路径已存在。
	if _, statErr := os.Lstat(link); statErr != nil {
		t.Fatalf("junction was not created: %s (%v)", link, statErr)
	}
}
