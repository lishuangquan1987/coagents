# Coagents 设计文档

> 状态：Draft v0.3 · 2026-12-23
> 范围：本地优先的多角色编程智能体编排台。本文汇总立项讨论的结论；标 **待定** 的部分见 §16。
> 变更：v0.2 — 角色支持多成员（一个角色可由多个智能体实例共同承担）、可配置的自动合并策略；v0.3 — 运行页改为微信聊天群式的群聊主视图（§13.1）。

## 1. 一句话

**Coagents 是本地优先的多角色编程智能体编排台**：不登录、不注册，打开一个 Git 工作区，自动发现本机已装好的编程 Agent CLI，用三个内置角色（需求分析师 / 代码编写者 / 代码审核者）组队并行完成任务；一个角色可以由多个智能体成员共同承担（例如两个写代码成员各领一个工作包）；审查不合格就带着意见打回给对应成员续改，通过后自动合并到 mission 分支（合并策略可配置为手动），直到通过或达到轮次上限交还给人。

## 2. 背景与定位

2026 年已经出现一批“多智能体编程”产品，但各占一个位置：

| 产品 | 形态 | 强项 | 与 Coagents 的差别 |
| --- | --- | --- | --- |
| Multica | 团队 Agent 工作台（看板 + 小队 + 工作流） | 多人协作、权限、审批流程 | Coagents 不做多人、不做云端看板 |
| Orca | 桌面 IDE（并行 worktree + 编排层 + Bot） | 显式编排原语、事件触发、移动端 | Coagents 更轻：角色是配置，不做 IDE/Bot |
| Codeg | 多智能体编码工作台（ACP 统一会话 + 待办队列） | 聚合 20 家 CLI、验收制、多端 | Coagents 内建三角色闭环，聚焦“角色可改的编排” |
| Troupe | tmux + 多角色 + worktree（TypeScript） | 计划先行、角色分 worktree | Coagents 是 Go 桌面单二进制，不依赖 tmux |

Coagents 的四个差异点：

1. **零账号**：打开即用，不登录、不注册、无云端；凭证完全沿用各 CLI 自己的配置。
2. **单二进制桌面应用**：纯 Go UI（mygo-antdesign）+ 内置编排引擎，三端一致。
3. **角色即配置，角色可由多个成员承担**：内置三角色开箱可用，提示词、沙箱、输出 schema 全部可改，支持自定义角色；一个角色可配 N 个成员（各自的会话 / worktree / 可选不同 CLI 与模型），写代码角色可以由多个智能体并行认领工作包。
4. **闭环 + 可配置的自动合并**：审查失败不是“报告给你”，而是自动带意见回到写代码成员的同一会话续改；审查通过后按 `[merge]` 配置自动合入 mission 分支（默认 `work = "auto"`，可改 `manual`；回主分支默认仍需人点）。

## 3. 产品原则

1. **本地优先、无账号**：所有状态落盘本机；不转售模型、不存 API Key、不读 CLI 凭证文件。
2. **角色是配置，轮次是状态**：角色是可编辑的声明（TOML）；run / step / 轮次是持久化状态。
3. **用 agent 已经配好的模型**：默认不传模型参数，走 CLI 默认配置；按角色覆盖模型是可选能力（能力位允许时）。
4. **审查不通过 = 打回同一个成员**：resume 同一会话续改，它记得自己写过什么。
5. **角色可以由多个成员共同承担**：一个角色是一份职责声明，可配 N 个成员（各自 agent / 会话 / worktree）；写角色按工作包分发，审角色按分片出结论后由引擎合并。
6. **并行从 v1 开始，隔离靠 git worktree**，不靠提示词里写“请不要改同一个文件”。
7. **合并可配置**：工作包 → mission 默认自动（`work = "auto"`），也可切手动；mission → 工作区主分支默认手动（`main = "manual"`）。
8. **可审计**：任务、每轮提示词、事件流、退出码、判定结果、每次合并全部留档，可回放。
9. **不自建智能体**：不自带模型、不自带 agent 循环，只做编排与呈现。

v1 明确不做（Non-goals）：云托管、多人成员/权限/审批流、移动端、远程执行、远程 agent（A2A）、非 Git 工作区的并行、提示词市场。

## 4. 术语

| 术语 | 含义 |
| --- | --- |
| Workspace 工作区 | 用户打开的一个 Git 仓库目录 |
| Agent CLI | 本机可执行的编程智能体后端（v1：DeepSeek Harness；后续 ACP 系） |
| Role 角色 | 一份可编辑的职责声明：提示词 + 沙箱策略 + 输出 schema + 可选 agent/模型；可包含多个 Member |
| Member 成员 | 角色下的一个智能体实例：独立会话、独立 worktree（写角色）、独立 outbox、可选独立 agent/模型；一个角色至少 1 个成员，不配置即隐含 1 个（id 同角色 id） |
| Run | 一次任务执行，从用户提交到验收/失败/取消 |
| Step / Turn | 某个角色的**某个成员**的一轮执行 |
| Session | 后端自己的会话 id（dsh `sessionId` / ACP `sessionId`），记忆载体，按成员独立 |
| Worktree | 每个写成员独占的 Git 工作树 + 分支，隔离载体 |
| Handoff | 角色之间交换文件的目录（spec / review / verdict / report） |
| Caps | 适配器探测出的能力位 |

## 5. 用户流程

### 5.1 启动与发现

- 启动即扫描 PATH 与已知安装位置的受支持 CLI，逐个运行 `--version` / `--help`，生成 `Caps`，结果按「路径 + 版本」缓存。
- 状态只呈现三种：**已发现**（可执行 + 版本可读）、**待验证**（尚未跑过一次任务）、**上次失败**（附退出码与最后一条错误）。不显示、不保存任何凭证内容。
- 发现是全局的；选择 agent 是在角色上做的。

### 5.2 打开工作区

- 选一个目录；v1 要求它是 Git 仓库（worktree 依赖 Git）。非 Git 目录给出 `git init` 提示，或降级为「单写者串行、无隔离」模式并明确标注。
- 记住最近工作区列表（本地保存，无账号）。
- 工作区级配置：默认 agent、启用的角色集合、角色提示词覆盖。

### 5.3 建角色

首次打开工作区时，三个内置角色自动出现在角色列表，可启用/停用、改提示词、换绑定 agent；也可以新建自定义角色。

| id | 名称 | 定位 | 沙箱 | 产出 |
| --- | --- | --- | --- | --- |
| `analyst` | 需求分析师 | 主 Agent：澄清需求、输出 spec、拆解工作包、定验收标准、终验 | `read-only` | `spec.md`、`questions.json`、`verdict.json` |
| `coder` | 代码编写者 | 按 spec 与工作包实现，提交到自己的分支 | `workspace-write` | 分支提交、`report.md` |
| `reviewer` | 代码审核者 | 只读审查某个 commit 快照，对照 spec 给结论 | `read-only` | `review.json` |

（“主 Agent”与“需求分析师”当前合为一个角色；是否拆成两个见 §16 待定。）

**每个角色默认 1 个成员，可增删成员**：成员是调度单位（见 §10.4）。例如给 `coder` 加两个成员 `coder-1`、`coder-2`（可分别绑定不同 agent / 模型），拆解出的两个工作包就会分给两个智能体并行完成；`reviewer` 也可以有多个成员，各审一部分后由引擎合并结论。

### 5.4 一轮任务的主流程

```mermaid
sequenceDiagram
    participant U as 用户
    participant E as Engine
    participant A as 需求分析师
    participant C as 代码编写者·成员 1..n
    participant R as 代码审核者·成员 1..n

    U->>E: 提交任务
    E->>A: 澄清 + 输出 questions.json / spec.md
    A-->>E: 有问题 → UI 呈现给用户，回答后继续
    E->>A: 冻结 spec，拆解工作包（文件所有权、依赖）
    loop 每个工作包（可并行，按成员空闲分配）
        E->>C: 分给某个 coder 成员（各自 worktree / 会话）
        C-->>E: commit + report.md
        E->>R: 审该 commit（detached worktree 快照，只读）
        R-->>E: review（pass / fail + issues）
        alt fail 且轮次 ≤ maxRounds
            E->>C: resume 该成员同会话 + 指明 issue 编号，续改
        else pass
            E->>E: 按 [merge].work 合并到 mission（默认 auto）；冲突 → needs-human
        end
    end
    E->>A: 终验（逐条 AC 对照 verdict.json）
    A-->>E: verdict
    E->>U: 待验收：diff / 合并主分支 / 打回
```

要点：

- **需求不明确时由分析师提问**，问题结构化（`questions.json`），由 UI 询问用户，而不是分析师自问自答。
- **拆解必须声明文件所有权**（每工作包 owns 哪些路径）；引擎检查重叠，重叠的工作包排队串行，不并行。
- **工作包分给成员**：同一角色有多个 coder 成员时，引擎按「依赖就绪 + 文件不重叠 + 成员空闲」把工作包派给成员，一个成员同一时刻只做一个工作包；plan 可选指定 `assignee`，否则按成员顺序轮转。成员数是 1 就退化为串行。
- **多审员分片**：reviewer 有多个成员时按工作包或 AC 分片分配，各出各的 `review.json`，引擎汇总成 `reviews.json`；任一 blocker 即 fail。
- **审查对象是 commit 快照**（`base...head`），不是工作区未提交改动。
- **打回 = resume 该写成员的同一个会话**：保留它“为什么这么写”的上下文。每条 issue 有 id，打回提示只需引用“处理 B-1、M-2”。
- **通过即按配置合并**：审查无 blocker 后，`[merge].work = "auto"`（默认）由引擎把该成员分支 `--no-ff` 合入 mission 分支；冲突或改动越出 owns 范围 → 停下标 `needs-human`。`manual` 则进“待验收”等用户点。
- **超限交人**：同一工作包打回超过 `maxRounds`（默认 3）仍未通过，run 进入 `needs-human`，由用户决定继续、改需求或放弃。

### 5.5 运行页动作

暂停/取消（终止各成员当前子进程）、手动打回（不必等判定）、手动通过、手动合并（`work = "manual"` 时）、合并到主分支（`main = "manual"` 时需人点）、查看 diff、查看某成员完整事件流。headless 模式下不能中途插话，取消后重跑或 resume 是可行路径（见 §14 风险）。

## 6. 系统架构

```mermaid
flowchart TB
    subgraph App["Coagents 单二进制（Go）"]
        UI["UI 层<br/>mygo-antdesign 信号驱动"]
        ENG["Engine 调度器<br/>状态机 · 轮次 · 打回"]
        ROLES["角色库<br/>内置 go:embed + 用户覆盖"]
        STORE["运行库<br/>runs/ JSONL + meta"]
        WT["Worktree 管理器<br/>git worktree"]
        RUN["Runner + 适配器<br/>探活 · spawn · 事件解析"]
        UI <--> ENG
        ENG --> ROLES
        ENG --> STORE
        ENG --> WT
        ENG --> RUN
    end

    RUN -->|"spawn / resume（cwd 固定）"| DSH["Agent CLI 子进程<br/>dsh --profile headless --json"]
    DSH -->|"JSONL 事件流"| RUN
    DSH <-->|"读写"| FS["工作区 worktree<br/>.coagents/handoff · outbox"]
    WT --> FS
    FS --> STORE
```

### 6.1 组件职责

| 组件 | 职责 | 不负责 |
| --- | --- | --- |
| UI | 渲染、收集输入、展示时间线与 diff | 任何状态流转判断 |
| Engine | 状态机、轮次、打回、并发与互斥、超时/取消 | 解析模型文本、直接读写某家 CLI 的细节 |
| 角色库 | 加载内置/覆盖角色，提示词版本哈希 | 运行 |
| 运行库 | 追加写 run 记录与事件流，可回放 | 存储会话上下文（那是 CLI 的事） |
| Worktree 管理器 | 创建/清理分支与工作树、合并 | 决定谁在哪个文件上工作（那是 plan 的职责） |
| Runner | 进程生命周期、事件归一化、能力探测缓存 | 业务判定 |

### 6.2 代码结构（计划）

```
cmd/coagents/            # 桌面入口
cmd/coagents-cli/        # 无界面运行（CI / 调试 / 测试引擎）
internal/ui/             # mygo-antdesign 视图
internal/engine/         # 调度器、状态机、run/step 模型
internal/roles/          # 内置角色（go:embed）、覆盖、自定义
internal/agent/          # Agent 接口、Caps、Event、注册表、探测
internal/agent/dsh/      # DeepSeek Harness 原生适配器（v1）
internal/agent/acp/      # ACP 客户端适配器（v1.5）
internal/worktree/       # git worktree 封装
internal/store/          # runs、meta、events.jsonl、配置
internal/verdict/        # review / verdict schema 与校验
```

### 6.3 并发模型

- 每个 Step 一个 goroutine；所有状态迁移只在 Engine 单线程循环里发生（channel 收事件、定时器、UI 命令）。
- **每成员同一时刻只允许一个 in-flight 的 Step**（per-member 互斥锁）；同角色不同成员可并行，不同角色可并行。
- 每个 worktree 同一时刻只允许一个写者；只读审查可并发（各自 detached worktree 互不影响）。
- 成员间不共享会话与内存，只通过 handoff 文件交互。
- 事件总线：Engine →（channel）→ UI 主线程；MyGo 信号是否允许跨 goroutine 写入需实测，不允许就由 UI 自己维护接收循环（§16）。

## 7. Agent CLI 抽象接口

这是整个项目最重要的边界：**上层只认这个接口，不认任何具体 CLI**。

### 7.1 Go 接口

```go
// Agent 是一个本机编程智能体后端的适配器。
type Agent interface {
    Name() string
    // Probe 运行一次 --help/--version，得到能力位；结果按 路径+版本 缓存。
    Probe(ctx context.Context) (Caps, error)
    // Run 执行一轮：新会话（SessionID 为空）或续跑（SessionID 非空）。
    Run(ctx context.Context, req Request, ev chan<- Event) (Result, error)
}

type Request struct {
    SessionID string        // 空 = 新会话；非空 = resume（Cwd 必须与创建时一致）
    MemberID  string        // 角色成员 id（会话、worktree、outbox 归属）
    Cwd       string        // 工作目录（该成员自己的 worktree）
    Prompt    string        // 本轮用户/引擎消息
    Role      RoleSpec      // 角色提示词与策略（适配器决定怎么注入）
    Schema    json.RawMessage // 可选：结构化输出 JSON Schema
    Sandbox   SandboxPolicy // read-only | workspace-write | full
    Approval  ApprovalPolicy // never | ask（headless 下 ask 无人应答，默认 never）
    Model     string        // 空 = 用 CLI 自己配置好的默认模型
}

type Result struct {
    SessionID string
    Final     string
    ExitCode  int
    Err       error
}

type Caps struct {
    JSONStream     bool // 流式事件
    Resume         bool // 按 sessionId 续跑
    OutputSchema   bool // 结构化输出约束
    Sandbox        bool // 只读/可写沙箱
    ModelOverride  bool // 按轮覆盖模型
    IntermediateAsk bool // 运行中可以提问/审批
}

type Event struct {
    Kind   EventKind // session | status | text | thinking | tool_call | tool_result | plan | final | error
    Seq    int
    At     time.Time
    Text   string
    Tool   string
    Data   json.RawMessage
    Truncated bool  // 源端截断标记（例如 dsh 中间事件上限约 8 KiB）
}
```

### 7.2 能力位与降级

| Caps | 缺失时的降级 |
| --- | --- |
| `JSONStream` | 只能等进程结束读 stdout；时间线退化为“运行中/完成” |
| `Resume` | 无法续会话，打回只能冷启动并靠 handoff 文件重建上下文（体验降级，需在角色上提示） |
| `OutputSchema` | 在提示词里要求输出 JSON，引擎从 `Final` 提取并校验，失败重试一次，仍失败判 fail |
| `Sandbox` | 提示词约束 + 只读工作树（`git worktree` 的只读副本）+ 事后 diff 审计 |
| `ModelOverride` | 角色上的“模型覆盖”置灰，统一用 CLI 默认 |
| `IntermediateAsk` | 运行中不能问人；提问由角色在 `Final` 里输出 `questions.json`，暂停等待用户 |

### 7.3 dsh 原生适配器（v1）

- **命令面有两个谱系**：官方 headless 文档是 `dsh --profile headless ...`；上游仓库另有 `deepseek exec ...` 一脉（含 `resume <session-id>`、`--output-schema`、`--sandbox`、`--ask-for-approval`、`--image`、`--add-dir`、`--ephemeral`）。适配器启动时用 `--help` 探测能力位，探测不到就报“该版本不可用”，不做猜。
- 已验证存在的能力：`--json`（stdout 输出 JSONL：`session` 开头，中间 `status/text/thinking/tool_call/tool_result`，`final` 收尾，轮次外失败有 `error`）；`--session-id` 续跑（同 cwd、未知 id 直接失败、单会话同时仅一进程、拒绝跨 cwd 续跑）；退出码 0 完成 / 1 中止出错。
- **版本锁定**：已知 `@deepseek-ai/dsh` 最新为 `0.3.0-rc.4`，上游明示 RC 会破兼容。CI 里对实测版本录 `--help` fixture，升级必须有人工确认。
- **截断提醒**：中间事件字符串约 8 KiB 上限（带 `truncated`）；完整内容以 Trajectory 或我们自己的 `outbox` 文件为准。UI 长文本需要分页/折叠。
- **判定不依赖解析散文**：审计结论走 `--output-schema`（若检测到支持），否则提示词 + JSON 提取 + 校验（见 §11）。

### 7.4 ACP 适配器（v1.5）

- 目标：用**一个** [Agent Client Protocol](https://agentclientprotocol.com/get-started/introduction) 客户端（JSON-RPC 2.0 over stdio）替代以后每接一家 CLI 写一个适配器。ACP 已覆盖 Codex CLI、Claude Agent、Gemini CLI、Cursor、Copilot、Goose 等，DeepSeek Harness 自己也带 `acp` profile。
- 已规划的方法面：`initialize`（能力协商）、`session/new`、`session/prompt`、`session/cancel`、`session/update` 通知（流式文本/思考/工具调用/plan）、`session/request_permission`（映射为角色 Approval 策略）。
- 注意：官方 `acp` profile 定位为 automation-only，历史回放等编辑器体验依赖第三方插件（如 `dsh-acp`），选用前实测；ACP 不覆盖 `--output-schema` 这类厂商能力，`Caps` 里保留降级位。

### 7.5 适配器守则

1. 不解析自然语言散文判断成败；信退出码 + `final` + schema；语义判断交给角色本身。
2. 进程管理：`exec.CommandContext` + 显式 `Cancel`/`WaitDelay`，取消必须杀掉整个进程树（POSIX 进程组 / Windows Job Object 或 `taskkill /T`）。
3. Windows 不弹黑窗（`CREATE_NO_WINDOW`）；路径用 filepath，不手拼分隔符。
4. stdout 用足够大的 `bufio.Scanner`/`Reader`（> 1 MiB 或改用 Reader），别默认 64K。
5. stderr 单独收集并截断入库（可能含推理与敏感路径）；不要把 stderr 和 stdout 混在一起喂日志。
6. 适配器不持有全局状态；探活结果按 `路径+版本` 缓存，可被设置页“重新探测”清掉。

## 8. 会话、记忆与文件

### 8.1 三层记忆

| 层 | 存在哪 | 管什么 | 丢了怎么办 |
| --- | --- | --- | --- |
| 会话 transcript | CLI 自己（如 `~/.dsh`） | 这个角色的“手感”：写过什么、为什么 | 由 handoff 文件重建上下文，冷启动继续 |
| 运行记录 | `~/.coagents/runs/<run-id>/` | 可审计：提示词、事件、退出码、判定、轮次 | 我们的真相源，不依赖任何 CLI 的库格式 |
| handoff 文件 | 见 8.3 | 角色之间的契约：spec、review、verdict、report | 丢失即任务失败，每个文件都落在 run 里 |

### 8.2 sessionId 与 cwd 成对存档

- run 记录里每个 Step 存 `{roleId, memberId, agent, sessionId, cwd, promptHash, round}`。
- 每个**成员**一条独立 session，互不共享；同角色不同成员之间不 resume 对方会话。
- resume 必须原 cwd；成员工作目录一经创建不移动。若用户移动了工作区目录，可续跑能力失效，需冷启动并提示。
- 同一 session 同时只允许一个进程（dsh 会拒绝；我们自己也加 per-member 互斥锁）。
- 未知/过期 sessionId（resume 失败）→ 记录告警，自动降级冷启动并注入 handoff 摘要。

### 8.3 handoff 的落点与同步

- **权威副本**在 `~/.coagents/runs/<run-id>/handoff/`。
- 每个 Step 开始前，Engine 把当前需要的文件**复制进该 Step 的 cwd**：`<worktree>/.coagents/handoff/`（只读语义）与 `<worktree>/.coagents/outbox/<memberId>/`（该成员写产出）。这样不依赖沙箱是否允许读工作区之外的路径。
- 成员只读 `handoff/`、只写 `outbox/<memberId>/` 下白名单内的固定文件名（`report.md` / `review.json` / `verdict.json` 等）；这样多个成员并存时产出不互相覆盖。
- Step 结束后 Engine 收集 `outbox/<memberId>/` 回权威目录 `handoff/members/<memberId>/`，按文件名校验（如 `review.json` 必须过 schema）。
- `.coagents/` 通过 `.git/info/exclude` 排除，不污染提交。

### 8.4 文件契约

| 文件（相对成员 outbox / handoff） | 产出者 | 消费方 | 格式 |
| --- | --- | --- | --- |
| `spec.md` | analyst | 全部 | Markdown：目标 / 非目标 / AC-1..n / 风险 / 约束 |
| `questions.json` | analyst | 用户（UI） | `{"questions":[{"id","text","options"?,"blocking":bool}]}` |
| `plan.json` | analyst | Engine、coder 成员 | 工作包：id / 目标 / owns 路径 / 依赖 / 验收点 / `assignee`? |
| `report.md` | coder 成员（各自） | reviewer、analyst | 改动摘要、验证方式、未决问题；落到 `handoff/members/<memberId>/report.md` |
| `review.json` | reviewer 成员（各自） | Engine、对应 coder 成员 | 见 §11；引擎汇总为 `handoff/reviews.json` |
| `verdict.json` | analyst | Engine/UI | 逐条 AC 的通过/未通过核对 |
| `notes.md` | 任意成员 | 后续轮次 | 硬事实（约定、坑），防止会话丢失后失忆 |

## 9. 隔离：worktree 管理

- 每个 run 一个 mission 分支：`coagents/<run-id>`（从工作区当前 HEAD 拉出）。
- 每个**写成员**一个孤立 worktree + 分支：`coagents/<run-id>/<memberId>`，路径 `<repo>/.coagents/worktrees/<run-id>/<memberId>`。一个角色多个成员时，就是多个 worktree 并行。
- 审查在**detached worktree** 上签出目标 commit（`git worktree add --detach`），从文件系统层面保证审的是快照而非半成品；多个审员各签各的，互不影响。
- 合并策略（工作区级 `[merge]` 配置，run 启动前可在 UI 改）：

```toml
[merge]
work = "auto"     # auto（默认）| manual：审查通过的成员分支 → mission 分支
main = "manual"   # manual（默认）| auto：mission 分支 → 工作区当前分支
```

  - `work = "auto"`：审查无 blocker（且引擎确认改动未越出 owns 范围）即由引擎 `git merge --no-ff` 合入 mission。**冲突不自动解**：停在该工作包，标 `needs-human`，附冲突文件列表。
  - `work = "manual"`：通过的分支进“待验收”，用户点合并才进 mission。
  - `main = "manual"`：终验通过后由用户决定是否把 mission 合回工作区主分支（工作区脏或当前分支不是 mission 起点时直接拒绝并说明）。
  - 每次合并（含失败）追加一条 `merge` 事件到 `events.jsonl`：源分支、目标分支、commit、结果。
- 清理：run 完成/删除后 `git worktree remove --force` + 分支按保留策略清理（默认保留 mission 分支，删除成员分支）。
- 边界：Windows 长路径、CRLF 自动换行（仓库级 `.gitattributes` 建议）、符号链接。非 Git 工作区无隔离（§5.2 降级）。

## 10. 角色系统

### 10.1 角色定义格式

`roles/<id>.toml`：

```toml
id = "reviewer"
name = "代码审核者"
description = "只读审查指定 commit 是否符合 spec 验收标准"
sandbox = "read-only"          # read-only | workspace-write | full
approval = "never"             # never | ask
agent = ""                     # 空 = 工作区默认 agent
model = ""                     # 空 = agent 已配置的默认模型
schema = "review"              # 内置 schema 名：review | verdict | questions | plan | none
owns = ["outbox/review.json"]  # 允许产出的文件白名单
prompt = '''
你是代码审核者。只读，不改文件。...
'''

# 成员：不写则隐含 1 个（id 同角色 id）
[[member]]
id = "coder-1"
# agent = ""                  # 可覆盖角色/工作区的默认 agent
# model = ""                  # 可覆盖，空 = agent 默认模型

[[member]]
id = "coder-2"
agent = "codex"               # 例：同一角色不同成员绑不同 CLI
```

### 10.2 内置、覆盖与版本

- 内置角色用 `go:embed` 打进二进制（analyst / coder / reviewer）。
- 优先级：工作区覆盖 > 用户级覆盖（`~/.coagents/roles/<id>.toml`）> 内置。
- UI 对每个内置角色显示「已修改」和「恢复默认」；恢复即删除覆盖文件。
- 角色的最终 prompt（含 hash）随每个 Step 写进 run 记录，保证事后可查“当时用的是哪版”。

### 10.3 三个内置角色的提示词要点

**需求分析师（主 Agent）**

- 输入：用户任务 + 仓库上下文。输出：`spec.md`（目标、非目标、编号验收标准 AC-n、约束、风险）、必要时 `questions.json`。
- 有阻塞问题先提问（blocking=true），没回答前不进入拆解。
- 拆解输出 `plan.json`：工作包尽量少、每个工作包声明 owns 路径、明确依赖顺序；**同一个文件只能有一个 owns 者**。
- 终验：拿到全部报告后逐条 AC 给 `verdict.json`，不通过写明依据；不重新实现代码。

**代码编写者**

- 只按 spec 与自己的 plan 工作包改动；不越界改 owns 之外的文件（越界会在 diff 审计里被标红）。
- 每轮结束：提交到自己的分支（提交信息带 plan 工作包 id），写 `report.md`（改了什么、怎么验证、遗留问题）。
- 收到打回：逐条回应 issue（已修 / 不修并说明理由），再提交一轮；不重写已完成部分。

**代码审核者**

- 只读；对照 `spec.md` 的 AC 与 `plan` 的验收点审查 `base...head` diff。
- 只提**可执行**的问题，标 blocker / major / minor，带文件与行号；blocker 才触发打回，major/minor 默认不阻塞。
- 给出 `review.json`，不改代码、不给整段重写建议。

### 10.4 多成员（Members）

- **成员是调度单位**：独立 session、独立 worktree（写角色）、独立 `outbox/<memberId>/`、独立并发锁（同成员串行，跨成员并行）。
- **成员可以不同 agent / 模型**：TOML `[[member]]` 逐项覆盖；同一角色混编（如 coder-1 用 dsh、coder-2 用 ACP 系 CLI）是 v1.5 之后的自然用法，v1 先支持同一 CLI 的多个实例。
- **工作分配**：
  - `coder` 成员：领取 `plan.json` 的工作包；一个成员同时只做一个；依赖未就绪或文件与在跑工作包重叠时排队；`assignee` 可指定成员。
  - `reviewer` 成员：按工作包或 AC 分片审；引擎汇总 `reviews.json`，任一 blocker → 该工作包 fail。
  - `analyst` 成员：默认 1 个（多成员会导致 spec 分裂，不推荐）；确需多成员时只有第一个可写 `spec.md` / `plan.json`。
- **成员之间不共享记忆**：不互相 resume 会话；交流只走 handoff 与 `notes.md`。
- 约束：一个角色建议 ≤ 8 个成员（UI 软限制）；成员 id 在角色内唯一、全局 `memberId` 为 `<role>.<member>` 形式（如 `coder.coder-1`），分支名与目录名用它，避免两个角色各有一个 `1` 号。

## 11. 判定与验收 schema

`review.json`：

```json
{
  "verdict": "fail",
  "summary": "1 处验收标准未满足",
  "issues": [
    {
      "id": "B-1",
      "severity": "blocker",
      "file": "internal/foo.go",
      "line": 42,
      "ac": "AC-2",
      "title": "空输入会 panic",
      "detail": "nil slice 直接索引",
      "suggestion": "先判断长度"
    }
  ]
}
```

规则：

- `verdict` 只取 `pass` / `fail`；`issues[].id` 在**成员内**唯一（`B-`/`M-`/`m-` 前缀），引擎汇总到 `reviews.json` 时加成员前缀（`coder.coder-1~B-1`），打回提示只引用汇总后的 id。
- 引擎校验：JSON 语法 → 字段齐全 → id 唯一 → `fail` 至少有一个 blocker（否则按 `pass` 处理并记一条告警）。
- 校验失败：用同一 session 请它「只重发合法 JSON」（一次）；仍失败按 `fail` 处理且 `needs-human`。
- 多审员：任一成员给出 blocker 即该工作包 fail；`reviews.json` 保留每个成员原始判定与合并结论，便于追溯。
- `verdict.json`：`{"items":[{"ac":"AC-1","pass":true,"evidence":"..."}],"overall":"pass|fail"}`。

## 12. 协议选型

| 协议 | 管什么 | 与本项目的关系 |
| --- | --- | --- |
| **ACP**（Agent Client Protocol，Zed 发起，Apache-2.0） | 客户端 ↔ 编码 Agent CLI 的会话协议，JSON-RPC 2.0 over stdio；远程传输在推进 | **v1.5 采用**：一个客户端覆盖 ACP registry 里的多家 CLI；`dsh --profile acp` 也可作为 dsh 的第二种接入方式 |
| **MCP**（Model Context Protocol，Anthropic，2024-11） | Agent ↔ 工具/数据（纵向） | 不替代编排层；角色用到 MCP 时由 CLI 自己挂，我们不中转 |
| **A2A**（Agent2Agent，Google 2025-04 发布，捐 Linux Foundation，2026-03 v1.0，2026-08 并入 AAIF） | 远程 Agent ↔ 远程 Agent 的发现与委派（Agent Card、任务生命周期、流式、artifact） | v1 不用；将来支持“远程 agent 当角色”时加 A2A 客户端 |
| IBM 的 ACP（Agent Communication Protocol） | 早期 agent 间协议 | 已并入 A2A；注意与 Zed 的 ACP 重名 |
| AG-UI（CopilotKit 主导，2026-09 发 1.0） | Agent ↔ 前端 UI 事件流 | 本项目是原生 Go 桌面 UI，不用 |
| AP2 / A2UI | 支付 / Agent 生成界面 | 不涉及 |

结论：**ACP 是“驱动本机多种 CLI”的答案；A2A 是“未来接远程 agent”的答案；MCP 是 Agent 自己的事，我们透传。**

## 13. UI（mygo-antdesign）

- 技术约束：mygo-antdesign v2 是 MyGo 桌面控件库（保留模式 + 信号），**不是 Web**；要求 Go 1.27.5+、MyGo v1（当前 beta）；v2 仍是 rc，API 可能在正式版前变；Linux 需要 X11/Wayland 库与 CJK 字体；沙箱无显示器，窗口只能在用户本机验证。
- 页面：
  1. **工作区**：最近工作区 + 选择目录；不登录。
  2. **角色**：内置三个 + 自定义；启用/停用、agent 绑定、**成员列表**（增删成员、每成员可覆盖 agent/模型）、提示词编辑（已修改/恢复默认）、schema 选择。
  3. **运行**：**微信群式群聊主视图**（见 §13.1）——一个 run 就是一个群：主智能体在群里输出全部文字内容（长文可折叠），其他成员只发结果摘要，点成员头像/气泡进入详情看完整输出；顶部成员头像条带状态点；底部输入框 + 快捷动作（暂停/取消/打回/通过/手动合并/合并主分支）。
  4. **设置**：agent 探测结果、版本、重新探测；数据目录；语言。
- 线程：Engine 的事件经 channel 交 UI；**MyGo 信号能否跨 goroutine 写入待实测**，不确定就由一个 UI 收件循环统一写。
- 长列表用虚拟滚动；diff 先做 unify 文本着色，后续再做双栏。

### 13.1 运行页：微信群式群聊主视图

**一个 run = 一个群聊。** 顶部是群名（run 标题）+ 成员头像条（每个成员带状态点：空闲 / 工作中 / 等待回答 / 失败 / 完成）；中间是按时间排列的气泡流；底部是输入框与快捷动作。视觉与交互对齐微信群：圆角气泡、头像、发送者名、时间、长消息折叠。

**谁在群里说什么**

| 发言者 | 群聊里展示什么 | 形态 |
| --- | --- | --- |
| 用户 | 任务原文、对 `questions.json` 的回答、追加指令 | 普通气泡（“我”的一侧） |
| **主智能体**（`analyst` 的 lead 成员） | **全部文字内容**：澄清提问、`spec` 正文、拆解与分派说明、终验结论、给用户的提示；不省略摘要 | 长气泡：标题（如「spec.md · 第 1 版」）+ 自动折叠（> 6 行或 > 600 字默认收起，显示前 3 行 +「展开」）；代码块/表格各自可再折叠 |
| 其他成员（`coder` / `reviewer` 的各成员） | **只发结果摘要**：如「工作包 WP-1 完成 · commit abc123 · 2 个文件 · 自测通过」「审查未通过：1 blocker、2 minor」「打回第 2 轮：处理 B-1」 | 短气泡 ≤ 3 行 +「查看详情」入口；气泡本身可折叠成一行状态 |
| 系统 | 状态变化、轮次打回、合并结果、冲突、超限交人 | 居中的灰色小字条，可折叠，不占篇幅 |

**点进去看详情**

点成员头像、名字或「查看详情」，打开**成员详情面板**（右侧抽屉或整页，按窗口宽度）：

- 该成员在本次 run 的全部原始输出，按 step / 轮次分组：`thinking`、文本流、`tool_call` 与 `tool_result`、命令输出、退出码、stderr 摘要；
- 顶部元信息：sessionId、cwd、worktree / 分支、当前工作包、轮次、耗时（有则显示）；
- 可按类型过滤（只看工具调用 / 只看文本 / 只看错误），长内容分页；
- 面板内可对该 step 操作：复制提示词、取消、重试、打回；
- 数据来源是 `events.jsonl`（按 `memberId` 过滤）与 `handoff` / `outbox` 文件，按需加载。

**消息与数据**

- Engine 把事件投影成**消息级**的 `feed.jsonl`（追加写）：`{id, at, author, kind, summary, body, refs:[stepId], collapseByDefault}`。UI 只消费 feed 渲染群聊，详情面板才读 `events.jsonl`，**不让 UI 自己从事件拼消息**。
- 重新打开 run 时直接由 `feed.jsonl` 恢复群聊记录；折叠/展开属于本地 UI 状态（按消息 id 记住），不写进 run 记录，消息本身始终保留全文。
- 交互卡片：`questions.json` 在群里渲染为带选项/输入框的卡片（回答即作为用户消息追加）；`review.json` / `verdict.json` 渲染为结论卡片，附「打回 / 通过 / 合并」按钮（受 `[merge]` 配置约束）。
- 底部输入框（v1）：发送给主智能体（下一轮指令或补充）；成员运行中**不能直接插话**（headless 限制）——要对某成员说话，走其详情里的「打回 / 重试」，或由主智能体转达。接 ACP 后再开放对单个成员的实时输入。

## 14. 持久化、恢复与三端

**数据目录**

| 平台 | 路径 |
| --- | --- |
| Windows | `%APPDATA%\Coagents\` |
| macOS | `~/Library/Application Support/Coagents/` |
| Linux | `~/.config/coagents/`（数据 `~/.coagents/`） |

**run 目录布局**

```
runs/<run-id>/
  meta.json          # 任务、状态、plan、轮次、角色/成员快照、merge 配置
  feed.jsonl         # 群聊消息流（消息级，UI 主视图用；可重放恢复）
  events.jsonl       # 追加写：所有 step 事件（带 stepId/roleId/memberId）
  prompts/           # 每个 step 的实际提示词全文
  handoff/           # 权威副本：spec.md, plan.json, reviews 汇总, verdict.json,
                     #   members/<memberId>/{report.md, review.json}
```

**崩溃恢复**：启动时扫描未完结 run；`running` 的 step 标记 `interrupted`，允许用户选择续跑（resume 同会话）或重跑该步。不做后台自动续跑。

**三端**：纯 Go、无 cgo（UI 库承诺可交叉编译）；CI 覆盖 Windows / macOS / Linux 构建与核心包测试；`git` 是运行时依赖；dsh 由用户自行安装（Node ≥ 22.19）。

## 15. 里程碑

| 版本 | 内容 |
| --- | --- |
| **M0** | 设计文档、仓库骨架、许可证（本次） |
| **M1** | `Agent` 接口 + Caps + dsh 原生适配器 + 探测；`coagents-cli` 串行跑通一轮；run 记录与事件流 |
| **M2** | worktree 隔离；三角色（每角色单成员）+ 多成员调度骨架（worktree/会话/outbox 按成员分）；判定 schema + 打回 resume；`maxRounds`；needs-human |
| **M3** | **v1 发布**：多成员并行工作包 + 只读快照审查 + 可配置自动合并（`work` 默认 auto，`main` 默认 manual）+ 桌面 UI（工作区 / 角色 / 微信式群聊运行页 / 成员详情）+ 角色与成员编辑、覆盖 |
| **M4** | ACP 客户端适配器；接入至少一家 ACP CLI；同角色跨 CLI 混编；dsh 双通道对比实测 |
| **M5** | 三端打包、i18n、token/耗时显示、清理策略、崩溃恢复细化 |

## 16. 待定与风险

**待定（需要继续讨论）**

1. **名称**：当前仓库用 `coagents`；备选 `Dramatis`。若更名只需改 README 与远程仓库名。
2. **角色 1 的语义**：现在“主 Agent / 需求分析师”合为一个角色。要不要拆成“主 Agent（编排与终验）”+“需求分析师（澄清与 spec）”两个角色？
3. `maxRounds` 默认 3 是否合适；blocker 之外的 major 是否也该触发打回。
4. **多成员默认值**：内置 `coder` 默认配 1 个成员（用户按需加），还是出厂就 2 个？单角色成员上限暂定 8，是否合适？
5. **自动合并的触发点**：当前设计是“审查无 blocker 即按 `work` 合入 mission”，`main` 才等终验通过并需人点；是否要改成终验通过后才合 mission？
6. 内置角色提示词用中文写还是英文写（或双语模板）。
7. mygo-antdesign v2 / MyGo v1 beta 的信号跨 goroutine 行为；若不可用，UI 的收件循环方案。
8. dsh 本机实际命令面（`dsh --profile headless` 还是 `deepseek exec`）与版本——需要用户本机 `--help` 输出校准适配器。

> 已定：合并策略可配置（v0.2 起不再作为待定项），见 §9。

**风险**

| 风险 | 影响 | 应对 |
| --- | --- | --- |
| dsh 0.3.0-rc.4 是 RC，flags 可能变 | 适配器失效 | pin 版本 + 启动探测 + CI fixture + 失败时明确报错 |
| mygo-antdesign v2 是预发布，API 可能变 | UI 返工 | UI 层只做渲染与收集输入，逻辑全在 internal/（可先用 `coagents-cli` 驱动） |
| headless 单进程单任务、不能中途插话 | 交互受限 | 提问走 `questions.json` 暂停；取消=杀进程；不打“实时插话”的包票 |
| 模型判定不稳定 / 输出非法 JSON | 误判通过或死循环 | schema 约束 + 校验 + 重试一次 + `maxRounds` + 人工兜底 |
| 并行 coder 在 plan 阶段文件所有权失真 | 合并冲突 | 引擎二次校验 plan；冲突直接 needs-human，不自动重试 |
| 事件文本被截断（约 8 KiB） | 时间线信息不全 | UI 标注截断；完整内容以 outbox 文件与 Trajectory 为准 |
| 沙箱与审批在 headless 下的语义差异 | 只读角色仍可能改文件 | 只读角色用 detached worktree + 事后 diff 审计双保险 |

## 17. 参考资料

- DeepSeek Harness headless 与 `--json`/`--session-id`：<https://harness-ds.com/zh-cn/blog/dsh-headless-json-session>
- DeepSeek Harness headless 包 README（`deepseek exec` 一脉）：<https://github.com/deepseek-ai/deepseek-harness/tree/master/packages/bundle/headless>
- Agent Client Protocol：<https://agentclientprotocol.com/get-started/introduction> · <https://zed.dev/acp>
- A2A 协议 FAQ 与 v1.0 说明：<https://agent2agent.info/zh-cn/docs/faq>
- Multica：<https://www.multica.ai/docs/zh>
- Orca：<https://orca.org.cn/docs>
- Codeg：<https://docs.codeg.app/zh>
- Troupe：<https://github.com/hitianqi/troupe>
- mygo-antdesign：<https://github.com/lishuangquan1987/mygo-antdesign>

---

*本文档随实现更新；改动请同步 §16 的待定项状态。*
