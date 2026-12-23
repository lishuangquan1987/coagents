// Command acceptance-check 提供默认不采集的证据检查与显式受控采集记录。
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"coagents/internal/acceptance"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

type cliReport struct {
	Stage       string `json:"stage"`
	OS          string `json:"os"`
	State       string `json:"state"`
	Reason      string `json:"reason"`
	RunID       string `json:"runId,omitempty"`
	Exit        int    `json:"exitCode"`
	EvidenceDir string `json:"evidenceDir,omitempty"`
}

func run(args []string, stdout, stderr io.Writer) int {
	// 支持计划规定的 `--` 分隔形式：把 `--` 前参数交给 flag，后参数作为待执行命令。
	flagArgs, cmdArgs := args, []string(nil)
	for i, a := range args {
		if a == "--" {
			flagArgs = args[:i]
			cmdArgs = args[i+1:]
			break
		}
	}
	fs := flag.NewFlagSet("acceptance-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	stage := fs.String("stage", "", "验收阶段：m1/m2/m3")
	osName := fs.String("os", "", "目标 OS：windows/darwin/linux")
	capture := fs.Bool("capture", false, "显式受权采集；默认只检查，不启动真实入口")
	source := fs.String("source", "local", "来源类别：local/real-entry/real-window/real-install")
	evidence := fs.String("evidence", "", "独立证据目录")
	testName := fs.String("test", "TestAcceptanceM1RealEntry", "受权采集的目标测试完整名")
	runID := fs.String("run", "", "运行标识；留空生成一次性 run id")
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}

	if *capture {
		return runCapture(*stage, *osName, *source, *evidence, *testName, *runID, cmdArgs, stdout, stderr)
	}

	rep := cliReport{Stage: *stage, OS: *osName, State: "BLOCKED", Exit: 1}
	if _, err := acceptance.StageRequirements(*stage, *osName); err != nil {
		rep.Reason = err.Error()
		rep.Exit = 2
		return writeJSON(stdout, stderr, rep)
	}
	if len(cmdArgs) > 0 {
		rep.Reason = "不带 -capture 时绝不执行外部命令"
		rep.Exit = 2
		return writeJSON(stdout, stderr, rep)
	}
	// 本默认 CLI 不内置真实模型/窗口/安装可信 SourceVerifier 实现，因此纯检查只会报告当前缺失门。
	rep.Reason = "纯检查未连接独立受权来源验证器（SourceVerifier）；实机证据须由独立受权验收入口核验导入，不能凭本地文件自报通过"
	rep.Exit = 1
	return writeJSON(stdout, stderr, rep)
}

type captureRecord struct {
	CaptureID    string   `json:"captureId"`
	RunID        string   `json:"runId"`
	Source       string   `json:"source"`
	OS           string   `json:"os"`
	Host         string   `json:"host"`
	ObservedAt   string   `json:"observedAt"`
	Command      []string `json:"command"`
	ExitCode     int      `json:"exitCode"`
	StdoutFile   string   `json:"stdoutFile"`
	StderrFile   string   `json:"stderrFile"`
	StdoutSHA256 string   `json:"stdoutSha256"`
	StderrSHA256 string   `json:"stderrSha256"`
	Note         string   `json:"note"`
}

func runCapture(stage, osName, source, evidenceDir, testName, runID string, cmdArgs []string, stdout, stderr io.Writer) int {
	rep := cliReport{Stage: stage, OS: osName, State: "BLOCKED", Exit: 2}
	if _, err := acceptance.StageRequirements(stage, osName); err != nil {
		rep.Reason = err.Error()
		return writeJSON(stdout, stderr, rep)
	}
	if len(cmdArgs) == 0 {
		rep.Reason = "-capture 需要 `--` 后跟显式测试命令"
		return writeJSON(stdout, stderr, rep)
	}
	if evidenceDir == "" {
		rep.Reason = "-capture 必须指定 -evidence 独立证据目录"
		return writeJSON(stdout, stderr, rep)
	}
	absDir, err := filepath.Abs(evidenceDir)
	if err != nil {
		rep.Reason = err.Error()
		return writeJSON(stdout, stderr, rep)
	}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		rep.Reason = err.Error()
		return writeJSON(stdout, stderr, rep)
	}
	if runID == "" {
		runID = fmt.Sprintf("run-%d", time.Now().UTC().UnixNano())
	}
	if !filepath.IsLocal(runID) || runID == "." || strings.ContainsAny(runID, `/\`) {
		rep.Reason = "-run 必须是安全的本地目录名，不能含路径分隔符或 .."
		return writeJSON(stdout, stderr, rep)
	}
	captureDir := filepath.Join(absDir, runID)
	if err := os.Mkdir(captureDir, 0o755); err != nil {
		rep.Reason = "拒绝覆盖已有采集目录（新版本须用新目录）: " + err.Error()
		return writeJSON(stdout, stderr, rep)
	}

	// 真实运行命令：子进程环境显式声明 RunID 和采集目录，由采集子测试绑定。
	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	outFile := filepath.Join(captureDir, "go-test.jsonl")
	errFile := filepath.Join(captureDir, "stderr.log")
	of, err := os.Create(outFile)
	if err != nil {
		rep.Reason = err.Error()
		return writeJSON(stdout, stderr, rep)
	}
	ef, err := os.Create(errFile)
	if err != nil {
		of.Close()
		rep.Reason = err.Error()
		return writeJSON(stdout, stderr, rep)
	}
	cmd.Stdout = io.MultiWriter(of, io.Discard)
	cmd.Stderr = io.MultiWriter(ef, stderr)
	host, _ := os.Hostname()
	cmd.Env = append(os.Environ(),
		"COAGENTS_ACCEPTANCE_RUN_ID="+runID,
		"COAGENTS_ACCEPTANCE_CAPTURE_DIR="+captureDir,
	)
	started := time.Now().UTC()
	runErr := cmd.Run()
	of.Sync()
	of.Close()
	ef.Sync()
	ef.Close()
	exitCode := 0
	if runErr != nil {
		exitCode = 1
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			exitCode = ee.ExitCode()
		}
	}
	stdoutBytes, _ := os.ReadFile(outFile)
	stderrBytes, _ := os.ReadFile(errFile)

	// 结构验证 go test -json；即使测试全 PASS，也只证明代码执行了，不自动把 local 提升为 real。
	rec := captureRecord{
		CaptureID:    "cap-" + runID,
		RunID:        runID,
		Source:       source,
		OS:           osName,
		Host:         host,
		ObservedAt:   started.Format(time.RFC3339Nano),
		Command:      cmdArgs,
		ExitCode:     exitCode,
		StdoutFile:   "go-test.jsonl",
		StderrFile:   "stderr.log",
		StdoutSHA256: sumHex(stdoutBytes),
		StderrSHA256: sumHex(stderrBytes),
		Note:         "原始产物已绑定本 RunID 与主机；未注入独立来源验真器的本地命令不会自动获得 real-* 产品门信任。",
	}
	recBytes, _ := json.MarshalIndent(rec, "", "  ")
	_ = os.WriteFile(filepath.Join(captureDir, "capture-record.json"), append(recBytes, '\n'), 0o644)

	rep.EvidenceDir = captureDir
	rep.RunID = runID
	rep.Exit = exitCode
	rep.State = "BLOCKED"
	if exitCode != 0 {
		rep.State = "FAILED"
		rep.Reason = fmt.Sprintf("采集命令退出码 %d，真实失败已保留在 %s", exitCode, captureDir)
	} else {
		tree := acceptance.ParseTestJSON(stdoutBytes)
		if !tree.Passed() || (testName != "" && !tree.HasTest(testName)) {
			rep.State = "FAILED"
			rep.Exit = 1
			rep.Reason = fmt.Sprintf("命令退出码为 0 但 go test -json 未完整通过或未包含指定测试 %q，已保留原始记录", testName)
		} else {
			rep.Reason = "测试执行通过（仅证明代码运行），但缺少独立受权 SourceVerifier 对真实模型/窗口/安装来源的核验，产品门仍为 BLOCKED"
		}
	}
	return writeJSON(stdout, stderr, rep)
}

func sumHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func writeJSON(stdout, stderr io.Writer, rep cliReport) int {
	b, err := json.Marshal(rep)
	if err != nil {
		fmt.Fprintln(stderr, "marshal report:", err)
	}
	fmt.Fprintln(stdout, string(b))
	return rep.Exit
}
