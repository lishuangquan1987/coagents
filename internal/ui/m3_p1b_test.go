package ui

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// m3P1bFeedFake 在 m3FakeEngine 上同时实现新的权威 feed 提供者与 legacy 历史提供者，
// 用同一替身区分 authoritative=true（只信 feed）、authoritative=false（回退 legacy）与读取错误。
type m3P1bFeedFake struct {
	*m3FakeEngine
	mu            sync.Mutex
	feeds         map[string][]Message
	history       map[string][]Message
	authoritative bool
	feedErr       error
	calls         []string
}

func (f *m3P1bFeedFake) M3SessionFeed(sessionID string) ([]Message, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, sessionID)
	if f.feedErr != nil {
		return nil, f.authoritative, f.feedErr
	}
	src := f.feeds[sessionID]
	out := make([]Message, len(src))
	for i, m := range src {
		out[i] = m
		out[i].Refs = append([]string(nil), m.Refs...)
	}
	return out, f.authoritative, nil
}

func (f *m3P1bFeedFake) M3FeedMessages(sessionID string) []Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	src := f.history[sessionID]
	out := make([]Message, len(src))
	for i, m := range src {
		out[i] = m
		out[i].Refs = append([]string(nil), m.Refs...)
	}
	return out
}

func (f *m3P1bFeedFake) setFeed(sessionID string, msgs []Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.feeds[sessionID] = append([]Message(nil), msgs...)
}

// m3P1bLegacyHistoryFake 只实现 P1a 的 M3FeedMessages 历史接口（不实现任何新接口），
// 用于锁定 legacy 引擎行为未被新接口改变。
type m3P1bLegacyHistoryFake struct {
	*m3FakeEngine
	history []Message
}

func (f *m3P1bLegacyHistoryFake) M3FeedMessages(sessionID string) []Message {
	if sessionID != "s1" {
		return nil
	}
	out := make([]Message, len(f.history))
	for i, m := range f.history {
		out[i] = m
		out[i].Refs = append([]string(nil), m.Refs...)
	}
	return out
}

type m3P1bStepCall struct {
	runID, memberID, stepID, filter string
	page, pageSize                  int
}

type m3P1bStepResult func(runID, memberID, stepID, filter string, page, pageSize int) (DetailLiveState, DetailClaims, []DetailItemView, int, bool)

// m3P1bStepDetailFake 实现 M3StepDetailProvider（不实现 prompt 源与 step 动作能力），
// 每次查询记录完整参数并按 result 返回后端「已过滤/已分页」的结果。
type m3P1bStepDetailFake struct {
	*m3FakeEngine
	mu     sync.Mutex
	calls  []m3P1bStepCall
	result m3P1bStepResult
}

func (f *m3P1bStepDetailFake) M3StepDetail(runID, memberID, stepID, filter string, page, pageSize int) (DetailLiveState, DetailClaims, []DetailItemView, int, bool) {
	f.mu.Lock()
	f.calls = append(f.calls, m3P1bStepCall{runID: runID, memberID: memberID, stepID: stepID, filter: filter, page: page, pageSize: pageSize})
	result := f.result
	f.mu.Unlock()
	if result == nil {
		return DetailLiveState{}, DetailClaims{}, []DetailItemView{}, 0, false
	}
	return result(runID, memberID, stepID, filter, page, pageSize)
}

func (f *m3P1bStepDetailFake) setResult(result m3P1bStepResult) {
	f.mu.Lock()
	f.result = result
	f.mu.Unlock()
}

func (f *m3P1bStepDetailFake) stepCalls() []m3P1bStepCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]m3P1bStepCall(nil), f.calls...)
}

type m3P1bPromptCall struct{ runID, stepID string }

// m3P1bStepPromptFake 在 step 详情 fake 上只额外实现 M3StepPromptSource（不实现 M3RunPrompt），
// prompts 的键是 runID+"\x00"+stepID。
type m3P1bStepPromptFake struct {
	*m3P1bStepDetailFake
	mu          sync.Mutex
	prompts     map[string]string
	promptCalls []m3P1bPromptCall
}

func (f *m3P1bStepPromptFake) M3StepPrompt(runID, stepID string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.promptCalls = append(f.promptCalls, m3P1bPromptCall{runID: runID, stepID: stepID})
	prompt, ok := f.prompts[runID+"\x00"+stepID]
	return prompt, ok
}

func (f *m3P1bStepPromptFake) promptCallsCopy() []m3P1bPromptCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]m3P1bPromptCall(nil), f.promptCalls...)
}

// m3P1bBothPromptFake 同时实现 M3StepPromptSource 与 M3PromptSource，用于验证 step 读取失败时
// 才回退 run 级 prompt。
type m3P1bBothPromptFake struct {
	*m3P1bStepPromptFake
	runPrompt    string
	runPromptOK  bool
	runPromptHit int
}

func (f *m3P1bBothPromptFake) M3RunPrompt(runID string) (string, bool) {
	f.runPromptHit++
	return f.runPrompt, f.runPromptOK && runID == "run-1"
}

func m3P1bProjection(final string) Projection {
	return Projection{
		ActiveSessionID: "s1",
		Sessions: []SessionProjection{{
			ID: "s1", Dir: `E:\repo`, DefaultRole: "analyst",
			Run: &RunProjection{RunID: "run-1", Status: "completed", Final: final},
		}},
	}
}

func m3P1bFeedMessages() []Message {
	t1 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)
	t4 := t3.Add(time.Minute)
	leadBody := "spec 第一行\n第二行\n第三行\n第四行完整正文尾段 LEAD-FULL-TAIL"
	return []Message{
		{ID: "feed-user-1", RunID: "run-1", Author: "user", Kind: "user-input", Body: "请实现群聊", At: t1},
		{ID: "feed-lead-1", RunID: "run-1", Author: "analyst.a1", Role: "analyst", Kind: "spec", Summary: "spec 摘要", Body: leadBody, CollapseByDefault: true, Refs: []string{"step-a1"}, At: t2},
		{ID: "feed-coder-1", RunID: "run-1", Author: "coder.c1", Role: "coder", Kind: "coder-result", Summary: "WP-1 完成 · commit abc", Body: "coder 完整正文不应默认展开", Refs: []string{"step-c1", "detail:run-1"}, At: t3},
		{ID: "feed-sys-1", RunID: "run-1", Author: "system", Kind: "system", Summary: "系统摘要", Body: "系统说明", At: t4},
	}
}

// TestM3P1bAuthoritativeFeedOnlyUsesProvider 验证 authoritative=true 时气泡与成员徽标只来自 provider：
// 不展示 c.messages 本地回显、不展示 legacy 历史、不合成 engineRunMessages 的 Final 气泡；
// 同时 coder 摘要/analyst 全文规则仍生效，顺序/ID/Refs/At 原样保留，点击解析使用 feed 消息的 refs。
func TestM3P1bAuthoritativeFeedOnlyUsesProvider(t *testing.T) {
	msgs := m3P1bFeedMessages()
	eng := &m3P1bFeedFake{
		m3FakeEngine:  &m3FakeEngine{proj: m3P1bProjection("ENGINE FINAL 不得合成")},
		authoritative: true,
		feeds:         map[string][]Message{"s1": msgs},
		history:       map[string][]Message{"s1": {{ID: "legacy-history", RunID: "run-1", Author: "analyst.a1", Role: "analyst", Body: "legacy 历史不应展示"}}},
	}
	c := NewM3Controller(eng)
	c.SetMessages([]Message{
		{ID: "local-user-1", RunID: "run-1", Author: "user", Kind: "user-input", Body: "本地回显不应展示"},
		{ID: "local-coder-1", RunID: "run-1", Author: "coder.c1", Role: "coder", Kind: "coder-result", Summary: "本地 coder", Body: "本地 coder 正文", Refs: []string{"step-local"}},
	})

	v := c.View()
	if len(v.Bubbles) != len(msgs) {
		t.Fatalf("权威 feed 气泡数必须严格等于 provider 消息数：got=%d want=%d", len(v.Bubbles), len(msgs))
	}
	for i, want := range msgs {
		b := v.Bubbles[i]
		m := b.Message
		if m.ID != want.ID || m.RunID != want.RunID || m.Author != want.Author || m.Kind != want.Kind ||
			m.Role != want.Role || m.Summary != want.Summary || m.Body != want.Body ||
			m.CollapseByDefault != want.CollapseByDefault || !m.At.Equal(want.At) || !reflect.DeepEqual(m.Refs, want.Refs) || !reflect.DeepEqual(b.Refs, want.Refs) {
			t.Fatalf("第 %d 个气泡应逐字段保留 provider 消息（顺序/ID/Refs/At）：got=%+v want=%+v", i, m, want)
		}
		if strings.Contains(m.Body, "ENGINE FINAL") || strings.HasPrefix(m.ID, "local-") || m.ID == "legacy-history" || m.ID == "engine-run-run-1" {
			t.Fatalf("权威 feed 不应混入本地回显、legacy 历史或合成 Final：%+v", m)
		}
	}

	// 渲染规则仍按角色生效：user 显示我/正文，analyst 保留全文（可折叠），coder 只显示摘要行。
	if v.Bubbles[0].AuthorName != "我" || v.Bubbles[0].BodyText != "请实现群聊" {
		t.Fatalf("user 气泡展示错误：%+v", v.Bubbles[0])
	}
	lead := v.Bubbles[1]
	if lead.Message.Body != msgs[1].Body || !strings.Contains(lead.Message.Body, "LEAD-FULL-TAIL") {
		t.Fatalf("analyst 气泡 Message.Body 必须保留完整全文：%+v", lead.Message)
	}
	if !lead.Collapsed || !lead.CanToggle || strings.Contains(lead.BodyText, "LEAD-FULL-TAIL") {
		t.Fatalf("长 analyst 气泡默认折叠只显示预览：%+v", lead)
	}
	c.ToggleFold("feed-lead-1")
	if got := c.View().Bubbles[1]; got.Collapsed || got.BodyText != msgs[1].Body {
		t.Fatalf("展开后 analyst 气泡必须显示完整全文：collapsed=%v body=%q", got.Collapsed, got.BodyText)
	}
	coder := v.Bubbles[2]
	if coder.Summary != "WP-1 完成 · commit abc" || coder.BodyText != coder.Summary {
		t.Fatalf("coder 气泡只应展示摘要行，不展开长正文：%+v", coder)
	}
	if v.Bubbles[3].AuthorName != "系统" {
		t.Fatalf("system 气泡应标为系统来源：%+v", v.Bubbles[3])
	}

	// 成员徽标只由 provider 消息生成（不含 system/user）：analyst 在前，coder 其次。
	if len(v.Members) != 2 || v.Members[0].MemberID != "analyst.a1" || v.Members[1].MemberID != "coder.c1" {
		t.Fatalf("成员徽标必须只来自权威 feed 成员：%+v", v.Members)
	}

	// OpenMessageDetail：用 feed 消息 refs 的第一个非标记引用作为 stepID，并绑定消息所属 run/member。
	c.OpenMessageDetail("feed-coder-1", DetailLiveState{}, DetailClaims{})
	vd := c.View()
	if !vd.DetailOpen || vd.DetailView.RunID != "run-1" || vd.DetailView.MemberID != "coder.c1" || vd.DetailView.StepID != "step-c1" {
		t.Fatalf("OpenMessageDetail 应使用权威 feed 消息的 refs 打开对应成员/step 详情：%+v", vd.DetailView)
	}

	// OpenBubble：同样按 feed 消息 refs 打开成员详情。
	c.CloseDetail()
	c.OpenBubble("feed-coder-1")
	vb := c.View()
	if !vb.DetailOpen || vb.Detail.Route.RunID != "run-1" || vb.Detail.Route.MemberID != "coder.c1" || vb.Detail.Route.StepID != "step-c1" {
		t.Fatalf("OpenBubble 应解析权威 feed 气泡的 author/run/refs：%+v", vb.Detail.Route)
	}

	// OpenMember（头像点击）：从权威 feed 中找该成员最新带 run 的消息并取 refs。
	c.CloseDetail()
	c.OpenMember("coder.c1")
	vm := c.View()
	if !vm.DetailOpen || vm.DetailView.RunID != "run-1" || vm.DetailView.MemberID != "coder.c1" || vm.DetailView.StepID != "step-c1" {
		t.Fatalf("OpenMember 应使用权威 feed 消息的 refs：%+v", vm.DetailView)
	}
	if vm.ChatRunID != "run-1" {
		t.Fatalf("打开详情应保持 feed 消息的 run 路由：chatRunID=%q", vm.ChatRunID)
	}

	// 确认权威 feed 期间 provider 确实被查询，legacy 历史提供者没有被用来生成气泡（历史 ID 未出现即可）。
	eng.mu.Lock()
	calls := append([]string(nil), eng.calls...)
	eng.mu.Unlock()
	if len(calls) == 0 {
		t.Fatal("权威 feed 引擎应实际调用 M3SessionFeed")
	}
}

// TestM3P1bAuthoritativeFeedEmptyOrErrorDoesNotFabricate 验证权威 feed 为空不产生假气泡，
// 读取失败时返回空群聊、保留原始错误提示且不退回本地消息或合成 Final。
func TestM3P1bAuthoritativeFeedEmptyOrErrorDoesNotFabricate(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		eng := &m3P1bFeedFake{
			m3FakeEngine:  &m3FakeEngine{proj: m3P1bProjection("ENGINE FINAL 不得合成")},
			authoritative: true,
			feeds:         map[string][]Message{},
		}
		c := NewM3Controller(eng)
		c.SetMessages([]Message{{ID: "local-user-1", RunID: "run-1", Author: "user", Kind: "user-input", Body: "本地回显"}})
		v := c.View()
		if len(v.Bubbles) != 0 || len(v.Members) != 0 {
			t.Fatalf("权威 feed 为空时不得产生假气泡/成员：bubbles=%d members=%d", len(v.Bubbles), len(v.Members))
		}
		if v.Notice != "" {
			t.Fatalf("feed 正常为空不应产生错误提示：%q", v.Notice)
		}
	})

	t.Run("error", func(t *testing.T) {
		sentinel := errors.New("feed.jsonl 元数据损坏")
		eng := &m3P1bFeedFake{
			m3FakeEngine:  &m3FakeEngine{proj: m3P1bProjection("ENGINE FINAL 不得合成")},
			authoritative: true,
			feedErr:       sentinel,
		}
		c := NewM3Controller(eng)
		c.SetMessages([]Message{{ID: "local-user-1", RunID: "run-1", Author: "user", Kind: "user-input", Body: "本地回显不应退回"}})
		v := c.View()
		if len(v.Bubbles) != 0 || len(v.Members) != 0 {
			t.Fatalf("权威 feed 读取失败时不得退回本地/合成气泡：bubbles=%d members=%d", len(v.Bubbles), len(v.Members))
		}
		if !strings.Contains(v.Notice, sentinel.Error()) || !strings.Contains(v.Notice, "feed") {
			t.Fatalf("权威 feed 错误必须在 Notice 中显式提示并保留原始错误：%q", v.Notice)
		}
		// 点击本地消息不得凭空打开详情（可见消息来自权威 feed 且当前为空）。
		c.OpenBubble("local-user-1")
		if c.View().DetailOpen {
			t.Fatal("权威 feed 失败时不应把本地 c.messages 当可见消息打开详情")
		}
	})
}

// TestM3P1bNonAuthoritativeAndLegacyFeedsKeepOldPaths 验证：
//   - authoritative=false 的 provider 不被当作权威，仍走 legacy 历史 + c.messages + engineRunMessages Final；
//   - 只实现旧 M3FeedMessages 的 legacy 引擎行为与之前一致。
func TestM3P1bNonAuthoritativeAndLegacyFeedsKeepOldPaths(t *testing.T) {
	t.Run("authoritative=false 回退 legacy", func(t *testing.T) {
		eng := &m3P1bFeedFake{
			m3FakeEngine:  &m3FakeEngine{proj: m3P1bProjection("LEGACY FINAL BODY")},
			authoritative: false,
			feeds: map[string][]Message{"s1": {
				{ID: "feed-ignored", RunID: "run-1", Author: "user", Kind: "user-input", Body: "非权威 feed 不应展示"},
			}},
			history: map[string][]Message{"s1": {
				{ID: "history-1", RunID: "run-1", Author: "analyst.a1", Role: "analyst", Kind: "result", Body: "恢复历史"},
			}},
		}
		c := NewM3Controller(eng)
		c.SetMessages([]Message{{ID: "local-1", RunID: "run-1", Author: "user", Kind: "user-input", Body: "本地消息"}})
		v := c.View()
		ids := make([]string, len(v.Bubbles))
		for i, b := range v.Bubbles {
			ids[i] = b.Message.ID
		}
		want := []string{"history-1", "local-1", "engine-run-run-1"}
		if !reflect.DeepEqual(ids, want) {
			t.Fatalf("authoritative=false 应沿用 legacy 历史+本地+Final 顺序：got=%v want=%v", ids, want)
		}
		if !strings.Contains(v.Bubbles[2].Message.Body, "LEGACY FINAL BODY") {
			t.Fatalf("legacy 路径仍应合成引擎 Final 气泡：%+v", v.Bubbles[2].Message)
		}
	})

	t.Run("仅旧 M3FeedMessages 的 legacy 引擎", func(t *testing.T) {
		eng := &m3P1bLegacyHistoryFake{
			m3FakeEngine: &m3FakeEngine{proj: m3P1bProjection("LEGACY FINAL BODY")},
			history: []Message{
				{ID: "history-1", RunID: "run-1", Author: "analyst.a1", Role: "analyst", Kind: "result", Body: "恢复历史"},
			},
		}
		c := NewM3Controller(eng)
		c.SetMessages([]Message{{ID: "local-1", RunID: "run-1", Author: "user", Kind: "user-input", Body: "本地消息"}})
		v := c.View()
		ids := make([]string, len(v.Bubbles))
		for i, b := range v.Bubbles {
			ids[i] = b.Message.ID
		}
		want := []string{"history-1", "local-1", "engine-run-run-1"}
		if !reflect.DeepEqual(ids, want) {
			t.Fatalf("legacy 引擎行为不应被新接口改变：got=%v want=%v", ids, want)
		}
	})
}

// TestM3P1bSubmitInputAuthoritativeFeedDoesNotEchoLocally 验证权威 feed 引擎提交成功后不本地追加
// 用户气泡（等待 feed 轮询体现），且提交失败时保持原草稿/错误提示、不产生假气泡；提交后 feed
// 读取失败同样不伪造本地用户气泡并显示真实错误。
func TestM3P1bSubmitInputAuthoritativeFeedDoesNotEchoLocally(t *testing.T) {
	t.Run("成功不本地追加，由 feed 轮询体现", func(t *testing.T) {
		base := []Message{{ID: "feed-old", RunID: "run-1", Author: "system", Kind: "system", Body: "旧消息"}}
		eng := &m3P1bFeedFake{
			m3FakeEngine:  &m3FakeEngine{proj: m3P1bProjection("")},
			authoritative: true,
			feeds:         map[string][]Message{"s1": append([]Message(nil), base...)},
		}
		c := NewM3Controller(eng)
		if err := c.SubmitInput("新输入内容"); err != nil {
			t.Fatalf("SubmitInput: %v", err)
		}
		cmds := eng.cmds
		if len(cmds) != 1 || cmds[0].Kind != "submit-input" || cmds[0].Text != "新输入内容" {
			t.Fatalf("SubmitInput 应把输入提交给 Engine：%+v", cmds)
		}
		if v := c.View(); len(v.Bubbles) != 1 || v.Bubbles[0].Message.ID != "feed-old" {
			t.Fatalf("权威 feed 引擎提交成功后不得本地追加用户气泡：%+v", v.Bubbles)
		}

		// 模拟 feed 轮询出现该用户消息：应恰好一条，不能与本地回显重复。
		eng.setFeed("s1", append(append([]Message(nil), base...), Message{
			ID: "feed-user-new", RunID: "run-1", Author: "user", Kind: "user-input", Body: "新输入内容", At: time.Now().UTC(),
		}))
		v := c.View()
		if len(v.Bubbles) != 2 {
			t.Fatalf("feed 轮询后应显示 provider 的两条消息：%d", len(v.Bubbles))
		}
		count := 0
		for _, b := range v.Bubbles {
			if b.Message.Body == "新输入内容" {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("同一用户输入只能出现一次（不重复本地回显）：count=%d", count)
		}
	})

	t.Run("提交失败保持草稿与提示且不伪造气泡", func(t *testing.T) {
		sentinel := errors.New("engine 拒绝本次输入")
		eng := &m3P1bFeedFake{
			m3FakeEngine:  &m3FakeEngine{proj: m3P1bProjection(""), fail: sentinel},
			authoritative: true,
			feeds:         map[string][]Message{"s1": {}},
		}
		c := NewM3Controller(eng)
		c.SetDraftInput("保留的草稿")
		err := c.SubmitInput("发送失败的内容")
		if err == nil || !errors.Is(err, sentinel) {
			t.Fatalf("提交失败必须返回包装的原始错误：%v", err)
		}
		v := c.View()
		if v.DraftInput != "保留的草稿" {
			t.Fatalf("提交失败不应清空草稿：%q", v.DraftInput)
		}
		if len(v.Bubbles) != 0 {
			t.Fatalf("提交失败不得产生用户气泡：%+v", v.Bubbles)
		}
		if !strings.Contains(v.Notice, sentinel.Error()) {
			t.Fatalf("提交失败应保留错误提示：%q", v.Notice)
		}
	})

	t.Run("提交成功但权威 feed 读取失败不本地回显", func(t *testing.T) {
		sentinel := errors.New("feed 暂不可读")
		eng := &m3P1bFeedFake{
			m3FakeEngine:  &m3FakeEngine{proj: m3P1bProjection("")},
			authoritative: true,
			feedErr:       sentinel,
		}
		c := NewM3Controller(eng)
		if err := c.SubmitInput("成功但 feed 暂不可读的输入"); err != nil {
			t.Fatalf("SubmitInput: %v", err)
		}
		v := c.View()
		if len(v.Bubbles) != 0 {
			t.Fatalf("权威 feed 读取失败时不得退回本地用户气泡：%+v", v.Bubbles)
		}
		if !strings.Contains(v.Notice, sentinel.Error()) {
			t.Fatalf("提交后 feed 读取失败必须显示原始错误：%q", v.Notice)
		}
	})
}

// TestM3P1bStepDetailProviderUsesFilterPageResults 验证 M3Controller 把路由 stepID、当前 filter、
// 页码与页大小传给 M3StepDetailProvider，并直接采用其 items/total/hasMore；SetDetailFilter/SetDetailPage
// 只改状态、下一次 View 才重新查询；不在本地二次过滤或切片（provider 返回的 text 条目在 tool 过滤下也原样展示）。
func TestM3P1bStepDetailProviderUsesFilterPageResults(t *testing.T) {
	eng := &m3P1bStepDetailFake{m3FakeEngine: &m3FakeEngine{proj: m3P1bProjection("")}}
	live := DetailLiveState{RunID: "run-1", MemberID: "coder.c1", StepID: "step-real", StepMemberID: "coder.c1", Status: "completed"}
	claims := DetailClaims{AllowViewPrompt: false, PromptReason: "只读测试禁复制", AllowCancel: false, CancelReason: "只读测试禁取消"}
	itemsAll := []DetailItemView{
		{Seq: 1, Kind: "text", Body: "all-text-a"},
		{Seq: 2, Kind: "tool_call", Body: "all-tool-b"},
	}
	itemsToolPage1 := []DetailItemView{
		{Seq: 7, Kind: "text", Body: "provider-tool-page-text"},
		{Seq: 8, Kind: "tool_call", Body: "provider-tool-page-tool"},
	}
	itemsToolPage2 := []DetailItemView{{Seq: 9, Kind: "tool_call", Body: "provider-tool-page2"}}
	eng.setResult(func(runID, memberID, stepID, filter string, page, pageSize int) (DetailLiveState, DetailClaims, []DetailItemView, int, bool) {
		switch {
		case filter == "all" && page == 1:
			return live, claims, append([]DetailItemView(nil), itemsAll...), 5, true
		case filter == "tool" && page == 1:
			return live, claims, append([]DetailItemView(nil), itemsToolPage1...), 2, false
		case filter == "tool" && page == 2:
			return live, claims, append([]DetailItemView(nil), itemsToolPage2...), 3, true
		default:
			return DetailLiveState{}, DetailClaims{}, []DetailItemView{}, 0, false
		}
	})

	c := NewM3Controller(eng)
	c.SetWindowWidth(NarrowWidthThreshold + 100)
	c.OpenMemberDetail("coder.c1", "step-real", "run-1", DetailLiveState{}, DetailClaims{})

	v := c.View()
	calls := eng.stepCalls()
	if len(calls) != 1 || calls[0] != (m3P1bStepCall{runID: "run-1", memberID: "coder.c1", stepID: "step-real", filter: "all", page: 1, pageSize: m3DetailPageSize}) {
		t.Fatalf("首次 View 应以当前路由/过滤/页码/页大小查询 provider：%+v", calls)
	}
	if !reflect.DeepEqual(v.DetailView.Items, itemsAll) || !reflect.DeepEqual(v.DetailPage.Items, itemsAll) {
		t.Fatalf("详情 items 必须与 provider 返回完全一致：view=%+v page=%+v", v.DetailView.Items, v.DetailPage.Items)
	}
	if v.DetailView.Total != 5 || v.DetailView.HasMore != true || v.DetailView.Page != 1 || v.DetailView.Filter != "all" ||
		v.DetailPage.Total != 5 || v.DetailPage.HasMore != true || v.DetailPage.Page != 1 || v.DetailPage.Filter != "all" {
		t.Fatalf("详情 total/hasMore/page/filter 必须采用 provider 结果：view=%+v", v.DetailView)
	}
	if v.DetailView.RunID != "run-1" || v.DetailView.MemberID != "coder.c1" || v.DetailView.StepID != "step-real" {
		t.Fatalf("详情路由必须保持：%+v", v.DetailView)
	}

	// 无 prompt 能力/无 step 动作能力的引擎：所有动作 disabled 并带原因。
	for _, id := range []string{DetailActionCopyPrompt, DetailActionCancel, DetailActionRetry, DetailActionRework} {
		b, ok := findActionButton(v.DetailView.Actions, id)
		if !ok || !b.Disabled || strings.TrimSpace(b.Reason) == "" {
			t.Fatalf("无能力引擎动作 %s 必须 disabled 且带原因：%+v", id, b)
		}
	}

	// SetDetailFilter 只更新状态：不立即查询；下一次 View 才以 filter=tool/page=1 重新查询。
	c.SetDetailFilter("tool")
	if got := len(eng.stepCalls()); got != 1 {
		t.Fatalf("SetDetailFilter 不应立即触发 provider 查询：calls=%d", got)
	}
	v = c.View()
	calls = eng.stepCalls()
	if len(calls) != 2 || calls[1] != (m3P1bStepCall{runID: "run-1", memberID: "coder.c1", stepID: "step-real", filter: "tool", page: 1, pageSize: m3DetailPageSize}) {
		t.Fatalf("SetDetailFilter 后下一次 View 应以新 filter/page 查询 provider：%+v", calls)
	}
	if !reflect.DeepEqual(v.DetailView.Items, itemsToolPage1) {
		t.Fatalf("provider 在 tool 过滤下返回的条目必须原样展示（不得本地再过滤 text）：%+v", v.DetailView.Items)
	}
	if v.DetailView.Total != 2 || v.DetailView.HasMore || v.DetailView.Page != 1 || v.DetailView.Filter != "tool" {
		t.Fatalf("provider 的 total/hasMore/filter 必须原样采用：%+v", v.DetailView)
	}

	// SetDetailPage 只更新状态；下一次 View 以 page=2 重新查询，产物与 provider 一致。
	c.SetDetailPage(2)
	if got := len(eng.stepCalls()); got != 2 {
		t.Fatalf("SetDetailPage 不应立即触发 provider 查询：calls=%d", got)
	}
	v = c.View()
	calls = eng.stepCalls()
	if len(calls) != 3 || calls[2] != (m3P1bStepCall{runID: "run-1", memberID: "coder.c1", stepID: "step-real", filter: "tool", page: 2, pageSize: m3DetailPageSize}) {
		t.Fatalf("SetDetailPage 后下一次 View 应以新页码查询 provider：%+v", calls)
	}
	if !reflect.DeepEqual(v.DetailView.Items, itemsToolPage2) || v.DetailView.Total != 3 || !v.DetailView.HasMore || v.DetailView.Page != 2 || v.DetailView.Filter != "tool" {
		t.Fatalf("第 2 页展示必须与 provider 一致：%+v", v.DetailView)
	}
	if v.DetailPage.Page != 2 || v.DetailPage.Total != 3 || !v.DetailPage.HasMore || !reflect.DeepEqual(v.DetailPage.Items, itemsToolPage2) {
		t.Fatalf("DetailPage 必须同步 provider 的分页结果：%+v", v.DetailPage)
	}

	// 宽度切换保留过滤/页码并仍然查询 provider。
	c.SetWindowWidth(NarrowWidthThreshold - 1)
	v = c.View()
	if v.DetailPresentation != DetailPresentationPage || v.DetailView.Page != 2 || v.DetailView.Filter != "tool" || !reflect.DeepEqual(v.DetailView.Items, itemsToolPage2) {
		t.Fatalf("窄窗切换后应保留 provider 的过滤/页码/条目：%+v", v.DetailView)
	}

	// 越界页不当作正常空页：provider 空页（默认分支 total=0）夹回第 1 页并以第 1 页重查，
	// 展示真实第 1 页数据与页码，且同步查询状态供下一次 View 使用。
	c.SetDetailPage(99)
	v = c.View()
	calls = eng.stepCalls()
	if len(calls) != 6 ||
		calls[4] != (m3P1bStepCall{runID: "run-1", memberID: "coder.c1", stepID: "step-real", filter: "tool", page: 99, pageSize: m3DetailPageSize}) ||
		calls[5] != (m3P1bStepCall{runID: "run-1", memberID: "coder.c1", stepID: "step-real", filter: "tool", page: 1, pageSize: m3DetailPageSize}) {
		t.Fatalf("越界页应先探测 provider 的空页，再夹回末页重查：%+v", calls)
	}
	if v.DetailView.Page != 1 || !reflect.DeepEqual(v.DetailView.Items, itemsToolPage1) || v.DetailView.Total != 2 || v.DetailView.HasMore {
		t.Fatalf("越界页应展示夹回后的真实第 1 页与 Page=1：%+v", v.DetailView)
	}
	if got := c.View(); got.DetailView.Page != 1 {
		t.Fatalf("夹回后的查询页码状态应保持：%d", got.DetailView.Page)
	}
}

// TestM3P1bStepDetailProviderEmptyOrUnknownIsHonest 验证 provider 返回空/零值（未知路由或无事件）时
// 不保留上一路由的条目、不伪造能力或状态：items 为空、total=0、hasMore=false、动作全禁用并带原因。
func TestM3P1bStepDetailProviderEmptyOrUnknownIsHonest(t *testing.T) {
	eng := &m3P1bStepDetailFake{m3FakeEngine: &m3FakeEngine{proj: m3P1bProjection("")}}
	eng.setResult(func(runID, memberID, stepID, filter string, page, pageSize int) (DetailLiveState, DetailClaims, []DetailItemView, int, bool) {
		return DetailLiveState{}, DetailClaims{}, []DetailItemView{}, 0, false
	})
	c := NewM3Controller(eng)
	c.OpenMemberDetail("ghost.member", "step-ghost", "run-ghost", DetailLiveState{}, DetailClaims{})
	v := c.View()
	if len(v.DetailView.Items) != 0 || v.DetailPage.Total != 0 || v.DetailView.Total != 0 || v.DetailView.HasMore {
		t.Fatalf("未知路由必须按真实空结果展示：items=%d total=%d hasMore=%v", len(v.DetailView.Items), v.DetailView.Total, v.DetailView.HasMore)
	}
	for _, id := range []string{DetailActionCopyPrompt, DetailActionCancel, DetailActionRetry, DetailActionRework} {
		b, ok := findActionButton(v.DetailView.Actions, id)
		if !ok || !b.Disabled || strings.TrimSpace(b.Reason) == "" {
			t.Fatalf("未知路由动作 %s 必须 disabled 且带原因：%+v", id, b)
		}
	}
	if v.DetailView.Stop.Stopped || v.DetailView.Stop.SafeCancelled || v.DetailView.Stop.Severity == "ok" {
		t.Fatalf("未知路由不得显示已停止/安全取消：%+v", v.DetailView.Stop)
	}
	// 路由身份仍由 controller 路由决定，不因 provider 零值而丢失或变为其它成员。
	if v.DetailView.RunID != "run-ghost" || v.DetailView.MemberID != "ghost.member" || v.DetailView.StepID != "step-ghost" {
		t.Fatalf("空结果仍应保留请求路由：%+v", v.DetailView)
	}
}

// TestM3P1bStepPromptCopyFromStepSource 验证只有 M3StepPromptSource（无 M3RunPrompt）的引擎：
// sealed prompt 存在时 copy enabled，点击逐字节写入剪贴板并记录 CopiedPrompt；无 prompt / 仅声称
// 有能力而 live 未置 PromptStored / 合成成员范围路由均 disabled 并给原因、不写剪贴板。
func TestM3P1bStepPromptCopyFromStepSource(t *testing.T) {
	rawPrompt := "  首行保留前导空白  \r\n第二行：αβγ\t\n\n尾随空行与空格保留  \n"
	liveStored := DetailLiveState{
		RunID: "run-1", MemberID: "coder.c1", StepID: "step-real", StepMemberID: "coder.c1",
		Status: "completed", PromptStored: true, HasPromptRef: true,
	}
	claimsAllow := DetailClaims{AllowViewPrompt: true, AllowCancel: false, CancelReason: "只读", AllowRetry: false, RetryReason: "只读", AllowRework: false, ReworkReason: "只读"}
	items := []DetailItemView{{Seq: 1, Kind: "text", Body: "详情事件"}}

	t.Run("sealed prompt 可复制逐字节", func(t *testing.T) {
		base := &m3P1bStepDetailFake{m3FakeEngine: &m3FakeEngine{proj: m3P1bProjection("")}}
		base.setResult(func(runID, memberID, stepID, filter string, page, pageSize int) (DetailLiveState, DetailClaims, []DetailItemView, int, bool) {
			return liveStored, claimsAllow, append([]DetailItemView(nil), items...), 1, false
		})
		eng := &m3P1bStepPromptFake{m3P1bStepDetailFake: base, prompts: map[string]string{"run-1\x00step-real": rawPrompt}}
		c := NewM3Controller(eng)
		var copied []string
		c.SetClipboard(func(text string) error {
			copied = append(copied, text)
			return nil
		})
		c.OpenMemberDetail("coder.c1", "step-real", "run-1", DetailLiveState{}, DetailClaims{})
		v := c.View()
		btn, ok := findActionButton(v.DetailView.Actions, DetailActionCopyPrompt)
		if !ok || btn.Disabled {
			t.Fatalf("真实 step sealed prompt 存在时复制按钮必须 enabled：%+v", btn)
		}
		for _, id := range []string{DetailActionCancel, DetailActionRetry, DetailActionRework} {
			if b, ok := findActionButton(v.DetailView.Actions, id); !ok || !b.Disabled || strings.TrimSpace(b.Reason) == "" {
				t.Fatalf("只读适配下 %s 必须 disabled 并带原因：%+v", id, b)
			}
		}
		if err := c.DetailAction(DetailActionCopyPrompt); err != nil {
			t.Fatalf("DetailAction(copy-prompt): %v", err)
		}
		if len(copied) != 1 || copied[0] != rawPrompt {
			t.Fatalf("剪贴板必须收到 sealed prompt 逐字节原文：writes=%d got=%q want=%q", len(copied), copied, rawPrompt)
		}
		if got, ok := c.CopiedPrompt("run-1"); !ok || got != rawPrompt {
			t.Fatalf("CopiedPrompt 应记录本次成功复制的 step prompt 原文：ok=%v got=%q", ok, got)
		}
		if _, ok := c.CopiedPrompt("run-other"); ok {
			t.Fatal("CopiedPrompt 只能命中最近一次成功复制的 run")
		}
		calls := eng.promptCallsCopy()
		if len(calls) != 1 || calls[0] != (m3P1bPromptCall{runID: "run-1", stepID: "step-real"}) {
			t.Fatalf("复制应调用 M3StepPrompt(runID, stepID)：%+v", calls)
		}
		if notice := c.View().Notice; !strings.Contains(notice, "已复制") {
			t.Fatalf("复制成功应有提示：%q", notice)
		}
	})

	t.Run("无 prompt disabled 且不写剪贴板", func(t *testing.T) {
		base := &m3P1bStepDetailFake{m3FakeEngine: &m3FakeEngine{proj: m3P1bProjection("")}}
		liveMissing := liveStored
		liveMissing.PromptStored, liveMissing.HasPromptRef = false, false
		claimsDenied := claimsAllow
		claimsDenied.AllowViewPrompt = false
		claimsDenied.PromptReason = "该 step 没有可读取的 sealed prompt 原件"
		base.setResult(func(runID, memberID, stepID, filter string, page, pageSize int) (DetailLiveState, DetailClaims, []DetailItemView, int, bool) {
			return liveMissing, claimsDenied, nil, 0, false
		})
		eng := &m3P1bStepPromptFake{m3P1bStepDetailFake: base, prompts: map[string]string{}}
		c := NewM3Controller(eng)
		writes := 0
		c.SetClipboard(func(string) error {
			writes++
			return nil
		})
		c.OpenMemberDetail("coder.c1", "step-real", "run-1", DetailLiveState{}, DetailClaims{})
		v := c.View()
		btn, ok := findActionButton(v.DetailView.Actions, DetailActionCopyPrompt)
		if !ok || !btn.Disabled || strings.TrimSpace(btn.Reason) == "" {
			t.Fatalf("无 sealed prompt 时复制按钮必须 disabled 并带原因：%+v", btn)
		}
		if err := c.DetailAction(DetailActionCopyPrompt); err == nil {
			t.Fatal("disabled 复制按钮被点击必须返回错误")
		}
		if writes != 0 {
			t.Fatalf("无 prompt 不得写剪贴板：writes=%d", writes)
		}
		if _, ok := c.CopiedPrompt("run-1"); ok {
			t.Fatal("未成功复制不得记录 CopiedPrompt")
		}
		if len(eng.promptCallsCopy()) != 0 {
			t.Fatalf("按钮 disabled 时不应调用 M3StepPrompt：%+v", eng.promptCallsCopy())
		}
		if notice := c.View().Notice; !strings.Contains(notice, "prompt") {
			t.Fatalf("禁用原因应写入 UI 提示：%q", notice)
		}
	})

	t.Run("仅有 step 源且 live 未置 PromptStored 不乐观放行", func(t *testing.T) {
		base := &m3P1bStepDetailFake{m3FakeEngine: &m3FakeEngine{proj: m3P1bProjection("")}}
		liveStale := liveStored
		liveStale.PromptStored, liveStale.HasPromptRef = false, false
		base.setResult(func(runID, memberID, stepID, filter string, page, pageSize int) (DetailLiveState, DetailClaims, []DetailItemView, int, bool) {
			// claims 乐观允许但 live 明确未存 prompt：按钮必须禁用。
			return liveStale, claimsAllow, append([]DetailItemView(nil), items...), 1, false
		})
		eng := &m3P1bStepPromptFake{m3P1bStepDetailFake: base, prompts: map[string]string{"run-1\x00step-real": rawPrompt}}
		c := NewM3Controller(eng)
		writes := 0
		c.SetClipboard(func(string) error {
			writes++
			return nil
		})
		c.OpenMemberDetail("coder.c1", "step-real", "run-1", DetailLiveState{}, DetailClaims{})
		btn, ok := findActionButton(c.View().DetailView.Actions, DetailActionCopyPrompt)
		if !ok || !btn.Disabled || strings.TrimSpace(btn.Reason) == "" {
			t.Fatalf("只有 M3StepPromptSource 且 live 未置 PromptStored 时复制必须 disabled 并带原因：%+v", btn)
		}
		if err := c.DetailAction(DetailActionCopyPrompt); err == nil {
			t.Fatal("禁用复制按钮被点击必须返回错误")
		}
		if writes != 0 || len(eng.promptCallsCopy()) != 0 {
			t.Fatalf("未真实存在 prompt 不得读源/写剪贴板：writes=%d calls=%+v", writes, eng.promptCallsCopy())
		}
	})

	t.Run("合成成员范围路由即使声称有 prompt 也禁用", func(t *testing.T) {
		synthetic := "run-1:coder.c1"
		base := &m3P1bStepDetailFake{m3FakeEngine: &m3FakeEngine{proj: m3P1bProjection("")}}
		liveSynthetic := liveStored
		liveSynthetic.StepID = synthetic
		base.setResult(func(runID, memberID, stepID, filter string, page, pageSize int) (DetailLiveState, DetailClaims, []DetailItemView, int, bool) {
			return liveSynthetic, claimsAllow, append([]DetailItemView(nil), items...), 1, false
		})
		eng := &m3P1bStepPromptFake{m3P1bStepDetailFake: base, prompts: map[string]string{"run-1\x00" + synthetic: rawPrompt}}
		c := NewM3Controller(eng)
		writes := 0
		c.SetClipboard(func(string) error {
			writes++
			return nil
		})
		c.OpenMemberDetail("coder.c1", synthetic, "run-1", DetailLiveState{}, DetailClaims{})
		v := c.View()
		btn, ok := findActionButton(v.DetailView.Actions, DetailActionCopyPrompt)
		if !ok || !btn.Disabled || !strings.Contains(btn.Reason, "真实 step") {
			t.Fatalf("合成成员范围路由不得把 step 源当作真实 prompt 能力：%+v", btn)
		}
		if err := c.DetailAction(DetailActionCopyPrompt); err == nil {
			t.Fatal("合成路由复制必须被拒绝")
		}
		if writes != 0 || len(eng.promptCallsCopy()) != 0 {
			t.Fatalf("合成路由不得读取/写入 prompt：writes=%d calls=%+v", writes, eng.promptCallsCopy())
		}
		if v.DetailView.StepID != synthetic {
			t.Fatalf("合成路由应保持原样：%q", v.DetailView.StepID)
		}
	})

	t.Run("step 源读取失败且无 run 源时拒绝", func(t *testing.T) {
		base := &m3P1bStepDetailFake{m3FakeEngine: &m3FakeEngine{proj: m3P1bProjection("")}}
		base.setResult(func(runID, memberID, stepID, filter string, page, pageSize int) (DetailLiveState, DetailClaims, []DetailItemView, int, bool) {
			return liveStored, claimsAllow, append([]DetailItemView(nil), items...), 1, false
		})
		// live/claims 声称有 prompt，但 step 源实际返回 false：点击必须拒绝而不是假装复制。
		eng := &m3P1bStepPromptFake{m3P1bStepDetailFake: base, prompts: map[string]string{}}
		c := NewM3Controller(eng)
		writes := 0
		c.SetClipboard(func(string) error {
			writes++
			return nil
		})
		c.OpenMemberDetail("coder.c1", "step-real", "run-1", DetailLiveState{}, DetailClaims{})
		btn, ok := findActionButton(c.View().DetailView.Actions, DetailActionCopyPrompt)
		if !ok || btn.Disabled {
			t.Fatalf("该子用例先让按钮 enabled 以覆盖读取失败分支：%+v", btn)
		}
		if err := c.DetailAction(DetailActionCopyPrompt); err == nil {
			t.Fatal("M3StepPrompt 读取失败必须返回错误")
		}
		if writes != 0 {
			t.Fatalf("读取失败不得写剪贴板：writes=%d", writes)
		}
		if _, ok := c.CopiedPrompt("run-1"); ok {
			t.Fatal("读取失败不得记录 CopiedPrompt")
		}
		if notice := c.View().Notice; !strings.Contains(notice, "sealed prompt") || !strings.Contains(notice, "未复制") {
			t.Fatalf("读取失败应提示真实原因：%q", notice)
		}
	})

	t.Run("step 源失败时回退 M3PromptSource", func(t *testing.T) {
		base := &m3P1bStepDetailFake{m3FakeEngine: &m3FakeEngine{proj: m3P1bProjection("")}}
		base.setResult(func(runID, memberID, stepID, filter string, page, pageSize int) (DetailLiveState, DetailClaims, []DetailItemView, int, bool) {
			return liveStored, claimsAllow, append([]DetailItemView(nil), items...), 1, false
		})
		stepFake := &m3P1bStepPromptFake{m3P1bStepDetailFake: base, prompts: map[string]string{}}
		eng := &m3P1bBothPromptFake{m3P1bStepPromptFake: stepFake, runPrompt: "run-level prompt 原文", runPromptOK: true}
		c := NewM3Controller(eng)
		var copied []string
		c.SetClipboard(func(text string) error {
			copied = append(copied, text)
			return nil
		})
		c.OpenMemberDetail("coder.c1", "step-real", "run-1", DetailLiveState{}, DetailClaims{})
		if err := c.DetailAction(DetailActionCopyPrompt); err != nil {
			t.Fatalf("step 源失败且有 run 源时应回退复制：%v", err)
		}
		if len(copied) != 1 || copied[0] != "run-level prompt 原文" {
			t.Fatalf("回退应复制 run 级 prompt：%+v", copied)
		}
		if len(stepFake.promptCallsCopy()) != 1 || eng.runPromptHit != 1 {
			t.Fatalf("应优先尝试 step 源再回退 run 源：stepCalls=%+v runHits=%d", stepFake.promptCallsCopy(), eng.runPromptHit)
		}
	})
}

// m3P1bMultiRunFake 同时实现权威 feed 与按 run/step 的 step 详情 provider，并记录详情查询参数，
// 用于验证多 run 权威 feed 下头像/气泡/续聊成员的 routing 与详情 items 来源。
type m3P1bMultiRunFake struct {
	*m3FakeEngine
	mu      sync.Mutex
	feeds   map[string][]Message
	results map[string]m3P1bStepResult
	calls   []m3P1bStepCall
}

func (f *m3P1bMultiRunFake) M3SessionFeed(sessionID string) ([]Message, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	src := f.feeds[sessionID]
	out := make([]Message, len(src))
	for i, m := range src {
		out[i] = m
		out[i].Refs = append([]string(nil), m.Refs...)
	}
	return out, true, nil
}

func (f *m3P1bMultiRunFake) M3StepDetail(runID, memberID, stepID, filter string, page, pageSize int) (DetailLiveState, DetailClaims, []DetailItemView, int, bool) {
	f.mu.Lock()
	f.calls = append(f.calls, m3P1bStepCall{runID: runID, memberID: memberID, stepID: stepID, filter: filter, page: page, pageSize: pageSize})
	result := f.results[runID+"\x00"+stepID]
	f.mu.Unlock()
	if result == nil {
		return DetailLiveState{}, DetailClaims{}, []DetailItemView{}, 0, false
	}
	return result(runID, memberID, stepID, filter, page, pageSize)
}

func (f *m3P1bMultiRunFake) setResult(runID, stepID string, result m3P1bStepResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.results == nil {
		f.results = map[string]m3P1bStepResult{}
	}
	f.results[runID+"\x00"+stepID] = result
}

func (f *m3P1bMultiRunFake) stepCalls() []m3P1bStepCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]m3P1bStepCall(nil), f.calls...)
}

// m3P1bGhostFake 在权威 feed fake 上增加一个只计数的 M3StepDetailProvider（总是返回零值），
// 用来证明 system/user 气泡/头像不会打开详情、也不会调用 step 详情 provider。
type m3P1bGhostFake struct {
	*m3P1bFeedFake
	mu        sync.Mutex
	stepCalls int
}

func (f *m3P1bGhostFake) M3StepDetail(runID, memberID, stepID, filter string, page, pageSize int) (DetailLiveState, DetailClaims, []DetailItemView, int, bool) {
	f.mu.Lock()
	f.stepCalls++
	f.mu.Unlock()
	return DetailLiveState{}, DetailClaims{}, []DetailItemView{}, 0, false
}

func (f *m3P1bGhostFake) stepDetailCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stepCalls
}

// TestM3P1bSubmitInputRunningRejectsAndKeepsDraft 验证 running/cancelling 时 M3 SubmitInput 不本地
// 接受排队：返回明确错误（运行中追加/排队投递尚未接线）、保留草稿、不追加 QueuedInputs、不调用
// Engine.Submit、不产生本地气泡/不把文本写入权威 feed、不修改 chatRunID/inbox.RunID。
func TestM3P1bSubmitInputRunningRejectsAndKeepsDraft(t *testing.T) {
	for _, status := range []string{"running", "cancelling"} {
		t.Run(status, func(t *testing.T) {
			proj := m3P1bProjection("")
			proj.Sessions[0].Run.Status = status
			eng := &m3P1bFeedFake{
				m3FakeEngine:  &m3FakeEngine{proj: proj},
				authoritative: true,
				feeds: map[string][]Message{"s1": {
					{ID: "feed-old", RunID: "run-1", Author: "system", Kind: "system", Body: "旧消息"},
				}},
			}
			c := NewM3Controller(eng)
			c.SetDraftInput("保留中的草稿")
			beforeRun := c.chatRunIDSnapshot()
			beforeInboxRun := c.inbox.RunID

			err := c.SubmitInput("")
			if err == nil {
				t.Fatal("运行中提交必须返回错误，不得假装排队成功")
			}
			if !strings.Contains(err.Error(), "任务仍在运行") || !strings.Contains(err.Error(), "尚未接线") || !strings.Contains(err.Error(), "草稿已保留") {
				t.Fatalf("运行中错误应说明未接线、未提交且草稿已保留：%v", err)
			}
			if len(eng.cmds) != 0 {
				t.Fatalf("运行中拒绝不得调用 Engine.Submit：%+v", eng.cmds)
			}

			v := c.View()
			if v.DraftInput != "保留中的草稿" {
				t.Fatalf("运行中拒绝必须保留原草稿：%q", v.DraftInput)
			}
			if len(v.QueuedInputs) != 0 {
				t.Fatalf("运行中拒绝不得追加本地排队队列：%+v", v.QueuedInputs)
			}
			if len(v.Bubbles) != 1 || v.Bubbles[0].Message.ID != "feed-old" {
				t.Fatalf("运行中拒绝不得产生本地用户气泡：%+v", v.Bubbles)
			}
			for _, b := range v.Bubbles {
				if strings.Contains(b.Message.Body, "保留中的草稿") {
					t.Fatalf("权威 feed 中不应出现未提交文本：%+v", b.Message)
				}
			}
			if v.ChatRunID != beforeRun {
				t.Fatalf("运行中拒绝不得修改 chatRunID：before=%q after=%q", beforeRun, v.ChatRunID)
			}
			if c.inbox.RunID != beforeInboxRun {
				t.Fatalf("运行中拒绝不得修改 inbox.RunID：before=%q after=%q", beforeInboxRun, c.inbox.RunID)
			}
			if !strings.Contains(v.Notice, "任务仍在运行") || !strings.Contains(v.Notice, "草稿已保留") {
				t.Fatalf("运行中拒绝应留下明确提示：%q", v.Notice)
			}
		})
	}
}

// TestM3P1bOpenMemberAndBubbleUseLatestFeedMessageAcrossRuns 验证多 run 权威 feed：
// run2 续聊只有 analyst 发言时，OpenMember("coder.c1")/OpenBubble(run1 coder 消息) 仍落到 run1 的
// 真实 step 并使用该 step 的 items；analyst 仍落当前 run2 的 step。
func TestM3P1bOpenMemberAndBubbleUseLatestFeedMessageAcrossRuns(t *testing.T) {
	proj := m3P1bProjection("")
	proj.Sessions[0].Run = &RunProjection{RunID: "run-2", Status: "completed"}
	msgs := []Message{
		{ID: "feed-r1-coder", RunID: "run-1", Author: "coder.c1", Role: "coder", Kind: "coder-result", Summary: "WP-1 完成", Body: "run1 coder 结果", Refs: []string{"step-r1-c1", "detail:run-1"}},
		{ID: "feed-r2-user", RunID: "run-2", Author: "user", Kind: "user-input", Body: "继续"},
		{ID: "feed-r2-analyst", RunID: "run-2", Author: "analyst.a1", Role: "analyst", Kind: "spec", Body: "run2 analyst 全文", Refs: []string{"step-r2-a1"}},
	}
	eng := &m3P1bMultiRunFake{
		m3FakeEngine: &m3FakeEngine{proj: proj},
		feeds:        map[string][]Message{"s1": msgs},
	}
	itemsRun1 := []DetailItemView{{Seq: 101, Kind: "text", Body: "run1-coder-item"}}
	itemsRun2 := []DetailItemView{{Seq: 201, Kind: "text", Body: "run2-analyst-item"}}
	makeResult := func(runID, memberID, stepID string, items []DetailItemView) m3P1bStepResult {
		return func(qRunID, qMemberID, qStepID, filter string, page, pageSize int) (DetailLiveState, DetailClaims, []DetailItemView, int, bool) {
			return DetailLiveState{RunID: runID, MemberID: memberID, StepID: stepID, StepMemberID: memberID, Status: "completed"},
				DetailClaims{AllowViewPrompt: false, PromptReason: "只读测试禁复制", AllowCancel: false, CancelReason: "只读测试禁取消"},
				append([]DetailItemView(nil), items...), len(items), false
		}
	}
	eng.setResult("run-1", "step-r1-c1", makeResult("run-1", "coder.c1", "step-r1-c1", itemsRun1))
	eng.setResult("run-2", "step-r2-a1", makeResult("run-2", "analyst.a1", "step-r2-a1", itemsRun2))

	c := NewM3Controller(eng)
	c.OpenMember("coder.c1")
	v := c.View()
	if !v.DetailOpen || v.DetailView.RunID != "run-1" || v.DetailView.MemberID != "coder.c1" || v.DetailView.StepID != "step-r1-c1" {
		t.Fatalf("run2 续聊时点击 coder 头像应回落到 run1 的最新 coder 消息与真实 step：%+v", v.DetailView)
	}
	if !reflect.DeepEqual(v.DetailView.Items, itemsRun1) || v.DetailView.Total != 1 || v.DetailView.HasMore {
		t.Fatalf("coder 详情 items 必须来自 run1 真实 step：%+v", v.DetailView)
	}

	// OpenBubble 同一条 run1 coder 消息应得到一致的 run1/step/items 路由。
	c.CloseDetail()
	c.OpenBubble("feed-r1-coder")
	vb := c.View()
	if !vb.DetailOpen || vb.DetailView.RunID != "run-1" || vb.DetailView.MemberID != "coder.c1" || vb.DetailView.StepID != "step-r1-c1" {
		t.Fatalf("OpenBubble 应使用消息自身的 run/refs：%+v", vb.DetailView)
	}
	if !reflect.DeepEqual(vb.DetailView.Items, itemsRun1) {
		t.Fatalf("OpenBubble 详情 items 应与 OpenMember 一致来自 run1 step：%+v", vb.DetailView.Items)
	}

	// analyst 在 run2 有发言，应仍落 run2 的真实 step 与 run2 items。
	c.CloseDetail()
	c.OpenMember("analyst.a1")
	va := c.View()
	if !va.DetailOpen || va.DetailView.RunID != "run-2" || va.DetailView.MemberID != "analyst.a1" || va.DetailView.StepID != "step-r2-a1" {
		t.Fatalf("analyst 应落当前 run2 的真实 step：%+v", va.DetailView)
	}
	if !reflect.DeepEqual(va.DetailView.Items, itemsRun2) {
		t.Fatalf("analyst 详情 items 必须来自 run2 step：%+v", va.DetailView.Items)
	}
	// 路由查询参数确实包含 run1 的 coder step 与 run2 的 analyst step。
	sawRun1, sawRun2 := false, false
	for _, call := range eng.stepCalls() {
		if call.runID == "run-1" && call.memberID == "coder.c1" && call.stepID == "step-r1-c1" {
			sawRun1 = true
		}
		if call.runID == "run-2" && call.memberID == "analyst.a1" && call.stepID == "step-r2-a1" {
			sawRun2 = true
		}
	}
	if !sawRun1 || !sawRun2 {
		t.Fatalf("详情 provider 应收到正确的 run/member/step 路由：%+v", eng.stepCalls())
	}
}

// TestM3P1bSystemAndUserMessagesNeverOpenMemberDetail 验证权威 feed 含 system/user 消息时：
// OpenBubble(system/user 消息)、OpenMember("system"/"user"/"") 一律拒绝并写提示，DetailOpen=false，
// 不调用 step 详情 provider；OpenMember(system/user) 在调用点即拒绝，不触碰 feed provider。
// 合法成员仍能正常打开成员详情（不被过度拦截）。
func TestM3P1bSystemAndUserMessagesNeverOpenMemberDetail(t *testing.T) {
	base := &m3P1bFeedFake{
		m3FakeEngine:  &m3FakeEngine{proj: m3P1bProjection("")},
		authoritative: true,
		feeds: map[string][]Message{"s1": {
			{ID: "feed-sys", RunID: "run-1", Author: "system", Kind: "system", Body: "系统说明"},
			{ID: "feed-user", RunID: "run-1", Author: "user", Kind: "user-input", Body: "我发的消息"},
			{ID: "feed-coder", RunID: "run-1", Author: "coder.c1", Role: "coder", Kind: "coder-result", Summary: "WP-1 完成", Body: "coder 结果", Refs: []string{"step-c1"}},
		}},
	}
	eng := &m3P1bGhostFake{m3P1bFeedFake: base}
	const nonMemberNotice = "该消息非成员发言，无成员详情"

	for _, id := range []string{"feed-sys", "feed-user"} {
		t.Run("OpenBubble/"+id, func(t *testing.T) {
			c := NewM3Controller(eng)
			c.OpenBubble(id)
			v := c.View()
			if v.DetailOpen {
				t.Fatalf("非成员消息 %s 不得打开详情：%+v", id, v.DetailView)
			}
			if !strings.Contains(v.Notice, nonMemberNotice) {
				t.Fatalf("OpenBubble(%s) 应提示非成员无详情：%q", id, v.Notice)
			}
			if got := eng.stepDetailCallCount(); got != 0 {
				t.Fatalf("非成员消息 OpenBubble(%s) 不得调用 step 详情 provider：%d", id, got)
			}
		})
	}

	for _, memberID := range []string{"system", "user", ""} {
		t.Run("OpenMember/"+memberID, func(t *testing.T) {
			c := NewM3Controller(eng)
			base.mu.Lock()
			feedBefore := len(base.calls)
			base.mu.Unlock()
			c.OpenMember(memberID)
			base.mu.Lock()
			feedAfter := len(base.calls)
			base.mu.Unlock()
			if feedAfter != feedBefore {
				t.Fatalf("OpenMember(%q) 应在调用点拒绝，不触碰 feed provider：calls before=%d after=%d", memberID, feedBefore, feedAfter)
			}
			v := c.View()
			if v.DetailOpen {
				t.Fatalf("OpenMember(%q) 不得打开详情：%+v", memberID, v.DetailView)
			}
			if !strings.Contains(v.Notice, nonMemberNotice) {
				t.Fatalf("OpenMember(%q) 应提示非成员无详情：%q", memberID, v.Notice)
			}
			if got := eng.stepDetailCallCount(); got != 0 {
				t.Fatalf("OpenMember(%q) 不得调用 step 详情 provider：%d", memberID, got)
			}
		})
	}

	// 合法成员不受影响：应正常打开详情并保持成员/step 路由。
	c := NewM3Controller(eng)
	c.OpenMember("coder.c1")
	v := c.View()
	if !v.DetailOpen || v.DetailView.MemberID != "coder.c1" || v.DetailView.StepID != "step-c1" {
		t.Fatalf("合法成员应正常打开详情：%+v", v.DetailView)
	}
}
