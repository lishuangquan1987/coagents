# Coagents 设计文档

> 状态：评审稿 v0.6 · 2026-12-23 · 尚未开始实现
> 范围：本地优先的多角色编程智能体编排台；本文是产品、架构、运行规则与验收的完整基准。原发现规格已并入本文，不再作为单独权威。
> 变更：v0.2 — 多成员与合并策略；v0.3 — 群聊主视图；v0.4 — 首轮四家、原生/ACP 与桥接安装；v0.5 — 在工作目录下新建固定编组的工作会话；所选默认角色、各角色默认 CLI/模型与编组在对话开始后不可变，变更只能新建会话。
> v0.6 — 双智能体盲审后恢复 §5.1.4，补验桥接安装与真实/人工审查边界，入口缺失可由用户指新位置核验恢复；删除已被取代的独立发现稿，统一以本文为准。

「已定」是用户本轮选定，「验证项」是实现前必须用实际入口与运行证据校准的数据；验证项不暂停已经确定的规则，也不冒充已经实测。

## 1. 一句话

**首轮四家厂商均可运行**：DeepSeek 用原生驱动，Claude Code、Codex、Reasonix 用统一 ACP 驱动；不再以 stub 把未接入的厂商算作首轮驱动完成。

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
2. **纯 Go 桌面应用**：UI（mygo-antdesign）+ 内置编排引擎，三端一致；发布包可在用户确认后配套安装本地驱动，不引入 cgo。
3. **角色即配置，角色可由多个成员承担**：内置三角色开箱可用，提示词、沙箱、输出 schema 全部可改，支持自定义角色；一个角色可配 N 个成员（各自的会话 / worktree / 可选不同 CLI 与模型），写代码角色可以由多个智能体并行认领工作包。
4. **闭环 + 可配置的自动合并**：审查失败不是“报告给你”，而是自动带意见回到写代码成员的同一会话续改；审查通过后按 `[merge]` 配置自动合入 mission 分支（默认 `work = "auto"`，可改 `manual`；回主分支默认仍需人点）。

## 3. 产品原则

1. **本地优先、无账号**：所有状态落盘本机；不转售模型、不存 API Key、不读 CLI 凭证文件。桥接安装也在本机，由用户明确确认，不增加账号或云端编排。
2. **角色是配置，轮次是状态**：角色是可编辑的声明（TOML）；run / step / 轮次是持久化状态。
3. **用 agent 已经配好的模型**：选择实际入口的默认项；没有明确默认时按 §5.1.4 选列表中的第一项。按角色覆盖模型只在入口支持时可选。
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
| Workspace 工作区 | 用户打开的一个 Git 仓库目录；在其中可打开工作目录 |
| 工作会话 | 在具体工作目录新建的编排上下文；启动时固定角色与成员规则；与后端的单个 Session 不同；含多个 run 和后端 session |
| Agent CLI | 本机可执行的编程智能体后端（首轮厂商：DeepSeek Harness、Claude Code、Codex、Reasonix） |
| Driver | 把请求、事件、权限、能力与会话映射到真实入口的实现；首轮用 DeepSeek 原生驱动与共享 ACP 驱动。 |
| Role 角色 | 可编辑的职责模板：提示词 + 沙箱策略 + 输出 schema + 默认 CLI agent/模型；可包含多个 Member。会话启动后规则成为只读快照。 |
| Member 成员 | 角色下的一个智能体实例：独立会话、独立 worktree（写角色）、独立 outbox、可选独立 agent/模型；一个角色至少 1 个成员，不配置即隐含 1 个（id 同角色 id） |
| Run | 一次任务执行，从用户提交到验收/失败/取消 |
| Step / Turn | 某个角色的**某个成员**的一轮执行 |
| Session | 后端自己的会话 id（dsh `sessionId` / ACP `sessionId`），记忆载体，按成员独立 |
| Worktree | 每个写成员独占的 Git 工作树 + 分支，隔离载体 |
| Handoff | 角色之间交换文件的目录（spec / review / verdict / report） |
| Caps | 适配器探测出的能力位 |

## 5. 用户流程

### 5.1 启动与发现

- 首轮只登记四家：DeepSeek Harness、Claude Code、Codex、Reasonix。其余暂不纳入发现、手动添加、提示或驱动清单；未来增补另立范围，不再写「约 20 家」承诺。
- 首次启动且 `agents.json` 没有缓存时才自动扫描。已有缓存再启动不自动重扫；设置页与选择 agent 的弹出列表都有「重新扫描」。每批候选去重，固定四 worker 并行，不按完成顺序改写结果。候选来自进程 PATH、系统级 PATH 和厂商声明位置；Windows 补读 HKCU 及 HKLM 的 PATH（纯 Go），Unix 登录 shell PATH 限时读取，失败跳过。用户手动指定的路径不被自动查找覆盖。
- **已定：跳过就是本批不扫描。** 立即退出扫描页，不建后台扫描，不写虚假结果。随后由用户在设置页或选择 agent 时重新扫描。手动添加仍需对该路径实探，与点跳过区分。
- 普通扫描单家版本 8 秒、模型或握手 5 秒；整批 60 秒软期限。逾期未完成标 `broken`，原因写「探测超时」，迟到结果不覆盖新状态。同一时间只允许一批扫描写缓存。扫描保证上一份完整缓存直到原子提交；关闭应用不把半写当成可复用结果。在本批内重按刷新只复用已有扫描，不排队隐式再开一轮；本批结束后才可新开一轮。
- 发现以「路径 + 版本」为入口，并保存和比对对应 CLI、驱动/桥接及入口版本。命中缓存不绕过当前可运行前检查；设置改变、手动指定、安装/升级、用户刷新都重探。当前认证有效与否不能由历史 run 推断；可只读读取版本，授权前不宣称能实际调用模型。
- 状态与资格见 §5.1.3。「待验证」「上次失败」归 run，不归发现。任何凭证内容不读取、不保存、不展示。
- 发现是全局的；工作区默认 agent 和角色、成员绑定只在全局实例中选择。

#### 5.1.1 四家与首轮入口

| 厂商 | 首轮入口 | 运行与发现依据 |
| --- | --- | --- |
| DeepSeek Harness | 原生驱动 | 验证本机实际支持的命令面、会话、事件与输出约束；不凭旧文档或帮助中的字样猜兼容。 |
| Codex | 共享 ACP + 适配器 | 验证 Codex 与对应 ACP 适配器的实际版本组合，不依赖终端自然语言输出。 |
| Claude Code | 共享 ACP + 官方维护、基于 Claude Agent SDK 的 ACP 入口 | 同时核验所需 CLI、SDK、入口和认证链；只装普通 Claude CLI 不等于该入口可直接启动。 |
| Reasonix | 共享 ACP + 自带入口 | 验证实际命令与协商选项，不凭旧版命令或其他同名产品的默认假设。 |

外部检索的 [Reasonix ACP 文档](https://github.com/esengine/DeepSeek-Reasonix/blob/main-v2/docs/ACP.md)、[Claude ACP 入口](https://github.com/agentclientprotocol/claude-agent-acp)、[Codex ACP 入口](https://github.com/zed-industries/codex-acp)仅是**版本校准线索**，不冒充本机实测。每个受支持版本须有握手、新会话、续跑、发送、取消、事件、权限的真实协议 fixture；版本未知或能力不满足的入口须明说，不借此把四家降级成 stub，也不悄悄安装未知版本。

#### 5.1.2 桥接发现与软件内安装

- 安装记录将厂商 CLI、驱动/桥接、运行环境分别标出，指出缺哪一个。仅看到 CLI 时不显示可运行成功；可打开软件内安装入口。
- 提供「安装 ACP 桥接」：显示厂商、来源包、固定版本、启动入口及本地落点，用户确认后装到 Coagents 自己的工具目录，不写厂商 CLI 的全局包目录、不自动执行安装脚本、不动厂商原有配置。可配套软件自己的运行环境，不拿它冒充用户装了厂商 CLI。
- 开源、可固定完整性且不需要额外私有授权的桥接可以由应用提供受控安装。需另认证的入口先说明前提；授权或登录交给该驱动正常流程，不能把本地软件误称成不需要本机认证的无账号远程服务。Claude 入口须验证能否复用现有登录，不读取或搬运其凭据；若另认证，明确提示，不能许诺装包后就可用。
- **已定：未验证可用就不保留新安装。** 暂存先核验固定版本、包/入口及运行环境；经用户授权后由真实入口做协议握手与可用模型确认，再提交安装。缺登录或认证未通过时先告知前置条件，不尝试绕过；能进入验证但失败时清理暂存，不把它留成新候选。无法证明确有可用模型，不把未验证的暂存升格成已安装候选。已有厂商 CLI 和另一份已可用驱动不受影响。不能承诺所有第三方桥接均一条命令装好；对不能安全自动验通的入口给前置步骤或外部手动路径，不越过认证。
- 验证成功后原子切换；失败和中断保留原有可用桥接。只升级或卸载由 Coagents 安装的驱动，运行中的任务引用时不得删除或替换，卸载后重探并保留角色绑定供用户修复。凭真实入口报告和本次新证据确认，不由历史成功、帮助文本或空响应宣布可用。默认配合用户当前已安装厂商 CLI；用户仍可手动填写路径与 CLI 类型。

#### 5.1.3 状态判定与绑定

- **已定：先看能否运行。** 驱动握手成功且运行依赖、入口和版本组合满足时是 `available`；程序可执行、版本可读，但缺可用入口/驱动时是 `pending-driver`；版本、运行时、必需入口的兼容或握手失败时是 `broken`。发现驱动时能力证据进入 `Caps`。不能因为曾经找到版本号就跳过入口的检查。
- 区分本次探测不证实与新观察到的确定不兼容：超时、临时取不到、旧安装与新候选不同，不能把陈旧成功当作当前可用，但可保留有来源的已知安装版本；用户明确删除了旧安装的可由新事实撤销。只有重扫未再找到时才标 `uninstalled`，保留上次路径、版本和模型；被用户删除的手动项和扫描消失分开处理。缓存已有可用版本时，不因新候选失败而删除它。若只能确认安装而不能替用户验证认证，界面按「已安装、待运行确认」展示，首次运行失败后写出真实原因，不声称已经完成一次任务。
- 选择器可见全部已登记实例（包括 `pending-driver`、`broken`），每项标状态；角色与成员可预先绑定，实际启动按 §18 校验。缺驱动提示直通安装入口，异常项提供重新探测或修复入口。角色里的 agent 字段是所选厂商实例的唯一 ID，不填 ACP 内部 boot ID 或会话 ID。按成员覆盖角色绑定，不再新增另一层厂商名称、可执行路径字段。

#### 5.1.4 模型候选与默认

- 模型列表属于**实际选定或即将选定的入口实例**，来自该入口实际提供的选择/会话配置。DeepSeek 原生与 ACP 不互借配置；静态清单只作明确标出来源的候选，不替 CLI 宣告一个实际默认。
- 用户可选「默认（跟随 CLI 配置）」，其 ID 为空；该实例有已校验的候选时，默认选择优先取实例明确报告的默认 ID。入口没有报告明确默认时，「新建时会选中的默认」取模型列表第一项（排除空值的跟随项）；此时只表达选择偏好，不写成「CLI 已报告第一项为默认」。用户明确点选的 ID 和原态直接跟随入口默认是两个不同记录。模型列表、默认或实例能力失效不能悄悄替换这个显式 ID。
- `Caps.ModelOverride=false` 时禁用非默认模型选择，并显示原因；未知能力不推测可用选项。模型探测失败仍保留空 ID 的默认项，不让普通发现或角色页阻塞。启动前发现的失效项、真实默认及「只是跟随入口默认」分开处理；已启动会话的固定值不能靠重选清单第一项替换，详见 §18.1。

### 5.2 打开工作区

- 选一个目录；v1 要求它是 Git 仓库（worktree 依赖 Git）。非 Git 目录只给 `git init` 提示，不提供无隔离执行，不直接改目录。
- 记住最近工作区列表（本地保存，无账号）。
- 工作区下可打开具体工作目录，并从这里新建或重新进入工作会话；会话打开后按其目录和固定群聊展示。角色的默认 CLI 和模型按 §10.1，不把全局默认混进已启动会话；工作区/全局设置供新会话或角色模板使用。扫描刷新可从工作区或设置发起。

### 5.3 建角色

三个内置角色出现在角色列表，可停用、改提示词、更换默认 CLI agent/模型；也可以新建自定义角色。**会话启动前的本次编组是独立选择，启动后不受模板编辑影响。** 可在设置编辑模板，不把它当作会话中的热切换入口。

| id | 名称 | 定位 | 沙箱 | 产出 |
| --- | --- | --- | --- | --- |
| `analyst` | 需求分析师 | 主 Agent：澄清需求、输出 spec、拆解工作包、定验收标准、终验 | `read-only` | `spec.md`、`questions.json`、`verdict.json` |
| `coder` | 代码编写者 | 按 spec 与工作包实现，提交到自己的分支 | `workspace-write` | 分支提交、`report.md` |
| `reviewer` | 代码审核者 | 只读审查某个 commit 快照，对照 spec 给结论 | `read-only` | `review.json` |

（“主 Agent”与“需求分析师”当前合为一个角色；仍属 §16 后续讨论，不是首轮驱动缺项。）

**每个角色默认 1 个成员，可增删成员**：成员是调度单位（见 §10.4）。例如给 `coder` 加两个成员 `coder-1`、`coder-2`（可分别绑定不同 agent / 模型），拆解出的两个工作包就会分给两个智能体并行完成；`reviewer` 也可以有多个成员，各审一部分后由引擎合并结论。

### 5.4A 打开目录、新建和复用会话

- **从工作目录开始。** 用户选定工作目录，从该目录的新建入口对话，创建会话时默认 role 必选（例如 `analyst`），只用于该会话，不改变其他会话。默认角色作为主对话的入口，其他角色由引擎按 §5.4 的流程编排，不能在对话中插入另一份角色。没有可用角色的模板或配置时给出修复入口，不绕过模板暗选一个默认角色。
- **只配置新会话。** 创建时可见已选默认 role、将启用的角色/成员、默认 CLI agent 和默认模型；各角色的默认 CLI 与模型先取自己的定义，成员能显式覆盖，其他角色缺失时不自动继承默认 role 的 agent/模型。创建前可编辑或替换一份合法模板，其他会话与 run 不变；模板在磁盘的修改不等于改变新会话已经启动后的规则。
- **模型随角色和成员预先定好。** 角色模板的 `agent` 与 `model` 缺省取全局默认/该入口默认，成员分别覆盖；新会话创建时展示最终值。若角色要靠同为只读的 `analyst` 完成主工作，其余角色仍可预设各自的实现与审核配置，不要求会话入口先指定一个可写默认 role；默认 role 只负责接收主对话。模型覆盖不符合入口能力时给出修复或使用受支持项，不把一个未选中的默认值塞进冻结快照。
- 全局角色覆盖与工作区/用户模板的修改，只在新会话选择模板时应用。允许删除或停用模板，不删正在使用该固定快照的会话历史；若仍有任务要执行，其冻结规则可独立解释，不因模板找不到而掰成别的角色。
- **规则一经启动就锁住。** 对话已开始后，选择器已是只读事实：改默认 role、切 CLI/模型、加删或重排角色、改成员或权限都不接受。看到旧配置、直接改配置文件、重开同会话或恢复运行，都不能绕过。改角色模板后，已有会话仍显示它们各自的固定规则；新会话才取用新模板，不自动在原来目录下另开一个会话。
- **只读可看，不改旧账。** 会话头展示锁定的默认 role 与编组。可在另一个只读的「角色模板设置」看当前模板，但不把它当作旧会话的规则；可用当前模板新建会话，旧会话留着。会话停掉、全部任务交付、报错或进入 `needs-human` 都不是解锁。要换默认 role 或增加角色，在新会话里做。
- **继续对话与换规则不是一回事。** 按同一工作会话继续输入可新增 run 并保留既有固定规则；规则涵盖角色编组、提示词、权限、默认 CLI/模型与成员持久配置。不代表任何后端自动保留全部对话上下文：它仍用本轮会话和实际续跑能力。只有触发同一角色的成员继续改时，才走已有的打回或续跑；运行或等待人工时，不为一条补充提示新开角色或切模型。打回计入的是工作包审查轮次，不因这条延续同一会话的规则而改变。
- **会话结束不销毁历史。** `completed` 是当前交付完成，不是规则解锁或再也不能提问。已取消的自动步骤不自动重启；后续续聊对仍可用的同一固定配置产生新 run 和 Step，显式取消仍生效。新建同目录会话是另一份独立的编排历史、调度/交付状态；不能继承旧会话的通过结论、轮次配额或残留执行锁。新建不能重置仍在进行或等待人工的旧任务，也不改变已有 worktree 的真正占用者；共用仓库/目录要按当前快照审计。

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
    loop 可并行工作包：按依赖、重叠和空闲成员调度
        E->>C: 分配工作包（各自 worktree / 会话）
        C-->>E: commit + report.md
        E->>R: 审该 commit（detached worktree 快照，只读）
        R-->>E: 收齐本轮所需分片，引擎合并结论
        alt 可打回（轮次未超 maxRounds）
            E->>C: 同成员 resume + issue 编号
        else 通过且在 auto 下成功发布
            E->>E: 核对范围，按 [merge].work 合入 mission
        end
    end
    E->>A: 终验（逐条 AC 对照 verdict.json）
    A-->>E: verdict
    E->>U: 终验结论；按 [merge].main 等待用户或确认合回主分支
```

要点：

- **需求不明确时由分析师提问**，问题结构化（`questions.json`），由 UI 询问用户，而不是分析师自问自答。
- **拆解必须声明文件所有权**（每工作包 owns 哪些路径）；引擎检查重叠，重叠的工作包排队串行，不并行。
- **工作包分给成员**：同一角色有多个 coder 成员时，引擎按「依赖就绪 + 文件不重叠 + 成员空闲」把工作包派给成员，一个成员同一时刻只做一个工作包；plan 可选指定 `assignee`，否则按成员顺序轮转。成员数是 1 就退化为串行。
- **多审员分片**：reviewer 有多个成员时按工作包或 AC 分片分配，各出各的 `review.json`，引擎汇总成 `reviews.json`；任一 blocker 即 fail。
- 是否重审取决于上轮结论：没有 blocker 的已审分片不因同一份已审快照重开；出现修复提交或审查对象改变，不能沿用旧的 `pass`。后续仅重审仍未消解 blocker 的覆盖范围，其他未受影响分片保留可追溯的原结论；判责、收齐和轮次依 §11.1，不能用一份新摘要伪装补审。
- **审查对象是 commit 快照**（相对已审基点的 `base...head`），不是工作区未提交改动。审查不替代构建、测试、所有权审计或发布检查。
- **打回 = resume 该写成员的同一个会话**：保留它“为什么这么写”的上下文。每条 issue 有 id，打回提示只需引用“处理 B-1、M-2”。
- **收齐本轮通过后按配置合并**：`[merge].work = "auto"` 由引擎把通过的具体提交 `--no-ff` 合入 mission；仅手上一个快照或未收齐分片不能算通过。`manual` 留有「待验收」等用户点。越出工作包 owns、冲突或无法确认发布保留全部修改 → 停下，标 `needs-human`。
- **超限交人**：同一工作包打回超过 `maxRounds`（默认 3）仍未通过，run 进入 `needs-human`，由用户决定继续、改需求或放弃。

### 5.5 运行页动作

取消先请求实际入口取消，随后回收所属进程；不能抢回或尚未应答的，状态明确表示尚未真正停下，不能开启共享写者的新任务。没有可靠暂停/恢复能力的入口不显示可保证续上的「暂停」。手动打回可针对已提交且可指定的工作包提交：对当前最末或已接受但尚未发布的版本给出明确处置，先取消尚未了结的在途写者和达到本次人工打回门槛的旧审分片；未完成的审查不产生结论，确认旧写者停止后才从原写成员 resume 修改。若所打回的版本已经发布，新建修正提交并保留历史，不能删改原 mission。保留旧提交、审查结论与已发布进度，不伪称重写历史；人工打回不消耗自动轮次，之后仍按一次实际自动判决 fail 计一次。手动「通过」仅确认准入已有有效审查和闸门；越过缺片或过期审查需要显式的人工审查复核，不能冒充自动通过，仍不越过所有权、快照和合并校验。
- 合并由配置和用户确认约束：`work` 管进入 mission，`main` 管合回主分支。按实际能力显示或禁用操作；取消后是否可续跑由真实会话支持与工作树状态决定。

## 6. 系统架构

```mermaid
flowchart TB
    subgraph App["Coagents（Go 桌面；按需配套本地驱动）"]
        UI["UI 层<br/>mygo-antdesign 信号驱动"]
        ENG["Engine 调度器<br/>状态机 · 轮次 · 打回"]
        ROLES["角色库<br/>内置 go:embed + 用户覆盖"]
        STORE["运行与配置库<br/>平台数据 run + 全局 ~/.coagents"]
        WT["Worktree 管理器<br/>git worktree"]
        RUN["Runner + 驱动<br/>探测 · 生命周期 · 事件归约"]
        UI <--> ENG
        ENG --> ROLES
        ENG --> STORE
        ENG --> WT
        ENG --> RUN
    end

    RUN -->|"spawn / resume（cwd 固定）"| DSH["Agent CLI 子进程<br/>dsh --profile headless --json"]
    DSH -->|"原生 JSONL 或 ACP JSON-RPC"| RUN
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
| Runner | 进程生命周期、事件归一化、驱动选择与缓存接入 | 业务判定 |

### 6.2 代码结构（计划）

```
cmd/coagents/            # 桌面入口
cmd/coagents-cli/        # 无界面运行（CI / 调试 / 测试引擎）
internal/ui/             # mygo-antdesign 视图
internal/engine/         # 调度器、状态机、run/step 模型
internal/roles/          # 内置角色（go:embed）、覆盖、自定义
internal/agent/          # Agent 接口、Caps、Event、注册表、探测
internal/agent/dsh/      # DeepSeek Harness 原生适配器（v1）
internal/agent/acp/      # ACP 诊断与执行能力（首轮，版本化 fixture）
internal/driverinstall/  # 校验、原子安装与卸载 Coagents 自管的桥接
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

这是整个项目最重要的边界：**上层只执行统一驱动契约，不认具体 CLI 或协议方言**。

**已定：驱动拥有探测和执行；扫描层只协调候选、并发、限时和结果。** DeepSeek 原生与共享 ACP 是两份真实实现。旧的无参 `Agent.Probe(ctx)` 不再保留；驱动探测走统一入口，不让扫描包解析各家的帮助文本。

### 7.1 Go 接口

```go
// Agent 是一个本机编程智能体后端的适配器。
type Agent interface {
    Name() string
    // Run 执行一轮：新会话（SessionID 为空）或续跑（SessionID 非空）。
    Run(ctx context.Context, req Request, ev chan<- Event) (Result, error)
}

// Discoverer 是驱动的发现/探测能力。扫描层只传定位条件并调度，不解析厂商输出。
type Discoverer interface {
    Probe(ctx context.Context, req ProbeRequest) (ProbeResult, error)
}

type ProbeRequest struct {
    Path       string   // 用户指定路径或已装实例；优先于自动候选
    Candidates []string // 注册表声明与扫描层去重后的定位条件
    Entry      string   // 要实际核验的 CLI、协议入口或指定驱动安装
}

type ProbeResult struct {
    Found     bool
    Path      string
    Version   string
    RuntimeOK bool
    Status    AgentStatus
    Entries   []EntryInfo // CLI 与每个实际入口分别校验，不只核验发现用的那个
    Models    []ModelInfo
    Caps      Caps
    Err       string     // 缺失、不兼容、超时的诊断，不存凭证
}

type EntryInfo struct {
    Kind       string // cli | native-dsh | acp；安装来源及所选版本可追溯
    Version    string
    Exec       string // 实际入口；不把 ACP 选项当原生命令
    Required   bool   // 缺必需入口不可宣称可运行
    Compatible bool
    Missing    []string // 对应版本缺少的 SDK、运行时或桥接
}

type ModelInfo struct {
    ID        string // 入口可接受的模型值；空 = 跟随 CLI 默认
    Name      string
    IsDefault bool   // 仅当入口明确报告时成立
    Source    string // probe | static
}

type AgentStatus string
const (
    AgentAvailable     AgentStatus = "available"
    AgentBroken        AgentStatus = "broken"
    AgentPendingDriver AgentStatus = "pending-driver"
    AgentUninstalled   AgentStatus = "uninstalled"
)

type Request struct {
    SessionID string        // 空 = 新会话；非空 = resume（Cwd 必须与创建时一致）
    MemberID  string        // 角色成员 id（会话、worktree、outbox 归属）
    Cwd       string        // 工作目录（该成员自己的 worktree）
    Prompt    string        // 本轮用户/引擎消息
    Role      RoleSpec      // 角色提示词与策略（适配器决定怎么注入）
    Schema    json.RawMessage // 可选：结构化输出 JSON Schema
    Sandbox   SandboxPolicy // read-only | workspace-write | full
    Approval  ApprovalPolicy // never | ask；ask 无交互入口不能默批，停止并引用实际能力
    Model     string        // 空 = 用 CLI 自己配置好的默认模型
}

type Result struct {
    SessionID string
    Final     string
    ExitCode  int
    Err       error
    ErrKind   ErrKind // 驱动分类；仅实际识别的 session-expired 可自动冷启，未知不猜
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
| `Resume` | 无法续会话：打回交人，由用户选择冷启动重做并靠 handoff 重建上下文，不伪称记得原会话 |
| `OutputSchema` | 在提示词里要求输出 JSON，引擎从 `Final` 提取并校验，失败重试一次，仍失败判 fail |
| `Sandbox` | 不能映射只读等角色约束则停止；detached worktree 与事后审计保证可查、可发现，不等于沙箱能阻止影响 |
| `ModelOverride` | 角色上的“模型覆盖”置灰，统一用 CLI 默认 |
| `IntermediateAsk` | 不能承载交互式提问时，由角色在 `Final` 里输出 `questions.json`，等用户后另起适配步骤 |

### 7.3 DeepSeek Harness 原生适配器

- **命令面有两个谱系**：官方 headless 文档是 `dsh --profile headless ...`；上游仓库另有 `deepseek exec ...` 一脉（含 `resume <session-id>`、`--output-schema`、`--sandbox`、`--ask-for-approval`、`--image`、`--add-dir`、`--ephemeral`）。适配器启动时用 `--help` 探测能力位，探测不到就报“该版本不可用”，不做猜。
- 已验证存在的能力：`--json`（stdout 输出 JSONL：`session` 开头，中间 `status/text/thinking/tool_call/tool_result`，`final` 收尾，轮次外失败有 `error`）；`--session-id` 续跑（同 cwd、未知 id 直接失败、单会话同时仅一进程、拒绝跨 cwd 续跑）；退出码 0 完成 / 1 中止出错。
- **版本锁定**：已知 `@deepseek-ai/dsh` 最新为 `0.3.0-rc.4`，上游明示 RC 会破兼容。CI 里对实测版本录 `--help` fixture，升级必须有人工确认。
- **截断提醒**：中间事件字符串约 8 KiB 上限（带 `truncated`）；完整内容以 Trajectory 或我们自己的 `outbox` 文件为准。UI 长文本需要分页/折叠。
- **判定不依赖解析散文**：审计结论走 `--output-schema`（若检测到支持），否则提示词 + JSON 提取 + 校验（见 §11）。

上述命令面是待验证线索，不能据此指定真实版本或用帮助文本拼出能力。实现分别实测各入口对「会话不存在」的区分，不能把普通执行失败或退出码归成可冷启动的会话失效。

### 7.4 共享 ACP 驱动（首轮）

- 用**一个** [Agent Client Protocol](https://agentclientprotocol.com/get-started/introduction) 客户端（JSON-RPC 2.0 over stdio）接入首轮 Claude Code、Codex、Reasonix。每个厂商入口有固定配置和真实握手；不假定同厂商不同版本等价。
- 覆盖 `initialize`、`session/new`、`session/prompt`、`session/cancel`、`session/update`，`session/request_permission`、`fs/read_text_file`、`fs/write_text_file`、`terminal/*` 等依据协商与实际请求处理。续跑、模型/模式等只用该版本实际提供的途径和会话选项，不凭版本号猜实验接口，也不靠解析 slash 命令的自然语言回应猜可选模型。
- 工具权限不能由提示词替代。没有实时入口时，`never` 不得自动发批准，`ask` 无人回答就暂停/报无法满足。`session/cancel` 只算发出，进程与工具停止须证实或明确未证实，不能占着写者锁继续跑。
- ACP 不保证所有厂商 flags，尤其不保证原创的 `--output-schema`；按实际协商和 §7.2 降级。工具、stream、续跑、审批、模型覆盖相互独立，不能用一个大布尔位替代。原生与 ACP 的能力及版本分开记录。

### 7.5 适配器守则

1. 不解析自然语言散文判断成败；信退出码 + `final` + schema；语义判断交给角色本身。
2. 进程管理：`exec.CommandContext` + 显式 `Cancel`/`WaitDelay`，取消必须杀掉整个进程树（POSIX 进程组 / Windows Job Object 或 `taskkill /T`）。
3. Windows 不弹黑窗（`CREATE_NO_WINDOW`）；路径用 filepath，不手拼分隔符。
4. stdout 用 Reader 或带显式上限的读法，单条事件可超过 1 MiB，不用 64K 默认 Scanner 截断。
5. stderr 单独收集并截断入库（可能含推理与敏感路径）；不要把 stderr 和 stdout 混在一起喂日志。
6. 驱动不持有跨任务的可变全局状态；探活/驱动信息按实例和版本缓存，设置页「重新探测」与安装变化可以失效。

软件不读取厂商凭证文件；只由 CLI 按既有登录工作。允许对已声明接口做只读配置解析时，不碰可能的认证字段；ACP 的认证入口如需用户授权，仅在真实流程中提示。发现和软件内安装都以校验、使用实际入口为准，不以注册表有名字算成功。

## 8. 会话、记忆与文件

### 8.1 三层记忆

| 层 | 存在哪 | 管什么 | 丢了怎么办 |
| --- | --- | --- | --- |
| 会话 transcript | CLI 自己（如 `~/.dsh`） | 这个角色的“手感”：写过什么、为什么 | 由 handoff 文件重建上下文，冷启动继续 |
| 运行记录 | `<运行数据目录>/runs/<run-id>/`（§14.1） | 可审计：提示词、事件、退出码、判定、轮次 | 我们的真相源，不依赖任何 CLI 的库格式 |
| handoff 文件 | 见 8.3 | 角色之间的契约：spec、review、verdict、report | 丢失即任务失败，每个文件都落在 run 里 |

### 8.2 sessionId 与 cwd 成对存档

- run 记录里每个 Step 存 `{roleId, memberId, agent, driver, sessionId, cwd, promptHash, round}`，驱动含实际入口、版本、协议及权限/模型能力。
- 每个**成员**一条独立 session，互不共享；同角色不同成员之间不 resume 对方会话。
- resume 必须原 cwd；成员工作目录一经创建不移动。工作区被移动时不能把旧 session 挂到另一路径续跑，交人处理。
- 同一 session 同时只允许一个进程（dsh 会拒绝；我们自己也加 per-member 互斥锁）。
- **已定：只有入口明确报「新会话不存在或已过期」才自动重建。** 告警后注入权威 handoff、必要 notes 与最新审阅意见并标冷启动；跨 cwd、认证/权限、依赖、工具、取消或未知类型失败都停下，不进入自动重建。不得从错误文本猜测会话过期，不能重放可能已经写过的请求。

### 8.3 handoff 的落点与同步

- **权威副本**在 `<运行数据目录>/runs/<run-id>/handoff/`。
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
| `review.json` | reviewer 成员（各自） | Engine、对应 coder 成员 | 见 §11；收齐本轮分片才汇总为 `handoff/reviews.json` |
| `verdict.json` | analyst | Engine/UI | 逐条 AC 的通过/未通过核对 |
| `notes.md` | 任意成员 | 后续轮次 | 硬事实（约定、坑），防止会话丢失后失忆 |

## 9. 隔离：worktree 管理

- 每个 run 一个 mission 分支：逻辑名 `coagents/<run-id>`，实际 `refs/heads/` 分支名为 `coagents/<run-id>/mission`（从工作区当前已验证 HEAD 拉出）。这样避免与成员分支形成 Git ref 目录/文件（D/F）冲突，同时保持普通分支语义（`git branch --show-current`、checkout、push 正常）。成员叶子名保留字 `mission`（不区分大小写）禁用。
- 每个**写成员**一个孤立 worktree + 分支：`coagents/<run-id>/<memberId>`，路径 `<repo>/.coagents/worktrees/<run-id>/<memberId>`。一个角色多个成员时，就是多个 worktree 并行。
- 审查在**detached worktree** 上签出目标 commit（`git worktree add --detach`），从文件系统层面保证审的是快照而非半成品；多个审员各签各的，互不影响。
- 合并策略（工作区级 `[merge]` 配置，run 启动前可在 UI 改）：

```toml
[merge]
work = "auto"     # auto（默认）| manual：审查通过的成员分支 → mission 分支
main = "manual"   # manual（默认）| auto：mission 分支 → 工作区当前分支
```

  - `work = "auto"`：审查无 blocker（且引擎确认改动未越出 owns 范围）即由引擎 `git merge --no-ff` 合入 mission。**冲突不自动解**：停在该工作包，标 `needs-human`，附冲突文件列表。
  - `work = "manual"`：通过的具体提交进“待验收”，用户点合并才进 mission；不因自动审查通过就放行后包。手工合并必须具名确认后包仍以该提交有效；若必须重新整合，对新的合并结果重新核验后再放行，不拿旧的通过票授权新变动。
  - `main = "manual"`：终验通过后由用户决定是否把 mission 合回工作区主分支（工作区脏或当前分支不是 mission 起点时直接拒绝并说明）。
  - 每次合并（含失败）追加一条 `merge` 事件到 `events.jsonl`：源分支、目标分支、commit、结果。
- **已定：重叠路径按提交 → 通过 → 发布放行。** 后续写包只在前包通过并出现在 mission 后取快照，基于最新 mission 做自己范围的改动，保留先前成果；不能从旧快照整棵回写。目录范围包含后代，新增文件、删除、改名两路径、符号链接别名与重命名变化都计入。存在重叠与依赖就排队，`manual` 未得到用户合并确认则不开始被阻塞的写者。冲突或越界停下交人，不重放已经被覆盖的写入。
- 清理：run 完成/删除且无任务占用时才 `git worktree remove --force`；保留含已审任务的 mission/候选提交和恢复需要的对象。默认保留 mission，成员分支按保留策略清理；清理不删运行审计。
- 边界：Windows 长路径、CRLF 自动换行（仓库级 `.gitattributes` 建议）、符号链接。非 Git 工作区不执行（§5.2）。

## 10. 角色系统

### 10.1 角色定义格式

角色定义用 §5.1.3 选择的厂商实例 ID；`model` 是有效模型 ID，空表示真实默认选择。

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
# agent = ""                  # 可覆盖角色绑定；空 = 角色所选实例
# model = ""                  # 可覆盖；空 = 所选实例的默认，不继承另一实例的模型 ID

[[member]]
id = "coder-2"
agent = "codex"               # 对应 agents.json 中的唯一实例 ID；四家均可跨厂商混编
```

### 10.2 内置、覆盖与版本

- 内置角色用 `go:embed` 打进二进制（analyst / coder / reviewer）。
- 优先级：工作区覆盖 > 用户级覆盖（`~/.coagents/roles/<id>.toml`）> 内置。
- UI 对每个内置角色显示「已修改」和「恢复默认」；恢复即删除覆盖文件。
- 角色的最终 prompt（含 hash）、沙箱/审批、schema、成员分工、候选模型与实际默认随 run 快照冻结；历史续跑可按该 run 自身的快照解释，不在原 run 中换成后来修改的规则。审计可读，去掉身份/凭证后回放，不用真实模型重放已审计结论。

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
- **成员可以不同 agent / 模型**：TOML `[[member]]` 逐项覆盖；首轮四家均已可运行，同一角色可跨厂商混编（如 coder-1 用 DeepSeek，coder-2 用 Codex ACP）；也可使用同一家人的不同实例。成员覆盖模型时按该实例校验。
- **工作分配**：
  - `coder` 成员：领取 `plan.json` 的工作包；一个成员同时只做一个；依赖未就绪或文件与在跑工作包重叠时排队；`assignee` 可指定成员。
  - `reviewer` 成员：按工作包或 AC 分片审；引擎收齐本轮所有在任务所需分片才汇总 `reviews.json`，任一 blocker → 该工作包 fail。后续提交只复核仍有 blocker 的分片。调度取消不算结论，补一个独立审查，不能据此放行。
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
- 引擎校验：JSON 语法 → 字段齐全 → id 唯一 → `fail` 至少有一个 blocker（否则按 `pass` 处理并记一条告警）；不把角色语义交给 JSON 提取器决定。
- 校验失败：用同一 session 请它「只重发合法 JSON」（一次）；仍失败按 `fail` 处理且 `needs-human`。
- `verdict.json`：`{"items":[{"ac":"AC-1","pass":true,"evidence":"..."}],"overall":"pass|fail"}`；每条 AC 有判定，`overall` 与条目一致，缺项交人，不允许空结论被当通过。

### 11.1 收齐闸门、打回与轮次

- **已定：收齐本轮所需结论再决定。** 还没收到某分片时不能将其视为通过；非 blocker 问题可随报告留给下一轮，不因此自动阻止发布。若某审员失败/取消导致分片缺失，补审或交人，不把「尚未看到 blocker」当 `pass`。
- 集中闸门判断前，引擎确认该审对象确为待审提交、分片覆盖其范围内验收点，尊重每个成员的实际并发锁；审员只读、不发布代码。
- **轮次按一次实际判 fail 的交还计数**，不是按审查请求次数。同一工作包第 `maxRounds`（默认 3）次打回为上限；下一次通过的提交可停，再出现需要打回时如已无额度立即 `needs-human`，不会再派第 4 次自动改。一个工作包失败不把所有无关包重做。
- 打回提示明确对象（该写成员）与汇总结论的 issue ID，再审视的是新 `base...head`；保留各轮结论、快照与实际提示词。无效协议输出仅重发修正不冒充又改了一轮代码；用户接手、取消等不算自动轮次。

## 12. 协议选型

| 协议 | 管什么 | 与本项目的关系 |
| --- | --- | --- |
| **ACP**（Agent Client Protocol，Zed 发起，Apache-2.0） | 客户端 ↔ 编码 Agent CLI 的会话协议，新建/加载或其它协商方式不同，核心走 JSON-RPC 2.0 over stdio；远程传输不在首轮目标 | **首轮采用**：共享 ACP 驱动覆盖首轮三家；DeepSeek 首轮原生适配；其它厂商和未来的 ACP 入口需各自校准 |
| **MCP**（Model Context Protocol，Anthropic，2024-11） | Agent ↔ 工具/数据（纵向） | 不替代编排层；角色用到 MCP 时由 CLI 自己挂，我们不中转 |
| **A2A**（Agent2Agent，Google 2025-04 发布，捐 Linux Foundation，2026-03 v1.0，2026-08 并入 AAIF） | 远程 Agent ↔ 远程 Agent 的发现与委派（Agent Card、任务生命周期、流式、artifact） | v1 不用；将来支持“远程 agent 当角色”时加 A2A 客户端 |
| IBM 的 ACP（Agent Communication Protocol） | 早期 agent 间协议 | 已并入 A2A；注意与 Zed 的 ACP 重名 |
| AG-UI（CopilotKit 主导，2026-09 发 1.0） | Agent ↔ 前端 UI 事件流 | 本项目是原生 Go 桌面 UI，不用 |
| AP2 / A2UI | 支付 / Agent 生成界面 | 不涉及 |

结论：**ACP 是“驱动本机多种 CLI”的答案；A2A 是“未来接远程 agent”的答案；MCP 是 Agent 自己的事，我们透传。**

## 13. UI（mygo-antdesign）

- 技术约束：mygo-antdesign v2 是 MyGo 桌面控件库（保留模式 + 信号），**不是 Web**；要求 Go 1.27.3 及以上、MyGo v1（当前 beta）；v2 仍是 rc，API 可能在正式版前变；Linux 需要 X11/Wayland 库与 CJK 字体；沙箱无显示器，窗口只能在用户本机验证。
- 页面：
   1. **工作区与会话**：最近工作区、目录选择、工作目录下的会话创建/列表。可查看可用实例状态；0 家可运行时提示，不伪装成可运行。
   2. **角色模板**：内置三个 + 自定义；预选新会话配置，支持更换实例/默认模型、成员覆盖、改提示词/恢复、schema。浏览正在使用的会话时只显示其固定选择，不展示可编辑下拉；缺项原因可见。
   3. **运行**：见 §13.1；默认 role 与固定编组显示为只读；操作按能力、当前固定规则和状态出现/禁用，不提供会话内切角色/模型。
  4. **设置**：四家及已有实例、状态/版本、模型数、单家重探、整批重扫、手动填路径与 CLI 类型、缺依赖说明；安装/升级/卸载软件自管桥接；数据根说明与语言。安装是显式用户操作，已在应用内显示；超时只用于探测命令。
- 线程：Engine 的事件经 channel 交 UI；**MyGo 信号能否跨 goroutine 写入待实测**，不确定就由一个 UI 收件循环统一写。
- 长列表用虚拟滚动；diff 先做 unify 文本着色，后续再做双栏。

### 13.1 运行页：微信群式群聊主视图

**一个工作会话是群聊，可承载多次 run。** 工作目录决定入口；顶部显示目录/会话名、锁定的默认 role 和全成员头像条。可按当前 run 显示状态（空闲 / 工作中 / 等待回答 / 失败 / 完成），不能把已结束 run 的「完成」当成整个会话终态。中间是按时间排列的气泡流，明确标注每次 run 的归属；底部是输入框与快捷动作。视觉与交互对齐微信群：圆角气泡、头像、发送者名、时间、长消息折叠。

**谁在群里说什么**

| 发言者 | 群聊里展示什么 | 形态 |
| --- | --- | --- |
| 用户 | 任务原文、对 `questions.json` 的回答、追加指令 | 普通气泡（“我”的一侧） |
| **主智能体**（`analyst` 的 lead 成员） | **全部文字内容**：澄清提问、`spec` 正文、拆解与分派说明、终验结论、给用户的提示；不省略摘要 | 长气泡：标题（如「spec.md · 第 1 版」）+ 自动折叠（> 6 行或 > 600 字默认收起，显示前 3 行 +「展开」）；代码块/表格各自可再折叠 |
| 其他成员（`coder` / `reviewer` 的各成员） | **只发结果摘要**：如「工作包 WP-1 完成 · commit abc123 · 2 个文件 · 自测通过」「审查未通过：1 blocker、2 minor」「打回第 2 轮：处理 B-1」 | 短气泡 ≤ 3 行 +「查看详情」入口；气泡本身可折叠成一行状态 |
| 系统 | 安装缺失或驱动不可用、跳过扫描、状态变化、轮次打回、合并结果、冲突、超限交人 | 居中的灰色小字条，可折叠，不占篇幅 |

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
- `feed.jsonl` 的任一非空行解码失败即视为日志损坏并报错，不静默截断为已确认前缀；损坏日志拒绝续写，需人工修复后才能继续追加（崩溃留下的坏尾行同样显式报错，不猜测其为未提交消息）。
- 交互卡片：`questions.json` 渲染带选项/输入框，回答追加用户消息；`review.json` / `verdict.json` 渲染结论卡片，附打回/通过/合并入口，按权限和 `[merge]` 配置约束。待答或等待人工的动作有可追踪状态，不重复提交同一回答。群聊每张卡片绑定到 run 记录中的具体对象，不以界面文本自行触发状态变化。
- 底部输入框（v1）：主智能体空闲时给下一轮指令或补充，任务运行期间有排队含义，不冒充实时插话。成员运行中不直接改其会话：走详情中的打回/重试或交主智能体，需要真实运行中交互入口另行协商。ACP 只是接入协议，不自动承诺该能力。

## 14. 持久化、恢复与三端

### 14.1 数据目录（已定）

全局配置固定在用户主目录的 `.coagents/`（下文 `~/.coagents/`，三端同规则）。包括 `agents.json`、`roles/`、`workspaces.toml`、界面偏好，以及由应用自管的驱动和工具环境。**配置只有一个全局根，不随平台迁移；运行数据使用各平台各自的数据根。** 各 CLI 自己的配置仍归各 CLI，发现和桥接安装不写入那里。

| 内容 | Windows | macOS | Linux |
| --- | --- | --- | --- |
| 运行数据（含 runs） | `%APPDATA%\Coagents\` | `~/Library/Application Support/Coagents/` | `~/.config/coagents/` |
| 配置、缓存、自管驱动 | `~/.coagents/` | `~/.coagents/` | `~/.coagents/` |

run、工作树副本和候选提交归运行数据根；恢复所需的快照和引用在运行目录中可追溯。工具自身可以另有依赖缓存，但不存 Coagents 业务状态。打开工作区后 `.coagents/worktrees/` 属于该仓库，清理它不能影响运行审计。

**run 目录布局**

```
runs/<run-id>/
  meta.json          # 任务、状态、plan、轮次、工作会话/恢复目录绑定、角色/成员/驱动快照、merge 配置、工作区身份
  feed.jsonl         # 群聊消息流（消息级，UI 主视图用；可重放恢复）
  events.jsonl       # 追加写：所有 step 事件与 merge 事件（带 stepId/roleId/memberId，仅内部事件）
  prompts/           # 每个 step 的实际提示词全文
  handoff/           # 权威副本：spec.md, plan.json, reviews 汇总, verdict.json,
                     #   members/<memberId>/{report.md, review.json}
```

**崩溃恢复**：启动扫描未完结 run；`running` 的 step 标 `interrupted`。不自动续跑，用户显式选同会话续跑或重跑；实际会话已明确失效可走 §8.2 的冷启动，其他原因交人。核对工作树及已提交结果后继续，不重复发布已生效的合并，不假定一次未获成功确认的写入没有发生。快照不跟后来修改的角色/合并策略变；缺原 cwd、驱动/会话快照时说明原因，不凭当前目录重挂。回放是历史审计，恢复是新操作。

**三端**：Coagents 自身纯 Go、无 cgo（UI 库承诺可交叉编译）；CI 覆盖 Windows / macOS / Linux 构建与核心包测试；`git` 是运行时依赖；四家 CLI 由用户安装或指定，缺少桥接可走 §5.1.2，外部入口的运行依赖由对应驱动核验，不把任一家的旧 Node 下限当成四家通用前提。发布物可配套本地驱动，但它们实际需的运行环境单独标注。

## 20. 实现落地的接口校准说明（不改变既定产品规则）

本节记录实现过程中经本机只读实测确认的协议与物理边界事实，不改变 §1–§19 的既定规则；对应细节也见 `docs/contracts.md`。

- **DSH 原生入口 0.3.0-rc.4 实测命令面**：`dsh --profile headless` 支持 `--json`、`--session-id`、`--permission-mode`、`--approval-policy`（ask/never）、`--add-dir` 与 `-`（从 stdin 读 task），不支持 `--model`、`--output-schema`、`--sandbox` 或 `resume <id>` 子命令。驱动把用户 prompt 作为 stdin（argv 末尾固定单参数 `-`）传入，避免 Windows `.cmd` 的 `%*` 引号/多行/环境变量展开与参数注入。沙箱只能通过调用方显式声明且入口 help 已确认支持的 `--permission-mode` preset 映射执行，未声明时拒绝运行而不猜 preset 名。0.3.0-rc.4 对未知 `--session-id` 输出无 `code` 字段的 error message + exit 1，驱动不从散文推断 `session-expired`（fail-safe 交人）。
- **ACP v1 模型配置**：模型覆盖通过会话响应的 `configOptions`（`category: "model"`）发现，并以标准 `session/set_config_option`（`{sessionId, configId, value}`）设置；不使用已移除的实验 `session/set_model`。模型目录与 `Caps.ModelOverride` 分开判断。
- **mission 分支 ref 命名**：为避免与成员分支 `coagents/<run-id>/<memberId>` 形成 Git ref 目录/文件冲突，mission 普通分支物理名固定为 `coagents/<run-id>/mission`（见 §9），仍是 `refs/heads/` 下的普通分支。
- **不可变快照与跨重启屏障**：会话快照文件按内容 SHA-256 寻址不可变写入，以 `meta.json` 原子替换作为冻结提交点；写域 tombstone 与预留意图持久化，跨重启/新会话保留，放弃等待只记录人工决定不释放 tombstone。

## 18. 启动与历史规则

- run 启动前一次性校验：绑定实例、驱动/协议入口、所需版本和运行依赖、成员实际模型、工作区 Git 状态和配置格式。绑定失效/未安装列受影响成员并拒绝，不换厂商。**显式模型 ID 经当前入口证明已失效，且有可无歧义解析的真实默认，才告警回退到那个默认并记录实际发送值，不改原选择；入口无法识别、模型目录不支持覆盖、或真实默认无法定出时停下交人，不取任意清单第一项补位。** 保持原态是入口跟随默认的，不以另一入口默认替换，见 §18.1。run 启动后冻结角色、成员、模型默认解释、权限、驱动版本与合并策略；已存提示词/角色快照。缺失的授权或一次运行失败不能靠自动换驱动掩盖。
- 角色/成员编辑只影响新会话；同一会话后续 run、打回和恢复都沿用原规则，不启用临时试跑。用户从历史恢复时以固定规则为准，保留原提示词 hash、快照和已授权动作；不能因历史配置仍在而被强行改到当前模型，也不能为了恢复而借用新角色权限。若当前驱动版本已不满足固定规则，需明确报出并交人确认，不悄悄升级或替用户改变原上下文。
- 所有状态迁移仍由 Engine 序列化；结果先可靠持久化，再通知 UI。长任务、独立运行的驱动和写入不依赖界面正在前台。敏感诊断不落凭证；stderr 可能含敏感路径/推理，按策略截断并只作诊断，不作为运行控制指令。

### 18.1 工作会话与不可变编组

- **形成会话快照。** 在工作区选定工作目录，选择默认 role，显式核对默认 CLI/模型、编配角色和成员。有首次有效输入或执行启动时，持久化工作会话的身份、选定目录和编组，并固定下首个 run 的规则；后续 run 用同一编组与规则，不能借续聊重置。默认 role 的当前进程 sessionId 属于后端运行状态，不参与快照身份。启动前取消不会产生已锁定的会话状态。
- **三层不能混写。** 角色模板（全局或工作区/用户覆盖，可改）→ 新会话创建时的选定编组（创建后可改，尚未启动）→ 会话启动后的冻结快照及对应 run 规则（包括后续打回、取消、继续提问和重启恢复）。全局配置、模板、上次选择、新 run 的执行设置都不能改写会话的快照；同一会话后续 run 的模板取值仍来自自身冻结编组。先前的 run 规则随 run 审计；受固定编组约束时，改变 role、模型、成员、权限或规则仍无入口。
- **模型默认变更不改已选值。** 新会话取用户选值或 §5.1.4 的选项和已核验有效实例。显式值不会被 CLI 改默认而替换，不改原态。原态是「跟随 CLI 默认」时由同一指定入口解释默认；入口身份或 CWD 等前提不匹配时，不把解释权交给新厂商或新入口。同入口版本升级改变了内部默认，后一 run 记录实际发送值；不写成改过用户显式 ID。修订规则和修复环境分开，不能用驱动修复改变已冻结的值。
- **入口默认与外层模型选择分开。** 同一会话后续 run 若为授权「入口自己解析默认」的原态，入口可按原模型配置重新解释；选用哪个模型属于该 CLI 的内部行为，不是由 Coagents 再下模型覆盖参数换一个。若外部实际生效模型改变，记新 run 的实际结果；不能拿它替换用户明确保存的模型 ID，也不能把运行中的覆盖选项当成改动默认的接口。该语义不能通过时停在原配置不可用，不用新清单第一项替代。
- **禁止变更不等于伪造已发请求。** 识别模型请求里的冻结身份，应用层的切换、加入角色、修改配置动作拒绝并返回当前冻结值；已有进程所获得的允许工具/权限按既定捕获政策。外部 CLI 自己接受自己的 slash 命令时，不把 UI 隐藏当成它必然被阻止，也不让该变化成为回流的新策略；需要隔离这种命令就明确使用已验证的限制入口。改变模型/角色不能通过让模型自由调用“重配”工具生效。
- **不能跨的边界。** 用户不通过选择器改，工具动作、打回提示/自动回退会话、再次按 Enter、旧界面、页面刷新、自动恢复也不能。被取消且续跑实际可用时用原会话；会话/启动身份无法确认或后端入口已经改变，不得把无上下文的冷启动当作同一个已锁编组运行的自动变体，即使只有驱动版本变化也交人。需要新建就由用户明确另选默认 role 等；不能在没有准入的假新建入口里换模型。
- **新建和原会话并存。** 只有用户显式创建的新会话可用新角色/模型/成员组合；旧会话保持原样，正在运行的任务不因新建被改绑。若继续执行同一个底层任务必须改规则，保持旧会话等待，不含混地以新配置顶替。worktree 的独占、旧包发布与普通新任务共存依 §9；不得让新会话覆盖旧任务写域或资源锁。
- **已定：允许用户指新位置，验证后恢复原工作会话。** 崩溃或重启发现旧 worktree/工作目录缺失或路径迁移，可以先保住原分支提交、冻结编组和恢复记录。用户明确给出可访问的新路径；应用验证新目录不侵犯当前写者、无未确认覆盖，核对正确的 Git 仓库/分支的确切已记录提交，并审阅纳入的未提交文件；已有父目录/检出不自动占用。无法证明是原工作时停住交人，旧位置消失不等于这块工作删除。核验后把新目录记作该会话之后的恢复位置，不默默继续按旧 cwd 发请求，不改变冻结 CLI/模型/规则，也不凭路径迁移证明后端 session 仍可用。
- 若原后端明确指出会话已失效，按原冻结规则在新位置冷启并注入原 handoff；原后端仍声称能续原 cwd、但实际位置改变则不能强挂或猜它是失效。需要原 resume 的后端交给用户决定新会话/重跑或外部恢复，不把同一冻结规则的冷启冒充原会话上下文。空闲的未提交工作不能视为业务失败，也不以强制删除当作恢复成功。

## 19. 验收与实现顺序

- **首轮端到端验收：** DeepSeek 原生，以及 Claude Code、Codex、Reasonix 的 ACP 入口，在真实受支持版本上都能启动任务、读事件、续跑、取消和按协议能力执行权限；工具请求不能绕过角色只读/审批规则。至少用一角色混编两家验证会话隔离；证据保留版本、实际命令面、fixture 与原生集成测试结果。不拿某个 CLI 能跑、旧文档能翻或静态模型表齐全代替四家完成。普通发现用不依赖真实额度与用户账户的协议 fixture 核验已知版本组合、握手与协商；当前厂商授权可调用模型的证据须独立从实际入口取得，不能用夹具冒充真实额度验证或借用用户普通任务伪造验通。当前认证不替代下一轮准入。
- **宿主与桥接共同验收：** 首轮按 §7.4 的能力协商、权限和终端/文件请求落实 ACP 客户端职责；入口要求宿主提供的终端或文件能力不能被算成桥接已就绪却不实现。ACP 的取消必须包含回收其子进程；一次实际发取消请求不代表工具已确认停下。没有能力保证就显式拒绝该工具动作，交人处理，不默认批准。
- **发现与安装验收：** 无缓存首启会扫，有缓存重开不扫；跳过无后台任务，设置或选择器可重启；旧完整缓存与本次新鲜状态分开；四家安装链的缺失可定位；未认证或不能证明可用的暂存不留作新安装，安装/升级/卸载不触碰已有可用版本；默认选择严格按 §5.1.4，模型变化不偷换已存 ID；失效模型可确定的真实默认与无法解析时交人各有测试。状态互斥符合 §5.1.3，允许预绑但禁止无效 run。
- **会话入口验收：** 在同一目录的新会话选不同默认 role，各自锁独立编组，旧会话不变；启动后改模板、改全局默认、改选择器或内存篡改配置均不能在原会话切换。取消、打回、出错、重启或完成当前 run 都不会解锁；旧会话只读继续，只有显式新建才能取新角色/默认 CLI/模型。同一个后端 session 不能被两个冻结组共用；新会话首轮记录可追踪，不继承旧会话闸门或配额。
- **编排验收：** 同成员互斥、跨成员并发，重叠/依赖写者按通过且发布顺序放行；多审员收齐才闸门，缺片不放行；只有实际打回计轮次。会话明确失效才冷启动；其他错误、跨 cwd 和未知错误保现场交人。每次合并（含失败）记源/目标/提交/结果，人工发布受配置和身份检查。冻结策略与历史恢复可重现。
- **实现次序（文档工作不冒称实现）：** 先把共享驱动契约、持久化、原生/ACP 两套能力探测与 fixture 跑实；再做 ACP 桥接发现、真实入口验通与受控本地安装；接着完成四家驱动和混编、run 投影；最后交付调度、闸门、合并和桌面各页。前置工作可用 `coagents-cli` 做真实驱动和引擎验收，不用它替代桌面验证。
- **数据流与并发：** Engine 只消费统一事件与命令；扫描/驱动安装的变更必须形成可追踪新版本并重探后才提交结果；UI 从状态投影更新。每份 fixture 要有来源版本、覆盖实际入口的握手和错误样本，升级需有回放结果；不猜测未测接口。

## 15. 里程碑

| 版本 | 内容 |
| --- | --- |
| **M0** | 设计文档、仓库骨架、许可证（仓库当前） |
| **M1** | 统一驱动与发现边界、Caps 与事件；DeepSeek 原生、共享 ACP、四家发现/模型校准与首轮桥接本地安装；run/事件记录和 `coagents-cli` 的真实驱动验收 |
| **M2** | worktree、成员快照与所有权放行、三角色、收齐审查闸门、按打回计轮次、限定冷启动、不重复发布与交人恢复、needs-human |
| **M3** | **v1 发布**：四家首轮驱动均实跑、同角色可混编、多成员并行工作包、只读快照审查、可配置自动合并、工作目录下新建固定编组会话、桌面工作区/角色模板/群聊/成员详情 |
| **M4** | 首轮范围外的新增 ACP 入口或其他厂商支持；新家分别验证，发现范围单独扩，不重复实现已有 ACP 协议层 |
| **M5** | 三端打包、i18n、token/耗时显示、清理策略、崩溃恢复边界完善 |

崩溃恢复并非整体推迟到 M5。M2 起就有首轮可验证的不重复发布、固定规则和交人入口；M5 补长时间运行后的边界情形、平台复验与清理细节。跨三端的真实窗口、路径发现、进程回收和原子替换，按目标平台分别留证据；一个平台能运行不替代另两个平台。

## 16. 待定与风险

**待定（需要继续讨论）**

以下仍可后续决定，不阻碍本轮已定规则写成可测试实现。版本与外部行为列为校准验证，不作为可任意改变产品规则的待定项。

| 后续议题 | 当前默认（不新增开关） | 何时再议 |
| --- | --- | --- |
| 名称 | 继续用 `coagents` | 发布命名前 |
| 主 Agent 与需求分析师是否拆角色 | 首轮仍合为 `analyst`，由它承担主对话和终验 | 出现真实分离需求时 |
| `maxRounds` 默认与打回条件 | 3；一次实际 blocker fail 计一次打回，major/minor 记录 | 看真实任务反馈再调整 |
| 多成员默认 | 三角色各 1；上限 8 是 UI 提示性建议 | 有负载数据后 |
| mission 自动合并与终验 | 通过并发布到 mission，终验后再决定回主分支 | 有真实跨包回滚需求时 |
| 角色提示词语言 | 首轮中文；用户可覆盖，按 CLI 对中文工具调用的实测优化 | 加入 i18n 或跨语言输出质量不足时 |
| UI 跨 goroutine 写信号 | UI 收件循环写入，避免跨线程操作控件 | UI 库升级有实测保证后 |
| 各驱动真实版本和接口 | 分别用实际入口校准，不假定一个版本普适 | 每次新增受支持版本 |

**已定而不再讨论：** 首轮只做四家且都可运行；原生 DeepSeek + ACP 三家；跳过即不扫、稍后由用户重扫；模型默认按 §5.1.4；发现和执行归驱动；收齐再闸门且按打回计轮次；仅明确会话失效允许自动冷启动；全局配置与运行数据分根；重叠路径按通过且发布顺序放行；整份规则随 run 冻结；驱动缺项由软件提示并允许受控安装；在工作目录下新建会话时选默认 role，每个 role 有默认 CLI/模型配置；一旦开始对话不能换角色、模型或编组，只能新建会话；桥接未验证可用就不保留为新安装；入口/目录缺失时，经用户指定新位置并核验后可恢复原会话的固定规则。

**风险**

| 风险 | 影响 | 应对 |
| --- | --- | --- |
| 四家 CLI 与 ACP 桥接版本各异 | 适配器失效或能力不同 | 按实际入口/版本固定组合，真实握手和 fixture，不可用时给出可读原因 |
| mygo-antdesign v2 是预发布，API 可能变 | UI 返工 | UI 层只做渲染与收集输入，逻辑全在 internal/（可先用 `coagents-cli` 驱动） |
| headless 与部分 ACP 不能可靠插话/暂停 | 交互受限 | 主流程用问题卡片，未提供的入口不给插话/暂停承诺；取消先协议请求再回收，不能证实停止则不放锁 |
| 模型判定不稳定 / 输出非法 JSON | 误判通过或死循环 | schema 约束 + 校验 + 重试一次 + `maxRounds` + 人工兜底 |
| 并行 coder 在 plan 阶段文件所有权失真 | 旧分支覆盖新改动 | 引擎二次校验；重叠按通过且发布排序，冲突或越界交人 |
| 事件文本被截断（约 8 KiB） | 时间线信息不全 | UI 标注截断；完整内容以 outbox 文件与 Trajectory 为准 |
| 沙箱与审批在 headless/ACP 下的语义差异 | 只读角色仍可能改文件或越过权限 | 能力不足停止，detached 快照+事后审计只作可发现与可查，不承诺物理阻止全局副作用 |
| 软件安装桥接需额外运行环境或认证 | 安装成功但无法开任务 | 对真实入口检查全部依赖，用户确认后仅装受控版本，必要认证单独提示 |

## 17. 参考资料

- DeepSeek Harness headless 与 `--json`/`--session-id`：<https://harness-ds.com/zh-cn/blog/dsh-headless-json-session>
- DeepSeek Harness headless 包 README（`deepseek exec` 一脉）：<https://github.com/deepseek-ai/deepseek-harness/tree/master/packages/bundle/headless>
- Agent Client Protocol：<https://agentclientprotocol.com/get-started/introduction> · <https://zed.dev/acp>
- 首轮桥接校准线索：[Reasonix ACP](https://github.com/esengine/DeepSeek-Reasonix/blob/main-v2/docs/ACP.md)、[Claude Agent SDK ACP](https://github.com/agentclientprotocol/claude-agent-acp)、[Codex ACP](https://github.com/zed-industries/codex-acp)。
- A2A 协议 FAQ 与 v1.0 说明：<https://agent2agent.info/zh-cn/docs/faq>
- Multica：<https://www.multica.ai/docs/zh>
- Orca：<https://orca.org.cn/docs>
- Codeg：<https://docs.codeg.app/zh>
- Troupe：<https://github.com/hitianqi/troupe>
- mygo-antdesign：<https://github.com/lishuangquan1987/mygo-antdesign>

## 21. P2 落地记录（2026-12-25）

- **Engine 首条输入原子建步**：`session.start` 的 `StartSessionPayload` 新增 `UserInput`、`Prompt`、`MemberID`、`ActionPlan`。`UserInput` 或 `Prompt` 非空时，同一命令内建立冻结会话、首个 run 与首个 `initial` step（`Prompt` 缺省取 `UserInput`，`UserInput` 原文进群聊 feed）；只读默认成员沿用 `session.continue` 的空写计划，写成员必须显式传入受信 `ActionPlan`，否则在任何落盘/登记/启动 Runner 前拒绝。首步经既有 `SealPrompt`/launch/调度路径执行。校验通过后的普通失败（CreateRun/Freeze/handoff/packages/persist 等）回滚本次新建的会话、run、队列、目录与 mission 分支/worktree；feed 写失败保留既有 needs-human 语义但不启动 Runner。空输入保持旧行为。
- **workbench 控制面与命令桥（opt-in 准备，尚未接入 cmd）**：本地内存草稿/工作区/最近目录/角色模板（`roles.LoadAll`，用户目录+工作区覆盖）合并进 `ui.Projection`，不写 Engine；`submit-input`/`start` 对草稿发 `session.start`（只读默认角色），对空闲冻结会话发 `session.continue`（运行中拒绝、不排队）；`cancel` 对指定 run 的 queued/running/cancelling 真实 step 逐个发 `step.cancel`，未证实停止不伪造；`retry`/`rework`/`set-rules` 等仍未接线返回 `ErrCommandNotWired`。失败草稿保留可改；Engine ledger 缓存的失败结果由 workbench 换新 attempt ID 重试一次（成功命令保持原 ID 幂等）。Detail claims 仅对真实 running step 开放取消。草稿/工作区/最近目录仅内存，重开不保留。
- **M3 会话列表与本地切换**：`M3View.Sessions` 展示草稿/冻结/关闭/run 状态，`SelectSession` 纯本地切换并清理旧群聊/详情/本地提示，未知或消失目标仅给 notice 不改状态。
- **边界（P2 轮次记录；P3 更新见 §22）**：当时 `cmd/coagents` 与 `coagents-cli` 默认仍走 LocalEngine；真实 Runner/驱动装配（P3，见 `docs/superpowers/p3-runner-plan.md`）、卡片/人工动作（P4，见 `docs/superpowers/p4-cards-plan.md`）、CLI 切 Engine（P5）未做；真实模型/窗口/安装产品门仍 BLOCKED。P3 后已新增 opt-in engine 后端与真实驱动装配，默认仍 LocalEngine、真实门仍 BLOCKED。

## 22. P3 落地记录（2026-12-25 中午）

- **driverboot / 本地驱动装配抽取**：`internal/driverboot` 承接证书/校准清单、probe、PermissionModes、ACP argv/受管桥接、BuildAgents/ResolveBindings/ValidateBindings/CloseAgents；`LocalEngine` 委托 Boot。ACP 能力不扩大（仍只传 Command、不握手）。
- **真实驱动事实回流**：`agent.FactsAgent`/`LastStopFactsAgent` 可选；AgentRunner 仅采纳 ObservedAt 非零 StopFacts，不伪造 Delivered/ReviewRaw；未知 AgentID 不再借唯一 agent；Review/Repair 在 raw 空时先读已校验 outbox review.json 再退 Final。
- **workbench 预检与 StopFacts**：`WithDriverBoot` 注入后 session.start 前 ResolveBindings（全部启用模板）、续聊前 ValidateBindings；失败不冻结/不写盘/无新 run；StopFacts 如实/保守映射到 M3 详情，无 facts 不显示已停止、Caps 仍零、claims 仍只允许真实 running step 取消。
- **启动/锁/默认后端**：`cmd/coagents` 新增 `-backend local|engine`（默认 local）、`-data-dir`、`COAGENTS_GLOBAL_DIR`/`COAGENTS_DSH_PERMISSION_MODES`；两种后端均取 `<GlobalDir>/locks/desktop.lock` 桌面单实例锁（同 GlobalDir 第二实例 exit 1）；engine 使用独立数据根（Windows/macOS `.../Coagents/engine`、Linux `~/.config/coagents/engine`），不读/不迁移 LocalEngine 归档；ScopeDir 共享 `<GlobalDir>/scope-barriers`。`OpenEngineApp` fail-closed：无可用驱动→`ErrNoUsableDriver`；Runner 不可为 nil；`DisableAutoResumeQueued=true`，旧 queued 重开→interrupted/needs-human+系统 feed+包状态同步。
- **关闭生命周期**：`Engine.Close` 停 loop→取消 attempts→等待 Runner goroutines（10s 上限，超时如实错误）→关 ScopeManager；`EngineApp.Close` 再 CloseAgents（ACP 按成员 driver 关闭，关后拒绝新 Run 不新建；dsh 无 Close 依赖 ctx）→Store→lock；每步失败继续释放并 Join；不合作 Runner 只能超时暴露、不能强杀；关闭期间在飞 steps 保持磁盘 running→下次重开 interrupted。
- **边界不变**：默认仍 LocalEngine；真实认证/模型/窗口/安装产品门仍 BLOCKED（P3e 未执行）；写角色/工作包/卡片/人工动作/CLI 切 Engine/默认切换未做（P4/P5/P6）；旧 P2 绑定快照不自动迁移；`fillRoleStepSpec` 模型传递、`detailStopProven` 口径等已知限制见 HANDOFF §6.4。

## 23. P4 落地记录（2026-12-25 傍晚；P4a 只读卡片 + P4b 回答/放弃确认）

- **只读卡片投影**：`Projection.Cards []Card`（随投影深拷贝）由纯 Engine 快照生成，稳定排序 question → abandon → approval/merge → review、稳定卡 ID；包含 question/review/approval/merge/abandon 及禁用/可用 claims。`questions.json` 只从该 step 本次权威 artifacts 读取，SHA256 必须等于已固定 `QuestionsDigest(raw)`；无效则 run needs-human + system feed、不出卡；同 step 幂等，新批次 supersede 旧 pending；P4b 起 option 在解析时 trim 规范化而 raw/digest 不变。`ReviewGate.Progress()` 只读；`Gate.Known=true` 仅本进程真实 gate 存在、候选与 `ReviewCandidateSHA` 一致且 specs 与当前规则一致；重启/候选/规则变更后 `Known=false`、不给假计数，未知时 durable 摘要标“上次裁定（分片进度已丢失）”。候选切换/GateApproved 清旧 `LastIssues`，rework 真正写入新 HEAD 后失效旧候选/gate；`work=auto` 不产生人工 merge/approve 动作。abandon 只读卡仍保守显示未证实停止/未知范围。
- **workbench / M3 读取**：`Backend.M3Cards` 每轮读取 fresh 投影、按 session 保序过滤并逐字段深拷贝映射为 `ui.CardView`（空/未知/草稿会话无卡；不读盘/feed/不调模型/不 Submit）；`M3Controller.View` 每次 new provider 读取、按 ID 去重保序深拷贝，错误清卡并给 Notice；mygo 在群头与消息流之间仅在有卡时渲染，Gate.Known=false/未发布/未证实停止/未通过审阅等状态均有保守只读文案；无 provider 的 legacy 行为不变。
- **`questions.answer`**：新增 `CmdQuestionAnswer`，严格按 `Command.RunID`（无 active 回退）定位 run，`{requestId,digest,answers}` 精确绑定；拒绝未知 key/缺失 blocking/非法选项/已答/过期/已结束/在飞/非只读成员（全部 `ErrBadCommand`，不缓存假失败、无副作用）。成功先写确定性唯一 `KindAnswer` user feed（答案原文，不写 `FeedMessage.CardRef`），再提交内存 answered 与同 run/同成员只读 `StepKindContinue`（确定性 `step-answer-<requestID>`、空写 ActionPlan/evidence、权威 handoff），不建 run、不耗自动轮、不启动 package/rework；**persistRun 成功后才入队**。同 ID ledger 幂等，ledger 丢失按 answered 对账（校验摘要/原文答案/AnsweredAt/确定性续步/只读/run/session/feed 内容）并可补入队；feed 失败不接受；persist 失败回滚内存回 pending（保留已写 feed，同答案重试可恢复，改答案得到明确 `feed-write-conflict`）。**feed 先写、state 后落盘的非事务崩溃窗口仍存在**，已给准确提示与同答案恢复路径，不自动采用旧答案；详见 HANDOFF §7.4。
- **blocking 闸门**：存在 `pending && blocking && run 未 Finished && 结构可答`（原步骤同成员/只读/done、digest、冻结绑定只读角色、成员未 Locked、续步 ID 未占用）的问题时拒绝普通 `session.continue`（`blocked-by-question`，不建 run/不启动/不缓存）；在飞暂时不可答但结构可答仍阻断；run 已结束/写成员只读步骤/缺绑定/成员锁/续步冲突等不可答来源不再永久阻断；非 blocking-only 不阻断；`questions.answer`/`stop.abandon` 不受影响。`questionAnswerable`（再加 run 未结束且无排队/在飞/取消中步骤）为 handler 与卡片 claims 共用判据；其它 canAdmit 屏障可能让提交成功的续步留队（与 continue 语义一致）。
- **`stop.abandon` 收紧并复用**：要求非空 `Command.RunID` 与非空 `payload.StepID` 精确属于该 run（无 active/任意步骤回退）、`TombstoneID` 须属于目标 intent；新增“可放弃”门槛：只接受 Running/Cancelling/Interrupted/未证实停止的 Cancelled，拒绝 done/failed/needs-human/queued、已证实停止（含 cancelling 收到完整 StopFacts 的 TOCTOU）、queued-cancel、已 abandoned/已有 Abandonment；拒绝不缓存。成功仍持久化 Abandonment/事件/feed/Warning/步骤 abandoned，保留墓碑、写域与成员锁（Released=false），重开不调模型；handler 刻意保留对未请求取消的 Running/无墓碑 interrupted 的较宽 legacy 语义（卡片只对真实 cancelling 墓碑且未证实的步骤启用危险动作）。
- **M3 交互与 workbench 接线**：`SubmitCardCommand` 白名单仅 `questions.answer`/`stop.abandon`（其它/空 Kind→`ErrCommandNotWired`；ID/RunID/SessionID 必填；stop.abandon 先核对投影 RunID 存在；串行、ctx、Warnings/lastWarning、错误/回执保真；不本地改状态）；P4c/P4d/未知动作仍不接线、不渲染、不发送。UI 回答以 `DraftAnswers` overlay、选项/自由文本与提交按钮交互，仅 pending+CanAnswer 可答；确定行动作 ID（答案变化换 ID、同答案幂等）与精确 payload（答案原文、未知键/空值不发送）。放弃动作只建危险确认（`CardConfirmView` 冻结并展示 StepID/MemberID/StepStatus，必须填写 Reason、确认时重读最新视图校验 StepID 未变/Enabled/未 abandoned，payload 精确 `{confirmed:true,actor:"local-user",reason,stepId}`；取消不发；成功清草稿/确认，失败保留；绝不自动确认）；`ReviewedDiff` 仅 P4c 预留、P4b abandon 不发送；信号按 card/question 复用并清理陈旧 key。**未做无窗控件树/渲染路径自动化测试**（既有 UI 限制），真实窗口验收仍 BLOCKED。
- **边界（P4b 时点记录；P4c 随后已落地，见 §24）**：`cmd/coagents` 默认仍 `LocalEngine`（`-backend engine` 仅 opt-in）；`coagents-cli` 未切；P4c（`package.merge` 真实 Git 合并、`manual.approve` 接管）在 P4b 时未实现，P4c 见 §24；P4d（`manual.rework`/`rework.retry`）仍未实现；`package.publish` 旧语义保留；写角色默认、真实模型/窗口/安装仍不开放。P4a 遗留（legacy `cmdSubmitReview` 的 ApprovedSHA 残留/候选失效时机/测试缺口）与 P4b/P4c 注意点见 HANDOFF §7.4/§8.4；**P4c 已按真实 Git HEAD/pending 重验，不单信 ApprovedSHA/ReviewPassed**。

## 24. P4c 落地记录（2026-12-25 晚；人工复核放行 + 真实 Git 人工合并）

- **状态/命令/卡片协议**：新增 `CmdManualApprove="manual.approve"`、`CmdPackageMerge="package.merge"`、`CardActionApprove="approve"`、`CardActionMerge="merge"`、`PkgAwaitingAcceptance="awaiting-acceptance"`；`PackageState` 增 `PendingDigest/PendingCandidateSHA/PendingManualOnly`，`RunState` 增 `ManualEvidenceRecords`（`CountedAsAutoPass` 恒 false）；payload 为 `ManualApprovePayload{PackageID,CandidateSHA,ReviewedDiff,Confirmed,Reason,Actor}` 与 `PackageMergePayload{PackageID,CandidateSHA,ExpectedDigest,Confirmed,Actor,Reason}`（RunID 可选但以 `Command.RunID` 为权威，二者不一致拒绝）。两 handler 严格按非空 `Command.RunID` 定位（无 active 回退，不采信调用方 Owns/BaseOID/MissionDir/Gate/Unresolved）。approval 卡唯一动作 `approve`（标签「人工复核放行」、危险、需确认；`Enabled` 由共享 `approvalActionClaim` 决定，disabled 保留真实原因）；merge 卡在 manual 的 passed/awaiting-acceptance/published/已登记 pending 的 needs-human 发出，唯一动作 `merge`（「确认合并」、危险；`Disabled` 原因真实；published 为只读 disabled）；未登记 pending 的 legacy passed 卡 disabled。`work=auto` 不出人工动作；review 卡无动作；P4b answer/abandon 不变。
- **安全判据与互斥**：`approvalBlockerBlocked = (gate.Known && (FailedShards>0 || GateBlocked)) || durableBlockerBlocked(pkg)`（durable `LastIssues` 任意 `Severity=="blocker"` 永远阻断人工放行与合并，不被新 known/incomplete/approved 状态掩盖；review 卡 Issues 展示仍按当前 gate 规则，不把旧问题当当前结论）；`mergeActionClaim(st,pkg,gate)` 顺序 published→mission 上下文→blocker→pending/状态一致性（manual-only 须 ReviewPassed=false 且 await/needs-human；gate-pass 须 ReviewPassed=true 且 ApprovedSHA==PendingCandidateSHA）。`buildRunCards` 先构造 merge 卡，**同包一旦发出 merge 卡（含 disabled）即不发 approval**（互斥，claims 断言全局检查）；无 merge 卡时才发 approval（无 pending 的 Reviewing/NeedsHuman 缺片/need-human 仍可人工接管）。`missionContextMissing`（Repo/MissionRef/MissionDir 空或 BaseOID 非 hex）使 claims disabled；`verifyMissionContext` 另验证 MissionDir 目录/Git HEAD/missionRef 可解析；上下文缺失时不登记 pending、merge/approve 拒绝。`work=auto`/published/blocker/manual-only 状态不一致均不会出现 enabled 必败动作。
- **P4c-1 登记与真实合并**：真 gated pass（gate complete/pass/Artifact==ApprovedSHA、ReviewShards 非空且 fragments 数匹配）用 `prepareAutoMergeRequest`（独立只读审阅/规则摘要/分片/干净 writer/audit base/fragment 绑定）+ `verifyMissionContext`，经 `pm.PublishWork`（work=manual → registerPending ManualOnly=false）登记 durable pending，写 `Pending*`，保持 `PkgPassed/ReviewPassed=true/ApprovedSHA`；失败清 Pending* 留 PkgPassed+真实原因、不写 pending/不碰 mission；**legacy gate==nil 非分片 manual pass 行为与 reason 不变**。`ManualWorkRequest` 增 `ClosedWriteIntents/ClosedWriteKeys`，`ManualApproveWork` 改用 `admitPublishScope(pubReq)`（带 closed 字段；空时等价旧 plain Admit）。`cmdPackageMerge` 按精确 RunID/Confirmed/Actor/work=manual/pending 字段/pending 文件（package/run/candidate/digest/manualOnly/Owns/RuleDigest 一致）校验，经 claim（blocker/context）、真实 Git 祖先/审计对账（已合入只接受 `PendingCandidate.Published+MergeCommit` parents/tree+`IsMergedInto` 或 worktree 审计 `ReconcilePublication` 证明，否则 needs-human）、写域闭合/unresolved、writer HEAD/干净后，在 loop 内同步调用 `pm.ManualApproveWork`（60s timeout）；冲突/未决/无法证明 → needs-human 保留 pending/写域/Git 现场，不释放；成功才 `PkgPublished`+MergeCommit、mode=`manual` 事件/feed、persist 后释放 closedSteps 写域、Warnings 只承载 feed/事件失败。Gate-pass 保持 `ReviewPassed=true/ApprovedSHA`；**manual-only 保持 `ReviewPassed=false`、`ApprovedSHA=""`、feed 不称审查通过**；同 ID ledger 幂等；已发布且证明成立的新 ID 幂等返回不重复 merge；合并已落 Git 但 persist 失败 → `persist-failed`+error+真实 merge SHA，可凭审计/pending 对账补状态。`delivery.finishStep` 对 work=manual 的 PkgPassed 不再提前释放写者写域（留到 merge/publish 成功；auto legacy 与 legacy `package.publish` 各自旧语义保留）。新候选/新 HEAD 清 Engine Pending*；旧 ApprovedSHA 已合入 mission 时 gated review 保留 pending 供对账；`manual.approve` 成功清 stale ApprovedSHA 与匹配的 needs-human。`package.publish` 旧“状态确认”语义未改。
- **P4c-2 人工复核接管**：`cmdManualApprove` 仅 work=manual+冻结会话；候选必须等于经 gated 提交核验的 `ReviewCandidateSHA`；状态仅 `PkgReviewing`/`PkgNeedsHuman`；`ReviewPassed=false`；非 known-complete-pass；无当前/durable blocker；同候选未登记 pending；mission 上下文可用；`ReviewedDiff=true && Confirmed=true && Reason/Actor 非空`。真实 Git 等价检查（candidate 精确 OID、writer HEAD==candidate 且干净、owns 非空、auditBase、`AuditDiff`、`admitPublishScope`（closed/unresolved）、StopFacts/未决为空）；构造真实不完整/needhuman Gate summary 的 `PublicationRequest` 并带完整 `ManualEvidence{Manual:true,ReviewedDiff:true,Confirmed:true,Reason,Actor,At}`，`pm.PublishWork`（manual 分支）只登记 `ManualOnly=true` pending，**不合并**。成功写 `PendingManualOnly=true`/`PendingDigest`/`PendingCandidateSHA`、`PkgAwaitingAcceptance`、Reason 明示人工待验收；**`ReviewPassed` 保持 false、`ApprovedSHA` 空**、ReviewCandidateSHA 不变；`ManualEvidenceRecords` 追加 `CountedAsAutoPass=false` 记录并写 `manual-review-evidence` 审计事件（actionId/packageId/candidateSha/manual/autoPass/reviewedDiff/confirmed/actor/reason/pendingDigest/manualOnly/countedAsAutoPass/at）；persist；失败回滚/无假 pending；返回 `Accepted=true, Status:"awaiting-acceptance"`。人工证据不改 ReviewGate 统计；之后 `package.merge` 发布仍保持 manual-only 语义；新 gated pass 可覆盖 pending 为 gate-pass（ManualOnly=false）。
- **M3 客户端**：`SubmitCardCommand` 白名单加入 `manual.approve`/`package.merge`（共四种；P4d/未知/空仍 `ErrCommandNotWired`；ID/RunID/SessionID 必填/ctx/submitMu/stop.abandon 投影预检/Warnings/回执语义不变）；**approve/merge 不做 cached-failure 换 attempt ID 重试**（answer/abandon 保留）。approve/merge/abandon 首击 `CardAction` 只建 `pendingConfirm`（不发送）：approve 冻结 RunID/PackageID/CandidateSHA，`NeedReason=true, NeedReviewedDiff=true, ReviewedDiff=false`；merge 冻结 RunID/PackageID/CandidateSHA/ExpectedDigest/ManualOnly/WorkMode（须 Pending=true/未 published/WorkMode=manual），`NeedReason=true`；abandon 保留 P4b StepID/Member/StepStatus 并额外校验 RunID/PackageID（空 PackageID 不拒）。`ConfirmCardAction` 重读最新 View/overlay，校验 Enabled/状态/绑定/输入变化（approve 必须勾选 ReviewedDiff 且 Reason 非空；merge/abandon Reason 非空）后才发送；payload 精确 6 键：approve `{packageId,candidateSha,reviewedDiff:true,confirmed:true,reason,actor:"local-user"}`，merge `{packageId,candidateSha,expectedDigest,confirmed:true,reason,actor:"local-user"}`（无 runId/交叉字段；abandon 4 键不变）；稳定 actionID 覆盖 kind/RunID/CardID/PackageID/Candidate/ExpectedDigest/ReviewedDiff=true/confirmed/actor/Reason 原文（改绑定或原文换 ID，同内容幂等）。成功清确认/Notice、不本地改卡/published/写 feed；失败保留确认+输入+真实 Notice；取消不发；切换会话清。**默认层异步**：`defaultM3Actions` 仅未自定义时把确认入口指向 `ConfirmCardActionAsync`（approve/merge goroutine 跑私有同步核心；abandon/answer 保持同步；同步 `ConfirmCardAction` 仍供直接调用/测试）；`M3View.CardSubmitting`/`CardSubmittingView` 在提交期间暴露且不可本地视为成功；提交中重复确认/CardAction 被拒、输入冻结/取消忽略，确认区显示 Alert「正在提交…（等待 Engine 合并结果）」+按钮/输入 disabled、确认按钮文案「正在提交…」，卡动作入口 disabled；`sessionEpoch`+token 防跨会话旧 goroutine 回写；成功/失败语义仍由最新 View/Notice 体现。approve/merge 确认区展示完整 CandidateSHA/ExpectedDigest/ManualOnly/WorkMode/RunID/PackageID；approve 才有 ReviewedDiff Checkbox（真实 Checkbox OnChange→SetReviewedDiff）；merge/abandon 不显示；无自动确认/勾选；渲染仍无真实控件树自动化测试，`m3.real-window` 仍 BLOCKED。
- **边界与已知限制（P4c 时点记录；P4d-1 随后已在 Round 10 落地，见 §25）**：P4c 时点 P4d（`manual.rework`/`rework.retry`）尚未实现；**P4d-1 后 review 卡 retry 与 workbench `rework.retry` 已接线，P4d-2 `manual.rework` 仍未实现**（卡片 rework/manual.rework 不渲染/不接线，M3 详情 retry/rework 仍 disabled）；P5 CLI 切 Engine、P6 默认切换未做；默认后端仍 `LocalEngine`；真实认证/模型/窗口/安装仍 BLOCKED。P4c 已知非阻塞限制：冲突审计后同 actionID 重试即使任务树恢复仍被 worktree.Merge 拒（新 actionID 可成功；用户需改 Reason/新尝试，应用内无冲突解决，MERGE_HEAD 需人工清理）；合并期间其它同步入口在 `submitMu` 上仍可能等待（只保证确认入口异步）；approve 确认面板未展示 review digest/Gate 缺失原因/所有权提示（M-2）；feed 不可读时 M3 View 的 feedNotice 可能遮蔽 Projection.Notice 告警（M-3 既有优先级）；`verifyMissionContext` 未校验 MissionDir symbolic-ref/HEAD==missionRef（worktree.Merge 会安全拒绝）；review 卡在 known/incomplete+durable blocker 时未展示旧 blocker（approval/merge disabled 原因明示）；gated-pass 登记在 review persist 前的失败回滚缺专测；无控件树/真窗测试；既有 P4a/P4b/P3 已知边界（HANDOFF §7.4/§8.4）继续保留。

## 25. P4d-1 落地记录（2026-12-26 凌晨；review 卡 retry 直接重试打回）

- **协议/卡片**：新增 `CardActionRetry="retry"`（`render` 不新增 Engine 命令语义，复用既有 `CmdRetryRework="rework.retry"`）。`buildReviewCard` 在原有审阅证据/真实 gate 条件之外，增加 `RetryableRework || PendingRework != nil` 的 retry 宿主；没有审阅证据时 verdict=`unknown`、`Gate.Known=false`、无 Shards、不声称审查通过/收齐。每张 review 卡**恰好一个**动作 `{Action:"retry", Label:"重试打回", CommandKind:"rework.retry", Enabled:<claim>, Reason:<disabled 原因>, Dangerous:false}`；disabled 仍保留并给真实原因。retry 仅在 review 卡；approval/merge/abandon/question 的既有动作、P4c 互斥与 P4b 回答路径不变。
- **共享 claim 与硬闸门**：`retryReworkClaim` 顺序为 pkg nil → st nil → run gate（`st.Finished`/`st.NeedsHuman`，原因真实）→ `PkgPublished`/`PkgDone` → `PendingRework != nil` → `!RetryableRework` → package gate（仅 `pkg.Status==PkgPending` 且 `!pkg.ReviewPassed`）→ `frozenMember`/成员 `Locked` → `ReworkRounds >= MaxRounds` → enabled。**`PendingDigest/PendingCandidateSHA/PendingManualOnly` 不参与 claim/handler 判定**：I-1 曾要求补 pending 字段闸门，但 I-2 复审证明其过宽——ManualOnly pending 后到 blocker → 自动 rework `WriteNone` 会保留 pending 字段并回到 `PkgPending + RetryableRework=true + PendingRework=nil`，这是合法恢复点；此时 merge/approve 已被 blocker/状态阻断，retry 产出新 HEAD 时 `invalidateReviewCandidateForNewHead` 清 pending，WriteNone 再停也只有旧 pending（不可 merge）。真实回归 `TestRetryReworkAllowedAfterManualOnlyPendingBlockedByLateBlockerAndNoWrite` 锁住：merge 拒绝 → retry Enabled → retry Accepted 不先耗轮 → 新 HEAD 后 pending 全清、`ReworkRounds==1`、`AwaitingReview`。**不要重新加 pending 字段闸门。**
- **`cmdRetryRework`**：decode 失败→`Status:"rejected"`+Reason+`ErrBadCommand` 不缓存；要求非空精确 `Command.RunID` 且只认 `e.runs[cmd.RunID]`（无 `findRun`/active 回退；前后空格不归一）；`payload.RunID` 可选但非空须等于 Command.RunID（否则 `ErrCandidateMismatch`）；未知 run/包→`ErrNotFound`；空/空白 PackageID→`ErrBadCommand`。**保留旧** `!RetryableRework || PendingRework != nil` plain error 缓存失败分支；之后、`RetryableRework=false`/`startReworkAttempt` 之前调用与 claim 共享的 `retryReworkRunGateReason`/`retryReworkPackageGateReason`，命中 `rejectManualAction(...ErrBadCommand)` → Accepted=false/Status rejected、不缓存、同 ID 重放仍拒绝不 Duplicate、零状态/版本/step/队列/feed/ledger 改动。成员锁/额度仍只在 claim 禁用；直接 API 仍按既有 `startReworkAttempt` 失败→needs-human→feed→cached failure（`feed_gated_retry` 锁定）。成功/额度用尽/同 ID `Duplicate=true` 返回首次 StepID、不重复派的语义保留。新测试覆盖 `Finished`/`NeedsHuman`/各包状态/ReviewPassed、严格绑定 14 子用例、成功同 ID 幂等与真实恢复回归。
- **客户端**：`internal/ui` 新增 `m3CardActionRetry="retry"`、`m3CardCommandKindReworkRetry="rework.retry"`、`m3CardReworkRetryPayload{runId,packageId}`。review 卡只渲染唯一 retry（`m3ReviewRetryRenderActions`，CommandKind 空或 `rework.retry`，始终 `Dangerous=false`，disabled 显示真实/通用原因，Enabled 缺 RunID/PackageID 不渲染可点）；`renderM3CardRetryAction` OnClick 调 `actions.CardAction(card.ID, btn.Action)`。`CardAction(cardID,"retry")`：先既有 `cardSubmitting` 顶层 guard（危险异步提交在飞→拒并 Notice「正在提交…」、0 sink）；重读最新 View；校验 review/动作 Enabled/CommandKind/RunID/顶层 PackageID/活动会话/sink；payload 精确 2 键 `{"runId":card.RunID,"packageId":card.PackageID}`；actionID=`m3CardActionID("rework.retry", RunID, CardID, PackageID)`（稳定、覆盖绑定、无时间/随机）；锁外同步调 `sink.SubmitCardCommand`；成功条件 `err==nil && (Accepted||Duplicate)`，只清 Notice、不本地改卡/Retryable/不建 pending/不写 feed/不发旧 Submit/不清无关确认草稿；失败 Notice 真实错误；不建 pendingConfirm、不问 ReviewedDiff/Reason、不设 CardSubmitting。**manual.rework 不渲染不执行**；retry 直发不得复用于 manual.rework。
- **workbench**：`SubmitCardCommand` 白名单新增 `engine.CmdRetryRework`（现有五种：questions.answer/stop.abandon/manual.approve/package.merge/rework.retry；manual.rework/retry/rework/unknown 仍 `ErrCommandNotWired`；旧 `Submit` 白名单不扩）；`rework.retry` 非危险允许 cached-failure 换一次 attempt ID 重试（仅 manual.approve/package.merge false；同 ID 成功仍由 ledger Duplicate 幂等）；P4c 必填 ID/RunID/SessionID、ctx、submitMu、原样透传、finishCommand/commandFailure、Warnings→lastWarning→Projection.Notice、stop.abandon 投影预检、P4c 危险动作 no-cached-failure 全部保留；不本地改状态/不读盘/不写 feed。
- **测试/审核**：Engine `104c21f`（7 文件，含新 `manual_rework_test.go` 6 个 P4d-1 顶层测试：ClaimReasons 29 命名子用例+2 nil、CardEnabled、CardDisabled、StrictRunBinding 14 子用例、Finished/NeedsHuman/包闸门 3 子用例、ManualOnly→后到 blocker→WriteNone→retry→新 HEAD 清 pending 真回归）；客户端 `9021b92`（11 文件，新增 `m3_p4d_actions_test.go` 6 个 UI 顶层测试；workbench 新 `TestBackendSubmitCardCommandReworkRetryReachesEngineAndPreservesRejections` 与 `TestBackendP4dReworkRetryThroughRealEngine`）。Engine 首轮 I-1 → 修复 → 复审 I-2 → 修复 → 终审通过（终审定向 23 顶层 PASS 272.351s，既有回归 11/11 PASS 81.027s）；客户端独立审核通过（UI 全包 42.388s、workbench 全包 307.849s；终态实现者复跑 UI 23.655s、workbench 410.142s PASS）。旧 P4a/P4b/P4c 断言只把「review 无动作 / retry 未接线」升级为精确 retry 语义，未削弱只读/不伪造/危险确认/异步/互斥/空绑定/防泄漏。
- **边界与已知限制（非阻塞）**：客户端审核记录 4 项 Minor——危险异步提交在飞时 review retry 按钮仍显示可点但 controller 拒并 Notice；`renderM3CardRetryAction` 控件接线无直接渲染/控件树测试；cached-failure 换 ID 对 rework.retry 只有判据测试、无行为级故障注入；同步 retry 继承 `submitMu` 长合并等锁风险。Engine 残余——旧缓存分支先于硬闸门，极少数组合下 claim 原因与 API 文案不同（均拒、无副作用）；`canAdmit` 其它屏障可能让合法 retry 暂时排队；后到 blocker+WriteNone 的旧 pending 字段保留到新 HEAD。**P4d-2 `manual.rework` 随后已在 Round 11 落地（见 §26）；P5 CLI 切 Engine、P6 默认切换仍未做；默认后端仍 `LocalEngine`；真实认证/模型/窗口/安装仍 BLOCKED；全仓/全量 vet/交叉/acceptance/真窗未跑（HANDOFF §10.2/§10.4）。P4d-1 时点边界中「P4d-2 未实现」以 §26 为准。**

## 26. P4d-2 落地记录（2026-12-26 凌晨；`manual.rework` 人工打回 + StopFacts/Scope 证毕才续改）

- **协议与候选授权**：新增 `CmdManualRework="manual.rework"`、`CardActionRework="rework"`、`ManualReworkPayload{RunID runId,omitempty; PackageID; CandidateSHA; Confirmed; Reason; Actor}`（6 键 UI 显式发 runId；Command.RunID 权威且非空精确 `e.runs[cmd.RunID]`，无 active 回退；payload.runId 非空须等值）。`Confirmed=true`、Reason/Actor 非空原文；仅冻结 `work=manual`；仅未发布 `PkgPassed/PkgAwaitingAcceptance/PkgNeedsHuman`；`PkgPublished/PkgDone/已合入 mission/MergeCommit≠""/pending Published` 明确拒绝为已发布/无 fix base（P4d 不支持 FixFiles/新 worktree）；`Finished` 拒绝。候选 `ReviewCandidateSHA/PendingCandidateSHA/ApprovedSHA/同包 PendingManualRework.CandidateSHA` 所有非空值必须一致且为合法 40-hex OID 并等于 payload；绝不回落当前 HEAD。受理前只读真实 Git 校验：`validateRunMissionBinding`/`verifyMissionContext`、候选 OID、未合入、旧 pending 文件 run/package/candidate/Published 一致、`packageCandidateWriter` worktree HEAD==candidate 且干净、owns 非空、`autoAuditBase`+`AuditDiff`、冻结成员可解析且非只读/未锁、mission 上下文齐全；任一失败 rejected（ErrBadCommand/ErrCandidateMismatch/ErrNotFound）零副作用且不失效旧 pending。`ManualActions.ManualRework` 库 API 未改、未当生产状态机。
- **PendingManualRework/失效/闸门**：`RunState.PendingManualRework`（ActionID/PackageID/CandidateSHA/Reason/Actor/CancelledStepIDs/Status/Detail/ResumeStepID/时间戳），单 run 单 pending：活动期第二包/不同 ActionID 拒绝；needs-human 终态允许同包同候选的新 ActionID 替换（保留旧 CancelledStepIDs 作证据），同 ID 同 payload 幂等、异 payload ErrDuplicateID。恢复 needs-human 须新 ActionID（改 Reason 等）；同 ID 重放旧结果。受理先落盘旧 `PendingCandidate.Invalidated/Reason/ByActionID/At`（Digest 不变；`InvalidatePendingCandidate`），清 Engine `PendingDigest/PendingCandidateSHA/PendingManualOnly/RetryableRework/AutoBlockedReason`；`ReviewCandidateSHA/ApprovedSHA/ReviewPassed/LastIssues` 保留供展示旧候选，真正派发续改时 `invalidateReviewCandidateForManualRework` 清空并删除该包 ReviewGate。`manualReworkClearsRunNeedsHuman` 受理及 advance ready（settle 后、覆盖 pkg.Reason 前）清理本包同源 run.NeedsHuman（含 `"步骤执行失败: "+pkg.Reason` 与 EvDelivered-cancel 后的 `pkg.Reason` 匹配），不误清无关。`PendingManualRework` 任意状态同包 merge/approve 恒 disabled+handler 拒（`manualReworkBlocksPackageAction`；失效旧 pending 记录在 `cmdManualApprove`/`cmdPackageMerge`/`ManualApproveWork` 拒绝）；`cmdSubmitStep`/`cmdSubmitReview`/`cmdPublishPackage` 同包拒绝；`cmdResumeStep` 对 `old.WorkPackageID==pending.PackageID` 全状态 rejected+ErrBadCommand（在副作用前）。
- **取消/停证/续改**：抽 `applyCancelStep` 与 `cmdCancelStep` 等价（queued 同步 Cancelled/WriteNone 无墓碑/无 RequestCancel；running/cancelling→reserve scope tombstone→`ScopeManager.RequestCancel`→store run tombstone（Unknown 写域加 unknown tombstone）→CancelRequested/Cancelling/StopFacts.Requested→`attempts[step].cancel()`）。只取该包 `WorkPackageID==pkg.ID` 的 queued/running/cancelling 步骤，不取消其它包/无关步骤。首命令有在飞→`waiting-stop-evidence` 不建 Writer，无在飞且证毕→立即 `rework-dispatched`+StepID；`advanceManualReworkRun` 也在 `scheduleAfterChange` 末尾与 `loadFromDisk` 末尾调用。waiting 再次出现该包在飞→再取消；无在飞后 `evaluateManualReworkStop`：Abandoned/Abandonment→needs-human 永不 resume；证据步骤（CancelRequested/终态 cancelled|abandoned|interrupted/旧 CancelledStepIDs）中 queued 取消（StartedAt zero+WriteNone）免证据，其余须 WriteState==none+Step.StopFacts `EvaluateStopProof.Stopped`+scope 墓碑（若存在）无 UnknownWrite/UnknownKinds/UnknownScopes、未 Settled 仅 `HasStopFacts && Stopped && unreleasedWriteKeys==0` 才 `EvaluateAndSettle` 一次并复核 Phase=Settled+全部条件；`StartedAt≠0 Interrupted`/其它状态/成员锁/不足/收口失败→needs-human（保留墓碑/锁/现场，不死等）。ready → `manualReworkHandoverBarrier`：`packageClosableWriterSteps`+`tryReleaseScope`（不置 Settled）后该包所有步骤墓碑无 Abandoned/Cancelling/Unknown/未释放写键；成员未锁；`settlePendingReworkBeforeManualResume`→`invalidateReviewCandidateForManualRework`→`startManualWriterResume`（稳定 ID `manual-rework-<pkg>-<sha256(ActionID)[:8]>`；同 member、`packageCandidateWriter` 同源候选写者 worktree、该最后写者/initial 后端 session；Kind=Resume、Round=pkg.ReworkRounds、ReworkAttempt=0、`ActionPlan=defaultActionPlan(st,pkg.Assignee,pkg.Owns,e.seq)`、Owns/Depends 同包、HandoffInput 权威、`fillRoleStepSpec`、人工 reason prompt；**不调 startReworkAttempt/不写 ReworkRounds**）；`pkg.Status=PkgReworking`（launch 后 PkgRunning）；完成走既有 finishStep default（WorkPackageID）→`PkgAwaitingReview`/CodeVersion++，advance StepDone 清 pending；ReworkRounds 仅既有 delivered-cancelled settle 语义可能计 1，续改自身不耗自动轮；Resume queued 准入失败→`resume-queued`（真实 step.Reason）；`DisableAutoResumeQueued`：advance 独立于开关，reopen 时 waiting 且停证已齐的显式人工打回仍自动 resume；历史 queued Resume 转 Interrupted(StartedAt=0)→needs-human 不自动重跑；started 目标→interrupted→needs-human 保留现场。
- **失败一致性/重放**：`abortManualResumeStep` 取消/清 `e.attempts`/`tryReleaseScope`/WriteNone/StepNeedsHuman/Err/非 CancelRequested；advance 直接启动失败与 **`scheduleAfterChange` 队列循环**启动 queued Resume 失败（J-1）均先 abort 再 `markManualReworkNeedsHuman`（原因/事件/人工 feed 各幂等一次，不重复通用 feed）；needs-human 在 advance 开头早返回不复活 dispatched/resume-queued；普通步骤/自动 rework/无 pending 的 Resume 原 scheduler 分支不变。受理 `persistRun` 失败返回 `Status:"persist-failed"` + `ErrBadCommand` 包装（保留根因、不缓存），收尾可落盘；`manualReworkCompletedReplay`（J-2：在 pending 互斥前调用）只按本 run `manual-rework` 审计事件对账：匹配 payload 的 `status=="rework-dispatched"` 记录指向 `st.Steps[resumeID]` 存在、同包、Kind=Resume、**Status==StepDone** 才返回 `Accepted=true/Duplicate=true/Status:"rework-dispatched"/原 StepID`；`sawMismatch` 优先 ErrDuplicateID；未完成/仅入队/被取代不得假成功；已完成旧动作 A 的重放即使当前有 B pending 也返回 A 的 Duplicate、不触碰 B；A 未完成继续原 pending 规则。`manual-rework` 审计事件按 action/package/candidate/status 去重；system feed waiting/dispatched/needs-human 确定性 ID；命令路径 failures→Warnings（Accepted=true），advance 路径走 feed.failed/审计兜底。
- **卡片/claims/客户端**：`manualReworkClaim`：work=manual/未 finished/PendingManualRework 分派（另一包→disabled；waiting/resume-queued/rework-dispatched→disabled 真实原因；needs-human→继续正常本地判据 + `manualReworkNeedsHumanLocalBarrier` 对 Abandoned/Abandonment、StartedAt≠0 Interrupted、已启动取消/待证 WriteState≠none 保守 disabled；可恢复锁已解除/queued interrupted StartedAt=0/launch-failed StepNeedsHuman+WriteNone/依赖已满足 Enabled）/状态三允许未发布无 MergeCommit/候选一致合法/成员绑定非只读未锁/mission 上下文齐全。work=manual 的 approval/merge 卡恰两条危险动作 `[approve|merge, rework]`（Label「人工打回」、Kind manual.rework、Dangerous=true、Enabled/Reason 来自 claim）；published 卡 rework disabled+已发布/fix base 原因；work=auto 无；review 仅非危险 retry；question/abandon 无。同包 pending 时 approval/merge 回退 `PendingManualRework.CandidateSHA` 展示候选，waiting/needs-human 摘要如实（旧待验收候选失效/等待停止证据/不可确认合并，不称审查通过；Pending=false/ExpectedDigest=""/ManualOnly=false）。UI：`m3CardActionRework="rework"`、`m3CardCommandKindManualRework="manual.rework"`；`m3CardNativeActions` approval=`[approve,rework]`、merge=`[merge,rework]`、abandon=`[abandon]`；按动作逐个渲染/各自 Enabled/DisabledReason，强制 Dangerous=true；`CardAction("rework")` 只建 pendingConfirm（NeedReason、NeedReviewedDiff=false、ReviewedDiff=false、冻结 RunID/PackageID/CandidateSHA+merge ExpectedDigest/ManualOnly/WorkMode），0 sink；Confirm 重读最新 View/overlay 校验 kind/Enabled/未终结/绑定一致/Reason 原文 TrimSpace 非空，ReviewedDiff 仅 approve 要求；payload 精确 6 键 `{runId,packageId,candidateSha,confirmed:true,reason,actor:"local-user"}`；`m3ManualReworkActionID` 覆盖 kind/RunID/CardID/PackageID/CandidateSHA/confirmed/actor/Reason 原文（同内容稳定、改绑定/原文换 ID、无时间/随机、不含 ReviewedDiff/ExpectedDigest）；成功清确认/Notice、不本地改卡/状态/不写 feed/旧 Submit；失败保留确认+输入+真实 Notice；取消/切换清。`manual.rework` 也走默认 `ConfirmCardActionAsync`（approve/merge/rework 异步、abandon/answer 同步；CardSubmitting/输入冻结/重复拒/取消忽略/sessionEpoch+token；等待文案按动作区分「合并结果」/「人工打回结果」；提交中拒绝 Notice 用实际在飞动作）。workbench `SubmitCardCommand` 白名单新增 `engine.CmdManualRework`（共六 kind）；`cardCommandUsesCachedFailureRetry` 仅 manual.approve/package.merge/manual.rework false，answer/stop.abandon/rework.retry true；必填 ID/RunID/SessionID/ctx/submitMu/透传/finishCommand/Warnings→lastWarning→Notice/stop.abandon 投影预检/旧 Submit 不扩不变；真实 Engine 拒绝保真、真实 accepted→坏 feed Warnings→同 ID Duplicate→续改新 HEAD 完成链路有测试。
- **测试/审核**：Engine `3d3f2c3`（18 文件：10 改 + `manual_rework.go` + 7 个 P4d-2 测试文件）；客户端 `702260a`（12 文件）。Engine 独立审核三轮：首轮 I-1~I-4+Minor → 二轮 I-4 直接路径关闭、J-1 队列启动失败/J-2 completedReplay 未校验 Done/J-3 不可逆屏障 claim → 三轮**通过**（终审 `^TestManualRework` 15/15 顶层 PASS 259.207s；P4d-1+Cards+P4c 37/37 PASS 312.962s；cancel 8/8 PASS 15.596s；保留 M-1/M-2 Minor 见 HANDOFF §10.4）。客户端独立审核首轮通过（UI 33.229s、P4d P4 定向 181.098s、workbench 全包安静 307.264s；首轮仅既有 Git probe 噪声隔离 PASS）；Minor-1/2/3 修复后复审接受（UI 18.875s、真实 accepted 链路 `-count=2` 30.324s）；实现者最终树 UI 46.634s、P4 定向 15 顶层 199.544s PASS。P4d-1 retry 冻结断言、P4c 有效 pending/merge/approve/ManualOnly/互斥/blocker 断言未削弱；`cards_test.go`/`manual_merge_test.go` 的唯一动作断言改为 `len==2` + 命名主动作+rework 精确检查。
- **边界（非阻塞，HANDOFF §10.4 有完整清单）**：终审保留 M-1（needs-human claim 未覆盖非证据 StepFailed/StepNeedsHuman 且 WriteState≠none 的非可恢复屏障；handler 仍真实验证）、M-2（completedReplay 冲突 ErrDuplicateID 可能被 ledger 缓存；不影响业务状态）；claim 不读 ScopeManager/Git（真实 HEAD/脏/已合入/停证不足仍可能 enabled→handler 真拒/needs-human）；`loadFromDisk` 未新增 pending 文件↔Engine 摘要对账；受理 persist 失败后收尾前崩溃窗口未专测（旧 pending 已 Invalidated）；单 run 单 PendingManualRework；needs-human 恢复需新 ActionID；已发布无 FixFiles/新 worktree；旧 mission MERGE_HEAD 不自动清；Git/Scope 校验在 loop 同步（UI 已异步）；普通队列/自动 rework/非 manual Resume 启动失败保持原语义；手动续改已交付取消按既有 settle 可能计 1 轮；无真窗/控件树；UI accepted 确认为分段覆盖；最终 J 修复树上 workbench 全包未由主控重跑（J 前客户端全包 PASS，最终树 P4 定向/UI 全包 PASS）。**P5 CLI 切 Engine 随后已在 Round 12 落地（见 §27）；P6 清理/默认切换、P7 验收缺口（写角色/工作包/每角色多成员多实例选择/协同）未做；桌面默认后端仍 LocalEngine；真实认证/模型/窗口/安装仍 BLOCKED；全仓/全量 vet/交叉/acceptance/真窗未跑（HANDOFF §11.2/§11.5）。** P4d-1 时点「P4d-2 未实现」以本节为准。

---

## 27. P5 落地记录（2026-12-26 早晨；`coagents-cli run`/`sessions` 切真实 Engine）

- **范围/提交**：Round 12 提交 `1a050b7`（9 文件，+3605/-35；`internal/workbench/app.go`、新 `runcli.go`/`sessions_read.go`/`sessions_read_file{,_windows}.go`/`p5_*_test.go`、`cmd/coagents-cli/main.go`/`main_test.go`）。未改 `internal/engine`/`internal/ui`/`cmd/coagents`/P4 语义/桌面默认后端。`run`/`sessions` 不再使用 `ui.LocalEngine`，不读写 `<GlobalDir>/runs` 归档；`scan`/`probe`/`doctor` 仍控制面（LocalEngine/discovery），桌面 `-backend local` 默认与 `-backend engine` opt-in 不变。
- **Publisher 接缝**：`EngineAppOptions.OnProjection func(engine.Projection)` 可选；nil 时不传 `WithPublisher`（旧行为不变）；非 nil 时经 `engine.WithPublisher` 在 Engine loop 内、持久化完成后回调；约定只做非阻塞通知，禁止回调内同步调 Engine/Backend。`RunEngineTurn` 包装为先调调用方观察者再向容量 1 chan 投递，配合 100ms ticker 兜底与 ctx 等待，不忙轮询。
- **run 真实 Engine 路径**：`workbench.RunEngineTurn(ctx, EngineRunRequest)` 经唯一入口 `OpenEngineApp`（数据根 `.engine.lock`→store→driverboot→AgentRunner/Engine→Backend），defer Close 覆盖成功/失败/取消/超时且关闭错误不吞。`open-workspace`（Dir/Role/Model/DriverID）→ ActiveSessionID（草稿）→ `submit-input`（SessionID=active、Text=原始 prompt）→ 复核草稿清除 → 在前后投影中按 SessionID==active 且新 ID 唯一定位本次 run。写角色/未知角色由 Backend/Engine 真实拒绝（不创建会话、不绕过）；锁冲突/无可用驱动保留 sentinel 与真实诊断，不回退 LocalEngine；不同数据根可并行；同根串行由 `.engine.lock` 互斥。
- **终态/finish 安全**：`Finished→completed`（须只读核实 `<RunDir>/engine-state.json` 的 run.ID==runID 且 Finished==true，防 `cmdFinishRun` 先置内存 Finished 后 persist 失败被误报）；`NeedsHuman→needs-human`（不 finish、不假成功、真实 Reason）；无 queued/running/cancelling 且存在 pending `QuestionRequest`→`pending-questions`（不 finish，交由桌面/后续回答）；仅无在飞且无 pending 才提交 `CmdFinishRun`（`Command{ID:"cli-finish-"+runID, RunID, Payload:FinishRunPayload{RunID}}`），并由投影/磁盘确认 Finished 才 completed。finish 被 in-flight 拒绝/未接受时重读投影：在飞→等待后用 `cli-finish-<runID>-<n>` 重试（避开 Engine ledger 缓存的 rejected 回执）；needs-human/pending→如实非成功；真实错误→error。绝不在 needs-human/pending/在飞/ctx 结束时 finish 或声称 completed。`EngineRunResult` 所有字段来自真实投影（`Final`=StepOrder 最后 done 非空原文）。
- **超时/信号取消**：main 用 `signal.NotifyContext(os.Interrupt, syscall.SIGTERM)`，cmdRun 用 `-timeout`（默认 30m，0=无限）包 `context.WithTimeout`。ctx 在 run 完成前结束：对仍有在飞步骤的 run 经 `Backend.Submit(ui.Command{Kind:"cancel", SessionID, Fields:{"runId":runID}})` 请求真实 step.cancel（失败记 Warnings）；用独立 5s grace ctx + 通知/ticker 观察收口；不调用 finish；返回 `cancelled`/`timeout` + 包装 ctx.Err（`errors.Is` 成立），State 等为收口后真实投影；Close 仍释放 Engine/Agents/Store/锁。入口/Open 后/open-workspace 后 submit 前/循环顶/finish 紧前均查 ctx；已结束不提交输入、不在 ctx 结束后 finish；若同刻已真实 Finished 且磁盘确认则如实 completed。
- **CLI run**：flags `-dir/-role/-prompt`（TrimSpace 判空必填，原文透传）、`-model/-driver`、`-data-dir`（空→`workbench.DefaultEngineDataRoot()`，与桌面 `-backend engine` 共用默认根）、`-scan`（默认 true）、`-timeout`（默认 30m，负 exit2）；`COAGENTS_GLOBAL_DIR` trim 后空→OpenEngineApp 默认；`COAGENTS_DSH_PERMISSION_MODES` CLI 本地 parser 与桌面同语义（非法 exit1、不启动引擎）。输出 `run=<id> session=<sid> outcome=<...> state=<run.State> steps=<n>`；仅 completed 打印真实 Final；needs-human 仅 stderr 真实 Reason；pending/cancel/timeout 不打印 Final；warnings→stderr；错误完整透传不双前缀。退出码 completed=0；needs-human/pending/cancel/timeout/error/Close 失败/缺 ID=1；参数错误=2；`-h`=0。`needs-human`/`pending-questions` 为 nil error 的非成功 Outcome，调用方须同时检查 Outcome+error。driver/model 不输出。
- **sessions 只读**：`workbench.ReadEngineSessions(dataRoot)` 只读 `<DataRoot>/sessions/*.json`（SessionState）与 `<DataRoot>/runs/*/engine-state.json`（`{"run":RunState}`）；不打开 Engine、不取 `.engine.lock`、不启动 Runner/Agent/模型、不写/迁移/删/自动推进 PendingManualRework；可与运行中 Engine 并发（逐文件原子快照，非跨文件事务；瞬时 missing-run/orphan 如实呈现）。root 缺失→空（不建目录）、root 存在非目录→带路径 error；损坏 JSON/缺 session id/重复 session id/缺 run 对象或 id/不可读/`sessions` 或 `runs` 为普通文件/重复 run.ID/`run.ID != 目录名`→带真实路径 error；跳过目录、以 `.` 开头临时文件、非 `.json`/`.bak`、无状态文件的 run 目录。排序 session ID 升序；run 按 CreatedAt 升序、同时间 ID 升序；orphan run 保留真实 SessionID 列 `orphan-runs (session-missing)`；Session.RunIDs 引用缺失列 `missing-run`（不猜）。Windows 以 `x/sys/windows.CreateFile(GENERIC_READ, FILE_SHARE_READ|WRITE|DELETE)` 只读打开避免阻塞 Engine 原子 rename；非 Windows `os.ReadFile`。`-data-dir`（空→默认根）、`-json`；非 JSON 输出 `data-root:`、session 行、缩进 run 行与 orphan/missing 提示；空集明确提示不输出 LocalEngine 假会话；读取失败 exit1。
- **审核/修复**：独立只读审核 `review-p5-cli` 首轮通过（无 Critical/Important；6 Minor M-1~M-6）；实现者修 M-1~M-5 后原审核员定向复审通过（5 项关闭；N-1~N-3 非阻塞）；M-6（finish in-flight 拒后换 ID 重试分支无直接确定性测试）保留残余。修复：root-as-file error、空白必填 TrimSpace exit2、ctx 窄窗检查、completed 磁盘确认（落盘失败不报 completed）、sessions run 重复/目录名不一致 error。
**P6 小切片（共享 parser）与 P7 设计/P7a/P7b 随后已在 Round 13 落地（见 §28）；P7c（自动审阅/gated 提交）、P7d（每成员 worktree）、P7e（协作 E2E）未做；默认后端仍 LocalEngine；真实认证/模型/窗口/安装仍 BLOCKED；全仓/全量 vet/交叉/acceptance/真窗未跑（HANDOFF §12.2/§12.5）。**

---

## 28. P6 小切片与 P7a/P7b 落地记录（2026-12-26 上午；角色团队配置 + 计划派发；历史记录，P7c 见 §29）

- **Round 13 提交**：`c2733db` P6 共享 `driverboot.ParsePermissionModes`（6 文件 +149/-85；桌面/CLI 删除本地 parser，错误文案/前缀/退出码逐字保持；旧 parser 测试调用切共享、断言全保留；审核 0/0/0 通过）；`fd5c164` P7 冻结设计 `docs/superpowers/p7-collaboration-plan.md`（583 行）；`736708b` P7b Engine 计划→工作包自动派发（4 文件 +2742）；`1b3f906` P7a 角色多成员/多实例团队配置（12 文件 +3625/-13）；随后 HANDOFF §12/§0/§3/§11 指向与本 §28。P7a 写集 `internal/roles/**`、`internal/workbench/{roles_config*,backend.go,control.go}`、`internal/ui/{m1.go,m3.go,mygo.go,m3_role_team*.go}`；P7b 仅 `internal/engine/**`；互不重叠，旧测试文件未改/断言未弱化。P6 另只读审计 `SessionService`/`RecoveryService`（生产无调用路径，仅未接线薄挂接；6+7/19 测试依赖；未删，建议标记弃用、不与 Engine 同根双写；见 HANDOFF §12.3/§12.4）。
- **P7 设计关键修正（实现依据，写 P7c–e 必读）**：① 旧 `enqueueReviewForPackage` 无调用且质量不足（reviewer 由 map 非确定选择、prompt/Plan 弱、无 ShardID/候选绑定），不复用；② 带 `ReviewShards` 包若走 legacy `applyReview` 会直接 needs-human（delivery.go:1313-1327），自动审阅必须完成→构造 `ShardMeta`→`cmdSubmitReviewGated`；③ 无 shards 永远到不了 enabled merge 卡（legacy pass 不设 ReviewCandidateSHA、manual publish(gate=nil) 不登记 pending；`mergeActionClaim` 要 pending），所以 P7 自动派发必须自动配置至少 1 个 ReviewShard 走真实 Gate，不新增无 shard/legacy 合并旁路、不替 reviewer 伪造声明；④ 自动派审必须显式 opt-in（`PackageState.AutoReview`），否则会破坏大量等待 AwaitingReview 后手工 review.submit 的旧测试；⑤ 多 coder 共享 worktree 只能全序依赖链串行，独立包会因 `AuditDiff(base..cand)` 把前包 owns 判越界；并行/隔离需每成员 worktree（P7d）。
- **P7a 落地**：`roles.RestoreWorkspaceDefault`（只删 workspace override）。workbench `Backend.Submit` 白名单新增 `set-role-members`（Fields `role/workspace/scope/members(JSON [{"localId","agent","model"}])`）与 `restore-role-default`（Fields `role/workspace/scope`）；仅内置 analyst|coder|reviewer；scope user/workspace/空 effective（workspace>user>builtin；显式 user 遇 workspace 遮蔽拒并说明；workspace 须 `b.workspaces` 或当前草稿/已恢复会话 Dir `roleWorkspaceOpen`）；以当前生效模板为 base 仅替换显式 `Decl.Members`，保留 Prompt/Owns/Sandbox/Approval/Schema/Name 等；成员校验（1..32、localID 白名单/大小写保留小写去重、agent 精确 available 实例、model follow/pick 与 driverboot `Caps.ModelOverride`/Models 同口径、analyst/reviewer read-only、coder 非只读）；`boot.ResolveBindings` 整组预检（证书/PermissionModes/sandbox/model）失败零副作用；**boot==nil（仅 legacy/嵌入，生产恒非 nil）跳过整组绑定预检**（设计原写 ValidateEntryBinding 回退，但该 API 不做实例继承会恒拒正常模板；有意偏差，仍做成员级校验与未知实例拒，文档同步）；保存/恢复只写删模板并 invalidate roleCache，不调 Engine/不改冻结会话/旧 run/不改 Workspaces 投影。默认成员统一按 `FrozenRules.Roles` 声明序取 DefaultRole 首个启用且自洽成员（`defaultMemberID/defaultMemberFacts/defaultMemberInstanceID/newSession`）；仅无该角色声明回退旧 legacy（role.role→字典序）；new-session 草稿 DriverID 仅当默认成员已解析实例仍在 `b.instances` 时继承，否则留空走既有规则。UI：`RoleMemberSummary`/`RoleTemplateSummary` 新字段（Members/Sandbox/MembersEditable/Modified；仅内置可编辑，LocalEngine/自定义只读）、`M3View.RoleTemplates/DiscoveryInstances/RoleEdit`、M3Controller `OpenRoleEditor/CloseRoleEditor/AddRoleMember/RemoveRoleMember/SetRoleMemberField/SetRoleDraftScope/SaveRoleDraft/RestoreRoleDefault`（index-based；Save 发精确 ui.Command；成功清草稿不本地改投影；失败保草稿+Notice；不可编辑不发命令）、M3Actions 新回调 + renderM3Root 生命周期 `roleSigs` + inline `renderM3RoleTeams`（成员展示/可用实例与模型选择/添加移除/scope/保存取消/恢复默认）；NewSession/OpenWorkspace 清草稿。
- **P7a 审核**：`review-p7a-role-team` 首轮不通过（Important：I-1 多成员默认角色 new-session 继承字典序成员 Model/实例 → 统一声明序；I-2 重启恢复会话后 workspace 不在 b.workspaces → `roleWorkspaceOpen` 接受 known 会话/草稿 Dir、未知仍拒；M-1 自定义角色误显示可编辑、M-2 boot==nil 预检恒拒、M-3 实例消失继承）→ 原实现者修复 → 定向复审通过（I-1/I-2/M-1/M-2/M-3 全关闭；审核员真实探针/新测核实）。验证：P7Role 11 顶层/38 子测 PASS 34.369s（主控 34.338s）；UI 全包 18.952s/20.799s PASS；roles 0.157s；workbench 全包实现者 PASS 489.629s，审核员一次 FAIL 354.359s 仅旧 P4c Git R6016 噪声隔离 PASS 15.37s；主控提交后首次 P7Role 在重启用例 `M3 OpenWorkspace` 遇 Git 瞬时校验失败（报“非 Git 工作区”），隔离 PASS 2.16s、`-count=3` PASS 15.695s、安静全组 PASS 34.338s。
- **P7b 落地**：仅 `finishStep` 只读无包 analyst Done 且 `applyQuestionsFromStep` 无错、无已有包、无 pending blocking 问题、无其它 needs-human 屏障（仅本机制自有拒绝可重试）时，读取最近已收集 analyst artifacts `plan.json`/`spec.md`（SHA==DigestBytes、StepID/Path 校验）；`IndexSpecACs` 非空 KnownACs；冻结 coder/reviewer 成员（只读 reviewer 被改可写→拒）；`ValidatePlan` + 额外包 ID 白名单/AC 非空/显式 assignee/owns 规范化+大小写折叠重叠/全节点环/全序 depends 链；空 assignee 按包索引轮转 coder，reviewer 按包索引轮转每包 1 个只读 shard（`<pkgID>-sh1`、RequiredAC=包 ACs、AllowReassign=false、候选相关字段留空由 gate resolve）；写 authority handoff spec/plan 后 `registerPackages` 并置 `AutoReview=true`；真实包 prompt（含 outbox 真实白名单路径、handoff 路径、只写 owns、commit 含包 ID、不伪造测试/依赖状态）；`plan.dispatched/plan.rejected` 事件+确定性 system feed；`len(Packages)>0` 幂等早退；needs-human 屏障与原因归属（`RunState.PlanRejectedReason` 仅自有拒绝可清/覆盖，其它原因保留、不追加到自有清理）；失败零包零步/root 不冒认、register 失败内存回滚；旧 `CmdSubmitPackages`/`session.start.Packages` 包 `AutoReview=false`/旧行为不变；P7b 不派 review step、不自动 gated submit。新字段 `PackageState.AutoReview`、`StepSpec.ShardID/ReviewRound`、`RunState.PlanRejectedReason` 零值兼容。
- **P7b 审核**：`review-p7b-dispatch` 首轮不通过（I-1 缺 needs-human 屏障：同一步语义无效 questions.json 或既有 needs-human 后仍派包并启动写者（overlay 实证 packages=2 writerCalls=1）；I-2 rejectAutoPlan 覆盖其它 cause、后续有效重试误清原失败）→ 原实现者修复 + 补 M-1 大小写折叠、M-2 handoff/register 失败注入、M-3 无 plan 旧行为/旧包 AutoReview=false/disabled/unbound 负例、M-4 真实 outbox 白名单 prompt → 定向复审通过（I-1/I-2 关闭，O-1~O-3 非阻塞）。验证：P7 组 PASS 237.479s（15 顶层/23 子测；实现者 250.849s）、旧回归 67.786s/117.471s PASS；提交后 smoke 3.722s、vet/build/diffcheck exit0。
- **P7b 自动派发当前边界/残余**：P7c 未做 → 自动派发包完成后停在 AwaitingReview（无自动审阅/无 merge 卡）；P7d 未做 → 共享 worktree 全序链串行（写者在用户工作树/分支，非并行/隔离，未提交脏树/用户并行编辑风险）；P7b 对所有 Engine 路径（含 CLI run/桌面）生效 → P7c 前 CLI 可能对停在 AwaitingReview 的 run 报 completed（未审未合并；P7c/P7e 需定语义/提示）；persist 失败沿用 `_ = persistRun` 既有窗口未注入；handoff 写后失败 root 可能残留不冒认；`reviewMeta` 防伪/真实 reviewer 遵从性未验（P7c 设计）；大小写折叠为保守跨平台策略；同包多 reviewer 分片/自动 analyst 终验/work=auto 生产入口/`main=auto`/自动 finish 未做（P7f 后延）。
- **P7a/P7b 验证汇总**：详见 HANDOFF §12.2；P6 `ParsePermissionModes` 22 子测+独立性；P7b P7 组最终 237.479s、旧回归 67.786s；P7a P7Role 11 顶层/38 子测 34.338s、UI 全包 20.799s、workbench 全包实现者 PASS 489.629s（审核员多轮遇既有 Git 噪声隔离 PASS）；**未跑** engine 全包（当前树；旧树 Round 11 PASS 1050.321s）、全仓 `go test ./...`、全量 vet、三端完整交叉、acceptance、真窗/真模型/安装（未授权 BLOCKED）、`-race`（CGO=0）。**P7c（自动审阅/gated 提交）、P7d（每成员 worktree）、P7e（协作 E2E）仍未做；默认后端仍 LocalEngine；`coagents-cli run -role coder` 仍拒；真实认证/模型/窗口/安装仍 BLOCKED；不要把 P7a/P7b 完成当作验收目标完成。**
- **Round 14 追记**：本 §28 中“P7c 未做/自动派发包停在 AwaitingReview/无 merge 卡”等描述是 Round 13 结束时的历史状态；**P7c 已在 Round 14 落地于 §29（`eeb85ed`）**。P7d（每成员 worktree/并行隔离）、P7e（协作 E2E）、最终整体验证仍待做；默认后端仍 `LocalEngine`，真实门仍 BLOCKED。

---

## 29. P7c 落地记录（2026-12-26 下午；自动审阅派发 + `reviewMeta` + 自动 gated 提交；历史记录，P7d/P7e 见 §30）

- **Round 14 提交**：`eeb85ed`「feat: automate package review dispatch and gated submission」，仅 `internal/engine/**` 5 文件 **+3019/-33**，已推送且 `origin == HEAD == eeb85ed`。新增 `p7_auto_review.go`（598 行）/`p7_auto_review_test.go`（2212 行，20 顶层/30 子测）；改 `delivery.go`（finishStep default/rework Done 写者路径分流 + launchStep quarantine）、`scheduler.go`（同 worktree 审阅与在飞步骤互斥 + launch 失败 pkg 归约 + 旧 helper Deprecated 注释）、`p7_plan_dispatch_test.go`（仅因自动审阅合法行为最小适配，经独立审核确认未削弱 P7b 原断言）。**未改** `publication.go`/`review.go`/`gate.go`/`state.go`；gate/gated 判据零改动，无 legacy 合并旁路。P7b 旧测试（auto_merge/cards/manual/e2e 等）零改动。
- **自动审阅派发**：仅 `finishStep` default 写者完成（initial/continue/resume/cold-start）与 `StepKindRework` Done 后、已 `CodeVersion++`/invalidate 时调用 `dispatchAutoReviews(st,pkg,writer)`；无 scheduler 全局扫描。条件：`pkg.AutoReview && !ReviewPassed && Status==AwaitingReview`；同包 `Kind==Review && ReviewRound==CodeVersion` 任一状态去重。任何不满足（缺 shard、writer 非本包/只读/未 Done、`WriteState` 非 `WriteWritten`（含 WriteNone/Unknown）、缺冻结 session、AC 覆盖不合法、候选 worktree 空）→ fail-closed needs-human 真原因 + system feed（cause `auto-review`）；逐 shard 全量校验（ShardID 唯一、Sandbox 空/read-only、Member binding/role/disabled/reviewer read-only/自洽、step ID 冲突）后才统一创建，零部分派。StepSpec：`Member=shard.Member`、`RoleID=reviewer`、`ShardID`、`ReviewRound=Round=CodeVersion`、`Cwd/Worktree=packageCandidateWriter`（候选写者 worktree）、`ReadOnly=true`、`TargetReview=true`、`Owns=copy(pkg.Owns)`、`ActionPlan{WriteKeys:{Complete:true,Keys:nil}}`、`FrozenRulesDigest`、reviewer binding 的 Agent/Driver/Entry/EntryVersion/BackendSessionID、`buildReviewPrompt`、`fillRoleStepSpec`（reviewer RolePrompt/Schema/OutboxOwns）；step ID=`review-<pkgID>-v<CodeVersion>-<ShardID>`；只 enqueue 不直接 launch；`Status=PkgReviewing`、`ActiveStepID=末个 review step`；不调旧 `enqueueReviewForPackage`。prompt 用真实包 ID/Goal/Owns/ACs/RequiredAC/spec 路径/候选 HEAD/只读/唯一 outbox `review.json`/reviewMeta 契约/真实示例，不编造。
- **同 worktree 审阅互斥**（Round 14 审核 I-1）：`scheduler.canAdmit` 第 1b 条遍历全部 runs 的**在飞（Running/Cancelling）**步骤：`stepWorktreeIdentity(firstNonEmpty(Worktree,Cwd))` 相同且 `Kind==Review || TargetReview` 涉及任一方 → 不准入。queued review 不阻挡，多个 queued review 顺序准入（同 worktree 同时至多 1 个在飞）；非 review 只读旧并发不变，不改依赖/写域/读域/tombstone/成员锁/队列。目的：共享 worktree 的 outbox collector 会把异成员 outbox 变化归因当前只读步骤，故 review 不能与其它步骤并发；多 shard 自然串行。
- **review 完成只走 gated 提交**：`StepKindReview` 分支 `if pkg.AutoReview`：raw 空→fail-closed「自动审阅者未产出 review.json」；非空→`submitAutoShardReview`。**AutoReview 包任意 review step 永不进入 legacy `applyReview`**（含 stale round/未知 shard/成员不匹配→needs-human）。`submitAutoShardReview` 校验 `ShardID`、`ReviewRound==pkg.CodeVersion`、shard 存在且 `spec.Member==step.MemberID`、`verdict.ValidateReview(raw)`；候选=`packageCandidateWriter(st,pkg)` worktree 的 `git rev-parse HEAD`（须 40 位 OID）；构造 `ReviewSubmitPayload{RunID,PackageID,ReviewerMember,ReviewRaw,CommitSHA,ShardID,ShardMeta}` 后**直接调用既有 `cmdSubmitReviewGated`**（候选再核验/独立只读 reviewer/审计 base/clean/AC coverage/ReviewGate 判据/旧 Approved/pending 检查全保留）。pass→`ReviewPassed/ApprovedSHA/ReviewCandidateSHA/PendingDigest/PendingCandidateSHA/PendingManualOnly=false`，manual 登记 pending、merge 卡 `[merge,rework]` enabled；blocker→既有 `startReworkAttempt`（同成员/worktree/backend session，新轮 `CodeVersion++`→再派新 review）；incomplete→保持 Reviewing；真实业务错误→pkg NeedsHuman 真原因（不吞、不误清其它包/其它原因）。`AutoReview=false` 旧包逻辑与旧测试原样。
- **`reviewMeta` 冻结契约**：reviewer 在 `review.json` 额外声明顶层 `reviewMeta{files[],coveredAcs[],toolchain}`；缺/null/错类型/空 files/空元素/空 coveredAcs/空元素/空白 toolchain→needs-human，Engine 不替 reviewer 补任何字段。`coveredAcs` 只能含本 shard `RequiredAC`（未知/未要求→拒）且须全覆盖（缺→列出缺 AC）；`files` 只做非空+非空元素校验并映射 `RequiredFiles/OwnedExact`；`toolchain` 原文作 `ShardMeta.Toolchain`。**`files`/`toolchain` 为 reviewer 自报，Engine 不核文件存在/是否在 owns/真实工具链：设计既定弱防伪边界，非强证明。**
- **Coverage 只认权威 root spec**（Round 14 审核 I-2）：`autoReviewSpecBytes(st)` 仅读 `st.HandoffDir/spec.md`（为空回退 `e.st.RunDir/handoff/spec.md`，与 launchStep 复制进 worktree 同源）；缺失/空→needs-human；**不再优先/回退 `latestAnalystArtifact`**（派发后继续对话更新 spec 不参与本包 Coverage）。用 `verdict.IndexSpecACs(rootBytes)` 得真实 span：每个 RequiredAC 都须有 span，`Coverage[i]={AC,SourceRef:"spec.md:<StartLine>-<EndLine>",SpanDigest:store.DigestBytes(span.Raw),Complete:true}`。ShardMeta：`RequiredAC` 副本、`RequiredFiles/OwnedExact=files`、`Toolchain`、`Dependencies/RequiredDomains` 显式空数组、`Source="review"`；RunID/Member/Artifact/Base/RuleDigest 留空由 gate resolve。
- **跨轮 review 隔离 / 跨卷安全 quarantine**（Round 14 审核 I-3、I-4）：`launchStep` 在复制 handoff（`copyAuthorityToWorktree`）后、before outbox snapshot 前调用 `quarantineAutoReviewOutbox`；仅 `Kind==Review && pkg.AutoReview` 把共享 worktree 中 `outbox/<member>/review.json` 移至 `runDir/outbox-quarantine/<safePkgID>/<safeStepID>/review.json`（重名 `review-N` 后缀；审计保留、只增不 GC）。上一轮文件不再在 before 快照：本轮 reviewer 写**相同字节**也会被 collector 收集（I-3）；本轮不写→raw 空 fail-closed，绝不复用旧 pass。移动 `moveAutoReviewOutboxFile`：先 `os.Rename`；任何 rename 失败（Windows 跨盘默认数据根 C:/工作区 E: 等）→读 src→`writeFileAtomic(dst)`→回读 `bytes.Equal` 校验→成功后才删 src；写/校验失败清半成品 dst、保留 src；删源失败保留 src+已验证 dst 并报错；fallback 失败沿 quarantine→launchStep fail-closed。quarantine 不跳过；legacy/non-review 不移动；test-only 可替换变量注入 rename/写/删失败（无 `t.Parallel`）。
- **launch 失败归约**：`recordAutoReviewLaunchFailure` 仅对 AutoReview review step 在 scheduler 通用 launch 失败分支（置 step/run NeedsHuman 后）把 pkg 置 `PkgNeedsHuman` 且 `Reason/AutoBlockedReason` 为真实 launch 错误；不改 step 字段/`pkg.ActiveStepID`/run 原因；manual resume 特支/legacy 不误伤。
- **Round 14 审核与修复**：`review-p7c-auto-review` 独立只读审核，overlay 探针仅在 TEMP。首轮不通过 **I-1/I-2/I-3**（并发只读 foreign-outbox 误归因锁 reviewer；Coverage 取最新 analyst spec 致 digest 不一致/删 AC 误拒；同字节跨轮 review 被判未变化→误报未产出）→ 修复 → 定向复审确认三项关闭但发现 **I-4**（quarantine `os.Rename` 跨卷失败→默认 Windows 布局第二轮自动审阅无法启动）→ 原实现者修跨卷安全移动+launch 失败归约 → **定向复审通过**（I-1~I-4 全关闭，无新阻塞；P7b 测试适配仍判可接受）。
- **验证汇总**（详见 HANDOFF §13.2）：审核员 `^TestP7AutoReview` **PASS 277.200s**（20 顶层/30 子测；实现者 241.243s；I-4 定向 37.099s）；`^TestP7PlanDispatch` PASS 218.421s（实现者 189.404s）；重点旧回归 PASS 69.001s/108.675s/226.624s；overlay 7 探针 PASS 54.439s（含真实 C:/E: 跨卷直测+全链路）；主控提交后 I-4 smoke PASS 30.382s、vet/build/diffcheck exit0。
- **本轮残余/边界**：`reviewMeta.files/toolchain` 弱防伪如上；**P7d 未做**——仍共享 worktree、写者提交在用户当前工作树/分支、全序 depends 链串行（非并行/隔离）；P7d 每成员 worktree 下需复核 `canColdStart` 保守 needs-human 与 review 互斥/quarantine 路径；**P7e 未做**——无真实 Engine/git+fake Agent 的 analyst→多 coder→多 reviewer→M3 `package.merge` 跨包 E2E、无自动 analyst 终验、生产每包 1 shard（多 shard 仅测试追加串行）、`work=auto`+AutoReview 未实测；CLI `run` 可能在包已审待人工合并（无在飞）时报 completed（未合并），P7e 需处理/提示；root spec digest 未固化（外部派发后改 root 无漂移检测）、quarantine 只增不 GC、重启/部分 shard 不自动重放、无效 meta 不自动重派、persist 失败未注入、MaxRounds 用尽未另加自动测试；P6 默认切换 defer，默认后端仍 `LocalEngine`。**未跑**：`internal/engine` 全包（当前树）、全仓 `go test ./...`、全量 `go vet ./...`、三端完整交叉 build、acceptance-check/tag vet、真窗/真模型/安装（未授权 BLOCKED）、`-race`（CGO=0）。**P7d/P7e/最终整体验证未完成，不要标 goal complete。**

---

---

## 30. P7d/P7e 落地记录（2026-12-26 傍晚；每成员 worktree、真实协作 E2E、CLI awaiting-merge、最终整体验证）

- **Round 15 提交（已推送同步；之后仅文档提交）**：`c3eb11f`「feat: isolate automatic packages in per-member worktrees」P7d（9 文件 +2146/-67；`internal/engine/p7_plan_dispatch.go`/`publication.go`/`manual_commands.go` + P7 tests + `internal/worktree/manager.go` + cleanup/rollback tests）；`ac5da95`「test: cover P7 collaboration through real Backend and M3 cards」P7e-1（test-only 2 文件 +1342：`p7_e2e_helpers_test.go`/`p7_collaboration_test.go`）；`dbb5b45`「feat: report awaiting-merge when CLI leaves collaboration packages unmerged」P7e-2（5 文件 +1368/-42：`runcli.go`/`p7_cli_test.go`/`runcli_awaiting_internal_test.go`/`cmd/coagents-cli/main.go`/`main_test.go`）；`d46298f`「test: harden engine git fixture against known Windows output noise」最终验证 test-only 加固（2 文件 +75/-4：`internal/engine/auto_merge_test.go` 顶层 helpers、`internal/engine/auto_git_noise_test.go`；独立审核 task-47 通过）。
- **P7d 派发/校验**：仅 `maybeDispatchPlanFromAnalystStep` 自动路径，顺序=`ValidatePlan` → **先 `assignAutoPackages`** → `validateAutoPlan`（最终 Assignee 同成员按包序后者必须传递依赖所有同成员前序包；不同成员独立包无需 depends；包 ID/AC/owns 重叠/全节点环/显式 assignee 校验保留）→ `writeAuthorityHandoff` → `createAutoPlanMemberWorktrees` → `registerPackages(..., worktrees, ...)`。按最终包序去重 coder 成员，用 `worktree.NewManager`/`CreateMemberWorktreeAt(ctx, member, st.BaseOID)` 建 `coagents/<run>/<member>` 分支与 `<repo>/.coagents/worktrees/<run>/<member>` worktree；同成员多包共享其唯一 worktree，未分配成员不建；`st.BaseOID` 非当前 mission HEAD；frozen binding/digest 未改。
- **P7d 路径绑定**：`Worktrees[pkgID]` → `pkg.Worktree`、initial `Cwd/Worktree`；自动 review `Cwd/Worktree=packageCandidateWriter`（候选写者成员 worktree）；rework/manual resume 同源；quarantine 作用于候选 worktree 的 `.coagents/outbox/<reviewer>/review.json`；同 worktree 审阅互斥/同成员/写域/Unknown/依赖/tombstone/停证门禁保持。写者候选独立从 base 分叉：`AuditDiff(base..cand)` 只含自身 owns，main HEAD/主工作树/mission 不被写者触碰。
- **P7d 失败原子性**：engine 仅把 `CreateMemberWorktreeAt` 成功返回的计入 `created`；失败/register 失败→内存回滚（register 时）+ 逆序 `CleanupWorktree(keepRef=base,allowDiscard=true)` + `DeleteMemberBranch`（仅精确 `coagents/<run>/<member>`，拒 mission/其它；清理失败保留原错并追加遗留）。`CreateMemberWorktreeAt` 自身：创建前确认 path/branch 不存在并 snapshot `.git/worktrees`；`git worktree add -b` 失败（含 branch 已建后 admin/checkout 失败）→ fresh 15s ctx 回滚：尝试 worktree remove --force --force、仅清本次 wtPath（创建前不存在）、仅清新增且 gitdir 指向本次 wtPath 的 admin 条目、show-ref 存在则 branch -D；清理失败 errors.Join 保留原错+遗留。engine 每成员独立 fresh 30s ctx（NewManager/setup/cleanup 各自独立），成功清理后同 run 重试可创建；不删既有分支/路径/其它 worktree/mission；manager rollback 失败的真实遗留需人工清理（如实原因）。
- **P7d 独立包真实合并修复（C-1）**：未决写域扫描与 `admitPublishScope` 原先只放行当前包 closed writer 预留，导致不同成员独立 AutoReview 包在首包合并时被另一包正常已完成写者预留挡成 needs-human。新增 `PublicationRequest`/`ManualWorkRequest` 的 `PeerAutoClosedWriteIntents`/`PeerAutoClosedWriteKeys`（及 `coMergeClosedAutoScopeIntents`/`coMergePeerAllowedScopesDisjoint`）：仅当前 `pkg.AutoReview` + 同 run 其它 `AutoReview` 包、经同一 `packageClosableWriterSteps` 严格干净判据、全部 allowed 为 canonical identity path 且与当前包 owns+closed allowed 键无重叠，才在 forbidden/未决扫描忽略其已闭合预留；`admitPublishScope` 第二层再逐 tombstone/逐 key 验证。**不并入当前包 ClosedWriteIntents/Keys、不释放/转移他包预留、不放宽 packageClosableWriterSteps/取消/Unknown/外部未决/member lock/stop-unproven/run-tombstone 屏障**；真实 merge 正/反序与三独立包均成功。
- **P7d 并发诚实边界**：每成员 worktree 隔离/独立审计成立；自动包 `defaultActionPlan` 只声明 owns 写键、ReadKeys Unknown，`canAdmit` 读域 Unknown 保守互斥未改 → 写者 `maxWriterInFlight=1` 串行；不同成员只读 review 可跨 worktree 并发；不得宣称多写者并行。`canColdStart` 未改（per-member worktree cwd 与冻结 cwd 不一致→needs-human）。M-1：对端 review 在飞时合并另一 pending 包会被其 review outbox 预留保守挡住，review 完成后重试成功（可恢复、非永久）；登记残余，未修。
- **P7e-1 真实 Backend/M3 协作 E2E（test-only）**：`newP7RoleEnv`+`newFixtureWithRunner`+`p7NewBackend(WithGlobalDir,WithDriverBoot,WithMissionRef(""))`；真实 `set-role-members`（user scope：coder c1/c2@dsh-a/dsh-b、reviewer r1/r2）→`ui.NewM3Controller.OpenWorkspace/SubmitInput`→真实 driverboot 预检/冻结 5 成员/canonical mission；自写 Runner 仅模拟 agent（analyst 写 outbox spec/plan；writer 在 spec.Cwd 成员 worktree 写 owns+真实 git commit+report；reviewer 写合法 review.json+reviewMeta）。4 顶层/4 子测：依赖链两包经 M3 危险确认两次真实 `package.merge`（WP-2 在 WP-1 published 前 queued/未调用 writer；真实 --no-ff parents/merge 计数/mission-wt 文件/pending Published/包字段/main 不动/无 needs-human）；独立双包正反序各合并成功（另一 pending 不提前发布）；审阅首轮 blocker→自动 rework（同 coder/worktree/BackendSessionID、v1→v2 ReviewRound、新候选）→复审判过→合并一次；缺 reviewMeta/空 toolchain→needs-human/无 pending/无 enabled merge 卡/无假合并。未发现生产 bug；旧 P4c/P4d 回归通过。
- **P7e-2 CLI awaiting-merge**：新 `EngineRunAwaitingMerge="awaiting-merge"` + `EngineRunResult.AwaitingPackages []EngineRunPackage{ID,Status}`（真实 `RunState.Packages/PackageOrder` 全部非 `PkgPublished`；顺序/去重/补末尾/nil 跳过；空非 nil）。`runHasInFlightSteps`（queued/running/cancelling）保留仅 finish 门禁；等待态 helper `stepWaitsOnUnpublishedPackage`/`runOnlyWaitingOnUnpublishedDeps`/`runAwaitsPackageMerge`：存在未发布包、无 Running/Cancelling、所有 Queued 仅等待未发布依赖（无 Queued 自然成立）→ awaiting；可运行 queued（无 dep/依赖已 Published/缺失依赖→保守不算等待）不误判。wait 顶顺序 Finished（磁盘确认）→NeedsHuman→pending-questions（pending>0 && waitingOnly）→awaiting-merge→ctx→finish（仅无在飞且无未发布包）；finish 失败重读/`cancelEngineRun` 入口同步；`ctx.Done`→continue 顶重查，已确立等待态优先于 ctx 取消且 error nil、不 finish、不取消依赖 queued；有活跃步骤时整 run cancel 仍会取消其 queued（既有语义）。CLI stdio：事实行 `outcome=awaiting-merge state=… steps=…`（多包依赖排队时 state 可为 running，如实）；stderr 列 N 个未合并包 `ID[status]`、未调用 run.finish、请桌面/后续入口人工确认合并后继续；不打印 Final/不伪 completed/needs-human；exit1；help/usage 同步。真实多包 depends 链 E2E（30s deadline）修复后 ~7s 返回 awaiting、AwaitingPackages=[WP-1 passed, WP-2 running]、Agent 3、WP-2 initial 仍 queued/CancelRequested=false、无 cli-finish、重开前持久 queued；重开按既有 `DisableAutoResumeQueued` 策略转 interrupted+needs-human（非 cancelled），不自动续跑、不 finish、不取消；合并 WP-1 后下游恢复仍需既有手动路径（残余）。
- **审核记录**：P7d `review-p7d-worktrees` 首轮不通过 C-1/I-1→修复→定向复审通过；P7e-1 `review-p7e-e2e` 通过（反向 overlay 变异验证缺 meta 断言可失败、非恒真）；P7e-2 `review-p7e-cli` 首轮 1 Important（多包 depends 链 queued 被算在飞，awaiting 不触发→timeout 取消下游）→修复→定向复审通过（原多包 overlay 从 timeout 变 awaiting ~6.5s）。旧断言未削弱；旧测试文件零改（P7b/P7c 测试仅最小适配并经审核认可）。
- **最终整体验证（Round 15；如实口径）**：`go vet ./...` exit0；三端（windows/darwin/linux，CGO_ENABLED=0）`go build ./cmd/coagents ./cmd/coagents-cli` exit0；三端 `go vet -tags=coagents_acceptance ./internal/acceptance ./scripts/acceptance-check` exit0；`gofmt -l`/`git diff --check` 干净。`acceptance-check` m1/m2/m3 仍如实 BLOCKED（exit 1/2/1，未伪造 PASS）。**全仓 `go test ./... -count=1 -timeout 3600s` 首轮未一次全绿**：非 engine 所有包 PASS（含 `internal/workbench 563.739s`、`internal/worktree 217.540s`、`internal/ui 43.637s`、agent/driver/store/roles 等），`internal/engine` FAIL 1782.682s 仅 2 项——P7d 独立双包 merge 测试在全仓并行重负载下 90s 等待超时（定向 ~29–34s PASS）、旧 `TestMergeConflictMarksNeedsHumanAndKeepsWork` baseOID 夹带 Windows R6016 噪声（隔离 PASS 21.322s）。engine 单包重跑第 1 次（1578.006s）仅 1 项 Windows 噪声假失败（`TestP7AutoReviewCoverage...` 建仓 git commit 实际成功但噪声→旧 autoGit 重试 nothing-to-commit；隔离 PASS 25.02s）。根因是 test-only `autoGit` 噪声处理缺陷；`d46298f` 加固（成功含噪声剥行不重试、错误保留 raw out 并按已登记噪声有限重试、不改断言；独立审核通过）后 **engine 单包重跑 PASS `ok 1616.758s` exit0**。分项：P7d `^TestP7` 47 顶层 PASS 454.338s、worktree 全包 PASS 106.765s/16 顶层（审核 102.429s）、AutoMerge 19 顶层 PASS 163.185s、manual/package-merge 组 14 顶层 PASS 159.921s；P7e-1 `^TestBackendP7` 4 顶层/4 子测 PASS 121.397s（实现者 106.674s），旧 P4c/P4d PASS 21.435s；P7e-2 `^TestRunEngineTurn` 16 顶层 PASS 40.848s，`cmd/coagents-cli` PASS 3.922s。**不得写成“全仓一次全绿”**；`-race`（CGO=0）不可用、真实模型/真窗/安装 BLOCKED、P7f 后延未做；详见 HANDOFF §14.2。
- **残余/后延（如实）**：写者并行未实现（Unknown 读域串行，隔离成立）；M-1 对端 review 在飞瞬时阻断（完成后重试成功）；M-2 branch precheck TOCTOU 理论风险未修；重开后下游 queued→interrupted/needs-human 需人工恢复，未做完整恢复 E2E；CLI 无合并入口/无自动 finish；有包全 Published→真实 completed 仅分类单测+旧无包 E2E；`work=auto`+AutoReview 与自动审阅后 manual.rework 的 Backend E2E 未做（引擎/旧测试覆盖）；member worktrees/branches 成功派发后不回收；清理/rollback 失败真实遗留需人工；冷启动保守 needs-human；quarantine 审计只增不 GC；root spec digest 未固化；重启/部分 shard 不自动重放；无效 meta 不自动重派；reviewMeta 自报弱防伪；Windows Git 噪声：autoGit 已 test-only 加固（d46298f），其余 writer/helper/生产只读 git 路径仍可能假阴性需隔离复跑并如实记录（全仓并行高负载下的 90s 等待超时与 R6016 已在最终验证中如实记录，不伪 PASS）。**P7f 后延（未交付，不得写已支持）**：同包多 reviewer 分片、自动 analyst 终验、`work=auto`/main=auto 生产入口与自动 finish、真实驱动端到端。默认后端仍 `LocalEngine`（`-backend engine` opt-in）；真实门 `m1.real-entry`/`m1.real-window`/`m1.real-install`/`m3.real-window` 仍 BLOCKED；本地 fake/Engine/git 证据不是实机 PASS；`-race` 因 CGO=0 不可用。

---

## 31. Round 16 落地记录（2026-12-26 晚；授权后实机采证、只读 outbox-root、DSH 写者自动提交、真实 E2E7 到 awaiting-merge）

- **本轮提交与推送**：`965527a`「feat: capture verified DSH model calibration evidence」、`6786ca7`「feat: let read-only DSH steps deliver outbox inside scoped root」、`22236cd`「feat: auto-commit owned DSH writer changes on sandboxed worktrees」；独立审核 task-49（校准+outbox-root，首轮 task-48 不通过→修复后通过）、task-50/51/52（自动提交，首轮 2 Important→1 新 Important→task-52 通过 0 Critical/0 Important）。截至文档编辑，`origin` 仍 `d6402ef`、本地 ahead 3（文档后 ahead 4），多次 push 网络失败，待重试并核对 rev-parse。证据与运行数据在仓外 `E:\Project2026\coagents-real-work\*`、`E:\Project2026\coagents-real-evidence\*`。
- **DSH 真实模型校准（`scripts/calibrate`）**：默认 headless 无凭证；用**非密钥** overlay（`apiKeyEnv: YOFC_API_KEY`、`deepseek-v4.1-flash-1214`、复用桌面 provider）经 `-dsh-patch` 绑定清单 `dshPatchSHA256` 后真实调用成功：46s 得 `real-entry-verified`、`ModelEntitlement:true`、16 fixtures、7 项 capability 全部 definite（canary completed+PONG；resume completed+RESUMED+同 sessionId；read-only+ask 写被拒且有 `SANDBOX_ESCALATION_UNAVAILABLE`；workspace-write+never 写出 `PONG`；`--output-schema`/`--model` 真实 `unknown option` => false）。`-dsh-patch` 仅 dsh、拒绝疑似内联凭据键、合规环境变量键放行；Probe/Run 启动前复核 overlay 当前 sha256 与清单一致（不符/缺失/多 `--patch` 拒绝）；证书装到 `~/.coagents/calibration/dsh/manifest.json` 后 `coagents-cli probe` 仍 `available`。残余：YAML 启发式边界、`--patch=<path>` 不识别、整体编排无单测。
- **只读 outbox-root（仅 Engine/M3）**：`dsh.Config.ReadOnlyOutboxRoot` 让只读步骤（analyst/reviewer）cwd=成员 `<worktree>/.coagents/outbox/<member>` 并使用显式映射的 `workspace-write` preset：DSH 沙箱根只剩该 outbox，仓库其余仍只读。`prepareReadOnlyOutboxRoot` 先 EvalSymlinks、逐层检查/建 `.coagents`/`outbox`/成员目录、拒绝 Windows junction/重解析点（ModeSymlink/ModeIrregular/Win32 reparse 属性/os.Readlink）、拒绝 outbox 内既有重解析条目、最终路径精确等于期望；真实 `mklink /J` 4 子测 PASS。仅 `driverboot.BuildAgents` 开启；`internal/ui/engine_bridge.go` 的 LocalEngine 已恢复不开启（task-48 I-2；它不传 Role.Owns 不收集 outbox）。运行目录提示把角色 `outbox/<file>` 映射到当前 outbox；真实 analyst 据此写出 spec/plan。
- **DSH 写者自动提交回退（`internal/engine/dsh_autocommit.go` + `delivery.go` 两处调用 + prompt 接线）**：首轮实现为仅 `dsh.Name` 非只读写者、首个写步骤（HEAD==st.BaseOID）且模型未能 commit 时，Engine 审计 `staged(diff --cached --no-renames)` ∪ `tracked(diff --no-renames)` ∪ `untracked(exclude-standard)`，路径须全部落入 `pkg.Owns`（OS-aware：Windows/darwin 折叠、Linux 敏感；拒绝对/..；已暂存 `.coagents` 直接拒绝、工作树/未跟踪 `.coagents` 跳过）；`git add -- <已验>` 后复核 index 恰为已验集合（成员+数量），commit（author `Coagents Engine`、消息含 WP ID+auto-committed 披露）后 `diff-tree -z --no-renames HEAD` 复核提交路径也在集合、HEAD 必须前进；否则 error→Step/Pkg/Run NeedsHuman+feed+persist，不推进 CodeVersion、不派审。身份 guard：workDir 与成员 worktree 路径同一文件身份（`os.Stat`+`os.SameFile`，兼容 junction/symlink/macOS `/var`）、当前分支精确 `coagents/<run>/<member>`、common dir 与主仓库同一身份；非成员目录（legacy 仓库根）只有当 HEAD==base 且确有改动（`dshWriterAutoCommitNeeded`）才报身份错→needs-human，clean 或模型已自行 commit 保持旧 no-op，绝不向 main/其他分支提交。`dshWriterCommitGuidance` 仅 DSH 绑定成员：禁止改写 `.git`/建 `.gitlocal` 或替代仓库，保留 owns 改动与 outbox 如实报告，告知 Engine 仅代提交 owns 内改动；接入 `buildPackagePrompt`、`startReworkAttempt` prompt，Round 18 起也接入 `manualReworkWriterPrompt`。**Round 18 `d26aee4` 已把自动提交从“仅首步”扩展到模型提交/上一候选/上一包之上的 rework 与同成员后续包（相对当前 HEAD 审计；`merge-base --is-ancestor base HEAD` 守卫），见 §32；首轮残余中“提示过度承诺/仅首步生效”已解决。** 其余已知残余：rework 自动提交失败清 PendingRework 分支无直接测试、post-add/post-commit 纵深复核失败会留下已 stage/已 commit 现场（→needs-human 不派审）、ignored owns 外文件不入候选、运行期 TOCTOU、auto-commit 不审计模型已自行提交内容（下游 `worktree.AuditDiff` 把关）、descendant guard 允许 base 任意后代（reset/合并改写边界）。
- **真实 E2E7/E2E8（两次跑通完整 happy path 的真实模型运行）**：E2E7 `E:\Project2026\coagents-real-work\real-e2e7-20261226-211344`（无 BOM 夹具、独立 global 缓存+engine-data+ACL 修复 watcher、prompt 明确 `### AC-n ` 标题格式）：21:14:18 启动 → analyst 真实写 7 条 AC 的 spec+plan → 21:15:36 自动派发 WP-1 → coder 真实写 `slug.go`/`slug_test.go`/report，`git add` 被沙箱拒但**未 hack `.git`** → 21:17:41 Engine 自动提交 `509586a46ca0dfc3d342e9787eca7d05cd279433`（author Coagents Engine，2 文件 84+/2-）→ reviewer 真实审阅 `go test ./...` exit0、`verdict:"pass"` → 21:19:10 收分片通过、pkg `passed`、待验收候选 `509586a`/digest `6edc8a436075` → 21:19:17 CLI `outcome=awaiting-merge state=idle steps=3` exit1（awaiting 语义）；成员分支 HEAD=509586a、父=base 20d4c74；主仓库 master 仍 20d4c74；候选仅 owns 内 2 文件。证据：`E:\Project2026\coagents-real-evidence\m3-e2e7\`。E2E8 `real-e2e8-20261226-213834`（无 AC 标题格式提示的自然 prompt；analyst 写 `### AC-1`..`### AC-6` 纯编号）：21:41:51 启动 → 21:43:15 派发 WP-1 → Engine 自动提交 `e4cb5be0727023be15e876f3124d9ab30cbe1842`（2 文件 131+/3-）→ reviewer `pass`（`go test -v ./...` exit0）→ 21:48:12 CLI `outcome=awaiting-merge state=idle steps=3`；候选 `e4cb5be`/digest `a2448958de60`、父=base `a2b6fc16f06131be49b985c40b2259adaaea8575`；主仓库 master 仍 a2b6fc1、工作树 clean；证据 `E:\Project2026\coagents-real-evidence\m3-e2e8\`。两次均仅单成员单包/首步。
- **真窗/M3 状态（未完成，诚实）**：构建 scratch `coagents.exe` 并用 `-backend engine -data-dir <root>\engine-data -dir <repo>` 启动真实进程（PID 17316，窗口标题 `Coagents — 多智能体群聊工作台`，Responding）。`cua.getApp` 对临时 launcher 与实际 `coagents` 分别请求访问，**两次 `APP_ACCESS_TIMED_OUT`（无用户响应）**；按 CUA 规则停止重试，未取得截图/可访问树、未点击、未执行 `package.merge`。真实窗口进程保持运行、引擎 run 仍 `idle`、WP-1 `passed` 等待人工确认合并；`m3.real-window` 仍 BLOCKED。后续需用户允许 CUA 审批或在窗口手动确认合并，再复核 mission 真实合并与 run 终态。
- **真实运行暴露的问题/残余**：①scope 墓碑复用共享 `<GlobalDir>/scope-barriers`，新 data-dir 重生成 `ws-1-run-1` 与旧预留冲突——**已修 `f9f4f24`（task-62→64 审核通过，见 §33）**：仅显式共享 ScopeDir 时按数据根派生 12-hex 命名空间固化进 `Step.ScopeIntentID`、Windows junction/symlink 别名 canonical 化、仅本 store 载入且曾启动步骤沿用 legacy；残余（旧根 active/Cancelling 墓碑仍全局阻断跨根调度、数据根移动/改名/未覆盖别名漂移、salted 墓碑不自动清理、极窄崩溃窗口）见 §33。②reviewer fail 后自动 rework 被既有 scope gate 拒（E2E3）——**已修 `309de0d`（task-55→58 审核通过）**：`launchStep` 让同包同成员同 worktree 的 rework/resume 在旧初始写者预留活跃、无 Unknown/全释放且逐键覆盖新 ActionPlan+outbox 时继承旧 `ScopeIntentID`，真实 Gate 的 Admit 写/outbox 放行；新增 `tryReleaseScope`/`unlockMemberIfStopped` 共享释放守卫（续改自身 WriteNone/取消/失败/停证兜底不得提前释放初始写者预留，仅 Published/auto PkgPassed/PendingManualRework handover 允许），manual handover 与 evaluate 共用共享写者可闭合预检（防 WriteUnknown/非 Done 共享写者借释放绕过），普通取消后人工打回 evaluate 可释放共享键并 Settled→ready 不再死锁；详见 HANDOFF §15.10；残余：同共享 intent 多 CancelRequested 证据释放顺序/barrier 直接调用（当前不可达防御性）、publication 其它 closedSteps 调用点未加共享预检（Git/audit 另行把关）、未跑真实模型 fail→rework→pass；③`verdict.IndexSpecACs` 旧实现用 `strings.Fields` 取首字段，真实模型写 `### AC-1：标题`（全角冒号）→ KnownACs 空、自动派发拒（E2E5）——**已修 `ffaee7c`（task-53/54 通过）**：`parseSpecACID` 接受编号后 Unicode 空白/常见中英文分隔标点、收紧点号续写与控制字节；真实 E2E5 spec 经独立探针得 AC-1..AC-8、span 行号/Raw 精确、真实 plan 通过 ValidatePlan/派发校验链；测试覆盖 17 合法/15 非法+重复+CRLF 行号；残余仅点号后全角数字/字母等极低风险观察（不阻塞）；④E2E6 夹具 `go.mod` 因 PowerShell 5.1 写 BOM 导致真实 coder 报告 `unexpected input character '\ufeff'`（夹具缺陷，非产品 bug；E2E7/E2E8 用 write 工具无 BOM 后通过）；⑤E2E4 模型改写 `.git` 建 `.gitlocal` 后主控中止（现场保留在 `real-e2e4-*`，勿复用），促成 §15.5 guard/引导；⑥多 vendor：claude 未装、codex/reasonix 缺 ACP 桥、`driverboot.ProbeCandidate` ACP `HandshakeOK=false`、ACP `Caps.Sandbox=false`，本机 ACP 均 pending-driver，仅 dsh 真实模型通，`m1.real-entry` 四家全 PASS 仍 BLOCKED；⑦`m1.real-install` 未做；⑧Round 16 仅定向验证；Round 19 engine 全包 PASS 见 HANDOFF §15.12（Round 16 全包 PASS 属 auto-commit 前代码）；`-race` CGO=0 不可用；全仓 `go test ./...` 未重跑；真实产品门 `acceptance-check` 仍如实 BLOCKED。

---

## 32. Round 17–18 落地记录（DSH 自动提交扩展到 rework/同成员后续包、manual rework prompt 指引）

- **提交**：`d26aee4`「feat: auto-commit DSH writer changes on top of later HEADs」、`d84e093`「fix: guide DSH manual rework writers through sandboxed Git」；独立审核 task-59（通过，0C/0I/3M）、task-60（通过，0C/0I/1 夹具观察）。推送以 `git rev-parse HEAD origin/feat/coagents-plan` 为准。详见 HANDOFF §15.11。
- **自动提交适用范围扩展（`internal/engine/dsh_autocommit.go`）**：删除 `HEAD==baseOID` no-op；保留 baseOID 非空要求，新增 `git merge-base --is-ancestor baseOID HEAD` 守卫（非后代/孤儿/非法 base 返回错误→needs-human；HEAD 落后于 base 亦拒绝）。审计仍完全相对当前 HEAD：`staged(diff --cached --no-renames HEAD)` ∪ `tracked(diff --no-renames HEAD)` ∪ `untracked(exclude-standard)`、`.coagents` 暂存拒绝/其它跳过、`ownsAllowsChangedPath`、`git add -- <已验>` 后 index 恰等、commit（author `Coagents Engine`、msg 含 pkgID+`auto-committed`）、`diff-tree --no-renames HEAD` 复核提交路径全在已验集合、新 HEAD 须≠旧 head、空集合 no-op。`dshWriterCommitGuidance` 文本未改但现在对 rework/后续包成立；legacy 非成员仓库根分支、非 DSH 驱动、只读/repair 步骤保持原语义。
- **测试覆盖**：`dsh_autocommit_test.go` 22 顶层/多子（旧 clean/已提交 no-op 测替换为 `CleanNoopAndCommitsOnTopOfModelCommit`；新增 rework 在候选之上、同成员第二包在共享 worktree、第二包拒绝上一包遗留 owns 外脏、孤儿历史拒绝；真实 linked worktree）。审核员 TEMP 探针补覆盖 HEAD 前进后 clean/`.coagents` clean、untracked/删除/越界删除/legacy dirty no-op、连续两次 wrapper auto-commit、HEAD 落后 base、非法 base、已提交越界由下游 `AuditDiff` 抓到。主控 PASS 53.920s，审核员 44.878s + 探针 44.353s。
- **manual rework prompt（`manual_rework.go`）**：新增 `manualReworkWriterPrompt(sess,pkg,p) = manualReworkPrompt(pkg,p) + dshWriterCommitGuidance(sess,pkg.Assignee)`（nil pkg/p → ""），`startManualWriterResume` 改用它；原人工理由/候选/要求保留，DSH 绑定（`dsh-native`）成员追加一次提交指引，其它驱动不追加。`TestManualReworkWriterPromptIncludesDSHGuidanceOnlyForDSH` 覆盖 DSH/非 DSH/nil session/nil pkg；审核员 TEMP overlay 以真实 `dsh.Name` 跑 manual 集成测试通过，Runner 实收 Prompt 含指引恰一次。主控 PASS 48.566s + manual 6 测 125.139s；审核员 57.592s + 150.035s。
- **Round 19 补充（`1c38ac2`，task-61 通过；仅新增测试）**：`TestSecondPackageFreshIntentAfterPriorPublishAdmits` 用真实 `ScopeManager` 固化边界——同成员 WP-2 新 initial 不继承 WP-1 的 IntentID，独立 fresh intent 在 WP-1 发布释放旧键后其写入+共享 outbox 被 `Admit` 放行，且第一包 release 不误释放第二包预留；发布前“被旧预留拒绝”为手工提前 reserve 的边界，正常 depends 调度会等 `PkgPublished`（`canAdmit` 硬闸门）。该测试**不**覆盖第二包真实端到端。Round 19 engine 全包实跑：首次 `-timeout 1500s` 超时且途中 2 项 git 异常失败，单独复跑这 2 项+超时在跑项均 PASS；第二次 `-timeout 2400s` → PASS `ok coagents/internal/engine 1906.394s`（详见 HANDOFF §15.12）。
- **仍待完成/残余**：①同成员第二包（新 initial 步骤）的 `inheritWriterScopeIntent` 仍只覆盖同包 rework/resume；`ScopeManager` 在首包发布释放旧键后允许第二包 fresh intent 的写入+共享 outbox（`1c38ac2`），但**真实第二包端到端（发布→scheduler→Runner→outbox/auto-commit→merge）仍未跑/未验证**；②未跑真实模型 fail→rework→pass 与第二包端到端；③descendant guard 仅拒绝非后代/孤儿，允许 base 任意后代（reset 到较早祖先/合并含 owns 外内容），已提交越界由下游 `worktree.AuditDiff` 把关；④仓内未直接覆盖 HEAD 前进后的若干 no-op 边界（TEMP 探针已过）；⑤测试夹具 `defaultTestRoles` 占位 Driver `"dsh"` 非真实 `dsh.Name`，既有 manual 集成测试不触达 DSH 分支（正式新测用 `dsh.Name` 覆盖）；⑥真窗 `m3.real-window` 仍 BLOCKED（CUA 审批超时，`package.merge` 未点击），真实产品门仍 BLOCKED，goal 未完成；⑦engine 全包已 PASS，但全仓 `go test ./...`/`-race`（CGO=0）未跑。

---

## 33. Round 20 落地记录（显式共享 ScopeDir 按数据根命名空间化写域 IntentID）

- **提交**：`f9f4f24`「fix: namespace engine scope intents per data root on shared barrier dir」；审核链 task-62 首轮不通过（0C/2I：I-1 legacy 同 repo 异根误采用；I-2 Windows junction 命名空间漂移）→修复后 task-63 通过（0C/0I/3M）→Minor-1 收紧后 task-64 通过（0C/0I）。详见 HANDOFF §15.13。
- **机制（`engine.go`、`commands.go`、`state.go`）**：仅 `Config.ScopeDir != ""`（生产唯一 `OpenEngineApp` 显式共享 `<GlobalDir>/scope-barriers` 与 LocalEngine 只读准入）时，`NewEngine` 由 `Store.Root()` 派生 12-hex 命名空间（Abs→`resolveDirAliasPath`→Clean→Windows/darwin 小写→sha256[:12]），存入 `Engine.scopeIntentNamespace`。`resolveDirAliasPath` 先 `EvalSymlinks`，Windows junction 未被解析时用 `os.Readlink` 读目标递归，否则递归父目录+basename（相对目标按链接目录解析；depth≤32）。`reserveScopeTombstone` 首次为有写键/outbox 的步骤预留时默认写 `Step.ScopeIntentID="scope-<ns>-<stepID>"`（持久化，后续 `scopeIntentID` 全一致）；**仅**本 `NewEngine` 从本 store `loadFromDisk` 载入且曾启动（`StartedAt` 非零）的既有步骤、且共享目录存在同 repo 的 legacy `scope-<stepID>` 墓碑时沿用旧 ID（升级兼容）；新步骤/从未启动 queued/异根一律 salted。`applyCancelStep` reserve 后刷新 `intentID`。默认 per-store ScopeDir 保持旧 `scope-<stepID>`；Admit/LocalEngine/OpenEngineApp ScopeDir 未改。`StepSpec.ScopeIntentID` 注释同步。
- **测试**：`scope_namespace_test.go` 6 顶层/7 子（真实 ScopeManager+NewEngine+store.Open+真 `mklink /J` junction alias）：跨根不同 repo 的 A(allReleased) 不阻断 B salted 预留/Admit、B 重开命中自己 salted 墓碑被拒、默认目录旧 ID；同 repo 异 root legacy（allReleased/active）不采用且新根 salted 成功；本 store 持久化曾启动旧步骤（engine-state.json 载入）沿用 legacy、无 salted twin；载入 queued/StartedAt 零 不采用他根 legacy；junction ns(real)==ns(link)==ns(link+\\) 且 real 预留/释放后 link 重开被同一 salted 拒；异 repo legacy active 不采用且新根 Admit allowed。主控 `^TestSharedScope` PASS 3.043s（审核员 task-64 复跑 3.972s）；相关 engine 12 顶 PASS 48.001s；post-fix workbench 5 真实 Engine 流程 PASS 25.574s；全 workbench 112 测在初版上 111 PASS+1 瞬时 git Access denied（单测与 post-fix 复跑 PASS）；Round 19 engine 全包 PASS 1906.394s 属 `1c38ac2` 时代码，本轮最终版未重跑全 engine/全 workbench/全仓。
- **残余（不阻塞，task-63/64 接受；①被 Round 21 `2d763a9` 部分更新，见 §34）**：①旧数据根 active/Cancelling 墓碑的跨根影响：active Reserved 且新旧仓库可证明为不同现有目录（规范别名路径不等且 `!os.SameFile`）时 `canAdmit` 已不再按成员名阻断新数据根；同仓库/别名同一物理仓库、legacy、Cancelling/Abandoned/Unknown、候选 Unknown、写键冲突仍保守阻断，`Admit` 全局拒 Cancelling；同仓库多数据根与旧根 Cancelling/Abandoned/Unknown 仍未解决；②命名空间由数据根路径派生：数据根移动/改名或经未覆盖别名（mapped drive、8.3 短名等）会漂移成新 ns，旧 salted 墓碑成为共享目录孤儿且不自动清理（普通 symlink 与 Windows junction 已覆盖）；③仅显式共享 ScopeDir 启用；默认为 per-store 目录旧 ID；④legacy 采用仅本 store 载入且曾启动步骤；极窄崩溃窗口（旧进程 reserve 成功后、persistRun 写入 StartedAt 前崩溃）会 salted 且旧 legacy 残留（其 active 跨根阻断除 Round 21 放宽场景外仍按①）；⑤symlink 环解析较慢（~2.7s/次，结束不 panic），depth>32 返回未解析串，此类 root 本无效；⑥无真实重复 `-data-dir` 运行复测（由真实 ScopeManager/NewEngine/store/junction 测试与审核员探针验证）；真实模型/真窗/多 vendor/安装门仍 BLOCKED，goal 未完成。

---

## 34. Round 21 落地记录（跨数据根 active Reserved 墓碑不再在 canAdmit 按成员名全局阻断）

- **提交**：`2d763a9`「fix: admit new data roots despite another root's active Reserved tombstone」；审核链 task-65 首轮不通过（0C/1I：同物理 repo 大小写/junction 别名被误当不同 repo，跨根放宽误放行同成员同仓库）→ 修复后 task-66 通过（0C/0I）→ task-67 性能短路重排通过（0C/0I）。详见 HANDOFF §15.14。
- **动机**：Round 20 后旧数据根 awaiting-merge 的 active Reserved salted 墓碑仍在共享 ScopeDir；新数据根（不同 repo）虽已 salted 且 `Admit` 对不同 repo Reserved 放行，但 `canAdmit` 的成员级 tombstone 检查（`tombstoneFromDoneStep` 对当前 Engine 未知 → `成员存在未解除的写域 tombstone`）仍挡住最常见旧根形态。本轮只放宽“**不同物理仓库**的旧根 active Reserved”，其余保守不变。
- **机制（`commands.go`、`scheduler.go`）**：`scopeIntentIDNamespace(intentID)` 解析 salted `scope-<12 lowercase hex>-<stepID>`（legacy/自定义 → ""）；`canonicalizeAliasPath(root)` = Abs→`resolveDirAliasPath`→Clean→Win/darwin 小写（`scopeIntentNamespaceForStore` 复用，ns 不变）；`reposProvablyDifferent(a,b)` 仅当非空、规范别名路径不等、两端均为可读目录且 `!os.SameFile` 才 true，缺失/不可读/同路径/同物理别名（大小写、junction、symlink）均 false。`canAdmit` Reserved 循环计算 `crossRootOtherRepo`：`e.scopeIntentNamespace != "" && ts.Phase == ScopePhaseReserved && ts.Member == step.MemberID && ts.RepoIdentity != "" && tsNS != "" && tsNS != e.scopeIntentNamespace && reposProvablyDifferent(ts.RepoIdentity, canonicalRepoIdentity(st))`；为 true 仅跳过同成员 done-step 豁免与成员级阻断，`UnknownWrite/Kinds/Scopes`、`cand.Complete`、逐写键 `domainKeysConflict` 检查保留；`Admit`/ScopeManager、同 repo/legacy/Cancelling/Abandoned/Unknown/依赖/成员锁/in-flight/store tombstone 未改。条件顺序先廉价 namespace/成员短路（同根 ~360µs，跨 ns 同成员 ~11ms canonicalize）。
- **测试**：`scope_namespace_test.go` 8 顶层/9 子，新增 `TestCrossDataRootActiveReservedTombstoneDoesNotBlockDifferentRepoAdmission`（旧根 A active Reserved 后关闭；新根 B 不同 repo：canAdmit true、salted reserve、Admit 写+outbox allowed、A intact；同 repo C 仍 false）与 `TestCrossDataRootSameRepoAliasStillBlocked`（真 junction/symlink 别名 + Windows `strings.ToUpper(realRepo)` 大小写变体：`sameExistingDir=true`、`reposProvablyDifferent=false`、canAdmit 仍 false 成员 tombstone）。主控 `^TestSharedScope|^TestCrossDataRoot` PASS 3.553s；审核员 task-66 4.153s/task-67 4.286s；admission 旧测 5 项 PASS；vet/gofmt/diff-check/build exit0；未重跑全 workbench/全 engine/全仓。
- **残余（task-66/67 接受）**：①放宽仅限显式共享 ScopeDir + Reserved + 不同 namespace + 同成员 + 两端 repo 目录均存在可读且规范/物理身份证明确不同；旧 repo 缺失/不可读仍保守阻断；同仓库、大小写/junction/symlink 别名、legacy、Cancelling/Abandoned/Unknown、候选 Unknown、写键冲突、混合 legacy blocker、自身 in-flight、未发布 depends 全仍阻断；`Admit` 全局 Cancelling/Unknown 不变；同仓库多数据根与旧根 Cancelling/Abandoned/Unknown 未解决；②helper 证明“不同现有目录”，不等同 Git 仓库身份（父目录 vs 子目录为 true；若允许子目录/linked worktree 作 Repo 需另约定）；③`DomainKey.Identity` 仍按原始 repo 路径字符串（别名下 `domainKeysConflict` 可能漏判），同仓库别名保护依赖 canAdmit 保守 false；不同成员经别名同物理 repo 的既有残余未修；④parser 仅格式启发（生产 step ID 前缀不可达）；⑤`reposProvablyDifferent` 无缓存（跨 ns 同成员每墓碑 ~11ms）；⑥无真实重复 `-data-dir` 端到端复测；真实模型/真窗/多 vendor/安装门仍 BLOCKED，goal 未完成。

## 35. Round 22 最终整体验证（工作树 `ede78cf`；仅文档）

- **静态/构建**：`go vet ./...`、`go build ./...`、`GOOS=windows|darwin|linux GOARCH=amd64 go build ./cmd/coagents ./cmd/coagents-cli`、三端 `go vet -tags coagents_acceptance ./internal/acceptance ./scripts/acceptance-check` 全部 exit0。
- **全仓测试**：`go test ./... -count=1 -timeout 2400s`（后台单次）除 workbench 外所有包 PASS（含 `internal/engine` 2329.126s、worktree 285.735s、store 34.180s、ui 55.047s、cmd/coagents 4.894s、cmd/coagents-cli 27.559s、agent/acp 26.879s、agent/dsh 43.869s 等）；workbench 935.483s 中唯一 FAIL `TestBackendP7IndependentMembersMergeBothThroughM3/WP-1_then_WP-2`：真实 `package.merge` needs-human，原因 `git rev-parse HEAD 失败: exit status 0xe06d7363 ()`（并行负载下 Windows git 子进程瞬时异常，同期出现 `runtime error R6016 - not enough space for thread data` 噪声）。隔离复跑该测 **PASS 61.271s**（两子 31.06s/30.21s）；workbench 整包单独复跑 **PASS `ok 477.911s`**。结论：单次 `go test ./...` 未一次全绿仅因 1 次瞬时失败，全部包均有 PASS 证据；未发现确定性回归；`-race` 未跑（CGO=0）。
- **产品门**：`acceptance-check -stage m1|m2|m3 -os windows`（默认纯检查）仍 `BLOCKED`（exit 1/2/1；m1/m3 未连接独立受权来源验证器、m2 无独立实机 CaseID），未伪造。桌面 PID 17316 仍响应；CUA 未重试、`package.merge` 未点击；真实模型多 vendor / 真窗 / 安装门仍 BLOCKED，goal 未完成。详见 HANDOFF §15.15。

---

## 36. Round 23 落地记录（DomainKey/Repo 身份别名感知硬化）

- **提交**：`d255a45`「fix: compare domain identities by physical location across aliases」；独立审核 task-68 通过（0C/0I）；详见 HANDOFF §15.16。**推送仍未成功**（GitHub 443 连接失败；本地 ahead，origin `ede78cf`）。
- **机制（`scope.go`、`stop.go`、`publication.go`）**：新增 `sameDomainLocation(a,b)`：`a==b` 快路径；空串 false；仅两端 `os.Stat` 均为可读目录时 `os.SameFile` → true；缺失/非目录/不同目录 false（保守）；不解析路径、不缓存、不改写持久化 `Identity` 字符串。`domainKeysConflict`（repo-vs-path、repo-vs-repo、deps、path、default）、`reservationCoversKey`（ts.Paths RepoIdentity 与 WriteKeys identity）、`evidenceCoversKey`（coveredKey identity）、`coMergePeerAllowedScopesDisjoint`（peer identity）改用该 helper；空 Identity 旧语义保持。效果：同一物理仓库经 Windows 大小写/junction/symlink 别名访问时，同路径/同 deps 冲突被正确识别（不同成员/直接 Admit/ApplyEvidence 覆盖/自动合并 peer 检查/证据匹配）；不同物理仓库同名路径仍不相交；Round 21 的 `canAdmit` 保守 false 不再是唯一防线。
- **测试**：`domain_identity_alias_test.go` 3 顶层（真 junction/symlink 别名 + Windows 大小写）：helper 真值表；domainKeysConflict 别名矩阵（含空身份旧语义、missing 不冲突）；真实 ScopeManager Admit + reservationCoversKey + evidenceCoversKey。主控新增 3 顶 PASS 1.277s；审核员官方新 3 顶 PASS 2.902s + 相关 24 顶 PASS 147.698s；独立探针 3136 组合（非别名语义零漂移、仅 66 组同物理别名翻转）、ApplyEvidence 别名证据端到端、canAdmit 不同成员 alias 同路径被“写键与未解除 tombstone 冲突”阻断、coMergePeer 12 例全 PASS，均非恒真。
- **全包验证（新树 `d255a45`）**：`go test ./internal/engine -count=1 -timeout 2400s` → 1917.271s，仅 1 项环境噪声失败 `TestMergeConflictMarksNeedsHumanAndKeepsWork`（git `rev-parse` 输出混入 `runtime error R6016 - not enough space for thread data`，hash 相同）；隔离复跑 PASS 5.822s。`go test ./internal/workbench -count=1 -timeout 1800s` → PASS `ok 590.893s`。未重跑全仓/三端 build/tag-vet（Round 22 在 `358a606` 树全过；本轮仅改 engine 三文件+新测试）；`-race` 未跑。
- **性能观察（非阻塞，未优化）**：`sameDomainLocation` 仅在 identity 字符串不等时 `os.Stat`（Windows 较贵：alias ~1.28ms、不同目录 ~0.70ms、missing ~0.42ms；同串 ~0）。`ScopeDomainsDisjoint`/`Admit` 跨 repo 10×10 键约 84–102ms/次；典型 2–3 owns 约数 ms，同仓库快路径 ~2µs。建议后续：path 分支先判规范化路径不相交直接 false 再 stat；调用内缓存 identity→FileInfo。
- **保守残余（task-68 探针确认，不放行越界）**：①`ManualResolve` 仍按精确 `DomainScopeRef`（alias ScopeRef 被拒，不误释放；`IsScopeReleased(alias)` 查询 false 而 real true，生产无调用点）；②`closedKeys`/`peerKeys`/`outboxRefs`/`ReleasedScopes`/BarrierStore mirror 等字符串 map 仍精确串：alias mismatch 只致 map miss→阻断/不闭合，不发现放行路径；ApplyEvidence 释放原 stored refs，台账一致；③legacy adoption `ts.RepoIdentity == canonicalRepoIdentity(st)` 仍精确：别名旧根 legacy 不 adopt→新 salted，旧 active legacy 仍保守阻断；④missing/file identity 不做别名识别（仅同串）；⑤同名/未缓存性能；⑥无真实别名重复 `-data-dir`/真实模型 E2E。真实模型/真窗/多 vendor/安装门仍 BLOCKED，goal 未完成。（**Round 27 更新**：①③ 已修 `a69f84f`，②中 `outboxRefs` 已修 `9f9282a`；其余字符串 map 与④⑤⑥ 仍如所述，详见 §40/HANDOFF §15.20）

---

## 37. Round 24 落地记录（domain 冲突/覆盖检查路径前置短路性能优化）

- **提交**：`be9ad53`「perf: skip identity stat for disjoint path domain keys」；独立审核 task-69 通过（0C/0I）；详见 HANDOFF §15.17。改动仅 `internal/engine/scope.go`。
- **机制**：`domainKeysConflict` path 分支先规范化路径并判断是否重叠/覆盖，不相交直接 `return false`（不再对每一对跨 repo/别名键 `os.Stat`）；仅路径重叠才做 `sameDomainLocation(a.Identity,b.Identity) || a.Identity=="" || b.Identity==""`。`reservationCoversKey` 的 ts.Paths 循环先判 `pathScopeCovers` 再 identity/空值分支；WriteKeys 循环先判 `pathScopeCovers` 再 `sameDomainLocation`。纯条件短路/重排，语义不变；未改 `sameDomainLocation`、未加缓存、未改写持久化 Identity。
- **验证（task-69）**：官方别名/共享 scope 8 顶/9 子 PASS（主控 3.940s、审核员 4.463s）；task-68 探针（3136 组合矩阵、Reservation/Evidence/ApplyEvidence/coMerge 12 例/canAdmit alias）重跑 PASS；审核员穷举对照旧 identity-first 实现：`domainKeysConflict` path **7225 例**、`reservationCoversKey` **5525 例**全部一致（含 `""`/`"."`/`"./"`/`"src/"`/`"/"`/`".."` 等）；vet/gofmt/diff-check/build exit0。
- **性能（审核员实测）**：跨 repo 不相交 `domainKeysConflict` 373ns/次（原 stat）；`ScopeDomainsDisjoint` 10×10 跨 repo 不相交 **35.32µs/次**（旧 ~91.5ms 同路径样本）；alias 不相交 32.19µs；同路径重叠 10.99ms（仍 stat，符合预期）。真 `Admit` 10×10 不相交 keys cross-repo **24.94ms/次**、alias 6.02ms/次（含 store/tombstone 基线），同路径对照 42.21ms；`reservationCoversKey` 20 无关 Paths+1 覆盖 alias 条目 **2.12ms/次**。
- **残余/范围（Round 24 当时）**：未重跑全 engine/全 workbench/全仓（§36 全包结果属 `d255a45`，本轮语义等价，仅重跑官方 8 顶/9 子 + 探针；`-race` 未跑）；重叠同路径跨 repo 仍付 stat；`sameDomainLocation` 未缓存；`ManualResolve`/`IsScopeReleased`/`DomainScopeRef` 字符串 map/legacy adoption 仍精确比较（保守）；真实模型/真窗/多 vendor/安装门仍 BLOCKED，goal 未完成。（Round 27：ManualResolve/IsScopeReleased 与 legacy adoption 已 `a69f84f` 别名感知，outboxRefs 已 `9f9282a` 别名感知；其余边界见 §40）

---

## 38. Round 25 落地记录（同成员依赖链两包 P7 Backend/M3 端到端测试）

- **提交**：`b9aa954`「test: cover same-member dependent P7 packages through M3 merge」；仅测试新增/helper 重构、无生产代码；独立审核 task-70 通过（0C/0I）。详见 HANDOFF §15.18。
- **改动**：`p7eStart` 转发 `p7eStartWithCoderMembers(t,runner,coderMembers)`（coder 成员 JSON 参数化，既有调用仍传 `p7eCoderMembers`，行为/断言不变）。新增 `TestBackendP7SameMemberDependentPackagesMergeThroughM3`：仅 coder.c1；plan WP-1(src/a.txt, AC-1)+WP-2(src/b.txt, AC-2, Depends WP-1) 都指派 coder.c1 → 真实 Backend/M3/Engine/git + 脚本 fake Runner（真实写 spec/plan/outbox、真实 git commit、脚本 review pass）→ WP-1 写/审(r1)/pending → M3 merge1 → WP-2 放行在同一成员 worktree 的 cand1 上提交 cand2/审(r2)/pending → **断言 WP-2 `ReviewedBase==cand1`** → M3 merge2；断言依赖排队（WP-2 未提前调用）、真实 merge parents `[merge1,base,cand1]`/`[merge2,merge1,cand2]`、mission 两文件真实内容、2 merge commits、main 不动、两包 Published/AutoReview/精确候选摘要/pending Published、M3 只读卡/无 enabled merge、Runner 恰 5 次调用且两写者均 coder.c1 同 worktree。
- **验证**：主控新测独立 PASS 39.69s（首次环境 git Access denied、第二次漏设 `e.mission=rr.MissionRef` 已修）；既有 P7 两包链两测 PASS 103.679s；审核员新测 3/3 PASS（33.52s、26.62s/26.34s），既有 `TestBackendP7PlanToManualMergeThroughRealEngine` 独立复跑 PASS 31.99s；`go vet ./internal/workbench`/gofmt/diff-check exit0；未发现共享 worktree 时序 flake；未重跑全 workbench/全 engine/全仓。
- **局限/残余**：脚本 fake Runner **不经过 AgentRunner/ScopeAdmitGate 的 Admit 门、不调用真实 DSH 自动提交/真实 CLI/模型**；只证明真实 Backend/M3/Engine/worktree/publication/git merge 链路与同成员 cand1 审计基点/merge parents，不替代真实模型 E2E。真实模型 fail→rework→pass/同成员第二包端到端仍未跑；真实模型/真窗/多 vendor/安装门仍 BLOCKED，goal 未完成。

---

## 39. Round 26 最终树（`fc131c4`）全包复跑与推送恢复

- **推送**：Round 25 积压的 `b9aa954`/`fc131c4` 已成功推送（当时 `HEAD==origin==fc131c4`）；Round 25 文档已修正 §15.17 行首 `+` 格式问题。
- **engine 全包**：`go test ./internal/engine -count=1 -timeout 2400s` → **PASS 1935.682s**（干净通过，日志 `%TEMP%\round26-engine-full.log`），覆盖最终树的别名感知身份（`d255a45`）、路径前置短路（`be9ad53`）与既有全部 engine 测试；取代 §36 中 `d255a45` 那次含 R6016 噪声失败的记录。
- **workbench 全包**：`go test ./internal/workbench -count=1 -timeout 1800s` → 540.137s，唯一 FAIL `TestP7RoleNewSessionInheritsResolvedInstanceOnlyWhenStillRegistered`（fixture 临时目录 `git init` 未生效的 `非 Git 工作区` 环境瞬时错误，`roles_config_test.go:1300`）；该测隔离复跑 **PASS 4.507s**；其余（含新 `TestBackendP7SameMemberDependentPackagesMergeThroughM3`）全 PASS。`d255a45` 树上 workbench 整包曾干净 PASS 590.893s；最终树新增仅测试 `b9aa954` 与等价短路 `be9ad53`，未再整包重跑求全绿（如实记录）。
- **未重跑**：全仓 `go test ./...`（Round 22 `358a606` 全过；后续仅 engine/workbench 内部改动）、三端 build/acceptance-tag vet（Round 22 全过；后续未改跨端/入口文件）、`-race`（CGO=0 不可用）。
- **残余/门禁不变**：真实模型 fail→rework→pass/同成员第二包真实 DSH 端到端/真实别名重复 `-data-dir` 端到端未跑；真窗 `m3.real-window`（PID 17316 仍响应、CUA 未重试、`package.merge` 未点击）/多 vendor `m1.real-entry`/`m1.real-install`/`acceptance-check` m1/m2/m3 仍 BLOCKED；goal 未完成。详见 HANDOFF §15.19。

## 40. Round 27 落地记录（别名感知收尾：ManualResolve/IsScopeReleased、legacy 采用、outbox 闭合）

- **提交**：`a69f84f`「fix: recognize repo aliases in manual resolve and legacy adoption」（审核 task-71 通过 0C/0I）；`9f9282a`「fix: match outbox whitelist keys across repo aliases in closure checks」（审核 task-72 通过 0C/0I）。详见 HANDOFF §15.20。
- **scopeRefMatchesStoredKey（`scope.go`）**：`DomainScopeRef(k)==ref` 精确快路径；否则 `want.Kind==k.Kind`、`want.Resource==k.Resource`（原始串精确）、`want.Identity!=k.Identity` 且 `sameDomainLocation(want.Identity,k.Identity)` 才命中。只放宽身份别名，不改写持久化引用。
- **ManualResolve/IsScopeReleased（`stop.go`）**：`ManualResolve` 解析 `wantKey` 后经 helper 匹配 stored WriteKeys；命中后在 `releasedSet`/`ReleasedScopes` 仅记原 stored `DomainScopeRef(k)` 真实 refs、ProofRefs 记人工证据；越界 alias 资源/异 repo 同名/missing/空身份错配拒绝且台账不变。`IsScopeReleased` 在精确快路径后按 `ReleasedScopes` 逐条 helper 别名兜底：alias 与 real 查询均 true，其余资源/异 repo 仍 false。
- **legacy 采用（`commands.go`）**：`reserveScopeTombstone` 条件 `ts.RepoIdentity == canonicalRepoIdentity(st)` → `sameDomainLocation(ts.RepoIdentity, canonicalRepoIdentity(st))`；`legacyScopeSteps`（同 store 载入、ScopeIntentID 空、StartedAt 非零）门不变。同物理 repo 的 junction/symlink/Windows 大小写别名沿用旧 `scope-<step.ID>`，旧墓碑保持 Reserved/原 real 身份、不建 salted twin；异物理 repo、未启动 queued（即使同物理）仍不 adopt。见 `TestSharedScopeAdoptsLegacyUnnamespacedReservationAcrossRepoAlias`。
- **outbox 闭合（`publication.go`/`manual_rework.go`）**：`packageClosableWriterSteps` 与 `sharedWriterStepStructurallyClosable` 的精确 `outboxRefs` map 改为 `outboxKeys := outboxDomainKeys(st,s)` + `outboxKeyMatches(outbox,k)`（逐条 `scopeRefMatchesStoredKey`）；allowed/返回仍存 stored real refs。修复 alias-adopted 旧 writer 的 stored real outbox ref 对当前 alias outbox 键 map miss → `steps=0`、publish 保守阻断的问题。审核探针：修复后 `steps=1 intents=[scope-step-pkg-WP-1-3]`、allowed 恰为 stored real `src/a.txt`+`.coagents/outbox/coder.c1/report.md`、`PublicationManager.admitPublishScope`（repo=当前 alias + closed intents/keys）`allowed=true status=admitted`；无 ClosedWriteIntents 的旧分支仍保守 blocked。扩测在 adopt 后置 Done/WriteWritten 并断言上述闭合结果。
- **验证**：主控相关 14 顶/2 子 PASS 3.412s、SharedScope 组 PASS 6.139s、outbox/闭合回归 8 测 PASS 19.289s；审核员 task-71 官方+探针、task-72 SharedScope+回归 7 顶/多子 PASS 23.102s+11 例 outbox 边界+真实 publish 探针；vet/gofmt/diff-check exit0。全包复跑（树 `9f9282a`）：engine 1956.381s 仅 2 项环境噪声失败（R6016 / git `0xe06d7363`，两测隔离均 PASS 8.31s/20.25s 合计 28.803s），workbench 干净 PASS 540.616s；未重跑全仓/三端 build/tag-vet（Round 22 全过），`-race` 未跑。详见 HANDOFF §15.20。
- **残余/边界**：其余 `closedKeys`/`peerKeys`/`BarrierStore mirror` 等字符串 map 仍精确（保守）；outbox 资源原始串精确（未归一 stored resource 仍 miss）；missing/file/空 identity 不做别名；`sameDomainLocation` 未缓存、重叠路径跨 repo 仍付 stat；真实模型/真窗/多 vendor/安装门仍 BLOCKED，goal 未完成。

## 41. Round 28 落地记录（M3 真实窗口内容滚动 + 输入面板贴底）

- **提交**：`25f3738`「fix: make M3 content scrollable with a pinned input footer」；新 `internal/ui/m3_root_real_window_test.go`；审核 task-73 首轮不通过（I-1 footer 贴底回归）→ 修复后 task-74 通过（0C/0I，2 Minor）。详见 HANDOFF §15.22。
- **真窗问题**：E2E7 1584×1067 真实窗口（构建 `B47349B9…`）打开手动合并二次确认后，必填原因/“确认提交/取消”溢出到窗口底与固定“发送消息”面板之外，用户/滚轮不可达。根因：`renderM3Root` 根 Column 固定 `Height(Fill)` 且无滚动；卡片/确认区增长后超窗。中间失效尝试：根 Column 加 `Overflow(Scroll)` 导致 `Grow(1)` 失效、默认/短页 footer 上移 265px（I-1）；只滚中部 Row 在真实 E2E7 header+角色团队占满高度后视口中部被压到约 0，合并卡不可见。
- **最终布局（`internal/ui/mygo.go`，`git diff -w` 实质 +8 行）**：根 Column 保持固定 `Height(Fill)`；把顶部区+中部内容整体包进 `ui.ScrollView().Style(style.Width(style.Fill), style.Grow(1), style.Gap(8))`；流末“发送消息”Card 原样留在 ScrollView 外、为根 Column 最后子项固定贴底。顶部/选择器/角色团队/卡片/确认区/详情/消息在同一滚动区；内层“群聊消息流” ScrollView 保留并先于外层滚动链。`footer` 不受滚动影响（始终距底 43.7px）。未改业务/controller/命令语义。
- **Tester 回归（MyGo 官方 `ui.NewTester`，1584×1067，完整 `renderM3Root`+真控制器）**：`TestM3RootMergeConfirmReachableInRealWindowSize` 从关闭态点击合并→滚动→空原因提交被拒→Focus/Type 原因→再滚动→确认提交，断言 fake 恰 1 条 `package.merge` 且 reason 精确；`TestM3RootDefaultFooterStaysPinnedAtBottom` 断言默认空页 footer 贴底。两测均经四变体证实非恒真（HEAD 无滚动：Merge FAIL；root-scroll：Default gap 309.1 FAIL、Merge gap -744.8 FAIL；sticky 去掉 Grow(1)：Default FAIL），多尺寸/嵌套滚动/drawer/page 探针通过。
- **验证**：`internal/ui` 全包 PASS 23.290s（主控；审核员独立 29.070s）；两条新测 `-count=10` PASS 0.712s，审核员 20/20 + `-count=20` 无 flake；vet/build/gofmt/diff-check exit0；未重跑全仓。已知视觉变化：空页“群聊消息流”自然上移 132.7px（顶部区/footer 与基线一致，功能无影响，作为已知布局变化接受）。
- **真窗**：sticky 构建 `FE8F0773…` 在 1584×1067 真实窗口：初始 footer 贴底→滚动到合并卡→点击打开确认区→滚动后原因输入（已聚焦）+确认提交/取消完整可见，footer 仍贴底（证据截图 `m3-e2e7\real-window-r28-*.png`）。最终真实 `package.merge` 未执行（CUA 后台 typeText/paste/pressKey 不写入 MyGo 文本框、Value.SetValue UNSUPPORTED、系统输入审批不可获；原因框已聚焦为空、PID 26164 仍停确认区）；E2E7 仍 idle/passed、mission/master 未动，`m3.real-window` 仍未 PASS。其余门禁/真实模型残余见 HANDOFF §15.22。

## 42. Round 29 落地记录（E2E9 真实两包依赖链：WP-1 合并→同成员 WP-2 真实 DSH 自动执行/提交/审阅→WP-2 合并）

- **提交**：本轮无生产/测试代码改动，仅文档（design §42/HANDOFF §15.23/m3 台账）与运行证据；临时验证 harness 未入库。详见 HANDOFF §15.23。
- **过程连续性与偏差**：`OpenEngineApp` 固定 `DisableAutoResumeQueued:true`，直接重开 E2E9 会把等待 WP-1 的 queued WP-2 转 interrupted/needs-human；这是已登记的“重开→桌面合并→恢复下游”残余。为等价延续“WP-1 审阅后真实 Engine 进程仍在运行、等待人工确认”，本轮用临时、未入库 Go harness 复刻 `OpenEngineApp` 同一真实栈（runlock、正式 store、真实 driverboot/DSH agents、真实 AgentRunner+ScopeAdmitGate、真实 Engine、真实 workbench.Backend），对本次业务/命令语义唯一有影响的差异是设 `DisableAutoResumeQueued:false`（仅验证 M3 卡片/合并，未传 `WithDiscovery`、`MissionRef`/`Workspaces` 等 UI 投影选项，`M3Cards`/`SubmitCardCommand` 不读它们）；`package.merge` 经真实 `Backend.M3Cards` + `Backend.SubmitCardCommand` 单次提交（六键 payload/UI 同公式 stable actionID/失败不重试），非手写状态、非绕过 Git/校验。**这是 Backend 程序化路径，不是 `m3.real-window` 真窗验证**。
- **真实结果（2026-12-27，同成员 `coder.coder`/同一共享 worktree）**：
  1. WP-1 `package.merge`（command `wb-card-package.merge-2d8b4afebad12da1`）12:37:05 `accepted=true/status=published`，merge `c119e36e6c7a57c5ad95cd6d2d0ebd02bbcd3d75`；**同一时刻** WP-2 初始 step `step-pkg-WP-2-5` 由 `queued→running`，真实 DSH 写者自动启动。
  2. WP-2 写者 12:37:37 已在 worktree 写出 `slug_extra.go`/`slug_extra_test.go`；12:38:41 step done，Engine 自动提交 `3115f62a77a56b6dad40f3ab867dbfebb839e331`（仅 owns 2 文件 +61；DSH 沙箱不能写 linked-worktree `.git` 的同既有回退）；WP-2 `reviewing`，真实 reviewer 自动派发 `review-WP-2-v1-WP-2-sh1` running。
  3. 12:39:45 真实审阅 pass：WP-2 `passed`，pending candidate `3115f62a…`、pending digest `57e57b1ace5ff971b8f45b2872d7adfa0d3f86edd21d3ac860d55699bbff228b`；真实 `review.json` `verdict:"pass"`、`issues:[]`、`coveredAcs:[AC-7,AC-8]`、`files:[slug_extra.go,slug_extra_test.go]`；真实 coder report 记录 gofmt/go vet/go test 全过及 git commit 被沙箱拒后交 Engine 自动提交。主控独立 worktree `go test ./... -count=1 -v` PASS 0.416s（`TestSlugList` 4 子 + `TestSlug` 11 子；审核员只读复跑 coder worktree PASS 0.411s）。
  4. WP-2 `package.merge`（command `wb-card-package.merge-2287affd77078dec`）12:40:47 `accepted=true/status=published`，merge `0b6021001b272640db6b76153694141e3dfef251`。最终真实 DAG：base `a70d9d0`；WP-1 `6489794`（parent `a70d9d0`）→ merge `c119e36`（parents `a70d9d0`+`6489794`；tree 同 `6489794`）；WP-2 `3115f62`（parent `6489794`）→ merge `0b60210`（parents `c119e36`+`3115f62`；tree 同 `3115f62`）。两包 `published`、5 步 `done`、mission clean、`go test ./...` PASS 0.099s（`mission-go-test.log`；审核员同 workdir 只读复跑 0.642s）；run `idle`/`finished=false`/`needsHuman=false`（无自动 `run.finish`，属显式独立命令）。
- **意义/边界**：真实模型下“同成员第二包自动执行/自动提交/真实审阅”不再只有单测/脚本 fake Runner 证据；两包均经真实 Git 合并入 mission 且测试通过。仍不代表真实 fail→rework→pass、真实别名重复 `-data-dir`、真窗产品门/m1 安装入口、macOS/Linux；重开恢复下游 queued 未修（harness 以连续运行等价绕过）；未重跑全仓/三端 build/acceptance-tag vet。证据：`m3-e2e9\{wp1-merge-and-wp2-auto.log,wp2-merge.log,engine-state.*,meta.*,feed.*,review-wp2.json,coder-wp2-report.md,mission-git-log.txt,mission-go-test.log,tmp-e2e9-harness-main.go.txt}`。

## 43. Round 30 落地记录（`DisableAutoResumeQueued` 重开窄豁免：干净 awaiting run 的依赖等待步骤保留并恢复）

- **提交**：`603ecf4`「fix: resume dependency-waiting package steps across restart」（6 文件 +574/-42；新 `internal/engine/queued_resume.go`、`internal/engine/queued_resume_test.go`、`internal/workbench/reopen_resume_test.go`；改 `engine.go`、`workbench/app.go` 仅注释、`p7_cli_test.go` 收紧）；独立审核 task-76 通过 0C/0I（1 legacy 环 Minor）→ 加可达性/环/重复包 guard → task-77 通过 0C/0I、Minor 关闭。详见 HANDOFF §15.24。
- **问题**：`OpenEngineApp` 固定 `DisableAutoResumeQueued:true`；旧逻辑重开时把未结束 run 的所有 queued 步骤转 interrupted/needs-human，导致多包 awaiting-merge 链在重开后无法继续（WP-2 等待 WP-1 人工合并，重开后竟 needs-human；用户合并 WP-1 也不再放行 WP-2）。Round 29 harness 靠 `false` 等价保持进程连续绕过，本轮修产品恢复语义。
- **窄豁免（`engine.queued_resume.go`）**：仅干净 run（`!Finished && !NeedsHuman && PendingManualRework==nil`、所有非 queued 步骤 done、无在飞/中断/失败 sibling）且**所有** queued 步骤都是从未启动（StartedAt 零/未 Delivered/Round 0/ReworkAttempt 0/非取消）、绑定 `PkgPending|PkgRunning` 工作包的 initial → 才保留 queued 并记 `resumableQueued`；依赖只允许 `PkgPublished`、`PkgPassed`（待人工合并/发布），或同 run 另一个上述 queued initial 中间包，且至少一个依赖未 published；每个 queued 包经 DFS 的依赖路径都必须最终到达 `PkgPublished|PkgPassed`，环/带终态分支的环/重复 queued 包均拒绝。其余任何 queued（legacy 无工作包手工步骤、rework/resume、needs-human/finished、混合不合格、依赖处于 AwaitingReview/Reviewing/Reworking/NeedsHuman/Done/AwaitingAcceptance 等）仍走旧策略转 interrupted/needs-human + 确定性 feed。
- **loadFromDisk/入队**：true 时保留路径不转换、不写 feed、不标 needs-human/reconcile 写回；`else` 分支与旧代码等价。true 入队只把 `resumableQueued` 步骤用 `queuedStepsInOrder` 重新入队（含缺 StepOrder 的 queued）；false 分支保持原 `StepOrder` 循环/恢复行为不变。`canAdmit` 未改，保留步骤在所有 Depends `PkgPublished`（且 Git ancestor 校验）之前均被拒绝，重开本身不启动任何 Agent；仅显式 `package.merge` 发布依赖后由既有调度器放行下游。未改 Git/写域/scope/member lock/命令校验。
- **测试/实测**：引擎表 `TestCanPreserveQueuedForRestart` 29 子例 PASS（含环/带 passed 分支环/重复包/legacy 无工作包/混合 rework 等）；新增真实 Backend+Engine+Git E2E `TestReopenAwaitingMergeResumesDownstreamAfterManualMerge`：重开后 WP-2 仍 queued/150ms 无 Agent 调用→真实 `SubmitCardCommand` 合并 WP-1→WP-2 自动写者/审阅者 pending（coder 2、reviewer 2、analyst 1、5 步）→run idle→真实合并 WP-2→两包 published、无 needs-human、Agent 共 5；最终定向 PASS 40.63s，审核员三次 PASS 68.82s/43.61s/32.25s（另验证 Close 未合并→再次重开仍 queued/不自动跑后完整链 PASS）。既有 `TestRunEngineTurnAwaitingMergeMultiPackageDependsChain` 收紧为必须 queued/不 needs-human，PASS 11.97s。修复前 HEAD `5556a27` 临时 worktree/overlay 新 E2E 必 FAIL 于重开 needs-human（非恒真）；task-77 真 Engine 探针确认 legacy A↔B queued 环重开为 needs-human/interrupted/Agent 0，不误杀菱形 DAG/三包链。`vet/build/gofmt/diff-check` exit0。
- **全包/残余**：最终树 `internal/workbench` 全包 PASS `615.234s`（`%TEMP%\round30-workbench-full-final2.log`），`internal/engine` 全包 PASS `1969.929s`（`%TEMP%\round30-engine-full-final.log`）。未重跑全仓/三端 build/acceptance-tag vet、`-race` 不可用；真实 DSH 模型重开恢复 E2E 未重跑（本轮 E2E 用 Fake Agent）；真实模型 fail→rework→pass、真实别名重复 data-dir、真窗 `m3.real-window`/m1/macOS/Linux 仍待，goal 未完成。

## 44. Round 31 落地记录（E2E10 真实 DSH 模型端到端验证 Round 30 重开恢复）

- **提交**：本轮无生产/测试代码改动；仅真实 E2E10 运行证据与文档（详见 HANDOFF §15.25）。代码仍 `603ecf4`（Round 30 修复）；E2E10 使用当前树 `HEAD=7c2ac3f` 构建的 CLI + 临时 harness。独立审计见本轮审核记录/最终提交说明。
- **方法**：全新 E2E10 根 `real-e2e10-20261227-1445`（repo 从 E2E9 `master a70d9d0` 干净克隆、独立 `global` 仅复制 `agents.json`、独立 `engine-data`、ACL 预修 + watcher）；`coagents-cli-r31.exe`（sha `73E6F375…`）真实 DSH 首轮至 awaiting-merge；临时未入库 harness `tmp-e2e10-reopen.exe`（sha `6F3C818E…`；源码副本在证据目录、源目录已删）**直接调真实 `workbench.OpenEngineApp`（`DisableAutoResumeQueued=true`）**，经真实 `Backend.M3Cards`/`SubmitCardCommand` 单次提交六键 `package.merge`，不再用自定义 Engine/绕过开关。
- **真实结果（2026-12-27）**：
  1. CLI 14:52:08 `awaiting-merge`（WP-1 `passed`, candidate `1699a4ed…`/digest `5b51ede1…`；WP-2 initial `queued`；4 steps）。
  2. 14:52:34–14:52:37 第一次真实重开：run `running/needsHuman=false`、WP-2 仍 `queued`；3 秒后仍 `queued`、无 DSH 启动→`REOPEN_INSPECT_OK`、cleanup ok。
  3. 14:52:47 第二次真实重开仍保留 WP-2 queued；14:52:59.773 WP-1 `package.merge` accepted/published，merge `ccb408fb68e35bff32cf7e15682808b970cfd5c9`；同刻 `step-pkg-WP-2-5 queued→running`，真实 DSH WP-2 writer（AgentID `dsh-native-8ac93cae`、Driver/Entry `dsh-native`、session-b22bad6c…）14:52:59.560–14:54:12.613；Engine 自动提交 `b00caa6f2add472efd53d677199d885226dac5fb`（+14/+51 仅 owns 2 文件）；真实 reviewer（session-c55edcf4…）14:54:16.973–14:55:19.475，`review.json` pass/issues[]/AC-7,8/files + go test 全过；14:55:22.160 WP-2 `passed` pending candidate `b00caa6f2add…`/digest `b41fc9053108e8a5586e1e5f97ebb34578d7df679c5448577484425a9ca67547`，5 步 done、run idle/needsHuman=false。
  4. 14:55:56 第三次真实重开（4 卡：WP-1 published 只读、WP-2 passed pending、两 review pass）；14:56:02.477 WP-2 `package.merge` accepted/published，merge `2a899b1456aac659b3c8f2398893f49e0a5ece51`；两包 published、5 步 done、run idle/finished=false/needsHuman=false。
- **佐证**：真实 DSH events：WP-2 writer 共 46 events、reviewer 共 32 events（总数含 lifecycle/status；rich 类 writer 8 tool_call/8 tool_result/7 thinking/2 text/1 final/1 session，reviewer 5/5/4/1/1/1）；真实 mission DAG `a70d9d0→1699a4e→ccb408f` + `b00caa6→2a899b1`（父链如 HANDOFF），mission HEAD `2a899b1`、clean、master `a70d9d0`；worktree `go test` PASS 0.457s，mission `go test` PASS 0.441s；live 与归档 engine-state SHA 一致 `87440304…`；证据 `m3-e2e10`。
- **结论/边界**：Round 30 窄豁免在真实 DSH 模型 + 真实 OpenEngineApp 下完成目标闭环（重开不自动跑→再次重开手工合并 WP-1→WP-2 自动真实写/审→合并 WP-2）；Round 30 登记的“真实 DSH 重开恢复 E2E 未重跑”关闭。`m3.real-window` 真窗/CUA 仍 BLOCKED；真实模型 fail→rework→pass、真实别名重复 data-dir、m1 入口/安装、macOS/Linux 实机仍待；未重跑全仓/三端 build/tag-vet（Round 30 全 workbench/engine 已 PASS）；`-race` 不可用。详见 HANDOFF §15.25。

## 45. Round 32 落地记录（E2E11 真实 DSH 人工打回续改 `manual.rework`；首轮真实审阅直接 pass，未触发自动 fail→rework）

- **提交/范围**：本轮无生产/测试代码改动；仅真实 E2E11 运行证据+文档（详见 HANDOFF §15.26）；代码仍 `603ecf4`/当前 HEAD `f513d56` 的 CLI（与 E2E10 同 SHA）。
- **方法/注记**：新根 `real-e2e11-20261227-1508`（干净 fixture；独立 global；ACL 预修+watcher）；真实 CLI `coagents-cli-r32.exe`（sha `73E6F375…`）真实 DSH 首轮；临时未入库 harness `tmp-e2e11-rework.exe`（sha `3C0ADF68…`，源码副本已归档、目录删除）直接调真实 `OpenEngineApp`（true）+ `Backend.SubmitCardCommand` 提交 `manual.rework`/`package.merge`（六键/同 UI actionID）。两处调用注记：①CLI 实际落到默认数据根 `C:\Users\5001494\AppData\Roaming\Coagents\engine`（仅含 E2E11 run；推断 PowerShell 对含引号 prompt 的原生传参拆分吞掉后续 `-data-dir` 等 flag；同一二进制 E2E10 显式根正常，不是代码回归）；②`manual.rework` Reason 经命令行在首双引号处截断（送达 `请在 slug_test.go 的表驱动测试中补充两项 AC 相关用例：输入 `；coder report 如实记录并在其上补了两项跨 AC 组合用例）。
- **真实结果（2026-12-27）**：CLI 15:14:04 `awaiting-merge idle steps=3`；WP-1 `passed/codeVersion=1` candidate `34716edf…`/digest `85c60555…`，真实 reviewer v1 首轮 **pass**（17 子用例），`ReworkRounds=0`、无 rework 步→未发生自动 fail→rework。15:16:30 真实 OpenEngineApp inspect；15:17:02.149 提交 `manual.rework`（ID `wb-card-manual.rework-b3271f5fe9ecf63d`），15:17:11.557 `accepted/status=rework-dispatched`，创建同成员续改步骤 `manual-rework-WP-1-39a0371922e6e19b`（真实 DSH session-bc3ce5ca…，15:17:11.253–15:18:49.578），真实新提交 `58f94ee27c5c…`（parent 34716ed，15:18:51，仅 slug.go +1/-1（2 行变化，EOF 换行）+ slug_test.go +5/-1（两组合用例+空行+EOF 换行；合计 +6/-2））→codeVersion=2、PendingManualRework 清理→自动派发 v2 真实审阅 `review-WP-1-v2-WP-1-sh1`（session-d2adc343…，15:18:52.907–15:19:52.678）→15:19:55.927 **v2 pass**（19 子用例），pending candidate `58f94ee…`/digest `818d09ca…`，5 步 done/idle/needsHuman=false。15:20:37.944 WP-1 `package.merge` accepted/published（ID `wb-card-package.merge-654480148f3ef95c`），merge `0ae0cbadfa7543…`；最终 WP-1 published/codeVersion=2、idle/finished=false/needsHuman=false。
- **佐证**：真实 DSH events 各步事件总数/rich 子集（总数含 status/生命周期）：analyst 37/23（8/8/4/1/1/1）、WP1 62/41（14/14/7/4/1/1）、v1 review 57/38（13/13/7/3/1/1）、**manual resume 58/35（11 tool_call/11 tool_result/8 thinking/3 text/1 final/1 session）**、**v2 review 40/25（9/9/4/1/1/1）**；AgentID `dsh-native-8ac93cae`，resume/v2 reviewer 有真实 BackendSessionID。mission DAG `a70d9d0→34716ed→58f94ee→0ae0cbad`（merge parents a70d9d0+58f94ee），mission clean/master 未动；worktree `go test` PASS 0.438s、mission PASS 0.433s；live=归档 state SHA `C964B197…`；证据 `m3-e2e11`（另默认根留有 E2E11 run，未移动）。
- **结论/残余**：真实模型下“自动审阅 pass→人工 `manual.rework`→同成员原会话真实续改/自动提交→自动复审 pass→真实合并”闭环成立（补强 §14.5 的“自动审阅后 manual.rework”）；**真实模型自动 blocker fail→自动 rework→pass 仍未验证**（E2E11 首轮 reviewer 直接 pass）；真实别名重复 data-dir、`m3.real-window` 真窗/CUA 仍 BLOCKED、m1 三家/安装、macOS/Linux 实机仍待；未重跑全仓/三端 build/tag-vet（Round 30 全包 PASS 为最新代码验证）；`-race` 不可用；goal 保持 active。

## 46. Round 33 落地记录（E2E12 真实暴露“人工续改后自动 rework 未继承最近活跃 scope”缺陷→修复；E2E13 真实 blocker fail→自动 rework→v3 pass→merge）

- **触发/范围**：Round 33 继续验证真实模型自动 blocker fail→自动 rework→pass。真实 reviewer 首轮仍自然 pass，故经真实 `manual.rework` 给出明确覆盖 AC-2 的用户指示（保留大小写、同步测试/README），让同成员 coder 产生真实 AC 违规提交，v2 真实 reviewer blocker fail 后由 Engine 自动 rework。**fail 为真实人工受控诱发，不是自然首轮失败**；E2E13 首轮 reviewer 仍 pass（0 issue）。E2E12（修复前代码）先真实暴露缺陷；修复后 E2E13 重跑同一链条通过；详见 HANDOFF §15.27。
- **E2E12 缺陷（修复前真实现场）**：根 `real-e2e12-20261227-1533`，证据 `m3-e2e12`。首轮 pass 候选 `d8bad6c`；真实 manual.rework（commandID `wb-card-manual.rework-cc65385d665a8427`）→同会话真实续改提交 `d5497ce`（删除小写化）→真实 v2 review fail（3 blocker：AC-2/AC-6/AC-4 + 1 major AC-5）。Engine 自动派发 `rework-WP-1-r1-3`，但启动即被 DSH scope gate 拒绝：`写域与预留 scope-1276fbc86825-manual-rework-WP-1-bdb008468cde0494 未释放写域重叠`；自动 rework 取新 `scope-1276fbc86825-rework-WP-1-r1-3`，`writeState=unknown`，run 保守转 `needs-human`（`打回是否发生代码写入未知（Unknown），禁止开新自动轮`），无新提交。现场 state/review/monitor 归档保留。
- **根因与修复**：手动交接 barrier 释放了初始写者预留，manual resume 因此以新活跃预留继续写；旧 `inheritWriterScopeIntent` 只查 `StepKindInitial`，初留已释放即放弃，自动 rework 未继承 manual resume 的活跃 IntentID，新建重叠预留而被拒。修复 `internal/engine/delivery.go`（commit `2788198`）：按 `StepOrder` 反向找最近一个同包、同成员、同 worktree、未取消、`StepDone` 的 `Initial/Rework/Resume` 写步骤继承；`isWriterScopeLineageKind` 显式排除 `StepKindColdStart`（既有 hardening 契约要求显式 resume 冷启动新建独立预留）；仍要求旧预留活跃且无 Unknown、逐键覆盖 `ActionPlan+outbox` 写键，不满足保持新 IntentID（fail-closed）。不改调度/ScopeManager/合并释放规则；仅 production 文件 1 处 + 注释。
- **回归/验证**：新增 `TestAutoReworkInheritsLatestActiveReservationAfterManualHandover`（真实 ScopeManager，手动交接释放→manual resume 新预留→自动 rework 1/2 均继承并 `Admit` 写/outbox 放行）与 `TestP7AutoReviewManualReworkThenAutoReworkInheritsManualScope`（真实 Engine/git：v1 pass→manual.rework→resume 新 commit→v2 fail→自动 rework 继承 scope 并提交→v3 pass；`ReworkRounds=1/CodeVersion=3/7 步`）。修复前基线 `e15394a` 两测试均失败（继承为空），修复后 PASS（14.12s）；`go vet ./internal/engine ./internal/workbench`、`go build ./...`、`gofmt -l` 无问题。初版把 `ColdStart` 也纳入继承，全量 engine 首跑 FAIL 2419.860s（`TestEngineHardeningColdStartCarriesOriginalReservation`；另 `TestManualReworkRejectsPublishedCandidateWithoutFixBase` 的 git `0xe06d7363` 为环境噪声，隔离重跑 PASS 24.04s；`engine-full-after-broadfix-first.log`）。加白名单后定向复跑全部 PASS：冷启动 1.97s、reject 24.04s、既有自动往返 10.31s、新集成 30.44s、新单元 0.64s（`post-full-fix-targeted.log` 68.205s）。最终代码全量：并发尝试遇环境噪声——workbench FAIL 1050.897s 仅 `TestBackendManualReworkAcceptedWaitingOrDispatchedThroughRealEngine` 的 git `runtime error R6016`/exit 128；engine FAIL 3402.902s 仅 `TestManualReworkRejectsAbandonedUnknownScope` 子测的 `git worktree add: fork/exec git.exe: Access is denied`；隔离复跑分别 PASS 30.47s/97.66s（`isolated-workbench-noise-test.log`/`isolated-engine-noise-test.log`，失败日志 attempt2 保留）。随后串行干净复跑：`engine` **PASS 2671.280s**（`engine-full-clean-attempt3.log`）、`workbench` **PASS 640.119s**（`workbench-full-clean-attempt3.log`，exit 0）；初版 workbench PASS 878.037s 保留 `workbench-full-after-broadfix-first.log`。早先定向宽集在真实 E2E 并发负载下曾以 Go 默认 10m 超时（无断言失败，`targeted-tests-after-fix.log`），非产品失败。
- **E2E13 真实闭环（修复后）**：新根 `real-e2e13-20261227-1554`、证据 `m3-e2e13`；fix 后 CLI sha `255C56D0…`、harness sha `14028A5E…`。v1 pass 候选 `5a39c2f`（0 issue）→真实 manual.rework `wb-card-manual.rework-3d092f18bbd0db39`→resume 提交 `4c65398`（manual resume 活跃 scope `scope-c519d21a2464-manual-rework-WP-1-9345fc68a798cd6e`）→v2 fail（3 blocker：AC-2/AC-6/AC-5）→自动 `rework-WP-1-r1-3` **继承同一 scope**、真实提交 `c3794a7`（恢复 ASCII 小写/AC-6 期望/README 修正）→v3 pass（0 issue）→真实 `package.merge` `wb-card-package.merge-1a937d939cc651e8` → merge `64976f45`、WP-1 `published/codeVersion=3/reworkRounds=1`、7 步 done、run idle/needsHuman=false/finished=false。DAG `a70d9d0→5a39c2f→4c65398→c3794a7` + merge `64976f45`（parents a70d9d0+c3794a7）；mission clean；worktree/mission `go test` PASS 0.529s/0.454s；live state SHA `EE3559AC…` = 归档。真实 DSH events 381 行；v2 review 45/28、auto rework 25/12（3 tool_call/3 tool_result/3 thinking/1 text/1 final/1 session）、v3 review 30/15；真实 coder 初始/resume/rework 同 session-190e5377…、reviewer 三轮同 session-f40715a0…；`AgentID=dsh-native-8ac93cae`。
- **结论/边界**：真实模型 blocker fail→自动 rework→pass 的全链已在修复后真实闭环验证；E2E12 证明该修复必要。**fail 由人工 manual.rework 指示诱发（覆盖 AC-2），非自然首轮失败**；E2E13 v1 仍自然 pass（0 issue）。`m3.real-window` 真窗/CUA 仍 BLOCKED（E2E7 idle/passed/mergeCommit 空）；真实别名重复 data-dir、`m1.real-entry` 三家/安装、macOS/Linux 实机、`run.finish` 显式独立命令仍待；未跑全仓/三端 build/tag-vet，`-race` 不可用；Goal 保持 active。

## 47. Round 34 落地记录（关闭 M-1：对端步骤在飞时 merge claim 提前禁用与零副作用拒绝）

- **问题/提交**：M-1 为 P7d 遗留 Minor：WP-1 pending 而对端 WP-2 只读 review 仍 Running（outbox 预留未闭合）时确认合并 WP-1，会在发布阶段被判 needs-human，待 review 完成重试才成功。本轮 `internal/engine/cards.go` 新增 `peerInFlightStepForMerge(st,pkg)`：按 `StepOrder` 找同 run 其它 `WorkPackageID` 的 `Running`/`Cancelling` 步骤；`mergeActionClaim` 在既有判据后、返回 enabled 前禁用并说明“对端工作包 X 的步骤 Y 仍在飞（kind/status）…请等待该步骤结束…当前不会消耗待验收候选”。`cmdPackageMerge` 共用该 claim → `rejectManualAction`（`ErrBadCommand`/`status=rejected`）零副作用拒绝；对端 queued/done/failed/cancelled 或非包级步骤、同包步骤不受影响。不改 publication/ScopeManager/peer 闭合/既有 unresolved 安全边界。
- **测试/验证**：新单元 `TestMergeClaimDisabledWhilePeerStepInFlight`（10 子例）与 Engine 级真实 git 集成 `TestP7ManualMergeRejectsWhilePeerReviewInFlightAndSucceedsAfter`：WP-2 review 阻塞 Running 时 WP-1 merge 卡 disabled+原因、直接 merge rejected 且 pending/Git/审计事件零改动、run 非 needs-human；放行后同一 WP-1 候选真实合并成功、WP-2 也真实合并（2 merge commits）。基线 `89d7373` 新测试失败，修复后 PASS 18.40s；定向日志总 93.090s（含新 M-1 集成 15.28s、新单元 0.00s；既有两包真实合并/外部 unresolved 阻断/unclean peer 阻断回归约 77.63s）全 PASS。`go vet ./internal/engine ./internal/workbench`、`go build ./...` exit0、`gofmt -l` 空（`go-vet-r34.log`/`go-build-r34.log`）；全量 workbench **PASS 640.108s**。全量 engine 首轮 FAIL 2445.507s，仅 2 个 60s 等待超时（`TestP7AutoReviewMissingOrInvalidMetaNeverPasses/empty_reviewMeta.files`、`TestP7PerMemberIndependentWritersRemainSerializedByUnknownReadDomain`；均不经过 merge claim），隔离复跑 PASS 91.67s/17.93s；重试全量 engine **PASS 2881.964s**（exit 0，`engine-full-r34-attempt2.log`）。
- **范围/残余**：M-1 关闭；登记边界：非包级 Running/Cancelling 步骤（如 analyst/continue 只读问答持 outbox 预留）不在 peer 包判据内，此时合并仍可能由既有 unresolved 保守 needs-human（未比旧版更差，未扩大范围）；M-2（branch precheck TOCTOU）、P7f 后延项、`work=auto`+AutoReview、真实别名重复 `-data-dir` E2E、自然首轮真实 fail、`m3.real-window` 真窗/CUA（E2E7 idle/passed/mergeCommit 空）、m1 三家/安装、macOS/Linux、run.finish 仍待；全仓/三端/tag-vet 未跑；`-race` 不可用。详见 HANDOFF §15.28。

## 48. Round 35 落地记录（关闭 M-2：成员分支预检错误分类 + 分支所有权两步创建）

- **问题/修复**：M-2：`CreateMemberWorktreeAt` 旧 `runGit(show-ref --verify --hash)` 把任何非 nil error 当不存在；瞬态错误会落到 `worktree add -b`；预检后外部并发同名分支出现时旧回滚会仅凭“分支存在”就删除该外部分支。`internal/worktree/manager.go`：预检改用 `MemberBranchExists`（exit1 才是不存在，其它 error 原样传播）；新增 `memberWorktreeCreateBranch` 默认 `git branch <branch> <baseOID>` 作为所有权边界，创建失败直接返回且不回滚；`memberWorktreeAdd` 默认 `git worktree add <wtPath> <branch>`（不再 `-b`），仅在本调用拥有分支后 attach 失败才走既有精确回滚。API/命名/权限不变；wtPath 外部抢占竞态未扩大修复（沿用既有预检/回滚），已登记。新增理论窗口（有意 fail-closed）：branch 创建返回 error 但 git 已写 ref（极窄 ctx kill）或 branch 成功后 attach/回滚前崩溃时可能留孤儿成员分支，不自动回收（避免删所有权不明分支）；回滚失败仍如实报告遗留。
- **测试/验证**：新 `member_worktree_precheck_test.go`（既有同名分支拒绝并保留；取消 ctx 的预检错误必须传播为 `检查成员分支`，旧树基线该测 FAIL、旧代码落到 `worktree add -b`）、新 `member_worktree_concurrent_branch_test.go`（hook 模拟预检后外部建同名分支；Create 返回 `创建成员分支` 错误且外部分支/OID/无 wtPath 保留）。既有回滚测试调新 attach hook 后仍 PASS；定向 7 测 PASS 44.470s；全量 worktree **PASS 128.625s**；vet/build/gofmt 通过。全量 workbench **PASS 653.831s**。全量 engine 首轮 FAIL 3016.050s 仅 3 项环境型失败（`TestNoLockReleaseForUnknownStop` 30s 取消等待超时；M-1 集成末步 git `Access is denied`；Authority/Corrupt 60s wait），隔离复跑全 PASS（`isolated-r35-engine-noise-rerun.log`）；engine attempt2 FAIL 2435.801s 唯一失败 `TestP7IndependentAutoReviewPackagesRealManualMergeBoth/WP-1_then_WP-2` 90s 等待超时，孤立 `-count=2` 该顶层测试两轮 PASS（48.77s/62.27s）；engine attempt3 FAIL 2534.553s，仅 2 项环境型失败（`TestManualReworkRejectsWrongStateAutoWorkAndGitDrift` 的 git `exit 0xffffffff`；`TestP7PerMemberWorktreesAuditEachPackageOwnsCleanly` 45s wait），隔离复跑 PASS 17.74s/14.63s（`isolated-r35-engine-attempt3-noise.log`）。**三轮全量 engine 均未取得单次绿灯，全部 6 个失败实例均为环境型等待/Windows git 瞬时错误且逐项隔离复跑 PASS，无断言/逻辑失败；不宣称全量 engine PASS**；worktree 全量 PASS 128.625s + workbench 全量 PASS 653.831s + vet/build/gofmt 通过。
- **范围/残余**：M-2 关闭；M-1 非包级 Running 边界仍登记；P7f、`work=auto`+AutoReview、真实别名 data-dir E2E、自然首轮真实 fail、`m3.real-window`（仍 BLOCKED）、m1、macOS/Linux、run.finish 待；全仓/三端/tag-vet 未跑；`-race` 不可用。详见 HANDOFF §15.29。

## 49. Round 36 落地记录（真实别名/重复 `-data-dir` E2E：合并两个跨数据根 gate 的 active Reserved 墓碑误阻断）

- **问题/缺陷链**：Round 21 只让 `canAdmit` 忽略不同物理仓库旧根的 active Reserved，合并路径仍全局扫描共享 ScopeDir 全部墓碑。E2E14（真实 DSH，两个独立仓库/数据根共享显式 ScopeDir、B 经 `data-b-link` junction）中，A awaiting-merge 保持 active Reserved 时 B 也能到 awaiting-merge（A state 未变、ns 不同、别名 canonical 稳定），但 B 的 `package.merge` 被 `collectUnresolvedAutoScopes` 报 `人工合并前存在未决写域/未证实停止屏障（scope-d88…-step-pkg-WP-1-3）` 置 needs-human。仅修该处后 E2E15 又暴露 `PublicationManager.admitPublishScope` 的 `写域屏障未闭合：存在其它未闭合写域预留: scope-02e7…-step-pkg-WP-1-3` 第二次 needs-human。
- **修复（`internal/engine/publication.go`）**：新增共用保守判据 `isCrossRootForeignReservedScope(scopeNamespace, repo, ts)`：仅显式共享 ScopeDir（ns 非空）+ 其它 salted ns + `Phase==Reserved` + 无 UnknownWrite/Kinds/Scopes + `reposProvablyDifferent`（两端可读、规范别名路径不等且 `!os.SameFile`）才忽略；`collectUnresolvedAutoScopes` 与 `admitPublishScope` 全局墓碑循环均跳过这类异根 active Reserved。`PublicationConfig.ScopeNamespace` 注入未导出 `PublicationManager.scopeNamespace`，由 `publicationManagerForRun` 设置 `Engine.scopeIntentNamespace`；未设置时为空、保持原全局阻断。未改 `canAdmit`/`ScopeManager.Admit`、未放宽同仓库/别名、legacy 未命名空间、Running/Cancelling/Abandoned/Unknown、缺失/不可读旧 repo；默认 per-store ScopeDir 行为不变；`admitPublishScope` 在 Closed/Peer 均为空时仍走 `ScopeManager.Admit` 的 legacy/无闭合写者保守 fallback（不跳过异根 Reserved）。
- **测试/验证**：新 3 测（collect 异仓库放行+同仓库/别名仍阻断+墓碑 intact、15 边界表、publish closure 异仓库放行+同仓库阻断）加既有跨根 admission 两测 **PASS 1.998s**；受影响既有回归组（全部 namespace + auto/manual unresolved、P7 external unresolved/peer unclean 等）**PASS 175.142s**，未放宽旧安全边界。修复前 `a66b4c0` 临时 worktree baseline 两测均 FAIL（分别返回 A intent；`存在其它未闭合写域预留: …`，`baseline-r36-tests.log`）。最终真实 E2E16（`real-e2e16-20261228-0021`）：A ns `3a0045f9f401` active 期间 B 经 `data-b-link` ns `1b461d489fef` 的真实 `package.merge` 成功（`3f9cdee…`），A active SHA 未变；随后 A 经真实 `data-a` 合并成功（`b0b738b…`）。两包 published、run idle/needsHuman=false/finished=false、mission HEAD==mergeCommit、parents 正确、master 不动、mission 测试 PASS 0.582s/0.599s；最终 6 tombstone 写键全 released；alias↔real 重开状态/ns 不变。go vet/build/gofmt/diff-check 通过；全量 workbench **PASS 997.993s**（`workbench-full-r36.log`）；全量 engine attempt1 FAIL 2167.200s 唯一失败已知取消等待抖动 `TestNoLockReleaseForUnknownStop` 30s wait（31.59s；隔离 `-count=3` 2 PASS/1 同超时，`isolated-r36-nolock-count3.log`），单独重试 attempt2 **PASS 2162.166s**（exit 0，`engine-full-r36-attempt2.log`）。
- **范围/残余**：真实别名/重复 `-data-dir` E2E 关闭。保留保守边界：同仓库多数据根/别名合并仍阻断；legacy/Running/Cancelling/Abandoned/Unknown/缺失旧 repo 仍全局阻断；未覆盖别名（mapped drive/8.3 等）仍可能 ns 漂移；`reposProvablyDifferent` 仅证明目录不同（父/子目录等既有边界）。E2E14/E2E15 失败现场保留 needs-human。P7f、`work=auto`+AutoReview、自然首轮真实 fail、`m3.real-window`（仍 BLOCKED）、m1、macOS/Linux、run.finish 待；全仓/三端/tag-vet 未跑；`-race` 不可用。详见 HANDOFF §15.30。

## 50. Round 37 落地记录（P7f 切片：`plan.json` 可选 `reviewAll:true` 同包全部 reviewer 全量冗余分片）

- **动机/边界**：既有自动 plan 派发固定每包 1 个 shard、reviewer 包间轮转；P7c/P7f 的底层 `dispatchAutoReviews`/ReviewGate 已支持一个包多 shard 串行审阅与全片收齐（既有手动追加多 shard 测试）。本轮把“同包多 reviewer”接到自动 plan：**可选** `plan.json` 顶层 `"reviewAll":true`，启用时每包为冻结团队全部可用只读 reviewer 各建 1 个覆盖该包全部 AC 的独立冗余分片（Plan Option A）。省略/false 保持原单分片轮转，默认与旧证据不变；未做 Option B AC 分区、逐包 reviewer 选择、重派/重启重放。
- **实现**：`internal/agent/contracts.go` 的 `Plan.ReviewAll`；`verdict.ValidatePlan` 严格 `decodeBool` 校验可选字段（true/false，否则字段错误；省略 false）并保留；`engine.buildAutoReviewShards` 在 `reviewAll` 时按冻结 `reviewerIDs` 顺序生成 `<pkgID>-sh1..shN`（`RequiredAC` 为包 ACs 深拷贝、`RoleID` 取冻结 reviewer、`Sandbox=read-only`、`AllowReassign=false`），否则保持原 `-sh1` 轮转；`autoPlanDispatch.ReviewAll` 传入审计/feed：`Reviewers`/`ShardIDs` 按包序列出全部分片（默认输出不变），feed 明示 `reviewAll=true`/全部 reviewer/全片须通过。`internal/roles/builtin/analyst.toml` 提示记录该可选开关（仅用户明确要求每包全部 reviewer 复审时启用，不编造成员 ID）；`dispatchAutoReviews`/ReviewGate/合并门禁未改。
- **测试/验证**：verdict 校验三非法值 + true/false 保持 PASS 0.638s；roles 0.783s、agent 0.687s。新 Engine 测试 `TestP7PlanDispatchReviewAllCreatesFullACShardPerReviewer`（1 包 2 reviewer→2 个全量 AC 分片、两 review step 串行真实完成、gate 收齐两 fragment 才 pending、审计/feed 全片）PASS 9.83s；新 `TestP7PlanDispatchReviewAllBlockerTriggersReworkAndReevaluatesShards`（首轮 sh1 blocker→自动 rework 新候选→v2 sh1/sh2 两片均 Done→gate 收齐两 fragment 才 pending，ReworkRounds=1；旧轮 sh2 不污染新候选；Round39 改为旧轮 queued shard 在产生新候选时直接 queued-cancel/不启动，详见 §52）PASS 9.90s；修复前 `80b93bc` baseline pass 测 FAIL 7.25s（旧代码仅 1 shard、`ReviewMember=reviewer.r1`），非恒真。P7 套件第一轮 PASS 528.786s（未含新 blocker 测）；最终 attempt1 FAIL 408.038s 仅既有 45s 环境等待超时 `TestP7AutoReviewManualMergeStillBlocksExternalUnresolvedTombstone`（隔离 PASS 24.34s；两新测仍 PASS 6.86s/8.77s），最终 attempt2 **PASS 644.317s**（含两新测 7.15s/10.13s）；workbench `^TestBackendP7` 5 E2E PASS 217.738s；vet/build/gofmt/diff-check 通过；全量 engine **PASS 2625.442s**（编译早于新增 blocker 测，生产代码相同；新测在最终 P7 套件验证）；未重跑全量 workbench。E2E17 真实 DSH 更严格 9-AC Unicode/CamelCase slug 自然首轮 pass（`real-e2e17-20261228-0225`，3 步、0 issue、31 子用例），再次未观察到自然首轮 fail。
- **范围/残余**：P7f 仅部分切片（可选 Option A）；默认不变；多 shard 全过时既有单值 `Pkg.ReviewMember` 仍写最后提交 shard 的 reviewer（Round41 已新增 `ReviewMembers` 多值契约，见 §54；此前成员保留于 fragments/审计）；未做 AC 分区/重派/重启重放/reviewMeta 防伪加固。`m3.real-window`/`m1.real-entry` 等产品门仍 BLOCKED，`work=auto` 生产入口/自动 finish 已由 Round39 补上（见 §52）；`main=auto`/自动 analyst 终验仍待；全仓/三端/tag-vet 未跑、`-race` 不可用；`reviewAll=true` 同包多 reviewer Round37 时仅由 Engine scripted 测试验证；Round38 E2E19 已补真实模型双 reviewer E2E（见 §51），真实窗口多 reviewer E2E 仍无；Round36 两提交已恢复推送（`origin=80b93bc`）；Round37 已提交 `c21a4c0`/`e60850d` 但多次 push 失败尚未推送（本地领先 2 提交），Round38 续记；Goal active。详见 HANDOFF §15.31。

## 51. Round 38 真实验证记录（E2E19：真实 DSH 双 reviewer `reviewAll:true`）

- **结果**：当前 `e60850d` CLI 真实运行 E2E19（`real-e2e19-20261228-0432`，证据 `m3-e2e19`）：工作区 `.coagents/roles/reviewer.toml` 定义两 read-only 成员 `reviewer.r1/r2`（同一 available DSH 实例但独立真实 backend session），analyst 输出 `plan.json` 顶层 `reviewAll:true`；`Package.ReviewShards` 生成 `WP-1-sh1→reviewer.r1`、`WP-1-sh2→reviewer.r2`，两片 RequiredAC 均 AC-1..AC-9；两真实 review step 均 Done，两真实 review.json 均 `pass/issues=[]/coveredAcs AC-1..AC-9`；feed `plan-dispatched` 明示 reviewAll=true/全部 2 reviewer/所有分片须通过，`review-approved` 明示“2 个分片；审阅成员 r1、r2”；最终 `awaiting-merge state=idle steps=4`、WP-1 passed、ReviewPassed、ReworkRounds=0、pending `d77ad2f2…`/digest `bd159dd5…`、merge 空、未 finish；`ReviewMember=reviewer.r2`（既有单值字段写最后 shard reviewer，成员保留 fragments/feed）。State SHA `62231620…`，events 248/feed 5。
- **旧二进制对照（非缺陷）**：E2E18（`real-e2e18-20261228-0425`，`m3-e2e18`）冻结了 r1/r2 且 plan 已有 `reviewAll:true`，但误用了 E2E16 的 Round36 CLI（`879A9E2C…`，无 Round37 代码）→ 仅 1 shard/3 步；重建当前 CLI（`46CC6BC9…`）后 E2E19 通过。保留 E2E18 为对照。
- **残余**：关闭“reviewAll 多 reviewer 仅 scripted 测试”；真实模型双 reviewer 限同一 DSH 驱动/单包/真实只读审阅。多厂商 reviewer（Claude/Codex/Reasonix 缺 ACP 桥）、真实模型多包×多 reviewer（Round40 E2E23 已补同驱动两包×两 reviewer，见 §53）、真实窗口多 reviewer 仍未验证；Option B AC 分区、逐包自定义 reviewer、重派/重启重放、reviewMeta 防伪加固仍未做；`ReviewMembers` 多值契约已由 Round41 新增（见 §54）。E2E14/15 现场保留；至 Round38 自然首轮 fail 未观察到、m1/m3/自动终验/全仓三端 tag-vet/-race 仍待（Round39 E2E21 首次自然 blocker→rework→pass、CLI work=auto 入口完成，见 §52）。推送：Round38 文档提交后已推送（`origin=c20b475`）。详见 HANDOFF §15.32。

## 52. Round 39：CLI `-work manual|auto` 生产入口与旧轮 queued 审阅分片取消

- **命令/API 契约**：`coagents-cli run` 新增 `-work manual|auto`，默认 `manual`（保持现有审阅通过后登记待验收/人工确认合并）；`auto` 为显式 opt-in。CLI 严格校验（仅这两个小写值；空串/空白/大小写变体/其它值 exit2，Engine 未启动）。`workbench.EngineRunRequest.WorkMerge`（空=`manual`）经 `OpenEngineApp` 前归一化与拒绝非法值，再经 `ui.Command{Kind:"submit-input", WorkMerge:...}` 到 Backend；`ui.Command.WorkMerge` 仅用于新建冻结会话的 `submit-input`/`start`，空沿用 Backend 默认 manual。
- **冻结与发布语义**：`Backend.buildStartPayload` 把 `workMerge` 同时写入 `StartSessionPayload.WorkMerge` 与 `FrozenRules.Merge`——后者是 Engine 发布门禁的冻结优先级来源。非法值在角色加载/绑定/冻结前拒绝，不改投影/草稿/不调用 Runner；已冻结会话若 `submit-input` 显式带非空 WorkMerge，直接拒绝（不创建新 run、不静默改冻结模式），空仍按既有 continue。`auto` 只影响合并模式：审阅仍须 ReviewShards 配置齐全并经 ReviewGate 通过；未过审/阻断/冲突/写域屏障仍 needs-human/非成功；不绕过任何门禁。全部包 published 后才由既有 `waitEngineRun` 提交 `run.finish` 并确认落盘为 completed；auto 下若仍停在 `awaiting-merge`，CLI 输出“尚未自动合并发布/未满足自动发布条件/查看未发布包状态”，不误导用户找 manual 合并卡。
- **Engine 调度修复（安全）**：同包 `AutoReview` 写者完成使 `CodeVersion++`（自动 rework 或 initial/resume 新 HEAD）后，在派发新轮前对同包 `ReviewRound < CodeVersion` 且 **StepQueued** 的旧轮 review steps 执行 queued-cancel：`StepCancelled/WriteNone/CancelRequested=true`、StartedAt 零值、无会话/无产物/无写域墓碑，并在 reason + system feed（`feed-system-step-cancelled-<id>`）说明旧轮被新候选取代、未启动。**不**取消/改写 running/已完成的旧轮步骤；其迟到结果仍由 `submitAutoShardReview` 轮次不匹配 fail-closed（既有安全测试继续通过）。目的：reviewAll 多 reviewer 首轮某 shard blocker 触发 rework 时，另一旧 shard 仍在队列；若它在新轮派发后启动会审阅新 HEAD 却带旧 Round，完成时把当前轮误判 needs-human（E2E20 真实复现）。旧轮 queued-cancel 为从未启动步骤，不产生副作用/墓碑。
- **验证**：CLI 单测（默认 manual/auto 透传/非法值 exit2/auto awaiting 文案）与 `cmd/coagents-cli` 全套 PASS 5.033s；Backend 新测 PASS 1.60s；`RunEngineTurn` 真实 Engine/git+fake Agent auto 合并 finish 测首跑 14.04s、修复后 17.97s；P7 引擎套件（PlanDispatch+AutoReview）PASS 464.408s；旧 `c20b475` CLI `-work auto` 为 flag undefined exit2、测试 patch 编译缺字段、更新后的 reviewAll 测在旧引擎 FAIL 44.56s（旧轮 sh2 Done 而非 cancelled）。真实 E2E20 修复前失败现场与 E2E21 修复后成功（7 步：自然首轮 r1 blocker→自动 rework→v1 旧 r2 shard cancelled→v2 双片 pass→自动 merge `d2afddf4…`→completed/finished，`cli-finish-ws-1-run-1`）见 HANDOFF §15.33 / m3 Round39。全量 workbench attempt2 PASS 725.450s（attempt1 仅临时路径环境失败、隔离 `-count=3` PASS；引擎修复后复跑）。全量 engine PASS 2019.207s（exit0，`engine-full-r39.log`）。
- **残余**：`-work auto` 仅 CLI 初始新建会话 opt-in，桌面 UI/`new-session` 未暴露（Round52 起 M3 草稿已暴露 manual/auto 与 `set-work-merge`，见 §65；新草稿默认 manual 不继承 auto）；`main=auto`（mission→主分支）、自动 analyst 终验未做；`run.finish` 仍显式由等待循环提交（Round54 起 M3 另有显式“完成本次运行”按钮→`finish-run`，不自动 finish，见 §67）；legacy 无 ReviewShards 不自动合并。真实 E2E21 当时限同一 DSH 驱动两成员/单包/只读审阅；Round40 E2E23 已补真实模型两包×两 reviewer（reviewAll+auto，见 §53）；多厂商 reviewer、真实模型跨包轮转（默认 `reviewAll=false`）/真实窗口多 reviewer 未验证；P7f 其余（Option B、逐包自定义、重派/重启重放、reviewMeta 防伪）未做；ReviewMembers 多值已由 Round41 补上（见 §54）；m1/m3 真窗含阻塞、跨端、全仓/tag-vet/-race 等仍待，Goal active。详见 HANDOFF §15.33。

## 53. Round 40 真实验证记录（E2E23：两包 depends 链 × reviewAll 双 reviewer × `-work auto`）

- **结果**：用干净 HEAD `4616370` 重建 CLI（sha256 `E564309B…`，`vcs.modified=false`）真实运行 E2E23（`real-e2e23-20261228-0846`，证据 `m3-e2e23`）：fresh clone 基 `a70d9d0`，工作区 `reviewer.r1/r2` 两 read-only 成员（同 DSH 实例、独立 session `session-456f3e03…`/`session-b7cb52b4…`），prompt 要求 `reviewAll:true` 两包依赖链 `WP-1(AC-1..6,owns slug.go/slug_test.go,depends=[])→WP-2(AC-7,AC-8,owns slug_extra.go/slug_extra_test.go,depends=[WP-1])`。运行 `08:46:32→09:06:10`（约 19m38s），exit0：`outcome=completed state=finished steps=7`。7 步全部 done/written：analyst、WP1 coder（`85004e88…`）、WP1 r1/r2 两 review、WP2 coder（`fb12bf0a…`）、WP2 r1/r2 两 review；feed 9 条（seq3 plan-dispatched 两包四片；seq5/6 WP1 approved/auto-merge；seq8/9 WP2 approved/auto-merge），无 needs-human、无 rework。
- **审阅/Git**：WP1 `ReviewShards` 两片 `WP-1-sh1→r1`/`WP-1-sh2→r2`，RequiredAC 均 AC-1..6；WP2 两片 `WP-2-sh1→r1`/`WP-2-sh2→r2`，RequiredAC 均 AC-7,AC-8；四真实 review 均 `pass/issues=[]` 且覆盖对应 AC（r1/r2 对两包同 AC 全量冗余）。两包最终 `published/ReviewPassed/AutoReview/ReworkRounds=0/CodeVersion=1`，`ApprovedSHA==ReviewCandidateSHA`=`85004e88…`/`fb12bf0a…`，`MergeCommit`=`6d6381d3…`/`70e63dc7…`，Pending/Digest 空，`ReviewMember=reviewer.r2`（既有单值末片）。`master a70d9d0` 未动；missionRef `refs/heads/coagents/ws-1-run-1/mission`，HEAD=`70e63dc7…`；WP1 cand parent `a70d9d0`，WP2 cand parent `85004e88`（同 coder worktree），WP1 merge parents `[a70d9d0,85004e88]`，WP2 merge parents `[6d6381d3,fb12bf0a]`，WP1 merge 为 mission 祖先、候选均为各自 merge 祖先；repo clean。State SHA `BF6F2DF4…`，events321/feed9；ledger `cli-finish-ws-1-run-1`。mission 树含 README/go.mod/slug.go/slug_test.go/slug_extra.go/slug_extra_test.go，mission-wt `go test ./...` PASS 0.545s（`mission-go-test.log`）。
- **E2E22 环境失败（非产品缺陷）**：`m3-e2e22`/`real-e2e22-20261228-0841` 同一 clean CLI：attempt1 `open-workspace` 偶发非 Git（fresh clone 事后 git 多次正常，无 session/run）；attempt2 首步 DSH Probe 约 21s 超时型 broken（`needs-human steps=1`），随后只读 `probe` 约 6s 返回 available，E2E23 同二进制成功；保留日志/状态。
- **残余**：关闭“真实多包×多 reviewer / 多包自动合并 finish”残余（同 DSH 驱动、两包依赖链、`reviewAll=true` 每包两 reviewer；两包首轮直接 pass）。未验证默认 `reviewAll=false` 真实跨包 reviewer 轮转、多厂商 reviewer、真实窗口多 reviewer；P7f 其余（Option B、逐包自定义、重派/重启重放、reviewMeta 防伪）未做；ReviewMembers 多值已由 Round41 补上（见 §54）；`-work auto` 仍仅 CLI opt-in、桌面/new-session 未暴露（Round52 起 M3 草稿已暴露 manual/auto 与 `set-work-merge`，见 §65）、`main=auto`/自动 analyst 终验待；m1/m3 跨端等仍待，Goal active。本轮无生产/测试代码改动，Round39 全量回归证据仍适用。详见 HANDOFF §15.34。

## 54. Round 41：`ReviewMembers` 多值契约（批准候选的全部审阅成员）

- **状态/契约**：`PackageState.ReviewMembers []agent.MemberID json:"reviewMembers,omitempty"` 是**当前已批准候选（GateApproved）**的全部审阅成员列表，顺序跟随 `ReviewShards` 槽位（Gate `Decision.Fragments` 顺序），按成员去重、跳过空成员。既有单值 `PackageState.ReviewMember` 语义保持不变（GateApproved 仍写最后提交 shard 的 reviewer，供 legacy/回退）；`ReviewMembers` 与它并行，不是替代。非 GateApproved（GateBlocked/Incomplete/NeedHuman、legacy `applyReview`、人工复核/人工打回路径）不写入新列表；旧快照/legacy 无该字段（omitempty）。
- **写入/清除**：`orderedReviewMembers(fragments)` 纯映射；GateApproved 在既有全部收齐/只读成员/候选绑定/证据验证通过后写入；旧 `ApprovedSHA` 被新候选清除时同时清列表；`invalidateReviewCandidateForNewHead`（自动 rework 真实产出新 HEAD 后）与 `invalidateReviewCandidateForManualRework`（人工打回派发续改）清列表；`ReviewMember` 单值仍按原路径保留/更新。`ReviewMembers` 只作派生记录，不参与准入门禁/自动合并/人工放行校验，未改变任何 gate/merge 安全条件。
- **投影/UI**：`ReviewCardData.ReviewMembers []string` 由 `PackageState.ReviewMembers` 转换，`Card.MemberID`/`ReviewCardData.ReviewMember` 仍单值；Workbench `reviewCardViewFromEngine` 用 `cloneCardStrings` 深拷贝（保 nil/空）；`ui.ReviewCardView.ReviewMembers` 经 `cloneReviewCardView` 深拷贝；`m3ReviewCardLines` 列表非空时显示 `审阅成员：r1、r2`，否则回退单值 `审阅成员：<ReviewMember>`（legacy 不变）。
- **验证**：新 engine 纯映射/清除/JSON 契约测试 3 个 + 更新多片通过/多片 rework 二轮/单片 GateApproved/卡片 clone、workbench full card 映射+深拷贝+空切片、UI clone/渲染/legacy fallback 测试；目标 engine PASS 52.354s、workbench 卡片测试 PASS 2.727s、UI 新测 PASS 2.577s；全量 UI PASS 71.396s（132 pass/0 fail）；全量 CLI PASS 16.585s；P7 套件 PASS 858.122s（40 pass/0 fail）。旧 `9d489cc` 仅测试 patch 在 engine/UI/workbench 均因新字段缺失编译失败。vet/build/gofmt/diff-check 通过。全量 engine PASS 2975.023s（378 pass/0 fail/0 skip）、全量 workbench PASS 1031.890s（115 pass/0 fail/0 skip）。提交前独立审核通过（0C/0I，2 Minor，见 HANDOFF §15.35）；task-97 短复核通过（0C/0I）：补强 `auto_merge_test.go` 脏 worktree 重启测试，新候选仅收首片时断言旧 `ApprovedSHA/ReviewMembers` 清空、二轮通过后重建（`TestAutoMergeRecoversNewCandidateAfterFailedMerge` PASS 78.27s）；低负载复跑两 reviewAll PASS 114.153s（64.70s/48.50s，`p7-reviewall-lowload.log`）。补强仅改测试断言+文档，生产行为未变（`publication.go` 仅补 invalidation 注释，无逻辑变化）；全量 engine/P7 日志早于该测试断言补强。
- **残余**：不包含 Option B AC 分区、逐包自定义 reviewer、shard 重派/重启重放、reviewMeta 防伪；`ReviewMembers` 仅批准候选派生记录（失败/legacy/manual 不推断），不改变 `ReviewMember` 单值语义；真实 E2E19/21/23 归档早于字段，未为纯增量契约重跑真实模型 E2E；真实跨包 reviewer 轮转（默认 `reviewAll=false`）、多厂商/真窗未验；`-work auto` 仍仅 CLI opt-in、桌面/new-session 未暴露（Round52 起 M3 草稿已暴露 manual/auto 与 `set-work-merge`，见 §65）、`main=auto`/自动 analyst 终验待；m1/m3 BLOCKED、跨端/全仓/tag-vet/-race 等待；Goal active。详见 HANDOFF §15.35。

---

## 55. Round 42：默认 M3 类 DSH 导航壳（左工作区/会话栏 + 右聊天；按工作区新建会话）

- **范围/起点**：默认 `coagents`（M3）此前单列、横向会话条、`M3View` 无工作区列表，新建会话只能沿用当前/首个目录；用户最新要求为左工作区、右聊天，在工作区下开会话并继续支持未启动前改角色/agent、自定义角色、查看本机 CLI。本轮只做导航壳切片，**不**改 Engine/workbench/roles 的校验/冻结/角色状态机。
- **视图契约**：`M3View.WorkspaceGroups []WorkspaceGroupView` 是只读派生：`{Path, Name, Active, Sessions}`。`m3BuildWorkspaceGroups(workspaces, sessions, activeDir)` 按 M1 `Workspaces` 顺序建组（空组也保留）；会话按 `Dir` 归组并保投影顺序；未登记在 Workspaces 的会话目录按首次出现追加；空 Dir 会话归入“未关联工作区”；`Active` 标记当前活动会话所在工作区。`Name` 取目录 basename（根/无 basename 回退完整路径）。任何会话不因目录未登记而在侧栏消失；返回分组持有会话值副本。
- **命令/动作**：`Controller.NewSessionInWorkspace(dir)` 向 M1Engine 发送 `new-session` 且 `Workspace` 显式为该目录（空目录在 UI 边界返回 `ErrNoSession`，不发送命令）；成功清本地选择。原 `NewSession()` 解析当前/首个目录后复用同一路径。`M3Controller.NewSessionInWorkspace` 成功后复位会话级聊天/详情/runID 展示；失败保留当前会话并显示真实错误（包括保留非空旧聊天/详情/run 绑定/草稿）。`M3Actions.NewSessionInWorkspace` 由 `defaultM3Actions` 接线；侧栏每个工作区的“新建会话”调用它，已有会话按钮仍只调 `SelectSession`（纯本地导航、不 Submit）。目录合法性：Engine 后端既有 `validateWorkspaceDir` 校验显式目录；默认 LocalEngine 的 `new-session` 对显式目录不做再次存在/Git 校验（既有行为，正常分组来自已校验的 `OpenWorkspace`；失效 orphan 目录在 local 后端仍可能建草稿，统一错误语义另开后续）。
- **布局**：`renderM3Root` 外层为 Row：左侧 260px 固定宽 `renderM3WorkspaceSidebar`（“工作区”标题、Git 路径输入+打开工作区、可滚动工作区卡；Round53 起另有原生“选择文件夹…”选中自动打开，见 §66）；右侧保留原聊天 Column 及“顶部/中部 Grow(1) ScrollView + 固定底部发送面板”，只把原顶栏路径/全局新建会话与横向会话条迁入左栏，右侧增加“当前工作区”摘要。原 `renderM3Root(M3View{}, ...)` 空页、1584×1067 footer 贴底与合并确认可达的既有回归保持通过；另在 1024×768 验证侧栏、新建会话和发送按钮在窗口内。
- **测试/验证**：新 `internal/ui/m3_workspace_sidebar_test.go`（314 行，5 新测）覆盖分组/孤儿/副本隔离、显式 Workspace 命令与 stale selected/失败保留非空旧聊天/详情/草稿/空目录、1584×1067 MyGo Tester 渲染+点击新建并刷新分组+点击已有会话仅本地切换、1024×768 可达性；最终定向（5 新+2 既有 root）PASS 1.035s，`internal/ui` 全量 PASS 23.207s（137 pass/0 fail），`cmd/coagents` PASS 1.486s（7 顶层），全包 `go test ./... -run '^$'` 编译 PASS，vet/build/gofmt/diff-check 通过（日志在 `round42-sidebar\`）。旧 `9143066` 仅测试 patch（15247B）编译失败（缺新 helper/字段/动作），基线非恒真；baseline worktree 已清理。未跑真实桌面 CUA；`m3.real-window` 等产品门仍阻塞。
- **审核/补强**：task-98 首次独立只读审核通过（0C/0I，3 Minor）；3 Minor 均已处理：证据日志补齐（vet/build/定向日志在 `round42-sidebar\`）、文档限定 LocalEngine 既有校验口径、新增失败保留非空旧状态/旧选择/已有会话只本地切换断言；补强仅测试+文档，生产行为未变。提交前短复核 task-99 通过（0C/0I，无新阻塞；审核员独立复跑最终 7 测 PASS 0.396s，确认断言/文档/日志对齐）。见 HANDOFF §15.36。
- **残余/后续**：本轮只完成导航壳。用户其余要求按后续切片做：①默认 M3 只读“本机 Agent CLI”总览（Round43 已补上，见 §56）；②自定义角色创建（仅 engine 后端）已由 Round45 补上（见 §58），编辑/删除已由 Round46 补上（见 §59）；local 后端成员可编辑性仍待；③会话未启动前默认 agent/实例选择与冻结/预检同源接线（Round44 已补上，见 §57）。已有角色团队成员编辑（engine 后端的三个内置角色）保持既有语义；真实模型 E2E、多厂商 reviewer、真实窗口、CLI-only auto/桌面等残余不变（Round52 起 M3 草稿已暴露合并模式 manual/auto 与 `set-work-merge`，见 §65）。详见 HANDOFF §15.36。

---

## 56. Round 43：默认 M3 全局只读“本机 Agent CLI”总览

- **目标/范围**：默认 M3 此前只在角色成员编辑器下拉显示 available 实例，看不到全局已登记 CLI/不可用实例；本轮新增全局只读总览卡，直接消费现有发现投影，不新增发现/探测/刷新能力，不改 engine/workbench/roles。
- **视图契约**：`M3View` 新增 `DiscoveryScanning/DiscoverySkipped/DiscoveryStatus/DiscoveryError`（值拷贝自 `p.Discovery`，零值安全）；既有 `DiscoveryInstances` 深拷贝保留。总览卡（`renderM3CLIInventory`）显示已登记 N/可用 M（仅 `agent.AgentAvailable` 计可用）、发现状态（扫描中/跳过/状态原文/错误/无记录）、全部实例（Label→ID→“未命名实例”、实例 ID/厂商/驱动、版本/路径空“未提供”、中文状态标签与语义色、不可用原因；可用实例的 StatusReason 仅作说明）；0 实例空态明确当前投影口径、不伪造实例/可用性。无按钮/无动作/无新命令、不发 Submit、不触发探测/写缓存。
- **位置/取舍**：卡片接入右侧滚动区末段（群聊/卡片区之后、固定 footer 之前）。初版放规则选择器后/角色团队前时，空态卡约 150px 会把首屏边缘的合并确认按钮推到固定 footer 下，导致既有 `TestM3RootMergeConfirmReachableInRealWindowSize` 滚动前首击失败（中间日志 `02-existing-root-intermediate-failed.log`）；为保留既有首击/合并可达行为，改放末段。**空聊天/空卡片时总览卡标题在 1584×1067 首屏可见，但完整 4 实例清单初始在首屏滚动区下方，需在右侧向下滚动才全部可见**（补强诊断时实测未滚动最后实例原因行 Y≈1132>1067；最终测试断言该行初始位于标题下方、滚动后进入视口且不越过 footer）；长聊天/卡片流同样需滚到末段查看（已知可发现性取舍，后续可再优化常驻入口）。
- **验证**：新 `m3_cli_inventory_test.go`（307 行，4 测）覆盖 helper/汇总/回退、M3View 状态与实例透传/零值/零命令、View 实例副本隔离、异步扫描完成/实例更新后再次 View 读最新、经 rev 刷新空态→新实例、1584×1067 四状态根渲染+位置+标题首屏+滚动到末实例不越 footer+无操作入口、空态/错误态；主控最终定向 11 测 PASS 1.866s、`internal/ui` 全量 PASS 37.553s（141 pass/0 fail）、`cmd/coagents` exit0、vet/build/gofmt/diff-check 通过；旧 `324da0d` 仅测试 patch（15107B）编译失败（缺 helper，基线非恒真），baseline worktree 已清。实现方另报定向/全量/格式日志。未跑真实桌面 CUA/真实 CLI。
- **审核/补强/残余**：task-102 首次独立只读审核通过（0C/0I，2 Minor）；2 Minor 已处理：①把“首屏可见”精确为标题首屏可见/完整清单需滚动，新增滚动后最后实例行进入视口且不越 footer 的断言；②补 View 实例隔离+异步状态迁移+rev 重渲染断言；补强仅测试+文档，生产行为未变。提交前短复核 task-103 通过（0C/0I，无新阻塞；独立复跑最终 11 测 PASS 0.393s、最终树 vet/build exit0）。总览位于滚动末段，长 feed 下不一眼可见；仅展示投影、无扫描/刷新/手动入口（engine 后端启动快照，LocalEngine 异步扫描状态透传）；默认 agent/实例选择已由 Round44 补上（见 §57）、自定义角色创建（仅 engine 后端、仅创建）已由 Round45 补上（见 §58）；编辑/删除已由 Round46 补上（见 §59）；local 成员编辑仍待后续切片。详见 HANDOFF §15.37。

---

## 57. Round 44：未启动会话默认 agent/实例选择（草稿选择进入冻结绑定）

- **目标/范围**：默认 M3 此前只有 `DriverID` 标签、无实例下拉；草稿 `set-driver`/`set-model` 在模板默认成员显式 AgentID 时会被静默忽略。本轮在未启动草稿上提供默认 agent（实例）选择，并让显式实例/模型只覆盖本会话默认角色首个启用成员，经 `ResolveBindings` 同源校验进入 FrozenRules/Bindings/快照；不改角色模板、其它显式成员、旧冻结会话或 engine。自定义角色创建（仅 engine 后端）已由 Round45 补上（见 §58）；编辑/删除已由 Round46 补上（见 §59）。
- **启动覆盖契约**：仅在 `boot != nil` 且草稿显式 `DriverID` 或 `Model` 时，`applyExplicitDefaultSelection` 复制并覆盖默认角色首个启用成员的 `FrozenRole` 副本：显式实例覆盖模板 AgentID；显式模型作为所选/默认实例的 pick；仅显式实例时清旧模板 pick 为 follow 所选实例；均空时旧路径逐字不变。`buildStartPayload` 在冻结角色后、构建绑定/ResolveBindings 前应用；成功后 `syncResolvedDefaultSelection` 回写解析后的 AgentID/Model，使 FrozenRules/JSON/持久化/冻结快照/Bindings 同源。ResolveBindings 校验（实例存在/available/证书/模型能力/sandbox）失败在调用 Engine 前，零落盘/草稿保留；续聊沿用冻结绑定。模板显式 AgentID 的其它成员不变；模板 AgentID 为空的成员仍按既有 ResolveBindings 规则继承默认实例。`preflightRoleTemplate` 仍空 override 原语义；`boot==nil` legacy P2 不启用覆盖。
- **UI 契约**：`SessionProjection/SessionView/M3View.DefaultInstanceID`：草稿=显式实例、冻结=默认成员 Bindings.AgentID、旧归档回退 DriverID。M3“会话规则与选择器”卡新增“默认 agent（实例）”下拉：首项“跟随默认（默认角色首成员）”+仅 available 实例；当前显式不可用/未登记保留带真实状态/原因的当前值项；冻结只读；**无活动草稿/会话时禁用并显示提示**；无 available 显示真实原因；文案说明仅本会话默认角色首成员、不改模板/旧会话。`M3Actions.SelectDriver` 默认接 `M3Controller.SelectDefaultDriver`：仅草稿 `set-driver`；**无活动草稿/会话先返回 `ErrNoSession`，不发命令、不写 M1 `drafts[""]` 幽灵选择**；当前模型不能被目标实例承载时先 `set-model ""` 再 `set-driver`，清模型失败不切换，驱动失败回滚旧模型并报合并错误。LocalEngine 既有 set-default-role/set-model/set-driver 未同步 Projection.Sessions 的缺口已修（`writeSessionToListLocked`），`createSessionLocked` 同时将显式 driverID 写入 `DefaultInstanceID`。选择器保持单行布局（换行会破坏既有 1584×1067 合并确认首击）；1584×1067 与 1024×768 Tester 已验证，极窄窗口未专门验证。
- **验证**：新 UI `m3_default_agent_test.go`（365 行，5 顶层多子测）覆盖选项/当前不可用/无可用原因、控制器切实例与模型清理/回滚/失败/冻结拒绝/跨会话隔离/无活动会话拒绝、1024×768 Tester 点选刷新、LocalEngine 草稿投影刷新与程序化显式 DriverID 新草稿 DefaultInstanceID；新 workbench `p44_default_agent_test.go`（605 行，7 顶层/子测）覆盖模板显式 AgentID=A 被本会话显式 B 覆盖且仅默认成员、其它显式成员/模板字节/旧冻结不变、FrozenRules/Bindings/持久化/快照同源、实例+模型/仅实例清旧 pick/仅模型、无选择旧继承、**空 AgentID 其它成员按既有继承跟随显式 B、内置型空默认成员+仅显式模型 m-b**、unknown/pending/不支持模型 Engine 前拒绝零落盘/草稿保留、M3Controller→Backend 真链路。实现方：UI 定向+root PASS 0.369s、UI 全量 PASS 18.274s、P44 PASS 28.139s、相关回归（P2/P3/P7Role/Projection）PASS 216.094s、cmd/coagents PASS 0.964s、vet/build/gofmt/diffcheck PASS；主控核心树全量 UI PASS 27.741s（145 pass/0 fail）、全量 workbench PASS 758.031s（120 pass/0 fail/0 skip）；补强后最终树定向 UI PASS 2.993s、P44 PASS 53.599s、全量 UI PASS 90.837s（146 pass/0 fail），vet/build/cmd exit0；全量 workbench 最终树完整重跑 PASS **122 pass/0 fail/0 skip/1894.289s**（`lead-workbench-full-final2.log`；首轮重跑 121 pass/1 fail—`TestRunEngineTurnAutoMergeFinishesRun` fixture 临时目录报“非 Git 工作区”环境失败，隔离重跑 PASS 88.07s，`lead-rerun-automerge-finishes.log`）。基线 `d23f6c1`+最终 tests patch（39854B）在 UI/workbench 均编译失败（缺 helper/字段/方法），非恒真。
- **审核/补强/残余**：task-105 首次独立只读审核通过（0C/0I，3 Minor）；3 Minor 均已处理：①无活动草稿/会话返回 ErrNoSession+根视图禁用/提示+测试与文档修正；②LocalEngine createSessionLocked 补 DefaultInstanceID+测试；③新增空 AgentID 成员继承显式默认实例与空默认成员+仅模型两测；旧归档回退/双重回滚失败未专门补测（审计判代码正确，留后续可选覆盖）。补强中 workbench 生产文件未变、UI 边界健全；最终全量 UI/P44 已过、全量 workbench 最终树完整重跑 PASS 122/0/0/1894.289s；task-106 短复核通过（0C/0I，2 Minor 文档/测试精度；其 m3 Round44/计数已修）。残余：只覆盖默认角色首成员（不选角色内其他成员）；`boot==nil` legacy P2 不启用覆盖；极窄窗口未验证；`DefaultInstanceID` 不写入旧归档（旧归档回退 DriverID）；**自定义角色创建已由 Round45 补上（仅 engine 后端、仅创建，见 §58）；编辑/删除已由 Round46 补上（见 §59）；内置 Prompt 编辑与启用/停用已由 Round47 补上（见 §60）；内置 sandbox 修改、approval 编辑与 local 成员编辑仍待后续；自定义角色 schema/owns 高级编辑已由 Round49 补上（见 §62）**。详见 HANDOFF §15.38。

## 58. Round 45：engine 后端新建自定义角色（create-only 表单 + `save-role-template`，local 只读）

- **目标/范围**：用户要求“设置角色，每个角色下面可以选多个本机已经存在的 CLI 智能体”。此前 engine 后端只能编辑内置三角色成员，无法新建自定义角色；默认 local 后端角色目录只读。本轮新增 engine 后端 M3 自定义角色**创建**（ID/名称/Prompt/Sandbox/user|workspace/多个本机可用实例+模型成员），创建后进入角色列表与默认角色选项并可启动会话；默认 local 不显示假入口且真实说明只读。编辑/删除已有自定义角色、编辑内置 prompt/sandbox 不在本切片（Round46 已补编辑/删除，见 §59；Round47 已补内置 Prompt 编辑与启用/停用，见 §60；内置 prompt/sandbox 中 sandbox 未开放修改）；`internal/roles`/engine 生产代码未改。
- **命令契约（`save-role-template`，create-only）**：`Fields` 只允许 `role, workspace, scope, name, prompt, sandbox, members`（members JSON 同 `set-role-members`），任何未知键先拒绝。ID 须 `^[a-z][a-z0-9_-]{0,31}$`，禁内置 analyst/coder/reviewer；按大小写不敏感检查 `roles.LoadAll` 与磁盘 user/workspace 目录，禁止任一层同 ID/跨层遮蔽；user 作用域另通过 `knownWorkspaceDirs()` 检查所有已知工作区（`b.workspaces`、本地草稿 Dir、Engine 恢复会话 Dir；清理/去重/排序）的 workspace 角色，避免用户级遮蔽任一工作区角色；`roleWorkspaceOpen` 复用同口径（先取投影再短暂锁 `b.mu`）；direct API 省略 `workspace` 也覆盖。scope 仅 user|workspace；workspace 需已打开（`checkedRoleWorkspace`）、user 需 globalDir。name trim 非空有效 UTF-8 ≤200 runes；prompt 保留原文非空有效 UTF-8 ≤64KiB；sandbox 仅 read-only|workspace-write；members ≥1/≤32、localId 规则/CI 去重、available 实例、模型 Caps/目录校验全部复用 `parseRoleMembers`/`validateRoleMembersForSave`。新模板默认 `approval=never`、`schema=none`、`owns=[]`、`disabled=false`（Round50 起创建时 schema/owns 可选填，缺省同此，见 §63）。
- **保存顺序与失效**：`roles.LoadAll` → 冲突/成员校验 → 附加模板到现有模板组 → `preflightRoleTemplate`（同源 boot/ResolveBindings）→ `roles.SaveOverride`/`SaveWorkspaceOverride`（原子写+roundtrip）→ `invalidateRoleCatalog`。失败发生在写入/Engine 前：零文件改动、不调 Engine/runner、不污染既有模板/缓存/投影；成功 Source=user|workspace、Modified=true，下一次 Projection 即可见并进入 RoleOptions。`Backend.Submit` 接命令；`Backend.Projection.RoleCatalogEditable=true`，LocalEngine 零值 false；能力字段沿 `ui.Projection→M1 View→M3View` 透传。`internal/workbench/roles_config.go`、`backend.go` 为后端实现。
- **UI 契约**：M3 角色团队卡 engine 显示“新建自定义角色”，local 不显示入口并说明“当前后端只读（LocalEngine）…仅 engine 后端支持”（Round56 起 M3 顶部另有本地只读全局引导与 engine 启动命令/复制，见 §69）。**角色团队卡位于群聊/卡片/详情区之后、本机 Agent CLI 总览之前**（原在规则选择器之后）：完整角色团队（3 模板+新建入口+编辑/恢复）会将 1584×1067 的“确认合并（需确认）”推到固定 footer 下，新 Tester 测试复现此布局回归后调整位置，以保当前会话/卡片首击可达；代价是长聊天/1024×768 下角色团队与新建入口在首屏下方，需滚动到聊天区之后才能看到/创建。`RoleEditView`/`roleEditDraft` 增 `Prompt`、`Create`；`OpenNewRoleEditor` 仅在可编辑后端建立 create 草稿（无命令；默认 user/read-only/1 成员行、首个 available 实例）；`SetRoleDraftField` 支持 `role|roleID,name,prompt,sandbox`，成员/范围复用既有编辑动作；create 禁删最后一行；`SaveRoleDraft` create 只发 `save-role-template`，成功清草稿待投影刷新，失败保留草稿+Notice，取消/切会话清空；内置编辑旧行为不变。表单含 ID、名称、Prompt、Sandbox、保存范围 user/workspace、成员行（localId、可用实例下拉、模型、添加/移除）；保存按钮“创建角色”。创建出的自定义角色只读展示，无编辑/删除入口（Round46 已补“编辑角色/删除角色”，见 §59）。新建 read-only 自定义角色可作默认角色经 fake runner 真实启动；workspace-write 作默认仍被既有门拒绝。
- **验证**：最终代码/测试 12 files +1965/-105。新 UI `m3_role_create_test.go`（555 行，6 顶层）覆盖草稿生命周期/字段/成员/范围、失败保留与取消/切会话清空、local 无入口+报错零命令、1584×1067 Tester 滚动点选创建并刷新、完整 `p7UIProjection(true)` 3 模板+新建+编辑/恢复+合并卡在 1584×1067 下不滚动首击合并确认并恰发一次 `package.merge`/footer 贴底、1024×768 滚动打开 create 表单并输入；改 `m3_role_team_test.go` 仅补 capability 夹具字段。新 workbench `p45_custom_role_test.go`（444 行，3 顶层）覆盖 user/workspace 落盘与重启、user 跨工作区可见/workspace 不泄漏、多成员多模型/三引号换行 prompt/中文名称/只读与可写 sandbox、M3 创建只读自定义作默认 fake runner 真启动、workspace-write 默认被拒；`p45_custom_role_invalid_test.go`（325 行，3 顶层/36 非法子测）逐项拒绝并验证零副作用、未打开工作区/globalDir、已有/跨层/跨工作区冲突，含 invalid UTF-8 name/prompt；`p45_fix_conflict_test.go`（154 行，1 顶层/2 子测）覆盖仅由 Engine 恢复会话或本地草稿知道 ws2（不在 `WithWorkspaces`）且已有 workspace 同名角色的拒绝/零写入/原字节不变，含 direct API 省略 workspace。实现方最终：P45 PASS 281.536s（`fix-workbench-p45.log`，7 顶层）、P7Role 短回归 PASS 233.588s（`fix-workbench-p7role.log`）、全量 UI PASS 121.332s/152 顶层/299 子测/0 fail（`fix-internal-ui-full.log`）、定向 UI 20 顶层 PASS 5.047s、vet/build/gofmt/diffcheck/compile exit0（`fix-*.log`）；主控最终 vet/build/gofmt/diffcheck exit0、定向 UI 8 顶层 PASS 3.301s、cmd/coagents PASS 1.931s（`lead-*-final.log`）；首轮修复前日志保留（P45 186.260s、P7Role 103.965s、UI 150 pass/0 fail/97.465s）。环境超时（非断言失败）：相关大回归 10m 超时于既有 P2CancelQueued...、P44 回归 4m 超时于 P44NoExplicit...，栈均在 `store.atomicWriteFile→os.Rename/MoveFileEx`；P45/P7Role 短回归最终已过。主控全量 workbench `lead-workbench-full.log` 在发现 I-1 后主动终止于 **74 top PASS/0 FAIL**（修复前，非终态）；最终树全量 workbench 首轮 `lead-workbench-full-final.log` 127 pass/2 fail/0 skip/2607.604s/exit1：两失败均为既有测试慢环境等待超时（`TestBackendM3StepDetailPromptSealedAndControllerCopy` 29.03s 等 step done 超时；`TestBackendP7IndependentMembersMergeBothThroughM3/WP-1_then_WP-2` 81.43s 等 auto-review pending 超时），非 Round45 路径；两测试隔离复跑均 PASS（3.47s、107.41s，顶层合计 111.198s，`lead-rerun-flakes.log`）。第二轮 `lead-workbench-full-final2.log` 仍 127 pass/2 fail/0 skip/2544.304s/exit1：`TestRunEngineTurnContextEndedBeforeFinishDoesNotFinish`（6.84s，期望 wrapped context.Canceled 实得 nil；隔离 PASS 8.45s/59.07s）与 `TestRunEngineTurnAwaitingMergeMultiPackageDependsChain`（79.18s，30s context deadline；隔离 36.35s/48.90s 仍超时，高优先级单测二进制 PASS 28.55s）。第三次高优先级完整二进制 `lead-workbench-full-final3.log` 早期 `TestBackendM3ControllerReadsPersistedDetail`（159.07s 等 step done 超时，前两轮 PASS）出现后主动停止（部分 25 pass/1 fail，非终态）。三轮共见 5 个不同既有测试时序/等待型失败（4 个等待/deadline 超时：p1b step done、P7Independent auto-review pending、depends 30s deadline、persisted-detail step done；1 个 context 取消时序断言不匹配：期望 wrapped context.Canceled 实得 nil），均非 Round45 路径且各有别处 PASS 证据。主控现场 Get-Counter 曾观察 16 逻辑核约 99% 负载（Taskmgr/杀软等；`lead-env-load-observation.log` 为测试后采样，仅作环境观察，未证明为唯一根因）。**未取得最终树单次全量全绿**，未改代码规避/未掩盖日志；Round45 专属 P45 7/P7Role 3/UI 152 顶层全 PASS。基线 `29ad7b9`+`p45-tests-only.patch`（64892B，4 新测试+capability 夹具）→ UI/workbench 均编译失败（缺 RoleCatalogEditable/OpenNewRoleEditor/Create/Prompt），非恒真。
- **审核/修复/残余**：task-109 首次独立只读审核不通过（0C/1I/2M，独立复跑新 UI 4 测 PASS 3.105s）。I-1 属实并修复：user scope 原只查 `ws`+`b.workspaces`，漏本地草稿 Dir 与 Engine 恢复会话 Dir，重启/多工作区可误建 user 角色被 workspace 覆盖静默遮蔽；`knownWorkspaceDirs()` 统一收集（清理/去重/排序）、`roleWorkspaceOpen` 复用、direct API 省略 workspace 也覆盖，新 `p45_fix_conflict_test.go` 两子测通过。Minor1 属实并修复：完整角色团队把 1584×1067 合并确认推到 footer 下；角色团队卡移至聊天/卡片区之后、CLI 总览之前，新 Tester 1584×1067 首击确认+1024×768 表单可达两测通过。Minor2 部分处理：非法矩阵补 invalid UTF-8 两子测（36）；`scope=user` 携未打开 workspace 与 Save I/O 注入失败未单独补测（静态校验/保存顺序明确，留可选覆盖）。修复后 task-111 短复核通过（0C/0I，2 Minor 证据/文档）：独立复跑两个新 Tester PASS 0.684s；确认 knownWorkspaceDirs 锁序/覆盖、恢复/草稿冲突测试与布局首击测试真实；其 roles_config mtime 晚于两份 fix 工作台日志的疑点由最终树三轮全量 workbench 覆盖（均环境超时未单次全绿，见上），pre-fix 中止日志计数已改 74。残余：Round45 仅支持创建；Round46 已补自定义角色编辑/删除（见 §59）；内置 Prompt 编辑/启用停用已由 Round47 补上（见 §60）；内置 sandbox 未开放、approval 编辑仍待；自定义 schema/owns 高级编辑已由 Round49 补上（见 §62）；默认 local 仍只读无入口（未改默认后端）；新模板高级字段固定；workspace-write 不可作默认（既有门）；**长聊天/1024×768 下角色团队/新建入口需滚动到聊天区之后，不保证首屏可见**；极窄窗口未专门验证；**最终树全量 workbench 未取得单次全绿**（3 轮尝试 127/2、127/2、早期 25/1 后停止；5 个不同既有测试时序/等待型失败：4 超时+1 context 取消时序断言，各失败测试均有别处 PASS 证据）；旧归档/双重回滚等 Round44 残余仍在。详见 HANDOFF §15.39；Goal active。

## 59. Round 46：engine 后端编辑/删除自定义角色（`update-role-template`/`delete-role-template` + M3 全字段编辑/删除确认，local 只读）

- **目标/范围**：承接 Round45 创建闭环，本轮让 engine 后端可编辑/删除已有自定义角色：自定义行提供“编辑角色/删除角色”，编辑可改名称/Prompt/Sandbox/成员，ID 与作用域不可变；删除经本地二次确认后只删目标层模板文件。内置 analyst/coder/reviewer 仍只走既有成员编辑/恢复默认；LocalEngine 仍只读无入口。本切片不做内置 prompt/sandbox 编辑、自定义 ID 改名、scope 迁移、local 后端配置（Round47 已补内置 Prompt 编辑/启用停用，见 §60；内置 sandbox/成员在模板表单修改、ID/scope 迁移与 local 仍不做）；冻结会话/旧 run 不变。
- **命令契约**：`update-role-template` 的 `Fields` 仅 `role,workspace,scope,name,prompt,sandbox,members`（未知键拒绝）；`delete-role-template` 仅 `role,workspace,scope`。role 必须自定义 ID 正则且非内置；scope 显式 user|workspace（无空=effective）；workspace 经 `checkedRoleWorkspace`、user 需 globalDir。`roles.LoadAll` 后要求生效模板存在、非内置自定义且 `Source==scope`。legacy 跨层/跨工作区遮蔽检查由 `roleIDOutsideTargetFiles`：**user 目标**扫 global + 全部 `knownWorkspaceDirs()` + 显式 ws 的同 ID 文件；**workspace 目标**只扫 global + 目标 ws（排除自身；其它工作区同名 workspace 角色互不影响，与 create `roleIDTakenByAnyLayer` 口径一致；global 保留以防 user 遮蔽/删后露出）。`sameExistingRoleFile` 处理同一文件别名。update 复用 `parseCustomRoleContentFields`+`validateRoleMembersForSave(role,base,inputs)`，`next:=base` 保留 ID/Source/Description/Approval/Schema/Owns/Disabled，仅替换 Name/Prompt/Sandbox/Members；`preflightRoleTemplate(all,next,role,ws)` 后 `SaveOverride`/`SaveWorkspaceOverride`，成功 `invalidateRoleCatalog`，失败零写入/不调 Engine/不失效。delete 校验通过后 `roles.RestoreDefault`/`RestoreWorkspaceDefault` 只删目标层文件并 invalidate；下一次 Projection 角色从 RoleTemplates/RoleOptions 消失；不触 Engine/其它层/冻结/旧 run。`save-role-template` 仍严格 create-only，仅抽取共享校验；`restore-role-default` 仍只服务内置。
- **能力/UI 契约**：`RoleTemplateSummary` 增 `Prompt`、`CustomEditable`（仅 engine 后端非内置 user/workspace 自定义角色 true；内置仍 MembersEditable；错误/LocalEngine 零值 false），沿 M1/M3 克隆透传。`RoleEditView.Custom` 标识自定义全字段编辑；`OpenRoleEditor` 对自定义 populate Name/Prompt/Sandbox/Scope/Workspace/Members（无命令），内置旧成员草稿/create 旧路径不变；`SetRoleDraftField` 对 Create/Custom 允许 name/prompt/sandbox、Custom 禁 role/roleID；`SetRoleDraftScope` Custom 拒绝；`RemoveRoleMember` Create||Custom 禁删最后一行；`SaveRoleDraft` Custom 复核最新 `CustomEditable`/Source==scope 后只发精确 7 字段 update，成功清草稿、失败保留+Notice。自定义编辑器标题“编辑自定义角色”、ID/scope 只读（底部“保存范围”仅一处不可更改文案）、按钮“保存修改”。
- **删除确认**：`RoleDeleteView{RoleID,Name,Scope,Workspace}`/`M3View.RoleDelete` 本地快照 + `M3Actions.RequestDeleteCustomRole/ConfirmDeleteCustomRole/CancelDeleteCustomRole`。Request 只设快照零命令（local/内置/不存在/错误行/来源非 user|workspace 拒绝）；确认区在目标自定义行内（行不在则顶部回退），展示角色名/ID/scope/工作区及“只删目标层模板文件、冻结会话/旧 run/其它层不受影响、新会话不再可选”，按钮“确认删除/取消”。Confirm 按最新投影复核 CustomEditable/Source/Scope/Workspace 后只发精确 3 字段 delete；成功清 pending 并关匹配草稿，失败保留+Notice；取消/Close/切会话/新建/打开工作区/reset 清；打开编辑/新建与 custom 保存成功会清 stale pending（防旧 Name 快照）。角色团队仍位于群聊/卡片之后、CLI 总览之前。
- **验证**：新 workbench `p46_custom_role_edit_test.go`（358 行，2 顶层）、`p46_custom_role_invalid_test.go`（254 行，2 顶层/update 33 非法子测）、`p46_custom_role_delete_test.go`（394 行，5 顶层/delete 18 非法子测）覆盖 user/workspace 更新删除、高级字段/Disabled 保留、重启、其它层/角色/冻结/旧 run 不变、Projection Prompt/CustomEditable/RoleOptions、Engine/Fake 零调用、删除草稿默认角色后 start fail-closed/草稿保留；`p46_fix_workspace_scope_test.go`（143 行，1 顶层）覆盖同一 Backend/Engine 已知 ws1/ws2 各自 workspace `shared` 独立 update/delete 成功且另一工作区字节/读取/投影/RoleOptions 不变、user `shared` 仍被占用拒且零全局写。P46 合计 **10 顶层/55 子测 PASS 29.097s**（`fix-workbench-p46.log`）。新 UI `m3_role_edit_delete_test.go`（662 行，6 顶层）+ `m3_role_edit_delete_tester_test.go`（307 行，3 顶层）覆盖编辑/删除生命周期、ID/scope 固定、最后成员、失败保留/重试/stale capability、pending 清理/切换/Close/local/内置拒绝、1584×1067 Tester 编辑取消删除+1024×768 可达+含自定义行合并确认首击/footer；UI 全量 **161 顶层/309 子测 PASS 49.523s**（`fix-internal-ui-full.log`）、定向 28 顶层/10 子测 PASS 8.599s（`fix-internal-ui-targeted.log`）。P45 创建回归 7 顶层/44 子测 PASS 24.855s；P7Role 3 顶层/3 子测 PASS 16.038s；fix vet/build/gofmt/diffcheck/compile exit0。基线 `0033da9`+`p46-tests-only.patch`（99155B，6 新测试）→ UI/workbench 编译失败（缺 Prompt/CustomEditable/RoleEditView.Custom 等），非恒真。主控最终：`lead-vet-final`/`lead-build-final`/`lead-gofmt-final`/`lead-diffcheck-final` exit0、`lead-ui-targeted-final` **27 顶层 PASS 3.390s**、`lead-cmd-coagents-final` PASS 3.735s；全量 workbench `lead-workbench-full-final.log` **139 顶层 PASS/0 FAIL/0 SKIP/839.817s/exit0**（Round45 既有 129 + Round46 新增 10，最终树单次全绿）。
- **审核/修复/残余**：task-114 首次独立只读审核不通过（0C/1I/3M）。I-1 属实并修复：`roleIDOutsideTargetFiles` 原对 workspace 目标也扫其它已知工作区，导致 ws1/ws2 各自合法同名 workspace 角色互相误拒；现按 scope 区分（user 全扫；workspace 只 global+目标 ws），新增双工作区独立 update/delete 真实测试通过。Minor1 已修（scope 重复显示删除）；Minor2 已修（打开编辑/新建及 custom 保存成功清 stale delete pending，新增两子测）；Minor3 部分补测（草稿默认角色删除后 fail-closed/草稿保留/零 run）；其余可选（os.SameFile 别名、OS 删除失败注入、确认行消失 fallback 渲染）未直接测，留残余。task-116 短复核通过（0C/0I，独立复跑 I-1 新测 PASS 2.219s、受影响 UI 5 顶层 PASS 1.651s）。最终文档/证据终核 task-117 **通过（0C/0I）**：实读全量 139 顶层/0 fail/0 skip/839.817s、lead final 日志、新文件行数/patch、27 个证据文件均一致，确认 docs 无过度宣称、旧指针已更新；随后仅回填本结论。残余：仅自定义角色编辑/删除；Round47 已补内置 Prompt 编辑/启用停用（见 §60）；内置 sandbox 未开放、ID 改名、scope 迁移、local 后端配置仍不做（默认 local 仍只读无入口）；legacy 同 ID 遮蔽不自动清理（拒绝+提示手工清理）；删除草稿默认角色后该 draft 启动 fail-closed（草稿保留；冻结续聊安全）；长聊天/1024×768 角色团队仍需滚动到聊天区之后；旧归档/双重回滚等 Round44 残余仍在。详见 HANDOFF §15.40；Goal active。

## 60. Round 47：engine 后端内置角色模板编辑（Name/Prompt/启用停用 + M3“编辑角色”，成员/自定义旧路径不变，local 只读）

- **目标/范围**：design §3 要求内置角色“可停用、改提示词”。本轮为 engine 后端的 analyst/coder/reviewer 增加名称、Prompt、启用/停用编辑（新 `update-builtin-role-template` + M3 独立“编辑内置角色”表单/“编辑角色”按钮）；既有“编辑成员/恢复默认”、Round45/46 自定义创建/编辑/删除、LocalEngine 只读均不变。不做内置 Sandbox/成员在该表单修改（成员继续走“编辑成员”；内置沙箱由职责固定：analyst/reviewer 只读、coder 可写）、schema/owns 高级编辑已由 Round49 补上（见 §62）；自定义角色启停已由 Round48 补上（见 §61）；approval 编辑、内置模板高级字段、ID/scope 迁移或 local 配置仍不做。
- **命令契约**：`update-builtin-role-template` 的 `Fields` 仅 `role,workspace,scope,name,prompt,enabled`（6 个），未知键（含 sandbox/members/approval/schema/owns/disabled）先拒。role 仅内置（`validateBuiltinRoleID`）；scope `normalizeRoleScope`（user|workspace|空=effective；空时按 base.Source workspace→workspace 否则 user）；workspace 经 `checkedRoleWorkspace`，user 需 globalDir；显式 user 且给定/当前 ws 有 workspace override 时沿用 `set-role-members` 的“工作区覆盖优先”拒绝（抽 `rejectUserScopeWorkspaceShadow` 共用）。name/prompt 复用 `parseRoleNamePromptFields`（与 custom 同规则：name trim 非空有效 UTF-8 ≤200 runes；prompt 原文非空有效 UTF-8 ≤64KiB）；`enabled` 精确 `"true"`/`"false"`。`next:=base` 只替换 Name、Prompt、`Disabled=(enabled=="false")`，保留 ID/Source/Sandbox/Approval/Schema/Owns/Members/Description 等。流程 LoadAll→preflightRoleTemplate（停用时也临时启用校验）→SaveOverride/SaveWorkspaceOverride→invalidate；失败零文件/缓存/Engine 副作用。成功 Projection Name/Prompt/Enabled 更新；Disabled 角色仍在 RoleTemplates（“已停用”，可编辑/恢复）但不在 RoleOptions/firstEnabledRole；允许三个全停用，既有 start/submit-input fail-closed 保留；重启持久化；restore 默认恢复启用；冻结/旧 run/Engine/Fake 不变。`Backend.Submit` 已接线；`internal/roles`/engine 未改。
- **预检默认成员兼容修正**：`preflightRoleTemplate` 默认成员从 `next.Decl.Members[0]` 拼 ID 改为取 `roles.Freeze` 结果中首个 `f.RoleID==role` 的 `f.Member`；内置默认模板无显式 `[[member]]`，由 `normalizeMembers` 生成隐式默认（旧 `len(Members)==0` 检查误拒）。显式成员经 normalizeMembers 生成的 f.Member 与原拼接等价；save/update custom、set-role-members 仍先经 `parseRoleMembers` 拒空成员；唯一可零显式成员通过预检的是内置隐式默认模板。Disabled 预检语义未变。
- **UI 契约**：`RoleEditView`/`roleEditDraft` 增 `BuiltinTemplate bool`、`Enabled bool`；四模式（Create/Custom/内置成员/BuiltinTemplate）单草稿互斥。新 `M3Actions.OpenBuiltinTemplateEditor`/`OpenBuiltinTemplateEditor(roleID)` 仅 engine 成功加载内置（Error=="" && MembersEditable && !CustomEditable）可开，local/自定义/错误/不存在拒绝 Notice 零命令；populate Name/Prompt/Enabled/Sandbox/Scope/Workspace/Members，清 roleDelete/localNotice。内置行 engine 按钮顺序“编辑角色→编辑成员→恢复默认”；LocalEngine 无按钮；自定义行不变。`SetRoleDraftField` BuiltinTemplate 仅 name/prompt/enabled（enabled 精确 true/false，拒 role/roleID/sandbox）；`SetRoleDraftScope` BuiltinTemplate 可切 user|workspace（Custom 仍固定）；成员三动作对 BuiltinTemplate 拒绝并提示用“编辑成员”；`SaveRoleDraft` BuiltinTemplate 复核能力后只发精确 6 字段 update-builtin-role-template，成功清/失败留，旧 set-role-members/create/custom 分支不变。表单标题“编辑内置角色”，ID 只读，Name/Prompt 输入，启用/停用 Select（说明不影响冻结），Sandbox 只读，不渲染成员区（提示用编辑成员），保存范围可选可切、按钮“保存修改”。角色团队位置不变（聊天/卡片后、CLI 前）。既有 P46 Tester 仅 fixture 置前以消除同名“编辑角色”首击歧义（生产顺序未动）。
- **验证**：新 workbench `p47_builtin_role_template_test.go`（478 行，5 顶层）覆盖 user reviewer、workspace coder + 空 scope effective、显式成员/高级 override 保留、停用/重启用/全停用/首启用草稿/恢复、真实冻结旧 run 不变、重启；`p47_builtin_role_invalid_test.go`（242 行，2 顶层/23 非法子测+预检/损坏/无 globalDir 失败）逐案零副作用。P47 **7 顶层/26 子测 PASS 18.684s**（`round47-workbench-p47.log`）。新 UI `m3_builtin_role_edit_test.go`（391 行，3 顶层）+ `m3_builtin_role_edit_tester_test.go`（260 行，4 顶层）覆盖四模式互斥、字段/成员拒绝/scope/stale/失败重试、1584 Tester 编辑停用重启用恢复默认、1024 可达、合并首击/footer、LocalEngine 无入口；UI 全量 **168 顶层/311 子测 PASS 39.417s**（`round47-internal-ui-full.log`），定向 7 顶层/2 子测 PASS 0.489s。P46 回归 10/55 PASS 22.191s；P45 7/44 PASS 27.036s；P7Role 短回归 3/3 PASS 12.217s（审核员另跑全组 8/38 PASS 50.341s）；vet/build/gofmt/diffcheck/compile exit0。基线 `13b4f9e`+`p47-tests-only.patch`（68556B，4 新测试+既有 P46 Tester fixture）→ UI 编译失败（缺 OpenBuiltinTemplateEditor/BuiltinTemplate/Enabled 等）、workbench 可编译但 P47 7 顶层全部 FAIL/0 PASS（命令未接线等），非恒真。主控最终：`lead-vet-final`/`lead-build-final`/`lead-gofmt-final`/`lead-diffcheck-final` exit0、`lead-ui-targeted-final` **9 顶层 PASS 1.154s**、`lead-cmd-coagents-final` PASS 1.377s；全量 workbench `lead-workbench-full-final.log` **146 顶层 PASS/0 FAIL/0 SKIP/927.930s/exit0**（Round45 既有 129 + Round46 10 + Round47 新增 7，最终树单次全绿）；终核 task-120 **通过（0C/0I）**：实读全量 146 顶层/0 FAIL/0 SKIP/927.930s/exit0、lead final 日志、baseline（UI 构建失败、workbench 7 顶层 FAIL/0 PASS 23.293s）、新测试行数/patch、21 个证据文件均一致，确认 docs 无过度宣称、旧指针已更新；随后仅回填本结论。最终计数：code/test 11 files +1809/-136；docs 3 files +45/-13；总 14 files +1854/-149。
- **审核/残余**：task-119 独立只读审核 **通过（0C/0I，3 Minor）**；独立复跑 P47 7/26 15.437s、P7Role 全组 8/38 50.341s、受影响 UI 9 顶层/2 子测 5.537s。Minor1 注释漂移已修；Minor2 文档精确：`rejectUserScopeWorkspaceShadow` 只对给定/当前 ws 检查，直接 API 显式 user scope 且不传 workspace 时仍可能写被遮蔽 user 覆盖（既有 setRoleMembers 同一边界；UI 恒传 workspace；本轮未改行为）；Minor3 可选缺口：①既有草稿默认角色被停用而其它仍启用时 start fail-closed 未直接测（代码已拒绝；现有测全停用新空默认 draft 与自动跳过停用）、②effective scope 且 workspace 省略/无 ws override 写 user 无专门 case、③预检隐式默认成员仅由 builtin 编辑成功间接验证。残余：不做内置 Sandbox/成员在模板表单修改（成员用“编辑成员”，内置沙箱固定）、自定义角色启停已由 Round48 补上（见 §61）；schema/owns 高级编辑已由 Round49 补上（见 §62）；approval 编辑、内置模板高级字段、ID/scope 迁移、local 角色配置仍不做（LocalEngine 只读无入口；Round51 起内置高级字段只读展示、仍不开放编辑，见 §64）；长聊天/1024×768 角色团队需滚动；Round46 的 os.SameFile 别名/OS 删除故障/回退渲染等残余仍在。详见 HANDOFF §15.41；Goal active。

## 61. Round 48：自定义角色启用/停用（`update-role-template` 可选 `enabled` + M3 自定义编辑启停，旧 7 字段兼容，local 只读）

- **目标/范围**：Round47 起内置角色可停用/启用，自定义角色仍只能编辑内容或删除。本轮为自定义角色增加停用/启用（补齐“允许删除或停用模板”）：自定义“编辑角色”表单加“启用状态”，`update-role-template` 增可选 `enabled`；保留 Round45/46/47 路径与 LocalEngine 只读；不做 schema/approval、自定义 ID/scope 迁移、local 配置（Round49 已补自定义 schema/owns 编辑，见 §62；approval 仍不做）。
- **命令契约**：拆分白名单：`roleTemplateCreateFields` 固定 7 个（save-role-template 仍 create-only，传 `enabled` 按未知字段拒、创建恒启用）；`roleTemplateUpdateFields` 8 个（原 7 + 可选 `enabled`）。`updateRoleTemplate` 写前读取 `enabled, hasEnabled`：键缺省 → 保持 `base.Decl.Disabled`（旧 7 字段兼容/Round46 paused 用例）；存在 → 必须精确 `"true"`/`"false"`（空/TRUE/1/yes/空格拒绝），合法时 `next.Decl.Disabled=(enabled=="false")`。其余 `next:=base` 只改 Name/Prompt/Sandbox/Members 与显式 Disabled，保留 ID/Source/Approval/Schema/Owns/Description；冲突（user 全已知工作区/workspace global+目标 ws）→成员校验→preflight→SaveOverride/SaveWorkspaceOverride→invalidate 顺序与失败零副作用不变。成功 Enabled=false 仍 CustomEditable/在 RoleTemplates（已停用，可编辑/删除），移出 RoleOptions/firstEnabledRole；停用状态可重启、可继续 update/delete、传 true 可重启用且回到 RoleOptions；冻结/旧 run/Fake/Engine 不变；全停用沿用 start fail-closed/草稿保留。`Backend.Submit` 无新 kind；`internal/roles`/engine 未改。
- **UI 契约**：`OpenRoleEditor` 自定义分支 populate `Enabled: rt.Enabled`；`SetRoleDraftField` BuiltinTemplate 旧分支不变，Custom 允许 name/prompt/sandbox/enabled（enabled 精确 true/false，非法保留原值+Notice、零命令），仍禁 role/roleID；Create 拒 enabled（恒启用，表单不显示启停）；内置成员旧拒绝不变。`SaveRoleDraft` Custom 发精确 8 字段（原 7 + enabled `strconv.FormatBool`），先复核 CustomEditable/Source==scope；Round48 时 Create 7（Round50 起 Create 为 9，见 §63）/BuiltinTemplate 6/成员 set-role-members 不变；成功清/失败留。渲染抽 `renderM3RoleEnabledControl` 共用 `sigs.enabled`：Custom 在 Sandbox 后显示“启用状态”Select 与说明（停用后新会话不再可选；冻结/旧 run 不受影响；可重新启用）；Create 不显示；BuiltinTemplate 用同 helper；Custom 的 Sandbox 选择/成员区/只读 scope 保留，BuiltinTemplate 仍 sandbox 只读/无成员。既有 UI 测试 fake 在存在 enabled 时更新 rt.Enabled，旧 7→8 字段预期同步；生产按钮/布局未改，角色团队仍在聊天/卡片后、CLI 前。
- **验证**：新 workbench `p48_custom_role_enabled_test.go`（520 行，5 顶层）覆盖 user/workspace 停用/重启用+内容同改、高级字段/只写目标层/重启/RoleOptions、无 enabled 保留 Disabled、显式 false/true、六非法值零副作用、save 拒 enabled、停用后删除冻结/旧 run 不变、停用草稿默认角色 start fail-closed/草稿保留、停用唯一启用/全停用 fail-closed；P48 **5 顶层/10 子测 PASS 9.852s**（`round48-workbench-p48.log`）。新 UI `m3_role_enabled_test.go`（214 行，2 顶层）+ `m3_role_enabled_tester_test.go`（169 行，2 顶层）覆盖控制器 lifecycle/命令序列、Create 拒并隐藏启停、1584 Tester 自定义停用/重启用；UI 全量 **172 顶层/311 子测 PASS 30.535s**（`round48-internal-ui-full.log`），定向 29 顶层/10 子测 PASS 2.027s。P47 7/26 PASS 13.309s；P46 10/55 PASS 21.082s；P45 7/44 PASS 21.190s；P7Role 3/3 PASS 8.464s；vet/build/gofmt/diffcheck/compile exit0。基线 `ab99bd0`+`p48-tests-only.patch`（53483B，3 新测试+既有 UI 测试适配）→ UI 可编译但选中 4 顶层 FAIL/0 PASS、workbench 5 顶层全部 FAIL/0 PASS（9.264s），非恒真。主控最终：`lead-vet-final`/`lead-build-final`/`lead-gofmt-final`/`lead-diffcheck-final` exit0、`lead-ui-targeted-final` **17 顶层 PASS 2.889s**、`lead-cmd-coagents-final` PASS 1.561s；全量 workbench `lead-workbench-full-final.log` **151 顶层 PASS/0 FAIL/0 SKIP/1352.607s/exit0**（Round45 既有 129 + Round46 10 + Round47 7 + Round48 新增 5，最终树单次全绿）；文档终核 task-123 **通过（0C/0I，0 Minor）**：实读全量 151 顶层/0 FAIL/0 SKIP/1352.607s/exit0、lead final 日志、baseline（UI 可编译选中 4 顶层 FAIL/0 PASS、workbench 5 顶层全部 FAIL/0 PASS 9.264s）、新文件行数/patch、22 个证据文件均一致，确认 docs 无过度宣称、旧指针已更新；随后仅回填本结论。最终计数：code/test 9 files +992/-44；docs 3 files +36/-5；总 12 files +1028/-49。
- **审核/残余**：task-122 独立只读审核 **通过（0C/0I，2 条非阻塞测试建议）**；独立复跑 P48 5/10 PASS 12.657s、P46 全组 10 顶层 PASS 15.214s、UI 合并定向 25 顶层/2 子测 PASS 1.313s。建议残余：①新增自定义启停控件仅 1584 Tester 操作，既有 1024 自定义测试仅打开/取消未操作新 Select/保存（通用滚动 helper/P48 1584 通过，未见不可达）；②失败保留/冲突失败时切换 Enabled 的可选断言未加（Save 前快照已复制 Enabled、失败不清草稿，逻辑经静态与既有失败测试覆盖）。残余：不做 approval 编辑、内置模板高级字段、自定义 ID/scope 迁移、local 配置（LocalEngine 只读无入口；Round51 起内置模板高级字段只读展示、仍不开放编辑，见 §64）；自定义 schema/owns 高级编辑已由 Round49 补上（见 §62）；新建角色恒启用、表单不显示启停；长聊天/1024×768 角色团队需滚动；Round46 的 os.SameFile 别名/OS 删除故障/回退渲染、Round47 的 M-3 缺口仍在。详见 HANDOFF §15.42；Goal active。

## 62. Round 49：自定义角色高级字段 `schema`/`owns` 编辑（`update-role-template` 可选字段 + M3 只读 `approval`，旧 7/8 字段兼容，local 只读）

- **目标/范围**：Round45–48 已支持自定义角色新建/编辑/删除/启停，但 `schema` 固定 `none`、`owns` 固定 `[]`、`approval` 固定 `never`，界面无法继续配置高级字段。本轮为**既有自定义角色**开放 `schema` 与 `owns` 编辑：`update-role-template` 增可选字段，M3 自定义“编辑角色”新增“输出 Schema”Select、“审批策略”只读展示、“产出白名单（owns）”TextArea；`approval` **不开放编辑**（`driverboot/bindings.go` 对 `Approval=="ask"` 恒拒，P3 未开放审批通道；UI 说明 ask 会被预检拒绝；后端永不改 Approval 且带 approval 字段仍按未知字段拒）。Create 仍 7 字段默认 `approval=never/schema=none/owns=[]` 且不显示/拒绝新字段（Round50 起 Create 支持可选 schema/owns 并显示高级区，缺省仍同，见 §63；approval 仍只读固定、enabled 仍不显示）；内置模板仅 name/prompt/enabled、内置成员编辑、删除/恢复/启停/local 只读不变；`internal/roles`/`internal/engine` 未改。
- **命令契约**：`roleTemplateCreateFields` 仍 7（role/workspace/scope/name/prompt/sandbox/members；save 拒 enabled/schema/owns）；`roleTemplateUpdateFields` 恰 **10**（原 8 + `schema` + `owns`）；delete 3/builtin 6 不变；`approval/description/disabled` 等仍未知字段先拒。`updateRoleTemplate` 写前解析：`schema` 键缺省→保持 `base.Decl.Schema`，存在只接受精确 `none|review|verdict|questions|plan`（空串/大小写/空格/其它拒绝）；`owns` 键缺省→保持 `base.Decl.Owns`，存在必须为单个严格 JSON 字符串数组（trim 后以 `[` 开头；逐项 RawMessage 须以 `"` 开头再解码，拒 null/对象/数字/布尔/嵌套/尾随内容/尾逗号/未闭合/非字符串；`[]` 可清空；`maxCustomRoleOwns=32`）。`next:=base` 仅存在键时替换 Schema 或深拷贝 Owns，Approval/ID/Source/Description 与缺省 Disabled 不动；成员经既有校验组装后**无条件 `roles.ValidateTemplate(next)`**（boot==nil 时 `preflightRoleTemplate` 直接 return，必须由此保证 owns 路径/点段/`.git` 仍被校验），随后 preflight→SaveOverride/SaveWorkspaceOverride→invalidate；全部失败零文件/缓存/Projection/Engine/Fake 副作用；无新 Submit kind。旧 7/8 字段缺省高级保持既有值。摘要 `RoleTemplateSummary` 新增 `Approval/Schema/Owns` 真值（`roleCatalog` 填充；workbench 缓存克隆与 `m1.go` View 克隆均深拷贝 Owns；LocalEngine 零值）。
- **UI 契约**：`RoleEditView`/`roleEditDraft` 新增 `Approval/Schema/Owns` 与原始输入 `OwnsText`。`OpenRoleEditor` Custom populate：Approval 空→never、非空原样（含 ask）、Schema 空→none、Owns 深拷贝 + OwnsText=join(Owns,"\n")。`SetRoleDraftField`：approval 一律拒绝并说明只读固定（保留原值+Notice、零命令、不 Dirty）；schema 仅精确 5 值；owns 原样存 OwnsText 并同步 `parseRoleOwnsDraftInput`（换行/ASCII 逗号 split、trim、忽略空段、空清空为 []；路径合法性由后端保存拒绝）；Create 拒 schema/owns（默认 none/空）且不显示；BuiltinTemplate 仍仅 name/prompt/enabled（拒新字段；Round51 起另只读展示高级字段，见 §64）；内置成员旧拒绝不变。`SaveRoleDraft` Custom 发精确 **10** 字段（原 8 + schema + owns JSON；nil→`[]` 非 null），Save 前快照/View 导出复制 OwnsText 与 Owns；Round49 时 Create 7（Round50 起 Create 9，见 §63）/BuiltinTemplate 6/set-role-members 不变；成功清/失败保留。渲染仅 `edit.Custom` 在 Sandbox/启用状态后调用 `renderM3RoleAdvancedFields`：输出 Schema Select（中文标签带英文值 5 项）、审批策略只读（当前值+固定/不可编辑/ask 预检拒）、2 行 owns TextArea（placeholder 可留空/默认回退/支持逗号）+留空语义说明（通常回退 `outbox/report.md`，reviewer 为 `outbox/review.json`；清空≠禁用 outbox 输出）+“只写模板、仅影响之后新建/冻结会话、不变成 analyst/coder/reviewer 工作流角色”的说明；Create/BuiltinTemplate 不显示；旧 Sandbox/成员/启停/只读 scope/保存取消与布局保留。
- **I-1 修复与 M-1/M-2 补强**：首轮审核发现初版 renderer 每帧用 `strings.Join(edit.Owns,"\n")` 覆盖 owns 信号，导致逐键输入换行/逗号在重渲染时被吞、第二项可能拼成单个错误路径。最终实现以 `OwnsText` 原始输入为权威（Open 初始化/setter 原样存/Save 快照与 View 深拷贝/renderer 以 edit.OwnsText 回填），保存才编码解析后的 Owns；新增真实逐键 Tester（逗号逐键与 `KeyEnter` 在 TextArea 实测插入真 `\n`，均经 Frame+bump 强制重渲染后验证分隔符保留、Owns 1 项→再输第二项 2 项→Save 两项 JSON 而非拼接单串）。M-1 新增新会话正向冻结测试：旧自定义只读 audit ws-1 完成后更新 schema=verdict+owns 两项+新 prompt→同 ws 新建 ws-2 启动→新会话 FrozenRules audit.lead 带新 SchemaName/Owns/Approval=never/新 prompt 且新 Fake 请求携带；旧 ws-1 与旧 Fake 请求不变。M-2 明确留空 owns 回退默认白名单文案并同步 Tester 断言。
- **验证**：新 workbench `p49_custom_role_advanced_test.go` **803 行/6 顶层/27 子测**（user/workspace 高级更新+重启/深拷贝/旧 7/8 保留/停用中改高级/清空/高级与启用同改；既有高级字段+Approval/Description 保留；23 子测非法矩阵零副作用+save 拒新字段+approval 未知拒；旧冻结会话不变；boot==nil owns 路径校验；M-1 新会话正向冻结）；新 UI `m3_role_advanced_test.go` **518 行/5 顶层** + `m3_role_advanced_tester_test.go` **407 行/5 顶层**（populate/归一/非法 setter/清空/停用中改高级/失败保留/Create/Builtin 拒绝；1584 与 1024×768 Tester 操作高级控件并保存 10 字段；I-1 逐键逗号+Enter 真换行；ask 只读展示/不发送）。P46/P48 旧 UI fake 适配（存在 schema/owns 键才更新摘要，不改 Approval；精确字段 8→10 并新增断言）；P48 Tester 重开用测试定位 helper 滚回 security 行（生产未变）；P46 invalid 的 `unknown field schema` 改 `unknown field description`（approval 仍未知）。最终树：P49 **6 顶层/27 子测 PASS 23.517s**；P48 5/10 14.369s；P47 7/26 39.705s；P46 10/55 46.135s；P45 7/44 65.090s；P7Role 3/3 32.965s；UI 全量 **182 顶层/315 子测 PASS 98.472s**；UI targeted 39 顶层/14 子测 4.889s；fix vet/build/gofmt/diffcheck/compile exit0。主控最终：lead vet/build/gofmt/diffcheck exit0、`lead-ui-targeted-final` **39 顶层 PASS 21.289s**、`lead-cmd-coagents-final` PASS 9.437s；全量 workbench：首轮 `lead-workbench-full-final.log` **156 顶层 PASS/1 FAIL/0 SKIP，1050.004s，exit1**（既有 `TestBackendP7PlanToManualMergeThroughRealEngine` 在 `publication.go:624` 读候选 worktree HEAD 暂失败 `分支 HEAD=`，本轮未改 engine/roles/git；隔离复跑 `lead-isolated-p7-manual-merge.log` PASS 27.69s）；重跑 `lead-workbench-full-final-rerun.log` **157 顶层 PASS/0 FAIL/0 SKIP/611.044s/exit0**（既有 151 + P49 新增 6；最终树单次全绿，首轮失败如实保留）。基线 `6eb367f`+最终 `p49-tests-only.patch`（**100941B，8 headers**，仅测试文件）→ UI/workbench 均因旧树缺 Approval/Schema/Owns/OwnsText 等字段编译失败（`[build failed]`，exit1），非恒真。
- **审核/残余**：task-125 首轮独立只读审核 **不通过：0C/1I/2M**（独立复跑 P49 5 顶层/27 子测 PASS 15.068s、UI 定向 26 顶层/4 子测 PASS 3.150s）；I-1 owns TextArea 重渲染吞分隔符；M-1 缺正向新冻结；M-2 留空文案易误解。实现方 task-126 修复后 task-127 独立复核 **通过：0C/0I，无新增 Minor**（独立复跑 P49 **6 顶层/27 子测 PASS 42.284s**、UI 定向 **29 顶层/6 子测 PASS 2.954s**；实核 raw 链路/逐键逗号与 Enter 真换行、ws-2 新冻结、留空默认说明、ask 只读）。残余：approval 编辑仍不做（ask 被 driverboot 当前恒拒，仅只读展示；P3 审批通道开放后再评估）；内置模板 schema/approval/owns Round51 起只读展示、仍不开放编辑（见 §64）；自定义 ID/scope 迁移、local 后端配置不做（LocalEngine 只读无入口）；Round49 时新建自定义角色恒默认 none/[] 且不显示高级字段（创建后编辑设置）；Round50 起 Create 可选填 schema/owns 并显示高级区（缺省仍 none/[]，见 §63）；高级字段不改变工作流角色语义；留空 owns 沿用引擎默认回退；长聊天/1024×768 角色团队需滚动；Round48 的 1024 未操作启停可选缺口、Round46 的 os.SameFile 别名/OS 删除故障/回退渲染、Round47 的 M-3 等既有残余仍在。详见 HANDOFF §15.43；终核：task-128 初核 0C/0I 但仅文档 3 类计数笔误（tester 4→5 顶层、task-125 P49 5/10→5 顶层/27 子测、schema 非法 4→5 类）；仅修 docs 六处后 task-129 **通过（0C/0I）** 确认。全量首轮 156 PASS/1 FAIL（既有 P7 合并暂态；隔离 PASS 27.69s）保留，重跑 157/0/0/611.044s 绿；主控 final/基线/证据/行数一致（终核时证据 38 文件=37 logs+patch、文档引用 25 个均存在）。最终计数：code/test 14 files +2033/-45；docs 3 files +53/-18；总 17 files +2086/-63。

## 63. Round 50：自定义角色创建时可选 `schema`/`owns`（`save-role-template` 9 字段兼容旧 7；M3 Create 开放高级字段，`approval` 仍只读 `never`，local 只读）

- **目标/范围**：Round49 只为既有自定义角色开放 `schema`/`owns` 编辑，Create 仍固定 7 字段默认 `none/[]/never`。本轮把 `schema`/`owns` 开放到**新建自定义角色**：`save-role-template` 扩为 9 字段（原 7 + 可选 `schema`/`owns`），M3 新建表单显示输出 Schema/审批只读 never/owns TextArea；缺省仍 `none/[]/never`，旧 7 字段调用兼容。`approval` 仍只读固定不开放编辑（driverboot 对 ask 恒拒）；Create 仍不显示/不接受 `enabled`（创建恒启用）；更新自定义角色仍 10 字段可选 `enabled/schema/owns`；删除/启停、内置模板（仅 name/prompt/enabled）、内置成员编辑、恢复默认、local 只读保持不变；roles/engine 未改；本轮不做内置模板高级字段只读展示/编辑（Round51 起只读展示、仍不编辑，见 §64）、ID/scope 迁移、local 配置。
- **命令契约**：`roleTemplateCreateFields` 恰 **9**：role/workspace/scope/name/prompt/sandbox/members + 可选 `schema`/`owns`；update 保持 **10**；delete 3/builtin 6 不变；`approval`/`description`/`enabled`/`disabled` 等仍未知字段先拒（save 不接受 enabled）。`saveRoleTemplate` 写前解析：schema 键缺省→`none`，存在仅精确 `none|review|verdict|questions|plan`；owns 缺省→空，存在严格单个 JSON 字符串数组、≤32、`[]` 允许；错误含创建语境/“未写入模板”。构建 `next.Decl{ID,Name,Sandbox,Approval:"never",Schema:schemaValue,Prompt,Owns:copy}`；成员经 `validateRoleMembersForSave` 后**无条件 `roles.ValidateTemplate(next)`**（boot==nil 也校验 owns 路径/点段/`.git`），再 preflight→SaveOverride/SaveWorkspaceOverride→invalidate；失败零文件/缓存/Projection/Engine/Fake 副作用。摘要 `Approval/Schema/Owns` 沿用 Round49 真值/深拷贝。
- **UI 契约**：`OpenNewRoleEditor` 初始化 `Approval:"never", Schema:"none", Owns:[]string{}, OwnsText:""`；`SetRoleDraftField` 的 schema/owns 允许条件扩为 `Custom || Create`（schema 精确 5 值；owns 原样存 OwnsText 并同步解析 Owns——换行/ASCII 逗号、trim、忽略空段、空清空 []、路径合法性留给后端保存拒）；approval 对所有模式仍只读拒（保留原值+Notice+零命令+不 Dirty）；Create 仍拒 enabled；BuiltinTemplate 仍仅 name/prompt/enabled；内置成员旧拒绝不变。`encodeRoleOwnsWire` nil→`[]`；`SaveRoleDraft` Create 发精确 **9** 字段（原 7 + schema normalize + owns JSON；不带 enabled/approval）、Custom 仍 10/Builtin 6/成员不变，成功清/失败保留（含 OwnsText/Owns/Schema/Approval 快照）。渲染高级区调用条件改为 `edit.Custom || edit.Create`：Create 显示输出 Schema/只读审批 never/owns+留空回退说明，但启用/停用控件仍仅 Custom；BuiltinTemplate 仍无高级区；Custom 既有行为不变。Create 的 OwnsText raw 逐键逗号/`KeyEnter` 真换行经重渲染保留；取消/关闭后重新打开由 Open 重建 fresh draft；失败保留可重试。
- **验证**：新 workbench `p50_create_custom_role_advanced_test.go` **483 行/4 顶层/23 子测**：user/workspace 带 schema verdict+owns 两项+多成员创建→落盘/Approval never/Projection/重启/RoleOptions/Owns 深拷贝；旧 7 缺省 none/[]/never、显式 none/[]；创建后作默认只读角色启动/新会话冻结携带新 schema/owns/旧会话不变；21 子非法矩阵（schema 5 非法+owns 14 非法+approval/enabled 仍未知拒）逐案零副作用；legacy boot==nil 非法 owns 拒/合法成功。新 UI `m3_role_create_advanced_test.go` **270 行/2 顶层/3 子测** + `m3_role_create_advanced_tester_test.go` **245 行/3 顶层**：Open 默认/非法 setter 保留+Notice+零命令/合法 verdict+owns 保存 9 字段/失败保留/空 owns/旧流程 none/[]；Tester 1584 新建→选 verdict→逐键逗号 owns 重渲染保留→填成员→创建 9 字段/摘要；1024×768 完整操作 Create 保存 9 字段；Create KeyEnter 真换行保留→第二项两项。旧测适配：workbench p45 unknown schema→description（approval 仍未知）、p49 删除 save_rejects_schema/owns（保留 save_rejects_enabled 与 update_rejects_approval_even_never；P50 覆盖）、p48 注释；UI P49 Create 断言改为显示高级但无启用状态（Builtin 仍隐藏）、P45 UI lifecycle/Tester 精确 9 字段断言、fake 摘要补 Prompt/Approval/Schema/Owns/CustomEditable。最终树：P50 **4/23 PASS 46.997s**；P49 6/25 30.618s；P48 5/10 16.258s；P47 7/26 38.794s；P46 10/55 103.152s；P45 7/44 111.513s；P7Role 3/3 93.889s；UI targeted 44 顶层/17 子测 10.331s；UI full **187 顶层/318 子测 99.044s PASS**；round50 vet/build/gofmt/diffcheck/compile exit0。主控最终：lead vet/build/gofmt/diffcheck exit0、`lead-ui-targeted-final` **44 顶层/17 子测 PASS 2.232s**、`lead-cmd-coagents-final` PASS 1.265s（7 顶层，cmd/coagents）exit0；全量 workbench `lead-workbench-full-final.log` **161 顶层 PASS/0 FAIL/0 SKIP（子测 305 PASS），748.831s，exit0**（既有 157 + Round50 新增 4；最终树单次全绿）。基线 `9797a6a`+最终 `p50-tests-only.patch`（**62567B，9 headers**，仅测试文件）→ UI 选中 **8 顶层 FAIL/0 PASS**、workbench P50 **4 顶层全 FAIL/0 PASS 10.889s**（旧行为拒 schema/owns/缺省等），非恒真。
- **审核/残余**：task-131 独立只读审核 **通过：0C/0I，无阻塞 Minor，仅 2 条可选测试建议**（独立复跑 P50 **4 顶层/23 子测 PASS 13.273s**、UI 定向相关组 **PASS 3.287s**；实读证据一致、旧测适配未放松）。可选建议：①Create 填高级字段后 Cancel/Close/切会话再 Open 的显式重置断言未加（代码静态正确；旧取消测只查 draft==nil）；②显式合法 schema/owns 同时触发 duplicate-role/冲突/preflight 失败的零副作用未单独子测（解析在 LoadAll 前、写入在全验后；既有非法矩阵/冲突/预检分别覆盖；Round51 已补测试关闭，见 §64）。残余：approval 编辑仍不做（只读固定 never）；内置模板 schema/approval/owns Round50 时仍不显示/不开放编辑（Round51 起只读展示、仍不开放编辑，见 §64）；新建自定义角色仍不显示/不接受 enabled（创建恒启用；编辑已有自定义角色仍可启停，见 §61）；自定义 ID/scope 迁移、local 后端配置不做（LocalEngine 只读无入口）；高级字段不改变 workflow 角色语义；留空 owns 沿用默认回退；长聊天/1024×768 角色团队需滚动；Round48 的 1024 未操作启停可选缺口、Round46 的 os.SameFile 别名/OS 删除故障/回退渲染、Round47 的 M-3 等既有残余仍在。详见 HANDOFF §15.44；终核：task-132 初核 0C/0I 但仅 docs 1 类措辞错误（残余句误写编辑自定义角色也不显示/不接受 enabled；实际仅 Create 不接受、Custom 编辑仍可启停），仅改三处后 task-133 **通过（0C/0I）** 确认。全量 workbench 单次 **161 顶层 PASS/0 FAIL/0 SKIP（305 子测），748.831s，exit0**；lead final/基线（旧树可编译但 UI 8 FAIL、workbench P50 4 FAIL 10.889s）/新文件 483/270/245 行/24 个证据文件（23 logs+patch）与 24 个文档引用均一致。最终计数：code/test 13 files +1122/-59；docs 3 files +47/-15；总 16 files +1169/-74。

## 64. Round 51：内置模板高级字段只读展示（`schema`/`approval`/`owns` 由职责固定，不开放编辑，6 字段保存保留）+ Round50 两条可选测试补齐

- **目标/范围**：Round49/50 让自定义角色可编辑/创建 `schema`/`owns`，但内置 analyst/coder/reviewer 的 `schema`/`approval`/`owns` 在界面上不可见。本轮在“编辑内置角色”表单新增**只读展示**真实 `Approval/Schema/Owns`（由职责固定，**仍不开放编辑**）；name/prompt/enabled、保存范围、6 字段保存保留原值语义不变；Custom/Create 自定义高级字段编辑/创建不变，内置成员编辑/恢复默认/local 只读不变。后端**生产代码零改动**（摘要自 Round49 带真值；BuiltinTemplate setter 仍仅 name/prompt/enabled）；补齐 Round50 审核 2 条可选测试（Create 关闭/切会话重开重置；合法 schema/owns 遇重复 ID/预检失败零副作用）。不做内置高级字段编辑、approval 编辑、ID/scope 迁移、local 配置。
- **UI 契约**：`OpenBuiltinTemplateEditor` populate `Approval=normalizeRoleApproval(rt.Approval)`、`Schema=normalizeRoleSchema(rt.Schema)`、`Owns=copy(rt.Owns)`、`OwnsText=join(rt.Owns,"\n")`（缺省归一 never/none/空，真实 ask 原样；Owns/View 深拷贝）。`SetRoleDraftField` BuiltinTemplate：name/prompt/enabled 旧行为；role/roleID、sandbox 旧拒绝文案保留；新增 `approval/schema/owns` 明确拒绝（错误含只读/职责固定/不可编辑+字段；保留原值+Notice+零命令+不 Dirty；其它未知旧 default）。新只读 helper：`m3RoleSchemaDisplay`（同 Custom 5 值中文标签，未知原样）、`m3RoleOwnsDisplay`（顿号连接，空→`无（空）`）、`renderM3RoleBuiltinAdvancedReadOnly`（**仅 `ant.Paragraph`，无 sigs、不读写信号、不建 Select/TextArea**）。BuiltinTemplate 分支在只读 Sandbox 后显示 `高级字段（只读）`、`Schema（只读）：…`、`Approval（只读）：<归一值>（固定，不可编辑；ask 当前会被启动预检拒绝）`、`owns（只读）：…`、说明“内置角色的 schema/approval/owns 由职责固定，只读展示，不在此表单编辑；保存保留原值。”；Builtin 仍无“输出 Schema/审批策略/产出白名单（owns）”可编辑标签/owns placeholder；Custom/Create 分支未动。
- **验证**：`p47UIProjection` 补真实值（analyst never/none/4 owns：spec/plan/questions/verdict；coder never/none/[report]；reviewer never/review/[review.json]），P47 既有 7/26 全过。新 `m3_builtin_role_advanced_test.go` **192 行/3 顶层/3 子测**（reviewer/analyst populate、深拷贝、缺省归一+只读文案；approval never/ask、schema 3 值、owns 3 种共 8 次 setter 拒绝保留/Notice/零命令/不 Dirty；合法修改保存精确 6 字段无 schema/owns/approval 且 fake 摘要 advanced 保留；FixtureTruth）；新 `m3_builtin_role_advanced_tester_test.go` **202 行/3 顶层/2 子测**（1584 analyst/reviewer 只读真值与说明+启用/Sandbox 可见、无可编辑高级标签/placeholder、停用保存 6 字段并保留摘要；缺省显示 none/never/无（空）；**1024×768** 最长 analyst 4 owns 可达启用控件并保存，P47 1024 通过）。旧测适配：`TestP49CreateShowsAdvancedBuiltinHidesAdvanced` 改名 `TestP51CreateShowsEditableAdvancedBuiltinShowsReadOnlyAdvanced`（Create 仍可编辑高级/无启用；Builtin 改为真值只读+无可编辑控件，旧断言未删更严）；`TestP49CreateBuiltinMemberRejectAdvancedFields` Builtin 段改新只读语义。Round50 可选：`m3_role_create_advanced_test.go`（338 行）增 `TestP51CreateAdvancedDraftResetsAfterCloseOrSwitch`（Close/SelectSession→重开 fresh 默认 never/none/[]/""/Dirty=false、Name/Prompt/RoleID 空、零命令）；`p50_create_custom_role_advanced_test.go`（588 行）增 `TestP51CreateAdvancedConflictAndPreflightFailuresZeroSideEffects`（合法 verdict+owns 下内置 analyst 保留名拒〔解析前〕、已存在自定义 dupe 冲突拒〔解析后〕、缺证书预检失败拒〔错误含预检失败/未写入〕；逐案文件/Projection/Engine/Fake 零变化、无新角色；旧矩阵保留）。最终树：P50 **4/23 PASS 19.997s**；P51 workbench **1/3 PASS 7.538s**；P49 6/25 22.113s；P48 5/10 11.835s；P47 7/26 14.789s；P46 10/55 17.350s；P45 7/44 26.899s；P7Role 3/3 15.068s；UI targeted 48 顶层/24 子测 3.652s；UI full **194 顶层/325 子测 PASS 57.279s**；round51 vet/build/gofmt/diffcheck/compile exit0。主控最终：lead vet/build/gofmt/diffcheck exit0、`lead-ui-targeted-final` **51 顶层/24 子测 PASS 4.604s**、`lead-cmd-coagents-final` **7 顶层 PASS 1.913s**、exit0；全量 workbench `lead-workbench-full-final.log` **162 顶层 PASS/0 FAIL/0 SKIP（子测 308 PASS），1436.929s，exit0**（既有 161 + Round51 新增 1；最终树单次全绿）。基线：`22bbe89`+`p51-tests-only.patch`（37223B/7 headers，仅测试文件）→ UI baseline **`[build failed]` exit1**（新测试引用旧树未定义的 `m3RoleSchemaDisplay`/`m3RoleOwnsDisplay`）；workbench baseline **`ok 3.839s` exit0**（后端生产未改，P51 workbench 测既有 Round50 冲突/预检行为，旧树同绿属预期，非行为 FAIL）。
- **审核/残余**：task-135 独立只读审核 **通过：0C/0I，无阻塞 Minor，仅 3 条可选测试建议 + 1 条基线口径提醒**（独立复跑 P51 workbench 1/3 6.137s、P50+P51 5/26 10.763s、UI `^TestP51` 8 顶层/9 子测 1.531s、相关定向组 4.567s；15 日志一致、旧测适配未放松）。可选建议：①内置只读 `ask`/未知 schema 展示未直接测（静态正确；setter 拒 ask 不算展示）；②1024 长 owns 断言经 `tt.Texts()`（MyGo 含非视口节点），实际可滚动保存但未断言 owns 只读段在视口内；③内置保留名子测在解析前拒（仅自定义 dupe/preflight 走完解析，文档按此口径）；④基线口径如上。残余：内置模板高级字段**仍不开放编辑**（本轮仅只读展示）；approval 编辑仍不做（ask 当前恒被 driverboot 拒）；自定义 ID/scope 迁移、local 后端配置不做（LocalEngine 只读无入口）；高级字段不改变 workflow 角色语义；留空 owns 沿用默认回退；长聊天/1024×768 角色团队需滚动；Round48 的 1024 未操作启停可选缺口、Round46 的 os.SameFile 别名/OS 删除故障/回退渲染、Round47 的 M-3 等既有残余仍在。详见 HANDOFF §15.45；终核：task-136 **通过（0C/0I）**（无阻塞 Minor，仅 2 条不阻断的可选措辞建议：旧 §15.44 可选建议①补 Round51 关闭注；旧断言“更严”措辞可精确为原 `无（none）` 隐藏断言改正向断言；均未改、不影响事实）。全量 workbench 单次 **162 顶层 PASS/0 FAIL/0 SKIP（308 子测），1436.929s，exit0**；lead final（UI targeted 51 顶层/24 子测 PASS 4.604s、cmd 7 顶层 PASS 1.913s）、基线（UI 因旧树缺新 helper `[build failed]`/workbench `ok 3.839s` 为回归守卫、非行为 FAIL）、25 个证据文件（24 logs + patch）与文档引用均一致；docs 无过度宣称。最终计数：code/test 9 files +669/-23；docs 3 files +41/-14；总 12 files +710/-37。

## 65. Round 52：M3 新建草稿暴露合并模式 `manual|auto`（`work=auto` GUI opt-in；`set-work-merge`、冻结只读、新草稿重置 manual、LocalEngine 正常流程不显示）

- **目标/范围**：Round39 起 `coagents-cli run -work auto` 才可 opt-in 自动合并，桌面 UI/`new-session` 未暴露 work 选择。本轮在 engine 后端 M3 未冻结草稿的“会话规则与选择器”增加**合并模式**下拉（`manual|auto`，默认 manual；auto 必须显式选择），经草稿级命令 `set-work-merge` 只改本地 draft；首条输入冻结时把 mode 写入 `FrozenRules.Merge`/`SessionState.Merge`/`RunState.Merge`，之后由既有 Engine 审阅通过自动合并入本会话 mission 分支（不自动合回主分支，不绕过审阅门禁/写域/冲突）。冻结只读不可改；`open-workspace`/`new-session` 新草稿始终 manual（不继承上一会话 auto；role/model/driver 旧继承不变）；LocalEngine 投影 `WorkMerge` 恒空、正常 GUI 流程字段为空/不显示控件/不发命令（导出 API 直调边界见残余）。Engine 生产零改动；不做 `main=auto`、自动 analyst 终验、auto finish（CLI 等待循环 `run.finish` 仍显式；Round54 起 M3 另有显式“完成本次运行”按钮，见 §67）；legacy 无 ReviewShards 包不自动合并。
- **workbench 契约**：`draftSession.WorkMerge`；`openWorkspace`/`newSession` 显式 manual（newSession 不继承 auto）；`set-work-merge` 加白名单/路由，`setDraftField` 先 `normalizeWorkMerge`（空→manual、仅精确 auto|manual、非法含“非法 work 合并模式…auto 或 manual”/零改动），只改本地草稿、冻结 `ErrFrozenSession`、closed/ghost 旧错、不调 Engine/Runner/不建 run。Projection 草稿 WorkMerge 空→manual；`mapSession` 冻结取 `sess.Merge`。`submitInput`（`start` 同）草稿：显式非空 cmd.WorkMerge 归一后覆盖（保 CLI `run -work auto` 直传与旧 P2 兼容），空则取 `snap.WorkMerge`（不静默忽略 auto）；冻结显式 WorkMerge 仍拒；`buildStartPayload` 同一 mode 写 `StartSessionPayload.WorkMerge` 与 `FrozenRules.Merge`。
- **UI M1/M3 契约**：`SessionProjection/SessionDraft/SessionView/M3View.WorkMerge`（草稿真实值；冻结取 `s.WorkMerge` 且 `CanEditSelectors=false`；LocalEngine 投影恒空）；`buildSessionView`/`draftForLocked`/冻结 Draft 填；`isRuleMutationKind` 加 set-work-merge。`Controller.SetDraftWorkMerge`：入口归一/校验（空→manual、仅 manual|auto；非法本地 `recordError` 零命令/无有会话一致），合法且 sid!="" 才发 `set-work-merge`、成功后才写本地，冻结/后端失败不改。`SubmitInput` 草稿带 `d.WorkMerge`，冻结强制 `""`；`ContinueRun` 不变。M3：`SetDefaultWorkMerge`、`M3Actions.SelectWorkMerge`+default 接线、signature 加 WorkMerge、`workMergeSig` 同步；仅 `v.WorkMerge != ""` 在“会话规则与选择器”显示“合并模式”`SelectOf`（frozen disabled）与帮助。`m3WorkMergeItems`：manual→`人工确认合并（manual，默认）`、auto→`自动合并入 mission（auto）`、未知 current 保留（当前值未识别）；帮助明确 manual 待确认由用户确认、auto 审阅通过自动入 mission、不自动合回主分支、仍受审阅门禁/写域/冲突、仅本会话/冻结只读；无 main=auto/跳过审阅/自动终验暗示。
- **验证**：新 UI `m3_work_merge_test.go` **710 行，7 顶层/38 子测**（M1/M3 set/失败/冻结零命令、SubmitInput 草稿 auto/冻结不带、1024 真 Tester manual→auto 与冻结 disabled、helper/未知 current/signature、LocalEngine 隐藏、空串归一/非法 12+12 本地拒绝）；新 workbench `p52_work_merge_draft_test.go` **427 行，3 顶层/6 子测**（草稿 manual/set/非法矩阵/closed/ghost 零副作用、new-session 草稿与冻结 auto 后 manual 且旧继承不变、草稿 auto+空提交→Session/FrozenRules/run/投影 auto、显式 manual 覆盖、start 沿用、冻结后 set/submit 拒绝）；旧 P2 WorkMerge/P7 auto merge/P2 draft 旧测未改且通过。最终树日志：workbench P52 3/6 25.795s、P2 WorkMerge 1/0 3.014s、P7 auto merge 1/0 16.940s、P2 draft 2/0 4.470s；UI norm-fix 1/29 0.556s、UI targeted 36/55 3.940s、UI full **201/363 PASS 34.897s**；cmd 7/6 0.444s；vet/build/gofmt/diffcheck/compile exit0。主控 final：vet/build/gofmt/diffcheck exit0；UI targeted **137 顶层/330 子测 PASS（总 pass 行 467）exit0**；全量 UI **201/363 PASS 74.187s exit0**；cmd **7 顶层/6 子测 PASS 1.532s exit0**；全量 workbench `lead-workbench-full-final.log` **165 顶层 PASS/0 FAIL/0 SKIP（子测 314 PASS），1295.962s，exit0**（既有 162 + Round52 新增 3；最终树单次全绿）。主控 broad targeted 首次 1 FAIL（`TestM3NewSessionAndOpenWorkspaceDropOldRun` 临时路径 `...\001` 报“非 Git 工作区”，原因未定位的一次性临时路径失败）；隔离 3/3 PASS 10.588s，attempt2 targeted/全量 UI 均绿；失败首轮日志保留（`lead-ui-targeted-final-attempt1-temp-path-flake.log`），不隐瞒。基线 `p52-tests-only.patch` **51558B/2 headers**（仅两新测试文件）→ UI/WB **`[build failed]` exit1**（旧树缺新 API，非行为对照）。
- **审核/残余**：主控自审修复 `SetDraftWorkMerge("")` 本地空串与 Backend manual 不一致、无活动会话直调未拒非法值后重跑 UI；task-138 独立只读审核 **通过：0C/0I，无阻塞 Minor，仅 3 条可选测试/边界建议**（独立复跑 workbench 相关 7 顶层/6 子测 128.261s、UI 定向 30.275s；13 logs 一致、旧测未放松）：①`ContinueRun` 未直接新测（静态自洽）；②非法+frozen 错误优先级 UI 先校验 mode、Backend 先冻结检查不同（均零命令/零改动）；LocalEngine 无活动会话直调导出 `M3.SetDefaultWorkMerge("")/("auto")` 会写本地 `drafts[""]` 并在下一帧显示控件（GUI 不可达，正常流程隐藏/有本地会话合法调用 unsupported；本轮不改导出 API 边界）；③非活动草稿显式 set-work-merge 仅改目标、未知 current frozen disabled 未直接测。残余：`main=auto`、自动 analyst 终验、auto finish/自动 `run.finish` 未做（CLI 等待循环仍显式；Round54 起 M3 提供显式“完成本次运行”按钮，仍不自动，见 §67）；legacy 无 shards 不自动合并；M3 auto 仍受既有门禁/写域/冲突约束、仅 engine 后端；LocalEngine 默认后端仍只读、正常流程无该控件。旧残余（approval ask 编辑、自定义 ID/scope 迁移、local 角色配置、真实产品门 BLOCKED、Round46/47/48 等）仍在。详见 HANDOFF §15.46；终核：task-139 **通过（0C/0I）**（无阻塞 Minor，仅 3 条不阻断可选措辞/前瞻建议：LocalEngine 正向契约限定为投影恒空/正常 GUI 字段为空、临时路径失败归因更保守、26→32 证据文件提交后核对）；采纳措辞后 task-140 **通过（0C/0I）** 确认。全量 workbench 单次 **165 顶层 PASS/0 FAIL/0 SKIP（314 子测），1295.962s，exit0**、lead final（UI targeted 137 顶层/330 子测、full UI 201/363 74.187s、cmd 7 顶层/6 子测 1.532s）、临时路径首败留证+隔离 3/3+重跑绿、基线（UI/WB 均 `[build failed]` 因旧树缺新 API、非行为对照）、26 个证据文件（25 logs + patch）与文档引用均一致；docs 无过度宣称。最终计数：code/test 9 files +1270/-20；docs 3 files +32/-10；总 12 files +1302/-30。
- **证据**：`E:\Project2026\coagents-real-evidence\round52-m3-work-merge\`（13 个实现方日志：`round52-workbench-p52.log`、`round52-workbench-p2-workmerge.log`、`round52-workbench-p7-auto-merge.log`、`round52-workbench-p2-draft-regression.log`、`round52-internal-ui-full.log`、`round52-internal-ui-targeted.log`、`round52-ui-workmerge-norm-fix.log`、`round52-cmd-coagents.log`、`round52-go-vet.log`、`round52-go-build.log`、`round52-gofmt.log`、`round52-diff-check.log`、`round52-compile.log`；主控/基线 12 日志：`lead-vet-final.log`、`lead-build-final.log`、`lead-gofmt-final.log`、`lead-diffcheck-final.log`、`lead-ui-targeted-final.log`、`lead-ui-targeted-final-attempt1-temp-path-flake.log`、`lead-ui-isolated-m3newsession.log`、`lead-ui-full-final.log`、`lead-cmd-coagents-final.log`、`lead-baseline-ui.log`、`lead-baseline-workbench.log`、`lead-workbench-full-final.log`；`p52-tests-only.patch`）。终核时 **26 文件 = 25 logs + patch**；提交/推送后 32 文件（+ commit/push 日志）。

## 66. Round 53：M3 工作区侧栏原生“选择文件夹…”（`mygo.Dialog.Open` Directory；选中后填入路径并自动打开；手输/打开保留）

- **目标/范围**：Round42 起 M3 左侧工作区栏只有手输路径 + “打开工作区”，没有文件夹浏览入口，不符合“像 DSH 一样打开一个文件夹”。本轮在按钮区新增原生**选择文件夹…**：使用 go.mod 锁定 mygo beta13 `mygo.Dialog.Open(mygo.OpenDialogOptions{Directory:true, Multiple:false,...})`；选中本机文件夹→`repoSig.Set(path)`→自动 `M3Controller.OpenWorkspace`（既有 `os.Stat`+`git rev-parse` 校验，发 `open-workspace`；无效 Git 保持旧活动/群聊/草稿并提示“非 Git 工作区…不代 git init”）。取消/空结果不改输入、不记/不清 Notice、零命令；手输+“打开工作区”保留；**不自动 git init、不绕过校验**；不改 go.mod/mygo 版本/OpenWorkspace 校验/workbench/engine/roles；不冒称真实 OS 对话框已实机验证。
- **契约**：`M3Actions.ChooseWorkspaceFolder func(current string) (path string, ok bool)`；`defaultM3Actions` 仅 c!=nil 且未自定义时注入 `m3PickWorkspaceFolder(c,current,mygo.Dialog.Open)`，c==nil/自定义原样保留；无动作时侧栏不显示选择按钮（无死按钮）。新 `m3_workspace_picker.go`（52 行）：`m3WorkspacePickerDefaultPath`（trim；仅真实目录→Clean，否则 ""；不探 git/不建目录）；`m3WorkspaceDialogOptions`（Directory:true、Multiple:false、Title:“选择 Git 工作区文件夹”、ButtonLabel:“打开工作区”、Message 说明本机 Git 文件夹且不代 git init/非 Git 不打开、DefaultPath；Parent/Filters/ShowHiddenFiles/CreateDirectories/TreatPackagesAsDirectories 零值）；`m3PickWorkspaceFolder(c,current,open)`（注入 opener：error→`recordNotice("选择工作区文件夹失败：%w")` 返 "",false 零命令；len0/首项 trim 空→false 不记不清 Notice 零命令；成功→首项原样路径,true）。侧栏 TextInput 下同一 `Row(gap6, wrap)`：仅动作非 nil 渲染 `选择文件夹…`，与 `打开工作区` Primary 同行（保持行高、1024 不挤出旧控件）；点击→Choose(repoSig.Peek())→`applyPickedWorkspaceFolder`：ok=false 立即返回零副作用；ok=true 先 `repoSig.Set(path)` 再 `actions.OpenWorkspace(path)`（默认 M3Controller.OpenWorkspace 走 M1 既有校验；不直接改投影）。依赖边界：mygo beta13 `dialog.go` 可从任意 goroutine 调用（`postMain+await`）、`loop.go` 主线程 await 循环 `backend().Step()` 派发事件；MyGo 自身 document/menu 同模式用 Dialog.Open；真实原生对话框/真窗未由自动测试调用。
- **验证**：新 UI `m3_workspace_picker_test.go` **488 行，8 顶层/6 子测**：Options/default path（Directory/Multiple/Title/ButtonLabel/Message/DefaultPath；有效目录含尾分隔符/空白→Clean，缺失/文件/空白→空；非 Git 临时目录仍 DefaultPath）；注入 opener 成功/取消/空/error（Notice 含前缀+底层 err、零命令、既有 Notice 保留）；default 接线/c nil/自定义；signal→Open 顺序；1024 真 Tester 可见性（选择文件夹…/打开工作区/新建会话/发送 in-bounds）；成功流（`initGitRepo` 真实临时 Git+fake 引擎处理 open-workspace：自定义 Choose 收到旧输入→点击→精确 open-workspace 一条→Workspace/ActiveSession=pick-1→路径/当前标记/草稿可见、旧聊天清空）；取消零命令旧数据/Notice 不变；非 Git 临时目录→输入更新但校验拒绝、零命令、Notice 含“非 Git 工作区”+路径+git init、旧聊天保留、无 `.git`；无 Choose 静态动作不显示选择按钮且手输仍可用。旧测试未改。最终树实现方 9 logs：P53 **8/6 2.995s**、UI targeted **138/298 21.845s**、全量 UI **209/369 18.500s**（201/363 +8/6）、cmd **7/6 2.035s**、vet/build/gofmt/diffcheck/compile exit0。主控 final：vet/build/gofmt/diffcheck exit0；UI targeted **138 顶层/298 子测 PASS 17.514s exit0**；全量 UI **209 顶层/369 子测 PASS 27.334s exit0**；cmd **7 顶层/6 子测 PASS 1.323s exit0**；全量 workbench `lead-workbench-full-final.log` **165 顶层 PASS/0 FAIL/0 SKIP（子测 314 PASS），734.948s，exit0**（Round52 既有 165 全过；Round53 无 workbench prod/test 变更；最终树单次全绿）。基线 `p53-tests-only.patch` **21659B/1 header**（仅新 UI 测试）→旧树 **`[build failed]` exit1**（缺 `m3WorkspaceDialogOptions`/`m3PickWorkspaceFolder` 等新 API；非行为对照）；workbench 无 prod/test 改动，不另做 workbench baseline。
- **审核/残余**：task-142 独立只读审核 **通过：0C/0I，无阻塞 Minor，仅 3 条可选边界/后续建议**（独立 targeted 138/298 PASS 0 FAIL 13.828s；9 logs/计数一致；旧测未改未放松；复核 mygo beta13 `dialog.go`/`loop.go` 主线程 `postMain+await` 属既定模式可接受）：①真实 OS 原生对话框/真窗未验；`Parent==nil` 无 owner/sheet，后续真窗建议 smoke 原生选择含取消路径；加 Parent 需同步契约/测试；②自定义 Choose 非 nil 而 OpenWorkspace nil 时只更新输入不打开（默认不会）；手改输入后 current/成功路径含首尾空白仅单元覆盖未做 Tester；③主线程模态重入属 MyGo 库级既有特性，真机观察不改码。残余：真实原生选择器/真窗交互、Parent owner/sheet 与三端实际对话框 UX 未验；M3 该入口本地/engine 均可用（打开工作区既有能力），不改变默认后端/角色配置限制；其余旧残余（main=auto/自动 analyst 终验/auto finish、ContinueRun 可选、LocalEngine 导出 API 边界、内置高级编辑、approval ask、ID/scope、local 角色配置、真实产品门 BLOCKED、Round46/47/48 等）仍在。详见 HANDOFF §15.47；最终计数：code/test 4 files +576/-7；docs 3 files +28/-3；总 7 files +604/-10。终核：task-143 **通过（0C/0I）**（无阻塞 Minor，仅 2 条不阻断可选措辞/前瞻核对提示：M3 入口措辞、Round42 缺口措辞更保守、19→25 证据文件提交后核对；前两条措辞已采纳，第三条提交后核）。全量 workbench 单次 **165 顶层 PASS/0 FAIL/0 SKIP（314 子测），734.948s，exit0**、lead final（UI targeted 138 顶层/298 子测 17.514s、全量 UI 209/363 27.334s、cmd 7 顶层/6 子测 1.323s）、基线 `p53-tests-only.patch` 21659B/1 header → UI `[build failed]`（旧树缺新 API，非行为对照）、19 个证据文件（18 logs + patch）与文档引用一致；docs 无过度宣称（真实 OS 原生对话框/真窗未验）。最终计数：code/test 4 files +576/-7；docs 3 files +28/-3；总 7 files +604/-10。
- **证据**：`E:\Project2026\coagents-real-evidence\round53-m3-folder-picker\`（9 个实现方日志：`round53-internal-ui-p53.log`、`round53-internal-ui-targeted.log`、`round53-internal-ui-full.log`、`round53-cmd-coagents.log`、`round53-go-vet.log`、`round53-go-build.log`、`round53-gofmt.log`、`round53-diff-check.log`、`round53-compile.log`；主控/基线 9 日志：`lead-vet-final.log`、`lead-build-final.log`、`lead-gofmt-final.log`、`lead-diffcheck-final.log`、`lead-ui-targeted-final.log`、`lead-ui-full-final.log`、`lead-cmd-coagents-final.log`、`lead-baseline-ui.log`、`lead-workbench-full-final.log`；`p53-tests-only.patch`）。终核时 **19 文件 = 18 logs + patch**；提交/推送后 25 文件（+6 commit/push 日志）。

## 67. Round 54：M3 显式运行收尾“完成本次运行”`finish-run`（workbench 严格资格→Engine `run.finish`；stale/阻断零副作用；LocalEngine 不显示）

- **目标/范围**：此前 M3 GUI 无 `run.finish` 出口（仅 CLI 等待循环）；Round52 的 M3 `work=auto` 在所有包自动合并后 run 仍 idle/未 `Finished`。本轮 engine 后端 M3 底部新增“完成本次运行”显式按钮：仅当前 run 可结束时启用，点击→workbench `finish-run` 严格复查→提交既有 `engine.CmdFinishRun`→Engine `RunState.Finished=true/State=finished` 持久化→UI `completed`。**非自动 finish**（显式点击）；不改 Engine/CLI/等待循环生产逻辑/go.mod/审阅闸门/合并写域规则；完成后仍可继续会话新 run。LocalEngine 零值不显示该入口。
- **workbench 契约**：`runcli.go` 新只读 helper `runFinishBlockedReason(run engine.RunState) string`（不改 CLI 循环）：fixed 顺序 `Finished||State=="finished"`→`NeedsHuman||needs-human`→`runHasInFlightSteps`(queued/running/cancelling)→`pendingQuestionCount>0`→`runAwaitsPackageMerge`（任何未 Published 已派发包且只剩等待依赖/无排队）→`PendingManualRework!=nil`→`runStatus=="cancelling"||"cancelled"`→`""` eligible。是 Engine `cmdFinishRun` 只拒在飞步骤的**更严格超集**；不自动提交。`mapRun` 填 `RunProjection.CanFinish/FinishReason`（blocked==""）。`Backend.Submit` 白名单/路由 `finish-run`→`finishRun(cmd)`（submitMu）：fresh ep；SessionID trim 空明确拒（不猜会话）；`Fields["runId"]` 非空；要求会话存在、run 存在、`run.SessionID==target`、`runID==sessionRun(sess,ep.Runs)` 当前 run（否则含旧/新 ID+当前 run 已变化）；blocked 非空→含 runID+原因错误；全部拒绝在 Engine.Submit 前 return（零引擎/状态/磁盘/告警副作用）；通过→`FinishRunPayload{RunID}`→`engine.Command{ID:wbCommandID(CmdFinishRun,target,ep.Version,payload),SessionID:target,RunID,Kind:CmdFinishRun,Payload}`→`submitEngineCommand`→`finishCommand("finish-run",res,err)`；错误 `%w` 保留、不写 warning；不本地伪完成/不写盘/不调 Runner。
- **UI 契约**：`RunProjection/RunView` 加 `CanFinish bool`+`FinishReason string`，buildSessionView 复制；`DetailActionFinish="finish"`（不由 DetailAction 处理）。`RunAction` 无按钮 finish 明确未发送提示；case finish→`finishActiveRun(v)`。`buildRunFinishButton`：CanFinish 可用，否则 Disabled+FinishReason（空则“当前运行不可结束”）；`v.Buttons` 仅 `r.Present && (r.CanFinish||r.FinishReason!="")` append（旧 cancel/retry/rework 保留；LocalEngine 零值隐藏）。`finishActiveRun(v)` 重读 `m1.View().ActiveSessionID` 与 fresh Projection，按 v.ActiveSessionID、旧 View observed run（v.Sessions 当前 run 或 fallback ChatRunID）、旧 run 未变、fresh 当前 run、CanFinish/Reason 校验，任一失败/旧视图无 run/切 run/切会话/禁用/无按钮均 Notice+零命令；通过 `c.m1.SendCommand(Command{Kind:"finish-run",SessionID:sid,Fields:{"runId":runID}})`，错误 recordNotice(err)、成功 recordNotice(nil)，不本地改 Status/Finished。footer 仅按钮存在时渲染“完成本次运行”（Disabled、OnClick actions.RunAction(DetailActionFinish)）；禁用+Reason 显示“完成本次运行禁用：<Reason>”；经自审修复将取消/完成两条禁用原因移至按钮行上方（向上扩展、按钮行贴底，1024 多行原因不再把发送离底 77.7px；旧取消禁用文案/含义不变）；完成后保留禁用按钮+finished 原因。
- **验证**：新 UI `m3_finish_run_test.go` **706 行/7 顶层/13 子测**（按钮传播/状态/零值隐藏/精确命令/不本地伪完成/刷新后 completed/失败原样错误仅一条/禁用·无按钮·无 run 零命令/stale 6 子/真实 LocalEngine 隐藏+直调拒零变化/1024 Tester 可结束点击/running 禁用/footer 贴底/旧控件）；WB 外测 `p54_finish_run_test.go` **316 行/4 顶层/4 子测**（真实 Engine+Backend：idle/CanFinish true→finish→Finished/State finished+ReadEngineSessions 磁盘+Backend completed/CanFinish false/Runner 不增；重复拒零变化；finished 后继续 run2 用旧 run1 拒零变化不误结束；空 SessionID/runId/ghost/跨会话拒；gated running 阻断零变化、释放后不自动 finish、CanFinish 才 true）；内部 `p54_finish_blocked_internal_test.go` **138 行/1 顶层/19 子测**（helper 顺序/关键词/优先级/idle+全 Published eligible/各类阻断）。旧 P2 WorkMerge/P52/P7 auto merge+awaiting 回归未改。最终树实现方 11 logs：UI P54 **7/13 1.784s**、targeted **137/305 33.328s**、UI full **216/382 37.843s**（209/369+7/13）、WB P54 **5/23 37.420s**、旧 WB 回归 **6/6 97.147s**、cmd **7/6 4.212s**、vet/build/gofmt/diffcheck/compile exit0。主控 final：vet/build/gofmt/diffcheck exit0；UI targeted **137 顶层/305 子测 PASS 15.808s exit0**；全量 UI **216 顶层/382 子测 PASS 26.394s exit0**；cmd **7 顶层/6 子测 PASS 1.164s exit0**；全量 workbench `lead-workbench-full-final.log` **170 顶层 PASS/0 FAIL/0 SKIP（子测 337 PASS），783.162s，exit0**（既有 165 + Round54 新增 5；最终树单次全绿；P54 五测 0.00s/2.08s/4.53s/4.11s/2.70s）。基线 `p54-tests-only.patch` **51637B/3 headers**（仅 3 份新测试）→ UI/WB 均 **`[build failed]` exit1**（缺新字段/`buildRunFinishButton`/`runFinishBlockedReason` 等新 API；非行为对照）。
- **审核/残余**：task-145 独立只读审核 **通过：0C/0I，无阻塞 Minor，仅 4 条可选测试/注释/文档提示**（独立 UI P54 7/13 2.128s、WB P54 5/23 18.496s、旧 footer/merge/P52/1024 4/4 0.547s；11 logs 一致、旧测未改未放松）：①Backend `lastWarning` 不变/Engine 错误透传回归可选（Backend 本地拒绝均在 finishCommand 前 return；Engine 拒绝经 finishCommand 原样返回且不写告警，审阅正确）；②needs-human/awaiting-merge/PendingManualRework/cancelled 仅 helper 矩阵，gated running 有真实集成；③Engine 侧 fresh 校验后到 CmdFinishRun 前新步骤排队窗口未确定性注入，依赖 Engine 门禁+错误原样返回；backend-only 阻断依赖当前单进程串行快照；④`RunAction` 注释仍仅列 cancel/retry/rework（纯注释未改）；docs 如实写 finished 后保留禁用按钮+原因、禁用原因已移到按钮行上方、**Round55 起已补真实同进程无头 Tester→M3Controller→Backend→Engine/git 全链（Fake Agent/合成证书实例/测试侧 rev 整树刷新；见 §68），仍无真实 OS 窗/真 ticker/生产 buildM3DesktopView 真窗路径/真实模型或真实 CLI 驱动/跨进程重启/人工真窗验证**。残余：仍无**自动 finish**（用户显式点击；CLI 等待循环生产逻辑未改）；无真实 OS 窗/真窗点击验证、无 Engine 并发窗口确定性注入、非在飞阻断类仅 helper 矩阵；旧残余（main=auto、自动 analyst 终验、ContinueRun 可选、LocalEngine 导出 API 边界、内置高级编辑、approval ask、ID/scope、local 角色配置、真实产品门 BLOCKED、Round39 auto 自动完成仅 CLI、Round46/47/48、Round53 原生对话框真机等）仍在。详见 HANDOFF §15.48；最终计数：code/test 10 files +1374/-16；docs 3 files +32/-8；总 13 files +1406/-24。终核：task-146 **通过（0C/0I）**（无阻塞 Minor，仅 2 条不阻断可选措辞/前瞻核对提示：Backend 本地拒绝 vs Engine 拒绝经 finishCommand 的表述精度、22→28 证据文件提交后核对；第①条已采纳，第②条提交后核）。全量 workbench 单次 **170 顶层 PASS/0 FAIL/0 SKIP（337 子测），783.162s，exit0**、lead final（UI targeted 137 顶层/305 子测 15.808s、全量 UI 216/382 26.394s、cmd 7 顶层/6 子测 1.164s）、基线 `p54-tests-only.patch` 51637B/3 headers → UI/WB 均 `[build failed]`（旧树缺新 API，非行为对照）、22 个证据文件（21 logs + patch）与文档引用一致；docs 无过度宣称（显式 finish 非自动；同进程无头全链已由 Round55 补，见 §68；真实 OS 窗/真模型/真 ticker 未验）。最终计数：code/test 10 files +1374/-16；docs 3 files +32/-8；总 13 files +1406/-24。
- **证据**：`E:\Project2026\coagents-real-evidence\round54-m3-finish-run\`（11 个实现方日志：`round54-internal-ui-p54.log`、`round54-internal-ui-targeted.log`、`round54-internal-ui-full.log`、`round54-workbench-p54.log`、`round54-workbench-regressions.log`、`round54-cmd-coagents.log`、`round54-go-vet.log`、`round54-go-build.log`、`round54-gofmt.log`、`round54-diff-check.log`、`round54-compile.log`；主控/基线 10 日志：`lead-vet-final.log`、`lead-build-final.log`、`lead-gofmt-final.log`、`lead-diffcheck-final.log`、`lead-ui-targeted-final.log`、`lead-ui-full-final.log`、`lead-cmd-coagents-final.log`、`lead-baseline-ui.log`、`lead-baseline-workbench.log`、`lead-workbench-full-final.log`；`p54-tests-only.patch`）。终核时 **22 文件 = 21 logs + patch**；提交/推送后 28 文件（+6 commit/push 日志）。

---

## 68. Round 55：真实同进程无头全链验证（真实 MyGo Tester→M3Controller→workbench Backend→OpenEngineApp Engine/git/store；仅 Fake Agent；自动合并→Tester 点击“完成本次运行”→finished 持久化/UI completed/同进程复开）

- **目标/范围**：关闭 Round52–54 评审反复登记的“无真实 GUI→真实 Backend→真实 Engine 同进程单测”残余。本轮**纯测试验证：生产代码零改动、无行为变化、旧测试/夹具未改**；新增 `internal/workbench/p55_m3_real_chain_test.go`（**463 行，1 顶层 `TestP55M3RealChainAutoMergeThenTesterFinishesRun`，0 子测**），`package workbench_test`。用真实同进程无头全链证明 M3 `work=auto` 自动合并 + Tester 点击“完成本次运行”→`finish-run`→Engine `run.finish` 在真实 UI 控件树/默认动作/控制器/Backend/Engine/store/git/worktree/ledger 同进程里闭环。唯一行为 Fake 是 `p7eCLIAgent`（真写 spec/plan、真 git commit、真 review.json pass）；实例/校准证书为合成测试夹具（`AutoScan=false`）；未启动真实模型/CLI/driver/网络/OS 窗口。
- **真实链路/刷新边界**：`newAppTestEnv`（真实 temp store/git/Engine + 合成证书）+ `p5OptionsWithAgent(env, ag)`（仅替换 `Agents` map）且 **`opts.MissionRef=""`**（自动 plan 用规范 mission 派生）→ 真实 `workbench.OpenEngineApp`（真实 `app.Backend/app.Engine`）→ `ui.NewM3Controller(app.Backend)` → `myui.NewTester(...,1024,768)` 真实控件树；内容 `ui.NewM3WindowContent(m3)`（真实 `renderM3Root`+`defaultM3Actions`，但该 helper 固定传 nil revision、当前无生产调用方）。测试侧用 `myui.DynamicOn(rev.Get, func(int){ content() })` 包裹，并在每次状态变化 `rev.Update(+1)+tt.Frame()` **重跑同一真实构造函数（整树重建）**以模拟 ticker 刷新触发；真实桌面是 `buildM3DesktopView` 400ms ticker 增量刷新 + `SetWindowWidth`，本测试不启动 ticker/`mygo.Window`/OS 事件循环。**不可宣称真 ticker/真 OS 窗口/生产 `buildM3DesktopView` 真窗路径/真实模型/真 CLI 驱动已验证**；仅 1024×768、单包单 coder；复开为同进程关闭后同 DataRoot 重开，不是跨进程重启。
- **Tester 驱动的真实路径（非 mock/绕过）**：直接 controller 调用仅 setup：`m3.OpenWorkspace(env.repo)`（真实 open-workspace/Engine）、`m3.SetDefaultWorkMerge("auto")`（真实 set-work-merge 草稿 opt-in）、`m3.SetDraftInput(prompt)`；**无**直接 `SubmitInput`/`RunAction`/`Backend.Submit`/`Engine.Submit` 调用。`tt.Click("发送")` → 真实默认动作→`M3Controller.SubmitInput`→`Backend.submit-input`→`Engine session.start`；`tt.Click("完成本次运行")` → 真实默认动作→`M3Controller.RunAction(DetailActionFinish)`→`Backend.finishRun`→`Engine.run.finish`。ledger 新增 `wb-run.finish-ws-1-v*`（非 `cli-finish-*`）反证走到 Backend/Engine 路径。
- **断言**：发送后真实会话 `ws-1` 冻结/`Merge=auto`/恰 1 run；轮询至 `run.State=idle`/`!Finished`/`!NeedsHuman`、3 步全 done、WP-1 `PkgPublished`、`AutoReview && ReviewPassed`、`ReworkRounds=0`、`CodeVersion=1`、无人工 pending、`ApprovedSHA!=""`、`MergeCommit!="" && !=ApprovedSHA`、`MissionRef/MissionDir/BaseOID` 非空且 `BaseOID!=MergeCommit`；真实 git `cat-file -e ApprovedSHA^{commit}`、`merge-base --is-ancestor ApprovedSHA MissionRef`、mission 头==`MergeCommit`、merge 恰两父且为 `run.BaseOID` 与 `pkg.ApprovedSHA`（任序）；Agent 恰 analyst=1/coder=1/reviewer=1/total=3。**要求 UI `CanFinish=true/FinishReason=""` 且按钮可用、run 尚未 Finished** → 直接证明自动合并不自动 finish。点击前 ledger 无任何 `run.finish`/`cli-finish-*`；Tester 点击“完成本次运行”后 Engine `Finished=true/State=finished/!NeedsHuman`、WP-1 合并事实未被改、`ReadEngineSessions` 磁盘 finished、Backend/M3 `completed/CanFinish=false/FinishReason` 含 finished、ledger 恰 +1（`wb-run.finish-ws-1-v*`）、Agent 仍 3、1024 Tester 显示真实禁用原因且旧控件/“发送”贴底可达；再点禁用按钮后 Engine/Backend 投影 DeepEqual、ledger/Agent 不变。Close Tester/App→`appAcquireLockProbe`→同 DataRoot `OpenEngineApp` 复开：Engine finished/merge=auto、会话 frozen/CurrentRunID 同 run、Backend completed/CanFinish=false/含 finished，200ms 后 Agent 仍 3；再 Close+锁探针。未发现生产 bug。
- **验证/基线**：实现方 10 logs：P55 **1/0 PASS 21.07s（pkg 21.371s）**；旧回归（P54×5+auto merge+awaiting merge+P2 WorkMerge）**8/23 PASS 44.655s**；全量 UI **216/382 PASS 23.645s**；cmd **7/6 PASS 0.406s**；vet(ui/workbench/cmd/coagents/cmd/coagents-cli)/build/gofmt/diffcheck/compile exit0。主控 final：P55 **1/0 PASS 28.45s（pkg 29.477s）**；旧回归 **8/23 PASS 62.232s**；全量 UI **216/382 PASS 25.370s**；cmd **7/6 PASS 1.029s**；vet/build/gofmt/diffcheck/compile exit0。全量 workbench `lead-workbench-full-final.log` **171 顶层 PASS/0 FAIL/0 SKIP（337 子测 PASS），833.527s，exit0**（Round54 既有 170 + Round55 新增 1；最终树单次全绿；P55 在 full 中 19.04s）。基线 `p55-tests-only.patch` **21059B/1 header**（仅新测试）→ detached `2678747` apply 并 `^TestP55` → **PASS 35.75s（pkg 36.790s，exit0）**；**因生产代码零改动，新旧树生产相同，此基线不是行为对照**（仅验证测试文件可独立应用/运行，无 old-tree build failed）。
- **审核/残余**：task-148 独立只读审核 **通过（0C/0I），无阻塞 Minor，仅 5 条可选建议/文档口径**（独立 P55 1/0 PASS 24.59s；10 logs 初核一致；无生产/旧测改动）：①可选加强 merge 两父=BaseOID/ApprovedSHA；②复开后可再查 package/M3 View；③注释口径需明确整树重渲染非生产 ticker；④200ms sleep 可换轮询；⑤边界如实写。采纳①与③：两父断言加强 + 注释改为“重跑同一真实构造函数（整树重建）模拟 ticker 刷新触发，生产为 400ms ticker 增量”；task-149 对两处 Δ（**463 行，+463/-0，仅注释+3 行断言**）复核 **通过（0C/0I）**。未采纳/保留：复开后未再查 package/M3 View（已有 Engine/Backend 覆盖）、200ms 静默（非重跑断言可接受）。残余边界：无真实 OS 窗口/截图/人工桌面验证、无真实模型/CLI/driver/网络、无真实 400ms ticker/生产 `buildM3DesktopView` 路径、无 `SetWindowWidth`/OS 事件循环、仅 1024×768 单包单 coder、复开同进程非跨进程重启；仍无**自动 finish**、Engine 侧并发窗口未确定性注入、非在飞阻断类仅 helper 矩阵；旧残余（main=auto、自动 analyst 终验、ContinueRun 可选、LocalEngine 导出 API 边界、内置高级编辑、approval ask、ID/scope、local 角色配置、真实产品门 BLOCKED、Round39 auto 自动完成仅 CLI、Round46/47/48、Round53 原生对话框真机等）仍在。详见 HANDOFF §15.49。最终计数：code/test 1 file +463/-0；docs 3 files +35/-3；总 4 files +498/-3。
- **证据**：`E:\Project2026\coagents-real-evidence\round55-m3-real-chain\`（10 个实现方日志：`round55-workbench-p55.log`、`round55-workbench-regressions.log`、`round55-internal-ui-full.log`、`round55-cmd-coagents.log`、`round55-go-vet.log`、`round55-go-build.log`、`round55-gofmt.log`、`round55-diff-check.log`、`round55-compile.log`、`round55-go-env.log`；主控/基线 11 日志 + patch：`lead-vet-final.log`、`lead-build-final.log`、`lead-gofmt-final.log`、`lead-diffcheck-final.log`、`lead-compile-final.log`、`lead-ui-full-final.log`、`lead-cmd-coagents-final.log`、`lead-workbench-p55-final.log`、`lead-workbench-regressions-final.log`、`lead-baseline-p55.log`、`lead-workbench-full-final.log`、`p55-tests-only.patch`）。终核时 **22 文件 = 21 logs + patch**；提交/推送后 28 文件（+6 commit/push 日志）。
- **终核**：task-150 首次终核 **不通过**（唯一阻塞：docs-only 三处 Round55 最终计数误写；0C/0I，无代码/测试/证据问题）；已修正为 docs +35/-3、总 +498/-3 并删无日志佐证的失败括注；task-151 复核 **通过（0C/0I）**。

---

## 69. Round 56：M3 本地只读后端显著引导（BackendKind + 精确 engine 启动命令 + “复制启动命令”；只读引导不自动切换/不改默认后端/不发送 Engine 命令）

- **目标/范围**：默认 `coagents` 仍是 LocalEngine；此前 M3 只在角色团队卡文案提“当前后端只读（LocalEngine）…仅 engine 后端支持”，没有全局说明、没有如何启动 engine 后端。本轮在**真实 LocalEngine** 的 M3 右侧 ScrollView 顶部加只读引导卡：说明本地只读能力边界、精确 engine 启动命令、“复制启动命令”按钮。**纯只读引导+复制命令：不 relaunch/不自动切换/不改默认后端/不发送 Engine 命令/不改 LocalEngine 功能**；engine 后端/未知/旧/测试 fake 不显示。生产仅改 `internal/ui`（engine_bridge/m1/m3/mygo + 新 helper 24 行）与 `internal/workbench/backend.go` 1 行；未改 Engine/CLI/cmd/go.mod/go.sum/默认后端；旧测试未改。
- **BackendKind（只读显示元数据）**：`ui.Projection.BackendKind`（`local`=LocalEngine、`engine`=workbench.Backend、`""`=未知/旧/测试 fake）；`ui.View.BackendKind`、`M3View.BackendKind` 复制；`LocalEngine.Projection()` 在返回副本上置 local（不写回内部 `e.proj`）；`workbench.Backend.Projection()` 置 engine；不参与业务/路由/命令；全生产仅这两处真实 Projection 生产者，fake 零值→隐藏引导。
- **引导/命令（`m3_local_backend_guidance.go` + `renderM3Root`）**：仅 `v.BackendKind=="local"` 在右侧 ScrollView 顶部（header 后、当前工作区/Notice 前）渲染 `ant.Card("当前为本地只读后端（LocalEngine）", ...)`：`可打开工作区与本地使用，但不支持配置角色、为角色添加多个本机 CLI 实例或运行 engine 后端的多角色协同。` + `完整协作请退出本窗口后，在终端用 engine 后端启动（需要已校准的可用本机 CLI）。` + `engine 后端启动命令：` + 命令；`复制启动命令` 仅 `actions.CopyEngineLaunch != nil` 才渲染；不出现“完成本次运行/自动切换/已切换/自动重启”。1024×768：标题/说明/命令/按钮在窗内且先于当前工作区，发送贴底、取消运行/新建会话可达。`m3EngineLaunchCommand(v)` 仅 local 返回：基础 `coagents -backend engine`；`strings.TrimSpace(v.Workspace)!=""` 且不含 `"`/CR/LF 时追加 ` -dir "<原始 workspace>"`（不 Clean/不 trim 输出/不转义反斜杠；保空格、尾斜线）；空/纯空白/含引号或换行→仅基础命令。与 cmd `-backend`/`-dir` 真 flag 相符；`-dir` 假设 `coagents` 在 PATH 且当前 LocalEngine 窗口已退出（单实例锁）。**仅常规路径（空格/反斜杠）可复制粘贴；未处理 cmd `%`/`!`、PowerShell `$`/反引号、cmd.exe 尾反斜线+闭合引号解析**，不称任意特殊路径安全。
- **复制（`M3Actions.CopyEngineLaunch`、`M3Controller.CopyEngineLaunchCommand()`）**：`defaultM3Actions` 仅 c!=nil 且未自定义时注入；点击时懒 `ensureClipboard(mygoClipboardWriter)`（仅 clipboard nil 时安装；真实 writer 既有 `App.IsReady` fail-fast；测试注入内存 writer）；自定义回调保留。`CopyEngineLaunchCommand()` 重读 fresh `c.View()`：非 local→Notice 明确拒绝且零剪贴板；cmd 空→防御拒绝（local 公共路径不可达）；nil writer→明确“未配置剪贴板写入器，未复制 engine 启动命令”；写失败→`recordNotice(fmt.Errorf("写入剪贴板失败，未复制 engine 启动命令: %w", err))`；成功仅设 local Notice `已复制 engine 启动命令（%d 字节）：请退出本窗口后在终端运行。`；不 SendCommand、不改草稿/会话/投影/不写 prompt 复制记录（CopiedPrompt 不变）。
- **测试**：新 UI `m3_local_backend_guidance_test.go` **553 行，5 顶层/30 子测（30 含 3 个 t.Run 分组父节点，叶用例 27）**：helper 11 子（空格/反斜杠/尾斜线/首尾空格不 trim/空/空白/引号/LF/CR/engine/空/other）；传播 4 子（local/engine/空 + 真实 LocalEngine 返回副本不污染内部）；真实 LocalEngine+真实 `OpenWorkspace`+1024 真 Tester+default actions 点击复制（全部引导文字/命令/按钮在窗内、先于当前工作区、发送贴底、旧控件可达、无误导词；写内存剪贴板恰一次精确命令+Notice exact；草稿/投影/除 Notice 外 View 不变）；隐藏/无动作 5 子（engine/空即使传 copy 回调也零显示/零调用/零命令；local 无 action 无死按钮；注入 copy 点击恰一次零命令）；controller 7 子（成功/重复/写失败 `errors.Is`+`%w`/nil writer/非 local 零写入/fresh view 改 kind 与 workspace/默认注入+自定义保留+c nil）。新 WB `p56_backend_kind_test.go` **53 行，1 顶层/0 子**：真实 OpenEngineApp Backend Projection/View=engine、真实 LocalEngine local、Close+锁探针。旧测试/P55/P54/P52 未改。
- **验证/基线**：实现方 12 logs：UI P56 **5/30 PASS 1.864s**；WB P56 **1/0 PASS 2.719s**；UI targeted **135/322 PASS 56.212s**；全量 UI **221/412 PASS 119.026s**（R55 216/382 +5/+30）；WB 回归 **10/29 PASS 162.366s**（P55 50.88s+P54×5+P52 WorkMerge×3+P2 WorkMerge）；cmd **7/6 PASS 1.357s**；vet(ui/workbench/cmd/coagents/cmd/coagents-cli)/build/gofmt/diffcheck/compile exit0；`round56-go-env.log` local/0/off。主控 final：vet/build/gofmt/diffcheck/compile exit0；UI P56 **5/30 PASS 3.339s**；WB P56 **1/0 PASS 13.625s**；全量 UI **221/412 PASS 67.664s**；cmd **7/6 PASS 1.596s**；全量 workbench 首轮（疑似环境 Git 瞬态噪声，根因未最终定位）`lead-workbench-full-final-attempt1-git-noise.log` **170 顶层 PASS/2 FAIL/0 SKIP（子测 336 PASS/1 FAIL），754.292s，exit1**：P55 的 UI `OpenWorkspace` 预检被 Git 瞬态失败误报“非 Git 工作区”；`TestBackendP7IndependentMembersMergeBothThroughM3` helper 实测 `out=error launching git:`（同测试另一子测随后 PASS）。隔离复跑：`lead-workbench-p55-isolated-after-git-noise.log` **1/0 PASS 18.49s**、`lead-workbench-p7indep-isolated-after-git-noise.log` **1/2 PASS 72.37s**。**重跑 attempt2** `lead-workbench-full-final-attempt2-git-noise.log` **171 顶层 PASS/1 FAIL/0 SKIP（子测 336 PASS/1 FAIL），812.012s，exit1**：仅 `TestP3FirstInputRejectsPendingOrUncertifiedBeforeFreeze` 的 `open-workspace` 被 Backend `checkGitWorktree` 判“非 Git 工作区”；同轮 P55/P56/P7Independent 均 PASS；隔离复跑 `lead-workbench-p3-isolated-after-git-noise.log` **1 顶层/7 子 PASS 19.70s**。**第三次全量（运行时设置 GOMAXPROCS=4，未落日志）** `lead-workbench-full-final.log` **172 顶层 PASS/0 FAIL/0 SKIP（337 子测 PASS），1405.150s，exit0**（Round55 既有 171 + Round56 新增 1；**最终树第三次全量整轮全绿**；P56 在 full 中 0.69s；同轮 P55 27.96s、P3 24.04s、P7Independent 150.47s 均 PASS）。三轮日志均保留、不隐瞒失败；本轮未修既有 UI 单次预检/Backend `checkGitWorktree` 对 Git 瞬态失败的脆弱性（失败随全量运行而变、健康 repo 隔离复跑通过；Backend 虽有非 128 重试但 CombinedOutput 噪声/launch failure 仍可能误报；根因未最终定位），记 Round57 待办（Round57 §70 已做校验层修复：共享 CheckGitWorktree/瞬态分类/重试/三处接线；未复现或最终定位噪声根因，P7 测试 helper 与测试夹具原生命令不在其覆盖，见 §70）。基线 `p56-tests-only.patch` **26137B/2 headers**（仅 2 新测试）→ detached `1e577b5` apply → `lead-baseline-ui.log`/`lead-baseline-workbench.log` 均 **`[build failed]` exit1**（旧树缺 `View.BackendKind`/`Projection.BackendKind`/`m3EngineLaunchCommand` 等新 API，**非行为对照**：旧树无法编译执行，0 测试运行；旧行为回归由最终树旧测与审核复跑覆盖）。
- **审核/残余**：task-153 独立只读审核 **通过（0C/0I）**，无阻塞 Minor，仅 5 条可选建议/边界/口径（独立 P56 UI **5/30 1.322s**、WB **1/0 3.184s**、旧布局子集 5/5 0.863s；12 logs 一致、旧测未改）；可选未采纳/保留：①`ensureClipboard` 默认安装分支未单测；②空命令防御分支未单测（公共路径不可达）；③`defaultM3Actions(nil, M3Actions{custom})` 未显式测；④Tester 点击后未再 Frame 断言成功 Notice；⑤真实 Tester 未单独断言 header Y 在引导前；shell 元字符/尾反斜线 quoting 边界与 PATH/退出窗口假设见上。**只读引导+显示/复制命令：不自动切换后端、不 relaunch、不改默认后端、不发送 Engine 命令、不改 LocalEngine 能力**；未从复制命令实际启动真实校准 engine 后端、未验证真实系统剪贴板/真 OS 窗/人工桌面，`cmd==""` 与路径特殊字符未验。旧残余（无自动 finish、main=auto、自动 analyst 终验、ContinueRun 可选、LocalEngine 导出 API 边界、内置高级编辑、approval ask、ID/scope、local 角色配置、真实产品门 BLOCKED、Round39 auto 仅 CLI、Round46/47/48、Round53 原生对话框真机、Round55 无真实 OS 窗/真 ticker/真模型/跨进程等）仍在。详见 HANDOFF §15.50。最终计数：code/test 8 files +704/-2；docs 3 files +34/-3；总 11 files +738/-5。
- **证据**：`E:\Project2026\coagents-real-evidence\round56-local-engine-guidance\`（12 个实现方日志：`round56-ui-p56.log`、`round56-workbench-p56.log`、`round56-ui-targeted.log`、`round56-internal-ui-full.log`、`round56-workbench-regressions.log`、`round56-cmd-coagents.log`、`round56-go-vet.log`、`round56-go-build.log`、`round56-gofmt.log`、`round56-diff-check.log`、`round56-compile.log`、`round56-go-env.log`；主控/基线 17 日志 + patch：`lead-vet-final.log`、`lead-build-final.log`、`lead-gofmt-final.log`、`lead-diffcheck-final.log`、`lead-compile-final.log`、`lead-ui-p56-final.log`、`lead-workbench-p56-final.log`、`lead-cmd-coagents-final.log`、`lead-ui-full-final.log`、`lead-baseline-ui.log`、`lead-baseline-workbench.log`、`lead-workbench-full-final-attempt1-git-noise.log`、`lead-workbench-p55-isolated-after-git-noise.log`、`lead-workbench-p7indep-isolated-after-git-noise.log`、`lead-workbench-full-final-attempt2-git-noise.log`、`lead-workbench-p3-isolated-after-git-noise.log`、`lead-workbench-full-final.log`、`p56-tests-only.patch`）。终核时 **30 文件 = 29 logs + patch**；提交/推送后 36 文件（+6 commit/push 日志）。
- **终核**：task-154 首次终核 **不通过（0C/1I）**，唯一 Important 为 docs-only 三处把旧树 `[build failed]` 基线误写“属行为对照/行为对照”；已改为“**非行为对照**：旧树无法编译执行，0 测试运行；旧行为回归由最终树旧测与审核复跑覆盖”，并采纳可选口径（疑似环境 Git 瞬态噪声/根因未最终定位、子测 30 含 3 个分组父节点/叶 27、GOMAXPROCS=4 为运行时设置未落日志）；task-155 极小确认 **通过（0C/0I）**。

---

## 70. Round 57：Git 工作树校验瞬态鲁棒性（共享 `worktree.CheckGitWorktree`；stdout/stderr 分离、噪声容忍、确定性非 Git vs 无法校验、3 次退避；接 UI OpenWorkspace / LocalEngine / Backend）

- **目标/范围**：Round56 全量 workbench 三轮暴露 Windows 高负载下 Git 校验瞬态脆弱性（P7 helper 明确 `error launching git:`；P55 UI 单次预检误报“非 Git 工作区”未打开；P3 Backend `checkGitWorktree` 的 `CombinedOutput`/非 128 重试被噪声/launch failure 误判非 Git）；隔离复跑均通过，根因未最终定位。本轮**只改校验层**：新增共享 `internal/worktree/git_worktree_check.go`，统一 UI `Controller.OpenWorkspace`、LocalEngine `openWorkspace`、workbench `checkGitWorktree` 三处；对已覆盖的非确定性失败（launch error/非 128 退出/err nil 空或怪输出）不再误报非 Git/git init，确定性非 Git 沿用旧“非 Git 工作区/git init”文案，持久 Git 执行/输出异常明确“无法校验 Git 工作区”可重试；不自动 git init、不伪造成功、失败不改状态。**未改 Engine/CLI/cmd/go.mod/默认后端/旧测试**（除 `reopen_test.go` 重试 helper 适配）。仅校验层鲁棒性：不宣称复现/消除 Windows 高负载 Git 瞬态，根因未最终定位。
- **共享 helper（`internal/worktree/git_worktree_check.go` 117 行，仅标准库）**：导出 `ErrNotGitWorktree`（确定性非 Git）、`ErrGitCheckFailed`（无法校验）、`CheckGitWorktree(path)`；`newGitWorktreeProbeCommand` = `git -C <path> rev-parse --is-inside-work-tree`，Env 追加 `GIT_OPTIONAL_LOCKS=0`；`defaultGitWorktreeProbe` 独立 `bytes.Buffer` 分捕 stdout/stderr（stderr 噪声不参与判定）；成功 = `err==nil` 且 stdout 有行 `TrimSpace=="true"`（容忍 stdout 噪声行/stderr 噪声，不要求 stderr 空）；确定性非 Git = `*exec.ExitError` 退出码 128 或 `err==nil` 有 false 无 true（立即）；其它（launch error/非 128 退出/err nil 空或怪输出）最多 3 次、退避 100ms/200ms，耗尽 `fmt.Errorf("%w: %s（3 次尝试：err=…；stderr=…；stdout=…）", ErrGitCheckFailed, path)`（摘要截断 140/100/100 runes，空 `<空>`；两类 `errors.Is` 可判且不互相 wrap）；unexported `gitWorktreeProbe`/`gitWorktreeRetrySleep` 注入，默认真实 probe/`time.Sleep`，测试不并行、`t.Cleanup` 恢复；只读 rev-parse，不 git init/写 index。
- **三处接线/文案**：UI `m1.go` 包级 `checkWorkspaceGitWorktree = worktree.CheckGitWorktree`；`Controller.OpenWorkspace` 保持 TrimSpace/空路径/`os.Stat` 目录校验顺序后调用（删原单次 exec）：确定性→旧 Notice `非 Git 工作区：<path>。请先在该目录手动运行 git init 后再打开（Coagents 不会代为执行 git init）。`；其它→`无法校验 Git 工作区：<path>（<err>）。未打开工作区；请重试或检查 Git 是否可用。`（不含非 Git/git init）；均本地 Notice/return nil/零 SendCommand/旧 Workspace、ActiveSession、群聊、草稿、投影保留；nil→清 Notice 如旧发 `open-workspace`。LocalEngine `engine_bridge.go` `openWorkspace` 同 hook（删原 exec）：确定性→旧 `非 Git 工作区：<path>（请手动运行 git init）`；其它→`无法校验 Git 工作区：<path>（<err>）`；nil 后才改 Workspaces/Recent/会话。Backend `control.go`：`gitWorktreeCheckFn = worktree.CheckGitWorktree` 薄包装（删旧 CombinedOutput/重试与 `os/exec`）：确定性→旧 `workbench: 非 Git 工作区：<path>（请先在该目录手动运行 git init，Coagents 不会代为执行 git init）`（不再附 stderr 细节）；其它→`workbench: 无法校验 Git 工作区：<path>（<err>）；未修改任何状态，请重试或检查 Git 是否可用。`；`validateWorkspaceDir` Stat→IsDir→check 顺序不变，openWorkspace/newSession 共用；274–282 注释已更新为共享 helper 语义。旧测试适配仅 `internal/ui/reopen_test.go` `submitOpenWorkspace`（+3/-1）：外部 15s 重试允许“非 Git 工作区”或“无法校验 Git 工作区”，其它错误立即 Fatal；未弱化其它断言；M3 Notice 链与既有非 Git 测试未改仍 PASS。
- **新增测试**：`internal/worktree/git_worktree_check_test.go` **297 行/2 顶层/13 子**（真实 `*exec.ExitError`：Windows `cmd.exe /c exit N`/Unix `sh -c exit N`）：11 情形矩阵（首次 true；true+stderr R6016；stdout 噪声+true；launch error→true 2 次 sleep[100ms]；exit1→true；持久 generic 3 次 sleep[100ms,200ms]→`ErrGitCheckFailed` 非 ErrNotGit+path/3 次/底层 err/stderr/stdout；exit128 1 次无 sleep；err nil false 1 次；err nil 空/怪各 3 次→ErrGitCheckFailed；瞬态后 128→2 次 ErrNotGit；怪 stdout 后 true→2 次成功）+ probe Args/Env 契约 + 真实 `git init` 仓库/普通目录冒烟。`internal/ui/p57_workspace_git_check_test.go` **371 行/3 顶层/6 子**：M3 瞬态→Notice“无法校验 Git 工作区”/path/重试/Git/3 次/launch detail、无“非 Git/git init/不会代为”、零命令、投影/旧 Workspace/ActiveSession/chat/draft/WorkspaceGroups/除 Notice 外 View DeepEqual；确定性→旧 Notice 非 Git/path/git init、无“无法校验”、零命令旧状态保留；先瞬态后成功→第二次恰 1 条 `open-workspace{Workspace:dir}`、Notice 清空、新 workspace/草稿/Groups；Controller 直调瞬态 Notice/无误导/零命令/投影不变；LocalEngine 3 子（瞬态 error/不含误导/投影不变；确定性旧 error/投影不变；hook nil→真实建 Workspace/会话）。`internal/workbench/p57_git_worktree_internal_test.go` **186 行/1 顶层/5 子**：validate 瞬态/确定/nil/缺目录 Stat 先失败且 hook 0 次；真实 `newCacheTestBackend` `Backend.Submit(open-workspace)` 瞬态与确定两轮分类正确、`Projection` DeepEqual、未追加 Workspaces、未建 `.git`。
- **验证/基线**：实现方 13 logs：worktree P57 **2/13 PASS 0.767s**；UI P57 **3/6 PASS 0.389s**；WB P57 **1/5 PASS 1.344s**；UI targeted **133/298 PASS 11.319s**；全量 UI **224/418 PASS 19.272s**（R56 221/412 +3/+6）；WB 回归 **15 顶层/37 子 PASS 123.555s**（P57+P55+P56+P54×5+P3FirstInput×2+P2 3 项+OpenEngineApp+P7Independent）；cmd **7/6 PASS 1.010s**；vet(worktree/ui/workbench/cmd/coagents/cmd/coagents-cli)/build ./.../gofmt/diffcheck/compile exit0；go-env local/0/off。主控 final：vet/build/gofmt/diffcheck/compile exit0；worktree P57 **2/13 0.851s**；UI P57 **3/6 0.418s**；WB P57 **1/5 1.116s**；cmd **7/6 0.443s**；全量 UI 首轮 `lead-ui-full-final-attempt1-git-noise.log` **223 顶层 PASS/1 FAIL（子 418 PASS），24.294s，exit1**：唯一失败 `TestM3LocalEngineClaimsDisableRetryAndRework` 夹具 `initGitRepo` 单次 `git init` 报 `fork/exec D:\Install\Git\bin\git.exe: Access is denied.`（测试前置原生命令，未走 Round57 helper/生产校验）；保留失败后重跑 `lead-ui-full-final.log` **224 顶层/418 子 PASS 24.720s exit0**（运行时 GOMAXPROCS=4、未落日志）。基线 `p57-tests-only.patch` **35906B/4 headers**（三新测试 + reopen helper 适配）→ detached `488f033` apply → worktree/UI/WB 均 **`[build failed]` exit1**（旧树缺新 API/hook/sentinel；**非行为对照**：旧树无法编译执行，0 测试运行；旧行为回归由最终树旧测与审核复跑覆盖）。**全量 workbench**（运行时 GOMAXPROCS=4、未落日志）：首轮 `lead-workbench-full-final-attempt1-timing-noise.log` **172 顶层 PASS/1 FAIL/0 SKIP（子测 342 PASS/0 FAIL），1667.017s，exit1**——唯一失败 `TestRunEngineTurnAwaitingMergeMultiPackageDependsChain` 在重负载全量下固定 30s deadline 超时（37.07s context deadline exceeded；WP-1 已 passed、WP-2 仍 running；`p7_cli_test.go:600`），失败点不在校验层（open-workspace 已通过），超时发生在多包 awaiting-merge 等待段；隔离复跑 `lead-workbench-multipkg-isolated-after-timeout.log` **1 顶层/0 子 PASS 17.11s（包 18.235s）exit0**。保留失败日志后重跑 attempt2 `lead-workbench-full-final.log` **173 顶层 PASS/0 FAIL/0 SKIP（子测 342 PASS/0 FAIL/0 SKIP），917.771s，exit0**（最终树整轮全绿；P57 8.79s、P55 24.20s、P56 0.60s、P3FirstInput 6.43s、P7Independent 80.86s、AutoMerge 20.05s、MultiPackage 13.83s 均 PASS）。
- **审核/残余**：task-157 独立只读审核 **通过（0C/0I）**，无阻塞 Minor（独立复跑 worktree 2/13 0.823s、UI 3/6 0.416s、WB 1/5 1.776s；UI 旧回归 4 顶层/2 子 2.489s、WB 旧回归 2 顶层 5.793s 全 PASS）；可选/残余：①exit128 是 Git 通用 fatal 码（坏 config/dubious ownership/不存在目录也 128），未按 stderr `not a git repository` 细分；Backend 确定性分支不再附 stderr 细节，LocalEngine 无 Stat 仍按 128→旧非 Git 文案。②stdout 同时 true+false 时 hasTrue 优先成功，未测矛盾输出。③probe 无 context timeout（旧行为），UI 在 `m1.mu` 内 3 次退避约 300ms。④default probe 分离仅真实正常 smoke 覆盖，detail 截断/`<空>` 未单测；真实 smoke 单次 `git init` 仍可能遇 Access denied（本轮 UI 全量首轮夹具 `initGitRepo` 实测）。⑤P7 测试 helper `p7eGitOut` 的 `error launching git:` 与原始测试夹具 `git init` 不在本轮生产校验范围、未修；注入 probe 覆盖分类/重试，未实机复现 Windows 高负载 Git 瞬态，根因未最终定位；⑥全量 attempt1 的 `TestRunEngineTurnAwaitingMergeMultiPackageDependsChain` 固定 30s deadline 在重负载全量下超时（隔离复跑 17.11s PASS），失败点不在校验层（open-workspace 已通过），超时发生在多包 awaiting-merge 等待段，旧测试固定 deadline 对负载敏感属既有残余、未改该旧测试。**只改校验层：不自动 git init、不伪造成功、失败不改状态；未改 Engine/CLI/cmd/默认后端/其它业务**。旧 H219/H245 已加 Round57 指针，H1740/D1201/M79 的 Round57 待办已更新为本轮校验层修复与未覆盖范围。旧残余（无自动 finish、main=auto、自动 analyst 终验、ContinueRun 可选、LocalEngine 导出 API 边界、内置高级编辑、approval ask、ID/scope、local 角色配置、真实产品门 BLOCKED、Round55 无真实 OS 窗/真 ticker/真模型/跨进程等）仍在。详见 HANDOFF §15.51、m3 Round57。最终计数：code/test 8 files +1007/-45（4 tracked 修改 +36/-45 + 4 新文件 971 行）；docs 3 files +43/-5；总 11 files +1050/-50。
- **证据**：`E:\Project2026\coagents-real-evidence\round57-git-worktree-validation\`（实现方 13 日志：`round57-worktree-p57.log`、`round57-ui-p57.log`、`round57-workbench-p57.log`、`round57-ui-targeted.log`、`round57-internal-ui-full.log`、`round57-workbench-regressions.log`、`round57-cmd-coagents.log`、`round57-go-vet.log`、`round57-go-build.log`、`round57-gofmt.log`、`round57-diff-check.log`、`round57-compile.log`、`round57-go-env.log`；主控/基线 17 日志 + patch：`lead-vet-final.log`、`lead-build-final.log`、`lead-gofmt-final.log`、`lead-diffcheck-final.log`、`lead-compile-final.log`、`lead-worktree-p57-final.log`、`lead-ui-p57-final.log`、`lead-workbench-p57-final.log`、`lead-cmd-coagents-final.log`、`lead-ui-full-final-attempt1-git-noise.log`、`lead-ui-full-final.log`、`lead-baseline-worktree.log`、`lead-baseline-ui.log`、`lead-baseline-workbench.log`、`lead-workbench-full-final-attempt1-timing-noise.log`、`lead-workbench-multipkg-isolated-after-timeout.log`、`lead-workbench-full-final.log`、`p57-tests-only.patch`）。终核时 **31 文件 = 30 logs + patch**；提交/推送后 37 文件（+6 commit/push 日志）。
- **终核**：task-158 最终 docs/证据终核 **通过（0C/0I）**（三份新节/31 文件引用/全量 attempt2 173 顶层·342 子 PASS+attempt1 失败与隔离+UI 重跑 224/418+baseline 非行为对照/计数/旧指针全部核真）；采纳其 4 条可选口径微调（H245 限定非确定性异常与确定性 exit128/false 仍走旧文案、attempt1 失败点明确不在校验层、UI 重跑 GOMAXPROCS=4 未落日志、瞬态误报限定为已覆盖的非确定性失败）；task-159 极小确认 **通过（0C/0I）**。

---

*本文档随实现更新；变更先形成可审阅的规格差异，已定规则、验证证据与未来待议项分开。*
