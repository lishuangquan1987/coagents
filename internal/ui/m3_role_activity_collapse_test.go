package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// round136CollapseView 在既有 static 群聊夹具上给 coder 配 4 个成员（c1/c2 有活动、c3 无记录、c4 有活动），
// 并追加其它角色/旧成员作者消息；用于验证折叠只影响展示，不改变真实逐成员/其它活动归属与文案。
func round136CollapseView() M3View {
	v := m3GroupLayoutStaticView()
	coder := &v.RoleTemplates[1]
	coder.Members = append(coder.Members,
		RoleMemberSummary{LocalID: "c2", MemberID: "coder.c2", AgentID: "dsh-a", Model: "model-a", ModelMode: "pick"},
		RoleMemberSummary{LocalID: "c3", MemberID: "coder.c3", AgentID: "dsh-a", ModelMode: "follow"},
		RoleMemberSummary{LocalID: "c4", MemberID: "coder.c4", AgentID: "dsh-b", ModelMode: "follow"},
	)
	v.Bubbles = append(v.Bubbles,
		BubbleView{Message: Message{ID: "c2", RunID: "run-d1", Author: "coder.c2", Role: "coder", Kind: "coder-result", Summary: "完成模块 A"}, Summary: "完成模块 A"},
		BubbleView{Message: Message{ID: "old", RunID: "run-d1", Author: "coder.old", Role: "coder", Kind: "coder-result", Summary: "旧成员记录"}, Summary: "旧成员记录"},
		BubbleView{Message: Message{ID: "c4", RunID: "run-d1", Author: "coder.c4", Role: "coder", Kind: "coder-result", Summary: "完成模块 D"}, Summary: "完成模块 D"},
	)
	return v
}

// TestRound136RoleActivityCollapseToggleTester（新 Goal Round15，角色动态多成员折叠 UX）：默认展开时
// 逐成员行/其它活动全部呈现（既有行为不变）；点「收起成员」只收该卡逐成员/其它活动、保留角色名/成员数/
// 管理入口并明确「已收起」与展开方式；再点「展开成员」恢复原样。零命令、只读派生不变。
func TestRound136RoleActivityCollapseToggleTester(t *testing.T) {
	v := round136CollapseView()
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(v, nil, M3Actions{}, nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()

	expanded := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"c1：计算器核心与界面实现中",
		"c2：完成模块 A",
		"c3：暂无活动记录",
		"c4：完成模块 D",
		"其它活动：旧成员记录",
		"收起成员",
	} {
		if !strings.Contains(expanded, want) {
			t.Fatalf("默认展开应保持既有呈现 %q；texts=%v", want, tt.Texts())
		}
	}
	if strings.Contains(expanded, "展开成员") || strings.Contains(expanded, "已收起 4 个成员动态") {
		t.Fatalf("默认展开不应出现收起态文案/按钮：texts=%v", tt.Texts())
	}

	if err := tt.Click("收起成员"); err != nil {
		t.Fatalf("点击收起成员失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	collapsed := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"已收起 4 个成员动态：展开可查看各自最新与其它活动（如有）。",
		"展开成员",
		"代码编写者",
		"4 个成员",
		"管理角色 · 代码编写者",
	} {
		if !strings.Contains(collapsed, want) {
			t.Fatalf("收起后应保留/显示 %q；texts=%v", want, tt.Texts())
		}
	}
	for _, hidden := range []string{
		"c1：计算器核心与界面实现中",
		"c2：完成模块 A",
		"c3：暂无活动记录",
		"c4：完成模块 D",
		"其它活动：旧成员记录",
		"收起成员",
	} {
		if strings.Contains(collapsed, hidden) {
			t.Fatalf("收起后不应再显示 %q；texts=%v", hidden, tt.Texts())
		}
	}

	if err := tt.Click("展开成员"); err != nil {
		t.Fatalf("点击展开成员失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	reexpanded := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"c1：计算器核心与界面实现中",
		"c2：完成模块 A",
		"c3：暂无活动记录",
		"c4：完成模块 D",
		"其它活动：旧成员记录",
		"收起成员",
	} {
		if !strings.Contains(reexpanded, want) {
			t.Fatalf("重新展开应恢复 %q；texts=%v", want, tt.Texts())
		}
	}
	if strings.Contains(reexpanded, "展开成员") || strings.Contains(reexpanded, "已收起 4 个成员动态") {
		t.Fatalf("重新展开后不应残留收起态：texts=%v", tt.Texts())
	}
}

// TestRound136RoleActivityCollapseFreesChatHeightAt1024：1024×768 下多成员角色展开时逐成员行把群聊消息流
// 往下推；收起后群聊消息流标题上移，且收起按钮/摘要首屏可点可见、角色管理入口仍在。
func TestRound136RoleActivityCollapseFreesChatHeightAt1024(t *testing.T) {
	v := round136CollapseView()
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(v, nil, M3Actions{}, nil)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	expandedChat, ok := tt.Find("群聊消息流")
	if !ok {
		t.Fatalf("展开时 1024×768 应能定位群聊消息流：texts=%v", tt.Texts())
	}
	if err := tt.Click("收起成员"); err != nil {
		t.Fatalf("1024×768 应可直接点击收起成员：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	summary := "已收起 4 个成员动态：展开可查看各自最新与其它活动（如有）。"
	if !tt.HasText(summary) || !tt.HasText("展开成员") {
		t.Fatalf("1024×768 收起后首屏应显示收起摘要与展开按钮：texts=%v", tt.Texts())
	}
	collapsedChat, ok := tt.Find("群聊消息流")
	if !ok {
		t.Fatalf("收起后在 1024×768 应能定位群聊消息流：texts=%v", tt.Texts())
	}
	if collapsedChat.Y >= expandedChat.Y {
		t.Fatalf("收起后群聊消息流应上移（给首屏腾出空间）：expandedY=%v collapsedY=%v", expandedChat.Y, collapsedChat.Y)
	}
	if collapsedChat.Y+4 >= expandedChat.Y {
		t.Fatalf("收起应至少减少一行成员动态高度：expandedY=%v collapsedY=%v", expandedChat.Y, collapsedChat.Y)
	}
	// 折叠只收展示：管理入口仍指向同一真实角色，不因收起而消失。
	if _, ok := tt.Find("管理角色 · 代码编写者"); !ok {
		t.Fatalf("收起后仍应保留管理角色入口：texts=%v", tt.Texts())
	}
}

// TestRound136NoCollapseToggleForSingleOrErrorRoles：单成员角色与加载失败角色不出现折叠按钮/收起摘要；
// 单成员仍显示「最新：…」、错误角色仍只显示真实加载失败，不因折叠功能改变既有口径（旧码护栏）。
func TestRound136NoCollapseToggleForSingleOrErrorRoles(t *testing.T) {
	v := m3GroupLayoutStaticView()
	v.RoleTemplates = append(v.RoleTemplates, RoleTemplateSummary{
		ID: "broken", Name: "故障角色", Enabled: true, Source: "user",
		Error: "模板 schema 读取失败",
		Members: []RoleMemberSummary{
			{LocalID: "b1", MemberID: "broken.b1", AgentID: "dsh-a"},
			{LocalID: "b2", MemberID: "broken.b2", AgentID: "dsh-b"},
		},
	})
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(v, nil, M3Actions{}, nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"最新：需求已明确：四则运算、历史记录与桌面窗口。", "角色模板加载失败：模板 schema 读取失败"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("单成员/错误角色既有呈现应保留 %q；texts=%v", want, tt.Texts())
		}
	}
	for _, bad := range []string{"收起成员", "展开成员", "已收起"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("单成员或加载失败角色不应出现折叠控件/文案 %q；texts=%v", bad, tt.Texts())
		}
	}
}
