# Coagents 深色「智能体任务控制台」UI 重设计方案

日期：2027-01-01
状态：设计规格（用户已选视觉方向「深色任务控制台」；待书面规格确认后进入实现计划）
范围：应用壳、M3 运行工作台、角色团队与实例管理界面；不改引擎/协议/数据契约。

## 1. 背景与现状问题

用户反馈当前界面“极其凑合，需要专业成熟的操作界面”。基于 round94/96/98 真实窗口截图与当前 `internal/ui/mygo.go` 单文件渲染结构，主要问题不是局部配色，而是缺少产品化的信息架构：

- 白底单页纵向堆叠，所有内容（标题、状态、说明、规则表单、角色团队、实例清单、消息、卡片、输入区）争抢同一列。
- 规则选择器与角色/成员/实例以文字段落和行内按钮平铺；窗口变窄时出现单字竖排、标签换行、按钮错位。
- 大量实现说明/调试口径（“Prompt/启用停用…”“已登记 8 个实例…”“仅本会话…不改模板/旧会话”）直接占据首屏，主任务被淹没。
- 侧栏只有工作区/会话两个小按钮和原始路径，缺少工作区切换、会话状态与清晰的主导航。
- 底部“发送消息”面板长期占用约三分之一高度，消息流与工作流卡片被挤压；主要动作与次要动作的层级不够清楚。
- 全界面主要依赖默认 ant 组件样式，没有统一的设计令牌、状态语义、图标、空/错/加载态；不像一个可持续演进的桌面产品。

## 2. 设计方向（已选）

**深色智能体任务控制台（Dark Agent Operations Console）**：参考 Linear / Raycast / 现代可观测性控制台的克制、高信息密度与强层级，但保持 Coagents 自己的产品身份（本地优先、多角色并行的“任务值班台”）。

核心原则：

1. **工作区第一，运行状态第一**：打开后 5 秒内看清“当前在哪个工作区/会话、进行到哪一步、下一步要做什么”。
2. **操作与说明分离**：主路径只保留动作与事实；解释性长文收进信息图标、帮助浮层、抽屉或高级信息区。
3. **统一系统而非逐页补丁**：一个主题令牌源、一套组件规范；所有页面（M3、M1 入口、角色团队、实例清单、详情）共享同一壳层和视觉语言。
4. **原生 MyGo 保留模式下的专业性**：继续使用 `mygo` + `mygo-antdesign`（`ant.Dark()` 自定义主题），不切 WebView、不引入前端构建链；`ui.DynamicOn`/信号/现有控制器动作保持不变。
5. **可验证**：Tester 视图断言 + 1584×1067 / 1280×800 截图检查；真窗/CUA/产品门仍按既有阻塞如实记录，不伪造。

## 3. 视觉系统（Design Tokens）

颜色（深色，目标 WCAG AA 正文对比度）：

| 语义 | 值 | 用途 |
| --- | --- | --- |
| `bg.canvas` | `#0B0E14` | 应用窗口底色 |
| `bg.sidebar` | `#0E121A` | 侧栏/导航 |
| `bg.surface` | `#121722` | 主面板/卡片 |
| `bg.raised` | `#18202E` | 输入框/悬浮项/激活行 |
| `bg.overlay` | `#1C2535` | 抽屉/弹层/下拉 |
| `border.subtle` | `#202838` | 分隔、卡片边 |
| `border.strong` | `#2C3648` | 输入框聚焦前/Hover |
| `text.primary` | `#E8EDF5` | 标题、正文 |
| `text.secondary` | `#A3ADBD` | 辅助说明 |
| `text.muted` | `#6F7B8F` | 占位/元信息 |
| `accent` | `#4C8DFF` | 主按钮、选中、链接、焦点环 |
| `accent.hover` | `#6AA1FF` | Hover |
| `success` | `#37D39A` | 通过/可用/完成 |
| `warning` | `#F0B65A` | 等待/需确认/注意 |
| `danger` | `#F2727F` | 失败/取消/破坏性 |
| `info` | `#58B7FF` | 中性信息、进行中 |

强调色只用于主操作与当前选中；大面积使用中性深灰层次。状态同时使用“色点 + 文字”，不只靠颜色。

字体与层级（中文优先系统字体，回退无衬线；当前主题不强制自定义字体也可）：

- 页面标题 22–24 / Semibold；区块标题 15–16 / Semibold；正文 13–14 / Regular；元信息 11–12 / Regular。
- 行高 1.45–1.6；长路径/ID 使用等宽字体（`ui.Mono` 或等价 token），能截断则 ellipsis + tooltip，不换行撑高。
- 禁止中文单字竖排：至少保证控件最小宽度；字段标签置于控件上方，说明放在字段下方 1 行或提示图标中。

间距/尺寸：4 基准（4/8/12/16/20/24/32）；面板圆角 10px；输入/按钮圆角 8px；顶栏 48px；左侧栏 280px（窄窗 240px）；详情抽屉 360px；底部输入坞 104–120px（固定贴底，不遮内容；目标视口 1584×1067 / 1280×800 下维持该高度，更窄视口或同时出现多条长禁用原因时允许换行自适应增高，不裁切真实原因、不遮挡控件）；主内容左右内边距 20–24px。

图标：使用 MyGo/ant 已有图标能力优先；缺失处用一致的内联 SVG 图标集（工作区、会话、角色、实例、设置、运行、审阅、合并、终验、搜索、复制、关闭、信息、警告）。保持 16/18px 线性风格、同色系。不使用 emoji 充当产品图标。

动效：仅保留 hover/focus/抽屉滑入（120–180ms）与状态切换淡入；不做持续闪烁或周期重绘。抽屉/弹层焦点与 Esc 关闭遵守 MyGo 交互语义。

## 4. 信息架构与布局

目标窗口：1584×1067（当前真窗截图尺寸）与 1280×800 两个桌面视口；最小宽度下不出现单字竖排或按钮碰撞。

```
┌────────────────────────────────────────────────────────────────────────────┐
│ Coagents  /  repo（工作区）        [Local/Engine] [运行状态]   引擎/设置图标 │ 48
├───────────────┬────────────────────────────────────────────────────────────┤
│ 侧栏 280       │ 运行标题行：会话名 + 角色/模型/合并模式只读摘要 + 编辑规则  │
│ ┌ 工作区 ────┐ │ 阶段条：设置 → 计划 → 编码/审阅 → 合并 → 终验 → 完成        │
│ │ repo  ▾    │ ├──────────────────────────────────────────────┬─────────────┤
│ └────────────┘ │ 页面签：对话 | 工作包 | 审阅 | 合并 | 终验     │ (可选抽屉)  │
│ 会话            │                                              │ 成员/步骤详情│
│ ● ws-1 运行中   │ 主内容滚动区                                 │ 360         │
│ ○ 新会话        │                                              │             │
│                 │                                              │             │
│ 角色与实例入口   ├──────────────────────────────────────────────┴─────────────┤
│ 设置/关于       │ 输入坞：状态提示行 + 多行输入 + 发送/取消/完成本次运行       │ 104–120
└───────────────┴────────────────────────────────────────────────────────────┘
```

### 4.1 应用壳

- **顶栏**：左侧品牌标识 “Coagents” + 面包屑（工作区名，长路径用 tooltip）；右侧后端类型标签（LocalEngine / Engine）、运行状态摘要、实例/设置入口。保留现有窗口标题。
- **侧栏**：
  - 工作区选择器：显示工作区名（目录 basename）+ 选择文件夹/打开工作区动作（保留现有按钮行为/标签以便现有测试可定位）。
  - 会话列表：紧凑行（状态点 + 名称 + 状态/时间）；活动项用 raised 背景 + 左侧 accent 指示；新会话按钮为次级按钮；“关闭草稿”等既有动作可在行尾菜单/详情中呈现，保证可发现。
  - 角色团队与 Agent 实例入口：从主页面“长文卡片”提升为侧栏导航/独立面板入口；设置入口在底部。
- **空态**：无工作区时居中展示简洁引导卡（选择文件夹/打开工作区 + 三步说明：打开 Git 工作区 → 配置角色/实例 → 发起会话）；不把调试长文当正文。

### 4.2 M3 运行工作台（核心页）

1. **运行标题行**：会话名（或“新草稿”）、冻结/草稿状态、角色/模型/合并模式摘要 Chips；右侧“编辑规则”（草稿态）或“规则只读”锁图标。旧 `会话规则与选择器` 的交互能力全部保留在可展开的规则抽屉/弹层，主页面只显示摘要。
2. **阶段条（Run Stage Strip）**：基于现有真实字段派生，不虚构进度。
   - 草稿/空闲；运行中；等待人工合并；自动合并中；终验未开始/进行中/通过/未通过；需人工；已完成。以水平步骤点表示；未知/缺失显示中性“未开始/未提供”，不填假进度。
   - 右侧显示关键事实：包已发布数/总数、审阅分片、终验摘要、合并模式。
3. **页面签**：`对话`、`工作包`、`审阅`、`合并`、`终验`；默认 `对话`。数量徽标只在有真实计数时显示。现有卡片（工作包、审阅、合并确认、人工动作、终验结论）按数据归属分到对应签；封面/状态行始终保留主操作可达性。若某页在特定版本尚无数据，显示设计化空态（例如“尚无工作包：等待分析师产出 plan.json”），不把技术口径原文铺在首屏。
4. **对话视图**：
   - 消息气泡：作者头像（角色首字/色相）、名称 + 角色标签、时间；主成员全文，其他成员摘要；长文折叠与展开沿用现有 `Fold`/详情能力；系统事件改为细线事件条/可折叠组，默认弱化；点击成员/气泡打开右侧详情抽屉。
   - 运行卡片/审批卡在消息流中保持清晰卡片边界与主次动作；危险动作（合并/打回/取消）弹确认层，按钮颜色遵循 danger/warning/success 语义。
   - 空对话态：中央引导文案 + 示例输入占位，而非空白。
5. **输入坞（Composer）**：
   - 固定贴底、上方 1px 分隔线或 raised 面板；多行输入自适应 2–4 行（至少 72px 高），Enter 发送/Shift+Enter 换行沿用既有行为。输入坞目标高度 104–120px 在 1584×1067 / 1280×800 的空闲、运行中、完成后均保持；1024 等更窄视口遇长禁用原因允许换行增高，但所有控件仍在窗口内且不互相遮挡（Round109 审核 I-6 口径）。
   - 左侧/上侧状态提示压缩为一行（禁用原因、运行状态）；主按钮“发送” accent；次按钮“取消运行” danger ghost；第三按钮“完成本次运行” neutral/success-disable 依现有 `CanFinish` 规则；按钮顺序与行为不变，全部可键盘操作。
   - 输入区的 placeholder、禁用原因仍提供真实文本，但过长的技术说明可用 tooltip/截断；不得丢失可测试语义。
6. **右侧详情抽屉**：
   - 点击头像/成员/消息/步骤时，在桌面宽屏覆盖右侧 360px 抽屉（不挤压聊天列）；窄窗可全屏页。头部成员身份/角色/状态/来源，标签页：全部/思考/文本/工具/命令/退出；内容等宽代码块/折叠/分页/筛选/复制/停止等既有动作保留。
   - 关闭按钮、Esc、点击遮罩关闭；抽屉打开时焦点管理正确，不破坏现有 `Detail` 控制器数据流。
7. **规则抽屉/弹层**：默认收起。打开后为分组表单：
   - “默认角色 / 模型 / 默认实例 / 合并模式”字段标签在上、控件在下，两列/单列响应式；冻结后控件禁用并显示只读摘要；底部“保存/取消”或即时提交沿用现有命令语义。
   - 长解释放字段下方 secondary 文案 1–2 行或 “?” tooltip，不铺满主页面。
   - （C5 补充）“合并模式”仅控制 work（mission 分支）；旁边独立「主分支合回」字段展示 `main=manual`（默认）/`auto`（显式 opt-in）：草稿可编辑，冻结后只读显示真实冻结值；沿用既有 `set-main-merge`/`submit-input`，不新增 Engine 命令或更改门禁。auto 仅在自动 plan 顶层显式 `finalVerdict:true` 且 Engine 权威终验逐 AC pass 后自动把 mission 合回工作区当前主分支，仍受 main 干净/HEAD 未漂移等约束；帮助须明确该前提，不得表述为无条件自动合回；LocalEngine/旧投影不显示该字段。
   - （C7 补充）M3「会话规则与选择器」的默认角色、模型、默认 agent（实例）在用户修改后被后端/控制器拒绝、控制器切不兼容实例时清空模型、或部分失败回滚时，控件须按 `controller.View()` 的真实草稿值回同步并重建（沿用 C5 `selectorRebuild`），不得持续显示被拒绝/未落地的角色、实例或模型值；真实 Notice 仍显示错误，后续提交使用真实草稿值。无活动会话但已有工作区时 `M3View.Model` 也须来自真实 M1 草稿，成功输入不得被误清空。模型成功输入时不额外递增 `selectorRebuild` 做即时整卡重建；既有签名/周期刷新仍可能重建卡片但须保留焦点，跨 tick 可继续多键输入；仅真实 View 与输入不一致（拒绝/回滚/控制器清空模型等）才回同步并重建。成功路径、命令协议、权限/沙箱、冻结只读禁用与既有校验不变；不新增命令/回调/信号；后端接受后 canonicalize 不在本覆盖。
8. **工作包/审阅/合并/终验面签**：
   - 工作包：卡片栅格（≥1200 两列，窄屏一列）；标题/状态胶囊；目标摘要；Owns/AC/依赖以紧凑 tag 或计数呈现；主状态动作按钮在卡片底部；展开看详情。
   - 审阅：按包分组展示分片收齐/通过/失败、缺失项与 reviewer；不伪造覆盖统计。
   - 合并：待人工合并候选、已合并结果、冲突/needs-human 警示；确认表单放在清晰确认对话框/卡片内，不溢出底部。
   - 终验：verdict 摘要（overall、AC 覆盖、digest 短哈希、原因）；未开始/失败/通过各有清晰状态；不将“终验通过”写成产品门 PASS。
   - （C6 补充）终验页在既有总体结论/AC 名单/digest 卡之后，对 Engine 权威 `ValidateVerdict` 通过并持久化的逐条 AC 判定（AC、pass、evidence 原文）增加独立只读「逐条 AC 验收」卡：逐条 AC 标签、通过/未通过标签与 `证据：<原文>`；证据全文不截断、BreakAll 换行，卡片内限高滚动不横向溢出。仅当明细与总体结论/AC 名单/证据完全一致（正常 pass/fail、条目数与集合匹配、无重复/未知 AC、证据非空、pass 全通过/fail 至少一项未通过）时展示逐条标签；不一致、缺失或只有明细却无权威总体结论时 fail-closed，逐条卡只显示状态异常警示，不展示任何逐条判定/证据原文；主卡仍如实反映权威 Overall/原因，不因矛盾明细改写。无 items 的旧数据/投影不显示新卡，保持 C4 外观且不补造；沿用现有字段只读展示，不新增 Engine 命令、回调、门禁或状态机改动。

- （D1 补充）默认 M3 桌面采用群聊优先布局：左侧「项目」按既有工作区分组展示项目→会话（不新增 Project 后端实体）；右侧默认群聊，保留既有阶段条/签页/卡片/终验/详情与既有输入坞；新增只读「角色动态」逐角色展示真实最新一条群聊消息摘要，无记录显示暂无活动不推测运行态；气泡面向用户显示“角色名：成员短名”及真实可匹配的实例/模型标签，不直铺 run=/kind。顶栏「群聊/设置」：设置面板收纳本地只读引导、工作区打开/切换、完整规则选择器（C7 语义）与本机 Agent CLI；输入框上方固定「角色」坞显示真实角色名/成员数，角色按钮/管理角色进入角色面板，复用既有 RoleTeams 全部增删改查与成员/agent 配置。面板切换仅本地 UI 状态，不新增命令/回调/信号/权限/校验语义；旧布局在过渡期保留给既有测试，生产/公开入口/预览使用新布局。（R120 补充）顶栏「群聊/设置」按钮不得随 400ms 状态刷新重建，按下跨 tick 仍须触发面板切换；真实窗口验证仅覆盖 D1 smoke 时不得宣称完整真窗产品门。

### 4.3 角色团队与实例管理

- 角色团队以三张角色卡/行呈现：角色名、权限（只读/可写）徽标、来源（工作区/用户/默认）、成员数；成员以紧凑 chip 行显示 `实例 → 模型` 映射；操作“编辑角色 / 编辑成员 / 恢复默认”放行尾/更多菜单，保留现有动作能力。
- 编辑角色/成员使用右侧抽屉或模态表单：字段垂直标签、分组（身份/提示词/权限/输出 schema/实例与模型/高级设置）、校验错误内联；关闭/保存按钮固定底部；原长说明变 help 文本。
- Agent 实例清单改为独立面板/抽屉：表格式行（状态徽标、名称/厂商/驱动、版本、可用模型、路径（截断+复制）），顶部“扫描 / 手动添加路径”；仅展示真实可用性，不写虚假状态。当前“已登记N实例可用M”的注意文案缩为标题副文本 + tooltip。
- 实例/角色测试钩子与控制器动作保持现有行为；M1 入口/`NewWindowContent` 的旧工作台如仍在用，也统一套深色壳与令牌，不保留刺眼白底页面。

### 4.4 状态与反馈

- 统一 Alert/Banner：信息、成功、警告、危险四种样式，紧凑 36–48px；StopBanner/Notice 出现在顶部内容区，可关闭/不阻塞主操作。
- Toast/Inline 错误：表单错误就近显示；全局错误显示为顶部 banner 或抽屉内提示，保留真实错误文本与重试动作。
- 空态、加载态（扫描/运行/读取）与禁用态有专门视觉；骨架/进度条仅在真实进行中使用，不伪造进度百分比。
- LocalEngine 只读引导：改为空态卡片/醒目 but compact callout，显示启动命令（等宽、可复制），不要在多处重复同一段技术说明。

## 5. 数据与代码边界

- 不改 Engine 协议、命令、状态机、存储、workbench/Backend、CLI；不改本轮的 main=auto 语义。
- UI 控制器 `M3Controller`/`M1Controller` 的公开动作与业务数据来源不变；需要的新增仅是展示层派生字段（如阶段摘要/包计数/消息分组），尽量从现有 `M3View` 字段读取，不新增虚假数据。
- 主题：新建 `internal/ui/console_theme.go`（或等价命名），基于 `ant.Dark(ant.WithPrimary(...), ant.With... )` 定义深色调色板/字号/间距/圆角；在窗口启动与相关渲染入口统一 `ant.Apply`；弹层/抽屉跟随暗色。令牌集中定义，不在渲染函数中散落硬编码 #hex（组件专用样式走 helper）。
- 渲染拆分：把 `mygo.go` 的 M3 根渲染拆为职责明确的新文件（app_shell/sidebar、stage strip、session settings、chat、composer、cards、drawer、role team、inventory），避免继续膨胀单文件；旧渲染函数逐步替换，保留必要导出测试入口与 `RenderM3Desktop`/`RunM3DesktopApp` 签名兼容。
- 保留 `ui.DynamicOn` 签名、信号复用（prompt/role/model/work-merge/card/role signals）与 400ms ticker 不重建输入/按钮的既有修复；新布局不得引入控件焦点丢失。
- 测试：现有大量 UI 测试断言具体文案/节点行为。实现时先跑全量 `internal/ui` 与 `cmd/coagents` 相关测试，区分“展示文案断言”（随新设计更新并保留同等行为断言）与“业务不变量”；不得通过删断言/弱化行为来变绿。新增测试覆盖：深色主题应用、壳层与侧栏交互、阶段条只由真实字段派生、规则摘要/编辑打开保存、角色卡/实例面板、抽屉与 composer 布局在 1584×1067 与 1280×800 下不溢出/不出现单字竖排、空态/错误态。保留 MyGo Tester 行为。
- 视觉验证：用 MyGo Tester 或构建后的真实窗口截图检查关键状态（草稿、运行中、待人工合并、终审通过、needs-human、角色/实例编辑）。本机 CUA/产品门仍按环境限制如实报告；不得用本地截图冒充 `m3.real-window` 产品门 PASS。

## 6. 实施切分（实现计划阶段展开为任务与验证命令）

- **切片 A：主题与壳层** — 深色令牌 + 顶栏/左侧栏/工作区与会话列表/工作台头部；先应用到 M3，再覆盖 M1 入口；保持既有业务动作与测试可通过。
- **切片 B：M3 运行页** — 阶段条、页面签（对话/工作包/审阅/合并/终验）、规则抽屉、角色团队卡、Agent 实例面板、消息/卡片/终验重排、详情抽屉与 composer。
- **切片 C：打磨与验证** — 空/错/加载态、键盘/焦点、响应式 1280/1584、视觉截图与测试更新；文档/证据/审核按仓库流程完成。

每个切片独立验证、独立审核、提交；A 完成后即可看到完整深色壳与首屏改善，B 完成形成专业运行控制台，C 收口。

## 7. 验收标准

1. 主窗口（1584×1067 与 1280×800）第一屏呈现：深色统一视觉、清晰顶栏与侧栏、当前运行/会话状态、核心操作；没有调试长文挤占、没有中文单字竖排、无按钮/标签重叠或被底部输入区遮挡。
2. 业务能力零回退：打开工作区/选择文件夹、草稿与冻结会话、角色/模型/实例/合并选择、角色成员编辑/恢复默认、提交/取消/完成运行、工作包/审阅/合并/终验/人工动作、消息/详情/复制/停止等既有动作全部仍可用，行为与权限规则不变。
3. 视觉系统成为唯一来源：颜色/圆角/间距/状态组件集中定义；旧白底页面不再出现在主流程。
4. 测试与验证：相关 UI 全包、根 cmd 测试、构建/vet/gofmt/diffcheck 通过；新增设计/行为测试通过；关键状态截图检查完成并附证据；未跑项/真窗阻塞如实标注。
5. 体验指标（目标）：首屏可见主操作且无需横向/纵向寻找；技术说明不再占据主页面正文高度 > 一行/一处；状态颜色与文字一致；键盘可达主要路径。

## 8. 明确不做 / 风险

- 不做 WebView/网页重写，不换 UI 框架；不引入云端/登录/主题商店等非目标功能。
- 不改引擎状态机、合并门禁、审批/权限或测试协议；不自动重跑真窗/CUA 产品门。
- 风险：现有 UI 测试数量大且与文案耦合；通过“视觉层可改、业务不变量与可达性不改”的逐项迁移控制。旧渲染单文件大，拆文件时保持函数行为不变，避免一次引入行为改动。
- 风险：MyGo 保留模式（视图只构建一次）下重主题/重布局需遵守 `DynamicOn`/信号复用，避免重新引入周期重建控件或输入失焦问题。

## 9. 启动后端补充（Round 121）

- M3 默认启动使用真实 Engine 后端（`-backend engine`，可配置角色/成员并运行真实协同）；`-backend local` 仅为显式 opt-in 的旧 M1/只读预览，不支持配置角色成员，不再默认进入。
- `-m1` 仅支持 `-backend local`，必须同时显式指定；默认 `engine` 仅提供 M3。
- 默认 Engine 启动必须 fail-closed：无可用校准驱动时 exit 1 并给出发现/校准提示，不得静默回退 local 或打开只读窗口。local 只读引导仅对显式 local 窗口显示（保持 R56）；显式 local 的成员编辑仍不开放，不伪造入口。

## 10. 角色成员编辑补充（Round 122）

- 添加成员/新建自定义角色时，成员 ID 可留空：保存时对 `localId` 为空或仅空白的成员自动生成唯一 `memberN`（从 `member1` 起取最小可用值，大小写不敏感避开已有 ID），用户填写的非空 ID 原样保留并继续由后端校验；界面须提示「可留空，保存时自动生成」。自动补全只作用于本次保存命令草稿，不改后端校验、角色模板格式、实例/模型/保存范围或工作流语义。
- 后续未实现（见 Round122 计划 backlog）：自定义角色参与自动派发/审阅/终验的角色能力语义、新建表单动作首屏可见/粘性操作区、内置「编辑成员」与自定义「编辑角色」操作命名统一、保存范围默认值说明、按成员的角色动态与用户化错误文案。不得把 backlog 当已完成。

## 11. 角色长表单首屏主操作（Round 123）

- 新建自定义角色、编辑自定义角色、编辑内置角色三类长表单，在标题/说明之后、字段之前显示「保存范围 + 保存/取消」首屏主操作条；保存/取消在表单底部保留同一动作（新建/自定义底部另有添加成员）；成员短表单保持原底部布局。顶部与底部同名按钮为同一回调、同一文案，不新增命令/字段/草稿或后端语义。
- 保存范围在长表单顶部可见可操作（Custom 只读展示当前 scope）；默认保存范围语义不变（新建仍默认 user，可切 workspace）。本轮只解决首屏可见/可达，不改默认值、操作命名或后端校验。
- 未修 backlog（见 Round123 计划）：从底部角色坞打开位于列表下方的角色编辑时自动滚动定位（本轮真窗发现首屏看不到编辑表单）；内置「编辑成员」与自定义「编辑角色」命名统一；默认范围选择偏好；自定义角色参与自动派发/审阅/终验；默认 Engine/新 UI 下真实多 agent 验证。不得把 backlog 当已完成。

## 12. 角色编辑自动滚动定位（Round 124）

- 从底部角色坞、角色动态卡片「管理角色 · <角色>」或角色行「编辑角色/编辑成员/编辑内置角色」打开编辑时，对应编辑卡挂载后自动滚入角色面板滚动区顶部（`ScrollIntoView(Align Start)`），让首屏直接看到编辑标题与主操作条；每次点击只消费一次，后续重渲染/编辑不反复拉回顶部；无编辑态时清除挂起。仅 UI 滚动定位，不改后端/Engine/命令/草稿/角色数据/文案/默认范围/权限。
- 仍未修 backlog（见 Round124 计划）：操作命名/信息架构统一、默认范围偏好、按成员动态、用户化错误文案、新建表单“添加成员”仍在首屏下方；自定义角色参与自动工作流能力语义；默认 Engine/新 UI 下真实多 agent 验证。不得把 backlog 当已完成。

## 13. 同一角色多个 agent 的真实多成员 E2E（Round 125）

- 验证范围：不做新功能/UI 改码，使用当前 HEAD 构建的真实 `coagents-cli run`（Engine/DSH 原生驱动）在干净仓库上验证一个角色配置多个成员时的真实分派与协作：`coder` 2 成员分别承担 WP-1 `wordstats`/WP-2 `jsontool` 两个独立无依赖工作包，`reviewer` 2 成员分别审阅一个分片，全部发布后自动 analyst 终验（新会话）并 main=auto 合回。不得用 fake/手写 state/人工 merge 代替真实运行。
- 本轮真实结果与限制：CLI exit0，`state=finished steps=6`，约 22m47s，17/17 AC 通过，main `62a772d` 仅新增 6 个 owns 文件 +814/-0；两个 coder 成员各自在独立 worktree 完成 owns 改动（DSH 沙箱不能写 linked-worktree git 元数据，coder 报告 `git add/commit` exit128；由 Engine 自动提交），两个独立提交均成功合并；但本次写包是**顺序执行**（两步骤同 CreatedAt，WP-2 在 WP-1 完成后 6.478s 才实际启动；推断为 queued/等待，无即时快照），不是并行编码；两个 reviewer 审阅**真实并发**（重叠 180.566s），但均在两个 coder 完成后才启动；不宣称流水线化或并行写包。此为 CLI/Engine 路径，不等同 M3 真窗/完整产品门。
- 仍未完成（不得冒充已解）：自定义角色参与自动派发/审阅/终验的能力语义（本轮仅验证内置 coder/reviewer 多成员）；多 coder 写包并行的必要性/可行性需先查顺序执行原因再设计验证；默认 Engine/新 UI 真窗多成员真实协作与既有角色 UX backlog。交付内两条非阻塞 minor：WP-1 README L90 失败示例触发方式不严谨（reviewer.dsh 已报）；独立审核补记 WP-2 `jsontool/README.md` L30/L37 把写 stdout 失败也承诺 stdout 空，而 `main.go` L50 可直接 Write 部分写出，原 reviewer.reviewer2 `issues=[]` 漏报——验收矩阵未覆盖 stdout 写失败，不能宣称该项通过，不改写交付。另外发现顶层 `coagents-cli -help`（不是只印 flag 帮助的 `run -help`）的 run 条目仍写“写角色/工作包/写计划尚未接线”，与本轮 `-work auto` 成功不符，疑似陈旧帮助文案待后续核对修正。完整证据/审核/交付见 `round125-multicoder-e2e` 证据目录与 Round125 计划。

## 14. 角色坞重击同一已打开角色即时回滚编辑卡顶部（Round 126）

- 当角色编辑卡已打开且用户已滚动离开顶部时，再次点击同一个角色坞按钮（或其它角色编辑入口）应立即使该编辑卡通过既有 `ScrollIntoView(Align Start)` 回到角色面板滚动区顶部；不能因为 View.RoleEdit 值未变/角色区签名未变而不重渲染、等到下一次草稿修改才滚动。实现仅新增 UI-only 响应式滚动请求代次（`*ui.Signal[uint64]`）纳入角色区 DynamicOn key，点击递增，编辑卡仍仅一次性消费挂起并滚动；tick 时 key 稳定不重建。不改后端/Engine/命令/草稿/角色数据/权限/默认范围/文案；不改变重复点击仍重新打开草稿的既有行为。
- 验证要求：需有旧代码可复现的红测（no-bump、仅推进渲染帧重击后标题仍停在滚动后位置）与新代码绿测；真实窗口在受控副本验证首次打开→滚下→重击同一角色坞→编辑卡回到顶部且角色文件不变/零保存零命令；审核需确认响应式 Signal 被 DynamicOn 依赖、无 tick 循环重建/切角色误消费。只宣称上述范围，不把真窗打开/滚动验证当完整 m3.real-window 产品门；未保存/发送/模型运行。
- 未修 backlog（见 Round126 计划）：自定义角色参与自动工作流能力语义；一角色多 coder 写包并行调度；真窗真实多成员协作；其它角色 UX（命名/默认范围/按成员动态/用户化错误/“添加成员”首屏等）；重复点击重置未保存草稿的既有行为（dirty 提示/只重滚不重开为后续产品决策）；顶层 `coagents-cli -help` 陈旧帮助文案。不得把 backlog 当已完成。

## 15. 角色成员区前置与「添加成员」首屏可达（Round 127）

- 新建/编辑自定义角色表单中，成员区（标题「成员（N）」+「添加成员」+成员行）排在高级字段（输出 Schema/审批策略/owns）之前；编辑内置角色成员短表单在说明后显示成员区；「添加成员」位于成员区标题行（成员列表之前）而非表单底部，底部不再重复；BuiltinTemplate 仍不显示成员区/添加/移除。只改 UI 呈现，不改 controller/命令/草稿/后端/权限/文案语义；顶部保存范围/保存取消条、R124/R126 滚动定位保持。
- 验证要求：1584×1067 下三类表单标题与「添加成员」首屏位于发送 footer 上；custom/create 加验成员区在 Schema 前、保存范围在 Add 前；直接点 Add 后草稿多一行且零命令；旧代码红测应捕获多成员自定义角色 Add 首屏不可达（Y>footer）与新建表单成员区在高级字段后。真实窗口需在受控副本确认 3 成员内置 coder 成员标题行 Add 首屏可见、自定义角色首屏先见成员区不再先显示 Schema/approval/owns；未保存/未发送/未跑模型。
- 未修 backlog/边界（见 Round127 计划）：自定义角色自动工作流；一角色多 coder 写包并行调度；真窗真实多成员协作；角色 UX（命名/默认范围/按成员动态/用户化错误、**1024×768 新建表单 Add 被底部角色坞遮挡**，本轮仅保证 1584；测试可加严：Add 在首行 localId 前/唯一/点击后标题计数更新；标题行提示与下方说明略重复；重击 dirty 重置既有行为）；顶层 `coagents-cli -help` 陈旧文案。不得把 backlog 当已完成。

## 16. 1024×768 新建角色「添加成员」首屏可达（Round 128）

- 关闭 Round127 O1：1024×768 新建自定义角色时，成员标题行「添加成员」不得被底部角色坞压住，须完整位于角色坞/发送区上方且首屏直接可点。本轮仅把 Create/Custom 的 Prompt 文本域由 4 行调整为 3 行（仍可滚动输入/完整保存，不重复添加按钮、不改 BuiltinTemplate 4 行、不改其它字段/成员 helper/回调/文案语义）；新 1024 Tester 断言 Add 完整位于管理角色与发送区上方、直接点击后草稿 1→2 行、零命令。不宣称真窗验证或其它窄尺寸全通过。
- 验证要求：旧 HEAD 36dd747 + 最终测试 overlay 红测应 FAIL（Add Y=596.90753 底 614.065 > 管理角色 Y=605.9871）；新代码 PASS；Round123/124/126/127/128 回归与全量 internal/ui、cmd 两包通过；本轮无真窗 CUA（仅 Tester offscreen）。
- 未修 backlog（见 Round128 计划）：自定义角色自动工作流；一角色多 coder 写包并行调度；真窗真实多成员协作；角色 UX 的 O2 测试加严（Add 在首行 localId 前/唯一/点击后标题计数更新）、O3 文案、命名/默认范围/按成员动态/用户化错误、重击 dirty 提示/仅滚不重开；1024 编辑自定义/内置与本轮未做新真窗；顶层 CLI 帮助陈旧文案、交付包 minor 保持。不得把 backlog 当已完成。

## 17. 角色未保存草稿保护 + 持久草稿状态提示（Round 129）

- 同一角色已有未保存（Dirty）草稿时，再次从角色坞/「编辑成员」/「编辑角色」打开不得静默重建覆盖：同视图保留草稿供外层重滚；内置模板编辑器↔成员编辑器切换时保留原草稿并提示先保存/取消（零命令）。Close/取消仍是显式丢弃；干净草稿/Create/不同角色/无效角色按既有路径；成功保存/删除/恢复默认/切会话清理不变；不改保存命令编码/后端/权限。
- 编辑卡顶部常驻草稿状态行：干净 Tag「草稿未改动」+说明；Dirty Tag「未保存修改」+「保存或取消前不会写入角色模板；再次打开同一角色会保留当前草稿。」。状态行必须始终同结构渲染（只换标签/文案），不得在首键后才插入兄弟节点导致逐键输入丢焦点或布局跳动。
- 保护范围仅同角色重开与内置两视图切换；不同角色/新建/恢复默认仍按既有路径替换/丢弃；保存失败后重击保留草稿但清旧失败 Notice（需重新保存查看）。不宣称全局脏草稿拦截或确认弹窗。
- 验证要求：旧 HEAD `8c991fe`+最终新测 overlay 红测应同时暴露缺未保存提示、重击后名称/成员行被重置、模式切换覆盖；新码 Tester 验证重击后标题重滚首屏、草稿保留/Dirty、提示可见、零命令；模式切换保留并 Notice/Close 重置；全量 UI（含 P49/P50 逐键）、R124/126/127/128、cmd 两包、build/vet/gofmt/diffcheck 通过。
- 未修 backlog（见 Round129 计划）：自定义角色自动工作流；一角色多 coder 写包并行调度；真窗真实多成员协作；角色 UX 其它项（O2/O3/命名/默认范围/按成员动态/用户化错误）、全局脏草稿确认/跨角色保护、其它窄尺寸/Notice 极长；顶部 CLI 陈旧文案与交付 minor；不得把 backlog 当已完成。

## 18. 全局未保存角色草稿保护 + 拦下后回到原编辑器 + 孤儿脏草稿（Round 130）

- 已有 Dirty 角色草稿时：不同角色/新建/内置模板其它入口不再重建覆盖；同视图重开静默保留供重滚；内置模板↔成员视图切换保留并原 Notice。恢复默认若会清掉脏草稿（同角色草稿、或可能占用目标 ID 的新建草稿）拦下保留+Notice 零命令；其它角色脏草稿不影响恢复该内置默认并应保留。新建重击对 Dirty Create 也保留并 Notice，不再重置。删除自定义角色仍两阶段显式确认（不纳入拦截）；切会话/NewSession/OpenWorkspace 既有清草稿语义不变；无全局模态确认弹窗。
- 被拦下的角色入口（角色坞/角色动态/角色行/新建/恢复）应把重滚目标改为仍打开的原脏角色编辑卡（新建草稿固定卡顶）；角色坞闭包必须点击时读最新快照，不能用草稿变脏前的旧 v。孤儿脏草稿（所属角色已不在投影）必须在角色团队卡顶部保留编辑卡 +「角色已不存在」说明，可查看/复制/取消后脱困；保存仍由后端校验拒绝；匹配行/空列表不得重复或丢失卡片。
- 边界：外部目标 Error/消失先于 Dirty 守卫走错误分支（草稿保留零命令、Notice 为目标错误、不清 roleDelete）；行/新建/恢复闭包使用当前渲染 v，极端无刷新点击旧滚动目标；保存失败重击保留草稿清旧失败 Notice。不得宣称全局任何情况都不丢稿或保存前自动合并外部变化。
- 验证要求：旧 HEAD `7e65654`+最终新测 overlay 应捕获跨角色/新建/恢复默认覆盖、Tester 切走/无编辑卡、孤儿无 Alert/编辑卡；新码 controller 与 Tester（含孤儿）通过；全量 UI（含 P49/P50）、R124/126/127/128/129、cmd 两包、build/vet/gofmt/diffcheck 通过。本轮仅 Tester offscreen。
- 未修 backlog（见 Round130 计划）：自动工作流/一角色多 coder 写包并行/真窗真实多成员；角色 UX 其它项（O2/O3/命名/默认范围/按成员动态/用户化错误）、无真窗/其它窄尺寸/Notice 极长；顶部 CLI 陈旧文案与交付 minor；不得当已完成。

## 19. 未保存角色草稿保护收尾：Dirty 优先于失效目标 + 实时滚动目标（Round 131）

- 脏草稿守卫必须先于目标存在/模板 Error/能力/可恢复性校验：点已失效、加载失败或无法编辑的目标时，仍优先说明未保存草稿已保留、清掉旧待确认删除与旧提示、零命令，而不是只报目标错误；同角色同视图静默保留、跨视图/跨角色/新建/脏 Create 给对应 Notice。scope 参数非法仍在 Restore 最前校验；其它角色脏草稿不阻止恢复该内置默认，仍按目标真实状态校验并保留该草稿。Clean/保存/删除两阶段/会话切换/Close 不变。
- 角色行/新建/恢复/角色动态/角色坞入口点击时通过根布局最新视图读取器计算有效重滚目标，不得依赖渲染闭包捕获的旧一帧草稿状态；未接线单元调用回退 requested。守卫与草稿赋值仍分两次取锁的理论并发间隙（UI 单线程）属已知观察项。
- 测试捕获力须如实：旧 HEAD overlay 对 stale「新建」与脏目标优先级有效；stale 角色行与 restore 子测旧 HEAD PASS，不能单独防该入口接线回归/证明优先级；reviewer 探针验证新码同角色目标消失、脏 Create+restore 等情形，可选补强。
- 真实窗口：本轮尝试受 CUA 句柄锁/新文件名未获批准限制未完成，不把尝试截图计为 Round128–131 真窗验收；1024×768 新建布局及真实桌面脏草稿状态/拦截/孤儿/重滚/Notice 仍待验证。其余 backlog 同 Round130（自动流/并行调度/真窗真实多成员/O2/O3/命名/默认范围/按成员动态/用户化错误/CLI 陈旧文案/交付 minor）保持；不得当已完成。

## 20. 角色动态按成员展示真实最新活动（Round 132）

- 多成员角色（无模板加载错误且成员数 >1）在群聊「角色动态」中按成员顺序逐行展示 `短标签：各自最新一条真实群聊消息`；无记录成员显示「暂无活动记录」；角色级/已不在当前成员列表/旧作者的消息只单列为「其它活动：…」（取最新一条）。成员归属只接受 Author 精确等于 MemberID（trim），跳过 user/system；其它成员/其它角色消息不得计入。短标签优先 LocalID，缺失时 MemberID 点后段/完整 ID/未命名成员。摘要沿用 Summary→BodyText→Body→（无正文），截断 42。不推测运行状态，不推断实例/模型。
- 单成员角色（或 0 成员）保持既有「最新：…」角色级口径；模板加载失败行仍只显示真实错误，不显示逐成员行。角色动态卡片顶部对齐；管理角色入口和真实 ID 语义不变。只改 UI 只读呈现/派生 helper，不改投影/命令/后端/权限/草稿。
- 已知边界：畸形旧数据 Author 与 Role 冲突时 member 归属只按 Author（真实引擎 Role 由 Author 派生，当前不可达）；渲染签名未含 LocalID（依赖 MemberID=role.localID 当前不变量）；长摘要/多成员会折行增高卡片并挤压首屏聊天（可滚动，后续可折叠/限制行数）；单成员旧口径保留（已移除成员仍可显示最新）；零成员非错误/仅角色级作其它活动/摘要回退截断/Author-Role 冲突未入测试。
- 验证要求：旧 HEAD `4c0e50b`+新测 overlay 主测应 FAIL（旧只有角色级最新），Error 回归测试旧/新均 PASS；新码 Tester 1584 验证逐成员、无记录、其它活动、不串成员/角色/用户系统、管理入口；全量 UI/GroupLayout/R124–131/P49/P50/cmd 两包/build/vet/gofmt/diffcheck 通过。本轮仅 Tester offscreen，无真窗验收。
- 未修 backlog（见 Round132 计划）：自动工作流/一角色多 coder 写包并行/真窗真实多成员；角色 UX 其它项（O2/O3/命名/默认范围/按成员动态更多交互/用户化错误）；角色动态折叠/限行等可选优化；CLI 陈旧文案/交付 minor；不得当已完成。

## 21. 角色动态按成员展示的稳健性收尾 + 成员区提示去重（Round 133）

- Round132 可选 Obs ①/② 收尾：成员最新活动归属须同时满足「消息属于该角色（Role 空时取 Author 点前段）」与「Author trim 精确等于成员 MemberID」，畸形的 Author/Role 冲突消息不再进入成员行（其它活动 helper 已先判角色，亦不进入该角色其它活动）；单成员角色级「最新」仍按真实 Role 口径，可能显示该冲突消息。`m3GroupChatRenderSignature` 成员指纹纳入 LocalID（LocalID/MemberID/AgentID/Model），仅 LocalID 变化也刷新角色动态短标签（MemberID 仍用于消息归属）；真实 Compile 通常两者同改，本项属签名完备性加固。
- O3 文案：成员区标题行改为「可添加多个成员/实例；每行可选实例与模型」，保留下方「成员 ID 可留空，保存时会自动生成（如 member1）；也可按需改成易读的短 ID。」；两处不再重复同一句，旧断言不动；成员行/回调/其它行为不变。
- 测试覆盖：旧 HEAD `5c0ee71`+新测 overlay 三条应全 FAIL（冲突误显、LocalID 签名不变、旧标题命中）；新码 coder c1/c2 冲突负例、reviewer 最新正常、仅 LocalID 变更签名/标签刷新、MemberID 归属不变、新建表单新标题与旧重复标题移除、零命令；全量 UI/GroupLayout/R124–132/P49/P50/cmd 通过。未覆盖 Role 空合法消息与冲突消息作其它活动负例（静态核对）；保留不折叠/限行/零成员等可选 backlog；本轮仅 Tester offscreen，无真窗；自动工作流/写包并行/真窗真实多成员/命名/默认范围/用户化错误/CLI 陈旧文案/交付 minor 保持；未跑全仓/engine/workbench 全包/race/三端/完整产品门；Goal active 不完成。

## 22. 角色成员「陈旧实例值」可见并提示真实状态（Round 134）

- **范围/轮次**：新 Goal Round13/256；起点 HEAD `5a8d234`（Round133 本地提交，origin `5c0ee71`，ahead 1；本轮补推仍失败）。仅 UI 呈现/只读派生，不改投影/命令/后端/权限/保存语义。
- **实现**：`internal/ui/m3_role_team_render.go` 43202B 944 行 `03B7F9E8…`：`m3RoleMemberInstanceOptions(instances,current)` 保留 available 选项（Label/顺序不变），仅当 current 非空且不在可用列表时末尾追加 `current（当前值 · status：reason）` 或 `current（当前值 · 未登记）`（Value=current；当前空/可用原样）；`m3RoleMemberInstanceIssue` 返回空/「未在本机登记」/「不可用（status：reason）」；`renderM3RoleMembers` 逐行使用（Create/Custom 仍加 `成员N · ` 前缀），issue 非空显示 `#N localID：当前实例 <agent> <issue>；保存前请改选可用实例。`（localID 空白只 `#N`；可用或 agent 空不警告）；0 available 仍不渲染 Select（保留聚合原因/「无可用实例」），逐行警告仍显示当前实例。不静默改值，是否可保存仍由后端同源预检裁决。
- **测试/验证**：新 `internal/ui/m3_role_stale_instance_ux_test.go` 7695B 174 行 `7D54D918…`（不引用新 helper，旧 HEAD 可编译）三项：自定义 security 陈旧 dsh-broken/未登记 ghost→精确警告/closed Select 当前值、不伪装可用标签、展开仍列 available、改选 dsh-a 只改 member0/警告与 fallback 消失/第 2 行仍在/零命令；内置 analyst dsh-pending 短表单同验；可用配置无陈旧标记（旧码也 PASS 护栏）。旧 HEAD `5a8d234`+新测 overlay：前两条 FAIL、护栏 PASS（red 6758B `1CFBD0F8…`）；最终 validation 14503B `B27907E9…`（wall123.23s）：gofmt/build/vet/diffcheck 全 0，targeted 3 PASS ok1.388s，Round133–124/GroupLayout 12/MEMBER_ID_UX/P49-P50/全量 UI ok30.923s/cmd 两包 PASS。仅 Tester offscreen，无真窗。
- **审核/边界**：reviewer-r134 通过（0B/0M/无必须修）；独立 targeted 3/3（`-count=5` PASS）、全量 UI PASS 80.869s、旧 HEAD overlay 前两条 FAIL/护栏 PASS、0 available 探针（警告仍显示、不渲染 Select）；可选 Minor①死断言已修（仅测试加强），Delta 复核通过、生产 diff 未变。保留可选：0 available 测试固化、Create 空 agent/空 reason/空白 localID、fallback 不禁用（同值点击无 OnChange/Dirty/命令，模型同口径）、异常重复 ID/空 Status 投影。只解决可见性/提示：不放宽后端保存（不可用/未登记仍拒绝）；0 available 仍需先去设置扫描/校准；更广义错误文案与角色 UX 其它 backlog、自动工作流/写包并行/真窗真实多成员/CLI 陈旧文案/交付 minor 保持；未跑全仓/engine/workbench 全包/race/三端/完整产品门；`AGENTS.md` 未纳入；Goal active 不 complete。docs：plan `2027-01-02-role-member-stale-instance-ux.md`、design §146、HANDOFF §15.127、m3 Round134、spec §22；提交/push/证据终稿见 summary/observation。

## 23. 内置角色「恢复默认」行内二次确认（Round 135）

- **范围/轮次**：新 Goal Round14/256；起点 HEAD=origin `0a9cce0`（Round134 已推送 0/0）。仅 UI 交互安全，不改后端/命令字段/保存语义/controller 直接 `RestoreRoleDefault` 行为。问题：内置角色「恢复默认」首击即发 `restore-role-default`，误点删除生效层覆盖；后端 effective 只删工作区覆盖优先、否则用户覆盖，删后按 workspace>user>builtin 回落（可能露出用户覆盖）；确认须如实说明。
- **实现**：`internal/ui/m3_role_team_render.go` 49239B 1067 行 `3579EA8F…`：`m3RoleTeamSignals` 新增 UI-only pendingRestoreRole/Source/Workspace 与 refresh/clearRestoreConfirm/latestView；`m3RoleRestoreDirtyBlocked(edit,roleID)` 镜像 controller 脏稿口径（仅 Create/同角色 Dirty 阻止；其它角色脏稿不阻止）。「恢复默认」pending 时隐藏原按钮；首击 latestView→脏阻断时走既有 requestScroll+RestoreRoleDefault 让 controller 拦截（零命令无确认），否则记录上下文+refresh（首击永远零命令）。`renderM3RoleRestoreConfirm` 展示待恢复角色/ID、当前生效层、当前工作区、分层与回落说明、确认恢复默认（Danger）/取消；确认取 latestView，仅 Create/同角色脏稿交拦截，复核角色存在/canRestore/Source/Workspace 一致才清 pending→既有 RestoreRoleDefault(roleID,"")→refresh，不符静默清除零命令；取消零命令。renderM3RoleTeams 顶部仅上下文校验（不再 RoleEdit blanket clear）；编辑入口动作（新建/自定义编辑/内置模板/成员编辑/openRoles/角色坞）清 pending。`internal/ui/m3_group_layout.go` 38718B 966 行 `CF2C43CD…`：openRoles/角色坞清 pending。
- **测试/验证**：新 `internal/ui/m3_role_restore_confirm_test.go` 15142B 338 行 `6D19E8FB…`（不引用新生产 helper，旧 HEAD 可编译；1584 production Tester）6 测试：TwoStepTester、DirtyClickGuardsViaLatestView、WorkspaceLayerAndStaleContextCleared、OtherRoleDirtyStillConfirmsFirst（Blocker 回归）、PreopenedCleanEditorNotSwallowed（Major 回归）、ConfirmDirtySameRoleBlocked；既有 `m3_builtin_role_edit_tester_test.go` 12289B 267 行 `ABC240E7…` 仅 P47 恢复段更新为两段确认。旧 HEAD `0a9cce0`+新测 overlay：5 FAIL/1 PASS（red 4376B `D1C64F93…`）；最终 validation 16195B `C68EB12A…`（wall247.95s）：gofmt/build/vet/diffcheck 全 0，targeted 7 PASS ok1.182s，Round134–124/GroupLayout 12/MEMBER_ID_UX/P49-P50/全量 UI ok34.209s/cmd 两包 PASS。仅 Tester offscreen，无真窗。
- **审核/边界**：reviewer-r135 **首轮不通过**（1 Blocker：其它角色脏稿时首击 coder 恢复默认被误转交 controller 直接发命令；1 Major：预开干净编辑器后待确认被顶部 blanket clear 吞掉）；主控修复+3 回归后 **Delta 复核通过：原 blocker/major 全关闭，无新 blocker/major**；审核员 7/7 PASS（1.038s）、旧 HEAD overlay 5 FAIL/1 PASS 一致、gofmt clean。保留可选 Minor：confirm 先清后发失败需重新两步；未断言末句/首工作区回退/失败重试/多角色替换；未加“待确认时点编辑入口即取消”直接 UI 回归（6 入口已清）；builtin/Error/LocalEngine 无按钮。controller 直接 RestoreRoleDefault 仍即时发送（既有 API）；待确认上下文变化静默清除零命令；pending UI-only，根重建/切会话清 signals；本轮无真窗/1024 新建/其它窄尺寸；未跑全仓/engine/workbench 全包/race/三端/完整产品门；`AGENTS.md` 未纳入；Goal active 不 complete；其它 backlog 保持。docs：plan `2027-01-02-role-restore-default-confirm.md`、design §147、HANDOFF §15.128、m3 Round135、spec §23，并同步 Round134 plan/m3 推送结果；提交/push/证据终稿见 summary/observation。

## 24. 多成员角色「角色动态」折叠/展开（Round 136）

- **范围/轮次**：新 Goal Round15/256；起点 HEAD=origin `a827f66`（Round135 已推送 0/0）。仅 UI 本地展示状态，不改只读派生/投影/命令/草稿/保存/旧测试；默认展开呈现不变，主动收起才腾首屏。Round132 长期 Obs（长摘要/成员多增高卡片挤压首屏）的呈现/首屏部分。
- **实现**：`internal/ui/m3_group_layout.go` 41221B 1014 行 `300CCE72…`：新 UI-only `m3RoleActivitySignals{collapsed map[string]bool; epoch *ui.Signal[uint64]}`、`newM3RoleActivitySignals()`、`toggle(roleID)`；根创建 actSigs 传入 chat workspace/content/activity（后三者加参数仅内部调用）；聊天 DynamicOn key 加 `actSigs.epoch.Get()` 立即重绘。`renderM3GroupRoleActivity`：`canCollapse := Error trim 空 && len(Members)>1`；`collapsed := canCollapse && actSigs.collapsed[ID]`；卡头后仅在 canCollapse 时显示「收起成员」/「展开成员」（ButtonText/Small、`ant.AriaLabel(label+"："+name)`、OnClick toggle）；展开时逐成员行/其它活动原样；收起时不渲染明细，改单行「已收起 N 个成员动态：展开可查看各自最新与其它活动（如有）。」，保留角色名/成员数或加载失败/停用标签/管理角色入口；单成员仍「最新：…」；Error 无折叠；0 成员无折叠。生命周期：UI-only 不持久化/不随投影刷新重建；根存活期间（切会话/面板往返/rev tick）按 roleID 保持，仅根重建复原展开；单成员/Error 隐藏控件但保留标记，恢复多成员继续生效。收起不改派生/命令。
- **测试/验证**：新 `internal/ui/m3_role_activity_collapse_test.go` 7403B 175 行 `CF77F3E0…`（不引用新 helper，旧 HEAD 可编译；production Tester）：ToggleTester 1584、FreesChatHeightAt1024（1024×768 点收起后群聊消息流 Y 上移≥4px、摘要/展开首屏可见、管理入口在）、NoCollapseToggleForSingleOrErrorRoles（Error Members=2 无折叠；单成员/错误既有口径；旧码护栏）。旧 HEAD `a827f66`+新测 overlay：前两条 FAIL、护栏 PASS（red 6754B `94F691D1…`）；最终 validation 16426B `8FAF727C…`（wall284.3s）：gofmt/build/vet/diffcheck 全 0，targeted 3 PASS ok2.471s，Round135–124/GroupLayout 12/MEMBER_ID_UX/P49-P50/全量 UI ok40.068s/cmd 两包 PASS。minor 前 validation 16319B `69876B88…` wall311.59s 全 PASS。仅 Tester offscreen 1584/1024，无真窗。
- **审核/边界**：reviewer-r136 **通过；无 blocker / major**；独立 targeted 3/3 PASS（ok0.727s）、全量 UI PASS（ok115.961s/wall128.4s）、旧 HEAD overlay 前两条 FAIL/护栏 PASS、gofmt/diffcheck 干净、指纹一致、临时树清理。Minor（非阻塞，二选一）：注释「切会话复原」与实际不符（审核员实测 s1 收起→SelectSession s2 仍保持，切回/tick/面板往返保持、0 命令）；主控选注释/文档纠偏（保留按 roleID 偏好式保持，仅根重建复原）；可选 AriaLabel 建议采纳。Delta：**仍通过，无新 blocker/major**；审核员复跑 targeted 3/3 PASS（ok1.033s）、gofmt 干净、测试文件未变。保留可选/未加测试：多角色独立折叠、跨 tick/数据变化、键盘自动化（审核员手工 Tab/Enter 可操作焦点跟随）、1024 首屏 Bounds 断言（审核员实测摘要 y275–312.7/展开钮 250.6–268.6/管理钮 316.7–334.9 可见，消息流 Y 1024 441.0→368.4、1584 422.1→330.7）、toggle 后消息流滚动位置保持未实测、停用+超长名换行审核员无遮挡。默认展开不改变首屏高度，仅主动收起腾空间；收起隐藏明细但摘要明示、不删除/不停止任务；不限制展开态行数/折行；不持久化折叠偏好。其它 backlog（命名/默认范围/更多按成员动态交互/更广义错误文案/自动工作流/自定义角色参与/写包并行/真窗真实多成员/CLI 陈旧文案/交付 minor）保持；本轮无真窗/1024 新建/640 等窄尺寸；未跑全仓/engine/workbench 全包/race/三端/完整产品门；`AGENTS.md` 未纳入；Goal active 不 complete。docs：plan `2027-01-02-role-activity-collapse.md`、design §148、HANDOFF §15.129、m3 Round136、spec §24；提交/push/证据终稿见 summary/observation。

## 25. 脏草稿「取消」二次确认（Round 137）

- **范围/轮次**：新 Goal Round16/256；起点 HEAD=origin `fc046a9`（Round136 已推送 0/0）。仅 UI 交互安全，不改 controller.CloseRoleEditor/后端/命令/派生/保存语义。问题：编辑卡显示「未保存修改」时点「取消」仍一键丢弃草稿；本轮先确认再放弃，干净草稿仍一键。
- **实现**：`internal/ui/m3_role_team_render.go` 53202B 1153 行 `4630E340…`：`m3RoleTeamSignals` 新增 UI-only `pendingDiscardKey`/`clearDiscardConfirm()`；`m3RoleEditDiscardKey(edit)`：nil→""、**Create→"create"**、非 Create 空 RoleID→""、否则 `role:<ID>`；RoleEdit==nil 清 pending。`renderM3RoleCommitButtons(v,edit,actions,sigs)`：pending 非空匹配当前 editKey 且 Dirty→不渲染保存/取消（长表单顶底两组均隐藏）；取消取 latestView：干净/空→清 pending+CloseRoleEditor 一键；最新脏→记录 key+refresh 零命令。新 `renderM3RoleDiscardConfirm`：「放弃未保存修改？」+说明「取消后将丢弃当前角色草稿（尚未写入模板，丢弃后不可恢复）。如仍需保留修改，请点「继续编辑」。」+「确认放弃并取消」（Danger）/「继续编辑」；确认记 editKey→清 pending→latestView 仅同 key 仍 Dirty 才 CloseRoleEditor→refresh；继续→清 pending+refresh 保留全部修改并恢复按钮。`renderM3RoleEditor` 顶部校验 pending 与当前 editKey/Dirty，不符静默清，匹配且 Dirty 渲染一次确认区；`renderM3RoleEditorTopActions` 及顶/底 commit 调用传 v。开发期 P50 抓到空 pending 与 Create 空 RoleID 相等吞掉保存/取消的真实 bug→改显式 key+Create 回归。
- **测试/验证**：既有 `m3_role_scroll_test.go` 10827B 258 行 `6AB78ED5…`（Round124AutoScrollOnlyOnce 脏取消两段确认/继续/再取消放弃）、`m3_role_dirty_guard_global_test.go` 19511B 399 行 `45AEC80C…`（Round130 孤儿首次取消保留+确认，确认放弃才清）；其它旧测试零改动。新 `m3_role_cancel_dirty_confirm_test.go` 10825B 251 行 `4FD6F8C1…`（1584 production Tester）4 测试：DirtyCancelRequiresConfirmationTester、CleanCancelRemainsOneClickTester（护栏）、DirtyCancelUsesLatestView、DirtyCancelCreateDraftGuarded。旧 HEAD `fc046a9`+新测 overlay：自定义脏取消/最新视图/Create 脏稿三 FAIL、干净护栏 PASS（red 1588B `92CBC463…`）；最终 validation 17847B `D97FF4EF…`（wall339.25s）：gofmt -l 4 空、build 12.31s、vet 3.5s、diffcheck 0、Round137 targeted 6 PASS ok0.922s、Round136–124 回归、GroupLayout 12 项、MEMBER_ID_UX+Round127、P49/P50（含曾失败 P50 修复后 PASS）、全量 UI ok85.048s、cmd 两包 PASS。迭代：开发期 P50 空 RoleID 冲突→显式 key+回归；全量首跑 Round130 孤儿旧预期失败→更新后全量 PASS ok42.634s。仅 Tester offscreen 1584，无真窗。
- **审核/边界**：reviewer-r137 **通过；无 blocker / major，无必须修**；独立复跑 Round137 四测+Round124AutoScrollOnlyOnce+Round130 孤儿 PASS（ok0.915s）、全量 UI PASS ok87.6s、旧 HEAD 红测三 FAIL/护栏 PASS、gofmt/diffcheck 干净、主树未改；临时补测内置成员脏取消、内置模板脏取消（顶底保存/取消均隐藏）、待确认后外部换另一角色脏稿、待确认后外部保存成功再点旧确认 4 项全 PASS。核查五类脏草稿取消均先确认保留零命令、干净一键、latestView key+Dirty、RoleEdit==nil/不符/不脏/换角色只清 pending、继续/放弃幂等、确认区唯一、restore/discard pending 互不干扰。可选（未改/未加）：新测未固化内置两编辑器/确认时上下文变化（审核员临时补测）；旧 `renderM3Root`（仅测试/兼容入口，生产 group root）未接 `roleSigs.view`，latestView 回退旧快照（本轮未补）；docs 已回填；AGENTS.md 外部既有不纳入。确认状态 UI-only signals（根重建丢 pending 零命令，根存活/切会话/面板保持）；controller 直接 CloseRoleEditor 未改（确认仅 UI 防误触）；切会话/NewSession/OpenWorkspace 清草稿无新增确认；非 Create 空 RoleID 异常草稿不进确认（UI 不可达）；待确认时字段仍可编辑，继续/确认放弃按 latestView 同 key 校验；确认先清 pending 再 close。其它 backlog（更广义错误文案、命名/默认范围/更多按成员动态交互、自动工作流/自定义角色参与/多 coder 并行/真窗真实多成员/CLI 陈旧文案/交付 minor）保持；本轮无真窗/1024 新建/其它窄尺寸；未跑全仓/engine/workbench 全包/race/三端/完整产品门；Goal active 不 complete。docs：plan `2027-01-02-role-dirty-cancel-confirm.md`、design §149、HANDOFF §15.130、m3 Round137、spec §25；提交/push/证据终稿见 summary/observation。

### 16.1 Round 128 v2 更正（reviewer-r128 Blocker；以本节为准）

- v1 仅 Prompt 4→3 行，reviewer 首轮不通过（1 Blocker）：3 角色夹具下 1024 新建 Add 可点，但创建 1 个自定义角色后（4 模板）/4~10 角色时底部角色坞换行变高，Add 仍被盖住、Click 失败。最终 v2：长表单（Create/Custom）「添加成员」紧贴首屏顶部主操作条下方独立一行（仍 actions.AddRoleMember，不依赖下方成员区/坞高度）；长表单成员标题行不再重复 Add；短表单内置成员成员区标题行仍保留 Add；Prompt 保持 3 行（BuiltinTemplate 4 行不变）；底部只留保存范围/保存取消；其它语义/旧测试不变。新 1024 测试改用 10 角色投影（角色坞换行）验证 Add 完整位于管理角色/发送区上方且直接 Click 成功、草稿 1→2 行、零命令；Round128 targeted、Round127/126/124 回归、全量 UI、cmd 两包、build/vet/gofmt/diffcheck 全 PASS（validation v2 4509B `E9E6D5FF…`，本轮无真窗 CUA，仅 Tester offscreen）。Delta/剩余观察见 summary/observation；未修 backlog 同 Round128 计划（自动流/并行调度/真窗真实多成员/O2/O3/角色 UX/CLI 陈旧文案等），不得当已完成。
