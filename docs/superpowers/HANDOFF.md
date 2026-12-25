# Coagents 实现计划交接进度说明（2026-12-25 中午 P3 完成后更新）

> 用户于 2026-12-25 上午曾要求停止并写交接（见 §5）；随后同一长期目标（goal id `goal-9580b567-fb91-4507-9288-dba002daa6de`）继续执行至本轮 P3 完成。所有子代理均已停止，无后台任务在写文件，工作树应干净。
> **当前权威状态在 §0 与 §6（Round 7，P3 完成，P4 待做）。** §1–§5 是更早轮次的历史记录（P2 及以前），保留备查；涉及 P2/P3 的旧“尚未实现”描述以 §5/§6 为准。

---

## 0. 立即读这份「先做什么」（2026-12-25 中午，P3 完成后，当前权威）

1. **仓库现场干净、可直接继续**：分支 `feat/coagents-plan`；HEAD 为本次交接/文档提交（`git log -1 --oneline` 查看，其前为 `b909944`）。P3 提交依次为 `3e99b2d`（P3b 事实回流/outbox fallback）、`adbbbf7`（P3a driverboot 抽取）、`ed69b0f`（P3c 绑定预检/StopFacts 映射）、`4d22f91`（P3d 基础：runlock + Engine nil Runner fail-closed/DisableAutoResumeQueued/恢复加固）、`80cc43c`（Engine.Close 取消并有限等待在飞 Runner）、`b909944`（P3d 集成：OpenEngineApp/CloseAgents/cmd opt-in/桌面锁）；均已 push 到 `origin/feat/coagents-plan`（本交接提交也已 push）。接手先 `git status --short --branch`、`git log --oneline -10` 确认。
2. **先读**：本文件 §6（Round 7 P3 详情、验证、已知边界、下一步）→ `docs/superpowers/p4-cards-plan.md`（下一阶段，§3 切片 P4a–P4d、§7 开放决定）→ `docs/design.md` §21/§22 → 需要 P3 设计细节查 `docs/superpowers/p3-runner-plan.md`（保留，P3e 仍 BLOCKED）。初始总计划是 `docs/superpowers/plans/2026-12-23-implementation.md`。
3. **环境命令前缀（PowerShell 每次必设）**：
   ```powershell
   $env:GOTOOLCHAIN='local'; $env:CGO_ENABLED='0'; $env:GOPROXY='off'
   ```
   - push 用 `cmd /c "git push origin feat/coagents-plan" 2>&1 | Out-String` 并核对 `git rev-parse HEAD origin/feat/coagents-plan`（PowerShell 会把 stderr 进度显示成 RemoteException；偶发网络失败重试）。
   - 源码编辑只用 `edit`/`apply_patch`/`write`，禁止用 PowerShell 编辑源文件（编码会坏中文）；子代理一律不做 git 写操作，主控精确 `git add <具体文件>`（禁止 `git add -A`）。共享任务写集要拆开，避免同文件并发改。
4. **当前产品状态（别误以为已上线）**：
   - **已完成 P1a/P1b/P2a/P3a–P3d**：Engine 持久化事实、workbench 只读控制面 + 命令桥（仅只读默认角色 start/continue/cancel）、M3 会话列表切换、driverboot 抽取、AgentRunner StopFacts 回流、workbench 绑定预检 + StopFacts 映射、runlock 跨进程锁、OpenEngineApp/CloseAgents、Engine Runner nil fail-closed、DisableAutoResumeQueued、Engine.Close 取消/等待、**`cmd/coagents -backend engine` opt-in**。
   - **默认后端仍是 LocalEngine**（`-backend local`），`coagents-cli` 未改（P5）。**P4（卡片与人工动作/真实 merge/questions）未开始**；P5 CLI 切 Engine、P6 清理/默认切换未做；workbench 写角色/工作包/计划派发/详情 retry/rework 仍未接线（写角色仍被拒绝，只读默认角色边界未放开）。
   - **P3e 真实入口/模型/窗口验收未执行且客观 BLOCKED**：本机 dsh pending/无证书，`PermissionModes` 无生产来源，ACP probe 不握手永不 available/Caps.Sandbox=false，真实模型/真窗/安装均未授权。P4 的本地测试只能证明接线/拒绝/不伪造，不是实机 PASS。`m1.real-entry`/`m1.real-window`/`m1.real-install`/`m3.real-window` 仍 BLOCKED，不得填 PASS。
5. **下一步直接可做：P4（按 `p4-cards-plan.md`）**。建议先 **P4a**（只读卡片模型/投影 `Projection.Cards` + `questions.json` 解析 + M3 只读渲染/必要时 `M3CardsProvider`）→ **P4b**（`questions.answer`、放弃确认）→ **P4c-1**（`package.merge` 真实 Git 合并）、**P4c-2**（`manual.approve` 人工复核接管）→ **P4d**（`manual.rework`/`retry`，依赖 P3 StopFacts）。P4a 可与 P3 剩余小修并行但避免与 engine/ui/workbench 同文件并发；**不要把 cmd 默认切 Engine**，不改真实门为 PASS。开始前读计划 §7.2 开放决定并先按推荐值落地/记录。
6. **P3 行为变化与边界（接手前务必读 §6.3/§6.4 全文）**：`cmd/coagents` 默认 local 现在也取桌面单实例锁（同一 GlobalDir 第二实例 exit 1）；新增 `-backend`/`-data-dir` 与 `COAGENTS_GLOBAL_DIR`/`COAGENTS_DSH_PERMISSION_MODES`（空/非法条目报错，不猜 preset）；engine 数据根默认 Windows/macOS `.../Coagents/engine`、Linux `~/.config/coagents/engine`，不读/不迁移 LocalEngine 归档；`Engine.Close` 取消在飞 attempts 并有限等待 10s，超时返回错误但仍继续释放，关闭期间在飞步骤磁盘保持 running→下次重开 interrupted；旧 P2 无解析绑定的冻结快照在注入 boot 后会被 ValidateBindings 拒绝（不自动迁移）；`DisableAutoResumeQueued=true` 重开旧 queued→interrupted/needs-human+包状态/系统 feed，默认 false 保持旧行为；真实 run 仍 BLOCKED。
7. **验证基线**：§6.2 记录 Round 7 实跑与未跑项。要点：审核员实跑 **`go test ./internal/engine -count=1` 全包 PASS 470.042s**（最终工作树）；driverboot 全包 PASS；cmd 测试 PASS；workbench `TestOpenEngineApp*`/`TestP3*`/P2 定向 PASS；三端 `CGO_ENABLED=0` 交叉 build `cmd/coagents`+`cmd/coagents-cli` exit 0；scoped vet/build PASS。**本轮未重跑全仓 `go test ./...`、P3d 后 workbench 全包、全量 `go vet ./...`、acceptance-check/三端 acceptance-tag vet**——接手续作时先跑 `go vet ./...`、`go build ./...` 并适时补全量；不要声称未跑项 PASS。
8. 旧 §0（Round 6 暂停说明）已由本节替换；§1–§5 是历史记录。

---

## 1. 历史提交基线（2026-12-24 前；origin/feat/coagents-plan 已同步）

| Commit | 内容 | 审核状态 |
| --- | --- | --- |
| `467f6c9` | Task 7 公共契约、protoframe、roles、verdict、`docs/contracts.md` | 已独立审核+复审 |
| `ddffab1` | Task 2 `calibration` 与 `scripts/calibrate` | 已独立审核+复审 |
| `ca69fc6` | Task 5 `discovery` 与 `drivers.go` | 已独立审核+复审 |
| `f30b0f0` | Task 1 主体：`proc`（原生 Job Object/进程组回收）、`testkit`、`acceptance` 台账、`scripts/acceptance-check` | 已独立审核+复审 |
| `add3aff` | Task 3 `dsh` 原生驱动（prompt 走 stdin argv `"-"` 防 .cmd 注入）与 fixtures | 已独立审核+复审 |
| `9bf48d5` | `proc/reap_{windows,darwin,linux}_test.go`（PID 取值已于 `ac14895` 修正并推送） | 已验证 |
| `410c8ed` | Task 10 `internal/worktree`（12 条测试；mission 分支物理名 `coagents/<run-id>/mission`） | 已复审通过 |
| `08e32c1` | Task 8 `store`（不可变快照/严格恢复）+ Task 4 `acp`（C1 角色只读/schema/模型协商） | 已复审通过 |
| `a7848ad` | `driverinstall` 受管桥接暂存/原子激活/租约 | 已复审通过 |
| `dbcea89` | 3 条本地回放测试（dsh/acp/host replay） | 已验证 |
| `ac14895` | 修复孙进程存活断言取 `pids[len(pids)-1]`（之前误取父进程 PID） | 已推送 |
| `6016159` | Task 16 群聊 `feed.go` 与 UI 卡片/气泡 `chat.go`/`cards.go`/`layout.go`（8 条测试） | 已独立审核并修复 Important，隔离整包验证后提交 |
| `2dbda90` | Task 12 审阅收齐闸门 `review.go`/`gate.go`（9+3 条测试） | 已独立审核修复 C1-C3 并复核通过，隔离整包验证后提交 |
| `5dd63fd` | Task 17 详情与导航 `detail.go`（engine/ui）/`nav.go`（5+3 条测试） | 已独立审核修复 Data JSON 脱敏并复核通过，隔离整包验证后提交 |
| `bc7370e` | Task 9 写域屏障 `scope.go`/`stop.go`/`resume.go`（14+2 条测试，已接入正式 store） | 隔离整包验证后提交 |
| `d5424e5` | Task 9 二次复核加固（禁借自身 IntentID 在 Cancelling/Abandoned 写、局部证据不清 Unknown、Identity 仓库核对、Kind 白名单） | 已推送，`scope_recheck_test.go` 全过 |
| `e86bacd` | Task 6 M1 桌面 UI `m1.go`/`engine_bridge.go`/`mygo.go`、`cmd/coagents`、`cmd/coagents-cli`、`go.mod`/`go.sum`（mygo v1.0.0-beta.13 + mygo-antdesign v2 rc） | 已独立审核+复核通过，三端交叉编译 exit 0 |
| `98f0b45` | Task 15 E2E `internal/engine/e2e_test.go`（2 条 `TestM2*`）+ `testkit/pipeline.go` + `docs/acceptance/{m1,m2,m3}.md` | 本地夹具测试 PASS，已推送 |

---

## 2. 当前状态（2026-12-24 上午接手后更新；原 2.1–2.4 的未提交现场已全部落地提交）

### 2.1 已完成并推送的新提交（在 98f0b45 之后的 789a3ed/e3642e8 基础上）

| Commit | 内容 | 审核 |
| --- | --- | --- |
| `789a3ed` | Task 11/13/14 主体 + M3 UI 集成（engine 命令/交付/发布/恢复/会话、m3 UI、cmd 装配） | Task 13 部分、M3 UI 已由当时审核覆盖 |
| `e3642e8` | 计划/HANDOFF/用户文档收尾提交 | docs |
| `d46ff50` | Task 11 调度与证据边界修复：调度读写域互斥、`step.submit` 沿用成员后端会话、取消未证实停止只锁真实写键、冷启动承接原 IntentID、queued 打回幂等（PendingRework 入队前持久化）、`frozenMember` 冻结成员校验、显式冷启动元数据、`finishRun` 拒绝排队步骤、只读 Continue 受信 ActionPlan（`ContinueWithPlan`）、成员锁归属 `LockedStepID`、StopFacts 归属校验与解锁后自动调度；新增 `internal/engine/hardening_test.go` 12→18 条回归 | 独立审核 4 轮后通过（I4 真实驱动逐工具 Admit 未接线，作为已知缺口保留，见 2.3） |
| `cd5ceda` | Task 14 会话冻结/恢复修复：`Reconcile` 只认落盘事件精确 actionId+Digest、已验证 merge 走祖先核验并 `CompleteRecoveredIntent`（`Intent.Recovered` provenance）收敛、`SettleRecoveredStep` 多 intent 全终态才收敛、`RepairRecoveredMetaLedger` 补修 meta 账本与 tx.json 快照、位置恢复备份 canonical 键/显式备份优先/写后回滚/成功后才写审计、`EvaluateColdStart` 权威步骤入口严格核对、恢复选项 ID 与 `ChooseStepRecovery` 对齐、`ScanRecovery` 自愈与计数一致、cancelling 步骤收敛 | 独立审核 6 轮后通过 |
| `d3812e4` | 真实驱动逐工具写域准入门接线（原 I4 缺口闭合）：`internal/agent/gate.go` 驱动侧窄契约、acp 宿主 fs/read+fs/write+terminal/create+request_permission 执行前过门、dsh 第一道屏障、`NewScopeAdmitGate` 适配（含绝对→仓库相对键换算）、`AgentRunner.Gate` fail-closed、`ui.NewLocalEngine` 桌面/CLI 装配接线、写者 outbox 白名单并入预留、read-only 角色 outbox 交付写最小放行 | 独立审核 3 轮后通过（C1 装配断链、C2 read-only 交付写、I1 权限 RPC、I3 恒绿断言均已修并加测试锁定） |
| `09d6ded` | 修 `testkit` `tree-member` 夹具：`select {}` 会让测试二进制全部 goroutine 阻塞触发 Go 死锁检测器崩溃进程，与「孙进程存活」断言竞速 | 全量 `go test ./...` 由失败转为整仓全绿 |
| `9367259` | Task 17 M3 详情动作真实接线：`M3Controller.DetailAction/RunAction/SetClipboard/CopiedPrompt`；`defaultM3Actions` 接线详情/运行动作；`LocalEngine` 在 `startRun` 前把 prompt 原文原子归档到 `<GlobalDir>/runs/<runID>/prompt.txt`（0600）并实现 `M3PromptSource`；取消仅对 running 且带期望 `runId` 原子校验（`Fields["runId"]`）；LocalEngine 如实 `AllowRetry/AllowRework=false`+原因；`OpenMemberDetail/OpenMessageDetail` 统一能力归一化；引擎气泡/第二次 run 路由、`NewSession/OpenWorkspace` 重置、底栏取消走 `RunAction`；mygo 剪贴板未就绪快速失败 | 独立审核 2 轮（首轮 5 个 Important 修复后通过；剩 6 个非阻塞 Minor 见 2.2） |
| `d698900` | Task 13/12 自动合并真实接线：`ReviewShards` 配置 + `ShardMeta` → 包级 `ReviewGate`（`cmdSubmitReviewGated`），只有 `GateApproved`（槽位齐、覆盖合法、Artifact/Base/RuleDigest/RunID 绑定精确候选、只读独立审阅）才 pass/auto 合并；`initRunMission` 在 run 创建时创建/核验规范 mission 分支与 worktree 并记录 `BaseOID`；`autoAuditBase=merge-base(mission HEAD,candidate)`；候选范围/写域闭合（`ClosedWriteIntents`）校验，成功落盘后才释放写域；按确定性 actionID 审计 + `ReconcilePublication`/`VerifyMergeCommit` 对账崩溃重放；拒绝非规范 `MissionRef`；已发布包幂等；未配置分片/旧单审路径 `work=auto` 保守停在 `PkgPassed` 并写原因 | 独立审核 3 轮（C1 伪造 GateSummary + I1–I6 修复后复审通过；剩 Minor 见 2.2） |
| `5fe5108` | LocalEngine 归档与 M3 重开恢复：`<GlobalDir>/runs/<runID>/run.json`（会话冻结快照 + RunProjection 全字段+Events，0600 原子写/Seq 防旧覆盖）+ `events.jsonl`（追加日志、每 32 条批量 Sync；`appendEvent` 不再每事件全量重写）+ `prompt.txt`；`NewLocalEngine` 只读加载归档恢复会话/最新 run/事件，`running`/`cancelling`→`interrupted` 且不伪停证/不自动重跑/不调模型；损坏/缺字段/非法目录跳过并 Notice（有上限）；`M3FeedProvider{M3FeedMessages(sessionID)}` 按活动会话恢复群聊历史（用户原文+成员结果；无 Final 给系统说明；中断部分输出带警告），详情/复制走归档；`RunTurn` 等终态归档完成信号后才返回（失败返回包装错误）；Windows rename 对 sharing violation 有限重试；prompt 写失败清理本次目录；`interrupted` 中文文案/StopBanner；测试 8→18 条含 520 事件、Seq 并发、并发读、失败注入 | 独立审核 2 轮（首轮 4 Important：会话切换历史泄漏、RunTurn 早返回、Windows rename 竞争、每事件 O(n²) 重写全部修复并复审通过；剩 5 个非阻塞 Minor：事件日志缺口/瞬时告警/终态也读日志等） |
| `aea7947` | 修 Engine 已发布投影共享 map 缺陷：`cloneProjection` 原先 `out := p` 后 `json.Unmarshal(b,&out)` 复用非 nil map → 调用方修改快照或并发 `Projection()` 会并发读写 `e.proj` 的 map（workbench 轮询实测 `fatal error: concurrent map iteration and map write`）。改为解码到零值 `Projection`（全新 map/slice）；新增 `projection_clone_test.go`：确定性隔离 + 6 读者×80 次与 loop 60 次重建并发回归（overlay 旧实现可稳定复现失败/fatal） | 独立审核通过（无 Critical/Important；2 个非阻塞测试卫生 Minor） |
| `dbed1a9` | 新增 `internal/workbench` 只读 Engine 适配（P1a 最小切片）：`Backend` 实现 `ui.M1Engine`（`New(eng, storeRoot, opts...)`、`Submit` 恒返回 `ErrCommandNotWired` 不改 Engine、`Projection()` 每次从真实 `eng.Projection()` 保守映射 Sessions/Run：不合成 Final/Messages/Caps/停证/未知；`StepAbandoned`/未闭合取消/放弃→`cancelling` 而非 idle；`memberStep` 优先 running/cancelling 再 queued；Detail `M3SessionDetail(runID,memberID)` 从 `DetailReader` 分页读取成员范围内持久化事件，`JournalCorrupt` 空 items，不串成员/跨 run，claims 全 false+原因；不实现 feed/prompt/actions）。真实 store+git+脚本 RunnerFunc 16 顶层测试（含真实 abandon/cancel/同成员多步/512 条分页/规范 mission 冒烟/模型探针自检） | 独立审核 2 轮（首轮 3 Important：测试依赖未提交 ui、abandoned 映射 idle、queued 覆盖 running 修复后通过；随后引擎 clone 修复后 workbench 复跑 PASS） |
| `d132c0a` | 测试健壮性：`reopen_test.go` 的归档读取对 Windows 瞬时共享冲突有限重试（25×10ms）；`TestRunArchiveACPCancelGoroutinePersists` 轮询改用不触发 Fatal 的 tryRead 直到 Seq/超时。生产写方 rename 重试已在前一提交；此项仅测试读取 | 修复全量并发下 UI 唯一失败点；`-count=10` 与 ui 全包复跑 PASS |
| `5e0a920` | `store.ReadFeed` 不再静默截断损坏 feed：任何非空坏行（含 JSON `null`/`{}` 无消息 ID）返回包装 `ErrFeedCorrupt`（含 run 与 1-based 物理行号，保留原始 JSON 错误）、不返回前缀；`AppendFeed` 拒绝向损坏日志续写、拒绝空 ID、对无结尾换行的合法尾行先补换行再追加；`engine.Feed.Read`/`DetailReader.Feed` 透传错误。新增 `internal/store/feed_test.go` 与 `TestFeedReadCorruptJSONLineReturnsError` | 独立审核通过（初审 Minor：null/{} 被当合法、无尾换行拼接、空 ID 写出读不回；均已补修并由原审核员复核通过） |
| `5040a7c` | Engine P1b 写侧：`launchStep` 在启动 Runner 前 `store.SealPrompt` 封存原始 prompt（全路径经此；seal 失败→needs-human、不启动 Runner/不占写域，`failStepLaunch`）；`EvProgress` 落 `events.jsonl`（保留原 kind/脱敏 Body/Truncated/Data/Step/Member/Role/Origin，不改业务状态，写失败审计/Facts）；生产 Feed 覆盖 Continue 用户原文、step 完成/失败/取消/放弃/中断、review pass/fail、打回派发/重试/用尽/失败、人工/自动合并、needs-human 等，确定性 ID 带事实判别键、`Feed.Append` 同 ID 异内容报 `ErrFeedIDConflict`；业务已生效后的 feed 写失败 → `CommandResult.Warnings`（ledger 持久化，`Accepted=true`、真实 Status），前置 Continue 仍 `Accepted=false`；未核验 SHA 不写 `artifact:`/`merge:` 或“已合并”措辞（gated 候选/auto merge 才核验）；测试大量新增（feed_facts/flow/gated_retry/minor/prompt/progress/interrupted 等） | 独立审核 2 轮（首轮 4 Important：后置失败假 Accepted=false 永久缓存、同轮 review ID 碰撞、rework.retry/gated needs-human 漏 feed、未核验 SHA 被当事实；另多项 Minor 全部修复并复审通过；剩非阻塞 Minor 见 2.2） |
| `66188ff` | UI/workbench P1b 读侧：`M3SessionFeedProvider`/`M3StepDetailProvider`/`M3StepPromptSource` 可选接口并接入 `M3Controller`（权威 feed 为唯一真相、不合成/不回显；错误不回退合成并 Notice；legacy LocalEngine 路径保留）；step 级详情按真实 step/filter/page 查询、页码 clamp；复制优先 sealed step prompt；运行中提交不再假排队（明确报错保留草稿）；`OpenMember` 跨 run 找成员最新真实消息；system/user 不打开 ghost 详情；`workbench` 实现三接口：feed 按会话 RunIDs 读、错误透传；step 详情校验成员/步骤归属并走 `DetailReader.Detail`；prompt 走 `CopyPrompt` 逐字节；新增 stat+`ep.Version` 校验的单值读缓存（feed/详情 warm 3.8–8.8ms，原 130ms 基准；错误不缓存、深拷贝隔离）；`Submit` 仍只读；文案同步（运行中不再承诺排队） | 独立审核 2 轮（首轮 5 Important：运行中假排队丢输入、多 run OpenMember 空详情、system ghost 详情、View 全盘读性能、坏 feed 行被吞；前 4 项修复，I5 由 `store` 5e0a920 修复并加 workbench 测试，复审通过；剩非阻塞 Minor 见 2.2） |

| `928dc83` | **P2 Engine 首条输入建步**：`StartSessionPayload` 新增 `UserInput`/`Prompt`/`MemberID`/`ActionPlan`；输入非空时在同一个 `session.start` 命令内建立冻结会话 + 首个 `initial` step（`Prompt` 缺省取 `UserInput`；`UserInput` 原文进 feed；只读默认成员自动受信空写计划，写成员需显式受信 `ActionPlan`，校验失败无任何 session/run/磁盘/Version/Runner 副作用；空输入保持旧行为）。新增 `internal/engine/start_input_p2_test.go`（9 顶层/多子测） | 独立审核通过。遗留非阻塞：既有 `handleCommand` 失败后仍 schedule（后由回滚收敛）、`Packages+UserInput` 组合顺序（workbench 不传 Packages） |
| `178a390` | **P2 UI 会话列表/切换**：`M3View.Sessions` 暴露 M1 全部会话；`M3Controller.SelectSession(id)` 纯本地切换（无效/消失 ID → notice 不切换；有效切换清旧群聊/详情/`chatRunID`/feedNotice + `M1Controller.clearLocalNotice()`；保留 drafts；同 active no-op）；`M3Actions.SelectSession` + `renderM3Root` 会话条与 `m3SessionLabel`；新增 `internal/ui/m3_sessions_test.go`（9 顶层） | 独立审核 2 轮通过（首轮 I-1 旧 M1 localNotice 残留修复；M-1 校验后目标消失按失效处理）。剩 Minor：失效目标时 `m1.selected` 未回滚（同 ID 重现极低概率）、渲染无快照测试 |
| `5c3719f` | **Engine start 失败回滚**：校验后以最终 sid 做 already-frozen 早退；前置检查 run/session 文件冲突；`startRollback` defer 清理本次新建的 queue 项、`e.sessions`/`e.runs`、RunIDs/CurrentRunID、`e.seq`、`runs/<runID>`、`sessions/<sid>.json` 及命令前不存在的 mission 分支/worktree（新增 `internal/engine/start_rollback.go`）；回滚错误 `errors.Join` 不掩盖原错误；**feed 写失败不回滚**（保留约定 frozen needs-human、Accepted=false/feed-write-failed、不启 Runner） | 独立审核复核通过（I2 关闭）。剩 Minor：存在性 Stat fail-open、失败命令仍被 Engine ledger 缓存（重试需新 ID，由 workbench I1 用新 attempt ID 处理）、失败命令仍会改既有 run ledger 字节、空 mission 父目录小残留等 |
| `95012d1` | **P2 workbench 控制面 + 命令桥**（9 文件 +3400/-57）：内存草稿/工作区/最近目录/角色模板并入 Projection；`submit-input`/`start` 草稿→`session.start`（只读默认角色）、空闲冻结会话→`session.continue`（运行中拒绝不排队）；`cancel`→对指定 run 真实 queued/running/cancelling step 逐个 `step.cancel`（不伪造停证）；未接线命令仍 `ErrCommandNotWired`；真实 running step claims `AllowCancel=true`；失败命令缓存重放换新 attempt ID 重试一次（`submitEngineCommand`）；本地控制面成功清 `lastWarning`；`new-session` 显式目录校验；`checkGitWorktree` 异常退出有限重试。新增 `control.go`、`p2_test.go`（11 顶层）、`p2_internal_test.go`、`p2_retry_test.go`（3 故障注入）；改 backend/projection/cache/fixture 测试 | 独立审核 2 轮通过（I1 失败命令重试被 ledger 卡死；I2 start 失败僵尸会话遮蔽草稿——根因由 `5c3719f` 修复并加集成测试；M2/M4 均修复）。剩非阻塞 Minor 见 §5.3 |
| `6247099` | 新增 `docs/superpowers/p3-runner-plan.md`（真实 Runner/驱动装配，P3a–P3e）、`docs/superpowers/p4-cards-plan.md`（卡片与人工动作，P4a–P4d），`docs/design.md` §21 记录 P2 行为 | 只读设计研究产出，主控提交；未涉及代码 |

### 2.1.1 历史验证基线（2026-12-24 晚实跑，HEAD=d698900；下方为 5fe5108/aea7947/dbed1a9/d132c0a 后的补充；**Round 6/P2 结果见 §5.2**）

- `go test ./internal/engine -count=1 -timeout 1800s`（单独全包）：**PASS**（559.6s；含新增 `TestAutoMerge*` 约 30 条真实 Git/worktree 用例、`TestM2*`、`TestEngineHardening*` 等）。
- 非 engine 全包 `go test <go list ./... 去掉 engine> -count=1 -timeout 900s`：**全 PASS**（worktree 163.3s、ui 41.4s、dsh 40.3s、store 37.0s、acp 26.4s、cli 19.9s、其余小包全过）。
- `go test ./... -count=1`（默认并行）：engine 827s 时出现 2 条并发负载瞬态失败——`TestAutoMergeWithoutReviewGateStaysPassedWithReason` 等 10s `waitCond` 超时、`TestReopenAfterCrashDoesNotReplayToolOrDuplicateMerge` 的 `git add` 启动失败；两条单独复跑均 PASS，随后 engine 单独全包 PASS。
- `go test -p 1 ./... -count=1`（串行包）：除 worktree `TestCrashAfterMergeBeforeJournalReconcilesByOIDs` 一次「done 记录与实际 merge parents/tree 不符」外全 PASS；该测试单独 `-count=3` 全 PASS（且同一轮非 engine 全包中 worktree 包 PASS）。均属 HANDOFF 已登记的 Windows 高负载 Git/子进程抖动，未改 worktree 代码。
- `go vet ./...`：0 错误（含 windows/darwin/linux `-tags=coagents_acceptance` 对 `./internal/acceptance ./scripts/acceptance-check` 的交叉 vet 全部通过）。
- `CGO_ENABLED=0` 三端交叉 `go build ./cmd/coagents ./cmd/coagents-cli`（windows/darwin/linux）全部 exit 0。
- `go run ./scripts/acceptance-check -stage m1|m2|m3 -os windows`：三阶段均如实非零退出 `BLOCKED`（m1 exit1、m2 exit2、m3 exit1）；`docs/acceptance/{m1,m2,m3}.md` 无预填 PASS，未预填产品门证据。

**新提交通知（2026-12-24 夜，HEAD=d132c0a）**：
- 修复前一次 `go test ./... -count=1`：engine 520.6s PASS、workbench 97.6s PASS、worktree 175.7s PASS、store 44.5s PASS 等，仅 `internal/ui` 的 `TestRunArchiveACPCancelGoroutinePersists` 因测试读取与 Windows 写方 rename 共享冲突失败（生产写方已有 rename 重试；测试容错在 `d132c0a` 修复）。
- `d132c0a` 后最终 `go test ./... -count=1`：engine 555.7s PASS、ui 67.5s PASS（含 520 事件/归档重开测试）、workbench 149.6s PASS、worktree 195.9s 中**仅** `TestMergeRefusesDirtyTargetOrMovedHead`、`TestManualApprovalIsExactSHAAndCannotSkipScope` 因 Windows `runtime error R6016 not enough space for thread data` 噪声混入 git 输出失败；这两条单独 `-count=2` 全 PASS（51.9s）。其余包全 PASS。根因是本机资源/线程数据限制导致的已知环境抖动（与代码逻辑无关；建议后续给 worktree 只读 git 查询同样加有限 R6016 重试）。
- `go vet ./...` 0；`go build ./...` 0；三端交叉构建与 acceptance-tag 交叉 vet 同前；`acceptance-check` 仍全部 `BLOCKED`。

**P1b 后验证（2026-12-25 凌晨，HEAD 含 `5e0a920`/`5040a7c`/`66188ff`/`76e333b`）**：
- `go vet ./...` 0；`go build ./...` 0；改动/新增 29 个 Go 文件 `gofmt -l` 空。
- `CGO_ENABLED=0` 三端（windows/darwin/linux，amd64）交叉构建 `./cmd/coagents ./cmd/coagents-cli` 全部 exit 0；`scripts/acceptance-check -stage m1|m2|m3 -os windows` 仍如实 `BLOCKED`（JSON exitCode 1/2/1，其中 m2 无独立实机 CaseID），未伪造 PASS。
- **非 engine 全包串行包 `go test <除 internal/engine 外全部包> -count=1 -timeout 1200s -p 1`：全 PASS**（worktree 463.0s、workbench 113.6s、ui 23.0s、dsh 18.4s、acp 13.9s、cli 9.0s、store 5.6s、其余小包均 PASS）。
- **Engine 全包**经历多次尝试，均被共享机器的外部负载/Windows 环境噪声打断，**未取得一次无失败的整包记录**：
  - 第 1 次（默认并行 + 外部多个 Go/git 进程，2:08–2:38）：1800s 上限超时；5 条既有 auto-merge 测试的 10s 正向等待超时（`TestAutoMergeDependentPackageUsesCandidateMergeBase`、`TestAutoMergeConflictMarksNeedsHumanAndKeepsWork`、`TestAutoMergeRequiresReadOnlyReviewerAndCommitSHA/non-read-only_reviewer`、`TestAutoMergeRejectsExternalMerge`、`TestAutoMergeRequiredACConsistency/config_AC_outside_pkg_ACs`）。隔离重跑这 5 条：4 条 PASS（106s），`RequiredACConsistency` 单测再跑 PASS 18.8s。随后把 `auto_merge_test.go` 的 10s 正向等待放宽到 30s（`76e333b`，未改任何断言）。
  - 第 2 次（3600s 上限，2:53–3:38，仍与外部 Go/git 进程并发）：2563.1s 后结束，仅 2 条失败——`TestHandoffCopyPreservesAuthorityAndIsolatedOutbox` 的 5s 正向等待（15.6s）与 `TestNoLockReleaseForUnknownStop` 的 30s 正向等待（31.8s）。两条立即隔离复跑均 PASS（1.10s / 1.62s）。
  - 第 3 次（1800s 上限，机器较安静）：661.3s 后仅 1 条失败——`TestM2FrozenParallelPackagesReviewAndRework` 中真实 `git rev-parse --verify` 进程以 Windows `exit status 0xe06d7363` 异常退出；隔离复跑 PASS 14.46s。
  - 第 4 次（1800s 上限，机器安静）：**`ok coagents/internal/engine 936.899s` 全包 PASS**（`go test ./internal/engine -count=1 -timeout 1800s`）。
  - P1b 实现/审阅期间定向测试全 PASS（新 feed/prompt/progress/conflict/Warnings/ID/needs-human/gated/retry/cache/坏 feed 等组；UI 32 条 TestM3：22 旧 + 10 新；workbench 26 顶层；store 8 条 feed 测试）。工作树并发负载下的失败均为正向等待超时或外部 git 崩溃，隔离均通过。

### 2.2 已知限制与语义说明（I4 已接线，见 2.1 追加提交）

- **真实驱动逐工具 `ScopeManager.Admit` 已接线（原 I4 缺口已闭合）**：`internal/agent/gate.go` 定义驱动侧窄契约（依赖方向：agent 不 import engine）；engine 侧 `NewScopeAdmitGate(sm)` 适配；`AgentRunner.Gate` 未配置即拒绝启动（fail-closed）；acp 宿主对 fs/read、fs/write、terminal/create 在实际执行前过门，拒绝返回结构化 HostError(-32000 scope-blocked) 并汇总整轮失败；dsh `RunWithFacts` 在探测/启动进程前第一道屏障；engine 步骤持有预留时 launchStep 写 `StepSpec.RepoIdentity` 并注入 Request。写者 outbox 白名单（`.coagents/outbox/<member>/<file>`）已并入写域预留（`outboxDomainKeys`）。read-only 角色（reviewer）经宿主写自己 outbox 交付物是经审核接受的最小语义扩展：仅当 IntentID 关联预留、写键全部落在该成员 outbox 且逐键被预留覆盖时放行（`scope.go` read-only 分支），其余只读写仍 Denied。
- **M1 路径无写者互斥（已知限制）**：M1 直跑轮次无步骤生命周期、不产生 Reserve，`<GlobalDir>/scope-barriers` 恒为空；同仓并发 M1 writer 轮互不阻断。跨会话互斥待会话存储收敛到同一 scope 根后生效。
- **M1 ACP 驱动 HostPolicy 能力全关（已知限制）**：`ui/engine_bridge.go` 的 M1 直跑对 ACP 传零值 Config，宿主 fs/terminal 均不可用，逐工具门在该路径实际不触发；逐工具门真正生效于 engine/M2 装配（`AgentRunner.Gate`）。
- **terminal/create 与 session/request_permission**：terminal 非 mature profile 声明域 Unknown，真实门下必然阻断（诚实语义，非有屏障才拒）；request_permission 声明为完整空域（权限协商无共享副作用），单独拒绝不升级整轮失败。
- **M3 桌面仍是 `LocalEngine`（M1 单主对话适配层）之上的群聊/详情投影，未把 `internal/engine.Engine`（M2/M3 多角色调度、ReviewGate、自动合并、持久化 feed/detail）接入桌面/CLI 运行路径**：`engine.Engine` 目前只在包内测试与库 API 层被真实驱动（含真实 Git/worktree/状态存储）；桌面 `cmd/coagents` 与 `coagents-cli run` 通过 `ui.NewLocalEngine` 走 M1 单轮流。`M3StepActionEngine`（真实 step 重试/打回）当前没有生产引擎实现，M3 详情里 retry/rework 恒 disabled 并有原因；运行页 retry/rework 同样无能力契约恒 disabled。`M3Controller.Cancel/RunAction` 只会经 `LocalEngine` 取消单 run。若要实现「M3 桌面图形化驱动真实多角色引擎」，需要新增 Engine↔UI 适配（投影、命令、角色模板/发现、真实 Runner 装配），属后续开发缺口。
- **LocalEngine 持久化（`5fe5108` 后）**：`<GlobalDir>/runs/<runID>/run.json` + `events.jsonl` + `prompt.txt` 归档；重启恢复会话/最新 run/事件与 M3 群聊/详情（`M3FeedProvider.M3FeedMessages(sessionID)` 仅返回构造时恢复的活动会话历史；本进程新 run 仍由 `c.messages`+`engineRunMessages` 展示）；`running/cancelling`→`interrupted`（不补停证、不自动重跑/不调模型）；损坏归档安全跳过并 Notice；`RunTurn` 等终态归档落盘后才返回。边界：`events.jsonl` 每 32 条批量 Sync（断电最多丢 ≤31 行运行中日志，终态 `run.json` 为最终权威）；同一 `GlobalDir` 假定单进程写（无跨进程锁/租约；CLI 与桌面并发可能各自生成同 `ws-N`）；事件日志瞬时失败后同 run 后续追加成功可能留「洞」，重开按快照长度拼接尾部事件（不校验 Seq 连续性；崩溃时该条不可恢复且无 Notice）；终态 `run.json` 已完整时仍会读 `events.jsonl`，其损坏会产生 Notice；归档恢复的 `restoredRuns` 只含构造时读到的 run；多进程/瞬态告警仅每类单槽。复制 prompt 仍读归档文件当前字节（无摘要防篡改 sidecar）；系统剪贴板按平台文本约定，Windows `CF_UNICODETEXT` 可能把行尾规范为 CRLF（归档/驱动输入仍是原字节），普通测试只验证注入 writer 的入参。
- **`internal/workbench` 已升级为 P2a 控制面 + 命令桥（仍不是生产后端，未接 cmd）**：保留 P1a/P1b 只读投影、可选读接口（`M3SessionFeed`/`M3StepDetail`/`M3StepPrompt`）与读缓存（真实 `engine.Engine` + store/git/脚本 Runner 数据）；P2a 新增内存草稿/工作区/最近目录/角色模板、`submit-input`/`start` 首条输入与续聊、`cancel` 真实 step 取消、running-step `AllowCancel` claims、缓存失败重试等（详见 §5.1/§5.3）。**`cmd/coagents`/`coagents-cli` 未改，默认仍 LocalEngine；`-backend engine` opt-in、真实 Runner 装配（P3）、卡片/人工动作（P4）均未做。** 仍有效的边界：
  - P1a 兼容的 `M3SessionDetail` 仍以 `runID+":"+memberID` 作成员范围路由标记（非真实 step ID）；`RunProjection` 无 CancelRequested/Abandoned 字段，`StepAbandoned`/未闭合取消映射 `cancelling` 是保守解释；`Finished` 仍压过未闭合取消/放弃（Engine `run.finish` 接受）；运行页取消按钮在 running 时会 enabled 但 `Submit` 拒绝（只读接口表示能力限制）；多数测试用显式非规范 `MissionRef=refs/heads/main` 避免 mission worktree 开销（另有规范 mission 冒烟测试）。
  - 读缓存为单值、签名只看 `ep.Version` + `size/mtime`（同大小同 mtime 的原地改写/仅权限变化不可检测，正常 Engine append/原子替换会变）；`View` 仍持 `c.mu` 调 provider（缓存命中 warm 3.8–8.8ms，冷未命中首次约 37ms；`mygo` 每 400ms tick 约 13 次 View 仍可能占 50–110ms/400ms；详情有进度事件持续追加时 eventsSig 每次变都会 miss）；命中缓存前仍按最新投影校验 run/member/step 归属。
  - `M3StepDetail` 签名无 error 返回：`DetailReader` 读错误/非法 filter/`JournalCorrupt` 只能表现为空 items/total=0（不伪造；`PageSize` 规范化值不回传；UI 固定 50，>500 clamp 不可达）；`M3StepPrompt` 无缓存（点击复制时真实读取并摘要校验）；越界页仅在 `page>1 && len(items)==0` 时夹回末页并重查一次。
  - 运行中追加/排队投递仍未接线：`SubmitInput` 在 running/cancelling 明确报错并保留草稿（`ChatInbox.FlushQueued` 仍无调用方；旧排队提示文案已改为不承诺排队；`QueuedInputs` 目前不再新增；P2a 运行中不排队）。
  - `OpenMember` 跨 run 找成员最新真实 feed 消息；若当前 run 已有该成员活跃步骤但尚无该成员 feed 消息，会回退旧 run（UX 边界）；system/user/空作者不打开成员详情。
  - **P2a 新增边界与剩余 Minor 详见 §5.3**（草稿/工作区/最近目录仅内存、只读角色限制、取消仅当前 run、重复取消/多步 run 的 claims 与 UI 边界、失败缓存重试仅一次、角色模板缓存签名、start feed 失败对账、cancel 原子性缺口等）。
- **P1b feed/prompt/progress 已知限制**：
  - 后置 feed 写失败走 `Accepted=true + Warnings` 且 ledger 缓存该告警，**不自动补写**；`feed.failed` 审计 + `Facts` 留痕，消息可能永久缺失。业务错误与 feed 错误同时发生时（如 rework 派生失败 + feed 不可写），feed 侧告警可能不进 Warnings（仍审计）；`feedNeedsHumanUnlessExplained` 以正文子串 `Contains(reason)` 去重，极端情况下可能跳过本应补发的不同 cause；`gate fail` 的正文无分片内容摘要（同候选/同成员/同分片但 Raw 变化时 ID 不同、正文相同）。
  - 人工发布 `MergeCommit` 仅核验为合法 OID + commit 对象 + mission 祖先，不核验其为本次合并提交（把历史祖先当 mergeCommit 会得到“已合并”措辞）；非 gated review 只有等于候选写者 worktree HEAD 的 40 位 SHA 才写 `artifact:`；不满足则不写引用/用未核验措辞。自动合并路径的 merge ref 由 PublicationManager 核验。
  - `EvProgress` 逐条经 `Store.AppendEvent`（全量重读 events.jsonl + 解析/CRC + 多次 fsync）→ 长流式事件 O(n²) 成本并阻塞串行 loop；未做批量/尾缓存优化。`agents` 大工具输出体积可能较大（已脱敏）。
  - `store.ReadFeed` 对崩溃留下的坏尾行严格报 `ErrFeedCorrupt`（不再静默丢弃/前缀）；重开/续写需人工修复该 run feed（有意诚实语义）。`loadFromDisk` 对已是 `StepInterrupted` 的历史归档也会尝试确定性补发 interrupted feed，并把 run 置 `NeedsHuman`；`RecoveryService` 先收敛为 done 的路径依赖其同步。
  - gated “审阅期间 HEAD 漂移”纯 race 分支未直接稳定注入测试（共用已测 fail closure）；多 reviewer 聚合由单测覆盖，无完整双 reviewer E2E；冷启动 launch 失败补 feed 分支未单独新增测试；`worktree` 只读 git 的 R6016 重试仍未加（环境抖动）。
  - Engine 测试为 Windows fsync 抖动放宽了正向等待（`waitCond` <5s→5s；并发启动 10s→30s；OneWriter/Dependency/NoLock 相关正等待→30s；OneWriter runner 门 5s→5min、Fatal 前解锁 mu；progress failure 15s→30s）；未放宽 150ms 负向断言、未删断言。
- **自动合并的已知边界**：未配置 `ReviewShards` 的包（旧单审路径）`work=auto` 不自动合并，保守停 `PkgPassed` 并写明原因；`ReviewGate` 已收分片只存内存，崩溃/重启后需重放分片重新收齐（配置随 `PackageState.ReviewShards` 持久化）；`ClosedWriteIntents/ClosedWriteKeys` 是 `PublicationRequest` 的信任请求字段，直接调用 `PublicationManager` 的第三方可自报（Engine 路径内由本包已完成写者推导，不受影响）；自动合并在 Engine 串行 loop 内同步执行（60s 有界 context，期间阻塞 loop，已知取舍）；`IsMergedInto` 查询失败按未合入处理、`AllowReassign` 下非只读成员提交分片可造成阻断/消耗轮次（只在 GateApproved 阶段复核身份）；`worktree.AuditDiff` 等 worktree 包只读 git 调用无 R6016 重试（仅 engine 侧只读查询加有限重试）。
- **其他 M3 已知小限**：桌面底栏取消优先走 `RunAction`，自定义 `M3Actions.Cancel` 会被默认 `RunAction` 覆盖（生产路径不传自定义）；复制成功提示仍写「prompt 原文（N 字节）」但平台剪贴板可能规范行尾；`HandleNavAction(open-detail)` 公开入口未重新解析 live（仓内无调用方）；`M3Controller.Cancel` 旧 M1 页面按钮未按 running 禁用（`Controller.Cancel` 会拒绝并显示 Notice）。

### 2.3 环境注意事项（本机实测）

- Windows 桌面负载高时，全量 `go test ./internal/engine` 偶发单个测试因 2s `waitCond` 超时或外部 git.exe 报 `Access is denied` / `runtime error R6016 not enough space for thread data` 失败；涉事测试单独复跑（含 `-count=3`）均通过，同一代码树多次全量绿。遇到这种情况先单独复跑定位，再择机重跑全量，不要据此回滚代码。

### 2.4 真实 Engine↔M3 桌面接线：架构研究结论与后续路线（下一步的主要开发方向）

只在测试/库层跑着的 `internal/engine` 要变成 M3 产品后端，还缺的不只是 UI 适配（P1a 已完成只读投影/详情）。研究（task-4，只读）确认的 Engine 侧缺口与建议分阶段：

- **Engine 自身缺口（D1–D10，研究时的快照；①–④的部分 P1b 已做、⑨ P2a 已做，见 §5）**：① Engine 生产路径**不写 `feed.jsonl`**（`Feed.Append`/`FeedProjector` 只在测试；`FeedProjector` 消息 ID 用 `time.Now().UnixNano()` 非确定性）；② Engine **不调用 `store.SealPrompt`**（`DetailReader.CopyPrompt` 依赖 `prompts/<stepID>.txt`，当前必失败）；③ 真实 Runner 过程事件（`EvProgress`）被 `handleStepEvent` 直接忽略，不落 `events.jsonl`（详情只有生命周期事件）；④ `AgentRunner` 不回流 `StopFacts`/`Delivered`/`ReviewRaw`（真实 dsh/acp 的 `RunWithFacts`/`LastStopFacts` 是额外接口），真驱动取消后会一直“停止未证实”、打回轮次证据不足；⑤ 无 plan→packages 生产链路（`verdict.ValidatePlan` 未接）、写完成不自动派审（`enqueueReviewForPackage` 无调用）；⑥ `ManualActions`/`PublishWork`/`ManualApproveWork`/`MergeMain` 未接 Engine 命令；`cmdPublishPackage` 只是状态翻转/释放写域、不做真实 Git 合并（现有测试依赖此语义，建议新增 `package.merge`/`manual.*` 命令而非改旧命令）；⑦ 问题卡无 `questions.answer` 命令/待答状态；⑧ `SessionService`（`work-sessions/`）、`RecoveryService` 与 Engine `loadFromDisk` 是三套世界，未统一；⑨ `StartSessionPayload` 无首条 `UserInput`（`cmdSessionStart` 的 packages prompt 默认取 `wp.Goal`，不等于用户原文）；⑩ `Engine.Config.MergeMode` 为死字段，生产 `NewEngine` Runner=nil 会静默用 `NoopRunner`，同一 DataRoot 无跨进程锁。
- **UI 缺口**：`chat.go`/`cards.go` 的问题卡/审阅卡/`ChatInbox.FlushQueued` 未被 mygo 视图渲染或调用；M3 无会话列表/切换、无放弃确认/人工发布入口、无发现/角色模板/设置（在旧 M1 页面或 CLI）；`M3Controller` 的本地 `messages`/排队输入在真实 feed 接入后应改为只认 Engine feed。
- **建议路线（选项 A：新包 `internal/workbench`，保留 LocalEngine 默认，cmd 显式切后端；不把 Engine 塞进 LocalEngine）**：
  - **P1a（已完成，`dbed1a9`）**：只读 `Engine→ui.Projection`、成员详情、Submit 全拒。
   - **P1b（已完成，`5040a7c` + `66188ff` + `5e0a920`）**：Engine 写 `feed.jsonl`（确定性 ID + 事实判别键、同 ID 同内容幂等/异内容 `ErrFeedIDConflict`、后置写失败→`Accepted=true+Warnings`）、`launchStep` 前 `SealPrompt`、`EvProgress` 落 `events.jsonl`、`loadFromDisk` 补 interrupted feed；UI 增并接入权威 feed/step 级详情/`M3StepPromptSource` 可选接口（P1a 的 `M3SessionDetail` 保留兼容）；workbench 实现并加读缓存；`store.ReadFeed` 坏行显式报错。**`cmd/coagents -backend engine` opt-in 仍未做**（改由 P3d 规划；默认仍 LocalEngine）。
   - **P2（2026-12-25 更新：P2a 主体已完成，`928dc83`/`178a390`/`5c3719f`/`95012d1`，详见 §5）**：已完成首条输入 UserInput+首步、工作区/草稿/角色模板、续聊、取消、running-step claims、M3 会话列表/切换、start 失败回滚、失败缓存重试；**P2 剩余未做**：`cmd/coagents -backend engine` opt-in（P3d）、草稿/工作区/最近目录持久化、`packages.submit`/写工作包派发/plan→packages、详情 retry/rework、排队投递/`ChatInbox` 接线、真实 Runner（P3）、人工动作（P4）。另可做：feed 待补写消息对账、业务错误+feed 错误同时发生时把 warning 附到结果、manual merge 的 parents/tree 级核验、`feedNeedsHumanUnlessExplained` 按 cause/ID 去重、progress 批量追加优化、cancel 原子性缺口、start feed 失败对账等（§5.3）。
   - **P3**：真实 Runner/驱动装配：从 LocalEngine 抽出共享驱动 bootstrap（`pickDriverLocked`/`buildACPCommandLocked`/cert/permission modes 等），构造 dsh/acp agents + `AdmitGate`；把 `StopFacts`/`Delivered`/`ReviewRaw`/原始事件接回 Engine；worktree 预建（成员/任务）与 Engine `initRunMission` 对齐；启动恢复唯一入口/单实例锁。真实认证/模型/窗口仍走显式验收（未授权 BLOCKED）。**详细方案：`docs/superpowers/p3-runner-plan.md`（P3a–P3e）。**
   - **P4**：卡片与人工动作：Engine 暴露 claims/收齐进度/待发布候选（注意 ReviewGate 分片态仅内存、重启需重收）；新增 `package.merge`/`manual.approve`/`manual.rework`/`questions.answer` 等命令或统一受控服务（保持 loop 单写者/action 幂等/写域释放一致）；UI 渲染问题卡/审阅卡/放弃确认，按钮按真实 claims 禁用带原因；`ChatInbox` 接线。**详细方案：`docs/superpowers/p4-cards-plan.md`（P4a–P4d）。**
  - **P5**：CLI `run`/`sessions` 切 Engine（`scan/probe/doctor` 留控制面）；用 Publisher 等待终态/超时/信号；明确桌面+CLI 并发与数据根隔离。
  - **P6**：回归/默认后端切换/清理（`SessionService`/`RecoveryService` 统一或弃用、死路径、DTO 端口、文档）。
- **需要产品决定的问题**：默认后端是否保持 LocalEngine、`-backend engine` opt-in（建议是）；是否允许扩展 Engine 工作流以支持首条输入/plan→packages/自动派审/人工合并命令（否则只能做只读/半自动展示）；人工合并用新命令还是改 `package.publish` 语义（建议新增命令）。

---

## 3. 接续顺序（2026-12-25 中午，P3 完成后更新）

1. **先确认现场**：`git status --short --branch` 应为 clean 且与 origin 同步；`git log --oneline -10` 应见 §6.1 的 P3 提交与本次交接提交。先跑 `go vet ./...`、`go build ./...` 作为起始基线（Round 7 只做了 scoped vet/build 与三端交叉 build，见 §6.2）。
2. **下一步：P4（尚未开始）**，读 `docs/superpowers/p4-cards-plan.md`：
   - **P4a**：只读卡片模型（建议独立 `Projection.Cards`，不复用 feed `CardRef`）+ `questions.json` 解析 + M3 只读渲染（`M3CardsProvider`/`M3View.Cards`）；开放决定按计划 §7.2 推荐值先落地并记录。
   - **P4b**：`questions.answer` 命令（RequestID/Digest 绑定、blocking/选项校验、同 run 续步、幂等）+ `stop.abandon` 放弃确认。
   - **P4c-1**：`package.merge` 正常人工合并（pending SHA/digest + Confirmed、真实 Git 合并一次、写域释放/依赖放行/崩溃对账）；**P4c-2**：`manual.approve` 人工复核接管（只登记 ManualOnly pending，不计自动 pass、不合并）。
   - **P4d**：`manual.rework`/`rework.retry` 人工打回（依赖 P3 StopFacts 与第 7 步核对）。
   - **P5/P6**（更后）：CLI `run`/`sessions` 切 Engine（P5）、统一/清理遗留路径与默认后端切换（P6）。**P3d 只做了 `cmd/coagents -backend engine` opt-in，默认仍 LocalEngine；不要提前把默认切 Engine，也不要声称真实认证可用。**
3. **P3 收尾/可做小项（非阻塞，详见 §6.4）**：P3a ACP wrapper 运行时契约测试；P3c StopFacts 正向分支与深拷贝/旧 P2 快照拒绝 workbench 测试；P3d true 模式对非 needs-human 状态的 meta 对账、App 级超时单测；P4 前统一 `detailStopProven` 与 `StopFacts.ProvenStopped` 口径。P2 时登记的 start feed 写失败草稿遮蔽、step.cancel 部分失败重试已在 `1c8e205`/`4b2b295` 修复（§6.1），无需重做。
4. **下一轮/最终整体验证**（Round 7 未跑项，接手后按改动补跑）：
   - `go test ./... -count=1` 全仓（Round 7 只确认 engine 全包 PASS 470s；P3d 之后 workbench 全包/全仓未跑）；`go vet ./...`；`CGO_ENABLED=0` 三端（windows/darwin/linux）交叉 `go build ./cmd/coagents ./cmd/coagents-cli`；并用 `-tags=coagents_acceptance` 三端 vet `./internal/acceptance ./scripts/acceptance-check`。
   - `go run ./scripts/acceptance-check -stage m1|m2|m3 -os windows` 须仍如实非零 `BLOCKED`（最近已知 JSON exitCode 1/2/1）；核对 `docs/acceptance/{m1,m2,m3}.md` 无预填 PASS。
5. **产品门 BLOCKED 的真实原因（不可伪造）**：用户未授权真实模型调用、未授权开真桌面窗口、未授权联网安装第三方桥接；本机 PATH 只有 `dsh`（`0.3.0-rc.4`，未跑过真实模型校准证书，状态 `pending-driver`），`claude`/`codex`/`reasonix` 不在 PATH。因此 `m1.real-entry`、`m1.real-window`、`m1.real-install`、`m3.real-window` 客观保持 **BLOCKED**，本地测试绿只证明 `local` 层证据。

---

## 4. AGENTS.md 关键约束提醒（防遗忘）

- 每个小功能完成后：自审 → 派无上下文子智能体独立审核 → 修复复审通过 → `git add <具体文件>` 提交并尝试 `git push`（子代理一律不碰 git add/commit/push，由主控统一做，避免 `.git/index.lock` 冲突和混入用户未提交文档）。
- 简单直白不过度防御；导出符号中文 doc comment；错误用 `%w` 包装；`CGO_ENABLED=0` 纯 Go（故本机 `-race` 不可用，不要声称跑过 race 检测）。

---

## 5. Round 6 详细交接（2026-12-25 上午，P2a；历史，最新见 §6）

### 5.1 本轮提交、文件与审核

分支 `feat/coagents-plan`。P2 提交顺序：

| Commit | 内容 | 文件（仅列主要） | 审核 |
| --- | --- | --- | --- |
| `928dc83` | Engine `session.start` 支持首条输入与首步（P2 Engine 侧） | `internal/engine/{state.go,commands.go}`、新增 `start_input_p2_test.go` | 独立审核通过（2 个非阻塞 Important：既有失败命令仍 schedule——后由回滚收敛；`Packages+UserInput` 组合顺序——workbench 不传 Packages） |
| `178a390` | M3 会话列表与本地切换 | `internal/ui/{m1.go,m3.go,mygo.go}`、新增 `m3_sessions_test.go` | 独立审核 2 轮通过（首轮 I-1 旧 M1 `localNotice` 残留已修；M-1 校验后目标消失按失效处理）；剩 Minor 见 §5.3 |
| `5c3719f` | Engine start 失败回滚（workbench 复审 I2 的根因修复） | `internal/engine/{commands.go,start_rollback.go,start_input_p2_test.go}` | 独立审核复核通过（I2 关闭）；剩 Minor 见 §5.3 |
| `95012d1` | workbench P2 控制面 + 命令桥 + 失败重试 + M2/M4 修复 | `internal/workbench/{backend.go,control.go,p2_test.go,p2_internal_test.go,p2_retry_test.go,backend_test.go,projection_test.go,cache_internal_test.go,fixture_test.go}` | 独立审核 2 轮通过（I1 失败缓存重试、I2 start 失败草稿遮蔽、M2 清 warning、M4 workspace 校验均修复并核实）；剩 Minor 见 §5.3 |
| `6247099` | 新增 P3/P4 设计计划 + `design.md` §21 P2 记录 | `docs/superpowers/{p3-runner-plan.md,p4-cards-plan.md}`、`docs/design.md` | 只读架构研究产出，主控审阅提交（非代码，未逐段独立审核） |
| 本 HANDOFF 提交 | 本交接文档重写/更新 | `docs/superpowers/HANDOFF.md` | 主控 |

实现/审核/设计子代理均已停止，无未提交工作树改动；共享任务板本轮 task-9/10/11/12/13 均 completed。P3/P4 的后续切片尚未建单。

### 5.2 本轮实际验证记录（全部 2026-12-25，Go 1.27.3，`CGO_ENABLED=0`）

- **workbench 全包（最终修复后）**：`go test ./internal/workbench -count=1 -timeout 900s` → **PASS 728.439s**（实现方跑；机器高负载）。`TestP2` 定向 14 条顶层全 PASS（398.578s）；主控在白天空闲时单独复跑 3 条故障注入测试 **PASS 19.493s**（start 5.29s / continue 8.28s / cancel 5.55s）；审核员独立复跑同 3 条 **PASS 17.21s**。`go vet ./internal/workbench` exit 0；`gofmt -l internal/workbench` 空；`go build ./...` exit 0（主控 07:42 实跑）。
- **UI**：实现/审核期间 `go test ./internal/ui -count=1 -timeout 600s` PASS（258.7s / 261.5s 两次）；`go test ./internal/ui -run '^TestM3' -count=1` PASS（36.2s）； `go vet ./internal/ui`、`gofmt` 通过。UI 代码自 `178a390` 提交后未再改；workbench 修复轮只改了 `internal/workbench`，未重跑 UI（仅 `go build ./...` 覆盖编译）。
- **Engine**：回滚修复后独立审核员实跑 `go test ./internal/engine -run '^TestStartSession' -count=1` **PASS（约 285s）**；回滚复核最终结论通过。workbench 全包测试用真实 store/git/脚本 Runner 端到端覆盖了 start/continue/cancel 成功与故障注入路径。
- **重要未跑项（下轮必须补）**：Round 6 **没有**重跑 `go test ./internal/engine` 全包、**没有**重跑全仓 `go test ./...`、全量 `go vet ./...`、三端交叉 build、acceptance-check 与 acceptance-tag vet。上一轮（P1b 后）的基线是 engine 全包 PASS 936.899s、非 engine 全包 PASS、vet/build 0、三端交叉 ok、acceptance 全 BLOCKED；但那早于 P2 改动，只能作参考不能当作本轮树的证明。
- **环境噪声（照实记录，不是测试放宽）**：共享 Windows 负载下出现过 `git rev-parse` 以 `0xe06d7363` 异常退出但输出 `true`（workbench 一次完整包因此单测失败，隔离复跑 PASS；随后 `checkGitWorktree` 仅对**非 128 异常退出**有限重试 3 次，正常输出非 `true` 或退出码 128 仍立即判非 Git）；engine 之前多轮也有 `R6016`、正向等待超时。遇失败先隔离复跑，不要据此回滚。

### 5.3 本轮实现的语义要点（接手续作必读）

**Engine start（`928dc83` + `5c3719f`）**
- `StartSessionPayload` 新字段：`UserInput string`、`Prompt string`、`MemberID agent.MemberID`、`ActionPlan agent.ActionPlan`。`UserInput=="" && Prompt==""` 完全保持旧 `session.start` 行为；否则同一命令内建立冻结 session + 首个 run + 首个 `StepKindInitial` step（prompt 优先 `Prompt`，缺省 `UserInput` 原文；仅 `UserInput` 非空时把用户原文写进 feed），返回 StepID/Status running，走既有 SealPrompt/launch/feed/审计/调度。
- 默认成员取首个启用的 `DefaultRole`；只读默认成员自动受信空写计划（同 `session.continue`），写成员必须显式 `ActionPlan`（成员一致、Complete=true 等校验），否则在**任何**持久化/登记/Freeze/启动 Runner 前 `ErrBadCommand`；校验失败无 session/run/磁盘/Version 副作用。
- 校验通过后的普通失败由 `startRollback` 回滚：本次 queue 项、`e.sessions`/`e.runs`、`sess.RunIDs/CurrentRunID`、`e.seq`、`runs/<runID>`、`sessions/<sid>.json`、命令前不存在的 mission 分支/worktree；回滚错误 `errors.Join` 不掩盖原错误。**feed 写失败例外**：保留既定 frozen needs-human session/run/step、`Accepted=false`/`feed-write-failed`、不启 Runner。

**workbench（`95012d1`）**
- `New(eng, storeRoot, opts...)` 兼容；新增 `WithGlobalDir(dir)`、`WithWorkspaces(paths...)`、`WithDiscovery(ui.DiscoveryProjection)`、`WithMissionRef(ref)`。本地状态（workspaces/recent/drafts/draftOrder/activeID/lastWarning）仅**内存**，不写 Engine/store/runs；重启不保留。
- `Projection()`：engine 会话在前 + 本地草稿在后（同 ID 已冻结时跳过草稿）；Workspaces/Recent 来自本地；RoleTemplates=`roles.LoadAll(globalDir, dir)`（目录条目签名缓存）；Discovery 深拷贝；Notice=最近 accepted 结果的 Warnings（下一次 accepted 无警告清空；错误不改写）。Active 优先有效本地 active，否则 P1a 回退。
- 本地控制面：`open-workspace`（目录存在+`git -C path rev-parse --is-inside-work-tree`，失败不改状态）→ 建 `ws-N` draft；`new-session`（显式 Workspace 也须存在+Git 工作树）；`set-default-role`/`set-model`/`set-driver` 只改未关闭草稿（Engine 冻结→`ui.ErrFrozenSession`）；`close-draft` 标 Closed；成功本地命令清 `lastWarning`。
- `submit-input`/`start`：空白拒绝；目标是草稿 → `roles.LoadAll`→过滤 disabled→`roles.Freeze`，默认角色/首个启用只读成员，**只读默认角色才允许**（写角色/模板错误拒绝、不冻结、不调 Engine）；`session.start` 带 `UserInput=Prompt=原文`、`MemberID`、只读 `ActionPlan{ID:"ap-<target>-initial",...}`、Bindings/FrozenRules；成功后删 draft、active=res.SessionID，失败保留草稿。目标是已冻结 Engine 会话 → 仅空闲时 `session.continue`（带原文/默认成员，不传写计划）；运行中（queued/running/cancelling 或 runStatus running/cancelling）明确拒绝、不排队。不本地回显成功消息。
- `cancel`：`Fields["runId"]` 或 active 当前 run；显式 SessionID 校验归属；对该 run 的 queued/running/cancelling 真实 step 逐个发 `step.cancel`（确定性命令 ID、不碰其它 run/session、不伪造停证；失败 `errors.Join`，部分成功 Warnings→Notice；无在飞报错）。未接线仍 `ErrCommandNotWired`：`retry/rework/set-rules/update-rules/rescan/skip-scan/add-manual/install-bridge`、未知/空 Kind。
- 命令 ID：`wb-<kind>-<target>-v<ep.Version>-<hash16(kind NUL target NUL payload)>`（其中 NUL 是单个 0 字节分隔符）；start=`wb-session.start-...`、continue=`wb-session.continue-...`、cancel=`wb-step.cancel-<runID>-...`。正常幂等靠同 ID；**仅当** `res.Duplicate && !res.Accepted && err==nil`（Engine ledger 缓存了失败结果）时，`submitEngineCommand` 用 `baseID-retry-<纳秒>-<atomic序号>` **重提一次**（不换 Accepted 成功的 ID、不循环）。start/continue/cancel 每步都经过 helper。
- claims：`M3StepDetail` 真实路由的 `StepRunning` → `AllowCancel=true,CancelReason=""`；其它真实 step false+真实原因；memberScope/旧接口 false。`AllowRetry/AllowRework` 仍 false（“P2 尚未接线详情重试/打回命令”）；Caps/停证/Unknown 保守零。

**UI（`178a390`）**
- `M3View.Sessions []SessionView`（来自 `m1.View().Sessions`）；`M3Controller.SelectSession(id)` 纯本地：校验当前投影存在→经 `m1.SelectSession` 切换→仅当 `after==id && after!=before` 时清旧 M3 群聊/详情/`chatRunID`/inbox/feedNotice、`c.notice=""`，并在锁外调 `m1.clearLocalNotice()` 清旧 M1 本地错误提示（不碰 Engine Projection.Notice）；草稿输入保留；同 active no-op。校验后目标消失（`after != id`）→ notice 拒绝、不 reset；未知 ID 同样拒绝。`M3Actions.SelectSession` 接线；`renderM3Root` 会话条（active 主色、`m3SessionLabel` 含草稿/冻结/关闭/run 状态）；无会话不渲染。

### 5.3.1 已知限制、剩余 Minor 与待办（未阻塞 P2a 提交，必须带入下轮）

- **【优先评估 Engine】start 首条输入 feed 写失败的草稿遮蔽**：Engine 为保留 needs-human 语义不回滚，同 ID 冻结会话留在 `ep.Sessions`；workbench 侧把失败当可重试并保留本地 draft，但下一次 `Projection()` engine 会话在前会遮蔽该 draft，重试 `submit-input` 走 `continueSession` 而非重新 start（原首条输入未写 feed）。需要明确产品语义并加集成测试/修复（回滚或让 workbench 标记/恢复 needs-human 草稿）。本轮没有针对此路径的 workbench 集成测试。
- **【优先评估 Engine】`step.cancel` 的取消原子性缺口**：若失败发生在 scope `RequestCancel` 之后（例如 AddTombstone 写 meta 失败或 `persistRun` 失败），`BarrierStore` 留 `Cancelling`；原样重试即使换新命令 ID 也被 Engine 以“写域预留已处于 cancelling，拒绝复用旧 IntentID”拒绝，workbench 无法修复。本轮 I1 cancel 故障测试只注入 `BeforeWriteIntent`（Reserve 意图之前），该路径重试可成功。建议 Engine 侧做取消回滚/恢复或允许安全重放并加故障注入测试。
- **Engine ledger 缓存失败**：非 `ErrBadCommand/Conflict/FrozenLocked` 的失败结果仍缓存并可改写既有 run ledger 字节；非 workbench 调用方重试需新 Command ID。workbench 仅用新 attempt ID 重试一次，第二次失败如实返回；`err!=nil` 首次错误保留。另有 Minor：存在性 `Stat` 判定 fail-open；`rollbackMission` 空父目录残留；`.git/info/exclude`/空 `.coagents` 目录不回收；回滚后既有 run ledger 字节可能已被改；少数失败点（如入队后 persist 失败）测试覆盖不完整。
- **workbench P2 范围限制**：草稿/工作区/最近目录只存内存；写角色（如 coder）会被拒绝，`packages.submit`/工作包派发/plan→packages 未接；运行中不支持排队/提交；未接线命令清单见上；`cancel` 省略 runId 时只看当前 run（不扫描同会话更早 run 的在飞步骤）；`cancelling` 步骤重复取消仍会再发 `step.cancel`（M3 按钮因非 running 禁用）；多步 run 或非当前 run 中仍有 running step 时 claims 可能 `AllowCancel=true` 而 M3 `cancelDetailRun` 因 `run.Status!="running"`/只认当前 run 拒绝（P2 单步流程不可达，Minor）；角色模板缓存签名只看目录条目名/size/mtime（权限变化不失效）、`stat` 失败绕过缓存、`Projection` 每次 ReadDir+stat 开销；Notice 仅单槽最近 Warnings；`checkGitWorktree` 对缺失/权限类异常延迟约 300ms 且沿用“非 Git 工作区”文案；M3 切换清掉本地群聊状态依赖权威 feed 重新加载，切回旧会话的本地恢复/草稿保留边界未增快照测试。
- **UI Minor**：失效目标时 `m1.selected` 未回滚（目标消失后同 ID 重现的极低概率）；会话条渲染无快照测试。
- **P1b/历史遗留（仍待做）**：feed 待补写消息对账；业务错误+feed 错误同时发生时 warning 附结果；manual merge 的 parents/tree 级核验；`feedNeedsHumanUnlessExplained` 按 cause/ID 去重；progress 批量追加优化；`ReviewGate` 分片态内存；人工发布 MergeCommit 只做祖先核验等（见 §2.2）。
- **未做的 P2 剩余大项**：`cmd/coagents -backend engine` opt-in（P3d）、真实 Runner/驱动装配（P3）、卡片/人工动作（P4）、队列投递、详情 retry/rework、持久化草稿/工作区。产品门仍 BLOCKED。

### 5.4 两份新设计计划摘要（本轮只读研究产出，直接据其建单）

**P3 `docs/superpowers/p3-runner-plan.md`（约 100KB；§3 是切片，§4 是接口/签名/代码位置，§5 测试矩阵，§6 风险）**
- 目标：把真实 Runner/驱动接到 Engine/workbench，最后做 `cmd/coagents -backend engine` opt-in；**默认仍 LocalEngine**，真实认证/模型/窗口未授权保持 BLOCKED，绝不 `NoopRunner` 伪造。
- 关键设计：新增无 UI 依赖的 `internal/driverboot` 承载从 `ui.LocalEngine` 抽出的 probe/证书/PermissionModes/ACP argv/受管桥接/cached ACP driver；Agents map 以 discovery 实例 ID 为 key（dsh 每实例一个 driver 跨成员共享；ACP 每实例 wrapper 按成员独立 `*acp.Driver`、Run 前 BindSession/Run 后取 `LastStopFacts`，删除单 agent 兜底）；`AgentRunner` 用可选事实接口回填已有 `StepResult.StopFacts`（只 ObservedAt 非零）、不伪造 Delivered、审阅/修复走 outbox 原始文件 fallback；workbench 在 start/continue 前做绑定解析+校验（`roles.ValidateEntryBinding`、实例/证书/argv/PermissionModes/Caps/模型/审批）；唯一启动入口 `workbench.OpenEngineApp`（runlock 文件锁 → store.Open → driverboot → AgentRunner+Gate → engine.NewEngine 一次 loadFromDisk → workbench.New；`Runner==nil` fail-closed、DisableAutoResumeQueued、共享 ScopeDir）；`cmd -backend engine` opt-in。
- 切片：**P3a** driverboot 抽取（行为不变）→ **P3b** 事实回流/审阅 fallback/fail-closed → **P3c** workbench 预检/StopFacts 映射（依赖 P2a 已提交 + P3a）→ **P3d** 启动装配/runlock/opt-in（依赖 P3a/P3c）→ **P3e** 真实入口/模型/窗口验收（BLOCKED，不伪造）。P3a 与 P3b 可并行。
- 现实阻塞（照实）：本机 dsh 仍 pending/无证书；`PermissionModes` 无生产来源；ACP probe 不 Handshake 永不 available 且 `Caps.Sandbox=false`；真实运行保持 BLOCKED，P3 测试用真实 store/git + 脚本/假 Agent，不靠真模型。
- 研究额外指出的风险：`fillRoleStepSpec` 只用 `FrozenRole.Model` 而忽略 binding pick 模型；`SessionBinding` 无 Entry；ACP `Event.Tool` 是 ToolCallID 会让写状态推断失效——实现时需按计划处理/标注。

**P4 `docs/superpowers/p4-cards-plan.md`（约 100KB；§3 切片，§4 数据/命令，§5 UI，§6 测试，§7 风险/开放决定）**
- 现状缺口：`ManualActions.ManualApprove/ManualRework` 目前仅测试调用，不更新 Engine `PackageState`；ManualRework 不实际取消 Runner attempt；ManualApprove 缺 `ClosedWriteIntents`；`work=manual` 的发布不登记 PendingCandidate；`cmdPublishPackage` 不做真实 Git 合并；`QuestionAnswerPayload/ValidateQuestionAnswers` 无命令入口；ReviewGate 分片态仅内存；`FeedMessage.CardRef` 未用。
- 建议：独立只读卡片模型 `Projection.Cards` → workbench `M3CardsProvider` → `M3View.Cards`；5 种卡 `question/review/approval/merge/abandon`（approval 与 merge 互斥），不走 feed CardRef；新命令 `questions.answer`（绑定 RequestID/Digest、blocking/选项校验、唯一 KindAnswer、同 run 续步、幂等）、`package.merge`（pending SHA/digest+Confirmed 真实合并一次、释放写域/放行依赖/崩溃对账）、`manual.approve`（只登记 ManualOnly pending，不计自动 pass、不合并）、`manual.rework`（先取消+收齐 StopFacts 再 resume，不耗自动轮次，已发布拒绝）；`stop.abandon`/`rework.retry` 复用现有命令。
- 切片：**P4a** 只读卡片投影 + questions.json 解析 + M3 渲染；**P4b** 问题回答 + 放弃确认；**P4c-1** 正常 manual merge；**P4c-2** 人工复核接管（manual approve）；**P4d** 人工 rework/retry（依赖 P3 StopFacts）。
- 风险/开放决定：merge 在 Engine loop 内同步最长 60s 会阻塞 loop；UI 动作用后台 goroutine + 进行中状态，不能把 ManualActions 丢进 goroutine；重启后 Gate.Known=false，人工合并可凭已持久化 pending 摘要继续；其余开放产品决定见计划 §7.2。P4a 只读部分可与 P3 部分并行，但避免与 P3c 同改 workbench 投影/引擎代码。

### 5.5 下一位接手的最短路径

1. `git status --short --branch`；`go vet ./...`、`go build ./...`（确认环境）；读 §0/§5 + 两份计划。
2. 建单先修/评估两条 Engine 遗留（start feed 失败遮蔽；cancel 原子性）或至少把它们列入 P3c 前的前置任务。
3. 按 P3 计划启动 **P3a + P3b 并行**；P3a/P3b 审核通过提交后再做 **P3c → P3d**（不切默认，仅 opt-in）。同时可评估 P4a 只读卡片能否与 P3c 拆文件并行。
4. 每片仍按 AGENTS.md：自审→无上下文独立审核→修复复审→主控精确 `git add` 提交→push；子代理不做 git；源文件只用编辑工具；PowerShell 前缀别忘。
5. 保持诚实：Round 6 未跑的全包/交叉/验收检查在合适时机补齐并在 HANDOFF 记录；产品门无授权不得标 PASS。

---

## 6. Round 7 详细交接（2026-12-25 中午，P3 完成；当前权威）

### 6.1 本轮提交、文件与审核

分支 `feat/coagents-plan`。在 Round 6 最后提交 `ae211b5` 之后：

| Commit | 内容 | 主要文件 | 审核 |
| --- | --- | --- | --- |
| `1c8e205` | 修 P2 遗留①：`session.start` feed 写失败但 Engine 保留冻结 needs-human 会话时，workbench 移除被遮蔽草稿并对齐 active；其它草稿保留；命令仍返回原错；新增端到端 internal 回归（删对账调用即 FAIL）。注释明确后续走真实冻结会话的既有 `continue` 语义。 | `internal/workbench/{control.go,p2_internal_test.go,p2_retry_test.go}` | 独立审核 2 轮（首轮 I1 测试遮罩/无效 + I2 注释过度，修复后通过） |
| `4b2b295` | 修 P2 遗留②：`step.cancel` 在 scope `RequestCancel` 之后失败（run meta/engine-state 写失败）留下 Cancelling 时，同一 step 用新命令 ID 重试可幂等续作完成；启动/执行路径仍拒绝复用 Cancelling IntentID，不伪造停证；两子测（AddTombstone 失败 / persistRun 失败）。 | `internal/engine/{commands.go,cancel_retry_p2_test.go}` | 独立审核 2 轮通过 |
| `3e99b2d` | P3b：`agent.FactsAgent`/`LastStopFactsAgent`；AgentRunner 仅采纳 `ObservedAt` 非零 facts 填 `StepResult.StopFacts`，不伪造 Delivered/ReviewRaw，移除单 agent 未知 ID 兜底；Review/Repair 在 raw 空时先读已校验 outbox `review.json` 再退 Final；新增 14 顶层测试。 | `internal/agent/{facts.go,facts_test.go}`、`internal/engine/{delivery.go,agent_facts_test.go}` | 独立审核通过（2 非阻塞测试 Minor：审阅测试未用真实 Git 夹具；缺 ReviewRaw+outbox 优先级专测） |
| `adbbbf7` | P3a：新增 `internal/driverboot`（certs/probe/ACP argv/dsh PermissionModes/BuildAgents/ResolveBindings/ValidateBindings/Discover），`LocalEngine` 委托 Boot（行为不变；ACP 权限面/Caps 未扩大）。24 顶层测试；`TestMain` 隔离 HOME/USERPROFILE/APPDATA/XDG，防真实 `~/.coagents/calibration` 污染。 | `internal/driverboot/**`（16 文件）、`internal/ui/engine_bridge.go` | 独立审核 2 轮（首轮 I-1 测试未隔离真实主目录，修复后通过；剩非阻塞 M-1 ACP wrapper 运行时契约专测） |
| `ed69b0f` | P3c：`WithDriverBoot(boot, instances)`（nil 保持 P2 legacy）；`buildStartPayload` 调 `ResolveBindings` 后同时写 FrozenRules.Binding/Start Bindings；`continueSession` 前 `ValidateBindings`（`sessionBindingsOf` 还原 EntryVersion）；`stepDetailLive` 按真实 StopFacts 保守映射；新增 7 顶层 P3 测试（合成证书+假 Agent+真实 store/git/Engine）。 | `internal/workbench/{backend.go,control.go,p3_binding_test.go,p3_stopfacts_test.go}` | 独立审核通过（3 非阻塞测试 Minor + 2 后续观察：EntryVersion 不参与版本拒绝、UI stop 判定口径） |
| `4d22f91` | P3d 基础：新增 `internal/runlock`（跨进程 OS 文件锁，Windows LockFileEx/Unix flock，owner 诊断，AcquireWithPurpose）；Engine Runner nil fail-closed；`Config.DisableAutoResumeQueued`（true 时旧 queued→interrupted/needs-human、系统 feed、包/PendingRework 同步、finished run 不碰、Reason 稳定、幂等 meta 对账、损坏 feed/meta fail-closed）；`go.mod` x/sys 移 direct；`cache_internal_test.go` 一行显式 NoopRunner。 | `internal/runlock/**`、`internal/engine/{engine.go,feed_production.go,p3d_config_test.go,p3d_config_regression_test.go}`、`go.mod`、`internal/workbench/cache_internal_test.go` | 独立审核 2 轮（首轮 I-1 损坏 feed 静默丢说明、I-2 meta 写回静默/不自愈、I-3 包状态未收口 + M-1/M-2/M-3；修复后全部关闭） |
| `80cc43c` | Engine.Close 关闭生命周期修复（集成复审 I-1）：`runnerWG` 覆盖所有 launchStep goroutine；Close 顺序停 loop→取消 attempts→有限等待 10s→关 ScopeManager→errors.Join；超时如实错误；重复 Close 缓存首错；合作/不合作两测试。 | `internal/engine/{engine.go,delivery.go,close_test.go,p3d_config_regression_test.go}` | 独立审核通过；审核员实跑 **engine 全包 PASS 470.042s**、Close 专项 `-count=3` PASS |
| `b909944` | P3d 集成：`driverboot.CloseAgents`/ACP wrapper Close（`closed` 锁内先置位，关后拒绝新 Run 不新建 driver）；新增 `internal/workbench/app.go`（`OpenEngineApp`/`EngineApp.Close`/`ErrNoUsableDriver`/`DefaultEngineDataRoot`/注入接缝/审计修复）；`cmd/coagents` 新增 `-backend`/`-data-dir`/env/桌面锁/测试；`App.Close` 顺序 engine→agents→store→lock + Join。 | `internal/driverboot/{agents.go,agents_test.go,agents_close_test.go}`、`internal/workbench/{app.go,app_test.go,app_internal_test.go}`、`cmd/coagents/{main.go,main_test.go}` | 独立审核 2 轮（首轮 I-1 Close 不取消/等待、ACP 关后新 driver 逃逸；M-1..M-4；修复后复审通过） |
| 本次 HANDOFF/design 文档提交 | §0/§3/§6 更新与 design.md §22 | `docs/superpowers/HANDOFF.md`、`docs/design.md` | 主控文档更新 |

共享任务板本轮完成 task-14（P3a）、15（P3b）、16（P3c）、17（P3d 基础）、18（P3d 集成）；跨范围一行 `cache_internal_test.go` 由主控授权 P3d 基础代理完成。所有子代理已 inactive；工作树除本 HANDOFF/design 提交外干净。

### 6.2 本轮实际验证记录（全部 2026-12-25，Go 1.27.3，`CGO_ENABLED=0`）

- **Engine 全包**：独立审核员在最终修复树上实跑 `go test ./internal/engine -count=1 -timeout 1800s` → **PASS 470.042s**（含 P3d 恢复/故障注入、hardening、feed、auto_merge、recovery、cancel 重试、Close 测试）。`TestEngineClose*` `-count=3` PASS；P3d 定向 18 条/7 新故障 `-count=2`/Feed+Hardening 等均 PASS。
- **driverboot**：全包 PASS（最终约 2.3–2.9s；24 顶层 P3a + 4 条 CloseAgents/关闭拒绝测试；HOME 隔离 `TestMain`）。`internal/ui` 全包在 P3a 修复后 PASS 25.398s（无噪声）。
- **workbench**：P3c 审核员实跑全包 PASS 218.989s（P3d app 新增之前）；P3d 后定向 `TestOpenEngineApp|TestDefaultEngineDataRoot|TestEngineAppClose|TestP3` PASS 36.422s，P2 定向 PASS 21.540s，`TestOpenEngineAppCloseCancelsRunningStepAndReleasesResources`/BuildAgents 清理/NewEngine 失败清理等 PASS。**P3d 后 workbench 全包未重跑**。
- **cmd/coagents**：`go test ./cmd/coagents -count=1 -v -timeout 300s` PASS（flag/env/usage/桌面锁冲突/无驱动 exit 等表驱动；不启动 GUI）。
- **runlock**：全包 PASS，`-count=3` PASS；跨进程 helper/退出自动释放/Release 后重取/并发 Release/元数据可读均过；Linux/macOS 只做交叉 vet/build（未实机 runtime）。
- **vet/build/交叉**：`go vet ./internal/engine ./internal/runlock`、`go vet ./cmd/coagents ./internal/workbench ./internal/driverboot` exit 0；linux/darwin 交叉 vet 关键包 exit 0；`go build ./...` exit 0；三端（windows/darwin/linux amd64）`CGO_ENABLED=0 go build ./cmd/coagents ./cmd/coagents-cli` 全部 exit 0（临时产物已清理）；改动 Go 文件 gofmt 通过（既有 `internal/engine/session.go`/`internal/agent/proc/reap_*_test.go` 的 gofmt 非空为 HEAD 原有，未动）。
- **go.mod**：`golang.org/x/sys v0.50.0` 已移入首个 require 去 indirect；`go mod tidy -diff` go.mod 无差异，仅剩 HEAD 既有 go.sum 冗余项（未清理）。
- **未跑项（下一轮/最终必须补）**：全仓 `go test ./... -count=1`；P3d 后 `go test ./internal/workbench -count=1` 全包；全量 `go vet ./...`；`go test ./internal/ui ./internal/agent/... ./internal/driverboot ./cmd/...` 完整回归（本轮分散 scoped 跑过）；acceptance-check、`-tags=coagents_acceptance` 三端 vet；真实模型/真窗口/P3e（客观 BLOCKED）；`-race`（CGO=0 不可用，不得声称跑过）。

### 6.3 本轮实现语义与行为变化（必须知道）

**P3 新增能力**
- `driverboot` 现导出 `New/CertFor/PermissionModes/ProbeCandidate/Scanner/Discover/ACPCommand/BuildAgents/ResolveBindings/ValidateBindings/CloseAgents`（无 ui/engine/workbench 依赖）。`LocalEngine` 委托 Boot；启动构造仍只传 ACP `Command`（不放开 HostPolicy/Approval）。
- 绑定预检：workbench 注入 boot 后，`session.start` 在 `roles.Freeze` 全启用模板后调 `ResolveBindings`（实例/证书/argv/权限映射/审批/模型 caps 校验），失败不冻结/不调 Engine/不写盘、草稿可改；已冻结会话续聊前 `ValidateBindings` 复核，失败无新 run/旧会话不变；`WithDriverBoot(nil)`/不注入保持 P2 legacy。默认仍只读默认角色；写角色拒绝/工作包未接。`sessionBindingsOf` 还原 `EntryVersion`（`Source/SentID` 未持久化留空）。
- `AgentRunner`：FactsAgent 优先，否则 Run+LastStopFactsAgent；只采纳 ObservedAt 非零；`StepResult.StopFacts` 进入既有 finishStep；`Delivered/ReviewRaw` 不伪造；未知 AgentID 仅精确/`default`，不再借唯一 agent。Review/Repair raw 空时优先读 outbox `review.json`（已过 schema 校验），仍空才退 Final；非法 outbox 仍 rejected/needs-human，不走一次纠错。
- StopFacts→M3 详情：映射 `ProcessTreeReaped/ClosedOutputs/ToolsStopped/EffectsStopped/ToolsUnknown/EffectsUnknown/Unknown*`（`ToolsStopped` 仅在 ToolEvidence 非空且无 UnknownTools 为真，Effects 同理；列表复制）；无 facts 保持零/未证实；`Caps` 仍恒零；claims 仍仅 running step 可取消，retry/rework 仍禁用带原因。
- Engine：`Runner==nil` 现在在 `NewEngine` 开头（Store 检查后）返回明确错误，不建 ScopeManager/loop；`New(st, NoopRunner{})` 仅显式测试用。`DisableAutoResumeQueued` 默认 false 保持旧行为；`OpenEngineApp` 设 true。
- `OpenEngineApp(ctx, cfg)`：默认 DataRoot：`os.UserConfigDir()/Coagents/engine`（Windows/macOS）、`.../coagents/engine`（Linux/其它）；GlobalDir 空→`discovery.GlobalDir()`。启动顺序：解析 dirs→`runlock.AcquireWithPurpose(<DataRoot>/.engine.lock, "engine")`→`store.Open`→`driverboot.New`→注入/Discover→注入/BuildAgents→`len(agents)==0`/无缓存不扫→`ErrNoUsableDriver`→`engine.NewAgentRunner`→`NewEngine{Store,Runner,ScopeDir:<GlobalDir>/scope-barriers,MissionRef,DisableAutoResumeQueued:true}`→`runner.Gate=NewScopeAdmitGate`→`New(..., WithDriverBoot(boot, instances), WithDiscovery(...), WithGlobalDir, WithWorkspaces, WithMissionRef, opts...)`。不调用 LocalEngine/SessionService/RecoveryService/WithPublisher；不创建 `<GlobalDir>/runs`。失败逐级逆序释放、errors.Join。
- `EngineApp.Close`（幂等/并发 safe，sync.Once 缓存首错）：`Engine.Close()`→`CloseAgents`→`Store.Close()`→锁 `Release()`；每步失败仍继续后续并 Join。`Engine.Close` 现在：停 loop→取消所有 attempts ctx→等待 runner goroutines 最多 **10s**（包内 `runnerShutdownTimeout`，超时返回 `runner goroutines did not exit within 10s`，之后仍关 ScopeManager 并 Join）→ScopeManager.Close；重复 Close 返回同一结果。P3 集成测试确认协作 Fake 在 Close 返回前 ctx 已取消/已返回；不合作 runner 只能超时暴露（不能强杀）。`CloseAgents` 关闭 ACP wrapper 的所有按成员 driver；wrapper `closed` 锁内先置位，Close 后 `driverFor/Run/RunWithFacts` 明确拒绝且不新建；dsh 无 Close 跳过（依赖 ctx 取消的进程树回收；必须先等 Engine.Close 生效）。
- `cmd/coagents`：`-backend local|engine`（默认 local；未知/大小写/位置参数/缺值 exit 2；`-m1`+engine exit 2；`-h` exit 0 且含 opt-in/锁说明）；`-data-dir`（仅 engine 用）；保留 `-dir/-scan/-m1`。**两种后端都先取 `<GlobalDir>/locks/desktop.lock`（purpose desktop）**，冲突 exit 1 含 owner/path；`main` 改 `os.Exit(run(args, stderr))`，正常/失败路径释放 app 与桌面锁（不再 log.Fatalf 绕过 defer）。`COAGENTS_GLOBAL_DIR`（空/空白→discovery.GlobalDir）；`COAGENTS_DSH_PERMISSION_MODES` 解析 `read-only=p,workspace-write=p`（trim；空串→nil；空项/无等号/多等号/空键/空值/重复→错误 exit 1，不猜；显式未知键保留）传两后端。`-backend local` 原 LocalEngine 路径保留（仅新增 env/锁/dir 错误 stderr）；`-backend engine` OpenEngineApp 失败 exit 1→`NewM3Controller(app.Backend)`→`-dir` 非空 `m3.OpenWorkspace`（错误 stderr+M3 notice，不静默）→RunM3DesktopApp。`coagents-cli` 未改。

**队列重开/恢复（`DisableAutoResumeQueued=true`，OpenEngineApp 固定 true）**
- 仅 `!st.Finished` 的 run 旧 `queued` 步骤转 `StepInterrupted` + `Reason`、`Run.NeedsHuman=true` + 汇总 Reason（不覆盖既有非空 Reason；running/cancelling 既有转换仍保留；mixed 现场 Reason 固定优先级）；确定性 system feed `feed-system-step-interrupted-<stepID>`（与既有 interrupted 同 ID，重复重开幂等）；`notResumedRuns` 写回 engine-state+meta。
- 带 `WorkPackageID` 的 queued step 同步 `PkgNeedsHuman`+明确 Reason+ActiveStepID；queued rework 走 `markPendingReworkNeedsHuman`（PendingRework.State=needs-human 后 nil；ReworkRounds 不变、LastIssues/ReviewMember 保留）；**RetryableRework=false**（run NeedsHuman 下 canAdmit 拒绝，若 token 可重试会产永不准入 queued；`retry.rework` 拒绝原因为无未消耗可重试打回）。finished run 不转换、不写/不 feed、len(queue)=0（enqueue 整体仅在 false 时）。
- 默认 false：行为不变、无新增写盘。true：损坏 feed/meta 使 `loadFromDisk` 失败（NewEngine 失败、ScopeManager 清理；不先半写 engine-state；坏 feed 字节保留；feed 写失败时同 ID 重试幂等）；写回后二次重开稳定；`persistRun` 现在先 LoadMeta，失败返回 error（不再静默跳过 meta）；true 模式对 NeedsHuman/needs-human/interrupted 的 run 比较 meta State/NeedsHuman/StepStates，不一致才补写（幂等；不覆盖 legacy 无关 run）。

### 6.4 已知限制、剩余 Minor 与后续建议（非阻塞，下一轮/最终需记录）

- **默认 local 行为变化**：桌面单实例锁现在对 `-backend local` 也生效（同一 GlobalDir 第二实例 exit 1，首次启动会创建 `<GlobalDir>/locks/desktop.lock` 与 `<GlobalDir>/locks/`）；这是计划 P3d 选择，已在 cmd help 与测试记录。`coagents-cli` 不在该锁内（P5 再议）；显式不同 COAGENTS_GLOBAL_DIR 的桌面进程按目录区分。
- **Engine.Close 边界**：不合作/忽略 ctx 的 Runner 10s 后 Close 返回超时错误但 goroutine/外部进程仍可能存活（不能强杀）；即使超时也会关 ScopeManager，后续访问 fail-closed；Close 不再等待/排空 loop 的 runner 终结事件，关闭期间在飞步骤磁盘保持 running（下次 NewEngine 按 running→interrupted 既有恢复，不落盘为 cancelled/needs-human）；`Close` 错误必须被调用方检查/上报（EngineApp.Close 会继续释放并 Join）；App 级超时单测未入仓（仅审核 overlay 实测）；`runnerShutdownTimeout` 包内变量非 Config。dsh 无 Close，只能靠 ctx 取消；ACP wrapper 在直接绕过 EngineApp 的并发 Run/Close 仍有窄窗口（只检查入口 closed；生产顺序 Engine.Close 等完再关则安全），已注释/测试锁定入口拒绝；外部实现 Close() 的 Agent 须自行幂等（CloseAgents 每次调用其 Close；内置 wrapper 幂等/并发安全）。
- **重开恢复边界**：true 对账只覆盖 `NeedsHuman/needs-human/含 interrupted` 类 run；若 meta 写失败发生在普通非 needs-human 状态（publish 后 idle/finish 后 finished/queued cancel 后 idle），下次 true 重开不会补写 meta，等后续成功 persistRun；若上次转 interrupted 时 feed 已写但 state/meta 写失败，之后再用 `DisableAutoResumeQueued=false` 重开会将旧 queued 当正常 queued（与已写 feed 说明不符；同配置 true 重开幂等安全）；既有 `feedInterruptedStep` 对读错仍忽略未改（只有新 queued helper 严格传播）；`go.sum` 既有 tidy 冗余未清（go.mod 无差）。
- **P3 绑定/模型边界**：旧 P2 冻结快照（AgentID 为空/旧 Driver 语义）在 boot 注入后会被 ValidateBindings 拒绝，不自动迁移/不改旧数据（需新会话或保留无 boot/旧后端）；`ValidateBindings` 只还原但不比较 `EntryVersion` 与实例当前版本（同 ID/入口升级不会因版本漂移拒绝）；`fillRoleStepSpec` 仍只看 FrozenRole.Model、不取 binding pick（dsh pick 预检拒绝；ACP 未开放）；`ModelObserved.Source/SentID` 未持久化/留空；ACP 仍不可用/不握手、Caps.Sandbox=false、非空 sandbox 拒绝；若陈旧缓存伪造 ACP available+Caps.Sandbox=true，Resolve 通过但 acp.Run 会拒（不构成提权）；`ValidateBindings` 对空 AgentID 直接拒；启动快照（实例/证书）运行期间不刷新，rescan 未接。
- **P3a 测试 Minor**：ACP wrapper 运行时契约（BindSession→Run→LastStopFacts 顺序、HostPolicy/ApprovalPolicy 零值）仍缺直接专测（代码已审阅正确；`TestACPInstanceAgentCloseRejectsNewRunAndDriver` 新增覆盖关闭拒绝；`BuildAgents`/`ResolveBindings` 用假入口）；`Discover(true)` 真实扫描分支仅间接覆盖（不测真实 PATH/注册表）；Linux/macOS flock 运行时未实机测试。
- **P3c 测试/UI 边界**：StopFacts 正向分支（证据全且 Unknown 空→ToolsStopped/EffectsStopped=true）未单测（当前公式已代码审阅）；`WithDriverBoot` 输入深拷贝与 StopFacts 返回切片隔离仅代码审查未测试；旧 P2 快照+boot 被拒无 workbench 级测试；`detailStopProven`（ui/detail.go）只看四 bool+Unknown，不检查 StopFacts.Requested/DeliveryReceipt/ObservedAt（正常完成步骤若返回“证据齐且无 Unknown” facts，UI 可显示已停止而 `ProvenStopped` 仍可能 false——P4 前建议统一口径）；memberScope 详情映射代表步骤 facts（当前 claims 全禁/单步无碍，多步成员 P4 需保守聚合）；所有运行状态/停止仍无真实驱动证据（合成证书+Fake Agent 只证明本地接线）。
- **P3 未做/保持**：写角色/工作包/plan→packages/详情 retry/rework/队列投递/`ChatInbox`；`M3SessionDetail` P1a 兼容停止字段仍零；`Caps` 详情恒零；`M3` 未改布局；CLI 切 Engine/清理/默认切换留给 P5/P6；`rescan/skip-scan/add-manual` 仍 `ErrCommandNotWired`；启动时一次发现快照，运行中不刷新。
- **真实产品门**：P3e 未实现/未执行。本机 dsh pending/无证书、无 PermissionModes 生产来源、ACP 不可用、无真模型/真窗/安装授权；`m1.real-entry`/`m1.real-window`/`m1.real-install`/`m3.real-window` 仍 BLOCKED；不得把合成证书/Fake Agent 的本地 GREEN 写为实机 PASS。

### 6.5 下一步 P4 入口与建议

- 读 `docs/superpowers/p4-cards-plan.md` §2 缺口（ManualActions 仅测试调用/不更新 PackageState、ManualRework 不取消 Runner、ManualApprove 缺 ClosedWriteIntents、work=manual 不登记 PendingCandidate、cmdPublishPackage 无 Git 合并、QuestionAnswerPayload/ValidateQuestionAnswers 无命令入口、ReviewGate 分片态内存、FeedMessage.CardRef 未用）；按 §3 建单：
  1. **P4a**：独立 `Projection.Cards` 只读模型 + `questions.json` 解析（from outbox/handoff）+ workbench `M3CardsProvider` + `M3View.Cards` 只读渲染（question/review/approval/merge/abandon；approval/merge 互斥；不走 feed CardRef）；含禁用原因/状态、无卡/错误/重开/切换测试。建议先拆 engine 投影 schema/tests 与 UI 渲染两个子片（注意 engine/ui/workbench 跨包写集顺序）。
  2. **P4b**：`questions.answer`（RequestID+Digest+blocking/选项校验、唯一 KindAnswer、同 run 续步、幂等/action ledger）+ 放弃确认（复用 `stop.abandon` 或按计划）；
  3. **P4c-1**：`package.merge`（pending SHA/digest+Confirmed、真实 Git 合并一次、写域释放/依赖放行/崩溃对账、在 loop 同步 60s 的取舍/后台状态）；**P4c-2**：`manual.approve`（ManualOnly pending、不冒充自动 pass、不合并）；
  4. **P4d**：`manual.rework`/`retry.rework` 人工打回（先取消+收齐 StopFacts 才能 resume；已发布拒绝；依赖 P3 已接的 StopFacts 与 engine 既有 rework 状态机）。
- 计划 §7.2 的开放产品决定（人工合并命令语义、卡片显示、确认/Actors 等）按计划推荐落地并在实现/HANDOFF 记录；不要把 P3 未开放的写角色默认或真实认证偷偷打开。
- 每个切片仍按 AGENTS.md：自审→独立审核→修复复审→主控精确 add/commit/push；子代理不做 git；验证记录诚实（本轮未跑项见 §6.2/§6.4）。
