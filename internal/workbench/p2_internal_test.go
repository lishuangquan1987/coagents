package workbench

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/store"
	"coagents/internal/ui"
)

const p2CacheRoleTOML = `id = "cache-role"
name = "缓存角色"
sandbox = "read-only"
approval = "never"
schema = "none"
prompt = "缓存角色 prompt"
`

// TestP2RoleTemplateCacheKeyedByDirAndInvalidatesOnDiskChange 验证 P2 角色模板缓存的可观察行为：
// 同一 dir 且目录条目未变化时 Projection 命中缓存（不重新 roles.LoadAll 覆盖摘要）；工作区角色目录新增
// 模板文件后签名变化 → 缓存失效并重新 LoadAll（包含新模板、旧缓存篡改值消失）；新签名再次命中新缓存。
func TestP2RoleTemplateCacheKeyedByDirAndInvalidatesOnDiskChange(t *testing.T) {
	b, _, _, _, _ := newCacheTestBackend(t)
	p0 := b.Projection()
	if len(p0.RoleTemplates) != 3 {
		t.Fatalf("初始应为 3 个内置模板，实际 %+v", p0.RoleTemplates)
	}
	dir := p0.Sessions[0].Dir
	b.roleCacheMu.Lock()
	ent, ok := b.roleCache[dir]
	if !ok || ent.signature == "" {
		b.roleCacheMu.Unlock()
		t.Fatalf("Projection 后应按 dir=%q 写入角色模板缓存（含目录签名）：%+v", dir, b.roleCache)
	}
	// 篡改缓存中的摘要副本：若未变化时命中缓存，Projection 应返回篡改后的副本（证明没有重新 LoadAll）。
	ent.templates = append(ent.templates[:0:0], ent.templates...)
	ent.templates[0].Name = "cache-hit-sentinel"
	b.roleCache[dir] = ent
	b.roleCacheMu.Unlock()
	if p1 := b.Projection(); p1.RoleTemplates[0].Name != "cache-hit-sentinel" {
		t.Fatalf("目录/签名未变化时应命中角色模板缓存，实际 %+v", p1.RoleTemplates)
	}

	// 新增工作区角色模板文件 → 目录签名变化 → 重新 LoadAll，不得继续返回旧缓存。
	roleDir := filepath.Join(dir, ".coagents", "roles")
	if err := os.MkdirAll(roleDir, 0o755); err != nil {
		t.Fatalf("MkdirAll roles: %v", err)
	}
	if err := os.WriteFile(filepath.Join(roleDir, "cache-role.toml"), []byte(p2CacheRoleTOML), 0o644); err != nil {
		t.Fatalf("写 cache-role.toml: %v", err)
	}
	p2 := b.Projection()
	if p2.RoleTemplates[0].Name == "cache-hit-sentinel" {
		t.Fatalf("新增角色模板文件后缓存必须失效并重新 roles.LoadAll：%+v", p2.RoleTemplates)
	}
	found := false
	for _, rt := range p2.RoleTemplates {
		if rt.ID == "cache-role" && rt.Enabled && rt.Source == "workspace" && rt.Error == "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("重新 LoadAll 后 RoleTemplates 应包含工作区模板 cache-role：%+v", p2.RoleTemplates)
	}
	b.roleCacheMu.Lock()
	ent2, ok := b.roleCache[dir]
	if !ok || ent2.signature == ent.signature {
		b.roleCacheMu.Unlock()
		t.Fatalf("新增模板后角色目录签名必须变化并写入新缓存：old=%q new=%+v", ent.signature, ent2)
	}
	ent2.templates = append(ent2.templates[:0:0], ent2.templates...)
	ent2.templates[0].Name = "cache-hit-sentinel-2"
	b.roleCache[dir] = ent2
	b.roleCacheMu.Unlock()
	if p3 := b.Projection(); p3.RoleTemplates[0].Name != "cache-hit-sentinel-2" {
		t.Fatalf("新签名应命中新缓存（不再 LoadAll），实际 %+v", p3.RoleTemplates)
	}
}

// TestP2ReconcileStartFailureConsumesDraftOnlyWhenEngineSessionExists 验证 feed 写失败后的本地对账：
// 仅当 Engine 投影确有本次新建的会话（sid）时才移除被取代的草稿并转 active；Engine 投影无此会话
// （回滚成功）时草稿与 active 原样保留，不误删用户可编辑草稿。
func TestP2ReconcileStartFailureConsumesDraftOnlyWhenEngineSessionExists(t *testing.T) {
	b, _, _, sid, _ := newCacheTestBackend(t)
	createDraft := func(id string) {
		b.mu.Lock()
		b.drafts[id] = &draftSession{ID: id, Dir: t.TempDir(), DefaultRole: "analyst"}
		b.draftOrder = []string{id}
		b.activeID = id
		b.mu.Unlock()
	}
	createDraft("draft-keep")
	if b.reconcileStartFailure("draft-keep", "no-such-engine-session") {
		t.Fatal("Engine 投影无对应会话时不得对账消费草稿")
	}
	b.mu.Lock()
	_, kept := b.drafts["draft-keep"]
	activeKept := b.activeID
	orderKept := append([]string(nil), b.draftOrder...)
	b.mu.Unlock()
	if !kept || activeKept != "draft-keep" || len(orderKept) != 1 || orderKept[0] != "draft-keep" {
		t.Fatalf("无 Engine 会话的失败不得动草稿/active/草稿顺序：draft=%v active=%q order=%v", kept, activeKept, orderKept)
	}

	if !b.reconcileStartFailure("draft-keep", sid) {
		t.Fatalf("Engine 投影已有会话 %q 时对账应识别并消费被取代的草稿", sid)
	}
	b.mu.Lock()
	_, gone := b.drafts["draft-keep"]
	active := b.activeID
	order := append([]string(nil), b.draftOrder...)
	b.mu.Unlock()
	if gone || active != sid || len(order) != 0 {
		t.Fatalf("对账后应移除草稿并把 active 指向真实 Engine 会话：exists=%v active=%q order=%v", gone, active, order)
	}
}

// TestP2SubmitInputFeedFailureConsumesSupersededDraftAndKeepsOthers 是 I1 的回归测试：必须经过
// submitInput 的失败分支（而不只是直接调用 helper）证明生产代码真的调用了对账。第一次首条输入在
// session.start 内写 feed 失败后 Engine 保留 needs-human 冻结会话；断言 ws-1 草稿从 drafts/draftOrder
// 移除、activeID 指向真实会话 ws-1，同时其它草稿原样保留。若删掉 submitInput 中的对账调用，本测试失败。
func TestP2SubmitInputFeedFailureConsumesSupersededDraftAndKeepsOthers(t *testing.T) {
	b, eng, st, existingSID, _ := newCacheTestBackend(t)
	b.globalDir = t.TempDir()
	b.missionRef = "refs/heads/main"
	existing, ok := eng.Projection().Sessions[existingSID]
	if !ok {
		t.Fatalf("前置：newCacheTestBackend 应有既有会话 %q", existingSID)
	}
	repo := existing.Dir
	b.mu.Lock()
	b.drafts["ws-1"] = &draftSession{ID: "ws-1", Dir: repo, DefaultRole: "analyst"}
	b.drafts["draft-other"] = &draftSession{ID: "draft-other", Dir: repo, DefaultRole: "analyst"}
	b.draftOrder = []string{"ws-1", "draft-other"}
	b.activeID = "ws-1"
	b.mu.Unlock()

	const runID = "ws-1-run-1"
	feedPath := filepath.Join(st.Root(), "runs", runID, "feed.jsonl")
	hits := 0
	st.SetHooks(store.Hooks{BeforeRename: func(path string) error {
		slashed := filepath.ToSlash(path)
		if !strings.Contains(slashed, "/runs/"+runID+"/") || !strings.Contains(slashed, "/snapshots/") {
			return nil
		}
		if hits > 0 {
			return nil
		}
		hits++
		if err := os.Remove(feedPath); err != nil {
			return fmt.Errorf("workbench internal test: 注入 feed 写失败（移除空 feed.jsonl）: %w", err)
		}
		return os.MkdirAll(feedPath, 0o700)
	}})
	err := b.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "首条输入 feed 写失败\n"})
	st.SetHooks(store.Hooks{})
	if err == nil {
		t.Fatal("首条输入 feed 写失败必须经 submitInput 返回错误")
	}
	if hits != 1 {
		t.Fatalf("注入应恰命中 ws-1 首 run 的 snapshot 写前钩子一次，实际 %d（err=%v）", hits, err)
	}
	if _, ok := eng.Projection().Sessions["ws-1"]; !ok {
		t.Fatalf("Engine 应保留 feed 写失败后的冻结会话 ws-1：%+v", eng.Projection().Sessions)
	}

	p := b.Projection()
	if p.ActiveSessionID != "ws-1" {
		t.Fatalf("对账后 Projection active 应指向真实冻结会话 ws-1，实际 %q", p.ActiveSessionID)
	}
	b.mu.Lock()
	_, staleDraftLeaked := b.drafts["ws-1"]
	_, otherDraftKept := b.drafts["draft-other"]
	order := append([]string(nil), b.draftOrder...)
	active := b.activeID
	b.mu.Unlock()
	if staleDraftLeaked {
		t.Fatal("submitInput 失败分支必须调用对账：被 Engine 冻结会话取代的 ws-1 草稿不得残留在 drafts")
	}
	if !otherDraftKept {
		t.Fatal("对账不得误删其它草稿 draft-other")
	}
	if len(order) != 1 || order[0] != "draft-other" {
		t.Fatalf("对账后 draftOrder 应只剩 draft-other：%v", order)
	}
	if active != "ws-1" {
		t.Fatalf("对账后 activeID 应指向真实 Engine 会话 ws-1，实际 %q", active)
	}
}
