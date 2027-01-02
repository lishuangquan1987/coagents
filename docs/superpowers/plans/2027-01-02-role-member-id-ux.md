# Coagents — Round122：真实窗口审计自定义角色/多成员配置，并修复新增成员留空 localId 阻塞

> **面向 AI 代理的工作者：** 本计划记录本 Goal 第一轮（真实窗口 UX 审计 + 第一项修复）、验证、审核与交付；步骤用复选框（`- [ ]`）跟踪，未完成项列出，不冒充完成。

**Goal 背景（新 Goal `goal-b767ce73-dd50-48ee-8369-5716f25ed0c5`，active rev1，Round 1/256）：** 用户要求「改完之后，继续验证自定义角色功能、一个角色多个agent是否可以很好的工作，继续打磨多角色互相协作的功能，直至达到专业软件水平，特别是UI操作、用户体验这一块，还有很大优化空间」。本轮是长期目标的第一轮：不宣称整项目标完成；先做真实窗口配置流审计，修第一项高频阻塞，并把后续优先级写清。旧 Goal rev28 已 complete，不重开；本轮不改旧 Goal。

**本轮范围与产出：** 在受控的 R114 副本上经既有获批 CUA launcher 运行当前 HEAD 真实窗口，审计自定义角色创建、内置角色加成员、自定义角色可选性；记录 4 个 UX/功能发现；修复“新增成员/新建自定义角色时成员 localId 留空导致保存被后端报非法”的卡点（保存时自动生成唯一 `memberN` + 界面提示），并用真实窗口复测留空保存成功。不做模型运行/发送/合并/新 DSH；不宣称完整 `m3.real-window` 产品门。

**真实窗口审计（R114 副本；只写受控副本；证据 `round122-custom-role-ux`）：**
- 环境：`%TEMP%\round122-role-audit\{repo,engine-data}` 为 R114 临时副本（保留 `.coagents/roles` 三内置覆盖各 1 DSH 成员）；launcher 原 R98 target/config 备份后临时换成当前 HEAD 构建 `E6D5C311…`，经既有获批 launcher 启动（`-backend engine -dir 副本 -data-dir 副本 -scan=false`）；未发起新 DSH/模型任务。原 R114 临时文件/交付仓库/证据未改（审计结束 hash 复核）。
- 审计结论（截图/证据详见 `round122-real-window-audit.log` 12424B `CFFDAA19…`）：角色面板三内置各 1 成员；点 coder「编辑成员」→「添加成员」新增行 localId 为空、无留空说明；直接「保存成员」→ `workbench: 成员[1] 的 localId "" 非法…`（技术式错误，字段/操作区在底部固定坞后需滚动）。手填 `coder2` 后可保存成功（coder 2 成员）。新建自定义角色表单较长（高级字段与基础字段同屏；`创建角色` 初始在首屏外），成员 localId 也为空；留空点「创建角色」→ `成员[0] localId "" 非法…`，手填 `lead` 后创建成功，生成工作区级 `security.toml` 且 `安全审阅员（security）` 出现在默认角色下拉；confirm 自定义角色 CRUD/可选性成立。另记录未修项：自定义角色行只有「编辑角色/删除角色」而内置行有「编辑成员」，同一意图操作命名不一致；新建表单动作首屏可见性；保存范围默认用户级；engine 自动工作流仍固定 analyst/coder/reviewer，自定义角色尚不参与自动派发/审阅/终验（UI 已明示限制；需后续专项设计/实现/验证）。
- 修复前关闭：Window.Close 后无 coagents 进程；恢复 launcher target/config、清理审计桌面锁；只改临时副本（`security.toml` 308B、`coder.toml` 2284B 两成员）用于对照，原件未动。

**实现（本轮第一项修复）：**
- `internal/ui/m3_role_team.go` **872 行 36358B** `C4446D98E286322C198C531F88BDAC5D11FF9AAE48BDFD38810FEFA30D511D17`：新增 `roleMembersWithDefaultLocalIDs`（为 localId 为空/仅空白的成员生成唯一 `memberN`，从 1 起取最小可用、大小写不敏感避开已有 ID、保留非空输入、不修改入参、返回新切片）；`SaveRoleDraft` 在构造编码草稿时使用该函数（内置成员编辑、自定义角色创建/更新同一路径）。`AddRoleMember` 注释同步空 ID 保存时补全。未改后端校验/角色/工作流/数据格式/命令字段。
- `internal/ui/m3_role_team_render.go` **736 行 30937B** `2C3224FABAF7B4EE81C4E0655966106F24490CC0C234B1718792A669BAF8F7EF`：非内置模板的成员编辑区新增提示「成员 ID 可留空，保存时会自动生成（如 member1）；也可按需改成易读的短 ID。」（+1 行）。不改现有标签/按钮/实例/模型/保存范围行为。
- 新 `internal/ui/m3_role_member_id_auto_test.go` **175 行 7023B** `E8309E637B3FA5237B9E1A2A2E0C7F4A7ED24CEAB240628567A9225B5CA2B007`（3 顶层）：`TestRoleMembersWithDefaultLocalIDs`（nil/单空/跳过已有 member1/大小写冲突/其他已有取最小可用/多个空白/保留非空/不改入参 7 子测）；`TestM3BlankMemberIDsFilledWhenSaving`（内置 coder 加两个留空成员→保存命令 members 为 c1/member1/member2，成功清草稿）；`TestM3RoleCreateTesterBlankMemberIDsAutoFilled`（1584×1067 Tester：新建自定义角色填必填、添加成员均不填 ID，直接创建→save-role-template 成员 member1/member2、UI 出现新角色/自动 ID/RoleOptions；旧代码该路径会由真实后端拒绝）。

**测试/验证：**
- 红测（旧 HEAD `688d9a2` 代码 + `round122-red-probe_test.go.txt` 行为探针，detached worktree）：旧 controller 把留空成员原样发成 `localId:""`，期望自动 `member1` → FAIL exit1 wall14.95s；`round122-red-test.log` 927B `D6854E419A2FAAD41E2CD27652FDD5A5257285F4C20117DB077C3AA08F0274A7`。
- 最终绿测：`round122-validation.log` **3073B / `DFB2915A310168084A70D4F430B2B14B1A7B298AAA02362F87A2C2D01A55401F`**（3 Go 源/测试指纹；wall67.11s）：gofmt -l 3 无输出 exit0；build ./... exit0 6.61s；vet ./internal/ui exit0 3.9s；diffcheck exit0；新 3 顶层定向 PASS（ok0.440s，wall3.77s）；全量 `internal/ui` exit0（ok33.223s，wall37.85s）；`cmd/coagents` + `cmd/coagents-cli` 全量 exit0（ok1.413s/ok8.152s，wall14.58s）；未跑全仓/engine/workbench 全包/race/三端/真实 DSH。
- 真实窗口修复后复测（固定代码构建 `coagents` 27901952B `3DD5D7FEE2999580B9EC53CA5CD5303BFFE1C4889EC07193F7EEDF5DC56A1204`；同 launcher/副本）：coder 编辑区显示留空提示；添加第三成员保持空白直接保存成功 → `coder.member1`（coder 3 成员，副本 coder.toml 2341B `CF7A36C6…`，新增 member1）；新建自定义角色 `audit/审计助手` 选工作区级、成员 ID 留空直接创建成功 → `audit.member1`（副本 audit.toml 281B `2A356C08…`）；无 Notice/无错误。截图：`round122-fix-real-window-*-.png` 5 张（hash 见 audit log）。关闭窗口后进程退出、launcher/config 恢复、桌面锁清理、原 R114 临时/交付/证据未改；恢复后从最终源码重建到 TEMP 复核二进制仍为 27901952B `3DD5D7FE…`（构建可复现；临时重建文件已删）。
- 证据/文件：`round122-real-window-audit.log` 12424B `CFFDAA19…`；17 张 CUA 真窗 PNG + 4 个审计 TOML（前后对照）+ 红测/探针/validation；最终 8 文件（3 tracked Go + 新计划 + docs 4：HANDOFF/design/m3/spec；不含外部 `AGENTS.md`）。

**审核/交付：**
- [x] 全新只读 `reviewer-r122`：**通过（0C/0I/0M，3 项 O 不阻塞）**。独立核对 8 文件范围/指纹/旧测试零改动/全量 UI 与 cmd/红测成立；独立 overlay 探针 7 项全 PASS（混合边界/32 空行/已有 Member1/create/custom 更新/非法非空保留/失败保留重试/0 行与内置模板命令不变）；实看 17 PNG 截图与 4 TOML、恢复状态、R114 未变与文档一致；确认未修项/backlog 如实且未过度声称。**O-1** 失败时 live 草稿仍留空、后续后端错误可能引用尚未显示的 `member1`（可选回填/映射行号；当前与“保存时自动生成”文案一致）；**O-2** 可把 custom 更新留空/冲突、失败保留重试、非法非空保留固化进仓库测试（独立探针已验）；**O-3** `add-third-blank` 截图 `#3 localId` 输入框被底部坞遮挡（audit log 已说明需滚动，空值由成功截图/TOML 佐证）。均保留非阻塞，不要求代码修改。
- [x] 文档终稿回填：reviewer 通过/O 清单/最终 8 文件/后续 backlog 已写入本计划与 design/HANDOFF/m3/spec；delta 仅复核回填与最终提交。
- [x] 提交并尝试推送：**最终 8 文件**（3 tracked Go：`internal/ui/m3_role_team.go`、`internal/ui/m3_role_team_render.go`、新 `m3_role_member_id_auto_test.go`；新计划 1；docs 4：HANDOFF/design/m3/spec；不含外部 `AGENTS.md`）。delta 复核通过 0C/0I/0M/3O（仅回填文档，代码/证据哈希未变；重建 27901952B `3DD5D7FE…` 独立复现一致）；确切 staged/提交/push 结果见本轮证据终稿。

**后续优先级（本 Goal 尚未完成；下轮起）：**
1. **自定义角色参与多角色工作流（功能大缺口，需先设计）**：当前 engine 自动派发/审阅/终验固定内置 `analyst/coder/reviewer` ID（`autoPlanCoderIDs`/`autoPlanReviewerIDs`/终验检查），自定义角色仅能作为默认只读等受限使用；需定义安全的角色能力/参与语义、实现并真实验证，不能只靠 UI 宣称。
2. **一个角色多个 agent 的真实协作验证**：用真实 DSH 跑 2 coder/多 reviewer 等（既有 R77/R98/R114 证据可复用，但需在默认 Engine/新 UI 下复验并补多成员并发/合并/验收证据）。
3. **角色配置 UX 续打磨**：新建/编辑角色动作按钮首屏可见或粘性操作区；统一内置「编辑成员」与自定义「编辑角色」的操作命名/信息架构；保存范围默认/解释；成员卡片化与 ID 自动生成后的可见反馈；角色动态按成员展示；错误文案用户化。
4. 旧有残余：选择器两份实现、旧布局/旧测试等按既定路线处理；不在本轮范围。

**边界（如实）：** 本轮只修留空成员 ID 保存阻塞，不修创建表单首屏布局、操作命名、自定义角色工作流参与；未重新跑真实多 agent/DSH 任务；只做真实窗口配置/保存级验证（未发送/合并/完成）；未跑全仓库/engine/workbench 全包/race/三端；`m3.real-window` 完整门、`m1 real-*` 仍 BLOCKED；新 Goal active，不标 complete；旧 Goal rev28 complete 不变。