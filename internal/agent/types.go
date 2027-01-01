// Package agent defines the standard-library-only contracts shared by drivers and the engine.
package agent

import (
	"context"
	"encoding/json"
	"time"
)

// SessionID is the entry-issued conversation identity; empty means new.
type SessionID string

// MemberID identifies the member that owns a worktree and outbox.
type MemberID string

// ModelChoice preserves whether a member follows its entry or selected a model.
type ModelChoice struct {
	Mode       string `json:"mode"`
	InstanceID string `json:"instance"`
	Selected   string `json:"selected"`
}

// ModelObserved records the value actually resolved or sent by an entry.
type ModelObserved struct {
	Instance     string `json:"instance"`
	EntryVersion string `json:"entryVersion"`
	SentID       string `json:"sentId"`
	Source       string `json:"source"`
}

// Evidence identifies an observation; it is not proof of an effect's absence.
type Evidence struct {
	Source     string    `json:"source"`
	TestID     string    `json:"testId"`
	Entry      string    `json:"entry"`
	Version    string    `json:"version"`
	Artifact   string    `json:"artifact"`
	ObservedAt time.Time `json:"observedAt"`
}

// StopFacts separates observed facts from unknown effects and unresolved scopes.
// A false boolean means unproven, not that no effect or stop request happened.
type StopFacts struct {
	Requested         bool       `json:"requested"`
	DeliveryReceipt   bool       `json:"deliveryReceipt"`
	ProcessTreeReaped bool       `json:"processTreeReaped"`
	ClosedOutputs     bool       `json:"closedOutputs"`
	ToolEvidence      []Evidence `json:"toolEvidence"`
	EffectEvidence    []Evidence `json:"effectEvidence"`
	UnknownTools      []string   `json:"unknownTools"`
	UnknownEffects    []string   `json:"unknownEffects"`
	UnknownScopes     []string   `json:"unknownScopes"`
	ObservedAt        time.Time  `json:"observedAt"`
}

// NewStopFacts returns facts with all unobserved work explicitly unknown.
func NewStopFacts() StopFacts {
	return StopFacts{
		UnknownTools:   []string{"unobserved"},
		UnknownEffects: []string{"unobserved"},
		UnknownScopes:  []string{"unobserved"},
	}
}

// ProvenStopped requires evidence for delivery, the owned process and its output,
// and leaves tools, effects, and scopes unresolved unless separately established.
// Even all six requirements inside the known boundary do not prove remote effects.
func (f StopFacts) ProvenStopped() bool {
	return f.Requested && f.DeliveryReceipt && f.ProcessTreeReaped && f.ClosedOutputs &&
		f.ObservedAt.After(time.Time{}) &&
		len(f.ToolEvidence) > 0 && len(f.EffectEvidence) > 0 &&
		len(f.UnknownTools) == 0 && len(f.UnknownEffects) == 0 && len(f.UnknownScopes) == 0
}

// ErrKind classifies only errors the driver actually recognized. Empty means unknown.
type ErrKind string

// EventKind is a wire-level driver event, not an engine business verdict.
type EventKind string

// Request describes one turn with its frozen policies and explicit model choice.
type Request struct {
	SessionID string
	MemberID  string
	Cwd       string
	Prompt    string
	Role      RoleSpec
	Schema    json.RawMessage
	Sandbox   SandboxPolicy
	Approval  ApprovalPolicy
	Model     string

	// RunID/IntentID/RepoIdentity/Plan/Gate 由 Engine 的 Runner 注入：Gate 是每次
	// 真实执行（tool/RPC/进程/模型回合）前的写域准入门，驱动拒绝时绝不执行该动作。
	// 非 Engine 编排的独立单轮调用（如 M1 本地直跑）不注入 Gate，行为保持不变。
	RunID        string
	IntentID     string     // 写域预留 IntentID（无预留的步骤为空）
	RepoIdentity string     // 规范仓库身份（路径域换算基准）
	Plan         ActionPlan // 步骤级动作计划
	Gate         AdmitGate
}

// Result preserves the driver's final observations; ExitCode is not proof of effect completion.
type Result struct {
	SessionID string
	Final     string
	ExitCode  int
	Err       error
	ErrKind   ErrKind
	// KnownNoWrites 仅在驱动能证明本次尝试在任何模型任务进程/会话/工具启动前即失败（例如启动前写域准入门
	// 拒绝、入口/只读 help 探针/manifest/策略/cwd/沙箱映射校验失败、或子进程未能启动）时为 true：此时不可能
	// 发生任何任务写入副作用，Engine 可把结果归约为 WriteNone 并释放未使用的写域预留。只读 --version/--help
	// 探针不进入模型回合、不写仓库；只读 outbox 根若已成功准备，仅是由引擎管理的 .coagents/outbox/<member>
	// 目录（不计模型任务写入），准备失败因状态不确定而保守保持 false。执行一旦开始（模型进程/会话已启动，
	// 包括启动后工具级 scope-blocked、握手失败、取消等）必须保持 false，写入状态仍按保守 Unknown。
	KnownNoWrites bool
}

// Caps are independently negotiable protocol and execution capabilities.
type Caps struct {
	JSONStream      bool
	Resume          bool
	OutputSchema    bool
	Sandbox         bool
	ModelOverride   bool
	IntermediateAsk bool
}

// Event is one driver observation. Truncated is reported, never silently repaired.
type Event struct {
	Kind      EventKind
	Seq       int
	At        time.Time
	Text      string
	Tool      string
	Data      json.RawMessage
	Truncated bool
}

// Agent is the adapter boundary for one local programming-agent backend.
type Agent interface {
	Name() string
	Run(ctx context.Context, req Request, ev chan<- Event) (Result, error)
}

// ProbeRequest selects an entry and optional already-deduplicated candidates.
type ProbeRequest struct {
	Path       string
	Candidates []string
	Entry      string
}

// Discoverer probes an entry without interpreting its version as a successful handshake.
type Discoverer interface {
	Probe(ctx context.Context, req ProbeRequest) (ProbeResult, error)
}

// EntryInfo records whether a specific entry, not just its driver, is runnable.
type EntryInfo struct {
	Kind       string
	Version    string
	Exec       string
	Required   bool
	Compatible bool
	Missing    []string
}

// ModelInfo comes from an actual probe or a static list, never an assumed default.
type ModelInfo struct {
	ID        string
	Name      string
	IsDefault bool
	Source    string
}

// AgentStatus is the mutually exclusive installed/runnable status vocabulary.
type AgentStatus string

// ProbeResult contains only observations from the probe; diagnostics must not include credentials.
type ProbeResult struct {
	Found       bool
	Path        string
	Version     string
	RuntimeOK   bool
	Status      AgentStatus
	Entries     []EntryInfo
	Models      []ModelInfo
	Caps        Caps
	Err         string
	HandshakeOK bool
}

// Status classifies only observed installations and successful handshakes.
func (p ProbeResult) Classify() AgentStatus {
	if !p.Found {
		if p.Status == "" {
			return ""
		}
		return AgentUninstalled
	}
	if len(p.Entries) == 0 {
		return p.Status
	}
	var required, incompatible, missingRuntime bool
	for _, entry := range p.Entries {
		if !entry.Required {
			continue
		}
		required = true
		incompatible = incompatible || !entry.Compatible
		missingRuntime = missingRuntime || len(entry.Missing) > 0
	}
	if incompatible || (required && p.Version != "" && !p.HandshakeOK) {
		return AgentBroken
	}
	if !p.RuntimeOK || missingRuntime || (required && p.Version == "") {
		return AgentPendingDriver
	}
	if p.HandshakeOK && p.Version != "" && (required || len(p.Entries) == 0) {
		return AgentAvailable
	}
	return AgentBroken
}

// UninstalledOnly reports an explicit inventory result with no installed instance.
func (p ProbeResult) UninstalledOnly() bool {
	return !p.Found || p.Found && p.Status == AgentUninstalled && !p.HandshakeOK && p.Version == "" && len(p.Entries) == 0
}

// RoleSpec carries the role prompt and policy for this turn.
type RoleSpec struct {
	Prompt   string
	Sandbox  SandboxPolicy
	Approval ApprovalPolicy
	Schema   json.RawMessage
	Owns     []string
}

// SandboxPolicy is the frozen role sandbox policy.
type SandboxPolicy string

// ApprovalPolicy is the frozen role approval policy.
type ApprovalPolicy string

// ErrSessionExpired is only valid after actual protocol evidence identifies it.
const ErrSessionExpired ErrKind = "session-expired"

// Driver events are raw observations, distinct from normalized engine verdicts.
const (
	EventSession    EventKind = "session"
	EventStatus     EventKind = "status"
	EventText       EventKind = "text"
	EventThinking   EventKind = "thinking"
	EventToolCall   EventKind = "tool_call"
	EventToolResult EventKind = "tool_result"
	EventPlan       EventKind = "plan"
	EventFinal      EventKind = "final"
	EventError      EventKind = "error"
)

// AgentStatus values. Discovery, not a process exit, decides which value applies.
const (
	AgentAvailable     AgentStatus = "available"
	AgentBroken        AgentStatus = "broken"
	AgentPendingDriver AgentStatus = "pending-driver"
	AgentUninstalled   AgentStatus = "uninstalled"
)
