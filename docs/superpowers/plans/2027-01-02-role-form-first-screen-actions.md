# Coagents — Round123：角色长表单首屏主操作条（Round2，UX 续打磨）

> **面向 AI 代理的工作者：** 本计划记录新 Goal 第 2 轮（角色配置 UX 续打磨）的实现、真实窗口验收、验证、审核与交付；步骤用复选框跟踪，未完成项列出，不冒充完成。

**Goal 背景（新 Goal `goal-b767ce73-dd50-48ee-8369-5716f25ed0c5`，active，Round 2/256；起点 HEAD `63d8fbc` 为 Round122 提交）：** 用户要求「改完之后，继续验证自定义角色功能、一个角色多个agent是否可以很好的工作，继续打磨多角色互相协作的功能，直至达到专业软件水平，特别是UI操作、用户体验这一块，还有很大优化空间」。本轮仍不宣称整项目标完成；旧 Goal rev28 complete 不重开。

**本轮范围与产出：** 承接 Round122 真实窗口审计的 UX 留项「新建/编辑角色长表单的动作与保存范围初始在首屏/底部固定坞之外」，把新建自定义角色、编辑自定义角色、编辑内置角色三类长表单的「保存范围 + 保存/取消」放到说明下方首屏（保存范围与主操作同处可见）；底部保留同动作按钮（新建/自定义底部另有添加成员）。成员短表单保持原布局。仅改 UI 渲染，不改后端/Engine/命令/草稿/角色格式/默认保存范围语义；真实窗口验收首屏可见、切工作区级、顶部创建成功、内置编辑顶部取消与自定义编辑顶部显示；另记录新发现的角色坞跳转未自动滚动问题作为后续 backlog。

**实现（1 tracked Go，UI 呈现）：**
- `internal/ui/m3_role_team_render.go`（777 行 32982B `EAC20F9F107488727BCC63E67828DF30E429F034C2659293DAC861067DB7A652`）：新增 `m3RoleEditorSaveLabel`、`m3RoleEditorLongForm`（Create/Custom/BuiltinTemplate）、`renderM3RoleScopeControl`、`renderM3RoleCommitButtons`、`renderM3RoleEditorTopActions`；长表单在说明下方调用顶部操作条，scope 同步上移至表单开头；底部重构为“添加成员（非内置模板）+ 成员短表单的保存范围 + 保存/取消”；自定义只读 scope 文案不变。按钮文案/回调顺序/信号回写保持；同动作在首屏与底部各出现一次（长表单内部，通用 `取消` 等页面仍可能有其它同名按钮）。
- 新 `internal/ui/m3_role_action_ux_test.go`（197 行 8125B `ECE7EAE7290024575D99A6BDE5D6812A3060C4C6B9070A6A368B49A3F54C0CDE`）：生产 D1 `renderM3GroupRoot` 真实控件树 Tester：`TestRound123RoleCreateTopActionsFirstScreen`（1584×1067 + 1024×768：首屏在 footer 上方、成员区前；首屏直接取消；首屏切工作区级；controller 填草稿（显式 localId=lead）后不滚动顶部创建→精确 9 字段 save-role-template、scope=workspace、member lead、角色/默认选项刷新；保留底部添加成员；留空→member1 由 Round122 测试及本轮真窗 uxcheck.member1 覆盖）与 `TestRound123BuiltinTemplateTopActionsFirstScreen`（首屏保存范围/保存修改/取消在只读高级字段前；首屏直接取消零命令）。
- 未改：`internal/ui/m3_role_team.go`、controller/actions、workbench、engine、roles、默认保存范围（仍用户级，但首屏可见可切）、按钮命名（内置“编辑成员” vs 自定义“编辑角色”仍未统一）；无新命令/字段/权限/模型调用。

**测试/红绿验证：**
- 新目标 `go test ./internal/ui -run '^TestRound123'` PASS（2 顶层/3 含子测；ok0.546s）；全量 `internal/ui` PASS ok34.785s（wall38.11s）；`cmd/coagents` + `cmd/coagents-cli` PASS ok2.163s/10.411s（wall16.99s）；gofmt -l 2 无输出、build ./... exit0、vet ./internal/ui exit0、diffcheck exit0；`round123-validation.log` 2156B `1972557EE35A341E1739A619E6F406D8246ED45B42F1E43E6EE29DB6C8D0DD8C`（wall70.51s，command_failures=0）。未跑全仓所有包/engine/workbench 全包/race/三端/真实 DSH。
- 红测：当前 HEAD `63d8fbc`（Round122）渲染 + 最终新测试作为行为探针，detached worktree；`round123-red-probe_test.go.txt` 8125B `ECE7EAE7…`；`round123-red-test.log` 1757B `ACE6AFA3EE52E4DF8D8960E7205DF09B79295C722C4FEDBD581BE52C37067AB0`：exit1 wall19.6s，3 用例均 FAIL（1584 旧顶部缺失：save/scope/add 同一底部行；1024 保存范围 y=904 在 footer y=731 下；内置模板 save y=759 在高级字段 y=541 之后）。

**真实窗口验收（受控副本；只写副本/不发送/未跑模型；证据 `round123-role-action-ux`）：**
- 环境：从最终源码构建 `coagents` 27907584B `E8B3D03213DE490B1CDD56E5516FD0610118D7CEBED3ED79965124E494F63721`，经既有获批 CUA launcher（原 R98 target/config 备份→临时替换→结束恢复）在 `%TEMP%\round123-role-action-audit\{repo,engine-data}`（R122 审计副本的副本，保留 coder 3 成员与 custom audit/security）真实 Engine D1 窗口（1584×1067）。
- 结果：群聊首屏角色动态出现 5 角色（含 audit/security，重启副本仍在）；角色面板 5 行。点新建自定义角色→说明下方首屏即见「保存范围 [用户级] [创建角色] [取消]」（y=515，底部发送 y=1147；底部同名按钮 y=1258）；首屏直接展开范围选「仅本工作区」→填充 `uxcheck / 体验检查 / Prompt`（成员留空）→点顶部「创建角色」成功：角色坞出现「体验检查（1 个成员）」，row「成员 1：uxcheck.member1 → dsh-native-8ac93cae」，副本 `.coagents/roles/uxcheck.toml` 322B `59DC4AFBF581259619CBDDE4F7D676D27A16E3B2C9FC391D335BF55BEF21D357`（工作区级、只读、own default、member1）；`~/.coagents/roles` 不存在（未写用户级）。点 analyst「编辑角色」→首屏见保存范围/保存修改/取消（y=617）在只读高级字段（y=909）之前；首屏取消无命令/无模板变化。点底部角色坞「体验检查」→编辑草稿打开但标题 y=1112/顶部按钮 y=1212 在视口下方，首屏看不到（新 backlog：角色坞快捷跳转未自动滚动到角色/编辑器）；手动滚 3 次后可见自定义编辑「保存范围 工作区级（不可更改）+ 保存修改/取消」顶部条，底部按钮与字段正常。
- 8 张 CUA 真窗 PNG（`round123-real-window-*.png`）+ `round123-uxcheck-workspace-role.toml` + 审计/红测/验证日志；完整见 `round123-real-window-audit.log`。关闭 Window.Close 后无进程；launcher/config 恢复 R98 原值 27553280B `17F57343…`、桌面锁清理；R122 审计副本、原 R114 临时/交付/证据未改（具体 hash 见 audit log）。
- **新发现未修 backlog（如实）**：①从底部角色坞点下方角色打开编辑草稿时，不自动滚动到该角色/编辑器，首屏可能看不到表单（本轮实测 custom `体验检查`）；后续需评估点击后滚动定位，不能只靠用户摸索。②Round122 未修项仍有效：内置「编辑成员」vs 自定义「编辑角色」命名/信息架构不一致；保存范围默认仍用户级（本轮只让首屏可见，未改默认）；默认 `owns` 文案等仍偏技术；engine 自动派发/审阅/终验固定内置 analyst/coder/reviewer，自定义角色仍不参与自动工作流（最大功能缺口，后续先设计能力语义→实现→真实验证）；多 agent 真实模型运行未在默认 Engine/新 UI 重验（R77/R80/R98/R114 旧证据不变）；成员自动 ID 失败后 live 草稿/错误引用等 Round122 O 项保留。
- 边界：真窗只做角色配置/首屏可见/创建/取消级验证，未发送、未跑模型/DSH、未合并/完成；不宣称完整 `m3.real-window` 产品门；未跑全仓/engine/workbench 全包/race/三端。

**审核/交付：**
- [x] 全新只读 `reviewer-r123`：**首轮通过（0C/0I/1M/4O；无阻塞 C/I）**。独立核对 7 文件范围/指纹/旧测试零改动/全量 UI+cmd/红测成立；独立探针：scope 从 user→workspace 再重渲染两次仍稳定为 workspace、顶部只显示仅本工作区；Custom 顶部「保存修改」→恰 1 条 10 字段 `update-role-template`（scope=workspace、member lead、enabled=true）；Builtin 顶部「保存修改」→恰 1 条 6 字段 `update-builtin-role-template`；成员短表单无顶部重复、底部按钮 x 顺序不变（添加成员→保存范围→保存成员→取消）；从最终源码重建 binary 同 27907584B `E8B3D032…`；实看 8 PNG/TOML/audit log/恢复/R122/R114；确认 backlog 与边界如实。
  - **M-1（文档事实偏差，已修）**：新测试是显式 `localId=lead` 后顶部创建，不是留空→member1；已把计划/design/HANDOFF/m3 的描述改为 `member lead`，并注明留空→member1 由 Round122 测试及本轮真窗 `uxcheck.member1` 覆盖；audit log 已澄清。**不重跑 Go 验证**（只改文档/audit 文字，代码/测试/验证日志及 hash 未变）。
  - **O 保留非阻塞**：O-1 同名按钮可访问性（1584 两组按钮同名且 focusable；1024 底部离屏按钮 bounds 0×0 仍 focusable；同文案/同动作是本轮设计，可选加位置化 accessible description/隐藏离屏重复项/重新评估底部重复必要性）；O-2 仓库新测试未覆盖 Custom 顶部条与 Builtin 顶部保存（独立探针已证正确）、footerY 断言偏宽松（实际执行了 Click 且 1024 底部同名按钮 0×0；可选补“首字段之前”几何断言与 Custom/Builtin 顶部保存用例）；O-3 1024 Custom 顶部条被视口/坞裁切与 backlog①同源，终止稿不得把三类长表单顶部有操作条说成所有入口/所有尺寸都首屏可达；O-4「添加成员」仍在首屏下方（保留、未称首屏可见，可列下轮 UX）。1584 红测旧底部按钮其实仍在发送按钮上方，其失败证明“未在成员区之前”；真首屏不可达由 1024 Create 与内置高级字段顺序证明，证据未把它误报为 1584 离屏。
- [x] 文档终稿回填：reviewer 结论（0C/0I/1M/4O）、M-1 修正、O 清单、最终 7 文件与 backlog 已写入计划 + design/HANDOFF/m3/spec；delta 复核见终稿。
- [x] 提交并尝试推送：**最终 7 文件**（2 Go：`internal/ui/m3_role_team_render.go` + 新 `m3_role_action_ux_test.go`；新计划 1；docs 4：HANDOFF/design/m3/spec；不含外部 `AGENTS.md`）。M-1 仅文档/audit 文字修正，代码/测试/validation/red 日志未变；确切 staged/提交/push 见证据终稿。

**后续优先级（本 Goal 未完成）：**
1. 角色坞/角色行打开编辑后的滚动定位与更多配置 UX（本轮新发现 + 命名统一、默认范围、按成员动态、用户化错误文案）。
2. 自定义角色参与自动工作流的能力语义（设计/实现/真实验证，最大功能缺口）。
3. 默认 Engine/新 UI 下真实多 agent 协作验证（一角色多成员、并行/审阅/合并，真实 DSH）。
4. 既有残余按原路线；Goal 保持 active，不标 complete。
