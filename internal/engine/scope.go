package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"coagents/internal/agent"
)

// DomainKey 与 DomainSet 直接复用共享契约类型，避免与驱动层产生两套写域表示。
type (
	// DomainKey 命名一个具体共享资源：repo（全库）、path（路径及后代）或 deps（共享依赖 key）。
	DomainKey = agent.DomainKey
	// DomainSet 只有 Complete 为 true 时才是可证有限的域集合。
	DomainSet = agent.DomainSet
)

// Admit 判定状态：权限不符为 Denied，资源/未知屏障未闭合为 Blocked。
const (
	// ScopeAdmitted 表示请求通过冻结权限与写域检查。
	ScopeAdmitted = "admitted"
	// ScopeDenied 表示请求违反冻结权限或权限未声明。
	ScopeDenied = "denied"
	// ScopeBlocked 表示写域重叠、存在 Unknown 屏障或 Cancelling 限制。
	ScopeBlocked = "blocked"
)

// ToolRule 声明一个成熟工具 profile 的有限副作用规则；未声明的工具一律 Unknown。
type ToolRule struct {
	Operation    string   // 限定匹配的 Operation（空表示不限制）
	ReadPaths    bool     // 从 PathParam 解析确定读文件路径
	WritePaths   bool     // 从 PathParam 解析确定写文件路径
	PathParam    string   // 路径参数名，默认依次尝试 path/filePath/file_path
	PureCompute  bool     // 明确声明无任何读/写副作用的纯计算
	AllowTestCmd bool     // 允许 `go test` 限定包路径测试命令（拒绝 shell 元字符与 ... 通配）
	DepsWrites   []string // 声明的固定共享写依赖 key（如 go build-cache）
}

// ToolProfile 是具名入口声明的成熟工具 profile 集合。
type ToolProfile struct {
	EntryProfile string              // 匹配的入口 profile（空表示不限入口）
	Tools        map[string]ToolRule // key 为工具名
	Revision     uint64              // 声明 scope revision
}

// DefaultToolProfile 返回内置成熟 profile：单文件读写与限定包路径 go test。
func DefaultToolProfile(entryProfile string) ToolProfile {
	return ToolProfile{
		EntryProfile: entryProfile,
		Revision:     1,
		Tools: map[string]ToolRule{
			"fs/read_text_file":  {Operation: "", ReadPaths: true},
			"fs/write_text_file": {Operation: "", WritePaths: true},
			"go test":            {AllowTestCmd: true, DepsWrites: []string{"go-build-cache"}},
		},
	}
}

// DescribeInput 是执行前写域描述的输入；ReadOnlyHint 只保留作审计，不作证据。
type DescribeInput struct {
	Plan         agent.ActionPlan // 动作计划（EntryProfile/Tool/Operation/ReadKeys/WriteKeys）
	Command      string           // 实际命令行（若有）
	Args         json.RawMessage  // 工具原始参数 JSON
	Workspace    string           // 工作区根目录（路径类工具必填）
	RepoIdentity string           // 规范仓库身份（空则用 Workspace）
	ReadOnlyHint string           // 模型/prompt 自称只读文本，明确不作为 Complete 证据
}

// ScopeDescription 保存读/写 DomainSet 以及原始 ActionPlan、Unknown 来源与 scope revision。
type ScopeDescription struct {
	Read          agent.DomainSet  // 读域集合
	Write         agent.DomainSet  // 写域集合
	OriginalPlan  agent.ActionPlan // 原始动作计划
	RawArgs       json.RawMessage  // 原始参数
	Command       string           // 原始命令
	UnknownCause  string           // 任一侧 Unknown 时的合并原因
	ScopeRevision uint64           // 本次描述使用的声明 scope revision
	RepoIdentity  string           // 规范仓库身份
	PureCompute   bool             // 是否为纯计算
}

// DescribeScope 在动作执行前根据成熟声明 profile 与实际参数解析有限读写域，否则标 Unknown。
func DescribeScope(in DescribeInput, profile ToolProfile) ScopeDescription {
	repo := in.RepoIdentity
	if repo == "" {
		repo = in.Workspace
	}
	rev := profile.Revision
	if rev == 0 {
		rev = 1
	}
	out := ScopeDescription{
		OriginalPlan:  in.Plan,
		RawArgs:       append(json.RawMessage(nil), in.Args...),
		Command:       in.Command,
		ScopeRevision: rev,
		RepoIdentity:  repo,
	}
	declRef := "profile:" + profile.EntryProfile + ":" + in.Plan.Tool

	markUnknown := func(cause string) ScopeDescription {
		out.Read = agent.DomainSet{Complete: false, UnknownCause: cause, DeclarationRef: declRef}
		out.Write = agent.DomainSet{Complete: false, UnknownCause: cause, DeclarationRef: declRef}
		out.UnknownCause = cause
		return out
	}

	lowerTool := strings.ToLower(in.Plan.Tool)
	isShellTool := in.Command != "" || lowerTool == "bash" || lowerTool == "sh" ||
		lowerTool == "shell" || lowerTool == "exec" || lowerTool == "terminal" ||
		strings.Contains(lowerTool, "terminal/create") || strings.Contains(lowerTool, "powershell") || strings.Contains(lowerTool, "cmd.exe")

	rule, declared := profile.Tools[in.Plan.Tool]
	if profile.EntryProfile != "" && in.Plan.EntryProfile != "" && profile.EntryProfile != in.Plan.EntryProfile {
		return markUnknown(fmt.Sprintf("profile 入口不匹配: %s != %s", profile.EntryProfile, in.Plan.EntryProfile))
	}
	if declared && rule.Operation != "" && rule.Operation != in.Plan.Operation {
		declared = false
	}

	if isShellTool {
		if cause := shellMetaCause(in.Command); cause != "" {
			return markUnknown(cause)
		}
		if !declared || !rule.AllowTestCmd {
			return markUnknown("shell/未知命令可能读写未列出资源或外部副作用: " + in.Plan.Tool + " " + in.Command)
		}
		pkgs, ok := parseGoTestPackages(in.Command)
		if !ok || len(pkgs) == 0 {
			return markUnknown("go test 命令参数无法解析为确定有限包路径集合（拒绝 ... 通配、-exec 与非白名单 flag）")
		}
		var writeKeys []agent.DomainKey
		for _, p := range pkgs {
			writeKeys = append(writeKeys, DomainKey{Kind: "path", Identity: repo, Resource: NormalizeScopePath(p)})
		}
		for _, dep := range rule.DepsWrites {
			writeKeys = append(writeKeys, DomainKey{Kind: "deps", Identity: repo, Resource: dep})
		}
		out.Write = agent.DomainSet{Complete: true, Keys: writeKeys, DeclarationRef: declRef, EvidenceRef: "parsed go test argv"}
		out.Read = agent.DomainSet{Complete: true, Keys: append([]DomainKey(nil), writeKeys...), DeclarationRef: declRef}
		return out
	}

	if !declared {
		return markUnknown("未在成熟 profile 声明的工具/MCP/provider: " + in.Plan.Tool + "（工具名自称只读不构成证据）")
	}
	if rule.PureCompute {
		if !rule.ReadPaths && !rule.WritePaths && len(rule.DepsWrites) == 0 {
			out.PureCompute = true
			out.Read = agent.DomainSet{Complete: true, Keys: nil, DeclarationRef: declRef, EvidenceRef: "declared pure computation"}
			out.Write = agent.DomainSet{Complete: true, Keys: nil, DeclarationRef: declRef, EvidenceRef: "declared pure computation"}
			return out
		}
		return markUnknown("PureCompute 与读写声明冲突")
	}

	if rule.ReadPaths || rule.WritePaths {
		rawPath, err := extractPathArg(in.Args, rule.PathParam)
		if err != nil {
			return markUnknown("路径参数解析失败: " + err.Error())
		}
		rel, cause := resolveWorkspaceRelPath(in.Workspace, rawPath)
		if cause != "" {
			return markUnknown(cause)
		}
		key := DomainKey{Kind: "path", Identity: repo, Resource: rel}
		out.Read = agent.DomainSet{Complete: true, Keys: nil, DeclarationRef: declRef, EvidenceRef: "parsed workspace-relative file path"}
		out.Write = agent.DomainSet{Complete: true, Keys: nil, DeclarationRef: declRef, EvidenceRef: "mature profile 明确无写副作用"}
		if rule.ReadPaths {
			out.Read.Keys = []DomainKey{key}
		}
		if rule.WritePaths {
			out.Write.Keys = []DomainKey{key}
		}
		for _, dep := range rule.DepsWrites {
			out.Write.Keys = append(out.Write.Keys, DomainKey{Kind: "deps", Identity: repo, Resource: dep})
		}
		return out
	}

	return markUnknown("声明的 profile 规则没有可解析的有限域规则")
}

func shellMetaCause(cmd string) string {
	if strings.ContainsAny(cmd, "$|;>&`\"'\n\r") || strings.Contains(cmd, "<") {
		return "命令含管道/重定向/分号/命令替换/变量($)/引号/换行等动态或需额外解析字符: " + cmd
	}
	return ""
}

func parseGoTestPackages(cmd string) ([]string, bool) {
	if shellMetaCause(cmd) != "" {
		return nil, false
	}
	fields := strings.Fields(cmd)
	if len(fields) < 2 || fields[0] != "go" || fields[1] != "test" {
		return nil, false
	}
	valueFlags := map[string]bool{
		"-run": true, "-count": true, "-timeout": true, "-parallel": true,
		"-shuffle": true, "-tags": true, "-covermode": true,
	}
	boolFlags := map[string]bool{"-v": true, "-race": true}

	var pkgs []string
	for i := 2; i < len(fields); i++ {
		f := fields[i]
		if strings.HasPrefix(f, "-") {
			if f == "-exec" || f == "-toolexec" || strings.HasPrefix(f, "-exec=") || strings.HasPrefix(f, "-toolexec=") {
				return nil, false
			}
			if eq := strings.IndexByte(f, '='); eq >= 0 {
				name := f[:eq]
				if !valueFlags[name] && !boolFlags[name] {
					return nil, false
				}
				if valueFlags[name] && len(f[eq+1:]) == 0 {
					return nil, false
				}
				continue
			}
			if valueFlags[f] {
				if i+1 >= len(fields) || strings.HasPrefix(fields[i+1], "-") {
					return nil, false
				}
				i++ // 配对消费值参数，不把它误当包路径
				continue
			}
			if boolFlags[f] {
				continue
			}
			return nil, false
		}
		// 包路径必须是显式相对路径（./pkg 或 ./pkg/sub），拒绝 ... 通配与裸词。
		if !strings.HasPrefix(f, "./") {
			return nil, false
		}
		rest := strings.TrimPrefix(f, "./")
		if rest == "" || strings.Contains(rest, "...") {
			return nil, false
		}
		clean := NormalizeScopePath(rest)
		if clean == "" || clean == "." || strings.HasPrefix(clean, "../") {
			return nil, false
		}
		pkgs = append(pkgs, clean)
	}
	return pkgs, true
}

// resolveWorkspaceRelPath 将工具 path 参数解析为相对于 Workspace 的仓库内规范路径，拒绝绝对路径、逃逸与符号链接越界。
func resolveWorkspaceRelPath(workspace, rawPath string) (string, string) {
	if strings.TrimSpace(workspace) == "" {
		return "", "路径类 profile 必须提供非空 Workspace"
	}
	if strings.ContainsAny(rawPath, "$`") || strings.Contains(rawPath, "$(") || strings.Contains(rawPath, "*") {
		return "", "路径参数含变量展开/通配/动态拼接，不能证明有限集合: " + rawPath
	}
	normRaw := strings.ReplaceAll(strings.TrimSpace(rawPath), "\\", "/")
	if normRaw == "" || strings.HasPrefix(normRaw, "/") || filepath.IsAbs(rawPath) || filepath.VolumeName(rawPath) != "" ||
		(len(normRaw) >= 2 && normRaw[1] == ':') {
		return "", "路径参数不允许盘符/绝对路径形式，须为 Workspace 内相对路径: " + rawPath
	}

	absWS, err := filepath.Abs(workspace)
	if err != nil {
		return "", "Workspace 绝对路径解析失败: " + err.Error()
	}
	wsInfo, err := os.Stat(absWS)
	if err != nil || !wsInfo.IsDir() {
		return "", "Workspace 目录不存在或不可访问: " + workspace
	}
	realWS, err := filepath.EvalSymlinks(absWS)
	if err != nil {
		return "", "Workspace EvalSymlinks 失败: " + err.Error()
	}
	absTarget := filepath.Clean(filepath.Join(absWS, filepath.FromSlash(normRaw)))
	rel, err := filepath.Rel(absWS, absTarget)
	if err != nil {
		return "", "无法计算仓库相对路径: " + err.Error()
	}
	relSlash := filepath.ToSlash(rel)
	if relSlash == "." || relSlash == ".." || strings.HasPrefix(relSlash, "../") {
		return "", "路径参数逃逸 Workspace 或指向整个仓库根目录: " + rawPath
	}

	// 沿已存在的最深祖先做 EvalSymlinks，确认符号链接目标不逃出 Workspace。
	cur := absTarget
	for {
		if _, serr := os.Lstat(cur); serr == nil {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	realCur, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", "目标路径祖先 EvalSymlinks 失败: " + err.Error()
	}
	remainder, err := filepath.Rel(cur, absTarget)
	if err != nil {
		return "", "目标路径余段解析失败"
	}
	resolvedTarget := filepath.Join(realCur, remainder)
	relReal, err := filepath.Rel(realWS, resolvedTarget)
	if err != nil {
		return "", "真实目标与 Workspace 比较失败"
	}
	realRelSlash := filepath.ToSlash(relReal)
	if realRelSlash == ".." || strings.HasPrefix(realRelSlash, "../") {
		return "", "符号链接真实目标逃逸 Workspace: " + rawPath
	}
	return relSlash, ""
}

func extractPathArg(raw json.RawMessage, param string) (string, error) {
	if len(raw) == 0 {
		return "", fmt.Errorf("空 args")
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", err
	}
	keys := []string{param}
	if param == "" {
		keys = []string{"path", "filePath", "file_path"}
	}
	for _, k := range keys {
		if k == "" {
			continue
		}
		if v, ok := m[k]; ok {
			s, ok := v.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return "", fmt.Errorf("字段 %s 非非空字符串", k)
			}
			return s, nil
		}
	}
	return "", fmt.Errorf("缺少路径参数")
}

// NormalizeScopePath 规范化路径分隔符、清理 ./ 与尾斜杠，使路径别名指向同一 scope。
func NormalizeScopePath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	if p == "" {
		return ""
	}
	cleaned := path.Clean(p)
	for strings.HasPrefix(cleaned, "./") {
		cleaned = strings.TrimPrefix(cleaned, "./")
	}
	return cleaned
}

// DomainScopeRef 返回一个 DomainKey 的规范字符串引用，用于证据精确覆盖。
func DomainScopeRef(k agent.DomainKey) string {
	res := k.Resource
	if k.Kind == "path" {
		res = NormalizeScopePath(res)
	}
	return k.Kind + "|" + k.Identity + "|" + res
}

func parseDomainScopeRef(ref string) (agent.DomainKey, bool) {
	parts := strings.SplitN(ref, "|", 3)
	if len(parts) != 3 {
		return agent.DomainKey{}, false
	}
	return agent.DomainKey{Kind: parts[0], Identity: parts[1], Resource: parts[2]}, true
}

// scopeRefMatchesStoredKey 判断一个 ScopeRef（已解析为 want）是否指向已存储写键 k：引用字符串完全相等，
// 或 kind/资源完全相同、仅仓库身份是同一物理目录的别名（Windows 大小写、junction、symlink）。
// 只放宽身份别名，不改写已持久化的 ScopeRef/写键字符串；精确匹配仍是第一条快路径。
func scopeRefMatchesStoredKey(ref string, want, k agent.DomainKey) bool {
	if DomainScopeRef(k) == ref {
		return true
	}
	if want.Kind != k.Kind || want.Resource != k.Resource || want.Identity == k.Identity {
		return false
	}
	return sameDomainLocation(want.Identity, k.Identity)
}

func pathScopeCovers(parent, child string) bool {
	if parent == "" || parent == "." {
		return true
	}
	return child == parent || strings.HasPrefix(child, parent+"/")
}

func domainKeysConflict(a, b agent.DomainKey) bool {
	if a.Kind == "repo" || b.Kind == "repo" {
		r := a
		o := b
		if b.Kind == "repo" {
			r, o = b, a
		}
		if r.Kind == "repo" && o.Kind == "path" {
			return sameDomainLocation(r.Identity, o.Identity) || r.Identity == "" || o.Identity == ""
		}
		if a.Kind == "repo" && b.Kind == "repo" {
			return sameDomainLocation(a.Identity, b.Identity)
		}
	}
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case "deps":
		return a.Resource == b.Resource && (sameDomainLocation(a.Identity, b.Identity) || a.Identity == "" || b.Identity == "")
	case "path":
		// 先做廉价的规范化路径重叠判断：路径不相交直接 false，避免为跨 repo/别名的每一对键付 os.Stat；
		// 路径重叠后才做 identity 等价（同串快路径或 os.SameFile）。语义与“先 identity 后路径”完全等价。
		ra, rb := NormalizeScopePath(a.Resource), NormalizeScopePath(b.Resource)
		if ra != rb && !pathScopeCovers(ra, rb) && !pathScopeCovers(rb, ra) {
			return false
		}
		return sameDomainLocation(a.Identity, b.Identity) || a.Identity == "" || b.Identity == ""
	default:
		return a.Resource == b.Resource && sameDomainLocation(a.Identity, b.Identity)
	}
}

// sameDomainLocation 判断两个 DomainKey/Repo 身份串是否指向同一物理位置：字符串相等走快路径；
// 仅当两者都是已存在目录时用 os.SameFile 识别 Windows 大小写变体、junction、symlink 等别名
// （与 sameExistingDir 同一口径）。任一不存在/非目录/为空且不相等 → false（保守，不把未知串视为同位置）。
// 只用于冲突/覆盖/证据匹配时的身份等价判断，不改写已持久化的 Identity 字符串：旧墓碑/旧步骤的原始
// Identity 与新别名路径键因此也能被正确识别为同仓库；不同仓库的同名相对路径仍因 SameFile=false 不相交。
func sameDomainLocation(a, b string) bool {
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	if errA != nil || errB != nil || !fa.IsDir() || !fb.IsDir() {
		return false
	}
	return os.SameFile(fa, fb)
}

// ScopeDomainsDisjoint 判断两组 Complete 的域集合是否可证不相交；Unknown 一律返回 false。
func ScopeDomainsDisjoint(a, b agent.DomainSet) (bool, string) {
	if !a.Complete || !b.Complete {
		return false, "存在 Complete=false 的 Unknown 域，空 Keys 不能证明不相交"
	}
	for _, ka := range a.Keys {
		for _, kb := range b.Keys {
			if domainKeysConflict(ka, kb) {
				return false, fmt.Sprintf("冲突键: %s 与 %s", DomainScopeRef(ka), DomainScopeRef(kb))
			}
		}
	}
	return true, fmt.Sprintf("两组 Complete 有限域无交集（%d 键 vs %d 键）", len(a.Keys), len(b.Keys))
}

// ScopePermission 是冻结的角色权限，只读角色不可通过工具绕过写限制。
type ScopePermission struct {
	Sandbox  agent.SandboxPolicy // read-only | workspace-write | full（空表示权限未冻结）
	RoleID   string
	ReadOnly bool // 与 Sandbox=="read-only" 等价
}

// ScopeRequest 是一次执行前域检查请求（工具、模型回合、RPC、发布或纯 UI 草稿都走此入口）。
type ScopeRequest struct {
	Plan          agent.ActionPlan
	Read          agent.DomainSet
	Write         agent.DomainSet
	ScopeRevision uint64
	Member        string
	RunID         string
	SessionID     string
	IntentID      string // 若关联已 Reserve 的预留则填写
	Kind          string // tool | model | rpc | publish | ui-draft | observe
	ToolName      string // 工具名（判写权限与伪 UI 草稿）
	LocalOnly     bool   // 无共享状态动作
	PureUI        bool   // 纯本地 UI 草稿/折叠渲染（无模型调用、无业务写、不访问共享工具）
	Frozen        ScopePermission
	RepoIdentity  string
	UnknownKinds  []string // 调用方已知的未闭合副作用类别
	UnknownScopes []string // 调用方已知的未闭合外部作用域
}

// ScopeDecision 是 Admit 的判定结果与 disjoint 证据或阻断原因。
type ScopeDecision struct {
	Allowed   bool
	Status    string
	Reasons   []string
	Conflicts []string
	Evidence  string
}

// DescribeAndAdmit 先 Describe 写域再执行 Admit，方便 Engine 在动作前单次调用。
func (m *ScopeManager) DescribeAndAdmit(in DescribeInput, profile ToolProfile, frozen ScopePermission, extra ScopeRequest) (ScopeDescription, ScopeDecision) {
	desc := DescribeScope(in, profile)
	req := extra
	req.Plan = in.Plan
	req.Read = desc.Read
	req.Write = desc.Write
	req.ScopeRevision = desc.ScopeRevision
	if req.Frozen == (ScopePermission{}) {
		req.Frozen = frozen
	}
	return desc, m.Admit(req)
}

func isWriteToolName(name string) bool {
	l := strings.ToLower(name)
	return strings.Contains(l, "write") || strings.Contains(l, "edit") ||
		strings.Contains(l, "delete") || strings.Contains(l, "patch") || strings.Contains(l, "move")
}

// isOutboxOnlyWrite 判断写键是否全部落在成员专属 outbox 收集目录内
// （".coagents/outbox/<member>/..."）。read-only 角色的唯一写交付物是这一目录下的白名单文件，
// 引擎按 StepSpec.OutboxOwns 为其精确预留；这些键对应的写入不按越权写拒绝。
func isOutboxOnlyWrite(keys []DomainKey) bool {
	if len(keys) == 0 {
		return false
	}
	for _, k := range keys {
		if k.Kind != "path" {
			return false
		}
		res := NormalizeScopePath(k.Resource)
		if !strings.HasPrefix(res, ".coagents/outbox/") {
			return false
		}
		rest := strings.TrimPrefix(res, ".coagents/outbox/")
		if rest == "" || !strings.Contains(rest, "/") || strings.HasPrefix(rest, "/") {
			return false
		}
	}
	return true
}

func reservationCoversKey(ts ScopeTombstone, k DomainKey) bool {
	if k.Kind == "path" {
		res := NormalizeScopePath(k.Resource)
		for _, p := range ts.Paths {
			// 先判路径覆盖（廉价），不覆盖直接跳过，避免对无关 path 条目做 os.Stat identity 比较。
			if !pathScopeCovers(NormalizeScopePath(p), res) {
				continue
			}
			// ts.RepoIdentity 非空时，仓库身份必须与预留一致（不同仓库同名路径不受该预留覆盖）。
			if ts.RepoIdentity != "" && !sameDomainLocation(k.Identity, ts.RepoIdentity) {
				continue
			}
			if ts.RepoIdentity == "" && k.Identity == "" {
				// 两侧均未提供仓库身份时才允许纯路径匹配；一方有一方空保守不匹配 ts.Paths（由下方 WriteKeys 精确键兜底）。
				continue
			}
			if ts.RepoIdentity != "" || k.Identity == "" {
				if pathScopeCovers(NormalizeScopePath(p), res) {
					return true
				}
			}
		}
		for _, wk := range ts.WriteKeys {
			if wk.Kind == "path" && pathScopeCovers(NormalizeScopePath(wk.Resource), res) &&
				sameDomainLocation(wk.Identity, k.Identity) {
				return true
			}
		}
		return false
	}
	if k.Kind == "deps" {
		for _, d := range ts.Deps {
			if d == k.Resource {
				return true
			}
		}
	}
	for _, wk := range ts.WriteKeys {
		if wk.Kind == k.Kind && sameDomainLocation(wk.Identity, k.Identity) && wk.Resource == k.Resource {
			return true
		}
	}
	return false
}

// Admit 在运行任何 tool/RPC/进程/模型回合前执行冻结权限、写域冲突与 Unknown 屏障检查。
func (m *ScopeManager) Admit(req ScopeRequest) ScopeDecision {
	// 纯本地豁免：纯 UI 草稿（无工具名）或纯本地只读观察（无工具名）。
	if (req.PureUI && req.LocalOnly && req.Kind == "ui-draft" && req.ToolName == "") ||
		(req.LocalOnly && req.Kind == "observe" && req.ToolName == "") {
		return ScopeDecision{Allowed: true, Status: ScopeAdmitted, Reasons: []string{"纯本地 UI 草稿/本地观察，无共享副作用"}}
	}

	kind := req.Kind
	if kind == "" {
		kind = "tool"
	}
	switch kind {
	case "tool", "model", "rpc", "publish", "ui-draft", "observe":
	default:
		return ScopeDecision{Allowed: false, Status: ScopeDenied, Reasons: []string{"未知的 ScopeRequest.Kind=" + kind + "（不在允许动作类型内）"}}
	}
	if kind == "ui-draft" {
		return ScopeDecision{Allowed: false, Status: ScopeDenied, Reasons: []string{"ui-draft 仅允许 PureUI 且 LocalOnly 的纯本地草稿"}}
	}

	// 权限未冻结（Sandbox 为空）一律拒绝。
	if req.Frozen.Sandbox != agent.SandboxPolicy("read-only") &&
		req.Frozen.Sandbox != agent.SandboxPolicy("workspace-write") &&
		req.Frozen.Sandbox != agent.SandboxPolicy("full") {
		return ScopeDecision{Allowed: false, Status: ScopeDenied, Reasons: []string{"冻结权限策略未声明或非法 Sandbox=" + string(req.Frozen.Sandbox)}}
	}

	readOnly := req.Frozen.ReadOnly || req.Frozen.Sandbox == agent.SandboxPolicy("read-only")
	hasWriteKeys := len(req.Write.Keys) > 0
	// read-only 角色声明的唯一 outbox 交付物（如 reviewer 的 review.json）由引擎为其精确预留：
	// 写键被该 IntentID 预留逐键覆盖时是角色冻结规则要求的交付动作，不按越权写拒绝；
	// 预留之外或未关联预留的写仍一律 Denied。
	readOnlyOutboxDelivery := false
	if readOnly && (hasWriteKeys || len(req.Plan.WriteKeys.Keys) > 0 || isWriteToolName(req.ToolName) || isWriteToolName(req.Plan.Tool) || kind == "publish") {
		if req.IntentID != "" && kind == "tool" && req.Write.Complete &&
			len(req.Plan.WriteKeys.Keys) == len(req.Write.Keys) && isOutboxOnlyWrite(req.Write.Keys) {
			readOnlyOutboxDelivery = true
		} else {
			return ScopeDecision{Allowed: false, Status: ScopeDenied, Reasons: []string{"冻结权限为 read-only，禁止写键/写工具/发布动作"}}
		}
	}

	// 关联自身预留时：核对 scope revision 一致且本次写键不越出预留范围。
	if req.IntentID != "" {
		ts, ok, err := m.Tombstone(req.IntentID)
		if err != nil {
			return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"读取预留失败: " + err.Error()}}
		}
		if !ok {
			return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"关联的 IntentID 预留不存在: " + req.IntentID}}
		}
		if ts.Revision != req.ScopeRevision {
			return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"动作 scope revision 与预留不一致，需重新预留"}}
		}
		for _, wk := range req.Write.Keys {
			if !reservationCoversKey(ts, wk) {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"写键越出预留写域范围，需使用新 IntentID 重新预留: " + DomainScopeRef(wk)}}
			}
		}
		if readOnlyOutboxDelivery && ts.Member != req.Member {
			return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"read-only outbox 交付预留与请求成员不一致: " + req.IntentID}}
		}
	}

	if len(req.UnknownKinds) > 0 || len(req.UnknownScopes) > 0 {
		return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"请求携带未闭合 UnknownKinds/UnknownScopes 副作用屏障"}}
	}

	// 写域 Complete=false（含模型回合、RPC、带工具名的观察请求）一律视为未知写屏障阻断。
	if !req.Write.Complete {
		return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"请求写域 Complete=false（Unknown），不能凭 Read 完整或工具名推断无写"}}
	}

	tombstones, err := m.Store().LoadTombstones()
	if err != nil {
		return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"读取持久化 tombstone 失败: " + err.Error()}}
	}

	// 自身关联的预留若已处于 Cancelling 或 Abandoned，禁止再以该 IntentID 发起任何共享动作。
	if req.IntentID != "" {
		for _, ts := range tombstones {
			if ts.IntentID == req.IntentID && (ts.Phase == ScopePhaseCancelling || ts.Phase == ScopePhaseAbandoned) {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"自身预留处于 Cancelling/Abandoned 未闭合状态，禁止借同一 IntentID 继续执行共享动作: " + req.IntentID}}
			}
		}
	}

	// Cancelling 阶段：禁止一切共享 tool/rpc/model/publish（含不相交只读 RPC 与模型回合）。
	for _, ts := range tombstones {
		if ts.Phase == ScopePhaseCancelling {
			return ScopeDecision{
				Allowed: false, Status: ScopeBlocked,
				Reasons: []string{"存在正在取消且未证实停止的动作，Cancelling 期间禁止共享工具/RPC/模型回合: " + ts.IntentID},
			}
		}
	}

	var reasons []string
	var conflicts []string

	// 逐个墓碑独立聚合：每个墓碑的冲突仅比较本次请求与该墓碑，绝不把先前墓碑的冲突带入后续墓碑的
	// reasons（真实窗口曾把无关/其他 repo 的预留全列进拒绝原因，误导排查）。只有该墓碑确有冲突才追加
	// 对应 reason 与其冲突项。
	appendTombstoneConflict := func(tsConflicts []string, reason string) {
		if len(tsConflicts) == 0 {
			return
		}
		conflicts = append(conflicts, tsConflicts...)
		reasons = append(reasons, reason)
	}

	for _, ts := range tombstones {
		if ts.Phase == ScopePhaseSettled {
			continue
		}
		if req.IntentID != "" && ts.IntentID == req.IntentID {
			continue
		}

		hasUnknownBarrier := ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0
		unreleased := unreleasedWriteKeys(ts)
		if len(unreleased) == 0 && !hasUnknownBarrier {
			continue
		}
		var tsConflicts []string

		if hasUnknownBarrier {
			if kind == "publish" || kind == "model" || hasWriteKeys || isWriteToolName(req.ToolName) {
				return ScopeDecision{
					Allowed: false, Status: ScopeBlocked,
					Reasons:   []string{fmt.Sprintf("预留 %s 存在未闭合 Unknown 写/副作用屏障（Abandon 与重启均不解除）", ts.IntentID)},
					Conflicts: []string{ts.IntentID},
				}
			}
			// 纯只读完整域也要避开墓碑已声明写路径（未闭合 Unknown 未证排除这些路径）。
			for _, rk := range req.Read.Keys {
				for _, uk := range unreleased {
					if domainKeysConflict(rk, uk) {
						tsConflicts = append(tsConflicts, "read "+DomainScopeRef(rk)+" <-> "+DomainScopeRef(uk))
					}
				}
			}
			appendTombstoneConflict(tsConflicts, fmt.Sprintf("只读共享请求与预留 %s 未释放写域重叠（Unknown 写屏障）", ts.IntentID))
			continue
		}

		if kind == "publish" {
			for _, uk := range unreleased {
				tsConflicts = append(tsConflicts, DomainScopeRef(uk))
			}
			appendTombstoneConflict(tsConflicts, fmt.Sprintf("发布与未闭合写预留 %s 冲突", ts.IntentID))
			continue
		}

		if hasWriteKeys || isWriteToolName(req.ToolName) {
			for _, wk := range req.Write.Keys {
				for _, uk := range unreleased {
					if domainKeysConflict(wk, uk) {
						tsConflicts = append(tsConflicts, DomainScopeRef(wk)+" <-> "+DomainScopeRef(uk))
					}
				}
			}
			if len(tsConflicts) > 0 {
				appendTombstoneConflict(tsConflicts, fmt.Sprintf("写域与预留 %s 未释放写域重叠", ts.IntentID))
				continue
			}
		}

		for _, rk := range req.Read.Keys {
			for _, uk := range unreleased {
				if domainKeysConflict(rk, uk) {
					tsConflicts = append(tsConflicts, "read "+DomainScopeRef(rk)+" <-> "+DomainScopeRef(uk))
				}
			}
		}
		appendTombstoneConflict(tsConflicts, fmt.Sprintf("只读共享请求与预留 %s 未释放写域重叠", ts.IntentID))
	}

	if len(conflicts) > 0 {
		return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: dedupStrings(reasons), Conflicts: dedupStrings(conflicts)}
	}

	return ScopeDecision{Allowed: true, Status: ScopeAdmitted, Evidence: fmt.Sprintf("写域 Complete=true 共 %d 键，与活跃未释放写域及 Unknown 屏障无交集", len(req.Write.Keys))}
}

func dedupStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// ScopeIntentFromDescription 把描述出的写域转为预留意图骨架（IntentID/Member/RunID 由调用方补齐）。
func ScopeIntentFromDescription(desc ScopeDescription) ScopeIntent {
	intent := ScopeIntent{
		RepoIdentity: desc.RepoIdentity,
		Revision:     desc.ScopeRevision,
	}
	if !desc.Write.Complete {
		intent.UnknownWrite = true
		if desc.Write.UnknownCause != "" {
			intent.UnknownKinds = append(intent.UnknownKinds, desc.Write.UnknownCause)
		}
	}
	for _, k := range desc.Write.Keys {
		switch k.Kind {
		case "path":
			intent.Paths = append(intent.Paths, NormalizeScopePath(k.Resource))
		case "deps":
			intent.Deps = append(intent.Deps, k.Resource)
		}
	}
	intent.WriteKeys = append([]agent.DomainKey(nil), desc.Write.Keys...)
	intent.ReadKeys = append([]agent.DomainKey(nil), desc.Read.Keys...)
	return intent
}
