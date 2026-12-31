package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

func m3RoleMemberSelectProjection(t *testing.T) Projection {
	t.Helper()
	proj := p46TesterCustomFirstProjection(t)
	for i := range proj.RoleTemplates {
		if proj.RoleTemplates[i].ID != "analyst" {
			continue
		}
		// Match the real engine projection: analyst.analyst has no instance yet
		// ("未指定实例（跟随实例默认）"), so the select shows its placeholder.
		proj.RoleTemplates[i].Members = []RoleMemberSummary{{
			LocalID: "analyst", MemberID: "analyst.analyst", ModelMode: "follow",
		}}
	}
	return proj
}

// TestM3MemberInstanceSelectSurvivesPeriodicRefresh covers the real-window report:
// hovering the member instance select made its border flash, and opening it showed
// the options only briefly before they vanished before a choice could be made.
//
// The 400ms rev refresh used to rebuild the whole role-team Dynamic every tick,
// replacing ant.Select and its internal hover/focus/open signals. The role team is
// now keyed by its own signature: unchanged refreshes and unrelated chat updates
// must keep the open dropdown usable; choosing an instance and saving must still
// rebuild from the new draft and emit the exact set-role-members command.
func TestM3MemberInstanceSelectSurvivesPeriodicRefresh(t *testing.T) {
	eng := newM3RoleEditDeleteFake(m3RoleMemberSelectProjection(t))
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}

	p46TesterClickScrolling(t, tt, bump, "编辑成员")
	if e := c.View().RoleEdit; e == nil || e.RoleID != "analyst" || e.Custom || e.Create {
		t.Fatalf("expected analyst member editor, got %+v", c.View().RoleEdit)
	}

	opened := false
	for i := 0; i < 40; i++ {
		if err := tt.Click("选择可用实例"); err == nil {
			opened = true
			break
		}
		var delta float32 = 300
		if rect, ok := tt.Find("选择可用实例"); ok && rect.Y < 0 {
			delta = -300
		}
		tt.Scroll(myui.Point{X: 700, Y: 300}, 0, delta)
		tt.Frame()
	}
	if !opened {
		t.Fatalf("could not open the instance select")
	}
	tt.Frame()
	if _, ok := tt.Find("dsh-b（DSH B）"); !ok {
		t.Fatalf("instance options are not open after clicking the select")
	}

	// A periodic refresh with an unchanged View must not rebuild the select.
	bump()
	if _, ok := tt.Find("dsh-b（DSH B）"); !ok {
		t.Fatalf("unchanged periodic refresh closed the open instance select")
	}

	// An unrelated projection update (chat feed) must not rebuild the role team either.
	c.SetMessages([]Message{{
		ID: "m-refresh", RunID: "s1-run", Author: "system", Kind: "system",
		Body: "run progress refresh", Summary: "run progress refresh",
	}})
	bump()
	if _, ok := tt.Find("dsh-b（DSH B）"); !ok {
		t.Fatalf("unrelated chat refresh closed the open instance select")
	}

	if err := tt.Click("dsh-b（DSH B）"); err != nil {
		t.Fatalf("choosing an instance after refresh: %v", err)
	}
	bump()
	if e := c.View().RoleEdit; e == nil || len(e.Members) == 0 || e.Members[0].AgentID != "dsh-b" {
		t.Fatalf("instance choice did not reach the role draft: %+v", e)
	}

	p46TesterClickScrolling(t, tt, bump, "保存成员")
	bump()
	saves := p7UIHasCmd(eng.cmds, "set-role-members")
	if len(saves) != 1 {
		t.Fatalf("saving the member choice should send one set-role-members, got %+v", eng.cmds)
	}
	fields := saves[0].Fields
	if fields["role"] != "analyst" ||
		!strings.Contains(fields["members"], `"localId":"analyst"`) ||
		!strings.Contains(fields["members"], `"agent":"dsh-b"`) {
		t.Fatalf("saved member choice fields = %+v", fields)
	}
}
