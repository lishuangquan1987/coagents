package dsh

import (
	"context"
	"testing"
	"time"

	"coagents/internal/agent"
)

// TestReplayNativeLifecycle 用本地受控 fixture 回放原生 DSH 生命周期（session/text/tool/final/exit）。
// 证据类别严格为 local，不进入 real-entry 产品门。
func TestReplayNativeLifecycle(t *testing.T) {
	fakePath := fakeCLIPath(t)
	env := newFakeEnv(t, "events")
	applyEnv(t, env)
	rec := env["COAGENTS_FAKE_DSH_RECORD"]
	d := NewDriver(Config{EntryPath: fakePath, PermissionModes: map[string]string{"read-only": "read-only"}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pr, err := d.Probe(ctx, agent.ProbeRequest{Path: fakePath, Entry: fakePath})
	if err != nil || !pr.Found || pr.Version == "" {
		t.Fatalf("probe failed: %+v err=%v", pr, err)
	}
	evCh := make(chan agent.Event, 128)
	res, runErr := d.Run(ctx, agent.Request{
		MemberID: "analyst.analyst", Cwd: rec, Prompt: "本地回放任务",
		Role: agent.RoleSpec{Prompt: "只读分析", Sandbox: "read-only"}, Approval: "never",
	}, evCh)
	if runErr != nil || res.Err != nil {
		t.Fatalf("replay run failed: res=%+v err=%v", res, runErr)
	}
	if res.SessionID == "" || res.ExitCode != 0 || res.Final == "" {
		t.Fatalf("incomplete lifecycle result: %+v", res)
	}
	seenSession, seenFinal := false, false
	for len(evCh) > 0 {
		ev := <-evCh
		if ev.Kind == agent.EventSession {
			seenSession = true
		}
		if ev.Kind == agent.EventFinal {
			seenFinal = true
		}
	}
	if !seenSession || !seenFinal {
		t.Fatalf("expected session and final events, got session=%v final=%v", seenSession, seenFinal)
	}
}
