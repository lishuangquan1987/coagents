package acp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"coagents/internal/agent"
)

// TestDriverTraceFrameObservesRawProtocolFrames 验证校准观测钩子能在不改变 Run 行为的前提下
// 收到 stdout/stdin 两侧的原始帧，并确认它确实需要调用方负责脱敏（原始帧含 provider env）。
func TestDriverTraceFrameObservesRawProtocolFrames(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "claude")
	const secret = "round72-trace-secret-provider-value"
	var mu sync.Mutex
	type traced struct {
		direction string
		raw       []byte
	}
	var frames []traced
	d := newHelperDriver(t, "mode-sandbox", filepath.Join(t.TempDir(), "wire.jsonl"), func(c *Config) {
		c.ModeSandbox = true
		c.ClaudeRestricted = true
		c.ClaudeProviderEnv = map[string]string{"ANTHROPIC_AUTH_TOKEN": secret}
		c.TraceFrame = func(direction string, raw []byte) {
			mu.Lock()
			frames = append(frames, traced{direction: direction, raw: append([]byte(nil), raw...)})
			mu.Unlock()
		}
	})
	tmp := t.TempDir()
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: tmp, Prompt: "trace test", Sandbox: agent.SandboxPolicy("workspace-write"), Approval: agent.ApprovalPolicy("never"),
	}, nil)
	if err != nil || res.Err != nil {
		t.Fatalf("Run with trace hook failed: err=%v resErr=%v exit=%d", err, res.Err, res.ExitCode)
	}
	if res.Final == "" {
		t.Fatal("trace hook must not change Run result (Final empty)")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(frames) == 0 {
		t.Fatal("TraceFrame received no frames")
	}
	dirs := map[string]int{}
	methods := map[string]int{}
	sawRawSecret := false
	for _, f := range frames {
		dirs[f.direction]++
		var msg struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(f.raw, &msg)
		if msg.Method != "" {
			methods[f.direction+" "+msg.Method]++
		}
		if strings.Contains(string(f.raw), secret) {
			sawRawSecret = true
		}
	}
	if dirs["stdin"] == 0 || dirs["stdout"] == 0 {
		t.Fatalf("trace must observe both directions, dirs=%v", dirs)
	}
	for _, want := range []string{"stdin initialize", "stdin session/new", "stdin session/set_mode", "stdin session/prompt", "stdout session/update"} {
		if methods[want] == 0 {
			t.Fatalf("TraceFrame missing method %q, methods=%v", want, methods)
		}
	}
	if !sawRawSecret {
		t.Fatal("trace hook should expose raw frames so caller must redact; expected provider env in raw session/new")
	}
}
