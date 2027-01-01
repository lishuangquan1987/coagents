# 真实三角色 × DeepSeek Harness 计算器 E2E — 验收记录与复跑手册

> 记录日期：2027-01-01（Asia/Shanghai）。本文件记录一次**真实产品路径**验收：用本机 DeepSeek Harness（DSH）CLI，三个内置角色各配 1 个 DSH agent，在全新 Git 工作区里完成一个命令行计算器需求分析 → 编码 → 审阅 → 自动合并 → 逐条 AC 自动终验 → main=auto 合回主分支 → run finished。**本轮只做真实 E2E 验收与文档/证据归档；未改 Coagents 生产源码或测试，也未继续权限、沙箱或 UI 切片。**

## 1. 验收结论（事实）

- 命令入口：`coagents-cli run -dir <repo> -role analyst -prompt <prompt.txt> -work auto -main auto -data-dir <engine-data> -scan=false -timeout 60m`（真实 `workbench.RunEngineTurn → OpenEngineApp → 真实 Engine → 真实 DSH 原生驱动`；非 fake/脚本 Runner、无手写 state、无手动 Git merge）。
- 结果：`run=ws-1-run-1`、`session=ws-1`，**CLI exit 0**，`outcome=completed state=finished steps=4`；**18:15:31.595 → 18:27:52.718（约 12 分 21 秒）**。
- 成员（工作区 `.coagents/roles/*.toml` 覆盖，每角色恰好 1 个成员，全部绑定本机 DSH `dsh-native-8ac93cae`，DSH 版本 `0.4.0-alpha.1`，`coagents-cli probe` 为 `available`/`HandshakeOK=true`）：
  - `analyst.dsh`（需求分析师，read-only）
  - `coder.dsh`（代码编写者，workspace-write）
  - `reviewer.dsh`（代码审核者，read-only）
- 真实时间线（本地时间 +08:00）：
  - 18:15:31 CLI/Engine 启动；18:15:38 analyst 开始。
  - 18:17:33 analyst 完成 `spec.md`（10653B，7 条 AC）与 `plan.json`（849B，单工作包 WP-1，`finalVerdict=true`，无阻塞 questions）；Engine 自动派发 WP-1（18:17:37）。
  - 18:17:41 coder 开始；18:21:06 完成 `calc.go`/`main.go`/测试/README；DSH 沙箱无法写链接 worktree 的 git 元数据，由既有 Engine 自动提交候选 `7f5ac90a5377e922d336003c7457ea403a068c8b`（author `Coagents Engine <coagents@engine.local>`）。
  - 18:21:10 reviewer 开始只读审阅；18:23:57 `review.json`：`verdict=pass`、`issues=[]`、覆盖 AC-1..AC-7（无 blocker/major/minor）。
  - 18:24:37 Engine 自动合并 WP-1 入 mission：`867fa33cfade8be8e5af5bf0395bbdabed9edac8`（parents `019a0638` + `7f5ac90`）；WP-1 `status=published`、`reviewPassed=true`。
  - 18:24:39 → 18:27:49 自动终验步骤 `step-final-verdict-ws-1-run-1`（analyst.dsh，`kind=continue`，`origin=new`，fresh session `session-afd37580-9623-4429-b0a1-9cdf127b7791`）：写出 `verdict.json`（2901B），**AC-1..AC-7 全部 `pass=true` + 非空证据，`overall=pass`**；digest `2d21ae84591b0f2bb3f96907aea88222ae74589ce019a4592fc4ef87804525e2`（与 verdict 文件 SHA256 一致，经权威 `ArtifactRecord` 校验）。
  - 18:27:52 main=auto 自动把 mission 合回 `main`：`316ff2a21db7a38916b640d992f18f142985e318`（parents `019a0638` + `867fa33`）；run `finished=true`/`needsHuman=false`；CLI 打印 `run=ws-1-run-1 session=ws-1 outcome=completed state=finished steps=4` + `main-merge=merged sha=316ff2a...`，exit 0。
- 全部 4 步（analyst initial、coder initial、reviewer review、analyst final verdict continue）`done`；唯一工作包 WP-1 `published`；审阅一次通过，本轮未触发 rework。
- 最终主分支：`main` HEAD=`316ff2a21db7a38916b640d992f18f142985e318`，工作树 clean；历史链 `316ff2a → 867fa33 → 7f5ac90 → 019a063`（merge parents 已核对）；`base..HEAD` 为 5 文件 +565/-8（`calc.go` +231、`calc_test.go` +139、`main.go` +36、`main_test.go` +66、`README.md` +101/-8），无 `.coagents` 被跟踪。
- 交付物（独立克隆，仅 `main` 单分支、无 remote、clean）：`E:\Project2026\coagents-real-work\calculator-e2e-20270101-181411\repo`。计算器为纯 Go 标准库的整数 CLI；独立主控验收 `logs/acceptance.log` overall=true：`gofmt -l .` 空、`go vet ./...` exit0、`go test -count=1 -v ./...` exit0；`go run . "1+2*3"`→7、`go run . "(1+2)*3"`→9 均 exit0；构建产物 **18 个合法表达式全匹配、16 个非法/错误表达式全部正确（stdout 空、中文 stderr、非零退出、无 panic）**；无参数/多参数 exit2；源文件全部无 BOM/UTF-8。持久克隆上 `go test -count=1 ./...` → `ok example.com/calculator 0.453s`。
- 独立核验：`logs/state-verify.log` **12 项断言全 True**（finished/needsHuman、finalVerdict requested/overall pass/digest==verdict SHA、verdict 7 项全 pass+非空证据、review pass/0 issues、plan finalVerdict=true 且单 WP-1、pkg published、main merge merged+SHA、4 步全 done、三角色三 DSH 成员、终验 session 与初始 analyst session 不同）；`logs/git-verify.log` **12 项断言全 True**（main HEAD/clean、merge parents、coder commit parent/author、main 树含 6 个计算器文件无 `.coagents`、持久克隆同 HEAD/main/clean、coder/mission worktree clean、三角色各恰好 1 个 DSH 成员）。

## 2. 证据与复跑材料位置

- 外部证据目录：`E:\Project2026\coagents-real-evidence\calculator-e2e-20270101-181411\`
  - `acceptance-summary.md`（总览；与交付位置 `acceptance-summary.md` 同文）
  - `prompt.txt`（真实任务输入原文）、`run-meta.txt`（环境/路径/角色配置指纹，不含密钥）
  - `roles/{analyst,coder,reviewer}.toml`（工作区角色覆盖，每角色 1 个 DSH 成员）
  - `logs/cli-run.log`（CLI 原始输出）、`logs/acceptance.log`（独立 Go 验收程序矩阵）、`logs/state-verify.log`、`logs/git-verify.log`
  - `run/engine-state.json`、`run/feed.jsonl`、`run/events.jsonl`、`run/meta.json`、`run/prompts/`、`run/handoff/`、`run/step-artifacts/`
  - `deliverable/`（计算器 6 个交付文件副本）
  - `scripts/calc_accept.go`、`scripts/verify_state.ps1`、`scripts/verify_git.ps1`（本次验收实际使用的检查脚本；硬编码本次临时/证据路径，复跑时按实际路径调整）
  - `evidence-manifest.txt`（文件字节/SHA256 清单，不含 manifest 自身）
- 持久计算器交付仓库：`E:\Project2026\coagents-real-work\calculator-e2e-20270101-181411\repo`（`main` HEAD=`316ff2a`）。
- 原始运行临时根（`%TEMP%\calculator-e2e-20270101-181411`）保留以便复核；其内容已复制到上述持久位置。

## 3. 复跑步骤（本机真实 DSH）

### 3.1 前置

- Windows，`git` 可用；Go 离线环境：`GOTOOLCHAIN=local`、`CGO_ENABLED=0`、`GOPROXY=off`。
- 本机 DeepSeek Harness 已安装并通过真实模型校准（`coagents-cli probe -path <dsh.cmd> -vendor dsh -json` → `Status=available`、`HandshakeOK=true`）；本机 DSH 实例 ID 由发现缓存给出（本次为 `dsh-native-8ac93cae`）。模型凭证沿用 DSH 自己的用户环境配置（本次由用户环境变量提供，运行命令中只注入进程环境，不打印、不落盘）。
- `COAGENTS_DSH_PERMISSION_MODES='read-only=read-only,workspace-write=workspace-write'`（DSH 角色沙箱的显式 preset 映射；不是本轮新做权限功能，仅使用既有启动配置）。
- 新建工作区建议放在 `%TEMP%` 或任何对当前登录用户继承 FullControl 的目录（Windows 上 DSH 沙箱写 worktree 需要；见 §4）。

### 3.2 新建计算器工作区

1. 建目录 `<root>\repo`、`<root>\engine-data`，在 `<root>\repo` 写入无 BOM 的 `go.mod`（`module example.com/calculator`、`go 1.22`）、初始 `README.md`、`.gitignore`（`.coagents/`）。
2. `git -C <root>\repo init -b main`，本地提交 `chore: initialize calculator workspace` 作为 base（本次 base=`019a0638f4ffb7763efcd6bfe0620f473015afdd`）。
3. 复制 `internal/roles/builtin/{analyst,coder,reviewer}.toml` 到 `<repo>\.coagents\roles\`，分别在每个文件末尾追加**唯一成员**（成员 id 同角色内唯一；此处均为 `dsh`，解析后成员 ID 为 `analyst.dsh`、`coder.dsh`、`reviewer.dsh`）：

```toml
[[member]]
id = "dsh"
agent = "dsh-native-8ac93cae"
```

不要提交 `.coagents/`（已在 `.gitignore`）。

### 3.3 任务提示词

本次任务输入原文见证据 `prompt.txt`（2415B，SHA256 见 `run-meta.txt`）。核心要求：

- 用三人团队（三个内置角色；每个角色只有 1 个 DSH 成员）开发命令行计算器；纯 Go 标准库、无第三方依赖；根目录 `main` 包支持离线 `go run . "<表达式>"`；支持整数 `+ - * /`、括号、优先级、左结合、任意空白、一元负号；整数除法向零截断；除零与非法输入输出中文错误到 stderr、非零退出、不 panic；提供完整单元测试与 README；`go test ./...` 与 `gofmt -l` 通过。
- 尽量单工作包（本次计划为 WP-1，覆盖实现/测试/README，避免多包依赖）；**明确要求自动终验/全部 AC 终验**，使 analyst 在 `plan.json` 顶层写 `finalVerdict=true`；需求已明确，不写阻塞 questions，直接产出 spec/plan 并派发。

### 3.4 启动真实的三角色联合运行

```powershell
$root = '<root>'                      # 例如 %TEMP%\calculator-e2e-<timestamp>
$repo = Join-Path $root 'repo'
$data = Join-Path $root 'engine-data'
$exe  = Join-Path $root 'coagents-cli.exe'

$env:GOTOOLCHAIN = 'local'; $env:CGO_ENABLED = '0'; $env:GOPROXY = 'off'
$env:YOFC_API_KEY = [Environment]::GetEnvironmentVariable('YOFC_API_KEY','User') # 不打印值
$env:COAGENTS_DSH_PERMISSION_MODES = 'read-only=read-only,workspace-write=workspace-write'
go build -buildvcs=false -o $exe ./cmd/coagents-cli

$prompt = Get-Content -Raw -Encoding UTF8 -LiteralPath '<evidence>\prompt.txt'
& $exe run -dir $repo -role analyst -prompt $prompt -work auto -main auto `
  -data-dir $data -scan=false -timeout 60m 2>&1 |
  Tee-Object -FilePath '<evidence>\logs\cli-run.log'
"EXIT=$LASTEXITCODE"   # 本次 0
```

说明：
- `-work auto`：审阅通过后自动合并工作包入 mission；`-main auto`：终验 pass 后自动把 mission 合回主分支（仍要求 plan 的 `finalVerdict:true`）；未绕过硬闸门。
- `-scan=false`：使用已有完整发现缓存（本次缓存中 DSH 已为 available）；首次环境可改 `-scan=true` 或先运行 `coagents-cli scan`。
- 该命令为同步长任务；本次实际 wall time 约 12 分 21 秒。Engine 数据根采用独立目录，避免占用默认桌面 Engine 数据根。

### 3.5 验收时至少检查

1. CLI 退出码 0，输出含 `outcome=completed state=finished steps=4` 与 `main-merge=merged sha=...`。
2. `run/engine-state.json` 的 `run.state=finished`、`finished=true`、`needsHuman=false`、`finalVerdictRequested=true`、`finalVerdictOverall=pass`、`finalVerdictDigest` 等于 `verdict.json` SHA256；四步全 done；WP-1 published/reviewPassed；`mainMergeStatus=merged`、`mainMergeSha` 等于主分支 HEAD。
3. `git -C <repo> log --graph --oneline --decorate --all` 的主分支历史：base ← coder 自动提交 ← mission merge ← main merge；`git status` clean；`git diff base..HEAD` 只含工作包 owns 内文件。
4. 在交付仓库运行离线测试与表达式矩阵（见证据 `scripts/calc_accept.go` 与 `logs/acceptance.log`；本次 18 合法 + 16 非法全通过）；`go run .` 的两个必需示例输出 7/9；`go test ./...`、`go vet`、`gofmt -l .` 通过。
5. 检查 `verdict.json` 的 `overall=pass`，每个 KnownAC 恰好一条 `pass=true` 且 `evidence` 非空；reviewer `review.json` 的 verdict/issues；role 配置每角色恰 1 个 DSH 成员。

## 4. 已知边界与注意事项（这次真实运行观察）

- **仅 CLI/Engine 真实产品路径**：本次未经过 M3 桌面真窗点击；`m3.real-window` 与 `m1 real-*` 产品门仍未作为本轮结论，Goal 保持 active。既有 Round98 有真窗多成员全链证据（不同场景），但不能替代本次真窗验收。
- **每角色 1 个 DSH agent**：满足本轮要求；未使用 Claude/Codex/Reasonix，未验证多成员并行写/同包多 reviewer/跨厂商混编；reviewer 一次 pass，未触发 rework。
- **DSH Windows 沙箱与 git 元数据**：DSH coder 在链接 worktree 中 `git add/commit` 被沙箱拒绝（`.git/worktrees/.../index.lock` 不可写），按既有设计不改写 git/不建替代仓库，由 Engine 自动提交可写 owns 内改动（本次 `7f5ac90`，author `Coagents Engine`，提交信息明确披露）。以后复跑若看到同样错误，属已知环境边界，不是计算器代码问题。
- **DSH 沙箱内 Go 缓存**：coder 首次 `go test/build` 访问用户默认 Go 缓存被拒（`Access is denied`），随后把 `GOCACHE/GOTMPDIR/GOPATH` 指向工作区内临时目录并在验证后清理；主控在正常环境用独立临时 GOCACHE 复跑全部通过。工作区请放在继承当前用户 FullControl 的目录（`%TEMP%` 可用；仅父目录有权限而子目录未继承时 DSH 沙箱可能写失败）。
- **计算器范围**：按 spec 为整数 CLI（非 GUI、非浮点/小数表达式）；一元正号按 AC 为非法输入；`int64` 溢出/超深嵌套有保守语义，详细见交付 README 与测试。
- 本次运行未改 Coagents 生产源码/测试；本文件及 README/HANDOFF/design/m3/m1 的文档记录属验收归档，不改变引擎行为。