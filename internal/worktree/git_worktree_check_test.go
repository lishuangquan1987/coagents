package worktree

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

type p57ProbeResult struct {
	stdout string
	stderr string
	err    error
}

// p57ExitError 生成真实 *exec.ExitError（cmd.exe on Windows / sh elsewhere），供确定性 exit 128 与
// 非 128 退出分类测试使用。
func p57ExitError(t *testing.T, code int) *exec.ExitError {
	t.Helper()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd.exe", "/c", fmt.Sprintf("exit %d", code))
	} else {
		cmd = exec.Command("sh", "-c", fmt.Sprintf("exit %d", code))
	}
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("构造 ExitError(code=%d) 失败：%v", code, err)
	}
	if exitErr.ExitCode() != code {
		t.Fatalf("构造 ExitError 退出码=%d，want %d", exitErr.ExitCode(), code)
	}
	return exitErr
}

// p57InstallProbe 替换包级 probe/sleep 并登记恢复；返回调用次数与 sleep 记录（同一 goroutine 读取）。
func p57InstallProbe(t *testing.T, wantPath string, seq []p57ProbeResult) (*int, *[]time.Duration) {
	t.Helper()
	origProbe, origSleep := gitWorktreeProbe, gitWorktreeRetrySleep
	t.Cleanup(func() {
		gitWorktreeProbe = origProbe
		gitWorktreeRetrySleep = origSleep
	})
	calls := 0
	sleeps := []time.Duration{}
	gitWorktreeProbe = func(path string) (string, string, error) {
		if path != wantPath {
			t.Errorf("probe path=%q，want %q", path, wantPath)
		}
		if calls >= len(seq) {
			t.Fatalf("probe 被调用第 %d 次，超过预期序列长度 %d", calls+1, len(seq))
		}
		r := seq[calls]
		calls++
		return r.stdout, r.stderr, r.err
	}
	gitWorktreeRetrySleep = func(d time.Duration) {
		sleeps = append(sleeps, d)
	}
	return &calls, &sleeps
}

// TestP57GitWorktreeCheckMatrix 覆盖共享校验的确定性/瞬态分类、stdout/stderr 分离、噪声容忍与 3 次退避。
// 全部注入 probe/sleep，无需真实等待；每个子测清理恢复包级变量，禁止 t.Parallel。
func TestP57GitWorktreeCheckMatrix(t *testing.T) {
	const path = `E:\P57 Worktree Path\repo`
	probeCmd := newGitWorktreeProbeCommand(path)
	wantArgs := []string{"git", "-C", path, "rev-parse", "--is-inside-work-tree"}
	if !reflect.DeepEqual(probeCmd.Args, wantArgs) {
		t.Fatalf("probe Args=%v，want %v", probeCmd.Args, wantArgs)
	}
	foundOptionalLocks := false
	for _, kv := range probeCmd.Env {
		if kv == "GIT_OPTIONAL_LOCKS=0" {
			foundOptionalLocks = true
			break
		}
	}
	if !foundOptionalLocks {
		t.Fatalf("probe Env 应含 GIT_OPTIONAL_LOCKS=0：%v", probeCmd.Env)
	}

	t.Run("first true succeeds", func(t *testing.T) {
		calls, sleeps := p57InstallProbe(t, path, []p57ProbeResult{{stdout: "true\n"}})
		if err := CheckGitWorktree(path); err != nil {
			t.Fatalf("首次 true 应成功：%v", err)
		}
		if *calls != 1 || len(*sleeps) != 0 {
			t.Fatalf("首次 true 应只调用 1 次且不 sleep：calls=%d sleeps=%v", *calls, *sleeps)
		}
	})

	t.Run("true with stderr noise succeeds", func(t *testing.T) {
		calls, sleeps := p57InstallProbe(t, path, []p57ProbeResult{{
			stdout: "true\n", stderr: "R6016: runtime warning on stderr; not an answer\n",
		}})
		if err := CheckGitWorktree(path); err != nil {
			t.Fatalf("stdout true 且 stderr 有噪声应成功：%v", err)
		}
		if *calls != 1 || len(*sleeps) != 0 {
			t.Fatalf("stderr 噪声不应触发重试：calls=%d sleeps=%v", *calls, *sleeps)
		}
	})

	t.Run("stdout noise line plus true succeeds", func(t *testing.T) {
		calls, sleeps := p57InstallProbe(t, path, []p57ProbeResult{{
			stdout: "WARNING: stdout noise before answer\n  true  \r\n", stderr: "also noisy\n",
		}})
		if err := CheckGitWorktree(path); err != nil {
			t.Fatalf("按行匹配 stdout true 应成功：%v", err)
		}
		if *calls != 1 || len(*sleeps) != 0 {
			t.Fatalf("噪声行+true 应首次成功：calls=%d sleeps=%v", *calls, *sleeps)
		}
	})

	t.Run("launch error then true retries once", func(t *testing.T) {
		launchErr := errors.New("fork/exec git: error launching git: p57 transient R6016")
		calls, sleeps := p57InstallProbe(t, path, []p57ProbeResult{
			{err: launchErr},
			{stdout: "true\n"},
		})
		if err := CheckGitWorktree(path); err != nil {
			t.Fatalf("launch error 后第二次 true 应成功：%v", err)
		}
		if *calls != 2 {
			t.Fatalf("launch error 后成功应调用 2 次，实际 %d", *calls)
		}
		if want := []time.Duration{100 * time.Millisecond}; !reflect.DeepEqual(*sleeps, want) {
			t.Fatalf("重试 sleep 记录=%v，want %v", *sleeps, want)
		}
	})

	t.Run("non-128 exit then true retries", func(t *testing.T) {
		exit1 := p57ExitError(t, 1)
		calls, sleeps := p57InstallProbe(t, path, []p57ProbeResult{
			{stderr: "fatal: transient process exit", err: exit1},
			{stdout: "true\n"},
		})
		if err := CheckGitWorktree(path); err != nil {
			t.Fatalf("exit1 后第二次 true 应成功：%v", err)
		}
		if *calls != 2 {
			t.Fatalf("非 128 退出后成功应调用 2 次，实际 %d", *calls)
		}
		if want := []time.Duration{100 * time.Millisecond}; !reflect.DeepEqual(*sleeps, want) {
			t.Fatalf("非 128 退出的 sleep 记录=%v，want %v", *sleeps, want)
		}
	})

	t.Run("persistent generic error exhausts as check failed", func(t *testing.T) {
		persistent := errors.New("fork/exec git: p57 persistent launch failure")
		seq := []p57ProbeResult{
			{stdout: "persistent stdout-noise", stderr: "persistent stderr-noise", err: persistent},
			{stdout: "persistent stdout-noise", stderr: "persistent stderr-noise", err: persistent},
			{stdout: "persistent stdout-noise", stderr: "persistent stderr-noise", err: persistent},
		}
		calls, sleeps := p57InstallProbe(t, path, seq)
		err := CheckGitWorktree(path)
		if !errors.Is(err, ErrGitCheckFailed) {
			t.Fatalf("3 次通用失败应为 ErrGitCheckFailed：%v", err)
		}
		if errors.Is(err, ErrNotGitWorktree) {
			t.Fatalf("启动/执行失败不得误判为 ErrNotGitWorktree：%v", err)
		}
		if *calls != 3 {
			t.Fatalf("持久失败应尝试 3 次，实际 %d", *calls)
		}
		if want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}; !reflect.DeepEqual(*sleeps, want) {
			t.Fatalf("退避应记录 [100ms 200ms]，实际 %v", *sleeps)
		}
		msg := err.Error()
		for _, want := range []string{path, "3 次尝试", persistent.Error(), "persistent stderr-noise", "persistent stdout-noise"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("ErrGitCheckFailed 文案缺少 %q：%q", want, msg)
			}
		}
	})

	t.Run("exit 128 immediate not git", func(t *testing.T) {
		calls, sleeps := p57InstallProbe(t, path, []p57ProbeResult{{
			stderr: "fatal: not a git repository (or any of the parent directories): .git",
			err:    p57ExitError(t, 128),
		}})
		err := CheckGitWorktree(path)
		if !errors.Is(err, ErrNotGitWorktree) || errors.Is(err, ErrGitCheckFailed) {
			t.Fatalf("exit128 应为 ErrNotGitWorktree 且非 ErrGitCheckFailed：%v", err)
		}
		if *calls != 1 || len(*sleeps) != 0 {
			t.Fatalf("exit128 应仅 1 次且不 sleep：calls=%d sleeps=%v", *calls, *sleeps)
		}
		if !strings.Contains(err.Error(), path) {
			t.Fatalf("ErrNotGitWorktree 文案应含 path：%q", err.Error())
		}
	})

	t.Run("nil error false immediate not git", func(t *testing.T) {
		calls, sleeps := p57InstallProbe(t, path, []p57ProbeResult{{stdout: "  false \r\n"}})
		err := CheckGitWorktree(path)
		if !errors.Is(err, ErrNotGitWorktree) || errors.Is(err, ErrGitCheckFailed) {
			t.Fatalf("stdout false 应为 ErrNotGitWorktree 且非 ErrGitCheckFailed：%v", err)
		}
		if *calls != 1 || len(*sleeps) != 0 {
			t.Fatalf("stdout false 应仅 1 次且不 sleep：calls=%d sleeps=%v", *calls, *sleeps)
		}
	})

	t.Run("nil error empty or weird stdout exhausts as check failed", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			stdout string
		}{
			{"empty", ""},
			{"weird garbage", "unexpected p57 stdout noise\nstill no answer\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				seq := []p57ProbeResult{
					{stdout: tc.stdout, stderr: "p57 empty/weird stderr"},
					{stdout: tc.stdout, stderr: "p57 empty/weird stderr"},
					{stdout: tc.stdout, stderr: "p57 empty/weird stderr"},
				}
				calls, sleeps := p57InstallProbe(t, path, seq)
				err := CheckGitWorktree(path)
				if !errors.Is(err, ErrGitCheckFailed) || errors.Is(err, ErrNotGitWorktree) {
					t.Fatalf("err nil 且 stdout 空/怪应耗尽为 ErrGitCheckFailed（非 ErrNotGit）：%v", err)
				}
				if *calls != 3 {
					t.Fatalf("空/怪输出应尝试 3 次，实际 %d", *calls)
				}
				if want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}; !reflect.DeepEqual(*sleeps, want) {
					t.Fatalf("空/怪输出退避=%v，want %v", *sleeps, want)
				}
				if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "3 次尝试") {
					t.Fatalf("ErrGitCheckFailed 应含 path/3 次尝试：%q", err.Error())
				}
			})
		}
	})

	t.Run("transient then exit128 returns not git after retry", func(t *testing.T) {
		calls, sleeps := p57InstallProbe(t, path, []p57ProbeResult{
			{err: errors.New("p57 transient launch error before deterministic answer")},
			{stderr: "fatal: not a git repository", err: p57ExitError(t, 128)},
		})
		err := CheckGitWorktree(path)
		if !errors.Is(err, ErrNotGitWorktree) || errors.Is(err, ErrGitCheckFailed) {
			t.Fatalf("瞬态后 exit128 应确定性 ErrNotGitWorktree：%v", err)
		}
		if *calls != 2 {
			t.Fatalf("瞬态后 exit128 应调用 2 次，实际 %d", *calls)
		}
		if want := []time.Duration{100 * time.Millisecond}; !reflect.DeepEqual(*sleeps, want) {
			t.Fatalf("瞬态后 exit128 sleep=%v，want %v", *sleeps, want)
		}
	})

	t.Run("weird stdout then true succeeds after retry", func(t *testing.T) {
		calls, sleeps := p57InstallProbe(t, path, []p57ProbeResult{
			{stdout: "p57 weird stdout\n", stderr: "stderr noise"},
			{stdout: "true\n"},
		})
		if err := CheckGitWorktree(path); err != nil {
			t.Fatalf("怪输出后第二次 true 应成功：%v", err)
		}
		if *calls != 2 {
			t.Fatalf("怪输出后成功应调用 2 次，实际 %d", *calls)
		}
		if want := []time.Duration{100 * time.Millisecond}; !reflect.DeepEqual(*sleeps, want) {
			t.Fatalf("怪输出后成功 sleep=%v，want %v", *sleeps, want)
		}
	})
}

// TestP57GitWorktreeRealGitSmoke 是可选但已加入的真实 git 基础冒烟：真实 init 的仓库通过，
// 普通临时目录确定性 ErrNotGitWorktree；它验证默认 probe 的 stdout/stderr 分离与环境配置。
func TestP57GitWorktreeRealGitSmoke(t *testing.T) {
	repo := t.TempDir()
	cmd := exec.Command("git", "init", repo)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init 临时仓库失败：%v\n%s", err, out)
	}
	if err := CheckGitWorktree(repo); err != nil {
		t.Fatalf("真实 git init 仓库应通过 CheckGitWorktree：%v", err)
	}
	plain := t.TempDir()
	err := CheckGitWorktree(plain)
	if !errors.Is(err, ErrNotGitWorktree) || errors.Is(err, ErrGitCheckFailed) {
		t.Fatalf("普通临时目录应为确定性 ErrNotGitWorktree：%v", err)
	}
}
