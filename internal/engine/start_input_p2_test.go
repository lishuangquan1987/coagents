package engine

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// newStartInputTestEngine 建立独立 store + Engine；测试结束按 Engine、Store 顺序关闭。
func newStartInputTestEngine(t *testing.T, runner Runner) (*Engine, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	e, err := NewEngine(Config{Store: st, Runner: runner, MaxRounds: 3})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() {
		_ = e.Close()
		_ = st.Close()
	})
	return e, st
}

func submitStartInput(t *testing.T, e *Engine, cmdID, sid string, p StartSessionPayload) (CommandResult, error) {
	t.Helper()
	return e.Submit(Command{ID: cmdID, SessionID: sid, Kind: CmdSessionStart, Payload: mustJSON(p)})
}

func waitStartStepStatus(t *testing.T, e *Engine, runID, stepID, want string) {
	t.Helper()
	waitCond(t, 15*time.Second, fmt.Sprintf("首步 %s 状态变为 %s", stepID, want), func() bool {
		return stepByID(e.Projection(), runID, stepID).Status == want
	})
}

// snapshotStoreTree 记录 root 下全部文件/目录路径，用于证明校验失败没有产生任何磁盘写入。
func snapshotStoreTree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("遍历 store root %s: %v", root, err)
	}
	return out
}

// assertStartInputRejectedAtomically 断言校验失败后没有 session/run 进入投影或磁盘，版本不变且 Runner 未被调用。
func assertStartInputRejectedAtomically(
	t *testing.T, e *Engine, runner *scriptedRunner, st *store.Store,
	sid, runID string, beforeVersion uint64, beforeTree []string,
) {
	t.Helper()
	proj := e.Projection()
	if proj.Version != beforeVersion {
		t.Fatalf("校验失败不得推进版本: got=%d want=%d", proj.Version, beforeVersion)
	}
	if _, ok := proj.Sessions[sid]; ok {
		t.Fatalf("校验失败不得在投影中留下 session %s", sid)
	}
	if _, ok := proj.Runs[runID]; ok {
		t.Fatalf("校验失败不得在投影中留下 run %s", runID)
	}
	if len(proj.Sessions) != 0 || len(proj.Runs) != 0 {
		t.Fatalf("校验失败后投影应为空: sessions=%v runs=%v", proj.Sessions, proj.Runs)
	}
	if _, err := os.Stat(filepath.Join(st.Root(), "runs", runID)); !os.IsNotExist(err) {
		t.Fatalf("校验失败不得创建 run 目录 %s: err=%v", runID, err)
	}
	runsDir := filepath.Join(st.Root(), "runs")
	if entries, err := os.ReadDir(runsDir); err == nil {
		if len(entries) != 0 {
			t.Fatalf("校验失败后 runs 目录应为空，实际: %v", entries)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("读取 runs 目录失败: %v", err)
	}
	if _, err := os.Stat(filepath.Join(st.Root(), "sessions", sid+".json")); !os.IsNotExist(err) {
		t.Fatalf("校验失败不得写入 session 文件 %s.json: err=%v", sid, err)
	}
	afterTree := snapshotStoreTree(t, st.Root())
	if !reflect.DeepEqual(beforeTree, afterTree) {
		t.Fatalf("校验失败不得产生任何磁盘变化:\nbefore=%v\nafter=%v", beforeTree, afterTree)
	}
	if calls := runner.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("校验失败不得调用 Runner，实际调用 %d 次", len(calls))
	}
}

// TestStartSessionWithUserInputCreatesFirstStepAndFeed 验证首条输入与首步在同一个 session.start 命令内建立：
// 只读默认成员经自动空写计划放行；首步为 initial，raw prompt 逐字节封存并交给 Runner，用户原文是 feed 首条，
// 完成后写入成员结果消息，全程不进入 needs-human。
func TestStartSessionWithUserInputCreatesFirstStepAndFeed(t *testing.T) {
	const (
		sid   = "sess-start-user-input"
		runID = "run-start-user-input-1"
	)
	replyText := "已收到首条输入，只读审查完成。\n保留末尾空格  "
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		return StepResult{Final: replyText, ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
	}
	e, st := newStartInputTestEngine(t, runner)
	workDir := t.TempDir()
	fr, bindings := defaultTestRoles(t, "coder.c1")
	userInput := "  首行群聊用户原文 αβγ\r\n第二行\t保留尾随空格  \n"

	res, err := submitStartInput(t, e, "start-user-input-1", sid, StartSessionPayload{
		RunID: runID, Dir: workDir, Cwd: workDir, DefaultRole: "reviewer", GroupName: "g-start-user-input",
		WorkMerge: "manual", FrozenRules: agent.FrozenRules{Roles: fr, Binding: bindings},
		Bindings: bindings, UserInput: userInput,
	})
	if err != nil || !res.Accepted {
		t.Fatalf("session.start（UserInput）应被受理: res=%+v err=%v", res, err)
	}
	if res.SessionID != sid || res.RunID != runID {
		t.Fatalf("session.start 返回的 SessionID/RunID 不符: %+v", res)
	}
	if want := "step-" + runID + "-1"; res.StepID != want {
		t.Fatalf("首步 ID 应为确定性的 %q，实际 %q", want, res.StepID)
	}
	if res.Status != "running" || res.RulesDigest == "" || len(res.FrozenRules.Roles) == 0 {
		t.Fatalf("session.start 应返回 running 与冻结规则: %+v", res)
	}

	waitStartStepStatus(t, e, runID, res.StepID, StepDone)

	proj := e.Projection()
	runProj := proj.Runs[runID]
	if len(runProj.Steps) != 1 || len(runProj.StepOrder) != 1 || runProj.StepOrder[0] != res.StepID {
		t.Fatalf("run 应恰有一个首步 %s: steps=%d order=%v", res.StepID, len(runProj.Steps), runProj.StepOrder)
	}
	step := stepByID(proj, runID, res.StepID)
	if step.Kind != StepKindInitial || step.Status != StepDone {
		t.Fatalf("首步应为 initial 并最终完成: %+v", step)
	}
	if step.MemberID != "reviewer.main" || step.RoleID != "reviewer" {
		t.Fatalf("默认主成员应解析为只读的 reviewer.main: %+v", step.StepSpec)
	}
	if !bytes.Equal([]byte(step.Prompt), []byte(userInput)) {
		t.Fatalf("首步 Prompt 必须逐字节等于 UserInput（不 trim）: got=%q want=%q", step.Prompt, userInput)
	}
	if !step.ReadOnly || !step.ActionPlan.WriteKeys.Complete || len(step.ActionPlan.WriteKeys.Keys) != 0 ||
		step.ActionPlan.MemberID != "reviewer.main" || step.ActionPlan.WriteKeys.EvidenceRef != "read-only-role" {
		t.Fatalf("只读默认成员应自动获得空写受信 ActionPlan: %+v", step.ActionPlan)
	}
	if step.FrozenRulesDigest != res.RulesDigest || step.Err != "" || step.FinishedAt.IsZero() || step.WriteState != WriteNone {
		t.Fatalf("首步冻结规则摘要/终态字段不准确: %+v", step)
	}
	if runProj.NeedsHuman || runProj.State != "idle" {
		t.Fatalf("首步正常完成后 run 不应 needs-human: %+v", runProj)
	}

	rawPrompt, digest, err := st.LoadPrompt(runID, res.StepID)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if !bytes.Equal(rawPrompt, []byte(userInput)) || digest == "" {
		t.Fatalf("封存的 prompt 原件必须逐字节等于 UserInput: got=%q want=%q digest=%q", rawPrompt, userInput, digest)
	}

	calls := runner.snapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("应只调用 Runner 一次，实际 %d 次", len(calls))
	}
	if !bytes.Equal([]byte(calls[0].Prompt), []byte(userInput)) {
		t.Fatalf("Runner 收到的 StepSpec.Prompt 必须与 UserInput 同字节: got=%q want=%q", calls[0].Prompt, userInput)
	}
	if calls[0].ID != res.StepID || calls[0].Kind != StepKindInitial || calls[0].MemberID != "reviewer.main" {
		t.Fatalf("Runner 收到的 StepSpec 身份不符: %+v", calls[0])
	}

	msgs := readFeedProduction(t, st, runID)
	if len(msgs) != 2 {
		t.Fatalf("首条输入完成后 feed 应恰有 2 条（用户原文+结果），实际 %d: %v", len(msgs), feedMessageIDs(msgs))
	}
	userMsg := msgs[0]
	if userMsg.ID != "feed-user-"+runID || userMsg.Author != AuthorUser || userMsg.Kind != KindUserInput {
		t.Fatalf("feed 首条必须是用户原文: %+v", userMsg)
	}
	if !bytes.Equal([]byte(userMsg.Body), []byte(userInput)) {
		t.Fatalf("feed 用户消息 Body 必须逐字节等于 UserInput: got=%q want=%q", userMsg.Body, userInput)
	}
	feedAssertRefFirst(t, userMsg, res.StepID)
	resultMsg := msgs[1]
	if resultMsg.ID != "feed-result-"+res.StepID || resultMsg.Author != "reviewer.main" || resultMsg.Kind != KindSpec || resultMsg.Role != "reviewer" {
		t.Fatalf("首步完成结果消息作者/类型/ID 不符: %+v", resultMsg)
	}
	if resultMsg.Body != replyText {
		t.Fatalf("首步完成结果必须保留 Final 原文: got=%q want=%q", resultMsg.Body, replyText)
	}
	feedAssertRefFirst(t, resultMsg, res.StepID)
	if !feedHasRef(resultMsg, "detail:"+runID) {
		t.Fatalf("首步结果消息缺少 detail ref: %v", resultMsg.Refs)
	}

	js, err := st.ReadEvents(runID)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	sawSealed, sawStarted := false, false
	for _, rec := range js.Records {
		if rec.StepID != res.StepID {
			continue
		}
		switch rec.Kind {
		case "prompt.sealed":
			sawSealed = true
			if rec.Body != userInput {
				t.Fatalf("prompt.sealed 审计正文应与 UserInput 同字节: %q", rec.Body)
			}
		case "step.started":
			sawStarted = true
			if rec.Body != userInput {
				t.Fatalf("step.started 审计正文应与 UserInput 同字节: %q", rec.Body)
			}
		}
	}
	if !sawSealed || !sawStarted {
		t.Fatalf("首步必须经既有 SealPrompt/launchStep 机制启动: sealed=%v started=%v", sawSealed, sawStarted)
	}
}

// TestStartSessionWithPromptOnlyNoUserFeed 验证 UserInput 为空仅 Prompt 非空时：建首步、无用户 feed、prompt 为 Prompt。
func TestStartSessionWithPromptOnlyNoUserFeed(t *testing.T) {
	const (
		sid   = "sess-start-prompt-only"
		runID = "run-start-prompt-only-1"
	)
	replyText := "按 Prompt 执行完成"
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		return StepResult{Final: replyText, ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
	}
	e, st := newStartInputTestEngine(t, runner)
	workDir := t.TempDir()
	fr, bindings := defaultTestRoles(t, "coder.c1")
	prompt := "  仅 step prompt 的原文；不写用户 feed\r\n第二行\t保留尾随空格  \n"

	res, err := submitStartInput(t, e, "start-prompt-only-1", sid, StartSessionPayload{
		RunID: runID, Dir: workDir, Cwd: workDir, DefaultRole: "reviewer", GroupName: "g-start-prompt-only",
		WorkMerge: "manual", FrozenRules: agent.FrozenRules{Roles: fr, Binding: bindings},
		Bindings: bindings, Prompt: prompt,
	})
	if err != nil || !res.Accepted {
		t.Fatalf("session.start（仅 Prompt）应被受理: res=%+v err=%v", res, err)
	}
	if res.StepID == "" || res.Status != "running" {
		t.Fatalf("仅 Prompt 也应创建首步并返回 running: %+v", res)
	}
	waitStartStepStatus(t, e, runID, res.StepID, StepDone)

	proj := e.Projection()
	runProj := proj.Runs[runID]
	if len(runProj.Steps) != 1 || runProj.StepOrder[0] != res.StepID {
		t.Fatalf("仅 Prompt 应恰有一个首步: order=%v", runProj.StepOrder)
	}
	step := stepByID(proj, runID, res.StepID)
	if step.Kind != StepKindInitial || step.MemberID != "reviewer.main" || step.Status != StepDone {
		t.Fatalf("首步应为 reviewer.main 的已完成 initial 步骤: %+v", step)
	}
	if step.Prompt != prompt {
		t.Fatalf("首步 Prompt 应原样等于 Prompt: got=%q want=%q", step.Prompt, prompt)
	}
	if runProj.NeedsHuman {
		t.Fatalf("首步正常完成后 run 不应 needs-human: %+v", runProj)
	}

	calls := runner.snapshotCalls()
	if len(calls) != 1 || calls[0].Prompt != prompt {
		t.Fatalf("Runner 应只收到一次 Prompt 原文: calls=%d", len(calls))
	}
	rawPrompt, _, err := st.LoadPrompt(runID, res.StepID)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if !bytes.Equal(rawPrompt, []byte(prompt)) {
		t.Fatalf("封存的 prompt 原件应逐字节等于 Prompt: got=%q want=%q", rawPrompt, prompt)
	}

	msgs := readFeedProduction(t, st, runID)
	if len(msgs) != 1 {
		t.Fatalf("仅 Prompt 时不应写用户 feed，只应有完成结果消息，实际 %d: %v", len(msgs), feedMessageIDs(msgs))
	}
	if feedHasID(msgs, "feed-user-"+runID) {
		t.Fatalf("UserInput 为空时不得出现用户消息: %v", feedMessageIDs(msgs))
	}
	first := msgs[0]
	if first.ID != "feed-result-"+res.StepID || first.Author != "reviewer.main" || first.Kind != KindSpec || first.Body != replyText {
		t.Fatalf("仅 Prompt 的完成结果消息不符: %+v", first)
	}
	feedAssertRefFirst(t, first, res.StepID)
}

// TestStartSessionWithUserInputAndPromptKeepsFeedAndPromptDistinct 验证两者同时非空时：
// feed 逐字节记录 UserInput，而封存并交给 Runner 的 step prompt 取 Prompt（不同字节，互不替代）。
func TestStartSessionWithUserInputAndPromptKeepsFeedAndPromptDistinct(t *testing.T) {
	const (
		sid   = "sess-start-input-and-prompt"
		runID = "run-start-input-and-prompt-1"
	)
	replyText := "两者分别处理完成"
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		return StepResult{Final: replyText, ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
	}
	e, st := newStartInputTestEngine(t, runner)
	workDir := t.TempDir()
	fr, bindings := defaultTestRoles(t, "coder.c1")
	userInput := "  群聊原文（逐字节进 feed）\n"
	prompt := "封存并交给 Runner 的 step prompt\r\n第二行  "

	res, err := submitStartInput(t, e, "start-input-and-prompt-1", sid, StartSessionPayload{
		RunID: runID, Dir: workDir, Cwd: workDir, DefaultRole: "reviewer", GroupName: "g-start-input-and-prompt",
		WorkMerge: "manual", FrozenRules: agent.FrozenRules{Roles: fr, Binding: bindings},
		Bindings: bindings, UserInput: userInput, Prompt: prompt,
	})
	if err != nil || !res.Accepted {
		t.Fatalf("session.start（UserInput+Prompt）应被受理: res=%+v err=%v", res, err)
	}
	waitStartStepStatus(t, e, runID, res.StepID, StepDone)

	step := stepByID(e.Projection(), runID, res.StepID)
	if step.Prompt != prompt {
		t.Fatalf("两者同时非空时 step Prompt 应取 Prompt 原文: got=%q want=%q", step.Prompt, prompt)
	}
	calls := runner.snapshotCalls()
	if len(calls) != 1 || calls[0].Prompt != prompt {
		t.Fatalf("Runner 应收到 Prompt 原文而非 UserInput: got=%q want=%q", calls[0].Prompt, prompt)
	}
	rawPrompt, _, err := st.LoadPrompt(runID, res.StepID)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if !bytes.Equal(rawPrompt, []byte(prompt)) {
		t.Fatalf("封存的 prompt 原件应逐字节等于 Prompt: got=%q want=%q", rawPrompt, prompt)
	}

	msgs := readFeedProduction(t, st, runID)
	if len(msgs) != 2 {
		t.Fatalf("feed 应恰有 2 条（UserInput+结果），实际 %d: %v", len(msgs), feedMessageIDs(msgs))
	}
	userMsg := msgs[0]
	if userMsg.ID != "feed-user-"+runID || userMsg.Author != AuthorUser || userMsg.Kind != KindUserInput {
		t.Fatalf("feed 首条必须是 UserInput 原文: %+v", userMsg)
	}
	if !bytes.Equal([]byte(userMsg.Body), []byte(userInput)) {
		t.Fatalf("feed 用户消息 Body 必须逐字节等于 UserInput: got=%q want=%q", userMsg.Body, userInput)
	}
	feedAssertRefFirst(t, userMsg, res.StepID)
	resultMsg := msgs[1]
	if resultMsg.ID != "feed-result-"+res.StepID || resultMsg.Body != replyText {
		t.Fatalf("首步完成结果消息不符: %+v", resultMsg)
	}
	feedAssertRefFirst(t, resultMsg, res.StepID)
}

// TestStartSessionWithInputRejectsWritableDefaultWithoutPlanAtomically 验证可写默认成员缺受信 ActionPlan 时，
// 首条输入被 ErrBadCommand 拒绝，且在投影/内存/磁盘上都不留下 session、run、快照或文件。
func TestStartSessionWithInputRejectsWritableDefaultWithoutPlanAtomically(t *testing.T) {
	const (
		sid   = "sess-start-deny-write"
		runID = "run-start-deny-write"
	)
	runner := &scriptedRunner{}
	e, st := newStartInputTestEngine(t, runner)
	workDir := t.TempDir()
	fr, bindings := defaultTestRoles(t, "coder.c1", "coder.c2")
	beforeVersion := e.Projection().Version
	beforeTree := snapshotStoreTree(t, st.Root())

	res, err := submitStartInput(t, e, "start-deny-write", sid, StartSessionPayload{
		RunID: runID, Dir: workDir, Cwd: workDir, DefaultRole: "coder", GroupName: "g-start-deny-write",
		WorkMerge: "manual", FrozenRules: agent.FrozenRules{Roles: fr, Binding: bindings},
		Bindings: bindings, UserInput: "写成员缺少受信 ActionPlan 的首条输入",
	})
	if err == nil {
		t.Fatalf("可写默认成员缺 ActionPlan 时必须拒绝，实际 res=%+v", res)
	}
	if !errors.Is(err, ErrBadCommand) {
		t.Fatalf("拒绝错误必须包装 ErrBadCommand: %v", err)
	}
	if !strings.Contains(err.Error(), "缺少受信 ActionPlan") {
		t.Fatalf("拒绝原因应明确说明首条输入缺少受信 ActionPlan: %v", err)
	}
	if res.Accepted {
		t.Fatalf("被拒绝的 session.start 不得 Accepted: %+v", res)
	}
	assertStartInputRejectedAtomically(t, e, runner, st, sid, runID, beforeVersion, beforeTree)
}

// TestStartSessionWithInputRejectsInvalidPlanAtomically 覆盖首条输入的其余计划/成员校验分支，均须在落盘前拒绝。
func TestStartSessionWithInputRejectsInvalidPlanAtomically(t *testing.T) {
	runner := &scriptedRunner{}
	e, st := newStartInputTestEngine(t, runner)
	workDir := t.TempDir()
	fr, bindings := defaultTestRoles(t, "coder.c1", "coder.c2")
	beforeVersion := e.Projection().Version
	beforeTree := snapshotStoreTree(t, st.Root())
	validPlan := func(member string) agent.ActionPlan {
		return agent.ActionPlan{MemberID: member, WriteKeys: agent.DomainSet{Complete: true}}
	}
	cases := []struct {
		name       string
		member     agent.MemberID
		plan       agent.ActionPlan
		wantSubstr string
	}{
		{
			name:   "write_keys_not_empty",
			member: "coder.c1",
			plan: agent.ActionPlan{MemberID: "coder.c1", WriteKeys: agent.DomainSet{
				Complete: true,
				Keys:     []agent.DomainKey{{Kind: "path", Identity: "repo", Resource: "a.go"}},
			}},
			wantSubstr: "无写键",
		},
		{
			name:       "write_keys_incomplete",
			member:     "coder.c1",
			plan:       agent.ActionPlan{MemberID: "coder.c1"},
			wantSubstr: "Complete=true",
		},
		{
			name:       "plan_member_mismatch",
			member:     "coder.c1",
			plan:       validPlan("coder.c2"),
			wantSubstr: "不一致",
		},
		{
			name:       "default_main_member_mismatch",
			member:     "",
			plan:       validPlan("coder.c2"),
			wantSubstr: "不一致",
		},
		{
			name:       "unknown_member",
			member:     "coder.ghost",
			plan:       validPlan("coder.ghost"),
			wantSubstr: "不在冻结会话",
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sid := fmt.Sprintf("sess-start-invalid-plan-%d", i)
			runID := fmt.Sprintf("run-start-invalid-plan-%d", i)
			res, err := submitStartInput(t, e, "start-invalid-plan-"+tc.name, sid, StartSessionPayload{
				RunID: runID, Dir: workDir, Cwd: workDir, DefaultRole: "coder", GroupName: "g-" + sid,
				WorkMerge: "manual", FrozenRules: agent.FrozenRules{Roles: fr, Binding: bindings},
				Bindings: bindings, UserInput: "写成员必须带无写键 Complete=true 的受信计划",
				MemberID: tc.member, ActionPlan: tc.plan,
			})
			if err == nil {
				t.Fatalf("%s 应被拒绝，实际 res=%+v", tc.name, res)
			}
			if !errors.Is(err, ErrBadCommand) {
				t.Fatalf("%s 拒绝错误应包装 ErrBadCommand: %v", tc.name, err)
			}
			if res.Accepted {
				t.Fatalf("%s 拒绝结果不得 Accepted: %+v", tc.name, res)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("%s 错误原因缺少 %q: %v", tc.name, tc.wantSubstr, err)
			}
			assertStartInputRejectedAtomically(t, e, runner, st, sid, runID, beforeVersion, beforeTree)
		})
	}
}

// TestStartSessionWithInputAcceptsReadOnlyAutoPlanAndExplicitPlan 验证：
// 只读成员缺省自动获得空写受信计划；可写成员携带无写键 Complete=true 的显式受信计划可正常建步并由 Runner 执行。
func TestStartSessionWithInputAcceptsReadOnlyAutoPlanAndExplicitPlan(t *testing.T) {
	const replyText = "首步已完成"
	newRunner := func() *scriptedRunner {
		return &scriptedRunner{fn: func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
			return StepResult{Final: replyText, ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
		}}
	}

	t.Run("read_only_auto_plan", func(t *testing.T) {
		const (
			sid   = "sess-start-readonly-auto"
			runID = "run-start-readonly-auto-1"
		)
		runner := newRunner()
		e, _ := newStartInputTestEngine(t, runner)
		workDir := t.TempDir()
		fr, bindings := defaultTestRoles(t, "coder.c1")
		res, err := submitStartInput(t, e, "start-readonly-auto-1", sid, StartSessionPayload{
			RunID: runID, Dir: workDir, Cwd: workDir, DefaultRole: "reviewer", GroupName: "g-readonly-auto",
			WorkMerge: "manual", FrozenRules: agent.FrozenRules{Roles: fr, Binding: bindings},
			Bindings: bindings, UserInput: "只读成员自动空写计划",
		})
		if err != nil || !res.Accepted {
			t.Fatalf("只读默认成员应自动放行: res=%+v err=%v", res, err)
		}
		waitStartStepStatus(t, e, runID, res.StepID, StepDone)

		step := stepByID(e.Projection(), runID, res.StepID)
		if step.MemberID != "reviewer.main" || !step.ReadOnly || step.Kind != StepKindInitial {
			t.Fatalf("首步应为只读 reviewer.main 的 initial 步骤: %+v", step.StepSpec)
		}
		if !step.ActionPlan.WriteKeys.Complete || len(step.ActionPlan.WriteKeys.Keys) != 0 ||
			step.ActionPlan.WriteKeys.EvidenceRef != "read-only-role" || step.ActionPlan.MemberID != "reviewer.main" {
			t.Fatalf("只读自动计划应为空写、Complete=true 且绑定真实成员: %+v", step.ActionPlan)
		}
		if step.ActionPlan.ID == "" {
			t.Fatalf("自动计划应生成确定性 ID: %+v", step.ActionPlan)
		}
		calls := runner.snapshotCalls()
		if len(calls) != 1 || calls[0].ActionPlan.WriteKeys.EvidenceRef != "read-only-role" {
			t.Fatalf("Runner 应收到自动只读计划且只调用一次: calls=%d", len(calls))
		}
	})

	t.Run("writable_member_explicit_plan", func(t *testing.T) {
		const (
			sid   = "sess-start-writable-plan"
			runID = "run-start-writable-plan-1"
		)
		runner := newRunner()
		e, st := newStartInputTestEngine(t, runner)
		workDir := t.TempDir()
		fr, bindings := defaultTestRoles(t, "coder.c1", "coder.c2")
		plan := agent.ActionPlan{
			ID: "ap-explicit-coder-c2", MemberID: "coder.c2", Operation: "write",
			WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "declared-empty"},
		}
		res, err := submitStartInput(t, e, "start-writable-plan-1", sid, StartSessionPayload{
			RunID: runID, Dir: workDir, Cwd: workDir, DefaultRole: "coder", GroupName: "g-writable-plan",
			WorkMerge: "manual", FrozenRules: agent.FrozenRules{Roles: fr, Binding: bindings},
			Bindings: bindings, UserInput: "写成员显式声明无写键受信计划",
			MemberID: "coder.c2", ActionPlan: plan,
		})
		if err != nil || !res.Accepted {
			t.Fatalf("写成员显式受信计划应放行: res=%+v err=%v", res, err)
		}
		waitStartStepStatus(t, e, runID, res.StepID, StepDone)

		step := stepByID(e.Projection(), runID, res.StepID)
		if step.MemberID != "coder.c2" || step.RoleID != "coder" || step.ReadOnly {
			t.Fatalf("显式成员应解析为可写 coder.c2: %+v", step.StepSpec)
		}
		if step.ActionPlan.ID != "ap-explicit-coder-c2" || step.ActionPlan.MemberID != "coder.c2" ||
			!step.ActionPlan.WriteKeys.Complete || len(step.ActionPlan.WriteKeys.Keys) != 0 {
			t.Fatalf("显式受信计划应按原值绑定成员: %+v", step.ActionPlan)
		}
		if step.Status != StepDone || step.Err != "" || e.Projection().Runs[runID].NeedsHuman {
			t.Fatalf("显式计划首步应正常完成且不 needs-human: step=%+v", step)
		}
		calls := runner.snapshotCalls()
		if len(calls) != 1 || calls[0].MemberID != "coder.c2" || calls[0].ActionPlan.ID != "ap-explicit-coder-c2" {
			t.Fatalf("Runner 应收到显式计划和指定成员: calls=%d", len(calls))
		}
		msgs := readFeedProduction(t, st, runID)
		if len(msgs) != 2 || msgs[0].Author != AuthorUser || msgs[0].Kind != KindUserInput {
			t.Fatalf("显式计划首步完成后 feed 应为用户原文+结果: %v", feedMessageIDs(msgs))
		}
		if msgs[1].Author != "coder.c2" || msgs[1].Kind != KindSpec || msgs[1].ID != "feed-result-"+res.StepID {
			t.Fatalf("显式计划首步结果消息不符: %+v", msgs[1])
		}
		feedAssertRefFirst(t, msgs[1], res.StepID)
	})
}

// TestStartSessionWithInputFeedFailureDoesNotStartRunner 注入真实 feed 落盘失败（feed.jsonl 路径被目录占用）：
// 首条输入建步后 feed 写失败，命令明确失败且步骤/run 如实 needs-human，绝不启动 Runner 或封存 prompt。
func TestStartSessionWithInputFeedFailureDoesNotStartRunner(t *testing.T) {
	const (
		sid   = "sess-start-feed-fail"
		runID = "run-start-feed-fail"
	)
	runner := &scriptedRunner{fn: func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		return StepResult{}, errors.New("feed 写失败时 Runner 绝不能被调用")
	}}
	e, st := newStartInputTestEngine(t, runner)
	workDir := t.TempDir()
	fr, bindings := defaultTestRoles(t, "coder.c1")
	feedPath := filepath.Join(st.Root(), "runs", runID, "feed.jsonl")
	if err := os.MkdirAll(feedPath, 0o700); err != nil {
		t.Fatalf("注入 feed 写入失败（目录占用 feed.jsonl）: %v", err)
	}
	userInput := "  不能静默丢失的首条用户原话\n"
	res, err := submitStartInput(t, e, "start-feed-fail-1", sid, StartSessionPayload{
		RunID: runID, Dir: workDir, Cwd: workDir, DefaultRole: "reviewer", GroupName: "g-start-feed-fail",
		WorkMerge: "manual", FrozenRules: agent.FrozenRules{Roles: fr, Binding: bindings},
		Bindings: bindings, UserInput: userInput,
	})
	if err == nil {
		t.Fatal("feed 写失败时首条输入命令必须返回错误，不能静默成功")
	}
	if !errors.Is(err, errFeedWrite) {
		t.Fatalf("命令错误应可用于识别 feed 写入失败: %v", err)
	}
	if res.Accepted || res.Status != "feed-write-failed" || res.RunID != runID || res.StepID == "" {
		t.Fatalf("feed 写失败时命令结果不得表现为成功: %+v", res)
	}
	if !strings.Contains(res.Reason, "feed message not persisted") {
		t.Fatalf("命令失败原因应明确说明 feed 未落盘: %q", res.Reason)
	}
	if calls := runner.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("用户输入未写入 feed 时不得启动 Runner，实际调用 %d 次", len(calls))
	}
	proj := e.Projection()
	runProj, ok := proj.Runs[runID]
	if !ok {
		t.Fatalf("feed 写失败发生在会话/run 建立之后，run 应如实存在: %v", proj.Runs)
	}
	if _, ok := proj.Sessions[sid]; !ok {
		t.Fatal("feed 写失败发生在冻结之后，session 应如实存在")
	}
	if !runProj.NeedsHuman || runProj.State != "needs-human" {
		t.Fatalf("feed 写失败后 run 必须如实 needs-human: %+v", runProj)
	}
	step := runProj.Steps[res.StepID]
	if step == nil || step.Status != StepNeedsHuman || step.Err == "" || step.WriteState != WriteNone || step.FinishedAt.IsZero() {
		t.Fatalf("步骤必须如实归约为 needs-human 并记录错误/无写入: %+v", step)
	}
	js, rerr := st.ReadEvents(runID)
	if rerr != nil {
		t.Fatalf("ReadEvents: %v", rerr)
	}
	sawFeedFailed, sawSealed, sawStarted := false, false, false
	for _, rec := range js.Records {
		if rec.Kind == "prompt.sealed" {
			sawSealed = true
		}
		if rec.StepID != res.StepID {
			continue
		}
		switch rec.Kind {
		case "feed.failed":
			sawFeedFailed = true
			if !strings.Contains(rec.Body, "feed-user-"+runID) || !strings.Contains(rec.Body, "未落盘") {
				t.Fatalf("feed.failed 审计正文缺少消息 ID/原因: %q", rec.Body)
			}
		case "step.started":
			sawStarted = true
		}
	}
	if !sawFeedFailed {
		t.Fatal("feed 写失败必须留下 feed.failed 审计事件")
	}
	if sawSealed || sawStarted {
		t.Fatalf("未启动 Runner 的步骤不应有 prompt.sealed/step.started: sealed=%v started=%v", sawSealed, sawStarted)
	}
	if _, rerr := readFeedProductionGuarded(st, runID); rerr == nil {
		t.Fatal("feed 消息确实未落盘：Read 应因目录占用失败，而不是返回成功")
	}
}

// TestStartSessionWithoutInputKeepsStartedCompatibility 验证 UserInput/Prompt 都为空时保持旧行为：
// 不论默认成员只读还是可写、是否给 ActionPlan，都不建首步（也不触发首条输入的计划校验），返回 started。
func TestStartSessionWithoutInputKeepsStartedCompatibility(t *testing.T) {
	cases := []struct {
		name        string
		defaultRole string
	}{
		{name: "read_only_default", defaultRole: "reviewer"},
		{name: "writable_default_without_plan", defaultRole: "coder"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &scriptedRunner{}
			e, st := newStartInputTestEngine(t, runner)
			workDir := t.TempDir()
			fr, bindings := defaultTestRoles(t, "coder.c1")
			sid := "sess-start-compat-" + tc.name
			res, err := submitStartInput(t, e, "start-compat-"+tc.name, sid, StartSessionPayload{
				Dir: workDir, Cwd: workDir, DefaultRole: tc.defaultRole, GroupName: "g-" + sid,
				WorkMerge: "manual", FrozenRules: agent.FrozenRules{Roles: fr, Binding: bindings},
				Bindings: bindings,
			})
			if err != nil || !res.Accepted {
				t.Fatalf("无首条输入时 session.start 应保持原行为成功: res=%+v err=%v", res, err)
			}
			if res.Status != "started" || res.StepID != "" {
				t.Fatalf("无首条输入不应建步，应返回 started: %+v", res)
			}
			if wantRun := sid + "-run-1"; res.RunID != wantRun {
				t.Fatalf("无首条输入默认 runID 应保持 %s: %+v", wantRun, res)
			}
			proj := e.Projection()
			runProj := proj.Runs[res.RunID]
			if len(runProj.Steps) != 0 || len(runProj.StepOrder) != 0 {
				t.Fatalf("无首条输入不应创建步骤: steps=%d order=%v", len(runProj.Steps), runProj.StepOrder)
			}
			if sessProj, ok := proj.Sessions[sid]; !ok || len(sessProj.RunIDs) != 1 {
				t.Fatalf("无首条输入仍应冻结会话并登记首个 run: %+v", sessProj)
			}
			if msgs := readFeedProduction(t, st, res.RunID); len(msgs) != 0 {
				t.Fatalf("无首条输入不应写 feed: %v", feedMessageIDs(msgs))
			}
			time.Sleep(150 * time.Millisecond)
			if calls := runner.snapshotCalls(); len(calls) != 0 {
				t.Fatalf("无首条输入不得调用 Runner，实际调用 %d 次", len(calls))
			}
		})
	}
}
