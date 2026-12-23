package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"coagents/internal/store"
)

// 详情过滤类型常量：
// - all（或空串）：不过滤类型，返回该成员（及可选 step）的全部原始事件；
// - tool：只看工具类事件（kind 为 tool_call / tool_result / command）；
// - text：只看文本流类事件（kind 为 thinking / text，包含思考流与正文文本流）；
// - error：只看错误诊断类事件（kind 为 stderr / error，或 kind 为 exit 且退出码非 0）。
const (
	DetailFilterAll   = "all"
	DetailFilterTool  = "tool"
	DetailFilterText  = "text"
	DetailFilterError = "error"

	// DetailDefaultPageSize 是 pageSize 未指定（<=0）时的默认每页条数。
	DetailDefaultPageSize = 50
	// DetailMaxPageSize 是单页条数上限保护，防止一次拉取过多原始事件。
	DetailMaxPageSize = 500
)

// DetailEvent 是详情面板中的一条原始事件视图：Kind/Origin/Phase/Truncated/Data 如实透传，
// 字段为空就是空，绝不补造缺失输出；仅对秘密凭证模式做脱敏，stderr 标记为仅诊断用途。
type DetailEvent struct {
	Seq          uint64          `json:"seq"`
	StepID       string          `json:"stepId,omitempty"`
	MemberID     string          `json:"memberId,omitempty"`
	Kind         string          `json:"kind"`
	Origin       string          `json:"origin,omitempty"`
	Phase        string          `json:"phase,omitempty"`
	Time         time.Time       `json:"time"`
	Body         string          `json:"body"`
	Data         json.RawMessage `json:"data,omitempty"`
	Truncated    bool            `json:"truncated"`
	IsDiagnostic bool            `json:"isDiagnostic"` // true 表示仅作诊断（如 stderr），不可作为控制指令
	Diagnostic   bool            `json:"diagnostic"`   // 与 IsDiagnostic 同值
	Tool         string          `json:"tool,omitempty"`
	ExitCode     int             `json:"exitCode,omitempty"`
	HasExitCode  bool            `json:"hasExitCode"`
}

// DetailMeta 是详情面板顶部元信息；字段缺失时保留空值并在对应 Note 说明原因。
// DurationMs 只在事件明确给出耗时字段时填充并令 DurationKnown=true，绝不用首尾时间戳差额冒充。
type DetailMeta struct {
	SessionID       string `json:"sessionId,omitempty"`
	SessionNote     string `json:"sessionNote,omitempty"`
	Cwd             string `json:"cwd,omitempty"`
	CwdNote         string `json:"cwdNote,omitempty"`
	Worktree        string `json:"worktree,omitempty"`
	WorktreeNote    string `json:"worktreeNote,omitempty"`
	Branch          string `json:"branch,omitempty"`
	BranchNote      string `json:"branchNote,omitempty"`
	WorkPackage     string `json:"workPackage,omitempty"`
	WorkPackageNote string `json:"workPackageNote,omitempty"`
	Round           int    `json:"round,omitempty"`
	RoundKnown      bool   `json:"roundKnown"`
	RoundNote       string `json:"roundNote,omitempty"`
	DurationMs      int64  `json:"durationMs,omitempty"`
	DurationKnown   bool   `json:"durationKnown"`
	DurationNote    string `json:"durationNote,omitempty"`
}

// DetailOutboxRef 是同成员同 step 的 outbox 白名单产物引用，绝不跨成员借用同名文件。
type DetailOutboxRef struct {
	MemberID string `json:"memberId"`
	StepID   string `json:"stepId,omitempty"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	SHA256   string `json:"sha256,omitempty"`
}

// DetailResult 是 Detail 查询的稳定分页结果；NextCursor 为下一页首条事件 seq（无更多为 0）。
type DetailResult struct {
	RunID          string            `json:"runId"`
	MemberID       string            `json:"memberId"`
	StepID         string            `json:"stepId,omitempty"`
	Filter         string            `json:"filter"`
	Meta           DetailMeta        `json:"meta"`
	Items          []DetailEvent     `json:"items"`
	Events         []DetailEvent     `json:"events"` // 与 Items 同内容，方便直接按 Events 字段消费
	Total          int               `json:"total"`
	Page           int               `json:"page"`
	PageSize       int               `json:"pageSize"`
	HasMore        bool              `json:"hasMore"`
	NextCursor     uint64            `json:"nextCursor,omitempty"`
	Outbox         []DetailOutboxRef `json:"outbox,omitempty"`
	Truncated      bool              `json:"truncated"`
	JournalCorrupt bool              `json:"journalCorrupt"`
}

// DetailOption 配置 DetailReader 的可选依赖。
type DetailOption func(*DetailReader)

// DetailWithModelCaller 注入一个模型调用探针：DetailReader 的所有读取方法都不会调用它，
// 供测试以计数方式证明「重开与详情读取零模型调用」。
func DetailWithModelCaller(fn func(prompt string) (string, error)) DetailOption {
	return func(r *DetailReader) { r.modelCaller = fn }
}

// DetailReader 直接从持久化数据根（store）读取 events.jsonl、feed.jsonl 与 prompt 原件，
// 不依赖也不触发任何模型/驱动调用；每次查询重新打开只读 store 句柄读取磁盘，不使用过期内存缓存。
type DetailReader struct {
	root        string
	modelCaller func(prompt string) (string, error) // 仅保存引用用于审计断言，读取路径绝不调用
}

// NewDetailReader 创建绑定数据根目录 root（store 根，其下含 runs/）的详情读取器。
func NewDetailReader(root string, opts ...DetailOption) (*DetailReader, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("详情数据根目录不能为空")
	}
	st, err := store.Open(root)
	if err != nil {
		return nil, fmt.Errorf("打开详情数据根: %w", err)
	}
	defer st.Close()
	r := &DetailReader{root: st.Root()}
	for _, opt := range opts {
		opt(r)
	}
	return r, nil
}

// Detail 是包级便捷函数：打开 root 数据根并直接读取一次成员详情。
func Detail(root, runID, memberID, stepID, filter string, page, pageSize int) (DetailResult, error) {
	r, err := NewDetailReader(root)
	if err != nil {
		return DetailResult{}, err
	}
	defer r.Close()
	return r.Detail(runID, memberID, stepID, filter, page, pageSize)
}

// OpenDetailReader 等价于 NewDetailReader，语义上强调「重新打开磁盘上的 run 数据根」。
func OpenDetailReader(root string, opts ...DetailOption) (*DetailReader, error) {
	return NewDetailReader(root, opts...)
}

// Close 释放读取器资源（读取器不常驻句柄，Close 保留以便调用方对称使用）。
func (r *DetailReader) Close() error { return nil }

var (
	detailBearerRe = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9._~+/=-]{4,}`)
	detailTokenRe  = regexp.MustCompile(`(?i)((?:access_token|refresh_token|token|api_key|apikey|password|secret)\s*["']?\s*[:=]\s*["']?)[^\s"',;}{]+`)
	detailAuthRe   = regexp.MustCompile(`(?i)((?:Authorization|Proxy-Authorization)\s*[:=]\s*)[^\r\n,;"'\]}]+`)
)

// redactDetailSecrets 仅替换凭证值部分，保留字段名便于阅读诊断上下文。
func redactDetailSecrets(s string) string {
	s = detailBearerRe.ReplaceAllString(s, "${1}[REDACTED]")
	s = detailAuthRe.ReplaceAllString(s, "${1}[REDACTED]")
	s = detailTokenRe.ReplaceAllString(s, "${1}[REDACTED]")
	return s
}

func redactDetailJSONData(raw []byte) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	clean := redactJSONNode(v)
	b, err := json.Marshal(clean)
	return json.RawMessage(b), err
}

func redactJSONNode(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			lk := strings.ToLower(k)
			if lk == "token" || lk == "authorization" || lk == "password" || lk == "cookie" || lk == "api_key" || lk == "apikey" || lk == "secret" {
				out[k] = "[REDACTED]"
				continue
			}
			out[k] = redactJSONNode(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = redactJSONNode(item)
		}
		return out
	case string:
		return redactDetailSecrets(x)
	default:
		return v
	}
}

func normalizeDetailFilter(filter string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(filter))
	if f == "" {
		f = DetailFilterAll
	}
	switch f {
	case DetailFilterAll, DetailFilterTool, DetailFilterText, DetailFilterError:
		return f, nil
	default:
		return "", fmt.Errorf("未知的详情过滤类型 %q（支持 all/tool/text/error）", filter)
	}
}

func detailDataMap(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil
	}
	return m
}

func detailInt64(m map[string]any, keys ...string) (int64, bool) {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch n := v.(type) {
		case json.Number:
			if i, err := n.Int64(); err == nil {
				return i, true
			}
			if f, err := n.Float64(); err == nil {
				return int64(f), true
			}
		case float64:
			return int64(n), true
		}
	}
	return 0, false
}

func detailString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func detailExitCode(ev store.EventRecord) (int, bool) {
	m := detailDataMap(ev.Data)
	if code, ok := detailInt64(m, "exit_code", "exitCode", "code"); ok {
		return int(code), true
	}
	// 兼容 Body 形如 "exit 2" 或纯数字的退出码记录；解析不到则不猜退出码。
	trimmed := strings.TrimSpace(ev.Body)
	for _, prefix := range []string{"exit ", "exit code ", "退出码 "} {
		if strings.HasPrefix(strings.ToLower(trimmed), strings.ToLower(prefix)) {
			trimmed = strings.TrimSpace(trimmed[len(prefix):])
			break
		}
	}
	fields := strings.Fields(trimmed)
	if len(fields) > 0 {
		if code, err := strconv.Atoi(fields[0]); err == nil {
			return code, true
		}
	}
	return 0, false
}

func matchDetailFilter(ev store.EventRecord, filter string) bool {
	switch filter {
	case DetailFilterAll:
		return true
	case DetailFilterTool:
		return ev.Kind == "tool_call" || ev.Kind == "tool_result" || ev.Kind == "command"
	case DetailFilterText:
		return ev.Kind == "thinking" || ev.Kind == "text"
	case DetailFilterError:
		if ev.Kind == "stderr" || ev.Kind == "error" {
			return true
		}
		if ev.Kind == "exit" {
			code, ok := detailExitCode(ev)
			return ok && code != 0
		}
		return false
	default:
		return false
	}
}

func toDetailEvent(ev store.EventRecord) DetailEvent {
	diagnostic := ev.Kind == "stderr"
	m := detailDataMap(ev.Data)
	item := DetailEvent{
		Seq:          ev.Seq,
		StepID:       ev.StepID,
		MemberID:     ev.MemberID,
		Kind:         ev.Kind,
		Origin:       ev.Origin,
		Phase:        ev.Phase,
		Time:         ev.Time,
		Body:         redactDetailSecrets(ev.Body),
		Truncated:    ev.Truncated,
		IsDiagnostic: diagnostic,
		Diagnostic:   diagnostic,
		Tool:         detailString(m, "tool", "tool_name", "toolName"),
	}
	if len(ev.Data) > 0 {
		// Data 是结构化 JSON，必须按键值递归脱敏后重新序列化，绝不用文本正则直接替换 JSON 原文破坏引号和字段结构。
		if redactedBytes, rerr := redactDetailJSONData(ev.Data); rerr == nil {
			item.Data = redactedBytes
		} else {
			// 非 JSON 原文按纯文本脱敏包装成 JSON 字符串，避免输出半截非法 JSON。
			b, _ := json.Marshal(redactDetailSecrets(string(ev.Data)))
			item.Data = b
		}
	}
	if ev.Kind == "exit" {
		if code, ok := detailExitCode(ev); ok {
			item.ExitCode = code
			item.HasExitCode = true
		}
	}
	return item
}

// Detail 按 memberID（及可选 stepID）从持久化 events.jsonl 完整前缀中取原始事件，
// 按 filter 过滤并按 seq 升序稳定分页（page 从 1 开始）。
func (r *DetailReader) Detail(runID, memberID, stepID, filter string, page, pageSize int) (DetailResult, error) {
	if strings.TrimSpace(memberID) == "" {
		return DetailResult{}, errors.New("成员详情查询必须指定非空 memberID")
	}
	f, err := normalizeDetailFilter(filter)
	if err != nil {
		return DetailResult{}, err
	}
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = DetailDefaultPageSize
	}
	if pageSize > DetailMaxPageSize {
		pageSize = DetailMaxPageSize
	}

	st, err := store.Open(r.root)
	if err != nil {
		return DetailResult{}, fmt.Errorf("打开 run 存储: %w", err)
	}
	defer st.Close()

	jst, err := st.ReadEvents(runID)
	if err != nil {
		return DetailResult{}, fmt.Errorf("读取 events.jsonl: %w", err)
	}

	memberEvents := make([]store.EventRecord, 0)
	for _, ev := range jst.Records {
		if ev.MemberID != memberID {
			continue
		}
		memberEvents = append(memberEvents, ev)
	}
	sort.SliceStable(memberEvents, func(i, j int) bool { return memberEvents[i].Seq < memberEvents[j].Seq })

	meta := buildDetailMeta(st, runID, memberID, stepID, memberEvents)

	matched := make([]store.EventRecord, 0)
	for _, ev := range memberEvents {
		if stepID != "" && ev.StepID != stepID {
			continue
		}
		if !matchDetailFilter(ev, f) {
			continue
		}
		matched = append(matched, ev)
	}

	res := DetailResult{
		RunID:          runID,
		MemberID:       memberID,
		StepID:         stepID,
		Filter:         f,
		Meta:           meta,
		Total:          len(matched),
		Page:           page,
		PageSize:       pageSize,
		Items:          []DetailEvent{},
		JournalCorrupt: jst.Corrupt,
	}
	for _, ev := range matched {
		if ev.Truncated {
			res.Truncated = true
			break
		}
	}

	start := len(matched)
	if page-1 <= len(matched)/pageSize {
		start = (page - 1) * pageSize
	}
	end := start + pageSize
	if end > len(matched) {
		end = len(matched)
	}
	for _, ev := range matched[start:end] {
		res.Items = append(res.Items, toDetailEvent(ev))
	}
	res.Events = append([]DetailEvent(nil), res.Items...)
	res.HasMore = end < len(matched)
	if res.HasMore {
		res.NextCursor = matched[end].Seq
	}
	res.Outbox = collectDetailOutbox(st, runID, memberID, stepID, memberEvents)
	return res, nil
}

func buildDetailMeta(st *store.Store, runID, memberID, stepID string, events []store.EventRecord) DetailMeta {
	meta := DetailMeta{}
	// 指定了 stepID 时只使用该 step 的事件元信息，绝不借用其它 step 的耗时或上下文冒充本步。
	var ordered []store.EventRecord
	for _, ev := range events {
		if stepID == "" || ev.StepID == stepID {
			ordered = append(ordered, ev)
		}
	}

	for _, ev := range ordered {
		m := detailDataMap(ev.Data)
		if meta.SessionID == "" {
			if sid := detailString(m, "sessionId", "session_id", "backendSessionId", "backend_session_id"); sid != "" {
				meta.SessionID = sid
			} else if ev.Kind == "session" && strings.TrimSpace(ev.Body) != "" {
				meta.SessionID = strings.TrimSpace(ev.Body)
			}
		}
		if meta.Cwd == "" {
			meta.Cwd = detailString(m, "cwd", "Cwd")
		}
		if meta.Worktree == "" {
			meta.Worktree = detailString(m, "worktree", "workTree")
		}
		if meta.Branch == "" {
			meta.Branch = detailString(m, "branch", "branchName", "branch_name")
		}
		if meta.WorkPackage == "" {
			meta.WorkPackage = detailString(m, "workPackage", "workPackageId", "work_package", "packageId", "package_id")
		}
		if !meta.RoundKnown {
			if round, ok := detailInt64(m, "round", "roundNumber"); ok {
				meta.Round = int(round)
				meta.RoundKnown = true
			}
		}
		if !meta.DurationKnown {
			if dur, ok := detailInt64(m, "duration_ms", "durationMs"); ok {
				meta.DurationMs = dur
				meta.DurationKnown = true
			}
		}
	}

	// 持久化 meta.json 中的 cwd、绑定会话作为补充事实来源（不读内存投影）。
	if m, err := st.LoadMeta(runID); err == nil {
		if meta.Cwd == "" {
			meta.Cwd = m.Cwd
		}
		for _, b := range m.Bindings {
			if string(b.Member) != memberID {
				continue
			}
			if meta.SessionID == "" && b.SessionID != "" {
				meta.SessionID = string(b.SessionID)
			}
			if meta.Cwd == "" {
				meta.Cwd = b.Cwd
			}
		}
	}

	if meta.SessionID == "" {
		meta.SessionNote = "原始事件与持久化绑定未记录 sessionId"
	}
	if meta.Cwd == "" {
		meta.CwdNote = "未记录 cwd"
	}
	if meta.Worktree == "" {
		meta.WorktreeNote = "未记录独立 worktree（或事件未携带该字段）"
	}
	if meta.Branch == "" {
		meta.BranchNote = "原始事件未记录分支名"
	}
	if meta.WorkPackage == "" {
		meta.WorkPackageNote = "未绑定或未记录工作包"
	}
	if !meta.RoundKnown {
		meta.RoundNote = "原始事件未记录轮次"
	}
	if !meta.DurationKnown {
		meta.DurationNote = "原始事件未记录实际耗时（duration_ms），不以首尾时间戳差额冒充"
	}
	return meta
}

// collectDetailOutbox 只从当前成员专属权威 outbox 目录 handoff/members/<memberID>/ 收集已落盘文件，
// 并结合同成员同 step 的 artifact 事件核对 stepID；绝不从 handoff/members/<other>/ 或其它成员目录取同名文件。
func collectDetailOutbox(st *store.Store, runID, memberID, stepID string, events []store.EventRecord) []DetailOutboxRef {
	dir := filepath.Join(st.RunDir(runID), "handoff", "members", memberID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	// 记录事件里显式绑定的 name -> stepID 与 sha256（仅限同 memberID 的事件流）。
	type boundInfo struct{ step, sha string }
	nameSteps := map[string]boundInfo{}
	for _, ev := range events {
		if stepID != "" && ev.StepID != stepID {
			continue
		}
		m := detailDataMap(ev.Data)
		if m == nil {
			continue
		}
		arr, ok := m["artifacts"].([]any)
		if !ok {
			continue
		}
		for _, raw := range arr {
			obj, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if mid := detailString(obj, "memberId", "member"); mid != "" && mid != memberID {
				continue
			}
			name := detailString(obj, "name")
			refStep := detailString(obj, "stepId", "step_id")
			if refStep == "" {
				refStep = ev.StepID
			}
			if name != "" && (stepID == "" || refStep == stepID || refStep == "") {
				nameSteps[name] = boundInfo{step: refStep, sha: detailString(obj, "sha256", "sha")}
			}
		}
	}

	var out []DetailOutboxRef
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		// 排除内部 hash 清单文件（如 outbox-hashes.json），只列业务交付产物。
		if strings.HasPrefix(name, ".") || name == "outbox-hashes.json" {
			continue
		}
		info, bound := nameSteps[name]
		if !bound {
			// 只展示有同成员事件明确引用的产物，避免把未核验来源或内部文件混入。
			continue
		}
		refStep := info.step
		p := filepath.Join(dir, name)
		// 填事件记录的原始 SHA256 供调用方比对，不把后来 step 写入的同名文件冒充原 step 未变。
		out = append(out, DetailOutboxRef{
			MemberID: memberID,
			StepID:   refStep,
			Name:     name,
			Path:     p,
			SHA256:   info.sha,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// CopyPrompt 读取 SealPrompt 落盘的 step 原始 prompt 完整字节，绝不根据当前上下文重新拼接。
func (r *DetailReader) CopyPrompt(runID, stepID string) (string, error) {
	st, err := store.Open(r.root)
	if err != nil {
		return "", fmt.Errorf("打开 prompt 存储: %w", err)
	}
	defer st.Close()
	b, _, err := st.LoadPrompt(runID, stepID)
	if err != nil {
		return "", fmt.Errorf("读取 step %s 原始 prompt: %w", stepID, err)
	}
	return string(b), nil
}

// Feed 从磁盘 feed.jsonl 重放群聊消息前缀，供重开时恢复群聊引用。
func (r *DetailReader) Feed(runID string) ([]store.FeedMessage, error) {
	st, err := store.Open(r.root)
	if err != nil {
		return nil, fmt.Errorf("打开 feed 存储: %w", err)
	}
	defer st.Close()
	msgs, err := st.ReadFeed(runID)
	if err != nil {
		return nil, fmt.Errorf("读取 feed.jsonl: %w", err)
	}
	return msgs, nil
}
