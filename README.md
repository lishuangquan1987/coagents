# Coagents

**本地优先的多角色编程智能体编排台** — 不登录、不注册、没有云端。打开一个工作区，把你本机已装好的编码 Agent CLI（v1：DeepSeek Harness）编成一支队伍，各自并行干活，审查不合格就带着意见打回重做。

> 状态：设计定稿阶段（Draft v0.1）。实现尚未开始，见 [路线图](#路线图)。

## 为什么是它

- **零账号**：打开即用。不登录、不注册、不做云端账号体系；模型凭证完全沿用各 CLI 自己的登录状态，Coagents 不读、不存 Key。
- **先开工作区，再建角色**：打开一个 Git 仓库 → 自动发现本机可用 agent → 三个内置角色（需求分析师 / 代码编写者 / 代码审核者）开箱可用。
- **角色是配置**：内置角色的提示词、沙箱、输出 schema 都能改，支持恢复默认，也支持自定义角色；改了哪版会记进运行记录。
- **并行有真隔离**：每个写角色独占一个 `git worktree` + 分支，审查只看 commit 快照，不靠提示词喊“别改同一个文件”。
- **打回闭环**：审查判定不通过时，用同一个会话续跑写代码角色（resume），它记得上一轮为什么那样写。
- **纯 Go 单二进制**：UI 用 [mygo-antdesign](https://github.com/lishuangquan1987/mygo-antdesign)，桌面三端（Windows / macOS / Linux），进程内编排引擎。

## 内置角色

| 角色 | 职责 | 权限 | 产出 |
| --- | --- | --- | --- |
| 需求分析师（主 Agent） | 澄清需求、写 `spec.md`、拆解工作包、终验 | 只读 | `spec.md` / `plan.json` / `questions.json` / `verdict.json` |
| 代码编写者 | 按 spec 与工作包实现，提交并自测 | 可写（自己的 worktree） | 分支提交 / `report.md` |
| 代码审核者 | 对照验收标准审 commit 快照 | 只读 | `review.json` |

## 它不是什么

云端托管、团队成员与权限审批、移动端、远程执行、远程 Agent 协议（A2A）、非 Git 工作区的并行、自带模型或自研 Agent 循环。都不是 v1 的目标。

## 路线图

- **M0** 设计文档与仓库骨架（当前）
- **M1** Agent 抽象接口 + DeepSeek Harness 原生适配器 + 探测 + 单角色跑通
- **M2** worktree 隔离 + 三角色 + 判定 schema + 打回 resume
- **M3** v1：并行工作包 + 桌面 UI（工作区 / 角色 / 运行）
- **M4** ACP 客户端，接入 ACP 生态的其他 CLI
- **M5** 三端打包、i18n、崩溃恢复

## 设计文档

完整设计见 **[docs/design.md](docs/design.md)**：产品原则、用户流程、架构、Agent CLI 接口与能力位、会话与 handoff 文件契约、worktree 隔离、角色系统、判定 schema、协议选型（ACP / A2A / MCP / AG-UI）、UI 与三端、待定问题与风险。

## 参与

项目处于早期，接口与提示词都会变。讨论请开 Issue；改动请先看设计文档 §16 待定项。

## 许可证

[MIT](LICENSE)
