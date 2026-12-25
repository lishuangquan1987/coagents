# P7 协同工作流设计/冻结规格（Round 13，2026-12-26）

> **设计基线**：`8f47802`（`docs: hand off completed P5 engine CLI`）。本文所有 `文件:行` 证据均在该基线下核实（行号为 `read`/grep 的 1-based 行号）。
>
> **当前 HEAD 说明**：工作树 HEAD 已前进到 `c2733db`（P6，`refactor: share permission mode parsing across CLIs`）。P6 只改 `internal/driverboot` / `cmd/*`：CLI/桌面的 `COAGENTS_DSH_PERMISSION_MODES` 现由 `driverboot.ParsePermissionModes` 统一；本文引用的 engine / workbench / ui / roles / verdict / worktree 行号不受影响，本文的 P7 写集也无需改该 parser。P6 的默认后端切换评估结论不变：P7 完成前桌面保持 `-backend local` 默认，P7 能力走 `-backend engine` opt-in。
>
> **性质**：Round 13 P7 设计研究（未参与实现、未改代码）产出的可实施/可审核冻结规格。设计阶段除本文件落盘外未改任何仓内文件、未做任何 git 写操作、未启动子代理；仅运行过小型只读定向测试：`go test ./internal/roles -run '^(TestMultipleMembersKeepPerMemberBindingAndId|TestBuiltinDefaultsOverrideRestore)$' -count=1 -timeout 120s` → `ok coagents/internal/roles 0.517s`。未跑长时全包/引擎全包。

## 0. 背景、目标与验收口径

用户验收目标：

> 像 deepseek harness 一样打开一个文件夹建立工作空间，然后设置角色，每个角色下面可以选多个本机已经存在的 CLI 智能体，然后让他们协同工作。

截至设计基线，已完成 P1–P5（含 Engine 持久化事实、workbench 控制面、M3 只读/卡片/人工放行/合并/人工打回、真实驱动绑定预检、`coagents-cli run/sessions` 切 Engine）。P7 要补的缺口是：

1. **角色-多成员-多实例配置**：每个角色（尤其 coder/reviewer）可添加多个成员，并为每个成员从本机已发现 CLI 实例/模型中选择；保存覆盖、校验、生效时机、M3 入口。
2. **写角色与工作包/计划派发**：把 analyst 内置 prompt 要求的 `outbox/plan.json` 真正变成受信工作包派发；工作包 writer 用受信 `ActionPlan`（写域=owns）执行。
3. **协同闭环**：analyst 产出 spec/plan → 多 coder 成员写工作包 → 自动审阅（多 reviewer 成员）→ ReviewGate 收齐 → 人工合并（work=manual 默认）→ 依赖放行 → 下一包；并处理打回/needs-human/失败路径。
4. **不削弱 P4 安全判据**：写域、StopFacts、取消/人工打回屏障、ReviewShard/ReviewGate 收齐闸门、人工批准/合并的真实 Git 校验、冻结会话语义、只读默认角色均不得为演示放松。

**验收路径前提**：M3 的 engine 后端入口是 `coagents -backend engine`（`cmd/coagents/main.go:196-219` 用 `workbench.OpenEngineApp` + `ui.NewM3Controller(app.Backend)`）；默认 `-backend local` 仍是 LocalEngine，没有本文新增的角色配置/包派发能力。P7 的 UI 角色编辑必须是 `MembersEditable=true`（仅 workbench Backend 填）才显示；LocalEngine 不显示可成功编辑的入口，不伪造成功。

**证据口径**：本地 fake Agent / 真实 Engine / 真实 git 的测试只证明接线/拒绝/不伪造，不等于真实模型/真窗/安装验收；`m1.real-entry`/`m1.real-window`/`m1.real-install`/`m3.real-window` 仍 BLOCKED。

---

## 1. 现状与关键修正结论（5 条，Naive 接线会失败）

**总判断：没有安全或正确性上的硬障碍阻止 P7 在合理工作量内交付真实 Engine/git 的本地闭环；但“把 `enqueueReviewForPackage` 接上”远远不够，且会直接导致假通过/假合并或大量旧测试被破坏。**

### 1.1 `enqueueReviewForPackage` 不可直接作生产派审

`engine/scheduler.go:331-389` 全仓**无调用方**（只有定义；`grep enqueueReviewForPackage` 无其他结果）。并且实现本身不适合生产：

- reviewer 由遍历 `sess.Roles` map 选出（`scheduler.go:341-347`，非确定性）；
- prompt 只有“请审查工作包 … 只输出符合 schema 的 review.json”（369），没有 spec/AC/候选/覆盖要求；
- `ActionPlan` 只有 `WriteKeys{Complete:true}`，`ReadKeys` 为空（Complete=false，372-376）；
- `Cwd/Worktree` 取 `firstNonEmpty(mb.Worktree, st.Cwd)`（360-361）——reviewer 自己的 binding（通常=工作区主目录），**不是候选写者 worktree**；
- 不设置 `ShardID` / 候选轮次，不构造 `ReviewShards`，也不接入 `cmdSubmitReviewGated`。

**推荐**：删除或弃用该 helper，新增 `dispatchAutoReviews` / `submitAutoShardReview`（见 §4.6），不要复用其实现。

### 1.2 带 `ReviewShards` 的包，review step 正常完成会被判 needs-human

`finishStep` 的 `StepKindReview` 分支（`delivery.go:775-800`）在拿到 raw 后调用 `applyReview` → `applyReviewWithArtifact`；后者发现 `len(pkg.ReviewShards) > 0` 时直接：

```
pkg.Status = PkgNeedsHuman
pkg.Reason = "该包配置了审阅分片闸门，必须通过 review.submit 携带 ShardID/ShardMeta 经 ReviewGate 收齐，普通 review 不能直接通过"
```

（`delivery.go:1313-1327`，特别 1320-1327）。因此“自动派 review step + 现有归约”会让所有 gated 包停在 needs-human，**必须新增“自动 review step 完成 → 解析 reviewer 声明 → 构造 `ShardMeta` → 走 `cmdSubmitReviewGated`”的路径**（`publication.go:2278-2504`）。

### 1.3 无 `ReviewShards` 时永远到不了 enabled 的人工合并卡

- legacy `cmdSubmitReview` 不写 `ReviewCandidateSHA`（`commands.go:1262-1265`）；`ReviewCandidateSHA` 只在 gated submit 设置（`publication.go:2306`）。
- legacy pass → `applyValidatedReview` 置 `ReviewPassed=true`、`Status=PkgPassed`（`delivery.go:1420-1435`）；`publishPassedPackage(gate=nil)` 在 manual 直接 return，不登记 pending（`publication.go:1396-1401`）。
- `registerManualGatedPassPending` 强制要求 gate 完整 + `len(ReviewShards) > 0`（`publication.go:1498-1502`）；gate-pass 登记成功后写 `PendingDigest/PendingCandidateSHA/PendingManualOnly=false/Status=PkgPassed`（1534-1547）。
- `mergeActionClaim` 要求 `PendingDigest` 与 `PendingCandidateSHA` 非空（`cards.go:763-765`）；approval 卡要求 `ReviewCandidateSHA` 非空且 `!ReviewPassed`（`cards.go:717-735`），`PkgPassed` 不出 approval 卡（878-880）；`ReviewCandidateSHA` 只有 gated submit 设置。

**结论**：`work=manual` 下要出现 enabled merge 卡，P7 自动审阅**必须为每个包自动配置至少 1 个 `ReviewShard`**，并让 reviewer 产出可被 gate 接受的声明。无 shards 只能“legacy review pass = PkgPassed”，无可用合并卡；`manual.approve` 也救不了 legacy pass。`work=auto` + 无 gate 只停在 PkgPassed 并写“未接入/未收齐审阅分片，不能自动合并”（`publication.go:1412-1415`）；`work=auto` 有完整 gate 才 `prepareAutoMergeRequest` → `AutoMergeWork`。

### 1.4 不能无条件在 `finishStep` / `scheduleAfterChange` 调自动派审（旧测试保护）

现有大量 Engine 测试在 writer 完成后等待 `PkgAwaitingReview`，再**手工** `CmdSubmitReview` / `autoSubmitAllShards`（测试自己构造 `ShardMeta`）：

- `e2e_test.go:211-220` 手填 pass review 并 `CmdSubmitReview`；`e2e_test.go:52-61` 预置 `coder.c1/coder.c2`、`reviewer.r1`、独立 worktree（78-92）。
- `auto_merge_test.go:313-322` `autoSubmitAllShards`、`auto_merge_test.go:211-225` `autoShardSpecs`、`auto_merge_test.go:227-236` `autoSubmitPackages`、`auto_merge_test.go:268-296` `autoTestMeta`。
- `cards_test.go:721` `cardsSubmitAllShards`；大量 `autoWaitPkgStatus(..., PkgAwaitingReview)`（`auto_merge_test.go:461,540,554,605,637,698,…`；`cards_test.go:763,907,1012,1122,1840,…`）。
- `workbench/cards_test.go:1687-1805` 手工预建 writer worktree、手工 2 shards 提交真实 `ReviewSubmitPayload`.
- `finishStep` 注释也明说“触发依赖就绪的排队步骤；不自动预生成 review 或 rework 命令”（`delivery.go:894`）。

**结论**：自动派审/自动 gated 提交必须是**显式 opt-in**（§4.6.1 的 `PackageState.AutoReview`，旧包/手工 `CmdSubmitPackages` 的零值保持 false）。否则会改变旧测试状态并注入 review step，百级旧断言/流程被破坏，属于禁止的“削弱/改写旧测试”。

**顺带回答“写者完成但 review 未派发，为何测试能过”**：因为审阅从来不是自动派发；测试是手工提交 `CmdSubmitReview`/shards（或 `autoSubmitAllShards`），并没有覆盖自动派审。不是已有自动机制被绕过，而是该机制从未接线。

### 1.5 多 coder 共享同一 worktree（当前生产实际是全部成员 binding Cwd=工作区目录/主工作树）不是真正并行或隔离

- 同 worktree 写者被 `canAdmit` 串行（`scheduler.go:142-145`，即使 owns 不相交）；同成员 in-flight 全局互斥（91-108）；写域 Unknown/读域 Unknown 保守互斥（146-168）；依赖必须 `PkgPublished`（110-127）；tombstone/成员锁保留（171-263）——**调度层安全，P7 不得放松**。
- 生产只在 run 初始化创建 mission 分支/worktree：`prepareRun` → `initRunMission`（`commands.go:493`；`publication.go:1258-1320`），`worktree.NewManager` 只在 1294 用于 mission；**全仓无生产 `CreateMemberWorktree*` 调用**（只有 `worktree/manager.go:308-342` 定义与 `e2e_test.go:78-92` 等测试手工建；`workbench/cards_test.go:1691-1698` 注释“预建写者 worktree（真实产品由 driverboot/工作树管理提供）”）。
- workbench `buildSessionBindings` 给所有成员 `Cwd=dir`（`control.go:458`）；`StartSession` 把 binding Cwd 写进 `MemberBinding.Cwd/Worktree`（`commands.go:255-258`）；`registerPackages` 在无 `Worktrees` map 时取 `sess.Bindings[assignee].Worktree`/`st.Cwd`（`commands.go:708,721`）。
- **正确性反例**：共享树 main 上 WP1(coder.c1) commit c1、WP2(coder.c2) 在 c1 上 commit c2；WP1 未合并前，WP2 的 `auditBase = merge-base(mission, c2)` 仍为初始 base，`AuditDiff(base..c2)` 同时含 WP1 owns 与 WP2 owns → 越界/范围审计失败（`publication.go:1609-1628`；`worktree/merge.go:296-320`，特别 317-320）。只有 WP1 先合并进 mission，WP2 的 merge-base 才推进为 c1，diff 才只含 WP2 owns。
- 写者直接 commit 到用户当前 checkout 分支（用户未提交改动/并行编辑/切分支/hooks 均可能受影响）；所谓 mission 隔离未覆盖写者；`work=manual` 只合 mission，不自动合回 main。**P7d 未完成前不得宣称“每成员 worktree 隔离/并行写”。**

### 1.6 其他在设计中必须记住的事实

- `verdict.ValidatePlan` 与 `verdict.IndexSpecACs` 在基线时**零生产调用**（仅 tests）。`ValidatePlan`：`KnownACs` 为空时不校 AC 归属（`validate.go:237`）；`CoderMemberIDs` 为空时退化为接受任意 `"coder."` 前缀（`validate.go:299-314`）；不检查跨包 owns 重叠/空 AC 数组/包 ID 路径安全（全文 140-277）。`IndexSpecACs`（642-727）可把 `## 验收标准` 下 `### AC-n` 转 `ACSpan{ID,StartLine,EndLine,Raw}`，重复 ID 报错，缺失标题返回空且不报错。
- `analyze outbox` 产物被收集到 `runs/<runID>/handoff/members/<memberID>/<name>`（`delivery.go:1685-1777`，1750-1760），`Step.Artifacts` 记 `ArtifactRecord{Name,Path,SHA256,Size,StepID…}`（`state.go:143-152`）；**公共权威 handoff root 不会自动得到 spec/plan**：`readAuthorityHandoff` 跳过 `members/`（`delivery.go:1485-1504`）。
- `launchStep` 每次启动把 root（WalkDir 实际未排除 members/）拷到 `<worktree>/.coagents/handoff`（`delivery.go:185-192,1507-1545`）；所以 P7 派发时应把验证过的 spec.md/plan.json 写入 root。
- 只读无包步骤完成后，Engine 已有从**本步** Artifacts 解析 `questions.json` 并建卡的先例（`cards.go:1212-1290`；`delivery.go:881-890`）——plan 派发可作为同类的“只读无包 step 完成协议归约”。
- 真实驱动 prompt 从未告诉成员 outbox 的成员子目录（角色 prompt 只写 `outbox/report.md`；`internal/agent` 无 `.coagents/outbox` 提示；收集器实际读 `<worktree>/.coagents/outbox/<memberID>/...`，`delivery.go:1632,1711`）。P7 生成的包/审阅 prompt 必须写清成员 outbox 路径，否则真实 CLI 可能写错位置（现有 P3e 真驱动未授权/未验证，不是 P7 新问题，但 P7 若要真实可用必须补上；fake Agent 无碍）。
- M3 现状：`ui.RoleTemplateSummary` 只有 `ID/Name/Enabled/Source/Error`（`ui/m1.go:108-115`）；`M3View` 没有 `RoleTemplates`/Discovery（`ui/m3.go:31-74`）；M3 的“会话规则与选择器”卡只渲染默认角色 Select、模型 TextInput、驱动 Tag（`ui/mygo.go:758-791`）；`M3Actions`/默认接线在 `ui/mygo.go:491-522,570-651`。

---

## 2. 冻结契约总览（新增部分；其余沿用既有类型/命令）

| 项 | 冻结建议 | 说明/证据 |
| --- | --- | --- |
| `PackageState.AutoReview` | `bool`，JSON `autoReview,omitempty` | 仅 P7 自动 plan 派发的包置 true；旧包零值 false 保持旧行为。`state.go:481-516` 现有 PackageState。 |
| `StepSpec.ShardID` | `string`（`ReviewShardSpec.ShardID` 的副本） | 自动 review step 绑定分片槽位；旧 step 零值。`StepSpec` `state.go:76-118`。 |
| `StepSpec.ReviewRound` | `int` | = 写者完成时的 `pkg.CodeVersion`；用于去重和候选轮次绑定，不能用 `ReworkRounds`（人工续改不耗轮但 CodeVersion 增）。 |
| `RunState` | 不新增必需字段 | 用 `len(st.Packages)>0` 判已派发；审计用 event/feed（可加 `PlanDispatchedDigest` 可选，非必需）。 |
| `ReviewSubmitPayload` / `ReviewGate` / `cmdSubmitReviewGated` | **语义不变** | 自动路径只内部复用，不新增弱化命令、不改公开 `review.submit` 行为。 |
| `SubmitPackagesPayload` | 不改 | 旧显式派发/测试继续用；自动 plan 路径内部调 `registerPackages`。 |
| UI 新命令 | `set-role-members`、`restore-role-default`（workbench `Backend.Submit` 局部命令，不入 Engine ledger） | `ui.Command.Fields` 传 JSON/scope/workspace；不要加入 `isRuleMutationKind`（`ui/m1.go:290-296`），因为它是模板配置、不是冻结会话规则。 |
| 角色成员 JSON | `[{"localId":"coder-1","agent":"dsh-1","model":""}]` | `model` 空=follow；`agent` 必填且必须是可用实例 ID。 |
| `ui.RoleMemberSummary` | `{LocalID, MemberID, AgentID, Model, ModelMode string}` | `Model`=pick 的 Selected 或空；共享 `RoleTemplateSummary.Members`/`Sandbox`/`MembersEditable`/`Modified`。 |
| `ui.M3View` | 增加 `RoleTemplates`、`DiscoveryInstances`、`RoleEdit *RoleEditView` | 从 `m1v` 深拷贝；`RoleEditView` 是 controller 本地草稿，不持久化。 |
| 审阅元数据 | `review.json` 额外顶层 `reviewMeta`（见 §4.6.4） | 不改 reviewer outbox owns、不新增 artifact 文件；`ValidateReview` 忽略未知顶层键（`validate.go:367-489`）；schema 无 `additionalProperties:false`（`schema.go:95-119`）。 |
| 失败分类 | 复用现有 `Status:"rejected"/"needs-human"`、`ErrBadCommand`/`ErrNotFound`/`ErrCandidateMismatch`；新增场景（plan 无效/无 coder/无 reviewer/缺 reviewMeta/写者未证实）统一 `st.NeedsHuman=true` + 具体 `Reason` + system feed/审计事件，**不缓存/不假成功** | 不新造错误码体系（仓库约定）。 |

自动新字段对旧 JSON 恢复兼容（Go 零值）；旧 `engine-state.json` 无这些键读取为 false/0/""。

---

## 3. A：角色-多成员-多实例配置

**锁定原则：本切片只编辑成员，完整保留当前生效模板的其余字段（尤其内置 prompt/owns/sandbox/schema/approval）；不开放任意 TOML 编辑。**

### 3.1 数据/API 形态（推荐：沿用 roles.TOML + 新 workbench 局部命令）

现状（基线）：

- `roles.Template` 有 `Decl agent.RoleDecl`（完整 Prompt/Owns/Sandbox/Schema/Approval/Members）与 normalized `Members []Member`（`roles.go:30-46`）；`Load` 优先级 **workspace > user > builtin**（188-226）；`LoadAll` 内置顺序 analyst、coder、reviewer + 自定义排序（230-283）。
- `Parse` 接受 `[[member]]` 仅 `id/agent/model` 键（130-144）；`normalizeMembers` 无显式成员时用顶层 agent/model 合成单个 `id=<role>` 成员（386-422）；`MemberID = <role>.<localID>`（414-419）。
- `roles.SaveOverride(userDir,tpl)` / `SaveWorkspaceOverride(workspaceDir,tpl)` 会**把整个 Decl 重新编码为 TOML 并原子写**（285-330,630-663），不是 sparse patch；`RestoreDefault` 只删 user 覆盖（332-343）；**没有** `RestoreWorkspaceDefault`。
- 全仓生产代码无 `SaveOverride`/`SaveWorkspaceOverride` 调用（设计前 grep 仅 roles tests/定义）；workbench 只读 `roles.LoadAll`（`control.go:211`）并把摘要放进 `ui.RoleTemplateSummary{ID,Name,Enabled,Source}`（`control.go:217-221`；`ui/m1.go:108-115`）；cache 按 role 目录签名（`control.go:174-195,201-228`）。

**推荐契约**：

1. 新增 `roles.RestoreWorkspaceDefault(workspaceDir, id string) error`：只删 `<workspace>/.coagents/roles/<id>.toml`（不存在 nil，role-id 先校验合法、防路径逃逸），不碰 user 覆盖；`RestoreDefault` 原有语义不变。加 roles 测试。
2. 新增 `internal/workbench/roles_config.go`（校验/保存/恢复/缓存失效，纯函数 + `Backend.Submit` handlers）。`Backend.Submit` 白名单（`backend.go:343-367`）新增两种命令（不发送 Engine 命令；仍受 `submitMu` 串行保护，故与 `submitInput` 冻结草稿串行，不会半旧半新）：
   - `set-role-members`：`Fields["role"]`（必填；P7 只接受内置 `analyst|coder|reviewer`，自定义角色后续）、`Fields["workspace"]`（已打开工作区路径，来自 M3 View.Workspace；必须在 `b.workspaces` 中；`scope=workspace` 时必填）、`Fields["scope"]`（`user` | `workspace` | 空=effective）、`Fields["members"]`（上述 JSON 数组）。
   - `restore-role-default`：`Fields["role"]`、`Fields["scope"]`（空=effective）、`Fields["workspace"]`。空 scope=effective：Source=workspace 删 workspace 覆盖；Source=user 删 user；Source=builtin no-op 成功。显式 scope 就只删对应 scope 文件。
3. **只改 members 而保留内置 prompt/owns 的关键做法**（不能直接 `roles.Builtin(id)` 后就 Save）：
   - 以 `tpls := roles.LoadAll(globalDir, workspaceDir)` 中该 role 的**当前生效模板**为 base（保留用户可能已有的自定义 prompt/owns，不丢）；只替换 `tpl.Decl.Members` 为用户提交的显式 `[]agent.MemberDecl{{ID:localID,Agent:instanceID,Model:model}}`；其余 `ID/Name/Description/Sandbox/Approval/Agent/Model/Schema/Prompt/Owns/Disabled` 原样不动。
   - **必须写显式 `Decl.Members`**：内置 TOML 无 `[[member]]`；只改 normalized `tpl.Members` 而 `Decl.Members=nil` 会被 `normalizeMembers` 回退成单个 `id=role` 成员（`roles.go:391-393`），等于丢用户配置。
   - 保存后从磁盘 `roles.Load` 复读并断言 Prompt/Owns/Sandbox/Schema/Approval/Name 与 base 逐字段相等、`Members` 与提交一致（加测试）。注意 `encodeRoleTOML` 对 prompt 用 multiline literal/basic 二选一（630-663）；`saveOverrideFile` 只做 Parse round-trip，没有显式字符串相等断言（296-305），**必须比 Prompt 字节（含换行）**。
4. **scope 规则**：
   - 显式 `user` 但 workspace override 存在 → **拒绝**（否则写 user 会被 workspace 永久遮蔽，用户以为改了却没生效）；文案指出工作区优先、请选 workspace 或先恢复 workspace 覆盖。
   - 显式 `workspace` 需已打开 workspace 且在 `b.workspaces` 中（拒绝任意路径写 `.coagents/roles`）；`globalDir==""` 且要写 user → 明确错误，不暗写别的目录。
   - 空 scope=effective 自动选择：有效 Source==workspace → workspace；否则 user（builtin/user）。
   - 失败**不写任何文件**；旧覆盖文件 SHA/字节不变。
5. 保存直接 `roles.SaveOverride(userDir, tpl)` / `roles.SaveWorkspaceOverride(workspaceDir, tpl)`（内部再 Validate + serialize round-trip；非法草稿从不覆盖旧文件）。保存/删除后主动失效 `b.roleCache[workspaceDir]`（或依赖目录签名刷新；`control.go:201-228` 的签名含文件大小/纳秒 mtime，保存/删除正常会刷新；显式失效更稳）。
6. 恢复：只掉目标 scope 文件（`roles.RestoreDefault` / 新 `roles.RestoreWorkspaceDefault`）；不删其它 scope；恢复后按 workspace>user>builtin 重新生效（如删 workspace 后露出 user，UI 新投影会显示 Source=user，如实告知/显示）。
7. 备选 API 形态：workbench 导出的 Go 方法 + UI 可选 `RoleConfigSink` 接口（仿 `CardCommandSink`）。也可行但需新增 UI 接口/类型断言；`ui.Command.Fields` 复用既有错误→Notice 通道（`m1.go:257-288`），写集更小，**推荐命令形态**。CLI 子命令（`coagents-cli roles ...`）作备选，需改 cmd 且不能单独满足桌面验收，不推荐作主入口。

### 3.2 保存前校验矩阵（全部在 workbench；失败零副作用）

按顺序：

1. role 必须存在且是内置三 ID；`scope`/`members` JSON 合法；`len(members)>=1`（**空列表必须拒绝**，否则 fallback 静默生成默认单成员）；建议上限 16/32 防误操作（常量）。
2. **localID**：除 `roles.ValidateTemplate` 外，workbench 用更严格、跨平台安全白名单：`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`（禁 `.` `:` 空格 斜杠 `..` 等）；**大小写不敏感去重**（Windows 路径/分支大小写不敏感；成员 ID=`<role>.<localID>`）；保留原文大小写。`roles` 原规则禁 `. @ ~ / \` 与空白（`roles.go:424-435`）但未禁 `:`，`worktree.validateMemberID` 还禁 `~^:?*[]` 等（`manager.go:73-96`）；先收紧以免未来 branch 冲突。重复 localID 由 role 内唯一保证；不同 role 前缀不同不会撞。`MemberID` 规范继续 `role.localID`。
3. **实例/状态**：每成员 `agent` **必须非空**且精确等于 `b.instances` 中一个实例 ID（`OpenEngineApp` 用 `WithDriverBoot(boot,instances)` 注入，`app.go:226-234`；`WithDiscovery` 只是投影）。不存在→拒“实例不存在”；`Status != agent.AgentAvailable`（pending/broken/不可用）→拒并带真实 status/reason（同 `driverboot/bindings.go:182-183`）。**必须显式选实例**的理由：`ResolveBindings` 对非默认成员 selector 为空会继承默认成员实例（`bindings.go:66-78`），会静默把两个“想用不同 CLI”的成员绑到同一实例；内置未改模板允许 `agent=""`（由 draft driver 选择），只是不允许通过本 API 保存空 agent 的成员。
4. **模型**：空=follow；非空必须 `Caps.ModelOverride=true` 且（若实例 `Models` 非空）模型 ID 在列表；失败拒，不静默回退（同 `driverboot.normalizeModelChoice` 228-259、`roles.checkInstancePolicy` 601-624 口径；`Models` 为空且 `ModelOverride=true` 时现有实现允许任意字符串——保持同口径或更严，但须冻结并测）。`follow` 时 `ModelChoice.InstanceID` 仍为该实例 ID（`roles.go:408-419`）。
5. **只读/写约束**（基于 effective 模板，不能通过本 API 改）：`analyst`/`reviewer` 必须 `Sandbox=="read-only"`；`coder` 必须非只读（内置 `workspace-write`）。若外部手改坏了（如 reviewer 改成 workspace-write）→ 保存拒绝并说明真实 sandbox；亦保护自动审阅只选只读 reviewer。
6. **与真实启动同源预检**：`roles.ValidateTemplate` + `roles.Compile` 后，若 `b.boot != nil`，用 `b.boot.ResolveBindings(frozen, bindings, roleID, firstMember, "", b.instances)` 对整组做预检（实例状态/证书/入口/权限映射/模型/sandbox）；失败拒绝并给原错误。`b.boot==nil` 的旧 fixture 用 `roles.ValidateEntryBinding(frozen, bindings, roleID, instancesMap)` 等价结构校验。逐成员 `SessionBinding{Member:MemberID, AgentID:成员实例ID, ModelChoice:归一 choice}`。保存成功 ⇒ 新会话绑定预检可通过（证书/权限的真实失败原因能显示给用户）。
7. 保存调用 `roles.SaveOverride`/`SaveWorkspaceOverride`（内部还会 Validate/round-trip）。不要调用 Engine。

### 3.3 生效时机（绝不改冻结会话/旧 run）

- 只写/删角色 TOML；**不调用 Engine、不发 session 命令**。`buildStartPayload`（`control.go:513-577`）在提交首条输入时才 `LoadAll+Freeze`；冻结会话的 `FrozenRules/RulesDigest` 在 sessions/runs 持久化；`continueSession`（721-751）只用冻结规则/绑定，不重读模板。旧 run 完全不受影响；新成员只影响下一次“提交首条输入”的未冻结草稿。
- 默认只读闸门不变：`buildStartPayload` 仍拒绝 `defaultFrozen.Sandbox!="read-only"`（551-553）；`defaultReadOnlyMember` 同（600-602）。`RoleOptions` 仍列所有启用角色（不改既有契约/测试）；选 coder 作默认仍会在提交时被明确拒绝。默认角色 analyst 可编辑成员（首成员作为默认成员；其它 analyst 成员本 P7 无自动任务用途，UI 可提示“默认角色仅首成员参与首步”）。默认角色仍只读。
- 编辑允许在任何时候（含冻结会话运行中）；`submitMu` 与 `submitInput` 串行（`backend.go:350-366`/`control.go:676`）避免半旧半新冻结。`ui.Controller.SendCommand` 仅在 `isRuleMutationKind` 列表拦冻结会话（`ui/m1.go:257-296`）；**新 kind 不要加入该列表**（否则有冻结会话时无法配模板，且与“只影响未来会话”矛盾）。错误经 M1 `localNotice` → M3 View.Notice（`m1.go:267-273`；M3 回退 `m3.go:1436-1447`）。成功时 M1 清除 localNotice。

### 3.4 M3 UI 最小方案（需改 ui 写集；这是唯一“设置角色”生产入口）

现状：见 §1.6。推荐 **inline 卡片 + controller draft**（不新建窗口/tab）：

1. 扩 `ui.RoleTemplateSummary`：`Members []RoleMemberSummary`（`LocalID, MemberID, AgentID, Model, ModelMode`）、`Sandbox string`、`MembersEditable bool`、`Modified bool`（Source!="builtin"）。workbench `roleCatalog` 填 true/真实成员（来自 `roles.Template.Members`/`Decl`）；LocalEngine 留 false。M1 View 复制逐字段（含新切片）避免共享。
2. `M3View` 增 `RoleTemplates []RoleTemplateSummary`、`DiscoveryInstances []DriverInstance`、`RoleEdit *RoleEditView`；`M3Controller.View` 从 `m1v.RoleTemplates`/`m1v.Discovery.Instances` 深拷贝（`m3.go:1354-1378` 构造处）。LocalEngine 的 M1 View 也有 RoleTemplates 但 `MembersEditable=false`：UI 只显示成员只读、不渲染可编辑/保存/恢复入口（或显示“仅 engine 后端可配置角色团队”）；**不显示可成功保存的假入口**。
3. Controller 本地 draft（仿 `pendingConfirm`/`cardDrafts`，`m3.go:105-115`）：`roleEditDraft{RoleID, Workspace, Scope, Members []RoleMemberDraft, Dirty}`；`RoleEditView` 由它导出。**用 index 回调而非以 localID 为 key**：`OpenRoleEditor(roleID)`（从当前 RoleTemplates 拷贝成员；Scope = Source=="workspace" ? "workspace":"user"；Workspace=当前 View.Workspace）、`CloseRoleEditor()`、`AddRoleMember()`、`RemoveRoleMember(index)`、`SetRoleMemberField(index, field, value)`（field: `localId`/`agent`/`model`；实例改变时若 model 不在新实例 Models 则清空）、`SetRoleDraftScope(scope)`、`SaveRoleDraft()`、`RestoreRoleDefault(roleID, scope)`。`SaveRoleDraft` 组 `ui.Command{Kind:"set-role-members", Fields:{"role":..,"scope":..,"workspace":draft.Workspace,"members":string(json)}}` 调 `m1.SendCommand`；成功后清 draft（不本地改 RoleTemplates；下次 View 读真实投影）；失败**保留 draft + M1 Notice**；不发 Engine 命令。`RestoreRoleDefault` 同理。Open 时记录 workspace（View.Workspace；为空时 user scope 可存，workspace scope 由 backend 拒）。
4. `M3Actions` 增同组回调并在 `defaultM3Actions` 补默认接线（nil 时保留 custom，模式同 `mygo.go:583-650`）；`renderM3Root` 在“会话规则与选择器”卡（758-791）后加 `renderM3RoleTeams(...)`。角色行：名称/ID、Source tag（内置/用户覆盖/工作区覆盖）、成员摘要（`coder.coder-1 → dsh-1（模型或跟随默认）`）、[编辑成员]（仅 MembersEditable）、[恢复默认]（Source!=builtin）。编辑区：每成员一行：localID TextInput、实例 Select（只列 Available；无可用实例显示真实原因提示）、模型 Select/输入（首项“跟随实例默认”）、[移除]；[添加成员]；scope Select（“用户级”、“仅本工作区”）；[保存]/[取消]；下方 Notice。渲染 helper 可拆新文件（如 `m3_role_team_render.go`）。
5. **信号保持风险**：mygo 每次 `ui.Dynamic` 重跑会重建局部 signal；角色表单须像 `cardSigs` 把 signal 建在 `renderM3Root` 生命周期内（`mygo.go:677-679`）并由 View draft 单向回填；**不要每次 View 无条件覆盖正在编辑的 signal**。最稳：draft 只在 controller；onChange 立即回写（`SetRoleMemberField`）；`ui.Dynamic` 从 draft 生成/回填；保存/取消清 draft；切换 workspace/session 时清或提示。无控件树自动化测试、真实窗口验收仍 BLOCKED；可先写纯渲染 helper 标签测试 + controller 状态机测试，再做 1 次手工真窗验证；不得伪 PASS。

### 3.5 测试设计（P7a；以实际合入时命名可微调，但断言重点不得弱化）

workbench 新 `p7_roles_test.go`（复用现有 `p3Boot`/`p3DSHInstance`/`p2Backend` 同包 helper；若不可见自建极小 boot/instances）：

- `TestP7RoleMembersSaveReloadPreservesPromptOwnsAndFreezesNewSessionOnly`：先有冻结 analyst 会话；`set-role-members` coder 为 2 成员（不同 available 实例、一 pick 一 follow）；磁盘 `roles.Load` → Source=user，Prompt/Owns/Sandbox/Schema/Approval 与 base 相等，Members=`coder.coder-1`/`coder.coder-2` 且顺序/实例/模型正确；`Projection.RoleTemplates[coder].Members` 一致；旧 session 冻结规则/RulesDigest/Engine Projection 逐字段不变；新草稿提交后 `FrozenRules` 出现 2 coder 成员且绑定实例正确。
- `TestP7RoleMembersValidationRejectsWithoutSideEffects`：空成员、重复 localID（含大小写重）、`.`/`:`/空格/斜杠/超长、未知 role、自定义 role、未知实例、pending/broken 实例、Sandbox cap 缺失、模型不在 Models、ModelOverride=false、空 agent、reviewer sandbox 被外部改成可写、workspace scope 无 workspace 等子用例 → 每次 `Submit` error；原 user/workspace 文件 SHA/字节不变、无新文件、角色投影不变；错误含真实字段/原因（“实例 … 状态 pending…”“工作区覆盖优先…”“仅支持 analyst/coder/reviewer”等）。
- `TestP7RoleMembersScopeRulesAndRestore`：workspace 覆盖存在时 user save 拒；workspace save 生效；effective restore 只删 workspace；user 恢复只删 user；builtin no-op；`roles.RestoreWorkspaceDefault` 不碰 user。
- `TestP7RoleEditDoesNotCreateEngineCommandsOrRuns`（Engine Projection Version 不变；无 Run）。
- roles `TestRestoreWorkspaceDefaultOnlyRemovesWorkspaceOverride`。
- UI `internal/ui/m3_role_team_test.go`（fake M1Engine 仿 `m3_test.go:184`）：`TestM3RoleEditControllerDraftLifecycle`（Open→Add/Remove/Set→View.RoleEdit；Save 发精确 `set-role-members` Fields/JSON；成功清 draft；fake error 保留 draft+Notice；Restore 发 `restore-role-default`；MembersEditable=false 不可编辑或渲染 helper 不产生编辑按钮）；`TestM3ViewCarriesRoleTeamsAndDiscoveryInstances`；`TestM3RoleEditDraftSurvivesViewRefresh`。不做真实控件树自动化（沿既有边界）。
- **旧测试影响**：预期无需弱化/改旧断言（新增字段零值兼容；若出现全结构 DeepEqual 需仅补新字段；目前 grep 未见）。`TestP2RoleTemplatesWorkspaceAndGlobalOverrides`、`TestM3*` 应继续通过。

### 3.6 写集与工作量（P7a）

- `internal/roles/roles.go`（+`RestoreWorkspaceDefault`；可选导出成员校验 helper）+ `roles_test.go`。
- 新 `internal/workbench/roles_config.go`（校验/命令/加载/恢复/缓存失效）+ `roles_config_test.go`。
- `internal/workbench/control.go`（roleCatalog 填新字段/helper）、`internal/workbench/backend.go`（Submit 白名单 + doc）。
- `internal/ui/m1.go`（RoleTemplateSummary/Member 类型、View 复制）、`internal/ui/m3.go`（M3View 字段/映射、draft 状态/方法；可拆 `m3_role_team.go`）、`internal/ui/mygo.go`（M3Actions 新回调/default 接线/渲染入口；可拆新渲染文件）、UI 新测试。
- 不改 `internal/driverboot`、不改 `cmd/*`（另一实现者区域；M3 由既有 cmd 装配自动接入）。
- 估算：workbench+roles 0.4–0.6 人日；M3 controller+渲染 0.5–0.8；测试 0.3–0.5；合计 **1.0–1.5 人日**（不含真窗）。
- 备选：不做 UI、仅 workbench 方法 + CLI `coagents-cli roles ...`。工作量相近+改 cmd，且不满足桌面“设置角色”验收；只在 UI 来不及作临时入口，不推荐主入口。

---

## 4. B：计划 → 工作包 → 自动审阅/门

### 4.1 推荐架构：Engine 在 analyst 只读步骤完成时 loop 内自动读取权威 artifact 并派发

**结论**：推荐 Engine 自动派发；不推荐由 workbench 轮询/观察后调用 `CmdSubmitPackages`。理由/数据流：

- analyst 内置 prompt 要求写 `outbox/spec.md`、`outbox/plan.json`（格式 `{"packages":[{"id","goal","owns","depends","ac","assignee"}]}`）、`outbox/questions.json`、`outbox/verdict.json`（`roles/builtin/analyst.toml:25-42`；plan 格式 33-35；AC 标题格式 29；阻塞问题规则 18-23）。
- 产物被 `collectStepOutbox` 从 `<worktree>/.coagents/outbox/<memberID>/plan.json` 收集到 `runs/<runID>/handoff/members/<memberID>/...`，记进 `Step.Artifacts`（§1.6）。**公共权威 root 不会自动获得**。`readAuthorityHandoff` 跳 `members/`；root 只有显式 Handoff/`writeAuthorityHandoff` 才写。
- 先例：`questions.json` 在只读无包 step 完成后由 Engine 从本步 `Artifacts` 解析并建卡/校验摘要（`cards.go:1212-1290`；`delivery.go:881-890`）；无效→`NeedsHuman`。plan 派发是第一类同源归约。
- 为什么不用 workbench 轮询：`OnProjection` 在 Engine loop 内禁止同步 Submit（`app.go:61-64`），桌面 cmd 当前也不传 OnProjection（`main.go:196-201`）；需另起 goroutine/轮询，有重复提交、观察窗口、投影裁剪、来源鉴权、CLI 不生效等缺点。且 `CmdSubmitPackages` 用 `findRun(cmd.RunID,p.RunID)` 可回退 active run（`commands.go:663-666`），必须显式 RunID。
- 备选：加“确认计划并派发”的显式卡/按钮，workbench 校验后调 `CmdSubmitPackages`；更可控但多 UI 切片、观察/幂等复杂、CLI 不覆盖，只作后备。
- **`CmdSubmitPackages` 保留**供外部/测试显式派发；P7 自动派发在 Engine 内部复用同一 `registerPackages`，不新增 Engine ledger 命令。

**精确落点**：`finishStep` 只读无包分支 `delivery.go:876-891`（`if step.ReadOnly { applyQuestionsFromStep(...) }` 之后、末尾 `persistRun` 之前）插入 `e.maybeDispatchPlanFromAnalystStep(st, step)`。该分支覆盖 `StepKindInitial/Continue/Resume/ColdStart`；`StepKindContinue` 正是 `questions.answer` 的续步，因此“analyst 问→用户答→续步写 plan”可触发。只对：
- `roleFrozenFor(sess, step.MemberID).RoleID=="analyst"` 且 `step.RoleID=="analyst"`（双保险，冻结角色）；
- `step.Status==StepDone`、`!step.CancelRequested`、`step.WorkPackageID==""`、`step.ReadOnly`；
- 且当前 run 无包/无 blocking 条件（见下）。

**必须在 Engine 单线程 loop 内**：校验 →（P7d 可选建 worktree）→ 写 authority handoff → `registerPackages`（入队，不直接 launch）→ 随后 `finishStep` 结尾 `persistRun` + defer `scheduleAfterChange()` 启动队列。不要在此调用 `e.Submit`（会死锁）；不要另起 goroutine 改 Engine 状态。全量校验/分配在改 `st` 前完成；异常清理见 §4.5。

**审计/可见性建议**：成功追加 event `plan.dispatched`（Data: planDigest、specDigest、pkgIDs、assignees、reviewer、shardIDs）与确定性 system feed（ID 如 `feed-system-plan-dispatched-<runID>-<sha256(plan)前12>`）；失败写 `plan.rejected` + system feed + `st.NeedsHuman=true/st.Reason`（无包、不写 handoff、无 steps）。feed/event 失败按既有“业务已生效仅告警”惯例，不把已派发改报失败。

### 4.2 读取/校验与 KnownACs（必须解析 spec.md；不容忍空 KnownACs）

**两阶段读取**（均从 `Step.Artifacts` 记录、校验 `SHA256==store.DigestBytes(bytes)` 再用；不读未记录任意路径；仿 `cards.go:1245-1256`）：
1. 找当前 run 最近一次 **analyst 角色** done 步骤的 `plan.json` artifacts：从 `st.StepOrder` 逆序，过滤 `step.WorkPackageID=="" && step.ReadOnly && step.Status==StepDone && RoleID=="analyst"`，在其 `Artifacts` 找 `Name=="plan.json"`（`ArtifactRecord.Name` 是相对成员 outbox 的 `plan.json`；`Path` 是权威副本绝对路径）。**不能只看本步新增项**：若 analyst 先写 spec/plan、因 blocking question 回答后续步只写少量文件，续步 Artifacts 可能不含 spec/plan；用“最近 analyst 已收集 artifact”跨步骤可覆盖。多 analyst 成员取最后写入者；旧 spec 与 plan AC 不匹配→验证失败走 needs-human（不偷偷换旧/新）。
2. `spec.md` 同法找最近 analyst 已收集 artifact（或 authority root 的 `spec.md`；推荐统一 artifacts 找并写回 root）。`plan.json` 有而 `spec.md` 无→**拒派发**（不能空 KnownACs）。只认 analyst 自己步骤收集的产物；测试/用户经 `Handoff` 注入的 spec 不算权威 plan 触发源。
3. 验证通过后一次 `writeAuthorityHandoff(st.RunDir, map[string][]byte{"spec.md": specBytes, "plan.json": planBytes})`（`delivery.go:1464-1483`，固定安全相对名、`safeRelativePath` 校验），让后续所有包/复审步骤在 `.coagents/handoff/{spec,plan}` 看到权威原件；plan 原文保留（不改 assignee）；若写入失败→不派发、needs-human。

**KnownACs**：`spans, err := verdict.IndexSpecACs(specBytes)`（`validate.go:642-727`）；`err != nil`→拒；`len(spans)==0`→拒（“spec.md 未按 ## 验收标准 / ### AC-n 定义 AC，不能用空 KnownACs 跳过 AC 校验”）；`KnownACs=[span.ID…]`（文档序；重复由 IndexSpecACs 报错）。**不要用空 KnownACs**：空时 ValidatePlan 不校 AC，而 gate 的 `validateShardACCoverage` 要求 `pkg.ACs` 非空且覆盖（`publication.go:2192-2227`），会造出必不能过审的包。

**P7 自动路径必加的额外硬校验**（ValidatePlan 缺的）：
- 每包 `len(ACs)>0`（ValidatePlan 允许空 `ac` 数组）；AC 属于 KnownACs（ValidatePlan 已查）。
- **包 ID**：`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`（禁 `/ \ : ..`、空白、控制字符；包 ID 拼进 `pending-<pkg>.json` 文件名（`publication.go:702,720`）、card/step ID；LLM 产物必须收紧）。ValidatePlan 只查非空/唯一（`validate.go:181-187`）。
- **跨包 owns 不得重叠/前缀包含**：ValidatePlan 不查 owns 间重叠。P7 自动路径对所有 owns 规范化后两两查：相等、或一个目录前缀是另一个的父段（`a` 与 `a/b`）→ 整份 plan 拒绝；不静默串行化重叠包。旧 `CmdSubmitPackages` 行为不动。
- 依赖：ValidatePlan 已查存在+无环（cycle 从 `plan.Packages[0].ID` 单点 DFS，`validate.go:264-275`）；可选补一次全节点 DFS 更稳。
- 必须 `len(coderIDs)>0` 且 `len(reviewerIDs)>0`（见下）→ 否则拒并 needs-human（不建包）。

**CoderMemberIDs（从冻结角色，不猜）**：遍历 `sess.FrozenRules.Roles`（顺序=模板成员顺序，确定，优于 `sess.Roles` map）：`!Disabled && RoleID=="coder" && Member!="" && sess.Bindings[Member] 存在 && role.Sandbox!="read-only"` → `string(Member)`。**先判空再调 ValidatePlan**：空 `CoderMemberIDs` 会让 `validCoderAssignee` 退化为任意 `"coder."` 前缀（`validate.go:299-314`）——空则直接 needs-human。显式 `assignee` 用同一非空集合传给 ValidatePlan；非法（`analyst.a`/`reviewer.r1`/不存在 `coder.x`/停用/只读）→ ValidatePlan 报 `assignee ... 必须是合法 coder 成员 ID`，**整份拒绝、不部分派发**。不用 `registerPackages` 空 assignee 回退 `defaultCoderMember`（`commands.go:852-865` map 遍历非确定）作为生产分配。

### 4.3 分配策略（确定性，不使用 map 顺序）

1. `ValidatePlan(planBytes, PlanOptions{KnownACs, CoderMemberIDs})` → `*agent.Plan`。
2. 按 `Packages` 原顺序：`i` 为索引；`Assignee==""` → `coderIDs[i % len(coderIDs)]`（模板成员顺序，确定轮转；显式保留）。这是设计 §173 “按成员顺序轮转”。更公平的按已分配计数可选，但 P7 冻结索引轮转最简单可测。**不改写 plan.json 原件**；有效分配只进 `PackageState.Assignee`/prompt/审计。
3. **无 per-member worktree（P7e 先行阶段）**：一份 plan 若多包，要求包序形成**严格发布链**：对每个 i>0，`packages[i]` 必须传递依赖（depends 闭包）于 `packages[i-1]`（至少确保 i 不能早于 i-1 的 publish 启动）。否则拒绝，原因“共享 worktree 下多包必须用 depends 串行；或启用每成员 worktree（P7d）/拆为多次 plan/减少包数”。该规则仅用于 P7 自动派发，不改旧 `CmdSubmitPackages`/scheduler。
   - **若 P7d 已实现每成员 worktree**：改为**同一 assignee 的多个包**必须在 depends 中形成先后链（不同 assignee 各自 worktree 可并行、可独立）；同一 assignee 无依赖独立包拒绝（否则其 worktree 候选叠加导致前包 owns 越界）。由于 owns 不相交已强制，不同成员独立包合并无冲突（仅 mission merge 串行由 Engine loop/发布锁保证）。
4. **reviewerIDs**：同法遍历冻结 roles，`!Disabled && RoleID=="reviewer" && Sandbox=="read-only" && binding 存在`；违背只读→拒/暴露原因，不选非只读成员掩盖。轮转 `reviewerIDs[i % len]` 给每个包作为**唯一必需分片的 Member**（§4.6）。多 reviewer 成员通过包间轮转使用（2 包→r1/r2）。
5. 所有校验/分配/（可选 worktree）/prompt 在改 `st` 前完成；`registerPackages` 极端失败（assignee→frozenMember 错）前保存 `st.Packages/PackageOrder/Steps/StepOrder/queue` 快照并在错时恢复；**任何失败不得留下半组包/steps**。

### 4.4 包 prompt（只写真实数据；不伪造 spec/测试/团队）

`registerPackages` 用 `prompts[wp.ID]` 否则 `wp.Goal`（`commands.go:722`）。RolePrompt 由 driver 拼在前（`AgentRunner.Run` `delivery.go:56-77` 组装 `agent.Request{Role.Prompt, Prompt}`；dsh `run.go:466-470`、acp `agent.go:867-869` 都 `Role.Prompt+"\n\n"+Prompt`）；包 prompt 只需任务上下文。Engine 新 helper `buildPackagePrompt(st,sess,pkg,assignee)`：

```
你是工作包 <ID> 的执行成员 <memberID>（coder）。
【工作包】ID / Goal / Owns(逐项) / ACs(逐项) / Depends(逐项；启动时依赖已发布)
【权威输入】本次 worktree 的 .coagents/handoff/spec.md 与 .coagents/handoff/plan.json
           （Engine 校验后写入，只读；AC 判定口径以 spec「## 验收标准」为准）
【范围】只修改 owns 内路径；不修改其它工作包 owns/非目标；不修改 .coagents/handoff；
       不伪造测试结果；未验证或失败如实写。
【交付】在当前 worktree 的当前分支以含 <ID> 的 commit message 提交；
       把变更与验证摘要写到 .coagents/outbox/<memberID>/report.md
       （outbox 白名单文件；写别的文件会被拒绝）。
【团队（仅事实名册，不要求联系）】analyst:[...] coder:[...] reviewer:[...]
       （冻结启用成员 ID/实例；不编造在线状态）
```

- 字段全部来自真实 `spec/plan/冻结角色`；不写“所有依赖已合并”除非该步骤在 `canAdmit` 真验证后 launch；只写“启动时依赖已发布”。
- **必须写清成员 outbox 路径**：现有真实驱动 prompt 从未告诉成员 `.coagents/outbox/<memberID>/`（见 §1.6）；假 Agent 测试无碍，但真实 CLI 可能写错位置，P7 要做到真实可用必须补。
- 不写推断的模型/在线状态；不描述未验证事实。special: 显式 assignee 与轮转结果都在 prompt 中标注（以实际分配为准；原 plan 上 assignee 为空不改）。
- `registerPackages` 默认 `HandoffInput` 为空（`commands.go:724-733` 未设 `HandoffInput`），但 `launchStep` 从 root 复制，且 `st.HandoffDir` 已设；因此写了 root 后包步骤能看到 `.coagents/handoff`。不要在 prompt 承诺 root 中不存在的文件。

### 4.5 幂等/防重复派发

- **触发幂等**：`maybeDispatchPlanFromAnalystStep` 第一步检查 `len(st.Packages)>0` → 已有包（自动或外部）则完全不派发（不验证/不写 handoff/不发 feed），返回。防 analyst 多轮重复 plan、防自动 plan 与手工包混跑。校验失败不建包；用户让 analyst 重写有效 plan（同一 run 后续只读步骤或回答续步）可重试。
- **多轮 analyst 步骤**：仅最近 artifact 为准；失败置 needs-human，不自动重派。needs-human 后 workbench 仍可 `continueSession` 开新 run（只检查 in-flight；`control.go:722-735`），新 run 需 analyst 重新产出 spec/plan（不会自动继承旧 run handoff）；跨 run 终验/handoff 继承为后延（§10）。
- **步骤 ID/审计**：包 step ID 仍 `step-pkg-<pkgID>-<e.seq>`（`commands.go:725`）；review step 建议确定性（§4.6）。事件/feed 用 plan digest 固定，重复触发已被 `len(Packages)>0` 拦住；`registerPackages` 自带 `if _, exists := st.Packages[wp.ID]; exists { continue }`（694-696）仅兜底。不要以“重新提交 plan.json 命令”做重试；不需要新 Engine ledger 条目。
- **失败原子性**：校验/分配/（worktree）/handoff 写前失败→零包零步骤零 root 新文件；`writeAuthorityHandoff` 之后若 register/persist 失败→回滚内存（文件残留可接受但不得被冒认；重试写同字节）。`persistRun` 失败沿用 finishStep 现状（`_ = e.persistRun`，893）属既有崩溃窗口；重启 `DisableAutoResumeQueued` 下未持久化包不执行。

### 4.6 写者完成 → 自动派审 与 带 shard 的自动闸门提交（核心新增）

#### 4.6.1 opt-in 与触发条件

- `PackageState.AutoReview` 仅对 P7 自动派发的包置 true；旧 `CmdSubmitPackages`/`session.start.Packages`/测试包保持 false，**finishStep/scheduleAfterChange 不做无条件自动派审**（§1.4）。可选同加 `StepSpec.ShardID string`、`StepSpec.ReviewRound int`（新字段，零值兼容）。
- 新 `dispatchAutoReviews(st,pkg)`，在**写者步骤把包转入 `AwaitingReview` 之后、persistRun 之前**调用：
  - `finishStep` default 分支（初始/continue/resume/cold-start 写者：`delivery.go:857-871` 设置 `AwaitingReview/CodeVersion++` 后）；
  - `finishStep` rework done 分支（`delivery.go:801-854`；注意 842 已 `invalidateReviewCandidateForNewHead` 清旧候选/gate）；
  - 不要在 `StepKindReview` 完成分支再派（自激）。`manual.rework` 续改走 default 分支→自动复审覆盖。
- 触发前提：`pkg.AutoReview && pkg.Status==AwaitingReview && !pkg.ReviewPassed && len(pkg.ReviewShards)>0`；并且该包**最后写者步骤 `Status==StepDone && WriteState==WriteWritten`**。若不满足 `WriteWritten`（WriteNone/Unknown）→ fail-closed：`pkg.Status=PkgNeedsHuman; pkg.Reason="自动审阅未派发：写者写入未证实(WriteState=…)"; st.NeedsHuman=true`，不审未证实候选（不要造无变更候选 review pass）。
- `st.NeedsHuman` 若由别的包引起，不因 run 级标志阻止本包（本包状态/写入满足即可）；错误路径包自身已是 needs-human 不会触发。
- 去重：扫描 `st.Steps` 中 `WorkPackageID==pkg.ID && Kind==StepKindReview && ReviewRound==pkg.CodeVersion`；**任一存在（任意状态）→ 整批不再派**。`CodeVersion` 在写者完成时 `++`（初始/续改/打回/恢复统一），每轮候选对应唯一 CodeVersion。同批所有 shard 在 loop 内一起创建、同次 persist。旧 `enqueueReviewForPackage` 可删/注释弃用（不再调用）。
- 可选兜底：在 `scheduleAfterChange` 顶部按同条件扫描 stuck AwaitingReview；P7 先只做上述两处 + 单测（不额外改变旧行为）。

#### 4.6.2 生成 review step

对每个 `pkg.ReviewShards`（自动路径 P7 最小为每包 1 个）：

- 校验 `spec.Member` 为冻结 reviewer 成员、`frozenMember` 可解析、`role.Sandbox=="read-only"`（不满足→`pkg.NeedsHuman`+真实原因，不生成）。`spec.RequiredAC` 非空且 ⊆ pkg.ACs（构造保证/validateShardACCoverage 一致）。
- `wt, writer := packageCandidateWriter(st,pkg)`（`publication.go:1662-1681`）；**review step 的 `Cwd/Worktree=wt`**（写者 worktree；per-member 时该成员路径）。不能用 reviewer binding Cwd（通常 dir→用户主树/别的候选）。reviewer 在该 wt 的 `.coagents/outbox/<reviewerMember>/review.json` 写产物，收集器以 step.Worktree 为 root（`delivery.go:344-347,1686-1687`）。
- `StepSpec{ID: 确定性建议 "review-<pkgID>-v<CodeVersion>-<shardID>"（或 shardID+v 组合）, RunID: st.ID, SessionID, MemberID: spec.Member, RoleID: roleIDForMember(sess,spec.Member), Cwd: wt, Worktree: wt, WorkPackageID: pkg.ID, Round: pkg.CodeVersion, AgentID/Driver/Entry/EntryVersion/BackendSessionID: reviewer mb 字段, Prompt: buildReviewPrompt(...), Kind: StepKindReview, Origin: originForSession(mb.BackendSessionID), ActionPlan: agent.ActionPlan{ID: ..., MemberID: string(spec.Member), WriteKeys: agent.DomainSet{Complete:true}}, Owns: copy pkg.Owns, TargetReview:true, ReadOnly:true, FrozenRulesDigest: sess.RulesDigest, ShardID: spec.ShardID, ReviewRound: pkg.CodeVersion}`；随后 `fillRoleStepSpec(&spec, sess, spec.Member)` → 带冻结 reviewer 的 RolePrompt/Approval/Schema(review)/RoleOwns/Sandbox/Model/OutboxOwns(["outbox/review.json"])（`commands.go:797-810`，`outboxOwnsFor` 833-839）。reviewer 非只读/缺绑定→needs-human，不生成。
- 新 step 入 `st.Steps/StepOrder`、`e.enqueueStep(st,step)`（不直接 launch）；`pkg.Status=PkgReviewing`、`pkg.ActiveStepID=lastReviewStep`（多 shard 指最后创建；`pkg.ReviewMember` 由 gated submit 设）。**不调用旧 `enqueueReviewForPackage`**。
- Read/Cwd 说明：reviewer `ActionPlan` 只声明空写域（+role outbox）；`ReadKeys` 保持未知——保留 `canAdmit` 在 reviewer 读域未知时让写者等待的保守语义（`scheduler.go:146-168`），**P7 不放松读域以图并行**。reviewer 步骤可与其它只读并行（同成员互斥仍生效）；写者等其结束以保证候选 worktree 不被改。`Spec.RequiredAC` 由配置强制；reviewer 的声明不得扩充/缩小必审范围（`fragmentCoverageProblem` 校验）。

#### 4.6.3 review step 完成后的自动 gated submit

- `finishStep` 的 `StepKindReview` 分支（`delivery.go:775-800`）在解出 raw（`ev.ReviewRaw/meta.ReviewRaw` 或 `outboxReviewIfPresent(meta.Artifacts)`，775-787）后分流：
  - 若 `pkg.AutoReview && len(pkg.ReviewShards)>0 && step.ShardID!="" && step.ReviewRound==pkg.CodeVersion` → `e.submitAutoShardReview(st,pkg,step,raw)`；
  - 否则原 `applyReview`（旧流程完全不变）。
- **raw 为空**：自动路径必须 `pkg.Status=PkgNeedsHuman; pkg.Reason="自动审阅者未产出 review.json"; st.NeedsHuman=true` + system feed；不 pass、不重派（可后续人工接管/新会话）；现有 `feedReviewEmptyOutput` 不够（会留状态不清）。
- `submitAutoShardReview(st,pkg,step,raw)` 精确步骤（复用 gated handler，**不复制弱化版**）：
  1. 找 `step.ShardID` 在 `pkg.ReviewShards` 的 spec（`resolveReviewShardSpecs` 在 `reviewGateForPackage` 内可自动补 RunID/Artifact/Base/RuleDigest/Sandbox，`publication.go:2154-2189`；自动构造有显式 Member/RequiredAC/Sandbox=read-only）。
  2. 计算候选：`wt,_ := packageCandidateWriter(st,pkg)`；`ctx` 超时；“`cand,err := gitRevParse(ctx,wt,"HEAD")`”；失败/非 40-hex→needs-human（原因）；`p.CommitSHA=cand`。
  3. 从 raw 提取 reviewer 自己声明的 `reviewMeta`（§4.6.4）；缺失/解析错→继续传空 meta 让 gate 拒为 needs-human（或先置明确原因）；**绝不替 reviewer 填 RequiredFiles/OwnedExact/Covered/Toolchain/Dependencies/RequiredDomains**。
  4. 组装 `ReviewSubmitPayload{RunID: st.ID, PackageID: pkg.ID, ReviewerMember: step.MemberID, ReviewRaw: raw, CommitSHA: cand, ShardID: step.ShardID, ShardMeta: meta}`，调 `e.cmdSubmitReviewGated(st,pkg,step.MemberID,p)`（与 `cmdSubmitReview` 同函数；不要走命令行/ledger）。它再次核验 HEAD==CommitSHA、置 `ReviewCandidateSHA`（2306）、初始化/复用 `ReviewGate`、Submit、收齐/blocked/need-human 分支；pass 时置 `ApprovedSHA/ReviewPassed/PkgPassed` 并 `publishPassedPackage`（2426-2431）。**不要再次 `applyReview`**（shard>0 → needs-human）。
  5. 处理返回值/错误：`cmdSubmitReviewGated` 的 fail 分支返回 `Accepted:true`+needs-human/feed（已写 st.NeedsHuman）；真实 err/persist 失败按 `finishStep` review 既有处理（置 NeedsHuman/feed）；最后 `persistRun` 仍由 finishStep 末尾统一做。Gate 返回 incomplete（其它 shard 未到）→保持 `pkg.Reviewing`，后续 shard 完成再提交。GateBlocked→`applyValidatedReview` 会按既有逻辑 `startReworkAttempt`（可能直接 launch）；不在此另派。
- Gate memory 仅本进程；重启/部分 shard 未收齐→`reviewGateKnown` 未知（`cards.go:374-399`），不伪造进度；首片已提交已置 `ReviewCandidateSHA` 时用户仍可走既有 approval 卡 `manual.approve`（P4c）或 `manual.rework`；没提交首片则人工/新会话。P7 不做重启自动重放全部 shard。

#### 4.6.4 `review.json` 载体契约（新增，最小侵入；不改 owns/不改内置 reviewer prompt）

Reviewer 只读 outbox 仅 `outbox/review.json` 白名单（`roles/builtin/reviewer.toml:9`；`outboxOwnsFor` 833-839）；新增文件需改 owns 并让旧 override 不兼容。因此把元数据放 **review.json 额外顶层字段**：`ValidateReview` 只读取必需 verdict/summary/issues，未知顶层键被忽略（`validate.go:367-489`；`validateArtifactByName` 只用 ValidateReview，`delivery.go:1779-1803`）；JSON schema 没有 `additionalProperties:false`（`verdict/schema.go:95-119`）。

```json
{
  "verdict": "pass",
  "summary": "...",
  "issues": [],
  "reviewMeta": {
    "files": ["src/a.txt"],
    "coveredAcs": ["AC-1"],
    "toolchain": "go1.27.3"
  }
}
```

冻结：`reviewMeta.files` 非空（reviewer 自报实际审阅的仓库相对文件）；`reviewMeta.coveredAcs` 必须覆盖本 shard 的 RequiredAC 全部（不允许超出）；`reviewMeta.toolchain` 非空（reviewer 自报实际工具链版本）。**Engine 只做客观映射**：
- `meta.RequiredAC = spec.RequiredAC`（配置强制，不用 reviewer 自报替代）
- `meta.RequiredFiles = meta.OwnedExact = reviewMeta.files`
- `meta.Toolchain = reviewMeta.toolchain`
- `meta.Dependencies = []agent.DomainKey{}`、`meta.RequiredDomains = []agent.DomainKey{}`（显式非 nil 空数组，不是“推断”）
- `meta.Covered`：对每个 `ac in reviewMeta.coveredAcs`，从**权威 spec.md** `IndexSpecACs` 定位 `ACSpan`，生成 `Coverage{AC:ac, SourceRef: fmt.Sprintf("spec.md:%d-%d",span.StartLine,span.EndLine), SpanDigest: sha256hex(span.Raw), Complete:true}`；未知 ac / 缺任意 RequiredAC / spec 无该 AC → 不伪造，gate `fragmentCoverageProblem`（`review.go:411-468`）拒为 invalid-human（或提前 needs-human 更清晰）。
- `meta.RunID/Member/Artifact/Base/RuleDigest` 留空、`Source:"review"`；由 `cmdSubmitReviewGated` 用真实 st.ID/step.MemberID/当前 writer HEAD/内部算的 auditBase/RulesDigest 补（2339-2377）。**不信任 reviewer 自报候选/基线/规则摘要。**
- 仍强制的 Gate 条件：槽位收齐；`validateShardACCoverage`（`publication.go:2192-2227`）+ `fragmentCoverageProblem`；member 是槽位绑定成员/独立只读≠写者（`publication.go:2396-2407`）；候选=writer HEAD/干净（1582-1605）；AuditDiff（1609-1628；`worktree/merge.go:296-320`）。
- **若 reviewer 不产出 reviewMeta → 拒 → needs-human，绝不伪造 pass。** 这是 P7 必需协议增补；真实 agent 遵从性是风险（§7.3/§10），测试用 fake 可控。
- reviewer prompt `buildReviewPrompt(st,sess,pkg,spec)` 必须写清 reviewMeta 格式、本 shard RequiredAC 列表、候选是“写者 worktree 当前 HEAD”、只读/唯一可写 `.coagents/outbox/<memberID>/review.json`；说明缺 meta/不覆盖不会通过。不要声称 reviewer 会收到 `ShardMeta`（它只收到 prompt）。`fillRoleStepSpec` 已带 review schema+role prompt。

### 4.7 多 reviewer 成员：最小=每包单审轮转；多审员分片可行但后延

- 可行性：`ReviewShardSpec.Member` 可逐槽位指定成员（`review.go:66-80`；`resolveReviewShardSpecs` 2180-2183 空 Member 才 AllowReassign）；`cmdSubmitReviewGated`/`ReviewGate.Submit` 校验 `meta.Member==spec.Member`（296-308），每 fragment 必须 read-only≠writer（`publication.go:2396-2407`）；同一包多 shard 可指定不同 reviewer，全过才 GateApproved（`review.go:501-573`）。只缺自动每 shard step 派发 + RequiredAC 划分。
- **推荐 P7c-1（最低）**：每包**恰 1 shard**：`ShardID=f"{pkgID}-sh1"`、`Member=round-robin reviewerIDs`、`RequiredAC=copy(pkg.ACs)`、`Sandbox="read-only"`，`RunID/Artifact/Base/RuleDigest` 留空自动补。多 reviewer 成员通过**包间轮转**使用（2 包→r1/r2）。**不要**用 `AllowReassign=true`/空 Member：自动路径要审计具体审阅者，显式设 Member。
- **P7c-2/P7f（可选，P7c-1 稳定后）**：每包 N shard，每个可用 reviewer 一个 shard。选项 A：每 reviewer 都要求全部 ACs（冗余独立复审，简单但工作量×N）；选项 B：按 reviewer 顺序将 `pkg.ACs` 轮转分区（`len(ACs)>=len(reviewers)` 时每人子集，否则 shard 数=min/#AC 并轮转剩余 reviewer）——较符合设计 §174“按工作包或 AC 分片”，但要测 coverage 分区/不足 reviewer。两者在同一 dispatch helper 可插拔；**P7 最小冻结只要求单 shard**；多 shard 不阻塞验收，但产品文案要写“单审轮转已交付；同包多审员分片为后续”。
- reviewer step 的 `RoleID` 用 `roleIDForMember(sess,member)`（`commands.go:763-765`），不硬编码（保持从 frozen 取）；`fillRoleStepSpec` 自动 Schema=review/RolePrompt/Sandbox=read-only/OutboxOwns。`reviewer` 角色 prompt 已要求只写 `outbox/review.json`、不改代码；`AgentRunner` 对 `StepKindReview` 自动补 review schema（`delivery.go:56-61`；fillRole 已有）。

### 4.8 现有测试为何过 + 旧测试不得改

- 见 §1.4 的证据。审阅全是测试手工驱动：`e2e_test.go:211-220`、`auto_merge_test.go:313-322`、`cards_test.go:721`、`manual_merge_test.go:42`、`workbench/cards_test.go:1687-1805`；无测试依赖“writer 完成自动出现 reviewer step”。
- P7 的 opt-in + 仅 analyst artifact 触发 + 仅 AutoReview 包的自动 gated 提交 → 对旧行为最小侵入；加字段零值兼容，**预计不需要调整/弱化任何旧断言**。禁止为流程改 `autoWaitPkgStatus(..., PkgAwaitingReview)`、`autoSubmitAllShards`、`TestM2FrozenParallelPackagesReviewAndRework` 等。若新代码需要改旧测试→停下重审设计，优先用新 opt-in 测试隔离。
- 新增守门测试（§7.3 P7c）：`TestP7LegacyPackagesWithoutAutoReviewDoNotAutoDispatch`（writer done 后仍 AwaitingReview、无 review step、手工 review 旧路径照旧）；`TestP7AutoReviewShardedPackageNeverCallsLegacyApplyReview`。

---

## 5. C：worktree / 并发安全（如实冻结最小交付边界）

### 5.1 现状（事实）

- 生产**只**在 run 初始化创建 mission：`prepareRun` 调 `initRunMission`（`commands.go:493`；`publication.go:1258-1320`）；`worktree.NewManager` 仅在 1294 用于 mission branch/worktree；**全仓无生产 `CreateMemberWorktree*` 调用**（仅 `worktree/manager.go:308-342` 定义，`e2e_test.go:78-92` 与各测试手工建；`workbench/cards_test.go:1691-1698` 注释“真实产品由 driverboot/工作树管理提供”）。
- `buildSessionBindings` 给所有成员 `Cwd=dir`（`control.go:458`）；`StartSession` 把 binding Cwd 写进 `MemberBinding.Cwd/Worktree`（`commands.go:255-258`；无 Cwd 兜底 `st.Cwd/sess.Dir`）；`registerPackages` 选 worktree=`worktrees[pkg]`→`sess.Bindings[assignee].Worktree`→`st.Cwd`（708,721）。默认桌面 `MissionRef` 空，`initRunMission` 会设规范 `coagents/<run>/mission` 并建 `<repo>/.coagents/worktrees/<run>/mission-wt`（1278-1320）。
- `canAdmit`：同成员全局互斥（`scheduler.go:91-108`）；同 worktree 写者互斥（142-145）；Write/Read 域 Unknown 保守互斥（146-168）；依赖必须 `PkgPublished`（110-127）；tombstone/store tombstone 屏障（171-263）。**全部保留，不因 P7 放松。**
- 默认 worktree=dir 的后果：①写者 commit 到用户当前 checkout 分支（未提交用户改动可能被带进 writer 的 diff/commit 或脏树阻断审计）；②同 worktree 写者串行（即使 owns 不交）；③多包 commit 叠加导致范围审计问题（§5.2）；④mission 是独立分支（创建自 repo HEAD），写者 commit 使主分支前进、mission 尚未包含；`work=manual` 只合 mission，不自动合回 main。**P7d 完成前不得宣称“每成员 worktree 隔离/并行写”。**
- `worktree.Manager.CreateMemberWorktreeAt(ctx,memberID,baseOID)`（`manager.go:314-341`）建分支 `coagents/<run>/<memberID>` 与路径 `<repo>/.coagents/worktrees/<run>/<memberID>`（基于 `WorktreesDir` 292）；拒绝已存在分支/路径；`CreateReviewerWorktree` 建 detached `review-<member>`（350-386，P7 最小不使用）。`.coagents/` 已被 repo-local git exclude 排除（`manager.go:226-256`），outbox/worktree 不进 commit。

### 5.2 共享 worktree 的安全/正确性判断

- **调度安全（不会两条写流同时改同一树）：是。** 同 worktree 写互斥 + 成员互斥 + 写域/tombstone/stop 证明保留；串行是调度层安全。
- **正确性（交付/合并）：仅全序依赖链可接受。** 反例：WP1(coder.c1)、WP2(coder.c2) 独立，工作树 main；WP1 commit c1；WP2 随即在 c1 上 commit c2。WP1 未合并前 WP2 的 `auditBase=merge-base(mission,c2)` 仍为初始 base，`AuditDiff(base..c2)` 同时含 WP1 owns 与 WP2 owns → 越界/登记失败（`publication.go:1609-1628`；`worktree/merge.go:317-320`）。只有 WP1 先合并进 mission，audit base 才推进为 c1，WP2 diff 才干净。所以最小实现必须在 P7 自动 plan 强制全序依赖链（§4.3），并在验收/产品文案写“当前为串行协同：后包等前包通过并合并后才开始”。这仍是真实多成员（coder1/coder2/reviewer1/reviewer2 轮流参与）但**不是并行**。
- **风险补充**：共享写者改主工作树——用户并行编辑/未提交改动、切分支、hooks 可能让写者失败/diff 污染或改动用户文件；写者失败路径可能留下未提交脏改动，人工处理。Mission 分支虽独立但从初始 HEAD 分叉；不提供“回滚用户工作树”。P7 最小 E2E 只用干净临时仓库+fake runner，不等于真实用户仓库安全；这些必须登记为已知限制。

### 5.3 如做 per-member worktree（建议 P7d；创建时机/Worktrees map/审阅与合并影响）

**推荐方案 A（Engine 在 plan 派发时创建；对 continue/重启同样适用）**：

- 在 `maybeDispatchPlanFromAnalystStep` 完成 plan 校验+分配后、`registerPackages` 前：`wm, err := worktree.NewManager(ctx, repo, st.ID, st.BaseOID)`（mission 分支已由 `initRunMission` 建在同 base，`NewManager` 校验通过；`st.BaseOID` 必须 hex）、`ctx` 超时约 30s；对每个将被分配的写成员（非只读 coder）调用 `wm.CreateMemberWorktreeAt(ctx, string(member), baseOID)`；得 `Worktrees[pkgID]=memberWt.Path`（同成员共享其 member worktree；不同成员不同）。失败→整份派发失败：needs-human，best-effort `worktree.CleanupWorktree(..., keepRef=baseOID, allowDiscard=true)`/删本次新建分支（必须在创建前记录 existed；不删用户既有分支）；不建包。
- `registerPackages(..., worktrees=Worktrees, ...)` 已用 map（`commands.go:708,721`）→ 写步骤 `Worktree/Cwd=memberWt.Path`；写者 `defaultActionPlan` 仍 `Identity=canonicalRepoIdentity(st)=repo`、keys=owns 相对路径；`ScopeAdmitGate` 把 worktree 内绝对路径按 step.Cwd 换算回 repo 相对键（`scope_gate.go:65-83`），并以 `RepoIdentity=repo` 匹配写域（`delivery.go:288-297` 注入 `runSpec.RepoIdentity`）；outbox keys 同样匹配。**门控兼容，不需放松任何 Scope 检查。**
- **审阅**：自动 review step `Cwd/Worktree=候选写者 worktree`（`packageCandidateWriter` 的最新写者；per-member 下就是分给该包的成员 worktree），可读真实候选；P7 最小不创建 detached reviewer worktree（省成本）。若未来要强“审阅快照不可被写者改”：`CreateReviewerWorktreeAt(ctx,repo,worktreesDir,reviewerMember,HEAD)` 并用其 path 作 Cwd；`launchStep`/collect 按 Worktree 路径即可；当前 reviewer 读域未知会让写者等待其结束（§4.6.2），候选树在 review 期间不会被另一写者改。多个 reviewer 同包（P7f）各步绑同一候选写者 worktree；并发只读 OK；同 reviewer 成员在飞互斥仍生效。
- **合并/发布**：`prepareAutoMergeRequest` 的 `Branch` 由 `worktree.MemberBranch(st.ID, writer)` 生成（`publication.go:1638-1641`），与 per-member 分支名 `coagents/<run>/<member>` 一致（此前共享 tree 时该 Branch 是虚构标签，但 `executeMergeLocked` 只用它做 HEAD 校验/审计字段，不做分支名验证：`publication.go:534-539,562-565`，所以也能跑；per-member 后 `sourceBranch` 真实）。`reviewGateForPackage` 用 `autoAuditBase(mission HEAD,cand)`；独立不同成员候选都从初始 base 分叉，merge-base=base、各自 diff 只自己的 owns → 都通过。相邻合并（顺序手动）由 Git `--no-ff --no-edit`，owns 不相交保证无冲突（若交叉已被 §4.3 拒）；同成员多包必须 depends 链（前包已合入 mission → merge-base 推进到前包候选 → diff 只后包 owns）。`worktree.WorktreeDirty` 写者提交+outbox ignored 后干净；`pkg.Worktree` 持久化；人工/自动发布沿用 `prepareAutoMergeRequest`→`PublicationRequest`→`worktree.Merge` 精确 OID，不新开绕过。
- **必须同时处理的限制**：
  - `canColdStart` 的 `frozenCwd := firstNonEmpty(bindingFrozenCwd(sess,member), mb.Cwd, st.Cwd, sess.Dir)`（`delivery.go:1094`）取 session 级 `FrozenRules.Binding.Cwd`（`1114-1124`=dir），而 per-run/per-member step Cwd=`.../worktrees/<run>/<member>` → **session-expired 自动冷启动会因 cwd 不一致被拒→needs-human**（安全方向，不伪停/不自动重跑；但真实驱动冷启动退化为人工）。若必须恢复冷启动，需改 `canColdStart` 接受“该 step 自身先前已验证的 worktree 路径（`StepSpec.Cwd` 不可变）/per-run BaseOID”作冻结 cwd 并加回归；超出 P7 最小，建议登记残余，**勿偷偷放宽到任意 Cwd**。
  - `MemberBinding.Worktree/Cwd` 只在 session 开始时冻结一套；P7d 只把工作树路径放入 `Worktree` map/StepSpec，**不要**改 frozen `FrozenRules.Binding.Cwd`/digest；`workbench.continueSession` 的 `ValidateBindings` 仍以冻结 binding 校验（不检查 Cwd），不受影响。
  - 重启：`loadFromDisk` 恢复 `pkg.Worktree`/steps；gate 内存丢失；`DisableAutoResumeQueued` 不自动续跑旧 queued 写者；member worktrees/branch 持久留着；新 run 用新 runID 路径（不冲突）；**不添加自动清理**（设计允许保留；清理需人工/后续）。`start_rollback` 不需改（P7d 创建发生在 session 已冻结、persist 之后；若担心回滚，需把创建纳入命令前或显式清理，至少不把已成功 run 的 worktrees 删掉）。
  - 同一 member worktree 多包无依赖→拒（§4.3）；同一包 rework/人工续改复用 initial worktree（`startReworkAttempt` 用 pkg 首个 step wt，`delivery.go:1167-1174`；`manualRework`/`packageCandidateWriter` 同源 554-560），per-member 下仍一致。
  - 审阅步骤 `Cwd/Worktree` 是写者 worktree，不在 reviewer 冻结 `FrozenRules.Binding.Cwd`；`canColdStart` 对 review 的 `RequestedCwdCheck` 也会因此拒绝（同样保守）。
  - 失败清理若需删分支：现有 `worktree` 包无 `DeleteBranch` 导出（`CleanupWorktree` 仅 remove worktree 不删分支，`manager.go:400-426`）；可选新增小 helper 或失败时只记 needs-human 不自动删（记录遗留）。测失败注入。
  - 测试 fixture：P7 E2E 用 `MissionRef=""` 规范 mission（见 §7.5 P7e），不要沿用 `fixture_test.go` 默认 `refs/heads/main`（非规范，会被 `reviewGateForPackage`/`validateRunMissionBinding` 拒）。

**备选 B（workbench 在 `session.start` 前预建 member worktrees）**：需 workbench 先定 runID（`target+"-run-1"`）与 baseOID（repo HEAD/规范 mission HEAD），先于 Engine `initRunMission` 建 mission branch，失败时清理 mission+members（Engine startRollback 会把预存在 mission 当“命令前已有”不删）；bindings Cwd 设成各自 worktree（FrozenRules.Binding.Cwd 一致→冷启动可用）。但 `session.continue` 新 run 的 `FrozenRules.Binding.Cwd` 是 session 级不可按 run 改（仅覆盖首 run 可行），且 workbench 做 git 写/超时/回滚复杂。**不推荐作为 P7 主方案。**

### 5.4 不做 per-member worktree 的诚实交付范围

- P7b/c/e 可交付“真实 Engine/git + fake Agent 的**串行协同闭环**”：analyst→多 coder 成员轮转（依赖链）→reviewer 成员轮转→门→manual merge；但**不得**宣称“多 coder 可靠并行/每成员隔离/不污染工作区”。
- 若要在不夸大前提下展示“每角色多成员”，建议至少 P7d-1（每成员 worktree）：约 1.0–1.5 人日（含测试/失败路径/冷启动文档），无不可克服安全障碍，但属新增行为需独立审核。若时间不够，宁可把 P7 文案限定为“串行协同”也不要把共享 worktree 说成隔离。

---

## 6. D：合并/终验与最小可演示闭环

### 6.1 `work=manual` 下已经可用的链路（P4c）与缺口

**已可用（有真实测试）**：

- gated `review.submit`（含 `ShardID`+`ShardMeta`）→ `ReviewGate` 收齐→`GateApproved`→`cmdSubmitReviewGated` 置 `ReviewPassed=true/ApprovedSHA=cand/Status=PkgPassed` 并 `publishPassedPackage`（`publication.go:2384-2441`）；
- manual gate 分支 `registerManualGatedPassPending`（1486-1549）用 `PublicationManager.PublishWork` 登记 durable `PendingCandidate(ManualOnly=false)`，置 `PendingDigest/PendingCandidateSHA/Status=PkgPassed/Reason=…等待用户确认合并`（1498-1502,1534-1547）；
- `buildRunCards` 走 `buildMergeCard`（`cards.go:270-278,950-1042`）；`mergeActionClaim` 在 pending/`ReviewPassed`=`ApprovedSHA` 一致、无 blocker、mission 上下文可用时 enabled（743-787）；M3 `package.merge` 卡片命令已接线（`workbench/cards.go:65-143`，白名单 67-75）；`CardAction` 首击只建确认，`ConfirmCardAction` 重读视图/校验 ExpectedDigest/Candidate/Dangerous/Reason 后发送（P4c 既有）；真实链路模板 `workbench/cards_test.go:1687 TestBackendP4cManualApproveAndMergeThroughRealEngine`（手工预建 worktree+手工 2 shards+`package.merge` 真实 Git）；
- `package.merge` 成功后 `PkgPublished/MergeCommit`、写域释放、mission 真 merge commit/pending 对账；依赖包由 `scheduleAfterChange` 在 `canAdmit` 查到 `PkgPublished` 后放行（`scheduler.go:110-127`）。

**缺口（P7 必须补）**：

1. 无自动审阅 step 派发（`enqueueReviewForPackage` 零调用且质量不足，§1.1）。
2. 带 shards 包无自动 gate 提交；手工 `review.submit` 要外部构造 `ShardMeta`，真实 reviewer prompt 不产出这些声明（`review.go:411-468` 要求 `RequiredFiles/OwnedExact/Dependencies/RequiredDomains/Toolchain/Covered` 全存在；`verdict/schema.go` 与角色 prompt 都未教 reviewer）。
3. 无自动 `ReviewShards` 构造/无 reviewer 成员↔包或分片分配。
4. 真实多 coder 隔离/并行未做（§5）。
5. 无 analyst 终验（`verdict.json` 只收集，不触发对照；`verdict.ValidateVerdict` 仅 tests/独立验证函数；无终验驱动）。无 `work=auto` 生产 UI（`buildStartPayload` 固定 `WorkMerge:"manual"`，`control.go:565-575`；MaxRounds=0→Engine 默认 3，`engine.go:196-198`）。
6. 无 done→自动 finish/收尾；run 结束需用户点/CLI finish（不影响手动卡）。
7. `CmdPublishPackage` 旧命令只做状态确认（可写任意 `MergeCommit`，不做真实 Git 合并，`commands.go:1306-1350`），workbench 不暴露；**不可作验收合并路径**。

**无 shards 时（复核 §1.3）**：legacy pass→`PkgPassed/ReviewPassed=true`；`publishPassedPackage(gate=nil)` 不登记 pending；merge 卡缺 pending→disabled；approval 卡因 `ReviewPassed=true`/`PkgPassed` 不出（`cards.go:878-880`）；`manual.approve` 也救不了（要求 `ReviewCandidateSHA` 非空且 `!ReviewPassed`，`cards.go:717-735`，而 legacy review 不设 `ReviewCandidateSHA`，`commands.go:1262-1265`）。**因此要真实合并/人工合并，P7 必须为自动派发包配置至少 1 个 ReviewShard 并按 gate 协议提交；不新增“省掉 shard 的 manual 合并”旁路。** `work=auto` + 无 gate 只停 passed+真实原因（1412-1415）；`work=auto` 有完整 gate 才自动合并。

### 6.2 最小可演示闭环（推荐验收脚本；真实 Engine/git + fake Agent；非真实模型/真窗 PASS）

**前提**：`coagents -backend engine`（或库 OpenEngineApp/Backend；默认 `-backend local` 无这些能力）；`MissionRef` 用默认（空→Engine 按 run 生成规范 `coagents/<runID>/mission`；测试不要沿用 `fixture` 默认 `refs/heads/main`，参考 P4c workbench test 把 `f.missionRef=""` 并让 Engine 建 mission，`cards_test.go:1687-1705`）。默认角色 `analyst`（只读，第一成员）作为首步。

1. **P7a**：打开 Git 工作区 → M3 角色团队配置：`coder` 选 2 个可用实例（`coder.c1`/`coder.c2`，如测试用两个 fake available 实例或两个真实 dsh instance；fake 需能过 `ResolveBindings` 预检的 Cert/权限），`reviewer` 选 2 个只读可用实例（`reviewer.r1`/`reviewer.r2`），analyst 保持只读（可选多成员但首成员默认）。保存在 user 或 workspace；新会话冻结含这些成员；旧冻结会话不变。（P7d 未做：两 coder 串行；两 reviewer 包间轮转。）
2. **发首条输入** → `buildStartPayload` 冻结所有 enabled 模板，首步为 analyst 只读成员。Runner（fake）写 `outbox/spec.md`（`## 验收标准` 下 `### AC-1`/`### AC-2`）与 `outbox/plan.json`（WP-1 owns `src/a.txt`, AC-1, assignee 空；WP-2 owns `src/b.txt`, AC-2, depends ["WP-1"], assignee 空）→ 完成。
3. **P7b**：Engine 自动校验 spec/plan（KnownACs={AC-1,AC-2}；CoderMemberIDs={coder.c1,coder.c2}；assignee 空→轮转 WP1=coder.c1、WP2=coder.c2；reviewerIDs={reviewer.r1,reviewer.r2}→shard1 Member r1、shard2 Member r2；owns 不交；依赖合法）；写 authority `handoff/spec.md,plan.json`；注册 2 包（AutoReview=true，ReviewShards 各 1 个 RequiredAC=包 ACs）；prompt 两份；WP1 initial 先入队/启动；WP2 等待发布。
4. **P7c**：coder.c1 在 worktree 写 `src/a.txt` 并真实 `git commit`（fake runner 真 commit；WriteState=written）；Engine 写者 Done→AwaitingReview→自动派 `review WP-1 sh1 Member reviewer.r1`（Cwd=候选 worktree）；r1 只读审阅后写 `.coagents/outbox/reviewer.r1/review.json`（pass+reviewMeta.files=[src/a.txt], coveredAcs=[AC-1], toolchain 非空）→ 自动 gated submit：candidate=writer HEAD、auditBase=merge-base(mission,cand)、gate 收齐→Approved→pending 登记→PkgPassed；卡片出现 `merge` 卡 enabled（`[merge, rework]`）。
5. **人工合并 WP-1**：M3 点合并（危险确认、填原因；actor=local-user；已有 P4c 路径）→ `package.merge` 在 loop 同步 `worktree.Merge --no-ff` 合入 mission → PkgPublished+MergeCommit（精确 OID、AuditDiff、写域闭合、pending 对账）→ 写域释放；依赖 WP-1 的 WP-2 由 `scheduleAfterChange` 准入（`canAdmit` 检查 `PkgPublished`，`scheduler.go:110-127`）。若 WP-2 无依赖提前启动，共享树会范围审计失败（故 depends 链；P7d 后可不同成员并行独立包）。
6. **WP-2**：coder.c2 写 `src/b.txt` 并 commit（共享树时必须在 WP-1 合并后；per-member 树时 base 仍是初始 base 也 OK，merge-base 推进/审计只含 WP-2 owns）；自动 review r2；gated pass→pending→merge 卡→用户确认→PkgPublished。断言 mission 分支包含两次真实 merge commit（parents [missionHead,candidate]）、mission-wt 有 `src/a.txt`,`src/b.txt`，两条 PkgPublished、`ReviewPassed/ApprovedSHA` 与候选一致、审阅人为不同成员、无 needs-human/无假通过，audit event/feed 真实。
7. **可选回归**：reviewer 写 blocker fail→`applyValidatedReview` 自动派同成员 `StepKindRework`（`startReworkAttempt`，`delivery.go:1158-1247`，消耗轮次/不超 MaxRounds=3）；rework 完成→新 CodeVersion→自动派新 review（§4.6）；或对 pending 用已有 `manual.rework` 测续改→新候选→重审→重新 pending。P7c 必须在 rework/resume 完成路径再自动派审。
8. **终验**：本闭环**不含** analyst 自动 verdict 终验。可在所有包 published 后由用户再发消息让 analyst 读结果，但新 run 的 `Handoff` 为空，旧 run 权威 handoff 不会自动带入新 run（既有跨 run 限制）；若要“自动终验”留 P7f：全部包 published 后由 Engine 自动造 analyst 终验 step（读 spec+verdict/report/reviews），校验 `verdict.ValidateVerdict(raw,KnownACs)`、逐 AC 一项/证据非空/overall 一致→仅展示/人工确认，绝不替代 review gate 的 publication。P7 不需要它即满足用户“协同工作”的本地可演示核心；**文档不得把“终验”写成已交付**。

### 6.3 work=manual vs auto、approval 与终验

- desktop/Backend 生产当前只能 manual（`buildStartPayload` 固定 `WorkMerge:"manual"`）；merge 卡/审批/人工打回是 P4 已验路径，**P7 默认走 manual**。P7 不新增“自动合并开关 UI”。
- `work=auto`（测试/未来配置）在自动审阅+shards 可用后，理论上 gated pass→`publishPassedPackage` 自动 `AutoMergeWork`→`PkgPublished`；仍依赖 per-member/串行链正确性与 mission 上下文，且无生产入口设置 auto，**不作为 P7 验收路径**；以后需要 UI allowlist/冻结写入 `FrozenRules.Merge` 与 auto/manual 冲突回归，留后延。
- `manual.approve`：仅 work=manual、状态 Reviewing/NeedsHuman、候选=`ReviewCandidateSHA` 且真实候选、`ReviewPassed=false`、gate 非完整通过、无 blocker/durable blocker、无同候选 pending、mission 上下文可用、`ReviewedDiff+Confirmed+Reason+Actor`；只登记 ManualOnly pending，不合并、不计自动通过（P4c 既有）。**它不是 P7 主路径**；自动 review 期间若首片已提交且 gate 未完成，approval 卡可能如既有逻辑出现（ManualOnly 不会冒充审查通过）；后续完整 gate pass 可覆盖 pending 为 gate-pass（既有语义）。
- `main=manual`（mission 合回工作区主分支）仍未做（P7 不涉及）；共享 worktree 写者在 main 的 commit 也不等于正式 mission→main 合并（§5.2 风险）。
- **analyst verdict 终验**需要单独设计（终验 step 的触发条件/谁读哪些产物/`verdict.json` 校验与展示/与 published/merge 的顺序/失败不覆盖 gate 结论）；本 P7 不驱动。

---

## 7. E：实施分片计划（P7a→P7e，P7d 是“并行/隔离”分水岭；P7f 后延）

> 建议顺序：**P7a → P7b → P7c → P7e（先串行链闭环）→ P7d（每成员 worktree，再把 E2E 升为并行）**。P7d 若时间不足，P7e 仍可在共享 worktree+全序 depends 链上交付并如实限定文案。P7f 的多审员每包多 shard 后置。每片按仓库流程：自审→无上下文独立只读审核→修复复审→主控精确提交；不得为了新测试改弱旧断言。估算为设计估计（不是承诺），合计最小（a–c+e，不含 d）约 3.0–4.3 人日；含 P7d 约 4.0–5.8 人日（不含真窗/真实模型验证）。

### 7.1 P7a 角色-多成员-多实例配置（必做）

- 写集：`internal/roles/roles.go`(+test)；新 `internal/workbench/roles_config.go`(+test)，`control.go`/`backend.go` 小改（summary 字段/白名单/缓存失效）；`internal/ui/m1.go`（类型/View 拷贝）、`internal/ui/m3.go`（M3View 字段、draft/controller）、`internal/ui/mygo.go`（M3Actions/default/渲染；可拆新文件）、UI 新测试。不改 cmd/driverboot。
- 关键 API/函数：`roles.RestoreWorkspaceDefault`；workbench `set-role-members`/`restore-role-default` handlers、`validateRoleMembersForSave`（实例/状态/模型/caps/sandbox/只读约束/ID）、`saveRoleMembers(scope,workspace)`、`restoreRoleDefault`；UI `RoleMemberSummary/RoleEditView`、`OpenRoleEditor/Add/Remove/SetRoleDraftMember/SaveRoleDraft/RestoreRoleDefault` + render card。
- 新增测试：见 §3.5（workbench `TestP7RoleMembersSaveReloadPreservesPromptOwnsAndFreezesNewSessionOnly`、`TestP7RoleMembersValidationRejectsWithoutSideEffects`、`TestP7RoleMembersScopeRulesAndRestore`、`TestP7RoleEditDoesNotCreateEngineCommandsOrRuns`；roles `TestRestoreWorkspaceDefaultOnlyRemovesWorkspaceOverride`；ui `TestM3RoleEditControllerDraftLifecycle`、`TestM3ViewCarriesRoleTeamsAndDiscoveryInstances`、`TestM3RoleEditDraftSurvivesViewRefresh`）。
- 旧测试影响：预期无断言修改（新字段零值兼容）；`TestP2RoleTemplatesWorkspaceAndGlobalOverrides`/`TestM3*` 继续过。若需改先审是否全结构比较。
- 风险/回滚：UI 信号保持/真实 mygo 渲染不可自动测（real-window BLOCKED）；保存 full template 可能改写 prompt 换行（字节比对测试）；workspace/user 遮蔽（明确 scope 规则）；LocalEngine 不显示可编辑（不能假成功）。回滚=恢复默认删 override；代码 revert 新 handler/字段。
- 估算：1.0–1.5 人日。

### 7.2 P7b 计划→工作包自动派发（必做）

- 写集：新 `internal/engine/p7_plan_dispatch.go`；`delivery.go`（只读无包分支 hook）；`state.go`（`PackageState.AutoReview`；`StepSpec.ShardID/ReviewRound` 可在本片或 P7c 定义）；`scheduler.go`（弃用/删除旧 `enqueueReviewForPackage` 可放 P7c）；`commands.go` 仅必要小 helper（`registerPackages` 签名可不动，先 `registerPackages(...,false)` 后给新包置 AutoReview；不改旧调用语义）；不改 workbench。
- 关键函数：`maybeDispatchPlanFromAnalystStep(st,step)`；`latestAnalystArtifact(st,name) (*ArtifactRecord,[]byte,error)`（SHA 校验）；`dispatchPlanArtifacts(st,step,spec,plan)`；`validateAutoPlan(plan,opts)`（空 AC/包 ID/owns overlap/全序链/reviewer/coders 空）；`assignPackages`（round-robin，显式保留）；`buildAutoReviewShards`（每包 1 shard、reviewer 轮转）；`buildPackagePrompt`；`writeAuthorityHandoff` 调用；`recordPlanDispatched/Rejected`（event/feed）。
- 新增 engine 测试：
  - `TestP7PlanDispatchCreatesPackagesFromAnalystArtifacts`：spec+plan 真实 outbox artifacts→packages/assignees/shards/steps/prompts/handoff root/once；可断言 ReviewShards RequiredAC=包 ACs、Member 轮转、steps Member/ReadOnly/ActionPlan owns、authority root 原文 SHA 与 artifact 一致。
  - `TestP7PlanDispatchRejectsInvalidPlansWithoutSideEffects`：缺 spec、spec 无 AC、未知 AC、非法 JSON、空 AC、非 coder/未知 assignee、重复/前缀 owns、包 ID 非法、无 coder、无 reviewer、共享树无 depends 违反全序链；断言 `NeedsHuman` 真实原因、0 packages/steps、root 未写；复跑有效计划可成功。
  - `TestP7PlanDispatchDefersOnBlockingQuestionsAndDispatchesAfterAnswer`：blocking questions+plan 同一步→不派；回答→Continue 步骤（可不再写 plan，latest artifact 仍找到）→派发；无 pending blocking 才派。
  - `TestP7PlanDispatchIsIdempotent`（再次触发/已有包跳过；不重复 steps/feed）；`TestP7PlanDispatchCoderRoundRobinAndExplicitAssignee`；`TestP7PlanDispatchReviewerRotationOneShardPerPackage`；`TestP7PlanDispatchRequiresCanonicalMission`（可并入 E2E）。
- 旧测试影响：**应为零**（旧测试没有 analyst 写 outbox plan.json；grep 已核实）；不要改 `autoSubmitPackages`/`autoSubmitAllShards`。
- 风险/回滚：analyst 真实输出不符 IndexSpecACs（heading/AC 名）→安全拒绝 needs-human；plan 自动派发会把“仅 analyst 场景结束后无动作”改为“自动起包”（即便无 P7a，内置三角色都有 coder/reviewer，所以会触发；这是 P7 产品行为，UI/文案需告知）；共享 worktree 需全序依赖链；失败原子性。回滚：revert 此片/触发条件关闭（旧路径未改）。
- 估算：0.5–0.8 人日。

### 7.3 P7c 自动审阅派发 + gated 提交（必做）

- 写集：新 `internal/engine/p7_auto_review.go`；`delivery.go`（`finishStep` default+rework done 调 `dispatchAutoReviews`、`StepKindReview` 分支加 AutoReview 路由）；`state.go`（若 P7b 未加 `ShardID/ReviewRound`/`AutoReview`；`Pending*` 已有）；`scheduler.go`（移除/弃用 `enqueueReviewForPackage`）；`review.go`/`publication.go` 原则上不改 gated/gate 语义（只调用/复用）；`workbench` 不改（`M3Cards` 自动显示）。可选在 engine 内部加 coverage 展开 helper（用 `verdict.IndexSpecACs`）。
- 关键函数：`dispatchAutoReviews(st,pkg)`（AutoReview+AwaitingReview+WriteWritten+同 ReviewRound 去重）；`buildReviewPrompt`；`parseReviewMeta(raw)`（顶部 `reviewMeta`）；`autoShardMeta(st,pkg,spec,raw)`（客观映射 reviewer 声明+spec spans；缺/错不补，交 gate/needs-human）；`submitAutoShardReview(st,pkg,step,raw)`（算 cand→`cmdSubmitReviewGated`→处理返回）；`autoReviewShouldFailClosed`（无 raw/无 reviewer/写者未证实→needs-human）。
- 新增 engine 测试：
  - `TestP7AutoReviewDispatchedAfterWrittenPackageOnly`：AutoReview 包 writer WriteWritten→生成 review step（Kind/Member/ShardID/ReviewRound/Cwd=writer worktree/ReadOnly/空写 ActionPlan/Schema review/FrozenRulesDigest/OutboxOwns）；WriteNone/Unknown→不派、needs-human；`AutoReview=false`→保持旧 AwaitingReview 无 review step。
  - `TestP7AutoReviewGatePassRegistersManualPendingAndMergeCard`：fake reviewer 写带 `reviewMeta` 的 outbox review.json（真 commit 候选）→gated pass→`PkgPassed/ReviewPassed/ApprovedSHA/PendingDigest/PendingCandidateSHA/PendingManualOnly=false`、Projection.Cards 有 enabled merge+rework 卡、Actions 精确 `[merge,rework]` 且 merge dangerous；无 reviewer 自填/未通过时绝无 pending/PkgPassed。
  - `TestP7AutoReviewMissingOrInvalidMetaNeverPasses`：无 reviewMeta/缺 files/coveredAcs 少 RequiredAC/toolchain 空→`PkgNeedsHuman`（原因），无 pending/passed、无 merge enabled；后续既有 manual 工具不因旧候选冒充。
  - `TestP7AutoReviewFailureRoundTripsReworkAndNewReview`：blocker fail→自动 `StepKindRework`（同 assignee/worktree/backend session、消耗轮次）→rework done→CodeVersion++→新 review step（ReviewRound=新 CodeVersion）→pass；第二轮 gate 收齐 count 正确；达 MaxRounds 后 needs-human 不派第 4 轮（既有）。
  - `TestP7AutoReviewRotationAcrossPackages`（2 包→r1/r2；可按内部 helper 单测，E2E 在 P7e）；`TestP7AutoReviewRestartWithPartialShardsStaysUnknownNoFakePass`（可选；Gate memory false、approval 卡可用或 needs-human）；`TestP7LegacyPackagesWithoutAutoReviewDoNotAutoDispatch`、`TestP7AutoReviewShardedPackageNeverCallsLegacyApplyReview`。
- 旧测试影响：预期零改动；**不得改**旧 auto_merge/cards/e2e 的等待/手工提交；不得放宽 `fragmentCoverageProblem`/gate/`applyReview` 既有 sharded-needs-human 行为（仅 AutoReview 分流）。
- 风险/回滚：真实 reviewer 是否产出 reviewMeta（不产出→needs-human，不假通过；真实模型/真窗验证 BLOCKED；fake 可控）；无 P7d 时 Cwd=共享 worktree 多包独立需链；reviewer ReadKeys Unknown 会让写者等待（安全但吞吐下降）；reviewer 失败/无产物→needs-human 非重派（P7f 可加 retry）；重启部分 shard 不自动重放；多 shard 后置。回滚=AutoReview 置 false/旧路径（未改）。
- 估算：1.0–1.5 人日。

### 7.4 P7d 每成员 worktree（强烈建议；决定能否如实说“并行/隔离”）

- 写集：`internal/engine/p7_plan_dispatch.go`（派发时建 member worktrees/生成 `Worktrees` map/失败清理）；`worktree/manager.go` 现有 API 复用（如失败需新 `DeleteBranch` helper 可加 worktree 包+测试）；`delivery.go` 可能无改（worktree 经 registerPackages/`Worktrees` 带入）；测试 `internal/engine/p7_worktree_test.go`；P7e E2E 把 `MissionRef` 规范建 mission。**不改** P4 scope/stop/gate/manual 路径。
- 关键实现点：创建时机=plan 校验/分配后、registerPackages 前（方案 A），用 `st.BaseOID`；`Worktrees[pkgID]`；同 assignee 多包依赖链新规则；`pkg.Worktree`/steps Cwd；review step Cwd=候选写者 worktree；失败原子清理（记录新建分支/路径；不删已有）；见 §5.3 全部限制/回退。
- 新增测试：`TestP7PlanDispatchCreatesPerMemberWorktreesAndLeavesMainUntouched`（两 coder worktree 路径/分支正确；写者 commit 后各自 HEAD 前进、repo main HEAD 不变；pkg.Worktree/steps Cwd 对应）；`TestP7PerMemberWorktreesAuditEachPackageOwnsCleanly`（两独立包各 commit；`AuditDiff`/pending 各自通过；对照共享树失败反例）；`TestP7SameMemberMultiplePackagesWithoutDependsRejected` / `...WithDependsChainAccepted`；`TestP7MemberWorktreeCreationFailureLeavesNoPartialPackages`（可注入冲突分支/非法 BaseOID）；`TestP7ColdStartWithPerMemberWorktreeFailsClosedToNeedsHuman`（记录既有限制，不假冷启）；E2E 在 P7e 覆盖真实 merge/manual rework/restart。
- 旧测试影响：无（仅 AutoReview 自动计划路径建 worktree；旧手工流程不变）；不改变 `worktree.CreateMemberWorktree*` 自身语义。
- 风险/回滚：冷启动退化（`canColdStart` cwd vs per-run worktree；保守 needs-human）；失败清理与遗留分支（不删既有；成功 run worktree 保留=设计允许）；同成员多包依赖约束可能令一些计划被拒（给清晰原因，让 analyst 增成员/加依赖）；reviewer Cwd 变动（同 reviewer 跨包 worktree 的真实 backend session cwd 兼容性未知→真实驱动未验，fake/Engine 测试可）；mission/分支索引与 fixture 需 `MissionRef=""` 规范路径。回滚=不再创建 member worktree 回全序共享链（内部 const/开关或 revert 小片）。
- 估算：1.0–1.5 人日（含失败路径/测试/文档）。

### 7.5 P7e 协作闭环 E2E/回归/文档（必做；依赖 P7a-c；P7d 后覆盖并行）

- 写集：新 `internal/workbench/p7_collaboration_test.go`（复用 `fixture_test.go`/`p3` helpers/`cards_test` 的 Git 辅助或复制最小 helper；真实 Engine+git+scripted Agent）；可能 `internal/engine/p7_e2e_test.go`；`docs/design.md` 新 §28 P7 落地记录；`docs/superpowers/HANDOFF.md §0/§12`。不改旧测试断言；只在必要时补 test-only helper。
- 新增测试建议：
  - `TestBackendP7PlanToManualMergeThroughRealEngine`（核心验收）：经 Backend 真实角色模板/预检/发首条输入→analyst fake 写 spec/plan→（P7d：per-member worktree）两 coder 真 commit→（AutoReview）两 reviewer 写 review.json+reviewMeta→自动 gated pass/pending→M3 视图 merge 卡 enabled→`package.merge`（危险确认）→两包 PkgPublished、Mission 真 merge commit、mission-wt 文件存在、有序推进、无 needs-human；断言无 Reviewer 伪造/无跳过 gate。
  - `TestBackendP7AutoReviewFailureTriggersReworkAndRepass`（审阅 fail→rework→重审 pass→merge）；`TestBackendP7ManualReworkAfterAutoReviewRegates`（若时间；复用 P4d 真实链路）；`TestBackendP7RoleConfigAppearsInNewSessionFrozenRules`（跨 a+c）。
  - 负向：`TestBackendP7MissingMetaBlocksMergeCard`、`TestBackendP7SharedWorktreeIndependentPackagesNeedDepends`（或 P7d 后改为并行成功）。
  - 旧链路：`TestBackendP4cManualApproveAndMergeThroughRealEngine`、P4d 人工打回/retry/真实 accepted 等旧测试重跑，不弱化。
- 验证命令建议：定向 `go test ./internal/engine -run '^TestP7' -count=1 -timeout 1800s`；`go test ./internal/workbench -run '^Test(BackendP7|P7)' -count=1 -timeout 1800s`；相关旧组（auto_merge/cards/manual_merge/e2e/manual_rework/P4c/UI roles/M3）回归；vet/build/gofmt/diffcheck；全仓/三端/acceptance 按既有未跑清单，不得声称 PASS。
- 风险：测试时间/Git 抖动（沿用 30s 正向等待与隔离复跑）、真实模型/真窗未授权；文档如实列残余。
- 估算：0.5–1.0 人日（含 P7d 的 E2E 部分可能 0.7–1.2）。

### 7.6 P7f 诚实后延（本次不交付，不得写“已支持”）

- **同包多 reviewer 分片**（P7c-2；按 AC 分区或全量冗余复审）；每 shard 自动派发后的 `ReviewGate.Redispatch`/重启重放/缺失重派。
- **analyst 自动终验**：全部包 published 后自动 analyst verdict step、跨包报告读取、`ValidateVerdict` 对照 AC；`work=auto`/`main` 合回主分支、终验展示与确认卡。
- **`work=auto` 生产入口/UI/冻结配置**；`main=auto`；自动 finish run。
- **真实驱动端到端**（真实 dsh/acp 多实例、真实认证/calibration/权限映射、真实窗口/安装、`-race` CGO=0 不可用）；`m1.real-entry`/`m1.real-window`/`m1.real-install`/`m3.real-window`/`m4*`（如有）保持现有 BLOCKED；本次仅 fake Agent/Engine/git 本地证据。
- **reviewer 输出 reviewMeta 的真实模型遵从性/防伪强度**：`SpanDigest` 是 reviewer 自报的 SourceRef 经 Engine 从权威 spec span 计算的摘要；gate 初片只验结构/覆盖非零，`AggregateApproved` 复验一致性；不等于独立可信的代码审查证明。若要更强，P7f 做 diff span 验证/独立可信声明；当前不声称密码学证明。
- 跨 run 终验/handoff 继承、旧 run AwaitingReview 惰性派发、per-member worktree 冷启动、reviewer backend 会话跨候选 Cwd 兼容性、P6 默认后端切换（保持 `-backend local` 默认，`-backend engine` opt-in）。

---

## 8. 验收清单（lead 冻结/逐项核对）

### A 角色团队

- [ ] workbench+roles：`set-role-members` 只接受内置三角色、`scope` 规则正确（workspace 遮蔽 user 拒绝）；保存后磁盘 `roles.Load` 的 Prompt/Owns/Sandbox/Schema/Approval/Name 与生效 base 相等，显式 Members 齐全且保留顺序；localID/`agent`/model 正确。
- [ ] 拒绝矩阵全部零副作用：空成员/重复 localID（含大小写）/非法字符/未知角色/自定义角色/未知实例/不可用实例/空 agent/模型非法/ModelOverride 不足/sandbox cap/只读角色被写坏/workspace scope 无 workspace；原覆盖文件字节不变、无新文件、Engine Projection 不变。
- [ ] user/workspace 覆盖恢复语义正确（只删目标 scope；恢复后按 workspace>user>builtin 重新生效）；roles 新测试通过。
- [ ] 已冻结会话/旧 run 的 FrozenRules、RulesDigest、成员绑定、steps 不变；新草稿提交才用新团队；默认角色仍必须 read-only（写角色作默认仍被拒）。
- [ ] M3 能展示每角色成员/来源/实例，打开编辑、增删成员、选择可用实例+模型、保存、恢复默认；错误保留草稿+Notice；`MembersEditable=false`（LocalEngine）不显示可成功编辑入口；不伪称 real-window。
- [ ] 所有 `ResolveBindings`/`ValidateBindings` 旧回归通过；无成员空 agent 静默继承默认实例的保存路径。

### B/C 派发与安全

- [ ] analyst 的 spec.md+plan.json 权威 artifact 被 SHA 校验；`KnownACs` 由 `IndexSpecACs` 得出且非空；`CoderMemberIDs` 来自冻结非只读 coder；空/非法 assignee 整份拒；空 assignee 确定性轮转并可证；显式保留。
- [ ] plan 无效/缺 spec/缺 AC/重叠 owns/非法包 ID/无 coder/无 reviewer/共享树非全序依赖链→needs-human、零包零步骤零 root 写入；有效重写可恢复；blocking questions 时延迟到回答后续步再派。
- [ ] 派发只发生一次（已有包不再派；同 CodeVersion 无重复 review step；无重复 feed/审计）；派发后 authority `handoff/spec.md,plan.json` 与 artifact 原字节一致；后续步骤 `.coagents/handoff` 可见且只读。
- [ ] 包 prompt 含真实 id/goal/owns/AC/depends、handoff 路径、成员 outbox 路径、只读/不越界/不伪造；不含编造模型/团队状态/测试证据。
- [ ] auto review 仅在 `AutoReview && WriteWritten && AwaitingReview && !ReviewPassed && shards>0` 派发；WriteNone/Unknown→needs-human 不审；旧非 AutoReview 包完全保持旧行为（无 review step/AwaitingReview）。
- [ ] review step：Kind=Review、ShardID、ReviewRound=CodeVersion、绑定 reviewer 只读成员、Cwd=候选写者 worktree、ActionPlan 空写+role outbox、Schema review、FrozenRulesDigest 正确；不重复派、不绕过同成员/写域/依赖/锁。
- [ ] 自动 review 完成仅经 `cmdSubmitReviewGated`（或逐字段等价，不复制弱化版）；reviewMeta 缺/错/未覆盖/未知 AC→needs-human，不 pass、不写 pending、不启用 merge；不替 reviewer 填声明；不伪造 SpanDigest。
- [ ] gated pass 后：`ReviewPassed=true`、`ApprovedSHA==cand`、pending ManualOnly=false、merge 卡唯一 `[merge,rework]` 且 merge enabled；未收齐/blocker/need-human 不出现 enabled merge/approval；`work=manual` 无 pending 不 enabled；`work=auto` 无完整 gate 只 passed+真实原因。
- [ ] 写者历史/失败不产生假 pass；GateApproved 仍强制收齐片数=ReviewShards 数、RequiredAC 覆盖 pkg.ACs、fragment member≠writer/只读、候选=writer HEAD/干净、自动审计 base..cand 不越界（现有断言不得改）。
- [ ] P7d（若做）：每成员 worktree 路径/分支正确、main HEAD 不变、独立包审计互不污染、同成员多包需 depends、失败清理原子、冷启动限制如上；未做则 P7 自动 plan 强制全序依赖链并在文案写“串行协同/共享工作树”。

### D/E 闭环/回归

- [ ] E2E 真 Engine/git/fake Agent：analyst→plan→packages（多 coder 成员轮转）→writer(s)→auto review（多 reviewer 成员轮转）→gated pass→pending→M3 merge 卡→`package.merge` 真合并→依赖包放行→第二包合并→mission 真实 merge commits；无 needs-human、无假合并；P4c/P4d 旧人工审批/合并/打回/retry 回归通过。
- [ ] review 的 blocker fail 能走自动 rework→新 CodeVersion→新 review；耗尽轮次/成员锁/写域/停止证据/Abandoned 等仍然阻断并 needs-human（不削弱）。
- [ ] 旧 Engine 套件（尤其 `TestM2FrozenParallelPackagesReviewAndRework`、`TestAutoMerge*`、`TestCards*`、`TestManual*`、`TestP3*`、`TestEngineFeed*`、manual_rework 全组）与 workbench P4 定向、UI 全包回归通过；未改旧断言；vet/build/gofmt/diffcheck 通过。
- [ ] 文档：design.md 新 P7 记录+残余；HANDOFF §0/§12 更新；真实模型/真窗/安装/全仓/全量 vet/三端/acceptance 未跑项如实列；不把 local fake 证据写成实机 PASS；P6 默认后端仍 `-backend local`，P7 能力在 `-backend engine` 路径。
- [ ] 产品文案：能说“打开 Git 工作区、在 engine 后端为角色配置多个本机实例成员、analyst 生成 spec/plan 后自动派发工作包、按成员轮转 coder 写+reviewer 审、人工确认后合并入 mission（P7d 后多 coder 各自 worktree 并行）”；**不能**说“所有角色真实并行/每成员隔离（未做 P7d 时）/真实模型已验/自动终验/同包多审员分片已交付/自动合并/已合回 main”。

---

## 9. 不得削弱的安全判据（冻结红线）

1. **默认只读写闸门**：`buildStartPayload`/`defaultReadOnlyMember` 的默认角色只读拒绝保留（`control.go:551-553,600-602`）；写步骤只能来自 packages 的受信 `ActionPlan`（`defaultActionPlan(st,assignee,owns)`，`commands.go:750-761`）；**不开放 UI 写 ActionPlan、不让默认 coder 写、不把 `CoderMemberIDs` 退化为空去接受任意 `coder.*`。**
2. **ReviewGate 安全语义零削弱**：`ReviewShards` 非空/覆盖 AC；GateApproved 要收齐全部槽位；fragment 必须 `Source=review`、同候选/同 run/规则摘要、成员只读且≠writer；`cmdSubmitReviewGated` 的候选/干净/审计/旧 approved/旧 pending 检查逐条保留；**不新增 legacy/no-shard 合并旁路**；不自动填写 reviewer 的 `RequiredFiles/OwnedExact/Covered/Toolchain` 凑过 gate；不把缺片/缺 meta/解析失败当 pass；不把 `ReviewPassed` 在 gate 外置 true；`work=auto` gate 不完整只能 passed+原因。
3. **写域/停证/取消/成员锁**：不放松 `canAdmit` 同成员/同 worktree/写域 Unknown/读域 Unknown/依赖 published/tombstone/stop 证明；不把 `stop.abandon`/`manual.rework` 的 StopFacts+Scope 证毕条件缩短；不因自动 rework 跳过等待；不污染既有 P4d pending/旧候选失效/`manual.rework`/`retry` 语义；不改 `PendingRework` 门禁。
4. **冻结与审计**：角色编辑只写模板文件，不写 Engine session/run；已冻结会话/旧 run 的 FrozenRules/rulesDigest 绝不改；`Pending*`/`ApprovedSHA`/`MergeCommit` 只由真实 gate/manual 流程写；所有成功/拒绝如实原因，失败不假成功、不吞错；命令/feed 记录确定性、可对账。
5. **并发/隔离诚实**：P7d 未做前不宣称并行/隔离；P7d 做时仍保留 main 不写、同成员多包依赖链、失败不杀已有分支、`canColdStart` 保守 needs-human（不偷偷放宽任意 cwd）；真实驱动/真窗/真实模型未验仍 BLOCKED，不能填 PASS。
6. **旧测试完整性**：不得改写/弱化现有等待、手工 shard submit、P4 审批/合并/打回/retry、写域/StopFacts、manual rework 断言；只允许新增 opt-in 测试或纯新增字段断言；若必须改，停下重新设计。

---

## 10. 后延/BLOCKED 清单（汇总；产品文案不得夸大）

- 同包多 reviewer 分片（P7c-2/P7f）、shard 重派/重启重放；每成员 detached reviewer worktree（P7d 仅可选、非最小）。
- analyst 自动终验/verdict 对照；跨 run handoff/终验继承；`work=auto`/`main` 自动合并/合回 main；自动 finish run。
- 真实模型/真实 CLI 多实例/真实窗口/安装验收/三端完整交叉/全仓全量测试/acceptance-check：真实产品门 `m1.real-entry`/`m1.real-window`/`m1.real-install`/`m3.real-window` 仍 **BLOCKED**（用户未授权真模型/真窗/安装；本机无已校准可用真实驱动/`dsh` 未真实校准）；`-race`（CGO=0）不可用。
- P6 默认后端切换仍不盲切：`-backend local` 默认不变；P7 验收用 `-backend engine`；默认切换前置=P7 写/协同接线+校准可用驱动+全仓/三端/acceptance+用户授权。
- P7d 的冷启动/遗留分支清理/真实 backend 会话跨候选 Cwd/同成员多包依赖限制；旧 run AwaitingReview 惰性派发；完整计划失败回滚崩溃窗口（沿用既有 finishStep/persist 语义）。
- 现有 P4/P5 残余 Minor（P4d-2 M-1/M-2、P5 M-6/N-1~N-3 等）不在 P7 自动消失；最终整体验证时按 HANDOFF 记录。

---

## 11. 附：验证与复核记录

- 设计基线 HEAD `8f47802`；落盘时 HEAD `c2733db`（P6 parser 统一，只改 `internal/driverboot`/`cmd/*`，本文引用 engine/workbench/ui/roles/verdict/worktree 行号不变）。P6 后 `COAGENTS_DSH_PERMISSION_MODES` 的 CLI/桌面解析由 `driverboot.ParsePermissionModes` 统一；P7 不修改该 parser（如未来加 UI 角色实例校验，沿用既有 `ResolveBindings` 权限检查）。
- 证据均由此前只读 `read`/grep 核实；行号为 `read` 的 1-based 行号（PowerShell `Get-Content` 统计偏低，勿用旧计数）。
- 小型只读验证（设计阶段）：`go test ./internal/roles -run '^(TestMultipleMembersKeepPerMemberBindingAndId|TestBuiltinDefaultsOverrideRestore)$' -count=1 -timeout 120s` → `ok coagents/internal/roles 0.517s`。未跑长时全包/引擎全包；实现完成后应以 §7.5 建议命令重跑并按 §8 核对。
- 本文件为 P7 设计/冻结规格输入，不是已实现记录；实现落地后需另行更新 `docs/design.md` 的 P7 落地记录与 HANDOFF，并逐项对照本文件验收；任何偏差（尤其新增旁路/字段/测试改动）必须先形成规格差异并独立审核。
