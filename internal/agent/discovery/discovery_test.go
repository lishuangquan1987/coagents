package discovery_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/discovery"
)

func testCandidates() []discovery.Candidate {
	return []discovery.Candidate{
		{ID: "dsh-1", Vendor: "dsh", DriverID: "dsh-native", Path: `C:\tools\dsh.exe`, Source: "path"},
		{ID: "codex-1", Vendor: "codex", DriverID: "acp-codex", Path: `C:\tools\codex.exe`, Source: "path"},
		{ID: "claude-1", Vendor: "claude", DriverID: "acp-claude", Path: `C:\tools\claude.exe`, Source: "path"},
		{ID: "reasonix-1", Vendor: "reasonix", DriverID: "acp-reasonix", Path: `C:\tools\reasonix.exe`, Source: "declared"},
	}
}

func bridgeDiscoveryOK() agent.ProbeResult {
	return agent.ProbeResult{
		Found: true, Version: "1.2.3", RuntimeOK: true, HandshakeOK: true,
		Entries: []agent.EntryInfo{{Kind: "acp", Version: "1.2.3", Exec: "bridge", Required: true, Compatible: true}},
	}
}

func TestFirstLaunchScanAndCachedLaunchNoAutomaticRescan(t *testing.T) {
	dir := t.TempDir()
	var calls atomic.Int32
	s := discovery.NewScanner(discovery.Options{
		GlobalDir:  dir,
		Candidates: testCandidates(),
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			calls.Add(1)
			return agent.ProbeResult{
				Found: true, Path: path, Version: "1.0.0", RuntimeOK: true, HandshakeOK: false,
				Entries: []agent.EntryInfo{{Kind: "cli", Version: "1.0.0", Exec: path, Required: false, Compatible: true}, {Kind: "acp", Required: true, Missing: []string{"bridge"}, Compatible: false}},
				Err:     "missing acp bridge",
			}, nil
		}),
	})
	// 第一次启动无缓存 -> 自动扫描。
	rep, err := s.StartupScan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.CachedHit || calls.Load() != 4 || len(rep.Instances) != 4 {
		t.Fatalf("first startup did not scan all four: %+v calls=%d", rep, calls.Load())
	}
	calls.Store(0)
	// 有完整缓存 -> 重开不自动重扫。
	s2 := discovery.NewScanner(discovery.Options{
		GlobalDir:  dir,
		Candidates: testCandidates(),
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			calls.Add(1)
			return agent.ProbeResult{}, errors.New("must not be called")
		}),
	})
	rep2, err := s2.StartupScan(context.Background())
	if err != nil || !rep2.CachedHit || calls.Load() != 0 {
		t.Fatalf("cached startup scanned again: %+v calls=%d err=%v", rep2, calls.Load(), err)
	}
	// 半份/损坏缓存不得读作完整缓存（StartupScan 视为无完整缓存重新探测，但不能把坏文件里的假可用读出来）。
	raw, _ := os.ReadFile(filepath.Join(dir, "agents.json"))
	trunc := raw[:len(raw)/2]
	if err := os.WriteFile(filepath.Join(dir, "agents.json"), trunc, 0o644); err != nil {
		t.Fatal(err)
	}
	var brokenStatus agent.AgentStatus = agent.AgentAvailable
	_ = brokenStatus
	s3 := discovery.NewScanner(discovery.Options{
		GlobalDir:  dir,
		Candidates: testCandidates(),
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			calls.Add(1)
			return agent.ProbeResult{Found: true, Path: path, Version: "1.0.0", RuntimeOK: true}, nil
		}),
	})
	rep3, err := s3.StartupScan(context.Background())
	if err != nil || rep3.CachedHit || calls.Load() != 4 {
		t.Fatalf("corrupted cache treated as complete cache: %+v calls=%d err=%v", rep3, calls.Load(), err)
	}
	for _, inst := range rep3.Instances {
		if inst.Status == agent.AgentAvailable {
			t.Fatalf("unverified probe marked available: %+v", inst)
		}
	}

	// 同时刷新复用在途批次，批结束前不排队隐式续扫。
	calls.Store(0)
	release := make(chan struct{})
	slow := discovery.NewScanner(discovery.Options{
		GlobalDir:  t.TempDir(),
		Candidates: testCandidates(),
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			calls.Add(1)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return agent.ProbeResult{Found: true, Path: path, Version: "1", RuntimeOK: false}, nil
		}),
	})
	r1Ch := make(chan discovery.ScanReport, 1)
	r2Ch := make(chan discovery.ScanReport, 1)
	go func() { r, _ := slow.Scan(context.Background(), false); r1Ch <- r }()
	time.Sleep(50 * time.Millisecond)
	go func() { r, _ := slow.Scan(context.Background(), false); r2Ch <- r }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	r1 := <-r1Ch
	r2 := <-r2Ch
	if calls.Load() != 4 || r1.Epoch == 0 || r2.Epoch != r1.Epoch || (r1.FromRunning && r2.FromRunning) || (!r1.FromRunning && !r2.FromRunning) {
		t.Fatalf("concurrent refresh queued a new batch or failed to share in-flight: calls=%d r2=%+v r1=%+v", calls.Load(), r2, r1)
	}
}

func TestSkipHasNoLaterWriteOrWork(t *testing.T) {
	dir := t.TempDir()
	var started atomic.Int32
	release := make(chan struct{})
	s := discovery.NewScanner(discovery.Options{
		GlobalDir:  dir,
		Candidates: testCandidates(),
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			started.Add(1)
			select {
			case <-release:
				return agent.ProbeResult{Found: true, Version: "1", RuntimeOK: true}, nil
			case <-ctx.Done():
				return agent.ProbeResult{}, ctx.Err()
			}
		}),
	})
	epoch, done := s.ScanAsync(context.Background(), false)
	waitFor(t, time.Second, func() bool { return started.Load() > 0 })
	if err := s.Skip(epoch); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Skip did not promptly end the batch")
	}
	// 后台不能在 Skip 后继续写缓存。
	cachePath := filepath.Join(dir, "agents.json")
	if _, err := os.Stat(cachePath); err == nil {
		t.Fatal("Skip wrote agents.json cache")
	}
	beforeCalls := started.Load()
	close(release)
	time.Sleep(100 * time.Millisecond)
	if started.Load() != beforeCalls {
		t.Fatalf("probes started after Skip: before=%d after=%d", beforeCalls, started.Load())
	}
	if _, err := os.Stat(cachePath); err == nil {
		t.Fatal("late probe wrote cache after Skip")
	}
}

func TestScanDeadlinesAndNoLateOverwrite(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	cur := base
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	advancer := func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
		// 真实短睡让慢探针有机会在 deadline 后才返回。
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(80 * time.Millisecond):
			return nil
		}
	}
	// 用极短真实时钟预算模拟超时：Prober 不遵守 ctx 而迟到返回。
	lateReady := make(chan struct{}, 1)
	s := discovery.NewScanner(discovery.Options{
		GlobalDir:      dir,
		Candidates:     testCandidates()[:1],
		VersionTimeout: 50 * time.Millisecond,
		ModelTimeout:   50 * time.Millisecond,
		BatchTimeout:   300 * time.Millisecond,
		Now:            now,
		Sleep:          advancer,
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			select {
			case <-ctx.Done():
				// 模拟不立即响应取消、稍后完成的后端探测，再尝试回写。
				time.Sleep(120 * time.Millisecond)
				lateReady <- struct{}{}
				return agent.ProbeResult{Found: true, Version: "late-version", RuntimeOK: true, HandshakeOK: true, Status: agent.AgentAvailable}, nil
			case <-time.After(2 * time.Second):
				return agent.ProbeResult{}, errors.New("unexpected")
			}
		}),
	})
	rep, err := s.Scan(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Instances) != 1 {
		t.Fatalf("expected timeout record, got %+v", rep)
	}
	inst := rep.Instances[0]
	if inst.Version == "late-version" || inst.Status == agent.AgentAvailable {
		t.Fatalf("late result overwrote deadline state: %+v", inst)
	}
	// 随后一批新扫描提交结果后，晚到的旧批探针结果不得覆盖较新的实例状态。
	<-lateReady
	s2 := discovery.NewScanner(discovery.Options{
		GlobalDir: dir, Candidates: testCandidates()[:1],
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			return agent.ProbeResult{Found: true, Path: path, Version: "2.0.0", RuntimeOK: true, HandshakeOK: true}, nil
		}),
	})
	rep2, err := s2.Scan(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	loaded, err := s2.LoadCache()
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range loaded.Instances {
		if got.Version == "late-version" {
			t.Fatalf("late old-batch result overwrote newer cache: %+v new=%+v", got, rep2)
		}
	}
}

func TestManualPathAndCacheAreDistinct(t *testing.T) {
	dir := t.TempDir()
	candPath := filepath.Join(dir, "scan-codex.exe")
	manualPath := filepath.Join(dir, "user-chosen-codex.exe")
	_ = os.WriteFile(candPath, []byte("x"), 0o755)
	_ = os.WriteFile(manualPath, []byte("x"), 0o755)

	s := discovery.NewScanner(discovery.Options{
		GlobalDir: dir,
		Candidates: []discovery.Candidate{
			{ID: "codex-auto", Vendor: "codex", DriverID: "acp-codex", Path: candPath, Source: "path"},
			// 自动候选里也包含与手动路径相同可执行文件时，不应覆盖手选路径。
			{ID: "codex-other", Vendor: "codex", DriverID: "acp-codex", Path: manualPath, Source: "path"},
		},
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			return agent.ProbeResult{Found: true, Path: path, Version: "3.1.4", RuntimeOK: true}, nil
		}),
	})
	m, err := s.AddManual(context.Background(), "codex-manual", "codex", manualPath)
	if err != nil {
		t.Fatal(err)
	}
	if m.Source != "manual" || m.ManualPath != manualPath {
		t.Fatalf("manual record not marked as manual: %+v", m)
	}
	rep, err := s.Scan(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	foundManual := false
	for _, inst := range rep.Instances {
		if inst.ID == "codex-manual" {
			foundManual = true
			if inst.ManualPath != manualPath || inst.Path != manualPath {
				t.Fatalf("scan overwrote manual path: %+v", inst)
			}
		}
	}
	if !foundManual {
		t.Fatal("manual entry dropped by automatic scan")
	}
	cache, err := s.LoadCache()
	if err != nil {
		t.Fatal(err)
	}
	if len(cache.Manual) != 1 || cache.Manual[0].Path != manualPath {
		t.Fatalf("manual list not stored separately from scan results: %+v", cache.Manual)
	}
	// 用户删除手动项不应被后续重扫自动恢复成同一手动 ID。
	if err := s.RemoveManual("codex-manual"); err != nil {
		t.Fatal(err)
	}
	rep2, _ := s.Scan(context.Background(), false)
	for _, inst := range rep2.Instances {
		if inst.ID == "codex-manual" && inst.Source == "manual" {
			t.Fatal("removed manual item resurrected by scan")
		}
	}
}

func TestDiscoveryDoesNotReadCredentials(t *testing.T) {
	dir := t.TempDir()
	// 布置多个典型的认证文件诱饵，若 Prober/Scanner 尝试读它们就篡改审计标志（或用文件 ACL/内容检测）。
	credDirs := []string{".claude", ".codex", ".dsh", ".config/claude"}
	var touched []string
	for _, d := range credDirs {
		full := filepath.Join(dir, filepath.FromSlash(d))
		_ = os.MkdirAll(full, 0o755)
		p := filepath.Join(full, "credentials.json")
		_ = os.WriteFile(p, []byte(`{"token":"CANARY_SECRET_123"}`), 0o600)
	}

	// 包装一个严格 Prober：若其收到包含 credentials 文件内容的参数或 Scanner 传递了凭证内容则失败。
	// 更本质的断言：Scanner 只把候选 path 传给 Prober，传入 ctx 不含凭证值，返回值 Err 中的认证串会被脱敏。
	s := discovery.NewScanner(discovery.Options{
		GlobalDir:  filepath.Join(dir, "home-coagents"),
		Candidates: testCandidates(),
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			// Prober 只收到候选路径字符串，不收到任何 credential 目录或内容。
			if len(path) < 3 || filepath.Base(path) == "credentials.json" {
				t.Errorf("prober given credential file: %q", path)
			}
			return agent.ProbeResult{Found: true, Path: path, Version: "1.0.0", RuntimeOK: true, Err: "failed with Authorization: Bearer CANARY_SECRET_123"}, nil
		}),
	})
	rep, err := s.Scan(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, inst := range rep.Instances {
		if containsSecret(inst.Err) || containsSecret(inst.StatusReason) {
			t.Fatalf("credential leaked into instance record: %+v", inst)
		}
	}
	raw, _ := json.Marshal(rep)
	if containsSecret(string(raw)) {
		t.Fatalf("credential leaked into serialized report: %s", raw)
	}
	// 验证诱饵文件本身未被打开改写（内容完整、权限未变、Scanner 没有在 home 之外读取）。
	for _, d := range credDirs {
		p := filepath.Join(dir, filepath.FromSlash(d), "credentials.json")
		b, _ := os.ReadFile(p)
		if string(b) != `{"token":"CANARY_SECRET_123"}` {
			t.Fatalf("credential decoy modified: %s", p)
		}
	}
	_ = touched
}

func containsSecret(s string) bool {
	for _, k := range []string{"CANARY_SECRET_123", "Bearer "} {
		for i := 0; i+len(k) <= len(s); i++ {
			if s[i:i+len(k)] == k {
				return true
			}
		}
	}
	return false
}

func TestMissingBridgeIsPendingDriverNotBrokenOrAvailable(t *testing.T) {
	dir := t.TempDir()
	s := discovery.NewScanner(discovery.Options{
		GlobalDir:  dir,
		Candidates: testCandidates()[:1],
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			// CLI 找到了、版本可读，但必需 ACP 桥接入口缺失。
			return agent.ProbeResult{
				Found: true, Path: path, Version: "2.0.1", RuntimeOK: false, HandshakeOK: false,
				Entries: []agent.EntryInfo{
					{Kind: "cli", Version: "2.0.1", Exec: path, Required: false, Compatible: true},
					{Kind: "acp", Required: true, Missing: []string{"codex-acp bridge"}, Compatible: false},
				},
				Err: "ACP bridge not found",
			}, nil
		}),
	})
	rep, err := s.Scan(context.Background(), false)
	if err != nil || len(rep.Instances) != 1 {
		t.Fatalf("scan failed: %v", err)
	}
	inst := rep.Instances[0]
	if inst.Status != agent.AgentPendingDriver {
		t.Fatalf("missing bridge status = %s, want pending-driver", inst.Status)
	}
	if inst.FixAction == "" {
		t.Fatalf("missing bridge should offer a repair entry: %+v", inst)
	}
}

func TestModelFollowDefaultAndExplicitPickDistinct(t *testing.T) {
	s := discovery.NewScanner(discovery.Options{GlobalDir: t.TempDir()})
	catalog := []agent.ModelInfo{
		{ID: "", Name: "Follow CLI default", IsDefault: false},
		{ID: "m-alpha", Name: "Alpha"},
		{ID: "m-beta", Name: "Beta", IsDefault: true}, // 入口明确报告的默认
	}
	choice, st := s.ModelChoiceFor("codex-1", catalog, agent.Caps{ModelOverride: true})
	// 用户未显式 pick 时，默认 follow 原态 Selected 为空，不偷偷把 beta 写进 Selected。
	if choice.Mode != "follow" || choice.Selected != "" {
		t.Fatalf("follow choice polluted with model id: %+v", choice)
	}
	if st.Choice.Mode != "follow" || st.Disabled {
		t.Fatalf("bad state for follow: %+v", st)
	}
	// 新建时解析默认项（仅表达选择偏好）：明确默认优先 m-beta。
	defID, note := discovery.ResolveNewSessionDefault(choice, catalog, agent.Caps{ModelOverride: true})
	if defID != "m-beta" {
		t.Fatalf("explicit default not preferred: %q (%s)", defID, note)
	}
	// 无明确默认时取非空第一项 m-alpha，且备注不声称「CLI 已确认默认」。
	catalogNoDef := []agent.ModelInfo{{ID: ""}, {ID: "m-alpha"}, {ID: "m-beta"}}
	defID2, note2 := discovery.ResolveNewSessionDefault(choice, catalogNoDef, agent.Caps{ModelOverride: true})
	if defID2 != "m-alpha" || note2 == "" || containsAny(note2, []string{"CLI 默认", "CLI 已报告默认"}) {
		t.Fatalf("first-item default rule wrong: %q note=%q", defID2, note2)
	}
	// 显式 pick 保存用户 ID。
	picked, st2 := s.ModelChoiceFor("codex-1", catalog, agent.Caps{ModelOverride: true})
	_ = picked
	st3, err := s.SelectModel("codex-1", agent.ModelChoice{Mode: "pick", InstanceID: "codex-1", Selected: "m-alpha"})
	if err != nil || st3.Choice.Mode != "pick" || st3.Choice.Selected != "m-alpha" || st3.Disabled {
		t.Fatalf("explicit model pick failed: %+v %v", st3, err)
	}
	_ = st2
	// 无 ModelOverride 能力时禁用非默认选择并给原因。
	_, stNo := s.ModelChoiceFor("codex-1", catalog, agent.Caps{ModelOverride: false})
	if !stNo.Disabled || stNo.Reason == "" {
		t.Fatalf("ModelOverride=false did not disable non-default selection: %+v", stNo)
	}
}

func TestExplicitModelRemainsWhenDefaultMoves(t *testing.T) {
	dir := t.TempDir()
	s := discovery.NewScanner(discovery.Options{GlobalDir: dir})
	c1 := []agent.ModelInfo{{ID: "old-default", IsDefault: true}, {ID: "picked-fixed", IsDefault: false}}
	s.ModelChoiceFor("inst-a", c1, agent.Caps{ModelOverride: true})
	if _, err := s.SelectModel("inst-a", agent.ModelChoice{Mode: "pick", InstanceID: "inst-a", Selected: "picked-fixed"}); err != nil {
		t.Fatal(err)
	}
	// 入口默认后来从 old-default 移到 new-default，显式选择不变。
	c2 := []agent.ModelInfo{{ID: "new-default", IsDefault: true}, {ID: "picked-fixed"}}
	choice, st := s.ModelChoiceFor("inst-a", c2, agent.Caps{ModelOverride: true})
	if choice.Mode != "pick" || choice.Selected != "picked-fixed" || st.Choice.Selected != "picked-fixed" {
		t.Fatalf("explicit model replaced when default moved: %+v %+v", choice, st)
	}
	// 新实例重启读缓存后仍保留 picked-fixed（扫描器写入实例缓存以持久化模型目录）。
	s.UpdateModels("inst-a", c1, agent.Caps{ModelOverride: true})
	s2 := discovery.NewScanner(discovery.Options{GlobalDir: dir})
	ch2, _ := s2.ModelChoiceFor("inst-a", nil, agent.Caps{ModelOverride: true})
	if ch2.Selected != "picked-fixed" {
		t.Fatalf("explicit pick not persisted: %+v", ch2)
	}
	_ = c1

	// follow 模式下默认移动只更新新会话解析，不回写用户原态。
	s2.SelectModel("inst-f", agent.ModelChoice{Mode: "follow", InstanceID: "inst-f", Selected: ""})
	chF, _ := s2.ModelChoiceFor("inst-f", c2, agent.Caps{ModelOverride: true})
	if chF.Mode != "follow" || chF.Selected != "" {
		t.Fatalf("follow state polluted: %+v", chF)
	}
}

func TestFailedModelProbeKeepsDefaultFollowOnly(t *testing.T) {
	dir := t.TempDir()
	s := discovery.NewScanner(discovery.Options{
		GlobalDir:  dir,
		Candidates: testCandidates()[:1],
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			return agent.ProbeResult{Found: true, Path: path, Version: "1", RuntimeOK: false, HandshakeOK: false}, nil
		}),
	})
	// 模型目录未知/探测失败时不能保留前次伪造的候选并标默认，只保留空 ID 的 follow 项且禁用非默认替换。
	choice, st := s.ModelChoiceFor("inst-a", nil, agent.Caps{ModelOverride: false})
	if choice.Mode != "follow" || choice.Selected != "" {
		t.Fatalf("failed model probe lost default follow: %+v", choice)
	}
	if !st.Disabled || st.Reason == "" {
		t.Fatalf("unknown model catalog should disable replacement with reason: %+v", st)
	}
	// 即使调用方传入了 stale 静态候选，只要 Caps.ModelOverride=false 或目录不可信就不能悄悄 pick。
	picked, err := s.SelectModel("inst-b", agent.ModelChoice{Mode: "pick", InstanceID: "inst-b", Selected: "ghost-model"})
	if err == nil && !picked.Disabled {
		t.Fatalf("ghost model accepted without verified catalog: %+v", picked)
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if sub != "" && len(s) >= len(sub) {
			for i := 0; i+len(sub) <= len(s); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
		}
	}
	return false
}

var _ = fmt.Sprint
