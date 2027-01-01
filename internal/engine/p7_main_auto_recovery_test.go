package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/store"
)

// TestR107AutoMainRecoveryAfterPassPersisted 模拟崩溃窗口：session 冻结为 main=auto、全部包已发布且权威终验
// pass 已落盘，但 main 合回尚未执行（进程在合并前退出）。首进程用包内测试钩子跳过自动合回（不写结果/不触
// 主分支），关闭重开同一数据根后 startup 必须补执行一次合回；主分支真实前进、不重复执行/自动 Finished。
func TestR107AutoMainRecoveryAfterPassPersisted(t *testing.T) {
	const runID = "run-r107-main-recovery"
	f := startR107MainAutoFixture(t, runID, r107PlanWithTwoPackages(true), r107PassScript(), "auto", func(e *Engine) {
		e.autoMainMergeTestHook = func(st *RunState) bool { return st != nil && st.ID == runID }
	})
	rr := p58WaitFinalVerdict(t, f, runID, "pass")
	if rr.NeedsHuman || rr.FinalVerdictOverall != "pass" || rr.FinalVerdictDigest == "" {
		t.Fatalf("恢复窗口构造失败，终验未合法 pass: needsHuman=%v overall=%q reason=%q", rr.NeedsHuman, rr.FinalVerdictOverall, rr.Reason)
	}
	if got := r107MainHead(t, f.env.repo); got != f.env.base {
		t.Fatalf("首进程跳过 main 合回时主分支不应前进: got=%s base=%s", got, f.env.base)
	}
	stateBefore := r107PersistedRunFields(t, f.st, runID)
	if got := r107StringField(t, stateBefore, "mainMergeStatus"); got != "" {
		t.Fatalf("崩溃窗口构造：首进程跳过合回时不得已有 mainMergeStatus，实际 %q", got)
	}
	if got := r107StringField(t, stateBefore, "mainBaseHead"); got != f.env.base {
		t.Fatalf("崩溃窗口构造：run 应已记录原主 HEAD %s，实际 %q", f.env.base, got)
	}
	if ev := r107MainEvents(t, f.st, runID); len(ev) != 0 {
		t.Fatalf("崩溃窗口构造：首进程不应写 main merge 事件: %+v", ev)
	}
	root := f.st.Root()
	if err := f.e.Close(); err != nil {
		t.Fatalf("close first engine: %v", err)
	}
	if err := f.st.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	e2, err := NewEngine(Config{Store: st2, Runner: NoopRunner{}, MaxRounds: 3})
	if err != nil {
		_ = st2.Close()
		t.Fatalf("reopen engine: %v", err)
	}
	t.Cleanup(func() {
		_ = e2.Close()
		_ = st2.Close()
	})
	mainRefFile := filepath.Join(f.env.repo, ".git", "refs", "heads", "main")
	waitCond(t, 30*time.Second, "recovered auto main merge", func() bool {
		b, rerr := os.ReadFile(mainRefFile)
		return rerr == nil && strings.TrimSpace(string(b)) != f.env.base
	})
	rr2 := e2.Projection().Runs[runID]
	if rr2.NeedsHuman || rr2.FinalVerdictOverall != "pass" || rr2.Finished {
		t.Fatalf("恢复补执行 main=auto 后应 pass、未 Finished、非 needs-human: needsHuman=%v overall=%q reason=%q finished=%v", rr2.NeedsHuman, rr2.FinalVerdictOverall, rr2.Reason, rr2.Finished)
	}
	if got := r107MainHead(t, f.env.repo); got == f.env.base {
		t.Fatalf("恢复后主分支必须真实前进: got=%s base=%s", got, f.env.base)
	}
	for _, rel := range []string{"src/a.txt", "src/b.txt"} {
		if _, err := os.Stat(filepath.Join(f.env.repo, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("恢复后主 checkout 未出现 %s: %v", rel, err)
		}
	}
	ev := r107MainEvents(t, st2, runID)
	if len(ev) != 1 {
		t.Fatalf("恢复补执行应恰好一条 main merge 审计事件，实际 %d", len(ev))
	}
	state := r107PersistedRunFields(t, st2, runID)
	if got := r107StringField(t, state, "mainMergeStatus"); got != PublishMerged {
		t.Fatalf("恢复补执行后 mainMergeStatus 应为 %q，实际 %q", PublishMerged, got)
	}
	if got := r107StringField(t, state, "mainMergeSha"); got != r107MainHead(t, f.env.repo) {
		t.Fatalf("恢复补执行后 mainMergeSha 应为主分支真实 HEAD %s，实际 %q", r107MainHead(t, f.env.repo), got)
	}
}

// TestR107AutoMainRecoveryMissingSessionNeedsHuman 覆盖崩溃窗口的另一失败面：终验 pass 已落盘但自动合回前
// 退出，重开时会话文件缺失。replay 不得静默跳过（M-2 修正）：应与终验当场路径一致，记录 needs-human + 原因 +
// 确定性 feed + 恰一条 refused merge 审计事件，主分支保持 base、不合并、不 Finished。
func TestR107AutoMainRecoveryMissingSessionNeedsHuman(t *testing.T) {
	const runID = "run-r107-main-missing-session"
	f := startR107MainAutoFixture(t, runID, r107PlanWithTwoPackages(true), r107PassScript(), "auto", func(e *Engine) {
		e.autoMainMergeTestHook = func(st *RunState) bool { return st != nil && st.ID == runID }
	})
	rr := p58WaitFinalVerdict(t, f, runID, "pass")
	if rr.NeedsHuman || rr.FinalVerdictOverall != "pass" || rr.FinalVerdictDigest == "" {
		t.Fatalf("缺会话恢复窗口构造失败: needsHuman=%v overall=%q reason=%q", rr.NeedsHuman, rr.FinalVerdictOverall, rr.Reason)
	}
	if got := r107MainHead(t, f.env.repo); got != f.env.base {
		t.Fatalf("首进程跳过 main 合回时主分支不应前进: got=%s base=%s", got, f.env.base)
	}
	root := f.st.Root()
	if err := f.e.Close(); err != nil {
		t.Fatalf("close first engine: %v", err)
	}
	if err := f.st.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}
	// 模拟会话文件丢失/损坏的恢复输入：只删 sessions/<sid>.json，不动 run 的 pass 状态与权威 verdict 副本。
	sessPath := filepath.Join(root, "sessions", f.sid+".json")
	if err := os.Remove(sessPath); err != nil {
		t.Fatalf("remove persisted session %s: %v", sessPath, err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	e2, err := NewEngine(Config{Store: st2, Runner: NoopRunner{}, MaxRounds: 3})
	if err != nil {
		_ = st2.Close()
		t.Fatalf("reopen engine: %v", err)
	}
	t.Cleanup(func() {
		_ = e2.Close()
		_ = st2.Close()
	})
	rr2 := e2.Projection().Runs[runID]
	if !rr2.NeedsHuman || rr2.MainMergeStatus != PublishNeedsHuman || rr2.MainMergeSHA != "" || rr2.Finished {
		t.Fatalf("会话缺失的崩溃窗口必须交 needs-human（不静默跳过/不合并/不 Finished）: needsHuman=%v status=%q sha=%q overall=%q finished=%v reason=%q",
			rr2.NeedsHuman, rr2.MainMergeStatus, rr2.MainMergeSHA, rr2.FinalVerdictOverall, rr2.Finished, rr2.Reason)
	}
	if !strings.Contains(rr2.Reason, "缺少冻结会话") || !strings.Contains(rr2.Reason, "main=auto") {
		t.Fatalf("needs-human 原因应说明缺少冻结会话导致 main=auto 未执行，实际 %q", rr2.Reason)
	}
	if got := r107MainHead(t, f.env.repo); got != f.env.base {
		t.Fatalf("会话缺失时不得合并主分支: got=%s base=%s", got, f.env.base)
	}
	ev := r107MainEvents(t, st2, runID)
	if len(ev) != 1 || !strings.Contains(ev[0].Body, "refused") {
		t.Fatalf("会话缺失的 main=auto 失败应恰一条 refused merge 审计事件，实际 %+v", ev)
	}
	if feeds := p58FeedMessages(t, e2, runID, "main=auto 未完成"); len(feeds) != 1 {
		t.Fatalf("会话缺失的 main=auto 失败应恰好一条确定性 main-merge system feed，实际 %d: %+v", len(feeds), feeds)
	}
	state := r107PersistedRunFields(t, st2, runID)
	if got := r107StringField(t, state, "mainMergeStatus"); got != PublishNeedsHuman {
		t.Fatalf("持久化 mainMergeStatus 应为 %q，实际 %q", PublishNeedsHuman, got)
	}
}
