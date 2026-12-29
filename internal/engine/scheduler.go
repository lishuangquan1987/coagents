package engine

import (
	"context"
	"fmt"
	"strings"

	"coagents/internal/agent"
	"coagents/internal/worktree"
)

// scheduleAfterChange 在每次命令/事件归约后尝试启动可准入的排队步骤。
func (e *Engine) scheduleAfterChange() {
	// P7f：opt-in 自动终验在任何排队步骤准入之前建立确定性的只读 analyst 终验步（若已满足全部条件）。
	// 放在队列调度前，使其与普通步骤一样在同一轮被准入；幂等，且绝不改 package/gate 或自动 finish。
	e.advanceFinalVerdict()
	// 先处理重试清理、再按队列顺序启动 ready 的包/步骤
	for len(e.queue) > 0 {
		progress := false
		n := len(e.queue)
		for i := 0; i < n && i < len(e.queue); i++ {
			j := e.queue[i]
			st := e.runs[j.RunID]
			if st == nil {
				e.queue = append(e.queue[:i], e.queue[i+1:]...)
				i--
				n--
				continue
			}
			step := st.Steps[j.StepID]
			if step == nil || (step.Status != StepQueued) {
				e.queue = append(e.queue[:i], e.queue[i+1:]...)
				i--
				n--
				continue
			}
			ok, reason := e.canAdmit(st, step)
			if !ok {
				if reason != step.Reason {
					step.Reason = reason
				}
				continue
			}
			e.queue = append(e.queue[:i], e.queue[i+1:]...)
			i--
			n--
			if err := e.launchStep(st, step); err != nil {
				if p := st.PendingManualRework; p != nil && p.ResumeStepID == step.ID && step.Kind == StepKindResume {
					// J-1：人工打回的排队续改（resume-queued）由通用队列启动失败时，launchStep 可能已把步骤置 Running/
					// StartedAt/attempts 并预留写域（persistRun/AppendEvent 失败）。必须与 advance 直接启动路径同源收口：
					// abort 清理假 attempt、释放未启动写域预留、收口 StepNeedsHuman/WriteNone/Err；再走 needs-human 归约
					// （保留 pending/墓碑，不自动重派、不重复 feed）。普通步骤/自动 rework 仍走下方通用失败分支。
					e.abortManualResumeStep(st, step, err)
					_ = e.markManualReworkNeedsHuman(st, st.Packages[p.PackageID], p, fmt.Sprintf("人工打回续改步骤 %s 启动失败：%v", step.ID, err))
				} else {
					step.Status = StepNeedsHuman
					step.Err = err.Error()
					st.NeedsHuman = true
					st.Reason = err.Error()
					recordAutoReviewLaunchFailure(st, step, err.Error())
					if perr := e.persistRun(st.ID); perr != nil {
						step.Err += "; persist launch failure: " + perr.Error()
					}
					// 事件路径：启动失败的消息用确定 ID 幂等写入；feed 自身失败已写 feed.failed，不改变业务归约。
					// 若 launchStep 的 failStepLaunch 已写过同一 needs-human 消息（不同措辞），不重复追加导致 ID 冲突。
					if !e.feedHasMessage(st.ID, "feed-system-step-needs-human-"+step.ID) {
						_ = e.feedStepFailure(st, step, 0, 0, "")
					}
				}
			} else {
				progress = true
			}
		}
		if !progress {
			break
		}
	}
	// P4d-2：在队列调度后推进持久的人工打回（停证/写域已满足则创建并尝试准入 StepKindResume；始终在 loop 内同步、幂等）。
	// 覆盖 command 后、StepEvent/EvStopFacts、__step_finished/finishStep 后的自动推进；绝不在 run 外并发改状态。
	e.advancePendingManualRework()
}

// canAdmit 判断一个步骤当前是否可准入执行（成员互斥、写域/Unknown 互斥、tombstone、依赖已发布）。
func (e *Engine) canAdmit(st *RunState, step *Step) (bool, string) {
	if st.Finished {
		return false, "run 已结束，禁止再启动排队步骤"
	}
	if st.NeedsHuman && step.Status == StepQueued && step.Kind == StepKindRework {
		return false, "run 处于 needs-human，禁止自动派写者"
	}
	mb, hasMB := stMemberBinding(e.sessions[st.SessionID], step.MemberID)
	if hasMB && mb.Locked {
		return false, "成员存在未证实停止/副作用锁: " + mb.LockReason
	}
	// 1. 同 MemberID 同一时刻最多一个 in-flight Step：跨同会话所有 run（乃至其它 run）检查，不区分 ReadOnly。
	for _, otherRun := range e.runs {
		if otherRun.ID != st.ID && otherRun.SessionID != st.SessionID {
			// 同成员但不同会话也共享成员后端 session（若相同 BackendSessionID）则互斥
		}
		for _, other := range otherRun.Steps {
			if other == nil || other.ID == step.ID {
				continue
			}
			if other.Status != StepRunning && other.Status != StepCancelling {
				continue
			}
			sameMember := other.MemberID == step.MemberID
			sameBackend := step.BackendSessionID != "" && other.BackendSessionID == step.BackendSessionID
			if sameMember || sameBackend {
				return false, fmt.Sprintf("成员 %s 在 run %s 已有在飞步骤 %s（同一后端 session 不并发）", other.MemberID, otherRun.ID, other.ID)
			}
		}
	}
	// 1b. 共享 worktree 的审阅互斥：review（StepKindReview/TargetReview）与同一 worktree 内任何其它在飞
	// 步骤不得并发。只检查在飞（running/cancelling）状态——queued review 不得挡住正常步骤，多个 queued
	// review 由 scheduleAfterChange 依次准入（先到先跑，其余看到在飞 review 等待），不会互锁。若允许并发，
	// 共享 outbox 的 foreignBefore/foreignAfter 会把并发步骤的正常写入误归因给 review（越权→needs-human/
	// lock reviewer），review 的 outbox 写入也会污染其它步骤。
	for _, otherRun := range e.runs {
		for _, other := range otherRun.Steps {
			if other == nil || (otherRun.ID == st.ID && other.ID == step.ID) {
				continue
			}
			if other.Status != StepRunning && other.Status != StepCancelling {
				continue
			}
			wt := stepWorktreeIdentity(step)
			if wt == "" || wt != stepWorktreeIdentity(other) {
				continue
			}
			if stepIsReview(step) || stepIsReview(other) {
				return false, fmt.Sprintf("同一 worktree %s 的审阅步骤与在飞步骤 %s 互斥（共享 outbox/候选阅读不得并发）", wt, other.ID)
			}
		}
	}
	// 2. 依赖必须已批准且成功合并到 mission（published）
	for _, dep := range step.Depends {
		depPkg := st.Packages[dep]
		if depPkg == nil {
			return false, "依赖包不存在: " + dep
		}
		if depPkg.Status != PkgPublished {
			return false, fmt.Sprintf("依赖包 %s 尚未审查通过并合并发布（当前 %s）", dep, depPkg.Status)
		}
		// 若配置了真实 Git mission 分支引用（refs/heads/...）且包携带真实 Git 合并 OID，则核验祖先关系。
		// 外部显式 Publish 命令（或 Task 13 publication.go）给出的非 Git OID 凭据不在这里重新用 git 猜测。
		repo := firstNonEmpty(st.Repo, e.repo)
		mref := firstNonEmpty(st.MissionRef, e.missionRef)
		if repo != "" && mref != "" && isHexGitOID(depPkg.MergeCommit) {
			if !worktree.IsMergedInto(context.Background(), repo, depPkg.MergeCommit, mref) {
				return false, "依赖包合并提交不在当前 mission 分支祖先链上: " + dep
			}
		}
	}
	// 3. 写域冲突：覆盖当前 run 以及同会话/同 repo（其它未完结 run）的在飞步骤。
	for _, otherRun := range e.runs {
		if otherRun.ID != st.ID {
			sameSession := otherRun.SessionID != "" && otherRun.SessionID == st.SessionID
			sameRepo := st.Repo != "" && otherRun.Repo == st.Repo
			if !sameSession && !sameRepo {
				continue
			}
		}
		for _, other := range otherRun.Steps {
			if other == nil || other.ID == step.ID || (other.Status != StepRunning && other.Status != StepCancelling) {
				continue
			}
			// 同 worktree 写者互斥
			if step.Worktree != "" && step.Worktree == other.Worktree && !step.ReadOnly && !other.ReadOnly {
				return false, "同一 worktree 已有在飞写者: " + other.ID
			}
			// Unknown 写域屏障：Complete=false 绝不因 ReadOnly 豁免并行
			if !step.ActionPlan.WriteKeys.Complete || !other.ActionPlan.WriteKeys.Complete {
				return false, fmt.Sprintf("与在飞步骤 %s 存在 Unknown 写域屏障（不可证明不相交）", other.ID)
			}
			if ok, why := ScopeDomainsDisjoint(step.ActionPlan.WriteKeys, other.ActionPlan.WriteKeys); !ok {
				return false, fmt.Sprintf("与在飞步骤 %s 写域重叠: %s", other.ID, why)
			}
			// 读域未知时，只要任一方声明了写键，就不能证明它不会读到在飞写者正在改的文件。
			if !step.ActionPlan.ReadKeys.Complete || !other.ActionPlan.ReadKeys.Complete {
				otherHasWrites := len(other.ActionPlan.WriteKeys.Keys) > 0
				stepHasWrites := len(step.ActionPlan.WriteKeys.Keys) > 0
				if (stepHasWrites && !other.ActionPlan.ReadKeys.Complete) || (otherHasWrites && !step.ActionPlan.ReadKeys.Complete) ||
					(!step.ActionPlan.ReadKeys.Complete && otherHasWrites) || (!other.ActionPlan.ReadKeys.Complete && stepHasWrites) {
					return false, fmt.Sprintf("读域 Unknown（Complete=false）与在飞写步骤 %s 不可证明不相交", other.ID)
				}
				continue
			}
			if ok, _ := ScopeDomainsDisjoint(step.ActionPlan.ReadKeys, other.ActionPlan.WriteKeys); !ok {
				return false, fmt.Sprintf("读域与在飞步骤 %s 写域重叠", other.ID)
			}
			if ok, _ := ScopeDomainsDisjoint(other.ActionPlan.ReadKeys, step.ActionPlan.WriteKeys); !ok {
				return false, fmt.Sprintf("写域与在飞步骤 %s 读域重叠", other.ID)
			}
		}
	}
	// 4. 持久化 tombstone（含已 Abandoned 但未解除）跨 run/跨会话阻断
	if tsList, err := e.scopes.Store().LoadTombstones(); err == nil {
		for _, ts := range tsList {
			if ts.Phase == ScopePhaseSettled || allTombstoneKeysReleased(ts) {
				continue
			}
			if ts.Phase == ScopePhaseCancelling || ts.Phase == ScopePhaseAbandoned {
				// 取消未证实/放弃等待 tombstone 只阻断写域相交或 Unknown 写域的新写者，同成员锁也阻断
				if ts.Member == string(step.MemberID) {
					return false, "成员存在未解除的取消/放弃 tombstone: " + ts.IntentID
				}
				if step.ReadOnly {
					return false, "存在未证实停止 tombstone，阻断共享调用: " + ts.IntentID
				}
				if !step.ActionPlan.WriteKeys.Complete {
					return false, "新步骤写域 Unknown 且存在未证实停止 tombstone"
				}
				for _, okKey := range ts.WriteKeys {
					for _, k := range step.ActionPlan.WriteKeys.Keys {
						if domainKeysConflict(k, okKey) {
							return false, fmt.Sprintf("写键与未解除 tombstone %s 冲突", ts.IntentID)
						}
					}
				}
				if ts.UnknownWrite {
					return false, "未证实停止 tombstone 写域 Unknown，阻断新写入: " + ts.IntentID
				}
				continue
			}
			if ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
				return false, "存在 Unknown 写域 tombstone，阻断新写入: " + ts.IntentID
			}
			// 显式共享 ScopeDir 时，其它数据根的 salted 预留（phase=Reserved 且仓库可证明为另一仓库）
			// 不按成员名阻断本根写者：否则旧数据根 awaiting-merge 的 active 预留会全局挡住新数据根（不同仓库）
			// 的调度，让命名空间隔离在最常见场景失效。只跳过成员级阻断，仍须通过下方写键冲突检查与 Unknown 屏障；
			// 同仓库（含大小写/junction/symlink 别名同一物理仓库，reposProvablyDifferent=false）、legacy 未命名空间、
			// Cancelling/Abandoned 仍走原有保守阻断。
			// 判定顺序：先做廉价的 namespace/成员比较再 canonicalize（EvalSymlinks+stat 较贵，同根墓碑在
			// namespace 相等时短路）；crossRootOnly 只被下面两个 ts.Member==step.MemberID 分支消费，故先要求同成员。
			tsNS := scopeIntentIDNamespace(ts.IntentID)
			crossRootOtherRepo := e.scopeIntentNamespace != "" && ts.Phase == ScopePhaseReserved &&
				ts.Member == string(step.MemberID) && ts.RepoIdentity != "" &&
				tsNS != "" && tsNS != e.scopeIntentNamespace &&
				reposProvablyDifferent(ts.RepoIdentity, canonicalRepoIdentity(st))
			// 正常完成步骤的有限写域预留：同成员下一写者继承（成员互斥已保证串行），跨成员按路径冲突检查。
			// Unknown 已在上面先阻断，不能被“同成员某步完成”提前豁免。
			if ts.Member == string(step.MemberID) && !crossRootOtherRepo && e.tombstoneFromDoneStep(ts.IntentID) {
				continue
			}
			if ts.Member != "" && ts.Member == string(step.MemberID) && !step.ReadOnly && !crossRootOtherRepo {
				return false, "成员存在未解除的写域 tombstone: " + ts.IntentID
			}
			cand := step.ActionPlan.WriteKeys
			if !cand.Complete {
				return false, "新步骤写域 Unknown 且存在未解除 tombstone"
			}
			for _, k := range cand.Keys {
				for _, okKey := range ts.WriteKeys {
					if domainKeysConflict(k, okKey) {
						return false, fmt.Sprintf("写键与未解除 tombstone %s 冲突", ts.IntentID)
					}
				}
			}
		}
	}
	// 5. 业务 run meta 中的 tombstone（如取消时 AddTombstone 写入的未释放占位）双源核对。
	for _, r := range e.runs {
		if r.ID != st.ID && r.SessionID != st.SessionID && (st.Repo == "" || r.Repo != st.Repo) {
			continue
		}
		tsList, err := e.st.OpenTombstones(r.ID)
		if err != nil {
			continue
		}
		for _, ts := range tsList {
			if ts.Released {
				continue
			}
			// 只有取消未证实/Unknown 类 store tombstone 持续阻断；正常完成步骤未显式释放的审计占位不跨域阻断
			isCancelTS := strings.Contains(ts.Reason, "取消") || strings.Contains(ts.Reason, "未证实")
			if !isCancelTS {
				continue
			}
			// 若该 tombstone 属于已确认 ProvenStopped 的非 Abandoned 步骤则放行
			if e.storeTombstoneResolved(ts.ID) {
				continue
			}
			if step.ReadOnly {
				if ts.DomainKind == "unknown" {
					return false, "存在未释放的 Unknown run tombstone，阻断共享调用: " + ts.ID
				}
				continue
			}
			if ts.DomainKind == "unknown" {
				return false, "存在未释放的 Unknown run tombstone: " + ts.ID
			}
			if res := ts.Resource; res != "*" && res != "" {
				for _, k := range step.ActionPlan.WriteKeys.Keys {
					if k.Kind == "path" && (pathScopeCovers(NormalizeScopePath(res), NormalizeScopePath(k.Resource)) ||
						pathScopeCovers(NormalizeScopePath(k.Resource), NormalizeScopePath(res))) {
						return false, "写路径与未释放 run tombstone 冲突: " + ts.ID
					}
				}
			}
		}
	}
	return true, ""
}

// stepIsReview 判断步骤是否审阅步骤；自动审阅同时携带 StepKindReview 与 TargetReview。
func stepIsReview(s *Step) bool {
	return s != nil && (s.Kind == StepKindReview || s.TargetReview)
}

// stepWorktreeIdentity 返回步骤实际运行的 worktree（优先 Worktree，缺失回退 Cwd）；空串表示未知。
func stepWorktreeIdentity(s *Step) string {
	if s == nil {
		return ""
	}
	return firstNonEmpty(s.Worktree, s.Cwd)
}

func (e *Engine) storeTombstoneResolved(id string) bool {
	// 检查该 store tombstone ID（格式 intentID 或 intentID:key）对应的步骤是否已证实停止且非 Abandoned
	for _, st := range e.runs {
		for _, s := range st.Steps {
			scopeID := scopeIntentID(s)
			if id != scopeID && !strings.HasPrefix(id, scopeID+":") {
				continue
			}
			if s.CancelRequested {
				if ts, ok, err := e.scopes.Tombstone(scopeID); err == nil && ok && ts.HasStopFacts {
					if EvaluateStopProof(ts.StopFacts).Stopped && ts.Phase != ScopePhaseAbandoned {
						return true
					}
				}
			}
		}
	}
	return false
}

func allTombstoneKeysReleased(ts ScopeTombstone) bool {
	if ts.Phase == ScopePhaseAbandoned || len(ts.WriteKeys) == 0 || ts.UnknownWrite {
		return false
	}
	rel := make(map[string]bool, len(ts.ReleasedScopes))
	for _, r := range ts.ReleasedScopes {
		rel[r] = true
	}
	for _, k := range ts.WriteKeys {
		if !rel[DomainScopeRef(k)] {
			return false
		}
	}
	return true
}

func (e *Engine) tombstoneFromDoneStep(intentID string) bool {
	for _, st := range e.runs {
		for _, s := range st.Steps {
			if scopeIntentID(s) == intentID {
				if s.Status == StepDone && !s.CancelRequested {
					return true
				}
			}
		}
	}
	return false
}

func stMemberBinding(sess *SessionState, m agent.MemberID) (MemberBinding, bool) {
	if sess == nil || sess.Bindings == nil {
		return MemberBinding{}, false
	}
	b, ok := sess.Bindings[string(m)]
	return b, ok
}

func (e *Engine) enqueueStep(st *RunState, step *Step) {
	step.Status = StepQueued
	e.seq++
	e.queue = append(e.queue, &queuedJob{RunID: st.ID, StepID: step.ID, Spec: step.StepSpec, Seq: e.seq})
}

// Deprecated: P7c 起自动审阅只走 dispatchAutoReviews → buildReviewPrompt → submitAutoShardReview（带
// ShardID/ReviewRound 与真实 gate 收齐）；本旧 helper 保留仅为历史定义、生产路径不再调用（其非确定审阅者选择、
// reviewer binding cwd 与非 gated 派审语义不安全）。
func (e *Engine) enqueueReviewForPackage(st *RunState, pkg *PackageState) {
	// 为打回包派独立 review 步骤（若已有该包 reviewer step 在跑则不重复）
	for _, s := range st.Steps {
		if s.WorkPackageID == pkg.ID && s.Kind == StepKindReview &&
			(s.Status == StepRunning || s.Status == StepQueued || s.Status == StepCancelling) {
			return
		}
	}
	revMember := pkg.ReviewMember
	if revMember == "" {
		for id, b := range e.sessions[st.SessionID].Roles {
			if b.RoleID == "reviewer" || strings.Contains(string(b.Member), "reviewer") {
				revMember = b.Member
				_ = id
				break
			}
		}
	}
	if revMember == "" {
		return
	}
	mb := e.sessions[st.SessionID].Bindings[string(revMember)]
	e.seq++
	spec := StepSpec{
		ID:               fmt.Sprintf("review-%s-%d", pkg.ID, e.seq),
		RunID:            st.ID,
		SessionID:        st.SessionID,
		MemberID:         revMember,
		RoleID:           "reviewer",
		Cwd:              firstNonEmpty(mb.Worktree, st.Cwd),
		Worktree:         firstNonEmpty(mb.Worktree, st.Cwd),
		WorkPackageID:    pkg.ID,
		Round:            pkg.ReworkRounds,
		AgentID:          mb.AgentID,
		Driver:           mb.Driver,
		Entry:            mb.Entry,
		EntryVersion:     mb.EntryVersion,
		BackendSessionID: mb.BackendSessionID,
		Prompt:           fmt.Sprintf("请审查工作包 %s 的最新提交（第 %d 轮打回后或复审），只输出符合 schema 的 review.json。", pkg.ID, pkg.ReworkRounds),
		Kind:             StepKindReview,
		Origin:           originForSession(mb.BackendSessionID),
		ActionPlan: agent.ActionPlan{
			ID:        fmt.Sprintf("plan-review-%d", e.seq),
			MemberID:  string(revMember),
			WriteKeys: agent.DomainSet{Complete: true, Keys: nil},
		},
		Owns:              pkg.Owns,
		TargetReview:      true,
		ReadOnly:          true,
		FrozenRulesDigest: e.sessions[st.SessionID].RulesDigest,
	}
	fillRoleStepSpec(&spec, e.sessions[st.SessionID], revMember)
	s := &Step{StepSpec: spec, Status: StepQueued, WriteState: WriteUnknown, CreatedAt: nowUTC()}
	st.Steps[s.ID] = s
	st.StepOrder = append(st.StepOrder, s.ID)
	pkg.Status = PkgReviewing
	pkg.ActiveStepID = s.ID
	e.enqueueStep(st, s)
}

func isHexGitOID(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

func originForSession(backendSession string) string {
	if backendSession == "" {
		return "new"
	}
	return "resume"
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
