package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/acp"
)

// 重开测试只使用 t.TempDir() 作为 GlobalDir、缺失的 dsh 入口和归档夹具：
// 不打开真窗、不调用真实模型/桥接、不触碰系统剪贴板或真实用户目录。

// countingProber 记录探测调用次数；重开恢复只读归档，不得触发任何探测/驱动/模型调用。
type countingProber struct {
	calls atomic.Int32
}

func (p *countingProber) Probe(context.Context, string, string, string) (agent.ProbeResult, error) {
	p.calls.Add(1)
	return agent.ProbeResult{}, errors.New("重开恢复不得触发探测或驱动调用")
}

// fixtureArchiveSession / fixtureArchive 按 <GlobalDir>/runs/<runID>/run.json 的落盘契约构造夹具，
// 与生产归档结构独立定义，避免测试只验证实现内部的同一份结构体。
type fixtureArchiveSession struct {
	ID            string `json:"id"`
	Dir           string `json:"dir"`
	Frozen        bool   `json:"frozen"`
	DefaultRole   string `json:"defaultRole"`
	Model         string `json:"model"`
	DriverID      string `json:"driverId"`
	FrozenSummary string `json:"frozenSummary"`
	BackendSessID string `json:"backendSessId"`
	Closed        bool   `json:"closed"`
}

type fixtureArchive struct {
	Version   int                   `json:"version"`
	RunID     string                `json:"runId"`
	Seq       uint64                `json:"seq"`
	StartedAt time.Time             `json:"startedAt"`
	UpdatedAt time.Time             `json:"updatedAt"`
	Session   fixtureArchiveSession `json:"session"`
	Run       RunProjection         `json:"run"`
}

func newFixtureArchive(runID, sessionID, dir, role string, started, updated time.Time, final string) fixtureArchive {
	return fixtureArchive{
		Version: 1, RunID: runID, Seq: 1, StartedAt: started, UpdatedAt: updated,
		Session: fixtureArchiveSession{
			ID: sessionID, Dir: dir, Frozen: true, DefaultRole: role,
			DriverID:      "dsh-native",
			FrozenSummary: "默认角色 " + role + " · 驱动 dsh-native · 模型 跟随 CLI 默认（启动后规则只读冻结）",
		},
		Run: RunProjection{
			RunID: runID, Status: "completed", Model: "跟随 CLI 默认", Driver: "dsh-native", DriverID: "dsh-native",
			Caps: agent.Caps{Sandbox: true}, ExitCode: 0, HasExitCode: true, Final: final,
			ProcessTreeReaped: true, OutputsClosed: true, ToolsStopped: true, EffectsStopped: true,
		},
	}
}

func writeFixtureArchiveAt(t *testing.T, globalDir, dirName string, a fixtureArchive) string {
	t.Helper()
	b, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		t.Fatalf("编码归档夹具: %v", err)
	}
	dir := filepath.Join(globalDir, "runs", dirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("创建归档夹具目录: %v", err)
	}
	path := filepath.Join(dir, "run.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("写入归档夹具: %v", err)
	}
	return path
}

func writeFixtureArchive(t *testing.T, globalDir string, a fixtureArchive) string {
	t.Helper()
	return writeFixtureArchiveAt(t, globalDir, a.RunID, a)
}

func writeFixturePrompt(t *testing.T, globalDir, runID, prompt string) {
	t.Helper()
	dir := filepath.Join(globalDir, "runs", runID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("创建 prompt 夹具目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "prompt.txt"), []byte(prompt), 0o600); err != nil {
		t.Fatalf("写入 prompt 夹具: %v", err)
	}
}

func readFixtureArchive(t *testing.T, globalDir, runID string) fixtureArchive {
	t.Helper()
	// Windows 上写方以 rename 替换 run.json 时，读者的 os.ReadFile 可能瞬时遇到共享冲突；
	// 生产写方已有 rename 重试，测试读取也做有限重试，避免把正常替换判成归档损坏。
	var lastErr error
	for attempt := 0; attempt < 25; attempt++ {
		a, err := tryReadFixtureArchive(globalDir, runID)
		if err == nil {
			return a
		}
		lastErr = err
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("读取/解析 run %s 归档失败: %v", runID, lastErr)
	return fixtureArchive{}
}

// tryReadFixtureArchive 读取归档但不触发 Fatal，供写方仍在落盘的轮询路径重试使用。
func tryReadFixtureArchive(globalDir, runID string) (fixtureArchive, error) {
	b, err := os.ReadFile(filepath.Join(globalDir, "runs", runID, "run.json"))
	if err != nil {
		return fixtureArchive{}, err
	}
	var a fixtureArchive
	if err := json.Unmarshal(b, &a); err != nil {
		return fixtureArchive{}, err
	}
	return a, nil
}

// fixtureArchiveEvent 按 events.jsonl 行契约解析事件追加日志（独立于实现结构体）。
type fixtureArchiveEvent struct {
	Seq        int       `json:"seq"`
	Kind       string    `json:"kind"`
	Text       string    `json:"text"`
	Tool       string    `json:"tool,omitempty"`
	Truncated  bool      `json:"truncated,omitempty"`
	RecordedAt time.Time `json:"recordedAt"`
}

func eventsLogPath(globalDir, runID string) string {
	return filepath.Join(globalDir, "runs", runID, "events.jsonl")
}

func readFixtureEvents(t *testing.T, globalDir, runID string) []fixtureArchiveEvent {
	t.Helper()
	b, err := os.ReadFile(eventsLogPath(globalDir, runID))
	if err != nil {
		t.Fatalf("读取 run %s 的 events.jsonl 失败: %v", runID, err)
	}
	var out []fixtureArchiveEvent
	for i, line := range bytes.Split(b, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var ev fixtureArchiveEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			t.Fatalf("run %s 的 events.jsonl 第 %d 行无法解析: %v（行=%q）", runID, i+1, err, string(line))
		}
		out = append(out, ev)
	}
	return out
}

func waitFixtureArchive(t *testing.T, globalDir, runID string, ok func(fixtureArchive) bool) fixtureArchive {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	path := filepath.Join(globalDir, "runs", runID, "run.json")
	var last fixtureArchive
	var lastErr error
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil {
			var a fixtureArchive
			if err = json.Unmarshal(b, &a); err == nil {
				last = a
				if ok == nil || ok(a) {
					return a
				}
			}
		}
		lastErr = err
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待 run %s 归档超时：last=%+v err=%v", runID, last, lastErr)
	return last
}

func archiveDirNames(t *testing.T, globalDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(globalDir, "runs"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("读取 runs 目录失败: %v", err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

func injectMissingDSH(eng *LocalEngine, dir string) {
	eng.mu.Lock()
	defer eng.mu.Unlock()
	eng.proj.Discovery.Instances = []DriverInstance{{
		ID: "dsh-missing", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH",
		Path: filepath.Join(dir, "no-such-dsh.exe"), Status: agent.AgentAvailable,
		Caps: agent.Caps{Sandbox: true},
	}}
}

// ensureGitWorktree 在高负载 Windows 上对 git 只读工作区检查做有限重试；只用于测试前置，
// 不改变被测 open-workspace 的校验逻辑（仓库/校验失败由真实 git 决定）。
func ensureGitWorktree(t *testing.T, repo string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var lastErr error
	var lastOut []byte
	for {
		out, err := exec.Command("git", "-C", repo, "rev-parse", "--is-inside-work-tree").CombinedOutput()
		lastErr, lastOut = err, out
		if err == nil && strings.TrimSpace(string(out)) == "true" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("git 工作区检查反复失败：%v %s", lastErr, lastOut)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// submitOpenWorkspace 通过真实 open-workspace 命令打开 Git 工作区；只对 Windows 高负载下 git 只读检查
// 的瞬时失败做有限重试（失败发生在会话创建前，重试不产生半启动状态）。
func submitOpenWorkspace(t *testing.T, eng *LocalEngine, repo, role string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		err := eng.Submit(Command{Kind: "open-workspace", Workspace: repo, Role: role})
		if err == nil {
			return
		}
		// 生产已通过 worktree.CheckGitWorktree 内部重试 3 次；瞬态无法校验时测试仍容忍 15s 内有限外部重试，
		// 其它错误立即 Fatal。确定性非 Git 与瞬态“无法校验 Git 工作区”的消息语义不同，不可混淆。
		if (!strings.Contains(err.Error(), "非 Git 工作区") && !strings.Contains(err.Error(), "无法校验 Git 工作区")) || time.Now().After(deadline) {
			t.Fatalf("open-workspace: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// newTestSession 直接在引擎内建一个未冻结工作会话（临时目录，不调用 git），
// 供只测归档/RunTurn/恢复机制而不测工作区校验的测试使用。
func newTestSession(t *testing.T, eng *LocalEngine, role string) string {
	t.Helper()
	dir := t.TempDir()
	eng.mu.Lock()
	defer eng.mu.Unlock()
	return eng.createSessionLocked(dir, role, "", "")
}

func fixtureRunCopy(r *RunProjection) RunProjection {
	cp := *r
	cp.Events = append([]EventSummary(nil), r.Events...)
	return cp
}

func assertRunProjectionsEqual(t *testing.T, label string, got, want RunProjection) {
	t.Helper()
	if got.RunID != want.RunID || got.Status != want.Status || got.Model != want.Model || got.Driver != want.Driver ||
		got.DriverID != want.DriverID || got.Caps != want.Caps || got.ExitCode != want.ExitCode ||
		got.HasExitCode != want.HasExitCode || got.Final != want.Final || got.Err != want.Err ||
		got.OutputsClosed != want.OutputsClosed || got.Stopped != want.Stopped ||
		got.ProcessTreeReaped != want.ProcessTreeReaped || got.ToolsStopped != want.ToolsStopped ||
		got.EffectsStopped != want.EffectsStopped || got.StopEvidence != want.StopEvidence {
		t.Fatalf("%s：run 投影字段不一致：\n got=%+v\nwant=%+v", label, got, want)
	}
	if !reflect.DeepEqual(got.Events, want.Events) {
		t.Fatalf("%s：Events 不一致：\n got=%+v\nwant=%+v", label, got.Events, want.Events)
	}
}

func bubbleIDsOf(bubbles []BubbleView) []string {
	out := make([]string, len(bubbles))
	for i, b := range bubbles {
		out[i] = b.Message.ID
	}
	return out
}

func mustBubble(t *testing.T, bubbles []BubbleView, id string) BubbleView {
	t.Helper()
	for _, b := range bubbles {
		if b.Message.ID == id {
			return b
		}
	}
	t.Fatalf("未找到群聊气泡 %q：现有 %v", id, bubbleIDsOf(bubbles))
	return BubbleView{}
}

func assertUniqueBubbleIDs(t *testing.T, bubbles []BubbleView) {
	t.Helper()
	seen := map[string]bool{}
	for _, b := range bubbles {
		if seen[b.Message.ID] {
			t.Fatalf("群聊气泡 ID 重复：%q（全部：%v）", b.Message.ID, bubbleIDsOf(bubbles))
		}
		seen[b.Message.ID] = true
	}
}

func assertNoArchiveTempFiles(t *testing.T, globalDir, runID string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(globalDir, "runs", runID))
	if err != nil {
		t.Fatalf("读取归档目录失败: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("归档目录残留临时文件 %q", e.Name())
		}
	}
}

// TestReopenRestoresFailedRunSessionsFeedAndCopy 覆盖：真实 LocalEngine（缺失 dsh 入口快速失败，不调用模型）
// 落盘 run.json 与 prompt.txt；新实例只读归档恢复会话/最新 run/旧 run/群聊历史，不探测不重跑；
// 详情、复制 prompt（最新与旧 run）与禁用取消均来自归档。
func TestReopenRestoresFailedRunSessionsFeedAndCopy(t *testing.T) {
	repo := initGitRepo(t)
	globalDir := t.TempDir()
	engA := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
	injectMissingDSH(engA, t.TempDir())
	submitOpenWorkspace(t, engA, repo, "analyst")
	sid := engA.Projection().ActiveSessionID

	prompt1 := "  第一轮原文：保留前导空格  \r\n第二行：αβγ\t\n\n末尾空行保留  \n"
	if err := engA.Submit(Command{Kind: "submit-input", SessionID: sid, Text: prompt1}); err != nil {
		t.Fatalf("第一轮 submit-input: %v", err)
	}
	waitRunFinished(t, engA, sid)
	sess1, _ := findSessionProjection(engA.Projection(), sid)
	if sess1.Run == nil || sess1.Run.RunID == "" {
		t.Fatalf("第一轮缺少 run 投影：%+v", sess1)
	}
	if sess1.Run.Status != "failed" || sess1.Run.Err == "" {
		t.Fatalf("缺失 dsh 入口的轮次应如实失败并保留诊断：%+v", sess1.Run)
	}
	run1 := sess1.Run.RunID
	memRun1 := fixtureRunCopy(sess1.Run)
	memSess1 := sess1

	arch1 := waitFixtureArchive(t, globalDir, run1, func(a fixtureArchive) bool { return a.Run.Status == "failed" })
	if arch1.Version != 1 || arch1.RunID != run1 || arch1.Seq == 0 {
		t.Fatalf("run.json 缺少版本/runId/seq：%+v", arch1)
	}
	if arch1.Session.ID != sid || arch1.Session.Dir != repo || !arch1.Session.Frozen ||
		arch1.Session.DefaultRole != "analyst" || arch1.Session.DriverID != "dsh-native" ||
		arch1.Session.FrozenSummary == "" {
		t.Fatalf("run.json 会话快照不完整：%+v", arch1.Session)
	}
	if arch1.Session.FrozenSummary != memSess1.FrozenSummary || arch1.Session.Model != memSess1.Model ||
		arch1.Session.BackendSessID != memSess1.BackendSessID || arch1.Session.Closed != memSess1.Closed {
		t.Fatalf("run.json 会话快照与内存投影不一致：\n archived=%+v\n memory=%+v", arch1.Session, memSess1)
	}
	assertRunProjectionsEqual(t, "run1 归档", arch1.Run, memRun1)
	if arch1.StartedAt.IsZero() || arch1.UpdatedAt.IsZero() || arch1.UpdatedAt.Before(arch1.StartedAt) {
		t.Fatalf("run.json 起止时间不合法：started=%v updated=%v", arch1.StartedAt, arch1.UpdatedAt)
	}
	if b, err := os.ReadFile(filepath.Join(globalDir, "runs", run1, "prompt.txt")); err != nil || string(b) != prompt1 {
		t.Fatalf("prompt.txt 必须逐字节保存原文：err=%v body=%q", err, string(b))
	}
	if runtime.GOOS != "windows" {
		for _, name := range []string{"run.json", "prompt.txt"} {
			info, err := os.Stat(filepath.Join(globalDir, "runs", run1, name))
			if err != nil {
				t.Fatalf("stat %s: %v", name, err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Fatalf("%s 权限应为 0600，实际 %04o", name, perm)
			}
		}
		if info, err := os.Stat(filepath.Join(globalDir, "runs", run1)); err != nil {
			t.Fatalf("stat run 归档目录: %v", err)
		} else if perm := info.Mode().Perm(); perm != 0o700 {
			t.Fatalf("run 归档目录权限应为 0700，实际 %04o", perm)
		}
	}
	assertNoArchiveTempFiles(t, globalDir, run1)

	// 同一会话第二轮：每个 run 独立归档；重启后群聊按时间顺序保留两轮。
	prompt2 := "第二轮输入：保留换行\n第二行  "
	if err := engA.Submit(Command{Kind: "submit-input", SessionID: sid, Text: prompt2}); err != nil {
		t.Fatalf("第二轮 submit-input: %v", err)
	}
	waitRunFinished(t, engA, sid)
	sess2, _ := findSessionProjection(engA.Projection(), sid)
	if sess2.Run == nil || sess2.Run.RunID == "" || sess2.Run.RunID == run1 {
		t.Fatalf("第二轮必须产生独立 runID：%+v", sess2.Run)
	}
	if sess2.Run.Status != "failed" || sess2.Run.Err == "" {
		t.Fatalf("第二轮缺失入口应如实失败：%+v", sess2.Run)
	}
	run2 := sess2.Run.RunID
	memRun2 := fixtureRunCopy(sess2.Run)
	arch2 := waitFixtureArchive(t, globalDir, run2, func(a fixtureArchive) bool { return a.Run.Status == "failed" })
	assertRunProjectionsEqual(t, "run2 归档", arch2.Run, memRun2)
	assertNoArchiveTempFiles(t, globalDir, run2)
	wantDirs := []string{run1, run2}
	sort.Strings(wantDirs)
	if got := archiveDirNames(t, globalDir); !reflect.DeepEqual(got, wantDirs) {
		t.Fatalf("归档目录应恰好包含两个 run：got=%v want=%v", got, wantDirs)
	}

	// ==== 重启：新实例、不注入驱动实例、不 Start/扫描/探测 ====
	prober := &countingProber{}
	engB := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: prober})
	if n := prober.calls.Load(); n != 0 {
		t.Fatalf("重开恢复只读归档，不得调用任何探测/驱动：calls=%d", n)
	}
	if got := archiveDirNames(t, globalDir); !reflect.DeepEqual(got, wantDirs) {
		t.Fatalf("重开恢复不得创建/重跑 run：%v", got)
	}
	pB := engB.Projection()
	if pB.ActiveSessionID != sid {
		t.Fatalf("重开后 ActiveSessionID 应恢复为最近会话 %q：%q", sid, pB.ActiveSessionID)
	}
	if len(pB.Sessions) != 1 {
		t.Fatalf("重开后会话数量应为 1：%+v", pB.Sessions)
	}
	sessB, ok := findSessionProjection(pB, sid)
	if !ok {
		t.Fatalf("重开后缺少会话 %q", sid)
	}
	if !sessB.Frozen || sessB.DefaultRole != memSess1.DefaultRole || sessB.Model != memSess1.Model ||
		sessB.DriverID != memSess1.DriverID || sessB.FrozenSummary != memSess1.FrozenSummary ||
		sessB.BackendSessID != memSess1.BackendSessID || sessB.Closed != memSess1.Closed {
		t.Fatalf("会话冻结快照未按归档恢复：\n got=%+v\nwant=%+v", sessB, memSess1)
	}
	if sessB.Run == nil {
		t.Fatal("重开后当前会话缺少最新 run 投影")
	}
	if sessB.Run.RunID != run2 {
		t.Fatalf("会话 Run 应取最近一次 run %q：%q", run2, sessB.Run.RunID)
	}
	assertRunProjectionsEqual(t, "恢复的最新 run", *sessB.Run, memRun2)
	if sessB.Run.Status == "running" || sessB.Run.Status == "cancelling" {
		t.Fatalf("已终态归档不得被恢复成运行态：%s", sessB.Run.Status)
	}

	// 恢复群聊历史（provider）：两个失败 run 各一条用户原文 + 一条诚实系统状态，不伪造成员回答。
	feed := engB.M3FeedMessages(sid)
	wantFeedIDs := []string{"reopen-user-" + run1, "engine-run-" + run1, "reopen-user-" + run2, "engine-run-" + run2}
	gotFeedIDs := make([]string, len(feed))
	for i, m := range feed {
		gotFeedIDs[i] = m.ID
	}
	if !reflect.DeepEqual(gotFeedIDs, wantFeedIDs) {
		t.Fatalf("恢复群聊历史顺序/ID 不正确：got=%v want=%v", gotFeedIDs, wantFeedIDs)
	}
	for i, tc := range []struct {
		runID  string
		prompt string
	}{{run1, prompt1}, {run2, prompt2}} {
		um := feed[i*2]
		if um.RunID != tc.runID || um.Author != "user" || um.Kind != "user-input" || um.Body != tc.prompt || um.At.IsZero() {
			t.Fatalf("恢复用户消息不完整：%+v", um)
		}
		rm := feed[i*2+1]
		if rm.RunID != tc.runID || rm.ID != "engine-run-"+tc.runID || rm.Author != "system" || rm.Kind != "system" || rm.Body == "" || rm.At.IsZero() {
			t.Fatalf("无 Final 的失败 run 必须以诚实系统说明呈现（不得冒充成员回答）：%+v", rm)
		}
		if !strings.Contains(rm.Body, "未产生最终回答") || !strings.Contains(rm.Body, "failed") {
			t.Fatalf("失败 run 的系统说明应写明未产生最终回答与状态：%q", rm.Body)
		}
	}

	// M3 群聊：历史合入 View，不重复、顺序正确。
	cB := NewM3Controller(engB)
	v := cB.View()
	if !v.Frozen || v.CanEditSelectors || v.DefaultRole != "analyst" || v.Running || v.ActiveSessionID != sid {
		t.Fatalf("重开后 M3 冻结/草稿/运行态不正确：frozen=%v canEdit=%v role=%q running=%v active=%q",
			v.Frozen, v.CanEditSelectors, v.DefaultRole, v.Running, v.ActiveSessionID)
	}
	if v.ChatRunID != run2 {
		t.Fatalf("重开后 ChatRunID 应指向恢复的最新 run %q：%q", run2, v.ChatRunID)
	}
	if v.Notice != "" {
		t.Fatalf("正常恢复不应产生异常 Notice：%q", v.Notice)
	}
	if got := bubbleIDsOf(v.Bubbles); !reflect.DeepEqual(got, wantFeedIDs) {
		t.Fatalf("重开后 M3 群聊气泡顺序/ID 不正确：got=%v want=%v", got, wantFeedIDs)
	}
	assertUniqueBubbleIDs(t, v.Bubbles)
	for i, b := range v.Bubbles {
		if b.Message.RunID != feed[i].RunID || b.Message.Author != feed[i].Author || b.Message.Body != feed[i].Body || b.Message.Kind != feed[i].Kind {
			t.Fatalf("气泡 #%d 与恢复历史不一致：bubble=%+v feed=%+v", i, b.Message, feed[i])
		}
	}
	b0 := mustBubble(t, v.Bubbles, wantFeedIDs[0])
	if b0.Message.Body != prompt1 || b0.BodyText != prompt1 || b0.AuthorName != "我" {
		t.Fatalf("恢复的用户消息气泡必须保留 prompt 原文：%+v", b0)
	}
	b1 := mustBubble(t, v.Bubbles, wantFeedIDs[1])
	if b1.Message.Author != "system" || b1.AuthorName != "系统" || b1.BodyText == "" {
		t.Fatalf("失败 run 的状态气泡应为系统说明：%+v", b1)
	}

	// 运行页/详情均不得对恢复的非运行态 run 提供取消；无 step 能力仍禁用 retry/rework。
	if len(v.Buttons) == 0 {
		t.Fatal("活动会话有恢复的 run 投影时应显示运行页按钮（取消禁用）")
	}
	if cb, ok := findActionButton(v.Buttons, DetailActionCancel); !ok || !cb.Disabled || cb.Reason == "" {
		t.Fatalf("恢复的 failed run 运行页取消按钮必须禁用并说明原因：%+v", cb)
	}
	if err := cB.RunAction(DetailActionCancel); err == nil {
		t.Fatal("重开后对非运行态 run 调用 RunAction(cancel) 必须拒绝")
	}
	if err := cB.Cancel(); err == nil {
		t.Fatal("重开后 M3Controller.Cancel 必须拒绝")
	}

	var copied []string
	cB.SetClipboard(func(text string) error {
		copied = append(copied, text)
		return nil
	})

	// 最新 run：OpenMember → 详情 live/claims/items 均来自恢复归档；复制 prompt 读回原文。
	cB.OpenMember("analyst")
	vd := cB.View()
	if !vd.DetailOpen || vd.DetailView.RunID != run2 || vd.DetailView.MemberID != "analyst" {
		t.Fatalf("重开后 OpenMember(\"analyst\") 应打开最新 run %q 的详情：open=%v run=%q member=%q",
			run2, vd.DetailOpen, vd.DetailView.RunID, vd.DetailView.MemberID)
	}
	live2, claims2, items2 := engB.M3SessionDetail(run2, "analyst")
	if live2.RunID != run2 || live2.Status != "failed" || !live2.PromptStored || !live2.HasPromptRef {
		t.Fatalf("恢复 run 的 live 不完整：%+v", live2)
	}
	if live2.ProcessTreeReaped != memRun2.ProcessTreeReaped || live2.ClosedOutputs != memRun2.OutputsClosed ||
		live2.ToolsStopped != memRun2.ToolsStopped || live2.EffectsStopped != memRun2.EffectsStopped {
		t.Fatalf("恢复 live 的停止事实必须与归档一致（不伪造）：live=%+v archived=%+v", live2, memRun2)
	}
	if !claims2.AllowViewPrompt || !claims2.AllowCancel || claims2.AllowRetry || claims2.AllowRework {
		t.Fatalf("LocalEngine 恢复 run 的 claims 不正确：%+v", claims2)
	}
	if len(items2) != len(memRun2.Events) {
		t.Fatalf("恢复 run 的详情 items 应来自归档事件：got=%d want=%d", len(items2), len(memRun2.Events))
	}
	if vd.DetailView.Stop.Stopped || vd.DetailView.Stop.SafeCancelled {
		t.Fatalf("停止未证实的恢复 run 不得标为已停止：%+v", vd.DetailView.Stop)
	}
	if cb, ok := findActionButton(vd.DetailView.Actions, DetailActionCancel); !ok || !cb.Disabled || cb.Reason == "" {
		t.Fatalf("恢复的 failed run 详情取消按钮必须禁用：%+v", cb)
	}
	for _, id := range []string{DetailActionRetry, DetailActionRework} {
		if b, ok := findActionButton(vd.DetailView.Actions, id); !ok || !b.Disabled || b.Reason == "" {
			t.Fatalf("LocalEngine 的 %s 必须禁用并说明未提供能力：%+v", id, b)
		}
	}
	copyBtn, ok := findActionButton(vd.DetailView.Actions, DetailActionCopyPrompt)
	if !ok || copyBtn.Disabled {
		t.Fatalf("恢复 run 的 prompt 归档存在时复制按钮应可用：%+v", copyBtn)
	}
	if err := cB.DetailAction(DetailActionCopyPrompt); err != nil {
		t.Fatalf("恢复 run 复制 prompt: %v", err)
	}
	if len(copied) != 1 || copied[0] != prompt2 {
		t.Fatalf("剪贴板应收到最新 run 的 prompt 原文：writes=%d got=%q", len(copied), copied)
	}
	if got, ok := cB.CopiedPrompt(run2); !ok || got != prompt2 {
		t.Fatalf("CopiedPrompt(%q) 应为本次成功复制的原文：ok=%v got=%q", run2, ok, got)
	}

	// 头像条使用的成员标识（role.role）同样能经 OpenMember 打开恢复 run 的详情。
	cB.CloseDetail()
	cB.OpenMember("analyst.analyst")
	vBadge := cB.View()
	if !vBadge.DetailOpen || vBadge.DetailView.RunID != run2 || vBadge.DetailView.MemberID != "analyst.analyst" {
		t.Fatalf("OpenMember(\"analyst.analyst\") 应打开恢复的最新 run %q：open=%v run=%q member=%q",
			run2, vBadge.DetailOpen, vBadge.DetailView.RunID, vBadge.DetailView.MemberID)
	}

	// 旧 run（非会话最新，不在 SessionProjection 里）同样能从恢复的归档快照打开详情并复制原文。
	cB.OpenMemberDetail("analyst", run1+":analyst", run1, DetailLiveState{}, DetailClaims{})
	vOld := cB.View()
	if !vOld.DetailOpen || vOld.DetailView.RunID != run1 || vOld.DetailView.MemberID != "analyst" {
		t.Fatalf("旧 run 详情应能通过恢复归档打开：open=%v run=%q member=%q", vOld.DetailOpen, vOld.DetailView.RunID, vOld.DetailView.MemberID)
	}
	live1, claims1, items1 := engB.M3SessionDetail(run1, "analyst")
	if live1.RunID != run1 || live1.Status != "failed" || !live1.PromptStored {
		t.Fatalf("非最新恢复 run 的 live 应来自归档快照：%+v", live1)
	}
	if live1.ProcessTreeReaped != memRun1.ProcessTreeReaped || live1.ClosedOutputs != memRun1.OutputsClosed ||
		live1.ToolsStopped != memRun1.ToolsStopped || live1.EffectsStopped != memRun1.EffectsStopped {
		t.Fatalf("非最新恢复 run 的停止事实必须与归档一致：live=%+v archived=%+v", live1, memRun1)
	}
	if !claims1.AllowViewPrompt || claims1.AllowRetry || claims1.AllowRework {
		t.Fatalf("非最新恢复 run 的 claims 不正确：%+v", claims1)
	}
	if len(items1) != len(memRun1.Events) {
		t.Fatalf("非最新恢复 run 的详情 items 应来自归档事件：got=%d want=%d", len(items1), len(memRun1.Events))
	}
	if b, ok := findActionButton(vOld.DetailView.Actions, DetailActionCopyPrompt); !ok || b.Disabled {
		t.Fatalf("非最新恢复 run 的复制按钮应可用：%+v", b)
	}
	if err := cB.DetailAction(DetailActionCopyPrompt); err != nil {
		t.Fatalf("非最新恢复 run 复制 prompt: %v", err)
	}
	if len(copied) != 2 || copied[1] != prompt1 {
		t.Fatalf("剪贴板应收到旧 run 的 prompt 原文：writes=%d got=%q", len(copied), copied)
	}
	if got, ok := cB.CopiedPrompt(run1); !ok || got != prompt1 {
		t.Fatalf("CopiedPrompt(%q) 应为旧 run 原文：ok=%v got=%q", run1, ok, got)
	}
	if _, ok := cB.CopiedPrompt(run2); ok {
		t.Fatal("CopiedPrompt 只能命中最近一次成功复制的 run")
	}

	// 全程无探测、无新 run、无归档改动。
	if n := prober.calls.Load(); n != 0 {
		t.Fatalf("详情/复制重开过程不得触发探测/驱动：calls=%d", n)
	}
	if got := archiveDirNames(t, globalDir); !reflect.DeepEqual(got, wantDirs) {
		t.Fatalf("重开查看详情/复制不得产生新 run：%v", got)
	}
}

// TestReopenRestoresArchivedFeedDetailAndOpenBubble 用归档夹具覆盖有 Final/Events 的历史 run：
// analyst 全文、其他角色仅摘要、OpenMember/OpenBubble 打开归档详情（含截断标记与过滤）、
// 与 engineRunMessages / 注入 c.messages 的 ID 去重，以及活动会话按更新时间选择。
func TestReopenRestoresArchivedFeedDetailAndOpenBubble(t *testing.T) {
	t.Run("analyst full text and archived detail", func(t *testing.T) {
		repo := t.TempDir()
		globalDir := t.TempDir()
		base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)

		older := newFixtureArchive("run-ws-old-1", "ws-older", repo, "analyst", base, base.Add(time.Second), "旧会话回答，不应出现在当前活动会话群聊")
		writeFixtureArchive(t, globalDir, older)
		writeFixturePrompt(t, globalDir, older.RunID, "旧会话提问")

		a1 := newFixtureArchive("run-ws-restore-1", "ws-restore", repo, "analyst", base.Add(2*time.Second), base.Add(3*time.Second),
			"第一轮分析：\n要点一：核对数据\n要点二：给出结论")
		a1.Run.Events = []EventSummary{
			{Seq: 1, Kind: "thinking", Text: "先读仓库结构"},
			{Seq: 2, Kind: "tool_call", Text: "[read] 读取 go.mod", Tool: "read"},
		}
		a2 := newFixtureArchive("run-ws-restore-2", "ws-restore", repo, "analyst", base.Add(4*time.Second), base.Add(5*time.Second),
			"第二轮分析全文：\n- 结论 A\n- 结论 B\n- 后续风险 C")
		a2.Run.Events = []EventSummary{
			{Seq: 1, Kind: "thinking", Text: "核对归档内容"},
			{Seq: 2, Kind: "tool_call", Text: "[read] 读取 run.json", Tool: "read"},
			{Seq: 3, Kind: "tool_result", Text: "工具输出较长，原文截断标记保留", Tool: "read", Truncated: true},
			{Seq: 4, Kind: "text", Text: "第二轮分析全文：\n- 结论 A\n- 结论 B\n- 后续风险 C"},
		}
		writeFixtureArchive(t, globalDir, a1)
		writeFixturePrompt(t, globalDir, a1.RunID, "第一轮问题")
		writeFixtureArchive(t, globalDir, a2)
		writeFixturePrompt(t, globalDir, a2.RunID, "第二轮问题")

		prober := &countingProber{}
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: prober})
		if n := prober.calls.Load(); n != 0 {
			t.Fatalf("恢复归档不得调用探测/驱动：calls=%d", n)
		}
		wantDirs := []string{a1.RunID, a2.RunID, older.RunID}
		sort.Strings(wantDirs)
		if got := archiveDirNames(t, globalDir); !reflect.DeepEqual(got, wantDirs) {
			t.Fatalf("恢复不得创建新 run 目录：%v", got)
		}
		p := eng.Projection()
		if p.ActiveSessionID != "ws-restore" {
			t.Fatalf("ActiveSessionID 应取最近更新时间的会话 ws-restore：%q", p.ActiveSessionID)
		}
		if len(p.Sessions) != 2 || p.Sessions[0].ID != "ws-older" || p.Sessions[1].ID != "ws-restore" {
			t.Fatalf("会话应按最近更新时间升序恢复：%+v", p.Sessions)
		}
		sess, _ := findSessionProjection(p, "ws-restore")
		if !sess.Frozen || sess.DefaultRole != "analyst" || sess.DriverID != "dsh-native" ||
			sess.Model != a2.Session.Model || sess.FrozenSummary != a2.Session.FrozenSummary {
			t.Fatalf("恢复会话快照不正确：%+v", sess)
		}
		if sess.Run == nil || sess.Run.RunID != a2.RunID || sess.Run.Status != "completed" ||
			sess.Run.Final != a2.Run.Final || len(sess.Run.Events) != len(a2.Run.Events) {
			t.Fatalf("恢复的最新 run 不正确：%+v", sess.Run)
		}
		assertRunProjectionsEqual(t, "恢复的最新已完成 run", *sess.Run, a2.Run)

		c := NewM3Controller(eng)
		v := c.View()
		wantIDs := []string{"reopen-user-" + a1.RunID, "engine-run-" + a1.RunID, "reopen-user-" + a2.RunID, "engine-run-" + a2.RunID}
		if got := bubbleIDsOf(v.Bubbles); !reflect.DeepEqual(got, wantIDs) {
			t.Fatalf("活动会话群聊应按时间顺序恢复历史（不含其它会话）：got=%v want=%v", got, wantIDs)
		}
		assertUniqueBubbleIDs(t, v.Bubbles)

		// analyst 主成员全文：Message.Body 与未折叠气泡 BodyText 都为完整归档 Final。
		b0 := mustBubble(t, v.Bubbles, wantIDs[0])
		if b0.Message.Author != "user" || b0.Message.Kind != "user-input" || b0.AuthorName != "我" ||
			b0.Message.Body != "第一轮问题" || b0.BodyText != "第一轮问题" {
			t.Fatalf("恢复的用户气泡不正确：%+v", b0)
		}
		b1 := mustBubble(t, v.Bubbles, wantIDs[1])
		if b1.Message.Author != "analyst.analyst" || b1.Message.Role != "analyst" || b1.Message.Kind != "result" ||
			b1.Message.RunID != a1.RunID || b1.Message.Body != a1.Run.Final || b1.BodyText != a1.Run.Final || b1.Collapsed {
			t.Fatalf("偏早 analyst 结果气泡应展示归档全文：%+v", b1)
		}
		b2 := mustBubble(t, v.Bubbles, wantIDs[2])
		if b2.Message.Body != "第二轮问题" || b2.BodyText != "第二轮问题" {
			t.Fatalf("第二个用户气泡原文不正确：%+v", b2)
		}
		b3 := mustBubble(t, v.Bubbles, wantIDs[3])
		if b3.Message.Author != "analyst.analyst" || b3.Message.Role != "analyst" || b3.Message.Body != a2.Run.Final ||
			b3.BodyText != a2.Run.Final || b3.Collapsed {
			t.Fatalf("最新 analyst 结果气泡应展示归档全文：%+v", b3)
		}
		// 最新 run 有 Final 时 engineRunMessages 也会生成同 ID 气泡：必须按 ID 去重，历史（归档时间）优先。
		count := 0
		for _, b := range v.Bubbles {
			if b.Message.ID == "engine-run-"+a2.RunID {
				count++
				if !b.Message.At.Equal(a2.UpdatedAt) {
					t.Fatalf("重复 ID 去重后应保留归档历史消息（At=归档时间）：got=%v want=%v", b.Message.At, a2.UpdatedAt)
				}
			}
		}
		if count != 1 {
			t.Fatalf("活动 run 同时来自历史与 engineRunMessages 时只能有一条气泡：%d", count)
		}
		if len(v.Members) != 1 || v.Members[0].MemberID != "analyst.analyst" {
			t.Fatalf("成员头像条应来自恢复历史：%+v", v.Members)
		}
		if v.ChatRunID != a2.RunID {
			t.Fatalf("重开后 ChatRunID 应指向最新 run：%q", v.ChatRunID)
		}

		var copied []string
		c.SetClipboard(func(text string) error {
			copied = append(copied, text)
			return nil
		})

		// OpenMember 绑定最新 run；详情来自恢复投影与归档 prompt。
		c.OpenMember("analyst")
		vd := c.View()
		if !vd.DetailOpen || vd.DetailView.RunID != a2.RunID || vd.DetailView.MemberID != "analyst" {
			t.Fatalf("OpenMember 应打开最新恢复 run %q：open=%v run=%q member=%q", a2.RunID, vd.DetailOpen, vd.DetailView.RunID, vd.DetailView.MemberID)
		}
		if !vd.DetailView.Stop.Stopped {
			t.Fatalf("归档已记录完整停止事实的已完成 run 应如实显示已停止：%+v", vd.DetailView.Stop)
		}
		if cb, ok := findActionButton(vd.DetailView.Actions, DetailActionCancel); !ok || !cb.Disabled {
			t.Fatalf("非运行中 run 的取消按钮必须禁用：%+v", cb)
		}
		copyBtn, ok := findActionButton(vd.DetailView.Actions, DetailActionCopyPrompt)
		if !ok || copyBtn.Disabled {
			t.Fatalf("归档 prompt 存在时复制按钮应可用：%+v", copyBtn)
		}
		if err := c.DetailAction(DetailActionCopyPrompt); err != nil {
			t.Fatalf("复制最新 run prompt: %v", err)
		}
		if len(copied) != 1 || copied[0] != "第二轮问题" {
			t.Fatalf("剪贴板应收到最新 run 的 prompt 原文：%q", copied)
		}
		if got, ok := c.CopiedPrompt(a2.RunID); !ok || got != "第二轮问题" {
			t.Fatalf("CopiedPrompt(%q) 不正确：ok=%v got=%q", a2.RunID, ok, got)
		}

		// OpenBubble 最新 run 的成员结果气泡：详情 items 来自归档 Events，截断标记保留。
		c.CloseDetail()
		c.OpenBubble("engine-run-" + a2.RunID)
		vb := c.View()
		if !vb.DetailOpen || vb.DetailView.RunID != a2.RunID || vb.DetailView.MemberID != "analyst.analyst" {
			t.Fatalf("OpenBubble 应打开恢复 run 详情：open=%v run=%q member=%q", vb.DetailOpen, vb.DetailView.RunID, vb.DetailView.MemberID)
		}
		if vb.DetailView.Total != len(a2.Run.Events) || len(vb.DetailView.Items) != len(a2.Run.Events) {
			t.Fatalf("详情条目应来自归档 Events：got=%d/%d want=%d", vb.DetailView.Total, len(vb.DetailView.Items), len(a2.Run.Events))
		}
		sawTruncated := false
		for i, want := range a2.Run.Events {
			it := vb.DetailView.Items[i]
			if it.Seq != uint64(want.Seq) || it.Kind != want.Kind || it.Body != want.Text || it.Truncated != want.Truncated {
				t.Fatalf("归档事件 #%d 投影不一致：got=%+v want=%+v", i, it, want)
			}
			if it.Truncated {
				sawTruncated = true
			}
		}
		if !sawTruncated {
			t.Fatal("夹具必须包含截断事件以验证截断标记保留")
		}
		// 归档事件驱动的过滤与分页：tool 过滤只保留 tool_call/tool_result 共 2 条。
		c.SetDetailFilter("tool")
		vf := c.View()
		if vf.DetailView.Filter != "tool" || vf.DetailView.Total != 2 {
			t.Fatalf("归档事件的 tool 过滤结果不正确：filter=%q total=%d", vf.DetailView.Filter, vf.DetailView.Total)
		}

		// 旧 run（非会话最新，不在 SessionProjection）通过 OpenBubble 走归档快照打开详情并可复制原文。
		c.CloseDetail()
		c.OpenBubble("engine-run-" + a1.RunID)
		vOld := c.View()
		if !vOld.DetailOpen || vOld.DetailView.RunID != a1.RunID || vOld.DetailView.MemberID != "analyst.analyst" {
			t.Fatalf("旧 run 的 OpenBubble 应打开其归档详情：open=%v run=%q member=%q", vOld.DetailOpen, vOld.DetailView.RunID, vOld.DetailView.MemberID)
		}
		if vOld.DetailView.Total != len(a1.Run.Events) || len(vOld.DetailView.Items) != len(a1.Run.Events) {
			t.Fatalf("旧 run 详情条数应来自其归档 Events：got=%d want=%d", vOld.DetailView.Total, len(a1.Run.Events))
		}
		for i, want := range a1.Run.Events {
			it := vOld.DetailView.Items[i]
			if it.Seq != uint64(want.Seq) || it.Kind != want.Kind || it.Body != want.Text || it.Truncated != want.Truncated {
				t.Fatalf("旧 run 归档事件 #%d 投影不一致：got=%+v want=%+v", i, it, want)
			}
		}
		if b, ok := findActionButton(vOld.DetailView.Actions, DetailActionCopyPrompt); !ok || b.Disabled {
			t.Fatalf("旧 run 恢复详情复制按钮应可用：%+v", b)
		}
		if err := c.DetailAction(DetailActionCopyPrompt); err != nil {
			t.Fatalf("复制旧 run prompt: %v", err)
		}
		if len(copied) != 2 || copied[1] != "第一轮问题" {
			t.Fatalf("剪贴板应收到旧 run 的 prompt 原文：%q", copied)
		}
		if got, ok := c.CopiedPrompt(a1.RunID); !ok || got != "第一轮问题" {
			t.Fatalf("CopiedPrompt(%q) 不正确：ok=%v got=%q", a1.RunID, ok, got)
		}

		// 与 c.messages 注入的消息按 ID 去重：历史优先、历史原文保留、注入的新消息追加在后。
		c2 := NewM3Controller(eng)
		c2.SetMessages([]Message{
			{ID: "engine-run-" + a2.RunID, RunID: a2.RunID, Author: "analyst.analyst", Role: "analyst", Kind: "result", Body: "重复注入副本"},
			{ID: "local-extra", RunID: a2.RunID, Author: "user", Kind: "user-input", Body: "本进程新消息"},
		})
		v2 := c2.View()
		want2 := append(append([]string(nil), wantIDs...), "local-extra")
		if got := bubbleIDsOf(v2.Bubbles); !reflect.DeepEqual(got, want2) {
			t.Fatalf("与 c.messages 去重/追加顺序不正确：got=%v want=%v", got, want2)
		}
		assertUniqueBubbleIDs(t, v2.Bubbles)
		dupCount := 0
		for _, b := range v2.Bubbles {
			if b.Message.ID == "engine-run-"+a2.RunID {
				dupCount++
				if b.Message.Body != a2.Run.Final {
					t.Fatalf("重复 ID 应保留恢复历史的原文，不得被注入副本覆盖：%q", b.Message.Body)
				}
			}
		}
		if dupCount != 1 {
			t.Fatalf("重复 ID 只能出现一次：%d", dupCount)
		}

		if n := prober.calls.Load(); n != 0 {
			t.Fatalf("重开群聊/详情/复制过程不得触发探测/驱动：calls=%d", n)
		}
		if got := archiveDirNames(t, globalDir); !reflect.DeepEqual(got, wantDirs) {
			t.Fatalf("重开不得创建新 run：%v", got)
		}
	})

	t.Run("non-analyst member shown as summary", func(t *testing.T) {
		repo := t.TempDir()
		globalDir := t.TempDir()
		base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
		full := "已修复构建脚本并跑通单测\n第二行细节不应出现在群聊摘要中\n第三行更多细节"
		coder := newFixtureArchive("run-ws-coder-1", "ws-coder", repo, "coder", base, base.Add(time.Second), full)
		coder.Run.Events = []EventSummary{
			{Seq: 1, Kind: "text", Text: full},
			{Seq: 2, Kind: "tool_result", Text: "截断的工具输出", Tool: "shell", Truncated: true},
		}
		// 停止事实未证实：详情必须诚实显示未证实，不因归档为 completed 就伪造已停止。
		coder.Run.ProcessTreeReaped = false
		coder.Run.OutputsClosed = false
		coder.Run.ToolsStopped = false
		coder.Run.EffectsStopped = false
		writeFixtureArchive(t, globalDir, coder)
		writeFixturePrompt(t, globalDir, coder.RunID, "请修复构建")

		prober := &countingProber{}
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: prober})
		if n := prober.calls.Load(); n != 0 {
			t.Fatalf("恢复归档不得调用探测/驱动：calls=%d", n)
		}
		p := eng.Projection()
		if p.ActiveSessionID != "ws-coder" {
			t.Fatalf("ActiveSessionID 应为 ws-coder：%q", p.ActiveSessionID)
		}
		c := NewM3Controller(eng)
		v := c.View()
		wantIDs := []string{"reopen-user-" + coder.RunID, "engine-run-" + coder.RunID}
		if got := bubbleIDsOf(v.Bubbles); !reflect.DeepEqual(got, wantIDs) {
			t.Fatalf("coder 会话历史气泡不正确：got=%v want=%v", got, wantIDs)
		}
		rb := mustBubble(t, v.Bubbles, "engine-run-"+coder.RunID)
		if rb.Message.Author != "coder.coder" || rb.Message.Role != "coder" || rb.Message.Kind != "result" {
			t.Fatalf("非 analyst 成员结果气泡作者/角色不正确：%+v", rb.Message)
		}
		if rb.Message.Body != full {
			t.Fatalf("Message.Body 必须保留归档全文：%q", rb.Message.Body)
		}
		if rb.BodyText != "已修复构建脚本并跑通单测" || rb.Summary != "已修复构建脚本并跑通单测" {
			t.Fatalf("非 analyst 成员群聊只展示摘要首行，不展开成长正文：BodyText=%q Summary=%q", rb.BodyText, rb.Summary)
		}

		var copied []string
		c.SetClipboard(func(text string) error {
			copied = append(copied, text)
			return nil
		})
		c.OpenBubble("engine-run-" + coder.RunID)
		vd := c.View()
		if !vd.DetailOpen || vd.DetailView.RunID != coder.RunID || vd.DetailView.MemberID != "coder.coder" {
			t.Fatalf("OpenBubble 应打开 coder 恢复 run 详情：open=%v run=%q member=%q", vd.DetailOpen, vd.DetailView.RunID, vd.DetailView.MemberID)
		}
		if vd.DetailView.Stop.Stopped || vd.DetailView.Stop.SafeCancelled || vd.DetailView.Stop.Severity != "warning" {
			t.Fatalf("归档停止事实不齐全时详情不得显示已停止：%+v", vd.DetailView.Stop)
		}
		if !strings.Contains(vd.DetailView.Stop.Label, "未证实") {
			t.Fatalf("停止标签应保留未证实语义：%q", vd.DetailView.Stop.Label)
		}
		live, claims, items := eng.M3SessionDetail(coder.RunID, "coder.coder")
		if live.RunID != coder.RunID || live.Status != "completed" || live.ProcessTreeReaped || live.ClosedOutputs ||
			live.ToolsStopped || live.EffectsStopped || !live.PromptStored {
			t.Fatalf("coder 恢复 run 的 live 不正确：%+v", live)
		}
		if !claims.AllowViewPrompt || claims.AllowRetry || claims.AllowRework {
			t.Fatalf("coder 恢复 run 的 claims 不正确：%+v", claims)
		}
		if len(items) != 2 || !items[1].Truncated {
			t.Fatalf("coder 恢复 run 详情 items 应保留截断标记：%+v", items)
		}
		if b, ok := findActionButton(vd.DetailView.Actions, DetailActionCopyPrompt); !ok || b.Disabled {
			t.Fatalf("coder 恢复 run 复制按钮应可用：%+v", b)
		}
		if err := c.DetailAction(DetailActionCopyPrompt); err != nil {
			t.Fatalf("复制 coder 恢复 run prompt: %v", err)
		}
		if len(copied) != 1 || copied[0] != "请修复构建" {
			t.Fatalf("剪贴板应收到 coder run prompt 原文：%q", copied)
		}
		if n := prober.calls.Load(); n != 0 {
			t.Fatalf("重开 coder 会话过程不得触发探测/驱动：calls=%d", n)
		}
	})
}

// TestReopenMarksRunningAndCancellingArchivesInterrupted 覆盖：上次进程退出时归档仍为 running/cancelling 的 run，
// 重开后必须标为 interrupted、不自动重跑、不伪造停止事实、不可取消，并给出明确 Err/Notice。
func TestReopenMarksRunningAndCancellingArchivesInterrupted(t *testing.T) {
	repo := t.TempDir()
	globalDir := t.TempDir()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)

	running := newFixtureArchive("run-ws-running-1", "ws-running", repo, "analyst", base, base.Add(time.Second), "")
	running.Run.Status = "running"
	running.Run.ExitCode = 0
	running.Run.HasExitCode = false
	running.Run.Final = ""
	running.Run.Events = []EventSummary{{Seq: 1, Kind: "text", Text: "运行中的部分输出"}}
	running.Run.ProcessTreeReaped = false
	running.Run.OutputsClosed = false
	running.Run.ToolsStopped = false
	running.Run.EffectsStopped = false
	running.Run.Stopped = false
	running.Run.StopEvidence = ""

	cancelling := newFixtureArchive("run-ws-cancelling-1", "ws-cancelling", repo, "analyst", base.Add(2*time.Second), base.Add(3*time.Second), "")
	cancelling.Run.Status = "cancelling"
	cancelling.Run.ExitCode = 0
	cancelling.Run.HasExitCode = false
	cancelling.Run.Final = ""
	cancelling.Run.Events = []EventSummary{{Seq: 1, Kind: "tool_call", Text: "[shell] 长命令", Tool: "shell"}}
	// 归档里只观察到输出关闭这一项，进程树/工具/副作用仍未证实；重开必须原样保留，不得补真。
	cancelling.Run.ProcessTreeReaped = false
	cancelling.Run.OutputsClosed = true
	cancelling.Run.ToolsStopped = false
	cancelling.Run.EffectsStopped = false
	cancelling.Run.Stopped = false
	cancelling.Run.StopEvidence = "cancel-request-sent"

	writeFixtureArchive(t, globalDir, running)
	writeFixturePrompt(t, globalDir, running.RunID, "上次运行中的提问")
	writeFixtureArchive(t, globalDir, cancelling)
	writeFixturePrompt(t, globalDir, cancelling.RunID, "取消中的提问")
	runningPath := filepath.Join(globalDir, "runs", running.RunID, "run.json")
	cancellingPath := filepath.Join(globalDir, "runs", cancelling.RunID, "run.json")
	runningBefore, err := os.ReadFile(runningPath)
	if err != nil {
		t.Fatalf("读取 running 归档原文: %v", err)
	}
	cancellingBefore, err := os.ReadFile(cancellingPath)
	if err != nil {
		t.Fatalf("读取 cancelling 归档原文: %v", err)
	}
	wantDirs := []string{running.RunID, cancelling.RunID}
	sort.Strings(wantDirs)

	prober := &countingProber{}
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: prober})
	if n := prober.calls.Load(); n != 0 {
		t.Fatalf("恢复中断归档不得调用探测/驱动/模型：calls=%d", n)
	}
	if got := archiveDirNames(t, globalDir); !reflect.DeepEqual(got, wantDirs) {
		t.Fatalf("恢复不得自动重跑或新建 run：%v", got)
	}
	// 恢复只读归档，不改写磁盘上的原始归档字节。
	if after, err := os.ReadFile(runningPath); err != nil || !bytes.Equal(after, runningBefore) {
		t.Fatalf("恢复不应改写 running 归档：err=%v", err)
	}
	if after, err := os.ReadFile(cancellingPath); err != nil || !bytes.Equal(after, cancellingBefore) {
		t.Fatalf("恢复不应改写 cancelling 归档：err=%v", err)
	}

	p := eng.Projection()
	if p.ActiveSessionID != "ws-cancelling" {
		t.Fatalf("ActiveSessionID 应取最近更新时间更新的 ws-cancelling：%q", p.ActiveSessionID)
	}
	if len(p.Sessions) != 2 || p.Sessions[0].ID != "ws-running" || p.Sessions[1].ID != "ws-cancelling" {
		t.Fatalf("两个中断会话都应按更新时间升序恢复：%+v", p.Sessions)
	}
	for _, tc := range []struct {
		sid   string
		runID string
		reap  bool
		close bool
		tools bool
		eff   bool
	}{
		{"ws-running", running.RunID, false, false, false, false},
		{"ws-cancelling", cancelling.RunID, false, true, false, false},
	} {
		sess, ok := findSessionProjection(p, tc.sid)
		if !ok || sess.Run == nil {
			t.Fatalf("会话 %s 未恢复 run：%+v", tc.sid, sess)
		}
		r := sess.Run
		if r.RunID != tc.runID || r.Status != "interrupted" {
			t.Fatalf("会话 %s 的未终态 run 必须标为 interrupted：%+v", tc.sid, r)
		}
		if r.ProcessTreeReaped != tc.reap || r.OutputsClosed != tc.close || r.ToolsStopped != tc.tools ||
			r.EffectsStopped != tc.eff || r.Stopped {
			t.Fatalf("会话 %s 的停止事实必须保留归档值且不得补真：got=%+v", tc.sid, r)
		}
		if !strings.Contains(r.Err, "上次运行在应用重启时中断，停止未证实，不会自动重跑") {
			t.Fatalf("会话 %s 的 interrupted run 必须带明确 Err：%q", tc.sid, r.Err)
		}
		if strings.Contains(r.Err, "cancel-request-sent") {
			t.Fatalf("Err 不应把取消请求当停止证据：%q", r.Err)
		}
	}
	if !strings.Contains(p.Notice, "中断") || !strings.Contains(p.Notice, "停止未证实") || !strings.Contains(p.Notice, "不会自动重跑") {
		t.Fatalf("恢复中断归档必须写入明确 Notice：%q", p.Notice)
	}
	if !strings.Contains(p.Notice, running.RunID) || !strings.Contains(p.Notice, cancelling.RunID) {
		t.Fatalf("Notice 应指明被标为中断的 run：%q", p.Notice)
	}

	// 活动会话历史：取消中的 run 只有用户原文 + 诚实系统说明，不伪造成员回答，也不保持 cancelling。
	feed := eng.M3FeedMessages("ws-cancelling")
	wantFeedIDs := []string{"reopen-user-" + cancelling.RunID, "engine-run-" + cancelling.RunID}
	gotFeedIDs := make([]string, len(feed))
	for i, m := range feed {
		gotFeedIDs[i] = m.ID
	}
	if !reflect.DeepEqual(gotFeedIDs, wantFeedIDs) {
		t.Fatalf("活动会话恢复历史不正确：got=%v want=%v", gotFeedIDs, wantFeedIDs)
	}
	if feed[0].Author != "user" || feed[0].Body != "取消中的提问" || feed[0].Kind != "user-input" {
		t.Fatalf("恢复的用户消息不正确：%+v", feed[0])
	}
	if feed[1].Author != "system" || feed[1].Kind != "system" || !strings.Contains(feed[1].Body, "未产生最终回答") ||
		!strings.Contains(feed[1].Body, "interrupted") || !strings.Contains(feed[1].Body, "上次运行在应用重启时中断") {
		t.Fatalf("中断 run 必须以诚实系统说明呈现：%+v", feed[1])
	}
	// 历史按会话隔离：另一恢复会话也能按自己的 ID 取到历史（但不混入活动会话），未知/空 ID 返回 nil。
	runningFeed := eng.M3FeedMessages("ws-running")
	wantRunningIDs := []string{"reopen-user-" + running.RunID, "engine-run-" + running.RunID}
	gotRunningIDs := make([]string, len(runningFeed))
	for i, m := range runningFeed {
		gotRunningIDs[i] = m.ID
	}
	if !reflect.DeepEqual(gotRunningIDs, wantRunningIDs) {
		t.Fatalf("ws-running 的历史应只含自身消息：got=%v want=%v", gotRunningIDs, wantRunningIDs)
	}
	for _, absent := range []string{"", "ws-unknown", "ws-new"} {
		if got := eng.M3FeedMessages(absent); len(got) != 0 {
			t.Fatalf("未恢复会话 %q 不得返回历史：%+v", absent, got)
		}
	}

	// M3 详情：live 来自恢复的 RunProjection；中断 run 非 running、停止未证实、取消按钮禁用。
	c := NewM3Controller(eng)
	v := c.View()
	if v.Running {
		t.Fatal("恢复的 interrupted run 不得让 UI 认为仍在运行")
	}
	if !strings.Contains(v.Notice, "中断") || !strings.Contains(v.Notice, "不会自动重跑") {
		t.Fatalf("M3 视图应展示中断/不自动重跑提示：%q", v.Notice)
	}
	if got := bubbleIDsOf(v.Bubbles); !reflect.DeepEqual(got, wantFeedIDs) {
		t.Fatalf("M3 群聊气泡不正确：got=%v want=%v", got, wantFeedIDs)
	}
	if len(v.Buttons) == 0 {
		t.Fatal("活动会话有 interrupted run 投影时应显示运行页按钮（取消禁用）")
	}
	runCancelBtn, ok := findActionButton(v.Buttons, DetailActionCancel)
	if !ok || !runCancelBtn.Disabled || !strings.Contains(runCancelBtn.Reason, "interrupted") {
		t.Fatalf("恢复的 interrupted run 运行页取消按钮必须禁用且说明状态：%+v", runCancelBtn)
	}
	if v.StopBanner == "" || !strings.Contains(v.StopBanner, "停止未证实") {
		t.Fatalf("恢复的取消中 run 应保留停止未证实横幅：%q", v.StopBanner)
	}
	if !strings.Contains(v.StopBanner, "上次运行在应用重启时中断") || !strings.Contains(v.StopBanner, "不会自动重跑") {
		t.Fatalf("恢复的 interrupted run StopBanner 应中文说明中断/不会自动重跑：%q", v.StopBanner)
	}

	var copied []string
	c.SetClipboard(func(text string) error {
		copied = append(copied, text)
		return nil
	})
	c.OpenMember("analyst")
	vd := c.View()
	if !vd.DetailOpen || vd.DetailView.RunID != cancelling.RunID || vd.DetailView.MemberID != "analyst" {
		t.Fatalf("OpenMember 应打开活动会话的 interrupted run %q：open=%v run=%q", cancelling.RunID, vd.DetailOpen, vd.DetailView.RunID)
	}
	if vd.DetailView.Stop.Stopped || vd.DetailView.Stop.SafeCancelled || vd.DetailView.Stop.Severity == "ok" ||
		vd.DetailView.Stop.Label != "停止未证实" {
		t.Fatalf("中断 run 详情停止标签必须诚实：%+v", vd.DetailView.Stop)
	}
	if !strings.Contains(vd.DetailView.Stop.WarningBanner, "取消已请求") || !strings.Contains(vd.DetailView.Stop.WarningBanner, "未证实") {
		t.Fatalf("归档曾请求取消的中断 run 应保留「取消已请求 · 停止未证实」说明：%+v", vd.DetailView.Stop)
	}
	if cb, ok := findActionButton(vd.DetailView.Actions, DetailActionCancel); !ok || !cb.Disabled || !strings.Contains(cb.Reason, "interrupted") {
		t.Fatalf("interrupted run 详情取消按钮必须禁用并说明状态：%+v", cb)
	}
	for _, id := range []string{DetailActionRetry, DetailActionRework} {
		if b, ok := findActionButton(vd.DetailView.Actions, id); !ok || !b.Disabled || b.Reason == "" {
			t.Fatalf("%s 必须保持禁用：%+v", id, b)
		}
	}
	if b, ok := findActionButton(vd.DetailView.Actions, DetailActionCopyPrompt); !ok || b.Disabled {
		t.Fatalf("归档 prompt 存在时复制按钮应可用：%+v", b)
	}
	if err := c.DetailAction(DetailActionCopyPrompt); err != nil {
		t.Fatalf("中断 run 复制 prompt: %v", err)
	}
	if len(copied) != 1 || copied[0] != "取消中的提问" {
		t.Fatalf("剪贴板应收到中断 run 的 prompt 原文：%q", copied)
	}

	liveC, claimsC, itemsC := eng.M3SessionDetail(cancelling.RunID, "analyst")
	if liveC.RunID != cancelling.RunID || liveC.Status != "interrupted" || !liveC.PromptStored ||
		liveC.ProcessTreeReaped || !liveC.ClosedOutputs || liveC.ToolsStopped || liveC.EffectsStopped || !liveC.CancelRequested {
		t.Fatalf("cancelling 归档恢复后的 live 必须保留未证实事实并标 interrupted：%+v", liveC)
	}
	if claimsC.AllowRetry || claimsC.AllowRework || !claimsC.AllowViewPrompt {
		t.Fatalf("LocalEngine 恢复 run 的 claims 不正确：%+v", claimsC)
	}
	if len(itemsC) != 1 || itemsC[0].Kind != "tool_call" || itemsC[0].Body != "[shell] 长命令" || itemsC[0].Truncated {
		t.Fatalf("cancelling 归档恢复后的详情 items 不正确：%+v", itemsC)
	}

	liveR, claimsR, itemsR := eng.M3SessionDetail(running.RunID, "analyst")
	if liveR.RunID != running.RunID || liveR.Status != "interrupted" || !liveR.PromptStored ||
		liveR.ProcessTreeReaped || liveR.ClosedOutputs || liveR.ToolsStopped || liveR.EffectsStopped || liveR.CancelRequested {
		t.Fatalf("running 归档恢复后的 live 必须标 interrupted 且不伪造/不误报取消：%+v", liveR)
	}
	if claimsR.AllowRetry || claimsR.AllowRework {
		t.Fatalf("running 归档恢复后的 retry/rework 必须禁用：%+v", claimsR)
	}
	if len(itemsR) != 1 || itemsR[0].Body != "运行中的部分输出" {
		t.Fatalf("running 归档恢复后的部分事件应保留：%+v", itemsR)
	}

	// 不可取消：无论运行页还是详情路由都不发送 cancel，不改变投影/归档，不产生新 run。
	if err := c.RunAction(DetailActionCancel); err == nil {
		t.Fatal("interrupted run 不得经 RunAction(cancel) 取消")
	}
	if err := c.DetailAction(DetailActionCancel); err == nil {
		t.Fatal("interrupted run 不得经 DetailAction(cancel) 取消")
	}
	if err := c.Cancel(); err == nil {
		t.Fatal("interrupted run 不得经 M3Controller.Cancel 取消")
	}
	pAfter := eng.Projection()
	for _, sid := range []string{"ws-running", "ws-cancelling"} {
		sess, _ := findSessionProjection(pAfter, sid)
		if sess.Run == nil || sess.Run.Status != "interrupted" {
			t.Fatalf("拒绝取消后会话 %s 必须保持 interrupted：%+v", sid, sess.Run)
		}
	}
	if got := archiveDirNames(t, globalDir); !reflect.DeepEqual(got, wantDirs) {
		t.Fatalf("重开中断归档不得产生新 run：%v", got)
	}
	if after, err := os.ReadFile(runningPath); err != nil || !bytes.Equal(after, runningBefore) {
		t.Fatalf("拒绝取消后不应改写 running 归档：err=%v", err)
	}
	if after, err := os.ReadFile(cancellingPath); err != nil || !bytes.Equal(after, cancellingBefore) {
		t.Fatalf("拒绝取消后不应改写 cancelling 归档：err=%v", err)
	}
	if n := prober.calls.Load(); n != 0 {
		t.Fatalf("全程不得调用探测/驱动：calls=%d", n)
	}
}

// TestReopenMissingPromptAndPartialInterruptedFinalStayHonest 覆盖两个诚实性边界：
// prompt 原文归档缺失/为空时跳过该条用户消息、给出 Notice 且复制按钮禁用，绝不伪造用户原文；
// 中断 run 若归档里已有部分 Final，保留该真实部分输出，但紧跟系统说明其仅为部分输出、停止未证实且不会自动重跑。
func TestReopenMissingPromptAndPartialInterruptedFinalStayHonest(t *testing.T) {
	t.Run("missing or empty prompt archive skips user message and disables copy", func(t *testing.T) {
		repo := t.TempDir()
		globalDir := t.TempDir()
		base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
		missing := newFixtureArchive("run-noprompt-missing", "ws-noprompt", repo, "analyst", base, base.Add(time.Second), "缺失 prompt 的归档回答")
		empty := newFixtureArchive("run-noprompt-empty", "ws-noprompt", repo, "analyst", base.Add(2*time.Second), base.Add(3*time.Second), "空 prompt 的归档回答")
		writeFixtureArchive(t, globalDir, missing)
		writeFixtureArchive(t, globalDir, empty)
		// missing 不写 prompt.txt；empty 写 0 字节文件：两者都不是合法原文（空输入本不允许启动 run）。
		if err := os.WriteFile(filepath.Join(globalDir, "runs", empty.RunID, "prompt.txt"), nil, 0o600); err != nil {
			t.Fatalf("写入空 prompt 归档: %v", err)
		}
		prober := &countingProber{}
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: prober})
		p := eng.Projection()
		if p.ActiveSessionID != "ws-noprompt" {
			t.Fatalf("应恢复 ws-noprompt 为活动会话：%q", p.ActiveSessionID)
		}
		if !strings.Contains(p.Notice, missing.RunID) || !strings.Contains(p.Notice, empty.RunID) || !strings.Contains(p.Notice, "prompt") {
			t.Fatalf("prompt 原文不可读必须写入指明 run 的 Notice：%q", p.Notice)
		}
		feed := eng.M3FeedMessages("ws-noprompt")
		wantIDs := []string{"engine-run-" + missing.RunID, "engine-run-" + empty.RunID}
		gotIDs := make([]string, len(feed))
		for i, m := range feed {
			gotIDs[i] = m.ID
			if m.Author == "user" || m.Kind == "user-input" || m.Body == "" {
				t.Fatalf("prompt 原文不可读时不得伪造用户消息：%+v", m)
			}
		}
		if !reflect.DeepEqual(gotIDs, wantIDs) {
			t.Fatalf("缺失 prompt 的恢复历史应只有成员结果且顺序正确：got=%v want=%v", gotIDs, wantIDs)
		}
		if feed[0].Author != "analyst.analyst" || feed[0].Body != missing.Run.Final || feed[1].Body != empty.Run.Final {
			t.Fatalf("归档 Final 仍应恢复为成员结果：%+v", feed)
		}
		if _, ok := eng.M3RunPrompt(missing.RunID); ok {
			t.Fatal("缺失的 prompt 原文不得读回")
		}
		if _, ok := eng.M3RunPrompt(empty.RunID); ok {
			t.Fatal("空 prompt 归档不得当作可用原文")
		}

		var copied []string
		c := NewM3Controller(eng)
		c.SetClipboard(func(text string) error {
			copied = append(copied, text)
			return nil
		})
		v := c.View()
		if got := bubbleIDsOf(v.Bubbles); !reflect.DeepEqual(got, wantIDs) {
			t.Fatalf("M3 群聊应只显示归档成员结果：got=%v want=%v", got, wantIDs)
		}
		if !strings.Contains(v.Notice, "prompt") || !strings.Contains(v.Notice, empty.RunID) {
			t.Fatalf("M3 视图应显示 prompt 归档不可读 Notice：%q", v.Notice)
		}
		c.OpenMember("analyst")
		vd := c.View()
		if !vd.DetailOpen || vd.DetailView.RunID != empty.RunID {
			t.Fatalf("OpenMember 应打开最新恢复 run %q：open=%v run=%q", empty.RunID, vd.DetailOpen, vd.DetailView.RunID)
		}
		live, _, _ := eng.M3SessionDetail(empty.RunID, "analyst")
		if live.RunID != empty.RunID || live.PromptStored || live.HasPromptRef {
			t.Fatalf("prompt 归档缺失/为空时 live 不得声称有原文：%+v", live)
		}
		copyBtn, ok := findActionButton(vd.DetailView.Actions, DetailActionCopyPrompt)
		if !ok || !copyBtn.Disabled || !strings.Contains(copyBtn.Reason, "prompt") {
			t.Fatalf("prompt 归档不可用时复制按钮必须禁用并说明原因：%+v", copyBtn)
		}
		if err := c.DetailAction(DetailActionCopyPrompt); err == nil {
			t.Fatal("prompt 归档不可用时 DetailAction(copy-prompt) 必须拒绝")
		}
		if len(copied) != 0 {
			t.Fatalf("禁用复制不得写入剪贴板：%v", copied)
		}
		if _, ok := c.CopiedPrompt(empty.RunID); ok {
			t.Fatal("未成功复制不得记录 CopiedPrompt")
		}
		if n := prober.calls.Load(); n != 0 {
			t.Fatalf("恢复缺失 prompt 归档不得触发探测/驱动：calls=%d", n)
		}
	})

	t.Run("interrupted partial final is kept with explicit warning", func(t *testing.T) {
		repo := t.TempDir()
		globalDir := t.TempDir()
		base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
		partial := newFixtureArchive("run-partial-1", "ws-partial", repo, "analyst", base, base.Add(time.Second), "已输出的半段回答")
		partial.Run.Status = "running"
		partial.Run.Events = []EventSummary{{Seq: 1, Kind: "text", Text: "已输出的半段回答"}}
		partial.Run.ProcessTreeReaped = false
		partial.Run.OutputsClosed = false
		partial.Run.ToolsStopped = false
		partial.Run.EffectsStopped = false
		partial.Run.Stopped = false
		partial.Run.StopEvidence = ""
		writeFixtureArchive(t, globalDir, partial)
		writeFixturePrompt(t, globalDir, partial.RunID, "需要较长时间的任务")
		prober := &countingProber{}
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: prober})

		feed := eng.M3FeedMessages("ws-partial")
		wantIDs := []string{"reopen-user-" + partial.RunID, "engine-run-" + partial.RunID, "reopen-interrupted-" + partial.RunID}
		gotIDs := make([]string, len(feed))
		for i, m := range feed {
			gotIDs[i] = m.ID
		}
		if !reflect.DeepEqual(gotIDs, wantIDs) {
			t.Fatalf("中断 run 的部分输出与系统警告顺序不正确：got=%v want=%v", gotIDs, wantIDs)
		}
		if feed[1].Author != "analyst.analyst" || feed[1].Role != "analyst" || feed[1].Kind != "result" || feed[1].Body != partial.Run.Final {
			t.Fatalf("归档里的部分输出应作为成员结果保留原文：%+v", feed[1])
		}
		warn := feed[2]
		if warn.Author != "system" || warn.Kind != "system" || !strings.Contains(warn.Body, "中断") ||
			!strings.Contains(warn.Body, "部分输出") || !strings.Contains(warn.Body, "停止未证实") || !strings.Contains(warn.Body, "不会自动重跑") {
			t.Fatalf("部分输出后必须紧跟明确的系统警告：%+v", warn)
		}

		var copied []string
		c := NewM3Controller(eng)
		c.SetClipboard(func(text string) error {
			copied = append(copied, text)
			return nil
		})
		v := c.View()
		if got := bubbleIDsOf(v.Bubbles); !reflect.DeepEqual(got, wantIDs) {
			t.Fatalf("M3 群聊顺序不正确：got=%v want=%v", got, wantIDs)
		}
		assertUniqueBubbleIDs(t, v.Bubbles)
		if !strings.Contains(v.Notice, "中断") || !strings.Contains(v.Notice, "不会自动重跑") {
			t.Fatalf("M3 视图应显示中断/不自动重跑 Notice：%q", v.Notice)
		}
		// M1 状态文案与 M3 StopBanner 必须中文说明中断/停止未证实/不会自动重跑（不再只显示裸 interrupted 或空横幅）。
		m1v := NewController(eng).View()
		if m1v.ActiveSession == nil || !strings.Contains(m1v.ActiveSession.Run.StatusText, "中断") ||
			!strings.Contains(m1v.ActiveSession.Run.StatusText, "停止未证实") ||
			!strings.Contains(m1v.ActiveSession.Run.StatusText, "不会自动重跑") {
			t.Fatalf("M1 中断状态文案应说明停止未证实与不会自动重跑：%+v", m1v.ActiveSession)
		}
		if !strings.Contains(v.StopBanner, "上次运行在应用重启时中断") || !strings.Contains(v.StopBanner, "停止未证实") ||
			!strings.Contains(v.StopBanner, "不会自动重跑") {
			t.Fatalf("M3 StopBanner 应说明中断/停止未证实/不会自动重跑：%q", v.StopBanner)
		}
		c.OpenBubble("engine-run-" + partial.RunID)
		vd := c.View()
		if !vd.DetailOpen || vd.DetailView.RunID != partial.RunID || vd.DetailView.MemberID != "analyst.analyst" {
			t.Fatalf("中断 run 的成员结果气泡仍应能打开归档详情：open=%v run=%q member=%q", vd.DetailOpen, vd.DetailView.RunID, vd.DetailView.MemberID)
		}
		if vd.DetailView.Stop.Stopped || vd.DetailView.Stop.SafeCancelled || vd.DetailView.Stop.Label != "停止未证实" {
			t.Fatalf("中断 run 详情必须显示停止未证实：%+v", vd.DetailView.Stop)
		}
		live, claims, items := eng.M3SessionDetail(partial.RunID, "analyst.analyst")
		if live.Status != "interrupted" || live.ProcessTreeReaped || live.ClosedOutputs || live.ToolsStopped ||
			live.EffectsStopped || live.CancelRequested || !live.PromptStored {
			t.Fatalf("中断 run 的 live 不正确：%+v", live)
		}
		if claims.AllowRetry || claims.AllowRework || !claims.AllowViewPrompt {
			t.Fatalf("中断 run 的 claims 不正确：%+v", claims)
		}
		if len(items) != 1 || items[0].Kind != "text" || items[0].Body != "已输出的半段回答" {
			t.Fatalf("中断 run 的详情 items 应保留归档的部分输出：%+v", items)
		}
		if b, ok := findActionButton(vd.DetailView.Actions, DetailActionCopyPrompt); !ok || b.Disabled {
			t.Fatalf("prompt 归档存在时复制按钮应可用：%+v", b)
		}
		if err := c.DetailAction(DetailActionCopyPrompt); err != nil {
			t.Fatalf("复制中断 run 的 prompt: %v", err)
		}
		if len(copied) != 1 || copied[0] != "需要较长时间的任务" {
			t.Fatalf("剪贴板应收到中断 run 的 prompt 原文：%q", copied)
		}
		if got := archiveDirNames(t, globalDir); !reflect.DeepEqual(got, []string{partial.RunID}) {
			t.Fatalf("恢复中断 run 不得自动重跑：%v", got)
		}
		if n := prober.calls.Load(); n != 0 {
			t.Fatalf("全程不得调用探测/驱动：calls=%d", n)
		}
	})
}

// TestReopenSkipsCorruptInvalidAndUnsafeArchives 覆盖：损坏 JSON、缺字段、runId 与目录不一致、非法目录名、
// 缺少 run.json 的归档逐个跳过并记录可读 Notice，不崩溃、不阻塞其它有效归档恢复，也不把无效数据当可用。
func TestReopenSkipsCorruptInvalidAndUnsafeArchives(t *testing.T) {
	repo := t.TempDir()
	globalDir := t.TempDir()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	runsDir := filepath.Join(globalDir, "runs")

	valid := newFixtureArchive("run-valid", "ws-valid", repo, "analyst", base.Add(5*time.Second), base.Add(6*time.Second), "有效归档的回答")
	writeFixtureArchive(t, globalDir, valid)
	writeFixturePrompt(t, globalDir, valid.RunID, "有效归档的提问")

	// 非法目录名（含空格）：即使 run.json 可解析也不得恢复。
	unsafe := newFixtureArchive("run-unsafe", "ws-unsafe", repo, "analyst", base, base.Add(time.Second), "非法目录名不应恢复")
	writeFixtureArchiveAt(t, globalDir, "bad name", unsafe)

	// 损坏 JSON + 存在的 prompt.txt：不得恢复，更不得把 prompt 当可用会话。
	corruptDir := filepath.Join(runsDir, "run-badjson")
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatalf("创建损坏归档目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "run.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("写入损坏 run.json: %v", err)
	}
	writeFixturePrompt(t, globalDir, "run-badjson", "损坏归档的 prompt 不应恢复")

	// 缺关键字段（无 session / run.id 等）。
	missingDir := filepath.Join(runsDir, "run-missingfields")
	if err := os.MkdirAll(missingDir, 0o700); err != nil {
		t.Fatalf("创建缺字段归档目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(missingDir, "run.json"), []byte(`{"version":1,"runId":"run-missingfields","run":{"RunID":"run-missingfields","Status":"completed","Final":"缺少会话字段"}}`), 0o600); err != nil {
		t.Fatalf("写入缺字段 run.json: %v", err)
	}

	// runId 与目录名不一致。
	mismatch := newFixtureArchive("run-mismatch-source", "ws-mismatch", repo, "analyst", base, base.Add(time.Second), "不一致归档不应恢复")
	writeFixtureArchiveAt(t, globalDir, "run-mismatch", mismatch)
	writeFixturePrompt(t, globalDir, "run-mismatch", "不一致归档提问")

	// 目录存在但没有 run.json。
	noArchiveDir := filepath.Join(runsDir, "run-norunjson")
	if err := os.MkdirAll(noArchiveDir, 0o700); err != nil {
		t.Fatalf("创建缺 run.json 目录: %v", err)
	}
	writeFixturePrompt(t, globalDir, "run-norunjson", "缺少 run.json 的提问")

	// session.id 含 path 非法字符（不是安全字符集）：明确跳过，不进入 sessions map。
	badSession := newFixtureArchive("run-badsession", "../escape", repo, "analyst", base, base.Add(time.Second), "非法 session.id 不应恢复")
	writeFixtureArchive(t, globalDir, badSession)

	// 未知 run.status：不猜测语义，按无效归档明确跳过。
	badStatus := newFixtureArchive("run-badstatus", "ws-badstatus", repo, "analyst", base, base.Add(time.Second), "未知状态不应恢复")
	badStatus.Run.Status = "mystery"
	writeFixtureArchive(t, globalDir, badStatus)

	// 缺少起止时间戳：排序/展示无依据，按缺字段明确跳过。
	badTime := newFixtureArchive("run-notime", "ws-notime", repo, "analyst", base, base.Add(time.Second), "缺时间戳不应恢复")
	badTime.StartedAt = time.Time{}
	badTime.UpdatedAt = time.Time{}
	writeFixtureArchive(t, globalDir, badTime)

	// runs 下的普通文件不是归档目录，应被忽略且不产生 Notice。
	if err := os.WriteFile(filepath.Join(runsDir, "stray.txt"), []byte("stray"), 0o600); err != nil {
		t.Fatalf("写入 stray 文件: %v", err)
	}

	prober := &countingProber{}
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: prober})
	if n := prober.calls.Load(); n != 0 {
		t.Fatalf("跳过损坏归档过程不得调用探测/驱动：calls=%d", n)
	}
	p := eng.Projection()
	if p.ActiveSessionID != "ws-valid" {
		t.Fatalf("有效归档应正常恢复为活动会话：%q", p.ActiveSessionID)
	}
	if len(p.Sessions) != 1 || p.Sessions[0].ID != "ws-valid" {
		t.Fatalf("损坏/非法归档不得进入 sessions：%+v", p.Sessions)
	}
	sess, _ := findSessionProjection(p, "ws-valid")
	if sess.Run == nil || sess.Run.RunID != valid.RunID || sess.Run.Status != "completed" || sess.Run.Final != valid.Run.Final {
		t.Fatalf("有效归档恢复结果不正确：%+v", sess.Run)
	}
	for _, bad := range []string{"bad name", "run-badjson", "run-missingfields", "run-mismatch", "run-norunjson", "run-badsession", "run-badstatus", "run-notime"} {
		if !strings.Contains(p.Notice, bad) {
			t.Fatalf("归档校验 Notice 应指明被跳过的归档 %q：%q", bad, p.Notice)
		}
	}
	if !strings.Contains(p.Notice, "非法字符") || !strings.Contains(p.Notice, "未知的 run.status") || !strings.Contains(p.Notice, "缺少 startedAt") {
		t.Fatalf("Notice 应说明 session.id 非法/未知状态/缺时间戳的跳过原因：%q", p.Notice)
	}
	if !strings.Contains(p.Notice, "跳过") {
		t.Fatalf("损坏归档应留下可读的跳过 Notice：%q", p.Notice)
	}
	if strings.Contains(p.Notice, "stray.txt") {
		t.Fatalf("runs 下的普通文件不应被当作损坏归档报告：%q", p.Notice)
	}

	feed := eng.M3FeedMessages("ws-valid")
	wantIDs := []string{"reopen-user-" + valid.RunID, "engine-run-" + valid.RunID}
	gotIDs := make([]string, len(feed))
	for i, m := range feed {
		gotIDs[i] = m.ID
	}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("恢复群聊历史应只包含有效归档：got=%v want=%v", gotIDs, wantIDs)
	}
	if feed[0].Body != "有效归档的提问" || feed[1].Body != valid.Run.Final {
		t.Fatalf("有效归档历史内容不正确：%+v", feed)
	}
	for _, absent := range []string{"", "ws-unknown", "ws-badstatus", "ws-notime", "ws-unsafe", "ws-mismatch"} {
		if got := eng.M3FeedMessages(absent); len(got) != 0 {
			t.Fatalf("未恢复/不存在会话 %q 不得返回任何历史：%+v", absent, got)
		}
	}

	c := NewM3Controller(eng)
	v := c.View()
	if got := bubbleIDsOf(v.Bubbles); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("M3 群聊应只显示有效归档历史：got=%v want=%v", got, wantIDs)
	}
	if !strings.Contains(v.Notice, "跳过") || !strings.Contains(v.Notice, "run-badjson") {
		t.Fatalf("M3 视图应显示归档跳过提示：%q", v.Notice)
	}
	for _, badRun := range []string{"run-badjson", "run-unsafe", "run-missingfields", "run-mismatch", "run-norunjson", "run-badsession", "run-badstatus", "run-notime"} {
		live, claims, items := eng.M3SessionDetail(badRun, "analyst")
		if live.RunID != "" || len(items) != 0 || claims.AllowViewPrompt || claims.AllowRetry || claims.AllowRework {
			t.Fatalf("被跳过的归档 %q 不得提供详情 live/items/能力：live=%+v claims=%+v items=%d", badRun, live, claims, len(items))
		}
	}
	c.OpenBubble("engine-run-" + valid.RunID)
	vd := c.View()
	if !vd.DetailOpen || vd.DetailView.RunID != valid.RunID || vd.DetailView.MemberID != "analyst.analyst" {
		t.Fatalf("有效归档仍应可打开详情：open=%v run=%q member=%q", vd.DetailOpen, vd.DetailView.RunID, vd.DetailView.MemberID)
	}
	if b, ok := findActionButton(vd.DetailView.Actions, DetailActionCopyPrompt); !ok || b.Disabled {
		t.Fatalf("有效归档详情复制按钮应可用：%+v", b)
	}
	// 既有目录/文件不被改动，也不会为无效归档补建 run。
	if _, err := os.Stat(runningArchiveProbePath(globalDir, "run-badjson")); err != nil {
		t.Fatalf("损坏归档目录应保留原样：%v", err)
	}
	wantDirsAfter := []string{"bad name", "run-badjson", "run-badsession", "run-badstatus", "run-mismatch", "run-missingfields", "run-norunjson", "run-notime", valid.RunID}
	sort.Strings(wantDirsAfter)
	if got := archiveDirNames(t, globalDir); !reflect.DeepEqual(got, wantDirsAfter) {
		t.Fatalf("恢复不得新增/删除归档目录：%v", got)
	}
	if n := prober.calls.Load(); n != 0 {
		t.Fatalf("全程不得调用探测/驱动：calls=%d", n)
	}
}

func runningArchiveProbePath(globalDir, runID string) string {
	return filepath.Join(globalDir, "runs", runID, "run.json")
}

// TestReopenNewInputContinuesRestoredSession 覆盖：恢复后的会话可再次 submit-input 创建新 run；
// 旧历史由 provider 提供、新消息由 c.messages/engineRunMessages 提供，不重复且顺序正确；
// 旧归档不变、新归档正常落盘、冻结规则不被破坏、新会话 ID 不与恢复会话冲突。
func TestReopenNewInputContinuesRestoredSession(t *testing.T) {
	repo := t.TempDir()
	globalDir := t.TempDir()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)

	prior := newFixtureArchive("run-ws-1-prior", "ws-1", repo, "analyst", base, base.Add(time.Second), "上一轮完整回答全文\n第二行保留")
	prior.Run.Events = []EventSummary{{Seq: 1, Kind: "text", Text: "上一轮工具输出", Truncated: true}}
	prior.Run.Caps = agent.Caps{Sandbox: true, Resume: true}
	prior.Session.BackendSessID = "backend-old"
	priorPath := writeFixtureArchive(t, globalDir, prior)
	writeFixturePrompt(t, globalDir, prior.RunID, "上一轮提问原文  \n")
	priorBytes, err := os.ReadFile(priorPath)
	if err != nil {
		t.Fatalf("读取旧归档原文: %v", err)
	}

	prober := &countingProber{}
	gate := &recordingScopeGate{}
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: gate, Prober: prober})
	if n := prober.calls.Load(); n != 0 {
		t.Fatalf("重开恢复不得调用探测/驱动：calls=%d", n)
	}
	p := eng.Projection()
	if p.ActiveSessionID != "ws-1" {
		t.Fatalf("应恢复会话 ws-1 为活动会话：%q", p.ActiveSessionID)
	}
	sess, _ := findSessionProjection(p, "ws-1")
	if !sess.Frozen || sess.BackendSessID != "backend-old" {
		t.Fatalf("恢复会话应保持冻结并保留归档后端会话绑定：%+v", sess)
	}

	c := NewM3Controller(eng)
	v := c.View()
	wantOldIDs := []string{"reopen-user-" + prior.RunID, "engine-run-" + prior.RunID}
	if got := bubbleIDsOf(v.Bubbles); !reflect.DeepEqual(got, wantOldIDs) {
		t.Fatalf("恢复后群聊应显示旧历史：got=%v want=%v", got, wantOldIDs)
	}
	if oldResult := mustBubble(t, v.Bubbles, "engine-run-"+prior.RunID); oldResult.Message.Body != prior.Run.Final || oldResult.BodyText != prior.Run.Final {
		t.Fatalf("恢复历史应保留上一轮回答全文：%+v", oldResult)
	}

	// 模拟发现层在恢复后登记了该会话绑定的 dsh 入口（缺失路径快速失败，不真实调用模型/桥接）。
	injectMissingDSH(eng, t.TempDir())
	newPrompt := "恢复后的新输入：继续对话  \n"
	if err := c.SubmitInput(newPrompt); err != nil {
		t.Fatalf("恢复后 submit-input 应成功提交新 run：%v", err)
	}
	waitRunFinished(t, eng, "ws-1")
	p2 := eng.Projection()
	sess2, _ := findSessionProjection(p2, "ws-1")
	if sess2.Run == nil || sess2.Run.RunID == "" {
		t.Fatalf("新输入后缺少 run 投影：%+v", sess2)
	}
	newRunID := sess2.Run.RunID
	if newRunID == prior.RunID {
		t.Fatalf("恢复后新输入必须创建新 runID，不能复用归档 run：%q", newRunID)
	}
	if sess2.Run.Status != "failed" || sess2.Run.Err == "" {
		t.Fatalf("缺失入口的新 run 应如实失败：%+v", sess2.Run)
	}
	if !sess2.Frozen || sess2.DefaultRole != prior.Session.DefaultRole || sess2.Model != prior.Session.Model ||
		sess2.DriverID != prior.Session.DriverID || sess2.FrozenSummary != prior.Session.FrozenSummary {
		t.Fatalf("恢复后新 run 不得破坏冻结规则：\n got=%+v\nwant role=%q model=%q driver=%q summary=%q",
			sess2, prior.Session.DefaultRole, prior.Session.Model, prior.Session.DriverID, prior.Session.FrozenSummary)
	}
	// 新 run 不满足 resume（匹配实例 Caps.Resume=false），旧后端绑定不沿用；缺失入口无真实回执。
	if sess2.BackendSessID != "" {
		t.Fatalf("非 resume 新 run 不应沿用旧 BackendSessID：%q", sess2.BackendSessID)
	}
	gateCalls := gate.snapshotCalls()
	if len(gateCalls) != 1 || gateCalls[0].RunID != newRunID || gateCalls[0].Member != "analyst" {
		t.Fatalf("新 run 仍须按现有 startRun 规则经过写域准入门一次：%+v", gateCalls)
	}

	newArch := waitFixtureArchive(t, globalDir, newRunID, func(a fixtureArchive) bool { return a.Run.Status == "failed" })
	if newArch.Session.ID != "ws-1" || !newArch.Session.Frozen || newArch.Session.DefaultRole != prior.Session.DefaultRole ||
		newArch.Session.Model != prior.Session.Model || newArch.Session.DriverID != prior.Session.DriverID ||
		newArch.Session.FrozenSummary != prior.Session.FrozenSummary || newArch.Session.BackendSessID != "" {
		t.Fatalf("新 run 归档的会话快照不正确：%+v", newArch.Session)
	}
	assertRunProjectionsEqual(t, "恢复后新 run 归档", newArch.Run, fixtureRunCopy(sess2.Run))
	if b, err := os.ReadFile(filepath.Join(globalDir, "runs", newRunID, "prompt.txt")); err != nil || string(b) != newPrompt {
		t.Fatalf("新 run prompt 原文应按原字节归档：err=%v body=%q", err, string(b))
	}
	if after, err := os.ReadFile(priorPath); err != nil || !bytes.Equal(after, priorBytes) {
		t.Fatalf("新 run 不得改写旧 run 归档：err=%v", err)
	}
	wantDirs := []string{prior.RunID, newRunID}
	sort.Strings(wantDirs)
	if got := archiveDirNames(t, globalDir); !reflect.DeepEqual(got, wantDirs) {
		t.Fatalf("归档目录应恰好包含旧 run 与新 run：got=%v want=%v", got, wantDirs)
	}

	// 群聊：旧历史（provider）在前，本进程新用户消息（c.messages）在后，不重复。
	v2 := c.View()
	ids2 := bubbleIDsOf(v2.Bubbles)
	if len(ids2) != 3 || ids2[0] != wantOldIDs[0] || ids2[1] != wantOldIDs[1] || !strings.HasPrefix(ids2[2], "local-user-") {
		t.Fatalf("恢复后新输入的群聊顺序应为旧历史 + 新用户消息：%v", ids2)
	}
	assertUniqueBubbleIDs(t, v2.Bubbles)
	newUser := v2.Bubbles[2]
	if newUser.Message.Author != "user" || newUser.Message.Kind != "user-input" || newUser.Message.Body != newPrompt ||
		newUser.Message.RunID != newRunID || newUser.BodyText != newPrompt {
		t.Fatalf("新用户消息气泡应绑定新 run 并保留原文：%+v", newUser)
	}
	oldResult := mustBubble(t, v2.Bubbles, "engine-run-"+prior.RunID)
	if oldResult.Message.RunID != prior.RunID || oldResult.Message.Body != prior.Run.Final || oldResult.BodyText != prior.Run.Final {
		t.Fatalf("新输入后旧历史必须保持不变：%+v", oldResult)
	}
	if v2.ChatRunID != newRunID {
		t.Fatalf("新 run 后 ChatRunID 应指向新 run %q：%q", newRunID, v2.ChatRunID)
	}
	if len(v2.Members) != 1 || v2.Members[0].MemberID != "analyst.analyst" {
		t.Fatalf("新输入后成员头像条应保持：%+v", v2.Members)
	}

	var copied []string
	c.SetClipboard(func(text string) error {
		copied = append(copied, text)
		return nil
	})
	// 新 run 详情：OpenMember 绑定新 run，复制新 prompt 原文。
	c.OpenMember("analyst")
	vd := c.View()
	if !vd.DetailOpen || vd.DetailView.RunID != newRunID || vd.DetailView.MemberID != "analyst" {
		t.Fatalf("新输入后 OpenMember 应打开新 run %q：open=%v run=%q", newRunID, vd.DetailOpen, vd.DetailView.RunID)
	}
	if b, ok := findActionButton(vd.DetailView.Actions, DetailActionCopyPrompt); !ok || b.Disabled {
		t.Fatalf("新 run prompt 归档存在时复制按钮应可用：%+v", b)
	}
	if err := c.DetailAction(DetailActionCopyPrompt); err != nil {
		t.Fatalf("新 run 复制 prompt: %v", err)
	}
	if len(copied) != 1 || copied[0] != newPrompt {
		t.Fatalf("剪贴板应收到新 run 的 prompt 原文：%q", copied)
	}
	if got, ok := c.CopiedPrompt(newRunID); !ok || got != newPrompt {
		t.Fatalf("CopiedPrompt(%q) 不正确：ok=%v got=%q", newRunID, ok, got)
	}

	// 旧 run 仍能经 OpenBubble 从恢复归档打开详情（含截断事件）并复制旧 prompt。
	c.CloseDetail()
	c.OpenBubble("engine-run-" + prior.RunID)
	vOld := c.View()
	if !vOld.DetailOpen || vOld.DetailView.RunID != prior.RunID || vOld.DetailView.MemberID != "analyst.analyst" {
		t.Fatalf("新 run 后旧历史气泡仍应打开旧 run 归档详情：open=%v run=%q member=%q", vOld.DetailOpen, vOld.DetailView.RunID, vOld.DetailView.MemberID)
	}
	if vOld.DetailView.Total != 1 || len(vOld.DetailView.Items) != 1 || !vOld.DetailView.Items[0].Truncated {
		t.Fatalf("旧 run 详情应来自恢复的归档事件并保留截断标记：%+v", vOld.DetailView.Items)
	}
	if b, ok := findActionButton(vOld.DetailView.Actions, DetailActionCopyPrompt); !ok || b.Disabled {
		t.Fatalf("旧 run 复制按钮应仍可用：%+v", b)
	}
	if err := c.DetailAction(DetailActionCopyPrompt); err != nil {
		t.Fatalf("旧 run 复制 prompt: %v", err)
	}
	if len(copied) != 2 || copied[1] != "上一轮提问原文  \n" {
		t.Fatalf("剪贴板应收到旧 run 的 prompt 原文：%q", copied)
	}

	// 恢复会话占用 ws-1：新建会话必须分配不冲突的新 ID。
	if err := eng.Submit(Command{Kind: "new-session", Workspace: repo, Role: "analyst"}); err != nil {
		t.Fatalf("恢复后 new-session: %v", err)
	}
	p3 := eng.Projection()
	if len(p3.Sessions) != 2 || p3.ActiveSessionID == "" || p3.ActiveSessionID == "ws-1" {
		t.Fatalf("新建会话必须获得不与恢复会话冲突的新 ID：active=%q sessions=%+v", p3.ActiveSessionID, p3.Sessions)
	}
	if p3.Sessions[0].ID != "ws-1" || p3.Sessions[1].ID != p3.ActiveSessionID {
		t.Fatalf("会话列表应保留恢复会话并追加新会话：%+v", p3.Sessions)
	}
	if n := prober.calls.Load(); n != 0 {
		t.Fatalf("恢复+新输入+新建会话不得触发探测：calls=%d", n)
	}
}

// TestReopenRunArchiveWriteFailureIsVisible 覆盖归档写入失败不得静默吞掉：
// 启动时归档失败 → 不冻结/不建 run/返回包装错误并写 Notice；
// 终态归档失败 → 保留内存事实、写 Notice、磁盘仍是较早 running 快照（恢复时按中断处理）；
// 取消时归档失败 → 真实取消请求与状态保留，失败通过 Notice 可见。
func TestReopenRunArchiveWriteFailureIsVisible(t *testing.T) {
	t.Run("start archive failure aborts before freeze and run", func(t *testing.T) {
		globalDir := t.TempDir()
		sentinel := errors.New("注入归档写入失败-start")
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
		injectMissingDSH(eng, t.TempDir())
		var writes atomic.Int32
		eng.writeRunArchiveFile = func(path string, data []byte) error {
			writes.Add(1)
			return sentinel
		}
		sid := newTestSession(t, eng, "analyst")
		err := eng.Submit(Command{Kind: "submit-input", SessionID: sid, Text: "归档失败不应启动运行"})
		if err == nil {
			t.Fatal("归档写入失败不得返回成功")
		}
		if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "归档") {
			t.Fatalf("启动归档失败必须返回包装错误：%v", err)
		}
		if writes.Load() != 1 {
			t.Fatalf("启动时应尝试写入一次初始归档：%d", writes.Load())
		}
		sess, ok := findSessionProjection(eng.Projection(), sid)
		if !ok {
			t.Fatalf("会话应仍存在：%+v", sess)
		}
		if sess.Frozen {
			t.Fatal("初始归档失败不得冻结会话（首条输入未生效）")
		}
		if sess.Run != nil {
			t.Fatalf("初始归档失败不得创建运行投影：%+v", sess.Run)
		}
		if got := archiveDirNames(t, globalDir); len(got) != 0 {
			t.Fatalf("初始归档失败不得残留 run 归档目录/prompt：%v", got)
		}
		notice := eng.Projection().Notice
		if !strings.Contains(notice, "归档写入失败") || !strings.Contains(notice, sentinel.Error()) {
			t.Fatalf("启动归档失败必须写入 UI Notice：%q", notice)
		}
		c := NewM3Controller(eng)
		v := c.View()
		if !strings.Contains(v.Notice, "归档") || v.Running || len(v.Bubbles) != 0 || len(v.Buttons) != 0 {
			t.Fatalf("启动归档失败后 M3 视图应显示 Notice 且无运行状态/按钮：notice=%q running=%v bubbles=%d buttons=%d",
				v.Notice, v.Running, len(v.Bubbles), len(v.Buttons))
		}
	})

	t.Run("final archive failure keeps run facts and reports notice", func(t *testing.T) {
		globalDir := t.TempDir()
		sentinel := errors.New("注入归档写入失败-final")
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
		injectMissingDSH(eng, t.TempDir())
		var writes atomic.Int32
		eng.writeRunArchiveFile = func(path string, data []byte) error {
			if writes.Add(1) == 1 {
				return writeFileAtomic(filepath.Dir(path), ".run-*.tmp", path, data, 0o600)
			}
			return sentinel
		}
		sid := newTestSession(t, eng, "analyst")
		if err := eng.Submit(Command{Kind: "submit-input", SessionID: sid, Text: "起始归档成功、终态归档失败"}); err != nil {
			t.Fatalf("初始归档成功时应启动运行：%v", err)
		}
		waitRunFinished(t, eng, sid)
		sess, _ := findSessionProjection(eng.Projection(), sid)
		if sess.Run == nil || sess.Run.RunID == "" {
			t.Fatalf("终态归档失败不得清空内存运行投影：%+v", sess)
		}
		runID := sess.Run.RunID
		if sess.Run.Status != "failed" || sess.Run.Err == "" {
			t.Fatalf("终态归档失败不得破坏内存运行事实：%+v", sess.Run)
		}

		// 终态归档写入在解锁后执行：等待写入尝试完成并产生 Notice。
		deadline := time.Now().Add(10 * time.Second)
		var notice string
		for time.Now().Before(deadline) {
			if writes.Load() >= 2 {
				notice = eng.Projection().Notice
				if strings.Contains(notice, sentinel.Error()) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !strings.Contains(notice, "归档") || !strings.Contains(notice, runID) || !strings.Contains(notice, sentinel.Error()) {
			t.Fatalf("终态归档写入失败必须写入包含 runID 与原因的 UI Notice：%q", notice)
		}
		c := NewM3Controller(eng)
		v := c.View()
		if !strings.Contains(v.Notice, "归档") || !strings.Contains(v.Notice, sentinel.Error()) {
			t.Fatalf("终态归档失败必须在 M3 视图 Notice 可见：%q", v.Notice)
		}
		if v.Running || len(v.Bubbles) != 0 {
			t.Fatalf("归档失败不应伪造运行态或成员输出：running=%v bubbles=%+v", v.Running, v.Bubbles)
		}

		// 磁盘归档仍停留在较早的 running 快照，不能把未成功落盘的终态伪装成已保存。
		stale := readFixtureArchive(t, globalDir, runID)
		if stale.Run.Status != "running" || stale.Run.Err != "" || stale.Run.Final != "" {
			t.Fatalf("终态归档未写入成功时磁盘必须仍是较早的 running 快照：%+v", stale.Run)
		}
		assertNoArchiveTempFiles(t, globalDir, runID)

		// 重启：这台未完成归档按中断处理，保留未证实停止、不自动重跑、不调用探测/驱动。
		prober := &countingProber{}
		restarted := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: prober})
		if n := prober.calls.Load(); n != 0 {
			t.Fatalf("恢复中断归档不得调用探测/驱动：calls=%d", n)
		}
		p2 := restarted.Projection()
		sess2, _ := findSessionProjection(p2, sid)
		if sess2.Run == nil || sess2.Run.RunID != runID || sess2.Run.Status != "interrupted" {
			t.Fatalf("未成功落盘的 running 归档重开必须标为 interrupted：%+v", sess2.Run)
		}
		if !strings.Contains(sess2.Run.Err, "上次运行在应用重启时中断，停止未证实，不会自动重跑") {
			t.Fatalf("interrupted run 必须带明确说明：%q", sess2.Run.Err)
		}
		if sess2.Run.ProcessTreeReaped || sess2.Run.OutputsClosed || sess2.Run.ToolsStopped || sess2.Run.EffectsStopped || sess2.Run.Stopped {
			t.Fatalf("重开不得为中断 run 伪造停止事实：%+v", sess2.Run)
		}
		if !strings.Contains(p2.Notice, "中断") || !strings.Contains(p2.Notice, "不会自动重跑") {
			t.Fatalf("重开应给出中断提示：%q", p2.Notice)
		}
		if got := archiveDirNames(t, globalDir); !reflect.DeepEqual(got, []string{runID}) {
			t.Fatalf("恢复中断归档不得自动重跑：%v", got)
		}
		if got := readFixtureArchive(t, globalDir, runID); got.Run.Status != "running" {
			t.Fatalf("恢复只读归档，不得改写磁盘原文：%+v", got.Run)
		}
	})

	t.Run("cancel archive failure keeps cancel request and reports notice", func(t *testing.T) {
		globalDir := t.TempDir()
		sentinel := errors.New("注入归档写入失败-cancel")
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
		sid := newTestSession(t, eng, "analyst")
		runID := "run-cancel-archive-fail"
		var cancelCalls atomic.Int32
		seedLocalRun(t, eng, sid, &RunProjection{
			RunID: runID, Status: "running", Model: "跟随 CLI 默认",
			Driver: "dsh-native", DriverID: "dsh-native",
		}, func() { cancelCalls.Add(1) })
		eng.writeRunArchiveFile = func(path string, data []byte) error { return sentinel }

		if err := eng.Submit(Command{Kind: "cancel", SessionID: sid, Fields: map[string]string{"runId": runID}}); err != nil {
			t.Fatalf("取消请求本身应已发送（归档失败通过 Notice 上报）：%v", err)
		}
		if cancelCalls.Load() != 1 {
			t.Fatalf("真实取消请求必须已发送一次：%d", cancelCalls.Load())
		}
		sess, _ := findSessionProjection(eng.Projection(), sid)
		if sess.Run == nil || sess.Run.Status != "cancelling" || sess.Run.StopEvidence != "cancel-request-sent" {
			t.Fatalf("归档失败不得撤销真实取消请求状态：%+v", sess.Run)
		}
		if sess.Run.ProcessTreeReaped || sess.Run.ToolsStopped || sess.Run.EffectsStopped || sess.Run.Stopped {
			t.Fatalf("取消请求不得伪造已停止事实：%+v", sess.Run)
		}
		notice := eng.Projection().Notice
		if !strings.Contains(notice, "归档写入失败") || !strings.Contains(notice, runID) || !strings.Contains(notice, sentinel.Error()) {
			t.Fatalf("取消时归档失败必须写入 UI Notice：%q", notice)
		}
		c := NewM3Controller(eng)
		if v := c.View(); !strings.Contains(v.Notice, "归档写入失败") || !strings.Contains(v.Notice, sentinel.Error()) {
			t.Fatalf("取消时归档失败必须在 M3 视图 Notice 可见：%q", v.Notice)
		}
	})
}

// TestRunArchivePersistsEventAndCancelRequest 验证事件只追加到 events.jsonl（O(1)，不重写 run.json），
// 取消状态迁移才重写 run.json 且快照包含当时全部事件/Final/截断标记；取消只记录请求证据、不伪造停止事实。
func TestRunArchivePersistsEventAndCancelRequest(t *testing.T) {
	globalDir := t.TempDir()
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
	t.Cleanup(func() { eng.closeAllEventLogs() })
	sid := newTestSession(t, eng, "analyst")
	runID := "run-archive-updates"
	var cancelCalls atomic.Int32
	seedLocalRun(t, eng, sid, &RunProjection{
		RunID: runID, Status: "running", Model: "跟随 CLI 默认",
		Driver: "dsh-native", DriverID: "dsh-native", Caps: agent.Caps{Sandbox: true},
	}, func() { cancelCalls.Add(1) })

	// 预置运行中的起始归档：与 startRun 初始快照使用同一快照/落盘路径。
	eng.mu.Lock()
	snap, ok := eng.snapshotRunLocked(eng.sessions[sid], runID)
	eng.mu.Unlock()
	if !ok {
		t.Fatal("无法为种子运行生成归档快照")
	}
	eng.persistRunSnapshot(snap)
	a0 := readFixtureArchive(t, globalDir, runID)
	if a0.Run.Status != "running" || a0.Session.ID != sid || !a0.Session.Frozen || a0.Session.DefaultRole != "analyst" {
		t.Fatalf("运行中初始归档不正确：%+v", a0)
	}
	if a0.Run.ProcessTreeReaped || a0.Run.OutputsClosed || a0.Run.ToolsStopped || a0.Run.EffectsStopped || a0.Run.Stopped {
		t.Fatalf("运行中初始归档不得伪造停止事实：%+v", a0.Run)
	}

	// appendEvent 只追加 events.jsonl：Truncated 与工具前缀都在事件日志中，run.json 不被逐事件重写。
	eng.appendEvent(sid, runID, agent.Event{Kind: agent.EventText, Seq: 1, Text: "流式输出一", Truncated: true})
	eng.appendEvent(sid, runID, agent.Event{Kind: agent.EventToolCall, Seq: 2, Text: "读取文件", Tool: "read"})
	pMid := eng.Projection()
	sessMid, _ := findSessionProjection(pMid, sid)
	if sessMid.Run == nil || len(sessMid.Run.Events) != 2 || sessMid.Run.Final != "流式输出一" {
		t.Fatalf("事件追加后内存投影应即时包含事件与 Final：%+v", sessMid.Run)
	}
	a1 := readFixtureArchive(t, globalDir, runID)
	if a1.Seq != a0.Seq || len(a1.Run.Events) != 0 || a1.Run.Final != "" || a1.Run.Status != "running" {
		t.Fatalf("事件追加不得逐事件重写 run.json（快照应保持不变，事件只在 events.jsonl）：before=%+v after=%+v", a0.Run, a1.Run)
	}
	if !a1.UpdatedAt.Equal(a0.UpdatedAt) {
		t.Fatalf("事件追加不得改变 run.json 快照的 UpdatedAt：before=%v after=%v", a0.UpdatedAt, a1.UpdatedAt)
	}
	logEvents := readFixtureEvents(t, globalDir, runID)
	if len(logEvents) != 2 {
		t.Fatalf("events.jsonl 应包含追加的两条事件：%+v", logEvents)
	}
	if ev := logEvents[0]; ev.Seq != 1 || ev.Kind != "text" || ev.Text != "流式输出一" || !ev.Truncated || ev.RecordedAt.IsZero() {
		t.Fatalf("文本事件日志不正确（应保留 seq/Truncated/时间）：%+v", ev)
	}
	if ev := logEvents[1]; ev.Seq != 2 || ev.Kind != "tool_call" || ev.Text != "[read] 读取文件" || ev.Tool != "read" || ev.RecordedAt.IsZero() {
		t.Fatalf("工具事件日志应保留工具前缀与 Tool/时间：%+v", ev)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(eventsLogPath(globalDir, runID)); err != nil {
			t.Fatalf("stat events.jsonl: %v", err)
		} else if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("events.jsonl 权限应为 0600，实际 %04o", perm)
		}
	}

	// cancelRun 状态迁移时才重写 run.json：cancelling + 取消请求证据 + 当时全部事件/Final，不伪造停止事实。
	if err := eng.Submit(Command{Kind: "cancel", SessionID: sid, Fields: map[string]string{"runId": runID}}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if cancelCalls.Load() != 1 {
		t.Fatalf("取消应触发一次真实 cancel 函数：%d", cancelCalls.Load())
	}
	a2 := readFixtureArchive(t, globalDir, runID)
	if a2.Run.Status != "cancelling" || a2.Run.StopEvidence != "cancel-request-sent" {
		t.Fatalf("取消后归档应记录 cancelling 与取消请求证据：%+v", a2.Run)
	}
	if a2.Run.ProcessTreeReaped || a2.Run.ToolsStopped || a2.Run.EffectsStopped || a2.Run.Stopped {
		t.Fatalf("取消请求不得在归档中伪造已停止：%+v", a2.Run)
	}
	if a2.Seq <= a0.Seq || a2.UpdatedAt.Before(a0.UpdatedAt) {
		t.Fatalf("取消状态迁移应写入更新后的 run.json 快照：before=%+v after=%+v", a0, a2)
	}
	if len(a2.Run.Events) != 2 || a2.Run.Events[0].Text != "流式输出一" || !a2.Run.Events[0].Truncated ||
		a2.Run.Events[1].Text != "[read] 读取文件" || a2.Run.Events[1].Tool != "read" {
		t.Fatalf("取消快照必须保留已有事件与截断标记：%+v", a2.Run.Events)
	}
	if a2.Run.Final != "流式输出一" {
		t.Fatalf("取消快照应包含当时已累积的 Final：%q", a2.Run.Final)
	}
	pAfter := eng.Projection()
	sessAfter, _ := findSessionProjection(pAfter, sid)
	assertRunProjectionsEqual(t, "取消快照与内存投影", a2.Run, *sessAfter.Run)
	if gotLog := readFixtureEvents(t, globalDir, runID); len(gotLog) != 2 {
		t.Fatalf("取消不应改写或追加事件日志：%+v", gotLog)
	}
	assertNoArchiveTempFiles(t, globalDir, runID)

	// 详情视图直接读取投影（与归档一致）：非 running 前仍为 cancelling，停止未证实。
	live, claims, items := eng.M3SessionDetail(runID, "analyst")
	if live.Status != "cancelling" || !live.CancelRequested || live.ProcessTreeReaped || live.ToolsStopped || live.EffectsStopped || live.ClosedOutputs {
		t.Fatalf("取消后详情 live 必须诚实保留未证实状态：%+v", live)
	}
	if claims.AllowRetry || claims.AllowRework || len(items) != 2 || !items[0].Truncated || items[1].Body != "[read] 读取文件" {
		t.Fatalf("取消后详情 claims/items 不正确：claims=%+v items=%+v", claims, items)
	}
}

// TestReopenFeedScopedToSessionAfterNewSessionAndOpenWorkspace 覆盖 I1：
// 恢复历史只在原恢复会话可见；NewSession/OpenWorkspace 切到新会话后旧气泡/旧徽标消失，
// OpenBubble 旧气泡找不到、OpenMember 不得沿旧消息/旧 chatRunID 打开旧 run 详情或复制旧 prompt，
// 新会话的新 run 只显示自身内容；旧会话的历史仍按原 sessionID 可取（只是不再渲染到新会话）。
func TestReopenFeedScopedToSessionAfterNewSessionAndOpenWorkspace(t *testing.T) {
	cases := []struct {
		name     string
		switchTo func(c *M3Controller, repo string) error
	}{
		{"new session", func(c *M3Controller, _ string) error { return c.NewSession() }},
		{"open workspace", func(c *M3Controller, repo string) error { return c.OpenWorkspace(repo) }},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			repo := initGitRepo(t)
			globalDir := t.TempDir()
			base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
			prior := newFixtureArchive("run-ws-1-prior", "ws-1", repo, "analyst", base, base.Add(time.Second), "旧会话归档回答")
			prior.Run.Events = []EventSummary{{Seq: 1, Kind: "text", Text: "旧会话归档回答", Truncated: true}}
			oldPath := writeFixtureArchive(t, globalDir, prior)
			writeFixturePrompt(t, globalDir, prior.RunID, "旧会话归档提问")
			oldBytes, err := os.ReadFile(oldPath)
			if err != nil {
				t.Fatalf("读取旧归档原文: %v", err)
			}
			prober := &countingProber{}
			eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: prober})
			c := NewM3Controller(eng)
			wantOld := []string{"reopen-user-" + prior.RunID, "engine-run-" + prior.RunID}

			// 恢复会话仍显示自己的历史。
			v := c.View()
			if got := bubbleIDsOf(v.Bubbles); !reflect.DeepEqual(got, wantOld) {
				t.Fatalf("恢复会话应显示历史：got=%v want=%v", got, wantOld)
			}
			if len(v.Members) != 1 || v.Members[0].MemberID != "analyst.analyst" || v.ChatRunID != prior.RunID {
				t.Fatalf("恢复会话历史徽标/ChatRunID 不正确：members=%+v chatRunID=%q", v.Members, v.ChatRunID)
			}
			if got := eng.M3FeedMessages("ws-1"); len(got) != 2 {
				t.Fatalf("恢复会话 ws-1 的历史应可按会话 ID 取得：%+v", got)
			}
			for _, absent := range []string{"", "ws-unknown"} {
				if got := eng.M3FeedMessages(absent); len(got) != 0 {
					t.Fatalf("未恢复会话 %q 不得返回历史：%+v", absent, got)
				}
			}

			// 切换会话（NewSession / OpenWorkspace）：旧历史、旧徽标必须消失。
			injectMissingDSH(eng, t.TempDir())
			// 预检 Git 工作区（高负载下 git 只读检查偶发抖动时由测试前置重试；被测的 OpenWorkspace 仍会真实校验）。
			ensureGitWorktree(t, repo)
			if err := tc.switchTo(c, repo); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			vNew := c.View()
			newSID := vNew.ActiveSessionID
			if newSID == "" || newSID == "ws-1" {
				t.Fatalf("%s 后应切到新会话：active=%q", tc.name, newSID)
			}
			if len(vNew.Bubbles) != 0 {
				t.Fatalf("%s 后新会话不得显示旧恢复历史气泡：%v", tc.name, bubbleIDsOf(vNew.Bubbles))
			}
			if len(vNew.Members) != 0 {
				t.Fatalf("%s 后新会话不得显示旧成员徽标：%+v", tc.name, vNew.Members)
			}
			if vNew.ChatRunID != "" || vNew.DetailOpen || vNew.Running {
				t.Fatalf("%s 后不应保留旧 run 路由/详情/运行态：chatRunID=%q open=%v running=%v", tc.name, vNew.ChatRunID, vNew.DetailOpen, vNew.Running)
			}
			if got := eng.M3FeedMessages(newSID); len(got) != 0 {
				t.Fatalf("新会话 %q 不得查到旧恢复历史：%+v", newSID, got)
			}
			if got := eng.M3FeedMessages("ws-1"); len(got) != 2 {
				t.Fatalf("旧会话历史仍应按原 sessionID 可查（只是不渲染到新会话）：%+v", got)
			}

			var copied []string
			c.SetClipboard(func(text string) error {
				copied = append(copied, text)
				return nil
			})
			// 旧历史气泡在新会话不可见：OpenBubble 不得打开旧详情。
			c.OpenBubble("engine-run-" + prior.RunID)
			if c.View().DetailOpen {
				t.Fatalf("%s 后旧历史气泡不可见，OpenBubble 不得打开旧 run 详情：%+v", tc.name, c.View().DetailView)
			}
			c.OpenMessageDetail("engine-run-"+prior.RunID, DetailLiveState{}, DetailClaims{})
			if c.View().DetailOpen {
				t.Fatalf("%s 后旧历史气泡不可见，OpenMessageDetail 不得打开旧 run 详情：%+v", tc.name, c.View().DetailView)
			}
			if notice := c.View().Notice; !strings.Contains(notice, "未找到") {
				t.Fatalf("%s 后 OpenMessageDetail 旧气泡应提示未找到：%q", tc.name, notice)
			}
			// OpenMember 在新会话尚无 run 时不得沿旧消息/旧 chatRunID 打开旧 run 或复制旧 prompt。
			c.OpenMember("analyst")
			vd := c.View()
			if vd.DetailView.RunID == prior.RunID {
				t.Fatalf("%s 后 OpenMember 不得打开旧会话 run 详情：%+v", tc.name, vd.DetailView)
			}
			if vd.DetailOpen {
				if vd.DetailView.RunID != "" {
					t.Fatalf("%s 后新会话无 run，详情路由应为空：%q", tc.name, vd.DetailView.RunID)
				}
				for _, id := range []string{DetailActionCopyPrompt, DetailActionCancel, DetailActionRetry, DetailActionRework} {
					b, ok := findActionButton(vd.DetailView.Actions, id)
					if !ok || !b.Disabled || b.Reason == "" {
						t.Fatalf("%s 后空路由详情的 %s 必须禁用并说明原因：%+v", tc.name, id, b)
					}
				}
				if err := c.DetailAction(DetailActionCopyPrompt); err == nil {
					t.Fatalf("%s 后空路由详情不得复制旧 prompt", tc.name)
				}
				if len(copied) != 0 {
					t.Fatalf("%s 后空路由详情不得写入旧 prompt 到剪贴板：%v", tc.name, copied)
				}
				c.CloseDetail()
			}

			// 新会话提交新 run：群聊只显示新会话自己的内容（缺失入口失败无 Final → 仅新用户消息）。
			newPrompt := "新会话自己的提问"
			if err := c.SubmitInput(newPrompt); err != nil {
				t.Fatalf("%s 后新会话 submit-input: %v", tc.name, err)
			}
			waitRunFinished(t, eng, newSID)
			vRun := c.View()
			if len(vRun.Bubbles) != 1 {
				t.Fatalf("%s 后新会话新 run 只应显示自身内容，不得混入旧历史：%v", tc.name, bubbleIDsOf(vRun.Bubbles))
			}
			nb := vRun.Bubbles[0]
			if nb.Message.Author != "user" || nb.Message.Body != newPrompt || nb.Message.Kind != "user-input" ||
				nb.Message.RunID == "" || nb.Message.RunID == prior.RunID {
				t.Fatalf("%s 后新会话用户消息应只绑定新 run：%+v", tc.name, nb.Message)
			}
			if vRun.ChatRunID != nb.Message.RunID {
				t.Fatalf("%s 后 ChatRunID 应指向新 run %q：%q", tc.name, nb.Message.RunID, vRun.ChatRunID)
			}
			if len(vRun.Members) != 0 {
				t.Fatalf("%s 后新会话不得残留旧 analyst 徽标：%+v", tc.name, vRun.Members)
			}
			for _, id := range bubbleIDsOf(vRun.Bubbles) {
				if id == wantOld[0] || id == wantOld[1] {
					t.Fatalf("%s 后新会话气泡出现旧历史 ID %q", tc.name, id)
				}
			}
			// 新 run 详情（OpenMember）只绑定新 run，不得打开旧会话。
			c.OpenMember("analyst")
			vDet := c.View()
			if vDet.DetailOpen && vDet.DetailView.RunID == prior.RunID {
				t.Fatalf("%s 后新 run OpenMember 不得打开旧 run：%+v", tc.name, vDet.DetailView)
			}
			if vDet.DetailOpen && vDet.DetailView.RunID != nb.Message.RunID {
				t.Fatalf("%s 后 OpenMember 应绑定新 run %q：%q", tc.name, nb.Message.RunID, vDet.DetailView.RunID)
			}
			// 旧归档字节未被改写。
			if after, err := os.ReadFile(oldPath); err != nil || !bytes.Equal(after, oldBytes) {
				t.Fatalf("%s 后旧归档不应被改写：err=%v", tc.name, err)
			}
			if n := prober.calls.Load(); n != 0 {
				t.Fatalf("%s 切换/新 run 不得触发探测：calls=%d", tc.name, n)
			}
		})
	}
}

// TestRunTurnWaitsForTerminalArchivePersistence 覆盖 I2：
// 终态归档被慢写阻塞时，内存已是终态但磁盘仍是启动时的真实 running 归档（非夹具/种子），RunTurn 必须尚未返回；
// 该 running 归档可被另一实例恢复为 interrupted；释放写入后 RunTurn 返回，此刻磁盘 run.json 立即是终态。
func TestRunArchiveRunTurnWaitsForTerminalPersistence(t *testing.T) {
	globalDir := t.TempDir()
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
	injectMissingDSH(eng, t.TempDir())
	sid := newTestSession(t, eng, "analyst")
	s0, _ := findSessionProjection(eng.Projection(), sid)
	repoDir := s0.Dir
	var calls atomic.Int32
	finalWriteBlocked := make(chan struct{})
	releaseFinal := make(chan struct{})
	eng.writeRunArchiveFile = func(path string, data []byte) error {
		if calls.Add(1) > 1 {
			close(finalWriteBlocked)
			<-releaseFinal
		}
		return writeFileAtomic(filepath.Dir(path), ".run-*.tmp", path, data, 0o600)
	}
	type turnResult struct {
		res RunProjection
		err error
	}
	done := make(chan turnResult, 1)
	go func() {
		res, err := eng.RunTurn(Command{Kind: "submit-input", SessionID: sid, Text: "RunTurn 等待终态落盘"})
		done <- turnResult{res: res, err: err}
	}()
	select {
	case <-finalWriteBlocked:
	case <-time.After(15 * time.Second):
		t.Fatal("等待终态归档写入开始超时")
	}
	// 终态写入被阻塞：内存已是终态，磁盘仍是 startRun 写下的真实 running 归档。
	waitRunFinished(t, eng, sid)
	sess, _ := findSessionProjection(eng.Projection(), sid)
	if sess.Run == nil || sess.Run.RunID == "" || sess.Run.Status != "failed" || sess.Run.Err == "" {
		t.Fatalf("前置：内存终态应已产生（failed + Err）：%+v", sess.Run)
	}
	runID := sess.Run.RunID
	runningOnDisk := readFixtureArchive(t, globalDir, runID)
	if runningOnDisk.Run.Status != "running" || runningOnDisk.Run.RunID != runID ||
		!runningOnDisk.Session.Frozen || runningOnDisk.Session.ID != sid || runningOnDisk.Session.Dir != repoDir {
		t.Fatalf("终态落盘前磁盘应仍是真实启动快照 running：%+v", runningOnDisk)
	}
	// RunTurn 在终态归档落盘前不得返回。
	select {
	case r := <-done:
		t.Fatalf("RunTurn 在终态归档落盘前返回：%+v", r)
	case <-time.After(120 * time.Millisecond):
	}

	// 该真实 running 归档可被另一个实例恢复为 interrupted（不重跑、不调探测/驱动）。
	watcherProber := &countingProber{}
	watcher := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: watcherProber})
	wp := watcher.Projection()
	wsess, _ := findSessionProjection(wp, sid)
	if wsess.Run == nil || wsess.Run.RunID != runID || wsess.Run.Status != "interrupted" {
		t.Fatalf("真实 running 归档应被恢复为 interrupted：%+v", wsess.Run)
	}
	if !strings.Contains(wsess.Run.Err, "上次运行在应用重启时中断，停止未证实，不会自动重跑") {
		t.Fatalf("真实 running 归档恢复后应带中断说明：%q", wsess.Run.Err)
	}
	if !strings.Contains(wp.Notice, "中断") || !strings.Contains(wp.Notice, "不会自动重跑") {
		t.Fatalf("真实 running 归档恢复应给出中断 Notice：%q", wp.Notice)
	}
	if watcherProber.calls.Load() != 0 {
		t.Fatalf("恢复真实 running 归档不得调用探测/驱动：calls=%d", watcherProber.calls.Load())
	}

	// 释放终态写入：RunTurn 返回时与返回后立即读取磁盘，都必须是终态快照。
	close(releaseFinal)
	var got turnResult
	select {
	case got = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("等待 RunTurn 返回超时")
	}
	if got.err != nil {
		t.Fatalf("RunTurn 返回错误：%v", got.err)
	}
	if got.res.RunID != runID || got.res.Status != "failed" || got.res.Err == "" {
		t.Fatalf("RunTurn 返回的终态投影不正确：%+v", got.res)
	}
	terminalOnDisk := readFixtureArchive(t, globalDir, runID)
	if terminalOnDisk.Run.Status != "failed" || terminalOnDisk.Run.Err == "" {
		t.Fatalf("RunTurn 返回时磁盘 run.json 必须已是终态（无需轮询等待）：%+v", terminalOnDisk.Run)
	}
	assertRunProjectionsEqual(t, "RunTurn 返回时的终态归档", terminalOnDisk.Run, got.res)
	if calls.Load() < 2 {
		t.Fatalf("终态归档写入应至少被调用两次（启动 + 终态）：%d", calls.Load())
	}
	assertNoArchiveTempFiles(t, globalDir, runID)
}

// TestRunTurnReportsTerminalArchiveFailure 覆盖 I2 失败语义：终态归档写入失败时 RunTurn 不得静默成功，
// 必须返回包装错误；内存终态事实保留、Notice 可见、磁盘仍是较早的 running 快照。
func TestRunArchiveRunTurnReportsTerminalFailure(t *testing.T) {
	globalDir := t.TempDir()
	sentinel := errors.New("注入终态归档写入失败")
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
	injectMissingDSH(eng, t.TempDir())
	sid := newTestSession(t, eng, "analyst")
	var calls atomic.Int32
	eng.writeRunArchiveFile = func(path string, data []byte) error {
		if calls.Add(1) == 1 {
			return writeFileAtomic(filepath.Dir(path), ".run-*.tmp", path, data, 0o600)
		}
		return sentinel
	}
	res, err := eng.RunTurn(Command{Kind: "submit-input", SessionID: sid, Text: "终态归档失败时 RunTurn 必须报错"})
	if err == nil {
		t.Fatal("终态归档写入失败时 RunTurn 必须返回错误，不得当作已保存成功")
	}
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "归档") {
		t.Fatalf("RunTurn 应返回包装的终态归档错误：%v", err)
	}
	if res.RunID == "" || res.Status != "failed" || res.Err == "" {
		t.Fatalf("RunTurn 出错时仍应返回内存终态投影：%+v", res)
	}
	sess, _ := findSessionProjection(eng.Projection(), sid)
	if sess.Run == nil || sess.Run.RunID != res.RunID || sess.Run.Status != "failed" {
		t.Fatalf("终态归档失败不得破坏内存终态事实：%+v", sess.Run)
	}
	notice := eng.Projection().Notice
	if !strings.Contains(notice, "归档写入失败") || !strings.Contains(notice, res.RunID) || !strings.Contains(notice, sentinel.Error()) {
		t.Fatalf("终态归档失败必须写入含 runID 与原因的 Notice：%q", notice)
	}
	stale := readFixtureArchive(t, globalDir, res.RunID)
	if stale.Run.Status != "running" {
		t.Fatalf("终态归档未成功时磁盘必须仍是较早的 running 快照：%+v", stale.Run)
	}
	assertNoArchiveTempFiles(t, globalDir, res.RunID)
}

// TestWriteFileAtomicSurvivesOpenReaderOnWindows 覆盖 I3 的底层重试回归：
// 读者持有目标文件句柄时，Windows 上 rename 先因共享冲突/拒绝访问失败；读者释放后有限退避重试必须成功，
// 内容替换为新数据且不残留临时文件。非 Windows 上 rename 可原子替换已打开文件，直接校验内容。
func TestRunArchiveAtomicRenameSurvivesOpenReader(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "run.json")
	if err := writeFileAtomic(dir, ".run-*.tmp", path, []byte("old"), 0o600); err != nil {
		t.Fatalf("准备初始文件: %v", err)
	}
	reader, err := os.Open(path)
	if err != nil {
		t.Fatalf("打开读者句柄: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- writeFileAtomic(dir, ".run-*.tmp", path, []byte("new-terminal"), 0o600)
	}()
	if runtime.GOOS == "windows" {
		select {
		case werr := <-done:
			_ = reader.Close()
			t.Fatalf("Windows 上读者持有目标句柄时 rename 不应立即成功（无法验证共享冲突重试）：%v", werr)
		case <-time.After(60 * time.Millisecond):
		}
		if err := reader.Close(); err != nil {
			t.Fatalf("关闭读者句柄: %v", err)
		}
	} else {
		_ = reader.Close()
	}
	select {
	case werr := <-done:
		if werr != nil {
			t.Fatalf("读者释放后原子写入应通过有限重试成功：%v", werr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("等待原子重命名重试超时")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "new-terminal" {
		t.Fatalf("重命名后内容应为新数据：err=%v body=%q", err, string(b))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取目录: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("重试成功后不得残留临时文件 %q", e.Name())
		}
	}
}

// TestRunTurnTerminalArchiveStableUnderConcurrentReader 覆盖 I3 的引擎级回归：
// 终态归档慢写期间持续有并发读者反复读取 run.json；Windows 共享冲突经 rename 重试后终态必须成功落盘，
// RunTurn 返回后磁盘立即是终态（-count=20 重复稳定）。非 Windows 上同样验证一致性。
func TestRunArchiveTerminalStableUnderConcurrentReader(t *testing.T) {
	const rounds = 2
	for round := 0; round < rounds; round++ {
		globalDir := t.TempDir()
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
		injectMissingDSH(eng, t.TempDir())
		var calls atomic.Int32
		eng.writeRunArchiveFile = func(path string, data []byte) error {
			if calls.Add(1) > 1 {
				// 给并发读者持续持句柄的时间窗，再让 writeFileAtomic 在 Windows 上遇到共享冲突并重试。
				time.Sleep(60 * time.Millisecond)
			}
			return writeFileAtomic(filepath.Dir(path), ".run-*.tmp", path, data, 0o600)
		}
		sid := newTestSession(t, eng, "analyst")
		type turnResult struct {
			res RunProjection
			err error
		}
		done := make(chan turnResult, 1)
		go func() {
			res, err := eng.RunTurn(Command{Kind: "submit-input", SessionID: sid, Text: "并发读者下终态归档"})
			done <- turnResult{res: res, err: err}
		}()
		// 等 startRun 写出启动归档目录，找到本次 runID；随后持续并发读取 run.json。
		runsDir := filepath.Join(globalDir, "runs")
		runID := ""
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) && runID == "" {
			if entries, err := os.ReadDir(runsDir); err == nil {
				for _, e := range entries {
					if e.IsDir() && safeRunID(e.Name()) {
						runID = e.Name()
						break
					}
				}
			}
			if runID == "" {
				time.Sleep(2 * time.Millisecond)
			}
		}
		if runID == "" {
			t.Fatalf("第 %d 轮未观察到运行归档目录", round)
		}
		path := filepath.Join(runsDir, runID, "run.json")
		stop := make(chan struct{})
		readerDone := make(chan struct{})
		go func() {
			defer close(readerDone)
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = os.ReadFile(path)
				runtime.Gosched()
			}
		}()
		var got turnResult
		select {
		case got = <-done:
		case <-time.After(20 * time.Second):
			close(stop)
			<-readerDone
			t.Fatalf("第 %d 轮 RunTurn 超时", round)
		}
		close(stop)
		<-readerDone
		if got.err != nil {
			t.Fatalf("第 %d 轮并发读者导致终态归档失败：%v", round, got.err)
		}
		final := readFixtureArchive(t, globalDir, runID)
		if final.Run.Status != "failed" || final.Run.RunID != got.res.RunID || final.Run.Err == "" {
			t.Fatalf("第 %d 轮 RunTurn 返回后磁盘应立即为终态：%+v", round, final.Run)
		}
		if strings.Contains(eng.Projection().Notice, "归档写入失败") {
			t.Fatalf("第 %d 轮终态归档重试成功后不应残留归档失败 Notice：%q", round, eng.Projection().Notice)
		}
		assertNoArchiveTempFiles(t, globalDir, runID)
	}
}

// TestArchiveEventLogLargeRunRecoversAndTerminalStaysConsistent 覆盖 I4 的规模回归：
// 520 条事件（含 ~1.9KB 大文本与工具事件）只追加到 events.jsonl，不逐事件重写 run.json、不超时；
// 运行中崩溃场景下恢复由事件日志补齐全部事件与部分 Final（interrupted、详情含完整事件）；
// 终态快照写入后 run.json 含完整 Events/Final，重开恢复 completed 且事件不丢，归档大小与事件内容线性合理。
func TestRunArchiveEventLogLargeRunRecoversAndTerminalConsistent(t *testing.T) {
	globalDir := t.TempDir()
	const eventCount = 520
	chunk := strings.Repeat("大段输出数据-", 100) // 约 1.9KB/条
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
	t.Cleanup(func() { eng.closeAllEventLogs() })
	sid := newTestSession(t, eng, "analyst")
	runID := "run-archive-large"
	seedLocalRun(t, eng, sid, &RunProjection{
		RunID: runID, Status: "running", Model: "跟随 CLI 默认",
		Driver: "dsh-native", DriverID: "dsh-native", Caps: agent.Caps{Sandbox: true},
	}, nil)
	eng.mu.Lock()
	snap0, ok := eng.snapshotRunLocked(eng.sessions[sid], runID)
	eng.mu.Unlock()
	if !ok {
		t.Fatal("无法生成运行中初始快照")
	}
	if err := eng.persistRunSnapshot(snap0); err != nil {
		t.Fatalf("写入运行中初始快照: %v", err)
	}
	initialRunJSON, err := os.ReadFile(filepath.Join(globalDir, "runs", runID, "run.json"))
	if err != nil {
		t.Fatalf("读取初始 run.json: %v", err)
	}

	// 追加 520 条事件（每 5 条混入一条工具事件；含 Truncated 标记）。
	totalTextBytes := 0
	expectedFinal := strings.Builder{}
	appendStart := time.Now()
	for i := 0; i < eventCount; i++ {
		if i%5 == 0 {
			eng.appendEvent(sid, runID, agent.Event{
				Kind: agent.EventToolCall, Seq: i + 1, Text: "工具调用输出", Tool: "read", Truncated: i%10 == 0,
			})
			continue
		}
		text := fmt.Sprintf("事件%03d：", i) + chunk
		totalTextBytes += len(text)
		expectedFinal.WriteString(text)
		eng.appendEvent(sid, runID, agent.Event{Kind: agent.EventText, Seq: i + 1, Text: text, Truncated: i == 2})
	}
	appendElapsed := time.Since(appendStart)
	t.Logf("追加 %d 条大文本事件耗时：%v", eventCount, appendElapsed)
	if appendElapsed > 30*time.Second {
		t.Fatalf("追加 %d 条大文本事件耗时过长：%v", eventCount, appendElapsed)
	}
	p := eng.Projection()
	sessMid, _ := findSessionProjection(p, sid)
	if len(sessMid.Run.Events) != eventCount || sessMid.Run.Final != expectedFinal.String() {
		t.Fatalf("内存投影应包含全部事件与 Final：events=%d finalLen=%d", len(sessMid.Run.Events), len(sessMid.Run.Final))
	}
	logBytes, err := os.ReadFile(eventsLogPath(globalDir, runID))
	if err != nil {
		t.Fatalf("读取 events.jsonl: %v", err)
	}
	logEvents := readFixtureEvents(t, globalDir, runID)
	if len(logEvents) != eventCount {
		t.Fatalf("events.jsonl 应逐条追加 %d 条事件：%d", eventCount, len(logEvents))
	}
	if logBytes[0] != '{' || logBytes[len(logBytes)-1] != '\n' {
		t.Fatalf("events.jsonl 应为完整的 NDJSON 行")
	}
	if len(logBytes) < totalTextBytes || len(logBytes) > totalTextBytes*2+eventCount*256 {
		t.Fatalf("events.jsonl 大小应与事件内容线性相关：size=%d textBytes=%d events=%d", len(logBytes), totalTextBytes, eventCount)
	}
	if ev := logEvents[0]; ev.Seq != 1 || ev.Kind != "tool_call" || ev.Text != "[read] 工具调用输出" || ev.Tool != "read" || !ev.Truncated {
		t.Fatalf("首条工具事件日志字段不正确：%+v", ev)
	}
	if ev := logEvents[2]; ev.Seq != 3 || ev.Kind != "text" || !ev.Truncated || !strings.HasPrefix(ev.Text, "事件002：") {
		t.Fatalf("文本事件日志应保留 Truncated/seq/内容：%+v", ev)
	}

	// 逐事件不重写 run.json：仍是最初的 running 小快照，且大小不随事件增长。
	stale := readFixtureArchive(t, globalDir, runID)
	if stale.Run.Status != "running" || len(stale.Run.Events) != 0 || stale.Seq != snap0.Seq {
		t.Fatalf("逐事件追加不得重写 run.json 快照：seq=%d status=%s events=%d", stale.Seq, stale.Run.Status, len(stale.Run.Events))
	}
	if len(initialRunJSON) > 8*1024 {
		t.Fatalf("初始 run.json 不应因事件变大：%d 字节", len(initialRunJSON))
	}
	runJSONAfterAppend, err := os.ReadFile(filepath.Join(globalDir, "runs", runID, "run.json"))
	if err != nil {
		t.Fatalf("再读 run.json: %v", err)
	}
	if !bytes.Equal(runJSONAfterAppend, initialRunJSON) {
		t.Fatalf("520 条事件期间 run.json 字节不应变化（未逐事件重写）")
	}
	assertNoArchiveTempFiles(t, globalDir, runID)

	// 运行中崩溃：另一实例只读归档恢复：状态 interrupted、事件由日志补齐、部分 Final 由 text 事件还原。
	proberB := &countingProber{}
	engB := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: proberB})
	if proberB.calls.Load() != 0 {
		t.Fatalf("重开恢复不得调用探测/驱动：calls=%d", proberB.calls.Load())
	}
	pB := engB.Projection()
	sessB, _ := findSessionProjection(pB, sid)
	if sessB.Run == nil || sessB.Run.Status != "interrupted" || len(sessB.Run.Events) != eventCount {
		t.Fatalf("运行中崩溃恢复应标 interrupted 且由 events.jsonl 补齐 %d 条事件：status=%v events=%d", eventCount, sessB.Run.Status, len(sessB.Run.Events))
	}
	if sessB.Run.Final != expectedFinal.String() {
		t.Fatalf("中断恢复应由已归档 text 事件还原部分 Final：gotLen=%d wantLen=%d", len(sessB.Run.Final), expectedFinal.Len())
	}
	for i, ev := range sessB.Run.Events {
		if ev.Seq != i+1 {
			t.Fatalf("恢复事件顺序/seq 不连续：index=%d seq=%d", i, ev.Seq)
		}
	}
	if ev := sessB.Run.Events[eventCount-1]; ev.Kind != "text" || !strings.HasPrefix(ev.Text, fmt.Sprintf("事件%03d：", eventCount-1)) {
		t.Fatalf("恢复的最后一条事件内容不正确：%+v", ev)
	}
	if !strings.Contains(pB.Notice, "中断") || !strings.Contains(pB.Notice, "不会自动重跑") {
		t.Fatalf("恢复中断归档应写 Notice：%q", pB.Notice)
	}
	liveB, _, itemsB := engB.M3SessionDetail(runID, "analyst")
	if liveB.Status != "interrupted" || len(itemsB) != eventCount {
		t.Fatalf("中断恢复详情应包含全部 %d 条事件：status=%q items=%d", eventCount, liveB.Status, len(itemsB))
	}
	if itemsB[0].Kind != "tool_call" || !itemsB[0].Truncated || itemsB[2].Kind != "text" || !itemsB[2].Truncated {
		t.Fatalf("恢复详情应保留事件 Kind/Truncated：first=%+v third=%+v", itemsB[0], itemsB[2])
	}

	// 模拟真实 runLoop 终态：同一 run 写入终态字段后走相同的快照/落盘路径（run.json 终态含完整 Events）。
	eng.mu.Lock()
	sA := eng.sessions[sid]
	sA.proj.Run.Status = "completed"
	sA.proj.Run.ExitCode = 0
	sA.proj.Run.HasExitCode = true
	sA.proj.Run.ProcessTreeReaped = true
	sA.proj.Run.OutputsClosed = true
	sA.proj.Run.ToolsStopped = true
	sA.proj.Run.EffectsStopped = true
	eng.writeSessionToListLocked(sA)
	snapFinal, ok := eng.snapshotRunLocked(sA, runID)
	eng.mu.Unlock()
	if !ok {
		t.Fatal("无法生成终态快照")
	}
	if err := eng.persistRunSnapshot(snapFinal); err != nil {
		t.Fatalf("写入终态快照: %v", err)
	}
	finalArch := readFixtureArchive(t, globalDir, runID)
	if finalArch.Run.Status != "completed" || len(finalArch.Run.Events) != eventCount || finalArch.Run.Final != expectedFinal.String() {
		t.Fatalf("终态 run.json 应含完整事件与 Final：status=%q events=%d finalLen=%d", finalArch.Run.Status, len(finalArch.Run.Events), len(finalArch.Run.Final))
	}
	terminalRunBytes, err := os.ReadFile(filepath.Join(globalDir, "runs", runID, "run.json"))
	if err != nil {
		t.Fatalf("读取终态 run.json: %v", err)
	}
	if len(terminalRunBytes) > totalTextBytes*2+eventCount*256+64*1024 {
		t.Fatalf("终态 run.json 大小应与事件内容线性相关：size=%d textBytes=%d", len(terminalRunBytes), totalTextBytes)
	}

	// 终态重开：completed、事件/Final 不丢；详情逐条可读。
	proberC := &countingProber{}
	engC := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: proberC})
	pC := engC.Projection()
	sessC, _ := findSessionProjection(pC, sid)
	if sessC.Run == nil || sessC.Run.Status != "completed" || len(sessC.Run.Events) != eventCount || sessC.Run.Final != expectedFinal.String() {
		t.Fatalf("终态重开恢复不正确：%+v", sessC.Run)
	}
	liveC, _, itemsC := engC.M3SessionDetail(runID, "analyst")
	if liveC.Status != "completed" || len(itemsC) != eventCount || itemsC[eventCount-1].Body != fmt.Sprintf("事件%03d：", eventCount-1)+chunk {
		t.Fatalf("终态重开详情应完整：status=%q items=%d", liveC.Status, len(itemsC))
	}
	if proberC.calls.Load() != 0 {
		t.Fatalf("终态重开不得调用探测：calls=%d", proberC.calls.Load())
	}
	if got := archiveDirNames(t, globalDir); !reflect.DeepEqual(got, []string{runID}) {
		t.Fatalf("大文本运行重开不应新增 run 归档：%v", got)
	}
}

// TestArchiveEventLogCorruptLinesAreIgnoredSafely 覆盖 I4 的损坏/截断事件日志：
// events.jsonl 的截断行/缺 kind 行及其后的行一律不采信，只保留此前完整有效前缀；run.json 仍有效时恢复该 run，
// 事件内容不完整/不伪造部分输出并给出可读 Notice；恢复不改写原始日志。
func TestRunArchiveEventLogCorruptLinesIgnoredSafely(t *testing.T) {
	t.Run("truncated line and following valid line are ignored", func(t *testing.T) {
		globalDir := t.TempDir()
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
		t.Cleanup(func() { eng.closeAllEventLogs() })
		sid := newTestSession(t, eng, "analyst")
		runID := "run-log-corrupt"
		seedLocalRun(t, eng, sid, &RunProjection{
			RunID: runID, Status: "running", Model: "跟随 CLI 默认",
			Driver: "dsh-native", DriverID: "dsh-native", Caps: agent.Caps{Sandbox: true},
		}, nil)
		eng.mu.Lock()
		snap, ok := eng.snapshotRunLocked(eng.sessions[sid], runID)
		eng.mu.Unlock()
		if !ok {
			t.Fatal("无法生成初始快照")
		}
		if err := eng.persistRunSnapshot(snap); err != nil {
			t.Fatalf("写入初始快照: %v", err)
		}
		eng.appendEvent(sid, runID, agent.Event{Kind: agent.EventText, Seq: 1, Text: "第一条"})
		eng.appendEvent(sid, runID, agent.Event{Kind: agent.EventText, Seq: 2, Text: "第二条"})
		eng.appendEvent(sid, runID, agent.Event{Kind: agent.EventText, Seq: 3, Text: "第三条"})
		logPath := eventsLogPath(globalDir, runID)
		f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatalf("打开 events.jsonl 追加损坏行: %v", err)
		}
		// 截断行（无结束引号/括号）+ 其后一行看似完整的事件：都不得采信。
		_, _ = f.WriteString("{\"seq\":4,\"kind\":\"text\",\"text\":\"截断的一半\"\n")
		_, _ = f.WriteString("{\"seq\":5,\"kind\":\"text\",\"text\":\"损坏行之后不应采信\"}\n")
		_ = f.Close()
		corruptBytes, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("读取损坏日志原文: %v", err)
		}

		prober := &countingProber{}
		engB := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: prober})
		p := engB.Projection()
		sess, _ := findSessionProjection(p, sid)
		if sess.Run == nil || sess.Run.Status != "interrupted" {
			t.Fatalf("run.json 仍有效时应恢复为 interrupted：%+v", sess.Run)
		}
		if len(sess.Run.Events) != 3 {
			t.Fatalf("只应保留损坏行之前的 3 条完整事件：%+v", sess.Run.Events)
		}
		for _, ev := range sess.Run.Events {
			if strings.Contains(ev.Text, "截断的一半") || strings.Contains(ev.Text, "不应采信") {
				t.Fatalf("损坏行及其后的行不得成为有效事件：%+v", ev)
			}
		}
		if sess.Run.Final != "第一条第二条第三条" {
			t.Fatalf("中断恢复的 Final 只能来自完整有效前缀：%q", sess.Run.Final)
		}
		if !strings.Contains(p.Notice, "events.jsonl") || !strings.Contains(p.Notice, "损坏") || !strings.Contains(p.Notice, "3 条完整事件") {
			t.Fatalf("损坏事件日志应写入可读 Notice（保留 3 条）：%q", p.Notice)
		}
		_, _, items := engB.M3SessionDetail(runID, "analyst")
		if len(items) != 3 || items[2].Body != "第三条" {
			t.Fatalf("恢复详情也只应含 3 条完整有效事件：%+v", items)
		}
		if after, err := os.ReadFile(logPath); err != nil || !bytes.Equal(after, corruptBytes) {
			t.Fatalf("恢复只读归档，不应改写损坏日志：err=%v", err)
		}
		if prober.calls.Load() != 0 {
			t.Fatalf("恢复损坏事件日志不得调用探测/驱动：calls=%d", prober.calls.Load())
		}
	})

	t.Run("line missing kind is treated as corrupt", func(t *testing.T) {
		repo := t.TempDir()
		globalDir := t.TempDir()
		base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
		a := newFixtureArchive("run-log-nokind", "ws-log-nokind", repo, "analyst", base, base.Add(time.Second), "")
		a.Run.Status = "running"
		a.Run.Final = ""
		writeFixtureArchive(t, globalDir, a)
		writeFixturePrompt(t, globalDir, a.RunID, "无 kind 事件日志的提问")
		if err := os.WriteFile(eventsLogPath(globalDir, a.RunID), []byte("{\"seq\":1,\"text\":\"缺少 kind 的行\"}\n"), 0o600); err != nil {
			t.Fatalf("写入缺 kind 的 events.jsonl: %v", err)
		}
		prober := &countingProber{}
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: prober})
		p := eng.Projection()
		sess, _ := findSessionProjection(p, "ws-log-nokind")
		if sess.Run == nil || sess.Run.Status != "interrupted" || len(sess.Run.Events) != 0 {
			t.Fatalf("缺 kind 的日志行不得作为事件恢复：%+v", sess.Run)
		}
		if !strings.Contains(p.Notice, "缺少 kind") {
			t.Fatalf("缺 kind 行应记录可读 Notice：%q", p.Notice)
		}
		if prober.calls.Load() != 0 {
			t.Fatalf("恢复不得调用探测：calls=%d", prober.calls.Load())
		}
	})
}

// TestRunArchiveSeqPreventsStaleOverwrite 覆盖并发/乱序写：较旧快照先进入写入并在 hook 内阻塞，
// 较新快照同时排队；旧快照落盘后较新快照必须随后覆盖，最终磁盘为最新状态；之后再写旧快照被 Seq 判定跳过。
func TestRunArchiveSeqPreventsStaleOverwrite(t *testing.T) {
	globalDir := t.TempDir()
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
	sid := newTestSession(t, eng, "analyst")
	runID := "run-seq-order"
	seedLocalRun(t, eng, sid, &RunProjection{
		RunID: runID, Status: "running", Model: "跟随 CLI 默认",
		Driver: "dsh-native", DriverID: "dsh-native", Caps: agent.Caps{Sandbox: true},
	}, nil)
	eng.mu.Lock()
	snapRunning, ok1 := eng.snapshotRunLocked(eng.sessions[sid], runID)
	sA := eng.sessions[sid]
	sA.proj.Run.Status = "completed"
	sA.proj.Run.Final = "最终完成输出"
	sA.proj.Run.ExitCode = 0
	sA.proj.Run.HasExitCode = true
	sA.proj.Run.ProcessTreeReaped = true
	sA.proj.Run.OutputsClosed = true
	sA.proj.Run.ToolsStopped = true
	sA.proj.Run.EffectsStopped = true
	eng.writeSessionToListLocked(sA)
	snapFinal, ok2 := eng.snapshotRunLocked(sA, runID)
	eng.mu.Unlock()
	if !ok1 || !ok2 || snapFinal.Seq <= snapRunning.Seq {
		t.Fatalf("前置快照 seq 不正确：running=%d final=%d", snapRunning.Seq, snapFinal.Seq)
	}

	var calls atomic.Int32
	oldEntered := make(chan struct{})
	releaseOld := make(chan struct{})
	eng.writeRunArchiveFile = func(path string, data []byte) error {
		if calls.Add(1) == 1 {
			close(oldEntered)
			<-releaseOld
		}
		return writeFileAtomic(filepath.Dir(path), ".run-*.tmp", path, data, 0o600)
	}
	errOldCh := make(chan error, 1)
	go func() { errOldCh <- eng.writeRunArchiveSnapshot(snapRunning) }()
	select {
	case <-oldEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("等待旧快照进入写入 hook 超时")
	}
	errNewCh := make(chan error, 1)
	go func() { errNewCh <- eng.writeRunArchiveSnapshot(snapFinal) }()
	// 给较新快照 goroutine 时间排到 archiveMu 上（若未排到，释放后仍会按 Seq 正确收敛）。
	time.Sleep(40 * time.Millisecond)
	close(releaseOld)
	if err := <-errOldCh; err != nil {
		t.Fatalf("旧快照写入（随后被覆盖）不应报错：%v", err)
	}
	if err := <-errNewCh; err != nil {
		t.Fatalf("较新快照写入应成功：%v", err)
	}
	disk := readFixtureArchive(t, globalDir, runID)
	if disk.Run.Status != "completed" || disk.Run.Final != "最终完成输出" || disk.Seq != snapFinal.Seq {
		t.Fatalf("最终磁盘必须是较新快照（Seq 收敛）：seq=%d status=%q final=%q", disk.Seq, disk.Run.Status, disk.Run.Final)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("旧快照+新快照各写一次，调用数应为 2：%d", n)
	}
	// 再次写旧快照：Seq 较小，必须跳过且不调用写入、不覆盖终态。
	if err := eng.writeRunArchiveSnapshot(snapRunning); err != nil {
		t.Fatalf("旧快照重放应静默跳过：%v", err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("Seq 过期的旧快照不应再次调用底层写入：%d", n)
	}
	disk2 := readFixtureArchive(t, globalDir, runID)
	if disk2.Seq != snapFinal.Seq || disk2.Run.Status != "completed" || disk2.Run.Final != "最终完成输出" {
		t.Fatalf("旧快照不得覆盖较新终态：%+v", disk2)
	}
	assertNoArchiveTempFiles(t, globalDir, runID)
}

// TestRunArchiveACPCancelGoroutinePersists 覆盖 ACP 取消协程回写落盘：
// 取消请求的 cancelling 快照先落盘；从未启动进程的 ACP Driver.Cancel 立即返回未证实 facts，
// 协程随后必须把更新（更高 Seq、仍为 cancelling、不伪报停止）落盘，且不覆盖取消请求证据。
func TestRunArchiveACPCancelGoroutinePersists(t *testing.T) {
	globalDir := t.TempDir()
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
	sid := newTestSession(t, eng, "analyst")
	runID := "run-acp-cancel-facts"
	var cancelCalls atomic.Int32
	seedLocalRun(t, eng, sid, &RunProjection{
		RunID: runID, Status: "running", Model: "跟随 CLI 默认",
		Driver: "acp-codex", DriverID: "acp-codex", Caps: agent.Caps{Sandbox: true, Resume: true},
	}, func() { cancelCalls.Add(1) })
	eng.mu.Lock()
	eng.sessions[sid].acp = acp.NewDriver(acp.Config{})
	snap0, ok := eng.snapshotRunLocked(eng.sessions[sid], runID)
	eng.mu.Unlock()
	if !ok {
		t.Fatal("无法生成初始快照")
	}
	if err := eng.persistRunSnapshot(snap0); err != nil {
		t.Fatalf("写入初始快照: %v", err)
	}
	a0 := readFixtureArchive(t, globalDir, runID)

	if err := eng.Submit(Command{Kind: "cancel", SessionID: sid, Fields: map[string]string{"runId": runID}}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if cancelCalls.Load() != 1 {
		t.Fatalf("取消应调用一次 cancel 函数：%d", cancelCalls.Load())
	}
	// 初始 seq0；取消快照 seq0+1；ACP 取消协程回写 seq >= seq0+2。
	deadline := time.Now().Add(10 * time.Second)
	var a1 fixtureArchive
	for {
		got, rerr := tryReadFixtureArchive(globalDir, runID)
		if rerr == nil && got.Seq >= a0.Seq+2 {
			a1 = got
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 ACP 取消协程回写落盘超时：a0.Seq=%d current.Seq=%d err=%v", a0.Seq, got.Seq, rerr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if a1.Run.Status != "cancelling" || a1.Run.StopEvidence != "cancel-request-sent" {
		t.Fatalf("ACP 取消协程回写后状态应为 cancelling + 取消请求证据：%+v", a1.Run)
	}
	if a1.Run.ProcessTreeReaped || a1.Run.OutputsClosed || a1.Run.ToolsStopped || a1.Run.EffectsStopped || a1.Run.Stopped {
		t.Fatalf("从未启动进程的 ACP 取消不得伪报任何停止/回收事实：%+v", a1.Run)
	}
	assertNoArchiveTempFiles(t, globalDir, runID)
}

// TestArchiveNoticesBoundedAndTransientFailuresCleared 覆盖 Minor：
// Notice 逐条列表与总长度有上限并给出省略计数；事件日志瞬时追加失败后同 run 成功追加清除该告警并还原此前 Notice；
// 归档瞬时失败后同 run 后续成功落盘清除该告警并还原此前 Notice；prompt 写失败清理本次新建的空 run 目录。
func TestRunArchiveNoticesBoundedAndTransientFailuresCleared(t *testing.T) {
	t.Run("notices bounded with omitted summary", func(t *testing.T) {
		repo := t.TempDir()
		globalDir := t.TempDir()
		base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
		valid := newFixtureArchive("run-valid-notice", "ws-valid-notice", repo, "analyst", base, base.Add(time.Second), "有效归档")
		writeFixtureArchive(t, globalDir, valid)
		writeFixturePrompt(t, globalDir, valid.RunID, "有效提问")
		const badCount = 12
		for i := 0; i < badCount; i++ {
			dir := filepath.Join(globalDir, "runs", fmt.Sprintf("run-bad-%02d", i))
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("创建损坏归档目录: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "run.json"), []byte("{bad-json"), 0o600); err != nil {
				t.Fatalf("写入损坏 run.json: %v", err)
			}
		}
		prober := &countingProber{}
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}, Prober: prober})
		p := eng.Projection()
		if p.ActiveSessionID != "ws-valid-notice" {
			t.Fatalf("海量损坏归档中有效归档仍应恢复：%q", p.ActiveSessionID)
		}
		if !strings.Contains(p.Notice, "另有 4 条归档告警未列出") {
			t.Fatalf("12 条告警中应只逐条列出 8 条并汇总其余 4 条：%q", p.Notice)
		}
		if got := len([]rune(p.Notice)); got > maxNoticeRunes+len("…（告警过长已截断）") {
			t.Fatalf("Notice 总长度应有上限：%d 字符", got)
		}
		// 直接验证总长度上限：超长单条告警被截断并带标记。
		huge := joinNotices([]string{strings.Repeat("很长的告警内容", 1000)})
		if got := len([]rune(huge)); got > maxNoticeRunes+len("…（告警过长已截断）") || !strings.HasSuffix(huge, "告警过长已截断）") {
			t.Fatalf("超长 Notice 应截断并标记：len=%d tail=%q", got, huge[max(0, len(huge)-30):])
		}
		if prober.calls.Load() != 0 {
			t.Fatalf("恢复告警不得触发探测：calls=%d", prober.calls.Load())
		}
	})

	t.Run("event log transient failure clears on later success", func(t *testing.T) {
		globalDir := t.TempDir()
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
		t.Cleanup(func() { eng.closeAllEventLogs() })
		sid := newTestSession(t, eng, "analyst")
		runID := "run-eventlog-transient"
		seedLocalRun(t, eng, sid, &RunProjection{
			RunID: runID, Status: "running", Model: "跟随 CLI 默认",
			Driver: "dsh-native", DriverID: "dsh-native", Caps: agent.Caps{Sandbox: true},
		}, nil)
		eng.mu.Lock()
		snap, ok := eng.snapshotRunLocked(eng.sessions[sid], runID)
		eng.proj.Notice = "先前提示：角色模板已恢复"
		eng.mu.Unlock()
		if !ok {
			t.Fatal("无法生成初始快照")
		}
		if err := eng.persistRunSnapshot(snap); err != nil {
			t.Fatalf("写入初始快照: %v", err)
		}
		// 把 events.jsonl 做成目录，强制首次追加失败。
		if err := os.MkdirAll(eventsLogPath(globalDir, runID), 0o700); err != nil {
			t.Fatalf("创建 events.jsonl 占位目录: %v", err)
		}
		eng.appendEvent(sid, runID, agent.Event{Kind: agent.EventText, Seq: 1, Text: "日志失败但仍在内存的事件"})
		eng.mu.Lock()
		notice := eng.proj.Notice
		eng.mu.Unlock()
		if !strings.Contains(notice, "事件日志追加失败") || !strings.Contains(notice, runID) {
			t.Fatalf("事件日志追加失败必须写入可读 Notice：%q", notice)
		}
		pMid := eng.Projection()
		sessMid, _ := findSessionProjection(pMid, sid)
		if len(sessMid.Run.Events) != 1 || sessMid.Run.Final != "日志失败但仍在内存的事件" {
			t.Fatalf("日志失败不得丢掉已接受的内存事件：%+v", sessMid.Run)
		}
		// 恢复可写后同 run 再次追加：成功应清除对应瞬时告警并还原此前 Notice。
		if err := os.RemoveAll(eventsLogPath(globalDir, runID)); err != nil {
			t.Fatalf("移除 events.jsonl 占位目录: %v", err)
		}
		eng.appendEvent(sid, runID, agent.Event{Kind: agent.EventText, Seq: 2, Text: "第二次追加成功"})
		eng.mu.Lock()
		notice = eng.proj.Notice
		eng.mu.Unlock()
		if notice != "先前提示：角色模板已恢复" {
			t.Fatalf("同 run 后续日志追加成功后应清除对应告警并还原先前 Notice：%q", notice)
		}
		logEvents := readFixtureEvents(t, globalDir, runID)
		if len(logEvents) != 1 || logEvents[0].Seq != 2 || logEvents[0].Text != "第二次追加成功" {
			t.Fatalf("恢复后可写时应只追加成功的事件：%+v", logEvents)
		}
		pAfter := eng.Projection()
		sessAfter, _ := findSessionProjection(pAfter, sid)
		if len(sessAfter.Run.Events) != 2 || sessAfter.Run.Final != "日志失败但仍在内存的事件第二次追加成功" {
			t.Fatalf("内存事件应完整保留两条：%+v", sessAfter.Run)
		}
	})

	t.Run("archive transient failure clears on later success", func(t *testing.T) {
		globalDir := t.TempDir()
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
		sid := newTestSession(t, eng, "analyst")
		runID := "run-archive-transient"
		var cancelCalls atomic.Int32
		seedLocalRun(t, eng, sid, &RunProjection{
			RunID: runID, Status: "running", Model: "跟随 CLI 默认",
			Driver: "dsh-native", DriverID: "dsh-native", Caps: agent.Caps{Sandbox: true},
		}, func() { cancelCalls.Add(1) })
		eng.mu.Lock()
		snap0, ok := eng.snapshotRunLocked(eng.sessions[sid], runID)
		eng.mu.Unlock()
		if !ok {
			t.Fatal("无法生成初始快照")
		}
		if err := eng.persistRunSnapshot(snap0); err != nil {
			t.Fatalf("写入初始快照: %v", err)
		}
		eng.mu.Lock()
		eng.proj.Notice = "先前提示：归档恢复完成"
		eng.mu.Unlock()
		sentinel := errors.New("注入一次归档写入失败")
		var calls atomic.Int32
		eng.writeRunArchiveFile = func(path string, data []byte) error {
			if calls.Add(1) == 1 {
				return sentinel
			}
			return writeFileAtomic(filepath.Dir(path), ".run-*.tmp", path, data, 0o600)
		}
		if err := eng.Submit(Command{Kind: "cancel", SessionID: sid, Fields: map[string]string{"runId": runID}}); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		if cancelCalls.Load() != 1 {
			t.Fatalf("取消请求应已发送：%d", cancelCalls.Load())
		}
		eng.mu.Lock()
		notice := eng.proj.Notice
		eng.mu.Unlock()
		if !strings.Contains(notice, "归档写入失败") || !strings.Contains(notice, runID) || !strings.Contains(notice, sentinel.Error()) {
			t.Fatalf("取消时归档瞬时失败应写入 Notice：%q", notice)
		}
		// 模拟该 run 后续成功落盘（如真实流程中的终态快照）：同 run 成功应清除归档失败告警并还原此前 Notice。
		eng.mu.Lock()
		sA := eng.sessions[sid]
		sA.proj.Run.Status = "cancelled"
		sA.proj.Run.Final = "取消前已输出"
		eng.writeSessionToListLocked(sA)
		snapFinal, ok := eng.snapshotRunLocked(sA, runID)
		eng.mu.Unlock()
		if !ok {
			t.Fatal("无法生成后续成功快照")
		}
		if err := eng.persistRunSnapshot(snapFinal); err != nil {
			t.Fatalf("后续归档写入应成功：%v", err)
		}
		eng.mu.Lock()
		notice = eng.proj.Notice
		eng.mu.Unlock()
		if notice != "先前提示：归档恢复完成" {
			t.Fatalf("同 run 后续归档成功后应清除告警并还原先前 Notice：%q", notice)
		}
		disk := readFixtureArchive(t, globalDir, runID)
		if disk.Run.Status != "cancelled" || disk.Run.Final != "取消前已输出" || disk.Seq != snapFinal.Seq {
			t.Fatalf("后续成功快照应已落盘：%+v", disk.Run)
		}
	})

	t.Run("overlapping archive and event-log notices keep remaining then restore base", func(t *testing.T) {
		globalDir := t.TempDir()
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
		t.Cleanup(func() { eng.closeAllEventLogs() })
		sid := newTestSession(t, eng, "analyst")
		runID := "run-overlap-notices"
		var cancelCalls atomic.Int32
		seedLocalRun(t, eng, sid, &RunProjection{
			RunID: runID, Status: "running", Model: "跟随 CLI 默认",
			Driver: "dsh-native", DriverID: "dsh-native", Caps: agent.Caps{Sandbox: true},
		}, func() { cancelCalls.Add(1) })
		eng.mu.Lock()
		snap0, ok := eng.snapshotRunLocked(eng.sessions[sid], runID)
		eng.mu.Unlock()
		if !ok {
			t.Fatal("无法生成初始快照")
		}
		if err := eng.persistRunSnapshot(snap0); err != nil {
			t.Fatalf("写入初始快照: %v", err)
		}
		eng.mu.Lock()
		eng.proj.Notice = "底层提示：上次恢复已完成"
		eng.mu.Unlock()
		// 让 events.jsonl 暂时不可写（目录占位），并让取消时的归档写入失败：先产生归档告警。
		if err := os.MkdirAll(eventsLogPath(globalDir, runID), 0o700); err != nil {
			t.Fatalf("创建 events.jsonl 占位目录: %v", err)
		}
		sentinel := errors.New("注入重叠场景归档失败")
		eng.writeRunArchiveFile = func(path string, data []byte) error { return sentinel }
		if err := eng.Submit(Command{Kind: "cancel", SessionID: sid, Fields: map[string]string{"runId": runID}}); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		if cancelCalls.Load() != 1 {
			t.Fatalf("取消请求应已发送：%d", cancelCalls.Load())
		}
		eng.mu.Lock()
		notice := eng.proj.Notice
		eng.mu.Unlock()
		if !strings.Contains(notice, "归档写入失败") || !strings.Contains(notice, runID) {
			t.Fatalf("应先显示归档失败告警：%q", notice)
		}
		// 再制造事件日志追加失败：两类瞬时告警并存时显示事件日志告警，同时保留归档告警。
		eng.appendEvent(sid, runID, agent.Event{Kind: agent.EventText, Seq: 1, Text: "事件日志也瞬时失败"})
		eng.mu.Lock()
		notice = eng.proj.Notice
		eng.mu.Unlock()
		if !strings.Contains(notice, "事件日志追加失败") || !strings.Contains(notice, runID) {
			t.Fatalf("并存时应显示事件日志告警：%q", notice)
		}
		// 事件日志恢复可写并追加成功：清除事件日志告警，归档告警仍应保留。
		if err := os.RemoveAll(eventsLogPath(globalDir, runID)); err != nil {
			t.Fatalf("移除 events.jsonl 占位目录: %v", err)
		}
		eng.appendEvent(sid, runID, agent.Event{Kind: agent.EventText, Seq: 2, Text: "事件日志恢复成功"})
		eng.mu.Lock()
		notice = eng.proj.Notice
		eng.mu.Unlock()
		if !strings.Contains(notice, "归档写入失败") || !strings.Contains(notice, runID) || strings.Contains(notice, "事件日志") {
			t.Fatalf("清除事件日志告警后应保留仍未清除的归档告警：%q", notice)
		}
		// 该 run 终态归档成功落盘：清除归档告警，全部告警清除后还原底层提示。
		eng.writeRunArchiveFile = nil
		eng.mu.Lock()
		sA := eng.sessions[sid]
		sA.proj.Run.Status = "cancelled"
		sA.proj.Run.Final = "事件日志也瞬时失败事件日志恢复成功"
		eng.writeSessionToListLocked(sA)
		snapFinal, ok := eng.snapshotRunLocked(sA, runID)
		eng.mu.Unlock()
		if !ok {
			t.Fatal("无法生成终态快照")
		}
		if err := eng.persistRunSnapshot(snapFinal); err != nil {
			t.Fatalf("终态归档应写入成功：%v", err)
		}
		eng.mu.Lock()
		notice = eng.proj.Notice
		eng.mu.Unlock()
		if notice != "底层提示：上次恢复已完成" {
			t.Fatalf("全部跟踪告警清除后应还原底层提示：%q", notice)
		}
	})

	t.Run("prompt failure cleans newly created run directory", func(t *testing.T) {
		globalDir := t.TempDir()
		sentinel := errors.New("注入 prompt 归档失败")
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: globalDir, ScopeGate: &recordingScopeGate{}})
		injectMissingDSH(eng, t.TempDir())
		sid := newTestSession(t, eng, "analyst")
		createdDir := ""
		eng.writeRunPromptFile = func(path string, data []byte) error {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatalf("模拟创建 prompt 目录失败: %v", err)
			}
			createdDir = filepath.Dir(path)
			return sentinel
		}
		c := NewM3Controller(eng)
		err := c.SubmitInput("prompt 归档失败应清理空 run 目录")
		if err == nil || !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "持久化 prompt 原文失败") {
			t.Fatalf("prompt 写失败应返回包装错误：%v", err)
		}
		if createdDir == "" {
			t.Fatal("测试前置未触发 prompt 写入/目录创建")
		}
		if _, err := os.Stat(createdDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("prompt 写失败后本次新建的 run 目录应被清理：dir=%q statErr=%v", createdDir, err)
		}
		if got := archiveDirNames(t, globalDir); len(got) != 0 {
			t.Fatalf("prompt 写失败后 runs 下不得残留空 run 目录：%v", got)
		}
		sess, _ := findSessionProjection(eng.Projection(), sid)
		if sess.Frozen || sess.Run != nil {
			t.Fatalf("prompt 写失败不得冻结会话或创建 run：%+v", sess)
		}
		if notice := c.View().Notice; !strings.Contains(notice, "持久化 prompt") {
			t.Fatalf("M3 视图应向用户显示 prompt 归档失败：%q", notice)
		}
	})
}
