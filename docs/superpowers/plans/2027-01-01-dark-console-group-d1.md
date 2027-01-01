# Coagents 深色控制台 — 切片 D1（群聊优先布局：项目→会话 / 群聊主区 / 顶部设置 / 底部角色管理）实现与审核计划

> **面向 AI 代理的工作者：** 本计划记录 D1 的实现、测试、预览、独立审核与交付事实；步骤用复选框（`- [ ]`）跟踪，未完成项明确列出，不冒充完成。

**用户需求（2027-01-01 新草图，本轮最高优先级）：** “所有角色都在一个聊天群里，能够看到各个角色正在干嘛；其余的设置放在顶部的设置里面；角色编辑（增删改查、角色下的 agent）等等放在角色那里。”
草图：左侧项目一/项目二下各列会话；右侧主区为带用户/角色标签与正文的群聊消息流；主区底部、输入框上方一行角色按钮（如需求分析者(1个)、代码编写者(1个)、代码审核者(2个)）；最底输入框+发送；其余设置收进顶部设置。

**D1 目标/结论（默认生产界面即为群聊优先）：**
- 左侧栏改为「项目」：只读复用既有 `M3View.WorkspaceGroups`（工作区=项目分组；**不新增后端 Project 实体、不改会话/草稿数据模型**）展示项目→会话与新建会话；打开/切换工作区入口收进顶部「设置」。
- 右侧默认群聊主区：标题/阶段条/真实提示；对话/工作包/审阅/合并/终验签页保留（既有卡片、终验、详情抽屉/整页详情、确认与回答均继续可达）；只读「角色动态」卡按角色模板显示真实模板名/成员数与**当前群聊气泡中该角色的最新一条真实消息摘要**；无记录如实显示「暂无活动记录」，不推测运行中状态、不伪造流式输出；模板加载失败时显示真实错误并标「加载失败」，不把成员未知显示成 0 个成员/暂无活动。
- 群聊消息流同一群聊内展示所有角色：面向用户显示「角色名：成员短名」+ 仅在投影可对应时显示真实实例/模型 tag，不直铺 `run=/kind`；`system` 消息保持居中「系统」标签/正文/折叠，不伪装角色、不提供必然失败的成员/详情动作；用户「我」/摘要/展开全文/收起/引用/查看详情/头像与气泡既有动作保留。
- 输入框上方固定「角色」坞：真实角色按钮显示成员数（`角色名（N 个成员）`；停用加「已停用」；加载失败显示「角色名（加载失败）」），另有「管理角色」；点击角色按钮进入角色面板并复用它打开该角色成员编辑；「管理角色」只进面板。
- 顶部 48px 顶栏新增本地「群聊」「设置」按钮；onboarding 首启期间顶栏不显示这两个无效面板按钮。「设置」面板收纳：本地只读后端引导、工作区（输入/选择文件夹/打开工作区/当前路径）、完整「会话规则与选择器」（默认角色/模型/默认 agent/合并模式/主分支合回与既有说明）、「本机 Agent CLI」总览、StopBanner/Notice；设置面板不在默认群聊首屏铺开，沿用 C7 同一套选择器信号/回调/拒绝回同步逻辑与 Notice 提示。
- 「角色」面板：完整复用既有 `renderM3RoleTeams`（新建自定义角色、编辑角色、编辑成员、恢复默认、删除自定义角色、成员/实例/模型/保存范围/保存/取消等），并显示 StopBanner/Notice（保存/删除/恢复等拒绝不再静默）。
- 接线：`RenderM3Desktop`、`NewM3WindowContent`、`buildM3DesktopView`（即 `RunM3DesktopApp` 生产路径）与预览 `TestConsolePreviewImage` 全部切到新 `renderM3GroupRoot`；旧 `renderM3Root` 保持原样，仅服务既有旧布局测试/兼容回归。

**范围与非目标：**
- 仅 UI 渲染/布局入口、新布局实现文件、新布局测试、预览录制、计划/docs/证据。**不改** M3Controller/M1/Engine/workbench/Backend/CLI 业务逻辑、命令协议、草稿/冻结/权限/沙箱/门禁/校验语义；不新增命令/回调/信号语义之外的产品能力；不改 ant/MyGo 库；不改 M1 旧界面/入口/布局。
- D1 不新增项目持久化/项目切换/项目元数据；项目=现有工作区分组。不新增每角色实时执行状态/流式逐 token 展示；角色动态只展示真实消息的最新一条。不新增真窗/CUA/真实 DSH 重跑。
- 保持既有旧布局全量 UI 测试、C7 拒绝回同步、角色 CRUD/成员编辑、详情/终验/合并确认/输入坞贴底等回归通过。

**实现（v2 最终工作树；reviewer-r119 首轮修复后）：**
- 新 `internal/ui/m3_group_layout.go` **861 行 33844B**（sha256 `E5E2069271F726550FB78BF630FE8845DC42F3AD284A78A426F81287BF451080`，mtime 2027-01-01T23:09:51.151+08:00）：
  - `renderM3GroupRoot`：本地 `panelSig`（chat/settings/roles，仅 UI 状态）、`repoSig`/`promptSig`/`filterSig`/`tabSig`/`cardSigs`/`roleSigs`/`selSigs` 在整树生命周期复用；`DynamicOn` 仅 onboarding/console 与 panel 两个键；固定底部为角色坞+`renderConsoleComposer`。onboarding 沿用既有 `renderConsoleOnboarding`。
  - `renderM3GroupProjectSidebar`（项目标题+既有 `renderM3WorkspaceGroup`，无新回调）、`renderM3GroupTopbar`（品牌/项目/后端/运行标签；console 态显示本地群聊/设置按钮，onboarding 隐藏）、`renderM3GroupPanelHeader`（标题/说明/返回群聊）。
  - `renderM3GroupChatWorkspace`：标题/阶段条/StopBanner+Notice 包在稳定 `topAnchor`；DynamicOn 详情模式 Row（宽窗 draw + 360 抽屉、窄窗整页详情）；整页打开时 `detailAnchor.ScrollIntoView(Start)`、离开整页时 `topAnchor.ScrollIntoView(Start)`，恢复旧根自动滚动。聊天 DynamicOn 使用 `m3GroupChatRenderSignature`（旧聊天签名 + RoleTemplates/成员/默认角色/默认实例/DiscoveryInstances 标签字段），切会话/角色目录变化时角色动态与 tag 即时刷新。
  - `renderM3GroupChatContent`：对话签显示角色动态+待确认/卡片+群聊消息流（内层 ScrollView MaxHeight 520）；非对话签沿用既有 Kind 过滤/终验/空态/确认区。
  - `renderM3GroupRoleActivity`/`m3GroupRoleLatestActivity`：只读真实 RoleTemplates/Bubbles；每角色最新真实消息单行摘要（42 rune 截断），无则「暂无活动记录」；模板 `Error != ""` 时显示「加载失败」tag + 「角色模板加载失败：<真实错误截断>」，不再显示 0 成员/暂无活动；管理按钮调 `openRoles(roleID)` → 切角色面板并委托 `actions.OpenRoleEditor(roleID)`。
  - `renderM3GroupBubble`：`system` 专用居中标签/正文/折叠且无 OpenMember/OpenBubble；用户「我」；其他角色「真实角色名：短成员名」按钮 + 真实实例/模型 tag（MemberID 精确匹配，或当前默认角色 DefaultInstanceID；否则不显示）；保留摘要/正文/引用/展开全文/收起/查看详情/OpenBubble/ToggleFold/头像 OpenMember。
  - `renderM3GroupRoleDock`/`m3GroupRoleDockSignature`：真实角色名/成员数/停用/加载失败；角色按钮进入角色面板并 OpenRoleEditor；「管理角色」只进面板；签名随模板名/成员数/启用/错误刷新，不绑周期 tick。
  - `renderM3GroupRolesPanel`：StopBanner+Notice + `DynamicOn(m3RoleTeamsSignature)` + 既有 `renderM3RoleTeams`；复用 `roleSigs`/既有 actions；保存失败保留草稿且 Notice 在角色面板可见。
  - `renderM3GroupSettingsPanel`：StopBanner/Notice + 本地后端引导 + 工作区卡（TextInput/ChooseWorkspaceFolder/OpenWorkspace/当前真实路径）+ 选择器卡 + `renderM3CLIInventory`；完全复用既有回调与信号对象。
  - `renderM3GroupSelectorCard`：与旧布局同一「会话规则与选择器」内容与 C7 拒绝/回滚/控制器清空模型后 `controller.View()` 回同步 + `selectorRebuild.Update`；不新增命令。**当前为与旧布局分别维护的两份实现**（D1 明确登记：后续应抽共享 helper/退休旧布局，避免规则漂移）。
- `internal/ui/mygo.go` 1465 行 59862B（raw +5/-5；sha256 `7DE481EFDCE60C0ADB463A7D32D7533DE5BE20B24686B80E3C9E6FFD9333C218`）：`RenderM3Desktop`/`NewM3WindowContent`/`buildM3DesktopView` 调 `renderM3GroupRoot`（旧 `renderM3Root` 本体未改）；相应 doc 注释标明 D1。
- `internal/ui/console_preview_test.go` 227 行 11588B（sha256 `D35E6CA7D515D7E03C20792A18BCE4FBF9E1C91C48652A9600F33270939E33A7`）：既有 7 预览经新根渲染；新增 `writeD1PreviewPNGWithClick` 与 3 个 D1 预览 env（`COAGENTS_UI_PREVIEW_GROUP_CHAT_OUT/_GROUP_SETTINGS_OUT/_GROUP_ROLES_OUT`），仍仅显式 env 才输出/否则 Skip。
- 新 `internal/ui/m3_group_layout_test.go` **546 行 21835B**（sha256 `D0F6CB8954B13AA178988CC2C89630A28E006B06DD21E0B67C9730CA2A55CCBF`，mtime 23:11:39.736；**11 顶层测试**；静态夹具 Bubbles 注释明确为视觉样本）：
  1. `DefaultChatThenSettingsAndRoles`（1584 编辑态 controller+真实 Tester）：默认含项目/群聊/设置/角色动态/角色/管理角色且不铺规则卡/角色团队/CLI；点设置显示工作区/选择器/CLI 不含角色团队；返回；管理角色→角色面板（新建/编辑角色/编辑成员/恢复默认）不含规则；点「编辑成员」打开 analyst RoleEdit+「保存成员」；回群聊点角色坞「需求分析师（1 个成员）」再开 analyst 编辑。
  2. `BubblesShowRoleMemberInstanceAndLatestActivity`：4 条视觉样本消息；断言「需求分析者：analyst / 代码编写者：c1 / 代码审核者：r1」、DSH A/model-a/DSH B、三条「最新：…」、用户消息；不显示 run=；点「管理角色 · 代码编写者」把 coder 交给 OpenRoleEditor 并进角色面板。
  3. `NarrowWindowKeepsRoleDockAndComposer`（1024×768）：默认含设置/角色动态/角色坞/发送，不铺设置/角色团队；设置/返回/管理角色可达。
  4. `PublicRenderDesktopUsesGroupRoot`：公开 `RenderM3Desktop` 默认新群聊、设置隐藏、点击设置显示选择器。
  5. `SettingsModelTypingAcceptedAndRejected`：新设置面板模型输入成功与后端拒绝回同步/0 成功命令/可见 Notice。
  6. `SystemMessageStaysSystemEvent`（I-1）：真实 controller `c.SetMessages` system 消息；保留居中「系统」+正文，无 `system：system`、无「查看详情」；点击不触发成员详情/非成员 Notice。
  7. `RolePanelShowsSaveRejectionNotice`（I-2）：角色面板编辑成员→保存成员被后端拒绝；保留 RoleEdit、Notice 含 sentinel 且裁剪 Bounds 可见、0 成功命令。
  8. `RoleDynamicRefreshesWhenRoleCatalogChangesOnSessionSwitch`（I-3）：真实 controller `SelectSession("s1")` + 投影改为仅 1 个「安全审阅者」角色；角色坞与角色动态即时都显示新角色，无旧角色残留。
  9. `RoleTemplateErrorShownInsteadOfZeroMembers`（M-1）：坏模板显示「（加载失败）」/真实错误摘要，不显示 0 个成员/暂无活动。
  10. `OnboardingHidesInertPanelButtons`（O-1）：onboarding 顶栏不显示无效的设置/群聊按钮。
  11. `PageDetailAutoScrollsAt640`（I-4）：640×560 从群聊滚到真实气泡点「查看详情」→整页详情打开；「成员详情 · analyst.a1」「整页详情」「← 返回群聊」首屏可见；首屏直接点返回成功回群聊、角色动态可见、0 Engine 命令。

**reviewer-r119 首轮结果与逐项处置：**
- **首轮不通过：0C / 4I / 3M / 2O**。已独立核实 HEAD/4 SOURCE 指纹/10 PNG/validation hash、旧根未改、三入口接线、默认/设置/角色/1024 关键控件、C7 模型/角色/实例拒绝探针、角色保存取消/成功、tag 真实映射、纯文本无注入；D1 未改业务/命令/权限。
- **I-1（已修）** 新气泡把 system 当角色显示 `system：system` 并提供失败操作 → system 专用分支 + 真实 controller Tester 回归 6。
- **I-2（已修）** 角色面板不显示保存/删除/恢复拒绝 Notice → 角色面板加 StopBanner/Notice + 拒绝回归 7。
- **I-3（已修）** 角色动态/实例 tag 不随角色目录/默认实例刷新（旧聊天签名缺字段）→ `m3GroupChatRenderSignature` + 跨会话角色目录刷新回归 8（修复前该回归失败，修复后通过）。
- **I-4（已修）** 窄窗整页详情丢旧根自动滚动 → 恢复 top/detail 锚点与打开/关闭 ScrollIntoView + 640 真实气泡点击回归 11。
- **M-1（已修）** 模板加载失败显示 0 成员/暂无活动且错误不可见 → 角色坞/动态显示加载失败+真实错误摘要 + 回归 9。
- **M-2（已修）** v1 验证日志实际 3515B 文档写 3525B → v2 全部文档改用最终实际验证日志 3669B/`30DC589D…` 并随证据终稿核对（不再引用旧 v1 大小）。
- **M-3（已修）** 测试样本未明确注释 → `m3GroupLayoutStaticView` 上方与计划明确标为确定性视觉样本；预览侧原已标注。
- **O-1（已修）** onboarding 顶栏无效按钮 → 隐藏 + 回归 10；empty 预览恢复与 R118 C7 空态逐字节一致。
- **O-2（保留为 D1 残余）** 新设置面板常驻测试仍只覆盖模型成功/拒绝；角色/实例/work/main 非模型路径由 reviewer 独立 TEMP 探针验证正常（角色拒绝 coder=0/analyst=1/Notice/0 命令；实例拒绝 dsh-b=0/dsh-a=1/输入 model-a/两条 set-model 回滚；work/main merge 成功两条精确命令）。本轮不强行抽象旧根；后续动选择器前补新面板非模型路径回归或抽共享 helper。
- **delta 复核（通过）**：同 reviewer `reviewer-r119` 只读 delta **通过 0C/0I/0M**，I-1..I-4/M-1..M-3/O-1 全部关闭、无新 C/I/M；可接受既有 O-2 + 可选文案 O-3（acceptance/m3 Round119 括注 v1→v2，已在终稿修正）。delta 独立复测：D1 11 PASS ok1.153s、全量 UI ok86.527s（当次负载）、cmd ok2.019s、build/vet/gofmt/diffcheck exit0；独立 TEMP 探针 7 组全 PASS（system 展开/收起/无详情动作；角色拒绝 Notice 裁剪可见+草稿保留+0 命令；聊天签名对 default role/instance、role name/enabled/error、member id/agent/model/count、discovery label 均敏感且仅改 DraftInput/Notice/StopBanner 不变、tag 逐项更新、连续 tick 焦点保留；640 打开首屏返回可见、长正文滚动/返回后 tick 不拉回、0 命令；坏模板含旧气泡/停用无 0 成员/暂无活动；4 SOURCE/验证日志/10 PNG 哈希 mismatch=0）。

**验证/预览（v2 最终；reviewer 首轮修复后）：**
- `round119-validation.log` **3669B / `30DC589D464BDD4CB803FA99633401EF6B501EBB10B0407BB0027E248922DC8C`**（4 SOURCE 完整 SHA256/bytes/mtime/lines；写入 23:12 左右）：7 命令 exit0——gofmt -l 4 无输出；build ./... 15.61s；vet ./internal/ui 5.22s；diffcheck exit0；UI_D1_TARGETED **11 PASS / 0 FAIL**（ok0.996s，wall8.23s）；全量 UI **ok56.717s**（wall63.56s）；cmd **ok2.735s**（wall11.79s）；wall105.29s。未重跑全仓/engine/workbench 全包/race/三端/真窗/真实 DSH（D1 仅 UI）。
- `round119-preview.log` **7013B / `F1E3A085EC149A998F3185E974A749F1A1D4A53EE6D929684F15C5100FD57ADC`**（23:14:31.000–23:14:33.947 录于验证后；Tester go test 3.743s/wall11.44s）：10 PNG 本目录：
  - ac-fail 115984B `E156F28A99519748EFE9E1F766577400BBFA5B5ACDD3F41272D4E860A4010EF8`；ac-pass 114391B `FF9D7041EA05BE379F12D80333FC32389A86C4F71699FAEFC4ECB33E4FA86D21`；detail 144558B `06E8AF06530348ABF0948E112E5D1D71FCF958667722CFAC138AC4F8C35C5393`；empty 91550B `CA2CA70D71FEE4F54089B676328ACC5DE3AD2E0F2E8A0D749EF28082A7BA3C94`（与 R118 C7 空态逐字节同）；engine 102130B `D6A04AAF23F43A9A408FA6670CBCD0E1377B5C5C360A4B771FDE3A99CD173825`；group-chat 121070B `BAD1AFD4E19340F60B883EC90EC871443DFD1380A370A9314179CC91A0CCEC8A`；group-roles 129525B `FDCCC57D8FD8C079DFB914520466D07D4BD6123486BB2CB369809356A12E730C`；group-settings 148168B `9895495927520E94621F9A8FCDC67EA4358875B7DAFFD29CAF7EFFE06DC322C1`；local 102722B `241C4E45A20F0DF38A825744F1B7D6EF752CCE2D77232BEAEFE3D1706C845760`；verdict 106960B `D6DBA7520312BC243389259F78DBA7E735E263CEF8B96BBB63BCD7C8666A5F2A`。
  - 其余 7 张既有夹具在新布局复录（不再与 R118 旧布局逐字节同，除 empty）；3 张新增：group-chat（engine 夹具+4 条视觉样本消息）、group-settings（点击设置）、group-roles（管理角色→编辑成员，真实 RoleEdit 打开；v2 修复不改其视觉，哈希与 v1 同）。全部 Tester 离线，非真窗/CUA/真实 provider/真实 DSH。

**残余/边界（D1 最终，v2）：**
- 项目=既有工作区分组，未引入独立 Project 实体/项目级设置；工作区路径输入在设置面板，沿用既有打开/选择文件夹语义。
- 「正在干嘛」仅按角色显示群聊最新一条真实消息/无则占位，非实时执行状态、非流式/逐 token；不伪造进度。引擎消息作者 MemberID 与模板精确匹配时才显示实例/模型 tag，否则省略。
- 旧 `renderM3Root` 旧布局及其大量测试保留，生产/公开入口/预览已切新布局；新设置面板的选择器逻辑与旧根为两份实现（已登记后续统一），当前模型路径两套各有测试；非模型路径由 reviewer 首轮及 delta 独立探针核对正常，D1 未新增常驻非模型路径测试（O-2 残余，delta 接受）。
- 仅 1584×1067 / 1024×768 / 640×560 Tester 覆盖；未真窗/CUA/完整 640 专项/全仓/engine 全包/race/三端/真实 DSH/provider；`m3.real-window`、`m1 real-*` 仍 BLOCKED；既有 B1/B2/C1–C7 残余保持；R98–R118 证据冻结未改；Goal active 未 complete（goal round 117）；外部 `AGENTS.md` 未纳入。

**审核/交付：**
- [x] 自审；旧 UI 全量通过；新布局 11 顶层测试通过（含 reviewer 发现的 6 个修复回归）。
- [x] 独立只读 reviewer 首轮：不通过 0C/4I/3M/2O → I-1..I-4/M-1..M-3/O-1 已修 → 同 reviewer delta **通过 0C/0I/0M**（既有 O-2 可接受 + 可选文案 O-3 已修）。
- [x] 文档 v2 回填（reviewer/delta/提交/push）：plan/HANDOFF §15.112/design §131/m3/m1 Round119 已回填 reviewer 首轮、逐项修复、delta 通过、v2 指纹/验证/预览；spec §4.2 D1 补充保持高层一致；提交/push 结果见证据终稿。
- [x] 提交并尝试推送：本轮 **10 文件**（2 tracked：`internal/ui/mygo.go`、`internal/ui/console_preview_test.go`；2 新 Go：`internal/ui/m3_group_layout.go`、`internal/ui/m3_group_layout_test.go`；1 新计划；5 docs；**不含外部 `AGENTS.md`**）。确切 staged 统计/提交/push 结果见证据目录 summary/obs/final-git-log 终稿。
