package ui

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"coagents/internal/agent"
)

// fakeM1Engine 模拟 Engine 的唯一状态所有权：只有收到命令后才修改投影。
type fakeM1Engine struct {
	mu        sync.Mutex
	cmds      []Command
	proj      Projection
	onSubmit  func(cmd Command, p *Projection)
	submitErr error
}

func (f *fakeM1Engine) Submit(cmd Command) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, cmd)
	if f.submitErr != nil {
		return f.submitErr
	}
	if f.onSubmit != nil {
		f.onSubmit(cmd, &f.proj)
	}
	return nil
}

func (f *fakeM1Engine) Projection() Projection {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := f.proj
	cp.Workspaces = append([]string(nil), f.proj.Workspaces...)
	cp.Sessions = append([]SessionProjection(nil), f.proj.Sessions...)
	cp.Discovery.Instances = append([]DriverInstance(nil), f.proj.Discovery.Instances...)
	return cp
}

func (f *fakeM1Engine) commands() []Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Command, len(f.cmds))
	copy(out, f.cmds)
	return out
}

func lastCommand(t *testing.T, eng *fakeM1Engine) Command {
	t.Helper()
	cmds := eng.commands()
	if len(cmds) == 0 {
		t.Fatal("expected engine command, got none")
	}
	return cmds[len(cmds)-1]
}

func countKind(cmds []Command, kind string) int {
	n := 0
	for _, c := range cmds {
		if c.Kind == kind {
			n++
		}
	}
	return n
}

func initGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-q", dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v: %s", err, out)
	}
	return dir
}

func findSession(t *testing.T, p Projection, id string) SessionProjection {
	t.Helper()
	for _, s := range p.Sessions {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("session %q not found in %+v", id, p.Sessions)
	return SessionProjection{}
}

func TestM1ViewRoutesCommandToInjectedEngine(t *testing.T) {
	repo := initGitRepo(t)
	eng := &fakeM1Engine{
		proj: Projection{
			RoleTemplates: []RoleTemplateSummary{{ID: "analyst", Enabled: true}, {ID: "coder", Enabled: true}},
			Discovery:     DiscoveryProjection{Scanning: true, Epoch: 3},
		},
	}
	eng.onSubmit = func(cmd Command, p *Projection) {
		switch cmd.Kind {
		case "open-workspace":
			p.Workspaces = append(p.Workspaces, cmd.Workspace)
			p.ActiveSessionID = "s-1"
			p.Sessions = append(p.Sessions, SessionProjection{ID: "s-1", Dir: cmd.Workspace, DefaultRole: "analyst"})
		case "set-default-role":
			for i := range p.Sessions {
				if p.Sessions[i].ID == cmd.SessionID {
					p.Sessions[i].DefaultRole = cmd.Role
				}
			}
		case "submit-input":
			for i := range p.Sessions {
				if p.Sessions[i].ID == cmd.SessionID {
					p.Sessions[i].Frozen = true
					p.Sessions[i].FrozenSummary = "role=" + p.Sessions[i].DefaultRole
					p.Sessions[i].Run = &RunProjection{RunID: "run-1", Status: "running"}
				}
			}
		case "rescan":
			p.Discovery.Scanning = true
			p.Discovery.Skipped = false
			p.Discovery.Epoch++
		}
	}

	c := NewController(eng)

	if err := c.OpenWorkspace(repo); err != nil {
		t.Fatalf("OpenWorkspace: %v", err)
	}
	if got := lastCommand(t, eng); got.Kind != "open-workspace" || filepath.Clean(got.Workspace) != filepath.Clean(repo) {
		t.Fatalf("open-workspace command = %+v", got)
	}
	if len(c.View().Workspaces) != 1 {
		t.Fatalf("view did not refresh from engine projection: %+v", c.View().Workspaces)
	}

	if err := c.SetDraftRole("coder"); err != nil {
		t.Fatalf("SetDraftRole: %v", err)
	}
	if got := lastCommand(t, eng); got.Kind != "set-default-role" || got.Role != "coder" {
		t.Fatalf("set-default-role command = %+v", got)
	}

	c.SetDraftInput("分析当前仓库结构")
	if err := c.SubmitInput(""); err != nil {
		t.Fatalf("SubmitInput: %v", err)
	}
	if got := lastCommand(t, eng); got.Kind != "submit-input" || got.Text != "分析当前仓库结构" {
		t.Fatalf("submit-input command = %+v", got)
	}
	if v := c.View(); v.ActiveSession == nil || !v.ActiveSession.Frozen {
		t.Fatalf("view must reflect engine Frozen=true: %+v", v.ActiveSession)
	}

	before := len(eng.commands())
	if err := c.SetDraftRole("reviewer"); !errors.Is(err, ErrFrozenSession) {
		t.Fatalf("frozen SetDraftRole err = %v, want ErrFrozenSession", err)
	}
	if err := c.SendCommand(Command{Kind: "set-default-role", SessionID: "s-1", Role: "reviewer"}); !errors.Is(err, ErrFrozenSession) {
		t.Fatalf("frozen SendCommand(set-default-role) err = %v, want ErrFrozenSession", err)
	}
	if len(eng.commands()) != before {
		t.Fatalf("frozen rule change reached engine: %v", eng.commands()[before:])
	}

	if err := c.Cancel(); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if got := lastCommand(t, eng); got.Kind != "cancel" || got.SessionID != "s-1" {
		t.Fatalf("cancel command = %+v", got)
	}
	// Engine 未给出停止事实时，UI 不能把自己标成已停止。
	if rv := c.View().ActiveSession.Run; rv.StopProven || rv.StatusText == "已停止" {
		t.Fatalf("UI promoted cancel to stopped without engine evidence: %+v", rv)
	}

	if err := c.Rescan(); err != nil {
		t.Fatalf("Rescan: %v", err)
	}
	if got := lastCommand(t, eng); got.Kind != "rescan" {
		t.Fatalf("rescan command = %+v", got)
	}
	if !c.View().Discovery.Scanning {
		t.Fatal("rescan state should come from engine projection")
	}

	if err := c.SkipScan(); err != nil {
		t.Fatalf("SkipScan: %v", err)
	}
	if got := lastCommand(t, eng); got.Kind != "skip-scan" {
		t.Fatalf("skip-scan command = %+v", got)
	}
}

func TestM1OpenRepoFreezeOnFirstInputAndNotOnCancel(t *testing.T) {
	nonGit := t.TempDir()
	eng := &fakeM1Engine{
		proj: Projection{
			RoleTemplates: []RoleTemplateSummary{{ID: "analyst", Enabled: true}},
		},
	}
	nextID := 0
	eng.onSubmit = func(cmd Command, p *Projection) {
		switch cmd.Kind {
		case "open-workspace", "new-session":
			role := cmd.Role
			if role == "" {
				role = "analyst"
			}
			id := cmd.Fields["sessionID"]
			if id == "" {
				nextID++
				id = "s-" + string(rune('0'+nextID))
			}
			p.ActiveSessionID = id
			p.Sessions = append(p.Sessions, SessionProjection{ID: id, Dir: cmd.Workspace, DefaultRole: role, Model: cmd.Model, DriverID: cmd.DriverID})
		case "set-default-role", "set-model", "set-driver":
			for i := range p.Sessions {
				if p.Sessions[i].ID == cmd.SessionID {
					if cmd.Kind == "set-default-role" {
						p.Sessions[i].DefaultRole = cmd.Role
					}
					if cmd.Kind == "set-model" {
						p.Sessions[i].Model = cmd.Model
					}
					if cmd.Kind == "set-driver" {
						p.Sessions[i].DriverID = cmd.DriverID
					}
				}
			}
		case "close-draft":
			for i := range p.Sessions {
				if p.Sessions[i].ID == cmd.SessionID && !p.Sessions[i].Frozen {
					p.Sessions[i].Closed = true
				}
			}
		case "submit-input":
			// 故意只在 onSubmit 钩子开启时冻结，验证 UI 自身绝不设置 Frozen。
			for i := range p.Sessions {
				if p.Sessions[i].ID == cmd.SessionID {
					p.Sessions[i].Frozen = true
					p.Sessions[i].FrozenSummary = "frozen:" + p.Sessions[i].DefaultRole + "@" + p.Sessions[i].Model
				}
			}
		}
	}

	c := NewController(eng)
	if err := c.OpenWorkspace(nonGit); err != nil {
		t.Fatalf("non-git OpenWorkspace should not crash/error, got %v", err)
	}
	if !strings.Contains(c.View().Notice, "git init") {
		t.Fatalf("non-git notice = %q, want explicit git init hint", c.View().Notice)
	}
	if _, err := os.Stat(filepath.Join(nonGit, ".git")); !os.IsNotExist(err) {
		t.Fatalf("UI executed git init on non-git dir: stat err=%v", err)
	}
	if len(eng.Projection().Workspaces) != 0 || len(eng.Projection().Sessions) != 0 {
		t.Fatal("non-git directory created workspace/session")
	}
	for _, cmd := range eng.commands() {
		if cmd.Kind == "init-git" || cmd.Kind == "open-workspace" {
			t.Fatalf("unexpected git mutation/open command for non-git dir: %+v", cmd)
		}
	}

	repo := initGitRepo(t)
	if err := c.OpenWorkspace(repo); err != nil {
		t.Fatalf("OpenWorkspace git repo: %v", err)
	}
	s1 := c.View().ActiveSession
	if s1 == nil || s1.Frozen || s1.DefaultRole != "analyst" {
		t.Fatalf("new session should be unfrozen with analyst default: %+v", s1)
	}
	// 首条输入前取消草稿绝不冻结。
	if err := c.CloseDraft(); err != nil {
		t.Fatalf("CloseDraft: %v", err)
	}
	if got := lastCommand(t, eng); got.Kind != "close-draft" {
		t.Fatalf("CloseDraft should send close-draft, got %+v", got)
	}
	if s := findSession(t, eng.Projection(), s1.ID); s.Frozen {
		t.Fatalf("close draft froze session: %+v", s)
	}

	// 重新打开工作区，首条输入前改默认 role/model 是允许的。
	if err := c.OpenWorkspace(repo); err != nil {
		t.Fatalf("reopen workspace: %v", err)
	}
	s2 := c.View().ActiveSession
	if s2 == nil || s2.Frozen {
		t.Fatalf("expected fresh unfrozen session, got %+v", s2)
	}
	if err := c.SetDraftRole("coder"); err != nil {
		t.Fatalf("SetDraftRole before input: %v", err)
	}
	if err := c.SetDraftModel("model-alpha"); err != nil {
		t.Fatalf("SetDraftModel before input: %v", err)
	}

	// 纯 UI 在 Engine 未冻结时绝不自行把会话标为冻结。
	engNoFreeze := &fakeM1Engine{proj: eng.Projection()}
	engNoFreeze.onSubmit = func(cmd Command, p *Projection) {
		// 故意不修改 Frozen 字段，只记录命令，模拟 Engine 未接受/未冻结。
	}
	cNoFreeze := NewController(engNoFreeze)
	if err := cNoFreeze.SubmitInput("第一条输入但 Engine 尚未冻结"); err != nil {
		t.Fatalf("SubmitInput on no-freeze engine: %v", err)
	}
	if v := cNoFreeze.View(); v.ActiveSession == nil || v.ActiveSession.Frozen {
		t.Fatalf("UI must not freeze session by itself when Engine leaves Frozen=false: %+v", v.ActiveSession)
	}

	if err := c.SubmitInput("帮我梳理模块边界"); err != nil {
		t.Fatalf("SubmitInput: %v", err)
	}
	after := c.View().ActiveSession
	if after == nil || !after.Frozen || after.DefaultRole != "coder" || after.Model != "model-alpha" {
		t.Fatalf("first effective input should freeze chosen role/model via engine: %+v", after)
	}
	if !after.SelectorsLocked || !after.RoleReadOnly {
		t.Fatalf("frozen session selectors must be read-only: %+v", after)
	}

	// 对已冻结会话点“取消草稿”也不能解锁。
	if err := c.CloseDraft(); err == nil {
		if s := c.View().ActiveSession; s != nil && !s.Frozen {
			t.Fatal("CloseDraft unfroze a frozen session")
		}
	}
	if err := c.SetDraftRole("reviewer"); !errors.Is(err, ErrFrozenSession) {
		t.Fatalf("frozen role change err = %v", err)
	}
}

func TestM1RunProjectionKeepsCancelPending(t *testing.T) {
	eng := &fakeM1Engine{
		proj: Projection{
			ActiveSessionID: "s-run",
			Sessions: []SessionProjection{{
				ID: "s-run", Frozen: true, DefaultRole: "analyst",
				Run: &RunProjection{
					RunID: "r1", Status: "running", Model: "deepseek-v4", Driver: "dsh", DriverID: "dsh-native",
					Caps: agent.Caps{Resume: false, JSONStream: true}, Events: []EventSummary{{Seq: 1, Kind: "text", Text: "hi"}},
				},
			}},
		},
	}
	eng.onSubmit = func(cmd Command, p *Projection) {
		if cmd.Kind == "cancel" {
			for i := range p.Sessions {
				if p.Sessions[i].ID == cmd.SessionID && p.Sessions[i].Run != nil {
					// Engine 记录了取消请求，但工具与外部副作用尚未证实停止。
					p.Sessions[i].Run.Status = "cancelling"
					p.Sessions[i].Run.StopEvidence = "cancel-request-sent"
				}
			}
		}
	}
	c := NewController(eng)

	rv := c.View().ActiveSession.Run
	if rv.ContinueLabel != "新运行（无可靠上下文续跑）" || rv.CanResume {
		t.Fatalf("Resume=false must offer honest new-run label, got %+v", rv)
	}
	if err := c.ContinueRun("接着刚才的做"); err != nil {
		t.Fatalf("ContinueRun: %v", err)
	}
	if got := lastCommand(t, eng); got.Kind != "submit-input" || got.Mode != "new" {
		t.Fatalf("Resume=false continue must send mode=new, got %+v", got)
	}

	if err := c.Cancel(); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	// 即使引擎尚未更新 Cancelling 状态，UI 本地已发送取消请求也要显示取消待证实。
	rv = c.View().ActiveSession.Run
	if !strings.Contains(rv.StatusText, "未证实") || rv.StopProven || rv.AllowNewWriter {
		t.Fatalf("after cancel, UI must show unproven stop, got %+v", rv)
	}

	// 输出流已关闭 + 退出码为 0 + 父进程已回收，都不能证明工具/外部副作用已停。
	eng.mu.Lock()
	eng.proj.Sessions[0].Run.OutputsClosed = true
	eng.proj.Sessions[0].Run.HasExitCode = true
	eng.proj.Sessions[0].Run.ExitCode = 0
	eng.proj.Sessions[0].Run.ProcessTreeReaped = true
	eng.proj.Sessions[0].Run.Stopped = true
	eng.mu.Unlock()

	rv = c.View().ActiveSession.Run
	if !strings.Contains(rv.StatusText, "未证实") || rv.StopProven || rv.AllowNewWriter {
		t.Fatalf("closed outputs / exit 0 promoted to stopped: %+v", rv)
	}
	if rv.ExitCode != 0 || !rv.HasExitCode || rv.Model != "deepseek-v4" || rv.Driver != "dsh" {
		t.Fatalf("run metadata not rendered faithfully: %+v", rv)
	}

	// Engine 补齐工具与外部副作用证据后才允许显示停止已证实。
	eng.mu.Lock()
	eng.proj.Sessions[0].Run.ToolsStopped = true
	eng.proj.Sessions[0].Run.EffectsStopped = true
	eng.mu.Unlock()
	rv = c.View().ActiveSession.Run
	if !rv.StopProven || strings.Contains(rv.StatusText, "未证实") {
		t.Fatalf("proven stop facts should clear unproven label: %+v", rv)
	}

	// Resume=true 的入口才显示续跑文案，并发送 mode=resume。
	eng.mu.Lock()
	eng.proj.Sessions[0].Run.Caps.Resume = true
	eng.mu.Unlock()
	if label := c.View().ActiveSession.Run.ContinueLabel; strings.Contains(label, "无可靠上下文") {
		t.Fatalf("Resume=true label degraded unexpectedly: %q", label)
	}
	if err := c.ContinueRun("继续"); err != nil {
		t.Fatalf("ContinueRun resume: %v", err)
	}
	if got := lastCommand(t, eng); got.Mode != "resume" {
		t.Fatalf("Resume=true continue mode = %q, want resume", got.Mode)
	}
}

func TestM1CanCreateSecondFixedSessionWithoutMutatingFirst(t *testing.T) {
	repo := initGitRepo(t)
	eng := &fakeM1Engine{
		proj: Projection{RoleTemplates: []RoleTemplateSummary{{ID: "analyst", Enabled: true}, {ID: "coder", Enabled: true}}},
	}
	seq := 0
	eng.onSubmit = func(cmd Command, p *Projection) {
		switch cmd.Kind {
		case "open-workspace", "new-session":
			seq++
			id := "sess-" + string(rune('0'+seq))
			role := cmd.Role
			if role == "" {
				role = "analyst"
			}
			p.ActiveSessionID = id
			p.Sessions = append(p.Sessions, SessionProjection{
				ID: id, Dir: cmd.Workspace, DefaultRole: role, Model: cmd.Model, DriverID: cmd.DriverID,
			})
		case "set-default-role":
			for i := range p.Sessions {
				if p.Sessions[i].ID == cmd.SessionID {
					p.Sessions[i].DefaultRole = cmd.Role
				}
			}
		case "set-model":
			for i := range p.Sessions {
				if p.Sessions[i].ID == cmd.SessionID {
					p.Sessions[i].Model = cmd.Model
				}
			}
		case "submit-input":
			for i := range p.Sessions {
				if p.Sessions[i].ID == cmd.SessionID {
					p.Sessions[i].Frozen = true
					p.Sessions[i].FrozenSummary = p.Sessions[i].DefaultRole + "/" + p.Sessions[i].Model
					p.Sessions[i].BackendSessID = "backend-" + p.Sessions[i].ID
					p.Sessions[i].Run = &RunProjection{RunID: "run-" + p.Sessions[i].ID, Status: "completed", ExitCode: 0, HasExitCode: true}
				}
			}
		}
	}
	c := NewController(eng)
	if err := c.OpenWorkspace(repo); err != nil {
		t.Fatal(err)
	}
	firstID := c.View().ActiveSessionID
	if err := c.SetDraftRole("analyst"); err != nil {
		t.Fatal(err)
	}
	if err := c.SetDraftModel("model-1"); err != nil {
		t.Fatal(err)
	}
	if err := c.SubmitInput("第一个会话的问题"); err != nil {
		t.Fatal(err)
	}
	firstBefore := findSession(t, eng.Projection(), firstID)
	if !firstBefore.Frozen {
		t.Fatalf("first session not frozen: %+v", firstBefore)
	}

	if err := c.NewSession(); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	secondID := c.View().ActiveSessionID
	if secondID == "" || secondID == firstID {
		t.Fatalf("second session must get independent SessionID, got %q vs %q", secondID, firstID)
	}
	if err := c.SetDraftRole("coder"); err != nil {
		t.Fatal(err)
	}
	if err := c.SetDraftModel("model-2"); err != nil {
		t.Fatal(err)
	}
	if err := c.SubmitInput("第二个会话的问题"); err != nil {
		t.Fatal(err)
	}

	v := c.View()
	if len(v.Sessions) != 2 {
		t.Fatalf("want 2 sessions in projection, got %d", len(v.Sessions))
	}
	s1 := findSession(t, eng.Projection(), firstID)
	s2 := findSession(t, eng.Projection(), secondID)
	if s1.DefaultRole != "analyst" || s1.Model != "model-1" || !s1.Frozen {
		t.Fatalf("second session mutated first session rules: %+v", s1)
	}
	if s2.DefaultRole != "coder" || s2.Model != "model-2" || !s2.Frozen {
		t.Fatalf("second session rules wrong: %+v", s2)
	}
	if s1.Run == nil || s2.Run == nil || s1.Run.RunID == s2.Run.RunID || s1.BackendSessID == s2.BackendSessID {
		t.Fatalf("sessions share run/backend references: %+v / %+v", s1, s2)
	}

	// 来回切换只改本地查看目标，两个会话各自的草稿与冻结摘要互不污染。
	c.SelectSession(firstID)
	if v = c.View(); v.ActiveSession == nil || v.ActiveSession.ID != firstID || v.ActiveSession.DefaultRole != "analyst" || v.ActiveSession.Model != "model-1" {
		t.Fatalf("switch to first session view wrong: %+v", v.ActiveSession)
	}
	c.SelectSession(secondID)
	if v = c.View(); v.ActiveSession == nil || v.ActiveSession.ID != secondID || v.ActiveSession.DefaultRole != "coder" || v.ActiveSession.Model != "model-2" {
		t.Fatalf("switch back to second session view wrong: %+v", v.ActiveSession)
	}
	if again := findSession(t, eng.Projection(), firstID); again.Model != "model-1" || again.DefaultRole != "analyst" {
		t.Fatalf("switching sessions mutated first session in engine: %+v", again)
	}
}

func TestM1DiscoverySkipOffersRealRescan(t *testing.T) {
	eng := &fakeM1Engine{
		proj: Projection{
			Discovery: DiscoveryProjection{
				Scanning: true,
				Epoch:    11,
				Status:   "正在扫描四家入口",
				Instances: []DriverInstance{
					{ID: "codex-1", Vendor: "codex", DriverID: "acp-codex", Label: "Codex", Path: `C:\tools\codex.exe`, Version: "1.0.0", Status: agent.AgentPendingDriver, StatusReason: "缺少 ACP 桥接", Bridge: "acp-bridge", FixAction: "install-bridge"},
					{ID: "dsh-1", Vendor: "dsh", DriverID: "dsh-native", Label: "DeepSeek Harness", Status: agent.AgentAvailable},
				},
			},
		},
	}
	eng.onSubmit = func(cmd Command, p *Projection) {
		switch cmd.Kind {
		case "skip-scan":
			p.Discovery.Scanning = false
			p.Discovery.Skipped = true
			p.Discovery.Status = "已跳过扫描：本批未写入缓存，无后台继续写入"
		case "rescan":
			p.Discovery.Scanning = true
			p.Discovery.Skipped = false
			p.Discovery.Epoch++
			p.Discovery.Status = "正在重新扫描"
		case "add-manual":
			p.Discovery.Instances = append(p.Discovery.Instances, DriverInstance{
				ID: "manual-1", Vendor: cmd.Vendor, DriverID: "dsh-native", Label: "手动入口", Path: cmd.Path,
				Status: agent.AgentPendingDriver, StatusReason: "已手动登记，待运行确认",
			})
		}
	}
	c := NewController(eng)

	v := c.View()
	if !v.Discovery.Scanning || !v.Discovery.CanSkip || !v.Discovery.CanRescan {
		t.Fatalf("scanning view should allow skip and explicit rescan: %+v", v.Discovery)
	}
	if len(v.Discovery.Instances) != 2 {
		t.Fatalf("instances = %+v", v.Discovery.Instances)
	}
	pending := v.Discovery.Instances[0]
	if pending.Usable {
		t.Fatal("pending-driver bridge must not be shown usable")
	}
	if !pending.CanInstallBridge || pending.RepairAction == "" || !pending.ManualPathAllowed {
		t.Fatalf("pending-driver must expose bridge install/repair and manual path entry: %+v", pending)
	}
	if v.Discovery.Instances[1].Status != agent.AgentAvailable {
		t.Fatalf("available instance status changed: %+v", v.Discovery.Instances[1])
	}

	if err := c.SkipScan(); err != nil {
		t.Fatalf("SkipScan: %v", err)
	}
	if got := lastCommand(t, eng); got.Kind != "skip-scan" || got.Epoch != 11 {
		t.Fatalf("skip-scan command = %+v", got)
	}
	if v = c.View(); !v.Discovery.Skipped || v.Discovery.Scanning || !strings.Contains(v.Discovery.StatusText, "跳过") {
		t.Fatalf("skip view should reflect engine skipped report, not fake cache success: %+v", v.Discovery)
	}

	if err := c.Rescan(); err != nil {
		t.Fatalf("Rescan: %v", err)
	}
	if got := lastCommand(t, eng); got.Kind != "rescan" {
		t.Fatalf("rescan command = %+v", got)
	}
	if v = c.View(); !v.Discovery.Scanning || v.Discovery.Skipped || v.Discovery.Epoch != 12 {
		t.Fatalf("rescan view should reflect engine projection: %+v", v.Discovery)
	}

	if err := c.AddManualPath("dsh", `D:\tools\dsh.exe`); err != nil {
		t.Fatalf("AddManualPath: %v", err)
	}
	if got := lastCommand(t, eng); got.Kind != "add-manual" || got.Vendor != "dsh" || got.Path != `D:\tools\dsh.exe` {
		t.Fatalf("add-manual command = %+v", got)
	}
	foundManual := false
	for _, inst := range c.View().Discovery.Instances {
		if inst.Path == `D:\tools\dsh.exe` && !inst.Usable {
			foundManual = true
		}
	}
	if !foundManual {
		t.Fatal("manual path result must come from engine projection and stay non-available until verified")
	}
}

func TestLocalEngineNoPrematureFreezeAndFrozenDriverValidation(t *testing.T) {
	repo := initGitRepo(t)
	globalDir := t.TempDir()
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir})
	// 注入一个 available 的 ACP 实例（不依赖真实校准，仅验证前置命令缺失时不冻结与绑定状态校验）。
	eng.mu.Lock()
	eng.proj.Discovery.Instances = []DriverInstance{{
		ID: "acp-test-1", Vendor: "codex", DriverID: "acp-codex", Label: "Codex ACP",
		Path: repo, Status: agent.AgentAvailable, Caps: agent.Caps{Resume: true, Sandbox: true, ModelOverride: true},
	}}
	eng.mu.Unlock()
	_ = eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: "analyst"})
	sid := eng.Projection().ActiveSessionID
	t.Setenv("COAGENTS_ACP_COMMAND", "")
	// 本用例验证“PATH 上没有 ACP 启动命令”的缺桥前置；机器可能已安装真实 codex-acp
	// （如 Round59 安装的 npm 桥），必须隔离 PATH，否则会命中真实桥而不再走缺桥分支。
	t.Setenv("PATH", t.TempDir())

	// ACP 无桥接命令时 submit-input 必须失败且会话保持未冻结。
	err := eng.Submit(Command{Kind: "submit-input", SessionID: sid, Text: "第一条输入", Model: ""})
	if err == nil {
		t.Fatal("expected ACP missing bridge command error")
	}
	s, _ := findSessionProjection(eng.Projection(), sid)
	if s.Frozen {
		t.Fatalf("failed first input froze session: %+v", s)
	}

	// 冻结后的会话绑定驱动变为非 available 时也必须拒绝运行（§18）。
	eng.mu.Lock()
	sess := eng.sessions[sid]
	sess.proj.Frozen = true
	sess.proj.DriverID = "acp-test-1"
	eng.proj.Discovery.Instances[0].Status = agent.AgentPendingDriver
	eng.proj.Discovery.Instances[0].StatusReason = "证书已失效"
	eng.mu.Unlock()
	err = eng.Submit(Command{Kind: "submit-input", SessionID: sid, Text: "续跑消息"})
	if err == nil || !strings.Contains(err.Error(), "绑定驱动") {
		t.Fatalf("frozen session bypassed non-available driver check: err=%v", err)
	}
}
