# Coagents 深色智能体任务控制台 — 切片 B1（阶段条、页面签、紧凑输入坞）实现计划

> **面向 AI 代理的工作者：** 必需子技能：使用 superpowers:subagent-driven-development（推荐）或 superpowers:executing-plans 逐任务实现此计划。步骤使用复选框（`- [ ]`）语法来跟踪进度。

**目标：** 在切片 A 的深色壳层上落地 M3 运行页最核心的可视化与导航能力：只由真实字段派生的阶段条、五个页面签（对话/工作包/审阅/合并/终验，默认对话保持既有全部能力）、以及横向紧凑输入坞（高度 104–120px、多行输入 ≥72px）。

**架构：** 新 `internal/ui/console_pages.go` 容纳阶段条纯派生函数、页面签过滤/空态与渲染；新 `internal/ui/console_composer.go` 容纳输入坞及既有 `Dynamic`/`DynamicOn` 信号边界；`mygo.go` 的 `renderM3Root` 仅负责装配 `tabSig`、插入阶段条与调用输入坞；`renderM3ChatPanel` 接收页签信号，默认「对话」路径保持原有全部卡片/消息流不变，非对话签只按真实 `CardView.Kind` 过滤。不改控制器/Engine/协议/动作/权限。

**技术栈：** Go 1.27.3、`mygo` Tester、`mygo-antdesign/v2`（Tabs、Button、TextArea、Paragraph 等）与现有 `console_theme` 令牌/`consoleCard`。

---

### 任务 1：阶段条（只读真实字段派生）

**文件：**
- 创建：`internal/ui/console_pages.go`（`m3ConsoleActiveSession`、`m3ConsoleStageItems`、`renderConsoleStageStrip`、`consoleStageColor`）
- 创建：`internal/ui/console_pages_test.go`（`TestConsoleStageItemsDeriveFromRealFieldsOnly`）
- 修改：`internal/ui/mygo.go`（`renderM3Root` 在工作区行后、规则/卡片前插入 `renderConsoleStageStrip(snapshot)`）

- [x] **步骤 1：派生规则**（6 个阶段：设置、计划、执行/审阅、合并、终验、完成；**只使用当前活动 run 的卡片** `m3ConsoleRunCards`，历史 run 卡不冒充当前进度）：
  - 设置：存在活动会话/`ActiveSessionID`/`Frozen` 时为「已冻结」或「草稿 · 可编辑规则」，否则「未开始」；
  - 计划：仅当前 run 卡片中非空 `PackageID` 去重计数（「可见 N 个工作包」）；无包卡（含只有 abandon）不推断已产出计划；
  - 执行/审阅：只认真实枚举——fail/blocked/rejected→error「N 项未通过」；need-human→warning「需人工 · N 项」；incomplete→warning「审阅未收齐 · N 项」（不叫“审阅中”）；原始 pass 但 `ReviewPassed=false`→warning「审阅待确认 · N 项」；unknown→wait「审阅状态未知 · N 项」；仅 `ReviewPassed=true`→done「N 项审阅通过」。无 review 卡时按当前 run 真实状态：running→active「执行中」、needs-human→warning「需人工处理」、interrupted→warning「上次运行中断（停止未证实）」、cancelling→warning「取消中 · 停止未证实」、failed→error「运行失败」、cancelled→error「运行已取消」；
  - 合并：仅 `Published && MergeCommit != ""`→done「N 项已合并」；`Published` 无 commit→warning「N 项已发布 · 合并未证实」；needs-human/blocked/failed→warning「合并需人工 · N 项」（优先于普通 pending）；pending/awaiting-acceptance→active「N 项待确认合并」；merged+pending 混合→active「已合并 X · 待确认 Y」；含未证实→warning 混合展示；无卡/不可识别→「未提供」；
  - 终验：`M3View` 当前**没有**终验投影字段 → 恒为 wait「未提供」；绝不拿 review 通过或 merge 已合并冒充终验；
  - 完成：会话 Closed→done「会话已关闭」（若上次 run failed/needs-human 则 warning「已关闭 · 上次运行失败/需人工处理」，不盖成绿色）；活动 run completed→done「本次运行已完成」；failed→error；cancelled/canceled→error；needs-human→warning「需人工处理」；interrupted→warning「上次运行中断（停止未证实）」；cancelling→warning「取消中 · 停止未证实」；否则 wait「未完成」。
- [x] **步骤 2：渲染**：`renderConsoleStageStrip` 用 `ui.Dynamic` 读取 `snapshot()`；每项为 7px 状态色点 + 12px 阶段名（primary 600）+ 12px 真实 Detail（按状态取 success/info/danger/secondary；wait 用 secondary 以满足 AA 对比度）；`Row Wrap(true) Gap14` 窄窗换行不碰撞。无输入控件，不参与 `DynamicOn` 信号。
- [x] **步骤 3：测试**：`TestConsoleStageItemsDeriveFromRealFieldsOnly` 覆盖空视图、草稿+incomplete review+merge+approval、仅 running 无卡、完成/失败/已合并/终验仍「未提供」；`TestConsoleStageRealEnumsCurrentRunAndNeedsHuman` 覆盖历史 run 过滤、真实枚举（incomplete/need-human/unknown/未确认 pass/确认 pass）、needs-human/interrupted/cancelling/closed failed、Published 无 commit、部分合并、abandon 无包不冒充计划。

### 任务 2：页面签（对话 / 工作包 / 审阅 / 合并 / 终验）

**文件：**
- 修改：`internal/ui/console_pages.go`（页签下标/名称、`m3ConsoleTabCounts`、`m3ConsoleTabLabel`、`m3ConsoleTabItems`、`m3CardsForConsoleTab`、`m3ConsoleTabEmptyCopy`、`renderConsoleTabs`、`renderConsoleTabEmpty`）
- 修改：`internal/ui/mygo.go`：`renderM3Root` 创建 `tabSig := ui.NewSignal(consoleTabChat)`；聊天 `DynamicOn` key 改为 `fmt.Sprintf("%d|%s", tabSig.Get(), m3ChatPanelSignature(snapshot()))`；调用 `renderM3ChatPanel(v, actions, cardSigs, tabSig, tabSig.Get())`。`renderM3ChatPanel` 内先 `renderConsoleTabs(tabSig, v)`；`tab == consoleTabChat` 走原有完整路径（成员条、全部卡片、群聊消息流），非对话签取 `fv := v; fv.Cards = m3CardsForConsoleTab(v.Cards, tab)`：有卡片或 `CardConfirm`/`CardSubmitting` 时 `renderM3Cards(fv, ...)`，否则设计化空态；待确认动作在所有签继续渲染，切签不丢确认。
- 创建：`internal/ui/console_pages_test.go`（`TestConsolePageTabsFilterCardsWithoutCommands`）

- [x] **步骤 1：真实归属**：
  - 对话（默认）：全部卡片 + 群聊消息流，保持既有行为/拒绝语义/动作可达性不变；
  - 工作包：当前 `M3View` 只有 approval/abandon 这类包/步骤门禁卡 → 归此签（当前无独立 plan/工作包卡，不伪造）；
  - 审阅：`CardKindReview`；合并：`CardKindMerge`；终验：当前无终验数据 → 空态「尚无终验结论」；
  - 数量只来自真实卡片：审阅/合并/工作包（approval+abandon）；无计数时只显示基础页签名。
- [x] **步骤 1b：阻塞问题常驻（审核 I-5）**：`m3ConsoleBlockingQuestionCount` 统计 pending 问题卡的阻塞子问题；`renderConsoleBlockingQuestionBanner` 在所有页签上方（Tabs 之前）常驻提示「待回答阻塞问题 N 个：当前运行等待澄清。」+「查看问题」按钮（只 `tabSig.Set(consoleTabChat)`，零命令）；切到任意非对话签仍可见、可直接回对话处理问题卡。
- [x] **步骤 2：交互与安全**：`ant.Tabs(tabSig, items, TabsWrap(), TabsSize(ant.Small))` 仅本地设置信号；不触发任何 `M3Actions`/Controller 命令；周期 rev tick 且 tab/chat 未变时不重建（key 未变）。
- [x] **步骤 3：测试**（Tester 1584×1067，`m3P4CardsFixture` 5 卡 + `m3P4bFake`）：默认对话含全部卡与阶段/页签计数（工作包 2/审阅 1/合并 1）；点击审阅/合并/工作包仅显示对应卡片（review 卡摘要、merge 卡及既有确认入口、approval/abandon），终验显示空态且不出现其它卡；每个非对话签都断言阻塞提示/“查看问题”可见并点击回到对话看到问题卡；切回对话恢复全部；`fake.commandCopies()` 为空（零命令）。

### 任务 3：横向紧凑输入坞（composer）

**文件：**
- 创建：`internal/ui/console_composer.go`（`renderConsoleComposer`，从 `mygo.go` 抽出原发送坞逻辑）
- 修改：`internal/ui/mygo.go`：原 `consoleCard("发送消息")` 大段替换为 `renderConsoleComposer(initial, snapshot, actions, promptSig)` 调用
- 创建：`internal/ui/console_composer_test.go`（`TestConsoleComposerHorizontalDockMeasures`、`TestConsoleComposerDockAtTargetViewports`）

- [x] **步骤 1：布局**：外层 Column `PaddingX12 PaddingY3 Gap2`、surface/Radius10/Border1；顶行 `Gap10 Wrap`：`发送消息` 12px 600 primary 标签 + 动态队列/运行态提示（`ui.Dynamic`，12px）+ 取消/完成禁用原因两段 `DynamicOn`（同一 `m3FooterActionsSignature` 签名，12px 保留原文）；主行 `Row Gap10 Align End Wrap`：`ant.TextArea(Rows(4), Placeholder(initial...))` + `.Style(Grow(1), MinWidth(240), MinHeight(72))`；右侧 `Column Align End` 内按钮 `Row Gap8 Wrap`：静态 `发送`（Primary）+ `DynamicOn` 内 `取消运行`（Danger）与条件 `完成本次运行`。
- [x] **步骤 2：信号/行为不变量**：不重建 TextArea；运行态动态提示在 `v.Layout.InputPlaceholder != initial.Layout.InputPlaceholder || v.Running` 时显示（初始即 running 时也显示顶行运行提示；idle 初始不重复；运行→空闲显示空闲提示）；`发送` 保持静态、不放进 DynamicOn（跨动作状态变化不丢按压）；取消/完成按钮顺序、禁用原因原文、回调语义不变。
- [x] **步骤 3：实测尺寸与视口口径（审核 I-6）**：`TestConsoleComposerHorizontalDockMeasures` 用 `Tester.AccessAll()`：1584×1067 空闲 `Bounds.H ≈81.7`（≥72）、输入坞高度 `(1067-12)-(label.Y-3) ≈118px`、发送贴底。`TestConsoleComposerDockAtTargetViewports`：目标视口 1584 running / 1280 idle / 1280 running / 1280 completed 均保持 104–120px（±1；真实长禁用原因下 delta 独立实测约 117.6px）；**1024×768 为非目标视口，completed/running 实测约 146.4px，允许自适应增高（测试上限 ≤170px）**；所有情况输入框 ≥72、发送贴底、真实提示与禁用原因保留。口径已写入规格 §3/§4.2.5：目标视口 1584×1067 / 1280×800 保持 104–120；更窄视口或同时出现多条长禁用原因时允许换行自适应增高、不裁切不遮挡。运行态 placeholder 缩短为 `运行中 · 暂不支持追加排队，请本轮结束后再发送`（layout.go）。

### 任务 4：既有测试适配

- [x] **旧测试适配（两处，均为展示/辅助层，未弱化断言）**：
  1. `internal/ui/m3_role_edit_delete_tester_test.go::p46TesterClickScrolling` 的滚动方向原先只看 `rect.Y < 0`；固定 48px 顶栏 + 12px padding 下，标签可能被滚到 `Y≈13..33`（顶栏遮挡、Tester.Click 被裁剪挡住）而 helper 仍向下滚，导致双向震荡。改为安全区判断：`rect.Y < 80` 用较小步长 `-120` 向上滚回；`rect.Y > 560` 用 `200` 向下；未改动任何断言/业务行为；`p46TesterFocus` 保持原逻辑；reviewer 用 HEAD 旧 helper overlay 复现 2 个旧测失败，确认非掩盖真实回归。
  2. `internal/ui/console_shell_test.go` 仅把 `runningHint` 常量同步为 layout.go 缩短后的运行文案（`运行中 · 暂不支持追加排队，请本轮结束后再发送`），无断言删除/弱化。
- [x] 其余既有测试零修改；全量 `internal/ui` 与 `cmd/coagents` 通过。

### 任务 5：验证、审核、文档与提交（本轮）

- [x] **验证**（`round109-dark-console-slice-b` 最终树）：gofmt -l 无输出、`go build -buildvcs=false ./...`、`go vet ./internal/ui`、`git diff --check HEAD` 全 exit0；`TestConsole` 10 测 PASS + 预览 SKIP；`go test ./internal/ui -count=1 -timeout 10m` PASS；`go test ./cmd/coagents -count=1 -timeout 5m` PASS；预览两张 1584×1067（真实 LocalEngine 默认首屏 + engine 形态夹具）按最终树重录，证据哈希见 HANDOFF/obs。
- [x] **独立只读审核（首轮 + delta）**：reviewer-r109（task-255）**不通过（0C/6I/7M）**：I-1 阶段条混入历史 run 卡；I-2 真实审阅枚举误判；I-3 needs-human/interrupted/cancelling 静默、needs-human+pending 合并当正常待确认；I-4 Published 无 MergeCommit 当已合并、部分合并只报 done；I-5 阻塞问题卡在非对话签不可见；I-6 输入坞 1280 running/1024 实测超目标；I-7 abandon 无包卡冒充计划；I-8 placeholder 低对比。修正 I-1..I-7 + 新测试 + 规格 I-6 口径；**task-256 delta 通过（0C/0I）**：I-1..I-7 真关闭、I-8 接受为已登记残余；delta 后 lead 按 M-3/M-4/M-5 再修多包已合并 done 色、待登记 merge 桶、真实长禁用原因测试，并同步文档（M-1/M-2）；M-3/M-4 小修后仅重跑测试/证据，无新行为面。
- [ ] **文档回填**：`docs/superpowers/HANDOFF.md`/`docs/design.md`/`docs/acceptance/m3.md`/`docs/acceptance/m1.md` 记录 Round109 改动、验证、审核与残余。
- [ ] **提交与推送**：暂存本轮 UI/测试/计划/文档（不含 `AGENTS.md`）；commit 后 push，失败如实记录。

## 切片 B 剩余（明确留待后续 B2/C，不在本轮阻断范围）

- **B2/C 未做**：规则抽屉/独立规则面板（主页面仍保留现有规则卡与全部控件，以便既有语义与测试）；角色团队重排为角色卡/成员 chips；Agent 实例独立面板/表格式行；详情抽屉 360px 覆盖式布局与关闭/遮罩/Esc；消息气泡作者角色时间/系统事件细线化/空对话引导；LocalEngine 引导 callout 压缩；壳层导航项（顶栏实例/设置、侧栏角色/实例/设置）；M1 换壳。
- **B/C 未做**：工作包/审阅/合并/终验的完整数据面（当前仅按既有 `M3View.Cards` 做过滤与诚实空态；无终验投影字段，不显示假终验）；空/错/加载态全面打磨；1280/1584 全面几何断言与 hover/focus 动效。
- **已知残余**：阶段条为派生事实而非完整进度机（终验恒「未提供」；合并/审阅只反映当前 run 当前卡片，不保证历史全量/全计划总数）；tabs 徽标仍统计会话全量卡（含历史 run，与实际展示卡一致，但可能与当前 run 阶段条并读困惑，M-6）；当前 run running 且部分包审阅已确认通过时阶段条可显示绿色“N 项审阅通过”（事实正确但不表示阶段结束，M-8）；非阻塞 pending 问题卡在非对话签无提示、banner/阶段条/页签在滚动区顶部非粘性、详情整页模式不显示（M-7）；闭会话遇 cancelled/interrupted/cancelling 的上次运行仅以 warning 文字呈现（已补）；卡片 Small 标题 13px；TextArea 自身 placeholder 仍上游 ant 默认低对比（I-8，约2.25:1）；字段标签未关联可访问名；顶栏整栏 `ui.Dynamic` 随 400ms rev 重建（当前无输入控件安全）；tabSig 跨会话保留（原 M-5）；表单/预览仅静态低活动态；1024 等非目标视口在长禁用原因时输入坞自适应增高（口径已写入规格）；真窗/CUA/真实模型/产品门未验；`m3.real-window` 与 `m1 real-*` 仍 BLOCKED。
