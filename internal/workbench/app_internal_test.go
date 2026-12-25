package workbench

import (
	"path/filepath"
	"testing"
)

// TestEngineDataDirNameByGOOS 锁定设计 §14.1 的目录大小写：Windows/macOS 为 Coagents，Linux/类 Unix 为
// 小写 coagents（engine 子目录恒为 engine）。DefaultEngineDataRoot 只调用该规则，不改写用户目录。
func TestEngineDataDirNameByGOOS(t *testing.T) {
	cases := []struct {
		goos string
		want string
	}{
		{"windows", "Coagents"},
		{"darwin", "Coagents"},
		{"linux", "coagents"},
		{"freebsd", "coagents"},
	}
	for _, tc := range cases {
		got := engineDataDirName(tc.goos)
		if got != tc.want {
			t.Fatalf("engineDataDirName(%q) = %q, want %q", tc.goos, got, tc.want)
		}
		if path := filepath.Join("base", got, "engine"); path != filepath.Join("base", tc.want, "engine") {
			t.Fatalf("engine 数据根拼装错误：%q", path)
		}
	}
}
