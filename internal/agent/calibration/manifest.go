// Package calibration 定义真入口校准清单、能力证据判据与协议帧脱敏工具。
//
// 判据遵循 docs/design.md §5.1、§7.1-7.5：静态帮助文本或 fixture 回放只能说明格式/线索，
// 不能证明模型可用或入口通过真实校准。
package calibration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// 能力状态：只有 supported / unsupported / unknown 三种合法值。
const (
	StateSupported   = "supported"
	StateUnsupported = "unsupported"
	StateUnknown     = "unknown"
)

// 能力证据来源。
const (
	SourceNegotiation = "negotiation"
	SourceCanary      = "canary"
	SourceHelpStatic  = "help-static"
	SourceUnverified  = "unverified"
)

// 校准证书阶段。
const (
	StageLocalFormat       = "local-format"
	StageProtocolOnly      = "protocol-only"
	StageRealEntryVerified = "real-entry-verified"
)

// 常用能力键（与 Manifest.Capabilities 的键一致）。
const (
	CapJSONStream      = "jsonStream"
	CapResume          = "resume"
	CapOutputSchema    = "outputSchema"
	CapSandbox         = "sandbox"
	CapModelOverride   = "modelOverride"
	CapIntermediateAsk = "intermediateAsk"
	CapApproval        = "approval"
	// CapModelProgress 记录真实模型进度回执的 canary 证据。
	CapModelProgress = "modelProgress"
	// CapClaudeRestricted 标记校验证书确认 Claude ACP 采用 --restricted 会话约定
	// （allowDangerouslySkipPermissions=false + extraArgs.restricted；模式 RO→default/WW→acceptEdits）。
	// 仅 driverboot 在 acp-claude 且 CapSandbox 同为 supported 时据此启用运行时 ClaudeRestricted。
	CapClaudeRestricted = "claudeRestricted"
)

// 常见安全降级动作；sandbox/approval 缺失时只允许 stop/refuse/deny 等拒绝类动作。
const (
	FallbackStop              = "stop"
	FallbackRefuse            = "refuse"
	FallbackPromptJSONRepair  = "prompt-json-repair"
	FallbackQuestionsFile     = "questions-file"
	FallbackManualMerge       = "manual-merge"
	FallbackWaitForExitStdout = "wait-for-exit-stdout"
	FallbackCLIDefaultModel   = "cli-default-model"
	FallbackColdStartHandoff  = "cold-start-handoff"
)

const redactedValue = "<REDACTED>"

// Capability 记录单项能力的测试结论及其证据摘要。
type Capability struct {
	Tested        bool   `json:"tested"`
	Source        string `json:"source"` // negotiation | canary | help-static | unverified ...
	Profile       string `json:"profile"`
	RequestDigest string `json:"requestDigest"`
	ReplyDigest   string `json:"replyDigest"`
	State         string `json:"state"` // "supported" | "unsupported" | "unknown"
}

// Manifest 记录一个具体入口与驱动/桥接/运行时组合的校准证据。
type Manifest struct {
	Driver             string                `json:"driver"` // dsh | acp-claude | acp-codex | acp-reasonix 等具名驱动 id
	Tool               string                `json:"tool"`   // claude | codex | reasonix | deepseek-harness
	Version            string                `json:"version"`
	VendorCLI          string                `json:"vendorCLI"`
	Runtime            string                `json:"runtime"`
	Bridge             string                `json:"bridge"`
	SDK                string                `json:"sdk"`
	OS                 string                `json:"os"`
	Arch               string                `json:"arch"`
	EntryArgv          []string              `json:"entryArgv"` // 绝对可执行入口 + 固定参数
	Digests            map[string]string     `json:"digests"`
	SourceURLs         []string              `json:"sourceURLs"`
	CapturedAt         time.Time             `json:"capturedAt"`
	Capabilities       map[string]Capability `json:"capabilities"` // 键如 jsonStream,resume,outputSchema,sandbox,modelOverride,intermediateAsk,approval
	Fallbacks          map[string]string     `json:"fallbacks"`    // unsupported capability -> safe fallback action
	Fixtures           []string              `json:"fixtures"`     // 同目录脱敏附件相对路径
	CertificationStage string                `json:"certificationStage"`
	ModelEntitlement   bool                  `json:"modelEntitlement"` // 只有真实模型进度回执才能 true
	FixtureReplay      bool                  `json:"fixtureReplay"`    // true 时 CertifiedAvailable 必拒
}

// Validate 校验清单基本结构及每个能力结论的证据一致性。
// Validate 通过只证明证据自洽、格式合法，不代表入口已通过真实校准（见 CertifiedAvailable）。
func (m Manifest) Validate() error {
	if strings.TrimSpace(m.Driver) == "" {
		return fmt.Errorf("calibration: Driver 不能为空")
	}
	if strings.TrimSpace(m.Tool) == "" {
		return fmt.Errorf("calibration: Tool 不能为空")
	}
	if len(m.EntryArgv) == 0 || !concreteAbsEntry(m.EntryArgv[0]) {
		return fmt.Errorf("calibration: EntryArgv[0] 必须是具体绝对可执行路径，得到 %v", m.EntryArgv)
	}
	ver := strings.ToLower(strings.TrimSpace(m.Version))
	if ver == "" || ver == "latest" || ver == "unknown" {
		return fmt.Errorf("calibration: Version 必须明确具体，不能为 %q", m.Version)
	}
	if strings.TrimSpace(m.OS) == "" || strings.TrimSpace(m.Arch) == "" {
		return fmt.Errorf("calibration: OS 与 Arch 不能为空")
	}
	if m.CapturedAt.IsZero() {
		return fmt.Errorf("calibration: CapturedAt 不能为零值")
	}
	if m.ModelEntitlement && !m.hasCanarySupport() {
		return fmt.Errorf("calibration: ModelEntitlement=true 需要 modelProgress 的 canary 实测 supported 证据")
	}

	for key, c := range m.Capabilities {
		switch c.State {
		case StateSupported:
			if !c.Tested {
				return fmt.Errorf("calibration: 能力 %s 声明 supported 但 Tested=false", key)
			}
			if c.Source != SourceNegotiation && c.Source != SourceCanary {
				return fmt.Errorf("calibration: 能力 %s 声明 supported 但 Source=%q（只允许 negotiation/canary，help-static 不可）", key, c.Source)
			}
			if strings.TrimSpace(c.RequestDigest) == "" || strings.TrimSpace(c.ReplyDigest) == "" {
				return fmt.Errorf("calibration: 能力 %s 声明 supported 缺少 RequestDigest/ReplyDigest", key)
			}
			if !hasNonEmptyValue(m.Digests) {
				return fmt.Errorf("calibration: 能力 %s 声明 supported 但 Digests 为空，未绑定入口组合", key)
			}
		case StateUnsupported:
			if !c.Tested {
				return fmt.Errorf("calibration: 能力 %s 声明 unsupported 但 Tested=false", key)
			}
			if c.Source != SourceNegotiation && c.Source != SourceCanary {
				return fmt.Errorf("calibration: 能力 %s 声明 unsupported 但 Source=%q（只允许 negotiation/canary 真实反例来源）", key, c.Source)
			}
			if strings.TrimSpace(c.ReplyDigest) == "" {
				return fmt.Errorf("calibration: 能力 %s 声明 unsupported 缺少真实反例 ReplyDigest", key)
			}
			fb := strings.TrimSpace(m.Fallbacks[key])
			if fb == "" {
				return fmt.Errorf("calibration: 能力 %s 声明 unsupported 但未配置 Fallbacks[%q]", key, key)
			}
			if err := validateFallback(key, fb); err != nil {
				return err
			}
		case StateUnknown:
			// 未验证或证据不足的能力允许标 unknown；上层不得据此认定可用。
			// 若已声称执行过测试，则必须交代证据来源，不能自相矛盾。
			if c.Tested && strings.TrimSpace(c.Source) == "" {
				return fmt.Errorf("calibration: 能力 %s 声明 Tested=true 但 State=unknown 且 Source 为空", key)
			}
		default:
			return fmt.Errorf("calibration: 能力 %s 的 State=%q 非法（只能是 supported/unsupported/unknown）", key, c.State)
		}
	}
	return nil
}

// CertifiedAvailable 校验该清单是否足以支持真实入口可用结论。
// 静态来源、help 推断、fixture 回放、仅协议握手或缺少真实模型进度回执清单一律拒绝。
func (m Manifest) CertifiedAvailable() error {
	if err := m.Validate(); err != nil {
		return fmt.Errorf("calibration: 证书清单未通过 Validate: %w", err)
	}
	if m.FixtureReplay {
		return fmt.Errorf("calibration: FixtureReplay=true 只是本地回放，不能证明真实入口可用")
	}
	if m.CertificationStage != StageRealEntryVerified {
		return fmt.Errorf("calibration: CertificationStage=%q 不是 %q", m.CertificationStage, StageRealEntryVerified)
	}
	if !m.ModelEntitlement {
		return fmt.Errorf("calibration: ModelEntitlement=false，缺少真实模型回执授权证据")
	}
	if len(m.Fixtures) == 0 {
		return fmt.Errorf("calibration: Fixtures 为空，缺少可复核的脱敏协议附件")
	}
	for _, f := range m.Fixtures {
		if err := validateFixtureRelPath(f); err != nil {
			return err
		}
	}
	if !m.hasCanarySupport() {
		return fmt.Errorf("calibration: 缺少 canary 来源的真实模型实测 supported 证据")
	}
	// jsonStream、resume、outputSchema、intermediateAsk、sandbox、approval 必须拿到确定结论（supported 或有安全降级的 unsupported），
	// 不能把「没测过/不知道」当成可用。角色是否要求更强能力由上层在已确定集合上再加严。
	for _, key := range []string{CapJSONStream, CapResume, CapOutputSchema, CapIntermediateAsk, CapSandbox, CapApproval} {
		c, ok := m.Capabilities[key]
		if !ok || c.State == StateUnknown || !c.Tested {
			return fmt.Errorf("calibration: 关键能力 %s 缺少确定的真实测试结论（state=%q）", key, c.State)
		}
	}
	return nil
}

// ValidateCertificate 是 CertifiedAvailable 的别名，供验收侧按证书语义调用。
func (m Manifest) ValidateCertificate() error {
	return m.CertifiedAvailable()
}

func (m Manifest) hasCanarySupport() bool {
	c, ok := m.Capabilities[CapModelProgress]
	return ok && c.Tested && c.Source == SourceCanary && c.State == StateSupported
}

func concreteAbsEntry(entry string) bool {
	trimmed := strings.TrimSpace(entry)
	if trimmed == "" || trimmed != entry {
		return false
	}
	if filepath.IsAbs(trimmed) && filepath.Base(trimmed) != trimmed {
		return true
	}
	// 兼容跨平台检查以 / 开头的 POSIX 绝对路径。
	return strings.HasPrefix(trimmed, "/") && len(trimmed) > 1
}

func hasNonEmptyValue(m map[string]string) bool {
	for _, v := range m {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func validateFallback(key, fallback string) error {
	fb := strings.ToLower(strings.TrimSpace(fallback))
	switch fb {
	case "approve-all", "default-allow", "default_allow", "allow-all", "auto-approve", "always-allow",
		"approve", "allow", "auto-allow", "autoallow", "approveall", "defaultallow",
		"ignore", "ignore-and-continue", "ignore_and_continue", "continue", "skip-and-continue":
		return fmt.Errorf("calibration: 能力 %s 的降级 %q 属于批准放行或忽略继续，不安全", key, fallback)
	}
	// §7.2 按能力键限定允许的安全降级集合，不允许跨能力乱配。
	allowed := map[string][]string{
		CapJSONStream:      {FallbackWaitForExitStdout},
		CapResume:          {FallbackColdStartHandoff, FallbackManualMerge, FallbackStop, FallbackRefuse},
		CapOutputSchema:    {FallbackPromptJSONRepair},
		CapModelOverride:   {FallbackCLIDefaultModel},
		CapIntermediateAsk: {FallbackQuestionsFile},
		CapSandbox:         {FallbackStop, FallbackRefuse, "deny"},
		CapApproval:        {FallbackStop, FallbackRefuse, "deny"},
	}
	if list, ok := allowed[key]; ok {
		for _, cand := range list {
			if fb == cand {
				return nil
			}
		}
		return fmt.Errorf("calibration: 能力 %s 缺失时的安全降级只允许 %v，得到 %q", key, list, fallback)
	}
	// 未知能力键若 unsupported：上面已拒绝批准类与忽略类，且 Validate 要求非空。
	return nil
}

func validateFixtureRelPath(f string) error {
	trimmed := strings.TrimSpace(f)
	if trimmed == "" || filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || filepath.VolumeName(trimmed) != "" {
		return fmt.Errorf("calibration: Fixture 路径必须是同目录相对路径: %q", f)
	}
	clean := filepath.Clean(trimmed)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("calibration: Fixture 路径不能逃逸证据目录: %q", f)
	}
	return nil
}

// RedactFrame 脱敏协议帧中的认证字段与用户主目录路径，同时保留 method/id/params 语义结构。
// 支持 JSON/JSONL 帧（递归按键名脱敏，保留键名与结构）以及非 JSON 的 HTTP header 文本。
func RedactFrame(raw []byte, homeDir string) []byte {
	homes := homeVariants(homeDir)
	trimmed := bytes.TrimSpace(raw)

	var value any
	if len(trimmed) > 0 && decodeJSONNumber(trimmed, &value) == nil {
		// 字符串字段的脱敏已在 redactJSONValue 内部完成；marshal 后绝不再跑文本正则，避免吞掉 \" 转义破坏 JSON 结构。
		redacted := redactJSONValue(value, homes)
		if out, err := marshalReadableJSON(redacted, true); err == nil {
			return out
		}
	}

	// 非整段 JSON（如 HTTP 报文头或 NDJSON）：逐行尝试 JSON，否则按 header/文本脱敏。
	lines := bytes.Split(raw, []byte("\n"))
	out := make([]byte, 0, len(raw))
	for i, line := range lines {
		lineTrim := bytes.TrimSpace(line)
		var v any
		if len(lineTrim) > 0 && decodeJSONNumber(lineTrim, &v) == nil {
			if b, err := marshalReadableJSON(redactJSONValue(v, homes), false); err == nil {
				line = b
			}
		} else {
			line = redactHeaderLine(line)
			for _, h := range homes {
				line = bytes.ReplaceAll(line, []byte(h), []byte("<HOME>"))
			}
			line = redactInlineSecrets(line)
		}
		out = append(out, line...)
		if i < len(lines)-1 {
			out = append(out, '\n')
		}
	}
	return out
}

func decodeJSONNumber(data []byte, v *any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	// 确保整段都是同一个 JSON 值，避免把带尾部散文的行误判成单帧 JSON。
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("trailing data after JSON value")
	}
	return nil
}

func marshalReadableJSON(v any, indent bool) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func homeVariants(homeDir string) []string {
	h := strings.TrimSpace(homeDir)
	if h == "" {
		if envHome, err := os.UserHomeDir(); err == nil {
			h = envHome
		}
	}
	if h == "" {
		return nil
	}
	set := map[string]bool{h: true, filepath.ToSlash(h): true}
	if vol := filepath.VolumeName(h); vol != "" {
		// Windows 盘符大小写不敏感，补充小写盘符形式。
		lower := strings.ToLower(vol[:1]) + h[1:]
		set[lower] = true
		set[filepath.ToSlash(lower)] = true
		// 工具（如 Claude 编辑工具）回传的路径可能整体小写；Windows 路径大小写不敏感，
		// 同一主目录的整串小写形式也必须在脱敏时替换，不能把用户名/目录泄漏进证据。
		allLower := strings.ToLower(h)
		set[allLower] = true
		set[filepath.ToSlash(allLower)] = true
	}
	var variants []string
	for s := range set {
		if s != "" {
			variants = append(variants, s)
			// JSON 字符串转义后的双反斜杠形式（处理非完整 JSON 的文本兜底）。
			if strings.Contains(s, `\`) {
				variants = append(variants, strings.ReplaceAll(s, `\`, `\\`))
			}
		}
	}
	// 先替换更长的字符串，避免短前缀替换后留下尾巴。
	for i := 0; i < len(variants); i++ {
		for j := i + 1; j < len(variants); j++ {
			if len(variants[j]) > len(variants[i]) {
				variants[i], variants[j] = variants[j], variants[i]
			}
		}
	}
	return variants
}

var sensitiveExactKeys = map[string]bool{
	"authorization": true, "proxyauthorization": true, "wwwauthenticate": true,
	"apikey": true, "xapikey": true,
	"cookie": true, "setcookie": true, "cookie2": true,
	"token": true, "authtoken": true, "accesstoken": true, "refreshtoken": true,
	"idtoken": true, "sessiontoken": true, "bearertoken": true, "privatekey": true,
	"secret": true, "clientsecret": true, "apisecret": true, "webhooksecret": true,
	"password": true, "passwd": true, "passphrase": true,
	"credential": true, "credentials": true,
}

func isSensitiveKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	norm := strings.NewReplacer("-", "", "_", "", " ", "", ".", "").Replace(k)
	if norm == "key" {
		return false
	}
	// HTTP 自定义头常带 X- 前缀（X-Auth-Token / X-Access-Token 等），规范化后去掉前导 x 再匹配，
	// 既覆盖 X-* 认证头，又不会误伤 tokenCount/maxTokens/totalTokens 等普通计数键。
	cand := strings.TrimPrefix(norm, "x")
	if sensitiveExactKeys[norm] || sensitiveExactKeys[cand] {
		return true
	}
	for _, sub := range []string{"password", "passwd", "passphrase", "secret", "credential", "cookie", "apikey", "privatekey", "authorization"} {
		if strings.Contains(norm, sub) || strings.Contains(cand, sub) {
			return true
		}
	}
	for _, s := range []string{norm, cand} {
		if !strings.HasSuffix(s, "token") {
			continue
		}
		for _, prefix := range []string{"auth", "access", "refresh", "session", "id", "bearer", "oauth", "api"} {
			if strings.HasPrefix(s, prefix) {
				return true
			}
		}
	}
	return false
}

func redactJSONValue(v any, homes []string) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, child := range val {
			if isSensitiveKey(k) {
				out[k] = redactedValue
			} else {
				out[k] = redactJSONValue(child, homes)
			}
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, child := range val {
			out[i] = redactJSONValue(child, homes)
		}
		return out
	case string:
		return redactString(val, homes)
	default:
		return v
	}
}

var (
	bearerTokenRe  = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{4,}`)
	authInTextRe   = regexp.MustCompile(`(?i)\b(authorization|proxy-authorization|x-api-key|api-key|set-cookie|cookie|x-auth-token|x-access-token|x-refresh-token|x-session-token)\s*:\s*[^\r\n,;"'\x60\]\}\)]+`)
	headerSecretRe = regexp.MustCompile(`(?i)^(\s*(?:authorization|proxy-authorization|www-authenticate|x-api-key|api-key|api_key|api-key-id|cookie|set-cookie|token|access-token|auth-token|x-auth-token|x-access-token|x-refresh-token|x-session-token|session-token|refresh-token|id-token|secret|client-secret|private-key|password)\s*:\s*).*$`)
)

func redactString(s string, homes []string) string {
	out := s
	for _, h := range homes {
		out = strings.ReplaceAll(out, h, "<HOME>")
	}
	// 字符串值里若内嵌了 Authorization 头或 Bearer 令牌，一并清除。
	out = replaceInlineAuth(out)
	out = bearerTokenRe.ReplaceAllString(out, "$1 "+redactedValue)
	return out
}

func redactHeaderLine(line []byte) []byte {
	s := strings.TrimRight(string(line), "\r")
	if m := headerSecretRe.FindStringSubmatch(s); m != nil {
		return []byte(m[1] + redactedValue)
	}
	return line
}

func redactInlineSecrets(data []byte) []byte {
	s := string(data)
	s = replaceInlineAuth(s)
	s = bearerTokenRe.ReplaceAllString(s, "$1 "+redactedValue)
	return []byte(s)
}

func replaceInlineAuth(s string) string {
	return authInTextRe.ReplaceAllStringFunc(s, func(match string) string {
		idx := strings.Index(match, ":")
		head := strings.TrimRight(match[:idx+1], " \t")
		return head + " " + redactedValue
	})
}
