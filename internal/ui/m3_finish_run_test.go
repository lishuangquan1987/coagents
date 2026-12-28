package ui

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	myui "github.com/egoist/mygo/ui"

	"coagents/internal/agent"
)

// m3FinishRunFake 模拟 engine 后端 M1Engine：记录每条提交（含失败尝试），仅对 finish-run 按需应用
// “完成”投影；不执行真实 Engine/磁盘操作。它用于锁定 UI 只发精确命令、不本地伪完成及错误/stale View
// 零命令语义；真实 Engine 持久化由 workbench P54 集成测试覆盖。
type m3FinishRunFake struct {
	mu          sync.Mutex
	proj        Projection
	cmds        []Command
	failFinish  error
	applyFinish bool
}

func (f *m3FinishRunFake) Submit(cmd Command) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	record := cmd
	if cmd.Fields != nil {
		record.Fields = make(map[string]string, len(cmd.Fields))
		for k, v := range cmd.Fields {
			record.Fields[k] = v
		}
	}
	f.cmds = append(f.cmds, record)
	if cmd.Kind != "finish-run" {
		return nil
	}
	if f.failFinish != nil {
		return f.failFinish
	}
	if f.applyFinish {
		for i := range f.proj.Sessions {
			s := &f.proj.Sessions[i]
			if s.ID == cmd.SessionID && s.Run != nil && s.Run.RunID == cmd.Fields["runId"] {
				s.Run.Status = "completed"
				s.Run.CanFinish = false
				s.Run.FinishReason = "本次运行已完成（finished），不能重复结束"
			}
		}
	}
	return nil
}

func (f *m3FinishRunFake) Projection() Projection {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.proj
	p.Sessions = make([]SessionProjection, len(f.proj.Sessions))
	for i, s := range f.proj.Sessions {
		p.Sessions[i] = s
		if s.Run != nil {
			rc := *s.Run
			rc.Events = append([]EventSummary(nil), s.Run.Events...)
			p.Sessions[i].Run = &rc
		}
	}
	return p
}

func (f *m3FinishRunFake) commands() []Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Command, 0, len(f.cmds))
	for _, cmd := range f.cmds {
		c := cmd
		if cmd.Fields != nil {
			c.Fields = make(map[string]string, len(cmd.Fields))
			for k, v := range cmd.Fields {
				c.Fields[k] = v
			}
		}
		out = append(out, c)
	}
	return out
}

func (f *m3FinishRunFake) setRun(sessionID string, run *RunProjection) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.proj.Sessions {
		if f.proj.Sessions[i].ID == sessionID {
			if run == nil {
				f.proj.Sessions[i].Run = nil
			} else {
				rc := *run
				f.proj.Sessions[i].Run = &rc
			}
			return
		}
	}
}

func (f *m3FinishRunFake) setActive(sessionID string) {
	f.mu.Lock()
	f.proj.ActiveSessionID = sessionID
	f.mu.Unlock()
}

func (f *m3FinishRunFake) setApplyFinish(apply bool) {
	f.mu.Lock()
	f.applyFinish = apply
	f.mu.Unlock()
}

func m3FinishRunEligible(runID string) *RunProjection {
	return &RunProjection{
		RunID: runID, Status: "idle", Model: "m", Driver: "dsh-native", DriverID: "dsh-native",
		Caps: agent.Caps{Resume: true}, CanFinish: true,
	}
}

func newM3FinishRunFake(run *RunProjection) *m3FinishRunFake {
	p := p7UIProjection(true)
	p.ActiveSessionID = "s1"
	p.Sessions[0].Run = run
	return &m3FinishRunFake{proj: p}
}

func m3FinishRunIDs(btns []ActionButton) []string {
	ids := make([]string, len(btns))
	for i, b := range btns {
		ids[i] = b.ID
	}
	return ids
}

// m3FinishRunActive 返回 M3View 中当前活动会话的 SessionView 副本指针，供断言活动 run 状态；无活动
// 会话时返回 nil。
func m3FinishRunActive(v M3View) *SessionView {
	for i := range v.Sessions {
		if v.Sessions[i].ID == v.ActiveSessionID {
			return &v.Sessions[i]
		}
	}
	return nil
}

// TestP54FinishRunButtonAndViewPropagation 锁定 finish 按钮状态、RunProjection→RunView→M3View.Buttons
// 传播与顺序（既有 cancel/retry/rework 保留，finish 最后）；LocalEngine 式零值（CanFinish=false 且
// FinishReason=""）不显示假入口，非空阻断原因才渲染禁用按钮。
func TestP54FinishRunButtonAndViewPropagation(t *testing.T) {
	t.Run("button eligibility", func(t *testing.T) {
		enabled := buildRunFinishButton(RunView{
			Present: true, RunID: "run-1", Status: "idle", CanFinish: true,
		})
		if enabled.ID != DetailActionFinish || enabled.ActionID != DetailActionFinish || enabled.Kind != DetailActionFinish ||
			enabled.Label != "完成本次运行" || enabled.Disabled || enabled.Reason != "" {
			t.Fatalf("可结束按钮应可用且字段完整：%+v", enabled)
		}
		blocked := buildRunFinishButton(RunView{
			Present: true, RunID: "run-1", Status: "idle", CanFinish: false,
			FinishReason: "仍有排队、运行中或取消中的步骤（queued/running/cancelling），不能结束本次运行",
		})
		if !blocked.Disabled || blocked.Reason != "仍有排队、运行中或取消中的步骤（queued/running/cancelling），不能结束本次运行" {
			t.Fatalf("禁用按钮必须保留真实阻断原因：%+v", blocked)
		}
		fallback := buildRunFinishButton(RunView{Present: true, RunID: "run-1", Status: "idle"})
		if !fallback.Disabled || fallback.Reason != "当前运行不可结束" {
			t.Fatalf("缺少原因时必须保守禁用并说明：%+v", fallback)
		}
	})

	t.Run("projection to view and button order", func(t *testing.T) {
		fake := newM3FinishRunFake(m3FinishRunEligible("run-1"))
		c := NewM3Controller(fake)
		v := c.View()
		active := m3FinishRunActive(v)
		if active == nil || active.Run.RunID != "run-1" ||
			!active.Run.CanFinish || active.Run.FinishReason != "" {
			t.Fatalf("RunProjection 的 CanFinish 应传播到活动会话 RunView：%+v", active)
		}
		m1v := c.m1.View()
		if m1v.ActiveSession == nil || !m1v.ActiveSession.Run.CanFinish || m1v.ActiveSession.Run.FinishReason != "" {
			t.Fatalf("buildSessionView 应复制 CanFinish/FinishReason：%+v", m1v.ActiveSession)
		}
		if m1v.Sessions[0].Run.RunID != "run-1" || !m1v.Sessions[0].Run.CanFinish {
			t.Fatalf("会话列表中的 run 也应携带 CanFinish：%+v", m1v.Sessions[0].Run)
		}
		wantIDs := []string{DetailActionCancel, DetailActionRetry, DetailActionRework, DetailActionFinish}
		if got := m3FinishRunIDs(v.Buttons); !reflect.DeepEqual(got, wantIDs) {
			t.Fatalf("finish 应排既有 cancel/retry/rework 之后：got=%v want=%v", got, wantIDs)
		}
		btn, ok := detailActionButton(v.Buttons, DetailActionFinish)
		if !ok || btn.Disabled || btn.Label != "完成本次运行" {
			t.Fatalf("可结束 run 的 finish 按钮应可用：%+v ok=%v", btn, ok)
		}

		blockedReason := "仍有未发布的工作包待合并或验收（awaiting-merge），暂不能结束本次运行"
		fake.setRun("s1", &RunProjection{
			RunID: "run-1", Status: "idle", Model: "m", Driver: "dsh-native", DriverID: "dsh-native",
			CanFinish: false, FinishReason: blockedReason,
		})
		v2 := c.View()
		active2 := m3FinishRunActive(v2)
		if active2 == nil || active2.Run.CanFinish || active2.Run.FinishReason != blockedReason {
			t.Fatalf("阻断事实应传播到 RunView：%+v", active2)
		}
		btn2, ok := detailActionButton(v2.Buttons, DetailActionFinish)
		if !ok || !btn2.Disabled || btn2.Reason != blockedReason {
			t.Fatalf("非空阻断原因应渲染禁用按钮：%+v ok=%v", btn2, ok)
		}
	})

	t.Run("zero values hidden", func(t *testing.T) {
		run := &RunProjection{RunID: "local-like-run", Status: "idle", Model: "m", Driver: "d", DriverID: "d"}
		fake := newM3FinishRunFake(run)
		c := NewM3Controller(fake)
		v := c.View()
		active := m3FinishRunActive(v)
		if active == nil || active.Run.CanFinish || active.Run.FinishReason != "" {
			t.Fatalf("零值应保持 CanFinish=false/FinishReason 空：%+v", active)
		}
		if _, ok := detailActionButton(v.Buttons, DetailActionFinish); ok {
			t.Fatalf("零值（LocalEngine 式）不得显示完成入口：%+v", v.Buttons)
		}
		if ids := m3FinishRunIDs(v.Buttons); !reflect.DeepEqual(ids, []string{DetailActionCancel, DetailActionRetry, DetailActionRework}) {
			t.Fatalf("既有运行按钮不得被删：%v", ids)
		}

		fake.setRun("s1", nil)
		v2 := c.View()
		if _, ok := detailActionButton(v2.Buttons, DetailActionFinish); ok || len(v2.Buttons) != 0 {
			t.Fatalf("无 run 时不得虚构 finish/其它运行按钮：%+v", v2.Buttons)
		}
	})
}

// TestP54FinishRunActionSendsExactCommandAndRefreshes 验证默认动作接线与 RunAction 提交精确
// finish-run{SessionID, Fields:runId}；UI 不本地改状态（applyFinish=false 仍 idle/可结束），只有 Engine
// 刷新后视图才变 completed/禁用；再点击禁用按钮不发命令并留下真实提示。
func TestP54FinishRunActionSendsExactCommandAndRefreshes(t *testing.T) {
	fake := newM3FinishRunFake(m3FinishRunEligible("run-1"))
	c := NewM3Controller(fake)
	actions := defaultM3Actions(c, M3Actions{})
	want := Command{Kind: "finish-run", SessionID: "s1", Fields: map[string]string{"runId": "run-1"}}
	before := fake.Projection()

	actions.RunAction(DetailActionFinish)
	cmds := fake.commands()
	if len(cmds) != 1 || !reflect.DeepEqual(cmds[0], want) {
		t.Fatalf("默认动作必须提交恰好一条精确 finish-run 命令：got=%+v want=%+v", cmds, want)
	}
	if got := fake.Projection(); !reflect.DeepEqual(before, got) {
		t.Fatalf("仅发命令、引擎未应用时不得改投影：before=%+v after=%+v", before, got)
	}
	v := c.View()
	active := m3FinishRunActive(v)
	if active == nil || active.Run.Status != "idle" || !active.Run.CanFinish {
		t.Fatalf("未收到 Engine 刷新前不得本地伪完成：%+v", active)
	}
	if v.Notice != "" {
		t.Fatalf("成功提交后不应残留错误提示：%q", v.Notice)
	}
	if btn, ok := detailActionButton(v.Buttons, DetailActionFinish); !ok || btn.Disabled {
		t.Fatalf("命令刚提交但 Engine 尚未刷新时应保持可结束按钮（等待刷新）：%+v ok=%v", btn, ok)
	}

	fake.setApplyFinish(true)
	if err := c.RunAction(DetailActionFinish); err != nil {
		t.Fatalf("RunAction(finish) 成功路径返回错误：%v", err)
	}
	cmds = fake.commands()
	if len(cmds) != 2 || !reflect.DeepEqual(cmds[1], want) {
		t.Fatalf("第二次显式点击应再提交同样的精确命令：%+v", cmds)
	}
	v = c.View()
	active = m3FinishRunActive(v)
	if active == nil {
		t.Fatal("完成后活动会话不应消失")
	}
	run := active.Run
	if run.Status != "completed" || run.CanFinish || !strings.Contains(run.FinishReason, "finished") {
		t.Fatalf("Engine 刷新后 run 应为 completed/不可再结束/含 finished 原因：%+v", run)
	}
	if v.Notice != "" {
		t.Fatalf("成功的 finish-run 不应留下错误提示：%q", v.Notice)
	}
	btn, ok := detailActionButton(v.Buttons, DetailActionFinish)
	if !ok || !btn.Disabled || !strings.Contains(btn.Reason, "本次运行已完成") {
		t.Fatalf("完成后应保留禁用按钮并显示原因：%+v ok=%v", btn, ok)
	}
	beforeDisabled := len(fake.commands())
	actions.RunAction(DetailActionFinish)
	if got := len(fake.commands()); got != beforeDisabled {
		t.Fatalf("禁用后的 finish 动作不得发送命令：before=%d after=%d", beforeDisabled, got)
	}
	v = c.View()
	if !strings.Contains(v.Notice, "按钮 finish 当前不可用") || !strings.Contains(v.Notice, "本次运行已完成") {
		t.Fatalf("禁用点击应留下含真实原因的提示：%q", v.Notice)
	}
}

// TestP54FinishRunFailureDisabledAndNoButtonZeroSideEffects 锁定失败、禁用、无按钮三条拒绝路径：
// 都不发成功命令/不改投影；失败尝试仅记录一次并原样保留底层错误；无按钮时给出明确“未发送”提示。
func TestP54FinishRunFailureDisabledAndNoButtonZeroSideEffects(t *testing.T) {
	t.Run("backend error", func(t *testing.T) {
		fail := errors.New("workbench: run run-1 当前不可结束：仍有排队步骤，未提交 run.finish")
		fake := newM3FinishRunFake(m3FinishRunEligible("run-1"))
		fake.failFinish = fail
		c := NewM3Controller(fake)
		before := fake.Projection()
		err := c.RunAction(DetailActionFinish)
		if !errors.Is(err, fail) {
			t.Fatalf("RunAction 应保留底层错误：got=%v want=%v", err, fail)
		}
		cmds := fake.commands()
		want := Command{Kind: "finish-run", SessionID: "s1", Fields: map[string]string{"runId": "run-1"}}
		if len(cmds) != 1 || !reflect.DeepEqual(cmds[0], want) {
			t.Fatalf("失败尝试只应提交一次该精确命令：%+v", cmds)
		}
		v := c.View()
		if !strings.Contains(v.Notice, "当前不可结束") || !strings.Contains(v.Notice, "run-1") {
			t.Fatalf("失败提示应保留真实原因与 runID：%q", v.Notice)
		}
		active := m3FinishRunActive(v)
		if active == nil || active.Run.Status != "idle" || !active.Run.CanFinish {
			t.Fatalf("失败后不得本地改状态：%+v", active)
		}
		if got := fake.Projection(); !reflect.DeepEqual(before, got) {
			t.Fatalf("失败的 finish-run 不得改投影：before=%+v after=%+v", before, got)
		}
	})

	t.Run("disabled direct call", func(t *testing.T) {
		reason := "仍有待回答的问题（pending questions），暂不能结束本次运行"
		fake := newM3FinishRunFake(&RunProjection{
			RunID: "run-1", Status: "idle", Model: "m", Driver: "d", DriverID: "d",
			CanFinish: false, FinishReason: reason,
		})
		c := NewM3Controller(fake)
		before := fake.Projection()
		err := c.RunAction(DetailActionFinish)
		if err == nil || !strings.Contains(err.Error(), "当前不可用") || !strings.Contains(err.Error(), reason) {
			t.Fatalf("禁用 finish 的直接 RUN 请求必须拒绝并含真实 Reason：%v", err)
		}
		if cmds := fake.commands(); len(cmds) != 0 {
			t.Fatalf("禁用按钮不得发命令：%+v", cmds)
		}
		v := c.View()
		if !strings.Contains(v.Notice, reason) {
			t.Fatalf("禁用拒绝应记录含原因提示：%q", v.Notice)
		}
		if got := fake.Projection(); !reflect.DeepEqual(before, got) {
			t.Fatalf("禁用调用不得改投影：before=%+v after=%+v", before, got)
		}
	})

	t.Run("no button zero values", func(t *testing.T) {
		fake := newM3FinishRunFake(&RunProjection{RunID: "run-1", Status: "idle", Model: "m", Driver: "d", DriverID: "d"})
		c := NewM3Controller(fake)
		before := fake.Projection()
		err := c.RunAction(DetailActionFinish)
		if err == nil || !strings.Contains(err.Error(), "当前没有可结束的运行") || !strings.Contains(err.Error(), "未发送完成命令") {
			t.Fatalf("无 finish 按钮时必须明确拒绝：%v", err)
		}
		if cmds := fake.commands(); len(cmds) != 0 {
			t.Fatalf("无 finish 按钮不得发命令：%+v", cmds)
		}
		if got := fake.Projection(); !reflect.DeepEqual(before, got) {
			t.Fatalf("无按钮拒绝不得改投影：before=%+v after=%+v", before, got)
		}
	})

	t.Run("no run", func(t *testing.T) {
		fake := newM3FinishRunFake(nil)
		c := NewM3Controller(fake)
		err := c.RunAction(DetailActionFinish)
		if err == nil || !strings.Contains(err.Error(), "未发送完成命令") {
			t.Fatalf("无 run 时必须明确拒绝：%v", err)
		}
		if cmds := fake.commands(); len(cmds) != 0 {
			t.Fatalf("无 run 不得发命令：%+v", cmds)
		}
	})
}

// TestP54FinishRunStaleViewAndSessionSwitchZeroCommand 锁定旧 View 守卫：快照后当前 run 切换、同一
// run 变为不可结束、活动会话切换、run 被移除或只剩 ChatRunID 时都必须零命令并留下含旧/新事实的提示。
func TestP54FinishRunStaleViewAndSessionSwitchZeroCommand(t *testing.T) {
	t.Run("run switched", func(t *testing.T) {
		fake := newM3FinishRunFake(m3FinishRunEligible("run-1"))
		c := NewM3Controller(fake)
		old := c.View()
		fake.setRun("s1", m3FinishRunEligible("run-2"))
		err := c.finishActiveRun(old)
		if err == nil || !strings.Contains(err.Error(), "当前 run 已变化") ||
			!strings.Contains(err.Error(), "run-1") || !strings.Contains(err.Error(), "run-2") {
			t.Fatalf("旧 run 视图必须因当前 run 已变化拒绝并含旧/新 ID：%v", err)
		}
		if cmds := fake.commands(); len(cmds) != 0 {
			t.Fatalf("run 已切换时不得发命令：%+v", cmds)
		}
		fresh := c.View()
		freshActive := m3FinishRunActive(fresh)
		if freshActive == nil || freshActive.Run.RunID != "run-2" ||
			!freshActive.Run.CanFinish || freshActive.Run.Status != "idle" {
			t.Fatalf("新 run 不应被旧 View 误结束：%+v", freshActive)
		}
		if !strings.Contains(fresh.Notice, "当前 run 已变化") {
			t.Fatalf("拒绝提示应保留：%q", fresh.Notice)
		}
	})

	t.Run("same run blocked after snapshot", func(t *testing.T) {
		reason := "仍有人工打回或续改待办（PendingManualRework），暂不能结束本次运行"
		fake := newM3FinishRunFake(m3FinishRunEligible("run-1"))
		c := NewM3Controller(fake)
		old := c.View()
		fake.setRun("s1", &RunProjection{
			RunID: "run-1", Status: "idle", Model: "m", Driver: "d", DriverID: "d",
			CanFinish: false, FinishReason: reason,
		})
		err := c.finishActiveRun(old)
		if err == nil || !strings.Contains(err.Error(), "run-1") || !strings.Contains(err.Error(), reason) ||
			!strings.Contains(err.Error(), "未发送完成命令") {
			t.Fatalf("同一 run 快照后可结束时变为阻断必须拒绝并含原因：%v", err)
		}
		if cmds := fake.commands(); len(cmds) != 0 {
			t.Fatalf("run 已不可结束时不得发命令：%+v", cmds)
		}
		fresh := c.View()
		freshActive := m3FinishRunActive(fresh)
		if freshActive == nil || freshActive.Run.CanFinish || freshActive.Run.FinishReason != reason {
			t.Fatalf("不可结束事实不得被覆盖：%+v", freshActive)
		}
	})

	t.Run("active session switched", func(t *testing.T) {
		fake := newM3FinishRunFake(m3FinishRunEligible("run-1"))
		c := NewM3Controller(fake)
		old := c.View()
		fake.setActive("s2")
		fake.setRun("s2", m3FinishRunEligible("run-2"))
		err := c.finishActiveRun(old)
		if err == nil || !strings.Contains(err.Error(), "活动会话已变化") ||
			!strings.Contains(err.Error(), "s1") || !strings.Contains(err.Error(), "s2") {
			t.Fatalf("活动会话切换后旧 View 必须拒绝并含新旧会话：%v", err)
		}
		if cmds := fake.commands(); len(cmds) != 0 {
			t.Fatalf("活动会话切换后不得发命令：%+v", cmds)
		}
		fresh := c.View()
		freshActive := m3FinishRunActive(fresh)
		if fresh.ActiveSessionID != "s2" || freshActive == nil ||
			freshActive.Run.RunID != "run-2" || !freshActive.Run.CanFinish {
			t.Fatalf("新活动会话 run 不应被旧 View 误结束：%+v", freshActive)
		}
	})

	t.Run("run removed", func(t *testing.T) {
		fake := newM3FinishRunFake(m3FinishRunEligible("run-1"))
		c := NewM3Controller(fake)
		old := c.View()
		fake.setRun("s1", nil)
		err := c.finishActiveRun(old)
		if err == nil || !strings.Contains(err.Error(), "活动会话的运行已变化或不存在") ||
			!strings.Contains(err.Error(), "未发送完成命令") {
			t.Fatalf("run 被移除后旧 View 必须拒绝：%v", err)
		}
		if cmds := fake.commands(); len(cmds) != 0 {
			t.Fatalf("run 已移除时不得发命令：%+v", cmds)
		}
		fresh := c.View()
		freshActive := m3FinishRunActive(fresh)
		if freshActive == nil || freshActive.Run.Present {
			t.Fatalf("无 run 事实应保持：%+v", freshActive)
		}
	})

	t.Run("old view without run", func(t *testing.T) {
		fake := newM3FinishRunFake(nil)
		c := NewM3Controller(fake)
		old := c.View()
		if _, ok := detailActionButton(old.Buttons, DetailActionFinish); ok {
			t.Fatalf("前置：旧视图无 run 不应有 finish 按钮：%+v", old.Buttons)
		}
		fake.setRun("s1", m3FinishRunEligible("run-1"))
		err := c.finishActiveRun(old)
		if err == nil || !strings.Contains(err.Error(), "旧视图没有可结束的运行") ||
			!strings.Contains(err.Error(), "未发送完成命令") {
			t.Fatalf("旧视图无 run 时不得结束后来的新 run：%v", err)
		}
		if cmds := fake.commands(); len(cmds) != 0 {
			t.Fatalf("旧视图无 run 时不得发命令：%+v", cmds)
		}
		fresh := c.View()
		if freshActive := m3FinishRunActive(fresh); freshActive == nil || freshActive.Run.RunID != "run-1" || !freshActive.Run.CanFinish {
			t.Fatalf("后来的新 run 不应被无 run 的旧视图误结束：%+v", freshActive)
		}
	})

	t.Run("chat run id fallback", func(t *testing.T) {
		fake := newM3FinishRunFake(m3FinishRunEligible("run-1"))
		c := NewM3Controller(fake)
		stale := c.View()
		stale.Sessions = nil
		stale.ChatRunID = "run-old"
		fake.setRun("s1", m3FinishRunEligible("run-2"))
		err := c.finishActiveRun(stale)
		if err == nil || !strings.Contains(err.Error(), "当前 run 已变化") ||
			!strings.Contains(err.Error(), "run-old") || !strings.Contains(err.Error(), "run-2") {
			t.Fatalf("缺少会话快照时应以 ChatRunID 作为旧 run 拒绝：%v", err)
		}
		if cmds := fake.commands(); len(cmds) != 0 {
			t.Fatalf("旧 ChatRunID 不一致时不得发命令：%+v", cmds)
		}
	})
}

// TestP54FinishRunLocalEngineHiddenAndZeroCommand 验证真实 LocalEngine 零新字段时绝不显示假完成入口；
// 直接调用 RunAction(finish) 被明确拒绝、零状态变化；1024 真 Tester 文本中也无该入口。
func TestP54FinishRunLocalEngineHiddenAndZeroCommand(t *testing.T) {
	repo := initGitRepo(t)
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir(), ScopeGate: &recordingScopeGate{}})
	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	sid := eng.Projection().ActiveSessionID
	if sid == "" {
		t.Fatal("打开工作区后应有活动会话")
	}
	seedLocalRun(t, eng, sid, &RunProjection{
		RunID: "local-finish-run-1", Status: "idle", Model: "m", Driver: "d", DriverID: "d",
		Caps: agent.Caps{Resume: true},
	}, nil)
	c := NewM3Controller(eng)
	v := c.View()
	active := m3FinishRunActive(v)
	if active == nil || active.Run.RunID != "local-finish-run-1" {
		t.Fatalf("前置：活动会话应带本地 run：%+v", active)
	}
	if active.Run.CanFinish || active.Run.FinishReason != "" {
		t.Fatalf("LocalEngine 新字段必须保持零值：%+v", active.Run)
	}
	if _, ok := detailActionButton(v.Buttons, DetailActionFinish); ok {
		t.Fatalf("LocalEngine 不得显示“完成本次运行”入口：%+v", v.Buttons)
	}
	before := eng.Projection()
	err := c.RunAction(DetailActionFinish)
	if err == nil || !strings.Contains(err.Error(), "未发送完成命令") {
		t.Fatalf("LocalEngine 直接 finish 动作必须明确拒绝：%v", err)
	}
	if after := eng.Projection(); !reflect.DeepEqual(before, after) {
		t.Fatalf("LocalEngine 拒绝 finish 后投影必须不变：\nbefore=%+v\nafter=%+v", before, after)
	}
	if v2 := c.View(); !strings.Contains(v2.Notice, "当前没有可结束的运行") {
		t.Fatalf("LocalEngine 拒绝完成应留下明确提示：%q", v2.Notice)
	}

	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	if tt.HasText("完成本次运行") {
		t.Fatalf("1024 真 Tester 中 LocalEngine 不应出现完成本次运行：texts=%v", tt.Texts())
	}
	for _, label := range []string{"发送", "取消运行", "新建会话"} {
		rect, ok := tt.Find(label)
		if !ok || rect.X < 0 || rect.Y < 0 || rect.X+rect.W > 1024 || rect.Y+rect.H > 768 {
			t.Fatalf("LocalEngine 1024 下旧控件 %q 必须仍在窗口内：ok=%v rect=%+v", label, ok, rect)
		}
	}
}

func assertFinishFooter1024(t *testing.T, tt *myui.Tester, stage string) {
	t.Helper()
	const windowWidth, windowHeight = 1024, 768
	send, ok := tt.Find("发送")
	if !ok {
		t.Fatalf("%s：找不到底部“发送”按钮", stage)
	}
	gap := windowHeight - (send.Y + send.H)
	if gap < 0 || gap > 60 {
		t.Fatalf("%s：“发送”未贴底：rect=%+v 窗口高 %d 距底 %.1fpx", stage, send, windowHeight, gap)
	}
	for _, label := range []string{"发送", "取消运行", "新建会话"} {
		rect, ok := tt.Find(label)
		if !ok || rect.X < 0 || rect.Y < 0 || rect.X+rect.W > windowWidth || rect.Y+rect.H > windowHeight {
			t.Fatalf("%s：旧控件 %q 必须仍在 1024×768 窗口内可点：ok=%v rect=%+v", stage, label, ok, rect)
		}
	}
}

func assertFinishButtonInWindow1024(t *testing.T, tt *myui.Tester, stage string) myui.Rect {
	t.Helper()
	rect, ok := tt.Find("完成本次运行")
	if !ok || rect.X < 0 || rect.Y < 0 || rect.X+rect.W > 1024 || rect.Y+rect.H > 768 {
		t.Fatalf("%s：“完成本次运行”必须在 1024×768 窗口内可点：ok=%v rect=%+v texts=%v", stage, ok, rect, tt.Texts())
	}
	return rect
}

// TestP54FinishRunTester1024EligibleClickAndDisabledAfterwards 在真实 MyGo Tester 1024×768 中点击可用的
// “完成本次运行”：仅发一条精确命令；刷新后显示 completed/禁用按钮/真实原因，且 footer 仍贴底、旧控件
// 可达、再次点击不发命令。
func TestP54FinishRunTester1024EligibleClickAndDisabledAfterwards(t *testing.T) {
	fake := newM3FinishRunFake(m3FinishRunEligible("run-1"))
	fake.setApplyFinish(true)
	c := NewM3Controller(fake)
	rev := myui.NewSignal(0)
	actions := defaultM3Actions(c, M3Actions{})
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, actions, rev)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}

	if !tt.HasText("完成本次运行") {
		t.Fatalf("可结束 run 在 1024 下应显示完成按钮：texts=%v", tt.Texts())
	}
	assertFinishButtonInWindow1024(t, tt, "点击前")
	assertFinishFooter1024(t, tt, "点击前")
	if len(fake.commands()) != 0 {
		t.Fatalf("渲染不得发送任何命令：%+v", fake.commands())
	}
	if err := tt.Click("完成本次运行"); err != nil {
		t.Fatalf("点击可用的“完成本次运行”失败：%v texts=%v", err, tt.Texts())
	}
	cmds := fake.commands()
	want := Command{Kind: "finish-run", SessionID: "s1", Fields: map[string]string{"runId": "run-1"}}
	if len(cmds) != 1 || !reflect.DeepEqual(cmds[0], want) {
		t.Fatalf("Tester 点击应恰好提交一条精确 finish-run：got=%+v want=%+v", cmds, want)
	}
	v := c.View()
	active := m3FinishRunActive(v)
	if active == nil || active.Run.Status != "completed" ||
		active.Run.CanFinish || !strings.Contains(active.Run.FinishReason, "finished") {
		t.Fatalf("点击后刷新应显示 completed/禁用原因：%+v", active)
	}
	if v.Notice != "" {
		t.Fatalf("成功完成不应留下错误提示：%q", v.Notice)
	}
	bump()
	if !tt.HasText("完成本次运行禁用：本次运行已完成（finished），不能重复结束") {
		t.Fatalf("刷新后应显示禁用原因：texts=%v", tt.Texts())
	}
	assertFinishButtonInWindow1024(t, tt, "完成刷新后")
	assertFinishFooter1024(t, tt, "完成刷新后")

	before := len(fake.commands())
	_ = tt.Click("完成本次运行")
	bump()
	if got := len(fake.commands()); got != before {
		t.Fatalf("完成后按钮已禁用，再次点击不得发命令：before=%d after=%d", before, got)
	}
	assertFinishFooter1024(t, tt, "再次点击禁用按钮后")
}

// TestP54FinishRunTester1024DisabledShowsReasonAndZeroCommand 在 1024×768 中验证 running/阻断原因：
// finish 禁用并显示“完成本次运行禁用：<真实原因>”，点击不发命令，直接 RunAction 也仅记录原因；footer
// 贴底、旧控件仍可达。
func TestP54FinishRunTester1024DisabledShowsReasonAndZeroCommand(t *testing.T) {
	reason := "仍有排队、运行中或取消中的步骤（queued/running/cancelling），不能结束本次运行"
	fake := newM3FinishRunFake(&RunProjection{
		RunID: "run-1", Status: "running", Model: "m", Driver: "d", DriverID: "d",
		CanFinish: false, FinishReason: reason,
	})
	c := NewM3Controller(fake)
	rev := myui.NewSignal(0)
	actions := defaultM3Actions(c, M3Actions{})
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, actions, rev)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()

	assertFinishButtonInWindow1024(t, tt, "运行中禁用态")
	assertFinishFooter1024(t, tt, "运行中禁用态")
	if !tt.HasText("完成本次运行") || !tt.HasText("完成本次运行禁用："+reason) {
		t.Fatalf("运行中应显示完成按钮及真实禁用原因：texts=%v", tt.Texts())
	}
	_ = tt.Click("完成本次运行")
	tt.Frame()
	if cmds := fake.commands(); len(cmds) != 0 {
		t.Fatalf("禁用的完成按钮点击不得发送命令：%+v", cmds)
	}
	actions.RunAction(DetailActionFinish)
	if got := len(fake.commands()); got != 0 {
		t.Fatalf("禁用态经默认动作也不得发命令：%+v", fake.commands())
	}
	if v := c.View(); !strings.Contains(v.Notice, "当前不可用") || !strings.Contains(v.Notice, reason) {
		t.Fatalf("禁用态应记录真实原因提示：%q", v.Notice)
	}
	v := c.View()
	if active := m3FinishRunActive(v); active == nil || active.Run.Status != "running" {
		t.Fatalf("禁用 finish 不得改运行状态：%+v", active)
	}
	assertFinishFooter1024(t, tt, "禁用态拒绝后")
}
