package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/roles"
	"coagents/internal/store"
)

func sessionTestRules(t *testing.T) ([]byte, agent.FrozenRules, map[string]Instance, []agent.SessionBinding) {
	t.Helper()
	mk := func(id, prompt string, sandbox agent.SandboxPolicy, schema string) agent.FrozenRole {
		return agent.FrozenRole{
			RoleID: id, Prompt: prompt, PromptDigest: store.DigestBytes([]byte(prompt)),
			Sandbox: sandbox, Approval: "ask", SchemaName: schema,
			Member: agent.MemberID(id + "." + id + "-1"), AgentID: "inst-main",
			Model: agent.ModelChoice{Mode: "follow", InstanceID: "inst-main"},
		}
	}
	rolesList := []agent.FrozenRole{
		mk("analyst", "你是需求分析师：梳理边界与验收标准（中文提示词原文）", "read-only", "review"),
		mk("coder", "你是代码编写者：只在工作区写代码", "workspace-write", "none"),
	}
	bindings := []agent.SessionBinding{
		{Member: rolesList[0].Member, AgentID: "inst-main", Driver: "dsh", Cwd: "", ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "inst-main"}},
		{Member: rolesList[1].Member, AgentID: "inst-main", Driver: "dsh", Cwd: "", ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "inst-main"}},
	}
	fr := agent.FrozenRules{ID: "grp-default", Roles: rolesList, Binding: bindings, Merge: "auto"}
	raw, err := json.Marshal(fr)
	if err != nil {
		t.Fatal(err)
	}
	insts := map[string]Instance{
		"inst-main": {
			ID: "inst-main", Status: agent.AgentAvailable,
			Caps:   agent.Caps{Sandbox: true, ModelOverride: true, OutputSchema: true, Resume: true},
			Models: []agent.ModelInfo{{ID: "m-default"}, {ID: "m-alt"}},
		},
	}
	return raw, fr, insts, bindings
}

func makeSessionChoice(dir, sid string, rolesFrozen []agent.FrozenRole, bindings []agent.SessionBinding, insts map[string]Instance) SessionChoice {
	rules := agent.FrozenRules{ID: sid, Roles: rolesFrozen, Binding: bindings, Merge: "auto"}
	raw, _ := json.Marshal(rules)
	rules.Digest = store.DigestBytes(raw)
	return SessionChoice{
		SessionID: sid, Dir: dir, Cwd: dir, Repo: dir,
		DefaultRole: "analyst", GroupName: "grp-" + sid, Merge: "auto", MaxRounds: 3,
		FrozenRules: rules, Bindings: bindings, Instances: insts,
		UserInput: "首次真实输入：请分析当前仓库",
	}
}

func gitCommand(dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(context.Background(), "git", append([]string{
		"-C", dir,
		"-c", "core.hooksPath=" + filepath.Join(dir, ".no-hooks"),
		"-c", "gc.auto=0",
		"--literal-pathspecs",
	}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	return cmd
}

func runGitSession(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := gitCommand(dir, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v (%s)", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

func initGitDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(a ...string) string {
		out, err := gitCommand(dir, a...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", a, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "main")
	run("config", "user.name", "Session Tester")
	run("config", "user.email", "session@example.test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")
	return dir
}

func TestCancelBeforeFirstInputDoesNotFreeze(t *testing.T) {
	root := t.TempDir()
	workDir := t.TempDir()
	_, _, insts, bindings := sessionTestRules(t)
	svc, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	choice := makeSessionChoice(workDir, "sess-cancel", sessionTestFrozenRoles(), bindings, insts)
	draft, err := svc.CreateDraft(choice)
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	if draft.Frozen || len(draft.FrozenRules.Roles) != 0 || draft.DefaultRole != "analyst" {
		t.Fatalf("unstarted draft must be unfrozen with no frozen rules, got %+v", draft)
	}
	// 启动前可改默认角色/组成员选择器
	choice.DefaultRole = "coder"
	updated, err := svc.UpdateDraft(choice)
	if err != nil || updated.DefaultRole != "coder" || updated.Frozen {
		t.Fatalf("unstarted UpdateDraft should allow default role change: %+v err=%v", updated, err)
	}
	if err := svc.CancelDraft(choice.SessionID); err != nil {
		t.Fatalf("CancelDraft: %v", err)
	}
	// 取消后才「补交」首次输入不得复活冻结
	if _, _, err := svc.StartSession(context.Background(), choice); err == nil {
		t.Fatal("cancelled draft must not be frozen by late StartSession")
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}

	// 关闭后重新 Open 正式 store 与新 Service 读盘证明
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc2, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	defer svc2.Close()
	loadedDraft, err := svc2.LoadDraft("sess-cancel")
	if err != nil || !loadedDraft.Cancelled || loadedDraft.Frozen {
		t.Fatalf("persisted draft should remain cancelled/unfrozen after reopen: %+v err=%v", loadedDraft, err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("cancel before first input must not leave locked run snapshots in store runs/: %v", entries)
	}
	if _, err := svc2.LoadSession("sess-cancel"); err == nil {
		t.Fatal("cancelled unstarted session must not load as frozen session")
	}
}

func sessionTestFrozenRoles() []agent.FrozenRole {
	_, fr, _, _ := sessionTestRules(&testing.T{})
	return fr.Roles
}

func TestFirstEffectFreezesAndSubsequentInputsKeepRules(t *testing.T) {
	root := t.TempDir()
	workDir := t.TempDir()
	_, _, insts, bindings := sessionTestRules(t)
	svc, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	choice := makeSessionChoice(workDir, "sess-main", sessionTestFrozenRoles(), bindings, insts)
	choice.Bindings[0].SessionID = "backend-real-session-1"
	choice.Bindings[0].Driver = "dsh"
	draft, err := svc.CreateDraft(choice)
	if err != nil || draft.Frozen || len(draft.FrozenRules.Roles) != 0 {
		t.Fatalf("draft before first input must have no FrozenRules binding: %+v err=%v", draft, err)
	}
	sess, run1, err := svc.StartSession(context.Background(), choice)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if !sess.Frozen || sess.RulesDigest == "" || len(sess.FrozenRules.Roles) != 2 || run1.SessionID != sess.ID {
		t.Fatalf("unexpected frozen session state: %+v run=%+v", sess, run1)
	}
	firstDigest := sess.RulesDigest
	firstRaw := append([]byte(nil), sess.FrozenRulesJSON...)

	// 冻结后改选择器请求被拒绝并回传冻结原值
	mutateReq, _ := json.Marshal(map[string]string{"defaultRole": "coder", "model": "m-alt"})
	mutState, mutErr := svc.MutateFrozenSession(sess.ID, mutateReq)
	if mutErr == nil && mutState.DefaultRole == "coder" {
		t.Fatal("frozen session accepted default role change")
	}
	if mutState.DefaultRole != "analyst" && mutState.DefaultRole != "" {
		t.Fatalf("refusal must report original frozen defaultRole: %+v", mutState)
	}
	reloaded, err := svc.LoadSession(sess.ID)
	if err != nil || reloaded.DefaultRole != "analyst" || reloaded.RulesDigest != firstDigest {
		t.Fatalf("frozen session mutated or unreadable: %+v err=%v", reloaded, err)
	}

	run2, err := svc.Continue(sess.ID, "继续追问：补充第二个问题", "act-continue-1")
	if err != nil {
		t.Fatalf("Continue: %v", err)
	}
	if run2.ID == run1.ID || run2.SessionID != sess.ID {
		t.Fatalf("Continue must create a new run under same session: run1=%s run2=%s", run1.ID, run2.ID)
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc2, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	defer svc2.Close()
	s2, err := svc2.LoadSession(sess.ID)
	if err != nil || s2.RulesDigest != firstDigest || len(s2.RunIDs) != 2 {
		t.Fatalf("reopened session lost run/digest: %+v err=%v", s2, err)
	}
	snap1, err := st.LoadSessionSnapshot(run1.ID)
	if err != nil {
		t.Fatalf("snapshot run1: %v", err)
	}
	snap2, err := st.LoadSessionSnapshot(run2.ID)
	if err != nil {
		t.Fatalf("snapshot run2: %v", err)
	}
	if !bytes.Equal(snap1.FrozenRulesJSON, firstRaw) || !bytes.Equal(snap2.FrozenRulesJSON, firstRaw) || snap1.RulesDigest != snap2.RulesDigest {
		t.Fatal("subsequent run snapshot did not keep identical FrozenRules bytes/digest")
	}
	// 未伪造后端 session：未提供 SessionID 的 coder 绑定保持空
	snapCoderFound := false
	for _, b := range snap2.Bindings {
		if b.Member == "coder.coder-1" {
			snapCoderFound = true
			if b.SessionID != "" {
				t.Fatalf("backend session id must not be fabricated when absent: %+v", b)
			}
		}
	}
	if !snapCoderFound {
		t.Fatal("snapshot lost coder SessionBinding")
	}
}

func TestSameDirectorySeparateSessionDoesNotInheritReview(t *testing.T) {
	root := t.TempDir()
	repoDir := initGitDir(t)
	_, _, insts, bindings := sessionTestRules(t)
	svc, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	c1 := makeSessionChoice(repoDir, "sess-A", sessionTestFrozenRoles(), bindings, insts)
	s1, r1, err := svc.StartSession(context.Background(), c1)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RecordReviewPass(s1.ID); err != nil {
		t.Fatal(err)
	}
	revA, _ := svc.ReviewState(s1.ID)
	if !revA.ReviewPassed {
		t.Fatal("expected session A review pass recorded")
	}

	rolesB := sessionTestFrozenRoles()
	rolesB[0].Prompt = "另一个会话的分析师提示词（不同规则）"
	c2 := makeSessionChoice(repoDir, "sess-B", rolesB, bindings, insts)
	s2, r2, err := svc.NewSession(context.Background(), c2)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if s2.ID == s1.ID || r2.ID == r1.ID {
		t.Fatal("same-directory new session must have distinct SessionID and RunID")
	}
	if s2.RulesDigest == s1.RulesDigest {
		t.Fatal("different rules must produce different RulesDigest")
	}
	revB, err := svc.ReviewState(s2.ID)
	if err != nil || revB.ReviewPassed {
		t.Fatalf("new session must not inherit previous review pass: %+v err=%v", revB, err)
	}
	revAAfter, _ := svc.ReviewState(s1.ID)
	if !revAAfter.ReviewPassed {
		t.Fatal("new session must not reset old session review state")
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	svc2, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	defer svc2.Close()
	rbAfter, err := svc2.ReviewState(s2.ID)
	if err != nil || rbAfter.ReviewPassed {
		t.Fatalf("reopened session B inherited review pass: %+v err=%v", rbAfter, err)
	}
	raAfter, err := svc2.ReviewState(s1.ID)
	if err != nil || !raAfter.ReviewPassed {
		t.Fatalf("old session A review state changed: %+v err=%v", raAfter, err)
	}
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s1Again, err := st.LoadSessionSnapshot(r1.ID)
	if err != nil || s1Again.RulesDigest != s1.RulesDigest {
		t.Fatalf("old session run rules changed after NewSession: %+v err=%v", s1Again, err)
	}
}

func TestFinishedRunStillAllowsNextSessionTurn(t *testing.T) {
	root := t.TempDir()
	workDir := t.TempDir()
	_, _, insts, bindings := sessionTestRules(t)
	svc, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	choice := makeSessionChoice(workDir, "sess-finish", sessionTestFrozenRoles(), bindings, insts)
	sess, r1, err := svc.StartSession(context.Background(), choice)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.FinishRun(sess.ID, r1.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	m1, err := st.LoadMeta(r1.ID)
	if err != nil || m1.State != "completed" {
		t.Fatalf("finished run meta must be completed: %+v err=%v", m1, err)
	}
	st.Close()

	svc2, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	defer svc2.Close()
	r2, err := svc2.Continue(sess.ID, "任务已完成，但我还想在同一组规则下继续问", "act-after-finish")
	if err != nil {
		t.Fatalf("Continue after completed run must work: %v", err)
	}
	sAfter, err := svc2.LoadSession(sess.ID)
	if err != nil || !sAfter.Frozen || sAfter.RulesDigest != sess.RulesDigest || len(sAfter.RunIDs) != 2 {
		t.Fatalf("session rules unlocked or run missing after finish: %+v err=%v", sAfter, err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	snap2, err := st2.LoadSessionSnapshot(r2.ID)
	if err != nil || !bytes.Equal(snap2.FrozenRulesJSON, sess.FrozenRulesJSON) {
		t.Fatalf("post-finish run snapshot must keep frozen rules bytes: err=%v", err)
	}
}

func TestRenamedTemplateDoesNotRewriteFrozenHistory(t *testing.T) {
	root := t.TempDir()
	tplDir := t.TempDir()
	tplPath := filepath.Join(tplDir, "analyst.toml")
	tplBody := "id = \"analyst\"\nname = \"分析师\"\nprompt = \"原始中文模板提示词：需求澄清与边界确认\"\nsandbox = \"read-only\"\n"
	if err := os.WriteFile(tplPath, []byte(tplBody), 0o600); err != nil {
		t.Fatal(err)
	}
	tpl, err := roles.Parse([]byte(tplBody))
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := roles.Compile(tpl)
	if err != nil {
		t.Fatal(err)
	}
	_, _, insts, baseBindings := sessionTestRules(t)
	bindings := make([]agent.SessionBinding, len(compiled))
	for i, r := range compiled {
		bindings[i] = agent.SessionBinding{Member: r.Member, AgentID: "inst-main", Driver: "dsh", ModelChoice: agent.ModelChoice{Mode: "follow", InstanceID: "inst-main"}}
	}
	_ = baseBindings
	choice := makeSessionChoice(tplDir, "sess-tpl", compiled, bindings, insts)
	choice.DefaultRole = "analyst"
	choice.SourceRefs = []string{tplPath}
	svc, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	sess, run1, err := svc.StartSession(context.Background(), choice)
	if err != nil {
		t.Fatal(err)
	}
	wantRaw := append([]byte(nil), sess.FrozenRulesJSON...)

	// 模板改名、内容改写并删除原路径；全局 model scan 模拟文件变化
	renamed := filepath.Join(tplDir, "analyst-renamed-2027.toml")
	if err := os.Rename(tplPath, renamed); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(renamed, []byte("id = \"analyst\"\nprompt = \"被改写的全新模板\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tplDir, "model-scan.json"), []byte(`{"models":["new-model-x"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	svc.Close()

	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc2, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	defer svc2.Close()
	gotRaw, gotDigest, err := svc2.LoadSessionRulesBytes(run1.ID)
	if err != nil || !bytes.Equal(gotRaw, wantRaw) || gotDigest != sess.RulesDigest {
		t.Fatalf("frozen rules bytes changed after template rename/edit: err=%v gotDigest=%s want=%s", err, gotDigest, sess.RulesDigest)
	}
	hist, err := svc2.LoadSession(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundOrig := false
	for _, r := range hist.FrozenRules.Roles {
		if strings.Contains(r.Prompt, "原始中文模板提示词") {
			foundOrig = true
		}
		if strings.Contains(r.Prompt, "被改写的全新模板") {
			t.Fatal("frozen history read modified template prompt")
		}
	}
	if !foundOrig {
		t.Fatalf("frozen history missing original Chinese prompt: %+v", hist.FrozenRules.Roles)
	}
}

func TestNewSessionCannotWriteOtherTombstoneScope(t *testing.T) {
	root := t.TempDir()
	repoDir := initGitDir(t)
	_, _, insts, bindings := sessionTestRules(t)
	svc, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	s1, r1, err := svc.StartSession(context.Background(), makeSessionChoice(repoDir, "sess-ts-old", sessionTestFrozenRoles(), bindings, insts))
	if err != nil {
		t.Fatal(err)
	}

	// 旧会话留下未释放的精确路径写域 tombstone
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	tsID := "ts-occupied-subdir"
	if err := st.AddTombstone(r1.ID, store.Tombstone{
		ID: tsID, DomainKind: "path", Identity: repoDir, Resource: "subpkg/a.go",
		Reason: "未证实写入停止", OwnerRunID: r1.ID,
	}); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// 共享 BarrierStore 上再加一个未闭合 Unknown 屏障（同仓不同路径也不得跨过）
	bm, err := OpenScopeManager(filepath.Join(root, "scope-barriers"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bm.Reserve(ScopeIntent{
		IntentID: "intent-unknown-global", Member: "coder.coder-1", RunID: r1.ID, SessionID: s1.ID,
		RepoIdentity: repoDir, UnknownKinds: []string{"remote-side-effect"},
		Revision: 1, SessionInputDigest: s1.RulesDigest,
	}); err != nil {
		t.Fatal(err)
	}
	bm.Close()

	// 重开后 NewSession 可建立，但新会话写域准入必须受全局 tombstone 与 Unknown 屏障约束
	svc2, err := NewSessionService(root)
	if err != nil {
		t.Fatal(err)
	}
	defer svc2.Close()
	s2, _, err := svc2.NewSession(context.Background(), makeSessionChoice(repoDir, "sess-ts-new", sessionTestFrozenRoles(), bindings, insts))
	if err != nil {
		t.Fatalf("NewSession itself should be allowed to be created (writes gated separately): %v", err)
	}
	// 路径不相交但存在未解除 Unknown 屏障：不能放行写
	if err := svc2.AdmitWrite(WriteAdmission{
		SessionID: s2.ID, Cwd: repoDir, Tool: "write",
		Write: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: repoDir, Resource: "elsewhere/b.go"}}},
	}); err == nil {
		t.Fatal("new session write must be blocked by unresolved global Unknown barrier even on non-overlapping path")
	}

	// 解除 Unknown 屏障后，精确冲突 tombstone 仍阻止旧写域，但不阻止真正不相交的完整写域
	bm2, err := OpenScopeManager(filepath.Join(root, "scope-barriers"))
	if err != nil {
		t.Fatal(err)
	}
	// 先记录完整停止事实（进程回收、输出关闭、工具/效果证据且无 Unknown 残留），再提交具名 external-scope-settled 证据。
	facts := agent.StopFacts{
		Requested: true, DeliveryReceipt: true, ProcessTreeReaped: true, ClosedOutputs: true,
		ToolEvidence:   []agent.Evidence{{Source: "test-fixture", TestID: "t14", Entry: "fixture"}},
		EffectEvidence: []agent.Evidence{{Source: "remote-api", TestID: "t14", Entry: "dsh"}},
		ObservedAt:     time.Now().UTC(),
	}
	if _, err := bm2.RequestCancel("intent-unknown-global"); err != nil {
		bm2.Close()
		t.Fatalf("request cancel for stop proof: %v", err)
	}
	if _, err := bm2.RecordStopFacts("intent-unknown-global", facts); err != nil {
		bm2.Close()
		t.Fatalf("record stop facts: %v", err)
	}
	if _, err := bm2.ApplyEvidence(ScopeEvidence{
		IntentID: "intent-unknown-global", Kind: "external-scope-settled", Verified: true,
		ScopeRef: "unknown:remote-side-effect", Ref: "entry-receipt-no-more-work-1", Revision: 1,
	}); err != nil {
		bm2.Close()
		t.Fatalf("release unknown barrier with named evidence: %v", err)
	}
	tsCheck, _, err := bm2.Tombstone("intent-unknown-global")
	if err != nil || tsCheck.UnknownWrite || len(tsCheck.UnknownKinds) != 0 {
		bm2.Close()
		t.Fatalf("expected Unknown barrier closed by named evidence, got %+v err=%v", tsCheck, err)
	}
	if _, err := bm2.EvaluateAndSettle("intent-unknown-global"); err != nil {
		bm2.Close()
		t.Fatalf("settle fully proven reservation: %v", err)
	}
	bm2.Close()

	if err := svc2.AdmitWrite(WriteAdmission{
		SessionID: s2.ID, Cwd: repoDir, Tool: "write",
		Write: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: repoDir, Resource: "subpkg/a.go"}}},
	}); err == nil {
		t.Fatal("new session must not write into old session unreleased tombstone path")
	}
	if err := svc2.AdmitWrite(WriteAdmission{
		SessionID: s2.ID, Cwd: repoDir, Tool: "write",
		Write: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: repoDir, Resource: "elsewhere/b.go"}}},
	}); err != nil {
		t.Fatalf("disjoint complete write domain should be admitted once Unknown barrier settled: %v", err)
	}
}

func TestEntryBindingSwitchesNeitherModelNorUnsupportedPermissions(t *testing.T) {
	_, fr, insts, bindings := sessionTestRules(t)
	for i := range bindings {
		bindings[i].Cwd = "D:/repo/work"
	}
	if err := ValidateEntryBinding(fr.Roles, bindings, "analyst", insts); err != nil {
		t.Fatalf("valid baseline binding rejected: %v", err)
	}

	// ModelOverride=false 时显式 pick 拒绝，绝不换默认模型替代
	noMO := map[string]Instance{"inst-main": insts["inst-main"]}
	inst := noMO["inst-main"]
	inst.Caps.ModelOverride = false
	inst.Caps.Sandbox = true
	noMO["inst-main"] = inst
	bPick := append([]agent.SessionBinding(nil), bindings...)
	bPick[1].ModelChoice = agent.ModelChoice{Mode: "pick", InstanceID: "inst-main", Selected: "m-alt"}
	if err := ValidateEntryBinding(fr.Roles, bPick, "analyst", noMO); err == nil {
		t.Fatal("explicit model pick on ModelOverride=false instance must be rejected")
	}

	// Caps.Sandbox=false 而角色要求沙箱时拒绝
	noSB := map[string]Instance{"inst-main": insts["inst-main"]}
	instSB := noSB["inst-main"]
	instSB.Caps.Sandbox = false
	noSB["inst-main"] = instSB
	if err := ValidateEntryBinding(fr.Roles, bindings, "analyst", noSB); err == nil {
		t.Fatal("sandbox role on Caps.Sandbox=false must be rejected")
	}

	// 漏绑定给明确原因
	if err := ValidateEntryBinding(fr.Roles, bindings[:1], "analyst", insts); err == nil || !strings.Contains(err.Error(), string(fr.Roles[1].Member)) {
		t.Fatalf("missing binding must name the unbound member: %v", err)
	}
	// 实例未配置给明确原因
	bNoInst := append([]agent.SessionBinding(nil), bindings...)
	bNoInst[1].ModelChoice.InstanceID = "inst-missing"
	if err := ValidateEntryBinding(fr.Roles, bNoInst, "analyst", insts); err == nil || !strings.Contains(err.Error(), "inst-missing") {
		t.Fatalf("unconfigured instance must be named: %v", err)
	}
	// 停用默认角色拒绝
	disabled := append([]agent.FrozenRole(nil), fr.Roles...)
	for i := range disabled {
		if disabled[i].RoleID == "analyst" {
			disabled[i].Disabled = true
		}
	}
	if err := ValidateEntryBinding(disabled, bindings, "analyst", insts); err == nil {
		t.Fatal("disabled default role must be rejected")
	}

	// 显式绑定模型/权限与运行预约环境不符时拒绝
	bExplicit := append([]agent.SessionBinding(nil), bindings...)
	bExplicit[0].ModelChoice = agent.ModelChoice{Mode: "pick", InstanceID: "inst-main", Selected: "m-alt"}
	bExplicit[0].SessionID = ""
	env := EntryEnvironment{
		Driver: "dsh", Entry: "dsh", EntryVersion: "0.3.0", MinVersion: "0.2.0",
		Caps: insts["inst-main"].Caps, Model: "m-default",
		Sandbox: "read-only", Approval: "ask", Cwd: "D:/repo/work",
	}
	if err := ValidateSessionEntryBinding(fr.Roles, bExplicit, "analyst", insts, env); err == nil {
		t.Fatal("explicit model m-alt conflicting with reserved runtime model m-default must be rejected")
	}
	envOK := env
	envOK.Model = "m-alt"
	if err := ValidateSessionEntryBinding(fr.Roles, bExplicit, "analyst", insts, envOK); err != nil {
		t.Fatalf("matching explicit model/environment should pass: %v", err)
	}
	envPerm := envOK
	envPerm.Approval = "never"
	if err := ValidateSessionEntryBinding(fr.Roles, bExplicit, "analyst", insts, envPerm); err == nil {
		t.Fatal("runtime permission/approval differing from role frozen approval must be rejected, not broadened")
	}
	// cwd 对驱动入口版本能力不足时拒绝该 run
	envOldVer := envOK
	envOldVer.EntryVersion = "0.1.0"
	if err := ValidateSessionEntryBinding(fr.Roles, bindings, "analyst", insts, envOldVer); err == nil {
		t.Fatal("entry version below required minimum must reject run")
	}
}
