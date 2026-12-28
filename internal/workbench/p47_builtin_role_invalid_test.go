package workbench_test

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/workbench"
)

// TestP47BuiltinTemplateEditRejectsInvalidMatrix 覆盖 update-builtin-role-template 非法矩阵：未知字段
// （sandbox/members/approval/schema/owns/disabled）、自定义/未知/非法大小写角色 ID、非法 scope/enabled、
// name/prompt 空/过长/非法 UTF-8、显式 user 遇 workspace override 遮蔽、workspace scope 缺/未打开等
// 均在落盘前拒绝；每条零文件/Projection/Engine/Fake 副作用。
func TestP47BuiltinTemplateEditRejectsInvalidMatrix(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	if err := env.b.Submit(p7SetMembers("reviewer", "workspace", ws,
		`[{"localId":"r1","agent":"inst-a","model":"m-b"}]`)); err != nil {
		t.Fatalf("准备 reviewer workspace override（user scope 遮蔽夹具）: %v", err)
	}
	beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
	beforeProj := env.b.Projection()
	beforeEngine := env.f.eng.Projection()
	beforeFake := env.fake.requestCount()
	valid := func(role string) map[string]string {
		return p47Fields(role, "Valid Name", "Valid prompt.", "true", "user", ws)
	}
	type badCase struct {
		name   string
		fields map[string]string
		want   string
	}
	cases := []badCase{
		{name: "unknown field sandbox", fields: func() map[string]string {
			f := valid("analyst")
			f["sandbox"] = "workspace-write"
			return f
		}(), want: "未知字段"},
		{name: "unknown field members", fields: func() map[string]string {
			f := valid("coder")
			f["members"] = "[]"
			return f
		}(), want: "未知字段"},
		{name: "unknown field approval", fields: func() map[string]string {
			f := valid("analyst")
			f["approval"] = "always"
			return f
		}(), want: "未知字段"},
		{name: "unknown field schema", fields: func() map[string]string {
			f := valid("reviewer")
			f["schema"] = "review"
			return f
		}(), want: "未知字段"},
		{name: "unknown field owns", fields: func() map[string]string {
			f := valid("analyst")
			f["owns"] = "outbox/x.md"
			return f
		}(), want: "未知字段"},
		{name: "unknown field disabled", fields: func() map[string]string {
			f := valid("coder")
			f["disabled"] = "true"
			return f
		}(), want: "未知字段"},
		{name: "custom role ID", fields: valid("security"), want: "内置"},
		{name: "unknown role ID", fields: valid("ghost"), want: "内置"},
		{name: "role ID wrong case", fields: valid("Analyst"), want: "内置"},
		{name: "role ID empty", fields: valid(" "), want: "内置"},
		{name: "scope invalid", fields: func() map[string]string {
			f := valid("analyst")
			f["scope"] = "global"
			return f
		}(), want: "scope"},
		{name: "enabled uppercase", fields: func() map[string]string {
			f := valid("analyst")
			f["enabled"] = "TRUE"
			return f
		}(), want: "enabled"},
		{name: "enabled empty", fields: func() map[string]string {
			f := valid("analyst")
			f["enabled"] = ""
			return f
		}(), want: "enabled"},
		{name: "enabled 1", fields: func() map[string]string {
			f := valid("analyst")
			f["enabled"] = "1"
			return f
		}(), want: "enabled"},
		{name: "name empty", fields: func() map[string]string {
			f := valid("analyst")
			f["name"] = " \t\n"
			return f
		}(), want: "名称"},
		{name: "name too long", fields: func() map[string]string {
			f := valid("analyst")
			f["name"] = strings.Repeat("名", 201)
			return f
		}(), want: "名称"},
		{name: "name invalid UTF-8", fields: func() map[string]string {
			f := valid("analyst")
			f["name"] = "bad\xffname"
			return f
		}(), want: "名称"},
		{name: "prompt whitespace", fields: func() map[string]string {
			f := valid("coder")
			f["prompt"] = " \n\t"
			return f
		}(), want: "prompt"},
		{name: "prompt too long", fields: func() map[string]string {
			f := valid("coder")
			f["prompt"] = strings.Repeat("a", 64*1024+1)
			return f
		}(), want: "prompt"},
		{name: "prompt invalid UTF-8", fields: func() map[string]string {
			f := valid("coder")
			f["prompt"] = "bad\xffprompt"
			return f
		}(), want: "prompt"},
		{name: "user scope shadowed by workspace override", fields: valid("reviewer"), want: "工作区覆盖优先"},
		{name: "workspace scope missing workspace", fields: func() map[string]string {
			f := valid("analyst")
			f["scope"] = "workspace"
			f["workspace"] = ""
			return f
		}(), want: "workspace"},
		{name: "workspace not opened", fields: func() map[string]string {
			f := valid("analyst")
			f["scope"] = "workspace"
			f["workspace"] = filepath.Join(t.TempDir(), "not-opened")
			return f
		}(), want: "尚未打开"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := p47Update(t, env.b, tc.fields)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("非法 builtin template update 应拒绝且包含 %q，实际: %v", tc.want, err)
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
}

// TestP47BuiltinTemplateEditFailuresZeroSideEffects 覆盖进入模板加载/预检阶段后的失败：预检缺证书、
// LoadAll 遇到损坏的其它角色模板、缺 globalDir；均零文件/Projection/Engine/Fake 改动。
func TestP47BuiltinTemplateEditFailuresZeroSideEffects(t *testing.T) {
	t.Run("preflight missing certificate", func(t *testing.T) {
		env := p45NewEnv(t)
		ws := env.f.repo
		badTOML := `id = "analyst"
name = "旧内置名"
sandbox = "read-only"
approval = "never"
schema = "none"
prompt = "旧内置 prompt"

[[member]]
id = "lead"
agent = "inst-nocert"
model = ""
`
		p2WriteGlobalRoleTemplate(t, env.globalDir, "analyst", badTOML)
		beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
		beforeProj := env.b.Projection()
		beforeEngine := env.f.eng.Projection()
		err := p47Update(t, env.b, p47Fields("analyst", "新名称应因预检失败不落盘", "新 prompt 不落盘", "true", "user", ws))
		if err == nil || !strings.Contains(err.Error(), "预检失败") {
			t.Fatalf("预检缺证书应拒绝并含预检失败：%v", err)
		}
		if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
			t.Fatalf("预检失败不得改任何角色文件：\nbefore=%v\nafter=%v", beforeFiles, got)
		}
		if got := env.b.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("预检失败不得污染 Projection：\nbefore=%+v\nafter=%+v", beforeProj, got)
		}
		if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
			t.Fatalf("预检失败不得改 Engine：before=%+v after=%+v", beforeEngine, got)
		}
		if got := env.fake.requestCount(); got != 0 {
			t.Fatalf("预检失败不得调用 Fake：%d", got)
		}
	})

	t.Run("LoadAll failure leaves files projection and engine untouched", func(t *testing.T) {
		env := p45NewEnv(t)
		ws := env.f.repo
		p2WriteRoleTemplate(t, ws, "broken", "this is not valid role toml = [\n")
		beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
		beforeProj := env.b.Projection()
		beforeEngine := env.f.eng.Projection()
		err := p47Update(t, env.b, p47Fields("analyst", "不应写成", "不应写成 prompt", "true", "user", ws))
		if err == nil || !strings.Contains(err.Error(), "加载现有角色模板失败") {
			t.Fatalf("LoadAll 损坏模板应拒绝并说明加载失败：%v", err)
		}
		if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
			t.Fatalf("LoadAll 失败不得改任何角色文件：\nbefore=%v\nafter=%v", beforeFiles, got)
		}
		if got := env.b.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("LoadAll 失败不得污染 Projection：\nbefore=%+v\nafter=%+v", beforeProj, got)
		}
		if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
			t.Fatalf("LoadAll 失败不得改 Engine：before=%+v after=%+v", beforeEngine, got)
		}
		if got := env.fake.requestCount(); got != 0 {
			t.Fatalf("LoadAll 失败不得调用 Fake：%d", got)
		}
	})

	t.Run("user scope without globalDir", func(t *testing.T) {
		env := p45NewEnv(t)
		ws := env.f.repo
		beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
		bNoGlobal := p2Backend(t, env.f,
			workbench.WithWorkspaces(ws),
			workbench.WithMissionRef("refs/heads/main"),
			workbench.WithDiscovery(p45DiscoveryProjection(env.instances)),
			workbench.WithDriverBoot(env.boot, env.instances),
		)
		err := p47Update(t, bNoGlobal, p47Fields("analyst", "无全局目录", "no global dir prompt", "true", "user", ws))
		if err == nil || !strings.Contains(err.Error(), "全局角色目录") {
			t.Fatalf("无 globalDir 时 user 更新应拒绝并说明全局目录：%v", err)
		}
		if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
			t.Fatal("无 globalDir 拒绝不得改动任何角色文件")
		}
		if got := env.fake.requestCount(); got != 0 {
			t.Fatalf("无 globalDir 拒绝不得调用 Fake：%d", got)
		}
	})
}
