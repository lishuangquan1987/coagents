package ui

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

type m3DefaultAgentFake struct {
	proj     Projection
	cmds     []Command
	failKind string
	failErr  error
}

func (f *m3DefaultAgentFake) Submit(cmd Command) error {
	if f.failErr != nil && (f.failKind == "" || f.failKind == cmd.Kind) {
		return f.failErr
	}
	f.cmds = append(f.cmds, cmd)
	target := cmd.SessionID
	if target == "" {
		target = f.proj.ActiveSessionID
	}
	for i := range f.proj.Sessions {
		s := &f.proj.Sessions[i]
		if s.ID != target {
			continue
		}
		switch cmd.Kind {
		case "set-default-role":
			s.DefaultRole = cmd.Role
		case "set-model":
			s.Model = cmd.Model
		case "set-driver":
			s.DriverID = cmd.DriverID
		case "submit-input":
			s.Frozen = true
		}
	}
	return nil
}

func (f *m3DefaultAgentFake) Projection() Projection { return f.proj }

func newM3DefaultAgentUIEnv(frozen bool) (*m3DefaultAgentFake, *M3Controller) {
	proj := p7UIProjection(false)
	proj.ActiveSessionID = "s2"
	proj.Sessions[1].DefaultRole = "analyst"
	proj.Sessions[1].Model = "model-a"
	proj.Sessions[1].DriverID = "dsh-a"
	proj.Sessions[1].Frozen = frozen
	eng := &m3DefaultAgentFake{proj: proj}
	return eng, NewM3Controller(eng)
}

// TestM3DefaultAgentOptionsAndReasons 覆盖实例下拉只列 available、首项跟随默认，以及当前值不可用/
// 未登记时仍真实展示当前值及原因（不静默变空、不自动换入口）；无 available 时给出真实禁用原因。
func TestM3DefaultAgentOptionsAndReasons(t *testing.T) {
	instances := p7UIProjection(false).Discovery.Instances
	items := m3DefaultAgentInstanceOptions(instances, "")
	if len(items) != 4 || items[0].Label != m3DefaultAgentFollowLabel || items[0].Value != "" {
		t.Fatalf("默认选项应为跟随默认 + 3 个 available 实例：%+v", items)
	}
	for _, it := range items[1:] {
		if it.Value == "dsh-pending" || it.Value == "dsh-broken" {
			t.Fatalf("不可用实例不应列为可选项：%+v", it)
		}
	}

	items = m3DefaultAgentInstanceOptions(instances, "dsh-pending")
	last := items[len(items)-1]
	if last.Value != "dsh-pending" || !strings.Contains(last.Label, "当前值不可用") ||
		!strings.Contains(last.Label, "pending-driver") || !strings.Contains(last.Label, "等待校准") {
		t.Fatalf("当前实例不可用时应展示带状态/原因的当前值项：%+v", last)
	}
	for _, it := range items {
		if it.Value == "dsh-broken" {
			t.Fatalf("非当前的不可用实例不应出现：%+v", it)
		}
	}
	items = m3DefaultAgentInstanceOptions(instances, "dsh-missing")
	last = items[len(items)-1]
	if last.Value != "dsh-missing" || !strings.Contains(last.Label, "当前值未登记") {
		t.Fatalf("当前实例未登记时应真实展示当前值：%+v", last)
	}
	items = m3DefaultAgentInstanceOptions(instances, "dsh-a")
	count := 0
	for _, it := range items {
		if it.Value == "dsh-a" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("当前 available 实例不应重复出现：%+v", items)
	}

	if !m3DefaultAgentHasAvailable(instances) || m3DefaultAgentHasAvailable([]DriverInstance{instances[3], instances[4]}) {
		t.Fatal("available 判定应依据真实状态")
	}
	noAvailable := m3DefaultAgentUnavailableText([]DriverInstance{instances[3]})
	if !strings.Contains(noAvailable, "没有 available") || !strings.Contains(noAvailable, "dsh-pending") || !strings.Contains(noAvailable, "等待校准") {
		t.Fatalf("无可用实例原因缺失真实状态：%q", noAvailable)
	}
	if empty := m3DefaultAgentUnavailableText(nil); !strings.Contains(empty, "没有已登记实例") {
		t.Fatalf("无已登记实例原因不实：%q", empty)
	}
	if msg := m3DefaultAgentCurrentUnavailableText(instances, "dsh-a"); msg != "" {
		t.Fatalf("当前 available 实例不应报不可用：%q", msg)
	}
	if msg := m3DefaultAgentCurrentUnavailableText(instances, "dsh-broken"); !strings.Contains(msg, "broken") || !strings.Contains(msg, "入口损坏") {
		t.Fatalf("当前 broken 实例原因应展示状态/原因：%q", msg)
	}
}

// TestM3DefaultAgentControllerSwitch 覆盖 M3 默认实例切换：兼容模型保留；不兼容模型先 set-model ""
// 再 set-driver；不支持 ModelOverride 的实例同样清模型；默认 actions 已接线；切换期间不发 submit。
func TestM3DefaultAgentControllerSwitch(t *testing.T) {
	t.Run("incompatible model cleared then driver", func(t *testing.T) {
		eng, c := newM3DefaultAgentUIEnv(false)
		actions := defaultM3Actions(c, M3Actions{})
		if actions.SelectDriver == nil {
			t.Fatal("defaultM3Actions 未接线 SelectDriver")
		}
		actions.SelectDriver("dsh-b")
		want := []Command{
			{Kind: "set-model", SessionID: "s2", Model: ""},
			{Kind: "set-driver", SessionID: "s2", DriverID: "dsh-b"},
		}
		if !reflect.DeepEqual(eng.cmds, want) {
			t.Fatalf("切到不兼容实例应先清模型再切实例：got=%+v want=%+v", eng.cmds, want)
		}
		if v := c.View(); v.DriverID != "dsh-b" || v.Model != "" || v.Frozen {
			t.Fatalf("切换后草稿默认实例/模型不正确：%+v", v)
		}
		for _, cmd := range eng.cmds {
			if cmd.Kind == "submit-input" || cmd.Kind == "open-workspace" || cmd.Kind == "new-session" {
				t.Fatalf("默认实例切换不得提交/新建会话：%+v", cmd)
			}
		}
	})

	t.Run("compatible model retained", func(t *testing.T) {
		eng, c := newM3DefaultAgentUIEnv(false)
		if err := c.SetDefaultModel("model-b"); err != nil {
			t.Fatalf("SetDefaultModel(model-b): %v", err)
		}
		eng.cmds = nil
		if err := c.SelectDefaultDriver("dsh-b"); err != nil {
			t.Fatalf("SelectDefaultDriver(dsh-b): %v", err)
		}
		if len(eng.cmds) != 1 || eng.cmds[0].Kind != "set-driver" || eng.cmds[0].DriverID != "dsh-b" {
			t.Fatalf("兼容模型不应被清：%+v", eng.cmds)
		}
		if v := c.View(); v.DriverID != "dsh-b" || v.Model != "model-b" {
			t.Fatalf("兼容模型切换后状态：driver=%q model=%q", v.DriverID, v.Model)
		}
	})

	t.Run("instance without model override clears model", func(t *testing.T) {
		eng, c := newM3DefaultAgentUIEnv(false)
		if err := c.SelectDefaultDriver("dsh-follow"); err != nil {
			t.Fatalf("SelectDefaultDriver(dsh-follow): %v", err)
		}
		want := []Command{
			{Kind: "set-model", SessionID: "s2", Model: ""},
			{Kind: "set-driver", SessionID: "s2", DriverID: "dsh-follow"},
		}
		if !reflect.DeepEqual(eng.cmds, want) {
			t.Fatalf("不支持 ModelOverride 的实例应清模型：got=%+v want=%+v", eng.cmds, want)
		}
		if v := c.View(); v.DriverID != "dsh-follow" || v.Model != "" {
			t.Fatalf("切到 follow 实例后状态：driver=%q model=%q", v.DriverID, v.Model)
		}
	})

	t.Run("driver failure restores old model and reports error", func(t *testing.T) {
		eng, c := newM3DefaultAgentUIEnv(false)
		sentinel := errors.New("set-driver 写入失败")
		eng.failKind, eng.failErr = "set-driver", sentinel
		if err := c.SelectDefaultDriver("dsh-b"); !errors.Is(err, sentinel) {
			t.Fatalf("应返回原始驱动错误：%v", err)
		}
		want := []Command{
			{Kind: "set-model", SessionID: "s2", Model: ""},
			{Kind: "set-model", SessionID: "s2", Model: "model-a"},
		}
		if !reflect.DeepEqual(eng.cmds, want) {
			t.Fatalf("驱动失败后应尽力恢复原模型：got=%+v want=%+v", eng.cmds, want)
		}
		v := c.View()
		if v.DriverID != "dsh-a" || v.Model != "model-a" {
			t.Fatalf("失败后原实例/模型应保留：driver=%q model=%q", v.DriverID, v.Model)
		}
		if !strings.Contains(v.Notice, sentinel.Error()) {
			t.Fatalf("回滚成功后仍应显示原始失败提示：%q", v.Notice)
		}
	})

	t.Run("model clear failure keeps both", func(t *testing.T) {
		eng, c := newM3DefaultAgentUIEnv(false)
		sentinel := errors.New("set-model 清空失败")
		eng.failKind, eng.failErr = "set-model", sentinel
		if err := c.SelectDefaultDriver("dsh-b"); !errors.Is(err, sentinel) {
			t.Fatalf("应返回清模型错误：%v", err)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("清模型失败时不得继续切实例：%+v", eng.cmds)
		}
		if v := c.View(); v.DriverID != "dsh-a" || v.Model != "model-a" {
			t.Fatalf("清模型失败应保留原实例/模型：driver=%q model=%q", v.DriverID, v.Model)
		}
	})

	t.Run("frozen selector rejects without commands", func(t *testing.T) {
		eng, c := newM3DefaultAgentUIEnv(true)
		if v := c.View(); !v.Frozen || v.CanEditSelectors {
			t.Fatalf("冻结会话必须只读：frozen=%v editable=%v", v.Frozen, v.CanEditSelectors)
		}
		if err := c.SelectDefaultDriver("dsh-b"); !errors.Is(err, ErrFrozenSession) {
			t.Fatalf("冻结后切换默认实例应被 ErrFrozenSession 拒绝：%v", err)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("冻结后不得发送任何草稿命令：%+v", eng.cmds)
		}
		if v := c.View(); v.DriverID != "dsh-a" || v.Model != "model-a" || !v.Frozen {
			t.Fatalf("冻结会话状态不得改变：%+v", v)
		}
	})

	t.Run("other session draft isolated", func(t *testing.T) {
		eng, c := newM3DefaultAgentUIEnv(false)
		if err := c.SelectDefaultDriver("dsh-b"); err != nil {
			t.Fatalf("SelectDefaultDriver(dsh-b): %v", err)
		}
		s1 := eng.proj.Sessions[0]
		if s1.ID != "s1" || s1.Frozen != true || s1.DriverID != "" || s1.Model != "" {
			t.Fatalf("旧冻结会话不得被草稿修改：%+v", s1)
		}
		if err := c.SelectSession("s1"); err != nil {
			t.Fatalf("SelectSession(s1): %v", err)
		}
		if v := c.View(); !v.Frozen || v.CanEditSelectors || v.DriverID != "" {
			t.Fatalf("切到旧冻结会话应为只读原状态：%+v", v)
		}
	})

	t.Run("no active session rejects without local ghost draft", func(t *testing.T) {
		eng := &m3DefaultAgentFake{proj: Projection{
			Workspaces: []string{`E:\repo`},
			Discovery:  p7UIProjection(false).Discovery,
		}}
		c := NewM3Controller(eng)
		if err := c.SelectDefaultDriver("dsh-b"); !errors.Is(err, ErrNoSession) {
			t.Fatalf("无活动会话时应返回 ErrNoSession：%v", err)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("无活动会话不得写入本地 drafts 或发送命令：%+v", eng.cmds)
		}
		if v := c.View(); v.ActiveSessionID != "" || v.DefaultInstanceID != "" || !strings.Contains(v.Notice, ErrNoSession.Error()) {
			t.Fatalf("无活动会话不得显示幽灵默认实例，应提示先打开工作区：%+v", v)
		}
		// 根视图在无活动会话时禁用默认 agent 选择并给出真实提示（不是可编辑后静默丢失）。
		tt := myui.NewTester(func() { renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil) }, 1024, 768)
		defer tt.Close()
		tt.Frame()
		if !tt.HasText("尚未打开工作区/活动草稿") {
			t.Fatalf("无活动会话时根视图应显示默认 agent 暂不可选提示；texts=%v", tt.Texts())
		}
	})
}

// TestM3DefaultAgentTesterSelectAndRefresh 用 MyGo Tester 点击实例下拉、选择 available 实例并刷新：
// 真实点击路径驱动默认 actions -> M3Controller -> 草稿命令；不兼容模型被清且刷新后显示新实例。
func TestM3DefaultAgentTesterSelectAndRefresh(t *testing.T) {
	eng, c := newM3DefaultAgentUIEnv(false)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	if err := tt.Click("dsh-a（DSH A）"); err != nil {
		t.Fatalf("打开默认实例下拉失败: %v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("dsh-b（DSH B）"); err != nil {
		t.Fatalf("点击可用实例选项失败: %v；texts=%v", err, tt.Texts())
	}
	bump()
	want := []Command{
		{Kind: "set-model", SessionID: "s2", Model: ""},
		{Kind: "set-driver", SessionID: "s2", DriverID: "dsh-b"},
	}
	if !reflect.DeepEqual(eng.cmds, want) {
		t.Fatalf("Tester 点击应走真实默认 actions 并清不兼容模型：got=%+v want=%+v", eng.cmds, want)
	}
	v := c.View()
	if v.DriverID != "dsh-b" || v.Model != "" {
		t.Fatalf("点击后视图应刷新为新实例/跟随模型：driver=%q model=%q", v.DriverID, v.Model)
	}
	if !tt.HasText("dsh-b（DSH B）") {
		t.Fatalf("点击并刷新后下拉触发文案应显示新实例；texts=%v", tt.Texts())
	}
	if tt.HasText("dsh-pending（DSH Pending）") {
		t.Fatalf("展开列表不应列出不可用实例；texts=%v", tt.Texts())
	}
}

// TestM3DefaultAgentLocalEngineDraftCommands 验证默认 LocalEngine 的草稿契约：M3 默认选择器发出的
// set-model/set-driver 真实更新本地草稿（含不兼容模型清空），不冻结会话、不产生 run。
func TestM3DefaultAgentLocalEngineDraftCommands(t *testing.T) {
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
	sp := SessionProjection{
		ID: "local-s1", Dir: `E:\repo`, Frozen: false, DefaultRole: "analyst",
		Model: "model-a", DriverID: "dsh-a", DefaultInstanceID: "dsh-a",
	}
	eng.mu.Lock()
	eng.proj.ActiveSessionID = sp.ID
	eng.proj.Sessions = []SessionProjection{sp}
	eng.proj.Discovery.Instances = p7UIProjection(false).Discovery.Instances
	eng.sessions[sp.ID] = &localSession{proj: sp}
	eng.mu.Unlock()
	m3 := NewM3Controller(eng)
	before := m3.View()
	if before.Frozen || !before.CanEditSelectors || before.DefaultInstanceID != "dsh-a" {
		t.Fatalf("LocalEngine 草稿前置应可选且当前实例为 dsh-a：%+v", before)
	}
	if err := m3.SelectDefaultDriver("dsh-b"); err != nil {
		t.Fatalf("LocalEngine SelectDefaultDriver(dsh-b): %v", err)
	}
	after := m3.View()
	if after.Frozen || after.DefaultInstanceID != "dsh-b" || after.Model != "" {
		t.Fatalf("LocalEngine 应清除不兼容模型并更新草稿实例：%+v", after)
	}
	p := eng.Projection()
	if len(p.Sessions) != 1 || p.Sessions[0].ID != sp.ID || p.Sessions[0].Frozen ||
		p.Sessions[0].DriverID != "dsh-b" || p.Sessions[0].Model != "" || p.Sessions[0].Run != nil {
		t.Fatalf("LocalEngine 应只更新未冻结草稿字段：%+v", p.Sessions)
	}
}

// TestM3DefaultAgentLocalEngineNewSessionSetsDefaultInstance 验证 LocalEngine 创建草稿时把显式 DriverID
// 同时写入 DefaultInstanceID，保持与 workbench 草稿投影和“草稿=显式实例”合同一致。
func TestM3DefaultAgentLocalEngineNewSessionSetsDefaultInstance(t *testing.T) {
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
	if err := eng.Submit(Command{Kind: "new-session", Workspace: t.TempDir(), DriverID: "dsh-b"}); err != nil {
		t.Fatalf("LocalEngine new-session: %v", err)
	}
	p := eng.Projection()
	if len(p.Sessions) != 1 || p.Sessions[0].DriverID != "dsh-b" || p.Sessions[0].DefaultInstanceID != "dsh-b" {
		t.Fatalf("LocalEngine 新草稿应保留显式 DriverID 并同步 DefaultInstanceID：%+v", p.Sessions)
	}
	v := NewM3Controller(eng).View()
	if v.DriverID != "dsh-b" || v.DefaultInstanceID != "dsh-b" {
		t.Fatalf("M3View 应看到新草稿的默认实例：driver=%q default=%q", v.DriverID, v.DefaultInstanceID)
	}
}
