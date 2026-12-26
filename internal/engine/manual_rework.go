package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"coagents/internal/store"
	"coagents/internal/worktree"
)

// ManualReworkPayload 是 manual.rework（人工打回）的显式确认载荷（P4d-2）：只包含用户意图与被授权的精确绑定值。
// 候选/在飞步骤/写域/停止证据/写者 worktree 全部由 Engine 从冻结会话、RunState 与真实 Git 推导，绝不信任调用方其它字段。
// Client 发送 6 键 {runId,packageId,candidateSha,confirmed:true,reason,actor}；Command.RunID 是权威绑定且必须非空，
// payload.RunID 非空时必须等于 Command.RunID（空则允许，兼容不带 runId 的调用方）。
type ManualReworkPayload struct {
	RunID        string `json:"runId,omitempty"`
	PackageID    string `json:"packageId"`
	CandidateSHA string `json:"candidateSha"`
	Confirmed    bool   `json:"confirmed"`
	Reason       string `json:"reason"`
	Actor        string `json:"actor"`
}

// PendingManualRework.Status 取值（单 run 至多一个 PendingManualRework）：
//   - waiting-stop-evidence：已受理，已取消（或正等待取消）该包在飞步骤；停证/Scope 未 Settled，绝不建 Writer；
//   - resume-queued：停证已齐，已创建 StepKindResume 但 canAdmit 暂未准入（如同成员其它包在飞/写域冲突），等待调度；
//   - rework-dispatched：StepKindResume 已创建并启动（或正在运行），等待续改完成；
//   - needs-human：停止证据/写域屏障不满足（Abandoned/Unknown/Interrupted/墓碑未收口/成员锁/启动失败），
//     保留墓碑与现场，绝不 resume 旧写者；可由同包同候选的新动作在人工处理后重试。
const (
	manualReworkStatusWaiting      = "waiting-stop-evidence"
	manualReworkStatusResumeQueued = "resume-queued"
	manualReworkStatusDispatched   = "rework-dispatched"
	manualReworkStatusNeedsHuman   = "needs-human"
)

func manualReworkActionKey(actionID string) string {
	sum := sha256.Sum256([]byte(actionID))
	return hex.EncodeToString(sum[:8])
}

// manualReworkResumeStepID 是人工打回续改步骤的稳定 ID（按 ActionID 摘要，不依赖重启后未恢复的 e.seq）：
// 同一 ActionID 只可能对应一个续改步骤，跨重启对账可据此发现已有步骤、绝不重复创建。
func manualReworkResumeStepID(pkgID, actionID string) string {
	return "manual-rework-" + pkgID + "-" + manualReworkActionKey(actionID)
}

func appendUniqueString(list []string, s string) []string {
	if s == "" {
		return list
	}
	for _, x := range list {
		if x == s {
			return list
		}
	}
	return append(list, s)
}

// manualReworkInFlightSteps 返回该工作包仍在飞（queued/running/cancelling）的步骤，按 StepOrder 排序。
// 只取消 WorkPackageID==pkg.ID 的步骤：同成员其它包/不相关步骤绝不误取消，由 canAdmit 的成员/写域互斥等待。
func manualReworkInFlightSteps(st *RunState, pkg *PackageState) []*Step {
	var out []*Step
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil || s.WorkPackageID != pkg.ID {
			continue
		}
		if s.Status == StepQueued || s.Status == StepRunning || s.Status == StepCancelling {
			out = append(out, s)
		}
	}
	return out
}

// manualReworkEvidenceSteps 返回该包必须用 StopFacts/Scope Settled 证明「已停止」的步骤：
// 曾请求取消、终态为 cancelled/abandoned/interrupted，或曾记录在 PendingManualRework.CancelledStepIDs 中。
// 正常完成（done）的写者不在此列：它们按 P4c packageClosableWriterSteps 的闭合判据交接写域。
func manualReworkEvidenceSteps(st *RunState, pkg *PackageState, cancelledIDs []string) []*Step {
	inCancelled := make(map[string]bool, len(cancelledIDs))
	for _, id := range cancelledIDs {
		inCancelled[id] = true
	}
	var out []*Step
	seen := make(map[string]bool)
	add := func(s *Step) {
		if s == nil || s.WorkPackageID != pkg.ID || seen[s.ID] {
			return
		}
		seen[s.ID] = true
		out = append(out, s)
	}
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil || s.WorkPackageID != pkg.ID {
			continue
		}
		if s.CancelRequested || s.Status == StepCancelled || s.Status == StepAbandoned || s.Status == StepInterrupted || inCancelled[s.ID] {
			add(s)
		}
	}
	for _, id := range cancelledIDs {
		add(st.Steps[id])
	}
	return out
}

// manualReworkAuthorizedCandidate 返回可被人工打回的已核验候选（只读内存，不执行 Git）：
// ReviewCandidateSHA / PendingCandidateSHA / ApprovedSHA（以及同一包的 PendingManualRework.CandidateSHA）
// 所有非空值必须完全一致；全空或字段冲突一律不可信，拒绝人工打回（绝不凭 payload 或当前 HEAD 授权）。
func manualReworkAuthorizedCandidate(st *RunState, pkg *PackageState) (string, string) {
	if pkg == nil {
		return "", "工作包状态缺失，无法核验候选"
	}
	cand := ""
	pendingCand := ""
	if st != nil && st.PendingManualRework != nil && st.PendingManualRework.PackageID == pkg.ID {
		pendingCand = st.PendingManualRework.CandidateSHA
	}
	for _, f := range []struct{ name, val string }{
		{"ReviewCandidateSHA", pkg.ReviewCandidateSHA},
		{"PendingCandidateSHA", pkg.PendingCandidateSHA},
		{"ApprovedSHA", pkg.ApprovedSHA},
		{"PendingManualRework.CandidateSHA", pendingCand},
	} {
		if f.val == "" {
			continue
		}
		if cand == "" {
			cand = f.val
			continue
		}
		if f.val != cand {
			return "", fmt.Sprintf("已核验候选字段不一致（ReviewCandidateSHA=%q PendingCandidateSHA=%q ApprovedSHA=%q PendingManualRework.CandidateSHA=%q）：不能凭任一字段或当前 HEAD 人工打回",
				pkg.ReviewCandidateSHA, pkg.PendingCandidateSHA, pkg.ApprovedSHA, pendingCand)
		}
	}
	if cand == "" {
		return "", "没有已核验的候选（ReviewCandidateSHA/PendingCandidateSHA/ApprovedSHA 均为空），不能凭 payload 或当前 HEAD 人工打回"
	}
	if !isHexGitOID(cand) {
		return "", fmt.Sprintf("已核验候选 %q 不是合法 commit OID，拒绝人工打回", cand)
	}
	return cand, ""
}

// manualReworkClearsRunNeedsHuman 报告当前 run 级 needs-human 是否正是本包导致（原因与包/自动阻断原因一致）。
// 仅匹配本包原因时才清理，避免误清其它包/其它失败留下的 needs-human。
func manualReworkClearsRunNeedsHuman(st *RunState, pkg *PackageState) bool {
	if st == nil || pkg == nil || !st.NeedsHuman {
		return false
	}
	r := strings.TrimSpace(st.Reason)
	if r == "" {
		return false
	}
	if pkg.AutoBlockedReason != "" && r == pkg.AutoBlockedReason {
		return true
	}
	// 重启后由 DisableAutoResumeQueued / interrupted 归约写入的 run 级原因（通用文案）与本包原因（含包 ID）同源时，
	// 人工打回接管该包后清理，避免陈旧 run.NeedsHuman 阻断后续重试/审阅；其它原因一律保留。
	if strings.HasPrefix(r, "重启后禁用自动恢复排队步骤") && strings.HasPrefix(strings.TrimSpace(pkg.Reason), "重启后禁用自动恢复排队步骤") &&
		strings.Contains(pkg.Reason, pkg.ID) {
		return true
	}
	// 普通步骤失败分支（delivery.go）把 run 原因写成 "步骤执行失败: "+pkg.Reason（pkg.Reason=真实错误、未设 AutoBlockedReason）：
	// 这同样是「本包导致的 run needs-human」，人工打回接管后应清理；其它前缀/无关原因一律保留。
	if pkg.Reason != "" && (r == pkg.Reason || r == "步骤执行失败: "+pkg.Reason) {
		return true
	}
	return false
}

// manualReworkPendingFor 返回与 pkg 同包的 PendingManualRework（无则 nil）：只用于同包卡片展示/恢复判断。
func manualReworkPendingFor(st *RunState, pkg *PackageState) *PendingManualRework {
	if st == nil || pkg == nil || st.PendingManualRework == nil || st.PendingManualRework.PackageID != pkg.ID {
		return nil
	}
	return st.PendingManualRework
}

// manualReworkNeedsHumanLocalBarrier 只读 PackageState/Step/Abandonment，报告同包 needs-human 待办中「本地已知不可逆、
// 新动作重试必然再次回 needs-human」的屏障（空表示本地未发现硬障碍，仍由 handler 完整重验真实 Git/停证/Scope）：
//   - 该包任一步骤存在放弃等待决定（Abandonment）或已 StepAbandoned：Abandoned 不是停止证明，绝不 resume；
//   - 该包任一步骤重启中断且 StartedAt 非零：曾启动的 interrupted 停止未证实，绝不 resume（queued 从未启动的
//     interrupted（StartedAt=0）不在此列，属可恢复 needs-human）；
//   - 已取消/待证步骤曾启动且 WriteState != none：写状态非 none 不能证明未写入/无新 HEAD，绝不 resume；
//     launch-failed 收口的 StepNeedsHuman/WriteNone 不在证据步骤内，仍可恢复。
//
// 成员锁/候选不一致/已发布/mission 上下文等其它本地判据仍由 manualReworkClaim 下方统一检查。
func manualReworkNeedsHumanLocalBarrier(st *RunState, pkg *PackageState, p *PendingManualRework) string {
	if st == nil || pkg == nil {
		return ""
	}
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil || s.WorkPackageID != pkg.ID {
			continue
		}
		if ab := latestAbandonmentForStep(st, s); ab != nil {
			return fmt.Sprintf("步骤 %s 存在放弃等待决定（Abandonment：%s，actor=%s）；用户放弃等待不是停止证明，绝不 resume，需先处理停止证据/写域屏障", s.ID, ab.Reason, ab.Actor)
		}
		if s.Status == StepAbandoned {
			return fmt.Sprintf("步骤 %s 已 Abandoned（用户放弃等待）；Abandoned 不是停止证明，绝不 resume，需先处理停止证据/写域屏障", s.ID)
		}
		if s.Status == StepInterrupted && !s.StartedAt.IsZero() {
			return fmt.Sprintf("步骤 %s 因重启/恢复为 interrupted 且曾启动，停止未证实，绝不 resume，需先处理停止证据/写域屏障", s.ID)
		}
	}
	var cancelledIDs []string
	if p != nil {
		cancelledIDs = p.CancelledStepIDs
	}
	for _, s := range manualReworkEvidenceSteps(st, pkg, cancelledIDs) {
		if s == nil || s.StartedAt.IsZero() {
			continue
		}
		if s.WriteState != WriteNone {
			return fmt.Sprintf("步骤 %s 已取消/待证但写入状态为 %q（非 none），不能证明未发生写入/新 HEAD，绝不 resume，需先人工核实写域与现场", s.ID, writeStateFact(s))
		}
	}
	return ""
}

// clearManualReworkPendingBindings 在受理人工打回时让旧 Engine pending 摘要立即失效（P4c 的 Re viewCandidate/
// ApprovedSHA 先保留用于卡片如实展示人工打回对象，直到真正派发续改步骤时再由 invalidateReviewCandidateForManualRework 清除）。
func clearManualReworkPendingBindings(pkg *PackageState) {
	pkg.PendingDigest = ""
	pkg.PendingCandidateSHA = ""
	pkg.PendingManualOnly = false
	pkg.RetryableRework = false
	pkg.AutoBlockedReason = ""
}

// invalidateReviewCandidateForManualRework 在人工打回真正派发续改步骤时清掉旧候选的全部审阅/待验收绑定：
// 旧 PendingCandidate 文件已在受理时标记 Invalidated；这里清 Engine Pending*、ReviewCandidateSHA、ReviewPassed、
// ApprovedSHA、LastIssues 与内存 ReviewGate。续改完成走 finishStep default → PkgAwaitingReview，只由真实新审阅决定。
func (e *Engine) invalidateReviewCandidateForManualRework(st *RunState, pkg *PackageState) {
	if pkg == nil {
		return
	}
	pkg.ReviewCandidateSHA = ""
	pkg.LastIssues = nil
	pkg.ReviewPassed = false
	pkg.ApprovedSHA = ""
	pkg.PendingDigest = ""
	pkg.PendingCandidateSHA = ""
	pkg.PendingManualOnly = false
	pkg.AutoBlockedReason = ""
	pkg.RetryableRework = false
	if e.reviewGates != nil {
		delete(e.reviewGates, reviewGateKey(st.ID, pkg.ID))
	}
}

// manualReworkPersist 持久化 run；失败只作为告警返回（状态已在内存，handleCommand/loop 仍会再次持久化）。
func (e *Engine) manualReworkPersist(st *RunState) (warnings []string) {
	if err := e.persistRun(st.ID); err != nil {
		return []string{"人工打回状态持久化失败: " + err.Error()}
	}
	return nil
}

// appendManualReworkEventOnce 追加唯一 manual-rework 审计事件：按 actionId+packageId+candidateSha+status 去重，
// 使命令重放/事件重入/重启补查不会重复写同一事实。Data 记录 ActionID/候选/人工原文/actor/取消步骤/续改步骤/
// consumesAutoRound=false（绝不冒充自动审查或自动打回轮次）。
func (e *Engine) appendManualReworkEventOnce(st *RunState, pkg *PackageState, p *PendingManualRework, status, body string) error {
	js, err := e.st.ReadEvents(st.ID)
	if err != nil {
		return fmt.Errorf("读取 run 审计事件失败: %w", err)
	}
	for _, rec := range js.Records {
		if rec.Kind != "manual-rework" {
			continue
		}
		var data map[string]any
		if json.Unmarshal(rec.Data, &data) != nil {
			continue
		}
		if data["actionId"] == p.ActionID && data["packageId"] == p.PackageID &&
			data["candidateSha"] == p.CandidateSHA && data["status"] == status {
			return nil
		}
	}
	data := map[string]any{
		"actionId": p.ActionID, "packageId": p.PackageID, "candidateSha": p.CandidateSHA,
		"status": status, "mode": MergeModeManual, "actor": p.Actor, "reason": p.Reason,
		"cancelledStepIds": append([]string(nil), p.CancelledStepIDs...),
		"resumeStepId":     p.ResumeStepID, "detail": p.Detail, "consumesAutoRound": false,
	}
	if pkg != nil {
		data["reworkRounds"] = pkg.ReworkRounds
	}
	_, aerr := e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "manual-rework", MemberID: func() string {
			if pkg != nil {
				return string(pkg.Assignee)
			}
			return ""
		}(), Body: body, Data: mustJSON(data),
	})
	if aerr != nil {
		return fmt.Errorf("追加人工打回审计事件失败: %w", aerr)
	}
	return nil
}

// feedManualRework 以 system 作者写人工打回的真实状态变化（等待/派发/需人工）；确定性 ID 使重入幂等。
func (e *Engine) feedManualRework(st *RunState, pkg *PackageState, p *PendingManualRework, status, stepID string) error {
	if pkg == nil {
		return nil
	}
	var body, key string
	switch status {
	case manualReworkStatusWaiting:
		key = "waiting"
		ids := strings.Join(p.CancelledStepIDs, ", ")
		if ids == "" {
			ids = "无"
		}
		body = fmt.Sprintf("工作包 %s 人工打回已受理（候选 %s，原因：%s）：已请求取消在飞步骤 [%s]，等待 StopFacts/Scope Settled；证毕前不创建续改写者，不消耗自动打回轮次",
			pkg.ID, shortSHA(p.CandidateSHA), p.Reason, ids)
	case manualReworkStatusDispatched:
		key = "dispatched"
		queueNote := ""
		if s := st.Steps[p.ResumeStepID]; s != nil && s.Status == StepQueued {
			queueNote = "（已入队，等待准入）"
		}
		body = fmt.Sprintf("工作包 %s 已按人工打回派发原会话续改步骤 %s%s（成员 %s，同 worktree/后端会话，不消耗自动打回轮次）；人工原因：%s",
			pkg.ID, p.ResumeStepID, queueNote, pkg.Assignee, p.Reason)
	default:
		key = "needs-human"
		body = fmt.Sprintf("工作包 %s 人工打回需人工处理：%s", pkg.ID, p.Detail)
	}
	refs := feedRefs(firstNonEmpty(stepID, packageFeedStepRef(st, pkg)), "detail:"+st.ID)
	m := FeedProjector{}.System(st.ID, "manual-rework-"+key, body, refs)
	id := "feed-system-manual-rework-" + key + "-" + pkg.ID + "-" + manualReworkActionKey(p.ActionID)
	if status == manualReworkStatusNeedsHuman {
		id += "-" + feedFactHash(p.Detail)
	}
	m = feedMessageWithID(m, id)
	return e.appendFeedMessage(st, m, string(pkg.Assignee))
}

// manualReworkAudit 在业务状态已持久化后写审计事件与 feed；两者失败只作为 Warnings 返回，不伪造成功也不回滚状态。
func (e *Engine) manualReworkAudit(st *RunState, pkg *PackageState, p *PendingManualRework, status, stepID string) (warnings []string) {
	body := p.Detail
	if body == "" {
		body = p.Reason
	}
	if err := e.appendManualReworkEventOnce(st, pkg, p, status, body); err != nil {
		warnings = append(warnings, "人工打回审计事件未写入: "+err.Error())
	}
	if err := e.feedManualRework(st, pkg, p, status, stepID); err != nil {
		warnings = append(warnings, feedOutcomeWarning(err))
	}
	return warnings
}

// markManualReworkNeedsHuman 把人工打回如实归约为 needs-human：PendingManualRework.Status=needs-human、保留 Detail，
// pkg/run needs-human 写真实原因，保留墓碑/写域/成员锁与现场，绝不创建 Writer。返回事件/feed 告警。
func (e *Engine) markManualReworkNeedsHuman(st *RunState, pkg *PackageState, p *PendingManualRework, detail string) (warnings []string) {
	if st == nil || p == nil {
		return nil
	}
	p.Status = manualReworkStatusNeedsHuman
	p.Detail = detail
	p.UpdatedAt = nowUTC()
	if pkg != nil {
		pkg.Status = PkgNeedsHuman
		pkg.Reason = "人工打回无法继续：" + detail
		pkg.AutoBlockedReason = pkg.Reason
		st.NeedsHuman = true
		st.Reason = pkg.Reason
	} else {
		st.NeedsHuman = true
		st.Reason = "人工打回无法继续：" + detail
	}
	warnings = append(warnings, e.manualReworkPersist(st)...)
	warnings = append(warnings, e.manualReworkAudit(st, pkg, p, manualReworkStatusNeedsHuman, "")...)
	return warnings
}

// ---------------------------------------------------------------------------
// 停止证据与写域交接核验
// ---------------------------------------------------------------------------

func stopProofDetail(sd StopDecision) string {
	parts := append([]string{}, sd.Missing...)
	parts = append(parts, sd.Reasons...)
	if len(parts) == 0 {
		return "未知"
	}
	return strings.Join(parts, "; ")
}

// evaluateManualReworkStop 严格判定人工打回能否进入 resume：
//   - 仍有该包在飞步骤（queued/running/cancelling）→ waiting（等待 runner 终结事件与停证回流）；
//   - 一旦无在飞：每个取消相关步骤必须已 Cancelled、WriteState==none、Step.StopFacts 完整 Stopped、无 Unknown/Abandoned；
//     有写域墓碑时必须收口为 Settled（Phase=Settled、EvaluateStopProof.Stopped、unreleasedWriteKeys==0、
//     无 UnknownWrite/UnknownKinds/UnknownScopes），可收口时调用唯一的 EvaluateAndSettle；不能收口即 needs-human，
//     绝不死等/绝不把 Abandoned、Interrupted、Unknown 或用户放弃等待当作停止；
//   - 成员存在未证实停止锁 → needs-human。
func (e *Engine) evaluateManualReworkStop(st *RunState, sess *SessionState, pkg *PackageState, p *PendingManualRework) (state string, detail string) {
	inflight := manualReworkInFlightSteps(st, pkg)
	if len(inflight) > 0 {
		ids := make([]string, 0, len(inflight))
		for _, s := range inflight {
			ids = append(ids, s.ID+"("+s.Status+")")
		}
		return manualReworkStatusWaiting, "目标步骤仍在飞：" + strings.Join(ids, ", ") + "；等待取消与停止证据"
	}
	// 该包任何步骤存在放弃等待决定：Abandoned 永远不是停止证明，保留墓碑/现场，绝不 resume。
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil || s.WorkPackageID != pkg.ID {
			continue
		}
		if ab := latestAbandonmentForStep(st, s); ab != nil {
			return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 存在放弃等待决定（Abandonment：%s，actor=%s）；用户放弃等待不是停止证明，绝不 resume，保留墓碑/现场与成员锁", s.ID, ab.Reason, ab.Actor)
		}
	}
	for _, s := range manualReworkEvidenceSteps(st, pkg, p.CancelledStepIDs) {
		switch s.Status {
		case StepCancelled:
			if s.StartedAt.IsZero() && s.WriteState == WriteNone {
				// queued 取消：从未启动、无 Runner/无写域墓碑，不产生副作用，无需停证（与 cmdCancelStep 一致）。
				continue
			}
			if s.WriteState != WriteNone {
				return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 已取消但写入状态为 %q（非 none），不能证明未发生写入/新 HEAD，绝不 resume", s.ID, writeStateFact(s))
			}
			if s.StopFacts == nil {
				return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 已取消但没有持久化 StopFacts，停止未证实，绝不 resume（保留墓碑/成员锁）", s.ID)
			}
			if sd := EvaluateStopProof(*s.StopFacts); !sd.Stopped {
				return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 的 StopFacts 未满足完整停止证明（%s），绝不 resume", s.ID, stopProofDetail(sd))
			}
			ts, ok, terr := e.scopes.Tombstone(scopeIntentID(s))
			if terr != nil {
				return manualReworkStatusNeedsHuman, fmt.Sprintf("读取步骤 %s 写域墓碑失败：%v；停止未证实，绝不 resume", s.ID, terr)
			}
			if !ok {
				continue // 无写域墓碑（完整空写集）：步骤级 StopFacts 已完整证明
			}
			if ts.Phase == ScopePhaseAbandoned {
				return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 的写域预留已 Abandoned（用户放弃等待：%s）；Abandoned 不是停止证明，绝不 resume，保留墓碑", s.ID, ts.AbandonReason)
			}
			if ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
				return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 的写域墓碑仍有 Unknown 屏障（UnknownWrite=%v UnknownKinds=%v UnknownScopes=%v），绝不 resume", s.ID, ts.UnknownWrite, ts.UnknownKinds, ts.UnknownScopes)
			}
			if ts.Phase != ScopePhaseSettled {
				// 无在飞但墓碑未 Settled：仅当停证与释放证据已齐时可调用唯一入口 EvaluateAndSettle 收口；否则 needs-human，不死等。
				tsd := EvaluateStopProof(ts.StopFacts)
				unreleased := unreleasedWriteKeys(ts)
				// 共享预留的普通取消路径：取消时 PendingManualRework 尚未建立，I-1 守卫保留初始写者写键；
				// 人工打回建立后若停证完整，可在此显式释放——但必须先过与 handover barrier 相同的
				// “所有共享写者均可闭合”预检（M-1），不得无条件释放未经证实的续改写者写键。
				if ts.HasStopFacts && tsd.Stopped && len(unreleased) > 0 &&
					e.scopeIntentSharedWithWriter(st, s) && e.sharedScopeReleaseAllowed(st, s) {
					closedSteps, _, _ := e.packageClosableWriterSteps(st, pkg)
					if why := e.sharedWriterHandoverConflict(st, pkg, closedSteps, []string{scopeIntentID(s)}); why != "" {
						return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 共享写域无法交接：%s", s.ID, why)
					}
					e.tryReleaseScope(st, s)
					ts, ok, terr = e.scopes.Tombstone(scopeIntentID(s))
					if terr != nil || !ok {
						return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 释放共享写域后重读墓碑失败（ok=%v）：%v；绝不 resume", s.ID, ok, terr)
					}
					unreleased = unreleasedWriteKeys(ts)
				}
				if !ts.HasStopFacts || !tsd.Stopped || len(unreleased) > 0 {
					return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 已终结但写域墓碑未 Settled 且不满足收口条件（phase=%s hasStopFacts=%v unreleased=%d missing=%s）；不无限等待，标 needs-human 并保留墓碑", s.ID, ts.Phase, ts.HasStopFacts, len(unreleased), stopProofDetail(tsd))
				}
				if _, serr := e.scopes.EvaluateAndSettle(scopeIntentID(s)); serr != nil {
					return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 写域收口 Settled 失败：%v；保留墓碑，绝不 resume", s.ID, serr)
				}
				ts, ok, terr = e.scopes.Tombstone(scopeIntentID(s))
				if terr != nil || !ok || ts.Phase != ScopePhaseSettled || !EvaluateStopProof(ts.StopFacts).Stopped ||
					len(unreleasedWriteKeys(ts)) > 0 || ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
					return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 写域墓碑仍未收口为 Settled（phase=%s）；绝不 resume", s.ID, ts.Phase)
				}
			}
		case StepAbandoned:
			return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 已 Abandoned（用户放弃等待），Abandoned 不是停止证明，绝不 resume，保留墓碑/成员锁", s.ID)
		case StepInterrupted:
			if s.StartedAt.IsZero() {
				// 从未启动的步骤（例如 DisableAutoResumeQueued 把排队步骤转为 interrupted）没有 Runner/写域预留/
				// 副作用，不是「停止未证实」的在飞写者；不阻断续改，也不自动重跑该历史步骤（保留其 interrupted 记录）。
				continue
			}
			return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 因重启/恢复为 interrupted，停止未证实；不自动 resume，保留墓碑/成员锁", s.ID)
		default:
			return manualReworkStatusNeedsHuman, fmt.Sprintf("步骤 %s 当前状态为 %s，不是已证实停止的取消；不能当作停止证明，绝不 resume", s.ID, s.Status)
		}
	}
	if sess != nil {
		if mb, ok := sess.Bindings[string(pkg.Assignee)]; ok && mb.Locked {
			return manualReworkStatusNeedsHuman, fmt.Sprintf("成员 %s 存在未证实停止锁（步骤 %s：%s）；绝不 resume", pkg.Assignee, mb.LockedStepID, mb.LockReason)
		}
	}
	return "ready", ""
}

// manualReworkHandoverBarrier 在停止证据通过后核对「写域交接」是否安全：
//   - 先按 P4c packageClosableWriterSteps（本包已完成、未取消、写状态已证实、写键全在 owns/outbox 白名单内）
//     取得可闭合写者，并逐键释放其未释放写键（不置 Settled：这些写者未经取消停证，只是交接给同成员续改）；
//   - 之后该包所有步骤的写域墓碑必须无 Abandoned/Cancelling/Unknown 且无未释放写键（Settled 或写键已全释放），
//     否则写域不闭合/越界（如 audit 失败、WriteUnknown 写者），标 needs-human 交人，不绕过 P4c 写域安全判据。
func (e *Engine) manualReworkHandoverBarrier(st *RunState, pkg *PackageState) string {
	closedSteps, _, _ := e.packageClosableWriterSteps(st, pkg)
	// 继承共享预留后，一个可闭合写者与一个未经可闭合判据的写者可能共用同一 IntentID；
	// 若只按 closedSteps 释放共享 Intent，WriteUnknown/越界的续改写者会被一并“洗白”而绕过
	// P4c 保守阻断。释放前要求：凡与可闭合写者共享 IntentID 的其它非只读、未取消写者，也必须可闭合。
	closableIntents := make([]string, 0, len(closedSteps))
	for _, s := range closedSteps {
		closableIntents = append(closableIntents, scopeIntentID(s))
	}
	if why := e.sharedWriterHandoverConflict(st, pkg, closedSteps, closableIntents); why != "" {
		return why
	}
	for _, s := range closedSteps {
		e.tryReleaseScope(st, s)
	}
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil || s.WorkPackageID != pkg.ID {
			continue
		}
		ts, ok, terr := e.scopes.Tombstone(scopeIntentID(s))
		if terr != nil {
			return fmt.Sprintf("读取步骤 %s 写域墓碑失败：%v；无法完成写域交接，绝不 resume", s.ID, terr)
		}
		if !ok {
			continue
		}
		if ts.Phase == ScopePhaseSettled {
			continue
		}
		if ts.Phase == ScopePhaseAbandoned {
			return fmt.Sprintf("步骤 %s 的写域预留已 Abandoned，不能作为可交接写域，绝不 resume", s.ID)
		}
		if ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
			return fmt.Sprintf("步骤 %s 的写域墓碑仍有 Unknown 屏障（UnknownWrite=%v UnknownKinds=%v UnknownScopes=%v），无法交接给人工打回续写", s.ID, ts.UnknownWrite, ts.UnknownKinds, ts.UnknownScopes)
		}
		if ts.Phase == ScopePhaseCancelling {
			return fmt.Sprintf("步骤 %s 的写域墓碑仍为 Cancelling 未收口为 Settled，不无限等待，绝不 resume", s.ID)
		}
		if unrel := unreleasedWriteKeys(ts); len(unrel) > 0 {
			return fmt.Sprintf("步骤 %s（status=%s, writeState=%s）的写域有未释放写键 %v，且不在本包 owns/outbox 闭合范围或写状态未证实，无法交接给人工打回续写", s.ID, s.Status, writeStateFact(s), unrel)
		}
	}
	return ""
}

// sharedWriterHandoverConflict 检查与 targetIntents（可闭合/待收口的共享预留）共用 IntentID 的其它
// 非只读、未取消写者是否都在 closedSteps 中。共享 Intent 一旦释放，其所有写键都会一并放开；因此
// 不允许 WriteUnknown、非 Done 失败写者或写键越界写者借共享初始写者预留被释放而绕过保守判据。
func (e *Engine) sharedWriterHandoverConflict(st *RunState, pkg *PackageState, closedSteps []*Step, targetIntents []string) string {
	target := make(map[string]bool, len(targetIntents))
	for _, id := range targetIntents {
		if id != "" {
			target[id] = true
		}
	}
	if len(target) == 0 {
		return ""
	}
	closed := make(map[string]bool, len(closedSteps))
	for _, s := range closedSteps {
		closed[s.ID] = true
	}
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil || s.WorkPackageID != pkg.ID || s.ReadOnly || s.CancelRequested || closed[s.ID] {
			continue
		}
		if !target[scopeIntentID(s)] || e.sharedWriterStepStructurallyClosable(st, pkg, s) {
			continue
		}
		return fmt.Sprintf("步骤 %s（status=%s, writeState=%s）与可闭合/待收口写者共享写域预留 %s，但未通过可闭合判据（写状态未证实或写键越界）；不能因共享预留被一并释放而交人工打回续写", s.ID, s.Status, writeStateFact(s), scopeIntentID(s))
	}
	return ""
}

// sharedWriterStepStructurallyClosable 判断共享 Intent 的某个非取消写者本身是否满足 P4c 可闭合判据
// （Done、写状态 Written/None、非只读、非 Unknown、写键全在 owns/outbox）。不要求 ts 已非 Cancelling：
// 普通取消共享续改后目标 tombstone 正处于 Cancelling；调用方（evaluate 分支）已先验证其完整停证，
// 随后会释放并 EvaluateAndSettle。其它 Cancelling/Abandoned/未证实者由外围 barrier/停证检查拒绝。
func (e *Engine) sharedWriterStepStructurallyClosable(st *RunState, pkg *PackageState, s *Step) bool {
	if s == nil || s.WorkPackageID != pkg.ID || s.ReadOnly || s.CancelRequested || s.Status != StepDone {
		return false
	}
	if s.WriteState != WriteWritten && s.WriteState != WriteNone {
		return false
	}
	ts, ok, err := e.scopes.Tombstone(scopeIntentID(s))
	if err != nil || !ok || ts.Phase == ScopePhaseAbandoned || ts.UnknownWrite ||
		len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
		return false
	}
	outboxRefs := make(map[string]bool)
	for _, k := range outboxDomainKeys(st, s) {
		outboxRefs[DomainScopeRef(k)] = true
	}
	for _, k := range ts.WriteKeys {
		if stepKeyInsideOwns(pkg.Owns, k) || outboxRefs[DomainScopeRef(k)] {
			continue
		}
		return false
	}
	return true
}

// settlePendingReworkBeforeManualResume 清理可能残留的自动打回意图（例如被人工打回取消的排队自动打回）：
// 仅对未启动/已取消的排队打回撤销不耗轮的意图；已交付/已写入的轮次仍按既有 settlePendingReworkAfterNoWrite 语义计数。
func (e *Engine) settlePendingReworkBeforeManualResume(st *RunState, pkg *PackageState) {
	if pkg.PendingRework != nil {
		rw := st.Steps[pkg.PendingRework.StepID]
		if rw == nil || rw.Status == StepQueued || rw.Status == StepCancelled || rw.Status == StepAbandoned || rw.Status == StepInterrupted {
			if rw != nil && rw.Status == StepCancelled {
				e.settlePendingReworkAfterNoWrite(st, rw, true)
			}
			if pkg.PendingRework != nil {
				pkg.PendingRework = nil
			}
		}
	}
	pkg.RetryableRework = false
}

// manualReworkWriterBinding 选择人工打回续改的同成员/同 worktree/同后端会话：
//   - worktree 必须与受理时真实 Git 校验（HEAD==candidate/干净/AuditDiff）使用的 packageCandidateWriter 完全同源，
//     即该包最后一个非只读写者步骤的 Worktree（回退 pkg.Worktree/mb.Worktree/st.Cwd）。M-1：不能这里取“首个写者”而
//     handler 校验“最后一个写者”，否则同包追加不同 worktree 的后续写者时会在已校验候选 W2 之外用旧 W1 续改。
//   - 后端会话优先取同一最后写者步骤的 ResultSessionID/BackendSessionID，其次该包初始 writer，最后回退冻结绑定。
func manualReworkWriterBinding(st *RunState, pkg *PackageState, mb MemberBinding) (wt, backend string) {
	wt, _ = packageCandidateWriter(st, pkg)
	if strings.TrimSpace(wt) == "" {
		wt = firstNonEmpty(pkg.Worktree, mb.Worktree, st.Cwd)
	}
	backend = ""
	for i := len(st.StepOrder) - 1; i >= 0; i-- {
		s := st.Steps[st.StepOrder[i]]
		if s == nil || s.WorkPackageID != pkg.ID || s.ReadOnly {
			continue
		}
		backend = firstNonEmpty(s.ResultSessionID, s.BackendSessionID)
		break
	}
	if backend == "" {
		for _, id := range st.StepOrder {
			s := st.Steps[id]
			if s == nil || s.WorkPackageID != pkg.ID || s.Kind != StepKindInitial || s.ReadOnly {
				continue
			}
			if bs := firstNonEmpty(s.ResultSessionID, s.BackendSessionID); bs != "" {
				backend = bs
				break
			}
		}
	}
	if backend == "" {
		backend = mb.BackendSessionID
	}
	return wt, backend
}

func manualReworkPrompt(pkg *PackageState, p *PendingManualRework) string {
	var b strings.Builder
	b.WriteString("【人工打回】用户在当前候选的验收/人工复核阶段明确要求返工。本次为人工打回（manual.rework），不消耗任何自动打回轮次；请在同一个 worktree、同一个后端会话中继续修改并提交新的 HEAD。\n")
	b.WriteString("工作包：" + pkg.ID + "\n")
	b.WriteString("被人工打回的候选提交：" + p.CandidateSHA + "\n")
	b.WriteString("人工打回原因（用户原文）：\n")
	b.WriteString(p.Reason + "\n")
	b.WriteString("操作者审计标签：" + p.Actor + "（本地单用户标签，非安全身份认证）\n")
	b.WriteString("要求：围绕上述人工原因在当前候选基础上修改；完成后正常提交，等待新的真实审阅。不要重做无关范围，也不要改写已发布历史（本候选未发布）。")
	return b.String()
}

// manualReworkWriterPrompt 在人工打回 prompt 后追加 DSH 写者提交说明（仅 DSH 绑定成员返回非空）：
// manual resume 同样是候选 HEAD 之上的续改写者，Engine 会自动提交 owns 内真实改动；与自动 rework
// 的 prompt 保持一致，告知模型 sandbox 不能写 Git 元数据时不要绕过、保留改动并如实报告。
func manualReworkWriterPrompt(sess *SessionState, pkg *PackageState, p *PendingManualRework) string {
	if pkg == nil || p == nil {
		return ""
	}
	return manualReworkPrompt(pkg, p) + dshWriterCommitGuidance(sess, pkg.Assignee)
}

// startManualWriterResume 在停证/写域交接全部通过后创建同成员的 StepKindResume（不是 StepKindRework）：
// 不调用 startReworkAttempt、不写 pkg.ReworkRounds、ReworkAttempt=0、Round=pkg.ReworkRounds；
// 同 worktree/后端会话；ActionPlan=defaultActionPlan(pkg.Owns)、Owns=pkg.Owns；prompt 含真实人工打回 reason 原文。
// 可准入则直接 launchStep（pkg.Status 进入 PkgRunning）；否则入队（pkg.Status=PkgReworking），等待成员/写域释放后由调度器准入。
func (e *Engine) startManualWriterResume(st *RunState, sess *SessionState, pkg *PackageState, p *PendingManualRework, mb MemberBinding) (*Step, error) {
	id := manualReworkResumeStepID(pkg.ID, p.ActionID)
	if existing := st.Steps[id]; existing != nil {
		return nil, fmt.Errorf("人工打回续改步骤 ID %s 已存在，拒绝重复创建/重复 resume", id)
	}
	wt, backend := manualReworkWriterBinding(st, pkg, mb)
	if strings.TrimSpace(wt) == "" {
		return nil, fmt.Errorf("缺少人工打回续改 worktree，拒绝派发原会话续改")
	}
	if isReadOnlyMember(sess, pkg.Assignee) {
		return nil, fmt.Errorf("成员 %s 为只读角色，不能派发人工打回写者续改", pkg.Assignee)
	}
	e.seq++
	ap := defaultActionPlan(st, pkg.Assignee, pkg.Owns, e.seq)
	spec := StepSpec{
		ID: id, RunID: st.ID, SessionID: st.SessionID,
		MemberID: pkg.Assignee, RoleID: roleIDForMember(sess, pkg.Assignee),
		Cwd: wt, Worktree: wt, WorkPackageID: pkg.ID,
		Round: pkg.ReworkRounds, ReworkAttempt: 0,
		AgentID: mb.AgentID, Driver: mb.Driver, Entry: mb.Entry, EntryVersion: mb.EntryVersion,
		BackendSessionID: backend, Prompt: manualReworkWriterPrompt(sess, pkg, p),
		Kind: StepKindResume, Origin: originForSession(backend),
		ActionPlan: ap, Owns: append([]string(nil), pkg.Owns...), Depends: append([]string(nil), pkg.Depends...),
		FrozenRulesDigest: sess.RulesDigest, HandoffInput: mustLoadAuthorityHandoff(e.st.RunDir(st.ID)),
	}
	fillRoleStepSpec(&spec, sess, pkg.Assignee)
	spec.ReadOnly = isReadOnlyMember(sess, pkg.Assignee)
	step := &Step{StepSpec: spec, Status: StepQueued, WriteState: WriteUnknown, CreatedAt: nowUTC()}
	st.Steps[step.ID] = step
	st.StepOrder = append(st.StepOrder, step.ID)
	p.ResumeStepID = step.ID
	p.UpdatedAt = nowUTC()
	pkg.ActiveStepID = step.ID
	pkg.Status = PkgReworking
	pkg.Reason = "人工打回已派发原会话续改步骤 " + step.ID + "（不消耗自动打回轮次），等待续改完成"
	pkg.RetryableRework = false
	if ok, why := e.canAdmit(st, step); ok {
		p.Status = manualReworkStatusDispatched
		p.Detail = ""
		if lerr := e.launchStep(st, step); lerr != nil {
			return step, fmt.Errorf("人工打回续改步骤 %s 启动失败: %w", step.ID, lerr)
		}
		return step, nil
	} else {
		p.Status = manualReworkStatusResumeQueued
		p.Detail = "续改步骤 " + step.ID + " 已入队等待准入：" + why
		e.enqueueStep(st, step)
		return step, nil
	}
}

// abortManualResumeStep 收口「launchStep 返回错误」的人工续改步骤（I-4）：
// launchStep 的所有错误路径都发生在启动 Runner goroutine 之前（persistRun/AppendEvent/写域预留/封存 prompt 等），
// 因此不会发生真实写入或运行。这里取消并清理可能已登记的 attempt（persist/AppendEvent 失败时 launchStep 已把
// step 置 Running/StartedAt 并登记 attempts）、释放可能已预留的写域（否则未释放写键会占住成员/写域，卡死后续重试），
// 并把步骤如实收口为 StepNeedsHuman+Err/WriteNone，绝不留下假 Running/假 attempt。Abandoned 墓碑不回滚。
func (e *Engine) abortManualResumeStep(st *RunState, step *Step, cause error) {
	if st == nil || step == nil {
		return
	}
	if att := e.attempts[step.ID]; att != nil {
		if att.cancel != nil {
			att.cancel()
		}
		delete(e.attempts, step.ID)
	}
	e.tryReleaseScope(st, step)
	step.WriteState = WriteNone
	step.Status = StepNeedsHuman
	step.Err = "人工打回续改步骤未能启动: " + cause.Error()
	step.CancelRequested = false
}

// manualReworkIdempotentResult 在 ledger 缺失（如重启/账本损坏）但 RunState 已有同 ActionID 的
// PendingManualRework 时做业务对账：同 payload 返回当前真实状态且 Duplicate=true，绝不重复取消/重复 resume。
func (e *Engine) manualReworkIdempotentResult(st *RunState, p *PendingManualRework) (CommandResult, error) {
	res := CommandResult{
		RunID: st.ID, SessionID: st.SessionID, Duplicate: true,
		StepIDs: append([]string(nil), p.CancelledStepIDs...),
		Status:  p.Status, Reason: p.Detail,
	}
	if p.Status == manualReworkStatusResumeQueued || p.Status == manualReworkStatusDispatched {
		res.Status = "rework-dispatched"
		res.StepID = p.ResumeStepID
	}
	if p.Status == manualReworkStatusNeedsHuman {
		res.Accepted = false
		if res.Reason == "" {
			res.Reason = "人工打回处于 needs-human（无更多原因）"
		}
		res.Data = manualReworkResultData(p, st)
		return res, fmt.Errorf("%w: %s", ErrBadCommand, res.Reason)
	}
	res.Accepted = true
	res.Data = manualReworkResultData(p, st)
	return res, nil
}

// manualReworkCompletedReplay 在同一 ActionID 的人工打回已真实完成（续改步骤 StepDone、PendingManualRework 已清除）但 ledger
// 未缓存时做幂等对账：典型场景是受理落盘瞬时失败（persist-failed 不缓存），随后 scheduleAfterChange/收尾 persist 成功并真实
// 派发、完成续改。
// J-2：dispatched 审计事件在续改入队（resume-queued）时就写出，不代表完成——只有匹配 payload 的 dispatched 事件对应
// `st.Steps[resumeStepId]` 存在、属于同包且 `Kind==StepKindResume && Status==StepDone` 时才返回 Duplicate=true 的历史成功结果；
// 未完成（interrupted/cancelled/running/缺失等）时 found=false，由调用方按真实当前状态/pending 规则处理，绝不误报完成或缓存
// 假成功。同 ActionID 任一记录 payload 冲突（package/candidate/reason/actor 不同）优先 ErrDuplicateID，不被某个 done 覆盖。
// found=false 表示无此 ActionID 的真实完成记录，由调用方走正常校验/受理/当前 pending 规则。
func (e *Engine) manualReworkCompletedReplay(st *RunState, cmd Command, p ManualReworkPayload) (res CommandResult, rerr error, found bool) {
	js, err := e.st.ReadEvents(st.ID)
	if err != nil {
		return CommandResult{}, nil, false
	}
	var done *PendingManualRework
	sawMismatch := false
	for _, rec := range js.Records {
		if rec.Kind != "manual-rework" {
			continue
		}
		var d map[string]any
		if json.Unmarshal(rec.Data, &d) != nil {
			continue
		}
		if d["actionId"] != cmd.ID {
			continue
		}
		if d["packageId"] != p.PackageID || d["candidateSha"] != p.CandidateSHA || d["reason"] != p.Reason || d["actor"] != p.Actor {
			sawMismatch = true
			continue
		}
		if d["status"] != manualReworkStatusDispatched {
			continue
		}
		resumeID, _ := d["resumeStepId"].(string)
		if resumeID == "" {
			continue
		}
		// J-2：必须有真实的同包 StepKindResume 且已完成；仅凭 dispatched 事件（可能只是入队）绝不报告完成。
		step := st.Steps[resumeID]
		if step == nil || step.WorkPackageID != p.PackageID || step.Kind != StepKindResume || step.Status != StepDone {
			continue
		}
		cancelled := make([]string, 0)
		if raw, ok := d["cancelledStepIds"].([]any); ok {
			for _, v := range raw {
				if s, ok := v.(string); ok {
					cancelled = append(cancelled, s)
				}
			}
		}
		done = &PendingManualRework{
			ActionID: cmd.ID, PackageID: p.PackageID, CandidateSHA: p.CandidateSHA, Reason: p.Reason, Actor: p.Actor,
			CancelledStepIDs: cancelled, Status: manualReworkStatusDispatched, ResumeStepID: resumeID,
		}
	}
	if sawMismatch {
		// payload 冲突优先于任何 done 记录：同 ID 不允许被用来重放另一个原因/候选/包的动作。
		return CommandResult{Accepted: false, RunID: st.ID, SessionID: st.SessionID, Status: "rejected",
				Reason: fmt.Sprintf("同 ActionID=%s 的人工打回参数不一致（package/candidate/reason/actor 不同），拒绝重复执行", cmd.ID)},
			fmt.Errorf("%w: manual.rework actionID=%s reused with different payload", ErrDuplicateID, cmd.ID), true
	}
	if done == nil {
		return CommandResult{}, nil, false
	}
	res = CommandResult{
		Accepted: true, RunID: st.ID, SessionID: st.SessionID, Duplicate: true, StepID: done.ResumeStepID,
		StepIDs: append([]string(nil), done.CancelledStepIDs...),
		Status:  manualReworkStatusDispatched,
		Reason:  fmt.Sprintf("人工打回已完成（action %s，续改步骤 %s）；同 ActionID 重放按业务审计事件对账，不重复取消/不重复 resume", cmd.ID, done.ResumeStepID),
		Data:    manualReworkResultData(done, st),
	}
	return res, nil, true
}

func manualReworkResultData(p *PendingManualRework, st *RunState) json.RawMessage {
	rw := 0
	codeVer := 0
	if st != nil && p != nil {
		if pkg := st.Packages[p.PackageID]; pkg != nil {
			rw = pkg.ReworkRounds
			codeVer = pkg.CodeVersion
		}
	}
	return mustJSON(map[string]any{
		"packageId": p.PackageID, "candidateSha": p.CandidateSHA, "actionId": p.ActionID,
		"status": p.Status, "resumeStepId": p.ResumeStepID, "cancelledStepIds": append([]string(nil), p.CancelledStepIDs...),
		"consumesAutoRound": false, "reworkRounds": rw, "codeVersion": codeVer,
	})
}

// manualReworkBlocksPackageAction 返回 PendingManualRework 阻止同包 merge/approve 的真实原因（空表示无此阻断）：
// 等待停证/续改排队/续改运行中/needs-human 期间，旧候选/旧 pending 已失效，绝不合并/放行；
// 只有人工打回待办被清理（续改完成）后，新候选重新审阅/登记才能再次合并/放行。
func manualReworkBlocksPackageAction(st *RunState, pkg *PackageState, verb string) string {
	if st == nil || pkg == nil || st.PendingManualRework == nil || st.PendingManualRework.PackageID != pkg.ID {
		return ""
	}
	p := st.PendingManualRework
	switch p.Status {
	case manualReworkStatusNeedsHuman:
		return fmt.Sprintf("工作包 %s 的人工打回（action %s）处于 needs-human：%s；在此之前不能%s；请先处理停止证据/写域屏障并重试人工打回",
			pkg.ID, p.ActionID, firstNonEmpty(strings.TrimSpace(p.Detail), "停止/写域屏障未满足"), verb)
	case manualReworkStatusWaiting:
		return fmt.Sprintf("工作包 %s 的人工打回（action %s）正在等待停止证据（已取消步骤 [%s]），证毕并派发续改前不能%s",
			pkg.ID, p.ActionID, strings.Join(p.CancelledStepIDs, ", "), verb)
	default:
		return fmt.Sprintf("工作包 %s 的人工打回（action %s）已派发续改步骤 %s（%s），旧候选与旧待验收绑定已失效，不能%s；请等待续改后的新候选重新审阅",
			pkg.ID, p.ActionID, p.ResumeStepID, p.Status, verb)
	}
}

// advanceManualReworkRun 尝试推进该 run 的 PendingManualRework（幂等，可在命令后/StepEvent/finishStep/重启后调用）：
//   - 已有续改步骤：queued → 尝试准入；running → 保持；done → 清理待办（finishStep default 已置 PkgAwaitingReview/CodeVersion++）；
//     其它终态（failed/needs-human/cancelled/interrupted/abandoned）→ needs-human，绝不自动重建续改步骤；
//   - 等待停证：仍在飞则继续等待；无在飞则严格核验停证/写域（evaluateManualReworkStop），不满足→needs-human；
//     满足→交接写域（manualReworkHandoverBarrier）→ 创建并（可准入时）启动 StepKindResume；
//   - needs-human：等待人工处理或新的显式命令重试，不自动再试。
func (e *Engine) advanceManualReworkRun(st *RunState) (warnings []string) {
	if st == nil || st.PendingManualRework == nil {
		return nil
	}
	p := st.PendingManualRework
	pkg := st.Packages[p.PackageID]
	sess := e.sessions[st.SessionID]
	if pkg == nil {
		return e.markManualReworkNeedsHuman(st, nil, p, "人工打回引用的工作包 "+p.PackageID+" 已不存在")
	}
	if sess == nil {
		return e.markManualReworkNeedsHuman(st, pkg, p, "冻结会话缺失，无法核对成员绑定/写者 worktree")
	}
	// I-4：needs-human 是人工打回终态。必须早于 ResumeStepID 分支返回——否则已存在的 Running/Queued 预备步骤会把
	// needs-human 覆盖回 rework-dispatched/resume-queued（甚至重复 launch/重派），令状态机与真实终态不一致。
	// 恢复只走新的显式 manual.rework（同包同候选新 ActionID）或人工处理，不自动再试。
	if p.Status == manualReworkStatusNeedsHuman {
		return nil
	}
	if p.ResumeStepID != "" {
		step := st.Steps[p.ResumeStepID]
		if step == nil {
			return e.markManualReworkNeedsHuman(st, pkg, p, fmt.Sprintf("人工打回续改步骤 %s 的记录缺失，拒绝重复创建续改步骤", p.ResumeStepID))
		}
		switch step.Status {
		case StepQueued:
			if ok, why := e.canAdmit(st, step); ok {
				if lerr := e.launchStep(st, step); lerr != nil {
					// I-4：launchStep 失败（含 persistRun/AppendEvent 失败）后可能留下 Running/attempts/写域预留；
					// 必须收口为 StepNeedsHuman、清理假 attempt 并释放未启动的写域预留，再标 needs-human，绝不复活/重派。
					e.abortManualResumeStep(st, step, lerr)
					return e.markManualReworkNeedsHuman(st, pkg, p, fmt.Sprintf("人工打回续改步骤 %s 启动失败：%v", step.ID, lerr))
				}
				p.Status = manualReworkStatusDispatched
				p.Detail = ""
				p.UpdatedAt = nowUTC()
				warnings = append(warnings, e.manualReworkPersist(st)...)
				return warnings
			} else {
				if step.Reason != why || p.Status != manualReworkStatusResumeQueued {
					step.Reason = why
					p.Status = manualReworkStatusResumeQueued
					p.Detail = "续改步骤 " + step.ID + " 已入队等待准入：" + why
					p.UpdatedAt = nowUTC()
					warnings = append(warnings, e.manualReworkPersist(st)...)
				}
				return warnings
			}
		case StepRunning:
			if p.Status != manualReworkStatusDispatched || p.Detail != "" {
				p.Status = manualReworkStatusDispatched
				p.Detail = ""
				p.UpdatedAt = nowUTC()
				warnings = append(warnings, e.manualReworkPersist(st)...)
			}
			return warnings
		case StepDone:
			// 续改已完成：finishStep default 已置 PkgAwaitingReview 并推进 CodeVersion；这里清理人工打回待办，
			// 旧候选/旧 pending 已失效，之后只由真实新审阅决定。
			st.PendingManualRework = nil
			warnings = append(warnings, e.manualReworkPersist(st)...)
			return warnings
		default:
			if step.Status == StepInterrupted && step.StartedAt.IsZero() {
				// 该续改步骤只是已排队、从未启动（例如 DisableAutoResumeQueued 把 queued 转为 interrupted）：
				// 不自动重建/不重跑；清掉 ResumeStepID 后标 needs-human，人工处理后可用新的显式 manual.rework 重试。
				p.ResumeStepID = ""
				return e.markManualReworkNeedsHuman(st, pkg, p, fmt.Sprintf("人工打回续改步骤 %s 从未启动（queued 被转为 interrupted；重启/DisableAutoResumeQueued 不自动恢复历史排队步骤）；不自动重派，需人工复核后用新动作重试", step.ID))
			}
			reason := fmt.Sprintf("人工打回续改步骤 %s 未完成（状态 %s）：%s", step.ID, step.Status, firstNonEmpty(step.Err, step.Reason, "无更多原因"))
			return e.markManualReworkNeedsHuman(st, pkg, p, reason)
		}
	}
	// 说明：needs-human 已在函数开头早返回；此处只可能是 waiting-stop-evidence。
	// waiting-stop-evidence：若出现新的该包在飞步骤（正常情况下不应发生），同样走 Engine 取消 helper，绝不放行并发写者。
	inflight := manualReworkInFlightSteps(st, pkg)
	if len(inflight) > 0 {
		changed := false
		queuedCancelled := make([]*Step, 0, len(inflight))
		for _, s := range inflight {
			if s.Status == StepQueued || (s.Status == StepRunning && !s.CancelRequested) {
				wasQueued := s.Status == StepQueued
				ch, _, cerr := e.applyCancelStep(st, s)
				if cerr != nil {
					return e.markManualReworkNeedsHuman(st, pkg, p, fmt.Sprintf("取消在飞步骤 %s 失败：%v；保留墓碑/现场，绝不 resume", s.ID, cerr))
				}
				if ch {
					changed = true
					p.CancelledStepIDs = appendUniqueString(p.CancelledStepIDs, s.ID)
					if wasQueued {
						queuedCancelled = append(queuedCancelled, s)
					}
				}
			}
		}
		if changed {
			p.UpdatedAt = nowUTC()
			warnings = append(warnings, e.manualReworkPersist(st)...)
		}
		for _, s := range queuedCancelled {
			if ferr := e.feedQueuedCancel(st, s); ferr != nil {
				warnings = append(warnings, feedOutcomeWarning(ferr))
			}
		}
		return warnings
	}
	state, detail := e.evaluateManualReworkStop(st, sess, pkg, p)
	switch state {
	case manualReworkStatusWaiting:
		if p.Detail != detail {
			p.Detail = detail
			p.UpdatedAt = nowUTC()
			warnings = append(warnings, e.manualReworkPersist(st)...)
		}
		return warnings
	case manualReworkStatusNeedsHuman:
		return e.markManualReworkNeedsHuman(st, pkg, p, detail)
	}
	// 停证与写域交接全部通过：先闭合旧写者预留（不置 Settled，只释放写键）→ 校验交接屏障 → 创建 StepKindResume。
	if why := e.manualReworkHandoverBarrier(st, pkg); why != "" {
		return e.markManualReworkNeedsHuman(st, pkg, p, why)
	}
	mb, _, merr := frozenMember(sess, pkg.Assignee)
	if merr != nil {
		return e.markManualReworkNeedsHuman(st, pkg, p, "无法解析续改成员冻结绑定："+merr.Error())
	}
	if mb.Locked {
		lockReason := strings.TrimSpace(mb.LockReason)
		if lockReason == "" {
			lockReason = "成员存在未证实停止锁"
		}
		return e.markManualReworkNeedsHuman(st, pkg, p, fmt.Sprintf("成员 %s 存在未证实停止锁：%s；绝不 resume", pkg.Assignee, lockReason))
	}
	// 清除旧候选的审阅/待验收绑定（PendingCandidate 文件已在受理时标 Invalidated），并清理被取消排队打回的残留意图。
	e.settlePendingReworkBeforeManualResume(st, pkg)
	// I-1：settlePendingReworkAfterNoWrite 的 delivered/needs-human 分支（如自动打回已 EvDelivered 未写却被打回取消）
	// 会在受理之后再次写入同源 run.NeedsHuman（st.Reason==pkg.Reason / "步骤执行失败: "+pkg.Reason）。续改即将接管该包，
	// 必须在 startManualWriterResume 覆盖 pkg.Reason 之前按同一同源判据清理；否则续改成功后 run 永久 needs-human，
	// 后续自动打回/retry 被永久挡住。只清同源，绝不误清其它包/无关原因。
	if manualReworkClearsRunNeedsHuman(st, pkg) {
		st.NeedsHuman = false
		st.Reason = ""
		pkg.AutoBlockedReason = ""
	}
	e.invalidateReviewCandidateForManualRework(st, pkg)
	step, lerr := e.startManualWriterResume(st, sess, pkg, p, mb)
	if lerr != nil {
		if step != nil {
			e.abortManualResumeStep(st, step, lerr)
		}
		return e.markManualReworkNeedsHuman(st, pkg, p, lerr.Error())
	}
	p.UpdatedAt = nowUTC()
	warnings = append(warnings, e.manualReworkPersist(st)...)
	status := manualReworkStatusDispatched
	if p.Status == manualReworkStatusResumeQueued {
		status = manualReworkStatusDispatched // 审计事件/feed 的“派发”覆盖已创建续改步骤（含等待准入）；pending.Status 保留真实 resume-queued
	}
	warnings = append(warnings, e.manualReworkAudit(st, pkg, p, status, step.ID)...)
	return warnings
}

// advancePendingManualRework 遍历所有 run 推进 PendingManualRework（按 run ID 排序，确定性）。
func (e *Engine) advancePendingManualRework() {
	if e == nil || len(e.runs) == 0 {
		return
	}
	ids := make([]string, 0, len(e.runs))
	for id, st := range e.runs {
		if st != nil && st.PendingManualRework != nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}
	sort.Strings(ids)
	for _, id := range ids {
		_ = e.advanceManualReworkRun(e.runs[id])
	}
}

// cmdManualRework 处理 work=manual 的人工打回（P4d-2）：
//  1. 严格 Command.RunID 绑定、Confirmed/Reason/Actor、仅 work=manual、状态仅 passed/awaiting-acceptance/needs-human、
//     候选须与 ReviewCandidateSHA/PendingCandidateSHA/ApprovedSHA 完全一致且未发布；
//  2. 真实 Git 校验候选 OID、未合入 mission、写者 worktree HEAD==candidate 且干净、owns 非空、audit base 与 AuditDiff；
//     任一失败 → Accepted=false/Status=rejected/ErrBadCommand，零状态/pending 文件/步骤/Git 改动；
//  3. 已发布/已合入候选明确拒绝（P4d 不支持 FixFiles/新 worktree 修正提交，绝不沿用旧 worktree 假续改）；
//  4. 受理后：失效旧 PendingCandidate（Invalidated）并清 Engine Pending*/RetryableRework；用 Engine 取消 helper 取消
//     该包 queued/running/cancelling 步骤（同成员其它包/不相关步骤不误取消）；落盘 PendingManualRework(waiting-stop-evidence)；
//     仅当无在飞且停证/Scope 全部 Settled 时才立即创建 StepKindResume（Status=rework-dispatched），否则返回 waiting；
//     Abandoned/Unknown/未收口停证 → needs-human（保留 PendingManualRework/pkginfo 墓碑与现场）。
func (e *Engine) cmdManualRework(cmd Command) (CommandResult, error) {
	var p ManualReworkPayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false, Status: "rejected", Reason: "manual.rework payload 解析失败: " + err.Error()}, err
	}
	base := CommandResult{Status: "rejected"}
	// 1. 严格绑定 Command.RunID（无 active 回退）；payload.runId 可空，非空必须一致（客户端 6 键 payload 带同值 runId）。
	if strings.TrimSpace(cmd.RunID) == "" {
		return rejectManualAction(base, nil, "manual.rework 必须携带非空 Command.RunID（卡片动作以 RunID 为权威绑定），拒绝回落 active run")
	}
	base.RunID = cmd.RunID
	if p.RunID != "" && p.RunID != cmd.RunID {
		return rejectManualAction(base, ErrCandidateMismatch, "payload.runId=%q 与 Command.RunID=%q 不一致：Command.RunID 才是权威绑定，拒绝", p.RunID, cmd.RunID)
	}
	st := e.runs[cmd.RunID]
	if st == nil {
		return rejectManualAction(base, ErrNotFound, "找不到 run %s，拒绝人工打回", cmd.RunID)
	}
	base.SessionID = st.SessionID
	if strings.TrimSpace(p.PackageID) == "" {
		return rejectManualAction(base, nil, "manual.rework 必须携带非空 packageId")
	}
	pkg := st.Packages[p.PackageID]
	if pkg == nil {
		return rejectManualAction(base, ErrNotFound, "找不到 run %s 的工作包 %s，拒绝人工打回", st.ID, p.PackageID)
	}
	// 证据/确认字段：Confirmed 必须显式 true，Reason/Actor 非空（Reason 保留原文），CandidateSHA 必须非空精确绑定。
	if !p.Confirmed {
		return rejectManualAction(base, nil, "工作包 %s 的 manual.rework 必须显式 Confirmed=true（用户二次确认后），拒绝", pkg.ID)
	}
	if strings.TrimSpace(p.Reason) == "" {
		return rejectManualAction(base, nil, "manual.rework 必须提供非空 Reason（人工打回原因，保留原文），拒绝")
	}
	if strings.TrimSpace(p.Actor) == "" {
		return rejectManualAction(base, nil, "manual.rework 必须提供非空 Actor（仅本地审计标签，非安全身份认证），拒绝")
	}
	if strings.TrimSpace(p.CandidateSHA) == "" {
		return rejectManualAction(base, ErrCandidateMismatch, "manual.rework 必须提供非空 candidateSha（精确绑定已核验候选，不能凭当前 HEAD 授权）")
	}
	// 仅 work=manual（从冻结会话规则与 RunState 取，不用 UI 当前值）。
	sess := e.sessions[st.SessionID]
	if sess == nil || !sess.Frozen {
		return rejectManualAction(base, nil, "冻结会话缺失或尚未冻结，无法核对 merge.work/规则摘要，拒绝人工打回")
	}
	fm, ferr := frozenRunMerge(st, sess)
	if ferr != nil {
		return rejectManualAction(base, nil, "冻结 merge 配置无法解析，拒绝人工打回: %v", ferr)
	}
	if fm.Work != MergeModeManual {
		return rejectManualAction(base, nil, "work=auto 由引擎自动收口（自动打回/合并），P4 不提供人工打回覆盖（manual.rework 仅 work=manual）")
	}
	if strings.TrimSpace(sess.RulesDigest) == "" {
		return rejectManualAction(base, nil, "会话缺少冻结规则摘要，无法绑定规则快照，拒绝人工打回")
	}
	if st.Finished {
		return rejectManualAction(base, nil, "run 已结束（finished），不再人工打回")
	}
	// 已有 PendingManualRework 的对账/互斥：同 ActionID 幂等（ledger 丢失时按业务状态对账）；活动期间的第二个 ActionID 拒绝；
	// needs-human 终态允许同包同候选的新动作重试（人工处理完屏障后恢复），并保留旧的 CancelledStepIDs 供证据核验。
	// J-2：先做「已完成历史 ActionID」对账——若该 ActionID 的续改步骤真实 StepDone，直接返回原 Duplicate 成功，不触碰也不
	// 干扰当前 pending（例如动作 A 完成后又被新动作 B 取代/仍有 B pending）；未完成则继续下方原 pending 规则（A 自己的
	// needs-human/resume-queued 重放仍走 manualReworkIdempotentResult，A 被 B 取代后未完成的旧 A 重放按当前真实状态处理）。
	if res, rerr, found := e.manualReworkCompletedReplay(st, cmd, p); found {
		return res, rerr
	}
	prevPending := st.PendingManualRework
	prevCancelled := []string(nil)
	if prevPending != nil {
		if prevPending.ActionID == cmd.ID {
			if prevPending.PackageID != p.PackageID || prevPending.CandidateSHA != p.CandidateSHA ||
				prevPending.Reason != p.Reason || prevPending.Actor != p.Actor {
				return CommandResult{Accepted: false, RunID: st.ID, Status: "rejected", Reason: fmt.Sprintf("同 ActionID=%s 的人工打回参数不一致（package/candidate/reason/actor 不同），拒绝重复执行", cmd.ID)},
					fmt.Errorf("%w: manual.rework actionID=%s reused with different payload", ErrDuplicateID, cmd.ID)
			}
			return e.manualReworkIdempotentResult(st, prevPending)
		}
		if prevPending.Status != manualReworkStatusNeedsHuman {
			return rejectManualAction(base, nil, "run 已有待处理的人工打回（action %s，package %s，status %s）：一次仅支持一个 PendingManualRework，拒绝并发/重复人工打回", prevPending.ActionID, prevPending.PackageID, prevPending.Status)
		}
		if prevPending.PackageID != pkg.ID {
			return rejectManualAction(base, nil, "run 已有另一工作包 %s 的人工打回处于 needs-human（action %s）；请先处理该人工打回后再发起", prevPending.PackageID, prevPending.ActionID)
		}
		prevCancelled = append([]string(nil), prevPending.CancelledStepIDs...)
	}
	// 状态允许集合：仅 PkgPassed/PkgAwaitingAcceptance/PkgNeedsHuman（未发布）；published/done 明确拒绝（无 fix base）。
	switch pkg.Status {
	case PkgPublished:
		return rejectManualAction(base, nil, "工作包 %s 已发布（published，mergeCommit=%q）：已发布候选无 fix base；P4d 不支持 FixFiles/新 worktree 修正提交，拒绝人工打回旧 worktree 假装续改", pkg.ID, pkg.MergeCommit)
	case PkgDone:
		return rejectManualAction(base, nil, "工作包 %s 已结束（done），不再人工打回", pkg.ID)
	case PkgPassed, PkgAwaitingAcceptance, PkgNeedsHuman:
	default:
		return rejectManualAction(base, nil, "工作包 %s 当前状态 %q 不可人工打回（仅未发布的 passed/awaiting-acceptance/needs-human 可）", pkg.ID, pkg.Status)
	}
	if pkg.MergeCommit != "" {
		return rejectManualAction(base, nil, "工作包 %s 已有 MergeCommit=%s（已发布/已合入）：已发布候选无 fix base；P4d 不支持 FixFiles/新 worktree，拒绝人工打回", pkg.ID, pkg.MergeCommit)
	}
	// 候选必须与 Engine 已核验候选字段完全一致（多字段冲突/缺失一律拒绝；绝不凭 payload 或当前 HEAD）。
	cand, why := manualReworkAuthorizedCandidate(st, pkg)
	if why != "" {
		return rejectManualAction(base, ErrCandidateMismatch, "%s", why)
	}
	if p.CandidateSHA != cand {
		return rejectManualAction(base, ErrCandidateMismatch, "传入 candidateSha=%q 与已核验候选 %q 不一致（可能已变更）：不能凭 payload 或当前 HEAD 授权人工打回", p.CandidateSHA, cand)
	}
	// 续改成员必须是可写、冻结绑定可解析且未被未证实停止锁住（成员锁是停止证据屏障，零副作用拒绝）。
	mb, _, mberr := frozenMember(sess, pkg.Assignee)
	if mberr != nil {
		return rejectManualAction(base, nil, "人工打回续改成员 %s 的冻结绑定不可用：%v", pkg.Assignee, mberr)
	}
	if isReadOnlyMember(sess, pkg.Assignee) {
		return rejectManualAction(base, nil, "人工打回成员 %s 为只读角色，不能派写者续改", pkg.Assignee)
	}
	if mb.Locked {
		lockReason := strings.TrimSpace(mb.LockReason)
		if lockReason == "" {
			lockReason = "成员存在未证实停止锁"
		}
		return rejectManualAction(base, nil, "人工打回成员 %s 存在未证实停止锁：%s；请先处理停止证据/成员锁", pkg.Assignee, lockReason)
	}
	if why := missionContextMissing(st); why != "" {
		return rejectManualAction(base, nil, "%s：无法核验候选/写域，拒绝人工打回（零副作用）", why)
	}
	// 2. 真实 Git 校验（全部只读；任何失败 rejected 零副作用，不改 pkg/run/pending 文件/步骤/Git）。
	repo, missionRef, berr := e.validateRunMissionBinding(st)
	if berr != nil {
		return rejectManualAction(base, nil, "无法核验规范 mission 绑定，人工打回不能绕过权限/范围检查：%v", berr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), autoMergeTimeout)
	defer cancel()
	if why := verifyMissionContext(ctx, repo, missionRef, st); why != "" {
		return rejectManualAction(base, nil, "mission 上下文不可用，人工打回不能绕过：%s", why)
	}
	resolved, rerr := gitRevParse(ctx, repo, cand+"^{commit}")
	if rerr != nil || resolved != cand {
		cause := rerr
		if cause == nil {
			cause = fmt.Errorf("解析结果 %q 与候选 SHA 不一致", resolved)
		}
		return rejectManualAction(base, ErrCandidateMismatch, "候选 SHA 不是可解析的精确提交 OID，无法核验候选，拒绝人工打回：%v", cause)
	}
	// 已发布/已合入 mission 的候选：P4d 不支持 FixFiles/新 worktree/新修正基点，明确拒绝（零副作用，不建任何提交/工作树）。
	if worktree.IsMergedInto(ctx, repo, cand, missionRef) {
		return rejectManualAction(base, nil, "候选提交 %s 已合入 mission 分支（已发布）：已发布候选无 fix base；P4d 不支持 FixFiles/新 worktree 修正提交，拒绝人工打回旧 worktree 假装续改", cand)
	}
	// 读既有待验收文件：仅用于校验/失效；Published 或候选错配一律拒绝。
	pm, perr := e.publicationManagerForRun(st, sess, fm, repo, missionRef)
	if perr != nil {
		return rejectManualAction(base, nil, "待验收/发布管理器初始化失败，无法核对候选，拒绝人工打回：%v", perr)
	}
	oldPC, oldOK, oldErr := pm.PendingCandidate(pkg.ID)
	if oldErr != nil {
		return rejectManualAction(base, nil, "读取既有待验收候选文件失败，无法核对/失效旧 pending，拒绝人工打回：%v", oldErr)
	}
	if oldOK {
		if oldPC.RunID != "" && oldPC.RunID != st.ID || oldPC.PackageID != "" && oldPC.PackageID != pkg.ID {
			return rejectManualAction(base, ErrCandidateMismatch, "既有待验收文件的 run/package 与本 run/工作包不一致（run=%q package=%q），拒绝人工打回", oldPC.RunID, oldPC.PackageID)
		}
		if oldPC.Published {
			return rejectManualAction(base, nil, "既有待验收候选已标记 Published（mergeCommit=%q）：已发布候选无 fix base，P4d 不支持 FixFiles/新 worktree，拒绝人工打回", oldPC.MergeCommit)
		}
		if oldPC.CandidateSHA != cand {
			if !oldPC.Invalidated {
				return rejectManualAction(base, ErrCandidateMismatch, "既有待验收文件绑定候选 %s 与已核验候选 %s 不一致（可能已被新候选/旧动作取代），拒绝人工打回", shortSHA(oldPC.CandidateSHA), shortSHA(cand))
			}
			// 旧失效记录指向更早候选：不可授权合并，也不影响本次新候选的合法人工打回。
		}
	}
	// 真实写者 worktree：必须 HEAD==candidate 且干净（不能把未提交/漂移内容当候选打回）。
	wt, writer := packageCandidateWriter(st, pkg)
	if strings.TrimSpace(wt) == "" {
		return rejectManualAction(base, nil, "缺少候选写者 worktree，无法核对 HEAD/干净度，拒绝人工打回")
	}
	head, herr := gitRevParse(ctx, wt, "HEAD")
	if herr != nil {
		return rejectManualAction(base, nil, "无法核验候选写者 worktree HEAD，拒绝人工打回：%v", herr)
	}
	if head != cand {
		return rejectManualAction(base, ErrCandidateMismatch, "候选提交不一致：写者 worktree HEAD=%s 与已核验候选 %s 不符（可能已有未审新提交），拒绝人工打回旧候选", head, cand)
	}
	dirty, derr := worktree.WorktreeDirty(ctx, wt)
	if derr != nil {
		return rejectManualAction(base, nil, "无法检查候选写者 worktree 是否干净，拒绝人工打回：%v", derr)
	}
	if dirty {
		return rejectManualAction(base, nil, "候选写者 worktree 存在未提交改动，不能对未提交/脏现场发起人工打回；请先清理或提交后重新核验候选")
	}
	if len(pkg.Owns) == 0 {
		return rejectManualAction(base, nil, "工作包未声明 owns 写域，无法完成范围/所有权审计，人工打回不能绕过")
	}
	auditBase, aerr := autoAuditBase(ctx, repo, missionRef, cand)
	if aerr != nil {
		return rejectManualAction(base, nil, "计算候选审计基点失败，拒绝人工打回：%v", aerr)
	}
	if aerr := worktree.AuditDiff(ctx, repo, auditBase, cand, pkg.Owns); aerr != nil {
		return rejectManualAction(base, nil, "候选改动范围/所有权审计未通过，人工打回不能绕过：%v", aerr)
	}
	_ = writer
	// 3. 受理：先使旧 PendingCandidate 文件持久失效（失败则尚不改任何状态、零取消/零新步骤），再落盘人工打回意图。
	if oldOK && oldPC.CandidateSHA == cand && !oldPC.Invalidated {
		invReason := fmt.Sprintf("人工打回 action=%s 使旧待验收候选失效（P4d 不支持对已作废候选合并/放行）", cmd.ID)
		if _, ierr := pm.InvalidatePendingCandidate(pkg.ID, cand, invReason, cmd.ID, nowUTC()); ierr != nil {
			return rejectManualAction(base, nil, "使旧待验收候选失效失败，未发起人工打回（零取消/零新步骤）：%v", ierr)
		}
	}
	now := nowUTC()
	pending := &PendingManualRework{
		ActionID: cmd.ID, PackageID: pkg.ID, CandidateSHA: cand, Reason: p.Reason, Actor: p.Actor,
		CancelledStepIDs: append([]string(nil), prevCancelled...), Status: manualReworkStatusWaiting,
		CreatedAt: now, UpdatedAt: now,
	}
	st.PendingManualRework = pending
	// 清旧 Engine pending 摘要与可重试打回标记（PendingCandidate 文件已 Invalidated）；保留 ReviewCandidateSHA/ApprovedSHA
	// 作为旧候选的如实展示对象，直至真正派发续改步骤时统一清除（merge/approve 已被 PendingManualRework 禁用）。
	releasedRunNeedsHuman := manualReworkClearsRunNeedsHuman(st, pkg)
	clearManualReworkPendingBindings(pkg)
	if releasedRunNeedsHuman {
		st.NeedsHuman = false
		st.Reason = ""
	}
	// 4. 取消该包在飞步骤（queued/running/cancelling）：只取消 WorkPackageID==pkg.ID 的步骤，同成员其它包不误取消。
	inflight := manualReworkInFlightSteps(st, pkg)
	queuedCancelled := make([]*Step, 0)
	for _, s := range inflight {
		wasQueued := s.Status == StepQueued
		changed, _, cerr := e.applyCancelStep(st, s)
		if cerr != nil {
			// 取消helper 失败（如墓碑读取/预留/RequestCancel 持久化失败）：如实 needs-human，保留墓碑/现场，不派写者。
			return e.manualReworkNeedsHumanAtAccept(st, pkg, pending, cmd.ID, fmt.Sprintf("取消在飞步骤 %s 失败：%v；保留墓碑/现场，绝不 resume", s.ID, cerr))
		}
		if changed {
			pending.CancelledStepIDs = appendUniqueString(pending.CancelledStepIDs, s.ID)
			if wasQueued {
				queuedCancelled = append(queuedCancelled, s)
			}
		}
	}
	pending.Detail = ""
	if len(pending.CancelledStepIDs) > 0 {
		pending.Detail = "已请求取消/取消该包在飞步骤 [" + strings.Join(pending.CancelledStepIDs, ", ") + "]；等待全部终结且 StopFacts/Scope Settled 后才创建续改步骤"
	}
	pkg.Reason = "人工打回等待停止证据（action " + cmd.ID + "，候选 " + shortSHA(cand) + "）：" + firstNonEmpty(pending.Detail, "尚未创建续改写者")
	var warnings []string
	if perr := e.persistRun(st.ID); perr != nil {
		// I-4：持久化失败必须包装 ErrBadCommand，使 handleCommand 不把「persist-failed」永久缓存进 ledger。
		// 此时内存中的 PendingManualRework 已经建立：若后续 scheduleAfterChange/收尾 persist 成功（或重启前再次落盘），
		// 同 ActionID 重放会经 manualReworkIdempotentResult 按业务 pending 对账返回 Duplicate + 当前真实状态，
		// 不重复取消/不重复 resume；若进程崩溃导致该状态未生效，重启后无 pending，可正常重试同一 ActionID。
		return CommandResult{Accepted: false, RunID: st.ID, SessionID: st.SessionID, Status: "persist-failed",
			Reason: "人工打回状态持久化失败: " + perr.Error()}, fmt.Errorf("%w: %s: %w", ErrBadCommand, "人工打回状态持久化失败", perr)
	}
	// queued 步骤已同步 Cancel：持久化后写与 cmdCancelStep 同 ID 的取消 feed（失败仅告警，不回滚已生效取消）。
	for _, s := range queuedCancelled {
		if ferr := e.feedQueuedCancel(st, s); ferr != nil {
			warnings = append(warnings, feedOutcomeWarning(ferr))
		}
	}
	// 等待/派发/needs-human 的真实事件与 feed：只有仍在等待时才在这里记 waiting；若可立即 resume/needs-human，
	// 由 advance 写对应事实（同一 ActionID 的 waiting 事件仅在真实等待时存在）。
	advWarnings := e.advanceManualReworkRun(st)
	warnings = append(warnings, advWarnings...)
	cur := st.PendingManualRework
	if cur == nil {
		// 不应发生（advance 只在续改完成/终止时清空，而此处刚受理）；保守返回错误，不假称成功。
		return CommandResult{Accepted: false, RunID: st.ID, SessionID: st.SessionID, Status: "rejected", Reason: "人工打回待办在推进后丢失，状态不一致"}, fmt.Errorf("%w: pending manual rework lost after accept", ErrBadCommand)
	}
	res := CommandResult{
		RunID: st.ID, SessionID: st.SessionID, StepIDs: append([]string(nil), cur.CancelledStepIDs...),
		Status: cur.Status, Warnings: warnings, Data: manualReworkResultData(cur, st),
	}
	switch cur.Status {
	case manualReworkStatusNeedsHuman:
		res.Accepted = false
		res.Status = "needs-human"
		res.Reason = cur.Detail
		if res.Reason == "" {
			res.Reason = "人工打回需要人工处理（无更多原因）"
		}
		return res, fmt.Errorf("%w: %s", ErrBadCommand, res.Reason)
	case manualReworkStatusResumeQueued, manualReworkStatusDispatched:
		res.Accepted = true
		res.StepID = cur.ResumeStepID
		res.Status = "rework-dispatched"
		res.Reason = fmt.Sprintf("工作包 %s 人工打回已派发同成员原会话续改步骤 %s（不消耗自动打回轮次）", pkg.ID, cur.ResumeStepID)
		return res, nil
	default:
		res.Accepted = true
		res.Status = manualReworkStatusWaiting
		if len(cur.CancelledStepIDs) > 0 {
			res.Reason = fmt.Sprintf("工作包 %s 人工打回已受理：已请求取消在飞步骤 [%s]，等待 StopFacts/Scope Settled 证明后才创建续改步骤；当前未创建新 Writer", pkg.ID, strings.Join(cur.CancelledStepIDs, ", "))
		} else {
			res.Reason = fmt.Sprintf("工作包 %s 人工打回已受理，等待停证/写域条件后创建续改步骤；当前未创建新 Writer", pkg.ID)
		}
		// 真实等待：写一次 waiting 审计事件与 feed（按 action/status 确定性幂等）。
		warnings = append(warnings, e.manualReworkAudit(st, pkg, cur, manualReworkStatusWaiting, "")...)
		res.Warnings = warnings
		return res, nil
	}
}

// manualReworkNeedsHumanAtAccept 处理受理阶段取消 helper 本身失败（墓碑/RequestCancel 持久化失败）的如实归约：
// 已落盘的 PendingManualRework 记为 needs-human、pkg/run needs-human 写真实原因，保留墓碑/现场；返回 Accepted=false。
func (e *Engine) manualReworkNeedsHumanAtAccept(st *RunState, pkg *PackageState, pending *PendingManualRework, actionID, detail string) (CommandResult, error) {
	warnings := e.markManualReworkNeedsHuman(st, pkg, pending, detail)
	res := CommandResult{RunID: st.ID, SessionID: st.SessionID, Status: pkg.Status, Reason: pkg.Reason, Warnings: warnings}
	if pkg.Status != PkgNeedsHuman {
		res.Status = "needs-human"
	}
	return res, fmt.Errorf("%w: %s", ErrBadCommand, res.Reason)
}
