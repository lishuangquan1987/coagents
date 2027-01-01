package ui

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// WorkspaceGroupView 是左侧工作区栏中的一个工作区分组：按工作区目录归组该工作区下的全部会话
// （含草稿/已冻结/已关闭）；Active 表示当前活动会话所在工作区。它仅是 M1 投影的只读派生。
type WorkspaceGroupView struct {
	Path     string
	Name     string
	Active   bool
	Sessions []SessionView
}

// m3WorkspaceName 给出侧栏展示的短名：优先目录 basename，根目录/无有效 basename 时回退完整路径；
// 空目录（投影里无关联工作区的旧会话）标为“未关联工作区”，不伪造路径或新建入口。
func m3WorkspaceName(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return "未关联工作区"
	}
	clean := filepath.Clean(path)
	base := filepath.Base(clean)
	if base == "." || base == string(filepath.Separator) || base == "" {
		return clean
	}
	return base
}

// m3BuildWorkspaceGroups 按 M1 Workspaces 的既有顺序建立工作区分组（即使该工作区暂时没有会话也保留，
// 便于从其下新建会话），会话按投影顺序归入其 Dir；只存在于会话投影、未登记在 Workspaces 的目录按
// 首次出现顺序追加到末尾，确保任何会话都不从侧栏消失。空 Dir 的会话归入“未关联工作区”分组。
func m3BuildWorkspaceGroups(workspaces []string, sessions []SessionView, activeDir string) []WorkspaceGroupView {
	groups := make([]WorkspaceGroupView, 0, len(workspaces)+1)
	byPath := make(map[string]int, len(workspaces)+1)
	addGroup := func(path string) int {
		if idx, ok := byPath[path]; ok {
			return idx
		}
		idx := len(groups)
		groups = append(groups, WorkspaceGroupView{
			Path:   path,
			Name:   m3WorkspaceName(path),
			Active: path != "" && path == activeDir,
		})
		byPath[path] = idx
		return idx
	}
	for _, w := range workspaces {
		w = strings.TrimSpace(w)
		if w == "" {
			continue
		}
		addGroup(w)
	}
	for _, s := range sessions {
		idx := addGroup(strings.TrimSpace(s.Dir))
		groups[idx].Sessions = append(groups[idx].Sessions, s)
	}
	for i := range groups {
		if groups[i].Path == "" {
			groups[i].Name = "未关联工作区"
		}
	}
	return groups
}

// m3ConsoleNav 是侧栏「快速定位」的只读滚动回调集合（由 renderM3Root 注入，闭包指向右侧既有区块锚点）。
// 仅本地滚动/可见性导航，不发 Engine 命令、不改投影/会话/草稿。回调为 nil 时不渲染对应按钮；整体未传时
// 侧栏保持既有布局（旧三参调用兼容）。
type m3ConsoleNav struct {
	RoleTeam     func()
	CLIInventory func()
}

// renderM3WorkspaceSidebar 渲染左侧固定宽度的工作区栏：顶部可输入 Git 目录，按钮在同一行提供
// “选择文件夹…”（原生目录选择器，选后填入并自动打开）与“打开工作区”（手输路径入口），下方
// 可滚动地展示工作区分组与各自会话/新建会话入口；传入 nav 时在底部追加固定「快速定位」到右侧已有区块。
// 业务操作只经 M3Actions 回调到 Controller，不在此直接改投影或发送 Engine 命令；选择后的路径仍由既有
// OpenWorkspace 校验后才会打开。
func renderM3WorkspaceSidebar(actions M3Actions, repoSig *ui.Signal[string], snapshot func() M3View, nav ...m3ConsoleNav) {
	ui.Column().Style(
		style.Width(280), style.Height(style.Fill), style.Gap(10), style.Padding(12),
		style.Background(consoleBgSidebar), style.Radius(10), style.BorderWidth(1), style.BorderColor(consoleBorder),
	).Children(func() {
		ant.Title("工作区", ant.H4)
		ui.Column().Style(style.Gap(6), style.Width(style.Fill)).Children(func() {
			ant.TextInput(repoSig, ant.Placeholder("Git 工作区目录"))
			ui.Row().Style(style.Gap(6), style.Wrap(true)).Children(func() {
				if actions.ChooseWorkspaceFolder != nil {
					ant.Button("选择文件夹…", ant.OnClick(func() {
						path, ok := actions.ChooseWorkspaceFolder(repoSig.Peek())
						applyPickedWorkspaceFolder(repoSig, actions, path, ok)
					}))
				}
				ant.Button("打开工作区", ant.Primary(), ant.OnClick(func() {
					if actions.OpenWorkspace != nil {
						actions.OpenWorkspace(repoSig.Peek())
					}
				}))
			})
		})
		ant.Paragraph("打开工作区后自动创建草稿；可在其下新建更多会话。", ant.TextSecondary())
		ui.ScrollView().Style(style.Width(style.Fill), style.Grow(1)).Children(func() {
			ui.Column().Style(style.Width(style.Fill), style.Gap(8)).Children(func() {
				ui.DynamicOn(func() string { return m3WorkspaceSidebarKey(snapshot()) }, func(string) {
					v := snapshot()
					if len(v.WorkspaceGroups) == 0 {
						ant.Paragraph("尚未打开工作区。输入 Git 工作区目录并点击“打开工作区”。", ant.TextSecondary())
						return
					}
					for _, group := range v.WorkspaceGroups {
						renderM3WorkspaceGroup(v.ActiveSessionID, group, actions)
					}
				})
			})
		})
		if len(nav) > 0 && (nav[0].RoleTeam != nil || nav[0].CLIInventory != nil) {
			n := nav[0]
			ui.Column().Style(style.Width(style.Fill), style.Gap(6)).Children(func() {
				ui.Box().Style(style.Width(style.Fill), style.Height(1), style.Background(consoleBorder)).Children(func() {})
				ant.Paragraph("快速定位", ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary))
				ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
					if n.RoleTeam != nil {
						ant.Button("角色与成员", ant.Size(ant.Small), ant.OnClick(n.RoleTeam))
					}
					if n.CLIInventory != nil {
						ant.Button("本机 CLI 实例", ant.Size(ant.Small), ant.OnClick(n.CLIInventory))
					}
				})
			})
		}
	})
}

// applyPickedWorkspaceFolder 应用原生文件夹选择结果：取消/失败（ok=false）立即返回，不改输入信号、
// 不调用 OpenWorkspace、不清/不写 Notice；成功时先更新路径输入信号，再交给 OpenWorkspace 走既有真实
// 校验/打开逻辑（不绕过校验直接改投影，也不自动 git init）。
func applyPickedWorkspaceFolder(repoSig *ui.Signal[string], actions M3Actions, path string, ok bool) {
	if !ok {
		return
	}
	repoSig.Set(path)
	if actions.OpenWorkspace != nil {
		actions.OpenWorkspace(path)
	}
}

// m3WorkspaceSidebarKey 生成侧栏重渲染依赖签名：覆盖活动工作区/会话、分组与会话 ID、生命周期与
// run 状态；只用于 ui.DynamicOn 决定何时重建控件树，不参与任何业务判断。
func m3WorkspaceSidebarKey(v M3View) string {
	var b strings.Builder
	b.WriteString(v.ActiveSessionID)
	b.WriteByte('|')
	b.WriteString(v.Workspace)
	for _, g := range v.WorkspaceGroups {
		fmt.Fprintf(&b, "|G:%s|%s|%t", g.Path, g.Name, g.Active)
		for _, s := range g.Sessions {
			fmt.Fprintf(&b, "|S:%s|%t|%t|%t|%s", s.ID, s.Closed, s.Frozen, s.Run.Present, s.Run.Status)
		}
	}
	return b.String()
}

// renderM3WorkspaceGroup 渲染一个工作区卡：短名+路径+当前标记，其下按投影顺序列出会话按钮，再给出
// 该工作区的“新建会话”入口。点击会话只本地切换；点击新建只把该工作区目录交给后端。
func renderM3WorkspaceGroup(activeSessionID string, group WorkspaceGroupView, actions M3Actions) {
	g := group
	ui.Column().Style(
		style.Width(style.Fill), style.Gap(6), style.Padding(10),
		style.Background(consoleBgSurface), style.Radius(8), style.BorderWidth(1), style.BorderColor(consoleBorder),
	).Children(func() {
		ui.Row().Style(style.Gap(6), style.Wrap(true), style.Align(style.Center)).Children(func() {
			ant.Paragraph(g.Name, ant.TextStrong())
			if g.Active {
				ant.Tag("当前工作区", ant.TagPrimary())
			}
		})
		if g.Path != "" {
			ant.Paragraph(g.Path, ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary))
		} else {
			ant.Paragraph("投影中没有会话目录；不提供新建入口。", ant.TextSecondary())
		}
		if len(g.Sessions) == 0 {
			ant.Paragraph("暂无会话", ant.TextSecondary())
		}
		for _, s := range g.Sessions {
			sess := s
			click := ant.OnClick(func() {
				if actions.SelectSession != nil {
					actions.SelectSession(sess.ID)
				}
			})
			if sess.ID == activeSessionID {
				ant.Button(m3SessionLabel(sess), ant.Primary(), click)
			} else {
				ant.Button(m3SessionLabel(sess), click)
			}
		}
		if g.Path != "" {
			ant.Button("新建会话", ant.OnClick(func() {
				if actions.NewSessionInWorkspace != nil {
					actions.NewSessionInWorkspace(g.Path)
				}
			}))
		}
	})
}
