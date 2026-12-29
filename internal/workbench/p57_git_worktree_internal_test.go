package workbench

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/ui"
	"coagents/internal/worktree"
)

func p57InstallGitWorktreeCheckFn(t *testing.T, fn func(string) error) {
	t.Helper()
	orig := gitWorktreeCheckFn
	gitWorktreeCheckFn = fn
	t.Cleanup(func() { gitWorktreeCheckFn = orig })
}

func p57TransientGitCheckErr(path string) error {
	return fmt.Errorf("%w: %s（3 次尝试：err=launch error P57 R6016；stderr=p57 transient stderr-noise；stdout=<空>）",
		worktree.ErrGitCheckFailed, path)
}

// TestP57GitWorktreeInternalValidateAndBackendSubmit 覆盖 workbench internal 薄包装 validateWorkspaceDir：
// 瞬态 ErrGitCheckFailed → “无法校验 Git 工作区/未修改任何状态/重试”且不含非 Git/git init 文案；
// 确定性 ErrNotGitWorktree → 旧“非 Git 工作区/git init”文案且不含“无法校验”；hook nil → nil；
// 不存在目录在 hook 前失败且不调用 Git 校验。另验证真实 Backend.Submit(open-workspace) 瞬态/确定性
// 错误分类且 Projection/本地状态 DeepEqual 不变（不改状态、不自动 git init）。
func TestP57GitWorktreeInternalValidateAndBackendSubmit(t *testing.T) {
	t.Run("validate transient check failure", func(t *testing.T) {
		dir := t.TempDir()
		calls := 0
		p57InstallGitWorktreeCheckFn(t, func(path string) error {
			calls++
			if path != dir {
				t.Errorf("checkGitWorktree path=%q，want %q", path, dir)
			}
			return p57TransientGitCheckErr(dir)
		})
		err := validateWorkspaceDir(dir)
		if err == nil {
			t.Fatal("瞬态无法校验时 validateWorkspaceDir 应返回 error")
		}
		if calls != 1 {
			t.Fatalf("Git 校验入口应恰调用 1 次：%d", calls)
		}
		msg := err.Error()
		for _, want := range []string{"workbench: 无法校验 Git 工作区", dir, "未修改任何状态",
			"请重试或检查 Git 是否可用", "3 次尝试", "launch error P57 R6016"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("瞬态 error 缺少 %q：%q", want, msg)
			}
		}
		for _, misleading := range []string{"非 Git 工作区", "git init", "不会代为执行 git init"} {
			if strings.Contains(msg, misleading) {
				t.Fatalf("瞬态 error 不得含误导 %q：%q", misleading, msg)
			}
		}
	})

	t.Run("validate deterministic not git", func(t *testing.T) {
		dir := t.TempDir()
		calls := 0
		p57InstallGitWorktreeCheckFn(t, func(path string) error {
			calls++
			if path != dir {
				t.Errorf("checkGitWorktree path=%q，want %q", path, dir)
			}
			return fmt.Errorf("%w: %s", worktree.ErrNotGitWorktree, dir)
		})
		err := validateWorkspaceDir(dir)
		if err == nil {
			t.Fatal("确定性非 Git 时 validateWorkspaceDir 应返回 error")
		}
		if calls != 1 {
			t.Fatalf("Git 校验入口应恰调用 1 次：%d", calls)
		}
		msg := err.Error()
		for _, want := range []string{"workbench: 非 Git 工作区", dir, "git init", "不会代为执行 git init"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("确定性非 Git error 缺少 %q：%q", want, msg)
			}
		}
		if strings.Contains(msg, "无法校验 Git 工作区") || strings.Contains(msg, "未修改任何状态") {
			t.Fatalf("确定性非 Git error 不得含无法校验/未修改状态文案：%q", msg)
		}
	})

	t.Run("validate nil passes through", func(t *testing.T) {
		dir := t.TempDir()
		calls := 0
		p57InstallGitWorktreeCheckFn(t, func(path string) error {
			calls++
			if path != dir {
				t.Errorf("checkGitWorktree path=%q，want %q", path, dir)
			}
			return nil
		})
		if err := validateWorkspaceDir(dir); err != nil {
			t.Fatalf("校验通过时 validateWorkspaceDir 应 nil：%v", err)
		}
		if calls != 1 {
			t.Fatalf("校验通过应恰调用 1 次：%d", calls)
		}
	})

	t.Run("missing dir fails before calling git check", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "p57-missing-dir")
		calls := 0
		p57InstallGitWorktreeCheckFn(t, func(string) error {
			calls++
			return nil
		})
		err := validateWorkspaceDir(missing)
		if err == nil || !strings.Contains(err.Error(), "workbench: 目录不存在或不可访问") ||
			!strings.Contains(err.Error(), missing) {
			t.Fatalf("不存在目录应在 Stat 阶段报错并含路径：%v", err)
		}
		if calls != 0 {
			t.Fatalf("不存在目录不得调用 Git 校验 hook，实际 %d 次", calls)
		}
	})

	t.Run("backend submit failed checks leave projection unchanged", func(t *testing.T) {
		b, _, _, _, _ := newCacheTestBackend(t)
		dir := t.TempDir()
		before := b.Projection()
		p57InstallGitWorktreeCheckFn(t, func(path string) error {
			if path != dir {
				t.Errorf("Backend checkGitWorktree path=%q，want %q", path, dir)
			}
			return p57TransientGitCheckErr(dir)
		})
		err := b.Submit(ui.Command{Kind: "open-workspace", Workspace: dir})
		if err == nil {
			t.Fatal("Backend Submit 瞬态无法校验应返回 error")
		}
		for _, want := range []string{"workbench: 无法校验 Git 工作区", dir, "未修改任何状态", "launch error P57 R6016"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("Backend Submit 瞬态 error 缺少 %q：%v", want, err)
			}
		}
		if strings.Contains(err.Error(), "非 Git 工作区") || strings.Contains(err.Error(), "git init") {
			t.Fatalf("Backend Submit 瞬态 error 不得含非 Git/git init：%v", err)
		}
		afterTransient := b.Projection()
		if !reflect.DeepEqual(before, afterTransient) {
			t.Fatalf("Backend Submit 瞬态失败不得改本地/投影状态：\nbefore=%+v\nafter=%+v", before, afterTransient)
		}

		// 复用同一 Backend，验证确定性非 Git 同样零状态变化（轮换 hook；前一个 hook 仍在 t.Cleanup 栈中）。
		p57InstallGitWorktreeCheckFn(t, func(path string) error {
			if path != dir {
				t.Errorf("Backend checkGitWorktree path=%q，want %q", path, dir)
			}
			return fmt.Errorf("%w: %s", worktree.ErrNotGitWorktree, dir)
		})
		err = b.Submit(ui.Command{Kind: "open-workspace", Workspace: dir})
		if err == nil {
			t.Fatal("Backend Submit 确定性非 Git 应返回 error")
		}
		for _, want := range []string{"workbench: 非 Git 工作区", dir, "git init"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("Backend Submit 确定性 error 缺少 %q：%v", want, err)
			}
		}
		if strings.Contains(err.Error(), "无法校验 Git 工作区") {
			t.Fatalf("Backend Submit 确定性 error 不得含无法校验：%v", err)
		}
		afterDeterministic := b.Projection()
		if !reflect.DeepEqual(before, afterDeterministic) {
			t.Fatalf("Backend Submit 确定性失败不得改本地/投影状态：\nbefore=%+v\nafter=%+v", before, afterDeterministic)
		}
		// 两轮失败后仍没有创建草稿/工作区或 .git。
		if len(afterDeterministic.Workspaces) != len(before.Workspaces) {
			t.Fatalf("失败 open-workspace 不得追加 Workspaces：before=%v after=%v", before.Workspaces, afterDeterministic.Workspaces)
		}
		if _, statErr := os.Stat(filepath.Join(dir, ".git")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("失败的 open-workspace 不得自动 git init：stat .git err=%v", statErr)
		}
	})
}
