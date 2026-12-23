// Package acceptance 根据原始 Go 运行树、原件哈希和受权来源验证证据。
// 本地验证不会启动模型、窗口、安装或真实产品入口。
package acceptance

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ErrBlocked 表示缺少可信证据、参数未授权或未验证，不能当作失败结果或通过。
var ErrBlocked = errors.New("BLOCKED")

// ErrFailed 表示原本件中的实际失败，不能重写为 PASS。
var ErrFailed = errors.New("FAILED")

// 实际主机采集器/验收运行者提供来源类别；不从 worker 自报的 real 名称推断。
const (
	SourceLocal       = "local"
	SourceRealEntry   = "real-entry"
	SourceRealWindow  = "real-window"
	SourceRealInstall = "real-install"
)

// Case 是查询/计划副本，不是证据本体。
type Case struct {
	ID, Stage, OS, Entry, Version, EnvDigest, Executable, RunID, TestName, Kind, EvidenceRef, State, Reason string
}

// Observation 的 Test 为完整 Go 测试名（包括父/子层级）。Source 不由 Case 或 worker JSON 提升。
// SHA256 是原采集产物 ArtifactPath 字节的哈希；TestSHA256 是对应原始 Go JSON 字节的哈希；EnvDigest 是环境指纹。
type Observation struct {
	CaptureID, Source, ObservedAt, Host, OS, Entry, Version, RunID, ArtifactPath, SHA256 string
	TestSHA256, EnvDigest                                                                string
	Exit                                                                                 int
	Test                                                                                 string
}

// Ledger 是给独立受权检验入口或展示界面使用的查询副本。State 不可证明来源。
type Ledger struct {
	Cases        []Case
	Observations []Observation
}

// TestRun 保留 Go 包、测试、子测试的层级；ParseTestJSON 重建并判全通过。
type TestRun struct {
	Package string
	Roots   []*TestNode
	Leaves  []string
	valid   bool
}

// TestNode 是一个实际 Go 测试或子测试的节点。
type TestNode struct {
	Package      string
	Name, Status string
	Children     []*TestNode
}

// TestEvent 是 go test -json 的原始字段（小写键）。
type TestEvent struct {
	Action, Package, Test, Output string
}

type testState struct {
	name, status  string
	runs          int
	paused, ended bool
}
type parsedPackage struct {
	name, status      string
	tests             map[string]*testState
	order             []*testState
	output            strings.Builder
	ended, testsEnded bool
}

var validNamePattern = regexp.MustCompile(`^[^\x00-\x1f/]+(?:/[^\x00-\x1f]+)*$`)
var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// NormalizeOS 接受 windows/darwin/linux；去空白、统一小写，不将未知平台当实测。
func NormalizeOS(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "windows":
		return "windows"
	case "darwin":
		return "darwin"
	case "linux":
		return "linux"
	default:
		return ""
	}
}
func validTestName(s string) bool {
	if !validNamePattern.MatchString(s) || s != strings.TrimSpace(s) {
		return false
	}
	for _, p := range strings.Split(s, "/") {
		if p == "" || p != strings.TrimSpace(p) {
			return false
		}
	}
	return true
}
func testParent(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[:i]
	}
	return ""
}
func noTestsMessage(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		if line == "no test files" || strings.HasPrefix(line, "no tests to run") || strings.HasPrefix(line, "testing: warning: no tests to run") {
			return true
		}
	}
	return false
}

// ParseTestJSON 独立解析完整包/测试/子测试层级；每个包必须真实执行并 all-PASS，无空跑、未匹配、skip、fail、缺RUN/终止或重复事件。
// t.Parallel 的 pause/cont 合法（pause 期间容许自身 output 和别的测试事件），但最终须 cont 并 PASS。
// runID 属于 Observation/Ledger 绑定，不要求 go test -json 自己含此字段。结构解析不等于来源认证。
func ParseTestJSON(raw []byte) TestRun {
	pkgs := map[string]*parsedPackage{}
	var order []string
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev TestEvent
		if err := json.Unmarshal(line, &ev); err != nil || ev.Action == "" {
			return TestRun{}
		}
		p := pkgs[ev.Package]
		if ev.Action == "start" {
			if p != nil || ev.Package == "" || !validTestName(ev.Package) {
				return TestRun{}
			}
			pkgs[ev.Package] = &parsedPackage{name: ev.Package, status: "running", tests: map[string]*testState{}}
			order = append(order, ev.Package)
			continue
		}
		if p == nil || p.ended {
			return TestRun{}
		}
		switch ev.Action {
		case "output":
			if p.testsEnded {
				return TestRun{}
			}
			if ev.Test == "" {
				p.output.WriteString(ev.Output)
				continue
			}
			t, has := p.tests[ev.Test]
			if !has || t.runs != 1 || t.ended {
				return TestRun{}
			}
			// Go could emit output during t.Parallel pause. Do not treat that as a failed skip/fail or close.
		case "run", "pass", "fail", "skip", "pause", "cont":
			if ev.Test == "" {
				if p.testsEnded || ev.Action != "pass" && ev.Action != "fail" && ev.Action != "skip" {
					return TestRun{}
				}
				p.ended, p.testsEnded, p.status = true, true, ev.Action
				continue
			}
			if p.testsEnded || !validTestName(ev.Test) {
				return TestRun{}
			}
			t, exists := p.tests[ev.Test]
			if !exists {
				if ev.Action != "run" {
					return TestRun{}
				}
				fresh := &testState{name: ev.Test, status: "running", runs: 1}
				p.tests[ev.Test] = fresh
				p.order = append(p.order, fresh)
				continue
			}
			if ev.Action == "run" || t.runs != 1 || t.ended {
				return TestRun{}
			}
			switch ev.Action {
			case "pass", "fail", "skip":
				// pause 中不能自我推进到终态；其它并发子测试仍互不影响，由各自节点独立核对。
				if t.paused {
					return TestRun{}
				}
				t.ended, t.status = true, ev.Action
			case "pause":
				if t.paused {
					return TestRun{}
				}
				t.paused = true
			case "cont":
				if !t.paused {
					return TestRun{}
				}
				t.paused = false
			}
		case "build-output", "build-fail":
			return TestRun{}
		default:
			return TestRun{}
		}
	}
	if len(order) == 0 {
		return TestRun{}
	}
	run := TestRun{Roots: []*TestNode{}, Leaves: []string{}}
	if len(order) == 1 {
		run.Package = order[0]
	}
	for _, name := range order {
		p, ok := pkgs[name]
		if !ok || p.status != "pass" || !p.ended || noTestsMessage(p.output.String()) {
			return TestRun{}
		}
		for _, t := range p.order {
			if t.runs != 1 || !t.ended || t.paused || t.status != "pass" {
				return TestRun{}
			}
			for up := testParent(t.name); up != ""; up = testParent(up) {
				a, ok := p.tests[up]
				if !ok || a.runs != 1 || !a.ended || a.paused || a.status != "pass" {
					return TestRun{}
				}
			}
		}
		var roots []*TestNode
		for _, t := range p.order {
			if testParent(t.name) == "" {
				roots = append(roots, buildSubtree(p, t.name))
			}
		}
		if len(roots) == 0 {
			return TestRun{}
		}
		slices.SortFunc(roots, func(a, b *TestNode) int { return strings.Compare(a.Name, b.Name) })
		run.Roots = append(run.Roots, roots...)
	}
	for _, root := range run.Roots {
		run.Leaves = append(run.Leaves, leaves(root)...)
	}
	slices.Sort(run.Leaves)
	run.valid = true
	return run
}
func buildSubtree(p *parsedPackage, name string) *TestNode {
	n := &TestNode{Package: p.name, Name: name, Status: p.tests[name].status}
	for _, t := range p.order {
		if testParent(t.name) == name {
			n.Children = append(n.Children, buildSubtree(p, t.name))
		}
	}
	slices.SortFunc(n.Children, func(a, b *TestNode) int { return strings.Compare(a.Name, b.Name) })
	return n
}
func leaves(n *TestNode) []string {
	if len(n.Children) == 0 {
		return []string{n.Name}
	}
	var out []string
	for _, child := range n.Children {
		out = append(out, leaves(child)...)
	}
	return out
}

// Passed 仅对非空、有效、leaf/中间层全为具名 PASS 的树为真；不授予来源信任。
func (r TestRun) Passed() bool {
	if !r.valid || len(r.Roots) == 0 || len(r.Leaves) == 0 {
		return false
	}
	seen := map[string]bool{}
	var walk func([]*TestNode) bool
	walk = func(nodes []*TestNode) bool {
		for _, n := range nodes {
			key := n.Name
			if n.Package != "" {
				key = n.Package + "#" + n.Name
			}
			if n == nil || n.Status != "pass" || !validTestName(n.Name) || seen[key] {
				return false
			}
			seen[key] = true
			for _, child := range n.Children {
				if child == nil || testParent(child.Name) != n.Name {
					return false
				}
			}
			if !walk(n.Children) {
				return false
			}
		}
		return true
	}
	if !walk(r.Roots) {
		return false
	}
	expected := []string{}
	for _, root := range r.Roots {
		expected = append(expected, leaves(root)...)
	}
	slices.Sort(expected)
	return slices.Equal(expected, r.Leaves)
}

// HasTest 验证完整名称确实处于所有 PASS 的树中，或指定父名有实际通过的叶；不会用别的子测试补位。
func (r TestRun) HasTest(name string) bool {
	if !r.Passed() || !validTestName(name) {
		return false
	}
	return slices.Contains(r.Leaves, name) || slices.ContainsFunc(r.Leaves, func(s string) bool { return strings.HasPrefix(s, name+"/") })
}

// SourceVerifier 接口由外部独立受权采集器/验签器注入。VerifySource 应核对真实集装主机/OS/run/窗口/安装的实际原件，不能用自报 Host/PASS 当身份证明。
// 本包不内置真实实现、默认 CLI 不注入，调用方不能凭普通 JSON 选择“可信”。同 OS 用户可写目录不构成隔离。
type SourceVerifier interface {
	VerifySource(obs Observation, artifactRaw, testJSON []byte) bool
}

// Evidence 保存稳定的原字节、原 Go JSON 与实际层级树。
// 注意：构造 Evidence 只完成结构/哈希绑定，绝不等于「来源已受信」；只有 CheckEvidence/CheckCase 通过外部注入的 SourceVerifier 核验才算来源可信。
type Evidence struct {
	Obs   Observation
	Raw   []byte
	Tests []byte
	Tree  TestRun
}

// BindCollectorEvidence 绑定原件哈希与完整具名测试树。它只验证结构自洽（exit=0、SHA256、树全 PASS 且含目标测试），
// 不设置任何可信标志；产品门必须再通过 SourceVerifier 或 CheckCase 完成来源验证。
func BindCollectorEvidence(obs Observation, artifactRaw, testJSON []byte) (Evidence, error) {
	if obs.Exit != 0 {
		return Evidence{}, fmt.Errorf("%w: 命令退出失败", ErrFailed)
	}
	if !digestPattern.MatchString(obs.SHA256) || sha256Hex(artifactRaw) != obs.SHA256 {
		return Evidence{}, fmt.Errorf("%w: 原产物 SHA256 不符", ErrBlocked)
	}
	if !validTestName(obs.Test) || len(testJSON) == 0 {
		return Evidence{}, fmt.Errorf("%w: 缺少具名测试原始 JSON", ErrBlocked)
	}
	tree := ParseTestJSON(testJSON)
	if !tree.Passed() || !tree.HasTest(obs.Test) {
		return Evidence{}, fmt.Errorf("%w: 实际 Go 树层级不通过或测试未匹配", ErrFailed)
	}
	obs.TestSHA256 = sha256Hex(testJSON)
	return Evidence{Obs: obs, Raw: bytes.Clone(artifactRaw), Tests: bytes.Clone(testJSON), Tree: tree}, nil
}
func sha256Hex(raw []byte) string { h := sha256.Sum256(raw); return hex.EncodeToString(h[:]) }
func isRealSource(kind string) bool {
	return kind == SourceRealEntry || kind == SourceRealWindow || kind == SourceRealInstall
}

// CheckEvidence 检查产品门证据：强制调用外部注入的 SourceVerifier 验证来源真实性，并核对类别/CaseID/阶段、OS、RunID、
// 独立 EnvDigest、原产物与测试 JSON 的哈希绑定、具名树覆盖和新鲜度。不信任 Case.State 或任何内存布尔标记。
func CheckEvidence(e Evidence, req Case, verifier SourceVerifier, now time.Time, maxAge time.Duration) error {
	if verifier == nil {
		return fmt.Errorf("%w: 未注入独立来源验证器（SourceVerifier）", ErrBlocked)
	}
	if err := checkEvidenceBindings(e, req, now, maxAge); err != nil {
		return err
	}
	if !verifier.VerifySource(e.Obs, e.Raw, e.Tests) {
		return fmt.Errorf("%w: 独立来源验证器拒绝（worker 自报或伪造原件不可信）", ErrBlocked)
	}
	return nil
}

func checkEvidenceBindings(e Evidence, req Case, now time.Time, maxAge time.Duration) error {
	kind := req.Kind
	if !isRealSource(kind) || !isRealSource(e.Obs.Source) || e.Obs.Source != kind || req.ID == "" || (req.Stage != "" && req.ID != req.Stage+"."+kind) {
		return fmt.Errorf("%w: 类别、CaseID 或 local 证据不适用于产品门", ErrBlocked)
	}
	if !slices.Contains([]string{"m1", "m2", "m3"}, req.Stage) || NormalizeOS(req.OS) == "" {
		return fmt.Errorf("%w: 阶段或目标 OS 缺失/不支持", ErrBlocked)
	}
	if NormalizeOS(req.OS) != e.Obs.OS || e.Obs.Exit != 0 {
		if e.Obs.Exit != 0 {
			return fmt.Errorf("%w: 采集命令非零退出，实际失败不能改写", ErrFailed)
		}
		return fmt.Errorf("%w: OS 或退出状态不通过", ErrBlocked)
	}
	if !validTestName(req.TestName) || req.TestName != e.Obs.Test || !validTestName(e.Obs.Test) {
		return fmt.Errorf("%w: 完整测试名不匹配", ErrBlocked)
	}
	if e.Obs.CaptureID == "" || e.Obs.Host == "" || e.Obs.Entry == "" || e.Obs.Version == "" || e.Obs.RunID == "" || e.Obs.ArtifactPath == "" {
		return fmt.Errorf("%w: 未绑定采样的身份/入口/运行/原文件", ErrBlocked)
	}
	// 环境摘要必须是独立非空指纹（不能用原产物哈希顶替环境摘要）。
	if req.EnvDigest == "" || !digestPattern.MatchString(req.EnvDigest) || e.Obs.EnvDigest != req.EnvDigest {
		return fmt.Errorf("%w: 缺少独立环境指纹 EnvDigest 或不匹配", ErrBlocked)
	}
	if req.RunID != "" && e.Obs.RunID != req.RunID || req.Entry != "" && e.Obs.Entry != req.Entry || req.Version != "" && e.Obs.Version != req.Version {
		return fmt.Errorf("%w: 别的 run/入口/版本不能复用", ErrBlocked)
	}
	if !digestPattern.MatchString(e.Obs.SHA256) || sha256Hex(e.Raw) != e.Obs.SHA256 {
		return fmt.Errorf("%w: 原产物与声明哈希不匹配或被篡改", ErrBlocked)
	}
	if len(e.Tests) == 0 || sha256Hex(e.Tests) != e.Obs.TestSHA256 {
		return fmt.Errorf("%w: 测试 JSON 与受权绑定的 TestSHA256 不一致（禁止替换测试证据）", ErrBlocked)
	}
	if !e.Tree.Passed() || !e.Tree.HasTest(e.Obs.Test) || !sameTree(ParseTestJSON(e.Tests), e.Tree) {
		return fmt.Errorf("%w: Go 原字节与树未绑定或未完整覆盖", ErrFailed)
	}
	// 按 StageRequirements 规范强制核对 CaseID 对应的具名测试（禁止用其它 TestName 绕过）。
	if reqs, err := StageRequirements(req.Stage, req.OS); err == nil {
		for _, spec := range reqs {
			if spec.ID == req.ID {
				if req.TestName != spec.TestName || e.Obs.Test != spec.TestName || !e.Tree.HasTest(spec.TestName) {
					return fmt.Errorf("%w: 测试名与 CaseID %s 要求的规范测试 %s 不符", ErrBlocked, req.ID, spec.TestName)
				}
			}
		}
	}
	// m1.real-entry 必须四家子测试 dsh/claude/codex/reasonix 全部具名 PASS（Plan T15）。
	if req.ID == "m1.real-entry" {
		// 注意：m1.real-entry 的四个厂家子测试证据单元可以各自作为 Observation.Test，因此也允许 obs.Test 指向其中一个具名子测试，
		// 但四家具名子树必须在同一棵通过的树中全部存在。
		for _, sub := range []string{"dsh", "claude", "codex", "reasonix"} {
			if !e.Tree.HasTest("TestAcceptanceM1RealEntry/" + sub) {
				return fmt.Errorf("%w: m1.real-entry 缺少四家具名子测试 %s", ErrBlocked, sub)
			}
		}
	}
	if maxAge <= 0 {
		return fmt.Errorf("%w: 未授权时间窗", ErrBlocked)
	}
	stamp, err := time.Parse(time.RFC3339Nano, e.Obs.ObservedAt)
	if err != nil {
		return fmt.Errorf("%w: 时间不可解析", ErrBlocked)
	}
	if stamp.Before(now.Add(-maxAge)) || stamp.After(now.Add(5*time.Minute)) {
		return fmt.Errorf("%w: 证据过期或超前允许时钟误差", ErrBlocked)
	}
	return nil
}
func sameTree(a, b TestRun) bool {
	if !a.valid || !b.valid || a.Package != b.Package || len(a.Leaves) != len(b.Leaves) || !slices.Equal(a.Leaves, b.Leaves) || len(a.Roots) != len(b.Roots) {
		return false
	}
	for i := range a.Roots {
		if !sameNode(a.Roots[i], b.Roots[i]) {
			return false
		}
	}
	return true
}
func sameNode(a, b *TestNode) bool {
	if a == nil || b == nil || a.Package != b.Package || a.Name != b.Name || a.Status != b.Status || len(a.Children) != len(b.Children) {
		return false
	}
	for i := range a.Children {
		if !sameNode(a.Children[i], b.Children[i]) {
			return false
		}
	}
	return true
}

// CollectorState 是独立受权采集运行者使用的只读校验运行时，由外部代码注入来源验真器并通过可信目录访问原件。
// worker 的 Case.State、Ledger 数据或自报 Host 不被用来判可信。实现并不声称 Go 本身提供 ACL/PKI 隔离。
type CollectorState struct {
	directory string
	verifier  SourceVerifier
}

// NewCollectorState 供受权采集/验收程序显式装配验证器；默认 CLI 不提供，也不从 JSON 还原验证器。
func NewCollectorState(directory string, verifier SourceVerifier) *CollectorState {
	return &CollectorState{directory: directory, verifier: verifier}
}

func contained(root, name string) (string, error) {
	if !filepath.IsAbs(root) {
		return "", ErrBlocked
	}
	root = filepath.Clean(root)
	path := filepath.FromSlash(name)
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	path = filepath.Clean(path)
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || !filepath.IsLocal(rel) {
		return "", ErrBlocked
	}
	return path, nil
}

// CheckCase 从显式受权目录按 Observation.ArtifactPath 读原件与原始 Go JSON（raw 的 testJSON 绑定字段），重核 hash 和实际来源验证器。
// 伪造 State、改 EvidenceRef、复制别的 Case 或 worker 自报原件均无法替代本函数；未注入验真器则拒绝。
func (s *CollectorState) CheckCase(c Case, ledger Ledger, now time.Time, maxAge time.Duration) (Evidence, error) {
	if s == nil || s.verifier == nil {
		return Evidence{}, fmt.Errorf("%w: 未注入外部来源验真器", ErrBlocked)
	}
	verifier := s.verifier
	var obs Observation
	found := 0
	for _, o := range ledger.Observations {
		if c.TestName == "" || o.Test != c.TestName || c.Kind == "" || o.Source != c.Kind || NormalizeOS(c.OS) != NormalizeOS(o.OS) {
			continue
		}
		if c.EvidenceRef == "" || o.CaptureID != c.EvidenceRef {
			continue
		}
		obs = o
		found++
	}
	if found != 1 {
		return Evidence{}, fmt.Errorf("%w: 没找到唯一的匹配原件（状态/引用自报无效）", ErrBlocked)
	}
	path, err := contained(s.directory, obs.ArtifactPath)
	if err != nil {
		return Evidence{}, fmt.Errorf("%w: 原件路径不在获信目录", ErrBlocked)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Evidence{}, fmt.Errorf("%w: 原件不可读或未授权", ErrBlocked)
	}
	if sha256Hex(raw) != obs.SHA256 {
		return Evidence{}, fmt.Errorf("%w: 原产物与 hash 不符或已被改动", ErrBlocked)
	}
	var bundle struct {
		TestJSON []byte `json:"testJSON"`
	}
	if err := json.Unmarshal(raw, &bundle); err != nil || len(bundle.TestJSON) == 0 {
		return Evidence{}, fmt.Errorf("%w: 原件缺独立 Go JSON，不能将测试输出本身当授权", ErrBlocked)
	}
	if !verifier.VerifySource(obs, raw, bundle.TestJSON) {
		return Evidence{}, fmt.Errorf("%w: 独立来源验证器未核准（worker 自报不可信）", ErrBlocked)
	}
	ev, err := BindCollectorEvidence(obs, raw, bundle.TestJSON)
	if err != nil {
		return Evidence{}, err
	}
	// CheckCase 上面已调用 verifier.VerifySource 核准来源，此处复用其余绑定检查。
	if err := checkEvidenceBindings(ev, c, now, maxAge); err != nil {
		return Evidence{}, err
	}
	return ev, nil
}

// InputError 是命令行参数错误。
type InputError struct{ Message string }

// Error 返回诊断。
func (e InputError) Error() string { return e.Message }

// StageRequirements 严格按计划任务 15 的表：M1 三产品门、M3 真窗门；M2 无独立实机门，不能自造 CaseID。
func StageRequirements(stage, osName string) ([]Case, error) {
	o := NormalizeOS(osName)
	if o == "" {
		return nil, InputError{"OS 必须为 windows/darwin/linux"}
	}
	switch stage {
	case "m1":
		return []Case{{ID: "m1.real-entry", Stage: stage, OS: o, Kind: SourceRealEntry, TestName: "TestAcceptanceM1RealEntry"}, {ID: "m1.real-window", Stage: stage, OS: o, Kind: SourceRealWindow, TestName: "TestAcceptanceM1RealEntry/window"}, {ID: "m1.real-install", Stage: stage, OS: o, Kind: SourceRealInstall, TestName: "TestAcceptanceM1RealEntry/install"}}, nil
	case "m3":
		return []Case{{ID: "m3.real-window", Stage: stage, OS: o, Kind: SourceRealWindow, TestName: "TestAcceptanceM3ActualWindow"}}, nil
	case "m2":
		return []Case{}, fmt.Errorf("%w: m2 没有独立实机 CaseID（本地编排证据不得升级）", ErrBlocked)
	default:
		return nil, InputError{"stage 必须为 m1/m2/m3"}
	}
}
