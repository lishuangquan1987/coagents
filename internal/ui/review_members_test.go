package ui

import (
	"strings"
	"testing"
)

// TestReviewMembersCloneAndRender 覆盖多值审阅成员的 UI 契约：卡片深拷贝必须复制 ReviewMembers 切片，
// 多成员优先按“r1、r2”展示；旧的仅单值 ReviewMember（legacy/单审）保持原显示，不被新字段破坏。
func TestReviewMembersCloneAndRender(t *testing.T) {
	t.Run("cloneReviewCardView deep copies ReviewMembers", func(t *testing.T) {
		orig := ReviewCardView{ReviewMember: "reviewer.r2", ReviewMembers: []string{"reviewer.r1", "reviewer.r2"}}
		clone := cloneReviewCardView(orig)
		clone.ReviewMembers[0] = "MUTATED"
		clone.ReviewMembers = append(clone.ReviewMembers, "INJECTED")
		if len(orig.ReviewMembers) != 2 || orig.ReviewMembers[0] != "reviewer.r1" || orig.ReviewMembers[1] != "reviewer.r2" {
			t.Fatalf("cloneReviewCardView must deep-copy ReviewMembers; original changed to %v", orig.ReviewMembers)
		}
	})

	t.Run("multi-member render wins over legacy single value", func(t *testing.T) {
		lines := m3ReviewCardLines(CardView{ID: "card-r", Kind: CardKindReview, Review: &ReviewCardView{
			ReviewMember: "reviewer.r2", ReviewMembers: []string{"reviewer.r1", "reviewer.r2"},
			ArtifactSHA: "cand", RuleDigest: "rule", Verdict: "pass", ReviewPassed: true,
		}})
		joined := strings.Join(lines, "\n")
		if !strings.Contains(joined, "审阅成员：reviewer.r1、reviewer.r2") {
			t.Fatalf("multi-member review card must list all approving reviewers in order: %q", joined)
		}
		if strings.Contains(joined, "审阅成员：reviewer.r2\n") {
			t.Fatalf("multi-member review card must not fall back to single last reviewer only: %q", joined)
		}
	})

	t.Run("legacy single member falls back unchanged", func(t *testing.T) {
		lines := m3ReviewCardLines(CardView{ID: "card-legacy", Kind: CardKindReview, Review: &ReviewCardView{
			ReviewMember: "reviewer.legacy", Verdict: "incomplete",
		}})
		joined := strings.Join(lines, "\n")
		if !strings.Contains(joined, "审阅成员：reviewer.legacy") || strings.Contains(joined, "审阅成员：reviewer.legacy、") {
			t.Fatalf("legacy single ReviewMember must render exactly as before: %q", joined)
		}
	})
}
