package workbench

import (
	"os"
	"path/filepath"
	"testing"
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
