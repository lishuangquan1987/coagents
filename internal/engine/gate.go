package engine

import (
	"fmt"
	"sort"

	"coagents/internal/agent"
	"coagents/internal/verdict"
)

// DecisionKind 是影响范围与有效重审聚合结果的枚举值。
type DecisionKind string

const (
	// DecisionApproved 当前快照全部分片均已由真实审阅确认通过，允许发布。
	DecisionApproved DecisionKind = "Approved"
	// DecisionUnchangedEvidence 原分片证据满足保留条件可保留原结论；单凭保留不签发新快照的发布许可。
	DecisionUnchangedEvidence DecisionKind = "UnchangedEvidence"
	// DecisionBlocked 当前分片存在 blocker 或未通过判定。
	DecisionBlocked DecisionKind = "Blocked"
	// DecisionNeedReview 影响闭包、区间摘要、规则/工具链或复述条件不满足，需要重审。
	DecisionNeedReview DecisionKind = "NeedReview"
	// DecisionNeedHuman 关键声明缺失、Complete=false、人工证据冒充或源码区间不可解析，交人工复核。
	DecisionNeedHuman DecisionKind = "NeedHuman"
)

// AggregateOutcome 是 AggregateApproved 的结构化裁定，不能用只读布尔替代。
type AggregateOutcome struct {
	Decision         DecisionKind
	Reason           string
	ReuseShards      []string
	CanPublish       bool
	ShardDecisions   map[string]DecisionKind
	RetainedFrom     map[string]string
	NeedReviewShards []string
	NeedHumanShards  []string
	BlockedShards    []string
	Diagnostics      map[string]string
}

// ApprovedForPublication 仅当整体裁定 Approved 且 CanPublish 为真时返回 true。
func (o AggregateOutcome) ApprovedForPublication() bool {
	return o.Decision == DecisionApproved && o.CanPublish
}

// ReviewSnapshot 描述一轮审阅的提交绑定、工具链、源码区间摘要与分片证据。
type ReviewSnapshot struct {
	RunID                     string
	Artifact                  OID
	Base                      OID
	RuleDigest                string
	Toolchain                 string
	RequiredShards            []string
	Fragments                 []ReviewFragment
	SourceDigests             map[string]string
	FileDigests               map[string]string
	ChangedFiles              []string
	UnresolvedBlockerFiles    []string
	UnresolvedBlockerDomains  []agent.DomainKey
	UnresolvedBlockerShardIDs []string
}

// DomainGraph 记录文件/模块间的显式依赖传播方向及共享 DomainKey。
// Edges 的键为变更来源，值为受影响的下游文件/模块。
type DomainGraph struct {
	Complete    bool
	Edges       map[string][]string
	KnownFiles  []string
	FileDomains map[string][]agent.DomainKey
}

// DependencyClosure 计算变更文件的下游影响闭包，并返回闭包是否完整（无未知依赖）。
func DependencyClosure(changed []string, graph DomainGraph) (map[string]bool, bool) {
	known := make(map[string]bool)
	for _, f := range graph.KnownFiles {
		known[f] = true
	}
	for from, tos := range graph.Edges {
		known[from] = true
		for _, to := range tos {
			known[to] = true
		}
	}
	for f := range graph.FileDomains {
		known[f] = true
	}

	complete := graph.Complete
	closure := make(map[string]bool)
	queue := make([]string, 0, len(changed))
	for _, f := range changed {
		if !known[f] {
			// 变更文件不在已知依赖图中，闭包不完整，存在未知依赖。
			complete = false
		}
		if !closure[f] {
			closure[f] = true
			queue = append(queue, f)
		}
	}
	for head := 0; head < len(queue); head++ {
		u := queue[head]
		for _, v := range graph.Edges[u] {
			if !closure[v] {
				closure[v] = true
				queue = append(queue, v)
			}
		}
	}
	return closure, complete
}

// DependencyClosure 返回当前图的依赖闭包与完整性。
func (g DomainGraph) DependencyClosure(changed []string) (map[string]bool, bool) {
	return DependencyClosure(changed, g)
}

// AggregateApproved 评估上轮结论对当前快照的可复用性：先给出
// UnchangedEvidence / NeedReview / NeedHuman / Approved 等裁定，再由
// CanPublish / ApprovedForPublication 决定是否允许发布，不返回只读布尔。
func AggregateApproved(previous, current ReviewSnapshot, fragments []ReviewFragment, domainGraph DomainGraph) AggregateOutcome {
	out := AggregateOutcome{
		ShardDecisions: make(map[string]DecisionKind),
		RetainedFrom:   make(map[string]string),
		Diagnostics:    make(map[string]string),
	}

	prevByShard := make(map[string]ReviewFragment, len(previous.Fragments))
	for _, f := range previous.Fragments {
		prevByShard[f.ShardID] = f
	}
	// current.Fragments 记录本轮针对 current 快照新审或明确复述的片段；
	// fragments 参数为候选保留的片段池（通常为上轮未变分片或复述片段）。
	freshByShard := make(map[string]ReviewFragment, len(current.Fragments))
	for _, f := range current.Fragments {
		if current.RunID != "" && f.Artifact == current.Artifact && f.RunID == current.RunID && f.Member != "" && f.PriorEvidenceRef == "" {
			freshByShard[f.ShardID] = f
		}
	}
	candByShard := make(map[string]ReviewFragment, len(fragments))
	for _, f := range fragments {
		if _, isFresh := freshByShard[f.ShardID]; isFresh {
			continue
		}
		candByShard[f.ShardID] = f
	}
	if len(fragments) == 0 {
		// 未单独给候选池时，接受 current.Fragments 中带 PriorEvidenceRef 的复述片段作为候选。
		for _, f := range current.Fragments {
			if f.PriorEvidenceRef != "" {
				candByShard[f.ShardID] = f
			}
		}
	}

	// 必需分片取前后两轮声明的并集，并强制纳入所有未消解 blocker 槽位，防止漏列绕过。
	seen := map[string]bool{}
	var requiredIDs []string
	addRequired := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			requiredIDs = append(requiredIDs, id)
		}
	}
	for _, id := range previous.RequiredShards {
		addRequired(id)
	}
	for _, id := range current.RequiredShards {
		addRequired(id)
	}
	for _, id := range previous.UnresolvedBlockerShardIDs {
		addRequired(id)
	}
	for _, id := range current.UnresolvedBlockerShardIDs {
		addRequired(id)
	}
	if len(requiredIDs) == 0 {
		for _, f := range previous.Fragments {
			addRequired(f.ShardID)
		}
		for _, f := range freshByShard {
			addRequired(f.ShardID)
		}
		for _, f := range candByShard {
			addRequired(f.ShardID)
		}
	}
	sort.Strings(requiredIDs)
	if len(requiredIDs) == 0 {
		// 未声明任何必需分片时绝不从空集推断兼容通过。
		out.Decision = DecisionNeedHuman
		out.Reason = "未声明 RequiredShards 且无可核对分片，不能推断审查范围完整"
		out.Diagnostics["gate"] = out.Reason
		return out
	}

	closure, closureComplete := DependencyClosure(current.ChangedFiles, domainGraph)
	unresolvedShard := make(map[string]bool)
	for _, id := range previous.UnresolvedBlockerShardIDs {
		unresolvedShard[id] = true
	}
	for _, id := range current.UnresolvedBlockerShardIDs {
		unresolvedShard[id] = true
	}
	unresolvedFiles := append(append([]string(nil), previous.UnresolvedBlockerFiles...), current.UnresolvedBlockerFiles...)
	unresolvedDomains := append(append([]agent.DomainKey(nil), previous.UnresolvedBlockerDomains...), current.UnresolvedBlockerDomains...)

	for _, shardID := range requiredIDs {
		curF, hasFresh := freshByShard[shardID]
		candF, hasCand := candByShard[shardID]
		prevF, hasPrev := prevByShard[shardID]

		// 1. 本轮对 current 快照的直接新审结果优先：只需自身绑定正确且无 blocker。
		if hasFresh {
			wantAC := curF.RequiredAC
			if hasPrev && len(prevF.RequiredAC) > 0 {
				wantAC = prevF.RequiredAC
			}
			if prob := fragmentCoverageProblem(curF, wantAC, current.Toolchain); prob != "" {
				out.ShardDecisions[shardID] = DecisionNeedHuman
				out.NeedHumanShards = append(out.NeedHumanShards, shardID)
				out.Diagnostics[shardID] = prob
				continue
			}
			if curF.Source != "review" {
				out.ShardDecisions[shardID] = DecisionNeedHuman
				out.NeedHumanShards = append(out.NeedHumanShards, shardID)
				out.Diagnostics[shardID] = "本轮新审分片 Source 不是 review，不能冒充自动审阅"
				continue
			}
			res, err := verdict.ValidateReview(curF.Raw)
			if err != nil {
				out.ShardDecisions[shardID] = DecisionNeedHuman
				out.NeedHumanShards = append(out.NeedHumanShards, shardID)
				out.Diagnostics[shardID] = fmt.Sprintf("本轮分片 review.json schema/解析失败: %v", err)
				continue
			}
			if reviewHasBlockerFail(res) {
				out.ShardDecisions[shardID] = DecisionBlocked
				out.BlockedShards = append(out.BlockedShards, shardID)
				out.Diagnostics[shardID] = "本轮分片含 blocker 或业务结论 fail"
				continue
			}
			if curF.Base != current.Base || curF.RuleDigest != current.RuleDigest || curF.Toolchain != current.Toolchain || curF.RunID != current.RunID {
				out.ShardDecisions[shardID] = DecisionNeedReview
				out.NeedReviewShards = append(out.NeedReviewShards, shardID)
				out.Diagnostics[shardID] = "本轮新审分片的 Base/RuleDigest/Toolchain/RunID 与当前快照不一致"
				continue
			}
			out.ShardDecisions[shardID] = DecisionApproved
			continue
		}

		// 2. 无本轮新审时，只能凭候选保留证据保留上轮原范围结论。
		if !hasCand {
			out.ShardDecisions[shardID] = DecisionNeedReview
			out.NeedReviewShards = append(out.NeedReviewShards, shardID)
			out.Diagnostics[shardID] = "无本轮新审结果，也无候选保留片段"
			continue
		}
		wantAC := candF.RequiredAC
		if hasPrev && len(prevF.RequiredAC) > 0 {
			wantAC = prevF.RequiredAC
		}
		if prob := fragmentCoverageProblem(candF, wantAC, current.Toolchain); prob != "" {
			out.ShardDecisions[shardID] = DecisionNeedHuman
			out.NeedHumanShards = append(out.NeedHumanShards, shardID)
			out.Diagnostics[shardID] = prob
			continue
		}
		if candF.Source != "review" || (hasPrev && prevF.Source != "review") {
			out.ShardDecisions[shardID] = DecisionNeedHuman
			out.NeedHumanShards = append(out.NeedHumanShards, shardID)
			out.Diagnostics[shardID] = "候选保留片段涉及非自动审阅证据"
			continue
		}
		if res, err := verdict.ValidateReview(candF.Raw); err != nil {
			out.ShardDecisions[shardID] = DecisionNeedHuman
			out.NeedHumanShards = append(out.NeedHumanShards, shardID)
			out.Diagnostics[shardID] = fmt.Sprintf("候选片段 review.json schema/解析失败: %v", err)
			continue
		} else if reviewHasBlockerFail(res) {
			out.ShardDecisions[shardID] = DecisionBlocked
			out.BlockedShards = append(out.BlockedShards, shardID)
			out.Diagnostics[shardID] = "候选片段含 blocker 或业务结论 fail"
			continue
		}

		retainable, reason := canRetainShardEvidence(previous, current, prevF, hasPrev, candF, closure, closureComplete, domainGraph, unresolvedShard[shardID], unresolvedFiles, unresolvedDomains)
		if retainable {
			out.ShardDecisions[shardID] = DecisionUnchangedEvidence
			out.ReuseShards = append(out.ReuseShards, shardID)
			out.RetainedFrom[shardID] = prevF.EvidenceRef()
		} else {
			out.ShardDecisions[shardID] = DecisionNeedReview
			out.NeedReviewShards = append(out.NeedReviewShards, shardID)
			out.Diagnostics[shardID] = reason
		}
	}

	sort.Strings(out.ReuseShards)
	sort.Strings(out.BlockedShards)
	hasNeedHuman := len(out.NeedHumanShards) > 0
	hasNeedReview := len(out.NeedReviewShards) > 0
	hasUnchanged := false
	for _, id := range requiredIDs {
		if out.ShardDecisions[id] == DecisionUnchangedEvidence {
			hasUnchanged = true
		}
	}

	switch {
	case len(out.BlockedShards) > 0:
		out.Decision = DecisionBlocked
		out.CanPublish = false
		out.Reason = fmt.Sprintf("存在含 blocker/未通过的分片: %v（需重审: %v，需人工: %v）", out.BlockedShards, out.NeedReviewShards, out.NeedHumanShards)
	case hasNeedHuman:
		out.Decision = DecisionNeedHuman
		out.CanPublish = false
		out.Reason = fmt.Sprintf("部分分片声明或证据缺失需人工复核: %v（仍需重审: %v）", out.NeedHumanShards, out.NeedReviewShards)
	case hasNeedReview:
		out.Decision = DecisionNeedReview
		out.CanPublish = false
		out.Reason = fmt.Sprintf("部分分片需针对当前快照重审: %v", out.NeedReviewShards)
	case hasUnchanged:
		// 全部槽位都只有证据保留而没有本轮直接 pass 时，明确给出 UnchangedEvidence，不直接签发发布许可。
		allUnchanged := true
		for _, id := range requiredIDs {
			if out.ShardDecisions[id] != DecisionUnchangedEvidence {
				allUnchanged = false
				break
			}
		}
		if allUnchanged {
			out.Decision = DecisionUnchangedEvidence
			out.CanPublish = false
			out.Reason = "分片证据满足保留条件，但证据保留本身不构成新快照的直接发布裁定"
		} else {
			out.Decision = DecisionApproved
			out.CanPublish = true
			out.Reason = "当前快照必需分片均已确认（本轮 pass 与有复述证据保留的不相交分片），且无 blocker"
		}
	default:
		out.Decision = DecisionApproved
		out.CanPublish = true
		out.Reason = "当前快照所有必需分片均已真实审阅通过且无 blocker"
	}
	return out
}

func canRetainShardEvidence(
	prev, cur ReviewSnapshot,
	prevF ReviewFragment, hasPrev bool,
	curF ReviewFragment,
	closure map[string]bool, closureComplete bool, graph DomainGraph,
	isUnresolvedShard bool, unresolvedFiles []string, unresolvedDomains []agent.DomainKey,
) (bool, string) {
	if !hasPrev {
		return false, "上轮无该分片原始结论"
	}
	if prevF.Source != "review" || curF.Source != "review" {
		return false, "人工证据不纳入自动保留"
	}
	prevRes, prevErr := verdict.ValidateReview(prevF.Raw)
	if prevErr != nil || reviewHasBlockerFail(prevRes) {
		return false, "上轮原结论本身不是有效无 blocker pass，禁止保留"
	}
	if curF.Member != prevF.Member {
		return false, "保留片段的审阅成员与原结论不一致，须作为重审提交"
	}
	if !sameACSet(prevF.RequiredAC, curF.RequiredAC) {
		return false, "候选保留片段 RequiredAC 与原分片必审集合不一致"
	}
	if prevF.Artifact == "" || curF.Artifact == "" || prevF.Artifact != prev.Artifact || curF.Artifact != cur.Artifact {
		return false, "片段绑定的 Artifact 与对应快照提交不一致"
	}
	if prevF.Base == "" || prevF.Base != prev.Base || curF.Base != cur.Base || prevF.Base != cur.Base {
		return false, "基线 Base 不一致或缺失，base...head 审阅区间不可沿用"
	}
	// 新提交或新 run 下，保留原结论必须携带对现快照的明确复述引用；同快照同 run 不强制重审。
	sameSnapshot := prev.Artifact == cur.Artifact && prev.RunID == cur.RunID
	if !sameSnapshot {
		if curF.PriorEvidenceRef == "" || curF.PriorEvidenceRef != prevF.EvidenceRef() {
			return false, "缺少对原结论证据引用（PriorEvidenceRef）的明确复述"
		}
		if curF.Artifact != cur.Artifact {
			return false, "复述确认片段的 Artifact 未绑定当前提交快照"
		}
	}
	if prevF.RuleDigest == "" || prevF.RuleDigest != curF.RuleDigest || prevF.RuleDigest != cur.RuleDigest {
		return false, "规则快照摘要变化或缺失"
	}
	if prevF.Toolchain == "" || curF.Toolchain == "" || prevF.Toolchain != curF.Toolchain || prevF.Toolchain != cur.Toolchain {
		return false, "工具链版本变化或缺失，测试/审阅证据不可比"
	}
	if isUnresolvedShard {
		return false, "该分片存在未消解 blocker，必须重审"
	}
	if !closureComplete {
		return false, "依赖影响闭包不完整或存在未知依赖"
	}

	// 源码区间摘要对照：具体 SourceRef + SpanDigest 必须一致，同路径或同 AC 字符串不够。
	prevCov := make(map[string]Coverage, len(prevF.Covered))
	for _, c := range prevF.Covered {
		if !c.Complete || c.SourceRef == "" || c.SpanDigest == "" {
			return false, "上轮覆盖证据 Complete=false 或摘要缺失"
		}
		prevCov[c.AC] = c
	}
	for _, c := range curF.Covered {
		pc, ok := prevCov[c.AC]
		if !ok || pc.SpanDigest != c.SpanDigest || pc.SourceRef != c.SourceRef {
			return false, fmt.Sprintf("AC %s 源码区间摘要或位置不一致", c.AC)
		}
		if len(cur.SourceDigests) > 0 {
			if digest, exists := cur.SourceDigests[c.SourceRef]; exists && digest != c.SpanDigest {
				return false, fmt.Sprintf("SourceRef %s 当前源码摘要与申报区间摘要不一致", c.SourceRef)
			}
		}
	}

	// 影响闭包与分片声明文件、依赖域及共享 DomainKey 不得相交。
	shardFiles := make(map[string]bool)
	for _, f := range prevF.RequiredFiles {
		shardFiles[f] = true
	}
	for _, f := range prevF.OwnedExact {
		shardFiles[f] = true
	}
	for f := range closure {
		if shardFiles[f] {
			return false, fmt.Sprintf("变更影响闭包命中分片声明文件 %s", f)
		}
		for _, uf := range unresolvedFiles {
			if f == uf {
				return false, fmt.Sprintf("变更影响闭包与未消解 blocker 文件 %s 相交", uf)
			}
		}
	}
	domainOverlap := func(a, b []agent.DomainKey) bool {
		for _, x := range a {
			for _, y := range b {
				if x == y {
					return true
				}
			}
		}
		return false
	}
	// 候选不得通过缩减声明域/文件清单来规避影响闭包核对。
	if !sameDomainSet(prevF.RequiredDomains, curF.RequiredDomains) || !sameDomainSet(prevF.Dependencies, curF.Dependencies) {
		return false, "候选片段 RequiredDomains/Dependencies 声明与原分片不一致"
	}
	if !sameStringSet(prevF.RequiredFiles, curF.RequiredFiles) || !sameStringSet(prevF.OwnedExact, curF.OwnedExact) {
		return false, "候选片段 RequiredFiles/OwnedExact 声明与原分片不一致"
	}
	shardDomains := append(append([]agent.DomainKey(nil), prevF.RequiredDomains...), prevF.Dependencies...)
	if domainOverlap(shardDomains, unresolvedDomains) {
		return false, "分片域与未消解 blocker 域相交"
	}
	for f := range closure {
		if domainOverlap(shardDomains, graph.FileDomains[f]) {
			return false, fmt.Sprintf("变更文件 %s 的共享 DomainKey 与分片声明域相交", f)
		}
	}
	return true, ""
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]bool, len(a))
	for _, x := range a {
		seen[x] = true
	}
	for _, y := range b {
		if !seen[y] {
			return false
		}
	}
	return true
}

func sameDomainSet(a, b []agent.DomainKey) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[agent.DomainKey]bool, len(a))
	for _, x := range a {
		seen[x] = true
	}
	for _, y := range b {
		if !seen[y] {
			return false
		}
	}
	return true
}

func sameACSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]bool, len(a))
	for _, x := range a {
		seen[x] = true
	}
	for _, y := range b {
		if !seen[y] {
			return false
		}
	}
	return true
}
