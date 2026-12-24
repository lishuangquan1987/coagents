package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// 群聊消息作者与类型常量。
const (
	// AuthorUser 是用户消息的作者标识。
	AuthorUser = "user"
	// AuthorSystem 是系统消息的作者标识，绝不冒用成员身份。
	AuthorSystem = "system"
	// KindUserInput 是用户任务原文/追加指令的消息类型。
	KindUserInput = "user-input"
	// KindAnswer 是用户对问题卡的回答消息类型。
	KindAnswer = "answer"
	// KindSystem 是系统事件消息类型。
	KindSystem = "system"
	// KindCoderFact 是 coder 成员事实摘要的消息类型。
	KindCoderFact = "coder-result"
	// KindReviewFact 是 reviewer 成员事实摘要的消息类型。
	KindReviewFact = "review-result"
	// KindSpec 是主智能体 spec 正文的消息类型。
	KindSpec = "spec"
)

const maxTitleRunes = 60

// ErrFeedIDConflict 表示同一 run 内已存在相同 ID 的群聊消息，但语义内容不同；
// 此时 Append 绝不静默返回旧消息或覆盖，调用方必须显式处理。
var ErrFeedIDConflict = errors.New("feed message ID conflict")

// Message 是群聊展示数据的一条消息；正文始终保留全文，Refs 绑定真实 run/message/event 引用。
type Message struct {
	ID                string    `json:"id"`
	RunID             string    `json:"runId"`
	Author            string    `json:"author"`
	Kind              string    `json:"kind"`
	Role              string    `json:"role,omitempty"`
	Summary           string    `json:"summary,omitempty"`
	Body              string    `json:"body"`
	Refs              []string  `json:"refs,omitempty"`
	CollapseByDefault bool      `json:"collapseByDefault"`
	At                time.Time `json:"at"`
}

// CoderResultFact 是引擎已知的 coder 结构化结果事实（非模型自评散文）。
type CoderResultFact struct {
	WorkPackage string
	Commit      string
	FileCount   int
	TestsPassed bool
	TestsKnown  bool
	StepID      string
	EventID     string
	ExtraLine   string
}

// ReviewFact 是引擎已知的 review 结构化计数事实。
type ReviewFact struct {
	Verdict  string
	Blocker  int
	Major    int
	Minor    int
	Artifact string
	Member   string
	StepID   string
	EventID  string
	IssueIDs []string
}

// QuestionsDigest 计算 questions.json 原始字节的 sha256 版本摘要。
func QuestionsDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ValidMessageAuthor 判断 author 是否为 user、system 或合法成员 ID。
// 成员 ID 形如 role.name（如 analyst.analyst、coder.coder-1、reviewer.r1），
// 角色段不能冒用 system/user，名称段非空且不含路径分隔符或空白。
func ValidMessageAuthor(author string) bool {
	if author == AuthorUser || author == AuthorSystem {
		return true
	}
	rolePart, namePart, ok := strings.Cut(author, ".")
	if !ok || rolePart == "" || namePart == "" {
		return false
	}
	if rolePart == AuthorSystem || rolePart == AuthorUser || strings.Contains(rolePart, ".") {
		return false
	}
	if !validIDSegment(rolePart) {
		return false
	}
	if strings.HasPrefix(namePart, ".") || strings.HasSuffix(namePart, ".") || strings.Contains(namePart, "..") {
		return false
	}
	return validIDSegment(namePart)
}

func validIDSegment(s string) bool {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.' || r == '-' || r == '_':
		default:
			return false
		}
	}
	return s != "" && s != "." && s != ".."
}

// ShouldCollapseBody 判断正文是否超过默认折叠阈值（>6 行或 >600 字）。
func ShouldCollapseBody(body string) bool {
	return strings.Count(body, "\n")+1 > 6 || utf8.RuneCountInString(body) > 600
}

// Feed 负责把群聊消息追加写入 feed.jsonl 并从中重放恢复，不调用任何模型。
type Feed struct {
	st *store.Store
}

// NewFeed 创建绑定持久化 Store 的群聊 Feed。
func NewFeed(st *store.Store) *Feed { return &Feed{st: st} }

// Append 追加一条消息到 run 的 feed.jsonl。
// 相同 ID 已存在时：Author/RunID/Kind/Role/Body/Refs 语义内容相同则幂等返回已有消息（不重复写行，
// Summary/CollapseByDefault 为派生展示字段、At 为时间，均不参与比较）；语义内容不同则返回包装
// ErrFeedIDConflict 的错误且不写行，绝不静默返回旧消息掩盖丢失。
// 折叠展开等 UI 本地状态不进入此结构；CollapseByDefault 是消息自身的静态默认折叠元数据。
func (f *Feed) Append(m Message) (Message, error) {
	if f == nil || f.st == nil {
		return Message{}, errors.New("feed store is nil")
	}
	if m.RunID == "" || m.ID == "" {
		return Message{}, errors.New("message runID and id must not be empty")
	}
	if !ValidMessageAuthor(m.Author) {
		return Message{}, fmt.Errorf("invalid message author %q: 只能是 user、system 或合法成员 ID", m.Author)
	}
	existing, err := f.Read(m.RunID)
	if err != nil {
		return Message{}, err
	}
	for _, prev := range existing {
		if prev.ID == m.ID {
			if feedMessageSameContent(prev, m) {
				return prev, nil
			}
			return Message{}, fmt.Errorf("%w: run %s message %s already exists with different content", ErrFeedIDConflict, m.RunID, m.ID)
		}
	}
	if m.At.IsZero() {
		m.At = time.Now().UTC()
	}
	if m.Summary == "" && m.Kind != KindUserInput && m.Kind != KindAnswer {
		m.Summary = shortTitle(m.Body, m.Kind)
	}
	if m.CollapseByDefault || ShouldCollapseBody(m.Body) {
		m.CollapseByDefault = true
	}
	data, err := json.Marshal(m)
	if err != nil {
		return Message{}, fmt.Errorf("encode feed message metadata: %w", err)
	}
	// 只有形如 step ID 的引用才绑定为 Store.FeedMessage.StepID；event:/artifact:/detail: 等引用不冒充步骤。
	stepID := ""
	for _, r := range m.Refs {
		if r == "" || strings.Contains(r, ":") {
			continue
		}
		stepID = r
		break
	}
	saved, err := f.st.AppendFeed(m.RunID, store.FeedMessage{
		ID:     m.ID,
		Time:   m.At,
		Member: m.Author,
		RoleID: m.Role,
		StepID: stepID,
		Kind:   m.Kind,
		Body:   m.Body,
		Data:   data,
	})
	if err != nil {
		return Message{}, fmt.Errorf("append feed.jsonl for run %s: %w", m.RunID, err)
	}
	if saved.ID == "" {
		saved.ID = m.ID
	}
	return m, nil
}

// feedMessageSameContent 比较消息的语义内容；派生展示字段（Summary/CollapseByDefault）与时间 At 不参与。
func feedMessageSameContent(a, b Message) bool {
	if a.RunID != b.RunID || a.Author != b.Author || a.Kind != b.Kind || a.Role != b.Role || a.Body != b.Body {
		return false
	}
	if len(a.Refs) != len(b.Refs) {
		return false
	}
	for i := range a.Refs {
		if a.Refs[i] != b.Refs[i] {
			return false
		}
	}
	return true
}

// Read 从 feed.jsonl 恢复该 run 的全部消息（重开命源，不调用模型）。
// 任何非空坏行由 Store.ReadFeed 返回包装 ErrFeedCorrupt 的错误（含 run/行号），此处 %w 透传，
// 绝不把截断前缀当完整历史返回；调用方必须检查 err（DetailReader.Feed/workbench 均先判 err）。
func (f *Feed) Read(runID string) ([]Message, error) {
	if f == nil || f.st == nil {
		return nil, errors.New("feed store is nil")
	}
	raw, err := f.st.ReadFeed(runID)
	if err != nil {
		return nil, fmt.Errorf("read feed.jsonl for run %s: %w", runID, err)
	}
	out := make([]Message, 0, len(raw))
	for _, rm := range raw {
		var m Message
		if len(rm.Data) > 0 {
			if err := json.Unmarshal(rm.Data, &m); err != nil {
				return nil, fmt.Errorf("decode feed message %s metadata: %w", rm.ID, err)
			}
		}
		m.ID = rm.ID
		m.RunID = runID
		if m.Author == "" {
			m.Author = rm.Member
		}
		if m.Role == "" {
			m.Role = rm.RoleID
		}
		m.Kind = rm.Kind
		m.Body = rm.Body
		m.At = rm.Time
		if m.Summary == "" && m.Kind != KindUserInput && m.Kind != KindAnswer {
			m.Summary = shortTitle(m.Body, m.Kind)
		}
		out = append(out, m)
	}
	return out, nil
}

func shortTitle(body, fallback string) string {
	first := body
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = first[:i]
	}
	first = strings.TrimSpace(first)
	runes := []rune(first)
	if len(runes) > maxTitleRunes {
		return string(runes[:maxTitleRunes]) + "…"
	}
	if first == "" {
		return fallback
	}
	return first
}

// FeedProjector 把结构化业务事实投影成群聊展示 Message（纯函数，不从正文解析作者或状态）。
type FeedProjector struct{}

// Lead 投影主智能体 lead 的全文消息：Body 一字不差保留原文，Summary 仅作标题式标识。
func (FeedProjector) Lead(runID, author, role, kind, title, body string, refs []string) Message {
	if title == "" {
		title = shortTitle(body, kind)
	}
	if role == "" {
		role, _, _ = strings.Cut(author, ".")
	}
	return Message{
		ID:                newMessageID(runID, author, kind),
		RunID:             runID,
		Author:            author,
		Kind:              kind,
		Role:              role,
		Summary:           title,
		Body:              body,
		Refs:              append([]string(nil), refs...),
		CollapseByDefault: ShouldCollapseBody(body),
		At:                time.Now().UTC(),
	}
}

// CoderResult 用引擎已知事实构造 ≤3 行的 coder 摘要消息；原始工具输出留在详情事件不进群聊摘要。
// Commit 为空、FileCount<=0 或 TestsKnown=false 都表示该事实不可得，不写成 0 个文件或自测结论。
func (FeedProjector) CoderResult(runID, author string, fact CoderResultFact) Message {
	refs := nonEmptyStrings(fact.StepID, fact.EventID)
	head := fact.WorkPackage + " 完成"
	parts := []string{head}
	if fact.Commit != "" {
		parts = append(parts, "commit "+fact.Commit)
	}
	if fact.FileCount > 0 {
		parts = append(parts, fmt.Sprintf("%d 个文件", fact.FileCount))
	}
	if fact.TestsKnown {
		if fact.TestsPassed {
			parts = append(parts, "自测通过")
		} else {
			parts = append(parts, "自测未通过")
		}
	}
	line1 := strings.Join(parts, " · ")
	body := line1
	refs = append(refs, "detail:"+runID)
	if fact.ExtraLine != "" {
		line2 := strings.Split(fact.ExtraLine, "\n")[0]
		body = line1 + "\n" + line2
	}
	return Message{
		ID:      newMessageID(runID, author, KindCoderFact),
		RunID:   runID,
		Author:  author,
		Kind:    KindCoderFact,
		Role:    roleOfMember(author),
		Summary: line1,
		Body:    body,
		Refs:    refs,
		At:      time.Now().UTC(),
	}
}

// ReviewResult 用引擎已知计数构造 ≤3 行的 review 摘要消息。
func (FeedProjector) ReviewResult(runID, author string, fact ReviewFact) Message {
	line1 := fmt.Sprintf("审查未通过：%d blocker、%d major、%d minor", fact.Blocker, fact.Major, fact.Minor)
	if (fact.Verdict == "pass" || fact.Verdict == "approve") && fact.Blocker == 0 {
		line1 = fmt.Sprintf("审查通过：0 blocker、%d major、%d minor", fact.Major, fact.Minor)
	}
	refs := nonEmptyStrings(fact.StepID, fact.EventID)
	if fact.Artifact != "" {
		refs = append(refs, "artifact:"+fact.Artifact)
	}
	refs = append(refs, "detail:"+runID)
	body := line1
	if len(fact.IssueIDs) > 0 {
		// Issue ID 来自已验证 review.json 的真实 issues，仅作问题定位，不把模型自评正文当统计。
		body = line1 + "\n问题：" + strings.Join(fact.IssueIDs, "、")
	}
	return Message{
		ID:      newMessageID(runID, author, KindReviewFact),
		RunID:   runID,
		Author:  author,
		Kind:    KindReviewFact,
		Role:    roleOfMember(author),
		Summary: line1,
		Body:    body,
		Refs:    refs,
		At:      time.Now().UTC(),
	}
}

// System 构造作者明确为 system 的系统消息，绝不伪装成某个成员。
func (FeedProjector) System(runID, kind, text string, refs []string) Message {
	return Message{
		ID:      newMessageID(runID, AuthorSystem, KindSystem),
		RunID:   runID,
		Author:  AuthorSystem,
		Kind:    KindSystem,
		Role:    "",
		Summary: shortTitle(text, kind),
		Body:    text,
		Refs:    append([]string(nil), refs...),
		At:      time.Now().UTC(),
	}
}

// User 记录用户原话/回答/追加全文，Author 固定为 user。
func (FeedProjector) User(runID, kind, text string, refs []string) Message {
	if kind == "" {
		kind = KindUserInput
	}
	return Message{
		ID:     newMessageID(runID, AuthorUser, kind),
		RunID:  runID,
		Author: AuthorUser,
		Kind:   kind,
		Body:   text,
		Refs:   append([]string(nil), refs...),
		At:     time.Now().UTC(),
	}
}

func roleOfMember(author string) string {
	role, _, _ := strings.Cut(author, ".")
	return role
}

func nonEmptyStrings(in ...string) []string {
	var out []string
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func newMessageID(runID, author, kind string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d", runID, author, kind, time.Now().UTC().UnixNano())))
	return hex.EncodeToString(sum[:8])
}

// QuestionAnswerPayload 是 questions.answer 命令的载荷，绑定 RequestID 与问题版本摘要。
type QuestionAnswerPayload struct {
	RequestID string            `json:"requestId"`
	Digest    string            `json:"digest"`
	Answers   map[string]string `json:"answers"`
}

// ValidateQuestionAnswers 校验选项合法性及所有 blocking 问题均已作答；返回是否允许提交继续。
func ValidateQuestionAnswers(qs []agent.Question, answers map[string]string) error {
	for _, q := range qs {
		ans, has := answers[q.ID]
		ans = strings.TrimSpace(ans)
		if q.Blocking && (!has || ans == "") {
			return fmt.Errorf("阻塞问题 %s 尚未回答，不能拆解进入下一步", q.ID)
		}
		if ans == "" {
			continue
		}
		if len(q.Options) > 0 {
			found := false
			for _, opt := range q.Options {
				if ans == opt {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("问题 %s 的答案 %q 不在给定选项中", q.ID, ans)
			}
		}
	}
	return nil
}
