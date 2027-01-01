//go:build windows

package dsh

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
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

// TestReadOnlyOutboxRootJunctionFailureReportsKnownNoWritesUnknown 覆盖 R104 可选 M-2：outbox 根已部分 mkdir
// 后因 junction/重解析条目被拒时，RunWithFacts 必须显式保持 KnownNoWrites=false（保守 Unknown），且不得启动
// headless 模型进程。共享同一 Prepare 失败分支的非法 member 用例见 outbox_test.go。
func TestReadOnlyOutboxRootJunctionFailureReportsKnownNoWritesUnknown(t *testing.T) {
	exe := fakeCLIPath(t)
	env := newFakeEnv(t, "echo-stdin")
	rec := t.TempDir()
	env["COAGENTS_FAKE_DSH_RECORD"] = rec
	applyEnv(t, env)

	repo := t.TempDir()
	link := filepath.Join(repo, ".coagents", "outbox", "analyst.analyst")
	makeJunction(t, link, repo)
	d := NewDriver(Config{
		EntryPath:          exe,
		PermissionModes:    map[string]string{"read-only": "read-only", "workspace-write": "workspace-write"},
		ReadOnlyOutboxRoot: true,
	})
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: repo, MemberID: "analyst.analyst", Prompt: "x", Approval: "never", Sandbox: "read-only",
	}, nil)
	if err == nil && res.Err == nil {
		t.Fatalf("junction outbox 根必须被拒绝: res=%+v", res)
	}
	if res.KnownNoWrites {
		t.Fatalf("outbox Prepare 在部分 mkdir 后失败必须保持保守 Unknown: res=%+v err=%v", res, err)
	}
	if runs := runArgvCalls(t, rec); len(runs) != 0 {
		t.Fatalf("outbox 准备失败不得启动 headless 模型进程: %q", runs)
	}
}
