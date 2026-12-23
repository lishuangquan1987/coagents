package engine

import (
	"strings"
	"testing"

	"coagents/internal/agent"
	"coagents/internal/verdict"
)

func rgPassFragment(runID string, art OID, shardID string, member agent.MemberID, acs []string, span string) ReviewFragment {
	covs := make([]Coverage, 0, len(acs))
	for _, ac := range acs {
		covs = append(covs, Coverage{AC: ac, SourceRef: "src/" + ac + ".go", SpanDigest: span, Complete: true})
	}
	return ReviewFragment{
		RunID: runID, SourceRunID: runID, Member: member, Artifact: art, Base: OID("base-1"), RuleDigest: "rd1",
		ShardID: shardID, RequiredAC: append([]string(nil), acs...), Covered: covs,
		RequiredFiles: []string{"src/" + acs[0] + ".go"}, OwnedExact: []string{"src/" + acs[0] + ".go"},
		Dependencies: []agent.DomainKey{}, RequiredDomains: []agent.DomainKey{{Kind: "path", Identity: "repo", Resource: "src/" + acs[0] + ".go"}},
		Toolchain: "go1.27.3", Raw: []byte(`{"verdict":"pass","summary":"ok","issues":[]}`), Source: "review",
	}
}

func TestUnchangedButSemanticallyAffectedShardNeedsRetry(t *testing.T) {
	prevFrag := rgPassFragment("run-1", OID("c1"), "s-a", "reviewer.r1", []string{"AC-A"}, "span-v1")
	prev := ReviewSnapshot{
		RunID: "run-1", Artifact: OID("c1"), Base: OID("base-1"), RuleDigest: "rd1", Toolchain: "go1.27.3",
		RequiredShards: []string{"s-a", "s-b"},
		Fragments:      []ReviewFragment{prevFrag, rgPassFragment("run-1", OID("c1"), "s-b", "reviewer.r2", []string{"AC-B"}, "span-b")},
	}
	// 新提交改了共享公共接口 shared_api.go，虽然 s-a 审的 src/AC-A.go 字节未变，但依赖图把它传播到 s-a。
	// s-b 本轮已重审通过；s-a 没有新审，只拿旧区间未变的分片并附带复述引用请求保留。
	fragB2 := rgPassFragment("run-2", OID("c2"), "s-b", "reviewer.r2", []string{"AC-B"}, "span-b")
	fragA2 := rgPassFragment("run-2", OID("c2"), "s-a", "reviewer.r1", []string{"AC-A"}, "span-v1")
	fragA2.PriorEvidenceRef = prevFrag.EvidenceRef()
	cur := ReviewSnapshot{
		RunID: "run-2", Artifact: OID("c2"), Base: OID("base-1"), RuleDigest: "rd1", Toolchain: "go1.27.3",
		RequiredShards: []string{"s-a", "s-b"},
		Fragments:      []ReviewFragment{fragB2},
		ChangedFiles:   []string{"shared_api.go"},
	}
	graph := DomainGraph{
		Complete:   true,
		Edges:      map[string][]string{"shared_api.go": {"src/AC-A.go"}},
		KnownFiles: []string{"shared_api.go", "src/AC-A.go", "src/AC-B.go"},
	}
	out := AggregateApproved(prev, cur, []ReviewFragment{fragA2}, graph)
	if out.ShardDecisions["s-a"] != DecisionNeedReview || out.ApprovedForPublication() {
		t.Fatalf("依赖共享接口受影响的分片必须判 NeedReview，实际: %+v", out)
	}

	// 区间摘要变化（文件内容/源码区间变化）也必须重审。
	fragAChangedSpan := fragA2
	fragAChangedSpan.Covered = append([]Coverage(nil), fragA2.Covered...)
	fragAChangedSpan.Covered[0].SpanDigest = "span-v2"
	fragAChangedSpan.PriorEvidenceRef = prevFrag.EvidenceRef()
	curSpanChanged := cur
	curSpanChanged.ChangedFiles = []string{"docs/unrelated.md"}
	graphDocs := DomainGraph{Complete: true, KnownFiles: []string{"docs/unrelated.md", "src/AC-A.go", "src/AC-B.go"}}
	outSpan := AggregateApproved(prev, curSpanChanged, []ReviewFragment{fragAChangedSpan}, graphDocs)
	if outSpan.ShardDecisions["s-a"] != DecisionNeedReview {
		t.Fatalf("源码区间摘要变化的分片不能保留原结论: %+v", outSpan)
	}

	// 新提交引入变化导致区间摘要改变（即同路径但 SpanDigest 不同），验证区间核对本身生效：
	// prevF 区间摘要已变为新值，候选片段沿用旧 SpanDigest 时不得保留。
	prevNewSpan := prev
	updatedPrevF := prevFrag
	updatedPrevFCopy := append([]Coverage(nil), updatedPrevF.Covered...)
	updatedPrevFCopy[0].SpanDigest = "span-new-file"
	updatedPrevF.Covered = updatedPrevFCopy
	prevNewSpan.Fragments = []ReviewFragment{updatedPrevF}
	outNewSpan := AggregateApproved(prevNewSpan, curSpanChanged, []ReviewFragment{fragAChangedSpan}, graphDocs)
	if outNewSpan.ShardDecisions["s-a"] != DecisionNeedReview {
		t.Fatalf("候选片段 SpanDigest 与当前区间摘要不一致时必须重审: %+v", outNewSpan)
	}
	// 候选不能通过缩减声明文件清单（RequiredFiles）规避影响闭包核对。
	curFilesChanged := curSpanChanged
	curFilesChanged.ChangedFiles = []string{"src/other.go"}
	graphOther := DomainGraph{Complete: true, KnownFiles: []string{"src/other.go", "src/AC-A.go"}}
	shrunkFilesFrag := fragA2
	shrunkFilesFrag.RequiredFiles = []string{"src/unrelated.go"}
	outShrinkFiles := AggregateApproved(prev, curFilesChanged, []ReviewFragment{shrunkFilesFrag}, graphOther)
	if outShrinkFiles.ShardDecisions["s-a"] != DecisionNeedReview || outShrinkFiles.CanPublish {
		t.Fatalf("候选片段缩减 RequiredFiles 声明不得绕过闭包核对: %+v", outShrinkFiles)
	}

	// 工具链变化也不能复用测试/审阅证据。
	fragA2Tool := fragA2
	fragA2Tool.Toolchain = "go1.28.0"
	fragA2Tool.PriorEvidenceRef = prevFrag.EvidenceRef()
	curTool := curSpanChanged
	curTool.Toolchain = "go1.28.0"
	outTool := AggregateApproved(prev, curTool, []ReviewFragment{fragA2Tool}, graphDocs)
	if outTool.ShardDecisions["s-a"] != DecisionNeedReview || outTool.CanPublish || outTool.ApprovedForPublication() {
		t.Fatalf("工具链变化后不得保留旧证据，必须 NeedReview 不放行: %+v", outTool)
	}
	// 共享 DomainKey 相交而文件路径未改的情况同样必须重审。
	graphSharedDomain := DomainGraph{
		Complete:    true,
		KnownFiles:  []string{"config/global.yaml", "src/AC-A.go"},
		FileDomains: map[string][]agent.DomainKey{"config/global.yaml": {{Kind: "deps", Identity: "repo", Resource: "shared-config"}}},
	}
	curDom := curSpanChanged
	curDom.ChangedFiles = []string{"config/global.yaml"}
	domFrag := fragA2
	domFrag.RequiredDomains = []agent.DomainKey{{Kind: "deps", Identity: "repo", Resource: "shared-config"}}
	outDom := AggregateApproved(prev, curDom, []ReviewFragment{domFrag}, graphSharedDomain)
	if outDom.ShardDecisions["s-a"] != DecisionNeedReview {
		t.Fatalf("共享 DomainKey 相交的分片必须重审: %+v", outDom)
	}
}

func TestUnaffectedShardKeepsOriginalSnapshotOnlyWithEvidence(t *testing.T) {
	fragA := rgPassFragment("run-1", OID("c1"), "s-a", "reviewer.r1", []string{"AC-A"}, "span-a1")
	fragB := rgPassFragment("run-1", OID("c1"), "s-b", "reviewer.r2", []string{"AC-B"}, "span-b1")
	prev := ReviewSnapshot{
		RunID: "run-1", Artifact: OID("c1"), Base: OID("base-1"), RuleDigest: "rd1", Toolchain: "go1.27.3",
		RequiredShards: []string{"s-a", "s-b"}, Fragments: []ReviewFragment{fragA, fragB},
	}

	// s-a 被修改需重审；s-b 源码区间摘要未变、闭包不相交、规则工具链一致，且新审员明确复述引用原证据。
	newA := rgPassFragment("run-2", OID("c2"), "s-a", "reviewer.r1", []string{"AC-A"}, "span-a2")
	newA.Raw = rgFailBlockerJSON("B-1", "仍有问题")
	newA.RunID = "run-2"
	restateB := rgPassFragment("run-2", OID("c2"), "s-b", "reviewer.r2", []string{"AC-B"}, "span-b1")
	restateB.PriorEvidenceRef = fragB.EvidenceRef()
	cur := ReviewSnapshot{
		RunID: "run-2", Artifact: OID("c2"), Base: OID("base-1"), RuleDigest: "rd1", Toolchain: "go1.27.3",
		RequiredShards: []string{"s-a", "s-b"}, Fragments: []ReviewFragment{newA, restateB},
		ChangedFiles: []string{"src/AC-A.go"},
	}
	graph := DomainGraph{Complete: true, KnownFiles: []string{"src/AC-A.go", "src/AC-B.go"}}

	// 原分片对当前快照的证据保留成立 -> UnchangedEvidence，ReuseShards 含 s-b，但不把 s-a 的 pass 混入发布。
	out := AggregateApproved(prev, cur, cur.Fragments, graph)
	if !rgContainsStr(out.ReuseShards, "s-b") || out.RetainedFrom["s-b"] != fragB.EvidenceRef() {
		t.Fatalf("证据齐全且不相交的原结论应可保留原快照结论: %+v", out)
	}
	if out.ShardDecisions["s-a"] == DecisionUnchangedEvidence {
		t.Fatalf("变化范围所在分片不能保留原证据")
	}

	// 缺 PriorEvidenceRef 明确复述 -> 不得保留，只能 NeedReview。
	noRef := restateB
	noRef.PriorEvidenceRef = ""
	outNoRef := AggregateApproved(prev, cur, []ReviewFragment{newA, noRef}, graph)
	if rgContainsStr(outNoRef.ReuseShards, "s-b") || outNoRef.ShardDecisions["s-b"] != DecisionNeedReview {
		t.Fatalf("缺少当前快照明确复述的分片必须重审: %+v", outNoRef)
	}

	// 依赖图声明不完整（未知依赖）-> 不得推断不受影响。
	incompleteGraph := DomainGraph{Complete: false, KnownFiles: []string{"src/AC-A.go", "src/AC-B.go"}}
	outUnknown := AggregateApproved(prev, cur, []ReviewFragment{newA, restateB}, incompleteGraph)
	if rgContainsStr(outUnknown.ReuseShards, "s-b") || outUnknown.ShardDecisions["s-b"] != DecisionNeedReview {
		t.Fatalf("依赖闭包不完整时必须重审: %+v", outUnknown)
	}

	// 声明字段缺失 / Complete=false -> NeedHuman 而非自动保留。
	badCovB := restateB
	badCovB.Covered = []Coverage{{AC: "AC-B", SourceRef: "src/AC-B.go", SpanDigest: "span-b1", Complete: false}}
	outInc := AggregateApproved(prev, cur, []ReviewFragment{newA, badCovB}, graph)
	if outInc.ShardDecisions["s-b"] != DecisionNeedHuman {
		t.Fatalf("Complete=false 的证据必须交 NeedHuman: %+v", outInc)
	}
	nilDepsB := restateB
	nilDepsB.Dependencies = nil
	outNilDeps := AggregateApproved(prev, cur, []ReviewFragment{newA, nilDepsB}, graph)
	if outNilDeps.ShardDecisions["s-b"] != DecisionNeedHuman {
		t.Fatalf("Dependencies 未声明（nil）必须交 NeedHuman: %+v", outNilDeps)
	}

	// 当所有必需分片都已确认（重审后的新 pass 与合法保留）且指向当前快照时，才可放行。
	passA := rgPassFragment("run-2", OID("c2"), "s-a", "reviewer.r1", []string{"AC-A"}, "span-a2")
	curAll := cur
	curAll.Fragments = []ReviewFragment{passA}
	outAll := AggregateApproved(prev, curAll, []ReviewFragment{restateB}, graph)
	if outAll.Decision != DecisionApproved || !outAll.CanPublish || !outAll.ApprovedForPublication() {
		t.Fatalf("全部分片已对当前快照确认且无 blocker 时允许发布: %+v", outAll)
	}
}

func TestMovedNewCommitNeverReusesPass(t *testing.T) {
	oldF := rgPassFragment("run-1", OID("commit-old"), "s-1", "reviewer.r1", []string{"AC-1"}, "span-1")
	prev := ReviewSnapshot{
		RunID: "run-1", Artifact: OID("commit-old"), Base: OID("base-1"), RuleDigest: "rd1", Toolchain: "go1.27.3",
		RequiredShards: []string{"s-1"}, Fragments: []ReviewFragment{oldF},
	}
	// 新提交只把旧 fragment 传进 current.Artifact=新提交 的场景。
	staleCur := ReviewSnapshot{
		RunID: "run-2", Artifact: OID("commit-new"), Base: OID("base-1"), RuleDigest: "rd1", Toolchain: "go1.27.3",
		RequiredShards: []string{"s-1"}, ChangedFiles: []string{"docs/readme.md"},
	}
	graph := DomainGraph{Complete: true, KnownFiles: []string{"docs/readme.md", "src/AC-1.go"}}
	out := AggregateApproved(prev, staleCur, []ReviewFragment{oldF}, graph)
	if out.Decision != DecisionNeedReview {
		t.Fatalf("旧提交 pass 对新提交应判 NeedReview（当前裁定结果: %+v）", out)
	}
	if out.ApprovedForPublication() || out.CanPublish || out.Decision == DecisionApproved {
		t.Fatalf("旧提交 pass 绝不能为新提交放行: %+v", out)
	}

	// 即使候选带上伪造的复述引用，只要其 Artifact 仍是旧提交（非本轮新审、也非合格保留）就不放行。
	staleForged := oldF
	staleForged.PriorEvidenceRef = "forged-ref"
	staleForged.RunID = "run-1"
	if outForged := AggregateApproved(prev, staleCur, []ReviewFragment{staleForged}, graph); outForged.ApprovedForPublication() {
		t.Fatalf("旧 Artifact 片段伪造 PriorEvidenceRef 不得放行新提交: %+v", outForged)
	}
	// 正向对照：针对新提交 commit-new 的新审 pass 到达后，同一闸门正常放行。
	freshF := rgPassFragment("run-2", OID("commit-new"), "s-1", "reviewer.r1", []string{"AC-1"}, "span-1")
	curFresh := staleCur
	curFresh.Fragments = []ReviewFragment{freshF}
	if outFresh := AggregateApproved(prev, curFresh, nil, graph); !outFresh.ApprovedForPublication() {
		t.Fatalf("当前提交新审 pass 到达后应可放行: %+v", outFresh)
	}

	// 同时闸门层面：Artifact 指向旧 commit 的分片提交到本轮也绝不放行。
	spec := rgReviewSpec("s-1", "reviewer.r1", "AC-1")
	g := NewReviewGate([]ReviewShardSpec{spec})
	staleMeta := rgShardMeta(spec)
	staleMeta.Artifact = OID("commit-old")
	g.Submit(spec.ShardID, rgPassReviewJSON("旧提交通过"), staleMeta)
	d := g.Decision()
	if d.Approved || d.CanPublish {
		t.Fatalf("闸门将旧 Artifact 分片拒收/不放行: %+v", d)
	}
}

func TestReviewScopedIssueKeyDistinguishesTwoReviewers(t *testing.T) {
	s1 := rgReviewSpec("s-1", "reviewer.reviewer-1", "AC-1")
	s2 := rgReviewSpec("s-2", "reviewer.reviewer-2", "AC-2")
	g := NewReviewGate([]ReviewShardSpec{s1, s2})
	g.Submit(s1.ShardID, rgFailBlockerJSON("B-1", "审员1发现的panic"), rgShardMeta(s1))
	g.Submit(s2.ShardID, rgFailBlockerJSON("B-1", "审员2发现的竞态"), rgShardMeta(s2))

	d := g.Decision()
	if len(d.Issues) != 2 {
		t.Fatalf("两个不同成员的同名 B-1 必须是两个独立 IssueRef: %+v", d.Issues)
	}
	if d.Issues[0].Member == d.Issues[1].Member {
		t.Fatalf("IssueRef 不得合并或覆盖不同成员: %+v", d.Issues)
	}
	key1 := verdict.IssueKey{Member: d.Issues[0].Member, Issue: d.Issues[0].IssueID}
	key2 := verdict.IssueKey{Member: d.Issues[1].Member, Issue: d.Issues[1].IssueID}
	byKey := map[verdict.IssueKey]string{}
	for _, sc := range d.ScopedIssues {
		byKey[sc.Key()] = sc.Issue.Title
	}
	if byKey[key1] != "审员1发现的panic" || byKey[key2] != "审员2发现的竞态" {
		t.Fatalf("各成员 issue 标题不得互相覆盖: %+v", byKey)
	}
	shown1 := verdict.FormatIssueRef(d.Issues[0])
	shown2 := verdict.FormatIssueRef(d.Issues[1])
	if shown1 != "reviewer.reviewer-1~B-1" || shown2 != "reviewer.reviewer-2~B-1" || shown1 == shown2 {
		t.Fatalf("展示 ID 格式应为 member~issue: %q %q", shown1, shown2)
	}
	prompt := d.ReworkPrompt("WP-1")
	if !strings.Contains(prompt, "reviewer.reviewer-1~B-1") || !strings.Contains(prompt, "审员2发现的竞态") || !strings.Contains(prompt, "判空后再用") {
		t.Fatalf("打回提示应按编号列出两个审员的 issue 标题和建议:\n%s", prompt)
	}
}

func TestManualDecisionCannotPoseAsAutomaticPass(t *testing.T) {
	spec := rgReviewSpec("s-1", "reviewer.r1", "AC-1")
	g := NewReviewGate([]ReviewShardSpec{spec})
	meta := rgShardMeta(spec)
	meta.Source = "manual"
	meta.RunID = "run-manual-approve"
	out, err := g.Submit(spec.ShardID, rgPassReviewJSON("人工手动 approve"), meta)
	if err != nil {
		t.Fatalf("人工证据可登记但不得冒充自动 pass: %v", err)
	}
	if out.State == ShardSlotValid && out.NormalizedVerdict == "pass" && g.Decision().Approved {
		t.Fatalf("人工证据不得被当作自动审阅 pass")
	}
	d := g.Decision()
	if d.Approved || d.CanPublish {
		t.Fatalf("人工 approve 不能自动放行: %+v", d)
	}

	// 在 AggregateApproved 中人工证据片段也不能被保留为自动 pass。
	manualFrag := rgPassFragment("run-1", OID("c1"), "s-1", "reviewer.r1", []string{"AC-1"}, "span-1")
	manualFrag.Source = "manual"
	prev := ReviewSnapshot{
		RunID: "run-1", Artifact: OID("c1"), Base: OID("base-1"), RuleDigest: "rd1", Toolchain: "go1.27.3",
		RequiredShards: []string{"s-1"}, Fragments: []ReviewFragment{manualFrag},
	}
	curFrag := manualFrag
	curFrag.Artifact = OID("c2")
	curFrag.RunID = "run-2"
	curFrag.PriorEvidenceRef = manualFrag.EvidenceRef()
	cur := ReviewSnapshot{
		RunID: "run-2", Artifact: OID("c2"), Base: OID("base-1"), RuleDigest: "rd1", Toolchain: "go1.27.3",
		RequiredShards: []string{"s-1"}, Fragments: []ReviewFragment{curFrag},
	}
	outAgg := AggregateApproved(prev, cur, []ReviewFragment{curFrag}, DomainGraph{Complete: true, KnownFiles: []string{"src/AC-1.go"}})
	if outAgg.ApprovedForPublication() || outAgg.Decision == DecisionApproved || rgContainsStr(outAgg.ReuseShards, "s-1") {
		t.Fatalf("AggregateApproved 不得把 manual 证据当自动审阅 pass: %+v", outAgg)
	}
}

func rgContainsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestGateRegressionAggregateBlockedAndPassWithBlocker(t *testing.T) {
	graph := DomainGraph{Complete: true, KnownFiles: []string{"src/AC-1.go", "src/AC-2.go"}}
	// C1：一个 fresh blocker fail + 一个 fresh pass，整体必须 DecisionBlocked 且不可发布。
	f1 := rgPassFragment("run-2", OID("c2"), "s-1", "reviewer.r1", []string{"AC-1"}, "s1")
	f1.Raw = rgFailBlockerJSON("B-1", "真实 blocker")
	f2 := rgPassFragment("run-2", OID("c2"), "s-2", "reviewer.r2", []string{"AC-2"}, "s2")
	cur := ReviewSnapshot{
		RunID: "run-2", Artifact: OID("c2"), Base: OID("base-1"), RuleDigest: "rd1", Toolchain: "go1.27.3",
		RequiredShards: []string{"s-1", "s-2"}, Fragments: []ReviewFragment{f1, f2},
	}
	out := AggregateApproved(ReviewSnapshot{}, cur, nil, graph)
	if out.Decision != DecisionBlocked || out.CanPublish || out.ApprovedForPublication() {
		t.Fatalf("C1: fresh blocker fail + fresh pass 整体必须 Blocked 不放行: %+v", out)
	}
	if len(out.BlockedShards) != 1 || out.BlockedShards[0] != "s-1" {
		t.Fatalf("BlockedShards 应精确为 [s-1]: %v", out.BlockedShards)
	}

	// C2：verdict 写 "pass" 但 issues 含 severity=blocker 也必须判 Blocked。
	fBadPass := rgPassFragment("run-2", OID("c2"), "s-1", "reviewer.r1", []string{"AC-1"}, "s1")
	fBadPass.Raw = []byte(`{"verdict":"pass","summary":"自称通过","issues":[{"id":"B-9","severity":"blocker","file":"src/AC-1.go","line":1,"ac":"AC-1","title":"隐藏阻断","detail":"空指针","suggestion":"判空"}]}`)
	cur2 := cur
	cur2.Fragments = []ReviewFragment{fBadPass}
	out2 := AggregateApproved(ReviewSnapshot{}, cur2, nil, graph)
	if out2.ShardDecisions["s-1"] != DecisionBlocked || out2.Decision != DecisionBlocked || out2.CanPublish {
		t.Fatalf("C2: verdict=pass 含 blocker issue 必须判 Blocked: %+v", out2)
	}

	// schema 损坏的 fresh JSON 应交 NeedHuman 而非 Approved。
	fSchemaErr := rgPassFragment("run-2", OID("c2"), "s-1", "reviewer.r1", []string{"AC-1"}, "s1")
	fSchemaErr.Raw = []byte(`{"verdict":"pass"`)
	cur3 := cur
	cur3.Fragments = []ReviewFragment{fSchemaErr}
	out3 := AggregateApproved(ReviewSnapshot{}, cur3, nil, graph)
	if out3.ShardDecisions["s-1"] != DecisionNeedHuman || out3.Decision != DecisionNeedHuman || out3.CanPublish {
		t.Fatalf("损坏 JSON 必须判 NeedHuman 不可放行: %+v", out3)
	}
}

func TestGateRegressionRetainEvidenceStrictGuards(t *testing.T) {
	graph := DomainGraph{Complete: true, KnownFiles: []string{"docs/other.md", "src/AC-1.go", "src/AC-2.go"}}
	baseFrag := rgPassFragment("run-1", OID("c1"), "s-1", "reviewer.r1", []string{"AC-1", "AC-2"}, "span-1")
	prev := ReviewSnapshot{
		RunID: "run-1", Artifact: OID("c1"), Base: OID("base-1"), RuleDigest: "rd1", Toolchain: "go1.27.3",
		RequiredShards: []string{"s-1"}, Fragments: []ReviewFragment{baseFrag},
	}
	curCand := func() ReviewSnapshot {
		return ReviewSnapshot{
			RunID: "run-2", Artifact: OID("c2"), Base: OID("base-1"), RuleDigest: "rd1", Toolchain: "go1.27.3",
			RequiredShards: []string{"s-1"}, ChangedFiles: []string{"docs/other.md"},
		}
	}
	okCand := func() ReviewFragment {
		f := rgPassFragment("run-2", OID("c2"), "s-1", "reviewer.r1", []string{"AC-1", "AC-2"}, "span-1")
		f.Covered[0].SourceRef, f.Covered[1].SourceRef = "src/AC-1.go", "src/AC-2.go"
		f.PriorEvidenceRef = baseFrag.EvidenceRef()
		return f
	}
	pf := baseFrag
	pf.Covered = append([]Coverage(nil), baseFrag.Covered...)
	pf.Covered[1].SourceRef = "src/AC-2.go"
	prev.Fragments = []ReviewFragment{pf}

	// 正向对照：满足全部证据条件的候选可保留原范围结论，但整体为 UnchangedEvidence 不直接签发新发布。
	cur0 := curCand()
	outOK := AggregateApproved(prev, cur0, []ReviewFragment{okCand()}, graph)
	if outOK.Decision != DecisionUnchangedEvidence || outOK.CanPublish || len(outOK.ReuseShards) != 1 {
		t.Fatalf("正向对照应保留原结论 UnchangedEvidence: %+v", outOK)
	}

	// C3-a：prevF.Raw 本身是 blocker fail（外部未填 UnresolvedBlockerShardIDs）-> 不可保留。
	prevBadRaw := prev
	badPrev := pf
	badPrev.Raw = rgFailBlockerJSON("B-7", "上轮未消解阻断")
	badCand := okCand()
	badCand.PriorEvidenceRef = badPrev.EvidenceRef()
	prevBadRaw.Fragments = []ReviewFragment{badPrev}
	outBadRaw := AggregateApproved(prevBadRaw, cur0, []ReviewFragment{badCand}, graph)
	if outBadRaw.Decision != DecisionNeedReview || outBadRaw.ShardDecisions["s-1"] != DecisionNeedReview || len(outBadRaw.ReuseShards) != 0 || outBadRaw.Diagnostics["s-1"] == "" {
		t.Fatalf("上轮含 blocker 原结论不得被保留，且必须给出诊断: %+v", outBadRaw)
	}

	// C3-b：候选悄悄缩减 RequiredAC 集合 -> NeedHuman，不得放行。
	shrink := okCand()
	shrink.RequiredAC = []string{"AC-1"}
	shrink.Covered = shrink.Covered[:1]
	outShrink := AggregateApproved(prev, cur0, []ReviewFragment{shrink}, graph)
	if outShrink.ShardDecisions["s-1"] != DecisionNeedHuman || outShrink.CanPublish {
		t.Fatalf("缩减 RequiredAC 必须判 NeedHuman: %+v", outShrink)
	}

	// C3-c：改 Raw 后原 EvidenceRef（绑定 Raw 哈希）不匹配 -> NeedReview。
	alteredPrev := pf
	alteredPrev.Raw = rgPassReviewJSON("被篡改但自称 pass 的另一份 Raw")
	prevAltered := prev
	prevAltered.Fragments = []ReviewFragment{alteredPrev}
	outTamper := AggregateApproved(prevAltered, cur0, []ReviewFragment{okCand()}, graph)
	if outTamper.ShardDecisions["s-1"] != DecisionNeedReview || len(outTamper.ReuseShards) != 0 {
		t.Fatalf("Raw 改变后 EvidenceRef 应不同，原复述引用必须失效: %+v", outTamper)
	}
	// 换人后 EvidenceRef 也须变化。
	otherMember := pf
	otherMember.Member = "reviewer.other"
	if otherMember.EvidenceRef() == pf.EvidenceRef() {
		t.Fatalf("不同成员的 EvidenceRef 必须不同")
	}

	// I1：Base 前移不可保留 UnchangedEvidence。
	curBaseMoved := cur0
	curBaseMoved.Base = OID("base-moved")
	movedBaseCand := okCand()
	movedBaseCand.Base = OID("base-moved")
	outBase := AggregateApproved(prev, curBaseMoved, []ReviewFragment{movedBaseCand}, graph)
	if outBase.ShardDecisions["s-1"] != DecisionNeedReview || outBase.CanPublish {
		t.Fatalf("Base 前移后不得保留旧 base...head 结论: %+v", outBase)
	}
	// C3-d：省略 previous.RequiredShards / UnresolvedBlockerShardIDs 中的分片必须仍被要求重审，不可因未列 current 而忽略。
	curOmit := curCand()
	curOmit.RequiredShards = nil
	prevWithUnresolved := prev
	prevWithUnresolved.RequiredShards = []string{"s-1", "s-missing-blocker"}
	prevWithUnresolved.UnresolvedBlockerShardIDs = []string{"s-missing-blocker"}
	outOmit := AggregateApproved(prevWithUnresolved, curOmit, []ReviewFragment{okCand()}, graph)
	if outOmit.ShardDecisions["s-missing-blocker"] != DecisionNeedReview || outOmit.CanPublish || outOmit.Decision != DecisionNeedReview {
		t.Fatalf("未消解 blocker 槽位不得因未列入 current.RequiredShards 而被忽略: %+v", outOmit)
	}

	// C3-e：未消解 blocker 分片即使候选无 blocker 且试图保留也强制 NeedReview（只有 fresh 重审 pass 才能解除）。
	prevUB := prev
	prevUB.UnresolvedBlockerShardIDs = []string{"s-1"}
	outUB := AggregateApproved(prevUB, cur0, []ReviewFragment{okCand()}, graph)
	if outUB.ShardDecisions["s-1"] != DecisionNeedReview || outUB.CanPublish {
		t.Fatalf("未消解 blocker 分片只有保留候选时必须重审: %+v", outUB)
	}
}
