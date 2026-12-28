package workbench

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"coagents/internal/agent"
	"coagents/internal/agent/discovery"
	"coagents/internal/roles"
	"coagents/internal/ui"
)

// P7a 角色团队成员配置只经这两个本地命令写入/删除角色模板文件：
//   - set-role-members：Fields["role"]、["workspace"]、["scope"]（user|workspace|空=effective）、
//     ["members"]（JSON 数组 [{"localId","agent","model"}]）；
//   - restore-role-default：Fields["role"]、["workspace"]、["scope"]（空=effective）。
//
// 两者都不发送 Engine 命令、不改冻结会话/旧 run：只写/删 <globalDir>/roles/<id>.toml 或
// <workspace>/.coagents/roles/<id>.toml，保存后失效角色摘要缓存并让 Projection 重新 roles.LoadAll。
const (
	maxRoleMembers = 32

	roleNoGlobalDirReason = "workbench: 未配置全局角色目录（globalDir），不能读写用户级角色模板；请设置全局目录或选择 scope=workspace"

	maxCustomRoleNameRunes  = 200
	maxCustomRolePromptSize = 64 * 1024
	maxCustomRoleOwns       = 32
)

var (
	builtinRoleIDs = map[string]bool{
		roles.BuiltinAnalyst:  true,
		roles.BuiltinCoder:    true,
		roles.BuiltinReviewer: true,
	}
	// 成员局部 id 比 roles.ValidateTemplate 更严（跨平台分支/路径安全）：仅 ASCII 字母数字、_、-，
	// 首字符须为字母或数字，长度 1–32；保留用户输入的大小写，唯一性按大小写不敏感判断。
	roleMemberLocalIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)
	roleCustomIDPattern      = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

	roleTemplateCreateFields  = []string{"role", "workspace", "scope", "name", "prompt", "sandbox", "members", "schema", "owns"}
	roleTemplateUpdateFields  = []string{"role", "workspace", "scope", "name", "prompt", "sandbox", "members", "enabled", "schema", "owns"}
	roleTemplateDeleteFields  = []string{"role", "workspace", "scope"}
	builtinTemplateEditFields = []string{"role", "workspace", "scope", "name", "prompt", "enabled"}
)

// roleMemberInput 是 Fields["members"] 的单成员 JSON 形态。
type roleMemberInput struct {
	LocalID string `json:"localId"`
	Agent   string `json:"agent"`
	Model   string `json:"model"`
}

func validateBuiltinRoleID(role string) error {
	if builtinRoleIDs[role] {
		return nil
	}
	return fmt.Errorf("workbench: 仅支持内置角色 analyst/coder/reviewer，角色 %q 不支持", role)
}

func normalizeRoleScope(raw string) (string, error) {
	scope := strings.TrimSpace(raw)
	switch scope {
	case "", "user", "workspace":
		return scope, nil
	}
	return "", fmt.Errorf("workbench: scope %q 非法（仅支持 user|workspace|空=effective）", raw)
}

func userRoleOverridePath(globalDir, role string) string {
	return filepath.Join(globalDir, "roles", role+".toml")
}

func workspaceRoleOverridePath(workspaceDir, role string) string {
	return filepath.Join(workspaceDir, ".coagents", "roles", role+".toml")
}

// roleOverrideExists 区分「文件不存在」与真实 stat 错误：后者不能当成不存在而悄悄 no-op。
func roleOverrideExists(path string) (bool, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("workbench: 检查角色覆盖 %s 失败: %w", path, err)
	}
}

// knownWorkspaceDirs 返回当前已知的全部工作区目录：显式/曾打开列表、本地草稿 Dir 与 Engine 投影会话 Dir。
// 锁序：先取 Engine 投影（内部取 Engine 锁），再短暂持 b.mu 复制本地事实，不持 b.mu 调 Projection，
// 避免锁反转。清理空值、去重并排序，供 roleWorkspaceOpen 与跨工作区角色冲突检查共用。
func (b *Backend) knownWorkspaceDirs() []string {
	ep := b.eng.Projection()
	b.mu.Lock()
	raw := append([]string(nil), b.workspaces...)
	for _, d := range b.drafts {
		if d != nil {
			raw = append(raw, d.Dir)
		}
	}
	b.mu.Unlock()
	for _, s := range ep.Sessions {
		raw = append(raw, s.Dir)
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, p := range raw {
		clean := cleanOptionalDir(p)
		if clean == "" || seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
	}
	sort.Strings(out)
	return out
}

// roleWorkspaceOpen 判断 ws 是否属于当前已打开/已恢复的工作区：本地打开列表 b.workspaces、本地草稿
// （含已关闭草稿）的 Dir、以及当前 Engine 投影中任何会话（重启后由 loadFromDisk 恢复）的 Dir。P7a 的
// -backend engine 重启不传 WithWorkspaces，b.workspaces 为空但活动会话仍带着真实 Dir（M3 View.Workspace
// 与 RoleTemplates 也从该 Dir 加载），必须接受它作为「已打开工作区」；任意未知/未登记路径仍拒绝。
// 共用 knownWorkspaceDirs 的锁序（先 Engine Projection 后短暂 b.mu），避免锁反转。
func (b *Backend) roleWorkspaceOpen(ws string) bool {
	target := cleanOptionalDir(ws)
	if target == "" {
		return false
	}
	for _, known := range b.knownWorkspaceDirs() {
		if known == target {
			return true
		}
	}
	return false
}

// checkedRoleWorkspace 校验 Fields["workspace"]：非空时必须是当前已打开或已恢复会话的工作区
// （b.workspaces、本地草稿 Dir、Engine 投影中任何会话的 Dir；见 roleWorkspaceOpen），防止任意路径
// 写/删 .coagents/roles；scope=workspace 时 workspace 必填。
func (b *Backend) checkedRoleWorkspace(raw string, required bool) (string, error) {
	ws := cleanOptionalDir(raw)
	if ws == "" {
		if required {
			return "", errors.New("workbench: scope=workspace 需要已打开的工作区路径（workspace 不能为空）")
		}
		return "", nil
	}
	if !b.roleWorkspaceOpen(ws) {
		return "", fmt.Errorf("workbench: 工作区 %q 尚未打开（也不是当前已恢复会话的工作区），拒绝写入其角色模板；请先在工作台打开该工作区", ws)
	}
	return ws, nil
}

// parseRoleMembers 解析并做长度/JSON 形态校验；localId 白名单、实例与模型在 validateRoleMembersForSave。
func parseRoleMembers(raw string) ([]roleMemberInput, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("workbench: 角色成员 members 不能为空，至少需要 1 个成员")
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var inputs []roleMemberInput
	if err := dec.Decode(&inputs); err != nil {
		return nil, fmt.Errorf("workbench: 角色成员 members 不是合法 JSON 数组（仅支持 localId/agent/model）: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("workbench: 角色成员 members 必须是单个 JSON 数组")
	}
	if len(inputs) == 0 {
		return nil, errors.New("workbench: 角色成员至少需要 1 个成员（空列表会被回退为默认单成员，拒绝保存）")
	}
	if len(inputs) > maxRoleMembers {
		return nil, fmt.Errorf("workbench: 角色成员数量 %d 超过上限 %d，拒绝保存", len(inputs), maxRoleMembers)
	}
	return inputs, nil
}

// roleInstanceByID 在启动时的发现快照中按实例 ID 精确查找；重复 ID 不猜（与 driverboot 的
// selectInstance 同口径），返回区分「不存在」与「重复登记」的错误。
func (b *Backend) roleInstanceByID(id string) (discovery.Instance, error) {
	var found discovery.Instance
	n := 0
	for _, inst := range b.instances {
		if inst.ID == id {
			found = inst
			n++
		}
	}
	switch {
	case n == 0:
		return discovery.Instance{}, fmt.Errorf("实例不存在：%q（已登记 %d 个实例）", id, len(b.instances))
	case n > 1:
		return discovery.Instance{}, fmt.Errorf("实例 ID %q 重复登记（%d 个），拒绝猜测具体入口", id, n)
	}
	return found, nil
}

// validateRoleMembersForSave 按 §3.2 校验矩阵逐成员校验 localID/实例/状态/模型，并核对基于
// 当前生效模板的内置只读/可写角色约束（内置 sandbox 不可借保存成员绕过；自定义 sandbox 由调用方
// 在预检前显式替换）。返回带显式 agent/model 的 MemberDecl 列表（顺序与提交一致，大小写保留）。
func (b *Backend) validateRoleMembersForSave(role string, base roles.Template, inputs []roleMemberInput) ([]agent.MemberDecl, error) {
	switch role {
	case roles.BuiltinAnalyst, roles.BuiltinReviewer:
		if base.Decl.Sandbox != "read-only" {
			return nil, fmt.Errorf("workbench: 角色 %q 必须保持只读（sandbox=read-only），当前生效模板为 %q，拒绝保存成员", role, base.Decl.Sandbox)
		}
	case roles.BuiltinCoder:
		if base.Decl.Sandbox == "read-only" {
			return nil, fmt.Errorf("workbench: 角色 %q 必须为可写角色（sandbox 非 read-only），当前生效模板为 %q，拒绝保存成员", role, base.Decl.Sandbox)
		}
	}
	seen := make(map[string]string, len(inputs))
	decls := make([]agent.MemberDecl, 0, len(inputs))
	for i, in := range inputs {
		if !roleMemberLocalIDPattern.MatchString(in.LocalID) {
			return nil, fmt.Errorf("workbench: 成员[%d] 的 localId %q 非法（仅允许字母、数字、下划线与连字符，首字符须为字母或数字，最长 32 字符）", i, in.LocalID)
		}
		lower := strings.ToLower(in.LocalID)
		if prev, dup := seen[lower]; dup {
			return nil, fmt.Errorf("workbench: 成员局部 id %q 与 %q 重复（大小写不敏感）", in.LocalID, prev)
		}
		seen[lower] = in.LocalID
		if in.Agent == "" {
			return nil, fmt.Errorf("workbench: 成员 %q 的 agent 不能为空，必须显式选择可用实例", in.LocalID)
		}
		inst, err := b.roleInstanceByID(in.Agent)
		if err != nil {
			return nil, fmt.Errorf("workbench: 成员 %q 的%s", in.LocalID, err)
		}
		if inst.Status != agent.AgentAvailable {
			if reason := strings.TrimSpace(inst.StatusReason); reason != "" {
				return nil, fmt.Errorf("workbench: 成员 %q 的实例 %q 当前状态为 %s（%s），不可用；仅可选择 available 实例", in.LocalID, in.Agent, inst.Status, reason)
			}
			return nil, fmt.Errorf("workbench: 成员 %q 的实例 %q 当前状态为 %s，不可用；仅可选择 available 实例", in.LocalID, in.Agent, inst.Status)
		}
		if in.Model != "" {
			if !inst.Caps.ModelOverride {
				return nil, fmt.Errorf("workbench: 成员 %q 显式选择模型 %q，但实例 %q 不支持 Caps.ModelOverride，拒绝保存", in.LocalID, in.Model, in.Agent)
			}
			// 与 roles.checkInstancePolicy / driverboot.normalizeModelChoice 同口径：实例探测到模型目录时
			// 必须是列表内 ID；目录为空且 Caps.ModelOverride=true 时允许任意非空字符串（冻结并测试）。
			if len(inst.Models) > 0 && !roleModelKnown(inst.Models, in.Model) {
				return nil, fmt.Errorf("workbench: 成员 %q 的模型 %q 不在实例 %q 已探测模型列表中，拒绝悄悄回退默认", in.LocalID, in.Model, in.Agent)
			}
		}
		decls = append(decls, agent.MemberDecl{ID: in.LocalID, Agent: in.Agent, Model: in.Model})
	}
	return decls, nil
}

func roleModelKnown(models []agent.ModelInfo, id string) bool {
	for _, m := range models {
		if m.ID == id {
			return true
		}
	}
	return false
}

// preflightRoleTemplate 用与真实 session.start 同源的规则预检保存后的整组生效模板：
// 所有启用模板（编辑后的模板替换原模板；若被编辑角色当前停用，预检副本临时启用，真实启动仍会因停用
// 跳过它）冻结为角色，以被编辑角色首成员为默认成员生成整组绑定，再交给 driverboot.ResolveBindings
// （含证书/入口/PermissionModes/模型/sandbox）。失败不写模板。
//
// 与 buildStartPayload 对齐：仅在注入 driverboot（b.boot!=nil）时才在启动前做整组 ResolveBindings 预检；
// b.boot==nil 是 legacy/嵌入夹具路径（生产 OpenEngineApp 恒注入 boot），buildStartPayload 也不解析绑定，
// 且 roles.ValidateEntryBinding 不做空 selector 继承，对 normal builtin 空 agent 成员恒拒——因此此分支
// 跳过整组绑定预检。成员自身的 localId/实例状态/模型/Caps/sandbox 约束仍由 validateRoleMembersForSave
// 逐项校验，SaveOverride 仍做模板校验与 TOML round-trip；只是不承诺 legacy 路径的绑定可解析。
func (b *Backend) preflightRoleTemplate(all []roles.Template, next roles.Template, role, workspaceDir string) error {
	if b.boot == nil {
		return nil
	}
	enabled := make([]roles.Template, 0, len(all))
	for _, t := range all {
		if t.Decl.ID == role {
			t = next
			t.Decl.Disabled = false
		}
		if !t.Decl.Disabled {
			enabled = append(enabled, t)
		}
	}
	frozen, err := roles.Freeze(enabled...)
	if err != nil {
		return fmt.Errorf("workbench: 角色成员保存预检失败（未写入模板）: %w", err)
	}
	// 内置默认模板没有显式 [[member]]，Compile/Freeze 会按角色 ID 归一出隐式默认成员；更新模板的
	// 预检必须沿用同一默认成员，不能把“保留默认成员”误判为空成员列表。显式成员模板仍取首个成员。
	var defaultMember agent.MemberID
	for _, f := range frozen {
		if f.RoleID == role {
			defaultMember = f.Member
			break
		}
	}
	if defaultMember == "" {
		return errors.New("workbench: 角色成员保存预检失败：成员列表为空")
	}
	bindings := buildSessionBindings(frozen, defaultMember, workspaceDir, "", "")
	if _, err := b.boot.ResolveBindings(frozen, bindings, role, defaultMember, "", b.instances); err != nil {
		return fmt.Errorf("workbench: 角色成员保存预检失败（未写入模板）: %w", err)
	}
	return nil
}

// invalidateRoleCatalog 丢弃已缓存的全部角色摘要；保存/恢复后下一次 Projection 必定重新 roles.LoadAll。
func (b *Backend) invalidateRoleCatalog() {
	b.roleCacheMu.Lock()
	b.roleCache = map[string]roleCatalogCacheEntry{}
	b.roleCacheMu.Unlock()
}

// rejectUserScopeWorkspaceShadow 拒绝显式 user scope 但当前工作区已有同角色 workspace override 的保存：
// 工作区层优先会永久遮蔽用户覆盖，用户会误以为保存已生效；明确提示改用 workspace 或先恢复工作区覆盖。
// 供 set-role-members 与 update-builtin-role-template 共用，保持同一防护语义。
func (b *Backend) rejectUserScopeWorkspaceShadow(role, scope, ws string) error {
	if scope != "user" || ws == "" {
		return nil
	}
	wsPath := workspaceRoleOverridePath(ws, role)
	exists, err := roleOverrideExists(wsPath)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("workbench: 工作区覆盖优先：角色 %q 已有工作区覆盖（%s），用户级保存会被其遮蔽，拒绝保存；请选择 scope=workspace 或先恢复工作区覆盖", role, wsPath)
	}
	return nil
}

// setRoleMembers 实现 set-role-members：校验 → 同源预检 → 只写目标 scope 的角色模板 → 失效摘要缓存。
// 失败零副作用（不写任何文件、不调 Engine；旧覆盖字节不变）。
func (b *Backend) setRoleMembers(cmd ui.Command) error {
	role := strings.TrimSpace(cmd.Fields["role"])
	if err := validateBuiltinRoleID(role); err != nil {
		return err
	}
	scope, err := normalizeRoleScope(cmd.Fields["scope"])
	if err != nil {
		return err
	}
	inputs, err := parseRoleMembers(cmd.Fields["members"])
	if err != nil {
		return err
	}
	ws, err := b.checkedRoleWorkspace(cmd.Fields["workspace"], scope == "workspace")
	if err != nil {
		return err
	}
	if err := b.rejectUserScopeWorkspaceShadow(role, scope, ws); err != nil {
		return err
	}
	all, err := roles.LoadAll(b.globalDir, ws)
	if err != nil {
		return fmt.Errorf("workbench: 加载角色模板失败，未保存角色成员: %w", err)
	}
	var base roles.Template
	found := false
	for _, t := range all {
		if t.Decl.ID == role {
			base, found = t, true
			break
		}
	}
	if !found {
		return fmt.Errorf("workbench: 内置角色 %q 未出现在角色模板列表中，拒绝保存成员", role)
	}
	if scope == "" {
		// 空 scope=effective：有效覆盖来自工作区则写工作区（保留该工作区自定义 prompt/owns）；否则写用户级。
		if base.Source == "workspace" {
			scope = "workspace"
		} else {
			scope = "user"
		}
	}
	if scope == "user" && b.globalDir == "" {
		return errors.New(roleNoGlobalDirReason)
	}

	decls, err := b.validateRoleMembersForSave(role, base, inputs)
	if err != nil {
		return err
	}
	next := base
	next.Decl.Members = decls
	if err := b.preflightRoleTemplate(all, next, role, ws); err != nil {
		return err
	}
	if scope == "workspace" {
		err = roles.SaveWorkspaceOverride(ws, next)
	} else {
		err = roles.SaveOverride(b.globalDir, next)
	}
	if err != nil {
		return fmt.Errorf("workbench: 保存角色 %q 的成员失败（scope=%s）: %w", role, scope, err)
	}
	b.invalidateRoleCatalog()
	return nil
}

// updateBuiltinRoleTemplate 实现 update-builtin-role-template：只编辑内置 analyst/coder/reviewer 的
// Name/Prompt/启用停用（Enabled=false → Decl.Disabled=true），保留 Sandbox/Approval/Schema/Owns/
// Members/Description/ID 等其余字段。scope 空=effective 按当前生效 base.Source（workspace→workspace，
// 否则 user）；显式 user 遇到已有 workspace override 沿用 set-role-members 的遮蔽拒绝。
// 流程与其它角色写命令一致：校验 → 同源整组预检 → 目标层原子写 → 失效摘要缓存；失败零副作用。
func (b *Backend) updateBuiltinRoleTemplate(cmd ui.Command) error {
	if err := checkRoleTemplateFields("update-builtin-role-template", cmd.Fields, builtinTemplateEditFields); err != nil {
		return err
	}
	role := strings.TrimSpace(cmd.Fields["role"])
	if err := validateBuiltinRoleID(role); err != nil {
		return err
	}
	scope, err := normalizeRoleScope(cmd.Fields["scope"])
	if err != nil {
		return err
	}
	ws, err := b.checkedRoleWorkspace(cmd.Fields["workspace"], scope == "workspace")
	if err != nil {
		return err
	}
	name, prompt, err := parseRoleNamePromptFields(cmd.Fields)
	if err != nil {
		return err
	}
	enabledRaw := cmd.Fields["enabled"]
	if enabledRaw != "true" && enabledRaw != "false" {
		return fmt.Errorf("workbench: 内置角色 enabled 必须精确为 \"true\" 或 \"false\"，收到 %q", enabledRaw)
	}
	if err := b.rejectUserScopeWorkspaceShadow(role, scope, ws); err != nil {
		return err
	}

	all, err := roles.LoadAll(b.globalDir, ws)
	if err != nil {
		return fmt.Errorf("workbench: 加载现有角色模板失败，拒绝更新内置角色 %q: %w", role, err)
	}
	base, found := findRoleTemplateByID(all, role)
	if !found {
		return fmt.Errorf("workbench: 内置角色 %q 未出现在角色模板列表中，拒绝更新", role)
	}
	if scope == "" {
		// 空 scope=effective：有效覆盖来自工作区则写工作区，否则写用户级（无覆盖即 builtin → user）。
		if base.Source == "workspace" {
			scope = "workspace"
		} else {
			scope = "user"
		}
	}
	if scope == "user" && b.globalDir == "" {
		return errors.New(roleNoGlobalDirReason)
	}

	next := base
	next.Decl.Name = name
	next.Decl.Prompt = prompt
	next.Decl.Disabled = enabledRaw == "false"
	if err := b.preflightRoleTemplate(all, next, role, ws); err != nil {
		return fmt.Errorf("workbench: 编辑内置角色 %q 模板预检失败（未写入模板）: %w", role, err)
	}
	if scope == "workspace" {
		err = roles.SaveWorkspaceOverride(ws, next)
	} else {
		err = roles.SaveOverride(b.globalDir, next)
	}
	if err != nil {
		return fmt.Errorf("workbench: 更新内置角色 %q 模板失败（scope=%s）: %w", role, scope, err)
	}
	b.invalidateRoleCatalog()
	return nil
}

// updateRoleTemplate 实现 update-role-template：只编辑当前生效来源恰为目标 scope 的既有自定义模板。
// 保留 ID/来源层/Approval/Description 等高级字段，替换 Name/Prompt/Sandbox/Members；可选 enabled、
// schema、owns 缺省时保留 base 对应值（兼容旧 7/8 字段调用），显式时严格校验后替换；Approval 永不改。
// 复用 create 的内容与成员校验、整组预检和原子写；boot==nil 时预检直接返回，因此 owns 路径等模板
// 校验由显式 roles.ValidateTemplate(next) 兜底。所有失败都发生在写目标文件/失效缓存前。
func (b *Backend) updateRoleTemplate(cmd ui.Command) error {
	if err := checkRoleTemplateFields("update-role-template", cmd.Fields, roleTemplateUpdateFields); err != nil {
		return err
	}
	role := strings.TrimSpace(cmd.Fields["role"])
	if err := validateCustomRoleID(role); err != nil {
		return err
	}
	scope, err := normalizeExplicitRoleScope(cmd.Fields["scope"])
	if err != nil {
		return err
	}
	ws, err := b.checkedRoleWorkspace(cmd.Fields["workspace"], scope == "workspace")
	if err != nil {
		return err
	}
	name, prompt, sandbox, inputs, err := parseCustomRoleContentFields(cmd.Fields)
	if err != nil {
		return err
	}
	enabledRaw, hasEnabled := cmd.Fields["enabled"]
	if hasEnabled && enabledRaw != "true" && enabledRaw != "false" {
		return fmt.Errorf("workbench: 自定义角色 enabled 必须精确为 \"true\" 或 \"false\"，收到 %q", enabledRaw)
	}
	schema, hasSchema, err := parseCustomRoleSchemaField(cmd.Fields)
	if err != nil {
		return fmt.Errorf("workbench: 编辑自定义角色 %q 的 schema 校验失败（未写入模板）: %w", role, err)
	}
	owns, hasOwns, err := parseCustomRoleOwnsField(cmd.Fields)
	if err != nil {
		return fmt.Errorf("workbench: 编辑自定义角色 %q 的 owns 校验失败（未写入模板）: %w", role, err)
	}
	if scope == "user" && b.globalDir == "" {
		return errors.New(roleNoGlobalDirReason)
	}

	all, err := roles.LoadAll(b.globalDir, ws)
	if err != nil {
		return fmt.Errorf("workbench: 加载现有角色模板失败，拒绝更新 %q: %w", role, err)
	}
	base, found := findRoleTemplateByID(all, role)
	if !found {
		return fmt.Errorf("workbench: 目标层不存在自定义角色 %q（scope=%s），拒绝更新", role, scope)
	}
	if builtinRoleIDs[base.Decl.ID] || base.Source == "builtin" {
		return roleScopeMismatchError(role, scope, "builtin")
	}
	if base.Source != scope {
		return roleScopeMismatchError(role, scope, base.Source)
	}
	conflicts, err := b.roleIDOutsideTargetFiles(role, ws, scope)
	if err != nil {
		return err
	}
	if len(conflicts) > 0 {
		return roleLayerConflictError("更新", role, conflicts)
	}

	next := base
	next.Decl.Name = name
	next.Decl.Prompt = prompt
	next.Decl.Sandbox = sandbox
	if hasEnabled {
		next.Decl.Disabled = enabledRaw == "false"
	}
	if hasSchema {
		next.Decl.Schema = schema
	}
	if hasOwns {
		next.Decl.Owns = append([]string(nil), owns...)
	}
	decls, err := b.validateRoleMembersForSave(role, base, inputs)
	if err != nil {
		return err
	}
	next.Decl.Members = decls
	if err := roles.ValidateTemplate(next); err != nil {
		return fmt.Errorf("workbench: 编辑自定义角色 %q 高级字段校验失败（未写入模板）: %w", role, err)
	}
	if err := b.preflightRoleTemplate(all, next, role, ws); err != nil {
		return fmt.Errorf("workbench: 编辑自定义角色 %q 预检失败（未写入模板）: %w", role, err)
	}

	if scope == "workspace" {
		err = roles.SaveWorkspaceOverride(ws, next)
	} else {
		err = roles.SaveOverride(b.globalDir, next)
	}
	if err != nil {
		return fmt.Errorf("workbench: 更新自定义角色 %q 失败（scope=%s）: %w", role, scope, err)
	}
	b.invalidateRoleCatalog()
	return nil
}

// deleteRoleTemplate 实现 delete-role-template：仅删除当前生效来源恰为目标 scope 的既有自定义模板文件。
// 内置/不存在/错 scope/跨层或其它已知工作区同名冲突均拒绝；成功后只失效摘要缓存，下一次 Projection
// 重新 LoadAll 使角色从 RoleTemplates/RoleOptions 消失。不调 Engine、不改 draft 或冻结会话/旧 run。
func (b *Backend) deleteRoleTemplate(cmd ui.Command) error {
	if err := checkRoleTemplateFields("delete-role-template", cmd.Fields, roleTemplateDeleteFields); err != nil {
		return err
	}
	role := strings.TrimSpace(cmd.Fields["role"])
	if err := validateCustomRoleID(role); err != nil {
		return err
	}
	scope, err := normalizeExplicitRoleScope(cmd.Fields["scope"])
	if err != nil {
		return err
	}
	ws, err := b.checkedRoleWorkspace(cmd.Fields["workspace"], scope == "workspace")
	if err != nil {
		return err
	}
	if scope == "user" && b.globalDir == "" {
		return errors.New(roleNoGlobalDirReason)
	}

	all, err := roles.LoadAll(b.globalDir, ws)
	if err != nil {
		return fmt.Errorf("workbench: 加载现有角色模板失败，拒绝删除 %q: %w", role, err)
	}
	base, found := findRoleTemplateByID(all, role)
	if !found {
		return fmt.Errorf("workbench: 目标层不存在自定义角色 %q（scope=%s），拒绝删除", role, scope)
	}
	if builtinRoleIDs[base.Decl.ID] || base.Source == "builtin" {
		return roleScopeMismatchError(role, scope, "builtin")
	}
	if base.Source != scope {
		return roleScopeMismatchError(role, scope, base.Source)
	}
	conflicts, err := b.roleIDOutsideTargetFiles(role, ws, scope)
	if err != nil {
		return err
	}
	if len(conflicts) > 0 {
		return roleLayerConflictError("删除", role, conflicts)
	}

	if scope == "workspace" {
		err = roles.RestoreWorkspaceDefault(ws, role)
	} else {
		err = roles.RestoreDefault(b.globalDir, role)
	}
	if err != nil {
		return fmt.Errorf("workbench: 删除自定义角色 %q 失败（scope=%s）: %w", role, scope, err)
	}
	b.invalidateRoleCatalog()
	return nil
}

// restoreRoleDefault 实现 restore-role-default：只删目标 scope 的覆盖文件，不触碰其它 scope；
// 空 scope=effective 按「工作区覆盖存在 → 删工作区；否则用户覆盖存在 → 删用户；否则 builtin no-op」。
// 删除后按 workspace>user>builtin 重新生效（可能露出用户覆盖），由下一次 Projection 真实反映。
func (b *Backend) restoreRoleDefault(cmd ui.Command) error {
	role := strings.TrimSpace(cmd.Fields["role"])
	if err := validateBuiltinRoleID(role); err != nil {
		return err
	}
	scope, err := normalizeRoleScope(cmd.Fields["scope"])
	if err != nil {
		return err
	}
	ws, err := b.checkedRoleWorkspace(cmd.Fields["workspace"], scope == "workspace")
	if err != nil {
		return err
	}
	target := scope
	if target == "" {
		if ws != "" {
			exists, err := roleOverrideExists(workspaceRoleOverridePath(ws, role))
			if err != nil {
				return err
			}
			if exists {
				target = "workspace"
			}
		}
		if target == "" && b.globalDir != "" {
			exists, err := roleOverrideExists(userRoleOverridePath(b.globalDir, role))
			if err != nil {
				return err
			}
			if exists {
				target = "user"
			}
		}
		if target == "" {
			return nil // 当前角色为内置默认：无覆盖可删，no-op 成功。
		}
	}
	switch target {
	case "workspace":
		if err := roles.RestoreWorkspaceDefault(ws, role); err != nil {
			return fmt.Errorf("workbench: 恢复角色 %q 的工作区默认失败: %w", role, err)
		}
	case "user":
		if b.globalDir == "" {
			return errors.New(roleNoGlobalDirReason)
		}
		if err := roles.RestoreDefault(b.globalDir, role); err != nil {
			return fmt.Errorf("workbench: 恢复角色 %q 的用户级默认失败: %w", role, err)
		}
	}
	b.invalidateRoleCatalog()
	return nil
}

// roleIDTakenByAnyLayer 在发起创建前同时检查生效模板列表和磁盘两侧角色目录，按大小写不敏感
// 比较 ID，避免覆盖内置/已有角色或在 user/workspace 两层制造同 ID 遮蔽。只读、无副作用。
func (b *Backend) roleIDTakenByAnyLayer(all []roles.Template, role, ws, scope string) (bool, error) {
	if builtinRoleIDs[role] {
		return true, nil
	}
	for _, t := range all {
		if strings.EqualFold(t.Decl.ID, role) {
			return true, nil
		}
	}
	dirs := make([]string, 0, 2)
	if b.globalDir != "" {
		dirs = append(dirs, filepath.Join(b.globalDir, "roles"))
	}
	workspaces := make([]string, 0, 2)
	if ws != "" {
		workspaces = append(workspaces, ws)
	}
	if scope == "user" {
		// 用户级角色在所有工作区生效；只要任一已知工作区（包括仅由本地草稿或恢复会话知道的目录）
		// 已有同 ID 工作区角色，创建后就会在该工作区制造遮蔽，因此一并检查（只读，不改其它工作区）。
		seen := make(map[string]bool, len(workspaces)+1)
		for _, existing := range workspaces {
			seen[existing] = true
		}
		for _, other := range b.knownWorkspaceDirs() {
			if other != "" && !seen[other] {
				seen[other] = true
				workspaces = append(workspaces, other)
			}
		}
	}
	for _, other := range workspaces {
		dirs = append(dirs, filepath.Join(other, ".coagents", "roles"))
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("workbench: 检查角色目录 %s 失败: %w", dir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".toml") {
				continue
			}
			id := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
			if strings.EqualFold(id, role) {
				return true, nil
			}
		}
	}
	return false, nil
}

// checkRoleTemplateFields 统一拒绝命令 Fields 的未知键：自定义角色 create/update/delete 只接受各自
// 白名单（create 9 字段，schema/owns 可选、不接受 enabled；update 10 字段，enabled/schema/owns 可选），
// 不能夹带 approval/description/disabled/ID 等字段绕过身份或高级字段保留规则。
func checkRoleTemplateFields(command string, fields map[string]string, allowed []string) error {
	allowedSet := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		allowedSet[k] = true
	}
	var unknown []string
	for k := range fields {
		if !allowedSet[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("workbench: %s 含未知字段 %q（仅允许 %s）", command, strings.Join(unknown, ","), strings.Join(allowed, "/"))
	}
	return nil
}

// validateCustomRoleID 校验自定义角色 ID 正则并拒绝内置保留名。ID 是小写、路径安全段，避免角色命令
// 写到用户/工作区角色目录之外，也不允许把内置 analyst/coder/reviewer 当自定义模板操作。
func validateCustomRoleID(role string) error {
	if !roleCustomIDPattern.MatchString(role) {
		return fmt.Errorf("workbench: 自定义角色 ID %q 非法（须为小写字母开头，仅小写字母、数字、_、-，最长 32 字符）", role)
	}
	if builtinRoleIDs[role] {
		return fmt.Errorf("workbench: 角色 ID %q 为内置角色保留名，不能新建、编辑或删除内置角色（内置角色请走成员编辑/恢复默认）", role)
	}
	return nil
}

// normalizeExplicitRoleScope 供自定义角色写命令校验显式作用域；不接受空值/effective，也不做 scope 迁移。
func normalizeExplicitRoleScope(raw string) (string, error) {
	scope := strings.TrimSpace(raw)
	if scope != "user" && scope != "workspace" {
		return "", fmt.Errorf("workbench: 自定义角色 scope 必须显式指定 user 或 workspace（不支持空=effective），收到 %q", raw)
	}
	return scope, nil
}

// parseRoleNamePromptFields 是自定义角色 save/update 与内置角色模板编辑共用的 name/prompt 校验：
// name 去首尾空白非空有效 UTF-8 ≤200 runes；prompt 保留原文（仅校验去空白后非空）有效 UTF-8 ≤64KiB。
func parseRoleNamePromptFields(fields map[string]string) (name, prompt string, err error) {
	name = strings.TrimSpace(fields["name"])
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxCustomRoleNameRunes {
		return "", "", fmt.Errorf("workbench: 角色名称必须为非空有效 UTF-8 文本且不超过 %d 个字符", maxCustomRoleNameRunes)
	}
	prompt = fields["prompt"]
	if strings.TrimSpace(prompt) == "" || !utf8.ValidString(prompt) || len(prompt) > maxCustomRolePromptSize {
		return "", "", fmt.Errorf("workbench: 角色 prompt 必须为非空有效 UTF-8 文本且不超过 %d 字节", maxCustomRolePromptSize)
	}
	return name, prompt, nil
}

// parseCustomRoleContentFields 提取并校验 name/prompt/sandbox/members，供 save/update 共用同一套规则，
// 避免新建与编辑校验漂移。name/prompt 规则与内置角色模板编辑共享 parseRoleNamePromptFields。
func parseCustomRoleContentFields(fields map[string]string) (name, prompt, sandbox string, inputs []roleMemberInput, err error) {
	name, prompt, err = parseRoleNamePromptFields(fields)
	if err != nil {
		return "", "", "", nil, err
	}
	sandbox = strings.TrimSpace(fields["sandbox"])
	switch sandbox {
	case "read-only", "workspace-write":
	default:
		return "", "", "", nil, fmt.Errorf("workbench: 自定义角色 sandbox 仅支持 read-only 或 workspace-write，收到 %q", fields["sandbox"])
	}
	inputs, err = parseRoleMembers(fields["members"])
	if err != nil {
		return "", "", "", nil, err
	}
	return name, prompt, sandbox, inputs, nil
}

// parseCustomRoleSchemaField 解析 update-role-template 的可选 schema：键缺失保持 base；
// 存在时只接受精确的内置 schema 名（显式空串不接受；文件里历史 "" 由 base 保留，不由显式输入引入）。
func parseCustomRoleSchemaField(fields map[string]string) (string, bool, error) {
	raw, ok := fields["schema"]
	if !ok {
		return "", false, nil
	}
	switch raw {
	case "none", "review", "verdict", "questions", "plan":
		return raw, true, nil
	default:
		return "", false, fmt.Errorf("workbench: 自定义角色 schema %q 非法（仅支持精确 none|review|verdict|questions|plan）", raw)
	}
}

// parseCustomRoleOwnsField 解析 update-role-template 的可选 owns：键缺失保持 base；存在时必须为
// 单个合法 JSON 字符串数组（先要求 trim 后以 "[" 开头，再严格逐项要求 JSON 字符串，拒绝 null/对象/
// 数字/尾随内容/非字符串元素），允许 [] 清空；路径合法性由后续 roles.ValidateTemplate(next) 校验。
func parseCustomRoleOwnsField(fields map[string]string) ([]string, bool, error) {
	raw, ok := fields["owns"]
	if !ok {
		return nil, false, nil
	}
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "[") {
		return nil, false, fmt.Errorf("workbench: 自定义角色 owns 必须为单个 JSON 字符串数组，收到 %q", raw)
	}
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil, false, fmt.Errorf("workbench: 自定义角色 owns 必须为单个合法 JSON 字符串数组（不支持尾随内容或非字符串元素）: %w", err)
	}
	if len(items) > maxCustomRoleOwns {
		return nil, false, fmt.Errorf("workbench: 自定义角色 owns 最多允许 %d 项（收到 %d 项）", maxCustomRoleOwns, len(items))
	}
	owns := make([]string, 0, len(items))
	for i, item := range items {
		if !strings.HasPrefix(strings.TrimSpace(string(item)), "\"") {
			return nil, false, fmt.Errorf("workbench: 自定义角色 owns[%d] 必须为 JSON 字符串", i)
		}
		var own string
		if err := json.Unmarshal(item, &own); err != nil {
			return nil, false, fmt.Errorf("workbench: 自定义角色 owns[%d] 必须为合法 JSON 字符串: %w", i, err)
		}
		owns = append(owns, own)
	}
	return owns, true, nil
}

// findRoleTemplateByID 在已解析的生效模板列表中定位 ID；调用方用 LoadAll 结果检查来源与高级字段。
func findRoleTemplateByID(all []roles.Template, role string) (roles.Template, bool) {
	for _, t := range all {
		if t.Decl.ID == role {
			return t, true
		}
	}
	return roles.Template{}, false
}

// sameExistingRoleFile 区分“目标文件本身”和同名其它文件：Windows 路径大小写不敏感时 os.SameFile
// 能识别为同一文件；大小写敏感平台上的两个独立文件仍会被当作冲突，不静默漏检。
func sameExistingRoleFile(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}

// roleIDOutsideTargetFiles 扫描可能遮蔽目标层的角色文件，返回除目标文件本身外所有同 ID（大小写不敏感）
// 的 .toml 路径：
//   - scope=user：用户级角色在所有工作区生效，检查 global 用户层 + 所有已知工作区（含恢复会话/本地草稿）
//   - 显式目标 ws，拒绝 legacy user↔workspace 跨层/跨工作区遮蔽；
//   - scope=workspace：工作区角色只对目标 ws 生效，其它工作区同名 workspace 角色互不影响，因此只检查
//     global 用户层（防删除后露出 user 同 ID 或 user 覆盖遮蔽）与目标 ws 自身目录（排除目标文件）。
//
// update/delete 用它拒绝会改变生效来源或露出另一层角色的 legacy 遮蔽：不静默修改被遮蔽文件、不删其它层。
func (b *Backend) roleIDOutsideTargetFiles(role, ws, scope string) ([]string, error) {
	target := userRoleOverridePath(b.globalDir, role)
	if scope == "workspace" {
		target = workspaceRoleOverridePath(ws, role)
	}
	dirs := make([]string, 0, 2)
	if b.globalDir != "" {
		dirs = append(dirs, filepath.Join(b.globalDir, "roles"))
	}
	if scope == "user" {
		workspaces := append([]string(nil), b.knownWorkspaceDirs()...)
		if ws != "" {
			workspaces = append(workspaces, ws)
		}
		seenWS := make(map[string]bool, len(workspaces))
		for _, work := range workspaces {
			clean := cleanOptionalDir(work)
			if clean == "" || seenWS[clean] {
				continue
			}
			seenWS[clean] = true
			dirs = append(dirs, filepath.Join(clean, ".coagents", "roles"))
		}
	} else if ws != "" {
		dirs = append(dirs, filepath.Join(cleanOptionalDir(ws), ".coagents", "roles"))
	}
	var conflicts []string
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("workbench: 检查角色目录 %s 失败: %w", dir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".toml") {
				continue
			}
			id := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
			if !strings.EqualFold(id, role) {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			if sameExistingRoleFile(path, target) {
				continue
			}
			conflicts = append(conflicts, path)
		}
	}
	sort.Strings(conflicts)
	return conflicts, nil
}

// roleScopeMismatchError 说明 update/delete 目标层与当前生效来源不一致；不提供自动 scope 迁移或
// 代删另一层文件，避免把遮蔽修复变成静默跨层改写。
func roleScopeMismatchError(role, scope, actualSource string) error {
	if actualSource == "builtin" {
		return fmt.Errorf("workbench: 角色 %q 是内置角色（无自定义模板），不支持自定义角色编辑/删除，内置角色请走成员编辑或恢复默认", role)
	}
	return fmt.Errorf("workbench: 角色 %q 当前生效来源为 %s，不属于目标 scope=%s（该层不存在自定义模板或被另一层覆盖），拒绝操作；不支持 scope 迁移；若同 ID 存在跨层/跨工作区重复文件请手工清理后再试", role, actualSource, scope)
}

// roleLayerConflictError 把 legacy 同名文件列表拼成可操作的拒绝原因。
func roleLayerConflictError(command, role string, conflicts []string) error {
	return fmt.Errorf("workbench: 角色 ID %q 还存在于其它层或其它已知工作区（%s），存在 legacy 跨层遮蔽风险，拒绝%s；请手工清理重复文件后再试", role, strings.Join(conflicts, ", "), command)
}

// saveRoleTemplate 实现 create-only 的 save-role-template：只创建 enabled 自定义角色，
// 绝不覆盖内置角色、已有自定义角色或跨层同 ID 文件。Fields 为 9 个：
// role/workspace/scope/name/prompt/sandbox/members 加可选 schema/owns；缺省 schema=none、
// owns=[]，approval 恒 never。不接受 enabled（创建恒启用）及 approval/description/disabled 等。
// 所有校验与同源预检都在落盘前完成；失败零副作用（不写文件/不调 Engine/不失效或污染缓存）。
func (b *Backend) saveRoleTemplate(cmd ui.Command) error {
	if err := checkRoleTemplateFields("save-role-template", cmd.Fields, roleTemplateCreateFields); err != nil {
		return err
	}

	role := strings.TrimSpace(cmd.Fields["role"])
	if err := validateCustomRoleID(role); err != nil {
		return err
	}
	scope, err := normalizeExplicitRoleScope(cmd.Fields["scope"])
	if err != nil {
		return err
	}
	ws, err := b.checkedRoleWorkspace(cmd.Fields["workspace"], scope == "workspace")
	if err != nil {
		return err
	}
	name, prompt, sandbox, inputs, err := parseCustomRoleContentFields(cmd.Fields)
	if err != nil {
		return err
	}
	schemaValue, hasSchema, err := parseCustomRoleSchemaField(cmd.Fields)
	if err != nil {
		return fmt.Errorf("workbench: 新建自定义角色 %q 的 schema 校验失败（未写入模板）: %w", role, err)
	}
	if !hasSchema {
		schemaValue = "none"
	}
	owns, _, err := parseCustomRoleOwnsField(cmd.Fields)
	if err != nil {
		return fmt.Errorf("workbench: 新建自定义角色 %q 的 owns 校验失败（未写入模板）: %w", role, err)
	}
	if scope == "user" && b.globalDir == "" {
		return errors.New(roleNoGlobalDirReason)
	}

	all, err := roles.LoadAll(b.globalDir, ws)
	if err != nil {
		return fmt.Errorf("workbench: 加载现有角色模板失败，拒绝创建 %q: %w", role, err)
	}
	taken, err := b.roleIDTakenByAnyLayer(all, role, ws, scope)
	if err != nil {
		return err
	}
	if taken {
		return fmt.Errorf("workbench: 角色 ID %q 已被内置角色或在 user/workspace 任一作用域占用，拒绝重复创建/跨层遮蔽", role)
	}

	next := roles.Template{Decl: agent.RoleDecl{
		ID: role, Name: name, Sandbox: sandbox, Approval: "never", Schema: schemaValue, Prompt: prompt,
		Owns: append([]string(nil), owns...),
	}}
	decls, err := b.validateRoleMembersForSave(role, next, inputs)
	if err != nil {
		return err
	}
	next.Decl.Members = decls
	if err := roles.ValidateTemplate(next); err != nil {
		return fmt.Errorf("workbench: 新建自定义角色 %q 高级字段校验失败（未写入模板）: %w", role, err)
	}
	preflightAll := append(append([]roles.Template(nil), all...), next)
	if err := b.preflightRoleTemplate(preflightAll, next, role, ws); err != nil {
		return fmt.Errorf("workbench: 新建自定义角色 %q 预检失败（未写入模板）: %w", role, err)
	}

	if scope == "workspace" {
		err = roles.SaveWorkspaceOverride(ws, next)
	} else {
		err = roles.SaveOverride(b.globalDir, next)
	}
	if err != nil {
		return fmt.Errorf("workbench: 创建自定义角色 %q 失败（scope=%s）: %w", role, scope, err)
	}
	b.invalidateRoleCatalog()
	return nil
}
