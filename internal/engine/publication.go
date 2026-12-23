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
	RunID               string
	PackageID           string
	CandidateSHA        string
	ApprovedSHA         string
	BaseOID             string
	Owns                []string
	RuleDigest          string
	ActionID            string
	Branch              string // 可选成员分支名，非空时核对成员 worktree 与分支 HEAD 未漂移
	MemberWorktree      string
	MissionDir          string // 检出 mission 分支的工作树
	MissionRef          string // 完整 refs/heads/...；空则用 Manager 的 MissionRef
	Gate                GateSummary
	ReviewArtifact      string // 非空时也必须等于 ApprovedSHA（防旧版本审核结果冒充）
	IntentConfirmed     bool   // 发布意图与候选 SHA 已复核一致
	UnresolvedScopes    []string
	StopFacts           []agent.StopFacts
	ManualEvidence      *ManualReviewEvidence
	ExpectedMissionHead string // 可选：期望的合并前 mission HEAD（用于钉住基点）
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
}

// PublicationManager 负责受冻结合并配置约束的 work 与 main 合并。
// 它是独立导出结构体，Engine 可持有它或经由命令处理函数调用，不依赖 UI 当前临时值。
type PublicationManager struct {
	mu          sync.Mutex
	repo        string
	runID       string
	wm          *worktree.Manager
	frozen      FrozenMerge
	st          *store.Store
	auditDir    string
	scope       *ScopeManager
	usedActions map[string]string // actionID -> 绑定的候选 SHA（同 actionID 重放防护）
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
		repo:        cfg.Repo,
		runID:       runID,
		wm:          wm,
		frozen:      fm,
		st:          cfg.Store,
		auditDir:    auditDir,
		scope:       cfg.Scope,
		usedActions: make(map[string]string),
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
		dec := m.scope.Admit(ScopeRequest{
			Kind: "publish", RunID: m.runID, Member: "publication",
			Write:  DomainSet{Complete: true, Keys: ownDomainKeys(m.repo, req.Owns)},
			Frozen: ScopePermission{Sandbox: "workspace-write"},
		})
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
		return m.needsHumanDecision(req, "候选 SHA 不是可解析的精确提交 OID"), fmt.Errorf("%w: 候选 %s 无法解析为精确提交", ErrCandidateMismatch, req.CandidateSHA)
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
	// 若候选基线与当前 mission 不同（例如 mission 已前进），worktree 审计用 base...head 三点区间；
	// BaseOID 与 Approval.BaseOID 保持一致即可通过 worktree 的范围一致性检查。
	// 若 mission 工作树已有未完成的冲突 merge，不盲目调用 git merge，直接保留现场交人。
	if mergeHeadExists(ctx, missionDir) {
		return m.needsHumanDecision(req, "目标 mission 工作树已存在未完成 merge（MERGE_HEAD 保留），拒绝叠加合并"), nil
	}
	res, mErr := worktree.Merge(ctx, opts)
	m.usedActions[actionID] = req.CandidateSHA

	eventData, _ := json.Marshal(map[string]any{
		"packageId": req.PackageID, "sourceBranch": req.Branch, "targetRef": missionRef,
		"source": req.CandidateSHA, "originH": originH, "mergeCommit": res.MergeSHA,
		"mode": mode, "status": res.Status, "conflicts": res.Conflicts,
	})
	if m.st != nil {
		if _, evErr := m.st.AppendEvent(m.runID, store.EventRecord{
			Kind: "merge", Body: "worktree merge " + res.Status, Data: eventData,
		}); evErr != nil {
			return PublicationDecision{}, errors.Join(mErr, fmt.Errorf("追加 merge 审计事件失败: %w", evErr))
		}
	}

	if mErr != nil || res.Status != "done" {
		reason := res.Detail
		if reason == "" && mErr != nil {
			reason = mErr.Error()
		}
		return PublicationDecision{
			Status: PublishNeedsHuman, NeedsHuman: true, CandidateSHA: req.CandidateSHA,
			Reason:    "合并未完成，保留原修改与冲突现场：" + reason,
			Conflicts: res.Conflicts, Raw: &res,
		}, mErr
	}
	return PublicationDecision{
		Status: PublishMerged, Merged: true, MergeSHA: res.MergeSHA,
		CandidateSHA: req.CandidateSHA, Reason: "已合入 mission",
		Raw: &res,
	}, nil
}

func mergeHeadExists(ctx context.Context, dir string) bool {
	gd, err := gitOutput(ctx, dir, "rev-parse", "--absolute-git-dir")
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
	Confirmed        bool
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
	if m.scope != nil {
		dec := m.scope.Admit(ScopeRequest{
			Kind: "publish", RunID: m.runID, Member: "publication",
			Write:  DomainSet{Complete: true, Keys: ownDomainKeys(m.repo, pc.Owns)},
			Frozen: ScopePermission{Sandbox: "workspace-write"},
		})
		if !dec.Allowed {
			return PublicationDecision{Status: PublishNeedsHuman, NeedsHuman: true, CandidateSHA: pc.CandidateSHA, Reason: "写域屏障未闭合：" + strings.Join(dec.Reasons, "; ")}, nil
		}
	}
	pubReq := PublicationRequest{
		RunID: m.runID, PackageID: req.PackageID,
		CandidateSHA: pc.CandidateSHA, ApprovedSHA: pc.CandidateSHA,
		BaseOID: pc.ReviewedBase, Owns: pc.Owns, RuleDigest: pc.RuleDigest,
		MissionDir: req.MissionDir, MissionRef: req.MissionRef,
		Branch: req.Branch, MemberWorktree: req.MemberWorktree,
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
		symRef, sErr := gitOutput(ctx, req.MainDir, "symbolic-ref", "-q", "HEAD")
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
			porcelain, _ := gitOutput(ctx, req.MainDir, "status", "--porcelain", "--untracked-files=all")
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

func gitRevParse(ctx context.Context, dir, rev string) (string, error) {
	return gitOutput(ctx, dir, "rev-parse", "--verify", rev)
}

func gitLines(ctx context.Context, dir string, args ...string) ([]string, error) {
	out, err := gitOutput(ctx, dir, args...)
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}
