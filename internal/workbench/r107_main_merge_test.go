package workbench_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/ui"
)

// TestR107MainMergeBackendDraftAndFreeze 覆盖 R107 CLI/Backend 直传主分支合并模式：
// 草稿 set-main-merge auto 保持旧 work 语义、非法矩阵零副作用、提交时冻结 composite merge 文本；
// 冻结后 set-main-merge 返回 ErrFrozenSession、显式 submit-input MainMerge 被拒且零新 run/Runner。
func TestR107MainMergeBackendDraftAndFreeze(t *testing.T) {
	t.Run("draft main auto with default work manual freezes composite and rejects after frozen", func(t *testing.T) {
		f, b, hits := p52WorkMergeEnv(t)
		p52OpenWorkMergeDraft(t, f, b)
		if err := b.Submit(ui.Command{Kind: "set-main-merge", MainMerge: "auto"}); err != nil {
			t.Fatalf("set-main-merge auto: %v", err)
		}
		// 非法矩阵必须在草稿阶段明确拒绝且保留已选的 auto；随后提交仍冻结 composite 证明未被改写。
		for _, raw := range []string{"AUTO", " auto", "auto ", "manual ", "main", "true"} {
			if err := b.Submit(ui.Command{Kind: "set-main-merge", MainMerge: raw}); err == nil ||
				!strings.Contains(err.Error(), "非法 main 合并模式") {
				t.Fatalf("非法 set-main-merge %q 应被明确拒绝并说明可选值：%v", raw, err)
			}
		}
		if err := b.Submit(ui.Command{Kind: "submit-input", Text: "main auto 草稿首轮"}); err != nil {
			t.Fatalf("set-main-merge auto 草稿 submit-input: %v", err)
		}
		ep := f.eng.Projection()
		sess, ok := ep.Sessions["ws-1"]
		if !ok || !sess.Frozen || sess.Merge != "manual" || sess.FrozenRules.Merge != "work=manual,main=auto" {
			t.Fatalf("草稿 main=auto + work=manual 提交后应冻结 work=manual,main=auto（SessionState.Merge 仍 work=manual）：%+v", sess)
		}
		runID, run := p2CurrentRun(t, f, "ws-1")
		if run.Merge != "manual" {
			t.Fatalf("run.Merge 仍应只记录 work 模式 manual，实际 %q", run.Merge)
		}
		p52WaitInitialDone(t, f, "ws-1")
		if got := hits.Load(); got != 1 {
			t.Fatalf("首轮应恰好调用 Runner 1 次，实际 %d", got)
		}
		// 冻结后 set-main-merge 必须 ErrFrozenSession；显式 submit-input MainMerge 仍被拒且零新 run/Runner。
		beforeEngine := f.eng.Projection()
		beforeProj := b.Projection()
		beforeRuns := len(beforeEngine.Runs)
		beforeHits := hits.Load()
		err := b.Submit(ui.Command{Kind: "set-main-merge", SessionID: "ws-1", MainMerge: "manual"})
		if !errors.Is(err, ui.ErrFrozenSession) {
			t.Fatalf("冻结会话 set-main-merge 应返回 ErrFrozenSession：%v", err)
		}
		err = b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "续聊不改主分支合并模式", MainMerge: "manual"})
		if err == nil || !strings.Contains(err.Error(), "已冻结") || !strings.Contains(err.Error(), "主分支合并模式") {
			t.Fatalf("冻结后显式 submit-input MainMerge 应拒绝并说明：%v", err)
		}
		if got := f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
			t.Fatalf("冻结后主分支合并模式拒绝不得改 Engine：before=%+v after=%+v", beforeEngine, got)
		}
		if got := b.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("冻结后主分支合并模式拒绝不得改投影：before=%+v after=%+v", beforeProj, got)
		}
		if got := len(f.eng.Projection().Runs); got != beforeRuns {
			t.Fatalf("冻结后拒绝不得新增 run：before=%d after=%d", beforeRuns, got)
		}
		if got := hits.Load(); got != beforeHits {
			t.Fatalf("冻结后拒绝不得调用 Runner：before=%d after=%d", beforeHits, got)
		}
		_ = runID
	})

	t.Run("explicit submit-input work auto main auto freezes composite", func(t *testing.T) {
		f, b, hits := p52WorkMergeEnv(t)
		p52OpenWorkMergeDraft(t, f, b)
		// 模拟 CLI -work auto -main auto 直传：不经草稿 setter，两个显式字段同时生效。
		if err := b.Submit(ui.Command{Kind: "submit-input", Text: "显式 main auto + work auto", WorkMerge: "auto", MainMerge: "auto"}); err != nil {
			t.Fatalf("显式 submit-input WorkMerge=auto MainMerge=auto: %v", err)
		}
		sess := f.eng.Projection().Sessions["ws-1"]
		if !sess.Frozen || sess.Merge != "auto" || sess.FrozenRules.Merge != "work=auto,main=auto" {
			t.Fatalf("显式 work=auto,main=auto 应冻结 composite merge 文本：%+v", sess)
		}
		if _, run := p2CurrentRun(t, f, "ws-1"); run.Merge != "auto" {
			t.Fatalf("run.Merge 仍应只记录 work 模式 auto，实际 %q", run.Merge)
		}
		p52WaitInitialDone(t, f, "ws-1")
		if got := hits.Load(); got != 1 {
			t.Fatalf("显式 auto/auto 首轮应恰好调用 Runner 1 次，实际 %d", got)
		}
	})

	t.Run("invalid explicit and draft main modes are rejected before freeze", func(t *testing.T) {
		for _, raw := range []string{"AUTO", " auto", "auto ", "true", "main"} {
			f, b, hits := p52WorkMergeEnv(t)
			p52OpenWorkMergeDraft(t, f, b)
			beforeEngine := f.eng.Projection()
			beforeProj := b.Projection()
			err := b.Submit(ui.Command{Kind: "submit-input", Text: "非法 main", MainMerge: raw})
			if err == nil || !strings.Contains(err.Error(), "非法 main 合并模式") {
				t.Fatalf("非法 submit-input MainMerge %q 应拒绝说明可选值：%v", raw, err)
			}
			if got := f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
				t.Fatalf("非法 MainMerge %q 不得改 Engine", raw)
			}
			if got := b.Projection(); !reflect.DeepEqual(beforeProj, got) {
				t.Fatalf("非法 MainMerge %q 不得改投影/草稿", raw)
			}
			if hits.Load() != 0 {
				t.Fatalf("非法 MainMerge %q 不得调用 Runner，实际 %d", raw, hits.Load())
			}
			if err := b.Submit(ui.Command{Kind: "set-main-merge", MainMerge: "manual"}); err != nil {
				t.Fatalf("非法提交后草稿仍可用 set-main-merge manual：%v", err)
			}
		}
	})

	t.Run("new draft defaults main manual and open-workspace stays legacy", func(t *testing.T) {
		f, b, hits := p52WorkMergeEnv(t)
		p52OpenWorkMergeDraft(t, f, b)
		if err := b.Submit(ui.Command{Kind: "submit-input", Text: "默认 main manual"}); err != nil {
			t.Fatalf("默认草稿 submit-input: %v", err)
		}
		sess := f.eng.Projection().Sessions["ws-1"]
		if sess.Merge != "manual" || sess.FrozenRules.Merge != "manual" {
			t.Fatalf("默认（未 opt-in main）应保持旧 merge 文本 manual，实际 %q/%q", sess.Merge, sess.FrozenRules.Merge)
		}
		p52WaitInitialDone(t, f, "ws-1")
		if hits.Load() != 1 {
			t.Fatalf("默认草稿应调用 Runner 1 次，实际 %d", hits.Load())
		}
	})
}
