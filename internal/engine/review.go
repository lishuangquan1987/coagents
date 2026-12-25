package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"coagents/internal/agent"
	"coagents/internal/verdict"
)

// OID 是 Git 提交等具体对象的标识；内容相同但提交对象不同仍是不同 OID。
type OID string

// Coverage 记录一条验收标准的覆盖位置、区间摘要与覆盖完整性。
type Coverage struct {
	AC         string `json:"ac"`
	SourceRef  string `json:"sourceRef"`
	SpanDigest string `json:"spanDigest"`
	Complete   bool   `json:"complete"`
}

// ReviewFragment 聚合侧固定保存的单个审阅分片证据及其声明范围。
type ReviewFragment struct {
	RunID            string            `json:"runId"`
	SourceRunID      string            `json:"sourceRunId,omitempty"`
	Member           agent.MemberID    `json:"member"`
	Artifact         OID               `json:"artifact"`
	Base             OID               `json:"base"`
	RuleDigest       string            `json:"ruleDigest"`
	ShardID          string            `json:"shardId"`
	RequiredAC       []string          `json:"requiredAc"`
	Covered          []Coverage        `json:"covered"`
	RequiredFiles    []string          `json:"requiredFiles"`
	OwnedExact       []string          `json:"ownedExact"`
	Dependencies     []agent.DomainKey `json:"dependencies"`
	RequiredDomains  []agent.DomainKey `json:"requiredDomains"`
	Toolchain        string            `json:"toolchain"`
	Raw              []byte            `json:"raw"`
	Source           string            `json:"source"` // review 为真实审阅，manual 为人工证据
	PriorEvidenceRef string            `json:"priorEvidenceRef,omitempty"`
}

// EvidenceRef 返回该分片结论的证据引用，绑定成员、RunID、Artifact、槽位与原始字节摘要。
func (f ReviewFragment) EvidenceRef() string {
	return fmt.Sprintf("%s:%s@%s#%s:%x", f.Member, f.RunID, f.Artifact, f.ShardID, sha256.Sum256(f.Raw))
}

// reviewHasBlockerFail 统一识别审阅未通过：解析失败、归一非 pass 或含 blocker issue。
func reviewHasBlockerFail(res *verdict.ReviewResult) bool {
	if res == nil || res.NormalizedVerdict != "pass" {
		return true
	}
	for _, iss := range res.Review.Issues {
		if iss.Severity == "blocker" {
			return true
		}
	}
	return false
}

// ReviewShardSpec 描述本轮必须收齐的一个分片槽位及其精确审查对象约束。
type ReviewShardSpec struct {
	ShardID              string
	RunID                string
	Member               agent.MemberID
	AllowReassign        bool
	Artifact             OID
	Base                 OID
	RuleDigest           string
	RequiredAC           []string
	Toolchain            string
	RoleID               string
	Sandbox              agent.SandboxPolicy
	ACP                  bool
	HostReadOnlyEnforced bool
}

// ValidateSandbox 核对审阅角色只读沙箱约束；无宿主只读保证的 ACP 不能当作只读审员。
func (s ReviewShardSpec) ValidateSandbox() error {
	if s.Sandbox != agent.SandboxPolicy("read-only") {
		return fmt.Errorf("分片 %s 审阅角色沙箱必须是 read-only，实际 %q", s.ShardID, s.Sandbox)
	}
	if s.ACP && !s.HostReadOnlyEnforced {
		return fmt.Errorf("分片 %s 使用 ACP 入口但尚无宿主回调强制只读保证，不能视为只读审员", s.ShardID)
	}
	return nil
}

// ShardMeta 是提交分片结果时附带的身份、绑定与覆盖声明元数据。
type ShardMeta struct {
	RunID            string
	SourceRunID      string
	Member           agent.MemberID
	Artifact         OID
	Base             OID
	RuleDigest       string
	SessionID        string
	RequiredAC       []string
	Covered          []Coverage
	RequiredFiles    []string
	OwnedExact       []string
	Dependencies     []agent.DomainKey
	RequiredDomains  []agent.DomainKey
	Toolchain        string
	Source           string
	PriorEvidenceRef string
}

// ReviewRepairFunc 同会话协议纠错回调：只请求重发一次合法 JSON，不改代码。
type ReviewRepairFunc func(ctx context.Context, sessionID, prompt string) ([]byte, error)

// ShardSlotState 描述分片槽位当前的收集状态。
type ShardSlotState string

const (
	// ShardSlotPending 尚未收到有效结果（含重派在途）。
	ShardSlotPending ShardSlotState = "pending"
	// ShardSlotMissing 超时、取消或丢失导致缺失。
	ShardSlotMissing ShardSlotState = "missing"
	// ShardSlotValid 已收到绑定匹配且 schema 有效的结果。
	ShardSlotValid ShardSlotState = "valid"
	// ShardSlotInvalidHuman schema 纠错一次仍失败或声明缺失需人工处理。
	ShardSlotInvalidHuman ShardSlotState = "invalid-human"
	// ShardSlotRejected 提交的 RunID/Artifact/Base/RuleDigest/成员与本槽位要求不匹配。
	ShardSlotRejected ShardSlotState = "rejected"
)

// ShardOutcome 是单次提交或槽位当前状态的结果快照。
type ShardOutcome struct {
	ShardID           string
	State             ShardSlotState
	Fragment          ReviewFragment
	Result            *verdict.ReviewResult
	NormalizedVerdict string
	RepairCount       int
	Retries           int
	Missing           bool
	Diagnostic        string
}

// GateStatus 是多审员收齐闸门的汇总结论状态。
type GateStatus string

const (
	// GateApproved 所有必需分片均由真实审阅给出当前快照的有效 pass，可发布。
	GateApproved GateStatus = "approved"
	// GateIncomplete 缺片、超时、取消、重派在途或引用不匹配，未收齐不能发布。
	GateIncomplete GateStatus = "incomplete"
	// GateBlocked 至少一个有效分片含 blocker 或判 fail。
	GateBlocked GateStatus = "blocked"
	// GateNeedHuman schema 二次失败、声明非法或人工证据混入需人工处理。
	GateNeedHuman GateStatus = "need-human"
)

// GateDecision 是收齐闸门的汇总裁定，保留原始分片、全局 IssueRef 与诊断。
type GateDecision struct {
	Status        GateStatus
	Approved      bool
	CanPublish    bool
	MissingShards []string
	FailedShards  []string
	HumanShards   []string
	Issues        []agent.IssueRef
	ScopedIssues  []verdict.ScopedIssue
	Fragments     []ReviewFragment
	Warnings      []string
	Diagnostics   map[string]string
	Reason        string
}

// ReworkPrompt 生成按编号列出全局 issue、标题与建议的打回提示；显示 ID 仅供阅读，不回拆。
func (d GateDecision) ReworkPrompt(pkgID string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "工作包 %s 的提交未通过本轮分片审查，请在原会话逐条处理以下问题（共 %d 条）：\n", pkgID, len(d.ScopedIssues))
	for i, sc := range d.ScopedIssues {
		ref := verdict.FormatIssueRef(agent.IssueRef{Member: sc.Member, IssueID: sc.Issue.ID})
		fmt.Fprintf(&b, "%d. [%s] %s（%s:%d, %s）\n   建议：%s\n", i+1, ref, sc.Issue.Title, sc.Issue.File, sc.Issue.Line, sc.Issue.AC, sc.Issue.Suggestion)
	}
	return b.String()
}

// AggregateReviewsJSON 汇总各分片原始结果与结论为 reviews.json 字节。
func (d GateDecision) AggregateReviewsJSON() ([]byte, error) {
	type shardEntry struct {
		ShardID string          `json:"shardId"`
		Member  agent.MemberID  `json:"member"`
		Raw     json.RawMessage `json:"review"`
		Source  string          `json:"source"`
	}
	entries := make([]shardEntry, 0, len(d.Fragments))
	for _, f := range d.Fragments {
		entries = append(entries, shardEntry{ShardID: f.ShardID, Member: f.Member, Raw: json.RawMessage(f.Raw), Source: f.Source})
	}
	payload := struct {
		Status   GateStatus   `json:"status"`
		Approved bool         `json:"approved"`
		Reviews  []shardEntry `json:"reviews"`
		Issues   []string     `json:"issues"`
	}{
		Status: d.Status, Approved: d.Approved, Reviews: entries,
	}
	for _, ref := range d.Issues {
		payload.Issues = append(payload.Issues, verdict.FormatIssueRef(ref))
	}
	return json.Marshal(payload)
}

type reviewSlot struct {
	state      ShardSlotState
	fragment   ReviewFragment
	result     *verdict.ReviewResult
	repairCnt  int
	retries    int
	diagnostic string
}

// ReviewGate 收齐指定槽位的分片结果后再统一裁定，保留槽位身份、重试次数与诊断。
type ReviewGate struct {
	specs     []ReviewShardSpec
	byID      map[string]int
	slots     []reviewSlot
	repair    ReviewRepairFunc
	configErr string
}

// NewReviewGate 创建收齐闸门；可选注入同会话 JSON 合法化回调。
func NewReviewGate(specs []ReviewShardSpec, repair ...ReviewRepairFunc) *ReviewGate {
	g := &ReviewGate{
		specs: append([]ReviewShardSpec(nil), specs...),
		byID:  make(map[string]int, len(specs)),
		slots: make([]reviewSlot, len(specs)),
	}
	if len(repair) > 0 {
		g.repair = repair[0]
	}
	if len(specs) == 0 {
		g.configErr = "未声明任何必需审阅分片槽位，不能从空集推断审查通过"
	}
	for i, s := range g.specs {
		if _, dup := g.byID[s.ShardID]; dup {
			g.configErr = fmt.Sprintf("审阅分片槽位 ID %q 重复声明", s.ShardID)
		}
		g.byID[s.ShardID] = i
		g.slots[i] = reviewSlot{state: ShardSlotPending}
	}
	return g
}

// Submit 提交分片原始 JSON 并记录元数据，使用后台 context 做至多一次协议纠错。
func (g *ReviewGate) Submit(shardID string, raw []byte, meta ShardMeta) (*ShardOutcome, error) {
	return g.SubmitContext(context.Background(), shardID, raw, meta)
}

// SubmitContext 提交分片原始 JSON，在指定 context 与同一 session 下做至多一次协议纠错。
func (g *ReviewGate) SubmitContext(ctx context.Context, shardID string, raw []byte, meta ShardMeta) (*ShardOutcome, error) {
	if err := ctx.Err(); err != nil {
		if _, ok := g.byID[shardID]; ok {
			_ = g.MarkMissing(shardID, "context cancelled: "+err.Error())
		}
		return &ShardOutcome{
			ShardID: shardID, State: ShardSlotMissing, Missing: true,
			Diagnostic: "context cancelled: " + err.Error(),
		}, fmt.Errorf("分片 %s 提交上下文已取消或超时: %w", shardID, err)
	}
	idx, ok := g.byID[shardID]
	if !ok {
		return nil, fmt.Errorf("未声明的审阅分片槽位 %q，拒绝自报新分片", shardID)
	}
	spec := g.specs[idx]
	slot := &g.slots[idx]

	// 已标记缺失（超时/取消）的槽位不允许迟到结果直接覆盖，必须先显式 Redispatch。
	if slot.state == ShardSlotMissing {
		return &ShardOutcome{
			ShardID: shardID, State: ShardSlotRejected, Missing: true, Retries: slot.retries,
			Diagnostic: "槽位已标记缺失，须先 Redispatch 才重新受理（原诊断: " + slot.diagnostic + "）",
		}, nil
	}

	if err := spec.ValidateSandbox(); err != nil {
		slot.state = ShardSlotInvalidHuman
		slot.diagnostic = err.Error()
		slot.fragment = ReviewFragment{}
		slot.result = nil
		return &ShardOutcome{ShardID: shardID, State: slot.state, Missing: true, Retries: slot.retries, Diagnostic: slot.diagnostic}, err
	}

	// 绑定核对：旧 commit、上一轮 RunID、错误基线/规则摘要或他组成员不能用于当前槽位。
	mismatches := make([]string, 0, 4)
	if meta.RunID != spec.RunID {
		mismatches = append(mismatches, fmt.Sprintf("RunID=%q 期望 %q", meta.RunID, spec.RunID))
	}
	if meta.Artifact != spec.Artifact {
		mismatches = append(mismatches, fmt.Sprintf("Artifact=%q 期望 %q", meta.Artifact, spec.Artifact))
	}
	if meta.Base != spec.Base {
		mismatches = append(mismatches, fmt.Sprintf("Base=%q 期望 %q", meta.Base, spec.Base))
	}
	if meta.RuleDigest != spec.RuleDigest {
		mismatches = append(mismatches, fmt.Sprintf("RuleDigest=%q 期望 %q", meta.RuleDigest, spec.RuleDigest))
	}
	if meta.Member == "" || (!spec.AllowReassign && meta.Member != spec.Member) {
		mismatches = append(mismatches, fmt.Sprintf("Member=%q 期望 %q", meta.Member, spec.Member))
	}
	if len(mismatches) > 0 {
		// 迟到的旧结果不覆盖槽位已收齐的有效当前结果，但仍记录诊断。
		if slot.state == ShardSlotValid {
			return &ShardOutcome{
				ShardID: shardID, State: ShardSlotRejected, Missing: true, Retries: slot.retries,
				Diagnostic: "引用不匹配已拒收: " + strings.Join(mismatches, "; "),
			}, nil
		}
		slot.state = ShardSlotRejected
		slot.diagnostic = "引用与本槽位要求不匹配: " + strings.Join(mismatches, "; ")
		slot.fragment = ReviewFragment{}
		slot.result = nil
		return &ShardOutcome{ShardID: shardID, State: slot.state, Missing: true, Retries: slot.retries, Diagnostic: slot.diagnostic}, nil
	}

	source := meta.Source
	if source == "" {
		source = "review"
	}
	sessionID := meta.SessionID
	repairCount := 0
	var repairFn func(ctx context.Context, sessionID, prompt string) ([]byte, error)
	if g.repair != nil {
		repairFn = func(ctx context.Context, sess, prompt string) ([]byte, error) {
			repairCount++
			return g.repair(ctx, sess, prompt)
		}
	}
	res, err := verdict.ValidateReviewWithRepair(ctx, raw, sessionID, repairFn)

	frag := ReviewFragment{
		RunID: meta.RunID, SourceRunID: meta.SourceRunID, Member: meta.Member,
		Artifact: meta.Artifact, Base: meta.Base, RuleDigest: meta.RuleDigest, ShardID: shardID,
		RequiredAC: append([]string(nil), meta.RequiredAC...), Covered: append([]Coverage(nil), meta.Covered...),
		RequiredFiles: append([]string(nil), meta.RequiredFiles...), OwnedExact: append([]string(nil), meta.OwnedExact...),
		Dependencies: append([]agent.DomainKey(nil), meta.Dependencies...), RequiredDomains: append([]agent.DomainKey(nil), meta.RequiredDomains...),
		Toolchain: meta.Toolchain, Raw: append([]byte(nil), raw...), Source: source, PriorEvidenceRef: meta.PriorEvidenceRef,
	}
	// 保持显式非 nil 声明在浅拷贝后仍可区分 nil 与空切片。
	frag.RequiredFiles = cloneStrings(meta.RequiredFiles)
	frag.OwnedExact = cloneStrings(meta.OwnedExact)
	frag.Dependencies = cloneDomainKeys(meta.Dependencies)
	frag.RequiredDomains = cloneDomainKeys(meta.RequiredDomains)

	if err != nil {
		if res != nil && len(res.Raw) > 0 {
			frag.Raw = append([]byte(nil), res.Raw...)
		}
		slot.state = ShardSlotInvalidHuman
		slot.fragment = frag
		slot.result = res
		slot.repairCnt += repairCount
		slot.diagnostic = fmt.Sprintf("review.json 校验失败（同会话纠错 %d 次后仍无效）: %v", repairCount, err)
		return &ShardOutcome{
			ShardID: shardID, State: slot.state, Fragment: frag, Result: res,
			NormalizedVerdict: res.NormalizedVerdict, RepairCount: repairCount, Retries: slot.retries,
			Missing: true, Diagnostic: slot.diagnostic,
		}, fmt.Errorf("分片 %s 协议纠错后仍无效: %w", shardID, err)
	}

	frag.Raw = append([]byte(nil), res.Raw...)
	slot.fragment = frag
	slot.result = res
	slot.repairCnt += repairCount

	// 严格覆盖与声明核对：核心字段缺失或自报覆盖不合法，不能按 pass。
	if prob := fragmentCoverageProblem(frag, spec.RequiredAC, spec.Toolchain); prob != "" {
		slot.state = ShardSlotInvalidHuman
		slot.diagnostic = prob
		return &ShardOutcome{
			ShardID: shardID, State: slot.state, Fragment: frag, Result: res,
			NormalizedVerdict: res.NormalizedVerdict, RepairCount: repairCount, Retries: slot.retries,
			Diagnostic: slot.diagnostic,
		}, nil
	}

	slot.state = ShardSlotValid
	slot.diagnostic = ""
	return &ShardOutcome{
		ShardID: shardID, State: slot.state, Fragment: frag, Result: res,
		NormalizedVerdict: res.NormalizedVerdict, RepairCount: repairCount, Retries: slot.retries,
	}, nil
}

func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneDomainKeys(in []agent.DomainKey) []agent.DomainKey {
	if in == nil {
		return nil
	}
	out := make([]agent.DomainKey, len(in))
	copy(out, in)
	return out
}

// fragmentCoverageProblem 返回空串表示声明与覆盖满足严格 schema；否则返回原因。
func fragmentCoverageProblem(f ReviewFragment, requiredAC []string, expectedToolchain string) string {
	if len(f.RequiredAC) == 0 {
		return "缺失 RequiredAC，不能自报空必审范围"
	}
	if len(f.RequiredFiles) == 0 {
		return "缺失 RequiredFiles，不能推断审查范围"
	}
	if f.OwnedExact == nil {
		return "缺失 OwnedExact 声明"
	}
	if f.Dependencies == nil {
		return "缺失 Dependencies 声明（nil 不代表无依赖）"
	}
	if f.RequiredDomains == nil {
		return "缺失 RequiredDomains 声明"
	}
	if f.Toolchain == "" {
		return "缺失 Toolchain 工具链版本声明"
	}
	if expectedToolchain != "" && f.Toolchain != expectedToolchain {
		return fmt.Sprintf("Toolchain=%q 与本轮要求 %q 不一致", f.Toolchain, expectedToolchain)
	}
	want := map[string]bool{}
	for _, ac := range requiredAC {
		want[ac] = true
	}
	got := map[string]bool{}
	for _, ac := range f.RequiredAC {
		if len(requiredAC) > 0 && !want[ac] {
			return fmt.Sprintf("分片声明了本轮未要求的 AC %q", ac)
		}
		got[ac] = true
	}
	for ac := range want {
		if !got[ac] {
			return fmt.Sprintf("分片 RequiredAC 遗漏必审验收标准 %q", ac)
		}
	}
	covAC := map[string]Coverage{}
	for _, c := range f.Covered {
		if c.AC == "" || !got[c.AC] {
			return fmt.Sprintf("Covered 覆盖了声明外的未知 AC %q", c.AC)
		}
		if !c.Complete {
			return fmt.Sprintf("AC %q 覆盖 Complete=false，证据不完整", c.AC)
		}
		if strings.TrimSpace(c.SourceRef) == "" || strings.TrimSpace(c.SpanDigest) == "" {
			return fmt.Sprintf("AC %q 的 SourceRef 或 SpanDigest 为空，源码区间不可解析", c.AC)
		}
		covAC[c.AC] = c
	}
	for ac := range got {
		if _, ok := covAC[ac]; !ok {
			return fmt.Sprintf("RequiredAC %q 缺少对应 Coverage 证据", ac)
		}
	}
	return ""
}

// MarkMissing 将槽位标为缺失（超时、取消或丢失），缺失一律不算通过。
func (g *ReviewGate) MarkMissing(shardID, reason string) error {
	idx, ok := g.byID[shardID]
	if !ok {
		return fmt.Errorf("未声明的审阅分片槽位 %q", shardID)
	}
	s := &g.slots[idx]
	s.state = ShardSlotMissing
	s.fragment = ReviewFragment{}
	s.result = nil
	s.diagnostic = reason
	return nil
}

// Redispatch 失败分片重派：保住原 ShardID 槽位并置为 pending，收齐前不放行。
func (g *ReviewGate) Redispatch(shardID string) error {
	idx, ok := g.byID[shardID]
	if !ok {
		return fmt.Errorf("未声明的审阅分片槽位 %q", shardID)
	}
	s := &g.slots[idx]
	s.state = ShardSlotPending
	s.retries++
	s.fragment = ReviewFragment{}
	s.result = nil
	s.diagnostic = fmt.Sprintf("分片重派中（第 %d 次重派），槽位 %s 仍未完成", s.retries, shardID)
	return nil
}

// Decision 汇总当前槽位状态，只有收齐且无 blocker 的自动审阅才允许通过。
func (g *ReviewGate) Decision() GateDecision {
	d := GateDecision{Diagnostics: make(map[string]string)}
	if g.configErr != "" {
		d.Status = GateNeedHuman
		d.Reason = g.configErr
		d.Diagnostics["gate"] = g.configErr
		return d
	}
	for i, spec := range g.specs {
		s := g.slots[i]
		switch s.state {
		case ShardSlotValid:
			res := s.result
			if res == nil {
				if parsed, err := verdict.ValidateReview(s.fragment.Raw); err == nil {
					res = parsed
				} else {
					d.HumanShards = append(d.HumanShards, spec.ShardID)
					d.Diagnostics[spec.ShardID] = "无法解析已存分片 JSON: " + err.Error()
					continue
				}
			}
			if s.fragment.Source != "review" {
				d.HumanShards = append(d.HumanShards, spec.ShardID)
				d.Diagnostics[spec.ShardID] = fmt.Sprintf("分片 Source=%q 属于人工证据，不能冒充自动审阅 pass", s.fragment.Source)
				d.Fragments = append(d.Fragments, s.fragment)
				continue
			}
			d.Fragments = append(d.Fragments, s.fragment)
			for _, w := range res.Warnings {
				d.Warnings = append(d.Warnings, fmt.Sprintf("[%s] %s", spec.ShardID, w))
			}
			if reviewHasBlockerFail(res) {
				d.FailedShards = append(d.FailedShards, spec.ShardID)
				d.Diagnostics[spec.ShardID] = fmt.Sprintf("分片结论未通过（normalized=%s）", res.NormalizedVerdict)
			}
			for _, iss := range res.Review.Issues {
				d.Issues = append(d.Issues, agent.IssueRef{Member: s.fragment.Member, IssueID: iss.ID})
				d.ScopedIssues = append(d.ScopedIssues, verdict.ScopedIssue{Member: s.fragment.Member, Issue: iss})
			}
		case ShardSlotInvalidHuman:
			d.HumanShards = append(d.HumanShards, spec.ShardID)
			d.Diagnostics[spec.ShardID] = s.diagnostic
		default:
			// pending / missing / rejected 一律计缺失，绝不能算 pass。
			d.MissingShards = append(d.MissingShards, spec.ShardID)
			if s.diagnostic != "" {
				d.Diagnostics[spec.ShardID] = s.diagnostic
			} else {
				d.Diagnostics[spec.ShardID] = "尚未收到该分片有效结论"
			}
		}
	}

	sort.Strings(d.FailedShards)
	switch {
	case len(d.FailedShards) > 0:
		d.Status = GateBlocked
		d.Reason = fmt.Sprintf("存在未通过/blocker 分片: %v（缺失分片 %v）", d.FailedShards, d.MissingShards)
	case len(d.MissingShards) > 0:
		d.Status = GateIncomplete
		d.Reason = fmt.Sprintf("必需分片未收齐: %v", d.MissingShards)
	case len(d.HumanShards) > 0:
		d.Status = GateNeedHuman
		d.Reason = fmt.Sprintf("需人工处理的分片（协议二次失败或人工证据）: %v", d.HumanShards)
	default:
		d.Status = GateApproved
		d.Approved = true
		d.CanPublish = true
		d.Reason = "本轮全部必需分片均已由真实审阅给出无 blocker 的有效 pass"
	}
	return d
}

// Progress 返回逐槽位的只读进度快照：槽位身份、要求审阅的 AC、当前状态、重试次数与诊断。
// 它不暴露 Raw/Result 原文，也不改变 Submit/Decision 的语义；Known 由调用方自行按候选/配置判定。
func (g *ReviewGate) Progress() []ShardProgress {
	out := make([]ShardProgress, 0, len(g.specs))
	for i, spec := range g.specs {
		slot := g.slots[i]
		member := string(spec.Member)
		if member == "" && slot.fragment.Member != "" {
			member = string(slot.fragment.Member)
		}
		out = append(out, ShardProgress{
			ShardID:    spec.ShardID,
			Member:     member,
			RequiredAC: cloneStrings(spec.RequiredAC),
			State:      string(slot.state),
			Retries:    slot.retries,
			Diagnostic: slot.diagnostic,
		})
	}
	return out
}
