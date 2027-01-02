# Coagents — Round126：角色坞重击同一已打开角色即时回滚编辑卡顶部（新 Goal Round5，修复 Round124 O-1）

> **面向 AI 代理的工作者：** 本计划记录新 Goal 第 5 轮（角色编辑滚动定位续修：已打开同一角色时再次点击角色坞/入口应立刻把编辑卡滚回首屏顶部）、红绿测试、真窗验收、独立审核与交付；未完成项如实列出，不冒充整项目标完成。

**Goal 背景（新 Goal `goal-b767ce73-dd50-48ee-8369-5716f25ed0c5`，active，Round 5/256）：** 用户要求继续验证自定义角色/一角色多 agent、打磨多角色协作与专业 UI/UX。旧 Goal rev28 complete 不重开。Round4（Round125）完成真实多成员 E2E 验证（coder 2 成员顺序写包、reviewer 2 成员并发审阅、自动终验/合回，产品源码未改）。本轮起点 HEAD=origin `624c91ff7eaa50fe5c689e946bb488aa3de81ff9`（Round125 docs）。本轮选做 Round124 审核 O-1：真窗中若角色编辑已打开且用户已滚到表单下方，再次点击同一角色坞按钮，视图值未变导致角色区 `DynamicOn` 不重渲染，挂起滚动要等下一次草稿修改（或 rev tick）才可能生效；用户会以为点击无反应。只改 UI 滚动触发；不改后端/Engine/命令/草稿/角色数据/文案/默认范围/权限。

**实现（4 tracked Go + 1 新测试）：**
- `internal/ui/m3_role_team_render.go` **35075B 814 行** `B5D227715AB1D12603E557C0157AE32AE62FD075E6704E6BCE08F1A63B9CAB36`：`m3RoleTeamSignals` 新增 UI-only 响应式 `scrollEpoch *ui.Signal[uint64]`（`newM3RoleTeamSignals` 以 `ui.NewSignal[uint64](0)` 初始化）与 nil-safe `requestScroll(roleID string)`：设 `pendingScrollRole` 后 `scrollEpoch.Update(func(n uint64) uint64 { return n+1 })`。角色行三个编辑按钮（自定义编辑/内置模板编辑/内置成员编辑）由直接设 pending 改为 `sigs.requestScroll(rt.ID)`。`renderM3RoleEditor` 末尾仍一次性消费 pending（先清空；匹配才 ScrollIntoView(Align Start)）。
- `internal/ui/m3_group_layout.go` **34690B 877 行** `97665C362B3A9799699AA85E82C0E0AB8FC7853C15053F3BDAF8858C18177F4A`：`openRoles` 闭包（角色动态卡片入口）与角色坞按钮改用 `roleSigs.requestScroll(...)`；角色面板 DynamicOn key 改用 `m3RoleTeamsRenderSignature(snapshot(), roleSigs)`；更新入口注释。
- `internal/ui/m3_role_team.go` **37097B 888 行** `AEC26065AEBB5B2BCE7933144C385C1846CF7DDC8C6FEC1A0E2BE50B5E192B51`：新增 `m3RoleTeamsRenderSignature(v, sigs)` = 原 `m3RoleTeamsSignature(v)` + `|scroll:<sigs.scrollEpoch.Get()>`（nil-safe）；原签名函数与角色团队数据字段语义不变。DynamicOn key 读取 Signal，点击 Update 后立即重算并重渲染角色区，不再等外部 rev tick。
- `internal/ui/mygo.go` **59878B 1465 行** `308055185B1A38F147A4C05C4765BF52C577B768A42780CDEF6216549D20B943`：旧 `renderM3Root` 角色团队 DynamicOn 也改用 `m3RoleTeamsRenderSignature(snapshot(), roleSigs)`，保持旧入口一致。
- 新 `internal/ui/m3_role_rescroll_test.go` **4629B 104 行** `A927A11E3F66CEDB3B8F671BFA8302B648621D454A5F3507C442AB127C30401B`：`TestRound126RoleDockReclickSameRoleScrollsAgain`（两个子场景：自定义角色 `uxcheck`、内置成员编辑器 `coder`）：从角色坞打开→顶部标题可见→滚到表单下方（标题 y≈144→444 / 127→370，离开顶部）→不改草稿/不调用 `bump()`（不递增 rev）/仅推进两渲染帧再次点同一角色坞按钮→标题必须立即回到 top（下界 `Y>=-0.5`、上界 `top.Y+3`、且在发送 footer 上）、顶部「取消」首屏可见、零命令、仍打开同一角色草稿、可直接点取消并关闭。旧测试零改动。
- 未改 controller 业务语义、后端、Engine、workbench、CLI、命令字段、草稿格式、角色数据、权限、默认范围与文案；外部 `AGENTS.md` 仍为既有 ` M`，从未纳入。

**审核与修复（reviewer-r126 首轮不通过 1 Major → 修复 → delta 通过）：**
- **首轮发现（v1）**：`scrollEpoch` 为普通字段，不是响应式 Signal；D1 角色区 DynamicOn 的 memo 仅在 rev 等依赖变化时重算，重击后要等 `buildM3DesktopView` 每 400ms rev tick 才重渲染并滚动（≤400ms 延迟）；早期测试在重击后先 `bump()`，恰好掩盖该延迟。另有可选 minor：断言只有上界/底部边界缺下界、只测 D1 角色坞重击、注释旧名；observation：重复点击仍调用既有 OpenRoleEditor 会重置未保存草稿（既有行为，非本轮引入；可作为后续产品决策）。
- **修复（v2）**：`scrollEpoch` 改 `*ui.Signal[uint64]`，`requestScroll` 使用 `Update`；render signature 使用 `Get`；测试重击后**不 bump**、只 `tt.Frame()`×2；断言增加 `restored.Y >= -0.5` 下界与顶部「取消」可见；更新 `m3_group_layout.go` 注释。v2 源指纹如上，validation v2 重跑覆盖（4306B `E87C4E68…`，见下）。
- **delta 复核（通过）**：reviewer 独立核对 5 源+2 日志 hash；确认 `Get` 在 DynamicOn key 中被依赖（旧码 no-bump 红测 FAIL、新码 PASS 非偶然）；核对 MyGo 事件处理（input.go 经 reactive.Handle；点击回调内写入批处理到 handler 返回，reactive flush 后 OpenRoleEditor 已完成，从角色 B 切 A 时 pending 不会在旧草稿提前消费）；tick 时 epoch 值不变、key 相同不重建（仅点击递增，无循环/无限重建）；撤回上一轮“失败请求且另一草稿打开时 pending 可能不清”的 minor（`renderM3RoleEditor` 对任意非空 pending 先清零再匹配，不匹配时不会滞留也不会滚动）；下界与注释均已修。Delta 结论 **通过，原 Major 关闭，无 blocker/major/minor 需继续修**；仅保留可选观察（测试止于 D1 角色坞重击，角色动态/行内按钮/旧 renderM3Root 由静态核对均走 requestScroll 且签名更新；UIA 墙钟不能精确测帧延迟，不依赖 tick 由 no-bump 测试证明）。reviewer 未独立复跑真窗/全量，仅抽查指纹/日志并复跑 targeted（count=1/3）与 Round124（count=1/3），gofmt/vet/diffcheck 静态检查通过；工作树未改。

**红绿验证：**
- 红测（旧 HEAD `624c91f` 代码 + 最终 no-bump 测试 overlay，detached TEMP worktree，跑后已移除）：`round126-red-test.log` **1766B** `5D1288E1CF89533CF0F741ED965F47010DDCFC7BD6B1F4760E2116F24946EECA`；exit1，两子测均 FAIL——`custom-role` before Y=144.00708 → moved 444.00708 → restored 仍 444.00708；`builtin-member-editor` before 126.86249 → moved 369.93747 → restored 仍 369.93747（无重渲染滚动）。
- 绿测 v2：`round126-validation.log` **4306B** `E87C4E685BA15AFCE02C3C82B6544AE4F5E2967DEED890F57D701927D12B1386`；gofmt -l 5 文件空 exit0；`go build -buildvcs=false ./...` exit0 8.08s；`go vet ./internal/ui` exit0 2.88s；`git diff --check HEAD` exit0；Round126 targeted PASS（ok0.463s，wall3.71s，两子测 PASS）；Round124 回归 4 顶层 PASS（ok0.499s，wall3.68s）；全量 `internal/ui` PASS ok32.730s（wall36.54s）；`cmd/coagents` PASS ok1.387s（wall9.6s）；`cmd/coagents-cli` PASS ok7.450s（wall12.27s）；总 wall77.13s。未跑全仓/engine/workbench 全包/race/三端。
- 最终审计二进制（工作树 built）：`%TEMP%\round126-coagents.exe` **27915264B** `463E786C263FB1ED1B17CEFC1EB77E7AED71290E641CDA66004D8355C1117801`（`go build -buildvcs=false ./cmd/coagents` exit0 4.96s；v1 旧普通字段构建 27912704B `E6639D2D…` 不用于最终证据）。

**真实窗口验收（受控审计副本；未保存/未发送/未跑模型/未合并；证据 `round126-role-rescroll`）：**
- 受控副本 `%TEMP%\round126-role-rescroll-audit\{repo,engine-data}`（R124 审计副本副本；6 角色：analyst/audit/security/uxcheck 各 1 成员、coder 3 成员、reviewer 1 成员；repo clean/main）。备份 R98 launcher target/config 后临时替换；经既有获批 launcher `%TEMP%\coagents-r94-engine.exe` 启动真实 Engine D1 窗口 1584×1067（sessionLocked=false）。
- 首次点底部角色坞「体验检查（1 个成员）」（UIA invoke dispatched true）：编辑卡自动到首屏顶部——Text "编辑自定义角色" bounds `[747,328,113,21]`（屏幕坐标）、保存范围 `[747,430]`、顶部保存修改 `[1354,428]`、顶部取消 `[1457,428]`，发送 footer `[1706,1147]`；截图 `round126-real-window-editor-open-top.png` 163062B `7499EF25…`。
- 在滚动区向下滚 3 次 CUA scroll（`[800,600]`、deltaLinesY=-10，dispatched true）：标题移到 `[747,18,113,21]`（视口上外/不可见），底部添加成员/保存修改/取消在 `[747,882]/[850,882]/[952,882]` 可见；截图 `round126-real-window-editor-scrolled-down.png` 167836B `65CA47FF…`。
- **重击同一角色坞按钮**（不修改任何字段）：UIA `Button focused "体验检查（1 个成员）"` bounds `[717,996,175,22]` invoke dispatched true；随后 title 回到 **`[747,328,113,21]`**、保存范围 `[747,430]`、保存修改 `[1354,428]`、取消 `[1457,428]`、发送 `[1706,1147]`；截图 `round126-real-window-reclick-restored-top.png` 163161B `05214389…`，首屏再次可见标题/只读 scope/顶部主操作/字段，与首次打开顶部位置一致。说明：CUA invoke 调用本身 2390ms（UIA/provider round-trip），t0→观察到回顶 3247ms，墙钟不能精确测帧延迟；不依赖 tick 由 no-bump offscreen 测试证明。点击后未保存/零命令（后续核对角色文件 hash 未变、仓库 clean）。
- 随后 UIA invoke 顶部「取消」：编辑标题消失、角色面板保留；UIA invoke Window 关闭；3.5s 后无 coagents 进程。共 4 张真窗 PNG（chat-start 136288B `B08FCBFE…`、open-top、scrolled-down、reclick-restored-top）+ `round126-real-window-audit.log` + `round126-real-window-meta.txt` 归档。
- 恢复：launcher target 恢复 R98 `%TEMP%\coagents-r94.exe` 27553280B `17F57343…`，config 恢复 R98 原值；审计 `.engine.lock` 清理；审计/原 R124 副本 6 角色 TOML hash 全未改；无进程。首次写 config 时 PowerShell 数组换行曾把值拆行导致 launcher 空值打开默认数据根旧窗口（只读查看、零点击）；已立即关闭、修正 5 行 config 后重新以审计副本启动，并清理该次在默认 `%APPDATA%\Coagents\engine` 留下的 stale `.engine.lock`（pid 35628 已不存在）。该运维插曲不影响最终真窗证据；未改 R114/R124 原件或证据。

**未修 backlog / 边界（如实）：**
1. 自定义角色仍不参与 engine 自动派发/审阅/终验（最大功能缺口；Round125 只验证内置 coder/reviewer 多成员）。
2. 一个角色多 coder 写包仍顺序执行（Round125 实测 gap 6.478s，未查根因/未改调度）；reviewer 真并发但在全部编码完成后启动，未流水线化。默认 Engine/新 UI 下真实多 agent 协作未重验；其他角色 UX backlog（命名/默认范围/按成员动态/用户化错误/“添加成员”首屏等）保持。
3. 本轮只修 UI 点击滚动触发；重复点击同一已打开角色仍调用既有 `OpenRoleEditor` 并重置未保存草稿（既有行为，非本轮引入；若 dirty 可考虑提示或仅 requestScroll 不重开，属后续产品决策）；测试覆盖 D1 角色坞重击两种编辑器（custom/builtin members），角色动态/行内编辑/旧 renderM3Root 由静态核对 + 旧测试回归覆盖，未逐一真窗重击。
4. 顶层 `coagents-cli -help` 的 run 条目陈旧文案（Round125 观察）本轮未改；交付包 minor m-1/minor-N1（wordstats/jsontool README 与 stdout 写失败承诺）不在本轮范围；Round125 已记录不改写交付。
5. 本轮真窗仅打开/滚动/重击/取消/关闭，未保存/未创建/未删除/未发送/未跑模型；不宣称完整 `m3.real-window` 产品门；未跑全仓/engine 与 workbench 全包/race/三端；外部 `AGENTS.md` 始终未 stage/commit；Goal active，不标 complete。

**审核与交付：**
- [x] `reviewer-r126` 首轮不通过（1 Major：普通字段依赖 ≤400ms rev tick；无 blocker）→ v2 响应式 Signal + no-bump 测试 + 下界/注释 → delta **通过，Major 关闭，无 blocker/major/minor**；可选观察保留（见上）。
- [x] 文档落 plan `2027-01-02-role-dock-reclick-rescroll.md`、design §138、HANDOFF §15.119、m3 Round126、spec §14；回填 reviewer 首轮/修复/delta、真窗、证据。
- [x] 提交并尝试推送：最终 **10 文件**（Go 4 修改：`m3_role_team_render.go`、`m3_group_layout.go`、`m3_role_team.go`、`mygo.go` + 新测试 `m3_role_rescroll_test.go` + 5 docs：新计划/design/HANDOFF/m3/spec；不含外部 `AGENTS.md`）。确切 staged/提交/push/HEAD/证据计数见本轮证据目录 summary/observation 与终稿；首试结果以 push 日志为准。

**后续优先级（本 Goal 未完成）：**
1. 自定义角色参与自动工作流能力语义（设计/实现/真实 DSH 验证，最大功能缺口）。
2. 多 coder 写包并行调度根因与可行方案；默认 Engine/新 UI 真窗真实多成员协作与多角色协作。
3. 角色配置 UX 续打磨（操作命名统一、默认范围、按成员动态、用户化错误、“添加成员”首屏、dirty 重击提示/不重开等）与陈旧 CLI 帮助文案核对修正。
4. 既有残余按旧路线；Goal 保持 active，不标 complete。