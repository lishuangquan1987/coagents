# Coagents — Round135：内置角色「恢复默认」行内二次确认（新 Goal Round14，角色配置防误触/UX 安全）

**Goal 背景：** 新 Goal `goal-b767ce73-dd50-48ee-8369-5716f25ed0c5` active，Round 14/256。起点 HEAD=origin=`0a9cce0`（Round134 已推送，ahead/behind 0/0；工作树仅外部 ` M AGENTS.md`；无 coagents 进程）。Goal 包含继续打磨角色配置/多角色协作 UI/UX。Round122–134 已修成员 ID 留空、首屏操作、草稿保护/滚动、角色动态按成员、陈旧实例可见等。

**问题：** 内置角色行「恢复默认」此前**首次点击即发送** `restore-role-default`，会删除当前生效层覆盖（名称/Prompt/启停/成员/Sandbox/高级字段等），误点即丢配置；自定义角色「删除角色」已有两段确认。后端语义（`workbench/roles_config.go` `restoreRoleDefault`）：空 scope=effective 时「工作区覆盖存在→删工作区；否则用户覆盖存在→删用户；否则 builtin no-op」；删除后按 workspace>user>builtin 重新生效，**可能露出更低层用户覆盖**，不是必然回到内置默认；只删目标 scope 覆盖文件，不调用 Engine、不影响其它角色/其它层/冻结会话与旧 run。确认文案必须如实说明。

**实现（2 生产 Go + 1 新测 + 1 既有测试行为更新 + 5 docs；仅 UI 呈现/交互安全，不改后端/命令字段/保存语义/controller 既有直接 RestoreRoleDefault 行为）：**
- `internal/ui/m3_role_team_render.go` **49239B 1067 行** `3579EA8FB00C5C27E55262249BD68834E4536457AEE09FF9CAE0FC70DAFE6A89`：
  - `m3RoleTeamSignals` 新增 UI-only `pendingRestoreRole`/`pendingRestoreSource`/`pendingRestoreWorkspace` 与 `refresh()`、`clearRestoreConfirm()`、`latestView(fallback M3View)`（复用既有 scrollEpoch 触发角色区 DynamicOn 重渲染；latestView 在根布局 view 接线时读最新视图，未接线回退 v）；新 `m3RoleRestoreDirtyBlocked(edit, roleID)` 精确镜像 controller 脏稿保护口径：**仅 edit.Create 或 edit.RoleID==roleID 的 Dirty 才阻止恢复默认**，其它角色脏稿保留但不阻止。
  - 行内「恢复默认」按钮：pending 正对该角色时隐藏原按钮；首次点击取 `fresh := latestView(v)`，先清 pending；仅当 `m3RoleRestoreDirtyBlocked(fresh.RoleEdit, rt.ID)` 时走既有 `requestScroll + actions.RestoreRoleDefault(rt.ID,"")` 由 controller 拦下并提示（零命令、不打开确认）；否则记录 role/source/fresh.Workspace 并 `refresh()`（**首击永远零命令**，其它角色脏稿也开确认）。
  - 新 `renderM3RoleRestoreConfirm(v, rt, actions, sigs)` 在行内渲染：标题「待恢复默认：<Name>（<ID>）」、当前生效覆盖层 `m3RoleScopeText(rt.Source)`、当前工作区（v.Workspace 非空）、说明「确认后只删除该角色在当前生效层的覆盖文件（存在工作区覆盖时先删工作区层；否则删用户层）。若更低层仍有覆盖，会回落到该层并继续生效，可再次恢复默认。其它角色、其它层文件、已冻结会话与旧 run 不受影响；不调用 Engine。」；按钮「确认恢复默认」（Danger）与「取消」。
  - 确认回调：取 fresh=latestView(v)；仅 `m3RoleRestoreDirtyBlocked(fresh.RoleEdit, roleID)` 时清 pending 并调 actions.RestoreRoleDefault 让 controller 拦下/提示（零命令）；再复核 freshRT 存在、canRestore、Source==pendingRestoreSource、fresh.Workspace==pendingRestoreWorkspace，不符则清 pending+refresh（零命令）；一致则清 pending、调用既有 actions.RestoreRoleDefault(roleID,"")、refresh。取消只清 pending+refresh。
  - `renderM3RoleTeams` 顶部：**不再**因“RoleEdit != nil”一刀清除 pending（否则预开干净编辑器会吞掉确认）；仅校验 pending 上下文仍一致（角色存在、canRestore、Source/Workspace 未变），不符则静默清除（零命令）。编辑器入口动作主动清 pending：新建自定义角色、自定义行编辑角色、内置模板编辑角色、编辑成员、根布局 `openRoles`（角色动态/管理入口）、角色坞角色按钮。
  - 修复记录（reviewer-r135 首轮不通过 → delta 通过）：**Blocker** 原先任意 Dirty 都转交 controller，导致“其它角色（如 analyst）脏稿时首击 coder 恢复默认”绕过确认直接发命令（controller 只拦 Create/同角色）；已改为 `m3RoleRestoreDirtyBlocked` 精准口径并补测。**Major** 原先顶部 blanket clear 导致“预开干净编辑器后点恢复默认”被吞（0 命令且无确认）；已移除并改为入口动作清除、保留上下文/dirty 复核，补测。
- `internal/ui/m3_group_layout.go` **38718B 966 行** `CF2C43CDA634026104DA4DE8AA975625D8434E88E0F462A91E4D59CDADE8A9FC`：`openRoles` 与角色坞角色按钮点击时 `roleSigs.clearRestoreConfirm()`（进入编辑流程取消未确认恢复默认）；其它布局行为不变。
- 新 `internal/ui/m3_role_restore_confirm_test.go` **15142B 338 行** `6D19E8FBAD0428D1AD400C7FFFF1B8B0BE02DB69216F318E35D011A347D11FFE`（不引用新生产 helper，旧 HEAD 可编译；1584×1067 production `renderM3GroupRoot`）6 测试：
  1. `TestRound135RestoreDefaultTwoStepTester`：仅 coder 可恢复 fixture；首次点恢复默认零命令+完整确认文案（生效层/工作区/回落说明）、原按钮隐藏；取消零命令+确认消失+按钮回来；再点+确认才发 1 条精确 restore（role=coder scope="" workspace=p7UIWorkspace）；确认区消失按钮回来。
  2. `TestRound135RestoreDefaultDirtyClickGuardsViaLatestView`：打开 coder 成员草稿→直接改 controller 草稿不 bump→点行内旧快照恢复默认：经 latestView 走既有拦截、零命令、草稿/Dirty/修改保留、Notice 含未保存修改/恢复默认、无确认。
  3. `TestRound135RestoreConfirmWorkspaceLayerAndStaleContextCleared`：coder Source=workspace 确认区显示工作区层与说明；待确认期间外部改回 builtin/Modified=false 后渲染→旧确认清除、零命令、无按钮（旧码对应路径首击已发命令故 FAIL）。
  4. `TestRound135RestoreDefaultOtherRoleDirtyStillConfirmsFirst`（Blocker 回归）：analyst 脏稿时首击 coder 恢复默认零命令并显示确认；确认后只发 coder restore 且 analyst 草稿/Dirty/修改保留。
  5. `TestRound135RestoreDefaultPreopenedCleanEditorNotSwallowed`（Major 回归）：预开 coder 干净成员草稿→首击恢复默认零命令并显示确认、草稿未改；确认后才发命令并关闭同角色草稿。
  6. `TestRound135RestoreConfirmDirtySameRoleBlocked`：待确认期间打开同角色编辑并改脏→点确认走既有拦截、零命令、保留草稿/修改、Notice 未保存、旧确认清除。
- 既有 `internal/ui/m3_builtin_role_edit_tester_test.go` **12289B 267 行** `ABC240E71C9DD4B3431A0DD17EE9A7D9399D188B3B7F86338CAA766CD374834F`：仅 P47 Tester 恢复默认段因行为有意变化而更新（首击断言仍 2 条命令+确认标题/按钮出现；再点「确认恢复默认」才断言第 3 条 restore 并恢复）；其它旧测试零改动。

**红绿：**
- 红：旧 HEAD `0a9cce0` detached worktree + 最终新测 overlay（可编译；worktree 已清理）exit1：6 新测中 5 FAIL（TwoStep、WorkspaceStale + Blocker/Major/确认时脏稿三条确认类），`TestRound135RestoreDefaultDirtyClickGuardsViaLatestView` PASS（旧 controller 本来就会拦同角色脏稿，属护栏）；`round135-red-test.log` 4376B `D1C64F933A6F5E8F14B045C95EEA6936A2DED663B23E8D9F069EFE075AE55E9C`。
- 绿：`round135-validation.log` 16195B `C68EB12AFCE3660D87B45B79FF4B90B3D0CC343A04B2EFC4997DEF931715A1FB`（wall247.95s）：gofmt -l 4 空；build ./... 36.56s；vet ./internal/ui 14.78s；diffcheck 0；Round135 targeted（6 新测+P47）7 PASS ok1.182s（wall12.92s）；Round134 PASS ok1.139s；Round133 ok1.154s；Round132 ok0.660s；Round131 ok2.576s；Round130 ok1.117s；Round129 ok0.815s；Round128 ok0.683s；Round127 ok0.503s；Round126 ok0.381s；Round124 4 PASS ok0.478s；GroupLayout 12 项 PASS ok0.836s；MEMBER_ID_UX+Round127 PASS ok0.867s；P49/P50 PASS ok1.231s；全量 internal/ui PASS ok34.209s（wall38.04s）；cmd/coagents PASS ok1.375s；cmd/coagents-cli PASS ok7.968s。主控首轮验证（修复前）全 PASS wall341.17s（全量 UI ok79.157s、targeted 4 项 ok1.242s）及修复后定向 7/7 ok2.309s，作为迭代记录；最终以修复后 validation 为准。仅 Tester offscreen 1584，无真窗尝试/验收。

**独立审核（reviewer-r135）：**
- **首轮不通过**（如实保留）：1 Blocker —— 其它角色脏草稿时首点 coder「恢复默认」被错误转交 controller 直接发命令，绕过确认；1 Major —— 预开干净编辑器时点击恢复默认，pending 被顶部“RoleEdit!=nil 即清除”立即吞掉，0 命令无确认。分层/回落文案经核对与后端一致；P47 仅必要更新。可选 Minor：confirm 先清后发失败需重新两步；漏测 dirty-other/clean-open/确认时 dirty/切换/多角色替换/失败重试；无活动会话未显示实际回退首工作区；未断言末句。Obs：builtin/Error/LocalEngine 无可恢复按钮；多角色替换未见错目标发送；文档待回填。
- 主控修复后（两条新增生产修复 + 3 新回归测试 + 2 处编辑器入口清理）请审核员 delta 复核：**通过；原有 blocker/major 均已关闭，未发现新 blocker/major。** 审核员独立复跑 6 新测+P47 共 7/7 PASS（1.038s）；旧 HEAD overlay 5 FAIL/1 PASS 与主控一致；gofmt clean；临时 worktree 清理、主树未改。核对 `m3RoleRestoreDirtyBlocked` 精确镜像 controller Create/同角色脏稿口径、首击/确认只在脏阻断时转交、其它脏稿首击零命令开确认且确认后保留原脏稿；顶部 blanket clear 已移除、6 处编辑器入口主动清 pending、预开干净同角色编辑器首击零命令显示确认、确认后才发一条命令并关闭同角色草稿；上下文复核保留。可选建议（未改/未加）：补“待确认时点击编辑入口即取消”的直接 UI 回归；其余 Minor 已记录。

**边界/未修 backlog（如实，不冒充已解）：**
- 确认状态是角色区 UI-only（m3RoleTeamSignals），根控件树重建/切会话丢 signals 会丢弃 pending（零命令）；controller 直接调用 `RestoreRoleDefault` 仍即时发送（既有 API/旧 controller 测试保持，不走 UI 确认；确认仅是 UI 防误触，不是权限/后端强制）。
- 确认成功路径先清 pending 再发命令：若命令失败，Notice 显示真实错误、无假成功，但重试需重新点「恢复默认」两步（不像删除确认失败保留待确认）；保留可选。
- 待确认期间角色消失/来源变化/Workspace 变化会静默清除 pending（零命令），用户需在最新上下文重新点击；无活动会话时 `v.Workspace` 为空不显示工作区行，实际命令 workspace 由 controller `roleTeamWorkspace` 取首个工作区（既有语义），极端下首工作区列表变化未显示/未单独覆盖。
- 待确认期间点击编辑入口会清 pending（代码覆盖新建/自定义编辑/内置模板/成员编辑/openRoles/角色坞；未加专门 UI 回归测试）；其它角色删除确认区可与恢复确认并存（不同角色，各自按钮）；多角色替换 pending 未发现错目标发送（审核员核查）。
- 本项只改恢复默认的安全呈现/确认；不改变后端恢复语义（只删生效层、可能回落用户覆盖）、不改自动工作流/多 coder 并行；更广义用户化错误文案、角色 UX 其它项（命名/默认范围/按成员动态更多交互/O2 测试加严/角色动态折叠限行）、真窗真实多成员、CLI 陈旧文案/交付 minor 保持；本轮无真窗/1024 新建真窗/其它窄尺寸专项真窗，CUA 锁未重试；未跑全仓/engine/workbench 全包/race/三端/完整产品门；外部 `AGENTS.md` 未纳入；Goal active 不 complete。

**提交/交付：** 见证据目录 summary/observation/commit/final-git/push 日志终稿。