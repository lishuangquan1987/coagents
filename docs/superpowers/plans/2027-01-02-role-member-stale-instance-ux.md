# Coagents — Round134：角色成员「陈旧实例值」在编辑器内可见并给出真实状态提示（新 Goal Round13，角色配置 UX 打磨）

**Goal 背景：** 新 Goal `goal-b767ce73-dd50-48ee-8369-5716f25ed0c5` active，Round 13/256。起点 HEAD=`5a8d234`（Round133 本地提交，9 文件；origin 仍 `5c0ee71`，ahead/behind 1/0；上一轮推送 9 次网络失败，本轮起始补推第 10 次仍 exit128 失败，先如实记录）。工作树仅外部 ` M AGENTS.md` 未纳入；无 coagents 进程。Goal 范围包括打磨角色配置/多角色协作 UI 操作与用户体验。

**问题（Round122 真窗 backlog「用户化错误/成员配置」中的一项具体缺口）：** `renderM3RoleMembers` 只用 `m3RoleInstanceOptions`（仅 `Status=available`）当每行实例下拉选项。若已有成员引用的实例当前不可用（pending-driver/broken 等）或未登记（换机/实例被移除等），当前值不在选项里：有其它 available 实例时下拉显示空白/占位，用户看不到该成员实际绑定哪个实例，保存才撞后端原始错误；没有任何 available 实例时该行只显示「无可用实例」，也不展示成员当前实例。模型下拉已有「当前值」保留口径（`m3RoleModelOptions`），实例下拉缺失，二者不一致。

**实现（1 生产 Go 修改 + 1 新测试 + 5 docs；旧测试零改动；仅 UI 呈现/只读派生，不改投影/命令/后端/权限/草稿保存判断/后端校验）：**
- `internal/ui/m3_role_team_render.go` **43202B 944 行** `03B7F9E84C4C5B3CEEEA68F66C97AA97EA9F58185C1DE17BD323E1636E97EE70`：
  - 新 `m3RoleMemberInstanceOptions(instances, current)`：先取 `m3RoleInstanceOptions(instances)`（available 列表、Label、顺序全不变）；current 空或已可用→原样返回；current 不在可用列表→末尾追加 `current（当前值 · status：reason）`（已登记不可用取真实 `inst.Status` 与 trim 非空 `StatusReason`；未登记用「未登记」），Value=current。不静默改值；是否可保存仍由后端同源预检裁决。
  - 新 `m3RoleMemberInstanceIssue(instances, agentID)`：agent 空或 available→""；未登记→「未在本机登记」；已登记不可用→「不可用（status：reason）」。
  - `renderM3RoleMembers`：逐行 `baseRowInstItems := m3RoleMemberInstanceOptions(v.DiscoveryInstances, member.AgentID)`；Create/Custom 仍给每项（含 fallback）加 `成员N · ` 前缀，模型下拉/移除/回调不变。0 available 时仍不渲染 Select（保留既有「无可用实例」与 `m3RoleUnavailableInstancesText` 总说明），但逐行提示仍显示真实当前实例。Select 仍仅在 `len(instItems)>0` 时渲染并绑定含 fallback 的 rowInstItems，选中/closed 标签可见当前值。
  - 行下若 issue 非空渲染警告：`#N localID：当前实例 <agent> <issue>；保存前请改选可用实例。`（localID 空白则只 `#N`）。实例可用或 agent 空不显示警告。
- 新 `internal/ui/m3_role_stale_instance_ux_test.go` **7695B 174 行** `7D54D91806705D5988B19C576CCDFBB983922D69E0CBB927C5DC291AC95A74D3`（不引用新 helper；旧 HEAD 可编译叠测）：
  - `TestRound134StaleMemberInstanceVisibleInCustomEditor`：production `renderM3GroupRoot` 1584×1067 Tester，从角色坞「安全审阅（2 个成员）」打开自定义 security（lead→dsh-broken/broken：入口损坏；audit→ghost 未登记）；断言不静默改值/零命令、两条精确行下警告、closed Select 显示 `成员1 · dsh-broken（当前值 · broken：入口损坏）`、不把不可用实例显示成可用标签 `dsh-broken（DSH Broken）`；展开仍列 available（成员1 · dsh-a/dsh-b），选 dsh-a 后草稿只改 member0、member1 仍 ghost，第 1 行警告与 fallback 标记消失并显示已选 `成员1 · dsh-a（DSH A）`、第 2 行警告仍在、零命令。
  - `TestRound134StaleMemberInstanceVisibleInBuiltinShortForm`：内置 analyst 成员 dsh-pending（pending-driver：等待校准）；内置成员短表单同样显示精确警告与 `dsh-pending（当前值 · pending-driver：等待校准）`，展开仍列 dsh-a；零命令。
  - `TestRound134AvailableMemberInstanceHasNoStaleMarker`：默认 security dsh-a/dsh-b 均可用，不出现「当前实例」「（当前值 · 」「保存前请改选可用实例」；零命令（旧码也应 PASS 的回归护栏）。
- 文档：新本计划、`docs/design.md` §146、`docs/superpowers/HANDOFF.md` §15.127、`docs/acceptance/m3.md` Round134、`docs/superpowers/specs/2027-01-01-dark-agent-operations-console-design.md` §22。不改旧代码/旧测试/后端/CLI。

**红绿：**
- 红：旧 HEAD `5a8d234` detached worktree + 新测 overlay（不引用新 helper，可编译；worktree 已清理）exit1：`TestRound134StaleMemberInstanceVisibleInCustomEditor` FAIL（旧界面无警告/当前值选项）、`TestRound134StaleMemberInstanceVisibleInBuiltinShortForm` FAIL、`TestRound134AvailableMemberInstanceHasNoStaleMarker` PASS（旧码也可用的护栏）。`round134-red-test.log` 6758B `1CFBD0F82530DE65A4F482C2EB26E6919AF80F79A67CF070C5938B325FE8C580`（最终加强断言后版本）。
- 绿：`round134-validation.log` 14503B `B27907E9A4F927CA68FC078142935C1BEF35C602FEFF242617CDBDBCF67103B8`（wall123.23s）：gofmt -l 2 文件空；build ./... 6.57s；vet ./internal/ui 5.64s；diffcheck 0；Round134 targeted PASS ok1.388s（3 项，wall6.25s）；Round133 PASS ok0.541s；Round132 ok0.487s；Round131 ok0.439s；Round130 ok0.532s；Round129 ok0.426s；Round128 ok0.357s；Round127 ok0.466s；Round126 ok0.562s；Round124 4 PASS ok0.745s；GroupLayout 12 项 PASS ok0.873s；MEMBER_ID_UX+Round127 PASS ok0.709s；P49/P50 PASS ok0.590s；全量 internal/ui PASS ok30.923s（wall34.42s）；cmd/coagents PASS ok0.410s（wall3.6s）；cmd/coagents-cli PASS ok4.283s（wall6.8s）。主控首轮全量 UI（断言加强前）另 PASS ok46.209s。本轮仅 Tester offscreen，无真窗尝试/验收。

**独立审核（reviewer-r134）：通过；无 blocker / major；无必须修项。**
- 独立复跑 Round134 targeted 3/3 PASS（0.462s，`-count=5` PASS）；全量 internal/ui PASS 80.869s；vet/gofmt/diff --check 干净；旧 HEAD overlay 可编译，前两条按预期 FAIL（旧下拉为“选择可用实例”占位）、护栏 PASS；临时探针/目录已清理，仓库未改。
- 核对：helper 对空/available 原样返回；陈旧项仅末尾追加，Label/TrimSpace/未登记/issue 准确；0 available 探针确认逐行警告仍显示、不渲染 Select、聚合状态正确；Create/Custom 前缀、内置短表单、旧 Label/顺序/旧测试未动；仅改草稿零命令；`m3RoleTeamsSignature` 含 `DiscoveryInstances` 可随状态刷新；未越界到后端/保存语义。
- 可选 Minor：①新测 L58–60 原为死断言（复合条件后半已被前循环保证）且未确认改选后 fallback 消失——**已修**（仅测试断言加强：直接负断言不可用实例不得显示成可用标签；新增改选后 fallback 标记消失、已选可用实例标签显示断言）；Delta 复核通过，无新 blocker/major，生产 diff 未变。②漏测 0 available+陈旧成员（独立探针已核实）、Create 0 available 空 agent、空 reason、空白 localID（靠代码审阅），保留可选。其他 Obs：fallback 不禁用可接受（MyGo 同值点击无 OnChange；仅当前值存在，改选可用即消失，与模型/默认口径一致）；重复 ID/Status 空异常投影；文案与旧默认 agent 当前值格式略异；docs 已回填。
- 加强后的测试指纹 7695B 174 行 `7D54D918…`；最终 red/validation 已按最终测试重生成（见上）。

**边界/未修 backlog（如实，不冒充已解）：**
- 本项只让陈旧/未登记实例在当前值下拉与行下提示中可见、可改选；**不改变后端校验、不把不可用/未登记实例伪装成可保存**，仍由后端拒绝（错误仍可能为技术式文案）；0 available 时仍不渲染 Select（只显示聚合「无可用实例」原因 + 每行当前实例警告），不能在编辑器里直接改选（需先到设置扫描/校准）。
- fallback 选项可重新点选但同值不触发 OnChange/Dirty/命令（口径同模型）；空 reason、Status 空、重复实例 ID 等异常投影未专项处理；Create 时 0 available 空 agent、空白 localID 的警告组合未补测；0 available 场景仅独立探针核对，未固化仓库测试。
- 长期 backlog 保持：角色 UX 其它项（命名/默认范围/按成员动态更多交互/更广义用户化错误文案/O2 测试加严/角色动态折叠限行等）、自动工作流/自定义角色参与/一角色多 coder 写包并行/真窗真实多成员协作、CLI 陈旧文案/交付 minor；本轮无真窗/1024 新建真窗/其它窄尺寸专项真窗，上轮 CUA 锁未重试；未跑全仓/engine/workbench 全包/race/三端/完整产品门；外部 `AGENTS.md` 未纳入；Goal active 不 complete。

**提交/交付：** 见证据目录 summary/observation/commit/final-git/push 日志终稿（Round134 提交 `0a9cce0` push attempt2 成功，`5c0ee71..0a9cce0`，HEAD=origin 0/0；Round133 `5a8d234` 随同送达（追记 `../round133-role-activity-guard-hints/round133-push-delivered-r13.txt`；Round134 证据见 Round134 目录 `round134-push-status.txt`/`round134-final-git-log.txt`）。