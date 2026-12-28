package workbench_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/roles"
	"coagents/internal/ui"
	"coagents/internal/verdict"
	"coagents/internal/workbench"
)

func p50DecodedJSON(t *testing.T, label string, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%s：JSON 无法解析（%v）：%s", label, err, raw)
	}
	return v
}

// TestP50CreateCustomRoleAdvancedFieldsScopesAndDefaults 覆盖 user/workspace 新建自定义角色：
// 带 schema=verdict + owns 两项 + 多成员/内容创建成功（落盘/Approval never/Projection 摘要/重启/
// RoleOptions/Owns 深拷贝）；旧 7 字段缺省仍 none/[]/never；显式 schema=none + owns=[] 成功；
// 全程文件/Projection/Engine/Fake 语义及未启动会话零变化。
func TestP50CreateCustomRoleAdvancedFieldsScopesAndDefaults(t *testing.T) {
	for _, scope := range []string{"user", "workspace"} {
		t.Run(scope, func(t *testing.T) {
			env := p45NewEnv(t)
			ws := env.f.repo
			engineBefore := env.f.eng.Projection()
			fakeBefore := env.fake.requestCount()
			members1 := `[{"localId":"lead","agent":"inst-a","model":"m-b"}]`
			members2 := `[{"localId":"lead","agent":"inst-a","model":"m-b"},{"localId":"audit","agent":"inst-b","model":""}]`

			// 1) 新建带显式 schema verdict + owns 两项（多成员/内容）。
			ownsTwo := []string{"outbox/report.md", "outbox/verdict.json"}
			auditFields := p45Fields("audit", "高级新建审计", "高级新建提示词。", "workspace-write", scope, ws, members2)
			auditFields["schema"] = "verdict"
			auditFields["owns"] = `["outbox/report.md","outbox/verdict.json"]`
			if err := p45Submit(t, env.b, auditFields); err != nil {
				t.Fatalf("新建带 schema=verdict/owns 两项的 audit 应成功: %v", err)
			}
			loaded, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(created advanced audit): %v", err)
			}
			wantMembers2 := []agent.MemberDecl{
				{ID: "lead", Agent: "inst-a", Model: "m-b"},
				{ID: "audit", Agent: "inst-b", Model: ""},
			}
			if loaded.Source != scope || !loaded.Modified || loaded.Decl.Disabled ||
				loaded.Decl.ID != "audit" || loaded.Decl.Name != "高级新建审计" ||
				loaded.Decl.Prompt != "高级新建提示词。" || loaded.Decl.Sandbox != "workspace-write" ||
				loaded.Decl.Approval != "never" || loaded.Decl.Schema != "verdict" ||
				!reflect.DeepEqual(loaded.Decl.Members, wantMembers2) {
				t.Fatalf("新建 audit 落盘字段不符：%+v", loaded.Decl)
			}
			p49AssertOwns(t, "新建 audit 落盘", loaded.Decl.Owns, ownsTwo)
			rt := p45FindRole(t, env.b.Projection().RoleTemplates, "audit")
			if !rt.Enabled || !rt.CustomEditable || rt.MembersEditable || rt.Source != scope ||
				rt.Name != "高级新建审计" || rt.Prompt != "高级新建提示词。" || rt.Sandbox != "workspace-write" ||
				rt.Approval != "never" || rt.Schema != "verdict" || rt.Error != "" || !rt.Modified {
				t.Fatalf("新建 audit Projection 摘要不符：%+v", rt)
			}
			p49AssertOwns(t, "新建 audit Projection", rt.Owns, ownsTwo)
			p45AssertRoleMembers(t, rt.Members, []ui.RoleMemberSummary{
				{LocalID: "lead", MemberID: "audit.lead", AgentID: "inst-a", Model: "m-b", ModelMode: "pick"},
				{LocalID: "audit", MemberID: "audit.audit", AgentID: "inst-b", Model: "", ModelMode: "follow"},
			})
			if opts := ui.NewController(env.b).View().RoleOptions; !p46HasString(opts, "audit") {
				t.Fatalf("新建带高级字段 audit 应出现在 RoleOptions：%v", opts)
			}

			// Owns 深拷贝：改 Projection/View 返回值不得污染缓存或后续读取。
			mutProj := env.b.Projection()
			for i := range mutProj.RoleTemplates {
				if mutProj.RoleTemplates[i].ID == "audit" && len(mutProj.RoleTemplates[i].Owns) > 0 {
					mutProj.RoleTemplates[i].Owns[0] = "outbox/mutated-created-proj.md"
				}
			}
			p49AssertOwns(t, "改新建 Projection 返回值后重读", p45FindRole(t, env.b.Projection().RoleTemplates, "audit").Owns, ownsTwo)
			mutView := ui.NewController(env.b).View()
			for i := range mutView.RoleTemplates {
				if mutView.RoleTemplates[i].ID == "audit" && len(mutView.RoleTemplates[i].Owns) > 0 {
					mutView.RoleTemplates[i].Owns[0] = "outbox/mutated-created-view.md"
				}
			}
			p49AssertOwns(t, "改新建 View 返回值后重读",
				p45FindRole(t, ui.NewController(env.b).View().RoleTemplates, "audit").Owns, ownsTwo)

			// 重启后高级字段仍持久化。
			b1 := p46NewRestartBackend(t, env)
			rtRestart := p45FindRole(t, b1.Projection().RoleTemplates, "audit")
			if !rtRestart.Enabled || !rtRestart.CustomEditable || rtRestart.Source != scope ||
				rtRestart.Approval != "never" || rtRestart.Schema != "verdict" ||
				rtRestart.Name != "高级新建审计" || rtRestart.Prompt != "高级新建提示词。" ||
				rtRestart.Sandbox != "workspace-write" {
				t.Fatalf("重启后新建 audit 摘要不符：%+v", rtRestart)
			}
			p49AssertOwns(t, "重启后新建 audit Projection", rtRestart.Owns, ownsTwo)
			loadedRestart, err := roles.Load("audit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("重启 roles.Load(created audit): %v", err)
			}
			p49AssertOwns(t, "重启后新建 audit 落盘", loadedRestart.Decl.Owns, ownsTwo)
			if loadedRestart.Decl.Schema != "verdict" || loadedRestart.Decl.Approval != "never" ||
				loadedRestart.Decl.Name != "高级新建审计" {
				t.Fatalf("重启后新建 audit 落盘高级字段不符：%+v", loadedRestart.Decl)
			}

			// 2) 旧 7 字段创建（无 schema/owns）→ 缺省 none/[]/never。
			legacyFields := p45Fields("legacy", "旧七字段新建", "旧七字段新建提示词。", "read-only", scope, ws, members1)
			if err := p45Submit(t, env.b, legacyFields); err != nil {
				t.Fatalf("旧 7 字段新建 legacy 应成功: %v", err)
			}
			legacyLoaded, err := roles.Load("legacy", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(legacy): %v", err)
			}
			if legacyLoaded.Source != scope || legacyLoaded.Decl.Name != "旧七字段新建" ||
				legacyLoaded.Decl.Prompt != "旧七字段新建提示词。" || legacyLoaded.Decl.Sandbox != "read-only" ||
				legacyLoaded.Decl.Approval != "never" || legacyLoaded.Decl.Schema != "none" ||
				len(legacyLoaded.Decl.Owns) != 0 || len(legacyLoaded.Decl.Members) != 1 {
				t.Fatalf("旧 7 字段新建默认高级字段不符（应 never/none/[]）：%+v", legacyLoaded.Decl)
			}
			rtLegacy := p45FindRole(t, env.b.Projection().RoleTemplates, "legacy")
			if !rtLegacy.Enabled || !rtLegacy.CustomEditable || rtLegacy.Source != scope ||
				rtLegacy.Approval != "never" || rtLegacy.Schema != "none" || len(rtLegacy.Owns) != 0 ||
				rtLegacy.Name != "旧七字段新建" {
				t.Fatalf("旧 7 字段新建摘要不符：%+v", rtLegacy)
			}

			// 3) 显式 schema=none + owns=[] 创建成功。
			explicitFields := p45Fields("explicit", "显式清空新建", "显式清空新建提示词。", "read-only", scope, ws, members1)
			explicitFields["schema"] = "none"
			explicitFields["owns"] = "[]"
			if err := p45Submit(t, env.b, explicitFields); err != nil {
				t.Fatalf("显式 schema=none/owns=[] 新建 explicit 应成功: %v", err)
			}
			explicitLoaded, err := roles.Load("explicit", env.globalDir, ws)
			if err != nil {
				t.Fatalf("roles.Load(explicit): %v", err)
			}
			if explicitLoaded.Source != scope || explicitLoaded.Decl.Approval != "never" ||
				explicitLoaded.Decl.Schema != "none" || len(explicitLoaded.Decl.Owns) != 0 ||
				explicitLoaded.Decl.Name != "显式清空新建" || explicitLoaded.Decl.Prompt != "显式清空新建提示词。" {
				t.Fatalf("显式 none/[] 新建落盘不符：%+v", explicitLoaded.Decl)
			}
			rtExplicit := p45FindRole(t, env.b.Projection().RoleTemplates, "explicit")
			if !rtExplicit.Enabled || rtExplicit.Approval != "never" || rtExplicit.Schema != "none" ||
				len(rtExplicit.Owns) != 0 || rtExplicit.Name != "显式清空新建" {
				t.Fatalf("显式 none/[] 新建摘要不符：%+v", rtExplicit)
			}
			opts := ui.NewController(env.b).View().RoleOptions
			if !p46HasString(opts, "audit") || !p46HasString(opts, "legacy") || !p46HasString(opts, "explicit") {
				t.Fatalf("新建的 audit/legacy/explicit 应均在 RoleOptions：%v", opts)
			}
			if got := env.f.eng.Projection(); !reflect.DeepEqual(engineBefore, got) {
				t.Fatalf("新建自定义角色不得改 Engine/会话：before=%+v after=%+v", engineBefore, got)
			}
			if got := env.fake.requestCount(); got != fakeBefore {
				t.Fatalf("新建自定义角色不得调用 Fake：before=%d after=%d", fakeBefore, got)
			}
		})
	}
}

// TestP50CreatedAdvancedRoleStartsAndFreezesNewSession 覆盖创建带 schema=verdict + owns 两项的只读
// 自定义角色后设为默认角色并启动新会话：ws-1 FrozenRules audit.lead 与 Fake 请求均携带新
// SchemaName/Schema/Owns 两项/Approval=never；随后同工作区再建/启动 ws-2，旧 ws-1 仍保持原冻结字段。
func TestP50CreatedAdvancedRoleStartsAndFreezesNewSession(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	prompt := "创建时带 verdict/owns 的只读默认角色 prompt"
	ownsTwo := []string{"outbox/report.md", "outbox/verdict.json"}
	fields := p45Fields("audit", "新建高级默认审计", prompt, "read-only", "user", ws,
		`[{"localId":"lead","agent":"inst-a","model":"m-b"}]`)
	fields["schema"] = "verdict"
	fields["owns"] = `["outbox/report.md","outbox/verdict.json"]`
	if err := p45Submit(t, env.b, fields); err != nil {
		t.Fatalf("创建带高级字段的只读自定义角色: %v", err)
	}
	if err := env.m3.OpenWorkspace(ws); err != nil {
		t.Fatalf("M3 OpenWorkspace: %v", err)
	}
	if err := env.m3.SetDefaultRole("audit"); err != nil {
		t.Fatalf("SetDefaultRole(audit): %v", err)
	}
	if err := env.m3.SubmitInput("P50 新建高级角色首会话启动"); err != nil {
		t.Fatalf("新建高级角色作为默认只读角色启动应成功: %v", err)
	}
	oldRunID, oldRunState := p2CurrentRun(t, env.f, "ws-1")
	oldStep := p2StepByKind(t, oldRunState, engine.StepKindInitial)
	p2WaitStep(t, env.f, oldRunID, oldStep.ID, engine.StepDone)

	engineAfterOld := env.f.eng.Projection()
	oldSess, ok := engineAfterOld.Sessions["ws-1"]
	if !ok || !oldSess.Frozen || oldSess.DefaultRole != "audit" {
		t.Fatalf("夹具前提：ws-1 应为冻结的 audit 旧会话：%+v", engineAfterOld.Sessions)
	}
	var oldRole *agent.FrozenRole
	for i := range oldSess.FrozenRules.Roles {
		if string(oldSess.FrozenRules.Roles[i].Member) == "audit.lead" {
			oldRole = &oldSess.FrozenRules.Roles[i]
			break
		}
	}
	if oldRole == nil || oldRole.Prompt != prompt || oldRole.SchemaName != "verdict" ||
		!reflect.DeepEqual(oldRole.Owns, ownsTwo) || string(oldRole.Approval) != "never" {
		t.Fatalf("ws-1 audit.lead 应冻结创建时的 schema=verdict/owns 两项/approval=never：%+v", oldRole)
	}
	wantSchemaJSON, err := verdict.SchemaByName("verdict")
	if err != nil {
		t.Fatalf("verdict.SchemaByName(verdict): %v", err)
	}
	wantVerdictSchema := p50DecodedJSON(t, "verdict schema", wantSchemaJSON)
	requests1 := env.fake.requests()
	if len(requests1) != 1 ||
		!reflect.DeepEqual(p50DecodedJSON(t, "ws-1 request schema", requests1[0].Role.Schema), wantVerdictSchema) ||
		!reflect.DeepEqual(requests1[0].Role.Owns, ownsTwo) || string(requests1[0].Role.Approval) != "never" ||
		requests1[0].Role.Prompt != prompt {
		t.Fatalf("ws-1 Fake 请求应携带创建时的新 schema/owns/approval/prompt：%+v", requests1)
	}
	oldRoleSnapshot := *oldRole
	oldRequestsSnapshot := append([]agent.Request(nil), requests1...)

	// 同工作区新建第二个会话并启动：应继承 audit 并再次冻结创建时的高级字段。
	if err := env.m3.NewSession(); err != nil {
		t.Fatalf("同工作区 NewSession: %v", err)
	}
	newDraft := p2FindSession(t, env.b.Projection(), env.b.Projection().ActiveSessionID)
	if newDraft.ID != "ws-2" || newDraft.Frozen || newDraft.Dir != ws || newDraft.DefaultRole != "audit" ||
		newDraft.Run != nil {
		t.Fatalf("新会话草稿应同工作区继承 audit 且未冻结：%+v", newDraft)
	}
	if err := env.m3.SubmitInput("P50 新建高级角色第二会话启动"); err != nil {
		t.Fatalf("第二会话首条输入启动应成功: %v", err)
	}
	newRunID, newRunState := p2CurrentRun(t, env.f, "ws-2")
	newStep := p2StepByKind(t, newRunState, engine.StepKindInitial)
	p2WaitStep(t, env.f, newRunID, newStep.ID, engine.StepDone)

	finalEngine := env.f.eng.Projection()
	newSess, ok := finalEngine.Sessions["ws-2"]
	if !ok || !newSess.Frozen || newSess.DefaultRole != "audit" {
		t.Fatalf("ws-2 应冻结为 audit：%+v", finalEngine.Sessions)
	}
	var newRole *agent.FrozenRole
	for i := range newSess.FrozenRules.Roles {
		if string(newSess.FrozenRules.Roles[i].Member) == "audit.lead" {
			newRole = &newSess.FrozenRules.Roles[i]
			break
		}
	}
	if newRole == nil || newRole.Prompt != prompt || newRole.SchemaName != "verdict" ||
		!reflect.DeepEqual(newRole.Owns, ownsTwo) || string(newRole.Approval) != "never" {
		t.Fatalf("ws-2 audit.lead 应冻结创建时的 schema=verdict/owns 两项/approval=never：%+v", newRole)
	}

	// 旧 ws-1 的冻结字段不因新会话启动而改变。
	oldFinal, ok := finalEngine.Sessions["ws-1"]
	if !ok || !oldFinal.Frozen {
		t.Fatalf("旧 ws-1 仍应保留：%+v", finalEngine.Sessions)
	}
	var oldRoleFinal *agent.FrozenRole
	for i := range oldFinal.FrozenRules.Roles {
		if string(oldFinal.FrozenRules.Roles[i].Member) == "audit.lead" {
			oldRoleFinal = &oldFinal.FrozenRules.Roles[i]
			break
		}
	}
	if oldRoleFinal == nil || !reflect.DeepEqual(*oldRoleFinal, oldRoleSnapshot) {
		t.Fatalf("旧 ws-1 audit.lead 冻结字段不应变化：before=%+v after=%+v", oldRoleSnapshot, oldRoleFinal)
	}
	requests2 := env.fake.requests()
	if len(requests2) != 2 {
		t.Fatalf("两个会话应各调用 Fake 一次：%d", len(requests2))
	}
	oldReq, gotOldReq := oldRequestsSnapshot[0], requests2[0]
	if gotOldReq.SessionID != oldReq.SessionID || gotOldReq.MemberID != oldReq.MemberID ||
		gotOldReq.RunID != oldReq.RunID || gotOldReq.Prompt != oldReq.Prompt ||
		gotOldReq.Role.Prompt != oldReq.Role.Prompt ||
		!reflect.DeepEqual(p50DecodedJSON(t, "ws-1 old request schema", gotOldReq.Role.Schema), wantVerdictSchema) ||
		!reflect.DeepEqual(gotOldReq.Role.Owns, oldReq.Role.Owns) ||
		string(gotOldReq.Role.Approval) != string(oldReq.Role.Approval) {
		t.Fatalf("旧 Fake 请求不应因第二会话而改变：before=%+v after=%+v", oldRequestsSnapshot[0], requests2[0])
	}
	if requests2[1].RunID != newRunID || requests2[1].MemberID != "audit.lead" ||
		!reflect.DeepEqual(p50DecodedJSON(t, "ws-2 request schema", requests2[1].Role.Schema), wantVerdictSchema) ||
		!reflect.DeepEqual(requests2[1].Role.Owns, ownsTwo) || string(requests2[1].Role.Approval) != "never" ||
		requests2[1].Role.Prompt != prompt {
		t.Fatalf("ws-2 Fake 请求应携带创建时的新 schema/owns/approval/prompt：%+v", requests2[1])
	}
}

// TestP50CreateCustomRoleAdvancedInvalidMatrix 覆盖 save-role-template 的 schema/owns 非法矩阵：
// schema 空/大小写/前后空格/未知；owns 非 JSON/null/对象/字符串/尾随垃圾/数字/null 元素/非 outbox/
// 点段/.git/空元素/未闭合/尾逗号/33 项超上限；approval=never 与 enabled=false 仍未知字段拒绝。
// 每条错误包含字段与“未写入”，文件/Projection/Engine/Fake 零副作用且不创建角色。
func TestP50CreateCustomRoleAdvancedInvalidMatrix(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	members := `[{"localId":"lead","agent":"inst-a","model":"m-b"}]`
	beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
	beforeProj := env.b.Projection()
	beforeEngine := env.f.eng.Projection()
	beforeFake := env.fake.requestCount()
	baseFields := func() map[string]string {
		return p45Fields("brandnew", "不应创建的新角色", "不应创建的提示词。", "read-only", "user", ws, members)
	}
	assertZero := func(stage string) {
		t.Helper()
		if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
			t.Fatalf("%s：失败不得改任何角色文件：\nbefore=%v\nafter=%v", stage, beforeFiles, got)
		}
		if got := env.b.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("%s：失败不得污染 Projection/缓存：\nbefore=%+v\nafter=%+v", stage, beforeProj, got)
		}
		if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
			t.Fatalf("%s：失败不得改 Engine：before=%+v after=%+v", stage, beforeEngine, got)
		}
		if got := env.fake.requestCount(); got != beforeFake {
			t.Fatalf("%s：失败不得调用 Fake：before=%d after=%d", stage, beforeFake, got)
		}
		if p45HasRole(env.b.Projection().RoleTemplates, "brandnew") {
			t.Fatalf("%s：失败不得创建 brandnew：%+v", stage, env.b.Projection().RoleTemplates)
		}
		if opts := ui.NewController(env.b).View().RoleOptions; p46HasString(opts, "brandnew") {
			t.Fatalf("%s：失败后 RoleOptions 不得含 brandnew：%v", stage, opts)
		}
	}

	for _, bad := range []string{"", "REVIEW", " review", "review ", "unknown"} {
		t.Run("invalid_schema_"+bad, func(t *testing.T) {
			fields := baseFields()
			fields["schema"] = bad
			err := p45Submit(t, env.b, fields)
			if err == nil || !strings.Contains(err.Error(), "schema") || !strings.Contains(err.Error(), "未写入") ||
				!strings.Contains(err.Error(), "none|review|verdict|questions|plan") {
				t.Fatalf("schema=%q 应拒绝并说明允许值/未写入：%v", bad, err)
			}
			assertZero("schema=" + bad)
		})
	}

	ownsBad := []struct{ name, raw string }{
		{name: "not json", raw: "not json"},
		{name: "null", raw: "null"},
		{name: "object", raw: "{}"},
		{name: "string", raw: `"x"`},
		{name: "trailing garbage", raw: `["outbox/report.md"] trailing`},
		{name: "number element", raw: `[1]`},
		{name: "null element", raw: `[null]`},
		{name: "non outbox", raw: `["src/x.go"]`},
		{name: "dotdot", raw: `["outbox/../x"]`},
		{name: "dotgit", raw: `["outbox/.git/x"]`},
		{name: "empty element", raw: `[""]`},
		{name: "unclosed", raw: `[`},
		{name: "trailing comma", raw: `["outbox/report.md",]`},
	}
	for _, tc := range ownsBad {
		t.Run("invalid_owns_"+tc.name, func(t *testing.T) {
			fields := baseFields()
			fields["owns"] = tc.raw
			err := p45Submit(t, env.b, fields)
			if err == nil || !strings.Contains(err.Error(), "owns") || !strings.Contains(err.Error(), "未写入") {
				t.Fatalf("非法 owns=%q 应拒绝并定位 owns/未写入：%v", tc.raw, err)
			}
			assertZero("owns=" + tc.name)
		})
	}
	t.Run("invalid_owns_over_limit", func(t *testing.T) {
		items := make([]string, 33)
		for i := range items {
			items[i] = fmt.Sprintf("outbox/p50-%02d.json", i)
		}
		raw, err := json.Marshal(items)
		if err != nil {
			t.Fatalf("marshal >limit owns: %v", err)
		}
		fields := baseFields()
		fields["owns"] = string(raw)
		err = p45Submit(t, env.b, fields)
		if err == nil || !strings.Contains(err.Error(), "owns") || !strings.Contains(err.Error(), "最多") ||
			!strings.Contains(err.Error(), "未写入") {
			t.Fatalf("超上限 owns 应拒绝并说明上限/未写入：%v", err)
		}
		assertZero("owns over limit")
	})

	t.Run("approval_even_never_still_unknown", func(t *testing.T) {
		fields := baseFields()
		fields["approval"] = "never"
		err := p45Submit(t, env.b, fields)
		if err == nil || !strings.Contains(err.Error(), "未知字段") || !strings.Contains(err.Error(), "approval") ||
			!strings.Contains(err.Error(), "未写入") && !strings.Contains(err.Error(), "save-role-template") {
			t.Fatalf("save 带 approval=never 仍应未知字段拒绝：%v", err)
		}
		assertZero("save approval=never")
	})
	t.Run("enabled_still_unknown", func(t *testing.T) {
		fields := baseFields()
		fields["enabled"] = "false"
		err := p45Submit(t, env.b, fields)
		if err == nil || !strings.Contains(err.Error(), "未知字段") || !strings.Contains(err.Error(), "enabled") {
			t.Fatalf("save 带 enabled 应未知字段拒绝：%v", err)
		}
		assertZero("save enabled=false")
	})
}

// TestP50LegacyNoBootCreateStillValidatesOwnsPaths 覆盖 boot==nil 创建路径：preflightRoleTemplate 对
// boot nil 直接返回，但非法 owns 路径仍被显式 roles.ValidateTemplate(next) 拒绝且零副作用；合法
// schema/owns 在 legacy 后端仍可创建并持久化 Approval never。
func TestP50LegacyNoBootCreateStillValidatesOwnsPaths(t *testing.T) {
	env := p45NewEnv(t)
	ws := env.f.repo
	bLegacy := p2Backend(t, env.f,
		workbench.WithGlobalDir(env.globalDir),
		workbench.WithWorkspaces(ws),
		workbench.WithMissionRef("refs/heads/main"),
		workbench.WithDiscovery(p45DiscoveryProjection(env.instances)),
		workbench.WithDriverBoot(nil, env.instances),
	)
	beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
	beforeProj := bLegacy.Projection()
	beforeEngine := env.f.eng.Projection()
	beforeFake := env.fake.requestCount()
	members := `[{"localId":"lead","agent":"inst-a","model":"m-b"}]`

	badFields := p45Fields("legacybad", "legacy 不应创建", "legacy 不应创建提示词。", "read-only", "user", ws, members)
	badFields["schema"] = "verdict"
	badFields["owns"] = `["outbox/../x"]`
	err := p45Submit(t, bLegacy, badFields)
	if err == nil || !strings.Contains(err.Error(), "owns") || !strings.Contains(err.Error(), "未写入") {
		t.Fatalf("boot==nil 时非法 owns 路径创建仍必须拒绝：%v", err)
	}
	if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
		t.Fatalf("legacy 非法 owns 拒绝不得改角色文件：\nbefore=%v\nafter=%v", beforeFiles, got)
	}
	if got := bLegacy.Projection(); !reflect.DeepEqual(beforeProj, got) {
		t.Fatalf("legacy 非法 owns 拒绝不得污染 Projection：\nbefore=%+v\nafter=%+v", beforeProj, got)
	}
	if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
		t.Fatalf("legacy 非法 owns 拒绝不得改 Engine：before=%+v after=%+v", beforeEngine, got)
	}
	if got := env.fake.requestCount(); got != beforeFake {
		t.Fatalf("legacy 非法 owns 拒绝不得调用 Fake：before=%d after=%d", beforeFake, got)
	}

	ownsTwo := []string{"outbox/report.md", "outbox/verdict.json"}
	goodFields := p45Fields("legacygood", "legacy 合法高级", "legacy 合法高级提示词。", "read-only", "user", ws, members)
	goodFields["schema"] = "questions"
	goodFields["owns"] = `["outbox/report.md","outbox/verdict.json"]`
	if err := p45Submit(t, bLegacy, goodFields); err != nil {
		t.Fatalf("boot==nil 合法 schema/owns 创建应成功: %v", err)
	}
	loaded, err := roles.Load("legacygood", env.globalDir, ws)
	if err != nil {
		t.Fatalf("roles.Load(legacygood): %v", err)
	}
	if loaded.Decl.Approval != "never" || loaded.Decl.Schema != "questions" ||
		loaded.Decl.Name != "legacy 合法高级" || loaded.Decl.Prompt != "legacy 合法高级提示词。" ||
		loaded.Decl.Sandbox != "read-only" {
		t.Fatalf("legacy 合法高级创建落盘字段不符：%+v", loaded.Decl)
	}
	p49AssertOwns(t, "legacy 合法高级创建落盘", loaded.Decl.Owns, ownsTwo)
	rt := p45FindRole(t, bLegacy.Projection().RoleTemplates, "legacygood")
	if !rt.Enabled || !rt.CustomEditable || rt.Approval != "never" || rt.Schema != "questions" ||
		rt.Name != "legacy 合法高级" || rt.Sandbox != "read-only" {
		t.Fatalf("legacy 合法高级创建 Projection 摘要不符：%+v", rt)
	}
	p49AssertOwns(t, "legacy 合法高级创建 Projection", rt.Owns, ownsTwo)
	if got := env.fake.requestCount(); got != beforeFake {
		t.Fatalf("legacy 合法高级创建不得调用 Fake：before=%d after=%d", beforeFake, got)
	}
}

// TestP51CreateAdvancedConflictAndPreflightFailuresZeroSideEffects 覆盖 Round50 可选建议：
// 合法 schema=verdict + owns 两项的创建请求在重复角色 ID（内置 analyst 走保留名校验；已存在自定义
// dupe 走“占用/拒绝重复创建/跨层遮蔽”）或成员缺证书导致预检失败时被拒；预检错误含“预检失败/
// 未写入”。逐案断言文件快照/Projection/Engine/Fake 零变化、无新角色，旧非法矩阵保持不动。
func TestP51CreateAdvancedConflictAndPreflightFailuresZeroSideEffects(t *testing.T) {
	const ownsTwoRaw = `["outbox/report.md","outbox/verdict.json"]`
	membersOK := `[{"localId":"lead","agent":"inst-a","model":"m-b"}]`
	withLegalAdvanced := func(fields map[string]string) map[string]string {
		fields["schema"] = "verdict"
		fields["owns"] = ownsTwoRaw
		return fields
	}

	t.Run("duplicate builtin analyst ID with legal verdict owns", func(t *testing.T) {
		env := p45NewEnv(t)
		ws := env.f.repo
		beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
		beforeProj := env.b.Projection()
		beforeEngine := env.f.eng.Projection()
		beforeFake := env.fake.requestCount()
		fields := withLegalAdvanced(p45Fields("analyst", "不应覆盖内置", "不应覆盖内置 prompt。", "read-only", "user", ws, membersOK))
		err := p45Submit(t, env.b, fields)
		if err == nil || !strings.Contains(err.Error(), "内置角色保留名") ||
			!strings.Contains(err.Error(), "不能新建") || !strings.Contains(err.Error(), "内置角色") {
			t.Fatalf("合法高级字段 + 内置重复 ID 应按既有保留名冲突文案拒绝：%v", err)
		}
		if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
			t.Fatalf("内置冲突失败不得改任何角色文件：before=%v after=%v", beforeFiles, got)
		}
		if got := env.b.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("内置冲突失败不得污染 Projection：before=%+v after=%+v", beforeProj, got)
		}
		if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
			t.Fatalf("内置冲突失败不得改 Engine：before=%+v after=%+v", beforeEngine, got)
		}
		if got := env.fake.requestCount(); got != beforeFake {
			t.Fatalf("内置冲突失败不得调用 Fake：before=%d after=%d", beforeFake, got)
		}
	})

	t.Run("duplicate existing custom ID with legal verdict owns", func(t *testing.T) {
		env := p45NewEnv(t)
		ws := env.f.repo
		if err := p45Submit(t, env.b, withLegalAdvanced(p45Fields("dupe", "已存在合法高级", "已存在合法高级 prompt。", "read-only", "user", ws, membersOK))); err != nil {
			t.Fatalf("预置合法高级自定义角色 dupe: %v", err)
		}
		beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
		beforeProj := env.b.Projection()
		beforeEngine := env.f.eng.Projection()
		beforeFake := env.fake.requestCount()
		dup := withLegalAdvanced(p45Fields("dupe", "重复 ID 不应落盘", "重复 ID 不应落盘 prompt。", "read-only", "user", ws, membersOK))
		err := p45Submit(t, env.b, dup)
		if err == nil || !strings.Contains(err.Error(), "已被内置角色或") ||
			!strings.Contains(err.Error(), "占用") || !strings.Contains(err.Error(), "拒绝重复创建") {
			t.Fatalf("合法高级字段 + 已存在自定义重复 ID 应按既有冲突文案拒绝：%v", err)
		}
		if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
			t.Fatalf("自定义重复 ID 失败不得改任何角色文件：before=%v after=%v", beforeFiles, got)
		}
		if got := env.b.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("自定义重复 ID 失败不得污染 Projection：before=%+v after=%+v", beforeProj, got)
		}
		if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
			t.Fatalf("自定义重复 ID 失败不得改 Engine：before=%+v after=%+v", beforeEngine, got)
		}
		if got := env.fake.requestCount(); got != beforeFake {
			t.Fatalf("自定义重复 ID 失败不得调用 Fake：before=%d after=%d", beforeFake, got)
		}
		if rt := p45FindRole(t, env.b.Projection().RoleTemplates, "dupe"); rt.Name != "已存在合法高级" ||
			rt.Schema != "verdict" || !reflect.DeepEqual(rt.Owns, []string{"outbox/report.md", "outbox/verdict.json"}) {
			t.Fatalf("重复 ID 失败后既有 dupe 摘要应保持原样：%+v", rt)
		}
	})

	t.Run("preflight missing certificate with legal verdict owns", func(t *testing.T) {
		env := p45NewEnv(t)
		ws := env.f.repo
		beforeFiles := p46SnapshotRoleFiles(t, env.globalDir, ws)
		beforeProj := env.b.Projection()
		beforeEngine := env.f.eng.Projection()
		beforeFake := env.fake.requestCount()
		membersNoCert := `[{"localId":"lead","agent":"inst-nocert","model":""}]`
		fields := withLegalAdvanced(p45Fields("preflightfail", "合法高级预检失败", "合法高级字段但成员缺证书。", "read-only", "user", ws, membersNoCert))
		err := p45Submit(t, env.b, fields)
		if err == nil || !strings.Contains(err.Error(), "预检失败") || !strings.Contains(err.Error(), "未写入") {
			t.Fatalf("合法高级字段 + 缺证书成员应预检失败并说明未写入：%v", err)
		}
		if p45HasRole(env.b.Projection().RoleTemplates, "preflightfail") {
			t.Fatalf("预检失败不得创建 preflightfail：%+v", env.b.Projection().RoleTemplates)
		}
		if got := p46SnapshotRoleFiles(t, env.globalDir, ws); !reflect.DeepEqual(beforeFiles, got) {
			t.Fatalf("预检失败不得改任何角色文件：before=%v after=%v", beforeFiles, got)
		}
		if got := env.b.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("预检失败不得污染 Projection：before=%+v after=%+v", beforeProj, got)
		}
		if got := env.f.eng.Projection(); !reflect.DeepEqual(beforeEngine, got) {
			t.Fatalf("预检失败不得改 Engine：before=%+v after=%+v", beforeEngine, got)
		}
		if got := env.fake.requestCount(); got != beforeFake {
			t.Fatalf("预检失败不得调用 Fake：before=%d after=%d", beforeFake, got)
		}
	})
}
