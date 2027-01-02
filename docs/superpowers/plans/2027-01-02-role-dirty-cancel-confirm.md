# Coagents — Round137：脏草稿「取消」二次确认（新 Goal Round16，角色配置未保存修改保护收尾）

**Goal 背景：** 新 Goal `goal-b767ce73-dd50-48ee-8369-5716f25ed0c5` active，Round 16/256。起点 HEAD=origin=`fc046a9`（Round136 已推送，ahead/behind 0/0；工作树仅外部 ` M AGENTS.md`；无 coagents 进程）。Goal 包含继续打磨角色配置/协作 UI 操作与用户体验。此前 Round128–135 已做：成员 ID 留空自动生成、首屏操作、跨角色/新建/恢复默认草稿保护、Dirty+实时滚动、角色动态按成员/归属/提示、陈旧实例可见、恢复默认二次确认、角色动态折叠。剩余安全缺口：编辑卡明确显示「未保存修改」时，点「取消」仍由 `controller.CloseRoleEditor` 一键清空草稿（不可恢复）；其它导航入口均已保护。本轮为**脏草稿取消**增加行内二次确认；干净草稿取消仍一键关闭。

**实现（1 生产 Go + 1 新测 + 2 既有测试行为更新 + 5 docs；仅 UI 交互安全，不改 controller.CloseRoleEditor 行为/后端/命令/派生/保存语义）：**
- `internal/ui/m3_role_team_render.go` **53202B 1153 行** `4630E3405550E4A8AD72915BDA708E747E3220A75FFB43D2EE48D4DB2829186C`：
  - `m3RoleTeamSignals` 新增 UI-only `pendingDiscardKey string` 与 `clearDiscardConfirm()`；新 `m3RoleEditDiscardKey(edit *RoleEditView) string`：nil→""；**Create→固定 "create"**（新建草稿 RoleID 可为空或随输入变化，不能用 RoleID 作身份）；非 Create 且 RoleID 空→""；否则 `role:<RoleID>`。`renderM3RoleTeams` 在 `v.RoleEdit==nil` 时 `clearDiscardConfirm()`（编辑器已关闭）；其它旧 pendingRestore/RoleDelete 逻辑不变。
  - `renderM3RoleCommitButtons(v, edit, actions, sigs)` 签名加 `v/sigs`：若 `sigs.pendingDiscardKey != "" && == m3RoleEditDiscardKey(&edit) && edit.Dirty` 则不渲染保存/取消按钮（待确认期间顶部与底部两组按钮均隐藏，避免误保存/重复取消）；否则正常渲染。「取消」点击：`sigs==nil` 或 `fresh := latestView(v)` 的 `RoleEdit==nil || !Dirty` → 清 pending 并直接 `actions.CloseRoleEditor()`（**干净草稿仍一键关闭**）；最新草稿脏 → 若 key 非空记录 `pendingDiscardKey=key` 并 `refresh()`（零命令，刚输入尚未重绘的脏稿也被保护）。
  - 新 `renderM3RoleDiscardConfirm(v, edit, actions, sigs)` 在状态行后渲染一次：标题「放弃未保存修改？」、说明「取消后将丢弃当前角色草稿（尚未写入模板，丢弃后不可恢复）。如仍需保留修改，请点「继续编辑」。」、按钮「确认放弃并取消」（Danger）/「继续编辑」。「确认放弃并取消」：记 `editKey := sigs.pendingDiscardKey` → 清 pending → `fresh := latestView(v)` → 仅当 `fresh.RoleEdit != nil && fresh.RoleEdit.Dirty && m3RoleEditDiscardKey(fresh.RoleEdit)==editKey` 才调用既有 `actions.CloseRoleEditor()` → `refresh()`（零命令；上下文变化/已保存/换角色只清确认，不关闭错误对象）。「继续编辑」：清 pending+refresh（保留全部修改，保存/取消按钮恢复）。`renderM3RoleEditor` 顶部校验：pending 非空且与当前 editKey 不符或 `!edit.Dirty` → 静默清 pending（零命令）；匹配且 Dirty → 渲染确认区。`renderM3RoleEditorTopActions(v, edit, actions, sigs)` 加 v 并传给 commit 按钮；两处长表单调用与底部渲染传 v。
  - 开发期真实 bug 修复：初版用 `pendingDiscardRole string` 默认空串与 Create 草稿 `RoleID==""` 相等，导致**新建自定义角色草稿一脏就误判待确认、保存/取消按钮被吞**；既有 P50 逐键测试（Create owns KeyEnter 重渲染）抓出。已改为显式 key（`create`/`role:<ID>`，仅非空 pending 生效）并新增 `TestRound137DirtyCancelCreateDraftGuarded`。
- 既有测试仅因故意行为变化更新两处（其余旧测试零改动）：
  - `internal/ui/m3_role_scroll_test.go` **10827B 258 行** `6AB78ED5E65D9E66C5776D91CD30DC94F63FB41CD980A5FD4C69B469F8B2BEC1`（Round124AutoScrollOnlyOnce 末尾）：脏草稿点取消→保留 Dirty/改名、零命令、确认文案出现；「继续编辑」→保留/恢复按钮/确认消失/零命令；再取消→「确认放弃并取消」→关闭/零命令；import 加 strings。
  - `internal/ui/m3_role_dirty_guard_global_test.go` **19511B 399 行** `45AEC80C851AE000C6F69F7BDEB59C19802DA274518980E363E0CC9BE9A94312`（Round130OrphanDirtyDraftRemainsVisibleAndCancellable 末尾）：孤儿脏草稿首次取消→保留草稿/显示确认/零命令；再点「确认放弃并取消」→清 RoleEdit/Notice、零命令，之后能打开 coder；其它断言不变。
- 新 `internal/ui/m3_role_cancel_dirty_confirm_test.go` **10825B 251 行** `4FD6F8C1DF9B7297DC0BD0188DEB9F29B9BFFEBD4289F1D5803E2A0AA4597624`（1584×1067 production `renderM3GroupRoot`）4 测试：
  1. `TestRound137DirtyCancelRequiresConfirmationTester`：自定义 security 改名变脏→取消：零命令、保留草稿/改名、确认标题/说明/按钮文案、保存「保存修改」与原「取消」隐藏；继续编辑→保留/确认消失/按钮恢复/零命令；再取消→确认→「确认放弃并取消」→RoleEdit nil/确认区消失/零命令。
  2. `TestRound137CleanCancelRemainsOneClickTester`：干净自定义草稿取消→一键关闭、无确认文案、零命令（旧码也 PASS 护栏）。
  3. `TestRound137DirtyCancelUsesLatestView`：打开干净草稿后直接 `c.SetRoleDraftField("name",...)` 不 bump；点渲染树旧快照的「取消」→经 latestView 看到最新脏稿进入确认、保留修改、零命令（旧码直接关闭故 FAIL）。
  4. `TestRound137DirtyCancelCreateDraftGuarded`：新建 Create（RoleID=""）改名变脏→「创建角色」/「取消」按钮仍在、无确认（空 RoleID 不得被 pending 误吞）；取消→确认区、保留新建草稿、零命令；继续编辑→保存按钮恢复；再取消确认放弃→关闭、全程零命令。

**红绿：**
- 红：旧 HEAD `fc046a9`+新测 overlay（不引用新生产 helper，可编译；detached worktree 已清理）exit1：`DirtyCancelRequiresConfirmationTester`/`DirtyCancelUsesLatestView`/`DirtyCancelCreateDraftGuarded` 三条 FAIL（旧码取消立即关闭）；`CleanCancelRemainsOneClickTester` PASS（护栏）。`round137-red-test.log` 1588B `92CBC4639FFDC375F6B633D259DC619C0CCF246E0E670674ABB25A1D03D3D266`。
- 最终 `round137-validation.log` 17847B `D97FF4EF1673900CE02001CB0260C680F7286720ADA0D1674D22C28A5B910E69`（wall339.25s）：gofmt -l 4 文件空；build 12.31s；vet 3.5s；diffcheck 0；Round137 targeted（4 新测+Round130 孤儿+Round124AutoScrollOnlyOnce）6 PASS ok0.922s（wall6.1s）；Round136 PASS ok0.412s；Round135（6 新+P47）ok0.633s；Round134 ok0.371s；Round133 ok0.486s；Round132 ok0.850s；Round131 ok3.256s；Round130 ok0.954s；Round129 ok3.930s；Round128 ok0.649s；Round127 ok3.658s；Round126 ok0.904s；Round124 ok2.811s；GroupLayout 12 项 PASS ok1.301s；MEMBER_ID_UX+Round127 PASS ok1.976s；P49/P50 PASS ok1.065s（含曾失败 P50，修复后通过）；全量 internal/ui PASS ok85.048s（wall101.51s）；cmd/coagents PASS ok2.165s；cmd/coagents-cli PASS ok16.791s。仅 Tester offscreen 1584，无真窗尝试/验收。
- 迭代：开发期 P50 失败（新建空 RoleID 被 pending 空串误匹配，保存/取消被吞）→改显式 key+回归后 P50/定向 PASS；全量首次发现 Round130 孤儿测试仍按旧「一键取消」预期→更新为两段确认后全量 PASS（ok42.634s，wall45.99s）。

**独立审核（reviewer-r137）：通过；无 blocker / major，无必须修。**
- 独立复跑：Round137 四测 + Round124AutoScrollOnlyOnce + Round130 孤儿 PASS（ok0.915s）；全量 `internal/ui` PASS ok87.6s；旧 HEAD `fc046a9`（git archive 临时副本）+新测 overlay：DirtyCancel/LatestView/CreateDirty 三 FAIL、Clean 护栏 PASS；gofmt -l 无输出；git diff --check 干净；主工作树未改。
- 审核员临时补测（已清理）：内置成员脏取消、内置模板脏取消（长表单顶/底保存/取消均隐藏）、待确认后外部换成另一角色脏稿、待确认后外部保存成功再点旧确认——4 项全 PASS。
- 核查：五类脏草稿（自定义/新建/内置模板/内置成员/孤儿）取消均先确认、保留草稿、零命令；干净仍一键；确认以 latestView 校验 key+Dirty；RoleEdit==nil/key 不符/不脏/换角色只清 pending；继续/放弃幂等；确认区唯一，长表单顶底两组按钮均隐藏；restore pending 与 discard pending 互不干扰；未改 controller/命令/保存语义。空 RoleID：Create 固定 `"create"`、非 Create 空 ID 返回 "" 且不写 pending，误匹配消除；旧测试仅必要两处；新测零命令等断言有效、旧码捕获力符合预期。
- 可选（未改/未加，如实保留）：①新测未直接固化内置两编辑器及确认时上下文变化（审核员临时补测通过，可留后续回归）；②旧 `renderM3Root`（仅测试/兼容入口，生产走 renderM3GroupRoot）未接 `roleSigs.view`，其 latestView 回退旧快照；若仍视为受支持入口可补一行（本轮未改）；③文档需回填（本计划及 design/HANDOFF/m3/spec 已补）；AGENTS.md 外部既有不得纳入。

**边界/未修 backlog（如实，不冒充已解）：**
- 确认状态 UI-only `m3RoleTeamSignals`（根重建/应用重开丢 pending 零命令；根存活/切会话/面板保持）；controller 直接 `CloseRoleEditor` 行为未改（既有 API/旧测试仍直接清草稿；确认仅 UI 防误触，不是后端强制）。仅自定义/新建/内置模板/内置成员/孤儿等经编辑卡「取消」按钮的路径受保护；不存在通过工作区/会话切换清草稿的额外确认（既有语义：切会话/NewSession/OpenWorkspace 清草稿保留，本轮未改）。
- 待确认期间保存/取消按钮隐藏，防止误操作；字段仍可编辑，继续编辑保留包含这些编辑；确认放弃关闭前用最新视图核对同 key 且 Dirty。非 Create 且 RoleID 空的异常草稿不进入确认（当前不可经 UI 产生，既有边界）；确认先清 pending 再 close，CloseRoleEditor 本身无失败返回；上下文变化/已保存只清确认不误关。
- 旧兼容入口 `renderM3Root` 的 latestView 回退旧快照（审核员观察，未改；生产 group root 已接线）；内置两编辑器/确认时上下文变化缺仓库固化测试（审核员临时补测通过）；本轮无真窗/1024 新建/其它窄尺寸专项；未跑全仓/engine/workbench 全包/race/三端/完整产品门；其它 backlog（命名/默认范围/更多按成员动态交互/更广义用户化错误、自动工作流/自定义角色参与/一角色多 coder 写包并行/真窗真实多成员/CLI 陈旧文案/交付 minor）保持；外部 `AGENTS.md` 未纳入；Goal active 不 complete；本轮仅 Tester offscreen，无真窗尝试/验收（CUA 锁未重试）。

**提交/交付：** 见证据目录 summary/observation/commit/final-git/push 日志终稿。