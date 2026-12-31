package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
	"coagents/internal/verdict"
)

// AgentRunner 把真实 agent.Agent 适配为 Engine 的 Runner 接口。
// Gate 是写域准入门：真实装配路径必须配置（用 NewScopeAdmitGate 适配 ScopeManager）；
// 未配置时 Run 拒绝启动任何步骤（fail-closed，不得静默放行），测试夹具须显式注入测试 gate。
type AgentRunner struct {
	Agents map[string]agent.Agent
	Gate   agent.AdmitGate
}

// NewAgentRunner 创建基于 agent.Agent 注册表的 Runner；key 为 AgentID 或 "default"。
func NewAgentRunner(agents map[string]agent.Agent) *AgentRunner {
	return &AgentRunner{Agents: agents}
}

// Run 调用对应 agent.Agent.Run，将流式事件转发到 emit，并汇总终结 StepResult。
// 若 agent 实现 FactsAgent/LastStopFactsAgent，则只采纳 ObservedAt 非零的停止事实到
// StepResult.StopFacts；Delivered/ReviewRaw 不由 Runner 伪造。
// 未配置写域准入门时拒绝启动（fail-closed），绝不静默放行真实驱动执行。
func (r *AgentRunner) Run(ctx context.Context, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
	if r.Gate == nil {
		return StepResult{WriteState: WriteUnknown},
			fmt.Errorf("AgentRunner 未配置写域准入门（scope admission gate），拒绝启动步骤 %s", spec.ID)
	}
	// 只认精确 AgentID 或显式的 "default" 回退；只有一个 agent 不等于它可以被任意未知 AgentID 借用。
	ag := r.Agents[spec.AgentID]
	if ag == nil {
		ag = r.Agents["default"]
	}
	if ag == nil {
		return StepResult{ErrKind: "", WriteState: WriteUnknown}, errors.New("no agent registered for agentID " + spec.AgentID)
	}
	evCh := make(chan agent.Event, 128)
	type runOutcome struct {
		res   agent.Result
		err   error
		facts *agent.StopFacts
	}
	done := make(chan runOutcome, 1)
	rolePrompt := firstNonEmpty(spec.RolePrompt, spec.Prompt)
	if (spec.Kind == StepKindReview || strings.Contains(spec.RolePrompt, "review.json")) && len(spec.Schema) == 0 {
		if sc, err := verdict.SchemaByName("review"); err == nil {
			spec.Schema = sc
		}
	}
	go func() {
		req := agent.Request{
			SessionID: spec.BackendSessionID, MemberID: string(spec.MemberID),
			Cwd: firstNonEmpty(spec.Worktree, spec.Cwd), Prompt: spec.Prompt,
			Role: agent.RoleSpec{
				Prompt: rolePrompt, Sandbox: agent.SandboxPolicy(spec.Sandbox),
				Approval: agent.ApprovalPolicy(spec.Approval),
				Schema:   spec.Schema, Owns: append([]string(nil), spec.RoleOwns...),
			},
			Schema: spec.Schema, Sandbox: agent.SandboxPolicy(spec.Sandbox),
			Approval: agent.ApprovalPolicy(spec.Approval), Model: spec.Model,
			// I4：注入写域准入门与步骤作用域上下文；驱动在每次真实 tool/RPC/进程/模型回合前调用。
			// IntentID 仅在本步确实持有写域预留时非空（launchStep 填充），无预留步骤传空避免误判。
			RunID: spec.RunID, IntentID: spec.ScopeIntentID,
			RepoIdentity: spec.RepoIdentity, Plan: spec.ActionPlan, Gate: r.Gate,
		}
		var (
			res   agent.Result
			err   error
			facts *agent.StopFacts
		)
		if fa, ok := ag.(agent.FactsAgent); ok {
			// 驱动直接报告本轮停止事实；只有真正观测到（ObservedAt 非零）才采纳，
			// 零值/NewStopFacts() 的前置拒绝不得伪装成「已观测」。
			var f agent.StopFacts
			res, f, err = fa.RunWithFacts(ctx, req, evCh)
			if !f.ObservedAt.IsZero() {
				facts = &f
			}
		} else {
			res, err = ag.Run(ctx, req, evCh)
			// 只提供 LastStopFacts 的驱动（ACP）在 Run 结束后取回本轮事实；
			// 驱动须在 Run 开始时重置，避免把上一次取消的旧事实带进本轮。
			if la, ok := ag.(agent.LastStopFactsAgent); ok {
				if f := la.LastStopFacts(); !f.ObservedAt.IsZero() {
					facts = &f
				}
			}
		}
		close(evCh)
		done <- runOutcome{res: res, err: err, facts: facts}
	}()
	var finalText string
	writeState := WriteUnknown
	for ev := range evCh {
		if ev.Kind == agent.EventFinal {
			finalText = ev.Text
		}
		// 工具调用事件：只有明确写工具（fs/write_text_file / write_file / edit / terminal 等具名写）才推断写入观察
		if ev.Kind == agent.EventToolCall {
			if isKnownWriteTool(ev.Tool) {
				writeState = WriteWritten
				if emit != nil {
					emit(StepEvent{StepID: spec.ID, RunID: spec.RunID, MemberID: spec.MemberID, Kind: EvWriteObserved, WriteState: WriteWritten, At: nowUTC()})
				}
			}
		}
		if emit != nil {
			emit(StepEvent{
				StepID: spec.ID, RunID: spec.RunID, MemberID: spec.MemberID,
				Kind: EvProgress, Data: mustJSON(ev), At: nowUTC(),
			})
		}
	}
	o := <-done
	if o.res.Err != nil && o.err == nil {
		// agent.Agent.Run 通过 Result.Err 返回错误时（如 session-expired），必须保留 Err/ErrKind 进入终结事件
	}
	finalErr := o.err
	if finalErr == nil {
		finalErr = o.res.Err
	}
	resOut := StepResult{
		SessionID: o.res.SessionID, Final: firstNonEmpty(o.res.Final, finalText),
		Err: finalErr, ErrKind: o.res.ErrKind, ExitCode: o.res.ExitCode,
		WriteState: writeState, Cwd: spec.Cwd, StopFacts: o.facts,
	}
	// 驱动证明执行在任何进程/会话/工具启动前即被拒绝（如启动前 gate 拒绝）→ 确定零写入，映射 WriteNone 让
	// finishStep 释放未使用的写域预留（否则 reserved 泄漏会用同成员级 tombstone 阻断后续 run）。只有驱动
	// 显式给出该证明且本步没有任何写事件时才生效；启动后 ErrScopeBlocked 仍无此证明，保持保守 Unknown。
	if resOut.WriteState == WriteUnknown && o.res.KnownNoWrites {
		resOut.WriteState = WriteNone
	}
	if ctx.Err() != nil {
		resOut.WriteState = WriteUnknown
	}
	return resOut, nil
}

func isKnownWriteTool(name string) bool {
	n := strings.ToLower(name)
	return strings.Contains(n, "write") || strings.Contains(n, "edit") || strings.Contains(n, "patch") ||
		strings.Contains(n, "terminal") || strings.Contains(n, "shell") || strings.Contains(n, "exec")
}

type reviewProtocolError struct {
	msg     string
	feedErr error // 业务归约已生效（needs-human/repair）后仅 feed 写入失败时保留，供命令转 Warnings
}

func (e *reviewProtocolError) Error() string {
	if e.feedErr != nil {
		return e.msg + "；" + e.feedErr.Error()
	}
	return e.msg
}

func (e *reviewProtocolError) Unwrap() error { return e.feedErr }

const dependentWorktreeSyncTimeout = 30 * time.Second

// syncDependentMemberWorktreeBeforeLaunch 在 P7 自动计划依赖包首次启动前，把该成员的独立 worktree
// 安全快进到 mission HEAD，使跨成员依赖包能真实看到上游依赖包已经审核通过并自动合并的改动。
// P7d 为每个 coder 成员创建的 worktree 都从 run base 分叉；同成员后续包因共享 worktree 自然可见
// 前序候选，但跨成员依赖包的 worktree 不会自动获得上游已发布改动（Round80 回归暴露的缺口）。
//
// 覆盖依赖包首次启动及“尚未产出候选”的显式恢复写者（step.resume 复制出的 StepKindResume，以及恢复提议
// 可生成的 ColdStart/Continue）：它们都必须先看到上游已发布改动，否则清理现场后一键恢复就能绕过首启同步。
// 已有候选/轮次（CodeVersion!=0 或 ReviewCandidateSHA/ApprovedSHA/MergeCommit 非空）的 rework/resume 不做
// sync——那些 worktree 可能基于未合并候选，祖先检查会误拒。仅当所有声明依赖都已 PkgPublished 时执行。
// 为不改写/丢失任何未合并候选，要求：成员 worktree 干净、检出规范成员分支、HEAD 是 mission HEAD 的祖先
// （或已等于 mission HEAD）。只做 git merge --ff-only missionOID，不 cherry-pick、不 merge commit、不碰
// mission/master 或写域预留。任一条件不满足就失败交人（fail-closed），绝不在缺少上游代码的旧 worktree 上启动依赖步骤。
func (e *Engine) syncDependentMemberWorktreeBeforeLaunch(st *RunState, step *Step) error {
	if st == nil || step == nil {
		return nil
	}
	switch step.Kind {
	case StepKindInitial, StepKindResume, StepKindColdStart, StepKindContinue:
	default:
		return nil
	}
	pkg := st.Packages[step.WorkPackageID]
	if pkg == nil || !pkg.AutoReview || len(pkg.Depends) == 0 {
		return nil
	}
	if step.Kind != StepKindInitial &&
		(pkg.CodeVersion != 0 || pkg.ReviewCandidateSHA != "" || pkg.ApprovedSHA != "" || pkg.MergeCommit != "") {
		// 依赖包已产出候选/进入审阅或发布后的恢复/重做不在首启同步范围：避免对 ahead 候选误做祖先快进。
		return nil
	}
	for _, depID := range pkg.Depends {
		dep := st.Packages[depID]
		if dep == nil || dep.Status != PkgPublished {
			return fmt.Errorf("依赖包 %s 尚未发布，拒绝启动依赖步骤 %s", depID, step.ID)
		}
	}
	workDir := firstNonEmpty(step.Worktree, step.Cwd)
	repo := firstNonEmpty(st.Repo, e.repo)
	missionRef := firstNonEmpty(st.MissionRef, e.missionRef)
	if workDir == "" || repo == "" || missionRef == "" {
		return fmt.Errorf("依赖步骤 %s 缺少 worktree/repo/MissionRef，无法同步已发布上游改动", step.ID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), dependentWorktreeSyncTimeout)
	defer cancel()
	head, err := gitRevParse(ctx, workDir, "HEAD")
	if err != nil {
		return fmt.Errorf("读取依赖步骤 %s 成员 worktree HEAD 失败: %w", step.ID, err)
	}
	missionOID, err := gitRevParse(ctx, repo, missionRef)
	if err != nil {
		return fmt.Errorf("读取 mission %s HEAD 失败，拒绝启动依赖步骤 %s: %w", missionRef, step.ID, err)
	}
	wantBranch := fmt.Sprintf("refs/heads/coagents/%s/%s", st.ID, step.MemberID)
	actualBranch, berr := gitOutputRead(ctx, workDir, "symbolic-ref", "-q", "HEAD")
	if berr != nil || strings.TrimSpace(actualBranch) != wantBranch {
		return fmt.Errorf("依赖步骤 %s 的成员 worktree 未检出规范成员分支 %s（实际 %q）: %v；拒绝快进同步", step.ID, wantBranch, strings.TrimSpace(actualBranch), berr)
	}
	status, serr := gitOutputRead(ctx, workDir, "status", "--porcelain", "--untracked-files=all")
	if serr != nil {
		return fmt.Errorf("检查依赖步骤 %s 成员 worktree 是否干净失败: %w", step.ID, serr)
	}
	if strings.TrimSpace(status) != "" {
		return fmt.Errorf("依赖步骤 %s 的成员 worktree 存在未提交/未跟踪改动，拒绝快进同步已发布依赖（保留现场交人）: %s", step.ID, status)
	}
	if head == missionOID {
		return nil
	}
	if _, aerr := gitOutputRead(ctx, workDir, "merge-base", "--is-ancestor", head, missionOID); aerr != nil {
		return fmt.Errorf("依赖步骤 %s 的成员 worktree HEAD %s 不是 mission %s 的祖先，不能安全快进同步已发布依赖（保留现场交人）: %w", step.ID, head, missionOID, aerr)
	}
	if _, merr := gitOutput(ctx, workDir, "merge", "--ff-only", "--no-edit", missionOID); merr != nil {
		return fmt.Errorf("把已发布依赖快进同步到依赖步骤 %s 的成员 worktree 失败（保留现场）: %w", step.ID, merr)
	}
	newHead, nerr := gitRevParse(ctx, workDir, "HEAD")
	if nerr != nil || newHead != missionOID {
		return fmt.Errorf("依赖步骤 %s 快进同步后 worktree HEAD=%s，与 mission %s 不一致: %v", step.ID, newHead, missionOID, nerr)
	}
	return nil
}

func (e *Engine) launchStep(st *RunState, step *Step) error {
	// 清除排队等待期间由 scheduler 写入的原因（成员在飞/写域冲突/依赖未发布等），
	// 它不是本步的真实结果原因，不得被后续完成/失败 feed 当成终态说明。
	step.Reason = ""
	// 在启动 Runner 前准备权威 handoff 只读副本与隔离 outbox，并记录本步前 hash。
	sess := e.sessions[st.SessionID]
	if sess == nil {
		return errors.New("session missing for run " + st.ID)
	}
	workDir := firstNonEmpty(step.Worktree, step.Cwd, st.Cwd)
	if workDir == "" {
		return errors.New("step worktree/cwd is empty")
	}
	if fi, err := os.Stat(workDir); err != nil || !fi.IsDir() {
		return fmt.Errorf("worktree/cwd 目录不存在: %s", workDir)
	}
	step.Cwd = firstNonEmpty(step.Cwd, workDir)
	if step.Worktree == "" {
		step.Worktree = workDir
	}
	// 跨成员依赖包启动前必须看到上游已发布改动；失败则绝不启动 Runner。
	if serr := e.syncDependentMemberWorktreeBeforeLaunch(st, step); serr != nil {
		return e.failStepLaunchAt(st, step, "sync-dependent-worktree", serr)
	}
	authDir := st.HandoffDir
	if authDir == "" {
		authDir = filepath.Join(e.st.RunDir(st.ID), "handoff")
	}
	// 把权威 handoff 原件与输入 HandoffInput 一起复制进 <worktree>/.coagents/handoff
	if err := copyAuthorityToWorktree(authDir, step.HandoffInput, workDir); err != nil {
		return fmt.Errorf("copy handoff to worktree: %w", err)
	}
	// P7c I-3：AutoReview 的 review step 启动前隔离该 reviewer 上一轮留存在 worktree outbox 的 review.json，
	// 让本轮 before snapshot 不含旧 key；本轮重写相同字节才会产生新 ArtifactRecord，不写则无产物 fail-closed。
	if err := e.quarantineAutoReviewOutbox(st, step, workDir); err != nil {
		return fmt.Errorf("quarantine previous auto-review outbox: %w", err)
	}
	before, err := snapshotOutbox(workDir, step.MemberID)
	if err != nil {
		return fmt.Errorf("snapshot outbox before step: %w", err)
	}
	// 检查当前工作树 outbox 下是否有其它成员目录（用于拒绝跨成员目录/错误 worktree 写入）
	foreignBefore, _ := snapshotForeignOutboxes(workDir, step.MemberID)

	// 冻结步骤绑定到成员当前后端会话（冷启动新建会话绝不回填旧 BackendSessionID）。
	// 审阅步骤与 P7f 终验步骤无论会话来自预置/持久 queued 重放还是成员当前绑定，都在 launch 前按本步
	// worktree 再核验：跨 worktree 时旧会话可能记录在另一个 outbox 根（DSH 只读 outbox 根
	// = <worktree>/.coagents/outbox/<member> 被记录为会话 cwd；终验步骤固定跨到 MissionDir）。跨 worktree
	// 续跑会被 DSH 拒绝（session recorded in ... not ...），必须丢弃该会话、以 fresh session 启动。
	if !step.ColdStarted && step.Kind != StepKindColdStart {
		reviewWt := firstNonEmpty(step.Worktree, step.Cwd)
		checkSessionWorktree := step.Kind == StepKindReview || e.isFinalVerdictStep(st, step)
		if checkSessionWorktree && step.BackendSessionID != "" &&
			!reviewSessionReusableForWorktree(st, step.MemberID, step.BackendSessionID, reviewWt, step.ID) {
			step.BackendSessionID = ""
			step.Origin = originForSession("")
		}
		if step.BackendSessionID == "" {
			if mb, ok := sess.Bindings[string(step.MemberID)]; ok {
				step.BackendSessionID = mb.BackendSessionID
				if checkSessionWorktree && step.BackendSessionID != "" &&
					!reviewSessionReusableForWorktree(st, step.MemberID, step.BackendSessionID, reviewWt, step.ID) {
					step.BackendSessionID = ""
				}
				step.Origin = originForSession(step.BackendSessionID)
			}
		}
	}
	if step.FrozenRulesDigest == "" {
		step.FrozenRulesDigest = sess.RulesDigest
	}
	// 冷启动永不携带旧后端 session ID
	if step.Kind == StepKindColdStart || step.ColdStarted {
		step.BackendSessionID = ""
	}

	// 真实执行前先封存 step 原始 prompt 原文：raw 与传给 Runner 的 StepSpec.Prompt 完全同字节，
	// clean 传 nil 表示不截断展示。seal 失败绝不启动 Runner，也不占用写域/成员。
	if _, serr := e.st.SealPrompt(st.ID, step.ID, []byte(step.Prompt), nil); serr != nil {
		return e.failStepLaunch(st, step, fmt.Errorf("封存 step %s 原始 prompt 失败: %w", step.ID, serr))
	}

	// 打回轮：写轮次变更 intent/证据后再派 Runner；计数先挂到 PendingRework（未确认交付不写死为已消耗）
	if step.Kind == StepKindRework && step.ReworkAttempt > 0 {
		pkg := st.Packages[step.WorkPackageID]
		if pkg == nil {
			return errors.New("rework package not found")
		}
		if pkg.PendingRework == nil || pkg.PendingRework.StepID != step.ID {
			attemptNo := pkg.ReworkRounds + 1
			step.Round = attemptNo
			step.ReworkAttempt = attemptNo
			intentActionID := "rework-round:" + st.ID + ":" + pkg.ID + ":" + fmt.Sprint(attemptNo) + ":" + step.ID
			_, stx, ierr := e.st.Execute(context.Background(), st.ID, store.Intent{
				ActionID: intentActionID, Kind: "round.rework.intent", StepID: step.ID,
				Payload: mustJSON(map[string]any{
					"packageId": pkg.ID, "round": attemptNo, "member": step.MemberID,
					"backendSession": step.BackendSessionID, "cwd": step.Cwd,
				}),
			}, func(context.Context) ([]byte, error) {
				return []byte("intent-recorded"), nil
			})
			_ = stx
			if ierr != nil {
				return fmt.Errorf("persist round intent: %w", ierr)
			}
			pkg.PendingRework = &RoundAttempt{
				Number: attemptNo, StepID: step.ID, IntentID: intentActionID,
				Delivered: false, WriteState: WriteUnknown, State: "intent_saved", StartedAt: nowUTC(),
			}
		}
	}

	e.inheritWriterScopeIntent(st, step)
	if err := e.reserveScopeTombstone(st, step); err != nil {
		return fmt.Errorf("reserve scope tombstone: %w", err)
	}
	if step.ActionPlan.WriteKeys.Complete && len(step.ActionPlan.WriteKeys.Keys) > 0 || !step.ActionPlan.WriteKeys.Complete {
		_ = e.scopes.MarkMutationStarted(scopeIntentID(step), 1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	e.attempts[step.ID] = &attempt{spec: step.StepSpec, cancel: cancel}
	step.Status = StepRunning
	step.StartedAt = nowUTC()
	if step.WorkPackageID != "" {
		if pkg := st.Packages[step.WorkPackageID]; pkg != nil {
			pkg.ActiveStepID = step.ID
			if step.Kind == StepKindReview {
				pkg.Status = PkgReviewing
			} else {
				pkg.Status = PkgRunning
			}
		}
	}
	// 先持久化 running 状态再启动 goroutine，确保外部看到 running 时 runner 事件必然在之后到达
	if err := e.persistRun(st.ID); err != nil {
		cancel()
		return err
	}
	if _, err := e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "step.started", StepID: step.ID, MemberID: string(step.MemberID),
		Body: step.Prompt, Origin: step.Origin,
	}); err != nil {
		cancel()
		return err
	}

	beforeCopy := before
	foreignCopy := foreignBefore
	// I4：为真实驱动执行注入写域准入门上下文（只改本步启动副本，不改冻结的 StepSpec）。
	// RepoIdentity 供准入门把宿主绝对路径键换算回仓库相对域；仅在本步确实持有写域预留时
	// 携带 IntentID，只读/无预留步骤传空，避免 Admit 误判「预留不存在」而阻断合法只读调用。
	runSpec := step.StepSpec
	runSpec.RepoIdentity = canonicalRepoIdentity(st)
	if _, hasScope, terr := e.scopes.Tombstone(scopeIntentID(step)); terr == nil && hasScope {
		runSpec.ScopeIntentID = scopeIntentID(step)
	} else {
		runSpec.ScopeIntentID = ""
	}
	// 在启动 goroutine 前登记，Close 等 loop 退出后即可安全 Wait（Add 已全部完成，不会与 Wait 竞态）。
	e.runnerWG.Add(1)
	go func(spec StepSpec) {
		defer e.runnerWG.Done()
		evSink := func(ev StepEvent) {
			if ev.StepID == "" {
				ev.StepID = spec.ID
			}
			if ev.RunID == "" {
				ev.RunID = spec.RunID
			}
			ev.MemberID = spec.MemberID
			_ = e.EmitStepEvent(ev)
		}
		res, runErr := e.runner.Run(ctx, spec, evSink)
		if res.Err == nil {
			res.Err = runErr
		}
		if res.Err != nil && res.ErrKind == "" {
			res.ErrKind = ""
		}
		finalEv := StepEvent{
			RunID: spec.RunID, StepID: spec.ID, MemberID: spec.MemberID,
			Kind: "__step_finished", Err: "",
			Final: res.Final, ErrKind: res.ErrKind, WriteState: res.WriteState,
			SessionID: res.SessionID, Delivered: res.Delivered, StopFacts: res.StopFacts,
			Cwd: firstNonEmpty(res.Cwd, spec.Cwd),
			Data: mustJSON(struct {
				Entry        string          `json:"entry,omitempty"`
				EntryVersion string          `json:"entryVersion,omitempty"`
				ExitCode     int             `json:"exitCode"`
				ReviewRaw    json.RawMessage `json:"reviewRaw,omitempty"`
				Artifacts    []string        `json:"artifacts,omitempty"`
				ColdStarted  bool            `json:"coldStarted,omitempty"`
			}{
				Entry: spec.Entry, EntryVersion: spec.EntryVersion, ExitCode: res.ExitCode,
				ReviewRaw: res.ReviewRaw, Artifacts: res.Artifacts, ColdStarted: res.ColdStarted,
			}),
			At: nowUTC(),
		}
		if res.Err != nil {
			finalEv.Err = res.Err.Error()
		}
		// 在 loop 之外完成 outbox 文件收集（只读本机文件系统，不写业务状态）
		finalEv.WriteState = resolveWriteState(spec, res.WriteState)
		outboxWhitelist := spec.OutboxOwns
		collected, collectErr, diag := collectStepOutbox(
			e.st.RunDir(spec.RunID), spec.Worktree, spec.MemberID, outboxWhitelist,
			beforeCopy, foreignCopy, spec.Kind, spec.ID,
		)
		_ = collected
		if collectErr != nil {
			// 收集失败（越权文件、schema 失败）记录诊断到事件里，由 loop 拒绝接纳
			finalEv.ReviewRaw = nil
			finalEv.Kind = "__step_finished"
			finalEv.Err = collectErr.Error()
			finalEv.StopFacts = res.StopFacts
			finalEv.Final = "outbox-collect-error: " + collectErr.Error()
			// 通过 Data 传递诊断，loop 优先识别
			var payloadMap map[string]any
			_ = json.Unmarshal(finalEv.Data, &payloadMap)
			if payloadMap == nil {
				payloadMap = map[string]any{}
			}
			payloadMap["collectError"] = collectErr.Error()
			payloadMap["collectDiag"] = diag
			finalEv.Data = mustJSON(payloadMap)
		} else {
			var payloadMap map[string]any
			_ = json.Unmarshal(finalEv.Data, &payloadMap)
			if payloadMap == nil {
				payloadMap = map[string]any{}
			}
			payloadMap["artifacts"] = collected
			finalEv.Data = mustJSON(payloadMap)
		}
		cancel()
		_ = e.EmitStepEvent(finalEv)
	}(runSpec)
	return nil
}

// failStepLaunch 在 Runner 尚未启动时如实把步骤归约为 needs-human：不启动 Runner、不占写域/成员锁，
// 记录 step.failed 审计与 system feed 消息并持久化。返回包装后的错误（feed 落盘失败已另行审计）。
func (e *Engine) failStepLaunch(st *RunState, step *Step, err error) error {
	return e.failStepLaunchAt(st, step, "seal-prompt", err)
}

// failStepLaunchAt 与 failStepLaunch 相同，但允许调用方如实标注未启动阶段（如 sync-dependent-worktree）。
func (e *Engine) failStepLaunchAt(st *RunState, step *Step, stage string, err error) error {
	reason := err.Error()
	step.Status = StepNeedsHuman
	step.Err = reason
	step.WriteState = WriteNone // Runner 从未启动，本步确定没有任何代码写入
	step.FinishedAt = nowUTC()
	st.NeedsHuman = true
	st.Reason = reason
	if step.WorkPackageID != "" {
		if pkg := st.Packages[step.WorkPackageID]; pkg != nil {
			pkg.Status = PkgNeedsHuman
			pkg.Reason = reason
			pkg.ActiveStepID = step.ID
		}
	}
	if step.Kind == StepKindRework {
		e.markPendingReworkNeedsHuman(st, step)
	}
	evRec, evErr := e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "step.failed", StepID: step.ID, MemberID: string(step.MemberID), Body: reason, Origin: step.Origin,
		Data: mustJSON(map[string]string{"stage": stage, "error": err.Error()}),
	})
	feedErr := e.feedStepStatus(st, step, evRec.Seq, "needs-human",
		fmt.Sprintf("步骤 %s（成员 %s，类型 %s）未能启动，需人工处理：%s", step.ID, step.MemberID, step.Kind, reason))
	perr := e.persistRun(st.ID)
	return mergeFeedError(errors.Join(err, evErr, perr), feedErr)
}

func resolveWriteState(spec StepSpec, reported string) string {
	if reported == WriteNone || reported == WriteWritten || reported == WriteUnknown {
		return reported
	}
	return WriteUnknown
}

// handleStepEvent 在 loop goroutine 内归约所有 runner/外部回流事件。
func (e *Engine) handleStepEvent(ev StepEvent) {
	st := e.runs[ev.RunID]
	if st == nil {
		for _, cand := range e.runs {
			if cand.Steps[ev.StepID] != nil {
				st = cand
				break
			}
		}
	}
	if st == nil {
		return
	}
	step := st.Steps[ev.StepID]
	// 过程事件独立落盘：即便 step 已查不到（迟到/未知 StepID）也安全记录，不推进任何业务状态。
	if ev.Kind == EvProgress {
		e.recordProgress(st, step, ev)
		return
	}
	if step == nil {
		return
	}

	switch ev.Kind {
	case EvDelivered, "delivery-receipt":
		step.Delivered = true
		if step.Kind == StepKindRework {
			if pkg := st.Packages[step.WorkPackageID]; pkg != nil && pkg.PendingRework != nil && pkg.PendingRework.StepID == step.ID {
				pkg.PendingRework.Delivered = true
			}
		}
		_ = e.persistRun(st.ID)
		return
	case EvWriteObserved:
		step.WriteState = WriteWritten
		if step.Kind == StepKindRework {
			if pkg := st.Packages[step.WorkPackageID]; pkg != nil && pkg.PendingRework != nil && pkg.PendingRework.StepID == step.ID {
				pkg.PendingRework.WriteState = WriteWritten
			}
		}
		_ = e.persistRun(st.ID)
		return
	case EvStopFacts:
		if ev.StopFacts != nil {
			recordStepStopFacts(step, *ev.StopFacts)
			if _, hasScope, err := e.scopes.Tombstone(scopeIntentID(step)); err == nil && hasScope {
				_, _ = e.scopes.RecordStopFacts(scopeIntentID(step), *ev.StopFacts)
			}
			e.unlockMemberIfStopped(st, step, step.StopFacts)
		}
		st.Version++
		e.vers++
		_ = e.persistRun(st.ID)
		e.scheduleAfterChange()
		return
	case "__step_finished":
		e.finishStep(st, step, ev)
		return
	}
}

func (e *Engine) finishStep(st *RunState, step *Step, ev StepEvent) {
	if step.Status == StepDone || step.Status == StepFailed || step.Status == StepNeedsHuman ||
		step.Status == StepCancelled || step.Status == StepAbandoned || step.Status == StepInterrupted {
		return // 已终结/已放弃/已中断步骤忽略迟到事件，不覆盖终态
	}
	// 每次步骤完成归约推进版本号
	st.Version++
	e.vers++
	cancelRequested := step.CancelRequested
	if step.StopFacts != nil {
		step.StopFacts.Requested = cancelRequested
	}
	delete(e.attempts, step.ID)
	// 若携带 StopFacts，先喂给 ScopeManager 并尝试满足停证后释放成员锁
	if ev.StopFacts != nil {
		recordStepStopFacts(step, *ev.StopFacts)
		if _, hasScope, err := e.scopes.Tombstone(scopeIntentID(step)); err == nil && hasScope {
			_, _ = e.scopes.RecordStopFacts(scopeIntentID(step), *ev.StopFacts)
		}
	}
	defer func() {
		e.unlockMemberIfStopped(st, step, step.StopFacts)
		e.scheduleAfterChange()
	}()

	// 外部 outbox 收集错误：拒绝接纳，不交成功
	var meta struct {
		CollectError string           `json:"collectError"`
		CollectDiag  string           `json:"collectDiag"`
		Artifacts    []ArtifactRecord `json:"artifacts"`
		Entry        string           `json:"entry"`
		EntryVersion string           `json:"entryVersion"`
		ExitCode     int              `json:"exitCode"`
		ReviewRaw    json.RawMessage  `json:"reviewRaw"`
	}
	_ = json.Unmarshal(ev.Data, &meta)
	if meta.CollectError != "" {
		step.Status = StepNeedsHuman
		step.Err = meta.CollectError
		step.WriteState = WriteUnknown
		st.NeedsHuman = true
		st.Reason = "outbox 越权或 schema 校验失败: " + meta.CollectError + " " + meta.CollectDiag
		if step.WorkPackageID != "" {
			if pkg := st.Packages[step.WorkPackageID]; pkg != nil {
				pkg.Status = PkgNeedsHuman
				pkg.Reason = st.Reason
			}
		}
		e.lockMemberForUnknownStop(st, step, "outbox 归属/越权异常且写入范围未证实")
		rejRec, _ := e.st.AppendEvent(st.ID, store.EventRecord{
			Kind: "outbox.rejected", StepID: step.ID, MemberID: string(step.MemberID), Body: st.Reason,
		})
		_ = e.feedStepStatus(st, step, rejRec.Seq, "needs-human",
			fmt.Sprintf("步骤 %s（成员 %s，类型 %s）未接纳，需人工处理：%s", step.ID, step.MemberID, step.Kind, st.Reason))
		_ = e.persistRun(st.ID)
		return
	}
	step.Artifacts = meta.Artifacts
	if ev.SessionID != "" {
		step.ResultSessionID = ev.SessionID
	}
	step.Final = ev.Final
	step.Err = ev.Err
	step.ErrKind = ev.ErrKind
	step.FinishedAt = nowUTC()
	if ev.WriteState != "" && step.WriteState == WriteUnknown {
		step.WriteState = ev.WriteState
	}
	// Runner 未显式报告 WriteState 时：repair 预置 WriteNone 保留；普通打回未报告写入则保持 WriteUnknown 交人核实，
	// 绝不盲目当作已写入消耗轮次。
	if step.WriteState == "" {
		step.WriteState = WriteUnknown
	}
	if ev.Delivered {
		step.Delivered = true
	}

	// 扩展回调（Task 12 等外部注入归约）
	if fn := e.getStepCompleteHook(); fn != nil {
		handled, err := fn(st, step, ev)
		if handled {
			if err != nil {
				st.NeedsHuman = true
				st.Reason = err.Error()
			}
			_ = e.persistRun(st.ID)
			return
		}
	}

	// 1. 取消优先：取消的步骤绝不自动重启；未证实停止则维持 tombstone 与锁。
	if cancelRequested || step.Status == StepCancelling {
		step.Status = StepCancelled
		stopProven := step.StopFacts != nil && step.StopFacts.ProvenStopped() && step.WriteState != WriteWritten
		if !stopProven {
			// 未证实停止：不释放成员锁、不释放写域 tombstone
			e.lockMemberForUnknownStop(st, step, "取消后未证实工具/副作用已停止")
			e.lockScopeTombstones(st, step)
		} else {
			e.tryReleaseScope(st, step)
		}
		if step.Kind == StepKindRework {
			e.settlePendingReworkAfterNoWrite(st, step, true)
		}
		cancelRec, _ := e.st.AppendEvent(st.ID, store.EventRecord{
			Kind: "step.cancelled", StepID: step.ID, MemberID: string(step.MemberID),
			Body: step.Err,
		})
		_ = e.feedStepCancelled(st, step, cancelRec.Seq, stopProven)
		_ = e.persistRun(st.ID)
		return
	}

	// 2. 冷启动判定：仅 ErrKind == agent.ErrSessionExpired 且请求 cwd/entry/entryVersion/frozen digest 与冻结上下文完全一致。
	if ev.ErrKind == agent.ErrSessionExpired {
		// 若步骤尚未回填 BackendSessionID（launchStep 曾回填），冷启动判断用实际 runner 收到的 StepSpec（step.StepSpec 未被改写引用）
		if allowed, reason := e.canColdStart(st, step); allowed {
			step.Status = StepFailed
			step.Err = "session-expired; 按限定条件冷启动新后端会话（不保留旧会话上下文）"
			coldStep := e.buildColdStart(st, step)
			coldStep.BackendSessionID = ""
			st.Steps[coldStep.ID] = coldStep
			st.StepOrder = append(st.StepOrder, coldStep.ID)
			if pkg := st.Packages[coldStep.WorkPackageID]; pkg != nil {
				pkg.ActiveStepID = coldStep.ID
			}
			_, _ = e.st.AppendEvent(st.ID, store.EventRecord{
				Kind: "step.cold-started", StepID: coldStep.ID, MemberID: string(step.MemberID),
				Body: "ColdStarted: 会话过期明确证实，使用同一 FrozenRules 新建后端会话", Origin: "cold-start",
			})
			_ = e.feedColdStart(st, step, coldStep)
			if err := e.launchStep(st, coldStep); err != nil {
				st.NeedsHuman = true
				st.Reason = "冷启动启动失败: " + err.Error()
				_ = e.feedNeedsHumanUnlessExplained(st, st.Packages[coldStep.WorkPackageID], "cold-start-launch-failed", err.Error())
			}
			_ = e.persistRun(st.ID)
			return
		} else {
			step.Status = StepNeedsHuman
			step.Err = "session-expired 但上下文不一致，拒绝自动冷启动: " + reason
			st.NeedsHuman = true
			st.Reason = step.Err
			e.lockMemberForUnknownStop(st, step, "session-expired 后停止，上下文不一致需人工处理")
			if step.Kind == StepKindRework {
				e.markPendingReworkNeedsHuman(st, step)
			}
			_ = e.feedStepFailure(st, step, 0, 0, "")
			_ = e.persistRun(st.ID)
			return
		}
	}

	// 3. 其它失败/错误/Unknown：绝不自动冷启动；若是打回步骤需判定写入证据。
	if ev.Err != "" || ev.ErrKind != "" || (meta.ExitCode != 0 && ev.Err == "") {
		if step.WriteState == WriteNone {
			e.tryReleaseScope(st, step)
		}
		if step.Kind == StepKindRework {
			if step.WriteState == WriteNone {
				// 取证本轮未发生新代码写入：不消耗打回计数，不自动开新轮，等待显式恢复/重试
				e.settlePendingReworkAfterNoWrite(st, step, true)
				step.Status = StepFailed
				step.Reason = "打回未发生代码写入，未消耗打回轮次"
			} else {
				// 写入已发生或 Unknown：绝不开新自动轮，直接 NeedsHuman
				e.settlePendingReworkAfterNoWrite(st, step, false)
				step.Status = StepNeedsHuman
				st.NeedsHuman = true
				if step.WriteState == WriteUnknown {
					e.lockMemberForUnknownStop(st, step, "打回失败且代码写入情况未知，禁止自动开新轮")
				}
			}
		} else {
			step.Status = StepFailed
			st.NeedsHuman = true
			st.Reason = "步骤执行失败: " + ev.Err
			if step.WorkPackageID != "" {
				if pkg := st.Packages[step.WorkPackageID]; pkg != nil {
					pkg.Status = PkgNeedsHuman
					pkg.Reason = step.Err
				}
			}
		}
		if step.Kind == StepKindRepair {
			step.Status = StepNeedsHuman
			st.NeedsHuman = true
			st.Reason = "协议纠错重发请求失败，交人处理且不重跑写者"
			if step.WorkPackageID != "" {
				if pkg := st.Packages[step.WorkPackageID]; pkg != nil {
					pkg.Status = PkgNeedsHuman
					pkg.Reason = st.Reason
				}
			}
		}
		failRec, _ := e.st.AppendEvent(st.ID, store.EventRecord{
			Kind: "step.failed", StepID: step.ID, MemberID: string(step.MemberID), Body: step.Err, Origin: step.Origin,
		})
		_ = e.feedStepFailure(st, step, failRec.Seq, meta.ExitCode, "")
		_ = e.persistRun(st.ID)
		return
	}

	// 记录步骤实际使用的 worktree（若首次启动前 snapshotOutbox 失败会走失败分支，不应静默吞错）。
	// 4. 正常返回：更新成员后端 session 绑定与写域 tombstone。
	if ev.SessionID != "" {
		sess := e.sessions[st.SessionID]
		if sess != nil {
			mb := sess.Bindings[string(step.MemberID)]
			oldMB, hadOld := sess.Bindings[string(step.MemberID)]
			mb.MemberID = step.MemberID
			mb.BackendSessionID = ev.SessionID
			sess.Bindings[string(step.MemberID)] = mb
			if err := e.persistSession(sess); err != nil {
				if hadOld {
					sess.Bindings[string(step.MemberID)] = oldMB
				} else {
					delete(sess.Bindings, string(step.MemberID))
				}
				step.Status = StepNeedsHuman
				step.Err = "持久化新后端会话绑定失败: " + err.Error()
				st.NeedsHuman = true
				st.Reason = step.Err
				_ = e.feedStepStatus(st, step, 0, "needs-human",
					fmt.Sprintf("步骤 %s（成员 %s，类型 %s）需人工处理：%s", step.ID, step.MemberID, step.Kind, step.Err))
				_ = e.persistRun(st.ID)
				return
			}
		}
	}
	// 写者正常完成后仍保留写域预留直到发布/审查闭合；只读步骤或「确认零代码写入」的失败/未写打回
	// 不持有任何代码写副作用，释放本步写域预留（Abandoned 墓碑仍不会被消除）。
	if step.ReadOnly || (step.WriteState == WriteNone && !step.CancelRequested) {
		e.tryReleaseScope(st, step)
	}
	// 若该包已经 published（work=auto 下 legacy passed 亦沿用旧行为）且无其它在飞写步骤，释放已完成写步骤的预留写域。
	// work=manual 的 PkgPassed/AwaitingAcceptance 仍等待用户确认合并：写域必须保留到 completeManualMerge 成功后释放，
	// 否则冲突/未决/重试时无法保留现场（P4c）；manual-only 的 awaiting-acceptance 更不得误放行。
	releaseDoneWriters := false
	if pkg := st.Packages[step.WorkPackageID]; pkg != nil {
		switch pkg.Status {
		case PkgPublished:
			releaseDoneWriters = true
		case PkgPassed:
			releaseDoneWriters = !frozenWorkManual(st, e.sessions[st.SessionID])
		}
	}
	if pkg := st.Packages[step.WorkPackageID]; pkg != nil && releaseDoneWriters {
		for _, s := range st.Steps {
			if s.WorkPackageID == pkg.ID && s.Status == StepDone && !s.CancelRequested && !s.ReadOnly {
				e.tryReleaseScope(st, s)
			}
		}
	}
	completedRec, _ := e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "step.completed", StepID: step.ID, MemberID: string(step.MemberID),
		Body: ev.Final, Origin: step.Origin,
	})

	switch {
	case step.Kind == StepKindRepair:
		// 同 session 合法化重发结果：只校验协议，不消耗打回轮、不计新代码版本
		step.Status = StepDone
		pkg := st.Packages[step.WorkPackageID]
		if pkg == nil {
			_ = e.persistRun(st.ID)
			return
		}
		raw := firstRaw(ev.ReviewRaw, meta.ReviewRaw)
		if len(raw) == 0 {
			// 真实 reviewer 常把 review.json 写到 outbox 而不放 Final/ReviewRaw；
			// 这里只在 collectStepOutbox 已校验过的产物上回退，非法 outbox 已在上面被拒绝。
			raw = outboxReviewIfPresent(meta.Artifacts)
		}
		if len(raw) == 0 {
			raw = []byte(ev.Final)
		}
		res, verr := verdict.ValidateReview(raw)
		if verr != nil || res.NeedsHuman {
			pkg.Status = PkgNeedsHuman
			pkg.Reason = "协议 schema 重试后仍失败，交人处理，不重跑写者: " + errString(verr)
			st.NeedsHuman = true
			st.Reason = pkg.Reason
			_ = e.feedStepStatus(st, step, completedRec.Seq, "needs-human",
				fmt.Sprintf("审阅协议纠错步骤 %s 重发后仍无有效 review.json，需人工处理：%s", step.ID, pkg.Reason))
		} else {
			// 恢复进入正常 review 结论处理（review 失败可以触发正常打回，不是协议错误本身）
			if err := e.applyValidatedReview(st, pkg, step.MemberID, res, "", nil); err != nil && !errors.Is(err, errFeedWrite) {
				pkg.Status = PkgNeedsHuman
				pkg.Reason = err.Error()
				st.NeedsHuman = true
				st.Reason = err.Error()
				_ = e.feedStepStatus(st, step, completedRec.Seq, "needs-human",
					fmt.Sprintf("审阅协议纠错步骤 %s 未能完成审查归约，需人工处理：%s", step.ID, pkg.Reason))
			}
		}
	case step.Kind == StepKindReview:
		step.Status = StepDone
		pkg := st.Packages[step.WorkPackageID]
		if pkg != nil {
			raw := firstRaw(ev.ReviewRaw, meta.ReviewRaw)
			if len(raw) == 0 {
				// 同 repair：reviewer 的 outbox review.json 已过 collectStepOutbox 的 schema 校验；
				// 没有该产物时再按既有逻辑回退 ev.Final，交 applyReview 校验。
				raw = outboxReviewIfPresent(meta.Artifacts)
			}
			if len(raw) == 0 && ev.Final != "" {
				raw = []byte(ev.Final)
			}
			if pkg.AutoReview {
				// P7c：自动审阅只走 reviewMeta → ShardMeta → cmdSubmitReviewGated，绝不调用 legacy applyReview
				// （后者对 shards>0 会直接 needs-human）；raw 为空、分片/轮次不匹配也 fail-closed，不重派、不假通过。
				if len(raw) == 0 {
					e.failAutoReview(st, pkg, "自动审阅者未产出 review.json")
				} else {
					e.submitAutoShardReview(st, pkg, step, raw)
				}
			} else if len(raw) > 0 {
				if err := e.applyReview(st, pkg, step.MemberID, raw); err != nil {
					var perr *reviewProtocolError
					if !errors.As(err, &perr) && !errors.Is(err, errFeedWrite) {
						st.NeedsHuman = true
						st.Reason = err.Error()
						_ = e.feedNeedsHumanUnlessExplained(st, pkg, "review-apply-error", err.Error())
					}
				}
			} else {
				_ = e.feedReviewEmptyOutput(st, pkg, step, completedRec.Seq)
			}
		}
	case step.Kind == StepKindRework:
		// 只有「已确认交付并发生/允许代码写入」（WriteState=written 或默认无明确 none 的正常完成）才消耗轮次；
		// 显式 WriteState=none（未发生代码写入）不消耗额度，也不自动开新轮。
		pkg := st.Packages[step.WorkPackageID]
		if pkg == nil {
			step.Status = StepDone
			_ = e.persistRun(st.ID)
			return
		}
		if step.WriteState == WriteNone {
			e.settlePendingReworkAfterNoWrite(st, step, true)
			pkg.RetryableRework = true
			step.Status = StepDone
			step.Reason = "打回未发生代码写入，未消耗打回轮次"
			_ = e.feedStepStatus(st, step, completedRec.Seq, "rework-nowrite",
				fmt.Sprintf("打回步骤 %s（成员 %s）未发生代码写入，未消耗打回轮次；工作包 %s 可显式重试", step.ID, step.MemberID, pkg.ID))
			_ = e.persistRun(st.ID)
			return
		}
		// 先给受信受限写者（DSH / Claude restricted）自动提交 owns 改动：Claude rework 同样没有写工具事件，
		// 若先按 WriteUnknown 交人，自动提交与写证据修复对自动打回永远不可达（而 rework prompt 已承诺代提交）。
		// WriteNone 已在上面提前返回，不代提交零写入；DSH 写事件已是 written 时仍照旧走同一代提交路径。
		if err := e.autoCommitWriterChanges(st, pkg, step); err != nil {
			e.markPendingReworkNeedsHuman(st, step)
			step.Status = StepNeedsHuman
			step.Err = err.Error()
			pkg.Status = PkgNeedsHuman
			pkg.Reason = err.Error()
			st.NeedsHuman = true
			st.Reason = err.Error()
			_ = e.feedStepStatus(st, step, completedRec.Seq, "needs-human",
				fmt.Sprintf("步骤 %s（成员 %s，类型 rework）自动提交写者改动失败：%s", step.ID, step.MemberID, err.Error()))
			_ = e.persistRun(st.ID)
			return
		}
		if step.WriteState == WriteUnknown {
			// 打回返回但 auto-commit 后仍未证实写入（无 EvWriteObserved 且无新提交）：不盲目消耗已确认写入轮，交人核实
			pkg.PendingRework = nil
			pkg.Status = PkgNeedsHuman
			pkg.Reason = "打回步骤返回但代码写入情况未证实（WriteState=unknown），不自动计为已写入轮次，交人确认"
			st.NeedsHuman = true
			st.Reason = pkg.Reason
			step.Status = StepNeedsHuman
			_ = e.feedStepStatus(st, step, completedRec.Seq, "needs-human",
				fmt.Sprintf("步骤 %s（成员 %s，类型 rework）需人工处理：%s", step.ID, step.MemberID, pkg.Reason))
			_ = e.persistRun(st.ID)
			return
		}
		step.Status = StepDone
		{
			// 打回已交付并允许写入后，确认消耗该打回轮并推进代码版本；随后交回审查（不预生成打回命令）。
			e.confirmReworkConsumed(st, pkg, step)
			pkg.CodeVersion++
			pkg.Status = PkgAwaitingReview
			pkg.RetryableRework = false
			pkg.Reason = "打回修改已交付，等待新审查结果"
			// 新 HEAD 已真实产出：旧候选/旧分片裁定/旧 blocker 不再代表当前候选，必须先失效再等待新审阅。
			e.invalidateReviewCandidateForNewHead(st, pkg)
			e.cancelSupersededAutoReviewSteps(st, pkg)
			_ = e.feedStepDone(st, step, completedRec.Seq)
			if pkg.AutoReview {
				// P7c：打回/续改真实写入后按新候选 CodeVersion 自动派发只读审阅。
				e.dispatchAutoReviews(st, pkg, step)
			} else {
				// 若已有 review 返回在 ReviewRaw 中可直接处理
				raw := firstRaw(ev.ReviewRaw, meta.ReviewRaw)
				if len(raw) == 0 {
					raw = outboxReviewIfPresent(meta.Artifacts)
				}
				if len(raw) > 0 {
					if err := e.applyReview(st, pkg, pkg.ReviewMember, raw); err != nil {
						_ = err
					}
				}
			}
		}
	default:
		// initial / continue / resume / cold-start
		if step.WorkPackageID != "" {
			if pkg := st.Packages[step.WorkPackageID]; pkg != nil {
				if err := e.autoCommitWriterChanges(st, pkg, step); err != nil {
					step.Status = StepNeedsHuman
					step.Err = err.Error()
					pkg.Status = PkgNeedsHuman
					pkg.Reason = err.Error()
					st.NeedsHuman = true
					st.Reason = err.Error()
					_ = e.feedStepStatus(st, step, completedRec.Seq, "needs-human",
						fmt.Sprintf("步骤 %s（成员 %s）自动提交写者改动失败：%s", step.ID, step.MemberID, err.Error()))
					_ = e.persistRun(st.ID)
					return
				}
				step.Status = StepDone
				pkg.Status = PkgAwaitingReview
				pkg.CodeVersion++
				pkg.Reason = "执行完成，等待审查"
				e.cancelSupersededAutoReviewSteps(st, pkg)
				_ = e.feedStepDone(st, step, completedRec.Seq)
				if pkg.AutoReview {
					// P7c：写者真实写入后自动派发只读审阅；writer 步骤内的 review 原始文本不参与自动审阅。
					e.dispatchAutoReviews(st, pkg, step)
				} else {
					// 若运行中已产出 review 或修复文件，则按审查校验；不根据 final 文本伪造审查结论
					raw := firstRaw(ev.ReviewRaw, meta.ReviewRaw)
					if len(raw) == 0 {
						raw = outboxReviewIfPresent(meta.Artifacts)
					}
					if len(raw) > 0 {
						_ = e.applyReview(st, pkg, step.MemberID, raw)
					}
				}
			} else {
				step.Status = StepDone
				_ = e.feedStepDone(st, step, completedRec.Seq)
			}
		} else {
			step.Status = StepDone
			_ = e.feedStepDone(st, step, completedRec.Seq)
			// 无包只读 lead/continue/resume/cold-start 步骤完成后，仅从本次收集到的权威
			// ArtifactRecord 解析 questions.json；无效批次交人（needs-human + system feed），不建卡。
			if step.ReadOnly {
				if e.isFinalVerdictStep(st, step) {
					// P7f：自动 analyst 终验步骤只走终验归约，不解析 questions/不再次自动派发 plan。
					e.finishFinalVerdictStep(st, step, completedRec.Seq)
				} else {
					if qerr := e.applyQuestionsFromStep(st, step); qerr != nil {
						st.NeedsHuman = true
						if st.Reason == "" {
							st.Reason = qerr.Error()
						} else {
							st.Reason += "；" + qerr.Error()
						}
					} else {
						// P7b：只读无包 analyst 步骤完成后，若已收集到 plan.json，校验 spec/plan 并自动派发工作包。
						// 所有校验在改状态前完成；已有包、blocking 待答问题或非 analyst 步骤直接不派。
						e.maybeDispatchPlanFromAnalystStep(st, step)
					}
				}
			}
		}
	}
	_ = e.persistRun(st.ID)
	// 触发依赖就绪的排队步骤；不自动预生成 review 或 rework 命令。
	e.scheduleAfterChange()
}

func firstRaw(a, b json.RawMessage) json.RawMessage {
	if len(a) > 0 {
		return a
	}
	return b
}

func outboxReviewIfPresent(list []ArtifactRecord) []byte {
	for _, a := range list {
		if a.Name == "review.json" {
			b, err := os.ReadFile(a.Path)
			if err == nil {
				return b
			}
		}
	}
	return nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (e *Engine) lockMemberForUnknownStop(st *RunState, step *Step, reason string) {
	sess := e.sessions[st.SessionID]
	if sess == nil {
		return
	}
	mb := sess.Bindings[string(step.MemberID)]
	mb.MemberID = step.MemberID
	mb.Locked = true
	mb.LockedStepID = step.ID
	mb.LockReason = reason
	sess.Bindings[string(step.MemberID)] = mb
	_ = e.persistSession(sess)
}

func recordStepStopFacts(step *Step, facts agent.StopFacts) {
	prev := step.StopFacts
	merged := agent.StopFacts{
		Requested:         step.CancelRequested,
		DeliveryReceipt:   facts.DeliveryReceipt,
		ProcessTreeReaped: facts.ProcessTreeReaped,
		ClosedOutputs:     facts.ClosedOutputs,
		ToolEvidence:      mergeEvidenceList(nil, facts.ToolEvidence),
		EffectEvidence:    mergeEvidenceList(nil, facts.EffectEvidence),
		UnknownTools:      mergeStringUnion(nil, facts.UnknownTools),
		UnknownEffects:    mergeStringUnion(nil, facts.UnknownEffects),
		UnknownScopes:     mergeStringUnion(nil, facts.UnknownScopes),
		ObservedAt:        facts.ObservedAt,
	}
	if prev != nil {
		merged.DeliveryReceipt = prev.DeliveryReceipt || merged.DeliveryReceipt
		merged.ProcessTreeReaped = prev.ProcessTreeReaped || merged.ProcessTreeReaped
		merged.ClosedOutputs = prev.ClosedOutputs || merged.ClosedOutputs
		merged.ToolEvidence = mergeEvidenceList(prev.ToolEvidence, merged.ToolEvidence)
		merged.EffectEvidence = mergeEvidenceList(prev.EffectEvidence, merged.EffectEvidence)
		merged.UnknownTools = mergeStringUnion(prev.UnknownTools, merged.UnknownTools)
		merged.UnknownEffects = mergeStringUnion(prev.UnknownEffects, merged.UnknownEffects)
		merged.UnknownScopes = mergeStringUnion(prev.UnknownScopes, merged.UnknownScopes)
		if merged.ObservedAt.IsZero() {
			merged.ObservedAt = prev.ObservedAt
		}
	}
	// Requested 只能来自引擎的取消意图，驱动回报不能自行置真。
	merged.Requested = step.CancelRequested
	step.StopFacts = &merged
}

func (e *Engine) clearMemberStopLock(st *RunState, step *Step, body string) {
	sess := e.sessions[st.SessionID]
	if sess == nil {
		return
	}
	mb, exists := sess.Bindings[string(step.MemberID)]
	if !exists || !mb.Locked {
		return
	}
	if mb.LockedStepID != "" && mb.LockedStepID != step.ID {
		return
	}
	mb.Locked = false
	mb.LockedStepID = ""
	mb.LockReason = ""
	sess.Bindings[string(step.MemberID)] = mb
	_ = e.persistSession(sess)
	_, _ = e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "member-unlocked", StepID: step.ID, MemberID: string(step.MemberID), Body: body,
	})
}

// unlockMemberIfStopped 在 StopFacts 满足完整停止证明（ProvenStopped）且相应墓碑已闭合或写键已释放时解除成员锁。
// Abandoned 的预留仍要求完整停证（含覆盖全部写键或显式 release）才解锁，但墓碑本身永不消除。
func (e *Engine) unlockMemberIfStopped(st *RunState, step *Step, facts *agent.StopFacts) {
	if facts == nil {
		return
	}
	// 驱动报告的 facts.Requested 由 RecordStopFacts 保留原请求值；用持久化后的 StopFacts 判定
	intentID := scopeIntentID(step)
	ts, ok, err := e.scopes.Tombstone(intentID)
	if err != nil {
		return
	}
	if !ok || !ts.HasStopFacts {
		// 完整空写集没有 ScopeManager 写域墓碑，但停止事实仍须能解除取消后的成员锁。
		if !step.StartedAt.IsZero() && step.ActionPlan.WriteKeys.Complete &&
			len(step.ActionPlan.WriteKeys.Keys) == 0 && facts.ProvenStopped() {
			e.clearMemberStopLock(st, step, "已收到完整停止证明，解除无写域步骤的成员锁")
		}
		return
	}
	sd := EvaluateStopProof(ts.StopFacts)
	if !sd.Stopped {
		return
	}
	// 继承共享预留的续改步骤被取消并收到完整停证时，只解锁成员进程互斥，绝不通过下面的兜底
	// 逐键释放回路绕过 tryReleaseScope 的共享守卫去释放初始写者预留（否则候选未发布/交接即失去写域保护）。
	sharedHeld := e.scopeIntentSharedWithWriter(st, step) && !e.sharedScopeReleaseAllowed(st, step)
	// 尝试按已覆盖写键释放（非 Abandoned）；Abandoned 保持 Phase=Abandoned
	e.tryReleaseScope(st, step)
	tsAfter, ok2, _ := e.scopes.Tombstone(intentID)
	if ok2 && tsAfter.Phase != ScopePhaseAbandoned && tsAfter.Phase != ScopePhaseSettled && !allTombstoneKeysReleased(tsAfter) {
		// ProvenStopped 但写键证据未全释放：对于取消步骤的 tombstone，确认工具/效果证据齐全即可解锁成员进程互斥，
		// 但写域 tombstone 仍保留直到显式证据释放。这里按 I3「ProvenStopped 且 tombstone 写键已释放或闭合」解锁：
		// 先补执行器关闭证据闭合全部写键（非 Abandoned）。
		if sharedHeld {
			// 共享初始写者预留仍受保护：不得在此补闭合；仅解除成员进程锁，由发布/auto pass/人工交接显式释放。
		} else if tsAfter.Phase != ScopePhaseAbandoned {
			for _, k := range tsAfter.WriteKeys {
				_, _ = e.scopes.ApplyEvidence(ScopeEvidence{
					IntentID: intentID, ScopeRef: DomainScopeRef(k), Kind: "executor-closed",
					Verified: true, Ref: "stop-facts-closed:" + step.ID, Revision: tsAfter.Revision,
				})
			}
		} else {
			return // Abandoned 维持不自动解锁（人工决定已落盘，保持保守阻断直到明确处理）
		}
	}
	if sharedHeld {
		e.clearMemberStopLock(st, step, "已收到完整停止证明，解除成员进程锁；共享的初始写者写域预留仍保留至发布或人工交接")
		return
	}
	e.clearMemberStopLock(st, step, "已收到完整停止证明且写域证据闭合，解除成员锁")
}

func (e *Engine) lockScopeTombstones(st *RunState, step *Step) {
	intentID := scopeIntentID(step)
	// 完整写域只需保留实际写键；只有写域本身 Unknown 才扩大为通配屏障。
	if !step.ActionPlan.WriteKeys.Complete {
		_ = e.st.AddTombstone(st.ID, store.Tombstone{
			ID: intentID, DomainKind: "unknown", Identity: st.Repo, Resource: "*",
			Reason: "未证实工具/副作用停止，tombstone 持续保留", OwnerRunID: st.ID,
		})
	}
	for _, k := range step.ActionPlan.WriteKeys.Keys {
		_ = e.st.AddTombstone(st.ID, store.Tombstone{
			ID: intentID + ":" + k.Resource, DomainKind: k.Kind, Identity: k.Identity,
			Resource: k.Resource, Reason: "未证实停止写域锁", OwnerRunID: st.ID,
		})
	}
}

func (e *Engine) tryReleaseScope(st *RunState, step *Step) {
	// 已证 ProvenStopped 时释放本步预留写域 tombstone；Abandoned 的墓碑绝不消除
	intentID := scopeIntentID(step)
	// 继承共享预留的续改步骤（rework/manual resume）自身 WriteNone/取消/失败时不得提前释放
	// 初始写者的写域预留（否则候选尚未合并/交接就失去写域保护）；只有发布、auto pass 闭合或
	// 人工打回交接（PendingManualRework）这些显式释放路径才能释放共享预留守卫。
	if e.scopeIntentSharedWithWriter(st, step) && !e.sharedScopeReleaseAllowed(st, step) {
		return
	}
	ts, ok, err := e.scopes.Tombstone(intentID)
	if err != nil || !ok || ts.Phase == ScopePhaseAbandoned || ts.Phase == ScopePhaseSettled {
		return
	}
	// 对 UnknownWrite（空集合但 Unknown 声明）墓碑，ApplyEvidence 需至少覆盖一个真实键；
	// 此处逐键释放完整写键（ReleasedScopes 覆盖全部写键；ApplyEvidence 不会把 Phase 置 settled，
	// 后续由发布/交接/显式收口流程处理阶段）。
	if len(ts.WriteKeys) == 0 {
		return
	}
	for _, k := range ts.WriteKeys {
		_, _ = e.scopes.ApplyEvidence(ScopeEvidence{
			IntentID: intentID, ScopeRef: DomainScopeRef(k), Kind: "executor-closed",
			Verified: true, Ref: "step-stop-proof:" + step.ID, Revision: ts.Revision,
		})
	}
}

// scopeIntentSharedWithWriter 判断该步骤的写域 IntentID 是否被同包另一个非只读写者步骤共用
// （即它从初始写者继承了仍有效的预留，而不是独占的新预留）。
func (e *Engine) scopeIntentSharedWithWriter(st *RunState, step *Step) bool {
	if st == nil || step == nil || step.WorkPackageID == "" {
		return false
	}
	id := scopeIntentID(step)
	for _, s := range st.Steps {
		if s == nil || s.ID == step.ID || s.ReadOnly || s.WorkPackageID != step.WorkPackageID {
			continue
		}
		if scopeIntentID(s) == id {
			return true
		}
	}
	return false
}

// sharedScopeReleaseAllowed 只在包发布/auto pass 闭合（写域保护不再需要）或人工打回正在做写域交接时，
// 才允许释放被多个写者共享的初始写者预留。手工/自动续改步骤自己的失败或取消不在此列。
func (e *Engine) sharedScopeReleaseAllowed(st *RunState, step *Step) bool {
	pkg := st.Packages[step.WorkPackageID]
	if pkg == nil {
		return true
	}
	switch pkg.Status {
	case PkgPublished:
		return true
	case PkgPassed:
		return !frozenWorkManual(st, e.sessions[st.SessionID])
	}
	return st.PendingManualRework != nil && st.PendingManualRework.PackageID == pkg.ID
}

// inheritWriterScopeIntent 让同一工作包、同一成员、同一 worktree 的后续写步骤（自动打回/人工续改）
// 沿用最近一个仍持有活跃写域预留的初始/自动打回/人工续改完成步骤，而不是新建与之重叠的新 IntentID。
// 背景（真实 E2E3）：写者正常完成后其写域预留按设计保留到合并/发布，canAdmit 已允许同成员下一写者继承，
// 但工具级 ScopeManager.Admit 只认 req.IntentID 自身预留；若 rework 新建 IntentID，每次写/outbox 工具调用
// 都会被旧预留以“未释放写域重叠”拒绝，自动打回永远无法落盘。仅当旧预留活跃、无 Unknown 屏障且逐键覆盖
// 新步骤全部 ActionPlan+outbox 写键时才继承；否则保持新 IntentID（fail-closed，交给原有门禁拒绝）。
//
// 真实 E2E12：人工打回交接会先释放初始写者的写域预留，manual resume 因此以新的 IntentID 继续写；
// 该续改完成后，随后自动 rework 仍只回看初始写者，找不到活跃预留而新建重叠 IntentID，被 manual resume
// 的未释放预留拒绝。因此不能只认初始写者，必须按 StepOrder 从最近完成的同 lineage 写步骤开始查找。
// 冷启动步骤（StepKindColdStart）不在可继承范围内：既有 hardening 契约要求显式 resume 冷启动步骤
// 生成独立写域预留，不复用冷启动承接的旧 IntentID。
func (e *Engine) inheritWriterScopeIntent(st *RunState, step *Step) {
	if e == nil || e.scopes == nil || st == nil || step == nil || step.ReadOnly || step.ScopeIntentID != "" ||
		(step.Kind != StepKindRework && step.Kind != StepKindResume) || step.WorkPackageID == "" {
		return
	}
	wt := stepWorktreeIdentity(step)
	if wt == "" || !step.ActionPlan.WriteKeys.Complete || len(step.ActionPlan.WriteKeys.Keys) == 0 {
		return
	}
	for i := len(st.StepOrder) - 1; i >= 0; i-- {
		old := st.Steps[st.StepOrder[i]]
		if old == nil || old.ID == step.ID || !isWriterScopeLineageKind(old.Kind) || old.WorkPackageID != step.WorkPackageID ||
			old.MemberID != step.MemberID || old.ReadOnly || old.CancelRequested || old.Status != StepDone ||
			stepWorktreeIdentity(old) != wt {
			continue
		}
		oldIntent := scopeIntentID(old)
		ts, ok, err := e.scopes.Tombstone(oldIntent)
		if err != nil || !ok {
			return
		}
		if ts.Phase == ScopePhaseSettled || ts.Phase == ScopePhaseAbandoned || ts.Phase == ScopePhaseCancelling || allTombstoneKeysReleased(ts) {
			return
		}
		if ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 || ts.Member != string(step.MemberID) || ts.RunID != st.ID {
			return
		}
		keys := append([]agent.DomainKey(nil), step.ActionPlan.WriteKeys.Keys...)
		keys = append(keys, outboxDomainKeys(st, step)...)
		for _, k := range keys {
			if !reservationCoversKey(ts, k) {
				return
			}
		}
		step.ScopeIntentID = oldIntent
		return
	}
}

// isWriterScopeLineageKind 限定可被后续写步骤继承活跃写域预留的前驱种类：
// 初始写者、自动打回、人工续改。冷启动步骤显式排除（见 inheritWriterScopeIntent 注释）。
func isWriterScopeLineageKind(kind string) bool {
	switch kind {
	case StepKindInitial, StepKindRework, StepKindResume:
		return true
	default:
		return false
	}
}

// canColdStart 仅当原后端会话非空、origin 为 resume、且 cwd/entry/entryVersion/FrozenRules digest 与冻结上下文完全一致才允许。
func (e *Engine) canColdStart(st *RunState, step *Step) (bool, string) {
	sess := e.sessions[st.SessionID]
	if sess == nil || !sess.Frozen {
		return false, "工作会话未冻结"
	}
	if step.FrozenRulesDigest != sess.RulesDigest {
		return false, "FrozenRules digest 不匹配"
	}
	if step.BackendSessionID == "" {
		return false, "原步骤没有后端会话 ID（非 resume 旧会话），新建会话报 session-expired 不自动冷启"
	}
	if step.Origin != "resume" && step.PriorSessionID == "" {
		return false, "原步骤不是 resume 已有后端会话，不自动冷启"
	}
	mb, ok := sess.Bindings[string(step.MemberID)]
	if !ok {
		return false, "找不到成员冻结绑定"
	}
	// cwd 必须与该成员冻结 cwd 一致（冻结 cwd 取成员 FrozenRules 显式绑定 cwd 或会话根 cwd，不随某步临时 cwd 漂移）
	frozenCwd := firstNonEmpty(bindingFrozenCwd(sess, step.MemberID), mb.Cwd, st.Cwd, sess.Dir)
	reqCwd := firstNonEmpty(step.RequestedCwdCheck, step.Cwd, step.Worktree)
	if !sameDirPath(reqCwd, frozenCwd) {
		return false, fmt.Sprintf("请求 cwd=%q 与冻结 cwd=%q 不一致", reqCwd, frozenCwd)
	}
	reqEntry := firstNonEmpty(step.RequestedEntryCheck, step.Entry)
	if reqEntry != mb.Entry {
		return false, "入口 Entry 与冻结绑定不一致"
	}
	reqVer := firstNonEmpty(step.RequestedEntryVersionCheck, step.EntryVersion)
	if reqVer != mb.EntryVersion {
		return false, "入口版本 EntryVersion 与冻结绑定不一致"
	}
	// 若历史 step 记录过 backendSessionID，要求与成员当前绑定一致（拒绝跨 session 串换）
	if mb.BackendSessionID != "" && step.BackendSessionID != "" && mb.BackendSessionID != step.BackendSessionID {
		return false, "BackendSessionID 与成员当前冻结会话绑定不一致"
	}
	return true, ""
}

func bindingFrozenCwd(sess *SessionState, m agent.MemberID) string {
	if sess == nil {
		return ""
	}
	for _, b := range sess.FrozenRules.Binding {
		if b.Member == m && b.Cwd != "" {
			return b.Cwd
		}
	}
	return ""
}

func sameDirPath(a, b string) bool {
	if a == "" || b == "" {
		return a == b
	}
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func (e *Engine) buildColdStart(st *RunState, old *Step) *Step {
	sess := e.sessions[st.SessionID]
	spec := old.StepSpec
	spec.RequestedCwdCheck = old.Cwd
	spec.RequestedEntryCheck = old.Entry
	spec.RequestedEntryVersionCheck = old.EntryVersion
	e.seq++
	spec.ID = fmt.Sprintf("cold-start-%d", e.seq)
	spec.Kind = StepKindColdStart
	spec.Origin = "cold-start"
	spec.ColdStarted = true
	spec.PriorSessionID = firstNonEmpty(old.PriorSessionID, old.BackendSessionID)
	spec.BackendSessionID = "" // 新建后端 session，不带旧会话上下文
	spec.ScopeIntentID = scopeIntentID(old)
	spec.FrozenRulesDigest = sess.RulesDigest
	spec.HandoffInput = mustLoadAuthorityHandoff(e.st.RunDir(st.ID))
	spec.Prompt = "【ColdStarted：原后端会话已明确失效，本会话为新建会话，不保留旧会话上下文；以下基于同一 FrozenRules 与权威 handoff 继续】\n" + old.Prompt
	return &Step{StepSpec: spec, Status: StepQueued, WriteState: WriteUnknown, CreatedAt: nowUTC()}
}

// startReworkAttempt 派一次打回：先持久化轮次变更 intent（PendingRework），再由 launchStep 启动。
func (e *Engine) startReworkAttempt(st *RunState, pkg *PackageState, reviewer agent.MemberID, issues []agent.Issue) (*Step, error) {
	sess := e.sessions[st.SessionID]
	mb, _, err := frozenMember(sess, pkg.Assignee)
	if err != nil {
		return nil, err
	}
	if mb.Locked {
		return nil, errors.New("成员锁未释放，不能派打回: " + mb.LockReason)
	}
	// 打回 cwd/worktree 必须沿用该包首次执行的 worktree（优先取该包初始 step 的实际 Worktree）
	wt := firstNonEmpty(pkg.Worktree, mb.Worktree, st.Cwd)
	for _, s := range st.Steps {
		if s.WorkPackageID == pkg.ID && s.Worktree != "" && s.Kind != StepKindRework {
			wt = s.Worktree
			break
		}
	}
	// 打回后端 session 优先取该包初始写者 step 实际使用的后端会话（ResultSessionID 或初始 BackendSessionID），
	// 确保 resume 的是真正写该包的会话而不是别的成员/旧绑定。
	backendSession := ""
	for _, s := range st.Steps {
		if s.WorkPackageID == pkg.ID && s.Kind == StepKindInitial {
			if bs := firstNonEmpty(s.ResultSessionID, s.BackendSessionID); bs != "" {
				backendSession = bs
				break
			}
		}
	}
	if backendSession == "" {
		backendSession = mb.BackendSessionID
	}
	// 额度：ReworkRounds 已用满 maxRounds（默认 3）时不再派第 maxRounds+1 次自动修改
	if pkg.ReworkRounds >= st.MaxRounds {
		pkg.Status = PkgNeedsHuman
		pkg.Reason = fmt.Sprintf("已用满 %d 次自动打回额度，再次 blocker fail 交人处理，不派第 %d 次自动修改", st.MaxRounds, st.MaxRounds+1)
		st.NeedsHuman = true
		st.Reason = pkg.Reason
		return nil, nil
	}
	scoped := make([]verdict.ScopedIssue, 0, len(issues))
	for _, is := range issues {
		scoped = append(scoped, verdict.ScopedIssue{Member: reviewer, Issue: is})
	}
	prompt := verdict.BuildReworkPrompt(pkg.ID, scoped)
	prompt += writerCommitGuidance(sess, pkg.Assignee)
	e.seq++
	attemptNo := pkg.ReworkRounds + 1
	spec := StepSpec{
		ID: fmt.Sprintf("rework-%s-r%d-%d", pkg.ID, attemptNo, e.seq), RunID: st.ID, SessionID: st.SessionID,
		MemberID: pkg.Assignee, RoleID: roleIDForMember(sess, pkg.Assignee),
		Cwd: wt, Worktree: wt,
		WorkPackageID: pkg.ID, Round: attemptNo, AgentID: mb.AgentID, Driver: mb.Driver,
		Entry: mb.Entry, EntryVersion: mb.EntryVersion, BackendSessionID: backendSession,
		Prompt: prompt, Kind: StepKindRework, Origin: "resume", ReworkAttempt: attemptNo,
		ActionPlan: defaultActionPlan(st, pkg.Assignee, pkg.Owns, e.seq),
		Owns:       append([]string(nil), pkg.Owns...), Depends: append([]string(nil), pkg.Depends...),
		FrozenRulesDigest: sess.RulesDigest, HandoffInput: mustLoadAuthorityHandoff(e.st.RunDir(st.ID)),
	}
	fillRoleStepSpec(&spec, sess, pkg.Assignee)
	step := &Step{StepSpec: spec, Status: StepQueued, WriteState: WriteUnknown, CreatedAt: nowUTC()}
	intentActionID := "rework-round:" + st.ID + ":" + pkg.ID + ":" + fmt.Sprint(attemptNo) + ":" + step.ID
	if _, _, err := e.st.Execute(context.Background(), st.ID, store.Intent{
		ActionID: intentActionID, Kind: "round.rework.intent", StepID: step.ID,
		Payload: mustJSON(map[string]any{
			"packageId": pkg.ID, "round": attemptNo, "member": step.MemberID,
			"backendSession": step.BackendSessionID, "cwd": step.Cwd,
		}),
	}, func(context.Context) ([]byte, error) {
		return []byte("intent-recorded"), nil
	}); err != nil {
		return nil, fmt.Errorf("persist round intent: %w", err)
	}
	pkg.PendingRework = &RoundAttempt{
		Number: attemptNo, StepID: step.ID, IntentID: intentActionID,
		Delivered: false, WriteState: WriteUnknown, State: "intent_saved", StartedAt: nowUTC(),
	}
	st.Steps[step.ID] = step
	st.StepOrder = append(st.StepOrder, step.ID)
	pkg.ActiveStepID = step.ID
	pkg.ReviewMember = reviewer
	pkg.Status = PkgReworking
	// 直接准入（在派前已检查成员锁、写域无冲突；若冲突则排队）
	if ok, _ := e.canAdmit(st, step); ok {
		if err := e.launchStep(st, step); err != nil {
			return nil, err
		}
	} else {
		e.enqueueStep(st, step)
	}
	return step, nil
}

func (e *Engine) confirmReworkConsumed(st *RunState, pkg *PackageState, step *Step) {
	if pkg.PendingRework != nil && pkg.PendingRework.StepID == step.ID {
		pkg.PendingRework.Delivered = step.Delivered
		pkg.PendingRework.WriteState = step.WriteState
		pkg.PendingRework.State = "consumed"
		pkg.ReworkRounds = pkg.PendingRework.Number
		pkg.PendingRework = nil
	} else if pkg.ReworkRounds < step.Round {
		pkg.ReworkRounds = step.Round
	}
}

// settlePendingReworkAfterNoWrite 在确认打回未发生代码写入时撤销打回计数（不消耗额度）。
func (e *Engine) settlePendingReworkAfterNoWrite(st *RunState, step *Step, noWrite bool) {
	pkg := st.Packages[step.WorkPackageID]
	if pkg == nil || pkg.PendingRework == nil || pkg.PendingRework.StepID != step.ID {
		return
	}
	p := pkg.PendingRework
	if p.Delivered || p.WriteState == WriteWritten || step.WriteState == WriteWritten {
		// 已送达或已发生写入，不能免费重开自动轮
		p.State = "consumed"
		pkg.ReworkRounds = p.Number
		pkg.PendingRework = nil
		pkg.Status = PkgNeedsHuman
		pkg.Reason = "打回已送达或已发生代码写入但未正常完成，禁止自动开启新轮"
		st.NeedsHuman = true
		st.Reason = pkg.Reason
		return
	}
	if noWrite && step.WriteState == WriteNone {
		// 已取证本轮没有发生新代码写入：不消耗打回计数，允许显式重试原会话
		p.State = "unconsumed-no-write"
		pkg.PendingRework = nil
		pkg.RetryableRework = true
		pkg.Status = PkgPending
		pkg.Reason = "本轮打回未发生代码写入，未消耗打回额度，可显式重试"
	} else {
		// 写入未知：绝不开新自动轮，直接交人
		p.State = "unknown-writes"
		p.WriteState = WriteUnknown
		pkg.PendingRework = nil
		pkg.Status = PkgNeedsHuman
		pkg.Reason = "打回是否发生代码写入未知（Unknown），禁止开新自动轮"
		st.NeedsHuman = true
		st.Reason = pkg.Reason
	}
}

func (e *Engine) markPendingReworkNeedsHuman(st *RunState, step *Step) {
	pkg := st.Packages[step.WorkPackageID]
	if pkg != nil && pkg.PendingRework != nil && pkg.PendingRework.StepID == step.ID {
		pkg.PendingRework.State = "needs-human"
		pkg.PendingRework = nil
		pkg.Status = PkgNeedsHuman
	}
}

func (e *Engine) applyReview(st *RunState, pkg *PackageState, reviewer agent.MemberID, raw []byte) error {
	return e.applyReviewWithArtifact(st, pkg, reviewer, raw, "")
}

// applyReviewWithArtifact 与 applyReview 相同，但允许调用方在真实可得时附带本次 review 绑定的候选提交 SHA，
// 仅用于 feed 事实消息的 Artifact 字段；空 artifact 表示不可得，绝不沿用旧候选冒充。
func (e *Engine) applyReviewWithArtifact(st *RunState, pkg *PackageState, reviewer agent.MemberID, raw []byte, artifact string) error {
	if pkg.Status == PkgPublished {
		// 已发布包的迟到普通 review 不得把发布记录改成 needs-human 或重置审阅状态。
		return nil
	}
	// 命令载荷 SHA 只有在核验为合法 OID 且等于候选写者 HEAD 后才可作为 feed artifact 事实。
	artifact = e.verifiedCandidateArtifact(st, pkg, artifact)
	if len(pkg.ReviewShards) > 0 {
		pkg.Status = PkgNeedsHuman
		pkg.Reason = "该包配置了审阅分片闸门，必须通过 review.submit 携带 ShardID/ShardMeta 经 ReviewGate 收齐，普通 review 不能直接通过"
		pkg.AutoBlockedReason = pkg.Reason
		st.NeedsHuman = true
		st.Reason = pkg.Reason
		_ = e.feedNeedsHuman(st, pkg, "review-shards-required", pkg.Reason)
		return errors.New(pkg.Reason)
	}
	res, err := verdict.ValidateReview(raw)
	if err == nil {
		pkg.ReviewMember = reviewer
		return e.applyValidatedReview(st, pkg, reviewer, res, artifact, nil)
	}
	// 协议 schema 错误：不当作业务 fail，不派写者改代码，不消耗打回轮。
	// 先在原 reviewer 会话做一次 JSON 合法化重发（Runner 的 Kind=repair 步），不计入打回轮。
	if pkg.SchemaRepairUsed {
		pkg.Status = PkgNeedsHuman
		pkg.Reason = "review.json schema 校验再次失败（已做过一次同 session 协议纠错），交人处理且不重跑写者: " + err.Error()
		st.NeedsHuman = true
		st.Reason = pkg.Reason
		feedErr := e.feedNeedsHuman(st, pkg, "review-schema-repair", pkg.Reason)
		return &reviewProtocolError{msg: pkg.Reason, feedErr: feedErr}
	}
	pkg.SchemaRepairUsed = true
	pkg.ReviewMember = reviewer
	if err := e.launchRepair(st, pkg, reviewer, raw, err.Error()); err != nil {
		pkg.Status = PkgNeedsHuman
		pkg.Reason = "协议纠错重发未能启动: " + err.Error()
		st.NeedsHuman = true
		st.Reason = pkg.Reason
		feedErr := e.feedNeedsHumanUnlessExplained(st, pkg, "repair-launch-failed", err.Error())
		return &reviewProtocolError{msg: pkg.Reason, feedErr: feedErr}
	}
	return &reviewProtocolError{msg: "review schema invalid, dispatched one same-session repair"}
}

func (e *Engine) launchRepair(st *RunState, pkg *PackageState, reviewer agent.MemberID, badRaw []byte, schemaErr string) error {
	sess := e.sessions[st.SessionID]
	mb, _, err := frozenMember(sess, reviewer)
	if err != nil {
		return err
	}
	e.seq++
	prompt := fmt.Sprintf(
		"你上一条 review.json 未通过协议校验：%s。原输出：\n%s\n请只重发符合 schema 的合法 JSON 原文（verdict/summary/issues 字段齐全），不要修改任何代码文件、不要解释。",
		schemaErr, string(badRaw),
	)
	spec := StepSpec{
		ID: fmt.Sprintf("repair-review-%s-%d", pkg.ID, e.seq), RunID: st.ID, SessionID: st.SessionID,
		MemberID: reviewer, RoleID: roleIDForMember(sess, reviewer),
		Cwd: firstNonEmpty(mb.Worktree, mb.Cwd, st.Cwd), Worktree: firstNonEmpty(mb.Worktree, mb.Cwd, st.Cwd),
		WorkPackageID: pkg.ID, Round: pkg.ReworkRounds, AgentID: mb.AgentID, Driver: mb.Driver,
		Entry: mb.Entry, EntryVersion: mb.EntryVersion, BackendSessionID: mb.BackendSessionID,
		Prompt: prompt, Kind: StepKindRepair, Origin: "resume", IsRepair: true,
		ActionPlan:        agent.ActionPlan{ID: fmt.Sprintf("ap-repair-%d", e.seq), MemberID: string(reviewer), WriteKeys: agent.DomainSet{Complete: true}},
		FrozenRulesDigest: sess.RulesDigest, ReadOnly: true,
	}
	fillRoleStepSpec(&spec, sess, reviewer)
	step := &Step{StepSpec: spec, Status: StepQueued, WriteState: WriteNone, CreatedAt: nowUTC()}
	st.Steps[step.ID] = step
	st.StepOrder = append(st.StepOrder, step.ID)
	pkg.Status = PkgReviewing
	pkg.ActiveStepID = step.ID
	if ok, _ := e.canAdmit(st, step); ok {
		return e.launchStep(st, step)
	}
	e.enqueueStep(st, step)
	return nil
}

func (e *Engine) applyValidatedReview(st *RunState, pkg *PackageState, reviewer agent.MemberID, res *verdict.ReviewResult, artifact string, aggregateMembers []agent.MemberID) error {
	pkg.LastIssues = res.Review.Issues
	if res.NeedsHuman {
		pkg.Status = PkgNeedsHuman
		pkg.Reason = "审核结果协议语义无效需交人处理"
		st.NeedsHuman = true
		st.Reason = pkg.Reason
		return mergeFeedError(nil, e.feedReviewNeedsHuman(st, pkg, pkg.Reason))
	}
	var cancelFeedErr error
	if pkg.PendingRework != nil {
		if cur := st.Steps[pkg.PendingRework.StepID]; cur != nil &&
			(cur.Status == StepQueued || cur.Status == StepRunning || cur.Status == StepCancelling) {
			if res.NormalizedVerdict == "pass" && cur.Status == StepQueued {
				// 新审 pass 到达时未启动的排队打回直接作废，不能随后继续消耗轮次。
				cur.Status = StepCancelled
				cur.CancelRequested = true
				cur.WriteState = WriteNone
				cur.Reason = "新的审查已通过，撤销未启动的排队打回"
				// 撤销后 ActiveStepID 不得仍指向从未启动的 queued 打回；恢复到最近真实产出步骤，供 feed refs 使用。
				restorePackageActiveStep(st, pkg)
				cancelFeedErr = e.feedStepStatus(st, cur, 0, "cancelled",
					fmt.Sprintf("步骤 %s（成员 %s，类型 rework）已取消：%s", cur.ID, cur.MemberID, cur.Reason))
			} else {
				// 正在启动/执行的打回仍属于当前轮；对旧提交的重复 blocker/pass 不得再派生一次。
				return nil
			}
		}
	}
	if res.NormalizedVerdict == "pass" {
		// 新审 pass 即可正常闭环（即使此前已用满打回额度）；清除任何旧 PendingRework 意图，不用预生成打回。
		if pkg.Status == PkgPublished {
			// 已发布的包重复收到 pass 审阅时严格幂等：不改写任何发布字段，也绝不重复合并。
			return nil
		}
		pkg.ReviewPassed = true
		pkg.PendingRework = nil
		pkg.RetryableRework = false
		pkg.Status = PkgPassed
		pkg.Reason = "审查通过（NormalizedVerdict=pass）"
		feedErr := errors.Join(cancelFeedErr, e.feedReviewResult(st, pkg, reviewer, res, artifact, aggregateMembers))
		// 旧单审路径没有真实 ReviewGate 收齐裁定：manual 保持 passed；auto 保守停在 passed 并写明未接入/未收齐分片。
		pubErr := e.publishPassedPackage(st, pkg, reviewer, nil, nil)
		return mergeFeedError(pubErr, feedErr)
	}
	// 只有实际自动 blocker fail（NormalizedVerdict == "fail"）才触发打回
	if pkg.PendingRework != nil {
		if cur := st.Steps[pkg.PendingRework.StepID]; cur != nil && (cur.Status == StepRunning || cur.Status == StepQueued) {
			return nil // 上一轮打回仍在进行，不重复派打回
		}
	}
	if reviewer == "" {
		reviewer = agent.MemberID("reviewer")
	}
	reviewFeedErr := e.feedReviewResult(st, pkg, reviewer, res, artifact, aggregateMembers)
	step, err := e.startReworkAttempt(st, pkg, reviewer, res.Review.Issues)
	if err != nil {
		pkg.Status = PkgNeedsHuman
		pkg.Reason = "打回无法派生: " + err.Error()
		st.NeedsHuman = true
		st.Reason = pkg.Reason
		return mergeFeedError(err, errors.Join(reviewFeedErr, e.feedReworkFailed(st, pkg, err.Error())))
	}
	if step == nil {
		return mergeFeedError(nil, errors.Join(reviewFeedErr, e.feedReworkExhausted(st, pkg)))
	}
	return mergeFeedError(nil, errors.Join(reviewFeedErr, e.feedReworkDispatched(st, pkg, step, res.Review.Issues)))
}

// ---------------------------------------------------------------------------
// Handoff 复制与 Outbox 白名单收集
// ---------------------------------------------------------------------------

func writeAuthorityHandoff(runDir string, files map[string][]byte) error {
	if len(files) == 0 {
		return nil
	}
	base := filepath.Join(runDir, "handoff")
	for rel, data := range files {
		clean, err := safeRelativePath(rel)
		if err != nil {
			return fmt.Errorf("非法 handoff 相对路径 %q: %w", rel, err)
		}
		dst := filepath.Join(base, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		if err := writeFileAtomic(dst, data); err != nil {
			return err
		}
	}
	return nil
}

func readAuthorityHandoff(runDir string) map[string][]byte {
	out := make(map[string][]byte)
	base := filepath.Join(runDir, "handoff")
	_ = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(base, p)
		if rerr != nil {
			return nil
		}
		if strings.HasPrefix(filepath.ToSlash(rel), "members/") {
			return nil // 成员 outbox 收集件不混入公共权威输入
		}
		if b, rerr := os.ReadFile(p); rerr == nil {
			out[filepath.ToSlash(rel)] = b
		}
		return nil
	})
	return out
}

func copyAuthorityToWorktree(authDir string, extra map[string][]byte, workDir string) error {
	dstRoot := filepath.Join(workDir, ".coagents", "handoff")
	if err := os.MkdirAll(dstRoot, 0o700); err != nil {
		return err
	}
	if authDir != "" {
		_ = filepath.WalkDir(authDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			rel, rerr := filepath.Rel(authDir, p)
			if rerr != nil {
				return nil
			}
			b, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			dst := filepath.Join(dstRoot, rel)
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return err
			}
			return writeFileAtomic(dst, b)
		})
	}
	for rel, b := range extra {
		clean, err := safeRelativePath(rel)
		if err != nil {
			return err
		}
		dst := filepath.Join(dstRoot, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		if err := writeFileAtomic(dst, b); err != nil {
			return err
		}
	}
	return nil
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-out-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(path)
		return os.Rename(name, path)
	}
	return nil
}

func safeRelativePath(rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", errors.New("路径为空")
	}
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "\\") || len(rel) >= 2 && rel[1] == ':' {
		return "", errors.New("禁止绝对路径")
	}
	normSlash := strings.ReplaceAll(rel, "\\", "/")
	for _, seg := range strings.Split(normSlash, "/") {
		if seg == ".." {
			return "", errors.New("禁止 .. 路径分段逃逸")
		}
	}
	norm := filepath.ToSlash(filepath.Clean(rel))
	if norm == "." || strings.HasPrefix(norm, "../") || norm == ".." {
		return "", errors.New("禁止 .. 路径逃逸")
	}
	return norm, nil
}

// memberOutboxWhitelist 把角色 Owns（outbox/xxx）映射到成员 outbox 根下的相对文件名。
// 规则：Owns 形如 "outbox/report.md" -> "report.md"；不以 "outbox/" 开头的简单文件名（如 "report.md"）
// 直接作为成员 outbox 相对路径；多级非 outbox/ 路径或绝对路径或 .. 分段一律拒绝。本函数不设默认白名单。
func memberOutboxWhitelist(owns []string, memberID agent.MemberID) (map[string]bool, error) {
	allowed := make(map[string]bool)
	for _, o := range owns {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		slash := filepath.ToSlash(o)
		clean, err := safeRelativePath(slash)
		if err != nil {
			return nil, fmt.Errorf("非法 outbox 白名单项 %q: %w", o, err)
		}
		if strings.HasPrefix(clean, "outbox/") {
			clean = strings.TrimPrefix(clean, "outbox/")
		} else if strings.Contains(clean, "/") {
			// 拒绝把非 outbox/ 的多级路径当成员 outbox 白名单
			return nil, fmt.Errorf("outbox 白名单项必须是 outbox/<file> 形式: %q", o)
		}
		if clean == "" || clean == "." || strings.HasPrefix(clean, "outbox/") {
			return nil, fmt.Errorf("无效 outbox 白名单文件名 %q（成员=%s）", clean, memberID)
		}
		allowed[filepath.ToSlash(clean)] = true
	}
	return allowed, nil
}

type fileFingerprint struct {
	sha     string
	size    int64
	modTime time.Time
}

func snapshotOutbox(workDir string, memberID agent.MemberID) (map[string]fileFingerprint, error) {
	dir := filepath.Join(workDir, ".coagents", "outbox", string(memberID))
	out := make(map[string]fileFingerprint)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		out[filepath.ToSlash(rel)] = fileFingerprint{sha: store.DigestBytes(b), size: int64(len(b)), modTime: info.ModTime()}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	return out, err
}

// snapshotForeignOutboxes 记录本步成员目录之外的 outbox/<other>/... 文件快照，用于检测跨成员越权写入。
func snapshotForeignOutboxes(workDir string, memberID agent.MemberID) (map[string]string, error) {
	base := filepath.Join(workDir, ".coagents", "outbox")
	out := make(map[string]string)
	_ = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(base, p)
		if rerr != nil {
			return nil
		}
		parts := strings.SplitN(filepath.ToSlash(rel), "/", 2)
		if len(parts) == 2 && parts[0] == string(memberID) {
			return nil
		}
		if b, rerr := os.ReadFile(p); rerr == nil {
			out[filepath.ToSlash(rel)] = store.DigestBytes(b)
		}
		return nil
	})
	return out, nil
}

func collectStepOutbox(
	runDir, workDir string, memberID agent.MemberID, owns []string,
	before map[string]fileFingerprint, foreignBefore map[string]string, stepKind, stepID string,
) ([]ArtifactRecord, error, string) {
	if workDir == "" {
		return nil, errors.New("step worktree 为空，拒绝收集 outbox"), ""
	}
	// 若收集到的 workDir 不在预期内（比如不存在），报错
	if _, err := os.Stat(workDir); err != nil {
		return nil, fmt.Errorf("worktree %q 不存在或不可访问: %w", workDir, err), ""
	}
	// 1. 检查跨成员目录越权写入（其它成员目录新增或修改）
	foreignAfter, err := snapshotForeignOutboxes(workDir, memberID)
	if err != nil {
		return nil, err, ""
	}
	for rel, sum := range foreignAfter {
		if prev, ok := foreignBefore[rel]; !ok || prev != sum {
			return nil, fmt.Errorf("越权写入其它成员 outbox 或非法 outbox 根路径: outbox/%s（当前成员 %s 只允许写自己的目录）", rel, memberID), "wrong-member-outbox"
		}
	}
	// 2. 白名单检查：成员 outbox 内出现未列出的文件（例如 coder outbox 里放 review.json）一律拒绝
	allowed, err := memberOutboxWhitelist(owns, memberID)
	if err != nil {
		return nil, err, "invalid-whitelist"
	}
	memberDir := filepath.Join(workDir, ".coagents", "outbox", string(memberID))
	after, err := snapshotOutbox(workDir, memberID)
	if err != nil {
		return nil, err, ""
	}
	// 对每个在 outbox 中出现的文件（含 step 前就有的越权文件，若本步声称提交它）：只要不在白名单就拒绝。
	// 先检查本次新增/修改的文件；如果工作树里本就有别人的越权文件则仅忽略未改动的非本步文件？——
	// 计划要求「越权文件（不在白名单的文件，如 review.json 出现在 coder 的 outbox 里）返回具体诊断并拒绝接纳」。
	// 为准确诊断「本步越权写」，凡 after 中存在且不在白名单的文件，只要它是本步新增/修改（或目录里只有越权文件）就拒绝；
	// 更严格地：outbox 内任何非白名单文件都视为污染并拒绝（本步开始前 Engine 不预置越权文件）。
	for rel := range after {
		if !allowed[rel] {
			if strings.Contains(rel, "..") || filepath.IsAbs(rel) {
				return nil, fmt.Errorf("路径逃逸文件 %s", rel), "path-escape"
			}
			return nil, fmt.Errorf("outbox 中存在不在成员 %s 白名单内的文件 %q（允许：%s）", memberID, rel, allowedListString(allowed)), "unlisted-file"
		}
	}
	// 3. 只收集本步新增或内容变化的文件，且格式有效
	var records []ArtifactRecord
	names := make([]string, 0, len(after))
	for rel := range after {
		names = append(names, rel)
	}
	// 按文件名排序保证稳定
	sortStrings(names)
	for _, rel := range names {
		fp := after[rel]
		// 旧文件/别人留下的文件不得当作本步产出；但本步重写相同字节（sha/size 相同、mtime 已更新）仍是
		// 本步交付：例如 analyst 读取上一 run 遗留的 plan.json 并原样重新写出，若只看 sha 会漏收导致
		// 计划未派发、run 停在 idle。mtime 未变的纯遗留文件仍跳过。
		if prev, ok := before[rel]; ok && prev.sha == fp.sha && prev.size == fp.size && prev.modTime.Equal(fp.modTime) {
			continue
		}
		src := filepath.Join(memberDir, filepath.FromSlash(rel))
		b, err := os.ReadFile(src)
		if err != nil {
			return nil, fmt.Errorf("读取本步产物 %s 失败: %w", rel, err), ""
		}
		if err := validateArtifactByName(rel, b, stepKind); err != nil {
			return nil, fmt.Errorf("文件 %s schema 校验失败: %w", rel, err), "schema-invalid"
		}
		// 复制回权威 runs/<runID>/handoff/members/<memberID>/ 下（保持白名单相对路径，扁平或子目录均安全）
		dstRel := filepath.Join("handoff", "members", string(memberID), filepath.FromSlash(rel))
		dst := filepath.Join(runDir, dstRel)
		if err := writeFileAtomic(dst, b); err != nil {
			return nil, err, ""
		}
		// 每步独立不可变证据副本：目录名用 sha256(stepID)（纯十六进制，无路径穿越/Windows 非法字符），
		// 与 canonical 最新路径分开；canonical 仍按旧语义写入同一 handoff/members 路径供旧读取沿用。
		// 后续同成员同名文件覆盖 canonical 不会影响本步 SnapshotPath，终验读取优先使用它并核 SHA256。
		snapDst := filepath.Join(runDir, "step-artifacts", store.DigestBytes([]byte(stepID)), filepath.FromSlash(rel))
		if err := writeFileAtomic(snapDst, b); err != nil {
			return nil, fmt.Errorf("写入每步独立权威证据副本 %s 失败: %w", snapDst, err), ""
		}
		rec := ArtifactRecord{
			Name: rel, Path: dst, SnapshotPath: snapDst, SourcePath: src, SHA256: store.DigestBytes(b),
			Size: int64(len(b)), StepID: stepID, Collected: nowUTC(),
		}
		records = append(records, rec)
	}
	// 写 hash 清单 JSON（原文件 hash 记录）
	if len(records) > 0 {
		hashes := make(map[string]string, len(records))
		manifest := filepath.Join(runDir, "handoff", "members", string(memberID), "outbox-hashes.json")
		if prevRaw, err := os.ReadFile(manifest); err == nil {
			_ = json.Unmarshal(prevRaw, &hashes) // 合并已有 hash 记录，不覆盖抹掉前序文件 hash
		}
		for _, r := range records {
			hashes[r.Name] = r.SHA256
		}
		if err := writeJSONAtomic(manifest, hashes); err != nil {
			return nil, err, ""
		}
	}
	return records, nil, ""
}

func validateArtifactByName(name string, b []byte, stepKind string) error {
	switch filepath.Base(name) {
	case "review.json":
		// 若是 repair step 产出的 review，按 review schema 校验；review 文件必须合法
		if _, err := verdict.ValidateReview(b); err != nil {
			return err
		}
	case "verdict.json":
		// 有 verdict 文件时至少要求合法 JSON 对象；AC 列表校验由 review/gate 上层执行
		var m map[string]json.RawMessage
		if err := json.Unmarshal(b, &m); err != nil || m == nil {
			return errors.New("verdict.json 必须是 JSON 对象")
		}
	case "plan.json", "questions.json":
		if !json.Valid(b) {
			return errors.New("不是合法 JSON")
		}
	default:
		if strings.HasSuffix(name, ".json") && !json.Valid(b) {
			return errors.New("JSON 语法无效")
		}
	}
	return nil
}

func allowedListString(m map[string]bool) string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sortStrings(out)
	return strings.Join(out, ",")
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
