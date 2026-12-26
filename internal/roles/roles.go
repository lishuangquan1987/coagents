// Package roles loads, overrides, validates and freezes role templates.
package roles

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"coagents/internal/agent"
	"coagents/internal/verdict"
)

// Builtin role identifiers.
const (
	BuiltinAnalyst  = "analyst"
	BuiltinCoder    = "coder"
	BuiltinReviewer = "reviewer"
)

var builtinOrder = []string{BuiltinAnalyst, BuiltinCoder, BuiltinReviewer}

// Member is one normalized role member with its canonical global ID.
type Member struct {
	LocalID  string
	MemberID agent.MemberID
	AgentID  string
	Model    agent.ModelChoice
}

// Template is a value snapshot of a role template with its source and override state.
// All Load/Builtins/Parse results are freshly decoded copies; callers mutating them
// never affect subsequent reads or previously compiled snapshots.
type Template struct {
	Decl     agent.RoleDecl
	Modified bool
	Source   string // "builtin" | "user" | "workspace"
	Members  []Member
}

// Instance describes a configured agent entry available for binding checks.
type Instance struct {
	ID     string
	Status agent.AgentStatus
	Caps   agent.Caps
	Models []agent.ModelInfo
}

var allowedSchemaNames = map[string]bool{
	"": true, "none": true, "review": true, "verdict": true, "questions": true, "plan": true,
}

// Parse parses a role TOML document into a validated, normalized template snapshot.
func Parse(data []byte) (Template, error) {
	doc, err := parseTOML(string(data))
	if err != nil {
		return Template{}, err
	}
	allowed := map[string]bool{
		"id": true, "name": true, "description": true, "sandbox": true, "approval": true,
		"agent": true, "model": true, "schema": true, "prompt": true, "owns": true,
		"disabled": true,
	}
	for k := range doc.root {
		if !allowed[k] {
			return Template{}, fmt.Errorf("toml: 未知键 %q", k)
		}
	}
	str := func(k string) (string, error) {
		v, ok := doc.root[k]
		if !ok {
			return "", nil
		}
		s, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("toml: 键 %s 必须是字符串", k)
		}
		return s, nil
	}
	var decl agent.RoleDecl
	if decl.ID, err = str("id"); err != nil {
		return Template{}, err
	}
	if decl.Name, err = str("name"); err != nil {
		return Template{}, err
	}
	if decl.Description, err = str("description"); err != nil {
		return Template{}, err
	}
	if decl.Sandbox, err = str("sandbox"); err != nil {
		return Template{}, err
	}
	if decl.Approval, err = str("approval"); err != nil {
		return Template{}, err
	}
	if decl.Agent, err = str("agent"); err != nil {
		return Template{}, err
	}
	if decl.Model, err = str("model"); err != nil {
		return Template{}, err
	}
	if decl.Schema, err = str("schema"); err != nil {
		return Template{}, err
	}
	if decl.Prompt, err = str("prompt"); err != nil {
		return Template{}, err
	}
	if v, ok := doc.root["owns"]; ok {
		arr, ok := v.([]string)
		if !ok {
			return Template{}, errors.New("toml: owns 必须是字符串数组")
		}
		decl.Owns = append([]string(nil), arr...)
	}
	if v, ok := doc.root["disabled"]; ok {
		b, ok := v.(bool)
		if !ok {
			return Template{}, errors.New("toml: disabled 必须是布尔值 true/false")
		}
		decl.Disabled = b
	}

	decl.Members = nil
	for i, m := range doc.members {
		for k, v := range m {
			if k != "id" && k != "agent" && k != "model" {
				return Template{}, fmt.Errorf("toml: [[member]] 第 %d 项含未知键 %q", i+1, k)
			}
			if _, ok := v.(string); !ok {
				return Template{}, fmt.Errorf("toml: member.%s 必须是字符串", k)
			}
		}
		id, _ := m["id"].(string)
		ag, _ := m["agent"].(string)
		md, _ := m["model"].(string)
		decl.Members = append(decl.Members, agent.MemberDecl{ID: id, Agent: ag, Model: md})
	}

	if decl.Name == "" {
		decl.Name = decl.ID
	}
	tpl := Template{Decl: decl, Source: "builtin"}
	tpl.Members, err = normalizeMembers(tpl.Decl)
	if err != nil {
		return Template{}, err
	}
	if err := ValidateTemplate(tpl); err != nil {
		return Template{}, err
	}
	return tpl, nil
}

// Builtins returns fresh copies of all embedded builtin templates.
func Builtins() ([]Template, error) {
	out := make([]Template, 0, len(builtinOrder))
	for _, id := range builtinOrder {
		tpl, err := Builtin(id)
		if err != nil {
			return nil, err
		}
		out = append(out, tpl)
	}
	return out, nil
}

// Builtin returns a fresh copy of one embedded builtin default template.
func Builtin(id string) (Template, error) {
	data, err := builtinFS.ReadFile("builtin/" + id + ".toml")
	if err != nil {
		return Template{}, fmt.Errorf("内置角色 %q 不存在: %w", id, err)
	}
	tpl, err := Parse(data)
	if err != nil {
		return Template{}, fmt.Errorf("解析内置角色 %s: %w", id, err)
	}
	tpl.Source = "builtin"
	tpl.Modified = false
	return tpl, nil
}

// Load resolves a role by workspace override > user override > builtin precedence.
// userDir is the global ~/.coagents directory; workspaceDir is the repository root
// (workspace overrides live in <workspaceDir>/.coagents/roles/<id>.toml).
func Load(id, userDir, workspaceDir string) (Template, error) {
	if err := validateSegmentID("role", id); err != nil {
		return Template{}, err
	}
	type candidate struct {
		path string
		src  string
	}
	var candidates []candidate
	if workspaceDir != "" {
		candidates = append(candidates, candidate{filepath.Join(workspaceDir, ".coagents", "roles", id+".toml"), "workspace"})
	}
	if userDir != "" {
		candidates = append(candidates, candidate{filepath.Join(userDir, "roles", id+".toml"), "user"})
	}
	for _, c := range candidates {
		data, err := os.ReadFile(c.path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return Template{}, fmt.Errorf("读取角色覆盖 %s: %w", c.path, err)
		}
		tpl, err := Parse(data)
		if err != nil {
			return Template{}, fmt.Errorf("解析角色覆盖 %s: %w", c.path, err)
		}
		if tpl.Decl.ID != id {
			return Template{}, fmt.Errorf("覆盖文件 %s 声明 id=%q 与文件名 %q 不一致", c.path, tpl.Decl.ID, id)
		}
		tpl.Source = c.src
		tpl.Modified = true
		return tpl, nil
	}
	return Builtin(id)
}

// LoadAll lists builtin and custom role templates with overrides applied.
// Builtin order is analyst, coder, reviewer, followed by sorted custom role IDs.
func LoadAll(userDir, workspaceDir string) ([]Template, error) {
	ids := map[string]bool{}
	for _, id := range builtinOrder {
		ids[id] = true
	}
	dirs := []string{}
	if workspaceDir != "" {
		dirs = append(dirs, filepath.Join(workspaceDir, ".coagents", "roles"))
	}
	if userDir != "" {
		dirs = append(dirs, filepath.Join(userDir, "roles"))
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".toml") {
				continue
			}
			ids[strings.TrimSuffix(e.Name(), ".toml")] = true
		}
	}
	ordered := append([]string(nil), builtinOrder...)
	var extra []string
	for id := range ids {
		isBuiltin := false
		for _, b := range builtinOrder {
			if id == b {
				isBuiltin = true
				break
			}
		}
		if !isBuiltin {
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	ordered = append(ordered, extra...)

	out := make([]Template, 0, len(ordered))
	for _, id := range ordered {
		tpl, err := Load(id, userDir, workspaceDir)
		if err != nil {
			return nil, err
		}
		out = append(out, tpl)
	}
	return out, nil
}

// SaveOverride validates a template and atomically writes a user-level override file.
// Invalid drafts never touch an existing override on disk.
func SaveOverride(userDir string, tpl Template) error {
	return saveOverrideFile(filepath.Join(userDir, "roles"), tpl)
}

// SaveWorkspaceOverride validates a template and atomically writes a workspace-level override.
func SaveWorkspaceOverride(workspaceDir string, tpl Template) error {
	return saveOverrideFile(filepath.Join(workspaceDir, ".coagents", "roles"), tpl)
}

func saveOverrideFile(dir string, tpl Template) error {
	tpl.Members, _ = normalizeMembers(tpl.Decl)
	if err := ValidateTemplate(tpl); err != nil {
		return fmt.Errorf("拒绝保存非法角色草稿: %w", err)
	}
	raw := encodeRoleTOML(tpl.Decl)
	// Round-trip check guarantees what lands on disk parses identically.
	if _, err := Parse(raw); err != nil {
		return fmt.Errorf("序列化后的角色模板无法通过校验: %w", err)
	}
	if err := validateSegmentID("role", tpl.Decl.ID); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".role-*.toml.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(dir, tpl.Decl.ID+".toml"))
}

// RestoreDefault removes only the user-level managed override for id.
// Workspace overrides and already-running session snapshots are untouched.
func RestoreDefault(userDir, id string) error {
	if err := validateSegmentID("role", id); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(userDir, "roles", id+".toml"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// RestoreWorkspaceDefault removes only the workspace-level managed override for id.
// User overrides and already-running session snapshots are untouched.
func RestoreWorkspaceDefault(workspaceDir, id string) error {
	if err := validateSegmentID("role", id); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(workspaceDir, ".coagents", "roles", id+".toml"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// ValidateTemplate validates a role declaration, outbox whitelist and member bindings.
func ValidateTemplate(tpl Template) error {
	d := tpl.Decl
	if err := validateSegmentID("角色 id", d.ID); err != nil {
		return err
	}
	if strings.TrimSpace(d.Prompt) == "" {
		return errors.New("角色 prompt 不能为空")
	}
	switch d.Sandbox {
	case "", "read-only", "workspace-write", "full", "unrestricted":
	default:
		return fmt.Errorf("非法 sandbox %q", d.Sandbox)
	}
	switch d.Approval {
	case "", "never", "ask":
	default:
		return fmt.Errorf("非法 approval %q", d.Approval)
	}
	if !allowedSchemaNames[d.Schema] {
		return fmt.Errorf("非法 schema 名 %q（支持 review|verdict|questions|plan|none）", d.Schema)
	}
	for i, own := range d.Owns {
		if err := validateOutboxOwn(own); err != nil {
			return fmt.Errorf("owns[%d]: %w", i, err)
		}
	}
	members, err := normalizeMembers(d)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, m := range members {
		if seen[m.LocalID] {
			return fmt.Errorf("成员局部 id %q 重复", m.LocalID)
		}
		seen[m.LocalID] = true
	}
	return nil
}

func normalizeMembers(d agent.RoleDecl) ([]Member, error) {
	if err := validateSegmentID("角色 id", d.ID); err != nil {
		return nil, err
	}
	decls := d.Members
	if len(decls) == 0 {
		decls = []agent.MemberDecl{{ID: d.ID, Agent: d.Agent, Model: d.Model}}
	}
	out := make([]Member, 0, len(decls))
	seen := map[string]bool{}
	for i, md := range decls {
		if err := validateSegmentID("成员局部 id", md.ID); err != nil {
			return nil, fmt.Errorf("members[%d]: %w", i, err)
		}
		if seen[md.ID] {
			return nil, fmt.Errorf("成员局部 id %q 在角色内重复", md.ID)
		}
		seen[md.ID] = true
		agentID := md.Agent
		if agentID == "" {
			agentID = d.Agent
		}
		// An explicit [[member]] without model follows its selected instance's default
		// rather than borrowing another member's or another instance's model ID.
		choice := agent.ModelChoice{Mode: "follow", InstanceID: agentID}
		if md.Model != "" {
			choice = agent.ModelChoice{Mode: "pick", InstanceID: agentID, Selected: md.Model}
		}
		out = append(out, Member{
			LocalID:  md.ID,
			MemberID: agent.MemberID(d.ID + "." + md.ID),
			AgentID:  agentID,
			Model:    choice,
		})
	}
	return out, nil
}

func validateSegmentID(label, id string) error {
	if id == "" {
		return fmt.Errorf("%s 不能为空", label)
	}
	if strings.ContainsAny(id, ".@~/\\ \t\r\n") {
		return fmt.Errorf("%s %q 不能包含 '.'、'@'、'~'、斜杠或空白字符", label, id)
	}
	if id == "." || id == ".." {
		return fmt.Errorf("%s %q 非法", label, id)
	}
	return nil
}

func validateOutboxOwn(own string) error {
	if !strings.HasPrefix(own, "outbox/") {
		return fmt.Errorf("角色 owns %q 必须是 outbox/ 白名单路径（不能冒充工作包仓库 owns）", own)
	}
	rel := strings.TrimPrefix(own, "outbox/")
	if rel == "" || !cleanRelPath(rel) {
		return fmt.Errorf("非法 outbox 白名单路径 %q", own)
	}
	return nil
}

func cleanRelPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) {
		return false
	}
	if len(p) >= 2 && p[1] == ':' {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || seg == ".git" {
			return false
		}
	}
	return true
}

// Compile freezes a template into one independent FrozenRole per normalized member.
func Compile(tpl Template) ([]agent.FrozenRole, error) {
	if err := ValidateTemplate(tpl); err != nil {
		return nil, err
	}
	members, err := normalizeMembers(tpl.Decl)
	if err != nil {
		return nil, err
	}
	schemaJSON, err := verdict.SchemaByName(tpl.Decl.Schema)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(tpl.Decl.Prompt))
	out := make([]agent.FrozenRole, 0, len(members))
	for _, m := range members {
		out = append(out, agent.FrozenRole{
			RoleID:       tpl.Decl.ID,
			Prompt:       tpl.Decl.Prompt,
			PromptDigest: hex.EncodeToString(digest[:]),
			Sandbox:      agent.SandboxPolicy(tpl.Decl.Sandbox),
			Approval:     agent.ApprovalPolicy(tpl.Decl.Approval),
			Schema:       append(json.RawMessage(nil), schemaJSON...),
			SchemaName:   tpl.Decl.Schema,
			Owns:         append([]string(nil), tpl.Decl.Owns...),
			Member:       m.MemberID,
			AgentID:      m.AgentID,
			Model:        m.Model,
			Disabled:     tpl.Decl.Disabled,
		})
	}
	return out, nil
}

// Freeze compiles multiple templates in order into an immutable-by-value slice.
func Freeze(tpls ...Template) ([]agent.FrozenRole, error) {
	var out []agent.FrozenRole
	for _, tpl := range tpls {
		roles, err := Compile(tpl)
		if err != nil {
			return nil, err
		}
		out = append(out, roles...)
	}
	return out, nil
}

// ValidateEntryBinding checks that bindings reference real roles/members, a valid
// enabled default role exists, and sandbox/model choices match instance capabilities.
func ValidateEntryBinding(frozen []agent.FrozenRole, bindings []agent.SessionBinding, defaultRole string, instances map[string]Instance) error {
	if len(frozen) == 0 {
		return errors.New("冻结角色列表为空")
	}
	roleIDs := map[string]bool{}
	enabledMembers := map[agent.MemberID]agent.FrozenRole{}
	enabledRoleCount := 0
	defaultHasMember := false
	seenRoleEnabled := map[string]bool{}
	for _, f := range frozen {
		roleIDs[f.RoleID] = true
		if !f.Disabled {
			enabledMembers[f.Member] = f
			if !seenRoleEnabled[f.RoleID] {
				seenRoleEnabled[f.RoleID] = true
				enabledRoleCount++
			}
			if f.RoleID == defaultRole {
				defaultHasMember = true
			}
		}
	}
	if enabledRoleCount == 0 {
		return errors.New("至少需要启用一个角色")
	}
	if !roleIDs[defaultRole] {
		return fmt.Errorf("默认角色 %q 不在角色组中", defaultRole)
	}
	for _, f := range frozen {
		if f.RoleID == defaultRole && f.Disabled {
			return fmt.Errorf("默认角色 %q 已停用", defaultRole)
		}
	}
	if !defaultHasMember {
		return fmt.Errorf("默认角色 %q 没有可用成员", defaultRole)
	}

	bound := map[agent.MemberID]bool{}
	for i, b := range bindings {
		f, ok := enabledMembers[b.Member]
		if !ok {
			// Distinguish unknown role vs disabled role vs missing member.
			known := false
			for _, all := range frozen {
				if all.Member == b.Member {
					known = true
					break
				}
			}
			if !known {
				return fmt.Errorf("bindings[%d]: 成员 %s 未引用真实角色成员", i, b.Member)
			}
			return fmt.Errorf("bindings[%d]: 成员 %s 所属角色已停用", i, b.Member)
		}
		if bound[b.Member] {
			return fmt.Errorf("bindings[%d]: 成员 %s 重复绑定", i, b.Member)
		}
		bound[b.Member] = true
		_ = f
		if err := checkInstancePolicy(f, b, instances); err != nil {
			return fmt.Errorf("成员 %s: %w", b.Member, err)
		}
	}
	for memberID := range enabledMembers {
		if !bound[memberID] {
			return fmt.Errorf("启用成员 %s 缺少会话绑定（漏绑定）", memberID)
		}
	}
	return nil
}

func checkInstancePolicy(f agent.FrozenRole, b agent.SessionBinding, instances map[string]Instance) error {
	instID := b.ModelChoice.InstanceID
	if instID == "" {
		instID = b.AgentID
	}
	if instID == "" {
		instID = f.AgentID
	}
	inst, ok := instances[instID]
	if !ok || instID == "" {
		return fmt.Errorf("实例 %q 未配置/未登记，不能回退到其他入口", instID)
	}
	if inst.Status != "" && inst.Status != agent.AgentAvailable {
		return fmt.Errorf("实例 %q 当前状态为 %s，不可运行", instID, inst.Status)
	}
	if f.Sandbox != "" && f.Sandbox != "unrestricted" && !inst.Caps.Sandbox {
		return fmt.Errorf("角色要求沙箱策略 %q，但实例 %q 不具备 Caps.Sandbox（不能映射角色约束则停止）", f.Sandbox, instID)
	}
	mc := b.ModelChoice
	if mc.Mode == "" {
		mc.Mode = "follow"
	}
	if mc.Mode == "pick" {
		if !inst.Caps.ModelOverride {
			return fmt.Errorf("显式选择模型 %q，但实例 %q 不支持 Caps.ModelOverride", mc.Selected, instID)
		}
		if mc.Selected == "" {
			return fmt.Errorf("ModelChoice.Mode=pick 但模型 ID 为空（应使用 Mode=follow 跟随默认）")
		}
	}
	if mc.Selected != "" && len(inst.Models) > 0 {
		found := false
		for _, m := range inst.Models {
			if m.ID == mc.Selected {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("显式模型 %q 不在实例 %q 已探测模型列表中，拒绝悄悄回退默认", mc.Selected, instID)
		}
	}
	return nil
}

// encodeRoleTOML serializes a RoleDecl using literal multiline strings for prompt
// (escaping via basic string if it contains ”') and literal strings for arrays.
func encodeRoleTOML(d agent.RoleDecl) []byte {
	var b bytes.Buffer
	w := func(k, v string) { fmt.Fprintf(&b, "%s = %s\n", k, strconvQuote(v)) }
	w("id", d.ID)
	w("name", d.Name)
	w("description", d.Description)
	w("sandbox", d.Sandbox)
	w("approval", d.Approval)
	w("agent", d.Agent)
	w("model", d.Model)
	w("schema", d.Schema)
	if !strings.Contains(d.Prompt, "'''") && !strings.HasSuffix(d.Prompt, "'") {
		b.WriteString("prompt = '''\n")
		b.WriteString(d.Prompt)
		b.WriteString("'''\n")
	} else {
		w("prompt", d.Prompt)
	}
	fmt.Fprintf(&b, "owns = %s\n", formatStringArray(d.Owns))
	if d.Disabled {
		b.WriteString("disabled = true\n")
	}
	for _, m := range d.Members {
		b.WriteString("\n[[member]]\n")
		fmt.Fprintf(&b, "id = %s\n", literalQuote(m.ID))
		if m.Agent != "" {
			fmt.Fprintf(&b, "agent = %s\n", literalQuote(m.Agent))
		}
		if m.Model != "" {
			fmt.Fprintf(&b, "model = %s\n", literalQuote(m.Model))
		}
	}
	return b.Bytes()
}

func literalQuote(s string) string {
	if !strings.Contains(s, "'") && !strings.ContainsAny(s, "\r\n") {
		return "'" + s + "'"
	}
	return strconvQuote(s)
}

func strconvQuote(s string) string {
	return fmt.Sprintf("%q", s)
}

func formatStringArray(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	quoted := make([]string, len(items))
	for i, it := range items {
		quoted[i] = literalQuote(it)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}
