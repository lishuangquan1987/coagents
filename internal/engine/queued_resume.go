package engine

// canPreserveQueuedForRestart 报告 DisableAutoResumeQueued=true 重开时，一个未结束 run 的 queued 步骤
// 是否全部属于「等待尚未发布依赖、从未启动的工作包 initial 步骤」，可以在重开后仍保持 queued 并重新入队。
//
// 这是重启恢复里唯一的窄豁免：run 必须干净（未 finished/needs-human、无待处理人工打回，所有非 queued
// 步骤都是 done），且每个 queued 步骤必须是绑定真实工作包的 initial、从未启动、未交付、首轮、未请求取消，
// 所属包仍 pending/running。其 Depends 只允许三类：已 published；或 PkgPassed（等待用户确认合并/发布）；
// 或同一 run 中另一个同样 queued 的 initial 包（形成等待人工合并链的中间依赖）。每个 queued 步骤至少有一个
// 依赖尚未 published，且沿依赖边必须能在有限步内到达 PkgPassed 或 PkgPublished（环/断头/重复 queued 包
// 均不保留；旧无环校验的 CmdSubmitPackages 若形成 queued 环，仍走旧 interrupted/needs-human 策略）。
// 仍在 awaiting-review/reviewing/reworking/needs-human 等阶段的依赖不属于本豁免。
// 其它任何 queued（无工作包的旧手工步骤、rework/resume、finished/needs-human run、混合任何不符合者）都
// 保持旧策略转 interrupted/needs-human。保留的步骤在依赖发布前仍被 canAdmit 拒绝，重开本身不会启动它们；
// 之后只有用户/调用方显式合并并发布依赖，调度器才会按既有依赖/写域/成员锁规则准入它们。
func canPreserveQueuedForRestart(st *RunState) bool {
	if st == nil || st.Finished || st.NeedsHuman || st.PendingManualRework != nil {
		return false
	}
	queued := queuedStepsInOrder(st)
	if len(queued) == 0 {
		return false
	}
	for _, s := range st.Steps {
		if s == nil || (s.Status != StepQueued && s.Status != StepDone) {
			return false
		}
	}
	queuedPkgs := make(map[string]bool, len(queued))
	queuedByPkg := make(map[string]*Step, len(queued))
	for _, s := range queued {
		if _, dup := queuedByPkg[s.WorkPackageID]; dup {
			return false
		}
		queuedPkgs[s.WorkPackageID] = true
		queuedByPkg[s.WorkPackageID] = s
	}
	for _, s := range queued {
		if !isUnstartedPackageInitialWaitingOnDeps(st, s, queuedPkgs) {
			return false
		}
	}
	// 依赖链必须落到等待人工确认为止的 PkgPassed 或已 published；逐 queued 包做带 visiting 的 DFS，发现
	// 环即拒绝（不能把旧无环校验 flow 的非法 queued 环从 needs-human 变成静默 running）。
	for _, s := range queued {
		if !queuedDependencyChainReachesMergePoint(st, s.WorkPackageID, queuedByPkg, make(map[string]bool)) {
			return false
		}
	}
	return true
}

// isUnstartedPackageInitialWaitingOnDeps 判断单个 queued 步骤是否满足上述窄豁免的步骤条件。
func isUnstartedPackageInitialWaitingOnDeps(st *RunState, step *Step, queuedPkgs map[string]bool) bool {
	if st == nil || step == nil || step.Kind != StepKindInitial || step.WorkPackageID == "" || step.CancelRequested {
		return false
	}
	if !step.StartedAt.IsZero() || step.Delivered || step.Round != 0 || step.ReworkAttempt != 0 {
		return false
	}
	pkg := st.Packages[step.WorkPackageID]
	if pkg == nil || (pkg.Status != PkgPending && pkg.Status != PkgRunning) {
		return false
	}
	if len(step.Depends) == 0 {
		return false
	}
	hasUnpublished := false
	for _, depID := range step.Depends {
		if depID == step.WorkPackageID {
			return false
		}
		dep := st.Packages[depID]
		if dep == nil {
			return false
		}
		switch dep.Status {
		case PkgPublished:
			// 任一依赖已发布不单独构成阻断；只要还有未发布依赖，本步骤就仍处于依赖排队。
		case PkgPassed:
			// 依赖已审阅通过、登记待验收候选，等用户确认合并/发布后才能准入。
			hasUnpublished = true
		case PkgPending, PkgRunning:
			// 中间依赖仅允许是同一 run 中同样排队、未启动的 initial 包，整条链最终必须落到 PkgPassed 或
			// published；仍在审阅/打回等阶段的依赖不在此列，仍走旧的中断策略。
			if !queuedPkgs[depID] {
				return false
			}
			hasUnpublished = true
		default:
			return false
		}
	}
	return hasUnpublished
}

// queuedDependencyChainReachesMergePoint 从 queued 包 pkgID 出发沿 queued initial 步骤的 Depends 做 DFS：
// 每条依赖边只能是 PkgPublished、PkgPassed，或另一个同 run queued initial 包；所有路径都必须最终到达前两类
// 终态。visiting 用于环检测；空 Depends 不会走到这里（已由步骤条件拒绝）。
func queuedDependencyChainReachesMergePoint(st *RunState, pkgID string, queuedByPkg map[string]*Step, visiting map[string]bool) bool {
	if visiting[pkgID] {
		return false
	}
	step := queuedByPkg[pkgID]
	if step == nil {
		return false
	}
	visiting[pkgID] = true
	defer delete(visiting, pkgID)
	for _, depID := range step.Depends {
		dep := st.Packages[depID]
		if dep == nil {
			return false
		}
		switch dep.Status {
		case PkgPublished, PkgPassed:
			// 已到达发布终态或等待用户确认合并的终态，这条边成立。
		case PkgPending, PkgRunning:
			if queuedByPkg[depID] == nil {
				return false
			}
			if !queuedDependencyChainReachesMergePoint(st, depID, queuedByPkg, visiting) {
				return false
			}
		default:
			return false
		}
	}
	return true
}
