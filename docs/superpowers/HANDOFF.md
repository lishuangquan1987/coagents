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

## 2. 工作树中未提交的文件（明天直接接着改）

### 2.1 Task 11 Engine 核心（文件已落盘，正在修审核问题，3 个测试暂时 FAIL）

文件：`internal/engine/state.go`、`engine.go`、`commands.go`、`scheduler.go`、`delivery.go`、`engine_test.go`、`delivery_test.go`。

- **20 个计划具名测试原先已全部 PASS**；刚才 Task 11 按独立审核修复了 C1–C5 和 I1–I8（大部分已落盘：重启从 `LoadSessionSnapshot` 恢复规则并核对 digest、`RolePrompt`/`RoleOwns`/`Approval` 透传给 `AgentRunner`、删 ReadOnly Unknown 豁免与 `ReadKeys.Complete=false` 互斥、跨 run 同成员互斥、`e.vers`/`st.Version` 递增、账本顺序与错误返回、queued 重启重建队列、成员停证解锁、冷启动原 session/版本严格校验、缺 manifest Unknown 写集、取消错误不吞、死代码清理、`isWorkManual` 辅助函数用 `ParseFrozenMerge`）。
- **修复后还没调稳的 3 个测试失败**：
  1. `TestOneWriterPerDomainAndMemberParallelAcrossMembers`（WP-A 与 WP-B 超时未并发）——大概率是新增「跨 run 同 repo 写域互斥 / 双源 tombstone 检查 / 同 worktree 或 Identity 互斥」误判了测试夹具（测试里两个包是否共享默认 worktree 或 Identity 用了同一 cwd），请对照 `scheduler.go` `canAdmit` 排查。
  2. `TestColdStartOnlyExplicitExpiredSameFrozenContext`（未产生 ColdStarted 步骤）——刚收紧的 `canColdStart` 要求 `Origin=="resume"` 或 `PriorSessionID != ""`，检查测试触发的 initial/resume 步骤满足哪个条件，核对实现与计划「原 `req.SessionID` 非空」哪个准确（若测试场景是 resume 但 `Origin` 字段名不匹配，放宽或对齐条件）。
  3. `TestCancelDoesNotAutoRestartStep`（等待 s2 完成超时）——检查成员锁 `mb.Locked` 在取消后阻止了 s2，或取消步骤 tombstone 残留 `Cancelling` 被 `canAdmit` 拦截未闭合。
- **审核员还提了两点未写完**：
  - 尚未写 `TestEngineHardening...` 回归测试固化 C1–C5/I1–I7 的防回归断言。
  - `applyValidatedReview` 目前统一保守停在 `PkgPassed`（`isWorkManual` 已定义但未真正接 `PublicationManager` 自动合并）。建议后续把 `work=auto` 接上 `NewPublicationManager(...).AutoMergeWork`（需同时传 Gate/范围/StopFacts），manual 保持登记候选等确认。
  - I4 收紧了 `WriteState == WriteUnknown` 时不盲目 `confirmReworkConsumed`（标 NeedsHuman），确认现有 20 条测试里 runner 返回是否需补 `WriteState: WriteWritten`。

### 2.2 Task 13 合并与人工动作（已修复并独立复核通过，但尚未 commit）

文件：`internal/engine/publication.go`、`manual.go`、`publication_test.go`、`manual_test.go`。

- **独立审核已复核通过**（8 条具名 + `TestMergeConfigParsingAndPriority`/`TestMainMergeAuditIdempotencyAndPrechecks`/`TestWorkManualPendingRequiresGateOrManualEvidence` 全 PASS，刚才整包跑它们也全过）。
- **未提交原因**：`manual.go`/`publication.go` 依赖 Task 11 的 `state.go`/`engine.go` 类型，为保证「每个 commit 单独 checkout 都能编译」，必须**在 Task 11 那 3 个测试修好提交之后，紧接着提交 Task 13 这 4 个文件**。

### 2.3 Task 14 会话冻结与恢复（只修了一半审核问题，当前 13 条具名测试在上一轮整包中全 PASS，但未做整包全量验证之外的复核）

文件：`internal/engine/session.go`、`recovery.go`、`session_test.go`、`recovery_test.go`。

- **本轮审核发现的 8 个 Important（全部经 overlay 实测复现）及当前修复进度**：
  - **I-6 `ValidateSessionEntryBinding`**：已在 `session.go` 修完（新增 `validateRoleBindingStructure`、`sandboxRank` 层级比较拒绝放宽权限、Driver 一致、Caps.Sandbox/ModelOverride、角色 `Model.Mode=pick` 一致）。
  - **I-7 `Continue` actionID 幂等与 `StartSession` 空 Bindings panic**：已在 `session.go` 修完（`ActionIDToRun`/`ActionIDDigest` 持久化索引，同 actionID 同输入返回原 run，不同输入报错不建新 run；空 Bindings 报错；`instances` 空时仍做结构校验；`FinishRun` 改用 `st.CreateRun` 避免无锁直写 meta.json）。
  - **I-8 `AdmitWrite` 硬编码 sandbox 与 worktree 占用**：已在 `session.go` 修完（`frozenSandboxForWrite` 取会话真实冻结 Sandbox + `worktreesBoundToRun` 查其它活跃 run worktree 占用）。
  - **尚未修的 5 项（都在 `recovery.go` 和测试里）**：
    1. **I-1 `Reconcile` 补记 `TxDone`**（`recovery.go` 约 281–294、400–411）：仍信任调用方 `ObservedDone`/`EventWritten` 且用 `strings.Contains` 匹配 actionID（`"m1"` 会误中 `"m10"`），可把伪造 `Result` 写成 done。要改成：从 `st.ReadEvents` 里找 `Data` JSON 精确 `actionId ==` 的结果事件，结果字节用落盘事件里的 result，校验 `ResultDigest`；事件不存在拒绝补 done；测试补连续两次 `Reconcile` 幂等断言。
    2. **I-2 `git.merge` 对账后 intent 永停 `effect_unknown`**（`recovery.go` 约 259–276）：`verifiedMergeByGit` 通过后只补 `reconcile.merge` 审计事件，没把 intent 写成 `TxDone` 也没清 `meta.NeedsHuman`，导致重启后仍报 NeedsHuman 且返回 `State:"effect_unknown"`。另外 `verifiedMergeByGit` 只比 `HEAD == MergeCommitOID`（后续有新 commit 会误判），应改为核验对象存在 + `merge-base --is-ancestor` 祖先判断。注意：`store.Execute` 回调签名是 `func(ctx) ([]byte, error)`，store 未提供直接改 intent state 的公开 API，需要按 `internal/store/tx.go` 的格式向 `intents.jsonl` 追加一条 `seq` 递增的 `TxDone` 记录并正确落盘/读盘验证（先读 `internal/store/tx.go` 确认 store 的日志格式，不要写坏 journal），或通过 `st.Execute` 的合法路径完成。
    3. **I-3 `RecoverLocation` 备份 map 混入 `"files/..."` 键与 `Files:nil`**（`recovery.go` 约 686–770）：`store.ReadRecoveryBackup` 返回 map 同一文件有 `files/src/wip.go` 和 `src/wip.go` 两个键，现在遍历 map 会在新目录多写一份 `files/src/wip.go`，且传给 `ApplyRecoveryLocationRequest` 的 `Files` 硬编码 `nil` 导致独立备份文件不进 `BackupManifest` SHA 核验。改为遍历 `bk.Manifest.Files` 取 `strings.TrimPrefix(fe.Path, "files/")` 并把恢复的相对路径传进 `Files`（先读 `internal/store/recovery.go` 的 `verifyAndPersistLocation` 看 store 怎么读 `req.Files` 和 origin/snapshot，保证 origin 不可读也能正确纳入 manifest）。
    4. **I-4 `RecoverLocation` 顺序颠倒**（约 738–773）：现在是「写新目录文件 → 写 `recovery.location-verified` 审计事件 → 调 `st.ApplyRecoveryLocationRequest`」。store 校验失败时新目录已被污染且留下了假的成功审计！必须改为：先在写回前核对一致性与 git OID，调 `st.ApplyRecoveryLocationRequest` **成功后**再追加 `recovery.location-verified` 事件；若写回文件后 store 失败，回滚本次新建的文件（原本存在的文件不动）；快照损坏（`LoadSessionSnapshot` 报错）但 origin 目录可读时，不要盲信 origin 当前文件是「原未提交文件」。
    5. **I-5 `EvaluateColdStart` 只看无人写的 `step-entries.json`**（`recovery.go` 约 572–605）：真实步骤 Entry/EntryVersion 在 `engine-state.json` 的 `Steps[stepID].Entry/EntryVersion` 和快照 `Bindings` 里，现在 `StepID==""` 或没有 `step-entries.json` 就跳过核对，导致跨驱动（dsh→claude）/跨版本也能冷启动！改为按 `engine-state.json` → `LoadSessionSnapshot`/`meta` 顺序取权威 Entry/EntryVersion 严格比较（请求传空也不许绕过非空冻结值），找不到记录保守拒绝，并在提议里带上权威 handoff。
  - **Minor 未修**：`MutateFrozenSession` 测试断言补 `errors.Is(mutErr, ErrFrozenLocked)` 且 `DefaultRole=="analyst"`；`ChooseStepRecovery` 对已取消步骤在 `caps.Resume=true` 且用户显式选 `resume` 时允许（`AutoRestart=false`）；`ScanRecovery` 的 `InterruptedRuns` 只统计本次新标 interrupted 的 run 数。
  - 修完后必须让原审核员 `review-task14-impl` 或新审核员复核（按 AGENTS 规则）。

### 2.4 M3 UI 集成（本地实现已完成且测试全绿，**尚未独立审核，未 commit**）

文件：`internal/ui/m3.go`、`m3_test.go`（新增）；`internal/ui/mygo.go`（纯追加 509 行 M3 渲染函数，M1 代码 0 删除）；`internal/ui/engine_bridge.go`（纯追加 `LocalEngine.M3SessionDetail` 方法）；`cmd/coagents/main.go`（默认启动 M3 `RunM3DesktopApp`，`-m1` flag 切回 M1）。

- 4 个测试全 PASS：`TestM3ChatViewRendersFullLeadAndSummaryBubbles`、`TestM3AvatarAndBubbleClickOpenMemberScopedDetail`、`TestM3ActionButtonsBindFrozenAndStopEvidence`、`TestM3WindowWidthSwitchesDrawerAndFullPage`。
- `go test ./internal/ui ./cmd/coagents ./cmd/coagents-cli` 全 PASS；三平台 `CGO_ENABLED=0 go build ./cmd/coagents` 全 exit 0。
- **M3 已知缺口**：
  - M3 详情面板按钮（复制 prompt / 取消 / 重试 / 打回）目前在 `defaultM3Actions` 里的 `DetailAction`/`RunAction` 只是占位入口，尚未对接真实 Engine `Submit` 命令与 `CopyPrompt`（取消可以调 `LocalEngine` 的 cancel，重试/打回应对接 Engine 命令）。接手时建议把这 4 个按钮接上真实动作（或如实禁用并显示原因），然后送独立审核再提交（提交文件：`internal/ui/m3.go`、`m3_test.go`、`mygo.go`、`engine_bridge.go`、`cmd/coagents/main.go`，提交后更新 `docs/acceptance/m3.md`）。
  - `mygo-antdesign` 组件核查：使用的是 `ant.Title`、`ant.Paragraph`（rc 版无 `ant.Text`，对应文本是 `ant.Paragraph`+`ant.TextSecondary()` 等 option）、`ant.Card`、`ant.Alert`（AlertType 参数类型是 `ant.Status`）、`ant.Tag`、`ant.Avatar`、`ant.Select`、`ant.TextInput`、`ant.TextArea`，mygo 滚动容器叫 `ui.ScrollView()`。未发现已确认组件 bug，无需提 issue（若后续真窗发现组件问题，按 AGENTS.md 规则去 GitHub `lishuangquan1987/mygo-antdesign` 提 issue，不自己改样式绕过）。

---

## 3. 明天建议的接续顺序

1. 先跑 `go vet ./internal/engine ./internal/ui` 确认现场未被外部改动。
2. **修 Task 11 那 3 个失败测试**（见 2.1）并补 `TestEngineHardening*` 回归测试 → `go test ./internal/engine -count=1 -timeout 240s` 全包 0 失败 → 送一个无上下文审核员对 Task 11 修复复核 → 提交推送（文件：`state.go, engine.go, commands.go, scheduler.go, delivery.go, engine_test.go, delivery_test.go`）。提交信息建议 `feat: implement engine scheduling, rounds, and handoff boundaries`。
3. **提交已通过复核的 Task 13 那 4 个文件**（此时 HEAD 含 Task 11 能独立编译）→ 推送。提交信息 `feat: add frozen merge publication and manual action paths`。
4. **修 Task 14 剩余 I-1/I-2/I-3/I-4/I-5 与 Minor** → 跑 7+6 条正则与全包测试 → 送独立复核 → 提交 `session.go, recovery.go, session_test.go, recovery_test.go` 并推送（`feat: freeze work sessions and reconcile recovery locations`）。
5. **M3 UI 详情按钮接真实 Engine 动作 + 独立审核 + 提交推送** → 更新 `docs/acceptance/m3.md`。
6. **最终整体验证与产品门诚实检查**：
   - `go test ./... -count=1`（Windows 本机全量；worktree 包约 70s，engine 包约 85s，总超时建议 >=300s）；`go vet ./...`；`CGO_ENABLED=0` 三端交叉 `go build ./cmd/coagents ./cmd/coagents-cli`（`-o` 到 `$env:TEMP` 并清理）。
   - 带 `-tags=coagents_acceptance` 在 windows/darwin/linux 三平台跑 `go vet -tags=coagents_acceptance ./internal/acceptance ./scripts/acceptance-check`（当前已实测三端通过）。验收 tag 文件已就位：
     - `internal/acceptance/real_entry_{windows,darwin,linux}_test.go`：`TestAcceptanceM1RealEntry`（子 case `dsh`/`claude`/`codex`/`reasonix`/`window`/`install`）
     - `internal/acceptance/desktop_{windows,darwin,linux}_test.go`：`runAuthorized*` helper 与 `TestAcceptanceM3ActualWindow`（无授权采集器时 skip，台账拒 skip）
   - 运行 `go run ./scripts/acceptance-check -stage m1 -os windows`、`m3 -os windows` 确认如实非零 `BLOCKED`，核对 `docs/acceptance/{m1,m2,m3}.md` 无预填 PASS。
7. **产品门 BLOCKED 的真实原因（不可伪造）**：
   - 用户未授权真实模型调用、未授权开真桌面窗口、未授权联网安装第三方桥接。
   - 本机 PATH 只有 `dsh`（`0.3.0-rc.4`，且未跑过真实模型校准证书，状态为 `pending-driver`），`claude`/`codex`/`reasonix` 不在 PATH。
   - 因此 `m1.real-entry`、`m1.real-window`（真窗采集）、`m1.real-install`（受管安装真验通）与 `m3.real-window` 四个产品门**客观保持 BLOCKED**，只有拿到用户显式授权与对应真实环境后才能运行 `-capture` 入口采集真实证据。本地所有代码与单测/E2E 绿只能证明 `local` 层证据。

---

## 4. AGENTS.md 关键约束提醒（防遗忘）

- 每个小功能完成后：自审 → 派无上下文子智能体独立审核 → 修复复审通过 → `git add <具体文件>` 提交并尝试 `git push`（子代理一律不碰 git add/commit/push，由主控统一做，避免 `.git/index.lock` 冲突和混入用户未提交文档）。
- 简单直白不过度防御；导出符号中文 doc comment；错误用 `%w` 包装；`CGO_ENABLED=0` 纯 Go（故本机 `-race` 不可用，不要声称跑过 race 检测）。
