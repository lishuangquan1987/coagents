package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// TestEngineSealsPromptBeforeRunnerAndCopyPromptExact 验证真实 Engine+真实 Git+脚本 Runner 路径：
// Runner 收到的 StepSpec.Prompt 与落盘 prompts/<stepID>.txt 逐字节一致（含首尾空白、CRLF、Unicode 与多行），
// 新 DetailReader 重开仍可读，篡改原文后 digest 校验报错。
func TestEngineSealsPromptBeforeRunnerAndCopyPromptExact(t *testing.T) {
	env := newAutoMergeEnv(t, "run-seal-exact", nil)
	rawPrompt := "\r\n  原始 prompt 首行  \r\n第二行\t中文 αβγ\n\n   末尾空白   \n"
	var mu sync.Mutex
	seen := map[string]string{}
	writeRunner := autoNormalRunner()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		mu.Lock()
		seen[spec.ID] = spec.Prompt
		mu.Unlock()
		return writeRunner.Run(context.Background(), spec, emit)
	}
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)

	res, err := e.Submit(Command{
		ID: "pkgs-seal-exact", RunID: env.runID, Kind: CmdSubmitPackages,
		Payload: mustJSON(SubmitPackagesPayload{
			RunID: env.runID,
			Packages: []agent.WorkPackage{{
				ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1",
			}},
			Prompts: map[string]string{"WP-1": rawPrompt},
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("submit packages failed: res=%+v err=%v", res, err)
	}
	autoWaitPkgStatus(t, e, env.runID, "WP-1", PkgAwaitingReview)

	proj := e.Projection()
	var stepID string
	for _, id := range proj.Runs[env.runID].StepOrder {
		s := proj.Runs[env.runID].Steps[id]
		if s != nil && s.WorkPackageID == "WP-1" && s.Kind == StepKindInitial {
			stepID = s.ID
		}
	}
	if stepID == "" {
		t.Fatal("找不到 WP-1 初始步骤")
	}
	mu.Lock()
	gotRunnerPrompt, sawRunner := seen[stepID]
	mu.Unlock()
	if !sawRunner || gotRunnerPrompt != rawPrompt {
		t.Fatalf("Runner 收到的 Prompt 与期望原文不一致: saw=%v got=%q want=%q", sawRunner, gotRunnerPrompt, rawPrompt)
	}

	root := e.Store().Root()
	// 新打开的 DetailReader 只读磁盘 prompts 文件并核对摘要，不依赖 Engine 内存。
	r1, err := NewDetailReader(root)
	if err != nil {
		t.Fatalf("NewDetailReader: %v", err)
	}
	got, err := r1.CopyPrompt(env.runID, stepID)
	if err != nil {
		t.Fatalf("CopyPrompt: %v", err)
	}
	if got != rawPrompt {
		t.Fatalf("CopyPrompt 与 StepSpec.Prompt 不逐字节一致:\n got=%q\nwant=%q", got, rawPrompt)
	}
	// 再开一个新 reader（等价重开进程后读取）仍一致。
	r2, err := NewDetailReader(root)
	if err != nil {
		t.Fatalf("NewDetailReader(2): %v", err)
	}
	got2, err := r2.CopyPrompt(env.runID, stepID)
	if err != nil || got2 != rawPrompt {
		t.Fatalf("重开 DetailReader 后 CopyPrompt 不一致: got=%q err=%v", got2, err)
	}

	js, err := e.Store().ReadEvents(env.runID)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	digest := store.DigestBytes([]byte(rawPrompt))
	var sealedSeq, startedSeq, completedSeq uint64
	sawSealed := false
	for _, rec := range js.Records {
		switch {
		case rec.Kind == "prompt.sealed" && rec.StepID == stepID:
			sawSealed = true
			sealedSeq = rec.Seq
			if rec.Body != rawPrompt {
				t.Fatalf("prompt.sealed 审计正文不是 prompt 原文: got=%q want=%q", rec.Body, rawPrompt)
			}
			if rec.Truncated {
				t.Fatal("cleanPrompt 与 raw 相同，prompt.sealed 不应标记 Truncated")
			}
			if rec.PromptDigest != digest || rec.RawDigest != digest {
				t.Fatalf("prompt.sealed 摘要错误: got=%s/%s want=%s", rec.PromptDigest, rec.RawDigest, digest)
			}
		case rec.Kind == "step.started" && rec.StepID == stepID:
			startedSeq = rec.Seq
			if rec.Body != rawPrompt {
				t.Fatalf("step.started Body 与 prompt 原文不一致: got=%q want=%q", rec.Body, rawPrompt)
			}
		case rec.Kind == "step.completed" && rec.StepID == stepID:
			completedSeq = rec.Seq
		}
	}
	if !sawSealed || sealedSeq == 0 {
		t.Fatal("缺少 prompt.sealed 审计事件")
	}
	if !(sealedSeq < startedSeq && startedSeq < completedSeq) {
		t.Fatalf("顺序必须为 prompt.sealed < step.started < step.completed，实际 seq=%d/%d/%d", sealedSeq, startedSeq, completedSeq)
	}

	// 篡改 prompt 文件后，摘要不匹配必须报错而不是返回被改内容。
	promptPath := filepath.Join(root, "runs", env.runID, "prompts", stepID+".txt")
	if err := os.WriteFile(promptPath, []byte("tampered prompt bytes"), 0o600); err != nil {
		t.Fatalf("tamper prompt: %v", err)
	}
	r3, err := NewDetailReader(root)
	if err != nil {
		t.Fatalf("NewDetailReader(3): %v", err)
	}
	if _, err := r3.CopyPrompt(env.runID, stepID); err == nil {
		t.Fatal("prompt 文件被篡改后 CopyPrompt 必须报 digest 不匹配")
	} else if !strings.Contains(err.Error(), "digest") {
		t.Fatalf("篡改报错应包含 digest 校验失败信息: %v", err)
	}
}

// TestEngineSealsPromptForAllStepKinds 验证 review/rework/repair/cold-start 等经 step.submit 实际启动的
// 步骤同样在 Runner 前封存 prompt 原文（封存集中在 launchStep，所有启动路径共用）。
func TestEngineSealsPromptForAllStepKinds(t *testing.T) {
	env := newAutoMergeEnv(t, "run-seal-kinds", nil)
	var mu sync.Mutex
	seen := map[string]string{}
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		mu.Lock()
		seen[spec.ID] = spec.Prompt
		mu.Unlock()
		return StepResult{
			SessionID: "sess-" + string(spec.MemberID), Final: "done " + spec.Kind,
			ExitCode: 0, Delivered: true, WriteState: WriteNone,
		}, nil
	}
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	root := e.Store().Root()

	cases := []struct {
		kind   string
		member string
		prompt string
	}{
		{StepKindReview, "reviewer.main", "\r\n  review prompt 首行  \r\n审查 αβγ\n  "},
		{StepKindRework, "coder.c1", "\t rework prompt\n第二行\t \n"},
		{StepKindRepair, "reviewer.main", "  repair prompt  结束  \n\n"},
		{StepKindColdStart, "coder.c1", "  cold start 中文 αβγ\r\n末尾无换行  "},
	}
	for i, tc := range cases {
		stepID := fmt.Sprintf("seal-kind-%d", i)
		res, err := e.Submit(Command{
			ID: "sub-" + stepID, RunID: env.runID, Kind: CmdSubmitStep,
			Payload: mustJSON(SubmitStepPayload{
				RunID: env.runID, StepID: stepID, MemberID: agent.MemberID(tc.member),
				Kind: tc.kind, Prompt: tc.prompt,
				ActionPlan: agent.ActionPlan{
					ID: "ap-" + stepID, MemberID: tc.member,
					WriteKeys: agent.DomainSet{Complete: true},
				},
			}),
		})
		if err != nil || !res.Accepted {
			t.Fatalf("提交 %s 步骤失败: res=%+v err=%v", tc.kind, res, err)
		}
		waitCond(t, 10*time.Second, "步骤 "+tc.kind+" 完成", func() bool {
			return stepByID(e.Projection(), env.runID, stepID).Status == StepDone
		})
		mu.Lock()
		gotPrompt, ok := seen[stepID]
		mu.Unlock()
		if !ok || gotPrompt != tc.prompt {
			t.Fatalf("%s Runner 收到 Prompt 不一致: saw=%v got=%q want=%q", tc.kind, ok, gotPrompt, tc.prompt)
		}
		reader, rerr := NewDetailReader(root)
		if rerr != nil {
			t.Fatalf("%s NewDetailReader: %v", tc.kind, rerr)
		}
		got, err := reader.CopyPrompt(env.runID, stepID)
		if err != nil {
			t.Fatalf("%s CopyPrompt: %v", tc.kind, err)
		}
		if got != tc.prompt {
			t.Fatalf("%s CopyPrompt 不一致:\n got=%q\nwant=%q", tc.kind, got, tc.prompt)
		}
		js, err := e.Store().ReadEvents(env.runID)
		if err != nil {
			t.Fatalf("ReadEvents: %v", err)
		}
		found := false
		for _, rec := range js.Records {
			if rec.Kind == "prompt.sealed" && rec.StepID == stepID {
				found = true
				if rec.Body != tc.prompt || rec.Truncated {
					t.Fatalf("%s prompt.sealed 正文/截断标记错误: body=%q truncated=%v", tc.kind, rec.Body, rec.Truncated)
				}
				if rec.PromptDigest != store.DigestBytes([]byte(tc.prompt)) {
					t.Fatalf("%s prompt.sealed 摘要错误", tc.kind)
				}
			}
		}
		if !found {
			t.Fatalf("%s 缺少 prompt.sealed 审计事件", tc.kind)
		}
	}
}
