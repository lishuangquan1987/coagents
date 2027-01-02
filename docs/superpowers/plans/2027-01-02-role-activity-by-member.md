# Coagents — Round132：角色动态按成员展示真实最新活动（新 Goal Round11，多角色/多 agent 协作可观测性 UX）

**Goal 背景：** 新 Goal `goal-b767ce73-dd50-48ee-8369-5716f25ed0c5` active，Round 11/256。起点 HEAD=origin=`4c0e50b`（Round131 已推送，ahead/behind 0/0；工作树仅外部 ` M AGENTS.md`；无 coagents 进程）。用户目标包括验证一角色多 agent、打磨多角色协作与 UI/UX。Backlog 中长期保留「角色动态按成员展示」：群聊顶部「角色动态」此前对每个角色只显示一条整体最新摘要，多成员角色（如一角色多 coder）无法在概览中看出各成员（各 agent）各自在做什么，可能把最新一条误当作整个角色唯一活动。本轮只改该只读呈现及派生 helper，不改投影/命令/后端/权限/草稿。

**实现（1 生产 Go + 1 新测试 + 5 docs；旧测试零改动）：**
- `internal/ui/m3_group_layout.go` **38374B 962 行** `C495E87DBCE32833ECBFA209FE18F753E8192E9598E532C29A8B653FF39C1922`：
  - `renderM3GroupRoleActivity` 描述文案更新为「来自本会话群聊的最新真实消息；多成员角色按成员分别列出各自最新一条，没有记录的角色/成员显示暂无活动，不推测正在执行的状态。」；卡片容器 `Align(Center)`→`Align(Start)`，使多成员较高卡片与单成员卡片顶部对齐。
  - 当角色 `Error=="" && len(Members)>1`：按成员顺序逐行显示 `成员短标签：最新摘要`（无记录→`暂无活动记录`）；存在角色级/已不在当前成员的作者消息时另显示 `其它活动：最新摘要`；`len<=1` 保持既有 `最新：…`；Error 行仍只显示真实加载失败说明，不显示逐成员行。
  - 新 helper：`m3GroupBubbleActivityText`（Summary→BodyText→Body→（无正文），截断 42）；`m3GroupRoleBubbleBelongsToRole`（跳过 user/system；Role 空按 Author 点前段）供 `m3GroupRoleLatestActivity` 复用保持原行为；`m3GroupRoleMemberLabel`（优先 LocalID，缺失取 MemberID 点后段/完整 MemberID/未命名成员）；`m3GroupRoleMemberLatestActivity(v,memberID)`（从后向前，跳过 user/system，仅接受 Author trim 后精确等于 MemberID；无记录空）；`m3GroupRoleOtherActivity(v,roleID,members)`（角色匹配、作者不属于当前成员集合的最新一条，覆盖角色级汇总/旧成员/旧作者格式，仅作其它活动）。
  - 不改 `m3GroupRoleLatestActivity` 单成员语义/管理角色按钮动作/真实 ID 传入/气泡渲染。
- 新 `internal/ui/m3_role_activity_by_member_test.go` **7054B 116 行** `42DEDABB2400663F6D6DDABEEF133D17366CA049A21A1E52194EC20122C6EEA3`（不直接引用新 helper，旧 HEAD 可编译叠测）：
  - `TestRound132RoleActivityPerMemberUsesOnlyRealMemberMessages`（static 1584×1067）：coder 3 成员 c1 有活动、c2 有活动、c3 LocalID 留空无活动；追加 user/system/角色级 Author=coder/已移除 coder.old/其它角色 reviewer.c1 同名短 ID 消息；断言逐成员行 `c1：…`/`c2：…`/`c3：暂无活动记录`、`其它活动：旧成员最后活动`（取最新一条非当前成员而非角色级旧消息）、单成员 analyst/reviewer 保持 `最新：…`、管理角色入口仍传 coder；负断言不串成员/不串角色同名短 ID/不混用户或系统/不把角色级或旧成员归给现存成员。
  - `TestRound132RoleActivityErrorRoleSkipsPerMemberLines`：coder Error+多成员只显示真实加载失败说明，不显示 c1/c2 活动或暂无活动行，其它正常角色不变。

**红绿：**
- 红：旧 HEAD `4c0e50b` + 新测 overlay（可编译；detached worktree 已清理）exit1：主测 L57 缺 `c1：计算器核心与界面实现中`（旧实现只有角色级最新）；Error 测试旧码也 PASS（仅回归护栏，非旧缺陷捕获）。`round132-red-test.log` 2653B `B63ED831D1390279D287D7B7488B206684E91C38812F82819856BE2ED11D268F`。
- 绿：`round132-validation.log` 12206B `CD01F699EE76774ECD4F189D30A56A6895DFBF12504D8F6A9DEF8A04578A8949`（wall270.9s）：gofmt -l 2 文件空 exit0；build ./... exit0 8.53s；vet ./internal/ui exit0 5.25s；diffcheck exit0；Round132 targeted PASS ok3.045s（wall15.12s）；Round131 PASS ok0.889s（wall11.43s）；Round130 PASS ok2.053s（wall15.31s）；Round129 PASS ok0.856s（wall11.11s）；Round128 PASS ok2.215s（wall14.3s）；Round127 PASS ok0.795s（wall12.61s）；Round126 PASS ok0.893s（wall11.98s）；Round124 4 PASS ok1.055s（wall13.89s）；GroupLayout 12 项 PASS ok0.960s（wall16.68s）；P49/P50 逐键 PASS ok1.474s（wall18.08s）；全量 internal/ui PASS ok87.190s（wall97.04s）；cmd/coagents PASS ok1.189s（wall5.97s）；cmd/coagents-cli PASS ok8.865s（wall12.76s）。主控另先跑全量 UI PASS ok113.224s。本轮仅 Tester offscreen，无真窗尝试/无真窗验证。

**独立审核：** reviewer-r132 **通过；无 blocker / major；必须修项无**。独立复跑 Round132 targeted 2/2 PASS；全量 internal/ui PASS 104.345s；M3GroupLayout*/Round124 共 13 项 PASS；go vet/gofmt/diff --check 干净；旧 HEAD `4c0e50b` detached worktree+新测 overlay 主测 L57 FAIL（缺逐成员行），Error 测试旧码 PASS（仅回归护栏）；临时树清理；指纹与主控一致。离线探针（临时已清理）：1584/1024×768/1024×600/640×900 无横向溢出，Align Start 正常；4 成员+其它活动在 1024×768 占高约 390px，聊天被下推但可滚动；640×900 第三角色卡进入滚动区；空 MemberID、摘要回退、42 字截断、user/system、角色级、旧成员、跨角色同名 c1 均符合预期。**Observation/可选（非阻塞，未改）**：①member 匹配只看 Author 不看 Role：畸形旧数据 Author=coder.c1、Role=reviewer 会双归属 coder.c1 与 reviewer 最新；真实引擎 Role 由 Author 派生，当前不可达，可加护栏；②渲染签名未含 LocalID（依赖 MemberID=role.localID 不变量，当前恒成立）；③长摘要窄卡折 3 行、成员多时首屏挤压聊天，后续可折叠/限制行数；④测试未覆盖零成员非错误、仅角色级作其它活动、摘要回退/截断、Author/Role 冲突；⑤单成员旧口径保留（已移除成员仍可显示「最新」）；多成员分支的 latest 预计算多余但开销极小。

**边界/未修 backlog：**
- **Round133 更新**：可选 Obs ①（畸形 Author/Role 冲突双归属）与②（LocalID 未入聊天渲染签名）已在 Round133 修复（见 `2027-01-02-role-activity-guard-ui-hints.md`）；③长摘要/多成员卡片折行增高、④零成员/其它活动等测试覆盖缺口、⑤单成员旧口径/预计算冗余保留。
- 多成员逐成员行仅在 `Error=="" && len(Members)>1`；不回填/不推测运行状态，不展示模型/实例推断，仅真实 Bubbles 最新一条摘要；角色级/未知作者只作「其它活动」；摘要截断 42；不折叠/不分页，成员多或摘要长时会增高角色动态卡（可滚动，但可能挤压首屏聊天）。单成员既有「最新：…」保持不变（含旧/未知作者消息）；畸形 Author/Role 冲突未加护栏（真实引擎不可达）。
- ①自定义角色仍不参与 engine 自动派发/审阅/终验；一角色多 coder 写包仍顺序执行；默认 Engine/新 UI 真窗真实多成员协作未重验。②角色 UX 仍有 O2 测试加严、O3 文案、命名/默认范围/按成员动态的更多交互/用户化错误等；本轮无真窗/1024 新建真窗/其它窄尺寸专项真窗；上一轮真窗尝试受 CUA 锁限制未完成，本轮未重试。③顶层 CLI 帮助陈旧文案、交付 m-1/minor-N1 不在本轮。④未跑全仓/engine/workbench 全包/race/三端/完整产品门；外部 `AGENTS.md` 未纳入；Goal active 不标 complete。

**验证命令（示例）：** `GOTOOLCHAIN=local CGO_ENABLED=0 GOPROXY=off go test ./internal/ui -run '^TestRound132' -count=1 -v`；文档落 `docs/design.md` §144、`docs/superpowers/HANDOFF.md` §15.125、`docs/acceptance/m3.md` Round132、`docs/superpowers/specs/2027-01-01-dark-agent-operations-console-design.md` §20。提交/push/证据计数见证据目录 summary/observation/commit/push/final-git 日志。