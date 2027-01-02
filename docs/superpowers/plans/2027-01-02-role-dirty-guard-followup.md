# Coagents — Round131：未保存草稿保护收尾（守卫优先于失效目标校验 + 角色入口实时读取最新草稿）+ 真窗尝试（新 Goal Round10）

**Goal 背景：** 新 Goal `goal-b767ce73-dd50-48ee-8369-5716f25ed0c5` active，Round 10/256。起点 HEAD=origin=`bc4bdd7`（Round9 Round130 已推送，ahead/behind 0/0；工作树仅外部 ` M AGENTS.md`；无 coagents 进程）。Round130 reviewer 通过但留 3 项可选 Minor：①目标校验先于 Dirty 守卫（脏草稿点 Error/消失目标走错误分支、不清 roleDelete、Notice 为目标错误）；②角色行/新建/恢复调用闭包仍用渲染时 v（dock 已用 snapshot，极端未刷新点击旧滚动目标）；③测试未覆盖拦下清 roleDelete、行/新建/恢复/角色动态入口。本轮收尾三项并尝试真实窗口验收。

**实现（3 生产 Go 修改 + 1 新测试 + 5 docs；旧测试零改动）：**
- `internal/ui/m3_role_team.go` **40875B 952 行** `02F2149C54648511A1C99E578028C72959E7FAA46CC096401364C43C42FEBDC9`：
  - 新增 `guardDirtyRoleDraftLocked(roleID, wantBuiltinTemplate, newRole)`（调用方持 c.mu）：Dirty 草稿存在时清 `roleDelete`/旧提示、保留草稿；按入口写 Notice（新建→「…再新建自定义角色…」；Create/不同 RoleID→「…打开其它角色…」；内置模板→成员或成员→内置模板→对应先保存/取消切换提示；同角色同视图→静默保留供外层重滚），返回 true 拦下、零命令。
  - `OpenRoleEditor` / `OpenBuiltinTemplateEditor`：先 `clearLocalNotice`，再在目标存在/加载错误/能力判断**之前**执行守卫；被拦时即使目标是 ghost/Error 也优先说明未保存草稿并保留，不再只报目标错误或残留待确认删除。干净/无草稿路径仍走既有校验与构建。
  - `OpenNewRoleEditor`：先守卫（任何 Dirty，含 Create 自身与脏 Create 重击）再检查 RoleCatalogEditable/构建草稿；被拦保留原稿并给新建冲突 Notice。
  - `RestoreRoleDefault`：scope 参数校验仍在最前；随后在目标查找/可恢复性校验**之前**先查 Dirty：Dirty+Create→「当前有未保存的新建角色草稿…」；Dirty+RoleID==目标→「当前角色有未保存修改…」；均保留草稿零命令。其它角色脏草稿不阻止 restore，仍按目标真实状态校验/发送并保留该草稿（目标不存在仍报未找到、零命令）。
  - Clean/保存/删除（两阶段确认）/Close/Cancel/会话切换等既有语义不变。
- `internal/ui/m3_role_team_render.go` **40755B 891 行** `1893FBF3D16A08EAD9E72FA497A54C326B31FB7A04A66E00BCE058582B97D7B5`：
  - `m3RoleTeamSignals` 新增 `view func() M3View`；新增 `effectiveScrollTarget(requested)`：点击时若已接线则读最新 `view()` 传给 `m3RoleEditEffectiveScrollTarget`，未接线（直接 renderM3RoleTeams 的单元测试）回退 requested。
  - 新建按钮、角色行「编辑角色/编辑成员/恢复默认」改用 `sigs.requestScroll(sigs.effectiveScrollTarget(...))`，不再用渲染闭包里的旧 v；覆盖 Round130 Minor②，修正草稿未刷新一帧时点击被拒入口重滚不回去的问题。Restore 统一先 requestScroll effective：干净同角色恢复成功时无草稿、挂起由既有 `RoleEdit==nil` 清理；失败时重滚当前卡（可能轻微滚动，非错滚）。
- `internal/ui/m3_group_layout.go` **34919B 879 行** `2BDB553950A522FC5D784C714EF79401809CAEE18C9E20A80FF9038231A25175`：
  - 在根布局中设 `roleSigs.view = snapshot`；`openRoles` 与角色坞具体角色按钮改用 `roleSigs.effectiveScrollTarget(...)`（点击时读最新视图；dock 不再手写 snapshot 调用，减少重复）。
- 新 `internal/ui/m3_role_dirty_guard_followup_test.go` **13682B 272 行** `9D9B7F65CF89878D893107802318EDA1E1A86D4FA32014B4D6BFBFE009CC470D`：
  - `TestRound131DirtyDraftConflictPrecedesTargetValidation`：custom 脏草稿先留 pending delete 与旧错误提示，再点 ghost/Error 目标→优先未保存 Notice、清 pending、仅写目标 Error 不触发模板加载错误、草稿保留零命令；内置模板入口 ghost/Error 同样优先；脏 Create 点 ghost 角色/内置模板优先未保存、新建被拦；restore 同角色脏+目标 Error→优先未保存修改；其它角色脏时 restore ghost→仍报未找到、security 草稿保留零命令。
  - `TestRound131RoleSignalsEffectiveScrollTargetUsesLiveView` 两 Tester 1584×1067：干净渲染后不 bump 地改脏草稿，再点角色行「编辑成员」（p46TesterClickScrolling）或滚动到「新建自定义角色」点击；守卫拦下后应滚回原 uxcheck 编辑卡（含 Notice/未保存提示/草稿保留/零命令）。

**红绿：**
- 红：旧 HEAD `bc4bdd7` + 最终新测 overlay（可编译，新测不直接引用新方法；detached worktree 已清理）exit1：custom 脏点 ghost 返回「未找到角色模板 "ghost"，无法编辑成员」；脏 Create 点 ghost 返回同一目标错误；stale「新建」点击被拦后 title Y=1169.82 > send Y=1030.42 不可见。**子测事实**：stale 角色行「编辑成员」旧 HEAD PASS（未捕获旧实现，reviewer 变异复核确认）；restore 子测旧 HEAD PASS（旧 Restore 不校验 Error，仅设 Error 不构成优先级证明）。`round131-red-test.log` 7151B `9AF7A6AB9E2874C0B9EA0D8E2182EED16EF1D73BE5383CDD44B7E8F5F80854FF`。
- 绿：`round131-validation.log` 10175B `A974815C54EF8CA0C0538C5A0C347117EF99E67CFDFCF6DEDAB7FDAE14AE7F9E`（wall140.56s）：gofmt -l 4 文件空 exit0；build ./... exit0 11.63s；vet ./internal/ui exit0 5.76s；diffcheck exit0；Round131 targeted PASS ok0.613s；Round130 PASS ok1.068s；Round129 PASS ok0.708s；Round128 PASS ok0.730s；Round127 PASS ok0.823s；Round126 PASS ok1.914s；Round124 4 PASS ok0.590s；P49/P50 PASS ok0.560s；全量 internal/ui PASS ok41.090s（wall44.29s）；cmd/coagents PASS ok1.348s；cmd/coagents-cli PASS ok8.273s。此前主控另跑全量 UI PASS ok38.171s。本轮产品验证仅 Tester offscreen。

**独立审核：** reviewer-r131 **通过，0 blocker / 0 major / 2 项可选 minor，无必须修项**。独立复跑 Round131 targeted PASS 0.584s、全量 internal/ui PASS 39.621s、go vet/gofmt -l/diff --check 通过；4 文件大小/SHA256 与最终日志一致；旧 HEAD overlay 可编译整体 exit1；临时 worktree 已清理。生产审查：守卫前移、scope 最先、脏 Create/同角色优先、其它角色保留、清 roleDelete/旧提示、零命令、clean 路径均符合目标；live snapshot 覆盖 group 根下 dock/角色动态/行新建恢复等入口，nil/未接线安全回退；未发现锁序/生命周期/丢稿/重复 Notice。**Minor 1**：stale 角色行子测旧 HEAD PASS，未捕获旧实现；reviewer 变异测试把行回调改回旧闭包后两子例仍 PASS（仅 stale 新建红），不能防该入口接线回归；代码统一修复经静态接线核对正确。**Minor 2**：restore 子测旧 HEAD 亦 PASS；仅设 Error 不构成优先级证明；同角色目标消失、脏 Create+restore 未覆盖；reviewer 探针验证新码两情形 PASS，建议可选补强。**Observation**：guard 与赋值分两次取锁存在理论并发间隙（UI 单线程不可达）；Restore 无条件 requestScroll，干净同角色恢复失败时可能滚动（非错滚）。以上 minor/obs 未改代码，文档/总结如实记录。

**真窗尝试（不完成、不计为产品验收）：**
- 受控审计副本（`%TEMP%\round131-real-window-audit`，repo 6 角色 TOML 与 R126/R127 相同、engine-data 备份）＋当前构建 27933696B `FAB8AA9F…` 临时替换 launcher；CUA 首次启动成功，窗口 1584×1067、深色控制台正常渲染并截图（`round131-real-window-attempt-initial.png` 154665B `8862AC5C…`）。因旧 engine-data 活跃会话仍为旧工作区、角色坞仅 3 内置角色，截图只证明可开真窗。
- 关闭后想重置空 engine-data 重开：同一 exe 报 CUA `EBUSY ... cua-application-...lock`；改新文件名启动触发 `APP_ACCESS_TIMED_OUT`（未获批准）。按约束不绕过/不重放，放弃本轮真窗验收。已停进程、恢复 R98 target/config、删除临时 exe、清理本次临时启动产生的默认 stale lock（dead pid 25164，默认 ledger mtime 未变），审计 repo 仍干净。详见 `round131-real-window-attempt.log`。
- **未完成真窗项**：1024×768 新建布局、真实桌面脏草稿状态/跨角色拦截/孤儿卡/重滚/真实输入与 Notice 均未真窗验证；不得宣称 Round128–131 真窗通过。

**边界/未修 backlog：**
- 保护仍为本地 Notice+保留草稿，不是全局模态确认/自动合并外部变化；删除自定义角色仍两阶段显式确认、切会话/NewSession/OpenWorkspace 仍按既有清草稿；保存失败重击保留草稿清旧失败 Notice；孤儿草稿可看可取消、保存仍由后端拒绝。
- ①自定义角色仍不参与 engine 自动派发/审阅/终验；一角色多 coder 写包仍顺序执行；默认 Engine/新 UI 真窗真实多成员协作未重验。②角色 UX 仍有 O2 测试加严、O3 文案、命名/默认范围/按成员动态/用户化错误等；本轮无真窗/1024 新建真窗/其它窄尺寸/Notice 极长。③顶层 CLI 帮助陈旧文案、交付 m-1/minor-N1 不在本轮。④未跑全仓/engine/workbench 全包/race/三端/完整产品门；外部 `AGENTS.md` 未纳入；Goal active 不标 complete。

**验证命令（示例）：** `GOTOOLCHAIN=local CGO_ENABLED=0 GOPROXY=off go test ./internal/ui -run '^TestRound131' -count=1 -v`；文档落 `docs/design.md` §143、`docs/superpowers/HANDOFF.md` §15.124、`docs/acceptance/m3.md` Round131、`docs/superpowers/specs/2027-01-01-dark-agent-operations-console-design.md` §19。提交/push/证据计数见证据目录 summary/observation/commit/push/final-git 日志。