package ui

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// P4c 测试夹具的精确绑定值：所有 payload/actionID/确认区断言都使用这些可辨认的完整原文，
// 防止实现用 cardID/当前 HEAD/截断值冒充候选或候选摘要。
const (
	m3P4cApproveCandidate = "cand-approve-EXACT-0123456789abcdef"
	m3P4cMergeCandidate   = "cand-merge-EXACT-fedcba9876543210"
	m3P4cMergeDigest      = "digest-merge-EXACT-0011223344556677"
)

// m3P4cApproveCard 是一张 Engine P4c 会投影的「待人工复核、approve 动作 enabled」卡。
func m3P4cApproveCard() CardView {
	return CardView{
		ID: "card-approval-run-1-pkg-a-cand", Kind: CardKindApproval, SessionID: "s1", RunID: "run-1", PackageID: "pkg-a",
		Status: "need-human", Blocking: true, Title: "待人工复核",
		Summary: "候选等待人工复核", Reason: "分片缺失，需要人工复核证据",
		Approval: &ApprovalCardView{
			PackageID: "pkg-a", CandidateSHA: m3P4cApproveCandidate,
			GateComplete: false, GatePass: false, ManualOnly: false, EvidenceRequired: true, BlockerBlocked: false,
		},
		Actions: []CardButton{{
			Action: "approve", Label: "人工复核放行", CommandKind: "manual.approve", Enabled: true, Dangerous: true,
		}},
	}
}

// m3P4cMergeCard 是一张 Engine P4c 会投影的「人工待验收候选已登记、merge 动作 enabled」卡。
func m3P4cMergeCard() CardView {
	return CardView{
		ID: "card-merge-run-1-pkg-b-cand", Kind: CardKindMerge, SessionID: "s1", RunID: "run-1", PackageID: "pkg-b",
		Status: "awaiting-acceptance", Blocking: false, Title: "待确认合并",
		Summary: "人工复核已登记，等待确认合并", Reason: "待验收候选已登记，尚未发布",
		Merge: &MergeCardView{
			PackageID: "pkg-b", CandidateSHA: m3P4cMergeCandidate, ExpectedDigest: m3P4cMergeDigest,
			Pending: true, ManualOnly: true, MergeCommit: "", Published: false, WorkMode: "manual",
		},
		Actions: []CardButton{{
			Action: "merge", Label: "确认合并", CommandKind: "package.merge", Enabled: true, Dangerous: true,
		}},
	}
}

// m3P4cPayloadObject 严格校验 payload 是一个 JSON 对象且键集合与 want 完全一致（不多不少），
// 返回原始键值供逐字段类型断言。
func m3P4cPayloadObject(t *testing.T, payload json.RawMessage, want ...string) map[string]json.RawMessage {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatalf("卡片命令 payload 不是合法 JSON 对象: %v (%s)", err, payload)
	}
	if len(raw) != len(want) {
		t.Fatalf("卡片命令 payload 应恰有 %d 个字段 %v，实际 %d 个: %s", len(want), want, len(raw), payload)
	}
	for _, key := range want {
		if _, ok := raw[key]; !ok {
			t.Fatalf("卡片命令 payload 缺少精确字段 %q: %s", key, payload)
		}
	}
	for key := range raw {
		found := false
		for _, w := range want {
			if key == w {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("卡片命令 payload 不应包含字段 %q: %s", key, payload)
		}
	}
	return raw
}

func m3P4cPayloadString(t *testing.T, raw map[string]json.RawMessage, key string) string {
	t.Helper()
	var v string
	if err := json.Unmarshal(raw[key], &v); err != nil {
		t.Fatalf("payload 字段 %q 不是字符串: %v (%s)", key, err, raw[key])
	}
	return v
}

func m3P4cPayloadBool(t *testing.T, raw map[string]json.RawMessage, key string) bool {
	t.Helper()
	var v bool
	if err := json.Unmarshal(raw[key], &v); err != nil {
		t.Fatalf("payload 字段 %q 不是 bool: %v (%s)", key, err, raw[key])
	}
	return v
}

// m3P4cApproveReady 在 fake 上建立 approve 确认并填写原因/复核勾选，返回控制器与确认快照。
func m3P4cApproveReady(t *testing.T, f *m3P4bFake, reason string) (*M3Controller, CardConfirmView) {
	t.Helper()
	c := NewM3Controller(f)
	card := m3P4cApproveCard()
	c.CardAction(card.ID, "approve")
	c.SetConfirmReason(reason)
	c.SetReviewedDiff(true)
	confirm := c.View().CardConfirm
	if confirm == nil || confirm.Action != "approve" || confirm.Reason != reason || !confirm.ReviewedDiff {
		t.Fatalf("前置：approve 确认未就绪：%+v", confirm)
	}
	return c, *confirm
}

// m3P4cMergeReady 在 fake 上建立 merge 确认并填写原因，返回控制器与确认快照。
func m3P4cMergeReady(t *testing.T, f *m3P4bFake, reason string) (*M3Controller, CardConfirmView) {
	t.Helper()
	c := NewM3Controller(f)
	card := m3P4cMergeCard()
	c.CardAction(card.ID, "merge")
	c.SetConfirmReason(reason)
	confirm := c.View().CardConfirm
	if confirm == nil || confirm.Action != "merge" || confirm.Reason != reason {
		t.Fatalf("前置：merge 确认未就绪：%+v", confirm)
	}
	return c, *confirm
}

// TestM3P4cApproveFirstClickOnlyBuildsConfirmAndRequiresReviewedDiff 覆盖 approve 的首次点击、确认区
// 快照、未勾选 ReviewedDiff/空原因拒绝、合法确认的精确 6 键 payload、成功清确认且不本地改卡。
func TestM3P4cApproveFirstClickOnlyBuildsConfirmAndRequiresReviewedDiff(t *testing.T) {
	f := newM3P4bFake(m3P4cApproveCard())
	c := NewM3Controller(f)
	const cardID = "card-approval-run-1-pkg-a-cand"

	// 首次点击：只建立确认，不发送命令，不自动勾选 ReviewedDiff。
	c.CardAction(cardID, "approve")
	confirm := c.View().CardConfirm
	if confirm == nil {
		t.Fatal("CardAction(approve) 应只建立确认")
	}
	if confirm.CardID != cardID || confirm.Action != "approve" || confirm.Label != "人工复核放行" ||
		confirm.CommandKind != "manual.approve" || confirm.Title != "待人工复核" ||
		confirm.RunID != "run-1" || confirm.PackageID != "pkg-a" || confirm.CandidateSHA != m3P4cApproveCandidate ||
		confirm.ExpectedDigest != "" || confirm.Reason != "" ||
		confirm.StepID != "" || confirm.MemberID != "" || confirm.StepStatus != "" ||
		!confirm.NeedReason || !confirm.NeedReviewedDiff || confirm.ReviewedDiff || !confirm.Dangerous {
		t.Fatalf("approve 确认快照不符合契约：%+v", confirm)
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("首次 CardAction(approve) 不得发送命令：%+v", f.commandCopies())
	}
	if got := m3CardRenderActions(m3P4cApproveCard()); len(got) != 1 || got[0].Action != "approve" {
		t.Fatalf("approve 卡应渲染唯一 approve 动作：%+v", got)
	}

	// 空/空白原因：拒绝并保留确认，不发送。
	for _, blank := range []string{"", "   \t "} {
		c.SetConfirmReason(blank)
		if c.ConfirmCardAction(cardID, "approve") {
			t.Fatalf("approve 空原因 %q 必须拒绝", blank)
		}
		if v := c.View(); v.CardConfirm == nil || v.CardConfirm.Reason != blank || !strings.Contains(v.Notice, "原因必填") {
			t.Fatalf("approve 空原因应保留确认并 Notice 原因必填：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("空原因确认不得调用 sink：%+v", f.commandCopies())
	}

	// 填了原因但未勾选 ReviewedDiff：拒绝并保留确认；绝不自动勾选。
	rawReason := "  已逐行复核 diff，同意人工放行  "
	c.SetConfirmReason(rawReason)
	if c.ConfirmCardAction(cardID, "approve") {
		t.Fatal("未勾选 ReviewedDiff 的 approve 必须拒绝")
	}
	if v := c.View(); v.CardConfirm == nil || v.CardConfirm.Reason != rawReason || v.CardConfirm.ReviewedDiff ||
		!strings.Contains(v.Notice, "必须勾选已复核差异") {
		t.Fatalf("未勾选 ReviewedDiff 应保留确认并 Notice 必须勾选：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("未勾选 ReviewedDiff 不得调用 sink：%+v", f.commandCopies())
	}
	// 仅填入 ReviewedDiff=true 仍不发送；必须再次 Confirm。
	c.SetReviewedDiff(true)
	if len(f.commandCopies()) != 0 {
		t.Fatalf("SetReviewedDiff 本身不得发送命令：%+v", f.commandCopies())
	}
	if got := c.View().CardConfirm; got == nil || !got.ReviewedDiff || got.Reason != rawReason {
		t.Fatalf("SetReviewedDiff 应只更新确认快照：%+v", got)
	}

	snapshot := *c.View().CardConfirm
	wantID := m3ManualApproveActionID(snapshot)
	if !c.ConfirmCardAction(cardID, "approve") {
		t.Fatalf("合法 approve 二次确认应成功：notice=%q", c.View().Notice)
	}
	cmds := f.commandCopies()
	if len(cmds) != 1 {
		t.Fatalf("合法 approve 应恰发送 1 条命令：%+v", cmds)
	}
	cmd := cmds[0]
	if cmd.ID != wantID || !strings.HasPrefix(cmd.ID, "wb-card-manual.approve-") {
		t.Fatalf("approve actionID 应为稳定公式结果：got=%q want=%q", cmd.ID, wantID)
	}
	if cmd.Kind != "manual.approve" || cmd.SessionID != "s1" || cmd.RunID != "run-1" {
		t.Fatalf("approve 命令绑定不正确：%+v", cmd)
	}
	raw := m3P4cPayloadObject(t, cmd.Payload, "packageId", "candidateSha", "reviewedDiff", "confirmed", "reason", "actor")
	if got := m3P4cPayloadString(t, raw, "packageId"); got != "pkg-a" {
		t.Fatalf("approve packageId 应为冻结 PackageID：%q", got)
	}
	if got := m3P4cPayloadString(t, raw, "candidateSha"); got != m3P4cApproveCandidate {
		t.Fatalf("approve candidateSha 应为精确候选：%q", got)
	}
	if !m3P4cPayloadBool(t, raw, "reviewedDiff") {
		t.Fatal("approve payload 的 reviewedDiff 必须为 true")
	}
	if !m3P4cPayloadBool(t, raw, "confirmed") {
		t.Fatal("approve payload 的 confirmed 必须为 true")
	}
	if got := m3P4cPayloadString(t, raw, "reason"); got != rawReason {
		t.Fatalf("approve reason 应保留用户原文（不 trim）：got=%q want=%q", got, rawReason)
	}
	if got := m3P4cPayloadString(t, raw, "actor"); got != "local-user" {
		t.Fatalf("approve actor 应为 local-user：%q", got)
	}

	// 成功：清确认与 Notice，不本地改卡（仍为 Engine 给的 enabled/未发布状态）。
	v := c.View()
	if v.CardConfirm != nil || v.Notice != "" {
		t.Fatalf("approve 成功后应清确认与 Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
	}
	card := m3TestViewCard(t, v, cardID)
	if card.Kind != CardKindApproval || card.Approval == nil || card.Approval.CandidateSHA != m3P4cApproveCandidate ||
		len(card.Actions) != 1 || !card.Actions[0].Enabled {
		t.Fatalf("approve 成功后不得本地改卡/伪造状态：%+v", card)
	}
}

// TestM3P4cMergeFirstClickOnlyBuildsConfirmAndExactPayload 覆盖 merge 的首次点击、确认区快照（含
// ManualOnly/WorkMode）、空原因拒绝、ReviewedDiff 被忽略、合法确认的精确 6 键 payload、成功不本地发布。
func TestM3P4cMergeFirstClickOnlyBuildsConfirmAndExactPayload(t *testing.T) {
	f := newM3P4bFake(m3P4cMergeCard())
	c := NewM3Controller(f)
	const cardID = "card-merge-run-1-pkg-b-cand"

	c.CardAction(cardID, "merge")
	confirm := c.View().CardConfirm
	if confirm == nil {
		t.Fatal("CardAction(merge) 应只建立确认")
	}
	if confirm.CardID != cardID || confirm.Action != "merge" || confirm.Label != "确认合并" ||
		confirm.CommandKind != "package.merge" || confirm.Title != "待确认合并" ||
		confirm.RunID != "run-1" || confirm.PackageID != "pkg-b" ||
		confirm.CandidateSHA != m3P4cMergeCandidate || confirm.ExpectedDigest != m3P4cMergeDigest ||
		!confirm.ManualOnly || confirm.WorkMode != "manual" || confirm.Reason != "" ||
		confirm.StepID != "" || confirm.MemberID != "" || confirm.StepStatus != "" ||
		!confirm.NeedReason || confirm.NeedReviewedDiff || confirm.ReviewedDiff || !confirm.Dangerous {
		t.Fatalf("merge 确认快照不符合契约：%+v", confirm)
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("首次 CardAction(merge) 不得发送命令：%+v", f.commandCopies())
	}

	// 空/空白原因：merge 在 UI 侧同样必填，拒绝并保留确认。
	for _, blank := range []string{"", " \t "} {
		c.SetConfirmReason(blank)
		if c.ConfirmCardAction(cardID, "merge") {
			t.Fatalf("merge 空原因 %q 必须拒绝", blank)
		}
		if v := c.View(); v.CardConfirm == nil || v.CardConfirm.Reason != blank || !strings.Contains(v.Notice, "原因必填") {
			t.Fatalf("merge 空原因应保留确认并 Notice 原因必填：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("空原因 merge 确认不得调用 sink：%+v", f.commandCopies())
	}

	// merge 忽略 ReviewedDiff：即使程序性设为 true（界面不会显示 checkbox），也按原值发送且 payload 无该键。
	rawReason := "  已核对候选与摘要，确认合并  "
	c.SetConfirmReason(rawReason)
	c.SetReviewedDiff(true)
	if len(f.commandCopies()) != 0 {
		t.Fatalf("SetReviewedDiff 不得发送 merge：%+v", f.commandCopies())
	}
	snapshot := *c.View().CardConfirm
	wantID := m3PackageMergeActionID(snapshot)
	if !c.ConfirmCardAction(cardID, "merge") {
		t.Fatalf("合法 merge 二次确认应成功（ReviewedDiff 被忽略）：notice=%q", c.View().Notice)
	}
	cmds := f.commandCopies()
	if len(cmds) != 1 {
		t.Fatalf("合法 merge 应恰发送 1 条命令：%+v", cmds)
	}
	cmd := cmds[0]
	if cmd.ID != wantID || !strings.HasPrefix(cmd.ID, "wb-card-package.merge-") {
		t.Fatalf("merge actionID 应为稳定公式结果：got=%q want=%q", cmd.ID, wantID)
	}
	if cmd.Kind != "package.merge" || cmd.SessionID != "s1" || cmd.RunID != "run-1" {
		t.Fatalf("merge 命令绑定不正确：%+v", cmd)
	}
	raw := m3P4cPayloadObject(t, cmd.Payload, "packageId", "candidateSha", "expectedDigest", "confirmed", "reason", "actor")
	if got := m3P4cPayloadString(t, raw, "packageId"); got != "pkg-b" {
		t.Fatalf("merge packageId 应为冻结 PackageID：%q", got)
	}
	if got := m3P4cPayloadString(t, raw, "candidateSha"); got != m3P4cMergeCandidate {
		t.Fatalf("merge candidateSha 应为精确候选：%q", got)
	}
	if got := m3P4cPayloadString(t, raw, "expectedDigest"); got != m3P4cMergeDigest {
		t.Fatalf("merge expectedDigest 应为精确摘要：%q", got)
	}
	if !m3P4cPayloadBool(t, raw, "confirmed") {
		t.Fatal("merge payload 的 confirmed 必须为 true")
	}
	if got := m3P4cPayloadString(t, raw, "reason"); got != rawReason {
		t.Fatalf("merge reason 应保留用户原文（不 trim）：got=%q want=%q", got, rawReason)
	}
	if got := m3P4cPayloadString(t, raw, "actor"); got != "local-user" {
		t.Fatalf("merge actor 应为 local-user：%q", got)
	}

	// 成功：清确认与 Notice，不本地改卡/不本地 published。
	v := c.View()
	if v.CardConfirm != nil || v.Notice != "" {
		t.Fatalf("merge 成功后应清确认与 Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
	}
	card := m3TestViewCard(t, v, cardID)
	if card.Merge == nil || card.Merge.Published || card.Merge.MergeCommit != "" ||
		card.Merge.Pending != true || card.Status != "awaiting-acceptance" || !card.Actions[0].Enabled {
		t.Fatalf("merge 成功后不得本地标 published/改卡：%+v merge=%+v", card, card.Merge)
	}
}

// TestM3P4cActionIDsStableAndCoverBindings 验证 approve/merge 的 actionID：同绑定同内容重复得到同 ID
// （成功但 provider 未刷新时再次确认仍同 ID，由 Engine ledger 去重），改原因/候选/摘要/PackageID/RunID
// 任一换新 ID；approve 公式覆盖 ReviewedDiff=true；merge 公式不含 ReviewedDiff；不依赖时间/随机。
func TestM3P4cActionIDsStableAndCoverBindings(t *testing.T) {
	// approve：同卡同原因同勾选，两次确认（provider 未刷新）→ 同 ID。
	f := newM3P4bFake(m3P4cApproveCard())
	c, first := m3P4cApproveReady(t, f, "同原因 approve")
	if !c.ConfirmCardAction(first.CardID, "approve") {
		t.Fatalf("第一次 approve 应成功：%q", c.View().Notice)
	}
	// 成功但 fake provider 未刷新，按钮仍 enabled：再次 CardAction + 同原因/勾选 → 同 ID。
	c.CardAction(first.CardID, "approve")
	c.SetConfirmReason("同原因 approve")
	c.SetReviewedDiff(true)
	if !c.ConfirmCardAction(first.CardID, "approve") {
		t.Fatalf("同内容再次 approve 应成功：%q", c.View().Notice)
	}
	cmds := f.commandCopies()
	if len(cmds) != 2 || cmds[0].ID != m3ManualApproveActionID(first) || cmds[1].ID != cmds[0].ID {
		t.Fatalf("同绑定同内容 approve 重复应得同 ID：%q / %q，want %q", cmds[0].ID, cmds[1].ID, m3ManualApproveActionID(first))
	}
	// 改原因 → 新 ID。
	c.CardAction(first.CardID, "approve")
	c.SetConfirmReason("换了原因 approve")
	c.SetReviewedDiff(true)
	second := *c.View().CardConfirm
	if !c.ConfirmCardAction(first.CardID, "approve") {
		t.Fatalf("新原因 approve 应成功：%q", c.View().Notice)
	}
	cmds = f.commandCopies()
	if cmds[2].ID == cmds[0].ID || cmds[2].ID != m3ManualApproveActionID(second) {
		t.Fatalf("改原因应换新 actionID：old=%q new=%q want=%q", cmds[0].ID, cmds[2].ID, m3ManualApproveActionID(second))
	}

	// approve 公式直接覆盖绑定：候选/PackageID/RunID/Reason 任一变化换 ID；ReviewedDiff 固定 true。
	base := first
	variants := map[string]func(*CardConfirmView){
		"candidate": func(x *CardConfirmView) { x.CandidateSHA = "cand-other" },
		"package":   func(x *CardConfirmView) { x.PackageID = "pkg-other" },
		"run":       func(x *CardConfirmView) { x.RunID = "run-other" },
		"reason":    func(x *CardConfirmView) { x.Reason = "other-reason" },
	}
	baseID := m3ManualApproveActionID(base)
	for name, edit := range variants {
		cp := base
		edit(&cp)
		if got := m3ManualApproveActionID(cp); got == baseID {
			t.Fatalf("approve actionID 未覆盖绑定 %s：%q", name, got)
		}
	}
	// 复核勾选只是发送前置条件；approve 公式始终绑定 reviewedDiff=true（不能靠改字段绕过）。
	notReviewed := base
	notReviewed.ReviewedDiff = false
	if m3ManualApproveActionID(notReviewed) != baseID {
		t.Fatal("approve actionID 的 reviewedDiff 维度应为固定 true 授权绑定，不随未授权字段变化")
	}

	// merge：同内容重复同 ID；改原因/候选/摘要/包/run → 新 ID；ReviewedDiff 不参与。
	mf := newM3P4bFake(m3P4cMergeCard())
	mc, mfirst := m3P4cMergeReady(t, mf, "同原因 merge")
	if !mc.ConfirmCardAction(mfirst.CardID, "merge") {
		t.Fatalf("第一次 merge 应成功：%q", mc.View().Notice)
	}
	mc.CardAction(mfirst.CardID, "merge")
	mc.SetConfirmReason("同原因 merge")
	if !mc.ConfirmCardAction(mfirst.CardID, "merge") {
		t.Fatalf("同内容再次 merge 应成功：%q", mc.View().Notice)
	}
	mcmds := mf.commandCopies()
	if len(mcmds) != 2 || mcmds[0].ID != m3PackageMergeActionID(mfirst) || mcmds[1].ID != mcmds[0].ID {
		t.Fatalf("同绑定同内容 merge 重复应得同 ID：%q / %q want %q", mcmds[0].ID, mcmds[1].ID, m3PackageMergeActionID(mfirst))
	}
	mbase := mfirst
	mbaseID := m3PackageMergeActionID(mbase)
	mvariants := map[string]func(*CardConfirmView){
		"candidate": func(x *CardConfirmView) { x.CandidateSHA = "cand-other" },
		"digest":    func(x *CardConfirmView) { x.ExpectedDigest = "digest-other" },
		"package":   func(x *CardConfirmView) { x.PackageID = "pkg-other" },
		"run":       func(x *CardConfirmView) { x.RunID = "run-other" },
		"reason":    func(x *CardConfirmView) { x.Reason = "other-reason" },
	}
	for name, edit := range mvariants {
		cp := mbase
		edit(&cp)
		if got := m3PackageMergeActionID(cp); got == mbaseID {
			t.Fatalf("merge actionID 未覆盖绑定 %s：%q", name, got)
		}
	}
	reviewed := mbase
	reviewed.ReviewedDiff = true
	if m3PackageMergeActionID(reviewed) != mbaseID {
		t.Fatal("merge actionID 不应包含 ReviewedDiff（merge 忽略该字段）")
	}
}

// TestM3P4cActionRejectsUnavailableOrUnwired 验证：
//   - approve 仅接受 approval 卡 + approve 动作；缺失 Approval/空候选/包不一致/已终结只读/disabled 真实原因；
//   - merge 仅接受 merge 卡 + merge 动作；未登记/已发布/WorkMode=auto/空摘要/包不一致/disabled 真实原因；
//   - manual.rework/unknown 即使 Enabled 也不确认、不发送、不渲染；answer 仍只经 SubmitCardAnswer；
//   - P4d-1 review retry 是独立非危险直发路径（只渲染唯一非危险 retry，不由 P4c 危险确认入口处理）；
//   - 渲染助手：disabled 带真实原因才渲染禁用按钮，Enabled 但目标不完整/已发布/已终结不显示可点按钮。
func TestM3P4cActionRejectsUnavailableOrUnwired(t *testing.T) {
	cases := []struct {
		name       string
		card       CardView
		action     string
		wantNotice string
	}{
		{"approve disabled with reason", func() CardView {
			card := m3P4cApproveCard()
			card.Actions[0].Enabled = false
			card.Actions[0].DisabledReason = "gate 仍有 blocker，人工放行不可用"
			return card
		}(), "approve", "gate 仍有 blocker，人工放行不可用"},
		{"approve missing payload", func() CardView {
			card := m3P4cApproveCard()
			card.Approval = nil
			return card
		}(), "approve", "CandidateSHA"},
		{"approve blank candidate", func() CardView {
			card := m3P4cApproveCard()
			card.Approval.CandidateSHA = "  "
			return card
		}(), "approve", "CandidateSHA"},
		{"approve blocker still marked enabled", func() CardView {
			card := m3P4cApproveCard()
			card.Approval.BlockerBlocked = true
			return card
		}(), "approve", "blocker/失败分片"},
		{"approve missing package id", func() CardView {
			card := m3P4cApproveCard()
			card.PackageID = ""
			card.Approval.PackageID = ""
			return card
		}(), "approve", "PackageID"},
		{"approve package id mismatch", func() CardView {
			card := m3P4cApproveCard()
			card.PackageID = "pkg-other"
			return card
		}(), "approve", "PackageID"},
		{"approve already passed", func() CardView {
			card := m3P4cApproveCard()
			card.Status = "passed"
			card.Actions[0].DisabledReason = "已通过，等待合并确认"
			return card
		}(), "approve", "已通过，等待合并确认"},
		{"approve already published", func() CardView {
			card := m3P4cApproveCard()
			card.Status = "published"
			return card
		}(), "approve", "published"},
		{"approve already awaiting acceptance", func() CardView {
			card := m3P4cApproveCard()
			card.Status = "awaiting-acceptance"
			return card
		}(), "approve", "awaiting-acceptance"},
		{"approve wrong command kind", func() CardView {
			card := m3P4cApproveCard()
			card.Actions[0].CommandKind = "review.approve"
			return card
		}(), "approve", "不在 P4c 白名单"},
		{"merge disabled with reason", func() CardView {
			card := m3P4cMergeCard()
			card.Actions[0].Enabled = false
			card.Actions[0].DisabledReason = "写域尚未闭合，暂不能合并"
			return card
		}(), "merge", "写域尚未闭合，暂不能合并"},
		{"merge missing payload", func() CardView {
			card := m3P4cMergeCard()
			card.Merge = nil
			return card
		}(), "merge", "合并详情"},
		{"merge not registered", func() CardView {
			card := m3P4cMergeCard()
			card.Merge.Pending = false
			return card
		}(), "merge", "尚未登记"},
		{"merge published", func() CardView {
			card := m3P4cMergeCard()
			card.Merge.Published = true
			card.Merge.MergeCommit = "merge-commit-sha"
			card.Status = "published"
			card.Actions[0].DisabledReason = "已发布，不能重复合并"
			return card
		}(), "merge", "已发布"},
		{"merge work auto", func() CardView {
			card := m3P4cMergeCard()
			card.Merge.WorkMode = "auto"
			card.Actions[0].DisabledReason = "work=auto 由引擎自动合并，不提供人工合并"
			return card
		}(), "merge", "work=auto"},
		{"merge empty work mode", func() CardView {
			card := m3P4cMergeCard()
			card.Merge.WorkMode = ""
			return card
		}(), "merge", "work=manual"},
		{"merge blank digest", func() CardView {
			card := m3P4cMergeCard()
			card.Merge.ExpectedDigest = "  "
			return card
		}(), "merge", "ExpectedDigest"},
		{"merge blank candidate", func() CardView {
			card := m3P4cMergeCard()
			card.Merge.CandidateSHA = "  "
			return card
		}(), "merge", "CandidateSHA"},
		{"merge missing package id", func() CardView {
			card := m3P4cMergeCard()
			card.PackageID = ""
			card.Merge.PackageID = ""
			return card
		}(), "merge", "PackageID"},
		{"merge package id mismatch", func() CardView {
			card := m3P4cMergeCard()
			card.PackageID = "pkg-other"
			return card
		}(), "merge", "PackageID"},
		{"merge wrong command kind", func() CardView {
			card := m3P4cMergeCard()
			card.Actions[0].CommandKind = "review.merge"
			return card
		}(), "merge", "不在 P4c 白名单"},
		{"wrong card kind for approve", m3P4cMergeCard(), "approve", "当前没有该动作"},
		{"wrong card kind for merge", m3P4cApproveCard(), "merge", "当前没有该动作"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newM3P4bFake(tc.card)
			c := NewM3Controller(f)
			c.CardAction(tc.card.ID, tc.action)
			v := c.View()
			if v.CardConfirm != nil {
				t.Fatalf("不可用/非法动作不得建立确认：%+v", v.CardConfirm)
			}
			if !strings.Contains(v.Notice, tc.wantNotice) {
				t.Fatalf("Notice 应包含真实原因 %q：%q", tc.wantNotice, v.Notice)
			}
			if len(f.commandCopies()) != 0 {
				t.Fatalf("被拒的 CardAction 不得调用 sink：%+v", f.commandCopies())
			}
		})
	}

	// disabled 带真实原因 → 渲染为禁用按钮（可显示原因）；Enabled 但缺少目标 → 不显示可点按钮。
	disabled := m3P4cApproveCard()
	disabled.Actions[0].Enabled = false
	disabled.Actions[0].DisabledReason = "gate 仍有 blocker，人工放行不可用"
	if got := m3CardRenderActions(disabled); len(got) != 1 || got[0].Enabled {
		t.Fatalf("disabled approve 带原因应渲染禁用按钮：%+v", got)
	}
	disabledNoReason := m3P4cApproveCard()
	disabledNoReason.Actions[0].Enabled = false
	disabledNoReason.Actions[0].DisabledReason = "   "
	if got := m3CardRenderActions(disabledNoReason); len(got) != 0 {
		t.Fatalf("disabled 且无原因的 approve 不得渲染按钮：%+v", got)
	}
	missingTarget := m3P4cApproveCard()
	missingTarget.Approval = nil
	if got := m3CardRenderActions(missingTarget); len(got) != 0 {
		t.Fatalf("Enabled 但缺少审批目标的 approve 不得显示为可点按钮：%+v", got)
	}
	for _, status := range []string{"passed", "published", "awaiting-acceptance", "done"} {
		card := m3P4cApproveCard()
		card.Status = status
		if got := m3CardRenderActions(card); len(got) != 0 {
			t.Fatalf("approval 状态 %q 只读，不得渲染按钮：%+v", status, got)
		}
	}
	publishedMerge := m3P4cMergeCard()
	publishedMerge.Merge.Published = true
	publishedMerge.Merge.MergeCommit = "merge-commit-sha"
	publishedMerge.Status = "published"
	if got := m3CardRenderActions(publishedMerge); len(got) != 0 {
		t.Fatalf("published merge 卡只读，不得渲染可点按钮：%+v", got)
	}
	unregisteredMerge := m3P4cMergeCard()
	unregisteredMerge.Merge.Pending = false
	unregisteredMerge.Actions[0].Enabled = false
	unregisteredMerge.Actions[0].DisabledReason = "尚未登记待验收候选"
	if got := m3CardRenderActions(unregisteredMerge); len(got) != 1 || got[0].Enabled {
		t.Fatalf("未登记 merge disabled 带原因应渲染禁用按钮：%+v", got)
	}
	autoMerge := m3P4cMergeCard()
	autoMerge.Merge.WorkMode = "auto"
	if got := m3CardRenderActions(autoMerge); len(got) != 0 {
		t.Fatalf("work=auto 的 merge 即使误标 Enabled 也不得渲染可点按钮：%+v", got)
	}

	// review 卡上的 rework（manual.rework）在 P4d-2 已接线为危险动作，但 review 不是合法宿主：仍不确认、
	// 不发送、不渲染，Notice 给出真实卡型原因；未知动作仍按「未接线」拒绝。answer 仍只引导 SubmitCardAnswer。
	unwired := CardView{
		ID: "card-review-p4d", Kind: CardKindReview, SessionID: "s1", RunID: "run-1", PackageID: "pkg-c",
		Status: "incomplete", Title: "审阅结论", Review: &ReviewCardView{Verdict: "incomplete"},
		Actions: []CardButton{
			{Action: "rework", Label: "打回", CommandKind: "manual.rework", Enabled: true, Dangerous: true},
			{Action: "unknown", Label: "未知", CommandKind: "whatever", Enabled: true, Dangerous: true},
		},
	}
	f := newM3P4bFake(unwired, m3P4bQuestionCard())
	c := NewM3Controller(f)
	for _, tc := range []struct{ action, want string }{
		{"rework", "只有人工复核卡或合并卡可提交人工打回"},
		{"unknown", "P4d 未接线"},
	} {
		action := tc.action
		c.CardAction(unwired.ID, action)
		if v := c.View(); v.CardConfirm != nil || !strings.Contains(v.Notice, tc.want) {
			t.Fatalf("动作 %q 不得设确认，应 Notice %q：confirm=%+v notice=%q", action, tc.want, v.CardConfirm, v.Notice)
		}
	}
	if got := m3CardRenderActions(unwired); len(got) != 0 {
		t.Fatalf("review 卡的 rework/未知动作不得渲染按钮：%+v", got)
	}
	// P4d-1：review 卡上 enabled 的 retry 是唯一非危险直发动作（只渲染 retry；不显示需确认）。
	retryable := CardView{
		ID: "card-review-retry", Kind: CardKindReview, SessionID: "s1", RunID: "run-1", PackageID: "pkg-c",
		Status: "incomplete", Title: "审阅结论", Review: &ReviewCardView{Verdict: "incomplete"},
		Actions: []CardButton{
			{Action: "retry", Label: "重试打回", CommandKind: "rework.retry", Enabled: true},
			{Action: "rework", Label: "打回", CommandKind: "manual.rework", Enabled: true, Dangerous: true},
			{Action: "unknown", Label: "未知", CommandKind: "whatever", Enabled: true, Dangerous: true},
		},
	}
	if got := m3CardRenderActions(retryable); len(got) != 1 || got[0].Action != "retry" ||
		got[0].CommandKind != "rework.retry" || got[0].Dangerous {
		t.Fatalf("review 卡应只渲染唯一非危险 retry 动作：%+v", got)
	}
	// answer 动作仍然只经 SubmitCardAnswer。
	c.CardAction("card-q-1", "answer")
	if v := c.View(); v.CardConfirm != nil || !strings.Contains(v.Notice, "SubmitCardAnswer") {
		t.Fatalf("CardAction(answer) 不得设确认，应引导 SubmitCardAnswer：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
	}
	// 同一张卡上混入不支持动作时，仍只渲染该卡型唯一的白名单动作。
	mixed := m3P4cMergeCard()
	mixed.Actions = append(mixed.Actions,
		CardButton{Action: "approve", Label: "放行", CommandKind: "manual.approve", Enabled: true, Dangerous: true},
		CardButton{Action: "retry", Label: "重试", CommandKind: "rework.retry", Enabled: true},
	)
	if got := m3CardRenderActions(mixed); len(got) != 1 || got[0].Action != "merge" {
		t.Fatalf("merge 卡只应渲染 merge 动作：%+v", got)
	}
	if len(f.commandCopies()) != 0 {
		t.Fatalf("以上未接线/非法动作不得调用 sink：%+v", f.commandCopies())
	}
}

// TestM3P4cConfirmRevalidatesLatestView 验证确认期间最新 View 变化：approve 的候选/状态/禁用/包/RunID/
// 卡消失，merge 的候选/ExpectedDigest/Published/Pending/WorkMode/禁用/包/RunID/卡消失；一律拒绝发送、
// Notice 真实原因、保留原确认输入；状态恢复后可重试成功。
func TestM3P4cConfirmRevalidatesLatestView(t *testing.T) {
	const reason = "确认期间状态变化测试"

	t.Run("approve candidate changes then restores", func(t *testing.T) {
		f := newM3P4bFake(m3P4cApproveCard())
		c, confirm := m3P4cApproveReady(t, f, reason)
		moved := m3P4cApproveCard()
		moved.Approval.CandidateSHA = "cand-approve-OTHER"
		f.setCardsFor("s1", []CardView{moved})
		if c.ConfirmCardAction(confirm.CardID, "approve") {
			t.Fatal("确认期间 CandidateSHA 变化必须拒绝发送")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("候选变化不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if !strings.Contains(v.Notice, "CandidateSHA 已变化") {
			t.Fatalf("Notice 应说明 CandidateSHA 已变化：%q", v.Notice)
		}
		if v.CardConfirm == nil || v.CardConfirm.CandidateSHA != confirm.CandidateSHA || v.CardConfirm.Reason != reason || !v.CardConfirm.ReviewedDiff {
			t.Fatalf("候选变化拒绝后应保留原确认目标/原因/勾选：%+v", v.CardConfirm)
		}
		f.setCardsFor("s1", []CardView{m3P4cApproveCard()})
		if !c.ConfirmCardAction(confirm.CardID, "approve") {
			t.Fatalf("恢复原候选后确认应成功：%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("恢复后应恰发送 1 条命令：%d", len(cmds))
		}
		raw := m3P4cPayloadObject(t, cmds[0].Payload, "packageId", "candidateSha", "reviewedDiff", "confirmed", "reason", "actor")
		if got := m3P4cPayloadString(t, raw, "candidateSha"); got != confirm.CandidateSHA {
			t.Fatalf("payload 必须使用已展示/已确认的原候选：%q", got)
		}
	})

	t.Run("approve becomes terminal or disabled", func(t *testing.T) {
		variants := []struct {
			name string
			edit func(*CardView)
			want string
		}{
			{"passed", func(card *CardView) {
				card.Status = "passed"
				card.Actions[0].Enabled = false
				card.Actions[0].DisabledReason = "人工复核已通过，等待合并确认"
			}, "人工复核已通过，等待合并确认"},
			{"published", func(card *CardView) {
				card.Status = "published"
				card.Actions[0].DisabledReason = "工作包已发布，不能再次放行"
			}, "工作包已发布，不能再次放行"},
			{"awaiting-acceptance", func(card *CardView) {
				card.Status = "awaiting-acceptance"
			}, "awaiting-acceptance"},
			{"disabled", func(card *CardView) {
				card.Actions[0].Enabled = false
				card.Actions[0].DisabledReason = "gate 仍有 blocker，人工放行不可用"
			}, "gate 仍有 blocker，人工放行不可用"},
			// 异常 provider 在 blocker 出现后仍误标 Enabled=true：UI 防线也必须拒绝，不得人工覆盖 blocker。
			{"blocker appears while still enabled", func(card *CardView) {
				card.Approval.BlockerBlocked = true
			}, "blocker/失败分片"},
		}
		for _, tc := range variants {
			t.Run(tc.name, func(t *testing.T) {
				f := newM3P4bFake(m3P4cApproveCard())
				c, confirm := m3P4cApproveReady(t, f, reason)
				moved := m3P4cApproveCard()
				tc.edit(&moved)
				f.setCardsFor("s1", []CardView{moved})
				if c.ConfirmCardAction(confirm.CardID, "approve") {
					t.Fatalf("approve 变为 %s 后必须拒绝发送", tc.name)
				}
				if len(f.commandCopies()) != 0 {
					t.Fatalf("approve %s 后不得调用 sink：%+v", tc.name, f.commandCopies())
				}
				v := c.View()
				if !strings.Contains(v.Notice, tc.want) {
					t.Fatalf("Notice 应包含真实原因 %q：%q", tc.want, v.Notice)
				}
				if v.CardConfirm == nil || v.CardConfirm.Reason != reason || !v.CardConfirm.ReviewedDiff {
					t.Fatalf("approve %s 拒绝后应保留确认输入：%+v", tc.name, v.CardConfirm)
				}
			})
		}
	})

	t.Run("approve run/package identity changes or payload missing", func(t *testing.T) {
		cases := []struct {
			name string
			edit func(*CardView)
			want string
		}{
			{"run", func(card *CardView) { card.RunID = "run-2" }, "RunID 已变化"},
			{"package", func(card *CardView) {
				card.PackageID = "pkg-other"
				card.Approval.PackageID = "pkg-other"
			}, "PackageID 已变化"},
			{"package mismatch", func(card *CardView) { card.PackageID = "pkg-other" }, "PackageID 不一致"},
			{"missing approval", func(card *CardView) { card.Approval = nil }, "CandidateSHA"},
			{"card disappears", func(card *CardView) { card.ID = "card-unrelated" }, "已不在当前会话视图"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newM3P4bFake(m3P4cApproveCard())
				c, confirm := m3P4cApproveReady(t, f, reason)
				moved := m3P4cApproveCard()
				tc.edit(&moved)
				f.setCardsFor("s1", []CardView{moved})
				if c.ConfirmCardAction(confirm.CardID, "approve") {
					t.Fatalf("approve 确认期间 %s 变化必须拒绝发送", tc.name)
				}
				if len(f.commandCopies()) != 0 {
					t.Fatalf("approve %s 变化不得调用 sink：%+v", tc.name, f.commandCopies())
				}
				v := c.View()
				if !strings.Contains(v.Notice, tc.want) {
					t.Fatalf("Notice 应包含 %q：%q", tc.want, v.Notice)
				}
				if v.CardConfirm == nil || v.CardConfirm.Reason != reason || v.CardConfirm.CandidateSHA != confirm.CandidateSHA {
					t.Fatalf("approve %s 拒绝后应保留原确认：%+v", tc.name, v.CardConfirm)
				}
			})
		}
	})

	t.Run("merge candidate or digest changes", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			edit func(*CardView)
			want string
		}{
			{"candidate", func(card *CardView) { card.Merge.CandidateSHA = "cand-merge-OTHER" }, "CandidateSHA 已变化"},
			{"digest", func(card *CardView) { card.Merge.ExpectedDigest = "digest-merge-OTHER" }, "ExpectedDigest 已变化"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newM3P4bFake(m3P4cMergeCard())
				c, confirm := m3P4cMergeReady(t, f, reason)
				moved := m3P4cMergeCard()
				tc.edit(&moved)
				f.setCardsFor("s1", []CardView{moved})
				if c.ConfirmCardAction(confirm.CardID, "merge") {
					t.Fatalf("merge 确认期间 %s 变化必须拒绝发送", tc.name)
				}
				if len(f.commandCopies()) != 0 {
					t.Fatalf("merge %s 变化不得调用 sink：%+v", tc.name, f.commandCopies())
				}
				v := c.View()
				if !strings.Contains(v.Notice, tc.want) {
					t.Fatalf("Notice 应包含 %q：%q", tc.want, v.Notice)
				}
				if v.CardConfirm == nil || v.CardConfirm.CandidateSHA != confirm.CandidateSHA ||
					v.CardConfirm.ExpectedDigest != confirm.ExpectedDigest || v.CardConfirm.Reason != reason {
					t.Fatalf("merge %s 拒绝后应保留原冻结目标：%+v", tc.name, v.CardConfirm)
				}
			})
		}
	})

	t.Run("merge becomes published/pending false/work auto/disabled", func(t *testing.T) {
		cases := []struct {
			name string
			edit func(*CardView)
			want string
		}{
			{"published", func(card *CardView) {
				card.Merge.Published = true
				card.Merge.MergeCommit = "merge-commit-sha"
				card.Status = "published"
				card.Actions[0].DisabledReason = "已发布，不能重复合并"
			}, "已发布，不能重复合并"},
			{"pending false", func(card *CardView) { card.Merge.Pending = false }, "尚未登记"},
			{"work auto disabled", func(card *CardView) {
				card.Merge.WorkMode = "auto"
				card.Actions[0].DisabledReason = "work=auto 由引擎自动合并，不提供人工合并"
			}, "work=auto"},
			{"work auto still enabled", func(card *CardView) { card.Merge.WorkMode = "auto" }, "仅 work=manual"},
			{"work empty", func(card *CardView) { card.Merge.WorkMode = "" }, "仅 work=manual"},
			{"disabled", func(card *CardView) {
				card.Actions[0].Enabled = false
				card.Actions[0].DisabledReason = "写域尚未闭合，暂不能合并"
			}, "写域尚未闭合，暂不能合并"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newM3P4bFake(m3P4cMergeCard())
				c, confirm := m3P4cMergeReady(t, f, reason)
				moved := m3P4cMergeCard()
				tc.edit(&moved)
				f.setCardsFor("s1", []CardView{moved})
				if c.ConfirmCardAction(confirm.CardID, "merge") {
					t.Fatalf("merge 变为 %s 后必须拒绝发送", tc.name)
				}
				if len(f.commandCopies()) != 0 {
					t.Fatalf("merge %s 后不得调用 sink：%+v", tc.name, f.commandCopies())
				}
				v := c.View()
				if !strings.Contains(v.Notice, tc.want) {
					t.Fatalf("Notice 应包含真实原因 %q：%q", tc.want, v.Notice)
				}
				if v.CardConfirm == nil || v.CardConfirm.CandidateSHA != confirm.CandidateSHA ||
					v.CardConfirm.ExpectedDigest != confirm.ExpectedDigest || v.CardConfirm.Reason != reason {
					t.Fatalf("merge %s 拒绝后应保留原确认：%+v", tc.name, v.CardConfirm)
				}
			})
		}
	})

	t.Run("merge identity/payload/card changes", func(t *testing.T) {
		cases := []struct {
			name string
			edit func(*CardView)
			want string
		}{
			{"run", func(card *CardView) { card.RunID = "run-2" }, "RunID 已变化"},
			{"package", func(card *CardView) {
				card.PackageID = "pkg-other"
				card.Merge.PackageID = "pkg-other"
			}, "PackageID 已变化"},
			{"package mismatch", func(card *CardView) { card.PackageID = "pkg-other" }, "PackageID 不一致"},
			{"missing merge", func(card *CardView) { card.Merge = nil }, "合并详情"},
			{"card disappears", func(card *CardView) { card.ID = "card-unrelated" }, "已不在当前会话视图"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newM3P4bFake(m3P4cMergeCard())
				c, confirm := m3P4cMergeReady(t, f, reason)
				moved := m3P4cMergeCard()
				tc.edit(&moved)
				f.setCardsFor("s1", []CardView{moved})
				if c.ConfirmCardAction(confirm.CardID, "merge") {
					t.Fatalf("merge 确认期间 %s 变化必须拒绝发送", tc.name)
				}
				if len(f.commandCopies()) != 0 {
					t.Fatalf("merge %s 变化不得调用 sink：%+v", tc.name, f.commandCopies())
				}
				v := c.View()
				if !strings.Contains(v.Notice, tc.want) {
					t.Fatalf("Notice 应包含 %q：%q", tc.want, v.Notice)
				}
				if v.CardConfirm == nil || v.CardConfirm.Reason != reason || v.CardConfirm.CandidateSHA != confirm.CandidateSHA {
					t.Fatalf("merge %s 拒绝后应保留原确认：%+v", tc.name, v.CardConfirm)
				}
			})
		}
	})

	t.Run("merge recovery after restore", func(t *testing.T) {
		f := newM3P4bFake(m3P4cMergeCard())
		c, confirm := m3P4cMergeReady(t, f, reason)
		disabled := m3P4cMergeCard()
		disabled.Actions[0].Enabled = false
		disabled.Actions[0].DisabledReason = "状态已变化：写域尚未闭合"
		f.setCardsFor("s1", []CardView{disabled})
		if c.ConfirmCardAction(confirm.CardID, "merge") {
			t.Fatal("禁用时 merge 必须拒绝")
		}
		f.setCardsFor("s1", []CardView{m3P4cMergeCard()})
		if !c.ConfirmCardAction(confirm.CardID, "merge") {
			t.Fatalf("状态恢复后 merge 确认应成功：%q", c.View().Notice)
		}
		if len(f.commandCopies()) != 1 || c.View().CardConfirm != nil {
			t.Fatalf("恢复后应发送一次并清确认：cmds=%d confirm=%+v", len(f.commandCopies()), c.View().CardConfirm)
		}
	})

	t.Run("abandon RunID/PackageID changes under same card id", func(t *testing.T) {
		const abandonID = "card-abandon-run-1-step-w"
		cases := []struct {
			name             string
			initialPackageID string
			moveRunID        string
			movePackageID    string
			want             string
		}{
			{"run id changes", "", "run-2", "", "RunID 已变化"},
			{"package id changes", "pkg-abandon-1", "", "pkg-abandon-2", "PackageID 已变化"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				card := m3P4bAbandonCard()
				card.PackageID = tc.initialPackageID
				f := newM3P4bFake(card)
				c := NewM3Controller(f)
				c.CardAction(abandonID, "abandon")
				c.SetConfirmReason(reason)
				confirm := *c.View().CardConfirm
				if confirm.StepID != "step-w" || confirm.RunID != card.RunID || confirm.PackageID != tc.initialPackageID {
					t.Fatalf("前置：abandon 确认应冻结 RunID/PackageID/StepID：%+v", confirm)
				}
				moved := card
				if tc.moveRunID != "" {
					moved.RunID = tc.moveRunID
				}
				if tc.movePackageID != "" {
					moved.PackageID = tc.movePackageID
				}
				f.setCardsFor("s1", []CardView{moved})
				if c.ConfirmCardAction(abandonID, "abandon") {
					t.Fatalf("abandon 确认期间 %s 变化必须拒绝发送", tc.name)
				}
				if len(f.commandCopies()) != 0 {
					t.Fatalf("abandon %s 变化不得调用 sink：%+v", tc.name, f.commandCopies())
				}
				v := c.View()
				if !strings.Contains(v.Notice, tc.want) {
					t.Fatalf("Notice 应包含 %q：%q", tc.want, v.Notice)
				}
				if v.CardConfirm == nil || v.CardConfirm.RunID != confirm.RunID ||
					v.CardConfirm.PackageID != confirm.PackageID || v.CardConfirm.StepID != confirm.StepID ||
					v.CardConfirm.Reason != reason {
					t.Fatalf("abandon %s 拒绝后应保留原冻结确认：%+v", tc.name, v.CardConfirm)
				}
			})
		}
	})
}

// TestM3P4cConfirmInputChangesAndCancel 验证发送前对 pendingConfirm 的再次核对：approve 的原因变化、
// ReviewedDiff 变化、取消都不发送旧快照；merge 的原因变化同样拒绝，但 ReviewedDiff 变化被忽略（不参与
// merge 的授权绑定/payload）；之后按最新输入重试应成功。
func TestM3P4cConfirmInputChangesAndCancel(t *testing.T) {
	const reason = "原始确认原因"

	t.Run("approve reason changes before send", func(t *testing.T) {
		f := newM3P4bFake(m3P4cApproveCard())
		c, confirm := m3P4cApproveReady(t, f, reason)
		newReason := "确认期间改成了新原因"
		f.setCardsHook(func() {
			f.setCardsHook(nil)
			c.SetConfirmReason(newReason)
		})
		if c.ConfirmCardAction(confirm.CardID, "approve") {
			t.Fatal("approve 确认原因在提交前变化必须拒绝发送旧快照")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("原因变化重校验失败不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if v.CardConfirm == nil || v.CardConfirm.Reason != newReason || !v.CardConfirm.ReviewedDiff {
			t.Fatalf("应保留确认与最新原因/勾选：%+v", v.CardConfirm)
		}
		if !strings.Contains(v.Notice, "确认输入已变化") {
			t.Fatalf("Notice 应说明确认输入已变化：%q", v.Notice)
		}
		if !c.ConfirmCardAction(confirm.CardID, "approve") {
			t.Fatalf("用户再次确认应按最新原因成功：%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("重试成功应恰发送 1 条：%d", len(cmds))
		}
		raw := m3P4cPayloadObject(t, cmds[0].Payload, "packageId", "candidateSha", "reviewedDiff", "confirmed", "reason", "actor")
		if got := m3P4cPayloadString(t, raw, "reason"); got != newReason {
			t.Fatalf("payload 应使用最新原因：%q", got)
		}
		cp := confirm
		cp.Reason = newReason
		if cmds[0].ID != m3ManualApproveActionID(cp) {
			t.Fatalf("actionID 应按最新原因生成：got=%q want=%q", cmds[0].ID, m3ManualApproveActionID(cp))
		}
		if c.View().CardConfirm != nil {
			t.Fatalf("成功后应清确认：%+v", c.View().CardConfirm)
		}
	})

	t.Run("approve reviewed diff unchecked before send", func(t *testing.T) {
		f := newM3P4bFake(m3P4cApproveCard())
		c, confirm := m3P4cApproveReady(t, f, reason)
		f.setCardsHook(func() {
			f.setCardsHook(nil)
			c.SetReviewedDiff(false)
		})
		if c.ConfirmCardAction(confirm.CardID, "approve") {
			t.Fatal("approve 确认勾选在提交前被取消必须拒绝发送")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("勾选变化重校验失败不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if v.CardConfirm == nil || v.CardConfirm.ReviewedDiff || v.CardConfirm.Reason != reason || !strings.Contains(v.Notice, "确认输入已变化") {
			t.Fatalf("应保留确认与最新勾选（false）并 Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		if c.ConfirmCardAction(confirm.CardID, "approve") {
			t.Fatal("未重新勾选 ReviewedDiff 时再次确认必须拒绝")
		}
		if len(f.commandCopies()) != 0 || !strings.Contains(c.View().Notice, "必须勾选已复核差异") {
			t.Fatalf("未勾选再次确认不得发送且应 Notice：cmds=%d notice=%q", len(f.commandCopies()), c.View().Notice)
		}
		c.SetReviewedDiff(true)
		if !c.ConfirmCardAction(confirm.CardID, "approve") {
			t.Fatalf("重新勾选后确认应成功：%q", c.View().Notice)
		}
		if len(f.commandCopies()) != 1 {
			t.Fatalf("重新勾选后应恰发送 1 条：%d", len(f.commandCopies()))
		}
	})

	t.Run("approve cancel before send", func(t *testing.T) {
		f := newM3P4bFake(m3P4cApproveCard())
		c, confirm := m3P4cApproveReady(t, f, reason)
		f.setCardsHook(func() {
			f.setCardsHook(nil)
			c.CancelCardConfirm()
		})
		if c.ConfirmCardAction(confirm.CardID, "approve") {
			t.Fatal("确认在发送前被取消时必须拒绝发送")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("取消后不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if v.CardConfirm != nil || !strings.Contains(v.Notice, "确认输入已变化或已取消") {
			t.Fatalf("取消后应清确认并 Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		if c.ConfirmCardAction(confirm.CardID, "approve") || len(f.commandCopies()) != 0 {
			t.Fatal("取消后再次 Confirm 必须失败且不发送")
		}
	})

	t.Run("merge reason changes before send", func(t *testing.T) {
		f := newM3P4bFake(m3P4cMergeCard())
		c, confirm := m3P4cMergeReady(t, f, reason)
		newReason := "确认期间改成了新原因 merge"
		f.setCardsHook(func() {
			f.setCardsHook(nil)
			c.SetConfirmReason(newReason)
		})
		if c.ConfirmCardAction(confirm.CardID, "merge") {
			t.Fatal("merge 确认原因在提交前变化必须拒绝发送旧快照")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("merge 原因变化重校验失败不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if v.CardConfirm == nil || v.CardConfirm.Reason != newReason || !strings.Contains(v.Notice, "确认输入已变化") {
			t.Fatalf("应保留 merge 确认与最新原因并 Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		if !c.ConfirmCardAction(confirm.CardID, "merge") {
			t.Fatalf("merge 按最新原因重试应成功：%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("merge 重试成功应恰发送 1 条：%d", len(cmds))
		}
		cp := confirm
		cp.Reason = newReason
		if cmds[0].ID != m3PackageMergeActionID(cp) {
			t.Fatalf("merge actionID 应按最新原因生成：got=%q want=%q", cmds[0].ID, m3PackageMergeActionID(cp))
		}
	})

	t.Run("merge ignores reviewed diff changes", func(t *testing.T) {
		f := newM3P4bFake(m3P4cMergeCard())
		c, confirm := m3P4cMergeReady(t, f, reason)
		f.setCardsHook(func() {
			f.setCardsHook(nil)
			c.SetReviewedDiff(true)
		})
		if !c.ConfirmCardAction(confirm.CardID, "merge") {
			t.Fatalf("merge 忽略 ReviewedDiff，不应因它变化而拒绝：%q", c.View().Notice)
		}
		cmds := f.commandCopies()
		if len(cmds) != 1 {
			t.Fatalf("merge 应恰发送 1 条：%d", len(cmds))
		}
		raw := m3P4cPayloadObject(t, cmds[0].Payload, "packageId", "candidateSha", "expectedDigest", "confirmed", "reason", "actor")
		if _, ok := raw["reviewedDiff"]; ok {
			t.Fatalf("merge payload 不得包含 reviewedDiff：%s", cmds[0].Payload)
		}
		if cmds[0].ID != m3PackageMergeActionID(confirm) {
			t.Fatalf("merge actionID 不包含 ReviewedDiff：got=%q want=%q", cmds[0].ID, m3PackageMergeActionID(confirm))
		}
	})
}

// TestM3P4cConfirmFailureKeepsConfirmAndSuccessClears 验证 approve/merge 在 Engine 拒绝/报错时保留确认
// 与原因/勾选并 Notice 真实 Status/Reason/错误；失败后再次确认成功会清确认与 Notice；成功时接受
// Accepted=true 或 Duplicate=true（幂等重放）且不本地改卡。
func TestM3P4cConfirmFailureKeepsConfirmAndSuccessClears(t *testing.T) {
	type actionCase struct {
		name   string
		card   CardView
		action string
		ready  func(*testing.T, *m3P4bFake, string) (*M3Controller, CardConfirmView)
	}
	cases := []actionCase{
		{"approve", m3P4cApproveCard(), "approve", m3P4cApproveReady},
		{"merge", m3P4cMergeCard(), "merge", m3P4cMergeReady},
	}
	for _, ac := range cases {
		t.Run(ac.name, func(t *testing.T) {
			f := newM3P4bFake(ac.card)
			c, confirm := ac.ready(t, f, "失败保留原因")
			// Engine 业务拒绝（Accepted=false + Status/Reason，无 error）。
			f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
				return CardCommandResult{CommandID: cmd.ID, Accepted: false, Status: "rejected", Reason: "Engine 真实拒绝：候选/写域未满足"}, nil
			})
			if c.ConfirmCardAction(confirm.CardID, ac.action) {
				t.Fatalf("%s 被 Engine 拒绝不得返回成功", ac.name)
			}
			v := c.View()
			if !strings.Contains(v.Notice, "Engine 真实拒绝：候选/写域未满足") || !strings.Contains(v.Notice, "rejected") {
				t.Fatalf("%s 业务拒绝应 Notice 真实 Status/Reason：%q", ac.name, v.Notice)
			}
			if v.CardConfirm == nil || v.CardConfirm.Reason != confirm.Reason || v.CardConfirm.ReviewedDiff != confirm.ReviewedDiff {
				t.Fatalf("%s 失败后应保留确认与原因/勾选：%+v", ac.name, v.CardConfirm)
			}
			// 错误（err != nil）同样保留并 Notice 错误。
			f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
				return CardCommandResult{CommandID: cmd.ID, Accepted: false, Status: "error", Reason: "engine 暂不可用"}, errors.New("engine unavailable")
			})
			if c.ConfirmCardAction(confirm.CardID, ac.action) {
				t.Fatalf("%s 出错不得返回成功", ac.name)
			}
			v = c.View()
			if !strings.Contains(v.Notice, "engine unavailable") || v.CardConfirm == nil || v.CardConfirm.Reason != confirm.Reason {
				t.Fatalf("%s 出错应保留确认并 Notice 错误：confirm=%+v notice=%q", ac.name, v.CardConfirm, v.Notice)
			}
			// 恢复成功（Duplicate=true/Accepted=true 的幂等重放也视为成功）：清确认与 Notice，不本地改卡。
			f.setRespond(func(cmd CardCommand) (CardCommandResult, error) {
				return CardCommandResult{CommandID: cmd.ID, Accepted: true, Duplicate: true, Status: "replayed", Reason: "幂等重放"}, nil
			})
			if !c.ConfirmCardAction(confirm.CardID, ac.action) {
				t.Fatalf("%s 幂等重放应视为成功：%q", ac.name, c.View().Notice)
			}
			v = c.View()
			if v.CardConfirm != nil || v.Notice != "" {
				t.Fatalf("%s 成功后应清确认与 Notice：confirm=%+v notice=%q", ac.name, v.CardConfirm, v.Notice)
			}
			card := m3TestViewCard(t, v, ac.card.ID)
			if ac.name == "merge" {
				if card.Merge == nil || card.Merge.Published || card.Merge.MergeCommit != "" {
					t.Fatalf("merge 成功后不得本地标 published：%+v", card.Merge)
				}
			} else if card.Approval == nil || card.Approval.CandidateSHA != m3P4cApproveCandidate || !card.Actions[0].Enabled {
				t.Fatalf("approve 成功后不得本地改卡：%+v", card)
			}
			if got := len(f.commandCopies()); got != 3 {
				t.Fatalf("%s 应经历 3 次 sink 调用（拒绝/出错/成功重放）：%d", ac.name, got)
			}
		})
	}
}

// TestM3P4cConfirmNoSinkMissingRunAndSessionSwitch 覆盖：无 CardCommandSink 不发、空 RunID/会话不匹配拒发、
// 确认期间卡切到其它会话拒发；成功 SelectSession/NewSession/成功 OpenWorkspace 清 approve/merge 确认
// （含原因与复核勾选），切回旧会话不恢复旧确认。
func TestM3P4cConfirmNoSinkMissingRunAndSessionSwitch(t *testing.T) {
	t.Run("no sink keeps confirm", func(t *testing.T) {
		base := newM3P4bFake(m3P4cApproveCard())
		noSink := &m3P4bNoSinkFake{m3CardsTestFake: base.m3CardsTestFake}
		c := NewM3Controller(noSink)
		c.CardAction("card-approval-run-1-pkg-a-cand", "approve")
		c.SetConfirmReason("无 sink 原因")
		c.SetReviewedDiff(true)
		if c.ConfirmCardAction("card-approval-run-1-pkg-a-cand", "approve") {
			t.Fatal("无 CardCommandSink 时 Confirm 必须失败")
		}
		v := c.View()
		if v.CardConfirm == nil || v.CardConfirm.Reason != "无 sink 原因" || !v.CardConfirm.ReviewedDiff ||
			!strings.Contains(v.Notice, "CardCommandSink") {
			t.Fatalf("无 sink 应保留确认并 Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		if len(base.commandCopies()) != 0 {
			t.Fatalf("无 sink 不得有命令：%+v", base.commandCopies())
		}
	})

	t.Run("card action rejects missing run and wrong session", func(t *testing.T) {
		noRun := m3P4cApproveCard()
		noRun.RunID = "   "
		wrongSession := m3P4cMergeCard()
		wrongSession.SessionID = "s2"
		f := newM3P4bFake(noRun, wrongSession)
		c := NewM3Controller(f)
		c.CardAction(noRun.ID, "approve")
		if v := c.View(); v.CardConfirm != nil || !strings.Contains(v.Notice, "RunID") {
			t.Fatalf("空 RunID 的 approve 不得建确认，应 Notice RunID：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		c.CardAction(wrongSession.ID, "merge")
		if v := c.View(); v.CardConfirm != nil || !strings.Contains(v.Notice, "不是当前活动会话") {
			t.Fatalf("非当前会话的 merge 不得建确认，应 Notice 会话不匹配：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("以上拒绝不得调用 sink：%+v", f.commandCopies())
		}
	})

	t.Run("card moves to other session during confirm", func(t *testing.T) {
		f := newM3P4bFake(m3P4cMergeCard())
		c, confirm := m3P4cMergeReady(t, f, "会话变化")
		moved := m3P4cMergeCard()
		moved.SessionID = "s2"
		f.setCardsFor("s1", []CardView{moved})
		if c.ConfirmCardAction(confirm.CardID, "merge") {
			t.Fatal("确认期间卡 SessionID 不再匹配活动会话必须拒绝发送")
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("会话不匹配不得调用 sink：%+v", f.commandCopies())
		}
		v := c.View()
		if v.CardConfirm == nil || !strings.Contains(v.Notice, "不是当前活动会话") {
			t.Fatalf("会话不匹配应保留确认并 Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
		}
	})

	t.Run("session switch/new session/open workspace clear confirm", func(t *testing.T) {
		s2card := m3P4cApproveCard()
		s2card.ID = "card-approval-s2"
		s2card.SessionID = "s2"
		s2card.RunID = "run-2"
		f := newM3P4bFake(m3P4cApproveCard(), m3P4cMergeCard())
		f.setCardsFor("s2", []CardView{s2card})
		c := NewM3Controller(f)
		seedApprove := func(t *testing.T) {
			t.Helper()
			c.CardAction("card-approval-run-1-pkg-a-cand", "approve")
			c.SetConfirmReason("切换前原因")
			c.SetReviewedDiff(true)
			if v := c.View(); v.CardConfirm == nil || v.CardConfirm.Action != "approve" || !v.CardConfirm.ReviewedDiff {
				t.Fatalf("前置 approve 确认未建立：%+v", v.CardConfirm)
			}
		}
		seedMerge := func(t *testing.T) {
			t.Helper()
			c.CardAction("card-merge-run-1-pkg-b-cand", "merge")
			c.SetConfirmReason("切换前 merge 原因")
			if v := c.View(); v.CardConfirm == nil || v.CardConfirm.Action != "merge" {
				t.Fatalf("前置 merge 确认未建立：%+v", v.CardConfirm)
			}
		}
		// 成功 SelectSession(s2)：清 approve 确认；切回不恢复。
		seedApprove(t)
		if err := c.SelectSession("s2"); err != nil {
			t.Fatalf("SelectSession(s2): %v", err)
		}
		if v := c.View(); v.CardConfirm != nil {
			t.Fatalf("SelectSession 后应清 approve 确认：%+v", v.CardConfirm)
		}
		if err := c.SelectSession("s1"); err != nil {
			t.Fatalf("SelectSession(s1): %v", err)
		}
		if v := c.View(); v.CardConfirm != nil {
			t.Fatalf("切回 s1 后旧 approve 确认不得恢复：%+v", v.CardConfirm)
		}
		// NewSession：清 merge 确认；切回不恢复。
		seedMerge(t)
		if err := c.NewSession(); err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if v := c.View(); v.CardConfirm != nil {
			t.Fatalf("NewSession 后应清 merge 确认：%+v", v.CardConfirm)
		}
		if err := c.SelectSession("s1"); err != nil {
			t.Fatalf("NewSession 后切回 s1: %v", err)
		}
		if v := c.View(); v.CardConfirm != nil {
			t.Fatalf("NewSession 后切回 s1 旧 merge 确认不得恢复：%+v", v.CardConfirm)
		}
		// 成功 OpenWorkspace：清 approve 确认（含 ReviewedDiff）；切回不恢复。
		seedApprove(t)
		if err := c.OpenWorkspace(initGitRepo(t)); err != nil {
			t.Fatalf("OpenWorkspace(repo): %v", err)
		}
		if v := c.View(); v.CardConfirm != nil {
			t.Fatalf("成功 OpenWorkspace 后应清 approve 确认：%+v", v.CardConfirm)
		}
		if err := c.SelectSession("s1"); err != nil {
			t.Fatalf("OpenWorkspace 后切回 s1: %v", err)
		}
		if v := c.View(); v.CardConfirm != nil {
			t.Fatalf("OpenWorkspace 后切回 s1 旧 approve 确认不得恢复：%+v", v.CardConfirm)
		}
		if len(f.commandCopies()) != 0 {
			t.Fatalf("切换/取消/重渲染不得发送任何命令：%+v", f.commandCopies())
		}
	})
}

// TestM3P4cConfirmRejectsIncompleteOrTamperedSnapshot 验证二次确认对确认快照自身完整性的最后防线：
// 即使 pendingConfirm 被异常的旧状态/误设字段污染（RunID/PackageID/CandidateSHA/ExpectedDigest/StepID 为空，
// 或 CommandKind 与动作白名单不符），ConfirmCardAction 也必须拒绝、保留确认、Notice 原因、不调用 sink。
// 正常的 CardAction 不会生成这些快照（前面的拒绝用例已覆盖），这里用于锁定发送前不信任快照的边界。
func TestM3P4cConfirmRejectsIncompleteOrTamperedSnapshot(t *testing.T) {
	cases := []struct {
		name   string
		card   CardView
		action string
		seed   func(*M3Controller)
		edit   func(*CardConfirmView)
		want   string
	}{
		{"approve empty run", m3P4cApproveCard(), "approve", func(c *M3Controller) {
			c.CardAction(m3P4cApproveCard().ID, "approve")
			c.SetConfirmReason("原因")
			c.SetReviewedDiff(true)
		}, func(cf *CardConfirmView) { cf.RunID = "" }, "RunID/PackageID/CandidateSHA"},
		{"approve empty package", m3P4cApproveCard(), "approve", func(c *M3Controller) {
			c.CardAction(m3P4cApproveCard().ID, "approve")
			c.SetConfirmReason("原因")
			c.SetReviewedDiff(true)
		}, func(cf *CardConfirmView) { cf.PackageID = "" }, "RunID/PackageID/CandidateSHA"},
		{"approve empty candidate", m3P4cApproveCard(), "approve", func(c *M3Controller) {
			c.CardAction(m3P4cApproveCard().ID, "approve")
			c.SetConfirmReason("原因")
			c.SetReviewedDiff(true)
		}, func(cf *CardConfirmView) { cf.CandidateSHA = "" }, "RunID/PackageID/CandidateSHA"},
		{"merge empty run", m3P4cMergeCard(), "merge", func(c *M3Controller) {
			c.CardAction(m3P4cMergeCard().ID, "merge")
			c.SetConfirmReason("原因")
		}, func(cf *CardConfirmView) { cf.RunID = "" }, "RunID/PackageID/CandidateSHA/ExpectedDigest"},
		{"merge empty package", m3P4cMergeCard(), "merge", func(c *M3Controller) {
			c.CardAction(m3P4cMergeCard().ID, "merge")
			c.SetConfirmReason("原因")
		}, func(cf *CardConfirmView) { cf.PackageID = "" }, "RunID/PackageID/CandidateSHA/ExpectedDigest"},
		{"merge empty candidate", m3P4cMergeCard(), "merge", func(c *M3Controller) {
			c.CardAction(m3P4cMergeCard().ID, "merge")
			c.SetConfirmReason("原因")
		}, func(cf *CardConfirmView) { cf.CandidateSHA = "" }, "RunID/PackageID/CandidateSHA/ExpectedDigest"},
		{"merge empty digest", m3P4cMergeCard(), "merge", func(c *M3Controller) {
			c.CardAction(m3P4cMergeCard().ID, "merge")
			c.SetConfirmReason("原因")
		}, func(cf *CardConfirmView) { cf.ExpectedDigest = "" }, "RunID/PackageID/CandidateSHA/ExpectedDigest"},
		{"approve command kind mismatch", m3P4cApproveCard(), "approve", func(c *M3Controller) {
			c.CardAction(m3P4cApproveCard().ID, "approve")
			c.SetConfirmReason("原因")
			c.SetReviewedDiff(true)
		}, func(cf *CardConfirmView) { cf.CommandKind = "stop.abandon" }, "不在 P4c 白名单"},
		{"merge command kind mismatch", m3P4cMergeCard(), "merge", func(c *M3Controller) {
			c.CardAction(m3P4cMergeCard().ID, "merge")
			c.SetConfirmReason("原因")
		}, func(cf *CardConfirmView) { cf.CommandKind = "manual.approve" }, "不在 P4c 白名单"},
		{"abandon empty step", m3P4bAbandonCard(), "abandon", func(c *M3Controller) {
			c.CardAction(m3P4bAbandonCard().ID, "abandon")
			c.SetConfirmReason("原因")
		}, func(cf *CardConfirmView) { cf.StepID = "" }, "待确认目标缺少 StepID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newM3P4bFake(tc.card)
			c := NewM3Controller(f)
			tc.seed(c)
			c.mu.Lock()
			if c.pendingConfirm == nil {
				c.mu.Unlock()
				t.Fatal("前置：应已建立确认快照")
			}
			tc.edit(c.pendingConfirm)
			c.mu.Unlock()
			if c.ConfirmCardAction(tc.card.ID, tc.action) {
				t.Fatalf("%s：不完整/被篡改的确认快照必须拒绝发送", tc.name)
			}
			if len(f.commandCopies()) != 0 {
				t.Fatalf("%s：被拒快照不得调用 sink：%+v", tc.name, f.commandCopies())
			}
			v := c.View()
			if v.CardConfirm == nil || !strings.Contains(v.Notice, tc.want) {
				t.Fatalf("%s：应保留确认并 Notice %q：confirm=%+v notice=%q", tc.name, tc.want, v.CardConfirm, v.Notice)
			}
		})
	}
}

// TestM3P4cConfirmTargetLinesShowExactBindings 验证确认区目标摘要（纯 helper）：approve 展示 exact
// CandidateSHA + ReviewedDiff 必选提示；merge 展示 exact CandidateSHA/ExpectedDigest/ManualOnly/WorkMode；
// abandon 保留 StepID/成员/状态；三者都展示「目标卡片」与冻结的 RunID/PackageID。
func TestM3P4cConfirmTargetLinesShowExactBindings(t *testing.T) {
	f := newM3P4bFake(m3P4cApproveCard(), m3P4cMergeCard(), m3P4bAbandonCard())
	c := NewM3Controller(f)

	c.CardAction("card-approval-run-1-pkg-a-cand", "approve")
	approve := *c.View().CardConfirm
	approveText := strings.Join(m3CardConfirmTargetLines(approve), "\n")
	for _, want := range []string{
		"目标卡片：待人工复核", "RunID：run-1", "PackageID：pkg-a",
		"CandidateSHA：" + m3P4cApproveCandidate,
		"人工复核：必须勾选「我已复核差异」（ReviewedDiff=true）",
	} {
		if !strings.Contains(approveText, want) {
			t.Fatalf("approve 确认区目标摘要应包含 %q：\n%s", want, approveText)
		}
	}
	if strings.Contains(approveText, "ExpectedDigest：") || strings.Contains(approveText, "StepID：") {
		t.Fatalf("approve 确认区不应展示 empty ExpectedDigest/StepID：\n%s", approveText)
	}

	c.CardAction("card-merge-run-1-pkg-b-cand", "merge")
	merge := *c.View().CardConfirm
	mergeText := strings.Join(m3CardConfirmTargetLines(merge), "\n")
	for _, want := range []string{
		"目标卡片：待确认合并", "RunID：run-1", "PackageID：pkg-b",
		"CandidateSHA：" + m3P4cMergeCandidate,
		"ExpectedDigest：" + m3P4cMergeDigest,
		"ManualOnly：是", "WorkMode：manual",
	} {
		if !strings.Contains(mergeText, want) {
			t.Fatalf("merge 确认区目标摘要应包含 %q：\n%s", want, mergeText)
		}
	}
	if strings.Contains(mergeText, "ReviewedDiff") {
		t.Fatalf("merge 确认区目标摘要不应出现 ReviewedDiff 必选提示：\n%s", mergeText)
	}

	c.CardAction("card-abandon-run-1-step-w", "abandon")
	abandon := *c.View().CardConfirm
	abandonText := strings.Join(m3CardConfirmTargetLines(abandon), "\n")
	for _, want := range []string{
		"目标卡片：等待停止证据", "RunID：run-1",
		"StepID：step-w", "成员：coder.c1", "步骤状态：cancelling",
	} {
		if !strings.Contains(abandonText, want) {
			t.Fatalf("abandon 确认区目标摘要应保留 %q：\n%s", want, abandonText)
		}
	}
	if len(m3CardConfirmTargetLines(approve)) == 0 || approve.Title != "待人工复核" {
		t.Fatal("确认区目标摘要 helper 不应为空")
	}
	if got := m3CardConfirmTargetLines(CardConfirmView{Title: "无动作", Action: "unknown"}); len(got) != 1 || got[0] != "目标卡片：无动作" {
		t.Fatalf("未知动作无绑定时只展示标题、不合成目标：%+v", got)
	}
}

const m3P4cAsyncReason = "  异步提交原因原文  "

// m3P4cBlockingResponder 返回一个阻塞在 release 上的 CardCommandSink 响应函数、sink 已进入信号 entered
// 与 unblock（缓冲通道+非阻塞发送，可安全多次调用）。测试用 defer unblock 防止失败时 goroutine 永久阻塞。
func m3P4cBlockingResponder(result CardCommandResult) (respond func(CardCommand) (CardCommandResult, error), entered <-chan struct{}, unblock func()) {
	enteredCh := make(chan struct{}, 1)
	releaseCh := make(chan struct{}, 1)
	respond = func(cmd CardCommand) (CardCommandResult, error) {
		select {
		case enteredCh <- struct{}{}:
		default:
		}
		<-releaseCh
		res := result
		if res.CommandID == "" {
			res.CommandID = cmd.ID
		}
		return res, nil
	}
	unblock = func() {
		select {
		case releaseCh <- struct{}{}:
		default:
		}
	}
	return respond, enteredCh, unblock
}

func m3P4cWaitEntered(t *testing.T, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("异步提交未在超时内进入 CardCommandSink")
	}
}

// m3P4cWaitSubmittingDone 轮询 View（等价于桌面 400ms ticker 的下一次刷新）直到 CardSubmitting 清空。
func m3P4cWaitSubmittingDone(t *testing.T, c *M3Controller) M3View {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		v := c.View()
		if v.CardSubmitting == nil {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待异步提交结束超时：%+v", v.CardSubmitting)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestM3P4cDefaultConfirmAsyncApproveAndMerge 验证默认桌面包装层（defaultM3Actions）对 approve/merge 二次确认
// 的异步提交行为（用阻塞 fake sink 证明不阻塞调用线程）：
//   - 默认 ConfirmCardAction 调用立即返回 true（已启动），不阻塞等待 Engine；
//   - 提交中 View().CardSubmitting 非空且含冻结字段/「正在提交…（等待 Engine 合并结果）」，CardConfirm 仍保留；
//   - 提交中同步 ConfirmCardAction 与默认包装再次确认都返回 false、Notice「正在提交」、sink 仍只 1 次调用；
//   - 提交中 SetConfirmReason/SetReviewedDiff/CancelCardConfirm 被忽略，输入/确认/提交状态不被破坏；
//   - 提交中不本地改卡/不本地标 published；
//   - 释放 sink 后（模拟 ticker 下一次 View）：成功清 CardSubmitting 与 pending/Notice、不本地 published；
//     失败清 CardSubmitting、保留确认与原因/勾选并 Notice 真实错误，之后可取消确认。
func TestM3P4cDefaultConfirmAsyncApproveAndMerge(t *testing.T) {
	cases := []struct {
		name   string
		card   CardView
		action string
		prep   func(*M3Controller)
	}{
		{
			name: "approve", card: m3P4cApproveCard(), action: "approve",
			prep: func(c *M3Controller) {
				c.CardAction("card-approval-run-1-pkg-a-cand", "approve")
				c.SetConfirmReason(m3P4cAsyncReason)
				c.SetReviewedDiff(true)
			},
		},
		{
			name: "merge", card: m3P4cMergeCard(), action: "merge",
			prep: func(c *M3Controller) {
				c.CardAction("card-merge-run-1-pkg-b-cand", "merge")
				c.SetConfirmReason(m3P4cAsyncReason)
			},
		},
	}
	for _, tc := range cases {
		for _, fail := range []bool{false, true} {
			subName := tc.name + "/success"
			if fail {
				subName = tc.name + "/failure"
			}
			t.Run(subName, func(t *testing.T) {
				f := newM3P4bFake(tc.card)
				c := NewM3Controller(f)
				tc.prep(c)
				actions := defaultM3Actions(c, M3Actions{})
				if actions.ConfirmCardAction == nil {
					t.Fatal("defaultM3Actions 应接线 ConfirmCardAction")
				}
				result := CardCommandResult{Accepted: true}
				if fail {
					result = CardCommandResult{Accepted: false, Status: "rejected", Reason: "异步提交被 Engine 拒绝"}
				}
				respond, entered, unblock := m3P4cBlockingResponder(result)
				f.setRespond(respond)
				defer unblock()

				start := time.Now()
				launched := actions.ConfirmCardAction(tc.card.ID, tc.action)
				elapsed := time.Since(start)
				if !launched {
					t.Fatalf("默认包装应返回 true 表示已启动异步提交：notice=%q", c.View().Notice)
				}
				if elapsed >= 300*time.Millisecond {
					t.Fatalf("默认 ConfirmCardAction 应立即返回（异步提交不阻塞调用线程），实际 %v", elapsed)
				}
				m3P4cWaitEntered(t, entered)
				if got := len(f.commandCopies()); got != 1 {
					t.Fatalf("进入 sink 时应恰有 1 条命令：%d", got)
				}

				v := c.View()
				sub := v.CardSubmitting
				if sub == nil {
					t.Fatal("提交中 View().CardSubmitting 必须非空")
				}
				wantCandidate, wantDigest, wantKind := m3P4cApproveCandidate, "", "manual.approve"
				if tc.action == "merge" {
					wantCandidate, wantDigest, wantKind = m3P4cMergeCandidate, m3P4cMergeDigest, "package.merge"
				}
				wantReviewed := tc.action == "approve"
				if sub.CardID != tc.card.ID || sub.Action != tc.action || sub.Label != tc.card.Actions[0].Label ||
					sub.CommandKind != wantKind || sub.RunID != tc.card.RunID || sub.PackageID != tc.card.PackageID ||
					sub.CandidateSHA != wantCandidate || sub.ExpectedDigest != wantDigest ||
					sub.Reason != m3P4cAsyncReason || sub.ReviewedDiff != wantReviewed {
					t.Fatalf("CardSubmitting 应包含冻结的确认目标/输入：%+v", *sub)
				}
				lines := strings.Join(m3CardSubmittingLines(*sub), "\n")
				if !strings.Contains(lines, "正在提交…（等待 Engine 合并结果）") {
					t.Fatalf("提交中纯文本 helper 应含「正在提交…（等待 Engine 合并结果）」：\n%s", lines)
				}
				if v.CardConfirm == nil || v.CardConfirm.CardID != tc.card.ID ||
					v.CardConfirm.Reason != m3P4cAsyncReason || v.CardConfirm.ReviewedDiff != wantReviewed {
					t.Fatalf("提交中 pendingConfirm 应保留原输入：%+v", v.CardConfirm)
				}
				// 纯 helper：确认区与卡片动作按钮据此禁用（匹配时 true，不匹配/nil false）。
				if !m3CardConfirmSubmitting(*v.CardConfirm, sub) || !m3CardDangerActionSubmitting(tc.card, tc.card.Actions[0], sub) {
					t.Fatal("提交中 helper 应把当前确认区/动作按钮标为 submitting（渲染为 disabled）")
				}
				if m3CardConfirmSubmitting(*v.CardConfirm, nil) || m3CardDangerActionSubmitting(tc.card, tc.card.Actions[0], nil) {
					t.Fatal("无提交快照时 helper 不应标 submitting")
				}
				other := *sub
				other.CardID = "card-other"
				if m3CardConfirmSubmitting(*v.CardConfirm, &other) || m3CardDangerActionSubmitting(tc.card, tc.card.Actions[0], &other) {
					t.Fatal("不同卡片的提交快照不应禁用当前确认区/按钮")
				}

				// 提交中不本地改卡/不本地标 published。
				card := m3TestViewCard(t, v, tc.card.ID)
				if tc.action == "merge" {
					if card.Merge == nil || card.Merge.Published || card.Merge.MergeCommit != "" || !card.Merge.Pending {
						t.Fatalf("merge 提交中不得本地标 published：%+v", card.Merge)
					}
				} else if card.Approval == nil || len(card.Actions) == 0 || !card.Actions[0].Enabled || card.Status != tc.card.Status {
					t.Fatalf("approve 提交中不得本地改卡：%+v", card)
				}

				// View().CardSubmitting 是深拷贝：篡改旧返回值不影响下一次 View/controller。
				origSub := *sub
				sub.CardID = "tampered-submitting"
				if again := c.View().CardSubmitting; again == nil || again.CardID != origSub.CardID || again.Action != origSub.Action {
					t.Fatalf("View().CardSubmitting 必须是独立副本：%+v", again)
				}

				// 重入：同步 ConfirmCardAction 与默认包装都拒绝、Notice「正在提交」、sink 不新增调用。
				if c.ConfirmCardAction(tc.card.ID, tc.action) {
					t.Fatal("提交中同步 ConfirmCardAction 必须返回 false")
				}
				if nv := c.View(); !strings.Contains(nv.Notice, "正在提交") {
					t.Fatalf("提交中同步 ConfirmCardAction 应 Notice「正在提交」：%q", nv.Notice)
				}
				if actions.ConfirmCardAction(tc.card.ID, tc.action) {
					t.Fatal("提交中默认包装再次确认必须返回 false")
				}
				if got := len(f.commandCopies()); got != 1 {
					t.Fatalf("提交中重入不得新增 sink 调用：%d", got)
				}

				// 提交中冻结输入/确认：改原因/改勾选/取消都不生效，pending 与 submitting 保持原值。
				before := c.View()
				c.SetConfirmReason("提交期间被改写的原文")
				c.SetReviewedDiff(!before.CardConfirm.ReviewedDiff)
				c.CancelCardConfirm()
				if after := c.View(); after.CardConfirm == nil ||
					after.CardConfirm.Reason != m3P4cAsyncReason ||
					after.CardConfirm.ReviewedDiff != before.CardConfirm.ReviewedDiff ||
					after.CardSubmitting == nil {
					t.Fatalf("提交中修改输入/取消不得生效或破坏确认：confirm=%+v submitting=%+v", after.CardConfirm, after.CardSubmitting)
				}

				// 释放 sink，轮询下一次 View（等价 ticker 刷新）。
				unblock()
				v = m3P4cWaitSubmittingDone(t, c)
				if v.CardSubmitting != nil {
					t.Fatalf("完成后 CardSubmitting 应清空：%+v", v.CardSubmitting)
				}
				card = m3TestViewCard(t, v, tc.card.ID)
				if tc.action == "merge" {
					if card.Merge == nil || card.Merge.Published || card.Merge.MergeCommit != "" || !card.Merge.Pending {
						t.Fatalf("异步 merge 成功/失败后都不得本地标 published：%+v", card.Merge)
					}
				} else if card.Approval == nil || len(card.Actions) == 0 || !card.Actions[0].Enabled || card.Status != tc.card.Status {
					t.Fatalf("异步 approve 成功/失败后都不得本地改卡：%+v", card)
				}
				if got := len(f.commandCopies()); got != 1 {
					t.Fatalf("完成后 sink 仍应只被调用 1 次：%d", got)
				}

				if !fail {
					if v.CardConfirm != nil || v.Notice != "" {
						t.Fatalf("异步成功应清 pendingConfirm/Notice：confirm=%+v notice=%q", v.CardConfirm, v.Notice)
					}
					return
				}
				if v.CardConfirm == nil || v.CardConfirm.CardID != tc.card.ID ||
					v.CardConfirm.Reason != m3P4cAsyncReason || v.CardConfirm.ReviewedDiff != wantReviewed {
					t.Fatalf("异步失败应保留确认与原因/勾选：%+v", v.CardConfirm)
				}
				if !strings.Contains(v.Notice, "异步提交被 Engine 拒绝") || !strings.Contains(v.Notice, "rejected") {
					t.Fatalf("异步失败应 Notice 真实 Status/Reason：%q", v.Notice)
				}
				// 提交结束后（submitting 已清）允许取消确认；取消不再发送命令。
				c.CancelCardConfirm()
				if after := c.View(); after.CardConfirm != nil || after.CardSubmitting != nil {
					t.Fatalf("提交结束后取消应清确认：confirm=%+v submitting=%+v", after.CardConfirm, after.CardSubmitting)
				}
				if got := len(f.commandCopies()); got != 1 {
					t.Fatalf("取消不得发送命令：%d", got)
				}
			})
		}
	}
}

// TestM3P4cAsyncAbandonAndAnswerRemainSynchronous 验证默认包装只异步化 approve/merge 的二次确认：
// abandon 的默认 ConfirmCardAction 与 answer 的默认 SubmitCardAnswer 仍在调用线程同步等待 sink，
// 不设置 CardSubmitting，释放后按旧行为返回并发送恰好 1 条命令。
func TestM3P4cAsyncAbandonAndAnswerRemainSynchronous(t *testing.T) {
	t.Run("abandon default confirm stays synchronous", func(t *testing.T) {
		f := newM3P4bFake(m3P4bAbandonCard())
		c := NewM3Controller(f)
		const cardID = "card-abandon-run-1-step-w"
		c.CardAction(cardID, "abandon")
		c.SetConfirmReason("同步 abandon 原因")
		actions := defaultM3Actions(c, M3Actions{})
		respond, entered, release := m3P4cBlockingResponder(CardCommandResult{Accepted: true})
		f.setRespond(respond)
		defer release()
		done := make(chan bool, 1)
		go func() { done <- actions.ConfirmCardAction(cardID, "abandon") }()
		m3P4cWaitEntered(t, entered)
		select {
		case <-done:
			t.Fatal("abandon 默认路径应同步等待 sink，不得提前返回（不应走异步提交）")
		case <-time.After(50 * time.Millisecond):
		}
		if sub := c.View().CardSubmitting; sub != nil {
			t.Fatalf("abandon 不应设置 CardSubmitting：%+v", sub)
		}
		release()
		select {
		case ok := <-done:
			if !ok {
				t.Fatalf("同步 abandon 应返回 true：notice=%q", c.View().Notice)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("abandon 未在释放 sink 后返回")
		}
		if len(f.commandCopies()) != 1 || c.View().CardConfirm != nil || c.View().CardSubmitting != nil {
			t.Fatalf("abandon 成功后应清确认且无 submitting：cmds=%d confirm=%+v submitting=%+v", len(f.commandCopies()), c.View().CardConfirm, c.View().CardSubmitting)
		}
	})

	t.Run("answer default submit stays synchronous", func(t *testing.T) {
		f := newM3P4bFake(m3P4bQuestionCard())
		c := NewM3Controller(f)
		c.SetCardAnswer("card-q-1", "q1", "方案A")
		actions := defaultM3Actions(c, M3Actions{})
		respond, entered, release := m3P4cBlockingResponder(CardCommandResult{Accepted: true})
		f.setRespond(respond)
		defer release()
		done := make(chan bool, 1)
		go func() { done <- actions.SubmitCardAnswer("card-q-1") }()
		m3P4cWaitEntered(t, entered)
		select {
		case <-done:
			t.Fatal("answer 默认路径应同步等待 sink，不得提前返回")
		case <-time.After(50 * time.Millisecond):
		}
		if sub := c.View().CardSubmitting; sub != nil {
			t.Fatalf("answer 不应设置 CardSubmitting：%+v", sub)
		}
		release()
		select {
		case ok := <-done:
			if !ok {
				t.Fatalf("同步 answer 应返回 true：notice=%q", c.View().Notice)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("answer 未在释放 sink 后返回")
		}
		if got := len(f.commandCopies()); got != 1 {
			t.Fatalf("answer 成功后应恰发送 1 条命令：%d", got)
		}
		if v := c.View(); v.CardSubmitting != nil || v.Notice != "" {
			t.Fatalf("answer 成功后不应残留 submitting/Notice：submitting=%+v notice=%q", v.CardSubmitting, v.Notice)
		}
	})
}

// TestM3P4cDefaultConfirmAsyncStaticValidationReturnsFalse 验证默认包装对确认快照自身的前置校验是同步的：
// 缺 ReviewedDiff/空原因时立即可见地返回 false、Notice 真实原因、保留确认、不设置 CardSubmitting、不调 sink；
// 不会先返回 true（已启动）再在 goroutine 里才发现静态输入不合法。
func TestM3P4cDefaultConfirmAsyncStaticValidationReturnsFalse(t *testing.T) {
	cases := []struct {
		name string
		card CardView
		prep func(*M3Controller)
		want string
	}{
		{
			name: "approve missing ReviewedDiff", card: m3P4cApproveCard(),
			prep: func(c *M3Controller) {
				c.CardAction("card-approval-run-1-pkg-a-cand", "approve")
				c.SetConfirmReason("已填原因但未勾选")
			},
			want: "必须勾选已复核差异",
		},
		{
			name: "approve empty reason", card: m3P4cApproveCard(),
			prep: func(c *M3Controller) {
				c.CardAction("card-approval-run-1-pkg-a-cand", "approve")
				c.SetReviewedDiff(true)
			},
			want: "原因必填",
		},
		{
			name: "merge empty reason", card: m3P4cMergeCard(),
			prep: func(c *M3Controller) {
				c.CardAction("card-merge-run-1-pkg-b-cand", "merge")
			},
			want: "原因必填",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newM3P4bFake(tc.card)
			c := NewM3Controller(f)
			tc.prep(c)
			actions := defaultM3Actions(c, M3Actions{})
			if actions.ConfirmCardAction(tc.card.ID, tc.card.Actions[0].Action) {
				t.Fatal("静态前置校验不通过时默认包装应同步返回 false，不应启动异步提交")
			}
			v := c.View()
			if v.CardSubmitting != nil {
				t.Fatalf("静态校验失败不得设置 CardSubmitting：%+v", v.CardSubmitting)
			}
			if v.CardConfirm == nil || !strings.Contains(v.Notice, tc.want) {
				t.Fatalf("静态校验失败应保留确认并 Notice %q：confirm=%+v notice=%q", tc.want, v.CardConfirm, v.Notice)
			}
			if len(f.commandCopies()) != 0 {
				t.Fatalf("静态校验失败不得调用 sink：%+v", f.commandCopies())
			}
		})
	}
}

// TestDefaultM3ActionsPreservesCustomConfirmCardAction 验证 defaultM3Actions 只在调用方未提供
// ConfirmCardAction 时才注入默认的异步包装；自定义 ConfirmCardAction 必须原样保留（不被覆盖为
// c.ConfirmCardActionAsync），调用自定义回调也不得触发 controller 的提交/发送。
func TestDefaultM3ActionsPreservesCustomConfirmCardAction(t *testing.T) {
	const cardID = "card-approval-run-1-pkg-a-cand"
	f := newM3P4bFake(m3P4cApproveCard())
	c := NewM3Controller(f)
	c.CardAction(cardID, "approve")
	c.SetConfirmReason("自定义回调原因")
	c.SetReviewedDiff(true)
	called := false
	custom := M3Actions{ConfirmCardAction: func(cardIDArg, action string) bool {
		called = cardIDArg == cardID && action == "approve"
		return false
	}}
	a := defaultM3Actions(c, custom)
	if a.ConfirmCardAction == nil {
		t.Fatal("defaultM3Actions 应保留自定义 ConfirmCardAction")
	}
	if a.ConfirmCardAction(cardID, "approve") {
		t.Fatal("自定义回调的返回值应原样透传")
	}
	if !called {
		t.Fatal("默认装配不得用默认包装覆盖调用方的 ConfirmCardAction")
	}
	if len(f.commandCopies()) != 0 || c.View().CardSubmitting != nil || c.View().CardConfirm == nil {
		t.Fatalf("调用自定义回调不得触发默认异步提交/发送或破坏确认：cmds=%+v submitting=%+v confirm=%+v",
			f.commandCopies(), c.View().CardSubmitting, c.View().CardConfirm)
	}
}

// TestM3P4cAsyncRevalidatesLatestViewAndRetainsConfirm 验证默认包装启动的异步核心确实执行既有最新 View
// 重校验：快照自身静态有效，但 provider 在确认后已把候选/摘要改成不同值 → 异步提交不调用 sink、Notice
// 真实变化原因、保留 pendingConfirm、CardSubmitting 随后清空；结束后可取消确认。
func TestM3P4cAsyncRevalidatesLatestViewAndRetainsConfirm(t *testing.T) {
	cases := []struct {
		name   string
		card   CardView
		action string
		prep   func(*M3Controller)
		mutate func(*CardView)
		want   string
	}{
		{
			name: "approve candidate changes", card: m3P4cApproveCard(), action: "approve",
			prep: func(c *M3Controller) {
				c.CardAction("card-approval-run-1-pkg-a-cand", "approve")
				c.SetConfirmReason("异步重校验原因")
				c.SetReviewedDiff(true)
			},
			mutate: func(card *CardView) { card.Approval.CandidateSHA = "cand-approve-OTHER" },
			want:   "CandidateSHA 已变化",
		},
		{
			name: "merge digest changes", card: m3P4cMergeCard(), action: "merge",
			prep: func(c *M3Controller) {
				c.CardAction("card-merge-run-1-pkg-b-cand", "merge")
				c.SetConfirmReason("异步重校验原因")
			},
			mutate: func(card *CardView) { card.Merge.ExpectedDigest = "digest-merge-OTHER" },
			want:   "ExpectedDigest 已变化",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newM3P4bFake(tc.card)
			c := NewM3Controller(f)
			tc.prep(c)
			moved := tc.card
			tc.mutate(&moved)
			f.setCardsFor("s1", []CardView{moved})
			actions := defaultM3Actions(c, M3Actions{})
			if !actions.ConfirmCardAction(tc.card.ID, tc.action) {
				t.Fatalf("静态快照有效时默认包装应启动异步提交并返回 true：notice=%q", c.View().Notice)
			}
			v := m3P4cWaitSubmittingDone(t, c)
			if v.CardSubmitting != nil {
				t.Fatalf("异步重校验拒绝后 CardSubmitting 应清空：%+v", v.CardSubmitting)
			}
			if v.CardConfirm == nil || v.CardConfirm.CardID != tc.card.ID || v.CardConfirm.Reason != "异步重校验原因" {
				t.Fatalf("异步重校验拒绝后应保留确认与原输入：%+v", v.CardConfirm)
			}
			if !strings.Contains(v.Notice, tc.want) {
				t.Fatalf("Notice 应包含真实变化原因 %q：%q", tc.want, v.Notice)
			}
			if len(f.commandCopies()) != 0 {
				t.Fatalf("异步重校验拒绝不得调用 sink：%+v", f.commandCopies())
			}
			// 提交结束（submitting 已清）后允许取消确认；取消不发送。
			c.CancelCardConfirm()
			if after := c.View(); after.CardConfirm != nil || after.CardSubmitting != nil {
				t.Fatalf("提交结束后取消应清确认：confirm=%+v submitting=%+v", after.CardConfirm, after.CardSubmitting)
			}
		})
	}
}

// TestM3P4cAsyncSubmitSessionSwitchIsolation 验证默认层异步提交跨会话切换的隔离：
//   - s1 的 approve 提交阻塞在 sink 时切到 s2：resetSessionViewLocked 清 pending/submitting/CardConfirm；
//   - 切回 s1 不恢复旧确认/提交态；
//   - 切回后新建的 s1 确认（同卡同动作但新原因）不会被旧 goroutine 完成时清掉或改写，Notice 不被旧结果污染；
//   - 旧 goroutine 仍只完成已发出的 1 条命令，不发送新命令、不把新确认标成已提交/已发布。
func TestM3P4cAsyncSubmitSessionSwitchIsolation(t *testing.T) {
	const cardID = "card-approval-run-1-pkg-a-cand"
	card := m3P4cApproveCard()
	f := newM3P4bFake(card)
	c := NewM3Controller(f)
	c.CardAction(cardID, "approve")
	c.SetConfirmReason("切换前旧提交原因")
	c.SetReviewedDiff(true)
	actions := defaultM3Actions(c, M3Actions{})
	respond, entered, release := m3P4cBlockingResponder(CardCommandResult{Accepted: true})
	f.setRespond(respond)
	defer release()
	if !actions.ConfirmCardAction(cardID, "approve") {
		t.Fatalf("前置：应启动旧异步提交：notice=%q", c.View().Notice)
	}
	m3P4cWaitEntered(t, entered)
	if v := c.View(); v.CardSubmitting == nil || v.CardConfirm == nil {
		t.Fatalf("前置：s1 提交中应暴露 CardSubmitting/CardConfirm：%+v/%+v", v.CardSubmitting, v.CardConfirm)
	}

	// 切到 s2：清 pendingConfirm/CardSubmitting（旧 goroutine 仍在等待 sink）。
	if err := c.SelectSession("s2"); err != nil {
		t.Fatalf("SelectSession(s2): %v", err)
	}
	if v := c.View(); v.ActiveSessionID != "s2" || v.CardConfirm != nil || v.CardSubmitting != nil {
		t.Fatalf("切到 s2 后应清旧确认与提交态：active=%q confirm=%+v submitting=%+v", v.ActiveSessionID, v.CardConfirm, v.CardSubmitting)
	}
	// 切回 s1：旧确认/提交态不得恢复。
	if err := c.SelectSession("s1"); err != nil {
		t.Fatalf("SelectSession(s1): %v", err)
	}
	if v := c.View(); v.CardConfirm != nil || v.CardSubmitting != nil {
		t.Fatalf("切回 s1 后旧确认/提交态不得恢复：confirm=%+v submitting=%+v", v.CardConfirm, v.CardSubmitting)
	}
	// 在 s1 上新建一个同卡同动作的新确认（旧 goroutine 仍阻塞在 sink，epoch 已变化）。
	c.CardAction(cardID, "approve")
	c.SetConfirmReason("切换后的新确认原因")
	c.SetReviewedDiff(true)
	if fresh := c.View().CardConfirm; fresh == nil || fresh.Reason != "切换后的新确认原因" || !fresh.ReviewedDiff {
		t.Fatalf("前置：切换后新确认未建立：%+v", fresh)
	}
	if got := len(f.commandCopies()); got != 1 {
		t.Fatalf("新确认只应建立 pending（不发送）；当前命令数应仍为旧提交的 1：%d", got)
	}

	// 释放旧 sink：旧 goroutine 成功返回，但 epoch/token 不匹配，不得清掉/改写 s1 的新确认或写 Notice。
	release()
	deadline := time.Now().Add(1 * time.Second)
	for {
		v := c.View()
		if v.CardConfirm == nil || v.CardConfirm.Reason != "切换后的新确认原因" {
			t.Fatalf("旧异步提交完成后不得清掉/改写切换后的新确认：%+v", v.CardConfirm)
		}
		if v.CardSubmitting != nil {
			t.Fatalf("旧异步提交完成后不得给新会话/新确认写回 CardSubmitting：%+v", v.CardSubmitting)
		}
		if v.Notice != "" {
			t.Fatalf("旧异步提交完成后不得给当前会话写 Notice：%q", v.Notice)
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := len(f.commandCopies()); got != 1 {
		t.Fatalf("旧提交完成/新确认建立不应新增命令：%d", got)
	}
}
