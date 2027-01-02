# Coagents — Round124：角色编辑自动滚动定位（新 Goal Round3，修复真窗 backlog①）

> **面向 AI 代理的工作者：** 本计划记录新 Goal 第 3 轮（角色配置 UX 续打磨：点击打开角色编辑后自动滚入视口）、真实窗口验收、自动验证、审核与交付；步骤用复选框跟踪，未完成项列出，不冒充完成。

**Goal 背景（新 Goal `goal-b767ce73-dd50-48ee-8369-5716f25ed0c5`，active，Round 3/256）：** 用户要求继续验证自定义角色/一角色多 agent、打磨多角色协作与专业 UI/UX；旧 Goal rev28 complete 不重开。Round3 起始重试 Round123 未成功推送：首次重试即成功（4.78s，`63d8fbc..9e9006c`），origin 已到 `9e9006c`；追记 `round124-role-editor-scroll\round123-push-retry-after-round2.txt`（不修改 Round123 终端快照）。本轮不宣称整项目标完成。

**本轮范围与产出（修复 Round2 真窗新发现 backlog①）：** 从底部角色坞点位于角色列表下方的角色，或从角色动态卡片「管理角色 · <角色>」进入、或点角色行编辑按钮时，角色面板/编辑草稿会打开但编辑表单在首屏/底部坞下看不到（Round2 真窗：标题 y=1112、顶部按钮 y=1212；Reviewer 1024 探针同源），用户以为无反应。本轮只修 UI 滚动定位：点击入口记录 pending 目标；对应编辑卡挂载后 `ScrollIntoView(Align Start)` 自动滚入角色面板滚动区顶部；仅消费一次，重渲染/编辑中不反复跳回；无编辑态清除挂起。不改后端/Engine/命令/草稿/角色数据/文案/默认范围/权限；保留 Round123 首屏主操作条。

**实现（2 tracked Go + 新 Tester）：**
- `internal/ui/m3_role_team_render.go` **797 行 34176B** `56E71A138866E0B4ADE8FC5732CF9C1D18B988A75431DE93985C5B8328A088E7`：`m3RoleTeamSignals` 新增 UI-only `pendingScrollRole string`；`renderM3RoleTeams` 在 `v.RoleEdit==nil` 时清挂起；`renderM3RoleRow` 三个编辑入口（自定义编辑/内置模板编辑/内置成员编辑）调用前设目标；`renderM3RoleEditor` 将 `consoleCard` 存为 `card`，末尾一次性消费 pending、匹配 `edit.RoleID` 时 `card.ScrollIntoView({Align: style.Start})`。
- `internal/ui/m3_group_layout.go` **878 行 34638B** `31B0061FB851934CCB5D7CDD5370416CE87874A9499442441AC87AC7D63897A0`：`openRoles` 闭包（角色动态卡入口）调用 `OpenRoleEditor` 前设 `roleSigs.pendingScrollRole=roleID`；`renderM3GroupRoleDock` 增 `roleSigs *m3RoleTeamSignals` 参数（唯一调用点更新），角色按钮点击时设目标；仅「管理角色」不设目标。
- 新 `internal/ui/m3_role_scroll_test.go` **234 行 9586B** `7DC7ED55EB4DBC8BDEE9C0AC7454C32FBF52B8E27F0C3A244BDAC1E8D9E41063`：`round124RoleProjection` 在 p7UIProjection 上追加 7 个自定义角色（审计助手/安全审阅员/巡检/发布/文档/测试/体验检查，共 10 角色，目标末尾）；4 顶层：
  - `TestRound124RoleDockOpensEditorInView`（1584×1067 角色坞→uxcheck 编辑自动可见：标题/保存范围/保存修改/取消在 footer 上、Custom 只读工作区 scope、可直接取消零命令）；
  - `TestRound124RoleDockOpensEditorInView1024`（1024×768 同路径）；
  - `TestRound124RoleActivityOpensEditorInView`（1584×1067 角色动态卡片「管理角色 · 体验检查」入口）；
  - `TestRound124AutoScrollOnlyOnce`（自动定位后手动上滚离开顶部→真实改草稿名称「体验检查（已改）」使 `m3RoleTeamsSignature` 改变、触发编辑卡重建→标题不被拉回顶部且草稿保留新名称；旧双向滚动 helper 取消成功，零命令）。
- 未改 controller/`m3_role_team.go`/actions/workbench/engine/旧测试零改动；外部 `AGENTS.md` 始终 ` M` 未纳入。

**红绿验证：**
- `round124-validation.log` **2274B `9F3E902A099C1321869A4E16178F3154A24A57217E5B210013BDC595EA4FC192`**（M-1 加固测试后重跑；3 Go 指纹；wall131.67s，command_failures=0）：gofmt -l 3 无输出；build ./... exit0 4.66s；vet ./internal/ui exit0 3.96s；diffcheck exit0；新 `^TestRound124` PASS（4 顶层；ok0.550s，wall4.68s）；全量 `internal/ui` PASS ok65.949s（wall71.85s）；`cmd/coagents`+`cmd/coagents-cli` PASS ok1.511s/30.963s（wall45.94s）。未跑全仓/engine/workbench 全包/race/三端/真实 DSH。代码/二进制未变（renderer/group_layout 指纹同首轮；二进制仍 27909120B `3AE2F5F…`）。
- 红测：当前 HEAD `9e9006c` 旧渲染 + 最终测试探针（detached worktree）exit1 wall9.75s，**4 用例全 FAIL**——三个入口测试旧标题 rect Y=1100.24 在 footer 1030.42（1024 为 731.42）下，OneShot 也首屏不可见；`round124-red-test.log` 1967B `D3D7E6C7F15E98A48ECDD27A88BF24D7BC5C3DA5BE5E9182E73CD9388B2A24DA`、`round124-red-probe_test.go.txt` 234 行 9586B `7DC7ED55…`。新代码同测试全 PASS。
- 二进制：`coagents` 27909120B `3AE2F5F792262382D2F137437B1722225922069CB950BEE7EFCA46C76B292101`；恢复 launcher 后从最终源码重编 TEMP 复核同字节/同 sha（临时文件已删）。

**真实窗口验收（受控副本；未保存/未发送/未跑模型；证据 `round124-role-editor-scroll`）：**
- 最终构建经既有获批 CUA launcher（原 R98 target 27553280B `17F57343…`/config 备份→临时替换→结束恢复）在 `%TEMP%\round124-role-scroll-audit\{repo,engine-data}`（R123 审计副本副本，6 角色：3 内置覆盖 + custom audit/security/uxcheck，coder 3 成员）真实 Engine D1 窗口 1584×1067 启动。
- 群聊首屏 6 角色动态卡（含第二行「管理角色 · 体验检查」）与底部 6 角色坞按钮（第二行「体验检查（1 个成员）」）。
- 点底部角色坞「体验检查（1 个成员）」→角色面板/编辑自动滚到编辑卡顶部：树「编辑自定义角色」y=328、「保存范围」/只读「工作区级（workspace，仅当前工作区 .coagents/roles）（不可更改）」y=430、「保存修改」y=428、「取消」y=428；发送 y=1147；底部同名按钮 y=1192。截图 `round124-real-window-dock-auto-scroll-editor.png`：首屏直接见标题/只读 scope/保存/取消/字段，无须手动滚动。与 Round2 旧构建同场景（标题 y=1112、按钮 y=1212、首屏看不到表单）对照修复成立；顶部取消按钮关闭草稿，零命令/未改文件。
- 取消→顶栏「群聊」→角色动态卡「管理角色 · 体验检查」→同样自动滚到编辑卡：标题 y=328、scope/保存范围 y=430、保存修改/取消 y=428（发送 y=1147）；截图 `round124-real-window-activity-auto-scroll-editor.png`。仅打开/关闭查看，未保存修改/删除/创建/发送/模型运行；不宣称完整 `m3.real-window` 产品门。角色行按钮路径由代码+全量 UI 测试覆盖；真窗覆盖 D1 角色坞与角色动态两入口。
- 3 张 CUA 真窗 PNG + 红测/探针/validation/推重置追记/审计日志；完整观察/坐标/hash 见 `round124-real-window-audit.log`。关闭后无进程、launcher/config 恢复 R98、桌面锁清理；R123 审计副本与 R114 原件 hash 未变、`~/.coagents/roles` 不存在、workspaces.json 未变。
- **未修 backlog（如实）**：①已修本项（角色坞/角色动态/角色行快捷打开自动滚动）；②内置「编辑成员」vs 自定义「编辑角色」命名/信息架构仍不一致；③默认保存范围仍 user（Round123 仅首屏可见可切）；④engine 自动派发/审阅/终验固定内置 analyst/coder/reviewer，自定义角色仍不参与自动工作流（最大功能缺口，后续先设计能力语义→实现→真实验证）；⑤多 agent 真实模型运行未在默认 Engine/新 UI 重验（R77/R80/R98/R114 旧证据不变）；⑥Round122/Round123 O 项、按成员动态、用户化错误文案、“添加成员”仍在首屏下方等保留。

**审核/交付：**
- [x] 全新只读 `reviewer-r124`：**首轮通过（0C/0I/1M/3O；无阻塞 C/I）**。独立核对 8 文件范围/指纹/旧测试零改动/全量 UI+cmd/红测成立；独立探针：角色行三入口（自定义编辑、内置模板编辑、内置成员编辑）均自动滚到首屏可操作、零命令；1584/1024 几何良好、真实草稿编辑重绘不拉回、直接 controller 打开不滚、失败角色 Notice 且 pending 丢弃、切换角色重新滚到顶部；重建 binary 同 hash；实看 3 PNG/audit log/恢复/R123/R114；确认 backlog 与边界如实。
  - **M-1（测试/文档事实偏差，已修）**：早期 OneShot 仅 `bump()`（rev 更新），`m3RoleTeamsSignature` 未变、编辑卡不重绘，不能证明“草稿变化重渲染不拉回”；编辑卡真实重绘由 reviewer 独立探针验证实现正确，但旧测试抓不住“忘记清 pending”。**已把测试改为真实 `SetRoleDraftField("name", "体验检查（已改）")` 并断言 `m3RoleTeamsSignature` 改变后再 bump、标题不被拉回且草稿保留新名称；重跑 targeted/full/cmd/validation/red，更新指纹；代码/二进制未变。** 变异探针（仅删 `renderM3RoleEditor` 末尾一次性清空 `sigs.pendingScrollRole = ""`，保留无 RoleEdit 清空）：前三个首开用例仍 PASS、`AutoScrollOnlyOnce` FAIL（before Y=144.00708→moved 444.00708→after 144.00708 被拉回）→ `round124-mutation-probe.log` 1363B `46DE5FF3E54E1BA9EEE8AC7CC783732712CF090BB037F005AF032808757B5F3A`（TEMP 变异 worktree 已清理），证明加强测试可抓该回归。
  - **O 保留非阻塞**：O-1 已打开同一角色时再次点击角色坞按钮，pending 可能延迟到下一次真实草稿重绘才滚动（正常首开/切换/失败/取消无此问题；建议下轮“目标已打开时立即滚动或避免残留”）；O-2 真窗覆盖止于 1584×1067 角色坞与角色动态两入口，角色行三按钮/1024 由 Tester+独立探针覆盖（已如实声明）；O-3 `assertRound124EditorVisible` 仅验 Y 界限与“取消”可点（独立几何证明 X/视口均正常；OneShot 已补真实重绘断言；可选补 X/滚动区界限）。
- [x] 文档终稿回填：reviewer 首轮结论（0C/0I/1M/3O）、M-1 修正与重跑指纹、O-1..O-3、变异探针、最终 8 文件/backlog 已写入计划+design/HANDOFF/m3/spec；delta 复核见终稿。
- [x] 提交并尝试推送：**最终 8 文件**（3 Go：`internal/ui/m3_role_team_render.go`、`internal/ui/m3_group_layout.go`、新 `m3_role_scroll_test.go`；新计划 1；docs 4：HANDOFF/design/m3/spec；不含外部 `AGENTS.md`）。M-1 仅测试/文档/证据文字与重跑日志改动，生产代码/二进制未变；确切 staged/提交/push 见证据终稿。

**后续优先级（本 Goal 未完成）：**
1. 其余角色配置 UX（操作命名统一、默认范围、按成员动态、用户化错误）与新建表单首屏“添加成员”可达性等续打磨。
2. 自定义角色参与自动工作流的能力语义（设计/实现/真实验证，最大功能缺口）。
3. 默认 Engine/新 UI 下真实多 agent 协作验证（一角色多成员、并行/审阅/合并，真实 DSH）。
4. 既有残余按原路线；Goal 保持 active，不标 complete。
