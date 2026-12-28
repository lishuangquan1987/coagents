package workbench

import (
	"reflect"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/engine"
	"coagents/internal/ui"
)

// fullEngineCard 构造一张覆盖全部只读字段的 Engine 卡片：问题/审阅/人工复核/合并/放弃等待与
// Actions 同时非空，用于检验映射既不漏字段也不串字段（真实 Engine 不会同时发出这几种负载）。
func fullEngineCard() engine.Card {
	return engine.Card{
		ID:        "card-full",
		Kind:      "review",
		SessionID: "sess-full",
		RunID:     "run-full",
		PackageID: "pkg-top",
		StepID:    "step-full",
		MemberID:  "member-full",
		Status:    "status-full",
		Blocking:  true,
		Title:     "title-full",
		Summary:   "summary-full",
		Reason:    "reason-full",
		Question: &engine.QuestionCardData{
			RequestID: "req-full",
			Digest:    "digest-full",
			Questions: []agent.Question{
				{ID: "Q-1", Text: "题目一", Options: []string{"保留", "删除"}, Blocking: true},
				{ID: "Q-2", Text: "题目二", Options: []string{}, Blocking: false},
				{ID: "Q-3", Text: "题目三", Options: nil, Blocking: false},
			},
			Answers:          map[string]string{"Q-1": "保留", "Q-2": "补充文本"},
			Answered:         true,
			AnsweredActionID: "action-answer",
			AnswerStepID:     "step-answer",
			CanAnswer:        true,
			AnswerReason:     "answer-reason",
		},
		Review: &engine.ReviewCardData{
			PackageID:     "pkg-review-inner",
			ArtifactSHA:   "artifact-sha",
			ReviewMember:  "reviewer.alpha",
			ReviewMembers: []string{"reviewer.alpha", "reviewer.beta"},
			RuleDigest:    "rule-digest",
			Verdict:       "fail",
			Summary:       "review-summary",
			Issues: []agent.Issue{
				{ID: "ISS-1", Severity: "blocker", File: "a.go", Line: 42, AC: "AC-1", Title: "缺少校验", Detail: "详情", Suggestion: "建议"},
				{ID: "ISS-2", Severity: "minor", File: "b.go", Line: 7, AC: "AC-2", Title: "命名", Detail: "", Suggestion: ""},
			},
			ReviewPassed: true,
			Gate: engine.GateProgress{
				Known:         true,
				Status:        "blocked",
				Complete:      false,
				Approved:      true, // 与 Complete=false 矛盾的值也必须原样保留，映射不做归一化
				Reason:        "gate-reason",
				MissingShards: []string{"shard-miss"},
				FailedShards:  []string{"shard-fail"},
				HumanShards:   []string{"shard-human"},
				Shards: []engine.ShardProgress{
					{ShardID: "s-1", Member: "reviewer.beta", RequiredAC: []string{"AC-1", "AC-2"}, State: "invalid-human", Retries: 2, Diagnostic: "diagnostic-1"},
					{ShardID: "s-2", Member: "reviewer.gamma", RequiredAC: []string{}, State: "pending", Retries: 0, Diagnostic: ""},
				},
			},
		},
		Approval: &engine.ApprovalCardData{
			PackageID:        "pkg-approval",
			CandidateSHA:     "candidate-sha",
			GateComplete:     true,
			GatePass:         false,
			ManualOnly:       true,
			EvidenceRequired: true,
			BlockerBlocked:   true,
		},
		Merge: &engine.MergeCardData{
			PackageID:      "pkg-merge",
			CandidateSHA:   "merge-candidate",
			ExpectedDigest: "expected-digest",
			Pending:        true,
			ManualOnly:     true,
			MergeCommit:    "merge-commit-sha",
			Published:      true,
			WorkMode:       "manual",
		},
		Abandon: &engine.AbandonCardData{
			StepID:        "step-abandon",
			MemberID:      "member-abandon",
			StepStatus:    "cancelling",
			StopProven:    true,
			Abandoned:     false,
			Warning:       "warning-text",
			ScopeIntentID: "scope-intent",
			UnknownScopes: []string{"scope-unknown-1", "scope-unknown-2"},
		},
		Actions: []engine.CardAction{
			{Action: "answer", Label: "提交回答", CommandKind: "questions.answer", Enabled: true, Reason: "", Dangerous: false},
			{Action: "merge", Label: "确认合并", CommandKind: "package.merge", Enabled: false, Reason: "尚未登记待验收候选", Dangerous: true},
		},
	}
}

// wantFullCardView 独立写出 fullEngineCard 逐字段映射后的期望值（不复用生产映射代码）。
func wantFullCardView() ui.CardView {
	return ui.CardView{
		ID:        "card-full",
		Kind:      "review",
		SessionID: "sess-full",
		RunID:     "run-full",
		PackageID: "pkg-top",
		StepID:    "step-full",
		MemberID:  "member-full",
		Status:    "status-full",
		Blocking:  true,
		Title:     "title-full",
		Summary:   "summary-full",
		Reason:    "reason-full",
		Question: &ui.QuestionCard{
			RunID:     "run-full",
			RequestID: "req-full",
			Digest:    "digest-full",
			Questions: []ui.QuestionSpec{
				{ID: "Q-1", Text: "题目一", Options: []string{"保留", "删除"}, Blocking: true},
				{ID: "Q-2", Text: "题目二", Options: []string{}, Blocking: false},
				{ID: "Q-3", Text: "题目三", Options: nil, Blocking: false},
			},
			Answered:         true,
			Answers:          map[string]string{"Q-1": "保留", "Q-2": "补充文本"},
			CardID:           "card-full",
			SessionID:        "sess-full",
			StepID:           "step-full",
			MemberID:         "member-full",
			Status:           "status-full",
			CanAnswer:        true,
			AnswerReason:     "answer-reason",
			AnsweredActionID: "action-answer",
			AnswerStepID:     "step-answer",
		},
		Review: &ui.ReviewCardView{
			ArtifactSHA:   "artifact-sha",
			ReviewMember:  "reviewer.alpha",
			ReviewMembers: []string{"reviewer.alpha", "reviewer.beta"},
			RuleDigest:    "rule-digest",
			Verdict:       "fail",
			Summary:       "review-summary",
			Issues: []agent.Issue{
				{ID: "ISS-1", Severity: "blocker", File: "a.go", Line: 42, AC: "AC-1", Title: "缺少校验", Detail: "详情", Suggestion: "建议"},
				{ID: "ISS-2", Severity: "minor", File: "b.go", Line: 7, AC: "AC-2", Title: "命名", Detail: "", Suggestion: ""},
			},
			ReviewPassed: true,
			Gate: ui.GateProgressView{
				Known:         true,
				Status:        "blocked",
				Complete:      false,
				Approved:      true,
				Reason:        "gate-reason",
				MissingShards: []string{"shard-miss"},
				FailedShards:  []string{"shard-fail"},
				HumanShards:   []string{"shard-human"},
				Shards: []ui.ShardProgressView{
					{ShardID: "s-1", Member: "reviewer.beta", RequiredAC: []string{"AC-1", "AC-2"}, State: "invalid-human", Retries: 2, Diagnostic: "diagnostic-1"},
					{ShardID: "s-2", Member: "reviewer.gamma", RequiredAC: []string{}, State: "pending", Retries: 0, Diagnostic: ""},
				},
			},
		},
		Approval: &ui.ApprovalCardView{
			PackageID:        "pkg-approval",
			CandidateSHA:     "candidate-sha",
			GateComplete:     true,
			GatePass:         false,
			ManualOnly:       true,
			EvidenceRequired: true,
			BlockerBlocked:   true,
		},
		Merge: &ui.MergeCardView{
			PackageID:      "pkg-merge",
			CandidateSHA:   "merge-candidate",
			ExpectedDigest: "expected-digest",
			Pending:        true,
			ManualOnly:     true,
			MergeCommit:    "merge-commit-sha",
			Published:      true,
			WorkMode:       "manual",
		},
		Abandon: &ui.AbandonCardView{
			StepID:        "step-abandon",
			MemberID:      "member-abandon",
			StepStatus:    "cancelling",
			StopProven:    true,
			Abandoned:     false,
			Warning:       "warning-text",
			ScopeIntentID: "scope-intent",
			UnknownScopes: []string{"scope-unknown-1", "scope-unknown-2"},
		},
		Actions: []ui.CardButton{
			{Action: "answer", Label: "提交回答", CommandKind: "questions.answer", Enabled: true, DisabledReason: "", Dangerous: false},
			{Action: "merge", Label: "确认合并", CommandKind: "package.merge", Enabled: false, DisabledReason: "尚未登记待验收候选", Dangerous: true},
		},
		// DraftAnswers 是 M3Controller 维护的 UI 本地草稿：workbench 映射不填，必须保持 nil（由 View overlay）。
		DraftAnswers: nil,
	}
}

// TestCardViewFromEngineMapsAllFields 逐字段断言全量映射：顶层 12 个通用字段、Question（含题面/
// 选项被复制、Answers、Answered 等扩展字段）、Review（Issues 与 Gate 各切片、矛盾值原样）、
// Approval、Merge、Abandon 与 Actions（Reason→DisabledReason、Dangerous），以及 workbench 不填的 DraftAnswers。
func TestCardViewFromEngineMapsAllFields(t *testing.T) {
	src := fullEngineCard()
	got := cardViewFromEngine(src)
	want := wantFullCardView()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("卡片映射与逐字段期望不一致:\n got=%#v\nwant=%#v", got, want)
	}
	// 用独立的定点断言再次核对容易串位的字段，失败时给出更直接的定位。
	if got.ID != src.ID || got.Kind != src.Kind || got.SessionID != src.SessionID || got.RunID != src.RunID ||
		got.PackageID != src.PackageID || got.StepID != src.StepID || got.MemberID != src.MemberID ||
		got.Status != src.Status || got.Blocking != src.Blocking || got.Title != src.Title ||
		got.Summary != src.Summary || got.Reason != src.Reason {
		t.Fatalf("顶层通用字段未逐字段映射: got=%+v src=%+v", got, src)
	}
	if got.Question == nil || got.Review == nil || got.Approval == nil || got.Merge == nil || got.Abandon == nil {
		t.Fatalf("非 nil 的嵌套负载必须映射为对应视图: %+v", got)
	}
	if got.Question.CardID != src.ID || got.Question.SessionID != src.SessionID || got.Question.StepID != src.StepID ||
		got.Question.MemberID != src.MemberID || got.Question.RunID != src.RunID || got.Question.Status != src.Status {
		t.Fatalf("QuestionCard 的顶层绑定字段应取卡片事实: %+v", got.Question)
	}
	if got.Question.RequestID != src.Question.RequestID || got.Question.Digest != src.Question.Digest ||
		got.Question.Answered != src.Question.Answered || got.Question.CanAnswer != src.Question.CanAnswer ||
		got.Question.AnswerReason != src.Question.AnswerReason || got.Question.AnsweredActionID != src.Question.AnsweredActionID ||
		got.Question.AnswerStepID != src.Question.AnswerStepID {
		t.Fatalf("QuestionCard 扩展字段未逐字段映射: got=%+v src=%+v", got.Question, src.Question)
	}
	if got.Review.ArtifactSHA != src.Review.ArtifactSHA || got.Review.ReviewMember != src.Review.ReviewMember ||
		!reflect.DeepEqual(got.Review.ReviewMembers, src.Review.ReviewMembers) ||
		got.Review.RuleDigest != src.Review.RuleDigest || got.Review.Verdict != src.Review.Verdict ||
		got.Review.Summary != src.Review.Summary || got.Review.ReviewPassed != src.Review.ReviewPassed {
		t.Fatalf("ReviewCardView 字段未逐字段映射: got=%+v src=%+v", got.Review, src.Review)
	}
	if len(got.Actions) != len(src.Actions) {
		t.Fatalf("CardButton 数量不一致: got=%d src=%d", len(got.Actions), len(src.Actions))
	}
	for i, a := range src.Actions {
		b := got.Actions[i]
		if b.Action != a.Action || b.Label != a.Label || b.CommandKind != a.CommandKind || b.Enabled != a.Enabled ||
			b.DisabledReason != a.Reason || b.Dangerous != a.Dangerous {
			t.Fatalf("第 %d 个 CardButton 未逐字段映射（Reason 应进 DisabledReason）: got=%+v src=%+v", i, b, a)
		}
	}
}

// TestCardViewFromEngineUnknownKindAndNilPayloads 覆盖未知 Kind 仍保留通用字段、缺失负载保持 nil、
// 不合成任何占位嵌套结构或 Actions。
func TestCardViewFromEngineUnknownKindAndNilPayloads(t *testing.T) {
	unknown := engine.Card{
		ID: "card-unknown", Kind: "future-kind", SessionID: "sess-u", RunID: "run-u",
		PackageID: "pkg-u", StepID: "step-u", MemberID: "member-u", Status: "future-status",
		Blocking: true, Title: "未知类型标题", Summary: "未知类型摘要", Reason: "未知类型原因",
	}
	got := cardViewFromEngine(unknown)
	want := ui.CardView{
		ID: "card-unknown", Kind: "future-kind", SessionID: "sess-u", RunID: "run-u",
		PackageID: "pkg-u", StepID: "step-u", MemberID: "member-u", Status: "future-status",
		Blocking: true, Title: "未知类型标题", Summary: "未知类型摘要", Reason: "未知类型原因",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("未知 Kind 应原样保留通用字段且不产生嵌套负载: got=%#v want=%#v", got, want)
	}

	for _, kind := range []string{engine.CardKindQuestion, engine.CardKindReview, engine.CardKindApproval, engine.CardKindMerge, engine.CardKindAbandon} {
		src := engine.Card{ID: "card-nil-" + kind, Kind: kind, SessionID: "sess-nil", RunID: "run-nil", Status: "status-nil", Title: "nil 负载"}
		v := cardViewFromEngine(src)
		if v.ID != src.ID || v.Kind != kind || v.Title != src.Title || v.Status != src.Status {
			t.Fatalf("%s 卡通用字段应保留: %+v", kind, v)
		}
		if v.Question != nil || v.Review != nil || v.Approval != nil || v.Merge != nil || v.Abandon != nil {
			t.Fatalf("%s 卡负载为 nil 时不得合成占位结构: %+v", kind, v)
		}
		if v.Actions != nil || v.DraftAnswers != nil {
			t.Fatalf("%s 卡不应凭空产生 Actions/DraftAnswers: %+v", kind, v)
		}
	}
}

// TestCardViewFromEnginePreservesNilAndEmptySlices 验证映射不把非 nil 空切片/空映射归一化成 nil，
// 也不把 nil 变成空容器：nil 与空切片都按 Engine 原样返回。
func TestCardViewFromEnginePreservesNilAndEmptySlices(t *testing.T) {
	empty := engine.Card{
		ID: "card-empty", Kind: engine.CardKindQuestion, SessionID: "s", RunID: "r",
		Question: &engine.QuestionCardData{
			RequestID: "req-empty",
			Questions: []agent.Question{},
			Answers:   map[string]string{},
		},
		Review: &engine.ReviewCardData{
			ReviewMembers: []string{},
			Issues:        []agent.Issue{},
			Gate: engine.GateProgress{
				MissingShards: []string{},
				FailedShards:  []string{},
				HumanShards:   []string{},
				Shards:        []engine.ShardProgress{},
			},
		},
		Abandon: &engine.AbandonCardData{UnknownScopes: []string{}},
		Actions: []engine.CardAction{},
	}
	got := cardViewFromEngine(empty)
	if got.Actions == nil || got.Review.ReviewMembers == nil || got.Review.Issues == nil || got.Review.Gate.MissingShards == nil ||
		got.Review.Gate.FailedShards == nil || got.Review.Gate.HumanShards == nil || got.Review.Gate.Shards == nil ||
		got.Abandon.UnknownScopes == nil {
		t.Fatalf("非 nil 空切片必须保持非 nil: %+v", got)
	}
	if got.Question.Questions == nil || got.Question.Answers == nil {
		t.Fatalf("非 nil 空 Questions/Answers 必须保持非 nil: %+v", got.Question)
	}
	if got.DraftAnswers != nil {
		t.Fatalf("DraftAnswers 必须保持 nil: %+v", got.DraftAnswers)
	}

	// 空分片的 RequiredAC 与空选项也要保留为空的非 nil 切片。
	withEmptyNested := engine.Card{
		ID: "card-empty-nested", Kind: engine.CardKindReview, SessionID: "s", RunID: "r",
		Question: &engine.QuestionCardData{Questions: []agent.Question{{ID: "Q-1", Text: "空选项", Options: []string{}, Blocking: false}}},
		Review: &engine.ReviewCardData{Gate: engine.GateProgress{Shards: []engine.ShardProgress{
			{ShardID: "s-1", RequiredAC: []string{}},
		}}},
	}
	nested := cardViewFromEngine(withEmptyNested)
	if nested.Question.Questions[0].Options == nil {
		t.Fatalf("空 Options 必须保持非 nil: %+v", nested.Question.Questions[0])
	}
	if nested.Review.Gate.Shards[0].RequiredAC == nil {
		t.Fatalf("空 RequiredAC 必须保持非 nil: %+v", nested.Review.Gate.Shards[0])
	}

	// 全 nil 输入保持 nil，不凭空分配空容器。
	nilCard := engine.Card{ID: "card-nil", Kind: engine.CardKindReview, Question: &engine.QuestionCardData{}, Review: &engine.ReviewCardData{}, Abandon: &engine.AbandonCardData{}}
	nv := cardViewFromEngine(nilCard)
	if nv.Actions != nil || nv.Question.Questions != nil || nv.Question.Answers != nil ||
		nv.Review.ReviewMembers != nil || nv.Review.Issues != nil || nv.Review.Gate.MissingShards != nil || nv.Review.Gate.FailedShards != nil ||
		nv.Review.Gate.HumanShards != nil || nv.Review.Gate.Shards != nil || nv.Abandon.UnknownScopes != nil {
		t.Fatalf("nil 切片/映射必须保持 nil: %+v", nv)
	}
}

// TestCardViewFromEngineDeepCopiesReferences 验证返回的 CardView 深拷贝所有引用字段：修改返回结果
// 的任何切片/映射元素，既不改动源 engine.Card，也不影响再次映射的结果；逐项修改都真实落在返回值上。
func TestCardViewFromEngineDeepCopiesReferences(t *testing.T) {
	src := fullEngineCard()
	pristine := fullEngineCard()
	got := cardViewFromEngine(src)
	if !reflect.DeepEqual(src, pristine) {
		t.Fatal("映射不得修改源 engine.Card")
	}

	// 修改返回值的每个引用字段（切片元素、映射键、嵌套 Options/RequiredAC/Issues/Shards）。
	got.Question.Questions[0].Options[0] = "篡改选项"
	got.Question.Questions[0].Text = "篡改题干"
	got.Question.Questions[1].Options = append(got.Question.Questions[1].Options, "篡改空选项")
	got.Question.Answers["Q-1"] = "篡改答案"
	got.Question.Answers["新增"] = "篡改"
	got.Actions[0].Label = "篡改动作"
	got.Actions[0].DisabledReason = "篡改动作原因"
	got.Review.ReviewMembers[0] = "篡改审阅成员"
	got.Review.Issues[0].Title = "篡改 issue"
	got.Review.Gate.MissingShards[0] = "篡改缺片"
	got.Review.Gate.FailedShards[0] = "篡改失败片"
	got.Review.Gate.HumanShards[0] = "篡改人工片"
	got.Review.Gate.Shards[0].RequiredAC[0] = "篡改 AC"
	got.Review.Gate.Shards[0].State = "篡改分片状态"
	got.Abandon.UnknownScopes[0] = "篡改未知写域"
	got.DraftAnswers = map[string]string{"Q-1": "篡改草稿"}

	if got.Question.Questions[0].Options[0] != "篡改选项" || got.Question.Answers["Q-1"] != "篡改答案" ||
		got.Actions[0].Label != "篡改动作" || got.Review.ReviewMembers[0] != "篡改审阅成员" || got.Review.Issues[0].Title != "篡改 issue" ||
		got.Review.Gate.Shards[0].RequiredAC[0] != "篡改 AC" || got.Abandon.UnknownScopes[0] != "篡改未知写域" {
		t.Fatal("篡改未落在返回的 CardView 上，深拷贝测试无效")
	}

	if !reflect.DeepEqual(src, pristine) {
		t.Fatalf("修改返回的 CardView 污染了源 engine.Card:\n got=%#v\nwant=%#v", src, pristine)
	}
	fresh := cardViewFromEngine(src)
	want := wantFullCardView()
	if !reflect.DeepEqual(fresh, want) {
		t.Fatalf("修改旧返回值后再次映射应保持原值:\n got=%#v\nwant=%#v", fresh, want)
	}
	if reflect.DeepEqual(got, fresh) {
		t.Fatal("返回的两次映射结果不应共享可变内存")
	}
}

// TestCardCommandUsesCachedFailureRetryOnlyForSafeKinds 验证 SubmitCardCommand 选择提交路径的纯判据：
// **仅** manual.approve/package.merge/manual.rework 是危险动作，不得复用 submitEngineCommand 的「已缓存
// 失败换新 attempt ID 重试」（必须始终以调用方 actionID 原样提交、由 Engine 按原 ID 对账/幂等）；
// questions.answer/stop.abandon 保持 P4b 旧的允许语义；rework.retry（P4d-1）是非危险、可安全重放的快速
// 重试命令，也允许。
func TestCardCommandUsesCachedFailureRetryOnlyForSafeKinds(t *testing.T) {
	for _, kind := range []string{engine.CmdManualApprove, engine.CmdPackageMerge, engine.CmdManualRework} {
		if cardCommandUsesCachedFailureRetry(kind) {
			t.Fatalf("危险动作 kind=%q 不得允许缓存失败换新 attempt ID 重试", kind)
		}
	}
	for _, kind := range []string{engine.CmdQuestionAnswer, engine.CmdAbandonStop, engine.CmdRetryRework} {
		if !cardCommandUsesCachedFailureRetry(kind) {
			t.Fatalf("非危险快速命令 kind=%q 应保持原有缓存失败重试语义", kind)
		}
	}
}
