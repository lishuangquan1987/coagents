# dsh 0.3.0-rc.4 help fixture

来源：本机 `dsh 0.3.0-rc.4 --help` 与 `dsh --profile headless --help` 只读输出，非模型运行证据。

采集方式（只读，不调用模型）：

- `dsh --version` → `0.3.0-rc.4`
- `dsh --help` → `help.txt`
- `dsh --profile headless --help` → `headless-help.txt`

用途：验证原生入口帮助文本解析与能力位判定。help 只能证明命令面声明了 `--json`、`--session-id`、`--permission-mode`、`--approval-policy` 等选项，不能证明真实模型可用、认证通过或沙箱 preset 已配置。

## `resume-session-not-found.example.jsonl`

**该文件是结构示例帧，用于 parser 单测，非实机回执。** 真实 `dsh 0.3.0-rc.4` 在会话不存在时实际输出为无顶层 `code` 的 `{"type":"error","message":"session \"...\" does not exist; omit --session-id to start a new Session"}` 加 exit 1（stderr 带 `dsh: session_not_found: ...`）。因此本驱动默认不会把真实 0.3.0-rc.4 的无 `code` 散文帧自动判为 `session-expired`（避免误冷启重放写请求，§8.2 fail-safe）；只有顶层结构化 `code` 属于受信集合（默认 `session_not_found`/`session_expired`，可由 `Config.SessionNotFoundCodes` 扩充）且处于 resume、非取消、非零退出时才归类为 `ErrSessionExpired`。
