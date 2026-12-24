package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/acp"
	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
	"coagents/internal/agent/dsh"
	"coagents/internal/driverinstall"
	"coagents/internal/engine"
	"coagents/internal/roles"
)

// 在桌面/CLI 与 Task 11 internal/engine 对接前，本地 M1Engine 由 LocalEngine 提供；
// 对接真实 Engine 时只需把同一个实现注入 NewController，无需改 UI 状态逻辑。
var (
	_ M1Engine             = (*LocalEngine)(nil)
	_ m3LiveDetailProvider = (*LocalEngine)(nil)
	_ M3PromptSource       = (*LocalEngine)(nil)
	_ M3FeedProvider       = (*LocalEngine)(nil)
)

// LocalEngineOptions 配置桌面与 CLI 共用的本地 M1 服务适配层。
// 它不实现跨角色调度或事务恢复（那是 internal/engine 的职责，Task 11 接入时
// 只需提供同等的 M1Engine 实现替换本适配层即可）。
type LocalEngineOptions struct {
	// GlobalDir 是全局配置目录（~/.coagents）；留空时取 discovery.GlobalDir()。
	GlobalDir string
	// DriverRoot 是 Coagents 受管驱动目录（driverinstall.Manager root）；留空时按 OS 数据目录推导。
	DriverRoot string
	// PermissionModes 是调用方已核实存在的 dsh 沙箱 preset 显式映射；未声明绝不猜测。
	PermissionModes map[string]string
	// Prober 可选注入自定义只读探针（默认使用真实 dsh 驱动与 CLI/ACP 桥接探测）。
	Prober discovery.Prober
	// AutoScan 为 true 时桌面启动即按「无缓存才自动扫描」规则异步启动发现。
	AutoScan bool
	// Manifests 是已通过校准的驱动证书（键为 driverID，如 "dsh-native"）。
	Manifests map[string]*calibration.Manifest
	// ManifestDir 指定校准清单目录（递归查找 manifest.json）；留空时同时检查 <GlobalDir>/calibration 与 ~/.coagents/calibration。
	ManifestDir string
	// ScopeDir 是写域屏障（ScopeManager）持久化目录；留空用 <GlobalDir>/scope-barriers，
	// 与 engine 的 scope-barriers 目录约定等价的会话级共享目录（同机各会话共享跨会话 tombstone）。
	ScopeDir string
	// ScopeGate 可选显式注入写域准入门；留空时按 ScopeDir 打开 ScopeManager 并用 engine.NewScopeAdmitGate 构造。
	// 无论哪种方式，门不可用/未配置时启动驱动轮次一律 fail-closed 拒绝。
	ScopeGate agent.AdmitGate
}

type localSession struct {
	proj     SessionProjection
	cancel   context.CancelFunc
	acp      *acp.Driver
	dsh      *dsh.Driver
	driverID string
}

// scanBatch 表示一个正在准备或正在运行的扫描批次，跳过动作可在任意阶段取消它。
type scanBatch struct {
	ctx           context.Context
	cancel        context.CancelFunc
	sc            *discovery.Scanner
	epoch         uint64
	epochKnown    bool
	skipRequested bool
	done          chan struct{}
}

// LocalEngine 是桌面与 CLI 共用的轻量 M1Engine 适配层。
// 职责边界：会话冻结快照、驱动实例引用、运行事件/退出码/停止事实只在这里发生；
// 上层 Controller 只提交 Command 并读取 Projection()，绝不自行改状态。
// 归档多进程约束：同一 GlobalDir 假定只由单一进程写入，进程间无锁/租约（多进程并发共用会互相覆盖
// run/session 归档）；需由调用方保证单实例或后续另行引入跨进程协调。
type LocalEngine struct {
	mu         sync.Mutex
	opts       LocalEngineOptions
	globalDir  string
	driverRoot string
	proj       Projection
	sessions   map[string]*localSession
	seq        int
	batch      *scanBatch
	acpDrivers map[string]*acp.Driver
	certs      map[string]*calibration.Manifest
	// gate 是每次真实驱动轮次前注入 Request 的写域准入门；nil 时 startRun fail-closed 拒绝启动。
	gate    agent.AdmitGate
	gateErr error
	// 归档持久化状态：archiveSeq/runClocks/eventLogAppends 由 e.mu 保护；archiveWritten 由 archiveMu 保护。
	archiveMu       sync.Mutex
	archiveSeq      map[string]uint64
	archiveWritten  map[string]uint64
	runClocks       map[string]runArchiveClock
	eventLogAppends map[string]int
	archiveDoneMu   sync.Mutex
	archiveDone     map[string]*archiveCompletion
	// eventLogMu 保护 events.jsonl 的追加句柄缓存：同一 run 复用同一 O_APPEND 句柄，避免每条事件重复打开/关闭；
	// 终态落盘后（或 runLoop 退出时）关闭并移除句柄。
	eventLogMu sync.Mutex
	eventLogs  map[string]*os.File
	// writeRunArchiveFile/writeRunPromptFile 是原子写入的可选替身（测试注入写入失败或慢写用）；nil 时使用 writeFileAtomic。
	writeRunArchiveFile func(path string, data []byte) error
	writeRunPromptFile  func(path string, data []byte) error
	// 瞬时告警跟踪（e.mu 保护）：首次失败保存此前 Notice；对应 run 后续成功归档/追加清除该告警，
	// 两类告警都清除后还原此前 Notice（期间出现其它告警则不覆盖）。
	archiveErrNotice  string
	archiveErrRunID   string
	eventLogErrNotice string
	eventLogErrRunID  string
	trackedBaseNotice string
	trackedBaseSaved  bool
	// restoredRuns 与 reopenFeeds 只在构造时从归档填充，构造完成后只读，供重开详情/群聊使用；
	// reopenFeeds 按会话 ID 索引，新会话查不到历史（不会把旧恢复会话历史带入新会话）。
	restoredRuns map[string]restoredRun
	reopenFeeds  map[string][]Message
}

// NewLocalEngine 构造共享的本地 M1 服务；在 Start() 后按 AutoScan 后台执行首次只读扫描。
func NewLocalEngine(opts LocalEngineOptions) *LocalEngine {
	globalDir := opts.GlobalDir
	if globalDir == "" {
		if d, err := discovery.GlobalDir(); err == nil {
			globalDir = d
		} else {
			globalDir = filepath.Join(os.TempDir(), ".coagents")
		}
	}
	driverRoot := opts.DriverRoot
	if driverRoot == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			base = os.TempDir()
		}
		driverRoot = filepath.Join(base, "Coagents", "drivers")
	}
	if opts.PermissionModes == nil {
		opts.PermissionModes = map[string]string{}
	}

	e := &LocalEngine{
		opts:            opts,
		globalDir:       globalDir,
		driverRoot:      driverRoot,
		sessions:        map[string]*localSession{},
		acpDrivers:      map[string]*acp.Driver{},
		certs:           loadCalibrationManifests(opts.Manifests, opts.ManifestDir, globalDir),
		archiveSeq:      map[string]uint64{},
		archiveWritten:  map[string]uint64{},
		runClocks:       map[string]runArchiveClock{},
		eventLogAppends: map[string]int{},
		archiveDone:     map[string]*archiveCompletion{},
		eventLogs:       map[string]*os.File{},
		restoredRuns:    map[string]restoredRun{},
		reopenFeeds:     map[string][]Message{},
	}
	// I4：为本地引擎构建写域准入门。默认与 cmd 两个二进制共用同一构造点；
	// 打开 ScopeManager 失败时不静默放行，保留 gate=nil 由 startRun fail-closed 并如实上报原因。
	if opts.ScopeGate != nil {
		e.gate = opts.ScopeGate
	} else {
		scopeDir := opts.ScopeDir
		if scopeDir == "" {
			scopeDir = filepath.Join(globalDir, "scope-barriers")
		}
		if scopes, serr := engine.OpenScopeManager(scopeDir); serr != nil {
			e.gateErr = fmt.Errorf("打开写域屏障目录 %s 失败: %w", scopeDir, serr)
		} else {
			e.gate = engine.NewScopeAdmitGate(scopes)
		}
	}
	e.loadRecentLocked()
	// 重开只读 <GlobalDir>/runs 下的持久归档恢复会话/群聊/详情；不探测驱动、不调用模型、不自动重跑。
	e.loadRunsLocked()

	sc := e.newScannerLocked(nil)
	if cf, err := sc.LoadCache(); err == nil {
		e.proj.Discovery.Instances = fromDiscoveryInstances(cf.Instances)
		e.proj.Discovery.Status = "已读取本机 agents.json 缓存（未自动重扫）"
		e.proj.Discovery.Epoch = cf.Epoch
	}
	e.refreshRoleTemplatesLocked()
	return e
}

// Start 按配置启动后台扫描（无完整缓存才自动扫描）。
func (e *LocalEngine) Start() {
	if e.opts.AutoScan {
		e.startScanAsync(true)
	}
}

func (e *LocalEngine) newScannerLocked(cands []discovery.Candidate) *discovery.Scanner {
	prober := e.opts.Prober
	if prober == nil {
		prober = discovery.ProberFunc(e.probeCandidate)
	}
	certs := make(map[string]*calibration.Manifest, len(e.certs))
	for k, m := range e.certs {
		certs[k] = m
	}
	return discovery.NewScanner(discovery.Options{
		GlobalDir:  e.globalDir,
		Candidates: cands,
		Prober:     prober,
		Certs:      certs,
	})
}

// loadCalibrationManifests 只读取已存在且通过 CertifiedAvailable() 的 manifest.json，绝不生成或伪造证书。
func loadCalibrationManifests(explicit map[string]*calibration.Manifest, manifestDir, globalDir string) map[string]*calibration.Manifest {
	out := map[string]*calibration.Manifest{}
	add := func(key string, m *calibration.Manifest) {
		if m == nil || m.CertifiedAvailable() != nil {
			return
		}
		if key == "" {
			key = normalizeCertDriverID(m)
		}
		if key != "" {
			out[key] = m
		}
	}
	for k, m := range explicit {
		add(k, m)
	}

	dirs := []string{}
	if manifestDir != "" {
		dirs = append(dirs, manifestDir)
	}
	if globalDir != "" {
		dirs = append(dirs, filepath.Join(globalDir, "calibration"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		homeCal := filepath.Join(home, ".coagents", "calibration")
		dup := false
		for _, d := range dirs {
			if filepath.Clean(d) == filepath.Clean(homeCal) {
				dup = true
			}
		}
		if !dup {
			dirs = append(dirs, homeCal)
		}
	}

	seenFile := map[string]bool{}
	for _, root := range dirs {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		// 支持两种布局：calibration/manifest.json（扁平）与 calibration/<driver>/manifest.json（子目录）。
		candidates := []string{filepath.Join(root, "manifest.json")}
		for _, ent := range entries {
			if ent.IsDir() {
				candidates = append(candidates, filepath.Join(root, ent.Name(), "manifest.json"))
			}
		}
		for _, file := range candidates {
			abs, _ := filepath.Abs(file)
			if seenFile[abs] {
				continue
			}
			seenFile[abs] = true
			b, err := os.ReadFile(file)
			if err != nil {
				continue
			}
			var m calibration.Manifest
			if err := json.Unmarshal(b, &m); err != nil {
				continue
			}
			add("", &m)
		}
	}
	return out
}

func normalizeCertDriverID(m *calibration.Manifest) string {
	switch m.Driver {
	case "dsh", "dsh-native", "deepseek-harness":
		return dsh.Name
	case "claude", "acp-claude":
		return "acp-claude"
	case "codex", "acp-codex":
		return "acp-codex"
	case "reasonix", "acp-reasonix":
		return "acp-reasonix"
	}
	return m.Driver
}

func (e *LocalEngine) certForDriverLocked(driverID, entryPath string) *calibration.Manifest {
	m := e.certs[driverID]
	if m == nil {
		return nil
	}
	if len(m.EntryArgv) == 0 || m.EntryArgv[0] == "" {
		return nil
	}
	// 只把与目标入口路径一致的证书传给驱动；其他入口的证书绝不冒用。
	if entryPath != "" && !sameFilePath(m.EntryArgv[0], entryPath) {
		return nil
	}
	return m
}

func sameFilePath(a, b string) bool {
	ra, ea := filepath.Abs(a)
	rb, eb := filepath.Abs(b)
	if ea != nil || eb != nil {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return strings.EqualFold(filepath.Clean(ra), filepath.Clean(rb))
}

// probeCandidate 对单个候选做只读版本/入口探测，绝不启动模型任务或读取凭据。
func (e *LocalEngine) probeCandidate(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
	if vendor == "dsh" || driverID == dsh.Name {
		e.mu.Lock()
		cert := e.certForDriverLocked(dsh.Name, path)
		pm := e.dshPermissionModesLocked(cert)
		e.mu.Unlock()
		d := dsh.NewDriver(dsh.Config{EntryPath: path, PermissionModes: pm, VerifiedManifest: cert})
		return d.Probe(ctx, agent.ProbeRequest{Path: path})
	}
	// ACP 系：先确认厂商 CLI 可执行与版本，再确认所需 ACP 桥接是否在本机存在。
	cliProbe := exec.CommandContext(ctx, path, "--version")
	out, err := cliProbe.Output()
	res := agent.ProbeResult{Path: path}
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			res.Status = agent.AgentUninstalled
			res.Err = err.Error()
			return res, nil
		}
		res.Found = true
		res.Status = agent.AgentBroken
		res.Err = err.Error()
		return res, nil
	}
	res.Found = true
	res.Version = strings.TrimSpace(string(out))
	bridgeName := bridgeExecutableForVendor(vendor)
	bridgePath, lookErr := exec.LookPath(bridgeName)
	cliEntry := agent.EntryInfo{Kind: "cli", Version: res.Version, Exec: path, Required: false, Compatible: true}
	if lookErr != nil {
		res.RuntimeOK = false
		res.Status = agent.AgentPendingDriver
		res.Entries = []agent.EntryInfo{
			cliEntry,
			{Kind: "acp", Exec: bridgeName, Required: true, Compatible: false, Missing: []string{bridgeName + " ACP bridge"}},
		}
		res.Err = "missing acp bridge: " + bridgeName
		return res, nil
	}
	// 找到桥接也只证明程序存在；未经真实模型校准证书时不标 available。
	res.RuntimeOK = true
	res.HandshakeOK = false
	res.Status = agent.AgentPendingDriver
	res.Entries = []agent.EntryInfo{
		cliEntry,
		{Kind: "acp", Version: bridgeProbeVersion(ctx, bridgePath), Exec: bridgePath, Required: true, Compatible: true},
	}
	res.Err = "已找到 ACP 桥接，尚未通过真实模型校准证书验证"
	return res, nil
}

func bridgeExecutableForVendor(vendor string) string {
	switch vendor {
	case "claude":
		return "claude-agent-acp"
	case "codex":
		return "codex-acp"
	default:
		return vendor + "-acp"
	}
}

func bridgeProbeVersion(ctx context.Context, path string) string {
	vctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vctx, path, "--version").CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func fromDiscoveryInstances(in []discovery.Instance) []DriverInstance {
	out := make([]DriverInstance, 0, len(in))
	for _, i := range in {
		out = append(out, DriverInstance{
			ID: i.ID, Vendor: i.Vendor, DriverID: i.DriverID, Label: i.Label,
			Path: i.Path, Version: i.Version, Status: i.Status, StatusReason: i.StatusReason,
			Bridge: i.Bridge, FixAction: i.FixAction, Missing: append([]string(nil), i.Missing...),
			Models: append([]agent.ModelInfo(nil), i.Models...), Caps: i.Caps,
		})
	}
	return out
}

func (e *LocalEngine) recentPath() string { return filepath.Join(e.globalDir, "workspaces.json") }

// GlobalDir 返回本服务使用的全局配置目录。
func (e *LocalEngine) GlobalDir() string { return e.globalDir }

func (e *LocalEngine) loadRecentLocked() {
	b, err := os.ReadFile(e.recentPath())
	if err != nil {
		return
	}
	var rec []string
	if json.Unmarshal(b, &rec) == nil {
		e.proj.RecentWorkspaces = rec
	}
}

func (e *LocalEngine) saveRecentLocked() {
	if err := os.MkdirAll(e.globalDir, 0o755); err != nil {
		e.proj.Notice = "保存最近工作区目录失败: " + err.Error()
		return
	}
	b, err := json.MarshalIndent(e.proj.RecentWorkspaces, "", "  ")
	if err != nil {
		e.proj.Notice = "编码最近工作区列表失败: " + err.Error()
		return
	}
	if err := os.WriteFile(e.recentPath(), b, 0o644); err != nil {
		e.proj.Notice = "写入最近工作区列表失败: " + err.Error()
	}
}

func (e *LocalEngine) refreshRoleTemplatesLocked() {
	all, err := roles.LoadAll(e.globalDir, "")
	if err != nil {
		e.proj.RoleTemplates = []RoleTemplateSummary{{ID: "analyst", Enabled: false, Error: err.Error()}}
		return
	}
	out := make([]RoleTemplateSummary, 0, len(all))
	for _, t := range all {
		out = append(out, RoleTemplateSummary{
			ID: t.Decl.ID, Name: t.Decl.Name, Enabled: !t.Decl.Disabled, Source: t.Source,
		})
	}
	e.proj.RoleTemplates = out
}

func (e *LocalEngine) defaultRoleLocked() string {
	for _, rt := range e.proj.RoleTemplates {
		if rt.ID == "analyst" && rt.Enabled && rt.Error == "" {
			return "analyst"
		}
	}
	for _, rt := range e.proj.RoleTemplates {
		if rt.Enabled && rt.Error == "" {
			return rt.ID
		}
	}
	// 无可用模板时不暗选，留空由界面显示修复入口。
	return ""
}

// Submit 处理桌面/CLI 命令并推进本地会话/运行事实。
func (e *LocalEngine) Submit(cmd Command) error {
	switch cmd.Kind {
	case "open-workspace":
		return e.openWorkspace(cmd)
	case "new-session":
		e.mu.Lock()
		defer e.mu.Unlock()
		dir := cmd.Workspace
		if dir == "" {
			if s, ok := e.sessions[e.proj.ActiveSessionID]; ok {
				dir = s.proj.Dir
			}
		}
		if dir == "" {
			return ErrNoSession
		}
		e.createSessionLocked(dir, cmd.Role, cmd.Model, cmd.DriverID)
		return nil
	case "set-default-role", "set-model", "set-driver":
		e.mu.Lock()
		defer e.mu.Unlock()
		s, ok := e.sessions[cmd.SessionID]
		if !ok {
			return fmt.Errorf("会话不存在: %s", cmd.SessionID)
		}
		if s.proj.Frozen {
			return ErrFrozenSession
		}
		switch cmd.Kind {
		case "set-default-role":
			s.proj.DefaultRole = cmd.Role
		case "set-model":
			s.proj.Model = cmd.Model
		case "set-driver":
			s.proj.DriverID = cmd.DriverID
		}
		return nil
	case "close-draft":
		e.mu.Lock()
		defer e.mu.Unlock()
		if cmd.SessionID == "" {
			return nil
		}
		s, ok := e.sessions[cmd.SessionID]
		if !ok {
			return nil
		}
		if s.proj.Frozen {
			return ErrFrozenSession
		}
		s.proj.Closed = true
		return nil
	case "submit-input", "start":
		return e.startRun(cmd)
	case "cancel":
		return e.cancelRun(cmd)
	case "skip-scan":
		// Controller 的 SkipScan 传入当前 View 的 Epoch；本地扫描在 epochKnown 前用本地句柄跳过，
		// 若 cmd.Epoch 与引擎侧 Epoch 不一致但当前仍在 Scanning，同样跳过当前在途批次，避免竞态点空。
		return e.skipCurrentScan(0)
	case "rescan":
		e.startScanAsync(false)
		return nil
	case "add-manual":
		return e.addManual(cmd)
	case "install-bridge":
		return e.inspectBridgeInstall(cmd.InstanceID)
	default:
		return fmt.Errorf("unsupported M1 command kind %q", cmd.Kind)
	}
}

func (e *LocalEngine) openWorkspace(cmd Command) error {
	path := filepath.Clean(strings.TrimSpace(cmd.Workspace))
	out, err := exec.Command("git", "-C", path, "rev-parse", "--is-inside-work-tree").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "true" {
		return fmt.Errorf("非 Git 工作区：%s（请手动运行 git init）", path)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	found := false
	for _, w := range e.proj.Workspaces {
		if filepath.Clean(w) == path {
			found = true
			break
		}
	}
	if !found {
		e.proj.Workspaces = append(e.proj.Workspaces, path)
	}
	rec := []string{path}
	for _, r := range e.proj.RecentWorkspaces {
		if filepath.Clean(r) != path {
			rec = append(rec, r)
		}
	}
	e.proj.RecentWorkspaces = rec
	e.saveRecentLocked()
	e.createSessionLocked(path, cmd.Role, cmd.Model, cmd.DriverID)
	return nil
}

func (e *LocalEngine) createSessionLocked(dir, role, model, driverID string) string {
	e.seq++
	id := fmt.Sprintf("ws-%d", e.seq)
	if role == "" {
		role = e.defaultRoleLocked()
	}
	s := &localSession{proj: SessionProjection{
		ID: id, Dir: dir, DefaultRole: role, Model: model, DriverID: driverID,
	}}
	e.sessions[id] = s
	e.proj.Sessions = append(e.proj.Sessions, s.proj)
	e.proj.ActiveSessionID = id
	return id
}

func (e *LocalEngine) roleSpecLocked(roleID, dir string) (agent.RoleSpec, error) {
	if roleID == "" {
		return agent.RoleSpec{}, errors.New("未选择可用默认角色模板（无可用模板时请先在设置中修复，不暗选默认）")
	}
	tpl, err := roles.Load(roleID, e.globalDir, dir)
	if err != nil {
		return agent.RoleSpec{}, fmt.Errorf("加载角色模板 %s 失败: %w", roleID, err)
	}
	if tpl.Decl.Disabled {
		return agent.RoleSpec{}, fmt.Errorf("角色模板 %s 已停用，请在设置中启用或选择其它模板", roleID)
	}
	return agent.RoleSpec{
		Prompt:   tpl.Decl.Prompt,
		Sandbox:  agent.SandboxPolicy(tpl.Decl.Sandbox),
		Approval: agent.ApprovalPolicy(tpl.Decl.Approval),
	}, nil
}

func (e *LocalEngine) pickDriverLocked(s *localSession) (string, string, agent.Caps, error) {
	if s.proj.DriverID != "" {
		for _, d := range e.proj.Discovery.Instances {
			if d.ID == s.proj.DriverID || d.DriverID == s.proj.DriverID {
				if d.Status != agent.AgentAvailable {
					return "", "", agent.Caps{}, fmt.Errorf("绑定驱动实例 %s 当前状态为 %s（%s）：受影响会话 %s 无法运行（§18 绑定失效一律拒绝，不换厂商/驱动）", d.Label, d.Status, d.StatusReason, s.proj.ID)
				}
				return d.Path, d.DriverID, d.Caps, nil
			}
		}
		return "", "", agent.Caps{}, fmt.Errorf("会话 %s 绑定的驱动实例 %s 已不在登记列表中，拒绝运行", s.proj.ID, s.proj.DriverID)
	}
	// 未显式绑定时只在 available 实例中选择；0 家可用时明确报错，不拿 pending-driver 冒充可用。
	for _, d := range e.proj.Discovery.Instances {
		if d.Status == agent.AgentAvailable {
			return d.Path, d.DriverID, d.Caps, nil
		}
	}
	var reasons []string
	for _, d := range e.proj.Discovery.Instances {
		if d.Status != agent.AgentAvailable {
			reasons = append(reasons, fmt.Sprintf("%s=%s(%s)", d.Label, d.Status, d.StatusReason))
		}
	}
	msg := "当前 0 家驱动可用（只有真实校准证书通过的入口才标 available）；请先在设置页查看实例状态、安装/配置桥接或手动指定已验证路径"
	if len(reasons) > 0 {
		msg += "；实例明细: " + strings.Join(reasons, "; ")
	}
	return "", "", agent.Caps{}, errors.New(msg)
}

func (e *LocalEngine) startRun(cmd Command) error {
	// 原文即真实 prompt：发给驱动与落盘归档的是同一份字节，不裁剪首尾空白，保证复制结果与实际运行一致。
	rawPrompt := cmd.Text
	if strings.TrimSpace(rawPrompt) == "" {
		return errors.New("输入内容为空")
	}
	// I4 fail-closed：写域准入门未配置/不可用时拒绝启动驱动轮次，
	// 在冻结会话或创建运行投影之前返回，不留半启动状态。
	if e.gate == nil {
		if e.gateErr != nil {
			return fmt.Errorf("写域准入门不可用，拒绝启动驱动轮次（fail-closed）: %w", e.gateErr)
		}
		return errors.New("写域准入门未配置，拒绝启动驱动轮次（fail-closed）")
	}
	e.mu.Lock()
	sid := cmd.SessionID
	if sid == "" {
		sid = e.proj.ActiveSessionID
	}
	s, ok := e.sessions[sid]
	if !ok {
		e.mu.Unlock()
		return ErrNoSession
	}
	if s.proj.Closed {
		e.mu.Unlock()
		return errors.New("该未启动草稿已关闭，请新建工作会话")
	}
	if s.cancel != nil && s.proj.Run != nil && (s.proj.Run.Status == "running" || s.proj.Run.Status == "cancelling") {
		e.mu.Unlock()
		return errors.New("当前会话已有正在运行的任务；运行期间补充指令请等待本轮结束")
	}

	firstFreeze := !s.proj.Frozen
	roleID := s.proj.DefaultRole
	if firstFreeze && cmd.Role != "" {
		roleID = cmd.Role
	}
	roleSpec, err := e.roleSpecLocked(roleID, s.proj.Dir)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	// 尚未冻结时用户本次提交附带的 DriverID 参与前置校验，但只在启动准备全部通过后写回会话。
	tmpSession := &localSession{proj: s.proj}
	if firstFreeze && cmd.DriverID != "" {
		tmpSession.proj.DriverID = cmd.DriverID
	}
	driverPath, driverID, caps, err := e.pickDriverLocked(tmpSession)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	model := s.proj.Model
	if firstFreeze && cmd.Model != "" {
		model = cmd.Model
	}

	// 沙箱、审批、模型覆盖能力的前置门控：不支持的请求在冻结前拒绝，不先锁草稿再失败。
	if roleSpec.Sandbox != "" && !caps.Sandbox {
		e.mu.Unlock()
		return fmt.Errorf("驱动 %s 未确认沙箱能力（Caps.Sandbox=false），无法满足角色沙箱策略 %q；首条输入未生效，规则未冻结", driverID, roleSpec.Sandbox)
	}
	if roleSpec.Approval == "ask" && driverID == dsh.Name {
		e.mu.Unlock()
		return errors.New("原生 headless 入口不支持交互审批（approval=ask），首条输入未生效且规则未冻结")
	}
	if model != "" && !caps.ModelOverride {
		e.mu.Unlock()
		return fmt.Errorf("显式模型 %q 不被驱动 %s 的已确认能力支持（Caps.ModelOverride=false），首条输入未生效且规则未冻结", model, driverID)
	}

	// 确定本次是 resume 还是 new：只有入口具备 Resume 能力且已有后端会话时才传 sessionID。
	backendID := s.proj.BackendSessID
	useResume := backendID != "" && caps.Resume && cmd.Mode != "new"

	// ACP 桥接启动命令必须在任何副作用（prompt 归档、驱动对象缓存）之前确定；缺失时保持草稿可改。
	var acpArgv []string
	if driverID != dsh.Name {
		acpArgv, _ = e.buildACPCommandLocked(driverID)
		if len(acpArgv) == 0 {
			e.mu.Unlock()
			return fmt.Errorf("未配置驱动 %s 的 ACP 桥接启动命令（可在实例 Bridge 字段指定桥接可执行路径、设 COAGENTS_ACP_COMMAND 或使用受管桥接目录），首条输入未生效且规则未冻结", driverID)
		}
	}

	runID := fmt.Sprintf("run-%s-%d", sid, time.Now().UnixNano())
	// prompt 归档先于驱动对象构造/缓存：归档失败时本次运行不启动，也不留下驱动缓存等副作用。
	if err := e.writeRunPrompt(runID, rawPrompt); err != nil {
		// writeFileAtomic 可能已经建出本次 run 目录（prompt 写失败时为空目录），清理掉，避免重开时被当成损坏归档。
		_ = os.RemoveAll(filepath.Join(e.globalDir, "runs", runID))
		e.mu.Unlock()
		return fmt.Errorf("持久化 prompt 原文失败，未启动运行: %w", err)
	}

	// 构造运行驱动对象与启动参数：任一失败都在设置 Frozen=true 之前返回，保持草稿可改。
	var drv agent.Agent
	var dshDrv *dsh.Driver
	var acpDrv *acp.Driver
	prevACP, prevDriverID := s.acp, s.driverID
	if driverID == dsh.Name {
		cert := e.certForDriverLocked(dsh.Name, driverPath)
		pm := e.dshPermissionModesLocked(cert)
		dshDrv = dsh.NewDriver(dsh.Config{EntryPath: driverPath, PermissionModes: pm, VerifiedManifest: cert})
		drv = dshDrv
	} else {
		// 同一 UI 会话固定复用同一个 *acp.Driver 实例，保留其内部 sessions(cwd) 映射。
		if s.acp == nil || s.driverID != driverID {
			s.acp = e.cachedACPDriverLocked(sid, driverID, acpArgv)
		}
		acpDrv = s.acp
		drv = acpDrv
	}

	nextProj := s.proj
	nextProj.DefaultRole = roleID
	if firstFreeze {
		nextProj.Model = model
		nextProj.DriverID = driverID
		nextProj.Frozen = true
		nextProj.FrozenSummary = fmt.Sprintf("默认角色 %s · 驱动 %s · 模型 %s（启动后规则只读冻结）", roleID, driverID, modelLabel(model))
	}
	nextProj.Run = &RunProjection{
		RunID: runID, Status: "running", Model: modelLabel(model), Driver: driverID, DriverID: driverID,
		Caps: caps,
	}
	nextProj.BackendSessID = "" // 若本轮不可续跑/非 resume，旧会话绑定不沿用；结束后由真实回执写入
	// 初始归档先于提交内存投影/启动驱动写入：写失败时本次运行不启动，会话保持原投影（未冻结、无 run），
	// 并清理本次已建的 prompt 目录，避免留下看似已启动的归档或半启动状态。
	initialSnap, _ := e.snapshotRunLocked(&localSession{proj: nextProj}, runID)
	if err := e.writeRunArchiveSnapshot(initialSnap); err != nil {
		delete(e.runClocks, runID)
		delete(e.archiveSeq, runID)
		s.acp, s.driverID = prevACP, prevDriverID
		_ = os.RemoveAll(filepath.Join(e.globalDir, "runs", runID))
		e.proj.Notice = archiveFailureNotice(runID, err)
		e.mu.Unlock()
		return fmt.Errorf("归档运行状态失败，未启动运行: %w", err)
	}
	// 终态归档完成信号必须在启动 runLoop 前注册，RunTurn 据此等待终态快照真正落盘（而非仅内存终态）。
	e.registerRunArchiveCompletion(runID)
	s.proj = nextProj
	e.writeSessionToListLocked(s)

	runCtx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.driverID = driverID
	s.dsh = dshDrv
	// I4：注入写域准入门与轮次上下文（与 engine.AgentRunner 同一约定）。
	// M1 单成员轮次没有步骤级 ActionPlan，按冻结沙箱诚实声明写域：
	//   - read-only 角色：完整空写域（明确无写副作用）；
	//   - 其余：会话工作区（Kind=repo，可判定的最粗有限域）。
	// 跨会话 tombstone（Cancelling/Unknown/路径冲突）仍会如实阻断。
	repoIdentity := s.proj.Dir
	if abs, aerr := filepath.Abs(s.proj.Dir); aerr == nil {
		repoIdentity = filepath.Clean(abs)
	}
	m1WriteKeys := agent.DomainSet{Complete: true, EvidenceRef: "m1-session-workspace"}
	if roleSpec.Sandbox != "read-only" {
		m1WriteKeys.Keys = []agent.DomainKey{{Kind: "repo", Identity: repoIdentity}}
	}
	req := agent.Request{
		SessionID: "", MemberID: roleID, Cwd: s.proj.Dir, Prompt: rawPrompt,
		Role: roleSpec, Model: model, Approval: roleSpec.Approval, Sandbox: roleSpec.Sandbox,
		Gate: e.gate, RunID: runID, RepoIdentity: repoIdentity,
		Plan: agent.ActionPlan{
			ID: "ap-m1-" + runID, MemberID: roleID, EntryProfile: "m1-local", Operation: "write",
			WriteKeys: m1WriteKeys,
		},
	}
	if useResume {
		req.SessionID = backendID
		if acpDrv != nil {
			// resume 前显式绑定同 cwd，避免重建驱动实例后 cwd 映射缺失导致续跑必败。
			acpDrv.BindSession(backendID, s.proj.Dir)
		}
	}
	e.mu.Unlock()

	go e.runLoop(sid, runID, runCtx, cancel, drv, req, dshDrv, acpDrv)
	return nil
}

// dshPermissionModesLocked 只使用调用方显式授权的沙箱 preset 映射（绝不从字符串猜 CLI preset 名）。
func (e *LocalEngine) dshPermissionModesLocked(_ *calibration.Manifest) map[string]string {
	out := map[string]string{}
	for k, v := range e.opts.PermissionModes {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

func (e *LocalEngine) cachedACPDriverLocked(key, driverID string, argv []string) *acp.Driver {
	cacheKey := key + "|" + driverID + "|" + strings.Join(argv, "\x00")
	if d := e.acpDrivers[cacheKey]; d != nil {
		return d
	}
	d := acp.NewDriver(acp.Config{Command: argv})
	e.acpDrivers[cacheKey] = d
	return d
}

// RunTurn 同步执行一轮运行直到驱动返回真实终态与 StopFacts（供 CLI `run` 与后台任务调用）。
// 会话冻结规则与 startRun 完全相同：只有收到有效输入并准备启动时才冻结。
// 返回前等待 runLoop 的终态持久化完成信号（run.json 终态快照，含完整 Events/Final/停止事实，含重试后的落盘）：
// 终态归档写入失败时返回包装错误（内存终态投影仍保留并已写 Notice），绝不把尚未持久化的终态当作已保存返回。
func (e *LocalEngine) RunTurn(cmd Command) (RunProjection, error) {
	if err := e.startRun(cmd); err != nil {
		return RunProjection{}, err
	}
	sid := cmd.SessionID
	if sid == "" {
		sid = e.Projection().ActiveSessionID
	}
	p0 := e.Projection()
	s0, ok := findSessionProjection(p0, sid)
	if !ok || s0.Run == nil || s0.Run.RunID == "" {
		return RunProjection{}, errors.New("启动运行后缺少 run 投影")
	}
	runID := s0.Run.RunID
	// 完成信号只在 runLoop 写完终态归档（成功或失败）后发出；收到后内存投影必已是终态。
	persistErr := e.waitRunArchiveFinal(runID)
	p := e.Projection()
	s, ok := findSessionProjection(p, sid)
	if ok && s.Run != nil && s.Run.RunID == runID {
		if persistErr != nil {
			return *s.Run, fmt.Errorf("运行终态归档未成功落盘: %w", persistErr)
		}
		return *s.Run, nil
	}
	if persistErr != nil {
		return RunProjection{}, fmt.Errorf("运行终态归档未成功落盘: %w", persistErr)
	}
	return RunProjection{}, fmt.Errorf("run %s 结束后缺少终态投影", runID)
}

func modelLabel(model string) string {
	if strings.TrimSpace(model) == "" {
		return "跟随 CLI 默认"
	}
	return model
}

func (e *LocalEngine) buildACPCommandLocked(driverID string) ([]string, string) {
	// 1. 显式环境变量覆盖（完整 argv，用户自己负责桥接参数）。
	if raw := os.Getenv("COAGENTS_ACP_COMMAND"); raw != "" {
		return strings.Fields(raw), "env:COAGENTS_ACP_COMMAND"
	}
	for _, d := range e.proj.Discovery.Instances {
		if d.DriverID != driverID {
			continue
		}
		// 2. 实例投影中记录的桥接路径/命令（Bridge 为可执行路径或 PATH 中桥接名时）。
		if d.Bridge != "" {
			if info, err := os.Stat(d.Bridge); err == nil && !info.IsDir() {
				return []string{d.Bridge}, "instance.Bridge"
			}
			if p, err := exec.LookPath(d.Bridge); err == nil {
				return []string{p}, "instance.Bridge(PATH)"
			}
		}
	}
	// 3. Coagents 受管目录中已激活的桥接版本入口（只读 active/<id>.json）。
	mgr := driverinstall.NewManager(e.driverRoot)
	for _, candID := range []string{driverID, "acp-bridge"} {
		if active, err := mgr.Active(candID); err == nil {
			if p := findBridgeEntryInDir(active.Dir); p != "" {
				return []string{p}, "managed:" + candID
			}
		}
	}
	// 4. 标准 ACP 桥接名在 PATH 中可找到时（不拿厂商裸 CLI 冒充 ACP 服务）。
	vendor := strings.TrimPrefix(driverID, "acp-")
	if vendor != driverID {
		for _, name := range []string{bridgeExecutableForVendor(vendor), "acp-" + vendor} {
			if p, err := exec.LookPath(name); err == nil {
				return []string{p}, "path:" + name
			}
		}
	}
	return nil, "none"
}

func findBridgeEntryInDir(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := strings.ToLower(ent.Name())
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".json") {
			continue
		}
		if strings.Contains(name, "acp") || strings.Contains(name, "bridge") {
			if strings.HasSuffix(name, ".exe") || strings.HasSuffix(name, ".cmd") || strings.HasSuffix(name, ".bat") || !strings.Contains(name, ".") {
				return filepath.Join(dir, ent.Name())
			}
		}
	}
	return ""
}

type localRunOutcome struct {
	res   agent.Result
	facts agent.StopFacts
	err   error
}

func (e *LocalEngine) runLoop(sid, runID string, ctx context.Context, cancel context.CancelFunc, drv agent.Agent, req agent.Request, dshDrv *dsh.Driver, acpDrv *acp.Driver) {
	// 无论终态归档写入成功与否都要发出完成信号，RunTurn 才能区分「已落盘」与「写入失败」而不会永久等待。
	var finalPersistErr error
	defer func() { e.signalRunArchiveFinal(runID, finalPersistErr) }()
	defer cancel()
	defer e.closeRunEventLog(runID)
	evCh := make(chan agent.Event, 128)
	doneCh := make(chan localRunOutcome, 1)
	go func() {
		if dshDrv != nil {
			res, facts, err := dshDrv.RunWithFacts(ctx, req, evCh)
			doneCh <- localRunOutcome{res: res, facts: facts, err: err}
			return
		}
		res, err := acpDrv.Run(ctx, req, evCh)
		doneCh <- localRunOutcome{res: res, facts: acpDrv.LastStopFacts(), err: err}
	}()

	var out localRunOutcome
	for {
		select {
		case ev := <-evCh:
			e.appendEvent(sid, runID, ev)
		case out = <-doneCh:
			for {
				select {
				case ev := <-evCh:
					e.appendEvent(sid, runID, ev)
				default:
					goto drained
				}
			}
		}
	drained:
		break
	}

	e.mu.Lock()
	s, ok := e.sessions[sid]
	if !ok || s.proj.Run == nil || s.proj.Run.RunID != runID {
		e.mu.Unlock()
		finalPersistErr = fmt.Errorf("run %s 已不在当前会话投影中，未能写入终态归档", runID)
		return
	}
	s.cancel = nil
	r := s.proj.Run
	r.Final = out.res.Final
	r.ExitCode = out.res.ExitCode
	r.HasExitCode = true
	if out.res.SessionID != "" {
		s.proj.BackendSessID = out.res.SessionID
	}
	r.ProcessTreeReaped = out.facts.ProcessTreeReaped
	r.OutputsClosed = out.facts.ClosedOutputs
	// 工具/外部副作用没有单独证据前始终未证实，不从进程退出或输出关闭推断。
	r.ToolsStopped = len(out.facts.ToolEvidence) > 0 && len(out.facts.UnknownTools) == 0
	r.EffectsStopped = len(out.facts.EffectEvidence) > 0 && len(out.facts.UnknownEffects) == 0
	r.Status = "completed"
	if r.StopEvidence != "" || ctx.Err() != nil {
		r.Status = "cancelled"
	} else if out.err != nil || out.res.Err != nil || out.res.ExitCode != 0 {
		r.Status = "failed"
	}
	if out.err != nil {
		r.Err = out.err.Error()
	} else if out.res.Err != nil {
		r.Err = out.res.Err.Error()
	}
	e.writeSessionToListLocked(s)
	snap, hasSnap := e.snapshotRunLocked(s, runID)
	e.mu.Unlock()
	if !hasSnap {
		finalPersistErr = fmt.Errorf("run %s 缺少终态归档快照", runID)
		return
	}
	// 终态快照（含完整 Events、Final 与停止事实）同步写入后才由 defer 发出完成信号；写失败也会携带错误发出。
	finalPersistErr = e.persistRunSnapshot(snap)
}

func (e *LocalEngine) appendEvent(sid, runID string, ev agent.Event) {
	e.mu.Lock()
	s, ok := e.sessions[sid]
	if !ok || s.proj.Run == nil || s.proj.Run.RunID != runID {
		e.mu.Unlock()
		return
	}
	r := s.proj.Run
	text := ev.Text
	if ev.Tool != "" {
		text = "[" + ev.Tool + "] " + text
	}
	summary := EventSummary{Seq: ev.Seq, Kind: string(ev.Kind), Text: text, Tool: ev.Tool, Truncated: ev.Truncated}
	r.Events = append(r.Events, summary)
	if ev.Kind == agent.EventText && text != "" {
		r.Final += text
	}
	e.writeSessionToListLocked(s)
	if e.eventLogAppends == nil {
		e.eventLogAppends = map[string]int{}
	}
	e.eventLogAppends[runID]++
	syncNow := e.eventLogAppends[runID]%eventLogSyncEvery == 0
	e.mu.Unlock()

	// 事件只追加到 events.jsonl（O(1)，不重写整个 run.json）；终态 run.json 仍含完整 Events 作为最终权威。
	// 追加失败不丢已接受的内存事件，但必须写可读 Notice；后续同 run 追加成功时清除该瞬时告警。
	if err := e.appendRunEventLog(runID, summary, time.Now().UTC(), syncNow); err != nil {
		e.mu.Lock()
		e.setEventLogFailureNoticeLocked(runID, err)
		e.mu.Unlock()
		return
	}
	e.mu.Lock()
	e.clearEventLogFailureNoticeLocked(runID)
	e.mu.Unlock()
}

func (e *LocalEngine) writeSessionToListLocked(s *localSession) {
	for i := range e.proj.Sessions {
		if e.proj.Sessions[i].ID == s.proj.ID {
			e.proj.Sessions[i] = s.proj
			return
		}
	}
}

// cancelRun 原子校验期望 run 与运行态后才发出取消请求：只有当前 run 仍为 running 才转 cancelling，
// 已完成/失败/已取消/已在取消中的 run 一律拒绝且投影不变。Fields["runId"] 是点击瞬间看到的 run，
// 校验与状态迁移在同一把锁内完成，避免 run 已切换后误取消新 run。
func (e *LocalEngine) cancelRun(cmd Command) error {
	expectedRunID := ""
	if cmd.Fields != nil {
		expectedRunID = cmd.Fields["runId"]
	}
	if expectedRunID == "" {
		return errors.New("取消命令缺少期望 runId，拒绝发送")
	}
	e.mu.Lock()
	sessionID := cmd.SessionID
	if sessionID == "" {
		sessionID = e.proj.ActiveSessionID
	}
	s, ok := e.sessions[sessionID]
	if !ok {
		e.mu.Unlock()
		return ErrNoSession
	}
	r := s.proj.Run
	if r == nil {
		e.mu.Unlock()
		return errors.New("当前会话没有正在运行的任务，未发送取消")
	}
	if r.RunID != expectedRunID {
		e.mu.Unlock()
		return fmt.Errorf("run 已变化（期望 %s，当前 %s），未发送取消", expectedRunID, r.RunID)
	}
	if r.Status != "running" {
		e.mu.Unlock()
		return fmt.Errorf("run %s 当前状态为 %s（非运行中），未发送取消", r.RunID, r.Status)
	}
	cancel := s.cancel
	backendID := s.proj.BackendSessID
	runID := r.RunID
	r.Status = "cancelling"
	r.StopEvidence = "cancel-request-sent"
	e.writeSessionToListLocked(s)
	snap, hasSnap := e.snapshotRunLocked(s, runID)
	acpDrv := s.acp
	e.mu.Unlock()

	// 取消请求与真实停止事实分开：只发请求，不把取消请求当已停止。
	if cancel != nil {
		cancel()
	}
	if hasSnap {
		e.persistRunSnapshot(snap)
	}
	if acpDrv != nil {
		go func() {
			cctx, cc := context.WithTimeout(context.Background(), 5*time.Second)
			defer cc()
			facts, _ := acpDrv.Cancel(cctx, backendID)
			e.mu.Lock()
			var update runArchive
			var updated bool
			if s.proj.Run != nil && s.proj.Run.RunID == runID {
				s.proj.Run.ProcessTreeReaped = s.proj.Run.ProcessTreeReaped || facts.ProcessTreeReaped
				s.proj.Run.OutputsClosed = s.proj.Run.OutputsClosed || facts.ClosedOutputs
				e.writeSessionToListLocked(s)
				update, updated = e.snapshotRunLocked(s, runID)
			}
			e.mu.Unlock()
			if updated {
				e.persistRunSnapshot(update)
			}
		}()
	}
	return nil
}

// skipCurrentScan 在批次任意阶段（收集候选或探测中）标记跳过、取消批次 ctx 并调用 Scanner.Skip。
func (e *LocalEngine) skipCurrentScan(epoch uint64) error {
	e.mu.Lock()
	b := e.batch
	if b == nil {
		if e.proj.Discovery.Scanning {
			e.proj.Discovery.Scanning = false
			e.proj.Discovery.Skipped = true
			e.proj.Discovery.Status = "已跳过扫描：未写入 agents.json 缓存"
		}
		e.mu.Unlock()
		return nil
	}
	if epoch != 0 && b.epochKnown && b.epoch != epoch {
		e.mu.Unlock()
		return nil
	}
	b.skipRequested = true
	sc := b.sc
	bEpoch := b.epoch
	known := b.epochKnown
	e.mu.Unlock()

	// 先取消 context 立即停止候选采集/后续探测，再调用 Scanner.Skip 收敛其内部批次状态。
	b.cancel()
	if sc != nil && known {
		_ = sc.Skip(bEpoch)
	}

	e.mu.Lock()
	if e.batch == b {
		e.proj.Discovery.Scanning = false
		e.proj.Discovery.Skipped = true
		e.proj.Discovery.Status = "已跳过扫描：本批未写入 agents.json，无后台继续写入"
	}
	e.mu.Unlock()
	return nil
}

func (e *LocalEngine) startScanAsync(automatic bool) {
	e.mu.Lock()
	if e.proj.Discovery.Scanning {
		// 同批重扫复用当前在途扫描，不排队隐式续扫。
		e.mu.Unlock()
		return
	}
	bctx, cancel := context.WithCancel(context.Background())
	b := &scanBatch{ctx: bctx, cancel: cancel, done: make(chan struct{})}
	e.batch = b
	e.proj.Discovery.Scanning = true
	e.proj.Discovery.Skipped = false
	e.proj.Discovery.Status = "正在收集候选入口…"
	e.mu.Unlock()

	go func() {
		defer close(b.done)
		defer b.cancel()

		// 候选收集支持 ctx 取消；若收集阶段已被跳过，绝不启动扫描或写缓存。
		cands, _ := discovery.CollectCandidates(bctx, discovery.DefaultSourceOptions())
		if bctx.Err() != nil || e.isSkipRequested(b) {
			e.markBatchSkipped(b)
			return
		}
		sc := e.newScannerLocked(cands)
		epoch, done := sc.ScanAsync(bctx, automatic)

		e.mu.Lock()
		if e.batch != b {
			e.mu.Unlock()
			_ = sc.Skip(epoch)
			b.cancel()
			return
		}
		b.sc = sc
		b.epoch = epoch
		b.epochKnown = true
		skipNow := b.skipRequested
		e.mu.Unlock()

		if skipNow || bctx.Err() != nil {
			_ = sc.Skip(epoch)
		}
		<-done

		e.mu.Lock()
		if e.batch != b {
			e.mu.Unlock()
			return
		}
		defer e.mu.Unlock()
		e.proj.Discovery.Scanning = false
		if skipNow || b.skipRequested {
			e.proj.Discovery.Skipped = true
			e.proj.Discovery.Status = "已跳过扫描：本批未写入 agents.json，无后台继续写入"
			return
		}
		// 读取磁盘完整缓存以确认是否确实写入；未写缓存时不伪造已登记实例。
		if cf, err := sc.LoadCache(); err == nil && cf.Epoch == epoch {
			e.proj.Discovery.Instances = fromDiscoveryInstances(cf.Instances)
			e.proj.Discovery.Epoch = cf.Epoch
			e.proj.Discovery.Status = fmt.Sprintf("扫描完成：登记 %d 个实例", len(cf.Instances))
		} else {
			e.proj.Discovery.Status = "扫描结束（未写入完整缓存）"
		}
	}()
}

func (e *LocalEngine) isSkipRequested(b *scanBatch) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return b.skipRequested
}

func (e *LocalEngine) markBatchSkipped(b *scanBatch) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.batch == b {
		e.proj.Discovery.Scanning = false
		e.proj.Discovery.Skipped = true
		e.proj.Discovery.Status = "已跳过扫描：本批在候选收集阶段取消，未写缓存、无后台工作"
	}
}

func (e *LocalEngine) addManual(cmd Command) error {
	sc := e.newScannerLocked(nil)
	ctx, cancel := context.WithTimeout(context.Background(), discovery.VersionTimeout+2*time.Second)
	defer cancel()
	id := "manual-" + cmd.Vendor
	inst, err := sc.AddManual(ctx, id, cmd.Vendor, cmd.Path)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	dvi := fromDiscoveryInstances([]discovery.Instance{inst})[0]
	replaced := false
	for i := range e.proj.Discovery.Instances {
		if e.proj.Discovery.Instances[i].ID == inst.ID {
			e.proj.Discovery.Instances[i] = dvi
			replaced = true
			break
		}
	}
	if !replaced {
		e.proj.Discovery.Instances = append(e.proj.Discovery.Instances, dvi)
	}
	return nil
}

// ScanOnce 执行一次同步只读扫描，并注册为可跳过批次（`Submit(skip-scan)` 可取消它且保证不写缓存）；
// manualPath 非空时走与手动添加相同的真实单路径探测。
func (e *LocalEngine) ScanOnce(ctx context.Context, manualPath, vendor string) (discovery.ScanReport, error) {
	if manualPath != "" {
		if vendor == "" {
			vendor = "dsh"
		}
		inst, err := e.addManualResult(ctx, vendor, manualPath)
		if err != nil {
			return discovery.ScanReport{}, err
		}
		return discovery.ScanReport{Instances: []discovery.Instance{inst}}, nil
	}
	bctx, cancel := context.WithCancel(ctx)
	defer cancel()
	e.mu.Lock()
	if e.batch != nil && e.proj.Discovery.Scanning {
		e.mu.Unlock()
		return discovery.ScanReport{}, errors.New("已有扫描批次正在进行，请使用 skip-scan 跳过后再试")
	}
	b := &scanBatch{ctx: bctx, cancel: cancel}
	e.batch = b
	e.proj.Discovery.Scanning = true
	e.proj.Discovery.Skipped = false
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		if e.batch == b {
			e.proj.Discovery.Scanning = false
		}
		e.mu.Unlock()
	}()

	cands, _ := discovery.CollectCandidates(bctx, discovery.DefaultSourceOptions())
	if bctx.Err() != nil || e.isSkipRequested(b) {
		e.markBatchSkipped(b)
		return discovery.ScanReport{Skipped: true}, nil
	}
	// 用 bctx 运行真实同步 sc.Scan：若用户在任意时刻调用 skip-scan，skipCurrentScan 会
	// b.cancel()（runBatch 检测 ctx.Err()!=nil 返回 Skipped=true 且不写缓存）。
	// 返回值完全来自 discovery.Scanner，不伪造 Skipped 报告，也不残留后台写缓存 goroutine。
	sc := e.newScannerLocked(cands)
	rep, err := sc.Scan(bctx, false)
	e.mu.Lock()
	if e.batch == b {
		e.proj.Discovery.Scanning = false
		e.proj.Discovery.Skipped = rep.Skipped
		if rep.Skipped {
			e.proj.Discovery.Status = "已跳过扫描：本批未写入 agents.json，无后台继续写入"
		} else {
			e.proj.Discovery.Instances = fromDiscoveryInstances(rep.Instances)
			e.proj.Discovery.Epoch = rep.Epoch
			e.proj.Discovery.Status = fmt.Sprintf("扫描完成：登记 %d 个实例", len(rep.Instances))
		}
	}
	e.mu.Unlock()
	return rep, err
}

func (e *LocalEngine) addManualResult(ctx context.Context, vendor, path string) (discovery.Instance, error) {
	sc := e.newScannerLocked(nil)
	inst, err := sc.AddManual(ctx, "manual-"+vendor, vendor, path)
	if err != nil {
		return discovery.Instance{}, err
	}
	e.mu.Lock()
	dvi := fromDiscoveryInstances([]discovery.Instance{inst})[0]
	found := false
	for i := range e.proj.Discovery.Instances {
		if e.proj.Discovery.Instances[i].ID == inst.ID {
			e.proj.Discovery.Instances[i] = dvi
			found = true
		}
	}
	if !found {
		e.proj.Discovery.Instances = append(e.proj.Discovery.Instances, dvi)
	}
	e.mu.Unlock()
	return inst, nil
}

// ProbePath 对指定入口路径执行一次只读 Probe（不启动模型任务）。
func (e *LocalEngine) ProbePath(ctx context.Context, vendor, path string) (agent.ProbeResult, error) {
	driverID := "dsh-native"
	if vendor != "" && vendor != "dsh" {
		driverID = "acp-" + vendor
	}
	return e.probeCandidate(ctx, vendor, driverID, path)
}

func (e *LocalEngine) inspectBridgeInstall(instanceID string) error {
	mgr := driverinstall.NewManager(e.driverRoot)
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, inst := range e.proj.Discovery.Instances {
		if inst.ID != instanceID {
			continue
		}
		if inst.DriverID == dsh.Name {
			e.proj.Notice = "DeepSeek Harness 使用原生驱动，无需 ACP 桥接"
			return nil
		}
		if active, err := mgr.Active("acp-bridge"); err == nil {
			e.proj.Notice = fmt.Sprintf("检测到受管桥接版本 %s（%s）；如需启用请通过「手动添加路径」指向受管入口并重探", active.Version, active.Dir)
			return nil
		}
		e.proj.Notice = "暂无已验证的受管桥接包目录（受管安装需固定版本/SHA256 与真实模型验通证明）；请先在设置页「手动添加路径」指定已安装的 ACP 桥接入口。"
		return nil
	}
	return fmt.Errorf("未找到驱动实例 %s", instanceID)
}

// Projection 返回当前只读投影的深拷贝，供 UI 在任意 goroutine 安全读取。
func (e *LocalEngine) Projection() Projection {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.proj
	p.Workspaces = append([]string(nil), e.proj.Workspaces...)
	p.RecentWorkspaces = append([]string(nil), e.proj.RecentWorkspaces...)
	p.RoleTemplates = append([]RoleTemplateSummary(nil), e.proj.RoleTemplates...)
	p.Discovery.Instances = append([]DriverInstance(nil), e.proj.Discovery.Instances...)
	p.Sessions = make([]SessionProjection, len(e.proj.Sessions))
	for i, s := range e.proj.Sessions {
		p.Sessions[i] = s
		if s.Run != nil {
			rc := *s.Run
			rc.Events = append([]EventSummary(nil), s.Run.Events...)
			p.Sessions[i].Run = &rc
		}
	}
	return p
}

const (
	localStepRetryUnsupportedReason  = "当前本地适配层未提供可用的 step 重试能力（不会伪造已重试）"
	localStepReworkUnsupportedReason = "当前本地适配层未提供可用的 step 打回能力（不会伪造已打回）"
)

// safeRunID 只接受单一路径分量形态的 runID，避免归档路径被 ../ 或盘符/分隔符带出 runs 目录。
func safeRunID(runID string) bool {
	if runID == "" || runID == "." || runID == ".." {
		return false
	}
	for _, r := range runID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

func (e *LocalEngine) promptPath(runID string) (string, bool) {
	if !safeRunID(runID) {
		return "", false
	}
	return filepath.Join(e.globalDir, "runs", runID, "prompt.txt"), true
}

// writeRunPrompt 把真实 prompt 原文逐字节原子写入 <GlobalDir>/runs/<runID>/prompt.txt（0600）。
func (e *LocalEngine) writeRunPrompt(runID, prompt string) error {
	path, ok := e.promptPath(runID)
	if !ok {
		return fmt.Errorf("非法的 runID %q", runID)
	}
	if e.writeRunPromptFile != nil {
		if err := e.writeRunPromptFile(path, []byte(prompt)); err != nil {
			return fmt.Errorf("写入 prompt 归档: %w", err)
		}
		return nil
	}
	if err := writeFileAtomic(filepath.Dir(path), ".prompt-*.tmp", path, []byte(prompt), 0o600); err != nil {
		return fmt.Errorf("写入 prompt 归档: %w", err)
	}
	return nil
}

// M3RunPrompt 逐字节读取该 run 启动时持久化的 prompt 原文（不裁剪、不重新拼接上下文），供 M3 复制动作使用。
// 有效运行的 prompt 必非空（空白输入不会启动运行），因此归档不存在、为空、不可读或 runID 非法时返回 ("", false)。
func (e *LocalEngine) M3RunPrompt(runID string) (string, bool) {
	prompt, err := e.readPromptArchive(runID)
	if err != nil || prompt == "" {
		return "", false
	}
	return prompt, true
}

// M3FeedMessages 实现 M3FeedProvider：按会话 ID 返回本次构造时从磁盘归档恢复的该会话历史群聊消息
// （按时间顺序，旧在前）；会话未恢复、为空或不匹配时返回 nil，绝不返回其它会话的历史。
// 每个恢复 run 一条用户原文（prompt.txt）与一条结果（有 Final 时为成员结果）或诚实系统状态说明；
// 只读构造时恢复的快照，不探测/不调用模型，也不包含本进程新产生的 run（那些由 M3Controller 的
// c.messages/engineRunMessages 提供，并按 ID 去重）。
func (e *LocalEngine) M3FeedMessages(sessionID string) []Message {
	feed := e.reopenFeeds[sessionID]
	out := make([]Message, 0, len(feed))
	for _, m := range feed {
		cp := m
		cp.Refs = append([]string(nil), m.Refs...)
		out = append(out, cp)
	}
	return out
}

// localRunHasMember 校验 memberID 是否属于该本地 run：LocalEngine 单成员轮次的成员即会话冻结角色 role，
// 引擎气泡使用的成员标识是 role+"."+role；其它伪成员不返回 live，避免伪造的 member 打开/取消他人详情。
func localRunHasMember(sess SessionProjection, memberID string) bool {
	role := sess.DefaultRole
	if role == "" || memberID == "" {
		return false
	}
	return memberID == role || memberID == role+"."+role
}

// M3SessionDetail 为 M3 成员详情提供 LocalEngine 当前会话运行成员的只读快照、
// 可用动作 claims 与真实事件条目；纯只读，不启动模型或修改会话状态。
// runID 非空时必须精确命中对应 run，且 memberID 必须属于该 run；绝不退回活动会话或伪成员冒充路由目标。
func (e *LocalEngine) M3SessionDetail(runID, memberID string) (DetailLiveState, DetailClaims, []DetailItemView) {
	p := e.Projection()
	var sess SessionProjection
	var r *RunProjection
	if runID != "" {
		for _, s := range p.Sessions {
			if s.Run != nil && s.Run.RunID == runID {
				sess = s
				r = s.Run
				break
			}
		}
		if r == nil {
			// 非该会话最新的历史 run 不在 SessionProjection 中：改读构造时恢复的归档快照，
			// 不依赖内存事件、不改变会话当前 run，也不触发重跑。
			if rr, ok := e.restoredRuns[runID]; ok {
				rc := cloneRunProjection(rr.run)
				sess = SessionProjection{ID: rr.sessionID, Dir: rr.dir, Frozen: true, DefaultRole: rr.role}
				r = &rc
			}
		}
		if r == nil {
			return DetailLiveState{}, DetailClaims{}, nil
		}
	} else {
		var ok bool
		sess, ok = findSessionProjection(p, p.ActiveSessionID)
		if !ok || sess.Run == nil {
			return DetailLiveState{}, DetailClaims{}, nil
		}
		r = sess.Run
	}
	if !localRunHasMember(sess, memberID) {
		return DetailLiveState{}, DetailClaims{}, nil
	}
	_, promptStored := e.M3RunPrompt(r.RunID)
	live := DetailLiveState{
		RunID: r.RunID, MemberID: memberID, StepID: r.RunID + ":" + memberID, StepMemberID: memberID,
		Status: r.Status, PromptStored: promptStored, HasPromptRef: promptStored,
		ProcessTreeReaped: r.ProcessTreeReaped, ClosedOutputs: r.OutputsClosed,
		ToolsStopped: r.ToolsStopped, EffectsStopped: r.EffectsStopped,
		CancelRequested: r.Status == "cancelling" || r.StopEvidence != "",
		Caps:            r.Caps,
		Meta:            DetailMetaView{Cwd: sess.Dir, WorkPackage: memberID},
	}
	// 本地 M1 适配层只有取消能力；step 重试/打回没有真实执行路径，claims 必须如实拒绝并说明原因，
	// 不因 Caps.Resume 或停止证据齐全就放出可点击的空操作。
	claims := DetailClaims{
		AllowViewPrompt: true,
		AllowCancel:     true,
		AllowRetry:      false,
		RetryReason:     localStepRetryUnsupportedReason,
		AllowRework:     false,
		ReworkReason:    localStepReworkUnsupportedReason,
		Caps:            r.Caps,
	}
	items := make([]DetailItemView, 0, len(r.Events))
	for _, ev := range r.Events {
		items = append(items, DetailItemView{
			Seq: uint64(ev.Seq), Kind: ev.Kind, Origin: "LocalEngine", Body: ev.Text, Truncated: ev.Truncated,
		})
	}
	return live, claims, items
}
