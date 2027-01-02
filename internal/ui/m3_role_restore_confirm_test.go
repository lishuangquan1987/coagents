package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// round135RestoreProjection 只让内置 coder 行有覆盖/可恢复默认，避免多个“恢复默认”按钮在 Tester 中歧义。
func round135RestoreProjection() Projection {
	p := p7UIProjection(true)
	for i := range p.RoleTemplates {
		if p.RoleTemplates[i].ID == "reviewer" {
			p.RoleTemplates[i].Source = "builtin"
			p.RoleTemplates[i].Modified = false
		}
	}
	return p
}

// TestRound135RestoreDefaultTwoStepTester（Goal Round14，恢复默认防误触）：1584×1067 production 角色面板中
// 首次点「恢复默认」只打开行内二次确认（展示生效覆盖层/工作区/真实分层影响，零命令）；取消清确认零命令；
// 再次打开后「确认恢复默认」才发精确 restore-role-default，清确认并回到普通按钮。旧行为一键即发已改。
func TestRound135RestoreDefaultTwoStepTester(t *testing.T) {
	eng := newM3BuiltinRoleEditFake(round135RestoreProjection())
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	round123OpenRolesPanel(t, tt, bump)

	p46TesterClickScrolling(t, tt, bump, "恢复默认")
	if len(eng.cmds) != 0 {
		t.Fatalf("首次点击恢复默认只应打开确认，不得发命令：%+v", eng.cmds)
	}
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"待恢复默认：代码编写者（coder）",
		"当前生效覆盖层：" + m3RoleScopeText("user"),
		"当前工作区：" + p7UIWorkspace,
		"确认后只删除该角色在当前生效层的覆盖文件（存在工作区覆盖时先删工作区层；否则删用户层）。",
		"若更低层仍有覆盖，会回落到该层并继续生效，可再次恢复默认。",
		"确认恢复默认",
		"取消",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("恢复默认确认区应显示 %q；texts=%v", want, tt.Texts())
		}
	}
	if _, ok := tt.Find("恢复默认"); ok {
		t.Fatal("待确认期间原「恢复默认」按钮应隐藏，避免绕过二次确认")
	}

	// 取消：只清本地确认，零命令，普通按钮恢复。
	p46TesterClickScrolling(t, tt, bump, "取消")
	if len(eng.cmds) != 0 {
		t.Fatalf("取消恢复默认确认不得发命令：%+v", eng.cmds)
	}
	joined = strings.Join(tt.Texts(), "\n")
	if strings.Contains(joined, "确认恢复默认") || strings.Contains(joined, "待恢复默认：") {
		t.Fatalf("取消后确认区应消失：texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("恢复默认"); !ok {
		t.Fatal("取消后应重新显示「恢复默认」按钮")
	}

	// 再次打开并确认：才发精确 restore-role-default；待确认清除、普通按钮回来。
	p46TesterClickScrolling(t, tt, bump, "恢复默认")
	if len(eng.cmds) != 0 {
		t.Fatalf("再次打开确认仍不得发命令：%+v", eng.cmds)
	}
	p46TesterClickScrolling(t, tt, bump, "确认恢复默认")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "restore-role-default" {
		t.Fatalf("确认恢复默认应发一条精确 restore-role-default：%+v", eng.cmds)
	}
	fields := eng.cmds[0].Fields
	if fields["role"] != "coder" || fields["scope"] != "" || fields["workspace"] != p7UIWorkspace {
		t.Fatalf("确认恢复默认命令字段不符：%+v", fields)
	}
	joined = strings.Join(tt.Texts(), "\n")
	if strings.Contains(joined, "确认恢复默认") || strings.Contains(joined, "待恢复默认：") {
		t.Fatalf("确认发送后确认区应消失：texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("恢复默认"); !ok {
		t.Fatal("确认发送后应回到普通恢复默认按钮（fake 恢复后仍为覆盖态）")
	}
}

// TestRound135RestoreDefaultDirtyClickGuardsViaLatestView：角色编辑草稿已变脏（甚至尚未等到 rev 重绘）时点
// 「恢复默认」仍走既有脏草稿保护：不打开确认、不发命令、保留草稿并显示 Notice；不能被新的确认流程绕开。
func TestRound135RestoreDefaultDirtyClickGuardsViaLatestView(t *testing.T) {
	eng := newM3BuiltinRoleEditFake(round135RestoreProjection())
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	p46TesterClickScrolling(t, tt, bump, "代码编写者（1 个成员）")
	if e := c.View().RoleEdit; e == nil || e.RoleID != "coder" || e.Create || e.Custom {
		t.Fatalf("应从角色坞打开内置 coder 成员编辑草稿：%+v", e)
	}
	// 直接改 controller 草稿但不立即 bump：渲染树里的行仍是干净快照；点击回调须读最新视图并拦下。
	if err := c.SetRoleMemberField(0, "localId", "c1-edited"); err != nil {
		t.Fatalf("SetRoleMemberField: %v", err)
	}
	p46TesterClickScrolling(t, tt, bump, "恢复默认")
	if len(eng.cmds) != 0 {
		t.Fatalf("脏草稿时点恢复默认不得发命令（也不得先打开确认再发）：%+v", eng.cmds)
	}
	v := c.View()
	if v.RoleEdit == nil || !v.RoleEdit.Dirty || len(v.RoleEdit.Members) == 0 || v.RoleEdit.Members[0].LocalID != "c1-edited" {
		t.Fatalf("被拦下后应保留脏草稿及用户修改：%+v", v.RoleEdit)
	}
	if !strings.Contains(v.Notice, "未保存修改") || !strings.Contains(v.Notice, "恢复默认") {
		t.Fatalf("脏草稿点恢复默认应有未保存提示：%q", v.Notice)
	}
	joined := strings.Join(tt.Texts(), "\n")
	if strings.Contains(joined, "确认恢复默认") || strings.Contains(joined, "待恢复默认：") {
		t.Fatalf("脏草稿被拦下时不应打开恢复默认确认：texts=%v", tt.Texts())
	}
}

// TestRound135RestoreConfirmWorkspaceLayerAndStaleContextCleared：工作区覆盖时确认区如实展示工作区层；
// 若待确认期间角色来源被外部改回内置（已无可恢复覆盖），确认被安全丢弃、零命令，避免用过时上下文发送。
func TestRound135RestoreConfirmWorkspaceLayerAndStaleContextCleared(t *testing.T) {
	proj := round135RestoreProjection()
	for i := range proj.RoleTemplates {
		if proj.RoleTemplates[i].ID == "coder" {
			proj.RoleTemplates[i].Source = "workspace"
		}
	}
	eng := newM3BuiltinRoleEditFake(proj)
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	round123OpenRolesPanel(t, tt, bump)
	p46TesterClickScrolling(t, tt, bump, "恢复默认")
	if len(eng.cmds) != 0 {
		t.Fatalf("工作区覆盖首次点恢复默认也不得发命令：%+v", eng.cmds)
	}
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"当前生效覆盖层：" + m3RoleScopeText("workspace"),
		"存在工作区覆盖时先删工作区层；否则删用户层",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("工作区覆盖确认区应显示 %q；texts=%v", want, tt.Texts())
		}
	}
	// 模拟外部状态变化：coder 已回到内置默认、不再可恢复。下一次渲染应丢弃旧的待确认，不再提供确认按钮。
	for i := range eng.proj.RoleTemplates {
		if eng.proj.RoleTemplates[i].ID == "coder" {
			eng.proj.RoleTemplates[i].Source = "builtin"
			eng.proj.RoleTemplates[i].Modified = false
		}
	}
	bump()
	if len(eng.cmds) != 0 {
		t.Fatalf("状态变化丢弃确认不得发命令：%+v", eng.cmds)
	}
	joined = strings.Join(tt.Texts(), "\n")
	if strings.Contains(joined, "确认恢复默认") || strings.Contains(joined, "待恢复默认：") {
		t.Fatalf("角色已不可恢复时应清除旧确认区：texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("恢复默认"); ok {
		t.Fatal("角色已回到内置默认后不应再显示恢复默认按钮")
	}
}

// TestRound135RestoreDefaultOtherRoleDirtyStillConfirmsFirst（reviewer Blocker）：其它角色（analyst）有脏
// 草稿时，点击 coder 的「恢复默认」首击仍必须只打开确认、零命令（旧 controller 只拦新建/同角色脏稿，
// 若把任意脏稿都转交 controller 会绕过确认直接删 coder 覆盖）；确认后恢复 coder，analyst 脏稿保留。
func TestRound135RestoreDefaultOtherRoleDirtyStillConfirmsFirst(t *testing.T) {
	eng := newM3BuiltinRoleEditFake(round135RestoreProjection())
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	// 打开 analyst（其它角色）成员编辑并改脏；不触发 coder 自身草稿。
	p46TesterClickScrolling(t, tt, bump, "需求分析师（1 个成员）")
	if err := c.SetRoleMemberField(0, "localId", "analyst-edited"); err != nil {
		t.Fatalf("SetRoleMemberField(analyst): %v", err)
	}
	bump()
	e := c.View().RoleEdit
	if e == nil || e.RoleID != "analyst" || !e.Dirty || e.Members[0].LocalID != "analyst-edited" {
		t.Fatalf("应保留其它角色 analyst 的脏草稿：%+v", e)
	}

	p46TesterClickScrolling(t, tt, bump, "恢复默认")
	if len(eng.cmds) != 0 {
		t.Fatalf("其它角色脏稿时首次点 coder 恢复默认不得绕过确认发命令：%+v", eng.cmds)
	}
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"待恢复默认：代码编写者（coder）", "确认恢复默认", "当前生效覆盖层：" + m3RoleScopeText("user")} {
		if !strings.Contains(joined, want) {
			t.Fatalf("其它角色脏稿不应阻止 coder 恢复默认确认区显示 %q；texts=%v", want, tt.Texts())
		}
	}
	// 确认：其它角色脏稿不阻止恢复 coder；只发 coder 的 restore，analyst 草稿保持原样。
	p46TesterClickScrolling(t, tt, bump, "确认恢复默认")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "restore-role-default" || eng.cmds[0].Fields["role"] != "coder" {
		t.Fatalf("确认 coder 恢复默认应只发一条 coder restore：%+v", eng.cmds)
	}
	e = c.View().RoleEdit
	if e == nil || e.RoleID != "analyst" || !e.Dirty || e.Members[0].LocalID != "analyst-edited" {
		t.Fatalf("恢复 coder 不应丢失其它角色 analyst 的脏草稿：%+v", e)
	}
	joined = strings.Join(tt.Texts(), "\n")
	if strings.Contains(joined, "确认恢复默认") || strings.Contains(joined, "待恢复默认：") {
		t.Fatalf("确认发送后 coder 确认区应消失：texts=%v", tt.Texts())
	}
}

// TestRound135RestoreDefaultPreopenedCleanEditorNotSwallowed（reviewer Major）：已预先打开干净成员编辑草稿时，
// 点击「恢复默认」不能被“有 RoleEdit 就清除待确认”吞掉：首击零命令并显示确认；确认后才发命令并关闭同角色草稿。
func TestRound135RestoreDefaultPreopenedCleanEditorNotSwallowed(t *testing.T) {
	eng := newM3BuiltinRoleEditFake(round135RestoreProjection())
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	p46TesterClickScrolling(t, tt, bump, "代码编写者（1 个成员）")
	if e := c.View().RoleEdit; e == nil || e.RoleID != "coder" || e.Create || e.Custom || e.Dirty {
		t.Fatalf("应已打开 coder 的干净成员编辑草稿：%+v", e)
	}
	p46TesterClickScrolling(t, tt, bump, "恢复默认")
	if len(eng.cmds) != 0 {
		t.Fatalf("已打开干净编辑器时首击恢复默认仍不得发命令：%+v", eng.cmds)
	}
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"待恢复默认：代码编写者（coder）", "确认恢复默认", "取消"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("预开干净编辑器时点击恢复默认应显示确认区 %q；texts=%v", want, tt.Texts())
		}
	}
	if e := c.View().RoleEdit; e == nil || e.RoleID != "coder" || e.Dirty {
		t.Fatalf("首击仅打开确认，不应改动现有干净草稿：%+v", e)
	}
	p46TesterClickScrolling(t, tt, bump, "确认恢复默认")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "restore-role-default" || eng.cmds[0].Fields["role"] != "coder" {
		t.Fatalf("确认恢复默认应发一条 coder restore：%+v", eng.cmds)
	}
	if e := c.View().RoleEdit; e != nil {
		t.Fatalf("确认恢复同角色成功后应关闭匹配的编辑草稿：%+v", e)
	}
	joined = strings.Join(tt.Texts(), "\n")
	if strings.Contains(joined, "确认恢复默认") || strings.Contains(joined, "待恢复默认：") {
		t.Fatalf("确认发送后确认区应消失：texts=%v", tt.Texts())
	}
}

// TestRound135RestoreConfirmDirtySameRoleBlocked：待确认期间打开同角色编辑并改脏，再点确认必须走既有
// 脏草稿保护（零命令、保留草稿与修改、Notice 提示），不能清掉未保存内容。
func TestRound135RestoreConfirmDirtySameRoleBlocked(t *testing.T) {
	eng := newM3BuiltinRoleEditFake(round135RestoreProjection())
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	round123OpenRolesPanel(t, tt, bump)
	p46TesterClickScrolling(t, tt, bump, "恢复默认")
	if len(eng.cmds) != 0 || !tt.HasText("确认恢复默认") {
		t.Fatalf("首击应仅打开 coder 恢复默认确认：cmds=%+v texts=%v", eng.cmds, tt.Texts())
	}
	// 待确认期间（直接经 controller）打开同角色编辑并改脏。
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("OpenRoleEditor(coder): %v", err)
	}
	if err := c.SetRoleMemberField(0, "localId", "c1-pending-edit"); err != nil {
		t.Fatalf("SetRoleMemberField(coder): %v", err)
	}
	bump()
	p46TesterClickScrolling(t, tt, bump, "确认恢复默认")
	if len(eng.cmds) != 0 {
		t.Fatalf("待确认期间同角色草稿已脏，确认恢复默认不得发命令：%+v", eng.cmds)
	}
	v := c.View()
	if v.RoleEdit == nil || !v.RoleEdit.Dirty || v.RoleEdit.RoleID != "coder" || len(v.RoleEdit.Members) == 0 || v.RoleEdit.Members[0].LocalID != "c1-pending-edit" {
		t.Fatalf("确认被脏稿保护拦下后应保留草稿与修改：%+v", v.RoleEdit)
	}
	if !strings.Contains(v.Notice, "未保存修改") || !strings.Contains(v.Notice, "恢复默认") {
		t.Fatalf("确认被拦下应有未保存提示：%q", v.Notice)
	}
	joined := strings.Join(tt.Texts(), "\n")
	if strings.Contains(joined, "确认恢复默认") || strings.Contains(joined, "待恢复默认：") {
		t.Fatalf("被拦下后旧确认应清除，避免重复点击/误发：texts=%v", tt.Texts())
	}
}
