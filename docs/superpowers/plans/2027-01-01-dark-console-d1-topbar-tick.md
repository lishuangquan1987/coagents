# Coagents 深色控制台 — Round120：D1 真实窗口 smoke 与顶栏按钮跨 tick 丢点击修复（保持群聊/设置可达）

> **面向 AI 代理的工作者：** 本计划记录 Round120 的真实窗口观察、缺陷修复、测试、审核与交付；步骤用复选框（`- [ ]`）跟踪，未完成项明确列出，不冒充完成。

**Goal 背景（2027-01-01 round 118/256）：** Goal objective 的核心真实 DSH 交付已在 R114 达成——真实三角色（需求分析师/代码编写者/代码审核者）各恰好 1 个 DeepSeek Harness agent，在真实 Git 工作区完成需求分析→编码→审阅→自动合并 mission→逐条 AC 自动终验→main auto 合回→finished；持久计算器交付与证据保存。本轮复核该交付仍有效：交付仓库 `E:\Project2026\coagents-real-work\calculator-e2e-20270101-181411\repo` clean、main HEAD `316ff2a`、`go test ./...` exit0（ok0.089s）；engine-data `runs/ws-1-run-1/engine-state.json` 115529B sha `5736F253…` 与归档一致，verdict.json AC-1..7 全 pass+非空证据；main merge=`316ff2a`。Goal 仍 active（其余计划/产品门未完成，尤其 `m3.real-window` 完整门、`m1 real-*` BLOCKED；本轮**没有**新 DSH/模型运行，也不宣称完整真窗产品门）。

**本轮触发/发现（真实窗口 smoke）：**
- 用户最后一次 UI 请求（D1 群聊优先布局）已提交推送 `6364d14`；之前只有 Tester 预览。本轮用当前 HEAD 构建 `coagents.exe`，通过既有获批 CUA launcher（`%TEMP%\coagents-r94-engine.exe`，启动前备份、结束后恢复原 R98 二进制/配置）启动真实窗口，后端 `-backend engine -data-dir %TEMP%\calculator-e2e-20270101-181411\engine-data -dir ...\repo -scan=false`（只读加载 R114 真实工作区/运行记录，未改 R114 证据/交付，未发起新任务）。
- 修复前构建 `27900416B sha256 0BA024DC8D5A562DF12B6A99FE343E61062B5B23B6C2281EB36C2B77E13FE79C`：真实窗口成功显示 D1 新布局（左项目→ws-1·已冻结·completed/ws-2·草稿；群聊标题/阶段条/角色动态三卡/签页/消息流空态；底部角色坞与输入坞；顶栏群聊/设置/Engine 后端/空闲）。截图见证据目录。
- **真实缺陷**：顶栏「群聊」「设置」按钮包在整个 `ui.Dynamic` 顶栏内，400ms rev tick 每 tick 重建 ant.Button；真实窗口 UIA id 每次变化（.../106/0、.../144/0、.../227/0、.../113/0），invoke 返回 `dispatched:false`，按 id click 报 `STALE_SNAPSHOT`，窗口坐标多次点击截图无变化——D1 的新主入口在真窗点不动。Tester 不跑 ticker，D1 首轮测试未覆盖（与 R98 已登记的按钮跨 tick 丢点击同类）。
- 对比证明角色坞稳定：`Button "需求分析师（1 个成员）"` 连续 3 次读取（间隔 450ms）id 恒为 `.../156/0`，invoke `dispatched:true`，真实打开角色面板并自动进入既有 analyst 成员编辑：真实显示 analyst.dsh/coder.dsh/reviewer.dsh 各 1 成员→dsh-native-8ac93cae（DeepSeek Harness），成员编辑实例/模型/保存范围/保存成员等真实 engine 数据。
- 修复前坐标点击 ws-1 后截图显示 ws-1 已激活，但**无法确定是否坐标点击因果**（也可能后台初始化完成自动切 ws-1）；不把坐标点击记为已验证交互。真实窗口加载 R114 数据后 ws-1 阶段条显示 `终验 7 条 AC 全部通过`、`完成 本次运行已完成`；角色动态显示 analyst 最新 `终验完成，已写入 verdict.json。`、coder 最新 `WP-1 完成`；审阅结果卡显示历史裁定 pass 与自动合入 mission `867fa33…`。

**修复（worktree 仅 2 个 Go 文件；未改业务/命令/权限/控制器/其他文件）：**
- `internal/ui/m3_group_layout.go` **873 行 34330B** sha `A6FA809F41EDB81B85602C2815D57EA7625C0E57EF8B4233FE64F589C64FA3D5` mtime 23:47:53.093：
  - `renderM3GroupTopbar` 从整行 `ui.Dynamic` 改为静态 Row；工作区文本单独 `ui.Dynamic`；后端/运行标签单独 `ui.Dynamic`；群聊/设置按钮放入 `ui.DynamicOn(key = onboardingActive|panelSig.Get())`，周期 tick 不改 key 不重建按钮；onboarding 仍隐藏按钮；面板切换时重建按钮并更新 primary 状态；回调体内用 `active := panelSig.Peek()`（消除 MyGo 组件体 Get 告警，行为不变）。
- `internal/ui/m3_group_layout_test.go` **602 行 23911B** sha `3221308DBBA778DE5BF618E87FA26C0D4D0103572AA6C19390AB41E4FE2E8082` mtime 23:43:16.499：新增第 12 个顶层 `TestM3GroupLayoutTopbarButtonsSurvivePeriodicRefresh`（1584×1067 Tester 静态视图）：对「设置」`PressButton(center,0,1)`→两次 rev.Update+Frame→按钮仍在原位、未提前打开设置→ReleaseButton+Frame→设置面板出现；对「群聊」同样跨 tick 返回；覆盖按下跨两 tick 的真实丢点击模式。
- 红测：detached git worktree HEAD=6364d14 旧代码 + 新测试文件运行该测试 exit1：`m3_group_layout_test.go:582: 设置按钮按下跨 tick 后抬起应打开设置面板`（`round120-red-test.log` 2090B sha `592CB8BD…`）；新代码 12 顶层全 PASS。
- 真窗修复后复测：重建 `coagents.exe` 27898368B sha `D82F4628DEE4F2842C1B802517A58F142AD4323F57C67956350AAA48DBFEDCCD`（含稳定按钮修复；随后源码仅 Peek 告警清理，行为同）；经同 launcher 启动 pid28616/windowId3545142。UIA（maxElements=2000,maxDepth=40）：
  - Button "设置" invoke `dispatched:true` → 真实设置面板打开（工作区真实 R114 路径/当前工作区/选择文件夹/打开工作区/完整规则选择器/合并模式/主分支合回；底部角色坞输入坞固定）；截图 `settings-fixed` 163504B `0F2A18FD…`。
  - Button "群聊" invoke true；Button "ws-1·已冻结·completed" invoke true → 真实 ws-1 冻结视图（7 AC 全部通过、审阅结果卡、角色动态真实最新文本、底部 completed 禁用原因）；截图 `ws1-fixed` 167622B `9A2CC10E…`。
  - TabItem "终验" `SelectionItem.Select` dispatched:true → 真实「终验与验收」：自动终验通过、总体结论通过（7 条 AC 全部通过）、AC-1..AC-7、终验步骤 `step-final-verdict-ws-1-run-1`、digest `2d21ae84591b0f2bb3f96907aea88222ae74589ce019a4592fc4ef87804525e2`、主分支合并 已合并 `316ff2a…`；截图 `verdict-fixed` 130928B `ECEAC3CE…`。注：R114 state 产生于 C6 逐条 items 之前，无「逐条 AC 验收」明细卡，符合旧数据保持 C4 语义（不伪造）。
  - 再次 invoke 角色坞 analyst → 打开真实成员编辑，截图 hash 与修复前相同 `F015E0CA…`（同画面）。
  - `Window.Close` dispatched:true → 进程退出；engine-data engine-state 未变（mtime/hash 同归档）；repo main 仍 clean 316ff2a；本轮产生的陈旧 `.engine.lock` 在确认 pid 不存在后移除；备份的 R98 launcher exe/config 已恢复、临时目录清理。
- 真窗截图共 6 张已归档 `E:\Project2026\coagents-real-evidence\round120-d1-real-window-smoke\`（CUA 真实窗口，非 Tester）：ws2-initial EFE47CF6…、ws1-completed 235C0774…（修前，坐标因果未确认）、role-editor F015E0CA…（修前/后同 hash）、settings-fixed 0F2A18FD…、ws1-fixed 9A2CC10E…、verdict-fixed ECEAC3CE…；详见 `round120-real-window.log`。

**验证（v1；reviewer 前）：**
- `round120-validation.log` **2941B / `73805C08CC7E58AF305C03B20B19364F275E00B3313946246C0CC2777EC85721`**：2 SOURCE 完整指纹；gofmt -l 2 exit0 无输出；build ./... exit0 17.97s；vet ./internal/ui exit0 7.88s；diffcheck exit0；UI_D1_TARGETED **12 PASS / 0 FAIL**（verbose_run_lines=12；ok2.191s；wall23.79s）；全量 UI **ok65.545s**（wall72.76s）；cmd **ok1.990s**（wall9.66s）；total wall133s。未重跑全仓/engine 全包/workbench 全包/race/三端/真实 DSH。
- 预览回归：最新源码重渲染 10 张到 TEMP 对比 R119 证据——9/10 逐字节同（正常视觉不变）；local 102710B `69B9891A…` vs R119 102722B `241C4E45…` 仅随机 `t.TempDir()` 路径文本差异（同既有记录），未归档新随机路径图；`round120-preview-compare.log` 记录。本轮新增视觉证据为 CUA 真窗 6 图。

**审核/交付：**
- [x] 独立全新只读 reviewer-r120：**通过 0C/0I/0M（3 项 O 不阻塞）**。独立核实 2 SOURCE 指纹/红测旧 HEAD exit1/新 D1 12 PASS/全量 UI ok32.844s/cmd ok/build/vet/gofmt/diffcheck exit0；MyGo 静态检查 34 vs HEAD 34 无新增、新增顶栏 103–162 无告警；独立探针 onboarding↔console 隐藏/显示、跨 tick 按压设置成功、运行标签随 tick 更新、键盘 Focus+Enter 跨 tick 打开设置/返回群聊、正常视觉 9/10 与 R119 逐字节同；逐张看 6 真窗截图与 6 日志 hash 相符；独立复核 R114 交付 clean/main 316ff2a/go test ok0.086s/engine-state hash 5736F253…/verdict 7/7/R114 证据未改；无假绿/无过度声称产品门/无业务命令改动。
  - O-1（记录，不阻塞）：Peek 消除 :132/:137 组件体 Get 告警，但 DynamicOn 回调内 snapshot() 经 rev.Get() 仍在既有 :57 site 产生一次开发期提示（独立静态探针 Untracked 8→9；无 OwnedWrites；非功能缺陷）。
  - O-2（已披露）：修复后真窗验证用 D82 二进制，最终源码 A6FA 仅多 Peek 告警清理、未在最终源码重录真窗；行为等价由最终源码 12 测试/全量 UI/静态检查/独立运行时键盘探针支撑。
  - O-3（机制固有边界）：DynamicOn 仅 key 不变时避免重建；按压期间真实 key 变化（面板/onboarding/外部投影运行态或角色目录变化）仍会重建可能丢按压；其他动态区经核对无 tick 无关重建；真窗仅 smoke，不宣称完整 `m3.real-window` 门。
- [x] 文档回填（HANDOFF §15.113/design §132/m3 Round120/spec R120 补充/本计划）：已回填 v1 指纹、验证、真窗 6 图、reviewer 通过/O 观察、残余；README 无需改动（仍如实写产品门 BLOCKED）。
- [x] 提交并尝试推送：本轮 **7 文件**（2 tracked `internal/ui/m3_group_layout.go`+`m3_group_layout_test.go`；新计划 1；docs 4：HANDOFF/design/m3/spec；不含外部 `AGENTS.md`）。确切 staged/提交/push 结果见证据终稿。

**残余/边界（如实）：**
- 本轮真实窗口仅 smoke：验证 D1 真窗渲染与顶栏设置/群聊、ws-1 切换、终验 Tab、角色坞成员编辑、关闭；**未**在 GUI 新建/配置/提交任务、未在 GUI 点击工作包/合并/发送/完成、未发起新真实 DSH/模型调用；不构成完整 `m3.real-window` 产品门通过，不替代 R114 CLI/Engine 真实运行证据；`m1 real-*` 仍 BLOCKED。
- 修复后真窗验证用 D82 构建（含按钮修复、未 Peek 清理），最终源码只多 Peek 告警清理；最终源码另跑 12 测试/全量 UI/构建/vet 通过，但未对 Peek 版再录真窗。UIA 动态树初次可能只返回部分节点（需重试/放宽上限），非产品缺陷结论。
- D1 旧残余保持：项目=既有工作区分组；角色动态仅最新真实消息；选择器两份实现/O-2 新面板非模型路径无常驻测试；旧布局测试保留；未跑全仓/engine 全包/race/三端/真窗全链/真实 DSH 重跑；`m3.real-window` 完整门、`m1 real-*` 仍 BLOCKED；Goal active 未 complete。
- reviewer O 残余：O-1 既有 snapshot `:57` rev.Get 开发期提示在新增 DynamicOn 回调多同 site 一次（非功能缺陷）；O-2 D82/A6FA 二进制差异（已如实披露）；O-3 按压期间真实 key/外部运行态变化仍可能重建丢按压（机制固有）；真窗仅 smoke，未做完整 GUI 新任务/产品门。
