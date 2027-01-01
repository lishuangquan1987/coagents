package workbench_test

import (
	"testing"

	"coagents/internal/ui"
)

// TestR116MainMergeBackendProjectionDraftAndFrozen 验证真实 Backend 投影向 M3 暴露主分支合回模式：
// 草稿默认 manual；set-main-merge auto 只改 MainMerge（WorkMerge 仍 manual、零 Runner）；
// 首条 submit-input 冻结后投影 MainMerge 从 FrozenRules.Merge 解析为 auto、WorkMerge 仍 manual，
// 且会话的 SessionState.Merge 仍只保存 work 模式（主分支语义不变）。
func TestR116MainMergeBackendProjectionDraftAndFrozen(t *testing.T) {
	f, b, hits := p52WorkMergeEnv(t)
	p52OpenWorkMergeDraft(t, f, b)

	d := p2FindSession(t, b.Projection(), "ws-1")
	if d.Frozen || d.WorkMerge != "manual" || d.MainMerge != "manual" {
		t.Fatalf("open-workspace 草稿投影应 WorkMerge=manual/MainMerge=manual/未冻结：%+v", d)
	}
	if err := b.Submit(ui.Command{Kind: "set-main-merge", MainMerge: "auto"}); err != nil {
		t.Fatalf("set-main-merge auto: %v", err)
	}
	d = p2FindSession(t, b.Projection(), "ws-1")
	if d.Frozen || d.WorkMerge != "manual" || d.MainMerge != "auto" {
		t.Fatalf("set-main-merge auto 草稿投影应 MainMerge=auto、WorkMerge 仍 manual：%+v", d)
	}
	if hits.Load() != 0 {
		t.Fatalf("草稿选择主分支合回模式不得调用 Runner：%d", hits.Load())
	}
	if err := b.Submit(ui.Command{Kind: "submit-input", Text: "主分支 main auto 草稿首轮"}); err != nil {
		t.Fatalf("submit-input 首轮: %v", err)
	}
	p52WaitInitialDone(t, f, "ws-1")
	d = p2FindSession(t, b.Projection(), "ws-1")
	if !d.Frozen || d.WorkMerge != "manual" || d.MainMerge != "auto" {
		t.Fatalf("冻结后投影应 MainMerge=auto、WorkMerge 仍 manual：%+v", d)
	}
	sess := f.eng.Projection().Sessions["ws-1"]
	if sess.Merge != "manual" || sess.FrozenRules.Merge != "work=manual,main=auto" {
		t.Fatalf("冻结 SessionState 应 work=manual、FrozenRules.Merge=work=manual,main=auto：%+v", sess)
	}
	_, run := p2CurrentRun(t, f, "ws-1")
	if run.Merge != "manual" {
		t.Fatalf("run.Merge 仍只记录 work=manual，实际 %q", run.Merge)
	}
}
