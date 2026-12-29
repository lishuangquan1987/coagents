package engine

import (
	"strings"
	"testing"

	"coagents/internal/agent"
)

// TestAutoCommitWriterChangesAllowsClaudeRestrictedWriter 验证 Claude restricted 写者（无 shell/Git）
// 的 owns 内真实改动由 Engine 自动提交到成员分支，提交消息披露 Claude 受限原因而非误称 DSH。
func TestAutoCommitWriterChangesAllowsClaudeRestrictedWriter(t *testing.T) {
	repo, base, wt := newAutoCommitMemberWorktree(t)
	autoWrite(t, wt, "src/a.txt", "updated by claude restricted\n")
	e := &Engine{}
	st := &RunState{ID: autoCommitRunID, BaseOID: base, Repo: repo, Cwd: repo}
	pkg := &PackageState{ID: "WP-1", Owns: []string{"src/a.txt"}}
	step := &Step{StepSpec: StepSpec{Worktree: wt, MemberID: agent.MemberID(autoCommitMember), Driver: acpClaudeDriverID}}
	if err := e.autoCommitWriterChanges(st, pkg, step); err != nil {
		t.Fatalf("Claude restricted writer auto-commit failed: %v", err)
	}
	newHead := strings.TrimSpace(autoGitOK(t, wt, "rev-parse", "HEAD"))
	if newHead == base {
		t.Fatal("Claude restricted writer should have been auto-committed")
	}
	if branch := strings.TrimSpace(autoGitOK(t, wt, "symbolic-ref", "--short", "HEAD")); branch != "coagents/"+autoCommitRunID+"/"+autoCommitMember {
		t.Fatalf("auto-commit must land on the member branch: %q", branch)
	}
	if got := strings.TrimSpace(autoGitOK(t, wt, "show", "--name-only", "--format=", "HEAD")); got != "src/a.txt" {
		t.Fatalf("Claude auto-commit must contain only owned file, got %q", got)
	}
	msg := strings.TrimSpace(autoGitOK(t, wt, "log", "-1", "--format=%s"))
	if !strings.Contains(msg, "WP-1") || !strings.Contains(msg, "auto-committed by coagents engine") ||
		!strings.Contains(msg, "Claude restricted writer has no shell/Git") {
		t.Fatalf("Claude auto-commit message not driver-accurate: %q", msg)
	}
	if strings.Contains(msg, "DSH sandbox") {
		t.Fatalf("Claude auto-commit message must not claim DSH sandbox: %q", msg)
	}
	if !strings.Contains(step.Reason, "Claude restricted 写者实际改动已由 Engine 自动提交") || !strings.Contains(step.Reason, "无 shell/Git") {
		t.Fatalf("Claude auto-commit should leave driver-accurate audit reason: %q", step.Reason)
	}
	if step.WriteState != WriteWritten {
		t.Fatalf("Engine-verified committed owns changes must mark WriteWritten for review dispatch, got %q", step.WriteState)
	}
	if mainHead := strings.TrimSpace(autoGitOK(t, repo, "rev-parse", "refs/heads/main")); mainHead != base {
		t.Fatalf("main branch must not move when auto-committing a member worktree: main=%s base=%s", mainHead, base)
	}
}

// TestAutoCommitWriterChangesClaudeReadOnlyAndUnsupportedDriversNoop 验证授权边界：只读 Claude 步骤和
// 其它驱动（acp-codex）绝不代提交，HEAD 与分支不动。
func TestAutoCommitWriterChangesClaudeReadOnlyAndUnsupportedDriversNoop(t *testing.T) {
	cases := []struct {
		name     string
		driver   string
		readOnly bool
		noWrite  bool
	}{
		{"claude_read_only", acpClaudeDriverID, true, false},
		{"unsupported_codex", "acp-codex", false, false},
		{"claude_clean_noop", acpClaudeDriverID, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, base, wt := newAutoCommitMemberWorktree(t)
			if !tc.noWrite {
				autoWrite(t, wt, "src/a.txt", "must not be auto-committed\n")
			}
			e := &Engine{}
			st := &RunState{ID: autoCommitRunID, BaseOID: base, Repo: repo, Cwd: repo}
			pkg := &PackageState{ID: "WP-1", Owns: []string{"src/a.txt"}}
			step := &Step{StepSpec: StepSpec{Worktree: wt, MemberID: agent.MemberID(autoCommitMember), Driver: tc.driver, ReadOnly: tc.readOnly}}
			if err := e.autoCommitWriterChanges(st, pkg, step); err != nil {
				t.Fatalf("no-op driver/path must not error: %v", err)
			}
			if head := strings.TrimSpace(autoGitOK(t, wt, "rev-parse", "HEAD")); head != base {
				t.Fatalf("must not auto-commit: HEAD=%s base=%s", head, base)
			}
			if step.Reason != "" {
				t.Fatalf("no-op must not leave auto-commit reason: %q", step.Reason)
			}
			if step.WriteState == WriteWritten {
				t.Fatalf("no-op must not mark WriteWritten: %q", step.WriteState)
			}
		})
	}
}

// TestWriterCommitGuidanceForClaudeRestricted 验证 Claude 受限写者收到无 shell/Git、直接写文件、
// Engine 代提交 owns 改动的指引；其它非授权驱动仍无指引。
func TestWriterCommitGuidanceForClaudeRestricted(t *testing.T) {
	sess := &SessionState{Bindings: map[string]MemberBinding{
		"coder.claude": {MemberID: "coder.claude", Driver: acpClaudeDriverID},
		"coder.codex":  {MemberID: "coder.codex", Driver: "acp-codex"},
	}}
	g := writerCommitGuidance(sess, agent.MemberID("coder.claude"))
	for _, want := range []string{
		"【Git 提交说明（Claude restricted 写者）】", "没有 shell/终端", "不要改写 `.git`", ".gitlocal",
		"auto-committed", "自动提交", "仅把 owns 内的真实改动",
	} {
		if !strings.Contains(g, want) {
			t.Fatalf("Claude writer guidance missing %q: %q", want, g)
		}
	}
	if strings.Contains(g, "【Git 提交说明（DSH") {
		t.Fatalf("Claude writer guidance must not reuse DSH heading: %q", g)
	}
	if got := writerCommitGuidance(sess, agent.MemberID("coder.codex")); got != "" {
		t.Fatalf("unsupported acp-codex binding must not receive guidance: %q", got)
	}
	if got := writerCommitGuidance(nil, agent.MemberID("coder.claude")); got != "" {
		t.Fatalf("nil session must not receive guidance: %q", got)
	}
}

// TestBuildPackagePromptIncludesClaudeWriterCommitGuidance 验证 P7 自动派包 prompt 接线：
// Claude restricted coder 实际收到的任务提示包含无 shell/Git、直接写文件、Engine 代提交 owns 的说明。
func TestBuildPackagePromptIncludesClaudeWriterCommitGuidance(t *testing.T) {
	base := p7BaseRoles([]string{"c1"}, []string{"r1"})
	sess := p7PromptSession(base)
	sess.Bindings["coder.c1"] = MemberBinding{MemberID: "coder.c1", AgentID: "inst-c1", Driver: acpClaudeDriverID}
	wp := agent.WorkPackage{ID: "WP-C", Goal: "Claude 写者提交引导", Owns: []string{"src/c.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"}
	prompt := buildPackagePrompt(sess, wp, "coder.c1")
	for _, want := range []string{
		"【Git 提交说明（Claude restricted 写者）】",
		"没有 shell/终端",
		"不要改写 `.git` 文件、不要创建 `.gitlocal`",
		"Engine 会在本次交付后，仅把 owns 内的真实改动自动提交到你的成员分支",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("Claude package prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "【Git 提交说明（DSH") {
		t.Fatalf("Claude package prompt must not contain DSH guidance:\n%s", prompt)
	}
}
