# Agent CLI 发现与模型发现 设计规格

> 状态：已评审（2026-12-23）
> 范围：Coagents 首启扫描本机 agent CLI、持久化扫描结果、刷新重扫、手动补充、模型清单发现、角色页 agent + 模型两级选择。
> 关联：`docs/design.md` §5.1（启动与发现）、§7（Agent CLI 抽象接口）、§10（角色系统）、§13（UI）、§14（持久化）。本文档是对这些章节的修订与细化。

## 1. 目标与需求

1. **首次启动**软件后自动扫描本机已安装且受支持的 agent CLI，结果保存到全局配置。
2. 打开工作区时，直接从已扫描列表选择默认 agent；角色页可为每个成员选择 agent 与模型。
3. **角色选择时同时选择模型**：每个 agent 提供其配置的模型清单，默认为该 agent 的默认模型（空 = 跟随 CLI 自己的默认配置）。
4. 后续安装了新 agent，可点击**刷新**重新扫描。
5. 扫描不到的 CLI 支持**手动添加**兜底。

### 范围边界（v1）

- 内置注册表约 20 家 CLI（与 Codeg 支持名单对齐）。**全部可被发现并列出**，但 v1 只有 DeepSeek Harness 能真正驱动（原生适配器）；其余标「待接入」，M4 ACP 落地后接入。
- 发现引擎采用**方案 B**：每家适配器自带探测逻辑，注册表只存声明（候选命令名、补充目录、运行时要求、适配器类型），不承担探测执行。
- 非目标：在线更新注册表（方案 C 已否决）、文件监听自动检测安装变化、网络探测。

## 2. 架构

```
internal/agent/
  agent.go        # Agent 接口（Probe 签名按本规格修订）+ 新增 Discoverer 接口
  scan.go         # 扫描编排（薄层）：生成候选路径 → 逐家调 Probe → 写配置
  registry/
    builtin.toml  # go:embed 内置清单：每家 CLI 的声明
    registry.go   # 清单加载、与用户配置合并
  dsh/dsh.go      # DeepSeek Harness 完整适配器：Probe（--version + --help 能力位）+ Run
  stub/           # 通用「仅发现」适配器（单文件），按注册表条目实例化 ~19 份
```

### 职责划分

| 层 | 职责 | 不负责 |
| --- | --- | --- |
| `registry` | 声明：候选命令名、额外搜索目录、最低运行时（Node 版本等）、适配器类型（`dsh` / `stub-acp`） | 执行探测 |
| 适配器 `Probe` | 在候选位置定位可执行文件 → 跑 `--version` 解析版本 → 检查运行时依赖 → 模型探测 → 返回 `ProbeResult` | 写配置；dsh 适配器在 Probe 内一并做 `--help` 能力位探测（Caps 并入 ProbeResult，替代 design.md §7.1 原签名） |
| `scan.go` | 合并候选路径、按注册表逐家调 Probe、收集结果写 `agents.json` | 任何单家特判 |

### Discoverer 接口

与 design.md §7.1 原有的 `Agent.Probe(ctx) (Caps, error)` **合并为一个方法**（带 candidates），Caps 并入结果：

```go
// Discoverer 由适配器实现：报告自己能否被发现、在哪、什么版本、配了哪些模型。
// dsh 适配器在 Probe 内一并完成 --help 能力位探测，写入 Caps。
type Discoverer interface {
    // Probe 在候选位置中定位并验证本 CLI；candidates 由注册表声明 + PATH 扫描生成。
    Probe(ctx context.Context, candidates []string) (ProbeResult, error)
}

type ProbeResult struct {
    Found     bool
    Path      string      // 可执行文件绝对路径
    Version   string      // --version 解析结果
    RuntimeOK bool        // 运行时依赖满足（如 Node 版本）
    Status    AgentStatus // available | broken | pending-driver
    Models    []ModelInfo // 该 CLI 配置/可用的模型
    Caps      Caps        // 能力位；dsh 适配器填写，stub 为零值
    Err       string      // broken 时的错误摘要（不存凭证）
}

type ModelInfo struct {
    ID        string // 传给 CLI --model 参数的值（如 "deepseek-v3.2"）；空 = 默认
    Name      string // UI 显示名
    IsDefault bool   // 该 CLI 当前配置的默认模型
    Source    string // probe | static —— 探测所得 or 内置静态清单
}

type AgentStatus string

const (
    AgentAvailable     AgentStatus = "available"     // 可执行 + 版本可读
    AgentBroken        AgentStatus = "broken"        // 找到但 --version 失败/超时/解析失败
    AgentPendingDriver AgentStatus = "pending-driver" // 可用但 v1 无适配器，待 M4 接入
    AgentUninstalled   AgentStatus = "uninstalled"   // 上次扫描到、本次重扫未找到；条目保留供角色页提示
)
```

`uninstalled` 只出现在 agents.json 里（重扫时对消失条目的标记），不会由 Probe 返回。

- stub 适配器是一个通用实现，从注册表条目取参实例化，不是 19 个文件。
- stub 的 `Run()` 一律返回 `ErrNotSupported`（"该 CLI 的适配器在 M4 ACP 落地后接入"）；Engine 不会把工作派给它，UI 可列出它。

## 3. 扫描流程

### 3.1 首启自动扫描

```
启动 → 读 ~/.coagents/agents.json（不存在 = 首启）
     → 自动扫描：
        1. 生成候选路径：进程 PATH ∪ 系统级 PATH ∪ 注册表 knownDirs，去重
           - Windows：注册表 HKCU\Environment\Path + HKLM\...\Session Manager\Environment\Path
             （golang.org/x/sys/windows/registry，纯 Go 无 cgo）
           - macOS/Linux：SHELL -lc 'echo $PATH'（超时 3 秒，失败静默跳过）
        2. 固定并发度 4 个 worker，并行对注册表各条目调 adapter.Probe(ctx, candidates)
           ├─ 定位可执行文件（dsh / deepseek、claude、codex、gemini…）
           ├─ 跑 --version 解析版本（失败 → status = broken，记录 Err）
           └─ 模型探测（见 3.3）
        3. 全部结果写入 agents.json
     → UI 显示扫描进度，完成后进主界面
```

### 3.2 超时与跳过

- 单家 `--version` 探测 8 秒；单家模型探测 5 秒；全局扫描 60 秒软超时。超时的家标 broken（Err = 超时）。
- **运行时依赖不满足**（RuntimeOK = false，如需要 Node ≥ 22.19 而本机版本过旧）：不另设状态，视为 broken，Err 写明缺什么（如「需要 Node ≥ 22.19，当前 v20.2」）；该 agent 被选中运行时**直接报错并停止当前任务**，不降级续跑。
- 扫描页全程可**跳过**：跳过后扫描在后台继续，写完照样落盘，完成后 UI 通知。
- 扫完 0 家可用：照常进主界面，工作区页顶部提示「未发现任何可用 agent CLI，请检查安装或到设置页手动添加」。

### 3.3 模型探测

**v1 范围**：只有 dsh 做真实模型探测；stub 家族（其余 ~19 家）v1 统一只返回「默认」一项（不解析各家配置——各家格式不一，成本高且它们暂不可运行）。其余各家的真实模型探测（命令面 / 配置文件解析）列为下一步开发计划（见 §8）。

dsh 的模型探测优先级：

1. **命令面**：该 CLI 有 `models` 子命令或 `--list-models` 之类就跑它（5 秒超时；失败不算 overall 失败）。
2. **配置文件**：只读该 CLI 自己的配置目录（`~/.codex/config.toml`、`~/.claude/settings.json`、`~/.dsh/` 等）。只读、绝不写，跳过疑似凭证字段（apiKey、token 等），不读取不落盘不展示。
3. **静态清单兜底**：适配器内置该家已知模型清单（`builtin.toml` 每家一段），全部标 `Source: "static"`、`IsDefault: false`；另把探到的默认模型标 `IsDefault: true`。
4. **全失败**：`Models` 至少含一条 `{ID: "", Name: "默认（跟随 CLI 配置）", IsDefault: true}`，保证「默认模型」选项永远可用。

**去重合并**：命令面 / 配置文件探到的模型与静态清单里同 ID 的条目合并为一条，`Source` 升级为 `probe`；清单不重复列出同一 ID。

配置文件解析失败/字段缺失/编码异常：静默降级到下一优先级，不影响 CLI 本身的 available 状态。

### 3.4 缓存与失效

- 按现有设计「路径+版本」缓存。模型清单跟随整体缓存，刷新时对每个 agent 重探（用户可能改过配置而 CLI 未升级）。
- 不做文件监听；重新打开应用不自动重扫（用缓存），刷新仅手动触发。
- **条目消失**：重扫时某 agent 未再找到，条目**保留**在 agents.json 并标 `status: "uninstalled"`（不删除）。角色页提示「agent 已卸载」，run 启动校验依据此状态（见 §6）。

## 4. 数据

### 4.1 全局配置 `~/.coagents/agents.json`

```json
{
  "scannedAt": "2026-12-23T19:00:00+08:00",
  "agents": [
    {
      "id": "dsh",
      "path": "C:\\Users\\x\\AppData\\Roaming\\npm\\dsh.cmd",
      "version": "0.3.0-rc.4",
      "status": "available",
      "driver": "native-dsh",
      "models": [
        {"id": "", "name": "默认（跟随 CLI 配置）", "isDefault": true, "source": "probe"},
        {"id": "deepseek-v3.2", "name": "DeepSeek V3.2", "isDefault": false, "source": "static"}
      ]
    },
    {
      "id": "claude",
      "path": "C:\\Users\\x\\AppData\\Roaming\\npm\\claude.cmd",
      "version": "2.1.3",
      "status": "pending-driver",
      "driver": "stub-acp",
      "models": [{"id": "", "name": "默认（跟随 CLI 配置）", "isDefault": true, "source": "probe"}]
    }
  ],
  "manual": [
    {
      "id": "dsh-2",
      "path": "D:\\tools\\dsh.exe",
      "version": "0.3.0-rc.4",
      "status": "available",
      "driver": "native-dsh",
      "models": [{"id": "", "name": "默认（跟随 CLI 配置）", "isDefault": true, "source": "probe"}],
      "addedBy": "user"
    }
  ]
}
```

- `manual` 数组与自动扫描结果分开存储；手动条目刷新不清除。手动添加的「验证」= 对该路径运行一次完整 Probe（含模型探测），验证通过才入列表。
- **重扫范围**：刷新重扫只覆盖注册表自动条目；手动条目保持缓存，仅可在设置页对它单独「重新探测」。
- **id 唯一化**：手动添加的条目若 id 与已有条目冲突，自动加数字后缀（`dsh` → `dsh-2`、`dsh-3`…），保证 agents.json 内所有条目 id 唯一；角色 TOML 用这个唯一 id 绑定。设置页可删除手动条目（删除后引用它的角色按 §6「agent 消失」处理）。
- **疑似重复**：按「同一注册表条目类型、路径不同」判定，不按 id——手动 `dsh-2`（`D:\tools\dsh.exe`）与自动 `dsh`（npm 路径）并存时 UI 提示疑似重复，条目本身都保留。

### 4.2 角色配置（修订 §10.1 TOML）

```toml
[role]
agent = ""     # 空 = 工作区默认 agent；填 agents.json 里的 id
model = ""     # 空 = 该 agent 的默认模型（跟随 CLI 配置）；填 ModelInfo.ID

[[member]]
id = "coder-1"
agent = ""     # 可覆盖角色的
model = ""     # 可覆盖角色的
```

语义不变，但明确：`model` 是下拉选择的值，空 = 跟随 CLI 默认。

## 5. UI

### 5.1 首启扫描页（仅 agents.json 不存在时出现一次）

- 逐行显示：名称、版本、状态（✔ 可用 / 待接入 / 异常）、探测中/等待中。
- 每行状态实时更新（扫描是逐家进行的）。
- 底部「跳过」：进入主界面，后台继续扫描。

### 5.2 设置页「Agent」区块

- 列表每行：名称 | 版本 | 状态 | 模型数 | [重新探测]（单家，只重跑该家 Probe）。
- **uninstalled 条目也显示**（状态列标「已卸载」，可单独重新探测）；删除仅对手动条目提供。
- 底部动作条：[ 重新扫描全部 ]、[ 手动添加 Agent ]。
- 手动添加：填可执行文件路径 + 从下拉选 CLI 类型（来自注册表）→ 验证 → 入列表。

### 5.3 工作区页

- 打开工作区时的「默认 Agent」下拉：全部 agent（broken 置灰标状态；pending-driver 置灰标「待接入」）。
- 下拉旁刷新按钮 ⟳：重扫全部，扫完下拉即时更新。

### 5.4 角色页成员卡片（agent + 模型两级联动）

```
Agent: [ claude ▾ ]     （选项 = 全部 status != broken 的 agent）
Model: [ 默认（跟随 CLI 配置） ▾ ]   （选项随 Agent 切换联动；切换 agent 时模型重置为该 agent 默认）
```

- 静态清单来源的模型在 UI 标注「内置清单」，让用户知道这不是从 CLI 读到的。
- 选 pending-driver 的 agent 时立即提示「待 ACP 适配器（M4）接入」。
- **模型下拉置灰**：若该 agent 的 `Caps.ModelOverride = false`（不支持选非默认模型），模型下拉置灰，旁边一个 `?` 小按钮，点击显示原因说明（如「该 CLI 版本不支持按轮覆盖模型，将使用其默认配置」）。能力位未知的 agent（stub 家族）模型下拉同样置灰。

## 6. 错误处理与边界

| 情形 | 处理 |
| --- | --- |
| CLI 找到但 `--version` 失败/超时/解析不出 | status = broken，记 Err（"退出码 1" 或 "超时"），列表可见、绑定置灰，可单家重探 |
| 模型探测全失败 | 至少保留「默认」选项，UI 不阻塞 |
| 绑定的 agent 重扫后消失 | run 启动前校验：绑定失效的成员标「agent 已卸载」，该 run 拒绝启动并列出受影响成员；角色 TOML 不自动改写 |
| 绑定的 agent 为 uninstalled / 手动条目被删除 | 同上：run 拒绝启动，列出受影响成员 |
| 绑定的模型 ID 重扫后不在清单里 | 校验后回退为「默认」并告警；不拒绝启动（模型失效可用默认跑） |
| stub（待接入）被角色绑定 | 选择时提示；`Run()` 返回 `ErrNotSupported` 兜底 |
| GUI PATH 差异（终端有、应用没有） | 已通过合并系统级 PATH 缓解；Windows 基本覆盖，macOS/Linux 登录 shell 补齐 |
| 权限/安全 | 只读不写任何 CLI 配置；跳过疑似凭证字段；不读取、不保存、不展示 Key |

**数据路径**：agents.json 统一放在 `~/.coagents/agents.json`（用户已确认；不随平台数据目录变化）。

## 7. 对 docs/design.md 的修订清单

实施本设计时同步修订：

1. **§5.1**：扫描范围从"仅 dsh"扩为"注册表 ~20 家可发现、dsh 可驱动"；补充模型发现；补充系统级 PATH 合并；**三状态体系（已发现 / 待验证 / 上次失败）替换为本规格的 available / broken / pending-driver / uninstalled**（「待验证 / 上次失败」描述的是任务运行历史，由 run 记录表达，不再作为 agent 发现状态）。
2. **§7**：`Agent.Probe` 与新发现逻辑合并为一个带 candidates 的 `Probe(ctx, candidates) (ProbeResult, error)`（Caps 并入 ProbeResult）；新增 `Discoverer` 接口、`ModelInfo`、`AgentStatus`（available / broken / pending-driver / uninstalled）；新增 stub 适配器说明；§7.3 dsh 适配器补充"Probe 同时产出模型清单"。
3. **§10.1**：角色 TOML 改用 `[role]` 表格式（与规格 §4.2 一致）；`model` 字段语义明确为下拉选择值，空 = 跟随 CLI 默认。
4. **§13**：设置页增加 Agent 区块（列表/重扫/手动添加）；工作区页增加默认 agent 选择与刷新按钮；新增首启扫描页。
5. **§14**：数据目录新增 `agents.json`（全局 agent 清单与模型缓存）。
6. **§16 待定项**：新增第 9 条——各家 CLI 模型清单的具体探测方式（命令面/配置文件路径/静态清单内容）需逐家在实现期校准（与现有第 8 条 dsh 命令面校准同类）。
7. **README**：正文与路线图同步——"自动发现"扩为 20 家可发现列表（仅 dsh 可驱动），角色页支持 agent + 模型两级选择。

## 8. 里程碑归属

- **M1**：Discoverer 接口（合并后的 Probe）+ registry + dsh 适配器 Probe（含模型探测，v1 唯一做真实模型探测的适配器）+ scan.go（4 worker 并行）+ agents.json 读写 + coagents-cli 扫描子命令。
- **下一步（M1 后待排期）**：为 stub 家族逐家实现真实模型探测（命令面 / 配置文件解析 / 静态清单内容校准）——与 §16 待定项第 9 条联动。
- **M4 备注（避免误判）**：发现厂商 CLI ≠ M4 就能直接驱动。`claude` / `codex` 等厂商 CLI 本身不说 ACP，M4 驱动它们依赖独立的 ACP 适配器包（如 `@agentclientprotocol/claude-agent-acp`、`@agentclientprotocol/codex-acp`）。届时 Probe 需同时检查厂商 CLI 与其适配器包是否已装，缺适配器包时状态说明要指明缺的是哪一个。
- **M3**（v1 UI）：首启扫描页、设置页 Agent 区块、工作区默认 agent 下拉 + 刷新、角色页 agent + 模型联动选择。
- **M4**：stub-acp 家族转正为 ACP 适配器；发现层零改动。

## 9. 测试要点

- `scan.go`：候选路径去重、超时（可用假慢 CLI 脚本）、0 家可用提示。
- `scan.go`：4 worker 并发正确性（无竞态、结果顺序与注册表一致）、uninstalled 标记保留。
- dsh Probe：`--version` 解析、`--help` 能力位、模型探测四级降级。
- 模型去重：probe 与 static 同 ID 合并、Source 升级。
- stub Probe：按注册表条目定位、pending-driver 状态、`Run()` 返回 ErrNotSupported。
- agents.json：读写 round-trip、手动条目不被刷新清除、手动条目 id 后缀唯一化、手动条目可删除。
- 角色绑定校验：agent 消失拒启动、模型失效回退默认。
- 模型覆盖能力位：Caps.ModelOverride=false 时模型下拉置灰与原因提示。
- Windows：注册表 PATH 读取（HKCU/HKLM）、长路径、`.cmd` shim 处理。
