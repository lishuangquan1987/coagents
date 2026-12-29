package roles

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/verdict"
)

func TestBuiltinDefaultsOverrideRestore(t *testing.T) {
	userDir := t.TempDir()
	wsDir := t.TempDir()

	// Builtins exist with §10.3 boundaries and Chinese prompts.
	all, err := Builtins()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("builtins = %d, want 3", len(all))
	}
	byID := map[string]Template{}
	for _, tpl := range all {
		byID[tpl.Decl.ID] = tpl
	}
	for _, id := range []string{"analyst", "coder", "reviewer"} {
		tpl, ok := byID[id]
		if !ok {
			t.Fatalf("missing builtin %s", id)
		}
		if tpl.Modified {
			t.Fatalf("builtin %s should not be Modified without override", id)
		}
		if len(tpl.Members) != 1 || tpl.Members[0].MemberID != agent.MemberID(id+"."+id) {
			t.Fatalf("builtin %s default member = %+v", id, tpl.Members)
		}
		if len(tpl.Decl.Owns) == 0 {
			t.Fatalf("builtin %s missing outbox owns", id)
		}
		for _, own := range tpl.Decl.Owns {
			if !strings.HasPrefix(own, "outbox/") {
				t.Fatalf("role %s own %q not outbox", id, own)
			}
		}
	}
	an := byID["analyst"]
	if an.Decl.Sandbox != "read-only" || an.Decl.Approval != "never" {
		t.Fatalf("analyst sandbox/approval = %s/%s", an.Decl.Sandbox, an.Decl.Approval)
	}
	for _, kw := range []string{"目标", "非目标", "AC-", "约束", "风险", "blocking", "plan.json", "reviewAll", "finalVerdict", "同一个文件只能有一个", "verdict.json", "不重新实现代码"} {
		if !strings.Contains(an.Decl.Prompt, kw) {
			t.Errorf("analyst prompt missing %q", kw)
		}
	}
	co := byID["coder"]
	if co.Decl.Sandbox != "workspace-write" {
		t.Fatalf("coder sandbox = %s", co.Decl.Sandbox)
	}
	for _, kw := range []string{"spec.md", "owns", "commit", "report.md", "逐条回应", "已修", "不重写已完成"} {
		if !strings.Contains(co.Decl.Prompt, kw) {
			t.Errorf("coder prompt missing %q", kw)
		}
	}
	re := byID["reviewer"]
	if re.Decl.Sandbox != "read-only" || re.Decl.Schema != "review" {
		t.Fatalf("reviewer sandbox/schema = %s/%s", re.Decl.Sandbox, re.Decl.Schema)
	}
	for _, kw := range []string{"只读", "spec.md", "base...head", "blocker", "major", "minor", "行号", "review.json", "整段重写"} {
		if !strings.Contains(re.Decl.Prompt, kw) {
			t.Errorf("reviewer prompt missing %q", kw)
		}
	}

	// User override via SaveOverride.
	userOver := an
	userOver.Decl.Name = "用户分析师"
	userOver.Decl.Prompt = "用户自定义提示词"
	if err := SaveOverride(userDir, userOver); err != nil {
		t.Fatalf("SaveOverride: %v", err)
	}
	got, err := Load("analyst", userDir, wsDir)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Modified || got.Source != "user" || got.Decl.Prompt != "用户自定义提示词" {
		t.Fatalf("user override not applied: %+v", got)
	}

	// Workspace override wins over user.
	wsTOML := strings.Replace(string(mustReadBuiltin(t, "analyst")), `name = "需求分析师"`, `name = "工作区分析师"`, 1)
	wsPath := filepath.Join(wsDir, ".coagents", "roles", "analyst.toml")
	if err := os.MkdirAll(filepath.Dir(wsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wsPath, []byte(wsTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = Load("analyst", userDir, wsDir)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Modified || got.Source != "workspace" || got.Decl.Name != "工作区分析师" {
		t.Fatalf("workspace override not winning: %+v", got)
	}

	// RestoreDefault removes only user override; workspace still effective.
	if err := RestoreDefault(userDir, "analyst"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(userDir, "roles", "analyst.toml")); !os.IsNotExist(err) {
		t.Fatalf("user override not removed: %v", err)
	}
	got, err = Load("analyst", userDir, wsDir)
	if err != nil || got.Source != "workspace" {
		t.Fatalf("after restore with ws override: %+v err=%v", got, err)
	}
	if err := os.Remove(wsPath); err != nil {
		t.Fatal(err)
	}
	got, err = Load("analyst", userDir, wsDir)
	if err != nil || got.Modified || got.Decl.Name != "需求分析师" {
		t.Fatalf("after removing ws override expected clean builtin, got %+v err=%v", got, err)
	}

	// Custom role in user dir + disable support.
	custom := "id = \"security\"\nname = \"安全审计\"\ndisabled = true\nsandbox = \"read-only\"\nschema = \"review\"\nprompt = '''\n你是安全审计员。\n'''\n"
	if err := os.WriteFile(filepath.Join(userDir, "roles", "security.toml"), []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	list, err := LoadAll(userDir, wsDir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tpl := range list {
		if tpl.Decl.ID == "security" {
			found = true
			if !tpl.Decl.Disabled {
				t.Fatalf("custom role disabled flag lost: %+v", tpl.Decl)
			}
		}
	}
	if !found {
		t.Fatal("LoadAll missing custom role security")
	}
}

// TestRestoreWorkspaceDefaultOnlyRemovesWorkspaceOverride 锁定工作区覆盖恢复的精确边界：
// 只删除 <workspace>/.coagents/roles/<id>.toml，不触碰用户覆盖、其它角色与非法 id；
// 删除后按 workspace>user>builtin 重新生效（露出用户覆盖）。
func TestRestoreWorkspaceDefaultOnlyRemovesWorkspaceOverride(t *testing.T) {
	userDir := t.TempDir()
	wsDir := t.TempDir()
	an, err := Builtin("analyst")
	if err != nil {
		t.Fatal(err)
	}
	userAnalyst := an
	userAnalyst.Decl.Name = "用户分析师"
	userAnalyst.Decl.Prompt = "用户级提示词\n第二行"
	if err := SaveOverride(userDir, userAnalyst); err != nil {
		t.Fatalf("SaveOverride analyst: %v", err)
	}
	wsAnalyst := an
	wsAnalyst.Decl.Name = "工作区分析师"
	wsAnalyst.Decl.Prompt = "工作区提示词"
	if err := SaveWorkspaceOverride(wsDir, wsAnalyst); err != nil {
		t.Fatalf("SaveWorkspaceOverride analyst: %v", err)
	}
	co, err := Builtin("coder")
	if err != nil {
		t.Fatal(err)
	}
	userCoder := co
	userCoder.Decl.Name = "用户 coder"
	if err := SaveOverride(userDir, userCoder); err != nil {
		t.Fatalf("SaveOverride coder: %v", err)
	}
	userAnalystPath := filepath.Join(userDir, "roles", "analyst.toml")
	userCoderPath := filepath.Join(userDir, "roles", "coder.toml")
	wsAnalystPath := filepath.Join(wsDir, ".coagents", "roles", "analyst.toml")
	userAnalystBytes := p7ReadFile(t, userAnalystPath)
	userCoderBytes := p7ReadFile(t, userCoderPath)

	got, err := Load("analyst", userDir, wsDir)
	if err != nil || got.Source != "workspace" || got.Decl.Name != "工作区分析师" {
		t.Fatalf("前置：工作区覆盖应优先生效，got=%+v err=%v", got, err)
	}

	// 非法 id 必须报错且不删除任何文件（防止路径逃逸到其它角色/目录）。
	for _, id := range []string{"", ".", "..", "../analyst", "a/b", `a\b`} {
		if err := RestoreWorkspaceDefault(wsDir, id); err == nil {
			t.Fatalf("RestoreWorkspaceDefault 应拒绝非法 id %q", id)
		}
	}
	if _, err := os.Stat(wsAnalystPath); err != nil {
		t.Fatalf("非法 id 调用不得删除工作区覆盖: %v", err)
	}
	if got := p7ReadFile(t, userAnalystPath); string(got) != string(userAnalystBytes) {
		t.Fatal("非法 id 调用不得改动用户覆盖字节")
	}

	// 只删工作区覆盖：其它角色只有用户覆盖时恢复是无副作用 no-op，不得连带删除用户覆盖。
	if err := RestoreWorkspaceDefault(wsDir, "coder"); err != nil {
		t.Fatalf("RestoreWorkspaceDefault(coder) 无工作区覆盖时应 nil: %v", err)
	}
	if got := p7ReadFile(t, userCoderPath); string(got) != string(userCoderBytes) {
		t.Fatal("恢复无工作区覆盖的角色不得改动其用户覆盖")
	}
	if tpl, err := Load("coder", userDir, wsDir); err != nil || tpl.Source != "user" || tpl.Decl.Name != "用户 coder" {
		t.Fatalf("coder 应仍由用户覆盖生效：%+v err=%v", tpl, err)
	}

	if err := RestoreWorkspaceDefault(wsDir, "analyst"); err != nil {
		t.Fatalf("RestoreWorkspaceDefault analyst: %v", err)
	}
	if _, err := os.Stat(wsAnalystPath); !os.IsNotExist(err) {
		t.Fatalf("工作区覆盖应被删除: %v", err)
	}
	if got := p7ReadFile(t, userAnalystPath); string(got) != string(userAnalystBytes) {
		t.Fatal("恢复工作区默认不得改动用户覆盖字节")
	}
	if got := p7ReadFile(t, userCoderPath); string(got) != string(userCoderBytes) {
		t.Fatal("恢复工作区默认不得改动其它角色的用户覆盖")
	}
	got, err = Load("analyst", userDir, wsDir)
	if err != nil || got.Source != "user" || got.Decl.Name != "用户分析师" || got.Decl.Prompt != "用户级提示词\n第二行" {
		t.Fatalf("删除工作区覆盖后应露出完整用户覆盖：%+v err=%v", got, err)
	}
	// 幂等：工作区覆盖已不存在再恢复仍为 nil。
	if err := RestoreWorkspaceDefault(wsDir, "analyst"); err != nil {
		t.Fatalf("重复 RestoreWorkspaceDefault 应 nil: %v", err)
	}
	if tpl, err := Load("analyst", userDir, wsDir); err != nil || tpl.Source != "user" {
		t.Fatalf("重复恢复不得影响用户覆盖：%+v err=%v", tpl, err)
	}
}

func p7ReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s: %v", path, err)
	}
	return b
}

func TestTemplateReadIsSnapshotReadOnly(t *testing.T) {
	before, err := Builtin("reviewer")
	if err != nil {
		t.Fatal(err)
	}
	tampered := before
	tampered.Decl.Prompt = "被外部篡改"
	tampered.Decl.Owns[0] = "outbox/hacked.json"
	tampered.Members[0].Model.Selected = "hacked-model"

	after, err := Builtin("reviewer")
	if err != nil {
		t.Fatal(err)
	}
	if after.Decl.Prompt != before.Decl.Prompt || after.Decl.Owns[0] != "outbox/review.json" || after.Members[0].Model.Selected != "" {
		t.Fatal("mutating returned template changed stored builtin snapshot")
	}

	// Freeze keeps prompt, digest, permissions, schema, owns and model state immutable.
	tpl, err := Parse([]byte(`id = "coder"
name = "代码"
sandbox = "workspace-write"
approval = "never"
agent = "inst-a"
model = "model-a"
schema = "none"
owns = ["outbox/report.md"]
prompt = '''
中文提示词第一行
保持完整
'''
[[member]]
id = "coder-1"
[[member]]
id = "coder-2"
agent = "inst-b"
model = "model-b"
`))
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := Freeze(tpl)
	if err != nil {
		t.Fatal(err)
	}
	if len(frozen) != 2 {
		t.Fatalf("frozen count = %d, want 2", len(frozen))
	}
	if frozen[0].PromptDigest == "" || frozen[0].Prompt != tpl.Decl.Prompt {
		t.Fatalf("frozen prompt/digest mismatch: %+v", frozen[0])
	}
	frozen[0].Owns[0] = "mutated"
	frozen[0].Prompt = "mutated"
	again, _ := Freeze(tpl)
	if again[0].Owns[0] != "outbox/report.md" || again[0].Prompt != tpl.Decl.Prompt {
		t.Fatal("mutating frozen role altered recompiled template snapshot")
	}
	if again[0].ToRoleSpec().Owns[0] != "outbox/report.md" {
		t.Fatal("ToRoleSpec must preserve outbox owns for outbox, not package scope")
	}
}

func TestMultipleMembersKeepPerMemberBindingAndId(t *testing.T) {
	tpl, err := Parse([]byte(`id = "coder"
name = "代码"
sandbox = "workspace-write"
agent = "inst-default"
model = "model-default"
owns = ["outbox/report.md"]
prompt = "p"
[[member]]
id = "coder-1"
agent = "inst-one"
model = "model-one"
[[member]]
id = "coder-2"
agent = "inst-two"
[[member]]
id = "coder-3"
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(tpl.Members) != 3 {
		t.Fatalf("members = %d", len(tpl.Members))
	}
	m0, m1, m2 := tpl.Members[0], tpl.Members[1], tpl.Members[2]
	if m0.MemberID != "coder.coder-1" || m1.MemberID != "coder.coder-2" || m2.MemberID != "coder.coder-3" {
		t.Fatalf("member IDs = %s, %s, %s", m0.MemberID, m1.MemberID, m2.MemberID)
	}
	if m0.AgentID != "inst-one" || m0.Model.InstanceID != "inst-one" || m0.Model.Mode != "pick" || m0.Model.Selected != "model-one" {
		t.Fatalf("member0 binding = %+v", m0)
	}
	// Member with agent override and no model follows THAT instance's default, never sibling's model.
	if m1.AgentID != "inst-two" || m1.Model.InstanceID != "inst-two" || m1.Model.Mode != "follow" || m1.Model.Selected != "" {
		t.Fatalf("member1 must follow inst-two default, got %+v", m1.Model)
	}
	if m2.AgentID != "inst-default" || m2.Model.InstanceID != "inst-default" || m2.Model.Mode != "follow" || m2.Model.Selected != "" {
		t.Fatalf("member2 must follow role instance default, got %+v", m2.Model)
	}
	frozen, err := Freeze(tpl)
	if err != nil {
		t.Fatal(err)
	}
	if frozen[1].Model.Selected != "" || frozen[0].Model.Selected != "model-one" {
		t.Fatalf("frozen model choices leaked across members: %+v", frozen)
	}

	// Reject duplicate and separator-containing local IDs.
	for _, bad := range []string{
		"id = \"coder\"\nprompt = \"p\"\n[[member]]\nid = \"a\"\n[[member]]\nid = \"a\"\n",
		"id = \"coder\"\nprompt = \"p\"\n[[member]]\nid = \"a.b\"\n",
		"id = \"bad.role\"\nprompt = \"p\"\n",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Fatalf("expected parse/validation error for:\n%s", bad)
		}
	}
}

func TestRoleOwnsOutboxNotPackageScope(t *testing.T) {
	tpls, err := Builtins()
	if err != nil {
		t.Fatal(err)
	}
	for _, tpl := range tpls {
		frozen, err := Freeze(tpl)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range frozen {
			for _, own := range f.Owns {
				if !strings.HasPrefix(own, "outbox/") {
					t.Fatalf("role own %q is not outbox", own)
				}
			}
		}
	}

	// A plan package claiming role outbox paths must be rejected by the package validator,
	// and vice versa package owns must not become role outbox owns.
	planJSON := `{"packages":[{"id":"WP-1","goal":"g","owns":["outbox/spec.md"],"depends":[],"ac":[]}]}` + "\n"
	if _, err := verdict.ValidatePlan([]byte(planJSON), verdict.PlanOptions{}); err == nil {
		t.Fatal("package owns must reject role outbox paths")
	}
	// Role owns grammar rejects repo paths.
	bad := `id = "x"\nprompt = "p"\nsandbox = "read-only"\nowns = ["internal/foo"]\n`
	if _, err := Parse([]byte(bad)); err == nil {
		t.Fatal("role owns containing non-outbox repo path must be rejected")
	}
}

func TestTOMLParserStringsEscapesAndInvalidSaveKeepsPrevious(t *testing.T) {
	// Double-quoted escapes + single-quote string + comments + multiline Chinese prompt.
	src := "# comment\nid = 'custom'\nname = \"自定义\\\"角色\\\"\"\ndescription = \"第一行\" # trailing\nsandbox = \"read-only\"\nprompt = '''\n第一行：#不是注释，含\"引号\"与\\反斜杠\n第二行：路径 C:\\work 保留\n'''\nowns = [\n  \"outbox/a.json\", # inline comment\n  'outbox/b.md',\n]\n"
	tpl, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("Parse TOML subset: %v", err)
	}
	if tpl.Decl.Name != `自定义"角色"` {
		t.Fatalf("escaped name = %q", tpl.Decl.Name)
	}
	if !strings.Contains(tpl.Decl.Prompt, `#不是注释，含"引号"与\反斜杠`) || !strings.Contains(tpl.Decl.Prompt, `C:\work`) {
		t.Fatalf("multiline literal prompt mangled: %q", tpl.Decl.Prompt)
	}
	if len(tpl.Decl.Owns) != 2 || tpl.Decl.Owns[1] != "outbox/b.md" {
		t.Fatalf("multiline array owns = %+v", tpl.Decl.Owns)
	}

	userDir := t.TempDir()
	base, _ := Parse([]byte(`id = "coder"` + "\n" + `name = "good"` + "\n" + `prompt = "ok"` + "\n"))
	if err := SaveOverride(userDir, base); err != nil {
		t.Fatal(err)
	}
	// Invalid draft must not overwrite existing file on disk.
	for _, invalid := range []Template{
		{Decl: base.Decl},
		{Decl: agent.RoleDecl{ID: "coder", Name: "bad", Prompt: "p", Owns: []string{"../escape"}}},
	} {
		// inject duplicate member to guarantee validation failure
		invalid.Decl.Members = []agent.MemberDecl{{ID: "dup"}, {ID: "dup"}}
		if err := SaveOverride(userDir, invalid); err == nil {
			t.Fatal("SaveOverride must reject invalid draft")
		}
	}
	got, err := Load("coder", userDir, "")
	if err != nil || got.Decl.Name != "good" {
		t.Fatalf("invalid draft replaced valid override: %+v err=%v", got, err)
	}
}

func TestValidateEntryBinding(t *testing.T) {
	tpls, err := Builtins()
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := Freeze(tpls...)
	if err != nil {
		t.Fatal(err)
	}
	instances := map[string]Instance{
		"inst-full": {ID: "inst-full", Status: agent.AgentAvailable, Caps: agent.Caps{Sandbox: true, ModelOverride: true}, Models: []agent.ModelInfo{{ID: "m1"}}},
		"inst-nosb": {ID: "inst-nosb", Status: agent.AgentAvailable, Caps: agent.Caps{Sandbox: false, ModelOverride: false}},
	}
	bindings := []agent.SessionBinding{}
	for _, f := range frozen {
		bindings = append(bindings, agent.SessionBinding{
			Member: f.Member, AgentID: "inst-full",
			ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "inst-full"},
		})
	}
	if err := ValidateEntryBinding(frozen, bindings, "analyst", instances); err != nil {
		t.Fatalf("valid binding rejected: %v", err)
	}

	// Model pick on instance without ModelOverride -> error.
	badPick := append([]agent.SessionBinding(nil), bindings...)
	badPick[1].ModelChoice = agent.ModelChoice{Mode: "pick", InstanceID: "inst-nosb", Selected: "m1"}
	if err := ValidateEntryBinding(frozen, badPick, "analyst", instances); err == nil {
		t.Fatal("pick on ModelOverride=false must fail")
	}

	// Selected model unknown in known instance.Models -> error.
	badModel := append([]agent.SessionBinding(nil), bindings...)
	badModel[1].ModelChoice = agent.ModelChoice{Mode: "pick", InstanceID: "inst-full", Selected: "does-not-exist"}
	if err := ValidateEntryBinding(frozen, badModel, "analyst", instances); err == nil {
		t.Fatal("unknown explicit model must not silently fall back")
	}

	// Unconfigured instance -> error.
	badInst := append([]agent.SessionBinding(nil), bindings...)
	badInst[1].ModelChoice.InstanceID = "missing-inst"
	if err := ValidateEntryBinding(frozen, badInst, "analyst", instances); err == nil || !strings.Contains(err.Error(), "missing-inst") {
		t.Fatalf("missing instance must be reported: %v", err)
	}

	// Sandbox required but instance has Caps.Sandbox=false -> error.
	sandboxless := map[string]Instance{"inst-nosb": instances["inst-nosb"]}
	noSBBind := make([]agent.SessionBinding, len(bindings))
	for i := range bindings {
		noSBBind[i] = bindings[i]
		noSBBind[i].AgentID = "inst-nosb"
		noSBBind[i].ModelChoice.InstanceID = "inst-nosb"
	}
	if err := ValidateEntryBinding(frozen, noSBBind, "analyst", sandboxless); err == nil {
		t.Fatal("read-only role on Sandbox=false instance must fail")
	}

	// Empty defaultRole not present or disabled roles fail.
	if err := ValidateEntryBinding(frozen, bindings, "ghost", instances); err == nil {
		t.Fatal("unknown defaultRole must fail")
	}
	disabledFrozen := append([]agent.FrozenRole(nil), frozen...)
	for i := range disabledFrozen {
		disabledFrozen[i].Disabled = true
	}
	if err := ValidateEntryBinding(disabledFrozen, bindings, "analyst", instances); err == nil {
		t.Fatal("all-disabled roles must fail")
	}
}

func mustReadBuiltin(t *testing.T, id string) []byte {
	t.Helper()
	b, err := builtinFS.ReadFile("builtin/" + id + ".toml")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTOMLCRLFInputAccepted(t *testing.T) {
	b := []byte("id = \"coder\"\r\nname = \"代码编写者\"\r\nsandbox = \"workspace-write\"\r\napproval = \"never\"\r\nschema = \"none\"\r\nprompt = '''\r\n第一行\r\n第二行\r\n'''\r\nowns = [\"outbox/report.md\"]\r\n[[member]]\r\nid = \"coder-1\"\r\n")
	tpl, err := Parse(b)
	if err != nil {
		t.Fatalf("CRLF TOML rejected: %v", err)
	}
	if len(tpl.Members) != 1 || tpl.Decl.Prompt != "第一行\r\n第二行\r\n" {
		t.Fatalf("unexpected parsed CRLF template: %+v", tpl.Decl)
	}
}
