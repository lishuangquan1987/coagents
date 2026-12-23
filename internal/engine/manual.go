package engine

import (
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
	"coagents/internal/worktree"
)

func mustManualJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// ManualReviewEvidence 是用户人工复核后提供的审阅接管证据。
// 只有 ReviewedDiff=true 且 Confirmed=true 才允许把缺片/过期分片作为人工证据登记；
// 该证据绝不计入自动审阅 pass 统计。
type ManualReviewEvidence struct {
	Manual       bool      `json:"manual"`
	ReviewedDiff bool      `json:"reviewedDiff"`
	Confirmed    bool      `json:"confirmed"`
	Reason       string    `json:"reason"`
	Actor        string    `json:"actor"`
	At           time.Time `json:"at"`
}

// ManualEvidenceRecord 是落盘/审计的人工证据记录，明确与自动 pass 区分。
type ManualEvidenceRecord struct {
	PackageID         string               `json:"packageId"`
	CandidateSHA      string               `json:"candidateSha"`
	Evidence          ManualReviewEvidence `json:"evidence"`
	CountedAsAutoPass bool                 `json:"countedAsAutoPass"` // 恒为 false
}

// ManualApproveRequest 是人工 approve（含人工接管审阅）请求。
type ManualApproveRequest struct {
	PackageID        string
	CandidateSHA     string
	ApprovedSHA      string
	BaseOID          string
	Owns             []string
	RuleDigest       string
	ActionID         string
	MissionDir       string
	MissionRef       string
	Branch           string
	MemberWorktree   string
	Gate             GateSummary
	ManualEvidence   ManualReviewEvidence
	Sandbox          string // 若显式传入 "read-only" 表示冻结角色无写权限，直接拒绝
	UnresolvedScopes []string
	StopFacts        []agent.StopFacts
}

// ManualReworkRequest 是对具体有效候选发起人工打回的请求。
type ManualReworkRequest struct {
	PackageID    string
	CandidateSHA string
	ActionID     string
	Reason       string
	Actor        string
	Confirmed    bool
	// InFlightIntentIDs 是在飞写者对应的 ScopeManager 预留 IntentID。
	InFlightIntentIDs []string
	// Published 指示该候选是否已经合并进 mission。
	Published  bool
	MissionDir string
	// FixFiles 为已发布版本打回时可选的立即修正内容（相对路径 -> 内容），
	// 非空则在当前 mission HEAD 之上创建新的修正提交（父提交为当前 mission HEAD，不改写历史）。
	FixFiles   map[string]string
	FixMessage string
}

// ManualReworkResult 是人工打回的结果：说明是否已发出取消请求、收集到的停止事实、是否允许 resume 写者。
type ManualReworkResult struct {
	Status            string
	NeedsHuman        bool
	CanResumeWriter   bool
	CancelRequested   []string
	StopFacts         map[string]agent.StopFacts
	ResumeMember      string
	ResumeBase        string // 后续写者 resume 基点：有修正提交时为 fixOID，否则为 mission HEAD / CandidateSHA
	FixCommit         string // 若提供了 FixFiles，新修正提交的 OID（已落在 FixRef 上，不悬空）
	FixRef            string // 承载修正提交的分支 ref，如 refs/heads/coagents-fix/<actionID>
	ReworkRounds      int    // 自动打回轮次：人工打回恒不增加该值
	ConsumesAutoRound bool   // 恒为 false；只有后续自动 review fail 才计轮次
	Reason            string
}

type manualReworkRecord struct {
	ReqDigest string
	Result    ManualReworkResult
}

// ManualActions 实现人工 approve、人工打回与放弃等待逻辑。
// 独立结构体，Engine 或 CLI/UI 适配层均可持有调用，底层使用真实 store、ScopeManager 与 worktree。
type ManualActions struct {
	mu              sync.Mutex
	pub             *PublicationManager
	scope           *ScopeManager
	st              *store.Store
	manualEvidences []ManualEvidenceRecord
	autoRounds      map[string]int
	reworkResults   map[string]manualReworkRecord
}

// ManualActionsConfig 配置 ManualActions。
type ManualActionsConfig struct {
	Publication *PublicationManager
	Scope       *ScopeManager // 默认复用 Publication.ScopeManager
	Store       *store.Store  // 默认复用 Publication.Store
}

// NewManualActions 创建人工动作服务。
func NewManualActions(cfg ManualActionsConfig) (*ManualActions, error) {
	if cfg.Publication == nil {
		return nil, errors.New("ManualActions 需要非空 PublicationManager")
	}
	sc := cfg.Scope
	if sc == nil {
		sc = cfg.Publication.scope
	}
	st := cfg.Store
	if st == nil {
		st = cfg.Publication.st
	}
	return &ManualActions{
		pub: cfg.Publication, scope: sc, st: st,
		autoRounds:    make(map[string]int),
		reworkResults: make(map[string]manualReworkRecord),
	}, nil
}

// AutoRounds 返回当前记录的自动打回轮次（人工打回不改变它）。
func (m *ManualActions) AutoRounds(pkgID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.autoRounds[pkgID]
}

// RecordAutomaticBlockerFail 模拟/记录一次自动 review 判 fail 消耗一轮容量；用于与人工打回计数对照。
func (m *ManualActions) RecordAutomaticBlockerFail(pkgID string, maxRounds int) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.autoRounds[pkgID]
	if maxRounds > 0 && cur >= maxRounds {
		return cur, fmt.Errorf("自动打回额度 %d 已用尽，下一次需交人", maxRounds)
	}
	m.autoRounds[pkgID] = cur + 1
	return m.autoRounds[pkgID], nil
}

// ManualEvidences 返回已登记的人工证据列表（CountedAsAutoPass 恒为 false）。
func (m *ManualActions) ManualEvidences() []ManualEvidenceRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ManualEvidenceRecord, len(m.manualEvidences))
	copy(out, m.manualEvidences)
	return out
}

// ManualApprove 执行人工 approve。
// 人工证据可越过缺片/过期分片限制，但绝不绕过权限（只读沙箱）、owns 所有权、快照身份、写域墓碑与合并冲突检查。
func (m *ManualActions) ManualApprove(ctx context.Context, req ManualApproveRequest) (PublicationDecision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if strings.TrimSpace(req.ActionID) == "" {
		return PublicationDecision{Status: PublishRefused, Reason: "ManualApprove 必须提供非空一次性 ActionID"}, errors.New("ManualApprove ActionID 不能为空")
	}
	cand := req.CandidateSHA
	if cand == "" || (req.ApprovedSHA != "" && req.ApprovedSHA != cand) {
		return PublicationDecision{Status: PublishRefused, CandidateSHA: cand, Reason: "候选 SHA 与 ApprovedSHA 不一致"}, ErrCandidateMismatch
	}
	if req.Sandbox == "read-only" {
		return PublicationDecision{
			Status: PublishNeedsHuman, NeedsHuman: true, CandidateSHA: cand,
			Reason: "权限边界不可跳过：冻结角色为只读沙箱（read-only），人工 approve 不能越过权限合并写代码",
		}, fmt.Errorf("%w: read-only sandbox", ErrCandidateMismatch)
	}
	if unres := m.pub.unresolvedScopeReason(req.UnresolvedScopes, req.StopFacts); unres != "" {
		return PublicationDecision{Status: PublishNeedsHuman, NeedsHuman: true, CandidateSHA: cand, Reason: unres}, nil
	}

	manualMode := req.ManualEvidence.Manual
	if manualMode {
		ev := req.ManualEvidence
		if !ev.ReviewedDiff || !ev.Confirmed || strings.TrimSpace(ev.Reason) == "" || strings.TrimSpace(ev.Actor) == "" {
			return PublicationDecision{
				Status: PublishRefused, CandidateSHA: cand,
				Reason: "人工证据接管缺片/过期分片必须显式 ReviewedDiff=true、Confirmed=true 并提供 Reason 与 Actor",
			}, errors.New("manual evidence requires reviewedDiff and explicit confirmation")
		}
	} else {
		// 非人工接管：仍需完整且绑定当前候选的自动 gate pass。
		if !req.Gate.Complete || !req.Gate.Pass || req.Gate.Artifact != cand {
			return PublicationDecision{
				Status: PublishRefused, CandidateSHA: cand,
				Reason: "未提供有效人工复核证据时，缺片/未 pass/旧版本审阅结论不能作为通过依据",
			}, nil
		}
	}

	// 权限/范围/快照检查（人工接管同样执行，不因人工证据豁免）。
	if m.scope != nil {
		dec := m.scope.Admit(ScopeRequest{
			Kind: "publish", RunID: m.pub.runID, Member: "manual-approve",
			Write:  DomainSet{Complete: true, Keys: ownDomainKeys(m.pub.repo, req.Owns)},
			Frozen: ScopePermission{Sandbox: "workspace-write"},
		})
		if !dec.Allowed {
			return PublicationDecision{
				Status: PublishNeedsHuman, NeedsHuman: true, CandidateSHA: cand,
				Reason: "人工 approve 不能越过未闭合写域/权限屏障：" + strings.Join(dec.Reasons, "; "),
			}, nil
		}
	}
	if err := worktree.AuditDiff(ctx, m.pub.repo, req.BaseOID, cand, req.Owns); err != nil {
		return PublicationDecision{
			Status: PublishNeedsHuman, NeedsHuman: true, CandidateSHA: cand,
			Reason: "人工 approve 不能越过 owns 所有权/范围审计：" + err.Error(),
		}, nil
	}
	pubReq := PublicationRequest{
		RunID: m.pub.runID, PackageID: req.PackageID,
		CandidateSHA: cand, ApprovedSHA: cand, BaseOID: req.BaseOID,
		Owns: req.Owns, RuleDigest: req.RuleDigest,
		MissionDir: req.MissionDir, MissionRef: req.MissionRef,
		Branch: req.Branch, MemberWorktree: req.MemberWorktree,
	}
	ruleDigest := m.pub.frozen.RuleDigestOr(req.RuleDigest)
	dec, err := m.pub.executeMergeLocked(ctx, pubReq, MergeModeManual, req.ActionID, ruleDigest)
	if manualMode {
		// 即便后续因冲突 needs-human，人工复核证据也已如实登记为「人工证据」，且 CountedAsAutoPass=false。
		m.manualEvidences = append(m.manualEvidences, ManualEvidenceRecord{
			PackageID: req.PackageID, CandidateSHA: cand,
			Evidence: req.ManualEvidence, CountedAsAutoPass: false,
		})
		if m.st != nil {
			if _, evErr := m.st.AppendEvent(m.pub.runID, store.EventRecord{
				Kind: "manual-review-evidence", Body: req.ManualEvidence.Reason,
				Data: mustManualJSON(map[string]any{"packageId": req.PackageID, "candidateSha": cand, "actionId": req.ActionID, "manual": true, "autoPass": false, "actor": req.ManualEvidence.Actor}),
			}); evErr != nil {
				return dec, errors.Join(err, fmt.Errorf("写入人工证据审计事件失败: %w", evErr))
			}
		}
	}
	return dec, err
}

// ManualRework 发起人工打回：对在飞写者先取消并收集停止事实，未获覆盖写域的实证停止证据前绝不 resume 新写者。
// 同一非空 ActionID 的已完成结果持久化幂等：重提不重复生成 FixCommit；尚未满足停证时重提只续查最新停证。
func (m *ManualActions) ManualRework(ctx context.Context, req ManualReworkRequest) (ManualReworkResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if strings.TrimSpace(req.ActionID) == "" {
		return ManualReworkResult{Status: PublishRefused, Reason: "ManualRework 必须提供非空一次性 ActionID"}, errors.New("ManualRework ActionID 不能为空")
	}
	if !req.Confirmed || strings.TrimSpace(req.Reason) == "" || strings.TrimSpace(req.Actor) == "" {
		return ManualReworkResult{Status: PublishRefused, ReworkRounds: m.autoRounds[req.PackageID], Reason: "人工打回必须 Confirmed=true 且提供 Reason 与 Actor"}, errors.New("manual rework requires explicit confirmation")
	}
	reqDigest, err := store.CommandDigest(manualReworkDigestInput{
		PackageID: req.PackageID, CandidateSHA: req.CandidateSHA, InFlightIntentIDs: req.InFlightIntentIDs,
		Published: req.Published, FixFiles: req.FixFiles, FixMessage: req.FixMessage,
	})
	if err != nil {
		return ManualReworkResult{}, err
	}
	if prev, ok := m.reworkResults[req.ActionID]; ok {
		if prev.ReqDigest != reqDigest {
			return ManualReworkResult{Status: PublishRefused}, fmt.Errorf("%w: 同 ActionID 对应不同人工打回参数", ErrCandidateMismatch)
		}
		return prev.Result, nil
	}
	if prev, ok, lErr := m.loadReworkRecord(req.ActionID); lErr != nil {
		return ManualReworkResult{}, lErr
	} else if ok {
		if prev.ReqDigest != reqDigest {
			return ManualReworkResult{Status: PublishRefused}, fmt.Errorf("%w: 同 ActionID 对应不同人工打回参数", ErrCandidateMismatch)
		}
		m.reworkResults[req.ActionID] = prev
		return prev.Result, nil
	}

	res := ManualReworkResult{
		Status:            "ready",
		StopFacts:         make(map[string]agent.StopFacts),
		ResumeBase:        req.CandidateSHA,
		ReworkRounds:      m.autoRounds[req.PackageID], // 不增加自动轮次
		ConsumesAutoRound: false,
	}

	// 1. 先在飞写者取消并收集停止事实。
	if len(req.InFlightIntentIDs) > 0 {
		if m.scope == nil {
			return ManualReworkResult{
				Status: "waiting-stop-evidence", NeedsHuman: true,
				ReworkRounds: m.autoRounds[req.PackageID], ConsumesAutoRound: false,
				Reason: "存在在飞写者但未配置 ScopeManager，无法证明停止，拒绝 resume 新写者",
			}, nil
		}
		// 先在所有在飞 intent 上记录取消意图（Abandoned 预留 RequestCancel 拒绝但保留墓碑，下方核对会拦住）。
		for _, intentID := range req.InFlightIntentIDs {
			_, _ = m.scope.RequestCancel(intentID)
			res.CancelRequested = append(res.CancelRequested, intentID)
		}
		allReady := true
		for _, intentID := range req.InFlightIntentIDs {
			ts, ok, tErr := m.scope.Tombstone(intentID)
			if tErr != nil || !ok {
				allReady = false
				continue
			}
			// 若完整停证与全部写域释放证据已齐，主动收口为 Settled，消除 Admitt 对 Cancelling 的全局阻断。
			if m.tombstoneReadyForSettle(ts) && ts.Phase != ScopePhaseSettled {
				if settledTS, sErr := m.scope.EvaluateAndSettle(intentID); sErr == nil {
					ts = settledTS
				}
			}
			res.StopFacts[intentID] = ts.StopFacts
			if ts.Member != "" && res.ResumeMember == "" {
				res.ResumeMember = ts.Member
			}
			if ts.Phase == ScopePhaseAbandoned || !m.tombstoneCoversStopped(ts) {
				allReady = false
			}
		}
		if !allReady {
			res.Status = "waiting-stop-evidence"
			res.NeedsHuman = true
			res.CanResumeWriter = false
			res.Reason = "已向在飞写者发出取消请求，但尚未收齐覆盖写域的实证停止证据；在此之前不 resume 新写者"
			return res, nil
		}
	}

	// 2. 若所打回版本已发布（合并进 mission），只能在当前 mission HEAD 之上新建修正提交，绝不改写已发布历史。
	if req.Published || (req.MissionDir != "" && req.CandidateSHA != "" && worktree.IsMergedInto(ctx, m.pub.repo, req.CandidateSHA, m.pub.wm.MissionRef)) {
		missionHead, err := gitRevParse(ctx, m.pub.repo, m.pub.wm.MissionRef)
		if err != nil {
			return ManualReworkResult{}, err
		}
		res.ResumeBase = missionHead
		if len(req.FixFiles) > 0 {
			fixOID, fErr := m.createFixCommitOnTop(ctx, req.FixFiles, req.FixMessage, missionHead)
			if fErr != nil {
				return ManualReworkResult{}, fErr
			}
			// 将修正提交钉到明确分支 ref（CAS 创建/幂等核对，绝不 force 改写原 mission ref）。
			fixRef := "refs/heads/coagents-fix/" + safeRefComponent(req.ActionID)
			if refErr := m.ensureFixRef(ctx, fixRef, fixOID); refErr != nil {
				return ManualReworkResult{}, refErr
			}
			res.FixCommit = fixOID
			res.FixRef = fixRef
			res.ResumeBase = fixOID
		}
	}
	res.CanResumeWriter = true
	res.Status = "resume-ready"
	if res.FixRef != "" {
		res.Reason = fmt.Sprintf("人工打回准备就绪：修正提交 %s 已固定到 ref %s，后续写者基于该修正基点续改（原 mission 历史与已发布提交未改写、不悬空）", res.FixCommit, res.FixRef)
	} else {
		res.Reason = "人工打回准备就绪（同原 member resume，不占自动打回轮次）"
	}
	if m.st != nil {
		if _, evErr := m.st.AppendEvent(m.pub.runID, store.EventRecord{
			Kind: "manual-rework", Body: req.Reason,
			Data: mustManualJSON(map[string]any{
				"actionId": req.ActionID, "packageId": req.PackageID, "candidateSha": req.CandidateSHA,
				"cancelRequested": res.CancelRequested, "resumeBase": res.ResumeBase,
				"fixCommit": res.FixCommit, "fixRef": res.FixRef, "consumesAutoRound": false, "actor": req.Actor,
			}),
		}); evErr != nil {
			return ManualReworkResult{}, fmt.Errorf("写入人工打回审计事件失败: %w", evErr)
		}
	}
	rec := manualReworkRecord{ReqDigest: reqDigest, Result: res}
	m.reworkResults[req.ActionID] = rec
	if sErr := m.saveReworkRecord(req.ActionID, rec); sErr != nil {
		return res, fmt.Errorf("持久化人工打回幂等记录失败: %w", sErr)
	}
	return res, nil
}

type manualReworkDigestInput struct {
	PackageID         string
	CandidateSHA      string
	InFlightIntentIDs []string
	Published         bool
	FixFiles          map[string]string
	FixMessage        string
}

func (m *ManualActions) reworkRecordPath(actionID string) string {
	return filepath.Join(m.pub.auditDir, "manual-rework-"+safeActionFileName(actionID)+".json")
}

func (m *ManualActions) loadReworkRecord(actionID string) (manualReworkRecord, bool, error) {
	b, err := os.ReadFile(m.reworkRecordPath(actionID))
	if err != nil {
		if os.IsNotExist(err) {
			return manualReworkRecord{}, false, nil
		}
		return manualReworkRecord{}, false, err
	}
	var rec manualReworkRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return manualReworkRecord{}, false, err
	}
	return rec, true, nil
}

func (m *ManualActions) saveReworkRecord(actionID string, rec manualReworkRecord) error {
	if err := os.MkdirAll(m.pub.auditDir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(m.reworkRecordPath(actionID), append(b, '\n'), 0o600)
}

// tombstoneReadyForSettle 判断当前停证与作用域释放是否已具备调用 EvaluateAndSettle 的条件。
func (m *ManualActions) tombstoneReadyForSettle(ts ScopeTombstone) bool {
	return ts.Phase != ScopePhaseAbandoned &&
		EvaluateStopProof(ts.StopFacts).Stopped &&
		len(unreleasedWriteKeys(ts)) == 0 &&
		!ts.UnknownWrite && len(ts.UnknownKinds) == 0 && len(ts.UnknownScopes) == 0
}

// tombstoneCoversStopped 严格核对完整停证、全部写键已释放、无 Unknown 屏障且 tombstone 已收口为 Settled。
// 这保证返回 CanResumeWriter=true 后，真实 ScopeManager.Admit 不再因 Cancelling 全局阻断或旧墓碑冲突拦截写者。
func (m *ManualActions) tombstoneCoversStopped(ts ScopeTombstone) bool {
	return ts.Phase == ScopePhaseSettled &&
		EvaluateStopProof(ts.StopFacts).Stopped &&
		len(unreleasedWriteKeys(ts)) == 0 &&
		!ts.UnknownWrite && len(ts.UnknownKinds) == 0 && len(ts.UnknownScopes) == 0
}

func safeRefComponent(s string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, s)
}

// ensureFixRef 用 CAS update-ref 把修正提交固定到 ref 上；ref 已存在时必须已指向同一 OID，绝不覆盖其它提交。
func (m *ManualActions) ensureFixRef(ctx context.Context, ref, fixOID string) error {
	existing, err := gitOutput(ctx, m.pub.repo, "rev-parse", "--verify", ref)
	if err == nil {
		if existing == fixOID {
			return nil
		}
		return fmt.Errorf("修正分支 ref %s 已存在且指向 %s（非本次修正 %s），拒绝 force 覆盖", ref, existing, fixOID)
	}
	zeroOID := strings.Repeat("0", len(fixOID))
	if _, err := gitOutput(ctx, m.pub.repo, "update-ref", ref, fixOID, zeroOID); err != nil {
		return fmt.Errorf("CAS 创建修正分支 ref %s 失败: %w", ref, err)
	}
	return nil
}

// createFixCommitOnTop 在父提交 parentOID 之上用独立临时 index 写入修正文件并 commit-tree，
// 返回新 commit OID，完全不触碰工作区当前检出分支或 reset 历史。
func (m *ManualActions) createFixCommitOnTop(ctx context.Context, files map[string]string, msg, parentOID string) (string, error) {
	if strings.TrimSpace(msg) == "" {
		msg = "fix: manual rework correction commit"
	}
	tmpDir, err := os.MkdirTemp("", "coagents-fix-index-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)
	idxPath := filepath.Join(tmpDir, "index")

	runIdx := func(args ...string) (string, error) {
		full := append(gitBaseArgs(m.pub.repo), args...)
		cmd := exec.CommandContext(ctx, "git", full...)
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+idxPath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %s 失败: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return strings.TrimSpace(string(out)), nil
	}
	if _, err := runIdx("read-tree", parentOID); err != nil {
		return "", err
	}
	for path, content := range files {
		cmd := exec.CommandContext(ctx, "git", append(gitBaseArgs(m.pub.repo), "hash-object", "-w", "--stdin")...)
		cmd.Stdin = strings.NewReader(content)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git hash-object 失败: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		blobOID := strings.TrimSpace(string(out))
		if _, err := runIdx("update-index", "--add", "--cacheinfo", "100644,"+blobOID+","+filepath.ToSlash(path)); err != nil {
			return "", err
		}
	}
	treeOID, err := runIdx("write-tree")
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "git", append(gitBaseArgs(m.pub.repo),
		"-c", "user.name=Coagents Manual", "-c", "user.email=coagents@local.invalid",
		"commit-tree", treeOID, "-p", parentOID, "-m", msg)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git commit-tree 失败: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// AbandonWait 持久化用户「放弃等待」决定：原 tombstone、Warning 与冲突写阻断全部保留。
func (m *ManualActions) AbandonWait(req AbandonRequest) (ScopeTombstone, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.scope == nil {
		return ScopeTombstone{}, errors.New("AbandonWait 需要 ScopeManager")
	}
	ts, err := m.scope.Abandon(req)
	if err != nil {
		return ScopeTombstone{}, err
	}
	if m.st != nil {
		if _, evErr := m.st.AppendEvent(m.pub.runID, store.EventRecord{
			Kind: "abandon-wait", Body: req.Reason,
			Data: mustManualJSON(map[string]any{"intentId": req.IntentID, "actor": req.Actor, "warning": ts.Warning, "tombstoneKept": true}),
		}); evErr != nil {
			return ts, fmt.Errorf("放弃等待审计事件写入失败: %w", evErr)
		}
	}
	return ts, nil
}

// CheckScopeAdmission 供调用方在打回/放弃后查询某新写者或发布是否仍被阻断。
func (m *ManualActions) CheckScopeAdmission(req ScopeRequest) ScopeDecision {
	if m.scope == nil {
		return ScopeDecision{Allowed: false, Status: ScopeBlocked, Reasons: []string{"未配置 ScopeManager，保守阻断"}}
	}
	return m.scope.Admit(req)
}
