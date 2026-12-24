# P4 卡片与人工动作：最小可执行方案

> 只读架构研究产出，不改现有代码/文档。基线：`feat/coagents-plan` HEAD `178a390`
> (2026-12-25 07:20 CST)；工作树含 P2 未提交改动（`internal/engine/commands.go`、
> `internal/workbench/{backend.go,control.go}` 等）。文中行号是该快照的工作树行号；
> P2 仍在并发修改 `commands.go`/`workbench/`，引用位置以「符号名 + 行号」为准，符号名优先。
> 唯一新增文件：`docs/superpowers/p4-cards-plan.md`。

## 1. 结论摘要

1. **现有「人工动作」只有零件、没有生产入口**：`ManualActions.ManualApprove/ManualRework/AbandonWait`
   仅被测试调用；`QuestionAnswerPayload/ValidateQuestionAnswers` 只有定义，没有
   `questions.answer` 命令；`ReviewGate` 只驱动自动审阅，没有任何 claims/进度投影；
   `cmdPublishPackage` 只翻转状态、不做 Git 合并。
2. **不要直接改 `package.publish` 的语义**：既有测试依赖它是「状态确认」；新增真实人工合并走
   **`package.merge`**，新增人工复核走 **`manual.approve`**，人工打回走 **`manual.rework`**，
   问题回答走 **`questions.answer`**。`package.publish` 保留旧语义，但 P4 UI 不映射它。
3. **不要把 `ManualActions` 直接塞进 Engine 命令 handler 作为生产实现**：它的入参（BaseOID/Owns/
   Gate/MissionDir/InFlightIntentIDs…）由调用方自报、只改外部 Git/Scope/审计文件、不更新
   `PackageState`；`ManualRework` 只改 ScopeManager 取消意图而不取消 Engine 的 Runner attempt。
   应实现 **Engine 原生命令**（同一 loop 内派生权威上下文、复用 `PublicationManager`/Scope 工具、
   命令内落盘 Engine 状态）；`ManualActions` 保留为库 API/测试对照，不退化成第二条状态机。
4. **卡片采用独立只读读取模型（Engine `Projection.Cards` → workbench `M3CardsProvider` → UI
   `M3View.Cards`）**，不从 feed 文本反推，不把 `feed.jsonl` 当可变卡片状态。`store.FeedMessage.CardRef`
   目前没有写入端、`Feed.Read` 也不读它；P4 不半接线 CardRef。
   feed 仍负责群聊叙事；卡片负责当前可操作事实与 claims；回答另写一条 `KindAnswer` 用户消息。
5. **卡片种类收敛为 5 种**：`question`（问题）、`review`（审阅结论，只读）、`approval`（待人工复核放行）、
   `merge`（待用户确认的真实合并）、`abandon`（等待停止证据/放弃等待）。同一 package 同一时刻
   只有一个「可操作决策卡」（`approval` 或 `merge`，互斥），`review` 只是证据展示。
6. **人工放行/合并分两步**：`manual.approve` 只登记 `ManualOnly=true` 的待验收候选（不执行 Git
   merge、不置 `ReviewPassed`、人工证据 `CountedAsAutoPass=false`）；`package.merge` 才按精确
   candidate SHA + expected digest + `Confirmed` 合并一次。`work=manual` 的正常 gate pass 在通过时
   直接登记 pending，用户只需 `package.merge` 一步确认。`work=auto` 的失败不提供人工绕过。
7. **不伪造收齐**：`ReviewGate` 分片结果只在内存；重启后进度变为
   `Known=false`（不显示 0/N，不显示「已收齐」）。`work=manual` 重启后的合并走**已持久化的
   PendingCandidate 摘要**，不依赖重建 ReviewGate；新的人工放行需要重新收齐分片或显式人工复核证据。
8. **人工命令在 Engine 串行 loop 内同步执行 Git 合并**（有界 60s，沿用 `autoMergeTimeout` 的已知
   取舍），因此会阻塞 Engine loop，也可能阻塞同步调用它的桌面 UI 线程。最小安全路径是：
   Engine 内命令同步、持久化后回执；UI 卡片动作由非渲染 goroutine 触发并在 View 中显示进行中状态，
   不在渲染/点击回调里同步等待；不要用 goroutine 直接跑 `ManualActions` 绕过 loop。
9. **切片顺序**：P4a 只读卡片模型 + 问题解析 + 只读渲染 → P4b 问题回答 + 放弃等待确认 →
   P4c 人工 approve/merge（P4c-1 正常待验收合并，P4c-2 人工复核接管）→ P4d 人工 rework/retry
   （单独后续切片，依赖 P3 的真实 StopFacts，不与 P4c 同提交）。
10. **产品可见性依赖 P2/P3**：没有 P2 的 `cmd -backend engine` opt-in，P4 的卡片只能在
    `workbench`+`Engine` 测试/集成路径出现；默认 `cmd/coagents` 仍走 `LocalEngine`，没有
    `M3CardsProvider` → `Cards` 为空 → 不渲染任何卡片。实际模型问题/真实合并还需要 P3 的真实 Runner。

---

## 2. 现状与缺口

### 2.1 Engine：人工、发布与收齐

| 现状 | 位置 | 结论/缺口 |
| --- | --- | --- |
| 人工证据类型 `ManualReviewEvidence{Manual,ReviewedDiff,Confirmed,Reason,Actor,At}` | `internal/engine/manual.go:25-35` | 字段可复用；当前无生产入口。 |
| `ManualEvidenceRecord.CountedAsAutoPass` 恒为 false | `manual.go:38-43` | 语义正确，P4 必须沿用并持久化，不得写进自动通过统计。 |
| `ManualActions.ManualApprove` | `manual.go:174-259` | 直接调 `m.pub.executeMergeLocked(..., MergeModeManual, ...)`（`manual.go:242`）；请求字段由调用方自报（`BaseOID/Owns/Gate/MissionDir/MemberWorktree`），且**不更新 Engine 的 PackageState**。`ManualApprove` 的 scope 检查没有 `ClosedWriteIntents`（`manual.go:215-227`），Engine 路径下会被已完成写者自己的未释放写域挡住。 |
| `ManualActions.ManualRework` | `manual.go:263-395` | 通过 `ScopeManager.RequestCancel` 记录取消（`manual.go:315`），**不会取消 Engine `attempts[step].cancel`**；返回 `CanResumeWriter` 但不启动 Writer，也不改 Engine 状态。已发布版本只有调用方提供 `FixFiles` 才创建修正提交。自动轮次不增加（`ConsumesAutoRound=false`）。 |
| `ManualActions` 其余状态 | `manual.go:107-115` | `manualEvidences`/`autoRounds`/`reworkResults` 为内存；`reworkResults` 另写审计文件（`saveReworkRecord` `manual.go:425-434`）；没有与 Engine `PackageState` 对账。 |
| `ManualActions` 是否被 Engine 调用 | 全仓检索 `ManualApprove(`/`ManualRework(` | 只有 `manual.go` 自身与 `manual_test.go`/`publication_test.go`（测试经 `ManualActions` 直接调用）。`Engine` 生产代码从未构造或调用。 |
| `PublicationManager` 自动合并链路 | `publication.go:463-600`、`1298-1382`、`1682-1711` | 已接 Engine：`review.submit` gated pass → `cmdSubmitReviewGated`（`publication.go:2020+`）→ `publishPassedPackage` → `prepareAutoMergeRequest`（`1386-1492`）→ `AutoMergeWork` → `completeAutoMerge`（`1770-1792`）；真实 git/worktree、action 审计与对账都有。 |
| `work=manual` 的通过路径 | `publication.go:1305-1307` | **直接 return，不登记 PendingCandidate**。所以 `ManualApproveWork` 需要的「待验收候选」在生产路径从未产生；`package.publish` 只会假合并。 |
| `ManualApproveWork` | `publication.go:732-799` | 需要已登记的 `PendingCandidate`（`CandidateSHA/ExpectedDigest` 精确绑定）；合并成功才会写 `pc.Published/MergeCommit`。用 `m.scope.Admit` 普通写域检查（`773-782`），没有 `ClosedWriteIntents`；成功路径的测试（`publication_test.go:209-293`）在 `Scope=nil` 下跑，未覆盖 Engine 真实写域。 |
| `PendingCandidate` 持久化 | `publication.go:203-215, 702-729` | 落 `<repo>/.coagents/audit/<runID>/...`；`ManualApproveWork` 可跨进程读取。字段没有 `ActionID`，也没有 invalidation 概念。 |
| `ReviewGate` 分片态 | `internal/engine/engine.go:129-131`；`publication.go:1945-1946`（注释）、`1946-2016`；`review.go:222-228`；`review.go:501+` | `reviewGates map[string]*reviewGateState` 仅内存；`PackageState.ReviewShards` 持久化配置，但已收分片原文/结果不落盘；`cmdSubmitReviewGated` 的审核 submit 不写持久 review 事件。重启后必须重放/重收全部分片，`reviewGateForPackage` 才会重建 gate。当前没有任何进度/claims 读取接口。 |
| `GateDecision`/槽位状态 | `review.go:117-130`（`ShardSlotPending/Missing/Valid/InvalidHuman/Rejected`）、`160-173`（`GateDecision` 字段） | 可只读投影进度；尚未暴露每槽位状态（只有 Missing/Failed/Human/Fragments/Diagnostics）。 |
| `cmdPublishPackage` | `internal/engine/commands.go:1205-1245`（快照行号，可能随 P2 漂移） | 只要求 `ReviewPassed && PkgPassed && Confirmed`，随后 `pkg.MergeCommit = p.MergeCommit; pkg.Status=PkgPublished`；**无 Git 合并、无 commit/parents/tree 核验**。现有 `feed_flow_p1b_test.go` 等依赖它。保持不动，P4 UI 不用。 |
| `cmdAbandonStop` | `commands.go:1247-1347`（快照）；`PublishPayload` 见 `state.go:376-383`，`ConfirmAbandon` `state.go:393-402` | **可复用的真实命令**：`stop.abandon` 校验 `Confirmed/Reason/Actor`、持久化 tombstone/Abandonment/事件/feed、把 cancelling/running/interrupted 标 `abandoned`，不释放墓碑/写域锁。P4 只需给它 UI 卡片与确认。 |
| `cmdRetryRework` | `commands.go:1073-1119` | 真实的 `rework.retry`：仅当 `pkg.RetryableRework && pkg.PendingRework==nil` 才重派未消耗的打回；不增加自动轮次（走 `startReworkAttempt`）。P4d 可直接映射。 |
| `cmdResumeStep` | `commands.go:1032-1071` | 可显式恢复步骤（已取消需 `ExplicitCancelled`）；新建 `StepKindResume` 副本，未改包状态，不能当作 package 级人工打回。 |
| `cmdCancelStep` | `commands.go:945-1020` | 取消真实步骤：写 tombstone/scope RequestCancel、取消 `attempts` context、`Status=cancelling`；不伪造停止。P4d 若需取消在飞写者，必须复用它（或抽公共 helper），不能只调 ManualActions。 |

### 2.2 questions 与 feed/card 约定

| 现状 | 位置 | 缺口 |
| --- | --- | --- |
| `agent.Question{ID,Text,Options,Blocking}` / `Questions` | `internal/agent/contracts.go:125-136` | 结构已有。 |
| `QuestionsDigest(raw)` | `internal/engine/feed.go:82-86` | 已有；用于卡版本摘要。 |
| `QuestionAnswerPayload{RequestID,Digest,Answers}` | `feed.go:418-423` | 只有类型；**未定义命令 Kind、未 decode/校验、无持久问题状态**；JSON tag 可继续用。 |
| `ValidateQuestionAnswers(qs, answers)` | `feed.go:426-450` | 只校验 blocking 必答/选项匹配；不检查 RequestID/Digest、重复提交、未知 question key。 |
| questions.json 从 outbox 进入权威 | `delivery.go:1625+`（`collectStepOutbox` 复制到 `handoff/members/<member>/`）、`1719-1741`（`validateArtifactByName` 的 `case "plan.json","questions.json"` 只检查 `json.Valid`） | **能收集文件，但 Engine 从不解析/建卡**；只有分析师的 outbox 白名单含 `outbox/questions.json`（`internal/roles/builtin/analyst.toml:9`）。 |
| feed 消息结构 | `feed.go:44-55` | 字段 `ID,RunID,Author,Kind,Role,Summary,Body,Refs,CollapseByDefault,At`；**没有 CardRef**。消息 Kind 常量 `feed.go:18-35`（user-input/answer/system/coder-result/review-result/spec）。 |
| store.FeedMessage | `internal/store/root.go:302-314` | 有 `CardRef`（312 行）；但 `Feed.Append`（`feed.go:141-202`）不写、`Feed.Read`（`feed.go:223-256`）只按 `Data` 重建 `Message`，不读回 CardRef。**现状是死字段，不能作为卡片约定使用**。 |
| feed 写入 | `feed_production.go:108-146`；`FeedProjector.User` `feed.go:383-396` | `KindAnswer` 已被 `Feed.Append` 特殊处理 summary（`feed.go:166,250`），但生产路径没有写 answer 的代码。`Feed.Read` 严格报坏行（沿用 P1b）；卡片读取不应绕过 `Feed` 去冒充消息。 |

结论：**卡片不是 feed 消息的子类**。问题卡/审阅卡是有当前状态、有 claims、会变化的操作对象；
feed 是只追加叙事。若复用 feed CardRef，需要给 `Message` 增 CardRef、在 `Feed.Append` 填、在
`Feed.Read` 恢复、并给每条消息的卡片状态变更追加新消息——反而更重、更难保证不陈旧。P4 采用独立卡片读取模型。

### 2.3 UI / workbench / cmd

| 现状 | 位置 | 缺口 |
| --- | --- | --- |
| `ui.CardCommand{ID,SessionID,RunID,Kind,Payload}`、`CardCommandSink.SubmitCardCommand(ctx, cmd)` | `internal/ui/cards.go:13-34` | 可复用的卡片命令通道类型；**没有任何 Engine/workbench 实现**，M3Controller 不调用。 |
| `QuestionCard{BuildQuestionCard, ValidateAnswers}`、`QuestionSubmission` | `cards.go:44-125` | 表单校验可用；`BuildQuestionCard` 需原始 bytes，而 workbench/Engine 卡片已解析；P4 以字段映射构造，不要求 UI 重新解析原始文件。 |
| `ReviewClaims{CanRework,CanApprove,CanMerge,MergePolicy,GateComplete,MissingReasons}`、`CardButton`、`ReviewCard.PressButton` | `cards.go:127-227` | 旧模型按钮的 `CommandKind` 是 `review.rework/review.approve/review.merge`，**Engine 没有这些 Kind**；没有 summary/issues/verdict/分片进度字段；`ReviewCard.PressButton` 从未被 M3 调用。P4 新卡片命令用真实 Kind（`manual.approve`/`package.merge`/`manual.rework`），旧类型可保留给旧测试但不作为 P4 入口。 |
| `ChatInbox.SubmitAnswers` | `internal/ui/chat.go:128-192` | 已有绑定 `RequestID/Digest/Answers` + 仅 Accepted 才标 answered 的逻辑；但 `ChatInbox` 只被 M3 用于折叠（`m3.go:72,650-653`），`SubmitAnswers` 无调用方；`SubmitOrQueue`（`chat.go:196-214`）发的是 Engine 不认识的 `run.continue`（`chat.go:249-251`），`FlushQueued`（`218-237`）无调用方。P4 不启用排队路径，也不依赖 `ChatInbox` 的本地回答状态。 |
| `M3View` | `internal/ui/m3.go:31-62` | 无 `Cards`/卡片确认字段。 |
| `M3Controller.View` | `m3.go:1115-1390` | 只构建气泡/会话/详情/取消/重试/打回；无卡片 provider 读取。 |
| `M3Controller.DetailAction`/`RunAction` | `m3.go:759-806` | 详情重试/打回经可选 `M3StepActionEngine`（`m3.go:1448-1450`）；`workbench` 不实现它，且 `stepDetailClaims`（`workbench/backend.go:1087-1119`）把 retry/rework 固定为 false + P2 未接线原因。P4d 之前保持禁用，不把 package 级人工打回硬塞进 step 详情。 |
| `M3Actions`/`renderM3ChatPanel` | `internal/ui/mygo.go:492-510`、`558-617`、`864-900` | 没有任何卡片回调或渲染；当前群聊只有成员头像条+气泡列表。 |
| workbench 已实现接口 | `internal/workbench/backend.go:66-74` | 仅 `M1Engine`、`M3SessionFeedProvider`、`M3StepDetailProvider`、`M3StepPromptSource`、旧 `M3SessionDetail`。没有 `M3CardsProvider`/`CardCommandSink`。 |
| workbench `Submit` 已接线 Kind | `workbench/backend.go:298-322`（当前快照） | 仅 `open-workspace/new-session/set-default-role/set-model/set-driver/close-draft/submit-input/start/cancel`；其余 `ErrCommandNotWired`。`cancel` 只映射 `step.cancel`。 |
| workbench 命令辅助 | `control.go:573`（submitInput）、`632`（continueSession）、`661`（cancelRun）、`741`（wbCommandID）、`757`（submitEngineCommand）、`769`（commandFailure） | `submitEngineCommand` 处理「缓存失败的 Duplicate 重放」并换 attempt ID 重试一次；P4 卡片命令应复用它。`wbCommandID` 是 `kind/target/version/payload` 哈希；卡片命令建议按动作+绑定值做稳定哈希。 |
| `cmd/coagents` | `cmd/coagents/main.go:11-33` | 只 `NewLocalEngine`；无 `-backend` 开关；`coagents-cli` 同样。P4 的 UI 卡片在默认产品路径不会出现，需 P2 opt-in + P3 真实 Runner。 |

### 2.4 缺口汇总结论（实现时按此验收）

- 没有 `questions.answer` 命令，没有 `QuestionRequest` 持久状态，没有问题卡读取，没有回答后继续步骤。
- 没有 `M3CardsProvider`，没有 `Projection.Cards`，没有 `M3View.Cards`，没有卡片渲染/输入/确认。
- `work=manual` 没有 pending 登记路径；没有真实人工合并命令；没有人工复核放行命令。
- `ReviewGate` 进度/claims 没有出口，重启丢失是真实限制，必须显式降级。
- 人工打回/重试没有安全 Engine 入口；step 详情 retry/rework 恒 disabled（未接线）。
- 没有 Actor 认证模型；当前桌面是本地单用户，P4 只能把 `Actor` 当审计标签，不能当授权。

---

## 3. 切片计划（P4a–P4d）

### 3.1 总览

| 切片 | 目标 | 可独立验收结果 | 主要依赖 | 并行性 |
| --- | --- | --- | --- | --- |
| **P4a** | 只读卡片模型 + questions.json 解析/挂起状态 + 分片进度 + M3 只读渲染 | 打开已跑过审阅/问题/等待停止的 run 时看到只读卡片；不伪造收齐/可合并；无卡片不渲染；legacy 不受影响 | 无 P3 依赖；用到 P1b feed/gate 成果。改 `delivery.go` 的 hook 需与 P3 的 delivery 改动协调；与 P2 改 `workbench/backend.go` 的并发写要串行/合并后 rebase | P4a 内部：Engine+workbench 与 UI 渲染在冻结 `Card`/`CardView` 签名后可并行；跨任务：P4a 可与 P3（不改 delivery 的其它部分）并行，但需文件协调 |
| **P4b** | `questions.answer` + 回答表单 + `stop.abandon` 确认 | 回答被绑定 RequestID/Digest；blocking/选项校验；只追加一条 KindAnswer，生成同 run 续步；重复提交无副作用；放弃等待需显式确认并保留墓碑 | P4a；P2 的 `submitEngineCommand` 辅助；无 P3 必需（真实问题要 P3 才有实际产出） | 与 P3 可并行（测试用脚本 Runner）；P4b 与 P4c 的 Engine 文件有交叠（`commands.go`/`state.go`），建议串行或按命令文件拆分 |
| **P4c** | 人工 approve/merge（真实 Git） | work=manual gate pass 登记持久 pending；`package.merge` 按精确 SHA/digest/Confirmed 真实合并一次、发布状态与写域释放一致；重启可凭 durable pending 合并；冲突/越界/unknown 停 needs-human；`manual.approve` 只登记 ManualOnly，不计自动 pass | P2 收口（`commands.go`/workbench 并发编辑）；P4a 状态与卡片；真实 git/worktree 夹具（`auto_merge_test.go` 的 `autoMergeEnv` 等已有） | 与 P3 可并行（P4c 不需要真实模型）；P4c 应与 P4b 串行（`commands.go`/`state.go`/workbench 文件交叠） |
| **P4d** | `rework.retry` 卡片映射（可立即做）；`manual.rework`（后续） | retry 仅在 `RetryableRework && PendingRework==nil` 启用；人工打回不耗自动轮次、在飞写者必须先取消并收齐 StopFacts 才 resume、已发布版本有明确拒绝/修正路径 | **真正落地依赖 P3 的 StopFacts/ReviewRaw 回流**；P4c 的 pending/状态字段；真实 worktree | 与 P3 联动验证；不得与 P4c 同提交（人工打回最容易制造假停止/写域竞争） |

建议的下一批落地顺序：**P4a → P4b → P4c-1 → P4c-2 → P4d**。P4a/P4b 可以先交付只读+回答价值，不等待
P3 完成；在 P2 的 opt-in 之前，它们只在 workbench/Engine 测试路径可见，不改变默认产品后端。

**P3 依赖细分**：P4a/P4b/P4c 的 Engine 逻辑与测试**不依赖 P3 的真实驱动装配**，脚本 Runner/夹具即可；
P3 的 dsh/acp 装配只决定真实用户能否产出 questions.json/真实包。P4d 的停止证明与安全人工打回
**依赖 P3 的 `StopFacts`/`ReviewRaw`/原始事件/交付回执回流**（HANDOFF D4），没有它不能把
`manual.rework` 接到真实入口。P2 的 opt-in/控制面是「桌面实际可达」的依赖，不是卡片读取/写入
代码本身的依赖；P4b 答案不经过 P2 的 `SubmitInput` 排队限制（见 §5.6）。

### 3.2 P4a：只读卡片投影 + questions.json 解析 + M3 只读渲染

**写集（建议提交边界）**

- 新增 `internal/engine/cards.go`：`Card`/`QuestionCardData`/`ReviewCardData`/`ApprovalCardData`/`MergeCardData`/`AbandonCardData`/`GateProgress`/`ShardProgress`/`CardAction` 类型、`buildCards(st,sess)`（纯状态投影，不执行 Git）、`applyQuestionsFromStep`、`validateQuestions`、稳定 ID 生成。
- `internal/engine/state.go`：`RunState.Questions []QuestionRequest`；`PackageState.ReviewCandidateSHA string`（gated 审阅提交时钉住的候选）；`Projection.Cards []Card`；必要时新增 `QuestionRequest` 类型。**不在 P4a 加 pending/merge 字段**（留给 P4c）。
- `internal/engine/engine.go`：`rebuildProjection` 里填 `proj.Cards = e.buildCards()`；`cloneProjection` 深拷贝卡片（`Review.Issues`、`Question.Questions/Answers`、`Actions`）；其余字段不动。
- `internal/engine/feed.go` 或 `cards.go`：复用/加强问题校验；`QuestionsDigest` 复用；`ValidateQuestionAnswers` 暂不改语义（P4b 才校验回答）。
- `internal/engine/review.go`：新增 `Progress() []ShardProgress`（逐槽位只读投影：ShardID、Member、RequiredAC、State、Retries、Diagnostic；不暴露 Raw/Result）。不改变 `Decision()`/`Submit()` 语义。
- `internal/engine/publication.go`：`reviewGateState` 增 `candidate string`（`reviewGateForPackage` 设置）；`cmdSubmitReviewGated` 把核验后的候选写入 `pkg.ReviewCandidateSHA`（无论 pass/fail/缺片；持久化随该命令已有的 persist）；不改变 gate 行为。
- `internal/engine/delivery.go`：`finishStep` 的无包 lead 分支（`delivery.go:807-831` 附近）在 step 完成/`feedStepDone` 后调用 `e.applyQuestionsFromStep(st, step)`；只对 `step.WorkPackageID=="" && step.ReadOnly`（且属于 initial/continue/resume/cold-start）的步骤解析其本次 `Artifacts` 中的 `questions.json`。**这里只新增一个 hook 调用**；具体解析/校验在 `cards.go` 或新 `questions.go`。
- `internal/workbench/cards.go`（新）+ `internal/workbench/backend.go` 的接口断言：`M3Cards(sessionID string) ([]ui.CardView, error)`；从 `eng.Projection().Cards` 过滤 SessionID 并映射；不读磁盘/不调用模型/不伪造。
- `internal/ui/cards.go`：`CardView`/`CardButton`（新增 `Dangerous bool`）/`QuestionCard` 扩展只读字段（`CardID/SessionID/StepID/MemberID/Status/CanAnswer/AnswerReason`）、`ReviewCardView`/`ApprovalCardView`/`MergeCardView`/`AbandonCardView`/`GateProgressView`/`ShardProgressView`；保留旧 `QuestionCard`/`ReviewCard`/`ChatInbox` 的兼容路径。
- `internal/ui/m3.go`：`M3View.Cards []CardView`；`M3CardsProvider` 可选接口；`View()` 读取并覆盖 notice；`resetSessionViewLocked` 清卡片展示状态（P4b 起还有草稿/确认）。
- `internal/ui/mygo.go`：`renderM3Cards`（群聊区顶部，`Bubbles` 前或群聊卡上方）；无 `Cards` 不渲染；P4a 不渲染输入/按钮，只展示问题文本、审阅摘要/issue/分片进度、候选/合并状态、放弃状态。
- 测试：`internal/engine/cards_test.go`、`internal/workbench/cards_test.go`、`internal/ui/m3_p4_cards_test.go`（见 §6）。

**实现要点/验收**

- questions 解析只从**本次步骤刚收集到权威 handoff 的** `ArtifactRecord` 读取，且 `filepath.Base(rec.Name) == "questions.json"`、`rec.SHA256 == QuestionsDigest(raw)`；不读其它成员的旧 outbox。解析结果存入 `RunState.Questions`；同一 step 重复解析不重复追加（按确定 RequestID/step 幂等）。
- 解析/结构校验失败（非法 JSON 已由 outbox 校验拦截；其余为空问题列表、ID 空/重复、Text 空、选项含空项等）：**不建卡**，置 `st.NeedsHuman=true`、`st.Reason="questions.json 无效: ..."`，写一条 `system` feed（真实原因）；不假称待答。
- `RequestID` 用稳定公式：`q-` + `sha256(runID+"\x00"+stepID+"\x00"+digest)` 前 16 个 hex 字符；`Digest=QuestionsDigest(raw)`；卡 `ID` 同。**不依赖 `e.seq`**（注意 `loadFromDisk` 现在不恢复 `e.seq`；已有代码在重启后复用 seq 有潜在冲突，P4b 的新步骤必须用确定性 ID 规避）。
- `QuestionRequest.Status ∈ pending/answered/superseded`。P4a 只产生 `pending`，新问题批次到来时把同 run 旧的 pending 标 `superseded`（不删历史）。blocking = 任一批问题 `Blocking=true`；未回答的 blocking 在卡上 `Blocking=true`，不自动拆解/不自动继续。
- Review 卡：只在有审阅证据/gate 状态时发出；`ArtifactSHA` 优先 durable `pkg.ApprovedSHA`（pass），否则 `pkg.ReviewCandidateSHA`。`GateProgress.Known=true` 仅当 `e.reviewGates[runID+pkgID]` 存在、其 `candidate == pkg.ReviewCandidateSHA`、且 gate 的 specs 与配置一致；`Known=true` 时状态/缺失/失败/人工/片段数来自 `Decision()` 与 `Progress()`。`Known=false`（重启/尚未开始/候选变更）时**不得**给出「0/N 已收齐」；`Actions` 中任何依赖收齐的动作必须 disabled，原因写明「本进程无分片裁定/重启后需重放或重收全部分片」。
- Merge/approval 卡在 P4a 只读：可展示 `work=manual` 已 `PkgPassed`、候选 SHA、`PendingDigest` 是否存在（P4a 尚无登记路径 → 显示真实原因「尚未登记待验收候选，P4c 接线」）；**不显示 enabled 的合并/通过动作**。`work=auto` 不产生人工 merge 动作。
- 不改变 feed、不写 `CardRef`、不写 `Projection.Facts` 来伪造进度；不改 `ChatInbox` 遗留路径。legacy `LocalEngine` 不实现 `M3CardsProvider`，既有 UI 测试应全部保持通过。
- 验收：真实 store + 真实 git + 脚本 Runner（例如复用 `auto_merge_test.go` 的 `autoMergeEnv`/`autoWriterRunner`/`autoShardSpecs` 风格）跑出 questions 卡、reopen 后进度未知、旧候选不再绑定；`go test ./internal/engine ./internal/workbench ./internal/ui` 定向通过；无真模型/无真窗口。

### 3.3 P4b：问题回答 + 放弃等待确认

**写集**

- `internal/engine/state.go`：新增 `CmdQuestionAnswer = "questions.answer"`；`Continue` 不改 payload；若采用「pending blocking question 时拒绝普通 `session.continue`」则只加一个 helper 调用，不改 `ContinuePayload`。`RunState.Questions` 已含回答所需字段（Answers、AnswerActionID、AnswerStepID、AnsweredAt、Status）。
- `internal/engine/commands.go`：`dispatchCommand` 增 `case CmdQuestionAnswer: return e.cmdQuestionAnswer(cmd)`；`cmdContinue` 开头加 blocking pending 检查（若采纳，见 §4.3/§7）。**P2 正在改此文件，必须等 P2 收口或后置 patch，避免冲突。**
- `internal/engine/questions.go`（新）：`cmdQuestionAnswer`、`validateQuestionAnswerRequest`、`buildAnswerBody`、`buildAnswerPrompt`、`startQuestionContinuation`（同 run、同成员、确定性 step ID）。可把 questions.json 解析 helper 从 `cards.go` 移到此处；两文件不要同时改同一函数。
- `internal/engine/feed.go`：加强 `ValidateQuestionAnswers`（若扩展未知 key 检查）；`buildAnswerBody` 用 `FeedProjector{}.User(st.ID, KindAnswer, body, refs)` 生产 `KindAnswer`。
- `internal/workbench/cards.go`：实现 `SubmitCardCommand(ctx, ui.CardCommand) (ui.CardCommandResult, error)`（`ui.CardCommandSink`）；允许 `questions.answer`、`stop.abandon`；将 `CardCommand` 转为 `engine.Command{ID, SessionID, RunID, Kind, Payload}`，经 `submitEngineCommand` 一次提交；未知 Kind 返回 `ErrCommandNotWired` 且不改状态；`submitMu` 串行。
- `internal/ui/cards.go`/`chat.go`：`CardCommandResult` 可增加 `Warnings []string`；`QuestionCard.ValidateAnswers` 复用；新增 `CardConfirm` 视图/字段。
- `internal/ui/m3.go`：`AnswerCard(cardID string, answers map[string]string) error`（或 `SetCardAnswer` + `SubmitCardAnswer`）；`M3Controller.View` 的答案草稿 overlay；`CardAction(cardID, action)` 先做 claims 校验，危险动作只置 `pendingConfirm`；`ConfirmCardAction` 发送；`resetSessionViewLocked` 清草稿/确认；`SelectSession` 复用 reset。
- `internal/ui/mygo.go`：`M3Actions` 增卡片输入/动作回调（建议名见 §5）；题目渲染：有选项显示选项按钮（点击写入 `M3Controller.cardDrafts[cardID][qID]`，选中态来自 View 的 `DraftAnswers`；无选项显示 `ant.TextInput`/`TextArea`，`OnChange` 写草稿；底部「提交回答」按钮仅在 `CanAnswer && !Answered` 时 enabled，禁用时显示 `AnswerReason`）；可选：答案为空的非 blocking 提交提示。
- `stop.abandon` 卡片动作：`Card.Actions` 给 `abandon`（`Dangerous=true`）；确认面板要求 reason，`Actor` 固定 `local-user`（见 §4.5）；payload `{reason, actor, confirmed:true, stepId}`（`At` 由 Engine 填）。
- 测试：`internal/engine/questions_answer_test.go`、`internal/workbench/cards_test.go` 增补、`internal/ui/m3_p4_actions_test.go`。

**行为验收**

- `questions.answer`：绑定 `cmd.RunID` 的当前 pending `QuestionRequest`，`payload.RequestID/Digest` 必须完全匹配；`ValidateQuestionAnswers` 必过；**在写任何状态前**拒绝不匹配/过期/已回答/缺 blocking。成功 → 对原 run feed 追加唯一一条 `Author=user, Kind=answer`（正文保留用户答案原文，按 Q-ID 标注）；同一 request 只允许一次成功回答；在同一 run 为原提问成员新建 `StepKindContinue`（同 `SessionID`、同 member、同绑定/worktree/后端 session、`ReadOnly=true`、空写 `ActionPlan`、`HandoffInput=权威 handoff`；不改自动轮次，不调用 `startReworkAttempt`）；`Request.Status=answered`；返回 `Accepted=true, Status:"answered", StepID=<新 step>`。不新建 run（避免跨 run 状态与原子性；见 §7 开放决定）。
- 同一 `Command.ID` 同内容重放：Engine ledger 返回 `Duplicate=true` 原结果；同 ID 不同 payload → `ErrDuplicateID`，无副作用。不同 ID 对已 answered request → `Accepted=false`，`Status:"answered"`，提示已由其它提交回答，不再写 feed/不建 step。极端崩溃后 ledger 缺失但 run 已 answered 且 `AnswerActionID==cmd.ID` → handler 返回同一 accepted 结果（幂等），不重复建步/写消息；不同答案 → 拒绝。
- feed 写入失败（坏 feed/不可写）→ 不标 answered、不建 step，返回 `Accepted=false` + 真实错误（不把用户回答当已接受）。
- `stop.abandon` 复用 `cmdAbandonStop`：未 `Confirmed=true`/无 Reason/Actor 拒绝且无状态变化；成功保留 tombstone/写域锁/警告、标步骤 abandoned、写事件与 feed。UI 只有二次确认后才带 `Confirmed=true`。
- 兼容：普通 `submit-input`/`start`/`continue`/`cancel` 现有 P2 行为与测试不变（除新增 blocking pending 拒绝，需新增测试并确认不破坏旧测试；若担心范围，可先不启用拒绝，见 §7）。

### 3.4 P4c：人工 approve / package.merge（真实 Git）

分两个可提交步骤，避免一次改动过大：

#### P4c-1：work=manual 的待验收登记 + `package.merge`

- 新增 `CmdPackageMerge = "package.merge"`；payload `PackageMergePayload`（§4.3）。
- `internal/engine/publication.go`：
  - 把 `publishPassedPackage` 的 `work=manual` 分支（当前 `1305-1307` 直接 return）改为：在真实 gated pass（`gate != nil && gate.Complete && gate.Pass && gate.Artifact == 候选`，`fragments` 与非空 `ReviewShards` 匹配）时，用与自动路径相同的 `prepareAutoMergeRequest` 构造权威 `PublicationRequest`，调用 `pm.PublishWork(ctx, req)`（`work=manual` 分支只 `registerPending`，不合并）→ 成功则把 `PendingDigest/PendingCandidateSHA/PendingManualOnly=false` 写入 `pkg.Pending*`（新字段），保持 `Status=PkgPassed`、`ReviewPassed=true`（既有 `TestManualWorkReviewPassStaysPassedWithoutMerge` 的 legacy 非 shard 路径不改 reason/行为）。若 gate 缺失/不完整/上下文不足：留在 `PkgPassed` 并写真实原因，不登记 pending、不假称可合并。
  - `ManualWorkRequest` 增 `ClosedWriteIntents []string`、`ClosedWriteKeys []string`（现有 `UnresolvedScopes/StopFacts` 保留）；`ManualApproveWork` 改用与自动路径一致的 `m.admitPublishScope(pubReq)`（把 closed 字段放进 `pubReq`），**不再只做 plain `Admit(ownDomainKeys(pc.Owns))`**；`pubReq` 带上 `ClosedWriteIntents/ClosedWriteKeys`。
  - 新增 Engine helper `completeManualMerge(st,pkg,req,mergeSHA,closedSteps,actionID)`（可复用 `completeAutoMerge` 的 `appendPublishedMergeEventOnce`/persist/release/feed，但要写 `mode:"manual"`；仅自动路径用 `mode:"auto"`）。对 manual-only 的包**不得把 `ReviewPassed` 改 true**；对 gate-pass 的包已为 true。
- `internal/engine/manual_commands.go`（新）：`cmdPackageMerge(cmd)`。不要放进 `manual.go` 的 `ManualActions`。
- `internal/engine/state.go`：`PackageState` 增 `PendingDigest string`、`PendingCandidateSHA string`、`PendingManualOnly bool`（P4c-2 增 `ManualEvidence` 或 RunState 人工证据列表）；`Projection.Cards` 的 `MergeCardData` 读取这些；新增 `PackageMergePayload`、`CmdPackageMerge`。
- `internal/workbench/cards.go`：`SubmitCardCommand` 允许 `package.merge`；payload 原样传给 Engine；结果映射回 `CardCommandResult`；`Warnings` 记录到 `lastWarning`。
- `internal/ui/m3.go`/`mygo.go`：`CardAction`/二次确认用于 `merge`；合并按钮只在 `card.Actions` 中 `merge.Enabled=true` 时显示；点击先进入 `pendingConfirm`（显示 exact candidate SHA、expected digest、work=manual），二次确认才发送 `package.merge`（`Confirmed=true`）；合并中/等待状态展示由 `merge card` 的 `Status`/`Reason` 刷新；不自行把卡标成已发布。
- 测试：`internal/engine/manual_merge_test.go`（真实 store/git/脚本 Runner + ScopeManager）。

**`cmdPackageMerge` 的权威校验顺序（实现时照此）**

1. `cmd.RunID`/`payload.RunID`（可选）定位 run；`PackageID` 定位 `pkg`；要求 `payload.Confirmed=true`；`payload.Actor` 非空；`payload.Reason` 可空但记录。
2. 冻结 merge 必须 `work=manual`（从 `frozenRunMerge(st,sess)`/`ParseFrozenMerge` 取，不用 UI 当前值）；否则拒绝并说明「work=auto 由引擎自动合并，P4 不提供人工覆盖」。
3. 要求 `pkg.PendingDigest != "" && pkg.PendingCandidateSHA != ""`；`payload.CandidateSHA == pkg.PendingCandidateSHA`；`payload.ExpectedDigest == pkg.PendingDigest`；否则 `Accepted=false` + `ErrCandidateMismatch`（不能用页面当前 HEAD 代替）。
4. 取该 run 的 `PublicationManager`（`e.publications` / `publicationManagerForRun`）；加载 `PendingCandidate(pkgID)`：必须存在、`CandidateSHA/Digest` 匹配；若 `pc.Published` 但 Engine 状态未发布 → 走对账（5）；若已 Published 且状态也已 published → 只能幂等返回/拒绝，不得再合并。
5. 先核对 `worktree.IsMergedInto(ctx, repo, candidate, missionRef)`：
   - 已是祖先：只接受能证明「本动作或已登记 pending 动作」的对账证据（`pc.Published && pc.MergeCommit` + `worktree.VerifyMergeCommit(ctx, repo, mergeSHA, originH, candidate)` + `IsMergedInto`，或 `worktree` 审计 `publication-<actionID>.json` 的 `ReconcilePublication`，参考 `reconcileAutoMerge` `publication.go:1808-1845`）；证明通过则补齐 Engine 状态/释放写域/feed，返回 accepted；否则标 needs-human「已合入但无法证明本次动作」并拒绝重复合并。
   - 不是祖先：继续。
6. 从 `packageClosableWriterSteps(st,pkg)` 计算 closed intents/keys；`collectUnresolvedAutoScopes(st,sess,closedIntents)` 计算未决写域/StopFacts；若未决 → 标 needs-human，不合并（保留 pending，供解决后重试新 actionID）。
7. 构造并调用 `pm.ManualApproveWork(ctx, ManualWorkRequest{PackageID, CandidateSHA: payload.CandidateSHA, ExpectedDigest: payload.ExpectedDigest, ActionID: cmd.ID, MissionDir: st.MissionDir, MissionRef: <canonical>, Branch: <writer branch if any>, MemberWorktree: <writer worktree>, UnresolvedScopes: unresolved, StopFacts: facts, ClosedWriteIntents: ..., ClosedWriteKeys: ..., Confirmed: true})`。`ctx` 用 `context.WithTimeout(..., autoMergeTimeout)`（60s）；这是阻塞 loop 的已知取舍。
8. `dec.Merged && dec.MergeSHA != ""` → `completeManualMerge`：`MergeCommit=dec.MergeSHA`、`Status=PkgPublished`、`ApprovedSHA` 对 gate-pass 保持原值（manual-only 可置 candidate 但不置 `ReviewPassed`）、`AutoBlockedReason` 清理（仅当与当前 needs-human 原因一致）、append `merge`/`published` 事件（含 `mode:"manual"`、`actionId`、`candidateSha`、`mergeCommit`）需按 package+mergeCommit+status 幂等去重（参考 `appendPublishedMergeEventOnce` `publication.go:1739-1765`，该函数目前固定写 `"auto"`，要参数化）、`persistRun`、释放 `closedSteps` 的写域（`tryReleaseScope`）、`feedMergePublished(st,pkg,mergeSHA,candidate,true)`（现有 `feed_production.go:563-593` 会用 `verifiedManualMergeSHA` 核验 Git，真实 merge 才会写「已合入」措辞）。返回 `Accepted=true, Status:"published", Data:{mergeCommit,candidateSha}`；feed/事件失败仅 `Warnings`（业务状态已落盘）。
9. `dec.Merged` 但状态持久化失败 / `dec.MergeSHA` 有值但 audit 失败 → 返回错误并保留 `dec.MergeSHA` 于 `Reason`/`Data`（供重放对账）；不得回滚 Git；重放按 5 对账。
10. 冲突/needs-human/无法证明 → `pkg.Status=PkgNeedsHuman` + 原因、`st.NeedsHuman=true`、persist、事件/feed（保留现场与 pending）；返回 `Accepted=false`（`Status`/`Reason` 明确）；不释放写域、不改 mission 以外状态。

#### P4c-2：`manual.approve`（人工复核接管，ManualOnly）

- 新增 `CmdManualApprove = "manual.approve"`；payload `ManualApprovePayload{PackageID, CandidateSHA, ReviewedDiff, Confirmed, Reason, Actor}`；不使用调用方传 `Owns/BaseOID/MissionDir/Gate/Unresolved`（全部 Engine 派生）。
- 仅允许 `work=manual`；禁止 `PkgPublished`；拒绝 `work=auto`。要求 `CandidateSHA == pkg.ReviewCandidateSHA`（gated 提交核验过的精确候选；为空/不符 → 拒绝，无法凭当前 HEAD 授权）；`pkg.ReviewPassed==false`；若已知 `gate.Decision().Status == GateBlocked` 或 `pkg.LastIssues` 含 blocker/fail → 拒绝（人工 approve 不覆盖已存在的 blocker；只处理缺片/过期/need-human；如产品要允许覆盖 blocker，需独立决定）。要求 `ReviewedDiff=true && Confirmed=true && Reason/Actor 非空`。
- Engine 侧用真实 Git 做与 `prepareAutoMergeRequest` 等价的检查（候选是写者 worktree HEAD 且干净、owns 非空、`autoAuditBase`、`worktree.AuditDiff` 通过、scope `admitPublishScope` 通过、unresolved/StopFacts 为空）；任何不通过 → 不登记、不合并，标 needs-human 原因。
- 构造 `PublicationRequest`（`CandidateSHA=ApprovedSHA=candidate`, `BaseOID=auditBase`, `Owns=pkg.Owns`, `RuleDigest=sess.RulesDigest`, `Gate` 可为真实 incomplete，`ManualEvidence=&ManualReviewEvidence{Manual:true,ReviewedDiff:true,Confirmed:true,Reason,Actor,At:now}`），调用 `pm.PublishWork(ctx, req)`（`work=manual` 下 gate 不完整但人工证据完整 → `registerPending(..., manualOnly=true)`，**不合并**）；记录 `RunState.ManualEvidenceRecords`（复用 `ManualEvidenceRecord`，`CountedAsAutoPass=false`）并 append `manual-review-evidence` 审计事件；设置 `pkg.Status=PkgAwaitingAcceptance`（新常量）、`PendingManualOnly=true`、`PendingDigest=pc.Digest`、`PendingCandidateSHA=cand`，**保持 `ReviewPassed=false`**、`ApprovedSHA` 不冒充自动通过；persist；返回 `Accepted=true, Status:"awaiting-acceptance"`。
- 然后用户再走 `package.merge`：第 3 步的允许状态增加 `PkgAwaitingAcceptance && pkg.PendingManualOnly && pkg.ReviewPassed==false`；`completeManualMerge` 对 manual-only 保持 `ReviewPassed=false`，`feedMergePublished(manual=true)` 的真实措辞不称「审查通过」。`PkgAwaitingAcceptance` 期间 `finishStep` 的写域释放条件（当前只对 `PkgPassed||PkgPublished`，`delivery.go:690`）不得误放行；拒绝/取消/重审时 pending 仍可追踪（新审查 pass 可通过 `PublishWork` 替代 pending，旧 digest 自然失效）。
- 人工证据必须**不进入自动 pass 统计**：`ReviewGate`/`GateDecision` 不接受 `Source="manual"` 为自动通过（已有 `TestManualDecisionCannotPoseAsAutomaticPass`，`gate_test.go:265+`）；`manual.approve` 不修改 `ReviewPassed=true`，不生成 `ApprovedSHA` 的自动通过含义；卡片/结果显式标 `ManualOnly`。
- 测试：`TestManualApproveRequiresReviewedDiffAndRecordsManualOnlyEvidence`、`TestManualApproveDoesNotOverrideOwnershipOrConflict`、`TestManualOnlyPendingMergesWithoutBecomingAutoPass`、`TestManualApproveRejectsBlockerFailAndWorkAuto`。

### 3.5 P4d：人工 rework / retry（后续，单独任务）

**先落可复用、低风险的部分：**

- 卡片/详情 claims 只在 `pkg.RetryableRework && pkg.PendingRework==nil` 时启用 **`retry` → `rework.retry`**；payload `{RunID, PackageID}`；复用 `cmdRetryRework`（`commands.go:1073-1119`），不新增语义。`workbench.SubmitCardCommand` 允许该 Kind；UI 卡片动作（建议 `review` 或 `approval` 卡的 `retry`，非危险）按 claims 启用，禁用时给真实原因（「当前没有未消耗的可重试打回」）。
- 保持 step 详情 retry/rework **禁用**，除非 P4d 提供真实 step 级映射；不能让旧的 `ReviewCard.PressButton` 或 `DetailActionRetry` 发假命令。

**`manual.rework`（建议不在本轮 P4c 同提交）**

- 新增 `CmdManualRework = "manual.rework"`；payload `ManualReworkPayload{PackageID, CandidateSHA, Confirmed, Reason, Actor}`。只允许 `work=manual`、候选未发布（`PkgPassed`/`PkgAwaitingAcceptance`/`PkgNeedsHuman` 且 writer worktree HEAD==candidate 已核实）；已发布候选的修正提交/新基点（`FixFiles` 或新 worktree）**P4d 暂不支持，明确拒绝并说明**，不得沿用旧 worktree 假装可续改。
- 安全流程：
  1. 先找该包/该成员在飞步骤；对每个 in-flight step 先走 Engine 的取消 helper（复用 `cmdCancelStep` 的逻辑：写 tombstone、ScopeManager.RequestCancel、`attempts[step].cancel()`），保存 `RunState.PendingManualRework{ActionID,PackageID,CandidateSHA,Reason,Actor,CancelledStepIDs,Status}` 并 persist；返回 `Accepted=true, Status:"waiting-stop-evidence"`，不创建 Writer。
  2. 只有后续步骤终结事件证明所有相关写域已 `Settled`（`EvaluateStopProof.Stopped`、未释放写键为空、无 Unknown/Cancelling/Abandoned 屏障，参考 `ManualActions.tombstoneCoversStopped` `manual.go:444-451`）且没有 in-flight step，才允许进入下一步。若任何 tombstone 是 `Abandoned`/Unknown/未停止，保持 `NeedsHuman`/等待警告，**绝不 resume**；不要把「用户放弃等待」当停止。
  3. 通过后：使旧 `PendingCandidate` 失效（给 `PendingCandidate` 增 `Invalidated bool/Reason` 或删除；`ManualApproveWork` 与 `package.merge` 都须拒绝失效记录）；不增加自动轮次（不写 `pkg.ReworkRounds`，不调用 `startReworkAttempt` 的额度路径）。
  4. 创建同 member 的 `StepKindResume`（不是自动 `StepKindRework` 额度路径）：同 worktree/后端 session、`Round=pkg.ReworkRounds`、`ReworkAttempt=0`、prompt 为带 reason 的人工打回指示、`ActionPlan=defaultActionPlan(...pkg.Owns...)`；入队/launch；`pkg.Status=PkgReworking`。完成走 `finishStep` 默认（有 `WorkPackageID`）→ `PkgAwaitingReview` + `CodeVersion++`，不消耗自动轮；之后只由真实新 review 决定。
  5. 崩溃/重放：`PendingManualRework` 落盘；重启后先核对所有取消步骤/stop facts，只有满足条件才继续；未满足则停在等待/NeedsHuman，不收尸式自动重跑。
- 真实安全依赖 P3 的 `AgentRunner` 返回 `StopFacts`/`Delivered`（见 HANDOFF D4）；没有 P3 时只能用脚本 Runner 的 StopFacts 夹具测试，不能把该命令接到需要真实停止证据的生产路径。
- 测试（P4d）：`TestRetryReworkCardEnabledOnlyWhenRetryable`、`TestManualReworkWaitsForSettledScopesAndDoesNotConsumeAutoRound`、`TestManualReworkCancelsInFlightWriterViaEngineBeforeStartingResume`、`TestManualReworkRejectsAbandonedUnknownScope`、`TestManualReworkRejectsPublishedCandidateWithoutFixBase`。

---

## 4. 数据模型、命令与接口

### 4.1 Engine 只读卡片模型（建议签名）

放在 `internal/engine/cards.go`；`Projection.Cards []Card`。所有字段都是只读快照，不暴露 `ReviewGate` 内部指针或原始敏感事件。

```go
const (
	CardKindQuestion = "question"
	CardKindReview   = "review"
	CardKindApproval = "approval"
	CardKindMerge    = "merge"
	CardKindAbandon  = "abandon"
)

type Card struct {
	ID        string // 稳定、按候选/请求版本区分；变化后绝不改绑旧卡
	Kind      string
	SessionID string
	RunID     string
	PackageID string // review/approval/merge
	StepID    string // question/abandon
	MemberID  string // question=提问人；abandon=步骤成员；review=审阅者/被审阅成员按字段
	Status    string // 各 Kind 的状态，见下
	Blocking  bool
	Title     string
	Summary   string
	Reason    string // 不可操作/降级/最新结果的真实原因
	Question  *QuestionCardData
	Review    *ReviewCardData
	Approval  *ApprovalCardData
	Merge     *MergeCardData
	Abandon   *AbandonCardData
	Actions   []CardAction // P4a 空；P4b/P4c/P4d 按 claims 填充
}

type CardAction struct {
	Action      string // "answer"/"abandon"/"approve"/"merge"/"retry"/"rework"
	Label       string
	CommandKind string // "questions.answer"/"stop.abandon"/"manual.approve"/"package.merge"/"rework.retry"/"manual.rework"
	Enabled     bool
	Reason      string // Enabled=false 时的真实原因
	Dangerous   bool   // 必须显式确认（reason/ReviewedDiff/二次点击）
}

type QuestionRequest struct { // 持久在 RunState.Questions
	ID             string         // 即 RequestID，稳定：q-<sha256(runID|stepID|digest)[:16]>
	StepID         string
	MemberID       agent.MemberID
	Digest         string         // QuestionsDigest(raw)
	Questions      []agent.Question
	Blocking       bool
	Status         string         // pending | answered | superseded
	Answers        map[string]string
	AnswerActionID string
	AnswerStepID   string
	CreatedAt      time.Time
	AnsweredAt     time.Time
}

type QuestionCardData struct {
	RequestID        string
	Digest           string
	Questions        []agent.Question
	Answers          map[string]string
	Answered         bool
	AnsweredActionID string
	AnswerStepID     string
	CanAnswer        bool
	AnswerReason     string
}

type ReviewCardData struct {
	PackageID    string
	ArtifactSHA  string // ApprovedSHA；失败/in-progress 用 ReviewCandidateSHA
	ReviewMember string
	RuleDigest   string
	Verdict      string // pass | fail | incomplete | need-human | unknown
	Summary      string
	Issues       []agent.Issue
	ReviewPassed bool
	Gate         GateProgress
}

type GateProgress struct {
	Known        bool
	Status       string // approved | incomplete | blocked | need-human | unknown
	Complete     bool   // 仅真实收齐+approved+canPublish 才 true
	Approved     bool
	Reason       string
	MissingShards []string
	FailedShards  []string
	HumanShards   []string
	Shards       []ShardProgress // Known=false 时必须为空（不能显示 0/N）
}

type ShardProgress struct {
	ShardID     string
	Member      string
	RequiredAC  []string
	State       string // pending | missing | valid | invalid-human | rejected
	Retries     int
	Diagnostic  string
	// 不含 Raw/Result 原文
}

type ApprovalCardData struct {
	PackageID      string
	CandidateSHA   string
	GateComplete   bool
	GatePass       bool
	ManualOnly     bool
	EvidenceRequired bool // 人工接管必须显式 ReviewedDiff；完整 gate 则无需
	BlockerBlocked bool // gate/LastIssues 有 blocker → 不允许 manual.approve
}

type MergeCardData struct {
	PackageID       string
	CandidateSHA    string // PendingCandidateSHA / ApprovedSHA
	ExpectedDigest  string // PendingDigest；空表示未登记
	Pending         bool
	ManualOnly      bool
	MergeCommit     string
	Published       bool
	WorkMode        string // manual
}

type AbandonCardData struct {
	StepID       string
	MemberID     string
	StepStatus   string
	StopProven   bool
	Abandoned    bool
	Warning      string
	ScopeIntentID string
	UnknownScopes []string
}
```

**字段/来源/持久化表**

| 卡 Kind | 何时发出 | 关键字段来源 | 持久/重开行为 |
| --- | --- | --- | --- |
| `question` | `RunState.Questions` 中 `pending` 或刚 `answered`（保留可追踪）；`superseded` 可不发或只显示「已过期」 | `QuestionRequest`；Digest=QuestionsDigest(raw)；Blocking=任一 blocking | RunState.Questions 随 engine-state.json 持久；重开仍显示待答/已回答；`AnswerActionID/AnswerStepID` 可对账。 |
| `review` | 有审阅证据（`ReviewPassed` 或 `LastIssues` 非空或真实 gate 有片段/裁定） | `PackageState.ApprovedSHA/LastIssues/ReviewMember/ReviewPassed`；`ReviewGate.Progress()/Decision()`；`RuleDigest=sess.RulesDigest` | 结论字段 durable；分片进度仅内存。重启/候选变化 → `Gate.Known=false`、Shards 为空、原因明确；`ReviewPassed/ApprovedSHA` 仍显示为历史结论但不假称「当前分片已收齐」。 |
| `approval` | `work=manual`、`PkgNeedsHuman`/缺片/过期/need-human、存在 `ReviewCandidateSHA`、且不是「已有完整通过待合并」 | `ReviewCandidateSHA`、`ReviewPassed`、gate `Decision`（若 known）；不得在 `PkgPassed`+pending 时同时发 approval；`work=auto` 不发 | 重开后候选来自 durable `ReviewCandidateSHA`；若缺失则卡不存在/动作 disabled 原因；人工证据落 RunState.ManualEvidenceRecords（P4c-2）。 |
| `merge` | `work=manual` 且 `PkgPassed`（已登记 pending，或 P4a 仅展示未登记）或 `PkgAwaitingAcceptance`（P4c-2）；published 时保留只读结果可另发或停止发 | `PendingDigest/PendingCandidateSHA/PendingManualOnly`、`ApprovedSHA`、`MergeCommit`、`Status` | pending 摘要与 package 字段 durable；重启后 `Gate.Known` 无关——合并凭 PendingCandidate 审计文件 + 精确 SHA/digest；P4a 未登记时明确显示不可合并。 |
| `abandon` | run 存在 `StepRunning/StepCancelling/StepInterrupted` 且 `CancelRequested` 或未证实停止（至少：cancelling/interrupted/已请求取消或有 unresolved tombstone）；不把正常 running 当等待停止 | `Step.Status/CancelRequested/StopFacts`、`RunState.Abandonments`、scope Tombstone 状态/未知项、`Abandonment` 警告 | RunState/事件持久；重开后 `Abandoned`/Warning 保留；未证实停止永远不显示为安全停止。 |

**不变量**

- `Card.ID` 不随 UI 文本或当前 HEAD 改变：例如
  `card-q-<RequestID>`；`card-review-<runID>-<pkgID>-<ArtifactSHA或NO_SHA>`；
  `card-approval-<runID>-<pkgID>-<ReviewCandidateSHA>`；
  `card-merge-<runID>-<pkgID>-<PendingCandidateSHA>`；
  `card-abandon-<runID>-<stepID>`。新候选/新问题/新请求产生新 ID，旧卡绝不静默改绑。
- 任何 `Gate.Complete/CanMerge/CanApprove` 都只能由真实字段计算；未知/丢失/读取失败一律不 true。
- `buildCards` 在 Engine loop 中只读内存（RunState/SessionState/reviewGates）；不执行 Git、不读
  Pending 文件、不调模型。需要 Git 的最终校验只在命令 handler 内做，卡片 claims 的
  `Enabled=true` 只表示「本地已知前提满足、可尝试提交，命令会完整重验」；深层失败由命令结果与刷新后的
  卡片 Reason 如实呈现（不允许 enabled 后无命令/空操作）。
- 同一 package 的 `approval` 与 `merge` 互斥：gate 完整通过且 pending 存在 → merge；否则有候选可复核 → approval。

### 4.2 生产、持久化与重开

- **问题**：`finishStep` 收集 outbox 后、步骤 done 时解析 `questions.json`。问题原文仍在
  `runs/<run>/handoff/members/<member>/questions.json`（由 `collectStepOutbox` 写权威副本）；RunState
  只存解析后的 questions+Digest（Digest 与 `ArtifactRecord.SHA256` 一致）。重开时从 engine-state.json
  恢复，不重新调模型；raw 文件可读作详情，但卡片不使用 raw 之外的文本。重复的 questions.json
  同 step 只幂等一次；新 step 的新批次把旧 pending 标 superseded。
- **回答**：`KindAnswer` 消息在原 run 的 feed 追加（确定性 ID `feed-answer-<RequestID>`，
  `refs` 含原 step、`card:`/`request:`/`digest:`/`detail:` 引用）；RunState.Questions 记录
  `answered`+ActionID+AnswerStepID。同 run 新 Step 派给原提问成员；不新建 run。
- **审阅/分片**：`ReviewGate` 不持久化（HANDOFF:128 已承认），P4 不假装能重建。持久化的是
  `PackageState.ReviewShards`（配置）、`ReviewPassed/ApprovedSHA/LastIssues/ReviewCandidateSHA`
  （结论/候选）。P4a 的新增 `ReviewCandidateSHA` 是 gated `review.submit` 实际从 writer worktree HEAD
  核验过的 cand，供卡片/人工 approve 绑定；重启后仍可用。**已收分片计数/诊断只在 gate Known 时显示**；
  重启后若还要 GateApproved，必须重新 `review.submit` 各 shard（原地重放），P4 不提供自动重收或伪造。
- **待验收**：`PendingCandidate` 审计文件本已为 `ManualApproveWork` 设计持久；P4c 在 gated
  manual pass/人工 approve 时写入，并把 digest/candidate/ManualOnly 摘要存进 `PackageState` 供卡片只读。
  重开合并读审计文件并校验当前 Git 事实；文件缺失/摘要不符即拒绝，不凭 UI 当前 SHA 合并。
- **人工证据**：`ManualEvidenceRecord` 持久化到 RunState（建议 `ManualEvidenceRecords []ManualEvidenceRecord`），
  `CountedAsAutoPass=false` 常量；审计事件 `manual-review-evidence` 和 `merge`（mode=manual）追加到
  events.jsonl；不写进 `ReviewGate` 自动通过统计。
- **卡片缓存**：workbench 不需要额外缓存；卡片来自 `eng.Projection()`（已被 Engine 串行更新）；
  `Projection` 新增 `Cards` 后 `cloneProjection` 必须深拷贝集合字段，避免外部调用修改投影内卡片。
  `M3Controller.View` 每次重新取 provider（无旧卡缓存）；读取失败清空卡片并给 Notice。

### 4.3 命令与 payload

新增常量放在 `state.go` 命令常量区（`state.go:231-263`）并在 `dispatchCommand`（`commands.go:122`）
接入。`Command.ID` 是幂等键（`handleCommand` 已有 ledger；`ExpectedVersion` 可空，P4 卡片命令不强制
os 版本，权威校验由 handler 做）。

```go
const (
	CmdQuestionAnswer = "questions.answer"
	CmdManualApprove  = "manual.approve"
	CmdPackageMerge   = "package.merge"
	CmdManualRework   = "manual.rework" // P4d
)

// 复用 feed.go 现有类型（JSON tag 不变）；Command.RunID 为准
// type QuestionAnswerPayload struct { RequestID, Digest string; Answers map[string]string }

type PackageMergePayload struct {
	RunID           string `json:"runId,omitempty"`
	PackageID       string `json:"packageId"`
	CandidateSHA    string `json:"candidateSha"`
	ExpectedDigest  string `json:"expectedDigest"`
	Confirmed       bool   `json:"confirmed"`
	Actor           string `json:"actor"`
	Reason          string `json:"reason,omitempty"`
}

type ManualApprovePayload struct {
	RunID          string `json:"runId,omitempty"`
	PackageID      string `json:"packageId"`
	CandidateSHA   string `json:"candidateSha"`
	ReviewedDiff   bool   `json:"reviewedDiff"`
	Confirmed      bool   `json:"confirmed"`
	Reason         string `json:"reason"`
	Actor          string `json:"actor"`
}

type ManualReworkPayload struct { // P4d
	RunID          string `json:"runId,omitempty"`
	PackageID      string `json:"packageId"`
	CandidateSHA   string `json:"candidateSha"`
	Confirmed      bool   `json:"confirmed"`
	Reason         string `json:"reason"`
	Actor          string `json:"actor"`
}
```

**各命令语义**

| 命令 | 复用/新增 | 关键校验 | 成功结果（CommandResult） | 失败语义 |
| --- | --- | --- | --- | --- |
| `questions.answer`（P4b） | 新增 handler；复用 `QuestionAnswerPayload`/`ValidateQuestionAnswers`/`QuestionsDigest`/`QuestionsRequest` | RunID 定位；request 当前 pending；RequestID+Digest 精确匹配；blocking 全答、选项合法、无未知 key；已回答/过期拒绝；不信任调用方其它字段 | `Accepted=true, RunID, SessionID, StepID=<新 StepID>, Status:"answered"`；`Data` 可含 requestId/digest/answerStepId | 不匹配/无效/已答 → `Accepted=false` + `ErrBadCommand`/`ErrCandidateMismatch`（或 `Status:"answered"`），无 feed/无状态变更；feed 写失败 → 同样不接受；持久化失败返回 error 并由重放对账 |
| `stop.abandon`（P4b 复用） | 现有 `cmdAbandonStop`（`commands.go:1247-1347`） | `ConfirmAbandon{Confirmed:true,Reason,Actor}`；找不到目标 tombstone/步骤拒绝；不消除墓碑 | `Accepted=true, Status:"abandoned"`, StepID；保留墓碑/锁/警告 | 缺确认/原因/actor → `Accepted=false`；无 tombstone → 拒绝；feed 失败 `Accepted=true+Warnings`（既有语义） |
| `package.merge`（P4c-1） | 新增 handler；复用 `ManualApproveWork`/`PendingCandidate`/`admitPublishScope`/`completeAutoMerge` helpers | `work=manual`；`Confirmed=true`+Actor；`PendingDigest`/`PendingCandidateSHA` 精确匹配；pending 文件存在且摘要一致；Git 祖先/审计对账；scope closed intents/Unknown；真实合并/冲突检查 | `Accepted=true, Status:"published", Data:{mergeCommit,candidateSha}`；pkg PkgPublished+MergeCommit+释放写域+依赖放行；幂等重复同 ID `Duplicate=true` | `work=auto`/过期 SHA/错误 digest/未登记 → `Accepted=false`+`ErrCandidateMismatch`（无副作用，含真实原因）；冲突/越界/未决写域 → `Accepted=false, Status:"needs-human"` 并标 pkg/run needs-human、保留现场；合并已生但状态未落盘 → error 且可对账，绝不重复 merge |
| `manual.approve`（P4c-2） | 新增 handler；复用 `PublicationManager.PublishWork(manualOnly)`/`ManualReviewEvidence`/`ManualEvidenceRecord`/`admitPublishScope` | `work=manual`；not published；候选=`ReviewCandidateSHA`；非 `ReviewPassed`；无 blocker/fail；`ReviewedDiff=true && Confirmed=true && Reason/Actor`；Git 审计/所有权/scope 通过 | `Accepted=true, Status:"awaiting-acceptance"`；登记 ManualOnly pending，写持久人工证据；**不合并、不置 ReviewPassed** | 缺证据/有 blocker/越界/冲突/非 manual → `Accepted=false` 或 needs-human；不写自动通过、不合并、不伪造 pending |
| `rework.retry`（P4d 复用） | 现有 `cmdRetryRework` | `pkg.RetryableRework && pkg.PendingRework==nil`（其内部还有 startReworkAttempt 校验） | 既有结果 `Accepted=true, StepID, Status:"rework-dispatched"` 等 | 既有：不在可重试状态、成员锁/额度等拒绝；feed 失败 `Warnings` |
| `manual.rework`（P4d 后续） | 新增 handler；复用 cancel 工具/`ManualActions` 的停止证明判据/`startManualWriterResume` | 见 §3.5；候选精确绑定、`Confirmed/Reason/Actor`、在飞步骤先取消并证明全部写域停止、不耗自动轮、已发布拒绝 | 第一次 `Accepted=true, Status:"waiting-stop-evidence"`（不启动 Writer）；满足后启动 resume → `Accepted=true, StepID, Status:"rework-dispatched"`（或分两次调用，记录 pending 状态） | 未证实停止/Unknown/Abandoned → 等待或 needs-human 并保留墓碑，不 resume；已发布未支持 → `Accepted=false` 明确原因 |

**`package.merge`/`manual.approve` 不以调用方提供的 Gate/Owns/Base/MissionDir 为准**：这些只从 Engine
`RunState`/`SessionState`/冻结规则/真实 Git/ScopeManager 推导（复用 `canonicalRunMissionRef`/
`validateRunMissionBinding`/`autoAuditBase`/`packageClosableWriterSteps`/`collectUnresolvedAutoScopes`）。
UI 只提供用户意图（CandidateSHA/ExpectedDigest/ReviewedDiff/Reason/Actor 等）。

### 4.4 幂等、actionID 与崩溃重放

- `Command.ID` 即 actionID：`handleCommand`（`commands.go:32-101`）用 `handleCommandDigest` 对
  SessionID/RunID/MemberID/Kind/ExpectedVersion/Payload 做摘要，同 ID 同内容返回首次结果+`Duplicate=true`，
  同 ID 异内容 `ErrDuplicateID`；ledger 持久化到各 run `engine-state.json` 与 `engine-ledger.json`。
- UI/Controller 为每个卡片动作生成稳定 actionID（建议 `wb-card-<kind>-<hash(kind|run|cardID|candidate/digest/answers/confirmed...)>`，
  具体格式由 workbench 与 UI 共同冻结，例如 `sha256` 前 16 hex）。同一卡同一内容重复点击得到同一 ID →
  Engine 去重；成功后 View 刷新使按钮 disabled/卡片消失。**actionID 必须覆盖被授权的绑定值**
  （candidate SHA、expected digest、request digest、answers、Confirmed/ReviewedDiff），不能只哈希 cardID；
  同 ID 不同 payload 必须报错而不是二次执行。
- workbench 的 `submitEngineCommand`（`control.go:757-765`）已处理 Engine「把 Accepted=false 失败也缓存」
  的坑：仅当 `Duplicate && !Accepted && err==nil` 时换一次性 attempt ID 重试一次；P4 卡片命令复用该
  帮助函数（保守只重试一次，成功重复仍保持幂等）。`manual.approve`/`package.merge` 属危险动作，
  重试仍可能重新执行坏结果；因此第一次若真实合并已发生但状态落盘失败，handler 必须先对账（§3.4 步骤 5）
  才允许完成，不能把「缓存失败」当成安全重做。
- 回答的二次幂等：除 ledger 外，`QuestionRequest.Status==answered` 作为业务幂等闸；同 actionID 崩溃后
  ledger 缺失时返回已记录结果，不重复写 feed/建 step；不同 actionID 拒绝。`Request.AnswerActionID`
  与 `AnswerStepID` 必须落盘。
- 合并的崩溃/重放：`PendingCandidate` 文件 + worktree 审计文件（`publication-<actionID>.json`，
  `autoAuditFileName` `publication.go:1794-1803`）+ `worktree.VerifyMergeCommit`/`IsMergedInto`
  才证明「这次 merge 真的属于本动作」；候选已是 mission 祖先但证明不了 → needs-human，不重复 merge。
  `appendPublishedMergeEventOnce` 的事件去重键应包含 `mode`/`package`/`mergeCommit`/`status`。
- feed 是业务生效后的附属：成功但 feed 失败 → `Accepted=true + Warnings`（与 P1b 一致），
  workbench 把 `Warnings` 记 `lastWarning` → `Projection.Notice`；业务失败与 feed 失败并存时不丢业务
  错误。回答的 feed 在状态提交前失败则整条拒绝（不能「问答已接受但用户消息永久缺失」而无告知）。

### 4.5 权限、人工证据、Actor 与危险确认

- 现有 `Confirmed`/`Reason`/`Actor` 只是命令字段，**不是认证**。桌面没有登录/授权系统；
  P4 建议集中定义 `Actor = "local-user"`（由 UI/workbench 显式写入 payload；Engine 只要求非空并原样
  audit），并在文档/卡片上标注「本地单用户审计标签，非安全身份」。开放问题：将来是否由
  OS 用户/会话认证提供 Actor。
- `Confirmed` 必须由用户在确认交互后由 workbench 写入 `true`；不能由默认值/自动重试设置；Engine 对
  `Confirmed=false` 一律拒绝（`stop.abandon`/`manual.approve`/`package.merge`/`manual.rework`）。
- `manual.approve` 的 `ReviewedDiff` 只能来自用户显式勾选「已复核差异」；UI 确认面板显示
  candidate SHA、review digest、Gate 缺失原因、所有权/权限提示；未勾选不得提交。
- 人工证据写入独立记录（`CountedAsAutoPass:false`），不改 `ReviewGate` 的分片结果，不生成自动
  `Pass`；`manual-only pending` 的 `ManualOnly=true` 进入 `pendingDigest`（`publication.go:647-649`），
  与完整 gate 的 pending 摘要不同；卡片/合并 feed 不称「审查通过」。
- 权限/所有权/快照/合并检查对人工路径**不跳过**：`manual.approve`/`package.merge` 都做
  `worktree.AuditDiff`（真实 base...head 与 owns）、写域 `admitPublishScope`、Unknown/取消/放弃
  屏障、只读审阅约束；人工证据只在「是否需要完整自动收齐」这一项上替代 gate。只读成员/沙箱不能
  被人工 approve 提升权限；冲突/脏工作树/非规范 mission ref 一律拒绝并保留现场。

### 4.6 Engine loop / 锁 / 阻塞：结论与最小安全路径

- **不要在命令 handler 内直接调用 `ManualActions.ManualRework`**：它只对 ScopeManager 发取消，
  不取消 `e.attempts[step].cancel`；生产路径的真实取消必须走 Engine 的 `cmdCancelStep` 逻辑。
  `ManualActions.ManualApprove` 会绕过 Engine `PackageState` 更新与 `work=auto` 冻结策略，且 scope 检查
  没有 closed intents；直接调用会出现「Git 已合并、Engine 仍 PkgPassed」或「被自己的写域挡住」。
- **可以复用 `PublicationManager`**：Engine 已有 `e.publications` 缓存（仅 loop 访问，`engine.go:127-131`），
  `cmdSubmitReviewGated`/`publishPassedPackage` 已在 loop 内同步调用 `AutoMergeWork` 并持有 60s 超时。
  P4c 的 `package.merge`/`manual.approve` 可采用同一模式：loop 内同步、`context.WithTimeout(autoMergeTimeout)`
  （`publication.go:1289`）、调用 `ManualApproveWork`/`PublishWork`、在返回前 `persistRun`/释放写域。
  `ManualActions.mu` → `PublicationManager.mu` 的锁序与 loop 无反转；但 ManualActions 的独立状态与
  Engine 状态双写不可接受，故不调用它。
- **阻塞代价**：Git merge 在 loop 内最多 60s；期间 `evCh` 的 StepEvents（含 StopFacts/进度）排队，
  不丢失但延迟；其它命令排队。这是已知自动合并已有取舍（HANDOFF:128），P4 沿用并明确记录；不要
  为了躲阻塞把 `ManualActions` 丢进 goroutine（会与 loop 状态/账本竞争）。
- **UI 线程**：`M1Engine.Submit` 是同步的；`mygo` 的 `OnClick` 回调若同步调用
  `SubmitCardCommand` → `Engine.Submit`，合并最长 60s 会冻结渲染线程。最小安全路径：
  - Engine 命令仍在 loop 内同步执行并持久化（语义/对账简单、单写者）。
  - workbench/UI 的卡片动作入口（`defaultM3Actions` 接线的合并/人工放行回调）在**非渲染 goroutine**
    提交并记录「进行中/提交结果」；`M3Controller.View` 由既有 400ms rev ticker 刷新；动作期间按钮
    disabled 并显示「正在提交…（等待 Engine 合并结果）」，不本地标 published。P4a/P4b 的快速命令
    （answer/abandon）可先同步，但接口保持一致。测试可同步调用控制器方法（controller 方法本身
    不假设 UI 线程；goroutine 包装只在 `mygo` 默认 action 层）。
  - 若团队不接受 loop 阻塞，则应另立 P5 任务把合并改为「持久化合并意图 + 后台 worker + 回传事件」，
    不要在本切片内用 goroutine 调 ManualActions 规避。
- 锁顺序提醒：`M3Controller` 现有代码持 `c.mu` 调 provider/`View` 的路径（`m3.go:1115+` 先取投影、
  后拿 c.mu）应保持；卡片 provider 读取在取 `c.mu` 前/后都要避免与 workbench `submitMu` 形成反向
  等待。最省事：`View()` 照旧先读 `eng.Projection()`/provider 快照，再进 `c.mu` 合并草稿/通知。

---

## 5. UI 方案（M3 / mygo-antdesign）

### 5.1 数据接口与接线

```go
// ui/m3.go（可选接口；与 M3SessionFeedProvider 等并列）
type M3CardsProvider interface {
	M3Cards(sessionID string) ([]CardView, error)
}

// ui/cards.go（新卡片视图；旧 QuestionCard/ReviewCard/ChatInbox 保留兼容）
type CardView struct {
	ID, Kind, SessionID, RunID, PackageID, StepID, MemberID string
	Status   string
	Blocking bool
	Title, Summary, Reason string
	Question *QuestionCard // 扩展：CardID/Status/CanAnswer/AnswerReason
	Review   *ReviewCardView
	Approval *ApprovalCardView
	Merge    *MergeCardView
	Abandon  *AbandonCardView
	Actions  []CardButton // 复用并扩展 CardButton{Dangerous bool}
	DraftAnswers map[string]string // 仅 UI 草稿 overlay
}
```

- workbench 实现 `M3CardsProvider`（`internal/workbench/cards.go` 新；`backend.go` 的编译期断言块
  `66-74` 增加断言）。映射只按 Engine `Projection.Cards` 字段原样；未知/缺失 session 返回空；不读
  feed/事件拼卡；不把 `LocalEngine` 塞进实现。
- `M3Controller.View`：`provider, ok := c.eng.(M3CardsProvider)`；有则调用，`err != nil` 时
  `v.Cards=nil` + 把错误写入 Notice（与 feedNotice/notice 合并），**不回退旧卡**；返回的卡按
  ID 去重、保持 provider 顺序（Engine 顺序：question → abandon → approval/merge → review，或固定排序）。
- 旧 `LocalEngine` 不实现接口 → `v.Cards` 为空 → mygo 不渲染卡片区；现有 M3/M1 测试保持不变。
- `M3Actions` 新增回调（名字可微调，需在实现前冻结）：
  `SetCardAnswer(cardID, questionID, value)`, `SubmitCardAnswer(cardID) bool`,
  `CardAction(cardID, action)`, `SetConfirmReason(text)`, `SetReviewedDiff(bool)`,
  `ConfirmCardAction(cardID, action) bool`, `CancelCardConfirm()`；`defaultM3Actions` 全部接到
  `M3Controller` 对应方法（nil 时保持原样）。卡片动作的 Engine 提交走 `CardCommandSink`
  （workbench 实现）；不是 `M1Engine.Submit(ui.Command)` 的 Fields 拼接。
- 控制器持 `cardDrafts map[cardID]map[questionID]string`、`pendingConfirm *CardConfirmView`；
  `resetSessionViewLocked`/`SelectSession` 时清空；`View` 叠加 `DraftAnswers`/`PendingConfirm`；动作
  进行中状态（如 `cardBusy cardID/action`）用于禁用重复点击；`M3View` 增 `CardConfirm`
  （或扁平 `PendingConfirm`）供渲染；`Notice` 承载命令错误/警告。

### 5.2 渲染位置与形态（mygo-antdesign）

- 在 `renderM3ChatPanel`（`mygo.go:864-900`）的成员头像条之后、`ant.Card("群聊消息流")` 之前渲染
  `renderM3Cards(v, actions)`；仅 `len(v.Cards)>0` 时调用/显示，空时完全不建节点（避免「空卡片」）。
- 每卡一个 `ant.Card(title, ...)`，左上 `Kind`/状态 `ant.Tag`（question=蓝/黄、review=按结论、
  merge=主色、abandon=警告、approval=警告），`Blocking` 用 `ant.Tag`「阻塞」；`Summary/Reason`
  用 `ant.Paragraph`，issue/选项用普通行/小列表，不做大段 HTML；长正文沿用现有折叠或
  `ShouldCollapse` 风格（卡片一般短）。
- 危险动作的 `Dangerous=true` 按钮默认显示副文案「需确认」；禁用按钮渲染 `ant.Disabled(true)` +
  下方 `ant.Paragraph("不可用："+reason, ant.TextSecondary())`（或 `Button` 的 reason 提示），
  不能只禁不说明。未知/未声明动作不渲染（服务端只下发真实 actions）。
- 卡片视觉/文案不承诺真实状态：`Gate.Known=false` 时显示「分片收齐进度未知（重启/候选变更，需重收）」，
  不显示「0/2」；`ReviewPassed=false` 的 manual 卡不显示「审查通过」；`Merge.Published=false`
  不显示「已合并」；`StopProven=false` 显示「停止未证实，写域仍阻断」。

### 5.3 各卡片交互

- **question（P4b 可输入）**：显示每题 `text`、blocking 标记；有 `options`：每个选项一个按钮
  （选中态来自 `DraftAnswers[qID]`；点击 `SetCardAnswer`）；无 options：`ant.TextInput`/`TextArea` +
  `OnChange` 写草稿；卡片底部「提交回答」按钮：`CanAnswer && Status=="pending"` 才 enabled，
  disabled 显示 `AnswerReason`；点击 `actions.SubmitCardAnswer(cardID)`（controller 校验
  `QuestionCard.ValidateAnswers`，组装 `{requestId,digest,answers}`，生成稳定 actionID，经
  `CardCommandSink` 发送）。提交成功清空该卡草稿，不本地写 answered/user 气泡（权威 feed + 新 View
  体现）；失败保留草稿并显示 Notice。已回答卡只展示 `Answers`（只读），重复提交按钮不出现/enabled=false。
  自由文本答案进 `answers[qID]`，未经 trim 原文写入 feed/请求状态（校验用 trim 比较选项）。
- **review（只读）**：显示 `ArtifactSHA`（短显示 + 完整可复制文本）、`ReviewMember`、`Verdict` 标签、
  `Summary`、`Issues`（`severity | file:line | title | ac`，不执行正文）；有 gate 时显示逐 shard 状态
  （member/state/diagnostic/retry）与 `Missing/Failed/Human`；`Known=false` 显示未知说明；**无按钮**。
- **approval（P4c-2 可操作）**：显示 candidate SHA、Gate 缺片/need-human 原因、是否需要人工证据；
  按钮 `approve`（label「人工复核放行」；`Dangerous=true`，点击后进入确认面板：ReviewedDiff 复选 +
  Reason 输入 + 候选 SHA 展示；二次确认后发 `manual.approve` 的 payload）；按钮 `rework`（P4d 才启用，
  否则 disabled 带原因）；`CanApprove=false` 时禁用并显示 `Reason`（如 work=auto/有 blocker/无候选/
  已发布）。成功后卡刷新为 merge（pending digest）；失败保留卡并 Notice。
- **merge（P4c 可操作）**：显示 `CandidateSHA`、`ExpectedDigest`（短）、`ManualOnly`、`WorkMode`；
  若未登记 pending → disabled + 原因；若 published → 显示 `MergeCommit` 只读；未发布时按钮 `merge`
  `Dangerous=true`，确认面板展示精确 SHA/digest 并要求二次点击/输 reason（Confirm 字段由 controller
  在确认后设 true）；提交 `package.merge`。合并进行中按钮 disabled +「正在提交…」；成功后从新 View
  显示 published+merge commit（不本地改状态）；冲突/needs-human → Notice + 卡刷新真实 Reason。
  不做「乐观合并」。
- **abandon（P4b 可操作）**：显示 step/member/status、`StopProven` 标签、`Warning`、`UnknownScopes`；
  按钮 `abandon`（label「放弃等待」`Dangerous=true`）→ 确认面板必填 Reason、提示「保留墓碑/写域阻断，
  不等于停止证实」；二次确认发 `stop.abandon`（`Confirmed:true, Actor:"local-user", StepID`）。
  已 Abandoned 只读显示 Warning；`StopProven=true` 时不鼓励放弃（仍可显示只读状态）。
- **不复用全局 `DraftInput`/`SubmitInput` 承载问答**：`DraftInput` 是会话级单一输入框，
  `M3Controller.SubmitInput`（`m3.go:660-712`）在 run running/cancelling 时拒绝，不能表达多卡多题；
  P4 用 `cardDrafts[cardID][qID]` + 新 `SetCardAnswer`/`SubmitCardAnswer` 回调，提交走 `CardCommandSink`
  的 `questions.answer`；`DraftInput` 只继续服务普通消息输入，二者互不改写。
- **P4d review/approval 上的 retry/rework**：只有 `pkg.RetryableRework && PendingRework==nil` 的
  `retry` enabled（`rework.retry`）；`rework` 见 §3.5；step 详情 retry/rework 继续 disabled 并保留
  P2 的原因，不因为卡片上线而变成 enabled 空操作。

### 5.4 危险确认实现

- 推荐**控制器管理的二次确认**（不直接依赖弹层控件，纯逻辑可测）：第一次点击危险动作只调用
  `CardAction(cardID, action)` → controller 校验最新 View 中该 `CardAction` enabled，设置
  `pendingConfirm{CardID, Action, CandidateSHA, ExpectedDigest, Reason:""…}`；`View.CardConfirm` 非空时
  渲染确认区（`ant.Alert` 警告 + `ant.TextArea` Reason 信号 + `ant.Checkbox` ReviewedDiff 信号 +
  「确认」`ant.Button` +「取消」）。确认按钮调用 `ConfirmCardAction(cardID, action)`；controller 从
  最新 View 重查 card/action/claims 与绑定值（防止确认期间状态变化），校验必填字段，补齐
  `Confirmed:true`、Actor，生成 actionID 后发送。`CancelCardConfirm` 清除；切换会话清空。
- 也可以换成 mygo-antdesign 的 `ant.Confirm(open, title, opts...)` / `ant.Modal`（库中
  存在 `ant.Confirm`/`ant.Modal` 于 `ant/feedback.go:252/707`）；但模态的 open 信号/回调要自己维护，
  为减少窗口级测试与状态分叉，P4 先用控制器内联确认面板（无真窗也可测）。
- **确认字段不是 UI 文案的一部分**：`ReviewedDiff` 只能由真实复选信号写；`Reason` 由输入框原文传入；
  `Confirmed` 只在二次确认回调里设 true；取消/关闭确认不发任何命令。默认/超时/重渲染不得自动确认。

### 5.5 无卡片、失败、重开、切换会话

- `LocalEngine` / 无 provider：不渲染卡片区；M3 行为与现有完全一致。
- provider 返回 `nil/空`：不渲染；不显示占位空卡。provider error：空卡片 + Notice（真实错误），
  不回退旧卡/不合成卡。卡片读取不调用模型、不写 feed。
- 重开：`M3Controller.View` 每轮走 fresh provider；问题卡来自 RunState.Questions，审阅/合并来自
  PackageState+Pending 摘要，abandon 来自 RunState；不依赖本地 caches。`SelectSession`/`OpenWorkspace`/
  `NewSession` 调 `resetSessionViewLocked` 清卡片草稿/确认；旧会话卡不再显示。
- `M3Controller.View` 当前先 `p := c.eng.Projection()` 再 provider（workbench 可再读一次 projection）；
  卡片应与当前投影版本一致；若 provider 读到更新的版本也可接受，禁止缓存旧卡。测试用同步 fake。

### 5.6 workbench 命令映射与 cmd 依赖

- `internal/workbench/cards.go` 实现：
  - `M3Cards(sessionID)`：读 `b.eng.Projection().Cards`，过滤 `SessionID`，逐字段映射为 `ui.CardView`；
    不调用 Git/模型，不伪造；无卡返回空。
  - `SubmitCardCommand(ctx, cmd ui.CardCommand) (ui.CardCommandResult, error)`：允许
    `questions.answer`/`stop.abandon`（P4b）、`package.merge`/`manual.approve`（P4c）、
    `rework.retry`/`manual.rework`（P4d）等白名单；`cmd.ID` 为空/未知 Kind → `ErrCommandNotWired`；
    `b.submitMu.Lock()`；`engine.Command{ID: cmd.ID, SessionID: cmd.SessionID, RunID: cmd.RunID, Kind: cmd.Kind, Payload: cmd.Payload}`；
    `res, err := b.submitEngineCommand(...)`；`finishCommand`/`commandFailure` 语义；`res.Warnings`
    记录到 `lastWarning`；返回 `ui.CardCommandResult{CommandID: res.CommandID, Accepted: res.Accepted,
    Duplicate: res.Duplicate, Status: res.Status, Reason: res.Reason, Warnings: res.Warnings}`。
    不本地更新任何业务状态；错误原样带 Status/Reason。`CardCommand` 的 `SessionID` 必须由 controller
    填当前 active session（Engine 以 RunID 权威）。
  - 现有 `Submit(ui.Command)` 白名单不因 P4 扩张（卡片命令走独立方法），保持 P2 `retry/rework` 等
    在旧路径仍 `ErrCommandNotWired`，直到 P4d 明确映射；`M3StepActionEngine` 仍不实现（详情 retry/rework
    保持禁用），避免「详情打回」和「package 人工打回」语义混淆。
- **入口映射**：`M3Actions`（mygo 控件回调）→ `M3Controller` 卡片方法 → `CardCommandSink.SubmitCardCommand`
  （workbench）→ `engine.Command{ID, SessionID, RunID, Kind, Payload}` → Engine loop。P4 **不新增**
  `ui.Command` 的 Fields 编码，也不让 `DetailCommand`/`M3StepActionEngine` 承载 package 级人工动作：
  `ui.Command`/`M1Engine.Submit` 继续保持 P2 已接线的控制面集合；`DetailActionRetry`/`DetailActionRework`
  继续由 `stepDetailClaims` 禁用；`rework.retry` 仅由 P4d 的卡片 `retry` 动作走 `CardCommandSink`；
  `manual.rework` 未来也只由卡片动作进入。这样不会把「step 重试」与「package 人工打回」混为一个入口。
- **与 P2 约束的关系**：P2 `SubmitInput`/`continueSession` 在会话仍有 in-flight run 时拒绝、且只允许
  只读默认成员续聊（`control.go:573-637`）；P4b 的 `questions.answer` 不调用 `SubmitInput`，它由
  Engine handler 校验问题请求本身、要求提问成员为冻结只读成员并用其绑定续步；P2 的普通输入/取消
  路径不变。`stop.abandon` 是独立命令，不依赖 `cancel`；P2 `cancel` 仍只走 `step.cancel`。若启用
  「blocking 问题阻断普通 continue」，是在 Engine `cmdContinue` 层做，workbench/UI 只显示真实拒绝原因。
- `cmd/coagents` 的 `-backend engine` opt-in 属 P2，P4 不修改 `cmd/`。P4a/P4b 可在 workbench 测试
  与未来 backend 中工作；默认产品路径仍 LocalEngine，因此 P4 的验收不得声称真桌面已显示卡片。
  实际产品可用需要：P2（workbench→Engine 命令、opt-in、draft/续聊）+ P3（真实 Runner）→ P4 卡片的真实
  数据。P4 的本地测试只需真实 store/git/脚本 Runner，不需要真模型/真窗口。

---

## 6. 测试矩阵（无真模型/真窗口；真实 store/git/脚本 Runner）

> 以下是实现时应新增/更新的测试与夹具，**不是已通过结果**。每个切片先写行为断言（真实红），再实现到绿；
> Engine 用例使用真实 `store`、真实 `git`、脚本/夹具 Runner（可复用 `auto_merge_test.go` 的
> `autoMergeEnv`/`autoWriterRunner`/`autoShardSpecs`/`autoSubmitLegacyReview` 风格）；不调用真实模型、
> 不打开窗口。UI 层以 `M3Controller`/纯 projection 测试为主；不做真窗口断言。

| 切片 | 层/文件 | 代表测试（建议名） | 断言要点 |
| --- | --- | --- | --- |
| P4a | engine `cards_test.go` | `TestCardsQuestionParsedFromOutboxAndPinnedToDigest` | 真实 Runner 写 `outbox/questions.json` → 权威 handoff 收集 → RunState.Questions pending；Digest==QuestionsDigest(raw)==ArtifactRecord.SHA256；卡含全部问题/选项/blocking；卡 ID 稳定；同一 step 重放不重复。 |
| P4a | engine `cards_test.go` | `TestCardsQuestionInvalidMarksNeedsHumanWithoutCard` | 坏结构（重复 ID/空 text）→ 无卡、needs-human 真实原因、无假「待答」。 |
| P4a | engine `cards_test.go` | `TestCardsReviewProgressNeverClaimsCompleteWithoutGate` | 两个必审 shard 只提交一个 → review 卡 Known=true、1/2、非 complete、merge/approve 不 enabled；`review.submit` 全 pass 后 complete 才 true。 |
| P4a | engine `cards_test.go` | `TestCardsGateProgressUnknownAfterRestart` | 同一 store 重建 Engine：新卡 `Gate.Known=false`、Shards 为空、Reason 明确；不显示 0/N/已收齐；已 durable 的 pass 字段仍如实；无自动模型调用。 |
| P4a | engine `cards_test.go` | `TestCardsPinnedToCandidateAndDoesNotRetarget` | 新 candidate 后旧卡 ID/Artifact 不再出现或新 ID 绑定新 candidate；不能把旧 pass 挂到新 HEAD；work=auto 不发人工 merge 动作。 |
| P4a | engine `cards_test.go` | `TestCardsAbandonReflectsUnprovenStop` | 取消/中断/放弃事实映射正确；`StopProven=false` 不显示安全停止；Warning 保留。 |
| P4a | workbench `cards_test.go` | `TestBackendM3CardsFiltersSessionAndPreservesFields` | 真实 Engine 两会话卡只返回目标 session；字段（ID/Kind/Status/Blocking/疑问/审阅/gate/merge/abandon）原样；未知/草稿/空 session 返回空；不读/改 feed、不调模型。 |
| P4a | workbench `cards_test.go` | `TestBackendM3CardsNoProviderForLegacyAndNoFakeCards` | Backend 实现编译断言；无卡数据不合成；旧 `Submit` 未接线命令仍拒绝且状态不变。 |
| P4a | ui `m3_p4_cards_test.go` | `TestM3ViewUsesCardsProviderOnlyWhenPresent` | fake provider 返回卡 → View.Cards 完整；provider error → 空卡+Notice、不回退旧卡；无 provider（LocalEngine fake）→ Cards nil、旧视图测试全过；卡片排序/去重。 |
| P4a | ui `m3_p4_cards_test.go` | `TestM3CardsClearedOnSessionSwitch` | `SelectSession`/`OpenWorkspace`/`NewSession` 清空卡片草稿/确认；旧卡不泄漏到新会话。 |
| P4b | engine `questions_answer_test.go` | `TestQuestionAnswerBoundToRequestDigestAndValidatesBlocking` | 错 RunID/RequestID/Digest、缺 blocking、非法 option、未知 key → 拒绝且零变更；合法 → 一条 KindAnswer（Author=user、正文含答案原文）、request answered、同 run 新 Continue step（同成员/session/worktree/handoff）、无新 run；完成后下一问题批次 supersede 旧 pending。 |
| P4b | engine `questions_answer_test.go` | `TestQuestionAnswerIdempotentLedgerAndReplay` | 同 ID 同 payload `Duplicate=true` 仅一次 feed/step；同 ID 异 payload `ErrDuplicateID`；不同 ID 回答已答 request 拒绝；模拟 ledger 丢失但 run answered+AnswerActionID 相同 → 幂等返回；重启后 pending 仍可答、answered 状态保持。 |
| P4b | engine `questions_answer_test.go` | `TestQuestionAnswerFeedFailureDoesNotAccept` | 真实坏 feed/不可写：不标 answered、不建 step、返回 Accepted=false；坏日志不被续写（沿用 P1b 语义）。 |
| P4b | engine `questions_answer_test.go` | `TestPendingBlockingQuestionBlocksContinue`（若采纳） | 存在 pending blocking 时普通 `session.continue` 拒绝且不建 run；回答接受后可继续；非 blocking-only 不阻断（或按最终决定断言）。 |
| P4b | engine `manual_test`/`questions_answer_test.go` | `TestAbandonCardUsesExistingStopAbandonWithConfirm` | 不带 Confirmed/Reason/Actor → 拒绝无变更；二次确认 → 复用 `cmdAbandonStop` 的 tombstone/Abandonment/事件/feed/警告齐全；不释放写域。 |
| P4b | workbench `cards_test.go` | `TestBackendSubmitCardCommandPreservesIDAndMapsAnswer` | 真实 Engine：`M3CardsProvider` 卡+controller 输入 → `SubmitCardCommand` 发送 `questions.answer`/`stop.abandon`；CommandID 保持；`Accepted=false`/err 带 Status/Reason；未知 Kind 仍 `ErrCommandNotWired` 且不改 Engine；`Warnings` 进 Notice。 |
| P4b | ui `m3_p4_actions_test.go` | `TestM3QuestionAnswerUsesCardBoundValuesAndStableActionID` | fake `CardCommandSink`：提交 payload 始终取卡自身 RequestID/Digest，忽略伪造；相同答案重复点击同 ID（去重）；disabled/已答/过期不发命令；失败保留草稿/不本地标 answered；成功清草稿且不本地追加 user 气泡（权威 feed 刷新）。 |
| P4b | ui `m3_p4_actions_test.go` | `TestM3DangerousCardActionRequiresSecondConfirm` | 第一次 `CardAction("abandon")` 不发命令只置 `CardConfirm`；无 reason/未确认不能提交；确认期间卡片 claims 变化/禁用则拒绝；`CancelCardConfirm` 清零且无命令。 |
| P4c-1 | engine `manual_merge_test.go` | `TestManualModePassRegistersPinnedPendingCandidate` | 真实 store/git/脚本 Runner + ReviewShards + work=manual：gated pass → `PkgPassed`、`ReviewPassed`、`ApprovedSHA`、`PendingDigest` 非空、`PendingManualOnly=false`、pending 文件写入、mission 未移动（旧 `TestManualWorkReviewPassStaysPassedWithoutMerge` 仍过）。 |
| P4c-1 | engine `manual_merge_test.go` | `TestPackageMergeMergesExactCandidateAndReleasesDependents` | `package.merge` 需 `Confirmed/Actor`；错误 SHA/digest/未登记拒绝且状态不变；精确确认 → 真 `--no-ff` merge commit（parents=mission HEAD & candidate、tree 核验），pkg `PkgPublished`/`MergeCommit`，写者 scope 释放，依赖包随后可经真实路径通过/合并，feed 含 manual merge 真实 merge SHA。 |
| P4c-1 | engine `manual_merge_test.go` | `TestPackageMergeReopensFromDurablePendingWithoutGateMemory` | 通过后重建 Engine（gate 内存丢失）：merge 卡 `Gate.Known=false` 但仍凭 durable pending+精确 SHA 可合并；不凭记忆中的 gate 假称收齐；合并仍做当前 Git/scope 校验。 |
| P4c-1 | engine `manual_merge_test.go` | `TestPackageMergeConflictAndUnsettledScopeKeepWork` | 冲突/脏/越界/unresolved/Unknown stop → needs-human、无 MergeCommit、不释放写域、保留 pending/现场；陈旧 SHA/digest、work=auto 拒绝；`package.publish` 旧行为保持。 |
| P4c-1 | engine `manual_merge_test.go` | `TestPackageMergeCrashReplayReconcilesAndNeverMergesTwice` | 真实合并发生但 Engine 状态未落盘（模拟重启/重放）：同动作按 pending/worktree 审计+parents/tree 对账补状态或 needs-human，绝不第二次 merge；外部合入（无证明）拒绝。 |
| P4c-1 | ui/workbench | `TestM3MergeActionShowsExactSHAAndNeedsConfirm` | merge 卡只有 `CanMerge` 时按钮 enabled+原因；确认面板展示 exact candidate/expected digest；`Confirmed` 仅二次确认置 true；进行中/失败/成功状态来自刷新；不本地发布。 |
| P4c-2 | engine `manual_merge_test.go` | `TestManualApproveRequiresEvidenceAndRecordsManualOnly` | 缺 ReviewedDiff/Confirmed/Reason/Actor → 拒绝；合法 → 登记 `PendingManualOnly=true`、`Status=PkgAwaitingAcceptance`、`ReviewPassed=false`、`ManualEvidenceRecords` 有 `CountedAsAutoPass=false`；不 merge；之后 `package.merge` 可发布但 `ReviewPassed` 仍 false、feed 不称审查通过。 |
| P4c-2 | engine `manual_merge_test.go` | `TestManualApproveRejectsBlockerOrOwnershipViolation` | gate blocker fail/work=auto/越界 owns/未闭合写域 → 拒绝不登记、不合并；人工证据不绕过权限/范围/冲突；已发布/无 `ReviewCandidateSHA` 拒绝。 |
| P4c-2 | engine `manual_merge_test.go` | `TestManualApproveCannotPoseAsAutomaticPass` | gate `Decision`/自动统计不因 manual approve 变化；`Source=manual` 不能作为 gate 自动 pass；仅 `ManualOnly` pending；重启后证据/字段持久。 |
| P4d | engine `manual_rework_test.go` | `TestRetryReworkCardEnabledOnlyWhenRetryable` | 只有 `RetryableRework && PendingRework==nil` 时 retry enabled；否则 disabled+真实原因；成功走 `cmdRetryRework`，不误触发别的包/run。 |
| P4d | engine `manual_rework_test.go` | `TestManualReworkWaitsForSettledScopesAndDoesNotConsumeRound` | 在飞写者先经 Engine 取消 + StopFacts 实证；未证明前绝不建 resume step；证明后同 member resume（不增 `ReworkRounds`）；`Abandoned`/Unknown 永远阻断；已发布候选无 fix base 明确拒绝。 |
| 贯穿 | store/engine | `TestP4PersistedStateSurvivesReopen`（可并入上述） | 真实 store 重开：QuestionRequest/PendingDigest/PendingManualOnly/ManualEvidenceRecords/ReviewCandidateSHA 全保留；ReviewGate 进度明确丢失；不自动重跑模型/合并。 |

**执行建议（实现后）**

- 按切片只跑相关 `-run '^Test...$'` 先确认实际 RUN/PASS；再做 `go vet ./internal/engine ./internal/workbench ./internal/ui`、
  `CGO_ENABLED=0 go test ./internal/engine ./internal/workbench ./internal/ui -count=1`（Windows 本机 engine 全量较慢，
  外部负载下可能需隔离复跑）。
- 普通测试不得调用真实模型、不打开真窗口；`m3.real-window`/`m1.real-*` 仍按 HANDOFF 走授权采集，P4 不填产品门。
- 真桌面验证另行：P2 opt-in + P3 Runner 后在授权窗口验证卡片输入/确认/禁用原因/持久重开；本地单测不证明真窗。

---

## 7. 风险、开放产品问题与明确不做

### 7.1 风险与已知限制（必须写进验收说明）

- **ReviewGate 内存态**：重启/候选变更后分片进度未知；P4 不保存分片原文/结果，不把 `ReviewPassed`
  历史当当前收齐。要重启后自动合并/人工 approve 不依赖人工复核，只能重新提交全部分片；更彻底的
  「分片收据持久化」是 P5/P6 工作（需要原始 review 的持久化/校验与重放语义，风险高）。
- **ManualActions 状态与 Engine 状态双写**：P4 不把 `ManualActions` 接为生产状态机；`ManualActions`
  的 autoRounds/evidences 内存与 `PackageState` 不互为权威。P4d 若调用其停止证明 helper，只复用
  **纯判据**（`EvaluateStopProof`/墓碑核验），不要复用它的 RPC 结果状态。
- **人工合并与自动路径并发**：`work=manual` 下自动合并不执行；`work=auto` 不提供人工绕过，避免两边
  争同一 mission HEAD。若未来允许「auto 失败后人工接管」，必须用同样的 mission HEAD 基点/动作审计
  对账，另立任务。
- **loop/UI 阻塞**：真实 Git 合并在 Engine loop 内最长 60s；UI 必须避免在渲染线程同步等（§4.6）。
  `Engine.Submit` 无 ctx 取消；`CardCommandSink` 的 ctx 不能在等待中取消 Engine 合并，UI 只能提示
  「等待结果」。如果 UI 超时后重发同 ID，Engine 仍可能已/正在执行；依赖 ledger/对账避免二次合并。
- **一次性动作 ID 与重试**：`submitEngineCommand` 对缓存失败换新 ID 重试只适用可安全重放的操作；
  `manual.approve`/`package.merge` 必须走对账（§3.4 步骤 5）后再决定。不要让 workbench 的无条件
  `submitEngineCommand` 重试成为绕开幂等/对账的后门；P4c 实现时建议为该 helper 提供
  `allowRetryCachedFailure` 开关或在这两个 handler 内部保证失败可对账。
- **pending 文件与 Engine 状态不一致**：写入 pending 后 Engine `persistRun` 失败、或 git merge 后
  pending 保存失败，都可能留下半状态。P4c 测试必须覆盖崩溃/重放对账（§6）；卡片只读字段来自
  Engine 状态，最终合并/认账以审计文件+真实 Git 核验为准，不盲信任一单独来源。
- **Actor 无认证**：`local-user` 只是审计标签；本地任意调用者可以伪造任何 Actor。P4 不是权限系统；
  不要声称「已认证用户批准」。需要真实授权是后续安全设计。
- **Feed CardRef 未接线**：`store.FeedMessage.CardRef` 保持现状；P4 不再从 feed 消费卡片。若后续
  要在 feed 内嵌卡片链接，须同时改 `Message`/`Feed.Append`/`Feed.Read` 并加测试，不在 P4 半接线。
- **`cmdPublishPackage` 仍可被任意命令调用伪造 published**：为兼容旧测试保留；P4 workbench/UI 不
  暴露它。后续 P5/P6 应将其限制为测试/兼容层或删除，避免绕过真实 Git。P4 至少确保 `package.merge`
  与 `package.publish` 的状态/审计可区分（mode/source 字段）。
- **`e.seq` 不进恢复**：`loadFromDisk` 没有恢复 `e.seq`；P4b 的续步/卡片 ID 用确定性 RequestID 派生，
  不依赖 seq；其它既有代码的问题不在 P4 范围（可另立修复）。
- **P2 并发编辑**：`commands.go`/`workbench/backend.go`/`control.go` 正由 P2 修改；P4a 不碰
  `commands.go`，P4b/P4c 必须等 P2 收口或由主控按精确补丁合并；不要与 P2 同时提交同一文件。
- **真实窗口/模型未验证**：P4 测试都只是 local 层；`m3.real-window` 等产品门仍保持 BLOCKED，直到
  授权采集。不能把无窗 controller 测试写成真窗通过。
- **步骤人工重试的语义**：`cmdResumeStep` 只复制旧 StepSpec；`cmdRetryRework` 仅针对未消耗打回；
  二者都不等价于 package 人工打回。P4c 完成前不要为了让详情按钮 enabled 而随便映射它们。

### 7.2 开放产品决定（建议 + 影响）

| 问题 | 建议（P4 采用） | 备选/影响 |
| --- | --- | --- |
| 人工合并用新命令还是改 `package.publish` 语义 | **新增 `package.merge`，旧命令保留不用于 UI** | 改 `package.publish` 会破坏既有测试和「状态确认」语义，且要处理无 Git 的测试路径；不建议。 |
| `work=auto` 失败后是否允许人工放行/合并 | **P4 不允许；auto 路径只由真实 gate/reconciliation 收口** | 允许则需要明确「人工接管 auto」的权限与 mission HEAD 绑定、审计，另立设计。 |
| `manual.approve` 是否顺带合并 | **不合并**：先登记 `ManualOnly` pending，再由 `package.merge` 用 Confirmed 合并 | 一步合并更省点击但把「人工复核」与「合并确认」混在一个动作；设计 §5.5 要求按配置和用户确认约束合并，建议两步。 |
| 人工 approve 是否可覆盖已有 blocker fail | **P4 不允许**（只处理缺片/过期/need-human）；blocker 只能走自动打回/人工打回/后续显式决定 | 允许的话需要把「人工推翻 blocker」单独标记、强证据/审计，不能混进 `ManualOnly` 常规放行。 |
| `work=manual` 重启后是否自动重建 gate 以恢复合并 | **不重建**；已 pass 的合并靠 durable pending；未 pass 的需重收全部分片或人工复核 | 自动重收/持久化分片收据更顺滑但需要保存/校验原始 shard，风险与工作量都更大，放 P5。 |
| 问题回答后是新建 run 还是同 run 续步 | **同 run `StepKindContinue`（同成员/同 session）**；`UserInput` 以 KindAnswer 追加原 run feed | 新建 run 会让问题状态跨 run、原子持久化复杂；同 run 更符合「一问一答后继续本任务」。 |
| blocking 问题期间能否发送普通新输入 | **建议 Engine 拒绝普通 `session.continue`，要求先回答/放弃**；若团队认为限制过强可先只在 UI 提示，不阻断引擎 | 拒绝能防「绕过待答问题开新 run」；放宽需要定义 supersede/取消问题命令，P4b 最小可不做。 |
| 非 blocking-only 问题是否能空答「跳过」 | 沿用 `ValidateQuestionAnswers`：非 blocking 可留空；回答后继续并告知未答项 | 也可要求至少答一题；影响小，实现时用测试固定。 |
| 人工打回/已发布候选的修正 | **P4d 只做未发布候选 + 停止证明后的 resume；已发布拒绝**（需新 fix base/新 worktree） | 已发布打回要新修正提交、保留历史/新 judgment，风险高，放 P4d-2/P5；不能用旧 worktree 假续。 |
| 卡片动作是否需要在 UI 线程异步 | **危险/慢动作（merge/approve）走后台 goroutine + 进行中提示；answer/abandon 可同步** | 全同步会让桌面冻结；全异步则状态/错误呈现复杂；至少合并必须避免阻塞渲染线程。 |
| 是否复用 `ChatInbox` 作为卡片状态机 | **不复用**：卡片用独立只读 CardView+controller；`QuestionCard.ValidateAnswers` 作为纯表单校验可复用 | 复用 ChatInbox 需改其 Answer/Queued/local actionResult 语义并接权威 feed；风险大且它会本地标 answered（P4 不需要）。 |

### 7.3 明确不做 / 后续 P5/P6

- **不做**：全面持久化 ReviewGate 分片原文/收据；自动重建 gate；`ManualActions` 状态并入 Engine；
  `work=auto` 的人工覆盖；`main` 合回主分支（`MergeMain`）的 UI；排队投递/`ChatInbox.FlushQueued`
  接线；`ChatInbox`/feed CardRef 重构；`M3StepActionEngine` 的 step 详情 retry/rework 真实实现；
  ACP/DSH 真实模型调用与真窗口验收；多进程锁/跨进程数据根隔离；`SessionService`/`RecoveryService` 统一。
- **P5 候选**：ReviewGate 分片持久化/重放；异步 merge worker（若 60s loop/UI 阻塞成为产品阻塞）；
  CLI `run/sessions` 切 Engine 与 Publisher 等待终态；桌面+CLI 并发数据根隔离；`cmdPublishPackage`
  清理/收敛；人工接管 auto 的策略。
- **P6 候选**：默认后端切换/清理 LocalEngine/workbench 兼容层、死路径、DTO 端口、文档同步；
  `ManualActions` 库 API 是否保留/替换；`QuestionRequest`/人工证据字段的 schema 版本与迁移。

---

## 附：直接开始下一步的入口清单（供实现任务建单）

1. 先开 **P4a** 任务：读 §3.2 + §4.1 + §6 P4a。新增 `internal/engine/cards.go`，用真实
   `autoMergeEnv` 夹具写 `TestCardsQuestionParsedFromOutboxAndPinnedToDigest` 等；UI/workbench
   只读映射。验收以「重开 Gate.Known=false、无卡不渲染、legacy 全过」为准。
2. P4a 稳定后开 **P4b**：§3.3 + §4.3 `questions.answer` + §5.3 question/abandon；必须先做
   `TestQuestionAnswerBoundToRequestDigestAndValidatesBlocking` 红；`cmdContinue` 的 blocking 检查
   视开放决定（§7.2）先做/后做。
3. P2 收口后再开 **P4c-1**：§3.4 + §6；先在 `publication.go` manual 分支登记 pending 并加真实
   `TestManualModePassRegistersPinnedPendingCandidate`；再实现 `package.merge` 的 Git 合并/对账/
   scope release；不要把 `ManualActions.ManualApprove` 直接接命令。
4. **P4c-2** 独立提交：`manual.approve` 只登记 ManualOnly pending + 证据；验证 `ReviewPassed=false`。
5. **P4d** 在 P3 StopFacts 可用后另开：先 `rework.retry` 卡片映射；`manual.rework` 按 §3.5 的
   cancel→settle→resume 状态机实现并有独立停止证据测试；否则保持禁用并写明原因。