package engine

import (
	"errors"
	"strings"
	"testing"
)

// TestAutoGitStripKnownWindowsNoise 锁定测试夹具对已登记 Windows git.exe 噪声的清洗：
// 成功命令的输出只删除噪声行，绝不得改写/截断真实 OID 或提交摘要。
func TestAutoGitStripKnownWindowsNoise(t *testing.T) {
	const oid = "5585a4038df5fa25a305411a6b9d4b686fa54de8"
	for _, tc := range []struct {
		name, in, want string
	}{
		{
			name: "r6016 appended after oid",
			in:   oid + "\r\n\r\nruntime error R6016\r\n- not enough space for thread data",
			want: oid,
		},
		{
			name: "noise before commit summary",
			in:   "runtime error R6016 - not enough space for thread data\r\n[main (root-commit) 1234567] base commit\r\n 1 file changed",
			want: "[main (root-commit) 1234567] base commit\n 1 file changed",
		},
		{
			name: "clean output unchanged",
			in:   "main\n" + oid,
			want: "main\n" + oid,
		},
	} {
		if got := autoGitStripNoise(tc.in); got != tc.want {
			t.Fatalf("%s: strip = %q, want %q", tc.name, got, tc.want)
		}
	}
	if autoGitNoisyText(oid) {
		t.Fatal("clean OID must not be classified as Windows git noise")
	}
	for _, s := range []string{"runtime error R6016", "not enough space for thread data", "exit status 0xe06d7363"} {
		if !autoGitNoisyText(s) {
			t.Fatalf("known Windows git noise %q must be recognized", s)
		}
	}
}

func TestT13RetryNoisyRetriesTransientKnownWindowsNoise(t *testing.T) {
	calls := 0
	t13RetryNoisy(t, "transient noise fixture", func() error {
		calls++
		if calls < 3 {
			return errors.New("git worktree add failed: exit status 0xe06d7363")
		}
		return nil
	})
	if calls != 3 {
		t.Fatalf("已知 Windows Git 瞬态噪声应重试直至成功，实际调用 %d 次", calls)
	}
}

// 非噪声错误必须第一次就失败：重试只会掩盖真实的分支/worktree/Git 错误。
func TestT13RetryNoisyFailsImmediatelyOnNonNoiseError(t *testing.T) {
	calls := 0
	err := t13RetryNoisyErr("non-noise fixture", func() error {
		calls++
		return errors.New("git worktree add failed: exit status 128")
	})
	if err == nil {
		t.Fatal("非噪声错误不得被吞掉")
	}
	if calls != 1 {
		t.Fatalf("非噪声错误应立即失败，实际调用 %d 次", calls)
	}
	if got, want := err.Error(), "non-noise fixture: git worktree add failed: exit status 128"; got != want {
		t.Fatalf("非噪声错误文案 = %q, want %q", got, want)
	}
}

// 已登记噪声重试前先遇到真实错误时，不得继续重试到上限。
func TestT13RetryNoisyStopsOnRealErrorAfterNoise(t *testing.T) {
	calls := 0
	err := t13RetryNoisyErr("mixed fixture", func() error {
		calls++
		if calls == 1 {
			return errors.New("runtime error R6016 - not enough space for thread data")
		}
		return errors.New("git worktree add failed: exit status 128")
	})
	if err == nil || !strings.Contains(err.Error(), "exit status 128") {
		t.Fatalf("噪声后的真实错误应原样返回，实际 err=%v", err)
	}
	if calls != 2 {
		t.Fatalf("遇到真实错误后应停止重试，实际调用 %d 次", calls)
	}
	if strings.Contains(err.Error(), "failed after retries") {
		t.Fatalf("真实错误不得被报成重试耗尽: %v", err)
	}
}

// 已登记噪声连续出现时最多尝试 4 次，耗尽后返回明确的重试耗尽错误。
func TestT13RetryNoisyFailsAfterFourNoiseAttempts(t *testing.T) {
	calls := 0
	noise := errors.New("git worktree add failed: exit status 0xe06d7363")
	err := t13RetryNoisyErr("persistent noise fixture", func() error {
		calls++
		return noise
	})
	if err == nil {
		t.Fatal("持续噪声耗尽后必须返回错误")
	}
	if calls != 4 {
		t.Fatalf("持续噪声应恰好尝试 4 次，实际调用 %d 次", calls)
	}
	if !strings.Contains(err.Error(), "persistent noise fixture failed after retries (Windows git noise persists):") || !errors.Is(err, noise) {
		t.Fatalf("重试耗尽错误应包含说明与最后错误，实际 err=%v", err)
	}
}
