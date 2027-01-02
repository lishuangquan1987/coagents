package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestRound132RoleActivityPerMemberUsesOnlyRealMemberMessages（新 Goal Round11：角色动态按成员展示）：
// 多成员角色的角色动态必须逐成员列出各自最新一条真实群聊消息（作者精确匹配 MemberID），没有记录的成员
// 如实显示暂无活动；单成员角色仍保持原「最新：…」呈现。角色级/已不在当前成员的作者消息只作为“其它活动”
// 展示；用户/系统消息不混入成员活动；不能把别的成员或别的角色的 c1 消息错归给 coder.c1。
func TestRound132RoleActivityPerMemberUsesOnlyRealMemberMessages(t *testing.T) {
	v := m3GroupLayoutStaticView()
	// coder 现有成员 c1；追加 c2（有活动）与 c3（LocalID 留空，应从 MemberID 点后段取标签，显示暂无活动）。
	v.RoleTemplates[1].Members = append(v.RoleTemplates[1].Members,
		RoleMemberSummary{LocalID: "c2", MemberID: "coder.c2", AgentID: "dsh-b", ModelMode: "follow"},
		RoleMemberSummary{MemberID: "coder.c3", AgentID: "dsh-a", ModelMode: "follow"},
	)
	// 现有 Bubbles：user/analyst/coder.c1（计算器核心与界面实现中）/reviewer.r1。追加真实多成员消息：
	// - c2 最新完成 WP-2；
	// - 用户与系统消息即使 Role=coder 也不算成员活动；
	// - 角色级（Author=coder）与已移除成员（Author=coder.old）消息不能算到现存成员名下，且按时间取最新一条
	//   作为“其它活动”（old 晚于角色级）。
	v.Bubbles = append(v.Bubbles,
		BubbleView{Message: Message{ID: "c2", RunID: "run-d1", Author: "coder.c2", Role: "coder", Kind: "coder-result", Summary: "WP-2 已完成，等待审阅", Body: "WP-2 正文"}, Summary: "WP-2 已完成，等待审阅", BodyText: "WP-2 正文"},
		BubbleView{Message: Message{ID: "u2", RunID: "run-d1", Author: "user", Role: "coder", Kind: "user-input", Summary: "用户消息不应成为角色活动"}, Summary: "用户消息不应成为角色活动"},
		BubbleView{Message: Message{ID: "s2", RunID: "run-d1", Author: "system", Role: "coder", Kind: "system", Summary: "系统消息不应成为角色活动"}, Summary: "系统消息不应成为角色活动"},
		BubbleView{Message: Message{ID: "role-level", RunID: "run-d1", Author: "coder", Role: "coder", Kind: "text", Summary: "角色级汇总：两包已交付"}, Summary: "角色级汇总：两包已交付"},
		BubbleView{Message: Message{ID: "old-member", RunID: "run-d1", Author: "coder.old", Role: "coder", Kind: "coder-result", Summary: "旧成员最后活动"}, Summary: "旧成员最后活动"},
		// 其它角色的同名短 ID 不能串到 coder.c1/c2 下（reviewer 只有 r1 成员，属于其它活动）。
		BubbleView{Message: Message{ID: "reviewer-c1", RunID: "run-d1", Author: "reviewer.c1", Role: "reviewer", Kind: "review", Summary: "审阅者的 c1 消息"}, Summary: "审阅者的 c1 消息"},
	)

	// 整体渲染（1584×1067）：多成员 coder 卡片逐行显示 c1/c2/c3；单成员 analyst/reviewer 保留原「最新：…」。
	openedRole := ""
	actions := M3Actions{OpenRoleEditor: func(roleID string) { openedRole = roleID }}
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(v, nil, actions, nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"角色动态",
		"c1：计算器核心与界面实现中",
		"c2：WP-2 已完成，等待审阅",
		"c3：暂无活动记录",
		"其它活动：旧成员最后活动",
		"最新：需求已明确：四则运算、历史记录与桌面窗口。",
		// reviewer 单成员角色最新一条是后追加的 reviewer.c1 消息（真实最新优先于旧 r1 消息）。
		"最新：审阅者的 c1 消息",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("角色动态应显示 %q；texts=%v", want, tt.Texts())
		}
	}
	for _, bad := range []string{
		"c1：WP-2",  // coder.c2 的进度不得算到 c1
		"c2：计算器核心", // coder.c1 的进度不得算到 c2
		"c3：计算器核心", // c3 没有任何活动，不得借用
		"c1：用户消息不应成为角色活动",     // 用户消息不得进入成员活动
		"c2：系统消息不应成为角色活动",     // 系统消息不得进入成员活动
		"c1：角色级汇总",            // 角色级消息不得归给现存成员
		"c2：旧成员最后活动",          // 已移除成员消息不得归给现存成员
		"c3：旧成员最后活动",          // 已移除成员消息不得归给现存成员
		"其它活动：角色级汇总",          // 不是最新一条其它活动
		"coder.c1：审阅者的 c1 消息", // 其它角色消息不得串入
		"c1：审阅者的 c1 消息",       // 其它角色同名短 ID 不得串入
	} {
		if strings.Contains(joined, bad) {
			t.Fatalf("角色动态不得误显示 %q；texts=%v", bad, tt.Texts())
		}
	}
	// 多成员卡片的「管理角色」入口仍指向真实角色 ID（未因逐成员展示改变动作/语义）。
	if err := tt.Click("管理角色 · 代码编写者"); err != nil {
		t.Fatalf("多成员角色动态的管理入口应可点：%v；texts=%v", err, tt.Texts())
	}
	if openedRole != "coder" {
		t.Fatalf("管理角色入口应传真实 coder ID：%q", openedRole)
	}
}

// TestRound132RoleActivityErrorRoleSkipsPerMemberLines：角色模板加载失败时成员列表不可信，不显示逐成员
// 活动行，沿用真实错误说明；用户/系统/其它角色消息也不能制造“成员暂无活动”等假象。
func TestRound132RoleActivityErrorRoleSkipsPerMemberLines(t *testing.T) {
	v := m3GroupLayoutStaticView()
	v.RoleTemplates[1].Members = append(v.RoleTemplates[1].Members,
		RoleMemberSummary{LocalID: "c2", MemberID: "coder.c2", AgentID: "dsh-b", ModelMode: "follow"},
	)
	v.RoleTemplates[1].Error = "模拟模板加载失败"
	v.Bubbles = append(v.Bubbles,
		BubbleView{Message: Message{ID: "c2", RunID: "run-d1", Author: "coder.c2", Role: "coder", Kind: "coder-result", Summary: "WP-2 已完成"}, Summary: "WP-2 已完成"},
	)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(v, nil, M3Actions{}, nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	joined := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(joined, "角色模板加载失败：模拟模板加载失败") {
		t.Fatalf("加载失败角色应显示真实错误说明：texts=%v", tt.Texts())
	}
	for _, bad := range []string{"c1：计算器核心与界面实现中", "c2：WP-2 已完成", "c1：暂无活动记录", "c2：暂无活动记录"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("加载失败角色的成员列表不可信，不应显示逐成员活动 %q；texts=%v", bad, tt.Texts())
		}
	}
	// 其它正常单成员角色仍保留既有呈现。
	if !strings.Contains(joined, "最新：需求已明确：四则运算、历史记录与桌面窗口。") {
		t.Fatalf("正常角色动态不应受失败角色影响：texts=%v", tt.Texts())
	}
}
