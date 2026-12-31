package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"coagents/internal/store"
	"coagents/internal/worktree"
)

// PackageMergePayload 是 package.merge 的显式确认载荷：UI 只提供用户意图与被授权绑定值，
// Gate/Owns/Base/MissionDir 一律由 Engine 状态与真实 Git 推导。Client 不发送 runId；Command.RunID 权威。
type PackageMergePayload struct {
	RunID          string `json:"runId,omitempty"`
	PackageID      string `json:"packageId"`
	CandidateSHA   string `json:"candidateSha"`
	ExpectedDigest string `json:"expectedDigest"`
	Confirmed      bool   `json:"confirmed"`
	Actor          string `json:"actor"`
	Reason         string `json:"reason,omitempty"`
}

// ManualApprovePayload 是 manual.approve 的人工复核接管载荷：人工证据只替代「是否收齐自动分片」这一项，
// 不绕过候选绑定、权限/所有权、写域/Unknown 屏障、真实 Git 与冲突检查，也不写入 ReviewGate 自动统计。
type ManualApprovePayload struct {
	RunID        string `json:"runId,omitempty"`
	PackageID    string `json:"packageId"`
	CandidateSHA string `json:"candidateSha"`
	ReviewedDiff bool   `json:"reviewedDiff"`
	Confirmed    bool   `json:"confirmed"`
	Reason       string `json:"reason"`
	Actor        string `json:"actor"`
}

// rejectManualAction 统一生成 P4c/P4d 人工动作的确定性拒绝/needs-human 结果：Accepted=false，Reason 给出真实原因，
// 错误包装 ErrBadCommand，使 handleCommand 不把本次失败永久缓存进 ledger（阻塞/冲突/待验收状态可在修复后重试，
// 同 ID 重试应重新校验而不是永远得到旧的拒绝结果）。
func rejectManualAction(res CommandResult, cause error, format string, args ...any) (CommandResult, error) {
	res.Accepted = false
	res.Reason = fmt.Sprintf(format, args...)
	if cause != nil {
		return res, fmt.Errorf("%w: %s: %w", ErrBadCommand, res.Reason, cause)
	}
	return res, fmt.Errorf("%w: %s", ErrBadCommand, res.Reason)
}

// sameOwnsSet 比较两组 owns 是否完全一致（与顺序无关）；待验收文件与工作包当前 owns 不一致时拒绝合并。
func sameOwnsSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	as := append([]string(nil), a...)
	bs := append([]string(nil), b...)
	sort.Strings(as)
	sort.Strings(bs)
	for i := range as {
		if as[i] != bs[i] {
			return false
		}
	}
	return true
}

// missionContextMissing 返回仅凭 durable RunState 就能判定的 mission 上下文缺失原因（不执行 Git）：
// claims 用它禁用人工动作，handler 用同一判据拒绝；真实工作树/ref 可用性由 verifyMissionContext 在 handler 重验。
func missionContextMissing(st *RunState) string {
	if st == nil {
		return "缺少 run 状态"
	}
	var missing []string
	if st.Repo == "" {
		missing = append(missing, "Repo")
	}
	if st.MissionRef == "" {
		missing = append(missing, "MissionRef")
	}
	if st.MissionDir == "" {
		missing = append(missing, "MissionDir")
	}
	if !isHexGitOID(st.BaseOID) {
		missing = append(missing, "BaseOID")
	}
	if len(missing) == 0 {
		return ""
	}
	return "缺少 mission 上下文（" + strings.Join(missing, ", ") + "）"
}

// verifyMissionContext 在纯字段检查之外做真实 Git 核对：MissionDir 必须是可解析 HEAD 的目录工作树，
// missionRef 在 repo 中可解析。登记 pending / manual.approve / package.merge 实际执行前都要通过；
// 上下文不完整时一律不登记、不合并、不假称人工待验收可用。
func verifyMissionContext(ctx context.Context, repo, missionRef string, st *RunState) string {
	if why := missionContextMissing(st); why != "" {
		return why
	}
	if fi, err := os.Stat(st.MissionDir); err != nil {
		return "MissionDir 不是可用工作树目录：" + err.Error()
	} else if !fi.IsDir() {
		return "MissionDir 不是目录：" + st.MissionDir
	}
	head, err := gitRevParse(ctx, st.MissionDir, "HEAD")
	if err != nil || !isHexGitOID(head) {
		return "MissionDir 不是可用的 Git 工作树（无法解析 HEAD）: " + errString(err)
	}
	if _, err := gitRevParse(ctx, repo, missionRef); err != nil {
		return "无法解析 mission 分支 " + missionRef + ": " + err.Error()
	}
	return ""
}

// pendingPublishedMergeProof 仅用 durable PendingCandidate 的 Published+MergeCommit 与真实 Git 证明合并：
// merge commit 必须精确 parents=[H, candidate]、tree 合法且 mergeSHA 是 mission 分支祖先；外部合入没有该
// 记录时证明失败。H 从 merge commit 的第一父提交取得（VerifyMergeCommit 会精确核对 parents 顺序）。
func (e *Engine) pendingPublishedMergeProof(ctx context.Context, repo, missionRef, candidate, mergeSHA string, pc PendingCandidate) bool {
	if !pc.Published || pc.CandidateSHA != candidate || pc.MergeCommit == "" || pc.MergeCommit != mergeSHA || !isHexGitOID(mergeSHA) {
		return false
	}
	fact, err := worktree.InspectMergeCommit(ctx, repo, mergeSHA)
	if err != nil || len(fact.Parents) != 2 || fact.Parents[1] != candidate {
		return false
	}
	if err := worktree.VerifyMergeCommit(ctx, repo, mergeSHA, fact.Parents[0], candidate); err != nil {
		return false
	}
	return worktree.IsMergedInto(ctx, repo, mergeSHA, missionRef)
}

// reconcileManualMerge 在候选已是 mission 祖先（或合并结果给出候选 merge commit）时，只接受能证明该真实合并
// 属于已登记 pending/本动作的 durable 证据：优先 worktree 审计文件（actionID + ReconcilePublication 核验
// parents/tree），其次 PendingCandidate.Published+MergeCommit（VerifyMergeCommit + IsMergedInto）。
// 证明不了返回 false，由调用方 needs-human，绝不重复 merge。
func (e *Engine) reconcileManualMerge(ctx context.Context, st *RunState, pkg *PackageState, req PublicationRequest, pc PendingCandidate, expectedMerge string) (string, bool) {
	repo := firstNonEmpty(st.Repo, e.repo)
	if repo == "" || req.MissionRef == "" || !isHexGitOID(req.CandidateSHA) {
		return "", false
	}
	if expectedMerge != "" {
		if sha, ok := e.reconcileAutoMerge(ctx, st, pkg, req, expectedMerge); ok {
			return sha, true
		}
		if e.pendingPublishedMergeProof(ctx, repo, req.MissionRef, req.CandidateSHA, expectedMerge, pc) {
			return expectedMerge, true
		}
		return "", false
	}
	if sha, ok := e.reconcileAutoMerge(ctx, st, pkg, req, ""); ok {
		return sha, true
	}
	if pc.Published && pc.MergeCommit != "" && e.pendingPublishedMergeProof(ctx, repo, req.MissionRef, req.CandidateSHA, pc.MergeCommit, pc) {
		return pc.MergeCommit, true
	}
	return "", false
}

// markManualMergeNeedsHuman 把人工确认合并的冲突/未决/无法证明如实归约为包/run needs-human，保留 pending、
// 写域与 Git 现场；审计事件带 mode=manual，feed 措辞不称自动合并。仅 persistRun 失败返回 error，
// 事件/feed 失败只是 warnings（业务已生效）。
func (e *Engine) markManualMergeNeedsHuman(st *RunState, pkg *PackageState, candidate, actionID, mergeSHA, actor, userReason, reason string) (warnings []string, err error) {
	pkg.Status = PkgNeedsHuman
	pkg.Reason = reason
	pkg.AutoBlockedReason = reason
	st.NeedsHuman = true
	st.Reason = reason
	data := map[string]any{
		"actionId": actionID, "packageId": pkg.ID, "candidateSha": candidate,
		"status": "needs-human", "mode": MergeModeManual,
	}
	if mergeSHA != "" {
		data["mergeCommit"] = mergeSHA
	}
	if actor != "" {
		data["actor"] = actor
	}
	if userReason != "" {
		data["reason"] = userReason
	}
	if _, evErr := e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "merge", MemberID: string(pkg.Assignee), Body: reason, Data: mustJSON(data),
	}); evErr != nil {
		warnings = append(warnings, "人工合并阻断审计事件未写入: "+evErr.Error())
	}
	if perr := e.persistRun(st.ID); perr != nil {
		return warnings, perr
	}
	if feedErr := e.feedManualMergeNeedsHuman(st, pkg, reason); feedErr != nil {
		warnings = append(warnings, feedOutcomeWarning(feedErr))
	}
	return warnings, nil
}

// manualMergeNeedsHumanResult 归约 needs-human 并生成失败 CommandResult（不缓存；阻塞解除后同 ID 可重新校验）。
func (e *Engine) manualMergeNeedsHumanResult(st *RunState, pkg *PackageState, candidate, actionID, mergeSHA, actor, userReason, reason string) (CommandResult, error) {
	warnings, perr := e.markManualMergeNeedsHuman(st, pkg, candidate, actionID, mergeSHA, actor, userReason, reason)
	res := CommandResult{RunID: st.ID, SessionID: st.SessionID, Status: pkg.Status, Reason: pkg.Reason, Warnings: warnings}
	if perr != nil {
		res.Status = "persist-failed"
		res.Reason = pkg.Reason + "；但持久化 needs-human 状态失败: " + perr.Error()
		return res, fmt.Errorf("%w: %s: %w", ErrBadCommand, res.Reason, perr)
	}
	return res, fmt.Errorf("%w: %s", ErrBadCommand, res.Reason)
}

// markManualApproveNeedsHuman 把 manual.approve 的真实 Git/权限/范围/写域失败如实归约为包/run needs-human，
// 不登记 pending、不合并；人工证据不绕过这些检查。persist 失败才返回 error，事件/feed 失败只 warnings。
func (e *Engine) markManualApproveNeedsHuman(st *RunState, pkg *PackageState, candidate, actionID, reason string) (warnings []string, err error) {
	pkg.Status = PkgNeedsHuman
	pkg.Reason = reason
	pkg.AutoBlockedReason = reason
	st.NeedsHuman = true
	st.Reason = reason
	if _, evErr := e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "manual-approve", MemberID: string(pkg.Assignee), Body: reason,
		Data: mustJSON(map[string]any{
			"actionId": actionID, "packageId": pkg.ID, "candidateSha": candidate,
			"status": "needs-human", "mode": MergeModeManual, "command": CmdManualApprove,
		}),
	}); evErr != nil {
		warnings = append(warnings, "人工复核放行阻断审计事件未写入: "+evErr.Error())
	}
	if perr := e.persistRun(st.ID); perr != nil {
		return warnings, perr
	}
	if feedErr := e.feedNeedsHuman(st, pkg, "manual-approve", reason); feedErr != nil {
		warnings = append(warnings, feedOutcomeWarning(feedErr))
	}
	return warnings, nil
}

// manualApproveNeedsHumanResult 归约 needs-human 并生成失败 CommandResult（不缓存，修复后同 ID 可重试）。
func (e *Engine) manualApproveNeedsHumanResult(st *RunState, pkg *PackageState, candidate, actionID, reason string) (CommandResult, error) {
	warnings, perr := e.markManualApproveNeedsHuman(st, pkg, candidate, actionID, reason)
	res := CommandResult{RunID: st.ID, SessionID: st.SessionID, Status: pkg.Status, Reason: pkg.Reason, Warnings: warnings}
	if perr != nil {
		res.Status = "persist-failed"
		res.Reason = pkg.Reason + "；但持久化 needs-human 状态失败: " + perr.Error()
		return res, fmt.Errorf("%w: %s: %w", ErrBadCommand, res.Reason, perr)
	}
	return res, fmt.Errorf("%w: %s", ErrBadCommand, res.Reason)
}

// completeManualMergeResult 包装 completeManualMerge：业务（Git 合并 + 发布状态）已落盘时 event/feed 失败只进
// Warnings；仅 persistRun 失败返回 Accepted=false/error（保留真实 merge SHA 于 Reason/Data 供重放对账）。
func (e *Engine) completeManualMergeResult(st *RunState, pkg *PackageState, req PublicationRequest, mergeSHA string, closedSteps []*Step, actionID string) (CommandResult, error) {
	warnings, perr := e.completeManualMerge(st, pkg, req, mergeSHA, closedSteps, actionID)
	res := CommandResult{
		RunID: st.ID, SessionID: st.SessionID, Status: pkg.Status, Reason: pkg.Reason, Warnings: warnings,
		Data: mustJSON(map[string]string{"mergeCommit": mergeSHA, "candidateSha": req.CandidateSHA}),
	}
	if perr != nil {
		res.Status = "persist-failed"
		res.Reason = fmt.Sprintf("Git 合并已产生 merge commit %s（候选 %s），但 Engine 发布状态持久化失败；绝不回滚 Git 或重复合并，重放将按 durable pending 与 worktree 审计对账: %v", mergeSHA, req.CandidateSHA, perr)
		return res, fmt.Errorf("%w: %s: %w", ErrBadCommand, res.Reason, perr)
	}
	res.Accepted = true
	return res, nil
}

// completeManualMergeWithPending 在真实合并/对账补记成功后同步更新待验收文件的 Published+MergeCommit，
// 使 durably 记录与 Engine 发布状态一致（后续新 actionID 可幂等识别，不必依赖动作审计文件）。同步失败只作告警。
func (e *Engine) completeManualMergeWithPending(pm *PublicationManager, st *RunState, pkg *PackageState, req PublicationRequest, mergeSHA string, closedSteps []*Step, actionID string) (CommandResult, error) {
	res, err := e.completeManualMergeResult(st, pkg, req, mergeSHA, closedSteps, actionID)
	if mErr := pm.markPendingPublished(pkg.ID, req.CandidateSHA, mergeSHA); mErr != nil {
		if err == nil {
			res.Warnings = append(res.Warnings, "发布状态已落盘，但同步待验收文件 Published 失败: "+mErr.Error())
		}
		return res, err
	}
	return res, err
}

// appendManualEvidenceEventOnce 追加唯一 manual-review-evidence 审计事件（含 packageId/candidateSha/actionId/
// manual:true/autoPass:false/actor/reviewedDiff/confirmed/pendingDigest）。按 actionId+packageId+candidateSha+
// pendingDigest 去重，使 persistRun 失败后的同/新动作重试不会重复写证据事件。
func (e *Engine) appendManualEvidenceEventOnce(st *RunState, pkg *PackageState, actionID, candidate, digest string, ev ManualReviewEvidence) error {
	js, err := e.st.ReadEvents(st.ID)
	if err != nil {
		return fmt.Errorf("读取 run 审计事件失败: %w", err)
	}
	for _, rec := range js.Records {
		if rec.Kind != "manual-review-evidence" {
			continue
		}
		var data map[string]any
		if json.Unmarshal(rec.Data, &data) != nil {
			continue
		}
		if data["actionId"] == actionID && data["packageId"] == pkg.ID &&
			data["candidateSha"] == candidate && data["pendingDigest"] == digest {
			return nil
		}
	}
	if _, err := e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "manual-review-evidence", MemberID: string(pkg.Assignee), Body: ev.Reason,
		Data: mustJSON(map[string]any{
			"packageId": pkg.ID, "candidateSha": candidate, "actionId": actionID,
			"manual": true, "autoPass": false, "reviewedDiff": true, "confirmed": true,
			"actor": ev.Actor, "reason": ev.Reason, "pendingDigest": digest,
			"manualOnly": true, "countedAsAutoPass": false, "at": ev.At,
		}),
	}); err != nil {
		return fmt.Errorf("追加人工复核证据审计事件失败: %w", err)
	}
	return nil
}

// manualMergeTimeout 是 package.merge 命令尝试真实 Git 合并（前置校验+合并+核验）的预算。
// 默认与自动合并同一 60s 取舍；包内变量仅供测试缩短以确定性注入 merge 后预算耗尽。
var manualMergeTimeout = autoMergeTimeout

// manualMergeReconcileTimeout 是 merge 失败/预算耗尽后的独立对账预算：不复用可能已到期的合并 ctx，
// 让「git 已产生 merge commit 但收尾被超时打断」的真实结果能在同一命令内对账补记发布，交人重试只是兜底。
// 最坏同步占用 = 主预算 60s + 对账预算 30s = 90s；对账 ctx 基于 Background，不随 Engine.Close 取消，
// Close 最多等待当前这 30s 对账结束（有界，不被 30s 之外的操作阻塞）。
const manualMergeReconcileTimeout = 30 * time.Second

// cmdPackageMerge 处理 work=manual 的人工确认合并：严格 Command.RunID、精确 pending 摘要/候选绑定、
// 冻结 work=manual、真实 Git 祖先/对账、闭合写域/未决屏障，然后经 PublicationManager.ManualApproveWork
// 执行唯一一次真实 Git 合并（manualMergeTimeout 预算）；失败/预算耗尽后按独立对账预算收口，绝不重复 merge。
// 分类：参数/绑定/状态/证据拒绝 → Accepted=false Status=rejected + ErrBadCommand（不缓存、零状态变更）；
// 真实 Git/写域/未决/无法证明 → Accepted=false Status=needs-human，保留 pending/写域/现场；
// 真实合并已产生但发布状态持久化失败 → error + persist-failed，绝不回滚 Git 或重复 merge，重放对账。
func (e *Engine) cmdPackageMerge(cmd Command) (CommandResult, error) {
	var p PackageMergePayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false, Status: "rejected", Reason: "package.merge payload 解析失败: " + err.Error()}, err
	}
	base := CommandResult{Status: "rejected"}
	// 1. 严格绑定 Command.RunID（无 active 回退）；payload.runId 可空，非空必须一致。
	if strings.TrimSpace(cmd.RunID) == "" {
		return rejectManualAction(base, nil, "package.merge 必须携带非空 Command.RunID，拒绝回落 active run")
	}
	base.RunID = cmd.RunID
	if p.RunID != "" && p.RunID != cmd.RunID {
		return rejectManualAction(base, ErrCandidateMismatch, "payload.runId=%q 与 Command.RunID=%q 不一致：Command.RunID 才是权威绑定，拒绝", p.RunID, cmd.RunID)
	}
	st := e.runs[cmd.RunID]
	if st == nil {
		return rejectManualAction(base, ErrNotFound, "找不到 run %s，拒绝人工合并", cmd.RunID)
	}
	base.SessionID = st.SessionID
	if strings.TrimSpace(p.PackageID) == "" {
		return rejectManualAction(base, nil, "package.merge 必须携带非空 packageId")
	}
	pkg := st.Packages[p.PackageID]
	if pkg == nil {
		return rejectManualAction(base, ErrNotFound, "找不到 run %s 的工作包 %s，拒绝人工合并", st.ID, p.PackageID)
	}
	// P4d-2：该包存在 PendingManualRework（等待停证/续改中/needs-human）时，旧候选/旧 pending 已失效，禁止合并。
	if why := manualReworkBlocksPackageAction(st, pkg, "确认合并"); why != "" {
		return rejectManualAction(base, nil, "%s", why)
	}
	// needs 统一把当前命令的 Actor/Reason（本地审计标签/用户理由）与真实失败原因写入 needs-human 记录。
	needs := func(candidate, mergeSHA, reason string) (CommandResult, error) {
		return e.manualMergeNeedsHumanResult(st, pkg, candidate, cmd.ID, mergeSHA, p.Actor, p.Reason, reason)
	}
	if !p.Confirmed {
		return rejectManualAction(base, nil, "工作包 %s 的 package.merge 必须显式 Confirmed=true（用户二次确认后），拒绝", pkg.ID)
	}
	if strings.TrimSpace(p.Actor) == "" {
		return rejectManualAction(base, nil, "package.merge 必须提供非空 Actor（仅本地审计标签，非安全身份认证），拒绝")
	}
	if strings.TrimSpace(p.CandidateSHA) == "" || strings.TrimSpace(p.ExpectedDigest) == "" {
		return rejectManualAction(base, ErrCandidateMismatch, "package.merge 必须提供非空 candidateSha 与 expectedDigest（精确绑定已登记待验收候选）")
	}
	// 2. 冻结 merge 必须 work=manual（从冻结会话规则/RunState 取，不用 UI 当前值）。
	sess := e.sessions[st.SessionID]
	if sess == nil || !sess.Frozen {
		return rejectManualAction(base, nil, "冻结会话缺失或尚未冻结，无法核对 merge.work 冻结配置，拒绝人工合并")
	}
	fm, err := frozenRunMerge(st, sess)
	if err != nil {
		return rejectManualAction(base, nil, "冻结 merge 配置无法解析，拒绝人工合并: %v", err)
	}
	if fm.Work != MergeModeManual {
		return rejectManualAction(base, nil, "work=auto 由引擎自动合并，P4 不提供人工覆盖（当前冻结 work=%s）", fm.Work)
	}
	// 3. 精确匹配 durable pending 摘要（不能用页面当前 HEAD/ApprovedSHA 代替）。
	if pkg.PendingDigest == "" || pkg.PendingCandidateSHA == "" {
		return rejectManualAction(base, ErrCandidateMismatch, "工作包 %s 尚未登记待验收候选（pendingDigest/pendingCandidateSha 为空），不可合并；legacy 非分片审查通过需重新经真实分片闸门通过或人工复核登记", pkg.ID)
	}
	if p.CandidateSHA != pkg.PendingCandidateSHA || p.ExpectedDigest != pkg.PendingDigest {
		return rejectManualAction(base, ErrCandidateMismatch, "传入 candidateSha/expectedDigest 与已登记待验收候选不一致（可能已被新候选取代）：payload=(%s,%s) pending=(%s,%s)", p.CandidateSHA, p.ExpectedDigest, pkg.PendingCandidateSHA, pkg.PendingDigest)
	}
	// 4. 规范 mission 绑定 + PendingCandidate 文件/摘要匹配。
	repo := firstNonEmpty(st.Repo, e.repo)
	if repo == "" {
		return needs(pkg.PendingCandidateSHA, "", "缺少 Repo，无法读取待验收候选文件并核验真实 Git 合并，拒绝人工合并")
	}
	missionRef, refErr := canonicalRunMissionRef(st)
	rawRef := strings.TrimSpace(firstNonEmpty(st.MissionRef, e.missionRef))
	if refErr != nil || rawRef == "" || normalizeAutoMissionRef(rawRef) != missionRef {
		reason := fmt.Sprintf("MissionRef=%q 非本 run 规范 mission 分支（应 %s），拒绝人工合并", rawRef, missionRef)
		if refErr != nil {
			reason = "无法推导本 run 规范 mission 分支: " + refErr.Error()
		}
		return needs(pkg.PendingCandidateSHA, "", reason)
	}
	pm, perr := e.publicationManagerForRun(st, sess, fm, repo, missionRef)
	if perr != nil {
		return needs(pkg.PendingCandidateSHA, "", "人工合并发布管理器初始化失败："+perr.Error())
	}
	pc, ok, pcErr := pm.PendingCandidate(pkg.ID)
	if pcErr != nil {
		return needs(pkg.PendingCandidateSHA, "", "读取待验收候选文件失败，无法证明可合并："+pcErr.Error())
	}
	if !ok {
		return rejectManualAction(base, ErrCandidateMismatch, "未找到工作包 %s 的待验收候选文件（pending-%s.json），不能仅凭 Engine 摘要合并", pkg.ID, pkg.ID)
	}
	if pc.Invalidated {
		// 人工打回已使旧待验收候选失效：即使是较早/旧动作/页面旧 SHA，也不得授权合并；必须等新候选重新登记。
		return rejectManualAction(base, ErrCandidateMismatch, "工作包 %s 的待验收候选已在人工打回中失效（原因：%s，action=%s）：拒绝合并旧候选，需等待人工打回续改后的新候选重新审阅并登记",
			pkg.ID, pc.InvalidatedReason, pc.InvalidatedByActionID)
	}
	if pc.PackageID != pkg.ID || pc.RunID != st.ID || pc.CandidateSHA != pkg.PendingCandidateSHA ||
		pc.Digest != pkg.PendingDigest || pc.ManualOnly != pkg.PendingManualOnly {
		return rejectManualAction(base, ErrCandidateMismatch, "待验收候选文件与 Engine 记录不一致（package/run/candidate/digest/manualOnly），拒绝合并")
	}
	if sess.RulesDigest == "" || pc.RuleDigest != sess.RulesDigest {
		return rejectManualAction(base, ErrCandidateMismatch, "待验收候选的 RuleDigest 与冻结规则摘要不一致，拒绝合并")
	}
	if !sameOwnsSet(pc.Owns, pkg.Owns) {
		return rejectManualAction(base, ErrCandidateMismatch, "待验收候选的 owns 与工作包当前 owns 不一致，拒绝合并")
	}
	req := PublicationRequest{
		RunID: st.ID, PackageID: pkg.ID,
		CandidateSHA: pc.CandidateSHA, ApprovedSHA: pc.CandidateSHA,
		BaseOID: pc.ReviewedBase, Owns: append([]string(nil), pc.Owns...),
		RuleDigest: pc.RuleDigest, ActionID: cmd.ID,
		MissionDir: st.MissionDir, MissionRef: missionRef,
		Actor: p.Actor, Reason: p.Reason,
	}
	ctx, cancel := context.WithTimeout(context.Background(), manualMergeTimeout)
	defer cancel()
	// 已 published 且状态已 published：只能幂等返回或拒绝，绝不再次 merge。
	if pkg.Status == PkgPublished {
		if mergeSHA, proofOK := e.reconcileManualMerge(ctx, st, pkg, req, pc, pkg.MergeCommit); proofOK {
			// 只做幂等补齐（不触碰 Git、不改已发布字段）：崩溃可能停在 persist 之后、释放写域/事件/feed 之前。
			var warnings []string
			closedSteps, _, _ := e.packageClosableWriterSteps(st, pkg)
			for _, s := range closedSteps {
				e.tryReleaseScope(st, s)
			}
			if evErr := e.appendPublishedMergeEventOnce(st, pkg, cmd.ID, req.CandidateSHA, mergeSHA, MergeModeManual, req.Actor, req.Reason); evErr != nil {
				warnings = append(warnings, "发布状态已存在，但发布审计事件未落盘: "+evErr.Error())
			}
			if feedErr := e.feedMergePublished(st, pkg, mergeSHA, req.CandidateSHA, true); feedErr != nil {
				warnings = append(warnings, feedOutcomeWarning(feedErr))
			}
			return CommandResult{
				Accepted: true, RunID: st.ID, SessionID: st.SessionID, Status: PkgPublished,
				Reason:   fmt.Sprintf("工作包 %s 已发布（真实合并 %s）；幂等返回，不重复合并", pkg.ID, mergeSHA),
				Warnings: warnings,
				Data:     mustJSON(map[string]string{"mergeCommit": mergeSHA, "candidateSha": req.CandidateSHA}),
			}, nil
		}
		return rejectManualAction(base, ErrCandidateMismatch, "工作包 %s 状态已为 published，但无法用真实 Git/待验收审计证明其对应本次待验收候选与合并提交（mergeCommit=%q），拒绝重复合并", pkg.ID, pkg.MergeCommit)
	}
	// blocker（当前已知 gate 失败证据或 durable LastIssues blocker）与 mission 上下文缺失都来自同一共享判据；
	// 同候选后到的 blocker 绝不能被已有 ManualOnly pending 绕过而真实合并。
	gs := e.reviewGateStateFor(st, pkg)
	gate := e.gateProgressFor(st, sess, pkg, gs)
	if enabled, why := mergeActionClaim(st, pkg, gate); !enabled {
		return rejectManualAction(base, nil, "package.merge 当前不可执行：%s", why)
	}
	closedSteps, closedIntents, closedKeys := e.packageClosableWriterSteps(st, pkg)
	peerClosedIntents, peerClosedKeys := e.coMergeClosedAutoScopeIntents(st, pkg, closedIntents)
	// 5. 候选已是 mission 祖先：只接受能证明本动作/已登记 pending 的对账证据，否则 needs-human，绝不重复合并。
	if worktree.IsMergedInto(ctx, repo, pc.CandidateSHA, missionRef) {
		if mergeSHA, proofOK := e.reconcileManualMerge(ctx, st, pkg, req, pc, ""); proofOK {
			return e.completeManualMergeWithPending(pm, st, pkg, req, mergeSHA, closedSteps, cmd.ID)
		}
		return needs(req.CandidateSHA, "",
			fmt.Sprintf("候选提交 %s 已是 mission 祖先，但无法证明该合并由已登记待验收候选/本动作产生（无匹配的 PendingCandidate.Published+MergeCommit 或 worktree 审计），拒绝重复合并；保留 pending 与现场待人工对账", shortSHA(req.CandidateSHA)))
	}
	if pc.Published || pc.MergeCommit != "" {
		return needs(req.CandidateSHA, pc.MergeCommit,
			fmt.Sprintf("待验收记录声称候选 %s 已发布（mergeCommit=%q），但 Git 核验其不是 mission 分支祖先；拒绝再次合并，保留 pending 与现场待人工对账", shortSHA(req.CandidateSHA), pc.MergeCommit))
	}
	// 6. 闭合写域 + 未决写域/StopFacts：未决则 needs-human，不合并并保留 pending 供阻塞解除后重试。
	closedForUnresolved := append(append([]string(nil), closedIntents...), peerClosedIntents...)
	unresolved, facts := e.collectUnresolvedAutoScopes(st, sess, closedForUnresolved)
	if len(unresolved) > 0 {
		return needs(req.CandidateSHA, "",
			fmt.Sprintf("人工合并前存在未决写域/未证实停止屏障（%s）；不合并，保留 pending 与写域现场，待阻塞解除后重试", strings.Join(unresolved, ", ")))
	}
	// 7. 真实 Git 核对写者候选仍是待验收提交且无未提交改动（不能把未审/未提交内容当作已验收候选合并）。
	wt, writer := packageCandidateWriter(st, pkg)
	if wt == "" {
		return needs(req.CandidateSHA, "", "缺少候选写者 worktree，无法核对当前 HEAD/干净度，拒绝人工合并")
	}
	head, herr := gitRevParse(ctx, wt, "HEAD")
	if herr != nil {
		return needs(req.CandidateSHA, "", "无法核验候选写者 worktree HEAD："+herr.Error())
	}
	if head != pc.CandidateSHA {
		return needs(req.CandidateSHA, "",
			fmt.Sprintf("候选提交不一致：写者 worktree HEAD=%s 与待验收候选 %s 不符（可能已有未审新提交），拒绝合并旧候选", head, pc.CandidateSHA))
	}
	dirty, derr := worktree.WorktreeDirty(ctx, wt)
	if derr != nil {
		return needs(req.CandidateSHA, "", "无法检查候选写者 worktree 是否干净："+derr.Error())
	}
	if dirty {
		return needs(req.CandidateSHA, "", "候选写者 worktree 存在未提交改动，不能把未提交内容当作已验收候选合并；请先清理/提交并重新登记待验收")
	}
	branch := ""
	if b, berr := worktree.MemberBranch(st.ID, string(writer)); berr == nil {
		branch = b
	}
	req.Branch, req.MemberWorktree = branch, wt
	req.ClosedWriteIntents, req.ClosedWriteKeys = closedIntents, closedKeys
	req.PeerAutoClosedWriteIntents, req.PeerAutoClosedWriteKeys = peerClosedIntents, peerClosedKeys
	req.UnresolvedScopes, req.StopFacts = unresolved, facts
	// claim 只能检查本地字段；实际 merge 前再真实核对 MissionDir 是可解析 HEAD 的工作树、missionRef 可解析，
	// 避免「摘要已登记、merge enabled，调用时才因 MissionDir 缺失必败」。
	if why := verifyMissionContext(ctx, repo, missionRef, st); why != "" {
		return needs(req.CandidateSHA, "", "mission 上下文不可用，拒绝执行人工合并："+why)
	}
	// 8. PublicationManager.ManualApproveWork：精确 pending 摘要 + 真实 worktree merge（--no-ff），manualMergeTimeout 预算；
	// 预算耗尽/收尾失败由第 9 步独立对账预算按真实 Git 事实收口。
	dec, mergeErr := pm.ManualApproveWork(ctx, ManualWorkRequest{
		PackageID: pkg.ID, CandidateSHA: p.CandidateSHA, ExpectedDigest: p.ExpectedDigest,
		ActionID: cmd.ID, MissionDir: st.MissionDir, MissionRef: missionRef,
		Branch: branch, MemberWorktree: wt,
		UnresolvedScopes: unresolved, StopFacts: facts,
		ClosedWriteIntents: closedIntents, ClosedWriteKeys: closedKeys,
		PeerAutoClosedWriteIntents: peerClosedIntents, PeerAutoClosedWriteKeys: peerClosedKeys,
		Confirmed: true,
	})
	budgetExpired := ctx.Err() == context.DeadlineExceeded
	if mergeErr == nil && dec.Merged && dec.MergeSHA != "" {
		return e.completeManualMergeWithPending(pm, st, pkg, req, dec.MergeSHA, closedSteps, cmd.ID)
	}
	// 9. 真 merge 已产生但收尾/审计/待验收状态更新失败（含主预算在 merge 后收尾阶段耗尽）：
	// 用独立对账预算按 durable pending/worktree 审计与 parents/tree 对账后补记，绝不复用可能已到期的合并 ctx，
	// 也不重复 merge 或假称成功；独立对账仍无法证明才 needs-human。
	reconcileAttempted := dec.MergeSHA != "" || mergeErr != nil
	if reconcileAttempted {
		reconcileCtx, reconcileCancel := context.WithTimeout(context.Background(), manualMergeReconcileTimeout)
		mergeSHA, proofOK := e.reconcileManualMerge(reconcileCtx, st, pkg, req, pc, dec.MergeSHA)
		reconcileCancel()
		if proofOK {
			return e.completeManualMergeWithPending(pm, st, pkg, req, mergeSHA, closedSteps, cmd.ID)
		}
	}
	reason := dec.Reason
	if reason == "" && mergeErr != nil {
		reason = mergeErr.Error()
	}
	if reason == "" {
		reason = "人工确认合并未完成（status=" + dec.Status + "）"
	}
	if mergeErr != nil && !strings.Contains(reason, mergeErr.Error()) {
		reason += "（" + mergeErr.Error() + "）"
	}
	if dec.MergeSHA != "" && !strings.Contains(reason, dec.MergeSHA) {
		reason += "（已产生/疑似 merge commit: " + dec.MergeSHA + "，需人工对账）"
	}
	if manualMergeShouldAppendBudgetWording(budgetExpired, reconcileAttempted, dec) {
		reason += fmt.Sprintf("；人工合并预算 %s 已耗尽，独立对账预算 %s 未能证明真实合并结果；保留现场待对账（不会重复 merge，请按同一动作重试）", manualMergeTimeout, manualMergeReconcileTimeout)
	}
	// 纯拒绝（无 Git 副作用、无需人工处理，如 pending 在调用内被拒绝）：不把状态改成 needs-human，零合并返回 rejected。
	if mergeErr == nil && !dec.Merged && !dec.NeedsHuman && dec.MergeSHA == "" {
		return rejectManualAction(base, ErrCandidateMismatch, "人工确认合并被拒绝（未执行 Git 合并）：%s", reason)
	}
	// 10. 冲突/needs-human/无法证明：标 pkg/run needs-human，保留 pending/写域/Git 现场，不释放写域。
	return needs(req.CandidateSHA, dec.MergeSHA, reason)
}

// manualMergeShouldAppendBudgetWording 决定是否在人工合并失败原因追加“主预算耗尽/独立对账未能证明”文案：
// 仅当主预算确已耗尽、确实执行了第 9 步独立对账（dec.MergeSHA 非空或 mergeErr 非 nil）、且 dec 无冲突证据时。
// mergeHeadExists guard 等未尝试对账的 needs-human 不追加；Raw.Status=="conflict" 或 Conflicts 非空也不追加。
func manualMergeShouldAppendBudgetWording(budgetExpired, reconcileAttempted bool, dec PublicationDecision) bool {
	if !budgetExpired || !reconcileAttempted || len(dec.Conflicts) != 0 {
		return false
	}
	return dec.Raw == nil || dec.Raw.Status != "conflict"
}

// cmdManualApprove 处理 manual.approve（人工复核接管）：只登记 ManualOnly 待验收候选，不合并、不置
// ReviewPassed/不写 ApprovedSHA 自动通过含义。仅 work=manual、候选==ReviewCandidateSHA、ReviewPassed=false、
// 状态 reviewing/needs-human、无当前/durable blocker；人工证据不能绕过真实 Git HEAD/干净度、owns、审计基点、
// AuditDiff、admitPublishScope 与未决写域屏障。真实检查失败 → needs-human 不登记；全部通过 → durable
// ManualOnly pending + ManualEvidenceRecords/CountedAsAutoPass=false + manual-review-evidence 事件 + AwaitingAcceptance。
func (e *Engine) cmdManualApprove(cmd Command) (CommandResult, error) {
	var p ManualApprovePayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false, Status: "rejected", Reason: "manual.approve payload 解析失败: " + err.Error()}, err
	}
	base := CommandResult{Status: "rejected"}
	if strings.TrimSpace(cmd.RunID) == "" {
		return rejectManualAction(base, nil, "manual.approve 必须携带非空 Command.RunID，拒绝回落 active run")
	}
	base.RunID = cmd.RunID
	if p.RunID != "" && p.RunID != cmd.RunID {
		return rejectManualAction(base, ErrCandidateMismatch, "payload.runId=%q 与 Command.RunID=%q 不一致：Command.RunID 才是权威绑定，拒绝", p.RunID, cmd.RunID)
	}
	st := e.runs[cmd.RunID]
	if st == nil {
		return rejectManualAction(base, ErrNotFound, "找不到 run %s，拒绝人工复核放行", cmd.RunID)
	}
	base.SessionID = st.SessionID
	if strings.TrimSpace(p.PackageID) == "" {
		return rejectManualAction(base, nil, "manual.approve 必须携带非空 packageId")
	}
	pkg := st.Packages[p.PackageID]
	if pkg == nil {
		return rejectManualAction(base, ErrNotFound, "找不到 run %s 的工作包 %s，拒绝人工复核放行", st.ID, p.PackageID)
	}
	// P4d-2：该包存在 PendingManualRework 时，旧候选/旧 pending 已失效，禁止人工复核放行（needs-human 亦不可绕过）。
	if why := manualReworkBlocksPackageAction(st, pkg, "人工复核放行"); why != "" {
		return rejectManualAction(base, nil, "%s", why)
	}
	// 证据/确认字段：ReviewedDiff/Confirmed 必须显式 true，Reason/Actor 必须非空；CandidateSHA 必须非空精确绑定。
	if !p.ReviewedDiff {
		return rejectManualAction(base, nil, "manual.approve 必须显式 ReviewedDiff=true（用户已复核候选差异），拒绝")
	}
	if !p.Confirmed {
		return rejectManualAction(base, nil, "manual.approve 必须显式 Confirmed=true（用户二次确认后），拒绝")
	}
	if strings.TrimSpace(p.Reason) == "" {
		return rejectManualAction(base, nil, "manual.approve 必须提供非空 Reason（人工复核理由），拒绝")
	}
	if strings.TrimSpace(p.Actor) == "" {
		return rejectManualAction(base, nil, "manual.approve 必须提供非空 Actor（仅本地审计标签，非安全身份认证），拒绝")
	}
	if strings.TrimSpace(p.CandidateSHA) == "" {
		return rejectManualAction(base, ErrCandidateMismatch, "manual.approve 必须提供非空 candidateSha（精确绑定已核验候选，不能凭当前 HEAD 授权）")
	}
	// 仅 work=manual；work=auto 由引擎自动合并/重放分片收口，P4 不提供人工接管。
	sess := e.sessions[st.SessionID]
	if sess == nil || !sess.Frozen {
		return rejectManualAction(base, nil, "冻结会话缺失或尚未冻结，无法核对 merge.work/规则摘要，拒绝人工复核放行")
	}
	fm, err := frozenRunMerge(st, sess)
	if err != nil {
		return rejectManualAction(base, nil, "冻结 merge 配置无法解析，拒绝人工复核放行: %v", err)
	}
	if fm.Work != MergeModeManual {
		return rejectManualAction(base, nil, "work=auto 由引擎自动合并/重放分片收口，P4 不提供人工覆盖（manual.approve 仅 work=manual）")
	}
	if strings.TrimSpace(sess.RulesDigest) == "" {
		return rejectManualAction(base, nil, "会话缺少冻结规则摘要，无法绑定审阅规则快照，拒绝人工复核放行")
	}
	// 候选必须精确等于 gated review.submit 真实核验并钉住的 ReviewCandidateSHA（空/不符即拒绝，不能凭当前 HEAD）。
	if p.CandidateSHA != pkg.ReviewCandidateSHA {
		return rejectManualAction(base, ErrCandidateMismatch, "传入 candidateSha=%q 与已核验候选 ReviewCandidateSHA=%q 不一致（可能已变更/为空）：不能凭当前 HEAD 或 ApprovedSHA 授权人工放行", p.CandidateSHA, pkg.ReviewCandidateSHA)
	}
	// 状态/ReviewPassed/已有 pending/完整通过/blocker 判据与卡片 claims 共用 approvalActionClaim（handler 只更严）。
	gs := e.reviewGateStateFor(st, pkg)
	gate := e.gateProgressFor(st, sess, pkg, gs)
	if enabled, why := approvalActionClaim(st, pkg, gate); !enabled {
		return rejectManualAction(base, nil, "manual.approve 当前不可执行：%s", why)
	}
	if gate.Known && gate.Complete && gate.Approved {
		return rejectManualAction(base, nil, "已有完整通过的真实分片裁定：应通过 package.merge 确认合并，不能以人工证据替代自动通过")
	}
	if approvalBlockerBlocked(pkg, gate) {
		return rejectManualAction(base, nil, "存在 blocker/失败分片，人工放行不能覆盖（请先打回/修复后重审）")
	}
	// 真实 Git 检查（等价 prepareAutoMergeRequest，但不要求 gate 完整；人工证据只替代分片收齐这一项）。
	repo, missionRef, err := e.validateRunMissionBinding(st)
	if err != nil {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "无法核验规范 mission 绑定，人工放行不能绕过权限/范围检查："+err.Error())
	}
	ctx, cancel := context.WithTimeout(context.Background(), autoMergeTimeout)
	defer cancel()
	if why := verifyMissionContext(ctx, repo, missionRef, st); why != "" {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "mission 上下文不可用，人工放行不能绕过："+why)
	}
	resolved, rerr := gitRevParse(ctx, repo, p.CandidateSHA+"^{commit}")
	if rerr != nil || resolved != p.CandidateSHA {
		cause := rerr
		if cause == nil {
			cause = fmt.Errorf("解析结果 %q 与候选 SHA 不一致", resolved)
		}
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "候选 SHA 不是可解析的精确提交 OID："+cause.Error())
	}
	wt, writer := packageCandidateWriter(st, pkg)
	if wt == "" {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "缺少候选写者 worktree，无法核验 HEAD/干净度，人工放行不能绕过")
	}
	head, herr := gitRevParse(ctx, wt, "HEAD")
	if herr != nil {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "无法核验候选写者 worktree HEAD："+herr.Error())
	}
	if head != p.CandidateSHA {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, fmt.Sprintf("候选提交不一致：写者 worktree HEAD=%s 与已核验候选 ReviewCandidateSHA=%s 不符", head, p.CandidateSHA))
	}
	dirty, derr := worktree.WorktreeDirty(ctx, wt)
	if derr != nil {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "无法检查候选写者 worktree 是否干净："+derr.Error())
	}
	if dirty {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "候选写者 worktree 存在未提交改动，不能把未提交内容当作已审候选人工放行；请先清理/提交后重新审查")
	}
	if len(pkg.Owns) == 0 {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "工作包未声明 owns 写域，无法完成范围/所有权审计，人工放行不能绕过")
	}
	auditBase, aerr := autoAuditBase(ctx, repo, missionRef, p.CandidateSHA)
	if aerr != nil {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "计算候选审计基点失败："+aerr.Error())
	}
	if aerr := worktree.AuditDiff(ctx, repo, auditBase, p.CandidateSHA, pkg.Owns); aerr != nil {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "候选改动范围/所有权审计未通过，人工放行不能绕过："+aerr.Error())
	}
	_, closedIntents, closedKeys := e.packageClosableWriterSteps(st, pkg)
	peerClosedIntents, peerClosedKeys := e.coMergeClosedAutoScopeIntents(st, pkg, closedIntents)
	closedForUnresolved := append(append([]string(nil), closedIntents...), peerClosedIntents...)
	unresolved, facts := e.collectUnresolvedAutoScopes(st, sess, closedForUnresolved)
	if len(unresolved) > 0 {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID,
			fmt.Sprintf("人工放行前存在未决写域/未证实停止屏障（%s）；不登记待验收候选、不合并，保留现场待阻塞解除后重试", strings.Join(unresolved, ", ")))
	}
	now := nowUTC()
	ev := ManualReviewEvidence{Manual: true, ReviewedDiff: true, Confirmed: true, Reason: p.Reason, Actor: p.Actor, At: now}
	// Gate 只传真实已知的 incomplete/非通过状态，绝不传完整 pass 冒充自动通过；ManualEvidence 完整才允许 manualOnly 登记。
	gateSum := GateSummary{}
	if gate.Known {
		gateSum = GateSummary{Complete: gate.Complete, Pass: false, Artifact: p.CandidateSHA}
	}
	branch := ""
	if b, berr := worktree.MemberBranch(st.ID, string(writer)); berr == nil {
		branch = b
	}
	req := PublicationRequest{
		RunID: st.ID, PackageID: pkg.ID,
		CandidateSHA: p.CandidateSHA, ApprovedSHA: p.CandidateSHA,
		BaseOID: auditBase, Owns: append([]string(nil), pkg.Owns...),
		RuleDigest: sess.RulesDigest, ActionID: cmd.ID,
		Branch: branch, MemberWorktree: wt,
		MissionDir: st.MissionDir, MissionRef: missionRef,
		Gate: gateSum, ManualEvidence: &ev,
		ClosedWriteIntents: closedIntents, ClosedWriteKeys: closedKeys,
		PeerAutoClosedWriteIntents: peerClosedIntents, PeerAutoClosedWriteKeys: peerClosedKeys,
		UnresolvedScopes: unresolved, StopFacts: facts,
	}
	pm, perr := e.publicationManagerForRun(st, sess, fm, repo, missionRef)
	if perr != nil {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "人工复核发布管理器初始化失败："+perr.Error())
	}
	// 已 Published 的待验收文件不可被新的人工接管覆盖（可能已有真实 Git 合并，应走 package.merge 对账）。
	if oldPC, ok, oldErr := pm.PendingCandidate(pkg.ID); oldErr != nil {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "读取既有待验收候选文件失败："+oldErr.Error())
	} else if ok && oldPC.Invalidated && oldPC.CandidateSHA == p.CandidateSHA {
		return rejectManualAction(base, ErrCandidateMismatch, "工作包 %s 的待验收候选已在人工打回中失效（原因：%s）：拒绝以人工复核放行覆盖/复活失效记录", pkg.ID, oldPC.InvalidatedReason)
	} else if ok && oldPC.Published {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID,
			fmt.Sprintf("既有待验收文件已标记 Published（mergeCommit=%q），拒绝用新的人工接管覆盖；请走 package.merge 对账既有真实合并", oldPC.MergeCommit))
	}
	if dec := pm.admitPublishScope(req); !dec.Allowed {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "人工放行不能越过未闭合写域/权限屏障："+strings.Join(dec.Reasons, "; "))
	}
	dec, pubErr := pm.PublishWork(ctx, req)
	if pubErr != nil || dec.Status != PublishPending || dec.Pending == nil || !dec.Pending.ManualOnly ||
		dec.Pending.CandidateSHA != p.CandidateSHA || dec.Pending.Digest == "" {
		reason := "人工复核待验收登记未成功："
		switch {
		case pubErr != nil:
			reason += pubErr.Error()
		case dec.Merged || dec.MergeSHA != "":
			reason += fmt.Sprintf("work=manual 登记意外返回合并结果（status=%s mergeCommit=%s），拒绝继续/不冒充人工待验收", dec.Status, dec.MergeSHA)
		default:
			reason += dec.Reason + "（status=" + dec.Status + "）"
		}
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, reason)
	}
	pc := dec.Pending
	// 人工证据审计事件先于 Engine 状态提交；失败则不登记 AwaitingAcceptance（pending 文件未在 Engine 摘要中，merge 不可用）。
	if err := e.appendManualEvidenceEventOnce(st, pkg, cmd.ID, p.CandidateSHA, pc.Digest, ev); err != nil {
		return e.manualApproveNeedsHumanResult(st, pkg, p.CandidateSHA, cmd.ID, "人工复核证据审计事件写入失败，未登记 Engine 待验收状态："+err.Error())
	}
	oldPkg := *pkg
	oldRunNeeds, oldRunReason := st.NeedsHuman, st.Reason
	oldRecs := len(st.ManualEvidenceRecords)
	pkg.PendingDigest = pc.Digest
	pkg.PendingCandidateSHA = pc.CandidateSHA
	pkg.PendingManualOnly = true
	pkg.Status = PkgAwaitingAcceptance
	pkg.ReviewPassed = false
	pkg.ApprovedSHA = ""
	pkg.Reason = "人工复核接管已登记 ManualOnly 待验收候选（candidate " + shortSHA(pc.CandidateSHA) +
		"，pendingDigest " + shortSHA(pc.Digest) + "）：不计入自动审查通过，ReviewPassed 保持 false，等待 package.merge 确认合并"
	if pkg.AutoBlockedReason != "" && st.NeedsHuman && st.Reason == pkg.AutoBlockedReason {
		st.NeedsHuman = false
		st.Reason = ""
	}
	pkg.AutoBlockedReason = ""
	st.ManualEvidenceRecords = append(st.ManualEvidenceRecords, ManualEvidenceRecord{
		PackageID: pkg.ID, CandidateSHA: p.CandidateSHA, Evidence: ev, CountedAsAutoPass: false,
	})
	if perr := e.persistRun(st.ID); perr != nil {
		*pkg = oldPkg
		st.NeedsHuman, st.Reason = oldRunNeeds, oldRunReason
		st.ManualEvidenceRecords = st.ManualEvidenceRecords[:oldRecs]
		st.State = deriveRunState(st)
		res := CommandResult{RunID: st.ID, SessionID: st.SessionID, Status: "persist-failed"}
		return rejectManualAction(res, perr, "人工复核证据已写审计事件，但持久化 run %s 待验收状态失败；已回滚内存（候选仍可复核，pending 文件可由同/新动作幂等重登记）: %v", st.ID, perr)
	}
	return CommandResult{
		Accepted: true, RunID: st.ID, SessionID: st.SessionID, Status: PkgAwaitingAcceptance, Reason: pkg.Reason,
		Data: mustJSON(map[string]string{"packageId": pkg.ID, "candidateSha": p.CandidateSHA, "pendingDigest": pc.Digest}),
	}, nil
}
