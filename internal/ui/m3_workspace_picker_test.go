package ui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/egoist/mygo"
	myui "github.com/egoist/mygo/ui"
)

// m3WorkspacePickerFake 模拟 engine 后端的 open-workspace 控制面：真正落账命令、追加 Workspaces、
// 追加草稿并把 active 指向新草稿；其它命令仍由 m3FakeEngine 记录/处理。仅用于 UI 选择器测试，
// 不替代 workbench/M1 的真实 Git 校验（OpenWorkspace 校验在控制器层真实执行）。
type m3WorkspacePickerFake struct {
	*m3FakeEngine
	next int
}

func (f *m3WorkspacePickerFake) Submit(cmd Command) error {
	if err := f.m3FakeEngine.Submit(cmd); err != nil {
		return err
	}
	if cmd.Kind != "open-workspace" {
		return nil
	}
	f.next++
	id := fmt.Sprintf("pick-%d", f.next)
	found := false
	for _, w := range f.proj.Workspaces {
		if w == cmd.Workspace {
			found = true
			break
		}
	}
	if !found {
		f.proj.Workspaces = append(f.proj.Workspaces, cmd.Workspace)
	}
	f.proj.Sessions = append(f.proj.Sessions, SessionProjection{ID: id, Dir: cmd.Workspace, DefaultRole: "analyst"})
	f.proj.ActiveSessionID = id
	return nil
}

func newM3WorkspacePickerFake() *m3WorkspacePickerFake {
	return &m3WorkspacePickerFake{m3FakeEngine: &m3FakeEngine{proj: Projection{
		Workspaces:      []string{`E:\repo-a`},
		ActiveSessionID: "s1",
		Sessions: []SessionProjection{{
			ID: "s1", Dir: `E:\repo-a`, Frozen: true, DefaultRole: "analyst",
			Run: &RunProjection{RunID: "run-1", Status: "running"},
		}},
	}}}
}

// TestP53WorkspacePickerOptionsAndDefaultPath 覆盖原生目录选项精确契约与 DefaultPath 归一：
// 有效目录（含尾部分隔符/外围空白）→Clean；不存在/文件/空白→""；不探测 Git、不创建目录。
func TestP53WorkspacePickerOptionsAndDefaultPath(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "picker-dir")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建临时目录: %v", err)
	}
	cleanDir := filepath.Clean(dir)
	if got := m3WorkspacePickerDefaultPath(dir + string(os.PathSeparator)); got != cleanDir {
		t.Fatalf("有效目录（尾部分隔符）应 Clean 返回：got=%q want=%q", got, cleanDir)
	}
	if got := m3WorkspacePickerDefaultPath("  " + dir + "  "); got != cleanDir {
		t.Fatalf("有效目录（外围空白）应 trim 后 Clean 返回：got=%q want=%q", got, cleanDir)
	}
	missing := filepath.Join(root, "not-exist")
	if got := m3WorkspacePickerDefaultPath(missing); got != "" {
		t.Fatalf("不存在目录的 DefaultPath 应为空：%q", got)
	}
	file := filepath.Join(root, "not-dir.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("写临时文件: %v", err)
	}
	if got := m3WorkspacePickerDefaultPath(file); got != "" {
		t.Fatalf("普通文件的 DefaultPath 应为空：%q", got)
	}
	for _, blank := range []string{"", "   ", "\t\n"} {
		if got := m3WorkspacePickerDefaultPath(blank); got != "" {
			t.Fatalf("空白 current=%q 的 DefaultPath 应为空：%q", blank, got)
		}
	}
	// 有效目录是普通临时目录（非 Git），DefaultPath 仍返回它，证明只做 stat/目录判断、不探测 git。
	if _, err := os.Stat(filepath.Join(cleanDir, ".git")); !os.IsNotExist(err) {
		t.Fatalf("测试前置：临时目录不应是 Git 仓库：%v", err)
	}

	opts := m3WorkspaceDialogOptions(dir + string(os.PathSeparator))
	if !opts.Directory || opts.Multiple {
		t.Fatalf("必须 Directory=true、Multiple=false：%+v", opts)
	}
	if opts.Title != "选择 Git 工作区文件夹" || opts.ButtonLabel != "打开工作区" {
		t.Fatalf("Title/ButtonLabel 不符：%+v", opts)
	}
	if strings.TrimSpace(opts.Message) == "" || !strings.Contains(opts.Message, "Git") ||
		!strings.Contains(opts.Message, "git init") {
		t.Fatalf("Message 应说明选择本机 Git 文件夹且不代 git init：%q", opts.Message)
	}
	if opts.DefaultPath != cleanDir {
		t.Fatalf("DefaultPath 应取 Clean 后的有效目录：got=%q want=%q", opts.DefaultPath, cleanDir)
	}
	if opts.Parent != nil || len(opts.Filters) != 0 || opts.ShowHiddenFiles || opts.CreateDirectories ||
		opts.TreatPackagesAsDirectories {
		t.Fatalf("不应设置无关目录选项（Parent/Filters/ShowHiddenFiles/CreateDirectories/TreatPackagesAsDirectories）：%+v", opts)
	}
	if got := m3WorkspaceDialogOptions(missing).DefaultPath; got != "" {
		t.Fatalf("无效 current 的 dialog DefaultPath 应为空，实际 %q", got)
	}
}

// TestP53PickWorkspaceFolderInjectedOpener 用注入 opener 验证 m3PickWorkspaceFolder：成功返回首项
// 原样路径/true 并透传 options；取消/nil/空/首项空白→false 且不记/不清 Notice、零命令；error→false
// + Notice 含前缀与底层错误、零命令。不调用真实原生对话框。
func TestP53PickWorkspaceFolderInjectedOpener(t *testing.T) {
	current := t.TempDir()
	var captured mygo.OpenDialogOptions
	calls := 0
	eng := &m3FakeEngine{}
	c := NewM3Controller(eng)
	raw := "  picked/raw-path-with-space  "
	path, ok := m3PickWorkspaceFolder(c, current, func(opts mygo.OpenDialogOptions) ([]string, error) {
		calls++
		captured = opts
		return []string{raw, "second-must-not-be-used"}, nil
	})
	if calls != 1 || !ok || path != raw {
		t.Fatalf("成功选择应返回首项原样路径/true：calls=%d ok=%v path=%q", calls, ok, path)
	}
	if !captured.Directory || captured.Multiple || captured.Title != "选择 Git 工作区文件夹" ||
		captured.ButtonLabel != "打开工作区" || captured.DefaultPath != filepath.Clean(current) {
		t.Fatalf("opener 收到的 options 应基于 current 构造：%+v", captured)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("选择文件夹本身不得发 Engine 命令：%+v", eng.cmds)
	}
	if c.View().Notice != "" {
		t.Fatalf("成功选择不应写 Notice：%q", c.View().Notice)
	}

	for _, tc := range []struct {
		name  string
		paths []string
	}{
		{name: "nil result", paths: nil},
		{name: "empty result", paths: []string{}},
		{name: "blank first", paths: []string{"  ", "fallback-not-used"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engLocal := &m3FakeEngine{}
			cLocal := NewM3Controller(engLocal)
			_ = cLocal.recordNotice(errors.New("已有提示应保留"))
			var optsLocal mygo.OpenDialogOptions
			path, ok := m3PickWorkspaceFolder(cLocal, current, func(opts mygo.OpenDialogOptions) ([]string, error) {
				optsLocal = opts
				return tc.paths, nil
			})
			if ok || path != "" {
				t.Fatalf("取消/空结果应返回 \"\",false：ok=%v path=%q", ok, path)
			}
			if optsLocal.Directory != true || optsLocal.DefaultPath != filepath.Clean(current) {
				t.Fatalf("取消路径也应传正确目录选项：%+v", optsLocal)
			}
			if got := cLocal.View().Notice; got != "已有提示应保留" {
				t.Fatalf("取消/空结果不得记或清 Notice：got=%q", got)
			}
			if len(engLocal.cmds) != 0 {
				t.Fatalf("取消/空结果不得发 Engine 命令：%+v", engLocal.cmds)
			}
		})
	}

	t.Run("opener error", func(t *testing.T) {
		engErr := &m3FakeEngine{}
		cErr := NewM3Controller(engErr)
		_ = cErr.recordNotice(errors.New("旧提示应被真实错误覆盖"))
		sentinel := errors.New("native opener 不可用")
		var optsErr mygo.OpenDialogOptions
		path, ok := m3PickWorkspaceFolder(cErr, current, func(opts mygo.OpenDialogOptions) ([]string, error) {
			optsErr = opts
			return []string{"ignored"}, sentinel
		})
		if ok || path != "" {
			t.Fatalf("opener error 应返回 \"\",false：ok=%v path=%q", ok, path)
		}
		if optsErr.Directory != true || optsErr.Multiple || optsErr.DefaultPath != filepath.Clean(current) {
			t.Fatalf("error 路径也应传正确目录选项：%+v", optsErr)
		}
		notice := cErr.View().Notice
		if !strings.Contains(notice, "选择工作区文件夹失败") || !strings.Contains(notice, sentinel.Error()) {
			t.Fatalf("opener error 应在 Notice 显示前缀+底层错误：%q", notice)
		}
		if len(engErr.cmds) != 0 {
			t.Fatalf("opener error 不得发 Engine 命令：%+v", engErr.cmds)
		}
	})
}

// TestP53WorkspacePickerDefaultActionsWiring 验证 defaultM3Actions 仅在 c!=nil 且未自定义时注入
// ChooseWorkspaceFolder；c==nil/自定义动作保留/不覆盖，不调用真实原生对话框。
func TestP53WorkspacePickerDefaultActionsWiring(t *testing.T) {
	c := NewM3Controller(newM3WorkspacePickerFake())
	actions := defaultM3Actions(c, M3Actions{})
	if actions.ChooseWorkspaceFolder == nil {
		t.Fatal("defaultM3Actions(c!=nil) 必须注入 ChooseWorkspaceFolder")
	}
	if actions.OpenWorkspace == nil {
		t.Fatal("defaultM3Actions 仍须保留 OpenWorkspace 真实接线")
	}

	customCalls := 0
	custom := func(current string) (string, bool) {
		customCalls++
		if current != "custom-current" {
			t.Errorf("自定义 ChooseWorkspaceFolder 收到 current=%q", current)
		}
		return "custom-path", true
	}
	customActions := defaultM3Actions(c, M3Actions{ChooseWorkspaceFolder: custom})
	if customActions.ChooseWorkspaceFolder == nil {
		t.Fatal("自定义 ChooseWorkspaceFolder 不得被清空")
	}
	path, ok := customActions.ChooseWorkspaceFolder("custom-current")
	if !ok || path != "custom-path" || customCalls != 1 {
		t.Fatalf("自定义 ChooseWorkspaceFolder 应被保留并调用：path=%q ok=%v calls=%d", path, ok, customCalls)
	}

	if nilActions := defaultM3Actions(nil, M3Actions{}); nilActions.ChooseWorkspaceFolder != nil {
		t.Fatal("defaultM3Actions(nil, ...) 不应注入 ChooseWorkspaceFolder")
	}
	nilCustomCalls := 0
	nilCustom := func(string) (string, bool) { nilCustomCalls++; return "", false }
	nilActions := defaultM3Actions(nil, M3Actions{ChooseWorkspaceFolder: nilCustom})
	if nilActions.ChooseWorkspaceFolder == nil {
		t.Fatal("defaultM3Actions(nil, 自定义) 应原样保留自定义 ChooseWorkspaceFolder")
	}
	if _, _ = nilActions.ChooseWorkspaceFolder("x"); nilCustomCalls != 1 {
		t.Fatal("defaultM3Actions(nil, 自定义) 调用应直达自定义回调")
	}
}

// TestP53ApplyPickedWorkspaceFolderSignalOrder 验证纯应用 helper：ok=false 不改信号/不调用
// OpenWorkspace/不写 Notice；ok=true 先更新路径输入信号，再调用 OpenWorkspace，且回调看到新路径。
func TestP53ApplyPickedWorkspaceFolderSignalOrder(t *testing.T) {
	repoSig := myui.NewSignal(`E:\old-input`)
	c := NewM3Controller(newM3WorkspacePickerFake())
	_ = c.recordNotice(errors.New("旧提示"))
	var opened []string
	observed := ""
	actions := M3Actions{OpenWorkspace: func(path string) {
		opened = append(opened, path)
		observed = repoSig.Peek()
	}}
	applyPickedWorkspaceFolder(repoSig, actions, `E:\picked-cancelled`, false)
	if repoSig.Peek() != `E:\old-input` || len(opened) != 0 {
		t.Fatalf("ok=false 不得改输入信号/调用 OpenWorkspace：sig=%q opened=%v", repoSig.Peek(), opened)
	}
	applyPickedWorkspaceFolder(repoSig, actions, `E:\picked-success`, true)
	if repoSig.Peek() != `E:\picked-success` || len(opened) != 1 || opened[0] != `E:\picked-success` ||
		observed != `E:\picked-success` {
		t.Fatalf("ok=true 应先 Set 输入信号再 OpenWorkspace，且回调看到新路径：sig=%q opened=%v observed=%q",
			repoSig.Peek(), opened, observed)
	}
}

// TestP53WorkspacePickerTesterVisibility1024 验证 1024×768 真 Tester 下“选择文件夹…”与“打开工作区”
// 同处窗口内可达，且既有“新建会话/发送”仍可见、未被新增按钮挤出窗口。
func TestP53WorkspacePickerTesterVisibility1024(t *testing.T) {
	eng := newM3WorkspaceSidebarFake()
	c := NewM3Controller(eng)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	for _, label := range []string{"选择文件夹…", "打开工作区", "新建会话", "发送"} {
		rect, ok := tt.Find(label)
		if !ok {
			t.Fatalf("1024×768 下应能显示 %q：texts=%v", label, tt.Texts())
		}
		if rect.X < 0 || rect.Y < 0 || rect.X+rect.W > 1024 || rect.Y+rect.H > 768 {
			t.Fatalf("1024×768 下 %q 超出窗口：%+v", label, rect)
		}
	}
}

// TestP53WorkspacePickerTesterSuccessFlow 在 1024×768 真 Tester 中自定义 ChooseWorkspaceFolder 返回
// initGitRepo 创建的真实 Git 临时目录：点击“选择文件夹…”→传递当前 Workspace→默认 OpenWorkspace
// 发精确 open-workspace 命令→fake 回读 Workspace/ActiveSession 更新且刷新后路径可见。
func TestP53WorkspacePickerTesterSuccessFlow(t *testing.T) {
	repo := initGitRepo(t)
	eng := newM3WorkspacePickerFake()
	c := NewM3Controller(eng)
	c.SetMessages([]Message{{ID: "old-msg", RunID: "run-1", Author: "user", Kind: "user-input", Body: "旧聊天内容"}})
	c.SetDraftInput("旧会话草稿")
	before := c.View()
	if before.Workspace != `E:\repo-a` || before.ActiveSessionID != "s1" || before.ChatRunID != "run-1" {
		t.Fatalf("前置旧会话不符：active=%q workspace=%q chat=%q", before.ActiveSessionID, before.Workspace, before.ChatRunID)
	}
	var currents []string
	actions := defaultM3Actions(c, M3Actions{
		ChooseWorkspaceFolder: func(current string) (string, bool) {
			currents = append(currents, current)
			return repo, true
		},
	})
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, actions, rev)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	if _, ok := tt.Find("选择文件夹…"); !ok {
		t.Fatalf("成功流前置：应显示选择文件夹…；texts=%v", tt.Texts())
	}
	if err := tt.Click("选择文件夹…"); err != nil {
		t.Fatalf("点击选择文件夹…失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	if !reflect.DeepEqual(currents, []string{`E:\repo-a`}) {
		t.Fatalf("ChooseWorkspaceFolder 应收到点击时路径输入信号当前值（旧 Workspace）：%v", currents)
	}
	if len(eng.cmds) != 1 || !reflect.DeepEqual(eng.cmds[0], Command{Kind: "open-workspace", Workspace: repo}) {
		t.Fatalf("点击选择文件夹后应经默认 OpenWorkspace 发精确一条 open-workspace：%+v", eng.cmds)
	}
	v := c.View()
	if v.Workspace != repo || v.ActiveSessionID != "pick-1" || v.Notice != "" {
		t.Fatalf("真实 OpenWorkspace 成功后 Workspace/ActiveSession 应更新、Notice 空：workspace=%q active=%q notice=%q",
			v.Workspace, v.ActiveSessionID, v.Notice)
	}
	texts := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(texts, repo) {
		t.Fatalf("刷新后所选工作区路径应可见：%q not in texts=%s", repo, texts)
	}
	if !strings.Contains(texts, "当前工作区") || !strings.Contains(texts, "pick-1·草稿") {
		t.Fatalf("刷新后新工作区应显示当前标记与草稿会话：texts=%s", texts)
	}
	if v.ChatRunID != "" || len(v.Bubbles) != 0 {
		t.Fatalf("成功打开新工作区后应沿用既有重置逻辑清旧聊天/run：chat=%q bubbles=%+v", v.ChatRunID, v.Bubbles)
	}
}

// TestP53WorkspacePickerTesterCancelAndInvalidGit 验证取消与无效 Git 路径：
// 取消→零命令、输入信号/Notice/旧聊天/草稿/活动会话不变；
// 无效 Git 临时目录→选择器先返回 true 更新输入，但 OpenWorkspace 校验拒绝、零命令、Notice 含
// “非 Git 工作区”、旧群聊/活动会话保留、不自动 git init。
func TestP53WorkspacePickerTesterCancelAndInvalidGit(t *testing.T) {
	t.Run("cancel preserves data input notice", func(t *testing.T) {
		eng := newM3WorkspacePickerFake()
		c := NewM3Controller(eng)
		c.SetMessages([]Message{{ID: "old-msg", RunID: "run-1", Author: "user", Kind: "user-input", Body: "旧聊天内容"}})
		c.SetDraftInput("旧会话草稿")
		_ = c.recordNotice(errors.New("已有提示"))
		before := c.View()
		var currents []string
		actions := defaultM3Actions(c, M3Actions{
			ChooseWorkspaceFolder: func(current string) (string, bool) {
				currents = append(currents, current)
				return "", false
			},
		})
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, actions, rev)
		}, 1024, 768)
		defer tt.Close()
		tt.Frame()
		bump := func() {
			rev.Update(func(n int) int { return n + 1 })
			tt.Frame()
		}
		if err := tt.Click("选择文件夹…"); err != nil {
			t.Fatalf("点击选择文件夹…（取消）失败：%v", err)
		}
		bump()
		if !reflect.DeepEqual(currents, []string{`E:\repo-a`}) {
			t.Fatalf("取消路径也应把当前路径传给选择器：%v", currents)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("取消不得发任何命令：%+v", eng.cmds)
		}
		after := c.View()
		if after.ActiveSessionID != before.ActiveSessionID || after.Workspace != before.Workspace ||
			after.Notice != before.Notice || after.DraftInput != before.DraftInput ||
			after.ChatRunID != before.ChatRunID || len(after.Bubbles) != len(before.Bubbles) ||
			after.Bubbles[0].Message.ID != "old-msg" || !reflect.DeepEqual(after.WorkspaceGroups, before.WorkspaceGroups) {
			t.Fatalf("取消后旧数据/输入/Notice/活动会话应不变：before=%+v after=%+v", before, after)
		}
		if !strings.Contains(after.Notice, "已有提示") {
			t.Fatalf("取消不得清或覆盖已有 Notice：%q", after.Notice)
		}
		texts := strings.Join(tt.Texts(), "\n")
		if !strings.Contains(texts, `E:\repo-a`) || !strings.Contains(texts, "旧聊天内容") {
			t.Fatalf("取消后旧工作区路径/聊天仍应可见：texts=%s", texts)
		}
	})

	t.Run("invalid git directory zero command preserves old chat", func(t *testing.T) {
		nonGit := t.TempDir()
		eng := newM3WorkspacePickerFake()
		c := NewM3Controller(eng)
		c.SetMessages([]Message{{ID: "old-msg", RunID: "run-1", Author: "user", Kind: "user-input", Body: "旧聊天内容"}})
		c.SetDraftInput("旧会话草稿")
		before := c.View()
		actions := defaultM3Actions(c, M3Actions{
			ChooseWorkspaceFolder: func(current string) (string, bool) {
				return nonGit, true
			},
		})
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, actions, rev)
		}, 1024, 768)
		defer tt.Close()
		tt.Frame()
		bump := func() {
			rev.Update(func(n int) int { return n + 1 })
			tt.Frame()
		}
		if err := tt.Click("选择文件夹…"); err != nil {
			t.Fatalf("点击选择文件夹…（非 Git）失败：%v", err)
		}
		bump()
		if len(eng.cmds) != 0 {
			t.Fatalf("非 Git 目录不得进入 open-workspace 命令：%+v", eng.cmds)
		}
		after := c.View()
		if after.ActiveSessionID != before.ActiveSessionID || after.Workspace != before.Workspace ||
			after.DraftInput != before.DraftInput || after.ChatRunID != before.ChatRunID ||
			len(after.Bubbles) != len(before.Bubbles) || after.Bubbles[0].Message.ID != "old-msg" ||
			!reflect.DeepEqual(after.WorkspaceGroups, before.WorkspaceGroups) {
			t.Fatalf("非 Git 拒绝必须保留旧活动会话/群聊/草稿/工作区分组：before=%+v after=%+v", before, after)
		}
		if !strings.Contains(after.Notice, "非 Git 工作区") || !strings.Contains(after.Notice, nonGit) ||
			!strings.Contains(after.Notice, "git init") {
			t.Fatalf("非 Git 拒绝 Notice 应含“非 Git 工作区”/路径/不会代 git init：%q", after.Notice)
		}
		if _, err := os.Stat(filepath.Join(nonGit, ".git")); !os.IsNotExist(err) {
			t.Fatalf("选择非 Git 目录不得自动 git init：stat .git err=%v", err)
		}
		texts := strings.Join(tt.Texts(), "\n")
		for _, want := range []string{"非 Git 工作区", `E:\repo-a`, "旧聊天内容"} {
			if !strings.Contains(texts, want) {
				t.Fatalf("非 Git 拒绝后应显示 %q 且保留旧路径/聊天：texts=%s", want, texts)
			}
		}
	})
}

// TestP53WorkspacePickerAbsentActionStaticRender 验证静态自定义动作未提供 ChooseWorkspaceFolder 时
// 不渲染“选择文件夹…”（无死按钮/无默认注入），手输“打开工作区”仍在且仍调用传入的 OpenWorkspace。
func TestP53WorkspacePickerAbsentActionStaticRender(t *testing.T) {
	c := NewM3Controller(newM3WorkspacePickerFake())
	view := c.View()
	var opened []string
	actions := M3Actions{OpenWorkspace: func(path string) { opened = append(opened, path) }}
	tt := myui.NewTester(func() {
		renderM3Root(view, nil, actions, nil)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	if _, ok := tt.Find("选择文件夹…"); ok {
		t.Fatalf("无 ChooseWorkspaceFolder 的静态动作不应渲染选择文件夹按钮：texts=%v", tt.Texts())
	}
	if strings.Contains(strings.Join(tt.Texts(), "\n"), "选择文件夹…") {
		t.Fatalf("无 ChooseWorkspaceFolder 时文本也不应出现选择文件夹：%v", tt.Texts())
	}
	rect, ok := tt.Find("打开工作区")
	if !ok || rect.X < 0 || rect.Y < 0 || rect.X+rect.W > 1024 || rect.Y+rect.H > 768 {
		t.Fatalf("静态动作仍应保留窗口内可用的打开工作区按钮：ok=%v rect=%+v", ok, rect)
	}
	if err := tt.Click("打开工作区"); err != nil {
		t.Fatalf("点击打开工作区（手输路径）失败：%v", err)
	}
	if !reflect.DeepEqual(opened, []string{`E:\repo-a`}) {
		t.Fatalf("打开工作区仍应把当前输入信号值交给 OpenWorkspace：%v", opened)
	}
}
