package ui

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"coagents/internal/agent"
	"coagents/internal/worktree"
)

// ErrFrozenSession 表示会话规则已冻结，选择器修改被界面拒绝提交。
var ErrFrozenSession = errors.New("会话规则已冻结，不能原地修改默认 role/模型/驱动；如需变更请新建工作会话")

// ErrNoSession 表示当前没有可操作的工作会话。
var ErrNoSession = errors.New("当前没有活动工作会话，请先打开一个 Git 工作区后再操作")

// checkWorkspaceGitWorktree 是 UI 打开工作区前的共享只读 Git 工作树校验入口；测试可替换（须恢复），
// 生产走 worktree.CheckGitWorktree，容忍瞬态噪声并区分确定性非 Git 与无法校验。
var checkWorkspaceGitWorktree = worktree.CheckGitWorktree

// Command 是 UI 发往唯一 Engine 的命令；UI 自身不执行状态迁移。
type Command struct {
	Kind       string
	SessionID  string
	InstanceID string
	Workspace  string
	Role       string
	Model      string
	DriverID   string
	WorkMerge  string // set-work-merge 草稿模式（空归一 manual）；submit-input/start 时为可选 auto|manual（空沿用草稿/Backend 默认 manual）
	MainMerge  string // main 合并模式（CLI -main 直传/草稿 set-main-merge；空归一 manual，仅 auto|manual；M3 草稿选择、冻结只读）
	Text       string
	Path       string
	Vendor     string
	Mode       string // "new" 或 "resume"，仅描述请求意图，是否支持由 Engine 决定
	Epoch      uint64
	Fields     map[string]string
}

// EventSummary 是 Engine 投影中一条事件的只读展示摘要。
type EventSummary struct {
	Seq       int
	Kind      string
	Text      string
	Tool      string
	Truncated bool
}

// VerdictItemView 是权威终验 verdict.json 中逐条 AC 判定（AC/Pass/Evidence）的只读展示副本；
// 由 Engine 严格 ValidateVerdict 成功后持久化，workbench 原样映射；缺失/不一致时 UI 不伪造。
type VerdictItemView struct {
	AC       string
	Pass     bool
	Evidence string
}

// RunProjection 是 Engine 返回的单次运行只读事实。
type RunProjection struct {
	RunID             string
	Status            string
	Model             string
	Driver            string
	DriverID          string
	Caps              agent.Caps
	ExitCode          int
	HasExitCode       bool
	Final             string
	Err               string
	Events            []EventSummary
	OutputsClosed     bool
	Stopped           bool
	ProcessTreeReaped bool
	ToolsStopped      bool
	EffectsStopped    bool
	StopEvidence      string
	// CanFinish/FinishReason 仅 engine 后端 workbench 按真实 run 事实填写（显式 finish-run 资格）；
	// LocalEngine 保持零值 false/""，因此不会显示“完成本次运行”假入口。
	CanFinish    bool
	FinishReason string
	// FinalVerdict*/MainMerge* 是 engine 后端 workbench 从 RunState 原样映射的只读终验与主分支合回事实。
	// LocalEngine/旧夹具保持零值；M3 终验页与阶段条只在真实存在这些字段时展示，不拿 review 卡冒充终验。
	FinalVerdictRequested bool
	FinalVerdictMember    string
	FinalVerdictACs       []string
	FinalVerdictStepID    string
	FinalVerdictOverall   string
	FinalVerdictReason    string
	FinalVerdictDigest    string
	FinalVerdictItems     []VerdictItemView
	MainMergeStatus       string
	MainMergeSHA          string
	MainMergeReason       string
}

// SessionProjection 是 Engine 返回的工作会话只读投影。
type SessionProjection struct {
	ID                string
	Dir               string
	Frozen            bool
	DefaultRole       string
	WorkMerge         string // 草稿空→manual 有效值；冻结会话为 Engine 真实 Merge 事实；LocalEngine 恒空
	MainMerge         string // 草稿空→manual 有效值；冻结为真实 main 合回模式（manual/auto）；LocalEngine 恒空
	Model             string
	DriverID          string
	DefaultInstanceID string // 冻结会话默认成员已解析的实例 ID；草稿为显式默认实例（可空）
	FrozenSummary     string
	BackendSessID     string
	Closed            bool
	Run               *RunProjection
}

// DriverInstance 是发现层或 Engine 投影中的一个驱动实例。
type DriverInstance struct {
	ID           string
	Vendor       string
	DriverID     string
	Label        string
	Path         string
	Version      string
	Status       agent.AgentStatus
	StatusReason string
	Bridge       string
	FixAction    string
	Missing      []string
	Models       []agent.ModelInfo
	Caps         agent.Caps
}

// DiscoveryProjection 是扫描/跳过/手动入口的只读状态。
type DiscoveryProjection struct {
	Scanning  bool
	Skipped   bool
	Epoch     uint64
	Status    string
	Error     string
	Instances []DriverInstance
}

// RoleMemberSummary 是角色模板中一个成员的只读摘要：LocalID 是角色内局部 id，MemberID 是
// <role>.<localID> 的全局成员 id；Model 是显式选中的模型 id（follow 时为空），ModelMode 为
// "follow" | "pick"。这些是投影事实，不承载编辑器草稿。
type RoleMemberSummary struct {
	LocalID   string
	MemberID  string
	AgentID   string
	Model     string
	ModelMode string
}

// RoleTemplateSummary 是角色模板在投影中的只读摘要。
// P7a 起携带成员、sandbox 与可编辑标记：MembersEditable 只由 engine 后端（workbench.Backend）填 true；
// Round46 起 Prompt 携带模板原文，CustomEditable 仅对 engine 后端的 user/workspace 自定义角色置 true，
// 内置角色仍走 MembersEditable 的成员编辑/恢复默认。LocalEngine/加载错误摘要保持零值 false（无假入口）。
// Round49 起 Approval/Schema/Owns 携带模板真值（LocalEngine 可保持零值），供自定义高级字段只读/编辑；
// Modified 等价于存在覆盖（Source!=builtin）。
type RoleTemplateSummary struct {
	ID              string
	Name            string
	Enabled         bool
	Source          string
	Error           string
	Members         []RoleMemberSummary
	Sandbox         string
	Prompt          string
	Approval        string
	Schema          string
	Owns            []string
	MembersEditable bool
	CustomEditable  bool
	Modified        bool
}

// Projection 是 UI 唯一读取的业务事实快照，全部由 Engine 提供。
type Projection struct {
	Workspaces          []string
	RecentWorkspaces    []string
	ActiveSessionID     string
	Sessions            []SessionProjection
	Discovery           DiscoveryProjection
	RoleTemplates       []RoleTemplateSummary
	RoleCatalogEditable bool // 仅真实 engine Backend 为 true：可调用 save-role-template 创建自定义角色；LocalEngine 恒 false
	// BackendKind 只标记只读后端类别："local"=LocalEngine、"engine"=workbench.Backend、""=未知/旧/测试 fake；
	// 仅用于 M3 的本地只读后端引导显示，不参与任何业务判断或命令路由。
	BackendKind string
	Notice      string
}

// M1Engine 是 UI 依赖的唯一业务入口；Task 11 的真实 Engine 与本地 M1 适配层均实现它。
type M1Engine interface {
	Submit(cmd Command) error
	Projection() Projection
}

// SessionDraft 是某个未冻结会话的选择器草稿，按会话隔离，不回写其它会话。
type SessionDraft struct {
	Role      string
	Model     string
	DriverID  string
	WorkMerge string
	MainMerge string
	Input     string
}

// RunView 是面向控件的运行页投影。
type RunView struct {
	Present          bool
	RunID            string
	Status           string
	StatusText       string
	Model            string
	Driver           string
	ExitCode         int
	HasExitCode      bool
	Final            string
	Err              string
	Events           []EventSummary
	ContinueLabel    string
	CanResume        bool
	CancelRequested  bool
	CancelStatusText string
	StopProven       bool
	AllowNewWriter   bool
	// CanFinish/FinishReason 来自 RunProjection：仅 engine 后端可结束时 CanFinish=true，
	// 否则 FinishReason 给出真实阻断原因；LocalEngine 两者零值。
	CanFinish    bool
	FinishReason string
}

// SessionView 是面向控件的工作会话投影。
type SessionView struct {
	ID                string
	Dir               string
	Frozen            bool
	Closed            bool
	DefaultRole       string
	WorkMerge         string // 仅 engine 后端非空：草稿 manual/auto，冻结真实值；LocalEngine 恒空
	MainMerge         string // 仅 engine 后端非空：草稿 manual/auto（默认 manual），冻结真实值；LocalEngine 恒空
	Model             string
	DriverID          string
	DefaultInstanceID string // 默认成员实例 ID：冻结会话为解析结果，草稿为本次显式选择（可空=跟随默认）
	FrozenSummary     string
	SelectorsLocked   bool
	RoleReadOnly      bool
	BackendSessID     string
	Run               RunView
}

// DriverView 是面向控件的驱动实例投影，显式给出可用性与修复入口。
type DriverView struct {
	DriverInstance
	Usable            bool
	CanInstallBridge  bool
	RepairAction      string
	ManualPathAllowed bool
}

// DiscoveryView 是扫描页/设置页投影。
type DiscoveryView struct {
	Scanning   bool
	Skipped    bool
	Epoch      uint64
	StatusText string
	CanSkip    bool
	CanRescan  bool
	Error      string
	Instances  []DriverView
}

// View 是 Controller 输出的完整只读界面投影（Engine 事实 + 本地草稿/折叠/导航）。
type View struct {
	Workspaces            []string
	RecentWorkspaces      []string
	ActiveSessionID       string
	Workspace             string
	Sessions              []SessionView
	ActiveSession         *SessionView
	Draft                 SessionDraft
	Discovery             DiscoveryView
	RoleTemplates         []RoleTemplateSummary
	RoleCatalogEditable   bool
	BackendKind           string // 从 Projection.BackendKind 复制的只读后端类别，仅用于引导显示
	RoleOptions           []string
	RoleRepairHint        string
	Notice                string
	RoleSelectorsReadOnly bool
	Folded                map[string]bool
}

// Controller 保存本地草稿、折叠与导航状态，所有业务变更都通过 M1Engine 提交。
// UI 绝不自行把会话标为冻结、运行中标为完成或取消标为已停止。
type Controller struct {
	mu             sync.Mutex
	eng            M1Engine
	drafts         map[string]SessionDraft
	cancelSent     map[string]string // sessionID -> 发出取消时的 RunID；新 run 自动失效
	folded         map[string]bool
	selectedID     string
	selectedSet    bool
	localNotice    string
	localNoticeSet bool
}

// NewController 创建绑定唯一 Engine 的界面控制器。
func NewController(eng M1Engine) *Controller {
	return &Controller{
		eng:        eng,
		drafts:     map[string]SessionDraft{},
		cancelSent: map[string]string{},
		folded:     map[string]bool{},
	}
}

func (c *Controller) recordError(err error) error {
	if err != nil {
		c.mu.Lock()
		c.localNotice = err.Error()
		c.localNoticeSet = true
		c.mu.Unlock()
	}
	return err
}

// Engine 返回注入的 Engine 实例。
func (c *Controller) Engine() M1Engine { return c.eng }

// SendCommand 将命令直接路由给注入的 Engine；冻结规则修改在本地直接拦截，
// 命令执行完毕后界面通过 View() 重新拉取 Engine 投影，不自行推进业务状态。
func (c *Controller) SendCommand(cmd Command) error {
	if isRuleMutationKind(cmd.Kind) {
		sid := cmd.SessionID
		if sid == "" {
			sid = c.currentSessionID()
		}
		if sess, ok := findSessionProjection(c.eng.Projection(), sid); ok && sess.Frozen {
			return c.recordError(ErrFrozenSession)
		}
	}
	err := c.eng.Submit(cmd)
	c.mu.Lock()
	if err != nil {
		c.localNotice = err.Error()
		c.localNoticeSet = true
	} else {
		c.localNotice = ""
		c.localNoticeSet = false
		if cmd.Kind == "submit-input" || cmd.Kind == "start" {
			sid := cmd.SessionID
			if sid == "" {
				sid = c.selectedID
			}
			d := c.drafts[sid]
			d.Input = ""
			c.drafts[sid] = d
			delete(c.cancelSent, sid)
		}
	}
	c.mu.Unlock()
	return err
}

func isRuleMutationKind(kind string) bool {
	switch kind {
	case "set-default-role", "set-model", "set-driver", "set-work-merge", "set-main-merge", "set-rules", "update-rules":
		return true
	}
	return false
}

func findSessionProjection(p Projection, id string) (SessionProjection, bool) {
	for _, s := range p.Sessions {
		if s.ID == id {
			return s, true
		}
	}
	return SessionProjection{}, false
}

func (c *Controller) currentSessionID() string {
	p := c.eng.Projection()
	c.mu.Lock()
	defer c.mu.Unlock()
	return resolveActiveID(p, c.selectedID, c.selectedSet)
}

func resolveActiveID(p Projection, selected string, selectedSet bool) string {
	if selectedSet {
		if _, ok := findSessionProjection(p, selected); ok {
			return selected
		}
	}
	if p.ActiveSessionID != "" {
		return p.ActiveSessionID
	}
	if len(p.Sessions) > 0 {
		return p.Sessions[len(p.Sessions)-1].ID
	}
	return ""
}

func (c *Controller) draftForLocked(id string, sess SessionProjection, hasSess bool) SessionDraft {
	if d, ok := c.drafts[id]; ok {
		return d
	}
	if hasSess {
		return SessionDraft{Role: sess.DefaultRole, Model: sess.Model, DriverID: sess.DriverID, WorkMerge: sess.WorkMerge, MainMerge: sess.MainMerge}
	}
	return SessionDraft{Role: "analyst"}
}

// View 返回当前只读界面投影；不修改 Engine 状态。
func (c *Controller) View() View {
	p := c.eng.Projection()
	c.mu.Lock()
	defer c.mu.Unlock()

	activeID := resolveActiveID(p, c.selectedID, c.selectedSet)
	v := View{
		Workspaces:          append([]string(nil), p.Workspaces...),
		RecentWorkspaces:    append([]string(nil), p.RecentWorkspaces...),
		ActiveSessionID:     activeID,
		RoleTemplates:       cloneRoleTemplateSummaries(p.RoleTemplates),
		RoleCatalogEditable: p.RoleCatalogEditable,
		BackendKind:         p.BackendKind,
		Folded:              map[string]bool{},
	}
	if v.Workspaces == nil {
		v.Workspaces = []string{}
	}
	for id, b := range c.folded {
		v.Folded[id] = b
	}
	for _, rt := range v.RoleTemplates {
		if rt.Enabled && rt.Error == "" {
			v.RoleOptions = append(v.RoleOptions, rt.ID)
		}
	}
	if len(v.RoleOptions) == 0 {
		v.RoleRepairHint = "无可用角色模板：请在角色模板设置中修复或恢复内置模板，Coagents 不会暗选默认角色"
	}

	v.Discovery = buildDiscoveryView(p.Discovery)
	for _, s := range p.Sessions {
		localCancel := false
		if s.Run != nil {
			localCancel = c.cancelSent[s.ID] == s.Run.RunID
		}
		sv := buildSessionView(s, p.Discovery.Instances, localCancel)
		v.Sessions = append(v.Sessions, sv)
		if s.ID == activeID {
			copySV := sv
			v.ActiveSession = &copySV
			v.Workspace = s.Dir
			if s.Frozen {
				v.Draft = SessionDraft{Role: s.DefaultRole, Model: s.Model, DriverID: s.DriverID, WorkMerge: s.WorkMerge, MainMerge: s.MainMerge, Input: c.draftForLocked(s.ID, s, true).Input}
			} else {
				v.Draft = c.draftForLocked(s.ID, s, true)
				if v.Draft.Role == "" {
					v.Draft.Role = s.DefaultRole
				}
			}
			v.RoleSelectorsReadOnly = s.Frozen
		}
	}
	if v.ActiveSession == nil {
		v.Draft = c.draftForLocked("", SessionProjection{}, false)
	}
	if c.localNoticeSet {
		v.Notice = c.localNotice
	} else {
		v.Notice = p.Notice
	}
	return v
}

func buildDiscoveryView(d DiscoveryProjection) DiscoveryView {
	status := d.Status
	if status == "" && d.Skipped {
		status = "已跳过扫描"
	}
	if status == "" {
		status = "尚未扫描（可点击重新扫描或手动添加路径）"
	}
	out := DiscoveryView{
		Scanning:   d.Scanning,
		Skipped:    d.Skipped,
		Epoch:      d.Epoch,
		StatusText: status,
		CanSkip:    d.Scanning,
		CanRescan:  true,
		Error:      d.Error,
	}
	for _, inst := range d.Instances {
		dv := DriverView{
			DriverInstance:    inst,
			Usable:            inst.Status == agent.AgentAvailable,
			CanInstallBridge:  inst.Status == agent.AgentPendingDriver,
			ManualPathAllowed: true,
		}
		if inst.FixAction != "" {
			dv.RepairAction = inst.FixAction
		} else if dv.CanInstallBridge {
			dv.RepairAction = "install-bridge"
		}
		out.Instances = append(out.Instances, dv)
	}
	return out
}

// cloneRoleTemplateSummaries 深拷贝角色摘要切片及其 Members/Owns，避免 View/投影调用方修改共享底层数组。
func cloneRoleTemplateSummaries(in []RoleTemplateSummary) []RoleTemplateSummary {
	if in == nil {
		return nil
	}
	out := make([]RoleTemplateSummary, len(in))
	for i, rt := range in {
		out[i] = rt
		out[i].Members = append([]RoleMemberSummary(nil), rt.Members...)
		out[i].Owns = append([]string(nil), rt.Owns...)
	}
	return out
}

func buildSessionView(s SessionProjection, drivers []DriverInstance, localCancel bool) SessionView {
	sv := SessionView{
		ID:                s.ID,
		Dir:               s.Dir,
		Frozen:            s.Frozen,
		Closed:            s.Closed,
		DefaultRole:       s.DefaultRole,
		WorkMerge:         s.WorkMerge,
		MainMerge:         s.MainMerge,
		Model:             s.Model,
		DriverID:          s.DriverID,
		DefaultInstanceID: s.DefaultInstanceID,
		FrozenSummary:     s.FrozenSummary,
		SelectorsLocked:   s.Frozen,
		RoleReadOnly:      s.Frozen,
		BackendSessID:     s.BackendSessID,
	}
	rv := RunView{ContinueLabel: "新运行（无可靠上下文续跑）"}
	if s.Run == nil {
		sv.Run = rv
		return sv
	}
	r := *s.Run
	rv.Present = true
	rv.RunID = r.RunID
	rv.Status = r.Status
	rv.Model = r.Model
	rv.Driver = r.Driver
	rv.ExitCode = r.ExitCode
	rv.HasExitCode = r.HasExitCode
	rv.Final = r.Final
	rv.Err = r.Err
	rv.Events = append([]EventSummary(nil), r.Events...)
	rv.CanResume = r.Caps.Resume
	if r.Caps.Resume {
		rv.ContinueLabel = "继续会话"
	}
	// 停止必须同时有进程树回收、工具停止与外部副作用停止的事实；
	// 输出关闭或退出码 0 都不是完整停止证明。
	rv.StopProven = r.ProcessTreeReaped && r.ToolsStopped && r.EffectsStopped
	rv.CanFinish = r.CanFinish
	rv.FinishReason = r.FinishReason
	rv.CancelRequested = localCancel || r.Status == "cancelling" || r.StopEvidence != ""
	if rv.StopProven {
		rv.CancelRequested = true
	}
	if rv.CancelRequested {
		if rv.StopProven {
			rv.StatusText = "已停止（进程、工具与副作用证据齐全）"
			rv.CancelStatusText = rv.StatusText
		} else {
			rv.StatusText = "取消已请求 · 停止未证实"
			rv.CancelStatusText = "取消已请求 · 停止未证实（输出关闭/退出码不代表外部工具已停）"
		}
	} else {
		rv.StatusText = statusLabel(r.Status)
	}
	rv.AllowNewWriter = rv.StopProven || (!rv.CancelRequested && r.Status != "running" && r.Status != "cancelling")
	if rv.CancelRequested && !rv.StopProven {
		rv.AllowNewWriter = false
	}
	sv.Run = rv
	return sv
}

func statusLabel(status string) string {
	switch status {
	case "running":
		return "运行中"
	case "completed", "succeeded":
		return "本轮已完成"
	case "failed":
		return "运行失败"
	case "interrupted":
		return "上次运行中断（停止未证实，不会自动重跑）"
	case "idle", "":
		return "空闲"
	default:
		return status
	}
}

// OpenWorkspace 校验 Git 目录后向 Engine 发送打开工作区命令；
// 非 Git 目录仅提示手动执行 git init，绝不代为执行或创建会话。
func (c *Controller) OpenWorkspace(path string) error {
	path = strings.TrimSpace(path)
	c.mu.Lock()
	defer c.mu.Unlock()
	if path == "" {
		c.localNotice = "请输入工作区目录路径"
		c.localNoticeSet = true
		return nil
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		c.localNotice = fmt.Sprintf("目录不存在或不可访问：%s（未做任何修改）", path)
		c.localNoticeSet = true
		return nil
	}
	if err = checkWorkspaceGitWorktree(path); err != nil {
		if errors.Is(err, worktree.ErrNotGitWorktree) {
			c.localNotice = fmt.Sprintf("非 Git 工作区：%s。请先在该目录手动运行 git init 后再打开（Coagents 不会代为执行 git init）。", path)
		} else {
			c.localNotice = fmt.Sprintf("无法校验 Git 工作区：%s（%v）。未打开工作区；请重试或检查 Git 是否可用。", path, err)
		}
		c.localNoticeSet = true
		return nil
	}
	c.localNotice = ""
	c.localNoticeSet = false
	c.mu.Unlock()
	err = c.SendCommand(Command{Kind: "open-workspace", Workspace: path})
	c.mu.Lock()
	if err == nil {
		c.selectedSet = false
		c.selectedID = ""
	}
	return err
}

// OpenRecentWorkspace 重新打开最近工作区。
func (c *Controller) OpenRecentWorkspace(path string) error { return c.OpenWorkspace(path) }

// SelectSession 切换当前查看的会话（纯本地导航，不发送业务命令）。
func (c *Controller) SelectSession(id string) {
	c.mu.Lock()
	c.selectedID = id
	c.selectedSet = true
	c.mu.Unlock()
}

// clearLocalNotice 清除 M1 层的本地错误提示（不改 Engine Projection.Notice，也不动草稿）。
// 供 M3 在成功切换会话后清掉旧会话遗留的本地提示，使 View 回落到 Engine 的最新投影提示。
func (c *Controller) clearLocalNotice() {
	c.mu.Lock()
	c.localNotice = ""
	c.localNoticeSet = false
	c.mu.Unlock()
}

// NewSessionInWorkspace 在显式工作区目录下新建独立工作会话（未启动草稿），不改变其它会话与
// 进程/规则；目录的合法性与可用角色由 M1Engine/后端校验。成功后清除本地会话选择，使新会话成为活动会话。
func (c *Controller) NewSessionInWorkspace(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return c.recordError(ErrNoSession)
	}
	err := c.SendCommand(Command{Kind: "new-session", Workspace: dir})
	if err == nil {
		c.mu.Lock()
		c.selectedSet = false
		c.selectedID = ""
		c.mu.Unlock()
	}
	return err
}

// NewSession 在当前工作目录新建独立工作会话；旧会话与其进程/规则保持不变。
func (c *Controller) NewSession() error {
	p := c.eng.Projection()
	dir := ""
	c.mu.Lock()
	sid := resolveActiveID(p, c.selectedID, c.selectedSet)
	if s, ok := findSessionProjection(p, sid); ok {
		dir = s.Dir
	}
	c.mu.Unlock()
	if dir == "" && len(p.Workspaces) > 0 {
		dir = p.Workspaces[0]
	}
	return c.NewSessionInWorkspace(dir)
}

// CloseDraft 取消未启动草稿；只向 Engine 发命令，绝不冻结或解锁已冻结规则。
func (c *Controller) CloseDraft() error {
	sid := c.currentSessionID()
	if s, ok := findSessionProjection(c.eng.Projection(), sid); ok && s.Frozen {
		c.mu.Lock()
		c.localNotice = ErrFrozenSession.Error()
		c.localNoticeSet = true
		c.mu.Unlock()
		return ErrFrozenSession
	}
	if err := c.SendCommand(Command{Kind: "close-draft", SessionID: sid}); err != nil {
		return err
	}
	c.mu.Lock()
	delete(c.drafts, sid)
	delete(c.cancelSent, sid)
	c.mu.Unlock()
	return nil
}

func (c *Controller) mutableDraft() (SessionDraft, string, SessionProjection, error) {
	p := c.eng.Projection()
	c.mu.Lock()
	defer c.mu.Unlock()
	sid := resolveActiveID(p, c.selectedID, c.selectedSet)
	s, ok := findSessionProjection(p, sid)
	if ok && s.Frozen {
		return SessionDraft{}, sid, s, ErrFrozenSession
	}
	return c.draftForLocked(sid, s, ok), sid, s, nil
}

func (c *Controller) saveDraftField(id string, fn func(*SessionDraft)) {
	p := c.eng.Projection()
	c.mu.Lock()
	s, ok := findSessionProjection(p, id)
	d := c.draftForLocked(id, s, ok)
	fn(&d)
	c.drafts[id] = d
	c.mu.Unlock()
}

// SetDraftRole 修改未冻结会话的默认 role；已冻结或 Engine 拒绝时不改本地草稿。
func (c *Controller) SetDraftRole(role string) error {
	_, sid, _, err := c.mutableDraft()
	if err != nil {
		return c.recordError(err)
	}
	if sid != "" {
		if err := c.SendCommand(Command{Kind: "set-default-role", SessionID: sid, Role: role}); err != nil {
			return err
		}
	}
	c.saveDraftField(sid, func(d *SessionDraft) { d.Role = role })
	return nil
}

// SetDraftWorkMerge 修改未冻结会话的合并模式：入口先按 Backend normalizeWorkMerge 同口径归一/校验
// （空串→manual，仅精确 manual|auto；其它值本地 recordError 拒绝，零命令且不改本地草稿，有无活动
// 会话一致）。合法归一值在存在活动会话 ID 时发 set-work-merge，成功后才写本地草稿；sid 为空时直接
// 写归一值。已冻结或 Engine 拒绝时不改本地草稿。
func (c *Controller) SetDraftWorkMerge(mode string) error {
	switch mode {
	case "":
		mode = "manual"
	case "manual", "auto":
	default:
		return c.recordError(fmt.Errorf("非法 work 合并模式 %q（只允许 auto 或 manual）", mode))
	}
	_, sid, _, err := c.mutableDraft()
	if err != nil {
		return c.recordError(err)
	}
	if sid != "" {
		if err := c.SendCommand(Command{Kind: "set-work-merge", SessionID: sid, WorkMerge: mode}); err != nil {
			return err
		}
	}
	c.saveDraftField(sid, func(d *SessionDraft) { d.WorkMerge = mode })
	return nil
}

// SetDraftMainMerge 修改未冻结会话的主分支合回模式：入口先按 Backend normalizeMainMerge 同口径归一/校验
// （空串→manual，仅精确 manual|auto；其它值本地 recordError 拒绝，零命令且不改本地草稿）。
// 合法归一值在存在活动会话 ID 时发 set-main-merge，成功后才写本地草稿；已冻结或 Engine 拒绝时不改本地草稿。
func (c *Controller) SetDraftMainMerge(mode string) error {
	switch mode {
	case "":
		mode = "manual"
	case "manual", "auto":
	default:
		return c.recordError(fmt.Errorf("非法 main 合并模式 %q（只允许 auto 或 manual）", mode))
	}
	_, sid, _, err := c.mutableDraft()
	if err != nil {
		return c.recordError(err)
	}
	if sid != "" {
		if err := c.SendCommand(Command{Kind: "set-main-merge", SessionID: sid, MainMerge: mode}); err != nil {
			return err
		}
	}
	c.saveDraftField(sid, func(d *SessionDraft) { d.MainMerge = mode })
	return nil
}

// SetDraftModel 修改未冻结会话的模型；已冻结或 Engine 拒绝时不改本地草稿。
func (c *Controller) SetDraftModel(model string) error {
	_, sid, _, err := c.mutableDraft()
	if err != nil {
		return c.recordError(err)
	}
	if sid != "" {
		if err := c.SendCommand(Command{Kind: "set-model", SessionID: sid, Model: model}); err != nil {
			return err
		}
	}
	c.saveDraftField(sid, func(d *SessionDraft) { d.Model = model })
	return nil
}

// SetDraftDriver 修改未冻结会话的驱动实例；已冻结或 Engine 拒绝时不改本地草稿。
func (c *Controller) SetDraftDriver(driverID string) error {
	_, sid, _, err := c.mutableDraft()
	if err != nil {
		return c.recordError(err)
	}
	if sid != "" {
		if err := c.SendCommand(Command{Kind: "set-driver", SessionID: sid, DriverID: driverID}); err != nil {
			return err
		}
	}
	c.saveDraftField(sid, func(d *SessionDraft) { d.DriverID = driverID })
	return nil
}

// SetDraftInput 更新本地消息输入草稿（纯本地文本，不发命令）。
func (c *Controller) SetDraftInput(text string) {
	p := c.eng.Projection()
	c.mu.Lock()
	sid := resolveActiveID(p, c.selectedID, c.selectedSet)
	s, ok := findSessionProjection(p, sid)
	d := c.draftForLocked(sid, s, ok)
	d.Input = text
	c.drafts[sid] = d
	c.mu.Unlock()
}

// SubmitInput 提交首条或后续输入；冻结只能由 Engine 在收到该命令后写入投影。
func (c *Controller) SubmitInput(text string) error {
	p := c.eng.Projection()
	c.mu.Lock()
	sid := resolveActiveID(p, c.selectedID, c.selectedSet)
	s, ok := findSessionProjection(p, sid)
	d := c.draftForLocked(sid, s, ok)
	c.mu.Unlock()
	if strings.TrimSpace(text) == "" {
		text = d.Input
	}
	if strings.TrimSpace(text) == "" {
		return c.recordError(errors.New("输入内容为空，未提交"))
	}
	role, model, driverID := d.Role, d.Model, d.DriverID
	workMerge := d.WorkMerge
	mainMerge := d.MainMerge
	if ok && s.Frozen {
		role, model, driverID = s.DefaultRole, s.Model, s.DriverID
		workMerge = ""
		mainMerge = ""
	}
	mode := ""
	if ok && s.Run != nil && !s.Run.Caps.Resume {
		mode = "new"
	}
	return c.SendCommand(Command{
		Kind: "submit-input", SessionID: sid, Workspace: s.Dir,
		Role: role, Model: model, DriverID: driverID, WorkMerge: workMerge, MainMerge: mainMerge, Text: text, Mode: mode,
	})
}

// ContinueRun 按入口能力发起续跑（Caps.Resume=false 时明确为新运行，不伪装 resume）。
func (c *Controller) ContinueRun(text string) error {
	p := c.eng.Projection()
	c.mu.Lock()
	sid := resolveActiveID(p, c.selectedID, c.selectedSet)
	s, ok := findSessionProjection(p, sid)
	d := c.draftForLocked(sid, s, ok)
	c.mu.Unlock()
	if strings.TrimSpace(text) == "" {
		text = d.Input
	}
	if strings.TrimSpace(text) == "" {
		return c.recordError(errors.New("输入内容为空，未提交"))
	}
	caps := agent.Caps{}
	if ok && s.Run != nil {
		caps = s.Run.Caps
	}
	mode := "new"
	if caps.Resume {
		mode = "resume"
	}
	return c.SendCommand(Command{
		Kind: "submit-input", SessionID: sid, Workspace: s.Dir,
		Role: s.DefaultRole, Model: s.Model, DriverID: s.DriverID, Text: text, Mode: mode,
	})
}

// Cancel 请求取消当前会话正在运行的 run；非 running（已完成/失败/已取消/已在取消中）一律拒绝且不发命令。
// Fields["runId"] 把点击瞬间看到的 run 带给引擎，由引擎在锁内原子校验，避免 run 切换后误取消新 run。
// 停止是否证实完全看 Engine 投影中的停止事实。
func (c *Controller) Cancel() error {
	p := c.eng.Projection()
	sid := c.currentSessionID()
	if sid == "" {
		return c.recordError(ErrNoSession)
	}
	sess, ok := findSessionProjection(p, sid)
	if !ok || sess.Run == nil {
		return c.recordError(errors.New("当前会话没有正在运行的任务，未发送取消"))
	}
	if sess.Run.Status != "running" {
		return c.recordError(fmt.Errorf("当前运行状态为 %s（非正在运行），未发送取消", sess.Run.Status))
	}
	runID := sess.Run.RunID
	if err := c.SendCommand(Command{Kind: "cancel", SessionID: sid, Fields: map[string]string{"runId": runID}}); err != nil {
		return err
	}
	c.mu.Lock()
	if runID != "" {
		c.cancelSent[sid] = runID
	}
	c.mu.Unlock()
	return nil
}

// SkipScan 请求跳过当前扫描批次。
func (c *Controller) SkipScan() error {
	p := c.eng.Projection()
	return c.SendCommand(Command{Kind: "skip-scan", Epoch: p.Discovery.Epoch})
}

// Rescan 发起显式整批重新扫描。
func (c *Controller) Rescan() error { return c.SendCommand(Command{Kind: "rescan"}) }

// AddManualPath 手动登记 CLI 路径并触发对该路径的真实探测。
func (c *Controller) AddManualPath(vendor, path string) error {
	if strings.TrimSpace(vendor) == "" || strings.TrimSpace(path) == "" {
		return c.recordError(errors.New("手动添加路径需要 vendor 与可执行文件路径"))
	}
	return c.SendCommand(Command{Kind: "add-manual", Vendor: vendor, Path: path})
}

// InstallBridge 请求安装/修复指定实例的桥接（实际受管安装由 Engine 决定）。
func (c *Controller) InstallBridge(instanceID string) error {
	return c.SendCommand(Command{Kind: "install-bridge", InstanceID: instanceID})
}

// ToggleFold 切换本地消息折叠状态（纯 UI 状态，不写入 Engine）。
func (c *Controller) ToggleFold(messageID string) {
	c.mu.Lock()
	c.folded[messageID] = !c.folded[messageID]
	c.mu.Unlock()
}
