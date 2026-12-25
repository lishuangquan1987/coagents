# Coagents 实现计划交接进度说明（2026-12-25 傍晚 P4a/P4b 完成后更新）

> 用户于 2026-12-25 上午曾要求停止并写交接（见 §5）；随后同一长期目标（goal id `goal-9580b567-fb91-4507-9288-dba002daa6de`）继续执行：Round 7 完成 P3，Round 8 完成 P4a/P4b（只读卡片、问题回答、放弃确认）。所有子代理均已停止，无后台任务在写文件；文档提交后工作树应干净。
> **当前权威状态在 §0 与 §7（Round 8，P4a/P4b 完成；P4c/P4d 待做）。** §1–§6 是更早轮次（P2/P3）的历史记录；涉及 P4 的旧“未开始”描述以 §7 为准。

---

## 0. 立即读这份「先做什么」（2026-12-25 傍晚，P4a/P4b 完成后，当前权威）

1. **仓库现场**：分支 `feat/coagents-plan`。Round 8 提交依次为 `6b87f47`（P4a UI）、`65ac233`（P4a Engine）、`df518fb`（P4a workbench）、`2105b36`（P4b Engine）、`885aebd`（P4b 客户端），再到本交接/文档提交。**origin 同步状态以 `git rev-parse HEAD origin/feat/coagents-plan` 为准**：Round 8 末多次 `git push` 因网络连接中止/无法连接 github.com:443 失败（实现提交后两次、文档提交后多次），若仍 ahead 请重试 `cmd /c "git push origin feat/coagents-plan" 2>&1 | Out-String`（前一轮 origin 在 `f6db7eb`）。接手先 `git status --short --branch`、`git log --oneline -10` 确认。
2. **先读**：本文件 §7（Round 8 P4a/P4b 详情、验证、已知边界、下一步）→ `docs/superpowers/p4-cards-plan.md` §3.4/§3.5（P4c/P4d）、§4.3/§4.4/§4.5（命令/幂等/权限）、§5（UI）、§7（风险/开放决定）→ `docs/design.md` §23（P4 落地记录）→ 需要 P3 细节查 §6/`p3-runner-plan.md`。初始总计划 `docs/superpowers/plans/2026-12-23-implementation.md`。
3. **环境命令前缀（PowerShell 每次必设）**：
   ```powershell
   $env:GOTOOLCHAIN='local'; $env:CGO_ENABLED='0'; $env:GOPROXY='off'
   ```
   - push 用 `cmd /c "git push origin feat/coagents-plan" 2>&1 | Out-String` 并核对 `git rev-parse HEAD origin/feat/coagents-plan`（PowerShell 会把 stderr 进度显示成 RemoteException；偶发网络失败重试）。
   - 源码编辑只用 `edit`/`apply_patch`/`write`，禁止用 PowerShell 编辑源文件（编码会坏中文）；子代理一律不做 git 写操作，主控精确 `git add <具体文件>`（禁止 `git add -A`）。共享任务写集要拆开，避免同文件并发改。
4. **当前产品状态（别误以为已上线）**：
   - **已完成 P1a/P1b/P2a/P3a–P3d、P4a/P4b**：Engine 持久化事实、workbench 控制面 + 命令桥、M3 会话列表/详情、driverboot、StopFacts 回流、绑定预检、runlock、`OpenEngineApp`、`-backend engine` opt-in；**P4a 只读卡片**（`Projection.Cards`：question/review/approval/merge/abandon，`questions.json` 仅从本步权威 artifacts 解析并按 digest 固定，review gate 进度仅在本进程已知时展示，重启/候选变更 `Known=false` 不给假计数；workbench `M3Cards` 逐字段深拷贝映射；M3 只读渲染）；**P4b 问题回答与放弃确认**（`questions.answer`、blocking 闸门、`stop.abandon` 确认与严格绑定、M3 回答/确认交互、workbench `SubmitCardCommand` 白名单 `questions.answer`/`stop.abandon`）。
   - **默认后端仍是 LocalEngine**（`-backend local`），`coagents-cli` 未改（P5）。**P4c（`package.merge` 真实 Git 合并、`manual.approve`）与 P4d（`manual.rework`/`rework.retry`）未做**：卡片 `approve/merge/retry/rework` 仍不渲染/不启用；workbench `SubmitCardCommand` 白名单仅 `questions.answer`/`stop.abandon`，其余（含 P4c/P4d kind）仍 `ErrCommandNotWired`；旧 `Submit` 白名单不扩；`package.publish` 仍是旧“状态确认”语义（不做 Git 合并）。写角色/工作包/计划派发仍未接线（写角色仍被拒绝）。
   - **真实产品门仍 BLOCKED**：P3e 未执行/未授权真实模型/真窗/安装；本地测试只证明接线/拒绝/不伪造，不是实机 PASS。`m1.real-entry`/`m1.real-window`/`m1.real-install`/`m3.real-window` 仍 BLOCKED，不得填 PASS。
5. **下一步直接可做：P4c → P4d → P5/P6**（详见 §7.5）。按 `p4-cards-plan.md`：
   - **P4c-1 `package.merge`**：`work=manual`、精确 `CandidateSHA`/`ExpectedDigest`/`Confirmed`/`Actor`；真实 Git 合并一次；发布状态/写域释放/依赖放行/崩溃对账；`work=auto` 不人工放行；冲突/越界/未决写域停 needs-human 并保留现场；新增 `package.merge`，不改 `package.publish` 语义。
   - **P4c-2 `manual.approve`**：只登记 `ManualOnly` pending、不冒充自动 pass、不合并（两步：approve → merge）；只处理缺片/过期/need-human，不覆盖已有 blocker；`ReviewedDiff` + `Confirmed` + 非空 Reason/Actor。
   - **P4d**：`rework.retry` 卡片（仅 `RetryableRework && PendingRework==nil`）、`manual.rework`（先取消+收齐 StopFacts 才能 resume；已发布拒绝；不耗自动轮）。
   - **P4c 硬约束**：命令必须按**真实 Git HEAD/pending** 重验候选/阻断，**不可单信 `PackageState.ApprovedSHA`**（P4a 遗留 R-1：legacy `cmdSubmitReview` 失败时可能先写 ApprovedSHA）；重启后 `ReviewGate` 进度 `Gate.Known=false`，不可假称收齐/已合并。P4c 动作需同时在 Engine claims/新命令、workbench 白名单、UI actions/渲染/确认三端接通（`CardConfirmView` 已有 StepID/Member/Status 与 `ReviewedDiff` 预留字段；`SubmitCardCommand`/`m3P4bCardActions` 目前只放行 answer/abandon）。不要切默认/声称真实认证。
6. **P4b 行为/约定（写 P4c 前必读 §7.3/§7.4 全文）**：`questions.answer` 严格按 `Command.RunID`（无 active 回退）+ RequestID/Digest 精确绑定；未知 key/blocking/options（选项按 trim 规范化）校验；成功写唯一 `KindAnswer` feed（答案原文）并建同 run/同成员只读 `StepKindContinue`（确定性 `step-answer-<requestID>`），不建 run/不耗 rounds；同 ID ledger 幂等，ledger 丢失按 answered 对账并校验 feed/步骤；**persist 失败回滚内存**（保持 pending，feed 保留；同答案重试恢复，改答案得到明确 `feed-write-conflict`；I4 非事务窗口为已知限制）；blocking 闸门只对 `pending+blocking+run 未结束+结构可答` 阻断 continue（写成员/已结束/不可答来源不永久卡死）；`stop.abandon` 严格非空 RunID+StepID、精确目标、可放弃门槛（拒绝 done/failed/needs-human/已证实停止/已放弃/重复/queued-cancel），保留墓碑/写域锁。UI 仅回答（选项/自由文本+提交）与 abandon（展示 StepID/成员/步骤状态二次确认+必填 Reason）可交互；P4c/P4d/未知动作不渲染不发送；无窗渲染无自动化测试（已知限制）。
7. **验证基线**（Round 8 实跑，详见 §7.2）：审核员最终树 **engine 全包 PASS 819.554s**（P4b 修复后）、engine 聚焦 PASS 126.675s、关键回归 PASS 337.250s；**workbench 全包 PASS 252.880s**（P4b client 复审树、engine rollback 前）；UI 全包 PASS 22.185s；主控在提交后的最终树实跑 `go vet`（engine/ui/workbench）/`go build ./...` exit 0、UI 全包 PASS 17.544s、workbench P4b 定向 PASS 37.550s。Round 8 **未跑**：全仓 `go test ./...`、全量 `go vet ./...`、三端交叉 build、acceptance-check/tag vet、真窗/真模型、`-race`（CGO=0 不可用）、P4b workbench 全包在 I2 回滚后的复跑（仅定向 37.55s + engine 全包）。接手续作时先跑 `go vet ./...`、`go build ./...` 并适时补全量；不要声称未跑项 PASS。
8. 旧 §0（Round 7/P3 交接）已由本节替换；§1–§6 是历史记录。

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

## 3. 接续顺序（2026-12-25 傍晚，P4a/P4b 完成后更新）

1. **先确认现场**：`git status --short --branch` 应 clean；先核对 `git rev-parse HEAD origin/feat/coagents-plan`（Round 8 末多次 push 遇网络中止/无法连接；若 ahead 重试）。`git log --oneline -10` 应见 §0/§7.1 的 P4a/P4b 提交与本次交接/文档提交。先跑 `go vet ./...`、`go build ./...` 作为起始基线（Round 8 只做 scoped vet/build 与包级测试，未跑全仓/交叉，见 §7.2）。
2. **下一步：P4c → P4d → P5/P6**（`docs/superpowers/p4-cards-plan.md` §3.4/§3.5/§4.3-§4.5/§5/§7；详见 §7.5）：
   - **P4c-1 `package.merge`**：`work=manual`、精确 SHA/digest/Confirmed/Actor；真实 Git 合并一次；发布/写域释放/依赖放行/崩溃对账；`work=auto` 不人工放行；冲突/越界/未决写域停 needs-human 保留现场；不改 `package.publish` 语义。
   - **P4c-2 `manual.approve`**：只登记 `ManualOnly` pending、不计自动 pass、不合并；只处理缺片/过期/need-human，不覆盖 blocker；`ReviewedDiff+Confirmed+Reason/Actor`。
   - **P4d**：`rework.retry` 卡片 + `manual.rework`（先取消+收齐 StopFacts 才 resume；已发布拒绝；不耗自动轮）；依赖 P3 StopFacts 与既有 rework 状态机。
   - **P5/P6**（更后）：CLI 切 Engine、统一/清理与默认后端切换。**默认仍 LocalEngine，真实认证仍不可用；不要提前切默认或把本地绿写成实机 PASS。**
3. **P4c/P4d 先处理/记录的历史遗留（非阻塞，详见 §7.4）**：P4a R-1（legacy `cmdSubmitReview` 失败时可能先写 ApprovedSHA → **P4c 必须按真实 Git HEAD/pending 重验**）；P4a R-2 测试缺口；`Gate.Known=false` 时不得假称收齐/可合并；`buildCards` 读 `ScopeManager.Tombstone`（性能/纯内存语义收窄）；`mustLoadAuthorityHandoff` 吞错、`answersEqual` missing vs 空串、`questionAnswerable` 未复制 canAdmit 全部屏障（回答后续步可能留队）、`stop.abandon` 对 interrupted 仍可 Reserve 新墓碑（卡片禁用，仅直接 API）、`persistRun` 两文件非事务边界；P4b I4 feed/state 非事务窗口（已给明确冲突提示+同答案恢复）；**P4c 新动作的 UI 无自动化渲染树测试**（既有 P4a/P4b 同样边界，`m3.real-window` BLOCKED），需在实现/审核时明确证据边界。
4. **下一轮/最终整体验证**（Round 8 未跑项，接手后按改动补跑）：
   - `go test ./... -count=1` 全仓；`go vet ./...`；`CGO_ENABLED=0` 三端（windows/darwin/linux）交叉 `go build ./cmd/coagents ./cmd/coagents-cli`；`-tags=coagents_acceptance` 三端 vet `./internal/acceptance ./scripts/acceptance-check`。
   - `go run ./scripts/acceptance-check -stage m1|m2|m3 -os windows` 须仍如实非零 `BLOCKED`（最近已知 JSON exitCode 1/2/1）；核对 `docs/acceptance/{m1,m2,m3}.md` 无预填 PASS。真窗/真模型/安装未授权，仍 BLOCKED。
5. **产品门 BLOCKED 的真实原因（不可伪造）**：用户未授权真实模型调用、未授权开真桌面窗口、未授权联网安装第三方桥接；本机 PATH 只有 `dsh`（`0.3.0-rc.4`，未跑过真实模型校准证书，状态 `pending-driver`），`claude`/`codex`/`reasonix` 不在 PATH。因此 `m1.real-entry`、`m1.real-window`、`m1.real-install`、`m3.real-window` 客观保持 **BLOCKED**，本地测试绿只证明接线/拒绝/不伪造，不是实机 PASS。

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

---

## 7. Round 8 详细交接（2026-12-25 傍晚，P4a/P4b 完成；当前权威）

### 7.1 本轮提交、文件与审核

分支 `feat/coagents-plan`，Round 7 末 HEAD `f6db7eb`。本轮 5 个提交（按提交顺序）：

| Commit | 内容 | 主要文件 | 审核 |
| --- | --- | --- | --- |
| `6b87f47` | P4a UI：`CardView`/`CardButton.Dangerous`/Review/Gate/Shard/Approval/Merge/Abandon 视图、`M3CardsProvider`、`M3View.Cards`/`View` fresh 读取/去重/深拷贝/error→Cards=nil+Notice、无卡不渲染的只读卡区与保守文案 | `internal/ui/{cards.go,m3.go,mygo.go,m3_cards_render.go(新),m3_p4_cards_test.go(新)}` | 独立审核通过；5 条非阻塞 Minor/测试建议（见 §7.4） |
| `65ac233` | P4a Engine：只读 `Projection.Cards`/`buildCards`、`questions.json` 仅本步权威 artifacts 解析与 digest 固定、同 step 幂等/新批次 supersede、`ReviewGate.Progress()`、`ReviewGateState` 候选固定、`Gate.Known`/策略失效、rework 新 HEAD 失效旧候选、abandon 只读卡；P4a actions 空 | `internal/engine/{cards.go(新),cards_test.go(新),state.go,engine.go,review.go,publication.go,delivery.go}` | 首轮 1 Important（新候选 `LastIssues` 旧 blocker 证据）+ 3 Minor；修复（候选切换/GateApproved 清旧 issues、卡片按当前 gate 防御、未知 Summary 前缀、review 卡仅在有 durable/gate 时发、rework 成功写新 HEAD 后失效旧候选、补 UnknownScopes 测试）后复审通过；余 R-1/R-2（§7.4） |
| `df518fb` | P4a workbench：`Backend.M3Cards` 读 fresh `eng.Projection().Cards`，空/未知/草稿空，按 session 过滤保序、逐字段深拷贝映射（Question/Review/Gate/Shards/Approval/Merge/Abandon/Actions），`ui.M3CardsProvider` 断言；无缓/不读盘/不调模型/不 Submit | `internal/workbench/{cards.go(新),cards_internal_test.go(新),cards_test.go(新),backend.go}` | 独立审核通过（6 条非阻塞映射测试 Minor，见 §7.4） |
| `2105b36` | P4b Engine：`CmdQuestionAnswer`/`questions.answer`（严格 binding、blocking/options/未知 key、唯一 `KindAnswer`、同 run 只读 `StepKindContinue`、确定性 ID、幂等/对账、persist 失败回滚）、blocking 闸门只阻断可答 blocking、`stop.abandon` 严格 RunID/StepID + 可放弃门槛、P4b 卡片 claims、P4a 旧断言升级 | `internal/engine/{questions.go(新),questions_answer_test.go(新),questions_answer_hardening_test.go(新),cards.go,cards_test.go,commands.go,state.go,engine.go}` | 首轮 4 Important：I1 blocking 闸门统计不可答问题可永久卡死、I2 persist 失败仍启 Runner、I3 带空白选项永远不可回答、I4 feed/state 崩溃窗口误报+换答案永久拒；补充 2 Important：S1 错 RunID/StepID 回退误放弃、S2 无“可放弃”门槛（done/已证实停止仍被接受并永久阻断写域）；修复后复审剩 I2 残留（persist 失败未回滚→UI 无法重试），再修复回滚内存+回归后**最终通过**。M1/M2/M3 修，M4-M7 记录 |
| `885aebd` | P4b 客户端：workbench `SubmitCardCommand`（白名单/必填 ID/RunID/SessionID、stop.abandon 投影 RunID 核对、提交串行/结果/警告/错误、不本地改状态）、M3 `M3Actions` 7 回调、controller 草稿/确认（`CardConfirmView` 绑定 StepID/MemberID/StepStatus 并展示/重校验、答案/确认 payload/稳定 actionID、成功清/失败留）、question 选项/文本+提交、abandon 危险二次确认（必填 Reason）、P4a 旧断言升级 | `internal/ui/{cards.go,m3.go,m3_cards_render.go,m3_p4_cards_test.go,mygo.go,m3_cards_actions.go(新),m3_p4b_actions_test.go(新)}`；`internal/workbench/{backend.go,cards.go,cards_internal_test.go,cards_test.go}` | 首轮 1 Important（放弃确认未冻结/展示 StepID，Confirm 用最新卡重算 stepID 不比对）+ 5 Minor；修复后复审**通过**（I-1、M-1..M-6 关闭；余 2 非阻塞观察 §7.4）。实现期间客户端发现 `cmdAbandonStop` 的 `findRun` 回退问题并上报，促成 Engine S1/S2 |

- 提交前主控仅在 `internal/workbench/cards.go` 更新了过时注释（旧 `findRun` 回退 → Engine 已严格绑定；保留投影 RunID 核对为纵深防御），随后最终树复跑 vet/build/UI/workbench 定向通过（§7.2）。未夹带其它改动。
- **push 状态**：Round 8 末 `git push origin feat/coagents-plan` 多次因网络（`Recv failure: Connection was aborted` / `Failed to connect github.com:443`）失败（实现提交后两次、文档提交后多次）；`origin/feat/coagents-plan` 仍为 `f6db7eb`（本地 leading 5 个实现提交 + 文档提交）。**下一轮先重试 push** 并核对 `git rev-parse HEAD origin/feat/coagents-plan`；不要误以为 origin 已同步。
- 任务板：task-19/20/21/22/23 均 completed（22 经多轮 reopen/修复/review 后 completed revision 9；23 复审后 completed）。所有子代理已 inactive。

### 7.2 本轮实际验证记录（2026-12-25，Go 1.27.3，`CGO_ENABLED=0`，`GOTOOLCHAIN=local`，`GOPROXY=off`）

| 项目 | 结果（实跑） |
| --- | --- |
| P4a UI 审核/实现 | `go test ./internal/ui -count=1` PASS 16.128s（最终 UI 树）；实现报告 topology/vet/gofmt/build 通过 |
| P4a Engine（复审最终树） | `TestCards` 16 顶层 PASS 93.7s；含 rework 的定向回归 PASS 432s（一次 Windows Git 冲突夹具噪声隔离/复跑）；`-count=2` `TestCards` 实现自报 PASS 154.496s；`go vet ./internal/engine`、`go build ./...`、gofmt 通过 |
| P4a workbench | 映射/真实 Engine 定向 PASS（实现 18.768s；审核员独立复跑通过）；旧 Submit 白名单回归通过 |
| P4b Engine（首轮实现） | 新 8 条 PASS 58.710s；关键回归 394.134s PASS；全包一次因 `newAutoMergeEnv` 的 `git commit` “nothing to commit” 噪声 FAIL（`TestPendingBlockingQuestionBlocksContinue`），隔离 `-count=2` PASS 29.672s（噪声，不改断言） |
| **P4b Engine（最终复审树，含回滚）** | 聚焦 `TestQuestionAnswer.*|TestPendingBlockingQuestionBlocksContinue|TestQuestionCardClaimsMatchAnswerability|TestAbandonCardUsesExistingStopAbandonWithConfirm|TestBlockingQuestionGate.*|TestAbandonStop.*`：14 顶层 PASS 126.675s；关键回归 PASS 337.250s；**全包 `go test ./internal/engine -count=1 -timeout 2400s` PASS 819.554s**；FINAL-PROBE1/DISK-PROBE PASS 4.918s/5.356s（临时 overlay，仓库无残留）；`gofmt`/`go vet ./internal/engine`/`go build ./...` exit 0 |
| P4b client（复审最终树，engine rollback 前） | `go test ./internal/ui -count=1` PASS 22.185s；UI 13 顶层定向 PASS 1.411s；workbench 11 条定向 PASS 39.512s；**workbench 全包 `-count=1` PASS 252.880s**；gofmt/vet/build/`git diff --check` 通过 |
| 实现自报（供对照，未全部复核） | P4b client UI 全包 38.259s、workbench 定向 53.089s、workbench 全包 274.552s；P4b Engine 全包 816.724s（回滚前）、workbench 全包 206.804s（严格 engine 后、回滚前） |
| **主控最终树（提交后）** | `go vet ./internal/engine ./internal/ui ./internal/workbench` exit 0；`go build ./...` exit 0；`go test ./internal/ui -count=1` PASS 17.544s；workbench P4b 定向 11 条 PASS 37.550s；`git status` 干净（docs 提交前） |

**尚未实跑/必须诚实带入下轮**：
- **未跑**全仓 `go test ./... -count=1`、全量 `go vet ./...`、三端（windows/darwin/linux）`CGO_ENABLED=0` 交叉 `go build ./cmd/coagents ./cmd/coagents-cli`、`-tags=coagents_acceptance` 三端 vet/acceptance-check。Round 7 的旧未跑项亦未补。
- **未跑** P4b workbench 全包在最终 engine I2 回滚后的复跑（客户端复审的全包 252.880s 是 rollback 前 engine；engine 回滚仅改 `questions.answer` 失败分支；最终树只复跑 workbench 定向 37.550s + engine 全包 819.554s）；未跑 P4b 后的 cmd/`go test ./cmd/...`。
- **未跑**真实窗口/真实模型/安装（未授权；P3e 未执行）：无真窗渲染/控件树自动化测试（`m3.real-window` 仍 BLOCKED），无 `-race`（CGO=0 不可用）。所有 P4 本地绿只证明接线/拒绝/不伪造，不是实机 PASS。
- 未单独为 P4c/P4d 做任何实现；P4c/P4d 命令/UI 仍按未接线/不渲染处理。

### 7.3 本轮实现语义（写 P4c/P4d 必须知道）

**P4a 只读卡片**
- Engine `Projection.Cards []Card`（`cloneProjection` 深拷贝），`Card` 快照含 `ID/Kind/SessionID/RunID/PackageID/StepID/MemberID/Status/Blocking/Title/Summary/Reason/Question/Review/Approval/Merge/Abandon/Actions`；稳定排序 question → abandon → approval/merge → review（同 Kind 内稳定 ID 排序）。`Action` 由 P4b claims 填充（P4a 曾全空）。Card ID：`card-q-<RequestID>`、`card-review-<runID>-<pkgID>-<SHA|NO_SHA>`、`card-approval-<runID>-<pkgID>-<candidateSHA>`、`card-merge-<runID>-<pkgID>-<pendingSHA>`、`card-abandon-<runID>-<stepID>`；绝不把旧卡改绑新候选/请求。
- **问题解析**：`delivery.finishStep` 的无包只读 step 在完成/feed 之后调用 `applyQuestionsFromStep`，**只读该 step 本次权威 artifacts 中 `questions.json`**（SHA256 须等于 `QuestionsDigest(raw)` 已 pin 的 digest）；无效 → run `NeedsHuman`+Reason+system feed（无卡）；同 step 幂等，新批次将旧 pending supersede；RequestID=`q-`+sha256(runID\0stepID\0digest)[:16]，`Digest=QuestionsDigest(raw)`。**P4b 起 `parseQuestions` 对 options 逐项 `TrimSpace` 规范化**（raw/Digest 不变；trim 后空选项仍无效 `validateQuestions`），卡片/ValidateQuestionAnswers/prompt 都用规范化 options；提交答案原文保留。
- **Review/Gate**：`ReviewGateState` 记录候选；`Gate.Known=true` 仅本进程真实 gate 存在、gate candidate==`pkg.ReviewCandidateSHA`、gate specs 与当前配置一致；`Progress()` 只读。重启/候选变更/规则变化 → `Known=false`、Shards nil，**不显示 0/N/已收齐**；未知时 durable Summary 用“上次裁定（分片进度已丢失）：…”前缀；review 卡只在有 durable 结果或当前 gate 时发，裸 `ReviewCandidateSHA` 不发。候选切换清 `LastIssues/ReviewPassed`，GateApproved 清空上次 fail issues；卡片 issues/approval blocker 按当前 gate 防御（Known 时失败证据只用当前 gate；Known=false 时 durable LastIssues 作历史证据）。rework 成功写新 HEAD 后失效旧候选/LastIssues/ReviewPassed/gate cache（但 WriteUnknown/在飞/queued 无新 HEAD 时可能暂留旧候选 → P4c 必须真实 Git 重验，R-1/M-3）。work=auto 不发人工 merge。
- **Abandon 只读卡**：`StopProven=false` 显示未证实；UnknownScopes 只来自 StopFacts（不读 ScopeManager tombstone；P4b claims 例外见下）。
- **workbench/UI**：`Backend.M3Cards(sessionID)` 读 fresh `eng.Projection().Cards`，空/未知/草稿（无 Engine session）返回空；只保序过滤 `Card.SessionID==sessionID`，逐字段深拷贝映射到 `ui.CardView`（Question 扩展字段/QuestionSpec/Answers、ReviewCardView+GateProgressView+Shards、Approval/Merge/Abandon、CardActions→CardButton.DisabledReason/Dangerous）；`DraftAnswers` 不填；不读盘/feed、不调模型、不 Submit、无缓存。`M3Controller.View` 有 provider 每次 fresh 读取，按 ID 保序去重+深拷贝；provider 错误 `Cards=nil` + Notice（不回退旧卡）；无 provider/无卡 `Cards=nil`，mygo 在群聊头像条后、消息流前仅在 `len(Cards)>0` 时渲染；会话切换/NewSession/成功 OpenWorkspace 清卡片草稿/确认。

**P4b questions.answer / 放弃确认**
- `CmdQuestionAnswer="questions.answer"`；`cmdQuestionAnswer` 严格按 `Command.RunID`（空/错→拒绝，无 active 回退；错 run ErrNotFound，无效 ErrBadCommand 不缓存）；payload 只解 `{requestId,digest,answers}`；校验先于任何 feed/状态写入：session 存在且 Frozen → RequestID 属于 run → 已 answered/superseded 分支 → `questionAnswerable` → `digest==req.Digest` → 未知 key（排序）拒绝 → `ValidateQuestionAnswers`（blocking 全答、trim 后选项合法、非 blocking 可空）。`questionPendingAnswerable`（结构可答）含：pending、原步骤同成员/只读/done、digest、冻结成员绑定+只读角色、**`!mb.Locked`**、`answerStepID(req.ID)` 未占用；`questionAnswerable` 再加 run 未 Finished、无 queued/running/cancelling 步骤。所有拒绝 `ErrBadCommand`（不缓存假失败）；已答新 ID → Accepted=false/Status answered，superseded → Status superseded。**`NeedsHuman` 单独不阻断回答**。
- **成功顺序**：① 写唯一 `KindAnswer` feed：ID `feed-answer-<requestID>`、Author user、`Body` 含 requestId/digest、逐题 `[Q-ID｜阻塞/可选] 题面` 与答案**原文**（未填非 blocking 标“未填写”）、`Refs` 含原 step/`card:card-<reqID>`/`request:`/`digest:`/`answer-step:`/`detail:<runID>`，**不写 `FeedMessage.CardRef`**，`At=now`；② 内存：req.Status=answered、Answers 原文、AnswerActionID/AnswerStepID/AnsweredAt；同 run 建一步 `StepID=step-answer-<requestID>`、`Kind=StepKindContinue`、同 Session/成员/Role/Cwd/Worktree/BackendSessionID/Origin、`ReadOnly=true`、空包 `WorkPackageID=""`、`Round/ReworkAttempt=0`、无 deps/owns、`ActionPlan{ID:"ap-answer-"+req.ID,MemberID,WriteKeys:{Complete:true,EvidenceRef:"read-only-role"}}`、`HandoffInput` 读 run 权威 handoff（不采信 payload）、`fillRoleStepSpec`；不建 run、不耗 rounds、不动 packages；**不调用 startReworkAttempt**；③ `persistRun` **成功后才 `enqueueStep`**；④ 返回 Accepted=true,RunID,SessionID,StepID=新 step,Status answered,Data `{requestId,digest,answerStepId}`。原提问步骤不存在/AnswerStepID 已占用→拒。
- **幂等/重放**：同 ID 同 payload ledger `Duplicate=true` 原结果；同 ID 异 payload `ErrDuplicateID`；已 answered 的其它 ID 拒绝（不缓存），不写 feed/不建步；同 ID 且 AnswerActionID==cmd.ID → `reconcileAnsweredQuestionAnswer`：校验 digest/answersEqual 原文、AnsweredAt 非零、AnswerStepID 为确定性 ID、step KindContinue+同 member+ReadOnly+同 run/session+WorkPackageID 空、feed 存在且 `feedMessageSameContent` 与期望一致（忽略 At/Summary/Collapse）；若 step 为 StepQueued 且不在队列 → 先 `persistRun` 成功再 `enqueueStep`；返回 Accepted=true,Duplicate=true 同 StepID。
- **失败语义**：feed 写失败（非冲突）→ Accepted=false,Status `feed-write-failed`，无状态/字段/step/queue 改动、不启 Runner；**feed 同 ID 异内容（ErrFeedIDConflict）**→ Status `feed-write-conflict`，Reason 准确说明“已有同 ID 既有回答（可能上次写 feed 后状态未落盘）；本次未改状态/未建 step；核对聊天记录按当时原文重交（相同答案可恢复）或人工”；保留 `ErrFeedIDConflict`+`ErrBadCommand`；不自动采用旧答案/不删 feed。**persistRun 失败**→回滚内存：恢复旧 req（pending、清 Answers/AnswerActionID/AnswerStepID/AnsweredAt）、删新 step、截断 StepOrder、`st.State=deriveRunState(st)`（回 idle）；feed 保留；返回 Accepted=false,Status `persist-failed`,StepID=尝试的 stepID（ErrBadCommand 不缓存）；同答案同/新 ID 重试走 pending 正常路径（Feed.Append 同内容幂等）成功一次；改答案得到 feed-write-conflict。队列此时无该步，handleCommand error 路径不会启动 Runner；其再次 persist 写入 pending 态。
- **blocking 闸门**：`cmdContinue` 在会话冻结检查后调用 `blockingPendingQuestionReason(sess)`：扫描该 session **所有 runs**，仅 `pending && blocking && !st.Finished && questionPendingAnswerable(st,sess,req)` 计入 → Accepted=false,Status `blocked-by-question`,Reason+ErrBadCommand，不建 run/不推版本/不启动/不缓存；在飞步骤导致暂时不可答但仍结构可答且 run 未结束→仍阻断；run 已结束 / 写成员只读步骤产物 / 缺绑定 / 成员锁 / 续步 ID 冲突等**不可答来源不再永久阻断**；非 blocking-only 不阻断；`questions.answer`/`stop.abandon`/`rework.retry` 不经过。文案：“回答提交成功后即可继续，不必等待续步执行完成”。
- **stop.abandon（P4b 复用并收紧）**：`cmdAbandonStop` 仍 `ConfirmAbandon{Confirmed,Reason,Actor,StepID,TombstoneID,At}`（无 JSON tag；小驼峰 `{confirmed,actor,reason,stepId}` 可解码）。**要求非空 `cmd.RunID` 与非空 `p.StepID`**；`st=e.runs[cmd.RunID]` 不存在→rejected+ErrBadCommand+ErrNotFound+Reason（无 active 回退）；`targetStep=st.Steps[p.StepID]` 不存在→rejected+Reason 含“找不到要放弃的步骤 …（不属于 run …）”（**无任意步骤/其它 step 回退**）；`TombstoneID` 非空须等于 intentID 或 `intentID:` 前缀；`abandonableStepForStop` 门槛：**允许** Running/Cancelling/Interrupted 与未证实停止的 StepCancelled（非 queued-cancel）；**拒绝** nil / StepAbandoned / 已有 Abandonment（`latestAbandonmentForStep`，含 tombstone-only 旧记录）/ `StopFacts.ProvenStopped() && WriteState != WriteWritten`（含 cancelling 期间 StopFacts 完整的 TOCTOU）/ `StepCancelled && StartedAt.IsZero() && WriteState==WriteNone`（queued-cancel）/ Done/Failed/NeedsHuman/Queued/未知；拒绝均 ErrBadCommand（不缓存）。确认字段/行为沿用：缺 Confirmed/空 Reason/空 Actor 拒；成功持久化 Abandonment/stop.abandoned 事件/system feed/Warning、把目标标 abandoned，**保留 tombstone、写域/成员锁、Released=false**；不消墓碑；重开保持不调模型。**handler 故意仍比卡片 claims 宽**（允许对尚未 CancelRequested 的 Running 直接放弃、允许 Interrupted 无墓碑时 Reserve）以兼容既有 workbench 契约/测试（`CancelRequested` 可保持 false；`TestBackendAbandonStopMapsConservatively` 等）。
- **卡片 claims（P4b）**：question pending 且 `questionAnswerable` → `CanAnswer=true,AnswerReason=""`，唯一 `{Action:"answer",Label:"提交回答",CommandKind:"questions.answer",Enabled:true,Dangerous:false}`；pending 不可答 → `CanAnswer=false`、非空 AnswerReason、一个 disabled answer 动作且 `Action.Reason==AnswerReason`；answered/superseded → CanAnswer=false、明确原因、**Actions 为空**。abandon 仅当未 Abandoned、`StopProven=false`、`abandonWaiting`、`CancelRequested`、`e.scopes.Tombstone(intentID)` 存在且 `Phase==ScopePhaseCancelling` → 唯一 `{Action:"abandon",Label:"放弃等待",CommandKind:"stop.abandon",Enabled:true,Dangerous:true}`；否则唯一 disabled abandon 动作+真实 Reason（已放弃/停止已证实/无真实墓碑/阶段不符/interrupted 无 tombstone/ScopeManager nil 等）。review/approval/merge/未知 Kind Actions 仍空。P4a `assertCardsReadOnlyP4a`→`assertCardsClaimsP4b` 精确更新，未削弱只读/不伪造/深拷贝/保守文案。**注意**：为判 abandon 真实墓碑，`buildCards` 对 abandon claims 会读 `e.scopes.Tombstone`（loop goroutine 持 barrier.mu，全量 scope ops 扫描；无竞态/死锁，但不再是纯内存投影，见 §7.4 M4）。
- **P4b 客户端 SubmitCardCommand**：白名单仅 `questions.answer`（`engine.CmdQuestionAnswer`）与 `stop.abandon`（`engine.CmdAbandonStop`）；其它/空/空白 Kind→包装 `ErrCommandNotWired`；空/空白 `cmd.ID`→ErrCommandNotWired 零回执（不自动生成）；**`TrimSpace(cmd.RunID)==""` 或 `TrimSpace(cmd.SessionID)==""`→普通错误零回执**（不调 Engine，不冒充未接线）；ctx 取消在锁前/锁后检查（nil 安全）；`b.submitMu` 串行；`stop.abandon` 在锁内/ctx 后先核对 `b.eng.Projection().Runs[cmd.RunID]` 存在，不存在→零回执+包装 `engine.ErrNotFound`（纵深防御；Engine 现已严格绑定）；`questions.answer` 透传由 Engine 严格拒；`engine.Command{ID,SessionID,RunID,Kind,Payload}` 原样；复用 `submitEngineCommand`（仅已缓存失败 `Duplicate && !Accepted && err==nil` 换一次 attempt ID 重试）与 `finishCommand`/`commandFailure`（`!Accepted`→错误，不吞错误/Status/Reason；CommandID 空回退 cmd.ID；失败不改 lastWarning）；`res.Warnings` 仅 accepted 时 `recordWarnings`（空清旧）并映射 `ui.CardCommandResult.Warnings`；不本地改状态/卡/草稿/不读盘/不写 feed；旧 `Submit` 白名单未扩。
- **UI 控制器/交互**：`M3Actions` 增 `SetCardAnswer/SubmitCardAnswer/CardAction/SetConfirmReason/SetReviewedDiff/ConfirmCardAction/CancelCardConfirm`（defaultM3Actions 仅在 c!=nil 接线，不覆盖自定义回调）；`M3View.CardConfirm *CardConfirmView`；controller 持 `cardDrafts map[cardID]map[qid]string`、`pendingConfirm`；`View` 深拷贝 provider 卡后 overlay（controller 草稿优先，无草稿保留 provider 值；confirm 拷贝）；SelectSession 成功/NewSession/成功 OpenWorkspace 清；未知/同 active/失败 OpenWorkspace 不清。`SetCardAnswer` 仅最新卡 pending+CanAnswer+answer 动作+题存在；原文保存、空串可清。`SubmitCardAnswer` 最新 provider + overlay 重查，`ValidateAnswers`（blocking/options），SessionID 取当前活动（card.SessionID 非空须相等）、RunID/RequestID/Digest 非空；payload 仅 `{"requestId":q.RequestID,"digest":q.Digest,"answers":{qid:原文(TrimSpace 非空，不 trim 值)}}`（不含未知键/空值）；actionID：`"wb-card-questions.answer-"+sha256(kind\0RunID\0CardID\0RequestID\0Digest\0canonicalJSON(answers))[:16]`；同答案同 ID/改答案换 ID；成功（`err==nil && (Accepted||Duplicate)`）清该卡草稿/Notice、不本地标 answered、不写 feed/不发旧 Submit；失败保留草稿+真实 Notice；无 sink/不可答/错会话/空绑定不发。`CardAction(cardID,"abandon")`（answer 引导 SubmitCardAnswer）仅最新卡 action 存在 Enabled+未 Abandoned+StepID 可确定（card.StepID 与 Abandon.StepID 都非空须一致）时冻结 `pendingConfirm`（`CardConfirmView{CardID,Action,Label,CommandKind,Title,CandidateSHA,ExpectedDigest,Reason,StepID,MemberID,StepStatus,NeedReason,NeedReviewedDiff,ReviewedDiff,Dangerous}`；Reason="",NeedReason=true,NeedReviewedDiff=false,Dangerous=true），**不发送**；`SetConfirmReason` 原文仅当 pending；`SetReviewedDiff` 仅记录不发送；`CancelCardConfirm` 不发并清；`ConfirmCardAction` 校验 pending 匹配、`CommandKind=="stop.abandon"`、非空 StepID，重读最新 View 校验卡/动作 Enabled/未 Abandoned/会话/RunID 且最新 `m3AbandonActionState` stepID==confirm.StepID（不同→Notice“目标 StepID 已变化…”、false、保留确认、不调 sink）；还校验确认输入未在等待期间变化（原因/取消重校验）；Reason TrimSpace 非空；payload **精确 4 键** `{"confirmed":true,"actor":"local-user","reason":原文,"stepId":确认的StepID}`（不发 ReviewedDiff/At/TombstoneID）；actionID=`"wb-card-abandon-"+sha256(kind\0RunID\0CardID\0StepID\0"confirmed=true"\0"actor=local-user"\0Reason原文)[:16]`（改原因换 ID，不含 ReviewedDiff）；成功清确认、不本地改卡；失败/拒绝保留确认+原因+Notice；成功/失败/渲染/View 都不自动确认。`CardAction` 对 approve/merge/retry/rework/未知（即使 Enabled）→ Notice P4b 未接线，不发送、不建确认。最小 abandon 卡（Abandon 负载 nil）若 Enabled 且 StepID 可定则允许（依赖 Engine claim；真实 Engine 恒有负载）；`Dangerous=false` 的 abandon 仍强制二次确认（更保守）。
- **UI 渲染**：`m3_cards_render.go` 仍头像条后/消息流前；仅 `pending+CanAnswer+answer 动作未禁用` 渲染选项/自由文本+提交按钮；不可答/已回答/过期只读+原因；选项选中来自 `View.DraftAnswers`（trim 口径），自由文本 `TextArea` OnChange→`SetCardAnswer`，信号在 `renderM3Root` 全树复用（按 `cardID\0questionID` / 确认按 `cardID\0action`），`(*m3CardSignals).retain(cards,confirm)` 在 renderM3Cards 开头清理陈旧 key（文本仅保留当前 pending/可答/无 Options 问题；确认原因/复核仅当前 pendingConfirm），controller 草稿/确认仍权威，provider 瞬时错误清信号后下次 View 回填；`m3CardConfirmTargetLines` 展示“目标卡片 + StepID：… · 成员：… · 步骤状态：…”，确认区 Alert+必填 Reason+确认/取消，NeedReviewedDiff 才显示 checkbox（P4b abandon 无）；abandon 仅 Enabled 显示可点危险按钮，disabled 显示原因，Abandoned 无按钮；P4c/P4d/未知动作不渲染不调用 sink；Notice 既有 Alert；legacy 无 provider 行为不变；P4a 保守文案保持。**无自动化控件树/渲染路径测试**（见 §7.4）。

### 7.4 已知限制、剩余 Minor 与待办（非阻塞，下一轮/最终需记录）

**P4a Engine（R-1/R-2）**
1. **R-1（P4c 必读）**：legacy 无分片 `cmdSubmitReview` 失败时会先写 `ApprovedSHA`；rework 后旧失败候选仍可能触发 review/merge 只读卡/旧批准记录。候选失效仅在 rework 已证实写入新 HEAD 的完成节点（WriteUnknown/在飞/queued 无新 HEAD 仍可能暂留旧候选/gate）。**P4c 命令必须按真实 Git HEAD/pending 重验，不可单信 `ApprovedSHA`/`ReviewPassed`**；可在后续 invalidation 清 `!wasPassed` 时的 ApprovedSHA。
2. **R-2 测试缺口**：无效新批次不 supersede 旧 pending 未直接测；questions digest/stepID 篡改未测；Progress missing/rejected/retries 未测；已证实停止不出 abandon 卡/WriteState=written 未测。M-3/M-4 见 §7.3：abandon UnknownScopes 仅来自 StopFacts（P4b claims 额外读 tombstone 判 enabled）；纯内存承诺已收窄。

**P4a UI/workbench（非阻塞 Minor）**
3. UI：`Published=false` 隐藏 MergeCommit 缺反向测试；去重保首张/重开历史 pass+Known=false 测试不足；渲染树无测试（仅 helper/代码审阅）；**卡片 provider 读取错误会盖掉已有 M1 localNotice/feedNotice**（当 notice/feedNotice 为空时）；Review 标签重复（非功能）。workbench 映射：怪卡 session 门禁/保序/部分 true bool/未知 Kind 负载/Digest 独立公式/草稿不变快照/非 question 真实 Engine 端到端缺口；均为非阻塞记录。

**P4b Engine（已记录，不阻塞）**
4. **I4 非事务窗口**：`answers` 先写 feed 后落 state；崩溃/持久化全失败后可能 pending + 已有 answer feed。已缓解：改答案得 `feed-write-conflict` 准确提示+不覆盖，相同答案（同/新 ID）可恢复一次；不自动采用旧答案/不删 feed。**该窗口未彻底消除，写入交接/验收说明。**
5. **M2 canAdmit 屏障未完全复制**：`questionAnswerable` 只纳入成员 `Locked` 与续步 ID 占用；其它成员未证实停止 tombstone/写域/读域冲突仍可能与 `session.continue` 一样在回答接受后让续步留队等待（`questions.go` 注释明示；P4c 写域操作不能假设“已 asking 即能调度”）。`reconcileAnsweredQuestionAnswer` 的 queued-not-in-queue 重新入队保留给异常持久态。
6. **S2 legacy 宽松**：`abandonableStepForStop` 仍允许 `StepInterrupted`；若该 interrupted 步骤原本无 tombstone（如 `DisableAutoResumeQueued=true` 把 queued 转 interrupted），直接 API `stop.abandon` 会 Reserve 新墓碑再置 abandoned，可能为从未运行的步骤留永久屏障。卡片对 interrupted 始终 disabled（仅直接 API 可达）；后续可收紧（无现存 tombstone 且 StartedAt 零时拒绝）。
7. **M4 性能/语义**：`buildCards` 每张 abandon 卡每次 `rebuildProjection` 调 `ScopeManager.Tombstone`（`loadLatestOps` 全量 scope meta 重放，持 `barrier.mu`）；已核实仅 loop goroutine、无竞态/死锁、Close 顺序安全；仅性能/纯内存承诺收窄，未优化。
8. **M5/M6/M7**：`mustLoadAuthorityHandoff` 忽略 WalkDir/ReadFile 错误返回空/部分 map（与既有 resume/retry 同源；handoff 不可读仍会写 feed/建续步）；ledger 丢失对账 `answersEqual` 逐 key 原文，可选答案“缺 key”与“空串值”不等（正常 ledger 不受影响）；缺失绑定/成员锁/续步 ID 冲突仍有 clone/helper 级测试（真实流程写成员/在飞/persist/feed/abandon 已覆盖）。
9. **极小 persistRun 两文件非事务边界**：`persistRun` 先写 `engine-state.json` 后写 `meta.json`；若 meta 写失败而 engine-state 已写 answered+queued → handler 回滚内存，handleCommand 再 persist 也可能在写 engine-state 前失败，磁盘可能保留旧 answered engine-state 而内存 pending；重启按磁盘态自动入队或转 interrupted。既有非事务写盘边界，记录。
10. **测试缝**：`engine.Engine` 新增包内 `persistRunTestHook`（未导出、生产 nil、loop 内读取，经 cmdCh happens-before），用于确定性 persist 失败回归；接受为测试缝。`handoff` 读错不失败、`NeedsHuman` 不阻断回答为有意行为。

**P4b Client（已记录，不阻塞）**
11. **无自动化控件树/渲染测试（重要边界）**：`renderM3Card`/`renderM3QuestionControls`/`renderM3CardConfirm`/`renderM3ChatPanel` 未被自动化测试调用；OnClick/OnChange/Disabled/TextArea-signal 接线只经编译、helper/controller/fake/真实 Engine 间接覆盖。`mygo ui.Current()` 无窗构造会 panic，`mygo/apptest` 需 TestMain harness；本轮未改 TestMain/未引 harness。**不得声称控件树或真窗已验证；`m3.real-window` 仍 BLOCKED**，后续需窗口 harness/授权真窗验收。
12. **确认快照冻结 StepID/Member/StepStatus，但未冻结/比对 RunID**：`CardConfirmAction` 的 RunID/actionID 取最新卡片；不一致 provider 若保持同 CardID/同 StepID 但换 RunID，会按新 RunID 发送。真实 Engine 的卡 ID/StepID 隐含 run，不可达；workbench 只校验 RunID/SessionID 非空/投影 RunID 存在，不校验 SessionID 与 RunID 所属会话一致（Engine 以 RunID 权威；UI 已保证 card.SessionID==active）。非阻塞观察。
13. **P4b 交互边界**：成功后若 provider 未刷新，重复点击需重新填写答案才能重发（同 ID 幂等）；确认失败/stale 保留 `pendingConfirm`（供重试/取消），清除需 Cancel/会话切换/成功；`CommandID` 在 Engine 未回传时回退 `cmd.ID`（不代表已接受/登记）；`DraftAnswers` provider 值被 controller 草稿 overlay 保留（无草稿时保留 provider 值）；`CardAction("answer")` 仅引导 `SubmitCardAnswer`；`ReviewedDiff` P4b abandon 不发送（P4c 用）；`NeedReviewedDiff` 逻辑已预备但 P4b 不显示；无 P4c/P4d 命令或动作接线。

**环境/成果边界**
14. 默认后端仍 LocalEngine；`cmd/coagents -backend engine` 仅 opt-in；`coagents-cli` 未切；写角色仍拒绝；真实模型/窗口/安装未授权，P3e 未做；`m1.real-*`/`m3.real-window` 仍 **BLOCKED**。`go.sum` 既有 tidy 冗余未清；`-race` 不可用。

### 7.5 下一步 P4c/P4d 入口与建议

- **入口文档**：`docs/superpowers/p4-cards-plan.md` §3.4（P4c 切片/验收，190-231）、§3.5（P4d，232-250）、§4.3 的 `package.merge`/`manual.approve`（494-503 附近）与 §4.4（幂等/actionID/崩溃重放，504-529）、§4.5（权限/证据/Actors/危险确认，530-547）、§4.6（loop/锁/阻塞，548-578）、§5.3-5.6（approval/merge/rework UI/确认/workbench 映射，638-732）、§6 测试矩阵（754-780）、§7.1-7.3（风险/开放决定/不做）。行号基于旧快照，以符号/现行代码为准。
- **P4c-1 `package.merge`（真实 Git）**：
  - 新增 `CmdPackageMerge="package.merge"` 与新 payload（`RunID,PackageID,CandidateSHA,ExpectedDigest,Confirmed,Actor,Reason`）；`work=manual`、`Confirmed=true`、Actor 非空；精确匹配 durable pending（`PendingCandidateSHA/PendingDigest`、审计文件/`ReviewCandidateSHA`）与当前真实 HEAD/候选；**不得只信 `ApprovedSHA`/`ReviewPassed`，必须重验 Git 祖先/HEAD/写域闭合/unknown scopes/stop facts**（R-1/M3）；`work=auto` 拒绝人工合并/人工放行；旧 `package.publish` 不改语义。
  - 合并只做一次：复用 `PublicationManager`/`PendingCandidate`/`admitPublishScope`/`completeAutoMerge` helpers 或等价真实合并；冲突/越界/未决写域/证据不足 → `Accepted=false, Status:"needs-human"`、标 pkg/run needs-human 并保留现场（不发布不释放）；成功 → pkg PkgPublished+MergeCommit、释放写域/依赖包放行、事件/feed、幂等重复同 ID `Duplicate=true`；合并已生但状态落盘失败 → 返回 error 且可对账、绝不重复 merge；重启可凭 durable pending 合并（Gate.Known 无关）；在 loop 同步或后台 worker 的取舍按计划 §4.6 记录（P4c 不要用 goroutine 绕过 loop 调 ManualActions）。
  - 卡片 claims：`approval`/`merge` 由 P4a 只读占位升级为真实 pending/可合并/禁用原因/已发布只读；`work=manual` gate pass 后要登记 durable pending；`work=auto` 不出现人工 merge/approve 可点；`Gate.Known=false` 时不假称可合并/收齐；`merge` 确认要求精确 SHA/digest + Confirmed（+Reason/Actor？按计划）。
- **P4c-2 `manual.approve`（人工复核接管）**：只允许 `work=manual`；禁止已 PkgPublished；`CandidateSHA==pkg.ReviewCandidateSHA`（精确）、`ReviewPassed==false`、已知 gate 非 blocked 且 `LastIssues` 无 blocker/fail（人工不覆盖 blocker）；要求 `ReviewedDiff=true && Confirmed=true && Reason/Actor 非空`；登记 `ManualOnly` pending（`PendingManualOnly=true`/`CountedAsAutoPass=false`）与审计 `manual-review-evidence` 事件，不写进 ReviewGate 自动通过统计、不合并；合并仍由 `package.merge` 确认。重启可凭 durable pending 合并。
- **P4c 三端接入**：Engine dispatch/claims + workbench `SubmitCardCommand` 白名单新增 `package.merge`/`manual.approve`（不再全部 `ErrCommandNotWired`；仍保留 P4b 严格必填/投影校验/串行/错误语义；不要把 `manual.approve`/`merge` 接旧 `Submit` 或 M3 详情动作）；UI `M3Actions`/controller 新动作与确认（`CardConfirmView` 已有 `NeedReviewedDiff/ReviewedDiff`；`SetReviewedDiff` 已存在；需冻结目标 card/SHA/digest/package/run 并展示；确认 payload 精确字段；P4b abandon 语义不能回退）；mygo 仅对 Enabled 的 approve/merge 渲染/确认；P4c 之外未知动作继续不渲染不执行；`Dangerous`、`work=auto`、Gate.Known=false、pending 过期等禁用原因要真实。为 P4c 重建/复用 P4a 的 review/gate/approval/merge 卡与测试；补真实 Git/冲突/重启/幂等/失败无副作用/actor/确认目标变化回归。UI 无渲染树自动化的已知边界需如实说明。
- **P4d**：`rework.retry`（`RetryableRework && PendingRework==nil`，复用 `cmdRetryRework`，workbench 白名单/UI 新动作，非危险）与 `manual.rework`（精确候选/Confirmed/Reason/Actor；先取消在飞写者并收齐 StopFacts 才能 resume，不耗自动轮；已发布拒绝；Abandoned/Unknown 不可 resume；与 P3 的 StopFacts/ScopeManager 状态机对接）；不把 M3 详情 retry/rework 与 package 人工打回混用。
- **验证/纪律**：新切片每个按 AGENTS 自审→独立审核→修复复审→主控精确 add/commit/push；测试用真实 store/git/脚本 Runner，不调真模型/不开真窗；不伪造真门 PASS。保留 P4a/P4b 既有测试与保守文案；大改前跑 `go vet ./...`、`go build ./...` 并补 Round 8 未跑的全仓/交叉/acceptance。真实认证/窗口/安装仍 BLOCKED（未授权）；不要切默认后端。
