package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"coagents/internal/store"
	"coagents/internal/verdict"
)

// R107 main=auto 生产闭环：仅在冻结 merge.main=auto、run 显式 opt-in finalVerdict:true 且权威终验逐 AC
// pass 已落盘后，Engine 才调用既有 PublicationManager.MergeMain 把本 run 的 mission 合回工作区主分支。
// work=manual/main=manual 旧路径、无终验 opt-in、终验 fail/无效/缺失一律不触碰主分支；库层仍逐项校验
// 授权摘要、终验 verdict、目标分支/原 HEAD 未漂移、主目录干净、MERGE_HEAD 与 --no-ff 两父/树。
// 失败（脏目录/漂移/冲突/无经验证的终验等）一律 needs-human + 原因 + 确定性 system feed + main merge 审计事件，
// 绝不绕过门禁或自动重试。main=auto 不改变 run.finish 语义（仍须显式结束）。
// 崩溃窗口：终验 pass 已持久化但合回未执行时，重启 loadFromDisk 末尾 replayAutoMainMerges 补执行一次；
// 已落 MainMergeStatus 的 run 不再重复尝试。
const (
	autoMainMergeFeedKind = "main-merge"
)

// attemptAutoMainMerge 是终验 pass 后与重启恢复共用的唯一自动 main 合并入口。
// 条件不满足（终验非 pass、非 main=auto、非 opt-in、已有结果）直接 no-op。返回的错误仅代表收尾（feed/持久化）
// 失败；真实 Git 合并结果已写进 RunState.MainMergeStatus/SHA/Reason，调用方不得把错误当“合并未发生”。
func (e *Engine) attemptAutoMainMerge(st *RunState) error {
	if st == nil || st.Finished || !st.FinalVerdictRequested || st.FinalVerdictOverall != "pass" ||
		st.MainMergeStatus != "" || st.NeedsHuman {
		return nil
	}
	if e.autoMainMergeTestHook != nil && e.autoMainMergeTestHook(st) {
		return nil // 仅测试注入：模拟 pass 已落盘但自动合回前进程退出（恢复路径会用 nil hook 重开）
	}
	sess := e.sessions[st.SessionID]
	if sess == nil {
		return e.recordAutoMainMerge(st, PublishNeedsHuman, "", "缺少冻结会话，无法解析 merge.main=auto，未执行 main 合并", false, "", "")
	}
	fm, err := frozenRunMerge(st, sess)
	if err != nil {
		return e.recordAutoMainMerge(st, PublishNeedsHuman, "", "冻结 merge 配置无法解析，未执行 main=auto 合并: "+err.Error(), false, "", "")
	}
	if fm.Main != MergeModeAuto {
		return nil
	}
	// 通过了终验的 run 必须能证明“合回哪个主分支/从哪个原 HEAD 起步”：缺失（detached HEAD、旧数据或
	// 初始化未完成）不能凭当前 HEAD 重新猜，一律交人。
	if st.MainDir == "" || st.MainTargetRef == "" || st.MainBaseHead == "" {
		return e.recordAutoMainMerge(st, PublishNeedsHuman, "",
			"main=auto 未执行：未记录原始主分支/原 HEAD（可能是 detached HEAD 或运行初始化未完成），无法证明目标未漂移", false, "", "")
	}
	raw, rerr := autoMainMergeVerdictRaw(st)
	if rerr != nil {
		return e.recordAutoMainMerge(st, PublishNeedsHuman, "", "main=auto 未执行："+rerr.Error(), false, "", "")
	}
	repo, missionRef, berr := e.validateRunMissionBinding(st)
	if berr != nil {
		return e.recordAutoMainMerge(st, PublishNeedsHuman, "", "main=auto 未执行："+berr.Error(), false, "", "")
	}
	policyDigest := strings.TrimSpace(sess.RulesDigest)
	if policyDigest == "" {
		if len(bytes.TrimSpace(sess.FrozenRulesJSON)) > 0 {
			policyDigest = store.DigestBytes(sess.FrozenRulesJSON)
		} else {
			policyDigest = store.DigestBytes(mustJSON(sess.FrozenRules))
		}
	}
	pm, perr := e.publicationManagerForRun(st, sess, fm, repo, missionRef)
	if perr != nil {
		return e.recordAutoMainMerge(st, PublishNeedsHuman, "", "main 合并器初始化失败："+perr.Error(), false, "", "")
	}
	// Confirmed=true 的授权来源是显式冻结的 main=auto + 本次 run 经权威校验的终验 pass（不是每轮 UI 点击）；
	// manual 仍由库层在任何调用前直接拒绝，绝不会被本入口触发。
	actionID := "main-auto-" + st.ID + "-" + shortSHA(st.FinalVerdictDigest)
	req := MainMergeRequest{
		MainDir:           st.MainDir,
		TargetRef:         st.MainTargetRef,
		ExpectedHead:      st.MainBaseHead,
		MissionRef:        missionRef,
		VerdictJSON:       raw,
		KnownACs:          append([]string(nil), st.FinalVerdictACs...),
		PolicyDigest:      policyDigest,
		MergePolicyDigest: policyDigest,
		ActionID:          actionID,
		Confirmed:         true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), autoMergeTimeout)
	defer cancel()
	dec, mergeErr := pm.MergeMain(ctx, req)
	if dec.Merged && dec.MergeSHA != "" {
		if mergeErr != nil {
			// Git 事实已合并并验证；但审计/幂等落盘失败必须如实交人，不假装全成功。
			return e.recordAutoMainMerge(st, PublishMerged, dec.MergeSHA, "",
				true, "main 已自动合回（merge commit "+dec.MergeSHA+"），但收尾报错需人工对账："+mergeErr.Error(), actionID)
		}
		return e.recordAutoMainMerge(st, PublishMerged, dec.MergeSHA, "", true, "", actionID)
	}
	status := dec.Status
	if status == "" {
		status = PublishNeedsHuman
	}
	if status == PublishMerged {
		status = PublishNeedsHuman
	}
	reason := dec.Reason
	if reason == "" && mergeErr != nil {
		reason = mergeErr.Error()
	}
	if reason == "" {
		reason = "main=auto 未完成（status=" + status + "）"
	}
	if len(dec.Conflicts) > 0 {
		reason += "；冲突文件：" + strings.Join(dec.Conflicts, ", ")
	}
	return e.recordAutoMainMerge(st, status, dec.MergeSHA, reason, false, "", actionID)
}

// recordAutoMainMerge 持久化 main 合并唯一结果并写确定性 system feed；生命周期与失败原因只来自真实
// MergeMain 决策/校验结果，不伪造合并成功或 merge ref。warning 仅在 Git 已合并但收尾失败时提供。
// mergeActionID 非空表示曾调用库层：按 ActionID 查 merge 事件是否存在，存在不重复补记；库层在审计点之前
// 提前返回错误（event seq 读取/git status/rev-parse 失败等）时由这里补记 refused；查询/写入失败本身也作为
// 收尾错误交人。空 ActionID 表示失败发生在调用库层之前，同样补记 refused。
func (e *Engine) recordAutoMainMerge(st *RunState, status, sha, reason string, merged bool, warning, mergeActionID string) error {
	st.MainMergeStatus = status
	st.MainMergeSHA = sha
	st.MainMergeReason = reason
	var body string
	var feedErr, persistErr, auditErr error
	if merged {
		body = fmt.Sprintf("main=auto 已自动把 mission 分支 %s 合回主分支 %s（merge commit %s）。权威终验已逐 AC pass（digest %s）；原主 HEAD %s 未漂移且主工作目录干净。run 不自动结束，仍需显式 run.finish。",
			st.MissionRef, st.MainTargetRef, sha, st.FinalVerdictDigest, st.MainBaseHead)
		if warning != "" {
			st.MainMergeReason = warning
			body += " 收尾告警：" + warning
			st.NeedsHuman = true
			appendMainMergeReason(st, warning)
		}
	} else {
		st.NeedsHuman = true
		appendMainMergeReason(st, "main=auto 未完成，需人工处理："+reason)
		body = fmt.Sprintf("main=auto 未完成（status=%s）：%s。终验 pass 事实保留，不自动重试、不绕过门禁，需人工处理。", status, reason)
	}
	refs := feedRefs(st.FinalVerdictStepID, "detail:"+st.ID)
	m := FeedProjector{}.System(st.ID, autoMainMergeFeedKind, body, refs)
	m = feedMessageWithID(m, "feed-system-main-merge-"+status+"-"+st.ID+"-"+feedFactHash(status, sha, reason, warning))
	feedErr = e.appendFeedMessage(st, m, string(st.FinalVerdictMember))
	// 正常进入库层并走到审计点的尝试由 PM 写 merge 事件；库层审计点之前提前返回的错误与 helper 前置拒绝
	// 在这里按 ActionID 检查后补记恰一条；不改写/不重复 PM 已写事件。
	if e.st != nil {
		recordNeeded := true
		if mergeActionID != "" {
			found, lerr := e.mainMergeAuditEventExists(st.ID, mergeActionID)
			if lerr != nil {
				auditErr = fmt.Errorf("检查 main merge 审计事件失败: %w", lerr)
				recordNeeded = false
			} else {
				recordNeeded = !found
			}
		}
		if recordNeeded {
			label := "refused"
			if merged {
				label = "done"
			}
			_, aerr := e.st.AppendEvent(st.ID, store.EventRecord{
				Kind: "merge", Body: "main merge " + label,
				Data: mustJSON(map[string]any{
					"source": "", "sourceBranch": st.MissionRef, "targetRef": st.MainTargetRef,
					"originH": st.MainBaseHead, "commit": sha, "mergeCommit": sha,
					"actionId": mergeActionID, "status": label, "reason": reason, "conflicts": []string{},
				}),
			})
			auditErr = errors.Join(auditErr, aerr)
		}
	}
	persistErr = e.persistRun(st.ID)
	return errors.Join(persistErr, feedErr, auditErr)
}

// mainMergeAuditEventExists 只读扫描本 run 的 merge 事件：按库层写入的 actionId 字段判断该次 main 合并
// 是否已经留下审计（用于库层提前返回或收尾失败时不重复补记）。
func (e *Engine) mainMergeAuditEventExists(runID, actionID string) (bool, error) {
	js, err := e.st.ReadEvents(runID)
	if err != nil {
		return false, err
	}
	for _, rec := range js.Records {
		if rec.Kind != "merge" || !strings.HasPrefix(rec.Body, "main merge ") {
			continue
		}
		var data map[string]any
		if json.Unmarshal(rec.Data, &data) != nil {
			continue
		}
		if id, _ := data["actionId"].(string); id == actionID {
			return true, nil
		}
	}
	return false, nil
}

// noteAutoMainMergeFinishError 在 main 合并已完成/已拒绝后把 feed/持久化收尾失败显式归入 needs-human，
// 保留真实 MainMerge 结果字段，不把收尾告警吞掉；随后由调用方/外层 finishStep 再持久化。
func (e *Engine) noteAutoMainMergeFinishError(st *RunState, err error) {
	if err == nil || st == nil {
		return
	}
	st.NeedsHuman = true
	appendMainMergeReason(st, "main 合并收尾警告："+err.Error())
	_ = e.persistRun(st.ID)
}

func appendMainMergeReason(st *RunState, reason string) {
	reason = strings.TrimSpace(reason)
	if reason == "" || strings.Contains(st.Reason, reason) {
		return
	}
	if st.Reason == "" {
		st.Reason = reason
		return
	}
	st.Reason += "；" + reason
}

// autoMainMergeVerdictRaw 从终验步唯一权威 ArtifactRecord 读 verdict.json 并再次核对 SHA/终验 digest/
// 严格 ValidateVerdict/逐 AC pass；只信任权威副本，不读 canonical handoff，也不信调用方口头结论。
func autoMainMergeVerdictRaw(st *RunState) ([]byte, error) {
	if st == nil || st.FinalVerdictStepID == "" || len(st.FinalVerdictACs) == 0 {
		return nil, errors.New("缺少终验步或冻结 KnownACs，无法证明逐 AC pass")
	}
	step := st.Steps[st.FinalVerdictStepID]
	if step == nil {
		return nil, fmt.Errorf("终验步骤 %s 不存在", st.FinalVerdictStepID)
	}
	var recs []ArtifactRecord
	for _, a := range step.Artifacts {
		if a.Name == "verdict.json" {
			recs = append(recs, a)
		}
	}
	if len(recs) != 1 {
		return nil, fmt.Errorf("终验步骤 %s 的权威 outbox 产物中 verdict.json 必须恰有 1 份，实际 %d", step.ID, len(recs))
	}
	rec := recs[0]
	if rec.StepID != "" && rec.StepID != step.ID {
		return nil, fmt.Errorf("verdict.json 的 ArtifactRecord.StepID=%s 不属于终验步骤 %s", rec.StepID, step.ID)
	}
	readPath := finalVerdictAuthoritativeReadPath(rec)
	if readPath == "" || rec.SHA256 == "" {
		return nil, errors.New("verdict.json 的 ArtifactRecord 缺少权威 SnapshotPath/Path/SHA256")
	}
	raw, err := os.ReadFile(readPath)
	if err != nil {
		return nil, fmt.Errorf("读取 verdict.json 权威副本失败: %w", err)
	}
	actual := store.DigestBytes(raw)
	if actual != rec.SHA256 {
		return nil, fmt.Errorf("verdict.json 的 SHA256 与 ArtifactRecord 不一致（记录 %s，实际 %s）", rec.SHA256, actual)
	}
	if st.FinalVerdictDigest == "" || actual != st.FinalVerdictDigest {
		return nil, fmt.Errorf("verdict.json 权威 SHA256（%s）与 RunState.FinalVerdictDigest（%q）不一致", actual, st.FinalVerdictDigest)
	}
	v, err := verdict.ValidateVerdict(raw, st.FinalVerdictACs)
	if err != nil {
		return nil, fmt.Errorf("最终 verdict.json 严格校验失败: %w", err)
	}
	if v.Overall != "pass" || len(v.Items) == 0 {
		return nil, errors.New("verdict overall 非 pass 或为空，拒绝 main=auto")
	}
	for _, it := range v.Items {
		if !it.Pass {
			return nil, fmt.Errorf("AC %s 未通过，拒绝 main=auto", it.AC)
		}
	}
	return raw, nil
}

// replayAutoMainMerges 在重启加载完成、终验步/终验 pass 恢复推进后调用：仅对“冻结 main=auto、终验 pass
// 已落盘、尚未记录 main 合并结果、非 needs-human 且未 Finished”的 run 补执行一次自动 main 合并（等价崩溃
// 窗口续做）。会话缺失不静默跳过：attempt 会按与终验当场路径一致的失败归约写 needs-human/feed/审计。
// 已写入 MainMergeStatus 的 run 直接跳过；失败的收尾错误显式归入 needs-human，不循环重试。
func (e *Engine) replayAutoMainMerges() {
	ids := make([]string, 0, len(e.runs))
	for id := range e.runs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		st := e.runs[id]
		if st == nil || !st.FinalVerdictRequested || st.FinalVerdictOverall != "pass" ||
			st.MainMergeStatus != "" || st.NeedsHuman {
			continue
		}
		// attempt 自身会解析冻结 merge 配置并在 manual 时 no-op；缺会话/解析失败/缺快照则按失败交人，保持
		// 与终验 pass 当场的现场路径一致。
		if err := e.attemptAutoMainMerge(st); err != nil {
			e.noteAutoMainMergeFinishError(st, err)
		}
	}
}
