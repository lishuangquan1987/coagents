# Coagents — Round128：1024×768 新建角色「添加成员」被角色坞遮挡修复（新 Goal Round7；关闭 Round127 O1）

**Goal 背景：** 新 Goal `goal-b767…` active，Round 7/256；起点 HEAD=origin `36dd747`（Round7 起始补推 Round127 成功：首试 6.33s，84b2391→36dd747，0/0；追记 `round127-push-retry-round7.txt` 504B `9583B315…`；Round127 终稿“8 次失败/本地领先 1/未推送”为当时事实）。本轮选做 Round127 审核 O1：1024×768 新建自定义角色时「添加成员」被底部角色坞压住/直接 Click 失败。

**实现（最终 v2；1 Go 修改 + 1 新测试）：**
- `internal/ui/m3_role_team_render.go` **37051B 840 行** `BEB59593A3B82A074C72B31F2D0563860C8B9D29ECFBFE35A45A4FEBEB62C78B`：
  - **v2（reviewer Blocker 修复）**：长表单（Create/Custom）的「添加成员」不再放在下方成员标题行，而是紧贴首屏顶部主操作条下方单独一行（按钮仍调 `actions.AddRoleMember`，附提示“先添加成员，再逐行配置 localId/实例/模型…”）。因此底部角色坞即使因 4+/10 角色换行变高也不会遮挡该入口；长表单成员标题行不再显示 Add（无重复按钮）；短表单内置成员编辑器仍保留成员区标题行 Add；BuiltinTemplate 仍不显示成员/Add/移除；底部仍只保留保存范围（短）/保存取消（长顶部条原样）。Create/Custom Prompt 保持 3 行（比原 4 行紧凑；仍可滚动输入/完整保存；BuiltinTemplate 4 行不变）；其余成员 helper/回调/文案/权限/后端/命令/草稿语义不变；旧测试零改动。
- 新 `internal/ui/m3_role_member_add_narrow_test.go` **2364B 58 行** `FC1D020B8175ABA7DA49F9C4455B3F499F5E0F1FC29CB92AD30BEED33F5A9D28`：`TestRound128RoleMemberAdd1024CreateClickable`：1024×768、`round124RoleProjection()`（10 角色，底部角色坞换行变高）、round123OpenRolesPanel→新建自定义角色；断言 Add 首屏完整位于「管理角色」/发送区上方且 `tt.Click("添加成员")` 成功、草稿 1→2 行、零命令。旧测试零改动。

**红绿（最终 v2）：**
- 红测：旧 HEAD `36dd747` 代码 + 最终 10 角色 1024 测试 overlay（detached worktree 已清理）exit1（见 `round128-red-test.log` 745B `6422BCE680361F1691916E1F3D9529292C29083A7DB32DEB44D48E02F5740709`）；reviewer 首轮已独立验证旧码 Add Y=596.90753 底 614.065 > 管理角色 605.9871；4+/10 角色坞换行后更严重。
- `round128-validation.log` **4509B** `E9E6D5FF925C8D648D7BBAFD1B66182214558348FC0483EE9516790BB0E704F9`（v2，wall61.5s）：gofmt -l 两文件空 exit0；build ./... exit0 6.13s；vet ./internal/ui exit0 1.79s；diffcheck exit0；Round128 targeted PASS ok0.309s（wall3.21s）；Round127 回归 3 子测 PASS ok0.493s；Round126 回归 PASS ok0.335s；Round124 回归 4 PASS ok0.400s；全量 internal/ui PASS ok23.221s（wall25.66s）；cmd/coagents PASS ok1.291s（wall5.19s）；cmd/coagents-cli PASS ok6.509s（wall9.83s）。未跑全仓/engine/workbench 全包/race/三端；**本轮无真窗 CUA，仅 Tester offscreen**（不宣称真窗验证）。

**审核过程（reviewer-r128）：** 首轮**不通过（1 Blocker，无 major）**：v1（仅 Prompt 4→3 行）在 3 角色夹具下 1024 新建 Add Y=576.478–593.636<坞顶≈601.99、Click 通，但**创建一个自定义角色后（4 模板）或 round124 投影 4~10 角色时，底部角色坞换行为两行，Add 仍被盖住、Click 失败、成员仍 1**；测试以「管理角色」Y 当坞顶在换行时会漏，应取坞内最小 Y 并补“创建 1 个角色后重开”。Minor/Obs：Notice 出现时 3 角色也会使成员标题行 Add 失效（既有，可选）；1584 非像素不变（Prompt 面积变小，无测试回归）；3 行 Prompt 可用、草稿/保存一致；Custom 1024、Builtin 成员可点。**v2 修复**：长表单 Add 移到顶部主操作条下方（不依赖下方内容/坞高度），长表单成员标题行不重复，短表单保留标题行 Add；测试改 10 角色投影、1024；结果见上。**Delta 复核结论见 summary/observation 终稿**（若 delta 仍有限定将如实记录，不冒充通过）。

**未修 backlog/边界（如实）：** ①自定义角色仍不参与 engine 自动派发/审阅/终验（最大功能缺口）；Round125 一角色多 coder 写包仍顺序执行（gap 6.478s，根因未查/调度未改），reviewer 真并发但均在编码后启动；默认 Engine/新 UI 真实多成员协作未重验。②角色 UX：O2 测试加严、O3 文案、命名/默认范围/按成员动态/用户化错误、重击 dirty 提示/仅滚不重开；Notice 极长时顶部 Add 是否仍首屏未专门验证；1024 编辑自定义/内置与其它窄尺寸未全面重测；③顶层 CLI 帮助陈旧文案、交付 m-1/minor-N1 不在本轮；④真窗仅此前 R124/126/127；本轮仅 Tester offscreen；未跑完整产品门；外部 `AGENTS.md` 未 stage/commit；Goal active 不标 complete。

**审核与交付：** 文档落 plan、design §140、HANDOFF §15.121、m3 Round128、spec §16；提交 7 文件（1 Go 修改 + 1 新测试 + 5 docs），结果见证据 summary/observation/commit/push/final-git 终稿。后续优先：自定义角色自动工作流能力语义 → 多 coder 写包并行调度/真窗真实多成员协作 → 角色 UX 续修（O2/O3/命名/默认范围/按成员动态/错误文案等）。