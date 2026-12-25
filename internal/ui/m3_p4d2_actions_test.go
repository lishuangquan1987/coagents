package ui

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// P4d-2 manual.rework 夹具的精确绑定值：payload/actionID/确认冻结断言都使用完整原文，防止实现用
// cardID/当前 HEAD/截断值冒充 run、工作包或候选。
const (
	m3P4d2ApproveRunID     = "run-p4d-2-EXACT"
	m3P4d2ApprovePkg       = "WP-p4d2-approve-EXACT"
	m3P4d2ApproveCardID    = "card-approval-run-p4d2-approve-EXACT"
	m3P4d2ApproveCandidate = "cand-p4d2-approve-EXACT-0123456789abcdef"
	m3P4d2MergePkg         = "WP-p4d2-merge-EXACT"
	m3P4d2MergeCardID      = "card-merge-run-p4d2-merge-EXACT"
	m3P4d2MergeCandidate   = "cand-p4d2-merge-EXACT-fedcba9876543210"
	m3P4d2MergeDigest      = "digest-p4d2-merge-EXACT-0011223344556677"
	m3P4d2ReworkLabel      = "人工打回"
)

// m3P4d2ApprovalReworkCard 是一张 Engine P4d-2 会投影的 approval 卡：approve 与 rework 危险动作共存，
// 顺序为 approve 在前、rework 在后；rework 的 CandidateSHA 绑定来自 Approval.CandidateSHA。
func m3P4d2ApprovalReworkCard() CardView {
	return CardView{
		ID: m3P4d2ApproveCardID, Kind: CardKindApproval, SessionID: "s1", RunID: m3P4d2ApproveRunID, PackageID: m3P4d2ApprovePkg,
		Status: "need-human", Blocking: true, Title: "待人工复核",
		Summary: "候选等待人工复核", Reason: "分片缺失，需要人工复核证据",
		Approval: &ApprovalCardView{
			PackageID: m3P4d2ApprovePkg, CandidateSHA: m3P4d2ApproveCandidate,
			GateComplete: false, GatePass: false, ManualOnly: true, EvidenceRequired: true, BlockerBlocked: false,
		},
		Actions: []CardButton{
			{Action: m3CardActionApprove, Label: "人工复核放行", CommandKind: m3CardCommandKindManualApprove, Enabled: true, Dangerous: true},
			{Action: m3CardActionRework, Label: m3P4d2ReworkLabel, CommandKind: m3CardCommandKindManualRework, Enabled: true, Dangerous: true},
		},
	}
}

// m3P4d2MergeReworkCard 是一张 Engine P4d-2 会投影的 merge 卡：merge 与 rework 危险动作共存，
// 顺序为 merge 在前、rework 在后；rework 的 CandidateSHA 绑定来自 Merge.CandidateSHA。
func m3P4d2MergeReworkCard() CardView {
	return CardView{
		ID: m3P4d2MergeCardID, Kind: CardKindMerge, SessionID: "s1", RunID: m3P4d2ApproveRunID, PackageID: m3P4d2MergePkg,
		Status: "awaiting-acceptance", Blocking: false, Title: "待确认合并",
		Summary: "人工复核已登记，等待确认合并", Reason: "待验收候选已登记，尚未发布",
		Merge: &MergeCardView{
			PackageID: m3P4d2MergePkg, CandidateSHA: m3P4d2MergeCandidate, ExpectedDigest: m3P4d2MergeDigest,
			Pending: true, ManualOnly: true, MergeCommit: "", Published: false, WorkMode: "manual",
		},
		Actions: []CardButton{
			{Action: m3CardActionMerge, Label: "确认合并", CommandKind: m3CardCommandKindPackageMerge, Enabled: true, Dangerous: true},
			{Action: m3CardActionRework, Label: m3P4d2ReworkLabel, CommandKind: m3CardCommandKindManualRework, Enabled: true, Dangerous: true},
		},
	}
}

// m3P4d2ActionIndex 返回卡片 Actions 中某动作的下标；用于改单个动作的 Enabled/Reason/CommandKind。
func m3P4d2ActionIndex(t *testing.T, card *CardView, action string) int {
	t.Helper()
	for i := range card.Actions {
		if card.Actions[i].Action == action {
			return i
		}
	}
	t.Fatalf("卡片 %q 缺少动作 %q：%+v", card.ID, action, card.Actions)
	return -1
}

// m3P4d2FindAction 在按钮列表中按 Action 查找渲染结果（断言动作共存/顺序后逐动作核对）。
func m3P4d2FindAction(t *testing.T, buttons []CardButton, action string) CardButton {
	t.Helper()
	for _, btn := range buttons {
		if btn.Action == action {
			return btn
		}
	}
	t.Fatalf("渲染/按钮列表缺少动作 %q：%+v", action, buttons)
	return CardButton{}
}

// m3P4d2CheckReworkPayload 严格断言 manual.rework 的 payload 精确 6 键与其绑定值（含 runId 等于 Command）。
func m3P4d2CheckReworkPayload(t *testing.T, cmd CardCommand, runID, packageID, candidate, reason string) {
	t.Helper()
	if cmd.Kind != "manual.rework" {
		t.Fatalf("命令 Kind 应为 manual.rework：%+v", cmd)
	}
	if cmd.RunID != runID || cmd.SessionID != "s1" {
		t.Fatalf("命令 RunID/SessionID 应精确为卡片/活动会话绑定：%+v", cmd)
	}
	raw := m3P4cPayloadObject(t, cmd.Payload, "runId", "packageId", "candidateSha", "confirmed", "reason", "actor")
	if got := m3P4cPayloadString(t, raw, "runId"); got != runID {
		t.Fatalf("payload.runId 应等于 Command.RunID/卡片 RunID：got=%q want=%q", got, runID)
	}
	if got := m3P4cPayloadString(t, raw, "packageId"); got != packageID {
		t.Fatalf("payload.packageId 应等于冻结 PackageID：got=%q want=%q", got, packageID)
	}
	if got := m3P4cPayloadString(t, raw, "candidateSha"); got != candidate {
		t.Fatalf("payload.candidateSha 应等于宿主卡 CandidateSHA：got=%q want=%q", got, candidate)
	}
	if !m3P4cPayloadBool(t, raw, "confirmed") {
		t.Fatalf("payload.confirmed 必须为 true：%s", cmd.Payload)
	}
	if got := m3P4cPayloadString(t, raw, "reason"); got != reason {
		t.Fatalf("payload.reason 必须为确认原因原文（不 trim）：got=%q want=%q", got, reason)
	}
	if got := m3P4cPayloadString(t, raw, "actor"); got != "local-user" {
		t.Fatalf("payload.actor 应为 local-user：got=%q", got)
	}
	var p m3CardManualReworkPayload
	if err := json.Unmarshal(cmd.Payload, &p); err != nil {
		t.Fatalf("解析 manual.rework payload: %v", err)
	}
	if p.RunID != runID || p.PackageID != packageID || p.CandidateSHA != candidate ||
		!p.Confirmed || p.Reason != reason || p.Actor != "local-user" {
		t.Fatalf("manual.rework payload 应绑定卡片/确认值：%+v", p)
	}
}

// TestM3P4d2ReworkRenderCoexistsWithApproveAndMerge 覆盖多危险动作共存渲染：
//   - approval 先 approve 后 rework；merge 先 merge 后 rework；各动作的 Enabled/DisabledReason 独立按
//     Engine claims 渲染（一个禁用/缺少原因不吞掉另一个）；
//   - 无 rework 动作/错 CommandKind/缺绑定/已发布/已终结/work=auto/review/question/abandon 不渲染或
//     不误渲染 rework；review 仍只渲染非危险 retry。
func TestM3P4d2ReworkRenderCoexistsWithApproveAndMerge(t *testing.T) {
	t.Run("approval renders approve then rework as dangerous actions", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		got := m3CardRenderActions(card)
		if len(got) != 2 || got[0].Action != "approve" || got[1].Action != "rework" {
			t.Fatalf("approval 卡应按 approve→rework 顺序渲染两个危险动作：%+v", got)
		}
		if got[0].CommandKind != "manual.approve" || got[1].CommandKind != "manual.rework" ||
			!got[0].Dangerous || !got[1].Dangerous {
			t.Fatalf("approve/rework 的命令 Kind 与危险标记应正确：%+v", got)
		}
		if got[1].Label != m3P4d2ReworkLabel || !got[1].Enabled {
			t.Fatalf("rework 应保留 Engine Label 且按 claims Enabled：%+v", got[1])
		}
	})

	t.Run("merge renders merge then rework as dangerous actions", func(t *testing.T) {
		card := m3P4d2MergeReworkCard()
		got := m3CardRenderActions(card)
		if len(got) != 2 || got[0].Action != "merge" || got[1].Action != "rework" {
			t.Fatalf("merge 卡应按 merge→rework 顺序渲染两个危险动作：%+v", got)
		}
		if got[0].CommandKind != "package.merge" || got[1].CommandKind != "manual.rework" ||
			!got[0].Dangerous || !got[1].Dangerous {
			t.Fatalf("merge/rework 的命令 Kind 与危险标记应正确：%+v", got)
		}
	})

	t.Run("each action keeps its own disabled state and real reason", func(t *testing.T) {
		// approve 禁用 + 真实原因，rework 仍启用：两个按钮都渲染，各自状态独立。
		approveOff := m3P4d2ApprovalReworkCard()
		i := m3P4d2ActionIndex(t, &approveOff, "approve")
		approveOff.Actions[i].Enabled = false
		approveOff.Actions[i].DisabledReason = "gate 仍有 blocker，人工放行不可用"
		got := m3CardRenderActions(approveOff)
		if len(got) != 2 || got[0].Action != "approve" || got[0].Enabled || got[0].DisabledReason != "gate 仍有 blocker，人工放行不可用" ||
			got[1].Action != "rework" || !got[1].Enabled {
			t.Fatalf("approve 禁用不得吞掉/禁用 rework，且保留各自原因：%+v", got)
		}

		// rework 禁用 + 真实原因，approve 仍启用：两个按钮都渲染，rework 禁用原因原文保留。
		reworkOff := m3P4d2ApprovalReworkCard()
		i = m3P4d2ActionIndex(t, &reworkOff, "rework")
		reworkOff.Actions[i].Enabled = false
		reworkOff.Actions[i].DisabledReason = "人工打回暂不可用：已有待停证的人工打回"
		got = m3CardRenderActions(reworkOff)
		if len(got) != 2 || got[0].Action != "approve" || !got[0].Enabled ||
			got[1].Action != "rework" || got[1].Enabled || got[1].DisabledReason != "人工打回暂不可用：已有待停证的人工打回" {
			t.Fatalf("approve 启用不得吞掉 rework 的禁用原因：%+v", got)
		}

		// merge 卡同理：merge 禁用/rework 启用与反之都各自独立。
		mergeOff := m3P4d2MergeReworkCard()
		i = m3P4d2ActionIndex(t, &mergeOff, "merge")
		mergeOff.Actions[i].Enabled = false
		mergeOff.Actions[i].DisabledReason = "写域尚未闭合，暂不能合并"
		got = m3CardRenderActions(mergeOff)
		if len(got) != 2 || got[0].Action != "merge" || got[0].Enabled ||
			got[0].DisabledReason != "写域尚未闭合，暂不能合并" || got[1].Action != "rework" || !got[1].Enabled {
			t.Fatalf("merge 禁用不得禁用/吞掉 rework：%+v", got)
		}
		mergeReworkOff := m3P4d2MergeReworkCard()
		i = m3P4d2ActionIndex(t, &mergeReworkOff, "rework")
		mergeReworkOff.Actions[i].Enabled = false
		mergeReworkOff.Actions[i].DisabledReason = "人工打回被禁用：等待停证"
		got = m3CardRenderActions(mergeReworkOff)
		if len(got) != 2 || got[0].Action != "merge" || !got[0].Enabled ||
			got[1].Action != "rework" || got[1].Enabled || got[1].DisabledReason != "人工打回被禁用：等待停证" {
			t.Fatalf("merge 启用不得吞掉 rework 的禁用原因：%+v", got)
		}
	})

	t.Run("disabled without reason hides only that action", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		i := m3P4d2ActionIndex(t, &card, "approve")
		card.Actions[i].Enabled = false
		card.Actions[i].DisabledReason = "   "
		got := m3CardRenderActions(card)
		if len(got) != 1 || got[0].Action != "rework" || !got[0].Enabled {
			t.Fatalf("approve 禁用无原因不渲染，但 rework 仍应渲染：%+v", got)
		}
		card = m3P4d2ApprovalReworkCard()
		i = m3P4d2ActionIndex(t, &card, "rework")
		card.Actions[i].Enabled = false
		card.Actions[i].DisabledReason = "  \t "
		got = m3CardRenderActions(card)
		if len(got) != 1 || got[0].Action != "approve" || !got[0].Enabled {
			t.Fatalf("rework 禁用无原因不渲染，但 approve 仍应渲染：%+v", got)
		}
	})

	t.Run("no rework action still renders primary only", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		card.Actions = card.Actions[:1]
		if got := m3CardRenderActions(card); len(got) != 1 || got[0].Action != "approve" {
			t.Fatalf("无 rework 动作的 approval 卡只渲染 approve：%+v", got)
		}
		card = m3P4d2MergeReworkCard()
		card.Actions = card.Actions[:1]
		if got := m3CardRenderActions(card); len(got) != 1 || got[0].Action != "merge" {
			t.Fatalf("无 rework 动作的 merge 卡只渲染 merge：%+v", got)
		}
	})

	t.Run("rework-only host cards render the rework action", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		card.Actions = []CardButton{card.Actions[1]}
		got := m3CardRenderActions(card)
		if len(got) != 1 || got[0].Action != "rework" || !got[0].Enabled || !got[0].Dangerous {
			t.Fatalf("只有 rework 动作的 approval 卡应渲染该危险动作：%+v", got)
		}
		card = m3P4d2MergeReworkCard()
		card.Actions = []CardButton{card.Actions[1]}
		got = m3CardRenderActions(card)
		if len(got) != 1 || got[0].Action != "rework" || !got[0].Enabled || !got[0].Dangerous {
			t.Fatalf("只有 rework 动作的 merge 卡应渲染该危险动作：%+v", got)
		}
	})

	t.Run("wrong rework command kind is never rendered", func(t *testing.T) {
		for _, kind := range []string{"manual.approve", "package.merge", "rework.retry", "retry", "whatever"} {
			card := m3P4d2ApprovalReworkCard()
			i := m3P4d2ActionIndex(t, &card, "rework")
			card.Actions[i].CommandKind = kind
			got := m3CardRenderActions(card)
			if len(got) != 1 || got[0].Action != "approve" {
				t.Fatalf("CommandKind=%q 的 rework 不得渲染（approve 仍应渲染）：%+v", kind, got)
			}
			card = m3P4d2MergeReworkCard()
			i = m3P4d2ActionIndex(t, &card, "rework")
			card.Actions[i].CommandKind = kind
			got = m3CardRenderActions(card)
			if len(got) != 1 || got[0].Action != "merge" {
				t.Fatalf("merge 卡 CommandKind=%q 的 rework 不得渲染（merge 仍应渲染）：%+v", kind, got)
			}
		}
	})

	t.Run("rework enabled with incomplete host binding is not rendered clickable", func(t *testing.T) {
		// Approval.CandidateSHA 空白：approve/rework 都不显示为可点按钮（不能凭当前 HEAD 猜候选）。
		card := m3P4d2ApprovalReworkCard()
		card.Approval.CandidateSHA = "   "
		if got := m3CardRenderActions(card); len(got) != 0 {
			t.Fatalf("缺候选的 approval 卡不得渲染 approve/rework 可点按钮：%+v", got)
		}
		// RunID 空白：rework 不渲染；既有 approve 的渲染行为不变（其 RunID 由 CardAction/Confirm 拒绝）。
		card = m3P4d2ApprovalReworkCard()
		card.RunID = "  "
		if got := m3CardRenderActions(card); len(got) != 1 || got[0].Action != "approve" {
			t.Fatalf("RunID 空白的 approval 卡不得把 rework 渲染为可点：%+v", got)
		}
		// PackageID 不一致：两个动作都不应可点（不猜包）。
		card = m3P4d2ApprovalReworkCard()
		card.Approval.PackageID = "pkg-other"
		if got := m3CardRenderActions(card); len(got) != 0 {
			t.Fatalf("PackageID 不一致的 approval 卡不得渲染 approve/rework：%+v", got)
		}
		// Merge.ExpectedDigest 空白：merge 不显示为可点，但 rework 不依赖 ExpectedDigest，仍应渲染。
		card = m3P4d2MergeReworkCard()
		card.Merge.ExpectedDigest = "  "
		got := m3CardRenderActions(card)
		if len(got) != 1 || got[0].Action != "rework" || !got[0].Enabled {
			t.Fatalf("ExpectedDigest 空白的 merge 卡只应渲染 rework（merge 需 ExpectedDigest）：%+v", got)
		}
		// Merge.CandidateSHA 空白：rework/merge 都不显示。
		card = m3P4d2MergeReworkCard()
		card.Merge.CandidateSHA = ""
		if got := m3CardRenderActions(card); len(got) != 0 {
			t.Fatalf("缺候选的 merge 卡不得渲染 merge/rework：%+v", got)
		}
	})

	t.Run("published and terminal cards are read-only even with enabled rework", func(t *testing.T) {
		// published merge：即使异常 provider 仍标 rework Enabled=true 也不渲染。
		published := m3P4d2MergeReworkCard()
		published.Status = "published"
		published.Merge.Published = true
		published.Merge.MergeCommit = "merge-commit-sha"
		i := m3P4d2ActionIndex(t, &published, "rework")
		published.Actions[i].Enabled = true
		published.Actions[i].DisabledReason = "已发布，不能人工打回"
		if got := m3CardRenderActions(published); len(got) != 0 {
			t.Fatalf("published merge 卡只读，不得渲染任何动作（含 rework）：%+v", got)
		}
		for _, status := range []string{"done", "abandoned"} {
			card := m3P4d2MergeReworkCard()
			card.Status = status
			card.Actions[1].DisabledReason = "工作包已终结，不能人工打回"
			for _, btn := range m3CardRenderActions(card) {
				if btn.Action == "rework" {
					t.Fatalf("merge 卡状态 %q 已终结，不得渲染可点/禁用 rework：%+v", status, card.Actions)
				}
			}
		}
		for _, status := range []string{"passed", "published", "awaiting-acceptance", "done"} {
			card := m3P4d2ApprovalReworkCard()
			card.Status = status
			card.Actions[1].DisabledReason = "approval 已终结，不能人工打回"
			if got := m3CardRenderActions(card); len(got) != 0 {
				t.Fatalf("approval 卡状态 %q 只读，不得渲染 approve/rework：%+v", status, got)
			}
		}
		abandonedApproval := m3P4d2ApprovalReworkCard()
		abandonedApproval.Status = "abandoned"
		abandonedApproval.Actions[1].DisabledReason = "approval 已终结，不能人工打回"
		for _, btn := range m3CardRenderActions(abandonedApproval) {
			if btn.Action == "rework" {
				t.Fatalf("approval 卡状态 abandoned 已终结，不得渲染 rework：%+v", abandonedApproval.Actions)
			}
		}
	})

	t.Run("work auto merge never renders rework clickable", func(t *testing.T) {
		card := m3P4d2MergeReworkCard()
		card.Merge.WorkMode = "auto"
		i := m3P4d2ActionIndex(t, &card, "merge")
		card.Actions[i].Enabled = false
		card.Actions[i].DisabledReason = "work=auto 由引擎自动合并，不提供人工合并"
		// rework 仍异常 Enabled=true，但 work=auto 不是人工打回宿主。
		got := m3CardRenderActions(card)
		if len(got) != 1 || got[0].Action != "merge" || got[0].Enabled {
			t.Fatalf("work=auto 的 merge 卡只能渲染禁用的 merge，不得渲染 rework：%+v", got)
		}
		card.Actions[i].Enabled = true
		card.Actions[i].DisabledReason = ""
		if got := m3CardRenderActions(card); len(got) != 0 {
			t.Fatalf("work=auto 的 merge 卡即使误标 merge/rework Enabled 也不得渲染可点动作：%+v", got)
		}
	})

	t.Run("review question abandon never render rework", func(t *testing.T) {
		// review 卡混入 rework（manual.rework 已接线但 review 非合法宿主）：只渲染唯一非危险 retry。
		review := m3P4dRetryCard()
		review.Actions = append(review.Actions,
			CardButton{Action: m3CardActionRework, Label: m3P4d2ReworkLabel, CommandKind: m3CardCommandKindManualRework, Enabled: true, Dangerous: true})
		got := m3CardRenderActions(review)
		if len(got) != 1 || got[0].Action != "retry" || got[0].Dangerous {
			t.Fatalf("review 卡只渲染唯一非危险 retry，不渲染 rework：%+v", got)
		}
		reviewOnlyRework := m3P4dRetryCard()
		reviewOnlyRework.Actions = []CardButton{{Action: m3CardActionRework, Label: m3P4d2ReworkLabel, CommandKind: m3CardCommandKindManualRework, Enabled: true, Dangerous: true}}
		if got := m3CardRenderActions(reviewOnlyRework); len(got) != 0 {
			t.Fatalf("review 卡只有 rework 动作时也不得渲染：%+v", got)
		}
		// question 卡混入 rework：不渲染任何按钮（answer 由提交控件承载）。
		question := m3P4bQuestionCard()
		question.Actions = append(question.Actions,
			CardButton{Action: m3CardActionRework, Label: m3P4d2ReworkLabel, CommandKind: m3CardCommandKindManualRework, Enabled: true, Dangerous: true})
		if got := m3CardRenderActions(question); len(got) != 0 {
			t.Fatalf("question 卡不得渲染 rework：%+v", got)
		}
		// abandon 卡混入 rework：只渲染 abandon。
		abandon := m3P4bAbandonCard()
		abandon.Actions = append(abandon.Actions,
			CardButton{Action: m3CardActionRework, Label: m3P4d2ReworkLabel, CommandKind: m3CardCommandKindManualRework, Enabled: true, Dangerous: true})
		got = m3CardRenderActions(abandon)
		if len(got) != 1 || got[0].Action != "abandon" {
			t.Fatalf("abandon 卡只渲染 abandon，不渲染 rework：%+v", got)
		}
	})

	t.Run("rework independent of merge pending and approve blocker", func(t *testing.T) {
		// merge 尚未登记/ExpectedDigest 为空：merge 禁用，但人工打回仍由 rework 的 Engine claim 决定。
		card := m3P4d2MergeReworkCard()
		card.Merge.Pending = false
		i := m3P4d2ActionIndex(t, &card, "merge")
		card.Actions[i].Enabled = false
		card.Actions[i].DisabledReason = "尚未登记待验收候选"
		got := m3CardRenderActions(card)
		if len(got) != 2 || got[0].Action != "merge" || got[0].Enabled || got[1].Action != "rework" || !got[1].Enabled {
			t.Fatalf("merge 未登记/禁用不得阻断 rework 渲染：%+v", got)
		}
		// approval 有 blocker：approve 禁用，但 rework 仍可启用（人工打回正是处理 blocker 的路径）。
		card = m3P4d2ApprovalReworkCard()
		card.Approval.BlockerBlocked = true
		i = m3P4d2ActionIndex(t, &card, "approve")
		card.Actions[i].Enabled = false
		card.Actions[i].DisabledReason = "人工复核卡存在 blocker/失败分片，人工放行不能覆盖"
		got = m3CardRenderActions(card)
		if len(got) != 2 || got[0].Action != "approve" || got[0].Enabled || got[1].Action != "rework" || !got[1].Enabled {
			t.Fatalf("approve 因 blocker 禁用不得阻断 rework 渲染：%+v", got)
		}
	})
}

// TestM3P4d2ReworkFirstClickOnlyBuildsConfirm 覆盖 rework 首次点击：只建立 pendingConfirm（冻结目标、
// NeedReason/NeedReviewedDiff 等），0 sink；approval 与 merge 两种宿主各自冻结对应绑定；与既有 approve/
// merge 首次点击互不干扰；CardSubmitting 在飞时按顶层 guard 拒绝。
func TestM3P4d2ReworkFirstClickOnlyBuildsConfirm(t *testing.T) {
	t.Run("approval host freezes approval candidate and requires reason only", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.CardAction(card.ID, "rework")
		v := c.View()
		confirm := v.CardConfirm
		if confirm == nil {
			t.Fatalf("rework 首次点击应建立 pendingConfirm：notice=%q", v.Notice)
		}
		if confirm.CardID != card.ID || confirm.Action != "rework" || confirm.CommandKind != "manual.rework" ||
			confirm.Label != m3P4d2ReworkLabel || confirm.Title != card.Title {
			t.Fatalf("rework 确认快照的动作/Kind/Label 不正确：%+v", confirm)
		}
		if confirm.RunID != m3P4d2ApproveRunID || confirm.PackageID != m3P4d2ApprovePkg ||
			confirm.CandidateSHA != m3P4d2ApproveCandidate {
			t.Fatalf("rework 应冻结顶层 RunID/PackageID 与 Approval.CandidateSHA：%+v", confirm)
		}
		if confirm.ExpectedDigest != "" || confirm.WorkMode != "" || confirm.StepID != "" || confirm.MemberID != "" {
			t.Fatalf("approval 宿主的 rework 不应夹带 merge/abandon 目标字段：%+v", confirm)
		}
		if !confirm.ManualOnly {
			t.Fatalf("rework 应冻结 Approval.ManualOnly 供确认区展示：%+v", confirm)
		}
		if !confirm.NeedReason || confirm.Reason != "" {
			t.Fatalf("rework 确认原因初始为空且必填：%+v", confirm)
		}
		if confirm.NeedReviewedDiff || confirm.ReviewedDiff {
			t.Fatalf("manual.rework 不要求 ReviewedDiff（无需勾选、默认 false）：%+v", confirm)
		}
		if !confirm.Dangerous {
			t.Fatalf("rework 必须是危险动作：%+v", confirm)
		}
		if v.CardSubmitting != nil {
			t.Fatalf("首次点击只建确认，不得进入提交态：%+v", v.CardSubmitting)
		}
		if cmds := f.commandCopies(); len(cmds) != 0 {
			t.Fatalf("首次点击 rework 不得发送任何命令：%+v", cmds)
		}
		if got := m3TestViewCard(t, v, card.ID); !reflect.DeepEqual(got, card) {
			t.Fatalf("首次点击不得本地改卡：got=%+v want=%+v", got, card)
		}
		// 取消不发、不残留。
		c.CancelCardConfirm()
		if v := c.View(); v.CardConfirm != nil || len(f.commandCopies()) != 0 {
			t.Fatalf("取消确认后应清空且 0 sink：confirm=%+v cmds=%+v", v.CardConfirm, f.commandCopies())
		}
	})

	t.Run("merge host freezes merge candidate digest and mode for display", func(t *testing.T) {
		card := m3P4d2MergeReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.CardAction(card.ID, "rework")
		confirm := c.View().CardConfirm
		if confirm == nil {
			t.Fatalf("merge 宿主 rework 首次点击应建立确认：notice=%q", c.View().Notice)
		}
		if confirm.Action != "rework" || confirm.CommandKind != "manual.rework" ||
			confirm.RunID != m3P4d2ApproveRunID || confirm.PackageID != m3P4d2MergePkg ||
			confirm.CandidateSHA != m3P4d2MergeCandidate {
			t.Fatalf("merge 宿主 rework 应冻结顶层 RunID/PackageID 与 Merge.CandidateSHA：%+v", confirm)
		}
		if confirm.ExpectedDigest != m3P4d2MergeDigest || !confirm.ManualOnly || confirm.WorkMode != "manual" {
			t.Fatalf("merge 宿主 rework 应冻结 ExpectedDigest/ManualOnly/WorkMode 供重核展示：%+v", confirm)
		}
		if !confirm.NeedReason || confirm.NeedReviewedDiff || confirm.ReviewedDiff || !confirm.Dangerous {
			t.Fatalf("merge 宿主 rework 需原因、不需 ReviewedDiff、属危险动作：%+v", confirm)
		}
		if len(f.commandCopies()) != 0 || c.View().CardSubmitting != nil {
			t.Fatalf("merge 宿主 rework 首次点击不得发送/提交：cmds=%+v submitting=%+v", f.commandCopies(), c.View().CardSubmitting)
		}
	})

	t.Run("clicking peer actions switches pending confirm without sending", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)

		c.CardAction(card.ID, "approve")
		if cf := c.View().CardConfirm; cf == nil || cf.Action != "approve" || !cf.NeedReviewedDiff || !cf.NeedReason || cf.CommandKind != "manual.approve" {
			t.Fatalf("approve 首次点击应建立 approve 确认（需 ReviewedDiff）：%+v", cf)
		}
		// 不取消直接点击 rework：应替换为 rework 确认；旧 ReviewedDiff 不污染 rework。
		c.SetReviewedDiff(true)
		c.SetConfirmReason("approve 原因")
		c.CardAction(card.ID, "rework")
		if cf := c.View().CardConfirm; cf == nil || cf.Action != "rework" || cf.CommandKind != "manual.rework" ||
			cf.ReviewedDiff || cf.NeedReviewedDiff || cf.Reason != "" {
			t.Fatalf("点击 rework 应替换为 rework 确认且不继承 approve 的 ReviewedDiff/Reason：%+v", cf)
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("切换待确认动作不得发送任何命令：%+v", f.commandCopies())
		}
		// 再点击 approve：切回 approve 确认（NeedReviewedDiff=true，ReviewedDiff 重新默认 false）。
		c.CardAction(card.ID, "approve")
		if cf := c.View().CardConfirm; cf == nil || cf.Action != "approve" || !cf.NeedReviewedDiff || cf.ReviewedDiff || cf.Reason != "" {
			t.Fatalf("再点击 approve 应建立干净的 approve 确认：%+v", cf)
		}
	})

	t.Run("merge peer click still builds merge confirm", func(t *testing.T) {
		card := m3P4d2MergeReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.CardAction(card.ID, "merge")
		cf := c.View().CardConfirm
		if cf == nil || cf.Action != "merge" || cf.CommandKind != "package.merge" ||
			cf.CandidateSHA != m3P4d2MergeCandidate || cf.ExpectedDigest != m3P4d2MergeDigest ||
			cf.NeedReviewedDiff || !cf.NeedReason {
			t.Fatalf("merge 首次点击应建立既有 merge 确认（不因 rework 共存而改变）：%+v", cf)
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("merge 首次点击不得发送：%+v", f.commandCopies())
		}
	})

	t.Run("rework rejected while a dangerous submit is in flight", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		actions := defaultM3Actions(c, M3Actions{})
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
			if cmd.Kind == "manual.approve" {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
			}
			return CardCommandResult{CommandID: cmd.ID, Accepted: true}, nil
		})
		c.CardAction(card.ID, "approve")
		c.SetConfirmReason("正在提交的 approve")
		c.SetReviewedDiff(true)
		if !actions.ConfirmCardAction(card.ID, "approve") {
			t.Fatalf("前置：默认层 approve 应启动异步提交：notice=%q", c.View().Notice)
		}
		m3P4cWaitEntered(t, entered)
		c.CardAction(card.ID, "rework")
		v := c.View()
		if !strings.Contains(v.Notice, "正在提交") || !strings.Contains(v.Notice, "合并") || strings.Contains(v.Notice, "人工打回") {
			t.Fatalf("approve 在飞时 CardAction(rework) 被拒应 Notice 实际在飞的合并等待文案（不能误称人工打回）：%q", v.Notice)
		}
		if v.CardConfirm == nil || v.CardConfirm.Action != "approve" || v.CardConfirm.Reason != "正在提交的 approve" {
			t.Fatalf("提交中点击 rework 被拒不得破坏原 approve pendingConfirm：%+v", v.CardConfirm)
		}
		if got := len(f.commandCopies()); got != 1 {
			t.Fatalf("提交中点击 rework 不得新增 sink 调用：%d", got)
		}
		close(release)
		v = m3P4cWaitSubmittingDone(t, c)
		if v.CardSubmitting != nil || v.CardConfirm != nil || v.Notice != "" {
			t.Fatalf("异步 approve 完成后应清提交态/确认/Notice：submitting=%+v confirm=%+v notice=%q", v.CardSubmitting, v.CardConfirm, v.Notice)
		}
		// 提交完成后 rework 可正常建立确认（不发送）。
		c.CardAction(card.ID, "rework")
		if cf := c.View().CardConfirm; cf == nil || cf.Action != "rework" {
			t.Fatalf("异步提交完成后 rework 应可建立确认：%+v", cf)
		}
		if got := len(f.commandCopies()); got != 1 {
			t.Fatalf("提交完成后建 rework 确认不得自动发送：%d", got)
		}
	})
}

// TestM3P4d2ReworkConfirmExactPayloadAndStableActionID 覆盖 rework 确认的精确 6 键 payload、稳定
// actionID、同内容同 ID / 改绑定换 ID；同时验证 ReviewedDiff 不参与 manual.rework 的授权/payload/ID，
// 以及 review retry 仍走独立非危险直发路径。
func TestM3P4d2ReworkConfirmExactPayloadAndStableActionID(t *testing.T) {
	const reason = "  人工打回：请修复 AC-1 失败项\n第二行原文  "

	t.Run("approval host confirm sends exact six-key payload once", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.mu.Lock()
		c.notice = "旧的本地 Notice"
		c.mu.Unlock()

		c.CardAction(card.ID, "rework")
		c.SetConfirmReason(reason) // 不调用 SetReviewedDiff：manual.rework 不要求勾选
		if confirm := c.View().CardConfirm; confirm == nil || confirm.ReviewedDiff || confirm.NeedReviewedDiff || confirm.Reason != reason {
			t.Fatalf("前置：rework 确认应无需 ReviewedDiff 且保留原因原文：%+v", confirm)
		}
		if !c.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("合法 rework 确认应发送成功：notice=%q", c.View().Notice)
		}
		v := c.View()
		if v.CardConfirm != nil || v.CardSubmitting != nil || v.Notice != "" {
			t.Fatalf("成功后应清确认与 Notice、无提交态：confirm=%+v submitting=%+v notice=%q", v.CardConfirm, v.CardSubmitting, v.Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("一次确认应恰好发送 1 条 manual.rework：%+v", cmds)
		}
		m3P4d2CheckReworkPayload(t, cmds[0], m3P4d2ApproveRunID, m3P4d2ApprovePkg, m3P4d2ApproveCandidate, reason)
		wantID := m3CardActionID("manual.rework", m3P4d2ApproveRunID, m3P4d2ApproveCardID,
			m3P4d2ApprovePkg, m3P4d2ApproveCandidate, "confirmed=true", "actor=local-user", reason)
		if cmds[0].ID != wantID || !strings.HasPrefix(wantID, "wb-card-manual.rework-") {
			t.Fatalf("actionID 应为稳定公式（覆盖 kind/RunID/CardID/PackageID/CandidateSHA/confirmed/actor/Reason）：got=%q want=%q", cmds[0].ID, wantID)
		}
		// 成功不本地改卡、不写 feed/旧 Submit、不本地伪造 PendingManualRework/状态。
		if got := m3TestViewCard(t, v, card.ID); !reflect.DeepEqual(got, card) {
			t.Fatalf("rework 成功不得本地改卡：got=%+v want=%+v", got, card)
		}
		if len(v.Bubbles) != 0 || len(f.cmds) != 0 {
			t.Fatalf("rework 成功不得写 feed/走旧 Submit：bubbles=%+v submit=%+v", v.Bubbles, f.cmds)
		}

		// 同绑定同内容再次确认（provider 尚未刷新仍 enabled）：同 actionID 同 payload（fake 记录两次，
		// 真实 Engine 由 ledger 幂等）。
		c.CardAction(card.ID, "rework")
		c.SetConfirmReason(reason)
		if !c.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("同内容再次确认应成功：%q", c.View().Notice)
		}
		cmds = f.commandCopies()
		if len(cmds) != 2 || cmds[1].ID != cmds[0].ID || !bytesEqualJSON(cmds[1].Payload, cmds[0].Payload) {
			t.Fatalf("同绑定同内容重复确认应使用同一 actionID 与 payload：%+v", cmds)
		}

		// 改原因原文（空白差异也算授权内容变化）：换新 ID、payload 使用新原文。
		newReason := "人工打回：请修复 AC-1 失败项\n第二行原文  " // 去掉首尾空白
		c.CardAction(card.ID, "rework")
		c.SetConfirmReason(newReason)
		if !c.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("改原因后确认应成功：%q", c.View().Notice)
		}
		cmds = f.commandCopies()
		if len(cmds) != 3 || cmds[2].ID == cmds[0].ID {
			t.Fatalf("原因原文变化应换新 actionID：%+v", cmds)
		}
		m3P4d2CheckReworkPayload(t, cmds[2], m3P4d2ApproveRunID, m3P4d2ApprovePkg, m3P4d2ApproveCandidate, newReason)
	})

	t.Run("merge host confirm binds merge candidate and sends exact six keys", func(t *testing.T) {
		card := m3P4d2MergeReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.CardAction(card.ID, "rework")
		c.SetConfirmReason(reason)
		if !c.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("merge 宿主 rework 合法确认应成功：notice=%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("应恰发送 1 条命令：%+v", cmds)
		}
		m3P4d2CheckReworkPayload(t, cmds[0], m3P4d2ApproveRunID, m3P4d2MergePkg, m3P4d2MergeCandidate, reason)
		// payload 不得夹带 merge 的 expectedDigest/stepId/reviewedDiff 等无关键。
		raw := m3P4cPayloadObject(t, cmds[0].Payload, "runId", "packageId", "candidateSha", "confirmed", "reason", "actor")
		for _, banned := range []string{"expectedDigest", "reviewedDiff", "stepId"} {
			if _, ok := raw[banned]; ok {
				t.Fatalf("manual.rework payload 不得包含 %q：%s", banned, cmds[0].Payload)
			}
		}
		wantID := m3CardActionID("manual.rework", m3P4d2ApproveRunID, m3P4d2MergeCardID,
			m3P4d2MergePkg, m3P4d2MergeCandidate, "confirmed=true", "actor=local-user", reason)
		if cmds[0].ID != wantID {
			t.Fatalf("merge 宿主 actionID 应以 Merge.CandidateSHA 等绑定生成：got=%q want=%q", cmds[0].ID, wantID)
		}
		if got := m3TestViewCard(t, c.View(), card.ID); !reflect.DeepEqual(got, card) {
			t.Fatalf("merge 宿主 rework 成功不得本地改卡（Published/Pending 等保持 provider 值）：got=%+v want=%+v", got, card)
		}
		// 改 Merge.CandidateSHA 后（新视图、新确认）应换新 actionID 与 payload 候选。
		changed := m3P4d2MergeReworkCard()
		changed.Merge.CandidateSHA = "cand-p4d2-merge-CHANGED"
		f.setCardsFor("s1", []CardView{changed})
		c.CardAction(changed.ID, "rework")
		c.SetConfirmReason(reason)
		if !c.ConfirmCardAction(changed.ID, "rework") {
			t.Fatalf("新候选 rework 确认应成功：%q", c.View().Notice)
		}
		cmds = f.commandCopies()
		if len(cmds) != 2 || cmds[1].ID == cmds[0].ID {
			t.Fatalf("候选绑定变化应换新 actionID：%+v", cmds)
		}
		m3P4d2CheckReworkPayload(t, cmds[1], m3P4d2ApproveRunID, m3P4d2MergePkg, "cand-p4d2-merge-CHANGED", reason)
	})

	t.Run("actionID covers bindings and ignores non-payload display/ReviewedDiff", func(t *testing.T) {
		base := CardConfirmView{
			CardID: m3P4d2ApproveCardID, RunID: m3P4d2ApproveRunID, PackageID: m3P4d2ApprovePkg,
			CandidateSHA: m3P4d2ApproveCandidate, Reason: reason,
			ExpectedDigest: "digest-display-only", ManualOnly: true, WorkMode: "manual", ReviewedDiff: true,
		}
		id := m3ManualReworkActionID(base)
		want := m3CardActionID("manual.rework", base.RunID, base.CardID, base.PackageID, base.CandidateSHA,
			"confirmed=true", "actor=local-user", base.Reason)
		if id != want || !strings.HasPrefix(id, "wb-card-manual.rework-") {
			t.Fatalf("m3ManualReworkActionID 公式不符：got=%q want=%q", id, want)
		}
		if again := m3ManualReworkActionID(base); again != id {
			t.Fatalf("同内容 actionID 必须稳定（无时间/随机）：%q / %q", id, again)
		}
		for name, edit := range map[string]func(*CardConfirmView){
			"run":       func(c *CardConfirmView) { c.RunID = "run-other" },
			"card":      func(c *CardConfirmView) { c.CardID = "card-other" },
			"package":   func(c *CardConfirmView) { c.PackageID = "pkg-other" },
			"candidate": func(c *CardConfirmView) { c.CandidateSHA = "cand-other" },
			"reason":    func(c *CardConfirmView) { c.Reason = "other reason" },
		} {
			cp := base
			edit(&cp)
			if got := m3ManualReworkActionID(cp); got == id {
				t.Fatalf("actionID 未覆盖授权绑定 %s（应换新 ID）：%q", name, got)
			}
		}
		// 非 payload/非授权展示字段不参与 actionID（ExpectedDigest 不进 payload；ReviewedDiff 不发送）。
		display := base
		display.Label = "另一文案"
		display.CommandKind = "whatever"
		display.ReviewedDiff = false
		display.ExpectedDigest = "digest-other"
		display.ManualOnly = false
		display.WorkMode = "auto"
		if got := m3ManualReworkActionID(display); got != id {
			t.Fatalf("actionID 不应包含 Label/CommandKind/ReviewedDiff/ExpectedDigest/ManualOnly/WorkMode：got=%q want=%q", got, id)
		}
		// 常量 confirmed/actor 实际参与摘要：替换任一常量应得到不同 ID。
		if other := m3CardActionID("manual.rework", base.RunID, base.CardID, base.PackageID, base.CandidateSHA,
			"confirmed=false", "actor=local-user", base.Reason); other == id {
			t.Fatal("actionID 必须覆盖 confirmed=true 常量")
		}
		if other := m3CardActionID("manual.rework", base.RunID, base.CardID, base.PackageID, base.CandidateSHA,
			"confirmed=true", "actor=other", base.Reason); other == id {
			t.Fatal("actionID 必须覆盖 actor=local-user 常量")
		}
	})

	t.Run("protocol constants and action whitelist", func(t *testing.T) {
		if got, ok := m3CardActionKind("rework"); !ok || got != "manual.rework" {
			t.Fatalf("m3CardActionKind(rework) 应为 manual.rework：got=%q ok=%v", got, ok)
		}
		for _, action := range []string{"manual.rework", "retry", "answer", "unknown", ""} {
			if got, ok := m3CardActionKind(action); ok {
				t.Fatalf("动作 %q 不应在白名单内（got=%q）", action, got)
			}
		}
		if m3CardActionLabel("rework") != "人工打回" || m3CardConfirmPrefix("rework") != "确认人工打回" {
			t.Fatalf("rework 文案不对：label=%q prefix=%q", m3CardActionLabel("rework"), m3CardConfirmPrefix("rework"))
		}
		if m3CardSubmittingTextFor("rework") == m3CardSubmittingText || !strings.Contains(m3CardSubmittingTextFor("rework"), "人工打回") {
			t.Fatalf("rework 异步提交文案应说明等待人工打回结果，不能误称合并：%q", m3CardSubmittingTextFor("rework"))
		}
		if m3CardSubmittingTextFor("approve") != m3CardSubmittingText || m3CardSubmittingTextFor("merge") != m3CardSubmittingText {
			t.Fatalf("approve/merge 异步提交文案必须保持既有合并等待文案：%q/%q", m3CardSubmittingTextFor("approve"), m3CardSubmittingTextFor("merge"))
		}
	})
}

// TestM3P4d2ReworkConfirmReasonValidationAndReviewedDiffIndependence 覆盖确认前必填原因/取消/输入
// 变化重校验，以及 rework 与 approve 的 ReviewedDiff 互不误伤：
//   - 缺原因/空白原因/取消 → 不发送、保留确认与输入；
//   - rework 无论 ReviewedDiff=false/true 都能确认且 payload/ID 不受它影响；merge 宿主的 ReviewedDiff=false
//     也不阻断 rework；
//   - 共存 approval 卡上的 approve 仍必须 ReviewedDiff=true，未被 rework 的宽松规则削弱。
func TestM3P4d2ReworkConfirmReasonValidationAndReviewedDiffIndependence(t *testing.T) {
	const reason = "人工打回原因原文"

	t.Run("missing blank reason and cancel never send", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.CardAction(card.ID, "rework")
		if c.ConfirmCardAction(card.ID, "rework") {
			t.Fatal("缺原因时确认必须失败")
		}
		v := c.View()
		if !strings.Contains(v.Notice, "原因必填") || v.CardConfirm == nil || v.CardConfirm.Action != "rework" || v.CardConfirm.Reason != "" {
			t.Fatalf("缺原因应 Notice 并保留空原因确认：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("缺原因不得调用 sink：%+v", f.commandCopies())
		}
		c.SetConfirmReason("   \t \n ")
		if c.ConfirmCardAction(card.ID, "rework") {
			t.Fatal("纯空白原因时确认必须失败")
		}
		v = c.View()
		if !strings.Contains(v.Notice, "原因必填") || v.CardConfirm == nil || v.CardConfirm.Reason != "   \t \n " {
			t.Fatalf("空白原因应拒绝且保留输入原文：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("空白原因不得调用 sink：%+v", f.commandCopies())
		}
		// 取消：清确认、不发送；之后 Confirm 失败且不发送。
		c.CancelCardConfirm()
		if v := c.View(); v.CardConfirm != nil {
			t.Fatalf("取消后应清确认：%+v", v.CardConfirm)
		}
		if c.ConfirmCardAction(card.ID, "rework") || !strings.Contains(c.View().Notice, "没有待确认") {
			t.Fatalf("取消后 Confirm 必须失败并 Notice 无待确认：notice=%q", c.View().Notice)
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("取消后 Confirm 不得调用 sink：%+v", f.commandCopies())
		}
	})

	t.Run("valid reason after validation failure succeeds", func(t *testing.T) {
		card := m3P4d2MergeReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.CardAction(card.ID, "rework")
		if c.ConfirmCardAction(card.ID, "rework") {
			t.Fatal("缺原因首次确认应失败")
		}
		c.SetConfirmReason(reason)
		if !c.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("补上原因后确认应成功：%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("补原因后应恰发送 1 条：%+v", cmds)
		}
		m3P4d2CheckReworkPayload(t, cmds[0], m3P4d2ApproveRunID, m3P4d2MergePkg, m3P4d2MergeCandidate, reason)
	})

	t.Run("rework accepts ReviewedDiff false on both hosts", func(t *testing.T) {
		for name, card := range map[string]CardView{"approval": m3P4d2ApprovalReworkCard(), "merge": m3P4d2MergeReworkCard()} {
			f := newM3P4bFake(card)
			c := NewM3Controller(f)
			c.CardAction(card.ID, "rework")
			c.SetConfirmReason(reason)
			if cf := c.View().CardConfirm; cf == nil || cf.ReviewedDiff || cf.NeedReviewedDiff {
				t.Fatalf("%s: 前置 rework 确认 ReviewedDiff 必须 false 且不要求：%+v", name, cf)
			}
			if !c.ConfirmCardAction(card.ID, "rework") {
				t.Fatalf("%s: ReviewedDiff=false 不得阻断 rework：%q", name, c.View().Notice)
			}
			cmds := f.commandCopies()
			if len(cmds) != 1 {
				t.Fatalf("%s: 应发送 1 条：%+v", name, cmds)
			}
			raw := m3P4cPayloadObject(t, cmds[0].Payload, "runId", "packageId", "candidateSha", "confirmed", "reason", "actor")
			if _, ok := raw["reviewedDiff"]; ok {
				t.Fatalf("%s: manual.rework payload 不得包含 reviewedDiff：%s", name, cmds[0].Payload)
			}
			wantCandidate := m3P4d2ApproveCandidate
			if name == "merge" {
				wantCandidate = m3P4d2MergeCandidate
			}
			wantID := m3ManualReworkActionID(CardConfirmView{
				CardID: card.ID, RunID: card.RunID, PackageID: card.PackageID, CandidateSHA: wantCandidate, Reason: reason,
			})
			if cmds[0].ID != wantID {
				t.Fatalf("%s: ReviewedDiff=false 的 rework actionID 应仍按授权绑定/原因生成：got=%q want=%q", name, cmds[0].ID, wantID)
			}
		}
	})

	t.Run("rework ignores reviewed diff changes before send", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.CardAction(card.ID, "rework")
		c.SetConfirmReason(reason)
		before := m3ManualReworkActionID(CardConfirmView{
			CardID: card.ID, RunID: m3P4d2ApproveRunID, PackageID: m3P4d2ApprovePkg, CandidateSHA: m3P4d2ApproveCandidate, Reason: reason,
		})
		f.setCardsHook(func() {
			f.setCardsHook(nil)
			c.SetReviewedDiff(true)
		})
		if !c.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("ReviewedDiff 变化不应阻断 rework：%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 || cmds[0].ID != before {
			t.Fatalf("ReviewedDiff 不得改变 rework actionID：cmds=%+v want=%q", cmds, before)
		}
		raw := m3P4cPayloadObject(t, cmds[0].Payload, "runId", "packageId", "candidateSha", "confirmed", "reason", "actor")
		if _, ok := raw["reviewedDiff"]; ok {
			t.Fatalf("ReviewedDiff=true 时 payload 也不得包含 reviewedDiff：%s", cmds[0].Payload)
		}
	})

	t.Run("rework reason changed before send is rejected and retried with new reason", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.CardAction(card.ID, "rework")
		c.SetConfirmReason(reason)
		newReason := "确认期间改成了新的人工打回原因"
		f.setCardsHook(func() {
			f.setCardsHook(nil)
			c.SetConfirmReason(newReason)
		})
		if c.ConfirmCardAction(card.ID, "rework") {
			t.Fatal("原因在发送前变化必须拒绝发送旧快照")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("原因变化重校验失败不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if v.CardConfirm == nil || v.CardConfirm.Reason != newReason || !strings.Contains(v.Notice, "确认输入已变化") {
			t.Fatalf("应保留确认与最新原因并 Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		if !c.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("按最新原因重试应成功：%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("重试成功应恰发送 1 条：%d", len(cmds))
		}
		m3P4d2CheckReworkPayload(t, cmds[0], m3P4d2ApproveRunID, m3P4d2ApprovePkg, m3P4d2ApproveCandidate, newReason)
		wantID := m3ManualReworkActionID(CardConfirmView{
			CardID: card.ID, RunID: m3P4d2ApproveRunID, PackageID: m3P4d2ApprovePkg,
			CandidateSHA: m3P4d2ApproveCandidate, Reason: newReason,
		})
		if cmds[0].ID != wantID {
			t.Fatalf("actionID 应按最新原因生成：got=%q want=%q", cmds[0].ID, wantID)
		}
	})

	t.Run("cancel before send is rejected and not sent", func(t *testing.T) {
		card := m3P4d2MergeReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.CardAction(card.ID, "rework")
		c.SetConfirmReason(reason)
		f.setCardsHook(func() {
			f.setCardsHook(nil)
			c.CancelCardConfirm()
		})
		if c.ConfirmCardAction(card.ID, "rework") {
			t.Fatal("确认在发送前被取消时必须拒绝发送")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("取消后不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if v.CardConfirm != nil || !strings.Contains(v.Notice, "确认输入已变化或已取消") {
			t.Fatalf("取消后应清确认并 Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
	})

	t.Run("coexisting approve still requires ReviewedDiff", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.CardAction(card.ID, "approve")
		c.SetConfirmReason("人工复核放行原因")
		if c.ConfirmCardAction(card.ID, "approve") {
			t.Fatal("未勾选 ReviewedDiff 的 approve 必须被拒绝（rework 共存不得削弱）")
		}
		v := c.View()
		if !strings.Contains(v.Notice, "必须勾选已复核差异") || v.CardConfirm == nil || v.CardConfirm.Action != "approve" ||
			v.CardConfirm.ReviewedDiff || v.CardConfirm.Reason != "人工复核放行原因" {
			t.Fatalf("approve 缺 ReviewedDiff 应拒绝并保留确认/原因：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("approve 缺 ReviewedDiff 不得调用 sink：%+v", f.commandCopies())
		}
		c.SetReviewedDiff(true)
		if !c.ConfirmCardAction(card.ID, "approve") {
			t.Fatalf("勾选 ReviewedDiff 后 approve 应成功：%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("approve 成功应发送 1 条：%+v", cmds)
		}
		// approve 的 payload 精确 6 键（无 runId）保持 P4c 契约不变。
		m3P4cPayloadObject(t, cmds[0].Payload, "packageId", "candidateSha", "reviewedDiff", "confirmed", "reason", "actor")
		if cmds[0].ID != m3ManualApproveActionID(CardConfirmView{
			CardID: card.ID, RunID: m3P4d2ApproveRunID, PackageID: m3P4d2ApprovePkg,
			CandidateSHA: m3P4d2ApproveCandidate, Reason: "人工复核放行原因", ReviewedDiff: true,
		}) {
			t.Fatalf("approve actionID 应保持 P4c 公式：got=%q", cmds[0].ID)
		}
		// 之后同一卡上的 rework 确认仍独立可用（ReviewedDiff 不参与）。
		c.CardAction(card.ID, "rework")
		c.SetConfirmReason("随后的人工打回原因")
		if !c.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("approve 成功后 rework 仍应可确认：%q", c.View().Notice)
		}
		cmds = f.commandCopies()
		if len(cmds) != 2 || cmds[1].Kind != "manual.rework" {
			t.Fatalf("第二条应为 manual.rework：%+v", cmds)
		}
		m3P4d2CheckReworkPayload(t, cmds[1], m3P4d2ApproveRunID, m3P4d2ApprovePkg, m3P4d2ApproveCandidate, "随后的人工打回原因")
	})
}

// TestM3P4d2ReworkConfirmTargetLinesAndSignals 锁定 rework 确认区的目标摘要与信号 retain：
//   - approval 宿主展示 RunID/PackageID/CandidateSHA 与「人工打回需原因、无需 ReviewedDiff」提示，不显示
//     merge 专属的 ExpectedDigest/WorkMode；
//   - merge 宿主额外展示冻结的 ExpectedDigest/ManualOnly/WorkMode；
//   - m3CardSignals.retain 只保留当前 rework 确认的信号（该卡该动作），丢弃之前的 approve 确认信号，
//     不误保留/误清其它卡。
func TestM3P4d2ReworkConfirmTargetLinesAndSignals(t *testing.T) {
	t.Run("approval host target lines show rework binding and no ReviewedDiff requirement", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.CardAction(card.ID, "rework")
		confirm := c.View().CardConfirm
		if confirm == nil {
			t.Fatalf("前置：rework 确认未建立：%q", c.View().Notice)
		}
		text := strings.Join(m3CardConfirmTargetLines(*confirm), "\n")
		for _, want := range []string{
			"目标卡片：" + card.Title,
			"RunID：" + m3P4d2ApproveRunID,
			"PackageID：" + m3P4d2ApprovePkg,
			"CandidateSHA：" + m3P4d2ApproveCandidate,
			"人工打回", "按原文提交", "无需勾选 ReviewedDiff",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("rework 确认目标摘要应含 %q：\n%s", want, text)
			}
		}
		for _, banned := range []string{"ExpectedDigest", "WorkMode", "必须勾选「我已复核差异」"} {
			if strings.Contains(text, banned) {
				t.Fatalf("approval 宿主 rework 摘要不应含 %q：\n%s", banned, text)
			}
		}
		if confirm.NeedReviewedDiff || confirm.ReviewedDiff {
			t.Fatalf("approval 宿主 rework 也不得要求 ReviewedDiff：%+v", confirm)
		}
		// 同卡切换到 approve 确认时，摘要仍要求 ReviewedDiff（未被 rework 的摘要替换/削弱）。
		c.CardAction(card.ID, "approve")
		approveConfirm := c.View().CardConfirm
		if approveConfirm == nil || approveConfirm.Action != "approve" {
			t.Fatalf("前置：approve 确认未建立：%+v", approveConfirm)
		}
		approveText := strings.Join(m3CardConfirmTargetLines(*approveConfirm), "\n")
		if !strings.Contains(approveText, "必须勾选「我已复核差异」") || strings.Contains(approveText, "无需勾选 ReviewedDiff") {
			t.Fatalf("approve 确认摘要必须保持 ReviewedDiff 必选提示、不混入 rework 提示：\n%s", approveText)
		}
	})

	t.Run("merge host target lines show frozen digest manualonly workmode", func(t *testing.T) {
		card := m3P4d2MergeReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.CardAction(card.ID, "rework")
		confirm := c.View().CardConfirm
		if confirm == nil {
			t.Fatalf("前置：rework 确认未建立：%q", c.View().Notice)
		}
		text := strings.Join(m3CardConfirmTargetLines(*confirm), "\n")
		for _, want := range []string{
			"RunID：" + m3P4d2ApproveRunID,
			"PackageID：" + m3P4d2MergePkg,
			"CandidateSHA：" + m3P4d2MergeCandidate,
			"ExpectedDigest：" + m3P4d2MergeDigest,
			"ManualOnly：是",
			"WorkMode：manual",
			"人工打回", "无需勾选 ReviewedDiff",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("merge 宿主 rework 确认目标摘要应含 %q：\n%s", want, text)
			}
		}
		if strings.Contains(text, "必须勾选「我已复核差异」") {
			t.Fatalf("merge 宿主 rework 摘要不得要求 ReviewedDiff：\n%s", text)
		}
		// 同卡 merge 确认摘要保持 P4c 原样（显示 digest/manualonly/workmode，无 ReviewedDiff 必选）。
		c.CardAction(card.ID, "merge")
		mergeConfirm := c.View().CardConfirm
		if mergeConfirm == nil || mergeConfirm.Action != "merge" {
			t.Fatalf("前置：merge 确认未建立：%+v", mergeConfirm)
		}
		mergeText := strings.Join(m3CardConfirmTargetLines(*mergeConfirm), "\n")
		if !strings.Contains(mergeText, "ExpectedDigest："+m3P4d2MergeDigest) || strings.Contains(mergeText, "必须勾选「我已复核差异」") {
			t.Fatalf("merge 确认摘要应保持 P4c 语义：\n%s", mergeText)
		}
	})

	t.Run("signals retain current rework confirm only", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		other := m3P4d2MergeReworkCard()
		sigs := newM3CardSignals()
		sigs.confirmReason(card.ID, "approve").Set("旧 approve 原因")
		sigs.reviewedDiff(card.ID, "approve").Set(true)
		sigs.confirmReason(other.ID, "rework").Set("其它卡 rework 原因")
		sigs.confirmReason(card.ID, "rework").Set("当前 rework 原因")
		confirm := &CardConfirmView{CardID: card.ID, Action: "rework", Reason: "当前 rework 原因", NeedReason: true}
		sigs.retain([]CardView{card, other}, confirm)
		key := m3CardSignalKey(card.ID, "rework")
		if _, ok := sigs.confirmReasons[key]; !ok {
			t.Fatal("retain 必须保留当前卡片当前 rework 确认的原因信号")
		}
		if got := sigs.confirmReasons[key].Peek(); got != "当前 rework 原因" {
			t.Fatalf("rework 原因信号值不应被改写：%q", got)
		}
		approveKey := m3CardSignalKey(card.ID, "approve")
		if _, ok := sigs.confirmReasons[approveKey]; ok {
			t.Fatal("retain 应丢弃已不是当前确认动作的 approve 原因信号")
		}
		if _, ok := sigs.reviewedDiffs[approveKey]; ok {
			t.Fatal("retain 应丢弃已不是当前确认动作的 approve ReviewedDiff 信号")
		}
		if _, ok := sigs.confirmReasons[m3CardSignalKey(other.ID, "rework")]; ok {
			t.Fatal("retain 只保留当前 pendingConfirm 的卡/动作信号，应丢弃其它卡")
		}
		if len(sigs.reviewedDiffs) != 0 {
			t.Fatalf("rework 确认不保留任何 ReviewedDiff 信号：%+v", sigs.reviewedDiffs)
		}
	})
}

// TestM3P4d2ReworkConfirmRevalidatesLatestView 覆盖确认期间最新 View 变化：禁用/卡消失/换候选/换包/
// 换 RunID/换 ExpectedDigest/发布/终结/缺负载/WorkMode 变化 → 拒绝发送、Notice 真实原因、保留确认
// 与输入、0 sink；恢复后可同 ID 成功。并验证 rework 独立于 merge 的 Pending/approve 的 blocker。
func TestM3P4d2ReworkConfirmRevalidatesLatestView(t *testing.T) {
	const reason = "人工打回确认原因原文"

	type revalidateCase struct {
		name     string
		host     string // "approval" / "merge"
		edit     func(*CardView)
		wantText string
	}
	disableRework := func(c *CardView, reason string) {
		i := m3P4d2ActionIndex(t, c, "rework")
		c.Actions[i].Enabled = false
		c.Actions[i].DisabledReason = reason
	}
	cases := []revalidateCase{
		// approval 宿主
		{"approval rework disabled with real reason", "approval", func(c *CardView) {
			disableRework(c, "人工打回暂不可用：等待停证")
		}, "人工打回暂不可用：等待停证"},
		{"approval rework action removed", "approval", func(c *CardView) {
			c.Actions = c.Actions[:1]
		}, "当前卡片没有人工打回动作"},
		{"approval rework wrong command kind", "approval", func(c *CardView) {
			i := m3P4d2ActionIndex(t, c, "rework")
			c.Actions[i].CommandKind = "rework.retry"
		}, "不在 P4d 白名单"},
		{"approval candidate changed", "approval", func(c *CardView) {
			c.Approval.CandidateSHA = "cand-p4d2-approve-CHANGED"
		}, "CandidateSHA 已变化"},
		{"approval candidate blank", "approval", func(c *CardView) {
			c.Approval.CandidateSHA = "   "
		}, "CandidateSHA"},
		{"approval package changed", "approval", func(c *CardView) {
			c.PackageID = "WP-p4d2-approve-CHANGED"
			c.Approval.PackageID = "WP-p4d2-approve-CHANGED"
		}, "PackageID 已变化"},
		{"approval package mismatch", "approval", func(c *CardView) {
			c.Approval.PackageID = "WP-p4d2-approve-OTHER"
		}, "PackageID"},
		{"approval run changed", "approval", func(c *CardView) {
			c.RunID = "run-p4d-2-CHANGED"
		}, "RunID 已变化"},
		{"approval published", "approval", func(c *CardView) {
			c.Status = "published"
			disableRework(c, "已发布，不能人工打回")
		}, "已发布，不能人工打回"},
		{"approval passed is terminal", "approval", func(c *CardView) {
			c.Status = "passed"
			disableRework(c, "已通过，仅只读")
		}, "已通过，仅只读"},
		{"approval awaiting-acceptance is terminal", "approval", func(c *CardView) {
			c.Status = "awaiting-acceptance"
			disableRework(c, "待验收，仅只读")
		}, "待验收，仅只读"},
		{"approval done is terminal", "approval", func(c *CardView) {
			c.Status = "done"
			disableRework(c, "已结束，仅只读")
		}, "已结束，仅只读"},
		{"approval payload missing", "approval", func(c *CardView) {
			c.Approval = nil
		}, "缺少候选详情"},
		{"approval session changed", "approval", func(c *CardView) {
			c.SessionID = "s2"
		}, "不是当前活动会话"},
		// merge 宿主
		{"merge rework disabled with real reason", "merge", func(c *CardView) {
			disableRework(c, "人工打回暂不可用：写域未闭合")
		}, "人工打回暂不可用：写域未闭合"},
		{"merge rework action removed", "merge", func(c *CardView) {
			c.Actions = c.Actions[:1]
		}, "当前卡片没有人工打回动作"},
		{"merge candidate changed", "merge", func(c *CardView) {
			c.Merge.CandidateSHA = "cand-p4d2-merge-CHANGED"
		}, "CandidateSHA 已变化"},
		{"merge candidate blank", "merge", func(c *CardView) {
			c.Merge.CandidateSHA = "  "
		}, "CandidateSHA"},
		{"merge expected digest changed", "merge", func(c *CardView) {
			c.Merge.ExpectedDigest = "digest-p4d2-merge-CHANGED"
		}, "ExpectedDigest 已变化"},
		{"merge published", "merge", func(c *CardView) {
			c.Merge.Published = true
			c.Merge.MergeCommit = "merge-commit-sha"
			c.Status = "published"
			disableRework(c, "已发布，不能人工打回")
		}, "已发布，不能人工打回"},
		{"merge published with enabled mislabel", "merge", func(c *CardView) {
			c.Merge.Published = true
			c.Status = "published"
			i := m3P4d2ActionIndex(t, c, "rework")
			c.Actions[i].Enabled = true
			c.Actions[i].DisabledReason = ""
		}, "已只读"},
		{"merge done is terminal", "merge", func(c *CardView) {
			c.Status = "done"
			disableRework(c, "")
		}, "已只读"},
		{"merge payload missing", "merge", func(c *CardView) {
			c.Merge = nil
		}, "缺少合并详情"},
		{"merge work mode auto", "merge", func(c *CardView) {
			c.Merge.WorkMode = "auto"
		}, "仅 work=manual"},
		{"merge work mode empty", "merge", func(c *CardView) {
			c.Merge.WorkMode = ""
		}, "仅 work=manual"},
		{"merge package mismatch", "merge", func(c *CardView) {
			c.Merge.PackageID = "WP-p4d2-merge-OTHER"
		}, "PackageID"},
		{"merge run changed", "merge", func(c *CardView) {
			c.RunID = "run-p4d-2-CHANGED"
		}, "RunID 已变化"},
		{"merge session changed", "merge", func(c *CardView) {
			c.SessionID = "s2"
		}, "不是当前活动会话"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var base CardView
			if tc.host == "approval" {
				base = m3P4d2ApprovalReworkCard()
			} else {
				base = m3P4d2MergeReworkCard()
			}
			f := newM3P4bFake(base)
			c := NewM3Controller(f)
			c.CardAction(base.ID, "rework")
			c.SetConfirmReason(reason)
			if cf := c.View().CardConfirm; cf == nil || cf.Action != "rework" || cf.Reason != reason {
				t.Fatalf("前置：rework 确认未就绪：%+v", cf)
			}
			mutated := base
			if tc.host == "approval" {
				mutated = m3P4d2ApprovalReworkCard()
			} else {
				mutated = m3P4d2MergeReworkCard()
			}
			tc.edit(&mutated)
			f.setCardsFor("s1", []CardView{mutated})

			if c.ConfirmCardAction(base.ID, "rework") {
				t.Fatalf("最新 View 变化（%s）后确认必须被拒绝发送", tc.name)
			}
			if cmds := f.commandCopies(); len(cmds) != 0 {
				t.Fatalf("被拒确认不得调用 sink：%+v", cmds)
			}
			v := c.View()
			if !strings.Contains(v.Notice, tc.wantText) {
				t.Fatalf("Notice 应包含真实原因 %q：%q", tc.wantText, v.Notice)
			}
			if v.CardConfirm == nil || v.CardConfirm.Action != "rework" || v.CardConfirm.Reason != reason ||
				v.CardConfirm.CandidateSHA == "" || v.CardConfirm.RunID == "" || v.CardConfirm.PackageID == "" {
				t.Fatalf("拒绝后必须保留确认与输入原文（不能清成空）：%+v", v.CardConfirm)
			}
			if got := m3TestViewCard(t, v, base.ID); !reflect.DeepEqual(got, mutated) {
				t.Fatalf("确认被拒不得本地改卡（保持最新 provider 值）：got=%+v want=%+v", got, mutated)
			}

			// 恢复原视图：同一确认可成功，且 actionID 仍按首次冻结/原文生成（同内容幂等）。
			f.setCardsFor("s1", []CardView{base})
			if !c.ConfirmCardAction(base.ID, "rework") {
				t.Fatalf("恢复最新 View 后按原确认重试应成功：%q", c.View().Notice)
			}
			cmds := f.commandCopies()
			if len(cmds) != 1 {
				t.Fatalf("恢复后重试应恰发送 1 条：%+v", cmds)
			}
			wantCandidate := ""
			if tc.host == "approval" {
				wantCandidate = base.Approval.CandidateSHA
			} else {
				wantCandidate = base.Merge.CandidateSHA
			}
			wantID := m3ManualReworkActionID(CardConfirmView{
				CardID: base.ID, RunID: base.RunID, PackageID: base.PackageID,
				CandidateSHA: wantCandidate, Reason: reason,
			})
			if cmds[0].ID != wantID {
				t.Fatalf("恢复后成功应使用首次冻结/原文的稳定 actionID：got=%q want=%q", cmds[0].ID, wantID)
			}
			if v := c.View(); v.CardConfirm != nil || v.Notice != "" {
				t.Fatalf("成功应清确认与 Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
			}
		})
	}

	t.Run("card removed during confirmation retains confirm and sends nothing", func(t *testing.T) {
		base := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(base)
		c := NewM3Controller(f)
		c.CardAction(base.ID, "rework")
		c.SetConfirmReason(reason)
		f.setCardsFor("s1", []CardView{m3P4d2MergeReworkCard()})
		if c.ConfirmCardAction(base.ID, "rework") {
			t.Fatal("卡片消失后确认必须失败")
		}
		v := c.View()
		if !strings.Contains(v.Notice, "已不在当前会话视图") || v.CardConfirm == nil || v.CardConfirm.Reason != reason {
			t.Fatalf("卡片消失应 Notice 并保留确认/输入：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("卡片消失不得调用 sink：%+v", f.commandCopies())
		}
	})

	t.Run("provider error during confirmation retains confirm and sends nothing", func(t *testing.T) {
		base := m3P4d2MergeReworkCard()
		f := newM3P4bFake(base)
		c := NewM3Controller(f)
		c.CardAction(base.ID, "rework")
		c.SetConfirmReason(reason)
		f.setCardsErr(errors.New("卡片源暂时不可用"))
		if c.ConfirmCardAction(base.ID, "rework") {
			t.Fatal("provider 读取失败时确认必须失败")
		}
		v := c.View()
		if !strings.Contains(v.Notice, "卡片源暂时不可用") || v.CardConfirm == nil || v.CardConfirm.Reason != reason {
			t.Fatalf("provider 错误应透传 Notice 并保留确认：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("provider 错误不得调用 sink：%+v", f.commandCopies())
		}
	})

	t.Run("rework independent of merge pending and disabled merge claim", func(t *testing.T) {
		base := m3P4d2MergeReworkCard()
		f := newM3P4bFake(base)
		c := NewM3Controller(f)
		c.CardAction(base.ID, "rework")
		c.SetConfirmReason(reason)
		mutated := m3P4d2MergeReworkCard()
		mutated.Merge.Pending = false // merge 不能合并，但 rework 不依赖 Pending
		i := m3P4d2ActionIndex(t, &mutated, "merge")
		mutated.Actions[i].Enabled = false
		mutated.Actions[i].DisabledReason = "尚未登记待验收候选"
		f.setCardsFor("s1", []CardView{mutated})
		if !c.ConfirmCardAction(base.ID, "rework") {
			t.Fatalf("merge 的 Pending=false/禁用不得阻断 rework 确认：%q", c.View().Notice)
		}
		if cmds := f.commandCopies(); len(cmds) != 1 || cmds[0].Kind != "manual.rework" {
			t.Fatalf("应发送 1 条 manual.rework：%+v", cmds)
		}
	})

	t.Run("rework independent of approve blocker and disabled approve claim", func(t *testing.T) {
		base := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(base)
		c := NewM3Controller(f)
		c.CardAction(base.ID, "rework")
		c.SetConfirmReason(reason)
		mutated := m3P4d2ApprovalReworkCard()
		mutated.Approval.BlockerBlocked = true // approve 不可用，但 rework 仍可打回
		i := m3P4d2ActionIndex(t, &mutated, "approve")
		mutated.Actions[i].Enabled = false
		mutated.Actions[i].DisabledReason = "人工复核卡存在 blocker/失败分片，人工放行不能覆盖"
		f.setCardsFor("s1", []CardView{mutated})
		if !c.ConfirmCardAction(base.ID, "rework") {
			t.Fatalf("approve 的 blocker/禁用不得阻断 rework 确认：%q", c.View().Notice)
		}
		if cmds := f.commandCopies(); len(cmds) != 1 || cmds[0].Kind != "manual.rework" {
			t.Fatalf("应发送 1 条 manual.rework：%+v", cmds)
		}
	})

	t.Run("tampered confirmation snapshot is rejected before sink", func(t *testing.T) {
		type tamperCase struct {
			name     string
			edit     func(*CardConfirmView)
			wantText string
		}
		cases := []tamperCase{
			{"wrong command kind", func(cf *CardConfirmView) { cf.CommandKind = "package.merge" }, "不在 P4d 白名单"},
			{"missing run id", func(cf *CardConfirmView) { cf.RunID = "" }, "缺少 RunID/PackageID/CandidateSHA"},
			{"missing package id", func(cf *CardConfirmView) { cf.PackageID = "" }, "缺少 RunID/PackageID/CandidateSHA"},
			{"missing candidate", func(cf *CardConfirmView) { cf.CandidateSHA = "" }, "缺少 RunID/PackageID/CandidateSHA"},
			{"blank reason", func(cf *CardConfirmView) { cf.Reason = "   " }, "原因必填"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				base := m3P4d2ApprovalReworkCard()
				f := newM3P4bFake(base)
				c := NewM3Controller(f)
				c.CardAction(base.ID, "rework")
				c.SetConfirmReason(reason)
				c.mu.Lock()
				tc.edit(c.pendingConfirm)
				c.mu.Unlock()
				if c.ConfirmCardAction(base.ID, "rework") {
					t.Fatalf("被篡改的快照（%s）必须拒绝", tc.name)
				}
				v := c.View()
				if !strings.Contains(v.Notice, tc.wantText) {
					t.Fatalf("Notice 应包含 %q：%q", tc.wantText, v.Notice)
				}
				if len(f.commandCopies()) != 0 {
					t.Fatalf("被篡改快照不得调用 sink：%+v", f.commandCopies())
				}
				if v.CardConfirm == nil {
					t.Fatalf("拒绝后应保留确认快照供用户查看/取消：%+v", v.CardConfirm)
				}
			})
		}
	})

	t.Run("no sink rejects confirmation without local fake success", func(t *testing.T) {
		base := m3P4d2ApprovalReworkCard()
		inner := newM3P4bFake(base)
		noSink := &m3P4bNoSinkFake{m3CardsTestFake: inner.m3CardsTestFake}
		c := NewM3Controller(noSink)
		c.CardAction(base.ID, "rework")
		c.SetConfirmReason(reason)
		if c.ConfirmCardAction(base.ID, "rework") {
			t.Fatal("无 CardCommandSink 时确认必须失败")
		}
		v := c.View()
		if !strings.Contains(v.Notice, "CardCommandSink") || v.CardConfirm == nil || v.CardConfirm.Reason != reason {
			t.Fatalf("无 sink 应 Notice 缺少能力并保留确认：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		if got := m3TestViewCard(t, v, base.ID); !reflect.DeepEqual(got, base) {
			t.Fatalf("无 sink 被拒不得本地改卡：got=%+v want=%+v", got, base)
		}
	})
}

// TestM3P4d2ReworkFailureKeepsConfirmAndSuccessClears 覆盖回执语义：
//   - err / Accepted=false → Notice 真实 Status/Reason/错误，保留确认与原因输入，不本地改卡/写 feed/旧 Submit；
//   - Accepted=true 或 Duplicate=true（err==nil）→ 只清确认与 Notice，不本地改卡/PendingManualRework/状态；
//   - 失败后同原因重试使用同一 actionID；成功后再次确认同内容仍是同一 ID（fake 记录，Engine ledger 幂等）。
func TestM3P4d2ReworkFailureKeepsConfirmAndSuccessClears(t *testing.T) {
	card := m3P4d2ApprovalReworkCard()
	const reason = "  人工打回失败保留原因原文  "
	f := newM3P4bFake(card)
	c := NewM3Controller(f)
	wantID := m3ManualReworkActionID(CardConfirmView{
		CardID: card.ID, RunID: m3P4d2ApproveRunID, PackageID: m3P4d2ApprovePkg,
		CandidateSHA: m3P4d2ApproveCandidate, Reason: reason,
	})

	c.CardAction(card.ID, "rework")
	c.SetConfirmReason(reason)
	before := m3TestViewCard(t, c.View(), card.ID)

	// Accepted=false 且无 err：Notice 真实 Status/Reason；保留确认与输入原文。
	f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
		return CardCommandResult{CommandID: cmd.ID, Accepted: false, Status: "needs-human", Reason: "人工打回等待停证失败：写域未闭合"}, nil
	})
	if c.ConfirmCardAction(card.ID, "rework") {
		t.Fatal("Accepted=false 的 rework 必须被视为失败")
	}
	v := c.View()
	if v.CardConfirm == nil || v.CardConfirm.Action != "rework" || v.CardConfirm.Reason != reason ||
		v.CardConfirm.CandidateSHA != m3P4d2ApproveCandidate || v.CardConfirm.RunID != m3P4d2ApproveRunID ||
		v.CardConfirm.PackageID != m3P4d2ApprovePkg {
		t.Fatalf("失败必须保留确认与冻结目标/原因输入：%+v", v.CardConfirm)
	}
	for _, want := range []string{"确认人工打回", "needs-human", "写域未闭合"} {
		if !strings.Contains(v.Notice, want) {
			t.Fatalf("Accepted=false 失败 Notice 应含 %q：%q", want, v.Notice)
		}
	}
	if got := m3TestViewCard(t, v, card.ID); !reflect.DeepEqual(got, before) {
		t.Fatalf("rework 失败不得本地改卡：got=%+v want=%+v", got, before)
	}
	cmds := f.commandCopies()
	if len(cmds) != 1 || cmds[0].ID != wantID {
		t.Fatalf("失败前应已按稳定 actionID 发送一次：%+v want=%q", cmds, wantID)
	}
	if len(f.cmds) != 0 || len(v.Bubbles) != 0 {
		t.Fatalf("rework 失败不得走旧 Submit/写 feed：submit=%+v bubbles=%+v", f.cmds, v.Bubbles)
	}

	// err：Notice 保留真实 Status/Reason 与错误链文本；确认/输入仍保留，actionID 不变。
	f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
		return CardCommandResult{CommandID: cmd.ID, Accepted: false, Status: "needs-human", Reason: "停止证据未到"},
			errors.New("engine 内部错误")
	})
	if c.ConfirmCardAction(card.ID, "rework") {
		t.Fatal("err 的 rework 必须被视为失败")
	}
	v = c.View()
	for _, want := range []string{"engine 内部错误", "停止证据未到", "needs-human"} {
		if !strings.Contains(v.Notice, want) {
			t.Fatalf("err 的 rework 失败 Notice 应含 %q：%q", want, v.Notice)
		}
	}
	if v.CardConfirm == nil || v.CardConfirm.Reason != reason || v.CardConfirm.Action != "rework" {
		t.Fatalf("err 失败后仍应保留确认与原因：%+v", v.CardConfirm)
	}
	if got := m3TestViewCard(t, v, card.ID); !reflect.DeepEqual(got, before) {
		t.Fatalf("err 失败不得本地改卡：got=%+v want=%+v", got, before)
	}
	cmds = f.commandCopies()
	if len(cmds) != 2 || cmds[1].ID != cmds[0].ID {
		t.Fatalf("同绑定同原因重试应仍用同一 actionID：%+v", cmds)
	}

	// Accepted=true（无 err）：清确认与 Notice，不本地改卡/不写 feed/不走旧 Submit。
	f.setRespond(nil)
	if !c.ConfirmCardAction(card.ID, "rework") {
		t.Fatalf("恢复真实成功后确认应成功：%q", c.View().Notice)
	}
	v = c.View()
	if v.Notice != "" || v.CardConfirm != nil || v.CardSubmitting != nil {
		t.Fatalf("成功后应清 Notice 且无确认/提交态：notice=%q confirm=%+v submitting=%+v", v.Notice, v.CardConfirm, v.CardSubmitting)
	}
	if got := m3TestViewCard(t, v, card.ID); !reflect.DeepEqual(got, card) {
		t.Fatalf("rework 成功后不得本地改卡（状态/PendingManualRework 等只由 Engine 刷新体现）：got=%+v want=%+v", got, card)
	}
	if len(f.cmds) != 0 || len(v.Bubbles) != 0 {
		t.Fatalf("rework 成功后不得走旧 Submit/写 feed：submit=%+v bubbles=%+v", f.cmds, v.Bubbles)
	}
	cmds = f.commandCopies()
	if len(cmds) != 3 || cmds[2].ID != wantID {
		t.Fatalf("成功重试应仍用同一 actionID：%+v want=%q", cmds, wantID)
	}

	// Duplicate=true、Accepted=false、err==nil：按契约视为成功（Engine 幂等重放），清确认/Notice、不改卡。
	c.CardAction(card.ID, "rework")
	c.SetConfirmReason(reason)
	f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
		return CardCommandResult{CommandID: cmd.ID, Accepted: false, Duplicate: true, Status: "waiting-stop-evidence"}, nil
	})
	if !c.ConfirmCardAction(card.ID, "rework") {
		t.Fatal("Duplicate=true 的幂等重放应视为成功")
	}
	v = c.View()
	if v.Notice != "" || v.CardConfirm != nil || v.CardSubmitting != nil {
		t.Fatalf("Duplicate 成功应清 Notice/确认/提交态：notice=%q confirm=%+v submitting=%+v", v.Notice, v.CardConfirm, v.CardSubmitting)
	}
	if got := m3TestViewCard(t, v, card.ID); !reflect.DeepEqual(got, card) {
		t.Fatalf("Duplicate 成功后不得本地改卡：got=%+v want=%+v", got, card)
	}
	cmds = f.commandCopies()
	if len(cmds) != 4 || cmds[3].ID != wantID {
		t.Fatalf("Duplicate 重试应同 actionID：%+v want=%q", cmds, wantID)
	}
}

// TestM3P4d2ReworkAsyncDefaultLayer 覆盖默认桌面包装层对 manual.rework 的异步二次确认选择：
//   - defaultM3Actions 的 ConfirmCardAction 对 rework 立即返回 true 并启动非渲染 goroutine，不阻塞调用线程；
//   - 提交中 CardSubmitting 含冻结字段/rework 专属等待文案（不误称合并结果）；CardConfirm 仍保留；
//   - 提交中输入冻结（SetConfirmReason/SetReviewedDiff/Cancel 被忽略）、重复 Confirm/CardAction 被拒、0 额外 sink；
//   - 成功后清 CardSubmitting/CardConfirm/Notice，不本地改卡；失败清 CardSubmitting、保留确认+输入并 Notice 真实错误；
//   - 静态前置校验不通过时同步返回 false、不设 CardSubmitting、不发送；
//   - 会话切换隔离：旧 goroutine 完成/失败不得回写新会话或清除新确认。
func TestM3P4d2ReworkAsyncDefaultLayer(t *testing.T) {
	t.Run("async rework freezes inputs and success clears only confirm", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		actions := defaultM3Actions(c, M3Actions{})
		const reason = "  异步人工打回原因原文  "
		c.CardAction(card.ID, "rework")
		c.SetConfirmReason(reason)
		respond, entered, release := m3P4cBlockingResponder(CardCommandResult{Accepted: true})
		f.setRespond(respond)
		defer release()
		if !actions.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("默认层 rework 确认应启动异步提交：notice=%q", c.View().Notice)
		}
		m3P4cWaitEntered(t, entered)
		v := c.View()
		sub := v.CardSubmitting
		if sub == nil {
			t.Fatal("提交中 View().CardSubmitting 必须非空")
		}
		if sub.CardID != card.ID || sub.Action != "rework" || sub.CommandKind != "manual.rework" ||
			sub.RunID != m3P4d2ApproveRunID || sub.PackageID != m3P4d2ApprovePkg ||
			sub.CandidateSHA != m3P4d2ApproveCandidate || sub.Reason != reason || sub.ReviewedDiff {
			t.Fatalf("CardSubmitting 应含冻结的 rework 目标/输入：%+v", *sub)
		}
		if v.CardConfirm == nil || v.CardConfirm.Action != "rework" || v.CardConfirm.Reason != reason {
			t.Fatalf("提交中 CardConfirm 仍应保留：%+v", v.CardConfirm)
		}
		lines := strings.Join(m3CardSubmittingLines(*sub), "\n")
		if !strings.Contains(lines, "正在提交…（等待 Engine 人工打回结果）") || strings.Contains(lines, "合并结果") {
			t.Fatalf("rework 提交中纯文本 helper 应使用人工打回等待文案、不误称合并：\n%s", lines)
		}
		reworkBtn := m3P4d2FindAction(t, card.Actions, "rework")
		approveBtn := m3P4d2FindAction(t, card.Actions, "approve")
		if !m3CardConfirmSubmitting(*v.CardConfirm, sub) || !m3CardDangerActionSubmitting(card, reworkBtn, sub) {
			t.Fatal("rework 提交中应有匹配的 submitting helper")
		}
		if m3CardDangerActionSubmitting(card, approveBtn, sub) {
			t.Fatal("submitting helper 只匹配同动作（approve peer 不应被当作正在提交）")
		}

		// 提交中：输入冻结，取消被忽略，重复 Confirm / CardAction 被拒，sink 不新增。
		c.SetConfirmReason("提交中修改的原因")
		c.SetReviewedDiff(true)
		c.CancelCardConfirm()
		if cf := c.View().CardConfirm; cf == nil || cf.Action != "rework" || cf.Reason != reason || cf.ReviewedDiff {
			t.Fatalf("提交中修改原因/ReviewedDiff/取消必须被忽略：%+v", cf)
		}
		if actions.ConfirmCardAction(card.ID, "rework") {
			t.Fatal("提交中再次异步 Confirm 必须返回 false")
		}
		if v := c.View(); !strings.Contains(v.Notice, "正在提交") || !strings.Contains(v.Notice, "人工打回") {
			t.Fatalf("重复 Confirm 应 Notice「正在提交…人工打回」：%q", v.Notice)
		}
		c.CardAction(card.ID, "rework")
		if v := c.View(); !strings.Contains(v.Notice, "正在提交") {
			t.Fatalf("提交中 CardAction(rework) 应 Notice「正在提交」：%q", v.Notice)
		}
		if c.ConfirmCardAction(card.ID, "rework") {
			t.Fatal("提交中同步 ConfirmCardAction 必须返回 false")
		}
		if got := len(f.commandCopies()); got != 1 {
			t.Fatalf("提交中任何重复入口都不得新增 sink 调用：%d", got)
		}
		if v := c.View(); v.CardConfirm == nil || v.CardConfirm.Action != "rework" || v.CardConfirm.Reason != reason {
			t.Fatalf("提交中重入被拒不得破坏原确认：%+v", v.CardConfirm)
		}

		release()
		v = m3P4cWaitSubmittingDone(t, c)
		if v.CardSubmitting != nil || v.CardConfirm != nil || v.Notice != "" {
			t.Fatalf("异步 rework 成功后应清提交态/确认/Notice：submitting=%+v confirm=%+v notice=%q", v.CardSubmitting, v.CardConfirm, v.Notice)
		}
		if got := m3TestViewCard(t, v, card.ID); !reflect.DeepEqual(got, card) {
			t.Fatalf("异步 rework 成功不得本地改卡：got=%+v want=%+v", got, card)
		}
		if len(f.cmds) != 0 || len(v.Bubbles) != 0 {
			t.Fatalf("异步 rework 成功不得走旧 Submit/写 feed：submit=%+v bubbles=%+v", f.cmds, v.Bubbles)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("应恰发送 1 条 manual.rework：%+v", cmds)
		}
		m3P4d2CheckReworkPayload(t, cmds[0], m3P4d2ApproveRunID, m3P4d2ApprovePkg, m3P4d2ApproveCandidate, reason)
	})

	t.Run("async rework failure clears submitting keeps confirm and real notice", func(t *testing.T) {
		card := m3P4d2MergeReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		actions := defaultM3Actions(c, M3Actions{})
		const reason = "  异步失败保留的人工打回原因  "
		c.CardAction(card.ID, "rework")
		c.SetConfirmReason(reason)
		respond, entered, release := m3P4cBlockingResponder(CardCommandResult{
			Accepted: false, Status: "needs-human", Reason: "人工打回等待停证失败：写域未闭合",
		})
		f.setRespond(respond)
		defer release()
		if !actions.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("默认层 rework 确认应启动异步提交：notice=%q", c.View().Notice)
		}
		m3P4cWaitEntered(t, entered)
		if sub := c.View().CardSubmitting; sub == nil || sub.Action != "rework" || sub.CandidateSHA != m3P4d2MergeCandidate || sub.ExpectedDigest != m3P4d2MergeDigest {
			t.Fatalf("提交中应冻结 merge 宿主 rework 目标：%+v", sub)
		}
		release()
		v := m3P4cWaitSubmittingDone(t, c)
		if v.CardSubmitting != nil {
			t.Fatalf("失败后 CardSubmitting 应清空：%+v", v.CardSubmitting)
		}
		if v.CardConfirm == nil || v.CardConfirm.Action != "rework" || v.CardConfirm.Reason != reason ||
			v.CardConfirm.CandidateSHA != m3P4d2MergeCandidate || v.CardConfirm.ExpectedDigest != m3P4d2MergeDigest {
			t.Fatalf("异步失败应保留确认与原因/冻结目标：%+v", v.CardConfirm)
		}
		for _, want := range []string{"确认人工打回", "needs-human", "写域未闭合"} {
			if !strings.Contains(v.Notice, want) {
				t.Fatalf("异步失败 Notice 应含 %q：%q", want, v.Notice)
			}
		}
		if got := m3TestViewCard(t, v, card.ID); !reflect.DeepEqual(got, card) {
			t.Fatalf("异步失败不得本地改卡：got=%+v want=%+v", got, card)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("异步失败前应恰发送 1 条：%+v", cmds)
		}
		// 失败后可按原确认同步重试成功（同 ID）。
		f.setRespond(nil)
		if !c.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("异步失败后按原确认重试应成功：%q", c.View().Notice)
		}
		v = c.View()
		if v.CardSubmitting != nil || v.CardConfirm != nil || v.Notice != "" {
			t.Fatalf("重试成功后应清提交态/确认/Notice：submitting=%+v confirm=%+v notice=%q", v.CardSubmitting, v.CardConfirm, v.Notice)
		}
		cmds = f.commandCopies()
		if len(cmds) != 2 || cmds[1].ID != cmds[0].ID {
			t.Fatalf("异步失败后重试应使用同一 actionID：%+v", cmds)
		}
	})

	t.Run("async static validation failure returns false without submitting", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		actions := defaultM3Actions(c, M3Actions{})
		c.CardAction(card.ID, "rework") // 未填原因
		if actions.ConfirmCardAction(card.ID, "rework") {
			t.Fatal("缺原因时默认层确认必须返回 false")
		}
		v := c.View()
		if v.CardSubmitting != nil {
			t.Fatalf("静态校验失败不得设置 CardSubmitting：%+v", v.CardSubmitting)
		}
		if v.CardConfirm == nil || v.CardConfirm.Action != "rework" || v.CardConfirm.Reason != "" {
			t.Fatalf("静态校验失败应保留确认：%+v", v.CardConfirm)
		}
		if !strings.Contains(v.Notice, "原因必填") {
			t.Fatalf("静态校验失败应同步 Notice 原因必填：%q", v.Notice)
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("静态校验失败不得调用 sink：%+v", f.commandCopies())
		}
		// 填上原因后默认层异步启动并成功。
		c.SetConfirmReason("静态校验通过后的原因")
		if !actions.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("填原因后默认层应启动异步提交：%q", c.View().Notice)
		}
		v = m3P4cWaitSubmittingDone(t, c)
		if v.CardConfirm != nil || v.Notice != "" || v.CardSubmitting != nil {
			t.Fatalf("异步成功后应清确认/Notice/提交态：confirm=%+v notice=%q submitting=%+v", v.CardConfirm, v.Notice, v.CardSubmitting)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("应恰发送 1 条：%+v", cmds)
		}
		m3P4d2CheckReworkPayload(t, cmds[0], m3P4d2ApproveRunID, m3P4d2ApprovePkg, m3P4d2ApproveCandidate, "静态校验通过后的原因")
	})

	t.Run("async session switch clears old confirm and isolates new confirm", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		actions := defaultM3Actions(c, M3Actions{})
		c.CardAction(card.ID, "rework")
		c.SetConfirmReason("切换前旧的人工打回原因")
		respond, entered, release := m3P4cBlockingResponder(CardCommandResult{Accepted: true})
		f.setRespond(respond)
		defer release()
		if !actions.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("前置：应启动旧异步 rework 提交：notice=%q", c.View().Notice)
		}
		m3P4cWaitEntered(t, entered)
		if v := c.View(); v.CardSubmitting == nil || v.CardConfirm == nil {
			t.Fatalf("前置：s1 提交中应暴露 CardSubmitting/CardConfirm：%+v/%+v", v.CardSubmitting, v.CardConfirm)
		}
		if err := c.SelectSession("s2"); err != nil {
			t.Fatalf("SelectSession(s2): %v", err)
		}
		if v := c.View(); v.ActiveSessionID != "s2" || v.CardConfirm != nil || v.CardSubmitting != nil {
			t.Fatalf("切到 s2 后应清旧确认与提交态：active=%q confirm=%+v submitting=%+v", v.ActiveSessionID, v.CardConfirm, v.CardSubmitting)
		}
		if err := c.SelectSession("s1"); err != nil {
			t.Fatalf("SelectSession(s1): %v", err)
		}
		if v := c.View(); v.CardConfirm != nil || v.CardSubmitting != nil {
			t.Fatalf("切回 s1 后旧确认/提交态不得恢复：confirm=%+v submitting=%+v", v.CardConfirm, v.CardSubmitting)
		}
		// 在 s1 新建同卡同动作的新确认（旧 goroutine 仍阻塞在 sink，epoch 已变化）。
		c.CardAction(card.ID, "rework")
		c.SetConfirmReason("切换后的新人工打回原因")
		if fresh := c.View().CardConfirm; fresh == nil || fresh.Action != "rework" || fresh.Reason != "切换后的新人工打回原因" {
			t.Fatalf("前置：切换后新确认未建立：%+v", fresh)
		}
		if got := len(f.commandCopies()); got != 1 {
			t.Fatalf("新确认只应建立 pending（不发送）；当前命令数应仍为旧提交的 1：%d", got)
		}
		release()
		deadline := time.Now().Add(1 * time.Second)
		for {
			v := c.View()
			if v.CardConfirm == nil || v.CardConfirm.Reason != "切换后的新人工打回原因" {
				t.Fatalf("旧异步 rework 完成后不得清掉/改写切换后的新确认：%+v", v.CardConfirm)
			}
			if v.CardSubmitting != nil {
				t.Fatalf("旧异步 rework 完成后不得给新确认写回 CardSubmitting：%+v", v.CardSubmitting)
			}
			if v.Notice != "" {
				t.Fatalf("旧异步 rework 完成后不得给当前会话写 Notice：%q", v.Notice)
			}
			if time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if got := len(f.commandCopies()); got != 1 {
			t.Fatalf("旧提交完成/新确认建立不应新增命令：%d", got)
		}
	})

	t.Run("old async rework failure never writes notice into switched session", func(t *testing.T) {
		card := m3P4d2MergeReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		actions := defaultM3Actions(c, M3Actions{})
		entered := make(chan struct{}, 1)
		releaseCh := make(chan struct{})
		done := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseCh:
			default:
				close(releaseCh)
			}
		})
		f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-releaseCh
			close(done)
			return CardCommandResult{CommandID: cmd.ID, Accepted: false, Status: "needs-human", Reason: "旧会话的失败原因不应污染新会话"}, nil
		})
		c.CardAction(card.ID, "rework")
		c.SetConfirmReason("旧会话待失败的人工打回原因")
		if !actions.ConfirmCardAction(card.ID, "rework") {
			t.Fatalf("前置：应启动异步提交：%q", c.View().Notice)
		}
		m3P4cWaitEntered(t, entered)
		if err := c.SelectSession("s2"); err != nil {
			t.Fatalf("SelectSession(s2): %v", err)
		}
		close(releaseCh)
		<-done
		// 给旧 goroutine 留出处理结果的时间；期间 s2 不得出现旧确认/提交态/Notice。
		deadline := time.Now().Add(300 * time.Millisecond)
		for {
			v := c.View()
			if v.ActiveSessionID != "s2" || v.CardConfirm != nil || v.CardSubmitting != nil || v.Notice != "" {
				t.Fatalf("旧会话 rework 失败不得把确认/提交态/Notice 写回 s2：active=%q confirm=%+v submitting=%+v notice=%q",
					v.ActiveSessionID, v.CardConfirm, v.CardSubmitting, v.Notice)
			}
			if time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		// 切回 s1：旧确认已被切换清空，旧失败不再写回 Notice。
		if err := c.SelectSession("s1"); err != nil {
			t.Fatalf("SelectSession(s1): %v", err)
		}
		if v := c.View(); v.CardConfirm != nil || v.CardSubmitting != nil || v.Notice != "" {
			t.Fatalf("切回 s1 后旧确认/Notice 不得恢复：confirm=%+v submitting=%+v notice=%q", v.CardConfirm, v.CardSubmitting, v.Notice)
		}
	})
}

// TestM3P4d2ReworkCoexistsWithP4d1RetryDirectPath 确保 P4d-1 review retry 非危险直发路径未被 P4d-2
// 改动破坏：retry 仍直接同步发送 rework.retry（不建确认、不要求 Reason/ReviewedDiff）；approval 卡上
// 已接线 rework 的确认/原因不因 review retry 改变；动作名 "manual.rework" 仍不是合法 action。
func TestM3P4d2ReworkCoexistsWithP4d1RetryDirectPath(t *testing.T) {
	approval := m3P4d2ApprovalReworkCard()
	retry := m3P4dRetryCard()
	// 模拟异常 provider 把 "manual.rework" 当作 action 名声明：它仍不是合法 action，必须按未接线拒绝。
	declared := m3P4d2ApprovalReworkCard()
	declared.Actions = append(declared.Actions,
		CardButton{Action: "manual.rework", Label: "非法动作名", CommandKind: "manual.rework", Enabled: true, Dangerous: true})
	f := newM3P4bFake(declared, retry)
	c := NewM3Controller(f)

	// 动作名 "manual.rework" 只是 CommandKind，不是合法 action 名：即使卡上有 rework 动作也拒绝。
	before := m3TestViewCard(t, c.View(), approval.ID)
	c.CardAction(approval.ID, "manual.rework")
	v := c.View()
	if v.CardConfirm != nil || !strings.Contains(v.Notice, "P4d 未接线") {
		t.Fatalf("CardAction(manual.rework) 必须按未知 action 拒绝：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("非法 action 名不得调用 sink：%+v", f.commandCopies())
	}
	if got := m3TestViewCard(t, v, approval.ID); !reflect.DeepEqual(got, before) {
		t.Fatalf("非法 action 名不得本地改卡：got=%+v want=%+v", got, before)
	}
	f.setCardsFor("s1", []CardView{approval, retry})

	// 先建立 approval 的 rework 确认并填原因（不发送）。
	c.CardAction(approval.ID, "rework")
	c.SetConfirmReason("保留的人工打回原因")
	confirmBefore := c.View().CardConfirm
	if confirmBefore == nil || confirmBefore.Action != "rework" || confirmBefore.Reason != "保留的人工打回原因" {
		t.Fatalf("前置：rework 确认未建立：%+v", confirmBefore)
	}

	// review retry 仍是非危险直发：一次点击同步发 1 条 rework.retry，不建确认/提交态、不碰 approval 确认。
	c.CardAction(retry.ID, "retry")
	v = c.View()
	if v.CardConfirm == nil || !reflect.DeepEqual(v.CardConfirm, confirmBefore) {
		t.Fatalf("review retry 不得改动 approval 卡上的 rework 确认：before=%+v after=%+v", confirmBefore, v.CardConfirm)
	}
	if v.CardSubmitting != nil {
		t.Fatalf("review retry 应同步直发，不得进入 CardSubmitting：%+v", v.CardSubmitting)
	}
	cmds := f.commandCopies()
	if len(cmds) != 1 || cmds[0].Kind != "rework.retry" {
		t.Fatalf("retry 应直接发送唯一一条 rework.retry：%+v", cmds)
	}
	raw := m3P4cPayloadObject(t, cmds[0].Payload, "runId", "packageId")
	if m3P4cPayloadString(t, raw, "runId") != m3P4dRetryRunID || m3P4cPayloadString(t, raw, "packageId") != m3P4dRetryPackageID {
		t.Fatalf("retry payload 应仍为 {runId,packageId}：%s", cmds[0].Payload)
	}
	if cmds[0].ID != m3ReworkRetryActionID(retry) {
		t.Fatalf("retry actionID 应保持不变：%q", cmds[0].ID)
	}

	// 之后 approval 的 rework 确认仍可按原原因成功（retry 未破坏它）。
	if !c.ConfirmCardAction(approval.ID, "rework") {
		t.Fatalf("review retry 后 approval 的 rework 确认应仍可成功：%q", c.View().Notice)
	}
	cmds = f.commandCopies()
	if len(cmds) != 2 || cmds[1].Kind != "manual.rework" {
		t.Fatalf("第二条应为 manual.rework：%+v", cmds)
	}
	m3P4d2CheckReworkPayload(t, cmds[1], m3P4d2ApproveRunID, m3P4d2ApprovePkg, m3P4d2ApproveCandidate, "保留的人工打回原因")

	// review 卡上即使 Provider 误给 rework 动作，CardAction("rework") 也按卡型拒绝，不进入确认/发送。
	reviewWithRework := m3P4dRetryCard()
	reviewWithRework.Actions = append(reviewWithRework.Actions,
		CardButton{Action: m3CardActionRework, Label: m3P4d2ReworkLabel, CommandKind: m3CardCommandKindManualRework, Enabled: true, Dangerous: true})
	f.setCardsFor("s1", []CardView{approval, reviewWithRework})
	c.CardAction(reviewWithRework.ID, "rework")
	v = c.View()
	if v.CardConfirm != nil || !strings.Contains(v.Notice, "只有人工复核卡或合并卡可提交人工打回") || len(f.commandCopies()) != 2 {
		t.Fatalf("review 卡上的 rework 必须按卡型拒绝且不发送：confirm=%+v notice=%q cmds=%+v", v.CardConfirm, v.Notice, f.commandCopies())
	}
}

// TestM3P4d2SubmittingNoticeNamesInflightAction 覆盖 Minor-1：异步提交在飞时，CardAction /
// ConfirmCardAction / ConfirmCardActionAsync 顶层 guard 的 Notice 文案必须指向实际在飞的提交动作，而不是
// 本次被拒的点击动作：
//   - rework 在飞时点 retry/approve 或再次 Confirm 应提示等待「人工打回」结果，不含「合并」；
//   - approve/merge 在飞时点 rework 或再次 Confirm 应提示等待「合并」结果，不含「人工打回」；
//   - 仅文案变化：0 额外 sink、不直发 retry、原有确认/输入/提交态不被破坏，输入冻结/取消语义不变。
func TestM3P4d2SubmittingNoticeNamesInflightAction(t *testing.T) {
	t.Run("rework in flight: retry approve and confirm notices name rework not merge", func(t *testing.T) {
		approval := m3P4d2ApprovalReworkCard()
		retry := m3P4dRetryCard()
		f := newM3P4bFake(approval, retry)
		c := NewM3Controller(f)
		actions := defaultM3Actions(c, M3Actions{})
		const reason = "在飞的人工打回原因"
		c.CardAction(approval.ID, "rework")
		c.SetConfirmReason(reason)
		respond, entered, release := m3P4cBlockingResponder(CardCommandResult{Accepted: true})
		f.setRespond(respond)
		defer release()
		if !actions.ConfirmCardAction(approval.ID, "rework") {
			t.Fatalf("前置：应启动异步 rework 提交：notice=%q", c.View().Notice)
		}
		m3P4cWaitEntered(t, entered)
		assertNamesRework := func(stage string) {
			t.Helper()
			notice := c.View().Notice
			if !strings.Contains(notice, "正在提交") || !strings.Contains(notice, "人工打回") ||
				strings.Contains(notice, "合并") || !strings.Contains(notice, "本次未重复发送") {
				t.Fatalf("%s：rework 在飞时被拒 Notice 应等待人工打回结果、不含合并且声明未重复发送：%q", stage, notice)
			}
		}

		c.CardAction(retry.ID, "retry")
		assertNamesRework("rework 在飞时 CardAction(retry)")
		c.CardAction(approval.ID, "approve")
		assertNamesRework("rework 在飞时 CardAction(approve)")
		if c.ConfirmCardAction(approval.ID, "rework") {
			t.Fatal("rework 在飞时同步 ConfirmCardAction 必须返回 false")
		}
		assertNamesRework("rework 在飞时 ConfirmCardAction(rework)")
		if actions.ConfirmCardAction(approval.ID, "rework") {
			t.Fatal("rework 在飞时再调 ConfirmCardActionAsync 必须返回 false")
		}
		assertNamesRework("rework 在飞时 ConfirmCardActionAsync(rework)")

		// 仅文案：0 额外 sink；retry 未直发；原 rework 确认与提交态保留；输入仍冻结。
		if got := len(f.commandCopies()); got != 1 {
			t.Fatalf("在飞期间被拒入口不得新增 sink 调用：%d", got)
		}
		v := c.View()
		if v.CardConfirm == nil || v.CardConfirm.Action != "rework" || v.CardConfirm.Reason != reason {
			t.Fatalf("被拒不破坏原 rework 确认/原因：%+v", v.CardConfirm)
		}
		if v.CardSubmitting == nil || v.CardSubmitting.Action != "rework" {
			t.Fatalf("被拒不得清除在飞 CardSubmitting：%+v", v.CardSubmitting)
		}
		c.SetConfirmReason("提交中修改的原因")
		c.CancelCardConfirm()
		if v := c.View(); v.CardConfirm == nil || v.CardConfirm.Reason != reason {
			t.Fatalf("提交中输入冻结/取消忽略语义不变：%+v", v.CardConfirm)
		}

		release()
		v = m3P4cWaitSubmittingDone(t, c)
		if v.CardSubmitting != nil || v.CardConfirm != nil || v.Notice != "" {
			t.Fatalf("异步 rework 成功后应清提交态/确认/Notice：submitting=%+v confirm=%+v notice=%q", v.CardSubmitting, v.CardConfirm, v.Notice)
		}
		if cmds := f.commandCopies(); len(cmds) != 1 || cmds[0].Kind != "manual.rework" {
			t.Fatalf("全程仅应发送最初那 1 条 manual.rework：%+v", cmds)
		}
	})

	t.Run("approve in flight: rework and confirm notices name merge not rework", func(t *testing.T) {
		card := m3P4d2ApprovalReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		actions := defaultM3Actions(c, M3Actions{})
		const reason = "在飞的 approve 原因"
		c.CardAction(card.ID, "approve")
		c.SetConfirmReason(reason)
		c.SetReviewedDiff(true)
		respond, entered, release := m3P4cBlockingResponder(CardCommandResult{Accepted: true})
		f.setRespond(respond)
		defer release()
		if !actions.ConfirmCardAction(card.ID, "approve") {
			t.Fatalf("前置：应启动异步 approve 提交：notice=%q", c.View().Notice)
		}
		m3P4cWaitEntered(t, entered)
		assertNamesMerge := func(stage string) {
			t.Helper()
			notice := c.View().Notice
			if !strings.Contains(notice, "正在提交") || !strings.Contains(notice, "合并") ||
				strings.Contains(notice, "人工打回") || !strings.Contains(notice, "本次未重复发送") {
				t.Fatalf("%s：approve 在飞时被拒 Notice 应等待合并结果、不含人工打回且声明未重复发送：%q", stage, notice)
			}
		}

		c.CardAction(card.ID, "rework")
		assertNamesMerge("approve 在飞时 CardAction(rework)")
		if c.ConfirmCardAction(card.ID, "rework") {
			t.Fatal("approve 在飞时 ConfirmCardAction(rework) 必须返回 false")
		}
		assertNamesMerge("approve 在飞时 ConfirmCardAction(rework)")
		if actions.ConfirmCardAction(card.ID, "approve") {
			t.Fatal("approve 在飞时再调 ConfirmCardActionAsync 必须返回 false")
		}
		assertNamesMerge("approve 在飞时 ConfirmCardActionAsync(approve)")
		if c.ConfirmCardAction(card.ID, "approve") {
			t.Fatal("approve 在飞时同步 ConfirmCardAction(approve) 必须返回 false")
		}
		assertNamesMerge("approve 在飞时 ConfirmCardAction(approve)")

		if got := len(f.commandCopies()); got != 1 {
			t.Fatalf("在飞期间被拒入口不得新增 sink 调用：%d", got)
		}
		v := c.View()
		if v.CardConfirm == nil || v.CardConfirm.Action != "approve" || !v.CardConfirm.ReviewedDiff || v.CardConfirm.Reason != reason {
			t.Fatalf("被拒不得破坏原 approve 确认/勾选/原因：%+v", v.CardConfirm)
		}
		if v.CardSubmitting == nil || v.CardSubmitting.Action != "approve" {
			t.Fatalf("被拒不得清除在飞 CardSubmitting：%+v", v.CardSubmitting)
		}
		release()
		v = m3P4cWaitSubmittingDone(t, c)
		if v.CardSubmitting != nil || v.CardConfirm != nil || v.Notice != "" {
			t.Fatalf("异步 approve 成功后应清提交态/确认/Notice：submitting=%+v confirm=%+v notice=%q", v.CardSubmitting, v.CardConfirm, v.Notice)
		}
		if cmds := f.commandCopies(); len(cmds) != 1 || cmds[0].Kind != "manual.approve" {
			t.Fatalf("全程仅应发送最初那 1 条 manual.approve：%+v", cmds)
		}
	})

	t.Run("merge in flight: rework and re-confirm notices name merge not rework", func(t *testing.T) {
		card := m3P4d2MergeReworkCard()
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		actions := defaultM3Actions(c, M3Actions{})
		const reason = "在飞的 merge 原因"
		c.CardAction(card.ID, "merge")
		c.SetConfirmReason(reason)
		respond, entered, release := m3P4cBlockingResponder(CardCommandResult{Accepted: true})
		f.setRespond(respond)
		defer release()
		if !actions.ConfirmCardAction(card.ID, "merge") {
			t.Fatalf("前置：应启动异步 merge 提交：notice=%q", c.View().Notice)
		}
		m3P4cWaitEntered(t, entered)
		assertNamesMerge := func(stage string) {
			t.Helper()
			notice := c.View().Notice
			if !strings.Contains(notice, "正在提交") || !strings.Contains(notice, "合并") ||
				strings.Contains(notice, "人工打回") || !strings.Contains(notice, "本次未重复发送") {
				t.Fatalf("%s：merge 在飞时被拒 Notice 应等待合并结果、不含人工打回且声明未重复发送：%q", stage, notice)
			}
		}

		c.CardAction(card.ID, "rework")
		assertNamesMerge("merge 在飞时 CardAction(rework)")
		if c.ConfirmCardAction(card.ID, "rework") {
			t.Fatal("merge 在飞时 ConfirmCardAction(rework) 必须返回 false")
		}
		assertNamesMerge("merge 在飞时 ConfirmCardAction(rework)")
		if actions.ConfirmCardAction(card.ID, "merge") {
			t.Fatal("merge 在飞时再调 ConfirmCardActionAsync 必须返回 false")
		}
		assertNamesMerge("merge 在飞时 ConfirmCardActionAsync(merge)")
		if c.ConfirmCardAction(card.ID, "merge") {
			t.Fatal("merge 在飞时同步 ConfirmCardAction(merge) 必须返回 false")
		}
		assertNamesMerge("merge 在飞时 ConfirmCardAction(merge)")

		if got := len(f.commandCopies()); got != 1 {
			t.Fatalf("在飞期间被拒入口不得新增 sink 调用：%d", got)
		}
		v := c.View()
		if v.CardConfirm == nil || v.CardConfirm.Action != "merge" || v.CardConfirm.Reason != reason ||
			v.CardConfirm.CandidateSHA != m3P4d2MergeCandidate {
			t.Fatalf("被拒不得破坏原 merge 确认/冻结目标/原因：%+v", v.CardConfirm)
		}
		if v.CardSubmitting == nil || v.CardSubmitting.Action != "merge" {
			t.Fatalf("被拒不得清除在飞 CardSubmitting：%+v", v.CardSubmitting)
		}
		release()
		v = m3P4cWaitSubmittingDone(t, c)
		if v.CardSubmitting != nil || v.CardConfirm != nil || v.Notice != "" {
			t.Fatalf("异步 merge 成功后应清提交态/确认/Notice：submitting=%+v confirm=%+v notice=%q", v.CardSubmitting, v.CardConfirm, v.Notice)
		}
		if cmds := f.commandCopies(); len(cmds) != 1 || cmds[0].Kind != "package.merge" {
			t.Fatalf("全程仅应发送最初那 1 条 package.merge：%+v", cmds)
		}
	})
}
