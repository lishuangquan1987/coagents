package workbench_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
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
	"coagents/internal/workbench"
)

// TestNewValidatesInputs 覆盖构造参数校验与数据根一致性，确保错误路径不 panic、不接管 Engine。
func TestNewValidatesInputs(t *testing.T) {
	f := newFixture(t)
	if _, err := workbench.New(nil, f.storeRoot); err == nil {
		t.Fatal("eng 为 nil 时 New 应返回错误")
	}
	if _, err := workbench.New(f.eng, ""); err == nil {
		t.Fatal("storeRoot 为空时 New 应返回错误")
	}
	if _, err := workbench.New(f.eng, "   "); err == nil {
		t.Fatal("storeRoot 仅空白时 New 应返回错误")
	}
	if _, err := workbench.New(f.eng, t.TempDir()); err == nil {
		t.Fatal("storeRoot 与 engine 数据根不一致时 New 应返回错误")
	}
	b, err := workbench.New(f.eng, f.storeRoot)
	if err != nil {
		t.Fatalf("合法参数构造失败: %v", err)
	}
	if b.Engine() != f.eng {
		t.Fatal("Engine() 应返回构造时绑定的真实 Engine")
	}
}

// TestBackendUnwiredSubmitDoesNotMutateEngine 验证 P2 仍未接线的命令（retry/rework/set-rules/update-rules/
// rescan/skip-scan/add-manual/install-bridge/未知/空 Kind）一律返回包装 ErrCommandNotWired 的错误
// （非空 Kind 的错误必须携带 Kind），不调用 Engine、不触发 Runner、不改动 Engine 投影或 Backend 投影
// （含本地控制面/告警）。已接线命令由 P2 测试覆盖真实行为，不在此断言拒绝。
func TestBackendUnwiredSubmitDoesNotMutateEngine(t *testing.T) {
	f := newFixture(t)
	f.start()
	f.completeTwoPackages()
	before := f.eng.Projection()
	beforeUI := f.backend.Projection()
	hitsBefore := f.runnerHits.Load()

	cmds := []ui.Command{
		{Kind: "retry", SessionID: f.sessionID},
		{Kind: "rework", SessionID: f.sessionID},
		{Kind: "set-rules", SessionID: f.sessionID},
		{Kind: "update-rules", SessionID: f.sessionID},
		{Kind: "rescan"},
		{Kind: "skip-scan", Epoch: 1},
		{Kind: "add-manual", Vendor: "fixture", Path: "/tmp/fixture"},
		{Kind: "install-bridge", InstanceID: "fixture-inst"},
		{Kind: "unknown-command", SessionID: f.sessionID},
		{Kind: ""},
	}
	for _, cmd := range cmds {
		err := f.backend.Submit(cmd)
		if err == nil {
			t.Fatalf("Submit(%q) 必须返回 ErrCommandNotWired，实际 nil", cmd.Kind)
		}
		if !errors.Is(err, workbench.ErrCommandNotWired) {
			t.Fatalf("Submit(%q) 错误必须包装 ErrCommandNotWired：%v", cmd.Kind, err)
		}
		if cmd.Kind != "" && !strings.Contains(err.Error(), cmd.Kind) {
			t.Fatalf("Submit 错误应携带命令 Kind=%q，实际 %q", cmd.Kind, err.Error())
		}
		if cmd.Kind == "" && !strings.Contains(err.Error(), "kind=") {
			t.Fatalf("空 Kind 的错误也必须明确携带 kind=%q，实际 %q", cmd.Kind, err.Error())
		}
		wrapped := fmt.Errorf("调用方包装: %w", err)
		if !errors.Is(wrapped, workbench.ErrCommandNotWired) {
			t.Fatalf("二次包装后仍应匹配 ErrCommandNotWired：%v", wrapped)
		}
	}

	if got := f.runnerHits.Load(); got != hitsBefore {
		t.Fatalf("Submit 不得触发 Runner：before=%d after=%d", hitsBefore, got)
	}
	after := f.eng.Projection()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("Submit 不得修改 Engine 投影（含 Version/会话/run/步骤）：\nbefore=%+v\nafter=%+v", before, after)
	}
	if afterUI := f.backend.Projection(); !reflect.DeepEqual(beforeUI, afterUI) {
		t.Fatalf("Submit 后 Backend 投影不应变化：\nbefore=%+v\nafter=%+v", beforeUI, afterUI)
	}
}

// TestBackendDetailDoesNotCallModel 验证成员详情读取零模型调用的有效证据：
//   - 先对注入的模型探针做一次自检，证明计数探针机制本身可计数（排除“探针没接上/永不触发”的空断言）；
//   - 再把计数清零并记录 Engine 投影、Publisher 发布次数与 Runner 调用次数，反复读取详情与未知目标后；
//   - engine.DetailWithModelCaller 探针保持 0、Runner 调用次数不变、Publisher 无新增发布、Engine 投影
//     深比较不变：读取期间没有模型调用、没有 Runner 启动、也没有任何 Engine 命令/回调/状态变化。
func TestBackendDetailDoesNotCallModel(t *testing.T) {
	f := newFixture(t)
	f.start()
	f.completeTwoPackages()
	if got := f.modelHits.Load(); got != 0 {
		t.Fatalf("前置：造数据阶段不应调用注入的模型探针，实际 %d 次", got)
	}
	if got := f.runnerHits.Load(); got != 2 {
		t.Fatalf("前置：两个工作包步骤应恰好调用脚本 Runner 2 次，实际 %d 次", got)
	}

	// 探针机制自检：同一 modelProbe 经 WithDetailOptions(DetailWithModelCaller) 注入 Backend 的
	// DetailReader；人工调用一次应使计数变为 1，证明计数闭包有效。随后清零再测真实读取路径。
	if f.modelProbe == nil {
		t.Fatal("前置：夹具未保存模型探针，无法自检")
	}
	_, _ = f.modelProbe("probe-self-check")
	if got := f.modelHits.Load(); got != 1 {
		t.Fatalf("模型探针自检失败：人工调用一次后计数应为 1，实际 %d", got)
	}
	f.modelHits.Store(0)

	beforeProj := f.eng.Projection()
	pubsBefore := f.publishes.Load()
	for i := 0; i < 5; i++ {
		live, claims, items := f.backend.M3SessionDetail(f.runID, "coder.c1")
		if live.RunID != f.runID || len(items) == 0 {
			t.Fatalf("第 %d 次读取应返回真实详情：live=%+v items=%d", i, live, len(items))
		}
		assertReadOnlyClaims(t, "coder.c1 详情", claims)
	}
	// 其它成员、无事件成员、未知 run/成员、空参数都不应触发模型调用或 Engine 回调。
	for _, q := range []struct{ runID, member string }{
		{f.runID, "coder.c2"}, {f.runID, "reviewer.r1"}, {"run-not-exist", "coder.c1"}, {f.runID, "ghost.member"}, {"", ""},
	} {
		_, _, _ = f.backend.M3SessionDetail(q.runID, q.member)
	}
	if got := f.modelHits.Load(); got != 0 {
		t.Fatalf("详情读取不得调用模型：探针计数 %d", got)
	}
	if got := f.runnerHits.Load(); got != 2 {
		t.Fatalf("详情读取阶段不得新增 Runner 调用：总调用 %d 次（期望 2）", got)
	}
	if got := f.publishes.Load(); got != pubsBefore {
		t.Fatalf("详情读取阶段不得触发 Engine 发布回调：before=%d after=%d", pubsBefore, got)
	}
	if afterProj := f.eng.Projection(); !reflect.DeepEqual(beforeProj, afterProj) {
		t.Fatalf("详情读取不得改变 Engine 投影：\nbefore=%+v\nafter=%+v", beforeProj, afterProj)
	}
}

// TestBackendDetailMatchesDetailReaderForMember 验证 M3SessionDetail 的 items 与直接 DetailReader
// 查询（stepID="" 全部步）逐项一致、只含该成员事件、不串成员/不串 run，claims/停证保守、未知返回零值。
func TestBackendDetailMatchesDetailReaderForMember(t *testing.T) {
	f := newFixture(t)
	f.start()
	f.completeTwoPackages()

	wantC1 := f.directDetail(f.runID, "coder.c1")
	wantC2 := f.directDetail(f.runID, "coder.c2")
	if len(wantC1.Items) == 0 || len(wantC2.Items) == 0 {
		t.Fatalf("前置：两个成员都应有持久化事件，c1=%d c2=%d", len(wantC1.Items), len(wantC2.Items))
	}
	if wantC1.Total != len(wantC1.Items) || wantC1.HasMore {
		t.Fatalf("前置：夹具事件数应小于单页上限，实际 total=%d items=%d hasMore=%v", wantC1.Total, len(wantC1.Items), wantC1.HasMore)
	}

	live, claims, items := f.backend.M3SessionDetail(f.runID, "coder.c1")
	if live.RunID != f.runID || live.MemberID != "coder.c1" || live.StepMemberID != "coder.c1" {
		t.Fatalf("live 路由字段应精确匹配请求的 run/member：%+v", live)
	}
	if live.StepID != f.runID+":coder.c1" {
		t.Fatalf("live.StepID 应为稳定的成员范围路由标记 %q，实际 %q", f.runID+":coder.c1", live.StepID)
	}
	if live.Status != "completed" {
		t.Fatalf("coder.c1 已完成步骤，live.Status 应为 completed，实际 %q", live.Status)
	}
	if live.PromptStored || live.HasPromptRef {
		t.Fatalf("Engine 未 seal prompt 原件，PromptStored/HasPromptRef 必须为 false：%+v", live)
	}
	if live.CancelRequested || live.Abandoned || live.WriteBlocked || live.PauseSupported {
		t.Fatalf("未发生取消/放弃/写阻断，不得置真：%+v", live)
	}
	if live.ProcessTreeReaped || live.ClosedOutputs || live.ToolsStopped || live.EffectsStopped ||
		live.ToolsUnknown || live.EffectsUnknown || len(live.UnknownTools) != 0 || len(live.UnknownEffects) != 0 || len(live.UnknownScopes) != 0 {
		t.Fatalf("P1a 停止/Unknown 字段必须保守留零：%+v", live)
	}
	if live.Caps != (agent.Caps{}) {
		t.Fatalf("live.Caps 必须全 false：%+v", live.Caps)
	}
	if live.Meta.Cwd != f.repo || live.Meta.Worktree != f.repo || live.Meta.WorkPackage != "WP-1" {
		t.Fatalf("Meta 应映射真实步骤字段：%+v", live.Meta)
	}
	assertReadOnlyClaims(t, "coder.c1 详情", claims)
	wantDetailItemsEqual(t, "coder.c1 详情与 DetailReader", items, wantC1.Items)

	// 合成 StepID 不是真实 Engine step ID：拿它当 stepID 查询 DetailReader 查不到任何事件，
	// 因此实现必须以 stepID="" 查询该成员全部事件（已在上面逐项对齐）。
	reader, err := engine.NewDetailReader(f.storeRoot)
	if err != nil {
		t.Fatalf("NewDetailReader: %v", err)
	}
	defer reader.Close()
	if bySynthetic, err := reader.Detail(f.runID, "coder.c1", live.StepID, engine.DetailFilterAll, 1, 500); err != nil {
		t.Fatalf("按合成 StepID 查询 DetailReader 不应报错（应为空结果）：%v", err)
	} else if len(bySynthetic.Items) != 0 {
		t.Fatalf("合成 StepID 不应命中真实 step 事件：%+v", bySynthetic.Items)
	}

	// 用原始持久事件核对成员归属：每个 item 必须属于 coder.c1，且覆盖其全部事件、不含 coder.c2 的事件。
	jst, err := f.st.ReadEvents(f.runID)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	rawMember := make(map[uint64]string, len(jst.Records))
	rawC1 := make(map[uint64]bool)
	rawKinds := make(map[string]bool)
	for _, ev := range jst.Records {
		rawMember[ev.Seq] = ev.MemberID
		if ev.MemberID == "coder.c1" {
			rawC1[ev.Seq] = true
			rawKinds[ev.Kind] = true
		}
	}
	if !rawKinds["step.started"] || !rawKinds["step.completed"] {
		t.Fatalf("前置：coder.c1 的 step.started/step.completed 应由真实 Engine 落盘 events.jsonl，实际 kinds=%v", rawKinds)
	}
	gotSeqs := make(map[uint64]bool, len(items))
	for _, it := range items {
		if rawMember[it.Seq] != "coder.c1" {
			t.Fatalf("coder.c1 详情含不属于该成员的事件 seq=%d（原始 MemberID=%q）", it.Seq, rawMember[it.Seq])
		}
		gotSeqs[it.Seq] = true
	}
	if len(gotSeqs) != len(rawC1) {
		t.Fatalf("coder.c1 详情未覆盖其全部持久事件：got=%d raw=%d", len(gotSeqs), len(rawC1))
	}
	for _, ev := range wantC2.Items {
		if gotSeqs[ev.Seq] {
			t.Fatalf("coder.c1 详情包含 coder.c2 的事件 seq=%d（串成员）", ev.Seq)
		}
	}

	live2, claims2, items2 := f.backend.M3SessionDetail(f.runID, "coder.c2")
	if live2.MemberID != "coder.c2" || live2.Status != "completed" || live2.StepID != f.runID+":coder.c2" {
		t.Fatalf("coder.c2 详情 live 映射错误：%+v", live2)
	}
	assertReadOnlyClaims(t, "coder.c2 详情", claims2)
	wantDetailItemsEqual(t, "coder.c2 详情与 DetailReader", items2, wantC2.Items)

	// 属于该 run 但没有任何步骤的成员：可返回 live/claims（成员有效），items 为空。
	liveR, claimsR, itemsR := f.backend.M3SessionDetail(f.runID, "reviewer.r1")
	if liveR.RunID != f.runID || liveR.MemberID != "reviewer.r1" || liveR.StepMemberID != "reviewer.r1" || liveR.StepID != f.runID+":reviewer.r1" {
		t.Fatalf("reviewer 成员有效，live 应带精确路由：%+v", liveR)
	}
	if liveR.Status != "idle" {
		t.Fatalf("无步骤成员 status 应为 idle，实际 %q", liveR.Status)
	}
	if len(itemsR) != 0 {
		t.Fatalf("无步骤成员不应读到任何事件：%+v", itemsR)
	}
	assertReadOnlyClaims(t, "reviewer 详情", claimsR)

	// 未知/空参数必须返回零值 live/claims/items，不得回退到活动会话或泄露别的成员数据。
	for _, tc := range []struct{ name, runID, member string }{
		{"未知 run", "run-does-not-exist", "coder.c1"},
		{"未知成员", f.runID, "ghost.member"},
		{"空 runID", "", "coder.c1"},
		{"空 memberID", f.runID, ""},
		{"均为空", "", ""},
	} {
		t.Run("零值/"+tc.name, func(t *testing.T) {
			l, c, its := f.backend.M3SessionDetail(tc.runID, tc.member)
			if !reflect.DeepEqual(l, ui.DetailLiveState{}) {
				t.Fatalf("应返回零值 live，实际 %+v", l)
			}
			if !reflect.DeepEqual(c, ui.DetailClaims{}) {
				t.Fatalf("应返回零值 claims，实际 %+v", c)
			}
			if len(its) != 0 {
				t.Fatalf("应返回空 items，实际 %d 条：%+v", len(its), its)
			}
		})
	}

	// 同一 Engine 的第二个会话：成员校验必须绑定 run 所属会话，不能跨会话放行或读到前一 run 的事件。
	otherRunID := "run-workbench-other"
	otherRules := agent.FrozenRules{
		ID: "fr-workbench-other", Merge: "work=manual,main=manual",
		Roles: []agent.FrozenRole{
			{RoleID: "coder", Member: "coder.x1", AgentID: "fixture", Prompt: "其它会话规则", Sandbox: "workspace-write", Approval: "never"},
		},
	}
	f.startSession("sess-workbench-other", otherRunID, otherRules, []agent.SessionBinding{
		{Member: "coder.x1", AgentID: "fixture", Driver: "fixture-driver", SessionID: "backend-x1", Cwd: f.repo},
	})
	for _, tc := range []struct{ name, runID, member string }{
		{"旧 run 不认别的会话成员", f.runID, "coder.x1"},
		{"新 run 不认别的会话成员", otherRunID, "coder.c1"},
	} {
		t.Run("跨会话隔离/"+tc.name, func(t *testing.T) {
			l, c, its := f.backend.M3SessionDetail(tc.runID, tc.member)
			if !reflect.DeepEqual(l, ui.DetailLiveState{}) || !reflect.DeepEqual(c, ui.DetailClaims{}) || len(its) != 0 {
				t.Fatalf("跨会话成员必须视为不属于该 run：live=%+v claims=%+v items=%d", l, c, len(its))
			}
		})
	}
	liveOther, claimsOther, itemsOther := f.backend.M3SessionDetail(otherRunID, "coder.x1")
	if liveOther.RunID != otherRunID || liveOther.MemberID != "coder.x1" || liveOther.StepID != otherRunID+":coder.x1" || liveOther.Status != "idle" {
		t.Fatalf("新会话成员详情路由错误：%+v", liveOther)
	}
	if len(itemsOther) != 0 {
		t.Fatalf("新 run 的无步骤成员不应读到别的 run 的事件：%+v", itemsOther)
	}
	assertReadOnlyClaims(t, "新会话成员详情", claimsOther)
}

// TestBackendM3ControllerReadsPersistedDetail 验证真实 M3Controller 只读消费 Backend：
// 群聊只展示真实 Engine 生产 feed 的消息；打开成员详情能看到真实 Engine 持久事件与 step prompt 能力；
// 写动作仍 disabled 并带原因；读取与点击禁用动作都不改 Engine。
func TestBackendM3ControllerReadsPersistedDetail(t *testing.T) {
	f := newFixture(t)
	f.start()
	stepC1, _ := f.completeTwoPackages()
	wantC1 := f.directDetail(f.runID, "coder.c1")
	before := f.eng.Projection()

	c := ui.NewM3Controller(f.backend)
	v0 := c.View()
	// 不依赖 M3Controller 构造时初始化 ChatRunID（HEAD 尚未含恢复归档任务在构造器里的初始化）；
	// 下方 OpenMember 路由后仍断言 ChatRunID 正确绑定到真实 run。
	if v0.ActiveSessionID != f.sessionID || !v0.Frozen || v0.Running {
		t.Fatalf("M3 View 应绑定真实活动会话与 run：active=%q frozen=%v running=%v", v0.ActiveSessionID, v0.Frozen, v0.Running)
	}
	// 真实 Engine 写侧已把两个工作包步骤的成员结果写入 feed.jsonl：M3 只展示这些生产消息，
	// 不展示任何本地回显或合成的单值 Final。
	if len(v0.Bubbles) != 2 || len(v0.Members) != 2 {
		t.Fatalf("M3 View 应只展示真实 Engine 生产 feed 的 2 条结果与 2 个成员：bubbles=%d members=%d", len(v0.Bubbles), len(v0.Members))
	}
	for _, b := range v0.Bubbles {
		if b.Message.Kind != engine.KindCoderFact || !strings.HasPrefix(b.Message.ID, "feed-result-step-pkg-") || strings.HasPrefix(b.Message.ID, "engine-run-") {
			t.Fatalf("M3 群聊内容必须来自真实 feed，不得合成 Final/本地回显：%+v", b.Message)
		}
	}

	c.OpenMember("coder.c1")
	vd := c.View()
	if !vd.DetailOpen || vd.ChatRunID != f.runID {
		t.Fatalf("OpenMember 应打开成员详情并保持 chat run 绑定：open=%v chat=%q", vd.DetailOpen, vd.ChatRunID)
	}
	// feed 结果消息的 Refs 以真实 stepID 开头，OpenMember 据此直接进入真实 step 详情。
	if vd.DetailView.RunID != f.runID || vd.DetailView.MemberID != "coder.c1" || vd.DetailView.StepID != stepC1 {
		t.Fatalf("详情路由应为真实 run/member 与 feed refs 的真实 stepID：%+v", vd.DetailView)
	}
	wantDetailItemsEqual(t, "M3 OpenMember 详情", vd.DetailView.Items, wantC1.Items)
	if vd.DetailView.Total != len(wantC1.Items) || vd.DetailView.HasMore || vd.DetailView.Filter != "all" {
		t.Fatalf("M3 详情分页元信息应与真实事件一致：total=%d want=%d hasMore=%v filter=%q", vd.DetailView.Total, len(wantC1.Items), vd.DetailView.HasMore, vd.DetailView.Filter)
	}
	// 真实 step 的 prompt 已由 Engine 在 launch 前 seal：只读复制可用；取消/重试/打回仍只读禁用。
	copyBtn, ok := findP1bActionButton(vd.DetailView.Actions, ui.DetailActionCopyPrompt)
	if !ok || copyBtn.Disabled {
		t.Fatalf("真实 step prompt 已 seal，复制按钮应 enabled：%+v", copyBtn)
	}
	for _, id := range []string{ui.DetailActionCancel, ui.DetailActionRetry, ui.DetailActionRework} {
		b, ok := findP1bActionButton(vd.DetailView.Actions, id)
		if !ok || !b.Disabled || strings.TrimSpace(b.Reason) == "" {
			t.Fatalf("只读适配下 %s 必须 disabled 并带原因：%+v", id, b)
		}
	}
	if vd.DetailView.Stop.Stopped || vd.DetailView.Stop.SafeCancelled || !vd.DetailView.Stop.ConflictBlocked || vd.DetailView.Stop.Severity == "ok" {
		t.Fatalf("P1a 未证实停止，Stop 标签不得显示已停止/安全取消：%+v", vd.DetailView.Stop)
	}
	if vd.DetailView.Meta.Cwd != f.repo || vd.DetailView.Meta.WorkPackage != "WP-1" {
		t.Fatalf("详情 Meta 应来自真实步骤：%+v", vd.DetailView.Meta)
	}

	// 对 disabled 动作发起点击：必须被拒绝，不提交命令、不改变 Engine。
	if err := c.DetailAction(ui.DetailActionCancel); err == nil {
		t.Fatal("只读适配下详情取消按钮必须 disabled，DetailAction 应返回错误")
	}
	if !reflect.DeepEqual(before, f.eng.Projection()) {
		t.Fatal("打开详情/点击禁用动作不得修改 Engine 投影")
	}

	// 属于同一 run 但无步骤的 reviewer：详情可打开但无事件、无 enabled 动作。
	c.OpenMember("reviewer.r1")
	vr := c.View()
	if !vr.DetailOpen || vr.DetailView.RunID != f.runID || vr.DetailView.MemberID != "reviewer.r1" {
		t.Fatalf("reviewer 详情应绑定 run/member：open=%v run=%q member=%q", vr.DetailOpen, vr.DetailView.RunID, vr.DetailView.MemberID)
	}
	if len(vr.DetailView.Items) != 0 || vr.DetailView.Total != 0 {
		t.Fatalf("reviewer 无步骤，不应读到任何事件：items=%d total=%d", len(vr.DetailView.Items), vr.DetailView.Total)
	}
	assertNoEnabledDetailActions(t, "reviewer 详情", vr.DetailView.Actions)
	if !reflect.DeepEqual(before, f.eng.Projection()) {
		t.Fatal("查看 reviewer 详情不得修改 Engine 投影")
	}
}

// TestBackendDetailJournalCorruptReturnsNoItems 验证损坏 events.jsonl 的容错：DetailReader 会返回
// 损坏点之前的合法前缀并置 JournalCorrupt=true；Backend 返回类型没有完整性/损坏标记，因此必须
// 返回空 items（不把损坏日志的前缀当完整成员事件），同时 live 路由/claims 仍可保守返回。
func TestBackendDetailJournalCorruptReturnsNoItems(t *testing.T) {
	f := newFixture(t)
	f.start()
	f.completeTwoPackages()
	beforeLive, _, goodItems := f.backend.M3SessionDetail(f.runID, "coder.c1")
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

	// 对照：直接 DetailReader 仍返回损坏前合法前缀，但 JournalCorrupt=true（前缀不是完整结果）。
	reader, err := engine.NewDetailReader(f.storeRoot)
	if err != nil {
		t.Fatalf("NewDetailReader: %v", err)
	}
	defer reader.Close()
	res, err := reader.Detail(f.runID, "coder.c1", "", engine.DetailFilterAll, 1, 500)
	if err != nil {
		t.Fatalf("损坏日志下 DetailReader 仍应返回合法前缀与 JournalCorrupt：%v", err)
	}
	if !res.JournalCorrupt || len(res.Items) == 0 {
		t.Fatalf("前置：应复现 JournalCorrupt=true 且存在合法前缀：corrupt=%v items=%d", res.JournalCorrupt, len(res.Items))
	}

	live, claims, items := f.backend.M3SessionDetail(f.runID, "coder.c1")
	if live.RunID != f.runID || live.MemberID != "coder.c1" {
		t.Fatalf("损坏日志不应影响 live 路由字段：%+v", live)
	}
	if len(items) != 0 {
		t.Fatalf("JournalCorrupt=true 时必须返回空 items，不得把损坏前缀当完整事件：%d 条 %+v", len(items), items)
	}
	assertReadOnlyClaims(t, "损坏日志详情", claims)
}

// TestBackendDetailPaginationOverMaxPage 验证成员事件超过单页上限（engine.DetailMaxPageSize=500）时
// M3SessionDetail 会逐页读全：总数、首尾、无重复、严格递增，并与直接 DetailReader 全部页逐项一致。
// 额外事件是单测构造的分页夹具：按 store.EventRecord 的公开结构与 CRC32 规范一次性追加合法 journal 行
// （Kind=fixture.pagination，仍经 DetailReader 的 JSON/CRC/序号校验读取）；它们不是 Engine 业务产物。
func TestBackendDetailPaginationOverMaxPage(t *testing.T) {
	f := newFixture(t)
	f.start()
	stepC1, _ := f.completeTwoPackages()
	const extra = 510

	jst, err := f.st.ReadEvents(f.runID)
	if err != nil {
		t.Fatalf("读取当前 journal 前缀: %v", err)
	}
	if jst.Corrupt {
		t.Fatalf("前置：当前 journal 不应损坏：%+v", jst)
	}
	now := time.Now().UTC()
	var buf bytes.Buffer
	for i := 0; i < extra; i++ {
		rec := store.EventRecord{
			Seq: jst.CompleteSeq + uint64(i) + 1, Kind: "fixture.pagination", Time: now,
			StepID: stepC1, MemberID: "coder.c1", Body: fmt.Sprintf("分页夹具事件 %03d", i),
			Origin: "fixture", Phase: "observed",
		}
		// 与 store 事件 CRC 规范一致：CRC32(IEEE) 覆盖 CRC=0 时的规范 JSON。
		raw, merr := json.Marshal(rec)
		if merr != nil {
			t.Fatalf("序列化分页夹具事件 #%d: %v", i, merr)
		}
		rec.CRC = crc32.ChecksumIEEE(raw)
		line, merr := json.Marshal(rec)
		if merr != nil {
			t.Fatalf("序列化分页夹具事件（含 CRC）#%d: %v", i, merr)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	eventsPath := filepath.Join(f.st.RunDir(f.runID), "events.jsonl")
	af, err := os.OpenFile(eventsPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("打开 events.jsonl 追加分页夹具: %v", err)
	}
	if _, err := af.Write(buf.Bytes()); err != nil {
		_ = af.Close()
		t.Fatalf("追加分页夹具事件: %v", err)
	}
	if err := af.Close(); err != nil {
		t.Fatalf("关闭 events.jsonl: %v", err)
	}

	live, claims, items := f.backend.M3SessionDetail(f.runID, "coder.c1")
	if live.RunID != f.runID || live.Status != "completed" {
		t.Fatalf("分页夹具不应改变 live 映射：%+v", live)
	}
	assertReadOnlyClaims(t, "分页详情", claims)

	want := f.directAllDetail(f.runID, "coder.c1")
	if len(want) <= engine.DetailMaxPageSize {
		t.Fatalf("前置：事件总数必须超过单页上限 %d，实际 %d", engine.DetailMaxPageSize, len(want))
	}
	if len(want) != 2+extra {
		t.Fatalf("前置：该成员事件总数应为 2 个步骤事件 + %d 条分页夹具，实际 %d", extra, len(want))
	}
	if len(items) != len(want) {
		t.Fatalf(">500 事件必须逐页读全：got=%d want=%d", len(items), len(want))
	}
	wantDetailItemsEqual(t, "分页详情与 DetailReader 全部页", items, want)

	seen := make(map[uint64]bool, len(items))
	for i, it := range items {
		if seen[it.Seq] {
			t.Fatalf("分页结果出现重复 seq=%d", it.Seq)
		}
		seen[it.Seq] = true
		if i > 0 && items[i-1].Seq >= it.Seq {
			t.Fatalf("分页结果 seq 必须严格递增：第 %d 项 %d 之后出现 %d", i, items[i-1].Seq, it.Seq)
		}
	}
	if items[0].Seq != want[0].Seq || items[len(items)-1].Seq != want[len(want)-1].Seq {
		t.Fatalf("分页结果首尾应与 DetailReader 全部页一致：got first=%d last=%d want first=%d last=%d",
			items[0].Seq, items[len(items)-1].Seq, want[0].Seq, want[len(want)-1].Seq)
	}

	// 单页对照：首页恰好 500 条且 HasMore=true；第 501 条应由第二页补上。
	page1 := f.directDetail(f.runID, "coder.c1")
	if len(page1.Items) != engine.DetailMaxPageSize || !page1.HasMore {
		t.Fatalf("前置：DetailReader 首页应恰为 %d 条且 HasMore=true：items=%d hasMore=%v", engine.DetailMaxPageSize, len(page1.Items), page1.HasMore)
	}
	wantDetailItemsEqual(t, "首页 500 条与 DetailReader 首页", items[:len(page1.Items)], page1.Items)
	if items[engine.DetailMaxPageSize].Seq != want[engine.DetailMaxPageSize].Seq {
		t.Fatalf("第 501 条应来自第二页且与全部页一致：got=%d want=%d", items[engine.DetailMaxPageSize].Seq, want[engine.DetailMaxPageSize].Seq)
	}
}

// TestBackendAbandonmentIsolatedPerRunSameStepID 验证放弃等待状态按 run 隔离（M2）：同一 Engine 两个 run
// 都含同成员 coder.c1 的同名 StepID "shared-step"，仅 run1 有真实 Abandonment；run2 绝不能因跨 run
// 聚合 Projection.Abandonments 的同 StepID 匹配而被误判 Abandoned，run 级状态也不得被污染。
func TestBackendAbandonmentIsolatedPerRunSameStepID(t *testing.T) {
	hits := &atomic.Int64{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	base := scriptedRunner(hits)
	runner := engine.RunnerFunc(func(ctx context.Context, spec engine.StepSpec, emit func(engine.StepEvent)) (engine.StepResult, error) {
		if spec.SessionID == "sess-workbench" && spec.Prompt == "block-me" {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-ctx.Done():
				err := ctx.Err()
				return engine.StepResult{Err: err, WriteState: engine.WriteUnknown}, err
			}
		}
		return base.Run(ctx, spec, emit)
	})
	f := newFixtureWithRunner(t, hits, runner)
	f.start()

	// 第二个会话/run（不同 Binding 会话 ID），成员集合与角色规则相同（含 coder.c1）。
	rules2 := testRules()
	rules2.ID = "fr-workbench-second"
	run2 := "run-workbench-2"
	bindings2 := []agent.SessionBinding{
		{Member: "coder.c1", AgentID: "fixture", Driver: "fixture-driver", SessionID: "backend2-c1", Cwd: f.repo, ModelChoice: agent.ModelChoice{Mode: "pick", InstanceID: "fixture-inst", Selected: "fixture-model"}},
	}
	f.startSession("sess-workbench-second", run2, rules2, bindings2)

	// 先让 run2 的 coder.c1 步骤 "shared-step" 真实完成（无放弃）。
	f.submitStep(run2, "sess-workbench-second", "shared-step", "coder.c1", "src/shared.txt", "quick", "cmd-submit-shared-run2")
	f.waitStep(run2, "shared-step", engine.StepDone)

	// 再在 run1 启动同成员同 StepID 的阻塞步骤并真实放弃等待。
	f.submitStep(f.runID, f.sessionID, "shared-step", "coder.c1", "src/other.txt", "block-me", "cmd-submit-shared-run1")
	select {
	case <-started:
	case <-time.After(waitStepTimeout):
		t.Fatal("等待 run1 的阻塞脚本 Runner 启动超时")
	}
	f.waitStep(f.runID, "shared-step", engine.StepRunning)
	payload, err := json.Marshal(engine.ConfirmAbandon{Confirmed: true, Reason: "只放弃 run1 的等待", Actor: "user", StepID: "shared-step"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.eng.Submit(engine.Command{ID: "cmd-abandon-shared-run1", RunID: f.runID, Kind: engine.CmdAbandonStop, Payload: payload})
	if err != nil || !res.Accepted || res.Status != "abandoned" || res.StepID != "shared-step" {
		t.Fatalf("run1 的真实 CmdAbandonStop 应被接受：res=%+v err=%v", res, err)
	}
	f.waitStep(f.runID, "shared-step", engine.StepAbandoned)

	// 前置：聚合投影确有 run1 的放弃记录，且两个 run 都有同名 StepID 的同成员步骤（旧实现会误判 run2）。
	ep := f.eng.Projection()
	if len(ep.Abandonments) == 0 {
		t.Fatalf("前置：Engine.Projection.Abandonments 应含 run1 的放弃记录：%+v", ep.Abandonments)
	}
	step1, step2 := ep.Runs[f.runID].Steps["shared-step"], ep.Runs[run2].Steps["shared-step"]
	if step1 == nil || step2 == nil || step1.MemberID != "coder.c1" || step2.MemberID != "coder.c1" {
		t.Fatalf("前置：两个 run 应各有同成员同 StepID 的步骤：run1=%+v run2=%+v", step1, step2)
	}
	if len(ep.Runs[run2].Abandonments) != 0 {
		t.Fatalf("前置：run2 自身不应有 Abandonment：%+v", ep.Runs[run2].Abandonments)
	}

	// run1：真实放弃 → Abandoned=true、Status=abandoned。
	l1, claims1, items1 := f.backend.M3SessionDetail(f.runID, "coder.c1")
	if l1.RunID != f.runID || l1.Status != "abandoned" || !l1.Abandoned {
		t.Fatalf("被放弃的 run1 成员应映射 abandoned/Abandoned=true：%+v", l1)
	}
	assertReadOnlyClaims(t, "run1 放弃详情", claims1)
	wantDetailItemsEqual(t, "run1 放弃详情与 DetailReader", items1, f.directDetail(f.runID, "coder.c1").Items)

	// run2：同成员同 StepID，但没有本 run 的 Abandonment → 绝不能被 run1 的聚合记录误判。
	l2, claims2, items2 := f.backend.M3SessionDetail(run2, "coder.c1")
	if l2.RunID != run2 || l2.Status != "completed" || l2.Abandoned {
		t.Fatalf("run2 同成员同 StepID 不得继承 run1 的放弃状态：%+v", l2)
	}
	if l2.Meta.WorkPackage != "" {
		t.Fatalf("run2 的步骤未绑定工作包，Meta.WorkPackage 应留空：%+v", l2.Meta)
	}
	assertReadOnlyClaims(t, "run2 未放弃详情", claims2)
	wantDetailItemsEqual(t, "run2 详情与 DetailReader", items2, f.directDetail(run2, "coder.c1").Items)
	if len(items2) < 2 || items2[len(items2)-1].Kind != "step.completed" {
		t.Fatalf("run2 应有真实完成的 step.completed 事件：%+v", items2)
	}

	// M3StepDetail 的真实 step 路由只认该 step 自己的放弃事实：run1 的 shared-step 为 abandoned，
	// run2 的同名 step 不受影响；与 M3SessionDetail 的成员级映射保持一致。
	ls1, cs1, _, _, _ := f.backend.M3StepDetail(f.runID, "coder.c1", "shared-step", engine.DetailFilterAll, 1, 50)
	if ls1.RunID != f.runID || ls1.StepID != "shared-step" || ls1.Status != "abandoned" || !ls1.Abandoned || ls1.CancelRequested {
		t.Fatalf("run1 真实 step 详情应映射 abandoned/Abandoned=true：%+v", ls1)
	}
	if cs1.AllowCancel || cs1.AllowRetry || cs1.AllowRework || cs1.PauseSupported || cs1.Caps != (agent.Caps{}) {
		t.Fatalf("run1 真实 step 详情仍只读：%+v", cs1)
	}
	ls2, cs2, itemsStep2, _, _ := f.backend.M3StepDetail(run2, "coder.c1", "shared-step", engine.DetailFilterAll, 1, 50)
	if ls2.RunID != run2 || ls2.StepID != "shared-step" || ls2.Status != "completed" || ls2.Abandoned {
		t.Fatalf("run2 同成员同 StepID 的真实 step 详情不得继承 run1 的放弃状态：%+v", ls2)
	}
	if cs2.AllowCancel || cs2.AllowRetry || cs2.AllowRework || cs2.PauseSupported || cs2.Caps != (agent.Caps{}) {
		t.Fatalf("run2 真实 step 详情仍只读：%+v", cs2)
	}
	if len(itemsStep2) < 2 || itemsStep2[len(itemsStep2)-1].Kind != "step.completed" {
		t.Fatalf("run2 真实 step 详情应有真实完成的 step.completed 事件：%+v", itemsStep2)
	}

	// run 级状态同样按 run 隔离：run2 仍 idle，不被 run1 的 abandon 污染。
	sawRun2 := false
	for _, s := range f.backend.Projection().Sessions {
		if s.ID != "sess-workbench-second" {
			continue
		}
		sawRun2 = true
		if s.Run == nil || s.Run.RunID != run2 || s.Run.Status != "idle" {
			t.Fatalf("run2 的投影状态不应被 run1 的放弃等待污染：%+v", s.Run)
		}
	}
	if !sawRun2 {
		t.Fatalf("投影应包含第二个会话 sess-workbench-second：%+v", f.backend.Projection().Sessions)
	}
}
