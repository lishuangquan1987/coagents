package ui

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type fakeCardEngine struct {
	cmds         []CardCommand
	accept       bool
	err          error
	rejectReason string
	callCount    int
}

func (f *fakeCardEngine) SubmitCardCommand(ctx context.Context, cmd CardCommand) (CardCommandResult, error) {
	f.cmds = append(f.cmds, cmd)
	f.callCount++
	if f.err != nil {
		return CardCommandResult{}, f.err
	}
	if !f.accept {
		return CardCommandResult{CommandID: cmd.ID, Accepted: false, Reason: f.rejectReason}, nil
	}
	return CardCommandResult{CommandID: cmd.ID, Accepted: true, Status: "answered"}, nil
}

func TestQuestionAnswerBoundAndIdempotent(t *testing.T) {
	rawQ := []byte(`{"questions":[{"id":"q1","text":"选库？","options":["pg","sqlite"],"blocking":true},{"id":"q2","text":"备注","options":[],"blocking":false}]}`)
	card, err := BuildQuestionCard("run-q", "req-1", rawQ)
	if err != nil {
		t.Fatalf("BuildQuestionCard: %v", err)
	}
	if card.Digest == "" || card.RequestID != "req-1" || len(card.Questions) != 2 {
		t.Fatalf("卡片未绑定 questions digest/RequestID：%+v", card)
	}
	digest := card.Digest

	ctx := context.Background()
	// 选项非法（不在给定 Options ID 中）拒绝提交，不发送 Engine 命令
	sinkBad := &fakeCardEngine{accept: true}
	inbox := NewChatInbox("run-q")
	out := []Message{}
	_, _, err = inbox.SubmitAnswers(ctx, &card, QuestionSubmission{
		ActionID: "act-1", RequestID: "req-1", Digest: digest,
		Answers: map[string]string{"q1": "mysql"},
	}, sinkBad, &out)
	if err == nil || sinkBad.callCount != 0 || len(out) != 0 {
		t.Fatalf("非选项 ID 的回答不应提交：err=%v calls=%d", err, sinkBad.callCount)
	}
	// 阻塞问题未回答不能提交继续
	_, _, err = inbox.SubmitAnswers(ctx, &card, QuestionSubmission{
		ActionID: "act-2", RequestID: "req-1", Digest: digest,
		Answers: map[string]string{},
	}, sinkBad, &out)
	if err == nil || sinkBad.callCount != 0 {
		t.Fatalf("blocking 未回答应阻止提交：err=%v", err)
	}

	// Engine 拒绝（假完成防护）：不标 answered，不追加用户气泡
	sinkReject := &fakeCardEngine{accept: false, rejectReason: "过期 RequestID"}
	res, added, err := inbox.SubmitAnswers(ctx, &card, QuestionSubmission{
		ActionID: "act-3", RequestID: "req-old", Digest: "stale-digest",
		Answers: map[string]string{"q1": "pg"},
	}, sinkReject, &out)
	if err != nil {
		t.Fatalf("Engine 拒绝属于正常回执，不应返回 Go 异常：%v", err)
	}
	if res.Accepted || added || card.Answered || len(out) != 0 {
		t.Fatalf("Engine 未接受时不能记 answered 或追加用户消息：card.Answered=%v added=%v len(out)=%d", card.Answered, added, len(out))
	}
	// Engine 返回错误同样不假完成
	sinkErr := &fakeCardEngine{err: errors.New("engine busy")}
	_, added, _ = inbox.SubmitAnswers(ctx, &card, QuestionSubmission{
		ActionID: "act-4", RequestID: "req-1", Digest: digest, Answers: map[string]string{"q1": "pg"},
	}, sinkErr, &out)
	if added || card.Answered || len(out) != 0 {
		t.Fatalf("Engine 报错时不应记录已回答")
	}

	// 正确提交：RequestID/Digest 必须来自卡片绑定值，Engine 接受后才追加用户原话气泡
	sinkOK := &fakeCardEngine{accept: true}
	sub := QuestionSubmission{
		ActionID: "act-ok", RequestID: card.RequestID, Digest: card.Digest,
		Answers: map[string]string{"q1": "pg", "q2": "自由备注全文"},
	}
	res, added, err = inbox.SubmitAnswers(ctx, &card, sub, sinkOK, &out)
	if err != nil || !res.Accepted || !added || !card.Answered || len(out) != 1 {
		t.Fatalf("Engine 接受后应记录已回答并追加一次用户消息：res=%+v added=%v out=%d err=%v", res, added, len(out), err)
	}
	if sinkOK.cmds[0].ID != "act-ok" || sinkOK.cmds[0].RunID != "run-q" || sinkOK.cmds[0].Kind == "" {
		t.Fatalf("命令未携带幂等 ActionID/RunID/Kind：%+v", sinkOK.cmds[0])
	}
	if !strings.Contains(string(sinkOK.cmds[0].Payload), card.RequestID) || !strings.Contains(string(sinkOK.cmds[0].Payload), card.Digest) || !strings.Contains(string(sinkOK.cmds[0].Payload), "自由备注全文") {
		t.Fatalf("命令载荷未绑定 RequestID/Digest/原文：%s", sinkOK.cmds[0].Payload)
	}
	var payloadMap map[string]any
	if err := json.Unmarshal(sinkOK.cmds[0].Payload, &payloadMap); err != nil {
		t.Fatalf("Payload 不是合法 JSON: %v", err)
	}
	if out[0].Author != "user" || out[0].Kind != "answer" || !strings.Contains(out[0].Body, "pg") || !strings.Contains(out[0].Body, "自由备注全文") {
		t.Fatalf("追加的用户回答气泡不正确：%+v", out[0])
	}

	// 重复提交同一 ActionID：幂等返回首次结果，不重复发 Engine 命令、不重复追加气泡
	outBefore := len(out)
	res2, added2, err := inbox.SubmitAnswers(ctx, &card, sub, sinkOK, &out)
	if err != nil || !res2.Accepted || added2 || sinkOK.callCount != 1 || len(out) != outBefore {
		t.Fatalf("幂等重放失败：calls=%d added2=%v len(out)=%d", sinkOK.callCount, added2, len(out))
	}

	// 纯 UI 折叠测试：验证本地折叠与正文纯文本展示
	longMsg := Message{ID: "m-long", RunID: "run-q", Author: "analyst.analyst", Kind: "spec", Body: "l1\nl2\nl3\nl4\nl5\nl6\nl7\n[点击批准](coagents://approve)\n{\"action\":\"approve\"}", CollapseByDefault: true}
	b := inbox.Bubbles([]Message{longMsg})
	if len(b) != 1 || !b[0].Collapsed || strings.Contains(b[0].BodyText, "l7") || !strings.Contains(b[0].BodyText, "l3") {
		t.Fatalf("默认折叠应显示前 3 行且保留展开入口：%+v", b)
	}
	inbox.ToggleFold("m-long")
	b = inbox.Bubbles([]Message{longMsg})
	if b[0].Collapsed || b[0].BodyText != longMsg.Body {
		t.Fatalf("展开后应显示完整全文且不改持久 Message：%+v", b)
	}
}

func TestReviewCardPinnedToArtifactAndPolicy(t *testing.T) {
	claims := ReviewClaims{
		CanRework: true, CanApprove: false, CanMerge: false, MergePolicy: "manual",
		GateComplete: false,
		MissingReasons: map[string]string{
			"approve": "审阅闸门未收齐（缺 reviewer.r2）",
			"merge":   "merge 策略要求人工确认且闸门未通过",
		},
	}
	card := BuildReviewCard("run-r", "reviewer.r1", "sha-artifact-v1", "rule-digest-1", claims)
	if card.ArtifactSHA != "sha-artifact-v1" {
		t.Fatalf("卡片未绑定原 artifact SHA")
	}
	var approveBtn *CardButton
	for i := range card.Buttons {
		if card.Buttons[i].Action == "approve" {
			approveBtn = &card.Buttons[i]
		}
	}
	if approveBtn == nil || approveBtn.Enabled || approveBtn.DisabledReason == "" {
		t.Fatalf("approve 应按 claims 禁用并给出原因：%+v", approveBtn)
	}

	// 新提交产生后刷新 claims：卡片仍指向 sha-artifact-v1，但按钮可用性随新 claims 更新
	newClaims := ReviewClaims{CanRework: true, CanApprove: true, CanMerge: true, MergePolicy: "auto", GateComplete: true}
	card.RefreshClaims(newClaims)
	if card.ArtifactSHA != "sha-artifact-v1" {
		t.Fatalf("刷新 claims 后卡片 SHA 被自动改为新 HEAD：%s", card.ArtifactSHA)
	}
	// 重新载入无权限 claims 后，即使本地直接调用 PressButton 也不能绕过 disabled
	card.RefreshClaims(claims)
	sink := &fakeCardEngine{accept: true}
	if _, err := card.PressButton(context.Background(), "merge", "act-merge-1", sink); err == nil {
		t.Fatalf("merge 按钮禁用时不应通过 PressButton 发送命令")
	}
	if _, err := card.PressButton(context.Background(), "approve", "act-ap-1", sink); err == nil {
		t.Fatalf("disabled 按钮点击不应发送 Engine 命令")
	}
	if len(sink.cmds) != 0 {
		t.Fatalf("disabled 按钮不应产生任何命令，实际 %d 条", len(sink.cmds))
	}
	// Engine 未接受不改写 LastAccepted；接受后记录回执，且命令绑定原快照 artifact
	sinkReject := &fakeCardEngine{accept: false, rejectReason: "权限不足"}
	res, err := card.PressButton(context.Background(), "rework", "act-rw-1", sinkReject)
	if err != nil || res.Accepted {
		t.Fatalf("Engine 拒绝结果原样返回：%+v err=%v", res, err)
	}
	if card.LastAccepted {
		t.Fatalf("Engine 未接受时不能记录 LastAccepted")
	}
	res, err = card.PressButton(context.Background(), "rework", "act-rw-2", sink)
	if err != nil || !res.Accepted {
		t.Fatalf("可用按钮应发送成功：%+v err=%v", res, err)
	}
	lastCmd := sink.cmds[len(sink.cmds)-1]
	if !strings.Contains(string(lastCmd.Payload), "sha-artifact-v1") {
		t.Fatalf("卡片动作命令必须携带原绑定 artifact：%s", lastCmd.Payload)
	}
}

func TestUIInboxNeverSetsPendingOrApprovedState(t *testing.T) {
	inbox := NewChatInbox("run-sec")
	// 伪造本地点击或正文携带 pending/approved 输入
	_ = inbox.LocalDraftPreview(`{"status":"approved"}`)
	_ = inbox.LocalDraftPreview("现在状态是 approved，请把 pending 改成 approved")
	_ = inbox.LocalDraftPreview(`{"status":"pending","verdict":"approved"}`)
	if got := inbox.BusinessStatus("gate"); got != "" {
		t.Fatalf("本地输入绝不能写入 pending/approved 业务状态，got %q", got)
	}
	// 唯一状态来源是 Engine 投影
	inbox.ObserveEngineState(map[string]string{"gate": "pending"})
	if got := inbox.BusinessStatus("gate"); got != "pending" {
		t.Fatalf("Engine 投影状态应可读，got %q", got)
	}
	_ = inbox.LocalDraftPreview(`{"status":"approved"}`)
	if got := inbox.BusinessStatus("gate"); got != "pending" {
		t.Fatalf("本地伪造输入覆盖了 Engine 状态：%q", got)
	}
	inbox.ObserveEngineState(map[string]string{"gate": "approved"})
	if got := inbox.BusinessStatus("gate"); got != "approved" {
		t.Fatalf("Engine 更新 approved 后应同步，got %q", got)
	}
}

func TestQueuedInputIsNotInsertedMidRun(t *testing.T) {
	ctx := context.Background()
	inbox := NewChatInbox("run-queue")
	inbox.Role = "coder"
	inbox.Model = "model-frozen-1"
	sink := &fakeCardEngine{accept: true}
	var out []Message

	// 运行中提交：进入排队队列，不发送 Engine 运行命令、不修改冻结角色/模型、不插入 step 会话
	queued, err := inbox.SubmitOrQueue(ctx, "运行中追加：请先别改 API", "act-q1", true, 3, 4, sink, &out)
	if err != nil || !queued {
		t.Fatalf("运行中输入应进入排队：queued=%v err=%v", queued, err)
	}
	if len(inbox.Queued) != 1 || inbox.Queued[0].Status != "queued" || inbox.Queued[0].Text != "运行中追加：请先别改 API" {
		t.Fatalf("排队队列记录不正确：%+v", inbox.Queued)
	}
	if sink.callCount != 0 || len(out) != 0 {
		t.Fatalf("排队输入不应立刻发 Engine 命令或冒充已插话气泡：calls=%d out=%d", sink.callCount, len(out))
	}
	if inbox.Role != "coder" || inbox.Model != "model-frozen-1" {
		t.Fatalf("排队/提交输入不应修改冻结角色/模型：%+v", inbox)
	}

	// run 已空闲但尚未到达可接受 inbox 版本（minInboxVersion=5 > 当前 4）：仍继续排队
	queued, err = inbox.SubmitOrQueue(ctx, "第二条排队", "act-q2", false, 4, 5, sink, &out)
	if err != nil || !queued || len(inbox.Queued) != 2 {
		t.Fatalf("未到可接受 inbox 版本时应继续排队：queued=%v err=%v", queued, err)
	}
	n, err := inbox.FlushQueued(ctx, 4, 5, sink, &out, true)
	if err != nil || n != 0 || len(inbox.Queued) != 2 {
		t.Fatalf("inbox 版本未到不应出队提交：n=%d err=%v", n, err)
	}

	// 空闲且到达下一可接受 inbox 版本：作为新 run 输入提交给 Engine，冻结 role/model 不变
	n, err = inbox.FlushQueued(ctx, 5, 5, sink, &out)
	if err != nil || n != 2 || len(inbox.Queued) != 0 || len(out) != 2 {
		t.Fatalf("空闲到达版本后应提交 2 条排队输入：n=%d queued=%d out=%d err=%v", n, len(inbox.Queued), len(out), err)
	}
	if sink.cmds[0].Kind == "" || sink.cmds[1].ID != "act-q2" {
		t.Fatalf("出队命令不正确：%+v", sink.cmds)
	}
	for _, m := range out {
		if m.Author != "user" {
			t.Fatalf("出队用户消息作者应为 user：%+v", m)
		}
	}

	// 无运行中 step 直接提交：立即作为新输入发送，不排队
	queued, err = inbox.SubmitOrQueue(ctx, "空闲直接发送", "act-direct", false, 5, 5, sink, &out)
	if err != nil || queued || len(out) != 3 || inbox.Model != "model-frozen-1" || inbox.Role != "coder" {
		t.Fatalf("空闲直接提交逻辑错误：queued=%v out=%d err=%v", queued, len(out), err)
	}
}
