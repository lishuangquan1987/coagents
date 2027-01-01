# Coagents 深色智能体任务控制台 — 切片 C1（首次启动空工作区引导）实现计划

> **面向 AI 代理的工作者：** 必需子技能：使用 superpowers:executing-plans 逐任务实现此计划。步骤使用复选框（`- [ ]`）语法来跟踪进度。

**目标：** 按已批准规格 §4.1 空态要求，在已识别后端（`LocalEngine` / `engine`）**尚未打开工作区**时，不再把“会话规则与选择器 / 空阶段条 / 角色团队 / CLI 总览 / 空聊天 / 输入坞”等调试式长文铺在首屏，而是显示居中的简洁引导卡：标题 + 三步说明（打开 Git 工作区 → 配置角色/成员实例 → 发起会话）+ 工作区目录输入、选择文件夹、打开工作区；LocalEngine 同时展示只读说明、等宽精确 engine 启动命令与复制按钮。打开工作区后自动进入既有完整控制台，不改变任何既有动作/文案/布局不变量。

**架构：**
- 新 `internal/ui/console_onboarding.go`（179 行 9383B）：
  - `m3ConsoleOnboardingActive(v M3View) bool`：纯判定守卫——仅当已识别后端（`local`/`engine`）且 `Workspace`/`ActiveSessionID`/`ChatRunID`/`WorkspaceGroups`/`Sessions`/`Cards`/`Bubbles`/`QueuedInputs` 全空、未冻结/未运行/无详情/无确认/无提交/无角色草稿/无角色删除待确认时成立；Notice/StopBanner 允许存在（打开失败仍留在引导并显示真实错误）。未知/空后端（旧调用与测试 fake）与任何已有工作区、会话、群聊、卡片、排队输入一律保留既有控制台。CLI 扫描状态/角色目录/草稿文本等非工作区信息在空态不展示（打开工作区后由控制台恢复，登记残余）。
  - `renderConsoleOnboarding(repoSig, actions, snapshot)`：顶栏下方 `ScrollView` 内居中引导卡（`MinHeight(Fill)`/Align Center/Justify Center；卡 `MaxWidth(760)`、Padding24、consoleBgSurface/Radius14/Border1）：eyebrow「开始使用」+ `H2`「从一个 Git 工作区开始」+ 一句话说明；三张**目标宽屏等宽等高（Row Align Stretch）/窄窗换行**步骤卡（01 打开 Git 工作区 / 02 配置角色与成员 / 03 发起协同会话）。
    - **后端诚实性（审核 I-1）**：`engine` 显示完整三步 lead/desc；默认 `LocalEngine` 的 lead 改为“开始本地只读使用；配置角色与多 CLI 协同需改用 engine 后端（见下方启动命令）”，第 02/03 步标题保留但加 warning tag「需 engine 后端」，desc 明说“退出本窗口后用下方命令启动 engine 后端…”/“在 engine 后端中发送任务…”，不暗示当前窗口可配置角色或协同。
    - 后接细分隔线 + 工作区目录 12px 标签（不依赖低对比 placeholder）+ 复用同一 `repoSig` 的输入框 +「选择文件夹…」（仅 `ChooseWorkspaceFolder != nil`，走 `applyPickedWorkspaceFolder` 先 Set 再 Open）+「打开工作区」Primary（仅 `OpenWorkspace != nil`，审核 M-1）+ 提示“打开后自动创建草稿会话，可在左侧切换工作区与会话。”。
    - 真实错误/停止警告：`ui.Dynamic` 调 `renderConsoleOnboardingBanner`（raised 表面 + 语义色点 + 标题 + 原文 `BreakAll(true)`），位于**标题/说明之后、步骤之前**（审核 M-2：640×560 最小窗口首屏可见，不需滚动；避免 ant.Alert 对长路径不换行的横向溢出）。
    - LocalEngine 复用 `renderConsoleLocalBackendGuide` 紧凑 amber callout；不出现假进度/假实例/自动切换后端。
  - `renderConsoleOnboardingBanner(title, body, accent)`：空态内紧凑提示条（标题 + 真实错误正文，正文 `BreakAll` 保证长路径/无空格错误不溢出；不替换、不截断文本）。
  - `renderConsoleLocalBackendGuide(v M3View, actions M3Actions)`：从 `mygo.go` 内联本地引导原样抽出（token 级一致；文本/顺序/copy 回调/仅 `CopyEngineLaunch != nil` 才渲染按钮全部不变），供既有控制台与空态共用；命令段落加 `style.Font("monospace")` 满足规格 §136 等宽（审核 O-1）。
- 修改 `internal/ui/mygo.go`（raw +187/-199，`git diff -w` +16/-28）：`renderM3Root` 顶层 Column 的 topbar 下用 `ui.DynamicOn` 按 `m3ConsoleOnboardingActive(snapshot())` 选择 `onboarding` / `console`（仅两态键变化时重建；既有控制台 row 原样搬入闭包，仅缩进变化，不改内部结构与信号生命周期）；原内联 local 引导改调 helper。
- 修改 `internal/ui/console_preview_test.go`（+13/-4）：新增 `COAGENTS_UI_PREVIEW_EMPTY_OUT`，真实 `LocalEngine`（未 OpenWorkspace）+ `defaultM3Actions` 输出 1584×1067 空态 PNG；保留 local/engine 两 env；SKIP 文案更新。
- 新 `internal/ui/console_onboarding_test.go`（530 行 24480B，**9 个测试函数**）：
  - 守卫真值表：空/未知后端 false；15 个已有状态（Workspace、ActiveSessionID、ChatRunID、WorkspaceGroups、Sessions、Cards、Bubbles、QueuedInputs、Frozen、Running、DetailOpen、CardConfirm、CardSubmitting、RoleEdit、RoleDelete）→ false；Notice+StopBanner 仍 true；local/engine 空白 true。
  - 真实 LocalEngine 空态 Tester（1584×1067、1024×768）：局部化 lead/step desc 与「需 engine 后端」×2 可见且在窗内；不出现 engine-only 完整三步承诺 / 旧控制台内容（规则卡、角色团队、CLI 总览、`M3 群聊工作台`、`发送` 按钮、侧栏、`当前工作区：`）/假数据；三步标题在两种视口同一行从左到右、等高步骤卡标题对齐（Stretch），主标题不与步骤重叠；本地只读 callout 标题/说明/精确命令（等宽）/复制按钮在窗内。
  - 真实 LocalEngine + `initGitRepo` 空态输入路径并点击「打开工作区」→ 完整控制台恢复（工作区名/规则卡/角色团队/CLI 总览/输入坞；空态消失）；仅输入未点击不改投影。自定义 `ChooseWorkspaceFolder` 返回真实仓库→进入控制台（回调收到空当前输入一次）；取消（ok=false）不改输入/不打开/不写 Notice、留在空态。
  - 真实打开非 Git 目录失败→留在空态、真实 Notice 显示、不进入控制台；失败后通过「选择文件夹…」选真实仓库仍成功进入控制台。
  - 无 `ChooseWorkspaceFolder` 不渲染选择按钮；无 `CopyEngineLaunch` 不渲染复制按钮；无 `OpenWorkspace` 不渲染主按钮（三个按钮都条件化）；有 `OpenWorkspace` 时点击回调一次；注入复制回调点击恰一次、零 Engine 命令、不改投影/工作区（真实剪贴板写入与 Notice 由共用 helper 的既有 P56 真实 LocalEngine 测试覆盖；本轮未在空态单独接真实剪贴板）。
  - engine 形态空投影（`Projection{BackendKind:"engine"}`）：显示完整三步/engine lead 与 `Engine 后端`，不显示 LocalEngine 只读说明/命令/复制/“需 engine 后端”/“本地只读使用”；1024×768 下「打开工作区」在窗内；不出现旧控制台。
  - **最小窗口 640×560**：真实打开非 Git 目录失败后，真实 Notice 标题与正文在首屏窗内（`提示` y≈243；正文自 y≈268 起，3–4 行、完整落在 560 内，临时路径更长时行数可能增加；不滚动即可见），仍留在空态、不进入控制台。失败后主按钮下移到 y≈645，重试需滚动（delta TEMP 探针已实测滚动 + 真实仓库重试成功）。
  - 窄窗 640×800：关键标题/步骤/按钮不横向溢出、顶部不裁切（5 文本 X 在窗内、Y≥0）；复制按钮经纵向滚动可达并点击（注入回调一次）。
  - 切换覆盖：真实 LocalEngine 从空态打开真实仓库进入控制台（`DynamicOn` 键 onboarding→console）；未单独测“关闭工作区回到空态”的反向切换（审核 TEMP stub 探针已验证可切换并随后稳定）。
- 回归：既有 `TestConsole*`、`TestP53*`/`TestP56*`/`TestM3Root*` 等全部不变通过；除 `console_preview_test.go` 的 env 扩展外旧测试零改动、零断言弱化。

**技术栈：** Go 1.27.3、MyGo style/ui、`mygo-antdesign/v2`（ant）、既有 console 令牌与 `consoleBgCanvas/Surface/Raised/Border/...`。

**验收（本轮，最终树重跑）：**
- [x] `gofmt -w` 变更文件；`go build -buildvcs=false ./...`、`go vet ./internal/ui`、`git diff --check HEAD` 全 exit0；
- [x] `go test ./internal/ui -run '^TestConsole' -count=1 -timeout 4m -v`：**20 PASS（既有 11 + 新增 9）+ `TestConsolePreviewImage` SKIP**，exit0（逐项时长见 validation log）；
- [x] `go test ./internal/ui -count=1 -timeout 10m`（ok 37.003s）、`go test ./cmd/coagents -count=1 -timeout 5m`（ok 1.187s）PASS；wall 69.7s；
- [x] `round111-validation.log` 7112B/`9D44E75A017C18D0`：含**最终树 4 个 Go 源码/测试文件**字节+完整 SHA256（`console_onboarding.go` 9383B/`82CD4036…FBCF10E2`；`console_onboarding_test.go` 24480B/`63CC99B8…774A6643`；`mygo.go` 49216B/`78AF57DD…1C4A4B3BC`；`console_preview_test.go` 2994B/`5C38B0CC…157FD6315`）——修复审核 I-2“日志早于最终测试字节”，此日志晚于最后一次 Go 文件编辑（15:50:35 / 15:54:22）；
- [x] 三张 Tester 预览（空态 local + 已打开 local + engine 形态）人工检查（`round111-preview.log` 最终版已更新）：空态 91550B/`CA2CA70D71FEE4F5`、已打开 local 156174B/`5E1CD2C85E456B71`（等宽命令后重拍）、engine 142484B/`F73FD61C62F83E36`（与 Round110 逐字节一致）；空态 1584/1024/640×800/640×560 几何由测试断言；640×560 失败截图已人工查看（仅 TEMP，非交付证据）；
- [x] 全新只读 reviewer-r111 首轮 **不通过 0C/2I/3M/4O** → 已修 I-1（LocalEngine 条件化主文案+需 engine 标签+测试）、I-2（最终树重跑并含源码 SHA256 重录）、M-1（OpenWorkspace 按钮条件化+测试）、M-2（错误提示前移+自绘 BreakAll banner+640×560 测试）、M-3（注释收窄+残余登记）、O-1（等宽命令）、O-2（计划措辞）；delta 复核结论见下：
  - `reviewer-r111` delta：**通过（0C/0I）**——I-1、I-2、M-1、M-2 关闭；M-3/O-1/O-2/O-3 处置合理；delta 独立复跑 TestConsoleOnboarding 9 PASS、TestConsole 20 PASS + 1 SKIP、gofmt/build/vet/diffcheck exit0，源码/证据哈希与当前树一致；TEMP 探针验证 640×560 错误正文 x=62..578/y=267.6..324.2 全在窗内、140–142 runes 真实 Notice 在 640/1024/1280/1584 均无横向溢出、669 字无空格极端 Notice 也可 BreakAll 换行、等宽命令在长 `-dir` 路径下 640 4 行/1024 2 行/1280·1584 单行且不溢出。Delta Minor 已回填订正：plan 640×560 正文底边/残余措辞、preview log 时序措辞；无需再改代码/重拍预览。
- [x] 文档回填 HANDOFF §15.104、design §123、m3/m1 验收；证据 11 文件（新增空态 PNG）总字节/哈希；提交并尝试推送（结果见 `round111-commit-output.txt` / `round111-push-status.txt` / `round111-final-git-log.txt`，最终 11 文件总字节/哈希见 summary/obs 终稿）。

**已知不在本轮（登记残余）：** 规则抽屉/独立规则面板、角色/成员编辑抽屉或模态重构、360px 详情抽屉与 Esc/遮罩、消息气泡重排/空对话引导、侧栏/顶栏独立导航项、实例独立面板与扫描/手动添加（无后端能力，不伪造）、M1 换壳、终验数据面、全站空/错/加载态、动效/键盘/响应式全面验证、反向 console→onboarding 自动化、空态真实剪贴板自动化、640×560 无错误时主按钮首屏可见（y≈532..549）而错误条出现后主按钮下移需滚动重试（错误条本身首屏可见，delta 探针已实测滚动重试成功）；空态下 CLI 扫描状态/角色目录等非工作区信息暂不展示，打开工作区后恢复；顶栏右侧标签贴顶、复制按钮 Small 命中高度、B1/B2 既有残余保持；**上游 ant.Alert 观察**：mygo-antdesign v2.0.2 的 `ant.Alert` 在无 action 时正文列表未设 `min-width:0`/`BreakAll`，640×560 + 无空格长路径可把 title 容器扩到 596.7px（X=95→691.7 > 640）；本轮空态改用应用内自绘 `renderConsoleOnboardingBanner`（raised + BreakAll，未改库），未向 GitHub 提 issue 的原因：本会话 `gh auth status` 显示未登录任何 GitHub 主机（exit1），无法代为提交，已在 HANDOFF 记录最小复现供后续补报；真窗/CUA/真实模型/产品门未验，`m3.real-window` 与 `m1 real-*` 仍 BLOCKED。
