package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

func TestConsoleShellTopbarShowsBrandWorkspaceBackendAndRunState(t *testing.T) {
	v := M3View{Workspace: `C:\repo\coagents`, BackendKind: "engine", Running: true}
	tt := myui.NewTester(func() {
		renderConsoleTopbar(func() M3View { return v })
	}, 1584, 80)
	defer tt.Close()
	tt.Frame()
	texts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"Coagents", "智能体任务控制台", "工作区：coagents", "Engine 后端", "运行中"} {
		if !strings.Contains(texts, want) {
			t.Fatalf("深色顶栏缺少 %q；texts=%v", want, tt.Texts())
		}
	}

	// 未知后端（旧调用/测试 fake）不得冒充真实 LocalEngine。
	unknown := myui.NewTester(func() {
		renderConsoleTopbar(func() M3View { return M3View{} })
	}, 400, 80)
	defer unknown.Close()
	unknown.Frame()
	unknownTexts := strings.Join(unknown.Texts(), "\n")
	if !strings.Contains(unknownTexts, "后端未识别") || strings.Contains(unknownTexts, "本地只读") {
		t.Fatalf("未知后端标签不诚实：texts=%v", unknown.Texts())
	}
}

func TestConsoleSidebarDarkShellKeepsWorkspaceActionsAndSessions(t *testing.T) {
	v := M3View{
		Workspace: `C:\repo\coagents`, ActiveSessionID: "ws-1",
		WorkspaceGroups: []WorkspaceGroupView{{
			Path: `C:\repo\coagents`, Name: "coagents", Active: true,
			Sessions: []SessionView{{ID: "ws-1", Frozen: true, Run: RunView{Present: true, Status: "running"}}},
		}},
	}
	var opened, selected, created string
	actions := M3Actions{
		OpenWorkspace:         func(path string) { opened = path },
		SelectSession:         func(id string) { selected = id },
		NewSessionInWorkspace: func(path string) { created = path },
	}
	tt := myui.NewTester(func() {
		repoSig := myui.NewSignal(v.Workspace)
		renderM3WorkspaceSidebar(actions, repoSig, func() M3View { return v })
	}, 320, 640)
	defer tt.Close()
	tt.Frame()
	texts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"工作区", "coagents", "当前工作区", "ws-1", "新建会话"} {
		if !strings.Contains(texts, want) {
			t.Fatalf("深色侧栏缺少 %q；texts=%v", want, tt.Texts())
		}
	}
	// 深色换肤不得改变既有动作接线。
	if err := tt.Click(m3SessionLabel(v.WorkspaceGroups[0].Sessions[0])); err != nil || selected != "ws-1" {
		t.Fatalf("点击会话应调用 SelectSession(ws-1)：err=%v selected=%q", err, selected)
	}
	if err := tt.Click("新建会话"); err != nil || created != v.Workspace {
		t.Fatalf("新建会话应调用 NewSessionInWorkspace(%q)：err=%v created=%q", v.Workspace, err, created)
	}
	if err := tt.Click("打开工作区"); err != nil || opened != v.Workspace {
		t.Fatalf("打开工作区应提交当前输入路径 %q：err=%v opened=%q", v.Workspace, err, opened)
	}
}

// TestConsoleRuleFieldsKeepLabelsHorizontal 固化本次截图中规则表单的核心回归：字段标签必须在
// 控件上方单行展示并与控件同宽，不能再被 Row 挤压成单字竖排；同时沿用真实 M3 根视图与动作装配。
func TestConsoleRuleFieldsKeepLabelsHorizontal(t *testing.T) {
	_, c := newM3CLIInventoryTestController(DiscoveryProjection{})
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, M3Actions{}, nil)
	}, 1280, 800)
	defer tt.Close()
	tt.Frame()

	rects := make(map[string]myui.Rect, 3)
	for _, label := range []string{"默认角色", "模型", "默认 agent（实例）"} {
		rect, ok := tt.Find(label)
		if !ok {
			t.Fatalf("规则表单缺少字段标签 %q；texts=%v", label, tt.Texts())
		}
		if rect.H > 30 || rect.W < rect.H {
			t.Fatalf("字段标签 %q 不应竖排换行：rect=%+v", label, rect)
		}
		rects[label] = rect
	}
	if rects["默认角色"].Y != rects["模型"].Y || rects["模型"].Y != rects["默认 agent（实例）"].Y {
		t.Fatalf("1280 宽窗下三个规则字段应在同一行：%+v", rects)
	}
}

// TestConsoleComposerShowsRunningHintWhileRunActive 固化 Round108 审核 I-1：输入坞改紧凑时不得丢掉
// 运行态真实提示。TextArea 的 placeholder 构建期绑定 initial，因此 idle→running→idle 必须由动态
// 提示行如实反映；同时运行中提交仍被既有控制器拒绝、草稿保留，不能出现“提示可发、提交被拒”矛盾。
func TestConsoleComposerShowsRunningHintWhileRunActive(t *testing.T) {
	fake := newM3FinishRunFake(nil)
	c := NewM3Controller(fake)
	rev := myui.NewSignal(0)
	actions := defaultM3Actions(c, M3Actions{})
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, actions, rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	const runningHint = "任务进行中，暂不支持追加排队；请等本轮结束后发送"
	if v := c.View(); v.Running || v.Layout.InputPlaceholder == runningHint {
		t.Fatalf("前置应为空闲态：running=%v placeholder=%q", v.Running, v.Layout.InputPlaceholder)
	}
	if tt.HasText(runningHint) {
		t.Fatalf("空闲态不应显示运行中提示：texts=%v", tt.Texts())
	}

	fake.setRun("s1", &RunProjection{RunID: "run-1", Status: "running", Model: "m", Driver: "dsh-native", DriverID: "dsh-native"})
	bump()
	if v := c.View(); !v.Running || v.Layout.InputPlaceholder != runningHint {
		t.Fatalf("运行态视图应给出真实运行中提示：running=%v placeholder=%q", v.Running, v.Layout.InputPlaceholder)
	}
	if _, ok := tt.Find(runningHint); !ok {
		t.Fatalf("运行态输入坞应可见真实提示 %q；texts=%v", runningHint, tt.Texts())
	}

	const draft = "运行中追加的指令"
	c.SetDraftInput(draft)
	if actions.SubmitInput(draft) {
		t.Fatal("运行中追加不应被本地接受（尚未接线）")
	}
	bump()
	if c.View().DraftInput != draft {
		t.Fatalf("运行中提交被拒后应保留草稿：%q", c.View().DraftInput)
	}
	if !tt.HasText("任务仍在运行，运行中追加/排队投递尚未接线，未提交；草稿已保留，请等本轮结束后发送") {
		t.Fatalf("运行中提交应显示既有拒绝原因；texts=%v", tt.Texts())
	}

	fake.setRun("s1", nil)
	bump()
	if tt.HasText(runningHint) {
		t.Fatalf("运行结束后不应残留运行中提示：texts=%v", tt.Texts())
	}
	if got := c.View().Layout.InputPlaceholder; got != idlePlaceholder {
		t.Fatalf("运行结束后布局提示应回到空闲文案：got=%q", got)
	}
}
