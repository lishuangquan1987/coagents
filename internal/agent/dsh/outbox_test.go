package dsh

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
)

// TestReadOnlyOutboxRootRunsInMemberOutbox 验证只读 outbox 根模式：DSH 进程 cwd 恰为成员 outbox、
// 使用显式 workspace-write preset，且运行目录说明把 outbox/<file> 映射为当前目录 <file>。
func TestReadOnlyOutboxRootRunsInMemberOutbox(t *testing.T) {
	exe := fakeCLIPath(t)
	rec := t.TempDir()
	env := newFakeEnv(t, "echo-stdin")
	env["COAGENTS_FAKE_DSH_RECORD"] = rec
	applyEnv(t, env)

	repo := t.TempDir()
	d := NewDriver(Config{
		EntryPath:          exe,
		PermissionModes:    map[string]string{"read-only": "read-only", "workspace-write": "workspace-write"},
		ReadOnlyOutboxRoot: true,
	})
	req := agent.Request{
		Cwd: repo, MemberID: "analyst.analyst", Prompt: "请产出规格与计划", Approval: "never", Sandbox: "read-only",
		Role: agent.RoleSpec{
			Prompt:  "ROLE: 写 outbox/spec.md 与 outbox/plan.json",
			Sandbox: "read-only", Owns: []string{"outbox/spec.md", "outbox/plan.json"},
		},
	}
	res, err := d.Run(context.Background(), req, nil)
	if err != nil || res.Err != nil || res.ExitCode != 0 {
		t.Fatalf("Run failed: err=%v res=%+v", err, res)
	}

	wantCwd := filepath.Join(repo, ".coagents", "outbox", "analyst.analyst")
	if fi, err := os.Stat(wantCwd); err != nil || !fi.IsDir() {
		t.Fatalf("member outbox working root was not created: %s (%v)", wantCwd, err)
	}
	runs := runArgvCalls(t, rec)
	if len(runs) != 1 {
		t.Fatalf("expected 1 headless run call, got %d: %q", len(runs), runs)
	}
	if !strings.HasPrefix(runs[0], "cwd="+wantCwd+"\n") {
		t.Fatalf("headless run cwd is not member outbox; record=%q want cwd=%q", runs[0], wantCwd)
	}
	if !strings.Contains(runs[0], "--permission-mode\x00workspace-write") {
		t.Fatalf("read-only outbox root must use explicit workspace-write preset (scoped to outbox cwd): %q", runs[0])
	}
	if strings.Contains(runs[0], "--permission-mode\x00read-only") {
		t.Fatalf("outbox root mode must not also pass read-only preset: %q", runs[0])
	}

	stdins := readStdinRecords(t, rec)
	if len(stdins) != 1 {
		t.Fatalf("expected 1 stdin prompt, got %d", len(stdins))
	}
	prompt := stdins[0]
	for _, want := range []string{
		"ROLE: 写 outbox/spec.md 与 outbox/plan.json",
		"只读成员运行目录",
		"当前工作目录是成员 outbox：" + wantCwd,
		"仓库根目录 " + repo + " 对你是只读的",
		"outbox/spec.md、outbox/plan.json",
		"直接写到当前目录的 spec.md、plan.json",
		"请产出规格与计划",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

// TestReadOnlyOutboxRootFailsClosedWithoutMapping 验证未显式映射 workspace-write 时绝不放宽：
// 不启动子进程，返回 ErrUnsupportedSandbox。
func TestReadOnlyOutboxRootFailsClosedWithoutMapping(t *testing.T) {
	exe := fakeCLIPath(t)
	rec := t.TempDir()
	env := newFakeEnv(t, "echo-stdin")
	env["COAGENTS_FAKE_DSH_RECORD"] = rec
	applyEnv(t, env)

	d := NewDriver(Config{
		EntryPath:          exe,
		PermissionModes:    map[string]string{"read-only": "read-only"},
		ReadOnlyOutboxRoot: true,
	})
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: t.TempDir(), MemberID: "analyst.analyst", Prompt: "x", Approval: "never", Sandbox: "read-only",
	}, nil)
	if err == nil && res.Err == nil {
		t.Fatal("missing workspace-write mapping must fail closed")
	}
	msg := errText(err, res)
	if !strings.Contains(msg, "workspace-write") {
		t.Fatalf("failure should name missing workspace-write mapping: %s", msg)
	}
	if runs := runArgvCalls(t, rec); len(runs) != 0 {
		t.Fatalf("must start no headless process before refusing: %q", runs)
	}
}

// TestReadOnlyOutboxRootRejectsUnsafeMemberID 验证成员 ID 不能通过路径分隔符/上跳逃出 outbox。
func TestReadOnlyOutboxRootRejectsUnsafeMemberID(t *testing.T) {
	exe := fakeCLIPath(t)
	rec := t.TempDir()
	env := newFakeEnv(t, "echo-stdin")
	env["COAGENTS_FAKE_DSH_RECORD"] = rec
	applyEnv(t, env)

	repo := t.TempDir()
	d := NewDriver(Config{
		EntryPath:          exe,
		PermissionModes:    map[string]string{"read-only": "read-only", "workspace-write": "workspace-write"},
		ReadOnlyOutboxRoot: true,
	})
	for _, member := range []string{"..", "../escape", `..\escape`, "a/b", "C:evil", ""} {
		res, err := d.Run(context.Background(), agent.Request{
			Cwd: repo, MemberID: member, Prompt: "x", Approval: "never", Sandbox: "read-only",
		}, nil)
		if err == nil && res.Err == nil {
			t.Fatalf("unsafe member id %q must be rejected", member)
		}
		if res.KnownNoWrites {
			t.Fatalf("unsafe member id %q: outbox 目录准备失败可能已创建目录，不得声称 KnownNoWrites: %+v", member, res)
		}
	}
	if runs := runArgvCalls(t, rec); len(runs) != 0 {
		t.Fatalf("unsafe member ids must not start headless process: %q", runs)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(repo), "escape")); err == nil {
		t.Fatal("unsafe member id created a directory outside the repo")
	}
}
