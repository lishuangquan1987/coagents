package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestRound133RoleActivityIgnoresAuthorRoleConflict（Round12，角色动态按成员展示的审核 Obs 收尾①）：
// 畸形旧消息 Author=coder.c1 但 Role=reviewer 不得同时算进 coder.c1 与 reviewer；成员归属须同时满足
// 角色匹配与 Author 精确等于 MemberID。旧实现只看 Author，会把 coder.c1 的成员行误显示成畸形消息。
func TestRound133RoleActivityIgnoresAuthorRoleConflict(t *testing.T) {
	v := m3GroupLayoutStaticView()
	v.RoleTemplates[1].Members = append(v.RoleTemplates[1].Members,
		RoleMemberSummary{LocalID: "c2", MemberID: "coder.c2", AgentID: "dsh-b", ModelMode: "follow"},
	)
	// 真实 coder.c1 消息已在 static Bubbles；追加畸形旧消息（Author=coder.c1 但 Role=reviewer）在 c1 真实
	// 消息之后、reviewer.c1 最新消息之前。
	v.Bubbles = append(v.Bubbles,
		BubbleView{Message: Message{ID: "bad-cross-role", RunID: "run-d1", Author: "coder.c1", Role: "reviewer", Kind: "review", Summary: "畸形跨角色旧消息"}, Summary: "畸形跨角色旧消息"},
		BubbleView{Message: Message{ID: "reviewer-c1", RunID: "run-d1", Author: "reviewer.c1", Role: "reviewer", Kind: "review", Summary: "审阅者的真实最新消息"}, Summary: "审阅者的真实最新消息"},
	)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(v, nil, M3Actions{}, nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	joined := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(joined, "c1：计算器核心与界面实现中") {
		t.Fatalf("coder.c1 应仍显示自己真实的 coder 消息，而不是跨角色畸形消息：texts=%v", tt.Texts())
	}
	for _, bad := range []string{"c1：畸形跨角色旧消息", "c2：畸形跨角色旧消息"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("畸形 Author/Role 冲突消息不得算进 coder 成员活动：误显示 %q；texts=%v", bad, tt.Texts())
		}
	}
	// reviewer 单成员角色仍按既有角色级口径显示其真实最新消息（该畸形消息的 Role=reviewer，属于 reviewer 角色）。
	if !strings.Contains(joined, "最新：审阅者的真实最新消息") {
		t.Fatalf("reviewer 角色最新应按其真实最新消息更新：texts=%v", tt.Texts())
	}
}

// TestRound133RoleActivityRefreshesWhenLocalLabelChanges（Round12，审核 Obs 收尾②）：成员 LocalID 是角色动态
// 短标签；仅 LocalID 改变（MemberID/Agent/Model 不变）也必须改变群聊渲染签名，否则角色动态不刷新仍显示旧标签。
// 归属消息仍用 MemberID 精确匹配，短标签优先显示最新 LocalID。
func TestRound133RoleActivityRefreshesWhenLocalLabelChanges(t *testing.T) {
	base := m3GroupLayoutStaticView()
	base.RoleTemplates[1].Members = append(base.RoleTemplates[1].Members,
		RoleMemberSummary{LocalID: "c2", MemberID: "coder.c2", AgentID: "dsh-b", ModelMode: "follow"})
	sigBase := m3GroupChatRenderSignature(base)
	renamed := m3GroupLayoutStaticView()
	renamed.RoleTemplates[1].Members = append(renamed.RoleTemplates[1].Members,
		RoleMemberSummary{LocalID: "c2", MemberID: "coder.c2", AgentID: "dsh-b", ModelMode: "follow"})
	renamed.RoleTemplates[1].Members[0].LocalID = "c1-main"
	sigRenamed := m3GroupChatRenderSignature(renamed)
	if sigBase == sigRenamed {
		t.Fatalf("仅 LocalID 变化也应改变群聊渲染签名（否则角色动态短标签不刷新）：sig=%s", sigBase)
	}
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(renamed, nil, M3Actions{}, nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	joined := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(joined, "c1-main：计算器核心与界面实现中") {
		t.Fatalf("成员短标签应优先使用最新 LocalID，消息仍按 MemberID 归属：texts=%v", tt.Texts())
	}
	if strings.Contains(joined, "c1：计算器核心与界面实现中") {
		t.Fatalf("LocalID 改名后不应残留旧短标签：texts=%v", tt.Texts())
	}
}

// TestRound133MemberHeaderHintDeduplicated（Round12，关闭 Round127/128 O3 文案重复）：成员区标题行不再重复
// “成员 ID 可留空，保存时自动生成”，改为提示每行可选实例与模型；下方仍保留完整的自动生成 ID 说明
// （既有 Tester 断言依赖该说明），两处不再重复同一句，并让标题行提供新增的“实例/模型”信息。
func TestRound133MemberHeaderHintDeduplicated(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: round124RoleProjection()}}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1584)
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
	if err := tt.Click("新建自定义角色"); err != nil {
		t.Fatalf("点击新建自定义角色失败：%v；texts=%v", err, tt.Texts())
	}
	bump()
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"可添加多个成员/实例；每行可选实例与模型",
		"成员 ID 可留空，保存时会自动生成（如 member1）；也可按需改成易读的短 ID。",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("新建自定义角色成员区应显示 %q；texts=%v", want, tt.Texts())
		}
	}
	if strings.Contains(joined, "可添加多个成员/实例；成员 ID 可留空，保存时自动生成") {
		t.Fatalf("成员区标题行旧的重复自动 ID 提示应移除：texts=%v", tt.Texts())
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("仅打开新建表单/查看文案不得发送命令：%+v", eng.cmds)
	}
}
