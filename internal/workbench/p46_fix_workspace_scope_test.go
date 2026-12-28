package workbench_test

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/roles"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

// TestP46FixWorkspaceScopedRolesInDistinctKnownWorkspacesAreIndependent 覆盖审核 I-1：同一 Backend/Engine
// 同时已知 ws1、ws2，各自 workspace 层都有同名不同内容的自定义角色 shared。workspace 角色只影响目标
// 工作区，因此 ws1 update/delete 不得被 ws2 文件误判 legacy 冲突；ws2 文件字节/读取/投影必须始终不变。
// 同时验证 user 目标仍会检查其它已知工作区：ws2 仍有 shared 时创建 user shared 仍被拒绝且零全局文件。
func TestP46FixWorkspaceScopedRolesInDistinctKnownWorkspacesAreIndependent(t *testing.T) {
	env := p45NewEnv(t)
	ws1 := env.f.repo
	ws2 := initTestRepo(t)
	bBoth := p2Backend(t, env.f,
		workbench.WithGlobalDir(env.globalDir),
		workbench.WithWorkspaces(ws1, ws2),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDiscovery(p45DiscoveryProjection(env.instances)),
		workbench.WithDriverBoot(env.boot, env.instances),
	)
	bWs2 := p2Backend(t, env.f,
		workbench.WithGlobalDir(env.globalDir),
		workbench.WithWorkspaces(ws2),
		workbench.WithMissionRef("refs/heads/main"),
	)

	ws1Fields := p45Fields("shared", "WS1 Shared", "ws1 old prompt", "read-only", "workspace", ws1,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)
	ws2Fields := p45Fields("shared", "WS2 Shared", "ws2 old prompt", "read-only", "workspace", ws2,
		`[{"localId":"audit","agent":"inst-b","model":"m-c"}]`)
	if err := p45Submit(t, bBoth, ws1Fields); err != nil {
		t.Fatalf("ws1 合法创建 workspace shared 应成功: %v", err)
	}
	if err := p45Submit(t, bBoth, ws2Fields); err != nil {
		t.Fatalf("ws2 合法创建同名 workspace shared 应成功（create 不跨工作区误拒）: %v", err)
	}
	ws1Path := p45RoleFile(env.globalDir, ws1, "workspace", "shared")
	ws2Path := p45RoleFile(env.globalDir, ws2, "workspace", "shared")
	ws1Before := mustReadTestFile(t, ws1Path)
	ws2Before := mustReadTestFile(t, ws2Path)
	if ws1Before == ws2Before {
		t.Fatal("夹具前提：两个工作区的 shared 内容应不同")
	}
	rtWs2Before := p45FindRole(t, bWs2.Projection().RoleTemplates, "shared")
	if rtWs2Before.Name != "WS2 Shared" || rtWs2Before.Prompt != "ws2 old prompt" ||
		rtWs2Before.Source != "workspace" || !rtWs2Before.CustomEditable || rtWs2Before.Sandbox != "read-only" {
		t.Fatalf("夹具前提：ws2 Projection shared 应为其原角色：%+v", rtWs2Before)
	}
	beforeEngine := env.f.eng.Projection()

	// I-1 修复前：ws1 update 会被 ws2 的 workspace shared 误判为 legacy 跨工作区遮蔽而拒绝。
	updateFields := p45Fields("shared", "WS1 Updated", "ws1 new prompt", "workspace-write", "workspace", ws1,
		`[{"localId":"lead2","agent":"inst-b","model":"m-c"}]`)
	if err := p46Update(t, bBoth, updateFields); err != nil {
		t.Fatalf("ws1 update shared 不应被其它已知工作区 ws2 同名角色误拒: %v", err)
	}
	if got := mustReadTestFile(t, ws2Path); got != ws2Before {
		t.Fatalf("ws1 update 不得改写 ws2 文件字节：\nbefore=%q\nafter=%q", ws2Before, got)
	}
	loaded1, err := roles.Load("shared", env.globalDir, ws1)
	if err != nil {
		t.Fatalf("ws1 更新后 roles.Load(shared, ws1): %v", err)
	}
	if loaded1.Source != "workspace" || loaded1.Decl.Name != "WS1 Updated" || loaded1.Decl.Prompt != "ws1 new prompt" ||
		loaded1.Decl.Sandbox != "workspace-write" || len(loaded1.Decl.Members) != 1 ||
		loaded1.Decl.Members[0].ID != "lead2" || loaded1.Decl.Members[0].Agent != "inst-b" || loaded1.Decl.Members[0].Model != "m-c" {
		t.Fatalf("ws1 更新后模板不符：%+v", loaded1.Decl)
	}
	loaded2, err := roles.Load("shared", env.globalDir, ws2)
	if err != nil {
		t.Fatalf("ws2 更新后 roles.Load(shared, ws2): %v", err)
	}
	if loaded2.Source != "workspace" || loaded2.Decl.Name != "WS2 Shared" || loaded2.Decl.Prompt != "ws2 old prompt" ||
		loaded2.Decl.Sandbox != "read-only" || len(loaded2.Decl.Members) != 1 ||
		loaded2.Decl.Members[0].ID != "audit" || loaded2.Decl.Members[0].Agent != "inst-b" || loaded2.Decl.Members[0].Model != "m-c" {
		t.Fatalf("ws1 更新后 ws2 模板应是原角色：%+v", loaded2.Decl)
	}
	if rt := p45FindRole(t, bBoth.Projection().RoleTemplates, "shared"); rt.Name != "WS1 Updated" || rt.Prompt != "ws1 new prompt" {
		t.Fatalf("ws1 Backend 投影应反映更新后的 shared：%+v", rt)
	}
	rtWs2After := p45FindRole(t, bWs2.Projection().RoleTemplates, "shared")
	if !reflect.DeepEqual(rtWs2Before, rtWs2After) {
		t.Fatalf("ws2 Backend 投影应保持原 shared：before=%+v after=%+v", rtWs2Before, rtWs2After)
	}

	// 再删除 ws1 shared：只删 ws1 文件，ws2 仍可读且保持原字节；ws1 Projection 中消失，ws2 仍可见。
	if err := p46Delete(t, bBoth, p46DeleteFields("shared", "workspace", ws1)); err != nil {
		t.Fatalf("ws1 delete shared 不应被其它已知工作区 ws2 同名角色误拒: %v", err)
	}
	if _, statErr := os.Stat(ws1Path); !os.IsNotExist(statErr) {
		t.Fatalf("ws1 shared 文件应删除：%v", statErr)
	}
	if got := mustReadTestFile(t, ws2Path); got != ws2Before {
		t.Fatalf("ws1 delete 不得改写 ws2 文件字节：\nbefore=%q\nafter=%q", ws2Before, got)
	}
	loaded2AfterDelete, err := roles.Load("shared", env.globalDir, ws2)
	if err != nil {
		t.Fatalf("删除 ws1 shared 后 ws2 仍应可读：%v", err)
	}
	if loaded2AfterDelete.Decl.Name != "WS2 Shared" || loaded2AfterDelete.Decl.Prompt != "ws2 old prompt" || loaded2AfterDelete.Source != "workspace" {
		t.Fatalf("删除 ws1 后 ws2 角色内容被改：%+v", loaded2AfterDelete)
	}
	if p45HasRole(bBoth.Projection().RoleTemplates, "shared") {
		t.Fatalf("删除 ws1 后 bBoth Projection（目标 ws1）不应再含 shared：%+v", bBoth.Projection().RoleTemplates)
	}
	if p46HasString(ui.NewController(bBoth).View().RoleOptions, "shared") {
		t.Fatalf("删除 ws1 后 bBoth RoleOptions 不应再含 shared：%v", ui.NewController(bBoth).View().RoleOptions)
	}
	if rt := p45FindRole(t, bWs2.Projection().RoleTemplates, "shared"); !reflect.DeepEqual(rtWs2Before, rt) {
		t.Fatalf("删除 ws1 后 ws2 Projection 仍应显示原 shared：before=%+v after=%+v", rtWs2Before, rt)
	}
	if !p46HasString(ui.NewController(bWs2).View().RoleOptions, "shared") {
		t.Fatalf("删除 ws1 后 ws2 RoleOptions 仍应含 shared：%v", ui.NewController(bWs2).View().RoleOptions)
	}
	if afterEngine := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, afterEngine) {
		t.Fatalf("scope=workspace update/delete 不得改 Engine 投影：before=%+v after=%+v", beforeEngine, afterEngine)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("scope=workspace update/delete 不得调用 Fake：%d", got)
	}

	// 保留 user 目标跨工作区冲突拒绝：ws2 仍存在 workspace shared 时，创建 user shared 仍应被 known 工作区检查拒绝。
	globalPath := p45RoleFile(env.globalDir, ws1, "user", "shared")
	err = p45Submit(t, bBoth, p45Fields("shared", "Global Shared", "global prompt", "read-only", "user", ws1,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`))
	if err == nil || !strings.Contains(err.Error(), "占用") {
		t.Fatalf("user shared 仍应检测到 ws2 workspace 同 ID 冲突并拒绝：%v", err)
	}
	if _, statErr := os.Stat(globalPath); !os.IsNotExist(statErr) {
		t.Fatalf("user 冲突拒绝不得写全局角色文件：%v", statErr)
	}
	if got := mustReadTestFile(t, ws2Path); got != ws2Before {
		t.Fatalf("user 冲突拒绝不得改写 ws2 shared：%v", got)
	}
}
