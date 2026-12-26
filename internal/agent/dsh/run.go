package dsh

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"coagents/internal/agent"
)

// maxLineKeep 是单条 stdout 事件解析的宽松上限（32 MiB）；远超 64 KiB Scanner 限制，
// 超限只标记观察不完整，不静默截断冒充完整事件。
const maxLineKeep = 32 << 20

type lineMsg struct {
	data []byte
	err  error
}

// Run 执行一轮 headless 任务，并把观察到的原生事件流式写入 ev。
// Run 不关闭调用方传入的 ev；ev 为 nil 时不发送事件。
// Prompt 通过 stdin（命令行末尾 "-"）传入，不拼进 argv，避免 .cmd 解析/换行截断/flag 注入。
func (d *Driver) Run(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, error) {
	res, _, err := d.RunWithFacts(ctx, req, ev)
	return res, err
}

// RunWithFacts 与 Run 相同，另外返回本次进程观测到的保守 StopFacts。
// 进程退出或被回收不等于远端工具或外部副作用已经停止（StopFacts 中未知项保持非空）。
func (d *Driver) RunWithFacts(ctx context.Context, req agent.Request, ev chan<- agent.Event) (agent.Result, agent.StopFacts, error) {
	facts := agent.NewStopFacts()
	if ctx == nil {
		ctx = context.Background()
	}
	res := agent.Result{}

	if err := ctx.Err(); err != nil {
		res.Err = fmt.Errorf("dsh: 启动前上下文已取消: %w", err)
		return res, facts, res.Err
	}

	// I4：模型回合（实际启动入口子进程）之前先过写域准入门；拒绝时绝不解析入口、不探测、不启动进程。
	// 该门是运行路径上的第一道硬屏障，先于 manifest 校验/Probe/沙箱映射等一切前置检查。
	if req.Gate != nil {
		turnSandbox := req.Sandbox
		if turnSandbox == "" {
			turnSandbox = req.Role.Sandbox
		}
		dec := req.Gate.AdmitAction(agent.GateRequest{
			IntentID: req.IntentID, RunID: req.RunID, SessionID: req.SessionID, Member: req.MemberID,
			Kind: "model", Tool: req.Plan.Tool, Plan: req.Plan, Cwd: req.Cwd, RepoIdentity: req.RepoIdentity,
			Frozen: agent.GatePermission{Sandbox: turnSandbox, ReadOnly: turnSandbox == agent.SandboxPolicy("read-only")},
		})
		if !dec.Allowed {
			res.Err = fmt.Errorf("dsh: scope gate denied model turn before process start (%s): %s", dec.Status, strings.Join(dec.Reasons, "; "))
			res.ErrKind = agent.ErrScopeBlocked
			return res, facts, res.Err
		}
	}

	entry := d.resolveEntry()

	// I5：有 VerifiedManifest 时必须通过 Validate 且 EntryArgv[0] 匹配；
	// CertifiedAvailable 未过（如仅本地格式证书/FixtureReplay）拒绝执行真实模型任务。
	if m := d.cfg.VerifiedManifest; m != nil {
		if err := m.Validate(); err != nil {
			res.Err = fmt.Errorf("%w: manifest Validate 失败: %w", ErrManifestMismatch, err)
			return res, facts, res.Err
		}
		if len(m.EntryArgv) == 0 || !sameEntry(m.EntryArgv[0], entry) {
			res.Err = fmt.Errorf("%w: manifest EntryArgv[0]=%v 与运行入口 %s 不一致", ErrManifestMismatch, m.EntryArgv, entry)
			return res, facts, res.Err
		}
		if err := m.CertifiedAvailable(); err != nil {
			res.Err = fmt.Errorf("dsh: 校准清单未通过真实模型可用认证（CertifiedAvailable），拒绝执行模型任务: %w", err)
			return res, facts, res.Err
		}
	}

	// I5：缓存未命中时先自动做一次只读 Probe 获取真实版本与 Caps，不盲猜 --json/--session-id。
	cp, ok := d.cachedProbeFor(entry)
	if !ok || !cp.found {
		pr, err := d.Probe(ctx, agent.ProbeRequest{Path: entry})
		if err != nil {
			res.Err = fmt.Errorf("dsh: 运行前只读 Probe 失败: %w", err)
			return res, facts, res.Err
		}
		cp = cachedProbe{caps: pr.Caps, version: pr.Version, found: pr.Found, broken: pr.Status == agent.AgentBroken}
	}
	if cp.broken {
		res.Err = fmt.Errorf("dsh: 入口 %s 最近一次 Probe 判定为 broken（入口不兼容或探测失败），拒绝运行模型任务", entry)
		return res, facts, res.Err
	}
	if !cp.found {
		res.Err = errors.New("dsh: 入口未找到，无法运行")
		return res, facts, res.Err
	}
	if m := d.cfg.VerifiedManifest; m != nil && m.Version != "" && m.Version != cp.version {
		res.Err = fmt.Errorf("%w: manifest Version=%s 与实测入口版本 %s 不一致", ErrManifestMismatch, m.Version, cp.version)
		return res, facts, res.Err
	}
	if m := d.cfg.VerifiedManifest; m != nil {
		if err := verifyManifestPatchDigest(m); err != nil {
			res.Err = err
			return res, facts, err
		}
	}
	caps := cp.caps

	if req.Model != "" && !caps.ModelOverride {
		err := fmt.Errorf("%w（请求 model=%q；headless 无已验证 --model 参数，拒绝发送猜测参数）", ErrModelOverrideUnsupported, req.Model)
		res.Err = err
		return res, facts, err
	}
	if req.SessionID != "" {
		if !caps.Resume {
			err := fmt.Errorf("%w（session=%s；help 未声明 --session-id 或校准反例不支持 resume）", ErrResumeUnsupported, req.SessionID)
			res.Err = err
			return res, facts, err
		}
		if strings.TrimSpace(req.Cwd) == "" {
			err := errors.New("dsh: resume 请求必须提供原 Cwd（SessionID 与 Cwd 成对绑定，绝不更换工作目录续跑）")
			res.Err = err
			return res, facts, err
		}
	}
	switch string(req.Approval) {
	case "", "never":
		// headless 无交互审批通道；never 由入口按所选 permission preset 非交互执行。
	case "ask":
		err := fmt.Errorf("%w（req.Approval=ask 但 headless 驱动没有审批回执通道，拒绝默认批准）", ErrApprovalUnsupported)
		res.Err = err
		return res, facts, err
	default:
		err := fmt.Errorf("dsh: unknown approval policy %q", req.Approval)
		res.Err = err
		return res, facts, err
	}
	sandbox := req.Sandbox
	if sandbox == "" {
		sandbox = req.Role.Sandbox
	}
	preset := ""
	if sandbox != "" {
		// 沙箱门控：PermissionModes 中的非空映射代表调用方显式授权的 preset 名；
		// 要求 Caps.Sandbox 为 true（help 声明了 --permission-mode 且具备映射或清单证据）。
		// 未配置 PermissionModes 的沙箱请求一律拒绝。
		preset = d.cfg.PermissionModes[string(sandbox)]
		if preset == "" || !caps.Sandbox {
			hint := ""
			if sandbox == "read-only" && d.cfg.ReadOnlyOutboxRoot {
				hint = "（只读 outbox 根模式需要同时映射 read-only 与 workspace-write 两个 preset）"
			}
			err := fmt.Errorf("%w: sandbox=%q 缺少已授权的 PermissionModes preset 映射或未确认 --permission-mode（Caps.Sandbox=%v），拒绝猜测或高权限运行%s", ErrUnsupportedSandbox, sandbox, caps.Sandbox, hint)
			res.Err = err
			return res, facts, err
		}
	}
	if strings.TrimSpace(req.Cwd) == "" {
		err := errors.New("dsh: 请求 Cwd 为空，拒绝在不确定目录运行")
		res.Err = err
		return res, facts, err
	}
	st, statErr := os.Stat(req.Cwd)
	if statErr != nil {
		err := fmt.Errorf("dsh: Cwd %q 不可用: %w", req.Cwd, statErr)
		res.Err = err
		return res, facts, res.Err
	}
	if !st.IsDir() {
		err := fmt.Errorf("dsh: Cwd %q 不是目录", req.Cwd)
		res.Err = err
		return res, facts, err
	}

	// 只读 outbox 根模式：把 DSH 的会话工作目录（即其 workspace-write 沙箱根）限定为
	// <req.Cwd>/.coagents/outbox/<member>，这样 read-only 角色仍不能写仓库，却能写 outbox
	// 交付物。必须显式映射 workspace-write preset；路径异常时 fail-closed。
	execDir := req.Cwd
	execPreset := preset
	runtimeNote := ""
	if sandbox == "read-only" && d.cfg.ReadOnlyOutboxRoot {
		wwPreset := d.cfg.PermissionModes["workspace-write"]
		if wwPreset == "" || !caps.Sandbox {
			err := fmt.Errorf("%w: 只读 outbox 根模式需要显式 PermissionModes[\"workspace-write\"] 且 Caps.Sandbox=true，拒绝运行", ErrUnsupportedSandbox)
			res.Err = err
			return res, facts, err
		}
		dir, note, oerr := prepareReadOnlyOutboxRoot(req.Cwd, req.MemberID, req.Role.Owns)
		if oerr != nil {
			res.Err = oerr
			return res, facts, oerr
		}
		execDir = dir
		execPreset = wwPreset
		runtimeNote = note
	}

	argv := []string{entry}
	fixed := manifestFixedArgs(d.cfg.VerifiedManifest)
	hasHeadlessProfile := false
	for i := 0; i < len(fixed); i++ {
		if fixed[i] == "--profile" && i+1 < len(fixed) && fixed[i+1] == "headless" {
			hasHeadlessProfile = true
		}
	}
	argv = append(argv, fixed...)
	if !hasHeadlessProfile {
		argv = append(argv, "--profile", "headless")
	}
	if caps.JSONStream {
		argv = append(argv, "--json")
	}
	if req.SessionID != "" {
		argv = append(argv, "--session-id", req.SessionID)
	}
	argv = append(argv, "--approval-policy", "never")
	if execPreset != "" {
		argv = append(argv, "--permission-mode", execPreset)
	}
	prompt := buildPromptWithNote(req, runtimeNote)
	// "-" 告诉 dsh headless 从 stdin 读取任务文本，彻底绕开 cmd.exe 与 commander 对 prompt 的解析。
	argv = append(argv, "-")

	cmd := exec.Command(entry, argv[1:]...)
	cmd.Dir = execDir
	cmd.Env = envForChild()
	cmd.Stdin = strings.NewReader(prompt)
	configureSysProc(cmd)
	// 子进程退出后若遗留后代仍占着管道，WaitDelay 让 Wait 关闭管道而不无限挂起；
	// 这不代表副作用已停，仅界定了本驱动的 stdout/stderr 读取边界。
	cmd.WaitDelay = 5 * time.Second

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		res.Err = fmt.Errorf("dsh: stdout pipe: %w", err)
		return res, facts, res.Err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		res.Err = fmt.Errorf("dsh: stderr pipe: %w", err)
		return res, facts, res.Err
	}
	if err := cmd.Start(); err != nil {
		res.Err = fmt.Errorf("dsh: start %s: %w", entry, err)
		return res, facts, res.Err
	}

	// stderr 独立限长收集；记录 io.Copy 与 Close 是否都正常完成以支撑 ClosedOutputs。
	var stderrBuf boundedBuffer
	stderrBuf.limit = 1 << 20
	stderrDone := make(chan struct{})
	var stderrCopyErr, stderrCloseErr error
	go func() {
		_, stderrCopyErr = io.Copy(&stderrBuf, stderr)
		stderrCloseErr = stderr.Close()
		close(stderrDone)
	}()

	// readerDone 只在 stdout 读取 goroutine 真正退出时关闭（区别于 outCh 停止投递）。
	outCh := make(chan lineMsg, 16)
	readerDone := make(chan struct{})
	var stdoutReadErr error
	var stdoutEOF bool
	go func() {
		defer close(outCh)
		defer close(readerDone)
		defer func() { _ = stdout.Close() }()
		br := bufio.NewReaderSize(stdout, 64*1024)
		for {
			line, rerr := readLineUnbounded(br)
			if len(line) > 0 {
				select {
				case outCh <- lineMsg{data: line}:
				case <-ctx.Done():
					return
				}
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					stdoutEOF = true
					return
				}
				stdoutReadErr = rerr
				// 错误投递用带 ctx 的 select，不通过 default 静默丢错。
				select {
				case outCh <- lineMsg{err: rerr}:
				case <-ctx.Done():
				}
				return
			}
		}
	}()

	var cancelMu sync.Mutex
	var cancelOnce sync.Once
	var cancelRequested, cancelDelivered bool
	doCancel := func() {
		cancelOnce.Do(func() {
			delivered := terminateTree(cmd)
			cancelMu.Lock()
			cancelRequested = true
			cancelDelivered = delivered
			cancelMu.Unlock()
		})
	}

	// 监听父 ctx 取消并触发进程树终止；不依赖 exec.CommandContext 只杀单进程的行为。
	cancelWatchDone := make(chan struct{})
	defer close(cancelWatchDone)
	go func() {
		select {
		case <-ctx.Done():
			doCancel()
		case <-cancelWatchDone:
		}
	}()

	seq := 0
	emit := func(e agent.Event) {
		seq++
		e.Seq = seq
		e.At = time.Now()
		if ev == nil {
			return
		}
		select {
		case ev <- e:
		case <-ctx.Done():
		}
	}

	var (
		observedSession  string
		finalText        string
		lastErrorMessage string
		streamErr        error
		sessionExpired   bool
		sessionMismatch  bool
		plainOut         strings.Builder
		stdoutComplete   bool // 消费者完整读完 outCh（非取消中途退出）且 reader 未报错
	)
	for msg := range outCh {
		if msg.err != nil {
			if ctx.Err() == nil {
				streamErr = fmt.Errorf("dsh: stdout 读取中断: %w", msg.err)
				doCancel()
			}
			continue
		}
		if !caps.JSONStream {
			// §7.2 JSONStream=false 降级：不发 --json，stdout 原样累积为 Final，并发 status 观察。
			plainOut.Write(msg.data)
			plainOut.WriteByte('\n')
			emit(agent.Event{Kind: agent.EventStatus, Text: strings.TrimRight(string(msg.data), "\r")})
			continue
		}
		evOut, sid, _, code, msgText := parseJSONLEvent(msg.data)
		if evOut == nil {
			// 非 JSON 行原样作为 EventText 保留，不静默丢弃。
			emit(agent.Event{Kind: agent.EventText, Text: strings.TrimRight(string(msg.data), "\r")})
			continue
		}
		if sid != "" {
			if req.SessionID != "" && sid != req.SessionID && !sessionMismatch {
				sessionMismatch = true
				streamErr = fmt.Errorf("dsh: resume 会话被替换：请求 session=%s，入口报告 session=%s", req.SessionID, sid)
			}
			if observedSession == "" {
				observedSession = sid
			}
		}
		if evOut.Kind == agent.EventFinal {
			finalText = evOut.Text
		}
		if evOut.Kind == agent.EventError {
			if msgText != "" {
				lastErrorMessage = msgText
			}
			// I2：仅 resume 运行中、error 帧顶层 code 属于受信会话不存在错误码时才记候选信号；
			// 最终仍须 ExitCode != 0 且非取消才落 ErrSessionExpired（见下方结算）。
			if req.SessionID != "" && d.isSessionNotFoundCode(code) {
				sessionExpired = true
			}
		}
		emit(*evOut)
		if sessionMismatch {
			doCancel()
		}
	}
	stdoutComplete = ctx.Err() == nil

	waitErr := cmd.Wait()
	// I4：ClosedOutputs 必须等两个 reader goroutine 的 done channel 真正关闭（带超时兜底）
	// 且 stdout 正常读到 EOF（非超限/读取错误）、stderr io.Copy 与 Close 无错。
	outputsClosed := false
	stdoutDoneOK := waitChannelClosed(readerDone, 5*time.Second)
	stderrDoneOK := waitChannelClosed(stderrDone, 5*time.Second)
	if stdoutDoneOK && stderrDoneOK {
		outputsClosed = stdoutComplete && stdoutEOF && stdoutReadErr == nil && stderrCopyErr == nil && stderrCloseErr == nil && !stderrBuf.exceeded
	}

	cancelOnce.Do(func() {})
	cancelMu.Lock()
	facts.Requested = cancelRequested
	facts.DeliveryReceipt = cancelDelivered
	cancelMu.Unlock()
	facts.ObservedAt = time.Now()
	facts.ClosedOutputs = outputsClosed
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
		// 直接子进程退出不代表整棵进程树与远端副作用已停止，ProcessTreeReaped 保持保守 false。
	}
	if observedSession != "" && (!sessionMismatch || req.SessionID == "") {
		res.SessionID = observedSession
	} else if req.SessionID != "" {
		res.SessionID = req.SessionID
	}
	if !caps.JSONStream {
		res.Final = strings.TrimRight(plainOut.String(), "\n")
	} else {
		res.Final = finalText
	}

	stderrMsg := strings.TrimSpace(stderrBuf.String())
	errParts := func() string {
		var parts []string
		if lastErrorMessage != "" {
			parts = append(parts, lastErrorMessage)
		}
		if stderrMsg != "" {
			parts = append(parts, tail(stderrMsg, 2048))
		}
		return strings.Join(parts, " | ")
	}

	switch {
	case ctx.Err() != nil:
		// 取消优先于一切结构化错误码，绝不因取消归为会话过期。
		res.Err = fmt.Errorf("dsh: 任务被取消: %w", ctx.Err())
		return res, facts, res.Err
	case sessionMismatch:
		res.Err = streamErr
		return res, facts, res.Err
	case res.ExitCode != 0:
		detail := errParts()
		if sessionExpired && req.SessionID != "" {
			res.ErrKind = agent.ErrSessionExpired
			res.Err = fmt.Errorf("dsh: 会话不存在或已过期 (exit %d): %s", res.ExitCode, detail)
			return res, facts, res.Err
		}
		if streamErr != nil {
			res.Err = errors.Join(streamErr, fmt.Errorf("dsh: 运行失败 (exit %d): %s", res.ExitCode, detail))
		} else if detail != "" {
			res.Err = fmt.Errorf("dsh: exit %d: %s", res.ExitCode, detail)
		} else {
			res.Err = fmt.Errorf("dsh: exit %d: process exited with non-zero status", res.ExitCode)
		}
	case streamErr != nil:
		res.Err = streamErr
	case waitErr != nil:
		res.Err = fmt.Errorf("dsh: wait process: %w", waitErr)
	}
	return res, facts, nil
}

// isSessionNotFoundCode 只匹配受信的结构化错误码集合；绝不匹配散文 message。
func (d *Driver) isSessionNotFoundCode(code string) bool {
	if code == "" {
		return false
	}
	switch code {
	case "session_not_found", "session_expired":
		return true
	}
	return d.cfg.SessionNotFoundCodes[code]
}

func waitChannelClosed(ch <-chan struct{}, timeout time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(timeout):
		return false
	}
}

// prepareReadOnlyOutboxRoot 计算并创建成员的只读 outbox 工作根，返回规范化目录与运行目录提示。
// 只允许 <repo>/.coagents/outbox/<member> 这一目录；任一层为符号链接/junction 等重解析点、
// 解析后路径不精确等于该目录、或 outbox 内已有重解析条目时一律 fail-closed。
// 先逐层检查再创建，避免 .coagents 被重定向时 MkdirAll 先在仓库外建目录。
func prepareReadOnlyOutboxRoot(repoCwd, memberName string, owns []string) (string, string, error) {
	repoAbs, err := filepath.Abs(repoCwd)
	if err != nil {
		return "", "", fmt.Errorf("dsh: 解析只读仓库根失败: %w", err)
	}
	if memberName == "" || memberName == "." || memberName == ".." ||
		strings.ContainsAny(memberName, `<>:"/\|?*`) || strings.ContainsRune(memberName, 0) {
		return "", "", fmt.Errorf("dsh: 只读 outbox 根模式的成员 ID %q 非法，拒绝运行", memberName)
	}
	repoReal, err := filepath.EvalSymlinks(repoAbs)
	if err != nil {
		return "", "", fmt.Errorf("dsh: 规范化只读仓库根失败: %w", err)
	}
	if fi, statErr := os.Stat(repoReal); statErr != nil || !fi.IsDir() {
		return "", "", fmt.Errorf("dsh: 只读仓库根 %s 不是可用目录: %v", repoReal, statErr)
	}
	base := filepath.Join(repoReal, ".coagents")
	outBase := filepath.Join(base, "outbox")
	outDir := filepath.Join(outBase, memberName)
	for _, p := range []string{base, outBase, outDir} {
		if err := ensureRealOutboxDir(p); err != nil {
			return "", "", fmt.Errorf("dsh: 只读 outbox 根校验失败 (%s): %w", p, err)
		}
	}
	if err := rejectReparseEntries(outDir); err != nil {
		return "", "", fmt.Errorf("dsh: 只读 outbox 目录 %s 含重解析条目: %w", outDir, err)
	}
	outReal, err := filepath.EvalSymlinks(outDir)
	if err != nil {
		return "", "", fmt.Errorf("dsh: 规范化只读成员 outbox 目录失败: %w", err)
	}
	want := filepath.Join(repoReal, ".coagents", "outbox", memberName)
	if !sameCleanPath(outReal, want) {
		return "", "", fmt.Errorf("dsh: 只读成员 outbox 目录 %s 不等于期望的 %s，拒绝运行", outReal, want)
	}
	return outReal, readOnlyOutboxRuntimeNote(repoReal, outReal, owns), nil
}

// ensureRealOutboxDir 逐层确认目录存在且不是重解析点；缺失时只创建该层普通目录。
func ensureRealOutboxDir(p string) error {
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(p, 0o755); err != nil {
			return fmt.Errorf("创建目录失败: %w", err)
		}
		fi, err = os.Lstat(p)
	}
	if err != nil {
		return err
	}
	if isReparseOrSymlink(p, fi) {
		return errors.New("路径是符号链接/junction 等重解析点，拒绝使用")
	}
	if !fi.IsDir() {
		return errors.New("路径不是目录")
	}
	return nil
}

// rejectReparseEntries 拒绝 outbox 目录内预先存在的符号链接/junction（防止经文件重定向逃出）。
// 只检查既有条目；运行期间模型新建文件由 DSH 自己的沙箱约束，正常 outbox 交付物是普通文件。
func rejectReparseEntries(dir string) error {
	return filepath.WalkDir(dir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == dir {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if isReparseOrSymlink(p, fi) {
			return fmt.Errorf("%s 是符号链接/junction 等重解析点", p)
		}
		return nil
	})
}

func sameCleanPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func readOnlyOutboxRuntimeNote(repoRoot, outboxDir string, owns []string) string {
	var b strings.Builder
	b.WriteString("【只读成员运行目录（必须遵守）】\n")
	fmt.Fprintf(&b, "- 你的当前工作目录是成员 outbox：%s。它是本会话唯一开放的仓库内可写目录；仓库根目录 %s 对你是只读的。\n", outboxDir, repoRoot)
	b.WriteString("- 读取仓库、.coagents/handoff，或查看 git diff 时，请使用仓库根绝对路径（例如 git -C <仓库根> ...）。\n")
	b.WriteString("- 角色模板中写的 outbox/<name> 交付物，实际写到当前目录下的 <name>；不要把 outbox/ 或 .coagents/ 前缀再拼进当前目录。\n")
	mapped := make([]string, 0, len(owns))
	for _, own := range owns {
		clean := strings.TrimSpace(strings.ReplaceAll(own, "\\", "/"))
		if strings.HasPrefix(clean, "outbox/") {
			mapped = append(mapped, strings.TrimPrefix(clean, "outbox/"))
		}
	}
	if len(mapped) > 0 {
		fmt.Fprintf(&b, "- 本步骤角色 outbox 白名单：outbox/%s；对应直接写到当前目录的 %s。\n", strings.Join(mapped, "、outbox/"), strings.Join(mapped, "、"))
	} else {
		b.WriteString("- 本步骤没有角色 outbox 白名单文件；不要写任何文件。\n")
	}
	b.WriteString("- 若本步骤 prompt 出现 .coagents/outbox/<member>/<name> 这样的路径，它对应的就是当前目录下的 <name>。\n")
	b.WriteString("- 不要在仓库根目录写任何文件（DSH 沙箱会拒绝）；只交付白名单内的 outbox 文件。")
	return b.String()
}

func buildPrompt(req agent.Request) string {
	return buildPromptWithNote(req, "")
}

// buildPromptWithNote 在角色提示词后、任务提示前插入运行目录说明（仅 dsh 只读 outbox 根模式使用）。
func buildPromptWithNote(req agent.Request, runtimeNote string) string {
	var b strings.Builder
	if req.Role.Prompt != "" {
		b.WriteString(req.Role.Prompt)
		b.WriteString("\n\n")
	}
	if runtimeNote != "" {
		b.WriteString(runtimeNote)
		b.WriteString("\n\n")
	}
	b.WriteString(req.Prompt)
	schema := req.Schema
	if len(schema) == 0 {
		schema = req.Role.Schema
	}
	if len(schema) > 0 {
		// §7.2 OutputSchema=false 降级：提示词要求输出 JSON，由 verdict 从 Final 提取校验。
		b.WriteString("\n\n【输出格式要求】请只输出一个符合以下 JSON Schema 的 JSON 对象作为最终答案，不要包裹 Markdown 代码围栏，不要附加解释文字：\n")
		b.Write(schema)
	}
	return b.String()
}

// readLineUnbounded 按 '\n' 分行，不受 bufio.Scanner 64 KiB 限制。
func readLineUnbounded(br *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(out)+len(chunk) > maxLineKeep {
			return nil, fmt.Errorf("dsh: 单行输出超过 %d 字节上限，观察不完整", maxLineKeep)
		}
		out = append(out, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return trimNewline(out), io.EOF
		}
		if err != nil {
			return trimNewline(out), err
		}
		return trimNewline(out), nil
	}
}

func trimNewline(b []byte) []byte {
	b = bytes.TrimSuffix(b, []byte("\n"))
	b = bytes.TrimSuffix(b, []byte("\r"))
	return b
}

// parseJSONLEvent 宽容但明确地从 JSONL 帧提取字段。
// 返回 event（非 JSON 或空 type 为 nil）、sessionID、finalText、顶层 code、message。
func parseJSONLEvent(raw []byte) (ev *agent.Event, sid, finalText, code, msgText string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, "", "", "", ""
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, "", "", "", ""
	}
	typeName := firstString(obj, "type", "kind", "event")
	typeName = strings.ToLower(strings.TrimSpace(typeName))
	typeName = strings.ReplaceAll(typeName, "-", "_")
	typeName = strings.ReplaceAll(typeName, ".", "_")
	if typeName == "" {
		return nil, "", "", "", ""
	}

	sid = firstString(obj, "session_id", "sessionId", "sessionID")
	if sid == "" && typeName == "session" {
		sid = firstString(obj, "id")
	}
	if sid == "" {
		if sub, ok := obj["session"].(map[string]any); ok {
			sid = firstString(sub, "id", "session_id", "sessionId")
		}
	}
	// I2：code 只取顶层字段；不取嵌套 error.code 或 tool_result 里的 code。
	code = firstString(obj, "code")
	msgText = firstString(obj, "message", "error_description")

	text := firstString(obj, "text")
	if text == "" {
		text = firstString(obj, "content")
	}
	tool := firstString(obj, "tool", "name")
	if tool == "" {
		if sub, ok := obj["tool"].(map[string]any); ok {
			tool = firstString(sub, "name", "tool")
		}
	}
	truncated := firstBool(obj, "truncated")
	dataCopy := append([]byte(nil), trimmed...)

	e := &agent.Event{Text: text, Tool: tool, Data: dataCopy, Truncated: truncated}
	switch typeName {
	case "session":
		e.Kind = agent.EventSession
		e.Text = firstNonEmpty(text, sid)
	case "status":
		e.Kind = agent.EventStatus
	case "text":
		e.Kind = agent.EventText
	case "thinking":
		e.Kind = agent.EventThinking
	case "tool_call":
		// 真实 dsh tool_call: {type, callId, tool, input}；input 非字符串时 JSON 序列化。
		e.Kind = agent.EventToolCall
		e.Text = valueText(obj, "input")
		if e.Text == "" {
			e.Text = text
		}
	case "tool_result":
		// 真实 dsh tool_result: {type, callId, status, result, error?}。
		e.Kind = agent.EventToolResult
		e.Text = valueText(obj, "result")
		if e.Text == "" {
			e.Text = text
		}
	case "plan":
		e.Kind = agent.EventPlan
	case "final":
		e.Kind = agent.EventFinal
		finalText = text
	case "error":
		e.Kind = agent.EventError
		if e.Text == "" {
			e.Text = firstNonEmpty(msgText, text)
		}
	default:
		// 未知但结构合法的 JSON 帧作为 status 保留，不丢弃观察，也不冒充 text/final。
		e.Kind = agent.EventStatus
		if e.Text == "" {
			e.Text = typeName
		}
	}
	return e, sid, finalText, code, msgText
}

func valueText(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func firstBool(m map[string]any, key string) bool {
	if v, ok := m[key]; ok {
		b, _ := v.(bool)
		return b
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func tail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[len(s)-max:]
}
