package discovery_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"coagents/internal/agent/discovery"
)

func TestCollectCandidatesSourcesDedupAndStableOrder(t *testing.T) {
	tmp := t.TempDir()
	c1 := discovery.Candidate{ID: "dsh-1", Vendor: "dsh", DriverID: "dsh-native", Path: filepath.Join(tmp, "dsh.exe"), Source: "path"}
	c2 := discovery.Candidate{ID: "dsh-2", Vendor: "dsh", DriverID: "dsh-native", Path: filepath.Join(tmp, ".", "dsh.exe"), Source: "machine-path"}
	c3 := discovery.Candidate{ID: "codex-1", Vendor: "codex", DriverID: "acp-codex", Path: filepath.Join(tmp, "codex.exe"), Source: "path"}
	got := discovery.MergeCandidates([]discovery.Candidate{c3, c1, c2})
	if len(got) != 2 {
		t.Fatalf("expected deduplicated candidates by driver+path, got %d: %+v", len(got), got)
	}
	// 稳定枚举序：先按 vendor 稳定序（dsh, claude, codex, reasonix）再按路径，与输入顺序无关。
	got2 := discovery.MergeCandidates([]discovery.Candidate{c1, c3, c2})
	if got[0].ID != got2[0].ID || got[1].ID != got2[1].ID {
		t.Fatalf("candidate order not stable: %+v vs %+v", got, got2)
	}
}

func TestCollectSystemCandidatesHonorsContextAndSkipsMissing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	// 注入不返回的登录 shell 命令路径测试超时跳过，不卡死发现层。
	cands, sources := discovery.CollectCandidatesWith(ctx, discovery.SourceOptions{
		EnvPath:   `C:\nonexistent-a;` + t.TempDir(),
		ExtraDirs: []string{filepath.Join(t.TempDir(), "missing-dir")},
		LoginShellPath: func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		},
		IncludeLoginShell: true,
	})
	for _, c := range cands {
		if filepath.Base(c.Path) != "dsh.exe" && c.Vendor != "dsh" {
			t.Fatalf("unexpected candidate from nonexistent dirs: %+v", c)
		}
	}
	_ = sources
}
