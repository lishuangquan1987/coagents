package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"coagents/internal/agent"
	"coagents/internal/roles"
	"coagents/internal/store"
)

// ErrSessionDraftCancelled 表示未启动草稿已取消，不能事后冻结。
var ErrSessionDraftCancelled = errors.New("session draft already cancelled before first input")

// Instance 复用 roles.Instance 表示已登记的入口实例能力配置。
type Instance = roles.Instance

// EntryEnvironment 描述一次运行预约的实际入口环境（驱动、版本、cwd、模型与权限）。
type EntryEnvironment struct {
	Driver         string
	Entry          string
	EntryVersion   string
	MinVersion     string
	Caps           agent.Caps
	Model          string
	Sandbox        agent.SandboxPolicy
	Approval       agent.ApprovalPolicy
	Cwd            string
	Compatible     bool
	EntrySupported bool
}

// SessionChoice 是工作会话草稿与首次启动的选择配置；启动前可改，启动后只读。
type SessionChoice struct {
	SessionID    string
	RunID        string
	Dir          string
	Cwd          string
	Repo         string
	DefaultRole  string
	GroupName    string
	Merge        string
	MaxRounds    int
	UserInput    string
	FrozenRules  agent.FrozenRules
	Bindings     []agent.SessionBinding
	Instances    map[string]Instance
	Env          EntryEnvironment
	SessionFiles []store.FileSnapshot
	SourceRefs   []string
	WriteDomain  agent.DomainSet
	ReviewPassed bool
}

// SessionDraft 是未启动工作会话草稿的持久化记录；草稿不属于 runs 也不冻结规则。
type SessionDraft struct {
	SessionID string        `json:"sessionId"`
	Choice    SessionChoice `json:"choice"`
	Frozen    bool          `json:"frozen"`
	Cancelled bool          `json:"cancelled"`
}

// SessionReview 描述某会话独立的审阅 gate 与轮次配额状态。
type SessionReview struct {
	SessionID    string `json:"sessionId"`
	ReviewPassed bool   `json:"reviewPassed"`
	MaxRounds    int    `json:"maxRounds"`
	RoundsUsed   int    `json:"roundsUsed"`
}

// WriteAdmission 描述一次会话写域准入请求。
type WriteAdmission struct {
	SessionID string
	RunID     string
	Member    agent.MemberID
	Worktree  string
	Cwd       string
	Write     agent.DomainSet
	Tool      string
}

// persistedSessionRecord 把冻结 SessionState 与本会话独立审阅配额放在一起原子落盘。
type persistedSessionRecord struct {
	State            SessionState      `json:"state"`
	Review           SessionReview     `json:"review"`
	ActionIDToRun    map[string]string `json:"actionIdToRun,omitempty"`
	ActionIDDigest   map[string]string `json:"actionIdDigest,omitempty"`
}

// SessionService 管理三层工作会话（未启动草稿、冻结会话、多 run 续聊）与正式 store 快照。
type SessionService struct {
	mu   sync.Mutex
	root string
}

// NewSessionService 打开指定数据根目录的会话服务；跨重启可重新调用以读盘恢复。
func NewSessionService(root string) (*SessionService, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("SessionService 数据根目录不能为空")
	}
	st, err := store.Open(root)
	if err != nil {
		return nil, fmt.Errorf("open store root for session service: %w", err)
	}
	defer st.Close()
	return &SessionService{root: root}, nil
}

// Close 关闭会话服务（每次操作均即时落盘关闭 store，无悬挂句柄）。
func (s *SessionService) Close() error { return nil }

func (s *SessionService) draftPath(sid string) string {
	return filepath.Join(s.root, "work-session-drafts", sid+".json")
}

func (s *SessionService) sessionPath(sid string) string {
	return filepath.Join(s.root, "work-sessions", sid+".json")
}

// ValidateEntryBinding 校验默认角色启用、成员真实引用、启用角色数、sandbox/model 能力与实例兼容。
func ValidateEntryBinding(frozenRoles []agent.FrozenRole, bindings []agent.SessionBinding, defaultRole string, instances map[string]Instance) error {
	return roles.ValidateEntryBinding(frozenRoles, bindings, defaultRole, instances)
}

func validateRoleBindingStructure(frozenRoles []agent.FrozenRole, bindings []agent.SessionBinding, defaultRole string) error {
	if len(frozenRoles) == 0 {
		return errors.New("冻结角色列表为空")
	}
	enabledCount := 0
	roleIDs := map[string]bool{}
	memberRole := map[agent.MemberID]bool{}
	enabledDefault := false
	for _, r := range frozenRoles {
		roleIDs[r.RoleID] = true
		if !r.Disabled {
			enabledCount++
			memberRole[r.Member] = true
			if r.RoleID == defaultRole {
				enabledDefault = true
			}
		}
	}
	if enabledCount == 0 {
		return errors.New("至少需要启用一个角色")
	}
	if defaultRole == "" || !roleIDs[defaultRole] || !enabledDefault {
		return fmt.Errorf("默认角色 %q 不存在或已停用", defaultRole)
	}
	bound := map[agent.MemberID]bool{}
	for _, b := range bindings {
		if !memberRole[b.Member] {
			return fmt.Errorf("绑定成员 %s 未引用启用角色成员（漏配角色或角色已停用）", b.Member)
		}
		if bound[b.Member] {
			return fmt.Errorf("成员 %s 重复绑定", b.Member)
		}
		bound[b.Member] = true
		if b.ModelChoice.Mode == "pick" && b.ModelChoice.Selected == "" {
			return errors.New("成员 " + string(b.Member) + " ModelChoice.Mode=pick 但模型 ID 为空")
		}
	}
	for _, r := range frozenRoles {
		if !r.Disabled && !bound[r.Member] {
			return fmt.Errorf("启用成员 %s 缺少会话绑定（漏绑定）", r.Member)
		}
	}
	return nil
}

func sandboxRank(s agent.SandboxPolicy) int {
	switch s {
	case "read-only":
		return 1
	case "workspace-write":
		return 2
	case "full":
		return 3
	default:
		return -1
	}
}

// ValidateSessionEntryBinding 在 ValidateEntryBinding 基础上核对预约环境模型、驱动、权限、cwd 与入口版本。
// 沙箱权限只允许收窄（rank 更小或相等），绝不放宽；pick 模型必须入口支持覆盖且与角色/绑定指定值一致。
func ValidateSessionEntryBinding(frozenRoles []agent.FrozenRole, bindings []agent.SessionBinding, defaultRole string, instances map[string]Instance, env EntryEnvironment) error {
	if err := validateRoleBindingStructure(frozenRoles, bindings, defaultRole); err != nil {
		return fmt.Errorf("entry binding structure: %w", err)
	}
	if len(instances) > 0 {
		rolesByMember := make(map[agent.MemberID]agent.FrozenRole, len(frozenRoles))
		for _, r := range frozenRoles {
			rolesByMember[r.Member] = r
		}
		effBindings := append([]agent.SessionBinding(nil), bindings...)
		for i := range effBindings {
			r := rolesByMember[effBindings[i].Member]
			if effBindings[i].AgentID == "" && r.AgentID != "" {
				effBindings[i].AgentID = r.AgentID
			}
			if effBindings[i].ModelChoice.InstanceID == "" {
				effBindings[i].ModelChoice.InstanceID = firstNonEmpty(effBindings[i].AgentID, r.AgentID, r.Model.InstanceID)
			}
		}
		if err := roles.ValidateEntryBinding(frozenRoles, effBindings, defaultRole, instances); err != nil {
			return fmt.Errorf("entry binding policy check: %w", err)
		}
	}
	roleByMember := make(map[agent.MemberID]agent.FrozenRole, len(frozenRoles))
	for _, r := range frozenRoles {
		roleByMember[r.Member] = r
	}
	// EntryEnvironment 的 Compatible/EntrySupported 为显式标志时才校验（仅在至少一个为 true 时视为已声明兼容性观测，
	// 避免未设置该观测的零值结构被误拒）。
	if (env.Compatible || env.EntrySupported) && (!env.Compatible || !env.EntrySupported) {
		return errors.New("预约运行环境声明了兼容性观测但入口不兼容/不受支持，拒绝启动该 run")
	}
	for _, b := range bindings {
		r := roleByMember[b.Member]
		if env.Driver != "" {
			expectedDriver := firstNonEmpty(b.Driver, "")
			if expectedDriver != "" && env.Driver != expectedDriver {
				return fmt.Errorf("成员 %s 预约驱动 %q 与绑定驱动 %q 不一致，拒绝悄悄更换入口", b.Member, env.Driver, expectedDriver)
			}
		}
		if env.Model != "" {
			picked := b.ModelChoice.Selected
			if b.ModelChoice.Mode != "pick" && r.Model.Mode == "pick" {
				picked = r.Model.Selected
			}
			if picked != "" && picked != env.Model {
				return fmt.Errorf("成员 %s 显式绑定模型 %q 与预约运行模型 %q 不符，拒绝偷换默认模型", b.Member, picked, env.Model)
			}
		}
		// 仅当预约环境显式给出 Caps（任一能力字段为 true）时按该 Caps 校验沙箱与模型覆盖能力。
		if env.Caps != (agent.Caps{}) {
			if (r.Sandbox != "" && r.Sandbox != "unrestricted") && !env.Caps.Sandbox {
				return fmt.Errorf("角色要求沙箱 %q，但预约环境 Caps.Sandbox=false", r.Sandbox)
			}
			pickRequested := (b.ModelChoice.Mode == "pick" && b.ModelChoice.Selected != "") || (r.Model.Mode == "pick" && r.Model.Selected != "")
			if pickRequested && !env.Caps.ModelOverride {
				return fmt.Errorf("成员 %s 需要显式模型覆盖，但预约环境 Caps.ModelOverride=false", b.Member)
			}
		}
		if r.Sandbox != "" && sandboxRank(r.Sandbox) == -1 && r.Sandbox != "unrestricted" {
			return fmt.Errorf("角色包含未知沙箱策略 %q", r.Sandbox)
		}
		if env.Sandbox != "" {
			er := sandboxRank(env.Sandbox)
			if er == -1 {
				return fmt.Errorf("预约环境包含未知沙箱策略 %q", env.Sandbox)
			}
			if rr := sandboxRank(r.Sandbox); rr != -1 && er > rr {
				return fmt.Errorf("成员 %s 预约环境沙箱 %q 宽于角色冻结沙箱 %q，拒绝放宽权限", b.Member, env.Sandbox, r.Sandbox)
			}
		}
		if env.Approval != "" && r.Approval != "" && env.Approval != r.Approval {
			return fmt.Errorf("成员 %s 预约审批策略 %q 与角色冻结审批 %q 不一致", b.Member, env.Approval, r.Approval)
		}
		if env.Cwd != "" && b.Cwd != "" && !sameDirPath(env.Cwd, b.Cwd) {
			return fmt.Errorf("成员 %s 绑定 cwd %q 与预约 cwd %q 不符", b.Member, b.Cwd, env.Cwd)
		}
	}
	if env.EntryVersion != "" && env.MinVersion != "" && compareVersion(env.EntryVersion, env.MinVersion) < 0 {
		return fmt.Errorf("入口版本 %s 低于当前 cwd 要求的最小版本 %s，拒绝启动该 run", env.EntryVersion, env.MinVersion)
	}
	return nil
}

func compareVersion(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	n := max(len(pa), len(pb))
	for i := 0; i < n; i++ {
		va, vb := 0, 0
		if i < len(pa) {
			fields := strings.FieldsFunc(pa[i], func(r rune) bool { return r < '0' || r > '9' })
			if len(fields) > 0 {
				va, _ = strconv.Atoi(fields[0])
			}
		}
		if i < len(pb) {
			fields := strings.FieldsFunc(pb[i], func(r rune) bool { return r < '0' || r > '9' })
			if len(fields) > 0 {
				vb, _ = strconv.Atoi(fields[0])
			}
		}
		if va != vb {
			if va < vb {
				return -1
			}
			return 1
		}
	}
	return 0
}

func (s *SessionService) CreateDraft(choice SessionChoice) (SessionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if choice.SessionID == "" {
		return SessionState{}, errors.New("SessionID must not be empty for draft")
	}
	if _, err := s.loadRecordLocked(choice.SessionID); err == nil {
		return SessionState{}, fmt.Errorf("会话 %s 已冻结启动，不能退回草稿", choice.SessionID)
	}
	if prev, err := s.loadDraftLocked(choice.SessionID); err == nil && prev.Cancelled {
		return SessionState{}, ErrSessionDraftCancelled
	}
	d := SessionDraft{SessionID: choice.SessionID, Choice: cloneChoice(choice), Frozen: false, Cancelled: false}
	if err := writeJSONAtomic(s.draftPath(choice.SessionID), d); err != nil {
		return SessionState{}, fmt.Errorf("persist unstarted session draft: %w", err)
	}
	return draftSessionState(d), nil
}

func (s *SessionService) UpdateDraft(choice SessionChoice) (SessionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.loadDraftLocked(choice.SessionID)
	if err != nil {
		return SessionState{}, err
	}
	if d.Cancelled {
		return SessionState{}, ErrSessionDraftCancelled
	}
	if d.Frozen {
		return SessionState{}, ErrFrozenLocked
	}
	d.Choice = cloneChoice(choice)
	if err := writeJSONAtomic(s.draftPath(choice.SessionID), d); err != nil {
		return SessionState{}, fmt.Errorf("update session draft: %w", err)
	}
	return draftSessionState(d), nil
}

func (s *SessionService) CancelDraft(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.loadDraftLocked(sessionID)
	if err != nil {
		return err
	}
	if d.Frozen {
		return fmt.Errorf("会话 %s 已冻结，取消未启动草稿不能解冻: %w", sessionID, ErrFrozenLocked)
	}
	d.Cancelled = true
	d.Frozen = false
	if err := writeJSONAtomic(s.draftPath(sessionID), d); err != nil {
		return fmt.Errorf("persist cancelled draft: %w", err)
	}
	return nil
}

func (s *SessionService) LoadDraft(sessionID string) (SessionDraft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.loadDraftLocked(sessionID)
	return d, err
}

func (s *SessionService) loadDraftLocked(sessionID string) (SessionDraft, error) {
	var d SessionDraft
	b, err := os.ReadFile(s.draftPath(sessionID))
	if err != nil {
		return SessionDraft{}, fmt.Errorf("read session draft %s: %w", sessionID, err)
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return SessionDraft{}, fmt.Errorf("decode session draft %s: %w", sessionID, err)
	}
	return d, nil
}

func (s *SessionService) loadRecordLocked(sid string) (persistedSessionRecord, error) {
	var rec persistedSessionRecord
	b, err := os.ReadFile(s.sessionPath(sid))
	if err != nil {
		return rec, fmt.Errorf("read frozen session record %s: %w", sid, err)
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		return rec, fmt.Errorf("decode frozen session record %s: %w", sid, err)
	}
	return rec, nil
}

func (s *SessionService) saveRecordLocked(rec persistedSessionRecord) error {
	if err := writeJSONAtomic(s.sessionPath(rec.State.ID), rec); err != nil {
		return fmt.Errorf("persist frozen session %s: %w", rec.State.ID, err)
	}
	return nil
}

func draftSessionState(d SessionDraft) SessionState {
	bindings := make(map[string]MemberBinding, len(d.Choice.Bindings))
	for _, b := range d.Choice.Bindings {
		bindings[string(b.Member)] = MemberBinding{
			MemberID: b.Member, AgentID: b.AgentID, Driver: b.Driver, Model: b.ModelChoice,
			Cwd: firstNonEmpty(b.Cwd, d.Choice.Dir, d.Choice.Cwd), BackendSessionID: string(b.SessionID),
		}
	}
	return SessionState{
		ID: d.SessionID, Dir: firstNonEmpty(d.Choice.Dir, d.Choice.Cwd), Repo: d.Choice.Repo,
		DefaultRole: d.Choice.DefaultRole, GroupName: d.Choice.GroupName,
		Frozen: false, Closed: d.Cancelled,
		Merge: d.Choice.Merge, MaxRounds: d.Choice.MaxRounds, Bindings: bindings,
	}
}

func cloneChoice(c SessionChoice) SessionChoice {
	c.Bindings = append([]agent.SessionBinding(nil), c.Bindings...)
	c.FrozenRules.Roles = append([]agent.FrozenRole(nil), c.FrozenRules.Roles...)
	c.SessionFiles = append([]store.FileSnapshot(nil), c.SessionFiles...)
	return c
}

func (s *SessionService) StartSession(ctx context.Context, choice SessionChoice) (SessionState, RunState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startSessionLocked(ctx, choice, false)
}

func (s *SessionService) NewSession(ctx context.Context, choice SessionChoice) (SessionState, RunState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startSessionLocked(ctx, choice, true)
}

func (s *SessionService) startSessionLocked(ctx context.Context, choice SessionChoice, requireNew bool) (SessionState, RunState, error) {
	if err := ctx.Err(); err != nil {
		return SessionState{}, RunState{}, err
	}
	if choice.DefaultRole == "" {
		choice.DefaultRole = firstEnabledRoleID(choice.FrozenRules.Roles)
	}
	if err := ValidateSessionEntryBinding(choice.FrozenRules.Roles, choice.Bindings, choice.DefaultRole, choice.Instances, choice.Env); err != nil {
		return SessionState{}, RunState{}, err
	}
	sid := choice.SessionID
	if sid == "" {
		sid = fmt.Sprintf("sess-%d", time.Now().UTC().UnixNano())
	}

	st, err := store.Open(s.root)
	if err != nil {
		return SessionState{}, RunState{}, fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	if rec, err := s.loadRecordLocked(sid); err == nil {
		if requireNew {
			return SessionState{}, RunState{}, fmt.Errorf("会话 %s 已存在，不能覆盖已有冻结会话", sid)
		}
		// 同一会话重复 Start 只读返回既有冻结状态与当前 run，绝不重冻改规则。
		run, rerr := s.loadRunRecord(st, rec.State.CurrentRunID)
		return rec.State, run, rerr
	}

	// 草稿已取消则拒绝事后冻结；未启动草稿在首次有效输入时转入冻结事务。
	var priorRunIDs []string
	if d, err := s.loadDraftLocked(sid); err == nil {
		if d.Cancelled {
			return SessionState{}, RunState{}, ErrSessionDraftCancelled
		}
		priorRunIDs = nil
	}

	rawRules, err := json.Marshal(choice.FrozenRules)
	if err != nil {
		return SessionState{}, RunState{}, fmt.Errorf("marshal frozen rules: %w", err)
	}
	cwd := firstNonEmpty(choice.Dir, choice.Cwd)
	merge := firstNonEmpty(choice.Merge, choice.FrozenRules.Merge, "auto")
	maxRounds := choice.MaxRounds
	if maxRounds <= 0 {
		maxRounds = 3
	}
	groupName := firstNonEmpty(choice.GroupName, "group-"+sid)

	members := make([]store.MemberSpec, 0, len(choice.FrozenRules.Roles))
	for _, r := range choice.FrozenRules.Roles {
		members = append(members, store.MemberSpec{
			ID: string(r.Member), RoleID: r.RoleID, AgentID: r.AgentID,
			Driver: bindingDriver(choice.Bindings, r.Member), Model: r.Model, PromptDigest: r.PromptDigest,
		})
	}

	// 归一化绑定：只写真实获得的字段；未取到后端 SessionID 保持为空，绝不伪造。
	normBindings := append([]agent.SessionBinding(nil), choice.Bindings...)
	if len(normBindings) == 0 {
		return SessionState{}, RunState{}, errors.New("会话绑定为空，不能建立会话快照")
	}
	for i := range normBindings {
		if normBindings[i].Cwd == "" {
			normBindings[i].Cwd = cwd
		}
	}
	files := append([]store.FileSnapshot(nil), choice.SessionFiles...)
	for i := range files {
		if files[i].SHA256 == "" {
			files[i].SHA256 = store.DigestBytes(files[i].Body)
		}
	}

	snap := store.SessionSnapshot{
		ID: "snap-" + sid, Dir: cwd, DefaultRole: choice.DefaultRole,
		Group: store.GroupSpec{
			Name: groupName, DefaultRole: choice.DefaultRole, Merge: merge, Members: members,
		},
		FrozenRulesJSON: rawRules, RulesDigest: store.DigestBytes(rawRules),
		CompiledRulesJSON: rawRules, MergeConfig: merge,
		Bindings: normBindings, SessionFiles: files, SourceRefs: append([]string(nil), choice.SourceRefs...),
	}

	runID := choice.RunID
	if runID == "" {
		runID = fmt.Sprintf("%s-run-%d", sid, len(priorRunIDs)+1)
	}
	if _, err := st.LoadMeta(runID); err == nil {
		// 同 runID 已存在：若是同会话同快照则走幂等，否则拒绝覆盖别人的 run。
		if m, merr := st.LoadMeta(runID); merr != nil || m.SnapshotID != snap.ID {
			return SessionState{}, RunState{}, fmt.Errorf("runID %s 已被其它运行占用", runID)
		}
	} else {
		if err := st.CreateRun(runID, store.Meta{State: "created", Dir: cwd, Cwd: cwd, MergeConfig: merge}); err != nil {
			return SessionState{}, RunState{}, fmt.Errorf("create run in store: %w", err)
		}
	}

	firstPrompt := []byte(choice.UserInput)
	if len(firstPrompt) == 0 {
		firstPrompt = []byte("启动会话：" + choice.DefaultRole)
	}
	stepID := runID + "-first"
	firstBinding := normBindings[0]
	for _, b := range normBindings {
		if string(b.Member) == defaultMemberForRole(choice.FrozenRules.Roles, choice.DefaultRole) {
			firstBinding = b
			break
		}
	}
	if err := st.FreezeWithFirstInput(runID, snap, firstPrompt, stepID, firstBinding); err != nil {
		return SessionState{}, RunState{}, fmt.Errorf("FreezeWithFirstInput: %w", err)
	}

	loadedSnap, err := st.LoadSessionSnapshot(runID)
	if err != nil {
		return SessionState{}, RunState{}, fmt.Errorf("load committed snapshot: %w", err)
	}

	// 会话级冻结规则原字节同时落 <root>/work-sessions/<sid>.frozen.json 作为持久会话事实副本，
	// LoadSessionRulesBytes 按 run 从 store 快照读取，永不读模板当前内容。
	sessState := SessionState{
		ID: sid, Dir: cwd, Repo: firstNonEmpty(choice.Repo, cwd),
		DefaultRole: choice.DefaultRole, GroupName: groupName,
		Frozen: true, Closed: false,
		RulesDigest: loadedSnap.RulesDigest, FrozenRules: choice.FrozenRules,
		FrozenRulesJSON: append([]byte(nil), loadedSnap.FrozenRulesJSON...),
		RunIDs:          []string{runID}, CurrentRunID: runID,
		Merge: merge, MaxRounds: maxRounds,
		Bindings: make(map[string]MemberBinding), Roles: make(map[string]agent.FrozenRole),
	}
	for _, r := range choice.FrozenRules.Roles {
		sessState.Roles[string(r.Member)] = r
	}
	for _, b := range loadedSnap.Bindings {
		sessState.Bindings[string(b.Member)] = MemberBinding{
			MemberID: b.Member, AgentID: b.AgentID, Driver: b.Driver, Model: b.ModelChoice,
			BackendSessionID: string(b.SessionID), Cwd: firstNonEmpty(b.Cwd, cwd), Worktree: firstNonEmpty(b.Cwd, cwd),
			Entry: firstNonEmpty(b.Driver, choice.Env.Entry), EntryVersion: choice.Env.EntryVersion,
		}
	}
	rev := SessionReview{SessionID: sid, ReviewPassed: false, MaxRounds: maxRounds}
	if err := s.saveRecordLocked(persistedSessionRecord{State: sessState, Review: rev}); err != nil {
		return SessionState{}, RunState{}, err
	}
	if err := s.saveRunRecord(st, RunState{
		ID: runID, SessionID: sid, State: "created", Cwd: cwd, Repo: firstNonEmpty(choice.Repo, cwd),
		Merge: merge, MaxRounds: maxRounds,
		Packages: map[string]*PackageState{}, Steps: map[string]*Step{},
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		return SessionState{}, RunState{}, err
	}

	// 冻结后草稿记录标记 Frozen，保留取消审计但不改变冻结权威。
	if d, err := s.loadDraftLocked(sid); err == nil {
		d.Frozen = true
		if err := writeJSONAtomic(s.draftPath(sid), d); err != nil {
			return SessionState{}, RunState{}, fmt.Errorf("mark draft frozen: %w", err)
		}
	}
	return sessState, RunState{ID: runID, SessionID: sid, State: "created", Cwd: cwd, Repo: sessState.Repo, Merge: merge, MaxRounds: maxRounds}, nil
}

func defaultMemberForRole(rolesList []agent.FrozenRole, roleID string) string {
	for _, r := range rolesList {
		if r.RoleID == roleID && !r.Disabled {
			return string(r.Member)
		}
	}
	return ""
}

func firstEnabledRoleID(rolesList []agent.FrozenRole) string {
	for _, r := range rolesList {
		if !r.Disabled {
			return r.RoleID
		}
	}
	return ""
}

func bindingDriver(bindings []agent.SessionBinding, m agent.MemberID) string {
	for _, b := range bindings {
		if b.Member == m {
			return b.Driver
		}
	}
	return ""
}

func (s *SessionService) saveRunRecord(_ *store.Store, run RunState) error {
	return writeJSONAtomic(filepath.Join(s.root, "work-sessions", "runs", run.ID+".json"), run)
}

func (s *SessionService) loadRunRecord(_ *store.Store, runID string) (RunState, error) {
	var run RunState
	b, err := os.ReadFile(filepath.Join(s.root, "work-sessions", "runs", runID+".json"))
	if err != nil {
		return run, fmt.Errorf("read service run %s: %w", runID, err)
	}
	if err := json.Unmarshal(b, &run); err != nil {
		return run, err
	}
	return run, nil
}

func (s *SessionService) Continue(sessionID, userInput, actionID string) (RunState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := store.Open(s.root)
	if err != nil {
		return RunState{}, err
	}
	defer st.Close()

	rec, err := s.loadRecordLocked(sessionID)
	if err != nil || !rec.State.Frozen {
		return RunState{}, fmt.Errorf("会话 %s 未冻结或不存在: %w", sessionID, err)
	}
	inputDigest, err := store.CommandDigest(map[string]string{"userInput": userInput})
	if err != nil {
		return RunState{}, err
	}
	if actionID != "" && rec.ActionIDToRun != nil {
		if existingRunID, ok := rec.ActionIDToRun[actionID]; ok {
			if rec.ActionIDDigest[actionID] != inputDigest {
				return RunState{}, fmt.Errorf("%w: actionID %s 已绑定不同输入内容", store.ErrActionConflict, actionID)
			}
			existing, rerr := s.loadRunRecord(st, existingRunID)
			return existing, rerr
		}
	}
	runID := fmt.Sprintf("%s-run-%d", sessionID, len(rec.State.RunIDs)+1)
	cwd := rec.State.Dir
	snap, err := st.LoadSessionSnapshot(rec.State.RunIDs[0])
	if err != nil {
		return RunState{}, fmt.Errorf("load first run snapshot for continuation: %w", err)
	}
	if err := st.CreateRun(runID, store.Meta{State: "created", Dir: cwd, Cwd: cwd, MergeConfig: rec.State.Merge}); err != nil {
		return RunState{}, fmt.Errorf("create continuation run: %w", err)
	}
	stepID := runID + "-first"
	prompt := []byte(userInput)
	if len(prompt) == 0 {
		prompt = []byte("继续对话")
	}
	firstBinding := snap.Bindings[0]
	for _, b := range snap.Bindings {
		if string(b.Member) == defaultMemberForRole(rec.State.FrozenRules.Roles, rec.State.DefaultRole) {
			firstBinding = b
			break
		}
	}
	if err := st.FreezeWithFirstInput(runID, snap, prompt, stepID, firstBinding); err != nil {
		return RunState{}, fmt.Errorf("FreezeWithFirstInput continuation: %w", err)
	}

	runState := RunState{
		ID: runID, SessionID: sessionID, State: "created", Cwd: cwd, Repo: rec.State.Repo,
		Merge: rec.State.Merge, MaxRounds: rec.State.MaxRounds,
		Packages: map[string]*PackageState{}, Steps: map[string]*Step{}, CreatedAt: time.Now().UTC(),
	}
	rec.State.RunIDs = append(rec.State.RunIDs, runID)
	rec.State.CurrentRunID = runID
	if actionID != "" {
		if rec.ActionIDToRun == nil {
			rec.ActionIDToRun = make(map[string]string)
			rec.ActionIDDigest = make(map[string]string)
		}
		rec.ActionIDToRun[actionID] = runID
		rec.ActionIDDigest[actionID] = inputDigest
	}
	if err := s.saveRecordLocked(rec); err != nil {
		return RunState{}, err
	}
	if err := s.saveRunRecord(st, runState); err != nil {
		return RunState{}, err
	}
	return runState, nil
}

func (s *SessionService) MutateFrozenSession(sessionID string, _ json.RawMessage) (SessionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.loadRecordLocked(sessionID)
	if err != nil {
		return SessionState{}, err
	}
	// 拒绝任何原地改规则请求，并回传冻结原值。
	return rec.State, ErrFrozenLocked
}

func (s *SessionService) LoadSession(sessionID string) (SessionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.loadRecordLocked(sessionID)
	if err != nil {
		return SessionState{}, err
	}
	if !rec.State.Frozen {
		return SessionState{}, fmt.Errorf("会话 %s 未冻结", sessionID)
	}
	// 以持久化 FrozenRulesJSON 原字节还原 FrozenRules，保证与快照一致。
	if len(rec.State.FrozenRulesJSON) > 0 {
		var fr agent.FrozenRules
		if err := json.Unmarshal(rec.State.FrozenRulesJSON, &fr); err == nil {
			rec.State.FrozenRules = fr
		}
	}
	return rec.State, nil
}

func (s *SessionService) LoadSessionRulesBytes(runID string) ([]byte, string, error) {
	st, err := store.Open(s.root)
	if err != nil {
		return nil, "", err
	}
	defer st.Close()
	snap, err := st.LoadSessionSnapshot(runID)
	if err != nil {
		return nil, "", fmt.Errorf("load session snapshot for %s: %w", runID, err)
	}
	return append([]byte(nil), snap.FrozenRulesJSON...), snap.RulesDigest, nil
}

func (s *SessionService) FinishRun(sessionID, runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := store.Open(s.root)
	if err != nil {
		return err
	}
	defer st.Close()
	m, err := st.LoadMeta(runID)
	if err != nil {
		return fmt.Errorf("load run meta for finish: %w", err)
	}
	if m.State != "completed" {
		m.State = "completed"
		// CreateRun 在 store 内部持 opMu 调用 saveMeta，完整保留 LoadMeta 读出的 LastTxSeq/CommandIDs/ActionIDs。
		if err := st.CreateRun(runID, m); err != nil {
			return fmt.Errorf("persist completed meta via store.CreateRun: %w", err)
		}
	}
	if run, err := s.loadRunRecord(st, runID); err == nil {
		run.State = "completed"
		run.Finished = true
		if err := s.saveRunRecord(st, run); err != nil {
			return err
		}
	}
	// 交付完成绝不解锁会话规则。
	rec, err := s.loadRecordLocked(sessionID)
	if err != nil {
		return err
	}
	rec.State.Frozen = true
	rec.State.Closed = false
	return s.saveRecordLocked(rec)
}

func (s *SessionService) ReviewState(sessionID string) (SessionReview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.loadRecordLocked(sessionID)
	if err != nil {
		return SessionReview{}, err
	}
	return rec.Review, nil
}

func (s *SessionService) RecordReviewPass(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.loadRecordLocked(sessionID)
	if err != nil {
		return err
	}
	rec.Review.ReviewPassed = true
	return s.saveRecordLocked(rec)
}

func (s *SessionService) AdmitWrite(req WriteAdmission) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := store.Open(s.root)
	if err != nil {
		return err
	}
	defer st.Close()
	if !req.Write.Complete {
		return errors.New("写请求写域不完整（Unknown），不能证明与未闭合写域不相交")
	}

	// 0. 从会话冻结规则解析真实沙箱策略（绝不硬编码 workspace-write）。
	sandboxPolicy, roleID, err := s.frozenSandboxForWrite(req)
	if err != nil {
		return err
	}

	// 1. 检查正式 store 各 run meta 中未释放的写域 tombstone（跨会话、跨 run 共享）。
	runsDir := filepath.Join(s.root, "runs")
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		return fmt.Errorf("read store runs for tombstones: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		m, err := st.LoadMeta(e.Name())
		if err != nil {
			continue
		}
		for _, ts := range m.Tombstones {
			if ts.Released {
				continue
			}
			tk := agent.DomainKey{Kind: ts.DomainKind, Identity: ts.Identity, Resource: ts.Resource}
			for _, wk := range req.Write.Keys {
				if domainKeysConflict(wk, tk) {
					return fmt.Errorf("写请求与 run %s 的未释放 tombstone %s 写域冲突（%s）", e.Name(), ts.ID, ts.Reason)
				}
			}
		}
	}

	// 2. 检查目标 worktree 是否正被其它会话/其它活跃 run 的在飞写者绑定执行。
	if targetWT := firstNonEmpty(req.Worktree, ""); targetWT != "" {
		for _, e := range entries {
			if !e.IsDir() || (req.RunID != "" && e.Name() == req.RunID) {
				continue
			}
			m, merr := st.LoadMeta(e.Name())
			if merr != nil {
				continue
			}
			active := m.State == "running"
			for _, stState := range m.StepStates {
				if stState == "running" {
					active = true
				}
			}
			if !active {
				continue
			}
			// 该 run 绑定的工作会话中的成员 worktree，或 run 目录下 engine-state.json 记录的 step worktree。
			wts := worktreesBoundToRun(s.root, st.RunDir(e.Name()))
			for _, wt := range wts {
				if wt != "" && sameDirPath(wt, targetWT) {
					return fmt.Errorf("worktree %s 正被其它活跃会话/run %s 的在飞写者占用，拒绝写入", targetWT, e.Name())
				}
			}
		}
	}

	// 3. 通过全局 ScopeManager 核对冻结沙箱权限、BarrierStore 中的 Unknown 屏障与预留写键。
	sm, err := OpenScopeManager(filepath.Join(s.root, "scope-barriers"))
	if err != nil {
		return fmt.Errorf("open shared scope manager: %w", err)
	}
	defer sm.Close()
	dec := sm.Admit(ScopeRequest{
		RunID: req.RunID, SessionID: req.SessionID, Write: req.Write, ToolName: req.Tool, Kind: "tool",
		Frozen: ScopePermission{Sandbox: sandboxPolicy, RoleID: roleID, ReadOnly: sandboxPolicy == "read-only"},
	})
	if !dec.Allowed {
		return fmt.Errorf("写域准入被全局屏障拒绝: %s", strings.Join(dec.Reasons, "; "))
	}
	return nil
}

func (s *SessionService) frozenSandboxForWrite(req WriteAdmission) (agent.SandboxPolicy, string, error) {
	if rec, err := s.loadRecordLocked(req.SessionID); err == nil && rec.State.Frozen {
		if req.Member != "" {
			if r, ok := rec.State.Roles[string(req.Member)]; ok {
				return firstNonEmptyPolicy(r.Sandbox, "read-only"), r.RoleID, nil
			}
			return "", "", fmt.Errorf("成员 %s 不在会话 %s 的冻结角色绑定中", req.Member, req.SessionID)
		}
		// 未指定成员时：优先解析会话中具有写权限的成员角色（写请求必须绑定真实写者角色沙箱）。
		for _, r := range rec.State.FrozenRules.Roles {
			if !r.Disabled && r.Sandbox != "read-only" {
				return r.Sandbox, r.RoleID, nil
			}
		}
		return "read-only", rec.State.DefaultRole, nil
	}
	// 会话快照兜底（例如 Engine 持久化的会话而非 SessionService 创建的会话）。
	if st, err := store.Open(s.root); err == nil {
		defer st.Close()
		if entries, rerr := os.ReadDir(filepath.Join(s.root, "runs")); rerr == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				if snap, serr := st.LoadSessionSnapshot(e.Name()); serr == nil && snap.ID == "snap-"+req.SessionID {
					if req.Member != "" {
						for _, mSpec := range snap.Group.Members {
							if mSpec.ID == string(req.Member) {
								for _, fr := range s.frozenRolesFromRaw(snap.FrozenRulesJSON) {
									if fr.Member == req.Member {
										return firstNonEmptyPolicy(fr.Sandbox, "read-only"), fr.RoleID, nil
									}
								}
							}
						}
					}
					for _, fr := range s.frozenRolesFromRaw(snap.FrozenRulesJSON) {
						if !fr.Disabled && fr.Sandbox != "read-only" {
							return fr.Sandbox, fr.RoleID, nil
						}
					}
				}
			}
		}
	}
	return "", "", fmt.Errorf("会话 %s 的冻结沙箱策略不可确定，拒绝写准入（需先冻结会话）", req.SessionID)
}

func (s *SessionService) frozenRolesFromRaw(raw []byte) []agent.FrozenRole {
	var fr agent.FrozenRules
	if err := json.Unmarshal(raw, &fr); err != nil {
		return nil
	}
	return fr.Roles
}

func firstNonEmptyPolicy(p agent.SandboxPolicy, def agent.SandboxPolicy) agent.SandboxPolicy {
	if p != "" {
		return p
	}
	return def
}

func worktreesBoundToRun(root, runDir string) []string {
	var wts []string
	if b, err := os.ReadFile(filepath.Join(runDir, "engine-state.json")); err == nil {
		var doc struct {
			Run *RunState `json:"run"`
		}
		if json.Unmarshal(b, &doc) == nil && doc.Run != nil {
			for _, step := range doc.Run.Steps {
				if step.Status == StepRunning || step.Status == "running" {
					if step.Worktree != "" {
						wts = append(wts, step.Worktree)
					}
				}
			}
			if doc.Run.SessionID != "" {
				if sb, serr := os.ReadFile(filepath.Join(root, "work-sessions", doc.Run.SessionID+".json")); serr == nil {
					var rec persistedSessionRecord
					if json.Unmarshal(sb, &rec) == nil {
						for _, mb := range rec.State.Bindings {
							if mb.Worktree != "" {
								wts = append(wts, mb.Worktree)
							}
						}
					}
				}
			}
		}
	}
	return wts
}
// —— 供 Engine 薄挂接的方法（不改 engine.go / commands.go 既有签名） ——

// StartFrozenSession 通过正式 store 冻结工作会话并建立首 run；Engine 可用 SetExtCallbacks 薄转发到此处。
func (e *Engine) StartFrozenSession(ctx context.Context, choice SessionChoice) (SessionState, RunState, error) {
	svc, err := NewSessionService(e.Store().Root())
	if err != nil {
		return SessionState{}, RunState{}, err
	}
	defer svc.Close()
	return svc.StartSession(ctx, choice)
}

// ContinueFrozenSession 以同一冻结规则为已启动工作会话追加新 run。
func (e *Engine) ContinueFrozenSession(sessionID, userInput, actionID string) (RunState, error) {
	svc, err := NewSessionService(e.Store().Root())
	if err != nil {
		return RunState{}, err
	}
	defer svc.Close()
	return svc.Continue(sessionID, userInput, actionID)
}

// NewWorkSession 在同一目录显式新建独立工作会话（独立规则快照、审阅 gate 与配额）。
func (e *Engine) NewWorkSession(ctx context.Context, choice SessionChoice) (SessionState, RunState, error) {
	svc, err := NewSessionService(e.Store().Root())
	if err != nil {
		return SessionState{}, RunState{}, err
	}
	defer svc.Close()
	return svc.NewSession(ctx, choice)
}
