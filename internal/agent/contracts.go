package agent

import "encoding/json"

// 这些是角色与交接的原始数据契约；校验和规范化由相应的规则包负责。

// RoleDecl is the authored role declaration before compilation.
type RoleDecl struct {
	ID          string
	Name        string
	Description string
	Sandbox     string
	Approval    string
	Agent       string
	Model       string
	Schema      string
	Prompt      string
	Owns        []string
	Members     []MemberDecl
	Disabled    bool
}

// MemberDecl is one independently modelled member in a role declaration.
type MemberDecl struct {
	ID    string
	Agent string
	Model string
}

// FrozenRole preserves the complete role prompt and its policies.
type FrozenRole struct {
	RoleID       string          `json:"roleId"`
	Prompt       string          `json:"prompt"`
	PromptDigest string          `json:"promptDigest,omitempty"`
	Sandbox      SandboxPolicy   `json:"sandbox"`
	Approval     ApprovalPolicy  `json:"approval"`
	Schema       json.RawMessage `json:"schema,omitempty"`
	SchemaName   string          `json:"schemaName,omitempty"`
	Owns         []string        `json:"owns,omitempty"`
	Member       MemberID        `json:"member"`
	AgentID      string          `json:"agentId,omitempty"`
	Model        ModelChoice     `json:"model"`
	Disabled     bool            `json:"disabled,omitempty"`
}

// ToRoleSpec converts a frozen member rule into the per-turn role policy.
func (f FrozenRole) ToRoleSpec() RoleSpec {
	return RoleSpec{
		Prompt:   f.Prompt,
		Sandbox:  f.Sandbox,
		Approval: f.Approval,
		Schema:   append(json.RawMessage(nil), f.Schema...),
		Owns:     append([]string(nil), f.Owns...),
	}
}

// SessionBinding keeps only actually obtained session and entry facts.
type SessionBinding struct {
	Member        MemberID
	AgentID       string
	ModelChoice   ModelChoice
	ModelObserved ModelObserved
	Driver        string
	SessionID     SessionID
	Cwd           string
}

// FrozenRules is the compiled immutable session policy.
type FrozenRules struct {
	ID      string
	Roles   []FrozenRole
	Binding []SessionBinding
	Merge   string
	Digest  string
}

// RawHandoff retains exact source bytes alongside decoded values.
type RawHandoff struct {
	SpecBytes    []byte
	PlanBytes    []byte
	ReviewBytes  []byte
	VerdictBytes []byte
}

// Clone returns a handoff owning its raw slices so callers cannot alter stored input.
func (h RawHandoff) Clone() RawHandoff {
	return RawHandoff{
		SpecBytes:    cloneBytes(h.SpecBytes),
		PlanBytes:    cloneBytes(h.PlanBytes),
		ReviewBytes:  cloneBytes(h.ReviewBytes),
		VerdictBytes: cloneBytes(h.VerdictBytes),
	}
}

// SpecPrefix reports the beginning of an original spec without trimming its bytes.
func (h RawHandoff) SpecPrefix() string {
	return string(h.SpecBytes[:min(5, len(h.SpecBytes))])
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	return append([]byte{}, b...)
}

// Package is one plan's work package. Its imported contract uses ac, not ACs.
type Package struct {
	ID       string   `json:"id"`
	Goal     string   `json:"goal"`
	Owns     []string `json:"owns"`
	Depends  []string `json:"depends"`
	ACs      []string `json:"ac"`
	Assignee string   `json:"assignee"`
}

// WorkPackage is the same contract in its canonical spelling.
type WorkPackage Package

// Plan is the authored plan document.
// ReviewAll 为 true 时，自动派发为每个包的每个可用只读 reviewer 各建一个覆盖该包全部 AC 的冗余分片；
// 默认 false 保持每包单分片、包间轮转 reviewer。只由自动 plan 校验/派发消费，不改变 plan 原件。
// FinalVerdict 为 true 时，自动 plan 的全部工作包 published 后由 Engine 自动排队一个只读 analyst 终验步；
// 默认 false 完全保持旧行为。只由自动 plan 校验/派发消费，不改变 plan 原件。
type Plan struct {
	Packages     []WorkPackage `json:"packages"`
	ReviewAll    bool          `json:"reviewAll,omitempty"`
	FinalVerdict bool          `json:"finalVerdict,omitempty"`
}

// Question asks for a specific answer; blocking questions cannot be split until answered.
type Question struct {
	ID       string   `json:"id"`
	Text     string   `json:"text"`
	Options  []string `json:"options"`
	Blocking bool     `json:"blocking"`
}

// Questions is the structured report of questions.
type Questions struct {
	Questions []Question `json:"questions"`
}

// IssueRef scopes an issue ID to its member, not a concatenated identifier.
type IssueRef struct {
	Member  MemberID `json:"member"`
	IssueID string   `json:"issueId"`
}

// Issue is one reviewer finding.
type Issue struct {
	ID         string `json:"id"`
	Severity   string `json:"severity"`
	File       string `json:"file"`
	Line       int    `json:"line"`
	AC         string `json:"ac"`
	Title      string `json:"title"`
	Detail     string `json:"detail"`
	Suggestion string `json:"suggestion"`
}

// Review is the authored review document, not a normalized verdict.
type Review struct {
	Verdict string  `json:"verdict"`
	Summary string  `json:"summary"`
	Issues  []Issue `json:"issues"`
}

// VerdictItem is one AC's evidence-backed result.
type VerdictItem struct {
	AC       string `json:"ac"`
	Pass     bool   `json:"pass"`
	Evidence string `json:"evidence"`
}

// Verdict is a normalized review result.
type Verdict struct {
	Items   []VerdictItem `json:"items"`
	Overall string        `json:"overall"`
}

// Report records member results and failure evidence without semantic guessing.
type Report struct {
	WorkPackage   string   `json:"workPackage"`
	Summary       string   `json:"summary"`
	Changes       []string `json:"changes"`
	StderrSummary string   `json:"stderrSummary"`
	Verification  []string `json:"verification"`
}

// Approval preserves the user's answer, including an unanswered request.
type Approval struct {
	ID      string
	Request string
	Action  string
	Scope   string
	Policy  string
	Answer  *bool
}

// HostRequest is an unsolicited request from the agent to the ACP host.
type HostRequest struct {
	ID          string          `json:"id"`
	Kind        string          `json:"kind"`
	Args        json.RawMessage `json:"args"`
	ToolID      string          `json:"toolId"`
	StepID      string          `json:"stepId"`
	MemberID    string          `json:"memberId"`
	WorkspaceID string          `json:"workspaceId"`
}

// HostReply leaves the protocol ID open to the negotiated wire representation.
type HostReply struct {
	ID     any             `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *HostError      `json:"error,omitempty"`
}

// HostError is a protocol failure, not a successful fallback.
type HostError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// HostPolicy records negotiated, enforced capabilities, separately from driver Caps.
type HostPolicy struct {
	ReadFiles         bool
	WriteFiles        bool
	Terminal          bool
	RequestPermission bool
	WritableRoots     []string
	ApprovalID        string
}

// DomainKey names a concrete resource whose shared effects can conflict.
type DomainKey struct {
	Kind     string `json:"kind"` // repo | path | deps
	Identity string `json:"identity"`
	Resource string `json:"resource"`
}

// DomainSet is not a proof of a complete finite scope unless Complete is true.
type DomainSet struct {
	Complete       bool        `json:"complete"`
	Keys           []DomainKey `json:"keys"`
	EvidenceRef    string      `json:"evidenceRef"`
	DeclarationRef string      `json:"declarationRef"`
	UnknownCause   string      `json:"unknownCause"`
}

// A zero-value DomainSet has unknown completeness. Absence of keys only
// describes the set already observed; it cannot manufacture complete scope.

// ActionPlan describes the declared tool action before execution or admission.
type ActionPlan struct {
	ID           string
	MemberID     string
	EntryProfile string
	Tool         string
	Operation    string
	ReadKeys     DomainSet
	WriteKeys    DomainSet
	ApprovalID   string
}
