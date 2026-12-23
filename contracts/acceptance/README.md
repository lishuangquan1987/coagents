# 验收台账

`coagents-acceptance` 验收体系区分「代码运行通过」与「真实模型/真窗/实装来源可信」两件事，二者缺一不可。

## 角色与信任边界

- **Worker / 普通测试**：只能在 `go test` 中执行测试代码或把原始产物写入自己可写的目录。Worker 写出的 `Case.State="PASS"`、`Observation.Source="real-entry"` 或伪造的 JSON **永远不被信任**。
- **独立受权采集/验收入口**：在独立运行者控制下，采集真实进程的原始 Go `-json` 输出、退出码、窗口/模型/安装原产物，并核对其哈希。若它实现了 `acceptance.SourceVerifier`（`VerifySource(obs, artifactRaw, testJSON) bool`）来验签或核验自己保管的可信记录，则可通过 `acceptance.NewCollectorState(trustedDir, verifier).CheckCase(...)` 判某 Case 是否满足产品门。
- **本地规则包 `internal/acceptance`**：只验证 `go test -json` 的完整父子树（无 `no test files`/`no tests to run`、无编译失败、每个节点均有 RUN→PASS、无 skip/fail、子测试 FAIL/SKIP 时父 PASS 不算过），以及原件 SHA256、OS、阶段、RunID、TestName 层级和新鲜度（默认窗口内且不超前 5 分钟）。

## 命令行用法

1. **纯检查（绝不执行外部命令，不调用模型、不开窗、不安装）：**
   ```sh
   go run ./scripts/acceptance-check -stage m1 -os windows
   ```
   默认 CLI 不注入任何「自称可信」的 verifier，因此缺独立受权核验时如实输出 JSON `{"state":"BLOCKED",...}` 并以非零码退出。
2. **显式采集（仅在用户授权并明确指定入口后执行）：**
   ```sh
   go run ./scripts/acceptance-check -capture -stage m1 -os windows -evidence <独立可信目录> -- go test -count=1 -tags=coagents_acceptance -run "^(TestAcceptanceM1RealEntry)$" ./internal/acceptance
   ```
   - 在 `<evidence>/<runID>/` 保存 `go-test.jsonl`（原始 `go test -json`）、`stderr.log` 和 `capture-record.json`（含命令 argv、退出码、原文件 SHA256、OS、Host、RunID）。目录已存在时拒绝覆盖。
   - 若命令退出码非零或 JSON 树未完整通过（含子测试 skip/fail），报告 `FAILED` 并保留原产物。
   - 即便命令退出 0 且测试全 PASS，此通用 CLI 也不会自行宣称 `real-entry/real-window/real-install` 已通过——因为测试可自己写 stdout，仍须独立受权 `SourceVerifier` 核验来源后才算 WAS_RUN / PASS。
