package engine

import (
	"context"
	"encoding/json"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// 步骤生命周期状态。
const (
	StepQueued      = "queued"
	StepRunning     = "running"
	StepCancelling  = "cancelling"
	StepDone        = "done"
	StepFailed      = "failed"
	StepCancelled   = "cancelled"
	StepNeedsHuman  = "needs-human"
	StepInterrupted = "interrupted"
	StepAbandoned   = "abandoned"
)

// 工作包调度与闭环状态。published 表示已确认合入当前 mission 分支；
// awaiting-acceptance 表示人工复核接管已登记 ManualOnly 待验收候选、尚未确认合并。
const (
	PkgPending        = "pending"
	PkgRunning        = "running"
	PkgAwaitingReview = "awaiting-review"
	PkgReviewing      = "reviewing"
	PkgReworking      = "reworking"
	PkgPassed         = "passed"
	// PkgAwaitingAcceptance 仅由 manual.approve 登记 ManualOnly 待验收候选后使用：ReviewPassed 保持 false，
	// 等待用户再用 package.merge 确认合并；不计入自动审查通过。
	PkgAwaitingAcceptance = "awaiting-acceptance"
	PkgPublished          = "published"
	PkgDone               = "done"
	PkgNeedsHuman         = "needs-human"
)

// 步骤业务类型，决定执行完成后的归约路径。
const (
	StepKindInitial   = "initial"
	StepKindRework    = "rework"
	StepKindRepair    = "repair"
	StepKindReview    = "review"
	StepKindColdStart = "cold-start"
	StepKindContinue  = "continue"
	StepKindResume    = "resume"
)

// 写入观察状态：只有显式 "none" 才证明本轮没有发生代码写入。
const (
	WriteNone    = "none"
	WriteWritten = "written"
	WriteUnknown = "unknown"
)

// Runner 在独立协程中执行 Step，并通过 emit 回报过程观察（如送达回执、写入观察）。
// Run 返回后 Engine 收到一次终结 StepEvent；长任务绝不能直接在 Engine loop 中执行。
type Runner interface {
	Run(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error)
}

// RunnerFunc 允许用普通函数构造 Runner（用于测试夹具与轻量适配）。
type RunnerFunc func(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error)

// Run 实现 Runner 接口。
func (f RunnerFunc) Run(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
	return f(ctx, spec, emit)
}

// StepSpec 是一次 Step 固定不变的输入绑定：成员、cwd、worktree、包、规则摘要与 ActionPlan。
// SessionID 是工作会话 ID；BackendSessionID 是对应 CLI/驱动的后端会话 ID（空表示新建）。
type StepSpec struct {
	ID                         string
	ScopeIntentID              string // 非空时沿用已有写域预留：冷启动承接原步骤、rework/resume 继承共享预留，或显式共享 ScopeDir 的 Engine 首次预留时固化的数据根命名空间 ID
	RunID                      string
	SessionID                  string
	MemberID                   agent.MemberID
	RoleID                     string
	Cwd                        string
	Worktree                   string
	WorkPackageID              string
	Round                      int
	AgentID                    string
	Driver                     string
	Entry                      string
	EntryVersion               string
	BackendSessionID           string
	Model                      string
	RepoIdentity               string // 规范仓库身份：launchStep 注入，供准入门把宿主绝对路径键换算回仓库相对域
	Prompt                     string
	RolePrompt                 string
	Approval                   string
	RoleOwns                   []string
	Schema                     json.RawMessage
	Sandbox                    string
	ActionPlan                 agent.ActionPlan
	Owns                       []string // 仓库工作包 owns（写域声明）
	OutboxOwns                 []string // 角色冻结 Owns（outbox/<file> 白名单）
	Depends                    []string
	Kind                       string
	Origin                     string // new | resume | cold-start
	ColdStarted                bool
	PriorSessionID             string
	IsRepair                   bool
	RepairOf                   string
	ReworkAttempt              int
	TargetReview               bool
	HandoffInput               map[string][]byte
	RequestedCwdCheck          string
	RequestedEntryCheck        string
	RequestedEntryVersionCheck string
	FrozenRulesDigest          string
	ReadOnly                   bool
	// ShardID/ReviewRound 是 P7 自动审阅步骤对 ReviewShardSpec.ShardID 与写者完成时 pkg.CodeVersion 的绑定；
	// 旧步骤/普通步骤保持零值（P7b 只定义字段，自动审阅派发与 gated submit 由 P7c 接入）。
	ShardID     string
	ReviewRound int
}

// Step 是一次已登记步骤的状态记录，StepSpec 在创建后固定不变。
type Step struct {
	StepSpec
	Reason          string `json:"reason,omitempty"`
	Status          string
	CancelRequested bool
	Delivered       bool
	WriteState      string
	Final           string
	Err             string
	ErrKind         agent.ErrKind
	ExitCode        int
	Artifacts       []ArtifactRecord
	ResultSessionID string
	StopFacts       *agent.StopFacts `json:"stopFacts,omitempty"`
	CreatedAt       time.Time
	StartedAt       time.Time
	FinishedAt      time.Time
	Seq             int
}

func nowUTC() time.Time { return time.Now().UTC() }

// ArtifactRecord 记录本步从白名单 outbox 收集回权威 handoff 的文件与原 hash。
type ArtifactRecord struct {
	Name string `json:"name"`
	Path string `json:"path"`
	// SnapshotPath 是每步独立、不可变的权威证据副本（<runDir>/step-artifacts/<sha256(stepID)>/<rel>）。
	// Path 仍是既有 canonical 最新副本（handoff/members/<memberID>/<rel>，供 detail/latest 等旧读取沿用）；
	// 同一成员后续步骤写入同名文件会覆盖 canonical，SnapshotPath 则始终保留本步原件且按本 record 的 SHA256 校验。
	// 旧数据为空时，终验读取回退 Path（向后兼容）。
	SnapshotPath string    `json:"snapshotPath,omitempty"`
	SourcePath   string    `json:"sourcePath"`
	SHA256       string    `json:"sha256"`
	Size         int64     `json:"size"`
	StepID       string    `json:"stepId"`
	Collected    time.Time `json:"collectedAt"`
}

// StepResult 是 Runner 执行一轮后的返回观察，不直接等同业务通过。
type StepResult struct {
	SessionID    string           `json:"sessionId,omitempty"`
	Final        string           `json:"final,omitempty"`
	Err          error            `json:"-"`
	ErrKind      agent.ErrKind    `json:"errKind,omitempty"`
	ExitCode     int              `json:"exitCode"`
	WriteState   string           `json:"writeState,omitempty"`
	Delivered    bool             `json:"delivered"`
	StopFacts    *agent.StopFacts `json:"stopFacts,omitempty"`
	ReviewRaw    json.RawMessage  `json:"reviewRaw,omitempty"`
	Cwd          string           `json:"cwd,omitempty"`
	Entry        string           `json:"entry,omitempty"`
	EntryVersion string           `json:"entryVersion,omitempty"`
	Artifacts    []string         `json:"artifacts,omitempty"`
	ColdStarted  bool             `json:"coldStarted"`
}

// StepEvent 是回流到 Engine evCh 的观察事件（runner 过程事件或外部投递的审查观察）。
type StepEvent struct {
	RunID      string           `json:"runId,omitempty"`
	StepID     string           `json:"stepId,omitempty"`
	MemberID   agent.MemberID   `json:"memberId,omitempty"`
	Kind       string           `json:"kind"`
	WriteState string           `json:"writeState,omitempty"`
	SessionID  string           `json:"sessionId,omitempty"`
	Cwd        string           `json:"cwd,omitempty"`
	ErrKind    agent.ErrKind    `json:"errKind,omitempty"`
	Err        string           `json:"err,omitempty"`
	Final      string           `json:"final,omitempty"`
	ReviewRaw  json.RawMessage  `json:"reviewRaw,omitempty"`
	Delivered  bool             `json:"delivered,omitempty"`
	StopFacts  *agent.StopFacts `json:"stopFacts,omitempty"`
	Data       json.RawMessage  `json:"data,omitempty"`
	At         time.Time        `json:"at,omitempty"`
}

// 公开过程事件类型；终结事件由 Engine 在 Runner.Run 返回后内部生成。
const (
	// EvStepStarted 步骤启动观察事件。
	EvStepStarted = "started"
	// EvDelivered 打回 prompt 已送达后端会话的回执事件。
	EvDelivered = "delivered"
	// EvWriteObserved 工具/执行器观察到实际代码写入的事件。
	EvWriteObserved = "write-observed"
	// EvProgress 普通流式进度事件（只记录不改业务终态）。
	EvProgress = "progress"
	// EvStopFacts 携带 StopFacts 停止事实的事件。
	EvStopFacts = "stop-facts"
)

// Command 是对外提交给 Engine 串行循环的命令，ID 为持久化幂等键。
type Command struct {
	ID              string
	SessionID       string
	RunID           string
	MemberID        agent.MemberID
	Kind            string
	ExpectedVersion uint64
	Payload         json.RawMessage
}

// CommandResult 是命令处理完成后的同步回复；重复同内容命令返回第一次结果。
type CommandResult struct {
	CommandID string   `json:"commandId,omitempty"`
	Accepted  bool     `json:"accepted"`
	Duplicate bool     `json:"duplicate"`
	Version   uint64   `json:"version"`
	SessionID string   `json:"sessionId,omitempty"`
	RunID     string   `json:"runId,omitempty"`
	StepID    string   `json:"stepId,omitempty"`
	StepIDs   []string `json:"stepIds,omitempty"`
	Status    string   `json:"status,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	// Warnings 记录业务操作已生效但群聊 feed 消息未落盘等非致命告警；随命令结果一并持久化到 ledger。
	Warnings    []string          `json:"warnings,omitempty"`
	RulesDigest string            `json:"rulesDigest,omitempty"`
	FrozenRules agent.FrozenRules `json:"frozenRules"`
	Data        json.RawMessage   `json:"data,omitempty"`
}

// 命令 Kind 常量。
const (
	// CmdSessionStart 创建并冻结工作会话规则、写入快照与首个 run。
	CmdSessionStart = "session.start"
	// CmdContinue 按同一冻结规则在工作会话上发起新一轮 run。
	CmdContinue = "session.continue"
	// CmdFinishRun 结束当前 run 交付但保持工作会话可继续对话。
	CmdFinishRun = "run.finish"
	// CmdSubmitStep 提交一个单步执行请求。
	CmdSubmitStep = "step.submit"
	// CmdRetryRework 在未消耗打回额度（确认未写代码）且可重试时显式重派打回；P4d 卡片 retry 复用本命令，
	// Command.RunID 为权威绑定（无 active 回退），payload.RunID 可空但非空须一致。
	CmdRetryRework = "rework.retry"
	// CmdSubmitPackages 提交一批工作包进入调度队列。
	CmdSubmitPackages = "packages.submit"
	// CmdCancelStep 请求取消指定步骤（未证实停止不释放锁）。
	CmdCancelStep = "step.cancel"
	// CmdResumeStep 用户显式恢复步骤（已取消步骤需显式确认）。
	CmdResumeStep = "step.resume"
	// CmdSubmitReview 提交一份 review.json 原文，由 Engine 做协议校验与业务归约。
	CmdSubmitReview = "review.submit"
	// CmdPublishPackage 确认某已通过包合并入 mission 分支并放行后续依赖。
	CmdPublishPackage = "package.publish"
	// CmdAbandonStop 携带 ConfirmAbandon 显式确认放弃等待（不消 tombstone）。
	CmdAbandonStop = "stop.abandon"
	// CmdQuestionAnswer 携带 QuestionAnswerPayload 回答该 run 的 pending 问题，并在同一 run 为原提问成员续步。
	CmdQuestionAnswer = "questions.answer"
	// CmdManualApprove 携带 ManualApprovePayload 登记人工复核接管的 ManualOnly 待验收候选（不合并、不计入自动通过）。
	CmdManualApprove = "manual.approve"
	// CmdPackageMerge 携带 PackageMergePayload 对 work=manual 的已登记待验收候选执行一次真实 Git 合并。
	CmdPackageMerge = "package.merge"
	// CmdManualRework 携带 ManualReworkPayload 发起人工打回（P4d-2）：仅 work=manual、未发布候选；
	// 先经 Engine 取消 helper 取消该包在飞步骤并等待 StopFacts/Scope Settled，再创建同成员 StepKindResume
	// 续改（不耗自动打回轮次）。Command.RunID 为权威绑定，payload.RunID 可空但非空须一致。
	CmdManualRework = "manual.rework"
	// CmdUpdateRules 请求修改会话规则（冻结后拒绝并返回冻结值）。
	CmdUpdateRules = "session.update-rules"
	// CmdChangeModel 请求切换模型（冻结后拒绝并返回冻结值）。
	CmdChangeModel = "session.change-model"
	// CmdChangeRole 请求切换角色（冻结后拒绝并返回冻结值）。
	CmdChangeRole = "session.change-role"
	// CmdAddMember 请求加入成员（冻结后拒绝并返回冻结值）。
	CmdAddMember = "session.add-member"
)

// 命令 Payload 类型。
type (
	// StartSessionPayload 在首次有效输入时建立冻结会话与首个 run；UserInput 或 Prompt 非空时
	// 还在同一命令内建立首个 step。
	StartSessionPayload struct {
		RunID       string
		Dir         string
		Cwd         string
		Repo        string
		MissionRef  string
		DefaultRole string
		GroupName   string
		WorkMerge   string
		MergeConfig string
		MaxRounds   int
		FrozenRules agent.FrozenRules
		Packages    []agent.WorkPackage
		// ReviewShards 按工作包声明必需审阅分片；缺省为空时保持旧单审路径（work=auto 不自动合并）。
		ReviewShards map[string][]ReviewShardSpec
		Handoff      map[string][]byte
		Bindings     []agent.SessionBinding
		// UserInput 是群聊用户首条输入原文：非空时逐字节写入新 run 的 feed.jsonl（不 trim、不改换行）。
		UserInput string
		// Prompt 是传给 Runner 的首步原始 prompt；为空时取 UserInput（同样原样不 trim）。
		// UserInput 与 Prompt 都为空时不建立首步，保持旧 session.start 行为。
		Prompt string
		// MemberID 是首步成员；缺省取默认主成员。仅首条输入非空时生效。
		MemberID agent.MemberID
		// ActionPlan 受信语义与 session.continue 相同：显式提供时须与成员一致、Complete=true 且无写键；
		// 缺省只读成员自动获得空写计划，写成员缺计划则在写入任何状态前拒绝。仅首条输入非空时生效。
		ActionPlan agent.ActionPlan
	}

	// ContinuePayload 在完成当前 run 后按同一冻结规则发起新一轮对话。
	ContinuePayload struct {
		RunID      string
		UserInput  string
		MemberID   agent.MemberID
		Prompt     string
		Handoff    map[string][]byte
		ActionPlan agent.ActionPlan // 受信只读计划；缺省仅只读角色可启动
	}

	// FinishRunPayload 完成当前 run 交付但不关闭工作会话。
	FinishRunPayload struct {
		RunID string
	}

	// SubmitPackagesPayload 把计划工作包交给调度器排队；QueueOnly=true 时只排队不立即准入。
	SubmitPackagesPayload struct {
		RunID     string
		Packages  []agent.WorkPackage
		Plans     map[string]agent.ActionPlan
		Worktrees map[string]string
		Prompts   map[string]string
		Handoff   map[string][]byte
		QueueOnly bool
		// ReviewShards 按工作包声明必须收齐的审阅分片槽位；仅配置了分片的包可经 ReviewGate 通过并进入自动合并。
		ReviewShards map[string][]ReviewShardSpec
	}

	// SubmitStepPayload 提交一个单步执行请求（可指定成员、包、写域 ActionPlan 等）。
	SubmitStepPayload struct {
		Entry            string
		EntryVersion     string
		RunID            string
		StepID           string
		MemberID         agent.MemberID
		WorkPackageID    string
		Cwd              string
		Worktree         string
		Prompt           string
		Kind             string
		BackendSessionID string
		ActionPlan       agent.ActionPlan
		ReadOnly         bool
		Depends          []string
		Owns             []string
	}

	// ReworkRetryPayload 在确认未发生写入且未消耗轮次后显式重试打回；RunID 可选但非空必须等于 Command.RunID，
	// PackageID 必填且必须存在于该 run。无 json tag，encoding/json 对 runId/packageId 大小写不敏感匹配。
	ReworkRetryPayload struct {
		RunID     string
		PackageID string
	}

	// CancelPayload 请求取消在飞步骤。
	CancelPayload struct {
		RunID  string
		StepID string
	}

	// ResumePayload 用户显式恢复步骤的原会话 resume。
	ResumePayload struct {
		RunID             string
		StepID            string
		ExplicitCancelled bool
	}

	// ReviewSubmitPayload 提交一份待校验的 review.json 原文。
	ReviewSubmitPayload struct {
		RunID          string
		PackageID      string
		ReviewerMember agent.MemberID
		ReviewRaw      json.RawMessage
		CommitSHA      string
		// ShardID/ShardMeta 用于配置了 ReviewShards 的包：经真实 ReviewGate 收齐分片后才允许 pass。
		ShardID   string
		ShardMeta ShardMeta
	}

	// PublishPayload 请求确认某包候选提交已合并入 mission 分支。
	PublishPayload struct {
		RunID       string
		PackageID   string
		MergeCommit string
		ApprovedSHA string
		Confirmed   bool
	}

	// MutateRulesPayload 用于冻结后改规则/角色/模型请求（将被拒绝并回传冻结值）。
	MutateRulesPayload struct {
		Rules    agent.FrozenRules
		Roles    []agent.FrozenRole
		Model    string
		MemberID agent.MemberID
	}

	// ConfirmAbandon 是放弃等待的显式确认；缺 Confirmed/Reason/Actor 一律拒绝。
	ConfirmAbandon struct {
		Confirmed   bool
		Reason      string
		Actor       string
		StepID      string
		TombstoneID string
		At          time.Time
	}
)

// Abandonment 是持久化的放弃等待决定；不会消除 tombstone 或写域阻断。
type Abandonment struct {
	StepID      string         `json:"stepId,omitempty"`
	TombstoneID string         `json:"tombstoneId,omitempty"`
	MemberID    agent.MemberID `json:"memberId,omitempty"`
	Reason      string         `json:"reason"`
	Actor       string         `json:"actor"`
	Confirmed   bool           `json:"confirmed"`
	Time        time.Time      `json:"time"`
}

// MemberBinding 保存成员当前已核实的后端会话、cwd、worktree 与成员级未证实锁。
type MemberBinding struct {
	MemberID         agent.MemberID    `json:"memberId"`
	AgentID          string            `json:"agentId"`
	Driver           string            `json:"driver"`
	Entry            string            `json:"entry"`
	EntryVersion     string            `json:"entryVersion"`
	Model            agent.ModelChoice `json:"model"`
	BackendSessionID string            `json:"backendSessionId"`
	Cwd              string            `json:"cwd"`
	Worktree         string            `json:"worktree"`
	Locked           bool              `json:"locked"`
	LockedStepID     string            `json:"lockedStepId,omitempty"`
	LockReason       string            `json:"lockReason"`
	PriorSessionIDs  []string          `json:"priorSessionIds,omitempty"`
}

// SessionState 是冻结工作会话的权威状态。
type SessionState struct {
	ID              string                      `json:"id"`
	Dir             string                      `json:"dir"`
	Repo            string                      `json:"repo,omitempty"`
	DefaultRole     string                      `json:"defaultRole"`
	GroupName       string                      `json:"groupName"`
	Frozen          bool                        `json:"frozen"`
	Closed          bool                        `json:"closed"`
	RulesDigest     string                      `json:"rulesDigest"`
	FrozenRules     agent.FrozenRules           `json:"frozenRules"`
	FrozenRulesJSON json.RawMessage             `json:"frozenRulesJson"`
	RunIDs          []string                    `json:"runIds"`
	CurrentRunID    string                      `json:"currentRunId"`
	Merge           string                      `json:"merge"`
	MaxRounds       int                         `json:"maxRounds"`
	Bindings        map[string]MemberBinding    `json:"bindings"`
	Roles           map[string]agent.FrozenRole `json:"roles"`
	Abandonments    []Abandonment               `json:"abandonments,omitempty"`
}

// RoundAttempt 是已先落盘 intent 的一次打回轮次尝试，按写入证据确认是否消耗额度。
type RoundAttempt struct {
	Number     int       `json:"number"`
	StepID     string    `json:"stepId"`
	IntentID   string    `json:"intentId"`
	Delivered  bool      `json:"delivered"`
	WriteState string    `json:"writeState"`
	State      string    `json:"state"`
	StartedAt  time.Time `json:"startedAt"`
}

// PackageState 是一个工作包的执行、审查、轮次与发布状态。
type PackageState struct {
	ID           string         `json:"id"`
	Goal         string         `json:"goal"`
	Owns         []string       `json:"owns"`
	Depends      []string       `json:"depends"`
	ACs          []string       `json:"ac"`
	Assignee     agent.MemberID `json:"assignee"`
	Status       string         `json:"status"`
	Reason       string         `json:"reason,omitempty"`
	ReworkRounds int            `json:"reworkRounds"`
	CodeVersion  int            `json:"codeVersion"`
	ReviewPassed bool           `json:"reviewPassed"`
	ApprovedSHA  string         `json:"approvedSha,omitempty"`
	MergeCommit  string         `json:"mergeCommit,omitempty"`
	ReviewMember agent.MemberID `json:"reviewMember,omitempty"`
	// ReviewMembers 是当前已批准候选（GateApproved）的全部审阅成员：按 ReviewShards 槽位顺序、去重。
	// 与既有单值 ReviewMember（保留最后提交/汇总语义，供 legacy 回退）并行；非 gate 批准的 legacy/单审
	// 或人工路径为空。新 HEAD/人工打回使旧候选失效、或旧 ApprovedSHA 被新候选清除时一并清空。
	ReviewMembers []agent.MemberID `json:"reviewMembers,omitempty"`
	// ReviewCandidateSHA 是经 gated review.submit 从写者 worktree HEAD 真实核验后钉住的候选提交；
	// 无论该次 review 是 pass/fail/缺片都保留，供只读卡片与人工复核按精确候选绑定；重启后仍有效。
	ReviewCandidateSHA string        `json:"reviewCandidateSha,omitempty"`
	LastIssues         []agent.Issue `json:"lastIssues,omitempty"`
	PendingRework      *RoundAttempt `json:"pendingRework,omitempty"`
	RetryableRework    bool          `json:"retryableRework,omitempty"`
	ActiveStepID       string        `json:"activeStepId,omitempty"`
	Worktree           string        `json:"worktree,omitempty"`
	SchemaRepairUsed   bool          `json:"schemaRepairUsed"`
	QueueOnly          bool          `json:"queueOnly,omitempty"`
	// ReviewShards 是冻结的工作包必需审阅分片配置；为空时走旧单审路径（work=auto 不会自动合并）。
	ReviewShards []ReviewShardSpec `json:"reviewShards,omitempty"`
	// AutoReview 为 true 表示该包由 P7 自动 plan 派发并启用自动审阅；仅自动 plan 路径置 true，
	// 旧 CmdSubmitPackages/session.start.Packages 与测试包保持零值 false（旧行为完全不变）。
	AutoReview bool `json:"autoReview,omitempty"`
	// AutoBlockedReason 记录最近一次自动合并阻断原因；后续自动合并成功且 run 级原因仍等于它时才清理对应 NeedsHuman。
	AutoBlockedReason string `json:"autoBlockedReason,omitempty"`
	// PendingDigest 是 work=manual 下已登记待验收候选的 PendingCandidate.Digest；空表示未登记 pending。
	PendingDigest string `json:"pendingDigest,omitempty"`
	// PendingCandidateSHA 是已登记待验收候选的精确提交 SHA（优先于 ApprovedSHA 作为合并卡候选绑定）。
	PendingCandidateSHA string `json:"pendingCandidateSha,omitempty"`
	// PendingManualOnly 为 true 表示该 pending 仅凭人工复核证据登记（ManualOnly），不得冒充自动审查通过。
	PendingManualOnly bool `json:"pendingManualOnly,omitempty"`
}

// RunState 是一次 run 的执行与包/步骤状态。
type RunState struct {
	ID         string `json:"id"`
	SessionID  string `json:"sessionId"`
	State      string `json:"state"`
	Cwd        string `json:"cwd"`
	Repo       string `json:"repo,omitempty"`
	MissionRef string `json:"missionRef,omitempty"`
	// MissionDir 是检出该 run 的 mission 分支的工作树目录；BaseOID 是 run 启动时记录的 mission 基点提交。
	// 两者由 Engine 在首次持久化时从冻结上下文/真实 Git 推导并随 run 状态落盘，供 work=auto 合并门禁使用。
	MissionDir   string                   `json:"missionDir,omitempty"`
	BaseOID      string                   `json:"baseOid,omitempty"`
	Merge        string                   `json:"merge"`
	MaxRounds    int                      `json:"maxRounds"`
	Finished     bool                     `json:"finished"`
	NeedsHuman   bool                     `json:"needsHuman"`
	Reason       string                   `json:"reason,omitempty"`
	Packages     map[string]*PackageState `json:"packages"`
	PackageOrder []string                 `json:"packageOrder"`
	Steps        map[string]*Step         `json:"steps"`
	StepOrder    []string                 `json:"stepOrder"`
	Abandonments []Abandonment            `json:"abandonments,omitempty"`
	// Questions 是该 run 已从权威 handoff 解析并持久化的问题批次；重启后仍可只读展示待答/已回答。
	Questions []QuestionRequest `json:"questions,omitempty"`
	// ManualEvidenceRecords 是随 run 持久化的人工复核证据；CountedAsAutoPass 恒为 false，不进入自动审阅统计。
	ManualEvidenceRecords []ManualEvidenceRecord `json:"manualEvidenceRecords,omitempty"`
	// PendingManualRework 是一次持久化的人工打回意图（P4d-2）；每个 run 至多一个，跨重启恢复。
	// waiting-stop-evidence/resume-queued/rework-dispatched 期间禁止同包 merge/approve；
	// needs-human 表示停止证据/写域屏障未满足，绝不 resume 旧写者，保留墓碑/现场交人。
	PendingManualRework *PendingManualRework `json:"pendingManualRework,omitempty"`
	HandoffDir          string               `json:"handoffDir,omitempty"`
	CreatedAt           time.Time            `json:"createdAt"`
	Version             uint64               `json:"version"`
	// PlanRejectedReason 是最近一次由本机制“拥有”的 P7 自动派发拒绝原因原文：仅在 run 原本非 needs-human，
	// 或此前正是本机制自己的拒绝原文时设置；已有其它业务 needs-human 时本机制只追加说明并把它置空。
	// 仅当后续有效 plan 成功派发且 st.Reason 与它完全相等时才清理该 needs-human，绝不误清其它业务失败。
	PlanRejectedReason string `json:"planRejectedReason,omitempty"`
	// P7f 自动 analyst 终验（仅自动 plan 顶层 finalVerdict:true opt-in；旧数据零值完全保持旧行为）。
	// Requested 为 true 时，全部工作包 published 后由 advanceFinalVerdict 建恰好一个只读 analyst 终验步
	// （FinalVerdictStepID 为确定性步骤 ID）；该步完成时 Engine 从本步权威 ArtifactRecord 读取 verdict.json，
	// 严格 ValidateVerdict(raw, FinalVerdictACs) 后归约 Overall/Reason/Digest。终验不修改 package/gate、
	// 不自动 Finished，也不自动重派或重跑终验；run.finish 仍保持既有显式语义。
	FinalVerdictRequested bool           `json:"finalVerdictRequested,omitempty"`
	FinalVerdictMember    agent.MemberID `json:"finalVerdictMember,omitempty"`
	FinalVerdictACs       []string       `json:"finalVerdictACs,omitempty"`
	FinalVerdictStepID    string         `json:"finalVerdictStepId,omitempty"`
	FinalVerdictOverall   string         `json:"finalVerdictOverall,omitempty"`
	FinalVerdictReason    string         `json:"finalVerdictReason,omitempty"`
	FinalVerdictDigest    string         `json:"finalVerdictDigest,omitempty"`
	// FinalVerdictItems 是严格 ValidateVerdict 通过后的逐条 AC 判定与证据原文（AC/Pass/Evidence），
	// 仅在合法 pass/fail 终验归约时写入；无效/缺失 verdict 清空。旧数据无此字段为空，UI 不补造。
	FinalVerdictItems []agent.VerdictItem `json:"finalVerdictItems,omitempty"`
	// main=auto（Round107）：主分支目标/原 HEAD 在 run 启动时记录，仅作冻结审计快照；MainMerge* 记录终验
	// pass 后自动把 mission 合回工作区主分支的唯一结果（空=尚未尝试/非 main=auto；merged 或 refused/needs-human）。
	// MainDir 是经 git rev-parse --show-toplevel 解析的主 checkout 根，供合并时工作目录干净/分支检查。
	MainDir         string `json:"mainDir,omitempty"`
	MainTargetRef   string `json:"mainTargetRef,omitempty"`
	MainBaseHead    string `json:"mainBaseHead,omitempty"`
	MainMergeStatus string `json:"mainMergeStatus,omitempty"`
	MainMergeSHA    string `json:"mainMergeSha,omitempty"`
	MainMergeReason string `json:"mainMergeReason,omitempty"`
}

// PendingManualRework 是人工打回（manual.rework）的持久状态：记录授权绑定（ActionID/PackageID/CandidateSHA）、
// 人工原因原文与真实进展。它绝不代表「已停止」或「已派发」：只有目标步骤全部终结、停证与 Scope Settled 且
// 无 Abandoned/Unknown/在飞屏障后，才会创建同成员的 StepKindResume 并置 rework-dispatched/resume-queued。
type PendingManualRework struct {
	ActionID         string    `json:"actionId"`
	PackageID        string    `json:"packageId"`
	CandidateSHA     string    `json:"candidateSha"`
	Reason           string    `json:"reason"`
	Actor            string    `json:"actor"`
	CancelledStepIDs []string  `json:"cancelledStepIds,omitempty"`
	Status           string    `json:"status"`
	ResumeStepID     string    `json:"resumeStepId,omitempty"`
	Detail           string    `json:"detail,omitempty"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt,omitempty"`
}

// Projection 是对外只读快照，包含状态、事实、view refs 以及 can-act/disabled/reason。
type Projection struct {
	Version      uint64                  `json:"version"`
	SessionID    string                  `json:"sessionId,omitempty"`
	RunID        string                  `json:"runId,omitempty"`
	State        string                  `json:"state"`
	Sessions     map[string]SessionState `json:"sessions"`
	Runs         map[string]RunState     `json:"runs"`
	Facts        map[string]string       `json:"facts"`
	ViewRefs     []string                `json:"viewRefs"`
	CanAct       bool                    `json:"canAct"`
	Disabled     bool                    `json:"disabled"`
	Reason       string                  `json:"reason"`
	NeedsHuman   bool                    `json:"needsHuman"`
	FrozenRules  agent.FrozenRules       `json:"frozenRules"`
	RulesDigest  string                  `json:"rulesDigest"`
	Tombstones   []store.Tombstone       `json:"tombstones,omitempty"`
	Abandonments []Abandonment           `json:"abandonments,omitempty"`
	// Cards 是只读卡片投影；由 Engine 从内存状态构建，不执行 Git、不读磁盘、不调用模型。
	Cards []Card `json:"cards,omitempty"`
}
