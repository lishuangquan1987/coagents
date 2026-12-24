# P3：真实 Runner/驱动接入 Engine/workbench 的最小可执行方案

> task-12 交付；只读架构研究结论，**本文只写方案，不包含实现**。
> 基线：`feat/coagents-plan` HEAD `178a390` + 工作树未提交 P2 改动（`internal/engine/start_rollback.go`、`internal/engine/commands.go`、`internal/engine/start_input_p2_test.go`、`internal/workbench/control.go`、`internal/workbench/backend.go` 及 workbench P2 测试）。行号按 2026-12-25 07:10–07:30（+08:00）读取时的工作树为准；P2 仍在并发修改，实施前先复核符号与行号。
> 范围：把真实 Runner/驱动接入 Engine/workbench，最终提供 `cmd/coagents -backend engine` 的 opt-in；**默认仍为 LocalEngine**；真实认证、真实模型、真实窗口未授权时保持 BLOCKED，不用夹具冒充。

---

## 1. 结论摘要

1. **P3 的落地顺序先打通「真实 Engine + workbench + 真实 AgentRunner」的只读对话链路**（P3a 驱动包抽取 → P3c 预检/映射 → P3d 启动/opt-in；P3b 事实回流可并行；analyst 只读、无写域、单默认成员/轮次），不改默认 `cmd` 行为；`-backend engine` 是 P3d 才出现的显式 opt-in，LocalEngine 与既有归档/CLI 保持不变。
2. 从 `ui.LocalEngine` 抽出纯驱动 bootstrap 到新包 **`internal/driverboot`**（不 import ui/engine/workbench）：校准清单加载与规范化、证书按入口匹配、`probeCandidate`、dsh permission modes、ACP argv 解析、managed bridge 入口查找、dsh/acp 驱动构造与 `Agents` 装配。**移动而不是复制**（`ui/engine_bridge.go` 的原有函数移除或变为一行委托），避免 LocalEngine 与 Engine 两条路径的证书/argv/权限语义漂移；UI 专属的 `DriverInstance → ui` 转换、`cachedACPDriverLocked`、归档逻辑留在 `ui`。
3. **`AgentRunner` 按实例 ID 取 agent**：`Agents` 的 key = discovery 实例 ID（即 `FrozenRole.AgentID`/binding `AgentID`），不是驱动种类。dsh 每个实例一个 `*dsh.Driver`（其 `RunWithFacts` 无共享可变运行态，可跨成员共享）；ACP 因 `Driver.runMu`/单个 `active`/单个 `lastCancel` 不能跨成员共享，`driverboot` 为每个 ACP 实例建一个 `acpInstanceAgent`，内部按 `MemberID` 持有独立 `*acp.Driver`，`RunWithFacts` 在 Run 前对 `req.SessionID` 调 `BindSession(req.SessionID, req.Cwd)`，Run 后取 `LastStopFacts()`。`AgentRunner` 仍只按 `spec.AgentID` 查 map，**去掉「只有一个 agent 时把它用于任意未知 AgentID」的兜底**（`delivery.go:43-47`）。
4. **workbench 启动前预检（§18）是 P3c 的核心**：`P2` 的 `buildStartPayload`/`continueSession` 目前只做角色模板/只读默认角色校验，没有实例、证书、driver argv、模型 capability、沙箱/审批的解析与校验。P3c 在 `session.start`/`session.continue` 提交前用 `driverboot.ResolveBindings`/`ValidateBindings` 把每个启用成员解析成 `AgentID(实例 ID)/Driver(驱动 ID)/Entry/EntryVersion/Model`，再调 `roles.ValidateEntryBinding`；**所有启用成员**（含 coder/reviewer）都必须可解析可证明可用，失败在任何磁盘/会话状态产生前拒绝，草稿保留；绝不回退 NoopRunner 或换厂商。
5. **当前生产环境真实可用性事实（不可绕过）**：
   - dsh：`available` 需要真实校准证书（`calibration.Manifest.CertifiedAvailable`，`manifest.go:174-207`）+ 入口/版本匹配（`dsh/probe.go:128-170`、`discovery/resolve.go:146-149`）；`RunWithFacts` 还要求 `VerifiedManifest` 通过且 `PermissionModes[role.Sandbox]` 非空（`dsh/run.go:74-87, 142-157`）。`PermissionModes` 目前只有 `LocalEngineOptions.PermissionModes` 一个来源（`engine_bridge.go:42-43, 825-833`），`cmd/coagents` 没有传也没有配置来源 → **今天命令行/桌面即使有证书也跑不了 dsh 沙箱请求**；P3d 必须补显式来源（建议 `COAGENTS_DSH_PERMISSION_MODES`），未声明/pending 一律拒绝。
   - ACP：`LocalEngine.probeCandidate` **从不调用 `Handshake`**，找到桥接也固定 `HandshakeOK=false / Status=pending-driver`（`engine_bridge.go:367-376`）→ 生产 discovery 永远不会把 ACP 标 available；即使强制标 available，`acp.initializeWithPolicy` 把 `Caps.Sandbox` 硬编码 false（`acp/agent.go:312`），而内置三角色 sandbox 都非空，`acp.Run` 会在 `agent.go:542-546` 拒绝；read-only 还会强制 `WriteFiles=false/Terminal=false`（`agent.go:547-551`），但内置 reviewer 的交付物是 `outbox/review.json`（`roles/builtin/reviewer.toml:9,26-27`）。因此 **P3 只完成 ACP 的 argv 解析/驱动构造/拒绝路径**；真实 ACP 运行另立门（BLOCKED），不能宣称可用。
   - 本机现状（HANDOFF §3 第 4 条）：只有 `dsh 0.3.0-rc.4`，`pending-driver`（无校准证书），claude/codex/reasonix 不在 PATH；因此真实 `-backend engine` 在本机应**明确非零退出并列出原因**（无可用驱动/无证书/无 PermissionModes），而不是打开一个用 NoopRunner 假跑的窗口。
6. **事实回流缺口的最小解**：不改 `StepEvent` 形态、不新增事件类型。给 `internal/agent` 增加可选接口 `FactsAgent`（`RunWithFacts`）与 `LastStopFactsAgent`（`LastStopFacts`）；`AgentRunner.Run` 优先 `RunWithFacts`，否则 `Run` + 可选的 `LastStopFacts`；把结果填进**已存在的** `StepResult.StopFacts`，`Delivered` 在 P3 保持 false（无真实回执就不伪造），`ReviewRaw` 不由 AgentRunner 伪造。`launchStep` 的终结事件已把 `StopFacts/Delivered` 放顶层、`ReviewRaw/ExitCode/Artifacts` 放 `Data`（`delivery.go:294-350`），`finishStep` 已消费它们（`delivery.go:468-477, 527-529, 703-754`）；`EvProgress` 原始事件已由 AgentRunner → `recordProgress` 落 `events.jsonl`（`progress.go`）。
7. **真实 reviewer 的 `review.json` 最小修复**（P3b，engine 一处）：`finishStep` 的 `StepKindReview`/`StepKindRepair` 分支目前只看 `ev.ReviewRaw`,`meta.ReviewRaw` 再退 `ev.Final`（`delivery.go:711-715, 738-741`），没有用已收集的 outbox 产物；而 `outboxReviewIfPresent(meta.Artifacts)` 在 initial/rework 分支已用（`delivery.go:797-805, 817-823`）。给 review/repair 分支补同一 fallback 后，真实 dsh reviewer 写 `outbox/review.json`（或 ACP 写 outbox）才能被 Engine 接纳；**注意** `collectStepOutbox` 对 `review.json` 先做 schema 校验，非法 outbox review 会直接 `needs-human`（`delivery.go:1687-1689, 1719-1725`），绕过「同会话一次协议纠错」——该差异要写清，不能冒充纠错路径。
8. **worktree**：Engine 只预建 **mission** 分支/worktree（`engine/publication.go:1170-1232`），不创建成员 worktree；P2 workbench 把所有成员 binding 的 `Cwd/Worktree` 设为会话目录 `dir`（`control.go:444-462,529-534`），所以 **P3a 只读 analyst 直接在用户工作区目录运行**（无写域、ActionPlan `Complete=true, Keys=nil`），不伪造成员隔离；真实写步骤需要成员 worktree（`worktree.NewManager`+`CreateMemberWorktreeAt`，`manager.go:260-342`），属于 **P4 的写链路**（P3b 只准备事实回流/审阅产物读取，不实现 worktree/plan），依赖 `packages.submit`/plan 生成/写 ActionPlan/审阅派发（当前无生产调用者：`enqueueReviewForPackage` 只有定义，`scheduler.go:319`；`Submit` 未接 `packages.submit`，`workbench/backend.go:298-304`）。若后续在 `session.start` 内预建成员 worktree，必须同时扩展 `start_rollback`（`start_rollback.go:50-83,139-172`）清理新建的成员分支/worktree。
9. **启动/恢复/锁**：只允许一条启动路径 `workbench.OpenEngineApp`：`runlock.Acquire(数据根)` → `store.Open` → `driverboot` 发现/Agents → `AgentRunner` → `engine.NewEngine`（内部**唯一一次** `loadFromDisk`，`engine.go:212`）→ `workbench.New` → `M3Controller`。`workbench.New` 只包装已有 `*engine.Engine`，不二次加载（`workbench/backend.go:259-286`）；`-backend engine` 不实例化 `LocalEngine`，也不实例化 `SessionService`/`RecoveryService`，避免三套世界并发写同一根。当前任何地方都没有跨进程锁（只存在注释，`run_archive.go:54-55`、`engine_bridge.go:82-83`）；新增 `internal/runlock`（OS 文件锁自动随进程释放）+ `cmd/coagents` 的桌面单实例锁（`<GlobalDir>/locks/desktop.lock`，两种后端都取）不是可选项，是 P3d 必须项。`engine.loadFromDisk` 会把 `queued` 步骤重新入队（`engine.go:517-524`），真实 Runner 下首次命令/事件即可触发自动启动——需 `Config.DisableAutoResumeQueued`（默认 false 保持既有测试；`-backend engine` 设 true，载入时把旧 `queued` 归为 interrupted/交人，不自动调模型）。
10. **切片**：P3a 驱动包抽取（与 P3b 可并行）→ P3b AgentRunner 事实回流 + Engine fail-closed（`delivery.go`/`agent`）与 P3d 启动/锁（`engine.go`/`cmd`）可分别动不同文件，但都在 `internal/engine` 包，建议串行合并；P3c workbench 预检/详情事实映射（依赖 P3a API，且必须等 P2 task-10 的未提交 workbench 改动落地后再改，避免冲突）；P3d 依赖 P3a/P3c；P3e 真实模型/窗口验收 BLOCKED，只登记、不伪造 PASS。

---

## 2. 现状与缺口

### 2.1 `ui.LocalEngine` 中可抽出的 driver bootstrap

`LocalEngine` 实际字段（`internal/ui/engine_bridge.go:84-96`）：`opts`(86)、`globalDir`(87)、`driverRoot`(88)、`proj`(89，含 `proj.Discovery.Instances`)、`acpDrivers`(93)、`certs`(94，任务书里的 "e.certificates" 实为 `e.certs`)、`gate/gateErr`(96-97)。`NewLocalEngine` 在 `128-192` 行完成默认目录/证书/扫描器/角色模板初始化，其中 `certs: loadCalibrationManifests(opts.Manifests, opts.ManifestDir, globalDir)` 在 155 行。

| 现有符号（`internal/ui/engine_bridge.go`） | 行号 | 依赖字段/调用 | 抽到 `driverboot` 后建议签名 | 备注 |
| --- | --- | --- | --- | --- |
| `loadCalibrationManifests` | 219-287 | 参数 `explicit, manifestDir, globalDir`；读 `calibration/manifest.json` 与 `<driver>/manifest.json`；只保留 `CertifiedAvailable()==nil` | driverboot 包内 `loadCalibrationManifests(explicit, manifestDir, globalDir) map[string]*calibration.Manifest`，由 `New` 调用 | 扫描 `GlobalDir/calibration` 与 `~/.coagents/calibration`；绝不生成证书 |
| `normalizeCertDriverID` | 289-301 | 只读 `m.Driver` | 同上包内未导出 `normalizeCertDriverID` | dsh/claude/codex/reasonix 别名归一 |
| `certForDriverLocked` | 303-316 | `e.certs` + `entryPath`；要求 `EntryArgv[0]` 与入口同文件（`sameFilePath`） | `(*Boot).CertFor(driverID, entryPath) *calibration.Manifest` | 入口不匹配绝不冒用其他入口证书 |
| `sameFilePath` | 318-325 | 纯函数 | 包内未导出，保留语义（Windows `EqualFold`） | 与 `dsh.canonicalPath` 类似但保留原有比较口径 |
| `probeCandidate` | 328-377 | `e.certs`/`opts.PermissionModes`；dsh: 构造 `dsh.NewDriver` + `Probe`；ACP: 执行 CLI `--version`、`bridgeExecutableForVendor`、`LookPath`、`bridgeProbeVersion` | `(*Boot).ProbeCandidate(ctx, vendor, driverID, path) (agent.ProbeResult, error)` | 保持 `LocalEngineOptions.Prober` 注入能力：`Scanner(cands, prober)` 在 prober 为 nil 时用该方法 |
| `bridgeExecutableForVendor` / `bridgeProbeVersion` | 379-398 | vendor 名称；5s 超时 `--version` | 包内未导出 | 行为不变 |
| `dshPermissionModesLocked` | 825-833 | `e.opts.PermissionModes`；过滤空值、复制 | `(*Boot).PermissionModes() map[string]string`（每次返回副本） | 绝不从字符串猜 preset |
| `buildACPCommandLocked` | 886-924 | 读 `COAGENTS_ACP_COMMAND`（`strings.Fields`，既有行为）；遍历 `e.proj.Discovery.Instances` 的 `DriverID/Bridge`；`driverinstall.NewManager(e.driverRoot).Active(driverID|"acp-bridge")`；PATH 桥接名 | `(*Boot).ACPCommand(driverID string, instances []discovery.Instance) (argv []string, source string)` | 优先序严格保持 env → instance.Bridge → managed active/<id>.json → PATH；`discovery.Instance.Bridge` 在生产 discovery 里常是哨兵值 `"acp-bridge"`（`resolve.go:134`），第 2 步多数场景无实际路径；保留行为、只记录 |
| `findBridgeEntryInDir` | 926-946 | `os.ReadDir` 找非隐藏、含 acp/bridge 的可执行文件 | 包内未导出 | managed 目录入口发现 |
| `cachedACPDriverLocked` | 835-843 | key=`sessionID|driverID|argv`，缓存 `*acp.Driver` | **不搬**：UI 每会话缓存语义与 Engine 的按实例/按成员池不同 | 留 `ui`；Engine 侧由 `acpInstanceAgent` 管理 |
| `newScannerLocked` | 201-216 | `opts.Prober`、`e.certs`、`globalDir` → `discovery.NewScanner` | `(*Boot).Scanner(cands []discovery.Candidate, prober discovery.Prober) *discovery.Scanner` | 供 LocalEngine 与 Engine 启动共用；Engine 启动还要 `Discover(ctx, autoScan)` |
| `fromDiscoveryInstances` | 400-411 | `discovery.Instance → ui.DriverInstance` | **不搬**：UI 投影映射留在 `ui` | workbench 自己转换为 `ui.DiscoveryProjection` |
| `dsh/acp 驱动构造` | 741-753 | dsh: `dsh.NewDriver(dsh.Config{EntryPath, PermissionModes, VerifiedManifest})`；acp: `acp.NewDriver(acp.Config{Command: argv})` | `(*Boot).BuildAgents(instances) (map[string]agent.Agent, error)` | 条件见 §4.1；LocalEngine 继续保留自己的构造（也可改为共用 `BuildOne` 以减重复） |
| `NewLocalEngine` 默认目录解析 | 129-147 | `discovery.GlobalDir()` 兜底、`os.UserConfigDir()/Coagents/drivers`、`opts.PermissionModes` 默认空 map | `driverboot.New(Options{GlobalDir, DriverRoot, PermissionModes, Manifests, ManifestDir})` | `LocalEngineOptions` 可以保留原字段，内部 `boot := driverboot.New(...)` |

**移动策略**：先做行为不变重构（P3a）。`LocalEngine` 结构体把 `certs` 换成 `boot *driverboot.Boot`（或保留 `certs` 但由 boot 提供，减少 diff 均可，建议一步换掉），`globalDir/driverRoot/opts/proj/acpDrivers/gate` 留在 `ui`。`probeCandidate` 通过 `Boot` 取证书与权限映射后调用，移除 `e.mu` 依赖（Boot 内不可变 map + 内部只读）。`buildACPCommandLocked` 由 `LocalEngine` 把 `[]DriverInstance` 转成 `[]discovery.Instance`（至少带 `DriverID/Bridge/Vendor/Path`，因为该函数只用 `DriverID`/`Bridge`）再调用 `Boot.ACPCommand`。**不要复制到 driverboot 后 ui 仍保留一份**：证书/argv/权限规则若两处实现，后续必然一个修了另一个没修。回归风险：ui 现有测试没有直接引用这些未导出函数，它们通过 `m1_test`/`m3_action_test`/`reopen_test` 等间接覆盖；P3a 必须跑完整 `go test ./internal/ui -count=1` 与 `go test ./cmd/... -count=1`。

### 2.2 dsh / ACP 真实可用条件与现状

| 能力/条件 | dsh | ACP | 对 P3 的要求 |
| --- | --- | --- | --- |
| discovery 何时 `available` | `discovery.resolve.go:146-149`：`HandshakeOK && RuntimeOK && certVerified` | 同样公式，但 `LocalEngine.probeCandidate` 从不 `Handshake`，`HandshakeOK=false`（`engine_bridge.go:367-376`）→ 生产发现永远 pending | 预检只认 `Status==agent.AgentAvailable`；阻塞/未安装/pending 一律拒绝并列原因，绝不标 available |
| 校准证书 | `dsh.NewDriver.Config.VerifiedManifest`；`Probe` 校验 `Validate`/`EntryArgv[0]` 同入口/`Version` 相同/`CertifiedAvailable`（`dsh/probe.go:128-170`）；`RunWithFacts` 再验（`run.go:74-87`） | 同样需要证书；但 `LocalEngine` 的 ACP probe 不查证书也不握手；没有真实 ACP 校准路径 | `Boot.CertFor(driverID, entry)` 必须非 nil 才可用；dsh 的 `VerifiedManifest` 就是该证书；ACP `BuildAgents` 也要证书匹配 argv[0] |
| 沙箱/权限 | `Caps.Sandbox=true` 仅当 help 有 `--permission-mode` 且 `PermissionModes` 非空或清单 sandbox supported（`dsh/probe.go:106-110`）；`RunWithFacts` 要求映射非空（`run.go:147-157`）；**dsh 只在模型回合前过 Gate（`run.go:53-68`），实际工具不受 Engine 逐工具门**，read-only 安全依赖 preset 语义 | `Caps.Sandbox` 永远 false（`acp/agent.go:312`）；内置角色 sandbox 非空 → `Run` 必拒绝（`agent.go:542-546`）；read-only 强制关闭 host 写/终端（`547-551`） | P3a/P3b 预检：`role.Sandbox!=""` 时 dsh 必须有对应非空 preset 且 `Caps.Sandbox`；ACP 因 `Caps.Sandbox=false` 对内置角色必然拒绝。**不得把 dsh 的 preset 映射说成逐工具强制** |
| 模型 | `Caps.ModelOverride=false`（`probe.go:93-101`、`applyManifestCapabilities` 191-193）；`RunWithFacts` 显式 Model 非空即 `ErrModelOverrideUnsupported`（`run.go:113-117`） | 仅在 `session/new`/`session/load` 响应有 `category=="model"` 的 configOption 时才有 ModelOverride（`agent.go:821-864`）；发现实例的 `Caps.ModelOverride` 在 probe 阶段不可得 | 预检对 `Mode=="pick"` 要求实例 `Caps.ModelOverride` 且 Selected 在 Models 列表（含目录校验见 `roles.checkInstancePolicy` 583-626）；dsh 显式 pick 一律拒绝；follow 传空 Model |
| 审批 | headless 只能 `never`（`run.go:130-141`） | `Ask` 需 `RequestApproval` 回调；当前 `LocalEngine` 零值配置无回调 | 预检对 dsh 的 `role.Approval=="ask"` 拒绝；ACP 的 ask 不在 P3 开放 |
| 续跑 | `--session-id` + 必须原 Cwd（`run.go:118-129`），无 `BindSession` | `BindSession(sessionID,cwd)` 记录 cwd；resume 前查 `lookupSessionCwd`、跨 cwd 拒绝（`agent.go:553-565, 102-125`）；新会话成功后自动绑定（`agent.go:828`） | P3c 必须保证 `StepSpec.BackendSessionID` 与 `StepSpec.Cwd/Worktree` 组合是创建时 cwd；ACP 池在 `RunWithFacts` 里对 `req.SessionID` 先 `BindSession(req.SessionID, req.Cwd)`（等价 `LocalEngine.startRun:811-817`）；dsh 由驱动自身校验 cwd |
| ACP HostPolicy | — | `LocalEngine.cachedACPDriverLocked` 只传 `Command`（`engine_bridge.go:840`）→ `ReadFiles/WriteFiles/Terminal=false`；`acp.startSession` 用零值策略（`host.go:201-213`）。即使将来标 available，也读不了/写不了 host 文件 | P3a 不改 ACP HostPolicy（不打开新的权限面）；ACP 真实启用需独立切片：握手探针 + 证书 + sandbox 语义 + 对 read-only outbox 的受控放行，全部 BLOCKED |
| 真实事件/写观察 | `tool_call` 的 `Event.Tool` 是工具名（`dsh/run.go:547-556, 567-573`），`AgentRunner` 的 `isKnownWriteTool` 可推断写入 | ACP `tool_call` 的 `Event.Tool` 设置的是 `ub.ToolCallID`，标题在 `Text`（`acp/agent.go:655`），`isKnownWriteTool(ev.Tool)` 基本不会命中；`sessionUpdateBody` 未解析 `kind` | P3a 只读不依赖 WriteState；P3b/P4 若声称 `WriteState=written`，必须补 ACP 工具名/种类证据，否则保持 Unknown，不猜测 |
| 额外事实来源 | `dsh.Driver.RunWithFacts`（`run.go:39-441`）返回 `agent.StopFacts` | `acp.Driver.LastStopFacts()`（`agent.go:83-87`），每次 Run 开始重置（`490-493`），Run 的 defer 结算（`684-700`）；另有 `Cancel`（`341-376`） | 见 §4.2；ACP 的 `lastCancel` 是单值，**每成员独立 driver** 才能无歧义取回 |

补充事实：`discovery.Instance`（`discover.go:31-52`）含 `ID/Vendor/DriverID/Path/Version/Status/Models/Caps/Bridge/...`；`roles.Instance`（`roles.go:49-54`）只含 `ID/Status/Caps/Models`；`roles.ValidateEntryBinding`（`512-581`）按 `ModelChoice.InstanceID`→`AgentID`→`role.AgentID` 取实例 key（`583-626`），所以解析后的 binding 必须把 `ModelChoice.InstanceID` 归一为**实例 ID**。`Instance` 的 `DriverID` 是种类（`dsh-native`/`acp-claude` 等），`AgentID` 是实例 ID；当前 `SessionBinding`（`agent/contracts.go:58-66`）没有 `Entry/EntryVersion` 字段，`cmdSessionStart` 用 `mb.Entry = firstNonEmpty(mb.Entry, b.Driver)`（`commands.go:243`），因此 `StepSpec.Entry` 事实上常是驱动种类的副本，**不能当入口路径用**；预检与驱动构造以 discovery 实例为准。

### 2.3 `AgentRunner` 回流缺口（当前仅返回 SessionID/Final/Err/ExitCode/WriteState/Cwd）

| 事实 | 当前状态（符号/行号） | 消费者/落盘路径 | P3 最小处理 |
| --- | --- | --- | --- |
| 原始事件流 `EvProgress` | **已存在**：`AgentRunner.Run` 对所有 `agent.Event` 发 `EvProgress{Data: mustJSON(ev)}`（`delivery.go:97-102`）；`handleStepEvent` 只走 `recordProgress`（`408-411`），`buildProgressRecord` 还原 `agent.Event` 并脱敏、保留 `Truncated/Data/tool`（`progress.go:16-79`），失败计数 `events.progress.failed` | `events.jsonl`；`DetailReader.Detail`（`detail.go:346`） | 沿用；P3 不把工具原始输出塞进 `ReviewRaw`/feed |
| `SessionID` | 已回传：`o.res.SessionID` → `StepResult.SessionID`（`delivery.go:113,298`） | `finishStep` 写 `step.ResultSessionID`（`512-514`）；正常成功时写回 session `Bindings[member].BackendSessionID` 并 `persistSession`（`659-683`）；`launchStep` 下次从 binding 带入（`178-184`） | 保持；ACP 另需 `BindSession`（见 §4.1）；不把 `ResultSessionID` 当停止证明 |
| `StopFacts` | **缺口**：`AgentRunner` 从不设置 `StepResult.StopFacts`（`112-120`）；真实 dsh 返回 facts 被丢弃，ACP `LastStopFacts` 从未取 | `launchStep` 把 `res.StopFacts` 放终结事件顶层（`298`）；`finishStep` `468-477` 合并并 `RecordStopFacts`；取消分支 `544-565` 以 `ProvenStopped()` 决定是否解锁/释放；`EvStopFacts` 处理器 `435-447` | 用可选接口取回并填 `StepResult.StopFacts`；只在有本轮观测（`ObservedAt` 非零）时采纳；`Requested` 仍只能由 Engine 的取消意图置真（`recordStepStopFacts` 905-906 已强制） |
| `Delivered` | **缺口/不可伪造**：`StepResult.Delivered` 字段存在（`state.go:158`）但 AgentRunner 永远 false；dsh/acp 目前没有「prompt 送达」回执 | `finishStep:527-529` 置 `step.Delivered`；rework 的 `PendingRework.Delivered`（`418-423`）、`confirmReworkConsumed`（`1189-1199`）、`settlePendingReworkAfterNoWrite`（`1202-1236`）；`EvDelivered` 处理器 `417-425` | P3 保持 false，不 emit 假 `EvDelivered`；正常完成的 rework 不依赖 Delivered 也会消耗轮次（`confirmReworkConsumed`），失败/未写路径保持保守（可能要求人工重试）；将来某驱动有真实回执再引入可选接口 |
| `ReviewRaw` | **缺口**：`AgentRunner` 不设置；`agent.Result` 无字段；`StepResult.ReviewRaw` 只有测试/自定义 Runner 填（`state.go:160`） | `launchStep` 放 `Data.reviewRaw`（`300-310`）；`finishStep` `firstRaw(ev.ReviewRaw, meta.ReviewRaw)`（`703-754`、`838-843`）；`outboxReviewIfPresent` 读收集后的产物（`845-855`） | P3b 在 `StepKindReview`/`StepKindRepair` 分支补 `outboxReviewIfPresent(meta.Artifacts)` fallback；其余仍可退 `ev.Final` 由 `verdict.ValidateReview` 校验；不从散文伪造 ReviewRaw |
| `WriteState` | 部分：dsh 工具名可推断（`delivery.go:84-95` 的 `EvWriteObserved` + 终态 112-119）；ACP 工具事件用 ToolCallID 导致推断失效（见 §2.2）；取消时强制 Unknown（`117-119`） | `finishStep` `519-526`；取消停止证明 `547`；rework 轮次 `755-786`；`EvWriteObserved` `426-434` | 不改语义：无证据保持 Unknown；不得把「进程退出」当写入/停止证据；ACP 写推断列入 P3b/P4 风险 |
| 其他 `StepResult` 字段 | `Cwd` 已填（`115`）；`Entry/EntryVersion/Artifacts/ColdStarted/ErrKind` 由 launchStep 自行填（`Entry/EntryVersion` 来自 spec；`Artifacts` 由 outbox 收集覆盖；`ColdStarted` 当前 AgentRunner 不产生） | `finishStep` 的 `Data` meta 解析（`480-489`） | 不需要 AgentRunner 动 |

**结论**：最小改法是「填满 `StepResult` 已有字段」而不是新增 `StepEvent` 类型。`launchStep` 已经完成 `StepResult → 终结 StepEvent` 的映射；额外在 AgentRunner 里 emit `EvStopFacts` 会在 `finishStep` 之前触发一次 `unlockMemberIfStopped`/`RecordStopFacts`，再在 `finishStep` 合并一次，既无必要又引入竞态（尤其 `EventStopFacts` 会调 `scheduleAfterChange`）。`EvStopFacts`/`EvDelivered` 保留给外部或未来异步事实源。

### 2.4 Worktree / 写链路缺口

- `Engine.initRunMission`（`publication.go:1170-1232`）只创建/核验规范 mission 分支 `refs/heads/coagents/<runID>/mission` 与 `<repo>/.coagents/worktrees/<runID>/mission-wt`，写入 `RunState.MissionDir/BaseOID`（`1230-1231`）；对非规范 `MissionRef`（如 `refs/heads/main`）直接返回（`1198-1200`），失败路径也**静默返回**（不报错），`prepareRun` 仍继续（`commands.go:485`）。写链路若要使用 mission/worktree，必须先确认 `st.MissionDir != "" && st.BaseOID != ""`，否则拒绝，不要退化为在用户工作区直接写。
- **没有任何 Engine 代码调用 `CreateMemberWorktree*`**（全仓 grep 只有 `worktree/manager.go:308-342` 定义与 worktree 测试）。`SubmitPackagesPayload.Worktrees`（`state.go:318`）可由调用方传入；`registerPackages` 使用 `worktrees[wp.ID]` 或 `sess.Bindings[assignee].Worktree` 或 `st.Cwd`（`commands.go:694-695, 707-717`）。当前 workbench 不创建 packages，也不传 Worktrees。
- P2 workbench 的 binding 全部 `Cwd: dir`（`control.go:457-459`），首步 `StepSpec.Cwd=firstNonEmpty(binding.Cwd, sess.Dir)`、`Worktree=firstNonEmpty(binding.Worktree, binding.Cwd, sess.Dir)`（`commands.go:365-370`）。所以 **P3a 的只读 analyst 直接在 `dir` 中运行**；mission worktree 虽然会被 `initRunMission` 创建，但首步不使用它。
- 写链路依赖链（当前都未接线到 workbench/UI 生产路径）：
  1. `buildStartPayload` 显式拒绝非只读默认角色（`control.go:519-521`）；
  2. `continueSession` 只允许默认角色的只读成员（`control.go:541-565, 655`）；
  3. 没有用户任务 → `plan.json` → `packages.submit` 的生产链路（`verdict.ValidatePlan` 未接；`enqueueReviewForPackage` 无调用者，见 `scheduler.go:319`；`Submit` 对 `packages.submit` 等返回 `ErrCommandNotWired`，`backend.go:298-304`）；
  4. 写者 worktree 预建 + 回归清理 + 审阅 detached worktree（`CreateReviewerWorktree`，`manager.go:344-345`）均未接；
  5. 审阅通过的自动合并需要 `ReviewShards` 配置与 `cmdSubmitReviewGated`（`publication.go:2020`）；P2 的 `WorkMerge:"manual"`（`control.go:531`）使自动合并路径保持 manual。
- 因此 P3 必须明确：**P3a 只读对话可先打通；写工作包/合并/人工动作属于 P4 及之后**。P3b 只做事实回流与审阅产物读取的 Engine 侧准备（可单独用脚本 Runner/测试覆盖），不宣称完成写工作流。
- 预建成员 worktree 的最小落点（供 P4 参考，不在 P3a 实施）：在 `prepareRun` 的 `initRunMission` 之后，对 `sess.Bindings` 中非 read-only 成员用 `worktree.NewManager(ctx, repo, runID, st.BaseOID).CreateMemberWorktreeAt(ctx, string(member), st.BaseOID)` 创建，并把路径写入 step 的 `Worktree/Cwd`（通过 `Worktrees` map 或更新 binding）；同时在 `startRollback` 捕获并清理本次新建的成员 worktree/分支。注意 `SessionState.Bindings` 只有一套 `Cwd/Worktree`（`state.go:416-430`），按 run 变化需谨慎，别让旧 run 的 resume cwd 被覆盖。

### 2.5 启动、恢复与单实例锁现状

- `engine.NewEngine`（`engine.go:169-219`）：`ScopeDir` 默认 `<Store.Root()>/scope-barriers`（`181-184`）；`NewScopeManager`（`185`）；`loadFromDisk`（`212`）；`rebuildProjection`（`216`）；`go loop()`（`217`）。`Config.Runner == nil` 时静默用 `NoopRunner`（`173-176`）；`NoopRunner` 在 `engine.go:66-71`；全仓只有 `internal/workbench/cache_internal_test.go:33` 用 `engine.New(st, nil)`。
- `loadFromDisk`（`413-526`）恢复会话/run/ledger；`running`/`cancelling` → `StepInterrupted` + `NeedsHuman` + 确定性 feed（`454-472`）；**把 `queued` 重新 `enqueueStep`（`517-524`）**；`loop` 本身只在 `cmdCh/evCh` 到来时调 `handleCommand`/`handleStepEvent`，而 `handleCommand` 末尾 `scheduleAfterChange()`（`commands.go:87`），所以重开后第一条命令/事件就能启动恢复出来的 queued 步骤（真实模型调用！）。既有测试 `hardening_test.go:230-284` 明确依赖这种「依赖发布后恢复的排队步骤被准入」行为，所以只能加配置开关（默认保持旧行为），不能直接改默认。
- `workbench.New`（`backend.go:259-286`）只做参数校验与 Backend 构造，不打开 store、不恢复；`OpenEngineApp` 必须只调用一次 `NewEngine`，并让 `workbench.New` 复用该实例。
- `workbench.Backend` 目前没有 driver boot/discovery 解析字段；`WithDiscovery` 只是注入静态 `ui.DiscoveryProjection`（`backend.go:245-248`）；`Discover` 不会自动刷新（`rescan` 未接线）。
- 全仓无跨进程锁/租约（搜索只找到注释：`run_archive.go:54-55`、`engine_bridge.go:82-83`）。`driverinstall.Manager.AcquireLease/ReleaseLease`（`stage.go:147-191`）存在但生产路径从未调用；`buildACPCommandLocked` 只读 `Active()`（`engine_bridge.go:906-913`），运行期间受管 bridge 仍可能被卸载/替换。
- `LocalEngine` 的归档在 `<GlobalDir>/runs`（`run_archive.go:303-308`），默认 `GlobalDir=~/.coagents`（`NewLocalEngine:129-136`；`discovery.GlobalDir` 在 `cache.go:18-24`）；`cmd/coagents` 不传 GlobalDir/DataRoot，`coagents-cli run/sessions` 直接用 `ui.NewLocalEngine`（`cmd/coagents-cli/main.go:205,233`）。`-backend engine` 必须有独立的 Engine 数据根（建议 `%APPDATA%/Coagents/engine`，macOS `~/Library/Application Support/Coagents/engine`，Linux `~/.config/coagents/engine`），并明确**不迁移/不读取 LocalEngine 归档**。
- `ScopeDir` 对齐：LocalEngine 默认 `<GlobalDir>/scope-barriers`（`engine_bridge.go:170-173`），Engine 默认 `<Store.Root()>/scope-barriers`（`engine.go:181-184`）。建议 `OpenEngineApp` 给 `engine.Config.ScopeDir` 显式传 `<GlobalDir>/scope-barriers`，让两个后端顺序切换时共享 tombstone；代价是必须用桌面单实例锁防止两个进程并发写同一 BarrierStore（BarrierStore 的 `barrierDirLock` 仅进程内互斥，见 `stop.go:183-208`）。
- `SessionService`/`RecoveryService`（`session.go:98-103,105`、`recovery.go:119-126`）是被测试/库 API 使用的另一套恢复世界，`NewEngine` 不调用它们；P3d 的 `OpenEngineApp` 不得同时调用它们。

### 2.6 Workbench P2 控制面现状（与 P3 的接口）

- `Backend` 定义与 `New`/`Option`：`backend.go:79-112, 214-286`；`Submit` 仅接 `open-workspace/new-session/set-default-role/set-model/set-driver/close-draft/submit-input/start/cancel`（`298-322`）；其余（`rescan/skip-scan/add-manual/install-bridge/retry/rework/set-rules/...`）返回 `ErrCommandNotWired`。
- `buildStartPayload`（`control.go:481-536`）：`roles.LoadAll` → 过滤 Disabled → `roles.Freeze` → 默认角色必须存在且 `Sandbox=="read-only"`（`519-521`）→ `buildSessionBindings`（`444-462`）→ `FrozenRules{ID,Roles,Binding,Merge:"manual"}` → `StartSessionPayload{Dir,Cwd,Repo,MissionRef,DefaultRole,GroupName:"coagents",WorkMerge:"manual",FrozenRules,Bindings,UserInput,Prompt,MemberID,ActionPlan}`。只生成只读空写计划（`525-528`）。
- `buildSessionBindings`：`Driver: f.AgentID`（或默认成员的草稿 `driverID`），`AgentID: f.AgentID`，`ModelChoice: f.Model`（默认成员若草稿给了非空 Model 则 `pick`，`InstanceID` 可能填成 `driverID` 甚至驱动种类）；**非默认成员的空 agent 不会继承默认实例**；`ModelChoice.InstanceID` 可能不是合法实例 ID。
- `continueSession`（`651-674`）：只传 `ContinuePayload{UserInput,Prompt,MemberID}`，无 ActionPlan（Engine 对只读成员自动空计划，`commands.go:530-535`）；`runHasInFlightWork` 拒绝运行中再提交（`568-583, 652-654`）。
- `cancelRun`（`680-756`）：按 `runId`（`Fields["runId"]`）或活动会话选 run，对 `queued/running/cancelling` 的 step 逐个发 `step.cancel`（`wbCommandID` 确定性 ID，`760-768`）；`submitEngineCommand` 只对「缓存失败重放」换 attempt ID（`776-784`）；`commandFailure` 把 `Accepted=false` 也转为错误（`788-799`）。
- 角色/详情读侧：`M3SessionFeed`（`411-...`）、`M3StepDetail`（`542-...`）、`M3StepPrompt`（`647-...`）、`M3SessionDetail`（`490-...`）；`mapRun` 对 Caps/Final/Events/停止字段保守留零（`733-739` 注释），`stepDetailLive` 注释明确「Engine StopFacts 尚未映射，保守留零」（`1009-1010, 1011-1031`）。P3c 只补 StopFacts 映射；claims 的重试/打回仍按 P2 禁用（`1087-1119`）。
- `Backend.Projection` 返回的 `SessionProjection.DriverID` 来自 `bind.Driver`（`defaultMemberFacts`，`857-873`），所以解析后 `Driver` 应存实例的 `DriverID`（种类）；`AgentID` 在 UI 不可见也无妨。

---

## 3. 最小可执行切片

> 约定：每个切片可独立提交、独立审核；无真实模型/窗口调用；测试用 `store.Open` 临时根 + 真实 Git 临时仓库 + 脚本/Fake `agent.Agent`。真实认证/模型/窗口只在 P3e 显式验收，未授权则 BLOCKED。写集按文件列出；标「并行」的切片文件互不重叠可同时开工，但同包（internal/engine）改动建议串行合并。

### P3a：抽出 `internal/driverboot`（行为不变重构）

- **目的**：LocalEngine 与 Engine 共用同一套 dsh/acp bootstrap、证书匹配、PermissionModes、ACP argv 解析；不改变 LocalEngine 行为。
- **写集**：
  - 新增 `internal/driverboot/boot.go`（`Options/Boot/New/CertFor/PermissionModes/Scanner/ProbeCandidate`）、`certs.go`（`LoadCalibrationManifests`/normalize/sameFilePath）、`acpcmd.go`（`ACPCommand`/`findBridgeEntryInDir`/bridge 名称/版本）、`agents.go`（`BuildAgents`/`acpInstanceAgent`/`ResolveBindings`/`ValidateBindings`）、相应 `*_test.go`。具体文件可合并，但导出符号按 §4.1。
  - 修改 `internal/ui/engine_bridge.go`：移除被移动函数；`LocalEngine` 增加 `boot *driverboot.Boot`（或等价的 `certs` 来源）、`cachedACPDriverLocked` 保留；`newScannerLocked` 改用 `e.boot.Scanner(cands, prober)`；`probeCandidate` 委托 `e.boot.ProbeCandidate`；`buildACPCommandLocked` 委托 `e.boot.ACPCommand(driverID, toDiscoveryInstances(e.proj.Discovery.Instances))`；`dshPermissionModesLocked` 委托 `e.boot.PermissionModes()`；启动构造线 `741-753` 可继续直接 `dsh.NewDriver/acp.NewDriver`（或复用 `Boot` 导出的构造 helper，二选一保持一致）。
- **不做**：不改 `Agents` 装配进 Engine；不改 workbench；不改 cmd；ACP 能力不变（仍然不会 available）。
- **测试**：新增 driverboot 单测（见 §5）；回归 `go test ./internal/ui -count=1`、`go test ./cmd/... -count=1`、`go vet ./...`。
- **验收点**：`go test ./internal/ui -count=1` 全 GREEN；LocalEngine 的证书拒绝/ACP argv 优先级/只读 SDK 测试行为不变；`grep` 确认旧 helper 已不在 `internal/ui` 重复实现。
- **风险**：`buildACPCommandLocked` 依赖的 `proj.Discovery.Instances` 是 UI 简版 `DriverInstance`，转换后不要丢 `DriverID/Bridge`；`e.mu` 锁顺序不要变（P3a 的 `Boot` 内部不可变，无需 `e.mu`）；`loadCalibrationManifests` 的 `Manifests` 显式注入 + `ManifestDir` + 两处默认 calibration 目录语义必须逐行保持。
- **并行**：与 P3b 完全可并行（不同包；P3b 只动 `internal/agent`/`internal/engine/delivery.go`）。P3c/P3d 依赖其 API，等 P3a 合并后再开。

### P3b：Engine/agent 事实回流、审阅 outbox fallback 与 fail-closed

- **目的**：真实驱动（或 Fake 驱动）的 StopFacts/ReviewRaw 能进入 `finishStep`；无事实时不伪造；审阅步骤能消费 outbox `review.json`；未知 AgentID 不误配。
- **写集**：
  - `internal/agent/facts.go`（或 `types.go` 末尾）：`FactsAgent`、`LastStopFactsAgent` 可选接口（§4.2）。
  - `internal/engine/delivery.go`：`AgentRunner.Run` 改为优先 `FactsAgent`，否则 `Run` + `LastStopFactsAgent`，仅采纳 `ObservedAt` 非零的事实，填 `StepResult.StopFacts`；`Delivered` 保持不填/false；不伪造 `ReviewRaw`；**移除仅单 agent 时的未知 AgentID fallback**（`43-47`）。`finishStep` 的 `StepKindReview` 与 `StepKindRepair` 分支在取 `firstRaw` 后补 `outboxReviewIfPresent(meta.Artifacts)`（`711-715, 738-741`），其余逻辑不变。`AgentRunner` 的 `Name`/日志不改（不新增 log）。
  - 新增 `internal/engine/agent_facts_test.go`（或 `delivery_facts_test.go`）；必要时补充 `internal/engine/progress` 回归断言（现有 `progress_detail_test.go` 复用）。
- **不做**：不改 `StepEvent` 类型/常量；不改 `EvDelivered` 语义；不实现 ACP 写推断；不改 `fillRoleStepSpec` 的 Model 逻辑（留 P3c/P4 说明）。
- **测试**：§5 中 P3b 组；回归 `go test ./internal/engine -run '^Test(AgentRunner|EngineHardeningAgentRunner|EngineProgress|EngineHardening.*Stop|TestReview|TestM2.*)' -count=1`（最终以实际测试名清单为准），以及现有 `delivery_gate_test.go`、`delivery_test.go`。
- **验收点**：Fake `FactsAgent` 在取消路径的 facts 能保留到 `Step.StopFacts` 并驱动 `recordStepStopFacts`/`Scopes.RecordStopFacts`；未给 facts 时 `Step.StopFacts==nil` 且不新增锁释放；review step 的 outbox `review.json` 能被 `applyReview` 消费（或 schema 失败时明确 needs-human）；未知 AgentID 触发错误而不是使用唯一 agent。
- **风险**：`StepResult.StopFacts` 若在未启动即失败路径被填入零 `ObservedAt` facts，会让 `step.StopFacts` 出现无意义 unknown 列表——故用 `ObservedAt` 过滤；`finishStep` 的 `recordStepStopFacts` 会保留旧 facts 合并，测试需覆盖「先 EvStopFacts 后终态」与「只终态」两条；`outboxReviewIfPresent` 依赖 artifacts 的 `Path` 已由 `collectStepOutbox` 写回权威目录（`delivery.go:1690-1698`），fake runner 需真的写出 outbox 文件且过 `validateArtifactByName`。

### P3c：workbench 驱动预检/绑定解析 + 详情事实映射（依赖 P3a；在 P2 task-10 合并后）

- **目的**：`session.start`/`session.continue` 前完成 §18 的绑定校验；把真实 Engine 的 StopFacts 如实投影到 `M3StepDetail`（不再恒为未知）。
- **写集**：
  - `internal/workbench/control.go`：`Backend` 增 `binder *driverboot.Boot` + `instances []discovery.Instance`（或一个 `bindingResolver` 接口；见 §4.3）与 option `WithDriverBoot(*driverboot.Boot, []discovery.Instance)`；`buildStartPayload` 在 `buildSessionBindings` 后调用 `boot.ResolveBindings(...)`，用解析后的 bindings 同时写入 `FrozenRules.Binding` 与 `StartSessionPayload.Bindings`；`continueSession` 在构造 `ContinuePayload` 前调用 `boot.ValidateBindings(sess.FrozenRules.Roles, sessionBindingsOf(sess), sess.DefaultRole, instances)`；失败不改任何本地/Engine 状态。
  - `internal/workbench/backend.go`：`stepDetailLive` 映射 `step.StopFacts`（字段见 §4.3）；`stepDetailClaims` 不变（重试/打回仍禁用）；缓存键不含 StopFacts（step 状态变更会改 `ep.Version`；`finishStep`/`EvStopFacts` 都递增版本，`delivery.go:443-445, 460-461`）。
  - 新增 `internal/workbench/p3_binding_test.go`、`internal/workbench/p3_stopfacts_test.go`（测试用 fake Agent + 合成合法证书；详见 §5）。
- **不做**：不放开写角色/工作包；不改 `defaultReadOnlyMember`；不改 P2 的 `WorkMerge:"manual"`；不改 `M3` UI/claims；不修 `fillRoleStepSpec` 的模型传递（但预检会拒绝 dsh 的 pick；ACP 未开放）。
- **依赖/顺序**：等 task-10（workbench P2）提交后再编辑 `control.go`/`backend.go`；若 P2 改动仍在飞，先只写新文件并 rebase。P3a 的 `driverboot` API 必须已定稿。
- **测试/验收**：见 §5 P3c；所有 P2 workbench 测试不回归；`go test ./internal/workbench -count=1`。
- **风险/决策**：预检会校验**所有启用角色**，因此即使只读对话，若模板组里启用 coder/reviewer 而 dsh 无 `workspace-write` 映射或 ACP 不可用，整次 `session.start` 被拒绝——这是 §18 要求，需在 UI/文档说明「可禁用不用的模板或提供映射」；默认角色只读限制仍是 P2 安全边界，不能为了 P3 放开。

### P3d：启动装配、单实例锁、`-backend engine` opt-in（依赖 P3a/P3c；引擎配置改动建议与 P3b 串行）

- **目的**：真实 opt-in 启动链；默认 LocalEngine 不变；失败明确非零退出；恢复单入口；绝不 NoopRunner。
- **写集**：
  - 新增 `internal/runlock/{runlock.go,lock_windows.go,lock_unix.go,runlock_test.go}`（§4.5）。
  - 新增 `internal/workbench/app.go`：`EngineAppOptions`、`EngineApp`、`OpenEngineApp`、`Close`（§4.4）。
  - `internal/engine/engine.go`：`Config.Runner==nil` 改为非 nil 错误（移除静默 NoopRunner 回退，`173-176`）；新增 `Config.DisableAutoResumeQueued bool`（默认 false）；`loadFromDisk` 中若为 true，`StepQueued` 转 `StepInterrupted`（或至少不入队，写 needs-human/feed）——见 §4.4 的具体决策；`internal/engine/cache_internal_test.go:33` 改用 `engine.NoopRunner{}`；新增 engine 测试。
  - `cmd/coagents/main.go`：加 `-backend`（默认 `local`）、`-data-dir`（engine 数据根可选），帮助文案；`-backend local` 逻辑保持（仅额外读 `COAGENTS_DSH_PERMISSION_MODES`/`COAGENTS_GLOBAL_DIR` 传入）；`-backend engine` 走 `workbench.OpenEngineApp` + `ui.NewM3Controller(app.Backend)`；`-m1` 与 `-backend engine` 组合报错退出；启动/初始化失败 `log.Fatalf` → exit 1。`-dir` 打开失败要明确错误（`m3.OpenWorkspace` 的错误不要静默吞）。
  - 可选 `cmd/coagents/main_test.go` 解析/参数组合测试（不启动 UI）。
- **不做**：不改 `cmd/coagents-cli`（P5）；不改默认后端的行为/归档；不实现 `rescan/skip-scan/add-manual`（仍 `ErrCommandNotWired`，启动时一次性扫描/读缓存；运行中刷新列 P5）。
- **测试/验收**：§5 P3d；`go test ./internal/engine -run '^Test(NewEngine|DisableAutoResume|EngineHardening.*Resume)' -count=1` 等；`go test ./cmd/coagents -count=1`；`go vet ./...`；三端 `CGO_ENABLED=0 go build ./cmd/coagents ./cmd/coagents-cli`。
- **风险**：见 §6（锁、数据根、ScopeDir、queued 自动恢复、0 可用驱动、Windows 文件锁）。

### P3e：真实入口/真模型/真窗口验收（BLOCKED，不实现，不伪造）

- 仅在用户显式授权真实模型调用、真实桌面窗口、真实桥接安装后，按既有 `coagents_acceptance` 入口与台账规则显式采集；至少覆盖 Windows 本机 dsh（若有证书 + PermissionModes）走 `-backend engine` 的首条输入/取消/续聊/停止事实显示；四家与三端另行分本定。当前本机：dsh pending、ACP 不可用、无窗口授权 → **BLOCKED**；不得用脚本 Runner/Fake Agent 的本地 GREEN 写成实机 PASS。
- 验收前必须已决定：dsh read-only 预设的真实权限语义、`PermissionModes` 的授权来源、ACP 握手/证书/sandbox 路径（本方案不把它们伪装成已解决）。

---

## 4. 接口、签名与代码位置

### 4.1 `internal/driverboot`（无 ui/engine/workbench 依赖）

依赖方向：`driverboot` → `agent`、`agent/dsh`、`agent/acp`、`agent/calibration`、`agent/discovery`、`driverinstall`、`roles`（仅解析绑定校验时）。**禁止** import `internal/ui`、`internal/engine`、`internal/workbench`；`ui`/`workbench` 可以 import `driverboot`，不会成环（`agent` 是叶子；`engine` 只 import `agent`+`store`+`worktree`+`verdict`）。

建议导出面（签名可按实现微调，但语义与依赖方向必须保持）：

```go
type Options struct {
    GlobalDir       string
    DriverRoot      string
    PermissionModes map[string]string
    Manifests       map[string]*calibration.Manifest
    ManifestDir     string
}
type Boot struct{ /* opts; globalDir, driverRoot; certs map[string]*calibration.Manifest; mu sync.Mutex */ }

func New(opts Options) *Boot
func (b *Boot) GlobalDir() string
func (b *Boot) DriverRoot() string
func (b *Boot) CertFor(driverID, entryPath string) *calibration.Manifest
func (b *Boot) PermissionModes() map[string]string
func (b *Boot) ProbeCandidate(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error)
func (b *Boot) Scanner(cands []discovery.Candidate, prober discovery.Prober) *discovery.Scanner
func (b *Boot) Discover(ctx context.Context, autoScan bool) ([]discovery.Instance, error)
func (b *Boot) ACPCommand(driverID string, instances []discovery.Instance) (argv []string, source string)
func (b *Boot) BuildAgents(instances []discovery.Instance) (map[string]agent.Agent, error)
func (b *Boot) ResolveBindings(frozen []agent.FrozenRole, bindings []agent.SessionBinding, defaultRole string, defaultMember agent.MemberID, defaultHint string, instances []discovery.Instance) ([]agent.SessionBinding, error)
func (b *Boot) ValidateBindings(frozen []agent.FrozenRole, bindings []agent.SessionBinding, defaultRole string, instances []discovery.Instance) error
```

**`Discover`**：`Scanner(CollectCandidates(ctx, DefaultSourceOptions()), nil)`；`autoScan=true` 时用 `StartupScan`（`discovery/discover.go:208-217`：有效完整缓存直接返回；否则全量 `Scan(ctx,true)`），`false` 时只 `LoadCache`（`cache.go:37`）；返回 `Instances` 与错误。失败/无缓存且不扫描时返回空实例（`OpenEngineApp` 再给出明确错误）。注意 `StartupScan` 可在启动线程阻塞至 `BatchTimeout`（60s），P3d 的窗口会等待；缓存命中则立即返回。

**`BuildAgents`**：只处理 `inst.Status == agent.AgentAvailable` 的实例；每个可用实例必须能构造，否则返回带实例 ID/原因的 error（不要静默跳过 available 实例后让 AgentRunner「恰好」找到别的）：
- dsh 实例（`inst.DriverID == dsh.Name`）：`cert := b.CertFor(dsh.Name, inst.Path)` 必须非 nil；`dsh.NewDriver(dsh.Config{EntryPath: inst.Path, PermissionModes: b.PermissionModes(), VerifiedManifest: cert})`（对齐 `engine_bridge.go:742-745`）；`Agents[inst.ID] = drv`。一个实例对应一个入口；**同一入口的多个成员共享同一个 `*dsh.Driver`**（`RunWithFacts` 的 `cfg` 不可变、`probeByEntry` 受 mutex 保护、`Run` 运行态全在本地变量；`RunWithFacts` 参数无共享可变状态，可并行不同成员）。`dsh.Driver` 已实现 `FactsAgent` 签名（`RunWithFacts`，`run.go:39`），无需包装。
- ACP 实例（`strings.HasPrefix(inst.DriverID, "acp-")`）：`argv, source := b.ACPCommand(inst.DriverID, instances)` 必须非空；`cert := b.CertFor(inst.DriverID, argv[0])` 必须非 nil；`Agents[inst.ID] = newACPInstanceAgent(inst, argv, b)`。`acpInstanceAgent`：
  - 字段：`mu sync.Mutex`、`drivers map[agent.MemberID]*acp.Driver`、实例信息、argv；
  - `driverFor(member)` 懒创建 `acp.NewDriver(acp.Config{Command: append([]string(nil), argv...)})`（**与 LocalEngine 一样只传 Command**；不放开 HostPolicy/Approval/RequestApproval，避免 P3 默默扩大权限面；将来 ACP 启用时再按 §2.2 单独设计）；
  - `RunWithFacts(ctx, req, ev)`：取 `d := driverFor(agent.MemberID(req.MemberID))`；若 `req.SessionID != ""` 先 `d.BindSession(req.SessionID, req.Cwd)`（等价 `LocalEngine.startRun:811-817`；`acp.Run` 的 resume 前会核对 `lookupSessionCwd`，`agent.go:553-565`）；`res, err := d.Run(ctx, req, ev)`；`facts := d.LastStopFacts()`；返回 `res, facts, err`（`LastStopFacts` 在 `Run` 开始重置、结束 defer 结算，见 `agent.go:490-493,684-700`；每成员独立 driver，不存在跨成员 lastFacts 串扰）；
  - `Run` 实现委托 `RunWithFacts`（丢弃 facts 只留 error 即可，`Agent` 接口需要）；`Name()` 返回 `inst.DriverID` 或 `"acp"`。
  - 注意：`acpInstanceAgent` 的 `LastStopFacts` 风险是 driver 只按成员缓存，**若未来有人把同一个 `acp.Driver` 给多个成员就会出错**；用类型注释 + 测试锁定「每个 member 得到不同 driver 指针」。
- 非 available 实例（pending/broken/uninstalled）**不放入 `Agents`**；`AgentRunner` 找不到未知 AgentID 时如实报错（见 §4.2 的去兜底）。

**`ResolveBindings` 规则（必须确定性、不猜）**：
1. 输入：`frozen`（`roles.Freeze` 的成员）、`bindings`（workbench `buildSessionBindings` 产物）、`defaultRole`、`defaultMember`（默认角色当前启用成员，`buildStartPayload` 的 `member`）、`defaultHint`（草稿 `snap.DriverID`，可为实例 ID 或驱动种类或空）、`instances`（启动时的 discovery 快照）。先做 `roles.ValidateEntryBinding` 的结构/权限前置会受空 AgentID 限制，所以先解析后统一调用（见第 7 步）。
2. 默认成员的实例选择：显式优先级 `role.AgentID` → `binding.AgentID` → `binding.ModelChoice.InstanceID` → `defaultHint`；对默认成员若上述皆空，取 `instances` 中第一个 `Status==available` 的实例（与 `LocalEngine.pickDriverLocked:623-627` 的既有「首个 available」一致；记录 `source` 便于测试）；一个 available 都没有 → 错误列出所有实例状态理由。
3. 实例匹配（selector，非空）：先按实例 ID 精确匹配（`inst.ID == selector`）；无精确匹配时按驱动种类匹配（`inst.DriverID == selector`）：若匹配到多个实例则拒绝（**不猜具体入口**）；若唯一匹配则使用该实例（之后仍要过状态校验，pending 不能因唯一而放行）；无匹配 → 错误。
4. 非默认成员：显式优先级同上；若全空，**继承默认成员已解析的实例**（即内置角色 `agent=""` 的组员共用默认入口；显式 `agent="acp-claude"` 等覆盖按 2/3 独立解析，失效就拒绝）。不允许把显式覆盖静默退回默认入口。
5. 对每个成员实例校验（全部失败即整次拒绝）：
   - `inst.Status == agent.AgentAvailable`（`pending-driver/broken/uninstalled` 列出 label/status/reason，不换厂商）；
   - dsh：`CertFor(dsh.Name, inst.Path) != nil`；若 `role.Sandbox != ""`，`PermissionModes()[role.Sandbox]` 必须非空且 `inst.Caps.Sandbox == true`（`dsh/run.go:142-157` 的前置）；`role.Approval == "ask"` 拒绝（`run.go:130-141`）；
   - ACP：`ACPCommand(inst.DriverID, instances)` 非空；`CertFor(inst.DriverID, argv[0]) != nil`；`inst.Caps.Sandbox` 为 false，遇到非空 `role.Sandbox` 即拒绝（与 `acp/agent.go:542-546` 一致）；`role.Approval=="ask"` 若无 `RequestApproval`（P3 无）拒绝；
   - 模型：若 `binding.ModelChoice.Mode == "pick"`（或 `role.Model.Mode=="pick"` 且 Selected 非空）：要求 `inst.Caps.ModelOverride` 且 Selected 非空、且（`len(inst.Models)>0` 时）在 Models 中；否则拒绝。`follow` 保留空 Selected；`pick` 的 `InstanceID` 归一为 `inst.ID`；`follow` 的 `InstanceID` 也填 `inst.ID` 便于 `roles.checkInstancePolicy` 查找；不把 pick 静默改 follow。
   - 写出解析结果：`AgentID = inst.ID`，`Driver = inst.DriverID`，`Entry = inst.Path`，`EntryVersion = inst.Version`，`ModelChoice` 归一化；`Cwd/Worktree/SessionID` 原样保留（P3a 是 `dir`；写链路在 P4 另行填 worktree）。
6. `defaultMember` 若与 `defaultRole` 不匹配/缺失由 `roles.ValidateEntryBinding` 报错；`frozen` 中 disabled 成员忽略其绑定但 `bindings` 多绑 disabled 成员仍会被 `ValidateEntryBinding` 拒绝（既有策略，保持）。
7. 构建 `map[string]roles.Instance`（key = 实例 ID；`Status/Caps/Models` 取 discovery 快照），调用 `roles.ValidateEntryBinding(frozen, resolved, defaultRole, map)`；它还会复检实例存在、sandbox/caps/model 目录（`roles.go:583-626`）。返回 `resolved`（保持输入顺序）。
8. **`ValidateBindings`**：不解析 selector，只对已冻结会话的 binding 做第 5/7 步同等的再校验（实例按 ID 必须仍 available/证书仍匹配/argv 可解析/权限/模型），用于每次 `session.continue` 前复核。发现失效 → 错误列出受影响成员与原因（`§18`），不自动换入口。

**已知不处理的点（写进注释/文档）**：
- `COAGENTS_ACP_COMMAND` 用 `strings.Fields` 拆 argv，含空格的桥接路径会被拆错（既有行为）；P3 不修，保持 parity；ACP 未开放。
- `driverinstall.AcquireLease` 未接；生产运行期间 managed bridge 可能被替换/卸载。P3 不扩大此问题；可在 P3d/后续启动时警告或获取 lease（需要 `Active()` 返回版本；当前 `InstalledVersion` 含 Version）。
- 启动时抓取的 `instances` 快照在运行期间不刷新；`rescan` 未接线（P5）。若外部改了 `agents.json`/删了证书，P3c 的 `ValidateBindings` 仍用启动快照（只有 cert 文件由 `CertFor` 从内存证书读，启动后文件删除不即时感知）。这是明确限制，不声称实时复核。

### 4.2 `AgentRunner` + 可选事实接口（P3b）

`internal/agent/facts.go`（新增，只依赖本包 `types.go`）：

```go
// FactsAgent 是可选驱动能力：Run 同时返回本轮保守的停止事实（未观测项留在 Unknown*，绝不从退出码推断已停止）。
type FactsAgent interface {
    RunWithFacts(ctx context.Context, req Request, ev chan<- Event) (Result, StopFacts, error)
}
// LastStopFactsAgent 可选：返回最近一次已结束 Run 记录的停止事实（Run 开始时必须重置，避免残留上一次取消的事实）。
type LastStopFactsAgent interface {
    LastStopFacts() StopFacts
}
```

`dsh.Driver` 已实现 `FactsAgent`（`run.go:39`）；`acp.Driver` 已实现 `LastStopFactsAgent`（`agent.go:83`）。`acpInstanceAgent` 直接实现 `FactsAgent`（内部取 `LastStopFacts`），因此 `AgentRunner` 不会直接见 ACP driver 单值。

`AgentRunner.Run`（`delivery.go:34-121`）最小改法：
1. 保持 Gate 非 nil 检查（35-38）、agent 解析改为：`ag := r.Agents[spec.AgentID]`；若 nil 则 `r.Agents["default"]`；**删除 43-47 的「仅一个 agent 就用它」**；仍无 → 返回 `errors.New("no agent registered for agentID "+spec.AgentID)` 且 `WriteState: WriteUnknown`（现有 48-50）。
2. 请求构造不变（`SessionID: spec.BackendSessionID`, `Cwd: Worktree|Cwd`, Role/Model/Gate/Plan 等，64-78）。
3. 调用分支：
   - `if fa, ok := ag.(agent.FactsAgent); ok { res, f, err = fa.RunWithFacts(ctx, req, evCh); if !f.ObservedAt.IsZero() { facts = &f } }`
   - else `res, err = ag.Run(ctx, req, evCh)`; 若 `la, ok := ag.(agent.LastStopFactsAgent); ok { if f := la.LastStopFacts(); !f.ObservedAt.IsZero() { facts = &f } }`
   - 两条路径都必须 `close(evCh)` 并收尾 `done`，事件转发循环不变（84-103），只记录 `finalText`；`EvWriteObserved` 推断不变。
4. `StepResult` 输出（112-120）：`StopFacts: facts`；**不设置 `Delivered`**（保持 false）与 `ReviewRaw`（nil）；`SessionID/Final/Err/ErrKind/ExitCode/WriteState/Cwd` 原样；`ctx.Err()!=nil` 时 `WriteState=WriteUnknown` 保留（117-119）。
5. 不新增 `EvStopFacts`/`EvDelivered` 的 emit：`launchStep` 把 `res.StopFacts` 放终结事件（298），`finishStep` 合并（468-477）；`handleStepEvent` 的 `EvStopFacts` 分支（435-447）保持供外部/fake 事件注入（现有测试用它验证解锁）。
6. 事实采纳规则：`Requested` 永不由驱动设置（`recordStepStopFacts` 905-906 强制为 `step.CancelRequested`）；`DeliveryReceipt/ProcessTreeReaped/ClosedOutputs/ToolEvidence/EffectEvidence/Unknown*` 只透传驱动报告；dsh 早期拒绝返回的 `NewStopFacts()` 无 `ObservedAt`（`dsh/run.go:40` + `NewStopFacts` 57-63 为 0 值），被过滤为 nil，不制造「已观测」假象；ACP `Run` 开始即设 `ObservedAt`（490-493），返回事实至少带 initial unknown 列表，诚实表示未观测停止证据。

`finishStep` 的审阅 fallback（P3b，`delivery.go`）：
- `StepKindRepair`（703-733）：算出 `raw := firstRaw(ev.ReviewRaw, meta.ReviewRaw)` 后，若 `len(raw)==0`，先尝试 `outboxReviewIfPresent(meta.Artifacts)`，仍空才退 `ev.Final`（713）。
- `StepKindReview`（734-754）：同样在 `raw` 为空时先 `outboxReviewIfPresent(meta.Artifacts)` 再退 `ev.Final`（739-741）。
- 只对已过 `collectStepOutbox` schema 的 `review.json` 生效（`collectStepOutbox` 在 1687-1689 / `validateArtifactByName` 1721-1725 已校验）；如 reviewer 的 outbox 文件 schema 不合法，`collectStepOutbox` 返回错误，走 `finishStep:490-509` 的 `outbox.rejected`/`needs-human`，**不会**走 `applyReview` 的 `schemaRepairUsed` 一次纠错。这是已知差异，测试要分开断言，不把「outbox schema 非法」当作已纠错。

**StepEvent / 消费路径核对表**（P3 只填 `StepResult`，事件形态不变）：

| 事件/字段 | 生产/消费位置 | 落盘/投影 |
| --- | --- | --- |
| `EvProgress` + `Data=agent.Event JSON` | AgentRunner 97-102 → `handleStepEvent:408-411` → `recordProgress`（`progress.go:85-103`）→ `buildProgressRecord`（16-79） | `events.jsonl`（`Kind` 透传 thinking/text/tool_call/tool_result/error/plan/...；`Body` 脱敏；`Truncated/Data` 保留）；`DetailReader.Detail`；不推进业务状态 |
| 终结 `__step_finished`（`launchStep:294-350`） | `StopFacts` 顶层（298）；`SessionID/Delivered/Err/ErrKind/Final/WriteState`；`Data`=`Entry/EntryVersion/ExitCode/ReviewRaw/Artifacts/ColdStarted`；outbox 收集错误覆盖（324-339） | `finishStep`（454）解析 `Data`（480-489） |
| `EvStopFacts` | `handleStepEvent:435-447`：`recordStepStopFacts` + `scopes.RecordStopFacts` + `unlockMemberIfStopped` + `persistRun` + `scheduleAfterChange` | `Step.StopFacts`、ScopeManager tombstone（`stop.go:797-...`）；P3 的真实事实走终结路径，不重复经此 |
| `EvDelivered`/`delivery-receipt` | `handleStepEvent:417-425`：`step.Delivered=true`，rework `PendingRework.Delivered`；`EvWriteObserved` 426-434 | P3 真实驱动不 emit；测试/fake 可用 |
| `EvWriteObserved` | `handleStepEvent:426-434`；AgentRunner 89-95 由已知写工具推断；取消时终态 unknown（117-119） | `Step.WriteState`/`PendingRework.WriteState`；P3a 只读不依赖 |
| `StepResult.StopFacts` → 取消路径 | `finishStep` 462-477、544-565；`stopProven := step.StopFacts != nil && ProvenStopped && WriteState != written`；否则 `lockMemberForUnknownStop` + `lockScopeTombstones` | `Step.StopFacts`、成员锁、ScopeManager tombstone；UI 映射见 §4.3 |
| `StepResult.ReviewRaw`/outbox | `finishStep` 703-754 / `applyReview`（1247）；`outboxReviewIfPresent`（845-855） | `applyReview`、`verdict.ValidateReview`；`schemaRepairUsed` 逻辑（修复步骤由 `applyReview` 内部创建） |

### 4.3 workbench 预检与 StopFacts 映射（P3c）

**字段/选项**（`internal/workbench`）：
- `Backend` 增（建议名）：`boot *driverboot.Boot`、`instances []discovery.Instance`。因为 `Backend` 本身被 `workbench_test` 包测试用例构造，新增字段不影响 API。
- `New` 新增 option：
  ```go
  // WithDriverBoot 注入真实驱动 bootstrap 与启动时的发现快照；nil 时保持 P2 只读测试语义。
  func WithDriverBoot(boot *driverboot.Boot, instances []discovery.Instance) Option
  ```
  测试/内部路径可用；`OpenEngineApp` 设置；P2 既有测试不设 → 行为完全不变。
- 访问 helper：`sessionBindingsOf(sess engine.SessionState) []agent.SessionBinding` 把 `sess.Bindings` map 还原成 slice（`Member, AgentID, Driver, ModelChoice, ModelObserved{EntryVersion: EntryVersion}, BackendSessionID(SessionID), Cwd`），用于 `ValidateBindings`；无需为读校验改 `SessionState`。

**`buildStartPayload` 改动点**（当前 `control.go:481-536`）：
- 在 `bindings := buildSessionBindings(frozen, member, dir, model, driverID)`（504）之后、`rules := ...`（505）之前：
  ```go
  if b.boot != nil {
      resolved, err := b.boot.ResolveBindings(frozen, bindings, defaultRole, member, driverID, b.instances)
      if err != nil { return engine.StartSessionPayload{}, "", fmt.Errorf("workbench: 会话 %s 的成员绑定预检失败（未创建会话）: %w", target, err) }
      bindings = resolved
  }
  ```
  `rules = agent.FrozenRules{ID: target, Roles: frozen, Binding: bindings, Merge: "manual"}`；`payload.Bindings = bindings`。`UserInput/Prompt/ActionPlan` 不变（只读空计划）；`DefaultRole/member` 取默认角色启用成员（现有逻辑）。
- 失败时没有任何 Engine 调用/磁盘变更（`submitInput` 只在成功后 delete draft/active；现状 639-645），草稿保留；错误信息需包含受影响成员+实例原因（`ResolveBindings` 返回）。
- **所有启用模板**参与 `roles.Freeze(enabled...)`，解析失败会阻止只读会话；这是 §18 与 P2 的既定组合；不要只冻结默认角色来绕过。

**`continueSession` 改动点**（当前 `control.go:651-674`）：
- 在 `defaultReadOnlyMember(sess)` 之后、构造 `ContinuePayload` 之前，若 `b.boot != nil`：
  ```go
  if err := b.boot.ValidateBindings(sess.FrozenRules.Roles, sessionBindingsOf(sess), sess.DefaultRole, b.instances); err != nil { return fmt.Errorf("workbench: 会话 %s 的绑定当前不可用，拒绝续聊: %w", target, err) }
  ```
  不修改 `sess`/磁盘；失败直接返回（`runHasInFlightWork` 仍先判）；成功继续原 `session.continue`。不要传 `ActionPlan`（只读自动空计划，`commands.go:530-535`）。

**StopFacts → UI 映射**（`backend.go:1007-1031` 的 `stepDetailLive`）：
```go
if f := step.StopFacts; f != nil {
    live.ProcessTreeReaped = f.ProcessTreeReaped
    live.ClosedOutputs = f.ClosedOutputs
    live.ToolsStopped = len(f.ToolEvidence) > 0 && len(f.UnknownTools) == 0
    live.EffectsStopped = len(f.EffectEvidence) > 0 && len(f.UnknownEffects) == 0
    live.ToolsUnknown = len(f.UnknownTools) > 0
    live.EffectsUnknown = len(f.UnknownEffects) > 0
    live.UnknownTools = append([]string(nil), f.UnknownTools...)
    live.UnknownEffects = append([]string(nil), f.UnknownEffects...)
    live.UnknownScopes = append([]string(nil), f.UnknownScopes...)
}
```
- `CancelRequested` 现由 `step.CancelRequested` 映射（`1011-1025`）保留；`Abandoned` 不变；`detailStopProven`（`ui/detail.go:146-149`）只有在四个布尔全真且无 Unknown 时为真——不要为了「好看」把 `ToolsStopped` 设成 `len(ToolEvidence)>0` 通过；`dsh` 的 facts 通常 `UnknownTools=["unobserved"]`，因此仍如实显示「停止未证实」。`Caps` 保持零（workbench 未保存 negotiated caps）；不要把 discovery `Caps` 当 step 协商结果。
- `stepDetailClaims`（`1087-1119`）保持重试/打回禁用、取消仅 running；P3 不加 retry/rework。`AllowCancel` 由 `M3StepDetail` 的 `allowCancel` 传入（看 `M3StepDetail` 当前调用点，`backend.go:542-...`），不因 facts 改变。
- 缓存：`stepDetailCache` 签名含 `ep.Version`（`backend.go:132-137`）；`finishStep` 的 `EvStopFacts`/终态会推进版本（`delivery.go:443-445, 460-461`），所以映射刷新；若担心版本不涨，P3c 测试覆盖一次「取消 → 完成两次读」。

**Model/Driver 绑定语义说明**：
- `buildSessionBindings` 把草稿 Model 写进 `SessionBinding.ModelChoice`（`control.go:450-452`），但 `fillRoleStepSpec` 只从 `FrozenRole.Model` 取 `StepSpec.Model`（`commands.go:792-794`）。**P3a 的 dsh 不支持 ModelOverride，预检会拒绝任何 pick**，所以不影响只读默认 follow；不要用「模型已发送」措辞。等 ACP/模型覆盖启用（P4/P5）前必须修：由 `workbench` 把默认成员选定模型写入冻结角色或让 `fillRoleStepSpec` 优先用 binding 的 pick（或 `StepSpec.Model` 显式填 `mb.Model.Selected`），并在冻结快照/摘要中体现；这是开放实现点，P3 不偷跑。
- `buildSessionBindings` 的非默认成员空 agent 继承由 `ResolveBindings` 第 4 步完成；不要在 workbench 里自行猜实例 ID（统一委托 driverboot，错误由它返回）。

### 4.4 `workbench.OpenEngineApp` 与 `cmd/coagents`（P3d）

建议新增 `internal/workbench/app.go`（import `driverboot`、`engine`、`store`、`discovery`、`runlock`、`roles`、`agent`、`calibration`）：

```go
type EngineAppOptions struct {
    DataRoot string // 空 → DefaultEngineDataRoot()；测试必须显式 temp 目录
    GlobalDir string // 空 → discovery.GlobalDir()
    DriverRoot string // 空 → <UserConfigDir>/Coagents/drivers（同 LocalEngine）
    ManifestDir string
    Manifests map[string]*calibration.Manifest
    PermissionModes map[string]string
    MissionRef string
    AutoScan bool
    Workspaces []string
    // 测试/嵌入接缝（cmd 不设置）：Instances 非 nil 时不做磁盘发现；Agents 非 nil 时跳过真实 BuildAgents。
    Instances []discovery.Instance
    Agents map[string]agent.Agent
}
type EngineApp struct { Engine *engine.Engine; Backend *Backend; Store *store.Store; /* boot; lock */ }
func OpenEngineApp(ctx context.Context, cfg EngineAppOptions, opts ...Option) (*EngineApp, error)
func (a *EngineApp) Close() error
```

启动顺序（唯一入口；任何一步失败都按逆序清理已打开资源，返回错误让 cmd 非零退出）：
1. 解析 `DataRoot`（默认 `DefaultEngineDataRoot()`：Windows `%APPDATA%/Coagents/engine`；macOS `~/Library/Application Support/Coagents/engine`；Linux `~/.config/coagents/engine`；以 `os.UserConfigDir` 为基准；设计 §14.1 的 `Coagents` 大小写在各 OS 保持表内写法）与 `GlobalDir`（默认 `discovery.GlobalDir()`）。`os.MkdirAll` 仅对 DataRoot/lock 父目录进行（store 自身也会建）；不要创建或改动 LocalEngine 的 `<GlobalDir>/runs`。
2. `lock, err := runlock.Acquire(filepath.Join(DataRoot, ".engine.lock"))`；冲突 → 返回 `ErrLocked`（含 owner 元数据，若可读）；失败不打开 store。
3. `st, err := store.Open(DataRoot)`；失败释放 lock 返回。
4. `boot := driverboot.New(Options{GlobalDir, DriverRoot, PermissionModes, Manifests, ManifestDir})`。
5. `instances, err := boot.Discover(ctx, cfg.AutoScan)`；若 `cfg.Instances != nil` 用注入值；无 cache 且不扫 → `instances` 空。
6. `agents := cfg.Agents`；若 nil：`agents, err = boot.BuildAgents(instances)`（任何 available 实例构造失败 → 返回 error；**不要**回退到 NoopRunner）。若 `len(agents)==0`：关闭资源并返回 `ErrNoUsableDriver`（列每个实例状态/原因 + 提示 `coagents-cli scan`/证书；若产品决定允许空驱动启动查看历史，可在 P4 改为打开但提交拒绝——P3 取 fail-fast 最诚实，记为开放问题）。
7. `runner := engine.NewAgentRunner(agents)`；`eng, err := engine.NewEngine(engine.Config{Store: st, Runner: runner, ScopeDir: filepath.Join(GlobalDir, "scope-barriers"), MissionRef: cfg.MissionRef, DisableAutoResumeQueued: true})`。`NewEngine` 自己打开 ScopeManager（`engine.go:185`），失败已清理；**Gate**：`runner.Gate = engine.NewScopeAdmitGate(eng.ScopeManager())` 必须在返回前、任何 `Submit` 之前赋值（AgentRunner 无 Gate 会拒绝，见 `delivery.go:35-38`）；`engine.NewEngine` 已在跑 loop，但无命令/事件（且 queued 不自动入队）故不会启动步骤。
8. `backend, err := New(eng, DataRoot, WithGlobalDir(GlobalDir), WithDiscovery(discoveryProjection(instances)), WithMissionRef(cfg.MissionRef), WithWorkspaces(cfg.Workspaces...), WithDriverBoot(boot, instances), opts...)`；`New` 校验 `storeRoot==eng.Store().Root()`（`backend.go:267-271`）。
9. 返回 `EngineApp`。`Close`：先 `eng.Close()`（停止 loop、关 ScopeManager；`engine.go:324-332` 不关外部传入 store），再 `st.Close()`，再 `lock.Release()`；按第一次失败汇总（`errors.Join`），不吞错。`workbench.New` 不接管 eng 所有权（`backend.go:256-258`）。
10. 不调用 `LocalEngine`/`SessionService`/`RecoveryService`；不注册 `engine.WithPublisher`（M3 以 `Projection` 轮询 + 权威 feed/detail 磁盘读取，`WithPublisher` 回调在 loop 内且不可同步 `Submit`，`engine.go:55-63`；P3 不需要额外发布器）。
11. 恢复：`NewEngine → loadFromDisk` 是唯一入口；`running/cancelling→interrupted` 既有行为；`DisableAutoResumeQueued=true` 时，`loadFromDisk` 对 `Status==StepQueued` 的步骤**不得 `enqueueStep`**（`engine.go:517-524`），建议归为 `StepInterrupted`/`NeedsHuman` 并写确定性 system feed（复用/仿 `feedInterruptedStep`，`engine.go:462,470`），需要显式 `step.resume` 才会继续；`step.resume` 本身当前 workbench 未接线（`ErrCommandNotWired`），因此真实重开后的旧排队步骤只能查看/交人——P3 不做自动续跑，宁可保守。既有默认 false 保留 `hardening_test.go:267-284` 行为。
12. `Config.Runner==nil` fail-closed：`NewEngine` 改为返回错误（例如 `errors.New("engine: Config.Runner must not be nil (NoopRunner is only for explicit tests)")`）；只改 `cache_internal_test.go:33` 为 `engine.New(st, engine.NoopRunner{})`；`Config.MergeMode` 不新增使用（现有 `engine.go:44-45` 是死字段，不要在本切片修）。

**`cmd/coagents/main.go` 变更**：
- flag：`-backend`（默认 `local`；只接受 `local|engine`，其他报错 exit 2 + usage）；`-data-dir`（默认空，仅 engine 用；帮助「engine 后端的数据根（默认 %APPDATA%/Coagents/engine）」）；保留 `-dir/-scan/-m1`。帮助文案首行注明 `-backend engine` 是 opt-in 真实 Engine（多角色调度/持久化 feed），需要可用校准驱动；`-backend local` 默认沿用 LocalEngine。
- 环境：`COAGENTS_GLOBAL_DIR`（空→`discovery.GlobalDir()`）、`COAGENTS_DSH_PERMISSION_MODES`（`read-only=<preset>,workspace-write=<preset>` 逗号分隔；空值/非法条目 → fatal 报错，不猜 preset），`autoScan=*scan`。`-backend local` 也把这两个值填进 `LocalEngineOptions`（只增加配置入口，不改默认行为；先前 `PermissionModes` 只能由库调用方传，这正是当前 dsh 沙箱跑不起来的缺口）。
- `-backend local`：保留现有 `ui.NewLocalEngine(ui.LocalEngineOptions{AutoScan:*scan, GlobalDir, PermissionModes})`、`Start()`、`NewController`、M3/M1 分支；额外在 `run()` 开头取桌面单实例锁 `runlock.Acquire(filepath.Join(globalDir, "locks", "desktop.lock"))`（两种后端都取；失败 `log.Fatalf` exit 1 并输出占用者元数据）。注意这会改变默认后端「第二实例」行为（从静默双写变为拒绝），属于 P3d 的加固，需在 HANDOFF/发布说明标注。`coagents-cli` 仍不受此锁保护（P5 另议）。
- `-backend engine`：`app, err := workbench.OpenEngineApp(context.Background(), workbench.EngineAppOptions{DataRoot:*dataDir, GlobalDir, PermissionModes, AutoScan:*scan})`；err → `log.Fatalf("coagents -backend engine 启动失败: %v", err)`（exit 1）；`defer app.Close()`；`m3 := ui.NewM3Controller(app.Backend)`；`if *dir != "" { if err := m3.OpenWorkspace(*dir); err != nil { log.Printf(...) } }`（错误不静默；是否 fatal 可定为打印并继续界面，`OpenWorkspace` 的 Notice 会显示；不伪成功）；`RunM3DesktopApp`。`-m1 && backend==engine` → `log.Fatalf("-m1 仅支持 -backend local")`（旧 M1 视图未对 workbench 做 P3 验证）；未知 backend → exit 2。
- 启动耗时：`AutoScan` 为 true 时 `StartupScan` 可能阻塞最多 60s（`discovery.BatchTimeout`），P3d 设为同步启动；后续 P5 可改异步 + 刷新。若 `-scan=false` 且无缓存：`OpenEngineApp` 会以 `ErrNoUsableDriver` 退出并列原因。
- 输出/证据：本机无证书时 `-backend engine` 预期 exit 1（reason 包含 `dsh ... pending-driver ... 未达到真实模型校准条件` 等），**不要**为了演示伪造 available 或改走 NoopRunner。

### 4.5 `internal/runlock`（P3d）

```go
package runlock

var ErrLocked = errors.New("coagents: instance lock already held")

type Lock struct{ /* file *os.File; path string */ }

// Acquire 对 lockPath 获取跨进程独占锁（OS 文件锁；进程退出/崩溃自动释放）。
// 成功后在文件内写入 owner 元数据（pid, startedAt, exe/purpose 可选，best-effort；元数据不参与正确性）。
func Acquire(lockPath string) (*Lock, error)
func (l *Lock) Release() error
```

- 实现：按 OS 编译标签拆文件；Windows 用 `golang.org/x/sys/windows` 的 `LockFileEx`（`LOCKFILE_EXCLUSIVE_LOCK|LOCKFILE_FAIL_IMMEDIATELY`，打开时允许共享读），Unix 用 `golang.org/x/sys/unix` 的 `flock(LOCK_EX|LOCK_NB)`；`x/sys` 已在 `go.mod` 依赖树（indirect），改为直接 import 即可，仍 `CGO_ENABLED=0` 纯 Go、三端可交叉编译。不要用 `O_CREATE|O_EXCL` 文件存在性 + PID 心跳：崩溃遗留、PID 复用、时钟跳变不可靠；OS 锁随进程消亡自动释放。
- 锁路径：
  - 桌面单实例：`<GlobalDir>/locks/desktop.lock`，`cmd/coagents` 两种后端都先取（`Acquire` 内部 `MkdirAll(filepath.Dir(path))`）。
  - Engine 库/数据根单实例：`<DataRoot>/.engine.lock`，`workbench.OpenEngineApp` 取（防止绕过 cmd 的第二进程/第二个 OpenEngineApp 同时打开同一数据根）。
- 冲突错误文案：`ErrLocked` 包装可读 owner（若元数据可读）与 lock 路径；cmd 原样打印，不尝试删除他人锁。
- 边界：`coagents-cli run/sessions`（LocalEngine）与 `coagents-cli scan`（写 GlobalDir/agents.json）**不在** P3 锁范围内，仍有 HANDOFF 已知的多进程风险；P5 统一 CLI 后端/锁时再处理。桌面锁不覆盖显式用 `COAGENTS_GLOBAL_DIR` 不同目录的两个桌面进程（锁按目录区分，符合「同 root 才互斥」）。
- 锁的获取顺序必须与释放相反（先锁后 store/engine；释放时 engine→store→lock），避免死锁/半开状态。

---

## 5. 测试矩阵（全部无真实模型/窗口；真实认证/窗口留 BLOCKED）

测试原则：真实 `store.Open` 临时根 + 真实 `git init` 临时仓库；`agent.Agent`/`engine.RunnerFunc` 为本地 Fake/脚本；证书用测试内构造的**格式合法** `calibration.Manifest`（可参考 `internal/driverinstall/install_test.go:36-78` 的 `verifiedCert` 构造；**不是**真实授权证据）；不启动 `dsh/acp` 真模型进程（驱动构造/权限拒绝可用不存在路径或临时假入口测试，真进程仅 P3e）。

| 切片 | 包/测试（建议名） | 夹具 | 关键断言 |
| --- | --- | --- | --- |
| P3a | `internal/driverboot`：`TestBootLoadsOnlyCertifiedManifests` | 有效 manifest、pending/fixtureReplay manifest、显式+目录（含 `<driver>/manifest.json`） | 只有 `CertifiedAvailable()==nil` 的进入 `certs`；driver 别名归一（dsh/claude/codex/reasonix）；不生成/改写证书文件 |
| P3a | `TestCertForDriverRequiresEntryMatch` / `TestSameFilePathCase` | 有效 cert 的 `EntryArgv[0]` 与目标入口相同/不同 | 同入口返回 cert；不同入口返回 nil（同驱动其他入口证书不冒用） |
| P3a | `TestPermissionModesCopiedAndFiltered` | 输入 map 含空值、后续修改输入 map | 返回副本；空值被过滤；修改原 map 不影响 Boot |
| P3a | `TestACPCommandPrecedence` | env `COAGENTS_ACP_COMMAND`；`Instances` 的 Bridge 是真实文件/PATH 名/哨兵 `"acp-bridge"`；`driverinstall.Manager` 的 active 目录（需构造 active 结构，参考 driverinstall 测试）；PATH 名 | 优先级严格 env→instance.Bridge→managed active→PATH；source 字符串语义不变；空返回 nil/"none"；Path 不拼错 |
| P3a | `TestProbeCandidateDSHStaysPendingWithoutCert` / `TestProbeCandidateACPNeverClaimsAvailableWithoutHandshake` | 不存在的假入口或测试 helper 假入口；ACP 桥接存在但未握手 | dsh 无证书→pending（不 available）；ACP 找到桥接仍 `HandshakeOK=false`、pending（与当前 LocalEngine 行为一致） |
| P3a | `TestResolveBindingsSelectsDefaultAndRejectsAmbiguity` | 实例：available dsh（cert 有效）、available 第二实例、pending 实例；role 模板空 agent / 显式 agent；草稿 hint 为实例 ID/驱动种类/空 | 空 hint 取首个 available（顺序固定）；driver 种类多实例时拒绝；显式实例匹配；非默认成员继承默认实例；不改输入切片 |
| P3a | `TestResolveBindingsFailClosed` | pending/broken/uninstalled、缺证书、证书入口不匹配、dsh 无 sandbox 映射、dsh ask、dsh pick 模型、ACP 非空 sandbox、模型不在目录 | 全部返回明确错误（含成员/实例/reason）；不产生 resolved bindings；不写文件 |
| P3a | `TestBuildAgentsKeysByInstanceID` / `TestACPAgentIsPerMember` | 合成 available dsh/acp 实例+证书（ACP `Bridge` 指向临时可执行文件；不实际 Run） | `Agents[inst.ID]` 存在；dsh 是 `*dsh.Driver`（`Name()=="dsh-native"`）；ACP 为池，两个不同 member 的 driver 指针不同（可通过测试内导出/反射或行为断言；不联网/不跑模型）；pending 实例不在 map |
| P3a | 回归：`go test ./internal/ui -count=1` | 既有 LocalEngine 测试 | 全部通过（尤其 `TestM3*`、`TestReopen*`、`TestScopeGate*`、`TestM1*`） |
| P3b | `internal/engine`：`TestAgentRunnerFillsFactsFromFactsAgent` | fake 实现 `RunWithFacts`，返回带 `ObservedAt`、`ProcessTreeReaped/ClosedOutputs/UnknownTools` 的 facts；`NewAgentRunner` + `allowAllGate` | `StepResult.StopFacts` 等于报告（字段/unknown 保留）；`Delivered==false`；emit 的 `EvProgress` 数量与事件原样；不自行改 `Requested` |
| P3b | `TestAgentRunnerUsesLastStopFactsAfterRun` | fake `Run`+`LastStopFacts`（`ObservedAt` 非零）；另一 fake 返回零 `ObservedAt` | 前者填入 `StopFacts`；后者 `nil`（不伪造观测） |
| P3b | `TestAgentRunnerFactsReachFinishStepAndKeepUnprovenLock` | 真实 Engine+store，fake `FactsAgent` 阻塞直至取消；`step.cancel` 后返回含 `ProcessTreeReaped` 但 `UnknownTools=["unobserved"]` 的 facts | `Step.Status==cancelled`、`StopFacts` 保留、`Step.StopFacts.Requested==true`、成员仍 `Locked`、tombstone 未释放、`step.cancelled` 事件/feed 存在；fixtures 无需模型 |
| P3b | `TestAgentRunnerUnknownAgentIDDoesNotUseSingleAgent` | `Agents={"fake": ag}`，`spec.AgentID="other"` | 返回错误且 ag 未被调用；`{"default": ag}` 仍可被归属（既有兼容） |
| P3b | `TestReviewStepConsumesOutboxReviewJSON` | 真实 Engine+store+git（可复用 `e2e_test.go`/`hardening_test.go` 的夹具思路）；脚本 Runner 作为 reviewer 把合法 `review.json` 写到 `<Worktree>/.coagents/outbox/<member>/`，`OutboxOwns=["outbox/review.json"]`；StepKindReview（可用 `CmdSubmitStep` 或完整 E2E） | `finishStep` 读到 outbox raw 并经 `applyReview`（`ReviewRaw`/`Final` 空也可）；非法 outbox 走 `outbox.rejected`/needs-human（不是 schema repair）；不产生模型调用 |
| P3b | `TestReviewRepairStepConsumesOutboxReviewJSON`（若 repair 路径可构造） | StepKindRepair + outbox review | 同 fallback；协议校验失败/成功语义与既有 `schemaRepairUsed` 一致，不消耗打回轮 |
| P3b | 回归：`go test ./internal/engine -run '^Test(AgentRunner|EngineHardening.*)' -count=1`、`go test ./internal/engine -run '^Test(Review|Gate|M2|AutoMerge)' -count=1`（实际测试名以 `go test -list` 为准） | 现有 fixtures | 不回归；`delivery_gate_test.go` 全过；`EvStopFacts` 测试仍过 |
| P3c | `internal/workbench`：`TestP3FirstInputResolvesBindingsAndRunsReadOnly` | 真实 `store.Open`+`git init` 仓库+`engine.NewEngine`（`AgentRunner{Agents: fake}` + `ScopeGate`）+`workbench.New(..., WithGlobalDir, WithDiscovery, WithDriverBoot(boot, instances))`；`boot` 用合成有效证书+available dsh 实例（入口路径为临时假文件，不执行）；fake `FactsAgent` 返回 Final/SessionID/StopFacts；`open-workspace`→`set-default-role analyst`→`submit-input` | 成功创建 session/run/首步；`SessionState.Bindings["analyst.analyst"].AgentID==inst.ID`、`Driver==dsh.Name`、`EntryVersion==inst.Version`；feed 有用户原文+成员结果；prompt sealed 可复制；fake 调用恰好 1 次；`run.Complete`；未调用真实模型 |
| P3c | `TestP3FirstInputRejectsPendingOrUncertifiedBeforeFreeze` | 同夹具，实例 pending/无证书/证书入口不匹配/缺 PermissionModes/ACP | `submit-input` 返回明确错误；Engine 无 session/run 写入（`ep.Sessions`/磁盘均空）；草稿仍在且可改；fake 未被调用 |
| P3c | `TestP3ContinueRevalidatesBindings` | 先成功冻结/完成一轮；再以缺少该实例的新 Backend/discovery（或实例改 pending 的快照）调用 `submit-input` 续聊 | 返回绑定失效错误并列出成员；不产生新 run；旧会话/feed 保持；fake 调用次数不增 |
| P3c | `TestP3WriteRoleStillRefusedAndAllMembersValidated` | 默认角色 coder（写）→ 原有拒绝；默认 analyst 但启用 coder 且无 workspace-write 映射 → 预检拒绝（不冻结） | 符合 §18/P2 只读边界；错误说明受影响成员；无状态变更 |
| P3c | `TestP3StopFactsMappedToStepDetail` | fake `FactsAgent` 取消后返回 facts（含 Unknown）；`M3StepDetail(run,member,step,...)` | `DetailLiveState` 的 `ProcessTreeReaped/ClosedOutputs/ToolsStopped/EffectsStopped/ToolsUnknown/EffectsUnknown/Unknown*` 与 facts 一致；`CancelRequested` 真实；`AllowRetry/Rework` 仍 false+原因；未证实停止仍不显示为已停止（`ui.AvailableDetailActions` 相关断言） |
| P3c | `TestP3FactsHonestWithoutFacts` | fake 普通 Agent 无 facts | `StopFacts` 为零/nil，UI stop 字段保持零/未证实；不能因 `ExitCode=0` 显示 stopped |
| P3c | 回归：`go test ./internal/workbench -count=1` | P2 测试（不传 `WithDriverBoot`） | 全 GREEN，证明 P2 legacy 行为未变 |
| P3d | `internal/runlock`：`TestAcquireIsExclusiveAndReleases` | 同一 lock 路径两次 Acquire（跨进程 helper 或双句柄；按平台验证）；Release 后再次 Acquire | 第二次 `ErrLocked`；Release 后可重取；锁文件/元数据可读；不同路径互不影响 |
| P3d | `internal/workbench`：`TestOpenEngineAppServesEngineFlowAndReloadsOnce` | `OpenEngineApp` temp DataRoot/GlobalDir，注入 `Instances`（available dsh+合成有效证书）+`Agents`（fake `FactsAgent`）；`AutoScan:false` | Open 成功；`Backend.Submit open-workspace/submit-input` → 首条用户文本/成员结果出现在 `M3SessionFeed`；关闭 `Close` 后用同 DataRoot 再 `OpenEngineApp`（仍注入 Agents/Instances，或让启动读盘恢复）→ 会话/运行时事件/feed 可读，fake 不再被调用（无自动重跑）；无 LocalEngine 归档写入 |
| P3d | `TestOpenEngineAppRejectsSecondInstanceAndReopens` | 同 DataRoot 连续 Open；先不 Close 再 Open；Close 后 Open | 第二次 `ErrLocked`（含 owner）；Close 后成功；失败时 store/engine 不泄漏（可用临时目录可删验证） |
| P3d | `TestOpenEngineAppFailsClosedWithoutDrivers` | `Instances` 全 pending（或空缓存 + AutoScan=false）；`Agents` 不注入 | 返回 `ErrNoUsableDriver`（或 BuildAgents 错误）并列成员/实例状态；不写 session；不调用真实模型；cmd 层预期 exit 1 |
| P3d | `TestDisableAutoResumeQueued`（engine 包） | 持久化含 `queued` 步骤的 run（可用现有夹具先造 `queued`）；`NewEngine(Config{DisableAutoResumeQueued:true})` 重开；然后提交无关命令（如继续会话） | 旧 queued 不启动（runner hits 0）；状态/说明如实；默认 `false` 时既有 `hardening_test.go:230-284` 行为不变（回归测试） |
| P3d | `TestNewEngineRejectsNilRunner`（engine 包） | `NewEngine(Config{Store: st, Runner: nil})` | 返回错误；不启动 loop/不打开 scope（或已打开也关闭）→ 无假成功；`engine.New(st, engine.NoopRunner{})` 仅显式测试用 |
| P3d | `cmd/coagents`：`TestBackendFlagParsing`（可纯函数） | `-backend local`（默认）、`-backend engine`、未知值、`-m1 -backend engine` | 默认 local；未知 exit 2；`-m1 engine` 明确拒绝；帮助文本含 opt-in 说明（不启动窗口） |
| P3d | 回归/构建：`go test ./internal/workbench ./internal/engine ./internal/ui ./internal/agent/... ./cmd/... -count=1`；`go vet ./...`；`CGO_ENABLED=0` 三端 `go build ./cmd/coagents ./cmd/coagents-cli` | — | 全过；`go test ./...` 可能因 Windows 高负载抖动，按 HANDOFF 2.3 单独复跑 |
| P3e | 验收（不建于普通测试；`coagents_acceptance` 标签、台账） | 真实授权环境、真实证书/模型/窗口 | 未授权 → **BLOCKED**；不写 PASS；不把本地 Fake/脚本 Result 写成真实验收 |

执行命令建议（实施时按实际包/测试名调整）：
- `go test ./internal/driverboot -count=1`
- `go test ./internal/agent ./internal/agent/dsh ./internal/agent/acp ./internal/agent/discovery ./internal/agent/calibration -count=1`
- `go test ./internal/engine -count=1 -timeout 1800s`（Windows 高负载按 HANDOFF 单独复跑）
- `go test ./internal/workbench -count=1 -timeout 900s`；`go test ./internal/ui -count=1`
- `go test ./cmd/... -count=1`；`go vet ./...`；三端 `CGO_ENABLED=0 go build ./cmd/coagents ./cmd/coagents-cli` 输出到临时目录后清理
- `go run ./scripts/acceptance-check -stage m1|m2|m3 -os windows` 仍应如实 BLOCKED（P3 不伪造）

---

## 6. 风险与开放问题

1. **真实运行仍 BLOCKED（最大风险）**：dsh 本机 pending，无证书；`PermissionModes` 无生产来源；ACP 发现永不 available、`Caps.Sandbox` 永 false、read-only host 写关闭。P3a–P3d 的本地 GREEN 只证明接线/拒绝/不伪造，不证明真实模型可跑。**必须**在交付中继续标注 BLOCKED，不把合成证书夹具当真实认证。
2. **dsh read-only 安全模型**：dsh 只在模型回合前过 Gate（`run.go:53-68`），工具由 CLI 按 preset 执行；Engine 不能逐工具阻止。P3a 的真实只读对话必须依赖用户显式核实过的 `read-only` preset（`COAGENTS_DSH_PERMISSION_MODES`）；若 preset 不真正限制写，agent 仍可能改工作区，Engine 事后只能从 tool_call 名称推断 `WriteState`，无法阻止。在真实 preset 校准前，dsh 真实只读运行不应标可用；P3 只实现「无映射即拒绝」。
3. **`PermissionModes` 授权入口**：建议 env `COAGENTS_DSH_PERMISSION_MODES`（`read-only=...,workspace-write=...`），空/格式非法直接 fatal；不要从 preset 名字自动推断，也不要写默认值。是否要持久化到 `~/.coagents` 配置（新文件）是开放产品决定；P3 先 env，避免新增配置文件解析面。
4. **ACP 三连阻塞**：probe 不握手→永不 available；`Caps.Sandbox=false`→内置角色拒绝；read-only `WriteFiles=false`→reviewer 不能写 outbox（但 `review.json` 是约定交付物）；另外 `LastStopFacts` 单值需按成员 driver 隔离。P3 将 ACP 接线范围限在 argv/构造/拒绝；不要声称 ACP 已接。若要把 ACP reviewer 真正跑通，需要独立设计（握手探针/证书/sandbox 与 read-only outbox 的受控 host 写），并重新评估 `agent.go:547-551` 的纵深防御，不可悄悄放开整个 WriteFiles。
5. **停止证明不可伪造**：无论 Fake 还是真实驱动，`Requested` 只能由 Engine 的取消意图置 true（`recordStepStopFacts`）；`ProvenStopped` 需 `Requested && DeliveryReceipt && ProcessTreeReaped && ClosedOutputs && ToolEvidence>0 && EffectEvidence>0 && Unknown*=0 && ObservedAt!=0`（`agent/types.go:68-73`）。dsh/ACP 的 facts 通常缺 `ToolEvidence/EffectEvidence`/带 Unknown → cancel 后仍应为「停止未证实」并保持成员锁/tombstone。**不要**在 AgentRunner/driverboot 里补默认 Evidence 或把退出码当停止。
6. **ACP `LastStopFacts` 的并发与陈旧**：`acp.Driver` 的 `runMu` 串行化同一 driver、`active` 与 `lastCancel` 为单值；若共用会串扰或阻塞并发成员。`driverboot` 的按成员 driver 是硬要求；测试锁定不同成员不同 driver。`Run` 开始重置 facts（`agent.go:490-493`）避免上次取消残留；若未来驱动改实现，需重新验证。
7. **`WriteState` 在 ACP 下不可靠**：`acp` 的 `tool_call` 事件 `Tool=ToolCallID`，`isKnownWriteTool` 失败；P3a 只读不依赖，但 P3b/P4 任何「已写入/可打回」判断必须补驱动侧写观察（如解析 `sessionUpdate.kind`/宿主成功写回调，或由 `acp.Host` 记录 gate 通过的写动作），否则保持 Unknown 并交人。不要为了能自动打回而把未知当已写或未写。
8. **审阅 outbox 与协议纠错差异**：`review.json` 在 outbox 由 `collectStepOutbox` 先 schema 校验（非法直接 `needs-human`，`delivery.go:1687-1689`），而 `ev.Final` 路径可进入 `applyReview` 的 `schemaRepairUsed` 一次纠错。P3b 的 fallback 不改变这个差异；若要统一纠错语义，需让 `collectStepOutbox` 保留 `review.json` 原始字节并交由 `applyReview` 校验（影响已有 outbox 拒绝测试，P3 不做，标为 P4 决策）。
9. **重启自动启动旧 queued**：`loadFromDisk` 重新入队（`engine.go:517-524`），**真实 Runner 下首次命令/事件可能自动启动旧排队步骤**。必须加 `DisableAutoResumeQueued`（默认 false 保持既有测试），`OpenEngineApp` 设 true；对旧 queued 的状态处置（转 interrupted/needs-human/写 feed）需实现时定稿并测试；`step.resume` 在 workbench 尚未接线，所以 P3 的处理结果应是「不自动跑、交人查看」，不是悄悄丢失。
10. **单实例锁的覆盖面/平台**：OS 文件锁（`x/sys`）在 Windows `LockFileEx` 与 Unix `flock` 语义不同（同进程双句柄、网络盘、删除重命名等）；测试需覆盖实际平台；锁文件元数据只作诊断不作正确性依据。P3 的桌面锁只约束 `cmd/coagents`；`coagents-cli`（LocalEngine/scan）不在锁内，仍是已知多进程风险（P5）。如果 CLI 与桌面同时使用同一 GlobalDir 的 `agents.json`/calibration/scope-barriers，仍可能竞争；P3 文档需明示。
11. **数据根/GlobalDir/ScopeDir 选择**：设计 §14.1 要求运行数据根与全局配置根分离；当前 `LocalEngine` 把归档写在 `<GlobalDir>/runs`（`run_archive.go:303`），cmd 未传独立 DataRoot。P3 的 Engine 数据根（`%APPDATA%/Coagents/engine`）与 LocalEngine 归档根不同 → **旧 LocalEngine 会话不会出现在 engine 后端，也不得迁移/双读**；目录大小写（Linux `coagents` vs 现有 driverRoot 的 `Coagents`）需实现时统一并更新文档。若决定共享 `ScopeDir`（建议 `<GlobalDir>/scope-barriers`），必须持有桌面锁；若决定不共享，则跨后端 tombstone 隔离问题继续存在——这是开放决定，P3d 实现前定稿。
12. **0 可用驱动时的启动策略**：本方案取「`OpenEngineApp` 返回 `ErrNoUsableDriver`，cmd exit 1」以符合 fail-closed 与「明确错误退出」；代价是用户无法仅凭历史查看旧 engine 会话（驱动掉线时）。若产品要求「可看历史但不能发消息」，需另设计「有历史会话时允许只读启动、提交预检拒绝」；记录为开放问题，不偷偷用 NoopRunner。
13. **P2 未提交改动冲突**：`internal/workbench/{backend.go,control.go}`、`internal/engine/{commands.go,start_rollback.go}` 正在被 task-9/task-10 修改；P3c/P3d 必须等这些提交后再编辑对应文件，避免覆盖并发改动。P3b 的 `delivery.go` 目前未在未提交列表，但同包 `commands.go` 在改，需 rebase 后重跑；本方案所有行号可能随 P2 提交移动，实施前重新 grep。
14. **workbench P2 只读默认角色限制与冻结组合**：P3a 不放开写角色/默认写角色；`buildStartPayload` 仍冻结所有启用模板，P3 预检因此要求全部成员可解析（包括 coder/reviewer）。若用户只想要 analyst 对话但无法提供 workspace-write 的 dsh preset，必须先在角色模板禁用 coder/reviewer 或提供映射；不能在 workbench 里只冻结默认角色（会改变 P2/§18 组合语义）。UI/文档要说明，否则用户会遇到「只读聊天却提示 coder 绑定失效」。
15. **绑定模型传递的历史缺口**：`buildSessionBindings` 的 Model 写在 `SessionBinding.ModelChoice`，`fillRoleStepSpec` 只看 `FrozenRole.Model`（`commands.go:792-794`）→ P2 的 pick 模型不会进入 `StepSpec.Model`。P3a 预检拒绝 dsh pick；ACP 开放前必须修（由 workbench 将默认选定模型写入冻结角色或让 fill 用 binding；并确保 `ModelObserved/SentID` 记录实际发送值），不要声称模型已生效。`ModelChoice.InstanceID` 在 P2 可能填成驱动种类，`ResolveBindings` 必须归一为实例 ID。
16. **Publisher/状态通知**：`engine.WithPublisher` 回调在 loop 内，禁止同步 `Submit`（`engine.go:55-63`）；P3 不注册发布器，M3 依赖 400ms 轮询投影/权威 feed 磁盘读（既有），所以 UI 延迟/读放大仍在；不要在 P3 引入回调写 UI 信号导致死锁。`workbench` 读缓存键基于 `ep.Version`+stat；`EvStopFacts`/finish 会推进版本，P3c 的 facts 映射应能刷新；进度事件不改版本但 stat 会变。
17. **`Entry`/`EntryVersion` 存储缺失**：`SessionBinding` 无 Entry 字段，`StepSpec.Entry` 实际可能是驱动种类（`commands.go:243`）；不要用 `spec.Entry` 做路径/证书判断，也不要未来用 `mb.Entry` 指纹误认为入口路径。若 P4 要审计实际入口，需扩 `SessionBinding`/快照（兼容旧快照），P3 只依赖 discovery 实例与 `AgentID`。
18. **并发/资源**：真实 `dsh.Driver` 每实例一个，多成员并发 `RunWithFacts` 共享 `probeByEntry` 缓存（mutex）；ACP 每成员一个进程，首次 Run 启动进程，注意 `Close` 时清理（`Engine.Close` 目前不关闭 driver；P3d 的 `EngineApp.Close` 应可选遍历关闭 ACP drivers/终止运行进程——P3 建议 `driverboot` 给 `CloseAgents(agents)` 或在 `Open` 保留关闭闭包；否则运行中关闭窗口可能留子进程；本项列为 P3d 实现清单，不可漏）。dsh 的 `RunWithFacts` 子进程随 ctx 取消终止；未启动的步骤不会泄漏。
19. **测试环境噪声**：Windows 高负载下 git 进程/等待超时（HANDOFF 2.3）；新增测试使用与现有夹具一致的宽松正等待与独立临时目录，不依赖全局 `~/.coagents`；用 `t.Setenv` 隔离 `COAGENTS_ACP_COMMAND`/`COAGENTS_DSH_PERMISSION_MODES`；合成证书夹具不在真实台账中作为授权证据。

---

## 7. P3 明确不做 / 依赖 P4、P5 的事项

**P3 不做（不要偷偷扩大范围）**：
- 不放开写默认角色/工作包：不改 `buildStartPayload:500-502` 的只读限制；不生成 `plan.json`/`packages`；不接 `packages.submit`、`submit-step`、`step.resume`、`rework.retry`、`review.submit`、`package.publish`、`manual.*` 的 workbench 映射（仍 `ErrCommandNotWired`，`backend.go:298-304`）。
- 不实现成员 worktree 自动预建、审阅 detached worktree、自动派审、自动合并、人工卡片/确认/放弃、问题回答（P4）；`enqueueReviewForPackage` 仍无调用者；P3b 只做事实回流与 review outbox 读取。
- 不把 ACP 标 available/不启用 ACP HostPolicy/不修改 ACP sandbox 语义；不做真实模型握手校准（P3e 另立门，BLOCKED）。
- 不改默认后端（仍 LocalEngine）、不改 `coagents-cli` 的 `run/sessions/scan/probe/doctor`、不迁移 LocalEngine 归档、不统一 `SessionService`/`RecoveryService`（P5/P6）。
- 不新增 UI 页面：P3a 只复用 M3 既有会话列表/群聊/详情/复制/取消；不改 M3 控件；不实现 retry/rework 按钮的引擎能力（P4）。
- 不实现 `rescan`/`skip-scan`/`add-manual` 在 workbench 的动态发现刷新（P5）；P3d 启动时一次 `Discover` 快照，之后现状不变。
- 不重构 `LocalEngine` 的归档/恢复/扫描行为；不做数据根迁移工具。

**依赖 P4（卡片与人工动作）**：
- 写工作流：`plan → packages.submit`、写 ActionPlan 生成/受信校验、成员 worktree 预建/清理、自动派审（`enqueueReviewForPackage` 接线）、`review.submit`/ReviewShards、`package.merge`/`manual.approve`/`manual.rework`/`questions.answer`（HANDOFF 2.4 P4；公开 API 现有 `ManualActions`/`PublicationManager`/`ReviewGate` 但未接 Engine 命令/UI）。
- UI 卡片渲染问题/审阅/发布/放弃确认；`ChatInbox` 接线；`AllowRetry/AllowRework` 真实 claims（当前 workbench 恒 false，`backend.go:1087-1096`）。
- P3b 的 `StopFacts`/审阅 fallback 是 P4 的前置证据，但不替代 P4。

**依赖 P5（CLI/收敛）**：
- `coagents-cli run/sessions` 切 Engine、`scan/probe/doctor` 留控制面、Cobra/flag 帮助；`Coagents` 后端默认切换评估（P6）；`RecoveryService`/`SessionService` 统一或弃用；CLI 多进程锁与数据根隔离；动态发现刷新/受管桥接 lease；token/耗时/归档清理。
- 真实认证/模型/窗口验收（P3e/M1/M3 签名门）在 P5 前也保持 BLOCKED，不因 P3 本地测试变绿而改状态。

**与现有 P2 设计的冲突/注意**：
- 只读默认角色限制是 P2 的安全边界（`control.go:519-521,541-565`），P3 不冲突、不放开；P3 预检反而更严格（全部启用成员）。
- `FrozenRules` 构造在 workbench（`buildStartPayload`）而 `AgentID/Driver/Entry` 解析需在 `driverboot`；不要让 workbench 自己拼实例字段或猜 AgentID/Model；`Buildings`（当前代码无此类型）若指绑定/冻结组，对应 `FrozenRules{ID,Roles,Binding,Merge}` 与 `Bindings []agent.SessionBinding`，P3 只改 `Binding` 解析并保持 `Merge:"manual"`。
- P2 `control.go`/`backend.go` 当前工作树未提交；P3c 必须基于其最终提交，不覆盖 P2 测试与语义。

---

*本方案只新增本文档；未修改任何代码、HANDOFF 或其他文档，未执行 git 写操作。*
