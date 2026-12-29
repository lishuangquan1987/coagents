package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"coagents/internal/agent"
)

// HostConfig 配置 ACP 客户端侧宿主能力。
type HostConfig struct {
	Policy          agent.HostPolicy
	ApprovalPolicy  agent.ApprovalPolicy
	RequestApproval RequestApprovalFunc
	// AllowPermission 可选窄覆盖：仅由 Driver 的只读 outbox 白名单模式注入；nil 时保持
	// never/ask 原有拒绝语义。返回 true 的请求也只允许选协议的 allow_once。
	AllowPermission   func(params json.RawMessage) bool
	MaxTerminalOutput int
	Cwd               string // 会话工作目录：相对路径以此为基准解析，而非驱动进程 cwd
	// Gate 是写域准入门（engine 装配处把 ScopeManager.Admit 适配注入）。
	// 非 nil 时，宿主在每次实际执行 fs/terminal 写/读类动作与权限 RPC 前先过 Admit；
	// 被拒绝时返回结构化 HostError（scope-blocked）且绝不执行该动作，并记录供驱动上报。
	Gate     agent.AdmitGate
	RunID    string
	IntentID string
	Member   string
	// RepoIdentity 是 Engine 侧规范仓库身份；逐工具写键换算回仓库相对键时必须带同一身份，
	// 否则预留覆盖校验会因 Identity 不等而误拒合法写。
	RepoIdentity string
	Frozen       agent.GatePermission
}

type terminalSession struct {
	id      string
	cmd     *exec.Cmd
	stdout  *boundedBuffer
	mu      sync.Mutex
	done    chan struct{}
	doneErr error
	reaped  bool
}

type boundedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
	full  bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	rem := b.limit - b.buf.Len()
	if rem <= 0 {
		b.full = b.full || len(p) > 0
		return n, nil
	}
	if len(p) > rem {
		b.buf.Write(p[:rem])
		b.full = true
	} else {
		b.buf.Write(p)
	}
	return n, nil
}

func (b *boundedBuffer) Snapshot() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String(), b.full
}

// Host 实现 agent 向客户端发起的 fs/terminal/permission 请求，严格按 HostPolicy 门控。
type Host struct {
	policy          agent.HostPolicy
	approver        *Approver
	apprPol         agent.ApprovalPolicy
	allowPermission func(params json.RawMessage) bool
	maxOutput       int
	baseCwd         string
	gate            agent.AdmitGate
	runID           string
	intentID        string
	member          string
	repoID          string
	frozen          agent.GatePermission

	mu        sync.Mutex
	terminals map[string]*terminalSession
	termSeq   atomic.Int64
	closed    bool
	denials   []hostGateDenial
}

// hostGateDenial 记录一次被准入门拒绝的宿主动作，供驱动在整轮结束时如实上报。
type hostGateDenial struct {
	Method   string
	Decision agent.GateDecision
}

// NewHost 创建宿主能力执行器。
func NewHost(cfg HostConfig) *Host {
	limit := cfg.MaxTerminalOutput
	if limit <= 0 {
		limit = 1 << 20
	}
	return &Host{
		policy:          cfg.Policy,
		approver:        NewApprover(cfg.RequestApproval),
		apprPol:         cfg.ApprovalPolicy,
		allowPermission: cfg.AllowPermission,
		maxOutput:       limit,
		baseCwd:         cfg.Cwd,
		gate:            cfg.Gate,
		runID:           cfg.RunID,
		intentID:        cfg.IntentID,
		member:          cfg.Member,
		repoID:          cfg.RepoIdentity,
		frozen:          cfg.Frozen,
		terminals:       make(map[string]*terminalSession),
	}
}

// admitScope 在执行副作用前对单次宿主动作做写域准入；拒绝时返回结构化 HostError 并记录。
// Plan 一律用 DescribeHostActionIn 的输出填充（与实际执行共用路径解析），不用模型自述。
func (h *Host) admitScope(method string, params json.RawMessage) *agent.HostError {
	return h.AdmitHostAction(method, params)
}

// AdmitHostAction 是宿主单次动作的写域准入门入口（导出以便组合测试与审计核对）；
// 行为与内部各工具执行前的 admitScope 完全一致：拒绝返回结构化 HostError 并记录，绝不执行。
func (h *Host) AdmitHostAction(method string, params json.RawMessage) *agent.HostError {
	if h.gate == nil {
		return nil
	}
	kind := "tool"
	if method == "session/request_permission" {
		kind = "rpc"
	}
	plan, err := DescribeHostActionIn(h.policy, h.baseCwd, method, params)
	if err != nil {
		// DescribeHostActionIn 正常不返回错误；保守按 Unknown 域继续走门，不静默绕过。
		plan = agent.ActionPlan{EntryProfile: "acp-host", Tool: method, Operation: method}
		plan.WriteKeys = agent.DomainSet{Complete: false, UnknownCause: "describe host action failed: " + err.Error()}
	}
	dec := h.gate.AdmitAction(agent.GateRequest{
		IntentID: h.intentID, RunID: h.runID, Member: h.member, RepoIdentity: h.repoID,
		Kind: kind, Tool: plan.Tool, Plan: plan, Args: params, Cwd: h.baseCwd,
		Frozen: h.frozen,
	})
	if dec.Allowed {
		return nil
	}
	h.mu.Lock()
	h.denials = append(h.denials, hostGateDenial{Method: method, Decision: dec})
	h.mu.Unlock()
	return &agent.HostError{
		Code:    CodeUnsupported,
		Message: "scope-blocked (" + dec.Status + "): " + strings.Join(dec.Reasons, "; "),
	}
}

// GateDenials 返回本会话宿主被准入门拒绝的动作记录。
func (h *Host) GateDenials() []hostGateDenial {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]hostGateDenial(nil), h.denials...)
}

// Handle 按方法名执行宿主请求；不支持、未授权或参数非法一律返回 *agent.HostError。
func (h *Host) Handle(ctx context.Context, method string, params json.RawMessage) (any, *agent.HostError) {
	switch method {
	case "fs/read_text_file":
		return h.readFile(params)
	case "fs/write_text_file":
		return h.writeFile(params)
	case "terminal/create":
		return h.termCreate(params)
	case "terminal/output":
		return h.termOutput(params)
	case "terminal/wait_for_exit":
		return h.termWait(ctx, params)
	case "terminal/kill":
		return h.termKill(params)
	case "terminal/release":
		return h.termRelease(params)
	case "session/request_permission":
		// 权限 RPC 同样先过准入门：Cancelling/Unknown 屏障存在时不向审批通道发送请求。
		if herr := h.admitScope("session/request_permission", params); herr != nil {
			return nil, herr
		}
		return h.approver.handlePermission(ctx, h.policy, h.apprPol, params, h.allowPermission)
	default:
		return nil, &agent.HostError{Code: CodeMethodNotFound, Message: "method not found: " + method}
	}
}

func invalidParams(msg string) *agent.HostError {
	return &agent.HostError{Code: CodeInvalidParams, Message: msg}
}

func denied(msg string) *agent.HostError {
	return &agent.HostError{Code: CodeUnsupported, Message: msg}
}

// canonicalPath 解析符号链接后的规范路径（用于路径逃逸判断）；不存在路径解析最近存在祖先。
func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return normalizeCase(resolved), nil
	}
	// 写入新文件时目标本身可能不存在：向上找到存在祖先做 EvalSymlinks 再拼回剩余部分。
	rest := []string{filepath.Base(abs)}
	cur := filepath.Dir(abs)
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, reverseStrings(rest)...)
			return normalizeCase(filepath.Join(parts...)), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return normalizeCase(abs), nil
		}
		rest = append(rest, filepath.Base(cur))
		cur = parent
	}
}

func reverseStrings(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[len(in)-1-i] = s
	}
	return out
}

func normalizeCase(p string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

func pathWithin(child, root string) bool {
	rel, err := filepath.Rel(root, child)
	if err != nil || rel == ".." {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// allowedReadRoots 返回允许读取的根集合：WritableRoots 非空时加上会话 cwd（若 cwd 非空）；
// WritableRoots 为空时退回到会话 cwd 作为默认允许根。
func allowedReadRoots(policy agent.HostPolicy, cwd string) []string {
	var roots []string
	roots = append(roots, policy.WritableRoots...)
	if strings.TrimSpace(cwd) != "" {
		roots = append(roots, cwd)
	} else if len(roots) == 0 {
		return nil
	}
	return dedupStrings(roots)
}

// allowedWriteRoots 返回允许写入的根集合（严格使用 WritableRoots）。
func allowedWriteRoots(policy agent.HostPolicy) []string {
	return dedupStrings(policy.WritableRoots)
}

func dedupStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if strings.TrimSpace(s) == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// resolvePathInRoots 是 Host 执行路径校验与 ActionPlan 域解析共用的路径解析函数：
// 相对路径基于会话 cwd 解析，再经 EvalSymlinks（含最近存在祖先）规范化并校验 roots 边界。
func resolvePathInRoots(roots []string, cwd, rawPath string) (string, error) {
	if strings.TrimSpace(rawPath) == "" {
		return "", fmt.Errorf("path is required")
	}
	resolvedInput := rawPath
	if !filepath.IsAbs(rawPath) && strings.TrimSpace(cwd) != "" {
		resolvedInput = filepath.Join(cwd, rawPath)
	}
	cand, err := canonicalPath(resolvedInput)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", rawPath, err)
	}
	for _, r := range roots {
		croot, err := canonicalPath(r)
		if err != nil {
			continue
		}
		if pathWithin(cand, croot) {
			return cand, nil
		}
	}
	return "", fmt.Errorf("path %q escapes allowed roots", rawPath)
}

func domainIdentityForPath(policy agent.HostPolicy, cwd, resolvedPath string) string {
	// Identity 填所属规范根（优先 WritableRoots[0] 规范路径，否则 cwd 规范路径）；
	// Resource 统一填规范绝对目标路径（已在 DomainKey 注释/报告中说明）。
	for _, r := range policy.WritableRoots {
		if cr, err := canonicalPath(r); err == nil && pathWithin(resolvedPath, cr) {
			return cr
		}
	}
	if cwd != "" {
		if cc, err := canonicalPath(cwd); err == nil && pathWithin(resolvedPath, cc) {
			return cc
		}
	}
	if len(policy.WritableRoots) > 0 {
		if cr, err := canonicalPath(policy.WritableRoots[0]); err == nil {
			return cr
		}
	}
	return ""
}

func (h *Host) resolveAllowedPath(rawPath string, write bool) (string, *agent.HostError) {
	roots := allowedWriteRoots(h.policy)
	if !write {
		roots = allowedReadRoots(h.policy, h.baseCwd)
	}
	path, err := resolvePathInRoots(roots, h.baseCwd, rawPath)
	if err != nil {
		if strings.TrimSpace(rawPath) == "" {
			return "", invalidParams(err.Error())
		}
		return "", denied(err.Error())
	}
	return path, nil
}

func (h *Host) readFile(params json.RawMessage) (any, *agent.HostError) {
	if !h.policy.ReadFiles {
		return nil, denied("host read_text_file capability not enabled")
	}
	var p struct {
		Path  string `json:"path"`
		Line  *int   `json:"line"`
		Limit *int   `json:"limit"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, invalidParams("invalid fs/read_text_file params: " + err.Error())
	}
	if p.Line != nil && *p.Line < 1 {
		return nil, invalidParams("line must be >= 1 (1-based)")
	}
	if p.Limit != nil && *p.Limit < 0 {
		return nil, invalidParams("limit must be >= 0")
	}
	path, herr := h.resolveAllowedPath(p.Path, false)
	if herr != nil {
		return nil, herr
	}
	// 实际读文件之前过写域准入门（Cancelling 期间连不相交只读也拒绝）。
	if herr := h.admitScope("fs/read_text_file", params); herr != nil {
		return nil, herr
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, &agent.HostError{Code: CodeInternalError, Message: "read file failed: " + err.Error()}
	}
	if p.Line != nil || p.Limit != nil {
		lines := splitLinesKeepEnds(string(data))
		start := 0
		if p.Line != nil && *p.Line-1 < len(lines) {
			start = *p.Line - 1
		} else if p.Line != nil {
			return map[string]any{"content": ""}, nil
		}
		if start < 0 {
			start = 0
		}
		// 无溢出的区间上限计算：避免 start+*p.Limit 在超大 Limit 时回绕为负数导致切片 panic。
		end := len(lines)
		if p.Limit != nil {
			if *p.Limit <= 0 || *p.Limit < end-start {
				end = start + *p.Limit
			}
		}
		if end < start {
			end = start
		}
		joined := strings.Join(lines[start:end], "")
		joined = strings.TrimSuffix(joined, "\n")
		return map[string]any{"content": joined}, nil
	}
	return map[string]any{"content": string(data)}, nil
}

func splitLinesKeepEnds(s string) []string {
	var out []string
	for len(s) > 0 {
		idx := strings.IndexByte(s, '\n')
		if idx < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:idx+1])
		s = s[idx+1:]
	}
	return out
}

func (h *Host) writeFile(params json.RawMessage) (any, *agent.HostError) {
	if !h.policy.WriteFiles {
		return nil, denied("host write_text_file capability not enabled")
	}
	var p struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, invalidParams("invalid fs/write_text_file params: " + err.Error())
	}
	if p.Path == "" || p.Content == nil {
		return nil, invalidParams("fs/write_text_file requires path and content")
	}
	path, herr := h.resolveAllowedPath(p.Path, true)
	if herr != nil {
		return nil, herr
	}
	// 实际写盘（含 MkdirAll 的目录副作用）之前过写域准入门。
	if herr := h.admitScope("fs/write_text_file", params); herr != nil {
		return nil, herr
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, &agent.HostError{Code: CodeInternalError, Message: "create parent directory: " + err.Error()}
	}
	if err := os.WriteFile(path, []byte(*p.Content), 0o644); err != nil {
		return nil, &agent.HostError{Code: CodeInternalError, Message: "write file failed: " + err.Error()}
	}
	// ACP 规范成功写文件返回空对象 result {}（注意必须非 nil 空 map 才会编码为 {} 而非 null）。
	return map[string]any{}, nil
}

func (h *Host) termCreate(params json.RawMessage) (any, *agent.HostError) {
	if !h.policy.Terminal {
		return nil, denied("host terminal capability not enabled")
	}
	var p struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
		Cwd     string   `json:"cwd"`
		Env     []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"env"`
		OutputByteLimit *int `json:"outputByteLimit"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, invalidParams("invalid terminal/create params: " + err.Error())
	}
	if strings.TrimSpace(p.Command) == "" {
		return nil, invalidParams("terminal/create requires command")
	}
	if p.OutputByteLimit != nil && *p.OutputByteLimit < 0 {
		return nil, invalidParams("outputByteLimit must be >= 0")
	}
	cwd := p.Cwd
	if cwd == "" {
		if h.baseCwd != "" {
			cwd = h.baseCwd
		} else if len(h.policy.WritableRoots) > 0 {
			cwd = h.policy.WritableRoots[0]
		}
	}
	cwdResolved, herr := h.resolveAllowedPath(cwd, false)
	if herr != nil {
		return nil, herr
	}
	if fi, err := os.Stat(cwdResolved); err != nil || !fi.IsDir() {
		return nil, invalidParams("terminal cwd is not an accessible directory")
	}
	// 实际启动进程之前过写域准入门；terminal 进程域是 Unknown，有活跃屏障时一律拒绝。
	if herr := h.admitScope("terminal/create", params); herr != nil {
		return nil, herr
	}

	argv := append([]string{p.Command}, p.Args...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwdResolved
	env := os.Environ()
	for _, kv := range p.Env {
		env = append(env, kv.Name+"="+kv.Value)
	}
	cmd.Env = env
	configureACPCommand(cmd)

	limit := h.maxOutput
	if p.OutputByteLimit != nil && *p.OutputByteLimit > 0 {
		limit = *p.OutputByteLimit
		if limit > h.maxOutput {
			limit = h.maxOutput
		}
	}
	sess := &terminalSession{
		id:     fmt.Sprintf("term-%d", h.termSeq.Add(1)),
		cmd:    cmd,
		stdout: &boundedBuffer{limit: limit},
		done:   make(chan struct{}),
	}
	cmd.Stdout = sess.stdout
	cmd.Stderr = sess.stdout
	if err := cmd.Start(); err != nil {
		return nil, &agent.HostError{Code: CodeInternalError, Message: "terminal start failed: " + err.Error()}
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = killOwnedTree(cmd)
		_ = cmd.Wait()
		return nil, denied("host is closed")
	}
	h.terminals[sess.id] = sess
	h.mu.Unlock()

	go func(s *terminalSession) {
		err := s.cmd.Wait()
		s.mu.Lock()
		s.doneErr = err
		s.reaped = true
		s.mu.Unlock()
		close(s.done)
	}(sess)

	return map[string]any{"terminalId": sess.id}, nil
}

func (h *Host) getTerm(params json.RawMessage) (*terminalSession, *agent.HostError) {
	var p struct {
		TerminalID string `json:"terminalId"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, invalidParams("invalid terminal params: " + err.Error())
	}
	if p.TerminalID == "" {
		return nil, invalidParams("terminalId is required")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	sess, ok := h.terminals[p.TerminalID]
	if !ok {
		return nil, denied("unknown terminalId: " + p.TerminalID)
	}
	return sess, nil
}

func (h *Host) termOutput(params json.RawMessage) (any, *agent.HostError) {
	if !h.policy.Terminal {
		return nil, denied("host terminal capability not enabled")
	}
	sess, herr := h.getTerm(params)
	if herr != nil {
		return nil, herr
	}
	out, full := sess.stdout.Snapshot()
	res := map[string]any{
		"output":    out,
		"truncated": full,
	}
	select {
	case <-sess.done:
		res["exitStatus"] = map[string]any{"exitCode": exitCodeOf(sess.cmd)}
	default:
	}
	return res, nil
}

func (h *Host) termWait(ctx context.Context, params json.RawMessage) (any, *agent.HostError) {
	if !h.policy.Terminal {
		return nil, denied("host terminal capability not enabled")
	}
	sess, herr := h.getTerm(params)
	if herr != nil {
		return nil, herr
	}
	select {
	case <-sess.done:
		return map[string]any{"exitStatus": map[string]any{"exitCode": exitCodeOf(sess.cmd)}}, nil
	case <-ctx.Done():
		return nil, &agent.HostError{Code: CodeInternalError, Message: "wait_for_exit canceled: " + ctx.Err().Error()}
	}
}

func exitCodeOf(cmd *exec.Cmd) int {
	if cmd.ProcessState != nil {
		return cmd.ProcessState.ExitCode()
	}
	return 0
}

func (h *Host) termKill(params json.RawMessage) (any, *agent.HostError) {
	if !h.policy.Terminal {
		return nil, denied("host terminal capability not enabled")
	}
	sess, herr := h.getTerm(params)
	if herr != nil {
		return nil, herr
	}
	select {
	case <-sess.done:
	default:
		if err := killOwnedTree(sess.cmd); err != nil {
			return nil, &agent.HostError{Code: CodeUnsupported, Message: "kill terminal failed: " + err.Error()}
		}
	}
	return map[string]any{}, nil
}

func (h *Host) termRelease(params json.RawMessage) (any, *agent.HostError) {
	if !h.policy.Terminal {
		return nil, denied("host terminal capability not enabled")
	}
	// 先校验 terminalId 非空（缺失仍是 -32602）
	var probe struct {
		TerminalID string `json:"terminalId"`
	}
	if err := json.Unmarshal(params, &probe); err != nil || probe.TerminalID == "" {
		return nil, invalidParams("terminalId is required")
	}
	sess, herr := h.getTerm(params)
	if herr != nil {
		return nil, herr
	}
	h.mu.Lock()
	delete(h.terminals, sess.id)
	h.mu.Unlock()
	select {
	case <-sess.done:
	default:
		if err := killOwnedTree(sess.cmd); err != nil {
			return nil, &agent.HostError{Code: CodeUnsupported, Message: "release terminal kill failed: " + err.Error()}
		}
		select {
		case <-sess.done:
		case <-time.After(5 * time.Second):
			return nil, &agent.HostError{Code: CodeInternalError, Message: "release timed out waiting for terminal exit"}
		}
	}
	return map[string]any{}, nil
}

// Close 清理宿主打开的所有终端子进程并回收。
func (h *Host) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	list := make([]*terminalSession, 0, len(h.terminals))
	for _, s := range h.terminals {
		list = append(list, s)
	}
	h.terminals = make(map[string]*terminalSession)
	h.mu.Unlock()

	for _, s := range list {
		select {
		case <-s.done:
		default:
			_ = killOwnedTree(s.cmd)
		}
	}
}

// DescribeHostAction 为宿主动作生成读写域声明（兼容旧调用方，cwd 为空时使用 args 内绝对路径）。
// 只有成熟声明 profile（明确单文件 fs/read_text_file、fs/write_text_file 且在允许根内）
// 才能给出 Complete=true 的 path DomainKey；shell/程序/未声明工具/解析失败一律 Complete=false。
func DescribeHostAction(policy agent.HostPolicy, method string, args json.RawMessage) (agent.ActionPlan, error) {
	return DescribeHostActionIn(policy, "", method, args)
}

// DescribeHostActionIn 与 DescribeHostAction 相同，但显式传入会话 cwd 作为相对路径解析基准，
// 与 Host 的实际执行路径解析共用 resolvePathInRoots，保证声明的写键就是实际写入的文件。
// DomainKey 约定：Kind="path"，Identity=所属规范根路径，Resource=规范绝对目标路径。
func DescribeHostActionIn(policy agent.HostPolicy, cwd, method string, args json.RawMessage) (agent.ActionPlan, error) {
	plan := agent.ActionPlan{
		EntryProfile: "acp-host",
		Tool:         method,
		Operation:    method,
	}

	unknown := func(cause string) (agent.ActionPlan, error) {
		plan.ReadKeys = agent.DomainSet{
			Complete:     false,
			Keys:         nil,
			UnknownCause: cause,
			EvidenceRef:  string(args),
		}
		plan.WriteKeys = agent.DomainSet{
			Complete:     false,
			Keys:         nil,
			UnknownCause: cause,
			EvidenceRef:  string(args),
		}
		return plan, nil
	}

	switch method {
	case "fs/read_text_file":
		var p struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.Path) == "" {
			return unknown("fs/read_text_file args missing or malformed path; original=" + string(args))
		}
		if !policy.ReadFiles {
			return unknown("HostPolicy.ReadFiles=false; read not admitted")
		}
		path, err := resolvePathInRoots(allowedReadRoots(policy, cwd), cwd, p.Path)
		if err != nil {
			return unknown("read path not in allowed roots or unresolvable: " + err.Error() + "; original=" + string(args))
		}
		key := agent.DomainKey{Kind: "path", Identity: domainIdentityForPath(policy, cwd, path), Resource: path}
		plan.ReadKeys = agent.DomainSet{Complete: true, Keys: []agent.DomainKey{key}, EvidenceRef: string(args)}
		plan.WriteKeys = agent.DomainSet{Complete: true, Keys: []agent.DomainKey{}, EvidenceRef: string(args)}
		return plan, nil

	case "fs/write_text_file":
		var p struct {
			Path    string  `json:"path"`
			Content *string `json:"content"`
		}
		if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.Path) == "" || p.Content == nil {
			return unknown("fs/write_text_file args missing path/content; original=" + string(args))
		}
		if !policy.WriteFiles {
			return unknown("HostPolicy.WriteFiles=false; write not admitted")
		}
		path, err := resolvePathInRoots(allowedWriteRoots(policy), cwd, p.Path)
		if err != nil {
			return unknown("write path not in allowed write roots or unresolvable: " + err.Error() + "; original=" + string(args))
		}
		key := agent.DomainKey{Kind: "path", Identity: domainIdentityForPath(policy, cwd, path), Resource: path}
		plan.ReadKeys = agent.DomainSet{Complete: true, Keys: []agent.DomainKey{}, EvidenceRef: string(args)}
		plan.WriteKeys = agent.DomainSet{Complete: true, Keys: []agent.DomainKey{key}, EvidenceRef: string(args)}
		return plan, nil

	case "session/request_permission":
		// 权限协商本身不触碰任何共享资源（真正的工具随后仍逐个过门）；
		// 声明为完整空域，避免在审批通道上必然 scope-blocked。
		plan.ReadKeys = agent.DomainSet{Complete: true, Keys: []agent.DomainKey{}, EvidenceRef: string(args)}
		plan.WriteKeys = agent.DomainSet{Complete: true, Keys: []agent.DomainKey{}, EvidenceRef: string(args)}
		return plan, nil

	case "terminal/create", "terminal/output", "terminal/wait_for_exit", "terminal/kill", "terminal/release":
		// 已知限制：非成熟 terminal profile 声明域 Unknown，写域 Complete=false 在 Admit 中必然阻断。
		// 这是任务 9「非成熟 profile=Unknown 不可判不交」的诚实语义，不是有活跃屏障才拒。
		return unknown("terminal process may read/write arbitrary resources (pipes, redirection, child processes); no finite domain proof")
	default:
		return unknown("no mature profile declared for method " + method + "; cannot prove finite domain; original=" + string(args))
	}
}
