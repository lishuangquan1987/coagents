package workbench

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/roles"
	"coagents/internal/ui"
	"coagents/internal/worktree"
)

// draftSession 是未冻结的本地草稿：只存在于 Backend 内存，不写入 Engine store/runs，也没有 Engine run。
// 首次有效输入被 Engine 接受后，草稿从草稿表移除并转为同 ID 的冻结 Engine 会话（Frozen=true）。
type draftSession struct {
	ID          string
	Dir         string
	DefaultRole string
	Model       string
	DriverID    string
	WorkMerge   string // 草稿级合并模式：manual（默认）或 auto（显式 opt-in）
	MainMerge   string // 草稿级主分支合并模式：manual（默认）或 auto（显式 opt-in；CLI -main/直传与 M3 选择器均写入）
	Closed      bool
}

// roleCatalogCacheEntry 是某个工作区目录的角色模板摘要缓存；signature 编码工作区与用户角色目录
// 的条目名/大小/修改时间，目录变化或换 dir 时重新 roles.LoadAll。
type roleCatalogCacheEntry struct {
	signature string
	templates []ui.RoleTemplateSummary
}

func cleanOptionalDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	return filepath.Clean(dir)
}

// normalizeWorkspacePaths 去空白、Clean 并保序去重，作为本地 Workspaces（及初始 Recent）的初值。
func normalizeWorkspacePaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		p = cleanOptionalDir(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// cloneDiscovery 深拷贝发现投影，避免调用方修改返回值影响 Backend 保存的注入值。
func cloneDiscovery(in ui.DiscoveryProjection) ui.DiscoveryProjection {
	out := in
	if in.Instances == nil {
		return out
	}
	out.Instances = make([]ui.DriverInstance, len(in.Instances))
	for i, inst := range in.Instances {
		out.Instances[i] = inst
		out.Instances[i].Missing = append([]string(nil), inst.Missing...)
		out.Instances[i].Models = append([]agent.ModelInfo(nil), inst.Models...)
	}
	return out
}

func indexPath(paths []string, path string) int {
	for i, p := range paths {
		if p == path {
			return i
		}
	}
	return -1
}

// addRecent 把 path 放到最近列表最前并去重，保持其余顺序。
func addRecent(recent []string, path string) []string {
	out := make([]string, 0, len(recent)+1)
	out = append(out, path)
	for _, p := range recent {
		if p != path {
			out = append(out, p)
		}
	}
	return out
}

// localActiveLocked 返回仍有效的本地 activeID（调用方须持有 b.mu）：必须仍指向存在的草稿或 Engine 会话。
// 已关闭草稿仍是存在的本地草稿（Closed=true 由 Projection 如实展示），不因此回退到别的会话。
func (b *Backend) localActiveLocked(ep engine.Projection) string {
	id := b.activeID
	if id == "" {
		return ""
	}
	if _, ok := ep.Sessions[id]; ok {
		return id
	}
	if _, ok := b.drafts[id]; ok {
		return id
	}
	return ""
}

func sortedSessionIDs(ep engine.Projection) []string {
	ids := make([]string, 0, len(ep.Sessions))
	for id := range ep.Sessions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// resolveTarget 解析命令目标：显式 SessionID 优先；否则取仍有效的本地活动会话；再回退 Engine 投影
// 的活动会话（沿用 P1a activeSessionID 规则）。解析不到返回空串，由调用方给出明确错误。
func (b *Backend) resolveTarget(ep engine.Projection, explicit string) string {
	if t := strings.TrimSpace(explicit); t != "" {
		return t
	}
	b.mu.Lock()
	active := b.localActiveLocked(ep)
	b.mu.Unlock()
	if active != "" {
		return active
	}
	return activeSessionID(ep, sortedSessionIDs(ep))
}

// nextDraftIDLocked 分配 ws-N：避开当前 Engine 会话/run ID 与本地全部草稿 ID（含已关闭草稿）。
// 调用方须持有 b.mu 并串行化 Submit，避免并发创建得到同一 ID。
func (b *Backend) nextDraftIDLocked(ep engine.Projection) string {
	for n := 1; ; n++ {
		id := fmt.Sprintf("ws-%d", n)
		if _, exists := ep.Sessions[id]; exists {
			continue
		}
		if _, exists := ep.Runs[id]; exists {
			continue
		}
		if _, exists := b.drafts[id]; exists {
			continue
		}
		return id
	}
}

func (b *Backend) addDraftLocked(d *draftSession) {
	b.drafts[d.ID] = d
	b.draftOrder = append(b.draftOrder, d.ID)
	b.activeID = d.ID
}

func (b *Backend) removeDraftOrderLocked(id string) {
	for i, existing := range b.draftOrder {
		if existing == id {
			b.draftOrder = append(b.draftOrder[:i], b.draftOrder[i+1:]...)
			return
		}
	}
}

// roleDirsSignature 编码当前 dir 的工作区角色目录与 globalDir 的用户角色目录条目（名称/大小/修改
// 时间）。目录不存在编码 missing；stat/ReadDir 失败返回 ok=false，调用方绕过缓存直接 LoadAll。
func roleDirsSignature(globalDir, dir string) (sig string, ok bool) {
	var b strings.Builder
	if dir != "" {
		ws, wok := dirEntriesSignature(filepath.Join(dir, ".coagents", "roles"))
		if !wok {
			return "", false
		}
		b.WriteString("workspace=")
		b.WriteString(ws)
		b.WriteByte(';')
	}
	if globalDir != "" {
		user, uok := dirEntriesSignature(filepath.Join(globalDir, "roles"))
		if !uok {
			return "", false
		}
		b.WriteString("user=")
		b.WriteString(user)
		b.WriteByte(';')
	}
	return b.String(), true
}

// cloneRoleTemplateSummaries 深拷贝角色摘要及成员/Owns 切片，缓存命中/写入与 Projection 返回值互不共享可变结构。
func cloneRoleTemplateSummaries(in []ui.RoleTemplateSummary) []ui.RoleTemplateSummary {
	if in == nil {
		return nil
	}
	out := make([]ui.RoleTemplateSummary, len(in))
	for i, rt := range in {
		out[i] = rt
		out[i].Members = append([]ui.RoleMemberSummary(nil), rt.Members...)
		out[i].Owns = append([]string(nil), rt.Owns...)
	}
	return out
}

// roleCatalog 返回 dir 工作区覆盖 + globalDir 用户覆盖 + 内置模板合并后的摘要（真实 roles.LoadAll）。
// 结果按 dir 缓存，缓存键另含两侧角色目录的条目签名（文件新增/删除/改写会改变签名）；LoadAll 失败
// 时保守返回一条 Enabled=false 的 Error 摘要供 UI 显示修复，错误结果按同一签名缓存，文件修复后重载。
//
// P7a 起摘要携带真实成员/sandbox/覆盖标记；Round49 起携带 Approval/Schema/Owns 真值；MembersEditable 仅对内置 analyst/coder/reviewer 置 true
// （内置成员编辑/恢复路径）；CustomEditable 仅对非内置的 user/workspace 自定义角色置 true（Round46 起
// UI 显示“编辑角色/删除角色”）。加载错误摘要两项都为 false；LocalEngine 全部保持零值 false。角色写命令
// 只写模板文件，由 roles_config.go 主动失效本缓存，下一次 Projection 重新 LoadAll。
func (b *Backend) roleCatalog(dir string) []ui.RoleTemplateSummary {
	sig, sigOK := roleDirsSignature(b.globalDir, dir)
	if sigOK {
		b.roleCacheMu.Lock()
		if ent, ok := b.roleCache[dir]; ok && ent.signature == sig {
			out := cloneRoleTemplateSummaries(ent.templates)
			b.roleCacheMu.Unlock()
			return out
		}
		b.roleCacheMu.Unlock()
	}
	tpls, err := roles.LoadAll(b.globalDir, dir)
	var out []ui.RoleTemplateSummary
	if err != nil {
		out = []ui.RoleTemplateSummary{{ID: "analyst", Enabled: false, Error: err.Error()}}
	} else {
		out = make([]ui.RoleTemplateSummary, 0, len(tpls))
		for _, t := range tpls {
			members := make([]ui.RoleMemberSummary, 0, len(t.Members))
			for _, m := range t.Members {
				members = append(members, ui.RoleMemberSummary{
					LocalID: m.LocalID, MemberID: string(m.MemberID), AgentID: m.AgentID,
					Model: m.Model.Selected, ModelMode: m.Model.Mode,
				})
			}
			out = append(out, ui.RoleTemplateSummary{
				ID: t.Decl.ID, Name: t.Decl.Name, Enabled: !t.Decl.Disabled, Source: t.Source,
				Members: members, Sandbox: t.Decl.Sandbox, Prompt: t.Decl.Prompt,
				Approval: t.Decl.Approval, Schema: t.Decl.Schema, Owns: append([]string(nil), t.Decl.Owns...),
				MembersEditable: builtinRoleIDs[t.Decl.ID],
				CustomEditable:  !builtinRoleIDs[t.Decl.ID] && t.Source != "builtin",
				Modified:        t.Modified,
			})
		}
	}
	if sigOK {
		b.roleCacheMu.Lock()
		b.roleCache[dir] = roleCatalogCacheEntry{signature: sig, templates: cloneRoleTemplateSummaries(out)}
		b.roleCacheMu.Unlock()
	}
	return out
}

// firstEnabledRole 返回 dir 角色目录中首个启用的真实模板 ID（内置顺序 analyst、coder、reviewer，
// 其后按 ID 排序的自定义角色）；模板加载失败/无启用模板时返回空，不暗选默认。
func (b *Backend) firstEnabledRole(dir string) string {
	for _, rt := range b.roleCatalog(dir) {
		if rt.Enabled && rt.Error == "" {
			return rt.ID
		}
	}
	return ""
}

// gitWorktreeCheckFn 是 workbench 可替换的共享 Git 工作树校验入口（测试替换后须恢复），生产直接使用
// worktree.CheckGitWorktree：err nil 且 stdout 有整行 true 为工作树；ExitError 128 或 err nil 且 stdout
// 无 true 但有 false 为确定性非 Git（不重试）；其它（Git 启动失败、非 128 退出、err nil 但输出空/异常）
// 最多 3 次、100ms/200ms 退避，耗尽返回 ErrGitCheckFailed。确定性非 Git 与无法校验由下面的
// checkGitWorktree 分别映射为旧“非 Git 工作区”文案与“无法校验 Git 工作区”文案；绝不代为 git init。
var gitWorktreeCheckFn = worktree.CheckGitWorktree

// checkGitWorktree 把共享校验结果转换为 workbench 错误：确定性非 Git 保留旧“非 Git 工作区/git init”
// 文案；其它无法校验错误明确为“无法校验 Git 工作区”、未修改状态、可重试，绝不误导成非 Git 或自动 git init。
func checkGitWorktree(path string) error {
	err := gitWorktreeCheckFn(path)
	if err == nil {
		return nil
	}
	if errors.Is(err, worktree.ErrNotGitWorktree) {
		return fmt.Errorf("workbench: 非 Git 工作区：%s（请先在该目录手动运行 git init，Coagents 不会代为执行 git init）", path)
	}
	return fmt.Errorf("workbench: 无法校验 Git 工作区：%s（%v）；未修改任何状态，请重试或检查 Git 是否可用。", path, err)
}

// validateWorkspaceDir 校验路径存在且是目录、并且是 Git 工作树；open-workspace 与显式 cmd.Workspace 的
// new-session 共用同一校验，失败时不修改任何本地/Engine 状态，绝不代为 git init。
func validateWorkspaceDir(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("workbench: 目录不存在或不可访问：%s: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("workbench: 路径不是目录：%s", path)
	}
	return checkGitWorktree(path)
}

// openWorkspace 校验目录存在且为 Git 工作树后，更新本地 Workspaces/Recent 并创建新草稿（active=新草稿）；
// 不创建 Engine 会话。校验失败时不修改任何本地状态。
func (b *Backend) openWorkspace(cmd ui.Command) error {
	path := cleanOptionalDir(cmd.Workspace)
	if path == "" {
		return errors.New("workbench: 请输入工作区目录路径")
	}
	if err := validateWorkspaceDir(path); err != nil {
		return err
	}

	ep := b.eng.Projection()
	b.mu.Lock()
	defer b.mu.Unlock()
	if indexPath(b.workspaces, path) < 0 {
		b.workspaces = append(b.workspaces, path)
	}
	b.recent = addRecent(b.recent, path)
	role := strings.TrimSpace(cmd.Role)
	if role == "" {
		role = b.firstEnabledRole(path)
	}
	b.addDraftLocked(&draftSession{
		ID: b.nextDraftIDLocked(ep), Dir: path, DefaultRole: role, Model: cmd.Model, DriverID: cmd.DriverID,
		WorkMerge: "manual", MainMerge: "manual",
	})
	b.lastWarning = ""
	return nil
}

// newSession 在 cmd.Workspace、当前活动草稿/Engine 会话的 Dir 或首个 Workspaces 上创建新草稿；
// role/model/driver 以 cmd 显式值为先，缺省继承活动会话的选择（已关闭草稿只继承 Dir，不继承其
// 选择器，避免把关闭的写角色草稿带进新会话），再无则用该 dir 的首个启用角色。
// 合并模式不继承：新草稿始终 manual，auto 必须每个会话显式 opt-in。
// 无可用 dir 时返回包装 ui.ErrNoSession 的错误，不创建草稿。
func (b *Backend) newSession(cmd ui.Command) error {
	explicitDir := cleanOptionalDir(cmd.Workspace)
	if explicitDir != "" {
		if err := validateWorkspaceDir(explicitDir); err != nil {
			return err
		}
	}
	ep := b.eng.Projection()
	active := b.resolveTarget(ep, "")

	var dir, role, model, driverID string
	b.mu.Lock()
	if d := b.drafts[active]; d != nil {
		dir = d.Dir
		if !d.Closed {
			role, model, driverID = d.DefaultRole, d.Model, d.DriverID
		}
	}
	b.mu.Unlock()
	if sess, ok := ep.Sessions[active]; ok {
		dir = sess.Dir
		role = sess.DefaultRole
		model, driverID, _ = defaultMemberFacts(sess)
		if b.boot != nil {
			// WithDriverBoot 的已解析冻结绑定中 Driver 是驱动种类（如 dsh-native），不是可再解析的实例
			// selector；同一种类存在多个实例时按种类解析会歧义（拒绝猜测）。P7a 起 coder/reviewer 可为
			// 多个实例成员，新会话继承应取默认成员（声明序首个启用成员）实际解析到的实例 ID；该实例已不
			// 在 b.instances 或未解析时留空，由下一次 ResolveBindings 按既有规则选择可用实例（不借用其它
			// 成员、不猜种类）。boot 为 nil 的 P2 legacy 路径继续继承草稿 Driver 字符串，保持原行为。
			driverID = b.defaultMemberInstanceID(sess)
		}
	}
	if explicitDir != "" {
		dir = explicitDir
	}
	if dir == "" {
		b.mu.Lock()
		if len(b.workspaces) > 0 {
			dir = b.workspaces[0]
		}
		b.mu.Unlock()
	}
	if dir == "" {
		return fmt.Errorf("workbench: 没有可用的工作区目录，无法新建工作会话: %w", ui.ErrNoSession)
	}
	if r := strings.TrimSpace(cmd.Role); r != "" {
		role = r
	}
	if cmd.Model != "" {
		model = cmd.Model
	}
	if cmd.DriverID != "" {
		driverID = cmd.DriverID
	}
	if role == "" {
		role = b.firstEnabledRole(dir)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	b.addDraftLocked(&draftSession{
		ID: b.nextDraftIDLocked(ep), Dir: dir, DefaultRole: role, Model: model, DriverID: driverID,
		WorkMerge: "manual", MainMerge: "manual",
	})
	b.lastWarning = ""
	return nil
}

// setDraftField 实现 set-default-role/set-model/set-driver/set-work-merge/set-main-merge：target 为 Engine 冻结会话时返回
// ui.ErrFrozenSession；target 为未关闭草稿时只改本地草稿字段（不调 Engine）；未知/已关闭草稿报错。
// set-work-merge/set-main-merge 先经对应 normalize 严格归一（空→manual，仅 auto|manual，非法值不改任何状态）。
func (b *Backend) setDraftField(cmd ui.Command) error {
	ep := b.eng.Projection()
	target := b.resolveTarget(ep, cmd.SessionID)
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, frozen := ep.Sessions[target]; frozen {
		return ui.ErrFrozenSession
	}
	d := b.drafts[target]
	if d == nil {
		if target == "" {
			return fmt.Errorf("workbench: 没有活动工作会话，无法修改选择器: %w", ui.ErrNoSession)
		}
		return fmt.Errorf("workbench: 会话 %s 不存在，无法修改选择器", target)
	}
	if d.Closed {
		return fmt.Errorf("workbench: 草稿 %s 已关闭，不能修改；请新建工作会话", target)
	}
	switch cmd.Kind {
	case "set-default-role":
		d.DefaultRole = cmd.Role
	case "set-model":
		d.Model = cmd.Model
	case "set-driver":
		d.DriverID = cmd.DriverID
	case "set-work-merge":
		workMerge, err := normalizeWorkMerge(cmd.WorkMerge)
		if err != nil {
			return fmt.Errorf("workbench: %w", err)
		}
		d.WorkMerge = workMerge
	case "set-main-merge":
		mainMerge, err := normalizeMainMerge(cmd.MainMerge)
		if err != nil {
			return fmt.Errorf("workbench: %w", err)
		}
		d.MainMerge = mainMerge
	}
	b.lastWarning = ""
	return nil
}

// closeDraft 实现 close-draft：草稿（未关闭或已关闭）标记 Closed=true；Engine 冻结会话返回
// ui.ErrFrozenSession；空目标/未知会话返回 nil（与 LocalEngine 一致），不改 Engine。
func (b *Backend) closeDraft(cmd ui.Command) error {
	ep := b.eng.Projection()
	b.mu.Lock()
	defer b.mu.Unlock()
	target := strings.TrimSpace(cmd.SessionID)
	if target == "" {
		target = b.localActiveLocked(ep)
	}
	if target == "" {
		b.lastWarning = ""
		return nil
	}
	if _, frozen := ep.Sessions[target]; frozen {
		return ui.ErrFrozenSession
	}
	if d := b.drafts[target]; d != nil {
		d.Closed = true
	}
	b.lastWarning = ""
	return nil
}

// defaultMemberInstanceID 返回冻结会话默认成员（defaultMemberID，声明序首个启用成员）已解析的实例 ID；
// 空=无默认成员/未解析/该实例已不在 b.instances 启动快照（重启后旧实例消失但同驱动另有可用实例时，
// 让下一次 ResolveBindings 用空 selector 的既有规则选可用实例，而不是继承失效实例 ID 或歧义的 Driver kind）。
func (b *Backend) defaultMemberInstanceID(sess engine.SessionState) string {
	member := defaultMemberID(sess)
	if member == "" {
		return ""
	}
	agentID := sess.Bindings[member].AgentID
	if agentID == "" {
		return ""
	}
	for _, inst := range b.instances {
		if inst.ID == agentID {
			return agentID
		}
	}
	return ""
}

// buildSessionBindings 按冻结角色逐成员生成会话绑定：模板显式给出的 AgentID 与 pick 模型优先保留；
// 模板留空（内置角色 agent/model 为空）时只把草稿上显式选择的 driver/model 带入默认成员绑定，
// 不给其它成员猜值。默认成员模型为 pick 时 InstanceID 取模板 AgentID 或草稿 DriverID。
func buildSessionBindings(frozen []agent.FrozenRole, defaultMember agent.MemberID, dir, model, driverID string) []agent.SessionBinding {
	out := make([]agent.SessionBinding, 0, len(frozen))
	for _, f := range frozen {
		mc := f.Model
		driver := f.AgentID
		if f.Member == defaultMember {
			if (mc.Mode != "pick" || mc.Selected == "") && strings.TrimSpace(model) != "" {
				mc = agent.ModelChoice{Mode: "pick", InstanceID: firstNonEmpty(f.AgentID, mc.InstanceID, driverID), Selected: model}
			}
			if driver == "" && strings.TrimSpace(driverID) != "" {
				driver = driverID
			}
		}
		out = append(out, agent.SessionBinding{
			Member: f.Member, AgentID: f.AgentID, Driver: driver, ModelChoice: mc, Cwd: dir,
		})
	}
	return out
}

// hasExplicitDefaultSelection 报告草稿是否有显式的默认成员实例/模型选择。
// 空白串不算显式选择，保持既有“留空即继承”的草稿语义。
func hasExplicitDefaultSelection(model, driverID string) bool {
	return strings.TrimSpace(model) != "" || strings.TrimSpace(driverID) != ""
}

// applyExplicitDefaultSelection 把会话草稿的显式实例/模型写入默认角色首个启用成员的
// FrozenRole 副本：它只用于本会话启动，不改模板文件或其它成员，也不提前修改冻结会话。
// 规则：显式实例覆盖模板 AgentID；显式模型强制作为该成员 pick；只显式实例时该成员改 follow
// 所选实例默认（不沿用模板里可能属于旧实例的 pick）；实例与模型均空时原样返回。
func applyExplicitDefaultSelection(frozen []agent.FrozenRole, defaultMember agent.MemberID, model, driverID string) []agent.FrozenRole {
	explicitModel := strings.TrimSpace(model) != ""
	explicitDriver := strings.TrimSpace(driverID) != ""
	if !explicitModel && !explicitDriver {
		return frozen
	}
	out := append([]agent.FrozenRole(nil), frozen...)
	for i := range out {
		if out[i].Member != defaultMember {
			continue
		}
		if explicitDriver {
			out[i].AgentID = driverID
		}
		if explicitModel {
			instanceID := ""
			if explicitDriver {
				instanceID = driverID
			} else {
				instanceID = firstNonEmpty(out[i].AgentID, out[i].Model.InstanceID)
			}
			out[i].Model = agent.ModelChoice{Mode: "pick", InstanceID: instanceID, Selected: model}
		} else {
			out[i].Model = agent.ModelChoice{Mode: "follow", InstanceID: driverID}
		}
		break
	}
	return out
}

// syncResolvedDefaultSelection 在 ResolveBindings 成功后把解析归一后的默认成员实例/模型回写到
// 本会话 FrozenRole 副本，保证 FrozenRules、Bindings 与 Engine snapshot 对显式选择给出一致事实。
// 只应在 hasExplicitDefaultSelection 为真时调用；无显式选择的既有模板语义保持不动。
func syncResolvedDefaultSelection(frozen []agent.FrozenRole, bindings []agent.SessionBinding, defaultMember agent.MemberID) []agent.FrozenRole {
	out := append([]agent.FrozenRole(nil), frozen...)
	for _, b := range bindings {
		if b.Member != defaultMember {
			continue
		}
		for i := range out {
			if out[i].Member != defaultMember {
				continue
			}
			out[i].AgentID = b.AgentID
			out[i].Model = b.ModelChoice
			return out
		}
		break
	}
	return out
}

// sessionBindingsOf 把已冻结会话的权威成员绑定 map 还原为 driverboot.ValidateBindings 需要的切片，
// 不修改会话、不重新解析 selector：Member/AgentID/Driver/ModelChoice 原样保留，ModelObserved 只带回
// MemberBinding 真正保存过的 EntryVersion（实例版本；Source/SentID 未被 Engine 持久化，留空不猜），
// SessionID 取 BackendSessionID，Cwd 取冻结绑定的 Cwd，Worktree/Lock 等运行态字段不属于会话绑定。
// 排序按成员 ID 稳定排序，保证同一快照的校验错误顺序确定。
func sessionBindingsOf(sess engine.SessionState) []agent.SessionBinding {
	ids := make([]string, 0, len(sess.Bindings))
	for id := range sess.Bindings {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]agent.SessionBinding, 0, len(ids))
	for _, id := range ids {
		mb := sess.Bindings[id]
		out = append(out, agent.SessionBinding{
			Member:        mb.MemberID,
			AgentID:       mb.AgentID,
			ModelChoice:   mb.Model,
			ModelObserved: agent.ModelObserved{EntryVersion: mb.EntryVersion},
			Driver:        mb.Driver,
			SessionID:     agent.SessionID(mb.BackendSessionID),
			Cwd:           mb.Cwd,
		})
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// buildStartPayload 按 dir 真实加载并冻结角色模板，构建 session.start payload 与只读默认成员。
// 只读默认角色才允许首条输入：写角色的默认成员（FrozenRole.Sandbox != "read-only"）明确拒绝，
// 此时尚未调用 Engine，草稿保持可改；角色模板加载失败/无启用模板/默认角色不存在也同样拒绝。
//
// payload 保留模板真实 AgentID/Model；FrozenRules{ID:target, Roles, Binding, Merge:workMerge}、
// Bindings、Dir/Cwd/Repo=dir、GroupName="coagents"、WorkMerge=workMerge、MaxRounds=0；workMerge
// 只允许 manual（默认）或 auto（显式 opt-in，审阅通过后由 Engine 自动合入 mission）；
// UserInput 与 Prompt 均为原文（不 trim），并显式提供只读受信空写 ActionPlan（Complete=true、
// EvidenceRef="read-only-role"、MemberID=默认成员），便于语义核对与 Engine 原子校验。
//
// P3c：注入 WithDriverBoot 时，buildSessionBindings 之后先经 boot.ResolveBindings 解析并校验全部启用
// 成员的实例绑定，再用解析结果同时写 FrozenRules.Binding 与 payload.Bindings（AgentID/Driver/
// ModelChoice/ModelObserved.EntryVersion 由 driverboot 归一）；失败直接返回错误，尚未调用 Engine、
// 不落盘、不移除草稿。未注入 boot 时保持 P2 原样。
// 会话级默认实例：注入 DriverBoot 时，草稿显式 DriverID/Model 只覆盖默认角色首个启用成员
// 的本次会话副本（applyExplicitDefaultSelection），ResolveBindings 校验后回写 FrozenRules.Roles；
// 其它成员、模板文件与已冻结会话不变。两项均空时沿用上面的既有路径；boot==nil 的 legacy P2
// 路径不启用覆盖，保持原语义。
func (b *Backend) buildStartPayload(target, dir, role, model, driverID, workMerge, mainMerge, text string) (engine.StartSessionPayload, agent.MemberID, error) {
	if dir == "" {
		return engine.StartSessionPayload{}, "", fmt.Errorf("workbench: 工作区目录为空，无法创建会话")
	}
	tpls, err := roles.LoadAll(b.globalDir, dir)
	if err != nil {
		return engine.StartSessionPayload{}, "", fmt.Errorf("workbench: 加载角色模板失败，未创建会话: %w", err)
	}
	enabled := make([]roles.Template, 0, len(tpls))
	for _, t := range tpls {
		if !t.Decl.Disabled {
			enabled = append(enabled, t)
		}
	}
	if len(enabled) == 0 {
		return engine.StartSessionPayload{}, "", fmt.Errorf("workbench: 没有启用的角色模板，未创建会话；请在角色模板设置中启用或修复模板")
	}
	frozen, err := roles.Freeze(enabled...)
	if err != nil {
		return engine.StartSessionPayload{}, "", fmt.Errorf("workbench: 冻结角色模板失败，未创建会话: %w", err)
	}
	defaultRole := strings.TrimSpace(role)
	if defaultRole == "" {
		defaultRole = enabled[0].Decl.ID
	}
	var defaultFrozen *agent.FrozenRole
	for i := range frozen {
		if frozen[i].RoleID == defaultRole && !frozen[i].Disabled {
			defaultFrozen = &frozen[i]
			break
		}
	}
	if defaultFrozen == nil {
		return engine.StartSessionPayload{}, "", fmt.Errorf("workbench: 默认角色 %q 不存在或已停用，未创建会话（草稿保留，请改用可用角色）", defaultRole)
	}
	if defaultFrozen.Member == "" {
		return engine.StartSessionPayload{}, "", fmt.Errorf("workbench: 默认角色 %q 没有可用成员，未创建会话（草稿保留）", defaultRole)
	}
	if defaultFrozen.Sandbox != "read-only" {
		return engine.StartSessionPayload{}, "", fmt.Errorf("workbench: 默认角色 %q（成员 %s，sandbox=%q）不是只读角色：写角色需工作包/受信写计划，P2 尚未接线，未创建/冻结会话（草稿保留）", defaultRole, defaultFrozen.Member, defaultFrozen.Sandbox)
	}
	member := defaultFrozen.Member
	// boot==nil 是既有 P2/嵌入夹具路径，不启用会话级默认实例覆盖；生产 OpenEngineApp 恒注入 boot。
	explicitSelection := b.boot != nil && hasExplicitDefaultSelection(model, driverID)
	if explicitSelection {
		frozen = applyExplicitDefaultSelection(frozen, member, model, driverID)
	}
	bindings := buildSessionBindings(frozen, member, dir, model, driverID)
	if b.boot != nil {
		// 预检在调用 Engine 之前完成：失败不创建会话/run、不落盘、不移除草稿；所有启用模板（含 coder/
		// reviewer）都参与 roles.Freeze 与这里的分辨率/校验，不因默认角色只读而跳过其它成员。
		resolved, err := b.boot.ResolveBindings(frozen, bindings, defaultRole, member, driverID, b.instances)
		if err != nil {
			return engine.StartSessionPayload{}, "", fmt.Errorf("workbench: 会话 %s 的成员绑定预检失败（未创建会话，草稿保留）: %w", target, err)
		}
		bindings = resolved
		if explicitSelection {
			frozen = syncResolvedDefaultSelection(frozen, bindings, member)
		}
	}
	// 主分支合并模式仅在显式 opt-in auto 时写入冻结 merge 文本（work=<work>,main=auto）；默认 manual 保持旧
	// 单值 workMerge（"auto"/"manual"），冻结字节与既有会话完全一致。main=auto 仍需 plan finalVerdict:true
	// 且权威终验逐 AC pass 才触发；SessionState.Merge/Group.Merge 仍只保存 work 模式（UI work 口径不变）。
	mergeRaw := workMerge
	if mainMerge == "auto" {
		mergeRaw = "work=" + workMerge + ",main=auto"
	}
	rules := agent.FrozenRules{ID: target, Roles: frozen, Binding: bindings, Merge: mergeRaw}
	plan := agent.ActionPlan{
		ID: "ap-" + target + "-initial", MemberID: string(member),
		WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"},
	}
	payload := engine.StartSessionPayload{
		Dir: dir, Cwd: dir, Repo: dir, MissionRef: b.missionRef,
		DefaultRole: defaultRole, GroupName: "coagents", WorkMerge: workMerge, MaxRounds: 0,
		FrozenRules: rules, Bindings: bindings,
		UserInput: text, Prompt: text, MemberID: member, ActionPlan: plan,
	}
	return payload, member, nil
}

// normalizeWorkMerge 归一化新建会话的 work 合并模式：空沿用 Backend 默认 manual，仅允许显式
// auto/manual；其它值（含空白/大小写变体）一律拒绝，绝不静默回退。
func normalizeWorkMerge(raw string) (string, error) {
	switch raw {
	case "":
		return "manual", nil
	case "auto", "manual":
		return raw, nil
	default:
		return "", fmt.Errorf("非法 work 合并模式 %q（只允许 auto 或 manual）", raw)
	}
}

// normalizeMainMerge 归一化主分支合并模式：空沿用默认 manual，仅 auto/manual；其它值一律拒绝，绝不静默回退。
func normalizeMainMerge(raw string) (string, error) {
	switch raw {
	case "":
		return "manual", nil
	case "auto", "manual":
		return raw, nil
	default:
		return "", fmt.Errorf("非法 main 合并模式 %q（只允许 auto 或 manual）", raw)
	}
}

// defaultReadOnlyMember 在冻结会话的 FrozenRules.Roles 中按声明顺序取默认角色的首个启用成员，
// 并核对它确实存在于会话冻结角色/绑定中且 Sandbox=="read-only"。写默认成员返回明确错误（P2 未接线
// 工作包/受信写计划续聊）；找不到默认成员也明确报错，不借用其它角色成员。
func defaultReadOnlyMember(sess engine.SessionState) (agent.MemberID, error) {
	role := strings.TrimSpace(sess.DefaultRole)
	if role == "" {
		return "", errors.New("会话缺少默认角色记录，无法确定只读默认成员")
	}
	for _, r := range sess.FrozenRules.Roles {
		if r.RoleID != role || r.Disabled {
			continue
		}
		if r.Member == "" {
			break
		}
		if _, ok := sess.Roles[string(r.Member)]; !ok {
			return "", fmt.Errorf("默认角色 %q 的成员 %s 不在会话冻结角色中", role, r.Member)
		}
		if _, ok := sess.Bindings[string(r.Member)]; !ok {
			return "", fmt.Errorf("默认角色 %q 的成员 %s 缺少会话绑定", role, r.Member)
		}
		if r.Sandbox != "read-only" {
			return "", fmt.Errorf("默认角色 %q（成员 %s，sandbox=%q）不是只读角色：写角色需工作包/受信写计划，P2 尚未接线，未发起续聊", role, r.Member, r.Sandbox)
		}
		return r.Member, nil
	}
	return "", fmt.Errorf("默认角色 %q 没有启用的冻结成员，无法发起续聊", role)
}

// runHasInFlightWork 判断当前 run 是否有仍在飞/排队步骤，或按保守映射为 running/cancelling。
func runHasInFlightWork(run engine.RunState) bool {
	for _, s := range run.Steps {
		if s == nil {
			continue
		}
		switch s.Status {
		case engine.StepQueued, engine.StepRunning, engine.StepCancelling:
			return true
		}
	}
	switch runStatus(run) {
	case "running", "cancelling":
		return true
	}
	return false
}

// submitInput 实现 submit-input/start：
//   - 输入仅空白：明确报错，不改草稿/Engine；
//   - target 是 Engine 冻结会话：当前 run 有在飞/排队步骤时拒绝（运行中不排队/不续聊）；默认成员须只读；
//     payload {UserInput:原文, Prompt:原文, MemberID:默认成员} 经 session.continue 发起新 run（不传写计划）；
//   - target 是未关闭本地草稿：按 roles.LoadAll+roles.Freeze 构建 session.start（首条输入原文 + 首步；
//     cmd.WorkMerge 为空时取草稿合并模式（未显式设置则默认 manual；auto 只能经 set-work-merge 显式
//     opt-in），显式非空时按归一值覆盖（兼容 CLI run -work auto 直传与旧 P2 调用；非法值直接拒绝），
//     成功后才移除草稿并把 active 指向 Engine 返回的会话 ID；失败（含写角色拒绝）草稿保留可改。
//     唯一例外是 session.start 返回错误但 Engine 实际已保留冻结 needs-human 会话（首条输入 feed 写失败
//     的约定降级结果）：此时本地草稿已被真实 Engine 会话取代，reconcileStartFailure 移除被遮蔽的陈旧草稿
//     并对齐活动会话；后续输入按该真实冻结会话的既有 session.continue 语义处理（不排队、只读默认角色，
//     不是把 needs-human 重新当可编辑草稿）；命令仍返回原错误，不伪造成功、不改 Engine；
//   - target 既非草稿也非 Engine 会话：报 ui.ErrNoSession/明确错误。
func (b *Backend) submitInput(cmd ui.Command) error {
	text := cmd.Text
	if strings.TrimSpace(text) == "" {
		return errors.New("workbench: 输入内容为空，未提交")
	}
	workMerge, err := normalizeWorkMerge(cmd.WorkMerge)
	if err != nil {
		return fmt.Errorf("workbench: %w", err)
	}
	mainMerge, err := normalizeMainMerge(cmd.MainMerge)
	if err != nil {
		return fmt.Errorf("workbench: %w", err)
	}
	ep := b.eng.Projection()
	target := b.resolveTarget(ep, cmd.SessionID)
	if target == "" {
		return fmt.Errorf("workbench: 当前没有可提交的工作会话: %w", ui.ErrNoSession)
	}
	// Engine 会话优先：草稿若已冻结（或上次启动已生效但本地未及清理），按续聊处理。
	if sess, ok := ep.Sessions[target]; ok {
		if cmd.WorkMerge != "" {
			return fmt.Errorf("workbench: 会话 %s 已冻结（当前 work=%s），不能用 submit-input 更改合并模式", target, sess.Merge)
		}
		if cmd.MainMerge != "" {
			return fmt.Errorf("workbench: 会话 %s 已冻结，不能用 submit-input 更改主分支合并模式", target)
		}
		return b.continueSession(ep, target, sess, text)
	}
	b.mu.Lock()
	draft := b.drafts[target]
	var snap draftSession
	if draft != nil {
		snap = *draft
	}
	b.mu.Unlock()
	if draft == nil {
		return fmt.Errorf("workbench: 会话 %s 不存在，无法提交输入: %w", target, ui.ErrNoSession)
	}
	if snap.Closed {
		return fmt.Errorf("workbench: 草稿 %s 已关闭，不能提交输入；请新建工作会话", target)
	}
	if cmd.WorkMerge == "" {
		// 空 WorkMerge 不再悄悄按 manual 启动：沿用草稿经 set-work-merge 显式选择的模式。
		workMerge, err = normalizeWorkMerge(snap.WorkMerge)
		if err != nil {
			return fmt.Errorf("workbench: %w", err)
		}
	}
	if cmd.MainMerge == "" {
		// 空 MainMerge 沿用草稿经 set-main-merge 选择的模式（未设置/旧草稿默认 manual）。
		mainMerge, err = normalizeMainMerge(snap.MainMerge)
		if err != nil {
			return fmt.Errorf("workbench: %w", err)
		}
	}
	role := strings.TrimSpace(cmd.Role)
	if role == "" {
		role = snap.DefaultRole
	}
	payload, _, err := b.buildStartPayload(target, snap.Dir, role, snap.Model, snap.DriverID, workMerge, mainMerge, text)
	if err != nil {
		return err
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("workbench: 编码 session.start payload 失败: %w", err)
	}
	res, err := b.submitEngineCommand(engine.Command{
		ID:        wbCommandID(engine.CmdSessionStart, target, ep.Version, payloadBytes),
		SessionID: target, Kind: engine.CmdSessionStart, Payload: payloadBytes,
	})
	if cerr := b.finishCommand("submit-input", res, err); cerr != nil {
		b.reconcileStartFailure(target, res.SessionID)
		return cerr
	}
	b.mu.Lock()
	delete(b.drafts, target)
	b.removeDraftOrderLocked(target)
	b.activeID = res.SessionID
	if b.activeID == "" {
		b.activeID = target
	}
	b.mu.Unlock()
	return nil
}

// reconcileStartFailure 在 session.start 返回错误后做本地对账：若 Engine 投影确已出现本次新建的冻结会话
// （唯一已知路径是首条输入 feed 写失败——Engine 保留 needs-human 会话/run/step、Accepted=false/
// feed-write-failed 且不启 Runner），则移除被它取代的本地草稿并把 activeID 指向该真实会话，避免留下
// 一个被同 ID Engine 会话永久遮蔽的陈旧草稿；返回是否对账。后续输入走真实冻结会话的既有 session.continue
// 语义（本函数不改变 continue 的路由或 needs-human 策略）。Engine 已回滚的普通失败（投影无此会话）不动草稿；
// 不修改 Engine、不伪造成功，调用方仍返回原错误。
func (b *Backend) reconcileStartFailure(target, sessionID string) bool {
	if sessionID == "" {
		sessionID = target
	}
	ep := b.eng.Projection()
	if _, ok := ep.Sessions[sessionID]; !ok {
		return false
	}
	b.mu.Lock()
	delete(b.drafts, target)
	b.removeDraftOrderLocked(target)
	b.activeID = sessionID
	b.mu.Unlock()
	return true
}

// continueSession 把已冻结会话的输入映射为 session.continue。只有当前 run 空闲、默认成员只读才允许；
// 注入 WithDriverBoot 时还要在构造 ContinuePayload 前经 boot.ValidateBindings 复核会话冻结绑定
// （sessionBindingsOf 还原，含 EntryVersion）；复核失败不改 sess/磁盘、不产生新 run。成功只把本地
// activeID 指向该会话，不本地追加消息（用户原文/结果由 Engine 权威 feed 体现）；始终不传 ActionPlan。
func (b *Backend) continueSession(ep engine.Projection, target string, sess engine.SessionState, text string) error {
	if run, ok := sessionRun(sess, ep.Runs); ok && runHasInFlightWork(run) {
		return fmt.Errorf("workbench: 会话 %s 当前 run %s 仍在运行或排队，运行中不排队/不续聊，未发送输入；请等本轮结束后再发送", target, run.ID)
	}
	member, err := defaultReadOnlyMember(sess)
	if err != nil {
		return fmt.Errorf("workbench: 会话 %s 不能续聊: %w", target, err)
	}
	if b.boot != nil {
		// 续聊前按冻结会话的真实绑定复核实例/证书/权限/模型（不重新解析 selector、不自动换入口）；
		// 失败不改 sess 或磁盘、不产生新 run，由调用方保持旧会话/feed 不变。
		if err := b.boot.ValidateBindings(sess.FrozenRules.Roles, sessionBindingsOf(sess), sess.DefaultRole, b.instances); err != nil {
			return fmt.Errorf("workbench: 会话 %s 的绑定当前不可用，拒绝续聊: %w", target, err)
		}
	}
	payloadBytes, err := json.Marshal(engine.ContinuePayload{UserInput: text, Prompt: text, MemberID: member})
	if err != nil {
		return fmt.Errorf("workbench: 编码 session.continue payload 失败: %w", err)
	}
	res, err := b.submitEngineCommand(engine.Command{
		ID:        wbCommandID(engine.CmdContinue, target, ep.Version, payloadBytes),
		SessionID: target, Kind: engine.CmdContinue, Payload: payloadBytes,
	})
	if cerr := b.finishCommand("submit-input", res, err); cerr != nil {
		return cerr
	}
	b.mu.Lock()
	b.activeID = target
	b.mu.Unlock()
	return nil
}

// finishRun 实现 finish-run：仅用户显式请求结束当前 run，先取 fresh Engine 投影严格校验——
// SessionID 必须明确指定（拒绝猜测；M3 总会传）、Fields["runId"] 必须非空且该 run 存在并属于该会话、
// 必须是 sessionRun 选中的当前 run（防旧 run/切 run 竞态）、且 runFinishBlockedReason 为空；
// 任一不满足返回真实原因、零 Engine.Submit/零状态变化/不写 lastWarning。通过后编码
// FinishRunPayload 并提交 Engine CmdFinishRun（run.finish）；成功只依赖 Engine 投影刷新与持久化，
// 不本地伪造 Finished、不写盘、不调 Runner；Engine 侧拒绝（如竞态新步骤排队）原样保留原因。
func (b *Backend) finishRun(cmd ui.Command) error {
	ep := b.eng.Projection()
	target := strings.TrimSpace(cmd.SessionID)
	if target == "" {
		return errors.New("workbench: finish-run 必须明确指定 SessionID，拒绝猜测会话")
	}
	runID := strings.TrimSpace(cmd.Fields["runId"])
	if runID == "" {
		return fmt.Errorf("workbench: finish-run 缺少 runId（会话 %s），未提交 run.finish", target)
	}
	sess, ok := ep.Sessions[target]
	if !ok {
		return fmt.Errorf("workbench: 会话 %s 不存在，不能结束运行", target)
	}
	run, ok := ep.Runs[runID]
	if !ok {
		return fmt.Errorf("workbench: run %s 不存在（会话 %s），不能结束", runID, target)
	}
	if run.SessionID != target {
		return fmt.Errorf("workbench: run %s 不属于会话 %s（实际属于 %s），拒绝结束其它会话的运行", runID, target, run.SessionID)
	}
	current, ok := sessionRun(sess, ep.Runs)
	currentID := ""
	if ok {
		currentID = current.ID
	}
	if !ok || currentID != runID {
		currentDesc := currentID
		if currentDesc == "" {
			currentDesc = "无"
		}
		return fmt.Errorf("workbench: run %s 不是会话 %s 的当前 run（当前为 %s），当前 run 已变化，拒绝结束", runID, target, currentDesc)
	}
	if blocked := runFinishBlockedReason(run); blocked != "" {
		return fmt.Errorf("workbench: run %s 当前不可结束：%s，未提交 run.finish", runID, blocked)
	}
	payload, err := json.Marshal(engine.FinishRunPayload{RunID: runID})
	if err != nil {
		return fmt.Errorf("workbench: 编码 finish-run payload 失败: %w", err)
	}
	res, err := b.submitEngineCommand(engine.Command{
		ID:        wbCommandID(engine.CmdFinishRun, target, ep.Version, payload),
		SessionID: target,
		RunID:     runID,
		Kind:      engine.CmdFinishRun,
		Payload:   payload,
	})
	return b.finishCommand("finish-run", res, err)
}

// cancelRun 实现 cancel：Fields["runId"] 指定 run；缺省取活动会话当前 run；若显式给 SessionID 则校验
// run 属于该会话。只从当前 Engine 投影收集该 run 里 queued/running/cancelling 的真实步骤（按 StepOrder
// 稳定顺序）并逐个提交 step.cancel；无在飞步骤直接报错且不改状态；任一失败用 errors.Join 汇总，
// 不伪造停止、不触碰其它 run/session。
func (b *Backend) cancelRun(cmd ui.Command) error {
	ep := b.eng.Projection()
	explicitSession := strings.TrimSpace(cmd.SessionID)
	runID := strings.TrimSpace(cmd.Fields["runId"])
	target := explicitSession
	if target == "" && runID == "" {
		target = b.resolveTarget(ep, "")
	}

	var run engine.RunState
	if runID == "" {
		if target == "" {
			return fmt.Errorf("workbench: 当前没有活动会话，没有正在运行或排队的步骤可取消: %w", ui.ErrNoSession)
		}
		sess, ok := ep.Sessions[target]
		if !ok {
			return fmt.Errorf("workbench: 会话 %s 没有正在运行或排队的步骤可取消", target)
		}
		r, ok := sessionRun(sess, ep.Runs)
		if !ok {
			return fmt.Errorf("workbench: 会话 %s 当前没有 run，没有正在运行或排队的步骤可取消", target)
		}
		run = r
		runID = run.ID
	} else {
		r, ok := ep.Runs[runID]
		if !ok {
			return fmt.Errorf("workbench: run %s 不存在，没有正在运行或排队的步骤可取消", runID)
		}
		run = r
	}
	if explicitSession != "" && run.SessionID != explicitSession {
		return fmt.Errorf("workbench: run %s 不属于会话 %s（实际属于 %s），拒绝取消其它会话的步骤", runID, explicitSession, run.SessionID)
	}

	steps := make([]*engine.Step, 0)
	for _, id := range run.StepOrder {
		s := run.Steps[id]
		if s == nil {
			continue
		}
		switch s.Status {
		case engine.StepQueued, engine.StepRunning, engine.StepCancelling:
			steps = append(steps, s)
		}
	}
	if len(steps) == 0 {
		return fmt.Errorf("workbench: run %s 没有正在运行或排队的步骤可取消", runID)
	}

	var errs []error
	var warnings []string
	for _, s := range steps {
		payload, merr := json.Marshal(engine.CancelPayload{RunID: runID, StepID: s.ID})
		if merr != nil {
			errs = append(errs, fmt.Errorf("workbench: 编码 step %s 的取消 payload 失败: %w", s.ID, merr))
			continue
		}
		res, err := b.submitEngineCommand(engine.Command{
			ID:    wbCommandID(engine.CmdCancelStep, runID, ep.Version, payload),
			RunID: runID, MemberID: s.MemberID, Kind: engine.CmdCancelStep, Payload: payload,
		})
		if cerr := commandFailure("cancel step "+s.ID, res, err); cerr != nil {
			errs = append(errs, cerr)
			continue
		}
		warnings = append(warnings, res.Warnings...)
	}
	if len(errs) > 0 {
		if len(warnings) > 0 {
			b.recordWarnings(warnings)
		}
		return fmt.Errorf("workbench: 取消 run %s 的步骤未全部成功（已提交的取消不回滚）: %w", runID, errors.Join(errs...))
	}
	b.recordWarnings(warnings)
	return nil
}

// wbCommandID 生成确定性的 Engine 命令 ID：同一 kind/target/投影版本/关键 payload 重复计算得到同一
// ID（由 Engine 幂等账本去重），不同 payload 或状态版本得到不同 ID。hash 覆盖 kind 与 payload。
func wbCommandID(kind, target string, version uint64, payload []byte) string {
	h := sha256.New()
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write([]byte(target))
	h.Write([]byte{0})
	h.Write(payload)
	return fmt.Sprintf("wb-%s-%s-v%d-%s", kind, target, version, hex.EncodeToString(h.Sum(nil))[:16])
}

// submitEngineCommand 向 Engine 提交一条命令，并处理「已缓存失败的重复结果」：
// Engine.handleCommand 对非 ErrBadCommand/Conflict/FrozenLocked 的失败结果也会写入 ledger；同一确定性
// 命令 ID 之后再提交会直接返回缓存结果（Duplicate=true、Accepted=false、err=nil），若原样重试就永远被挡住。
// 因此仅在检测到这种「缓存失败」重放时，换一个全新的唯一 attempt ID（纳秒时间戳+进程内原子序号，避免
// 重启后复用旧 ledger ID）重新提交一次；成功（Accepted）的重复命令保持同 ID 的幂等语义，不换 ID、不重复
// 执行。只重试一次，仍失败则如实返回，由调用方报错（不循环）。
func (b *Backend) submitEngineCommand(cmd engine.Command) (engine.CommandResult, error) {
	res, err := b.eng.Submit(cmd)
	if err != nil || !res.Duplicate || res.Accepted {
		return res, err
	}
	retry := cmd
	retry.ID = fmt.Sprintf("%s-retry-%d-%d", cmd.ID, time.Now().UnixNano(), b.attemptSeq.Add(1))
	return b.eng.Submit(retry)
}

// commandFailure 把一次 Engine.Submit 的 error / Accepted=false 如实转成错误：error 用 %w 包装并附
// Status/Reason；Accepted=false 但无 error 时也明确报错（含 Status/Reason），绝不假装成功。
func commandFailure(label string, res engine.CommandResult, err error) error {
	if err != nil {
		if res.Status != "" || res.Reason != "" {
			return fmt.Errorf("workbench: %s 提交失败（status=%q reason=%q）: %w", label, res.Status, res.Reason, err)
		}
		return fmt.Errorf("workbench: %s 提交失败: %w", label, err)
	}
	if !res.Accepted {
		return fmt.Errorf("workbench: %s 未被 Engine 接受（status=%q reason=%q）", label, res.Status, res.Reason)
	}
	return nil
}

// finishCommand 检查统一提交结果：失败返回 error；成功把 res.Warnings 存入 lastWarning 供
// Projection.Notice 展示（不把成功变失败；本次成功无告警则清空旧的 lastWarning）。
func (b *Backend) finishCommand(label string, res engine.CommandResult, err error) error {
	if cerr := commandFailure(label, res, err); cerr != nil {
		return cerr
	}
	b.recordWarnings(res.Warnings)
	return nil
}

// recordWarnings 保存最近一次已接受命令的告警（空切片=清空）；错误不改写告警。
func (b *Backend) recordWarnings(warnings []string) {
	b.mu.Lock()
	if len(warnings) > 0 {
		b.lastWarning = strings.Join(warnings, "；")
	} else {
		b.lastWarning = ""
	}
	b.mu.Unlock()
}
