package ui

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestM3WorkspaceGroupsKeepOrderGroupSessionsAndOrphans 固化左侧工作区/会话栏的纯分组契约：
// 工作区按 M1 投影顺序出现（空工作区也保留），会话按 Dir 归组且保持投影顺序；只存在于会话投影的
// 目录追加在末尾，空 Dir 的会话归入“未关联工作区”，任何会话都不能在侧栏消失。
func TestM3WorkspaceGroupsKeepOrderGroupSessionsAndOrphans(t *testing.T) {
	workspaces := []string{`E:\repo-a`, `E:\repo-b`, `E:\repo-empty`}
	sessions := []SessionView{
		{ID: "a-draft", Dir: `E:\repo-a`},
		{ID: "orphan-1", Dir: `E:\repo-orphan`},
		{ID: "b-frozen", Dir: `E:\repo-b`, Frozen: true},
		{ID: "a-closed", Dir: `E:\repo-a`, Closed: true},
		{ID: "no-dir"},
		{ID: "orphan-2", Dir: `E:\repo-orphan`},
	}
	got := m3BuildWorkspaceGroups(workspaces, sessions, `E:\repo-b`)

	wantPaths := []string{`E:\repo-a`, `E:\repo-b`, `E:\repo-empty`, `E:\repo-orphan`, ""}
	wantNames := []string{"repo-a", "repo-b", "repo-empty", "repo-orphan", "未关联工作区"}
	wantActive := []bool{false, true, false, false, false}
	wantSessions := [][]string{
		{"a-draft", "a-closed"},
		{"b-frozen"},
		{},
		{"orphan-1", "orphan-2"},
		{"no-dir"},
	}
	if len(got) != len(wantPaths) {
		t.Fatalf("工作区分组数量=%d，期望 %d：%+v", len(got), len(wantPaths), got)
	}
	for i, g := range got {
		if g.Path != wantPaths[i] || g.Name != wantNames[i] || g.Active != wantActive[i] {
			t.Fatalf("分组 %d 元数据不符：got=%+v wantPath=%q wantName=%q wantActive=%v", i, g, wantPaths[i], wantNames[i], wantActive[i])
		}
		ids := make([]string, len(g.Sessions))
		for j, s := range g.Sessions {
			ids[j] = s.ID
		}
		if !reflect.DeepEqual(ids, wantSessions[i]) {
			t.Fatalf("分组 %q 的会话顺序不符：got=%v want=%v", g.Path, ids, wantSessions[i])
		}
	}

	// 分组持有独立值副本：改副本不得污染原始投影切片或同组源会话值。
	got[0].Sessions[0].ID = "MUTATED"
	if sessions[0].ID != "a-draft" || got[0].Sessions[1].ID != "a-closed" {
		t.Fatalf("修改分组会话副本不应影响源投影/同组其它会话：source=%q group=%+v", sessions[0].ID, got[0].Sessions)
	}
}

// m3WorkspaceSidebarFake 在 m3FakeEngine 上模拟后端的 new-session：记录命令并向投影追加未启动草稿、
// 把 ActiveSessionID 切到新草稿；其它命令沿用基础 fake。用于验证侧栏分组/“新建会话”动作的完整回读。
type m3WorkspaceSidebarFake struct {
	*m3FakeEngine
	next int
}

func (f *m3WorkspaceSidebarFake) Submit(cmd Command) error {
	if err := f.m3FakeEngine.Submit(cmd); err != nil {
		return err
	}
	if cmd.Kind == "new-session" {
		f.next++
		id := fmt.Sprintf("new-%d", f.next)
		f.proj.Sessions = append(f.proj.Sessions, SessionProjection{ID: id, Dir: cmd.Workspace, DefaultRole: "analyst"})
		f.proj.ActiveSessionID = id
	}
	return nil
}

func newM3WorkspaceSidebarFake() *m3WorkspaceSidebarFake {
	return &m3WorkspaceSidebarFake{m3FakeEngine: &m3FakeEngine{proj: Projection{
		Workspaces:      []string{`E:\repo-a`, `E:\repo-b`},
		ActiveSessionID: "s1",
		Sessions: []SessionProjection{
			{
				ID: "s1", Dir: `E:\repo-a`, Frozen: true, DefaultRole: "analyst",
				Run: &RunProjection{RunID: "run-1", Status: "running"},
			},
			{ID: "s2", Dir: `E:\repo-b`, DefaultRole: "analyst"},
		},
	}}}
}

// TestM3NewSessionInWorkspaceViaActionAndView 验证默认 M3 动作的 NewSessionInWorkspace 会向 Engine
// 发送带显式 Workspace 的 new-session（不是沿用当前活动会话目录），并且新草稿在回读投影中归入对应
// 工作区分组、成为 active，同时清空旧会话遗留的 run/详情显示；失败时保留当前会话并显示真实提示。
func TestM3NewSessionInWorkspaceViaActionAndView(t *testing.T) {
	eng := newM3WorkspaceSidebarFake()
	c := NewM3Controller(eng)
	before := c.View()
	if before.ActiveSessionID != "s1" || before.Workspace != `E:\repo-a` || before.ChatRunID != "run-1" {
		t.Fatalf("前置活动会话/run 不符：active=%q workspace=%q chatRun=%q", before.ActiveSessionID, before.Workspace, before.ChatRunID)
	}
	if len(before.WorkspaceGroups) != 2 || before.WorkspaceGroups[0].Path != `E:\repo-a` || !before.WorkspaceGroups[0].Active ||
		before.WorkspaceGroups[1].Path != `E:\repo-b` || before.WorkspaceGroups[1].Active {
		t.Fatalf("M3View 应按工作区投影暴露分组与当前标记：%+v", before.WorkspaceGroups)
	}

	actions := defaultM3Actions(c, M3Actions{})
	if actions.NewSessionInWorkspace == nil {
		t.Fatal("defaultM3Actions 必须接线侧栏的 NewSessionInWorkspace")
	}
	actions.NewSessionInWorkspace(`E:\repo-b`)

	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "new-session" || eng.cmds[0].Workspace != `E:\repo-b` {
		t.Fatalf("新建会话必须发送显式工作区 new-session 且只发一条：%+v", eng.cmds)
	}
	after := c.View()
	if after.ActiveSessionID != "new-1" || after.Workspace != `E:\repo-b` || after.Frozen {
		t.Fatalf("新草稿应成为活动会话且归属显式工作区：active=%q workspace=%q frozen=%v", after.ActiveSessionID, after.Workspace, after.Frozen)
	}
	if after.ChatRunID != "" || after.DetailOpen || after.Notice != "" {
		t.Fatalf("新建成功后不得残留旧会话 run/详情/错误提示：chat=%q detail=%v notice=%q", after.ChatRunID, after.DetailOpen, after.Notice)
	}
	if len(after.WorkspaceGroups) != 2 {
		t.Fatalf("回读仍应有两个工作区分组：%+v", after.WorkspaceGroups)
	}
	groupA, groupB := after.WorkspaceGroups[0], after.WorkspaceGroups[1]
	if groupA.Active || groupB.Active != true || len(groupB.Sessions) != 2 ||
		groupB.Sessions[0].ID != "s2" || groupB.Sessions[1].ID != "new-1" ||
		len(groupA.Sessions) != 1 || groupA.Sessions[0].ID != "s1" {
		t.Fatalf("新草稿应归入 repo-b 分组且成为当前工作区，repo-a 保持原有会话：A=%+v B=%+v", groupA, groupB)
	}

	// Engine 拒绝（如目录不可用）：不本地重置当前会话/旧 run，记录真实错误提示，不增发命令。
	sentinel := errors.New("目录不是 Git 工作区")
	eng.fail = sentinel
	err := c.NewSessionInWorkspace(`E:\repo-b`)
	if err == nil || !errors.Is(err, sentinel) {
		t.Fatalf("后端拒绝应向上返回真实错误：%v", err)
	}
	if len(eng.cmds) != 1 {
		t.Fatalf("失败不得发送新命令：%+v", eng.cmds)
	}
	failed := c.View()
	if failed.ActiveSessionID != "new-1" || failed.ChatRunID != "" || !strings.Contains(failed.Notice, sentinel.Error()) {
		t.Fatalf("失败应保留当前会话并显示真实提示：active=%q chat=%q notice=%q", failed.ActiveSessionID, failed.ChatRunID, failed.Notice)
	}

	// 本地先切到另一个已有会话（stale selected）后再显式新建：Workspace 仍由参数决定，成功后清
	// selected 使后端报告的新草稿成为活动会话，不被先前会话选择覆盖。
	eng.fail = nil
	if err := c.SelectSession("s2"); err != nil {
		t.Fatalf("前置：切到 s2 失败：%v", err)
	}
	if got := c.View(); got.ActiveSessionID != "s2" || got.Workspace != `E:\repo-b` {
		t.Fatalf("前置：应已本地切到 s2：active=%q workspace=%q", got.ActiveSessionID, got.Workspace)
	}
	if err := c.NewSessionInWorkspace(`E:\repo-b`); err != nil {
		t.Fatalf("选定旧会话后显式新建仍应成功：%v", err)
	}
	if len(eng.cmds) != 2 || eng.cmds[1].Kind != "new-session" || eng.cmds[1].Workspace != `E:\repo-b` {
		t.Fatalf("显式新建仍应发送独立 new-session（不被 s2 选择覆盖）：%+v", eng.cmds)
	}
	if got := c.View(); got.ActiveSessionID != "new-2" || got.Workspace != `E:\repo-b` || got.Notice != "" {
		t.Fatalf("成功后应切到后端报告的新草稿并清旧选择：active=%q workspace=%q notice=%q", got.ActiveSessionID, got.Workspace, got.Notice)
	}

	// 空目录在 UI 边界被拒绝，不发 new-session（避免后端按当前活动会话目录兜底）。
	err = c.NewSessionInWorkspace("  ")
	if !errors.Is(err, ErrNoSession) {
		t.Fatalf("空工作区应返回 ErrNoSession：%v", err)
	}
	if len(eng.cmds) != 2 {
		t.Fatalf("空工作区不得发送命令：%+v", eng.cmds)
	}
}

// TestM3NewSessionInWorkspaceFailurePreservesNonEmptyChatAndDetail 验证新建失败时不会清掉旧会话
// 已经存在的聊天消息、成员详情、run 绑定与草稿（不是只保留 active ID）；失败应真实提示且零命令落账。
func TestM3NewSessionInWorkspaceFailurePreservesNonEmptyChatAndDetail(t *testing.T) {
	eng := newM3WorkspaceSidebarFake()
	c := NewM3Controller(eng)
	c.SetMessages([]Message{{
		ID: "old-msg", RunID: "run-1", Author: "analyst.a1", Role: "analyst", Kind: "spec",
		Summary: "旧消息摘要", Body: "旧会话完整消息", Refs: []string{"step-a1"},
	}})
	c.SetDraftInput("旧会话草稿")
	c.OpenMember("analyst.a1")
	before := c.View()
	if before.ActiveSessionID != "s1" || !before.DetailOpen || before.ChatRunID != "run-1" ||
		len(before.Bubbles) != 1 || before.Bubbles[0].Message.ID != "old-msg" || before.DraftInput != "旧会话草稿" {
		t.Fatalf("前置：旧会话应有非空聊天/详情/run/草稿：active=%q detail=%v chat=%q bubbles=%+v draft=%q",
			before.ActiveSessionID, before.DetailOpen, before.ChatRunID, before.Bubbles, before.DraftInput)
	}

	sentinel := errors.New("新会话被后端拒绝")
	eng.fail = sentinel
	err := c.NewSessionInWorkspace(`E:\repo-b`)
	if err == nil || !errors.Is(err, sentinel) {
		t.Fatalf("失败应返回后端真实错误：%v", err)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("失败调用不得向 Engine 落账命令：%+v", eng.cmds)
	}
	after := c.View()
	if after.ActiveSessionID != "s1" || after.Workspace != `E:\repo-a` || !after.DetailOpen || after.ChatRunID != "run-1" ||
		len(after.Bubbles) != 1 || after.Bubbles[0].Message.ID != "old-msg" ||
		after.Bubbles[0].BodyText != before.Bubbles[0].BodyText || after.DraftInput != "旧会话草稿" {
		t.Fatalf("失败必须完整保留旧会话的非空聊天/详情/run/草稿：%+v", after)
	}
	if !strings.Contains(after.Notice, sentinel.Error()) {
		t.Fatalf("失败必须在 Notice 中显示真实错误：%q", after.Notice)
	}
}

// TestM3RootSidebarShowsWorkspacesAndCreatesSessionInGroup 使用 MyGo Tester 在真实桌面尺寸下渲染
// M3 根视图：左栏显示工作区分组/路径/会话，右栏群聊与 footer 保留；点击侧栏“新建会话”真的通过
// 默认动作在对应工作区创建草稿并刷新活动会话，不是只做本地展示。
func TestM3RootSidebarShowsWorkspacesAndCreatesSessionInGroup(t *testing.T) {
	eng := newM3WorkspaceSidebarFake()
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()

	texts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"工作区", "打开工作区", `E:\repo-a`, `E:\repo-b`, "repo-a", "repo-b", "s1·已冻结·running", "s2·草稿"} {
		if !strings.Contains(texts, want) {
			t.Fatalf("M3 根视图侧栏应显示 %q；texts=%s", want, texts)
		}
	}
	if _, ok := tt.Find("发送"); !ok {
		t.Fatal("加入左侧栏后右侧底部发送面板仍应存在")
	}
	if _, ok := tt.Find("新建会话"); !ok {
		t.Fatal("侧栏应提供工作区下的“新建会话”按钮")
	}
	if err := tt.Click("新建会话"); err != nil {
		t.Fatalf("点击侧栏“新建会话”失败：%v", err)
	}
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()

	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "new-session" || eng.cmds[0].Workspace != `E:\repo-a` {
		t.Fatalf("首组“新建会话”应发送该组工作区（repo-a）的 new-session：%+v", eng.cmds)
	}
	v := c.View()
	if v.ActiveSessionID != "new-1" || v.Workspace != `E:\repo-a` {
		t.Fatalf("点击后新草稿应在 repo-a 成为活动会话：active=%q workspace=%q", v.ActiveSessionID, v.Workspace)
	}
	if len(v.WorkspaceGroups) != 2 || len(v.WorkspaceGroups[0].Sessions) != 2 ||
		v.WorkspaceGroups[0].Sessions[1].ID != "new-1" || !v.WorkspaceGroups[0].Active || v.WorkspaceGroups[1].Active {
		t.Fatalf("新草稿应追加回 repo-a 分组：%+v", v.WorkspaceGroups)
	}

	// 点击侧栏里另一个工作区的已有会话只能本地切换（零新增命令），活动标记随会话所在工作区移动。
	if err := tt.Click("s2·草稿"); err != nil {
		t.Fatalf("点击侧栏已有会话 s2 失败：%v", err)
	}
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()
	if len(eng.cmds) != 1 {
		t.Fatalf("点击已有会话只应本地切换，不得新增 Engine 命令：%+v", eng.cmds)
	}
	sw := c.View()
	if sw.ActiveSessionID != "s2" || sw.Workspace != `E:\repo-b` || len(sw.WorkspaceGroups) != 2 ||
		sw.WorkspaceGroups[0].Active || !sw.WorkspaceGroups[1].Active {
		t.Fatalf("点击已有会话后应切到 s2，并把当前工作区标记移到 repo-b：active=%q workspace=%q groups=%+v",
			sw.ActiveSessionID, sw.Workspace, sw.WorkspaceGroups)
	}
}

// TestM3RootSidebarNarrowWindowKeepsControlsReachable 在 1024×768 桌面尺寸下验证侧栏与右侧聊天
// 仍并排可用：工作区/新建会话入口与底部发送按钮均可见，且点击首组“新建会话”仍走显式工作区命令。
func TestM3RootSidebarNarrowWindowKeepsControlsReachable(t *testing.T) {
	eng := newM3WorkspaceSidebarFake()
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()

	for _, label := range []string{"工作区", "打开工作区", "新建会话", "发送"} {
		rect, ok := tt.Find(label)
		if !ok {
			t.Fatalf("1024×768 下应能显示 %q：texts=%v", label, tt.Texts())
		}
		if rect.X < 0 || rect.Y < 0 || rect.X+rect.W > 1024 || rect.Y+rect.H > 768 {
			t.Fatalf("1024×768 下 %q 超出窗口：%+v", label, rect)
		}
	}
	send, _ := tt.Find("发送")
	if gap := 768 - (send.Y + send.H); gap < 0 || gap > 60 {
		t.Fatalf("1024×768 下发送面板应贴底：发送 rect=%+v，gap=%.1fpx", send, gap)
	}
	if err := tt.Click("新建会话"); err != nil {
		t.Fatalf("1024×768 下点击“新建会话”失败：%v", err)
	}
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "new-session" || eng.cmds[0].Workspace != `E:\repo-a` {
		t.Fatalf("窄窗点击应发送首组工作区 new-session：%+v", eng.cmds)
	}
	if v := c.View(); v.ActiveSessionID != "new-1" || v.Workspace != `E:\repo-a` {
		t.Fatalf("窄窗点击后新草稿应归属 repo-a：active=%q workspace=%q", v.ActiveSessionID, v.Workspace)
	}
}
