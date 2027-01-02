# Coagents — Round127：角色成员区前置 + 「添加成员」首屏可达（新 Goal Round6，角色配置 UX 续修）

> **面向 AI 代理的工作者：** 本计划记录新 Goal 第 6 轮（角色配置 UX：成员区从高级字段之后/表单底部前置到成员标题行与高级字段之前，首屏可达「添加成员」）、红绿测试、真窗验收、独立审核与交付；未完成项如实列出，不冒充整项目标完成。

**Goal 背景（新 Goal `goal-b767ce73-dd50-48ee-8369-5716f25ed0c5`，active，Round 6/256）：** 用户要求继续验证自定义角色/一角色多 agent、打磨多角色协作与专业 UI/UX。旧 Goal rev28 complete 不重开。Round4 完成真实多成员 E2E；Round5（Round126）修复同一已打开角色重击角色坞即时回滚顶部。本轮起点 HEAD=origin `84b239168dcf50090e7b5ec6bacb7e0346846bb2`（Round126）。本轮选做长期角色 UX backlog：「添加成员」埋在高级字段/成员列表底部、自定义角色先高级字段后成员，用户配置多成员不顺手。只改 UI 呈现顺序与入口；不改 controller/命令/草稿/后端/Engine/权限/文案语义；旧测试零改动。

**实现（1 tracked Go 修改 + 1 新测试）：**
- `internal/ui/m3_role_team_render.go` **36064B 826 行** `17658BC4F39C760687B7BDBF85C97A4CA6F82AE375B3B3C87C9E89FC61045250`：抽取共享 `renderM3RoleMembers(v, edit, actions, sigs, instItems)`：成员区标题行「成员（N）」+ 简短提示 + 右侧「添加成员」按钮（仍调 `actions.AddRoleMember`），以及空成员警告、无实例警告、localId 自动生成提示/占位、逐成员 localId/实例/模型/移除（仍走既有 SetRoleMemberField/RemoveRoleMember 回调）。新建/编辑自定义角色表单在启用控制之后先渲染成员区，再渲染高级字段（输出 Schema/审批策略/owns）；内置角色成员短表单在说明之后渲染成员区；BuiltinTemplate 仍不显示成员区/添加成员/移除。底部行只保留保存范围（短表单）与保存/取消（长表单顶部条原样），不再重复「添加成员」。行内序号/选项标签/禁用移除逻辑不变；未改既有文案/字段语义/后端。
- 新 `internal/ui/m3_role_member_add_test.go` **5328B 127 行** `396D9F2EDB49E80810C9D7B92D124A8916B3E6549BA29A95230E7A7CBA34CD89`：`TestRound127RoleMemberAddVisibleFirstScreen`（1584×1067）三子测：编辑自定义 `uxcheck`（预置 4 个成员）、新建自定义角色、编辑内置 `coder` 成员。断言：标题首屏在发送 footer 上；「添加成员」首屏完整位于发送 footer 上方；custom/create 还断言保存范围在添加成员之前、添加成员在「输出 Schema」之前（成员区早于高级字段）；首屏直接 `tt.Click("添加成员")` 后草稿多一行（localId 留空待保存自动生成）且零命令。旧测试零改动；外部 `AGENTS.md` 未纳入。

**红绿验证：**
- 红测（旧 HEAD `84b2391` 代码 + 最终测试 overlay，detached TEMP worktree 已清理）：`round127-red-test.log` **9778B** `4CF12AC18D6B5E37F8A5873F0BA599CF0EEDC891E0547E8316B501054C9A70DB`；exit1，三子测中 2 FAIL、1 PASS：
  - `edit-custom-role`（4 成员）：旧布局「添加成员」在高级字段+4 成员行+底部之后，Add Y=1060.1309 > 发送 footer Y=1030.4211，**首屏不可达**；
  - `create-custom-role`：旧布局 Add Y=874.34247（仍在 footer 上）但「输出 Schema」在 Y=574.84204 之前，成员区排在高级字段之后（新布局要求先成员后高级字段）；
  - `edit-builtin-member-editor`：旧代码 Add 本就首屏可达（PASS）；新代码同样 PASS；本轮同时把它统一到成员区标题行并保留首屏可达。
- 绿测 `round127-validation.log` **4424B** `C364CE75DE94310786CBD29D414B8C6F25EAB337290C7CFBF79A9FCB67624FFC`（wall172.11s）：gofmt -l 两文件空 exit0；`go build -buildvcs=false ./...` exit0 12.45s；`go vet ./internal/ui` exit0 5.41s；`git diff --check HEAD` exit0；Round127 targeted PASS（ok1.710s，wall16.22s，3 子测）；Round126 回归 PASS（ok0.569s）；Round124 回归 4 PASS（ok1.034s）；全量 `internal/ui` PASS ok57.032s（wall64.79s）；`cmd/coagents` PASS ok2.265s（wall14.18s）；`cmd/coagents-cli` PASS ok33.284s（wall45.27s）。未跑全仓/engine/workbench 全包/race/三端。

**独立审核（reviewer-r127，首次结论通过）：**
- **总体通过，0 blocker / 0 major，无必须修项**。代码核对：helper 只在 Create/Custom/Builtin-member 调用；BuiltinTemplate 不调用、仍不显示成员区/添加；helper 保留标题/空成员警告/无实例警告/localId/实例/模型/移除回调；底部只留保存范围+保存/取消不再重复添加；R123「scope/save 在 Add 之前」仍成立；P49 owns 焦点和下拉、R124/R126 滚动回归均通过。
- 独立复跑：核对两源指纹与 validation 一致；gofmt/diffcheck/vet 通过；Round127 targeted PASS；Round123/124/126/127、P46–P51 相关测试及全量 `internal/ui` PASS（92.4s）；核对 red log 与 HEAD 旧代码一致（旧代码红测未独立重跑，但日志/旧代码核对成立）。
- 可选（非阻断，已记录）：**O1** 1024×768 新建表单「添加成员」Y=596.9 被底部角色坞（管理角色 Y=606.8）遮挡、直接 Click 失败；Custom Y=503.0、Builtin Y=210.0 可直接点击——本轮首屏承诺**限定 1584×1067**，1024 新建表单留后续（不宣称所有尺寸首屏可达）。**O2** 测试可加严：未断言 Add 位于「成员（N）」/首行 localId 之前、仅 1 个添加成员、点击后标题计数更新/新行可见（reviewer 探针确认实际行为正确：1584 三类表单及 4 成员内置角色 Add 均在首行之前、计数 1；点击后标题更新、新行出现、零命令）。**O3** 标题行新提示与下方“成员 ID 可留空…”说明略重复，可选精简。

**真实窗口验收（受控审计副本；未保存/未发送/未跑模型/未合并；证据 `round127-role-member-add-firstscreen`）：**
- 最终审计构建 `%TEMP%\round127-coagents.exe` **27916800B** `8D2996766058082BB63C0A9B0A71EC2574577F1D24A6D134EE87D3C6E2884C4F`（`go build -buildvcs=false ./cmd/coagents` exit0 16.82s）。审计副本 `%TEMP%\round127-role-member-add-audit\{repo,engine-data}` 为 R126 审计副本副本（6 角色：coder 3 成员，其余各 1；repo clean/main）；备份 R98 launcher target/config 后临时替换；经既有获批 launcher `%TEMP%\coagents-r94-engine.exe` 打开真实 Engine D1 窗口 1584×1067。CUA 全树读取遇 NATIVE_TIMEOUT，改用 getScreenshot + window.click（截图坐标）并每次行动后截图确认；关闭用根节点 Window.Close（dispatched true）成功。
- 初始群聊 `round127-real-window-chat-start.png` 135549B `C0474F11…`：当前工作区 round127-role-member-add-audit\repo，角色动态 6 卡（代码编写者 3 个成员），底部角色坞；发送 footer 可见。
- 点击角色坞「代码编写者（3 个成员）」开**编辑成员 · 代码编写者（coder）**：首屏直接见 **成员（3）** 标题行与右侧 **添加成员**（无滚动），三行成员 dsh/coder2/member1（localId/实例 dsh-native-8ac93cae/模型/移除）全部可见，底部保存范围/保存成员/取消仍在 footer 上；`round127-real-window-coder-members-header.png` 171883B `AD0532F4…`。
- 点击角色坞「体验检查（1 个成员）」开**编辑自定义角色**：首屏见标题、顶部保存范围/保存修改/取消、角色 ID/名称、Prompt、Sandbox、启用状态，紧接着 **成员（1）** 标题行 + **添加成员** + member1 行；高级字段（输出 Schema/审批策略/owns）不再挡在成员区前（位于成员区之后/下方，首屏未显示）；对比 R124 同角色未重排首屏显示到 Schema/approval/owns 且成员区不可见；`round127-real-window-custom-members-before-advanced.png` 160033B `E2BD8025…`。
- 未点击添加/保存/移除/取消（只打开两个编辑器截图），未改字段/未发送/未跑模型/未合并；关闭后无 coagents 进程。恢复：launcher target 恢复 R98 `%TEMP%\coagents-r94.exe` 27553280B `17F57343…`、config 恢复 R98；审计 `.engine.lock`（pid 30560）清理；default lock 不存在；审计 repo `## main` clean；审计/原 R126 副本 6 角色 TOML hash 全未改；无进程；未写 `~/.coagents/roles`、未改 R114/R124/R126 原件或证据。3 张真窗 PNG + `round127-real-window-audit.log` + `round127-real-window-meta.txt` 归档。

**未修 backlog / 边界（如实）：**
1. 自定义角色仍不参与 engine 自动派发/审阅/终验（最大功能缺口；Round125 仅验证内置 coder/reviewer 多成员）；一角色多 coder 写包仍顺序执行（gap 6.478s，根因未查/调度未改），reviewer 真并发但均在全部编码后启动；默认 Engine 新 UI 真实多成员协作未重验。
2. 角色配置 UX 仍有：操作命名统一、默认保存范围偏好、按成员动态、用户化错误文案、各尺寸/窄窗首屏（**O1**：1024×768 新建表单 Add 被底部角色坞遮挡，Custom/Builtin 可点；本轮 1584 保证，不宣称 1024 新建首屏可达）、**O2** 测试可加严（Add 在首行之前/唯一/点击后标题计数更新）、**O3** 标题行提示与下方说明略重复；重复点击同一已打开角色仍调用既有 OpenRoleEditor 重置未保存草稿（既有行为，dirty 提示/不重开为后续产品决策）。
3. 顶层 `coagents-cli -help` 陈旧帮助文案（Round125 观察）、交付包 minor m-1/minor-N1（wordstats/jsontool README 与 stdout 写失败承诺）不在本轮范围；Round125/126 已记录不改写交付。
4. 本轮真窗仅打开两个编辑器截图/关闭；未点添加/保存/移除/取消，未创建/删除/发送/跑模型；不宣称完整 `m3.real-window` 产品门；未跑全仓/engine 与 workbench 全包/race/三端；外部 `AGENTS.md` 始终未 stage/commit；Goal active，不标 complete。

**审核与交付：**
- [x] `reviewer-r127` 审核通过（0 blocker/0 major，无必须修项）；可选 O1/O2/O3 已记录，不阻断。
- [x] 文档回填：plan `2027-01-02-role-member-add-firstscreen.md`、design §139、HANDOFF §15.120、m3 Round127、spec §15；真窗图/审计/摘要。
- [x] 提交并尝试推送：最终 **7 文件**（1 Go 修改 `m3_role_team_render.go` + 新测试 `m3_role_member_add_test.go` + 5 docs；不含 `AGENTS.md`）；确切 staged/提交/push/HEAD/证据计数见本轮证据目录 summary/observation 与终稿。

**后续优先级（本 Goal 未完成）：**
1. 自定义角色参与自动工作流能力语义（设计/实现/真实 DSH 验证，最大功能缺口）。
2. 多 coder 写包并行调度根因与可行方案；默认 Engine/新 UI 真窗真实多成员/多角色协作。
3. 角色 UX 续修（命名/默认范围/按成员动态/用户化错误/O1 1024 首屏/O2 测试加严/O3 文案/重击 dirty 提示等）；顶层 CLI 帮助陈旧文案核对修正；交付包 minor。
4. 既有残余；Goal 保持 active，不标 complete。