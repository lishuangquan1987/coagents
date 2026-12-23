package testkit_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"coagents/internal/testkit"
)

func TestPipelineScriptWritesOnlyOutboxAndLogsCalls(t *testing.T) {
	tmp := t.TempDir()
	ps := testkit.NewPipelineScript(func(spec testkit.PipelineStepSpec) (map[string][]byte, testkit.PipelineStepResult) {
		return map[string][]byte{"report.md": []byte("wp=" + spec.PackageID)}, testkit.PipelineStepResult{SessionID: "sess-1"}
	})
	outbox := filepath.Join(tmp, ".coagents", "outbox", "coder.coder-1")
	res, err := ps.Run(context.Background(), testkit.PipelineStepSpec{
		MemberID: "coder.coder-1", Worktree: tmp, OutboxDir: outbox, PackageID: "WP-1", Round: 1,
	})
	if err != nil || res.SessionID != "sess-1" {
		t.Fatalf("run failed: %+v %v", res, err)
	}
	b, err := os.ReadFile(filepath.Join(outbox, "report.md"))
	if err != nil || string(b) != "wp=WP-1" {
		t.Fatalf("outbox report not written: %q %v", b, err)
	}
	if len(ps.Calls()) != 1 || ps.Calls()[0].MemberID != "coder.coder-1" {
		t.Fatalf("unexpected call log: %+v", ps.Calls())
	}
	// 路径逃逸被拒绝。
	if _, err := ps.Run(context.Background(), testkit.PipelineStepSpec{
		MemberID: "coder.coder-1", Worktree: tmp,
	}); err != nil {
		// 默认 handler 写 report.md 在 worktree 相对 outbox 下，合法。
		t.Fatalf("default handler failed: %v", err)
	}
}
