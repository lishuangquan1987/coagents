package ui

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// m3SessionsTestProjection 返回 P2 会话条用的三会话投影：A/B 已冻结且各有独立 run，C 是未冻结草稿。
func m3SessionsTestProjection() Projection {
	return Projection{
		ActiveSessionID: "s1",
		Sessions: []SessionProjection{
			{
				ID: "s1", Dir: `E:\repo-a`, Frozen: true, DefaultRole: "analyst", Model: "m1", DriverID: "d1",
				Run: &RunProjection{RunID: "run-1", Status: "completed", Final: "A final"},
			},
			{
				ID: "s2", Dir: `E:\repo-b`, Frozen: true, DefaultRole: "coder", Model: "m2", DriverID: "d2",
				Run: &RunProjection{RunID: "run-2", Status: "completed", Final: "B final"},
			},
			{
				ID: "s3", Dir: `E:\repo-c`, Frozen: false, DefaultRole: "analyst", Model: "m3", DriverID: "d3",
			},
		},
	}
}

// m3SessionsTestFeeds 给 A/B 各自一份权威 feed，消息 ID 与正文互不重叠，便于断言切换后旧气泡不残留。
func m3SessionsTestFeeds() map[string][]Message {
	return map[string][]Message{
		"s1": {
			{ID: "feed-a-user", RunID: "run-1", Author: "user", Kind: "user-input", Body: "A 会话消息"},
			{ID: "feed-a-coder", RunID: "run-1", Author: "coder.c1", Role: "coder", Kind: "coder-result", Summary: "A coder 摘要", Body: "A coder 正文", Refs: []string{"step-a-c1"}},
		},
		"s2": {
			{ID: "feed-b-user", RunID: "run-2", Author: "user", Kind: "user-input", Body: "B 会话消息"},
			{ID: "feed-b-analyst", RunID: "run-2", Author: "analyst.a1", Role: "analyst", Kind: "spec", Body: "B analyst 全文", Refs: []string{"step-b-a1"}},
		},
	}
}

// m3SessionsTestEngine 构造实现权威 feed 的多会话 fake；嵌入 m3FakeEngine 记录全部 Submit 调用。
func m3SessionsTestEngine() *m3P1bFeedFake {
	return &m3P1bFeedFake{
		m3FakeEngine:  &m3FakeEngine{proj: m3SessionsTestProjection()},
		authoritative: true,
		feeds:         m3SessionsTestFeeds(),
	}
}

func m3BubbleIDs(v M3View) []string {
	ids := make([]string, len(v.Bubbles))
	for i, b := range v.Bubbles {
		ids[i] = b.Message.ID
	}
	return ids
}

// m3SessionsVanishFeedFake 在权威 feed fake 上允许在指定次数的 Projection 读取之后移除一个会话，
// 用来复现「SelectSession 校验通过后目标才被引擎移除」的竞态窗口。
type m3SessionsVanishFeedFake struct {
	*m3P1bFeedFake
	projectionCalls int
	dropAfter       int
	dropID          string
}

func (f *m3SessionsVanishFeedFake) Projection() Projection {
	f.projectionCalls++
	p := f.m3P1bFeedFake.Projection()
	if f.projectionCalls > f.dropAfter {
		kept := make([]SessionProjection, 0, len(p.Sessions))
		for _, s := range p.Sessions {
			if s.ID != f.dropID {
				kept = append(kept, s)
			}
		}
		p.Sessions = kept
	}
	return p
}

// TestM3ViewExposesSessions 验证 M3View.Sessions 按 M1 顺序与语义暴露全部会话（含草稿/冻结/关闭/run 状态），
// 不改 ActiveSessionID、ChatRunID 等既有视图字段，且返回的是不会被后续改写污染的副本。
func TestM3ViewExposesSessions(t *testing.T) {
	eng := &m3FakeEngine{proj: Projection{
		ActiveSessionID: "s-frozen",
		Sessions: []SessionProjection{
			{ID: "s-draft", Dir: `E:\repo`, DefaultRole: "analyst"},
			{
				ID: "s-frozen", Dir: `E:\repo`, Frozen: true, DefaultRole: "coder", Model: "m1", DriverID: "d1", FrozenSummary: "规则已冻结",
				Run: &RunProjection{RunID: "run-2", Status: "completed", Final: "final body"},
			},
		},
	}}
	c := NewM3Controller(eng)
	v := c.View()

	if len(v.Sessions) != 2 {
		t.Fatalf("M3View.Sessions 应暴露全部 2 个会话：got=%d %+v", len(v.Sessions), v.Sessions)
	}
	draft := v.Sessions[0]
	if draft.ID != "s-draft" || draft.Dir != `E:\repo` || draft.Frozen || draft.Closed || draft.Run.Present || draft.Run.Status != "" {
		t.Fatalf("草稿会话字段应沿用 M1 语义：%+v", draft)
	}
	frozen := v.Sessions[1]
	if frozen.ID != "s-frozen" || !frozen.Frozen || frozen.Closed || !frozen.Run.Present || frozen.Run.RunID != "run-2" || frozen.Run.Status != "completed" || frozen.Run.Final != "final body" {
		t.Fatalf("已冻结会话应含完整 run 摘要：%+v", frozen)
	}
	if !reflect.DeepEqual(v.Sessions, c.m1.View().Sessions) {
		t.Fatalf("M3View.Sessions 必须与当前 M1 视图的会话列表同序同语义：m3=%+v m1=%+v", v.Sessions, c.m1.View().Sessions)
	}
	if v.ActiveSessionID != "s-frozen" || v.ChatRunID != "run-2" || !v.Frozen || v.DefaultRole != "coder" {
		t.Fatalf("新增会话列表不得改变既有活动会话/chatRunID/规则字段：active=%q chat=%q frozen=%v role=%q", v.ActiveSessionID, v.ChatRunID, v.Frozen, v.DefaultRole)
	}

	// 修改调用方拿到的切片与元素，不得影响下一次 View 的会话投影。
	v.Sessions[0].ID = "mutated"
	v.Sessions[0].Frozen = true
	if again := c.View().Sessions[0]; again.ID != "s-draft" || again.Frozen {
		t.Fatalf("M3View.Sessions 应是独立副本：%+v", again)
	}

	t.Run("已关闭会话", func(t *testing.T) {
		eng := &m3FakeEngine{proj: Projection{
			ActiveSessionID: "s-closed",
			Sessions: []SessionProjection{{
				ID: "s-closed", Dir: `E:\repo`, Frozen: true, Closed: true, DefaultRole: "analyst",
				Run: &RunProjection{RunID: "run-3", Status: "interrupted"},
			}},
		}}
		c := NewM3Controller(eng)
		v := c.View()
		if len(v.Sessions) != 1 || v.Sessions[0].ID != "s-closed" || !v.Sessions[0].Closed || !v.Sessions[0].Frozen || v.Sessions[0].Run.Status != "interrupted" {
			t.Fatalf("已关闭会话及其 run 状态也应暴露给 M3：%+v", v.Sessions)
		}
		if v.ActiveSessionID != "s-closed" {
			t.Fatalf("ActiveSessionID 应保持投影值：%q", v.ActiveSessionID)
		}
	})
}

// TestM3SelectSessionSwitchesChatAndClosesOldDetail 验证纯本地切换：
// 切到 B 后活动会话/工作区/规则变为 B，旧详情关闭、旧气泡与旧 chatRunID 不残留、B 的 feed 显示；
// 切换不发 Engine.Submit，且 M1 的草稿输入与选择器草稿在往返切换后仍保留。
func TestM3SelectSessionSwitchesChatAndClosesOldDetail(t *testing.T) {
	eng := m3SessionsTestEngine()
	c := NewM3Controller(eng)
	if v := c.View(); v.ActiveSessionID != "s1" || v.ChatRunID != "run-1" {
		t.Fatalf("前置：初始活动会话应绑定 s1/run-1：active=%q chat=%q", v.ActiveSessionID, v.ChatRunID)
	}
	c.SetDraftInput("A 会话本地草稿")
	c.OpenMember("coder.c1")
	// 制造一个旧会话上的本地提示：真实切换后应随旧会话状态一起清除。
	c.OpenBubble("feed-a-user")
	before := c.View()
	if !before.DetailOpen || before.DetailView.RunID != "run-1" || before.DetailView.MemberID != "coder.c1" || before.DetailView.StepID != "step-a-c1" {
		t.Fatalf("前置：A 应打开 coder/step-a-c1 详情：open=%v detail=%+v", before.DetailOpen, before.DetailView)
	}
	if before.ChatRunID != "run-1" || !strings.Contains(before.Notice, "非成员") {
		t.Fatalf("前置：A 应有旧 chatRunID 与本地提示：chat=%q notice=%q", before.ChatRunID, before.Notice)
	}
	if got := m3BubbleIDs(before); !reflect.DeepEqual(got, []string{"feed-a-user", "feed-a-coder"}) {
		t.Fatalf("前置：A 应显示自己的 feed：%v", got)
	}
	cmdsBefore := len(eng.cmds)

	if err := c.SelectSession("s2"); err != nil {
		t.Fatalf("SelectSession(s2): %v", err)
	}
	if got := len(eng.cmds); got != cmdsBefore {
		t.Fatalf("SelectSession 是纯本地导航，不得调用 Engine.Submit：before=%d after=%d cmds=%+v", cmdsBefore, got, eng.cmds)
	}
	if got := c.m1.View().ActiveSessionID; got != "s2" {
		t.Fatalf("M1Controller 本地选择状态应指向目标：%q", got)
	}
	v := c.View()
	if v.ActiveSessionID != "s2" || v.Workspace != `E:\repo-b` || v.DefaultRole != "coder" {
		t.Fatalf("视图应切到 B 的会话/工作区/规则：active=%q workspace=%q role=%q", v.ActiveSessionID, v.Workspace, v.DefaultRole)
	}
	if v.DetailOpen || v.Detail.InDetail {
		t.Fatalf("切换后旧详情必须关闭：open=%v inDetail=%v", v.DetailOpen, v.Detail.InDetail)
	}
	if v.DetailView.MemberID != "" || v.DetailView.RunID != "" || v.Detail.Route.MemberID != "" || v.Detail.Route.RunID != "" {
		t.Fatalf("切换后旧详情路由/身份不得残留：view=%+v route=%+v", v.DetailView, v.Detail.Route)
	}
	if v.ChatRunID != "" {
		t.Fatalf("切换后旧 chatRunID 不得残留：%q", v.ChatRunID)
	}
	if got := m3BubbleIDs(v); !reflect.DeepEqual(got, []string{"feed-b-user", "feed-b-analyst"}) {
		t.Fatalf("切换后应只显示 B 的权威 feed：%v", got)
	}
	for _, b := range v.Bubbles {
		if strings.Contains(b.Message.ID, "feed-a-") || strings.Contains(b.Message.Body, "A 会话") || strings.Contains(b.Message.Body, "A coder") {
			t.Fatalf("切换后不得残留 A 的旧气泡：%+v", b.Message)
		}
	}
	if len(v.Members) != 1 || v.Members[0].MemberID != "analyst.a1" {
		t.Fatalf("切换后成员徽标应只来自 B 的 feed：%+v", v.Members)
	}
	if v.Notice != "" {
		t.Fatalf("成功切换应清除旧提示：%q", v.Notice)
	}
	if v.DraftInput != "" {
		t.Fatalf("B 不继承 A 的输入草稿：%q", v.DraftInput)
	}

	// 切回 A：旧详情仍关闭，A 的输入草稿仍在（M1Controller 的 drafts 未被 SelectSession 清理）。
	if err := c.SelectSession("s1"); err != nil {
		t.Fatalf("SelectSession(s1): %v", err)
	}
	back := c.View()
	if back.ActiveSessionID != "s1" || back.DetailOpen || back.ChatRunID != "" {
		t.Fatalf("切回 A 后应回到群聊且不恢复旧详情/旧 chatRunID：active=%q open=%v chat=%q", back.ActiveSessionID, back.DetailOpen, back.ChatRunID)
	}
	if back.DraftInput != "A 会话本地草稿" {
		t.Fatalf("往返切换后 A 的本地输入草稿应保留：%q", back.DraftInput)
	}
	if got := m3BubbleIDs(back); !reflect.DeepEqual(got, []string{"feed-a-user", "feed-a-coder"}) {
		t.Fatalf("切回 A 应重新显示 A 的 feed：%v", got)
	}

	// 未冻结草稿 C：角色/模型/驱动/输入的本地选择器草稿在往返切换后仍保留，且切换期间不新增 Submit。
	if err := c.SelectSession("s3"); err != nil {
		t.Fatalf("SelectSession(s3): %v", err)
	}
	c.SetDraftInput("C 草稿输入")
	if err := c.SetDefaultRole("coder"); err != nil {
		t.Fatalf("SetDefaultRole(coder): %v", err)
	}
	if err := c.SetDefaultModel("model-c"); err != nil {
		t.Fatalf("SetDefaultModel(model-c): %v", err)
	}
	if err := c.SetDefaultDriver("driver-c"); err != nil {
		t.Fatalf("SetDefaultDriver(driver-c): %v", err)
	}
	draft := c.View()
	if draft.ActiveSessionID != "s3" || draft.DraftInput != "C 草稿输入" || draft.DefaultRole != "coder" || !draft.CanEditSelectors || draft.Frozen {
		t.Fatalf("前置：草稿 C 的本地选择器状态应生效且可编辑：%+v", draft)
	}
	// 未冻结会话的 View.Model/DriverID 仍来自投影（既有 M1 语义）；本地选择器草稿看 M1 的 Draft。
	if m1d := c.m1.View().Draft; m1d.Role != "coder" || m1d.Model != "model-c" || m1d.DriverID != "driver-c" || m1d.Input != "C 草稿输入" {
		t.Fatalf("前置：草稿 C 的选择器草稿应保存在 M1 本地 drafts：%+v", m1d)
	}
	cmdsAfterEdit := len(eng.cmds)
	if err := c.SelectSession("s2"); err != nil {
		t.Fatalf("SelectSession(s2) 二次切换: %v", err)
	}
	if err := c.SelectSession("s3"); err != nil {
		t.Fatalf("SelectSession(s3) 二次切换: %v", err)
	}
	if got := len(eng.cmds); got != cmdsAfterEdit {
		t.Fatalf("往返切换不得调用 Engine.Submit：before=%d after=%d", cmdsAfterEdit, got)
	}
	again := c.View()
	if again.ActiveSessionID != "s3" || again.DraftInput != "C 草稿输入" || again.DefaultRole != "coder" || !again.CanEditSelectors {
		t.Fatalf("往返切换后草稿 C 的输入与选择器本地状态应保留：%+v", again)
	}
	if m1d := c.m1.View().Draft; m1d.Role != "coder" || m1d.Model != "model-c" || m1d.DriverID != "driver-c" || m1d.Input != "C 草稿输入" {
		t.Fatalf("往返切换后草稿 C 的选择器草稿应保留在 M1 本地 drafts：%+v", m1d)
	}
	if again.DetailOpen || again.ChatRunID != "" || len(again.Bubbles) != 0 {
		t.Fatalf("草稿 C 不应继承其它会话的详情/chatRunID/气泡：open=%v chat=%q bubbles=%d", again.DetailOpen, again.ChatRunID, len(again.Bubbles))
	}
}

// TestM3SelectSessionUnknownKeepsCurrent 验证未知或已失效的会话 ID 返回错误并提示，但不改变当前活动会话，
// 也不清空已打开的详情/聊天/草稿，且不调用 Engine.Submit。
func TestM3SelectSessionUnknownKeepsCurrent(t *testing.T) {
	eng := m3SessionsTestEngine()
	c := NewM3Controller(eng)
	c.SetDraftInput("保留的 A 草稿")
	c.OpenMember("coder.c1")
	before := c.View()
	if !before.DetailOpen || before.ActiveSessionID != "s1" || len(before.Bubbles) != 2 || before.ChatRunID != "run-1" {
		t.Fatalf("前置：应在 A 打开详情并显示 feed：%+v", before)
	}

	err := c.SelectSession("s-missing")
	if err == nil || !strings.Contains(err.Error(), "未找到会话") || !strings.Contains(err.Error(), "s-missing") {
		t.Fatalf("未知会话应返回带 ID 的「未找到会话」错误：%v", err)
	}
	after := c.View()
	if after.ActiveSessionID != "s1" || c.m1.View().ActiveSessionID != "s1" {
		t.Fatalf("未知会话不得改变当前活动会话：view=%q m1=%q", after.ActiveSessionID, c.m1.View().ActiveSessionID)
	}
	if !after.DetailOpen || after.DetailView.RunID != "run-1" || after.DetailView.MemberID != "coder.c1" || after.DetailView.StepID != "step-a-c1" {
		t.Fatalf("未知会话不得关闭/改动当前详情：open=%v detail=%+v", after.DetailOpen, after.DetailView)
	}
	if got := m3BubbleIDs(after); !reflect.DeepEqual(got, m3BubbleIDs(before)) {
		t.Fatalf("未知会话不得改动当前聊天：got=%v want=%v", got, m3BubbleIDs(before))
	}
	if after.ChatRunID != before.ChatRunID || after.DraftInput != "保留的 A 草稿" {
		t.Fatalf("未知会话不得改动 chatRunID 或草稿：chat=%q draft=%q", after.ChatRunID, after.DraftInput)
	}
	if !strings.Contains(after.Notice, "未找到会话") || !strings.Contains(after.Notice, "s-missing") {
		t.Fatalf("未知会话必须在 Notice 中提示：%q", after.Notice)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("未知会话不得调用 Engine.Submit：%+v", eng.cmds)
	}

	// 曾存在但已从投影中消失的会话同样是失效 ID：拒绝并保留当前状态。
	eng.proj.Sessions = eng.proj.Sessions[:1]
	err = c.SelectSession("s2")
	if err == nil || !strings.Contains(err.Error(), "未找到会话") || !strings.Contains(err.Error(), "s2") {
		t.Fatalf("已失效会话应返回「未找到会话」错误：%v", err)
	}
	stale := c.View()
	if stale.ActiveSessionID != "s1" || !stale.DetailOpen || stale.DetailView.RunID != "run-1" || stale.DetailView.MemberID != "coder.c1" {
		t.Fatalf("已失效会话不得改变当前活动会话/详情：active=%q open=%v detail=%+v", stale.ActiveSessionID, stale.DetailOpen, stale.DetailView)
	}
	if got := m3BubbleIDs(stale); !reflect.DeepEqual(got, m3BubbleIDs(before)) {
		t.Fatalf("已失效会话不得改动当前聊天：got=%v want=%v", got, m3BubbleIDs(before))
	}
	if stale.ChatRunID != before.ChatRunID || stale.DraftInput != "保留的 A 草稿" {
		t.Fatalf("已失效会话不得改动 chatRunID 或草稿：chat=%q draft=%q", stale.ChatRunID, stale.DraftInput)
	}
	if !strings.Contains(stale.Notice, `"s2"`) {
		t.Fatalf("已失效会话必须在 Notice 中提示：%q", stale.Notice)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("已失效会话不得调用 Engine.Submit：%+v", eng.cmds)
	}
}

// TestM3SelectSessionClearsOldM1LocalNotice 验证审核 I-1：旧会话在 M1 层产生的本地错误提示（引擎 Submit
// 失败、冻结规则修改被拒）不会残留到切换后的新会话，也不会在切回旧会话时复活；切换只清本地提示，
// 不触碰 Engine Projection.Notice，且草稿输入与选择器草稿仍保留。
func TestM3SelectSessionClearsOldM1LocalNotice(t *testing.T) {
	t.Run("引擎提交失败后的旧本地提示", func(t *testing.T) {
		const engineNotice = "Engine 投影提示（切换前后都应保留）"
		eng := &m3P1bFeedFake{
			m3FakeEngine: &m3FakeEngine{proj: Projection{
				ActiveSessionID: "s1",
				Notice:          engineNotice,
				Sessions: []SessionProjection{
					{ID: "s1", Dir: `E:\repo-a`, DefaultRole: "analyst", Model: "m1", DriverID: "d1"},
					{
						ID: "s2", Dir: `E:\repo-b`, Frozen: true, DefaultRole: "coder",
						Run: &RunProjection{RunID: "run-2", Status: "completed", Final: "B final"},
					},
				},
			}},
			authoritative: true,
			feeds: map[string][]Message{"s2": {
				{ID: "feed-b-user", RunID: "run-2", Author: "user", Kind: "user-input", Body: "B 会话消息"},
				{ID: "feed-b-coder", RunID: "run-2", Author: "coder.c1", Role: "coder", Kind: "coder-result", Summary: "B coder 摘要", Body: "B coder 正文", Refs: []string{"step-b-c1"}},
			}},
		}
		c := NewM3Controller(eng)
		c.SetDraftInput("A 本地草稿")
		if err := c.SetDefaultRole("coder"); err != nil {
			t.Fatalf("前置：草稿 A 的 SetDefaultRole 应成功：%v", err)
		}
		if err := c.SetDefaultModel("model-a"); err != nil {
			t.Fatalf("前置：草稿 A 的 SetDefaultModel 应成功：%v", err)
		}
		if err := c.SetDefaultDriver("driver-a"); err != nil {
			t.Fatalf("前置：草稿 A 的 SetDefaultDriver 应成功：%v", err)
		}

		// 引擎 Submit 失败：M1 SendCommand 写 localNotice，M3 SubmitInput 也记录自己的提示。
		sentinel := errors.New("驱动不可用：提交失败")
		eng.fail = sentinel
		if err := c.SubmitInput("这次不会成功"); err == nil || !errors.Is(err, sentinel) {
			t.Fatalf("前置：SubmitInput 应返回引擎错误：%v", err)
		}
		before := c.View()
		if !strings.Contains(before.Notice, sentinel.Error()) {
			t.Fatalf("前置：旧会话 View.Notice 应显示 M1 本地错误：%q", before.Notice)
		}
		if got := c.m1.View().Notice; got != sentinel.Error() {
			t.Fatalf("前置：M1 View.Notice 应来自 localNotice（I-1 触发条件）：%q", got)
		}
		if before.ActiveSessionID != "s1" || before.DraftInput != "A 本地草稿" || before.DefaultRole != "coder" {
			t.Fatalf("前置：旧会话草稿输入/选择器草稿应保留：active=%q draft=%q role=%q", before.ActiveSessionID, before.DraftInput, before.DefaultRole)
		}
		if m1d := c.m1.View().Draft; m1d.Role != "coder" || m1d.Model != "model-a" || m1d.DriverID != "driver-a" || m1d.Input != "A 本地草稿" {
			t.Fatalf("前置：选择器草稿应保存在 M1 本地 drafts：%+v", m1d)
		}
		cmdsBefore := len(eng.cmds)

		if err := c.SelectSession("s2"); err != nil {
			t.Fatalf("SelectSession(s2): %v", err)
		}
		if got := len(eng.cmds); got != cmdsBefore {
			t.Fatalf("SelectSession 不得调用 Engine.Submit：before=%d after=%d", cmdsBefore, got)
		}
		after := c.View()
		if after.ActiveSessionID != "s2" || after.DetailOpen {
			t.Fatalf("切换后应进入 B 的群聊：active=%q open=%v", after.ActiveSessionID, after.DetailOpen)
		}
		if strings.Contains(after.Notice, sentinel.Error()) {
			t.Fatalf("切换后旧会话的 M1 本地错误不得残留：%q", after.Notice)
		}
		if after.Notice != engineNotice {
			t.Fatalf("切换后应只回落到 Engine Projection.Notice：got=%q want=%q", after.Notice, engineNotice)
		}
		if got := c.m1.View().Notice; got != engineNotice {
			t.Fatalf("M1 本地提示应已清除，M1 View 应显示 Engine 投影提示：%q", got)
		}
		if eng.proj.Notice != engineNotice {
			t.Fatalf("SelectSession 不得修改 Engine Projection.Notice：%q", eng.proj.Notice)
		}
		if got := m3BubbleIDs(after); !reflect.DeepEqual(got, []string{"feed-b-user", "feed-b-coder"}) {
			t.Fatalf("切换后应只显示 B 的 feed：%v", got)
		}
		if after.DraftInput != "" {
			t.Fatalf("B 不继承 A 的输入草稿：%q", after.DraftInput)
		}

		// 切回 A：旧本地错误不得复活；草稿输入与选择器草稿仍在。
		if err := c.SelectSession("s1"); err != nil {
			t.Fatalf("SelectSession(s1): %v", err)
		}
		back := c.View()
		if back.ActiveSessionID != "s1" || back.Notice != engineNotice {
			t.Fatalf("切回 A 后旧本地错误不得复活，只应显示 Engine 投影提示：active=%q notice=%q", back.ActiveSessionID, back.Notice)
		}
		if back.DraftInput != "A 本地草稿" || back.DefaultRole != "coder" || !back.CanEditSelectors {
			t.Fatalf("切回 A 后输入草稿与选择器本地状态应保留：draft=%q role=%q canEdit=%v", back.DraftInput, back.DefaultRole, back.CanEditSelectors)
		}
		if m1d := c.m1.View().Draft; m1d.Role != "coder" || m1d.Model != "model-a" || m1d.DriverID != "driver-a" || m1d.Input != "A 本地草稿" {
			t.Fatalf("切回 A 后 M1 本地 drafts 应完整保留：%+v", m1d)
		}
		if got := m3BubbleIDs(back); len(got) != 0 {
			// A 在该 fake 中没有 feed 消息，切回后气泡应为空，更不能残留 B 的 feed。
			t.Fatalf("切回 A 后不得残留 B 的 feed 气泡：%v", got)
		}
	})

	t.Run("冻结会话规则修改被拒的旧本地提示", func(t *testing.T) {
		eng := m3SessionsTestEngine()
		c := NewM3Controller(eng)
		c.SetDraftInput("冻结 A 的草稿")
		if err := c.SetDefaultRole("coder"); !errors.Is(err, ErrFrozenSession) {
			t.Fatalf("前置：冻结会话 SetDefaultRole 应返回 ErrFrozenSession：%v", err)
		}
		before := c.View()
		if before.ActiveSessionID != "s1" || before.Notice != ErrFrozenSession.Error() {
			t.Fatalf("前置：M1 本地提示应显示冻结被拒原因：active=%q notice=%q", before.ActiveSessionID, before.Notice)
		}
		if got := c.m1.View().Notice; got != ErrFrozenSession.Error() {
			t.Fatalf("前置：M1 View.Notice 应来自 localNotice（I-1 触发条件）：%q", got)
		}

		if err := c.SelectSession("s2"); err != nil {
			t.Fatalf("SelectSession(s2): %v", err)
		}
		after := c.View()
		if after.ActiveSessionID != "s2" || after.Notice != "" {
			t.Fatalf("切换后旧冻结错误不得残留：active=%q notice=%q", after.ActiveSessionID, after.Notice)
		}
		if got := m3BubbleIDs(after); !reflect.DeepEqual(got, []string{"feed-b-user", "feed-b-analyst"}) {
			t.Fatalf("切换后应只显示 B 的 feed：%v", got)
		}

		// 切回 A：旧错误不复活，输入草稿保留。
		if err := c.SelectSession("s1"); err != nil {
			t.Fatalf("SelectSession(s1): %v", err)
		}
		back := c.View()
		if back.ActiveSessionID != "s1" || back.Notice != "" || back.DraftInput != "冻结 A 的草稿" {
			t.Fatalf("切回 A 后旧本地错误不得复活且草稿应保留：active=%q notice=%q draft=%q", back.ActiveSessionID, back.Notice, back.DraftInput)
		}
		if got := m3BubbleIDs(back); !reflect.DeepEqual(got, []string{"feed-a-user", "feed-a-coder"}) {
			t.Fatalf("切回 A 应重新显示 A 的 feed：%v", got)
		}
	})
}

// TestM3SelectSessionStaleTargetAfterValidationIsRejected 验证审核 M-1：校验通过后目标被引擎移除
// （M1 实际仍停在原活动会话，after != sessionID）应按失效 ID 返回错误并写 Notice，不清空当前详情/聊天/草稿。
func TestM3SelectSessionStaleTargetAfterValidationIsRejected(t *testing.T) {
	base := m3SessionsTestEngine()
	eng := &m3SessionsVanishFeedFake{m3P1bFeedFake: base}
	c := NewM3Controller(eng)
	c.SetDraftInput("A 草稿")
	c.OpenMember("coder.c1")
	before := c.View()
	if before.ActiveSessionID != "s1" || !before.DetailOpen || before.DetailView.RunID != "run-1" || before.DetailView.MemberID != "coder.c1" || before.ChatRunID != "run-1" {
		t.Fatalf("前置：A 应已打开 coder 详情并绑定 chatRunID：active=%q open=%v detail=%+v chat=%q", before.ActiveSessionID, before.DetailOpen, before.DetailView, before.ChatRunID)
	}

	// 让 SelectSession 的首次校验读到 s2，随后 M1/View 的投影读取中 s2 已被移除。
	eng.projectionCalls = 0
	eng.dropAfter = 1
	eng.dropID = "s2"
	cmdsBefore := len(eng.cmds)
	err := c.SelectSession("s2")
	if err == nil || !strings.Contains(err.Error(), "未找到会话") || !strings.Contains(err.Error(), "s2") {
		t.Fatalf("校验后目标消失应返回「未找到会话 s2」错误，而不是 nil：%v", err)
	}
	if len(eng.cmds) != cmdsBefore {
		t.Fatalf("失效目标不得调用 Engine.Submit：before=%d after=%d", cmdsBefore, len(eng.cmds))
	}
	after := c.View()
	if after.ActiveSessionID != "s1" || c.m1.View().ActiveSessionID != "s1" {
		t.Fatalf("失效目标不得改变当前活动会话：view=%q m1=%q", after.ActiveSessionID, c.m1.View().ActiveSessionID)
	}
	if !after.DetailOpen || after.DetailView.RunID != "run-1" || after.DetailView.MemberID != "coder.c1" || after.DetailView.StepID != "step-a-c1" {
		t.Fatalf("失效目标不得关闭/改动当前详情：open=%v detail=%+v", after.DetailOpen, after.DetailView)
	}
	if got := m3BubbleIDs(after); !reflect.DeepEqual(got, m3BubbleIDs(before)) {
		t.Fatalf("失效目标不得改动当前聊天：got=%v want=%v", got, m3BubbleIDs(before))
	}
	if after.ChatRunID != before.ChatRunID || after.DraftInput != "A 草稿" {
		t.Fatalf("失效目标不得改动 chatRunID/草稿：chat=%q draft=%q", after.ChatRunID, after.DraftInput)
	}
	if !strings.Contains(after.Notice, "未找到会话") || !strings.Contains(after.Notice, `"s2"`) {
		t.Fatalf("失效目标必须在 Notice 中提示：%q", after.Notice)
	}
}

// TestM3SelectSessionLegacyDropsOldLocalMessages 验证未实现权威 feed 的 legacy 引擎同样在切换后清空
// 旧会话的本地 c.messages 气泡，只显示目标会话自己的来源，且不把旧 chatRunID 带过去。
func TestM3SelectSessionLegacyDropsOldLocalMessages(t *testing.T) {
	eng := &m3FakeEngine{proj: Projection{
		ActiveSessionID: "s1",
		Sessions: []SessionProjection{
			{ID: "s1", Dir: `E:\repo-a`, DefaultRole: "analyst"},
			{
				ID: "s2", Dir: `E:\repo-b`, Frozen: true, DefaultRole: "coder",
				Run: &RunProjection{RunID: "run-2", Status: "completed", Final: "B FINAL"},
			},
		},
	}}
	c := NewM3Controller(eng)
	c.SetMessages([]Message{
		{ID: "old-a-user", RunID: "run-1", Author: "user", Kind: "user-input", Body: "A 的旧本地消息"},
		{ID: "old-a-coder", RunID: "run-1", Author: "coder.c1", Role: "coder", Kind: "coder-result", Summary: "A 旧结果", Body: "A 旧结果", Refs: []string{"step-a"}},
	})
	before := c.View()
	if got := m3BubbleIDs(before); !reflect.DeepEqual(got, []string{"old-a-user", "old-a-coder"}) || before.ChatRunID != "run-1" {
		t.Fatalf("前置：legacy 引擎应显示 A 的本地消息并绑定 chatRunID：ids=%v chat=%q", got, before.ChatRunID)
	}
	if err := c.SelectSession("s2"); err != nil {
		t.Fatalf("SelectSession(s2): %v", err)
	}
	v := c.View()
	if v.ActiveSessionID != "s2" || v.ChatRunID != "" {
		t.Fatalf("legacy 切换后活动会话应为 B 且旧 chatRunID 不残留：active=%q chat=%q", v.ActiveSessionID, v.ChatRunID)
	}
	if got := m3BubbleIDs(v); !reflect.DeepEqual(got, []string{"engine-run-run-2"}) {
		t.Fatalf("legacy 切换后不得残留 A 的本地消息，只应显示 B 的引擎输出：%v", got)
	}
	if len(v.Bubbles) != 1 || !strings.Contains(v.Bubbles[0].Message.Body, "B FINAL") || strings.Contains(v.Bubbles[0].Message.Body, "A 的旧本地消息") {
		t.Fatalf("legacy 切换后气泡内容应只来自 B：%+v", v.Bubbles)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("legacy 切换不得调用 Engine.Submit：%+v", eng.cmds)
	}

	// 在 B 上新增本地消息只属于 B；切回 A 时同样不应带回 B 的消息。
	c.SetMessages([]Message{{ID: "new-b-user", RunID: "run-3", Author: "user", Kind: "user-input", Body: "B 的新本地消息"}})
	if err := c.SelectSession("s1"); err != nil {
		t.Fatalf("SelectSession(s1): %v", err)
	}
	back := c.View()
	if back.ActiveSessionID != "s1" || back.ChatRunID != "" || len(back.Bubbles) != 0 {
		t.Fatalf("切回无 run 的 A 后不得带回 B 的详情/chatRunID/本地气泡：active=%q chat=%q bubbles=%+v", back.ActiveSessionID, back.ChatRunID, back.Bubbles)
	}
}

// TestM3SelectSessionSameActiveKeepsState 验证选择已是当前活动会话的 ID 时返回 nil 且完全不重置：
// 已打开的详情、聊天、chatRunID 与草稿原样保留（不因重复点击当前会话丢状态）。
func TestM3SelectSessionSameActiveKeepsState(t *testing.T) {
	eng := m3SessionsTestEngine()
	c := NewM3Controller(eng)
	c.SetDraftInput("当前会话草稿")
	c.OpenMember("coder.c1")
	before := c.View()
	if !before.DetailOpen || before.ChatRunID != "run-1" {
		t.Fatalf("前置：应已打开 A 详情：open=%v chat=%q", before.DetailOpen, before.ChatRunID)
	}
	if err := c.SelectSession("s1"); err != nil {
		t.Fatalf("选择当前活动会话应返回 nil：%v", err)
	}
	after := c.View()
	if after.ActiveSessionID != "s1" || !after.DetailOpen || after.DetailView.RunID != "run-1" || after.DetailView.MemberID != "coder.c1" {
		t.Fatalf("重复选择当前会话不应关闭详情或改动路由：%+v", after.DetailView)
	}
	if after.ChatRunID != before.ChatRunID || after.DraftInput != "当前会话草稿" {
		t.Fatalf("重复选择当前会话不应清空 chatRunID/草稿：chat=%q draft=%q", after.ChatRunID, after.DraftInput)
	}
	if got := m3BubbleIDs(after); !reflect.DeepEqual(got, m3BubbleIDs(before)) {
		t.Fatalf("重复选择当前会话不应改动聊天：got=%v want=%v", got, m3BubbleIDs(before))
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("重复选择当前会话不得调用 Engine.Submit：%+v", eng.cmds)
	}
}

// TestM3SelectSessionActionsWiring 验证 M3Actions.SelectSession 经 defaultM3Actions 默认接线到控制器，
// 显式注入的回调不被覆盖，nil 控制器保持原样（未接线）而不 panic。
func TestM3SelectSessionActionsWiring(t *testing.T) {
	eng := m3SessionsTestEngine()
	c := NewM3Controller(eng)
	actions := defaultM3Actions(c, M3Actions{})
	if actions.SelectSession == nil {
		t.Fatal("defaultM3Actions 必须接线 SelectSession，否则会话条点击无动作")
	}
	actions.SelectSession("s2")
	if got := c.View().ActiveSessionID; got != "s2" {
		t.Fatalf("默认 SelectSession 动作应委托 M3Controller.SelectSession：%q", got)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("默认 SelectSession 动作不得调用 Engine.Submit：%+v", eng.cmds)
	}

	customCalled := ""
	custom := defaultM3Actions(c, M3Actions{SelectSession: func(id string) { customCalled = id }})
	custom.SelectSession("s3")
	if customCalled != "s3" {
		t.Fatalf("显式注入的 SelectSession 不得被默认接线覆盖：%q", customCalled)
	}
	if got := c.View().ActiveSessionID; got != "s2" {
		t.Fatalf("自定义回调不应再触发控制器切换：%q", got)
	}

	if nilActions := defaultM3Actions(nil, M3Actions{}); nilActions.SelectSession != nil {
		t.Fatal("nil 控制器时 defaultM3Actions 应保持 in 原样，不接线 SelectSession")
	}
}

// TestM3SessionLabel 验证会话条纯文本标签：ID + 生命周期状态（草稿/已冻结/已关闭，关闭优先于冻结）
// 与可选 run 状态；active 由按钮主色表达，不写入标签。
func TestM3SessionLabel(t *testing.T) {
	cases := []struct {
		name string
		sess SessionView
		want string
	}{
		{name: "草稿", sess: SessionView{ID: "ws-draft"}, want: "ws-draft·草稿"},
		{name: "已冻结空闲", sess: SessionView{ID: "ws-frozen", Frozen: true}, want: "ws-frozen·已冻结"},
		{name: "已关闭优先于冻结", sess: SessionView{ID: "ws-closed", Frozen: true, Closed: true}, want: "ws-closed·已关闭"},
		{name: "冻结并运行中", sess: SessionView{ID: "ws-run", Frozen: true, Run: RunView{Present: true, Status: "running"}}, want: "ws-run·已冻结·running"},
		{name: "关闭并带 run 状态", sess: SessionView{ID: "ws-closed-run", Closed: true, Run: RunView{Present: true, Status: "interrupted"}}, want: "ws-closed-run·已关闭·interrupted"},
		{name: "草稿带取消中状态", sess: SessionView{ID: "ws-draft-run", Run: RunView{Present: true, Status: "cancelling"}}, want: "ws-draft-run·草稿·cancelling"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := m3SessionLabel(tc.sess); got != tc.want {
				t.Fatalf("m3SessionLabel(%+v)=%q want %q", tc.sess, got, tc.want)
			}
		})
	}
}
