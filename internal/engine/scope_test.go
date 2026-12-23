package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"coagents/internal/agent"
)

func TestUnknownRemoteWriteBlocksOnlyKnownConflictingScopeAndDeclaredDeps(t *testing.T) {
	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatalf("OpenScopeManager: %v", err)
	}
	defer func() { _ = sm.Close() }()

	curlDesc := DescribeScope(DescribeInput{
		Plan:         agent.ActionPlan{ID: "a1", Tool: "curl", Operation: "post"},
		Command:      "curl -X POST https://example.invalid/api -d x=1",
		RepoIdentity: "repo-main",
	}, DefaultToolProfile("acp"))
	if curlDesc.Write.Complete {
		t.Fatalf("curl 网络写不得判为 Complete=true: %+v", curlDesc.Write)
	}
	if curlDesc.Write.UnknownCause == "" {
		t.Fatalf("Unknown 写必须保留 UnknownCause")
	}
	pipeDesc := DescribeScope(DescribeInput{
		Plan:         agent.ActionPlan{ID: "a2", Tool: "bash", Operation: "exec"},
		Command:      "go build ./... | tee build.log",
		RepoIdentity: "repo-main",
	}, DefaultToolProfile("acp"))
	if pipeDesc.Write.Complete || pipeDesc.Read.Complete {
		t.Fatalf("shell 管道命令读写都必须 Unknown: %+v", pipeDesc)
	}

	if _, err := sm.Reserve(ScopeIntent{
		IntentID:     "ghost-remote",
		Member:       "coder.c1",
		RunID:        "run-1",
		RepoIdentity: "repo-main",
		Paths:        []string{"repo/a"},
		UnknownKinds: []string{"remote-write", "cloud-task"},
		UnknownWrite: true,
		Revision:     1,
	}); err != nil {
		t.Fatalf("Reserve ghost-remote: %v", err)
	}

	writeB := ScopeRequest{
		Plan:          agent.ActionPlan{ID: "p-b", MemberID: "coder.c2", Tool: "fs/write_text_file", Operation: "write"},
		Write:         DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo-main", Resource: "repo/b"}}},
		ScopeRevision: 1,
		Member:        "coder.c2",
		RunID:         "run-2",
		Kind:          "tool",
		Frozen:        ScopePermission{Sandbox: agent.SandboxPolicy("workspace-write")},
		RepoIdentity:  "repo-main",
	}
	if dec := sm.Admit(writeB); dec.Allowed || dec.Status != ScopeBlocked {
		t.Fatalf("存在 Unknown 远程写屏障时 repo/b 写必须被阻断: %+v", dec)
	}

	pub := writeB
	pub.Kind = "publish"
	pub.Plan.Tool = "publish"
	pub.Write.Keys = []DomainKey{{Kind: "path", Identity: "repo-main", Resource: "repo/a"}}
	if dec := sm.Admit(pub); dec.Allowed || dec.Status != ScopeBlocked {
		t.Fatalf("存在 Unknown 屏障时发布必须被阻断: %+v", dec)
	}

	disjoint, evidence := ScopeDomainsDisjoint(
		DomainSet{Complete: true, Keys: []DomainKey{{Kind: "deps", Identity: "repo-main", Resource: "lock-1"}}},
		DomainSet{Complete: true, Keys: []DomainKey{{Kind: "deps", Identity: "repo-main", Resource: "lock-2"}}},
	)
	if !disjoint || evidence == "" {
		t.Fatalf("不相交的完整 deps 域应可证 disjoint 且给出证据: %v %q", disjoint, evidence)
	}

	// 单独验证已知写者与写域冲突（干净 manager，无 Unknown 屏障）。
	sm2, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatalf("OpenScopeManager2: %v", err)
	}
	defer func() { _ = sm2.Close() }()
	if _, err := sm2.Reserve(ScopeIntent{
		IntentID: "w-a", Member: "coder.c1", RunID: "run-1", RepoIdentity: "repo-main",
		Paths: []string{"repo/a"}, Deps: []string{"lock-1"}, Revision: 1,
	}); err != nil {
		t.Fatalf("Reserve w-a: %v", err)
	}
	overlapDep := writeB
	overlapDep.RepoIdentity = "repo-main"
	overlapDep.Write.Keys = []DomainKey{{Kind: "deps", Identity: "repo-main", Resource: "lock-1"}}
	if dec := sm2.Admit(overlapDep); dec.Allowed {
		t.Fatalf("与已预留 deps lock-1 重叠必须阻断: %+v", dec)
	}
	nonOverlap := writeB
	nonOverlap.RepoIdentity = "repo-main"
	nonOverlap.Write.Keys = []DomainKey{{Kind: "path", Identity: "repo-main", Resource: "repo/c/main.go"}}
	dec := sm2.Admit(nonOverlap)
	if !dec.Allowed || dec.Status != ScopeAdmitted || dec.Evidence == "" {
		t.Fatalf("与已预留 repo/a、lock-1 不相交的完整域应放行并带 disjoint 证据: %+v", dec)
	}
}

func TestUnknownBlocksNewRepoPathAndPublication(t *testing.T) {
	dir := t.TempDir()
	sm1, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sm1.Reserve(ScopeIntent{
		IntentID: "old-a-unknown", Member: "coder.a", RunID: "run-old", SessionID: "sess-old",
		RepoIdentity: "repo-main", Paths: []string{"repo/a"},
		UnknownKinds: []string{"unresolved-command"}, UnknownWrite: true, Revision: 3,
	}); err != nil {
		t.Fatal(err)
	}
	sm2, err := OpenScopeManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sm1.Close() }()
	defer func() { _ = sm2.Close() }()

	reqB := ScopeRequest{
		Write:         DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo-main", Resource: "repo/b"}}},
		ScopeRevision: 3,
		Member:        "coder.b",
		RunID:         "run-new",
		SessionID:     "sess-new",
		Kind:          "tool",
		Frozen:        ScopePermission{Sandbox: "workspace-write"},
		RepoIdentity:  "repo-main",
	}
	if dec := sm2.Admit(reqB); dec.Allowed || dec.Status != ScopeBlocked {
		t.Fatalf("旧声明含 Unknown 时，另一会话写 repo/b 必须阻断: %+v", dec)
	}
	reqPub := reqB
	reqPub.Kind = "publish"
	if dec := sm2.Admit(reqPub); dec.Allowed {
		t.Fatalf("旧声明含 Unknown 时发布必须阻断: %+v", dec)
	}

	// C2 补充断言：权限未冻结（Sandbox 为空）一律 Denied；Write.Complete=false 即使 Read.Complete=true 也 Blocked。
	noPerm := reqB
	noPerm.Frozen = ScopePermission{}
	if dec := sm2.Admit(noPerm); dec.Allowed || dec.Status != ScopeDenied {
		t.Fatalf("未提供冻结权限必须 Denied: %+v", dec)
	}
	unknownWriteKnownRead := reqB
	unknownWriteKnownRead.Write = DomainSet{Complete: false, UnknownCause: "mcp unknown write"}
	unknownWriteKnownRead.Read = DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo-main", Resource: "repo/z"}}}
	unknownWriteKnownRead.ToolName = "mcp_custom_rpc"
	if dec := sm2.Admit(unknownWriteKnownRead); dec.Allowed || dec.Status != ScopeBlocked {
		t.Fatalf("Write 为 Unknown 时即使 Read 完整也必须 Blocked: %+v", dec)
	}
}

func TestReadOnlyModelRPCNeedsSharedScopeCheck(t *testing.T) {
	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sm.Close() }()

	if _, err := sm.Reserve(ScopeIntent{
		IntentID: "writer-1", Member: "coder.1", RunID: "run-1", RepoIdentity: "repo-main",
		Paths: []string{"repo/a"}, UnknownScopes: []string{"mcp-shared-state"}, Revision: 1,
	}); err != nil {
		t.Fatal(err)
	}

	writeByRO := ScopeRequest{
		Kind:     "rpc",
		ToolName: "fs/write_text_file",
		Write:    DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo-main", Resource: "repo/a/x.go"}}},
		Frozen:   ScopePermission{RoleID: "reviewer", Sandbox: "read-only", ReadOnly: true},
	}
	if dec := sm.Admit(writeByRO); dec.Allowed || dec.Status != ScopeDenied {
		t.Fatalf("只读角色写请求必须 Denied: %+v", dec)
	}

	overlapRead := ScopeRequest{
		Kind:     "rpc",
		ToolName: "fs/read_text_file",
		Read:     DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo-main", Resource: "repo/a/sub/file.go"}}},
		Write:    DomainSet{Complete: true},
		Frozen:   ScopePermission{RoleID: "reviewer", Sandbox: "read-only", ReadOnly: true},
	}
	if dec := sm.Admit(overlapRead); dec.Allowed || dec.Status != ScopeBlocked {
		t.Fatalf("只读 reviewer 读与活跃写者重叠子树必须 Blocked: %+v", dec)
	}

	unknownMCP := ScopeRequest{
		Kind:     "rpc",
		ToolName: "mcp_provider_op",
		Read:     DomainSet{Complete: false, UnknownCause: "unknown MCP provider"},
		Write:    DomainSet{Complete: false, UnknownCause: "unknown MCP provider"},
		Frozen:   ScopePermission{RoleID: "reviewer", Sandbox: "read-only", ReadOnly: true},
	}
	if dec := sm.Admit(unknownMCP); dec.Allowed {
		t.Fatalf("只读 reviewer 未知 provider RPC 不得直接放行: %+v", dec)
	}

	if _, err := sm.RequestCancel("writer-1"); err != nil {
		t.Fatal(err)
	}
	// I4：Cancelling 期间即使 Read/Write 完整且路径不相交的共享只读 RPC 也阻断；本地 UI 草稿仍放行。
	disjointRO := ScopeRequest{
		Kind: "rpc", ToolName: "fs/read_text_file",
		Read:   DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo-main", Resource: "other/readme.md"}}},
		Write:  DomainSet{Complete: true},
		Frozen: ScopePermission{RoleID: "reviewer", Sandbox: "read-only"},
	}
	if dec := sm.Admit(disjointRO); dec.Allowed || dec.Status != ScopeBlocked {
		t.Fatalf("Cancelling 期间不相交的共享只读 RPC 也必须 Blocked: %+v", dec)
	}
	modelTurn := ScopeRequest{
		Kind: "model", ToolName: "session/prompt",
		Read:   DomainSet{Complete: true},
		Write:  DomainSet{Complete: true},
		Frozen: ScopePermission{RoleID: "reviewer", Sandbox: "read-only"},
	}
	if dec := sm.Admit(modelTurn); dec.Allowed {
		t.Fatalf("Cancelling 期间模型回合不得并跑: %+v", dec)
	}

	// 成熟 fs/read_text_file 在真实临时 Workspace 下解析为仓库内相对路径。
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "repo", "c"), 0o755); err != nil {
		t.Fatal(err)
	}
	desc := DescribeScope(DescribeInput{
		Plan:         agent.ActionPlan{Tool: "fs/read_text_file", Operation: "read"},
		Args:         json.RawMessage(`{"path":"repo/c/readme.md"}`),
		Workspace:    ws,
		RepoIdentity: "repo-main",
	}, DefaultToolProfile("acp"))
	if !desc.Read.Complete || len(desc.Read.Keys) != 1 || !desc.Write.Complete || len(desc.Write.Keys) != 0 {
		t.Fatalf("成熟 fs/read_text_file profile 应解析出完整单文件读域与明确无写域: %+v", desc)
	}
	if desc.Read.Keys[0].Resource != "repo/c/readme.md" {
		t.Fatalf("Resource 应为仓库相对正斜杠路径，实际: %s", desc.Read.Keys[0].Resource)
	}

	// 逃逸/盘符/绝对路径一律 Unknown。
	for _, badPath := range []string{"../escape.go", "C:/Windows/x.txt", "/etc/passwd", "$DIR/x.go"} {
		badDesc := DescribeScope(DescribeInput{
			Plan:      agent.ActionPlan{Tool: "fs/read_text_file"},
			Args:      json.RawMessage(`{"path":"` + badPath + `"}`),
			Workspace: ws,
		}, DefaultToolProfile("acp"))
		if badDesc.Read.Complete || badDesc.Write.Complete {
			t.Fatalf("路径 %s 必须判 Unknown: %+v", badPath, badDesc)
		}
	}

	// go test：含 $ / ... / -exec / 未白名单 flag 一律 Unknown，-run 配对值不误判为包路径。
	for _, cmd := range []string{
		"go test ./$PKG", "go test ./...", "go test -exec=evil ./pkg", "go test -unknownflag TestFoo ./pkg", "go test 'TestFoo' ./pkg",
	} {
		gd := DescribeScope(DescribeInput{
			Plan: agent.ActionPlan{Tool: "go test"}, Command: cmd, RepoIdentity: "repo-main",
		}, DefaultToolProfile("acp"))
		if gd.Write.Complete {
			t.Fatalf("命令 %q 不得判为 Complete=true: %+v", cmd, gd.Write)
		}
	}
	gdOK := DescribeScope(DescribeInput{
		Plan: agent.ActionPlan{Tool: "go test"}, Command: "go test -run TestFoo -count 1 ./pkg ./internal/foo", RepoIdentity: "repo-main",
	}, DefaultToolProfile("acp"))
	if !gdOK.Write.Complete || len(gdOK.Write.Keys) != 3 { // 2 个包路径 + go-build-cache 共 3 键
		t.Fatalf("合法 go test 参数解析不符: %+v", gdOK.Write)
	}

	smClean, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = smClean.Close() }()
	if _, err := smClean.Reserve(ScopeIntent{
		IntentID: "w-known", Member: "coder.1", RunID: "run-1", RepoIdentity: "repo-main",
		Paths: []string{"repo/a"}, Revision: 1,
	}); err != nil {
		t.Fatal(err)
	}
	roReq := ScopeRequest{
		Kind: "tool", ToolName: "fs/read_text_file",
		Read: desc.Read, Write: desc.Write,
		Frozen: ScopePermission{RoleID: "reviewer", Sandbox: "read-only", ReadOnly: true},
	}
	if dec := smClean.Admit(roReq); !dec.Allowed {
		t.Fatalf("成熟 profile 不相交只读文件请求应过域检查后放行: %+v", dec)
	}
}

func TestPureUiDraftCanRenderWhileWriterBlocked(t *testing.T) {
	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sm.Close() }()

	if _, err := sm.Reserve(ScopeIntent{
		IntentID: "blocked-writer", Member: "coder.1", RunID: "run-1",
		RepoIdentity: "repo-main", Paths: []string{"repo/a"},
		UnknownKinds: []string{"unresolved-side-effect"}, UnknownWrite: true, Revision: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sm.RequestCancel("blocked-writer"); err != nil {
		t.Fatal(err)
	}

	uiDraft := ScopeRequest{
		Kind: "ui-draft", PureUI: true, LocalOnly: true,
		Read:   DomainSet{Complete: false, UnknownCause: "ui draft"},
		Write:  DomainSet{Complete: false, UnknownCause: "ui draft"},
		Frozen: ScopePermission{Sandbox: "read-only"},
	}
	if dec := sm.Admit(uiDraft); !dec.Allowed || dec.Status != ScopeAdmitted {
		t.Fatalf("纯 UI 草稿在写者被阻断/Cancelling 时仍可渲染: %+v", dec)
	}

	notPure := uiDraft
	notPure.ToolName = "fs/write_text_file"
	notPure.Write = DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo-main", Resource: "repo/a/new.txt"}}}
	if dec := sm.Admit(notPure); dec.Allowed {
		t.Fatalf("带共享工具写的伪 UI 草稿必须阻断: %+v", dec)
	}
}

func TestUnknownEmptySetDoesNotProveDisjoint(t *testing.T) {
	a := DomainSet{Complete: false, Keys: nil}
	b := DomainSet{Complete: false, Keys: []DomainKey{}}
	if disjoint, reason := ScopeDomainsDisjoint(a, b); disjoint || reason == "" {
		t.Fatalf("空 Keys 的 Unknown DomainSet 不得判为 disjoint: %v %q", disjoint, reason)
	}
	complete := DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo", Resource: "a"}}}
	if disjoint, _ := ScopeDomainsDisjoint(complete, b); disjoint {
		t.Fatal("Complete 集合与 Unknown 空集合不能证明 disjoint")
	}
	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sm.Close() }()
	if _, err := sm.Reserve(ScopeIntent{
		IntentID: "u-empty", Member: "m1", RunID: "r1", RepoIdentity: "repo",
		UnknownKinds: []string{"unknown"}, UnknownWrite: true, Revision: 1,
	}); err != nil {
		t.Fatal(err)
	}
	dec := sm.Admit(ScopeRequest{
		Kind:   "tool",
		Write:  DomainSet{Complete: false, Keys: []DomainKey{}},
		Read:   DomainSet{Complete: false, Keys: nil},
		Frozen: ScopePermission{Sandbox: "workspace-write"},
	})
	if dec.Allowed {
		t.Fatalf("两个 Keys 为空的 Unknown DomainSet 在 Admit 中必须判冲突阻断: %+v", dec)
	}
}

func TestDescribeMatureProfilesAndAliases(t *testing.T) {
	profile := DefaultToolProfile("acp")
	repo := t.TempDir()
	wsDir := filepath.Join(repo, "repo")
	if err := os.MkdirAll(filepath.Join(wsDir, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	w := DescribeScope(DescribeInput{
		Plan:         agent.ActionPlan{Tool: "fs/write_text_file", Operation: "write"},
		Args:         json.RawMessage(`{"path":"./a/x.go"}`),
		Workspace:    wsDir,
		RepoIdentity: "repo-main",
	}, profile)
	if !w.Write.Complete || len(w.Write.Keys) != 1 {
		t.Fatalf("fs/write_text_file 写域应 Complete 且仅一个键: %+v", w.Write)
	}
	if w.Write.Keys[0].Kind != "path" || w.Write.Keys[0].Identity != "repo-main" || w.Write.Keys[0].Resource != "a/x.go" {
		t.Fatalf("写键 Kind/Identity/仓库相对 Resource 不符: %+v", w.Write.Keys[0])
	}
	if NormalizeScopePath("./repo/a/") != NormalizeScopePath(`repo\a\`) {
		t.Fatalf("路径别名规范化不一致")
	}

	bad := DescribeScope(DescribeInput{
		Plan:         agent.ActionPlan{ID: "keep-me", Tool: "fs/write_text_file"},
		Args:         json.RawMessage(`{"path":"$TARGET"}`),
		Workspace:    wsDir,
		RepoIdentity: "repo-main",
	}, profile)
	if bad.Write.Complete || bad.Write.UnknownCause == "" || bad.OriginalPlan.ID != "keep-me" {
		t.Fatalf("动态变量路径必须 Unknown 且保留原 ActionPlan 与 UnknownCause: %+v", bad)
	}
	roName := DescribeScope(DescribeInput{
		Plan:    agent.ActionPlan{Tool: "custom-read-only-magic"},
		Command: "do-something",
	}, profile)
	if roName.Write.Complete || roName.Read.Complete {
		t.Fatal("工具名自称 read-only 不能判 Complete")
	}
	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sm.Close() }()
	if d := sm.Admit(ScopeRequest{
		Kind: "tool", ToolName: "fs/write_text_file", Write: w.Write, Read: w.Read,
		Frozen: ScopePermission{Sandbox: agent.SandboxPolicy("read-only")},
	}); d.Allowed || d.Status != ScopeDenied {
		t.Fatalf("read-only 沙箱写成熟路径也必须 Denied: %+v", d)
	}

	// C2 预留越界保护：已预留 repo/a 的 IntentID 不能拿去写 outside/z.go，且 revision 必须一致。
	if _, err := sm.Reserve(ScopeIntent{
		IntentID: "own-a", Member: "m1", RunID: "r1", RepoIdentity: "repo-main",
		Paths: []string{"repo/a"}, Revision: 4,
	}); err != nil {
		t.Fatal(err)
	}
	ownBase := ScopeRequest{
		Kind: "tool", ToolName: "fs/write_text_file", IntentID: "own-a", ScopeRevision: 4,
		Frozen: ScopePermission{Sandbox: "workspace-write"},
	}
	inside := ownBase
	inside.Write = DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo-main", Resource: "repo/a/new.go"}}}
	// 其他不相交预留不存在，自身预留跳过自冲突 -> 可放行。
	if dec := sm.Admit(inside); !dec.Allowed {
		t.Fatalf("预留范围内写键应放行: %+v", dec)
	}
	outside := ownBase
	outside.Write = DomainSet{Complete: true, Keys: []DomainKey{{Kind: "path", Identity: "repo-main", Resource: "outside/z.go"}}}
	if dec := sm.Admit(outside); dec.Allowed || dec.Status != ScopeBlocked {
		t.Fatalf("拿预留 IntentID 越界写 outside 必须 Blocked: %+v", dec)
	}
	revWrong := inside
	revWrong.ScopeRevision = 5
	if dec := sm.Admit(revWrong); dec.Allowed || dec.Status != ScopeBlocked {
		t.Fatalf("scope revision 不一致必须 Blocked: %+v", dec)
	}
}
