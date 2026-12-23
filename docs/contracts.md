# Coagents 角色与结构化产物契约

本文档记录 `internal/agent`、`internal/roles`、`internal/verdict` 之间共享的角色模板、冻结快照与结构化交接数据格式，以及对应的源路径、校验规则与入口能力缺失时的降级规则。规则与设计 v0.6 §5.3、§7.2、§10、§11 一致。

## 1. 角色声明与模板 TOML

角色模板文件为 `roles/<id>.toml`。`agent.RoleDecl`（`internal/agent/contracts.go`）保存声明，`agent.MemberDecl` 保存成员覆盖：

| TOML 键 | Go 字段 | 类型 | 说明 |
| --- | --- | --- | --- |
| `id` | `RoleDecl.ID` | string | 必填；角色内全局唯一标识。禁止包含 `.`、`@`、`~`、斜杠与空白 |
| `name` | `RoleDecl.Name` | string | 展示名；省略时默认取 `id` |
| `description` | `RoleDecl.Description` | string | 角色定位说明 |
| `sandbox` | `RoleDecl.Sandbox` | string | `read-only` \| `workspace-write` \| `full`（`unrestricted`/`""` 表示不额外要求沙箱能力位） |
| `approval` | `RoleDecl.Approval` | string | `never` \| `ask` |
| `agent` | `RoleDecl.Agent` | string | 角色默认厂商实例 ID；空表示未显式指定实例 |
| `model` | `RoleDecl.Model` | string | 角色默认模型 ID；空表示 `Mode=follow` 跟随所选实例默认，非空转为 `Mode=pick` |
| `schema` | `RoleDecl.Schema` | string | 内置 schema 名：`review` \| `verdict` \| `questions` \| `plan` \| `none` |
| `prompt` | `RoleDecl.Prompt` | string | 完整角色提示词（推荐 `'''...'''` 字面多行字符串） |
| `owns` | `RoleDecl.Owns` | []string | **角色 outbox 白名单（Q）**，每个元素必须以 `outbox/` 开头；与工作包 owns（R）严格分离 |
| `disabled` | `RoleDecl.Disabled` | bool | 停用标记（设计 §5.3）。`disabled = true` 时角色保留模板但不可作为新会话启用角色；默认 `false` |
| `[[member]]` | `RoleDecl.Members` | 数组表 | 成员声明，字段仅 `id`（必填）、`agent`、`model`（局部覆盖，可选） |

支持的 TOML 子集（标准库零外部依赖解析，见 `internal/roles/toml.go`）：
- 顶层 `key = value`、键后 `#` 注释与行内 `#` 注释；
- 双引号字符串（支持 `\"`、`\\`、`\n`、`\t`、`\r`、`\uXXXX` 等转义）、单引号字面字符串（不处理反斜杠转义）；
- 多行字面字符串 `'''...'''`（原样保留中文、引号、反斜杠与 `#`，仅剥离首个换行）与多行基本字符串 `"""..."""`；
- 字符串数组（支持跨行、行尾逗号与注释）与布尔值 `true`/`false`；
- 数组表 `[[member]]`（不支持其他 `[[table]]` 或 `[table]` 表头，避免歧义配置静默生效）。

### 成员规范化与模型原态

- 不写 `[[member]]` 时隐含 1 个成员：局部 ID = 角色 ID，规范化全局 `MemberID` = `<role>.<role>`（如 `analyst.analyst`）。
- 写了 `[[member]] id = "coder-1"` 时：局部 ID = `coder-1`，全局 `MemberID` = `coder.coder-1`。
- 局部成员 ID 与角色 ID 均禁止 `.`、`@`、`~` 字符，保证 `<role>.<local>` 无歧义且不会被误拆；成员局部 ID 在角色内重复报错。
- 每个成员的 `ModelChoice`（`agent/types.go`：`{Mode, InstanceID, Selected}`）独立计算：
  - `member.model` 非空 → `ModelChoice{Mode:"pick", InstanceID: 生效AgentID, Selected: model}`；
  - `member.model` 为空（含未写）→ `ModelChoice{Mode:"follow", InstanceID: 生效AgentID, Selected:""}`，只跟随本成员生效实例的默认，绝不继承兄弟成员或另一实例的模型 ID；`follow` 原态永不写入 `Selected`。

### 覆盖、优先级与快照只读

- 优先级：**工作区覆盖 `<workspaceDir>/.coagents/roles/<id>.toml` > 用户覆盖 `<userDir>/roles/<id>.toml`（`~/.coagents/roles/`）> 内置 `go:embed builtin/*.toml`**。
- `roles.Template{Decl, Modified, Source, Members}`：`Source` 为 `"builtin"`、`"user"` 或 `"workspace"`；没有任何覆盖文件命中时为 `Modified=false`。
- `RestoreDefault(userDir, id)` 只删除用户级受管覆盖 `<userDir>/roles/<id>.toml`，不动工作区覆盖；若工作区覆盖仍存在，下次 `Load` 仍返回工作区版本。
- 自定义角色：以新 `id` 写入 `<userDir>/roles/<id>.toml` 后由 `LoadAll(userDir, workspaceDir)` 连同内置三角色一并返回；`disabled = true` 可停用。
- 只读快照：`Builtin`/`Load`/`Parse` 每次从嵌入或磁盘字节重新解析，返回值的所有 slice 归调用方独占；`Compile`/`Freeze` 深拷贝 `Owns`、`Schema` 并保留完整 `Prompt` 字符串，外部修改返回值不影响后续读取或已编译快照。
- `SaveOverride` / `SaveWorkspaceOverride`：先解析校验草稿，再编码做一次 round-trip 校验，最后临时文件 `Sync` + 原子 `Rename` 落盘；非法草稿返回 `error` 且不触碰磁盘已有有效覆盖。

## 2. 冻结角色 `FrozenRole` 与绑定校验

`agent.FrozenRole`（`internal/agent/contracts.go`）在计划原字段基础上向后兼容地补充了摘要、schema 名、agent/model 原态与停用标记：

| 字段 | JSON tag | 说明 |
| --- | --- | --- |
| `RoleID string` | `roleId` | 角色 ID |
| `Prompt string` | `prompt` | 完整中文提示词原文（不截断） |
| `PromptDigest string` | `promptDigest,omitempty` | `Prompt` UTF-8 字节的 SHA-256 hex |
| `Sandbox SandboxPolicy` | `sandbox` | 沙箱策略 |
| `Approval ApprovalPolicy` | `approval` | 审批策略 |
| `Schema json.RawMessage` | `schema,omitempty` | `SchemaByName(SchemaName)` 映射出的具体 JSON Schema 字节（`none`/`""` 为 `nil`） |
| `SchemaName string` | `schemaName,omitempty` | 原始 schema 名（`review`/`verdict`/`questions`/`plan`/`none`） |
| `Owns []string` | `owns,omitempty` | 角色 outbox 白名单（Q），**绝不作为工作包 repo 路径范围** |
| `Member MemberID` | `member` | 规范化全局成员 ID（每个成员一条 `FrozenRole`） |
| `AgentID string` | `agentId,omitempty` | 该成员生效的实例 ID |
| `Model ModelChoice` | `model` | 该成员的模型选择原态（`follow` 或 `pick`） |
| `Disabled bool` | `disabled,omitempty` | 模板停用标记 |

`FrozenRole.ToRoleSpec()`（`internal/agent/types.go` 中 `RoleSpec` 关联方法）深拷贝生成每轮 `agent.RoleSpec{Prompt, Sandbox, Approval, Schema, Owns}`，供 driver 的 `Request.Role` 使用；`Owns` 在此仍为 outbox 白名单，runner/engine 不得将其当工作包仓库 owns。

`roles.ValidateEntryBinding(frozen []agent.FrozenRole, bindings []agent.SessionBinding, defaultRole string, instances map[string]roles.Instance) error`（`roles.Instance{ID, Status, Caps, Models}`）在会话启动前检查：
1. 冻结角色非空、至少 1 个启用角色；`defaultRole` 在角色组中存在、未停用且有至少 1 个启用成员；
2. 每个 `SessionBinding.Member` 命中启用成员，无重复绑定，且所有启用成员都有绑定（漏绑定报错）；
3. 成员实例存在（`ModelChoice.InstanceID` 为空时依次参考 `binding.AgentID`、模板 `AgentID`），未登记实例报「实例未配置/未登记」；实例 `Status` 非空时必须为 `available`；
4. 角色要求沙箱（`Sandbox` 非空且非 `unrestricted`）而实例 `Caps.Sandbox=false` 时报错停止；
5. `ModelChoice.Mode=="pick"` 要求 `Caps.ModelOverride=true` 且 `Selected` 非空；`Selected` 非空且实例已探测 `Models` 非空时，模型 ID 必须在列表内，否则拒绝，绝不悄悄回退默认模型。

## 3. 结构化交接产物（`internal/verdict`）

所有校验函数均为**纯函数**，不调用模型、不改代码。错误统一为：

```go
type ErrorKind string // "schema" | "semantic"
type ValidationError struct {
    Field      string    // 字段路径，如 packages[0].owns、issues[0].line
    Kind       ErrorKind // schema：语法/根形状/缺字段/类型错误；semantic：字段齐全后的业务规则错误
    Msg        string
    NeedsHuman bool
}
// Error() 格式："<Field>: <Msg>"
```

根节点必须是非 null 的 JSON 对象且没有多余尾部内容；必需字段缺失、字段类型不符（如 `line:"12"`、`ac` 在 plan 中传字符串、布尔 `pass` 传字符串）一律返回 `Kind=ErrorSchema`，绝不当作业务 pass/fail。多余未知字段宽容忽略，但解析后保留的 `Raw` 始终是输入原字节。

### 3.1 Plan（`outbox/plan.json`）

`ValidatePlan(data []byte, opts PlanOptions) (*agent.Plan, error)`，`PlanOptions{KnownACs []string; CoderMemberIDs []string}`。

- `Plan.Packages` ↔ JSON `packages`（非空数组）；元素类型 `agent.WorkPackage`（别名 `agent.Package`）：

| 字段 | JSON 键 | 规则 |
| --- | --- | --- |
| `ID string` | `id` | 非空、全局唯一 |
| `Goal string` | `goal` | 非空字符串 |
| `Owns []string` | `owns` | 至少 1 个；仓库相对路径（R）grammar：正斜杠分隔，禁止空段、`.`、`..`、开头 `/`、Windows 盘符 `X:`、反斜杠 `\`、`.git` 段、`.coagents` 运行目录段以及首段 `outbox`（角色 outbox 白名单不能冒充包 owns） |
| `Depends []string` | `depends` | 每项必须存在于本计划包 ID 集合中（自依赖算环）；整体无环（DFS 检测并在错误信息给出环路径 `A -> B -> A`） |
| `ACs []string` | `ac` | 字符串数组；`KnownACs` 非空时每个 AC 必须已知；包内 AC 不重复 |
| `Assignee string` | `assignee` | 可省略或空串；非空时必须是合法 coder `MemberID`（`coder.` 前缀且局部段非空且不含 `.@~/\ `）；`CoderMemberIDs` 非空时还必须属于该集合 |

示例：`{"id":"WP-1","goal":"实现提交校验","owns":["internal/example"],"depends":[],"ac":["AC-1"],"assignee":"coder.coder-1"}`

### 3.2 Review（`outbox/review.json`）

`ValidateReview(raw []byte) (*ReviewResult, error)` 返回：

```go
type ReviewResult struct {
    Review            agent.Review // Verdict 保留原始 "fail"/"pass"
    Raw               []byte       // 输入原字节（纠错成功后为重发后的原字节）
    RawVerdict        string       // 原始 verdict 字符串
    NormalizedVerdict string       // "pass" 或 "fail"（引擎汇总用）
    Warnings          []string     // 降级归一告警
    NeedsHuman        bool         // 纠错重试仍失败时为 true
}
```

`agent.Review{Verdict, Summary string; Issues []agent.Issue}`；`agent.Issue` JSON 字段与规则：

| JSON 键 | 类型 | 规则 |
| --- | --- | --- |
| `verdict`（Review） | string | 必填，只取 `pass` / `fail` |
| `summary`（Review） | string | 必填字符串 |
| `issues`（Review） | array | 必填数组（可为空 `[]`，`null` 非法） |
| `id` | string | 必填非空；**成员内唯一**（重复返回 `issues[i].id` 错误，`NeedsHuman=true`） |
| `severity` | string | 必填，`blocker` \| `major` \| `minor` |
| `file` | string | 必填非空仓库相对文件路径 |
| `line` | integer | 必填整数且 `>= 0`（`"12"`、`12.5`、负数均拒绝） |
| `ac` | string | 必填字符串（如 `AC-1`；传数组属于 schema 错误） |
| `title` / `detail` / `suggestion` | string | 均必填字符串 |

业务归一规则：`verdict == "fail"` 且至少一个 `severity == "blocker"` 才是有效 fail（`NormalizedVerdict = "fail"`）；**若无 blocker 的 fail**：追加一条 `Warnings` 告警，`NormalizedVerdict = "pass"`，同时 `Review.Verdict`/`RawVerdict` 保留 `"fail"`、`Raw` 原字节不变。解析/schema 失败返回 `nil` result 与带字段路径的 error，绝不归成 pass。

**一次协议纠错**：`ValidateReviewWithRepair(ctx, raw, sessionID, repair func(ctx, sessionID, prompt) ([]byte, error))`：
- 首次 `ValidateReview` 成功（含无 blocker fail 归一 pass）→ `repair` 调用 0 次；
- 首次失败 → 用**同一个 `sessionID`** 调用 `repair` 一次，prompt 指明具体字段错误并要求只重发合法 JSON 原文、不改代码；拿回字节再跑一次 `ValidateReview`；
- 第二次仍失败（含 repair 返回 error）→ 返回 `&ReviewResult{NeedsHuman: true, ...}` 与 `NeedsHuman=true` 的 `ValidationError`；绝不第三次调用。该过程只请求重发协议 JSON，不触发代码重写，也不消耗工作包业务打回轮次。

### 3.3 Verdict（`outbox/verdict.json`）

`ValidateVerdict(raw []byte, knownACs []string) (*agent.Verdict, error)`：

- 结构：`{"items":[{"ac":"AC-1","pass":true,"evidence":"..."}],"overall":"pass|fail"}`（`agent.Verdict` / `agent.VerdictItem`）。
- `items` 中每个已知 AC 必须恰好出现一次：无缺项、无重复 AC、无未知 AC（`knownACs` 非空时）、无额外多余项；`pass` 必须是布尔，`evidence` 必须是非空字符串（`Pass=true` 且空证据同样拒绝——无证据不通过）。
- `overall` 必须与条目一致：全部 `Pass==true` ↔ `overall=="pass"`，存在任一 `false` ↔ `overall=="fail"`；不一致报 `overall` 字段错误，不擅自通过。
- 以上任何错误均设置 `ValidationError.NeedsHuman = true`（交人工处理，而非简单业务 fail 放行）。引擎只负责据此判断 AC 覆盖完整性，不根据自然语言散文推断通过。

### 3.4 Spec AC 索引

`IndexSpecACs(specMarkdown []byte) ([]ACSpan, error)`：

- 只扫描二级标题 `## 验收标准` 区段（到下一个二级标题或文件末尾为止）下的三级标题 `### AC-n`（`n` 为十进制数字），标题形如 `### AC-1` 或 `### AC-1 标题` 时提取 ID 为 `AC-1`（首段空白分隔的 token）。
- 同一文件内 `AC-n` ID 必须唯一，重名返回错误；其他区段出现的 `AC-` 标题不收录，正文散文里提到的 `### AC-n` 文本不作为标题。
- `ACSpan{ID string; Raw []byte; StartLine int; EndLine int}` 保存该 AC 小节原文精确字节切片与 1-based 起止行号（`StartLine` 为 `###` 标题行，`EndLine` 为末条非空内容行）。引擎只从该索引定位 AC，不用语义正则猜 AC 是否满足。

### 3.5 Report（coder 工作报告 JSON）

`ValidateReport(raw []byte, expectedWP string) (*agent.Report, error)` 对应 `agent.Report`：

| 字段 | JSON tag | 规则 |
| --- | --- | --- |
| `WorkPackage` | `workPackage` | 非空；`expectedWP` 非空时必须完全相等 |
| `Summary` | `summary` | 非空字符串 |
| `Changes` | `changes` | 字符串数组，每个元素非空且为不逃逸仓库相对路径（禁止 `..`、绝对路径、盘符、反斜杠） |
| `StderrSummary` | `stderrSummary` | 可选字符串；**不含秘密**：命中 `Authorization: ...`、`Bearer ...`、`sk-...`（16+ 字符）、`api_key=`/`api_key:` 等密钥模式或 `token=`（10+ 字符值）时返回指向 `stderrSummary` 的校验错误，要求脱敏后重报，不原样放行 |
| `Verification` | `verification` | 可选字符串数组；失败步骤的命令/测试证据与合法失败 stderr 摘要原样保留，不根据语义猜测成功 |

### 3.6 Issue 全局引用与打回提示

- 内部结构化键：`verdict.IssueKey{Member agent.MemberID, Issue string}`（例如 `{Member: "coder.coder-1", Issue: "B-1"}`）作为 `map[IssueKey]...` 键，以及 `agent.IssueRef{Member, IssueID}`；内部日志可表示为 `coder.coder-1@B-1`（`@` 仅由 schema/代码格式化生成用于定位）。
- 用户展示：`FormatIssueRef(agent.IssueRef{Member: m, IssueID: id})` 生成 `m~id`（如 `coder.coder-1~B-1`）。
- **绝不反向 Split 字符串解析 Member**：`verdict` 不提供也不使用按 `~` 或 `@` 猜测分割的 `ParseIssueRef`；回查一律依赖结构化 `IssueKey` / `IssueRef` 与原报告。打回提示只引用汇总后的展示 ID。
- `BuildReworkPrompt(pkgID string, issues []ScopedIssue) string`（`ScopedIssue{Member, Issue}` 亦可调 `.Key()` 取 `IssueKey`）：按编号生成 resume 打回提示，列出每个 issue 的 `member~issueID` 展示引用、severity、file:line、ac、title、suggestion，并要求逐条回应「已修」或「不修并说明理由」、提交新 commit（message 带工作包 ID）后更新 `outbox/report.md`，不重写已完成未指摘部分。

## 4. 角色 owns 与计划 owns 的边界

- 角色模板与 `FrozenRole.Owns` 是 **Q（`outbox/...` 白名单）**：`roles.ValidateTemplate` 强制每个角色 own 以 `outbox/` 开头且不含 `..`/`.` 等逃逸段。
- `plan.json` 工作包 `owns` 是 **R（仓库相对路径）**：`verdict.ValidatePlan` 拒绝以 `outbox` 为首段或逃逸仓库的路径。
- 两者都只作为声明范围，不能冒充真实物理改动的证据（真实改动由 git diff/worktree 审计确认）。

## 5. 入口能力缺失时的降级规则（设计 §7.2 与 §11）

| 缺失能力 / 条件 | 处理规则 |
| --- | --- |
| `Caps.OutputSchema = false` | 不发送猜测的 `--output-schema` 参数；在提示词中要求输出 JSON，引擎从 driver 的 `Result.Final` 文本中提取 JSON 代码块（```json ... ``` 或首个平衡 `{...}` 对象）后交给 `ValidateReview`/`ValidateVerdict`/`ValidatePlan` 校验；失败时走一次协议纠错重发，仍失败判 fail 并 `needs-human`（当 `OutputSchema=true` 时由入口原生 schema 约束，仍须通过本包校验器复核） |
| `Caps.JSONStream = false` | 只等进程结束读 stdout；UI 时间线退化为「运行中/完成」，不影响最终 `Final` 与 outbox 文件校验 |
| `Caps.Sandbox = false` | 角色要求沙箱约束（如 `read-only`、`workspace-write`）时**停止**并报告能力不足；不放宽为 unrestricted。`detached worktree` 与事后 diff 审计只用于可查/发现越界，不能替代沙箱阻止写入 |
| `Caps.Resume = false` | 无法原会话续跑：**打回交人**，由用户选择冷启动新会话并通过 handoff 重建上下文，不伪称记得原会话 |
| `Caps.ModelOverride = false` | 角色与成员的「模型覆盖」置灰禁用，只能 `ModelChoice{Mode:"follow"}` 用 CLI 默认模型；`ValidateEntryBinding` 对 `pick` 直接拒绝 |
| `Caps.IntermediateAsk = false` | 角色不能中途交互提问时，由 analyst 在 `Final` 中给出并写入 `outbox/questions.json` 后结束该步；引擎在 UI 呈现问题，等用户回答后另起一个适配步骤（携带已知答案）继续 |
| 协议 JSON 校验失败 | 同一 session 只重发一次合法 JSON（不修改代码、不计入工作包打回轮次 `maxRounds`）；仍失败标记 `needs-human` |

## 6. 持久化、写域屏障与编排引擎契约

### 6.1 `internal/store` 正式事务与不可变快照

- 根目录：`meta.json`（单 run 元数据：状态、`RulesDigest`、`SnapshotFile`、`Tombstones`、`ActionIDs`、`CommandIDs`、恢复位置等）、`events.jsonl`（append-only 带 `seq` 的日志）、`feed.jsonl`（持久消息流）、`prompts/<stepID>.txt`（经 `SealPrompt` 封存并校验 sha256 的原始 prompt 字节）。
- 所有业务副作用通过 `s.Execute(ctx, runID, store.Intent{ActionID, CommandDigest, ...}, fn)` 执行：先持久化 `intent`（状态 `intent-saved` / `started`），执行副作用 `fn`（在文件锁内串行化、外部长耗时网络/模型回调在锁外由上层 Runner 完成），再记录结果状态（`TxDone` / `effect_unknown`）。
- 工作会话冻结：`Freeze(runID, snap)` / `FreezeWithFirstInput(...)` 把 `FrozenRulesJSON` 原字节与 `Group`/`SessionFiles` 写入按内容 SHA-256 寻址的不可变快照文件，最后原子替换 `meta.json`（`Frozen=true`、`SnapshotFile` 指向该文件）。重复冻结规则或快照文件被篡改时 `LoadSessionSnapshot` 拒绝（`ErrSnapshotImmutable` / `ErrSnapshotInvalid`）。
- 迁移恢复：`RecoveryLocation{OriginPath, PreviousResolvedPath, NewPath, ActualRepo, OID, Tree, BackupManifest, Digest}` 持久化在 `meta.json`；调用 `ApplyRecoveryLocationRequest` 前必须已通过真实 `git rev-parse HEAD` / `HEAD^{tree}` 核对预期 OID/Tree，并保证 `FrozenRulesJSON`/`RulesDigest` 与未释放 tombstone 保持不变。

### 6.2 `internal/engine` ScopeManager 写域屏障与停止事实

- 准入请求 `ScopeRequest`：除纯本地 `ui-draft`/`observe`（无工具名且 `LocalOnly=true`）外，必须提供非空合法 `Frozen.Sandbox`（`read-only` / `workspace-write` / `full`）与 `Write.Complete=true`；`Kind` 仅限 `tool`、`model`、`rpc`、`publish`。
- 任何 `Kind` 下 `Write.Complete=false` 都是 Unknown 写屏障，一律阻断；存在未闭合 `UnknownWrite`/`UnknownKinds`/`UnknownScopes` 墓碑时，新写者、发布、模型回合与路径重叠读均被阻断。
- 预留（`Reserve`）与每次状态变更均持久化到正式 `store`（内部专用 runID `scope-barriers` 的 `intents.jsonl` 与 `meta.json` Tombstones 表），跨实例/重启恢复。
- 取消（`RequestCancel`）后 tombstone 进入 `Cancelling`：全局禁止新的共享工具/RPC/模型/发布动作（含借同一 `IntentID` 继续写），只允许纯本地观察。`Abandon` 必须 `Confirmed=true` 且填写非空 `Reason`/`Actor`，落盘后 `Abandoned` 墓碑、警告与冲突阻断**永不自动消失**。
- 证据规则：
  - `effect-receipt-hash` 仅记入 `ProofRefs` 审计，**不释放写键**（文件写完不代表进程不再写）。
  - `entry-no-more-work` / `executor-closed` 只释放 `ScopeRef`（及 `Subtree`）精确覆盖的路径写键，**不清除 Unknown 屏障**。
  - `external-scope-settled` 且 `EvaluateStopProof(ts.StopFacts).Stopped` 为真时才可清对应 `unknown:<精确名称>` 项或 `unknown:write`（且 `StopFacts` 必须含 `ProcessTreeReaped`、`ClosedOutputs`、`DeliveryReceipt`、`ToolEvidence`、`EffectEvidence`、`ObservedAt` 且无 UnknownTools/Effects）。
  - `ManualResolve` 仅释放明确指定的一个 `ScopeRef`；只有全部写键释放、无 Unknown 且完整停证满足时，`EvaluateAndSettle` 才把墓碑收口为 `Settled`。

### 6.3 Engine 编排、合并与人工动作边界

- Engine 唯一 loop goroutine 串行消费 `Command` 与 `StepEvent`；`Runner` 在独立 goroutine 运行并通过 `emit` 回报观察。`Projection()` 返回深拷贝快照，UI 只做投影与草稿，不自行推进业务状态。
- 角色 outbox 白名单（Q）与计划仓库 `Owns`（R）严格分离；步骤产物只从本成员 `<worktree>/.coagents/outbox/<memberID>/` 收集白名单内文件并校验 hash 写入权威 handoff，`Final` 文本不会触发文件写入。
- 合并配置冻结：`work=auto`（默认）仍需 `Gate.Complete && Gate.Pass`、候选 SHA 一致、`AuditDiff` 在 `Owns` 内、无未决写域 tombstone 与停止未证实项才自动调 `worktree.Merge`；`work=manual` 登记精确候选，人工确认必须绑定候选 SHA + 预期 digest + 一次性 `ActionID`；`main=manual`（默认）绝不自动合回主分支，`main=auto` 必须终验逐 AC pass、目标分支/HEAD 未漂移且工作目录干净。
- 人工接管必须 `ReviewedDiff=true && Confirmed=true` 并单独记为人工证据（不计自动审阅 pass），不跳过只读沙箱/越界审计/Git 冲突检查；人工打回必须等覆盖写域的实证停止（`ScopePhaseSettled`）后才允许 resume 原 session，已合并版本打回生成新修正 commit 并保留原 mission 历史。
