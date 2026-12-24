# Coagents 实现计划交接进度说明（2026-12-23 暂停时快照）

> 用户于 2026-12-23 23:22 要求暂停开发，明天交给其他智能体继续。
> 本文档只记录当前真实代码/测试/审核状态与接手步骤。**不要重新推翻已完成模块，先读本文件与现行计划 `docs/superpowers/plans/2026-12-23-implementation.md` 继续。**

---

## 0. 立即读这份「先做什么」

1. 当前工作分支 `feat/coagents-plan`，远端 `origin/feat/coagents-plan` 已同步到 `98f0b45`。
2. **工作树里有大量已落盘但未提交的 Engine 核心文件（Task 11/13/14）和 M3 UI 文件**（`internal/engine/*.go` 未跟踪文件 + `internal/ui/m3.go` 等），它们**没有被删除或回滚**，是明天继续开发的直接现场。所有子代理均已停止，没有后台代理在写文件。
3. **当前编译状态**：`go vet ./internal/engine ./internal/ui` **已通过（exit 0）**，整包可以编译。
4. **当前测试基线**（刚实跑 `go test ./internal/engine -count=1`）：
   - 全包 100+ 测试中**仅剩 3 个失败**：
     - `TestOneWriterPerDomainAndMemberParallelAcrossMembers`：`engine_test.go:408: 等待超时（2s）: WP-A 与 WP-B 并发启动`
     - `TestColdStartOnlyExplicitExpiredSameFrozenContext`：`engine_test.go:1198: 等待超时（3s）: session-expired 后产生 ColdStarted 步骤`
     - `TestCancelDoesNotAutoRestartStep`：`engine_test.go:1346: 等待超时（2s）: s2 完成`
   - 其余测试全部 PASS（含 Task 13 的 8 条具名+3 条新增边界测试、Task 14 的 13 条具名测试、Task 12 的 9+3 条、Task 16/17 已提交、M2 E2E 2 条已提交）。
   - UI 全量与 CLI 全量测试此前已实跑全绿：`go test ./internal/ui ./cmd/coagents ./cmd/coagents-cli` 全部 PASS（含 M3 新增 4 条测试）。非 engine 的其它包（agent/acp/calibration/discovery/dsh/proc、store、roles、verdict、driverinstall、acceptance）全部 PASS。

5. **环境命令前缀（PowerShell 每次必设）**：
   ```powershell
   $env:GOTOOLCHAIN='local'; $env:CGO_ENABLED='0'; $env:GOPROXY='off'
   ```
   - GitHub `git push` 间歇网络失败但经常能通，用 `cmd /c "git push origin feat/coagents-plan" 2>&1 | Out-String` 拿干净结果（PowerShell 会把 stderr 进度显示成 RemoteException）。
   - 不要用 `git add -A`！工作区混有**用户原有的未提交文档改动**，不要提交它们：
     - `M README.md`、`M AGENTS.md`（含用户改的 Go 1.27.3、审核流程，以及 mygo-antdesign 提 issue 规则和提交推送规则——保留别回滚，但不要代为 commit，除非用户明确同意）
     - `D docs/superpowers/specs/2026-12-23-agent-discovery-design.md`
     - `docs/design.md`（混有用户原有改动和 lead 在 §20 追加的接口校准小节，暂不提交）
     - `docs/superpowers/plans/`（未跟踪计划目录）

---

## 1. 已提交并推送（origin/feat/coagents-plan 已同步）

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

### 2.1.1 当前验证基线（2026-12-24 晚实跑，HEAD=d698900）

- `go test ./internal/engine -count=1 -timeout 1800s`（单独全包）：**PASS**（559.6s；含新增 `TestAutoMerge*` 约 30 条真实 Git/worktree 用例、`TestM2*`、`TestEngineHardening*` 等）。
- 非 engine 全包 `go test <go list ./... 去掉 engine> -count=1 -timeout 900s`：**全 PASS**（worktree 163.3s、ui 41.4s、dsh 40.3s、store 37.0s、acp 26.4s、cli 19.9s、其余小包全过）。
- `go test ./... -count=1`（默认并行）：engine 827s 时出现 2 条并发负载瞬态失败——`TestAutoMergeWithoutReviewGateStaysPassedWithReason` 等 10s `waitCond` 超时、`TestReopenAfterCrashDoesNotReplayToolOrDuplicateMerge` 的 `git add` 启动失败；两条单独复跑均 PASS，随后 engine 单独全包 PASS。
- `go test -p 1 ./... -count=1`（串行包）：除 worktree `TestCrashAfterMergeBeforeJournalReconcilesByOIDs` 一次「done 记录与实际 merge parents/tree 不符」外全 PASS；该测试单独 `-count=3` 全 PASS（且同一轮非 engine 全包中 worktree 包 PASS）。均属 HANDOFF 已登记的 Windows 高负载 Git/子进程抖动，未改 worktree 代码。
- `go vet ./...`：0 错误（含 windows/darwin/linux `-tags=coagents_acceptance` 对 `./internal/acceptance ./scripts/acceptance-check` 的交叉 vet 全部通过）。
- `CGO_ENABLED=0` 三端交叉 `go build ./cmd/coagents ./cmd/coagents-cli`（windows/darwin/linux）全部 exit 0。
- `go run ./scripts/acceptance-check -stage m1|m2|m3 -os windows`：三阶段均如实非零退出 `BLOCKED`（m1 exit1、m2 exit2、m3 exit1）；`docs/acceptance/{m1,m2,m3}.md` 无预填 PASS，未预填产品门证据。

### 2.2 已知限制与语义说明（I4 已接线，见 2.1 追加提交）

- **真实驱动逐工具 `ScopeManager.Admit` 已接线（原 I4 缺口已闭合）**：`internal/agent/gate.go` 定义驱动侧窄契约（依赖方向：agent 不 import engine）；engine 侧 `NewScopeAdmitGate(sm)` 适配；`AgentRunner.Gate` 未配置即拒绝启动（fail-closed）；acp 宿主对 fs/read、fs/write、terminal/create 在实际执行前过门，拒绝返回结构化 HostError(-32000 scope-blocked) 并汇总整轮失败；dsh `RunWithFacts` 在探测/启动进程前第一道屏障；engine 步骤持有预留时 launchStep 写 `StepSpec.RepoIdentity` 并注入 Request。写者 outbox 白名单（`.coagents/outbox/<member>/<file>`）已并入写域预留（`outboxDomainKeys`）。read-only 角色（reviewer）经宿主写自己 outbox 交付物是经审核接受的最小语义扩展：仅当 IntentID 关联预留、写键全部落在该成员 outbox 且逐键被预留覆盖时放行（`scope.go` read-only 分支），其余只读写仍 Denied。
- **M1 路径无写者互斥（已知限制）**：M1 直跑轮次无步骤生命周期、不产生 Reserve，`<GlobalDir>/scope-barriers` 恒为空；同仓并发 M1 writer 轮互不阻断。跨会话互斥待会话存储收敛到同一 scope 根后生效。
- **M1 ACP 驱动 HostPolicy 能力全关（已知限制）**：`ui/engine_bridge.go` 的 M1 直跑对 ACP 传零值 Config，宿主 fs/terminal 均不可用，逐工具门在该路径实际不触发；逐工具门真正生效于 engine/M2 装配（`AgentRunner.Gate`）。
- **terminal/create 与 session/request_permission**：terminal 非 mature profile 声明域 Unknown，真实门下必然阻断（诚实语义，非有屏障才拒）；request_permission 声明为完整空域（权限协商无共享副作用），单独拒绝不升级整轮失败。
- **M3 桌面仍是 `LocalEngine`（M1 单主对话适配层）之上的群聊/详情投影，未把 `internal/engine.Engine`（M2/M3 多角色调度、ReviewGate、自动合并、持久化 feed/detail）接入桌面/CLI 运行路径**：`engine.Engine` 目前只在包内测试与库 API 层被真实驱动（含真实 Git/worktree/状态存储）；桌面 `cmd/coagents` 与 `coagents-cli run` 通过 `ui.NewLocalEngine` 走 M1 单轮流。`M3StepActionEngine`（真实 step 重试/打回）当前没有生产引擎实现，M3 详情里 retry/rework 恒 disabled 并有原因；运行页 retry/rework 同样无能力契约恒 disabled。`M3Controller.Cancel/RunAction` 只会经 `LocalEngine` 取消单 run。若要实现「M3 桌面图形化驱动真实多角色引擎」，需要新增 Engine↔UI 适配（投影、命令、角色模板/发现、真实 Runner 装配），属后续开发缺口。
- **LocalEngine 不持久化完整 run 历史**：只把 prompt 原文归档到 `<GlobalDir>/runs/<runID>/prompt.txt`；事件/feed/run 终态仅在内存投影中，重启后不恢复历史群聊/详情（引擎层 `DetailReader`/`feed.go` 的持久化重开测试已通过，但桌面适配层未接）。复制 prompt 依赖归档文件当前字节（无摘要防篡改 sidecar）；系统剪贴板按平台文本约定，Windows `CF_UNICODETEXT` 可能把行尾规范为 CRLF（归档/驱动输入仍是原字节），普通测试只验证注入 writer 的入参。
- **自动合并的已知边界**：未配置 `ReviewShards` 的包（旧单审路径）`work=auto` 不自动合并，保守停 `PkgPassed` 并写明原因；`ReviewGate` 已收分片只存内存，崩溃/重启后需重放分片重新收齐（配置随 `PackageState.ReviewShards` 持久化）；`ClosedWriteIntents/ClosedWriteKeys` 是 `PublicationRequest` 的信任请求字段，直接调用 `PublicationManager` 的第三方可自报（Engine 路径内由本包已完成写者推导，不受影响）；自动合并在 Engine 串行 loop 内同步执行（60s 有界 context，期间阻塞 loop，已知取舍）；`IsMergedInto` 查询失败按未合入处理、`AllowReassign` 下非只读成员提交分片可造成阻断/消耗轮次（只在 GateApproved 阶段复核身份）；`worktree.AuditDiff` 等 worktree 包只读 git 调用无 R6016 重试（仅 engine 侧只读查询加有限重试）。
- **其他 M3 已知小限**：桌面底栏取消优先走 `RunAction`，自定义 `M3Actions.Cancel` 会被默认 `RunAction` 覆盖（生产路径不传自定义）；复制成功提示仍写「prompt 原文（N 字节）」但平台剪贴板可能规范行尾；`HandleNavAction(open-detail)` 公开入口未重新解析 live（仓内无调用方）；`M3Controller.Cancel` 旧 M1 页面按钮未按 running 禁用（`Controller.Cancel` 会拒绝并显示 Notice）。

### 2.3 环境注意事项（本机实测）

- Windows 桌面负载高时，全量 `go test ./internal/engine` 偶发单个测试因 2s `waitCond` 超时或外部 git.exe 报 `Access is denied` / `runtime error R6016 not enough space for thread data` 失败；涉事测试单独复跑（含 `-count=3`）均通过，同一代码树多次全量绿。遇到这种情况先单独复跑定位，再择机重跑全量，不要据此回滚代码。

---

## 3. 接续顺序（2026-12-24 更新）

1. 先跑 `go vet ./...` 确认现场未被外部改动（当前 0 错误）。
2. **下一阶段开发缺口（按优先级）**：
   - 把 `internal/engine.Engine` 真正接入桌面/CLI（或至少提供可注入的 `M1Engine`/M3 视图适配）：目前桌面是 LocalEngine 单主对话，真实多角色调度/ReviewGate/自动合并仅在引擎 API/测试中运行。需要投影适配（会话/run/step/feed/detail）、命令映射（StartSession/Continue/SubmitPackages/CmdSubmitReview/publish/manual 等）、真实 Runner（AgentRunner+AdmitGate）与发现/角色配置装配，并保留现有 UI 测试。
   - LocalEngine 若继续作为桌面后端：持久化 run 事件/feed/终态并启动恢复（对齐 Task 17「重开读持久文件、无模型调用」）；以及把 prompt 归档加摘要校验。
   - 若计划验收要求 M3 群聊中每一步都由真实 Engine 驱动，需补 UI 端集成测试（当前 M2 E2E 仅引擎层）。
3. **最终整体验证与产品门诚实检查**：
   - `go test ./... -count=1`（Windows 本机全量；worktree 包约 70s，engine 包约 85s，总超时建议 >=300s）；`go vet ./...`；`CGO_ENABLED=0` 三端交叉 `go build ./cmd/coagents ./cmd/coagents-cli`（`-o` 到 `$env:TEMP` 并清理）。
   - 带 `-tags=coagents_acceptance` 在 windows/darwin/linux 三平台跑 `go vet -tags=coagents_acceptance ./internal/acceptance ./scripts/acceptance-check`（当前已实测三端通过）。验收 tag 文件已就位：
     - `internal/acceptance/real_entry_{windows,darwin,linux}_test.go`：`TestAcceptanceM1RealEntry`（子 case `dsh`/`claude`/`codex`/`reasonix`/`window`/`install`）
     - `internal/acceptance/desktop_{windows,darwin,linux}_test.go`：`runAuthorized*` helper 与 `TestAcceptanceM3ActualWindow`（无授权采集器时 skip，台账拒 skip）
   - 运行 `go run ./scripts/acceptance-check -stage m1 -os windows`、`m3 -os windows` 确认如实非零 `BLOCKED`，核对 `docs/acceptance/{m1,m2,m3}.md` 无预填 PASS。
4. **产品门 BLOCKED 的真实原因（不可伪造）**：
   - 用户未授权真实模型调用、未授权开真桌面窗口、未授权联网安装第三方桥接。
   - 本机 PATH 只有 `dsh`（`0.3.0-rc.4`，且未跑过真实模型校准证书，状态为 `pending-driver`），`claude`/`codex`/`reasonix` 不在 PATH。
   - 因此 `m1.real-entry`、`m1.real-window`（真窗采集）、`m1.real-install`（受管安装真验通）与 `m3.real-window` 四个产品门**客观保持 BLOCKED**，只有拿到用户显式授权与对应真实环境后才能运行 `-capture` 入口采集真实证据。本地所有代码与单测/E2E 绿只能证明 `local` 层证据。

---

## 4. AGENTS.md 关键约束提醒（防遗忘）

- 每个小功能完成后：自审 → 派无上下文子智能体独立审核 → 修复复审通过 → `git add <具体文件>` 提交并尝试 `git push`（子代理一律不碰 git add/commit/push，由主控统一做，避免 `.git/index.lock` 冲突和混入用户未提交文档）。
- 简单直白不过度防御；导出符号中文 doc comment；错误用 `%w` 包装；`CGO_ENABLED=0` 纯 Go（故本机 `-race` 不可用，不要声称跑过 race 检测）。
