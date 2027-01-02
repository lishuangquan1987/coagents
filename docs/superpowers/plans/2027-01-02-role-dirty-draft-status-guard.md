# Coagents — Round129：角色未保存草稿保护 + 持久「草稿状态」提示（新 Goal Round8，角色配置 UX 续修）

**Goal 背景：** 新 Goal `goal-b767ce73-dd50-48ee-8369-5716f25ed0c5` active，Round 8/256。起点 HEAD=`8c991fe`（Round128 本地提交；Round7 起始曾补推 Round127 成功，origin=`36dd747`）；Round8 起始重试 Round128 push 3 次仍网络失败（TLS unexpected eof / port 443 超时），本地 ahead 1，Round128 仍待推送（见 `round128-.../round128-push-retry-round8.txt`）。Round124/126/127/128 已陆续修角色编辑卡滚动与首屏入口；Round7 记录「重复点击同一已打开角色仍调用既有 OpenRoleEditor 重置未保存草稿（dirty 提示/不重开为后续产品决策）」。本轮选做该真实数据丢失风险与草稿状态可见性。

**实现（2 个生产 Go 修改 + 1 新测试 + 2 既有测试仅注释 + 5 docs）：**
- `internal/ui/m3_role_team.go` **38326B 910 行** `671465D51FD7E390D7E68A9489AB33B4BDE6EF6764E02B6547B21E46A1E50633`：
  - `OpenRoleEditor`：现有草稿 `!Create && RoleID==目标 && Dirty` 时不再重建覆盖。同视图重开（角色坞/「编辑成员」/「编辑角色」）保留原草稿、清旧提示与待确认删除快照，外层既有 requestScroll 仍负责重滚；若现有为内置角色模板草稿而入口想要成员编辑，保留原草稿并设 `notice`「当前角色有未保存的内置角色修改；请先保存或取消，再切换到成员编辑（已保留当前草稿，未发送命令）」。
  - `OpenBuiltinTemplateEditor`：同样保护同角色脏草稿；同视图重开保留；若现有是成员编辑草稿而入口想要内置模板编辑，保留原草稿并设 `notice`「当前角色有未保存的成员修改；请先保存或取消，再切换到内置角色编辑（已保留当前草稿，未发送命令）」。
  - 干净草稿、Create 草稿、不同角色、无效角色仍按既有路径；`CloseRoleEditor`/取消仍是显式丢弃，成功保存/删除/恢复默认/切会话等既有清理不变。全程零额外命令，不写文件，不改后端/权限/保存编码。
- `internal/ui/m3_role_team_render.go` **38118B 858 行** `312E784B3C61B80F6D017727184CCDE099B6DCCDEA4F79C1027335F9609B9E37`：
  - 新增 `renderM3RoleEditDraftStatus(edit)` 并在编辑卡正文顶部**始终**渲染同一结构的状态行：干净 → Tag「草稿未改动」+「草稿未改动：保存前修改只留在本地草稿。」；Dirty → Tag「未保存修改」+「保存或取消前不会写入角色模板；再次打开同一角色会保留当前草稿。」。不取代保存/取消，不改命令。
  - 关键迭代：初版仅在 Dirty 时插入状态行，导致全量 UI 的 P49/P50 owns 逐键测试首键后控件树新增兄弟、后续按键丢失/焦点中断；改为常驻行只换标签文案后逐键回归与全量 UI 全通过，也避免用户输入时布局跳动。
- 顺带关闭 Round7 reviewer 非阻塞 Minor：更新 `renderM3RoleEditor`/Prompt/`renderM3RoleMembers` 注释为最终布局（长表单 Add 在顶部主操作条下方、成员标题行不再重复；短表单成员标题行 Add；Prompt 3 行目的为紧凑首屏）；删除顶部新增的“先添加成员…”说明段落，只留 Add 按钮；`m3_role_member_add_test.go`/`m3_role_member_add_narrow_test.go` 仅更新顶部注释。未改任何旧断言、成员 helper/回调/底部按钮/后端语义。
- 评审 minor 收尾：`m3_role_member_add_test.go` **5517B 128 行** `AAB2CF49CF5CF07FDA88226DEED1485D76448920D1D22E52053DD1D36E6196EB`（仅再同步两处旧「成员区标题行」注释/失败文案为最终顶部 Add 与成员区顺序口径；断言逻辑未改）；`m3_role_member_add_narrow_test.go` **2416B 59 行** `556998EC2BED64206E65B3F60EE171EB1E3F738CAD2DC7B8D8C3B6DDC02F0FC8`。
- 新 `internal/ui/m3_role_dirty_draft_test.go` **7804B 178 行** `9DDCA05006EB52971CE190CEFCD971DD0F26D5D5AB00839F596A4674ABA2A9CD`：`TestRound129RoleDockReclickPreservesDirtyDraft` 两子测（1584×1067 自定义角色改名、内置 coder 点添加成员 1→2；从角色坞再次点击同一角色后，标题重滚首屏顶部、草稿保留/Dirty、未保存提示可见、零命令）；`TestRound129RoleEditSwitchPreservesDirtyDraft`（内置模板草稿切成员编辑、成员草稿切内置模板编辑均保留并给出对应 Notice/零命令；Close 后重新打开回到投影默认非脏）。

**红绿：**
- 红：旧 HEAD `8c991fe` 代码 + 最终新测 overlay（detached worktree 已清理）exit1；两个 Tester 子测报「未保存修改」标签缺失，且继续点击同一角色后自定义名称被重置回“体验检查”、内置成员 2→1；`TestRound129RoleEditSwitchPreservesDirtyDraft` 报成员入口把内置模板草稿覆盖为成员草稿。`round129-red-test.log` 17254B `AAA03B772666998337E3A00359C1E0CF671004D7D04B31D58C09B7F9745D46E7`。
- 绿（最终）：`round129-validation.log` 6303B `4AE928A21E3724DDCCEA82BB597D8B0A86FB95B053819E433B148969B94FE31C`（wall124.08s）：gofmt -l 5 文件空 exit0；build ./... exit0 10.05s；vet ./internal/ui exit0 4.49s；diffcheck exit0；Round129 targeted PASS ok1.736s；Round128 回归 PASS ok0.419s；Round127 PASS ok0.829s；Round126 PASS ok0.345s；Round124 4 回归 PASS ok0.483s；P49/P50 逐键回归 PASS ok0.565s；全量 internal/ui PASS ok45.196s（wall49.05s）；cmd/coagents PASS ok0.796s；cmd/coagents-cli PASS ok6.826s。初次全量 UI 的红→修复过程见 observation。

**独立审核：** reviewer-r129 **通过（0 blocker / 0 major / 1 minor / 2 observation）**。独立复跑新测、P49/P50、P51、R124/126/127/128、生命周期定向及全量 internal/ui（43.524s）PASS，gofmt/vet/diffcheck 0；旧 HEAD overlay 红测 3 用例 FAIL/exit1 成立；独立探针补验：内置模板 Prompt 首键脏重绘后继续键入完整；1024/1584 dirty custom/create 的 Tag/Cancel/Add 均在 dock/send 上方；保存失败重击保留草稿清旧 Notice、成功保存重开干净、取消丢弃、模式切换 Notice 可见且零命令。唯一 Minor：`m3_role_member_add_test.go` L59-60/L103 仍称长表单 Add 在成员标题行 → 主控已同步（并修正相关失败文案）；**Observation1** 新测未断言干净态 Tag/说明、同视图重击清旧 Notice，模式切换仅验 controller（独立探针已补验，可选后续）；**Observation2** 本轮只保护同 RoleID 脏草稿，切换不同角色/新建/恢复默认仍直接替换或丢弃；保存失败后重击保留草稿但清失败 Notice（已有文档/终稿注明）。本轮无真窗 CUA，仅 Tester offscreen。

**边界/未完成 backlog：** ①自定义角色自动工作流能力语义（最大功能缺口）；一角色多 coder 写包并行调度（Round125 gap 6.478s，根因未查/调度未改）；默认 Engine/新 UI 真窗真实多成员协作未重验。②角色 UX 仍有 O2 测试加严、命名/默认范围/按成员动态/用户化错误等；本轮未做真窗/1024 新建真窗（已有 R128 Tester）、其它窄尺寸/Notice 极长；**脏草稿保护仅限同角色重开与内置两视图切换**：点击其它角色、新建、恢复默认仍按既有路径替换/丢弃草稿，不宣称全局拦截；保存失败后再次点击同角色会保留草稿并清旧失败 Notice（需重新点保存查看结果）；不宣称完整未保存确认弹窗。③顶层 CLI 帮助陈旧文案、交付包 m-1/minor-N1 不在本轮。④未跑全仓/engine/workbench 全包/race/三端/完整产品门；外部 `AGENTS.md` 未纳入；Goal active 不标 complete。

**验证命令（示例）：** `GOTOOLCHAIN=local CGO_ENABLED=0 GOPROXY=off go test ./internal/ui -run '^TestRound129' -count=1 -v`；文档落 `docs/design.md` §141、`docs/superpowers/HANDOFF.md` §15.122、`docs/acceptance/m3.md` Round129、`docs/superpowers/specs/2027-01-01-dark-agent-operations-console-design.md` §17。提交/push/证据计数见证据目录 summary/observation/commit/push/final-git 日志。
