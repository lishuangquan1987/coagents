# Coagents — Round130：全局未保存角色草稿保护（跨角色/新建/恢复默认）+ 拦下后自动回到原编辑器（新 Goal Round9，角色配置 UX 续修）

**Goal 背景：** 新 Goal `goal-b767ce73-dd50-48ee-8369-5716f25ed0c5` active，Round 9/256。起点 HEAD=origin=`7e65654`（Round8 Round129 已推送、ahead/behind 0/0；工作树仅外部 ` M AGENTS.md`）。Round129 只保护同 RoleID 重开与内置模板↔成员两视图切换，评审 Obs2 明确「不同角色、新建、恢复默认仍直接替换/丢弃脏草稿；保存失败后重击清失败 Notice」。本轮补全跨角色/新建/恢复默认保护，并让被拦下的角色入口重滚回仍打开的原脏草稿（否则只看到提示却找不到表单）。

**实现（3 生产 Go 修改 + 1 新测试 + 5 docs；旧测试零改动）：**
- `internal/ui/m3_role_team.go` **40275B 937 行** `FB8CF5F0F34E95D67AABA8050799D8942891A3EDE2AB8C19005217C876101BFC`：
  - `OpenRoleEditor`：已有 Dirty 草稿时不再只匹配同 RoleID——若是 Create 或不同 RoleID，保留原草稿、清 roleDelete、设 Notice「当前有未保存的角色草稿；请先保存或取消，再打开其它角色（已保留当前草稿，未发送命令）」并返回（本地 no-op、零命令）；同角色同视图静默保留供重滚；同角色内置模板→成员视图保留并原 Notice 不变。
  - `OpenBuiltinTemplateEditor`：同样对 Create/不同角色拦下并设通用 Notice；同角色成员→模板保留并原 Notice；同角色模板重开静默保留。
  - `OpenNewRoleEditor`：已有 Dirty 草稿（含 Create 自身）时不再重置为空草稿，保留并设 Notice「当前有未保存的角色草稿；请先保存或取消，再新建自定义角色（已保留当前草稿，未发送命令）」；干净/无草稿仍既有 fresh 行为（包括干净 Create 重开）。
  - `RestoreRoleDefault`：若 Dirty 且 Create（可能占用目标 ID）→ 保留并 Notice「当前有未保存的新建角色草稿；请先保存或取消，再恢复默认…」零命令；若 Dirty 且 RoleID==被恢复角色（内置模板稿或成员稿）→ 保留并 Notice「当前角色有未保存修改；请先保存或取消，再恢复默认…」零命令。若脏草稿属于其它角色（如 custom security），restore coder 默认不会丢它，仍发送精确 restore 命令并保留 security 草稿。
  - 保留既有：Close/取消显式丢弃；干净草稿/不同角色/无效角色按既有路径；成功保存/删除/恢复默认/切会话清理不变；`RequestDeleteCustomRole`/`ConfirmDeleteCustomRole` 未改——删除仍是显式两阶段确认（现有测试依赖编辑中可请求删除、保存清 pending、确认成功后才清匹配草稿），不在本轮拦下。
- `internal/ui/m3_role_team_render.go` **40015B 880 行** `89A5E53A8AF7FAF91C057D2304C08724463982768D11CC958ED6D2DD1E21AF3B`：
  - 新增 `m3RoleEditEffectiveScrollTarget(v, requested)`：当前有 Dirty 非 Create 草稿时返回仍打开的原角色（若 requested 是别的角色）；否则 requested。新建草稿固定渲染在角色团队卡顶部，无需重滚。
  - `renderM3RoleTeams`「新建自定义角色」点击先 `requestScroll(effective(v,""))`；角色行「编辑角色」/内置「编辑角色」/「编辑成员」改用 effective(v, rt.ID)；「恢复默认」在同角色脏草稿时 requestScroll(rt.ID) 供拦下后重滚。
  - **reviewer-r130 边界 Major 修复（孤儿脏草稿）**：`renderM3RoleTeams` 在删除确认之后、角色行与空列表早退之前，若 `RoleEdit != nil && !Create && findRoleTemplateSummary(RoleTemplates, RoleID)==nil`（脏草稿所属角色被外部投影移除/改来源，无匹配角色行可挂编辑器，守卫又拦其它入口），则显示 Alert「角色已不存在」+说明（可能被外部删除/来源变化；草稿仍保留在下方可复制；保存会被后端拒绝；取消后可打开其它角色）+ 正常 `renderM3RoleEditor` 编辑卡。匹配行存在时不触发、不重复渲染；空角色列表也保留卡片。可点「取消」（CloseRoleEditor）脱困。
- `internal/ui/m3_group_layout.go` **34997B 879 行** `EE1E5278DAFD8FEFB5D1384F4A7FAE2C778671711DFE7BC39EF285975D102E50`：
  - `openRoles`（角色动态「管理角色 · X」）用点击时 `snapshot()` 算 effective 目标。
  - 角色坞具体角色按钮：**点击时重新 `snapshot()`** 算 effective 目标。角色坞 DynamicOn key 只含角色摘要，闭包里的 `v` 可能是草稿变脏前旧捕获（Round130 Tester 实测：首次实现沿用 v 导致被拦下后未滚回原编辑器、标题仍在 Y≈1183 失败）；改点击时读最新 snapshot 后 Tester PASS。这是本轮调试发现的真实响应式闭包陷阱，已修正并记录。
- 新 `internal/ui/m3_role_dirty_guard_global_test.go` **18726B 384 行** `8A888F9E6009A1C68AEC70CAEB997C86B1D7153A2AD636FFD422035E93878EDA`：
  - `TestRound130RoleDirtyDraftGuardsOtherOpenPaths`：custom/新建/builtin 三类脏草稿分别尝试打开其它角色/新建/内置模板/恢复默认 → 保留草稿+对应 Notice+零命令；同视图重击保留并清旧冲突 Notice；Close 后切换/新建恢复干净。
  - `TestRound130RestoreRoleDefaultPreservesDirtyDraft`：内置模板脏、内置成员脏均拦下保留+Notice+零命令；其它角色（custom security）脏时 restore coder 仍允许且 security 草稿原样保留、精确命令 1 条。
  - `TestRound130RoleDockCrossRoleClickKeepsDirtyEditorInView`（1584×1067 Tester）：打开 uxcheck 干净态显示「草稿未改动」且未保存提示不出现 → 改名后「未保存修改」出现 → 回群聊 → 点 coder 角色坞 → 被拦下、角色面板显示拦截 Notice、自动滚回原 uxcheck 编辑卡首屏可见、脏提示可见、草稿保留/Dirty/名称保留、零命令。
  - `TestRound130OrphanDirtyDraftRemainsVisibleAndCancellable`（Tester，关闭 Major）：dirty uxcheck 后从投影移除 uxcheck（其余 9 角色仍在）→ 角色面板 Alert「角色已不存在」/说明与编辑卡首屏可见、未保存提示可见 → `OpenRoleEditor("coder")` 仍被拦下保留原稿+Notice、零命令 → 点「取消」清草稿与 Notice → `OpenRoleEditor("coder")` 成功为干净草稿、零命令。

**红绿：**
- 红（最终，含孤儿用例）：旧 HEAD `7e65654` + 最终新测 overlay（detached worktree 已清理）exit1：脏 custom/新建/builtin 打开其它角色分别被替换成 coder/security；脏内置模板与成员恢复默认直接清草稿并 Notice 空；Tester 跨角色点击切走且原编辑卡不可见；孤儿草稿测试缺「角色已不存在」说明/编辑卡。`round130-red-test.log` 9854B `F84E80ECE08F1D3669088355CCABECBB41CA29B3A1133ECF00EB3CAD01A5A177`。
- 绿（最终，含孤儿修复）：`round130-validation.log` 8253B `88212A08B48540FB751683D60B89D6648E22302B01EB659472418D80C2DBB3BC`（wall121.29s）：gofmt -l 4 文件空 exit0；build ./... exit0 11.28s；vet ./internal/ui exit0 3.52s；diffcheck exit0；Round130 targeted PASS ok0.540s（4 顶层全含）；Round129 PASS ok0.428s；Round128 PASS ok0.689s；Round127 PASS ok0.505s；Round126 PASS ok0.441s；Round124 4 PASS ok0.534s；P49/P50 逐键 PASS ok0.923s；全量 internal/ui PASS ok40.674s（wall45.24s）；cmd/coagents PASS ok1.355s；cmd/coagents-cli PASS ok6.534s。主控过程中另跑过全量 UI PASS ok98.426s、Round130 targeted PASS；初版验证 wall398.28s（旧机器慢）时全 PASS（孤儿修复前）。本轮仅 Tester offscreen，无真窗 CUA。

**独立审核：** reviewer-r130 首轮**通过（0 blocker；1 项边界 major 建议本轮修或如实列未修；3 项可选 minor）**。Major：脏草稿角色被外部投影移除后无匹配角色行→无编辑卡/取消，守卫又拦其它入口，只能切会话（探针删 uxcheck 模板，hasEditorTitle=false，Notice 仍称保存或取消）。主控按最小方案修复：顶部保留孤儿编辑卡+Alert「角色已不存在」+说明，可取消；补 Tester 覆盖。**Delta 复审：Major 关闭，通过**——reviewer 读 diff 确认孤儿分支只在 `!Create && findRoleTemplateSummary==nil` 时触发、匹配行不重复、空列表保留卡片、保存仍后端拒绝、取消走 CloseRoleEditor；独立复跑 Round130 4 顶层 PASS 0.929s、gofmt/vet 通过（未再全量）。可选 Minor 未改并记录：①目标校验先于 Dirty 守卫——脏草稿点 Error/消失目标走目标错误分支，不清 roleDelete、Notice 为目标错误，草稿仍保留零命令；②行/新建/恢复闭包仍用渲染时 v（dock 已改 snapshot）；若草稿在未刷新前点击，标题可能仍用旧滚动目标（探针 fresh 刷新后 Y=209 可见；stale Y≈1183 被裁，草稿/Notice 正常；正常 rev tick 后刷新）；③新测未断言拦下清 roleDelete、Tester 仅 dock +孤儿，行/新建/恢复/角色动态入口未逐一 UI 覆盖（controller 与 effective helper 覆盖）。详见 `round130-independent-review.log` 与 summary/observation。

**边界/未完成 backlog：**
- 保护覆盖：同角色重开/内置两视图（Round129）＋不同角色/新建/新建重击/恢复默认（本轮）；均以本地 Notice+保留草稿实现，不是全局模态确认弹窗。
- 未纳入保护：删除自定义角色（显式两阶段确认，现有测试依赖既有语义）、切换会话/NewSession/OpenWorkspace（既有会话级清草稿语义，测试锁定）；保存失败后再次点击同角色仍保留草稿但会清旧失败 Notice（Round129 已记录）；外部投影移除角色时本轮已提供孤儿编辑卡+Alert+取消（保存仍由后端校验拒绝），外部其它变化/角色 Error 目标先走错误分支（Minor①）。行/新建/恢复闭包在当前渲染帧一般已刷新，极端无刷新点击的旧滚动目标为 Minor②。不宣称全局模态确认弹窗或保存前自动合并外部变化。
- ①自定义角色仍不参与 engine 自动派发/审阅/终验；一角色多 coder 写包并行调度未改；默认 Engine/新 UI 真窗真实多成员协作未重验。②角色 UX 仍有 O2 测试加严、命名/默认范围/按成员动态/用户化错误等；无真窗/1024 新建真窗/其它窄尺寸/Notice 极长。③顶层 CLI 帮助陈旧文案、交付包 minor 不在本轮。④未跑全仓/engine/workbench 全包/race/三端/完整产品门；外部 `AGENTS.md` 未纳入；Goal active 不标 complete。

**验证命令（示例）：** `GOTOOLCHAIN=local CGO_ENABLED=0 GOPROXY=off go test ./internal/ui -run '^TestRound130' -count=1 -v`；文档落 `docs/design.md` §142、`docs/superpowers/HANDOFF.md` §15.123、`docs/acceptance/m3.md` Round130、`docs/superpowers/specs/2027-01-01-dark-agent-operations-console-design.md` §18。提交/push/证据计数见证据目录 summary/observation/commit/push/final-git 日志。
