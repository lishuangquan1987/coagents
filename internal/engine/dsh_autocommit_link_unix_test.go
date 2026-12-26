//go:build !windows

package engine

import (
	"os"
	"testing"
)

// makeAutoCommitLink 用目录符号链接构造仓库路径别名（macOS 的 /var → /private/var 也属此类）。
func makeAutoCommitLink(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory symlink unavailable in this environment: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Remove(link)
	})
}
