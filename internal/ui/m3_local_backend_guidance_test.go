package ui

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

func p56Projection(kind string) Projection {
	p := p7UIProjection(kind == "engine")
	p.BackendKind = kind
	p.ActiveSessionID = "s1"
	p.Workspaces = []string{`E:\Work Space\repo`, `E:\repo2`}
	p.Sessions[0].Dir = `E:\Work Space\repo`
	return p
}

func p56WithoutNotice(v M3View) M3View {
	v.Notice = ""
	return v
}

func p56WantCopiedNotice(cmd string) string {
	return fmt.Sprintf("已复制 engine 启动命令（%d 字节）：请退出本窗口后在终端运行。", len(cmd))
}

func p56AssertRectInWindow(t *testing.T, tt *myui.Tester, text string) myui.Rect {
	t.Helper()
	r, ok := tt.Find(text)
	if !ok || r.X < 0 || r.Y < 0 || r.X+r.W > 1024 || r.Y+r.H > 768 {
		t.Fatalf("%q 必须可见且在 1024×768 窗口内：ok=%v rect=%+v texts=%v", text, ok, r, tt.Texts())
	}
	return r
}

// TestP56EngineLaunchCommandHelperRules 锁定 m3EngineLaunchCommand 的精确输出与安全回退规则：
// 仅 local 返回；基础命令固定；非空路径原样放入双引号（保空格/反斜杠、不 Clean/不 trim 输出）；
// 空白路径回退基础命令；含双引号/CR/LF 回退基础命令不输出坏命令；engine/未知/空 kind 返回空。
func TestP56EngineLaunchCommandHelperRules(t *testing.T) {
	cases := []struct {
		name      string
		kind      string
		workspace string
		want      string
	}{
		{
			name: "local prescribes engine backend with quoted spaced workspace",
			kind: "local", workspace: `E:\My Work Space\repo`,
			want: `coagents -backend engine -dir "E:\My Work Space\repo"`,
		},
		{
			name: "local preserves backslashes and trailing slash without clean",
			kind: "local", workspace: `\\server\share\repo\`,
			want: `coagents -backend engine -dir "\\server\share\repo\"`,
		},
		{
			name: "local preserves leading and trailing spaces without trim",
			kind: "local", workspace: "  E:\\My Repo\\  ",
			want: `coagents -backend engine -dir "  E:\My Repo\  "`,
		},
		{name: "local empty workspace uses base command", kind: "local", workspace: "", want: m3EngineLaunchBaseCommand},
		{name: "local whitespace workspace uses base command", kind: "local", workspace: " \t ", want: m3EngineLaunchBaseCommand},
		{name: "local double quote falls back safely", kind: "local", workspace: `E:\repo "quoted"`, want: m3EngineLaunchBaseCommand},
		{name: "local LF falls back safely", kind: "local", workspace: "E:\\repo\nsecond", want: m3EngineLaunchBaseCommand},
		{name: "local CR falls back safely", kind: "local", workspace: "E:\\repo\rsecond", want: m3EngineLaunchBaseCommand},
		{name: "engine kind has no launch command", kind: "engine", workspace: `E:\repo`, want: ""},
		{name: "unknown empty kind has no launch command", kind: "", workspace: `E:\repo`, want: ""},
		{name: "unknown other kind has no launch command", kind: "other", workspace: `E:\repo`, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := m3EngineLaunchCommand(M3View{BackendKind: tc.kind, Workspace: tc.workspace})
			if got != tc.want {
				t.Fatalf("m3EngineLaunchCommand(kind=%q workspace=%q)=%q，want %q", tc.kind, tc.workspace, got, tc.want)
			}
		})
	}
}

// TestP56BackendKindPropagation 验证只读 BackendKind 从 Projection 传播到 M1 View / M3 View：
// local/engine/空 原样复制且不产生任何命令；真实 LocalEngine.Projection 在返回副本置 local，不污染内部 e.proj。
func TestP56BackendKindPropagation(t *testing.T) {
	for _, kind := range []string{"local", "engine", ""} {
		t.Run("kind="+kind, func(t *testing.T) {
			stub := &m3StubEngine{proj: p56Projection(kind)}
			c := NewM3Controller(stub)
			m1v := c.m1.View()
			if m1v.BackendKind != kind {
				t.Fatalf("M1 View.BackendKind=%q，want %q", m1v.BackendKind, kind)
			}
			v := c.View()
			if v.BackendKind != kind {
				t.Fatalf("M3 View.BackendKind=%q，want %q", v.BackendKind, kind)
			}
			if v.ActiveSessionID != "s1" || v.Workspace != `E:\Work Space\repo` {
				t.Fatalf("BackendKind 传播不得改变其它视图字段：active=%q workspace=%q", v.ActiveSessionID, v.Workspace)
			}
			if len(stub.commands()) != 0 {
				t.Fatalf("只读 View 不得发送命令：%+v", stub.commands())
			}
		})
	}

	t.Run("real LocalEngine marks returned copy only", func(t *testing.T) {
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
		p := eng.Projection()
		if p.BackendKind != "local" {
			t.Fatalf("LocalEngine.Projection.BackendKind=%q，want local", p.BackendKind)
		}
		eng.mu.Lock()
		rawKind := eng.proj.BackendKind
		eng.mu.Unlock()
		if rawKind != "" {
			t.Fatalf("LocalEngine.Projection 不得污染内部 e.proj.BackendKind：%q", rawKind)
		}
		if again := eng.Projection(); again.BackendKind != "local" {
			t.Fatalf("重复 Projection 应仍返回 local：%q", again.BackendKind)
		}
		v := NewM3Controller(eng).View()
		if v.BackendKind != "local" {
			t.Fatalf("真实 LocalEngine 的 M3 View.BackendKind=%q，want local", v.BackendKind)
		}
	})
}

// TestP56LocalGuidanceRealEngineTester1024 用真实 LocalEngine（真实 open-workspace）驱动 1024×768 Tester：
// 引导标题/准确说明/精确命令/复制按钮均可见在窗内，位于当前工作区之前，footer 贴底且旧控件可达；
// 点击真实默认动作的“复制启动命令”只经已注入剪贴板写入并设置本地 Notice，不改草稿/投影/任何引擎状态。
func TestP56LocalGuidanceRealEngineTester1024(t *testing.T) {
	repo := initGitRepo(t)
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir(), ScopeGate: &recordingScopeGate{}})
	c := NewM3Controller(eng)
	if err := c.OpenWorkspace(repo); err != nil {
		t.Fatalf("LocalEngine open-workspace(%q): %v", repo, err)
	}
	v := c.View()
	if v.BackendKind != "local" || v.Workspace != repo {
		t.Fatalf("真实 LocalEngine 前置视图不符：kind=%q workspace=%q want=%q", v.BackendKind, v.Workspace, repo)
	}
	wantCmd := m3EngineLaunchCommand(v)
	wantExact := `coagents -backend engine -dir "` + repo + `"`
	if wantCmd != wantExact {
		t.Fatalf("helper 命令不符：got=%q want=%q", wantCmd, wantExact)
	}
	var writes []string
	c.SetClipboard(func(text string) error {
		writes = append(writes, text)
		return nil
	})
	const draft = "P56 保留草稿：复制启动命令不应改动它"
	c.SetDraftInput(draft)
	actions := defaultM3Actions(c, M3Actions{})
	if actions.CopyEngineLaunch == nil {
		t.Fatal("defaultM3Actions 必须为真实桌面注入 CopyEngineLaunch")
	}
	beforeProj := eng.Projection()
	beforeView := c.View()
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, actions, nil)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()

	for _, text := range []string{m3LocalBackendTitle, m3LocalBackendCapability, m3LocalBackendHowTo} {
		if !tt.HasText(text) {
			t.Fatalf("真实 LocalEngine 1024 下应显示引导文字 %q：texts=%v", text, tt.Texts())
		}
		_ = p56AssertRectInWindow(t, tt, text)
	}
	if !tt.HasText("engine 后端启动命令：") || !tt.HasText(wantCmd) {
		t.Fatalf("引导应显示精确启动命令 %q：texts=%v", wantCmd, tt.Texts())
	}
	_ = p56AssertRectInWindow(t, tt, "engine 后端启动命令：")
	_ = p56AssertRectInWindow(t, tt, wantCmd)
	copyRect := p56AssertRectInWindow(t, tt, m3LocalBackendCopyLabel)

	// footer 仍贴底、旧控件可见；引导只在右侧 ScrollView 内，不挤出 footer/侧栏。
	sendRect := p56AssertRectInWindow(t, tt, "发送")
	if gap := float32(768) - (sendRect.Y + sendRect.H); gap < 0 || gap > 60 {
		t.Fatalf("加入本地只读引导后“发送”未贴底：rect=%+v 距底 %.1fpx", sendRect, gap)
	}
	for _, label := range []string{"取消运行", "新建会话"} {
		_ = p56AssertRectInWindow(t, tt, label)
	}
	// 引导位于 header 后、当前工作区之前；且没有误导词。
	if ws, ok := tt.Find("当前工作区：" + m3WorkspaceName(v.Workspace)); !ok {
		t.Fatalf("应显示当前工作区段落：texts=%v", tt.Texts())
	} else if copyRect.Y >= ws.Y {
		t.Fatalf("本地只读引导应排在当前工作区之前：copy=%+v workspace=%+v", copyRect, ws)
	}
	for _, misleading := range []string{"完成本次运行", "自动切换", "已切换", "自动重启"} {
		if tt.HasText(misleading) {
			t.Fatalf("本地只读引导不得出现误导词 %q：texts=%v", misleading, tt.Texts())
		}
	}

	if err := tt.Click(m3LocalBackendCopyLabel); err != nil {
		t.Fatalf("Tester 点击“复制启动命令”失败：%v texts=%v", err, tt.Texts())
	}
	if len(writes) != 1 || writes[0] != wantCmd {
		t.Fatalf("点击复制应恰向注入剪贴板写入一次精确命令：got=%v want=%q", writes, wantCmd)
	}
	afterView := c.View()
	if afterView.Notice != p56WantCopiedNotice(wantCmd) {
		t.Fatalf("点击复制后的 Notice 不符：got=%q want=%q", afterView.Notice, p56WantCopiedNotice(wantCmd))
	}
	if afterView.DraftInput != draft {
		t.Fatalf("复制启动命令不得改草稿：got=%q want=%q", afterView.DraftInput, draft)
	}
	if got := eng.Projection(); !reflect.DeepEqual(beforeProj, got) {
		t.Fatalf("复制启动命令不得改 LocalEngine 投影：\nbefore=%+v\nafter=%+v", beforeProj, got)
	}
	if !reflect.DeepEqual(p56WithoutNotice(beforeView), p56WithoutNotice(afterView)) {
		t.Fatalf("复制启动命令只应设置本地 Notice，不应改其它 View 状态：\nbefore=%+v\nafter=%+v",
			p56WithoutNotice(beforeView), p56WithoutNotice(afterView))
	}
}

// TestP56GuidanceVisibilityAndNoAction 覆盖禁显与无动作：engine/空 kind 即使传了复制回调也不显示任何
// 引导/按钮；local 但无 Copy 动作时显示文字和命令、不出现“复制启动命令”死按钮；注入自定义复制动作
// 点击恰调用一次、不发送 Engine 命令、不改投影/View。
func TestP56GuidanceVisibilityAndNoAction(t *testing.T) {
	t.Run("engine and empty kinds hidden even with copy action", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			kind string
		}{{"engine", "engine"}, {"empty-unknown", ""}} {
			t.Run(tc.name, func(t *testing.T) {
				stub := &m3StubEngine{proj: p56Projection(tc.kind)}
				c := NewM3Controller(stub)
				copies := 0
				actions := M3Actions{CopyEngineLaunch: func() { copies++ }}
				tt := myui.NewTester(func() {
					renderM3Root(c.View(), c, actions, nil)
				}, 1024, 768)
				defer tt.Close()
				tt.Frame()
				for _, hidden := range []string{
					m3LocalBackendTitle,
					"可打开工作区与本地使用，但不支持配置角色",
					"完整协作请退出本窗口后",
					"engine 后端启动命令：",
					m3LocalBackendCopyLabel,
				} {
					if tt.HasText(hidden) {
						t.Fatalf("kind=%q 不得显示本地引导文字 %q：texts=%v", tc.kind, hidden, tt.Texts())
					}
				}
				if _, ok := tt.Find(m3LocalBackendCopyLabel); ok {
					t.Fatalf("kind=%q 不得显示复制启动命令按钮", tc.kind)
				}
				if copies != 0 || len(stub.commands()) != 0 {
					t.Fatalf("kind=%q 不得调用复制回调或发命令：copies=%d cmds=%+v", tc.kind, copies, stub.commands())
				}
			})
		}
	})

	t.Run("local without copy action shows guidance but no dead button", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			actions M3Actions
		}{
			{"empty actions", M3Actions{}},
			{"custom actions without copy", M3Actions{SubmitInput: func(string) bool { return false }}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stub := &m3StubEngine{proj: p56Projection("local")}
				c := NewM3Controller(stub)
				wantCmd := m3EngineLaunchCommand(c.View())
				tt := myui.NewTester(func() {
					renderM3Root(c.View(), c, tc.actions, nil)
				}, 1024, 768)
				defer tt.Close()
				tt.Frame()
				for _, shown := range []string{m3LocalBackendTitle, m3LocalBackendCapability, m3LocalBackendHowTo, "engine 后端启动命令：", wantCmd} {
					if !tt.HasText(shown) {
						t.Fatalf("local 无复制动作时仍应显示 %q：texts=%v", shown, tt.Texts())
					}
				}
				if _, ok := tt.Find(m3LocalBackendCopyLabel); ok || tt.HasText(m3LocalBackendCopyLabel) {
					t.Fatalf("无 CopyEngineLaunch 动作时不得渲染“复制启动命令”按钮或文字")
				}
				if len(stub.commands()) != 0 {
					t.Fatalf("渲染 local 引导不得发命令：%+v", stub.commands())
				}
			})
		}
	})

	t.Run("injected copy action clicks once and sends zero engine command", func(t *testing.T) {
		stub := &m3StubEngine{proj: p56Projection("local")}
		c := NewM3Controller(stub)
		copies := 0
		actions := M3Actions{CopyEngineLaunch: func() { copies++ }}
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, actions, nil)
		}, 1024, 768)
		defer tt.Close()
		tt.Frame()
		if !tt.HasText(m3LocalBackendTitle) {
			t.Fatalf("local 应显示引导标题：texts=%v", tt.Texts())
		}
		_ = p56AssertRectInWindow(t, tt, m3LocalBackendCopyLabel)
		beforeProj := stub.Projection()
		beforeView := c.View()
		if err := tt.Click(m3LocalBackendCopyLabel); err != nil {
			t.Fatalf("点击自定义复制动作失败：%v texts=%v", err, tt.Texts())
		}
		if copies != 1 {
			t.Fatalf("注入的 CopyEngineLaunch 应恰调用一次：%d", copies)
		}
		if len(stub.commands()) != 0 {
			t.Fatalf("点击复制不得发送任何 Engine 命令：%+v", stub.commands())
		}
		if got := stub.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("点击复制不得改 Engine 投影：\nbefore=%+v\nafter=%+v", beforeProj, got)
		}
		if got := c.View(); !reflect.DeepEqual(beforeView, got) {
			t.Fatalf("自定义复制动作不得改任何 View 状态：\nbefore=%+v\nafter=%+v", beforeView, got)
		}
	})
}

// TestP56CopyEngineLaunchCommandController 验证复制方法：成功写精确命令并仅设置本地 Notice（字节数精确），
// 重复调用可再次写入；写入失败保留 %w 底层错误且不改状态；nil 写入器、engine/空 kind 明确拒绝且零剪贴板
// 写入；fresh View 能看到类别/工作区变化；默认动作仅在未自定义时注入并保留自定义回调；全程零 Engine 命令。
func TestP56CopyEngineLaunchCommandController(t *testing.T) {
	wantCmd := `coagents -backend engine -dir "E:\Work Space\repo"`
	wantNotice := p56WantCopiedNotice(wantCmd)

	t.Run("success repeat and no state change", func(t *testing.T) {
		stub := &m3StubEngine{proj: p56Projection("local")}
		c := NewM3Controller(stub)
		var writes []string
		c.SetClipboard(func(text string) error {
			writes = append(writes, text)
			return nil
		})
		const draft = "P56 保留草稿"
		c.SetDraftInput(draft)
		beforeView := c.View()
		beforeProj := stub.Projection()
		if err := c.CopyEngineLaunchCommand(); err != nil {
			t.Fatalf("CopyEngineLaunchCommand: %v", err)
		}
		if len(writes) != 1 || writes[0] != wantCmd {
			t.Fatalf("应写精确启动命令一次：got=%v want=%q", writes, wantCmd)
		}
		afterView := c.View()
		if afterView.Notice != wantNotice {
			t.Fatalf("成功 Notice 不符：got=%q want=%q", afterView.Notice, wantNotice)
		}
		if afterView.DraftInput != draft {
			t.Fatalf("复制启动命令不得改草稿：%q", afterView.DraftInput)
		}
		if len(stub.commands()) != 0 {
			t.Fatalf("复制启动命令不得 SendCommand：%+v", stub.commands())
		}
		if got := stub.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("复制启动命令不得改 Engine 投影：\nbefore=%+v\nafter=%+v", beforeProj, got)
		}
		if !reflect.DeepEqual(p56WithoutNotice(beforeView), p56WithoutNotice(afterView)) {
			t.Fatalf("复制启动命令只应改 Notice：\nbefore=%+v\nafter=%+v",
				p56WithoutNotice(beforeView), p56WithoutNotice(afterView))
		}
		if err := c.CopyEngineLaunchCommand(); err != nil {
			t.Fatalf("重复 CopyEngineLaunchCommand: %v", err)
		}
		if len(writes) != 2 || writes[1] != wantCmd {
			t.Fatalf("重复调用应再次写入相同命令：got=%v", writes)
		}
		if got := c.View().Notice; got != wantNotice {
			t.Fatalf("重复成功 Notice 应保持：got=%q want=%q", got, wantNotice)
		}
		if len(stub.commands()) != 0 {
			t.Fatalf("重复复制不得 SendCommand：%+v", stub.commands())
		}
		if _, ok := c.CopiedPrompt("run-1"); ok {
			t.Fatal("复制启动命令不得写 prompt 复制记录")
		}
	})

	t.Run("write failure preserves wrapped error and state", func(t *testing.T) {
		stub := &m3StubEngine{proj: p56Projection("local")}
		c := NewM3Controller(stub)
		fail := errors.New("p56 clipboard locked")
		attempts := 0
		c.SetClipboard(func(text string) error {
			attempts++
			if text != wantCmd {
				t.Fatalf("失败尝试也应写入精确命令：got=%q want=%q", text, wantCmd)
			}
			return fail
		})
		c.SetDraftInput("P56 失败保留草稿")
		beforeView := c.View()
		beforeProj := stub.Projection()
		err := c.CopyEngineLaunchCommand()
		if !errors.Is(err, fail) {
			t.Fatalf("失败应保留底层错误（errors.Is）：got=%v want=%v", err, fail)
		}
		if attempts != 1 {
			t.Fatalf("失败路径应恰尝试写一次：%d", attempts)
		}
		if len(stub.commands()) != 0 {
			t.Fatalf("写失败不得 SendCommand：%+v", stub.commands())
		}
		if got := stub.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("写失败不得改 Engine 投影：\nbefore=%+v\nafter=%+v", beforeProj, got)
		}
		afterView := c.View()
		if !strings.Contains(afterView.Notice, "写入剪贴板失败，未复制 engine 启动命令") ||
			!strings.Contains(afterView.Notice, fail.Error()) || strings.Contains(afterView.Notice, "已复制") {
			t.Fatalf("写失败 Notice 应含真实错误与“未复制”、且不得称已复制：%q", afterView.Notice)
		}
		if !reflect.DeepEqual(p56WithoutNotice(beforeView), p56WithoutNotice(afterView)) {
			t.Fatalf("写失败只应改 Notice：\nbefore=%+v\nafter=%+v",
				p56WithoutNotice(beforeView), p56WithoutNotice(afterView))
		}
	})

	t.Run("nil clipboard rejects clearly", func(t *testing.T) {
		stub := &m3StubEngine{proj: p56Projection("local")}
		c := NewM3Controller(stub)
		c.SetDraftInput("P56 nil clipboard")
		beforeView := c.View()
		beforeProj := stub.Projection()
		err := c.CopyEngineLaunchCommand()
		if err == nil || !strings.Contains(err.Error(), "未配置剪贴板写入器，未复制 engine 启动命令") {
			t.Fatalf("nil clipboard 应明确拒绝：%v", err)
		}
		afterView := c.View()
		if !strings.Contains(afterView.Notice, "未配置剪贴板写入器，未复制 engine 启动命令") ||
			strings.Contains(afterView.Notice, "已复制") {
			t.Fatalf("nil clipboard Notice 应含明确未复制提示：%q", afterView.Notice)
		}
		if !reflect.DeepEqual(p56WithoutNotice(beforeView), p56WithoutNotice(afterView)) {
			t.Fatalf("nil clipboard 拒绝只应改 Notice：\nbefore=%+v\nafter=%+v",
				p56WithoutNotice(beforeView), p56WithoutNotice(afterView))
		}
		if len(stub.commands()) != 0 || !reflect.DeepEqual(beforeProj, stub.Projection()) {
			t.Fatalf("nil clipboard 拒绝不得有命令/投影变化：cmds=%+v proj=%+v", stub.commands(), stub.Projection())
		}
	})

	t.Run("non-local kinds reject without touching clipboard", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			kind string
		}{{"engine", "engine"}, {"empty-unknown", ""}} {
			t.Run(tc.name, func(t *testing.T) {
				stub := &m3StubEngine{proj: p56Projection(tc.kind)}
				c := NewM3Controller(stub)
				writes := 0
				c.SetClipboard(func(string) error {
					writes++
					return nil
				})
				c.SetDraftInput("P56 非 local 草稿")
				beforeView := c.View()
				beforeProj := stub.Projection()
				err := c.CopyEngineLaunchCommand()
				if err == nil || !strings.Contains(err.Error(),
					"当前不是本地只读后端（LocalEngine），没有可复制的 engine 启动命令，未复制") {
					t.Fatalf("kind=%q 应明确指出不是 local 且未复制：%v", tc.kind, err)
				}
				if writes != 0 {
					t.Fatalf("kind=%q 拒绝时不得触碰剪贴板写入器：writes=%d", tc.kind, writes)
				}
				afterView := c.View()
				if !strings.Contains(afterView.Notice, "当前不是本地只读后端") ||
					strings.Contains(afterView.Notice, "已复制") {
					t.Fatalf("kind=%q Notice 不符：%q", tc.kind, afterView.Notice)
				}
				if !reflect.DeepEqual(p56WithoutNotice(beforeView), p56WithoutNotice(afterView)) {
					t.Fatalf("kind=%q 拒绝只应改 Notice：\nbefore=%+v\nafter=%+v",
						tc.kind, p56WithoutNotice(beforeView), p56WithoutNotice(afterView))
				}
				if len(stub.commands()) != 0 || !reflect.DeepEqual(beforeProj, stub.Projection()) {
					t.Fatalf("kind=%q 拒绝不得有命令/投影变化：cmds=%+v proj=%+v", tc.kind, stub.commands(), stub.Projection())
				}
			})
		}
	})

	t.Run("fresh view sees category and workspace changes", func(t *testing.T) {
		stub := &m3StubEngine{proj: p56Projection("engine")}
		c := NewM3Controller(stub)
		var writes []string
		c.SetClipboard(func(text string) error {
			writes = append(writes, text)
			return nil
		})
		if err := c.CopyEngineLaunchCommand(); err == nil || len(writes) != 0 {
			t.Fatalf("engine kind 应拒绝且零写入：err=%v writes=%v", err, writes)
		}
		stub.mu.Lock()
		stub.proj.BackendKind = "local"
		stub.proj.Sessions[0].Dir = `E:\New Path\repo`
		stub.mu.Unlock()
		if err := c.CopyEngineLaunchCommand(); err != nil {
			t.Fatalf("fresh View 看到 local 后应复制成功：%v", err)
		}
		wantFresh := `coagents -backend engine -dir "E:\New Path\repo"`
		if len(writes) != 1 || writes[0] != wantFresh {
			t.Fatalf("fresh View 应复制最新工作区命令：got=%v want=%q", writes, wantFresh)
		}
		if got := c.View().Notice; got != p56WantCopiedNotice(wantFresh) {
			t.Fatalf("fresh 成功 Notice 不符：got=%q", got)
		}
		if len(stub.commands()) != 0 {
			t.Fatalf("fresh View 复制不得 SendCommand：%+v", stub.commands())
		}
	})

	t.Run("default action wiring and custom preserved", func(t *testing.T) {
		stub := &m3StubEngine{proj: p56Projection("local")}
		c := NewM3Controller(stub)
		var writes []string
		c.SetClipboard(func(text string) error {
			writes = append(writes, text)
			return nil
		})
		actions := defaultM3Actions(c, M3Actions{})
		if actions.CopyEngineLaunch == nil {
			t.Fatal("defaultM3Actions 应在未自定义时注入 CopyEngineLaunch")
		}
		actions.CopyEngineLaunch()
		if len(writes) != 1 || writes[0] != wantCmd {
			t.Fatalf("默认 CopyEngineLaunch 应写精确命令一次：got=%v want=%q", writes, wantCmd)
		}
		if got := c.View().Notice; got != wantNotice {
			t.Fatalf("默认 CopyEngineLaunch 成功后 Notice 不符：got=%q want=%q", got, wantNotice)
		}
		customCalls := 0
		custom := defaultM3Actions(c, M3Actions{CopyEngineLaunch: func() { customCalls++ }})
		custom.CopyEngineLaunch()
		if customCalls != 1 || len(writes) != 1 {
			t.Fatalf("已自定义 CopyEngineLaunch 不得被默认实现覆盖：custom=%d writes=%d", customCalls, len(writes))
		}
		if defaultM3Actions(nil, M3Actions{}).CopyEngineLaunch != nil {
			t.Fatal("c==nil 时 defaultM3Actions 不得注入 CopyEngineLaunch")
		}
		if len(stub.commands()) != 0 {
			t.Fatalf("复制动作接线全程不得 SendCommand：%+v", stub.commands())
		}
	})
}
