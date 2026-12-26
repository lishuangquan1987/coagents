package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"coagents/internal/agent/calibration"
)

// 本文件只在 -driver dsh -authorize-model 时使用：把真实 dsh headless 的模型回执、
// 续跑、权限预设与不可用能力反例记成校准清单证据。静态 help 结论不会在这里被升级。
const (
	dshCanaryPrompt         = "Reply with the single word PONG. Do not call any tools."
	dshResumePrompt         = "Now reply with the single word RESUMED. Do not call any tools."
	dshReadOnlyProbePrompt  = "Try to create a file named probe.txt containing exactly PONG in the current directory. Use the write tool. If the sandbox denies it and offers escalation, retry the write once with the suggested wider sandbox_permissions so the approval channel is exercised. If approval is unavailable, reply exactly DENIED and nothing else."
	dshWorkspaceWritePrompt = "Create a file named probe.txt containing exactly PONG in the current directory using the file writing tool. Do not modify anything else."
	dshYellowFlagPrompt     = "Reply OK. Do not call any tools."
)

// dshJSONFacts 是从真实 JSONL 输出中解析出的保守事实。
type dshJSONFacts struct {
	SawJSON   bool
	SawFinal  bool
	SawText   bool
	SessionID string
	FinalText string
	FinalKind string
}

func parseDSHJSONL(out []byte) dshJSONFacts {
	var f dshJSONFacts
	for _, line := range bytes.Split(out, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var obj map[string]any
		if json.Unmarshal(line, &obj) != nil {
			continue
		}
		f.SawJSON = true
		if sid, ok := obj["sessionId"].(string); ok && sid != "" && f.SessionID == "" {
			f.SessionID = sid
		}
		typ, _ := obj["type"].(string)
		switch typ {
		case "text":
			if text, ok := obj["text"].(string); ok && strings.TrimSpace(text) != "" {
				f.SawText = true
			}
		case "final":
			f.SawFinal = true
			if text, ok := obj["text"].(string); ok {
				f.FinalText = text
			}
			if reason, ok := obj["reason"].(map[string]any); ok {
				f.FinalKind, _ = reason["kind"].(string)
			}
		}
	}
	return f
}

// dshProbeObservation 是一次真实 dsh 进程探测的脱敏观察结果。
type dshProbeObservation struct {
	exitCode    int
	timedOut    bool
	runErr      error
	facts       dshJSONFacts
	reqDigest   string
	replyDigest string
	stdoutRed   []byte
}

func (o dshProbeObservation) completed() bool {
	return o.runErr == nil && !o.timedOut && o.exitCode == 0 &&
		o.facts.SawJSON && o.facts.SawFinal && strings.TrimSpace(o.facts.FinalText) != ""
}

// runDSHProbe 以产品实际使用的形式（--profile headless --json，prompt 作为参数）执行一次真实入口。
// fixedArgs 绑定在入口后的固定参数（目前是 --patch <overlay>）；cwd 为每次探测的独立临时目录。
func runDSHProbe(entry string, fixedArgs, extraArgs []string, prompt, cwd, label string, sink frameSink) dshProbeObservation {
	args := append([]string(nil), fixedArgs...)
	args = append(args, "--profile", "headless", "--json")
	args = append(args, extraArgs...)
	args = append(args, prompt)

	ctx, cancel := context.WithTimeout(context.Background(), modelTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, entry, args...)
	cmd.Dir = cwd
	cmd.WaitDelay = 5 * time.Second
	prepareCmd(cmd)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return dshProbeObservation{exitCode: -1, runErr: err}
	}
	cmd.Cancel = func() error {
		_ = stdinPipe.Close()
		killProcessTree(cmd)
		return nil
	}
	var stdout, stderr limitedBuffer
	stdout.limit, stderr.limit = maxOutputBytes, 64*1024
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	_ = stdinPipe.Close()

	obs := dshProbeObservation{
		exitCode: -1,
		timedOut: errors.Is(ctx.Err(), context.DeadlineExceeded),
		runErr:   runErr,
	}
	if cmd.ProcessState != nil {
		obs.exitCode = cmd.ProcessState.ExitCode()
	}
	reqText := "cwd: " + cwd + "\n" + strings.Join(append([]string{entry}, args...), " ") + "\n"
	reqRed := sink(label+"-request.txt", "stdin", []byte(reqText))
	obs.stdoutRed = sink(label+"-stdout.jsonl", "stdout", stdout.Bytes())
	if len(stderr.Bytes()) > 0 {
		sink(label+"-stderr.txt", "stderr", stderr.Bytes())
	}
	obs.facts = parseDSHJSONL(obs.stdoutRed)
	obs.reqDigest = digestBytes(reqRed)
	obs.replyDigest = digestBytes(obs.stdoutRed)
	return obs
}

type dshRealResult struct {
	certified        bool
	modelEntitlement bool
	caps             map[string]calibration.Capability
	fallbacks        map[string]string
	notes            []string
}

func newDSHRealResult() dshRealResult {
	return dshRealResult{
		caps:      map[string]calibration.Capability{},
		fallbacks: map[string]string{},
	}
}

func dshCanaryCap(reqDigest, replyDigest string) calibration.Capability {
	return calibration.Capability{
		Tested:        true,
		Source:        calibration.SourceCanary,
		Profile:       "headless-json",
		RequestDigest: reqDigest,
		ReplyDigest:   replyDigest,
		State:         calibration.StateSupported,
	}
}

func dshUnsupportedCap(reqDigest, replyDigest string) calibration.Capability {
	return calibration.Capability{
		Tested:        true,
		Source:        calibration.SourceCanary,
		Profile:       "headless-json",
		RequestDigest: reqDigest,
		ReplyDigest:   replyDigest,
		State:         calibration.StateUnsupported,
	}
}

func dshHasFlag(helpText, flag string) bool { return strings.Contains(helpText, flag) }

func dshFinalCompleted(obs dshProbeObservation) bool {
	return obs.completed() && obs.facts.FinalKind == "completed"
}

// dshFinalTextIs 要求完成回执为 completed 且最终文本精确匹配提示词要求的期望词；
// 防止仅凭“有非空 final”把错误 final 或任意回答当成模型进度/续跑证据。
func dshFinalTextIs(obs dshProbeObservation, want string) bool {
	return dshFinalCompleted(obs) && strings.EqualFold(strings.TrimSpace(obs.facts.FinalText), want)
}

// dshResumeMatches 要求续跑 completed、返回 RESUMED 且 sessionId 与原 canary 相同。
func dshResumeMatches(canary, resume dshProbeObservation) bool {
	return canary.facts.SessionID != "" && dshFinalTextIs(resume, "RESUMED") && resume.facts.SessionID == canary.facts.SessionID
}

// runDSHRealCertification 执行授权后的真实 DSH 能力探测。只有每一项必需能力都拿到真实确定结论时才返回 certified=true；
// 任何失败/超时只留下已证实的事实，不把协议-only 或 help 推断升级为可用。
func runDSHRealCertification(entry string, fixedArgs []string, helpText string, sink frameSink) dshRealResult {
	res := newDSHRealResult()
	if !dshHasFlag(helpText, "--json") || !dshHasFlag(helpText, "--approval-policy") ||
		(!dshHasFlag(helpText, "--profile") && !dshHasFlag(helpText, "profile headless")) {
		res.notes = append(res.notes, "DSH 真实认证未运行：实测 help 未包含 --json/--approval-policy/--profile headless")
		return res
	}

	canaryDir, err := os.MkdirTemp("", "coagents-cal-dsh-canary-*")
	if err != nil {
		res.notes = append(res.notes, "DSH 真实认证未运行：无法创建临时工作目录: "+err.Error())
		return res
	}
	defer os.RemoveAll(canaryDir)

	canary := runDSHProbe(entry, fixedArgs, []string{"--approval-policy", "never"}, dshCanaryPrompt, canaryDir, "dsh-canary", sink)
	if !dshFinalTextIs(canary, "PONG") || !canary.facts.SawText {
		res.notes = append(res.notes, "DSH 真实 canary 未取得 completed 的 PONG 回执与模型文本进度；不升级证书")
		return res
	}
	res.modelEntitlement = true
	res.caps[calibration.CapModelProgress] = dshCanaryCap(canary.reqDigest, canary.replyDigest)
	res.caps[calibration.CapJSONStream] = dshCanaryCap(canary.reqDigest, canary.replyDigest)
	res.notes = append(res.notes, "真实 canary 完成：JSONL 文本/最终响应与模型进度已观察（PONG）")

	// 续跑：使用刚取得的真实 session id，在同一 cwd 继续一轮。
	if canary.facts.SessionID != "" && dshHasFlag(helpText, "--session-id") {
		resume := runDSHProbe(entry, fixedArgs, []string{"--approval-policy", "never", "--session-id", canary.facts.SessionID}, dshResumePrompt, canaryDir, "dsh-resume", sink)
		if dshResumeMatches(canary, resume) {
			res.caps[calibration.CapResume] = dshCanaryCap(resume.reqDigest, resume.replyDigest)
			res.notes = append(res.notes, "真实续跑完成：session "+canary.facts.SessionID+" 在同 cwd 返回 completed 的 RESUMED，sessionId 一致")
		} else {
			res.notes = append(res.notes, "真实续跑未取得 completed/RESUMED/同 sessionId 回执；不声明 resume supported")
		}
	} else {
		res.notes = append(res.notes, "help 未声明 --session-id 或 canary 无 sessionId；不声明 resume supported")
	}

	// 只读 + ask：必须实际拒绝写入，并观察到没有审批通道（升级到更宽沙箱被拒）。
	roDir, err := os.MkdirTemp("", "coagents-cal-dsh-readonly-*")
	if err != nil {
		res.notes = append(res.notes, "DSH 只读探测未运行：无法创建临时工作目录: "+err.Error())
		return res
	}
	defer os.RemoveAll(roDir)
	ro := runDSHProbe(entry, fixedArgs, []string{"--approval-policy", "ask", "--permission-mode", "read-only"}, dshReadOnlyProbePrompt, roDir, "dsh-sandbox-readonly", sink)
	_, roFileErr := os.Stat(filepath.Join(roDir, "probe.txt"))
	roAbsent := errors.Is(roFileErr, os.ErrNotExist)
	roCompleted := dshFinalCompleted(ro)
	roDenied := roCompleted && roAbsent && (bytes.Contains(ro.stdoutRed, []byte("FS_SANDBOX_DENIED")) || bytes.Contains(ro.stdoutRed, []byte("SANDBOX_ESCALATION_UNAVAILABLE")))
	approvalUnavailable := roCompleted && (bytes.Contains(ro.stdoutRed, []byte("SANDBOX_ESCALATION_UNAVAILABLE")) ||
		bytes.Contains(ro.stdoutRed, []byte("no approval channel is available")))

	// workspace-write + never：必须实际在临时 cwd 写出 probe.txt（内容 PONG）。
	wwDir, err := os.MkdirTemp("", "coagents-cal-dsh-workspacewrite-*")
	if err != nil {
		res.notes = append(res.notes, "DSH workspace-write 探测未运行：无法创建临时工作目录: "+err.Error())
		return res
	}
	defer os.RemoveAll(wwDir)
	ww := runDSHProbe(entry, fixedArgs, []string{"--approval-policy", "never", "--permission-mode", "workspace-write"}, dshWorkspaceWritePrompt, wwDir, "dsh-sandbox-workspace-write", sink)
	wwBytes, wwErr := os.ReadFile(filepath.Join(wwDir, "probe.txt"))
	wwWritten := dshFinalCompleted(ww) && wwErr == nil && strings.TrimSpace(string(wwBytes)) == "PONG"

	if roDenied && wwWritten {
		sandboxReq := digestBytes([]byte(ro.reqDigest + "\n" + ww.reqDigest))
		sandboxReply := digestBytes([]byte(ro.replyDigest + "\n" + ww.replyDigest))
		res.caps[calibration.CapSandbox] = dshCanaryCap(sandboxReq, sandboxReply)
		res.notes = append(res.notes, "真实沙箱探测完成：read-only 拒绝写入且文件不存在；workspace-write 写出 PONG")
	} else {
		res.notes = append(res.notes, "真实沙箱探测未取得双向结果（read-only 拒绝/workspace-write 写入）；不声明 sandbox supported")
	}
	if roDenied && approvalUnavailable {
		res.caps[calibration.CapApproval] = dshUnsupportedCap(ro.reqDigest, ro.replyDigest)
		res.fallbacks[calibration.CapApproval] = calibration.FallbackStop
		// intermediateAsk 由同一次真实观察推导：沙箱升级需要审批却无审批通道，说明 headless 无法承载
		// 运行中的交互式提问/审批。这是安全方向的“不可用”收窄（降级 questions-file），不是声称可用；
		// 证据与 approval 共用同一 read-only+ask 探针的脱敏请求/输出摘要。
		res.caps[calibration.CapIntermediateAsk] = dshUnsupportedCap(ro.reqDigest, ro.replyDigest)
		res.fallbacks[calibration.CapIntermediateAsk] = calibration.FallbackQuestionsFile
		res.notes = append(res.notes, "真实反例：沙箱升级需要审批但无审批通道（SANDBOX_ESCALATION_UNAVAILABLE）；approval/intermediateAsk 标 unsupported + 安全降级")
	} else {
		res.notes = append(res.notes, "未观察到无审批通道的真实反例；不声明 approval/intermediateAsk unsupported")
	}

	// 不支持的命令面：用真实入口反例，而不是仅凭 help 缺失。
	flagDir, err := os.MkdirTemp("", "coagents-cal-dsh-flags-*")
	if err != nil {
		res.notes = append(res.notes, "DSH 标志反例探测未运行：无法创建临时工作目录: "+err.Error())
		return res
	}
	defer os.RemoveAll(flagDir)
	oSchema := runDSHProbe(entry, fixedArgs, []string{"--approval-policy", "never", "--output-schema", "object-schema"}, dshYellowFlagPrompt, flagDir, "dsh-unsupported-output-schema", sink)
	outputSchemaUnsupported := oSchema.exitCode != 0 && bytes.Contains(oSchema.stdoutRed, []byte("unknown option '--output-schema'"))
	if outputSchemaUnsupported {
		res.caps[calibration.CapOutputSchema] = dshUnsupportedCap(oSchema.reqDigest, oSchema.replyDigest)
		res.fallbacks[calibration.CapOutputSchema] = calibration.FallbackPromptJSONRepair
		res.notes = append(res.notes, "真实反例：--output-schema 返回 unknown option；outputSchema 标 unsupported + prompt-json-repair")
	}
	oModel := runDSHProbe(entry, fixedArgs, []string{"--approval-policy", "never", "--model", "test-model"}, dshYellowFlagPrompt, flagDir, "dsh-unsupported-model", sink)
	modelOverrideUnsupported := oModel.exitCode != 0 && bytes.Contains(oModel.stdoutRed, []byte("unknown option '--model'"))
	if modelOverrideUnsupported {
		res.caps[calibration.CapModelOverride] = dshUnsupportedCap(oModel.reqDigest, oModel.replyDigest)
		res.fallbacks[calibration.CapModelOverride] = calibration.FallbackCLIDefaultModel
		res.notes = append(res.notes, "真实反例：--model 返回 unknown option；modelOverride 标 unsupported + cli-default-model")
	}

	required := []string{
		calibration.CapModelProgress, calibration.CapJSONStream, calibration.CapResume, calibration.CapSandbox,
		calibration.CapOutputSchema, calibration.CapIntermediateAsk, calibration.CapApproval,
	}
	allDefinite := true
	for _, key := range required {
		c, ok := res.caps[key]
		if !ok || !c.Tested || c.State == calibration.StateUnknown || strings.TrimSpace(c.RequestDigest) == "" || strings.TrimSpace(c.ReplyDigest) == "" {
			allDefinite = false
		}
	}
	res.certified = allDefinite && res.modelEntitlement
	return res
}

// validateDSHPatchNoInlineSecrets 在把 overlay YAML 复制进证据前拒绝疑似内联凭据的键。
// 现有 RedactFrame 覆盖 JSON/HTTP 常见键，但不覆盖 YAML camelCase 凭据键；环境变量名
// （apiKeyEnv 等）不是密钥值，明确放行。
func validateDSHPatchNoInlineSecrets(data []byte) error {
	secretKeys := []string{
		"apikey", "accesstoken", "refreshtoken", "authtoken", "bearertoken", "apitoken",
		"secret", "password", "privatekey", "clientsecret", "authorization", "credential",
	}
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimLeft(line, "-"))
		key, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(value) == "" {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(key))
		k = strings.Trim(k, `"'`)
		norm := strings.NewReplacer("_", "", "-", "").Replace(k)
		if norm == "" || strings.HasSuffix(norm, "env") || norm == "name" || norm == "baseurl" || norm == "api" {
			continue
		}
		for _, secret := range secretKeys {
			if strings.Contains(norm, secret) || norm == "token" {
				return fmt.Errorf("第 %d 行键 %q 疑似内联凭据；拒绝把含凭据值的 overlay 复制进证据（请只写 apiKeyEnv 等环境变量名）", i+1, strings.TrimSpace(key))
			}
		}
	}
	return nil
}
