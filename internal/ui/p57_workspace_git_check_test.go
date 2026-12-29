package ui

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"coagents/internal/worktree"
)

// p57SetWorkspaceGitCheck 替换 UI 包的 Git 工作树校验入口并在子测结束时恢复；不并行调用。
func p57SetWorkspaceGitCheck(t *testing.T, fn func(path string) error) {
	t.Helper()
	orig := checkWorkspaceGitWorktree
	checkWorkspaceGitWorktree = fn
	t.Cleanup(func() { checkWorkspaceGitWorktree = orig })
}

func p57TransientWorkspaceErr(path string) error {
	return fmt.Errorf("%w: %s（3 次尝试：err=launch error P57 R6016；stderr=p57 transient stderr-noise；stdout=<空>）",
		worktree.ErrGitCheckFailed, path)
}

// p57CaptureOldM3 捕获 M3 旧状态（旧工作区、活动会话、群聊、草稿、WorkspaceGroups 等），用于断言
// Git 校验失败/无法校验时所有旧状态保留（Notice 除外）。
func p57CaptureOldM3(t *testing.T) (*m3WorkspacePickerFake, *M3Controller, M3View) {
	t.Helper()
	eng := newM3WorkspacePickerFake()
	c := NewM3Controller(eng)
	c.SetMessages([]Message{{
		ID: "p57-old-msg", RunID: "run-1", Author: "user", Kind: "user-input", Body: "P57 旧聊天内容",
	}})
	c.SetDraftInput("P57 旧会话草稿")
	return eng, c, c.View()
}

// TestP57WorkspaceGitCheckM3 锁定 M3Controller.OpenWorkspace 对共享校验结果的分类与旧状态保持：
// 瞬态 ErrGitCheckFailed → Notice 明确“无法校验 Git 工作区/重试/Git”，不含非 Git/git init，零命令、
// 旧工作区/会话/群聊/草稿/分组与投影全保留；确定性 ErrNotGitWorktree → 旧“非 Git 工作区/git init”文案；
// 先瞬态后成功 → 第二次恰发一条 open-workspace{Workspace}、Notice 清空且新工作区生效。
func TestP57WorkspaceGitCheckM3(t *testing.T) {
	t.Run("transient check failure preserves old state zero command", func(t *testing.T) {
		dir := t.TempDir()
		eng, c, before := p57CaptureOldM3(t)
		beforeProj := eng.Projection()
		calls := 0
		p57SetWorkspaceGitCheck(t, func(path string) error {
			calls++
			if path != dir {
				t.Errorf("校验 path=%q，want %q", path, dir)
			}
			return p57TransientWorkspaceErr(dir)
		})
		if err := c.OpenWorkspace(dir); err != nil {
			t.Fatalf("校验无法完成时应仅本地 Notice 返回 nil：%v", err)
		}
		if calls != 1 {
			t.Fatalf("UI 校验入口应恰调用 1 次：%d", calls)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("无法校验时不得发送任何命令：%+v", eng.cmds)
		}
		if got := eng.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("无法校验时不得改 Engine 投影：\nbefore=%+v\nafter=%+v", beforeProj, got)
		}
		after := c.View()
		msg := after.Notice
		for _, want := range []string{"无法校验 Git 工作区", dir, "重试或检查 Git 是否可用", "3 次尝试", "launch error P57 R6016"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("瞬态 Notice 缺少 %q：%q", want, msg)
			}
		}
		for _, misleading := range []string{"非 Git 工作区", "git init", "不会代为执行 git init"} {
			if strings.Contains(msg, misleading) {
				t.Fatalf("瞬态 Notice 不得出现误导 %q：%q", misleading, msg)
			}
		}
		if after.ActiveSessionID != before.ActiveSessionID || after.Workspace != before.Workspace ||
			after.DraftInput != before.DraftInput || after.ChatRunID != before.ChatRunID ||
			len(after.Bubbles) != 1 || after.Bubbles[0].Message.ID != "p57-old-msg" {
			t.Fatalf("瞬态无法校验后旧工作区/会话/群聊/草稿应保留：before=%+v after=%+v", before, after)
		}
		if !reflect.DeepEqual(after.WorkspaceGroups, before.WorkspaceGroups) {
			t.Fatalf("瞬态无法校验后工作区分组应保留：before=%+v after=%+v", before.WorkspaceGroups, after.WorkspaceGroups)
		}
		beforeNoNotice, afterNoNotice := before, after
		beforeNoNotice.Notice, afterNoNotice.Notice = "", ""
		if !reflect.DeepEqual(beforeNoNotice, afterNoNotice) {
			t.Fatalf("瞬态无法校验只应改 Notice，其它旧状态必须不变：\nbefore=%+v\nafter=%+v", beforeNoNotice, afterNoNotice)
		}
	})

	t.Run("deterministic not git keeps legacy notice zero command", func(t *testing.T) {
		dir := t.TempDir()
		eng, c, before := p57CaptureOldM3(t)
		beforeProj := eng.Projection()
		calls := 0
		p57SetWorkspaceGitCheck(t, func(path string) error {
			calls++
			if path != dir {
				t.Errorf("校验 path=%q，want %q", path, dir)
			}
			return fmt.Errorf("%w: %s", worktree.ErrNotGitWorktree, dir)
		})
		if err := c.OpenWorkspace(dir); err != nil {
			t.Fatalf("确定性非 Git 应仅本地 Notice 返回 nil：%v", err)
		}
		if calls != 1 || len(eng.cmds) != 0 {
			t.Fatalf("确定性非 Git 应调用一次校验且零命令：calls=%d cmds=%+v", calls, eng.cmds)
		}
		if got := eng.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("确定性非 Git 不得改 Engine 投影：\nbefore=%+v\nafter=%+v", beforeProj, got)
		}
		after := c.View()
		msg := after.Notice
		for _, want := range []string{"非 Git 工作区", dir, "git init", "不会代为执行 git init"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("确定性非 Git 旧 Notice 缺少 %q：%q", want, msg)
			}
		}
		if strings.Contains(msg, "无法校验 Git 工作区") {
			t.Fatalf("确定性非 Git 不得出现“无法校验 Git 工作区”：%q", msg)
		}
		if after.ActiveSessionID != before.ActiveSessionID || after.Workspace != before.Workspace ||
			after.DraftInput != before.DraftInput || after.ChatRunID != before.ChatRunID ||
			len(after.Bubbles) != 1 || after.Bubbles[0].Message.ID != "p57-old-msg" ||
			!reflect.DeepEqual(after.WorkspaceGroups, before.WorkspaceGroups) {
			t.Fatalf("确定性非 Git 后旧状态应保留：before=%+v after=%+v", before, after)
		}
		beforeNoNotice, afterNoNotice := before, after
		beforeNoNotice.Notice, afterNoNotice.Notice = "", ""
		if !reflect.DeepEqual(beforeNoNotice, afterNoNotice) {
			t.Fatalf("确定性非 Git 只应改 Notice：\nbefore=%+v\nafter=%+v", beforeNoNotice, afterNoNotice)
		}
	})

	t.Run("transient then success sends exactly one command and clears notice", func(t *testing.T) {
		dir := t.TempDir()
		eng, c, before := p57CaptureOldM3(t)
		beforeProj := eng.Projection()
		calls := 0
		p57SetWorkspaceGitCheck(t, func(path string) error {
			calls++
			if path != dir {
				t.Errorf("校验 path=%q，want %q", path, dir)
			}
			if calls == 1 {
				return p57TransientWorkspaceErr(dir)
			}
			return nil
		})
		if err := c.OpenWorkspace(dir); err != nil {
			t.Fatalf("第一次瞬态应返回 nil（仅 Notice）：%v", err)
		}
		afterFirst := c.View()
		if len(eng.cmds) != 0 || !strings.Contains(afterFirst.Notice, "无法校验 Git 工作区") ||
			afterFirst.Workspace != before.Workspace || afterFirst.ActiveSessionID != before.ActiveSessionID ||
			afterFirst.DraftInput != before.DraftInput || len(afterFirst.Bubbles) != 1 {
			t.Fatalf("第一次瞬态不得发命令/改旧状态，并应显示无法校验 Notice：view=%+v cmds=%+v", afterFirst, eng.cmds)
		}
		if got := eng.Projection(); !reflect.DeepEqual(beforeProj, got) {
			t.Fatalf("第一次瞬态不得改投影：\nbefore=%+v\nafter=%+v", beforeProj, got)
		}

		if err := c.OpenWorkspace(dir); err != nil {
			t.Fatalf("第二次（校验成功）OpenWorkspace: %v", err)
		}
		if calls != 2 {
			t.Fatalf("两次尝试应共调用校验 2 次：%d", calls)
		}
		if len(eng.cmds) != 1 || eng.cmds[0].Kind != "open-workspace" || eng.cmds[0].Workspace != dir {
			t.Fatalf("第二次成功后应恰发一条 open-workspace{Workspace:%q}：%+v", dir, eng.cmds)
		}
		after := c.View()
		if after.Notice != "" {
			t.Fatalf("成功后应清空无法校验 Notice：%q", after.Notice)
		}
		if after.Workspace != dir || after.ActiveSessionID == before.ActiveSessionID || after.ActiveSessionID == "" {
			t.Fatalf("成功后应切换到新工作区/新活动草稿：workspace=%q active=%q oldActive=%q",
				after.Workspace, after.ActiveSessionID, before.ActiveSessionID)
		}
		foundGroup := false
		for _, g := range after.WorkspaceGroups {
			if g.Path == dir {
				foundGroup = true
				break
			}
		}
		if !foundGroup {
			t.Fatalf("成功后 WorkspaceGroups 应包含新工作区 %q：%+v", dir, after.WorkspaceGroups)
		}
	})
}

// TestP57ControllerOpenWorkspaceTransient 直接调用 M1 Controller.OpenWorkspace（非 M3 包装）：
// 注入瞬态错误 → 返回 nil、Notice 为“无法校验 Git 工作区/重试/Git”且无任何 SendCommand，旧活动会话/
// 工作区/草稿/投影保留。
func TestP57ControllerOpenWorkspaceTransient(t *testing.T) {
	dir := t.TempDir()
	eng := &fakeM1Engine{proj: Projection{
		Workspaces:      []string{`E:\p57-old`},
		ActiveSessionID: "s1",
		Sessions: []SessionProjection{{
			ID: "s1", Dir: `E:\p57-old`, Frozen: true, DefaultRole: "analyst",
		}},
	}}
	c := NewController(eng)
	c.SetDraftInput("P57 Controller 旧草稿")
	before := c.View()
	beforeProj := eng.Projection()
	calls := 0
	p57SetWorkspaceGitCheck(t, func(path string) error {
		calls++
		if path != dir {
			t.Errorf("校验 path=%q，want %q", path, dir)
		}
		return p57TransientWorkspaceErr(dir)
	})
	if err := c.OpenWorkspace(dir); err != nil {
		t.Fatalf("Controller.OpenWorkspace 瞬态仅应本地 Notice 返回 nil：%v", err)
	}
	if calls != 1 {
		t.Fatalf("Controller 校验入口应恰调用 1 次：%d", calls)
	}
	if cmds := eng.commands(); len(cmds) != 0 {
		t.Fatalf("Controller 瞬态不得 SendCommand：%+v", cmds)
	}
	if got := eng.Projection(); !reflect.DeepEqual(beforeProj, got) {
		t.Fatalf("Controller 瞬态不得改投影：\nbefore=%+v\nafter=%+v", beforeProj, got)
	}
	after := c.View()
	for _, want := range []string{"无法校验 Git 工作区", dir, "重试或检查 Git 是否可用", "3 次尝试", "launch error P57 R6016"} {
		if !strings.Contains(after.Notice, want) {
			t.Fatalf("Controller 瞬态 Notice 缺少 %q：%q", want, after.Notice)
		}
	}
	for _, misleading := range []string{"非 Git 工作区", "git init", "不会代为执行 git init"} {
		if strings.Contains(after.Notice, misleading) {
			t.Fatalf("Controller 瞬态 Notice 不得含误导 %q：%q", misleading, after.Notice)
		}
	}
	if after.Workspace != before.Workspace || after.ActiveSessionID != before.ActiveSessionID ||
		after.Draft.Input != "P57 Controller 旧草稿" {
		t.Fatalf("Controller 瞬态应保留旧工作区/会话/草稿：before=%+v after=%+v", before, after)
	}
	beforeNoNotice, afterNoNotice := before, after
	beforeNoNotice.Notice, afterNoNotice.Notice = "", ""
	if !reflect.DeepEqual(beforeNoNotice, afterNoNotice) {
		t.Fatalf("Controller 瞬态只应改 Notice：\nbefore=%+v\nafter=%+v", beforeNoNotice, afterNoNotice)
	}
}

// TestP57LocalEngineOpenWorkspaceGitCheckClassification 直接验证 LocalEngine.openWorkspace：
// 瞬态 hook → error 含“无法校验 Git 工作区”/path/底层 3 次尝试 detail，绝不含“非 Git 工作区”；
// 确定性 hook → 旧“非 Git 工作区：<path>（请手动运行 git init）”且不含“无法校验”；两种失败投影 DeepEqual
// 不变；hook nil 时继续真实创建 Workspace/会话。
func TestP57LocalEngineOpenWorkspaceGitCheckClassification(t *testing.T) {
	dir := t.TempDir()
	wantDir := filepath.Clean(dir)
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
	orig := checkWorkspaceGitWorktree
	t.Cleanup(func() { checkWorkspaceGitWorktree = orig })

	t.Run("transient check failure returns unverified error zero state change", func(t *testing.T) {
		calls := 0
		checkWorkspaceGitWorktree = func(path string) error {
			calls++
			if path != wantDir {
				t.Errorf("LocalEngine 校验 path=%q，want %q", path, wantDir)
			}
			return p57TransientWorkspaceErr(wantDir)
		}
		before := eng.Projection()
		err := eng.Submit(Command{Kind: "open-workspace", Workspace: dir, Role: "analyst"})
		if err == nil {
			t.Fatal("LocalEngine 瞬态无法校验应返回 error")
		}
		if calls != 1 {
			t.Fatalf("LocalEngine 校验入口应恰调用 1 次：%d", calls)
		}
		msg := err.Error()
		for _, want := range []string{"无法校验 Git 工作区", wantDir, "3 次尝试", "launch error P57 R6016"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("LocalEngine 瞬态 error 缺少 %q：%q", want, msg)
			}
		}
		for _, misleading := range []string{"非 Git 工作区", "git init"} {
			if strings.Contains(msg, misleading) {
				t.Fatalf("LocalEngine 瞬态 error 不得含误导 %q：%q", misleading, msg)
			}
		}
		if got := eng.Projection(); !reflect.DeepEqual(before, got) {
			t.Fatalf("LocalEngine 瞬态失败不得改投影：\nbefore=%+v\nafter=%+v", before, got)
		}
	})

	t.Run("deterministic not git returns legacy error zero state change", func(t *testing.T) {
		calls := 0
		checkWorkspaceGitWorktree = func(path string) error {
			calls++
			if path != wantDir {
				t.Errorf("LocalEngine 校验 path=%q，want %q", path, wantDir)
			}
			return fmt.Errorf("%w: %s", worktree.ErrNotGitWorktree, wantDir)
		}
		before := eng.Projection()
		err := eng.Submit(Command{Kind: "open-workspace", Workspace: dir, Role: "analyst"})
		if err == nil {
			t.Fatal("LocalEngine 确定性非 Git 应返回 error")
		}
		if calls != 1 {
			t.Fatalf("LocalEngine 确定性校验应恰调用 1 次：%d", calls)
		}
		msg := err.Error()
		for _, want := range []string{"非 Git 工作区", wantDir, "请手动运行 git init"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("LocalEngine 确定性 error 缺少 %q：%q", want, msg)
			}
		}
		if strings.Contains(msg, "无法校验 Git 工作区") {
			t.Fatalf("LocalEngine 确定性 error 不得含“无法校验 Git 工作区”：%q", msg)
		}
		if got := eng.Projection(); !reflect.DeepEqual(before, got) {
			t.Fatalf("LocalEngine 确定性失败不得改投影：\nbefore=%+v\nafter=%+v", before, got)
		}
	})

	t.Run("nil check result continues open workspace and creates session", func(t *testing.T) {
		calls := 0
		checkWorkspaceGitWorktree = func(path string) error {
			calls++
			if path != wantDir {
				t.Errorf("LocalEngine 校验 path=%q，want %q", path, wantDir)
			}
			return nil
		}
		before := eng.Projection()
		if err := eng.Submit(Command{Kind: "open-workspace", Workspace: dir, Role: "analyst"}); err != nil {
			t.Fatalf("LocalEngine 校验通过后 open-workspace 应成功：%v", err)
		}
		if calls != 1 {
			t.Fatalf("LocalEngine 成功路径校验应恰调用 1 次：%d", calls)
		}
		after := eng.Projection()
		if after.ActiveSessionID == "" || after.ActiveSessionID == before.ActiveSessionID {
			t.Fatalf("open-workspace 成功后应创建并激活新会话：before=%q after=%q", before.ActiveSessionID, after.ActiveSessionID)
		}
		foundWS := false
		for _, w := range after.Workspaces {
			if w == wantDir {
				foundWS = true
				break
			}
		}
		if !foundWS {
			t.Fatalf("open-workspace 成功后 Workspaces 应含 %q：%v", wantDir, after.Workspaces)
		}
		foundSession := false
		for _, s := range after.Sessions {
			if s.ID == after.ActiveSessionID && s.Dir == wantDir {
				foundSession = true
				break
			}
		}
		if !foundSession {
			t.Fatalf("open-workspace 成功后应有 Dir=%q 的活动会话：%+v", wantDir, after.Sessions)
		}
	})
}
