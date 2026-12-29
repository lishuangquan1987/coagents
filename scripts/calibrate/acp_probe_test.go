package main

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain 让测试二进制在 CALIBRATE_FAKE_ACP=1 时充当一个最小 ACP 桥。
// probeACP 通过真实子进程 stdio 调用它，从而能验证 session/new 超时等可观察行为。
func TestMain(m *testing.M) {
	if os.Getenv("CALIBRATE_FAKE_ACP_REAL") == "1" {
		os.Exit(runFakeACPRealAgentForTest())
	}
	if os.Getenv("CALIBRATE_FAKE_ACP") == "1" {
		os.Exit(runFakeACPAgentForTest())
	}
	os.Exit(m.Run())
}

func runFakeACPAgentForTest() int {
	sc := bufio.NewScanner(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		switch req.Method {
		case "initialize":
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]any{"name": "reasonix", "version": "v1.99.0"},
					"authMethods":     []any{},
				},
			})
		case "session/new":
			// 超过旧 probeTimeout=5s 的延迟：旧实现会在此超时并放弃 canary，
			// 新实现使用独立的 acpSessionNewTimeout=30s，应继续到 session/prompt。
			time.Sleep(6 * time.Second)
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"sessionId": "slow-session-1"},
			})
		case "session/prompt":
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "method": "session/update",
				"params": map[string]any{
					"sessionId": "slow-session-1",
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "PONG"},
					},
				},
			})
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"stopReason": "end_turn"},
			})
		}
	}
	return 0
}

func TestProbeACPSlowSessionNewAuthorizedCanary(t *testing.T) {
	t.Setenv("CALIBRATE_FAKE_ACP", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	var mu sync.Mutex
	frames := map[string]string{}
	sink := func(name, dir string, content []byte) []byte {
		mu.Lock()
		defer mu.Unlock()
		frames[name] = string(content)
		return append([]byte(nil), content...)
	}

	start := time.Now()
	res := probeACP([]string{exe}, "acp-reasonix", true, t.TempDir(), sink)
	elapsed := time.Since(start)

	if !res.initOK {
		t.Fatalf("initialize should succeed: %+v", res)
	}
	if !res.modelProgress {
		t.Fatalf("slow session/new (6s) must not abort the canary: modelProgress=false res=%+v elapsed=%s", res, elapsed)
	}
	if res.agentName != "reasonix" || res.agentInfoVersion != "v1.99.0" {
		t.Fatalf("agent identity not captured: name=%q version=%q", res.agentName, res.agentInfoVersion)
	}
	if res.promptReqDigest == "" || res.promptReplyDigest == "" {
		t.Fatalf("model canary digests missing: %+v", res)
	}
	if elapsed < 6*time.Second {
		t.Fatalf("fake bridge should have delayed session/new by 6s; elapsed=%s", elapsed)
	}
	mu.Lock()
	defer mu.Unlock()
	sawPrompt := false
	sawPong := false
	for name, content := range frames {
		if strings.Contains(name, "session_prompt") && strings.Contains(content, "PONG") {
			sawPrompt = true
		}
		if strings.Contains(content, "agent_message_chunk") && strings.Contains(content, "PONG") {
			sawPong = true
		}
	}
	if !sawPrompt || !sawPong {
		t.Fatalf("expected captured session/prompt request and PONG update, frames=%v", frames)
	}
}
