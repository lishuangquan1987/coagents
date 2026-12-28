package workbench_test

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/workbench"
)

// TestP46UpdateCustomRoleRejectsInvalidMatrix 覆盖 update-role-template 非法矩阵：未知字段、内置/不存在/
// 错 scope/跨层遮蔽、非法 name/prompt/sandbox/members、未打开 workspace/缺 globalDir/预检失败均拒绝，
// 且文件字节、Projection 摘要与 Engine 状态均零变化，Fake 零调用；save-role-template 仍保持 create-only。
func TestP46UpdateCustomRoleRejectsInvalidMatrix(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	p46WriteRoleAtScope(t, env.globalDir, ws, "user", "audit", p46AdvancedAuditTOML)
	p46WriteRoleAtScope(t, env.globalDir, ws, "user", "other", p46SimpleRoleTOML("other", "Other Role", "other prompt"))
	p46WriteRoleAtScope(t, env.globalDir, ws, "workspace", "wsonly", p46SimpleRoleTOML("wsonly", "WS Only", "ws only prompt"))
	crossRaw := strings.Replace(p46AdvancedAuditTOML, `id = "audit"`, `id = "cross"`, 1)
	p46WriteRoleAtScope(t, env.globalDir, ws, "user", "cross", crossRaw)
	p46WriteRoleAtScope(t, env.globalDir, ws, "workspace", "cross", strings.Replace(crossRaw, `name = "旧审计名"`, `name = "WS Cross"`, 1))

	beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
	beforeProj := env.b.Projection()
	beforeEngine := env.f.eng.Projection()
	beforeFake := env.fake.requestCount()
	valid := func(role string) map[string]string {
		return p45Fields(role, "Valid Name", "Valid prompt.", "read-only", "user", ws,
			`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)
	}
	type badCase struct {
		name   string
		fields map[string]string
		want   string
	}
	cases := []badCase{
		{name: "unknown field approval", fields: func() map[string]string {
			f := valid("audit")
			f["approval"] = "always"
			return f
		}(), want: "未知字段"},
		{name: "unknown field description", fields: func() map[string]string {
			f := valid("audit")
			f["description"] = "不应借 update 修改的描述"
			return f
		}(), want: "未知字段"},
		{name: "role ID uppercase", fields: func() map[string]string {
			f := valid("Audit")
			return f
		}(), want: "ID"},
		{name: "role ID starts with digit", fields: func() map[string]string {
			f := valid("1audit")
			return f
		}(), want: "ID"},
		{name: "role ID contains dot", fields: func() map[string]string {
			f := valid("au.dit")
			return f
		}(), want: "ID"},
		{name: "role ID empty", fields: func() map[string]string {
			f := valid(" ")
			return f
		}(), want: "ID"},
		{name: "builtin analyst", fields: valid("analyst"), want: "内置"},
		{name: "builtin coder", fields: valid("coder"), want: "内置"},
		{name: "builtin reviewer", fields: valid("reviewer"), want: "内置"},
		{name: "nonexistent custom", fields: valid("ghost"), want: "不存在"},
		{name: "user target via workspace scope", fields: func() map[string]string {
			f := valid("audit")
			f["scope"] = "workspace"
			return f
		}(), want: "scope"},
		{name: "workspace target via user scope", fields: func() map[string]string {
			f := valid("wsonly")
			return f
		}(), want: "scope"},
		{name: "legacy cross-layer mask", fields: func() map[string]string {
			f := valid("cross")
			f["scope"] = "workspace"
			return f
		}(), want: "手工清理"},
		{name: "scope empty", fields: func() map[string]string {
			f := valid("audit")
			f["scope"] = ""
			return f
		}(), want: "scope"},
		{name: "scope invalid", fields: func() map[string]string {
			f := valid("audit")
			f["scope"] = "global"
			return f
		}(), want: "scope"},
		{name: "name empty", fields: func() map[string]string {
			f := valid("audit")
			f["name"] = " \t\n"
			return f
		}(), want: "名称"},
		{name: "name invalid UTF-8", fields: func() map[string]string {
			f := valid("audit")
			f["name"] = "bad\xffname"
			return f
		}(), want: "名称"},
		{name: "name too long", fields: func() map[string]string {
			f := valid("audit")
			f["name"] = strings.Repeat("名", 201)
			return f
		}(), want: "名称"},
		{name: "prompt whitespace", fields: func() map[string]string {
			f := valid("audit")
			f["prompt"] = " \n\t"
			return f
		}(), want: "prompt"},
		{name: "prompt invalid UTF-8", fields: func() map[string]string {
			f := valid("audit")
			f["prompt"] = "bad\xffprompt"
			return f
		}(), want: "prompt"},
		{name: "prompt too long", fields: func() map[string]string {
			f := valid("audit")
			f["prompt"] = strings.Repeat("a", 64*1024+1)
			return f
		}(), want: "prompt"},
		{name: "sandbox full", fields: func() map[string]string {
			f := valid("audit")
			f["sandbox"] = "full"
			return f
		}(), want: "sandbox"},
		{name: "members empty array", fields: func() map[string]string {
			f := valid("audit")
			f["members"] = "[]"
			return f
		}(), want: "至少"},
		{name: "members malformed JSON", fields: func() map[string]string {
			f := valid("audit")
			f["members"] = "not-json"
			return f
		}(), want: "JSON"},
		{name: "member localId invalid", fields: func() map[string]string {
			f := valid("audit")
			f["members"] = `[{"localId":"bad id","agent":"inst-a","model":""}]`
			return f
		}(), want: "非法"},
		{name: "member duplicate localId", fields: func() map[string]string {
			f := valid("audit")
			f["members"] = `[{"localId":"lead","agent":"inst-a","model":""},{"localId":"LEAD","agent":"inst-b","model":""}]`
			return f
		}(), want: "重复"},
		{name: "member unknown instance", fields: func() map[string]string {
			f := valid("audit")
			f["members"] = `[{"localId":"lead","agent":"inst-ghost","model":""}]`
			return f
		}(), want: "实例不存在"},
		{name: "member pending instance", fields: func() map[string]string {
			f := valid("audit")
			f["members"] = `[{"localId":"lead","agent":"inst-pending","model":""}]`
			return f
		}(), want: "不可用"},
		{name: "member model not in catalog", fields: func() map[string]string {
			f := valid("audit")
			f["members"] = `[{"localId":"lead","agent":"inst-a","model":"m-z"}]`
			return f
		}(), want: "已探测模型列表"},
		{name: "preflight missing certificate", fields: func() map[string]string {
			f := valid("audit")
			f["members"] = `[{"localId":"lead","agent":"inst-nocert","model":""}]`
			return f
		}(), want: "校准证书"},
		{name: "workspace scope missing workspace", fields: func() map[string]string {
			f := valid("wsonly")
			f["scope"] = "workspace"
			f["workspace"] = ""
			return f
		}(), want: "workspace"},
		{name: "workspace not opened", fields: func() map[string]string {
			f := valid("audit")
			f["scope"] = "workspace"
			f["workspace"] = filepath.Join(t.TempDir(), "not-opened")
			return f
		}(), want: "尚未打开"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := p46Update(t, env.b, tc.fields)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("非法 update 应拒绝且包含 %q，实际: %v", tc.want, err)
			}
			if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
				t.Fatalf("失败 update 不得改动任何角色文件：\nbefore=%v\nafter=%v", beforeFiles, got)
			}
			if got := env.b.Projection(); !reflect.DeepEqual(beforeProj, got) {
				t.Fatalf("失败 update 不得污染 Projection/缓存：\nbefore=%+v\nafter=%+v", beforeProj, got)
			}
			if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
				t.Fatalf("失败 update 不得改 Engine 投影：before=%+v after=%+v", beforeEngine, got)
			}
			if got := env.fake.requestCount(); got != beforeFake {
				t.Fatalf("失败 update 不得调用 Fake：before=%d after=%d", beforeFake, got)
			}
		})
	}

	// globalDir 缺失：user 作用域校验在加载/写文件前明确拒绝，不得触碰文件系统/Engine。
	t.Run("user scope without globalDir", func(t *testing.T) {
		bNoGlobal := p2Backend(t, env.f,
			workbench.WithWorkspaces(ws),
			workbench.WithMissionRef("refs/heads/main"),
		)
		err := p46Update(t, bNoGlobal, valid("audit"))
		if err == nil || !strings.Contains(err.Error(), "全局角色目录") {
			t.Fatalf("无 globalDir 时 user update 应拒绝并说明全局目录：%v", err)
		}
		if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
			t.Fatal("globalDir 缺失拒绝不得改动任何角色文件")
		}
		if got := env.fake.requestCount(); got != beforeFake {
			t.Fatalf("globalDir 缺失拒绝不得调用 Fake：%d", got-beforeFake)
		}
	})
}

// TestP46UpdateRejectsCrossWorkspaceLegacyShadow 覆盖 legacy 同名文件位于另一个已知工作区：目标 user 层
// 在当前 ws 是生效来源，但更新全局用户文件会静默遮蔽 other 的 workspace 角色，必须拒绝、不改任何文件，
// 并说明需手工清理（不自动改/删另一工作区文件）。
func TestP46UpdateRejectsCrossWorkspaceLegacyShadow(t *testing.T) {
	env := p45NewEnv(t)
	repo := env.f.repo
	other := initTestRepo(t)
	bBoth := p2Backend(t, env.f,
		workbench.WithGlobalDir(env.globalDir),
		workbench.WithWorkspaces(repo, other),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDiscovery(p45DiscoveryProjection(env.instances)),
		workbench.WithDriverBoot(env.boot, env.instances),
	)
	userPath := p46WriteRoleAtScope(t, env.globalDir, repo, "user", "shadow", p46SimpleRoleTOML("shadow", "User Shadow", "user shadow prompt"))
	wsPath := p46WriteRoleAtScope(t, env.globalDir, other, "workspace", "shadow", p46SimpleRoleTOML("shadow", "Other WS Shadow", "other ws shadow prompt"))
	userBefore := mustReadTestFile(t, userPath)
	wsBefore := mustReadTestFile(t, wsPath)
	fields := p45Fields("shadow", "Updated User Shadow", "new prompt", "workspace-write", "user", repo,
		`[{"localId":"keep","agent":"inst-a","model":"m-b"}]`)
	err := p46Update(t, bBoth, fields)
	if err == nil || !strings.Contains(err.Error(), "其它已知工作区") || !strings.Contains(err.Error(), "手工清理") {
		t.Fatalf("其它已知工作区 legacy 同名角色应拒绝并提示手工清理：%v", err)
	}
	if got := mustReadTestFile(t, userPath); got != userBefore {
		t.Fatalf("拒绝后 user shadow 文件字节不得改变：\nbefore=%q\nafter=%q", userBefore, got)
	}
	if got := mustReadTestFile(t, wsPath); got != wsBefore {
		t.Fatalf("拒绝后 other workspace shadow 文件字节不得改变：\nbefore=%q\nafter=%q", wsBefore, got)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("跨工作区拒绝不得调用 Fake：%d", got)
	}
}
