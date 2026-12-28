package workbench_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/roles"
	"coagents/internal/workbench"
)

// TestP45SaveRoleTemplateRejectsInvalidMatrix 覆盖 create-only 命令的非法矩阵：每条都在落盘/调用
// Engine 前失败，错误明确指出原因；全部结束后无任何角色文件写入、投影/缓存未污染、Fake 0 调用。
func TestP45SaveRoleTemplateRejectsInvalidMatrix(t *testing.T) {
	env := p45NewEnv(t)
	beforeProj := env.b.Projection()
	beforeEngine := env.f.eng.Projection()
	validMembers := `[{"localId":"lead","agent":"inst-a","model":"m-b"}]`
	newFields := func(role string) map[string]string {
		return p45Fields(role, "Valid Name", "Valid role prompt.", "read-only", "user", env.f.repo, validMembers)
	}
	many := func(n int) string {
		var b strings.Builder
		b.WriteByte('[')
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"localId":"m%d","agent":"inst-a","model":""}`, i)
		}
		b.WriteByte(']')
		return b.String()
	}
	type badCase struct {
		name  string
		build func() map[string]string
		want  string
	}
	cases := []badCase{
		{name: "ID uppercase", build: func() map[string]string { f := newFields("Security"); return f }, want: "ID"},
		{name: "ID starts with digit", build: func() map[string]string { return newFields("1security") }, want: "ID"},
		{name: "ID contains dot", build: func() map[string]string { return newFields("sec.urity") }, want: "ID"},
		{name: "ID too long", build: func() map[string]string { return newFields(strings.Repeat("a", 33)) }, want: "ID"},
		{name: "ID empty", build: func() map[string]string { return newFields(" ") }, want: "ID"},
		{name: "builtin analyst", build: func() map[string]string { return newFields("analyst") }, want: "内置"},
		{name: "builtin reviewer", build: func() map[string]string { return newFields("reviewer") }, want: "内置"},
		{name: "name empty", build: func() map[string]string { f := newFields("empty-name"); f["name"] = ""; return f }, want: "名称"},
		{name: "name whitespace", build: func() map[string]string { f := newFields("ws-name"); f["name"] = " \t\n"; return f }, want: "名称"},
		{name: "name too long", build: func() map[string]string {
			f := newFields("long-name")
			f["name"] = strings.Repeat("名", 201)
			return f
		}, want: "名称"},
		{name: "name invalid UTF-8", build: func() map[string]string {
			f := newFields("invalid-utf8-name")
			f["name"] = "bad\xffname"
			return f
		}, want: "名称"},
		{name: "prompt empty", build: func() map[string]string { f := newFields("empty-prompt"); f["prompt"] = ""; return f }, want: "prompt"},
		{name: "prompt whitespace", build: func() map[string]string {
			f := newFields("ws-prompt")
			f["prompt"] = " \n\t"
			return f
		}, want: "prompt"},
		{name: "prompt too long", build: func() map[string]string {
			f := newFields("long-prompt")
			f["prompt"] = strings.Repeat("a", 64*1024+1)
			return f
		}, want: "prompt"},
		{name: "prompt invalid UTF-8", build: func() map[string]string {
			f := newFields("invalid-utf8-prompt")
			f["prompt"] = "bad\xffprompt"
			return f
		}, want: "prompt"},
		{name: "sandbox full", build: func() map[string]string { f := newFields("bad-sandbox-full"); f["sandbox"] = "full"; return f }, want: "sandbox"},
		{name: "sandbox empty", build: func() map[string]string { f := newFields("bad-sandbox-empty"); f["sandbox"] = ""; return f }, want: "sandbox"},
		{name: "scope empty", build: func() map[string]string { f := newFields("bad-scope-empty"); f["scope"] = ""; return f }, want: "scope"},
		{name: "scope invalid", build: func() map[string]string { f := newFields("bad-scope-global"); f["scope"] = "global"; return f }, want: "scope"},
		{name: "members empty array", build: func() map[string]string { f := newFields("zero-members"); f["members"] = "[]"; return f }, want: "至少"},
		{name: "members empty field", build: func() map[string]string { f := newFields("empty-members"); f["members"] = ""; return f }, want: "不能为空"},
		{name: "members too many", build: func() map[string]string { f := newFields("many-members"); f["members"] = many(33); return f }, want: "超过上限"},
		{name: "members malformed JSON", build: func() map[string]string { f := newFields("bad-json-members"); f["members"] = "not-json"; return f }, want: "JSON"},
		{name: "members unknown JSON field", build: func() map[string]string {
			f := newFields("unknown-member-field")
			f["members"] = `[{"localId":"lead","agent":"inst-a","model":"","extra":"x"}]`
			return f
		}, want: "unknown field"},
		{name: "member localId invalid", build: func() map[string]string {
			f := newFields("bad-localid")
			f["members"] = `[{"localId":"bad id","agent":"inst-a","model":""}]`
			return f
		}, want: "非法"},
		{name: "member localId duplicate case-insensitive", build: func() map[string]string {
			f := newFields("dup-localid")
			f["members"] = `[{"localId":"C1","agent":"inst-a","model":""},{"localId":"c1","agent":"inst-b","model":""}]`
			return f
		}, want: "重复"},
		{name: "member agent empty", build: func() map[string]string {
			f := newFields("empty-agent")
			f["members"] = `[{"localId":"lead","agent":"","model":""}]`
			return f
		}, want: "agent 不能为空"},
		{name: "member unknown instance", build: func() map[string]string {
			f := newFields("ghost-instance")
			f["members"] = `[{"localId":"lead","agent":"inst-ghost","model":""}]`
			return f
		}, want: "实例不存在"},
		{name: "member pending instance", build: func() map[string]string {
			f := newFields("pending-instance")
			f["members"] = `[{"localId":"lead","agent":"inst-pending","model":""}]`
			return f
		}, want: "不可用"},
		{name: "member model not in catalog", build: func() map[string]string {
			f := newFields("bad-model")
			f["members"] = `[{"localId":"lead","agent":"inst-a","model":"m-z"}]`
			return f
		}, want: "已探测模型列表"},
		{name: "member model without ModelOverride", build: func() map[string]string {
			f := newFields("no-override-model")
			f["members"] = `[{"localId":"lead","agent":"inst-nomodel","model":"m-a"}]`
			return f
		}, want: "ModelOverride"},
		{name: "preflight missing certificate", build: func() map[string]string {
			f := newFields("nocert-role")
			f["members"] = `[{"localId":"lead","agent":"inst-nocert","model":""}]`
			return f
		}, want: "校准证书"},
		{name: "workspace scope missing workspace", build: func() map[string]string {
			f := newFields("missing-workspace")
			f["scope"] = "workspace"
			f["workspace"] = ""
			return f
		}, want: "workspace"},
		{name: "workspace scope not opened", build: func() map[string]string {
			f := newFields("unopened-workspace")
			f["scope"] = "workspace"
			f["workspace"] = filepath.Join(t.TempDir(), "not-opened")
			return f
		}, want: "尚未打开"},
		{name: "unknown command field approval", build: func() map[string]string {
			f := newFields("unknown-field")
			f["approval"] = "always"
			return f
		}, want: "未知字段"},
		{name: "unknown command field description", build: func() map[string]string {
			f := newFields("unknown-field-description")
			f["description"] = "不应借 save 设置的描述"
			return f
		}, want: "未知字段"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := p45Submit(t, env.b, tc.build())
			if err == nil {
				t.Fatal("预期 save-role-template 拒绝，实际成功")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误需包含 %q，实际: %v", tc.want, err)
			}
		})
	}

	if files := p45AllCustomRoleFiles(t, env.globalDir, env.f.repo); len(files) != 0 {
		t.Fatalf("非法矩阵不得写入任何自定义角色文件：%v", files)
	}
	if after := env.b.Projection(); !reflect.DeepEqual(beforeProj, after) {
		t.Fatalf("非法矩阵不得改变投影/角色缓存：\nbefore=%+v\nafter=%+v", beforeProj, after)
	}
	if after := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, after) {
		t.Fatalf("非法矩阵不得触碰 Engine：\nbefore=%+v\nafter=%+v", beforeEngine, after)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("非法矩阵不得调用 Fake runner，实际 %d 次", got)
	}
}

// TestP45CreateCustomRoleRequiresOpenedWorkspaceAndGlobalDir 覆盖 workspace 未打开、globalDir 缺失的拒绝；
// 均零文件写入且不触碰 Engine。
func TestP45CreateCustomRoleRequiresOpenedWorkspaceAndGlobalDir(t *testing.T) {
	env := p45NewEnv(t)
	bNoWS := p2Backend(t, env.f,
		workbench.WithGlobalDir(env.globalDir),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDiscovery(p45DiscoveryProjection(env.instances)),
		workbench.WithDriverBoot(env.boot, env.instances),
	)
	err := p45Submit(t, bNoWS, p45Fields("ws-local", "WorkSpace Local", "Prompt.", "read-only", "workspace",
		env.f.repo, `[{"localId":"lead","agent":"inst-a","model":""}]`))
	if err == nil || !strings.Contains(err.Error(), "尚未打开") {
		t.Fatalf("未打开工作区创建 workspace 角色应拒绝并说明未打开：%v", err)
	}
	if _, statErr := os.Stat(p45RoleFile(env.globalDir, env.f.repo, "workspace", "ws-local")); !os.IsNotExist(statErr) {
		t.Fatalf("未打开工作区不得写入文件：%v", statErr)
	}

	bNoGlobal := p2Backend(t, env.f,
		workbench.WithWorkspaces(env.f.repo),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDiscovery(p45DiscoveryProjection(env.instances)),
		workbench.WithDriverBoot(env.boot, env.instances),
	)
	err = p45Submit(t, bNoGlobal, p45Fields("global-missing", "Global Missing", "Prompt.", "read-only", "user",
		env.f.repo, `[{"localId":"lead","agent":"inst-a","model":""}]`))
	if err == nil || !strings.Contains(err.Error(), "全局角色目录") {
		t.Fatalf("globalDir 缺失时创建 user 角色应拒绝并说明：%v", err)
	}
	if _, statErr := os.Stat(p45RoleFile(env.globalDir, env.f.repo, "workspace", "global-missing")); !os.IsNotExist(statErr) {
		t.Fatalf("globalDir 缺失不得改写工作区角色目录：%v", statErr)
	}
	if got := env.fake.requestCount(); got != 0 {
		t.Fatalf("拒绝创建不得调用 Fake runner：%d", got)
	}
}

// TestP45CreateCustomRoleRejectsExistingAndCrossLayerConflicts 验证重名/跨层遮蔽均拒绝且原文件字节不变；
// user 角色还会检查其它已配置工作区的 workspace 角色，避免在其生效工作区制造遮蔽。
func TestP45CreateCustomRoleRejectsExistingAndCrossLayerConflicts(t *testing.T) {
	t.Run("same-layer user duplicate", func(t *testing.T) {
		env := p45NewEnv(t)
		first := p45ValidFields("dup", env.f.repo)
		if err := p45Submit(t, env.b, first); err != nil {
			t.Fatalf("首次创建: %v", err)
		}
		path := p45RoleFile(env.globalDir, env.f.repo, "user", "dup")
		orig, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("读取首次模板: %v", err)
		}
		second := p45Fields("dup", "Changed Name", "Changed prompt.", "workspace-write", "user", env.f.repo,
			`[{"localId":"other","agent":"inst-b","model":""}]`)
		err = p45Submit(t, env.b, second)
		if err == nil || !strings.Contains(err.Error(), "占用") {
			t.Fatalf("同层重名应拒绝并说明占用：%v", err)
		}
		after, _ := os.ReadFile(path)
		if string(after) != string(orig) {
			t.Fatalf("重名拒绝不得改写已有模板：\nbefore=%q\nafter=%q", orig, after)
		}
		loaded, lerr := roles.Load("dup", env.globalDir, env.f.repo)
		if lerr != nil || loaded.Decl.Name != "Valid Name" || len(loaded.Decl.Members) != 1 || loaded.Decl.Members[0].ID != "lead" {
			t.Fatalf("已有角色应保持原样：loaded=%+v err=%v", loaded, lerr)
		}
	})

	t.Run("user then workspace same ID", func(t *testing.T) {
		env := p45NewEnv(t)
		if err := p45Submit(t, env.b, p45ValidFields("shared", env.f.repo)); err != nil {
			t.Fatalf("先创建 user 角色: %v", err)
		}
		userPath := p45RoleFile(env.globalDir, env.f.repo, "user", "shared")
		orig, _ := os.ReadFile(userPath)
		wsFields := p45Fields("shared", "WS Copy", "WS prompt.", "read-only", "workspace", env.f.repo,
			`[{"localId":"lead","agent":"inst-a","model":""}]`)
		err := p45Submit(t, env.b, wsFields)
		if err == nil || !strings.Contains(err.Error(), "占用") {
			t.Fatalf("workspace 创建与 user 同 ID 应拒绝：%v", err)
		}
		if _, statErr := os.Stat(p45RoleFile(env.globalDir, env.f.repo, "workspace", "shared")); !os.IsNotExist(statErr) {
			t.Fatalf("跨层冲突不得写工作区模板：%v", statErr)
		}
		after, _ := os.ReadFile(userPath)
		if string(after) != string(orig) {
			t.Fatalf("跨层冲突不得改写 user 模板")
		}
	})

	t.Run("workspace then user same ID", func(t *testing.T) {
		env := p45NewEnv(t)
		wsFields := p45Fields("shared", "WS Role", "WS prompt.", "read-only", "workspace", env.f.repo,
			`[{"localId":"lead","agent":"inst-a","model":""}]`)
		if err := p45Submit(t, env.b, wsFields); err != nil {
			t.Fatalf("先创建 workspace 角色: %v", err)
		}
		wsPath := p45RoleFile(env.globalDir, env.f.repo, "workspace", "shared")
		orig, _ := os.ReadFile(wsPath)
		err := p45Submit(t, env.b, p45ValidFields("shared", env.f.repo))
		if err == nil || !strings.Contains(err.Error(), "占用") {
			t.Fatalf("user 创建与当前 workspace 同 ID 应拒绝：%v", err)
		}
		if _, statErr := os.Stat(p45RoleFile(env.globalDir, env.f.repo, "user", "shared")); !os.IsNotExist(statErr) {
			t.Fatalf("跨层冲突不得写用户模板：%v", statErr)
		}
		after, _ := os.ReadFile(wsPath)
		if string(after) != string(orig) {
			t.Fatalf("跨层冲突不得改写工作区模板")
		}
	})

	t.Run("user ID conflicts with workspace role in another opened workspace", func(t *testing.T) {
		env := p45NewEnv(t)
		other := initTestRepo(t)
		bBoth := p2Backend(t, env.f,
			workbench.WithGlobalDir(env.globalDir),
			workbench.WithWorkspaces(env.f.repo, other),
			workbench.WithMissionRef("refs/heads/main"),
			workbench.WithDiscovery(p45DiscoveryProjection(env.instances)),
			workbench.WithDriverBoot(env.boot, env.instances),
		)
		wsFields := p45Fields("shadow", "Other WS Role", "Other prompt.", "read-only", "workspace", other,
			`[{"localId":"lead","agent":"inst-a","model":""}]`)
		if err := p45Submit(t, bBoth, wsFields); err != nil {
			t.Fatalf("在 other 工作区创建角色: %v", err)
		}
		wsPath := p45RoleFile(env.globalDir, other, "workspace", "shadow")
		orig, _ := os.ReadFile(wsPath)
		err := p45Submit(t, bBoth, p45ValidFields("shadow", env.f.repo))
		if err == nil || !strings.Contains(err.Error(), "占用") {
			t.Fatalf("user 角色与其它已配置工作区的 workspace 角色同 ID 应拒绝，避免遮蔽：%v", err)
		}
		if _, statErr := os.Stat(p45RoleFile(env.globalDir, env.f.repo, "user", "shadow")); !os.IsNotExist(statErr) {
			t.Fatalf("跨工作区冲突不得写用户模板：%v", statErr)
		}
		after, _ := os.ReadFile(wsPath)
		if string(after) != string(orig) {
			t.Fatalf("跨工作区冲突不得改写 other 工作区模板")
		}
		loaded, lerr := roles.Load("shadow", env.globalDir, other)
		if lerr != nil || loaded.Source != "workspace" || loaded.Decl.Name != "Other WS Role" {
			t.Fatalf("other 工作区角色应仍存在且未变：loaded=%+v err=%v", loaded, lerr)
		}
	})
}
