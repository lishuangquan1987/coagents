package discovery_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/discovery"
)

// TestDiscoveryAuditCriticalRegressions 覆盖独立审核指出的五类回归问题。
func TestDiscoveryAuditCriticalRegressions(t *testing.T) {
	t.Run("restart epoch continues and writes cache", func(t *testing.T) {
		dir := t.TempDir()
		probeVer := "1.0.0"
		mk := func() *discovery.Scanner {
			return discovery.NewScanner(discovery.Options{
				GlobalDir: dir,
				Candidates: []discovery.Candidate{
					{ID: "c1", Vendor: "codex", DriverID: "acp-codex", Path: `C:\bin\codex.exe`, Source: "path"},
				},
				Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
					return agent.ProbeResult{Found: true, Path: path, Version: probeVer, RuntimeOK: false}, nil
				}),
			})
		}
		s1 := mk()
		for i := 0; i < 3; i++ {
			if _, err := s1.Scan(context.Background(), false); err != nil {
				t.Fatal(err)
			}
		}
		probeVer = "2.0.0"
		s2 := mk()
		rep, err := s2.Scan(context.Background(), false)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Epoch <= 3 {
			t.Fatalf("epoch regressed after restart: %d", rep.Epoch)
		}
		cf, err := s2.LoadCache()
		if err != nil || len(cf.Instances) != 1 || cf.Instances[0].Version != "2.0.0" {
			t.Fatalf("new scan after restart did not commit cache: %+v err=%v", cf, err)
		}
	})

	t.Run("select model before first scan never forges complete cache", func(t *testing.T) {
		dir := t.TempDir()
		var calls atomic.Int32
		probe := discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			calls.Add(1)
			return agent.ProbeResult{Found: true, Path: path, Version: "1", RuntimeOK: false}, nil
		})
		s := discovery.NewScanner(discovery.Options{
			GlobalDir:  dir,
			Candidates: []discovery.Candidate{{ID: "d1", Vendor: "dsh", DriverID: "dsh-native", Path: `C:\bin\dsh.exe`}},
			Prober:     probe,
		})
		s.ModelChoiceFor("d1", []agent.ModelInfo{{ID: "m1"}}, agent.Caps{ModelOverride: true})
		if _, err := s.SelectModel("d1", agent.ModelChoice{Mode: "pick", InstanceID: "d1", Selected: "m1"}); err != nil {
			t.Fatal(err)
		}
		// 无缓存前调用 SelectModel 后，StartupScan 仍必须自动执行首次发现。
		s2 := discovery.NewScanner(discovery.Options{
			GlobalDir:  dir,
			Candidates: s_candidates1(),
			Prober:     probe,
		})
		rep, err := s2.StartupScan(context.Background())
		if err != nil || rep.CachedHit || calls.Load() != 1 {
			t.Fatalf("forged complete cache skipped first launch scan: %+v calls=%d err=%v", rep, calls.Load(), err)
		}
	})

	t.Run("skip cancels in-flight probes and stops starting new ones", func(t *testing.T) {
		dir := t.TempDir()
		var started atomic.Int32
		var cancelledCount atomic.Int32
		cands := make([]discovery.Candidate, 12)
		for i := range cands {
			cands[i] = discovery.Candidate{ID: string(rune('a' + i)), Vendor: "codex", DriverID: "acp-codex", Path: `C:\bin\codex.exe`}
		}
		// 不同 ID 但同路径会按 driver+path 去重，给不同路径。
		for i := range cands {
			cands[i].Path = filepath.Join(dir, string(rune('a'+i))+".exe")
		}
		s := discovery.NewScanner(discovery.Options{
			GlobalDir: dir, Candidates: cands,
			Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
				started.Add(1)
				<-ctx.Done()
				cancelledCount.Add(1)
				return agent.ProbeResult{}, ctx.Err()
			}),
		})
		ep, _ := s.ScanAsync(context.Background(), false)
		deadline := time.Now().Add(2 * time.Second)
		for started.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if err := s.Skip(ep); err != nil {
			t.Fatal(err)
		}
		time.Sleep(150 * time.Millisecond)
		if got := started.Load(); got > 4 || cancelledCount.Load() == 0 {
			t.Fatalf("skip did not stop probes immediately: started=%d cancelled=%d", got, cancelledCount.Load())
		}
		if _, err := s.LoadCache(); !errors.Is(err, discovery.ErrNoValidCache) {
			t.Fatal("skip wrote complete cache")
		}
	})

	t.Run("batch timeout marks unfinished candidates broken with id", func(t *testing.T) {
		dir := t.TempDir()
		var cands []discovery.Candidate
		for i := 0; i < 6; i++ {
			cands = append(cands, discovery.Candidate{ID: string(rune('a' + i)), Vendor: "dsh", DriverID: "dsh-native", Path: filepath.Join(dir, string(rune('a'+i))+".exe")})
		}
		s := discovery.NewScanner(discovery.Options{
			GlobalDir: dir, Candidates: cands, BatchTimeout: 40 * time.Millisecond, VersionTimeout: 500 * time.Millisecond,
			Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
				select {
				case <-ctx.Done():
					return agent.ProbeResult{}, ctx.Err()
				case <-time.After(200 * time.Millisecond):
					return agent.ProbeResult{Found: true, Version: "late"}, nil
				}
			}),
		})
		rep, err := s.Scan(context.Background(), false)
		if err != nil {
			t.Fatal(err)
		}
		for _, inst := range rep.Instances {
			if inst.ID == "" || inst.Status != agent.AgentBroken || !strings.Contains(inst.StatusReason, "超时") {
				t.Fatalf("unfinished candidate after batch timeout has wrong state: %+v", inst)
			}
		}
		// 整批超时不得写 Completed=true 完整缓存。
		if _, err := s.LoadCache(); err == nil {
			t.Fatal("incomplete batch wrote complete cache")
		}
	})
}

func s_candidates1() []discovery.Candidate {
	return []discovery.Candidate{{ID: "d1", Vendor: "dsh", DriverID: "dsh-native", Path: `C:\bin\dsh.exe`}}
}

func TestRedactSecretsAndUninstalledAndModelCatalogUnknown(t *testing.T) {
	// 凭据脱敏：Cookie、token=、跨空白 Bearer。
	s := discovery.NewScanner(discovery.Options{
		GlobalDir:  t.TempDir(),
		Candidates: s_candidates1(),
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			return agent.ProbeResult{
				Found: true, Version: "1", RuntimeOK: true, HandshakeOK: true,
				Err: "Cookie: session=CANARY_SECRET_1; token=CANARY_SECRET_2; Authorization: Bearer\nCANARY_SECRET_3",
			}, nil
		}),
	})
	rep, err := s.Scan(context.Background(), false)
	if err != nil || len(rep.Instances) != 1 {
		t.Fatalf("scan failed: %+v %v", rep, err)
	}
	if strings.Contains(rep.Instances[0].Err, "CANARY_SECRET") {
		t.Fatalf("secret leaked in Err: %s", rep.Instances[0].Err)
	}
	// 权限拒绝时 Found=false 不得标成 uninstalled 覆盖上次可用安装。
	dir2 := t.TempDir()
	s2 := discovery.NewScanner(discovery.Options{
		GlobalDir: dir2, Candidates: s_candidates1(),
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			return agent.ProbeResult{Found: true, Version: "5.0.0", RuntimeOK: false}, nil
		}),
	})
	_, _ = s2.Scan(context.Background(), false)
	s3 := discovery.NewScanner(discovery.Options{
		GlobalDir: dir2, Candidates: s_candidates1(),
		Prober: discovery.ProberFunc(func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
			return agent.ProbeResult{Found: false, Err: "Access is denied."}, nil
		}),
	})
	rep3, err := s3.Rescan(context.Background(), "d1")
	if err != nil || len(rep3.Instances) != 1 || rep3.Instances[0].Status == agent.AgentUninstalled {
		t.Fatalf("permission denied marked as uninstalled: %+v err=%v", rep3, err)
	}

	// 已保存显式 pick 后，重启模型目录探测失败（catalog=nil 且未知）时禁用替换不隐式回退。
	s4 := discovery.NewScanner(discovery.Options{GlobalDir: t.TempDir()})
	s4.ModelChoiceFor("i1", []agent.ModelInfo{{ID: "m1"}}, agent.Caps{ModelOverride: true})
	if _, err := s4.SelectModel("i1", agent.ModelChoice{Mode: "pick", InstanceID: "i1", Selected: "m1"}); err != nil {
		t.Fatal(err)
	}
	ch, st := s4.ModelChoiceFor("i1", []agent.ModelInfo{}, agent.Caps{ModelOverride: true})
	if ch.Selected != "m1" || !st.Disabled {
		t.Fatalf("unknown model catalog with saved pick did not disable replacement: %+v %+v", ch, st)
	}
	_ = os.ErrNotExist
}
