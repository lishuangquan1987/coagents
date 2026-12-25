package workbench

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/store"
)

func newCacheTestBackend(t *testing.T) (*Backend, *engine.Engine, *store.Store, string, string) {
	t.Helper()
	repo := t.TempDir()
	runGit := func(args ...string) {
		base := []string{"-c", "user.name=cache-test", "-c", "user.email=cache@local", "-c", "core.hooksPath=" + filepath.Join(os.TempDir(), "coagents-no-hooks"), "-C", repo}
		cmd := exec.Command("git", append(base, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	runGit("commit", "--allow-empty", "-m", "init")
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	eng, err := engine.New(st, engine.NoopRunner{})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	b, err := New(eng, root)
	if err != nil {
		t.Fatalf("workbench.New: %v", err)
	}
	rules := agent.FrozenRules{
		ID: "fr-cache", Merge: "work=manual,main=manual",
		Roles: []agent.FrozenRole{{RoleID: "reviewer", Member: "reviewer.r1", AgentID: "fixture", Prompt: "审查规则", Sandbox: "read-only", Approval: "never"}},
	}
	payload := engine.StartSessionPayload{
		RunID: "run-cache", Dir: repo, Cwd: repo, Repo: repo, DefaultRole: "reviewer",
		MissionRef: "refs/heads/main", GroupName: "group-cache", WorkMerge: "manual", MaxRounds: 3,
		FrozenRules: rules,
		Bindings: []agent.SessionBinding{
			{Member: "reviewer.r1", AgentID: "fixture", Driver: "fixture-driver", SessionID: "backend-r1", Cwd: repo},
		},
	}
	res, err := eng.StartSession("sess-cache", payload)
	if err != nil || !res.Accepted {
		t.Fatalf("StartSession: res=%+v err=%v", res, err)
	}
	return b, eng, st, "sess-cache", "run-cache"
}

func TestReadCachesHitOnUnchangedStateAndInvalidateOnFileChanges(t *testing.T) {
	b, _, st, sessionID, runID := newCacheTestBackend(t)

	// Feed 缓存命中：第一次读取写缓存，第二次无文件变化应命中同一键。
	msgs, auth, err := b.M3SessionFeed(sessionID)
	if err != nil || !auth || len(msgs) != 0 {
		t.Fatalf("空 feed 首次读取应成功为空：len=%d auth=%v err=%v", len(msgs), auth, err)
	}
	if _, err := engine.NewFeed(st).Append(engine.Message{ID: "internal-feed-1", RunID: runID, Author: "reviewer.r1", Role: "reviewer", Kind: engine.KindReviewFact, Body: "内部缓存 feed"}); err != nil {
		t.Fatalf("Feed.Append: %v", err)
	}
	msgs, auth, err = b.M3SessionFeed(sessionID)
	if err != nil || !auth || len(msgs) != 1 {
		t.Fatalf("新增 feed 后应读到 1 条：len=%d auth=%v err=%v", len(msgs), auth, err)
	}
	b.cacheMu.Lock()
	feedKey := b.feedCache.key
	feedValid := b.feedCache.valid
	b.cacheMu.Unlock()
	if !feedValid {
		t.Fatal("成功读取后 feed 缓存应有效")
	}
	msgs2, _, err := b.M3SessionFeed(sessionID)
	if err != nil || len(msgs2) != 1 || msgs2[0].ID != "internal-feed-1" {
		t.Fatalf("命中缓存应返回同内容：%+v err=%v", msgs2, err)
	}
	b.cacheMu.Lock()
	feedKeyAfter := b.feedCache.key
	feedValidAfter := b.feedCache.valid
	b.cacheMu.Unlock()
	if !feedValidAfter || feedKeyAfter != feedKey {
		t.Fatalf("未变化时再次读取应命中同一缓存键（而不是重写为新键）：before=%+v after=%+v valid=%v", feedKey, feedKeyAfter, feedValidAfter)
	}

	// Step 详情缓存命中（成员范围：无步骤仍可缓存空详情），随后追加事件使 events stat 变化而失效。
	beforeLive, _, beforeItems, beforeTotal, _ := b.M3StepDetail(runID, "reviewer.r1", "", engine.DetailFilterAll, 1, 50)
	if beforeLive.RunID != runID || len(beforeItems) != 0 || beforeTotal != 0 {
		t.Fatalf("前置：无事件成员范围详情应为空：live=%+v items=%d total=%d", beforeLive, len(beforeItems), beforeTotal)
	}
	b.cacheMu.Lock()
	stepKey := b.stepDetailCache.key
	stepValid := b.stepDetailCache.valid
	b.cacheMu.Unlock()
	if !stepValid {
		t.Fatal("成功读取后 step 详情缓存应有效")
	}
	_, _, _, _, _ = b.M3StepDetail(runID, "reviewer.r1", "", engine.DetailFilterAll, 1, 50)
	b.cacheMu.Lock()
	stepKeyAfter := b.stepDetailCache.key
	stepValidAfter := b.stepDetailCache.valid
	b.cacheMu.Unlock()
	if !stepValidAfter || stepKeyAfter != stepKey {
		t.Fatalf("未变化时再次读取应命中同一 step 详情缓存键：before=%+v after=%+v valid=%v", stepKey, stepKeyAfter, stepValidAfter)
	}
	if _, err := st.AppendEvent(runID, store.EventRecord{Kind: "text", MemberID: "reviewer.r1", Body: "internal-cache-event"}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	_, _, afterItems, afterTotal, _ := b.M3StepDetail(runID, "reviewer.r1", "", engine.DetailFilterAll, 1, 50)
	if afterTotal != 1 || len(afterItems) != 1 || afterItems[0].Body != "internal-cache-event" {
		t.Fatalf("追加事件后 step 详情缓存必须失效并返回新事件：total=%d items=%+v", afterTotal, afterItems)
	}
	b.cacheMu.Lock()
	stepKeyNew := b.stepDetailCache.key
	b.cacheMu.Unlock()
	if stepKeyNew.eventsSig == stepKey.eventsSig {
		t.Fatalf("追加事件后 events.jsonl stat 签名必须变化：old=%+v new=%+v", stepKey, stepKeyNew)
	}

	// prompt 目录新增/修改/删除必须改变 prompts 签名并使 step 详情缓存失效。
	b.cacheMu.Lock()
	oldPromptsSig := b.stepDetailCache.key.promptsSig
	b.cacheMu.Unlock()
	rawPrompt := "internal prompt"
	promptDir := filepath.Join(st.RunDir(runID), "prompts")
	if err := os.MkdirAll(promptDir, 0o755); err != nil {
		t.Fatalf("MkdirAll prompts: %v", err)
	}
	if _, err := st.SealPrompt(runID, "step-cache", []byte(rawPrompt), nil); err != nil {
		t.Fatalf("seal prompt fixture: %v", err)
	}
	wantPromptsSig, ok := dirEntriesSignature(promptDir)
	if !ok || wantPromptsSig == oldPromptsSig {
		t.Fatalf("新增 prompt 文件后 prompts 目录签名必须变化：old=%q new=%q ok=%v", oldPromptsSig, wantPromptsSig, ok)
	}
	// 重新查询后缓存键必须换成新的 prompts 签名，而不是继续命中旧键。
	_, _, _, _, _ = b.M3StepDetail(runID, "reviewer.r1", "", engine.DetailFilterAll, 1, 50)
	b.cacheMu.Lock()
	newPromptsSig := b.stepDetailCache.key.promptsSig
	b.cacheMu.Unlock()
	if newPromptsSig != wantPromptsSig {
		t.Fatalf("重新查询后缓存键应包含新的 prompts 目录签名：got=%q want=%q", newPromptsSig, wantPromptsSig)
	}
}

func TestStatAndPromptsDirSignaturesTrackFileChanges(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "feed.jsonl")
	missing, ok := statSignature(file)
	if !ok || missing != "missing" {
		t.Fatalf("不存在文件应编码为 missing：sig=%q ok=%v", missing, ok)
	}
	if err := os.WriteFile(file, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	sig1, ok := statSignature(file)
	if !ok || sig1 == missing {
		t.Fatalf("新增文件应改变签名：%q", sig1)
	}
	if err := os.WriteFile(file, []byte("longer-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	sig2, ok := statSignature(file)
	if !ok || sig2 == sig1 {
		t.Fatalf("改写/变长文件应改变签名：before=%q after=%q", sig1, sig2)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	sig3, ok := statSignature(file)
	if !ok || sig3 != "missing" {
		t.Fatalf("删除文件应回到 missing：%q ok=%v", sig3, ok)
	}

	prompts := filepath.Join(dir, "prompts")
	s0, ok := dirEntriesSignature(prompts)
	if !ok || s0 != "missing" {
		t.Fatalf("不存在 prompts 目录应编码为 missing：%q ok=%v", s0, ok)
	}
	if err := os.MkdirAll(prompts, 0o755); err != nil {
		t.Fatal(err)
	}
	s1, ok := dirEntriesSignature(prompts)
	if !ok || s1 == s0 {
		t.Fatalf("新增 prompts 目录应改变签名：%q", s1)
	}
	pf := filepath.Join(prompts, "step-a.txt")
	if err := os.WriteFile(pf, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	s2, ok := dirEntriesSignature(prompts)
	if !ok || s2 == s1 || !strings.Contains(s2, "step-a.txt") {
		t.Fatalf("新增 prompt 文件应改变签名并列出文件名：%q", s2)
	}
	if err := os.WriteFile(pf, []byte("replaced-prompt-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	s3, ok := dirEntriesSignature(prompts)
	if !ok || s3 == s2 || !strings.Contains(s3, "step-a.txt") {
		t.Fatalf("替换 prompt 文件应改变签名：before=%q after=%q", s2, s3)
	}
	if err := os.Remove(pf); err != nil {
		t.Fatal(err)
	}
	s4, ok := dirEntriesSignature(prompts)
	if !ok || s4 == s3 || strings.Contains(s4, "step-a.txt") {
		t.Fatalf("删除 prompt 文件应改变签名并移除条目：%q", s4)
	}
	if _, ok := statSignature(filepath.Join(dir, "missing-dir", "nested")); !ok {
		t.Fatal("嵌套不存在路径的 stat 应编码 missing 且不视为错误")
	}
}
