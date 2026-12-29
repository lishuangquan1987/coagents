package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
	"coagents/internal/verdict"
	"coagents/internal/worktree"
)

// P7b：analyst 只读无包步骤产出 spec.md/plan.json 后，在 Engine 单线程 loop 内校验权威 artifact 并自动派发工作包。
// 本文件只负责派发（PackageState.AutoReview/ReviewShards 等）；自动审阅 step 派发与自动 gated submit 由 P7c 接入。

// planRejectedReasonPrefix 标记 run 级 needs-human 原因来自 P7 自动派发拒绝；同一 run 后续有效 plan 成功派发时
// 只清理这一类陈旧原因，绝不抹掉其它业务失败留下的 needs-human。
const planRejectedReasonPrefix = "自动派发工作包被拒绝："

// autoPlanPackageIDPattern 收紧 LLM 产出的包 ID：它会被拼入 pending 文件名、卡片与步骤 ID，禁止路径/空白/控制字符。
var autoPlanPackageIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

const (
	autoPlanWorktreeTimeout        = 30 * time.Second
	autoPlanWorktreeCleanupTimeout = 30 * time.Second
)

// 可替换的清理函数仅用于测试注入清理失败（生产默认即 worktree.CleanupWorktree / worktree.DeleteMemberBranch）。
var (
	autoPlanCleanupWorktree    = worktree.CleanupWorktree
	autoPlanDeleteMemberBranch = worktree.DeleteMemberBranch
)

// autoPlanCreatedWorktree 记录本次派发成功创建的成员 worktree（P7d 失败清理只允许触碰这些确定由本次新建的
// path/branch；创建前已存在的分支/路径不在列表内，绝不删除）。
type autoPlanCreatedWorktree struct {
	MemberID agent.MemberID
	Branch   string
	Path     string
}

// autoPlanDispatch 是一次已通过全部校验、等待写入状态的派发计划。
// 它只存在于 loop 内的单次调用中；不改写 plan.json 原件（assignee 分配只进入内存状态与 prompt）。
type autoPlanDispatch struct {
	Packages     []agent.WorkPackage
	Prompts      map[string]string
	Shards       map[string][]ReviewShardSpec
	KnownACs     []string
	CoderIDs     []agent.MemberID
	ReviewerIDs  []agent.MemberID
	ReviewAll    bool
	FinalVerdict bool
	PlanDigest   string
	SpecDigest   string
}

// maybeDispatchPlanFromAnalystStep 是只读无包 analyst 步骤完成后的自动派发入口，只在 Engine loop 内同步调用。
// 幂等：已有任何工作包（自动或外部）立即返回，不验证、不写 handoff、不发 feed；没有 plan.json 产物的普通
// analyst 步骤（例如只产出 questions.json/verdict.json）也直接返回，不改变旧行为。所有失败都转 needs-human
// 真实原因且零包零步骤，不半派发；成功只登记/入队，实际启动仍由既有调度器准入。
func (e *Engine) maybeDispatchPlanFromAnalystStep(st *RunState, step *Step) {
	if st == nil || step == nil || len(st.Packages) > 0 {
		return
	}
	sess := e.sessions[st.SessionID]
	if sess == nil {
		return
	}
	if step.WorkPackageID != "" || !step.ReadOnly || step.Status != StepDone || step.CancelRequested {
		return
	}
	// 双保险：步骤自身 RoleID 与冻结角色都必须是 analyst，不信任可被外部构造的 StepSpec 单字段。
	if step.RoleID != "analyst" || roleFrozenFor(sess, step.MemberID).RoleID != "analyst" {
		return
	}
	// I-1：本 run 已有其它业务 needs-human（不是本机制上次拒绝原文）时，不读 artifact/不校验/不写审计、零包零步。
	// canAdmit 只在 needs-human 时阻断自动 rework，并不阻断 initial 包写者；因此必须在这里就彻底不派。
	// 只有本机制自己的上次拒绝原文才允许同一 run 的有效重写继续尝试（见 PlanRejectedReason）。
	if autoPlanNeedsHumanBlocksDispatch(st) {
		return
	}
	// 仍有 pending blocking 问题时延迟派发：回答续步完成（并重新收集 artifact）后再校验/派发。
	if autoPlanHasPendingBlockingQuestion(st) {
		return
	}
	planRec, planBytes, err := e.latestAnalystArtifact(st, sess, "plan.json")
	if err != nil {
		e.rejectAutoPlan(st, step, "", "", err.Error())
		return
	}
	if planRec == nil {
		// 自动派发由 analyst 的 plan.json 产物显式 opt-in；没有 plan.json 的普通 analyst 步骤保持既有行为。
		return
	}
	planDigest := store.DigestBytes(planBytes)
	specRec, specBytes, err := e.latestAnalystArtifact(st, sess, "spec.md")
	if err != nil {
		e.rejectAutoPlan(st, step, planDigest, "", err.Error())
		return
	}
	if specRec == nil {
		e.rejectAutoPlan(st, step, planDigest, "",
			"plan.json 已由 analyst 收集，但未找到任何 analyst 已收集的 spec.md 权威产物；KnownACs 不能为空，拒绝自动派发")
		return
	}
	d, err := e.buildAutoPlanDispatch(sess, specBytes, planBytes)
	if err != nil {
		e.rejectAutoPlan(st, step, planDigest, store.DigestBytes(specBytes), err.Error())
		return
	}
	// 全部校验/分配/prompt 完成之后才写权威 handoff；写失败不派发、不改内存状态。
	if err := writeAuthorityHandoff(e.st.RunDir(st.ID), map[string][]byte{"spec.md": specBytes, "plan.json": planBytes}); err != nil {
		e.rejectAutoPlan(st, step, d.PlanDigest, d.SpecDigest, "写入权威 handoff（spec.md/plan.json）失败，未派发任何工作包: "+err.Error())
		return
	}
	// P7d 方案 A：在全部校验/分配完成、权威 handoff 写入后、registerPackages 前，为每个最终被分配的非只读
	// coder 写成员（去重，包序稳定）创建基于初始 st.BaseOID 的每成员 worktree/branch；失败时 helper 已清理本次
	// 成功创建的部分，返回真实原因（含遗留），此处零包零步骤直接拒绝，后续有效重试可再次创建。
	worktrees, createdWorktrees, werr := e.createAutoPlanMemberWorktrees(st, d.Packages)
	if werr != nil {
		e.rejectAutoPlan(st, step, d.PlanDigest, d.SpecDigest,
			"创建每成员 worktree 失败（未创建任何工作包/步骤；权威 handoff 已写入为残留）: "+werr.Error())
		return
	}
	// registerPackages 极端失败时回滚内存新增（包、步骤、调度队列、seq）；权威 handoff 残留可接受且重试写同字节。
	pkgSnap := make(map[string]*PackageState, len(st.Packages))
	for id, ps := range st.Packages {
		pkgSnap[id] = ps
	}
	pkgOrderSnap := append([]string(nil), st.PackageOrder...)
	stepSnap := make(map[string]*Step, len(st.Steps))
	for id, s := range st.Steps {
		stepSnap[id] = s
	}
	stepOrderSnap := append([]string(nil), st.StepOrder...)
	queueSnap := append([]*queuedJob(nil), e.queue...)
	seqSnap := e.seq
	if err := e.registerPackages(st, d.Packages, d.Shards, nil, worktrees, d.Prompts, false); err != nil {
		st.Packages = pkgSnap
		st.PackageOrder = pkgOrderSnap
		st.Steps = stepSnap
		st.StepOrder = stepOrderSnap
		e.queue = queueSnap
		e.seq = seqSnap
		// registerPackages 失败时本次新建的成员 worktree/branch 尚未执行任何工作包：best-effort 清理；
		// 清理失败不掩盖原 register 错误，只在 cause 后如实追加遗留。
		cause := "创建工作包失败（已回滚内存新增，无任何工作包/步骤；权威 handoff 若已写入仅为残留）: " + err.Error()
		if leftovers := cleanupAutoPlanMemberWorktrees(firstNonEmpty(st.Repo, e.repo), st.BaseOID, createdWorktrees); len(leftovers) > 0 {
			cause += "；清理本次新建成员 worktree/branch 遗留: " + strings.Join(leftovers, "；")
		}
		e.rejectAutoPlan(st, step, d.PlanDigest, d.SpecDigest, cause)
		return
	}
	for _, wp := range d.Packages {
		if ps := st.Packages[wp.ID]; ps != nil {
			ps.AutoReview = true
		}
	}
	// P7f opt-in：仅在自动 plan 成功登记全部包后一次性登记终验意图；失败路径在 registerPackages 前即返回，
	// 不会留下任何 FinalVerdict 半状态。Member/ACs 一并冻结，后续终验只读这些权威事实。
	if d.FinalVerdict {
		st.FinalVerdictRequested = true
		st.FinalVerdictMember = step.MemberID
		st.FinalVerdictACs = append([]string(nil), d.KnownACs...)
	} else {
		// 未 opt-in 的普通 auto plan 保持这些新字段全零（不写非零 Member/ACs，不改变旧状态字节/行为）。
		st.FinalVerdictRequested = false
		st.FinalVerdictMember = ""
		st.FinalVerdictACs = nil
	}
	// 同一 run 上一次无效 plan 的拒绝原因已被本次有效 plan 取代：只清理本机制自己的陈旧 needs-human。
	// I-1 屏障已保证走到这里的 needs-human 只能是本机制上次拒绝原文；这里再精确比对一次，
	// 若期间叠加了其它业务失败（Reason 不再等于 PlanRejectedReason）则保留 needs-human 交人。
	if st.NeedsHuman && st.PlanRejectedReason != "" && st.Reason == st.PlanRejectedReason {
		st.NeedsHuman = false
		st.Reason = ""
		st.PlanRejectedReason = ""
	}
	e.recordPlanDispatched(st, step, d)
}

// autoPlanNeedsHumanBlocksDispatch 报告 run 的 needs-human 是否来自其它业务原因（非本机制上次拒绝原文）。
// 只有“本机制自己的上次拒绝原文”（PlanRejectedReason 非空且与 st.Reason 完全相等）才允许同一 run 用新 plan 重试；
// 其它 needs-human（如 questions.json 无效/步骤失败/人工操作留下的原因）必须直接停止自动派发。
func autoPlanNeedsHumanBlocksDispatch(st *RunState) bool {
	if !st.NeedsHuman {
		return false
	}
	return !(st.PlanRejectedReason != "" && st.Reason == st.PlanRejectedReason)
}

// autoPlanHasPendingBlockingQuestion 判断当前 run 是否仍有 pending 的阻塞问题（非阻塞 pending 不阻止派发）。
func autoPlanHasPendingBlockingQuestion(st *RunState) bool {
	for _, q := range st.Questions {
		if q.Status != questionPending {
			continue
		}
		if q.Blocking || questionsBlocking(q.Questions) {
			return true
		}
	}
	return false
}

// latestAnalystArtifact 从最近（StepOrder 逆序）的 analyst 只读已完结无包步骤的 ArtifactRecord 中找指定产物，
// 只在 ArtifactRecord.Path 指向的权威副本上读取，并强制校验 SHA256==store.DigestBytes(bytes)。
// 找不到返回 (nil, nil, nil)；读取失败/SHA 不一致/StepID 不匹配返回真实错误（调用方转 needs-human）。
func (e *Engine) latestAnalystArtifact(st *RunState, sess *SessionState, name string) (*ArtifactRecord, []byte, error) {
	for i := len(st.StepOrder) - 1; i >= 0; i-- {
		s := st.Steps[st.StepOrder[i]]
		if s == nil || s.WorkPackageID != "" || !s.ReadOnly || s.Status != StepDone {
			continue
		}
		if s.RoleID != "analyst" || roleFrozenFor(sess, s.MemberID).RoleID != "analyst" {
			continue
		}
		for j := len(s.Artifacts) - 1; j >= 0; j-- {
			rec := s.Artifacts[j]
			if rec.Name != name {
				continue
			}
			if rec.StepID != "" && rec.StepID != s.ID {
				return nil, nil, fmt.Errorf("analyst 产物 %s 的 ArtifactRecord.StepID=%s 不属于步骤 %s，拒绝读取", name, rec.StepID, s.ID)
			}
			if rec.Path == "" || rec.SHA256 == "" {
				return nil, nil, fmt.Errorf("analyst 产物 %s 的 ArtifactRecord 缺少权威 Path/SHA256，拒绝读取", name)
			}
			b, err := os.ReadFile(rec.Path)
			if err != nil {
				return nil, nil, fmt.Errorf("读取 analyst 权威产物 %s 失败: %w", name, err)
			}
			if got := store.DigestBytes(b); got != rec.SHA256 {
				return nil, nil, fmt.Errorf("analyst 产物 %s 的 SHA256 与 ArtifactRecord 不一致（记录 %s，实际 %s），拒绝使用被篡改或漂移的权威副本", name, rec.SHA256, got)
			}
			r := rec
			return &r, b, nil
		}
	}
	return nil, nil, nil
}

// buildAutoPlanDispatch 只读校验并构造派发计划：KnownACs 来自 spec.md（非空才可用）、CoderMemberIDs 来自冻结
// 非只读 coder、reviewerIDs 来自冻结只读 reviewer；ValidatePlan 后用额外硬校验收紧包 ID/空 AC/owns 重叠/
// 全节点环，并在最终 assignee 分配后检查同成员多包必须 depends 形成先后链（不同成员独立包允许）。任何错误
// 都发生在改内存状态前。
func (e *Engine) buildAutoPlanDispatch(sess *SessionState, specBytes, planBytes []byte) (*autoPlanDispatch, error) {
	spans, err := verdict.IndexSpecACs(specBytes)
	if err != nil {
		return nil, fmt.Errorf("spec.md 验收标准解析失败: %w", err)
	}
	if len(spans) == 0 {
		return nil, errors.New("spec.md 未按「## 验收标准」下的「### AC-n」定义任何 AC；拒绝用空 KnownACs 跳过 AC 校验")
	}
	knownACs := make([]string, 0, len(spans))
	for _, sp := range spans {
		knownACs = append(knownACs, sp.ID)
	}
	coderIDs, err := autoPlanCoderIDs(sess)
	if err != nil {
		return nil, err
	}
	reviewerIDs, err := autoPlanReviewerIDs(sess)
	if err != nil {
		return nil, err
	}
	coderIDStrings := make([]string, 0, len(coderIDs))
	for _, id := range coderIDs {
		coderIDStrings = append(coderIDStrings, string(id))
	}
	plan, err := verdict.ValidatePlan(planBytes, verdict.PlanOptions{KnownACs: knownACs, CoderMemberIDs: coderIDStrings})
	if err != nil {
		return nil, fmt.Errorf("plan.json 校验失败: %w", err)
	}
	// 先按包索引/显式 assignee 完成最终分配，再做同成员依赖链校验，避免空 assignee 轮转后的同成员漏检。
	pkgs := assignAutoPackages(plan, coderIDs)
	if err := validateAutoPlan(plan, pkgs, coderIDs); err != nil {
		return nil, err
	}
	shards := buildAutoReviewShards(sess, pkgs, reviewerIDs, plan.ReviewAll)
	prompts := make(map[string]string, len(pkgs))
	for _, wp := range pkgs {
		prompts[wp.ID] = buildPackagePrompt(sess, wp, agent.MemberID(wp.Assignee))
	}
	return &autoPlanDispatch{
		Packages: pkgs, Prompts: prompts, Shards: shards, KnownACs: knownACs,
		CoderIDs: coderIDs, ReviewerIDs: reviewerIDs, ReviewAll: plan.ReviewAll,
		FinalVerdict: plan.FinalVerdict,
		PlanDigest:   store.DigestBytes(planBytes), SpecDigest: store.DigestBytes(specBytes),
	}, nil
}

// autoPlanCoderIDs 按冻结规则顺序收集可用的非只读 coder 成员（enabled、RoleID=coder、Sandbox!=read-only、
// 绑定存在且成员 ID 有效）。空列表必须拒绝：ValidatePlan 在空 CoderMemberIDs 时会退化接受任意 "coder.*"。
func autoPlanCoderIDs(sess *SessionState) ([]agent.MemberID, error) {
	if sess == nil {
		return nil, errors.New("冻结会话缺失，无法确定 coder 成员")
	}
	seen := make(map[agent.MemberID]bool)
	ids := make([]agent.MemberID, 0)
	for _, r := range sess.FrozenRules.Roles {
		if r.Disabled || r.RoleID != "coder" || r.Member == "" || r.Sandbox == "read-only" {
			continue
		}
		mb, ok := sess.Bindings[string(r.Member)]
		if !ok || mb.MemberID == "" || seen[r.Member] {
			continue
		}
		seen[r.Member] = true
		ids = append(ids, r.Member)
	}
	if len(ids) == 0 {
		return nil, errors.New("冻结会话没有可用 coder 成员（需 enabled、RoleID=coder、非只读 Sandbox 且存在冻结绑定）；拒绝自动派发")
	}
	return ids, nil
}

// autoPlanReviewerIDs 按冻结规则顺序收集可用的只读 reviewer 成员（enabled、RoleID=reviewer、Sandbox=read-only、
// 绑定存在且成员 ID 有效）。启用中的 reviewer 若不是 read-only 直接暴露真实沙箱并拒绝，不跳过它选别人掩盖。
func autoPlanReviewerIDs(sess *SessionState) ([]agent.MemberID, error) {
	if sess == nil {
		return nil, errors.New("冻结会话缺失，无法确定 reviewer 成员")
	}
	seen := make(map[agent.MemberID]bool)
	ids := make([]agent.MemberID, 0)
	for _, r := range sess.FrozenRules.Roles {
		if r.Disabled || r.RoleID != "reviewer" || r.Member == "" {
			continue
		}
		if r.Sandbox != "read-only" {
			return nil, fmt.Errorf("冻结 reviewer 成员 %s 的 Sandbox=%q 不是 read-only，拒绝自动派发（不选其它成员掩盖）", r.Member, r.Sandbox)
		}
		mb, ok := sess.Bindings[string(r.Member)]
		if !ok || mb.MemberID == "" || seen[r.Member] {
			continue
		}
		seen[r.Member] = true
		ids = append(ids, r.Member)
	}
	if len(ids) == 0 {
		return nil, errors.New("冻结会话没有可用 reviewer 成员（需 enabled、RoleID=reviewer、read-only 且存在冻结绑定）；拒绝自动派发")
	}
	return ids, nil
}

// validateAutoPlan 是 verdict.ValidatePlan 之外 P7 自动路径必须补的硬校验：包 ID 白名单、每包 AC 非空、
// 跨包 owns 规范化后相等或父子前缀包含、全节点依赖环；P7d 每成员 worktree 后的依赖约束为：对最终 Assignee
// 相同的多个包，按包序后者必须（传递）依赖所有同成员前序包（否则同成员 worktree 候选叠加会越界）；不同成员
// 独立包无需 depends（各自 worktree 从初始 base 分叉、owns 已强制不相交）。
func validateAutoPlan(plan *agent.Plan, pkgs []agent.WorkPackage, coderIDs []agent.MemberID) error {
	if plan == nil || len(plan.Packages) == 0 {
		return errors.New("plan 至少包含一个工作包")
	}
	coderSet := make(map[string]bool, len(coderIDs))
	for _, id := range coderIDs {
		coderSet[string(id)] = true
	}
	seenIDFold := make(map[string]string, len(plan.Packages))
	for _, wp := range plan.Packages {
		if !autoPlanPackageIDPattern.MatchString(wp.ID) {
			return fmt.Errorf("工作包 ID %q 不合法：只允许 ^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$（禁路径分隔符/空白/控制字符）", wp.ID)
		}
		foldedID := strings.ToLower(wp.ID)
		if prev, dup := seenIDFold[foldedID]; dup {
			return fmt.Errorf("工作包 ID %q 与 %q 仅大小写不同（大小写不敏感文件系统会撞 pending/卡片/步骤名），拒绝自动派发", wp.ID, prev)
		}
		seenIDFold[foldedID] = wp.ID
		if len(wp.ACs) == 0 {
			return fmt.Errorf("工作包 %s 的 AC 列表为空：每个工作包至少声明一个属于 spec.md KnownACs 的 AC", wp.ID)
		}
		for _, ac := range wp.ACs {
			if strings.TrimSpace(ac) == "" {
				return fmt.Errorf("工作包 %s 的 AC 列表含空值", wp.ID)
			}
		}
		if wp.Assignee != "" && !coderSet[wp.Assignee] {
			return fmt.Errorf("工作包 %s 的显式 assignee %q 不是冻结会话中可用的非只读 coder 成员", wp.ID, wp.Assignee)
		}
	}
	for i := 0; i < len(plan.Packages); i++ {
		for j := i + 1; j < len(plan.Packages); j++ {
			a, b := plan.Packages[i], plan.Packages[j]
			for _, oa := range a.Owns {
				for _, ob := range b.Owns {
					if hit, why := autoPlanOwnsOverlap(oa, ob); hit {
						return fmt.Errorf("工作包 %s 与 %s 的 owns 重叠/前缀包含（%q 与 %q：%s），拒绝自动派发；不静默串行化重叠写域", a.ID, b.ID, oa, ob, why)
					}
				}
			}
		}
	}
	if cyc := findAutoPlanCycle(plan); len(cyc) > 0 {
		return fmt.Errorf("依赖存在环: %s", strings.Join(cyc, " -> "))
	}
	deps := make(map[string][]string, len(plan.Packages))
	for _, wp := range plan.Packages {
		deps[wp.ID] = wp.Depends
	}
	if len(pkgs) != len(plan.Packages) {
		return fmt.Errorf("工作包分配结果数量 %d 与 plan 包数量 %d 不一致", len(pkgs), len(plan.Packages))
	}
	seenByMember := make(map[string][]string, len(coderIDs))
	for _, wp := range pkgs {
		if wp.Assignee == "" || !coderSet[wp.Assignee] {
			return fmt.Errorf("工作包 %s 的最终 assignee %q 不是冻结会话中可用的非只读 coder 成员", wp.ID, wp.Assignee)
		}
		prevs := seenByMember[wp.Assignee]
		if len(prevs) > 0 {
			reach := autoPlanTransitiveDeps(deps, wp.ID)
			for _, prev := range prevs {
				if !reach[prev] {
					return fmt.Errorf("每成员 worktree 下同一成员 %s 的多个工作包必须按 depends 形成先后链：工作包 %s 未（传递）依赖同成员前序工作包 %s；请为同成员包补充 depends 链，或将独立包分配给不同成员/拆分多次 plan", wp.Assignee, wp.ID, prev)
				}
			}
		}
		seenByMember[wp.Assignee] = append(seenByMember[wp.Assignee], wp.ID)
	}
	return nil
}

// autoPlanOwnsOverlap 判断两条仓库相对 owns 规范化后是否相等或存在目录父子前缀包含（a 与 a/b）。
// 比较统一按大小写折叠（Windows 默认文件系统与 macOS 默认卷不区分大小写），避免 src/A 与 src/a 绕过重叠检查。
func autoPlanOwnsOverlap(a, b string) (bool, string) {
	na, nb := NormalizeScopePath(a), NormalizeScopePath(b)
	fa, fb := strings.ToLower(na), strings.ToLower(nb)
	switch {
	case fa == fb:
		if na == nb {
			return true, "规范化后相等"
		}
		return true, fmt.Sprintf("%q 与 %q 仅大小写不同（大小写不敏感文件系统视为同一路径）", na, nb)
	case strings.HasPrefix(fa, fb+"/"):
		return true, fmt.Sprintf("%q 是 %q 的父目录（大小写不敏感比较）", nb, na)
	case strings.HasPrefix(fb, fa+"/"):
		return true, fmt.Sprintf("%q 是 %q 的父目录（大小写不敏感比较）", na, nb)
	}
	return false, ""
}

// findAutoPlanCycle 对全部节点做 DFS（ValidatePlan 只从 packages[0] 单点出发，漏掉不可达子图的环）。
func findAutoPlanCycle(plan *agent.Plan) []string {
	deps := make(map[string][]string, len(plan.Packages))
	order := make([]string, 0, len(plan.Packages))
	for _, wp := range plan.Packages {
		deps[wp.ID] = wp.Depends
		order = append(order, wp.ID)
	}
	state := make(map[string]int, len(order)) // 0=未访问 1=在栈 2=完成
	stack := make([]string, 0, len(order))
	var dfs func(string) []string
	dfs = func(u string) []string {
		state[u] = 1
		stack = append(stack, u)
		for _, v := range deps[u] {
			if _, ok := deps[v]; !ok {
				continue // 不存在的依赖已由 ValidatePlan 拒绝
			}
			if state[v] == 1 {
				idx := 0
				for i, s := range stack {
					if s == v {
						idx = i
						break
					}
				}
				cyc := append([]string(nil), stack[idx:]...)
				return append(cyc, v)
			}
			if state[v] == 0 {
				if c := dfs(v); c != nil {
					return c
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[u] = 2
		return nil
	}
	for _, id := range order {
		if state[id] == 0 {
			if c := dfs(id); c != nil {
				return c
			}
		}
	}
	return nil
}

// autoPlanTransitiveDeps 返回 start 的依赖闭包（不含 start 本身）；调用前 ValidatePlan/全节点 DFS 已保证无环。
func autoPlanTransitiveDeps(deps map[string][]string, start string) map[string]bool {
	seen := make(map[string]bool)
	var visit func(string)
	visit = func(u string) {
		for _, v := range deps[u] {
			if seen[v] {
				continue
			}
			seen[v] = true
			visit(v)
		}
	}
	visit(start)
	return seen
}

// assignAutoPackages 按 plan 包序确定性分配 assignee：显式 assignee 保留（ValidatePlan 已校验属于冻结 coder），
// 空 assignee 按包索引对冻结 coder 列表轮转。返回副本，不改写 plan.json 原件。
func assignAutoPackages(plan *agent.Plan, coderIDs []agent.MemberID) []agent.WorkPackage {
	out := make([]agent.WorkPackage, len(plan.Packages))
	for i, wp := range plan.Packages {
		if wp.Assignee == "" {
			wp.Assignee = string(coderIDs[i%len(coderIDs)])
		}
		wp.Owns = append([]string(nil), wp.Owns...)
		wp.Depends = append([]string(nil), wp.Depends...)
		wp.ACs = append([]string(nil), wp.ACs...)
		out[i] = wp
	}
	return out
}

// autoPlanWriterMembers 按最终包序返回去重后的写成员（只含最终 Assignee 非空的包）；同成员多包共享其
// member worktree，因此每个成员只创建/清理一次。
func autoPlanWriterMembers(pkgs []agent.WorkPackage) []agent.MemberID {
	seen := make(map[agent.MemberID]bool, len(pkgs))
	out := make([]agent.MemberID, 0, len(pkgs))
	for _, wp := range pkgs {
		m := agent.MemberID(wp.Assignee)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	return out
}

// createAutoPlanMemberWorktrees 在 plan 校验/分配完成、权威 handoff 写入后、registerPackages 前，为每个最终
// 被分配的非只读 coder 写成员（去重）创建基于初始 st.BaseOID 的 member worktree（coagents/<run>/<member> 分支、
// <repo>/.coagents/worktrees/<run>/<member> 路径），返回 pkgID→worktree path 与本次成功创建记录。
// 每个成员使用独立 30s 调用 ctx（NewManager 亦独立 30s），前/慢成员不耗尽后续成员预算；CreateMemberWorktreeAt
// 自身负责单次部分失败回滚。任一步失败：已成功创建的 member worktree+branch 用 fresh ctx 做 best-effort 清理
// （CleanupWorktree allowDiscard=true + 精确 DeleteMemberBranch；创建前已存在的分支/路径绝不触碰），
// 清理失败仅追加说明、绝不掩盖原始错误；成功清理后同 run 有效重试可再次创建。
func (e *Engine) createAutoPlanMemberWorktrees(st *RunState, pkgs []agent.WorkPackage) (map[string]string, []autoPlanCreatedWorktree, error) {
	repo := firstNonEmpty(st.Repo, e.repo)
	if strings.TrimSpace(repo) == "" {
		return nil, nil, errors.New("缺少仓库路径，无法创建每成员 worktree")
	}
	members := autoPlanWriterMembers(pkgs)
	if len(members) == 0 {
		return nil, nil, errors.New("自动派发包没有可创建 worktree 的写成员（最终 assignee 为空）")
	}
	setupCtx, cancelSetup := context.WithTimeout(context.Background(), autoPlanWorktreeTimeout)
	wm, err := worktree.NewManager(setupCtx, repo, st.ID, st.BaseOID)
	cancelSetup()
	if err != nil {
		return nil, nil, fmt.Errorf("初始化每成员 worktree 管理器失败（mission/base 上下文）: %w", err)
	}
	created := make([]autoPlanCreatedWorktree, 0, len(members))
	var createErr error
	for _, member := range members {
		// 每成员 fresh 30s ctx：慢/先前成员的 git 耗时不会让后成员只剩残余预算。
		wt, cerr := func() (worktree.MemberWorktree, error) {
			memberCtx, cancelMember := context.WithTimeout(context.Background(), autoPlanWorktreeTimeout)
			defer cancelMember()
			branch, berr := worktree.MemberBranch(st.ID, string(member))
			if berr != nil {
				return worktree.MemberWorktree{}, fmt.Errorf("成员 %s 的 worktree 分支名不合法: %w", member, berr)
			}
			// 创建前先精确检查分支是否已存在：已存在则直接拒绝，不调用 Create、不进入待清理列表 → 绝不删除既有分支。
			existed, xerr := worktree.MemberBranchExists(memberCtx, repo, branch)
			if xerr != nil {
				return worktree.MemberWorktree{}, fmt.Errorf("检查成员 %s 分支是否已存在失败: %w", member, xerr)
			}
			if existed {
				return worktree.MemberWorktree{}, fmt.Errorf("创建成员 %s 的 worktree/分支失败: 成员分支已存在（拒绝重名）: %s", member, branch)
			}
			createdWt, createErr := wm.CreateMemberWorktreeAt(memberCtx, string(member), st.BaseOID)
			if createErr != nil {
				return worktree.MemberWorktree{}, fmt.Errorf("创建成员 %s 的 worktree/分支失败: %w", member, createErr)
			}
			return createdWt, nil
		}()
		if cerr != nil {
			createErr = cerr
			break
		}
		// 只有 CreateMemberWorktreeAt 成功返回的 path/branch 才进入本次新建记录；清理只遍历该列表。
		created = append(created, autoPlanCreatedWorktree{MemberID: member, Branch: wt.Branch, Path: wt.Path})
	}
	if createErr != nil {
		leftovers := cleanupAutoPlanMemberWorktrees(repo, st.BaseOID, created)
		if len(leftovers) > 0 {
			return nil, nil, fmt.Errorf("%w；清理本次新建成员 worktree/branch 遗留: %s", createErr, strings.Join(leftovers, "；"))
		}
		return nil, nil, createErr
	}
	byMember := make(map[agent.MemberID]string, len(created))
	for _, c := range created {
		byMember[c.MemberID] = c.Path
	}
	paths := make(map[string]string, len(pkgs))
	for _, wp := range pkgs {
		p := byMember[agent.MemberID(wp.Assignee)]
		if p == "" {
			err := fmt.Errorf("内部错误：工作包 %s 的写成员 %s 没有本次创建的 member worktree", wp.ID, wp.Assignee)
			if leftovers := cleanupAutoPlanMemberWorktrees(repo, st.BaseOID, created); len(leftovers) > 0 {
				err = fmt.Errorf("%w；清理本次新建成员 worktree/branch 遗留: %s", err, strings.Join(leftovers, "；"))
			}
			return nil, nil, err
		}
		paths[wp.ID] = p
	}
	return paths, created, nil
}

// cleanupAutoPlanMemberWorktrees 逆序 best-effort 清理本次成功创建的 member worktree 与其精确分支：
// 先 CleanupWorktree(keepRef=初始 base, allowDiscard=true)，再 DeleteMemberBranch（只接受本次 created 列表中的
// coagents/<run>/<member>）。返回真实遗留描述；清理失败不影响/不覆盖调用方原错误。
func cleanupAutoPlanMemberWorktrees(repo, baseOID string, created []autoPlanCreatedWorktree) []string {
	if len(created) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), autoPlanWorktreeCleanupTimeout)
	defer cancel()
	var leftovers []string
	for i := len(created) - 1; i >= 0; i-- {
		c := created[i]
		if c.Path != "" {
			if err := autoPlanCleanupWorktree(ctx, repo, c.Path, baseOID, true); err != nil {
				leftovers = append(leftovers, fmt.Sprintf("成员 %s worktree %s: %v", c.MemberID, c.Path, err))
			}
		}
		if c.Branch != "" {
			if err := autoPlanDeleteMemberBranch(ctx, repo, c.Branch); err != nil {
				leftovers = append(leftovers, fmt.Sprintf("成员 %s branch %s: %v", c.MemberID, c.Branch, err))
			}
		}
	}
	return leftovers
}

// buildAutoReviewShards 为每个自动派发包构造只读审阅分片。默认（reviewAll=false）每包恰好 1 个分片：
// ShardID=<pkgID>-sh1、Member 按包索引对 reviewer 列表轮转、RequiredAC=包 ACs 的独立副本、Sandbox=read-only、
// RoleID 取冻结 reviewer 角色。reviewAll=true 时每包为每个可用 reviewer 各建一个分片（<pkgID>-sh1..shN，
// RequiredAC 均为该包全部 ACs 的独立副本，Option A 全量冗余复审）；顺序跟随冻结 reviewer 列表，所有分片都须
// 经既有 ReviewGate 通过才可自动 gated pass/pending。RunID/Artifact/Base/RuleDigest 留空，由后续 ReviewGate
// 按真实候选/审计基点/规则摘要补齐；均不设置 AllowReassign。
func buildAutoReviewShards(sess *SessionState, pkgs []agent.WorkPackage, reviewerIDs []agent.MemberID, reviewAll bool) map[string][]ReviewShardSpec {
	out := make(map[string][]ReviewShardSpec, len(pkgs))
	for i, wp := range pkgs {
		if reviewAll {
			specs := make([]ReviewShardSpec, 0, len(reviewerIDs))
			for j, member := range reviewerIDs {
				specs = append(specs, ReviewShardSpec{
					ShardID:    fmt.Sprintf("%s-sh%d", wp.ID, j+1),
					Member:     member,
					RequiredAC: append([]string(nil), wp.ACs...),
					RoleID:     roleFrozenFor(sess, member).RoleID,
					Sandbox:    agent.SandboxPolicy("read-only"),
				})
			}
			out[wp.ID] = specs
			continue
		}
		member := reviewerIDs[i%len(reviewerIDs)]
		out[wp.ID] = []ReviewShardSpec{{
			ShardID:    wp.ID + "-sh1",
			Member:     member,
			RequiredAC: append([]string(nil), wp.ACs...),
			RoleID:     roleFrozenFor(sess, member).RoleID,
			Sandbox:    agent.SandboxPolicy("read-only"),
		}}
	}
	return out
}

// buildPackagePrompt 用真实工作包/冻结成员/实例构造包执行 prompt：明确 owns 写入范围、权威 handoff 路径、
// 成员 outbox 路径与团队事实名册；不写推断的模型/在线状态/测试结果，不声称依赖已合并（只说启动时已发布）。
func buildPackagePrompt(sess *SessionState, wp agent.WorkPackage, assignee agent.MemberID) string {
	roleID := roleFrozenFor(sess, assignee).RoleID
	var b strings.Builder
	fmt.Fprintf(&b, "你是工作包 %s 的执行成员 %s（角色 %s）。\n\n", wp.ID, assignee, roleID)
	b.WriteString("【工作包】\n")
	fmt.Fprintf(&b, "ID: %s\nGoal: %s\n", wp.ID, wp.Goal)
	b.WriteString("Owns（只允许修改这些仓库相对路径）:\n")
	for _, o := range wp.Owns {
		fmt.Fprintf(&b, "- %s\n", o)
	}
	b.WriteString("ACs（验收标准 ID；判定口径以 spec.md「## 验收标准」为准）:\n")
	for _, ac := range wp.ACs {
		fmt.Fprintf(&b, "- %s\n", ac)
	}
	if len(wp.Depends) == 0 {
		b.WriteString("Depends: （无）\n")
	} else {
		fmt.Fprintf(&b, "Depends（启动时依赖已发布；依赖包未进入 published 前本步骤不会被准入）: %s\n", strings.Join(wp.Depends, ", "))
	}
	b.WriteString("\n【权威输入】\n")
	b.WriteString("- 本次 worktree 的 .coagents/handoff/spec.md 与 .coagents/handoff/plan.json 是 Engine 校验后写入的权威原件，只读；不要修改。\n")
	b.WriteString("- AC 判定口径以 spec.md「## 验收标准」为准。\n")
	b.WriteString("\n【范围】\n")
	b.WriteString("- 只修改上面 owns 内的路径；不得修改其它工作包的 owns、非目标文件或 .coagents/handoff。\n")
	b.WriteString("- 不伪造测试结果；未验证或失败如实写入报告。\n")
	b.WriteString("\n【交付】\n")
	fmt.Fprintf(&b, "- 在当前 worktree 的当前分支提交变更；commit message 必须包含工作包 ID（%s）。\n", wp.ID)
	allowedOutbox := autoPlanOutboxAllowedPaths(sess, assignee)
	reportPath := ""
	for _, p := range allowedOutbox {
		if strings.HasSuffix(p, "/report.md") {
			reportPath = p
			break
		}
	}
	if reportPath == "" && len(allowedOutbox) > 0 {
		reportPath = allowedOutbox[0]
	}
	if reportPath != "" {
		fmt.Fprintf(&b, "- 把变更与验证摘要写到 %s（当前 worktree 下的成员 outbox 相对路径）；角色 outbox 白名单仅允许：%s；写到白名单外的 outbox 文件或其它成员目录会被拒绝。\n",
			reportPath, strings.Join(allowedOutbox, "、"))
	} else {
		b.WriteString("- 当前角色 outbox 白名单为空：不要把摘要写到成员 outbox；只提交 owns 内变更。\n")
	}
	b.WriteString("\n【团队（冻结启用成员与实例名册；仅事实）】\n")
	b.WriteString(buildAutoPlanTeamRoster(sess))
	b.WriteString(dshWriterCommitGuidance(sess, assignee))
	return b.String()
}

// autoPlanOutboxAllowedPaths 从冻结角色 owns（与 fillRoleStepSpec/outboxOwnsFor 同源）生成该成员真实可写的
// outbox 白名单文件路径列表（当前 worktree 相对路径），供包 prompt 如实告知成员，而不是硬编码 report.md。
func autoPlanOutboxAllowedPaths(sess *SessionState, member agent.MemberID) []string {
	seen := make(map[string]bool)
	paths := make([]string, 0, 1)
	for _, own := range outboxOwnsFor(sess, member) {
		clean := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(own), "\\", "/"), "outbox/")
		clean = strings.TrimSpace(clean)
		if clean == "" || clean == "." || seen[clean] {
			continue
		}
		seen[clean] = true
		paths = append(paths, ".coagents/outbox/"+string(member)+"/"+clean)
	}
	return paths
}

// buildAutoPlanTeamRoster 只列冻结规则中 enabled 的成员与真实实例/AgentID（缺失则只列成员），不编造在线或模型状态。
func buildAutoPlanTeamRoster(sess *SessionState) string {
	order := make([]string, 0)
	members := make(map[string][]string)
	for _, r := range sess.FrozenRules.Roles {
		if r.Disabled || r.Member == "" {
			continue
		}
		agentID := r.AgentID
		if agentID == "" {
			agentID = sess.Bindings[string(r.Member)].AgentID
		}
		entry := string(r.Member)
		if agentID != "" {
			entry += "（实例 " + agentID + "）"
		}
		if _, ok := members[r.RoleID]; !ok {
			order = append(order, r.RoleID)
		}
		members[r.RoleID] = append(members[r.RoleID], entry)
	}
	var b strings.Builder
	if len(order) == 0 {
		b.WriteString("- （冻结规则未包含启用成员）\n")
		return b.String()
	}
	for _, roleID := range order {
		fmt.Fprintf(&b, "- %s: %s\n", roleID, strings.Join(members[roleID], "、"))
	}
	return b.String()
}

// autoPlanDispatchedData 是 plan.dispatched 审计事件的 Data 载荷（确定性键/顺序，不含时间或随机数）。
type autoPlanDispatchedData struct {
	PlanDigest        string   `json:"planDigest"`
	SpecDigest        string   `json:"specDigest"`
	KnownACs          []string `json:"knownAcs"`
	FinalVerdict      bool     `json:"finalVerdict,omitempty"`
	CoderMemberIDs    []string `json:"coderMemberIds"`
	ReviewerMemberIDs []string `json:"reviewerMemberIds"`
	PkgIDs            []string `json:"pkgIds"`
	Assignees         []string `json:"assignees"`
	Reviewers         []string `json:"reviewers"`
	ShardIDs          []string `json:"shardIds"`
}

// recordPlanDispatched 写 plan.dispatched 审计事件与确定性 system feed；此时包/步骤已成功登记，
// 审计或 feed 失败不能把已生效的派发改成 needs-human（appendFeedMessage 自身会写 feed.failed 并计数）。
func (e *Engine) recordPlanDispatched(st *RunState, step *Step, d *autoPlanDispatch) {
	pkgIDs := make([]string, 0, len(d.Packages))
	assignees := make([]string, 0, len(d.Packages))
	shardCap := len(d.Packages)
	if d.ReviewAll {
		shardCap = len(d.Packages) * len(d.ReviewerIDs)
	}
	reviewers := make([]string, 0, shardCap)
	shardIDs := make([]string, 0, shardCap)
	details := make([]string, 0, len(d.Packages))
	for _, wp := range d.Packages {
		shardDetails := make([]string, 0, len(d.Shards[wp.ID]))
		if specs := d.Shards[wp.ID]; len(specs) > 0 {
			for _, sh := range specs {
				reviewers = append(reviewers, string(sh.Member))
				shardIDs = append(shardIDs, sh.ShardID)
				shardDetails = append(shardDetails, fmt.Sprintf("%s→%s", sh.ShardID, sh.Member))
			}
		} else {
			reviewers = append(reviewers, "")
			shardIDs = append(shardIDs, "")
		}
		pkgIDs = append(pkgIDs, wp.ID)
		assignees = append(assignees, wp.Assignee)
		details = append(details, fmt.Sprintf("%s→%s（审阅分片 %s）", wp.ID, wp.Assignee, strings.Join(shardDetails, "、")))
	}
	coderStrs := make([]string, 0, len(d.CoderIDs))
	for _, id := range d.CoderIDs {
		coderStrs = append(coderStrs, string(id))
	}
	reviewerStrs := make([]string, 0, len(d.ReviewerIDs))
	for _, id := range d.ReviewerIDs {
		reviewerStrs = append(reviewerStrs, string(id))
	}
	shardPolicy := "每个包 1 个只读审阅分片"
	if d.ReviewAll {
		shardPolicy = fmt.Sprintf("reviewAll=true：每个包为全部 %d 个可用 reviewer 各建 1 个覆盖该包全部 AC 的只读冗余分片，所有分片均须通过", len(d.ReviewerIDs))
	}
	finalVerdictFact := ""
	if d.FinalVerdict {
		finalVerdictFact = "；已 opt-in 自动 analyst 终验（全部工作包 published 后自动排队一个只读终验步）"
	}
	body := fmt.Sprintf("已从 analyst 步骤 %s 的权威 handoff（spec.md + plan.json）自动派发 %d 个工作包（每成员独立 worktree，同成员多包共享其 worktree；%s，AutoReview=true；审阅尚未执行%s）：%s。不同成员独立包可无 depends，但调度仍受既有成员/写域/读域/依赖规则约束，不保证并行（不夸大并行能力）。",
		step.ID, len(d.Packages), shardPolicy, finalVerdictFact, strings.Join(details, "、"))
	rec, _ := e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "plan.dispatched", StepID: step.ID, MemberID: string(step.MemberID), Body: body,
		Data: mustJSON(autoPlanDispatchedData{
			PlanDigest: d.PlanDigest, SpecDigest: d.SpecDigest,
			KnownACs: append([]string(nil), d.KnownACs...), FinalVerdict: d.FinalVerdict,
			CoderMemberIDs: coderStrs, ReviewerMemberIDs: reviewerStrs,
			PkgIDs: pkgIDs, Assignees: assignees, Reviewers: reviewers, ShardIDs: shardIDs,
		}),
	})
	refs := feedRefs(step.ID, feedEventRef(rec.Seq), "detail:"+st.ID)
	m := FeedProjector{}.System(st.ID, "plan-dispatched", body, refs)
	m = feedMessageWithID(m, "feed-system-plan-dispatched-"+st.ID+"-"+autoPlanShortDigest(d.PlanDigest))
	_ = e.appendFeedMessage(st, m, string(step.MemberID))
}

// rejectAutoPlan 记录自动派发拒绝：真实原因写入 st.NeedsHuman/Reason、plan.rejected 审计事件与确定性 system feed；
// 不创建包/步骤（调用方保证拒绝前未改业务状态；校验/写 handoff 前拒绝时 root 未写，handoff 写后 register 失败时
// root 可能残留但不被冒认）。
// I-2：只有在当前 run 原本非 needs-human、或此前正是本机制自己的拒绝原文时，本机制才拥有/覆盖 st.Reason
// 并把本次原因登记为 PlanRejectedReason；若此前已有其它业务 needs-human，保留原 st.Reason（追加本次说明）、
// 不把混合原因登记为 PlanRejectedReason（置空），确保后续有效重试不会误清其它业务失败。
func (e *Engine) rejectAutoPlan(st *RunState, step *Step, planDigest, specDigest, cause string) {
	reason := planRejectedReasonPrefix + cause
	selfOwned := !st.NeedsHuman || (st.PlanRejectedReason != "" && st.Reason == st.PlanRejectedReason)
	if selfOwned {
		st.Reason = reason
		st.PlanRejectedReason = reason
	} else {
		st.PlanRejectedReason = ""
		if st.Reason == "" {
			st.Reason = reason
		} else {
			st.Reason = st.Reason + "；" + reason
		}
	}
	st.NeedsHuman = true
	data := map[string]any{"reason": cause}
	if planDigest != "" {
		data["planDigest"] = planDigest
	}
	if specDigest != "" {
		data["specDigest"] = specDigest
	}
	eventBody := reason
	body := "自动派发工作包被拒绝（未创建任何工作包或步骤）：" + cause
	if !selfOwned {
		data["priorNeedsHumanPreserved"] = true
		eventBody = reason + "（此前已有其它 needs-human 原因，原 st.Reason 已保留）"
		body += "（此前已有其它 needs-human 原因，原 st.Reason 已保留）"
	}
	rec, _ := e.st.AppendEvent(st.ID, store.EventRecord{
		Kind: "plan.rejected", StepID: step.ID, MemberID: string(step.MemberID), Body: eventBody, Data: mustJSON(data),
	})
	refs := feedRefs(step.ID, feedEventRef(rec.Seq), "detail:"+st.ID)
	m := FeedProjector{}.System(st.ID, "plan-rejected", body, refs)
	m = feedMessageWithID(m, "feed-system-plan-rejected-"+st.ID+"-"+feedFactHash(step.ID, planDigest, cause))
	_ = e.appendFeedMessage(st, m, string(step.MemberID))
}

func autoPlanShortDigest(digest string) string {
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}
