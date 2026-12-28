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
	// CardKindReview 是审阅证据与分片进度的展示卡；P4d 起可声明唯一 retry 动作（rework.retry）。
	CardKindReview = "review"
	// CardKindApproval 是 work=manual 下待人工复核候选卡；P4c-2 起声明 approve 动作（manual.approve），
	// P4d-2 起同一卡还声明 rework（manual.rework）人工打回动作，两者共存。
	CardKindApproval = "approval"
	// CardKindMerge 是 work=manual 下待确认/已发布合并卡；P4c-1 起待验收 pending 可声明 merge 动作（package.merge），
	// P4d-2 起同一卡还声明 rework（manual.rework）人工打回动作（published 时恒 disabled+真实原因）。
	CardKindMerge = "merge"
	// CardKindAbandon 是等待停止证据/已放弃等待的展示卡。
	CardKindAbandon = "abandon"
)

// 卡片动作名（P4b/P4c 冻结）：UI/workbench 按 Action + CommandKind 匹配，不解析 Label。
const (
	// CardActionAnswer 是问题卡“提交回答”的动作名；CommandKind 为 CmdQuestionAnswer。
	CardActionAnswer = "answer"
	// CardActionAbandon 是放弃等待卡“放弃等待”的动作名；CommandKind 为 CmdAbandonStop（危险动作）。
	CardActionAbandon = "abandon"
	// CardActionApprove 是人工复核卡“人工复核放行”的动作名；CommandKind 为 CmdManualApprove（危险动作），
	// P4d-2 起与同卡的 CardActionRework 共存。
	CardActionApprove = "approve"
	// CardActionMerge 是合并卡“确认合并”的动作名；CommandKind 为 CmdPackageMerge（危险动作），
	// P4d-2 起与同卡的 CardActionRework 共存。
	CardActionMerge = "merge"
	// CardActionRetry 是审阅卡“重试打回”的动作名；CommandKind 为 CmdRetryRework（非危险动作），
	// 仅当打回未发生代码写入且未消耗额度时启用，复用既有 cmdRetryRework。
	CardActionRetry = "retry"
	// CardActionRework 是 approval/merge 卡“人工打回”的动作名（P4d-2）；CommandKind 为 CmdManualRework（危险动作），
	// 需要 Confirmed/Reason/Actor 二次确认；只在冻结 work=manual 的人工卡上与 approve/merge 共存。
	CardActionRework = "rework"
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
	// Actions 只声明当前切片真实有 handler 的动作：question=answer、abandon=abandon、approval=[approve,rework]、
	// merge=[merge,rework]、review=retry（P4d 复用 rework.retry）。disabled 动作必须带真实 Reason，绝不放 enabled 的占位动作。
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
	PackageID     string        `json:"packageId"`
	ArtifactSHA   string        `json:"artifactSha"`
	ReviewMember  string        `json:"reviewMember,omitempty"`
	ReviewMembers []string      `json:"reviewMembers,omitempty"`
	RuleDigest    string        `json:"ruleDigest,omitempty"`
	Verdict       string        `json:"verdict"`
	Summary       string        `json:"summary,omitempty"`
	Issues        []agent.Issue `json:"issues,omitempty"`
	ReviewPassed  bool          `json:"reviewPassed"`
	Gate          GateProgress  `json:"gate"`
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
			// P4c 互斥：同包一旦发 merge 卡（passed/awaiting-acceptance/published/已登记 pending 的 needs-human，
			// 含 merge 被 blocker/上下文缺失禁用的情形）就不再发 approval 卡；只有没有 merge 卡时才允许人工
			// 复核放行（无 pending 的 reviewing/needs-human 缺片/过期/need-human 场景）。
			if c, ok := buildMergeCard(st, sess, pkg, gate); ok {
				cards = append(cards, c)
			} else if c, ok := buildApprovalCard(st, sess, pkg, gate); ok {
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
	// 真实内存闸门/durable 结论/审阅问题/已批准候选才发 review 卡；仅有 ReviewCandidateSHA
	// （例如闸门初始化失败或重启后只剩候选）不是审阅结论，不得伪装成「审阅结果」卡。
	// P4d 起，未消耗的可重试打回或排队/进行中的打回也需要 review 卡作为唯一 retry 动作的宿主；
	// 这类「仅 retry 宿主」卡没有审阅证据时仍保守为 verdict=unknown/Gate.Known=false，不伪造 pass/进度。
	hasReviewEvidence := pkg.ReviewPassed || len(pkg.LastIssues) > 0 || pkg.ApprovedSHA != ""
	if !hasGate && !hasReviewEvidence && !pkg.RetryableRework && pkg.PendingRework == nil {
		return Card{}, false
	}
	artifact := pkg.ApprovedSHA
	if artifact == "" {
		artifact = pkg.ReviewCandidateSHA
	}
	verdict := reviewCardVerdict(pkg, gate)
	var summary string
	if !gate.Known {
		// 分片裁定已丢失：pkg.Reason 不一定是审阅裁定（打回未写入/派生失败等轮次状态也会写它）。
		// 只有 durable 审阅证据存在且当前不是 retry 宿主状态时，才把 pkg.Reason 当作「上次裁定」并加前缀；
		// 无审阅证据时只用 Gate 的未知原因，不能把打回文案冒充审阅结论或伪造 pass/收齐进度。
		switch {
		case !hasReviewEvidence:
			summary = gate.Reason
			if summary == "" {
				summary = "尚无审阅证据（分片进度未知）；仅展示打回 retry 状态，不声称审查通过或已收齐"
			}
		case pkg.RetryableRework || pkg.PendingRework != nil:
			switch {
			case pkg.ReviewPassed:
				summary = "上次裁定（分片进度已丢失）：审查通过"
			case len(pkg.LastIssues) > 0:
				summary = "上次裁定（分片进度已丢失）：审查未通过（durable issues 见下）"
			case pkg.ApprovedSHA != "":
				summary = "已记录批准候选（分片进度已丢失）：当前不能展示收齐进度"
			default:
				summary = gate.Reason
			}
		case pkg.Reason != "":
			summary = "上次裁定（分片进度已丢失）：" + pkg.Reason
		default:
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
	var reviewMembers []string
	if len(pkg.ReviewMembers) > 0 {
		reviewMembers = make([]string, len(pkg.ReviewMembers))
		for i, m := range pkg.ReviewMembers {
			reviewMembers[i] = string(m)
		}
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
			PackageID:     pkg.ID,
			ArtifactSHA:   artifact,
			ReviewMember:  string(pkg.ReviewMember),
			ReviewMembers: reviewMembers,
			RuleDigest:    ruleDigest,
			Verdict:       verdict,
			Summary:       summary,
			Issues:        reviewIssuesForCard(pkg, gate),
			ReviewPassed:  pkg.ReviewPassed,
			Gate:          gate,
		},
	}
	if !gate.Known {
		card.Reason = gate.Reason
	}
	// 每张 review 卡都声明唯一 retry 动作：enabled 只取决于本地可重试判据，disabled 时保留并给出真实原因；
	// 该动作非危险（不二次确认），复用既有 cmdRetryRework，不新增语义。
	enabled, claimReason := retryReworkClaim(st, sess, pkg)
	card.Actions = []CardAction{{
		Action: CardActionRetry, Label: "重试打回", CommandKind: CmdRetryRework,
		Enabled: enabled, Reason: claimReason, Dangerous: false,
	}}
	return card, true
}

// retryReworkRunGateReason 返回 run 级准入硬闸门的真实原因（空串表示通过）：
// scheduler.canAdmit 对 st.Finished 恒拒所有步骤，对 st.NeedsHuman 恒拒 rework 步骤；若不先拦，
// rework.retry 会 Accepted=true 派出一个永远无法准入的死队列步骤（run.finish/部分 needs-human 转换并不会清 RetryableRework）。
func retryReworkRunGateReason(st *RunState) string {
	if st == nil {
		return "运行状态缺失，不能重试打回"
	}
	if st.Finished {
		return "run 已结束（finished），不再派打回/重试"
	}
	if st.NeedsHuman {
		why := strings.TrimSpace(st.Reason)
		if why == "" {
			why = "未记录原因"
		}
		return fmt.Sprintf("run 处于 needs-human（原因：%s），不能自动派写者/重试打回；请先人工处理", why)
	}
	return ""
}

// retryReworkPackageGateReason 返回包状态硬闸门的原因（空串表示可重试状态）：
// P4d 唯一正常可重试点是 settlePendingReworkAfterNoWrite 设置的 PkgPending + RetryableRework=true +
// PendingRework==nil + ReviewPassed=false；passed/awaiting-acceptance/needs-human/reviewing/awaiting-review 等
// 状态或 durable ReviewPassed=true 都不能再派打回。PendingDigest/PendingCandidateSHA/PendingManualOnly 不参与
// 本闸门：ManualOnly pending 后到 blocker、自动打回 WriteNone 的合法恢复路径会保留这些字段且包处 PkgPending，
// 若禁用会误禁唯一恢复入口；retry 真实产出新 HEAD 时 invalidateReviewCandidateForNewHead 会清 pending 字段，
// 而旧 pending 在 blocker 下本就不可 merge/approve，不构成 retry 禁忌。
func retryReworkPackageGateReason(pkg *PackageState) string {
	if pkg == nil {
		return "工作包状态缺失，不能重试打回"
	}
	switch pkg.Status {
	case PkgPublished:
		return "工作包已发布（published，只读），不再提供重试打回"
	case PkgDone:
		return "工作包已结束（done），不再提供重试打回"
	case PkgPending:
	default:
		return fmt.Sprintf("工作包当前状态 %q 不是可重试打回的 pending（仅打回未发生代码写入后结算的 pending+RetryableRework 可重试；passed/awaiting-acceptance/needs-human/reviewing/awaiting-review 等均不可）", pkg.Status)
	}
	if pkg.ReviewPassed {
		return "工作包已审查通过（ReviewPassed=true），不再提供重试打回；请走审查通过后的合并/验收流程"
	}
	return ""
}

// retryReworkClaim 是 P4d rework.retry 卡片动作的唯一共享本地判据（卡片 claims 与 cmdRetryRework 的准入前提一致）：
// 仅当 run 未结束/未 needs-human、仍存在未消耗的可重试打回、没有排队/进行中的打回、工作包未发布/结束且
// 处于唯一可重试的 Pending 状态、ReviewPassed=false、打回成员绑定可解析且未锁、
// 且未用满自动打回额度时 Enabled=true。它只读内存状态、不执行 Git，也不改变 handler 的失败归约语义
// （例如直接 API 在成员锁下仍按既有路径失败并归约 needs-human）；disabled 时给出真实原因，绝不 enabled 后空操作。
// 额度与 startReworkAttempt 完全同条件：下一次打回是 ReworkRounds+1，达到上限即不能再派（MaxRounds<=0 同样无额度）。
// 优先级：run 级 Finished/NeedsHuman → Published/Done → PendingRework → !RetryableRework → 其它包状态/ReviewPassed →
// 成员绑定/锁 → 额度。Published/Done 保持在 PendingRework/!Retryable 之前，PendingRework 保持在 !Retryable 之前
// （既有原因稳定）；run 级硬闸门最先给出终止/需人工的真实原因。Pending* 登记字段不参与判定（见上）。
func retryReworkClaim(st *RunState, sess *SessionState, pkg *PackageState) (bool, string) {
	if pkg == nil {
		return false, "工作包状态缺失，不能重试打回"
	}
	if st == nil {
		return false, "运行状态缺失，不能重试打回"
	}
	if why := retryReworkRunGateReason(st); why != "" {
		return false, why
	}
	// Published/Done 先于 PendingRework/!Retryable 返回（保持既有 published-priority 原因）。
	if pkg.Status == PkgPublished || pkg.Status == PkgDone {
		return false, retryReworkPackageGateReason(pkg)
	}
	if pkg.PendingRework != nil {
		return false, fmt.Sprintf("打回步骤 %s 正在排队/进行中，等待当前打回结算后再重试", pkg.PendingRework.StepID)
	}
	if !pkg.RetryableRework {
		return false, "当前没有未消耗的可重试打回（仅当打回未发生代码写入且未消耗额度时可重试）"
	}
	// !RetryableRework 之后才检查其它状态：正常 pass 等非可重试状态仍保留旧的「当前没有未消耗…」原因。
	if why := retryReworkPackageGateReason(pkg); why != "" {
		return false, why
	}
	mb, _, err := frozenMember(sess, pkg.Assignee)
	if err != nil {
		return false, fmt.Sprintf("无法解析打回成员 %s 的冻结绑定：%v", pkg.Assignee, err)
	}
	if mb.Locked {
		lockReason := strings.TrimSpace(mb.LockReason)
		if lockReason == "" {
			lockReason = "成员存在未证实停止锁"
		}
		return false, fmt.Sprintf("打回成员 %s 已被未证实停止锁住：%s；请先处理停止证据/成员锁", pkg.Assignee, lockReason)
	}
	if pkg.ReworkRounds >= st.MaxRounds {
		return false, fmt.Sprintf("已用满 %d 次自动打回额度（当前 ReworkRounds=%d，下一次打回为第 %d 次，超过上限），不能重试打回；需人工处理或调整额度", st.MaxRounds, pkg.ReworkRounds, pkg.ReworkRounds+1)
	}
	return true, ""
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

// durableBlockerBlocked 报告 durable LastIssues 中是否仍有 blocker（唯一失败的 fail 语义由 blocker 承载）。
// 它是人工放行/合并的安全判据：不能因为之后收到新 gate（incomplete/approved）或重启丢掉 gate 内存就被忽略。
func durableBlockerBlocked(pkg *PackageState) bool {
	if pkg == nil {
		return false
	}
	for _, iss := range pkg.LastIssues {
		if iss.Severity == "blocker" {
			return true
		}
	}
	return false
}

// approvalBlockerBlocked 是人工放行/合并的唯一 blocker 判据：当前已知 gate 的 FailedShards/GateBlocked
// **或** durable LastIssues 仍有 blocker 都阻断。review 卡展示仍可用 reviewIssuesForCard（只按当前 gate 展示
// issues），但展示策略不得削弱本安全判据：known/incomplete 新 gate 不能掩盖同候选遗留的 durable blocker。
func approvalBlockerBlocked(pkg *PackageState, gate GateProgress) bool {
	if gate.Known && (len(gate.FailedShards) > 0 || gate.Status == string(GateBlocked)) {
		return true
	}
	return durableBlockerBlocked(pkg)
}

// approvalActionClaim 是 manual.approve 的唯一共享判据（卡片 claims 与 cmdManualApprove 共用）：只依据本地已知状态
// （durable PackageState + 当前 gate 进度，不执行 Git）。Enabled=true 只表示本地前提满足、可尝试提交；真实 Git/
// 所有权/写域/审计仍由 handler 完整重验。handler 先检查同一判据再重验真实 Git，故不会出现 enabled 但必拒。
func approvalActionClaim(st *RunState, pkg *PackageState, gate GateProgress) (bool, string) {
	if pkg == nil {
		return false, "工作包状态缺失，不能人工复核放行"
	}
	// P4d-2：该包存在 PendingManualRework（等待停证/续改中/needs-human）时，旧候选/旧 pending 已失效，禁止人工放行。
	if why := manualReworkBlocksPackageAction(st, pkg, "人工复核放行"); why != "" {
		return false, why
	}
	switch pkg.Status {
	case PkgReviewing, PkgNeedsHuman:
	case PkgAwaitingAcceptance:
		return false, "该候选已登记待验收候选（awaiting-acceptance），请通过 package.merge 确认合并，不再重复人工复核放行"
	case PkgPassed:
		return false, "审查已通过（passed），请通过 package.merge 确认合并，不再需要人工复核放行"
	case PkgPublished:
		return false, "工作包已发布，不再需要人工复核放行"
	case PkgDone:
		return false, "工作包已结束（done），不再需要人工复核放行"
	default:
		return false, fmt.Sprintf("当前状态 %q 不可人工复核放行（仅 reviewing/needs-human 可）", pkg.Status)
	}
	if pkg.ReviewCandidateSHA == "" {
		return false, "没有经真实分片提交核验的候选 ReviewCandidateSHA，不能凭当前 HEAD 授权人工放行"
	}
	if pkg.ReviewPassed {
		return false, "已审查通过（ReviewPassed=true），人工放行只用于未通过候选；请通过 package.merge 确认合并"
	}
	if approvalBlockerBlocked(pkg, gate) {
		return false, "存在 blocker/失败分片（当前 gate 失败证据或 durable LastIssues blocker），人工放行不能覆盖（请先打回/修复后重审）"
	}
	if why := missionContextMissing(st); why != "" {
		return false, why + "：无法核验候选/审计基点/写域，人工放行不可用"
	}
	if pkg.PendingDigest != "" && pkg.PendingCandidateSHA == pkg.ReviewCandidateSHA {
		return false, "该候选已登记待验收（pending），请通过 package.merge 确认合并；未决/冲突时先处理阻塞再重试合并，不重复人工接管"
	}
	if gate.Known && gate.Complete && gate.Approved {
		return false, "已有完整通过的真实分片裁定（gate complete/approved），应通过 package.merge 确认合并，不能以人工证据替代自动通过"
	}
	return true, ""
}

// mergeActionClaim 是 package.merge 的唯一共享本地判据（卡片 claims 与 cmdPackageMerge 共用）：只读 durable
// PackageState + 当前 gate 的失败/blocker 证据，不执行 Git、不读 pending 文件。Enabled=true 表示本地已知前提满足、
// 可尝试提交；handler 还会严格核对 payload 精确 SHA/digest、pending 文件/摘要一致、冻结 work=manual、真实 Git
// 祖先/对账、闭合写域与未决屏障，任何一项不满足都拒绝或 needs-human，绝不 enabled 后空操作。
// blocker（当前失败分片/GateBlocked 或 durable LastIssues blocker）与本地已知 mission 上下文缺失均恒禁用。
func mergeActionClaim(st *RunState, pkg *PackageState, gate GateProgress) (bool, string) {
	if pkg == nil {
		return false, "工作包状态缺失，不能确认合并"
	}
	// P4d-2：该包存在 PendingManualRework 时，旧候选/旧待验收绑定已失效，禁止确认合并（优先给出真实原因）。
	if why := manualReworkBlocksPackageAction(st, pkg, "确认合并"); why != "" {
		return false, why
	}
	if pkg.Status == PkgPublished {
		return false, "工作包已发布（只读），拒绝重复合并"
	}
	// mission 上下文缺失是本地已知的硬前提：即使尚未登记 pending 也应如实说明根因（与 gated pass 登记失败原因一致）。
	if why := missionContextMissing(st); why != "" {
		return false, why + "：不能确认合并（MissionDir/BaseOID/Repo/MissionRef 未就绪或已丢失）"
	}
	// blocker 是最高优先级安全判据：只要当前 gate 失败证据或 durable LastIssues blocker 仍在，无论 pending/状态
	// 是否一致都先以真实 blocker 原因禁用（防止其它一致性拒绝掩盖 blocker，或 blocker 后 gate 重建被忽略）。
	if approvalBlockerBlocked(pkg, gate) {
		return false, "存在 blocker/失败分片（当前 gate 失败证据或 durable LastIssues blocker），人工确认合并不能覆盖；请先打回/修复后重审或重新收齐通过"
	}
	if pkg.PendingDigest == "" || pkg.PendingCandidateSHA == "" {
		return false, "尚未登记待验收候选，不可合并；需经真实分片闸门通过或 manual.approve 登记 durable pending"
	}
	switch pkg.Status {
	case PkgPassed, PkgAwaitingAcceptance, PkgNeedsHuman:
	default:
		return false, fmt.Sprintf("当前状态 %q 不可人工确认合并（仅已登记 pending 的 passed/awaiting-acceptance/needs-human 可）", pkg.Status)
	}
	if pkg.PendingManualOnly {
		if pkg.ReviewPassed {
			return false, "人工待验收候选不应标为自动审查通过（ReviewPassed=true 状态不一致），拒绝合并"
		}
		if pkg.Status == PkgPassed {
			return false, "ManualOnly 候选应处于 awaiting-acceptance 或 needs-human（当前 passed 不一致），拒绝合并"
		}
	} else {
		if !pkg.ReviewPassed {
			return false, "待验收候选缺少真实审查通过记录（ReviewPassed=false），拒绝自动合并"
		}
		if pkg.ApprovedSHA == "" || pkg.ApprovedSHA != pkg.PendingCandidateSHA {
			return false, "ApprovedSHA 与已登记待验收候选不一致（或为空），拒绝合并"
		}
	}
	if peer, blocked := peerInFlightStepForMerge(st, pkg); blocked {
		return false, fmt.Sprintf("对端工作包 %s 的步骤 %s 仍在飞（%s/%s）；其写域/outbox 预留尚未闭合，请等待该步骤结束（对端审阅或写入完成）后再确认合并（当前不会消耗待验收候选）",
			peer.WorkPackageID, peer.ID, peer.Kind, peer.Status)
	}
	return true, ""
}

// peerInFlightStepForMerge 返回同 run 其它工作包仍在飞（Running/Cancelling）的首个步骤。
// M-1：对端在飞步骤（无论写者或只读 review/repair）的写域/outbox 预留尚未闭合，此时确认合并本包会在
// 发布阶段被保守判 needs-human（未决写域），虽可恢复但会打断协作并消耗一次人工确认。卡片 claim 与
// cmdPackageMerge 共用本判据，提前禁用/零副作用拒绝，等对端步骤结束后用同一候选正常合并。
func peerInFlightStepForMerge(st *RunState, pkg *PackageState) (*Step, bool) {
	if st == nil || pkg == nil {
		return nil, false
	}
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil || s.WorkPackageID == "" || s.WorkPackageID == pkg.ID {
			continue
		}
		if s.Status == StepRunning || s.Status == StepCancelling {
			return s, true
		}
	}
	return nil, false
}

// manualReworkClaim 是 rework（人工打回）动作的唯一共享本地判据（P4d-2 卡片 claims 与 cmdManualRework 准入前提一致）：
// 只读 RunState/PackageState/冻结会话（不执行 Git、不读 pending 文件）。Enabled=true 只表示本地前提满足、可尝试提交；
// 真实 Git（HEAD==candidate、干净、AuditDiff、未合入 mission）与 StopFacts/Scope Settled 仍由 handler/推进完整重验。
// 仅 work=manual；仅未发布的 passed/awaiting-acceptance/needs-human；已核验候选字段必须一致；受派成员绑定可解析、
// 非只读、未锁；mission 上下文字段齐全。PendingManualRework 处于 waiting/resume-queued/rework-dispatched 时恒 disabled
// 并给真实原因；同包 needs-human 是人工打回终态，但 handler 允许人工处理屏障后用新 ActionID（同包同候选）重试，
// 因此不因 needs-human 直接 disabled，而是继续走同一套本地硬判据（成员锁/候选不一致/已发布等仍给真实原因）——
// J-3：同包 needs-human 中「本地已知不可逆屏障」（Abandoned/Abandonment、StartedAt≠0 Interrupted、
// 已取消且 WriteState 非 none）直接 disabled+真实原因，避免点一个本地必败的按钮去替换 pending/写新事件/feed；
// 可恢复 needs-human（成员锁已解除、queued interrupted StartedAt=0、launch-failed StepNeedsHuman/WriteNone、依赖已满足）仍 Enabled。
// 其余真实 Git/停证/Scope 屏障仍由 handler 完整重验（未修复的未知/未收口会如实拒绝或回到 needs-human）。
// 已发布 merge 卡保留 rework=disabled+真实原因（已发布只读、无 fix base，P4d 不支持 FixFiles/新 worktree）。
func manualReworkClaim(st *RunState, sess *SessionState, pkg *PackageState) (bool, string) {
	if pkg == nil {
		return false, "工作包状态缺失，不能人工打回"
	}
	if st == nil {
		return false, "运行状态缺失，不能人工打回"
	}
	if !frozenWorkManual(st, sess) {
		return false, "work=auto 由引擎自动收口（自动打回/合并），不提供人工打回（manual.rework 仅 work=manual）"
	}
	if st.Finished {
		return false, "run 已结束（finished），不再人工打回"
	}
	if p := st.PendingManualRework; p != nil {
		if p.PackageID != pkg.ID {
			return false, fmt.Sprintf("run 已有另一工作包 %s 的人工打回待办（action %s，status %s）；一次仅支持一个 PendingManualRework", p.PackageID, p.ActionID, p.Status)
		}
		switch p.Status {
		case manualReworkStatusNeedsHuman:
			// I-2：不在此直接 disabled——继续下方 work/status/候选/成员锁/mission 上下文等本地判据；
			// 恢复入口（新 ActionID）必须能从卡片点到；本地硬障碍仍 disabled+真实原因。
			// J-3：本地已知不可逆屏障 disabled（必败的恢复按钮不应替换 pending/写事件）；可恢复情形继续下方判据。
			if why := manualReworkNeedsHumanLocalBarrier(st, pkg, p); why != "" {
				return false, fmt.Sprintf("该包人工打回（action %s）处于 needs-human 且存在本地不可逆屏障：%s", p.ActionID, why)
			}
		case manualReworkStatusWaiting:
			return false, fmt.Sprintf("该包人工打回（action %s）正在等待停止证据（已取消步骤 [%s]），证毕前不可再次打回/合并/放行", p.ActionID, strings.Join(p.CancelledStepIDs, ", "))
		default:
			return false, fmt.Sprintf("该包人工打回（action %s）已派发续改步骤 %s（%s），不会重复派发；等待续改后的新候选重新审阅", p.ActionID, p.ResumeStepID, p.Status)
		}
	}
	switch pkg.Status {
	case PkgPublished:
		return false, "工作包已发布（只读）：已发布候选无 fix base；P4d 不支持 FixFiles/新 worktree 修正提交，拒绝人工打回"
	case PkgDone:
		return false, "工作包已结束（done），不再人工打回"
	case PkgPassed, PkgAwaitingAcceptance, PkgNeedsHuman:
	default:
		return false, fmt.Sprintf("当前状态 %q 不可人工打回（仅未发布的 passed/awaiting-acceptance/needs-human 可）", pkg.Status)
	}
	if pkg.MergeCommit != "" {
		return false, "工作包已有 MergeCommit（已发布/已合入）：已发布候选无 fix base，P4d 不支持 FixFiles/新 worktree，拒绝人工打回"
	}
	if _, why := manualReworkAuthorizedCandidate(st, pkg); why != "" {
		return false, why
	}
	mb, _, err := frozenMember(sess, pkg.Assignee)
	if err != nil {
		return false, fmt.Sprintf("无法解析人工打回成员 %s 的冻结绑定：%v", pkg.Assignee, err)
	}
	if isReadOnlyMember(sess, pkg.Assignee) {
		return false, fmt.Sprintf("人工打回成员 %s 为只读角色，不能派写者续改", pkg.Assignee)
	}
	if mb.Locked {
		lockReason := strings.TrimSpace(mb.LockReason)
		if lockReason == "" {
			lockReason = "成员存在未证实停止锁"
		}
		return false, fmt.Sprintf("人工打回成员 %s 存在未证实停止锁：%s；请先处理停止证据/成员锁", pkg.Assignee, lockReason)
	}
	if why := missionContextMissing(st); why != "" {
		return false, why + "：无法核验候选/写域，人工打回不可用"
	}
	return true, ""
}

func buildApprovalCard(st *RunState, sess *SessionState, pkg *PackageState, gate GateProgress) (Card, bool) {
	pnd := manualReworkPendingFor(st, pkg)
	// I-2：人工打回真正派发续改时会清除 ReviewCandidateSHA/ApprovedSHA；若该包人工打回处于 needs-human，
	// 恢复入口卡必须仍能展示已核验候选：只读回退到同包 PendingManualRework.CandidateSHA（绝不凭当前 HEAD 造候选）。
	displayCandidate := pkg.ReviewCandidateSHA
	if displayCandidate == "" && pnd != nil && pnd.Status == manualReworkStatusNeedsHuman {
		displayCandidate = pnd.CandidateSHA
	}
	if displayCandidate == "" {
		return Card{}, false
	}
	switch pkg.Status {
	case PkgPassed, PkgAwaitingAcceptance, PkgPublished, PkgDone:
		return Card{}, false
	}
	// 已有完整通过的真实裁定就不应再要求人工接管；此时（若状态为 passed）由 merge 卡只读展示。
	if gate.Known && gate.Complete && !(pnd != nil && pnd.Status == manualReworkStatusNeedsHuman) {
		return Card{}, false
	}
	enabled, claimReason := approvalActionClaim(st, pkg, gate)
	blocked := approvalBlockerBlocked(pkg, gate)
	title := "待人工复核"
	summary := fmt.Sprintf("工作包 %s 尚未完整通过审查，候选 %s 可供人工复核接管（manual.approve 仅登记人工复核证据与 ManualOnly 待验收候选，不等同自动审查通过、不合并）", pkg.ID, shortSHA(displayCandidate))
	if blocked {
		summary = fmt.Sprintf("工作包 %s 存在未通过/blocker 证据，候选 %s 不允许人工放行（需先打回/修复后重审）", pkg.ID, shortSHA(displayCandidate))
	}
	if pnd != nil && pnd.Status == manualReworkStatusNeedsHuman {
		detail := strings.TrimSpace(pnd.Detail)
		if detail == "" {
			detail = "停止证据/写域屏障未满足"
		}
		title = "人工打回待处理"
		summary = fmt.Sprintf("工作包 %s 的人工打回（action %s）处于 needs-human：%s；旧候选/旧待验收绑定已失效，可处理屏障后用新动作重试人工打回（人工放行/合并当前禁用）", pkg.ID, pnd.ActionID, detail)
	}
	var parts []string
	if !enabled {
		parts = append(parts, claimReason)
	}
	if blocked {
		parts = append(parts, "gate 或 LastIssues 存在 blocker/失败分片，人工放行不允许覆盖")
	}
	if !gate.Known {
		parts = append(parts, "本进程无该候选的真实分片裁定，GateComplete/GatePass 按未知为 false")
	}
	reason := strings.Join(parts, "；")
	actionReason := ""
	if !enabled {
		actionReason = claimReason
	}
	rwEnabled, rwReason := manualReworkClaim(st, sess, pkg)
	card := Card{
		ID:        "card-approval-" + st.ID + "-" + pkg.ID + "-" + displayCandidate,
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
			CandidateSHA:     displayCandidate,
			GateComplete:     gate.Known && gate.Complete,
			GatePass:         gate.Known && gate.Complete && gate.Approved,
			ManualOnly:       pkg.PendingManualOnly && pkg.PendingCandidateSHA == pkg.ReviewCandidateSHA,
			EvidenceRequired: !(gate.Known && gate.Complete && gate.Approved),
			BlockerBlocked:   blocked,
		},
		Actions: []CardAction{
			{
				Action: CardActionApprove, Label: "人工复核放行", CommandKind: CmdManualApprove,
				Enabled: enabled, Reason: actionReason, Dangerous: true,
			},
			{
				Action: CardActionRework, Label: "人工打回", CommandKind: CmdManualRework,
				Enabled: rwEnabled, Reason: rwReason, Dangerous: true,
			},
		},
	}
	return card, true
}

func buildMergeCard(st *RunState, sess *SessionState, pkg *PackageState, gate GateProgress) (Card, bool) {
	pnd := manualReworkPendingFor(st, pkg)
	registered := pkg.PendingDigest != "" && pkg.PendingCandidateSHA != ""
	switch pkg.Status {
	case PkgPassed, PkgAwaitingAcceptance, PkgPublished:
	case PkgNeedsHuman:
		// 只有已登记 pending 的 needs-human（冲突/未决后保留 pending 重试）才发 merge 卡。
		// 无 pending 字段的 needs-human 人工打回（含续改派发后清空候选字段）走 approval 卡的 PendingManualRework
		// 候选回退作为恢复入口（见 buildApprovalCard），避免 merge 卡先发而互斥抑制恢复入口。
		if !registered {
			return Card{}, false
		}
	default:
		return Card{}, false
	}
	published := pkg.Status == PkgPublished
	candidate := pkg.PendingCandidateSHA
	if candidate == "" {
		candidate = pkg.ApprovedSHA
	}
	if pnd != nil && pnd.CandidateSHA != "" {
		// M-2：受理人工打回时已清 Engine Pending*/PendingCandidateSHA（ManualOnly 的 ApprovedSHA 本为空）；
		// waiting 期间 merge 卡仍须展示人工打回所绑定的已核验候选，否则会失候选/回退误述。
		candidate = pnd.CandidateSHA
	}
	enabled, claimReason := mergeActionClaim(st, pkg, gate)
	title := "待确认合并"
	summary := fmt.Sprintf("工作包 %s 审查通过（work=manual），等待用户确认合并", pkg.ID)
	if registered {
		summary = fmt.Sprintf("工作包 %s 已登记待验收候选 %s（ManualOnly=%v，work=manual），等待用户确认精确候选合并", pkg.ID, shortSHA(candidate), pkg.PendingManualOnly)
	}
	if pnd != nil && !published {
		switch pnd.Status {
		case manualReworkStatusWaiting:
			summary = fmt.Sprintf("工作包 %s 的人工打回（action %s）正在等待停止证据（已取消步骤 [%s]）；旧待验收候选已失效，等待停证/续改期间不可确认合并", pkg.ID, pnd.ActionID, strings.Join(pnd.CancelledStepIDs, ", "))
		case manualReworkStatusNeedsHuman:
			summary = fmt.Sprintf("工作包 %s 的人工打回（action %s）处于 needs-human：%s；旧待验收候选已失效，当前不可确认合并", pkg.ID, pnd.ActionID, firstNonEmpty(strings.TrimSpace(pnd.Detail), "停止证据/写域屏障未满足"))
		default:
			summary = fmt.Sprintf("工作包 %s 的人工打回（action %s）已派发续改步骤 %s（%s）；旧待验收候选已失效，新候选需重新审阅后才能合并", pkg.ID, pnd.ActionID, pnd.ResumeStepID, pnd.Status)
		}
	}
	reason := ""
	if published {
		title = "已发布（只读）"
		summary = fmt.Sprintf("工作包 %s 已发布（work=manual）：mergeCommit %s", pkg.ID, pkg.MergeCommit)
		if pkg.MergeCommit == "" {
			reason = "状态为 published，但没有 MergeCommit 记录（旧 package.publish 只做状态确认）；不能据此确认存在真实 Git 合并提交"
		} else {
			reason = "已发布（只读）：不再提供可执行的合并动作，拒绝重复合并"
		}
	} else if !enabled {
		reason = claimReason
	} else if pkg.Status == PkgNeedsHuman {
		reason = pkg.Reason
	}
	actionReason := ""
	if !enabled {
		actionReason = claimReason
	}
	rwEnabled, rwReason := manualReworkClaim(st, sess, pkg)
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
			ExpectedDigest: pkg.PendingDigest,
			Pending:        registered,
			ManualOnly:     pkg.PendingManualOnly,
			MergeCommit:    pkg.MergeCommit,
			Published:      published,
			WorkMode:       MergeModeManual,
		},
		Actions: []CardAction{
			{
				Action: CardActionMerge, Label: "确认合并", CommandKind: CmdPackageMerge,
				Enabled: enabled, Reason: actionReason, Dangerous: true,
			},
			{
				Action: CardActionRework, Label: "人工打回", CommandKind: CmdManualRework,
				Enabled: rwEnabled, Reason: rwReason, Dangerous: true,
			},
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
