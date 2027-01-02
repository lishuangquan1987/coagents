# Coagents — Round133：角色动态按成员展示的稳健性收尾 + 成员区提示去重（新 Goal Round12，角色配置/协作可观测性 UI 打磨）

**Goal 背景：** 新 Goal `goal-b767ce73-dd50-48ee-8369-5716f25ed0c5` active，Round 12/256。起点 HEAD=origin=`5c0ee71`（Round132 已推送，ahead/behind 0/0；工作树仅外部 ` M AGENTS.md`；无 coagents 进程）。Round132 新增多成员角色逐成员展示角色动态并获审核通过（0 blocker/major），其可选 Obs 两项与长期 O3 文案重复本轮收尾：①成员归属只看 Author 不看 Role，畸形旧数据 Author=coder.c1、Role=reviewer 会同时算进 coder.c1 与 reviewer（真实引擎 Role 由 Author 派生，当前不可达）；②`m3GroupChatRenderSignature` 未含 LocalID，角色动态短标签优先 LocalID，依赖 MemberID=role.localID 当前不变量，仅 LocalID 变化可能不刷新；③成员区标题行与下方自动 ID 说明重复。

**实现（2 生产 Go 修改 + 1 新测试 + 5 docs；旧测试零改动）：**
- `internal/ui/m3_group_layout.go` **38648B 964 行** `2F685CDDAFAF2D1F5E17B934B50BF4174CCE53AD3264D0D89492BFBEB20A0A5B`：
  - `m3GroupRoleMemberLatestActivity(v, roleID, memberID)` 增加 roleID；循环先 `m3GroupRoleBubbleBelongsToRole(b, roleID)` 再要求 Author trim 精确等于 MemberID（角色一致+成员一致）；渲染调用传 `t.ID`。角色级/其它成员/其它角色/畸形 Author-Role 冲突不再算入成员行；`m3GroupRoleOtherActivity` 原本已先判角色，冲突消息不会进 coder 其它活动（仍可能作为 reviewer 的角色级最新，属真实 Role 口径）。
  - `m3GroupChatRenderSignature` 成员指纹由 `:%s/%s/%s`(MemberID/AgentID/Model) 改为 `:%s/%s/%s/%s`(LocalID/MemberID/AgentID/Model)，让仅 LocalID 变化也刷新角色动态短标签；注释说明。
- `internal/ui/m3_role_team_render.go` **40885B 892 行** `0C63624E3E40669401682C627688F2D128E328A33B7FFCFECB5B42CF81A24E78`：
  - renderM3RoleMembers 标题行提示改为「可添加多个成员/实例；每行可选实例与模型」（移除重复的自动生成 ID 说法，提供实例/模型信息）；下方「成员 ID 可留空，保存时会自动生成（如 member1）；也可按需改成易读的短 ID。」保留，旧 Tester 断言不变；其它成员行/回调/文案/行为不变。
- 新 `internal/ui/m3_role_activity_chrome_test.go` **5799B 114 行** `4F414065B0702E9A70D10DA0DBB68C3E522BD0AAB6CB1C63CE5CFC0E95F51CAD`（不引用新 helper/signature，旧 HEAD 可编译叠测）：
  - `TestRound133RoleActivityIgnoresAuthorRoleConflict`：static 1584，coder c1/c2；在 c1 真实消息后追加畸形 Author=coder.c1/Role=reviewer 消息与 reviewer.c1 最新；断言 coder.c1 仍显示真实 coder 消息、c2 不显示畸形消息、reviewer 单成员最新正常。
  - `TestRound133RoleActivityRefreshesWhenLocalLabelChanges`：同形状 base/renamed 均 c1+c2，仅改 c1 LocalID=c1-main；断言群聊渲染签名必变化、渲染显示 `c1-main：…` 且无旧 `c1：…`；消息仍按 MemberID 归属。
  - `TestRound133MemberHeaderHintDeduplicated`：Tester 1584 打开新建自定义角色；断言新标题行与下方自动 ID 说明都在、旧重复标题行不存在、零命令。

**红绿：**
- 红：旧 HEAD `5c0ee71` + 新测 overlay（可编译；detached worktree 已清理）exit1，三条全 FAIL：旧码 coder.c1 行误显畸形跨角色消息；仅改 LocalID 两签名相等；旧标题文案仍命中。`round133-red-test.log` 9104B `A346F5BEA22459F92A81961C1D6A93A0AE4B1DC7D81127D07770E288AC8C6AE6`。
- 绿：`round133-validation.log` 13967B `36C0C84B4C6F910700F82D80D4E9E67F8B9024785F6AA57A7ACF3CE4A502D322`（wall212.4s）：gofmt -l 3 文件空 exit0；build ./... 12.62s；vet ./internal/ui 4.57s；diffcheck 0；Round133 targeted PASS ok0.582s（3 项；wall6.99s）；Round132 PASS ok1.487s；Round131 PASS ok1.514s；Round130 PASS ok0.682s；Round129 PASS ok0.651s；Round128 PASS ok0.546s；Round127 PASS ok0.890s；Round126 PASS ok0.884s；Round124 4 PASS ok1.120s；GroupLayout 12 项 PASS ok0.913s；MEMBER_ID_UX+Round127 添加成员 PASS ok0.932s；P49/P50 PASS ok0.487s；全量 internal/ui PASS ok60.417s（wall65.54s）；cmd/coagents PASS ok2.005s；cmd/coagents-cli PASS ok13.343s。主控另先跑全量 UI PASS ok41.118s（拆分测试前，拆分后 targeted PASS）。仅 Tester offscreen，无真窗。
- **审核**：reviewer-r133 **通过；0 blocker / 0 major / 0 必须修 minor**。独立复跑 Round133 targeted 3/3 PASS；全量 internal/ui PASS 84.325s；Round132、Round127/128、成员 ID 自动用例 PASS；gofmt -l 空、go vet、git diff --check 通过；三文件 SHA256 与主控一致（2F685CDD/0C63624E/4F414065）；旧 HEAD 5c0ee71 overlay 可编译、三条全 FAIL（旧 c1 误显畸形、仅改 LocalID 签名相等、旧标题命中）；临时目录已删，工作树未改。核对：双条件正确；合法路径 Role 与 Author 前段一致（Coder/Review 由 Author 派生，Lead 取 Step.RoleID），Role 空回退 Author 前段；无合法消息误杀；caller 全部更新；OtherActivity 已先判角色，冲突消息不进 coder 其它活动；LocalID 变更刷新成立、MemberID 匹配/短标签显示一致。**可选 Obs（未改）**：①单成员 reviewer 仍按 Role 取角色级“最新”，冲突消息若为 reviewer 最新仍会显示（不进入成员行）；②真实 Compile 中 MemberID=role.localID，LocalID 变更通常同时改 MemberID，本项属签名完备性加固，低风险；③docs/design 的 Round132 段、Round132 plan L19/L22、spec §20 仍记两 Obs 未修，回填时更新（主控已在 Round132 plan/design/spec 加“Round133 已修 ①/②”注明并以新 §145/§21 为准）；④新测未覆盖 Role 空合法消息、冲突消息作“其它活动”的负例，非必须。

**边界/未修 backlog：**
- 本轮仅成员归属角色一致性加固 + LocalID 签名完备性 + 标题提示去重；不改角色动态逐成员整体设计、不增加折叠/限行/更多交互；单成员角色级口径保持（含畸形冲突消息若 Role 匹配）；零成员非错误/仅角色级其它活动/摘要回退截断/Author-Role 冲突其它组合仍可选补测。
- ①自定义角色仍不参与 engine 自动派发/审阅/终验；一角色多 coder 写包仍顺序执行；默认 Engine/新 UI 真窗真实多成员协作未重验。②角色 UX 仍有 O2 测试加严、命名/默认范围/按成员动态更多交互/用户化错误、长摘要/多成员折叠或限行等；本轮无真窗/1024 新建真窗/其它窄尺寸专项真窗；上轮 CUA 锁未重试。③顶层 CLI 帮助陈旧文案、交付 m-1/minor-N1 不在本轮。④未跑全仓/engine/workbench 全包/race/三端/完整产品门；外部 `AGENTS.md` 未纳入；Goal active 不标 complete。

**验证命令（示例）：** `GOTOOLCHAIN=local CGO_ENABLED=0 GOPROXY=off go test ./internal/ui -run '^TestRound133' -count=1 -v`；文档落 `docs/design.md` §145、`docs/superpowers/HANDOFF.md` §15.126、`docs/acceptance/m3.md` Round133、`docs/superpowers/specs/2027-01-01-dark-agent-operations-console-design.md` §21。提交/push/证据计数见证据目录 summary/observation/commit/push/final-git 日志。