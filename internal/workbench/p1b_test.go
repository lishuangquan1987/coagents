package workbench_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/store"
	"coagents/internal/ui"
)

// continueAwareRunner 在 scriptedRunner 基础上让没有 Owns 的 Continue 步骤（纯续聊、不写文件）
// 也能正常完成，用于经真实 Engine 命令在同一会话创建第二个 run；不调用模型/CLI/网络。
func continueAwareRunner(hits *atomic.Int64) engine.Runner {
	base := scriptedRunner(hits)
	return engine.RunnerFunc(func(ctx context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		if len(spec.Owns) == 0 {
			if hits != nil {
				hits.Add(1)
			}
			emit(engine.StepEvent{Kind: engine.EvDelivered, Delivered: true, SessionID: "sess-" + string(spec.MemberID), Cwd: spec.Cwd})
			return engine.StepResult{
				SessionID: "sess-" + string(spec.MemberID), Final: "done " + spec.Kind,
				ExitCode: 0, Delivered: true, WriteState: engine.WriteNone,
			}, nil
		}
		return base.Run(ctx, spec, emit)
	})
}

// startFeedContinueRun 通过真实 session.continue 命令为活动会话创建第二个 run（只读 analyst 成员，
// 无需写计划），并等待其步骤终态，确保 SessionState.RunIDs 含两个真实 run。
func (f *fixture) startFeedContinueRun() (runID, stepID string) {
	f.t.Helper()
	payload, err := json.Marshal(engine.ContinuePayload{UserInput: "第二轮群聊输入", MemberID: agent.MemberID("analyst.a1")})
	if err != nil {
		f.t.Fatal(err)
	}
	res, err := f.eng.Submit(engine.Command{ID: "cmd-feed-continue-2", SessionID: f.sessionID, Kind: engine.CmdContinue, Payload: payload})
	if err != nil || !res.Accepted || res.RunID == "" || res.StepID == "" {
		f.t.Fatalf("真实 session.continue 创建第二个 run 失败: res=%+v err=%v", res, err)
	}
	f.waitStep(res.RunID, res.StepID, engine.StepDone)
	return res.RunID, res.StepID
}

func appendFeedMessage(t *testing.T, st *store.Store, m engine.Message) engine.Message {
	t.Helper()
	saved, err := engine.NewFeed(st).Append(m)
	if err != nil {
		t.Fatalf("Feed.Append(%s): %v", m.ID, err)
	}
	return saved
}

// TestBackendM3SessionFeedReadsRunsInOrderAndMapsVerbatim 验证 workbench 的权威 feed：
// 真实 Engine P1b 写侧已为完成步骤与 Continue 用户原话写出生产 feed.jsonl；测试再用生产
// engine.Feed.Append 追加确定性夹具消息，按 SessionState.RunIDs 顺序拼接、同 run 内保持 Feed.Read
// 顺序，字段逐项原样映射，不改 ID/作者/正文/Refs/At；未知/无消息会话返回空+authoritative=true；
// 只读不触发 Runner/发布；并验证多 run 权威 feed 下 M3Controller 的头像/气泡/续聊成员路由。
func TestBackendM3SessionFeedReadsRunsInOrderAndMapsVerbatim(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	f.start()
	stepC1, _ := f.completeTwoPackages()
	run2, stepAnalyst := f.startFeedContinueRun()
	if got := f.backend.Projection().ActiveSessionID; got != f.sessionID {
		t.Fatalf("前置：活动会话应仍为 %s，实际 %q", f.sessionID, got)
	}
	ep := f.eng.Projection()
	sess := ep.Sessions[f.sessionID]
	if len(sess.RunIDs) != 2 || sess.RunIDs[0] != f.runID || sess.RunIDs[1] != run2 {
		t.Fatalf("前置：会话应依次记录两个真实 run：%v", sess.RunIDs)
	}

	// 真实 Engine 写侧已为已完成步骤写出生产 feed；先读取既有生产消息，再追加确定性夹具消息，
	// 预期顺序为：run1 既有 + run1 夹具 + run2 既有 + run2 夹具（Feed.Append 追加到各自 run 尾部）。
	feed := engine.NewFeed(f.st)
	run1Before, err := feed.Read(f.runID)
	if err != nil {
		t.Fatalf("读取 run1 生产 feed: %v", err)
	}
	run2Before, err := feed.Read(run2)
	if err != nil {
		t.Fatalf("读取 run2 生产 feed: %v", err)
	}
	if len(run1Before) == 0 {
		t.Fatal("前置：真实 Engine 完成工作包步骤后应写出生产 feed")
	}
	sawContinueInput := false
	for _, m := range run2Before {
		if m.ID == "feed-user-"+run2 && m.Author == "user" && m.Kind == engine.KindUserInput && m.Body == "第二轮群聊输入" {
			sawContinueInput = true
		}
	}
	if !sawContinueInput {
		t.Fatalf("前置：真实 session.continue 应把用户原话写入 run2 生产 feed：%+v", run2Before)
	}

	at1 := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	at2 := at1.Add(time.Second)
	at3 := at1.Add(2 * time.Second)
	at4 := at1.Add(3 * time.Second)
	at5 := at1.Add(4 * time.Second)
	fixtureRun1 := []engine.Message{
		appendFeedMessage(t, f.st, engine.Message{ID: "feed-u1", RunID: f.runID, Author: "user", Kind: engine.KindUserInput, Body: "请实现 WP-1", At: at1}),
		appendFeedMessage(t, f.st, engine.Message{ID: "feed-a1", RunID: f.runID, Author: "analyst.a1", Role: "analyst", Kind: engine.KindSpec, Summary: "spec v1", Body: "spec 全文第一行\n第二行", Refs: []string{"step-analyst", "detail:" + f.runID}, CollapseByDefault: true, At: at2}),
		appendFeedMessage(t, f.st, engine.Message{ID: "feed-c1", RunID: f.runID, Author: "coder.c1", Role: "coder", Kind: engine.KindCoderFact, Summary: "WP-1 完成", Body: "coder 正文 <保留原文>", Refs: []string{stepC1, "detail:" + f.runID}, At: at3}),
	}
	fixtureRun2 := []engine.Message{
		appendFeedMessage(t, f.st, engine.Message{ID: "feed-u2", RunID: run2, Author: "user", Kind: engine.KindUserInput, Body: "第二轮群聊输入", At: at4}),
		appendFeedMessage(t, f.st, engine.Message{ID: "feed-a2", RunID: run2, Author: "analyst.a1", Role: "analyst", Kind: engine.KindAnswer, Summary: "analyst 回答", Body: "analyst 第二轮全文", Refs: []string{stepAnalyst}, At: at5}),
	}
	want := make([]engine.Message, 0, len(run1Before)+len(fixtureRun1)+len(run2Before)+len(fixtureRun2))
	want = append(want, run1Before...)
	want = append(want, fixtureRun1...)
	want = append(want, run2Before...)
	want = append(want, fixtureRun2...)

	beforeProj := f.eng.Projection()
	runnerBefore := f.runnerHits.Load()
	pubsBefore := f.publishes.Load()
	msgs, authoritative, err := f.backend.M3SessionFeed(f.sessionID)
	if err != nil {
		t.Fatalf("M3SessionFeed: %v", err)
	}
	if !authoritative {
		t.Fatal("workbench 的持久 feed 应声明 authoritative=true")
	}
	if len(msgs) != len(want) {
		t.Fatalf("权威 feed 消息数应与播种一致：got=%d want=%d", len(msgs), len(want))
	}
	for i, w := range want {
		g := msgs[i]
		if g.ID != w.ID || g.RunID != w.RunID || g.Author != w.Author || g.Kind != w.Kind ||
			g.Role != w.Role || g.Summary != w.Summary || g.Body != w.Body ||
			g.CollapseByDefault != w.CollapseByDefault || !g.At.Equal(w.At) || !reflect.DeepEqual(g.Refs, w.Refs) {
			t.Fatalf("第 %d 条 feed 映射应逐字段原样保留（顺序/ID/作者/正文/Refs/At）：got=%+v want=%+v", i, g, w)
		}
	}
	// 顺序：run1 既有+夹具在前，run2 既有+夹具在后；每条 RunID 来自其所属 run。
	idx := 0
	for _, w := range want {
		if msgs[idx].ID != w.ID || msgs[idx].RunID != w.RunID {
			t.Fatalf("跨 run 拼接必须按 RunIDs 顺序、同 run 内保持 Feed.Read 顺序：索引 %d got=%s/%s want=%s/%s", idx, msgs[idx].ID, msgs[idx].RunID, w.ID, w.RunID)
		}
		idx++
	}

	// 多 run 权威 feed 的 M3 路由：run2 续聊后点击 run1 的 coder 头像/气泡必须回落 run1 的真实 step 与
	// 其持久事件；analyst 仍落当前 run2 的真实 step。生产消息 ID 来自 Engine feedStepDone。
	coderMsgID := "feed-result-" + stepC1
	analystMsgID := "feed-result-" + stepAnalyst
	sawCoderMsg, sawAnalystMsg := false, false
	for _, m := range run1Before {
		if m.ID == coderMsgID && m.Author == "coder.c1" {
			sawCoderMsg = true
		}
	}
	for _, m := range run2Before {
		if m.ID == analystMsgID && m.Author == "analyst.a1" {
			sawAnalystMsg = true
		}
	}
	if !sawCoderMsg || !sawAnalystMsg {
		t.Fatalf("前置：Engine 生产 feed 应含 run1 coder 结果与 run2 analyst 结果：coder=%v analyst=%v", sawCoderMsg, sawAnalystMsg)
	}
	c := ui.NewM3Controller(f.backend)
	c.OpenMember("coder.c1")
	vc := c.View()
	if !vc.DetailOpen || vc.DetailView.RunID != f.runID || vc.DetailView.MemberID != "coder.c1" || vc.DetailView.StepID != stepC1 {
		t.Fatalf("run2 续聊后 OpenMember(coder.c1) 应回落 run1 的真实 step：%+v", vc.DetailView)
	}
	if len(vc.DetailView.Items) == 0 || vc.DetailView.Meta.WorkPackage != "WP-1" {
		t.Fatalf("coder 详情应来自 run1 stepC1 的真实持久事件与元信息：items=%d meta=%+v", len(vc.DetailView.Items), vc.DetailView.Meta)
	}
	c.CloseDetail()
	c.OpenBubble(coderMsgID)
	vcb := c.View()
	if !vcb.DetailOpen || vcb.DetailView.RunID != f.runID || vcb.DetailView.MemberID != "coder.c1" || vcb.DetailView.StepID != stepC1 || len(vcb.DetailView.Items) == 0 {
		t.Fatalf("OpenBubble(run1 coder 结果) 应与 OpenMember 一致落 run1 真实 step：%+v", vcb.DetailView)
	}
	c.CloseDetail()
	c.OpenMember("analyst.a1")
	va := c.View()
	if !va.DetailOpen || va.DetailView.RunID != run2 || va.DetailView.MemberID != "analyst.a1" || va.DetailView.StepID != stepAnalyst {
		t.Fatalf("analyst 应落当前 run2 的真实 step：%+v", va.DetailView)
	}
	if len(va.DetailView.Items) == 0 {
		t.Fatal("analyst run2 详情应含真实持久事件")
	}

	// 未知 sessionID / 空 sessionID / 没有任何 run 的会话：返回空切片、true、nil，不造假。
	for _, sid := range []string{"sess-does-not-exist", "", "sess-unknown"} {
		got, auth, err := f.backend.M3SessionFeed(sid)
		if err != nil || !auth || len(got) != 0 {
			t.Fatalf("未知/空会话 %q 应返回空、true、nil：msgs=%d auth=%v err=%v", sid, len(got), auth, err)
		}
	}

	if after := f.eng.Projection(); !reflect.DeepEqual(beforeProj, after) {
		t.Fatal("M3SessionFeed 读取不得改变 Engine 投影")
	}
	if got := f.runnerHits.Load(); got != runnerBefore {
		t.Fatalf("M3SessionFeed 不得触发 Runner：before=%d after=%d", runnerBefore, got)
	}
	if got := f.publishes.Load(); got != pubsBefore {
		t.Fatalf("M3SessionFeed 不得触发 Engine 发布回调：before=%d after=%d", pubsBefore, got)
	}
}

// TestBackendM3SessionFeedReportsCorruptMetadataError 验证 feed 元数据损坏时 M3SessionFeed 返回真实错误
// （authoritative=false、无消息），而 M3Controller 显式显示错误提示且不退回本地/合成气泡。
func TestBackendM3SessionFeedReportsCorruptMetadataError(t *testing.T) {
	f := newFixture(t)
	f.start()
	feedPath := filepath.Join(f.st.RunDir(f.runID), "feed.jsonl")
	af, err := os.OpenFile(feedPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("打开 feed.jsonl: %v", err)
	}
	// 外层是合法 FeedMessage JSON，但 data 是 JSON 字符串而非 Message 对象：Store.ReadFeed 会返回该行，
	// engine.Feed.Read 解码消息元数据时必然失败并返回 error（不是「空 feed」）。
	badLine := `{"id":"bad-meta","time":"2026-01-02T03:04:05Z","member":"user","kind":"user-input","body":"坏元数据","data":"not-an-object"}` + "\n"
	if _, err := af.WriteString(badLine); err != nil {
		_ = af.Close()
		t.Fatalf("写入损坏 feed 行: %v", err)
	}
	if err := af.Close(); err != nil {
		t.Fatalf("关闭 feed.jsonl: %v", err)
	}

	msgs, authoritative, err := f.backend.M3SessionFeed(f.sessionID)
	if err == nil {
		t.Fatal("损坏的 feed 元数据必须返回 error，不能伪装成空消息")
	}
	if authoritative {
		t.Fatal("读取失败时不得声明权威结果：authoritative 应为 false")
	}
	if len(msgs) != 0 {
		t.Fatalf("读取失败时不得返回半截/伪造消息：%+v", msgs)
	}
	if !strings.Contains(err.Error(), "decode feed message") || !strings.Contains(err.Error(), "bad-meta") || !strings.Contains(err.Error(), f.runID) {
		t.Fatalf("feed 错误应保留原始解码错误与 run 上下文：%v", err)
	}

	c := ui.NewM3Controller(f.backend)
	c.SetMessages([]ui.Message{{ID: "local-fallback", RunID: f.runID, Author: "user", Kind: "user-input", Body: "本地回显不应作为退路"}})
	v := c.View()
	if len(v.Bubbles) != 0 || len(v.Members) != 0 {
		t.Fatalf("损坏 feed 时 M3 不得退回本地/合成气泡：bubbles=%d members=%d", len(v.Bubbles), len(v.Members))
	}
	if !strings.Contains(v.Notice, "feed") || !strings.Contains(v.Notice, "decode feed message") {
		t.Fatalf("M3 View 必须显式提示真实 feed 错误：%q", v.Notice)
	}
}

// TestBackendM3StepDetailMatchesDetailReaderWithFilterPage 验证 M3StepDetail 按真实 step/filter/page
// 调用 DetailReader 并逐项一致：filter（text/tool/error）与分页、pageSize 规范化、真实 step 的 live/meta、
// 成员隔离、跨 run 隔离、未知路由零值，以及 P1a 合成成员范围路由不被当作真实 step（按成员全部事件读取）。
func TestBackendM3StepDetailMatchesDetailReaderWithFilterPage(t *testing.T) {
	f := newFixture(t)
	f.start()
	stepC1, stepC2 := f.completeTwoPackages()
	now := time.Now().UTC()
	for i, ev := range []store.EventRecord{
		{Kind: "text", StepID: stepC1, MemberID: "coder.c1", Body: "fixture text-A", Origin: "fixture", Phase: "observed", Time: now},
		{Kind: "text", StepID: stepC1, MemberID: "coder.c1", Body: "fixture text-B", Origin: "fixture", Phase: "observed", Time: now},
		{Kind: "tool_call", StepID: stepC1, MemberID: "coder.c1", Body: "fixture tool-A", Origin: "fixture", Phase: "observed", Time: now},
		{Kind: "stderr", StepID: stepC1, MemberID: "coder.c1", Body: "fixture stderr-A", Origin: "fixture", Phase: "observed", Time: now},
	} {
		if _, err := f.st.AppendEvent(f.runID, ev); err != nil {
			t.Fatalf("AppendEvent fixture #%d: %v", i, err)
		}
	}
	reader, err := engine.NewDetailReader(f.storeRoot)
	if err != nil {
		t.Fatalf("NewDetailReader: %v", err)
	}
	defer reader.Close()

	cases := []struct {
		name, stepID, filter string
		page, pageSize       int
	}{
		{"text 第1页每页1条", stepC1, engine.DetailFilterText, 1, 1},
		{"text 第2页每页1条", stepC1, engine.DetailFilterText, 2, 1},
		{"tool 过滤", stepC1, engine.DetailFilterTool, 1, 50},
		{"error 过滤", stepC1, engine.DetailFilterError, 1, 50},
		{"all 首页", stepC1, engine.DetailFilterAll, 1, 50},
		{"pageSize=0 按默认", stepC1, engine.DetailFilterAll, 1, 0},
		{"pageSize 过大按上限", stepC1, engine.DetailFilterAll, 1, 1000},
		{"page=0 按第1页", stepC1, engine.DetailFilterAll, 0, 50},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, err := reader.Detail(f.runID, "coder.c1", tc.stepID, tc.filter, tc.page, tc.pageSize)
			if err != nil {
				t.Fatalf("direct DetailReader.Detail: %v", err)
			}
			live, claims, items, total, hasMore := f.backend.M3StepDetail(f.runID, "coder.c1", tc.stepID, tc.filter, tc.page, tc.pageSize)
			if live.RunID != f.runID || live.MemberID != "coder.c1" || live.StepID != tc.stepID || live.StepMemberID != "coder.c1" {
				t.Fatalf("live 路由应精确匹配真实 step：%+v", live)
			}
			if live.Status != "completed" {
				t.Fatalf("真实已完成 step 的 live.Status 应为 completed，实际 %q", live.Status)
			}
			if live.Caps != (agent.Caps{}) || live.PauseSupported {
				t.Fatalf("Caps/PauseSupported 必须保守为 false：%+v", live)
			}
			if live.ProcessTreeReaped || live.ClosedOutputs || live.ToolsStopped || live.EffectsStopped {
				t.Fatalf("停止证明字段应保守留零：%+v", live)
			}
			if total != want.Total || hasMore != want.HasMore {
				t.Fatalf("total/hasMore 必须与 DetailReader 一致：got total=%d hasMore=%v want total=%d hasMore=%v", total, hasMore, want.Total, want.HasMore)
			}
			wantDetailItemsEqual(t, "M3StepDetail 与 DetailReader", items, want.Items)
			if claims.AllowCancel || claims.AllowRetry || claims.AllowRework || claims.PauseSupported || claims.Caps != (agent.Caps{}) {
				t.Fatalf("只读适配不得开放取消/重试/打回/暂停或伪造 Caps：%+v", claims)
			}
			for name, reason := range map[string]string{"CancelReason": claims.CancelReason, "RetryReason": claims.RetryReason, "ReworkReason": claims.ReworkReason} {
				if strings.TrimSpace(reason) == "" {
					t.Fatalf("claims.%s 必须说明只读未接线原因：%+v", name, claims)
				}
			}
		})
	}

	// 重点：text 两页分别得到两条夹具事件，且第2页不等于第1页；tool/error 过滤在真实 step 范围内命中夹具。
	p1, _, items1, total1, more1 := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterText, 1, 1)
	_, _, items2, total2, more2 := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterText, 2, 1)
	if total1 != total2 || total1 < 2 || !more1 || more2 || len(items1) != 1 || len(items2) != 1 || p1.StepID != stepC1 {
		t.Fatalf("text 过滤应真实分页：total=%d/%d more=%v/%v items=%d/%d", total1, total2, more1, more2, len(items1), len(items2))
	}
	if items1[0].Seq == items2[0].Seq || items1[0].Body != "fixture text-A" || items2[0].Body != "fixture text-B" {
		t.Fatalf("text 分页顺序/内容应与原始事件一致：page1=%+v page2=%+v", items1, items2)
	}
	if _, _, toolItems, toolTotal, _ := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterTool, 1, 50); toolTotal < 1 || len(toolItems) == 0 || toolItems[0].Body != "fixture tool-A" {
		t.Fatalf("tool 过滤应命中真实 tool_call 事件：total=%d items=%+v", toolTotal, toolItems)
	}
	if _, _, errItems, errTotal, _ := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterError, 1, 50); errTotal < 1 || len(errItems) == 0 || errItems[0].Body != "fixture stderr-A" {
		t.Fatalf("error 过滤应命中真实 stderr 事件：total=%d items=%+v", errTotal, errItems)
	}
	liveStep, _, itemsStep, _, _ := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if liveStep.Meta.WorkPackage != "WP-1" || liveStep.Meta.Cwd != f.repo || liveStep.Meta.Worktree != f.repo {
		t.Fatalf("真实 step 的 live.Meta 应取该 step 的 WorkPackage/Cwd/Worktree：%+v", liveStep.Meta)
	}
	if len(itemsStep) == 0 {
		t.Fatal("真实 step 详情应含持久事件")
	}

	// 合成成员范围路由（P1a 的 runID:memberID 或空 stepID）不得当作真实 step 查询：
	// 应读取该成员全部 step 事件并返回同样的合成路由标记。
	wantAll, err := reader.Detail(f.runID, "coder.c1", "", engine.DetailFilterAll, 1, 50)
	if err != nil {
		t.Fatalf("direct DetailReader member scope: %v", err)
	}
	for _, routeStep := range []string{f.runID + ":coder.c1", ""} {
		live, claims, items, total, hasMore := f.backend.M3StepDetail(f.runID, "coder.c1", routeStep, engine.DetailFilterAll, 1, 50)
		if live.StepID != f.runID+":coder.c1" || live.MemberID != "coder.c1" || live.RunID != f.runID {
			t.Fatalf("成员范围路由 %q 应返回稳定合成标记 live.StepID=%q：%+v", routeStep, f.runID+":coder.c1", live)
		}
		if live.Status != "completed" || live.Meta.WorkPackage != "WP-1" {
			t.Fatalf("成员范围 live 应取真实代表步骤事实：%+v", live)
		}
		if total != wantAll.Total || hasMore != wantAll.HasMore {
			t.Fatalf("成员范围 total/hasMore 应与 DetailReader(stepID=\"\") 一致：got=%d/%v want=%d/%v", total, hasMore, wantAll.Total, wantAll.HasMore)
		}
		wantDetailItemsEqual(t, "成员范围详情与 DetailReader(stepID=\"\")", items, wantAll.Items)
		if claims.AllowViewPrompt || claims.AllowCancel || claims.AllowRetry || claims.AllowRework || claims.PromptReason == "" {
			t.Fatalf("成员范围详情不得开放复制或写动作，且必须说明原因：%+v", claims)
		}
	}

	// 真实 step 路由的迁移/隔离校验：step 必须属于该 member；跨成员、未知 step、未知 run/成员、空参数一律零值。
	for _, tc := range []struct{ name, runID, member, step string }{
		{"step 属于另一成员", f.runID, "coder.c1", stepC2},
		{"成员不是 step 归属者", f.runID, "coder.c2", stepC1},
		{"未知 step", f.runID, "coder.c1", "step-nope"},
		{"未知 member", f.runID, "ghost.member", stepC1},
		{"未知 run", "run-nope", "coder.c1", stepC1},
		{"空 run", "", "coder.c1", stepC1},
		{"空 member", f.runID, "", stepC1},
		{"空 step 但空 member", f.runID, "", ""},
	} {
		t.Run("零值/"+tc.name, func(t *testing.T) {
			l, c, its, total, more := f.backend.M3StepDetail(tc.runID, tc.member, tc.step, engine.DetailFilterAll, 1, 50)
			if !reflect.DeepEqual(l, ui.DetailLiveState{}) || !reflect.DeepEqual(c, ui.DetailClaims{}) || len(its) != 0 || total != 0 || more {
				t.Fatalf("未知/非法 step 路由必须返回零值：live=%+v claims=%+v items=%d total=%d more=%v", l, c, len(its), total, more)
			}
		})
	}

	// 同一 Engine 的第二会话/run：步骤事件与成员不得跨 run 借用。用真实 StartSession 建另一个 run。
	otherRunID := "run-workbench-other"
	f.startSession("sess-workbench-other", otherRunID, testRules(), testBindings(f.repo))
	// 在 other run 里为同名成员 coder.c1 也提交一个真实步骤（其事件应只属于 otherRunID）。
	otherSteps := f.submitPackageBatch(otherRunID, "cmd-other-pkg", []agent.WorkPackage{{ID: "WP-X", Goal: "另一个 run", Owns: []string{"src/x.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"}})
	otherStep := otherSteps[0]
	f.waitStep(otherRunID, otherStep, engine.StepDone)

	for _, tc := range []struct{ name, runID, stepID string }{
		{"旧 run 不认另一 run 的真实 step", f.runID, otherStep},
		{"另一 run 不认旧 run 的真实 step", otherRunID, stepC1},
	} {
		t.Run("跨 run 隔离/"+tc.name, func(t *testing.T) {
			l, c, its, total, more := f.backend.M3StepDetail(tc.runID, "coder.c1", tc.stepID, engine.DetailFilterAll, 1, 50)
			if !reflect.DeepEqual(l, ui.DetailLiveState{}) || !reflect.DeepEqual(c, ui.DetailClaims{}) || len(its) != 0 || total != 0 || more {
				t.Fatalf("跨 run step 必须视为未知路由：live=%+v claims=%+v items=%d total=%d more=%v", l, c, len(its), total, more)
			}
		})
	}
	liveOther, claimsOther, itemsOther, totalOther, _ := f.backend.M3StepDetail(otherRunID, "coder.c1", otherStep, engine.DetailFilterAll, 1, 50)
	if liveOther.RunID != otherRunID || liveOther.MemberID != "coder.c1" || liveOther.StepID != otherStep || liveOther.Status != "completed" {
		t.Fatalf("另一会话的真实 step 详情路由错误：%+v", liveOther)
	}
	if len(itemsOther) == 0 || totalOther < len(itemsOther) {
		t.Fatalf("另一会话的真实 step 应有持久事件：items=%d total=%d", len(itemsOther), totalOther)
	}
	if claimsOther.AllowCancel || claimsOther.AllowRetry || claimsOther.AllowRework {
		t.Fatalf("另一会话详情也不得开放写动作：%+v", claimsOther)
	}
	for _, it := range itemsOther {
		if it.Seq == 0 {
			t.Fatalf("另一会话详情事件缺少 seq：%+v", it)
		}
	}
}

// TestBackendM3StepDetailJournalCorruptReturnsEmpty 验证损坏 events.jsonl 时 M3StepDetail 沿用 P1a 的保守语义：
// 即使 DetailReader 返回损坏点之前的合法前缀也绝不展示为完整结果——items 为空、total=0、hasMore=false，
// live 仍可保留真实路由/状态；M3Controller 也显示空详情而非半截事件。
func TestBackendM3StepDetailJournalCorruptReturnsEmpty(t *testing.T) {
	f := newFixture(t)
	f.start()
	stepC1, _ := f.completeTwoPackages()
	beforeLive, _, goodItems, _, _ := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if beforeLive.Status != "completed" || len(goodItems) == 0 {
		t.Fatalf("前置：损坏前应有可读事件：live=%+v items=%d", beforeLive, len(goodItems))
	}

	eventsPath := filepath.Join(f.st.RunDir(f.runID), "events.jsonl")
	bad, err := os.OpenFile(eventsPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("打开 events.jsonl 追加坏行: %v", err)
	}
	if _, err := bad.WriteString("{not-a-valid-event-line\n"); err != nil {
		_ = bad.Close()
		t.Fatalf("追加损坏日志行: %v", err)
	}
	if err := bad.Close(); err != nil {
		t.Fatalf("关闭 events.jsonl: %v", err)
	}

	reader, err := engine.NewDetailReader(f.storeRoot)
	if err != nil {
		t.Fatalf("NewDetailReader: %v", err)
	}
	defer reader.Close()
	direct, err := reader.Detail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if err != nil {
		t.Fatalf("损坏日志下 DetailReader 仍应返回合法前缀与 JournalCorrupt：%v", err)
	}
	if !direct.JournalCorrupt || len(direct.Items) == 0 {
		t.Fatalf("前置：应复现 JournalCorrupt=true 且存在合法前缀：corrupt=%v items=%d", direct.JournalCorrupt, len(direct.Items))
	}

	live, claims, items, total, hasMore := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if live.RunID != f.runID || live.MemberID != "coder.c1" || live.StepID != stepC1 || live.Status != "completed" {
		t.Fatalf("损坏日志不应影响真实 live 路由/状态：%+v", live)
	}
	if len(items) != 0 || total != 0 || hasMore {
		t.Fatalf("JournalCorrupt=true 时必须返回空 items/total=0/hasMore=false：items=%d total=%d more=%v", len(items), total, hasMore)
	}
	if claims.AllowCancel || claims.AllowRetry || claims.AllowRework || claims.Caps != (agent.Caps{}) {
		t.Fatalf("损坏日志详情仍只读且不开放写动作：%+v", claims)
	}

	c := ui.NewM3Controller(f.backend)
	c.OpenMemberDetail("coder.c1", stepC1, f.runID, ui.DetailLiveState{}, ui.DetailClaims{})
	v := c.View()
	if len(v.DetailView.Items) != 0 || v.DetailView.Total != 0 || v.DetailView.HasMore {
		t.Fatalf("M3 详情视图不得展示损坏日志的前缀：items=%d total=%d more=%v", len(v.DetailView.Items), v.DetailView.Total, v.DetailView.HasMore)
	}
}

// TestBackendM3StepDetailPromptSealedAndControllerCopy 验证真实 sealed step prompt 的完整读侧往返：
// store.SealPrompt → M3StepPrompt 逐字节原文、M3StepDetail live/claims 的真实存在性 → M3Controller 以 feed
// 消息 refs 打开真实 step 详情、copy enabled、点击后剪贴板逐字节原文并记录 CopiedPrompt；全程零模型调用、
// Runner/Publisher 计数与 Engine 投影不变。同时验证未知 run/step 与合成标记的 M3StepPrompt 返回 false。
func TestBackendM3StepDetailPromptSealedAndControllerCopy(t *testing.T) {
	f := newFixture(t)
	f.start()
	stepC1, _ := f.completeTwoPackages()
	rawPrompt := "  首行保留前导空白  \r\n第二行：αβγ\t\n\n尾随空行与空格保留  \n"
	if _, err := f.st.SealPrompt(f.runID, stepC1, []byte(rawPrompt), nil); err != nil {
		t.Fatalf("真实 store.SealPrompt: %v", err)
	}
	appended := appendFeedMessage(t, f.st, engine.Message{
		ID: "feed-coder-prompt", RunID: f.runID, Author: "coder.c1", Role: "coder", Kind: engine.KindCoderFact,
		Summary: "WP-1 完成", Body: "coder 结果正文", Refs: []string{stepC1, "detail:" + f.runID},
	})

	// 探针机制自检：证明注入的模型计数探针本身可计数；读取路径不得再触发它。
	if got := f.modelHits.Load(); got != 0 {
		t.Fatalf("前置：造数据阶段不应调用模型探针，实际 %d", got)
	}
	_, _ = f.modelProbe("probe-self-check")
	if got := f.modelHits.Load(); got != 1 {
		t.Fatalf("模型探针自检失败：人工调用一次后计数应为 1，实际 %d", got)
	}
	f.modelHits.Store(0)
	beforeProj := f.eng.Projection()
	runnerBefore := f.runnerHits.Load()
	pubsBefore := f.publishes.Load()

	// M3StepPrompt：真实 sealed step 逐字节原文；未知/合成/空参数 false。
	if got, ok := f.backend.M3StepPrompt(f.runID, stepC1); !ok || got != rawPrompt {
		t.Fatalf("M3StepPrompt 必须逐字节返回 sealed prompt：ok=%v got=%q", ok, got)
	}
	for _, q := range []struct{ runID, stepID string }{
		{f.runID, "step-does-not-exist"},
		{"run-does-not-exist", stepC1},
		{f.runID, f.runID + ":coder.c1"},
		{f.runID, ""},
		{"", stepC1},
	} {
		if got, ok := f.backend.M3StepPrompt(q.runID, q.stepID); ok {
			t.Fatalf("M3StepPrompt(%q,%q) 不应读到 prompt：%q", q.runID, q.stepID, got)
		}
	}

	// M3StepDetail：真实 step 的 live/claims 由真实 prompt 存在性决定，items 与直接 DetailReader(stepID) 一致。
	reader, err := engine.NewDetailReader(f.storeRoot)
	if err != nil {
		t.Fatalf("NewDetailReader: %v", err)
	}
	defer reader.Close()
	want, err := reader.Detail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if err != nil {
		t.Fatalf("direct DetailReader.Detail: %v", err)
	}
	live, claims, items, total, hasMore := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if live.RunID != f.runID || live.MemberID != "coder.c1" || live.StepID != stepC1 || live.StepMemberID != "coder.c1" || live.Status != "completed" {
		t.Fatalf("真实 step live 映射错误：%+v", live)
	}
	if !live.PromptStored || !live.HasPromptRef {
		t.Fatalf("已 seal prompt 的真实 step 必须置 PromptStored/HasPromptRef=true：%+v", live)
	}
	if !claims.AllowViewPrompt {
		t.Fatalf("真实 step sealed prompt 可读时 AllowViewPrompt 应为 true：%+v", claims)
	}
	if claims.AllowCancel || claims.AllowRetry || claims.AllowRework || claims.PauseSupported || claims.Caps != (agent.Caps{}) {
		t.Fatalf("只读适配不得开放取消/重试/打回/暂停或伪造 Caps：%+v", claims)
	}
	for name, reason := range map[string]string{"CancelReason": claims.CancelReason, "RetryReason": claims.RetryReason, "ReworkReason": claims.ReworkReason} {
		if strings.TrimSpace(reason) == "" {
			t.Fatalf("claims.%s 必须说明只读未接线原因：%+v", name, claims)
		}
	}
	if total != want.Total || hasMore != want.HasMore {
		t.Fatalf("total/hasMore 与 DetailReader 不一致：got=%d/%v want=%d/%v", total, hasMore, want.Total, want.HasMore)
	}
	wantDetailItemsEqual(t, "sealed prompt step 详情与 DetailReader", items, want.Items)

	// M3Controller：权威 feed 气泡 → OpenMessageDetail(refs=真实 step) → copy 按钮 enabled → 点击逐字节复制。
	c := ui.NewM3Controller(f.backend)
	var clipboard []string
	c.SetClipboard(func(text string) error {
		clipboard = append(clipboard, text)
		return nil
	})
	v0 := c.View()
	foundAppended := false
	for _, b := range v0.Bubbles {
		if b.Message.ID == appended.ID {
			foundAppended = true
		}
		if strings.HasPrefix(b.Message.ID, "engine-run-") || strings.HasPrefix(b.Message.ID, "local-user-") {
			t.Fatalf("权威 feed 不应混入合成 Final 或本地回显气泡：%+v", b.Message)
		}
	}
	if !foundAppended {
		t.Fatalf("真实 feed 中追加的消息应作为权威气泡展示：bubbles=%+v", v0.Bubbles)
	}
	sawCoderMember := false
	for _, m := range v0.Members {
		if m.MemberID == "coder.c1" {
			sawCoderMember = true
		}
	}
	if !sawCoderMember {
		t.Fatalf("真实 feed 成员应生成 coder.c1 徽标：%+v", v0.Members)
	}
	c.OpenMessageDetail(appended.ID, ui.DetailLiveState{}, ui.DetailClaims{})
	vd := c.View()
	if !vd.DetailOpen || vd.DetailView.RunID != f.runID || vd.DetailView.MemberID != "coder.c1" || vd.DetailView.StepID != stepC1 {
		t.Fatalf("feed 消息 refs 应打开真实 step 详情：%+v", vd.DetailView)
	}
	copyBtn, ok := findP1bActionButton(vd.DetailView.Actions, ui.DetailActionCopyPrompt)
	if !ok || copyBtn.Disabled {
		t.Fatalf("真实 sealed prompt 可读时复制按钮必须 enabled：%+v", copyBtn)
	}
	for _, id := range []string{ui.DetailActionCancel, ui.DetailActionRetry, ui.DetailActionRework} {
		b, ok := findP1bActionButton(vd.DetailView.Actions, id)
		if !ok || !b.Disabled || strings.TrimSpace(b.Reason) == "" {
			t.Fatalf("只读适配下 %s 必须 disabled 并带原因：%+v", id, b)
		}
	}
	if !reflect.DeepEqual(vd.DetailView.Items, items) || vd.DetailView.Total != total || vd.DetailView.HasMore != hasMore {
		t.Fatalf("M3 详情视图应直接采用 M3StepDetail 的 items/total/hasMore：view=%+v wantItems=%+v", vd.DetailView, items)
	}
	if err := c.DetailAction(ui.DetailActionCopyPrompt); err != nil {
		t.Fatalf("DetailAction(copy-prompt): %v", err)
	}
	if len(clipboard) != 1 || clipboard[0] != rawPrompt {
		t.Fatalf("剪贴板必须收到 sealed prompt 逐字节原文：writes=%d got=%q want=%q", len(clipboard), clipboard, rawPrompt)
	}
	if got, ok := c.CopiedPrompt(f.runID); !ok || got != rawPrompt {
		t.Fatalf("CopiedPrompt 应记录成功复制的 step prompt 原文：ok=%v got=%q", ok, got)
	}
	if notice := c.View().Notice; !strings.Contains(notice, "已复制") {
		t.Fatalf("复制成功应有提示：%q", notice)
	}

	// 纯读侧：不调模型、不新增 Runner 调用、不触发 Engine 发布回调、不改变 Engine 投影。
	if got := f.modelHits.Load(); got != 0 {
		t.Fatalf("P1b 读取/复制路径不得调用模型：探针计数 %d", got)
	}
	if got := f.runnerHits.Load(); got != runnerBefore {
		t.Fatalf("P1b 读取/复制路径不得新增 Runner 调用：before=%d after=%d", runnerBefore, got)
	}
	if got := f.publishes.Load(); got != pubsBefore {
		t.Fatalf("P1b 读取/复制路径不得触发 Engine 发布回调：before=%d after=%d", pubsBefore, got)
	}
	if after := f.eng.Projection(); !reflect.DeepEqual(beforeProj, after) {
		t.Fatal("P1b 读取/复制路径不得改变 Engine 投影")
	}
}

// findP1bActionButton 按 ID/ActionID/Kind 查找详情动作按钮（与 UI 的 detailActionButton 同语义）。
func findP1bActionButton(btns []ui.ActionButton, id string) (ui.ActionButton, bool) {
	for _, b := range btns {
		if b.ID == id || b.ActionID == id || b.Kind == id {
			return b, true
		}
	}
	return ui.ActionButton{}, false
}

// TestBackendM3StepDetailPromptMissingDisablesCopy 验证真实 Engine 中尚未 launch/seal 的 queued step：
// M3StepPrompt=false、M3StepDetail live.PromptStored/HasPromptRef=false、AllowViewPrompt=false 且带原因；
// M3Controller 的 copy 按钮 disabled+原因，点击被拒绝且不写剪贴板、不记录 CopiedPrompt。
//
// 用同一成员 coder.c1 的阻塞运行步骤 + 同成员排队步骤构造：Engine 同一成员同一时刻最多一个在飞步骤，
// 排队步骤尚未启动（P1b 写侧在 launchStep 前 seal），因此其 prompt 必然不存在，不依赖「是否已实现写侧」。
func TestBackendM3StepDetailPromptMissingDisablesCopy(t *testing.T) {
	hits := &atomic.Int64{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	f := newFixtureWithRunner(t, hits, blockingScriptedRunner(hits, started, release))
	f.start()
	steps := f.submitPackageBatch(f.runID, "cmd-two-pkgs", []agent.WorkPackage{
		{ID: "WP-1", Goal: "实现 WP-1", Owns: []string{"src/a.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
		{ID: "WP-2", Goal: "实现 WP-2", Owns: []string{"src/b.txt"}, ACs: []string{"AC-1"}, Assignee: "coder.c1"},
	})
	if len(steps) != 2 {
		t.Fatalf("前置：应登记两个真实步骤，实际 %v", steps)
	}
	select {
	case <-started:
	case <-time.After(waitStepTimeout):
		t.Fatal("等待阻塞 Runner 启动超时")
	}
	var runningID, queuedID string
	deadline := time.Now().Add(waitStepTimeout)
	for time.Now().Before(deadline) {
		if run, ok := f.eng.Projection().Runs[f.runID]; ok {
			runningID, queuedID = "", ""
			for _, id := range run.StepOrder {
				s := run.Steps[id]
				if s == nil {
					continue
				}
				switch s.Status {
				case engine.StepRunning:
					runningID = id
				case engine.StepQueued:
					queuedID = id
				}
			}
			if runningID != "" && queuedID != "" {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if runningID == "" || queuedID == "" {
		var statuses []string
		if run, ok := f.eng.Projection().Runs[f.runID]; ok {
			for _, id := range run.StepOrder {
				if s := run.Steps[id]; s != nil {
					statuses = append(statuses, id+"="+s.Status)
				}
			}
		}
		t.Fatalf("前置：同一成员应一个步骤运行中、一个步骤排队：%v", statuses)
	}

	if got, ok := f.backend.M3StepPrompt(f.runID, queuedID); ok {
		t.Fatalf("尚未启动的排队 step 不应存在 sealed prompt：%q", got)
	}
	live, claims, items, total, hasMore := f.backend.M3StepDetail(f.runID, "coder.c1", queuedID, engine.DetailFilterAll, 1, 50)
	if live.RunID != f.runID || live.MemberID != "coder.c1" || live.StepID != queuedID || live.Status != "queued" {
		t.Fatalf("排队 step live 映射错误：%+v", live)
	}
	if live.PromptStored || live.HasPromptRef {
		t.Fatalf("未 seal 的排队 step 不得置 PromptStored/HasPromptRef：%+v", live)
	}
	if claims.AllowViewPrompt {
		t.Fatalf("未 seal 的排队 step 不得 AllowViewPrompt：%+v", claims)
	}
	if strings.TrimSpace(claims.PromptReason) == "" {
		t.Fatalf("无 prompt 时必须说明禁用原因：%+v", claims)
	}
	if claims.AllowCancel || claims.AllowRetry || claims.AllowRework || claims.PauseSupported || claims.Caps != (agent.Caps{}) {
		t.Fatalf("排队 step 详情也保持只读：%+v", claims)
	}
	if len(items) > total || hasMore {
		t.Fatalf("空/未产生事件的排队 step 不应有矛盾分页：items=%d total=%d hasMore=%v", len(items), total, hasMore)
	}

	c := ui.NewM3Controller(f.backend)
	writes := 0
	c.SetClipboard(func(string) error {
		writes++
		return nil
	})
	c.OpenMemberDetail("coder.c1", queuedID, f.runID, ui.DetailLiveState{}, ui.DetailClaims{})
	v := c.View()
	copyBtn, ok := findP1bActionButton(v.DetailView.Actions, ui.DetailActionCopyPrompt)
	if !ok || !copyBtn.Disabled || strings.TrimSpace(copyBtn.Reason) == "" {
		t.Fatalf("无 sealed prompt 的排队 step 复制按钮必须 disabled 并带原因：%+v", copyBtn)
	}
	if err := c.DetailAction(ui.DetailActionCopyPrompt); err == nil {
		t.Fatal("disabled 的复制按钮被点击必须返回错误")
	}
	if writes != 0 {
		t.Fatalf("无 prompt 时不得写剪贴板：writes=%d", writes)
	}
	if _, ok := c.CopiedPrompt(f.runID); ok {
		t.Fatal("未成功复制不得记录 CopiedPrompt")
	}
	if notice := c.View().Notice; !strings.Contains(notice, "prompt") {
		t.Fatalf("禁用原因应写入 UI 提示：%q", notice)
	}
	if got, ok := f.backend.M3StepPrompt(f.runID, queuedID); ok {
		t.Fatalf("读取详情/点击禁用按钮后仍不得凭空出现 prompt：%q", got)
	}
}

// TestBackendReadCacheInvalidatesOnStateChangesAndReturnsCopies 验证 workbench 只读缓存的失效与深拷贝：
// 缓存签名必须跟随真实文件状态（ep.Version + feed.jsonl/events.jsonl/meta.json stat + prompts 目录条目），
// 覆盖新增 feed、追加事件、filter/page 变化、切 run、prompt 新增/替换/删除；读取错误不缓存（修复后
// 可恢复）；命中时返回深拷贝，调用方修改结果不影响缓存。
func TestBackendReadCacheInvalidatesOnStateChangesAndReturnsCopies(t *testing.T) {
	hits := &atomic.Int64{}
	f := newFixtureWithRunner(t, hits, continueAwareRunner(hits))
	f.start()
	stepC1, _ := f.completeTwoPackages()

	// ---- Feed 缓存：命中/深拷贝/新增消息（不改变 ep.Version 也要失效）/错误不缓存/新增 run ----
	msgs1, auth, err := f.backend.M3SessionFeed(f.sessionID)
	if err != nil || !auth || len(msgs1) == 0 {
		t.Fatalf("前置：生产 feed 应可读：len=%d auth=%v err=%v", len(msgs1), auth, err)
	}
	if len(msgs1[0].Refs) == 0 {
		t.Fatalf("前置：首条生产消息应有 Refs 验证深拷贝：%+v", msgs1[0])
	}
	origBody := msgs1[0].Body
	origRefs := append([]string(nil), msgs1[0].Refs...)
	msgs1[0].Body = "调用方篡改缓存副本"
	msgs1[0].Refs[0] = "tampered-ref"
	msgsAgain, auth, err := f.backend.M3SessionFeed(f.sessionID)
	if err != nil || !auth {
		t.Fatalf("二次读取 feed: auth=%v err=%v", auth, err)
	}
	if msgsAgain[0].Body != origBody || !reflect.DeepEqual(msgsAgain[0].Refs, origRefs) {
		t.Fatalf("M3SessionFeed 必须返回深拷贝，调用方修改不得污染缓存：got=%+v wantBody=%q wantRefs=%v", msgsAgain[0], origBody, origRefs)
	}
	// 直接向 feed.jsonl 追加消息（Engine 版本不变）：stat 变化必须使缓存失效并读到新消息。
	appendedFeed := appendFeedMessage(t, f.st, engine.Message{
		ID: "cache-feed-new", RunID: f.runID, Author: "analyst.a1", Role: "analyst", Kind: engine.KindSpec,
		Body: "cache feed 新消息", Refs: []string{"step-cache"}, At: time.Now().UTC(),
	})
	msgs2, auth, err := f.backend.M3SessionFeed(f.sessionID)
	if err != nil || !auth {
		t.Fatalf("新增 feed 后读取: auth=%v err=%v", auth, err)
	}
	if len(msgs2) != len(msgsAgain)+1 || msgs2[len(msgs2)-1].ID != appendedFeed.ID {
		t.Fatalf("新增 feed 后缓存必须失效并包含新消息：len=%d want=%d last=%s", len(msgs2), len(msgsAgain)+1, msgs2[len(msgs2)-1].ID)
	}

	// 损坏 feed -> 真实错误且 authoritative=false；修复（恢复原消息并加尾随空行改变 stat）后必须恢复成功，
	// 不能因为旧缓存仍在或错误被缓存而继续返回旧结果/空结果。
	feedPath := filepath.Join(f.st.RunDir(f.runID), "feed.jsonl")
	goodFeedBytes, err := os.ReadFile(feedPath)
	if err != nil {
		t.Fatalf("读取 feed.jsonl: %v", err)
	}
	af, err := os.OpenFile(feedPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("打开 feed.jsonl 追加坏行: %v", err)
	}
	if _, err := af.WriteString("{not-a-valid-feed-line\n"); err != nil {
		_ = af.Close()
		t.Fatalf("写入损坏 feed 行: %v", err)
	}
	if err := af.Close(); err != nil {
		t.Fatalf("关闭 feed.jsonl: %v", err)
	}
	if got, gotAuth, gotErr := f.backend.M3SessionFeed(f.sessionID); gotErr == nil || gotAuth || len(got) != 0 {
		t.Fatalf("损坏 feed 行必须返回 error/authoritative=false/空消息：msgs=%d auth=%v err=%v", len(got), gotAuth, gotErr)
	}
	if err := os.WriteFile(feedPath, append(append([]byte(nil), goodFeedBytes...), '\n'), 0o600); err != nil {
		t.Fatalf("恢复 feed.jsonl: %v", err)
	}
	msgsRecovered, auth, err := f.backend.M3SessionFeed(f.sessionID)
	if err != nil || !auth {
		t.Fatalf("修复 feed 后应恢复成功（错误不得被缓存）：auth=%v err=%v", auth, err)
	}
	if len(msgsRecovered) != len(msgs2) || msgsRecovered[len(msgsRecovered)-1].ID != appendedFeed.ID {
		t.Fatalf("修复 feed 后应读回全部原消息：len=%d want=%d last=%s", len(msgsRecovered), len(msgs2), msgsRecovered[len(msgsRecovered)-1].ID)
	}

	// 新增真实 run（Continue）改变 RunIDs：缓存必须失效并包含 run2 的生产消息。
	run2, stepAnalyst := f.startFeedContinueRun()
	msgsRun2, auth, err := f.backend.M3SessionFeed(f.sessionID)
	if err != nil || !auth {
		t.Fatalf("新增 run2 后读取 feed: auth=%v err=%v", auth, err)
	}
	if len(msgsRun2) <= len(msgsRecovered) {
		t.Fatalf("新增 run 后 feed 应包含 run2 的生产消息：got=%d old=%d", len(msgsRun2), len(msgsRecovered))
	}
	sawRun2 := false
	for _, m := range msgsRun2 {
		if m.RunID == run2 && m.Author == "analyst.a1" {
			sawRun2 = true
		}
	}
	if !sawRun2 {
		t.Fatalf("feed 应按 RunIDs 拼接 run2 的真实 analyst 消息：%+v", msgsRun2)
	}

	// ---- Step 详情缓存：深拷贝/追加事件（不需要 ep.Version 变化）/filter/page 变化/切 run ----
	live1, _, items1, total1, _ := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if len(items1) == 0 || live1.Meta.Cwd == "" {
		t.Fatalf("前置：stepC1 详情应有事件与 Meta.Cwd：items=%d meta=%+v", len(items1), live1.Meta)
	}
	origItem := items1[0]
	origCwd := live1.Meta.Cwd
	items1[0].Body = "调用方篡改详情副本"
	items1[0].Seq = 999999
	live1.Meta.Cwd = "tampered-cwd"
	liveAgain, _, itemsAgain, totalAgain, _ := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if totalAgain != total1 || itemsAgain[0].Body != origItem.Body || itemsAgain[0].Seq != origItem.Seq || liveAgain.Meta.Cwd != origCwd {
		t.Fatalf("M3StepDetail 必须返回深拷贝，调用方修改不得污染缓存：gotItem=%+v wantItem=%+v gotCwd=%q wantCwd=%q", itemsAgain[0], origItem, liveAgain.Meta.Cwd, origCwd)
	}
	newEv, err := f.st.AppendEvent(f.runID, store.EventRecord{
		Kind: "text", StepID: stepC1, MemberID: "coder.c1", Body: "cache-event-new", Origin: "fixture", Phase: "observed", Time: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("追加 fixture 事件: %v", err)
	}
	_, _, itemsAfter, totalAfter, _ := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if totalAfter != total1+1 {
		t.Fatalf("直接追加事件（ep.Version 未变）后详情缓存必须失效：total got=%d want=%d", totalAfter, total1+1)
	}
	foundNewEvent := false
	for _, it := range itemsAfter {
		if it.Seq == newEv.Seq && it.Body == "cache-event-new" {
			foundNewEvent = true
		}
	}
	if !foundNewEvent {
		t.Fatalf("追加事件应出现在详情 items 中：seq=%d items=%+v", newEv.Seq, itemsAfter)
	}

	// filter/page 变化走不同缓存键并反映真实分页（每页 1 条，两页首条不同）。
	_, _, page1, totalP1, moreP1 := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 1)
	_, _, page2, totalP2, moreP2 := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 2, 1)
	if totalP1 != totalAfter || totalP2 != totalAfter || len(page1) != 1 || len(page2) != 1 || !moreP1 || page1[0].Seq == page2[0].Seq {
		t.Fatalf("filter/page 变化必须重新按真实分页返回：total=%d/%d/%d page1=%+v page2=%+v more=%v/%v", totalP1, totalP2, totalAfter, page1, page2, moreP1, moreP2)
	}
	_, _, textItems, textTotal, _ := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterText, 1, 50)
	foundText := false
	for _, it := range textItems {
		if it.Body == "cache-event-new" {
			foundText = true
		}
	}
	if textTotal < 1 || !foundText {
		t.Fatalf("text 过滤应按真实事件过滤并命中新增 text 事件：total=%d items=%+v", textTotal, textItems)
	}

	// 切 run：查询 run2 的真实 analyst step 不应复用 run1 的缓存；再切回 run1 仍应正确。
	liveRun2, _, itemsRun2, _, _ := f.backend.M3StepDetail(run2, "analyst.a1", stepAnalyst, engine.DetailFilterAll, 1, 50)
	if liveRun2.RunID != run2 || liveRun2.MemberID != "analyst.a1" || liveRun2.StepID != stepAnalyst || len(itemsRun2) == 0 {
		t.Fatalf("切 run 后应返回 run2 的真实 step 详情：live=%+v items=%d", liveRun2, len(itemsRun2))
	}
	_, _, backItems, backTotal, _ := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if backTotal != totalAfter || len(backItems) != len(itemsAfter) {
		t.Fatalf("切回 run1 后详情应与之前一致：total=%d want=%d items=%d want=%d", backTotal, totalAfter, len(backItems), len(itemsAfter))
	}

	// ---- Prompt 缓存失效：新增/替换（直接改写文件造成摘要不符）/删除/重新 seal ----
	rawV1 := "cache prompt v1 原文\n"
	if _, err := f.st.SealPrompt(f.runID, stepC1, []byte(rawV1), nil); err != nil {
		t.Fatalf("SealPrompt v1: %v", err)
	}
	liveP1, claimsP1, _, _, _ := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if !liveP1.PromptStored || !liveP1.HasPromptRef || !claimsP1.AllowViewPrompt {
		t.Fatalf("新增 prompt 后详情应看到真实存在性：live=%+v claims=%+v", liveP1, claimsP1)
	}
	promptPath := filepath.Join(f.st.RunDir(f.runID), "prompts", stepC1+".txt")
	if err := os.WriteFile(promptPath, []byte("tampered prompt content does not match sealed digest"), 0o600); err != nil {
		t.Fatalf("直接改写 prompt 文件: %v", err)
	}
	liveTampered, claimsTampered, _, _, _ := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if liveTampered.PromptStored || liveTampered.HasPromptRef || claimsTampered.AllowViewPrompt || strings.TrimSpace(claimsTampered.PromptReason) == "" {
		t.Fatalf("替换 prompt 文件（摘要不符）后缓存必须失效并如实禁用复制：live=%+v claims=%+v", liveTampered, claimsTampered)
	}
	if err := os.Remove(promptPath); err != nil {
		t.Fatalf("删除 prompt 文件: %v", err)
	}
	liveDeleted, claimsDeleted, _, _, _ := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if liveDeleted.PromptStored || liveDeleted.HasPromptRef || claimsDeleted.AllowViewPrompt || strings.TrimSpace(claimsDeleted.PromptReason) == "" {
		t.Fatalf("删除 prompt 后缓存必须失效并如实禁用复制：live=%+v claims=%+v", liveDeleted, claimsDeleted)
	}
	if got, ok := f.backend.M3StepPrompt(f.runID, stepC1); ok {
		t.Fatalf("删除 prompt 后 M3StepPrompt 必须返回 false：%q", got)
	}
	rawV2 := "cache prompt v2 替换后的原文\n"
	if _, err := f.st.SealPrompt(f.runID, stepC1, []byte(rawV2), nil); err != nil {
		t.Fatalf("SealPrompt v2: %v", err)
	}
	liveP2, claimsP2, _, _, _ := f.backend.M3StepDetail(f.runID, "coder.c1", stepC1, engine.DetailFilterAll, 1, 50)
	if !liveP2.PromptStored || !liveP2.HasPromptRef || !claimsP2.AllowViewPrompt {
		t.Fatalf("重新 seal 新 prompt 后详情应恢复真实存在性：live=%+v claims=%+v", liveP2, claimsP2)
	}
	if got, ok := f.backend.M3StepPrompt(f.runID, stepC1); !ok || got != rawV2 {
		t.Fatalf("重新 seal 后 M3StepPrompt 应返回新原文：ok=%v got=%q", ok, got)
	}
}

// TestBackendM3SessionFeedRejectsCorruptLinesInMiddleAndTail 验证 store.ReadFeed 对非法行的修复一旦落盘后，
// workbench 的 M3SessionFeed 不会把坏行前的合法前缀静默当成成功结果：
//   - 中间坏行之后仍有合法消息；
//   - 坏尾行（坏行后无合法消息）。
//
// 两种情况都必须返回 err!=nil、authoritative=false、无半截消息（之后由 M3Controller 显示真实错误）。
// 本测试使用真实 store 与真实 feed.jsonl 文件；若 store 修复尚未落盘，此测试会失败（预期红，稍后复跑）。
func TestBackendM3SessionFeedRejectsCorruptLinesInMiddleAndTail(t *testing.T) {
	for _, tc := range []struct {
		name     string
		keepLast bool
	}{
		{"中间坏行后有合法消息", true},
		{"坏尾行", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.start()
			at := time.Date(2026, 12, 24, 9, 30, 0, 0, time.UTC)
			appendFeedMessage(t, f.st, engine.Message{ID: "line-1", RunID: f.runID, Author: "user", Kind: engine.KindUserInput, Body: "第一条合法消息", At: at})
			appendFeedMessage(t, f.st, engine.Message{ID: "line-2", RunID: f.runID, Author: "analyst.a1", Role: "analyst", Kind: engine.KindSpec, Body: "坏行之后的合法消息", At: at.Add(time.Second)})
			feedPath := filepath.Join(f.st.RunDir(f.runID), "feed.jsonl")
			raw, err := os.ReadFile(feedPath)
			if err != nil {
				t.Fatalf("读取 feed.jsonl: %v", err)
			}
			lines := strings.Split(strings.TrimRight(string(raw), "\r\n"), "\n")
			if len(lines) != 2 || lines[0] == "" || lines[1] == "" {
				t.Fatalf("前置：Feed.Append 应写出两条合法 JSON 行，实际 %d 行：%q", len(lines), string(raw))
			}
			content := lines[0] + "\n{not-a-valid-feed-json-line\n"
			if tc.keepLast {
				content += lines[1] + "\n"
			}
			if err := os.WriteFile(feedPath, []byte(content), 0o600); err != nil {
				t.Fatalf("写入含坏行的 feed.jsonl: %v", err)
			}

			msgs, authoritative, err := f.backend.M3SessionFeed(f.sessionID)
			if err == nil {
				t.Fatalf("非法 feed 行必须返回 error，不得静默截断成前缀成功：msgs=%+v auth=%v", msgs, authoritative)
			}
			if authoritative {
				t.Fatalf("非法 feed 行错误时不得声明权威结果：auth=%v err=%v", authoritative, err)
			}
			if len(msgs) != 0 {
				t.Fatalf("非法 feed 行错误时不得返回半截/伪造消息：%+v", msgs)
			}
		})
	}
}
