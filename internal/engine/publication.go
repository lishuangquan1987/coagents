package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
	"coagents/internal/verdict"
	"coagents/internal/worktree"
)

// 合并目标模式：auto 自动合并，manual 需用户显式确认。
const (
	MergeModeAuto   = "auto"
	MergeModeManual = "manual"
)

// 发布结果状态。
const (
	PublishMerged     = "merged"
	PublishPending    = "pending-review"
	PublishDeferred   = "deferred"
	PublishNeedsHuman = "needs-human"
	PublishRefused    = "refused"
)

// ErrCandidateMismatch 表示候选 SHA、摘要或候选状态与授权绑定不一致。
var ErrCandidateMismatch = errors.New("候选提交、摘要或候选状态不匹配")

// MergeOptions 别名引用 worktree 的精确合并参数，避免重复定义。
type MergeOptions = worktree.MergeOptions

// FrozenMerge 是从会话冻结规则解析出的只读合并配置。
// 字段仅在构造时写入，后续 UI 临时修改配置不会改到它。
type FrozenMerge struct {
	Work string
	Main string
}

// ParseFrozenMerge 从冻结合并字符串解析配置，供 NewPublicationManager 及 Engine 侧（如 delivery.go）共用。
// 支持格式：
//   - 整体空字符串 ""：未指定，返回默认 work=auto, main=manual；
//   - 简写 "auto" 或 "manual"：设置 work 模式，main 保持默认 manual（对应 RunState.Merge / SessionState.Merge 的简写值）；
//   - 键值对 "work=manual,main=manual"、"work=manual"、"main=auto" 等：逐项覆盖默认；
//   - JSON `{"work":"manual","main":"auto"}`（严格拒绝未知字段）。
//
// 显式给出键但值为空（如 "work="、"work=auto,work="）属于非法配置，直接报错，绝不静默回退默认值。
func ParseFrozenMerge(raw string) (FrozenMerge, error) {
	fm := FrozenMerge{Work: MergeModeAuto, Main: MergeModeManual}
	s := strings.TrimSpace(raw)
	if s == "" {
		return fm, nil
	}
	// 兼容 JSON 形式 {"work":"auto","main":"manual"}；用指针区分「未给该键」与「显式给空值」，并拒绝未知字段。
	if strings.HasPrefix(s, "{") {
		var m struct {
			Work *string `json:"work"`
			Main *string `json:"main"`
		}
		dec := json.NewDecoder(bytes.NewReader([]byte(s)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&m); err != nil {
			return FrozenMerge{}, fmt.Errorf("解析冻结合并配置 JSON 失败: %w", err)
		}
		if m.Work != nil {
			if *m.Work != MergeModeAuto && *m.Work != MergeModeManual {
				return FrozenMerge{}, fmt.Errorf("merge JSON work 只能是 auto 或 manual，实际 %q", *m.Work)
			}
			fm.Work = *m.Work
		}
		if m.Main != nil {
			if *m.Main != MergeModeAuto && *m.Main != MergeModeManual {
				return FrozenMerge{}, fmt.Errorf("merge JSON main 只能是 auto 或 manual，实际 %q", *m.Main)
			}
			fm.Main = *m.Main
		}
		return fm.validated()
	}
	if s == MergeModeAuto || s == MergeModeManual {
		fm.Work = s
		return fm.validated()
	}
	seenKeys := map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return FrozenMerge{}, fmt.Errorf("非法 merge 配置片段 %q（期望 key=value）", part)
		}
		val := strings.TrimSpace(v)
		if val == "" {
			return FrozenMerge{}, fmt.Errorf("merge 配置键 %q 的值显式为空，拒绝静默回退默认值", strings.TrimSpace(k))
		}
		if val != MergeModeAuto && val != MergeModeManual {
			return FrozenMerge{}, fmt.Errorf("merge 配置键 %q 的值只能是 auto 或 manual，实际 %q", strings.TrimSpace(k), val)
		}
		var canonical string
		switch strings.TrimSpace(k) {
		case "work", "merge.work", "[merge].work":
			canonical = "work"
			fm.Work = val
		case "main", "merge.main", "[merge].main":
			canonical = "main"
			fm.Main = val
		default:
			return FrozenMerge{}, fmt.Errorf("未知 merge 配置键 %q", k)
		}
		if seenKeys[canonical] {
			return FrozenMerge{}, fmt.Errorf("merge 配置键 %q 重复出现，拒绝歧义配置", canonical)
		}
		seenKeys[canonical] = true
	}
	return fm.validated()
}

func (f FrozenMerge) validated() (FrozenMerge, error) {
	if f.Work == "" {
		f.Work = MergeModeAuto
	}
	if f.Main == "" {
		f.Main = MergeModeManual
	}
	if f.Work != MergeModeAuto && f.Work != MergeModeManual {
		return FrozenMerge{}, fmt.Errorf("非法 merge.work 模式 %q", f.Work)
	}
	if f.Main != MergeModeAuto && f.Main != MergeModeManual {
		return FrozenMerge{}, fmt.Errorf("非法 merge.main 模式 %q", f.Main)
	}
	return f, nil
}

// FrozenMergeFromRules 从 agent.FrozenRules.Merge 解析合并配置。
func FrozenMergeFromRules(rules agent.FrozenRules) (FrozenMerge, error) {
	return ParseFrozenMerge(rules.Merge)
}

// GateSummary 是收齐闸门对当前候选的汇总结论。
// Artifact 必须等于候选 ApprovedSHA 才证明审的是当前提交。
type GateSummary struct {
	Complete bool
	Pass     bool
	Artifact string
}

// PublicationRequest 是一次工作包候选合并请求的完整上下文。
type PublicationRequest struct {
	RunID            string
	PackageID        string
	CandidateSHA     string
	ApprovedSHA      string
	BaseOID          string
	Owns             []string
	RuleDigest       string
	ActionID         string
	Branch           string // 可选成员分支名，非空时核对成员 worktree 与分支 HEAD 未漂移
	MemberWorktree   string
	MissionDir       string // 检出 mission 分支的工作树
	MissionRef       string // 完整 refs/heads/...；空则用 Manager 的 MissionRef
	Gate             GateSummary
	ReviewArtifact   string // 非空时也必须等于 ApprovedSHA（防旧版本审核结果冒充）
	IntentConfirmed  bool   // 发布意图与候选 SHA 已复核一致
	UnresolvedScopes []string
	StopFacts        []agent.StopFacts
	// ClosedWriteIntents 列出本次发布可视为已闭合的本 run 已完成写者预留（Engine 核验 StepDone/未取消/写入已证实）。
	// 仅允许这些预留的未释放写键落在本次 owns 内通过发布校验；其它未闭合/Unknown/Cancelling 预留仍一律阻断。
	// 已知边界：直接调用 PublicationManager 时这两个字段由调用方自证（manager 只核对 tombstone/run/键范围），
	// 不构成独立安全边界；只有 Engine 的 packageClosableWriterSteps 会按 StepDone/写入证实/outbox 白名单核验。
	ClosedWriteIntents []string
	// ClosedWriteKeys 是 ClosedWriteIntents 对应的已核验允许写键（DomainScopeRef），覆盖 owns 与成员 outbox 白名单。
	ClosedWriteKeys []string
	// PeerAutoClosedWriteIntents/PeerAutoClosedWriteKeys 列出同 run 其它 AutoReview 包中，Engine 已用
	// packageClosableWriterSteps 严格判据核验干净、且全部 allowed 写键与本包 owns/ClosedWriteKeys 不相交的
	// 已完成写者预留。它们只用于 admitPublishScope 的“其它未闭合写域”forbidden 扫描忽略：绝不并入当前包的
	// ClosedWriteIntents/ClosedWriteKeys，不授权本包 owns 覆盖，也不在本包合并后释放或转移；仍归各自包，
	// 直到各自包合并落盘才释放。
	PeerAutoClosedWriteIntents []string
	PeerAutoClosedWriteKeys    []string
	// PeerInFlightReviewIntents/PeerInFlightReviewKeys 列出同 run 其它包的自动只读审阅步骤在飞时持有的
	// outbox 写预留（Engine 已核验步骤 Kind=Review、ReadOnly、仅 outbox 白名单写键、状态 Running、无 Unknown/
	// 取消/失败，且这些键与当前包 owns/ClosedWriteKeys 不相交）。只读审阅只能写自己的 outbox，不是候选
	// 代码写者；它们与 PeerAutoClosedWrite* 一样只用于发布写域屏障/未决汇总的忽略，不并入当前包闭合集合，
	// 不授权 owns 覆盖，也不释放或转移任何 tombstone。直接调用 PublicationManager 时由调用方自证。
	PeerInFlightReviewIntents []string
	PeerInFlightReviewKeys    []string
	ManualEvidence            *ManualReviewEvidence
	ExpectedMissionHead       string // 可选：期望的合并前 mission HEAD（用于钉住基点）
	// Actor/Reason 可选：人工合并命令的本地审计算子标签与用户理由（由 Engine 从 Command/Payload 填入并写入
	// merge 审计事件；自动路径为空，不写入事件以免改变既有自动事件字段）。
	Actor  string
	Reason string
}

// PublicationDecision 是发布门禁或合并执行的结果。
type PublicationDecision struct {
	Status       string
	NeedsHuman   bool
	Merged       bool
	MergeSHA     string
	CandidateSHA string
	Reason       string
	Conflicts    []string
	Pending      *PendingCandidate
	Raw          *worktree.PublicationResult
}

// PendingCandidate 是 work=manual 下注册的「待验收」候选记录，持久化到 run 审计目录。
type PendingCandidate struct {
	RunID        string    `json:"runId"`
	PackageID    string    `json:"packageId"`
	CandidateSHA string    `json:"candidateSha"`
	ReviewedBase string    `json:"reviewedBase"`
	Owns         []string  `json:"owns"`
	RuleDigest   string    `json:"ruleDigest"`
	Digest       string    `json:"digest"`
	ApprovedAt   time.Time `json:"approvedAt"`
	Published    bool      `json:"published"`
	MergeCommit  string    `json:"mergeCommit,omitempty"`
	ManualOnly   bool      `json:"manualOnly,omitempty"` // 仅由人工复核证据登记、非自动收齐 pass 的候选
	// Invalidated 表示该待验收候选已被人工打回（manual.rework）作废：旧记录不得再被 ManualApproveWork/
	// package.merge/manual.approve 授权；Digest 算法不包含该字段，保持旧摘要兼容/可由 merge 对账识别。
	Invalidated           bool      `json:"invalidated,omitempty"`
	InvalidatedReason     string    `json:"invalidatedReason,omitempty"`
	InvalidatedByActionID string    `json:"invalidatedByActionId,omitempty"`
	InvalidatedAt         time.Time `json:"invalidatedAt,omitempty"`
}

// PublicationConfig 配置独立的 PublicationManager。
type PublicationConfig struct {
	Repo        string
	RunID       string
	Manager     *worktree.Manager // 若为空则按 BaseOID 调用 worktree.NewManager 创建
	BaseOID     string
	Merge       FrozenMerge
	FrozenRules *agent.FrozenRules // 其 Merge 非空时优先于 Merge 字段；为空则回退到 Merge 字段
	Store       *store.Store       // 可选：非空时把候选/合并事件写入正式 store
	AuditDir    string             // 合并审计与待验收文件目录；默认 <repo>/.coagents/audit/<runID>
	Scope       *ScopeManager      // 可选：写域 tombstone / Unknown 屏障检查
	// ScopeNamespace 是显式共享 ScopeDir 时由 Engine 传入的数据根 salted 命名空间；
	// 仅用于在发布检查中忽略其它数据根可证明不同物理仓库的 active Reserved 预留，空值保持原全局阻断。
	ScopeNamespace string
}

// PublicationManager 负责受冻结合并配置约束的 work 与 main 合并。
// 它是独立导出结构体，Engine 可持有它或经由命令处理函数调用，不依赖 UI 当前临时值。
// mergeOptsHook 仅供包内测试在 executeMergeLocked 构造 worktree.MergeOptions 后注入测试钩子
// （例如既有 HookAfterMerge 模拟 merge 后收尾失败）；生产路径 nil 时无行为。
type mergeOptsHook func(*worktree.MergeOptions)

type PublicationManager struct {
	mu             sync.Mutex
	repo           string
	runID          string
	wm             *worktree.Manager
	frozen         FrozenMerge
	st             *store.Store
	auditDir       string
	scope          *ScopeManager
	scopeNamespace string
	usedActions    map[string]string // actionID -> 绑定的候选 SHA（同 actionID 重放防护）

	// mergeOptsTestHook 仅供包内测试注入 MergeOptions 测试钩子（nil 时无行为）。
	mergeOptsTestHook mergeOptsHook
}

// NewPublicationManager 按冻结配置创建 PublicationManager。
// 合并配置取值优先级：FrozenRules.Merge 非空 > cfg.Merge（显式字段） > 默认（work=auto, main=manual）。
// 注意：会话已冻结（FrozenRules.ID != ""）时调用方应确保 FrozenRules.Merge 已填冻结值；
// 若历史快照未存 Merge 而需保持 manual，则通过 cfg.Merge 显式传入冻结时选定的 manual，避免回退成 auto。
func NewPublicationManager(cfg PublicationConfig) (*PublicationManager, error) {
	fm := cfg.Merge
	if cfg.FrozenRules != nil && strings.TrimSpace(cfg.FrozenRules.Merge) != "" {
		parsed, err := FrozenMergeFromRules(*cfg.FrozenRules)
		if err != nil {
			return nil, err
		}
		fm = parsed
	}
	fm, err := fm.validated()
	if err != nil {
		return nil, err
	}
	if cfg.Repo == "" {
		return nil, errors.New("PublicationConfig.Repo 不能为空")
	}
	runID := cfg.RunID
	if runID == "" {
		runID = "run-default"
	}
	wm := cfg.Manager
	if wm == nil {
		if cfg.BaseOID == "" {
			return nil, errors.New("未提供 Manager 时必须提供 BaseOID")
		}
		wm, err = worktree.NewManager(context.Background(), cfg.Repo, runID, cfg.BaseOID)
		if err != nil {
			return nil, fmt.Errorf("创建 worktree.Manager 失败: %w", err)
		}
	}
	auditDir := cfg.AuditDir
	if auditDir == "" {
		auditDir = filepath.Join(cfg.Repo, ".coagents", "audit", runID)
	}
	return &PublicationManager{
		repo:           cfg.Repo,
		runID:          runID,
		wm:             wm,
		frozen:         fm,
		st:             cfg.Store,
		auditDir:       auditDir,
		scope:          cfg.Scope,
		scopeNamespace: cfg.ScopeNamespace,
		usedActions:    make(map[string]string),
	}, nil
}

// FrozenMerge 返回本会话冻结的合并配置（只读副本）。
func (m *PublicationManager) FrozenMerge() FrozenMerge { return m.frozen }

// WorktreeManager 返回底层 worktree.Manager。
func (m *PublicationManager) WorktreeManager() *worktree.Manager { return m.wm }

// AuditDir 返回合并审计与待验收状态目录。
func (m *PublicationManager) AuditDir() string { return m.auditDir }

// EvaluateAutoWork 判定 work=auto 是否满足自动合并门禁（不执行合并）。
func (m *PublicationManager) EvaluateAutoWork(ctx context.Context, req PublicationRequest) PublicationDecision {
	cand := req.CandidateSHA
	if cand == "" || cand != req.ApprovedSHA {
		return m.needsHumanDecision(req, "候选 SHA 与 ApprovedSHA 不一致或为空，拒绝合并")
	}
	if m.frozen.Work != MergeModeAuto {
		// work=manual：审查通过也只登记待验收，绝不自动合入 mission。
		return PublicationDecision{Status: PublishDeferred, CandidateSHA: cand, Reason: "merge.work=manual：审查通过后须用户显式确认精确候选"}
	}
	if !req.Gate.Complete || !req.Gate.Pass || req.Gate.Artifact != cand {
		return PublicationDecision{
			Status: PublishDeferred, CandidateSHA: cand,
			Reason: "审阅分片未收齐、未全部 pass 或 GateSummary.Artifact 不是当前候选 ApprovedSHA",
		}
	}
	if req.ReviewArtifact != "" && req.ReviewArtifact != cand {
		return PublicationDecision{Status: PublishDeferred, CandidateSHA: cand, Reason: "审阅产物对应旧版本提交，不能用于当前候选"}
	}
	if !req.IntentConfirmed {
		return PublicationDecision{Status: PublishDeferred, CandidateSHA: cand, Reason: "发布意图与候选 SHA 尚未复核一致"}
	}
	if unres := m.unresolvedScopeReason(req.UnresolvedScopes, req.StopFacts); unres != "" {
		return PublicationDecision{Status: PublishNeedsHuman, NeedsHuman: true, CandidateSHA: cand, Reason: unres}
	}
	if m.scope != nil {
		dec := m.admitPublishScope(req)
		if !dec.Allowed {
			return PublicationDecision{
				Status: PublishNeedsHuman, NeedsHuman: true, CandidateSHA: cand,
				Reason: "写域屏障未闭合：" + strings.Join(dec.Reasons, "; "),
			}
		}
	}
	if err := worktree.AuditDiff(ctx, m.repo, req.BaseOID, cand, req.Owns); err != nil {
		return PublicationDecision{
			Status: PublishNeedsHuman, NeedsHuman: true, CandidateSHA: cand,
			Reason: "范围/所有权审计未通过：" + err.Error(),
		}
	}
	return PublicationDecision{Status: "ready", CandidateSHA: cand, Reason: "自动合并门禁全部通过"}
}

func ownDomainKeys(repo string, owns []string) []DomainKey {
	out := make([]DomainKey, 0, len(owns))
	for _, o := range owns {
		out = append(out, DomainKey{Kind: "path", Identity: repo, Resource: NormalizeScopePath(o)})
	}
	return out
}

// admitPublishScope 执行发布写域屏障检查。
// 未声明 ClosedWriteIntents/PeerAutoClosedWriteIntents 时完全走 ScopeManager.Admit（legacy/无闭合写者保守路径，
// 不跳过异根 Reserved）；声明本包 ClosedWriteIntents 时仅等价放宽“本 run 已完成写者预留”的未释放写键：仍要求
// 这些预留存在、属于本 run、非 Cancelling/Abandoned、无 Unknown 屏障、全部未释放写键落在本包 owns 内；其它
// 未闭合写域/Unknown/Cancelling/Abandoned 预留照常阻断，唯一例外是显式共享 ScopeDir 且 Engine 已注入本根
// scopeNamespace 时，可由 isCrossRootForeignReservedScope 跳过的其它数据根不同物理仓库 active Reserved。
// PeerAutoClosedWriteIntents 只在 Engine 已证明其为同 run 其它 AutoReview 包的干净已完成写者、且其 allowed
// 写键与本包 owns/ClosedWriteKeys 不相交时，用于忽略 forbidden/other-reserved 扫描中的这些 peer 预留；
// 不把它们当成当前包 own 可覆盖的闭合写者，也不在本包合并后释放。
func (m *PublicationManager) admitPublishScope(req PublicationRequest) ScopeDecision {
	if len(req.ClosedWriteIntents) == 0 && len(req.PeerAutoClosedWriteIntents) == 0 && len(req.PeerInFlightReviewIntents) == 0 {
		return m.scope.Admit(ScopeRequest{
			Kind: "publish", RunID: m.runID, Member: "publication",
			Write:  DomainSet{Complete: true, Keys: ownDomainKeys(m.repo, req.Owns)},
			Frozen: ScopePermission{Sandbox: "workspace-write"},
		})
	}
	ownKeys := ownDomainKeys(m.repo, req.Owns)
	if len(ownKeys) == 0 {
		return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"未声明 owns 写键，拒绝发布"}}
	}
	closed := make(map[string]bool, len(req.ClosedWriteIntents))
	closedKeys := make(map[string]bool, len(req.ClosedWriteKeys))
	for _, ref := range req.ClosedWriteKeys {
		closedKeys[ref] = true
	}
	for _, id := range req.ClosedWriteIntents {
		ts, ok, err := m.scope.Tombstone(id)
		if err != nil {
			return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"读取已闭合写者预留失败: " + err.Error()}}
		}
		if !ok {
			return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"已声明闭合的写者预留不存在: " + id}}
		}
		if ts.RunID != "" && ts.RunID != req.RunID {
			return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"已声明闭合的写者预留不属于当前 run: " + id}}
		}
		if ts.Phase == ScopePhaseCancelling || ts.Phase == ScopePhaseAbandoned {
			return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"写者预留处于取消/放弃未闭合状态: " + id}}
		}
		if ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
			return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"写者预留仍带 Unknown 屏障: " + id}}
		}
		for _, k := range unreleasedWriteKeys(ts) {
			if !ownCoversClosedKey(ownKeys, k) && !closedKeys[DomainScopeRef(k)] {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"已闭合写者写键超出本包 owns: " + DomainScopeRef(k)}}
			}
		}
		closed[id] = true
	}
	peerClosed := make(map[string]bool, len(req.PeerAutoClosedWriteIntents))
	if len(req.PeerAutoClosedWriteIntents) > 0 {
		currentKeys := append([]DomainKey(nil), ownKeys...)
		for _, ref := range req.ClosedWriteKeys {
			k, ok := parseDomainScopeRef(ref)
			if !ok {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"本包 ClosedWriteKeys 无法解析，不能证明同 run 其它 AutoReview 包写键不相交: " + ref}}
			}
			currentKeys = append(currentKeys, k)
		}
		peerKeys := make(map[string]bool, len(req.PeerAutoClosedWriteKeys))
		for _, ref := range req.PeerAutoClosedWriteKeys {
			k, ok := parseDomainScopeRef(ref)
			if !ok || k.Kind != "path" || NormalizeScopePath(k.Resource) == "" ||
				peerPathKeyConflictsCurrent(currentKeys, k) {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"同 run 其它 AutoReview 包闭合写键与当前包重叠或不可判定: " + ref}}
			}
			peerKeys[ref] = true
		}
		for _, id := range req.PeerAutoClosedWriteIntents {
			ts, ok, err := m.scope.Tombstone(id)
			if err != nil {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"读取同 run 其它 AutoReview 包闭合预留失败: " + err.Error()}}
			}
			if !ok {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"声明的同 run 其它 AutoReview 包闭合预留不存在: " + id}}
			}
			if ts.RunID != "" && ts.RunID != req.RunID {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"同 run 其它 AutoReview 包闭合预留不属于当前 run: " + id}}
			}
			if ts.Phase == ScopePhaseCancelling || ts.Phase == ScopePhaseAbandoned {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"同 run 其它 AutoReview 包写者预留处于取消/放弃未闭合状态: " + id}}
			}
			if ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"同 run 其它 AutoReview 包写者预留仍带 Unknown 屏障: " + id}}
			}
			for _, k := range unreleasedWriteKeys(ts) {
				if !peerKeys[DomainScopeRef(k)] {
					return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"同 run 其它 AutoReview 包写者写键未列入已验证允许集合: " + DomainScopeRef(k)}}
				}
			}
			peerClosed[id] = true
		}
	}
	peerReviewClosed := map[string]bool{}
	if len(req.PeerInFlightReviewKeys) > 0 || len(req.PeerInFlightReviewIntents) > 0 {
		if len(req.PeerInFlightReviewKeys) == 0 || len(req.PeerInFlightReviewIntents) == 0 {
			return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"同 run 其它包在飞只读审阅 outbox 允许键/预留未成对声明"}}
		}
		inFlightKeys := make(map[string]bool, len(req.PeerInFlightReviewKeys))
		currentKeys := append([]agent.DomainKey(nil), ownKeys...)
		for _, ref := range req.ClosedWriteKeys {
			k, ok := parseDomainScopeRef(ref)
			if !ok {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"本包 ClosedWriteKeys 无法解析，不能证明与在飞只读审阅 outbox 写键不相交: " + ref}}
			}
			currentKeys = append(currentKeys, k)
		}
		for _, ref := range req.PeerInFlightReviewKeys {
			k, ok := parseDomainScopeRef(ref)
			if !ok || k.Kind != "path" || NormalizeScopePath(k.Resource) == "" || peerPathKeyConflictsCurrent(currentKeys, k) {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"同 run 其它包在飞只读审阅 outbox 写键与当前包重叠或不可判定: " + ref}}
			}
			inFlightKeys[ref] = true
		}
		for _, id := range req.PeerInFlightReviewIntents {
			ts, ok, err := m.scope.Tombstone(id)
			if err != nil {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"读取同 run 其它包在飞只读审阅 outbox 预留失败: " + err.Error()}}
			}
			if !ok {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"声明的同 run 其它包在飞只读审阅 outbox 预留不存在: " + id}}
			}
			if ts.RunID != "" && ts.RunID != req.RunID {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"同 run 其它包在飞只读审阅 outbox 预留不属于当前 run: " + id}}
			}
			if ts.Phase != ScopePhaseReserved && ts.Phase != ScopePhaseRunning {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"在飞只读审阅 outbox 预留处于非活动状态: " + id}}
			}
			if ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
				return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"在飞只读审阅 outbox 预留带 Unknown 屏障: " + id}}
			}
			for _, k := range unreleasedWriteKeys(ts) {
				if !inFlightKeys[DomainScopeRef(k)] {
					return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"在飞只读审阅 outbox 写键未列入已验证允许集合: " + DomainScopeRef(k)}}
				}
			}
			peerReviewClosed[id] = true
		}
	}
	tombstones, err := m.scope.Store().LoadTombstones()
	if err != nil {
		return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"读取持久化 tombstone 失败: " + err.Error()}}
	}
	for _, ts := range tombstones {
		if ts.Phase == ScopePhaseSettled {
			continue
		}
		// 显式共享 ScopeDir 下，其它数据根不同物理仓库的 active Reserved 预留不参与本包发布闭合检查；
		// 与 Engine.collectUnresolvedAutoScopes/canAdmit 同一保守边界。其余状态/同仓库/legacy 仍阻断。
		if isCrossRootForeignReservedScope(m.scopeNamespace, m.repo, ts) {
			continue
		}
		if ts.Phase == ScopePhaseCancelling || ts.Phase == ScopePhaseAbandoned {
			return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"存在未闭合取消/放弃预留: " + ts.IntentID}}
		}
		if ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
			return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"存在未闭合 Unknown 写域预留: " + ts.IntentID}}
		}
		if len(unreleasedWriteKeys(ts)) == 0 {
			continue
		}
		if closed[ts.IntentID] || peerClosed[ts.IntentID] || peerReviewClosed[ts.IntentID] {
			continue
		}
		return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"存在其它未闭合写域预留: " + ts.IntentID}}
	}
	return ScopeDecision{
		Allowed: true, Status: ScopeAdmitted,
		Evidence: fmt.Sprintf("本包已完成写者预留 %d 个均在 owns 内闭合，且无其它未闭合写域/Unknown 屏障", len(closed)),
	}
}

// peerPathKeyConflictsCurrent 保守判断 peer 的 allowed path 写键是否与当前包 owns/ClosedWriteKeys 有重叠或不可判定。
// 任一当前键非 path、空路径或 peer 路径与当前路径相等/父子覆盖，都返回 true（拒绝当作已闭合，保持未决）；
// 忽略 identity 差异并按路径覆盖保守比较，避免跨 repo identity 形式差异把实际重叠放过。
func peerPathKeyConflictsCurrent(current []DomainKey, peer DomainKey) bool {
	if peer.Kind != "path" {
		return true
	}
	rp := NormalizeScopePath(peer.Resource)
	if rp == "" {
		return true
	}
	for _, ck := range current {
		if ck.Kind != "path" {
			return true
		}
		rc := NormalizeScopePath(ck.Resource)
		if rc == "" || rc == rp || pathScopeCovers(rc, rp) || pathScopeCovers(rp, rc) {
			return true
		}
	}
	return false
}

// ownCoversClosedKey 判断本包 owns 路径是否覆盖已闭合写者的未释放写键；仅用于同 run 已完成写者预留，
// 路径语义与 canAdmit 的域覆盖一致（父目录覆盖子路径）。
func ownCoversClosedKey(ownKeys []DomainKey, k DomainKey) bool {
	if k.Kind != "path" {
		for _, ok := range ownKeys {
			if ok.Kind == k.Kind && ok.Resource == k.Resource {
				return true
			}
		}
		return false
	}
	for _, ok := range ownKeys {
		if ok.Kind == "path" && pathScopeCovers(NormalizeScopePath(ok.Resource), NormalizeScopePath(k.Resource)) {
			return true
		}
	}
	return false
}

func (m *PublicationManager) unresolvedScopeReason(unresolved []string, facts []agent.StopFacts) string {
	if len(unresolved) > 0 {
		return "存在未决写域未获实证停止证明：" + strings.Join(unresolved, ", ")
	}
	for i, f := range facts {
		if !EvaluateStopProof(f).Stopped {
			return fmt.Sprintf("第 %d 组 StopFacts 未满足实证停止证明（含 Unknown 或缺工具/副作用证据）", i+1)
		}
	}
	return ""
}

func (m *PublicationManager) needsHumanDecision(req PublicationRequest, reason string) PublicationDecision {
	return PublicationDecision{Status: PublishNeedsHuman, NeedsHuman: true, CandidateSHA: req.CandidateSHA, Reason: reason}
}

// AutoMergeWork 在 work=auto 且门禁全部通过时执行精确 SHA 合入 mission；否则返回 deferred 或 needs-human。
func (m *PublicationManager) AutoMergeWork(ctx context.Context, req PublicationRequest) (PublicationDecision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	dec := m.EvaluateAutoWork(ctx, req)
	if dec.Status != "ready" {
		return dec, nil
	}
	actionID := req.ActionID
	if actionID == "" {
		actionID = fmt.Sprintf("auto-%s-%s", req.PackageID, shortSHA(req.CandidateSHA))
	}
	return m.executeMergeLocked(ctx, req, MergeModeAuto, actionID, m.frozen.RuleDigestOr(req.RuleDigest))
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// RuleDigestOr 返回非空规则摘要。
func (f FrozenMerge) RuleDigestOr(s string) string {
	if s != "" {
		return s
	}
	return store.DigestBytes([]byte(f.Work + "|" + f.Main))
}

func (m *PublicationManager) executeMergeLocked(ctx context.Context, req PublicationRequest, mode, actionID, ruleDigest string) (PublicationDecision, error) {
	if actionID == "" {
		return PublicationDecision{}, errors.New("ActionID 不能为空")
	}
	if prev, ok := m.usedActions[actionID]; ok && prev != req.CandidateSHA {
		return m.needsHumanDecision(req, "同一 actionID 已绑定其它候选 SHA，拒绝重放"), fmt.Errorf("%w: action %s", ErrCandidateMismatch, actionID)
	}
	missionRef := req.MissionRef
	if missionRef == "" {
		missionRef = m.wm.MissionRef
	}
	missionDir := req.MissionDir
	if missionDir == "" {
		return PublicationDecision{}, errors.New("MissionDir（检出 mission 分支的工作树）不能为空")
	}
	originH, err := gitRevParse(ctx, m.repo, missionRef)
	if err != nil {
		return PublicationDecision{}, err
	}
	if req.ExpectedMissionHead != "" && originH != req.ExpectedMissionHead {
		return m.needsHumanDecision(req, "mission HEAD 已偏离期望基点 "+req.ExpectedMissionHead), fmt.Errorf("%w: mission HEAD=%s", worktree.ErrMovedHead, originH)
	}
	// 快照身份核验：候选必须是存在的提交且与精确 OID 一致。
	resolved, err := gitRevParse(ctx, m.repo, req.CandidateSHA+"^{commit}")
	if err != nil || resolved != req.CandidateSHA {
		cause := err
		if cause == nil {
			cause = fmt.Errorf("解析结果 %q 与候选 SHA 不一致", resolved)
		}
		return m.needsHumanDecision(req, "候选 SHA 不是可解析的精确提交 OID: "+cause.Error()),
			fmt.Errorf("%w: 候选 %s 无法解析为精确提交: %w", ErrCandidateMismatch, req.CandidateSHA, cause)
	}
	if req.Branch != "" && req.MemberWorktree != "" {
		brHead, berr := gitRevParse(ctx, req.MemberWorktree, "HEAD")
		if berr != nil || brHead != req.CandidateSHA {
			return m.needsHumanDecision(req, "候选分支 HEAD 已移动，不再是已审候选"), fmt.Errorf("%w: 分支 HEAD=%s", ErrCandidateMismatch, brHead)
		}
	}

	auditErrDir := filepath.Join(m.auditDir, "worktree-merge")
	opts := worktree.MergeOptions{
		Repo: m.repo, WorkDir: missionDir, MissionRef: missionRef,
		OriginH: originH, SourceS: req.CandidateSHA,
		AuditDir: auditErrDir, IntentID: actionID, ActionID: actionID,
		RunID: m.runID, PackageID: req.PackageID,
		Mode: mode, Owns: req.Owns, BaseOID: req.BaseOID, RuleDigest: ruleDigest,
		Approval: worktree.Approval{
			Kind: mode, SourceSHA: req.CandidateSHA, BaseOID: req.BaseOID,
			Owns: req.Owns, RuleDigest: ruleDigest, Passed: true,
		},
	}
	if m.mergeOptsTestHook != nil {
		m.mergeOptsTestHook(&opts)
	}
	// 若候选基线与当前 mission 不同（例如 mission 已前进），worktree 审计用 base...head 三点区间；
	// BaseOID 与 Approval.BaseOID 保持一致即可通过 worktree 的范围一致性检查。
	// 若 mission 工作树已有未完成的冲突 merge，不盲目调用 git merge，直接保留现场交人。
	if mergeHeadExists(ctx, missionDir) {
		return m.needsHumanDecision(req, "目标 mission 工作树已存在未完成 merge（MERGE_HEAD 保留），拒绝叠加合并"), nil
	}
	res, mErr := worktree.Merge(ctx, opts)
	m.usedActions[actionID] = req.CandidateSHA

	eventData, _ := json.Marshal(map[string]any{
		"actionId": actionID, "packageId": req.PackageID, "sourceBranch": req.Branch, "targetRef": missionRef,
		"source": req.CandidateSHA, "originH": originH, "mergeCommit": res.MergeSHA,
		"mode": mode, "status": res.Status, "conflicts": res.Conflicts,
	})
	var evErr error
	if m.st != nil {
		if _, aerr := m.st.AppendEvent(m.runID, store.EventRecord{
			Kind: "merge", Body: "worktree merge " + res.Status, Data: eventData,
		}); aerr != nil {
			evErr = fmt.Errorf("追加 merge 审计事件失败: %w", aerr)
		}
	}

	if mErr != nil || res.Status != "done" {
		reason := res.Detail
		if reason == "" && mErr != nil {
			reason = mErr.Error()
		}
		// 只有真实冲突（status=conflict 或存在未合并冲突文件）才写“冲突现场”；
		// 预算超时、dirty/moved head、审计失败等其它失败保留现场待对账，避免 UI 误报为冲突。
		prefix := "合并未完成，保留现场待对账："
		if res.Status == "conflict" || len(res.Conflicts) > 0 {
			prefix = "合并未完成，保留原修改与冲突现场："
		}
		dec := PublicationDecision{
			Status: PublishNeedsHuman, NeedsHuman: true, CandidateSHA: req.CandidateSHA,
			Reason:    prefix + reason,
			Conflicts: res.Conflicts, Raw: &res,
		}
		if res.MergeSHA != "" {
			dec.MergeSHA = res.MergeSHA
			if res.Status == "done" {
				// git 已产生真实 merge commit，仅收尾/审计失败：保留已产生结果供调用方按事实对账，不丢成空 decision。
				dec.Status = PublishMerged
				dec.Merged = true
				dec.Reason = "合并已产生真实结果，但收尾报错需对账：" + reason
			}
		}
		return dec, errors.Join(mErr, evErr)
	}
	if evErr != nil {
		dec := PublicationDecision{
			Status: PublishMerged, Merged: true, MergeSHA: res.MergeSHA,
			CandidateSHA: req.CandidateSHA, Reason: "已合入 mission，但追加审计事件失败需对账：" + evErr.Error(),
			Raw: &res,
		}
		return dec, evErr
	}
	return PublicationDecision{
		Status: PublishMerged, Merged: true, MergeSHA: res.MergeSHA,
		CandidateSHA: req.CandidateSHA, Reason: "已合入 mission",
		Raw: &res,
	}, nil
}

func mergeHeadExists(ctx context.Context, dir string) bool {
	gd, err := gitOutputRead(ctx, dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(strings.TrimSpace(gd), "MERGE_HEAD"))
	return err == nil
}

// PublishWork 按冻结 work 模式处理一个候选：auto 尝试自动合入，manual 登记待验收候选。
func (m *PublicationManager) PublishWork(ctx context.Context, req PublicationRequest) (PublicationDecision, error) {
	if m.frozen.Work == MergeModeManual {
		gateOK := req.CandidateSHA != "" && req.CandidateSHA == req.ApprovedSHA &&
			req.Gate.Complete && req.Gate.Pass && req.Gate.Artifact == req.CandidateSHA
		manualOnly := false
		if !gateOK {
			// 自动闸门未完整 pass 时，只有用户明确复核差异的完整人工证据才能登记，并标 ManualOnly=true 不冒充自动审阅。
			me := req.ManualEvidence
			if me == nil || !me.Manual || !me.ReviewedDiff || !me.Confirmed {
				return PublicationDecision{
					Status: PublishDeferred, CandidateSHA: req.CandidateSHA,
					Reason: "work=manual 登记待验收要求 Gate 完整 pass 且 Artifact==CandidateSHA，或具备完整人工复核证据（Manual/ReviewedDiff/Confirmed）",
				}, nil
			}
			manualOnly = true
		}
		pc, err := m.registerPending(req, manualOnly)
		if err != nil {
			return PublicationDecision{}, err
		}
		return PublicationDecision{
			Status: PublishPending, CandidateSHA: req.CandidateSHA, Pending: &pc,
			Reason: fmt.Sprintf("merge.work=manual：候选已登记待验收（ManualOnly=%v），等待用户确认精确 SHA", manualOnly),
		}, nil
	}
	return m.AutoMergeWork(ctx, req)
}

func (m *PublicationManager) registerPending(req PublicationRequest, manualOnly bool) (PendingCandidate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pc, err := m.registerPendingLocked(req)
	if err != nil {
		return PendingCandidate{}, err
	}
	pc.ManualOnly = manualOnly
	// ManualOnly 一并纳入摘要，防止把纯人工候选摘要冒充自动审查通过候选。
	pc.Digest = pendingDigest(pc)
	if err := m.savePendingLocked(pc); err != nil {
		return PendingCandidate{}, err
	}
	return pc, nil
}

// RegisterPendingCandidate 持久化登记一个「待验收」候选；同包新候选会取代旧候选，旧 action 不可再批准新 SHA。
func (m *PublicationManager) RegisterPendingCandidate(req PublicationRequest) (PendingCandidate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.registerPendingLocked(req)
}

func (m *PublicationManager) registerPendingLocked(req PublicationRequest) (PendingCandidate, error) {
	if req.CandidateSHA == "" || req.PackageID == "" {
		return PendingCandidate{}, errors.New("登记待验收候选需要非空 PackageID 与 CandidateSHA")
	}
	ruleDigest := m.frozen.RuleDigestOr(req.RuleDigest)
	pc := PendingCandidate{
		RunID: m.runID, PackageID: req.PackageID,
		CandidateSHA: req.CandidateSHA, ReviewedBase: req.BaseOID,
		Owns: append([]string(nil), req.Owns...), RuleDigest: ruleDigest,
		ApprovedAt: time.Now().UTC(),
	}
	pc.Digest = pendingDigest(pc)
	if err := m.savePendingLocked(pc); err != nil {
		return PendingCandidate{}, err
	}
	return pc, nil
}

func pendingDigest(pc PendingCandidate) string {
	raw, _ := json.Marshal(struct {
		CandidateSHA string
		ReviewedBase string
		Owns         []string
		RuleDigest   string
		ManualOnly   bool
	}{pc.CandidateSHA, pc.ReviewedBase, pc.Owns, pc.RuleDigest, pc.ManualOnly})
	return store.DigestBytes(raw)
}

func (m *PublicationManager) pendingPath(pkgID string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, pkgID)
	return filepath.Join(m.auditDir, "pending-"+safe+".json")
}

func (m *PublicationManager) savePendingLocked(pc PendingCandidate) error {
	if err := os.MkdirAll(m.auditDir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(pc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(m.pendingPath(pc.PackageID), append(b, '\n'), 0o600)
}

// PendingCandidate 从磁盘读取某包当前登记的待验收候选（跨进程可恢复）。
func (m *PublicationManager) PendingCandidate(pkgID string) (PendingCandidate, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := os.ReadFile(m.pendingPath(pkgID))
	if err != nil {
		if os.IsNotExist(err) {
			return PendingCandidate{}, false, nil
		}
		return PendingCandidate{}, false, err
	}
	var pc PendingCandidate
	if err := json.Unmarshal(b, &pc); err != nil {
		return PendingCandidate{}, false, fmt.Errorf("解析待验收候选文件失败: %w", err)
	}
	return pc, true, nil
}

// ManualWorkRequest 是人工确认 work=manual 候选合并的精确授权参数。
type ManualWorkRequest struct {
	PackageID        string
	CandidateSHA     string // 用户绑定的精确候选 SHA（绝不从页面当前 HEAD 猜测）
	ExpectedDigest   string // 候选审核/意图摘要（PendingCandidate.Digest）
	ActionID         string // 一次性动作 ID
	MissionDir       string
	MissionRef       string
	Branch           string
	MemberWorktree   string
	ManualEvidence   *ManualReviewEvidence
	UnresolvedScopes []string
	StopFacts        []agent.StopFacts
	// ClosedWriteIntents/ClosedWriteKeys 与自动路径同义：仅允许这些本 run 已完成写者预留的未释放写键
	// 落在候选 owns/成员 outbox 白名单内通过发布写域屏障，其它未闭合/Unknown/Cancelling 仍阻断。
	ClosedWriteIntents []string
	ClosedWriteKeys    []string
	// PeerAutoClosedWriteIntents/PeerAutoClosedWriteKeys 与 PublicationRequest 同义：仅用于 admitPublishScope
	// 忽略同 run 其它 AutoReview 包的干净闭环预留，不并入当前包 ClosedWriteIntents/Keys，不释放它们。
	PeerAutoClosedWriteIntents []string
	PeerAutoClosedWriteKeys    []string
	Confirmed                  bool
}

// ManualApproveWork 按用户绑定的精确 candidateSHA/expectedDigest/actionID 合并一次。
func (m *PublicationManager) ManualApproveWork(ctx context.Context, req ManualWorkRequest) (PublicationDecision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !req.Confirmed {
		return PublicationDecision{Status: PublishRefused, Reason: "缺少显式 Confirmed=true"}, errors.New("manual work approve requires Confirmed=true")
	}
	pc, ok, err := m.loadPendingLocked(req.PackageID)
	if err != nil {
		return PublicationDecision{}, err
	}
	if !ok {
		return PublicationDecision{Status: PublishRefused, Reason: "未找到该包的待验收候选"}, ErrCandidateMismatch
	}
	if pc.Invalidated {
		// 人工打回已使旧待验收候选失效：旧记录不得再授权真实合并，必须等新候选重新审查/登记。
		return PublicationDecision{Status: PublishRefused, CandidateSHA: pc.CandidateSHA,
			Reason: "待验收候选已失效（原因：" + pc.InvalidatedReason + "），拒绝合并旧候选"}, ErrCandidateMismatch
	}
	if pc.Published {
		return PublicationDecision{Status: PublishRefused, CandidateSHA: pc.CandidateSHA, Reason: "该候选已发布过，拒绝重复合并"}, ErrCandidateMismatch
	}
	if req.CandidateSHA == "" || req.CandidateSHA != pc.CandidateSHA {
		return PublicationDecision{Status: PublishRefused, CandidateSHA: req.CandidateSHA, Reason: "传入 candidateSHA 与当前待验收精确候选不一致（可能已被新提交取代），拒绝授权"}, ErrCandidateMismatch
	}
	if req.ExpectedDigest == "" || req.ExpectedDigest != pc.Digest {
		return PublicationDecision{Status: PublishRefused, CandidateSHA: req.CandidateSHA, Reason: "expectedDigest 与候选审核摘要绑定不一致"}, ErrCandidateMismatch
	}
	if unres := m.unresolvedScopeReason(req.UnresolvedScopes, req.StopFacts); unres != "" {
		return PublicationDecision{Status: PublishNeedsHuman, NeedsHuman: true, CandidateSHA: pc.CandidateSHA, Reason: unres}, nil
	}
	pubReq := PublicationRequest{
		RunID: m.runID, PackageID: req.PackageID,
		CandidateSHA: pc.CandidateSHA, ApprovedSHA: pc.CandidateSHA,
		BaseOID: pc.ReviewedBase, Owns: pc.Owns, RuleDigest: pc.RuleDigest,
		MissionDir: req.MissionDir, MissionRef: req.MissionRef,
		Branch: req.Branch, MemberWorktree: req.MemberWorktree,
		ClosedWriteIntents:         append([]string(nil), req.ClosedWriteIntents...),
		ClosedWriteKeys:            append([]string(nil), req.ClosedWriteKeys...),
		PeerAutoClosedWriteIntents: append([]string(nil), req.PeerAutoClosedWriteIntents...),
		PeerAutoClosedWriteKeys:    append([]string(nil), req.PeerAutoClosedWriteKeys...),
	}
	if m.scope != nil {
		// 与自动路径一致使用 admitPublishScope：声明了 ClosedWriteIntents 时仅放宽本包已完成写者预留的
		// 未释放写键（未声明时内部回退等价 plain Admit），仍阻断其它未闭合/Unknown/Cancelling 写域。
		dec := m.admitPublishScope(pubReq)
		if !dec.Allowed {
			return PublicationDecision{Status: PublishNeedsHuman, NeedsHuman: true, CandidateSHA: pc.CandidateSHA, Reason: "写域屏障未闭合：" + strings.Join(dec.Reasons, "; ")}, nil
		}
	}
	dec, mErr := m.executeMergeLocked(ctx, pubReq, MergeModeManual, req.ActionID, pc.RuleDigest)
	if dec.Merged {
		pc.Published = true
		pc.MergeCommit = dec.MergeSHA
		if sErr := m.savePendingLocked(pc); sErr != nil {
			return dec, errors.Join(mErr, fmt.Errorf("合并已完成但更新待验收状态失败: %w", sErr))
		}
	}
	return dec, mErr
}

func (m *PublicationManager) loadPendingLocked(pkgID string) (PendingCandidate, bool, error) {
	b, err := os.ReadFile(m.pendingPath(pkgID))
	if err != nil {
		if os.IsNotExist(err) {
			return PendingCandidate{}, false, nil
		}
		return PendingCandidate{}, false, err
	}
	var pc PendingCandidate
	if err := json.Unmarshal(b, &pc); err != nil {
		return PendingCandidate{}, false, err
	}
	return pc, true, nil
}

// InvalidatePendingCandidate 把仍绑定 candidate 的待验收候选持久标记为 Invalidated（人工打回使旧候选失效）：
// 只改该审计文件，绝不删除墓碑/写域/现场，也不改 Published/MergeCommit 审计事实。已 Published 的候选拒绝标记失效
// （已发布历史不可被人工打回作废）；文件已被另一候选取代时视为无操作（新文件不受旧动作影响）。
func (m *PublicationManager) InvalidatePendingCandidate(pkgID, candidate, reason, actionID string, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pc, ok, err := m.loadPendingLocked(pkgID)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	if candidate != "" && pc.CandidateSHA != candidate {
		return false, nil
	}
	if pc.Published {
		return false, fmt.Errorf("待验收候选（candidate=%s）已 Published（mergeCommit=%s），不能被标记失效", pc.CandidateSHA, pc.MergeCommit)
	}
	if pc.Invalidated {
		return true, nil
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	pc.Invalidated = true
	pc.InvalidatedReason = reason
	pc.InvalidatedByActionID = actionID
	pc.InvalidatedAt = at
	if err := m.savePendingLocked(pc); err != nil {
		return false, err
	}
	return true, nil
}

// markPendingPublished 在 Engine 对账补齐发布状态后同步待验收文件：仅当文件仍绑定同一候选时写入
// Published+MergeCommit（幂等）；已被新候选取代或绑定不同 mergeCommit 时拒绝覆盖并返回错误。
func (m *PublicationManager) markPendingPublished(pkgID, candidate, mergeSHA string) error {
	if mergeSHA == "" || !isHexGitOID(mergeSHA) {
		return errors.New("markPendingPublished 需要真实 mergeCommit OID")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	pc, ok, err := m.loadPendingLocked(pkgID)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if pc.CandidateSHA != candidate {
		// 待验收文件已被新候选取代：旧合并结果不写回新文件。
		return nil
	}
	if pc.Published {
		if pc.MergeCommit == "" {
			pc.MergeCommit = mergeSHA
			return m.savePendingLocked(pc)
		}
		if pc.MergeCommit != mergeSHA {
			return fmt.Errorf("待验收文件已发布为 mergeCommit %s，与本次对账结果 %s 不一致", pc.MergeCommit, mergeSHA)
		}
		return nil
	}
	pc.Published = true
	pc.MergeCommit = mergeSHA
	return m.savePendingLocked(pc)
}

// MainMergeRequest 描述把 mission 合回工作区主分支的请求。
type MainMergeRequest struct {
	MainDir           string // 工作区主 checkout（当前应在 TargetRef 上）
	TargetRef         string // 记录的原目标分支，如 refs/heads/main 或 main
	ExpectedHead      string // 记录的原目标 HEAD
	MissionRef        string // 默认 m.wm.MissionRef
	VerdictJSON       []byte // verdict.json 原文，用 verdict.ValidateVerdict 校验
	KnownACs          []string
	PassedACs         []string // 可选：已校验的逐 AC pass 列表（与 VerdictJSON 二选一）
	AllACs            []string // 与 PassedACs 配合校验完整性
	PolicyDigest      string   // 授权策略摘要，必须与 MergePolicyDigest 一致
	MergePolicyDigest string
	ActionID          string
	Confirmed         bool // manual 模式需用户显式确认；auto 模式也作为授权确认
}

// MainMergeDecision 是 mission -> main 合并判定结果。
type MainMergeDecision struct {
	Status     string
	NeedsHuman bool
	Merged     bool
	MergeSHA   string
	Reason     string
	Conflicts  []string
}

// MergeMain 按冻结 main 策略把 mission 合回主分支；manual 默认绝不自动合并，auto 也需终验全 pass、分支/HEAD 未漂移且目录干净。
func (m *PublicationManager) MergeMain(ctx context.Context, req MainMergeRequest) (MainMergeDecision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.frozen.Main == MergeModeManual {
		return MainMergeDecision{
			Status: PublishRefused, Reason: "merge.main=manual：绝不自动把 mission 合回主分支，需用户在已验证目标上显式执行人工流程",
		}, nil
	}
	if !req.Confirmed {
		return MainMergeDecision{Status: PublishRefused, Reason: "main=auto 仍需授权确认 Confirmed=true"}, nil
	}
	targetFull := req.TargetRef
	if !strings.HasPrefix(targetFull, "refs/") {
		targetFull = "refs/heads/" + targetFull
	}
	// 幂等账本（持久化到 auditDir）：同一 actionID 相同请求直接返回首次结果，绝不重复 git merge。
	actionKey := req.ActionID
	if actionKey == "" {
		actionKey = "main-merge-auto-" + store.DigestBytes(mustMainJSON(req))[:20]
	}
	reqDigest := store.DigestBytes(mustMainJSON(req))
	if prev, found, lErr := m.loadMainResult(actionKey); lErr != nil {
		return MainMergeDecision{}, lErr
	} else if found {
		if prev.ReqDigest != reqDigest {
			return MainMergeDecision{Status: PublishRefused, Reason: "同 ActionID 对应不同 main 合并参数，拒绝幂等重放"}, ErrCandidateMismatch
		}
		return prev.Result, nil
	}

	missionRef := req.MissionRef
	if missionRef == "" {
		missionRef = m.wm.MissionRef
	}
	actionID := actionKey
	curHead := ""
	var res MainMergeDecision
	var runErr error
	var statusLabel = "failed"
	sourceS := ""

	// 先核验目标目录与 merge 门禁；任何进入真实合并失败或前置阻断的情况都如实写 merge 审计事件。
	if m.frozen.Main != MergeModeAuto {
		res = MainMergeDecision{Status: PublishRefused, Reason: "merge.main 非 auto，拒绝执行 main 合并"}
		statusLabel = "refused"
	} else if req.PolicyDigest == "" || req.PolicyDigest != req.MergePolicyDigest {
		res = MainMergeDecision{Status: PublishRefused, NeedsHuman: true, Reason: "授权策略摘要与冻结 merge 策略不一致"}
		runErr = ErrCandidateMismatch
		statusLabel = "refused"
	} else if reason := m.verifyFinalVerdict(req); reason != "" {
		res = MainMergeDecision{Status: PublishNeedsHuman, NeedsHuman: true, Reason: "终验未逐 AC 通过：" + reason}
		statusLabel = "refused"
	} else {
		symRef, sErr := gitOutputRead(ctx, req.MainDir, "symbolic-ref", "-q", "HEAD")
		curHead, _ = gitRevParse(ctx, req.MainDir, "HEAD")
		if sErr != nil || strings.TrimSpace(symRef) != targetFull {
			res = MainMergeDecision{Status: PublishRefused, NeedsHuman: true, Reason: fmt.Sprintf("主工作目录当前分支 %s 不是已验证目标分支 %s", strings.TrimSpace(symRef), targetFull)}
			statusLabel = "refused"
		} else if req.ExpectedHead == "" || curHead != req.ExpectedHead {
			res = MainMergeDecision{Status: PublishRefused, NeedsHuman: true, Reason: fmt.Sprintf("目标分支 HEAD 已漂移：当前 %s != 期望 %s", curHead, req.ExpectedHead)}
			statusLabel = "refused"
		} else if dirty, dErr := worktree.WorktreeDirty(ctx, req.MainDir); dErr != nil {
			return MainMergeDecision{}, dErr
		} else if dirty {
			porcelain, _ := gitOutputRead(ctx, req.MainDir, "status", "--porcelain", "--untracked-files=all")
			res = MainMergeDecision{Status: PublishRefused, NeedsHuman: true, Reason: "主工作目录存在未提交改动（git status 不干净），拒绝合回: " + porcelain}
			statusLabel = "refused"
		} else if mergeHeadExists(ctx, req.MainDir) {
			res = MainMergeDecision{Status: PublishNeedsHuman, NeedsHuman: true, Reason: "主工作目录存在未完成 merge（MERGE_HEAD），拒绝叠加合并"}
			statusLabel = "failed"
		} else if missionOID, mHeadErr := gitRevParse(ctx, m.repo, missionRef); mHeadErr != nil {
			return MainMergeDecision{}, mHeadErr
		} else {
			sourceS = missionOID
			res, runErr = m.gitMainNoFF(ctx, req.MainDir, targetFull, curHead, sourceS, actionID)
			if runErr != nil {
				res.Status = PublishNeedsHuman
				res.NeedsHuman = true
				res.Reason = "mission 合回主分支失败/冲突，保留现场交人：" + runErr.Error()
				res.Conflicts, _ = gitLines(ctx, req.MainDir, "diff", "--name-only", "--diff-filter=U")
				statusLabel = "conflict"
				if len(res.Conflicts) == 0 {
					statusLabel = "failed"
				}
			} else {
				res.Status = PublishMerged
				res.Merged = true
				res.Reason = "mission 已合回主分支"
				statusLabel = "done"
			}
		}
	}

	// 审计事件：成功、冲突、失败与拒绝均写 merge 事件，AppendEvent 出错用 errors.Join 一并返回。
	var evErr error
	if m.st != nil {
		data, _ := json.Marshal(map[string]any{
			"source": sourceS, "sourceBranch": missionRef, "targetRef": targetFull,
			"originH": curHead, "commit": res.MergeSHA, "mergeCommit": res.MergeSHA,
			"actionId": actionID, "status": statusLabel, "reason": res.Reason, "conflicts": res.Conflicts,
		})
		_, evErr = m.st.AppendEvent(m.runID, store.EventRecord{Kind: "merge", Body: "main merge " + statusLabel, Data: data})
	}
	if evErr != nil {
		return res, errors.Join(runErr, fmt.Errorf("写入 main merge 审计事件失败: %w", evErr))
	}

	// 持久化 ActionID 幂等结果（仅对真实执行完成或合并冲突/失败的确定性结果落盘；纯 precheck refused 不占用 actionID）。
	if statusLabel == "done" || statusLabel == "conflict" || statusLabel == "failed" {
		if sErr := m.saveMainResult(actionKey, mainResultRecord{ReqDigest: reqDigest, Result: res}); sErr != nil {
			return res, errors.Join(runErr, fmt.Errorf("持久化 main merge 幂等记录失败: %w", sErr))
		}
	}
	if runErr != nil && statusLabel == "failed" && len(res.Conflicts) == 0 && statusLabel != "conflict" {
		return res, runErr
	}
	if statusLabel == "conflict" {
		return res, errors.Join(runErr, worktree.ErrNeedsHuman)
	}
	return res, nil
}

type mainResultRecord struct {
	ReqDigest string
	Result    MainMergeDecision
}

func mustMainJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func safeActionFileName(actionKey string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, actionKey)
}

func (m *PublicationManager) mainResultPath(actionKey string) string {
	return filepath.Join(m.auditDir, "main-merge-result-"+safeActionFileName(actionKey)+".json")
}

func (m *PublicationManager) loadMainResult(actionKey string) (mainResultRecord, bool, error) {
	b, err := os.ReadFile(m.mainResultPath(actionKey))
	if err != nil {
		if os.IsNotExist(err) {
			return mainResultRecord{}, false, nil
		}
		return mainResultRecord{}, false, err
	}
	var rec mainResultRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return mainResultRecord{}, false, err
	}
	return rec, true, nil
}

func (m *PublicationManager) saveMainResult(actionKey string, rec mainResultRecord) error {
	if err := os.MkdirAll(m.auditDir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(m.mainResultPath(actionKey), append(b, '\n'), 0o600)
}

func (m *PublicationManager) verifyFinalVerdict(req MainMergeRequest) string {
	if len(req.KnownACs) == 0 {
		return "缺少 KnownACs 已知验收标准全集，无法证明逐 AC 全覆盖（拒绝空列表冒充全 pass）"
	}
	// AllACs 若显式给出，必须与 KnownACs 一致且无重复。
	if len(req.AllACs) > 0 {
		if hasDuplicateStrings(req.AllACs) {
			return "AllACs 含重复 AC 项，拒绝重复计数冒充全覆盖"
		}
		if len(req.AllACs) != len(req.KnownACs) {
			return "AllACs 与 KnownACs 数量不一致"
		}
	}
	if len(req.VerdictJSON) > 0 {
		v, err := verdict.ValidateVerdict(req.VerdictJSON, req.KnownACs)
		if err != nil {
			return err.Error()
		}
		if v.Overall != "pass" || len(v.Items) == 0 {
			return "verdict overall 非 pass 或为空"
		}
		for _, it := range v.Items {
			if !it.Pass {
				return fmt.Sprintf("AC %s 未通过", it.AC)
			}
		}
		return ""
	}
	if len(req.AllACs) == 0 {
		req.AllACs = req.KnownACs
	}
	if hasDuplicateStrings(req.PassedACs) {
		return "PassedACs 含重复 AC 项，拒绝重复计数冒充全覆盖"
	}
	if len(req.PassedACs) != len(req.AllACs) {
		return "缺少逐 AC pass 列表或 AC 未全部覆盖"
	}
	passSet := map[string]bool{}
	for _, ac := range req.PassedACs {
		passSet[ac] = true
	}
	for _, ac := range req.AllACs {
		if !passSet[ac] {
			return "AC " + ac + " 未在 pass 列表中"
		}
	}
	return ""
}

func hasDuplicateStrings(in []string) bool {
	seen := map[string]bool{}
	for _, s := range in {
		if seen[s] {
			return true
		}
		seen[s] = true
	}
	return false
}

func (m *PublicationManager) gitMainNoFF(ctx context.Context, dir, targetRef, originH, sourceS, actionID string) (MainMergeDecision, error) {
	if _, err := gitOutput(ctx, dir, "merge", "--no-ff", "--no-edit", sourceS); err != nil {
		return MainMergeDecision{}, err
	}
	head, err := gitRevParse(ctx, dir, "HEAD")
	if err != nil {
		return MainMergeDecision{}, err
	}
	if err := worktree.VerifyMergeCommit(ctx, dir, head, originH, sourceS); err != nil {
		return MainMergeDecision{}, err
	}
	refOID, err := gitRevParse(ctx, dir, targetRef)
	if err != nil || refOID != head {
		return MainMergeDecision{}, fmt.Errorf("merge 后目标 ref %s 与 HEAD 不一致", targetRef)
	}
	return MainMergeDecision{
		Status: "merged", Merged: true, MergeSHA: head,
	}, nil
}

func gitBaseArgs(dir string) []string {
	noHooks := filepath.Join(os.TempDir(), "coagents-nonexistent-hooks-dir-9f3a7c")
	return []string{
		"--literal-pathspecs", "-C", dir,
		"-c", "core.autocrlf=false",
		"-c", "commit.gpgSign=false",
		"-c", "core.quotePath=false",
		"-c", "core.hooksPath=" + noHooks,
		"-c", "gc.auto=0",
	}
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append(gitBaseArgs(dir), args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s 失败: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// gitOutputRead 只用于只读 Git 查询：本机 Windows 高负载下 git.exe 偶发把 R6016(runtime) 噪声混入输出，
// 对只读命令做有限重试，避免被污染的 OID/ref 进入路径/审计；绝不用于 git merge 等副作用命令。
func gitOutputRead(ctx context.Context, dir string, args ...string) (string, error) {
	for attempt := 0; attempt < 4; attempt++ {
		out, err := gitOutput(ctx, dir, args...)
		noisy := strings.Contains(out, "R6016") || strings.Contains(out, "not enough space for thread data")
		if err != nil {
			noisy = noisy || strings.Contains(err.Error(), "R6016") || strings.Contains(err.Error(), "not enough space for thread data")
		}
		if !noisy {
			return out, err
		}
		if attempt == 3 {
			if err != nil {
				return "", err
			}
			return "", fmt.Errorf("git %s 输出含环境噪声 R6016（重试后仍失败）", strings.Join(args, " "))
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	return "", errors.New("unreachable")
}

func gitRevParse(ctx context.Context, dir, rev string) (string, error) {
	return gitOutputRead(ctx, dir, "rev-parse", "--verify", rev)
}

func gitLines(ctx context.Context, dir string, args ...string) ([]string, error) {
	out, err := gitOutputRead(ctx, dir, args...)
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

// ---------------------------------------------------------------------------
// Engine 审核通过后的发布接线：work=manual 保持 passed，work=auto 走真实 PublicationManager 门禁与合并
// ---------------------------------------------------------------------------

// canonicalRunMissionRef 返回本 run 唯一允许的 mission 分支完整引用（refs/heads/coagents/<run-id>/mission）。
func canonicalRunMissionRef(st *RunState) (string, error) {
	br, err := worktree.MissionBranch(st.ID)
	if err != nil {
		return "", err
	}
	return "refs/heads/" + br, nil
}

// initRunMission 在 run 建立时实际创建/核验规范 mission 分支与工作树，并记录创建时实际基点 BaseOID。
// 仅当 Repo 指向含提交的真实 Git 仓库时执行；非 Git/无提交时不伪造上下文，work=auto 后续保守停住或拒绝。
// 显式传入非规范 MissionRef（如 refs/heads/main）时绝不创建/移动任何分支，留待自动合并门禁明确拒绝。
func (e *Engine) initRunMission(st *RunState) {
	if st == nil {
		return
	}
	repo := firstNonEmpty(st.Repo, e.repo)
	if repo == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repoHead, err := gitRevParse(ctx, repo, "HEAD")
	if err != nil || !isHexGitOID(repoHead) {
		return // 不是含提交的 Git 仓库：不创建 mission
	}
	// main=auto 的审计快照：在创建/改动 mission 分支之前记录工作区主 checkout 根、当前分支与原 HEAD；
	// 合并时必须仍在该分支且 HEAD 未漂移。detached HEAD 不记录目标分支，后续 main=auto 保守停 needs-human。
	if st.MainDir == "" {
		st.MainDir = repo
		if top, topErr := gitOutputRead(ctx, repo, "rev-parse", "--show-toplevel"); topErr == nil && strings.TrimSpace(top) != "" {
			st.MainDir = strings.TrimSpace(top)
		}
	}
	if st.MainTargetRef == "" {
		if symRef, symErr := gitOutputRead(ctx, st.MainDir, "symbolic-ref", "-q", "HEAD"); symErr == nil {
			if symRef = strings.TrimSpace(symRef); strings.HasPrefix(symRef, "refs/heads/") {
				st.MainTargetRef = symRef
				st.MainBaseHead = repoHead
			}
		}
	}
	expectedRef, err := canonicalRunMissionRef(st)
	if err != nil {
		return
	}
	rawRef := strings.TrimSpace(st.MissionRef)
	normRef := normalizeAutoMissionRef(rawRef)
	switch {
	case rawRef == "":
		st.MissionRef = expectedRef
	case normRef == expectedRef:
		st.MissionRef = expectedRef
	case isCanonicalCoagentsMissionRef(normRef):
		// Continue 新 run 继承上一 run/e.missionRef 的规范 mission 引用：按空处理并派生本 run 规范分支。
		st.MissionRef = expectedRef
	default:
		return // 非规范 missionRef（如 refs/heads/main）：保留原值但不创建/不改写任何分支，自动合并门禁将拒绝
	}
	missionHead, herr := gitRevParse(ctx, repo, expectedRef)
	baseOID := repoHead
	if herr == nil && isHexGitOID(missionHead) {
		baseOID = missionHead
	}
	wm, err := worktree.NewManager(ctx, repo, st.ID, baseOID)
	if err != nil {
		return
	}
	missionDir := filepath.Join(repo, ".coagents", "worktrees", st.ID, "mission-wt")
	if fi, serr := os.Stat(missionDir); serr == nil && fi.IsDir() {
		// 已存在 mission 工作树必须真实检出规范 mission 分支且与 ref/HEAD 一致，否则不认。
		symRef, sErr := gitOutputRead(ctx, missionDir, "symbolic-ref", "-q", "HEAD")
		wtHead, wErr := gitRevParse(ctx, missionDir, "HEAD")
		refHead, rErr := gitRevParse(ctx, repo, expectedRef)
		if sErr != nil || wErr != nil || rErr != nil || strings.TrimSpace(symRef) != expectedRef || wtHead != refHead {
			return
		}
	} else if os.IsNotExist(serr) {
		if err := wm.CreateMissionWorktree(ctx, missionDir); err != nil {
			return
		}
	} else {
		return
	}
	actualBase, err := gitRevParse(ctx, repo, expectedRef)
	if err != nil || !isHexGitOID(actualBase) {
		return
	}
	st.BaseOID = actualBase
	st.MissionDir = missionDir
}

// autoAuditBase 按“当前 mission HEAD 与候选提交的 merge-base”计算本次发布的精确审计基点与审批基点。
// 多包连续合入时，后续候选可能基于前一候选提交：不能复用 run 创建时的初始 BaseOID，否则会把前包改动误判越界。
func autoAuditBase(ctx context.Context, repo, missionRef, candidate string) (string, error) {
	if repo == "" {
		return "", errors.New("缺少 repo，无法计算候选审计基点")
	}
	if !isHexGitOID(candidate) {
		return "", fmt.Errorf("候选提交 %q 非完整 40 位 OID", candidate)
	}
	missionHead, err := gitRevParse(ctx, repo, missionRef)
	if err != nil {
		return "", fmt.Errorf("解析 mission HEAD 失败: %w", err)
	}
	base, err := gitOutputRead(ctx, repo, "merge-base", missionHead, candidate)
	if err != nil {
		return "", fmt.Errorf("计算 mission HEAD 与候选的 merge-base 失败: %w", err)
	}
	base = strings.TrimSpace(base)
	if !isHexGitOID(base) {
		return "", fmt.Errorf("merge-base 结果 %q 非完整 40 位 OID", base)
	}
	return base, nil
}

// normalizeAutoMissionRef 把分支短名补全为 refs/heads/...：worktree.Merge 要求明确的目标分支引用。
func normalizeAutoMissionRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, "refs/") {
		return ref
	}
	return "refs/heads/" + ref
}

// isCanonicalCoagentsMissionRef 识别任一 coagents run 的规范 mission 分支（coagents/<run-id>/mission）。
// Continue 创建新 run 时 e.missionRef/上一 run 的规范 mission 引用会被带入，新 run 应据此派生自己的规范分支；
// 而 refs/heads/main 等其它分支仍按非规范显式引用拒绝。
func isCanonicalCoagentsMissionRef(ref string) bool {
	ref = strings.TrimSpace(ref)
	if !strings.HasPrefix(ref, "refs/heads/coagents/") || !strings.HasSuffix(ref, "/mission") {
		return false
	}
	mid := strings.TrimSuffix(strings.TrimPrefix(ref, "refs/heads/coagents/"), "/mission")
	return mid != "" && !strings.Contains(mid, "/")
}

// frozenRunMerge 只从冻结配置解析合并模式：优先会话冻结规则快照中的 Merge（与 NewPublicationManager 一致），
// 否则回退到 run 建立时冻结的 Merge 文本；绝不读取 UI 当前临时值。
func frozenRunMerge(st *RunState, sess *SessionState) (FrozenMerge, error) {
	if sess != nil && strings.TrimSpace(sess.FrozenRules.Merge) != "" {
		return FrozenMergeFromRules(sess.FrozenRules)
	}
	return ParseFrozenMerge(st.Merge)
}

// autoMergeTimeout 为 loop 内同步自动合并设置上界，避免 Git 操作无限阻塞串行循环。
const autoMergeTimeout = 60 * time.Second

// publishPassedPackage 在真实收齐闸门 Approved 后按冻结 work 策略处理发布：
//   - work=manual 且真实 gated pass：保持 PkgPassed/ReviewPassed，并用与自动路径相同的权威请求登记 durable
//     pending 候选（PublishWork 的 manual 分支只 registerPending，不合并，mission 不动）；上下文不足则停在
//     PkgPassed 并写真实原因，不登记 pending；
//   - work=manual 且无 gates（旧单审路径）：保持既有 PkgPassed/reason 行为，不登记 pending、不触碰 Git；
//   - work=auto 且无真实收齐分片裁定（gate 为空）：保守停在 PkgPassed 并写明未接入/未收齐审阅分片；
//   - work=auto 且裁定真实：先核对规范 MissionRef/已创建 mission 上下文，按候选 merge-base 计算审计基点，
//     校验全部冻结只读审阅分片/精确候选/干净写者 worktree，随后调用 PublicationManager.AutoMergeWork；
//     仅真实 merge 且落盘成功才转 PkgPublished、记录 MergeCommit 并释放本包已完成写者写域；
//     已合入候选先按动作审计与真实 Git parents/tree 对账（本动作完成则补记，否则 needs-human）。
func (e *Engine) publishPassedPackage(st *RunState, pkg *PackageState, reviewer agent.MemberID, gate *GateSummary, fragments []ReviewFragment) error {
	sess := e.sessions[st.SessionID]
	fm, err := frozenRunMerge(st, sess)
	if err != nil {
		pkg.Reason = "审查通过（NormalizedVerdict=pass）；冻结 merge 配置无法解析，保守停在 passed 不自动合并: " + err.Error()
		return nil
	}
	if fm.Work == MergeModeManual {
		if gate == nil {
			// 旧单审路径没有真实 ReviewGate 收齐裁定：保持既有 reason 与行为，不登记 pending、不触碰 Git。
			return nil
		}
		return e.registerManualGatedPassPending(st, pkg, reviewer, gate, fragments)
	}
	if fm.Work != MergeModeAuto {
		return nil
	}
	repo := firstNonEmpty(st.Repo, e.repo)
	rawRef := strings.TrimSpace(firstNonEmpty(st.MissionRef, e.missionRef))
	expectedRef, refErr := canonicalRunMissionRef(st)
	if rawRef != "" && (refErr != nil || normalizeAutoMissionRef(rawRef) != expectedRef) {
		return e.markAutoMergeNeedsHuman(st, pkg, fmt.Sprintf("MissionRef=%q 非本 run 规范 mission 分支 %s，拒绝自动合并（不得绕过 main=manual）", rawRef, expectedRef))
	}
	if gate == nil || !gate.Complete || !gate.Pass || gate.Artifact == "" {
		pkg.Status = PkgPassed
		pkg.Reason = "审查通过（NormalizedVerdict=pass）；work=auto 未自动合并：未接入/未收齐审阅分片，不能自动合并"
		return nil
	}
	var missing []string
	if repo == "" {
		missing = append(missing, "Repo")
	}
	if rawRef == "" {
		missing = append(missing, "MissionRef")
	}
	if st.MissionDir == "" {
		missing = append(missing, "MissionDir")
	}
	if !isHexGitOID(st.BaseOID) {
		missing = append(missing, "BaseOID")
	}
	if len(missing) > 0 {
		pkg.Status = PkgPassed
		pkg.Reason = "审查通过（NormalizedVerdict=pass）；auto 合并未执行：缺少 mission 上下文（" +
			strings.Join(missing, ", ") + "），保守停在 passed 且不假称已合入 mission"
		return nil
	}
	missionRef := normalizeAutoMissionRef(rawRef)
	ctx, cancel := context.WithTimeout(context.Background(), autoMergeTimeout)
	defer cancel()
	req, gateReason := e.prepareAutoMergeRequest(ctx, st, pkg, reviewer, gate, fragments)
	if gateReason != "" {
		return e.markAutoMergeNeedsHuman(st, pkg, "自动合并闸门未完整："+gateReason)
	}
	closedSteps, _, _ := e.packageClosableWriterSteps(st, pkg)
	if worktree.IsMergedInto(ctx, repo, req.CandidateSHA, missionRef) {
		if mergeSHA, ok := e.reconcileAutoMerge(ctx, st, pkg, req, ""); ok {
			return e.completeAutoMerge(st, pkg, req, mergeSHA, closedSteps)
		}
		return e.markAutoMergeNeedsHuman(st, pkg, "候选提交 "+shortSHA(req.CandidateSHA)+
			" 已是 mission 祖先但无法证明由本动作合入，拒绝重复合并，需人工对账")
	}
	pm, perr := e.publicationManagerForRun(st, sess, fm, repo, missionRef)
	if perr != nil {
		return e.markAutoMergeNeedsHuman(st, pkg, "自动合并器初始化失败："+perr.Error())
	}
	dec, mergeErr := pm.AutoMergeWork(ctx, req)
	if mergeErr == nil && dec.Merged && dec.MergeSHA != "" {
		return e.completeAutoMerge(st, pkg, req, dec.MergeSHA, closedSteps)
	}
	// PM 已在收尾出错时保留真实 MergeSHA（或 git 实际已产生 merge）：按动作审计 + parents/tree 对账后补记，
	// 无法证明属于本动作的结果一律 needs-human，绝不重复 merge 或假称成功。
	if dec.MergeSHA != "" || mergeErr != nil {
		if mergeSHA, ok := e.reconcileAutoMerge(ctx, st, pkg, req, dec.MergeSHA); ok {
			return e.completeAutoMerge(st, pkg, req, mergeSHA, closedSteps)
		}
	}
	reason := dec.Reason
	if reason == "" && mergeErr != nil {
		reason = mergeErr.Error()
	}
	if reason == "" {
		reason = "自动合并未完成（status=" + dec.Status + "）"
	}
	if mergeErr != nil && !strings.Contains(reason, mergeErr.Error()) {
		reason += "（" + mergeErr.Error() + "）"
	}
	if dec.MergeSHA != "" && !strings.Contains(reason, dec.MergeSHA) {
		reason += "（已产生/疑似 merge commit: " + dec.MergeSHA + "，需人工对账）"
	}
	return e.markAutoMergeNeedsHuman(st, pkg, reason)
}

// registerManualGatedPassPending 处理 work=manual 的真实 gated pass：用与自动路径一致的权威
// PublicationRequest（真实候选 HEAD/干净度/独立只读分片/审计基点/闭合写域）登记 durable 待验收候选。
// 只有 PublishWork 明确返回 ManualOnly=false 的 PendingCandidate 才写 Engine Pending* 字段；任何证据不足或登记
// 未成功都留在 PkgPassed 并写真实原因，清空 Pending*，不假称可合并、不触碰 mission。
func (e *Engine) registerManualGatedPassPending(st *RunState, pkg *PackageState, reviewer agent.MemberID, gate *GateSummary, fragments []ReviewFragment) error {
	const passReason = "审查通过（NormalizedVerdict=pass）"
	clearPending := func() {
		pkg.PendingDigest = ""
		pkg.PendingCandidateSHA = ""
		pkg.PendingManualOnly = false
	}
	fail := func(reason string) error {
		clearPending()
		pkg.Reason = passReason + "；work=manual 未登记待验收候选：" + reason
		return nil
	}
	if gate == nil || !gate.Complete || !gate.Pass || gate.Artifact == "" || gate.Artifact != pkg.ApprovedSHA {
		return fail("缺少完整收齐且绑定当前 ApprovedSHA 的真实 ReviewGate 裁定（GateSummary 不完整）")
	}
	if len(pkg.ReviewShards) == 0 || len(fragments) == 0 || len(fragments) != len(pkg.ReviewShards) {
		return fail(fmt.Sprintf("收齐分片数 %d 与必需槽位 %d 不匹配（或未配置分片）", len(fragments), len(pkg.ReviewShards)))
	}
	repo, missionRef, err := e.validateRunMissionBinding(st)
	if err != nil {
		return fail(err.Error())
	}
	sess := e.sessions[st.SessionID]
	fm, err := frozenRunMerge(st, sess)
	if err != nil {
		return fail("冻结 merge 配置无法解析: " + err.Error())
	}
	ctx, cancel := context.WithTimeout(context.Background(), autoMergeTimeout)
	defer cancel()
	// MissionDir/BaseOID 缺失或 MissionDir 不是可用 Git 工作树时不登记 pending：否则 merge 卡会 enabled 而
	// package.merge 必然在「MissionDir 不能为空/无法合并」处失败，等于登记了一个不可执行的待验收候选。
	if why := verifyMissionContext(ctx, repo, missionRef, st); why != "" {
		return fail(why + "：mission 工作树/基点不可用，保守留在 passed 且不登记待验收候选")
	}
	req, gateReason := e.prepareAutoMergeRequest(ctx, st, pkg, reviewer, gate, fragments)
	if gateReason != "" {
		return fail(gateReason)
	}
	pm, err := e.publicationManagerForRun(st, sess, fm, repo, missionRef)
	if err != nil {
		return fail("发布管理器初始化失败: " + err.Error())
	}
	// 新候选通过时旧候选的 Engine pending 摘要自然失效：先清掉，登记成功后再写新值，失败时保持空。
	clearPending()
	dec, err := pm.PublishWork(ctx, req)
	if err != nil {
		return fail("登记待验收候选失败: " + err.Error())
	}
	if dec.Status != PublishPending || dec.Pending == nil || dec.Pending.CandidateSHA != req.CandidateSHA ||
		dec.Pending.Digest == "" || dec.Pending.ManualOnly {
		reason := dec.Reason
		if reason == "" {
			reason = "status=" + dec.Status
		}
		return fail("登记待验收候选未成功（" + reason + "）")
	}
	pkg.PendingDigest = dec.Pending.Digest
	pkg.PendingCandidateSHA = dec.Pending.CandidateSHA
	pkg.PendingManualOnly = false
	pkg.Status = PkgPassed
	pkg.Reason = passReason + "；work=manual 已登记待验收候选（" + shortSHA(dec.Pending.CandidateSHA) +
		"，digest " + shortSHA(dec.Pending.Digest) + "），等待用户确认合并"
	return nil
}

// prepareAutoMergeRequest 从真实收齐且 Approved 的 ReviewGate 裁定与 run 上下文构造自动合并请求。
// 返回非空 reason 表示证据不足/候选绑定失效/审阅基线漂移，调用方必须停止并交人。
func (e *Engine) prepareAutoMergeRequest(ctx context.Context, st *RunState, pkg *PackageState, reviewer agent.MemberID, gate *GateSummary, fragments []ReviewFragment) (PublicationRequest, string) {
	sess := e.sessions[st.SessionID]
	if sess == nil {
		return PublicationRequest{}, "冻结会话缺失，无法核对审阅者与规则摘要"
	}
	if !sess.Frozen {
		return PublicationRequest{}, "工作会话尚未冻结，不能凭未冻结规则自动合并"
	}
	if strings.TrimSpace(sess.RulesDigest) == "" {
		return PublicationRequest{}, "会话缺少冻结规则摘要，无法绑定审阅规则快照"
	}
	if gate == nil || !gate.Complete || !gate.Pass || gate.Artifact == "" {
		return PublicationRequest{}, "缺少经真实 ReviewGate 收齐且 Approved 的裁定（GateSummary 不完整）"
	}
	repo := firstNonEmpty(st.Repo, e.repo)
	missionRef := normalizeAutoMissionRef(firstNonEmpty(st.MissionRef, e.missionRef))
	if repo == "" || missionRef == "" {
		return PublicationRequest{}, "缺少 repo 或 missionRef，无法核对候选与范围"
	}
	approved := strings.TrimSpace(pkg.ApprovedSHA)
	if !isHexGitOID(approved) {
		return PublicationRequest{}, "未记录可核验的精确候选提交 SHA（ApprovedSHA 为空或非 40 位 OID），无法证明审阅绑定当前候选"
	}
	if len(pkg.ReviewShards) == 0 {
		return PublicationRequest{}, "未配置审阅分片槽位，无法以真实收齐闸门自动合并"
	}
	if len(fragments) != len(pkg.ReviewShards) {
		return PublicationRequest{}, fmt.Sprintf("收齐分片数 %d 与必需槽位 %d 不一致", len(fragments), len(pkg.ReviewShards))
	}
	wt, writer := packageCandidateWriter(st, pkg)
	if wt == "" {
		return PublicationRequest{}, "缺少候选写者 worktree，无法绑定候选提交"
	}
	head, err := gitRevParse(ctx, wt, "HEAD")
	if err != nil {
		return PublicationRequest{}, "无法核验候选写者 worktree HEAD: " + err.Error()
	}
	if head != approved {
		return PublicationRequest{}, fmt.Sprintf("候选提交不一致：写者 worktree HEAD=%s 与审核批准 SHA=%s 不符", head, approved)
	}
	if string(gate.Artifact) != head {
		return PublicationRequest{}, fmt.Sprintf("GateSummary.Artifact=%s 未绑定当前候选 HEAD=%s", gate.Artifact, head)
	}
	if reviewer != "" && reviewer == writer {
		return PublicationRequest{}, "审阅者与写者为同一成员，自动合并要求独立只读审阅"
	}
	dirty, derr := worktree.WorktreeDirty(ctx, wt)
	if derr != nil {
		return PublicationRequest{}, "无法检查候选写者 worktree 是否干净: " + derr.Error()
	}
	if dirty {
		return PublicationRequest{}, "候选写者 worktree 存在未提交改动，不能把未提交内容当作已审候选自动合并"
	}
	if len(pkg.Owns) == 0 {
		return PublicationRequest{}, "工作包未声明 owns 写域，无法完成范围/所有权审计"
	}
	auditBase, err := autoAuditBase(ctx, repo, missionRef, head)
	if err != nil {
		return PublicationRequest{}, "计算候选审计基点失败: " + err.Error()
	}
	for _, f := range fragments {
		if f.Source != "review" {
			return PublicationRequest{}, "分片证据非真实审阅来源"
		}
		if f.RunID != st.ID {
			return PublicationRequest{}, "分片 RunID 不属于当前 run"
		}
		if string(f.Artifact) != head {
			return PublicationRequest{}, "分片 Artifact 未绑定当前候选提交"
		}
		if f.RuleDigest != sess.RulesDigest {
			return PublicationRequest{}, "分片规则摘要与冻结规则不一致"
		}
		if string(f.Base) != auditBase {
			return PublicationRequest{}, fmt.Sprintf("分片基线 %s 与当前候选审计基点 %s 不一致（mission 或候选已漂移）", f.Base, auditBase)
		}
		if f.Member == "" || f.Member == writer {
			return PublicationRequest{}, "分片审阅者缺失或为写者本人，自动合并要求独立只读审阅"
		}
		if _, role, ferr := frozenMember(sess, f.Member); ferr != nil {
			return PublicationRequest{}, "分片审阅者不在冻结会话成员/角色中: " + ferr.Error()
		} else if role.Sandbox != agent.SandboxPolicy("read-only") {
			return PublicationRequest{}, fmt.Sprintf("审阅者 %s 的冻结沙箱为 %q 而非 read-only，自动合并要求只读审阅", f.Member, role.Sandbox)
		}
	}
	branch := ""
	if b, berr := worktree.MemberBranch(st.ID, string(writer)); berr == nil {
		branch = b
	}
	_, closedIntents, closedKeys := e.packageClosableWriterSteps(st, pkg)
	peerClosedIntents, peerClosedKeys := e.coMergeClosedAutoScopeIntents(st, pkg, closedIntents)
	inFlightReviewIntents, inFlightReviewKeys := e.coMergeInFlightReviewOutboxScopes(st, pkg, closedIntents)
	req := PublicationRequest{
		RunID: st.ID, PackageID: pkg.ID,
		CandidateSHA: head, ApprovedSHA: approved,
		BaseOID: auditBase, Owns: append([]string(nil), pkg.Owns...),
		RuleDigest: sess.RulesDigest,
		ActionID:   fmt.Sprintf("auto-%s-%s", pkg.ID, shortSHA(head)),
		Branch:     branch, MemberWorktree: wt,
		MissionDir: st.MissionDir, MissionRef: missionRef,
		Gate:                       *gate,
		ReviewArtifact:             head,
		IntentConfirmed:            true,
		ClosedWriteIntents:         closedIntents,
		ClosedWriteKeys:            closedKeys,
		PeerAutoClosedWriteIntents: peerClosedIntents,
		PeerAutoClosedWriteKeys:    peerClosedKeys,
		PeerInFlightReviewIntents:  inFlightReviewIntents,
		PeerInFlightReviewKeys:     inFlightReviewKeys,
	}
	closedForUnresolved := append(append([]string(nil), closedIntents...), peerClosedIntents...)
	closedForUnresolved = append(closedForUnresolved, inFlightReviewIntents...)
	req.UnresolvedScopes, req.StopFacts = e.collectUnresolvedAutoScopes(st, sess, closedForUnresolved)
	return req, ""
}

// packageCandidateWriter 返回该包最后执行写者步骤的 worktree 与成员（回退包登记值/run cwd）。
func packageCandidateWriter(st *RunState, pkg *PackageState) (string, agent.MemberID) {
	wt := pkg.Worktree
	member := pkg.Assignee
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil || s.WorkPackageID != pkg.ID || s.ReadOnly {
			continue
		}
		if s.Worktree != "" {
			wt = s.Worktree
		}
		if s.MemberID != "" {
			member = s.MemberID
		}
	}
	if wt == "" {
		wt = st.Cwd
	}
	return wt, member
}

// packageClosableWriterSteps 返回本包已完成、未取消、写入已证实的写者步骤、对应预留 IntentID 与允许写键。
// 仅当预留无 Unknown/Cancelling/Abandoned 且全部写键落在包 owns 或该成员 outbox 白名单内时才可视为闭合；
// 这些预留只在合并成功并落盘后才真正释放。
func (e *Engine) packageClosableWriterSteps(st *RunState, pkg *PackageState) ([]*Step, []string, []string) {
	if e.scopes == nil {
		return nil, nil, nil
	}
	var steps []*Step
	var intents []string
	var allowed []string
	seenAllowed := map[string]bool{}
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil || s.WorkPackageID != pkg.ID || s.Status != StepDone || s.CancelRequested || s.ReadOnly {
			continue
		}
		if s.WriteState != WriteWritten && s.WriteState != WriteNone {
			continue
		}
		ts, ok, err := e.scopes.Tombstone(scopeIntentID(s))
		if err != nil || !ok {
			continue
		}
		if ts.Phase == ScopePhaseCancelling || ts.Phase == ScopePhaseAbandoned ||
			ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
			continue
		}
		outboxKeys := outboxDomainKeys(st, s)
		stepAllowed := make([]string, 0, len(ts.WriteKeys))
		bad := false
		for _, k := range ts.WriteKeys {
			ref := DomainScopeRef(k)
			if stepKeyInsideOwns(pkg.Owns, k) || outboxKeyMatches(outboxKeys, k) {
				stepAllowed = append(stepAllowed, ref)
				continue
			}
			bad = true
			break
		}
		if bad {
			continue
		}
		steps = append(steps, s)
		intents = append(intents, scopeIntentID(s))
		for _, ref := range stepAllowed {
			if !seenAllowed[ref] {
				seenAllowed[ref] = true
				allowed = append(allowed, ref)
			}
		}
	}
	sort.Strings(allowed)
	return steps, intents, allowed
}

// outboxKeyMatches 判断已存储写键 k 是否属于该步骤的成员 outbox 白名单：引用完全相等，或资源相同、仅仓库身份
// 为同一物理目录的别名。后一情形出现在旧 legacy 预约按别名采用、而当前 run 以别名生成 outbox 键时；
// 命中后调用方仍记录 stored 原引用，不改写持久化字符串。
func outboxKeyMatches(outbox []agent.DomainKey, k agent.DomainKey) bool {
	for _, ob := range outbox {
		if scopeRefMatchesStoredKey(DomainScopeRef(ob), ob, k) {
			return true
		}
	}
	return false
}

func stepKeyInsideOwns(owns []string, k agent.DomainKey) bool {
	if k.Kind != "path" {
		return false
	}
	res := NormalizeScopePath(k.Resource)
	for _, o := range owns {
		if pathScopeCovers(NormalizeScopePath(o), res) {
			return true
		}
	}
	return false
}

// coMergeClosedAutoScopeIntents 为当前 AutoReview 包的 forbidden/未决扫描计算“同 run 其它 AutoReview 包”
// 可作为 clean 完成写者忽略的 peer 预留。仅当当前 pkg.AutoReview=true，且 other 是 st.PackageOrder 中同 run
// 另一个 AutoReview 包，经同一个 packageClosableWriterSteps 严格判据得到 clean intents/allowed keys，并且
// other 的全部 allowed 写键均能证明为 canonical path 键且与当前包 owns + 当前闭包 allowed 写键无路径重叠时才纳入；
// 任一重叠/不可解析/非 path/identity 不符 → 整个 other 包不纳入（其未释放预留继续按未决阻断）。
// 返回的 peer intents/keys 只供 collectUnresolvedAutoScopes 与 PublicationRequest.PeerAutoClosed* 的 forbidden
// 扫描忽略；不并入当前包 ClosedWriteIntents/ClosedWriteKeys，不改变 packageClosableWriterSteps/PackageState
// 释放语义，不释放或转移任何 tombstone。
func (e *Engine) coMergeClosedAutoScopeIntents(st *RunState, pkg *PackageState, closedIntents []string) (peerIntents, peerKeys []string) {
	if st == nil || pkg == nil || !pkg.AutoReview || e.scopes == nil {
		return nil, nil
	}
	_, _, currentAllowed := e.packageClosableWriterSteps(st, pkg)
	currentClosed := make(map[string]bool, len(closedIntents))
	for _, id := range closedIntents {
		currentClosed[id] = true
	}
	seenIntent := make(map[string]bool)
	seenKey := make(map[string]bool)
	for _, otherID := range st.PackageOrder {
		other := st.Packages[otherID]
		if other == nil || other.ID == pkg.ID || !other.AutoReview {
			continue
		}
		_, otherIntents, otherAllowed := e.packageClosableWriterSteps(st, other)
		if len(otherIntents) == 0 {
			continue
		}
		if !coMergePeerAllowedScopesDisjoint(st, pkg, currentAllowed, otherAllowed) {
			continue
		}
		for _, id := range otherIntents {
			if id == "" || currentClosed[id] || seenIntent[id] {
				continue
			}
			seenIntent[id] = true
			peerIntents = append(peerIntents, id)
		}
		for _, ref := range otherAllowed {
			if seenKey[ref] {
				continue
			}
			seenKey[ref] = true
			peerKeys = append(peerKeys, ref)
		}
	}
	sort.Strings(peerIntents)
	sort.Strings(peerKeys)
	return peerIntents, peerKeys
}

// coMergeInFlightReviewOutboxScopes 为当前 AutoReview 包的自动合并计算“可忽略的同 run 其它包在飞只读审阅
// outbox 写预留”。只读审阅步骤在写 review.json 期间持有 outbox 键的 Reserved/Running tombstone；它绝不
// 能写候选代码（ActionPlan 空写、ReadOnly、白名单仅 outbox），但若另一包先收齐分片触发自动合并时它仍
// 在飞，保守的“存在其它未闭合写域”屏障会把可合并的包误标 needs-human。仅当以下全部成立才纳入忽略：
//   - 同 run、非当前包、步骤 Kind=Review/ReadOnly/Status=Running/未取消，且其 ScopeIntentID 即该 tombstone；
//   - tombstone 处于 Reserved/Running，非 Cancelling/Abandoned/Settled，无 Unknown 写/副作用屏障；
//   - 步骤 ActionPlan 无任何代码写键（Complete=true 且 Keys 为空），所有 tombstone 写键都在该步骤 outbox
//     白名单键内，且未释放写键非空；
//   - 这些 outbox 键与当前包 owns/当前闭包允许键全部可解析为 path 且路径不重叠（保守忽略 identity）。
//
// 任一不可判定/不满足即不纳入；这些预留继续按未决阻断，不被释放或转移。
func (e *Engine) coMergeInFlightReviewOutboxScopes(st *RunState, pkg *PackageState, closedIntents []string) (reviewIntents, reviewKeys []string) {
	if st == nil || pkg == nil || !pkg.AutoReview || e.scopes == nil {
		return nil, nil
	}
	_, _, currentAllowed := e.packageClosableWriterSteps(st, pkg)
	current := make([]agent.DomainKey, 0, len(pkg.Owns)+len(currentAllowed))
	for _, own := range pkg.Owns {
		norm := NormalizeScopePath(own)
		if norm == "" {
			return nil, nil
		}
		current = append(current, agent.DomainKey{Kind: "path", Identity: canonicalRepoIdentity(st), Resource: norm})
	}
	for _, ref := range currentAllowed {
		k, ok := parseDomainScopeRef(ref)
		if !ok || k.Kind != "path" {
			return nil, nil
		}
		current = append(current, k)
	}
	if len(current) == 0 {
		return nil, nil
	}
	closed := make(map[string]bool, len(closedIntents))
	for _, id := range closedIntents {
		closed[id] = true
	}
	runningReviews := make(map[string]*Step)
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil || s.Kind != StepKindReview || !s.ReadOnly || s.Status != StepRunning || s.CancelRequested {
			continue
		}
		if s.WorkPackageID == "" || s.WorkPackageID == pkg.ID {
			continue
		}
		runningReviews[scopeIntentID(s)] = s
	}
	if len(runningReviews) == 0 {
		return nil, nil
	}
	tsList, err := e.scopes.Store().LoadTombstones()
	if err != nil {
		return nil, nil
	}
	seenIntent := map[string]bool{}
	seenKey := map[string]bool{}
	for _, ts := range tsList {
		s := runningReviews[ts.IntentID]
		if s == nil || closed[ts.IntentID] || (ts.RunID != "" && ts.RunID != st.ID) {
			continue
		}
		if ts.Phase != ScopePhaseReserved && ts.Phase != ScopePhaseRunning {
			continue
		}
		if ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
			continue
		}
		if ts.Member != "" && ts.Member != string(s.MemberID) {
			continue
		}
		if !s.ActionPlan.WriteKeys.Complete || len(s.ActionPlan.WriteKeys.Keys) != 0 {
			continue
		}
		outbox := outboxDomainKeys(st, s)
		unreleased := unreleasedWriteKeys(ts)
		if len(outbox) == 0 || len(unreleased) == 0 {
			continue
		}
		ok := true
		for _, k := range ts.WriteKeys {
			if !outboxKeyMatches(outbox, k) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		for _, k := range unreleased {
			if !outboxKeyMatches(outbox, k) || peerPathKeyConflictsCurrent(current, k) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		for _, k := range outbox {
			if peerPathKeyConflictsCurrent(current, k) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if !seenIntent[ts.IntentID] {
			seenIntent[ts.IntentID] = true
			reviewIntents = append(reviewIntents, ts.IntentID)
		}
		for _, k := range unreleased {
			ref := DomainScopeRef(k)
			if ref == "" || seenKey[ref] {
				continue
			}
			seenKey[ref] = true
			reviewKeys = append(reviewKeys, ref)
		}
	}
	sort.Strings(reviewIntents)
	sort.Strings(reviewKeys)
	return reviewIntents, reviewKeys
}

// coMergePeerAllowedScopesDisjoint 严格证明 other AutoReview 包的 allowed 写键与当前包 owns/当前闭包 allowed
// 写键无重叠：所有 peer 键必须是 canonical identity 的 path 键；当前键必须可解析为 path 键；任一不可判定返回 false。
func coMergePeerAllowedScopesDisjoint(st *RunState, pkg *PackageState, currentAllowed, peerAllowed []string) bool {
	if st == nil || pkg == nil {
		return false
	}
	identity := canonicalRepoIdentity(st)
	current := make([]agent.DomainKey, 0, len(pkg.Owns)+len(currentAllowed))
	for _, own := range pkg.Owns {
		norm := NormalizeScopePath(own)
		if norm == "" {
			return false
		}
		current = append(current, agent.DomainKey{Kind: "path", Identity: identity, Resource: norm})
	}
	for _, ref := range currentAllowed {
		k, ok := parseDomainScopeRef(ref)
		if !ok || k.Kind != "path" {
			return false
		}
		current = append(current, k)
	}
	if len(current) == 0 {
		return false
	}
	for _, ref := range peerAllowed {
		k, ok := parseDomainScopeRef(ref)
		if !ok || k.Kind != "path" || k.Identity == "" || !sameDomainLocation(k.Identity, identity) || NormalizeScopePath(k.Resource) == "" {
			return false
		}
		if peerPathKeyConflictsCurrent(current, k) {
			return false
		}
	}
	return true
}

// collectUnresolvedAutoScopes 汇总当前仍未满足实证停止证明的写域/停止事实，供 PublicationManager 门禁复核。
// closedIntents 是本包已完成写者预留（仍待合并成功后释放），仅非 Unknown/Cancelling/Abandoned 时不计入未决；
// 调用点可在 closedIntents 中额外传入 coMergeClosedAutoScopeIntents 已严格证明的同 run 其它 AutoReview 包
// clean 完成写者预留（仅用于本扫描忽略；不会进入 PublicationRequest.ClosedWriteIntents/Keys，也不释放它们）；
// 同时核对 ScopeManager 墓碑与正式 store OpenTombstones(runID) 双源，与 canAdmit 语义保持一致。
func (e *Engine) collectUnresolvedAutoScopes(st *RunState, sess *SessionState, closedIntents []string) ([]string, []agent.StopFacts) {
	seen := map[string]bool{}
	var unresolved []string
	add := func(s string) {
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		unresolved = append(unresolved, s)
	}
	closed := make(map[string]bool, len(closedIntents))
	for _, id := range closedIntents {
		closed[id] = true
	}
	var facts []agent.StopFacts
	if sess != nil {
		ids := make([]string, 0, len(sess.Bindings))
		for id := range sess.Bindings {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if mb := sess.Bindings[id]; mb.Locked {
				add("member-lock:" + id)
			}
		}
	}
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil || s.StartedAt.IsZero() {
			continue
		}
		if !s.CancelRequested && s.Status != StepCancelled && s.Status != StepCancelling &&
			s.Status != StepAbandoned && s.Status != StepInterrupted {
			continue
		}
		if s.StopFacts != nil {
			facts = append(facts, *s.StopFacts)
		}
		if s.StopFacts == nil || !EvaluateStopProof(*s.StopFacts).Stopped {
			add("stop-unproven:" + s.ID)
		}
	}
	if e.scopes != nil {
		tsList, err := e.scopes.Store().LoadTombstones()
		if err != nil {
			add("scope-store-unreadable:" + err.Error())
		} else {
			for _, ts := range tsList {
				if ts.Phase == ScopePhaseSettled {
					continue
				}
				// 显式共享 ScopeDir 下，其它数据根不同物理仓库的 active Reserved 预留与本 run 的写域不相交，
				// 不应阻断本根合并（与 canAdmit 的 crossRootOtherRepo 同一保守边界）。同仓库/别名、legacy
				// 未命名空间、Cancelling/Abandoned/Unknown 或仓库路径不可证不同时仍照常全局阻断。
				if e.crossRootForeignReservedScope(st, ts) {
					continue
				}
				if closed[ts.IntentID] && ts.Phase != ScopePhaseCancelling && ts.Phase != ScopePhaseAbandoned &&
					!ts.UnknownWrite && len(ts.UnknownKinds) == 0 && len(ts.UnknownScopes) == 0 {
					continue
				}
				if ts.Phase == ScopePhaseAbandoned || ts.Phase == ScopePhaseCancelling ||
					ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 ||
					len(unreleasedWriteKeys(ts)) > 0 {
					add(ts.IntentID)
				}
			}
		}
	}
	// 正式 store run 级 tombstone 第二来源：取消未证实且未解析的墓碑持续阻断自动合并。
	if e.st != nil {
		runTS, err := e.st.OpenTombstones(st.ID)
		if err != nil {
			add("run-tombstone-unreadable:" + err.Error())
		} else {
			for _, ts := range runTS {
				if ts.Released {
					continue
				}
				isCancelTS := strings.Contains(ts.Reason, "取消") || strings.Contains(ts.Reason, "未证实")
				if !isCancelTS {
					continue
				}
				if e.storeTombstoneResolved(ts.ID) {
					continue
				}
				add("run-tombstone:" + ts.ID)
			}
		}
	}
	sort.Strings(unresolved)
	return unresolved, facts
}

// crossRootForeignReservedScope 判断墓碑是否为其它数据根、可证明不同物理仓库的 active Reserved 预留，
// 从而不参与本 run 的未决写域汇总。仅在显式共享 ScopeDir（scopeIntentNamespace 非空）时启用；要求
// salted 命名空间非空且不同于本根，Phase 恰为 Reserved 且无 Unknown 屏障，并由 reposProvablyDifferent
// 证明两端仓库均存在可读且非同一物理目录（别名/大小写变体/缺失或不可读路径均返回 false，保守阻断）。
func (e *Engine) crossRootForeignReservedScope(st *RunState, ts ScopeTombstone) bool {
	return isCrossRootForeignReservedScope(e.scopeIntentNamespace, canonicalRepoIdentity(st), ts)
}

// isCrossRootForeignReservedScope 是 Engine 未决写域汇总与 PublicationManager 发布闭合检查共用的
// 跨数据根保守判据：scopeNamespace 非空（显式共享 ScopeDir）、ts 为其它 salted 数据根的 active
// Reserved、无 Unknown，且 reposProvablyDifferent 证明仓库不同。缺一即 false（保持全局阻断）。
func isCrossRootForeignReservedScope(scopeNamespace, repo string, ts ScopeTombstone) bool {
	if scopeNamespace == "" || ts.Phase != ScopePhaseReserved {
		return false
	}
	if ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
		return false
	}
	tsNS := scopeIntentIDNamespace(ts.IntentID)
	if tsNS == "" || tsNS == scopeNamespace || ts.RepoIdentity == "" {
		return false
	}
	return reposProvablyDifferent(ts.RepoIdentity, repo)
}

// publicationManagerForRun 按 run 的冻结配置构造并缓存 PublicationManager，保留同进程动作幂等记录。
// 复用调用方真实创建的 mission 分支/worktree；这里只构造指向既有 missionRef 的只读管理器快照，
// 不重建分支、不覆盖 worktree。
func (e *Engine) publicationManagerForRun(st *RunState, sess *SessionState, fm FrozenMerge, repo, missionRef string) (*PublicationManager, error) {
	if e.publications == nil {
		e.publications = make(map[string]*PublicationManager)
	}
	if pm := e.publications[st.ID]; pm != nil {
		// 测试钩子可能晚于 PublicationManager 的首次创建（创建/登记阶段无 merge）；每次取用同步，生产 nil 无行为。
		pm.mergeOptsTestHook = e.mergeOptsTestHook
		return pm, nil
	}
	missionBr, err := worktree.MissionBranch(st.ID)
	if err != nil {
		return nil, err
	}
	wm := &worktree.Manager{
		Repo: repo, RunID: st.ID, MissionRef: missionRef, MissionBr: missionBr,
		BaseOID: st.BaseOID, WorktreesDir: filepath.Join(repo, ".coagents", "worktrees", st.ID),
	}
	cfg := PublicationConfig{
		Repo: repo, RunID: st.ID, Manager: wm, Merge: fm,
		Store: e.st, Scope: e.scopes,
		ScopeNamespace: e.scopeIntentNamespace,
		AuditDir:       filepath.Join(repo, ".coagents", "audit", st.ID),
	}
	if sess != nil {
		cfg.FrozenRules = &sess.FrozenRules
	}
	pm, err := NewPublicationManager(cfg)
	if err != nil {
		return nil, err
	}
	pm.mergeOptsTestHook = e.mergeOptsTestHook
	e.publications[st.ID] = pm
	return pm, nil
}

// markAutoMergeNeedsHuman 把自动合并失败如实归约为包/run needs-human，保留原因并写审计事件与状态。
func (e *Engine) markAutoMergeNeedsHuman(st *RunState, pkg *PackageState, reason string) error {
	pkg.Status = PkgNeedsHuman
	pkg.Reason = reason
	pkg.AutoBlockedReason = reason
	st.NeedsHuman = true
	st.Reason = reason
	var evErr error
	if _, err := e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "merge", MemberID: string(pkg.Assignee), Body: reason,
		Data: mustJSON(map[string]any{
			"packageId": pkg.ID, "candidateSha": pkg.ApprovedSHA, "status": "needs-human",
		}),
	}); err != nil {
		evErr = fmt.Errorf("追加自动合并阻断审计事件失败: %w", err)
	}
	if perr := e.persistRun(st.ID); perr != nil {
		return errors.Join(perr, evErr)
	}
	// 事件路径：feed 写失败只记 feed.failed 审计，不把已归约的 needs-human 改坏；命令路径由调用方看到返回错误。
	feedErr := e.feedAutoMergeNeedsHuman(st, pkg, reason)
	return mergeFeedError(evErr, feedErr)
}

// appendPublishedMergeEventOnce 追加唯一的“发布成功”审计事件；重放/对账时按 mode+packageId+mergeCommit+status
// 去重，避免崩溃恢复补记产生重复发布事件，也避免 auto/manual 两种发布事实互相吞并。
func (e *Engine) appendPublishedMergeEventOnce(st *RunState, pkg *PackageState, actionID, candidate, mergeSHA, mode, actor, reason string) error {
	js, err := e.st.ReadEvents(st.ID)
	if err != nil {
		return fmt.Errorf("读取 run 审计事件失败: %w", err)
	}
	for _, rec := range js.Records {
		if rec.Kind != "merge" {
			continue
		}
		var data map[string]any
		if json.Unmarshal(rec.Data, &data) != nil {
			continue
		}
		if data["status"] == "published" && data["packageId"] == pkg.ID && data["mergeCommit"] == mergeSHA && data["mode"] == mode {
			return nil
		}
	}
	body := "auto merge package published to mission"
	if mode == MergeModeManual {
		body = "manual merge package published to mission"
	}
	data := map[string]any{
		"actionId": actionID, "packageId": pkg.ID, "candidateSha": candidate,
		"mergeCommit": mergeSHA, "status": "published", "mode": mode,
	}
	if actor != "" {
		data["actor"] = actor
	}
	if reason != "" {
		data["reason"] = reason
	}
	if _, err := e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "merge", MemberID: string(pkg.Assignee), Body: body,
		Data: mustJSON(data),
	}); err != nil {
		return fmt.Errorf("追加合并发布审计事件失败: %w", err)
	}
	return nil
}

// completeAutoMerge 在真实 merge 已核实后落盘发布状态，再释放本包已完成写者预留。
// 仅当 run 级 needs-human 的原因正是本包上一次自动合并阻断时才清理，避免误清其它失败原因。
func (e *Engine) completeAutoMerge(st *RunState, pkg *PackageState, req PublicationRequest, mergeSHA string, closedSteps []*Step) error {
	oldAutoReason := pkg.AutoBlockedReason
	pkg.ReviewPassed = true
	pkg.ApprovedSHA = req.CandidateSHA
	pkg.MergeCommit = mergeSHA
	pkg.Status = PkgPublished
	pkg.AutoBlockedReason = ""
	pkg.Reason = "审查通过（NormalizedVerdict=pass）；已自动合入 mission: " + mergeSHA
	if oldAutoReason != "" && st.NeedsHuman && st.Reason == oldAutoReason {
		st.NeedsHuman = false
		st.Reason = ""
	}
	evErr := e.appendPublishedMergeEventOnce(st, pkg, req.ActionID, req.CandidateSHA, mergeSHA, MergeModeAuto, "", "")
	perr := e.persistRun(st.ID)
	if perr != nil {
		return errors.Join(perr, evErr)
	}
	for _, s := range closedSteps {
		e.tryReleaseScope(st, s)
	}
	feedErr := e.feedMergePublished(st, pkg, mergeSHA, req.CandidateSHA, false)
	return mergeFeedError(evErr, feedErr)
}

// completeManualMerge 在真实人工确认 merge 已核实后落盘发布状态，再释放本包已完成写者预留。
// gate-pass 保持 ReviewPassed=true 与 ApprovedSHA 原值；ManualOnly 候选严格保持 ReviewPassed=false 且不写
// ApprovedSHA（人工证据不是自动审查通过）。事件按 mode=manual 幂等去重，feedMergePublished(manual=true)
// 只有 verifiedManualMergeSHA 真实核验通过才写「已合入」。事件/feed 失败在业务已落盘时只作为 warnings 返回；
// persistRun 失败才返回 error（Git 已产生真实合并，绝不回滚，由重放对账补状态）。
func (e *Engine) completeManualMerge(st *RunState, pkg *PackageState, req PublicationRequest, mergeSHA string, closedSteps []*Step, actionID string) (warnings []string, err error) {
	if mergeSHA == "" || !isHexGitOID(mergeSHA) {
		return nil, fmt.Errorf("completeManualMerge 需要真实 merge commit OID，实际 %q", mergeSHA)
	}
	oldAutoReason := pkg.AutoBlockedReason
	reviewPassed := pkg.ReviewPassed
	pkg.MergeCommit = mergeSHA
	pkg.Status = PkgPublished
	pkg.AutoBlockedReason = ""
	if pkg.PendingManualOnly || !reviewPassed {
		// 人工接管不是自动通过：ReviewPassed 严格保持 false，ApprovedSHA 不冒充自动批准。
		pkg.ReviewPassed = false
		pkg.ApprovedSHA = ""
		pkg.Reason = "人工复核接管（ManualOnly，不计入自动审查通过）；已由人工确认合入 mission: " + mergeSHA
	} else {
		pkg.Reason = "审查通过（NormalizedVerdict=pass）；已由人工确认合入 mission: " + mergeSHA
	}
	if oldAutoReason != "" && st.NeedsHuman && st.Reason == oldAutoReason {
		st.NeedsHuman = false
		st.Reason = ""
	}
	if evErr := e.appendPublishedMergeEventOnce(st, pkg, actionID, req.CandidateSHA, mergeSHA, MergeModeManual, req.Actor, req.Reason); evErr != nil {
		warnings = append(warnings, "合并已写入 Git，但发布审计事件未落盘: "+evErr.Error())
	}
	if perr := e.persistRun(st.ID); perr != nil {
		return warnings, perr
	}
	for _, s := range closedSteps {
		e.tryReleaseScope(st, s)
	}
	if feedErr := e.feedMergePublished(st, pkg, mergeSHA, req.CandidateSHA, true); feedErr != nil {
		warnings = append(warnings, feedOutcomeWarning(feedErr))
	}
	return warnings, nil
}

// autoAuditFileName 与 worktree.intentFilePath 使用同一安全字符映射，定位本动作的 publication 审计文件。
func autoAuditFileName(actionID string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, actionID)
	return "publication-" + safe + ".json"
}

// reconcileAutoMerge 在候选已是 mission 祖先时，用确定性 actionID 对应的 worktree 审计记录 + 真实 Git
// parents/tree 对账：只有能证明该 merge 正是本动作（同 actionID/SourceS/MissionRef/规则摘要且 parents/tree 合法）
// 才返回其 MergeSHA；外部合入或不明祖先一律返回 false 由调用方 needs-human。
func (e *Engine) reconcileAutoMerge(ctx context.Context, st *RunState, pkg *PackageState, req PublicationRequest, expectedMerge string) (string, bool) {
	repo := firstNonEmpty(st.Repo, e.repo)
	if repo == "" || req.MissionRef == "" || !isHexGitOID(req.CandidateSHA) {
		return "", false
	}
	auditDir := filepath.Join(repo, ".coagents", "audit", st.ID, "worktree-merge")
	recPath := filepath.Join(auditDir, autoAuditFileName(req.ActionID))
	b, err := os.ReadFile(recPath)
	if err != nil {
		return "", false
	}
	var rec worktree.PublicationRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return "", false
	}
	in := rec.Intent
	if in.IntentID != req.ActionID || in.ActionID != req.ActionID ||
		in.RunID != st.ID || in.PackageID != pkg.ID ||
		in.SourceS != req.CandidateSHA || in.MissionRef != req.MissionRef ||
		(in.RuleDigest != "" && req.RuleDigest != "" && in.RuleDigest != req.RuleDigest) ||
		!isHexGitOID(in.OriginH) {
		return "", false
	}
	res, rerr := worktree.ReconcilePublication(ctx, repo, auditDir, in)
	if rerr != nil || res.Status != "done" || res.MergeSHA == "" || res.SourceS != req.CandidateSHA {
		return "", false
	}
	if expectedMerge != "" && res.MergeSHA != expectedMerge {
		return "", false
	}
	if err := worktree.VerifyMergeCommit(ctx, repo, res.MergeSHA, in.OriginH, req.CandidateSHA); err != nil {
		return "", false
	}
	if !worktree.IsMergedInto(ctx, repo, res.MergeSHA, req.MissionRef) {
		return "", false
	}
	return res.MergeSHA, true
}

// cloneReviewShardSpecs 深拷贝分片配置（RequiredAC 切片独立），避免调用方事后修改影响 run 状态。
func cloneReviewShardSpecs(in []ReviewShardSpec) []ReviewShardSpec {
	if len(in) == 0 {
		return nil
	}
	out := make([]ReviewShardSpec, len(in))
	for i, s := range in {
		s.RequiredAC = append([]string(nil), s.RequiredAC...)
		out[i] = s
	}
	return out
}

func gateDecisionDiagnostics(dec GateDecision) string {
	if len(dec.Diagnostics) == 0 {
		return ""
	}
	ids := make([]string, 0, len(dec.Diagnostics))
	for id := range dec.Diagnostics {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, id+"="+dec.Diagnostics[id])
	}
	return "；分片诊断: " + strings.Join(parts, "; ")
}

// validateRunMissionBinding 校验 run 的 mission 绑定必须是本 run 派生的规范 mission 分支。
func (e *Engine) validateRunMissionBinding(st *RunState) (string, string, error) {
	repo := firstNonEmpty(st.Repo, e.repo)
	if repo == "" {
		return "", "", errors.New("缺少 Repo，无法核验 mission 分支")
	}
	expectedRef, err := canonicalRunMissionRef(st)
	if err != nil {
		return "", "", err
	}
	raw := strings.TrimSpace(firstNonEmpty(st.MissionRef, e.missionRef))
	if raw == "" {
		return "", "", fmt.Errorf("缺少 MissionRef（应为本 run 规范 mission 分支 %s）", expectedRef)
	}
	if normalizeAutoMissionRef(raw) != expectedRef {
		return "", "", fmt.Errorf("MissionRef=%q 非本 run 规范 mission 分支 %s，拒绝自动合并", raw, expectedRef)
	}
	return repo, expectedRef, nil
}

type reviewGateState struct {
	gate        *ReviewGate
	fingerprint string
	// candidate 是建立该内存闸门时真实核验过的写者候选提交；与当前 pkg.ReviewCandidateSHA 不一致即视为未知。
	candidate  string
	auditBase  string
	ruleDigest string
	specs      []ReviewShardSpec
}

func reviewGateKey(runID, pkgID string) string { return runID + "\x00" + pkgID }

func reviewGateFingerprint(candidate, auditBase, ruleDigest string, specs []ReviewShardSpec) string {
	return candidate + "\x00" + auditBase + "\x00" + ruleDigest + "\x00" + fmt.Sprintf("%#v", specs)
}

// invalidateReviewCandidateForNewHead 在自动打回真实产出并落盘新候选提交后调用：
// 旧候选的已收分片/审阅结论不能继续代表当前 HEAD，因此清掉 ReviewCandidateSHA、ReviewMembers、
// 旧 blocker 与 ReviewPassed，并丢弃该包的最后一个内存 ReviewGate（Known 随之为 false）。
// 不删除 ApprovedSHA/MergeCommit 等 durable 审计/对账字段，也不改包/轮次状态机。
func (e *Engine) invalidateReviewCandidateForNewHead(st *RunState, pkg *PackageState) {
	if pkg == nil {
		return
	}
	pkg.ReviewCandidateSHA = ""
	pkg.ReviewMembers = nil
	pkg.LastIssues = nil
	pkg.ReviewPassed = false
	// 旧候选的待验收摘要不再代表新 HEAD：清掉 Engine pending 绑定，旧 pending 文件/动作不可再授权合并。
	pkg.PendingDigest = ""
	pkg.PendingCandidateSHA = ""
	pkg.PendingManualOnly = false
	if e.reviewGates != nil {
		delete(e.reviewGates, reviewGateKey(st.ID, pkg.ID))
	}
}

// orderedReviewMembers 按闸门 fragments 的槽位顺序（Decision 按 ReviewShards 顺序产出）收集去重的
// 非空审阅成员；GateApproved 用它写入 PackageState.ReviewMembers 多值契约。空/重复成员不写入。
func orderedReviewMembers(fragments []ReviewFragment) []agent.MemberID {
	if len(fragments) == 0 {
		return nil
	}
	out := make([]agent.MemberID, 0, len(fragments))
	seen := make(map[agent.MemberID]bool, len(fragments))
	for _, f := range fragments {
		if f.Member == "" || seen[f.Member] {
			continue
		}
		seen[f.Member] = true
		out = append(out, f.Member)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// resolveReviewShardSpecs 把持久化的分片配置解析为绑定当前候选/审计基点/规则摘要的实际槽位规格。
// 该函数只读内存配置，不访问 Git；reviewGateForPackage 在真实核验候选后调用它构建闸门，
// cards.go 用同一套解析结果核对内存闸门是否仍与当前配置一致（避免两处默认值规则漂移）。
func resolveReviewShardSpecs(st *RunState, pkg *PackageState, candidate, auditBase, ruleDigest string) ([]ReviewShardSpec, error) {
	specs := make([]ReviewShardSpec, len(pkg.ReviewShards))
	for i, s := range pkg.ReviewShards {
		if strings.TrimSpace(s.ShardID) == "" {
			return nil, fmt.Errorf("审阅分片配置缺少 ShardID（第 %d 项）", i+1)
		}
		if s.RunID == "" {
			s.RunID = st.ID
		} else if s.RunID != st.ID {
			return nil, fmt.Errorf("分片 %s 的 RunID=%q 不属于当前 run %s", s.ShardID, s.RunID, st.ID)
		}
		if s.Artifact == "" {
			s.Artifact = OID(candidate)
		} else if string(s.Artifact) != candidate {
			return nil, fmt.Errorf("分片 %s 配置的 Artifact=%s 与当前候选 %s 不一致", s.ShardID, s.Artifact, candidate)
		}
		if s.Base == "" {
			s.Base = OID(auditBase)
		} else if string(s.Base) != auditBase {
			return nil, fmt.Errorf("分片 %s 配置的 Base=%s 与当前候选审计基点 %s 不一致", s.ShardID, s.Base, auditBase)
		}
		if s.RuleDigest == "" {
			s.RuleDigest = ruleDigest
		} else if s.RuleDigest != ruleDigest {
			return nil, fmt.Errorf("分片 %s 配置的 RuleDigest 与冻结规则摘要不一致", s.ShardID)
		}
		if strings.TrimSpace(string(s.Member)) == "" {
			s.Member = ""
			s.AllowReassign = true
		}
		if s.Sandbox == "" {
			s.Sandbox = agent.SandboxPolicy("read-only")
		}
		specs[i] = s
	}
	return specs, nil
}

// validateShardACCoverage 把分片配置的 RequiredAC 与工作包 ACs 真正对账，禁止用审阅者自报 AC 替代配置：
// 每个槽位 RequiredAC 必须非空且为 pkg.ACs 子集；所有槽位并集必须覆盖 pkg.ACs 全部。
func validateShardACCoverage(pkg *PackageState) error {
	if len(pkg.ACs) == 0 {
		return errors.New("工作包未声明 ACs，无法核对审阅分片 RequiredAC 覆盖，禁止自动通过")
	}
	pkgACs := make(map[string]bool, len(pkg.ACs))
	for _, ac := range pkg.ACs {
		if strings.TrimSpace(ac) == "" {
			return errors.New("工作包 ACs 含空值，无法核对审阅分片 RequiredAC 覆盖")
		}
		pkgACs[ac] = true
	}
	union := make(map[string]bool, len(pkgACs))
	for _, s := range pkg.ReviewShards {
		if len(s.RequiredAC) == 0 {
			return fmt.Errorf("审阅分片 %s 未声明 RequiredAC，禁止用审阅者自报 AC 替代槽位配置", s.ShardID)
		}
		for _, ac := range s.RequiredAC {
			if !pkgACs[ac] {
				return fmt.Errorf("审阅分片 %s 的 RequiredAC %q 不在工作包 ACs 内（拒绝自报超集/未知 AC）", s.ShardID, ac)
			}
			union[ac] = true
		}
	}
	var missing []string
	for _, ac := range pkg.ACs {
		if !union[ac] {
			missing = append(missing, ac)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("审阅分片 RequiredAC 并集未覆盖工作包全部 ACs，缺少: %s", strings.Join(missing, ", "))
	}
	return nil
}

// reviewGateForPackage 按当前候选 HEAD/审计基点/规则摘要/解析后的分片配置取得或重建该包真实 ReviewGate。
// 分片配置中缺省的 RunID/Artifact/Base/RuleDigest/Sandbox 由当前 run/候选/merge-base/冻结规则补齐；
// Member 缺省时不固化首次提交者，而是设为 AllowReassign 由任意冻结只读审阅成员填写（GateApproved 时按实际角色复核）。
// 缓存命中仅在候选、审计基点、规则摘要与解析后槽位配置全部一致时复用，并返回已绑定的 auditBase/specs。
// 已知限制：ReviewGate 的已收分片结果仅保存在内存；重启后必须重放全部分片重新收齐（配置随 PackageState.ReviewShards 持久化）。
func (e *Engine) reviewGateForPackage(st *RunState, pkg *PackageState, candidate string) (*reviewGateState, error) {
	if len(pkg.ReviewShards) == 0 {
		return nil, errors.New("未配置审阅分片槽位")
	}
	if err := validateShardACCoverage(pkg); err != nil {
		return nil, err
	}
	repo, missionRef, err := e.validateRunMissionBinding(st)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), autoMergeTimeout)
	defer cancel()
	auditBase, err := autoAuditBase(ctx, repo, missionRef, candidate)
	if err != nil {
		return nil, err
	}
	sess := e.sessions[st.SessionID]
	ruleDigest := ""
	if sess != nil {
		ruleDigest = sess.RulesDigest
	}
	specs, err := resolveReviewShardSpecs(st, pkg, candidate, auditBase, ruleDigest)
	if err != nil {
		return nil, err
	}
	fingerprint := reviewGateFingerprint(candidate, auditBase, ruleDigest, specs)
	if e.reviewGates == nil {
		e.reviewGates = make(map[string]*reviewGateState)
	}
	key := reviewGateKey(st.ID, pkg.ID)
	if cur := e.reviewGates[key]; cur != nil && cur.fingerprint == fingerprint {
		return cur, nil
	}
	state := &reviewGateState{
		gate: NewReviewGate(specs), fingerprint: fingerprint,
		candidate: candidate, auditBase: auditBase, ruleDigest: ruleDigest, specs: specs,
	}
	e.reviewGates[key] = state
	return state, nil
}

// cmdSubmitReviewGated 处理配置了 ReviewShards 的工作包审阅提交：必须经 ReviewGate.Submit 收齐分片，
// 仅 GateApproved 且候选=Artifact 时才允许进入 pass；blocker/fail 走入现有打回路径；缺片/无效/旧 Artifact 不合并。
func (e *Engine) cmdSubmitReviewGated(st *RunState, pkg *PackageState, revMember agent.MemberID, p ReviewSubmitPayload) (CommandResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), autoMergeTimeout)
	defer cancel()
	fail := func(reason string) (CommandResult, error) {
		pkg.Status = PkgNeedsHuman
		pkg.Reason = reason
		pkg.AutoBlockedReason = reason
		st.NeedsHuman = true
		st.Reason = reason
		// 每个 gated needs-human 分支都写真实原因的 system 消息；feed 失败仅作为告警（业务已生效）。
		feedErr := e.feedNeedsHuman(st, pkg, "review-gate", reason)
		res := CommandResult{Accepted: true, RunID: st.ID, SessionID: st.SessionID, StepID: pkg.ActiveStepID, Status: pkg.Status, Reason: pkg.Reason}
		return addFeedWarning(res, feedErr), nil
	}
	if strings.TrimSpace(p.ShardID) == "" {
		return fail("审阅分片提交缺少 ShardID，不能作为真实收齐闸门结论")
	}
	wt, writer := packageCandidateWriter(st, pkg)
	cand, err := gitRevParse(ctx, wt, "HEAD")
	if err != nil || !isHexGitOID(cand) {
		return fail("无法核验候选写者 worktree HEAD，拒绝受理审阅分片: " + errString(err))
	}
	if !isHexGitOID(strings.TrimSpace(p.CommitSHA)) || p.CommitSHA != cand {
		return fail(fmt.Sprintf("候选提交不一致：审核提交 CommitSHA=%q 与写者候选 HEAD=%s 不符", p.CommitSHA, cand))
	}
	// 已从写者 worktree 真实核验候选；无论随后闸门 pass/fail/缺片都钉住它，供只读卡片与人工复核
	// 按精确候选绑定（随该命令既有 persistRun 落盘；重启仍有效）。
	candidateChanged := pkg.ReviewCandidateSHA != "" && pkg.ReviewCandidateSHA != cand
	pkg.ReviewCandidateSHA = cand
	if pkg.ApprovedSHA != "" && pkg.ApprovedSHA != cand {
		// 旧 ApprovedSHA 仅用于对账已合入事实：若旧候选已是 mission 祖先，拒绝用新候选覆盖，交人按旧动作审计对账；
		// 否则说明上次自动合并未产生真实 merge（越界/脏 worktree/冲突/未决写域等），候选变化时必须解除旧绑定，
		// 新候选仍须重新走完整收齐闸门与发布校验。
		oldApproved := pkg.ApprovedSHA
		repo := firstNonEmpty(st.Repo, e.repo)
		missionRef := normalizeAutoMissionRef(firstNonEmpty(st.MissionRef, e.missionRef))
		if repo != "" && missionRef != "" && worktree.IsMergedInto(ctx, repo, oldApproved, missionRef) {
			return fail(fmt.Sprintf("旧批准候选 %s 已合入 mission 但包状态未发布，拒绝以新候选 %s 覆盖，需人工按旧动作审计对账", shortSHA(oldApproved), shortSHA(cand)))
		}
		pkg.ApprovedSHA = ""
		pkg.ReviewPassed = false
		pkg.ReviewMember = ""
		pkg.ReviewMembers = nil
	}
	if pkg.PendingCandidateSHA != "" && pkg.PendingCandidateSHA != cand {
		// 已切换到新候选（且旧批准候选未已合入 mission）：旧 pending 摘要不得再挂在新候选/旧卡上，旧 digest 自然失效；
		// 待验收文件仍留在审计目录，但 Engine pending 字段清空后 package.merge 不会接受它。
		// 若旧批准候选已合入 mission，上方已先 fail 保留 pending 供 package.merge 对账，这里不会清掉证据。
		pkg.PendingDigest = ""
		pkg.PendingCandidateSHA = ""
		pkg.PendingManualOnly = false
	}
	if candidateChanged {
		// 候选已切换：旧候选的 blocker/未通过结论不得再被 review/approval 卡当作当前证据；
		// 保留 ReviewMember（既有默认审阅者回退）与 ApprovedSHA 的审计/对账语义。
		pkg.LastIssues = nil
		pkg.ReviewPassed = false
	}
	binding, gerr := e.reviewGateForPackage(st, pkg, cand)
	if gerr != nil {
		return fail("审阅分片闸门初始化失败：" + gerr.Error())
	}
	meta := p.ShardMeta
	var spec *ReviewShardSpec
	for i := range binding.specs {
		if binding.specs[i].ShardID == p.ShardID {
			spec = &binding.specs[i]
			break
		}
	}
	if meta.RunID == "" {
		if spec != nil {
			meta.RunID = spec.RunID
		} else {
			meta.RunID = st.ID
		}
	}
	if meta.Member == "" {
		meta.Member = revMember
	}
	if meta.Artifact == "" {
		if spec != nil {
			meta.Artifact = spec.Artifact
		} else {
			meta.Artifact = OID(cand)
		}
	}
	if meta.Base == "" {
		if spec != nil {
			meta.Base = spec.Base
		} else {
			meta.Base = OID(binding.auditBase)
		}
	}
	if meta.RuleDigest == "" {
		if spec != nil {
			meta.RuleDigest = spec.RuleDigest
		} else {
			meta.RuleDigest = binding.ruleDigest
		}
	}
	outcome, subErr := binding.gate.Submit(p.ShardID, p.ReviewRaw, meta)
	if outcome == nil {
		return fail("审阅分片提交被拒绝: " + errString(subErr))
	}
	dec := binding.gate.Decision()
	switch dec.Status {
	case GateApproved:
		if !dec.Approved || !dec.CanPublish {
			return fail("审阅分片闸门未给出 Approved/CanPublish 裁定: " + dec.Reason)
		}
		curHead, herr := gitRevParse(ctx, wt, "HEAD")
		if herr != nil {
			// 读取失败（如上下文取消/并发 git 噪声）不是漂移证据：原先把 herr 归并成“HEAD 已漂移”会误导现场排查。
			return fail(fmt.Sprintf("审阅收齐期间读取写者候选 HEAD 失败，拒绝自动通过（期望 %s）: %v", cand, herr))
		}
		if curHead != cand {
			return fail(fmt.Sprintf("审阅收齐期间写者候选 HEAD 已漂移，拒绝自动通过（期望 %s，实际 %s）", cand, curHead))
		}
		fragments := append([]ReviewFragment(nil), dec.Fragments...)
		if len(fragments) != len(pkg.ReviewShards) || len(fragments) == 0 {
			return fail(fmt.Sprintf("审阅分片闸门宣称 Approved 但收齐分片数 %d != 必需槽位数 %d", len(fragments), len(pkg.ReviewShards)))
		}
		for _, f := range fragments {
			if f.Source != "review" || string(f.Artifact) != cand || f.RunID != st.ID {
				return fail("审阅分片证据未绑定当前候选/run/真实审阅来源")
			}
			if f.Member == "" || f.Member == writer {
				return fail("审阅分片成员缺失或为写者本人，自动通过要求独立只读审阅")
			}
			if _, role, ferr := frozenMember(e.sessions[st.SessionID], f.Member); ferr != nil {
				return fail("审阅分片成员不在冻结会话角色中: " + ferr.Error())
			} else if role.Sandbox != agent.SandboxPolicy("read-only") {
				return fail(fmt.Sprintf("审阅者 %s 的冻结沙箱为 %q 而非 read-only，自动通过要求只读审阅", f.Member, role.Sandbox))
			}
		}
		prevAutoReason := pkg.AutoBlockedReason
		if prevAutoReason != "" && st.NeedsHuman && st.Reason == prevAutoReason {
			st.NeedsHuman = false
			st.Reason = ""
		}
		pkg.AutoBlockedReason = ""
		reviewer := revMember
		if reviewer == "" {
			reviewer = fragments[0].Member
		}
		pkg.ReviewPassed = true
		pkg.PendingRework = nil
		pkg.RetryableRework = false
		pkg.ReviewMember = reviewer
		pkg.ReviewMembers = orderedReviewMembers(fragments)
		pkg.ApprovedSHA = cand
		// 本次真实收齐且 pass：不得继续保留同候选更早失败轮次的 issues（例如曾 blocker 后重收齐）。
		pkg.LastIssues = nil
		pkg.Status = PkgPassed
		pkg.Reason = "审查通过（NormalizedVerdict=pass）"
		summary := GateSummary{Complete: true, Pass: true, Artifact: cand}
		feedErr := e.feedReviewApproved(st, pkg, fragments, cand)
		pubErr := e.publishPassedPackage(st, pkg, reviewer, &summary, fragments)
		if pubErr != nil && !errors.Is(pubErr, errFeedWrite) {
			// 业务失败主导：fed 成功也不能报 pass；feed 失败仍已审计/作为告警附注。
			res := CommandResult{Accepted: false, RunID: st.ID, SessionID: st.SessionID, Status: pkg.Status, Reason: pkg.Reason}
			if feedErr != nil {
				res.Warnings = append(res.Warnings, feedOutcomeWarning(feedErr))
			}
			return res, mergeFeedError(pubErr, feedErr)
		}
		// pubErr 为 nil 或纯 feed 失败：业务状态已生效，alerts 只进 Warnings，不报 Accepted=false。
		res := CommandResult{Accepted: true, RunID: st.ID, SessionID: st.SessionID, StepID: pkg.ActiveStepID, Status: pkg.Status, Reason: pkg.Reason}
		return addFeedWarning(res, errors.Join(feedErr, pubErr)), nil
	case GateBlocked:
		prevAutoReason := pkg.AutoBlockedReason
		if prevAutoReason != "" && st.NeedsHuman && st.Reason == prevAutoReason {
			st.NeedsHuman = false
			st.Reason = ""
		}
		pkg.AutoBlockedReason = ""
		pkg.ReviewPassed = false
		issues := make([]agent.Issue, 0, len(dec.ScopedIssues))
		for _, sc := range dec.ScopedIssues {
			issues = append(issues, sc.Issue)
		}
		reviewer := revMember
		aggMembers := make([]agent.MemberID, 0, len(dec.ScopedIssues))
		if len(dec.ScopedIssues) > 0 && dec.ScopedIssues[0].Member != "" {
			reviewer = dec.ScopedIssues[0].Member
		}
		for _, sc := range dec.ScopedIssues {
			if sc.Member != "" {
				aggMembers = append(aggMembers, sc.Member)
			}
		}
		if len(aggMembers) == 0 {
			for _, f := range dec.Fragments {
				if f.Member != "" {
					aggMembers = append(aggMembers, f.Member)
				}
			}
		}
		if reviewer == "" {
			reviewer = agent.MemberID("reviewer")
		}
		pkg.ReviewMember = reviewer
		pkg.Reason = dec.Reason
		res := &verdict.ReviewResult{
			NormalizedVerdict: "fail",
			Review:            agent.Review{Verdict: "fail", Summary: dec.Reason, Issues: issues},
		}
		if err := e.applyValidatedReview(st, pkg, reviewer, res, p.CommitSHA, aggMembers); err != nil {
			if errors.Is(err, errFeedWrite) {
				// 分片 fail 的归约（打回派发/额度用尽/needs-human）已生效，仅后置 feed 写失败。
				if perr := e.persistRun(st.ID); perr != nil {
					return CommandResult{Accepted: false, RunID: st.ID, SessionID: st.SessionID, Status: "persist-failed", Reason: perr.Error()}, perr
				}
				okRes := CommandResult{Accepted: true, RunID: st.ID, SessionID: st.SessionID, StepID: pkg.ActiveStepID, Status: pkg.Status, Reason: pkg.Reason}
				return addFeedWarning(okRes, err), nil
			}
			return CommandResult{Accepted: false, RunID: st.ID, SessionID: st.SessionID, Status: pkg.Status, Reason: pkg.Reason}, err
		}
		return CommandResult{Accepted: true, RunID: st.ID, SessionID: st.SessionID, StepID: pkg.ActiveStepID, Status: pkg.Status, Reason: pkg.Reason}, nil
	case GateNeedHuman:
		return fail("审阅分片需人工处理：" + dec.Reason + gateDecisionDiagnostics(dec))
	default:
		if outcome.State == ShardSlotInvalidHuman || len(dec.HumanShards) > 0 {
			return fail("审阅分片声明/证据无效需人工处理：" + dec.Reason + gateDecisionDiagnostics(dec))
		}
		if pkg.Status != PkgNeedsHuman {
			pkg.Status = PkgReviewing
		}
		pkg.Reason = "审阅分片未收齐或无效，暂不通过：" + dec.Reason + gateDecisionDiagnostics(dec)
		return CommandResult{Accepted: true, RunID: st.ID, SessionID: st.SessionID, StepID: pkg.ActiveStepID, Status: pkg.Status, Reason: pkg.Reason}, nil
	}
}
