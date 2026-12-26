//go:build windows

package dsh

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func makeJunction(t *testing.T, link, target string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("cmd", "/c", "mklink", "/J", link, target)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("mklink /J unavailable in this environment: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	t.Cleanup(func() {
		// 只删 reparse point 本身；不要递归进入 junction 目标。
		_ = exec.Command("cmd", "/c", "rmdir", link).Run()
	})
}

// TestReadOnlyOutboxRootRejectsWindowsJunctionRedirect 验证 junction（os.Lstat 非 symlink 形态）
// 不能把 outbox 根重定向到仓库根/其他成员/仓库外；且拒绝前不得沿重定向先在目标创建目录。
func TestReadOnlyOutboxRootRejectsWindowsJunctionRedirect(t *testing.T) {
	t.Run("member_junction_to_repo_root", func(t *testing.T) {
		repo := t.TempDir()
		link := filepath.Join(repo, ".coagents", "outbox", "analyst.analyst")
		makeJunction(t, link, repo)
		if _, _, err := prepareReadOnlyOutboxRoot(repo, "analyst.analyst", []string{"outbox/spec.md"}); err == nil {
			t.Fatal("junction to repository root must be rejected")
		}
	})

	t.Run("member_junction_to_other_member", func(t *testing.T) {
		repo := t.TempDir()
		other := filepath.Join(repo, ".coagents", "outbox", "reviewer.reviewer")
		if err := os.MkdirAll(other, 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(repo, ".coagents", "outbox", "analyst.analyst")
		makeJunction(t, link, other)
		if _, _, err := prepareReadOnlyOutboxRoot(repo, "analyst.analyst", []string{"outbox/spec.md"}); err == nil {
			t.Fatal("junction to another member outbox must be rejected")
		}
	})

	t.Run("coagents_junction_to_outside_does_not_create_outside_dirs", func(t *testing.T) {
		repo := t.TempDir()
		outside := t.TempDir()
		link := filepath.Join(repo, ".coagents")
		makeJunction(t, link, outside)
		if _, _, err := prepareReadOnlyOutboxRoot(repo, "analyst.analyst", []string{"outbox/spec.md"}); err == nil {
			t.Fatal("junction at .coagents must be rejected")
		}
		if _, err := os.Stat(filepath.Join(outside, "outbox", "analyst.analyst")); !os.IsNotExist(err) {
			t.Fatalf("rejected junction must not leave a directory created in the redirect target: %v", err)
		}
	})

	t.Run("outbox_junction_to_outside", func(t *testing.T) {
		repo := t.TempDir()
		outside := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repo, ".coagents"), 0o755); err != nil {
			t.Fatal(err)
		}
		makeJunction(t, filepath.Join(repo, ".coagents", "outbox"), outside)
		if _, _, err := prepareReadOnlyOutboxRoot(repo, "analyst.analyst", []string{"outbox/spec.md"}); err == nil {
			t.Fatal("junction at .coagents/outbox must be rejected")
		}
		if _, err := os.Stat(filepath.Join(outside, "analyst.analyst")); !os.IsNotExist(err) {
			t.Fatalf("rejected junction must not create member dir outside repo: %v", err)
		}
	})
}
