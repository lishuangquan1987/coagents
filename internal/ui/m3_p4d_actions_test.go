package ui

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// P4d-1 review retry 夹具的精确绑定值：payload/actionID/Notice 断言都使用这些可辨认的原文，
// 防止实现用 cardID/当前 HEAD/截断值冒充 run 或工作包。
const (
	m3P4dRetryRunID     = "run-p4d-1-EXACT"
	m3P4dRetryPackageID = "WP-p4d-retry-EXACT"
	m3P4dRetryCardID    = "card-review-run-p4d-1-WP-p4d-retry-EXACT"
	m3P4dRetryLabel     = "重试打回"
)

// m3P4dRetryCard 是一张 Engine P4d-1 会投影的 review 卡：retry 动作 enabled、CommandKind=rework.retry、
// 非危险；顶层 RunID/PackageID 是 payload 与 actionID 的唯一绑定来源。
func m3P4dRetryCard() CardView {
	return CardView{
		ID: m3P4dRetryCardID, Kind: CardKindReview, SessionID: "s1", RunID: m3P4dRetryRunID, PackageID: m3P4dRetryPackageID,
		Status: "incomplete", Title: "审阅结论", Summary: "重试打回待处理", Reason: "打回未发生代码写入",
		Review: &ReviewCardView{ArtifactSHA: "artifact-p4d", ReviewMember: "reviewer.r1", Verdict: "incomplete"},
		Actions: []CardButton{{
			Action: m3CardActionRetry, Label: m3P4dRetryLabel,
			CommandKind: m3CardCommandKindReworkRetry, Enabled: true, Dangerous: false,
		}},
	}
}

// TestM3P4dReviewRetryDirectSendExactPayloadAndStableActionID 覆盖 review retry 的非危险直发主链路：
// 点击 CardAction("retry") 即同步调用 sink（不建 pendingConfirm、不要求 Reason/ReviewedDiff、不异步、
// 不显示提交中）；kind/RunID/SessionID/payload 精确 2 键 {runId,packageId}；actionID 稳定且覆盖绑定；
// 成功只清 Notice，不本地改卡/不把 Retryable 置 false/不写 feed/不发旧 Submit；同绑定重复点击同 ID；
// 不改变无关的 pendingConfirm/ReviewedDiff/cardDrafts。
func TestM3P4dReviewRetryDirectSendExactPayloadAndStableActionID(t *testing.T) {
	t.Run("direct send exact payload no confirm and repeat uses same id", func(t *testing.T) {
		f := newM3P4bFake(m3P4dRetryCard())
		c := NewM3Controller(f)
		c.mu.Lock()
		c.notice = "旧的本地 Notice"
		c.mu.Unlock()

		c.CardAction(m3P4dRetryCardID, "retry")
		v := c.View()
		if v.CardConfirm != nil {
			t.Fatalf("retry 是非危险动作，不得建立 pendingConfirm：%+v", v.CardConfirm)
		}
		if v.CardSubmitting != nil {
			t.Fatalf("retry 应同步提交，不得进入 CardSubmitting 等待态：%+v", v.CardSubmitting)
		}
		if v.Notice != "" {
			t.Fatalf("成功（Accepted=true）应清 Notice：%q", v.Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("一次 CardAction(retry) 应同步恰好发送 1 条命令：%+v", cmds)
		}
		cmd := cmds[0]
		if cmd.Kind != "rework.retry" || cmd.RunID != m3P4dRetryRunID || cmd.SessionID != "s1" {
			t.Fatalf("命令 kind/RunID/SessionID 应取卡片绑定：%+v", cmd)
		}
		wantID := m3ReworkRetryActionID(m3P4dRetryCard())
		if cmd.ID != wantID || cmd.ID != m3CardActionID("rework.retry", m3P4dRetryRunID, m3P4dRetryCardID, m3P4dRetryPackageID) {
			t.Fatalf("actionID 公式应为 m3CardActionID(\"rework.retry\", RunID, CardID, PackageID)：got=%q want=%q", cmd.ID, wantID)
		}
		raw := m3P4cPayloadObject(t, cmd.Payload, "runId", "packageId")
		if got := m3P4cPayloadString(t, raw, "runId"); got != m3P4dRetryRunID {
			t.Fatalf("payload.runId 应精确等于卡片 RunID：got=%q want=%q", got, m3P4dRetryRunID)
		}
		if got := m3P4cPayloadString(t, raw, "packageId"); got != m3P4dRetryPackageID {
			t.Fatalf("payload.packageId 应精确等于卡片顶层 PackageID：got=%q want=%q", got, m3P4dRetryPackageID)
		}
		var p m3CardReworkRetryPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			t.Fatalf("解析 rework.retry payload: %v", err)
		}
		if p.RunID != m3P4dRetryRunID || p.PackageID != m3P4dRetryPackageID {
			t.Fatalf("payload 应绑定卡片自身值：%+v", p)
		}
		// 不本地改卡（Enabled/DisabledReason/Review/Status 均保持 provider 原值）。
		viewCard := m3TestViewCard(t, v, m3P4dRetryCardID)
		if !reflect.DeepEqual(viewCard, m3P4dRetryCard()) {
			t.Fatalf("retry 成功不得本地改卡：got=%+v want=%+v", viewCard, m3P4dRetryCard())
		}
		// 不写 feed/不合成气泡/不走旧 Submit。
		if len(v.Bubbles) != 0 {
			t.Fatalf("retry 不得本地追加/改写群聊气泡：%+v", v.Bubbles)
		}
		if len(f.cmds) != 0 {
			t.Fatalf("retry 不得走旧 Submit 通道：%+v", f.cmds)
		}

		// 同绑定重复点击（provider 尚未刷新、按钮仍 Enabled）：同 ID 同 payload（fake sink 记录两次；
		// 真实 Engine 由 ledger 按同 ID 幂等去重）。
		c.CardAction(m3P4dRetryCardID, "retry")
		cmds = f.commandCopies()
		if len(cmds) != 2 || cmds[1].ID != cmds[0].ID || !bytesEqualJSON(cmds[1].Payload, cmds[0].Payload) {
			t.Fatalf("同绑定重复点击应使用同一 actionID 与同一 payload：%+v", cmds)
		}
		if again := c.View(); again.CardConfirm != nil || again.Notice != "" {
			t.Fatalf("重复成功不得留下确认/Notice：confirm=%+v notice=%q", again.CardConfirm, again.Notice)
		}
	})

	t.Run("does not touch unrelated confirm reviewedDiff or drafts", func(t *testing.T) {
		approveCard := m3P4cApproveCard()
		questionCard := m3P4bQuestionCard()
		f := newM3P4bFake(m3P4dRetryCard(), approveCard, questionCard)
		c := NewM3Controller(f)

		c.CardAction(approveCard.ID, "approve")
		c.SetConfirmReason("保留的 approve 原因")
		c.SetReviewedDiff(true)
		c.SetCardAnswer(questionCard.ID, "q1", " 方案A ")
		before := c.View()
		if before.CardConfirm == nil || before.CardConfirm.Action != "approve" ||
			before.CardConfirm.Reason != "保留的 approve 原因" || !before.CardConfirm.ReviewedDiff {
			t.Fatalf("前置：approve 确认未就绪：%+v", before.CardConfirm)
		}
		if got := m3TestViewCard(t, before, questionCard.ID).DraftAnswers["q1"]; got != " 方案A " {
			t.Fatalf("前置：问题草稿未写入：%q", got)
		}

		c.CardAction(m3P4dRetryCardID, "retry")
		after := c.View()
		if after.Notice != "" {
			t.Fatalf("retry 成功应清 Notice：%q", after.Notice)
		}
		if after.CardConfirm == nil || !reflect.DeepEqual(after.CardConfirm, before.CardConfirm) {
			t.Fatalf("retry 不得改动/清除其它卡片的 pendingConfirm 与 ReviewedDiff：before=%+v after=%+v", before.CardConfirm, after.CardConfirm)
		}
		if got := m3TestViewCard(t, after, questionCard.ID).DraftAnswers["q1"]; got != " 方案A " {
			t.Fatalf("retry 不得改动/清除其它卡片的回答草稿：%q", got)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 || cmds[0].Kind != "rework.retry" {
			t.Fatalf("retry 只应发送 rework.retry，不触发 approve 确认：%+v", cmds)
		}
		// 之后再确认既有 approve 应仍可用（确认输入未被 retry 破坏）。
		if !c.ConfirmCardAction(approveCard.ID, "approve") {
			t.Fatalf("retry 后原 approve 确认应仍可提交：notice=%q", c.View().Notice)
		}
		cmds = f.commandCopies()
		if len(cmds) != 2 || cmds[1].Kind != "manual.approve" {
			t.Fatalf("原 approve 确认应发送 manual.approve：%+v", cmds)
		}
	})

	t.Run("dangerous mislabel still treated as non-dangerous", func(t *testing.T) {
		card := m3P4dRetryCard()
		card.Actions[0].Dangerous = true
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		if got := m3CardRenderActions(card); len(got) != 1 || got[0].Dangerous {
			t.Fatalf("review retry 渲染必须按非危险处理（忽略 provider 误标 Dangerous=true）：%+v", got)
		}
		c.CardAction(card.ID, "retry")
		if v := c.View(); v.CardConfirm != nil || len(f.commandCopies()) != 1 {
			t.Fatalf("review retry 误标 Dangerous=true 也不得进入确认流程：confirm=%+v cmds=%+v", v.CardConfirm, f.commandCopies())
		}
	})
}

// bytesEqualJSON 比较两段 JSON 字节是否语义相等（忽略空白差异）。
func bytesEqualJSON(a, b json.RawMessage) bool {
	var va, vb any
	if json.Unmarshal(a, &va) != nil || json.Unmarshal(b, &vb) != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

// TestM3P4dRetryActionIDCoversBindings 锁定 rework.retry 的稳定 actionID：
// m3CardActionID("rework.retry", RunID, CardID, PackageID)；改 Run/Card/Package 任一换 ID；
// 同绑定恒同 ID；Label/Enabled/DisabledReason 等展示态不参与；不含时间/随机成分。
func TestM3P4dRetryActionIDCoversBindings(t *testing.T) {
	card := m3P4dRetryCard()
	base := m3ReworkRetryActionID(card)
	if !strings.HasPrefix(base, "wb-card-rework.retry-") {
		t.Fatalf("retry actionID 应以 kind 为前缀：%q", base)
	}
	if base != m3CardActionID(m3CardCommandKindReworkRetry, card.RunID, card.ID, card.PackageID) {
		t.Fatalf("retry actionID 公式不符：got=%q", base)
	}
	if again := m3ReworkRetryActionID(card); again != base {
		t.Fatalf("同绑定 actionID 必须稳定：%q / %q", base, again)
	}
	variants := map[string]func(*CardView){
		"run":     func(c *CardView) { c.RunID = "run-other" },
		"card":    func(c *CardView) { c.ID = "card-other" },
		"package": func(c *CardView) { c.PackageID = "pkg-other" },
	}
	for name, edit := range variants {
		cp := m3P4dRetryCard()
		edit(&cp)
		if got := m3ReworkRetryActionID(cp); got == base {
			t.Fatalf("retry actionID 未覆盖绑定 %s（应换新 ID）：%q", name, got)
		}
	}
	// 展示/可用性状态不参与授权绑定：label、Enabled/DisabledReason 改变不应换 ID。
	displayOnly := m3P4dRetryCard()
	displayOnly.Actions[0].Label = "另一个文案"
	displayOnly.Actions[0].Enabled = false
	displayOnly.Actions[0].DisabledReason = "当前没有未消耗的可重试打回"
	displayOnly.Status = "approved"
	displayOnly.Review.Verdict = "pass"
	if got := m3ReworkRetryActionID(displayOnly); got != base {
		t.Fatalf("actionID 不应包含 Label/Enabled/DisabledReason/展示状态：got=%q want=%q", got, base)
	}
}

// assertM3P4dRetryOk 断言一次成功的 review retry 渲染：唯一按钮、action/label/kind 保持、Enabled、非危险。
func assertM3P4dRetryOk(t *testing.T, card CardView, wantKind string) {
	t.Helper()
	got := m3CardRenderActions(card)
	if len(got) != 1 {
		t.Fatalf("应恰渲染 1 个 retry 按钮：%+v", got)
	}
	btn := got[0]
	if btn.Action != "retry" || btn.CommandKind != wantKind || !btn.Enabled || btn.Dangerous {
		t.Fatalf("retry 渲染应为 Action=retry/CommandKind=%q/Enabled=true/Dangerous=false：%+v", wantKind, btn)
	}
	if btn.Label != card.Actions[0].Label {
		t.Fatalf("retry 渲染应保留 Engine 的 Label：got=%q want=%q", btn.Label, card.Actions[0].Label)
	}
}

// TestM3P4dRetryRenderRulesOnlyReviewEnabledRetry 用纯 helper 锁定 review retry 渲染规则：
// 仅 review 卡的 Action=="retry" 且 CommandKind==""||"rework.retry" 才可能渲染；Enabled 且绑定完整才可点；
// disabled 始终渲染禁用按钮 + 真实 DisabledReason（为空用通用文案）；Enabled 缺绑定不显示可点；
// review 卡的 rework（manual.rework，P4d-2 已接线但 review 非合法宿主）/retry/manual.rework/未知动作
// 即使 Enabled 不渲染；非 review 卡不渲染 retry。
func TestM3P4dRetryRenderRulesOnlyReviewEnabledRetry(t *testing.T) {
	assertM3P4dRetryOk(t, m3P4dRetryCard(), "rework.retry")

	// CommandKind 为空视为兼容，仍可渲染；启用需绑定完整。
	emptyKind := m3P4dRetryCard()
	emptyKind.Actions[0].CommandKind = ""
	assertM3P4dRetryOk(t, emptyKind, "")

	// disabled + 真实原因：渲染禁用按钮并保留真实 DisabledReason（不隐藏、不变成可点）。
	disabled := m3P4dRetryCard()
	disabled.Actions[0].Enabled = false
	disabled.Actions[0].DisabledReason = "当前没有未消耗的可重试打回（仅当打回未发生代码写入且未消耗额度时可重试）"
	got := m3CardRenderActions(disabled)
	if len(got) != 1 || got[0].Action != "retry" || got[0].Enabled || got[0].Dangerous ||
		got[0].DisabledReason != disabled.Actions[0].DisabledReason {
		t.Fatalf("disabled retry 应渲染禁用按钮并保留真实原因：%+v", got)
	}
	if _, ok, reason := m3RetryActionState(disabled); ok || reason != disabled.Actions[0].DisabledReason {
		t.Fatalf("disabled retry 动作状态应拒绝并给真实原因：ok=%v reason=%q", ok, reason)
	}

	// disabled + 空白原因：仍渲染禁用按钮，原因用通用禁用文案（不能隐藏成可点）。
	disabledBlank := m3P4dRetryCard()
	disabledBlank.Actions[0].Enabled = false
	disabledBlank.Actions[0].DisabledReason = "   "
	got = m3CardRenderActions(disabledBlank)
	if len(got) != 1 || got[0].Enabled || !strings.Contains(got[0].DisabledReason, "不可用") {
		t.Fatalf("disabled 且无原因应渲染禁用按钮 + 通用禁用文案：%+v", got)
	}
	if _, ok, reason := m3RetryActionState(disabledBlank); ok || reason != m3RetryDisabledFallbackReason {
		t.Fatalf("disabled 且无原因的状态应给通用文案：ok=%v reason=%q", ok, reason)
	}

	// Enabled 但缺少 RunID/PackageID：不显示为可点按钮（CardAction 同样拒绝）。
	for name, edit := range map[string]func(*CardView){
		"missing run":        func(c *CardView) { c.RunID = "   " },
		"missing package":    func(c *CardView) { c.PackageID = "" },
		"whitespace package": func(c *CardView) { c.PackageID = "  \t " },
	} {
		cp := m3P4dRetryCard()
		edit(&cp)
		if got := m3CardRenderActions(cp); len(got) != 0 {
			t.Fatalf("Enabled 但 %s 的 retry 不得渲染为可点按钮：%+v", name, got)
		}
	}

	// 错误 CommandKind / 未知动作 / manual.rework：不作为 review retry 渲染。
	for _, kind := range []string{"manual.rework", "rework", "retry", "review.rework", "whatever"} {
		cp := m3P4dRetryCard()
		cp.Actions[0].CommandKind = kind
		if got := m3CardRenderActions(cp); len(got) != 0 {
			t.Fatalf("CommandKind=%q 的 retry 不得渲染：%+v", kind, got)
		}
	}
	for _, action := range []string{"rework", "manual.rework", "unknown", "retry.rework"} {
		cp := m3P4dRetryCard()
		cp.Actions = []CardButton{{
			Action: action, Label: "未接线", CommandKind: "manual.rework", Enabled: true, Dangerous: true,
		}}
		if got := m3CardRenderActions(cp); len(got) != 0 {
			t.Fatalf("review 卡的非 retry 动作 %q 即使 Enabled 也不得渲染：%+v", action, got)
		}
	}
	noActions := m3P4dRetryCard()
	noActions.Actions = nil
	if got := m3CardRenderActions(noActions); len(got) != 0 {
		t.Fatalf("review 卡无动作时不得渲染任何按钮：%+v", got)
	}

	// 非 review 卡即使混入 Enabled 的 retry 也不渲染 retry（仍只按各自卡型白名单）。
	mergeWithRetry := m3P4cMergeCard()
	mergeWithRetry.Actions = append(mergeWithRetry.Actions,
		CardButton{Action: "retry", Label: m3P4dRetryLabel, CommandKind: "rework.retry", Enabled: true})
	if got := m3CardRenderActions(mergeWithRetry); len(got) != 1 || got[0].Action != "merge" {
		t.Fatalf("merge 卡不得把 retry 作为可渲染动作：%+v", got)
	}
	abandonWithRetry := m3P4bAbandonCard()
	abandonWithRetry.Actions = append(abandonWithRetry.Actions,
		CardButton{Action: "retry", Label: m3P4dRetryLabel, CommandKind: "rework.retry", Enabled: true})
	if got := m3CardRenderActions(abandonWithRetry); len(got) != 1 || got[0].Action != "abandon" {
		t.Fatalf("abandon 卡不得把 retry 作为可渲染动作：%+v", got)
	}
	approvalWithRetry := m3P4cApproveCard()
	approvalWithRetry.Actions = append(approvalWithRetry.Actions,
		CardButton{Action: "retry", Label: m3P4dRetryLabel, CommandKind: "rework.retry", Enabled: true})
	if got := m3CardRenderActions(approvalWithRetry); len(got) != 1 || got[0].Action != "approve" {
		t.Fatalf("approval 卡不得把 retry 作为可渲染动作：%+v", got)
	}
	questionWithRetry := m3P4bQuestionCard()
	questionWithRetry.Actions = append(questionWithRetry.Actions,
		CardButton{Action: "retry", Label: m3P4dRetryLabel, CommandKind: "rework.retry", Enabled: true})
	if got := m3CardRenderActions(questionWithRetry); len(got) != 0 {
		t.Fatalf("question 卡不得把 retry 作为额外动作按钮渲染：%+v", got)
	}

	// review 卡混入 retry/已接线的 rework（manual.rework）/unknown 时只渲染唯一 retry；重复声明 retry 也只返回唯一的首个。
	mixed := m3P4dRetryCard()
	mixed.Actions = append(mixed.Actions,
		CardButton{Action: "rework", Label: "打回", CommandKind: "manual.rework", Enabled: true, Dangerous: true},
		CardButton{Action: "unknown", Label: "未知", CommandKind: "whatever", Enabled: true, Dangerous: true},
		CardButton{Action: "retry", Label: "第二个 retry", CommandKind: "rework.retry", Enabled: true},
	)
	got = m3CardRenderActions(mixed)
	if len(got) != 1 || got[0].Action != "retry" || got[0].Label != m3P4dRetryLabel || got[0].Dangerous {
		t.Fatalf("review 卡应只渲染唯一的首个 retry，忽略 manual.rework/unknown/重复 retry：%+v", got)
	}
}

// TestM3P4dRetryRejectsInvalidStateWithoutSink 覆盖 CardAction("retry") 的防御边界：disabled/空绑定/
// 缺动作/错 CommandKind/错卡型/错会话/未知动作/无 sink 等一律 Notice 真实原因、不建确认、不调 sink、
// 不本地改卡、不写旧 Submit；review retry 不走 P4c 危险确认入口。
func TestM3P4dRetryRejectsInvalidStateWithoutSink(t *testing.T) {
	type tc struct {
		name       string
		card       func() CardView
		action     string
		wantNotice string
	}
	cases := []tc{
		{"disabled with real reason", func() CardView {
			c := m3P4dRetryCard()
			c.Actions[0].Enabled = false
			c.Actions[0].DisabledReason = "当前没有未消耗的可重试打回（仅当打回未发生代码写入且未消耗额度时可重试）"
			return c
		}, "retry", "当前没有未消耗的可重试打回"},
		{"disabled blank reason uses generic", func() CardView {
			c := m3P4dRetryCard()
			c.Actions[0].Enabled = false
			c.Actions[0].DisabledReason = "  "
			return c
		}, "retry", m3RetryDisabledFallbackReason},
		{"empty run", func() CardView {
			c := m3P4dRetryCard()
			c.RunID = "  "
			return c
		}, "retry", "RunID"},
		{"empty package", func() CardView {
			c := m3P4dRetryCard()
			c.PackageID = ""
			return c
		}, "retry", "PackageID"},
		{"whitespace package", func() CardView {
			c := m3P4dRetryCard()
			c.PackageID = " \t "
			return c
		}, "retry", "PackageID"},
		{"wrong card kind", func() CardView {
			c := m3P4cMergeCard()
			c.Actions = append(c.Actions,
				CardButton{Action: "retry", Label: m3P4dRetryLabel, CommandKind: "rework.retry", Enabled: true})
			return c
		}, "retry", "只有审阅结论卡"},
		{"missing retry action", func() CardView {
			c := m3P4dRetryCard()
			c.Actions = nil
			return c
		}, "retry", "当前没有该动作"},
		{"wrong command kind manual.rework", func() CardView {
			c := m3P4dRetryCard()
			c.Actions[0].CommandKind = "manual.rework"
			return c
		}, "retry", "不在白名单"},
		{"wrong command kind retry", func() CardView {
			c := m3P4dRetryCard()
			c.Actions[0].CommandKind = "retry"
			return c
		}, "retry", "不在白名单"},
		{"rework action on review host rejected by host kind", func() CardView {
			c := m3P4dRetryCard()
			c.Actions = append(c.Actions,
				CardButton{Action: "rework", Label: "打回", CommandKind: "manual.rework", Enabled: true, Dangerous: true})
			return c
		}, "rework", "只有人工复核卡或合并卡可提交人工打回"},
		{"unknown action enabled", func() CardView {
			c := m3P4dRetryCard()
			c.Actions = append(c.Actions,
				CardButton{Action: "unknown", Label: "未知", CommandKind: "whatever", Enabled: true, Dangerous: true})
			return c
		}, "unknown", "P4d 未接线"},
		{"rework action on review host with wrong command kind still rejected by host kind", func() CardView {
			c := m3P4dRetryCard()
			c.Actions = append(c.Actions,
				CardButton{Action: "rework", Label: "打回", CommandKind: "rework.retry", Enabled: true})
			return c
		}, "rework", "只有人工复核卡或合并卡可提交人工打回"},
	}
	for _, cse := range cases {
		t.Run(cse.name, func(t *testing.T) {
			card := cse.card()
			f := newM3P4bFake(card)
			c := NewM3Controller(f)
			before := m3TestViewCard(t, c.View(), card.ID)
			c.CardAction(card.ID, cse.action)
			v := c.View()
			if v.CardConfirm != nil {
				t.Fatalf("被拒动作不得建立 pendingConfirm：%+v", v.CardConfirm)
			}
			if !strings.Contains(v.Notice, cse.wantNotice) {
				t.Fatalf("Notice 应含真实原因 %q：%q", cse.wantNotice, v.Notice)
			}
			if got := f.commandCopies(); len(got) != 0 {
				t.Fatalf("被拒动作不得调用 sink：%+v", got)
			}
			after := m3TestViewCard(t, v, card.ID)
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("被拒动作不得本地改卡：before=%+v after=%+v", before, after)
			}
			if len(f.cmds) != 0 {
				t.Fatalf("被拒动作不得走旧 Submit：%+v", f.cmds)
			}
		})
	}

	t.Run("wrong session", func(t *testing.T) {
		card := m3P4dRetryCard()
		card.SessionID = "s2"
		f := newM3P4bFake(card)
		c := NewM3Controller(f)
		c.CardAction(card.ID, "retry")
		v := c.View()
		if v.CardConfirm != nil || !strings.Contains(v.Notice, "不是当前活动会话") || len(f.commandCopies()) != 0 {
			t.Fatalf("错会话的 retry 不得发送/建确认，应 Notice 会话不匹配：confirm=%+v notice=%q cmds=%+v", v.CardConfirm, v.Notice, f.commandCopies())
		}
	})

	t.Run("no active session", func(t *testing.T) {
		card := m3P4dRetryCard()
		f := newM3P4bFake()
		f.proj.ActiveSessionID = ""
		f.proj.Sessions = nil
		f.setCardsFor("", []CardView{card})
		c := NewM3Controller(f)
		c.CardAction(card.ID, "retry")
		v := c.View()
		if v.CardConfirm != nil || !strings.Contains(v.Notice, "当前没有活动会话") || len(f.commandCopies()) != 0 {
			t.Fatalf("无活动会话时 retry 不得发送/建确认：confirm=%+v notice=%q cmds=%+v", v.CardConfirm, v.Notice, f.commandCopies())
		}
	})

	t.Run("no sink", func(t *testing.T) {
		base := newM3P4bFake(m3P4dRetryCard())
		noSink := &m3P4bNoSinkFake{m3CardsTestFake: base.m3CardsTestFake}
		c := NewM3Controller(noSink)
		c.CardAction(m3P4dRetryCardID, "retry")
		v := c.View()
		if v.CardConfirm != nil || !strings.Contains(v.Notice, "CardCommandSink") {
			t.Fatalf("无 sink 时 retry 应 Notice 缺少 CardCommandSink 且不建确认：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		if len(base.commandCopies()) != 0 {
			t.Fatalf("无 sink 不得产生任何命令：%+v", base.commandCopies())
		}
		if got := m3TestViewCard(t, v, m3P4dRetryCardID); !reflect.DeepEqual(got, m3P4dRetryCard()) {
			t.Fatalf("无 sink 被拒后不得本地改卡：%+v", got)
		}
	})

	t.Run("provider error", func(t *testing.T) {
		f := newM3P4bFake(m3P4dRetryCard())
		c := NewM3Controller(f)
		f.setCardsErr(errors.New("卡片源暂时不可用"))
		c.CardAction(m3P4dRetryCardID, "retry")
		v := c.View()
		if v.CardConfirm != nil || !strings.Contains(v.Notice, "卡片源暂时不可用") || len(f.commandCopies()) != 0 {
			t.Fatalf("provider 读取失败时 retry 不得发送/建确认，应 Notice 真实错误：confirm=%+v notice=%q cmds=%+v", v.CardConfirm, v.Notice, f.commandCopies())
		}
	})
}

// TestM3P4dRetryFailureKeepsCardAndSuccessClearsNotice 覆盖 retry 回执语义：
// err / Accepted=false → Notice 真实 Status/Reason/错误，保留卡片原值、不建确认、不本地改状态；
// Accepted=true 或 Duplicate=true（err==nil）→ 清 Notice、不本地改卡/不置 Retryable/不写 feed/不发旧 Submit；
// 同一成功绑定的重复点击使用同一 actionID（fake 记录；真实 Engine ledger 幂等）。
func TestM3P4dRetryFailureKeepsCardAndSuccessClearsNotice(t *testing.T) {
	f := newM3P4bFake(m3P4dRetryCard())
	c := NewM3Controller(f)

	// Accepted=false 且无 err：Notice 真实 Status/Reason。
	f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
		return CardCommandResult{CommandID: cmd.ID, Accepted: false, Status: "needs-human", Reason: "打回无法派生：成员锁未释放"}, nil
	})
	before := m3TestViewCard(t, c.View(), m3P4dRetryCardID)
	c.CardAction(m3P4dRetryCardID, "retry")
	v := c.View()
	if v.CardConfirm != nil {
		t.Fatalf("失败不得建立 pendingConfirm：%+v", v.CardConfirm)
	}
	for _, want := range []string{"needs-human", "打回无法派生：成员锁未释放", "重试打回"} {
		if !strings.Contains(v.Notice, want) {
			t.Fatalf("Accepted=false 的 retry 失败 Notice 应含 %q：%q", want, v.Notice)
		}
	}
	if got := m3TestViewCard(t, v, m3P4dRetryCardID); !reflect.DeepEqual(got, before) {
		t.Fatalf("retry 失败不得本地改卡（Enabled/DisabledReason/Review 等保持原值）：got=%+v want=%+v", got, before)
	}
	if cmds := f.commandCopies(); len(cmds) != 1 || cmds[0].ID != m3ReworkRetryActionID(m3P4dRetryCard()) {
		t.Fatalf("失败前应已按稳定 actionID 发送一次：%+v", cmds)
	}
	if len(f.cmds) != 0 || len(v.Bubbles) != 0 {
		t.Fatalf("retry 失败不得走旧 Submit/写 feed：submit=%+v bubbles=%+v", f.cmds, v.Bubbles)
	}

	// err：Notice 保留真实 Status/Reason 与错误链文本。
	f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
		return CardCommandResult{CommandID: cmd.ID, Accepted: false, Status: "needs-human", Reason: "成员锁未释放"},
			errors.New("engine 内部错误")
	})
	c.CardAction(m3P4dRetryCardID, "retry")
	v = c.View()
	for _, want := range []string{"engine 内部错误", "成员锁未释放", "needs-human"} {
		if !strings.Contains(v.Notice, want) {
			t.Fatalf("err 的 retry 失败 Notice 应含 %q：%q", want, v.Notice)
		}
	}
	if v.CardConfirm != nil {
		t.Fatalf("err 失败不得建立 pendingConfirm：%+v", v.CardConfirm)
	}
	if got := m3TestViewCard(t, v, m3P4dRetryCardID); !reflect.DeepEqual(got, before) {
		t.Fatalf("err 失败不得本地改卡：got=%+v want=%+v", got, before)
	}
	if cmds := f.commandCopies(); len(cmds) != 2 || cmds[1].ID != cmds[0].ID {
		t.Fatalf("同绑定重试应仍用同一 actionID：%+v", cmds)
	}

	// Accepted=true（无 err）：清 Notice，不本地改卡/不置 Retryable=false/不写 feed/不走旧 Submit。
	f.setRespond(nil)
	c.CardAction(m3P4dRetryCardID, "retry")
	v = c.View()
	if v.Notice != "" || v.CardConfirm != nil || v.CardSubmitting != nil {
		t.Fatalf("成功后应清 Notice 且无确认/提交态：notice=%q confirm=%+v submitting=%+v", v.Notice, v.CardConfirm, v.CardSubmitting)
	}
	if got := m3TestViewCard(t, v, m3P4dRetryCardID); !reflect.DeepEqual(got, m3P4dRetryCard()) {
		t.Fatalf("成功后不得本地改卡（Retryable 等真实状态只由 Engine 刷新体现）：got=%+v want=%+v", got, m3P4dRetryCard())
	}
	if len(f.cmds) != 0 || len(v.Bubbles) != 0 {
		t.Fatalf("成功后不得走旧 Submit/写 feed：submit=%+v bubbles=%+v", f.cmds, v.Bubbles)
	}
	if cmds := f.commandCopies(); len(cmds) != 3 || cmds[2].ID != cmds[0].ID {
		t.Fatalf("success 重复点击应同 actionID：%+v", cmds)
	}

	// Duplicate=true、Accepted=false、err==nil：按契约视为成功（Engine 幂等重放），清 Notice、不改卡。
	c.mu.Lock()
	c.notice = "旧的本地 Notice"
	c.mu.Unlock()
	f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
		return CardCommandResult{CommandID: cmd.ID, Accepted: false, Duplicate: true, Status: "rework-dispatched"}, nil
	})
	c.CardAction(m3P4dRetryCardID, "retry")
	v = c.View()
	if v.Notice != "" {
		t.Fatalf("Duplicate=true 的幂等重放应视为成功并清 Notice：%q", v.Notice)
	}
	if v.CardConfirm != nil {
		t.Fatalf("Duplicate 成功不得建立 pendingConfirm：%+v", v.CardConfirm)
	}
	if got := m3TestViewCard(t, v, m3P4dRetryCardID); !reflect.DeepEqual(got, m3P4dRetryCard()) {
		t.Fatalf("Duplicate 成功后不得本地改卡：%+v", got)
	}
	if cmds := f.commandCopies(); len(cmds) != 4 || cmds[3].ID != cmds[0].ID {
		t.Fatalf("Duplicate 成功也应同 actionID：%+v", cmds)
	}
}

// TestM3P4dRetryRejectedWhileDangerousSubmitInFlight 锁定 retry 与 P4c 异步提交中的互斥 guard：
// 默认层 approve 异步提交在飞（CardSubmitting 非 nil）时，CardAction("retry") 沿用「正在提交…」Notice
// 被拒，不调用 sink 发 retry、不破坏 pendingConfirm；提交完成后恢复。
func TestM3P4dRetryRejectedWhileDangerousSubmitInFlight(t *testing.T) {
	approve := m3P4cApproveCard()
	retry := m3P4dRetryCard()
	f := newM3P4bFake(approve, retry)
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

	c.CardAction(approve.ID, "approve")
	c.SetConfirmReason("正在提交的 approve")
	c.SetReviewedDiff(true)
	if !actions.ConfirmCardAction(approve.ID, "approve") {
		t.Fatalf("前置：默认层 approve 应启动异步提交：notice=%q", c.View().Notice)
	}
	m3P4cWaitEntered(t, entered)
	if v := c.View(); v.CardSubmitting == nil {
		t.Fatal("前置：提交中 CardSubmitting 必须非空")
	}

	c.CardAction(retry.ID, "retry")
	v := c.View()
	if !strings.Contains(v.Notice, "正在提交") {
		t.Fatalf("提交中 CardAction(retry) 应 Notice「正在提交…」：%q", v.Notice)
	}
	if v.CardConfirm == nil || v.CardConfirm.Action != "approve" || v.CardConfirm.Reason != "正在提交的 approve" {
		t.Fatalf("提交中 retry 被拒不得破坏原 approve pendingConfirm：%+v", v.CardConfirm)
	}
	for _, cmd := range f.commandCopies() {
		if cmd.Kind == "rework.retry" {
			t.Fatalf("提交中 retry 被拒不得调用 sink：%+v", f.commandCopies())
		}
	}
	if got := len(f.commandCopies()); got != 1 {
		t.Fatalf("提交中 CardAction(retry) 不得新增 sink 调用：%d", got)
	}

	close(release)
	v = m3P4cWaitSubmittingDone(t, c)
	if v.CardSubmitting != nil || v.CardConfirm != nil || v.Notice != "" {
		t.Fatalf("异步 approve 完成后应清提交态/确认/Notice：submitting=%+v confirm=%+v notice=%q", v.CardSubmitting, v.CardConfirm, v.Notice)
	}
	// 提交完成后 retry 可正常直发。
	c.CardAction(retry.ID, "retry")
	if got := len(f.commandCopies()); got != 2 || f.commandCopies()[1].Kind != "rework.retry" {
		t.Fatalf("异步提交完成后 retry 应可直发：%+v", f.commandCopies())
	}
}
