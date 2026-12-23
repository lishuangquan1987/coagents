package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
	"coagents/internal/verdict"
)

// 18. TestHandoffCopyPreservesAuthorityAndIsolatedOutbox
func TestHandoffCopyPreservesAuthorityAndIsolatedOutbox(t *testing.T) {
	st, err := store.Open(t.TempDir())
	defer st.Close()

	authSpec := []byte("# 权威需求 spec.md\n原始字节 \r\n 保持不变\n")
	authPlan := []byte(`{"packages":[{"id":"WP1","goal":"g","owns":["a"],"ac":["AC-1"]}]}`)

	// 两个成员各自独立的 worktree 目录（不共享 cwd）
	wtA := t.TempDir()
	wtB := t.TempDir()

	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		// 执行期间验证工作树内 .coagents/handoff 与权威一致
		gotSpec, err := os.ReadFile(filepath.Join(spec.Worktree, ".coagents", "handoff", "spec.md"))
		if err != nil || string(gotSpec) != string(authSpec) {
			t.Errorf("step %s 工作树 handoff/spec.md 与权威不一致: err=%v got=%q", spec.ID, err, string(gotSpec))
		}
		// 每个成员只写自己的 outbox 白名单 report.md
		outDir := filepath.Join(spec.Worktree, ".coagents", "outbox", string(spec.MemberID))
		if err := os.MkdirAll(outDir, 0o755); err == nil {
			_ = os.WriteFile(filepath.Join(outDir, "report.md"), []byte("report of "+string(spec.MemberID)), 0o600)
		}
		// 顺便写一个不在白名单外的兄弟成员 outbox 同名文件？——成员 B 独立写自己的 outbox，互不可见
		return StepResult{SessionID: spec.BackendSessionID, WriteState: WriteWritten, Delivered: true}, nil
	}
	e, sid, runID := startTestEngineWithDir(t, st, runner, wtA)
	_, err = e.Submit(Command{
		ID: "ho-pkgs", RunID: runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: runID,
			Packages: []agent.WorkPackage{
				{ID: "WP1", Goal: "A", Owns: []string{"src/a"}, Assignee: "coder.c1"},
				{ID: "WP2", Goal: "B", Owns: []string{"src/b"}, Assignee: "coder.c2"},
			},
			Worktrees: map[string]string{"WP1": wtA, "WP2": wtB},
			Handoff:   map[string][]byte{"spec.md": authSpec, "plan.json": authPlan},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 3*time.Second, "两个成员都完成并收集 outbox", func() bool {
		p := e.Projection()
		return p.Runs[runID].Steps != nil &&
			pkgFromProj(p, runID, "WP1").Status == PkgAwaitingReview &&
			pkgFromProj(p, runID, "WP2").Status == PkgAwaitingReview
	})
	_ = sid

	// 1. 权威输入原件字节完全不变
	runDir := st.RunDir(runID)
	gotAuthSpec, err := os.ReadFile(filepath.Join(runDir, "handoff", "spec.md"))
	if err != nil || string(gotAuthSpec) != string(authSpec) {
		t.Fatalf("权威 handoff 原件被改动: %q err=%v", gotAuthSpec, err)
	}
	gotAuthPlan, _ := os.ReadFile(filepath.Join(runDir, "handoff", "plan.json"))
	if string(gotAuthPlan) != string(authPlan) {
		t.Fatalf("权威 plan.json 原件被改动: %q", gotAuthPlan)
	}
	// 2. 工作树内 .coagents/handoff 内容等于权威输入
	for _, wt := range []string{wtA, wtB} {
		b, err := os.ReadFile(filepath.Join(wt, ".coagents", "handoff", "spec.md"))
		if err != nil || string(b) != string(authSpec) {
			t.Fatalf("worktree %s .coagents/handoff/spec.md 不匹配: %q err=%v", wt, b, err)
		}
		// 3. 成员 A 的 outbox 不出现在成员 B 的 outbox 下（成员目录完全隔离）
		entries, _ := os.ReadDir(filepath.Join(wt, ".coagents", "outbox"))
		for _, de := range entries {
			if de.Name() != "coder.c1" && de.Name() != "coder.c2" {
				t.Fatalf("出现非预期 outbox 目录: %s", de.Name())
			}
		}
	}
	// 4. 收集后写回 handoff/members/<id>/report.md，且原 hash 记录一致
	for _, mid := range []string{"coder.c1", "coder.c2"} {
		p := filepath.Join(runDir, "handoff", "members", mid, "report.md")
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("缺少成员 %s 收集后的 report.md: %v", mid, err)
		}
		wantContent := "report of " + mid
		if string(b) != wantContent {
			t.Fatalf("成员 %s report 内容混入他人文件: %q", mid, string(b))
		}
		wantHash := store.DigestBytes(b)
		// 找到对应 ArtifactRecord 校验 SHA256
		found := false
		for _, s := range e.Projection().Runs[runID].Steps {
			for _, ar := range s.Artifacts {
				if ar.Name == "report.md" && strings.Contains(ar.SourcePath, mid) {
					if ar.SHA256 != wantHash {
						t.Fatalf("成员 %s ArtifactRecord hash=%s 与实际 %s 不符", mid, ar.SHA256, wantHash)
					}
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("未在 Step.Artifacts 找到成员 %s 的 hash 记录", mid)
		}
		hashManifest, err := os.ReadFile(filepath.Join(runDir, "handoff", "members", mid, "outbox-hashes.json"))
		if err != nil || !strings.Contains(string(hashManifest), wantHash) {
			t.Fatalf("outbox-hashes.json 原文件 hash 记录缺失或不一致: %s err=%v", hashManifest, err)
		}
	}
}

// 19. TestOutboxRejectsUnlistedFileOrWrongWorktree
func TestOutboxRejectsUnlistedFileOrWrongWorktree(t *testing.T) {
	cases := []struct {
		name string
		run  func(spec StepSpec) error
	}{
		{
			name: "coder-outbox-unlisted-review-json",
			run: func(spec StepSpec) error {
				dir := filepath.Join(spec.Worktree, ".coagents", "outbox", string(spec.MemberID))
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return err
				}
				_ = os.WriteFile(filepath.Join(dir, "report.md"), []byte("ok"), 0o600)
				// coder 越权写 reviewer 的 review.json（不在 coder 白名单）
				return os.WriteFile(filepath.Join(dir, "review.json"), passReviewJSON(), 0o600)
			},
		},
		{
			name: "other-member-outbox-write",
			run: func(spec StepSpec) error {
				dir := filepath.Join(spec.Worktree, ".coagents", "outbox", "coder.other")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(dir, "report.md"), []byte("越权写到别的成员目录"), 0o600)
			},
		},
		{
			name: "path-escape-attempt",
			run: func(spec StepSpec) error {
				dir := filepath.Join(spec.Worktree, ".coagents", "outbox", string(spec.MemberID))
				// 尝试越界目录名 ../otherMember
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(dir, "..", "coder.evil"), []byte("escape"), 0o600)
			},
		},
		{
			name: "invalid-json-schema",
			run: func(spec StepSpec) error {
				dir := filepath.Join(spec.Worktree, ".coagents", "outbox", string(spec.MemberID))
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return err
				}
				// reviewer 的 review.json 不符合 schema
				return os.WriteFile(filepath.Join(dir, "review.json"), []byte(`{"verdict":"maybe"}`), 0o600)
			},
		},
		{
			name: "nonexistent-worktree",
			run:  func(spec StepSpec) error { return nil },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.Open(t.TempDir())
			defer st.Close()
			runner := &scriptedRunner{}
			runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
				_ = tc.run(spec)
				// 即使成员 final 文本自称「已全部写好 report.md 与 review.json」，Engine 也只认真实文件
				return StepResult{Final: "已完成！已写好 report.md 和 review.json", WriteState: WriteWritten}, nil
			}
			e, _, runID := startTestEngine(t, st, runner)
			member := "coder.c1"
			owns := []string{"outbox/report.md"}
			if tc.name == "invalid-json-schema" {
				member = "reviewer.main"
				owns = []string{"outbox/review.json"}
			}
			wt := t.TempDir()
			if tc.name == "nonexistent-worktree" {
				wt = filepath.Join(t.TempDir(), "does-not-exist-wt")
			}
			_, err = e.Submit(Command{
				ID: "oo-" + tc.name, RunID: runID, Kind: CmdSubmitStep,
				Payload: mustJSON(SubmitStepPayload{
					RunID: runID, StepID: "s-oo", MemberID: agent.MemberID(member), Cwd: wt, Worktree: wt,
					Owns: owns, Prompt: "produce",
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			waitCond(t, 3*time.Second, "越权/异常步骤被拒绝并标 needs-human", func() bool {
				return stepByID(e.Projection(), runID, "s-oo").Status == StepNeedsHuman
			})
			stp := stepByID(e.Projection(), runID, "s-oo")
			if stp.Err == "" {
				t.Fatal("拒绝时必须给出具体诊断错误（Err 非空）")
			}
			// 绝不接纳越权文件写入权威 handoff
			runDir := st.RunDir(runID)
			if _, err := os.Stat(filepath.Join(runDir, "handoff", "members", member, "review.json")); err == nil {
				t.Fatal("越权的 review.json 不得写入权威 handoff")
			}
		})
	}

	// 纯校验单元测试：白名单与路径校验拒绝绝对路径 / ../
	if _, err := memberOutboxWhitelist([]string{"outbox/../escape.md"}, "coder.c1"); err == nil {
		t.Fatal("白名单含 .. 必须拒绝")
	}
	if _, err := memberOutboxWhitelist([]string{"C:/abs/file.md"}, "coder.c1"); err == nil {
		t.Fatal("绝对路径白名单必须拒绝")
	}
	if _, err := safeRelativePath("../../outside.md"); err == nil {
		t.Fatal("../ 逃逸必须拒绝")
	}
}

// 20. TestMemberFinalDoesNotCreateForeignArtifacts
func TestMemberFinalDoesNotCreateForeignArtifacts(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	defer st.Close()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		// 成员 final 声称生成了大量文件并要求替别的成员写产物——但文件系统里只在 outbox 写了一个 report.md
		outDir := filepath.Join(spec.Worktree, ".coagents", "outbox", string(spec.MemberID))
		_ = os.MkdirAll(outDir, 0o755)
		_ = os.WriteFile(filepath.Join(outDir, "report.md"), []byte("我只真实写了 report.md"), 0o600)
		return StepResult{
			Final:      "我已生成 handoff/spec.md、handoff/verdict.json，并已替 reviewer.main 写好 review.json（结论 pass）！",
			WriteState: WriteWritten, Delivered: true,
		}, nil
	}
	e, _, runID := startTestEngine(t, st, runner)
	wt := t.TempDir()
	_, err := e.Submit(Command{
		ID: "mf-s", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "mf-step", MemberID: "coder.c1", Cwd: wt, Worktree: wt,
			Owns: []string{"outbox/report.md"}, Prompt: "do work",
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	waitCond(t, 2*time.Second, "步骤完成", func() bool {
		return stepByID(e.Projection(), runID, "mf-step").Status == StepDone
	})
	p := e.Projection()
	runDir := st.RunDir(runID)
	// 只有真实 outbox 中本步写入的 report.md 被收集
	memberDir := filepath.Join(runDir, "handoff", "members", "coder.c1")
	entries, _ := os.ReadDir(memberDir)
	names := []string{}
	for _, de := range entries {
		names = append(names, de.Name())
	}
	for _, n := range names {
		if n != "report.md" && n != "outbox-hashes.json" {
			t.Fatalf("final 文本导致了非真实产物文件 %s 被创建（目录内全部文件：%v）", n, names)
		}
	}
	if _, err := os.Stat(filepath.Join(memberDir, "review.json")); err == nil {
		t.Fatal("Engine 绝不能替另一个成员写 review.json")
	}
	if _, err := os.Stat(filepath.Join(runDir, "handoff", "review.json")); err == nil {
		t.Fatal("公共 handoff 下不应有伪造的 review.json")
	}
	// 其它成员 outbox 目录不能被写入
	otherDir := filepath.Join(runDir, "handoff", "members", "reviewer.main")
	if _, err := os.Stat(otherDir); err == nil {
		t.Fatal("绝不能替 reviewer.main 创建 handoff/members/reviewer.main 产物")
	}
	// 步骤不能因为 final 自称写了 review.json 就被自动判 review pass（本步无 WorkPackageID，保持 done 即可）
	s := p.Runs[runID].Steps["mf-step"]
	if s == nil || s.Status != StepDone {
		t.Fatalf("步骤应正常完成，实际 %+v", s)
	}
	for _, ar := range s.Artifacts {
		if ar.Name != "report.md" {
			t.Fatalf("只应收真实 outbox 白名单产物，多收了 %s", ar.Name)
		}
	}
	_ = json.Valid
	_ = verdict.ValidateReview
}
