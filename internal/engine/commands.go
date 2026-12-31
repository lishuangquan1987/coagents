package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"coagents/internal/agent"
	"coagents/internal/store"
)

type commandFingerprint struct {
	SessionID       string
	RunID           string
	MemberID        agent.MemberID
	Kind            string
	ExpectedVersion uint64
	Payload         json.RawMessage
}

func handleCommandDigest(cmd Command) (string, error) {
	return store.CommandDigest(commandFingerprint{
		SessionID: cmd.SessionID, RunID: cmd.RunID, MemberID: cmd.MemberID,
		Kind: cmd.Kind, ExpectedVersion: cmd.ExpectedVersion, Payload: cmd.Payload,
	})
}

func (e *Engine) handleCommand(cmd Command) (CommandResult, error) {
	res := CommandResult{CommandID: cmd.ID}
	digest, err := handleCommandDigest(cmd)
	if err != nil {
		return res, fmt.Errorf("%w: %w", ErrBadCommand, err)
	}
	if prev, ok := e.ledger[cmd.ID]; ok {
		if prev.Digest != digest {
			return res, fmt.Errorf("%w: id=%s", ErrDuplicateID, cmd.ID)
		}
		r := prev.Result
		r.Duplicate = true
		return r, nil
	}
	if cmd.ExpectedVersion != 0 {
		// 运行/会话命令优先比对目标 run 版本；仅纯全局查询不带 RunID/SessionID 时比全局 e.vers
		curVer := e.vers
		if cmd.RunID != "" {
			if st, ok := e.runs[cmd.RunID]; ok {
				curVer = maxUint64(curVer, st.Version)
			}
		} else if cmd.SessionID != "" {
			if s, ok := e.sessions[cmd.SessionID]; ok && s.CurrentRunID != "" {
				if st, ok := e.runs[s.CurrentRunID]; ok {
					curVer = maxUint64(curVer, st.Version)
				}
			}
		}
		if cmd.ExpectedVersion != curVer {
			res.Version = curVer
			res.Reason = fmt.Sprintf("ExpectedVersion=%d 与当前版本 %d 不符", cmd.ExpectedVersion, curVer)
			return res, fmt.Errorf("%w: %s", ErrConflict, res.Reason)
		}
	}

	res, err = e.dispatchCommand(cmd)
	// Accepted 命令或已产生变更的命令推进版本号；ErrConflict/ErrBadCommand 不缓存、不递增版本。
	if res.Accepted {
		e.vers++
		if st := e.runs[firstNonEmpty(res.RunID, cmd.RunID)]; st != nil {
			if st.Version < e.vers {
				st.Version = e.vers
			}
		}
	}

	cacheLedger := err == nil || (!errors.Is(err, ErrConflict) && !errors.Is(err, ErrBadCommand) && !errors.Is(err, ErrFrozenLocked))
	if cacheLedger {
		res.CommandID = cmd.ID
		res.Version = e.vers
		e.ledger[cmd.ID] = ledgerEntry{Digest: digest, Result: res}
	}

	// 调度器尝试准入排队任务（runner 在独立 goroutine 启动，不阻塞 loop）。
	e.scheduleAfterChange()
	for _, st := range e.runs {
		if err := e.persistRun(st.ID); err != nil {
			return res, err
		}
	}
	if cacheLedger {
		if perr := e.persistGlobalLedger(); perr != nil {
			return res, fmt.Errorf("persist global command ledger: %w", perr)
		}
	}
	if err != nil {
		return res, err
	}
	return res, nil
}

func maxUint64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

func (e *Engine) persistGlobalLedger() error {
	type diskLedger struct {
		Sessions map[string]ledgerEntry `json:"sessions"`
	}
	m := make(map[string]ledgerEntry, len(e.ledger))
	for k, v := range e.ledger {
		m[k] = v
	}
	return writeJSONAtomic(filepath.Join(e.st.Root(), "engine-ledger.json"), m)
}

func (e *Engine) dispatchCommand(cmd Command) (CommandResult, error) {
	switch cmd.Kind {
	case CmdSessionStart:
		return e.cmdSessionStart(cmd)
	case CmdContinue:
		return e.cmdContinue(cmd)
	case CmdFinishRun:
		return e.cmdFinishRun(cmd)
	case CmdSubmitPackages:
		return e.cmdSubmitPackages(cmd)
	case CmdSubmitStep:
		return e.cmdSubmitStep(cmd)
	case CmdCancelStep:
		return e.cmdCancelStep(cmd)
	case CmdResumeStep:
		return e.cmdResumeStep(cmd)
	case CmdRetryRework:
		return e.cmdRetryRework(cmd)
	case CmdSubmitReview:
		return e.cmdSubmitReview(cmd)
	case CmdPublishPackage:
		return e.cmdPublishPackage(cmd)
	case CmdAbandonStop:
		return e.cmdAbandonStop(cmd)
	case CmdQuestionAnswer:
		return e.cmdQuestionAnswer(cmd)
	case CmdManualApprove:
		return e.cmdManualApprove(cmd)
	case CmdPackageMerge:
		return e.cmdPackageMerge(cmd)
	case CmdManualRework:
		return e.cmdManualRework(cmd)
	case CmdUpdateRules, CmdChangeModel, CmdChangeRole, CmdAddMember:
		return e.cmdRefuseFrozenMutation(cmd)
	}
	if fn := e.getHandler(cmd.Kind); fn != nil {
		res, err := fn(e, cmd)
		for _, st := range e.runs {
			_ = e.persistRun(st.ID)
		}
		return res, err
	}
	return CommandResult{Accepted: false, Status: "rejected", Reason: "未知命令类型 " + cmd.Kind}, fmt.Errorf("%w: unknown kind %s", ErrBadCommand, cmd.Kind)
}

func decodePayload(cmd Command, v any) error {
	if len(cmd.Payload) == 0 {
		return nil
	}
	if err := json.Unmarshal(cmd.Payload, v); err != nil {
		return fmt.Errorf("%w: 解析 payload: %w", ErrBadCommand, err)
	}
	return nil
}

func frozenRulesBytes(fr agent.FrozenRules) []byte {
	// 统一规范编码，RulesDigest 恒等于 sha256(FrozenRulesJSON)，与 store meta.RulesDigest 一致。
	b, _ := json.Marshal(fr)
	return b
}

func (e *Engine) cmdSessionStart(cmd Command) (res CommandResult, err error) {
	var p StartSessionPayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false}, err
	}
	sid := cmd.SessionID
	if sid == "" {
		sid = p.GroupName
	}
	if sid == "" {
		sid = fmt.Sprintf("sess-%d", nowUTC().UnixNano())
	}
	// 已冻结会话绝不因外部模板或重复 start 改变规则或自动重建；按最终解析出的 sid 判断，
	// 也避免 cmd.SessionID 为空时 GroupName 撞上已有会话而覆盖内存状态。
	if existing, ok := e.sessions[sid]; ok {
		return CommandResult{
			Accepted: false, Duplicate: true, Status: "already-frozen",
			SessionID: existing.ID, RunID: existing.CurrentRunID,
			RulesDigest: existing.RulesDigest, FrozenRules: existing.FrozenRules,
			Reason: "会话已冻结，沿用原 FrozenRules，不重建会话",
		}, nil
	}
	if p.FrozenRules.ID == "" {
		p.FrozenRules.ID = sid
	}
	rawRules := frozenRulesBytes(p.FrozenRules)
	storeDigest := store.DigestBytes(rawRules)
	if p.FrozenRules.Digest != "" && p.FrozenRules.Digest != storeDigest {
		return CommandResult{Accepted: false, Reason: "FrozenRules.Digest 与 FrozenRulesJSON 计算 sha256 不符"},
			fmt.Errorf("%w: FrozenRules.Digest=%s 与 sha256(FrozenRulesJSON)=%s 不一致", ErrBadCommand, p.FrozenRules.Digest, storeDigest)
	}
	// 编码 Digest 字段本身会影响 JSON 字节：把内部 FrozenRules.Digest 统一留空（存储层以 meta.RulesDigest 为准），
	// 再计算 sha256(FrozenRulesJSON)，保证 digest 与字节无循环自引用。
	p.FrozenRules.Digest = ""
	rawRules = frozenRulesBytes(p.FrozenRules)
	storeDigest = store.DigestBytes(rawRules)
	maxRounds := p.MaxRounds
	if maxRounds <= 0 {
		maxRounds = e.maxRounds
	}
	workMerge := p.WorkMerge
	if workMerge == "" {
		workMerge = p.MergeConfig
	}
	if workMerge == "" {
		workMerge = "auto"
	}
	cwd := firstNonEmpty(p.Cwd, p.Dir)
	sess := &SessionState{
		ID: sid, Dir: p.Dir, Repo: firstNonEmpty(p.Repo, e.repo), DefaultRole: p.DefaultRole,
		GroupName: firstNonEmpty(p.GroupName, "group"), Frozen: true, Closed: false,
		RulesDigest: storeDigest, FrozenRules: p.FrozenRules, FrozenRulesJSON: rawRules,
		Merge: workMerge, MaxRounds: maxRounds,
		Bindings: make(map[string]MemberBinding), Roles: make(map[string]agent.FrozenRole),
	}
	for _, r := range p.FrozenRules.Roles {
		sess.Roles[string(r.Member)] = r
		mb := sess.Bindings[string(r.Member)]
		mb.MemberID = r.Member
		mb.AgentID = firstNonEmpty(r.AgentID, mb.AgentID)
		mb.Model = r.Model
		sess.Bindings[string(r.Member)] = mb
	}
	for _, b := range append(append([]agent.SessionBinding(nil), p.FrozenRules.Binding...), p.Bindings...) {
		mb := sess.Bindings[string(b.Member)]
		mb.MemberID = b.Member
		mb.AgentID = firstNonEmpty(b.AgentID, mb.AgentID)
		mb.Driver = firstNonEmpty(b.Driver, mb.Driver)
		mb.Entry = firstNonEmpty(mb.Entry, b.Driver)
		mb.EntryVersion = firstNonEmpty(mb.EntryVersion, b.ModelObserved.EntryVersion)
		mb.Model = b.ModelChoice
		mb.BackendSessionID = string(b.SessionID)
		if b.Cwd != "" {
			mb.Cwd = b.Cwd
			mb.Worktree = b.Cwd
		}
		sess.Bindings[string(b.Member)] = mb
	}
	for id, mb := range sess.Bindings {
		if mb.Cwd == "" {
			mb.Cwd = cwd
		}
		if mb.Worktree == "" {
			mb.Worktree = mb.Cwd
		}
		sess.Bindings[id] = mb
	}

	// 首条输入非空时先只在本地下构造并校验成员/受信 ActionPlan：校验通过前不入 e.sessions、
	// 不创建 run 或写入任何磁盘状态；校验失败只返回 ErrBadCommand，不留下会话/run/快照。
	firstPrompt := firstNonEmpty(p.Prompt, p.UserInput)
	var input resolvedFirstInput
	if firstPrompt != "" {
		input, err = resolveFirstInput(sess, p)
		if err != nil {
			return CommandResult{Accepted: false}, err
		}
	}
	runID := p.RunID
	if runID == "" {
		runID = sid + "-run-1"
	}
	// 命令前已存在的 run/会话文件一律拒绝：既不覆盖既有数据，也保证失败回滚只删本次新建的路径。
	if existing, ok := e.runs[runID]; ok {
		reason := fmt.Sprintf("runID %s 已存在（会话 %s），session.start 拒绝复用既有 run", runID, existing.SessionID)
		return CommandResult{Accepted: false, Reason: reason}, fmt.Errorf("%w: %s", ErrBadCommand, reason)
	}
	if _, serr := os.Stat(e.st.RunDir(runID)); serr == nil {
		reason := fmt.Sprintf("run 目录 runs/%s 已存在，session.start 拒绝覆盖既有数据", runID)
		return CommandResult{Accepted: false, Reason: reason}, fmt.Errorf("%w: %s", ErrBadCommand, reason)
	}
	if _, serr := os.Stat(filepath.Join(e.st.Root(), "sessions", sid+".json")); serr == nil {
		reason := fmt.Sprintf("会话文件 sessions/%s.json 已存在，session.start 拒绝覆盖既有数据", sid)
		return CommandResult{Accepted: false, Reason: reason}, fmt.Errorf("%w: %s", ErrBadCommand, reason)
	}
	// 从这里起本次新建的会话/run/step/队列/磁盘状态在命令未成功完成时全部由 defer 回滚，
	// 避免留下遮蔽工作台草稿的同 ID“僵尸冻结会话”；feed 写失败按约定保留 needs-human 状态（见下）。
	rb := e.beginStartRollback(sess, runID, firstNonEmpty(p.Repo, e.repo), firstNonEmpty(p.MissionRef, e.missionRef))
	defer func() {
		if rb.committed {
			return
		}
		if rerr := rb.rollback(); rerr != nil {
			err = errors.Join(err, fmt.Errorf("回滚未完成的 session.start: %w", rerr))
		}
	}()
	e.sessions[sid] = sess

	// 先写正式 store 冻结快照（run 创建时 Frozen=false，由 Freeze 原子提交 meta 作为唯一提交点），
	// 避免 createRun 提前写 meta.json 后再 Freeze 的并发窗口导致 ErrSnapshotImmutable。
	st, err := e.prepareRun(sess, runID, firstNonEmpty(p.Repo, e.repo), p.MissionRef, workMerge, maxRounds)
	if err != nil {
		return CommandResult{Accepted: false}, err
	}
	// 写正式 store 冻结快照（原子提交点 meta.json）
	members := make([]store.MemberSpec, 0, len(p.FrozenRules.Roles))
	for _, r := range p.FrozenRules.Roles {
		members = append(members, store.MemberSpec{
			ID: string(r.Member), RoleID: r.RoleID, AgentID: r.AgentID,
			Model: r.Model, PromptDigest: r.PromptDigest,
		})
	}
	if p.GroupName == "" {
		p.GroupName = sess.GroupName
	}
	snap := store.SessionSnapshot{
		ID: "snap-" + sid, Dir: cwd, DefaultRole: p.DefaultRole,
		Group: store.GroupSpec{
			Name: sess.GroupName, DefaultRole: p.DefaultRole, Merge: workMerge, Members: members,
		},
		FrozenRulesJSON: rawRules, RulesDigest: storeDigest,
		CompiledRulesJSON: rawRules, MergeConfig: workMerge,
	}
	snap.ID = snap.ID + "-" + runID
	snap.Bindings = make([]agent.SessionBinding, 0, len(sess.Bindings))
	for _, mb := range sess.Bindings {
		snap.Bindings = append(snap.Bindings, agent.SessionBinding{
			Member: mb.MemberID, AgentID: mb.AgentID, Driver: mb.Driver,
			ModelChoice: mb.Model, ModelObserved: agent.ModelObserved{EntryVersion: mb.EntryVersion},
			SessionID: agent.SessionID(mb.BackendSessionID), Cwd: mb.Cwd,
		})
	}
	if err := e.st.Freeze(runID, snap); err != nil {
		return CommandResult{Accepted: false}, fmt.Errorf("freeze session in store: %w", err)
	}
	if len(p.Handoff) > 0 {
		if err := writeAuthorityHandoff(e.st.RunDir(runID), p.Handoff); err != nil {
			return CommandResult{Accepted: false}, err
		}
	}

	st.HandoffDir = filepath.Join(e.st.RunDir(runID), "handoff")
	if len(p.Packages) > 0 {
		// 包默认 worktree 使用该成员绑定 worktree（如测试传入）或 cwd
		if err := e.registerPackages(st, p.Packages, p.ReviewShards, nil, nil, nil, false); err != nil {
			return CommandResult{Accepted: false}, err
		}
	}
	if err := e.persistSession(sess); err != nil {
		return CommandResult{Accepted: false}, err
	}
	if err := e.persistRun(st.ID); err != nil {
		return CommandResult{Accepted: false}, err
	}
	if firstPrompt != "" {
		// 首条输入在同一个 session.start 命令内建立首个 step：raw prompt 原样交给 launchStep 封存与 Runner。
		e.seq++
		if input.plan.ID == "" {
			input.plan.ID = fmt.Sprintf("ap-start-%d", e.seq)
		}
		spec := StepSpec{
			ID: fmt.Sprintf("step-%s-%d", runID, e.seq), RunID: runID, SessionID: sess.ID,
			MemberID: input.member, RoleID: input.role.RoleID,
			Cwd:      firstNonEmpty(input.binding.Cwd, sess.Dir),
			Worktree: firstNonEmpty(input.binding.Worktree, input.binding.Cwd, sess.Dir),
			AgentID:  input.binding.AgentID, Driver: input.binding.Driver,
			Entry: input.binding.Entry, EntryVersion: input.binding.EntryVersion,
			BackendSessionID: input.binding.BackendSessionID, Prompt: firstPrompt,
			Kind: StepKindInitial, Origin: originForSession(input.binding.BackendSessionID),
			ReadOnly:   isReadOnlyMember(sess, input.member),
			RolePrompt: input.role.Prompt, Approval: string(input.role.Approval), RoleOwns: append([]string(nil), input.role.Owns...),
			ActionPlan:        input.plan,
			FrozenRulesDigest: sess.RulesDigest,
			HandoffInput:      p.Handoff,
		}
		fillRoleStepSpec(&spec, sess, input.member)
		step := &Step{StepSpec: spec, Status: StepQueued, WriteState: WriteUnknown, CreatedAt: nowUTC()}
		st.Steps[step.ID] = step
		st.StepOrder = append(st.StepOrder, step.ID)
		// 用户原话先落 feed：写失败则命令明确失败、步骤归约为 needs-human 且绝不启动 Runner。
		if p.UserInput != "" {
			if feedErr := e.feedUserInput(st, step, p.UserInput); feedErr != nil {
				step.Status = StepNeedsHuman
				step.Err = feedErr.Error()
				step.WriteState = WriteNone
				step.FinishedAt = nowUTC()
				st.NeedsHuman = true
				st.Reason = feedErr.Error()
				_ = e.persistSession(sess)
				// 与 session.continue 对等：feed 写失败保留已冻结的 needs-human 会话/run/step，
				// 属于约定的降级提交结果，不触发回滚（Runner 因 step 未入队而不会启动）。
				rb.commit()
				if perr := e.persistRun(st.ID); perr != nil {
					return CommandResult{Accepted: false, Status: "feed-write-failed", RunID: runID, StepID: step.ID, Reason: feedErr.Error()}, errors.Join(feedErr, perr)
				}
				return CommandResult{Accepted: false, Status: "feed-write-failed", RunID: runID, StepID: step.ID, Reason: feedErr.Error()}, feedErr
			}
		}
		e.enqueueStep(st, step)
		_ = e.persistSession(sess)
		if err := e.persistRun(st.ID); err != nil {
			return CommandResult{Accepted: false}, err
		}
		rb.commit()
		return CommandResult{
			Accepted: true, SessionID: sid, RunID: runID, StepID: step.ID,
			RulesDigest: sess.RulesDigest, FrozenRules: sess.FrozenRules, Status: "running",
		}, nil
	}
	rb.commit()
	return CommandResult{
		Accepted: true, SessionID: sid, RunID: runID, RulesDigest: sess.RulesDigest,
		FrozenRules: sess.FrozenRules, Status: "started",
	}, nil
}

// resolvedFirstInput 是首条输入校验后固定的首步成员绑定、角色与受信 ActionPlan。
type resolvedFirstInput struct {
	member  agent.MemberID
	binding MemberBinding
	role    agent.FrozenRole
	plan    agent.ActionPlan
}

// resolveFirstInput 解析并校验首条输入对应的成员与受信 ActionPlan。
// 必须在 session/run 进入 e.sessions/e.runs 或落盘之前调用：任何失败都不得留下会话、run、快照或墓碑。
func resolveFirstInput(sess *SessionState, p StartSessionPayload) (resolvedFirstInput, error) {
	member := p.MemberID
	if member == "" {
		member = defaultMainMember(sess)
	}
	mb, fr, err := frozenMember(sess, member)
	if err != nil {
		return resolvedFirstInput{}, err
	}
	plan := p.ActionPlan
	if actionPlanSpecified(plan) {
		if plan.MemberID != "" && agent.MemberID(plan.MemberID) != member {
			return resolvedFirstInput{}, fmt.Errorf("%w: session.start.ActionPlan.MemberID=%s 与成员 %s 不一致", ErrBadCommand, plan.MemberID, member)
		}
		if !plan.WriteKeys.Complete || len(plan.WriteKeys.Keys) > 0 {
			return resolvedFirstInput{}, fmt.Errorf("%w: 首条输入仅接受无写键且 Complete=true 的受信 ActionPlan；写任务请走工作包", ErrBadCommand)
		}
	} else if isReadOnlyMember(sess, member) {
		// 只读角色的沙箱禁止写入，因此空写集是其真实能力；读域仍未知。
		plan = agent.ActionPlan{WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"}}
	} else {
		return resolvedFirstInput{}, fmt.Errorf("%w: 非只读成员的首条输入缺少受信 ActionPlan，拒绝以 Unknown 写域启动", ErrBadCommand)
	}
	plan.MemberID = string(member)
	return resolvedFirstInput{member: member, binding: mb, role: fr, plan: plan}, nil
}

// prepareRun 先创建未冻结的 store run（meta.Frozen=false），由随后的 Freeze 原子提交冻结 meta。
func (e *Engine) prepareRun(sess *SessionState, runID, repo, missionRef, merge string, maxRounds int) (*RunState, error) {
	if _, exists := e.runs[runID]; exists {
		return e.runs[runID], nil
	}
	if missionRef == "" {
		missionRef = e.missionRef
	}
	st := &RunState{
		ID: runID, SessionID: sess.ID, State: "idle", Cwd: firstNonEmpty(repo, sess.Dir, sess.Repo),
		Repo: firstNonEmpty(repo, sess.Repo, e.repo), MissionRef: missionRef,
		Merge: merge, MaxRounds: maxRounds,
		Packages: make(map[string]*PackageState), Steps: make(map[string]*Step),
		CreatedAt: nowUTC(),
	}
	meta := store.Meta{
		RunID: runID, State: "created", Frozen: false, Dir: sess.Dir, Cwd: sess.Dir,
		MergeConfig: merge, RulesDigest: "",
	}
	if err := e.st.CreateRun(runID, meta); err != nil {
		return nil, fmt.Errorf("create run in store: %w", err)
	}
	st.HandoffDir = filepath.Join(e.st.RunDir(runID), "handoff")
	sess.RunIDs = append(sess.RunIDs, runID)
	sess.CurrentRunID = runID
	e.runs[runID] = st
	// run 初始化时实际创建/核验本 run 的规范 mission 分支与工作树，并记录创建时基点；非 Git 会话保持缺失上下文。
	e.initRunMission(st)
	return st, nil
}

func (e *Engine) createRun(sess *SessionState, runID, repo, missionRef, merge string, maxRounds int) (*RunState, error) {
	return e.prepareRun(sess, runID, repo, missionRef, merge, maxRounds)
}

func (e *Engine) cmdContinue(cmd Command) (CommandResult, error) {
	var p ContinuePayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false}, err
	}
	sid := cmd.SessionID
	sess := e.sessions[sid]
	if sess == nil && p.RunID != "" {
		if st := e.runs[p.RunID]; st != nil {
			sess = e.sessions[st.SessionID]
		}
	}
	if sess == nil {
		return CommandResult{Accepted: false}, fmt.Errorf("%w: session %s", ErrNotFound, sid)
	}
	if !sess.Frozen {
		return CommandResult{Accepted: false}, errors.New("会话尚未冻结")
	}
	// §7.2 产品决定：同会话仍有未回答的 blocking 问题时，普通 session.continue 拒绝开新 run，
	// 防止新 run 绕过待答问题；questions.answer 的同 run 续步与 stop.abandon 不受此检查影响。
	if reason := e.blockingPendingQuestionReason(sess); reason != "" {
		return CommandResult{Accepted: false, Status: "blocked-by-question", Reason: reason},
			fmt.Errorf("%w: %s", ErrBadCommand, reason)
	}
	member := p.MemberID
	if member == "" && p.ActionPlan.MemberID != "" {
		member = agent.MemberID(p.ActionPlan.MemberID)
	}
	if member == "" {
		member = defaultMainMember(sess)
	}
	mb, fr, err := frozenMember(sess, member)
	if err != nil {
		return CommandResult{Accepted: false}, err
	}
	actionPlan := p.ActionPlan
	if actionPlanSpecified(actionPlan) {
		if actionPlan.MemberID != "" && agent.MemberID(actionPlan.MemberID) != member {
			return CommandResult{Accepted: false}, fmt.Errorf("%w: Continue.ActionPlan.MemberID=%s 与成员 %s 不一致", ErrBadCommand, actionPlan.MemberID, member)
		}
		if !actionPlan.WriteKeys.Complete || len(actionPlan.WriteKeys.Keys) > 0 {
			return CommandResult{Accepted: false}, fmt.Errorf("%w: session.continue 仅接受无写键且 Complete=true 的受信 ActionPlan；写任务请走工作包", ErrBadCommand)
		}
	} else if isReadOnlyMember(sess, member) {
		// 只读角色的沙箱禁止写入，因此空写集是其真实能力；读域仍未知。
		actionPlan = agent.ActionPlan{WriteKeys: agent.DomainSet{Complete: true, EvidenceRef: "read-only-role"}}
	} else {
		return CommandResult{Accepted: false}, fmt.Errorf("%w: 非只读成员的 session.continue 缺少受信 ActionPlan，拒绝以 Unknown 写域启动", ErrBadCommand)
	}
	if actionPlan.ID == "" {
		actionPlan.ID = fmt.Sprintf("ap-continue-%d", e.seq+1)
	}
	actionPlan.MemberID = string(member)
	runID := fmt.Sprintf("%s-run-%d", sess.ID, len(sess.RunIDs)+1)
	st, err := e.createRun(sess, runID, sess.Repo, e.missionRef, sess.Merge, sess.MaxRounds)
	if err != nil {
		return CommandResult{Accepted: false}, err
	}
	if len(p.Handoff) > 0 {
		if err := writeAuthorityHandoff(e.st.RunDir(runID), p.Handoff); err != nil {
			return CommandResult{Accepted: false}, err
		}
	}
	e.seq++
	prompt := firstNonEmpty(p.Prompt, p.UserInput)
	spec := StepSpec{
		ID: fmt.Sprintf("step-%s-%d", runID, e.seq), RunID: runID, SessionID: sess.ID,
		MemberID: member, RoleID: fr.RoleID,
		Cwd: firstNonEmpty(mb.Cwd, sess.Dir), Worktree: firstNonEmpty(mb.Worktree, mb.Cwd, sess.Dir),
		AgentID: mb.AgentID, Driver: mb.Driver, Entry: mb.Entry, EntryVersion: mb.EntryVersion,
		BackendSessionID: mb.BackendSessionID, Prompt: prompt,
		Kind: StepKindContinue, Origin: originForSession(mb.BackendSessionID),
		ReadOnly:   isReadOnlyMember(sess, member),
		RolePrompt: fr.Prompt, Approval: string(fr.Approval), RoleOwns: append([]string(nil), fr.Owns...),
		ActionPlan:        actionPlan,
		FrozenRulesDigest: sess.RulesDigest,
		HandoffInput:      p.Handoff,
	}
	fillRoleStepSpec(&spec, sess, member)
	step := &Step{StepSpec: spec, Status: StepQueued, WriteState: WriteUnknown, CreatedAt: nowUTC()}
	st.Steps[step.ID] = step
	st.StepOrder = append(st.StepOrder, step.ID)
	// 用户原话先落 feed：写失败则命令明确失败、步骤归约为 needs-human 且绝不启动 Runner。
	if p.UserInput != "" {
		if feedErr := e.feedUserInput(st, step, p.UserInput); feedErr != nil {
			step.Status = StepNeedsHuman
			step.Err = feedErr.Error()
			step.WriteState = WriteNone
			step.FinishedAt = nowUTC()
			st.NeedsHuman = true
			st.Reason = feedErr.Error()
			_ = e.persistSession(sess)
			if perr := e.persistRun(st.ID); perr != nil {
				return CommandResult{Accepted: false, Status: "feed-write-failed", RunID: runID, StepID: step.ID, Reason: feedErr.Error()}, errors.Join(feedErr, perr)
			}
			return CommandResult{Accepted: false, Status: "feed-write-failed", RunID: runID, StepID: step.ID, Reason: feedErr.Error()}, feedErr
		}
	}
	e.enqueueStep(st, step)
	_ = e.persistSession(sess)
	if err := e.persistRun(st.ID); err != nil {
		return CommandResult{Accepted: false}, err
	}
	return CommandResult{
		Accepted: true, SessionID: sess.ID, RunID: runID, StepID: step.ID,
		RulesDigest: sess.RulesDigest, FrozenRules: sess.FrozenRules, Status: "running",
	}, nil
}

func defaultMainMember(sess *SessionState) agent.MemberID {
	if m := sess.DefaultRole + "." + sess.DefaultRole; sess.Bindings[m].MemberID != "" {
		return agent.MemberID(m)
	}
	ids := make([]string, 0, len(sess.Bindings))
	for id := range sess.Bindings {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if role, ok := sess.Roles[id]; ok && role.RoleID == sess.DefaultRole {
			return agent.MemberID(id)
		}
	}
	if len(ids) > 0 {
		return agent.MemberID(ids[0])
	}
	return ""
}

func (e *Engine) cmdFinishRun(cmd Command) (CommandResult, error) {
	var p FinishRunPayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false}, err
	}
	runID := firstNonEmpty(p.RunID, cmd.RunID)
	st := e.runs[runID]
	if st == nil {
		return CommandResult{Accepted: false}, fmt.Errorf("%w: run %s", ErrNotFound, runID)
	}
	// P7f opt-in 自动终验门禁：声明了 finalVerdict:true 的自动 plan run 必须等到终验 Overall=="pass"
	// 才允许显式结束；否则 Accepted=false + 明确原因 + ErrBadCommand（不缓存，终验 pass 后同 ID 可重试），
	// 零状态变更。未 opt-in（Requested=false）或已 pass 时本段不命中，旧 run.finish 语义完全不变。
	if st.FinalVerdictRequested && st.FinalVerdictOverall != "pass" {
		status := "尚未完成"
		switch st.FinalVerdictOverall {
		case "fail":
			status = "未通过（当前状态：fail）"
		case "":
			if st.NeedsHuman {
				status = "未通过或未产生有效结果（当前已交 needs-human）"
			} else {
				status = "尚未完成（尚未产生有效结果）"
			}
		default:
			status = fmt.Sprintf("状态异常（当前状态：%s）", st.FinalVerdictOverall)
		}
		reason := "本次运行要求自动终验（finalVerdict），自动终验" + status + "，不能结束 run"
		if fr := strings.TrimSpace(st.FinalVerdictReason); fr != "" && !strings.Contains(reason, fr) {
			reason += "：" + fr
		}
		return CommandResult{Accepted: false, RunID: runID, Status: "rejected", Reason: reason}, fmt.Errorf("%w: %s", ErrBadCommand, reason)
	}
	for _, s := range st.Steps {
		if s.Status == StepQueued || s.Status == StepRunning || s.Status == StepCancelling {
			return CommandResult{Accepted: false, Reason: "仍有排队或在飞步骤，不能结束 run"}, errors.New("cannot finish run with queued or in-flight steps")
		}
	}
	st.Finished = true
	st.State = "finished"
	st.Version++
	if err := e.persistRun(runID); err != nil {
		return CommandResult{Accepted: false}, err
	}
	sess := e.sessions[st.SessionID]
	return CommandResult{
		Accepted: true, SessionID: st.SessionID, RunID: runID, Status: "finished",
		RulesDigest: sess.RulesDigest, FrozenRules: sess.FrozenRules,
	}, nil
}

func (e *Engine) cmdSubmitPackages(cmd Command) (CommandResult, error) {
	var p SubmitPackagesPayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false}, err
	}
	st := e.findRun(cmd.RunID, firstNonEmpty(p.RunID))
	if st == nil {
		return CommandResult{Accepted: false}, fmt.Errorf("%w: run not found for packages.submit", ErrNotFound)
	}
	if len(p.Handoff) > 0 {
		if err := writeAuthorityHandoff(e.st.RunDir(st.ID), p.Handoff); err != nil {
			return CommandResult{Accepted: false}, err
		}
	}
	if err := e.registerPackages(st, p.Packages, p.ReviewShards, p.Plans, p.Worktrees, p.Prompts, p.QueueOnly); err != nil {
		return CommandResult{Accepted: false}, err
	}
	ids := make([]string, 0, len(p.Packages))
	for _, pkg := range p.Packages {
		ids = append(ids, pkg.ID)
		if ps := st.Packages[pkg.ID]; ps != nil && ps.ActiveStepID != "" {
			ids[len(ids)-1] = ps.ActiveStepID
		}
	}
	if err := e.persistRun(st.ID); err != nil {
		return CommandResult{Accepted: false}, err
	}
	return CommandResult{Accepted: true, RunID: st.ID, SessionID: st.SessionID, StepIDs: ids, Status: "queued"}, nil
}

func (e *Engine) registerPackages(
	st *RunState, pkgs []agent.WorkPackage, reviewShards map[string][]ReviewShardSpec, plans map[string]agent.ActionPlan,
	worktrees map[string]string, prompts map[string]string, queueOnly bool,
) error {
	sess := e.sessions[st.SessionID]
	for _, wp := range pkgs {
		if _, exists := st.Packages[wp.ID]; exists {
			continue
		}
		assignee := agent.MemberID(wp.Assignee)
		if assignee == "" {
			assignee = defaultCoderMember(sess)
		}
		if _, _, err := frozenMember(sess, assignee); err != nil {
			return fmt.Errorf("工作包 %s 的 assignee 无效: %w", wp.ID, err)
		}
		ps := &PackageState{
			ID: wp.ID, Goal: wp.Goal, Owns: append([]string(nil), wp.Owns...),
			Depends: append([]string(nil), wp.Depends...), ACs: append([]string(nil), wp.ACs...),
			Assignee: assignee, Status: PkgPending, QueueOnly: queueOnly,
			Worktree:     firstNonEmpty(worktrees[wp.ID], sess.Bindings[string(assignee)].Worktree, st.Cwd),
			ReviewShards: cloneReviewShardSpecs(reviewShards[wp.ID]),
		}
		st.Packages[wp.ID] = ps
		st.PackageOrder = append(st.PackageOrder, wp.ID)
		if queueOnly {
			continue
		}
		mb := sess.Bindings[string(assignee)]
		ap, hasPlan := plans[wp.ID]
		if !hasPlan || !actionPlanSpecified(ap) {
			ap = defaultActionPlan(st, assignee, wp.Owns, e.seq+1)
		}
		wt := firstNonEmpty(worktrees[wp.ID], mb.Worktree, st.Cwd, sess.Dir)
		prompt := firstNonEmpty(prompts[wp.ID], wp.Goal)
		e.seq++
		spec := StepSpec{
			ID: fmt.Sprintf("step-pkg-%s-%d", wp.ID, e.seq), RunID: st.ID, SessionID: st.SessionID,
			MemberID: assignee, RoleID: roleIDForMember(sess, assignee), Cwd: firstNonEmpty(wt, mb.Cwd, st.Cwd),
			Worktree: wt, WorkPackageID: wp.ID, Round: 0, AgentID: mb.AgentID, Driver: mb.Driver,
			Entry: mb.Entry, EntryVersion: mb.EntryVersion, BackendSessionID: mb.BackendSessionID,
			Prompt: prompt, Kind: StepKindInitial, Origin: originForSession(mb.BackendSessionID),
			ActionPlan: ap, Owns: append([]string(nil), wp.Owns...), Depends: append([]string(nil), wp.Depends...),
			FrozenRulesDigest: sess.RulesDigest, ReadOnly: isReadOnlyMember(sess, assignee),
		}
		fillRoleStepSpec(&spec, sess, assignee)
		step := &Step{StepSpec: spec, Status: StepQueued, WriteState: WriteUnknown, CreatedAt: nowUTC()}
		st.Steps[step.ID] = step
		st.StepOrder = append(st.StepOrder, step.ID)
		ps.ActiveStepID = step.ID
		ps.Status = PkgRunning
		e.enqueueStep(st, step)
	}
	return nil
}

func actionPlanSpecified(ap agent.ActionPlan) bool {
	return ap.ID != "" || ap.Tool != "" || ap.EntryProfile != "" || ap.Operation != "" ||
		ap.MemberID != "" || ap.WriteKeys.Keys != nil || ap.WriteKeys.UnknownCause != "" ||
		ap.WriteKeys.Complete || ap.WriteKeys.EvidenceRef != "" || ap.WriteKeys.DeclarationRef != ""
}

func defaultActionPlan(st *RunState, member agent.MemberID, owns []string, seq int) agent.ActionPlan {
	identity := canonicalRepoIdentity(st)
	keys := make([]agent.DomainKey, 0, len(owns))
	for _, o := range owns {
		keys = append(keys, agent.DomainKey{Kind: "path", Identity: identity, Resource: NormalizeScopePath(o)})
	}
	return agent.ActionPlan{
		ID: fmt.Sprintf("ap-default-%d", seq), MemberID: string(member),
		EntryProfile: "package-owns", Operation: "write",
		WriteKeys: agent.DomainSet{Complete: true, Keys: keys, EvidenceRef: "declared-package-owns"},
	}
}

func roleIDForMember(sess *SessionState, m agent.MemberID) string {
	return roleFrozenFor(sess, m).RoleID
}

func roleFrozenFor(sess *SessionState, m agent.MemberID) agent.FrozenRole {
	if sess != nil {
		if r, ok := sess.Roles[string(m)]; ok {
			return r
		}
	}
	return agent.FrozenRole{}
}

func frozenMember(sess *SessionState, m agent.MemberID) (MemberBinding, agent.FrozenRole, error) {
	if sess == nil || m == "" {
		return MemberBinding{}, agent.FrozenRole{}, fmt.Errorf("%w: 冻结会话缺少有效成员 %q", ErrBadCommand, m)
	}
	mb, hasBinding := sess.Bindings[string(m)]
	role, hasRole := sess.Roles[string(m)]
	if !hasBinding || mb.MemberID == "" || !hasRole || role.Member == "" {
		return MemberBinding{}, agent.FrozenRole{}, fmt.Errorf("%w: 成员 %s 不在冻结会话的组绑定与角色规则中", ErrBadCommand, m)
	}
	return mb, role, nil
}

func isWorkManual(mergeStr string) bool {
	fm, err := ParseFrozenMerge(mergeStr)
	if err != nil {
		// 解析失败保守按 manual 处理，绝不把歧义配置当 auto 自动放行。
		return true
	}
	return fm.Work == MergeModeManual
}

func fillRoleStepSpec(spec *StepSpec, sess *SessionState, m agent.MemberID) {
	fr := roleFrozenFor(sess, m)
	spec.RolePrompt = fr.Prompt
	spec.Approval = string(fr.Approval)
	spec.RoleOwns = append([]string(nil), fr.Owns...)
	spec.Sandbox = string(fr.Sandbox)
	if len(fr.Schema) > 0 {
		spec.Schema = append(json.RawMessage(nil), fr.Schema...)
	}
	if fr.Model.Mode == "pick" && fr.Model.Selected != "" {
		spec.Model = fr.Model.Selected
	}
	spec.OutboxOwns = outboxOwnsFor(sess, m)
}

func canonicalRepoIdentity(st *RunState) string {
	if st.Repo != "" {
		if abs, err := filepath.Abs(st.Repo); err == nil {
			return filepath.Clean(abs)
		}
		return filepath.Clean(st.Repo)
	}
	if st.Cwd != "" {
		if abs, err := filepath.Abs(st.Cwd); err == nil {
			return filepath.Clean(abs)
		}
		return filepath.Clean(st.Cwd)
	}
	return "default-repo"
}

func outboxOwnsFor(sess *SessionState, m agent.MemberID) []string {
	if sess != nil {
		if r, ok := sess.Roles[string(m)]; ok && len(r.Owns) > 0 {
			return append([]string(nil), r.Owns...)
		}
		if r, ok := sess.Roles[string(m)]; ok && r.RoleID == "reviewer" {
			return []string{"outbox/review.json"}
		}
	}
	if strings.HasPrefix(string(m), "reviewer") {
		return []string{"outbox/review.json"}
	}
	return []string{"outbox/report.md"}
}

func isReadOnlyMember(sess *SessionState, m agent.MemberID) bool {
	if sess != nil {
		if r, ok := sess.Roles[string(m)]; ok {
			return r.Sandbox == "read-only"
		}
	}
	return false
}

func defaultCoderMember(sess *SessionState) agent.MemberID {
	if sess == nil {
		return ""
	}
	for id, r := range sess.Roles {
		if r.RoleID == "coder" {
			return agent.MemberID(id)
		}
	}
	for id := range sess.Bindings {
		return agent.MemberID(id)
	}
	return ""
}

func (e *Engine) findRun(ids ...string) *RunState {
	for _, id := range ids {
		if id != "" {
			if st, ok := e.runs[id]; ok {
				return st
			}
		}
	}
	return e.activeRunLocked()
}

func (e *Engine) cmdSubmitStep(cmd Command) (CommandResult, error) {
	var p SubmitStepPayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false}, err
	}
	st := e.findRun(cmd.RunID, p.RunID)
	if st == nil {
		return CommandResult{Accepted: false}, fmt.Errorf("%w: run not found for step.submit", ErrNotFound)
	}
	// P4d-2：该包处于 PendingManualRework 时不接受新的手工步骤（避免并行写者/覆盖人工打回状态）；同 run 其它包不受影响。
	if st.PendingManualRework != nil && p.WorkPackageID != "" && st.PendingManualRework.PackageID == p.WorkPackageID {
		why := manualReworkBlocksPackageAction(st, st.Packages[p.WorkPackageID], "提交该包步骤")
		if why == "" {
			why = fmt.Sprintf("工作包 %s 存在 PendingManualRework（action %s），暂不受理新步骤", p.WorkPackageID, st.PendingManualRework.ActionID)
		}
		return CommandResult{Accepted: false, RunID: st.ID, SessionID: st.SessionID, Status: "rejected", Reason: why},
			fmt.Errorf("%w: %s", ErrBadCommand, why)
	}
	member := cmd.MemberID
	if member == "" {
		member = p.MemberID
	}
	if member == "" && p.WorkPackageID != "" && st.Packages[p.WorkPackageID] != nil {
		member = st.Packages[p.WorkPackageID].Assignee
	}
	sess := e.sessions[st.SessionID]
	mb, _, err := frozenMember(sess, member)
	if err != nil {
		return CommandResult{Accepted: false}, err
	}
	wt := firstNonEmpty(p.Worktree, mb.Worktree, p.Cwd, st.Cwd)
	cwd := firstNonEmpty(p.Cwd, wt, mb.Cwd, st.Cwd)
	ap := p.ActionPlan
	if ap.MemberID != "" && agent.MemberID(ap.MemberID) != member {
		return CommandResult{Accepted: false}, fmt.Errorf("%w: ActionPlan.MemberID=%s 与步骤成员 %s 不一致", ErrBadCommand, ap.MemberID, member)
	}
	kind := firstNonEmpty(p.Kind, StepKindInitial)
	// 同一冻结会话的步骤默认接着成员已经取得的会话；只有冷启动才显式清空后端会话。
	backend := firstNonEmpty(p.BackendSessionID, mb.BackendSessionID)
	e.seq++
	if !actionPlanSpecified(ap) {
		if len(p.Owns) > 0 {
			ap = defaultActionPlan(&RunState{Repo: canonicalRepoIdentity(st), Cwd: wt}, member, p.Owns, e.seq+1)
		} else {
			ap = agent.ActionPlan{
				ID: fmt.Sprintf("ap-unknown-%d", e.seq), MemberID: string(member),
				WriteKeys: agent.DomainSet{Complete: false, UnknownCause: "no action plan or manifest declared"},
			}
		}
	}
	// EntryVersion 记录执行时的实际请求版本，同时与冻结绑定比较用于限定冷启动
	entryVer := firstNonEmpty(p.EntryVersion, mb.EntryVersion)
	origin := originForSession(backend)
	priorSession := ""
	coldStarted := kind == StepKindColdStart
	if coldStarted {
		priorSession = mb.BackendSessionID
		backend = ""
		origin = "cold-start"
	}
	spec := StepSpec{
		ID: firstNonEmpty(p.StepID, fmt.Sprintf("step-%d", e.seq)), RunID: st.ID, SessionID: st.SessionID,
		MemberID: member, RoleID: roleIDForMember(sess, member), Cwd: cwd, Worktree: wt,
		WorkPackageID: p.WorkPackageID, AgentID: mb.AgentID, Driver: mb.Driver,
		Entry: firstNonEmpty(p.Entry, mb.Entry), EntryVersion: entryVer, BackendSessionID: backend,
		Prompt: p.Prompt, Kind: kind, Origin: origin, ColdStarted: coldStarted, PriorSessionID: priorSession,
		RequestedCwdCheck: cwd, RequestedEntryCheck: firstNonEmpty(p.Entry, mb.Entry), RequestedEntryVersionCheck: entryVer,
		ActionPlan: ap, Owns: p.Owns, Depends: p.Depends,
		FrozenRulesDigest: sess.RulesDigest, ReadOnly: p.ReadOnly || isReadOnlyMember(sess, member),
	}
	fillRoleStepSpec(&spec, sess, member)
	if _, dup := st.Steps[spec.ID]; dup {
		return CommandResult{Accepted: false, StepID: spec.ID}, errors.New("step ID already exists: " + spec.ID)
	}
	step := &Step{StepSpec: spec, Status: StepQueued, WriteState: WriteUnknown, CreatedAt: nowUTC()}
	st.Steps[step.ID] = step
	st.StepOrder = append(st.StepOrder, step.ID)
	if p.WorkPackageID != "" {
		if ps := st.Packages[p.WorkPackageID]; ps != nil {
			ps.ActiveStepID = step.ID
			ps.Status = PkgRunning
		}
	}
	e.enqueueStep(st, step)
	if err := e.persistRun(st.ID); err != nil {
		return CommandResult{Accepted: false}, err
	}
	// P4d-2：该包处于 PendingManualRework 时不接受新的手工步骤/重审阅提交（避免旧候选审阅结果/新步骤覆盖人工打回状态）。
	// 这些路径不影响 P4d-1 review retry 判定。
	return CommandResult{Accepted: true, RunID: st.ID, SessionID: st.SessionID, StepID: step.ID, Status: step.Status}, nil
}

// applyCancelStep 是 Engine 级取消的共享 helper（cmdCancelStep 与 manual.rework 共用）：语义与既有 step.cancel 完全相同，
// 只修改内存/墓碑/取消请求，不持久化 run、不写 feed（由调用方在完成后 persistRun，再按需写 feed）。
// queued 步骤从未启动：直接 Cancelled/WriteNone、无墓碑与 ScopeManager 请求（同 cmdCancelStep）；
// running/cancelling：读/预留 tombstone、ScopeManager.RequestCancel、store run tombstone、attempts[step].cancel()。
// 返回 changed=false 表示步骤已不在 queued/running/cancelling（终态不重复取消）。
func (e *Engine) applyCancelStep(st *RunState, step *Step) (changed bool, reason string, err error) {
	if step == nil {
		return false, "", fmt.Errorf("%w: step not found", ErrNotFound)
	}
	if step.Status != StepRunning && step.Status != StepQueued && step.Status != StepCancelling {
		return false, "", nil
	}
	intentID := scopeIntentID(step)
	if step.Status == StepQueued {
		// 排队步骤从未启动，不持有任何副作用或预留；取消它不应生成无法解除的墓碑。
		step.CancelRequested = true
		step.Status = StepCancelled
		step.WriteState = WriteNone
		return true, "", nil
	}
	// 先持久化 tombstone（store 正式 meta + BarrierStore），再请求取消；全部成功后才改内存状态。
	// 若同一 IntentID 的 scope 墓碑已是 Cancelling，说明上次取消已越过 RequestCancel 但随后失败；
	// 此时允许继续完成这次取消：重发 RequestCancel、重写 run 墓碑与持久化都是幂等的，且不会授予任何写入。
	// 其它阶段仍由 reserveScopeTombstone 按原规则严格判定（启动路径继续拒绝复用 Cancelling 旧 IntentID）。
	existingTs, hasScope, terr := e.scopes.Tombstone(intentID)
	if terr != nil {
		return false, "读取取消预留失败: " + terr.Error(), terr
	}
	if !(hasScope && existingTs.Phase == ScopePhaseCancelling) {
		if rerr := e.reserveScopeTombstone(st, step); rerr != nil {
			return false, "预留取消 tombstone 失败: " + rerr.Error(), fmt.Errorf("reserve scope tombstone before cancel: %w", rerr)
		}
		// reserveScopeTombstone 可能首次为显式共享 ScopeDir 的 Engine 固化数据根命名空间 IntentID。
		intentID = scopeIntentID(step)
		// 重新读取：reserveScopeTombstone 可能刚建立 scope 预留，也可能对无写键步骤返回空操作。
		if _, hasScope, terr = e.scopes.Tombstone(intentID); terr != nil {
			return false, "读取取消预留失败: " + terr.Error(), terr
		}
	}
	// 只读步骤没有写域预留；仍记录并下发取消，只是没有可进入 Cancelling 的 ScopeManager 墓碑。
	if hasScope {
		if _, rerr := e.scopes.RequestCancel(intentID); rerr != nil {
			return false, "持久化取消请求失败: " + rerr.Error(), fmt.Errorf("persist cancel request: %w", rerr)
		}
	}
	tsReason := "取消已请求但工具/副作用停止尚未证实"
	for _, k := range step.ActionPlan.WriteKeys.Keys {
		if aerr := e.st.AddTombstone(st.ID, store.Tombstone{
			ID: intentID + ":" + k.Resource, DomainKind: k.Kind, Identity: k.Identity,
			Resource: k.Resource, Reason: tsReason, OwnerRunID: st.ID,
		}); aerr != nil {
			return false, "", fmt.Errorf("persist run cancel tombstone: %w", aerr)
		}
	}
	if !step.ActionPlan.WriteKeys.Complete {
		if aerr := e.st.AddTombstone(st.ID, store.Tombstone{
			ID: intentID, DomainKind: "unknown", Identity: st.Repo, Resource: "*",
			Reason: tsReason, OwnerRunID: st.ID,
		}); aerr != nil {
			return false, "", fmt.Errorf("persist run unknown tombstone: %w", aerr)
		}
	}
	step.CancelRequested = true
	step.Status = StepCancelling
	if step.StopFacts != nil {
		step.StopFacts.Requested = true
	}
	if att := e.attempts[step.ID]; att != nil && att.cancel != nil {
		att.cancel()
	}
	return true, "", nil
}

func (e *Engine) cmdCancelStep(cmd Command) (CommandResult, error) {
	var p CancelPayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false}, err
	}
	st := e.findRun(cmd.RunID, p.RunID)
	if st == nil {
		return CommandResult{Accepted: false}, fmt.Errorf("%w: run not found for cancel", ErrNotFound)
	}
	step := st.Steps[firstNonEmpty(p.StepID, findMemberRunningStep(st, cmd.MemberID))]
	if step == nil {
		return CommandResult{Accepted: false}, fmt.Errorf("%w: step not found", ErrNotFound)
	}
	if step.Status != StepRunning && step.Status != StepQueued && step.Status != StepCancelling {
		return CommandResult{Accepted: true, RunID: st.ID, StepID: step.ID, Status: step.Status}, nil
	}
	queued := step.Status == StepQueued
	if _, reason, aerr := e.applyCancelStep(st, step); aerr != nil {
		return CommandResult{Accepted: false, Reason: reason}, aerr
	}
	if err := e.persistRun(st.ID); err != nil {
		return CommandResult{Accepted: false}, err
	}
	res := CommandResult{Accepted: true, RunID: st.ID, StepID: step.ID, Status: step.Status}
	if queued {
		if feedErr := e.feedQueuedCancel(st, step); feedErr != nil {
			// 取消已生效并持久化，仅后置 feed 失败：如实 Accepted=true + 告警，不永久缓存假失败。
			return addFeedWarning(res, feedErr), nil
		}
	}
	return res, nil
}

func findMemberRunningStep(st *RunState, m agent.MemberID) string {
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s.MemberID == m && (s.Status == StepRunning || s.Status == StepCancelling) {
			return s.ID
		}
	}
	return ""
}

func (e *Engine) cmdResumeStep(cmd Command) (CommandResult, error) {
	var p ResumePayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false}, err
	}
	st := e.findRun(cmd.RunID, p.RunID)
	if st == nil {
		return CommandResult{Accepted: false}, fmt.Errorf("%w: run not found", ErrNotFound)
	}
	old := st.Steps[p.StepID]
	if old == nil {
		return CommandResult{Accepted: false}, fmt.Errorf("%w: step %s", ErrNotFound, p.StepID)
	}
	// P4d-2 I-3：该包存在 PendingManualRework（waiting/resume-queued/rework-dispatched/needs-human 任意状态）时，
	// step.resume 不得把任意旧步骤（含已 Done 的 writer/旧 cancelled）复制成新的 StepKindResume 写者：
	// 否则等待停证期间可能抢先启动额外写者，或人工续改完成后、新审阅前又插入一个写者。必须在任何状态变更/
	// 入队/persist 之前拒绝；rejected + ErrBadCommand（不缓存）、零新步骤/零队列/零 feed/零 ledger 改动。
	if pnd := st.PendingManualRework; pnd != nil && old.WorkPackageID != "" && pnd.PackageID == old.WorkPackageID {
		why := manualReworkBlocksPackageAction(st, st.Packages[old.WorkPackageID], "通过 step.resume 恢复/追加该包写者")
		if why == "" {
			why = fmt.Sprintf("工作包 %s 存在人工打回待办（action %s），不能通过 step.resume 恢复/追加该包写者", old.WorkPackageID, pnd.ActionID)
		}
		return CommandResult{Accepted: false, RunID: st.ID, SessionID: st.SessionID, Status: "rejected", Reason: why},
			fmt.Errorf("%w: %s", ErrBadCommand, why)
	}
	if old.Status == StepCancelled && !p.ExplicitCancelled {
		return CommandResult{Accepted: false, Reason: "已取消步骤需要显式确认才能恢复，绝不自动重启"}, errors.New("resume of cancelled step requires explicit user confirmation")
	}
	sess := e.sessions[st.SessionID]
	spec := old.StepSpec
	spec.ID = fmt.Sprintf("%s-resume-%d", old.ID, nowUTC().UnixNano())
	spec.ScopeIntentID = ""
	spec.Kind = StepKindResume
	if spec.BackendSessionID == "" {
		spec.BackendSessionID = sess.Bindings[string(spec.MemberID)].BackendSessionID
	}
	spec.Origin = originForSession(spec.BackendSessionID)
	spec.ColdStarted = false
	spec.HandoffInput = mustLoadAuthorityHandoff(e.st.RunDir(st.ID))
	spec.FrozenRulesDigest = sess.RulesDigest
	if sess.Bindings[string(spec.MemberID)].Locked {
		return CommandResult{Accepted: false, Reason: "成员存在未证实停止锁"}, errors.New("member locked by unproven stop")
	}
	step := &Step{StepSpec: spec, Status: StepQueued, WriteState: WriteUnknown, CreatedAt: nowUTC()}
	st.Steps[step.ID] = step
	st.StepOrder = append(st.StepOrder, step.ID)
	e.enqueueStep(st, step)
	if err := e.persistRun(st.ID); err != nil {
		return CommandResult{Accepted: false}, err
	}
	return CommandResult{Accepted: true, RunID: st.ID, SessionID: st.SessionID, StepID: step.ID, Status: "queued"}, nil
}

func (e *Engine) cmdRetryRework(cmd Command) (CommandResult, error) {
	var p ReworkRetryPayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false, Status: "rejected", Reason: "rework.retry payload 解析失败: " + err.Error()}, err
	}
	base := CommandResult{Accepted: false, Status: "rejected"}
	// P4d 严格绑定 Command.RunID（卡片动作以 RunID 为权威，无 active run 回退）；payload.RunID 可选，
	// 非空必须等于 Command.RunID。参数/绑定拒绝不改变状态、不写 feed、不缓存（ErrBadCommand 不落 ledger）。
	if strings.TrimSpace(cmd.RunID) == "" {
		return rejectManualAction(base, nil, "rework.retry 必须携带非空 Command.RunID，拒绝回落 active run")
	}
	base.RunID = cmd.RunID
	if p.RunID != "" && p.RunID != cmd.RunID {
		return rejectManualAction(base, ErrCandidateMismatch, "payload.runId=%q 与 Command.RunID=%q 不一致：Command.RunID 才是权威绑定，拒绝", p.RunID, cmd.RunID)
	}
	st := e.runs[cmd.RunID]
	if st == nil {
		return rejectManualAction(base, ErrNotFound, "找不到 run %s，拒绝重试打回", cmd.RunID)
	}
	base.SessionID = st.SessionID
	if strings.TrimSpace(p.PackageID) == "" {
		return rejectManualAction(base, nil, "rework.retry 必须携带非空 packageId，拒绝重试打回")
	}
	if st.Packages[p.PackageID] == nil {
		return rejectManualAction(base, ErrNotFound, "找不到 run %s 的工作包 %s，拒绝重试打回", st.ID, p.PackageID)
	}
	pkg := st.Packages[p.PackageID]
	// 既有可重试状态检查与失败语义保持不变（失败结果按原样缓存，同 ID 重放仍 Duplicate）：
	// 成员锁/额度等卡片 claim 只负责禁用按钮；直接 API 仍由 startReworkAttempt 失败并归约 needs-human + feed。
	if !pkg.RetryableRework || pkg.PendingRework != nil {
		return CommandResult{Accepted: false, Reason: "该包当前没有未消耗的打回可重试"}, errors.New("package is not in retryable unconsumed rework state")
	}
	// P4d-1 I-1：保留上面「非 retryable / PendingRework 非空」的既有缓存失败分支后，在调用 startReworkAttempt
	// 或任何状态变更之前，再检查与 retryReworkClaim 相同的 run/包硬闸门。scheduler.canAdmit 对 st.Finished 恒拒、
	// 对 st.NeedsHuman 的 rework 步骤恒拒，且 passed/awaiting-acceptance/needs-human 等非 Pending 状态或
	// ReviewPassed=true 都不能重试；不拦会 Accepted=true 派出永不准入的死队列。命中时 rejected + ErrBadCommand
	// （不缓存）、零状态/版本/feed/ledger 改动；成员锁/额度仍留给 startReworkAttempt 的既有失败归约。
	// PendingDigest/PendingCandidateSHA/PendingManualOnly 不参与闸门（ManualOnly pending 后到 blocker 的合法恢复）。
	if why := retryReworkRunGateReason(st); why != "" {
		return rejectManualAction(base, nil, "%s", why)
	}
	if why := retryReworkPackageGateReason(pkg); why != "" {
		return rejectManualAction(base, nil, "%s", why)
	}
	pkg.RetryableRework = false
	step, err := e.startReworkAttempt(st, pkg, pkg.ReviewMember, pkg.LastIssues)
	if err != nil {
		// 重试本身失败：如实归约 needs-human + 写真实原因的 feed，业务错误仍主导。
		pkg.Status = PkgNeedsHuman
		pkg.Reason = "打回无法派生: " + err.Error()
		st.NeedsHuman = true
		st.Reason = pkg.Reason
		perr := e.persistRun(st.ID)
		if perr != nil {
			return CommandResult{Accepted: false, RunID: st.ID, Status: pkg.Status, Reason: pkg.Reason}, errors.Join(err, perr)
		}
		_ = e.feedReworkFailed(st, pkg, err.Error())
		return CommandResult{Accepted: false, RunID: st.ID, Status: pkg.Status, Reason: pkg.Reason}, err
	}
	if step == nil {
		// 额度用尽：startReworkAttempt 已把包/run 归约 needs-human，写真实原因 feed；业务已生效。
		if perr := e.persistRun(st.ID); perr != nil {
			return CommandResult{Accepted: false, RunID: st.ID, Status: pkg.Status, Reason: pkg.Reason}, perr
		}
		feedErr := e.feedReworkExhausted(st, pkg)
		res := CommandResult{Accepted: true, RunID: st.ID, StepID: packageFeedStepRef(st, pkg), Status: pkg.Status, Reason: pkg.Reason}
		return addFeedWarning(res, feedErr), nil
	}
	if err := e.persistRun(st.ID); err != nil {
		return CommandResult{Accepted: false, RunID: st.ID, StepID: step.ID, Status: pkg.Status, Reason: pkg.Reason}, err
	}
	feedErr := e.feedReworkDispatched(st, pkg, step, pkg.LastIssues)
	if feedErr != nil {
		res := CommandResult{Accepted: true, RunID: st.ID, StepID: step.ID, Status: "rework-dispatched"}
		return addFeedWarning(res, feedErr), nil
	}
	return CommandResult{Accepted: true, RunID: st.ID, StepID: step.ID, Status: "rework-dispatched"}, nil
}

func (e *Engine) cmdSubmitReview(cmd Command) (CommandResult, error) {
	var p ReviewSubmitPayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false}, err
	}
	st := e.findRun(cmd.RunID, p.RunID)
	if st == nil {
		return CommandResult{Accepted: false}, fmt.Errorf("%w: run not found", ErrNotFound)
	}
	pkg := st.Packages[p.PackageID]
	if pkg == nil {
		return CommandResult{Accepted: false}, fmt.Errorf("%w: package %s", ErrNotFound, p.PackageID)
	}
	// P4d-2：该包存在 PendingManualRework（等待停证/续改/needs-human）时暂不受理旧候选的新审阅提交，
	// 避免审阅结果/自动打回覆盖人工打回状态；待续改完成产生新候选后正常受理新审阅。
	if why := manualReworkBlocksPackageAction(st, pkg, "受理审阅提交"); why != "" {
		return CommandResult{Accepted: false, RunID: st.ID, SessionID: st.SessionID, Status: "rejected", Reason: why},
			fmt.Errorf("%w: %s", ErrBadCommand, why)
	}
	// 已发布包对任何新 review 提交严格幂等：不校验/不改写 ApprovedSHA、ReviewMember、MergeCommit、Status、Reason。
	if pkg.Status == PkgPublished {
		return CommandResult{
			Accepted: true, RunID: st.ID, SessionID: st.SessionID, StepID: pkg.ActiveStepID,
			Status: pkg.Status, Reason: pkg.Reason,
		}, nil
	}
	revMember := p.ReviewerMember
	if revMember == "" {
		revMember = pkg.ReviewMember
	}
	if revMember == "" {
		revMember = agent.MemberID("reviewer")
	}
	if _, _, err := frozenMember(e.sessions[st.SessionID], revMember); err != nil {
		return CommandResult{Accepted: false}, fmt.Errorf("审查成员无效: %w", err)
	}
	if len(pkg.ReviewShards) > 0 {
		res, gerr := e.cmdSubmitReviewGated(st, pkg, revMember, p)
		if perr := e.persistRun(st.ID); perr != nil {
			return CommandResult{Accepted: false}, errors.Join(perr, gerr)
		}
		if gerr != nil {
			return res, gerr
		}
		return res, nil
	}
	pkg.ReviewMember = revMember
	if p.CommitSHA != "" {
		pkg.ApprovedSHA = p.CommitSHA
	}
	if err := e.applyReviewWithArtifact(st, pkg, revMember, p.ReviewRaw, p.CommitSHA); err != nil {
		// schema 失败会触发一次 repair 或 needs-human；把当前非致命调度结果作为 Accepted 返回，
		// 由调用方检查包状态；真正底层持久化错误才作为 error 返回。
		var herr *reviewProtocolError
		if errors.As(err, &herr) {
			if perr := e.persistRun(st.ID); perr != nil {
				return CommandResult{Accepted: false}, perr
			}
			res := CommandResult{
				Accepted: true, RunID: st.ID, SessionID: st.SessionID, StepID: pkg.ActiveStepID,
				Status: pkg.Status, Reason: pkg.Reason,
			}
			if herr.feedErr != nil {
				res = addFeedWarning(res, herr.feedErr)
			}
			return res, nil
		}
		if errors.Is(err, errFeedWrite) {
			// review 的 pass/fail 归约已生效并持久化（打回已派/包已 passed 或 published），仅后置 feed 写失败：
			// 命令如实 Accepted=true + 告警，账本缓存真实业务结果，同 ID 重放不会假失败。
			if perr := e.persistRun(st.ID); perr != nil {
				return CommandResult{Accepted: false, RunID: st.ID, SessionID: st.SessionID, Status: "persist-failed", Reason: perr.Error()}, perr
			}
			res := CommandResult{
				Accepted: true, RunID: st.ID, SessionID: st.SessionID, StepID: pkg.ActiveStepID,
				Status: pkg.Status, Reason: pkg.Reason,
			}
			return addFeedWarning(res, err), nil
		}
		return CommandResult{Accepted: false, RunID: st.ID, SessionID: st.SessionID, StepID: pkg.ActiveStepID, Status: pkg.Status, Reason: err.Error()}, err
	}
	if err := e.persistRun(st.ID); err != nil {
		return CommandResult{Accepted: false}, err
	}
	return CommandResult{
		Accepted: true, RunID: st.ID, SessionID: st.SessionID, StepID: pkg.ActiveStepID,
		Status: pkg.Status, Reason: pkg.Reason,
	}, nil
}

func (e *Engine) cmdPublishPackage(cmd Command) (CommandResult, error) {
	var p PublishPayload
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false}, err
	}
	st := e.findRun(cmd.RunID, p.RunID)
	if st == nil || st.Packages[p.PackageID] == nil {
		return CommandResult{Accepted: false}, fmt.Errorf("%w: package %s", ErrNotFound, p.PackageID)
	}
	pkg := st.Packages[p.PackageID]
	// P4d-2：PendingManualRework 期间旧候选/旧 pending 已失效，legacy package.publish 也不能把旧候选标成 published。
	if why := manualReworkBlocksPackageAction(st, pkg, "确认发布"); why != "" {
		return CommandResult{Accepted: false, Status: "rejected", Reason: why}, fmt.Errorf("%w: %s", ErrBadCommand, why)
	}
	if !pkg.ReviewPassed || pkg.Status != PkgPassed {
		return CommandResult{Accepted: false, Status: pkg.Status, Reason: "仅审查通过且未越界的包可发布合并"}, errors.New("package is not review-passed")
	}
	if !p.Confirmed {
		return CommandResult{Accepted: false, Status: pkg.Status, Reason: "manual 或未确认发布不会自动放行后续依赖包"}, errors.New("publish requires explicit confirmation")
	}
	pkg.MergeCommit = p.MergeCommit
	if p.ApprovedSHA != "" {
		pkg.ApprovedSHA = p.ApprovedSHA
	}
	pkg.Status = PkgPublished
	// 包已确认合入 mission：释放该包已完成写步骤持有的 scope tombstone，放行其它写者/依赖包
	for _, s := range st.Steps {
		if s.WorkPackageID == pkg.ID && s.Status == StepDone && !s.CancelRequested {
			e.tryReleaseScope(st, s)
		}
	}
	_, _ = e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "merge", MemberID: string(pkg.Assignee), Body: "package published to mission",
		Data: mustJSON(map[string]string{"packageId": pkg.ID, "mergeCommit": p.MergeCommit, "status": "published"}),
	})
	if err := e.persistRun(st.ID); err != nil {
		return CommandResult{Accepted: false}, err
	}
	if feedErr := e.feedMergePublished(st, pkg, p.MergeCommit, pkg.ApprovedSHA, true); feedErr != nil {
		// 发布状态/写域释放已持久化；feed 失败只作告警，不把已发布改报失败。
		res := CommandResult{Accepted: true, RunID: st.ID, SessionID: st.SessionID, Status: PkgPublished}
		return addFeedWarning(res, feedErr), nil
	}
	return CommandResult{Accepted: true, RunID: st.ID, SessionID: st.SessionID, Status: PkgPublished}, nil
}

func (e *Engine) cmdAbandonStop(cmd Command) (CommandResult, error) {
	var p ConfirmAbandon
	if err := decodePayload(cmd, &p); err != nil {
		return CommandResult{Accepted: false}, err
	}
	if !p.Confirmed || strings.TrimSpace(p.Reason) == "" || strings.TrimSpace(p.Actor) == "" {
		return CommandResult{
			Accepted: false, Status: "rejected",
			Reason: "放弃等待必须携带 ConfirmAbandon{Confirmed:true, Reason, Actor} 的显式确认",
		}, errors.New("abandon requires explicit confirmation with reason and actor")
	}
	// 严格绑定 Command.RunID 与 payload.StepID：空值/非空未知值一律拒绝，绝不回退到 active run 或
	// 自动扫描任意 cancel-requested/interrupted 步骤（错 RunID 曾可误放弃活动 run 的另一步骤）。
	// 全仓调用方（workbench、卡片、测试）均显式传两者；空值不再有 legacy 自动选择。
	if strings.TrimSpace(cmd.RunID) == "" {
		return CommandResult{Accepted: false, Status: "rejected", Reason: "stop.abandon 必须携带 Command.RunID，拒绝回落 active run"},
			fmt.Errorf("%w: stop.abandon requires Command.RunID", ErrBadCommand)
	}
	st := e.runs[cmd.RunID]
	if st == nil {
		return CommandResult{Accepted: false, Status: "rejected", Reason: fmt.Sprintf("找不到 run %s，拒绝放弃等待", cmd.RunID)},
			fmt.Errorf("%w: run %s not found: %w", ErrBadCommand, cmd.RunID, ErrNotFound)
	}
	if strings.TrimSpace(p.StepID) == "" {
		return CommandResult{Accepted: false, Status: "rejected", Reason: "stop.abandon 必须携带 payload.StepID，拒绝自动选择其它等待步骤"},
			fmt.Errorf("%w: stop.abandon requires payload.StepID", ErrBadCommand)
	}
	targetStep := st.Steps[p.StepID]
	if targetStep == nil {
		return CommandResult{Accepted: false, Status: "rejected", Reason: fmt.Sprintf("找不到要放弃的步骤 %s（不属于 run %s）", p.StepID, st.ID)},
			fmt.Errorf("%w: step %s not found in run %s: %w", ErrBadCommand, p.StepID, st.ID, ErrNotFound)
	}
	// 可放弃状态门槛：只有仍在等待/未证实停止的步骤可放弃；拒绝 done/failed/needs-human/queued、
	// 已证实停止（含 cancelling 期间已收齐 StopFacts 的 TOCTOU 窗口）、queued-cancel、已 abandoned 或
	// 已有 Abandonment 的步骤，避免把本可放行的写域永久改成 abandoned 或重复追加放弃决定。
	// 注意：这里刻意比卡片 claims（CancelRequested && tombstone cancelling）宽，保留对尚未请求取消的
	// Running 步骤直接 stop.abandon 的既有 handler 语义（workbench 既有测试依赖 CancelRequested=false）。
	if ok, why := abandonableStepForStop(st, targetStep); !ok {
		return CommandResult{Accepted: false, Status: "rejected", Reason: why}, fmt.Errorf("%w: %s", ErrBadCommand, why)
	}
	now := p.At
	if now.IsZero() {
		now = nowUTC()
	}
	tombID := p.TombstoneID
	intentID := ""
	if targetStep != nil {
		intentID = scopeIntentID(targetStep)
	}
	if tombID == "" {
		tombID = intentID
	}
	if p.TombstoneID != "" && p.TombstoneID != intentID && !strings.HasPrefix(p.TombstoneID, intentID+":") {
		return CommandResult{Accepted: false, Status: "rejected", Reason: fmt.Sprintf("payload.TombstoneID %s 与目标步骤 %s 的 scope intent %s 不一致，拒绝放弃", p.TombstoneID, targetStep.ID, intentID)},
			fmt.Errorf("%w: tombstone %s does not belong to step %s", ErrBadCommand, p.TombstoneID, targetStep.ID)
	}
	if tombID == "" {
		return CommandResult{Accepted: false, Reason: "找不到要放弃的未决步骤或 tombstone"}, errors.New("no target tombstone to abandon")
	}
	// 1. 确保 BarrierStore 有对应 tombstone 后调用 Task 9 的真实 Abandon 持久化审计
	if _, ok, err := e.scopes.Tombstone(intentID); err == nil && !ok && targetStep != nil {
		_, _ = e.scopes.Reserve(scopeIntentForStep(st, targetStep))
	}
	if intentID != "" {
		if _, err := e.scopes.Abandon(AbandonRequest{
			IntentID: intentID, Confirmed: true, Reason: p.Reason, Actor: p.Actor, Now: now,
		}); err != nil {
			return CommandResult{Accepted: false}, fmt.Errorf("persist scope abandon: %w", err)
		}
	}
	// 2. 正式 store 的 tombstone 保持 Released=false
	for _, ts := range mustLoadStoreTombstones(e.st, st.ID) {
		if ts.ID == tombID || (intentID != "" && strings.HasPrefix(ts.ID, intentID)) {
			_ = e.st.AddTombstone(st.ID, ts) // Released 维持 false，绝不消除
		}
	}
	// 3. 持久化 Abandonment 决定、原因、actor/time 与独立审计事件
	ab := Abandonment{
		StepID: func() string {
			if targetStep != nil {
				return targetStep.ID
			}
			return ""
		}(),
		TombstoneID: tombID, Reason: p.Reason, Actor: p.Actor, Confirmed: true, Time: now,
	}
	if targetStep != nil {
		ab.MemberID = targetStep.MemberID
		st.Abandonments = append(st.Abandonments, ab)
		// 标记步骤已放弃等待（不释放成员锁/写域锁/墓碑）
		if targetStep.Status == StepCancelling || targetStep.Status == StepInterrupted || targetStep.Status == StepRunning {
			targetStep.Status = StepAbandoned
		}
	} else {
		st.Abandonments = append(st.Abandonments, ab)
	}
	sess := e.sessions[st.SessionID]
	if sess != nil {
		sess.Abandonments = append(sess.Abandonments, ab)
		_ = e.persistSession(sess)
	}
	_, err := e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "stop.abandoned", Body: p.Reason, MemberID: string(ab.MemberID),
		Data: mustJSON(ab),
	})
	if err != nil {
		return CommandResult{Accepted: false}, err
	}
	if err := e.persistRun(st.ID); err != nil {
		return CommandResult{Accepted: false}, err
	}
	if feedErr := e.feedAbandon(st, ab); feedErr != nil {
		// 放弃决定/步骤状态已持久化；feed 失败只作告警。
		res := CommandResult{Accepted: true, RunID: st.ID, StepID: ab.StepID, Status: "abandoned", Reason: "已持久化放弃等待决定；原 tombstone 与冲突写阻断仍保留"}
		return addFeedWarning(res, feedErr), nil
	}
	return CommandResult{Accepted: true, RunID: st.ID, StepID: ab.StepID, Status: "abandoned", Reason: "已持久化放弃等待决定；原 tombstone 与冲突写阻断仍保留"}, nil
}

// abandonableStepForStop 判断 stop.abandon 的显式目标步骤是否仍处于“可放弃等待”状态。
// 允许 Running / Cancelling / Interrupted 以及未证实停止的 Cancelled（保留既有 handler 比卡片 claims 宽的语义：
// 对尚未请求取消的 Running 步骤也可直接放弃）；拒绝已 Abandoned 或已有 Abandonment 的重复放弃、已证实停止
// （包括 cancelling 期间已收齐完整 StopFacts 的 TOCTOU 窗口）、从未启动的 queued-cancel、以及
// Done/Failed/NeedsHuman/Queued 等已不可放弃的状态，避免把本可释放的写域永久置为 abandoned。
func abandonableStepForStop(st *RunState, step *Step) (bool, string) {
	if step == nil {
		return false, "找不到要放弃的步骤"
	}
	if step.Status == StepAbandoned {
		return false, fmt.Sprintf("目标步骤 %s 已处于 abandoned 状态，不能重复放弃等待", step.ID)
	}
	if latestAbandonmentForStep(st, step) != nil {
		return false, fmt.Sprintf("目标步骤 %s 已有放弃等待决定（Abandonment），拒绝重复追加", step.ID)
	}
	// 停止已证实（StopFacts 完整且无代码写入）时写域可正常释放，任何状态都不能再改成放弃等待。
	if step.StopFacts != nil && step.StopFacts.ProvenStopped() && step.WriteState != WriteWritten {
		return false, fmt.Sprintf("目标步骤 %s 已证实停止（StopFacts 完整且无代码写入），停止证据已成立，不能改为放弃等待", step.ID)
	}
	switch step.Status {
	case StepRunning, StepCancelling, StepInterrupted:
		return true, ""
	case StepCancelled:
		// 排队取消从未启动、无副作用、无需等待停止证据：不能把这种步骤伪造成“放弃等待”。
		if step.StartedAt.IsZero() && step.WriteState == WriteNone {
			return false, fmt.Sprintf("目标步骤 %s 是排队取消（从未启动、无副作用），不需要也不能放弃等待", step.ID)
		}
		return true, ""
	case StepDone, StepFailed, StepNeedsHuman, StepQueued:
		return false, fmt.Sprintf("目标步骤 %s 当前状态为 %s，已不可放弃等待（仅等待停止未证实的步骤可放弃）", step.ID, step.Status)
	default:
		return false, fmt.Sprintf("目标步骤 %s 当前状态为 %q，不在可放弃等待状态", step.ID, step.Status)
	}
}

func (e *Engine) cmdRefuseFrozenMutation(cmd Command) (CommandResult, error) {
	sid := cmd.SessionID
	if sid == "" {
		if st := e.findRun(cmd.RunID); st != nil {
			sid = st.SessionID
		}
	}
	sess := e.sessions[sid]
	if sess == nil || !sess.Frozen {
		return CommandResult{Accepted: false, Reason: "会话不存在或未冻结"}, fmt.Errorf("%w: session %s", ErrNotFound, sid)
	}
	// 会话冻结后拒绝改规则/角色/模型/成员，返回当前冻结值
	return CommandResult{
		Accepted: false, Status: "rejected", SessionID: sess.ID, RunID: sess.CurrentRunID,
		RulesDigest: sess.RulesDigest, FrozenRules: sess.FrozenRules,
		Reason: "会话已冻结，规则/角色/模型/成员不可修改；如需变更请新建会话",
	}, ErrFrozenLocked
}

func mustLoadAuthorityHandoff(runDir string) map[string][]byte {
	return readAuthorityHandoff(runDir)
}

func mustLoadStoreTombstones(st *store.Store, runID string) []store.Tombstone {
	m, err := st.LoadMeta(runID)
	if err != nil {
		return nil
	}
	return m.Tombstones
}

func scopeIntentID(s *Step) string {
	if s.ScopeIntentID != "" {
		return s.ScopeIntentID
	}
	return "scope-" + s.ID
}

// runScopedScopeIntentID 为新步骤生成含 runID 的 IntentID：默认数据根用 scope-<runID>-<stepID>，
// 显式共享 ScopeDir 时再加数据根命名空间前缀。包步骤/审阅/打回等 ID 可能在不同 run 间重复
// （如重启后 e.seq 重置又生成 step-pkg-WP-1-3），旧 run 遗留的 active 预留不应被新 run 的步骤认领。
func runScopedScopeIntentID(namespace, runID, stepID string) string {
	if namespace != "" {
		return "scope-" + namespace + "-" + runID + "-" + stepID
	}
	return "scope-" + runID + "-" + stepID
}

// scopeIntentNamespaceForStore 为“显式共享 ScopeDir”的 Engine 派生数据根命名空间。
// 桌面/CLI engine 后端把 ScopeDir 指向 <GlobalDir>/scope-barriers，与 LocalEngine 的只读准入门共享墓碑；
// 但不同 -data-dir 的数据根各自生成 ws-1-run-1 与相同 step ID，新数据根会误撞旧数据根遗留的
// IntentID（Reserve 报“已存在/拒绝复用旧 IntentID”，或 Admit 被旧预留守卫阻断）。
// 机制：Engine 在首次为该步预留时把命名空间写进 Step.ScopeIntentID（持久化），后续所有 scopeIntentID 调用
// 都返回该值。命中/冲突按写键与 IntentID 自身；共享目录里的其它数据根只读准入门仍能看到本引擎墓碑。
// 同一数据根重开得到相同命名空间（同一数据根仍复用并拒绝冲突，不削弱同根保护）；空命名空间保持旧行为。
// 边界：命名空间由数据根路径派生——同一数据根经 Windows junction/symlink 别名访问也必须得到同一值
// （见 resolveDirAliasPath；Windows 的 EvalSymlinks 不解析 junction，需 Readlink 兜底）；数据根被移动/
// 改名/换别名会得到新命名空间，旧 salted 墓碑留在共享目录成为不可见遗留（不自动清理）。
func scopeIntentNamespaceForStore(root string) string {
	canon := canonicalizeAliasPath(root)
	sum := sha256.Sum256([]byte(canon))
	return hex.EncodeToString(sum[:])[:12]
}

// canonicalizeAliasPath 返回 Abs→解析 symlink/junction 别名→Clean→平台大小写折叠（Windows/darwin，与代理层
// owns 路径折叠口径一致）后的规范路径串。命名空间派生与“是否不同仓库”的比较共用此口径。
func canonicalizeAliasPath(root string) string {
	canon := filepath.Clean(root)
	if abs, err := filepath.Abs(root); err == nil {
		canon = abs
	}
	canon = filepath.Clean(resolveDirAliasPath(canon, 0))
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		canon = strings.ToLower(canon)
	}
	return canon
}

// reposProvablyDifferent 判断旧墓碑的 RepoIdentity 与当前 run 的仓库是否可证明为不同的仓库。
// 只有两端都是可读目录、文件身份不同（os.SameFile=false）且规范化别名路径（canonicalizeAliasPath）不同
// 才返回 true；同一物理目录经大小写、junction、symlink 别名访问均返回 false；任一端缺失/不可证也返回 false
// （保守，不放宽）。仅用于显式共享 ScopeDir 下跨数据根 canAdmit 的成员级放宽：不能把同一物理仓库判成
// 两个不同仓库。注意 DomainKey.Identity 仍按原始路径记录（别名下 domainKeysConflict 仍可能漏判），属既有残余。
func reposProvablyDifferent(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	ca, cb := canonicalizeAliasPath(a), canonicalizeAliasPath(b)
	if ca == "" || cb == "" || ca == cb {
		return false
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	if errA != nil || errB != nil || !fa.IsDir() || !fb.IsDir() {
		return false
	}
	return !os.SameFile(fa, fb)
}

// resolveDirAliasPath 解析目录路径中的符号链接与 Windows junction，得到稳定的真实路径串。
// 先 EvalSymlinks 处理普通 symlink/macOS /var 等；Windows 上 EvalSymlinks 对 junction 返回链接自身，
// 而 os.Readlink 能读出 junction 目标（Go/Windows 实测），故对未解析的路径再尝试 Readlink，并递归解析
// 父目录；相对目标按链接所在目录解析。depth 限制只用于防链接循环；失败/不存在时保留原名（命名空间
// 不是安全边界，不用于授权）。不依赖 os.SameFile：同一目录的别名必须映射到同一字符串才能稳定哈希。
func resolveDirAliasPath(path string, depth int) string {
	path = filepath.Clean(path)
	if depth > 32 {
		return path
	}
	if ev, err := filepath.EvalSymlinks(path); err == nil {
		path = ev
	}
	if target, err := os.Readlink(path); err == nil && target != "" {
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		return resolveDirAliasPath(target, depth+1)
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	return filepath.Join(resolveDirAliasPath(parent, depth+1), filepath.Base(path))
}

// scopeIntentIDNamespace 返回 salted IntentID（"scope-<12 hex>-<stepID>"）的数据根命名空间；
// 旧格式（"scope-"+stepID）或自定义 IntentID 返回 ""。仅用于显式共享 ScopeDir 的跨根调度隔离判断。
func scopeIntentIDNamespace(intentID string) string {
	const prefix = "scope-"
	if !strings.HasPrefix(intentID, prefix) {
		return ""
	}
	rest := intentID[len(prefix):]
	if len(rest) < 14 || rest[12] != '-' {
		return ""
	}
	ns := rest[:12]
	for i := 0; i < len(ns); i++ {
		c := ns[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return ""
		}
	}
	return ns
}

func scopeIntentForStep(st *RunState, s *Step) ScopeIntent {
	identity := canonicalRepoIdentity(st)
	in := ScopeIntent{
		IntentID: scopeIntentID(s), Member: string(s.MemberID), RunID: st.ID, SessionID: st.SessionID,
		RepoIdentity: identity, Revision: 1, SessionInputDigest: s.FrozenRulesDigest,
		WriteKeys: append([]agent.DomainKey(nil), s.ActionPlan.WriteKeys.Keys...),
	}
	// I4：成员 outbox 白名单并入写域预留，真实写者经宿主 fs/write 写 outbox 文件不被判越界；
	// 键与 collectStepOutbox 的实际收集目录、memberOutboxWhitelist 映射规则保持一致。
	in.WriteKeys = append(in.WriteKeys, outboxDomainKeys(st, s)...)
	if !s.ActionPlan.WriteKeys.Complete {
		in.UnknownWrite = true
		if s.ActionPlan.WriteKeys.UnknownCause != "" {
			in.UnknownKinds = []string{s.ActionPlan.WriteKeys.UnknownCause}
		}
	}
	return in
}

// outboxDomainKeys 把 StepSpec.OutboxOwns 换算为仓库相对 outbox 写键
// （".coagents/outbox/<member>/<file>"，仓库身份为 Identity）。
// 非法白名单项不在预留阶段放大写域（返回 nil），由收集阶段的白名单校验如实拒绝。
func outboxDomainKeys(st *RunState, s *Step) []agent.DomainKey {
	if len(s.OutboxOwns) == 0 || s.MemberID == "" {
		return nil
	}
	allowed, err := memberOutboxWhitelist(s.OutboxOwns, s.MemberID)
	if err != nil {
		return nil
	}
	files := make([]string, 0, len(allowed))
	for f := range allowed {
		files = append(files, f)
	}
	sort.Strings(files)
	identity := canonicalRepoIdentity(st)
	keys := make([]agent.DomainKey, 0, len(files))
	for _, f := range files {
		rel, rerr := safeRelativePath(path.Join(".coagents", "outbox", string(s.MemberID), f))
		if rerr != nil {
			continue
		}
		keys = append(keys, agent.DomainKey{Kind: "path", Identity: identity, Resource: rel})
	}
	return keys
}

func (e *Engine) reserveScopeTombstone(st *RunState, s *Step) error {
	// 无写键的完整声明（只读审查、纯文本回复等）不持有写域墓碑；Unknown（Complete=false）仍必须预留。
	// 但带 outbox 白名单的只读计划（如 reviewer 写 review.json）确实产生写副作用，必须预留。
	if s.ActionPlan.WriteKeys.Complete && len(s.ActionPlan.WriteKeys.Keys) == 0 && len(outboxDomainKeys(st, s)) == 0 {
		return nil
	}
	// 新步骤 IntentID 的唯一性：历史只按 stepID（默认）或 数据根命名空间+stepID（共享）派生，而包步骤等
	// ID 含进程内重置的 e.seq；同一数据根重启后的新 run 会再次生成 step-pkg-WP-1-3 等 ID，旧 run 尚未
	// 释放的 active 预留与新步骤撞同一 IntentID，scope gate 会拿旧 run 写键核对本 run 动作并误拒
	// （真实窗口：ws-1 needs-human 未释放 → ws-2 新 run 的 WP-1 在模型回合开始前被 scope-blocked）。
	// 修复：本进程新建的步骤一律分配含 runID 的 IntentID；已持久化的非空 ScopeIntentID 保持不变。
	// 仅本 Engine 启动时从本 store 载入的旧步骤（legacyScopeSteps）且存在同仓库旧墓碑时，沿用旧 ID：
	// 未命名空间旧墓碑继续用 "scope-"+stepID（s.ScopeIntentID 留空），旧共享 salted 墓碑沿用其旧 salted 值；
	// 这样旧 run 重启后的取消/收口仍能找到旧预留。新数据根/新 run 不会采用别的 run 的同 stepID 墓碑。
	// 已启动（StartedAt 非零）旧步骤按既有同仓库判定即可；尚未启动的 queued 步骤只有处于 launchStep
	// “已 reserve 旧 ID、尚未 persist Running/StartedAt”的崩溃窗口时，旧预留仍与步骤同 run/同成员，必须沿用
	// 同一旧 ID，否则会再预留一个 run-scoped 新 ID、留下两个 reserved 且模型回合被自己的旧预留守卫自阻。
	// queued 步骤的沿用额外要求旧墓碑 RunID/Member 与本体一致且仍活跃，跨 run/他数据根/已释放旧墓碑不采用。
	// 共享 ScopeDir 的 queued 步骤只沿用本根命名空间的旧 salted；bare 不含数据根信息，他根同 run/成员/repo 的
	// active 旧 bare 也满足上述匹配，若在 shared 下查 bare 会破坏跨数据根隔离，故零 StartedAt 时 shared 不查 bare。
	if s.ScopeIntentID == "" {
		keepLegacy := false
		if e.legacyScopeSteps[st.ID+"\x00"+s.ID] {
			var legacyMatches func(ScopeTombstone) bool
			if s.StartedAt.IsZero() {
				legacyMatches = func(ts ScopeTombstone) bool {
					return ts.RunID == st.ID && ts.Member == string(s.MemberID) &&
						ts.Phase != ScopePhaseSettled && ts.Phase != ScopePhaseAbandoned && ts.Phase != ScopePhaseCancelling &&
						!allTombstoneKeysReleased(ts)
				}
			} else {
				legacyMatches = func(ScopeTombstone) bool { return true }
			}
			matches := func(ts ScopeTombstone) bool {
				return sameDomainLocation(ts.RepoIdentity, canonicalRepoIdentity(st)) && legacyMatches(ts)
			}
			legacy := "scope-" + s.ID
			// 零 StartedAt 崩溃窗口只可能由本数据根的旧版本留下：默认 ScopeDir 用 bare；共享 ScopeDir 必须只认
			// 带本根命名空间的旧 salted（bare 无数据根信息，他根同 run/member/repo 的 active 旧 bare 会误匹配）。
			if e.scopeIntentNamespace == "" || !s.StartedAt.IsZero() {
				if ts, ok, terr := e.scopes.Tombstone(legacy); terr == nil && ok && matches(ts) {
					keepLegacy = true
				}
			}
			if !keepLegacy && e.scopeIntentNamespace != "" {
				oldSalted := "scope-" + e.scopeIntentNamespace + "-" + s.ID
				if ts, ok, terr := e.scopes.Tombstone(oldSalted); terr == nil && ok && matches(ts) {
					s.ScopeIntentID = oldSalted
					keepLegacy = true
				}
			}
		}
		if !keepLegacy {
			s.ScopeIntentID = runScopedScopeIntentID(e.scopeIntentNamespace, st.ID, s.ID)
		}
	}
	in := scopeIntentForStep(st, s)
	if ts, ok, err := e.scopes.Tombstone(in.IntentID); err != nil {
		return err
	} else if ok {
		if ts.Phase == ScopePhaseSettled || ts.Phase == ScopePhaseAbandoned || ts.Phase == ScopePhaseCancelling || allTombstoneKeysReleased(ts) {
			return fmt.Errorf("写域预留 %s 已处于 %s 或已全部释放，拒绝复用旧 IntentID", in.IntentID, ts.Phase)
		}
		return nil
	}
	if _, err := e.scopes.Reserve(in); err != nil {
		return err
	}
	return nil
}

// StartSession 同步提交 session.start 命令的便捷封装。
func (e *Engine) StartSession(sessionID string, p StartSessionPayload) (CommandResult, error) {
	return e.Submit(Command{
		ID:        "session-start-" + firstNonEmpty(sessionID, p.GroupName, fmt.Sprint(nowUTC().UnixNano())),
		SessionID: sessionID, Kind: CmdSessionStart, Payload: mustJSON(p),
	})
}

// Continue 在当前工作会话上以同一冻结规则开启新一轮 run。
func (e *Engine) Continue(sessionID, userInput, actionID string) (CommandResult, error) {
	return e.ContinueWithPlan(sessionID, userInput, actionID, agent.ActionPlan{})
}

// ContinueWithPlan 用调用方提供的受信只读 ActionPlan 在当前工作会话开启新一轮 run。
func (e *Engine) ContinueWithPlan(sessionID, userInput, actionID string, plan agent.ActionPlan) (CommandResult, error) {
	return e.Submit(Command{
		ID: actionID, SessionID: sessionID, Kind: CmdContinue,
		Payload: mustJSON(ContinuePayload{UserInput: userInput, ActionPlan: plan}),
	})
}

// Cancel 请求取消指定 run 的指定步骤。
func (e *Engine) Cancel(runID, stepID, actionID string) (CommandResult, error) {
	return e.Submit(Command{
		ID: actionID, RunID: runID, Kind: CmdCancelStep,
		Payload: mustJSON(CancelPayload{RunID: runID, StepID: stepID}),
	})
}
