package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/roles"
	"coagents/internal/store"
)

// cardsQuestionRoles 构造一个只读、只允许写 outbox/questions.json 的 analyst 主成员。
func cardsQuestionRoles(t *testing.T, cwd string) ([]agent.FrozenRole, []agent.SessionBinding) {
	t.Helper()
	rt, err := roles.Parse([]byte(`
id = "analyst"
name = "需求分析师"
sandbox = "read-only"
approval = "never"
schema = "none"
owns = ["outbox/questions.json"]
prompt = "你是需求分析师，需要澄清时写入 outbox/questions.json。"
[[member]]
id = "analyst"
agent = "dsh"
`))
	if err != nil {
		t.Fatalf("parse analyst role: %v", err)
	}
	fr, err := roles.Freeze(rt)
	if err != nil {
		t.Fatalf("freeze analyst role: %v", err)
	}
	bindings := make([]agent.SessionBinding, 0, len(fr))
	for _, r := range fr {
		bindings = append(bindings, agent.SessionBinding{
			Member: r.Member, AgentID: r.AgentID, Driver: "dsh",
			SessionID: agent.SessionID("backend-" + string(r.Member)),
			Cwd:       cwd, ModelObserved: agent.ModelObserved{EntryVersion: "v1.0.0"},
		})
	}
	return fr, bindings
}

// startCardsQuestionSession 用真实 session.start + 首条输入建立只读 initial 步骤，并把成员 cwd 指向真实 worktree。
func startCardsQuestionSession(t *testing.T, e *Engine, repo, worktree, sid, runID, input string) CommandResult {
	t.Helper()
	fr, bindings := cardsQuestionRoles(t, worktree)
	res, err := e.Submit(Command{
		ID: "start-" + runID, SessionID: sid, Kind: CmdSessionStart,
		Payload: mustJSON(StartSessionPayload{
			RunID: runID, Dir: repo, Cwd: worktree, Repo: repo,
			DefaultRole: "analyst", GroupName: "grp-" + runID,
			WorkMerge: "manual", MergeConfig: "manual", MaxRounds: 3,
			FrozenRules: agent.FrozenRules{ID: "fr-" + runID, Merge: "manual", Roles: fr},
			Bindings:    bindings, UserInput: input, MemberID: "analyst.analyst",
		}),
	})
	if err != nil || !res.Accepted {
		t.Fatalf("start question session %s failed: res=%+v err=%v", runID, res, err)
	}
	return res
}

// writingQuestionsRunner 在真实成员 worktree 的 outbox 写入 questions.json（不提交、不调用 Git）。
func writingQuestionsRunner(rawFor func(StepSpec) string) *scriptedRunner {
	r := &scriptedRunner{}
	r.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.WorkPackageID != "" || !spec.ReadOnly {
			return StepResult{Err: fmt.Errorf("questions runner 只允许无包只读步骤: pkg=%q readonly=%v", spec.WorkPackageID, spec.ReadOnly), ExitCode: 1, WriteState: WriteUnknown}, nil
		}
		dir := filepath.Join(spec.Cwd, ".coagents", "outbox", string(spec.MemberID))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
		}
		if err := os.WriteFile(filepath.Join(dir, "questions.json"), []byte(rawFor(spec)), 0o644); err != nil {
			return StepResult{Err: err, ExitCode: 1, WriteState: WriteUnknown}, nil
		}
		sid := spec.BackendSessionID
		if sid == "" {
			sid = "backend-" + string(spec.MemberID)
		}
		return StepResult{SessionID: sid, Final: "已输出 questions.json 草稿，等待用户回答", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
	}
	return r
}

func waitCardStepDone(t *testing.T, e *Engine, runID, stepID string) {
	t.Helper()
	waitCond(t, 45*time.Second, fmt.Sprintf("问题步骤 %s 完成", stepID), func() bool {
		return stepByID(e.Projection(), runID, stepID).Status == StepDone
	})
}

func cardByKind(cards []Card, kind string) (Card, bool) {
	for _, c := range cards {
		if c.Kind == kind {
			return c, true
		}
	}
	return Card{}, false
}

func cardsByKind(cards []Card, kind string) []Card {
	var out []Card
	for _, c := range cards {
		if c.Kind == kind {
			out = append(out, c)
		}
	}
	return out
}

func cardByID(cards []Card, id string) (Card, bool) {
	for _, c := range cards {
		if c.ID == id {
			return c, true
		}
	}
	return Card{}, false
}

func cardIDs(cards []Card) []string {
	out := make([]string, 0, len(cards))
	for _, c := range cards {
		out = append(out, c.ID)
	}
	return out
}

// assertCardsClaimsP4b 固化 P4b/P4c/P4d 的卡片 claims 承诺（保留函数名以最小化调用点改动）：
//   - question：只有 pending 才声明 answer 动作；可答 ⇔ CanAnswer=true 且唯一 answer 动作 enabled；
//     pending 不可答 → CanAnswer=false + AnswerReason 非空 + 唯一 disabled answer 动作（Reason 一致）；
//     answered/superseded → CanAnswer=false + AnswerReason 非空 + Actions 为空，绝不提供再次回答入口。
//   - abandon：只有真实取消且墓碑仍 cancelling、未放弃、停止未证实的等待步骤才 enabled（危险动作）；
//     其余一律 disabled + 真实 Reason；已 Abandoned/StopProven 绝不 enabled。
//   - review：P4d 起每张 review 卡恰好声明唯一非危险 retry 动作（rework.retry/「重试打回」）；disabled 给真实 Reason，
//     enabled 绝不能出现在已通过/完整通过的审阅上（仅未消耗打回且无排队打回、成员未锁、额度未满时由 claim 启用）。
//   - approval 唯一危险 approve（manual.approve）；merge 唯一危险 merge（package.merge）。
//     enabled 动作必须无 Reason，disabled 动作必须有真实 Reason；已发布/无 pending/blocker/完整通过等绝不 enabled。
func assertCardsClaimsP4b(t *testing.T, cards []Card) {
	t.Helper()
	manualCardsByPkg := map[string]map[string]bool{}
	markManualCard := func(c Card) {
		if c.PackageID == "" {
			return
		}
		if manualCardsByPkg[c.PackageID] == nil {
			manualCardsByPkg[c.PackageID] = map[string]bool{}
		}
		manualCardsByPkg[c.PackageID][c.Kind] = true
		if manualCardsByPkg[c.PackageID][CardKindApproval] && manualCardsByPkg[c.PackageID][CardKindMerge] {
			t.Fatalf("P4c 互斥违例：包 %s 同时发 approval 与 merge 卡", c.PackageID)
		}
	}
	for _, c := range cards {
		for _, a := range c.Actions {
			switch a.Action {
			case CardActionAnswer, CardActionAbandon:
			case CardActionApprove:
				if a.CommandKind != CmdManualApprove || a.Label != "人工复核放行" || !a.Dangerous {
					t.Fatalf("P4c approval 动作必须是 dangerous 的 manual.approve/「人工复核放行」: %+v", a)
				}
			case CardActionMerge:
				if a.CommandKind != CmdPackageMerge || a.Label != "确认合并" || !a.Dangerous {
					t.Fatalf("P4c merge 动作必须是 dangerous 的 package.merge/「确认合并」: %+v", a)
				}
			case CardActionRetry:
				if a.CommandKind != CmdRetryRework || a.Label != "重试打回" || a.Dangerous {
					t.Fatalf("P4d retry 动作必须是非危险的 rework.retry/「重试打回」: %+v", a)
				}
			case CardActionRework:
				if a.CommandKind != CmdManualRework || a.Label != "人工打回" || !a.Dangerous {
					t.Fatalf("P4d-2 rework 动作必须是 dangerous 的 manual.rework/「人工打回」: %+v", a)
				}
			default:
				t.Fatalf("P4b/P4c/P4d 卡片 %s 声明了未知/未接线动作 %q: %+v", c.ID, a.Action, a)
			}
			if a.CommandKind == "" || a.Label == "" {
				t.Fatalf("P4b/P4c 卡片 %s 的动作 %q 缺少 CommandKind/Label: %+v", c.ID, a.Action, a)
			}
			if !a.Enabled && strings.TrimSpace(a.Reason) == "" {
				t.Fatalf("P4b/P4c 卡片 %s 的禁用动作 %q 缺少真实 Reason: %+v", c.ID, a.Action, a)
			}
			if a.Enabled && a.Reason != "" {
				t.Fatalf("P4b/P4c 卡片 %s 的 enabled 动作 %q 不应带 Reason: %+v", c.ID, a.Action, a)
			}
		}
		switch c.Kind {
		case CardKindQuestion:
			if c.Question == nil {
				t.Fatalf("question 卡 %s 缺少 Question 详情", c.ID)
			}
			enabled := enabledCardActions(c.Actions)
			if c.Question.CanAnswer {
				if c.Status != questionPending || c.Question.Answered {
					t.Fatalf("question 卡 %s 仅 pending 且未 answered 才可 CanAnswer: status=%s answered=%v", c.ID, c.Status, c.Question.Answered)
				}
				if c.Question.AnswerReason != "" {
					t.Fatalf("可回答的问题卡 %s 不应带 AnswerReason: %q", c.ID, c.Question.AnswerReason)
				}
				if len(c.Actions) != 1 || len(enabled) != 1 {
					t.Fatalf("可回答的问题卡 %s 必须恰好声明一个 enabled 的 answer 动作: %+v", c.ID, c.Actions)
				}
				a := c.Actions[0]
				if a.Action != CardActionAnswer || a.CommandKind != CmdQuestionAnswer || a.Dangerous {
					t.Fatalf("问题卡 answer 动作声明不符: %+v", a)
				}
			} else {
				if strings.TrimSpace(c.Question.AnswerReason) == "" {
					t.Fatalf("不可回答的问题卡 %s 必须给出 AnswerReason: %+v", c.ID, c.Question)
				}
				if len(enabled) != 0 {
					t.Fatalf("不可回答的问题卡 %s 不得有 enabled 动作: %+v", c.ID, c.Actions)
				}
				if c.Status == questionPending {
					if len(c.Actions) != 1 || c.Actions[0].Action != CardActionAnswer || c.Actions[0].CommandKind != CmdQuestionAnswer {
						t.Fatalf("pending 不可答问题卡 %s 应只声明一个 disabled answer 动作: %+v", c.ID, c.Actions)
					}
					if c.Actions[0].Reason != c.Question.AnswerReason {
						t.Fatalf("pending 不可答问题卡 %s 的 action.Reason 与 AnswerReason 必须一致: action=%q answer=%q", c.ID, c.Actions[0].Reason, c.Question.AnswerReason)
					}
				} else {
					if len(c.Actions) != 0 {
						t.Fatalf("answered/superseded 问题卡 %s 不应声明任何动作: %+v", c.ID, c.Actions)
					}
					if c.Question.Answered != (c.Status == questionAnswered) {
						t.Fatalf("问题卡 %s 的 Answered 与 Status 不一致", c.ID)
					}
				}
			}
		case CardKindAbandon:
			if c.Abandon == nil {
				t.Fatalf("abandon 卡 %s 缺少 Abandon 详情", c.ID)
			}
			enabled := enabledCardActions(c.Actions)
			if len(enabled) > 0 {
				if c.Abandon.Abandoned || c.Abandon.StopProven || c.Status == StepAbandoned {
					t.Fatalf("已放弃/停止已证实的 abandon 卡 %s 不得 enabled: %+v", c.ID, c.Abandon)
				}
				if len(c.Actions) != 1 || len(enabled) != 1 {
					t.Fatalf("abandon 卡 %s 仅可声明一个 enabled 动作: %+v", c.ID, c.Actions)
				}
				a := c.Actions[0]
				if a.Action != CardActionAbandon || a.CommandKind != CmdAbandonStop || !a.Dangerous {
					t.Fatalf("abandon 动作声明不符（必须 dangerous 的 stop.abandon）: %+v", a)
				}
			} else {
				// 非 enabled 的 abandon 卡也声明一个 disabled 动作，并给出真实禁用原因。
				if len(c.Actions) != 1 || c.Actions[0].Action != CardActionAbandon || c.Actions[0].CommandKind != CmdAbandonStop || !c.Actions[0].Dangerous || c.Actions[0].Enabled {
					t.Fatalf("disabled abandon 卡 %s 应声明一个 disabled abandon 动作: %+v", c.ID, c.Actions)
				}
			}
		case CardKindReview:
			if c.Review == nil {
				t.Fatalf("review 卡 %s 缺少 Review 详情", c.ID)
			}
			// 每张 review 卡恰好声明唯一 retry 动作（disabled 也保留并给真实 Reason），不因展示审阅结论而启用。
			if len(c.Actions) != 1 {
				t.Fatalf("review 卡 %s 必须恰好声明一个 retry 动作: %+v", c.ID, c.Actions)
			}
			a := c.Actions[0]
			if a.Action != CardActionRetry || a.CommandKind != CmdRetryRework || a.Label != "重试打回" || a.Dangerous {
				t.Fatalf("review 卡 %s 的 retry 动作声明不符（必须非危险 rework.retry/「重试打回」）: %+v", c.ID, a)
			}
			if a.Enabled {
				if c.Review.ReviewPassed || c.Review.Verdict == "pass" || c.Status == "pass" {
					t.Fatalf("已通过/完整通过的 review 卡 %s 不得 enable retry: review=%+v action=%+v", c.ID, c.Review, a)
				}
				if c.Review.Gate.Known && c.Review.Gate.Complete && c.Review.Gate.Approved {
					t.Fatalf("完整通过 gate 的 review 卡 %s 不得 enable retry: %+v", c.ID, c.Review.Gate)
				}
			} else if strings.TrimSpace(a.Reason) == "" {
				t.Fatalf("disabled retry 的 review 卡 %s 必须给出真实 Reason: %+v", c.ID, a)
			}
		case CardKindApproval:
			markManualCard(c)
			if c.Approval == nil {
				t.Fatalf("approval 卡 %s 缺少 Approval 详情", c.ID)
			}
			if c.Status == PkgAwaitingAcceptance {
				t.Fatalf("awaiting-acceptance 包 %s 不得再发 approval 卡（已登记 pending，走 merge）", c.ID)
			}
			// P4d-2：approval 卡 = approve + rework（人工打回）两条动作共存；主 approve 断言原样保留。
			a := manualCardPrimaryAction(t, c)
			if a.Action != CardActionApprove || a.CommandKind != CmdManualApprove || !a.Dangerous || a.Label != "人工复核放行" {
				t.Fatalf("approval 卡 %s 必须声明 dangerous 的 approve/manual.approve 动作: %+v", c.ID, c.Actions)
			}
			if a.Enabled {
				if c.Approval.GateComplete && c.Approval.GatePass {
					t.Fatalf("已有完整通过 gate 的 approval 卡 %s 不得 enable approve: %+v", c.ID, c.Approval)
				}
				if c.Approval.BlockerBlocked {
					t.Fatalf("blocker 阻断的 approval 卡 %s 不得 enable approve: %+v", c.ID, c.Approval)
				}
				if c.Status != PkgReviewing && c.Status != PkgNeedsHuman {
					t.Fatalf("approval 卡 %s 仅在 reviewing/needs-human 可 enable approve: status=%s", c.ID, c.Status)
				}
			}
		case CardKindMerge:
			markManualCard(c)
			if c.Merge == nil {
				t.Fatalf("merge 卡 %s 缺少 Merge 详情", c.ID)
			}
			// P4d-2：merge 卡 = merge + rework（人工打回）两条动作共存（published 卡亦保留 disabled 的 rework+真实原因）；
			// 主 merge 断言原样保留。
			a := manualCardPrimaryAction(t, c)
			if a.Action != CardActionMerge || a.CommandKind != CmdPackageMerge || !a.Dangerous || a.Label != "确认合并" {
				t.Fatalf("merge 卡 %s 必须声明 dangerous 的 merge/package.merge 动作: %+v", c.ID, c.Actions)
			}
			if c.Merge.Pending && c.Merge.ExpectedDigest == "" {
				t.Fatalf("merge 卡 %s 声明 Pending=true 但 ExpectedDigest 为空: %+v", c.ID, c.Merge)
			}
			if !c.Merge.Pending && (c.Merge.ExpectedDigest != "" || c.Merge.ManualOnly) {
				t.Fatalf("merge 卡 %s 未登记 pending 却带摘要: %+v", c.ID, c.Merge)
			}
			if a.Enabled {
				if !c.Merge.Pending || c.Merge.CandidateSHA == "" || c.Merge.WorkMode != MergeModeManual {
					t.Fatalf("merge 卡 %s enable merge 必须已登记 pending 且绑定候选/work=manual: %+v", c.ID, c.Merge)
				}
				if c.Merge.Published || c.Status == PkgPublished {
					t.Fatalf("已发布 merge 卡 %s 不得 enable merge: %+v", c.ID, c.Merge)
				}
				switch c.Status {
				case PkgPassed, PkgAwaitingAcceptance, PkgNeedsHuman:
				default:
					t.Fatalf("merge 卡 %s 仅在 passed/awaiting-acceptance/needs-human 可 enable merge: status=%s", c.ID, c.Status)
				}
			}
			if c.Merge.Published && c.Merge.MergeCommit == "" && strings.TrimSpace(a.Reason) == "" {
				t.Fatalf("已发布但无 MergeCommit 的 merge 卡 %s 必须给出真实原因: %+v", c.ID, c)
			}
		default:
			if len(c.Actions) != 0 {
				t.Fatalf("未知 Kind 卡片 %s 不得声明动作: %+v", c.ID, c.Actions)
			}
		}
	}
}

// enabledCardActions 返回 enabled 的动作子集（用于断言精确的 enabled 集合）。
func enabledCardActions(actions []CardAction) []CardAction {
	var out []CardAction
	for _, a := range actions {
		if a.Enabled {
			out = append(out, a)
		}
	}
	return out
}

// manualCardPrimaryAction 返回 work=manual 的 approval/merge 卡上的主危险动作（approve 或 merge），同时固化 P4d-2 起
// 卡片必须恰好声明「主动作 + rework（人工打回）」两条动作：互斥/原有主动作断言不削弱，rework 必须为危险的
// manual.rework/「人工打回」；enabled 不得带 Reason，disabled 必带真实 Reason。调用方继续逐项断言主动作的
// Enabled/Reason/CommandKind；（published merge 卡的 rework 恒 disabled+真实原因）。
func manualCardPrimaryAction(t *testing.T, c Card) CardAction {
	t.Helper()
	primary, label, kind := CardActionApprove, "人工复核放行", CmdManualApprove
	if c.Kind == CardKindMerge {
		primary, label, kind = CardActionMerge, "确认合并", CmdPackageMerge
	}
	if len(c.Actions) != 2 {
		t.Fatalf("%s 卡 %s 必须恰好声明主动作 %s + rework 两条动作（P4d-2）: %+v", c.Kind, c.ID, primary, c.Actions)
	}
	var gotPrimary *CardAction
	reworkSeen := false
	for i := range c.Actions {
		a := c.Actions[i]
		switch a.Action {
		case primary:
			if a.CommandKind != kind || a.Label != label || !a.Dangerous {
				t.Fatalf("%s 卡 %s 主动作声明不符: %+v", c.Kind, c.ID, a)
			}
			cp := a
			gotPrimary = &cp
		case CardActionRework:
			if reworkSeen {
				t.Fatalf("%s 卡 %s 重复声明 rework: %+v", c.Kind, c.ID, c.Actions)
			}
			reworkSeen = true
			if a.CommandKind != CmdManualRework || a.Label != "人工打回" || !a.Dangerous {
				t.Fatalf("%s 卡 %s 的 rework 必须是 dangerous 的 manual.rework/「人工打回」: %+v", c.Kind, c.ID, a)
			}
			if a.Enabled && a.Reason != "" {
				t.Fatalf("%s 卡 %s enabled rework 不应带 Reason: %+v", c.Kind, c.ID, a)
			}
			if !a.Enabled && strings.TrimSpace(a.Reason) == "" {
				t.Fatalf("%s 卡 %s disabled rework 必须带真实 Reason: %+v", c.Kind, c.ID, a)
			}
		default:
			t.Fatalf("%s 卡 %s 声明了未知/未接线动作: %+v", c.Kind, c.ID, a)
		}
	}
	if gotPrimary == nil || !reworkSeen {
		t.Fatalf("%s 卡 %s 缺少主动作或 rework 动作: %+v", c.Kind, c.ID, c.Actions)
	}
	return *gotPrimary
}

// manualCardReworkAction 返回 manual 卡上的 rework 动作（由 manualCardPrimaryAction 已校验其声明/Reason 契约）。
func manualCardReworkAction(t *testing.T, c Card) CardAction {
	t.Helper()
	_ = manualCardPrimaryAction(t, c)
	for _, a := range c.Actions {
		if a.Action == CardActionRework {
			return a
		}
	}
	t.Fatalf("%s 卡 %s 缺少 rework 动作: %+v", c.Kind, c.ID, c.Actions)
	return CardAction{}
}

// TestCardsQuestionParsedFromOutboxAndPinnedToDigest 覆盖真实 Runner 写 outbox → 权威 handoff 收集 →
// RunState.Questions/Digest 绑定 → 问题卡 → 同 step 重放幂等 → 重开持久化；不调模型/不执行 Git 合并。
func TestCardsQuestionParsedFromOutboxAndPinnedToDigest(t *testing.T) {
	const (
		runID = "run-cards-q-valid"
		sid   = "sess-run-cards-q-valid"
	)
	raw := `{"questions":[{"id":"Q-1","text":"是否需要保留旧的导入格式？","options":["保留","不保留"],"blocking":true},{"id":"Q-2","text":"补充说明（可空）","options":[],"blocking":false}]}`
	root := t.TempDir()
	env := newAutoMergeEnv(t, "env-cards-q-valid", nil)
	runner := writingQuestionsRunner(func(StepSpec) string { return raw })
	e, st := newCardsEngine(t, root, runner)
	res := startCardsQuestionSession(t, e, env.repo, env.wtPath, sid, runID, "请先澄清需求")
	stepID := res.StepID
	waitCardStepDone(t, e, runID, stepID)

	p := e.Projection()
	run := p.Runs[runID]
	if run.NeedsHuman {
		t.Fatalf("有效 questions 不应把 run 归约为 needs-human: reason=%q", run.Reason)
	}
	if len(run.Questions) != 1 {
		t.Fatalf("应为该 run 记录唯一问题批次，实际 %d: %+v", len(run.Questions), run.Questions)
	}
	req := run.Questions[0]
	wantDigest := QuestionsDigest([]byte(raw))
	sum := sha256.Sum256([]byte(runID + "\x00" + stepID + "\x00" + wantDigest))
	wantID := "q-" + hex.EncodeToString(sum[:])[:16]
	if req.ID != wantID {
		t.Fatalf("RequestID 应满足稳定公式 q-+sha256(run\\0step\\0digest)[:16]: got=%s want=%s", req.ID, wantID)
	}
	if req.ID != questionRequestID(runID, stepID, wantDigest) {
		t.Fatalf("questionRequestID 与独立公式不一致: %s", req.ID)
	}
	if req.StepID != stepID || req.MemberID != "analyst.analyst" {
		t.Fatalf("QuestionRequest 必须绑定真实 step/member: %+v", req)
	}
	if req.Digest != wantDigest || req.Status != questionPending || !req.Blocking {
		t.Fatalf("QuestionRequest 摘要/状态/blocking 错误: %+v", req)
	}
	wantQuestions := []agent.Question{
		{ID: "Q-1", Text: "是否需要保留旧的导入格式？", Options: []string{"保留", "不保留"}, Blocking: true},
		{ID: "Q-2", Text: "补充说明（可空）", Options: []string{}, Blocking: false},
	}
	if !reflect.DeepEqual(req.Questions, wantQuestions) {
		t.Fatalf("问题题面/选项/blocking 应完整保留: got=%+v want=%+v", req.Questions, wantQuestions)
	}

	// 权威 handoff 的 ArtifactRecord 必须与 raw/Digest 一致，并由问题状态钉住同一摘要。
	arts := run.Steps[stepID].Artifacts
	var rec ArtifactRecord
	found := false
	for _, a := range arts {
		if filepath.Base(a.Name) == "questions.json" {
			rec, found = a, true
			break
		}
	}
	if !found {
		t.Fatalf("本步 Artifacts 中缺少 questions.json: %+v", arts)
	}
	if rec.SHA256 != wantDigest {
		t.Fatalf("ArtifactRecord.SHA256 应等于 QuestionsDigest(raw): rec=%s want=%s", rec.SHA256, wantDigest)
	}
	if rec.StepID != stepID {
		t.Fatalf("ArtifactRecord.StepID 应为当前步骤: %q != %q", rec.StepID, stepID)
	}
	rawHandoff, err := os.ReadFile(rec.Path)
	if err != nil {
		t.Fatalf("读取权威 handoff questions.json: %v", err)
	}
	if string(rawHandoff) != raw {
		t.Fatalf("权威 handoff 副本应逐字节等于 outbox 原文: got=%q", string(rawHandoff))
	}
	if !strings.Contains(filepath.ToSlash(rec.Path), "/handoff/members/analyst.analyst/") {
		t.Fatalf("questions 应从权威 handoff 成员副本读取，实际 Path=%s", rec.Path)
	}

	// 问题卡字段完整且 P4b claims 真实：题面/选项/blocking 保留；该 pending 请求由只读成员完成、
	// run 无在飞步骤 → CanAnswer=true、AnswerReason 为空，并声明唯一 enabled 的 questions.answer 动作。
	if len(p.Cards) != 1 {
		t.Fatalf("仅有问题批次时应恰好 1 张问题卡，实际 %v", cardIDs(p.Cards))
	}
	assertCardsClaimsP4b(t, p.Cards)
	qc := p.Cards[0]
	if qc.Kind != CardKindQuestion || qc.ID != "card-"+wantID {
		t.Fatalf("问题卡 ID 应为 card-<RequestID>: %+v", qc)
	}
	if qc.SessionID != sid || qc.RunID != runID || qc.StepID != stepID || qc.MemberID != "analyst.analyst" {
		t.Fatalf("问题卡绑定字段错误: %+v", qc)
	}
	if qc.Status != questionPending || !qc.Blocking {
		t.Fatalf("pending blocking 卡应标 pending/Blocking=true: %+v", qc)
	}
	if qc.Question == nil || qc.Question.RequestID != wantID || qc.Question.Digest != wantDigest {
		t.Fatalf("QuestionCardData 必须绑定 RequestID/Digest: %+v", qc.Question)
	}
	if !reflect.DeepEqual(qc.Question.Questions, wantQuestions) {
		t.Fatalf("卡内题面/选项/blocking 丢字段: %+v", qc.Question.Questions)
	}
	if qc.Question.Answered || !qc.Question.CanAnswer || len(qc.Question.Answers) != 0 {
		t.Fatalf("P4b pending 问题卡可回答：应 Answered=false、CanAnswer=true、无答案 map: %+v", qc.Question)
	}
	if qc.Question.AnswerReason != "" {
		t.Fatalf("可回答 pending 问题卡不应有 AnswerReason: %q", qc.Question.AnswerReason)
	}
	if len(qc.Actions) != 1 || qc.Actions[0].Action != CardActionAnswer || qc.Actions[0].CommandKind != CmdQuestionAnswer ||
		!qc.Actions[0].Enabled || qc.Actions[0].Dangerous || qc.Actions[0].Label != "提交回答" || qc.Actions[0].Reason != "" {
		t.Fatalf("可回答 pending 问题卡必须声明唯一 enabled 的 answer 动作: %+v", qc.Actions)
	}
	for _, kind := range []string{CardKindReview, CardKindApproval, CardKindMerge, CardKindAbandon} {
		if _, ok := cardByKind(p.Cards, kind); ok {
			t.Fatalf("无审阅/包/取消证据时不应合成 %s 卡: %v", kind, cardIDs(p.Cards))
		}
	}

	// 外部修改返回快照的嵌套字段不得污染 Engine 投影缓存。
	p.Cards[0].Question.Questions[0].Text = "被外部改写"
	p.Cards[0].Question.Questions[0].Options[0] = "被外部改写"
	p.Cards[0].Question.Questions = append(p.Cards[0].Question.Questions, agent.Question{ID: "injected"})
	fresh := e.Projection()
	qcFresh, _ := cardByKind(fresh.Cards, CardKindQuestion)
	if qcFresh.Question.Questions[0].Text != wantQuestions[0].Text || qcFresh.Question.Questions[0].Options[0] != wantQuestions[0].Options[0] || len(qcFresh.Question.Questions) != 2 {
		t.Fatalf("修改返回的 Question 嵌套切片污染了 Engine 缓存: %+v", qcFresh.Question.Questions)
	}
	if qcFresh.Question.Answers != nil {
		t.Fatalf("pending 问题不应有答案 map: %+v", qcFresh.Question.Answers)
	}

	// 同一 step 重放：停 loop 后直接再次解析同一份权威 Artifact，不重复追加请求或卡片（幂等）。
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine before replay: %v", err)
	}
	internalRun := e.runs[runID]
	internalStep := internalRun.Steps[stepID]
	for i := 0; i < 2; i++ {
		if err := e.applyQuestionsFromStep(internalRun, internalStep); err != nil {
			t.Fatalf("同 step 重放第 %d 次失败: %v", i+1, err)
		}
	}
	if len(internalRun.Questions) != 1 || internalRun.Questions[0].ID != wantID {
		t.Fatalf("同 step 重放不得重复追加 QuestionRequest: %+v", internalRun.Questions)
	}
	e.rebuildProjection()
	if got := e.Projection().Cards; len(got) != 1 || got[0].ID != qc.ID {
		t.Fatalf("同 step 重放不得产生新卡/重复卡: %v", cardIDs(got))
	}

	// 关闭 store 后重开：问题状态与 digest 随 engine-state 持久化，不自动调模型/回答。
	if err := st.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	calls := 0
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		calls++
		return StepResult{}, fmt.Errorf("重开后不得自动调用模型")
	}), MaxRounds: 3})
	if err != nil {
		t.Fatalf("NewEngine after reopen: %v", err)
	}
	defer e2.Close()
	p2 := e2.Projection()
	if len(p2.Runs[runID].Questions) != 1 || p2.Runs[runID].Questions[0].ID != wantID || p2.Runs[runID].Questions[0].Digest != wantDigest || p2.Runs[runID].Questions[0].Status != questionPending {
		t.Fatalf("重开后 Questions 未保持 pending/digest: %+v", p2.Runs[runID].Questions)
	}
	qc2, ok := cardByKind(p2.Cards, CardKindQuestion)
	if !ok || qc2.ID != qc.ID || qc2.Question == nil || qc2.Question.Digest != wantDigest || !qc2.Blocking || qc2.Status != questionPending {
		t.Fatalf("重开后问题卡未保持稳定 ID/题面/摘要: %+v", p2.Cards)
	}
	if calls != 0 {
		t.Fatalf("重开不得自动调用模型，实际 %d 次", calls)
	}
}

// newCardsEngine 用真实 store 打开独立 Engine；Cleanup 幂等关闭，重开测试也可提前手动 Close。
func newCardsEngine(t *testing.T, root string, runner Runner) (*Engine, *store.Store) {
	t.Helper()
	st, err := store.Open(root)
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

// TestCardsQuestionInvalidMarksNeedsHumanWithoutCard 覆盖结构无效的 questions.json：
// 不建问题卡、不假称待答；run needs-human + 真实原因 + system feed；真实步骤已走完 finishStep hook。
func TestCardsQuestionInvalidMarksNeedsHumanWithoutCard(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		reason string
	}{
		{
			name:   "duplicate-id",
			raw:    `{"questions":[{"id":"Q-1","text":"第一个问题","options":["A","B"],"blocking":true},{"id":"Q-1","text":"重复 ID","options":[],"blocking":false}]}`,
			reason: "问题 ID 重复",
		},
		{
			name:   "empty-text",
			raw:    `{"questions":[{"id":"Q-1","text":"   ","options":[],"blocking":true}]}`,
			reason: "缺少 text",
		},
		{
			name:   "empty-option",
			raw:    `{"questions":[{"id":"Q-1","text":"需要选择","options":["有效选项",""],"blocking":true}]}`,
			reason: "options 第 2 项为空",
		},
		{
			// I3：选项 trim 后为空同样无效（不能保存成永远匹配不上的“空白选项”）。
			name:   "whitespace-option",
			raw:    `{"questions":[{"id":"Q-1","text":"需要选择","options":["有效选项","  \t "],"blocking":true}]}`,
			reason: "options 第 2 项为空",
		},
		{
			name:   "empty-list",
			raw:    `{"questions":[]}`,
			reason: "问题列表为空",
		},
		{
			name:   "missing-id",
			raw:    `{"questions":[{"id":"","text":"缺少 id","options":[],"blocking":true}]}`,
			reason: "缺少 id",
		},
	}
	root := t.TempDir()
	env := newAutoMergeEnv(t, "env-cards-q-invalid", nil)
	raws := make(map[string]string, len(cases))
	runner := writingQuestionsRunner(func(spec StepSpec) string { return raws[spec.RunID] })
	e, _ := newCardsEngine(t, root, runner)
	for i, tc := range cases {
		runID := fmt.Sprintf("run-cards-q-bad-%d", i)
		sid := "sess-" + runID
		raws[runID] = tc.raw
		res := startCardsQuestionSession(t, e, env.repo, env.wtPath, sid, runID, "请提出需要澄清的问题")
		stepID := res.StepID
		waitCardStepDone(t, e, runID, stepID)

		p := e.Projection()
		run := p.Runs[runID]
		if !run.NeedsHuman || run.State != "needs-human" {
			t.Fatalf("%s: 无效 questions 必须置 NeedsHuman 且 run.state=needs-human: state=%s needsHuman=%v reason=%q", tc.name, run.State, run.NeedsHuman, run.Reason)
		}
		if !strings.HasPrefix(run.Reason, "questions.json 无效: ") || !strings.Contains(run.Reason, tc.reason) {
			t.Fatalf("%s: Reason 应包含真实无效原因 %q，实际 %q", tc.name, tc.reason, run.Reason)
		}
		if len(run.Questions) != 0 {
			t.Fatalf("%s: 无效 questions 不得写入 RunState.Questions: %+v", tc.name, run.Questions)
		}
		for _, c := range p.Cards {
			if c.RunID == runID {
				t.Fatalf("%s: 无效 questions 不得建卡（尤其不得假称待答）: %+v", tc.name, c)
			}
		}
		if _, ok := cardByKind(p.Cards, CardKindQuestion); ok {
			t.Fatalf("%s: 不应出现任何问题卡: %v", tc.name, cardIDs(p.Cards))
		}

		msgs, err := e.feed.Read(runID)
		if err != nil {
			t.Fatalf("%s: read feed: %v", tc.name, err)
		}
		var systemMsgs []Message
		for _, m := range msgs {
			if m.Author == AuthorSystem && m.Kind == KindSystem {
				systemMsgs = append(systemMsgs, m)
			}
		}
		if len(systemMsgs) != 1 {
			t.Fatalf("%s: 应恰好写 1 条 system feed，实际 %d: %v", tc.name, len(systemMsgs), feedMessageIDs(msgs))
		}
		sm := systemMsgs[0]
		if !strings.Contains(sm.Body, "questions.json 无效") || !strings.Contains(sm.Body, tc.reason) {
			t.Fatalf("%s: system feed 必须写出真实原因，实际 %q", tc.name, sm.Body)
		}
		if sm.Body != run.Reason {
			t.Fatalf("%s: system feed 应与 run.Reason 一致: feed=%q reason=%q", tc.name, sm.Body, run.Reason)
		}
		if !strings.HasPrefix(sm.ID, "feed-system-questions-invalid-"+stepID+"-") {
			t.Fatalf("%s: 无效 questions 的 system feed 应绑定当前 step 的确定性 ID，实际 %s", tc.name, sm.ID)
		}
	}
}

// cardsSubmitAllShards 用当前候选的真实 merge-base/规则摘要提交全部必需分片（每次重新构造 ShardMeta）。
func cardsSubmitAllShards(t *testing.T, env *autoMergeEnv, e *Engine, runID, pkgID, cand, cmdPrefix string, specs []ReviewShardSpec) CommandResult {
	t.Helper()
	meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	var last CommandResult
	for i, spec := range specs {
		last = autoSubmitShardRaw(t, e, runID, pkgID, spec.ShardID, "reviewer.main", cand, passReviewJSON(), meta, fmt.Sprintf("%s-%d", cmdPrefix, i+1))
	}
	return last
}

func shardStateCounts(shards []ShardProgress) map[string]int {
	counts := map[string]int{}
	for _, s := range shards {
		counts[s.State]++
	}
	return counts
}

func assertNoGateFakeCompleteText(t *testing.T, cards []Card) {
	t.Helper()
	for _, c := range cards {
		texts := []string{c.Title, c.Summary, c.Reason}
		if c.Review != nil {
			texts = append(texts, c.Review.Summary, c.Review.Verdict, c.Review.Gate.Reason)
		}
		for _, text := range texts {
			if strings.Contains(text, "0/") || strings.Contains(text, "已收齐") {
				t.Fatalf("Gate 未知时不得给出 0/N 或「已收齐」的假象: card=%s text=%q", c.ID, text)
			}
		}
	}
}

// TestCardsReviewProgressNeverClaimsCompleteWithoutGate 覆盖真实两分片 ReviewGate：
// 只收 1/2 时 Known=true、1/2、非 complete、无任何 enabled action；全 pass 后 complete 才 true；P4a action 恒空。
func TestCardsReviewProgressNeverClaimsCompleteWithoutGate(t *testing.T) {
	env := newAutoMergeEnv(t, "env-cards-review-progress", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})

	first := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "cards-progress-1")
	if !first.Accepted {
		t.Fatalf("1/2 缺片提交应被受理并如实停在 reviewing: %+v", first)
	}
	p := e.Projection()
	pkg := pkgFromProj(p, runID, "WP-1")
	if pkg.ReviewCandidateSHA != cand {
		t.Fatalf("gated review.submit 真实核验后必须钉住候选: got=%q want=%q", pkg.ReviewCandidateSHA, cand)
	}
	if pkg.ReviewPassed || pkg.ApprovedSHA != "" || pkg.Status != PkgReviewing {
		t.Fatalf("仅 1/2 分片不得 pass/approved: %+v", pkg)
	}
	review, ok := cardByKind(p.Cards, CardKindReview)
	if !ok || review.Review == nil {
		t.Fatalf("1/2 分片应有真实审阅进度卡: %v", cardIDs(p.Cards))
	}
	if review.ID != "card-review-"+runID+"-WP-1-"+cand || review.Review.ArtifactSHA != cand {
		t.Fatalf("review 卡应绑定当前已核验候选/新 ID: id=%s artifact=%s", review.ID, review.Review.ArtifactSHA)
	}
	gate := review.Review.Gate
	if !gate.Known {
		t.Fatalf("本进程真实闸门存在且候选匹配，Known 应为 true: %+v", gate)
	}
	if gate.Status != string(GateIncomplete) || gate.Complete || gate.Approved {
		t.Fatalf("1/2 分片必须 incomplete 且不得 complete/approved: %+v", gate)
	}
	if review.Review.Verdict != "incomplete" || review.Review.ReviewPassed || review.Status != "incomplete" {
		t.Fatalf("review 卡结论必须如实为 incomplete/未通过: %+v", review.Review)
	}
	if len(gate.Shards) != 2 {
		t.Fatalf("Known=true 时应暴露全部 2 个槽位进度: %+v", gate.Shards)
	}
	if counts := shardStateCounts(gate.Shards); counts["valid"] != 1 || counts["pending"] != 1 {
		t.Fatalf("1/2 进度应为 1 valid + 1 pending，实际 %v", counts)
	}
	for _, s := range gate.Shards {
		if s.Member != "reviewer.main" || len(s.RequiredAC) != 1 || s.RequiredAC[0] != "AC-1" {
			t.Fatalf("分片进度必须保真 Member/RequiredAC: %+v", s)
		}
	}
	if len(gate.MissingShards) != 1 || gate.MissingShards[0] != specs[1].ShardID || len(gate.FailedShards) != 0 || len(gate.HumanShards) != 0 {
		t.Fatalf("Missing/Failed/Human 必须来自真实 Decision: missing=%v failed=%v human=%v", gate.MissingShards, gate.FailedShards, gate.HumanShards)
	}
	if gate.Reason == "" || !strings.Contains(gate.Reason, "未收齐") {
		t.Fatalf("缺片原因应明确: %q", gate.Reason)
	}
	// 缺片 + work=manual + 已验证候选：approval 卡可人工复核放行（唯一 approve 动作），但绝无 merge 卡。
	approval, ok := cardByKind(p.Cards, CardKindApproval)
	if !ok || approval.Approval == nil {
		t.Fatalf("缺片 candidate 应展示只读 approval 卡: %v", cardIDs(p.Cards))
	}
	if approval.ID != "card-approval-"+runID+"-WP-1-"+cand || approval.Approval.CandidateSHA != cand {
		t.Fatalf("approval 卡必须绑定真实候选: %+v", approval.Approval)
	}
	if approval.Approval.GateComplete || approval.Approval.GatePass || !approval.Approval.EvidenceRequired || approval.Approval.BlockerBlocked {
		t.Fatalf("缺片时 approval 的 gate 布尔必须保守: %+v", approval.Approval)
	}
	if a := manualCardPrimaryAction(t, approval); a.Action != CardActionApprove || !a.Enabled {
		t.Fatalf("缺片/无 blocker 的 approval 卡应提供 enabled 的 approve 动作: %+v", approval.Actions)
	}
	if _, ok := cardByKind(p.Cards, CardKindMerge); ok {
		t.Fatalf("缺片/passed 前不得出现 merge 卡: %v", cardIDs(p.Cards))
	}
	assertCardsClaimsP4b(t, p.Cards)

	second := autoSubmitShardRaw(t, e, runID, "WP-1", specs[1].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "cards-progress-2")
	if !second.Accepted || second.Status != PkgPassed {
		t.Fatalf("2/2 全 pass 应停在 manual passed: %+v", second)
	}
	p = e.Projection()
	pkg = pkgFromProj(p, runID, "WP-1")
	if !pkg.ReviewPassed || pkg.Status != PkgPassed || pkg.ApprovedSHA != cand || pkg.ReviewCandidateSHA != cand || pkg.ReviewMember != "reviewer.main" ||
		pkg.PendingDigest == "" || pkg.PendingCandidateSHA != cand || pkg.PendingManualOnly {
		t.Fatalf("全 pass 后 durable 字段应如实: %+v", pkg)
	}
	review, ok = cardByKind(p.Cards, CardKindReview)
	if !ok || review.Review == nil {
		t.Fatalf("全 pass 后 review 卡仍应存在: %v", cardIDs(p.Cards))
	}
	if review.ID != "card-review-"+runID+"-WP-1-"+cand {
		t.Fatalf("同一候选 pass 前后 review 卡 ID 应稳定（不随 HEAD/UI 文本改绑）: %s", review.ID)
	}
	gate = review.Review.Gate
	if !gate.Known || !gate.Complete || !gate.Approved || gate.Status != string(GateApproved) {
		t.Fatalf("全 pass 后只有真实收齐闸门才可 complete/approved: %+v", gate)
	}
	if counts := shardStateCounts(gate.Shards); counts["valid"] != 2 || len(gate.Shards) != 2 {
		t.Fatalf("全 pass 后应为 2/2 valid，实际 %v (%+v)", counts, gate.Shards)
	}
	if len(gate.MissingShards) != 0 || len(gate.FailedShards) != 0 || len(gate.HumanShards) != 0 {
		t.Fatalf("全 pass 后不得仍有缺失/失败/人工分片: %+v", gate)
	}
	if review.Review.Verdict != "pass" || !review.Review.ReviewPassed || review.Status != "pass" {
		t.Fatalf("全 pass 后 review 卡结论应为 pass: %+v", review.Review)
	}
	if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
		t.Fatalf("完整通过后 approval 与 merge 必须互斥，不应再发 approval: %v", cardIDs(p.Cards))
	}
	merge, ok := cardByKind(p.Cards, CardKindMerge)
	if !ok || merge.Merge == nil {
		t.Fatalf("work=manual 全 pass 后应发只读 merge 卡: %v", cardIDs(p.Cards))
	}
	if merge.ID != "card-merge-"+runID+"-WP-1-"+cand || merge.Merge.CandidateSHA != cand {
		t.Fatalf("merge 卡应绑定已批准候选: %+v", merge.Merge)
	}
	if !merge.Merge.Pending || merge.Merge.ExpectedDigest != pkg.PendingDigest || merge.Merge.ExpectedDigest == "" ||
		merge.Merge.Published || merge.Merge.ManualOnly ||
		merge.Merge.WorkMode != MergeModeManual || merge.Merge.MergeCommit != "" {
		t.Fatalf("P4c 全 pass 后 merge 卡必须如实为已登记 pending/未发布: %+v", merge.Merge)
	}
	if a := manualCardPrimaryAction(t, merge); a.Action != CardActionMerge || a.CommandKind != CmdPackageMerge || !a.Enabled {
		t.Fatalf("已登记 pending 的 merge 卡应提供 enabled 的 merge 动作: %+v", merge.Actions)
	}
	if merge.Status != PkgPassed {
		t.Fatalf("merge 卡状态应来自真实 pkg.Status=passed: %q", merge.Status)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// 深拷贝隔离：外部改写 Review.Gate.Shards/RequiredAC 与 Merge 字段不得污染 Engine 投影。
	review.Review.Gate.Shards[0].RequiredAC[0] = "EXTERNAL-MUTATION"
	review.Review.Gate.Shards[0].Diagnostic = "EXTERNAL-MUTATION"
	merge.Merge.CandidateSHA = "EXTERNAL-MUTATION"
	fresh := e.Projection()
	reviewFresh, _ := cardByKind(fresh.Cards, CardKindReview)
	mergeFresh, _ := cardByKind(fresh.Cards, CardKindMerge)
	if reviewFresh.Review.Gate.Shards[0].RequiredAC[0] != "AC-1" || reviewFresh.Review.Gate.Shards[0].Diagnostic != "" ||
		mergeFresh.Merge.CandidateSHA != cand {
		t.Fatalf("修改返回的 Review/Merge 嵌套字段污染了 Engine 投影缓存: review=%+v merge=%+v", reviewFresh.Review.Gate.Shards[0], mergeFresh.Merge)
	}
}

// TestCardsGateProgressUnknownAfterRestart 覆盖真实重启：durable pass 仍如实展示，但分片进度必须 Known=false、
// Shards 为空、Reason 明确，不出现 0/N 或「已收齐」；不自动调模型，不自动重建 gate。
func TestCardsGateProgressUnknownAfterRestart(t *testing.T) {
	env := newAutoMergeEnv(t, "env-cards-review-restart", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	res := cardsSubmitAllShards(t, env, e, runID, "WP-1", cand, "cards-restart", specs)
	if res.Status != PkgPassed {
		t.Fatalf("重启前置: manual 全 pass 应停在 passed: %+v", res)
	}
	before := e.Projection()
	beforeReview, ok := cardByKind(before.Cards, CardKindReview)
	if !ok || !beforeReview.Review.Gate.Known || !beforeReview.Review.Gate.Complete {
		t.Fatalf("重启前应有 Known/complete 的真实闸门进度: %+v", beforeReview.Review)
	}
	if _, ok := cardByKind(before.Cards, CardKindMerge); !ok {
		t.Fatalf("重启前 manual passed 应有 merge 只读卡: %v", cardIDs(before.Cards))
	}
	root := e.Store().Root()

	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := e.Store().Close(); err != nil {
		t.Fatalf("Close original store: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	calls := 0
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		calls++
		return StepResult{}, fmt.Errorf("重启后不得自动调用模型")
	}), MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("NewEngine after restart: %v", err)
	}
	defer e2.Close()

	p := e2.Projection()
	pkg := pkgFromProj(p, runID, "WP-1")
	if !pkg.ReviewPassed || pkg.ApprovedSHA != cand || pkg.ReviewCandidateSHA != cand || pkg.Status != PkgPassed {
		t.Fatalf("durable pass/候选字段应随重启保留: %+v", pkg)
	}
	review, ok := cardByKind(p.Cards, CardKindReview)
	if !ok || review.Review == nil {
		t.Fatalf("重启后 review 卡应保留 durable 结论: %v", cardIDs(p.Cards))
	}
	if review.ID != beforeReview.ID || review.Review.ArtifactSHA != cand || review.Review.ReviewMember != "reviewer.main" {
		t.Fatalf("重启后 review 卡必须保持同候选 ID 与 durable 字段: %s artifact=%s", review.ID, review.Review.ArtifactSHA)
	}
	if !review.Review.ReviewPassed || review.Review.Verdict != "pass" || review.Status != "pass" {
		t.Fatalf("重启后 durable pass 仍应如实显示: %+v", review.Review)
	}
	gate := review.Review.Gate
	if gate.Known {
		t.Fatalf("重启后内存闸门已丢，Known 必须为 false: %+v", gate)
	}
	if gate.Status != "unknown" || gate.Complete || gate.Approved {
		t.Fatalf("重启后不得假称 approved/complete: %+v", gate)
	}
	if len(gate.Shards) != 0 {
		t.Fatalf("Known=false 时 Shards 必须为空（不得显示 0/N）: %+v", gate.Shards)
	}
	if len(gate.MissingShards) != 0 || len(gate.FailedShards) != 0 || len(gate.HumanShards) != 0 {
		t.Fatalf("Known=false 时不得保留旧缺失/失败计数: %+v", gate)
	}
	if gate.Reason == "" || !strings.Contains(gate.Reason, "未知") || !strings.Contains(gate.Reason, "重启") {
		t.Fatalf("Gate 未知原因必须明确说明重启/本进程无裁定: %q", gate.Reason)
	}
	if review.Reason != gate.Reason {
		t.Fatalf("review 卡顶级 Reason 应同步说明分片进度未知: %q != %q", review.Reason, gate.Reason)
	}
	if !strings.HasPrefix(review.Review.Summary, "上次裁定（分片进度已丢失）：") || review.Summary != review.Review.Summary {
		t.Fatalf("Known=false 时 Summary 必须标明是上次裁定/分片进度已丢失，不能把旧文案当当前: %q", review.Review.Summary)
	}
	if len(review.Review.Issues) != 0 {
		t.Fatalf("durable pass 重启后不应凭空显示 issues: %+v", review.Review.Issues)
	}
	assertNoGateFakeCompleteText(t, p.Cards)
	merge, ok := cardByKind(p.Cards, CardKindMerge)
	if !ok || merge.Merge == nil || !merge.Merge.Pending || merge.Merge.ExpectedDigest == "" || merge.Merge.ExpectedDigest != pkg.PendingDigest {
		t.Fatalf("重启后 merge 卡应凭 durable pending 摘要可合并（不依赖 gate 内存）: %+v", merge)
	}
	if a := manualCardPrimaryAction(t, merge); a.Action != CardActionMerge || !a.Enabled {
		t.Fatalf("重启后已登记 pending 的 merge 卡应 enabled（Gate.Known=false 不阻止凭 pending 合并）: %+v", merge.Actions)
	}
	if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
		t.Fatalf("passed 包不得同时发 approval: %v", cardIDs(p.Cards))
	}
	assertCardsClaimsP4b(t, p.Cards)
	time.Sleep(120 * time.Millisecond)
	if calls != 0 {
		t.Fatalf("重启后不得自动调用模型，实际 %d 次", calls)
	}
}

// TestCardsPinnedToCandidateAndDoesNotRetarget 覆盖新候选/新批准产生新卡 ID、旧卡不改绑、旧 pass 不挂新 HEAD；
// 以及 work=auto 即使全 pass 自动发布也绝不产生人工 approval/merge 卡。
func TestCardsPinnedToCandidateAndDoesNotRetarget(t *testing.T) {
	t.Run("manual 新候选产生新卡且旧卡不改绑", func(t *testing.T) {
		env := newAutoMergeEnv(t, "env-cards-pin-manual", nil)
		e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		c1 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		res := cardsSubmitAllShards(t, env, e, runID, "WP-1", c1, "cards-pin-c1", specs)
		if res.Status != PkgPassed {
			t.Fatalf("c1 全 pass 应停在 manual passed: %+v", res)
		}
		p := e.Projection()
		review1, ok := cardByKind(p.Cards, CardKindReview)
		if !ok || review1.ID != "card-review-"+runID+"-WP-1-"+c1 || review1.Review.ArtifactSHA != c1 {
			t.Fatalf("c1 review 卡应绑定 c1: %+v", review1.Review)
		}
		merge1, ok := cardByKind(p.Cards, CardKindMerge)
		if !ok || merge1.ID != "card-merge-"+runID+"-WP-1-"+c1 || merge1.Merge.CandidateSHA != c1 {
			t.Fatalf("c1 merge 卡应绑定 c1: %+v", merge1.Merge)
		}

		// 写者在同一 worktree 提交第二个候选 c2（未重新审阅/批准）。
		autoWrite(t, env.wtPath, "src/a.txt", "package WP-1 candidate 2\n")
		autoGitOK(t, env.wtPath, "add", "src/a.txt")
		autoGitOK(t, env.wtPath, "commit", "-m", "candidate 2")
		c2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		if c2 == c1 {
			t.Fatal("前置：c2 必须是新候选提交")
		}
		meta2 := autoTestMeta(t, env, e, runID, "reviewer.main", c2, []string{"AC-1"}, []string{"src/a.txt"})
		first2 := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", c2, passReviewJSON(), meta2, "cards-pin-c2-1")
		if !first2.Accepted {
			t.Fatalf("c2 首个分片提交应受理并停在 reviewing: %+v", first2)
		}
		p = e.Projection()
		pkg := pkgFromProj(p, runID, "WP-1")
		if pkg.ReviewCandidateSHA != c2 || pkg.ApprovedSHA != "" || pkg.ReviewPassed || pkg.Status != PkgReviewing {
			t.Fatalf("新候选 c2 到达后必须解除旧 c1 批准/pass 绑定: %+v", pkg)
		}
		if _, ok := cardByID(p.Cards, review1.ID); ok {
			t.Fatalf("c2 已钉住后旧 c1 review 卡 ID 不得保留/改绑: %s", review1.ID)
		}
		if _, ok := cardByID(p.Cards, merge1.ID); ok {
			t.Fatalf("c2 未通过时旧 c1 merge 卡不得保留: %s", merge1.ID)
		}
		if _, ok := cardByKind(p.Cards, CardKindMerge); ok {
			t.Fatalf("c2 未通过时不得出现 merge 卡: %v", cardIDs(p.Cards))
		}
		review2, ok := cardByKind(p.Cards, CardKindReview)
		if !ok || review2.ID != "card-review-"+runID+"-WP-1-"+c2 || review2.Review.ArtifactSHA != c2 {
			t.Fatalf("新 review 卡应以新 ID 绑定 c2，不得沿用 c1: %+v", review2.Review)
		}
		if !review2.Review.Gate.Known || review2.Review.Gate.Complete || review2.Review.ReviewPassed || review2.Review.Verdict != "incomplete" {
			t.Fatalf("c2 仅 1/2 分片不得假称 pass/complete: %+v", review2.Review)
		}
		for _, c := range p.Cards {
			if c.PackageID != "WP-1" {
				continue
			}
			switch c.Kind {
			case CardKindReview:
				if c.Review.ArtifactSHA == c1 || c.ID == review1.ID {
					t.Fatalf("旧 c1 的 pass/审阅证据被错误挂到新 HEAD/旧卡: %+v", c)
				}
			case CardKindMerge:
				if c.Merge.CandidateSHA == c1 {
					t.Fatalf("旧 c1 merge 卡被错误保留: %+v", c)
				}
			}
		}
		approval, ok := cardByKind(p.Cards, CardKindApproval)
		if !ok || approval.Approval.CandidateSHA != c2 || approval.Approval.GateComplete {
			t.Fatalf("c2 缺片阶段应只读展示新候选 approval: %+v", approval.Approval)
		}
		assertCardsClaimsP4b(t, p.Cards)

		// 补齐 c2 的第二个分片：新 pass 只绑定 c2；旧 c1 ID 仍不再出现。
		second2 := autoSubmitShardRaw(t, e, runID, "WP-1", specs[1].ShardID, "reviewer.main", c2, passReviewJSON(), meta2, "cards-pin-c2-2")
		if !second2.Accepted || second2.Status != PkgPassed {
			t.Fatalf("c2 全 pass 应停在 manual passed: %+v", second2)
		}
		p = e.Projection()
		pkg = pkgFromProj(p, runID, "WP-1")
		if pkg.ApprovedSHA != c2 || pkg.ReviewCandidateSHA != c2 || !pkg.ReviewPassed || pkg.Status != PkgPassed {
			t.Fatalf("c2 pass 后 ApprovedSHA/ReviewCandidateSHA 必须钉住 c2: %+v", pkg)
		}
		review2b, ok := cardByKind(p.Cards, CardKindReview)
		if !ok || review2b.ID != review2.ID || review2b.Review.ArtifactSHA != c2 || !review2b.Review.Gate.Complete || !review2b.Review.ReviewPassed {
			t.Fatalf("c2 pass 后 review 卡应保持 c2 ID 并 complete: %+v", review2b.Review)
		}
		merge2, ok := cardByKind(p.Cards, CardKindMerge)
		if !ok || merge2.ID != "card-merge-"+runID+"-WP-1-"+c2 || merge2.Merge.CandidateSHA != c2 {
			t.Fatalf("c2 pass 后 merge 卡必须绑定 c2 新 ID: %+v", merge2.Merge)
		}
		if merge2.ID == merge1.ID || merge2.ID == "card-merge-"+runID+"-WP-1-"+c1 {
			t.Fatalf("新候选的 merge 卡 ID 不得复用旧 c1 ID: %s", merge2.ID)
		}
		for _, oldID := range []string{review1.ID, merge1.ID} {
			if _, ok := cardByID(p.Cards, oldID); ok {
				t.Fatalf("c2 pass 后旧 c1 卡 ID 仍出现: %s (cards=%v)", oldID, cardIDs(p.Cards))
			}
		}
		if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
			t.Fatalf("c2 完整通过后 approval 应与 merge 互斥: %v", cardIDs(p.Cards))
		}
		assertCardsClaimsP4b(t, p.Cards)
	})

	t.Run("work=auto 全 pass 自动发布也不发人工 merge/approval", func(t *testing.T) {
		env := newAutoMergeEnv(t, "env-cards-pin-auto", nil)
		e, _ := startAutoMergeEngine(t, env, "auto", "work=auto,main=manual", "", autoNormalRunner())
		runID := env.runID
		specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
		autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
			agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
		autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
		cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
		meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
		first := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "cards-auto-1")
		if !first.Accepted {
			t.Fatalf("auto 1/2 分片应受理: %+v", first)
		}
		p := e.Projection()
		if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
			t.Fatalf("work=auto 缺片时也不得发人工 approval: %v", cardIDs(p.Cards))
		}
		if _, ok := cardByKind(p.Cards, CardKindMerge); ok {
			t.Fatalf("work=auto 不得发人工 merge 卡: %v", cardIDs(p.Cards))
		}
		review, ok := cardByKind(p.Cards, CardKindReview)
		if !ok || review.Review == nil || !review.Review.Gate.Known || review.Review.Gate.Complete {
			t.Fatalf("work=auto 仍应有真实审阅进度（未收齐）: %+v", review.Review)
		}
		second := autoSubmitShardRaw(t, e, runID, "WP-1", specs[1].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "cards-auto-2")
		if !second.Accepted || second.Status != PkgPublished {
			t.Fatalf("work=auto 2/2 全 pass 应真实自动发布: %+v", second)
		}
		pkg := autoWaitPkgStatus(t, e, runID, "WP-1", PkgPublished)
		if !pkg.ReviewPassed || pkg.ApprovedSHA != cand {
			t.Fatalf("auto 发布后 durable pass 字段错误: %+v", pkg)
		}
		p = e.Projection()
		if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
			t.Fatalf("work=auto published 后仍不得发人工 approval: %v", cardIDs(p.Cards))
		}
		if _, ok := cardByKind(p.Cards, CardKindMerge); ok {
			t.Fatalf("work=auto published 后仍不得发人工 merge 卡: %v", cardIDs(p.Cards))
		}
		review, ok = cardByKind(p.Cards, CardKindReview)
		if !ok || review.Review == nil || !review.Review.Gate.Complete || !review.Review.Gate.Approved || review.Review.Verdict != "pass" {
			t.Fatalf("work=auto 全 pass 的 review 卡应如实 complete/pass: %+v", review.Review)
		}
		assertCardsClaimsP4b(t, p.Cards)
	})
}

// TestCardsAbandonReflectsUnprovenStop 覆盖 cancelling → 未证实停止的 cancelled → 显式放弃 abandoned 的真实路径，
// 以及重启重开后 Abandoned/Warning 保留；StopProven=false 绝不显示为安全停止；正常 running 不发 abandon 卡。
func TestCardsAbandonReflectsUnprovenStop(t *testing.T) {
	env := newAutoMergeEnv(t, "env-cards-abandon", nil)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRunner := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseRunner()
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		<-release
		return StepResult{Err: ctx.Err(), WriteState: WriteUnknown}, nil
	})
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	runID := env.runID
	const stepID = "cards-abandon-s1"
	submit, err := e.Submit(Command{
		ID: "cards-abandon-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: stepID, MemberID: "coder.c1",
			Cwd: env.wtPath, Worktree: env.wtPath, Owns: []string{"src/a.txt"},
			Prompt: "写一个等待取消的任务",
		}),
	})
	if err != nil || !submit.Accepted {
		t.Fatalf("提交可取消步骤失败: res=%+v err=%v", submit, err)
	}
	waitCond(t, 30*time.Second, "runner started", func() bool {
		select {
		case <-started:
			return true
		default:
			return false
		}
	})
	waitCond(t, 30*time.Second, "step running", func() bool {
		return stepByID(e.Projection(), runID, stepID).Status == StepRunning
	})
	abandonID := "card-abandon-" + runID + "-" + stepID
	// 正常 running（持写域预留但未请求取消/未未证实停止）不得被当作等待停止。
	if p := e.Projection(); len(p.Cards) != 0 {
		t.Fatalf("正常 running 阶段不应有 abandon 或任何合成卡: %v", cardIDs(p.Cards))
	}
	cancelRes, err := e.Submit(Command{
		ID: "cards-abandon-cancel", RunID: runID, Kind: CmdCancelStep,
		Payload: mustJSON(CancelPayload{RunID: runID, StepID: stepID}),
	})
	if err != nil || !cancelRes.Accepted {
		t.Fatalf("step.cancel 失败: res=%+v err=%v", cancelRes, err)
	}
	waitCond(t, 30*time.Second, "step cancelling", func() bool {
		return stepByID(e.Projection(), runID, stepID).Status == StepCancelling
	})
	p := e.Projection()
	c, ok := cardByID(p.Cards, abandonID)
	if !ok || c.Abandon == nil {
		t.Fatalf("cancelling 且未证实停止应发 abandon 卡: %v", cardIDs(p.Cards))
	}
	if c.Kind != CardKindAbandon || c.Status != StepCancelling || c.Abandon.StepStatus != StepCancelling ||
		c.Abandon.StepID != stepID || c.Abandon.MemberID != "coder.c1" || c.StepID != stepID || c.MemberID != "coder.c1" {
		t.Fatalf("cancelling abandon 卡字段错误: %+v", c)
	}
	if c.Abandon.StopProven || c.Abandon.Abandoned {
		t.Fatalf("尚无 StopFacts 时 StopProven/Abandoned 必须为 false: %+v", c.Abandon)
	}
	if c.Abandon.Warning == "" || !strings.Contains(c.Abandon.Warning, "未证实") || !strings.Contains(c.Abandon.Warning, "写域") || !strings.Contains(c.Abandon.Warning, "阻断") {
		t.Fatalf("未证实停止 Warning 必须说明停止未证实/写域阻断: %q", c.Abandon.Warning)
	}
	if c.Abandon.ScopeIntentID == "" || !strings.Contains(c.Abandon.ScopeIntentID, stepID) {
		t.Fatalf("abandon 卡必须绑定真实 ScopeIntentID: %q", c.Abandon.ScopeIntentID)
	}
	if len(c.Abandon.UnknownScopes) != 0 || c.Blocking {
		t.Fatalf("无 UnknownScopes 时不应伪造未知项/blocking: %+v", c.Abandon)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// 放行 Runner：取消返回但无任何停止事实 → cancelled 仍未证实停止，abandon 卡仍在且 StopProven=false。
	releaseRunner()
	waitCond(t, 30*time.Second, "step cancelled unproven", func() bool {
		return stepByID(e.Projection(), runID, stepID).Status == StepCancelled
	})
	p = e.Projection()
	stepProj := p.Runs[runID].Steps[stepID]
	if stepProj.StopFacts != nil {
		t.Fatalf("前置：本场景 Runner 未回报 StopFacts，不应凭空出现停止事实: %+v", stepProj.StopFacts)
	}
	c, ok = cardByID(p.Cards, abandonID)
	if !ok || c.Abandon == nil {
		t.Fatalf("未证实停止的 cancelled 步骤必须继续发 abandon 卡: %v", cardIDs(p.Cards))
	}
	if c.Status != StepCancelled || c.Abandon.StepStatus != StepCancelled || c.Abandon.StopProven || c.Abandon.Abandoned || c.Abandon.Warning == "" {
		t.Fatalf("cancelled 未证实停止卡不得显示已安全停止: %+v", c.Abandon)
	}

	// 显式放弃等待：走真实 stop.abandon；既有命令对已 cancelled 步骤不改状态、只追加 Abandonment；
	// 卡片必须如实区分 StepStatus=cancelled 与 Abandoned=true，保留 Warning/tombstone 阻断，卡 ID 不改绑。
	const abandonReason = "外部任务已人工接管，不再等待"
	abRes, err := e.Submit(Command{
		ID: "cards-abandon-confirm", RunID: runID, Kind: CmdAbandonStop,
		Payload: mustJSON(ConfirmAbandon{Confirmed: true, Reason: abandonReason, Actor: "local-user", StepID: stepID}),
	})
	if err != nil || !abRes.Accepted {
		t.Fatalf("stop.abandon 失败: res=%+v err=%v", abRes, err)
	}
	waitCond(t, 30*time.Second, "abandon decision reflected by abandon card", func() bool {
		cp := e.Projection()
		cc, ok := cardByID(cp.Cards, abandonID)
		return ok && cc.Abandon != nil && cc.Abandon.Abandoned && cc.Abandon.Warning != ""
	})
	p = e.Projection()
	c, ok = cardByID(p.Cards, abandonID)
	if !ok || c.Abandon == nil {
		t.Fatalf("显式放弃后 abandon 卡应在同一 ID 下展示: %v", cardIDs(p.Cards))
	}
	if c.Status != StepCancelled || c.Abandon.StepStatus != StepCancelled || !c.Abandon.Abandoned || c.Abandon.StopProven {
		t.Fatalf("放弃等待应保留真实 StepStatus=cancelled、置 Abandoned=true，且绝不假称 StopProven: %+v", c.Abandon)
	}
	for _, want := range []string{"用户放弃等待", abandonReason, "local-user", "原写域", "停止未证实"} {
		if !strings.Contains(c.Abandon.Warning, want) {
			t.Fatalf("Abandoned 卡 Warning 必须保留真实原因/操作者/阻断说明，缺少 %q: %q", want, c.Abandon.Warning)
		}
	}
	if c.Reason != c.Abandon.Warning {
		t.Fatalf("顶级 Reason 应保留同一 Warning: %q != %q", c.Reason, c.Abandon.Warning)
	}
	if c.Abandon.ScopeIntentID == "" || len(c.Abandon.UnknownScopes) != 0 {
		t.Fatalf("放弃后仍必须带真实 ScopeIntentID 且不伪造 UnknownScopes: %+v", c.Abandon)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// 重开真实 store/Engine：Abandoned/Warning 由持久化状态恢复，不依赖内存闸门，也不自动调模型。
	root := e.Store().Root()
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := e.Store().Close(); err != nil {
		t.Fatalf("Close original store: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	calls := 0
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		calls++
		return StepResult{}, fmt.Errorf("重开后不得自动调模型")
	}), MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("NewEngine after abandon reopen: %v", err)
	}
	defer e2.Close()
	p2 := e2.Projection()
	c2, ok := cardByID(p2.Cards, abandonID)
	if !ok || c2.Abandon == nil {
		t.Fatalf("重开后应保留 abandon 卡（Abandoned/Warning 持久）: %v", cardIDs(p2.Cards))
	}
	if !c2.Abandon.Abandoned || c2.Abandon.StopProven || c2.Abandon.StepStatus != StepCancelled || c2.Status != StepCancelled {
		t.Fatalf("重开后应保留 Abandoned 与真实 StepStatus=cancelled，且不可显示已安全停止: %+v", c2.Abandon)
	}
	for _, want := range []string{"用户放弃等待", abandonReason, "local-user", "原写域", "停止未证实"} {
		if !strings.Contains(c2.Abandon.Warning, want) {
			t.Fatalf("重开后 Warning 丢失 %q: %q", want, c2.Abandon.Warning)
		}
	}
	if c2.Reason != c2.Abandon.Warning {
		t.Fatalf("重开后顶级 Reason 应保留 Warning: %q != %q", c2.Reason, c2.Abandon.Warning)
	}
	assertCardsClaimsP4b(t, p2.Cards)
	if calls != 0 {
		t.Fatalf("重开后不得自动调用模型，实际 %d 次", calls)
	}

	// 重启中转 interrupted（无 StopFacts）也必须发卡：StepStatus=interrupted、StopProven=false、Warning 明确。
	t.Run("interrupted without stop facts stays unproven", func(t *testing.T) {
		root := t.TempDir()
		st, err := store.Open(root)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		runID := "run-cards-abandon-interrupted"
		if err := st.CreateRun(runID, store.Meta{RunID: runID, State: "running"}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		writePersistedRunForRecovery(t, st, RunState{
			ID: runID, SessionID: "sess-cards-abandon-int", State: "running",
			Steps: map[string]*Step{
				"int-s1": {StepSpec: StepSpec{ID: "int-s1", RunID: runID, MemberID: "coder.c1", RoleID: "coder", Kind: StepKindInitial}, Status: StepRunning, StartedAt: nowUTC()},
			},
			StepOrder: []string{"int-s1"},
		})
		if err := st.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		st2, err := store.Open(root)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		defer st2.Close()
		calls := 0
		e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
			calls++
			return StepResult{}, fmt.Errorf("中断步骤不得自动重跑")
		})})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		defer e2.Close()
		p := e2.Projection()
		step := p.Runs[runID].Steps["int-s1"]
		if step == nil || step.Status != StepInterrupted {
			t.Fatalf("重启后 running 应归约为 interrupted: %+v", step)
		}
		c, ok := cardByID(p.Cards, "card-abandon-"+runID+"-int-s1")
		if !ok || c.Abandon == nil {
			t.Fatalf("interrupted 未证实停止应发 abandon 卡: %v", cardIDs(p.Cards))
		}
		if c.Status != StepInterrupted || c.Abandon.StepStatus != StepInterrupted || c.Abandon.StopProven || c.Abandon.Abandoned {
			t.Fatalf("interrupted 不得显示 StopProven/Abandoned: %+v", c.Abandon)
		}
		if c.Abandon.Warning == "" || !strings.Contains(c.Abandon.Warning, "未证实") || !strings.Contains(c.Abandon.Warning, "写域") {
			t.Fatalf("interrupted 的 Warning 必须说明停止未证实/写域阻断: %q", c.Abandon.Warning)
		}
		if c.Abandon.MemberID != "coder.c1" || c.Abandon.StepID != "int-s1" || c.Abandon.ScopeIntentID == "" {
			t.Fatalf("interrupted abandon 卡字段缺失: %+v", c.Abandon)
		}
		assertCardsClaimsP4b(t, p.Cards)
		if calls != 0 {
			t.Fatalf("重开不得调用 Runner，实际 %d 次", calls)
		}
	})
}

// TestCardsNoSyntheticCardsWithoutEvidence 验证无问题/审阅/包/取消证据时 Projection.Cards 为空，不合成占位卡。
func TestCardsNoSyntheticCardsWithoutEvidence(t *testing.T) {
	workDir := t.TempDir()
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		return StepResult{SessionID: spec.BackendSessionID, Final: "只读回复，没有 questions.json。", ExitCode: 0, Delivered: true, WriteState: WriteNone}, nil
	}
	e, _ := newCardsEngine(t, t.TempDir(), runner)
	const runID = "run-cards-no-evidence"
	res := startCardsQuestionSession(t, e, workDir, workDir, "sess-"+runID, runID, "只聊需求，不提问题")
	waitCardStepDone(t, e, runID, res.StepID)
	p := e.Projection()
	if len(p.Cards) != 0 {
		t.Fatalf("无问题/审阅/包/等待停止证据时不得合成卡片: %v", cardIDs(p.Cards))
	}
	if len(p.Runs[runID].Questions) != 0 || p.Runs[runID].NeedsHuman {
		t.Fatalf("没有 questions.json 时不得产生 QuestionRequest/needs-human: %+v", p.Runs[runID])
	}
}

// TestCardsProjectionCloneDeepCopiesCards 直接覆盖 cloneProjection 对卡片全部嵌套指针/切片/map 的深拷贝隔离。
func TestCardsProjectionCloneDeepCopiesCards(t *testing.T) {
	orig := Projection{
		Facts: map[string]string{"k": "v"},
		Runs: map[string]RunState{"r": {
			ID: "r",
			Questions: []QuestionRequest{{
				ID: "q-x", Questions: []agent.Question{{ID: "Q-1", Text: "t", Options: []string{"A", "B"}, Blocking: true}},
				Answers: map[string]string{"Q-1": "A"},
			}},
		}},
		Cards: []Card{{
			ID: "card-q-x", Kind: CardKindQuestion, Actions: []CardAction{{Action: "answer", Label: "回答", Enabled: true, Dangerous: true}},
			Question: &QuestionCardData{
				RequestID: "q-x",
				Questions: []agent.Question{{ID: "Q-1", Text: "t", Options: []string{"A", "B"}, Blocking: true}},
				Answers:   map[string]string{"Q-1": "A"},
			},
			Review: &ReviewCardData{
				PackageID:     "WP-1",
				ReviewMembers: []string{"reviewer.r1", "reviewer.r2"},
				Issues:        []agent.Issue{{ID: "I-1", Title: "问题", Severity: "blocker"}},
				Gate: GateProgress{
					Known: true, MissingShards: []string{"sh-2"}, FailedShards: []string{"sh-3"}, HumanShards: []string{"sh-4"},
					Shards: []ShardProgress{{ShardID: "sh-1", RequiredAC: []string{"AC-1", "AC-2"}, State: string(ShardSlotValid)}},
				},
			},
			Approval: &ApprovalCardData{PackageID: "WP-1", CandidateSHA: "cand"},
			Merge:    &MergeCardData{PackageID: "WP-1", CandidateSHA: "cand"},
			Abandon:  &AbandonCardData{StepID: "s1", UnknownScopes: []string{"unknown-1"}},
		}},
	}
	c := cloneProjection(orig)
	// 逐层改写副本，随后用 fresh clone 验证原投影完全未被污染。
	c.Cards[0].Question.Questions[0].Text = "MUTATED"
	c.Cards[0].Question.Questions[0].Options[0] = "MUTATED"
	c.Cards[0].Question.Answers["Q-1"] = "MUTATED"
	c.Cards[0].Review.Issues[0].Title = "MUTATED"
	c.Cards[0].Review.ReviewMembers[0] = "MUTATED"
	c.Cards[0].Review.Gate.Shards[0].RequiredAC[0] = "MUTATED"
	c.Cards[0].Review.Gate.MissingShards[0] = "MUTATED"
	c.Cards[0].Review.Gate.FailedShards = append(c.Cards[0].Review.Gate.FailedShards, "MUTATED")
	c.Cards[0].Review.Gate.HumanShards[0] = "MUTATED"
	c.Cards[0].Actions[0].Action = "MUTATED"
	c.Cards[0].Actions = append(c.Cards[0].Actions, CardAction{Action: "INJECTED"})
	c.Cards[0].Approval.CandidateSHA = "MUTATED"
	c.Cards[0].Merge.CandidateSHA = "MUTATED"
	c.Cards[0].Abandon.UnknownScopes[0] = "MUTATED"
	c.Cards = append(c.Cards, Card{ID: "injected"})
	c.Runs["r"].Questions[0].Questions[0].Options[0] = "MUTATED"
	c.Runs["r"].Questions[0].Answers["Q-1"] = "MUTATED"
	c.Facts["k"] = "MUTATED"

	fresh := cloneProjection(orig)
	card := fresh.Cards[0]
	if len(fresh.Cards) != 1 || card.Question.Questions[0].Text != "t" || card.Question.Questions[0].Options[0] != "A" ||
		card.Question.Answers["Q-1"] != "A" || card.Review.Issues[0].Title != "问题" ||
		len(card.Review.ReviewMembers) != 2 || card.Review.ReviewMembers[0] != "reviewer.r1" || card.Review.ReviewMembers[1] != "reviewer.r2" ||
		card.Review.Gate.Shards[0].RequiredAC[0] != "AC-1" || card.Review.Gate.Shards[0].RequiredAC[1] != "AC-2" ||
		card.Review.Gate.MissingShards[0] != "sh-2" || len(card.Review.Gate.FailedShards) != 1 || card.Review.Gate.FailedShards[0] != "sh-3" ||
		card.Review.Gate.HumanShards[0] != "sh-4" || len(card.Actions) != 1 || card.Actions[0].Action != "answer" ||
		card.Approval.CandidateSHA != "cand" || card.Merge.CandidateSHA != "cand" || card.Abandon.UnknownScopes[0] != "unknown-1" ||
		fresh.Runs["r"].Questions[0].Questions[0].Options[0] != "A" || fresh.Runs["r"].Questions[0].Answers["Q-1"] != "A" || fresh.Facts["k"] != "v" {
		t.Fatalf("cloneProjection 未深拷贝卡片/RunState.Questions 的嵌套字段，副本修改污染了原投影: %+v", fresh)
	}
}

// TestCardsGateKnownRequiresCandidateAndCurrentConfig 固化 Known 的精确前提：除本进程真实闸门外，
// 还必须 candidate==pkg.ReviewCandidateSHA、冻结规则摘要一致且当前分片配置解析后仍与闸门指纹一致；
// 任一不符都降级为未知（Shards 为空、Reason 明确），绝不沿用旧收齐进度。
func TestCardsGateKnownRequiresCandidateAndCurrentConfig(t *testing.T) {
	gateSpecs := []ReviewShardSpec{{
		ShardID: "sh-1", RunID: "r1", Member: "reviewer.main", Artifact: OID("cand1"), Base: OID("base1"),
		RuleDigest: "rules1", RequiredAC: []string{"AC-1"}, Sandbox: agent.SandboxPolicy("read-only"),
	}}
	st := &RunState{
		ID: "r1", SessionID: "s1", Merge: "manual",
		Packages: map[string]*PackageState{"WP-1": {
			ID: "WP-1", ACs: []string{"AC-1"}, Status: PkgReviewing,
			ReviewShards:       append([]ReviewShardSpec(nil), gateSpecs...),
			ReviewCandidateSHA: "cand1", ReviewMember: "reviewer.main",
			Reason:     "审阅分片未收齐或无效，暂不通过：必需分片未收齐: [sh-1]",
			LastIssues: []agent.Issue{{ID: "B-OLD", Severity: "blocker", Title: "旧候选的 blocker"}},
		}},
	}
	sess := &SessionState{ID: "s1", RulesDigest: "rules1", FrozenRules: agent.FrozenRules{Merge: "manual"}}
	gs := &reviewGateState{
		gate: NewReviewGate(gateSpecs), fingerprint: reviewGateFingerprint("cand1", "base1", "rules1", gateSpecs),
		candidate: "cand1", auditBase: "base1", ruleDigest: "rules1", specs: gateSpecs,
	}
	e := &Engine{
		runs:        map[string]*RunState{"r1": st},
		sessions:    map[string]*SessionState{"s1": sess},
		reviewGates: map[string]*reviewGateState{reviewGateKey("r1", "WP-1"): gs},
	}
	reviewGate := func() (Card, GateProgress) {
		card, ok := cardByKind(e.buildCards(), CardKindReview)
		if !ok || card.Review == nil {
			t.Fatalf("有候选/审阅证据时应发 review 卡")
		}
		return card, card.Review.Gate
	}

	// 基准：真实闸门 + 候选一致 + 规则/配置一致 → Known=true，展示真实 pending 槽位（不是 0/N 假完成）。
	card, gate := reviewGate()
	if !gate.Known || gate.Complete || gate.Approved || gate.Status != string(GateIncomplete) {
		t.Fatalf("候选/配置一致的真实闸门应 Known=true 且未收齐: %+v", gate)
	}
	if len(gate.Shards) != 1 || gate.Shards[0].ShardID != "sh-1" || gate.Shards[0].State != string(ShardSlotPending) {
		t.Fatalf("Known=true 应展示真实 pending 槽位: %+v", gate.Shards)
	}
	if len(gate.MissingShards) != 1 || gate.MissingShards[0] != "sh-1" {
		t.Fatalf("Known=true 的缺失列表应来自 Decision: %+v", gate.MissingShards)
	}
	if len(card.Review.Issues) != 0 {
		t.Fatalf("Known=true 且当前 gate 为 incomplete 时不得展示旧候选/旧轮次的 LastIssues: %+v", card.Review.Issues)
	}
	if card.Summary != st.Packages["WP-1"].Reason || strings.HasPrefix(card.Summary, "上次裁定") {
		t.Fatalf("Known=true 的 Summary 应是当前 durable 摘要且不带历史前缀: %q", card.Summary)
	}
	approval, ok := cardByKind(e.buildCards(), CardKindApproval)
	if !ok || approval.Approval == nil || !approval.Approval.BlockerBlocked {
		t.Fatalf("durable LastIssues blocker 在 Gate Known/incomplete 下也必须 BlockerBlocked=true（新 gate 不得掩盖 blocker）: %+v", approval.Approval)
	}
	if a := manualCardPrimaryAction(t, approval); a.Enabled || !strings.Contains(a.Reason, "blocker") {
		t.Fatalf("durable blocker 下 approve 动作必须 disabled + 真实 blocker 原因: %+v", approval.Actions)
	}

	// 候选不一致（旧闸门不得给新候选背书）→ Known=false、Shards 空、Reason 指向候选。
	st.Packages["WP-1"].ReviewCandidateSHA = "cand2"
	card, gate = reviewGate()
	if gate.Known || len(gate.Shards) != 0 || gate.Complete || gate.Approved || gate.Status != "unknown" {
		t.Fatalf("候选不一致时不得沿用旧闸门进度: %+v", gate)
	}
	if gate.Reason == "" || !strings.Contains(gate.Reason, "候选") || card.Reason != gate.Reason {
		t.Fatalf("候选不一致的未知原因必须明确: gate=%q card=%q", gate.Reason, card.Reason)
	}
	if !strings.HasPrefix(card.Summary, "上次裁定（分片进度已丢失）：") || !strings.Contains(card.Summary, "未收齐") {
		t.Fatalf("Known=false 时含分片细节的旧 Reason 必须加「上次裁定/进度已丢失」前缀: %q", card.Summary)
	}
	if len(card.Review.Issues) != 1 || card.Review.Issues[0].ID != "B-OLD" {
		t.Fatalf("Gate 未知时 durable LastIssues 应作为历史证据保留: %+v", card.Review.Issues)
	}
	assertNoGateFakeCompleteText(t, e.buildCards())
	st.Packages["WP-1"].ReviewCandidateSHA = "cand1"

	// 分片配置变化（ShardID 改名，覆盖关系仍合法）→ 旧指纹不匹配 → Known=false。
	pkg := st.Packages["WP-1"]
	pkg.ReviewShards[0].ShardID = "sh-renamed"
	_, gate = reviewGate()
	if gate.Known || len(gate.Shards) != 0 || gate.Reason == "" || !strings.Contains(gate.Reason, "配置") {
		t.Fatalf("分片配置变化后必须降级为未知并说明配置不匹配: %+v", gate)
	}
	pkg.ReviewShards[0].ShardID = "sh-1"

	// 冻结规则摘要变化（即使配置里显式 RuleDigest 未变）→ 不得 Known。
	sess.RulesDigest = "rules2"
	_, gate = reviewGate()
	if gate.Known || len(gate.Shards) != 0 || gate.Reason == "" || !strings.Contains(gate.Reason, "规则") {
		t.Fatalf("冻结规则变化后必须降级为未知并说明规则不匹配: %+v", gate)
	}
	sess.RulesDigest = "rules1"
	if _, gate = reviewGate(); !gate.Known {
		t.Fatalf("恢复配置后真实闸门应重新 Known=true: %+v", gate)
	}

	// 内存闸门缺失（等价重启/尚未有裁定）→ Known=false，Shards 空。
	delete(e.reviewGates, reviewGateKey("r1", "WP-1"))
	card, gate = reviewGate()
	if gate.Known || len(gate.Shards) != 0 || gate.Reason == "" || !strings.Contains(gate.Reason, "本进程") {
		t.Fatalf("无内存闸门时必须 Known=false/Shards 空并写明本进程无裁定: %+v", gate)
	}
	if !strings.HasPrefix(card.Summary, "上次裁定（分片进度已丢失）：") || len(card.Review.Issues) != 1 || card.Review.Issues[0].ID != "B-OLD" {
		t.Fatalf("无内存闸门时 durable blocker 只能作为带前缀的历史裁定展示: summary=%q issues=%+v", card.Summary, card.Review.Issues)
	}
	approval, ok = cardByKind(e.buildCards(), CardKindApproval)
	if !ok || approval.Approval == nil || !approval.Approval.BlockerBlocked {
		t.Fatalf("Gate 未知时 durable LastIssues blocker 仍应保守置 BlockerBlocked: %+v", approval.Approval)
	}
}

// TestCardsAnsweredQuestionPersistsAsReadOnly 覆盖已持久化 answered 状态的重开展示（P4b 写入该状态后的读取）：
// 卡仍显示原 ID/题面/答案，但 Blocking=false、CanAnswer=false、Actions 为空，绝不提供再次回答入口或自动调模型。
func TestCardsAnsweredQuestionPersistsAsReadOnly(t *testing.T) {
	const (
		runID = "run-cards-q-answered"
		sid   = "sess-run-cards-q-answered"
	)
	raw := `{"questions":[{"id":"Q-1","text":"选哪个？","options":["A","B"],"blocking":true}]}`
	root := t.TempDir()
	env := newAutoMergeEnv(t, "env-cards-q-answered", nil)
	runner := writingQuestionsRunner(func(StepSpec) string { return raw })
	e, st := newCardsEngine(t, root, runner)
	res := startCardsQuestionSession(t, e, env.repo, env.wtPath, sid, runID, "请先问清楚")
	waitCardStepDone(t, e, runID, res.StepID)
	before := e.Projection()
	beforeCard, ok := cardByKind(before.Cards, CardKindQuestion)
	if !ok || beforeCard.Status != questionPending {
		t.Fatalf("前置：应先生成 pending 问题卡: %+v", before.Cards)
	}
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}

	// 模拟 P4b 成功回答后落盘的 answered 状态（P4a 不产生回答，只负责如实只读展示）。
	statePath := filepath.Join(st.RunDir(runID), "engine-state.json")
	stateRaw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read engine-state: %v", err)
	}
	var pr persistedRun
	if err := json.Unmarshal(stateRaw, &pr); err != nil || pr.Run == nil || len(pr.Run.Questions) != 1 {
		t.Fatalf("decode engine-state: %v run=%+v", err, pr.Run)
	}
	req := &pr.Run.Questions[0]
	req.Status = questionAnswered
	req.Answers = map[string]string{"Q-1": "B"}
	req.AnswerActionID = "cards-answer-action"
	req.AnswerStepID = "cards-answer-step"
	req.AnsweredAt = nowUTC()
	if err := writeJSONAtomic(statePath, pr); err != nil {
		t.Fatalf("write answered engine-state: %v", err)
	}

	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	calls := 0
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		calls++
		return StepResult{}, fmt.Errorf("重开后不得自动调用模型")
	}), MaxRounds: 3})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e2.Close()
	p := e2.Projection()
	run := p.Runs[runID]
	if len(run.Questions) != 1 || run.Questions[0].Status != questionAnswered || run.Questions[0].Answers["Q-1"] != "B" {
		t.Fatalf("重开后 answered 状态/答案应持久: %+v", run.Questions)
	}
	card, ok := cardByKind(p.Cards, CardKindQuestion)
	if !ok || card.Question == nil {
		t.Fatalf("重开后 answered 问题卡应保留: %v", cardIDs(p.Cards))
	}
	if card.ID != beforeCard.ID || card.ID != "card-"+beforeCard.Question.RequestID || card.Status != questionAnswered {
		t.Fatalf("answered 卡应保持稳定 ID 并显示 answered: %+v", card)
	}
	if card.Blocking {
		t.Fatal("已回答的 blocking 问题不再处于阻塞待答状态")
	}
	if !card.Question.Answered || card.Question.CanAnswer || card.Question.AnswerReason == "" || !strings.Contains(card.Question.AnswerReason, "已回答") {
		t.Fatalf("answered 卡只读展示答案，不得可再次回答: %+v", card.Question)
	}
	if card.Question.Answers["Q-1"] != "B" || card.Question.AnsweredActionID != "cards-answer-action" || card.Question.AnswerStepID != "cards-answer-step" {
		t.Fatalf("answered 卡必须保留答案与对账字段: %+v", card.Question)
	}
	if len(card.Question.Questions) != 1 || card.Question.Questions[0].Text != "选哪个？" || card.Question.Digest == "" {
		t.Fatalf("answered 卡题面/摘要不得丢失: %+v", card.Question)
	}
	assertCardsClaimsP4b(t, p.Cards)
	if calls != 0 {
		t.Fatalf("重开不得自动调用模型，实际 %d 次", calls)
	}
}

// TestCardsQuestionNewBatchSupersedesOldPending 覆盖同 run 新问题批次：旧 pending 标 superseded（不删历史、不改绑旧卡 ID），
// 新批次拥有新 RequestID/新卡并独立计算 blocking；P4b 下旧卡不可再答且无动作，新 pending 卡可按真实 claims 回答。
func TestCardsQuestionNewBatchSupersedesOldPending(t *testing.T) {
	const (
		runID = "run-cards-q-supersede"
		sid   = "sess-run-cards-q-supersede"
	)
	raw1 := `{"questions":[{"id":"Q-1","text":"第一版问题（阻塞）","options":["是","否"],"blocking":true}]}`
	raw2 := `{"questions":[{"id":"Q-2","text":"第二版问题（非阻塞）","options":[],"blocking":false}]}`
	root := t.TempDir()
	env := newAutoMergeEnv(t, "env-cards-q-supersede", nil)
	runner := writingQuestionsRunner(func(spec StepSpec) string {
		if strings.Contains(spec.Prompt, "第二批") {
			return raw2
		}
		return raw1
	})
	e, st := newCardsEngine(t, root, runner)
	first := startCardsQuestionSession(t, e, env.repo, env.wtPath, sid, runID, "第一批问题")
	waitCardStepDone(t, e, runID, first.StepID)
	p1 := e.Projection()
	if len(p1.Runs[runID].Questions) != 1 {
		t.Fatalf("第一批应只有 1 个问题请求: %+v", p1.Runs[runID].Questions)
	}
	req1 := p1.Runs[runID].Questions[0]
	card1, ok := cardByKind(p1.Cards, CardKindQuestion)
	if !ok || card1.ID != "card-"+req1.ID || card1.Status != questionPending || !card1.Blocking {
		t.Fatalf("第一批应生成唯一 pending blocking 问题卡: %+v", p1.Cards)
	}

	// 同一 run 追加一个只读 continue 步骤（模拟后续问题批次）：继续使用原 analyst 成员与 outbox。
	second, err := e.Submit(Command{
		ID: "cards-q-second-step", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: "cards-q-batch-2", MemberID: "analyst.analyst",
			Cwd: env.wtPath, Worktree: env.wtPath, Kind: StepKindContinue, ReadOnly: true,
			Prompt: "请提出第二批问题",
			ActionPlan: agent.ActionPlan{
				ID: "ap-cards-q-batch-2", MemberID: "analyst.analyst",
				WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"},
			},
		}),
	})
	if err != nil || !second.Accepted {
		t.Fatalf("提交第二批只读 continue 步骤失败: res=%+v err=%v", second, err)
	}
	waitCardStepDone(t, e, runID, "cards-q-batch-2")

	p := e.Projection()
	run := p.Runs[runID]
	if run.NeedsHuman {
		t.Fatalf("两批问题均有效，不应归约为 needs-human: %q", run.Reason)
	}
	if len(run.Questions) != 2 {
		t.Fatalf("新批次应保留旧历史并追加新请求，实际 %d: %+v", len(run.Questions), run.Questions)
	}
	got1, got2 := run.Questions[0], run.Questions[1]
	if got1.ID != req1.ID || got1.Status != questionSuperseded || got1.StepID != first.StepID || got1.Digest != req1.Digest {
		t.Fatalf("旧 pending 应标 superseded 且保留历史字段: %+v", got1)
	}
	if got2.ID == got1.ID || got2.Status != questionPending || got2.StepID != "cards-q-batch-2" || got2.Blocking || !strings.Contains(got2.Questions[0].Text, "第二版") {
		t.Fatalf("新批次应有新 RequestID/新步骤且状态 pending: %+v", got2)
	}
	old, ok := cardByID(p.Cards, card1.ID)
	if !ok || old.Question == nil {
		t.Fatalf("supersede 不得删除旧卡历史，应保留同 ID 旧卡: %v", cardIDs(p.Cards))
	}
	if old.Status != questionSuperseded || old.Blocking || old.Question.RequestID != req1.ID || old.Question.Digest != req1.Digest ||
		old.Question.Answered || old.Question.CanAnswer || old.Question.AnswerReason == "" ||
		old.Question.Questions[0].Text != "第一版问题（阻塞）" {
		t.Fatalf("旧卡应保持旧 RequestID/Digest/题面，只降级为过期只读: %+v", old)
	}
	fresh, ok := cardByID(p.Cards, "card-"+got2.ID)
	if !ok || fresh.ID == card1.ID || fresh.Question == nil {
		t.Fatalf("新批次应产生新 ID 的问题卡，不得改绑旧卡: %v", cardIDs(p.Cards))
	}
	if fresh.Status != questionPending || fresh.Blocking || fresh.Question.RequestID != got2.ID || fresh.Question.Questions[0].Text != "第二版问题（非阻塞）" {
		t.Fatalf("新卡应绑定新批次且独立计算 blocking=false: %+v", fresh)
	}
	if !fresh.Question.CanAnswer || fresh.Question.AnswerReason != "" || len(fresh.Actions) != 1 || fresh.Actions[0].Action != CardActionAnswer || !fresh.Actions[0].Enabled {
		t.Fatalf("P4b 新 pending 卡（只读成员/run 无在飞步骤）应可回答并声明 enabled answer 动作: %+v actions=%+v", fresh.Question, fresh.Actions)
	}
	if len(old.Actions) != 0 {
		t.Fatalf("superseded 旧卡不得声明任何动作: %+v", old.Actions)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// 重开验证两批历史/状态均持久化（pending/answered/superseded 语义不丢失）。
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	e2, err := NewEngine(Config{Store: st2, Runner: NoopRunner{}, MaxRounds: 3})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e2.Close()
	p2 := e2.Projection()
	run2 := p2.Runs[runID]
	if len(run2.Questions) != 2 || run2.Questions[0].Status != questionSuperseded || run2.Questions[1].Status != questionPending {
		t.Fatalf("重开后新旧问题批次状态应保持: %+v", run2.Questions)
	}
	old2, ok := cardByID(p2.Cards, card1.ID)
	if !ok || old2.Status != questionSuperseded || old2.Blocking {
		t.Fatalf("重开后旧卡应保持 superseded/非阻塞: %+v", old2)
	}
	fresh2, ok := cardByID(p2.Cards, "card-"+got2.ID)
	if !ok || fresh2.Status != questionPending || fresh2.Question.Questions[0].ID != "Q-2" {
		t.Fatalf("重开后新卡应保持 pending 与新题面: %+v", fresh2)
	}
	assertCardsClaimsP4b(t, p2.Cards)
}

func hasIssueID(issues []agent.Issue, id string) bool {
	for _, iss := range issues {
		if iss.ID == id {
			return true
		}
	}
	return false
}

// TestCardsReviewDoesNotCarryOldIssuesToNewCandidate 覆盖审核 I-1 + M-3：
// c1 首片 blocker（当前 blocker 仍如实展示）→ 自动 rework 真实产出 c2 → 旧候选/旧 gate/旧 blocker 失效 →
// c2 首片 pass 不带旧 issues、approval 不误拦 → c2 全 pass 为 clean pass → 重开仍不携带旧 blocker。
func TestCardsReviewDoesNotCarryOldIssuesToNewCandidate(t *testing.T) {
	env := newAutoMergeEnv(t, "env-cards-old-issues", nil)
	reworkStarted := make(chan struct{}, 1)
	reworkRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseRework := func() { releaseOnce.Do(func() { close(reworkRelease) }) }
	defer releaseRework()
	base := autoNormalRunner()
	baseFn := base.fn
	runner := &scriptedRunner{}
	runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		if spec.Kind == StepKindRework {
			reworkStarted <- struct{}{}
			<-reworkRelease
		}
		return baseFn(call, spec, emit)
	}
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
	c1 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta1 := autoTestMeta(t, env, e, runID, "reviewer.main", c1, []string{"AC-1"}, []string{"src/a.txt"})
	blockedRes := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", c1, blockerReviewJSON("B-1"), meta1, "cards-old-issues-block-1")
	if !blockedRes.Accepted {
		t.Fatalf("c1 首片 blocker 应被受理并进入打回: %+v", blockedRes)
	}
	select {
	case <-reworkStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("等待 rework 启动超时")
	}
	if head := autoGitOK(t, env.wtPath, "rev-parse", "HEAD"); head != c1 {
		t.Fatalf("rework 尚未放行时不应已有新 HEAD: %s != %s", head, c1)
	}

	// 当前候选 c1 的 GateBlocked：当前 blocker 仍必须如实展示，approval 也保守阻断。
	p := e.Projection()
	pkg := pkgFromProj(p, runID, "WP-1")
	if pkg.ReviewCandidateSHA != c1 || !hasIssueID(pkg.LastIssues, "B-1") {
		t.Fatalf("blocker 后当前候选应仍为 c1 且记录 B-1: candidate=%q issues=%+v", pkg.ReviewCandidateSHA, pkg.LastIssues)
	}
	review, ok := cardByKind(p.Cards, CardKindReview)
	if !ok || review.Review == nil || !review.Review.Gate.Known || review.Review.Gate.Status != string(GateBlocked) {
		t.Fatalf("当前 GateBlocked 应有 Known=true/blocked review 卡: %+v", review.Review)
	}
	if !hasIssueID(review.Review.Issues, "B-1") || review.Review.Verdict != "fail" || review.Review.ReviewPassed {
		t.Fatalf("当前 GateBlocked 必须如实展示本次 blocker/fail: %+v", review.Review)
	}
	approval, ok := cardByKind(p.Cards, CardKindApproval)
	if !ok || approval.Approval == nil || !approval.Approval.BlockerBlocked {
		t.Fatalf("当前 GateBlocked 时 approval 必须 BlockerBlocked=true: %+v", approval.Approval)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// 放行 rework：真实提交 c2 并完成后，旧候选/旧 gate/旧 blocker 必须失效（M-3）。
	releaseRework()
	waitCond(t, 30*time.Second, "rework produces c2 and invalidates old candidate", func() bool {
		cur := pkgFromProj(e.Projection(), runID, "WP-1")
		head, err := autoGit(env.wtPath, "rev-parse", "HEAD")
		return err == nil && head != c1 && cur.Status == PkgAwaitingReview &&
			cur.ReviewCandidateSHA == "" && len(cur.LastIssues) == 0 && !cur.ReviewPassed
	})
	c2 := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	if c2 == c1 {
		t.Fatal("rework 未产出新候选 c2")
	}
	p = e.Projection()
	pkg = pkgFromProj(p, runID, "WP-1")
	if pkg.ReviewCandidateSHA != "" || len(pkg.LastIssues) != 0 || pkg.ReviewPassed || pkg.ApprovedSHA != "" || pkg.CodeVersion < 2 {
		t.Fatalf("新 HEAD 产出后旧候选/旧 blocker/旧 pass 必须失效，且 CodeVersion 已推进: %+v", pkg)
	}
	for _, kind := range []string{CardKindReview, CardKindApproval, CardKindMerge} {
		if _, ok := cardByKind(p.Cards, kind); ok {
			t.Fatalf("新 HEAD 等待新审阅时不得用旧候选/旧 gate/旧 blocker 发 %s 卡: %v", kind, cardIDs(p.Cards))
		}
	}

	// c2 首片 pass：新 gate Known=true/incomplete，绝不携带旧 B-1 blocker；approval 不得误拦。
	meta2 := autoTestMeta(t, env, e, runID, "reviewer.main", c2, []string{"AC-1"}, []string{"src/a.txt"})
	first2 := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", c2, passReviewJSON(), meta2, "cards-old-issues-c2-1")
	if !first2.Accepted {
		t.Fatalf("c2 首片 pass 应受理: %+v", first2)
	}
	p = e.Projection()
	pkg = pkgFromProj(p, runID, "WP-1")
	if pkg.ReviewCandidateSHA != c2 || len(pkg.LastIssues) != 0 || pkg.ReviewPassed || pkg.Status != PkgReviewing {
		t.Fatalf("c2 首片后应钉住 c2 且无旧 blocker: %+v", pkg)
	}
	review2, ok := cardByKind(p.Cards, CardKindReview)
	if !ok || review2.Review == nil || review2.ID != "card-review-"+runID+"-WP-1-"+c2 {
		t.Fatalf("c2 首个 pass 分片应产生绑定 c2 的新 review 卡: %v", cardIDs(p.Cards))
	}
	if !review2.Review.Gate.Known || review2.Review.Gate.Complete || review2.Review.Gate.Status != string(GateIncomplete) {
		t.Fatalf("c2 仅 1/2 分片必须 Known/incomplete 非 complete: %+v", review2.Review.Gate)
	}
	if len(review2.Review.Issues) != 0 || review2.Review.Verdict != "incomplete" || review2.Review.ReviewPassed {
		t.Fatalf("c2 首片 pass 时 review.Issues 必须为空，不得把 c1 的 B-1 挂到 c2: issues=%+v verdict=%s", review2.Review.Issues, review2.Review.Verdict)
	}
	approval2, ok := cardByKind(p.Cards, CardKindApproval)
	if !ok || approval2.Approval == nil || approval2.Approval.BlockerBlocked || approval2.Approval.GateComplete || approval2.Approval.GatePass {
		t.Fatalf("c2 首片 pass 时 approval 不得被旧 blocker 误拦: %+v", approval2.Approval)
	}
	if strings.Contains(approval2.Reason, "blocker/失败分片") {
		t.Fatalf("approval.Reason 不应声称存在当前 blocker: %q", approval2.Reason)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// c2 全 pass：clean pass，旧 blocker 不残留。
	second2 := autoSubmitShardRaw(t, e, runID, "WP-1", specs[1].ShardID, "reviewer.main", c2, passReviewJSON(), meta2, "cards-old-issues-c2-2")
	if !second2.Accepted || second2.Status != PkgPassed {
		t.Fatalf("c2 全 pass 应停在 manual passed: %+v", second2)
	}
	p = e.Projection()
	pkg = pkgFromProj(p, runID, "WP-1")
	if !pkg.ReviewPassed || pkg.ApprovedSHA != c2 || pkg.ReviewCandidateSHA != c2 || len(pkg.LastIssues) != 0 {
		t.Fatalf("c2 全 pass 后 LastIssues 必须为空且只批准 c2: %+v", pkg)
	}
	review3, ok := cardByKind(p.Cards, CardKindReview)
	if !ok || review3.Review == nil || review3.Review.Verdict != "pass" || !review3.Review.ReviewPassed || len(review3.Review.Issues) != 0 {
		t.Fatalf("c2 全 pass 后 review 必须为无旧 blocker 的 pass: %+v", review3.Review)
	}
	if _, ok := cardByKind(p.Cards, CardKindApproval); ok {
		t.Fatalf("c2 全 pass 后 approval 应与 merge 互斥: %v", cardIDs(p.Cards))
	}
	merge, ok := cardByKind(p.Cards, CardKindMerge)
	if !ok || merge.Merge == nil || merge.Merge.CandidateSHA != c2 || !merge.Merge.Pending || merge.Merge.ExpectedDigest != pkg.PendingDigest {
		t.Fatalf("c2 全 pass 后应只绑 c2 且 pending 已登记的 merge 卡: %+v", merge.Merge)
	}
	assertCardsClaimsP4b(t, p.Cards)

	// 重开：旧 blocker 不复活，durable pass 与 merge 只读状态保持。
	root := e.Store().Root()
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := e.Store().Close(); err != nil {
		t.Fatalf("Close original store: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	calls := 0
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		calls++
		return StepResult{}, fmt.Errorf("重开后不得自动调模型")
	}), MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("NewEngine after reopen: %v", err)
	}
	defer e2.Close()
	p2 := e2.Projection()
	pkg2 := pkgFromProj(p2, runID, "WP-1")
	if !pkg2.ReviewPassed || pkg2.ApprovedSHA != c2 || pkg2.ReviewCandidateSHA != c2 || len(pkg2.LastIssues) != 0 {
		t.Fatalf("重开后 durable pass 保留且 LastIssues 必须仍为空: %+v", pkg2)
	}
	review4, ok := cardByKind(p2.Cards, CardKindReview)
	if !ok || review4.Review == nil || len(review4.Review.Issues) != 0 || review4.Review.Verdict != "pass" || !review4.Review.ReviewPassed {
		t.Fatalf("重开后 review 仍应为无旧 blocker 的 durable pass: %+v", review4.Review)
	}
	if review4.Review.Gate.Known || len(review4.Review.Gate.Shards) != 0 {
		t.Fatalf("重开后 Gate 必须未知且无 shards: %+v", review4.Review.Gate)
	}
	if _, ok := cardByKind(p2.Cards, CardKindApproval); ok {
		t.Fatalf("重开后 passed 包不得发 approval: %v", cardIDs(p2.Cards))
	}
	mergeP2, ok := cardByKind(p2.Cards, CardKindMerge)
	if !ok || mergeP2.Merge == nil || !mergeP2.Merge.Pending || mergeP2.Merge.CandidateSHA != c2 || mergeP2.Merge.ExpectedDigest == "" {
		t.Fatalf("重开后 manual passed 应保留 durable pending 的 merge 卡: %v", cardIDs(p2.Cards))
	}
	assertCardsClaimsP4b(t, p2.Cards)
	if calls != 0 {
		t.Fatalf("重开后不得自动调用模型，实际 %d 次", calls)
	}
}

// TestCardsPartialShardReviewRestartShowsUnknownNotStaleProgress 覆盖 M-1/M-2 的 1/2 分片重启：
// 重启前真实 gate Known/incomplete；重启后 gate 丢失且没有 durable 结论/问题/批准，只有候选 → 不得发
// 假「审阅结果」review 卡；work=manual 的 approval 只读卡必须明确 Gate 未知、不得显示 0/N/旧收齐进度。
func TestCardsPartialShardReviewRestartShowsUnknownNotStaleProgress(t *testing.T) {
	env := newAutoMergeEnv(t, "env-cards-partial-restart", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-1", "reviewer.main", 2, "AC-1")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-1": specs},
		agent.WorkPackage{ID: "WP-1", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-1", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-1"}, []string{"src/a.txt"})
	first := autoSubmitShardRaw(t, e, runID, "WP-1", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "cards-partial-1")
	if !first.Accepted {
		t.Fatalf("1/2 分片应受理: %+v", first)
	}
	before := e.Projection()
	reviewBefore, ok := cardByKind(before.Cards, CardKindReview)
	if !ok || reviewBefore.Review == nil || !reviewBefore.Review.Gate.Known || reviewBefore.Review.Gate.Complete {
		t.Fatalf("重启前应有 Known=true/incomplete 的真实进度卡: %+v", reviewBefore.Review)
	}
	if !strings.Contains(reviewBefore.Review.Summary, "未收齐") {
		t.Fatalf("前置：重启前 Summary 为当前分片级未收齐文案: %q", reviewBefore.Review.Summary)
	}
	root := e.Store().Root()
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := e.Store().Close(); err != nil {
		t.Fatalf("Close original store: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	calls := 0
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		calls++
		return StepResult{}, fmt.Errorf("重启后不得自动调模型")
	}), MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("NewEngine after restart: %v", err)
	}
	defer e2.Close()
	p := e2.Projection()
	pkg := pkgFromProj(p, runID, "WP-1")
	if pkg.ReviewCandidateSHA != cand || pkg.ReviewPassed || pkg.ApprovedSHA != "" || len(pkg.LastIssues) != 0 {
		t.Fatalf("重启后应保留已钉候选，但不得凭空出现 durable 结论/issues: %+v", pkg)
	}
	if _, ok := cardByKind(p.Cards, CardKindReview); ok {
		t.Fatalf("仅有 ReviewCandidateSHA（无真实 gate/durable 结论）时不得发假「审阅结果」review 卡: %v", cardIDs(p.Cards))
	}
	if _, ok := cardByKind(p.Cards, CardKindMerge); ok {
		t.Fatalf("1/2 未通过重启后不得发 merge 卡: %v", cardIDs(p.Cards))
	}
	approval, ok := cardByKind(p.Cards, CardKindApproval)
	if !ok || approval.Approval == nil {
		t.Fatalf("work=manual 且候选已核验时重启应保留只读 approval 卡: %v", cardIDs(p.Cards))
	}
	if approval.Approval.GateComplete || approval.Approval.GatePass || approval.Approval.BlockerBlocked || !approval.Approval.EvidenceRequired {
		t.Fatalf("重启后 approval 的 gate 布尔必须保守（未知即 false）: %+v", approval.Approval)
	}
	if !strings.Contains(approval.Reason, "本进程无该候选的真实分片裁定") || !strings.Contains(approval.Reason, "GateComplete/GatePass 按未知为 false") {
		t.Fatalf("1/2 重启后 approval 必须明确 gate 未知、不显示旧进度: %q", approval.Reason)
	}
	for _, text := range []string{approval.Title, approval.Summary, approval.Reason} {
		if strings.Contains(text, "0/") || strings.Contains(text, "已收齐") || strings.Contains(text, "未收齐") {
			t.Fatalf("重启后只读卡不得显示旧分片收齐进度/0/N: %q", text)
		}
	}
	assertNoGateFakeCompleteText(t, p.Cards)
	assertCardsClaimsP4b(t, p.Cards)
	time.Sleep(100 * time.Millisecond)
	if calls != 0 {
		t.Fatalf("重启后不得自动调用模型，实际 %d 次", calls)
	}
}

// TestCardsGateInitFailureDoesNotEmitReviewResultCard 覆盖 M-2：真实 gated submit 已钉住候选，但
// reviewGateForPackage 初始化失败（AC 覆盖配置非法）→ 无 gate/无审阅结论，不得发假「审阅结果」review 卡；
// approval 只读卡必须保守写明 gate 未知；重启后候选持久化也不得复活 review 卡。
func TestCardsGateInitFailureDoesNotEmitReviewResultCard(t *testing.T) {
	env := newAutoMergeEnv(t, "env-cards-gate-init-fail", nil)
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", autoNormalRunner())
	runID := env.runID
	specs := autoShardSpecs("WP-BAD", "reviewer.main", 2, "AC-9")
	autoSubmitPackages(t, e, runID, map[string][]ReviewShardSpec{"WP-BAD": specs},
		agent.WorkPackage{ID: "WP-BAD", Goal: "写 A", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"})
	autoWaitPkgStatus(t, e, runID, "WP-BAD", PkgAwaitingReview)
	cand := autoGitOK(t, env.wtPath, "rev-parse", "HEAD")
	meta := autoTestMeta(t, env, e, runID, "reviewer.main", cand, []string{"AC-9"}, []string{"src/a.txt"})
	res := autoSubmitShardRaw(t, e, runID, "WP-BAD", specs[0].ShardID, "reviewer.main", cand, passReviewJSON(), meta, "cards-gate-init-fail-1")
	if !res.Accepted || res.Status != PkgNeedsHuman {
		t.Fatalf("AC 覆盖配置非法应使真实闸门初始化失败并交人: %+v", res)
	}
	p := e.Projection()
	pkg := pkgFromProj(p, runID, "WP-BAD")
	if pkg.ReviewCandidateSHA != cand {
		t.Fatalf("候选已真实核验并钉住: %q != %q", pkg.ReviewCandidateSHA, cand)
	}
	if pkg.ReviewPassed || pkg.ApprovedSHA != "" || len(pkg.LastIssues) != 0 {
		t.Fatalf("gate 初始化失败不得产生 durable pass/批准/issues: %+v", pkg)
	}
	if !strings.Contains(pkg.Reason, "审阅分片闸门初始化失败") {
		t.Fatalf("包原因应明确真实 gate 初始化失败: %q", pkg.Reason)
	}
	if _, ok := cardByKind(p.Cards, CardKindReview); ok {
		t.Fatalf("无真实 gate/无结论时不得发假「审阅结果」review 卡: %v", cardIDs(p.Cards))
	}
	approval, ok := cardByKind(p.Cards, CardKindApproval)
	if !ok || approval.Approval == nil || approval.Approval.GateComplete || approval.Approval.GatePass || approval.Approval.BlockerBlocked {
		t.Fatalf("work=manual 候选的只读 approval 卡必须保守（gate 未知）: %+v", approval.Approval)
	}
	if !strings.Contains(approval.Reason, "本进程无该候选的真实分片裁定") || !strings.Contains(approval.Reason, "GateComplete/GatePass 按未知为 false") {
		t.Fatalf("gate 初始化失败后 approval 必须明确未知原因: %q", approval.Reason)
	}
	assertNoGateFakeCompleteText(t, p.Cards)
	assertCardsClaimsP4b(t, p.Cards)

	// 重启后仅剩 durable 候选：仍不得发 review 卡，approval 保持未知只读。
	root := e.Store().Root()
	if err := e.Close(); err != nil {
		t.Fatalf("Close engine: %v", err)
	}
	if err := e.Store().Close(); err != nil {
		t.Fatalf("Close original store: %v", err)
	}
	st2, err := store.Open(root)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	calls := 0
	e2, err := NewEngine(Config{Store: st2, Runner: RunnerFunc(func(context.Context, StepSpec, func(StepEvent)) (StepResult, error) {
		calls++
		return StepResult{}, fmt.Errorf("重开后不得自动调模型")
	}), MaxRounds: 3, DisableAutoResumeQueued: true})
	if err != nil {
		t.Fatalf("NewEngine after reopen: %v", err)
	}
	defer e2.Close()
	p2 := e2.Projection()
	pkg2 := pkgFromProj(p2, runID, "WP-BAD")
	if pkg2.ReviewCandidateSHA != cand || pkg2.ReviewPassed || pkg2.ApprovedSHA != "" || len(pkg2.LastIssues) != 0 {
		t.Fatalf("重开后仅候选持久化，不得有假结论: %+v", pkg2)
	}
	if _, ok := cardByKind(p2.Cards, CardKindReview); ok {
		t.Fatalf("重开后仅 durable 候选也不得复活 review 卡: %v", cardIDs(p2.Cards))
	}
	approval2, ok := cardByKind(p2.Cards, CardKindApproval)
	if !ok || approval2.Approval == nil || approval2.Approval.GateComplete || approval2.Approval.GatePass {
		t.Fatalf("重开后 approval 应保留只读但 gate 未知: %+v", approval2.Approval)
	}
	assertNoGateFakeCompleteText(t, p2.Cards)
	assertCardsClaimsP4b(t, p2.Cards)
	if calls != 0 {
		t.Fatalf("重开后不得自动调用模型，实际 %d 次", calls)
	}
}

// TestCardsReviewIssueDefenseFollowsCurrentGate 直接固化卡片层防御（P4c 起展示与安全判据分离）：
//   - 展示：Gate 已知且非 blocked 时旧 LastIssues 不进入 Review.Issues；GateBlocked/未知时作为历史/当前证据展示。
//   - 安全：durable LastIssues blocker 恒阻断 approval/merge（Known=true 的 incomplete/approved/need-human
//     新裁定不得掩盖它）；Known 的 FailedShards/GateBlocked 也独立阻断；无 blocker 的已知非 blocked gate 不误拦。
func TestCardsReviewIssueDefenseFollowsCurrentGate(t *testing.T) {
	oldBlocker := []agent.Issue{{ID: "B-OLD", Severity: "blocker", Title: "旧候选 blocker"}}
	for _, status := range []string{string(GateApproved), string(GateIncomplete), string(GateNeedHuman)} {
		gate := GateProgress{Known: true, Status: status}
		if got := reviewIssuesForCard(&PackageState{LastIssues: oldBlocker}, gate); len(got) != 0 {
			t.Fatalf("Known 且 %s 时不得把旧 LastIssues 当当前 issues: %+v", status, got)
		}
		if !approvalBlockerBlocked(&PackageState{LastIssues: oldBlocker}, gate) {
			t.Fatalf("Known 且 %s 的新裁定不得掩盖 durable LastIssues blocker（approval/merge 必须仍阻断）", status)
		}
		if approvalBlockerBlocked(&PackageState{}, gate) {
			t.Fatalf("无 blocker 的 Known 且 %s 非失败 gate 不得误拦 approval/merge", status)
		}
	}
	blockedGate := GateProgress{Known: true, Status: string(GateBlocked), FailedShards: []string{"sh-1"}}
	if got := reviewIssuesForCard(&PackageState{LastIssues: oldBlocker}, blockedGate); len(got) != 1 || got[0].ID != "B-OLD" {
		t.Fatalf("Known 且 GateBlocked 时应展示本次 rollup LastIssues: %+v", got)
	}
	if !approvalBlockerBlocked(&PackageState{}, blockedGate) {
		t.Fatal("Known 且 GateBlocked/FailedShards 时 approval 必须 BlockerBlocked=true")
	}
	failedOnly := GateProgress{Known: true, Status: string(GateIncomplete), FailedShards: []string{"sh-2"}}
	if !approvalBlockerBlocked(&PackageState{}, failedOnly) {
		t.Fatal("Known 且存在 FailedShards 时即使 status 非 blocked 也必须阻断")
	}
	unknownGate := GateProgress{Known: false, Status: "unknown"}
	if got := reviewIssuesForCard(&PackageState{LastIssues: oldBlocker}, unknownGate); len(got) != 1 || got[0].ID != "B-OLD" {
		t.Fatalf("Gate 未知时 durable LastIssues 应作为历史证据保留: %+v", got)
	}
	if !approvalBlockerBlocked(&PackageState{LastIssues: oldBlocker}, unknownGate) {
		t.Fatal("Gate 未知时 durable LastIssues blocker 应保守阻断")
	}
}

// TestCardsAbandonShowsUnknownScopesFromStopFacts 覆盖 M-4：StopFacts 带 UnknownScopes 时 abandon 卡必须展示
// 这些未知项且 StopProven=false；P4b 的 abandon 动作 claims 会只读核对 ScopeManager 的真实取消 tombstone
// （不执行 Git、不调用模型、不改状态），确保 only-valid-waiting 才 enabled。
func TestCardsAbandonShowsUnknownScopesFromStopFacts(t *testing.T) {
	env := newAutoMergeEnv(t, "env-cards-abandon-unknown", nil)
	observedAt := nowUTC()
	runner := RunnerFunc(func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
		<-ctx.Done()
		return StepResult{
			Err: ctx.Err(), WriteState: WriteNone,
			StopFacts: &agent.StopFacts{
				DeliveryReceipt: true, ProcessTreeReaped: true, ClosedOutputs: true,
				ToolEvidence:   []agent.Evidence{{Source: "tool-observed", ObservedAt: observedAt}},
				EffectEvidence: []agent.Evidence{{Source: "effect-observed", ObservedAt: observedAt}},
				UnknownScopes:  []string{"remote/effect-1"},
				ObservedAt:     observedAt,
			},
		}, nil
	})
	e, _ := startAutoMergeEngine(t, env, "manual", "work=manual,main=manual", "", runner)
	runID := env.runID
	const stepID = "cards-abandon-unknown-s1"
	submit, err := e.Submit(Command{
		ID: "cards-abandon-unknown-submit", RunID: runID, Kind: CmdSubmitStep,
		Payload: mustJSON(SubmitStepPayload{
			RunID: runID, StepID: stepID, MemberID: "coder.c1",
			Cwd: env.wtPath, Worktree: env.wtPath, Owns: []string{"src/a.txt"}, Prompt: "等待取消并报告未证实作用域",
		}),
	})
	if err != nil || !submit.Accepted {
		t.Fatalf("提交步骤失败: res=%+v err=%v", submit, err)
	}
	waitCond(t, 30*time.Second, "step running", func() bool {
		return stepByID(e.Projection(), runID, stepID).Status == StepRunning
	})
	cancelRes, err := e.Submit(Command{
		ID: "cards-abandon-unknown-cancel", RunID: runID, Kind: CmdCancelStep,
		Payload: mustJSON(CancelPayload{RunID: runID, StepID: stepID}),
	})
	if err != nil || !cancelRes.Accepted {
		t.Fatalf("step.cancel 失败: res=%+v err=%v", cancelRes, err)
	}
	waitCond(t, 30*time.Second, "step cancelled with UnknownScopes", func() bool {
		return stepByID(e.Projection(), runID, stepID).Status == StepCancelled
	})
	p := e.Projection()
	c, ok := cardByID(p.Cards, "card-abandon-"+runID+"-"+stepID)
	if !ok || c.Abandon == nil {
		t.Fatalf("未证实停止应发 abandon 卡: %v", cardIDs(p.Cards))
	}
	if c.Abandon.StopProven || c.Abandon.Abandoned {
		t.Fatalf("UnknownScopes 未闭合时 StopProven/Abandoned 必须为 false: %+v", c.Abandon)
	}
	if !reflect.DeepEqual(c.Abandon.UnknownScopes, []string{"remote/effect-1"}) {
		t.Fatalf("abandon 卡必须展示 StopFacts.UnknownScopes 的真实未知项: %+v", c.Abandon.UnknownScopes)
	}
	if c.Abandon.Warning == "" || (!strings.Contains(c.Abandon.Warning, "Unknown") && !strings.Contains(c.Abandon.Warning, "未证实")) {
		t.Fatalf("UnknownScopes 场景 Warning 必须说明仍有未证实作用域: %q", c.Abandon.Warning)
	}
	assertCardsClaimsP4b(t, p.Cards)
}
