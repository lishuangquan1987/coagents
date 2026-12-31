package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"coagents/internal/agent"
)

// TestCollectStepOutboxIncludesSameContentRewriteWithFreshMtime 回归真实窗口 Round98 暴露的复用工作区问题：
// analyst 直接在主仓 .coagents/outbox/<member> 工作，上一 run（或上一会话）遗留的 plan.json/spec.md 仍在盘上；
// 新 run 的 analyst 读取后原样重新写出 plan.json（字节完全相同、mtime 已更新）。旧收集逻辑只比较 sha/size，
// 把它当作“非本步产出”跳过（manifest 只记 spec.md），结果 plan 未进 handoff、引擎无计划可派发、run 停在 idle。
// 修复后 mtime 变化也视为本步重写并收集；纯遗留、完全未动的文件（mtime 未变）仍不拿旧文件充数。
func TestCollectStepOutboxIncludesSameContentRewriteWithFreshMtime(t *testing.T) {
	workDir := t.TempDir()
	runDir := filepath.Join(t.TempDir(), "run")
	member := agent.MemberID("analyst.analyst")
	owns := []string{"outbox/spec.md", "outbox/plan.json", "outbox/questions.json", "outbox/verdict.json"}
	outbox := filepath.Join(workDir, ".coagents", "outbox", string(member))
	if err := os.MkdirAll(outbox, 0o755); err != nil {
		t.Fatal(err)
	}
	oldSpec := []byte("# old spec\n")
	plan := []byte(`{"reviewAll":true,"packages":[]}`)
	questions := []byte(`{"questions":[]}`)
	write := func(name string, b []byte, mod time.Time) {
		t.Helper()
		p := filepath.Join(outbox, name)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	write("spec.md", oldSpec, old)
	write("plan.json", plan, old)
	write("questions.json", questions, old)

	before, err := snapshotOutbox(workDir, member)
	if err != nil {
		t.Fatal(err)
	}
	foreignBefore, err := snapshotForeignOutboxes(workDir, member)
	if err != nil {
		t.Fatal(err)
	}
	// 本步：spec 内容变化；plan 字节完全相同但重新写出（mtime 更新）；questions 完全未动。
	newSpec := []byte("# new spec for this run\n")
	now := time.Now()
	write("spec.md", newSpec, now)
	write("plan.json", plan, now)

	records, collectErr, diag := collectStepOutbox(runDir, workDir, member, owns, before, foreignBefore, StepKindInitial, "step-outbox-same-content")
	if collectErr != nil {
		t.Fatalf("collectStepOutbox: %v (diag=%s)", collectErr, diag)
	}
	var names []string
	for _, r := range records {
		names = append(names, r.Name)
	}
	sort.Strings(names)
	if len(names) != 2 || names[0] != "plan.json" || names[1] != "spec.md" {
		t.Fatalf("same-content rewrite must be collected while untouched leftover is skipped: got %v", names)
	}
	manifest, rerr := os.ReadFile(filepath.Join(runDir, "handoff", "members", string(member), "outbox-hashes.json"))
	if rerr != nil {
		t.Fatalf("read outbox manifest: %v", rerr)
	}
	var hashes map[string]string
	if err := json.Unmarshal(manifest, &hashes); err != nil {
		t.Fatalf("parse outbox manifest: %v (%s)", err, manifest)
	}
	if len(hashes) != 2 || hashes["plan.json"] == "" || hashes["spec.md"] == "" || hashes["questions.json"] != "" {
		t.Fatalf("manifest must record rewritten plan + new spec only: %v", hashes)
	}
	if _, statErr := os.Stat(filepath.Join(runDir, "handoff", "members", string(member), "plan.json")); statErr != nil {
		t.Fatalf("rewritten plan missing from handoff members: %v", statErr)
	}
}
