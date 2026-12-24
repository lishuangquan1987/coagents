package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
)

// m3StubEngine 是 M1Engine 的最小可记录替身；可选能力由外层类型显式实现，
// 用来分别覆盖「引擎未提供能力」与「引擎提供能力」两条路径。
type m3StubEngine struct {
	mu   sync.Mutex
	proj Projection
	cmds []Command
}

func (f *m3StubEngine) Submit(cmd Command) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, cmd)
	if cmd.Kind == "cancel" {
		for i := range f.proj.Sessions {
			if f.proj.Sessions[i].ID == cmd.SessionID && f.proj.Sessions[i].Run != nil {
				f.proj.Sessions[i].Run.Status = "cancelling"
				f.proj.Sessions[i].Run.StopEvidence = "cancel-request-sent"
			}
		}
	}
	return nil
}

func (f *m3StubEngine) Projection() Projection {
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

func (f *m3StubEngine) commands() []Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Command(nil), f.cmds...)
}

// m3DetailEngine 只实现 M3SessionDetail（没有 prompt 原文读取、没有 step 动作能力）。
type m3DetailEngine struct {
	*m3StubEngine
	detailMu sync.Mutex
	live     DetailLiveState
	claims   DetailClaims
	items    []DetailItemView
}

func (f *m3DetailEngine) M3SessionDetail(runID, memberID string) (DetailLiveState, DetailClaims, []DetailItemView) {
	f.detailMu.Lock()
	defer f.detailMu.Unlock()
	return f.live, f.claims, append([]DetailItemView(nil), f.items...)
}

// m3StepEngine 在详情引擎基础上实现可选 step 动作能力。
type m3StepEngine struct {
	*m3DetailEngine
	stepMu    sync.Mutex
	stepCalls []DetailCommand
	stepErr   error
}

func (f *m3StepEngine) SubmitDetailAction(cmd DetailCommand) error {
	f.stepMu.Lock()
	defer f.stepMu.Unlock()
	f.stepCalls = append(f.stepCalls, cmd)
	return f.stepErr
}

func (f *m3StepEngine) stepActions() []DetailCommand {
	f.stepMu.Lock()
	defer f.stepMu.Unlock()
	return append([]DetailCommand(nil), f.stepCalls...)
}

// m3PromptEngine 只额外实现 prompt 原文读取能力（没有 step 动作能力），用于验证复制路径与默认剪贴板。
type m3PromptEngine struct {
	*m3DetailEngine
	promptMu  sync.Mutex
	prompt    string
	hasPrompt bool
}

func (f *m3PromptEngine) M3RunPrompt(runID string) (string, bool) {
	f.promptMu.Lock()
	defer f.promptMu.Unlock()
	if !f.hasPrompt {
		return "", false
	}
	return f.prompt, true
}

func (f *m3PromptEngine) setPrompt(prompt string, hasPrompt bool) {
	f.promptMu.Lock()
	f.prompt = prompt
	f.hasPrompt = hasPrompt
	f.promptMu.Unlock()
}

func seedLocalRun(t *testing.T, eng *LocalEngine, sid string, run *RunProjection, cancel context.CancelFunc) {
	t.Helper()
	eng.mu.Lock()
	defer eng.mu.Unlock()
	s, ok := eng.sessions[sid]
	if !ok {
		t.Fatalf("seedLocalRun: session %q not found", sid)
	}
	s.proj.Frozen = true
	if run.Model != "" {
		s.proj.Model = run.Model
	}
	if run.DriverID != "" {
		s.proj.DriverID = run.DriverID
	}
	s.proj.FrozenSummary = "测试预置运行状态（不启动真实驱动）"
	s.proj.Run = run
	s.cancel = cancel
	eng.writeSessionToListLocked(s)
}

func TestM3DefaultActionsWireDetailAndRunAction(t *testing.T) {
	c := NewM3Controller(&m3StubEngine{})
	actions := defaultM3Actions(c, M3Actions{})
	if actions.DetailAction == nil {
		t.Fatal("defaultM3Actions 必须接线 DetailAction，否则详情面板点击无动作")
	}
	if actions.RunAction == nil {
		t.Fatal("defaultM3Actions 必须接线 RunAction，否则运行页动作入口无动作")
	}

	// 调用方显式注入的 Action 不得被默认接线覆盖。
	customDetail, customRun := "", ""
	custom := defaultM3Actions(c, M3Actions{
		DetailAction: func(id string) { customDetail = id },
		RunAction:    func(id string) { customRun = id },
	})
	custom.DetailAction("copy-prompt")
	custom.RunAction("cancel")
	if customDetail != "copy-prompt" || customRun != "cancel" {
		t.Fatalf("显式注入的 DetailAction/RunAction 被覆盖：%q %q", customDetail, customRun)
	}
}

func TestM3CopyPromptCopiesExactPersistedPrompt(t *testing.T) {
	repo := initGitRepo(t)
	globalDir := t.TempDir()
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
	// 指向不存在的 dsh 入口：轮次快速失败，但 prompt 原文必须在启动时已真实落盘，不依赖真实模型。
	eng.mu.Lock()
	eng.proj.Discovery.Instances = []DriverInstance{{
		ID: "dsh-missing", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH",
		Path: filepath.Join(t.TempDir(), "no-such-dsh.exe"), Status: agent.AgentAvailable,
		Caps: agent.Caps{Sandbox: true},
	}}
	eng.mu.Unlock()

	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	sid := eng.Projection().ActiveSessionID
	rawPrompt := "  首行保留前导空白  \r\n第二行：多行 + αβγ\t\n  缩进保留  \n\n尾随空行与空格保留  \n\n"
	if err := eng.Submit(Command{Kind: "submit-input", SessionID: sid, Text: rawPrompt}); err != nil {
		t.Fatalf("submit-input: %v", err)
	}
	waitRunFinished(t, eng, sid)
	sess, ok := findSessionProjection(eng.Projection(), sid)
	if !ok || sess.Run == nil || sess.Run.RunID == "" {
		t.Fatalf("运行结束后缺少 run 投影：%+v", sess)
	}
	runID := sess.Run.RunID

	promptPath := filepath.Join(globalDir, "runs", runID, "prompt.txt")
	onDisk, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("prompt 原文必须按 run 归档持久化到 %s: %v", promptPath, err)
	}
	if string(onDisk) != rawPrompt {
		t.Fatalf("持久化 prompt 必须保留原字节（不 trim/不改多行）：\n got=%q\nwant=%q", string(onDisk), rawPrompt)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(promptPath)
		if err != nil {
			t.Fatalf("stat prompt: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("prompt 归档权限应为 0600，实际 %04o", perm)
		}
	}
	gotPrompt, ok := eng.M3RunPrompt(runID)
	if !ok || gotPrompt != rawPrompt {
		t.Fatalf("M3RunPrompt 必须逐字节返回原文：ok=%v got=%q", ok, gotPrompt)
	}
	if _, ok := eng.M3RunPrompt("run-absent"); ok {
		t.Fatal("不存在的 run 不应读到 prompt")
	}
	if _, ok := eng.M3RunPrompt("../escape"); ok {
		t.Fatal("非法 runID 不得读出归档目录以外的文件")
	}

	c := NewM3Controller(eng)
	var copied []string
	c.SetClipboard(func(text string) error {
		copied = append(copied, text)
		return nil
	})
	c.OpenMember("analyst")
	v := c.View()
	copyBtn, ok := findActionButton(v.DetailView.Actions, DetailActionCopyPrompt)
	if !ok || copyBtn.Disabled {
		t.Fatalf("真实 LocalEngine 已存 prompt 时复制按钮应可用：%+v", copyBtn)
	}
	if err := c.DetailAction(DetailActionCopyPrompt); err != nil {
		t.Fatalf("DetailAction(copy-prompt): %v", err)
	}
	if len(copied) != 1 || copied[0] != rawPrompt {
		t.Fatalf("剪贴板必须收到精确 prompt 原文：writes=%d got=%q", len(copied), copied)
	}
	got, ok := c.CopiedPrompt(runID)
	if !ok || got != rawPrompt {
		t.Fatalf("CopiedPrompt 应记录本次成功复制的原文：ok=%v got=%q", ok, got)
	}
	if _, ok := c.CopiedPrompt("run-other"); ok {
		t.Fatal("CopiedPrompt 只能命中最近一次成功复制的 run")
	}
	if notice := c.View().Notice; !strings.Contains(notice, "已复制") {
		t.Fatalf("复制成功后应有提示：%q", notice)
	}

	// 剪贴板真实写入失败必须返回错误并提示，不得吞掉失败或伪装成功。
	sentinel := errors.New("clipboard locked")
	attempts := 0
	c.SetClipboard(func(string) error {
		attempts++
		return sentinel
	})
	err = c.DetailAction(DetailActionCopyPrompt)
	if err == nil || !errors.Is(err, sentinel) {
		t.Fatalf("剪贴板失败必须返回包装错误：%v", err)
	}
	if attempts != 1 {
		t.Fatalf("剪贴板写入器应被调用一次：%d", attempts)
	}
	if notice := c.View().Notice; !strings.Contains(notice, "剪贴板") {
		t.Fatalf("剪贴板失败应写入 UI 提示：%q", notice)
	}
}

func TestM3CopyPromptDisabledWhenPromptMissing(t *testing.T) {
	repo := initGitRepo(t)
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir(), ScopeGate: &recordingScopeGate{}})
	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	sid := eng.Projection().ActiveSessionID
	runID := "run-local-no-prompt"
	seedLocalRun(t, eng, sid, &RunProjection{
		RunID: runID, Status: "completed", ExitCode: 0, HasExitCode: true,
		Model: "跟随 CLI 默认", Driver: "dsh-native", DriverID: "dsh-native",
	}, nil)

	c := NewM3Controller(eng)
	clipboardWrites := 0
	c.SetClipboard(func(string) error {
		clipboardWrites++
		return nil
	})
	c.OpenMemberDetail("analyst", runID+":analyst", runID, DetailLiveState{}, DetailClaims{})
	v := c.View()
	copyBtn, ok := findActionButton(v.DetailView.Actions, DetailActionCopyPrompt)
	if !ok || !copyBtn.Disabled || copyBtn.Reason == "" {
		t.Fatalf("没有持久化 prompt 时复制按钮必须 disabled 并给出原因：%+v", copyBtn)
	}
	if err := c.DetailAction(DetailActionCopyPrompt); err == nil {
		t.Fatal("禁用复制按钮被点击必须返回错误")
	}
	if clipboardWrites != 0 {
		t.Fatalf("禁用复制按钮不得写剪贴板：%d", clipboardWrites)
	}
	if _, ok := c.CopiedPrompt(runID); ok {
		t.Fatal("未复制不得记录成功结果")
	}
	if notice := c.View().Notice; !strings.Contains(notice, "prompt") {
		t.Fatalf("禁用原因应写入 UI 提示：%q", notice)
	}
}

func TestM3DetailActionsRefuseUnsupportedEngineCapabilities(t *testing.T) {
	stub := &m3StubEngine{proj: Projection{
		ActiveSessionID: "s1",
		Sessions:        []SessionProjection{{ID: "s1", Dir: `E:\repo`, Run: &RunProjection{RunID: "run-1", Status: "cancelled"}}},
	}}
	eng := &m3DetailEngine{
		m3StubEngine: stub,
		live: DetailLiveState{
			RunID: "run-1", MemberID: "coder.c1", StepID: "step-1", StepMemberID: "coder.c1",
			Status: "cancelled", PromptStored: true,
			ProcessTreeReaped: true, ClosedOutputs: true, ToolsStopped: true, EffectsStopped: true,
		},
		claims: DetailClaims{AllowViewPrompt: true, AllowCancel: true, AllowRetry: true, AllowRework: true},
	}
	c := NewM3Controller(eng)
	clipboardWrites := 0
	c.SetClipboard(func(string) error {
		clipboardWrites++
		return nil
	})
	c.OpenMemberDetail("coder.c1", "step-1", "run-1", DetailLiveState{}, DetailClaims{})
	v := c.View()
	if !v.DetailOpen {
		t.Fatal("详情应处于打开状态")
	}
	for _, id := range []string{DetailActionCopyPrompt, DetailActionRetry, DetailActionRework} {
		b, ok := findActionButton(v.DetailView.Actions, id)
		if !ok {
			t.Fatalf("缺少动作按钮 %s", id)
		}
		if !b.Disabled {
			t.Fatalf("引擎未实现对应可选接口时 %s 绝不能 enabled：%+v", id, b)
		}
		if b.Reason == "" || !strings.Contains(b.Reason, "未提供") {
			t.Fatalf("%s 禁用原因应明确说明引擎未提供能力：%+v", id, b)
		}
	}

	for _, id := range []string{DetailActionCopyPrompt, DetailActionRetry, DetailActionRework, "pause"} {
		if err := c.DetailAction(id); err == nil {
			t.Fatalf("引擎不支持的详情动作 %q 必须被拒绝", id)
		}
	}
	if clipboardWrites != 0 {
		t.Fatalf("引擎不支持读取 prompt 时不得写剪贴板：%d", clipboardWrites)
	}
	if cmds := stub.commands(); len(cmds) != 0 {
		t.Fatalf("被拒绝的详情动作不得向引擎发任何命令：%+v", cmds)
	}
	if _, ok := c.CopiedPrompt("run-1"); ok {
		t.Fatal("引擎不支持复制时不得记录成功结果")
	}
	if c.View().Notice == "" {
		t.Fatal("被拒绝的动作必须留下可见提示")
	}
}

func TestM3DetailCancelTargetsExactlyTheRoutedRun(t *testing.T) {
	stub := &m3StubEngine{proj: Projection{
		ActiveSessionID: "s-active",
		Sessions: []SessionProjection{
			{ID: "s-active", Dir: `E:\repo`, Run: &RunProjection{RunID: "run-active", Status: "running"}},
			{ID: "s-detail", Dir: `E:\repo`, Run: &RunProjection{RunID: "run-detail", Status: "running"}},
		},
	}}
	eng := &m3DetailEngine{
		m3StubEngine: stub,
		live: DetailLiveState{
			RunID: "run-detail", MemberID: "coder.c1", StepID: "step-1", StepMemberID: "coder.c1",
			Status: "running", PromptStored: true,
		},
		claims: DetailClaims{AllowViewPrompt: true, AllowCancel: true},
	}
	c := NewM3Controller(eng)
	c.OpenMemberDetail("coder.c1", "step-1", "run-detail", DetailLiveState{}, DetailClaims{})
	v := c.View()
	cancelBtn, ok := findActionButton(v.DetailView.Actions, DetailActionCancel)
	if !ok || cancelBtn.Disabled {
		t.Fatalf("运行中的详情路由取消按钮应可用：%+v", cancelBtn)
	}
	if err := c.DetailAction(DetailActionCancel); err != nil {
		t.Fatalf("DetailAction(cancel): %v", err)
	}
	cmds := stub.commands()
	if len(cmds) != 1 || cmds[0].Kind != "cancel" || cmds[0].SessionID != "s-detail" {
		t.Fatalf("取消必须只提交给详情路由 run 所属会话 s-detail：%+v", cmds)
	}
	p := stub.Projection()
	active, _ := findSessionProjection(p, "s-active")
	detail, _ := findSessionProjection(p, "s-detail")
	if active.Run.Status != "running" || active.Run.StopEvidence != "" {
		t.Fatalf("不得误取消活动会话的另一个 run：%+v", active.Run)
	}
	if detail.Run.Status != "cancelling" || detail.Run.StopEvidence == "" {
		t.Fatalf("目标 run 的投影应变为 cancelling 并保留取消请求证据：%+v", detail.Run)
	}

	// 取消请求后（尚未证实停止）最新 View 必须禁用取消并保留未证实语义。
	eng.detailMu.Lock()
	eng.live.Status = "cancelling"
	eng.live.CancelRequested = true
	eng.detailMu.Unlock()
	v2 := c.View()
	cancelBtn2, _ := findActionButton(v2.DetailView.Actions, DetailActionCancel)
	if !cancelBtn2.Disabled || !strings.Contains(cancelBtn2.Reason, "非正在运行") {
		t.Fatalf("cancelling 状态下取消按钮必须禁用并说明非正在运行：%+v", cancelBtn2)
	}
	if v2.DetailView.Stop.Stopped || v2.DetailView.Stop.SafeCancelled {
		t.Fatalf("仅发出取消请求不得显示已停止：%+v", v2.DetailView.Stop)
	}
	if err := c.DetailAction(DetailActionCancel); err == nil {
		t.Fatal("已禁用取消按钮再次点击必须返回错误")
	}
	if len(stub.commands()) != 1 {
		t.Fatalf("禁用取消不得再发命令：%+v", stub.commands())
	}

	// 路由 run 不在投影里时，即使 live 声称仍在运行，也不得退回活动会话误取消其它 run。
	eng.detailMu.Lock()
	eng.live.Status = "running"
	eng.live.CancelRequested = false
	eng.detailMu.Unlock()
	c2 := NewM3Controller(eng)
	c2.OpenMemberDetail("coder.c1", "step-1", "run-ghost", DetailLiveState{}, DetailClaims{})
	v3 := c2.View()
	ghostBtn, ok := findActionButton(v3.DetailView.Actions, DetailActionCancel)
	if !ok || ghostBtn.Disabled {
		t.Fatalf("前置：替身 live 声称运行中时按钮应可点，才能验证命令前的路由校验：%+v", ghostBtn)
	}
	if err := c2.DetailAction(DetailActionCancel); err == nil {
		t.Fatal("路由 run 不在投影中时必须拒绝取消，不能退回活动会话")
	}
	if len(stub.commands()) != 1 {
		t.Fatalf("路由不匹配时不得发送取消命令：%+v", stub.commands())
	}
	if active, _ := findSessionProjection(stub.Projection(), "s-active"); active.Run.Status != "running" {
		t.Fatalf("路由不匹配时活动会话的 run 不得被误取消：%+v", active.Run)
	}
}

func TestM3DetailCancelOnLocalEngineKeepsStopUnproven(t *testing.T) {
	repo := initGitRepo(t)
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir(), ScopeGate: &recordingScopeGate{}})
	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	sid := eng.Projection().ActiveSessionID
	runID := "run-local-cancel-1"
	var cancelCalls atomic.Int32
	seedLocalRun(t, eng, sid, &RunProjection{
		RunID: runID, Status: "running",
		Model: "跟随 CLI 默认", Driver: "dsh-native", DriverID: "dsh-native",
		Caps: agent.Caps{Resume: true},
	}, func() { cancelCalls.Add(1) })

	// 前置：路由 run 不存在时，真实 LocalEngine 不得用活动会话的 run 冒充详情目标。
	ghost := NewM3Controller(eng)
	ghost.OpenMemberDetail("analyst", "step-x", "run-ghost", DetailLiveState{
		RunID: "run-ghost", MemberID: "analyst", StepID: "step-x", StepMemberID: "analyst", Status: "running",
	}, DetailClaims{AllowViewPrompt: true, AllowCancel: true})
	vg := ghost.View()
	ghostBtn, ok := findActionButton(vg.DetailView.Actions, DetailActionCancel)
	if !ok || !ghostBtn.Disabled || !strings.Contains(ghostBtn.Reason, "run 不存在") {
		t.Fatalf("路由 run 不在 LocalEngine 投影中时取消必须禁用并说明 run 不存在：%+v", ghostBtn)
	}
	for _, id := range []string{DetailActionCopyPrompt, DetailActionRetry, DetailActionRework} {
		b, ok := findActionButton(vg.DetailView.Actions, id)
		if !ok || !b.Disabled || !strings.Contains(b.Reason, "run 不存在") {
			t.Fatalf("ghost run 下 %s 必须禁用并给出明确原因（run 不存在/成员不属于）：%+v", id, b)
		}
	}
	if err := ghost.DetailAction(DetailActionCancel); err == nil {
		t.Fatal("路由 run 不在 LocalEngine 投影中时必须拒绝取消")
	}
	if cancelCalls.Load() != 0 {
		t.Fatalf("路由不匹配不得调用任何 run 的取消函数：%d", cancelCalls.Load())
	}
	before, _ := findSessionProjection(eng.Projection(), sid)
	if before.Run == nil || before.Run.Status != "running" || before.Run.StopEvidence != "" {
		t.Fatalf("路由不匹配不得改动真实 run 投影：%+v", before.Run)
	}

	c := NewM3Controller(eng)
	c.OpenMember("analyst")
	v := c.View()
	cancelBtn, ok := findActionButton(v.DetailView.Actions, DetailActionCancel)
	if !ok || cancelBtn.Disabled {
		t.Fatalf("真实 LocalEngine 运行中的 run 取消按钮应可用：%+v", cancelBtn)
	}
	for _, id := range []string{DetailActionRetry, DetailActionRework} {
		b, ok := findActionButton(v.DetailView.Actions, id)
		if !ok || !b.Disabled || b.Reason == "" || !strings.Contains(b.Reason, "未提供") {
			t.Fatalf("真实 LocalEngine 的 %s 必须禁用并说明未提供能力：%+v", id, b)
		}
	}
	if err := c.DetailAction(DetailActionCancel); err != nil {
		t.Fatalf("DetailAction(cancel): %v", err)
	}
	if cancelCalls.Load() != 1 {
		t.Fatalf("取消必须经 LocalEngine 真实取消路径触发且仅一次：%d", cancelCalls.Load())
	}
	sess, ok := findSessionProjection(eng.Projection(), sid)
	if !ok || sess.Run == nil {
		t.Fatalf("取消后缺少 run 投影：%+v", sess)
	}
	if sess.Run.Status != "cancelling" || sess.Run.StopEvidence == "" {
		t.Fatalf("真实 LocalEngine 投影必须变为 cancelling 并记录取消请求证据：%+v", sess.Run)
	}

	v2 := c.View()
	if v2.DetailView.Stop.Stopped || v2.DetailView.Stop.SafeCancelled {
		t.Fatalf("仅请求取消不得把停止未证实标为已停止：%+v", v2.DetailView.Stop)
	}
	if !strings.Contains(v2.DetailView.Stop.Label+v2.DetailView.Stop.WarningBanner, "未证实") {
		t.Fatalf("取消后详情停止视图必须保留「未证实」语义：%+v", v2.DetailView.Stop)
	}
	if !strings.Contains(v2.DetailView.Stop.WarningBanner, "取消已请求") {
		t.Fatalf("取消后详情应显示取消已请求的警告横幅：%+v", v2.DetailView.Stop)
	}
	if v2.StopBanner == "" || !strings.Contains(v2.StopBanner, "停止未证实") {
		t.Fatalf("取消后运行页必须显示停止未证实横幅：%q", v2.StopBanner)
	}
	cancelBtn2, ok := findActionButton(v2.DetailView.Actions, DetailActionCancel)
	if !ok || !cancelBtn2.Disabled || !strings.Contains(cancelBtn2.Reason, "非正在运行") {
		t.Fatalf("取消后取消按钮必须因为非 running 而禁用：%+v", cancelBtn2)
	}
	for _, id := range []string{DetailActionRetry, DetailActionRework} {
		b, ok := findActionButton(v2.DetailView.Actions, id)
		if !ok || !b.Disabled || b.Reason == "" {
			t.Fatalf("取消后停止未证实期间 %s 必须保持禁用并给出原因：%+v", id, b)
		}
	}
	if err := c.DetailAction(DetailActionCancel); err == nil {
		t.Fatal("取消后再次点击必须被拒绝")
	}
	if cancelCalls.Load() != 1 {
		t.Fatalf("已取消后不得重复触发取消：%d", cancelCalls.Load())
	}
}

func TestM3LocalEngineClaimsDisableRetryAndRework(t *testing.T) {
	repo := initGitRepo(t)
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir(), ScopeGate: &recordingScopeGate{}})
	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	sid := eng.Projection().ActiveSessionID
	runID := "run-local-stopped"
	seedLocalRun(t, eng, sid, &RunProjection{
		RunID: runID, Status: "cancelled",
		Model: "跟随 CLI 默认", Driver: "dsh-native", DriverID: "dsh-native",
		Caps:              agent.Caps{Resume: true},
		ProcessTreeReaped: true, OutputsClosed: true, ToolsStopped: true, EffectsStopped: true,
		StopEvidence: "cancel-request-sent", ExitCode: 0, HasExitCode: true,
	}, nil)

	// 即使停止证据齐全且入口声明 Caps.Resume，本地适配层没有 step 重试/打回能力，claims 必须如实拒绝。
	live, claims, _ := eng.M3SessionDetail(runID, "analyst")
	if !live.ProcessTreeReaped || !live.ClosedOutputs || !live.ToolsStopped || !live.EffectsStopped {
		t.Fatalf("测试前置：LocalEngine 应投影出完整停止证据：%+v", live)
	}
	if claims.AllowRetry || claims.AllowRework {
		t.Fatalf("LocalEngine 没有 step 重试/打回能力，claims 不得放行：%+v", claims)
	}
	if claims.RetryReason == "" || !strings.Contains(claims.RetryReason, "未提供") {
		t.Fatalf("LocalEngine 拒绝重试必须给出明确原因：%q", claims.RetryReason)
	}
	if claims.ReworkReason == "" || !strings.Contains(claims.ReworkReason, "未提供") {
		t.Fatalf("LocalEngine 拒绝打回必须给出明确原因：%q", claims.ReworkReason)
	}

	c := NewM3Controller(eng)
	c.OpenMemberDetail("analyst", runID+":analyst", runID, DetailLiveState{}, DetailClaims{})
	v := c.View()
	for _, id := range []string{DetailActionRetry, DetailActionRework} {
		b, ok := findActionButton(v.DetailView.Actions, id)
		if !ok || !b.Disabled || b.Reason == "" || !strings.Contains(b.Reason, "未提供") {
			t.Fatalf("真实 LocalEngine claims 下 %s 必须 disabled 且带明确原因：%+v", id, b)
		}
	}
	before := eng.Projection()
	for _, id := range []string{DetailActionRetry, DetailActionRework} {
		if err := c.DetailAction(id); err == nil {
			t.Fatalf("禁用的 %s 被点击必须返回错误", id)
		}
		if notice := c.View().Notice; !strings.Contains(notice, "未提供") {
			t.Fatalf("拒绝 %s 应把真实原因写入 UI 提示：%q", id, notice)
		}
	}
	after := eng.Projection()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("被拒绝的 retry/rework 不得改变 LocalEngine 投影：\nbefore=%+v\nafter=%+v", before, after)
	}
}

func TestM3StepActionEngineReceivesEnabledRetryAndRework(t *testing.T) {
	stub := &m3StubEngine{proj: Projection{
		ActiveSessionID: "s1",
		Sessions:        []SessionProjection{{ID: "s1", Dir: `E:\repo`}},
	}}
	eng := &m3StepEngine{m3DetailEngine: &m3DetailEngine{
		m3StubEngine: stub,
		live: DetailLiveState{
			RunID: "run-step", MemberID: "coder.c1", StepID: "step-1", StepMemberID: "coder.c1",
			Status:            "cancelled",
			ProcessTreeReaped: true, ClosedOutputs: true, ToolsStopped: true, EffectsStopped: true,
		},
		claims: DetailClaims{AllowRetry: true, AllowRework: true},
	}}
	c := NewM3Controller(eng)
	c.OpenMemberDetail("coder.c1", "step-1", "run-step", DetailLiveState{}, DetailClaims{})
	v := c.View()
	for _, id := range []string{DetailActionRetry, DetailActionRework} {
		b, ok := findActionButton(v.DetailView.Actions, id)
		if !ok || b.Disabled {
			t.Fatalf("引擎实现可选 step 能力且 claims/live 允许时 %s 应 enabled：%+v", id, b)
		}
	}
	if err := c.DetailAction(DetailActionRetry); err != nil {
		t.Fatalf("DetailAction(retry): %v", err)
	}
	if err := c.DetailAction(DetailActionRework); err != nil {
		t.Fatalf("DetailAction(rework): %v", err)
	}
	want := []DetailCommand{
		{ActionID: DetailActionRetry, Kind: DetailActionRetry, RunID: "run-step", MemberID: "coder.c1", StepID: "step-1"},
		{ActionID: DetailActionRework, Kind: DetailActionRework, RunID: "run-step", MemberID: "coder.c1", StepID: "step-1"},
	}
	if got := eng.stepActions(); !reflect.DeepEqual(got, want) {
		t.Fatalf("enabled 的 retry/rework 必须把带完整 run/member/step/actionID 的命令真实转发给引擎：\n got=%+v\nwant=%+v", got, want)
	}

	// 若最新 live 不再满足条件，同一按钮必须按最新 View 重新校验并拒绝，不能沿用点击时的旧状态。
	eng.detailMu.Lock()
	eng.live.ProcessTreeReaped = false
	eng.detailMu.Unlock()
	v2 := c.View()
	retryBtn, ok := findActionButton(v2.DetailView.Actions, DetailActionRetry)
	if !ok || !retryBtn.Disabled || !strings.Contains(retryBtn.Reason, "停止未证实") {
		t.Fatalf("最新 live 缺少停止证据时 retry 必须禁用：%+v", retryBtn)
	}
	beforeCalls := len(eng.stepActions())
	if err := c.DetailAction(DetailActionRetry); err == nil {
		t.Fatal("按钮最新状态为 disabled 时必须拒绝点击")
	}
	if got := len(eng.stepActions()); got != beforeCalls {
		t.Fatalf("disabled 的 retry 不得转发命令：calls=%d want=%d", got, beforeCalls)
	}
	if err := c.DetailAction("pause"); err == nil {
		t.Fatal("未知详情按钮必须被拒绝")
	}
	if got := len(eng.stepActions()); got != beforeCalls {
		t.Fatalf("未知详情按钮不得转发命令：calls=%d want=%d", got, beforeCalls)
	}

	// 引擎真实返回错误时必须向上传播并留下提示，不伪装成功。
	eng.detailMu.Lock()
	eng.live.ProcessTreeReaped = true
	eng.detailMu.Unlock()
	sentinel := errors.New("engine rejected step action")
	eng.stepMu.Lock()
	eng.stepErr = sentinel
	eng.stepMu.Unlock()
	err := c.DetailAction(DetailActionRework)
	if err == nil || !errors.Is(err, sentinel) {
		t.Fatalf("step 动作引擎拒绝时必须返回包装错误：%v", err)
	}
	if notice := c.View().Notice; !strings.Contains(notice, "提交失败") {
		t.Fatalf("step 动作提交失败应写入 UI 提示：%q", notice)
	}
}

func TestM3RunActionOnlyCancelsRunningActiveSession(t *testing.T) {
	stub := &m3StubEngine{proj: Projection{
		ActiveSessionID: "s1",
		Sessions: []SessionProjection{{
			ID: "s1", Dir: `E:\repo`, Frozen: true, DefaultRole: "analyst",
			Run: &RunProjection{RunID: "run-run", Status: "running", Model: "m", Driver: "dsh-native", DriverID: "dsh-native"},
		}},
	}}
	c := NewM3Controller(stub)
	actions := defaultM3Actions(c, M3Actions{})
	v := c.View()
	cancelBtn, ok := findActionButton(v.Buttons, DetailActionCancel)
	if !ok || cancelBtn.Disabled {
		t.Fatalf("运行中的活动会话取消按钮应可用：%+v", cancelBtn)
	}
	for _, id := range []string{DetailActionRetry, DetailActionRework} {
		b, ok := findActionButton(v.Buttons, id)
		if !ok || !b.Disabled || b.Reason == "" || !strings.Contains(b.Reason, "未提供") {
			t.Fatalf("没有运行级能力契约时 %s 必须 disabled 并说明原因：%+v", id, b)
		}
		if err := c.RunAction(id); err == nil {
			t.Fatalf("禁用运行级 %s 必须被 RunAction 拒绝", id)
		}
	}
	// 通过 defaultM3Actions 接线的回调也必须委托给同一校验/真实命令路径。
	actions.RunAction(DetailActionRetry)
	if cmds := stub.commands(); len(cmds) != 0 {
		t.Fatalf("被拒绝的运行级 retry/rework 不得发命令：%+v", cmds)
	}
	actions.RunAction(DetailActionCancel)
	cmds := stub.commands()
	if len(cmds) != 1 || cmds[0].Kind != "cancel" || cmds[0].SessionID != "s1" {
		t.Fatalf("RunAction(cancel) 必须提交活动会话的真实 cancel 命令：%+v", cmds)
	}

	// 已请求取消（cancelling）后运行页取消/重试/打回都必须禁用且不再发命令。
	v2 := c.View()
	cancelBtn2, ok := findActionButton(v2.Buttons, DetailActionCancel)
	if !ok || !cancelBtn2.Disabled || cancelBtn2.Reason == "" {
		t.Fatalf("cancelling 后运行页取消按钮必须禁用：%+v", cancelBtn2)
	}
	if err := c.RunAction(DetailActionCancel); err == nil {
		t.Fatal("cancelling 后再次 RunAction(cancel) 必须被拒绝")
	}
	if err := c.RunAction("pause"); err == nil {
		t.Fatal("未知运行页动作必须被拒绝")
	}
	if len(stub.commands()) != 1 {
		t.Fatalf("被拒绝的运行页动作不得再发命令：%+v", stub.commands())
	}

	// 即使停止证据齐全，没有运行级 retry/rework 能力的引擎仍必须保持禁用，不能留下 enabled 空操作。
	stopped := &m3StubEngine{proj: Projection{
		ActiveSessionID: "s2",
		Sessions: []SessionProjection{{
			ID: "s2", Dir: `E:\repo`, Frozen: true, DefaultRole: "analyst",
			Run: &RunProjection{
				RunID: "run-done", Status: "cancelled",
				ProcessTreeReaped: true, OutputsClosed: true, ToolsStopped: true, EffectsStopped: true,
				StopEvidence: "cancel-request-sent",
			},
		}},
	}}
	c2 := NewM3Controller(stopped)
	v3 := c2.View()
	for _, id := range []string{DetailActionRetry, DetailActionRework} {
		b, ok := findActionButton(v3.Buttons, id)
		if !ok || !b.Disabled || b.Reason == "" {
			t.Fatalf("停止证据齐全也不能让无能力的运行级 %s 变成 enabled：%+v", id, b)
		}
		if err := c2.RunAction(id); err == nil {
			t.Fatalf("停止证据齐全时无能力的运行级 %s 仍必须被拒绝", id)
		}
	}
	if cmds := stopped.commands(); len(cmds) != 0 {
		t.Fatalf("运行级 retry/rework 不得向引擎发任何命令：%+v", cmds)
	}
}

func TestM3LocalEngineSessionDetailRejectsForeignMember(t *testing.T) {
	repo := initGitRepo(t)
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir(), ScopeGate: &recordingScopeGate{}})
	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	sid := eng.Projection().ActiveSessionID
	runID := "run-member-check"
	seedLocalRun(t, eng, sid, &RunProjection{
		RunID: runID, Status: "cancelled", Model: "m", Driver: "d", DriverID: "d",
		ProcessTreeReaped: true, OutputsClosed: true, ToolsStopped: true, EffectsStopped: true,
	}, nil)

	for _, memberID := range []string{"analyst", "analyst.analyst"} {
		live, _, _ := eng.M3SessionDetail(runID, memberID)
		if live.RunID != runID || live.MemberID != memberID {
			t.Fatalf("真实成员 %q 应得到该 run 的 live：%+v", memberID, live)
		}
	}
	for _, foreign := range []string{"reviewer.fake", "analyst.fake", "coder.c1", "other"} {
		live, claims, items := eng.M3SessionDetail(runID, foreign)
		if live.RunID != "" || len(items) != 0 {
			t.Fatalf("伪成员 %q 不得得到 live/items：live=%+v items=%d", foreign, live, len(items))
		}
		if claims.AllowRetry || claims.AllowRework {
			t.Fatalf("伪成员 %q 不得得到 retry/rework 许可：%+v", foreign, claims)
		}
	}

	// 控制器用伪成员打开详情时不得显示可操作按钮（会按 ghost/缺失投影给明确原因）。
	c := NewM3Controller(eng)
	c.OpenMember("reviewer.fake")
	v := c.View()
	for _, id := range []string{DetailActionCopyPrompt, DetailActionCancel, DetailActionRetry, DetailActionRework} {
		b, ok := findActionButton(v.DetailView.Actions, id)
		if !ok || !b.Disabled || b.Reason == "" {
			t.Fatalf("伪成员详情中 %s 必须禁用并说明原因：%+v", id, b)
		}
	}
}

func TestM3SecondRunReopensDetailOpensEngineBubbleAndCopiesNewPrompt(t *testing.T) {
	repo := initGitRepo(t)
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir(), ScopeGate: &recordingScopeGate{}})
	eng.mu.Lock()
	eng.proj.Discovery.Instances = []DriverInstance{{
		ID: "dsh-missing", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH",
		Path: filepath.Join(t.TempDir(), "no-such-dsh.exe"), Status: agent.AgentAvailable,
		Caps: agent.Caps{Sandbox: true},
	}}
	eng.mu.Unlock()
	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	sid := eng.Projection().ActiveSessionID

	c := NewM3Controller(eng)
	var copied []string
	c.SetClipboard(func(text string) error {
		copied = append(copied, text)
		return nil
	})
	prompt1 := "第一轮 prompt R1"
	if err := c.SubmitInput(prompt1); err != nil {
		t.Fatalf("第一轮 SubmitInput: %v", err)
	}
	waitRunFinished(t, eng, sid)
	sess1, ok := findSessionProjection(eng.Projection(), sid)
	if !ok || sess1.Run == nil || sess1.Run.RunID == "" {
		t.Fatalf("第一轮缺少 run 投影：%+v", sess1)
	}
	run1 := sess1.Run.RunID
	if v := c.View(); v.ChatRunID != run1 {
		t.Fatalf("首轮后 ChatRunID 应指向 R1：got=%q want=%q", v.ChatRunID, run1)
	}

	prompt2 := "  第二轮 prompt R2 保留前导空白  \n第二行保留尾随空格  \n"
	if err := c.SubmitInput(prompt2); err != nil {
		t.Fatalf("第二轮 SubmitInput: %v", err)
	}
	waitRunFinished(t, eng, sid)
	sess2, ok := findSessionProjection(eng.Projection(), sid)
	if !ok || sess2.Run == nil || sess2.Run.RunID == "" {
		t.Fatalf("第二轮缺少 run 投影：%+v", sess2)
	}
	run2 := sess2.Run.RunID
	if run2 == run1 {
		t.Fatalf("第二轮必须产生新的 runID，不能沿用 R1=%q", run1)
	}

	v2 := c.View()
	if v2.ChatRunID != run2 {
		t.Fatalf("第二轮成功后 ChatRunID 必须更新为 R2：got=%q want=%q", v2.ChatRunID, run2)
	}
	foundR2UserMessage := false
	for _, b := range v2.Bubbles {
		if b.Message.Author == "user" && b.Message.Body == prompt2 {
			foundR2UserMessage = b.Message.RunID == run2
		}
	}
	if !foundR2UserMessage {
		t.Fatalf("第二轮用户消息气泡必须绑定 R2=%q：%+v", run2, v2.Bubbles)
	}

	// 头像/名字入口必须打开 R2 的详情，而不是停在 R1 得空结果。
	for _, memberID := range []string{"analyst", "analyst.analyst"} {
		c.OpenMember(memberID)
		vd := c.View()
		if !vd.DetailOpen || vd.DetailView.RunID != run2 {
			t.Fatalf("第二轮后 OpenMember(%q) 必须绑定 R2=%q：open=%v run=%q", memberID, run2, vd.DetailOpen, vd.DetailView.RunID)
		}
		if vd.DetailView.Meta.Cwd == "" || vd.DetailView.StepID == "" || !strings.HasPrefix(vd.DetailView.StepID, run2+":") {
			t.Fatalf("第二轮成员详情不能是空 live（应带 R2 的 cwd/step 并可用复制）：%+v", vd.DetailView)
		}
	}
	copyBtn, ok := findActionButton(c.View().DetailView.Actions, DetailActionCopyPrompt)
	if !ok || copyBtn.Disabled {
		t.Fatalf("R2 已持久化 prompt 时复制按钮应可用：%+v", copyBtn)
	}
	if err := c.DetailAction(DetailActionCopyPrompt); err != nil {
		t.Fatalf("DetailAction(copy-prompt): %v", err)
	}
	if len(copied) != 1 || copied[0] != prompt2 {
		t.Fatalf("复制必须得到 R2 的 prompt 原文：writes=%d got=%q", len(copied), copied)
	}
	if got, ok := c.CopiedPrompt(run2); !ok || got != prompt2 {
		t.Fatalf("CopiedPrompt 应记录 R2 原文：ok=%v got=%q", ok, got)
	}
	if _, ok := c.CopiedPrompt(run1); ok {
		t.Fatal("复制 R2 不得记为 R1 成功")
	}

	// 引擎生成的输出气泡只存在于投影/View：点击它必须能打开 R2 的成员详情。
	eng.mu.Lock()
	if s := eng.sessions[sid]; s != nil && s.proj.Run != nil && s.proj.Run.RunID == run2 {
		s.proj.Run.Final = "R2 引擎输出正文"
		eng.writeSessionToListLocked(s)
	}
	eng.mu.Unlock()
	vb := c.View()
	bubbleID := "engine-run-" + run2
	foundBubble := false
	for _, b := range vb.Bubbles {
		if b.Message.ID == "engine-run-"+run1 {
			t.Fatalf("当前活动 run 是 R2，不应再显示 R1 的引擎气泡：%+v", b.Message)
		}
		if b.Message.ID == bubbleID {
			foundBubble = b.Message.RunID == run2
		}
	}
	if !foundBubble {
		t.Fatalf("第二轮引擎输出应生成可见气泡 %q：%+v", bubbleID, vb.Bubbles)
	}

	c.CloseDetail()
	c.OpenBubble(bubbleID)
	vb2 := c.View()
	if !vb2.DetailOpen || vb2.DetailView.RunID != run2 || vb2.DetailView.MemberID != "analyst.analyst" {
		t.Fatalf("点击引擎气泡必须打开 R2 的成员详情：open=%v run=%q member=%q", vb2.DetailOpen, vb2.DetailView.RunID, vb2.DetailView.MemberID)
	}

	c.CloseDetail()
	c.OpenMessageDetail(bubbleID, DetailLiveState{}, DetailClaims{})
	vb3 := c.View()
	if !vb3.DetailOpen || vb3.DetailView.RunID != run2 || vb3.DetailView.MemberID != "analyst.analyst" {
		t.Fatalf("OpenMessageDetail 解析引擎气泡必须绑定 R2：open=%v run=%q member=%q", vb3.DetailOpen, vb3.DetailView.RunID, vb3.DetailView.MemberID)
	}
	if vb3.DetailView.StepID == "" {
		t.Fatalf("引擎气泡无 refs 时应由引擎投影补齐 stepID，否则按钮无法构造命令：%+v", vb3.DetailView)
	}
	if b, ok := findActionButton(vb3.DetailView.Actions, DetailActionCopyPrompt); !ok || b.Disabled {
		t.Fatalf("引擎气泡详情中 R2 复制按钮应可用：%+v", b)
	}
}

func TestM3CancelTargetsOwningSessionAfterSecondSession(t *testing.T) {
	repo := initGitRepo(t)
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir(), ScopeGate: &recordingScopeGate{}})
	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	s1 := eng.Projection().ActiveSessionID
	if err := eng.Submit(Command{Kind: "new-session", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("new-session: %v", err)
	}
	s2 := eng.Projection().ActiveSessionID
	if s2 == "" || s2 == s1 {
		t.Fatalf("第二会话应成为活动会话：s1=%q s2=%q", s1, s2)
	}
	run1, run2 := "run-old-session-1", "run-active-session-2"
	var cancel1, cancel2 atomic.Int32
	seedLocalRun(t, eng, s1, &RunProjection{RunID: run1, Status: "running", Model: "m", Driver: "d", DriverID: "d", Caps: agent.Caps{Resume: true}}, func() { cancel1.Add(1) })
	seedLocalRun(t, eng, s2, &RunProjection{RunID: run2, Status: "running", Model: "m", Driver: "d", DriverID: "d", Caps: agent.Caps{Resume: true}}, func() { cancel2.Add(1) })

	c := NewM3Controller(eng)
	c.OpenMember("analyst")
	v := c.View()
	if !v.DetailOpen || v.DetailView.RunID != run2 {
		t.Fatalf("活动会话为 s2 时 OpenMember 必须打开 R2=%q：open=%v run=%q", run2, v.DetailOpen, v.DetailView.RunID)
	}
	cancelBtn, ok := findActionButton(v.DetailView.Actions, DetailActionCancel)
	if !ok || cancelBtn.Disabled {
		t.Fatalf("R2 运行中时取消按钮应可用：%+v", cancelBtn)
	}
	if err := c.DetailAction(DetailActionCancel); err != nil {
		t.Fatalf("DetailAction(cancel): %v", err)
	}
	if cancel2.Load() != 1 || cancel1.Load() != 0 {
		t.Fatalf("取消必须只命中 R2 所属会话 s2：cancel1=%d cancel2=%d", cancel1.Load(), cancel2.Load())
	}
	p := eng.Projection()
	s1p, _ := findSessionProjection(p, s1)
	s2p, _ := findSessionProjection(p, s2)
	if s2p.Run == nil || s2p.Run.Status != "cancelling" || s2p.Run.StopEvidence == "" {
		t.Fatalf("s2 的 R2 应变为 cancelling 并记录证据：%+v", s2p.Run)
	}
	if s1p.Run == nil || s1p.Run.Status != "running" || s1p.Run.StopEvidence != "" {
		t.Fatalf("s1 的旧 run R1 不得被误取消：%+v", s1p.Run)
	}
}

func TestM3NewSessionAndOpenWorkspaceDropOldRun(t *testing.T) {
	repo := initGitRepo(t)
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir(), ScopeGate: &recordingScopeGate{}})
	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	s1 := eng.Projection().ActiveSessionID
	runID := "run-before-new-session"
	var cancelCalls atomic.Int32
	seedLocalRun(t, eng, s1, &RunProjection{RunID: runID, Status: "running", Model: "m", Driver: "d", DriverID: "d", Caps: agent.Caps{Resume: true}}, func() { cancelCalls.Add(1) })

	c := NewM3Controller(eng)
	c.SetMessages([]Message{{ID: "old-msg", RunID: runID, Author: "analyst.analyst", Role: "analyst", Kind: "result", Body: "旧 run 消息"}})
	c.OpenMember("analyst")
	v := c.View()
	if !v.DetailOpen || v.DetailView.RunID != runID || v.ChatRunID != runID {
		t.Fatalf("前置：应已打开旧 run 详情并绑定 chatRunID：open=%v run=%q chat=%q", v.DetailOpen, v.DetailView.RunID, v.ChatRunID)
	}
	if b, ok := findActionButton(v.Buttons, DetailActionCancel); !ok || b.Disabled {
		t.Fatalf("前置：旧 run 运行中时取消按钮应可用：%+v", b)
	}

	if err := c.NewSession(); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	v2 := c.View()
	if v2.ActiveSessionID == "" || v2.ActiveSessionID == s1 {
		t.Fatalf("NewSession 后应切到新会话：%q", v2.ActiveSessionID)
	}
	if v2.DetailOpen || v2.ChatRunID != "" || len(v2.Bubbles) != 0 || len(v2.Buttons) != 0 {
		t.Fatalf("NewSession 后不得再显示旧 run 的详情/气泡/按钮或保留 chatRunID：open=%v chat=%q bubbles=%d buttons=%d", v2.DetailOpen, v2.ChatRunID, len(v2.Bubbles), len(v2.Buttons))
	}
	if err := c.Cancel(); err == nil {
		t.Fatal("NewSession 后 M3Controller.Cancel 必须拒绝")
	}
	if err := c.RunAction(DetailActionCancel); err == nil {
		t.Fatal("NewSession 后 RunAction(cancel) 必须拒绝")
	}
	if err := c.DetailAction(DetailActionCancel); err == nil {
		t.Fatal("NewSession 后旧详情已关闭，DetailAction 必须拒绝")
	}
	if cancelCalls.Load() != 0 {
		t.Fatalf("NewSession 后不得取消旧 run：cancelCalls=%d", cancelCalls.Load())
	}
	if p := eng.Projection(); func() bool {
		s, _ := findSessionProjection(p, s1)
		return s.Run == nil || s.Run.Status != "running" || s.Run.StopEvidence != ""
	}() {
		t.Fatalf("旧 run 的投影不得被改动：%+v", func() *RunProjection { s, _ := findSessionProjection(p, s1); return s.Run }())
	}
	if notice := c.View().Notice; notice == "" {
		t.Fatal("NewSession 后尝试取消旧 run 必须留下可见提示")
	}
	if cancelBtn, ok := findActionButton(v2.Buttons, DetailActionCancel); ok {
		t.Fatalf("NewSession 后活动会话无 run，不应有取消按钮：%+v", cancelBtn)
	}

	// OpenWorkspace 同样要清空旧会话的展示；无效目录不该清空已有消息。
	c.SetMessages([]Message{{ID: "old-msg-2", RunID: runID, Author: "analyst.analyst", Role: "analyst", Kind: "result", Body: "旧 run 消息 2"}})
	badPath := filepath.Join(t.TempDir(), "not-a-repo")
	if err := c.OpenWorkspace(badPath); err != nil {
		t.Fatalf("M1 OpenWorkspace 无效目录以提示返回 nil：%v", err)
	}
	vBad := c.View()
	if len(vBad.Bubbles) != 1 || vBad.Notice == "" {
		t.Fatalf("无效工作区不得清空现有群聊，且应显示错误提示：bubbles=%d notice=%q", len(vBad.Bubbles), vBad.Notice)
	}
	if err := c.OpenWorkspace(repo); err != nil {
		t.Fatalf("OpenWorkspace(repo): %v", err)
	}
	v3 := c.View()
	if v3.ActiveSessionID == "" || v3.ActiveSessionID == s1 {
		t.Fatalf("OpenWorkspace 应切到新会话：%q", v3.ActiveSessionID)
	}
	if v3.DetailOpen || v3.ChatRunID != "" || len(v3.Bubbles) != 0 || len(v3.Buttons) != 0 {
		t.Fatalf("OpenWorkspace 后不得保留旧 run 显示：open=%v chat=%q bubbles=%d buttons=%d", v3.DetailOpen, v3.ChatRunID, len(v3.Bubbles), len(v3.Buttons))
	}
	if err := c.Cancel(); err == nil {
		t.Fatal("OpenWorkspace 后无活动 run，Cancel 必须拒绝")
	}
	if cancelCalls.Load() != 0 {
		t.Fatalf("OpenWorkspace 后不得取消任何旧 run：cancelCalls=%d", cancelCalls.Load())
	}
}

func TestM3CancelRejectsNonRunningViaActionsAndRunAction(t *testing.T) {
	for _, status := range []string{"completed", "failed", "cancelled", "cancelling"} {
		t.Run(status, func(t *testing.T) {
			stub := &m3StubEngine{proj: Projection{
				ActiveSessionID: "s1",
				Sessions: []SessionProjection{{
					ID: "s1", Dir: `E:\repo`, Frozen: true, DefaultRole: "analyst",
					Run: &RunProjection{RunID: "r1", Status: status},
				}},
			}}
			c := NewM3Controller(stub)
			actions := defaultM3Actions(c, M3Actions{})
			before := stub.Projection()
			v := c.View()
			if b, ok := findActionButton(v.Buttons, DetailActionCancel); !ok || !b.Disabled || b.Reason == "" {
				t.Fatalf("%s 状态取消按钮必须 disabled 且带原因：%+v", status, b)
			}
			if err := c.Cancel(); err == nil {
				t.Fatalf("M3Controller.Cancel 必须拒绝 %s 状态", status)
			}
			if err := c.RunAction(DetailActionCancel); err == nil {
				t.Fatalf("RunAction(cancel) 必须拒绝 %s 状态", status)
			}
			actions.Cancel()
			actions.RunAction(DetailActionCancel)
			if cmds := stub.commands(); len(cmds) != 0 {
				t.Fatalf("%s 状态下任何入口都不得发送 cancel：%+v", status, cmds)
			}
			if after := stub.Projection(); !reflect.DeepEqual(before, after) {
				t.Fatalf("%s 状态下投影必须保持不变：\nbefore=%+v\nafter=%+v", status, before, after)
			}
			if notice := c.View().Notice; notice == "" {
				t.Fatalf("%s 状态下被拒绝的取消必须留下提示", status)
			}

			// M1 Controller.Cancel 同样拒绝非 running，不能只靠 UI 按钮 disabled。
			base := &fakeM1Engine{proj: before}
			m1c := NewController(base)
			if err := m1c.Cancel(); err == nil {
				t.Fatalf("m1.Controller.Cancel 必须拒绝 %s 状态", status)
			}
			if cmds := base.commands(); len(cmds) != 0 {
				t.Fatalf("m1.Controller.Cancel 拒绝时不得发命令：%+v", cmds)
			}
		})
	}

	t.Run("running-with-stop-proven", func(t *testing.T) {
		stub := &m3StubEngine{proj: Projection{
			ActiveSessionID: "s1",
			Sessions: []SessionProjection{{
				ID: "s1", Dir: `E:\repo`, Frozen: true, DefaultRole: "analyst",
				Run: &RunProjection{
					RunID: "r1", Status: "running",
					ProcessTreeReaped: true, OutputsClosed: true, ToolsStopped: true, EffectsStopped: true,
				},
			}},
		}}
		c := NewM3Controller(stub)
		actions := defaultM3Actions(c, M3Actions{})
		v := c.View()
		b, ok := findActionButton(v.Buttons, DetailActionCancel)
		if !ok || !b.Disabled || !strings.Contains(b.Reason, "完整停止证据") {
			t.Fatalf("StopProven 已成立时取消按钮必须 disabled 并说明无需重复取消：%+v", b)
		}
		if err := c.Cancel(); err == nil {
			t.Fatal("StopProven 已成立时 Cancel 必须拒绝")
		}
		actions.Cancel()
		if cmds := stub.commands(); len(cmds) != 0 {
			t.Fatalf("StopProven 已成立时不得再发 cancel：%+v", cmds)
		}
	})

	t.Run("running", func(t *testing.T) {
		stub := &m3StubEngine{proj: Projection{
			ActiveSessionID: "s1",
			Sessions: []SessionProjection{{
				ID: "s1", Dir: `E:\repo`, Frozen: true, DefaultRole: "analyst",
				Run: &RunProjection{RunID: "r1", Status: "running"},
			}},
		}}
		c := NewM3Controller(stub)
		actions := defaultM3Actions(c, M3Actions{})
		actions.Cancel()
		cmds := stub.commands()
		if len(cmds) != 1 || cmds[0].Kind != "cancel" || cmds[0].SessionID != "s1" || cmds[0].Fields["runId"] != "r1" {
			t.Fatalf("底栏 actions.Cancel 必须走 RunAction 并携带期望 runId：%+v", cmds)
		}
		if b, ok := findActionButton(c.View().Buttons, DetailActionCancel); !ok || !b.Disabled {
			t.Fatalf("cancelling 后运行页取消按钮应禁用：%+v", b)
		}
	})

	t.Run("m1-cancel-carries-expected-run", func(t *testing.T) {
		base := &fakeM1Engine{proj: Projection{
			ActiveSessionID: "s1",
			Sessions:        []SessionProjection{{ID: "s1", Run: &RunProjection{RunID: "r1", Status: "running"}}},
		}}
		m1c := NewController(base)
		if err := m1c.Cancel(); err != nil {
			t.Fatalf("running 时 m1.Cancel 应成功：%v", err)
		}
		cmds := base.commands()
		if len(cmds) != 1 || cmds[0].Kind != "cancel" || cmds[0].Fields["runId"] != "r1" {
			t.Fatalf("m1.Cancel 必须携带期望 runId 供引擎原子校验：%+v", cmds)
		}
	})
}

func TestM3LocalEngineCancelAtomicallyValidatesRunningExpectedRun(t *testing.T) {
	repo := initGitRepo(t)
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir(), ScopeGate: &recordingScopeGate{}})
	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	sid := eng.Projection().ActiveSessionID
	var calls atomic.Int32

	// 终态（completed/failed/cancelled）与已在取消中：即使期望 run 正确也必须拒绝且不改投影。
	for _, status := range []string{"completed", "failed", "cancelled", "cancelling"} {
		runID := "run-local-" + status
		seedLocalRun(t, eng, sid, &RunProjection{RunID: runID, Status: status, Model: "m", Driver: "d", DriverID: "d"}, func() { calls.Add(1) })
		before := eng.Projection()
		err := eng.Submit(Command{Kind: "cancel", SessionID: sid, Fields: map[string]string{"runId": runID}})
		if err == nil {
			t.Fatalf("%s 状态下 LocalEngine.cancelRun 必须拒绝", status)
		}
		if calls.Load() != 0 {
			t.Fatalf("%s 状态下不得调用 run 的 cancel 函数：calls=%d", status, calls.Load())
		}
		if after := eng.Projection(); !reflect.DeepEqual(before, after) {
			t.Fatalf("%s 状态下取消被拒绝后投影必须 DeepEqual 不变：\nbefore=%+v\nafter=%+v", status, before, after)
		}
	}

	// 运行中但期望 run 已变化 / 缺少期望 runId：原子校验拒绝且不改投影、不调用旧 cancel。
	seedLocalRun(t, eng, sid, &RunProjection{RunID: "run-live", Status: "running", Model: "m", Driver: "d", DriverID: "d"}, func() { calls.Add(1) })
	before := eng.Projection()
	if err := eng.Submit(Command{Kind: "cancel", SessionID: sid, Fields: map[string]string{"runId": "run-stale"}}); err == nil {
		t.Fatal("期望 runId 与当前 run 不一致时必须拒绝")
	}
	if err := eng.Submit(Command{Kind: "cancel", SessionID: sid}); err == nil {
		t.Fatal("缺少期望 runId 的取消命令必须拒绝（不能无校验取消任意 run）")
	}
	if calls.Load() != 0 {
		t.Fatalf("run 已变化/缺期望 runId 时不得调用 cancel：%d", calls.Load())
	}
	if after := eng.Projection(); !reflect.DeepEqual(before, after) {
		t.Fatalf("run 已变化时拒绝取消后投影不得改变：\nbefore=%+v\nafter=%+v", before, after)
	}

	// 期望 run 与 running 状态都匹配才真正转 cancelling 并保留停止未证实。
	if err := eng.Submit(Command{Kind: "cancel", SessionID: sid, Fields: map[string]string{"runId": "run-live"}}); err != nil {
		t.Fatalf("匹配 running run 的取消应成功：%v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("成功取消应调用 run 的 cancel 函数一次：%d", calls.Load())
	}
	sess, _ := findSessionProjection(eng.Projection(), sid)
	if sess.Run == nil || sess.Run.Status != "cancelling" || sess.Run.StopEvidence != "cancel-request-sent" {
		t.Fatalf("取消请求后必须变为 cancelling 并记录停止证据：%+v", sess.Run)
	}
	afterCancel := eng.Projection()
	if err := eng.Submit(Command{Kind: "cancel", SessionID: sid, Fields: map[string]string{"runId": "run-live"}}); err == nil {
		t.Fatal("已处于 cancelling 的 run 再次取消必须拒绝")
	}
	if calls.Load() != 1 {
		t.Fatalf("重复取消不得再次调用 cancel 函数：%d", calls.Load())
	}
	if after := eng.Projection(); !reflect.DeepEqual(afterCancel, after) {
		t.Fatalf("cancelling 再次被拒绝后投影不得改变：\nbefore=%+v\nafter=%+v", afterCancel, after)
	}
}

func TestM3DefaultClipboardWriterFailsFastWhenAppNotReady(t *testing.T) {
	direct := make(chan error, 1)
	go func() { direct <- mygoClipboardWriter("prompt") }()
	select {
	case err := <-direct:
		if err == nil {
			t.Fatal("mygo 应用未就绪时系统剪贴板写入必须立即返回错误")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("mygo 应用未就绪时 mygoClipboardWriter 阻塞（普通测试绝不能挂死）")
	}

	eng := &m3PromptEngine{m3DetailEngine: &m3DetailEngine{
		m3StubEngine: &m3StubEngine{proj: Projection{ActiveSessionID: "s1", Sessions: []SessionProjection{{ID: "s1", Run: &RunProjection{RunID: "run-1", Status: "completed"}}}}},
		live: DetailLiveState{
			RunID: "run-1", MemberID: "coder.c1", StepID: "step-1", StepMemberID: "coder.c1",
			Status: "completed", PromptStored: true,
		},
		claims: DetailClaims{AllowViewPrompt: true},
	}}
	eng.setPrompt("默认剪贴板未就绪也应快速失败", true)
	c := NewM3Controller(eng)
	actions := defaultM3Actions(c, M3Actions{})
	if actions.DetailAction == nil {
		t.Fatal("defaultM3Actions 应接线 DetailAction")
	}
	c.OpenMemberDetail("coder.c1", "step-1", "run-1", DetailLiveState{}, DetailClaims{})
	if b, ok := findActionButton(c.View().DetailView.Actions, DetailActionCopyPrompt); !ok || b.Disabled {
		t.Fatalf("前置：替身具备 prompt 源时复制按钮应可用：%+v", b)
	}

	done := make(chan error, 1)
	go func() { done <- c.DetailAction(DetailActionCopyPrompt) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("应用未就绪时默认剪贴板写入必须返回错误，不得伪装复制成功")
		}
		if !strings.Contains(err.Error(), "剪贴板") {
			t.Fatalf("错误应说明系统剪贴板不可用：%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("defaultM3Actions 装配后的默认剪贴板复制在普通测试中阻塞")
	}
	if _, ok := c.CopiedPrompt("run-1"); ok {
		t.Fatal("剪贴板未就绪时 CopiedPrompt 不得记录成功")
	}
	if notice := c.View().Notice; !strings.Contains(notice, "剪贴板") {
		t.Fatalf("默认剪贴板未就绪应写入 UI 提示：%q", notice)
	}
}

func TestM3OpenMemberDetailNormalizesUnsupportedCapabilities(t *testing.T) {
	eng := &m3StubEngine{proj: Projection{
		ActiveSessionID: "s1",
		Sessions:        []SessionProjection{{ID: "s1", Dir: `E:\repo`, Run: &RunProjection{RunID: "run-1", Status: "cancelled"}}},
	}}
	live := DetailLiveState{
		RunID: "run-1", MemberID: "coder.c1", StepID: "step-1", StepMemberID: "coder.c1",
		Status: "cancelled", PromptStored: true,
		ProcessTreeReaped: true, ClosedOutputs: true, ToolsStopped: true, EffectsStopped: true,
	}
	claims := DetailClaims{AllowViewPrompt: true, AllowCancel: true, AllowRetry: true, AllowRework: true}
	check := func(t *testing.T, label string, v M3View) {
		t.Helper()
		for _, id := range []string{DetailActionCopyPrompt, DetailActionRetry, DetailActionRework} {
			b, ok := findActionButton(v.DetailView.Actions, id)
			if !ok || !b.Disabled || b.Reason == "" || !strings.Contains(b.Reason, "未提供") {
				t.Fatalf("%s：无能力引擎（无 M3PromptSource/M3StepActionEngine）的 %s 必须 disabled 且带能力原因：%+v", label, id, b)
			}
		}
	}

	// 公开入口一：OpenMemberDetail 手工注入全 true claims + live 满足全部停止证据，仍不得出现 enabled copy/retry/rework。
	c := NewM3Controller(eng)
	c.OpenMemberDetail("coder.c1", "step-1", "run-1", live, claims)
	check(t, "OpenMemberDetail", c.View())
	if err := c.DetailAction(DetailActionRetry); err == nil {
		t.Fatal("无能力引擎的 injected retry 点击必须被拒绝")
	}

	// 公开入口二：OpenMessageDetail 同样归一化。
	c.SetMessages([]Message{{ID: "m-coder", RunID: "run-1", Author: "coder.c1", Role: "coder", Kind: "result", Body: "x", Refs: []string{"step-1"}}})
	c.OpenMessageDetail("m-coder", live, claims)
	check(t, "OpenMessageDetail", c.View())

	// 公开入口三：OpenMember 走引擎解析 fallback，同样不得给无能力引擎 enabled 动作。
	c2 := NewM3Controller(eng)
	c2.OpenMember("coder.c1")
	v := c2.View()
	for _, id := range []string{DetailActionCopyPrompt, DetailActionCancel, DetailActionRetry, DetailActionRework} {
		b, ok := findActionButton(v.DetailView.Actions, id)
		if !ok || !b.Disabled || b.Reason == "" {
			t.Fatalf("OpenMember fallback：无能力/无投影时 %s 必须 disabled 并给出原因：%+v", id, b)
		}
	}
}

func TestM3PromptArchiveFailureDoesNotFreezeOrCreateRun(t *testing.T) {
	repo := initGitRepo(t)
	globalDir := t.TempDir()
	// 让 <GlobalDir>/runs 成为普通文件：prompt 归档目录无法创建，startRun 必须失败且不留半启动状态。
	if err := os.WriteFile(filepath.Join(globalDir, "runs"), []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("准备 runs 占位文件: %v", err)
	}
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
	eng.mu.Lock()
	eng.proj.Discovery.Instances = []DriverInstance{{
		ID: "dsh-missing", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH",
		Path: filepath.Join(t.TempDir(), "no-such-dsh.exe"), Status: agent.AgentAvailable,
		Caps: agent.Caps{Sandbox: true},
	}}
	eng.mu.Unlock()
	if err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("open-workspace: %v", err)
	}
	sid := eng.Projection().ActiveSessionID
	err := eng.Submit(Command{Kind: "submit-input", SessionID: sid, Text: "prompt 归档失败不应启动运行"})
	if err == nil || !strings.Contains(err.Error(), "持久化 prompt 原文失败") {
		t.Fatalf("prompt 归档失败必须返回包装错误：%v", err)
	}
	sess, ok := findSessionProjection(eng.Projection(), sid)
	if !ok {
		t.Fatalf("会话应仍存在：%+v", sess)
	}
	if sess.Frozen {
		t.Fatal("prompt 归档失败不得冻结会话（首条输入未生效）")
	}
	if sess.Run != nil {
		t.Fatalf("prompt 归档失败不得创建运行投影：%+v", sess.Run)
	}
}
