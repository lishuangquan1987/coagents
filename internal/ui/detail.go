package ui

import (
	"errors"
	"fmt"
	"strings"

	"coagents/internal/agent"
)

// 详情动作按钮 ID 常量。
const (
	DetailActionCopyPrompt = "copy-prompt"
	DetailActionCancel     = "cancel"
	DetailActionRetry      = "retry"
	DetailActionRework     = "rework"
	DetailActionFinish     = "finish"
)

// DetailLiveState 是引擎当前下发的目标成员/step 实时状态与停止事实投影。
// 按钮与标签每次调用都根据最新传入值重新计算，绝不缓存旧的可用状态。
type DetailLiveState struct {
	RunID             string
	MemberID          string
	StepID            string
	StepMemberID      string // step 实际归属的成员；为空时视为等于 MemberID
	Status            string // running / completed / failed / cancelled / cancelling 等
	PromptStored      bool   // 已存在持久化 prompt 原件引用
	HasPromptRef      bool   // 与 PromptStored 同义的显式引用标记
	ProcessTreeReaped bool
	ClosedOutputs     bool
	ToolsStopped      bool
	EffectsStopped    bool
	ToolsUnknown      bool // 工具副作用仍有 Unknown 未闭合
	EffectsUnknown    bool // 外部副作用仍有 Unknown 未闭合
	UnknownTools      []string
	UnknownEffects    []string
	UnknownScopes     []string
	CancelRequested   bool
	Abandoned         bool // 用户显式放弃等待（不等于停止已证实）
	AbandonedWarning  string
	WriteBlocked      bool // 写域/冲突写当前被阻断
	PauseSupported    bool
	Caps              agent.Caps
	Meta              DetailMetaView
}

// DetailClaims 是引擎当前下发的动作权限 claims 与冻结能力。
// 各 Reason 字段是引擎明确不提供/不允许对应动作时的禁用原因；非空时优先于默认权限文案，
// 让「引擎没有该能力」与「只是当前无权」在界面上可区分且诚实。
type DetailClaims struct {
	AllowViewPrompt bool
	PromptReason    string
	AllowCancel     bool
	CancelReason    string
	AllowRetry      bool
	RetryReason     string
	AllowRework     bool
	ReworkReason    string
	PauseSupported  bool
	Caps            agent.Caps
}

// ActionButton 是详情面板动作按钮的只读投影；点击只产生 DetailCommand，不直接改状态。
type ActionButton struct {
	ID       string
	ActionID string
	Kind     string
	Label    string
	Disabled bool
	Reason   string
	Hidden   bool
}

// DetailCommand 是 UI 点击详情按钮后发往 Engine 的命令描述（区别于 m1.go 的 Command）。
type DetailCommand struct {
	ActionID string
	Kind     string
	RunID    string
	MemberID string
	StepID   string
}

// DetailStopStatus 是详情面板停止/放弃状态标签与警告横幅投影。
type DetailStopStatus struct {
	Stopped         bool
	SafeCancelled   bool
	Label           string
	WarningBanner   string
	Severity        string // "ok" | "warning" | "danger"，绝不把未证实停止标为绿色成功
	ConflictBlocked bool
	BlockReason     string
}

// DetailItemView 是详情页中单条原始输出的展示投影。
type DetailItemView struct {
	Seq          uint64
	Kind         string
	Origin       string
	Phase        string
	Body         string
	Truncated    bool
	IsDiagnostic bool
}

// DetailMetaView 是详情页顶部元信息展示结构。
type DetailMetaView struct {
	SessionID     string
	Cwd           string
	Worktree      string
	Branch        string
	WorkPackage   string
	Round         int
	DurationMs    int64
	DurationKnown bool
}

// DetailView 是详情面板的只读视图（不占用 m1.go 已定义的 View 名称）。
type DetailView struct {
	RunID         string
	MemberID      string
	StepID        string
	Hidden        bool
	Meta          DetailMetaView
	Filter        string
	FilterOptions []string
	Page          int
	PageSize      int
	Total         int
	HasMore       bool
	Items         []DetailItemView
	Actions       []ActionButton
	Stop          DetailStopStatus
}

func detailPromptAvailable(live DetailLiveState) bool {
	return live.PromptStored || live.HasPromptRef
}

func detailHasUnknown(live DetailLiveState) bool {
	return live.ToolsUnknown || live.EffectsUnknown ||
		len(live.UnknownTools) > 0 || len(live.UnknownEffects) > 0 || len(live.UnknownScopes) > 0
}

// detailStopProven 仅在进程树回收、输出关闭且工具与副作用均已闭合（无 Unknown）时为真。
// Abandoned 是用户放弃等待的事实，不改变停止证明；若有完整停止证据仍按证据判，但警告横幅保留。
func detailStopProven(live DetailLiveState) bool {
	return live.ProcessTreeReaped && live.ClosedOutputs &&
		live.ToolsStopped && live.EffectsStopped && !detailHasUnknown(live)
}

func detailStepOwner(live DetailLiveState) string {
	if live.StepMemberID != "" {
		return live.StepMemberID
	}
	return live.MemberID
}

// AvailableDetailActions 按最新 live 状态与 claims 计算详情动作按钮列表；
// 绝不列出无能力保证的「暂停」（pause）入口。
func AvailableDetailActions(live DetailLiveState, claims DetailClaims) []ActionButton {
	stoppedProven := detailStopProven(live)
	stopReason := ""
	if !stoppedProven {
		stopReason = "停止未证实：缺少完整进程树回收/输出关闭/工具或副作用停止证据（或仍存在 Unknown）"
	}
	ownsStep := detailStepOwner(live) == live.MemberID

	// 复制 prompt：必须权限允许且存在已存 prompt 引用；引擎不提供读取能力时由 claims 带原因拒绝。
	copyBtn := ActionButton{
		ID: DetailActionCopyPrompt, ActionID: DetailActionCopyPrompt, Kind: DetailActionCopyPrompt,
		Label: "复制 prompt",
	}
	switch {
	case !claims.AllowViewPrompt:
		copyBtn.Disabled = true
		copyBtn.Reason = claims.PromptReason
		if copyBtn.Reason == "" {
			copyBtn.Reason = "当前权限不允许查看或复制该 step 的 prompt"
		}
	case !detailPromptAvailable(live):
		copyBtn.Disabled = true
		copyBtn.Reason = "该 step 尚无已持久化的 prompt 原件引用"
	}

	// 取消：只对正在运行的 step 且未处于已证实停止时可用。
	cancelBtn := ActionButton{
		ID: DetailActionCancel, ActionID: DetailActionCancel, Kind: DetailActionCancel,
		Label: "取消",
	}
	running := strings.EqualFold(live.Status, "running")
	switch {
	case !claims.AllowCancel:
		cancelBtn.Disabled = true
		cancelBtn.Reason = claims.CancelReason
		if cancelBtn.Reason == "" {
			cancelBtn.Reason = "当前权限不允许取消该 step"
		}
	case !ownsStep:
		cancelBtn.Disabled = true
		cancelBtn.Reason = "目标 step 不属于当前成员"
	case stoppedProven:
		cancelBtn.Disabled = true
		cancelBtn.Reason = "该 step 已有完整停止证据，无需重复取消"
	case !running:
		cancelBtn.Disabled = true
		cancelBtn.Reason = fmt.Sprintf("当前 step 状态为 %s（非正在运行），不能取消", live.Status)
	}

	// 重试 / 打回：必须目标 step 属于该成员、写者停止已证实、权限允许；
	// 写域仍被阻断（如 Abandoned 墓碑未解除）时不放行冲突写。
	takeoverAllowed := func() (bool, string) {
		switch {
		case !ownsStep:
			return false, "目标 step 不属于该成员，拒绝接管写域"
		case live.Abandoned:
			return false, "已放弃等待且停止未证实/写域墓碑仍保留，不能重试或打回"
		case !stoppedProven:
			return false, stopReason
		case live.WriteBlocked:
			return false, "写域仍被未闭合 tombstone 阻断，不能接管写入"
		default:
			return true, ""
		}
	}
	retryBtn := ActionButton{
		ID: DetailActionRetry, ActionID: DetailActionRetry, Kind: DetailActionRetry,
		Label: "重试",
	}
	if !claims.AllowRetry {
		retryBtn.Disabled = true
		retryBtn.Reason = claims.RetryReason
		if retryBtn.Reason == "" {
			retryBtn.Reason = "当前权限不允许重试该 step"
		}
	} else if ok, why := takeoverAllowed(); !ok {
		retryBtn.Disabled = true
		retryBtn.Reason = why
	}

	reworkBtn := ActionButton{
		ID: DetailActionRework, ActionID: DetailActionRework, Kind: DetailActionRework,
		Label: "打回",
	}
	if !claims.AllowRework {
		reworkBtn.Disabled = true
		reworkBtn.Reason = claims.ReworkReason
		if reworkBtn.Reason == "" {
			reworkBtn.Reason = "当前权限不允许打回该 step"
		}
	} else if ok, why := takeoverAllowed(); !ok {
		reworkBtn.Disabled = true
		reworkBtn.Reason = why
	}

	// 固定只返回这 4 个动作，绝不追加「暂停」：入口的 Caps.Resume/PauseSupported 不被当作可靠暂停保证。
	return []ActionButton{copyBtn, cancelBtn, retryBtn, reworkBtn}
}

// BuildDetailCommand 为已启用按钮生成发往 Engine 的命令；按钮禁用时拒绝并返回错误。
// 该函数是纯函数，绝不修改 live 或 claims。
func BuildDetailCommand(btn ActionButton, runID, memberID, stepID string) (DetailCommand, error) {
	if btn.Disabled || btn.Hidden {
		return DetailCommand{}, fmt.Errorf("按钮 %s 当前不可用：%s", btn.ID, btn.Reason)
	}
	switch btn.ID {
	case DetailActionCopyPrompt, DetailActionCancel, DetailActionRetry, DetailActionRework:
	default:
		return DetailCommand{}, fmt.Errorf("未知的详情动作按钮 %q", btn.ID)
	}
	if runID == "" || memberID == "" || stepID == "" {
		return DetailCommand{}, errors.New("详情动作命令必须携带非空 RunID/MemberID/StepID")
	}
	actionID := btn.ActionID
	if actionID == "" {
		actionID = btn.ID
	}
	return DetailCommand{
		ActionID: actionID,
		Kind:     actionID,
		RunID:    runID,
		MemberID: memberID,
		StepID:   stepID,
	}, nil
}

// EvaluateDetailStop 根据停止证据与 Abandoned 事实计算状态标签与警告横幅。
func EvaluateDetailStop(live DetailLiveState) DetailStopStatus {
	proven := detailStopProven(live)
	out := DetailStopStatus{
		Stopped:         proven,
		SafeCancelled:   proven,
		ConflictBlocked: live.WriteBlocked || !proven,
	}
	if proven {
		out.Label = "已停止（停止证据齐全）"
		out.Severity = "ok"
		out.ConflictBlocked = live.WriteBlocked
	} else {
		out.Label = "停止未证实"
		out.Severity = "warning"
		out.BlockReason = "原写域/副作用停止证据未闭合，冲突写保持阻断"
	}

	if live.Abandoned {
		// 放弃等待绝不视为已安全取消；即便停止证据随后补齐，放弃审计的警告横幅仍如实展示。
		out.SafeCancelled = false
		if !proven {
			out.Stopped = false
			out.Label = "已放弃等待 · 停止未证实"
		} else {
			out.Label = "已放弃等待（原写域停止后续已证实）"
		}
		warn := "已放弃等待，但原写域/副作用停止仍未证实，冲突写仍被阻断"
		if live.AbandonedWarning != "" {
			warn = live.AbandonedWarning + "；" + warn
		}
		out.WarningBanner = warn
		out.Severity = "danger"
		if live.WriteBlocked || !proven {
			out.ConflictBlocked = true
			out.BlockReason = "Abandoned 保留原写域 tombstone 与未闭合阻断，禁止冲突写"
		}
	} else if !proven && (live.CancelRequested || live.Status == "cancelling") {
		out.WarningBanner = "取消已请求 · 停止未证实（发送取消请求不代表工具或外部副作用已停止）"
	}
	return out
}

// BuildDetailView 构造详情面板只读视图。
func BuildDetailView(live DetailLiveState, claims DetailClaims) DetailView {
	return DetailView{
		RunID:         live.RunID,
		MemberID:      live.MemberID,
		StepID:        live.StepID,
		Hidden:        false,
		Meta:          live.Meta,
		Filter:        "all",
		FilterOptions: []string{"all", "tool", "text", "error"},
		Page:          1,
		PageSize:      50,
		Actions:       AvailableDetailActions(live, claims),
		Stop:          EvaluateDetailStop(live),
	}
}
