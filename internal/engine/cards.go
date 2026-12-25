package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"coagents/internal/agent"
)

// 卡片 Kind 常量：只读投影按 Kind 区分问题、审阅、人工复核、合并与放弃等待。
const (
	// CardKindQuestion 是待回答、已回答或已过期的问题卡；P4b 起 pending 卡可声明 answer 动作。
	CardKindQuestion = "question"
	// CardKindReview 是审阅证据与分片进度的只读展示卡。
	CardKindReview = "review"
	// CardKindApproval 是 work=manual 下可人工复核候选的只读展示卡（P4a 不启用动作）。
	CardKindApproval = "approval"
	// CardKindMerge 是 work=manual 下待确认/已发布合并的只读展示卡（P4a 不登记 pending）。
	CardKindMerge = "merge"
	// CardKindAbandon 是等待停止证据/已放弃等待的展示卡。
	CardKindAbandon = "abandon"
)

// 卡片动作名（P4b 冻结）：UI/workbench 按 Action + CommandKind 匹配，不解析 Label。
const (
	// CardActionAnswer 是问题卡“提交回答”的动作名；CommandKind 为 CmdQuestionAnswer。
	CardActionAnswer = "answer"
	// CardActionAbandon 是放弃等待卡“放弃等待”的动作名；CommandKind 为 CmdAbandonStop（危险动作）。
	CardActionAbandon = "abandon"
)

// 问题请求状态：P4a 只产生 pending；新批次到来时旧 pending 标 superseded，不删除历史。
const (
	questionPending    = "pending"
	questionAnswered   = "answered"
	questionSuperseded = "superseded"
)

// Card 是一张只读卡片快照；ID 稳定且绑定候选/请求版本，UI 文本或当前 HEAD 变化不会改绑旧卡。
type Card struct {
	ID        string            `json:"id"`
	Kind      string            `json:"kind"`
	SessionID string            `json:"sessionId,omitempty"`
	RunID     string            `json:"runId"`
	PackageID string            `json:"packageId,omitempty"`
	StepID    string            `json:"stepId,omitempty"`
	MemberID  string            `json:"memberId,omitempty"`
	Status    string            `json:"status"`
	Blocking  bool              `json:"blocking"`
	Title     string            `json:"title"`
	Summary   string            `json:"summary,omitempty"`
	Reason    string            `json:"reason,omitempty"`
	Question  *QuestionCardData `json:"question,omitempty"`
	Review    *ReviewCardData   `json:"review,omitempty"`
	Approval  *ApprovalCardData `json:"approval,omitempty"`
	Merge     *MergeCardData    `json:"merge,omitempty"`
	Abandon   *AbandonCardData  `json:"abandon,omitempty"`
	// Actions 只声明当前切片真实有 handler 的动作：P4b 仅 pending 问题（answer）与等待停止（abandon）；
	// review/approval/merge 在 P4c/P4d 前仍恒为空，绝不放 enabled 的占位动作。
	Actions []CardAction `json:"actions,omitempty"`
}

// CardAction 是卡片动作声明：Enabled=false 时 Reason 给出真实不可用原因，绝不为无 handler 的动作置 Enabled。
type CardAction struct {
	Action      string `json:"action"`
	Label       string `json:"label"`
	CommandKind string `json:"commandKind,omitempty"`
	Enabled     bool   `json:"enabled"`
	Reason      string `json:"reason,omitempty"`
	Dangerous   bool   `json:"dangerous,omitempty"`
}

// QuestionRequest 是一个已从权威 handoff 解析并随 RunState 持久化的问题批次。
type QuestionRequest struct {
	ID             string            `json:"id"`
	StepID         string            `json:"stepId"`
	MemberID       agent.MemberID    `json:"memberId"`
	Digest         string            `json:"digest"`
	Questions      []agent.Question  `json:"questions"`
	Blocking       bool              `json:"blocking"`
	Status         string            `json:"status"`
	Answers        map[string]string `json:"answers,omitempty"`
	AnswerActionID string            `json:"answerActionId,omitempty"`
	AnswerStepID   string            `json:"answerStepId,omitempty"`
	CreatedAt      time.Time         `json:"createdAt"`
	AnsweredAt     time.Time         `json:"answeredAt,omitempty"`
}

// QuestionCardData 是问题卡的只读详情：题目/选项/blocking 与已持久化的回答状态。
type QuestionCardData struct {
	RequestID        string            `json:"requestId"`
	Digest           string            `json:"digest"`
	Questions        []agent.Question  `json:"questions"`
	Answers          map[string]string `json:"answers,omitempty"`
	Answered         bool              `json:"answered"`
	AnsweredActionID string            `json:"answeredActionId,omitempty"`
	AnswerStepID     string            `json:"answerStepId,omitempty"`
	CanAnswer        bool              `json:"canAnswer"`
	AnswerReason     string            `json:"answerReason,omitempty"`
}

// ReviewCardData 是审阅结果卡：durable 结论字段与（仅本进程已知时的）真实分片进度。
type ReviewCardData struct {
	PackageID    string        `json:"packageId"`
	ArtifactSHA  string        `json:"artifactSha"`
	ReviewMember string        `json:"reviewMember,omitempty"`
	RuleDigest   string        `json:"ruleDigest,omitempty"`
	Verdict      string        `json:"verdict"`
	Summary      string        `json:"summary,omitempty"`
	Issues       []agent.Issue `json:"issues,omitempty"`
	ReviewPassed bool          `json:"reviewPassed"`
	Gate         GateProgress  `json:"gate"`
}

// GateProgress 是 ReviewGate 的只读进度投影；Known=false 时不得给出 0/N 或「已收齐」的假象。
type GateProgress struct {
	Known         bool            `json:"known"`
	Status        string          `json:"status"`
	Complete      bool            `json:"complete"`
	Approved      bool            `json:"approved"`
	Reason        string          `json:"reason,omitempty"`
	MissingShards []string        `json:"missingShards,omitempty"`
	FailedShards  []string        `json:"failedShards,omitempty"`
	HumanShards   []string        `json:"humanShards,omitempty"`
	Shards        []ShardProgress `json:"shards,omitempty"`
}

// ShardProgress 是单个审阅分片槽位的只读进度；不包含 Raw/Result 原文或原始敏感事件。
type ShardProgress struct {
	ShardID    string   `json:"shardId"`
	Member     string   `json:"member,omitempty"`
	RequiredAC []string `json:"requiredAc,omitempty"`
	State      string   `json:"state"`
	Retries    int      `json:"retries"`
	Diagnostic string   `json:"diagnostic,omitempty"`
}

// ApprovalCardData 是人工复核候选卡的只读字段；Gate 已知时只看当前 gate 的失败证据，
// Gate 未知时才用 durable LastIssues blocker 保守阻断，旧候选/旧轮次的 issues 不得误拦当前候选。
type ApprovalCardData struct {
	PackageID        string `json:"packageId"`
	CandidateSHA     string `json:"candidateSha"`
	GateComplete     bool   `json:"gateComplete"`
	GatePass         bool   `json:"gatePass"`
	ManualOnly       bool   `json:"manualOnly"`
	EvidenceRequired bool   `json:"evidenceRequired"`
	BlockerBlocked   bool   `json:"blockerBlocked"`
}

// MergeCardData 是待确认/已发布合并卡的只读字段；P4a 不会登记 pending，也不执行合并。
type MergeCardData struct {
	PackageID      string `json:"packageId"`
	CandidateSHA   string `json:"candidateSha"`
	ExpectedDigest string `json:"expectedDigest,omitempty"`
	Pending        bool   `json:"pending"`
	ManualOnly     bool   `json:"manualOnly"`
	MergeCommit    string `json:"mergeCommit,omitempty"`
	Published      bool   `json:"published"`
	WorkMode       string `json:"workMode"`
}

// AbandonCardData 是等待停止证据/已放弃等待卡的只读字段；未证实的停止永不映射为安全停止。
type AbandonCardData struct {
	StepID        string   `json:"stepId"`
	MemberID      string   `json:"memberId,omitempty"`
	StepStatus    string   `json:"stepStatus"`
	StopProven    bool     `json:"stopProven"`
	Abandoned     bool     `json:"abandoned"`
	Warning       string   `json:"warning,omitempty"`
	ScopeIntentID string   `json:"scopeIntentId,omitempty"`
	UnknownScopes []string `json:"unknownScopes,omitempty"`
}

// buildCards 从 Engine 内存中的 RunState/SessionState/reviewGates 构建全部卡片。
// 它不执行 Git、不调用模型；除 abandon 动作 claims 需向 ScopeManager 只读核对真实取消 tombstone
// （不使用 Git、不改变状态）外，只投影内存状态；输出按固定 Kind 顺序再按 ID 稳定排序，并按 ID 去重。
func (e *Engine) buildCards() []Card {
	runIDs := make([]string, 0, len(e.runs))
	for id := range e.runs {
		runIDs = append(runIDs, id)
	}
	sort.Strings(runIDs)
	var out []Card
	for _, id := range runIDs {
		st := e.runs[id]
		if st == nil {
			continue
		}
		out = append(out, e.buildRunCards(st, e.sessions[st.SessionID])...)
	}
	if len(out) == 0 {
		return nil
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := cardKindRank(out[i].Kind), cardKindRank(out[j].Kind)
		if ri != rj {
			return ri < rj
		}
		return out[i].ID < out[j].ID
	})
	seen := make(map[string]bool, len(out))
	dedup := make([]Card, 0, len(out))
	for _, c := range out {
		if c.ID == "" || seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		dedup = append(dedup, c)
	}
	return dedup
}

// cardKindRank 固定 UI 展示顺序：question → abandon → approval → merge → review。
func cardKindRank(kind string) int {
	switch kind {
	case CardKindQuestion:
		return 0
	case CardKindAbandon:
		return 1
	case CardKindApproval:
		return 2
	case CardKindMerge:
		return 3
	case CardKindReview:
		return 4
	default:
		return 99
	}
}

func (e *Engine) buildRunCards(st *RunState, sess *SessionState) []Card {
	var cards []Card
	for _, req := range st.Questions {
		if c, ok := buildQuestionCard(st, sess, req); ok {
			cards = append(cards, c)
		}
	}
	manual := frozenWorkManual(st, sess)
	for _, pkgID := range sortedPackageIDs(st) {
		pkg := st.Packages[pkgID]
		if pkg == nil {
			continue
		}
		gs := e.reviewGateStateFor(st, pkg)
		gate := e.gateProgressFor(st, sess, pkg, gs)
		if c, ok := buildReviewCard(st, sess, pkg, gate, gs != nil); ok {
			cards = append(cards, c)
		}
		if manual {
			if c, ok := buildApprovalCard(st, pkg, gate); ok {
				cards = append(cards, c)
			}
			if c, ok := buildMergeCard(st, pkg); ok {
				cards = append(cards, c)
			}
		}
	}
	cards = append(cards, e.buildAbandonCards(st, sess)...)
	return cards
}

// frozenWorkManual 只从冻结合并配置判断 work=manual；配置解析失败或 work=auto 都不产生人工动作卡。
func frozenWorkManual(st *RunState, sess *SessionState) bool {
	fm, err := frozenRunMerge(st, sess)
	return err == nil && fm.Work == MergeModeManual
}

func sortedPackageIDs(st *RunState) []string {
	ids := make([]string, 0, len(st.Packages))
	for id := range st.Packages {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// buildQuestionCard 投影一张问题卡：题面/答案/blocking 规则不变；CanAnswer/AnswerReason 与
// questions.answer 的接受判据（questionAnswerable）一致。只有 pending 卡声明 answer 动作，
// 可答时 Enabled=true，否则为 disabled+原因；answered/superseded 不声明任何动作，绝不提供再次回答入口。
func buildQuestionCard(st *RunState, sess *SessionState, req QuestionRequest) (Card, bool) {
	if req.ID == "" {
		return Card{}, false
	}
	switch req.Status {
	case questionPending, questionAnswered, questionSuperseded:
	default:
		return Card{}, false
	}
	qs := cloneQuestions(req.Questions)
	blocking := questionsBlocking(qs)
	canAnswer, answerReason := questionAnswerable(st, sess, req)
	card := Card{
		ID:        "card-" + req.ID,
		Kind:      CardKindQuestion,
		SessionID: st.SessionID,
		RunID:     st.ID,
		StepID:    req.StepID,
		MemberID:  string(req.MemberID),
		Status:    req.Status,
		Blocking:  req.Status == questionPending && blocking,
		Title:     "待回答问题",
		Summary:   fmt.Sprintf("共 %d 个问题，其中 %d 个阻塞", len(qs), countBlockingQuestions(qs)),
		Question: &QuestionCardData{
			RequestID:        req.ID,
			Digest:           req.Digest,
			Questions:        qs,
			Answers:          cloneAnswers(req.Answers),
			Answered:         req.Status == questionAnswered,
			AnsweredActionID: req.AnswerActionID,
			AnswerStepID:     req.AnswerStepID,
			CanAnswer:        canAnswer,
			AnswerReason:     answerReason,
		},
	}
	switch req.Status {
	case questionPending:
		// pending 一律声明 answer 动作：可答 enabled，不可答 disabled + 与 AnswerReason 相同的真实原因；
		// 让 UI 能解释“为什么现在不能答”，而不是凭空隐藏或启用一个必被拒绝的按钮。
		card.Actions = []CardAction{{
			Action: CardActionAnswer, Label: "提交回答", CommandKind: CmdQuestionAnswer,
			Enabled: canAnswer, Reason: answerReason, Dangerous: false,
		}}
	case questionAnswered:
		card.Title = "已回答问题"
	case questionSuperseded:
		card.Title = "已过期问题"
		card.Reason = "已被同一 run 的新问题批次取代（历史保留，不再等待回答）"
	}
	return card, true
}

func countBlockingQuestions(qs []agent.Question) int {
	n := 0
	for _, q := range qs {
		if q.Blocking {
			n++
		}
	}
	return n
}

func questionsBlocking(qs []agent.Question) bool {
	for _, q := range qs {
		if q.Blocking {
			return true
		}
	}
	return false
}

// reviewGateStateFor 只读取已存在的内存闸门；不会为构建卡片触发真实 Git 核验或新建闸门。
func (e *Engine) reviewGateStateFor(st *RunState, pkg *PackageState) *reviewGateState {
	if e.reviewGates == nil {
		return nil
	}
	return e.reviewGates[reviewGateKey(st.ID, pkg.ID)]
}

// reviewGateKnown 仅在内存闸门存在、候选一致、冻结规则一致且解析后的槽位配置仍与持久化配置一致时为 true。
func (e *Engine) reviewGateKnown(st *RunState, sess *SessionState, pkg *PackageState, gs *reviewGateState) (bool, string) {
	if gs == nil || gs.gate == nil {
		return false, "本进程没有该候选的真实分片裁定（重启或尚未提交分片）：分片进度未知，需重放或重收全部分片"
	}
	if pkg.ReviewCandidateSHA == "" {
		return false, "工作包没有已核验的候选 SHA（ReviewCandidateSHA 为空）：分片进度未知，不能以内存闸门代替候选绑定"
	}
	if gs.candidate == "" || gs.candidate != pkg.ReviewCandidateSHA {
		return false, fmt.Sprintf("内存闸门的候选 %s 与当前已核验候选 %s 不一致（候选已变更）：分片进度未知，需按当前候选重新提交全部分片",
			shortSHA(gs.candidate), shortSHA(pkg.ReviewCandidateSHA))
	}
	if sess == nil {
		return false, "冻结会话缺失，无法核对分片配置与规则摘要：分片进度未知，需以当前会话配置重新提交全部分片"
	}
	if err := validateShardACCoverage(pkg); err != nil {
		return false, "审阅分片配置已变化或不合法（" + err.Error() + "）：分片进度未知，需按当前配置重新提交全部分片"
	}
	specs, err := resolveReviewShardSpecs(st, pkg, pkg.ReviewCandidateSHA, gs.auditBase, sess.RulesDigest)
	if err != nil {
		return false, "审阅分片配置与内存闸门不一致（" + err.Error() + "）：分片进度未知，需按当前配置重新提交全部分片"
	}
	if gs.ruleDigest != sess.RulesDigest ||
		reviewGateFingerprint(pkg.ReviewCandidateSHA, gs.auditBase, sess.RulesDigest, specs) != gs.fingerprint {
		return false, "冻结规则或审阅分片配置已变化，内存闸门不再匹配：分片进度未知，需重新提交全部分片"
	}
	return true, ""
}

// gateProgressFor 把内存闸门的真实裁定/进度投影为只读 GateProgress；未知时绝不返回 shard 计数。
func (e *Engine) gateProgressFor(st *RunState, sess *SessionState, pkg *PackageState, gs *reviewGateState) GateProgress {
	known, why := e.reviewGateKnown(st, sess, pkg, gs)
	if !known {
		return GateProgress{Known: false, Status: "unknown", Reason: why}
	}
	dec := gs.gate.Decision()
	shards := gs.gate.Progress()
	complete := dec.Status == GateApproved && dec.Approved && dec.CanPublish &&
		len(gs.specs) > 0 && len(dec.Fragments) == len(gs.specs) && allShardProgressValid(shards)
	return GateProgress{
		Known:         true,
		Status:        string(dec.Status),
		Complete:      complete,
		Approved:      complete,
		Reason:        dec.Reason,
		MissingShards: cloneStrings(dec.MissingShards),
		FailedShards:  cloneStrings(dec.FailedShards),
		HumanShards:   cloneStrings(dec.HumanShards),
		Shards:        shards,
	}
}

func allShardProgressValid(shards []ShardProgress) bool {
	for _, s := range shards {
		if s.State != string(ShardSlotValid) {
			return false
		}
	}
	return len(shards) > 0
}

func reviewCardVerdict(pkg *PackageState, gate GateProgress) string {
	if gate.Known {
		switch gate.Status {
		case string(GateApproved):
			return "pass"
		case string(GateBlocked):
			return "fail"
		case string(GateIncomplete):
			return "incomplete"
		case string(GateNeedHuman):
			return "need-human"
		default:
			return "unknown"
		}
	}
	if pkg.ReviewPassed {
		return "pass"
	}
	if len(pkg.LastIssues) > 0 {
		return "fail"
	}
	return "unknown"
}

func buildReviewCard(st *RunState, sess *SessionState, pkg *PackageState, gate GateProgress, hasGate bool) (Card, bool) {
	// 只有真实内存闸门/durable 结论/审阅问题/已批准候选才发 review 卡；仅有 ReviewCandidateSHA
	// （例如闸门初始化失败或重启后只剩候选）不是审阅结论，不得伪装成「审阅结果」卡。
	if !hasGate && !pkg.ReviewPassed && len(pkg.LastIssues) == 0 && pkg.ApprovedSHA == "" {
		return Card{}, false
	}
	artifact := pkg.ApprovedSHA
	if artifact == "" {
		artifact = pkg.ReviewCandidateSHA
	}
	verdict := reviewCardVerdict(pkg, gate)
	var summary string
	if !gate.Known {
		// 分片裁定已丢失：pkg.Reason 只能作为上次裁定的历史文案，不能把旧分片级「未收齐/缺失」
		// 当作当前进度；明确加前缀（无 durable 摘要时直接用 Gate 的未知原因）。
		if pkg.Reason != "" {
			summary = "上次裁定（分片进度已丢失）：" + pkg.Reason
		} else {
			summary = gate.Reason
		}
	} else {
		summary = pkg.Reason
		if summary == "" {
			switch {
			case gate.Reason != "":
				summary = gate.Reason
			case verdict == "pass":
				summary = "审查通过"
			case verdict == "fail":
				summary = "审查未通过"
			default:
				summary = "尚无持久化审阅摘要"
			}
		}
	}
	ruleDigest := ""
	if sess != nil {
		ruleDigest = sess.RulesDigest
	}
	card := Card{
		ID:        "card-review-" + st.ID + "-" + pkg.ID + "-" + cardSHAKey(artifact),
		Kind:      CardKindReview,
		SessionID: st.SessionID,
		RunID:     st.ID,
		PackageID: pkg.ID,
		MemberID:  string(pkg.ReviewMember),
		Status:    verdict,
		Title:     "审阅结果",
		Summary:   summary,
		Review: &ReviewCardData{
			PackageID:    pkg.ID,
			ArtifactSHA:  artifact,
			ReviewMember: string(pkg.ReviewMember),
			RuleDigest:   ruleDigest,
			Verdict:      verdict,
			Summary:      summary,
			Issues:       reviewIssuesForCard(pkg, gate),
			ReviewPassed: pkg.ReviewPassed,
			Gate:         gate,
		},
	}
	if !gate.Known {
		card.Reason = gate.Reason
	}
	return card, true
}

// reviewIssuesForCard 只展示与当前审阅状态一致的 issues：
//   - Gate 已知且 blocked：展示当前 GateBlocked 聚合写入 pkg.LastIssues 的本次 blocker/fail 证据；
//   - Gate 已知但 approved/incomplete/need-human：不把 pkg.LastIssues（可能是旧候选或更早轮次）当当前结论；
//   - Gate 未知：只能展示 durable LastIssues，并配合「上次裁定」Summary/未知 Gate 作为历史证据。
func reviewIssuesForCard(pkg *PackageState, gate GateProgress) []agent.Issue {
	if gate.Known && gate.Status != string(GateBlocked) {
		return nil
	}
	return cloneIssues(pkg.LastIssues)
}

func approvalBlockerBlocked(pkg *PackageState, gate GateProgress) bool {
	// Gate 仍已知时只信当前 Gate 的失败/blocker 证据：旧候选残留的 LastIssues 不得误拒新候选。
	if gate.Known {
		return len(gate.FailedShards) > 0 || gate.Status == string(GateBlocked)
	}
	// Gate 已丢失（重启/候选变化）时，durable LastIssues 的 blocker 是唯一可用的保守阻断证据。
	for _, iss := range pkg.LastIssues {
		if iss.Severity == "blocker" {
			return true
		}
	}
	return false
}

func buildApprovalCard(st *RunState, pkg *PackageState, gate GateProgress) (Card, bool) {
	if pkg.ReviewCandidateSHA == "" {
		return Card{}, false
	}
	switch pkg.Status {
	case PkgPassed, PkgPublished, PkgDone:
		return Card{}, false
	}
	// 已有完整通过的真实裁定就不应再要求人工接管；此时（若状态为 passed）由 merge 卡只读展示。
	if gate.Known && gate.Complete {
		return Card{}, false
	}
	blocked := approvalBlockerBlocked(pkg, gate)
	title := "待人工复核"
	summary := fmt.Sprintf("工作包 %s 尚未完整通过审查，候选 %s 可供人工复核（当前只读）", pkg.ID, shortSHA(pkg.ReviewCandidateSHA))
	if blocked {
		summary = fmt.Sprintf("工作包 %s 存在未通过/blocker 证据，候选 %s 不允许直接人工放行（当前只读）", pkg.ID, shortSHA(pkg.ReviewCandidateSHA))
	}
	reason := "P4c 尚未接线：人工复核放行（manual.approve）未实现，当前只读，不提供可执行动作"
	if blocked {
		reason += "；gate 或 LastIssues 存在 blocker/失败分片，人工放行亦不允许覆盖"
	}
	if !gate.Known {
		reason += "；本进程无该候选的真实分片裁定，GateComplete/GatePass 按未知为 false"
	}
	card := Card{
		ID:        "card-approval-" + st.ID + "-" + pkg.ID + "-" + pkg.ReviewCandidateSHA,
		Kind:      CardKindApproval,
		SessionID: st.SessionID,
		RunID:     st.ID,
		PackageID: pkg.ID,
		Status:    pkg.Status,
		Title:     title,
		Summary:   summary,
		Reason:    reason,
		Approval: &ApprovalCardData{
			PackageID:        pkg.ID,
			CandidateSHA:     pkg.ReviewCandidateSHA,
			GateComplete:     gate.Known && gate.Complete,
			GatePass:         gate.Known && gate.Complete && gate.Approved,
			ManualOnly:       false,
			EvidenceRequired: !(gate.Known && gate.Complete && gate.Approved),
			BlockerBlocked:   blocked,
		},
	}
	return card, true
}

func buildMergeCard(st *RunState, pkg *PackageState) (Card, bool) {
	if pkg.Status != PkgPassed && pkg.Status != PkgPublished {
		return Card{}, false
	}
	published := pkg.Status == PkgPublished
	candidate := pkg.ApprovedSHA
	title := "待确认合并"
	summary := fmt.Sprintf("工作包 %s 审查通过（work=manual），等待用户确认合并", pkg.ID)
	reason := "尚未登记待验收候选（P4c 接线）；当前只读展示，不可合并"
	if published {
		title = "已发布（只读）"
		summary = fmt.Sprintf("工作包 %s 已发布（work=manual）", pkg.ID)
		reason = ""
		if pkg.MergeCommit == "" {
			reason = "状态为 published，但没有 MergeCommit 记录（旧 package.publish 只做状态确认）；不能据此确认存在真实 Git 合并提交"
		}
	} else if candidate == "" {
		reason += "；未记录 ApprovedSHA，无法绑定精确候选"
	}
	card := Card{
		ID:        "card-merge-" + st.ID + "-" + pkg.ID + "-" + cardSHAKey(candidate),
		Kind:      CardKindMerge,
		SessionID: st.SessionID,
		RunID:     st.ID,
		PackageID: pkg.ID,
		Status:    pkg.Status,
		Title:     title,
		Summary:   summary,
		Reason:    reason,
		Merge: &MergeCardData{
			PackageID:      pkg.ID,
			CandidateSHA:   candidate,
			ExpectedDigest: "",
			Pending:        false,
			ManualOnly:     false,
			MergeCommit:    pkg.MergeCommit,
			Published:      published,
			WorkMode:       MergeModeManual,
		},
	}
	return card, true
}

// buildAbandonCards 只对真实等待/未证实停止的步骤发出放弃等待卡；正常 running 不会仅因持写域而被当成等待停止。
func (e *Engine) buildAbandonCards(st *RunState, sess *SessionState) []Card {
	ids := make([]string, 0, len(st.Steps))
	for id := range st.Steps {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var cards []Card
	for _, id := range ids {
		step := st.Steps[id]
		if step == nil {
			continue
		}
		ab := latestAbandonmentForStep(st, step)
		if ab == nil && !abandonWaiting(step, sess) {
			continue
		}
		facts := step.StopFacts
		stopProven := facts != nil && facts.ProvenStopped() && step.WriteState != WriteWritten
		abandoned := ab != nil || step.Status == StepAbandoned
		warning := abandonWarning(step, ab, stopProven)
		var unknown []string
		if facts != nil {
			unknown = cloneStrings(facts.UnknownScopes)
		}
		title := "等待停止证据"
		if abandoned {
			title = "已放弃等待停止"
		} else if stopProven {
			title = "停止证据已证实"
		}
		card := Card{
			ID:        "card-abandon-" + st.ID + "-" + step.ID,
			Kind:      CardKindAbandon,
			SessionID: st.SessionID,
			RunID:     st.ID,
			StepID:    step.ID,
			MemberID:  string(step.MemberID),
			Status:    step.Status,
			Title:     title,
			Summary:   fmt.Sprintf("步骤 %s（成员 %s，类型 %s）状态 %s", step.ID, step.MemberID, step.Kind, step.Status),
			Reason:    warning,
			Abandon: &AbandonCardData{
				StepID:        step.ID,
				MemberID:      string(step.MemberID),
				StepStatus:    step.Status,
				StopProven:    stopProven,
				Abandoned:     abandoned,
				Warning:       warning,
				ScopeIntentID: scopeIntentID(step),
				UnknownScopes: unknown,
			},
		}
		// 只有“真实取消请求 + 仍处于 cancelling 的 scope 墓碑 + 停止未证实 + 未放弃”才启用放弃等待：
		// 重启中断/从未取消/无墓碑/已放弃/停止已证实的卡一律 disabled 并给出真实原因，绝不误报可放弃。
		if enabled, why := e.abandonActionClaim(step, sess, ab, stopProven); enabled {
			card.Actions = []CardAction{{
				Action: CardActionAbandon, Label: "放弃等待", CommandKind: CmdAbandonStop,
				Enabled: true, Dangerous: true,
			}}
		} else {
			card.Actions = []CardAction{{
				Action: CardActionAbandon, Label: "放弃等待", CommandKind: CmdAbandonStop,
				Enabled: false, Reason: why, Dangerous: true,
			}}
		}
		cards = append(cards, card)
	}
	return cards
}

// abandonActionClaim 判断现有 cmdAbandonStop 的“放弃等待”动作对该卡是否真实可接受且不会误导：
// 仅当步骤已被真实取消请求（CancelRequested，非重启中断）、仍在等待停止、scope 墓碑处于 cancelling 阶段、
// 停止尚未证实且尚未 Abandoned 时启用。cmdAbandonStop 不会消除墓碑/写域锁/成员锁；本判据不改变其语义，
// 只确保卡片不提供一个会新建伪墓碑或重复放弃的 enabled 按钮。
func (e *Engine) abandonActionClaim(step *Step, sess *SessionState, ab *Abandonment, stopProven bool) (bool, string) {
	if ab != nil || step.Status == StepAbandoned {
		return false, "已放弃等待：原 tombstone 与写域阻断仍保留，卡片仅只读展示，不提供重复放弃动作"
	}
	if stopProven {
		return false, "停止证据已证实，无需放弃等待；仅只读展示"
	}
	if !abandonWaiting(step, sess) {
		return false, "步骤当前不在等待停止/未证实停止状态，不提供放弃等待动作"
	}
	if !step.CancelRequested {
		return false, "该步骤没有真实的取消请求与未证实停止 tombstone（例如重启中断的步骤）：不启用放弃等待，避免把未取消的步骤当作已放弃"
	}
	if e.scopes == nil {
		return false, "ScopeManager 不可用，无法核对真实取消 tombstone；不启用放弃等待"
	}
	ts, ok, err := e.scopes.Tombstone(scopeIntentID(step))
	if err != nil {
		return false, "读取真实取消 tombstone 失败，无法确认放弃等待目标：不启用放弃等待（" + err.Error() + "）"
	}
	if !ok || ts.Phase != ScopePhaseCancelling {
		return false, "该步骤没有处于 cancelling 的真实取消 tombstone（重启中断/未建立写域预留或已进入其它阶段）：不启用放弃等待"
	}
	return true, ""
}

func latestAbandonmentForStep(st *RunState, step *Step) *Abandonment {
	var match *Abandonment
	intentID := scopeIntentID(step)
	for i := range st.Abandonments {
		ab := &st.Abandonments[i]
		if ab.StepID == step.ID || (ab.StepID == "" && ab.TombstoneID == intentID) {
			match = ab
		}
	}
	return match
}

// abandonWaiting 判断是否处于真实等待停止/未证实停止：显式放弃、取消在途、重启中断或未证实停止的成员锁。
func abandonWaiting(step *Step, sess *SessionState) bool {
	switch step.Status {
	case StepCancelling, StepInterrupted, StepAbandoned:
		return true
	case StepCancelled:
		proven := step.StopFacts != nil && step.StopFacts.ProvenStopped() && step.WriteState != WriteWritten
		if proven {
			return false
		}
		// 排队步骤从未启动（无线程/工具/副作用）：取消它不需要等待停止证据，不产生 abandon 卡。
		if step.StartedAt.IsZero() && step.WriteState == WriteNone {
			return false
		}
		return true
	}
	if step.CancelRequested {
		return true
	}
	if sess != nil {
		if mb, ok := sess.Bindings[string(step.MemberID)]; ok && mb.Locked && mb.LockedStepID == step.ID {
			return true
		}
	}
	return false
}

func abandonWarning(step *Step, ab *Abandonment, stopProven bool) string {
	if ab != nil {
		w := fmt.Sprintf("用户放弃等待：原写域与 Unknown 阻断仍然有效。原因：%s（操作者：%s）", ab.Reason, ab.Actor)
		if !stopProven {
			w += "；停止未证实，不能视为安全停止"
		}
		return w
	}
	if stopProven {
		return ""
	}
	if step.StopFacts == nil {
		return "尚无持久化停止事实，停止未证实；写域墓碑与成员锁仍阻断，不能视为安全停止"
	}
	d := EvaluateStopProof(*step.StopFacts)
	msg := "停止未证实"
	if len(d.Missing) > 0 {
		msg += "：缺少 " + strings.Join(d.Missing, "、")
	}
	if len(d.Reasons) > 0 {
		msg += "；" + strings.Join(d.Reasons, "；")
	}
	if step.WriteState == WriteWritten {
		msg += "；取消后仍观察到代码写入（WriteState=written）"
	}
	return msg + "；写域墓碑与成员锁仍阻断，不能视为安全停止"
}

// applyQuestionsFromStep 只解析本次步骤刚收集到权威 handoff 的 ArtifactRecord 里的 questions.json。
// 它不读其它成员旧 outbox；同一请求重放幂等；新批次把同 run 旧的 pending 标 superseded（保留历史）。
// 无效 questions 不建卡：置 st.NeedsHuman/Reason 并写真实原因的 system feed。
func (e *Engine) applyQuestionsFromStep(st *RunState, step *Step) error {
	if st == nil || step == nil || step.WorkPackageID != "" || !step.ReadOnly {
		return nil
	}
	switch step.Kind {
	case StepKindInitial, StepKindContinue, StepKindResume, StepKindColdStart:
	default:
		return nil
	}
	arts := make([]ArtifactRecord, 0)
	for _, rec := range step.Artifacts {
		if filepath.Base(rec.Name) == "questions.json" {
			arts = append(arts, rec)
		}
	}
	if len(arts) == 0 {
		return nil
	}
	sort.SliceStable(arts, func(i, j int) bool {
		if arts[i].Name != arts[j].Name {
			return arts[i].Name < arts[j].Name
		}
		return arts[i].Path < arts[j].Path
	})
	type parsedQuestions struct {
		questions []agent.Question
		digest    string
		requestID string
	}
	parsed := make([]parsedQuestions, 0, len(arts))
	for _, rec := range arts {
		if rec.StepID != "" && rec.StepID != step.ID {
			return e.markQuestionsInvalid(st, step, fmt.Sprintf("产物 %s 的 StepID=%s 不属于当前步骤 %s", rec.Name, rec.StepID, step.ID))
		}
		raw, err := os.ReadFile(rec.Path)
		if err != nil {
			return e.markQuestionsInvalid(st, step, fmt.Sprintf("读取权威 handoff 产物 %s 失败: %v", rec.Name, err))
		}
		digest := QuestionsDigest(raw)
		if rec.SHA256 != digest {
			return e.markQuestionsInvalid(st, step, fmt.Sprintf("产物 %s 的 SHA256 与 ArtifactRecord 不一致（记录 %q，实际 %s）", rec.Name, rec.SHA256, digest))
		}
		qs, verr := parseQuestions(raw)
		if verr != nil {
			return e.markQuestionsInvalid(st, step, verr.Error())
		}
		parsed = append(parsed, parsedQuestions{
			questions: qs,
			digest:    digest,
			requestID: questionRequestID(st.ID, step.ID, digest),
		})
	}
	for _, pf := range parsed {
		exists := false
		for _, existing := range st.Questions {
			if existing.ID == pf.requestID {
				exists = true
				break
			}
		}
		if exists {
			continue
		}
		for i := range st.Questions {
			if st.Questions[i].Status == questionPending {
				st.Questions[i].Status = questionSuperseded
			}
		}
		st.Questions = append(st.Questions, QuestionRequest{
			ID:        pf.requestID,
			StepID:    step.ID,
			MemberID:  step.MemberID,
			Digest:    pf.digest,
			Questions: cloneQuestions(pf.questions),
			Blocking:  questionsBlocking(pf.questions),
			Status:    questionPending,
			CreatedAt: nowUTC(),
		})
	}
	return nil
}

// questionRequestID 是稳定请求 ID：q- + sha256(runID\0stepID\0digest) 前 16 个 hex 字符，不依赖 e.seq。
func questionRequestID(runID, stepID, digest string) string {
	sum := sha256.Sum256([]byte(runID + "\x00" + stepID + "\x00" + digest))
	return "q-" + hex.EncodeToString(sum[:])[:16]
}

func parseQuestions(raw []byte) ([]agent.Question, error) {
	var parsed agent.Questions
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("JSON 解析失败: %w", err)
	}
	if err := validateQuestions(parsed.Questions); err != nil {
		return nil, err
	}
	qs := cloneQuestions(parsed.Questions)
	// 选项在此按 trim 规范化后保存（卡片/ValidateQuestionAnswers/prompt 都用规范化值）：ValidateQuestionAnswers
	// 用 TrimSpace 后的答案与选项全等比较，若保存原样带首尾空白的选项，答案将永远无法匹配。raw 原文与
	// QuestionsDigest 仍按 questions.json 原字节校验，不改摘要。
	for i := range qs {
		for j := range qs[i].Options {
			qs[i].Options[j] = strings.TrimSpace(qs[i].Options[j])
		}
	}
	return qs, nil
}

// validateQuestions 校验 questions.json 的结构：非空列表、非空唯一 ID、非空 text、选项 trim 后不含空项。
// 选项的首尾空白由 parseQuestions 在通过校验后规范化为 trim 值（见上）。
func validateQuestions(qs []agent.Question) error {
	if len(qs) == 0 {
		return fmt.Errorf("问题列表为空")
	}
	seen := make(map[string]int, len(qs))
	for i, q := range qs {
		if strings.TrimSpace(q.ID) == "" {
			return fmt.Errorf("第 %d 个问题缺少 id", i+1)
		}
		if first, dup := seen[q.ID]; dup {
			return fmt.Errorf("问题 ID 重复: %s（第 %d 与第 %d 项）", q.ID, first, i+1)
		}
		seen[q.ID] = i + 1
		if strings.TrimSpace(q.Text) == "" {
			return fmt.Errorf("问题 %s 缺少 text", q.ID)
		}
		for j, opt := range q.Options {
			if strings.TrimSpace(opt) == "" {
				return fmt.Errorf("问题 %s 的 options 第 %d 项为空", q.ID, j+1)
			}
		}
	}
	return nil
}

func (e *Engine) markQuestionsInvalid(st *RunState, step *Step, cause string) error {
	reason := "questions.json 无效: " + cause
	st.NeedsHuman = true
	st.Reason = reason
	refs := feedRefs(step.ID, "detail:"+st.ID)
	m := FeedProjector{}.System(st.ID, "questions-invalid", reason, refs)
	m = feedMessageWithID(m, "feed-system-questions-invalid-"+step.ID+"-"+feedFactHash(reason))
	if err := e.appendFeedMessage(st, m, string(step.MemberID)); err != nil {
		return fmt.Errorf("questions.json 无效系统消息未落盘: %w", err)
	}
	return nil
}

func cardSHAKey(sha string) string {
	if sha == "" {
		return "NO_SHA"
	}
	return sha
}

func cloneQuestions(in []agent.Question) []agent.Question {
	if in == nil {
		return nil
	}
	out := make([]agent.Question, len(in))
	for i, q := range in {
		q.Options = cloneStrings(q.Options)
		out[i] = q
	}
	return out
}

func cloneIssues(in []agent.Issue) []agent.Issue {
	if in == nil {
		return nil
	}
	out := make([]agent.Issue, len(in))
	copy(out, in)
	return out
}

func cloneAnswers(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
