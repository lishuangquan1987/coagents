# Coagents 深色智能体任务控制台 — 切片 B2（角色团队卡、实例行、本地引导 callout）实现计划

> **面向 AI 代理的工作者：** 必需子技能：使用 superpowers:subagent-driven-development（推荐）或 superpowers:executing-plans 逐任务实现此计划。步骤使用复选框（`- [ ]`）语法来跟踪进度。

**目标：** 在切片 B1 基础上继续收口 M3 首屏的“凑合”视觉：角色行升级为独立 raised 卡片、新建角色按钮与说明同行右对齐、实例清单行改为卡片行、LocalEngine 引导改为紧凑 amber callout；不改变任何文案事实、动作、信号、Editor/Delete 确认行为。

**架构：** 仅修改 `internal/ui/m3_role_team_render.go`（`renderM3RoleTeams` intro 行/按钮布局、`renderM3RoleRow` 外层样式、成员摘要 12px）、`internal/ui/m3_cli_inventory.go`（实例行 raised 卡片样式）、`internal/ui/mygo.go`（LocalEngine 引导由 `consoleCard` 改紧凑 callout Column，保留全部文本/命令/复制按钮与顺序）。回退/证明：全量 UI 测试保持原断言，新增无破坏；Tester 双预览对照。

**技术栈：** Go 1.27.3、MyGo style、ant design v2、既有 `consoleBgRaised/consoleBorder/consoleWarning` 令牌。

---

### 任务 1：角色团队卡片化（不改文本/动作/编辑删除确认）

**文件：** 修改 `internal/ui/m3_role_team_render.go`

- [x] `renderM3RoleTeams` 外层 Column Gap 8→6；intro 改为 `Row Gap10 Wrap Align Center`：说明 `Paragraph` 加 `Grow(1), MinWidth(280), TextSecondary`；当 `RoleCatalogEditable` 时把「新建自定义角色」Primary 按钮放在同一行右侧（宽屏一行、窄屏 Wrap 换行）；LocalEngine 只读说明保留在下方（`当前后端只读（LocalEngine）...` 原文不变）。
- [x] `renderM3RoleRow` 外层由裸 Column(Gap4) 改为 raised 卡片：`Width(Fill), Gap4, PaddingX(10), PaddingY(6), Background(consoleBgRaised), Radius(8), BorderWidth(1), BorderColor(consoleBorder)`；首行名称/来源/sandbox/已覆盖/已停用标签、`m3RoleTeamSummary`（12px secondary）、编辑角色/编辑成员/恢复默认/删除角色按钮、RoleDelete 确认与 RoleEdit 表单全部保持原样与同顺序；角色行变为清晰分隔的独立卡片，仍位于群聊/卡片区之后、CLI 总览之前。
- [x] 不新增/删除按钮与回调，不改 `m3RoleRowActions/m3RoleCustomActions` 判定，不改任何 Engine/Backend/命令。

### 任务 2：Agent 实例清单行卡片化（不改事实文案/无动作）

**文件：** 修改 `internal/ui/m3_cli_inventory.go`

- [x] `renderM3CLIInventory` 中每个 `DiscoveryInstances` 行外层由裸 Column(Gap2) 改为 raised 卡片行：`Width(Fill), Gap2, PaddingX(10), PaddingY(6), Background(consoleBgRaised), Radius(8), BorderWidth(1), BorderColor(consoleBorder)`；标签+状态 Tag、身份行、版本/路径行、原因行（可用→secondary，其余→warning）文本与 helper 全部不变；无任何按钮/扫描/添加动作（保持“只读总览”约束）。
- [x] 空态/错误态与发现状态行不变；卡标题「本机 Agent CLI」、汇总/说明文本不变；不新增动作/命令。

### 任务 3：LocalEngine 引导改紧凑 callout（不改文本/顺序/复制行为）

**文件：** 修改 `internal/ui/mygo.go`（`renderM3Root` 的 `v.BackendKind == "local"` 分支）

- [x] 由 `consoleCard(m3LocalBackendTitle, ...)` 改为紧凑 callout Column：`Width(Fill), Gap4, PaddingX(12), PaddingY(8), Background(consoleBgRaised), Radius(10), BorderWidth(1), BorderColor(consoleBorder)`；首行 7px warning 色点 + `m3LocalBackendTitle` 13px 600 warning；`m3LocalBackendCapability`、`m3LocalBackendHowTo` 12px secondary；`engine 后端启动命令：` + 精确 `m3EngineLaunchCommand(v)`（Strong）；`m3LocalBackendCopyLabel` 按钮改 Small，仅在 `actions.CopyEngineLaunch != nil` 时出现并保持回调。
- [x] 位于 **M3 标题之后、当前工作区之前**（且在 stage strip 之前；renderM3Root 中本地引导在标题行后、当前工作区行前），不自动切换/不 relaunch/不改投影/默认后端；文本/顺序/复制命令语义保持，全量 UI 测试（`TestP56LocalGuidance*` 等）通过。

### 任务 4：验证、审核、文档与提交

- [x] 全量 `gofmt -w`、`go build -buildvcs=false ./...`、`go vet ./internal/ui`、`git diff --check HEAD`；`go test ./internal/ui -count=1 -timeout 10m` PASS；`go test ./cmd/coagents -count=1 -timeout 5m` PASS；Tester 双预览重录（真实 LocalEngine 默认首屏 + engine 形态夹具）。追加轻量几何测试 `console_b2_layout_test.go::TestConsoleRoleTeamHeaderAlignsNewButtonRightOnWideViewports`（1584/1280/1024 说明与按钮同行、按钮在右且距右缘 0..40、不重叠），已随最终验证重跑。
- [x] 独立只读审核：reviewer-r110 **通过（0C/0I，无必须修复项）**：独立实跑 TestConsole 10 PASS+SKIP、UI 全包 ok25.683s、cmd ok0.761s、定向 47 PASS+SKIP、build/vet/gofmt/diffcheck exit0；TEMP 探针 1584/1280/1024/640 验证同行右对齐/640 Wrap 不溢出、CLI 末行滚动可达/footer 贴底、callout 顺序 copyRect.Y<ws.Y、精确命令/回调/无死按钮；预览复录 engine 逐字节一致、local 仅随机路径微差；确认未触碰 Engine/Backend/CLI/协议/权限/旧测试断言。Minor：B2 证据预览未滚动到实例行（审核 TEMP 已核验，登记证据补充）；B2 视觉初版无自动断言（本轮已补几何测试，其余颜色/边框快照留 C）；callout 计划措辞已改；640 Wrap 左对齐与 copy Small 18px 命中区登记 C Optional。
- [ ] 文档回填 HANDOFF/design/acceptance m3+（m1 仅记录 UI 层未动 M1）；提交推送（不含 AGENTS.md）。

## 范围与残余

- 本轮只做 B2 视觉层（3 个生产文件）；未改 Engine/协议/权限/动作/文案事实/测试断言；旧测试零修改。
- 仍未做（B/C 残余）：规则抽屉/独立规则面板、360px 详情抽屉、消息气泡作者/时间/系统事件细线化/空对话引导、侧栏/顶栏角色与实例独立面板入口、M1 换壳、终验数据面、空/错/加载态全面打磨、动效/键盘/响应式全面验证。
- 已知 B1 残余保持：tabs 徽标含会话全量卡（M-6）；running+部分审阅确认可绿色 done（M-8）；banner 非粘性/非阻塞问题（M-7）；tabSig 跨会话保留；placeholder 上游 ant 低对比约 2.25:1（I-8）；Small 卡标题 13px；1024 非目标视口输入坞自适应增高（规格已注明）；真窗/CUA/真实模型/产品门未验，m3.real-window 与 m1 real-* 仍 BLOCKED。
- 新增 1 个轻量几何测试（`console_b2_layout_test.go`，无生产逻辑）；角色/实例/引导的行为与文案由既有大量测试覆盖（全量 PASS），颜色/边框等视觉快照留 C；证据预览未含滚动后的实例行，但审核 TEMP 滚动探针已核验末行可达/无溢出；640 下新建按钮 Wrap 左对齐与 copy Small 18px 命中舒适度登记 C Optional；这些均不阻断 B2。
