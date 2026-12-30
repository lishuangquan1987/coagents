package engine

import (
	"errors"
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
