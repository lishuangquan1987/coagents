# Coagents 深色智能体任务控制台 — 切片 A（主题与壳层）实现计划

> **面向 AI 代理的工作者：** 必需子技能：使用 superpowers:subagent-driven-development（推荐）或 superpowers:executing-plans 逐任务实现此计划。步骤使用复选框（`- [ ]`）语法来跟踪进度。

**目标：** 为 Coagents 桌面端落地深色任务控制台主题、顶栏、侧栏与紧凑主面板，让 M3/M1 入口统一使用同一视觉系统，并为首屏规则表单/卡片/输入坞建立可复用令牌、卡片与字段 helper，为后续 B/C 切片提供基础。

**架构：** 新增 `internal/ui/console_theme.go` 集中颜色/密度令牌、`consoleCard` 面板 helper 与 `consoleField` 表单字段 helper；`internal/ui/console_shell.go` 提供 48px 顶栏；在 M3 `renderM3Root` 外包 `Column(顶栏 + 内容 Row)` 并重绘侧栏/分组；M1 入口只切换主题与画布底色。入口 `NewWindowContent/buildDesktopView/NewM3WindowContent/buildM3DesktopView` 统一调用 `applyConsoleTheme()`。不改控制器、Engine、命令与既有业务动作/文案语义。

**技术栈：** Go 1.27.3、`github.com/egoist/mygo` v1.0.0-beta.19、`github.com/lishuangquan1987/mygo-antdesign/v2` v2.0.2（`ant.Dark`、`ant.AntToken` 字段级令牌、`ant.WithDensity(ant.Compact)`、`style`、Tester）。

---

### 任务 1：深色令牌与主题应用

**文件：**
- 创建：`internal/ui/console_theme.go`
- 创建：`internal/ui/console_theme_test.go`
- 修改：`internal/ui/mygo.go`（4 个入口 `ant.Apply(ant.Light())` → `applyConsoleTheme()`；M1 根 Column 追加画布底色）

- [x] **步骤 1：编写主题测试**（`console_theme_test.go`）

```go
func TestConsoleThemeUsesDarkAgentsConsoleTokens(t *testing.T) {
	tok := consoleAntToken()
	// BgLayout==consoleBgCanvas、BgContainer==consoleBgSurface、Primary==consoleAccent、
	// Text/TextSecondary/Border/Success/Warning/Error/Info 与设计令牌一致；FontSize==13、Radius==8；
	tok.Density == ant.Compact && tok.Spacing == 3。
}
```

- [x] **步骤 2：实现令牌与主题**（`console_theme.go`）

```go
func consoleAntToken() *ant.AntToken {
	t := ant.Dark(ant.WithPrimary(consoleAccent), ant.WithFontSize(13), ant.WithRadius(8), ant.WithDensity(ant.Compact))
	t.BgLayout = consoleBgCanvas
	t.BgContainer = consoleBgSurface
	t.Border = consoleBorder
	t.Text = consoleTextPrimary
	t.TextSecondary = consoleTextSecondary
	t.Success = consoleSuccess
	t.Warning = consoleWarning
	t.Error = consoleDanger
	t.Info = consoleInfo
	return t
}
func applyConsoleTheme() { ant.Apply(consoleAntToken()) }
```

令牌值见规格 §3：`bg.canvas #0B0E14`、`bg.sidebar #0E121A`、`bg.surface #121722`、`bg.raised #18202E`、`bg.overlay #1C2535`、`border #202838`、`accent #4C8DFF`、`success #37D39A`、`warning #F0B65A`、`danger #F2727F`、`info #58B7FF`、正文/次要/弱化文字 `#E8EDF5/#A3ADBD/#6F7B8F`。`ant.Apply` 只能在视图构建/窗口上下文调用，测试中必须在 Tester 的 view factory 内应用。

- [x] **步骤 3：统一面板与字段 helper**（`console_theme.go`）

```go
func consoleCard(title string, body func(), opts ...ant.CardOption) ui.Element {
	all := append([]ant.CardOption{ant.CardSize(ant.Small)}, opts...)
	return ant.Card(title, body, all...).Style(
		style.Background(consoleBgSurface), style.Radius(10),
		style.BorderWidth(1), style.BorderColor(consoleBorder),
	)
}
func consoleField(label string, width float32, control func()) {
	ui.Column().Style(style.Width(width), style.Gap(4)).Children(func() {
		ant.Paragraph(label, ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary))
		control()
	})
}
```

- [x] **步骤 4：接入入口并验证**：4 处 `ant.Apply(ant.Light())` 替换为 `applyConsoleTheme()`；`renderRoot` 根 Column 加 `style.Background(consoleBgCanvas)`；`gofmt`/`go build -buildvcs=false ./...` exit0。

### 任务 2：M3 顶栏、深色侧栏与壳层容器

**文件：**
- 创建：`internal/ui/console_shell.go`
- 创建：`internal/ui/console_shell_test.go`
- 修改：`internal/ui/mygo.go`（`renderM3Root` 根布局：`Column` → 48px 顶栏 + `Padding(12) Gap(12) Grow(1)` 的 `Row`；右列内部滚动区与固定 footer 结构不动）
- 修改：`internal/ui/m3_workspace_sidebar.go`（`Width 280`、底色/细边/圆角、H4 标题、说明缩短为一句（254px 内容宽下自然两行）；工作区分组改为扁平深色面板而非嵌套 Card；保留全部动作与文本）

- [x] **步骤 1：先写壳层测试再实现**（`console_shell_test.go` 现有 5 个真实断言）
  - `TestConsoleShellTopbarShowsBrandWorkspaceBackendAndRunState`：1584×80 渲染 `renderConsoleTopbar`，断言 `Coagents`、`智能体任务控制台`、`工作区：coagents`、`Engine 后端`、`运行中`。
  - `TestConsoleSidebarDarkShellKeepsWorkspaceActionsAndSessions`：320×640 渲染侧栏，断言 `工作区`、`coagents`、`当前工作区`、`ws-1`、`新建会话`，并实际点击会话/新建会话/打开工作区断言 `SelectSession`/`NewSessionInWorkspace`/`OpenWorkspace` 回调收到正确参数。
  - `TestConsoleRuleFieldsKeepLabelsHorizontal`：1280×800 渲染真实 M3 根视图，断言 `默认角色`、`模型`、`默认 agent（实例）` 三个标签高度 ≤30 且 `W>=H`、三者同一 Y；防止规则表单被挤成单字竖排。
  - `TestConsoleComposerShowsRunningHintWhileRunActive`：用 `newM3FinishRunFake` 走 idle→running→idle，断言运行态动态提示行可见 `任务进行中，暂不支持追加排队；请等本轮结束后发送`、运行中提交被拒且草稿保留并显示真实拒绝原因、结束后提示消失且布局回到 `idlePlaceholder`（Round108 审核 I-1 回归）。

- [x] **步骤 2：实现顶栏**（`console_shell.go` 实际代码）

```go
func renderConsoleTopbar(snapshot func() M3View) {
	ui.Dynamic(func() {
		v := snapshot()
		ui.Row().Style(style.Width(style.Fill), style.Height(48), style.PaddingX(16), style.Gap(12),
			style.Align(style.Center), style.Background(consoleBgSidebar),
			style.BorderWidth(1), style.BorderColor(consoleBorder)).Children(func() {
			ant.Title("Coagents", ant.H4)
			ant.Paragraph("· 智能体任务控制台", ant.TextSecondary())
			if v.Workspace != "" { ant.Paragraph("工作区："+m3WorkspaceName(v.Workspace), ant.TextStrong()) }
			ui.Row().Style(style.Grow(1)).Children(func() {})
			switch v.BackendKind { // engine→Engine 后端、local→本地只读、空/其他→后端未识别（不冒充 LocalEngine）
			case "engine": ant.Tag("Engine 后端", ant.TagPrimary())
			case "local": ant.Tag("本地只读")
			default: ant.Tag("后端未识别")
			}
			if v.Running { ant.Tag("运行中", ant.TagSuccess()) } else { ant.Tag("空闲") }
		})
	})
}
```

顶栏只读 `M3View`，无输入控件，`ui.Dynamic` 重建不丢焦点；不触发业务命令。

- [x] **步骤 3：实现壳层与侧栏**：`renderM3Root` 根为 `Column(bg canvas, Gap 0)`，顶栏在外、内容 Row 在内；侧栏 `Width(280), Height(Fill), Gap(10), Padding(12), Background(consoleBgSidebar), Radius(10), Border(1)`；工作区分组用 `Background(consoleBgSurface), Radius(8), Padding(10), Border(1)`，活动工作区 Tag 与短名同行，路径为 12px secondary 文字（AA 对比度）；会话切换/新建会话/选择文件夹/打开工作区全部沿用原 `M3Actions`。

- [x] **步骤 4：运行测试验证**：`go test ./internal/ui -run '^TestConsole'` PASS（5 测 + 1 个按 env 跳过的预览测试）；`go test ./internal/ui -count=1 -timeout 10m` PASS（最终验证 19.228s；delta 复核独立 24.628s）。

### 任务 3：首屏面板统一与规则表单重排（切片 A 内）

**文件：**
- 修改：`internal/ui/mygo.go`（标题行、本地只读引导卡、规则卡、群聊卡、气泡卡、详情卡、输入坞）
- 修改：`internal/ui/m3_role_team_render.go`（角色团队/删除确认/角色编辑卡换 `consoleCard`；模板说明与 LocalEngine 只读说明收敛为短句，删除每行重复的只读长段）
- 修改：`internal/ui/m3_cli_inventory.go`（总览卡换 `consoleCard`，间距 8→6；所有事实文案/无动作约束不变）
- 修改：`internal/ui/m3_cards_render.go`（问题/确认/提交卡片统一 `consoleCard`，保留原有文案与危险动作确认行为）
- 创建：`internal/ui/console_preview_test.go`（仅 `COAGENTS_UI_PREVIEW_OUT` / `COAGENTS_UI_PREVIEW_ENGINE_OUT` 设置时输出 1584×1067 Tester 截图；默认 Skip）

- [x] **步骤 1：规则卡重排**：`consoleCard("会话规则与选择器")` 内为 `Column Gap 8` + `Row Gap 16 Wrap(true)`，三个字段用 `consoleField`（160/280/280 宽，控件 `Width(Fill)`）；`默认角色`/`模型`/`默认 agent（实例）` 标签在控件上方；动态不可用说明移到字段行下；`合并模式` 仍仅在 `WorkMerge != ""` 时渲染（260 宽字段 + 原有 manual/auto/frozen/scope 帮助文案全部保留）。
- [x] **步骤 2：标题/输入坞收敛**：M3 标题用 `ant.Title("M3 群聊工作台", ant.H3)`（原 Coagents 前缀移入顶栏品牌；复审后由 H4 调回 H3 以贴近规格页面标题层级；卡片标题仍为 Small 13px 属 C 打磨残余）；发送面板换 `consoleCard("发送消息")`（紧凑小卡）、输入 3 行→2 行；**不删除动态提示语义**——空闲初始不重复显示；当 `v.Layout.InputPlaceholder != initial.Layout.InputPlaceholder`（运行态）在现有 `ui.Dynamic` 内显示当前真实提示行；run 结束回 idle 后该提示行隐藏、布局提示回 `idlePlaceholder`（Round108 审核 I-1 修正；TextArea 的 placeholder 仍构建期绑定 initial，不重建控件以免丢焦点/信号）。`取消运行禁用` 在真实运行投影（`cancelOK=true` 且禁用）时显示精确原因；空闲无 run 时改为一行短原因 `当前没有正在运行的任务`（不再显示“未发送取消”长句）；`发送`/`取消运行`/`完成本次运行` 控件、`m3FooterActionsSignature` 刷新边界与禁用原因语义不变。
- [x] **步骤 3：角色团队/CLI/卡片统一**：均替换为 `consoleCard`；角色团队说明改为“每个角色可配多个成员与实例；模板保存只影响后续新建会话，不改已冻结会话与旧 run。”；LocalEngine 说明保留子串 `当前后端只读（LocalEngine）` 并缩短为“角色模板仅展示，切换 engine 后端后才可配置。”；删除每角色行重复的只读长段（卡级说明已覆盖）。不删除任何角色行标签/成员摘要/动作按钮；不改变 Engine 命令。
- [x] **步骤 4：生成截图并检查**（Tester 截图，非真窗产品门；Round108 审核 I-2 修正：原夹具 `newM3CLIInventoryTestController(DiscoveryProjection{})` 的 BackendKind="" 是生产不可达状态，已弃用）：

```
$env:COAGENTS_UI_PREVIEW_OUT='E:\Project2026\coagents-real-evidence\round108-dark-console-slice-a\preview-local-1584x1067.png'
$env:COAGENTS_UI_PREVIEW_ENGINE_OUT='E:\Project2026\coagents-real-evidence\round108-dark-console-slice-a\preview-engine-1584x1067.png'
go test ./internal/ui -run '^TestConsolePreviewImage$' -count=1 -timeout 2m -v
```

  - `preview-local-1584x1067.png`：**真实 LocalEngine + 真实 OpenWorkspace + defaultM3Actions** 的默认首屏（生产可达；含本地只读引导卡、选择文件夹按钮、LocalEngine 角色只读态、2 行输入坞与空闲短原因）。
  - `preview-engine-1584x1067.png`：engine 形态投影（`BackendKind=engine`、`RoleCatalogEditable=true`、草稿 `WorkMerge=manual`、`Workspaces` 与 5 个发现实例；`m3WorkMergeFake` + `defaultM3Actions`）的 1584×1067 首屏，检查 Engine 标签、合并模式字段与三模板角色团队布局；它是 **engine 形态夹具，不是真实 workbench 后端/真窗证据**。
  - 两张图检查：深色画布/顶栏/侧栏、规则字段单行不竖排、紧凑面板、贴底 2 行输入坞。真实 LocalEngine 首屏仍有较长的只读引导卡与 CLI 说明，属 B/C 收敛残余；无法据此宣称“所有真实首屏无长说明堆叠”。截图仅作 Tester 视觉检查，真窗/CUA/产品门未跑。

### 任务 4：切片 A 收尾验证与提交

- [x] **步骤 1：完整验证**（命令与证据见 `round108-dark-console-slice-a`）
  - `gofmt -l` 改动文件为空；`go build -buildvcs=false ./...` exit0；`go vet ./internal/ui` exit0；`git diff --check HEAD` exit0。
  - `go test ./internal/ui -count=1 -timeout 10m` PASS；`go test ./cmd/coagents -count=1 -timeout 5m` PASS。
- [x] **步骤 2：文档回填**：`docs/design.md`（§120）/`docs/superpowers/HANDOFF.md`（§15.101）/`docs/acceptance/m3.md`/`docs/acceptance/m1.md`（M1 共享深色主题与画布、未换壳）记录 Round108 改动、验证、审核链与残余（M3 页面签/阶段条/抽屉/空错加载态等 B/C 切片未做；真窗/CUA/产品门未跑）；`AGENTS.md` 不纳入提交。
- [x] **步骤 3：独立只读审核**：全新无上下文 reviewer-r108：task-253 首轮不通过（0C/2I/10M：I-1 运行态提示、I-2 预览夹具）→ 修正 + 新回归测试/真实预览 → task-254 delta 通过（0C/0I，无新 C/I；I-1/I-2 关闭）→ delta 后仅无行为变化死赋值清理与计划字面修正并重录证据。
- [ ] **步骤 4：提交与推送**：只暂存本轮 UI/文档/计划文件（不含 `AGENTS.md`）；spec 提交 `e69238b` 尚未推送，先重试 push；失败则记录并下一轮重试；成功后更新最终 git 留证。

## 自检与边界

- 本计划只覆盖切片 A（深色主题、顶栏、侧栏、紧凑主面板、规则字段布局、输入坞收敛）；切片 B（M3 页面签/阶段条、规则抽屉、角色卡/实例表重排、详情抽屉、空/错/加载态）与 C（视觉回归、宽度适配、真窗验收）另行编写计划并实现。
- 不修改 Engine 协议、命令、Backend/工作台/CLI 或权限语义；不改 `ui.DynamicOn` 签名、信号复用与 400ms ticker 约束。
- 所有关键状态/文案/动作仍走既有 `M3Actions`/`M1Actions`/Controller，壳层只读 `M3View`，不自行推进业务。
- 已跑测试为 Tester/Go 测试；真窗/CUA/真实模型/产品门未验前不宣称 `m3.real-window` PASS，m1 real-entry/window/install 维持 BLOCKED。
