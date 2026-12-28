package engine

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/agent"
)

// TestOrderedReviewMembersUsesShardOrderDedupAndSkipsEmpty 固化 GateApproved 写入 ReviewMembers 的纯映射：
// 按 Decision.Fragments（ReviewShards 槽位序）保留首次出现顺序、去重、跳过空成员；空输入返回 nil。
func TestOrderedReviewMembersUsesShardOrderDedupAndSkipsEmpty(t *testing.T) {
	cases := []struct {
		name      string
		fragments []ReviewFragment
		want      []agent.MemberID
	}{
		{name: "nil", fragments: nil, want: nil},
		{name: "empty", fragments: []ReviewFragment{}, want: nil},
		{name: "empty members only", fragments: []ReviewFragment{{}, {Member: ""}}, want: nil},
		{name: "single passes through", fragments: []ReviewFragment{{Member: "reviewer.r1"}}, want: []agent.MemberID{"reviewer.r1"}},
		{
			name: "preserves fragment order not alphabetical",
			fragments: []ReviewFragment{
				{ShardID: "WP-1-sh2", Member: "reviewer.r2"},
				{ShardID: "WP-1-sh1", Member: "reviewer.r1"},
			},
			want: []agent.MemberID{"reviewer.r2", "reviewer.r1"},
		},
		{
			name: "dedupes and skips empty",
			fragments: []ReviewFragment{
				{ShardID: "s1", Member: ""},
				{ShardID: "s2", Member: "reviewer.r1"},
				{ShardID: "s3", Member: "reviewer.r2"},
				{ShardID: "s4", Member: "reviewer.r1"},
			},
			want: []agent.MemberID{"reviewer.r1", "reviewer.r2"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := orderedReviewMembers(tc.fragments); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("orderedReviewMembers() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestReviewMembersClearedWhenCandidateInvalidated 验证 ReviewMembers 多值仅描述当前已批准候选：
// 新 HEAD（自动 rework/续改）与人工打回失效旧候选时必须清空，不能把旧成员带到新轮；既有单值
// ReviewMember 的保留语义由各自调用路径维持（这里固化新 HEAD 仍保留单值供 legacy 回退）。
func TestReviewMembersClearedWhenCandidateInvalidated(t *testing.T) {
	e := &Engine{}
	st := &RunState{ID: "run-review-members"}
	pkg := &PackageState{
		ID: "WP-1", ReviewMember: "reviewer.r2", ReviewMembers: []agent.MemberID{"reviewer.r1", "reviewer.r2"},
		ReviewCandidateSHA: "cand", ApprovedSHA: "cand", ReviewPassed: true, PendingDigest: "digest",
		PendingCandidateSHA: "cand", PendingManualOnly: true,
	}
	e.invalidateReviewCandidateForNewHead(st, pkg)
	if pkg.ReviewMembers != nil {
		t.Fatalf("new-head invalidation must clear ReviewMembers, got %v", pkg.ReviewMembers)
	}
	if pkg.ReviewMember != "reviewer.r2" {
		t.Fatalf("existing single ReviewMember fallback must stay unchanged by new-head invalidation, got %q", pkg.ReviewMember)
	}
	if pkg.ReviewCandidateSHA != "" || pkg.ReviewPassed || pkg.PendingDigest != "" || pkg.PendingCandidateSHA != "" || pkg.PendingManualOnly {
		t.Fatalf("new-head invalidation must clear existing candidate/pending bindings: %+v", pkg)
	}

	manual := &PackageState{
		ID: "WP-2", ReviewMember: "reviewer.r2", ReviewMembers: []agent.MemberID{"reviewer.r1", "reviewer.r2"},
		ReviewCandidateSHA: "cand", ApprovedSHA: "cand", ReviewPassed: true,
	}
	e.invalidateReviewCandidateForManualRework(st, manual)
	if manual.ReviewMembers != nil {
		t.Fatalf("manual-rework invalidation must clear ReviewMembers, got %v", manual.ReviewMembers)
	}
	if manual.ReviewCandidateSHA != "" || manual.ApprovedSHA != "" || manual.ReviewPassed {
		t.Fatalf("manual-rework invalidation must clear candidate approval fields: %+v", manual)
	}
}

// TestReviewMembersJSONContract 固化 PackageState 持久化契约：多值以非空 reviewMembers 数组写入并原样
// 解码；未设置（legacy/单审/人工路径）时因 omitempty 不写入，旧快照向后兼容。
func TestReviewMembersJSONContract(t *testing.T) {
	pkg := PackageState{ID: "WP-1", ReviewMembers: []agent.MemberID{"reviewer.r1", "reviewer.r2"}}
	raw, err := json.Marshal(pkg)
	if err != nil {
		t.Fatalf("marshal PackageState: %v", err)
	}
	if !strings.Contains(string(raw), `"reviewMembers":["reviewer.r1","reviewer.r2"]`) {
		t.Fatalf("PackageState JSON must persist ordered multi-value reviewMembers, got %s", raw)
	}
	var back PackageState
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal PackageState: %v", err)
	}
	if !reflect.DeepEqual(back.ReviewMembers, pkg.ReviewMembers) {
		t.Fatalf("ReviewMembers JSON round-trip = %v, want %v", back.ReviewMembers, pkg.ReviewMembers)
	}
	legacy, err := json.Marshal(PackageState{ID: "WP-legacy", ReviewMember: "reviewer.r1"})
	if err != nil {
		t.Fatalf("marshal legacy PackageState: %v", err)
	}
	if strings.Contains(string(legacy), "reviewMembers") {
		t.Fatalf("nil ReviewMembers must be omitted for legacy compatibility, got %s", legacy)
	}
}
