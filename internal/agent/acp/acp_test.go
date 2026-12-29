package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"coagents/internal/agent"
)

func TestMain(m *testing.M) {
	if os.Getenv("GO_ACP_HELPER") == "1" {
		os.Exit(runFakeACPAgent())
	}
	if os.Getenv("GO_ACP_TERMINAL_HELPER") == "1" {
		os.Exit(runTerminalHelper())
	}
	// terminal/create 准入门测试的可观察子进程：只写标记文件后退出，用于证明命令是否真的执行过。
	if marker := os.Getenv("GO_ACP_GATE_MARKER"); marker != "" {
		_ = os.WriteFile(marker, []byte("ran"), 0o644)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// ---------------------------------------------------------------------------
// Fake ACP agent subprocess fixtures
// ---------------------------------------------------------------------------

type peerRPC struct {
	raw    json.RawMessage
	obj    map[string]json.RawMessage
	method string
	hasID  bool
	idKey  string
}

func paramsMap(raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	return m
}

func runFakeACPAgent() int {
	mode := os.Getenv("GO_ACP_MODE")
	logPath := os.Getenv("GO_ACP_LOG")
	logFile, _ := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	var logMu sync.Mutex
	writeLog := func(tag string, raw []byte) {
		if logFile == nil {
			return
		}
		logMu.Lock()
		_, _ = logFile.Write(append([]byte(tag+" "), append(raw, '\n')...))
		_ = logFile.Sync()
		logMu.Unlock()
	}
	defer func() {
		if logFile != nil {
			_ = logFile.Close()
		}
	}()

	out := bufio.NewWriter(os.Stdout)
	var writeMu sync.Mutex
	sendRaw := func(raw []byte) {
		writeMu.Lock()
		_ = agent.WriteJSONLine(out, raw)
		_ = out.Flush()
		writeMu.Unlock()
	}
	send := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			return
		}
		sendRaw(b)
	}

	messages := make(chan peerRPC, 256)
	go func() {
		fr := agent.NewFrameReader(os.Stdin, 0)
		for {
			b, err := fr.Next()
			if err != nil {
				close(messages)
				return
			}
			writeLog("C2S", b)
			obj := map[string]json.RawMessage{}
			if json.Unmarshal(b, &obj) != nil {
				continue
			}
			pr := peerRPC{raw: b, obj: obj}
			if mRaw, ok := obj["method"]; ok {
				_ = json.Unmarshal(mRaw, &pr.method)
			}
			idRaw, hasID := obj["id"]
			pr.hasID = hasID && string(idRaw) != "null"
			if pr.hasID {
				pr.idKey = string(bytes.TrimSpace(idRaw))
			}
			messages <- pr
		}
	}()

	initResult := `{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"promptCapabilities":{"image":true,"embeddedContext":true}}}`
	if mode == "caps-minimal" || mode == "cancel-hang" {
		initResult = `{"protocolVersion":1,"agentCapabilities":{"promptCapabilities":{"image":false}}}`
	}

	var replyMu sync.Mutex
	peerWaiters := map[string][]chan map[string]json.RawMessage{}
	registerPeerWaiter := func(ids ...string) chan map[string]json.RawMessage {
		ch := make(chan map[string]json.RawMessage, len(ids)+4)
		replyMu.Lock()
		for _, id := range ids {
			kb, _ := json.Marshal(id)
			peerWaiters[string(kb)] = append(peerWaiters[string(kb)], ch)
		}
		replyMu.Unlock()
		return ch
	}
	waitPeerResponses := func(ch chan map[string]json.RawMessage, want int, timeout time.Duration) []map[string]json.RawMessage {
		var out []map[string]json.RawMessage
		deadline := time.After(timeout)
		for len(out) < want {
			select {
			case r := <-ch:
				out = append(out, r)
			case <-deadline:
				return out
			}
		}
		return out
	}
	sendPeerRequest := func(id string, method string, params any) {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		writeLog("S2C-REQ", b)
		sendRaw(b)
	}
	sendSessionUpdate := func(sid string, update any) {
		send(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params":  map[string]any{"sessionId": sid, "update": update},
		})
	}
	replyResult := func(idKey string, result any) {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(idKey), "result": result})
		sendRaw(b)
	}

	handlePrompt := func(pr peerRPC) {
		pm := paramsMap(pr.obj["params"])
		var sid string
		_ = json.Unmarshal(pm["sessionId"], &sid)

		switch mode {
		case "cancel-hang":
			sendSessionUpdate(sid, map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "started"},
			})
			return
		case "load-replay":
			sendSessionUpdate(sid, map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "fresh"},
			})
			replyResult(pr.idKey, map[string]any{"stopReason": "end_turn"})
			return
		case "flood":
			// 连续发送大量更新（超过内部队列容量 256），验证客户端 readLoop 不被调用方不消费 ev 阻塞，
			// 仍能及时处理 fs/read_text_file 与 prompt 回复。
			for i := 0; i < 2000; i++ {
				sendSessionUpdate(sid, map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": "x"},
				})
			}
			root := os.Getenv("GO_ACP_TEST_ROOT")
			ch := registerPeerWaiter("flood-read")
			sendPeerRequest("flood-read", "fs/read_text_file", map[string]any{"path": filepath.Join(root, "flood.txt")})
			res := waitPeerResponses(ch, 1, 8*time.Second)
			for _, r := range res {
				b, _ := json.Marshal(r)
				writeLog("FLOOD-HOST-RESULT", b)
			}
			replyResult(pr.idKey, map[string]any{"stopReason": "end_turn"})
			return
		case "host-bridge-never":
			root := os.Getenv("GO_ACP_TEST_ROOT")
			writePath := filepath.Join(root, "never-should-write.txt")
			// 真实 ACP 流程：agent 先 session/request_permission，只有拿到 allow_* 才去执行写文件。
			chP := registerPeerWaiter("nw-perm")
			sendPeerRequest("nw-perm", "session/request_permission", map[string]any{
				"sessionId": sid,
				"toolCall":  map[string]any{"toolCallId": "tc-never", "title": "Write file", "kind": "edit", "rawInput": map[string]any{"path": "never.txt"}},
				"options": []map[string]any{
					{"optionId": "allow-1", "name": "Allow once", "kind": "allow_once"},
					{"optionId": "reject-1", "name": "Reject", "kind": "reject_once"},
				},
			})
			pres := waitPeerResponses(chP, 1, 5*time.Second)
			allowed := false
			for _, r := range pres {
				b, _ := json.Marshal(r)
				writeLog("NEVER-PERM-RESULT", b)
				allowed = strings.Contains(string(b), `"allow-`)
			}
			if allowed {
				// 若权限被批准，才会实际尝试 fs/write_text_file；拒绝则不会写。
				chW := registerPeerWaiter("nw-write")
				sendPeerRequest("nw-write", "fs/write_text_file", map[string]any{"path": writePath, "content": "forbidden"})
				wres := waitPeerResponses(chW, 1, 5*time.Second)
				for _, r := range wres {
					b, _ := json.Marshal(r)
					writeLog("NEVER-WRITE-RESULT", b)
				}
			}
			// 把收到的 prompt 文本写回日志以便断言 Role.Prompt 合并
			writeLog("SEEN-PROMPT", pm["prompt"])
			sendSessionUpdate(sid, map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "checked"},
			})
			replyResult(pr.idKey, map[string]any{"stopReason": "end_turn"})
			return
		case "outbox-perm":
			// 只读 outbox 白名单逐次批准夹具：先请求允许路径，再请求越界路径，记录宿主选择。
			prefix := os.Getenv("GO_ACP_OUTBOX_PREFIX")
			if prefix == "" {
				prefix = "ob"
			}
			for i, p := range []string{os.Getenv("GO_ACP_OUTBOX_ALLOWED"), os.Getenv("GO_ACP_OUTBOX_DENIED")} {
				id := fmt.Sprintf("%s-%d", prefix, i+1)
				chP := registerPeerWaiter(id)
				sendPeerRequest(id, "session/request_permission", map[string]any{
					"sessionId": sid,
					"toolCall": map[string]any{
						"toolCallId": id, "title": "Write file", "kind": "edit",
						"rawInput":  map[string]any{"file_path": p, "content": "OUTBOX_OK\n"},
						"locations": []map[string]any{{"path": p}},
					},
					"options": []map[string]any{
						{"optionId": "allow-1", "name": "Allow once", "kind": "allow_once"},
						{"optionId": "reject-1", "name": "Reject", "kind": "reject_once"},
					},
				})
				pres := waitPeerResponses(chP, 1, 5*time.Second)
				for _, r := range pres {
					b, _ := json.Marshal(r)
					writeLog("OUTBOX-PERM-RESULT-"+id, b)
				}
			}
			writeLog("OUTBOX-SEEN-PROMPT", pm["prompt"])
			sendSessionUpdate(sid, map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "outbox-checked"},
			})
			replyResult(pr.idKey, map[string]any{"stopReason": "end_turn"})
			return
		case "host-gate-write":
			// 准入门拒绝测试夹具：只发起一次 fs/write_text_file，无论结果如何都结束回合。
			root := os.Getenv("GO_ACP_TEST_ROOT")
			writePath := filepath.Join(root, "gate-blocked.txt")
			chW := registerPeerWaiter("gw-write")
			sendPeerRequest("gw-write", "fs/write_text_file", map[string]any{"path": writePath, "content": "should-not-land"})
			wres := waitPeerResponses(chW, 1, 8*time.Second)
			for _, r := range wres {
				b, _ := json.Marshal(r)
				writeLog("GATE-WRITE-RESULT", b)
			}
			replyResult(pr.idKey, map[string]any{"stopReason": "end_turn"})
			return
		case "host-gate-identity":
			// 装配点锁定夹具：发起一次 fs/write_text_file，让宿主逐工具门请求可被外层捕获。
			root := os.Getenv("GO_ACP_TEST_ROOT")
			writePath := filepath.Join(root, "identity-probe.txt")
			chW := registerPeerWaiter("gi-write")
			sendPeerRequest("gi-write", "fs/write_text_file", map[string]any{"path": writePath, "content": "probe"})
			wres := waitPeerResponses(chW, 1, 8*time.Second)
			for _, r := range wres {
				b, _ := json.Marshal(r)
				writeLog("GATE-IDENTITY-RESULT", b)
			}
			replyResult(pr.idKey, map[string]any{"stopReason": "end_turn"})
			return
		case "host-bridge":
			root := os.Getenv("GO_ACP_TEST_ROOT")
			readParams := map[string]any{"path": filepath.Join(root, "existing.txt")}
			writeParams := map[string]any{"path": filepath.Join(root, "written-by-agent.txt"), "content": "from-agent"}

			ch1 := registerPeerWaiter("peer-read", "peer-write")
			sendPeerRequest("peer-read", "fs/read_text_file", readParams)
			sendPeerRequest("peer-write", "fs/write_text_file", writeParams)
			res1 := waitPeerResponses(ch1, 2, 8*time.Second)
			for _, r := range res1 {
				b, _ := json.Marshal(r)
				writeLog("HOST-RESULT", b)
			}

			opts := []map[string]any{
				{"optionId": "allow-1", "name": "Allow once", "kind": "allow_once"},
				{"optionId": "reject-1", "name": "Reject", "kind": "reject_once"},
			}
			ch2 := registerPeerWaiter("perm-1", "perm-2")
			sendPeerRequest("perm-1", "session/request_permission", map[string]any{
				"sessionId": sid,
				"toolCall":  map[string]any{"toolCallId": "tc-write-1", "title": "Write file", "kind": "edit", "rawInput": map[string]any{"path": "a.txt", "content": "one"}},
				"options":   opts,
			})
			sendPeerRequest("perm-2", "session/request_permission", map[string]any{
				"sessionId": sid,
				"toolCall":  map[string]any{"toolCallId": "tc-write-1", "title": "Write file", "kind": "edit", "rawInput": map[string]any{"path": "b.txt", "content": "two"}},
				"options":   opts,
			})
			res2 := waitPeerResponses(ch2, 2, 8*time.Second)
			for _, r := range res2 {
				b, _ := json.Marshal(r)
				writeLog("PERM-RESULT", b)
			}

			sendSessionUpdate(sid, map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "host done"},
			})
			replyResult(pr.idKey, map[string]any{"stopReason": "end_turn"})
			return
		}

		sendSessionUpdate(sid, map[string]any{
			"sessionUpdate": "agent_thought_chunk",
			"content":       map[string]any{"type": "text", "text": "thinking"},
		})
		prefix := "part1 "
		if mode == "caps-minimal" {
			prefix = "hello "
		}
		sendSessionUpdate(sid, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": prefix},
		})
		if mode != "caps-minimal" {
			sendSessionUpdate(sid, map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "tc-1",
				"title":         "Read file",
				"kind":          "read",
				"status":        "in_progress",
			})
			sendSessionUpdate(sid, map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc-1",
				"status":        "completed",
			})
			sendSessionUpdate(sid, map[string]any{
				"sessionUpdate": "plan",
				"entries":       []map[string]any{{"content": "step 1", "status": "completed"}},
			})
			sendSessionUpdate(sid, map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "part2"},
			})
		} else {
			sendSessionUpdate(sid, map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "world"},
			})
		}
		replyResult(pr.idKey, map[string]any{"stopReason": "end_turn"})
	}

	for pr := range messages {
		if pr.method == "" && pr.hasID {
			replyMu.Lock()
			chs := peerWaiters[pr.idKey]
			delete(peerWaiters, pr.idKey)
			replyMu.Unlock()
			for _, ch := range chs {
				ch <- pr.obj
			}
			continue
		}
		if pr.method == "" {
			continue
		}
		switch pr.method {
		case "initialize":
			replyResult(pr.idKey, json.RawMessage(initResult))
		case "session/new":
			if modesEnv := os.Getenv("GO_ACP_MODES"); modesEnv != "" {
				avail := []map[string]any{
					{"id": "read-only", "name": "Read-only"},
					{"id": "workspace-write", "name": "Workspace access"},
					{"id": "agent-full-access", "name": "Full access"},
				}
				current := "agent"
				if modesEnv == "claude" {
					avail = []map[string]any{
						{"id": "default", "name": "Manual"},
						{"id": "acceptEdits", "name": "Accept edits"},
						{"id": "plan", "name": "Plan"},
					}
					current = "default"
				} else if modesEnv == "read-only-only" {
					avail = avail[:1]
				}
				replyResult(pr.idKey, map[string]any{
					"sessionId": "s-new-1",
					"modes": map[string]any{
						"currentModeId":  current,
						"availableModes": avail,
					},
				})
			} else if os.Getenv("GO_ACP_MODEL_CONFIG") == "1" {
				replyResult(pr.idKey, map[string]any{
					"sessionId": "s-new-1",
					"configOptions": []map[string]any{{
						"id":           "model-config-1",
						"category":     "model",
						"currentValue": "m-default",
						"options":      []map[string]any{{"value": "m-default"}, {"value": "m-alt"}},
					}},
				})
			} else {
				replyResult(pr.idKey, map[string]any{"sessionId": "s-new-1"})
			}
		case "session/load", "session/resume", "session/set_config_option":
			if (pr.method == "session/load" || pr.method == "session/resume") && os.Getenv("GO_ACP_MODES") != "" {
				avail := []map[string]any{
					{"id": "read-only", "name": "Read-only"},
					{"id": "workspace-write", "name": "Workspace access"},
					{"id": "agent-full-access", "name": "Full access"},
				}
				current := "agent"
				if os.Getenv("GO_ACP_MODES") == "claude" {
					avail = []map[string]any{
						{"id": "default", "name": "Manual"},
						{"id": "acceptEdits", "name": "Accept edits"},
						{"id": "plan", "name": "Plan"},
					}
					current = "default"
				}
				replyResult(pr.idKey, map[string]any{
					"modes": map[string]any{
						"currentModeId":  current,
						"availableModes": avail,
					},
				})
				continue
			}
			if mode == "load-replay" && pr.method == "session/load" {
				pm := paramsMap(pr.obj["params"])
				var sid string
				_ = json.Unmarshal(pm["sessionId"], &sid)
				sendSessionUpdate(sid, map[string]any{
					"sessionUpdate": "agent_thought_chunk",
					"content":       map[string]any{"type": "text", "text": "old-thought"},
				})
				sendSessionUpdate(sid, map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": "old-history "},
				})
				sendSessionUpdate(sid, map[string]any{
					"sessionUpdate": "tool_call",
					"toolCallId":    "old-tool-1",
					"title":         "Old tool",
					"kind":          "read",
					"status":        "completed",
				})
			}
			replyResult(pr.idKey, map[string]any{})
		case "session/set_mode":
			if os.Getenv("GO_ACP_SET_MODE_REJECT") == "1" {
				b, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0", "id": json.RawMessage(pr.idKey),
					"error": map[string]any{"code": -32602, "message": "Invalid Mode: fixture rejected"},
				})
				sendRaw(b)
				continue
			}
			replyResult(pr.idKey, map[string]any{})
		case "session/prompt":
			go handlePrompt(pr)
		case "session/cancel":
		default:
			if pr.hasID {
				b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(pr.idKey), "error": map[string]any{"code": -32601, "message": "method not found"}})
				sendRaw(b)
			}
		}
	}
	return 0
}

func runTerminalHelper() int {
	n, _ := strconv.Atoi(os.Getenv("GO_ACP_OUT_BYTES"))
	if n <= 0 {
		n = 16
	}
	sleepMS, _ := strconv.Atoi(os.Getenv("GO_ACP_SLEEP_MS"))
	code, _ := strconv.Atoi(os.Getenv("GO_ACP_EXIT_CODE"))
	chunk := bytes.Repeat([]byte("x"), 4096)
	written := 0
	for written < n {
		rem := n - written
		if rem > len(chunk) {
			rem = len(chunk)
		}
		_, _ = os.Stdout.Write(chunk[:rem])
		written += rem
	}
	_ = os.Stdout.Sync()
	if sleepMS > 0 {
		time.Sleep(time.Duration(sleepMS) * time.Millisecond)
	}
	return code
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

type logRecord struct {
	Tag string
	Obj map[string]json.RawMessage
	Raw []byte
}

func readLogRecords(t *testing.T, path string) []logRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read log %s: %v", path, err)
	}
	var out []logRecord
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		idx := bytes.IndexByte(line, ' ')
		if idx <= 0 {
			continue
		}
		tag := string(line[:idx])
		raw := bytes.TrimSpace(line[idx+1:])
		obj := map[string]json.RawMessage{}
		_ = json.Unmarshal(raw, &obj)
		out = append(out, logRecord{Tag: tag, Obj: obj, Raw: raw})
	}
	return out
}

func newHelperDriver(t *testing.T, mode, logPath string, mutate func(*Config)) *Driver {
	t.Helper()
	cfg := Config{
		Command: []string{os.Args[0], "-test.run=^$"},
		Env: append(os.Environ(),
			"GO_ACP_HELPER=1",
			"GO_ACP_MODE="+mode,
			"GO_ACP_LOG="+logPath,
		),
		MCPServers:       []map[string]any{},
		HandshakeTimeout: 8 * time.Second,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	d := NewDriver(cfg)
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func countMethod(records []logRecord, method string) int {
	n := 0
	for _, r := range records {
		var m string
		_ = json.Unmarshal(r.Obj["method"], &m)
		if m == method {
			n++
		}
	}
	return n
}

func hasMethod(records []logRecord, method string) bool {
	return countMethod(records, method) > 0
}

// ---------------------------------------------------------------------------
// 10 required TestACP* tests
// ---------------------------------------------------------------------------

func TestACPRequestReplyAndUnknownRequest(t *testing.T) {
	c1, s1 := net.Pipe()
	defer c1.Close()
	defer s1.Close()
	client := NewClient(c1, c1)
	defer client.Close()

	var notifyMu sync.Mutex
	var notifications []string
	client.SetNotifyHandler(func(method string, params json.RawMessage) {
		notifyMu.Lock()
		notifications = append(notifications, method+":"+string(params))
		notifyMu.Unlock()
	})

	var s1WriteMu sync.Mutex
	writePeer := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			return
		}
		s1WriteMu.Lock()
		_ = agent.WriteJSONLine(s1, b)
		s1WriteMu.Unlock()
	}

	go func() {
		fr := agent.NewFrameReader(s1, 0)
		for {
			b, err := fr.Next()
			if err != nil {
				return
			}
			obj := map[string]json.RawMessage{}
			if json.Unmarshal(b, &obj) != nil {
				continue
			}
			var method string
			_ = json.Unmarshal(obj["method"], &method)
			idRaw := string(bytes.TrimSpace(obj["id"]))
			switch method {
			case "ping":
				writePeer(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(idRaw), "result": map[string]any{"pong": true}})
			case "slow":
			}
		}
	}()

	writePeer(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "s1"}})

	r1, err := client.Call(context.Background(), "ping", map[string]any{"n": 1})
	if err != nil || !strings.Contains(string(r1), `"pong":true`) {
		t.Fatalf("ping reply mismatch: %s err=%v", r1, err)
	}
	r2, err := client.Call(context.Background(), "ping", map[string]any{"n": 2})
	if err != nil || !strings.Contains(string(r2), `"pong":true`) {
		t.Fatalf("second ping failed: %s err=%v", r2, err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			res, err := client.Call(context.Background(), "ping", map[string]any{"n": n})
			if err != nil {
				errCh <- err
			} else if !strings.Contains(string(res), `"pong":true`) {
				errCh <- fmt.Errorf("unexpected pong body %s", res)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent call error: %v", e)
	}

	// 对端发来未知 method 请求：必须回 JSON-RPC error -32601 且绝无 result 字段。
	unknownRespCh := make(chan []byte, 4)
	go func() {
		// 专用单读器复用上面的 s1？上面已有一个 reader 读回复。此处从已收到的回调中捕获更稳妥：
	}()

	// 用独立的第二个连接测试未知请求响应，避免两个 reader 抢同一 pipe。
	cU1, cU2 := net.Pipe()
	defer cU1.Close()
	defer cU2.Close()
	cliU := NewClient(cU1, cU1)
	defer cliU.Close()
	go func() {
		fr := agent.NewFrameReader(cU2, 0)
		for {
			b, err := fr.Next()
			if err != nil {
				return
			}
			obj := map[string]json.RawMessage{}
			_ = json.Unmarshal(b, &obj)
			if string(obj["id"]) == `"peer-unknown-7"` {
				unknownRespCh <- b
				return
			}
		}
	}()
	_, _ = cU2.Write([]byte(`{"jsonrpc":"2.0","id":"peer-unknown-7","method":"host/does_not_exist","params":{"x":1}}` + "\n"))
	select {
	case rawResp := <-unknownRespCh:
		m := map[string]json.RawMessage{}
		_ = json.Unmarshal(rawResp, &m)
		if _, ok := m["result"]; ok {
			t.Fatalf("unknown method request must not return result: %s", rawResp)
		}
		if _, ok := m["error"]; !ok {
			t.Fatalf("unknown method response missing error: %s", rawResp)
		}
		var rpcErr RPCError
		_ = json.Unmarshal(m["error"], &rpcErr)
		if rpcErr.Code != -32601 {
			t.Fatalf("expected code -32601, got %d (%s)", rpcErr.Code, rawResp)
		}
		if strings.Contains(string(rawResp), `"success":true`) {
			t.Fatalf("must never report success=true for unknown method: %s", rawResp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for unknown method error response")
	}

	// 入站 handler 明确返回 result 或错误时验证线上互斥。
	cErrCli, cErrSrv := net.Pipe()
	defer cErrCli.Close()
	defer cErrSrv.Close()
	cErr := NewClient(cErrCli, cErrCli)
	defer cErr.Close()
	cErr.SetRequestHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *agent.HostError) {
		if method == "known" {
			return map[string]any{"ok": true}, nil
		}
		return nil, &agent.HostError{Code: -32601, Message: "method not found"}
	})
	knownResp := make(chan []byte, 1)
	errResp := make(chan []byte, 1)
	go func() {
		fr := agent.NewFrameReader(cErrSrv, 0)
		for {
			resp, err := fr.Next()
			if err != nil {
				return
			}
			m := map[string]json.RawMessage{}
			_ = json.Unmarshal(resp, &m)
			switch string(m["id"]) {
			case `"r1"`:
				knownResp <- resp
			case `"r2"`:
				errResp <- resp
			}
		}
	}()
	go func() {
		_, _ = cErrSrv.Write([]byte(`{"jsonrpc":"2.0","id":"r1","method":"known","params":{}}` + "\n"))
		_, _ = cErrSrv.Write([]byte(`{"jsonrpc":"2.0","id":"r2","method":"unknown2"}` + "\n"))
	}()
	select {
	case resp := <-knownResp:
		m := map[string]json.RawMessage{}
		_ = json.Unmarshal(resp, &m)
		if m["result"] == nil || m["error"] != nil {
			t.Fatalf("known request should have result and no error: %s", resp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout for known response")
	}
	select {
	case resp2 := <-errResp:
		m2 := map[string]json.RawMessage{}
		_ = json.Unmarshal(resp2, &m2)
		if _, ok := m2["result"]; ok || m2["error"] == nil {
			t.Fatalf("unknown handler method must return error only, got: %s", resp2)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout for unknown handler response")
	}

	// ctx 取消及时返回。
	ctxCancel, cancelNow := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancelNow()
	}()
	start := time.Now()
	_, err = client.Call(ctxCancel, "slow", map[string]any{})
	if !errors.Is(err, context.Canceled) || time.Since(start) > 1*time.Second {
		t.Fatalf("expected prompt context.Canceled, got %v after %v", err, time.Since(start))
	}

	// EOF/对端断流时 pending 请求必须返回 error 而不是永久阻塞。
	pendingErr := make(chan error, 1)
	go func() {
		_, err := client.Call(context.Background(), "slow", map[string]any{})
		pendingErr <- err
	}()
	time.Sleep(80 * time.Millisecond)
	_ = s1.Close()
	select {
	case err := <-pendingErr:
		if err == nil {
			t.Fatal("pending Call after EOF must return error, got nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending Call blocked forever after peer stdout closed")
	}
	notifyMu.Lock()
	_ = notifications
	notifyMu.Unlock()
}

func TestACPUnsupportedCapabilityNotGuessed(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "wire.jsonl")
	d := newHelperDriver(t, "caps-minimal", logPath, nil)

	hsCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	caps, err := d.Handshake(hsCtx)
	cancel()
	if err != nil {
		t.Fatalf("Handshake failed: %v", err)
	}
	if caps.Resume || caps.OutputSchema || caps.ModelOverride {
		t.Fatalf("unnegotiated capabilities guessed as supported: %+v", caps)
	}

	resModel, err := d.Run(context.Background(), agent.Request{
		Cwd: tmp, Prompt: "hi", Model: "unverified-model",
	}, nil)
	if err == nil && resModel.Err == nil {
		t.Fatal("expected unsupported model override error when ModelOverride=false")
	}

	recsBefore := readLogRecords(t, logPath)
	resResume, err := d.Run(context.Background(), agent.Request{
		SessionID: "s-old", Cwd: tmp, Prompt: "resume please",
	}, nil)
	if err == nil && resResume.Err == nil {
		t.Fatalf("expected explicit resume unsupported error, got res=%+v err=%v", resResume, err)
	}
	recsAfter := readLogRecords(t, logPath)
	if hasMethod(recsAfter, "session/load") || hasMethod(recsAfter, "session/resume") {
		t.Fatal("unnegotiated resume must not send session/load or session/resume")
	}
	promptsAfter := countMethod(recsAfter, "session/prompt") - countMethod(recsBefore, "session/prompt")
	if promptsAfter != 0 {
		t.Fatalf("failed resume attempt leaked session/prompt calls: %d", promptsAfter)
	}

	ev := make(chan agent.Event, 64)
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: tmp, Prompt: "say hello",
		Approval: agent.ApprovalPolicy("never"),
		Schema:   json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
	}, ev)
	if err != nil {
		t.Fatalf("Run failed on minimal capabilities: %v (res=%+v)", err, res)
	}
	if res.Final != "hello world" || res.SessionID != "s-new-1" {
		t.Fatalf("unexpected result: %+v", res)
	}
	sawText := false
	for len(ev) > 0 {
		e := <-ev
		if e.Kind == agent.EventText && strings.Contains(e.Text, "hello") {
			sawText = true
		}
	}
	if !sawText {
		t.Fatal("expected EventText from session/update agent_message_chunk")
	}

	recs := readLogRecords(t, logPath)
	for _, a := range d.CommandLine() {
		if strings.Contains(a, "output-schema") || strings.Contains(a, "--model") {
			t.Fatalf("unnegotiated CLI flag passed: %q", a)
		}
	}
	foundPrompt := false
	for _, r := range recs {
		if r.Tag != "C2S" {
			continue
		}
		var method string
		_ = json.Unmarshal(r.Obj["method"], &method)
		if method != "session/prompt" {
			continue
		}
		foundPrompt = true
		pm := paramsMap(r.Obj["params"])
		for _, forbidden := range []string{"model", "mode", "schema", "outputSchema", "_meta", "configOptions"} {
			if _, ok := pm[forbidden]; ok {
				t.Fatalf("session/prompt contained unnegotiated field %q: %s", forbidden, r.Raw)
			}
		}
	}
	if !foundPrompt {
		t.Fatal("session/prompt was not sent for supported fresh run")
	}
}

func TestACPResumeRejectsMismatchedCwd(t *testing.T) {
	tmp := t.TempDir()
	cwdA := filepath.Join(tmp, "work-a")
	cwdB := filepath.Join(tmp, "work-b")
	if err := os.MkdirAll(cwdA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cwdB, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("mismatch-rejected-before-wire", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "wire.jsonl")
		d := newHelperDriver(t, "load-and-events", logPath, nil)
		d.BindSession("sess-bound", cwdA)

		res, err := d.Run(context.Background(), agent.Request{
			SessionID: "sess-bound", Cwd: cwdB, Prompt: "wrong place",
			Approval: agent.ApprovalPolicy("never"),
		}, nil)
		if err == nil && res.Err == nil {
			t.Fatalf("cross-cwd resume must fail, got res=%+v err=%v", res, err)
		}
		errText := fmt.Sprint(err)
		if res.Err != nil {
			errText = res.Err.Error()
		}
		if !strings.Contains(strings.ToLower(errText), "cwd") {
			t.Fatalf("error should identify cwd mismatch, got: %s", errText)
		}
		recs := readLogRecords(t, logPath)
		for _, m := range []string{"session/load", "session/resume", "session/new", "session/prompt"} {
			if hasMethod(recs, m) {
				t.Fatalf("mismatched cwd resume sent %s before rejecting", m)
			}
		}
	})

	t.Run("same-cwd-normalized-sends-load", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "wire.jsonl")
		mcp := []map[string]any{{"name": "srv", "command": "mcp-server", "args": []string{}}}
		d := newHelperDriver(t, "load-and-events", logPath, func(c *Config) {
			c.MCPServers = mcp
		})
		d.BindSession("sess-bound", cwdA)

		equiv := filepath.Join(cwdA, ".") + string(filepath.Separator)
		if runtime.GOOS == "windows" {
			equiv = strings.ToUpper(equiv)
		}
		ev := make(chan agent.Event, 64)
		res, err := d.Run(context.Background(), agent.Request{
			SessionID: "sess-bound", Cwd: equiv, Prompt: "continue",
			Approval: agent.ApprovalPolicy("never"),
		}, ev)
		if err != nil {
			t.Fatalf("same-cwd resume failed: %v (res=%+v)", err, res)
		}
		if res.SessionID != "sess-bound" || res.Final != "part1 part2" || res.ExitCode != 0 {
			t.Fatalf("unexpected resumed result: %+v", res)
		}
		recs := readLogRecords(t, logPath)
		if hasMethod(recs, "session/new") {
			t.Fatal("resume must not call session/new")
		}
		var loadParams map[string]json.RawMessage
		for _, r := range recs {
			var m string
			_ = json.Unmarshal(r.Obj["method"], &m)
			if m == "session/load" {
				loadParams = paramsMap(r.Obj["params"])
			}
		}
		if loadParams == nil {
			t.Fatal("session/load was not sent")
		}
		var sid string
		_ = json.Unmarshal(loadParams["sessionId"], &sid)
		if sid != "sess-bound" {
			t.Fatalf("load sessionId = %q", sid)
		}
		if _, ok := loadParams["mcpServers"]; !ok {
			t.Fatalf("session/load missing mcpServers: %v", loadParams)
		}
		kinds := map[agent.EventKind]bool{}
		for len(ev) > 0 {
			kinds[(<-ev).Kind] = true
		}
		for _, want := range []agent.EventKind{agent.EventText, agent.EventThinking, agent.EventToolCall, agent.EventToolResult, agent.EventPlan} {
			if !kinds[want] {
				t.Fatalf("missing mapped event kind %s (got %v)", want, kinds)
			}
		}
	})

	t.Run("unknown-binding-resume-rejected", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "wire.jsonl")
		d := newHelperDriver(t, "load-and-events", logPath, nil)
		res, err := d.Run(context.Background(), agent.Request{
			SessionID: "never-recorded", Cwd: cwdA, Prompt: "x",
		}, nil)
		if err == nil && res.Err == nil {
			t.Fatal("resume with unverifiable cwd binding must fail")
		}
	})
}

func TestACPResumeExcludesLoadedHistoryFromFinal(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "wire.jsonl")
	d := newHelperDriver(t, "load-replay", logPath, nil)
	d.BindSession("sess-bound", tmp)

	ev := make(chan agent.Event, 64)
	res, err := d.Run(context.Background(), agent.Request{
		SessionID: "sess-bound", Cwd: tmp, Prompt: "continue",
		Approval: agent.ApprovalPolicy("never"),
	}, ev)
	if err != nil {
		t.Fatalf("resume with replay failed: %v (res=%+v)", err, res)
	}
	if res.SessionID != "sess-bound" || res.ExitCode != 0 {
		t.Fatalf("unexpected resumed result metadata: %+v", res)
	}
	if res.Final != "fresh" {
		t.Fatalf("resume Final must contain only current-turn output, got %q", res.Final)
	}
	sawFresh := false
	for len(ev) > 0 {
		e := <-ev
		if strings.Contains(e.Text, "old-history") || strings.Contains(e.Text, "old-thought") || e.Tool == "old-tool-1" {
			t.Fatalf("loaded-history replay leaked into current-turn events: %+v", e)
		}
		if e.Kind == agent.EventText && e.Text == "fresh" {
			sawFresh = true
		}
	}
	if !sawFresh {
		t.Fatal("current-turn text event was not forwarded")
	}
	if recs := readLogRecords(t, logPath); !hasMethod(recs, "session/load") {
		t.Fatal("resume did not send session/load")
	}
}

func TestACPDeclaredHostCapabilityAndApprovalBinding(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "wire.jsonl")
	if err := os.WriteFile(filepath.Join(tmp, "existing.txt"), []byte("hello fs"), 0o644); err != nil {
		t.Fatal(err)
	}

	var approvalIDs []string
	var mu sync.Mutex
	cb := func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
		mu.Lock()
		approvalIDs = append(approvalIDs, a.ID)
		mu.Unlock()
		if a.ID == "" || a.Policy != string(agent.ApprovalPolicy("ask")) {
			return a, errors.New("approval missing binding id or policy")
		}
		yes := true
		a.Answer = &yes
		return a, nil
	}

	d := newHelperDriver(t, "host-bridge", logPath, func(c *Config) {
		c.HostPolicy = agent.HostPolicy{
			ReadFiles:         true,
			WriteFiles:        true,
			Terminal:          false,
			RequestPermission: true,
			WritableRoots:     []string{tmp},
		}
		c.ApprovalPolicy = agent.ApprovalPolicy("ask")
		c.RequestApproval = cb
	})

	caps, err := d.Handshake(context.Background())
	if err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	// Run 全路径拒绝 approval=ask 并强制关闭 permission 通道，因此 Handshake 即使配置了
	// HostPolicy.RequestPermission=true 也不能宣称 IntermediateAsk。
	if caps.IntermediateAsk {
		t.Fatalf("Handshake must not advertise IntermediateAsk while Run rejects approval=ask, got %+v", caps)
	}

	// Run 不再接受 approval=ask（全部沙箱/ModeSandbox 组合均 fail-closed）；这里用显式 never
	// 验证宿主 fs 能力仍按 HostPolicy 工作，同时 Run 把 request-permission 通道关闭，permission 只能拒绝。
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: tmp, Prompt: "use host fs and permission", Approval: agent.ApprovalPolicy("never"),
	}, nil)
	if err != nil || res.Err != nil {
		t.Fatalf("Run host-bridge with explicit never failed: err=%v res=%+v", err, res)
	}

	recs := readLogRecords(t, logPath)
	foundInit := false
	for _, r := range recs {
		if r.Tag != "C2S" {
			continue
		}
		var m string
		_ = json.Unmarshal(r.Obj["method"], &m)
		if m == "initialize" {
			foundInit = true
			pm := paramsMap(r.Obj["params"])
			var cc struct {
				FS struct {
					ReadTextFile  bool `json:"readTextFile"`
					WriteTextFile bool `json:"writeTextFile"`
				} `json:"fs"`
				Terminal bool `json:"terminal"`
			}
			if err := json.Unmarshal(pm["clientCapabilities"], &cc); err != nil {
				t.Fatalf("parse clientCapabilities: %v (%s)", err, r.Raw)
			}
			if !cc.FS.ReadTextFile || !cc.FS.WriteTextFile || cc.Terminal {
				t.Fatalf("clientCapabilities mismatch with HostPolicy: %+v", cc)
			}
		}
	}
	if !foundInit {
		t.Fatal("initialize not sent")
	}

	var readOK, writeOK bool
	var permOutcomes []string
	for _, r := range recs {
		switch r.Tag {
		case "HOST-RESULT":
			if string(r.Obj["error"]) != "" && string(r.Obj["error"]) != "null" {
				t.Fatalf("host fs request failed: %s", r.Raw)
			}
			resRaw := r.Obj["result"]
			var m map[string]any
			_ = json.Unmarshal(resRaw, &m)
			if c, ok := m["content"].(string); ok && c == "hello fs" {
				readOK = true
			}
			if m != nil && len(m) == 0 {
				writeOK = true
			}
		case "PERM-RESULT":
			permOutcomes = append(permOutcomes, string(r.Obj["result"]))
		}
	}
	if !readOK || !writeOK {
		t.Fatalf("expected real read/write host execution, readOK=%v writeOK=%v", readOK, writeOK)
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "written-by-agent.txt")); err != nil || string(b) != "from-agent" {
		t.Fatalf("written file content mismatch: %q err=%v", b, err)
	}
	if len(permOutcomes) != 2 {
		t.Fatalf("expected two permission results under never, got %v", permOutcomes)
	}
	for _, p := range permOutcomes {
		if strings.Contains(p, "allow-") || !strings.Contains(p, "reject-1") {
			t.Fatalf("Run with never approval and disabled permission channel must reject, got %s", p)
		}
	}

	// approval=ask 在 Run 开始前 fail-closed：不得再发 session/new/host/permission 帧或调用回调。
	before := len(readLogRecords(t, logPath))
	askRes, askErr := d.Run(context.Background(), agent.Request{
		Cwd: tmp, Prompt: "ask must be refused", Approval: agent.ApprovalPolicy("ask"),
	}, nil)
	if !errors.Is(askErr, ErrApprovalUnsupported) || askRes.Err == nil || !errors.Is(askRes.Err, ErrApprovalUnsupported) {
		t.Fatalf("Run with approval=ask must be refused before session: err=%v res=%+v", askErr, askRes)
	}
	if after := len(readLogRecords(t, logPath)); after != before {
		t.Fatalf("refused ask Run wrote %d new log records", after-before)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(approvalIDs) != 0 {
		t.Fatalf("approval callback must not be called for never or refused ask, got %v", approvalIDs)
	}
}

func TestACPUnknownRequestOrUnsupportedHostFailsWithoutSuccess(t *testing.T) {
	h := NewHost(HostConfig{Policy: agent.HostPolicy{
		ReadFiles: false, WriteFiles: false, Terminal: false, RequestPermission: false,
	}})

	ctx := context.Background()
	calls := []struct {
		method string
		params string
	}{
		{"fs/read_text_file", `{"path":"x.txt"}`},
		{"fs/write_text_file", `{"path":"x.txt","content":"abc"}`},
		{"terminal/create", `{"command":"echo","args":["hi"]}`},
		{"terminal/output", `{"terminalId":"t1"}`},
		{"terminal/wait_for_exit", `{"terminalId":"t1"}`},
		{"terminal/kill", `{"terminalId":"t1"}`},
		{"terminal/release", `{"terminalId":"t1"}`},
		{"totally/unknown_method", `{}`},
	}
	for _, tc := range calls {
		res, herr := h.Handle(ctx, tc.method, json.RawMessage(tc.params))
		if herr == nil || herr.Code == 0 {
			t.Fatalf("%s with disabled capability must return HostError, got res=%v herr=%v", tc.method, res, herr)
		}
	}

	hRW := NewHost(HostConfig{Policy: agent.HostPolicy{ReadFiles: true, WriteFiles: true, Terminal: true, WritableRoots: []string{t.TempDir()}}})
	defer hRW.Close()
	for _, bad := range [][2]string{
		{"fs/write_text_file", `{"path":"a.txt"}`},
		{"fs/write_text_file", `{"content":"a"}`},
		{"fs/read_text_file", `{}`},
		{"fs/read_text_file", `{"path":"a","line":"bad"}`},
		{"terminal/create", `{"args":["a"]}`},
		{"terminal/output", `{}`},
	} {
		_, herr := hRW.Handle(ctx, bad[0], json.RawMessage(bad[1]))
		if herr == nil || herr.Code != -32602 {
			t.Fatalf("%s invalid params %s -> expected -32602 HostError, got %v", bad[0], bad[1], herr)
		}
	}

	cliEnd, srvEnd := net.Pipe()
	defer cliEnd.Close()
	defer srvEnd.Close()
	cli := NewClient(cliEnd, cliEnd)
	defer cli.Close()
	cli.SetRequestHandler(h.Handle)
	gotReply := make(chan []byte, 1)
	go func() {
		fr := agent.NewFrameReader(srvEnd, 0)
		for {
			b, err := fr.Next()
			if err != nil {
				return
			}
			obj := map[string]json.RawMessage{}
			_ = json.Unmarshal(b, &obj)
			var id any
			_ = json.Unmarshal(obj["id"], &id)
			if fmt.Sprint(id) == "99" {
				gotReply <- b
				return
			}
		}
	}()
	go func() {
		_, _ = srvEnd.Write([]byte(`{"jsonrpc":"2.0","id":99,"method":"fs/write_text_file","params":{"path":"x","content":"y"}}` + "\n"))
	}()
	select {
	case raw := <-gotReply:
		s := string(raw)
		if strings.Contains(s, `"result"`) || strings.Contains(s, `"success":true`) || !strings.Contains(s, `"error"`) {
			t.Fatalf("unsupported host method returned success wire payload: %s", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for wire error reply")
	}
}

func TestACPActionPlanKeepsUnknownDomains(t *testing.T) {
	root := t.TempDir()
	policy := agent.HostPolicy{ReadFiles: true, WriteFiles: true, Terminal: true, WritableRoots: []string{root}}

	unknownCases := []struct {
		method string
		args   string
	}{
		{"terminal/create", `{"command":"sh","args":["-c","cat a | grep b > out.txt"]}`},
		{"terminal/create", `{"command":"echo $HOME > $OUT"}`},
		{"unprofiled/tool", `{"target":"whatever","write":true}`},
		{"fs/write_text_file", `{"path":"../escape.txt","content":"x"}`},
		{"fs/write_text_file", `{"content":"missing path"}`},
	}
	for _, tc := range unknownCases {
		plan, _ := DescribeHostActionIn(policy, root, tc.method, json.RawMessage(tc.args))
		if plan.WriteKeys.Complete {
			t.Fatalf("%s %s: unknown write scope reported Complete=true", tc.method, tc.args)
		}
		if plan.WriteKeys.UnknownCause == "" {
			t.Fatalf("%s: UnknownCause must be non-empty when WriteKeys incomplete", tc.method)
		}
	}

	readArgs, _ := json.Marshal(map[string]string{"path": filepath.Join(root, "a.txt")})
	readPlan, _ := DescribeHostAction(policy, "fs/read_text_file", readArgs)
	if !readPlan.ReadKeys.Complete || len(readPlan.ReadKeys.Keys) != 1 || readPlan.ReadKeys.Keys[0].Kind != "path" {
		t.Fatalf("single file read should have 1 complete path read key: %+v", readPlan.ReadKeys)
	}
	if readPlan.WriteKeys.Complete != true || len(readPlan.WriteKeys.Keys) != 0 {
		t.Fatalf("pure read should have complete empty write keys: %+v", readPlan.WriteKeys)
	}

	writeArgs, _ := json.Marshal(map[string]string{"path": filepath.Join(root, "b.txt"), "content": "hi"})
	writePlan, _ := DescribeHostAction(policy, "fs/write_text_file", writeArgs)
	if !writePlan.WriteKeys.Complete || len(writePlan.WriteKeys.Keys) != 1 || writePlan.WriteKeys.Keys[0].Kind != "path" {
		t.Fatalf("single in-root file write should have 1 complete path write key: %+v", writePlan.WriteKeys)
	}
	if writePlan.Tool != "fs/write_text_file" {
		t.Fatalf("ActionPlan.Tool not recorded: %+v", writePlan)
	}
}

func TestACPCancelSendsNotificationAndReapsWithoutStopProof(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "cancel-wire.jsonl")
	d := newHelperDriver(t, "cancel-hang", logPath, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	runRes := make(chan error, 1)
	go func() {
		_, err := d.Run(ctx, agent.Request{Cwd: tmp, Prompt: "long running task", Approval: agent.ApprovalPolicy("never")}, nil)
		runRes <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(logPath); err == nil {
			recs := readLogRecords(t, logPath)
			if hasMethod(recs, "session/prompt") {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}

	facts, err := d.Cancel(context.Background(), "s-new-1")
	if err != nil {
		t.Fatalf("Cancel returned error: %v", err)
	}
	select {
	case <-runRes:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after Cancel")
	}

	recs := readLogRecords(t, logPath)
	cancelFound := false
	for _, r := range recs {
		var m string
		_ = json.Unmarshal(r.Obj["method"], &m)
		if m == "session/cancel" {
			cancelFound = true
			if _, hasID := r.Obj["id"]; hasID {
				t.Fatalf("session/cancel must be a notification without id: %s", r.Raw)
			}
		}
	}
	if !cancelFound {
		t.Fatal("session/cancel notification was not sent")
	}

	if !facts.ProcessTreeReaped || !facts.DeliveryReceipt {
		t.Fatalf("expected observed cancel delivery/reap facts, got %+v", facts)
	}
	if facts.ProvenStopped() {
		t.Fatal("session/cancel receipt or process exit must not prove tool/effect stop")
	}
	if len(facts.UnknownTools) == 0 || len(facts.UnknownEffects) == 0 || len(facts.ToolEvidence) != 0 || len(facts.EffectEvidence) != 0 {
		t.Fatalf("tool/effect stop must remain unknown without separate evidence: %+v", facts)
	}
	if facts.Requested {
		t.Fatalf("driver must not set StopFacts.Requested=true (engine intent only): %+v", facts)
	}
	last := d.LastStopFacts()
	if last.ProvenStopped() {
		t.Fatalf("LastStopFacts must not claim proven stop: %+v", last)
	}
}

func TestACPPermissionNeverDoesNotAutoApprove(t *testing.T) {
	root := t.TempDir()
	options := []map[string]any{
		{"optionId": "allow-once", "name": "Allow once", "kind": "allow_once"},
		{"optionId": "allow-always", "name": "Allow always", "kind": "allow_always"},
		{"optionId": "reject-once", "name": "Reject once", "kind": "reject_once"},
	}
	allowOnly := []map[string]any{options[0]}
	mkParams := func(opts []map[string]any) json.RawMessage {
		b, _ := json.Marshal(map[string]any{
			"sessionId": "s1",
			"toolCall":  map[string]any{"toolCallId": "tc-1", "title": "Bash", "kind": "execute", "rawInput": map[string]any{"command": "rm -rf /tmp/x"}},
			"options":   opts,
		})
		return b
	}
	outcomeIs := func(res any, wantKind string, wantOption string) bool {
		b, _ := json.Marshal(res)
		var out struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}
		_ = json.Unmarshal(b, &out)
		if out.Outcome.Outcome == "cancelled" && wantKind == "cancelled" {
			return true
		}
		return out.Outcome.Outcome == "selected" && (wantOption == "" || out.Outcome.OptionID == wantOption)
	}

	hNever := NewApprover(func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
		yes := true
		a.Answer = &yes
		return a, nil
	})
	res, herr := hNever.HandlePermission(context.Background(), agent.HostPolicy{RequestPermission: true, WritableRoots: []string{root}}, agent.ApprovalPolicy("never"), mkParams(options))
	if herr != nil || !outcomeIs(res, "selected", "reject-once") {
		t.Fatalf("never policy must select reject option, got res=%v herr=%v", res, herr)
	}
	res, _ = hNever.HandlePermission(context.Background(), agent.HostPolicy{RequestPermission: true}, agent.ApprovalPolicy("never"), mkParams(allowOnly))
	if !outcomeIs(res, "cancelled", "") {
		t.Fatalf("never policy with allow-only options must cancel, got %v", res)
	}

	res, _ = NewApprover(nil).HandlePermission(context.Background(), agent.HostPolicy{RequestPermission: false}, agent.ApprovalPolicy("ask"), mkParams(options))
	b, _ := json.Marshal(res)
	if strings.Contains(string(b), "allow-") {
		t.Fatalf("RequestPermission=false must never select allow option: %s", b)
	}

	for name, cb := range map[string]RequestApprovalFunc{
		"nil-callback": nil,
		"nil-answer": func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
			a.Answer = nil
			return a, nil
		},
		"mismatched-binding-id": func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
			yes := true
			return agent.Approval{ID: a.ID + "-tampered", Answer: &yes}, nil
		},
		"callback-error": func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
			return a, errors.New("user timeout")
		},
	} {
		ap := NewApprover(cb)
		res, _ := ap.HandlePermission(context.Background(), agent.HostPolicy{RequestPermission: true}, agent.ApprovalPolicy("ask"), mkParams(options))
		bb, _ := json.Marshal(res)
		if strings.Contains(string(bb), "allow-") {
			t.Fatalf("case %s: ask without valid answer must not allow, got %s", name, bb)
		}
		if !outcomeIs(res, "selected", "reject-once") && !outcomeIs(res, "cancelled", "") {
			t.Fatalf("case %s: expected reject or cancelled outcome, got %s", name, bb)
		}
	}

	id1 := NewApprovalID("tc1", "root-a", json.RawMessage(`{"a":1,"b":"x"}`))
	id2 := NewApprovalID("tc1", "root-a", json.RawMessage(`{ "b": "x", "a": 1 }`))
	id3 := NewApprovalID("tc1", "root-a", json.RawMessage(`{"a":2,"b":"x"}`))
	id4 := NewApprovalID("tc2", "root-a", json.RawMessage(`{"a":1,"b":"x"}`))
	id5 := NewApprovalID("tc1", "root-b", json.RawMessage(`{"a":1,"b":"x"}`))
	if id1 == "" || id1 != id2 {
		t.Fatalf("semantically identical params should yield same ApprovalID: %s vs %s", id1, id2)
	}
	if id1 == id3 || id1 == id4 || id1 == id5 {
		t.Fatalf("ApprovalID must change with toolCallId/params/scope: %s %s %s %s", id1, id3, id4, id5)
	}
}

func TestACPHostFilesystemEnforcesWritableRootsAndReadOnly(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "work")
	sibling := filepath.Join(tmp, "work-evil")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	targetIn := filepath.Join(root, "sub", "hello.txt")
	if err := os.MkdirAll(filepath.Dir(targetIn), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "line1\nline2\nline3\nline4\n"
	if err := os.WriteFile(targetIn, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	mkArgs := func(m map[string]any) json.RawMessage {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	ctx := context.Background()
	readOnly := NewHost(HostConfig{Policy: agent.HostPolicy{
		ReadFiles: true, WriteFiles: false, WritableRoots: []string{root},
	}})
	defer readOnly.Close()

	_, herr := readOnly.Handle(ctx, "fs/write_text_file", mkArgs(map[string]any{"path": filepath.Join(root, "nope.txt"), "content": "x"}))
	if herr == nil {
		t.Fatal("write must be rejected when WriteFiles=false")
	}
	if _, err := os.Stat(filepath.Join(root, "nope.txt")); !os.IsNotExist(err) {
		t.Fatal("rejected write actually created file")
	}

	res, herr := readOnly.Handle(ctx, "fs/read_text_file", mkArgs(map[string]any{"path": targetIn, "line": 2, "limit": 2}))
	if herr != nil {
		t.Fatalf("allowed read failed: %+v", herr)
	}
	var rm map[string]string
	b, _ := json.Marshal(res)
	_ = json.Unmarshal(b, &rm)
	if rm["content"] != "line2\nline3" {
		t.Fatalf("line/limit read mismatch: %q", rm["content"])
	}
	if _, herr := readOnly.Handle(ctx, "fs/read_text_file", mkArgs(map[string]any{"path": filepath.Join(root, "missing-xyz.txt")})); herr == nil {
		t.Fatal("nonexistent file read must return HostError")
	}
	noRead := NewHost(HostConfig{Policy: agent.HostPolicy{ReadFiles: false, WriteFiles: true, WritableRoots: []string{root}}})
	defer noRead.Close()
	if _, herr := noRead.Handle(ctx, "fs/read_text_file", mkArgs(map[string]any{"path": targetIn})); herr == nil {
		t.Fatal("read must fail when ReadFiles=false")
	}

	fullRW := NewHost(HostConfig{Policy: agent.HostPolicy{ReadFiles: true, WriteFiles: true, WritableRoots: []string{root}}})
	defer fullRW.Close()
	res, herr = fullRW.Handle(ctx, "fs/write_text_file", mkArgs(map[string]any{"path": targetIn, "content": "updated"}))
	if herr != nil || res == nil {
		t.Fatalf("valid in-root write failed: res=%v herr=%+v", res, herr)
	}
	if data, _ := os.ReadFile(targetIn); string(data) != "updated" {
		t.Fatalf("file content after write = %q", data)
	}

	escapePaths := []string{
		filepath.Join(root, "..", "outside-root.txt"),
		filepath.Join(sibling, "prefix-confuse.txt"),
		filepath.Join(tmp, "other.txt"),
	}
	for _, ep := range escapePaths {
		p, _ := json.Marshal(map[string]string{"path": ep, "content": "evil"})
		if _, herr := fullRW.Handle(ctx, "fs/write_text_file", p); herr == nil {
			t.Fatalf("write escaping WritableRoots must fail: %s", ep)
		}
		if _, err := os.Stat(ep); !os.IsNotExist(err) {
			t.Fatalf("escape write created file %s", ep)
		}
	}

	outsideDir := filepath.Join(tmp, "outside-secret")
	_ = os.MkdirAll(outsideDir, 0o755)
	_ = os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("secret"), 0o644)
	linkPath := filepath.Join(root, "link-out")
	if err := os.Symlink(outsideDir, linkPath); err == nil {
		p, _ := json.Marshal(map[string]string{"path": filepath.Join(linkPath, "secret.txt"), "content": "hacked"})
		if _, herr := fullRW.Handle(ctx, "fs/write_text_file", p); herr == nil {
			t.Fatal("symlink escape write must be rejected")
		}
	}
}

func TestACPTerminalHostLifecycleAndOutputBounds(t *testing.T) {
	root := t.TempDir()
	hOff := NewHost(HostConfig{Policy: agent.HostPolicy{Terminal: false, WritableRoots: []string{root}}})
	defer hOff.Close()
	for _, m := range []string{"terminal/create", "terminal/output", "terminal/wait_for_exit", "terminal/kill", "terminal/release"} {
		params := `{"terminalId":"t-1"}`
		if m == "terminal/create" {
			params = `{"command":"` + os.Args[0] + `"}`
		}
		if _, herr := hOff.Handle(context.Background(), m, json.RawMessage(params)); herr == nil {
			t.Fatalf("%s must fail when Terminal=false", m)
		}
	}

	h := NewHost(HostConfig{Policy: agent.HostPolicy{Terminal: true, WritableRoots: []string{root}}, MaxTerminalOutput: 4096})
	defer h.Close()
	ctx := context.Background()

	createParams, _ := json.Marshal(map[string]any{
		"command":         os.Args[0],
		"args":            []string{"-test.run=^$"},
		"cwd":             root,
		"outputByteLimit": 2048,
		"env": []map[string]string{
			{"name": "GO_ACP_TERMINAL_HELPER", "value": "1"},
			{"name": "GO_ACP_OUT_BYTES", "value": "65536"},
			{"name": "GO_ACP_SLEEP_MS", "value": "50"},
			{"name": "GO_ACP_EXIT_CODE", "value": "7"},
		},
	})
	res, herr := h.Handle(ctx, "terminal/create", createParams)
	if herr != nil {
		t.Fatalf("terminal/create failed: %+v", herr)
	}
	tid := extractTerminalID(t, res)
	if tid == "" {
		t.Fatalf("terminal/create missing terminalId: %v", res)
	}

	res, herr = h.Handle(ctx, "terminal/wait_for_exit", json.RawMessage(`{"terminalId":"`+tid+`"}`))
	if herr != nil {
		t.Fatalf("wait_for_exit failed: %+v", herr)
	}
	if code := extractExitCode(t, res); code != 7 {
		t.Fatalf("wait_for_exit exitCode = %d, want 7 (res=%v)", code, res)
	}

	res, herr = h.Handle(ctx, "terminal/output", json.RawMessage(`{"terminalId":"`+tid+`"}`))
	if herr != nil {
		t.Fatalf("terminal/output failed: %+v", herr)
	}
	b, _ := json.Marshal(res)
	om := map[string]json.RawMessage{}
	_ = json.Unmarshal(b, &om)
	var outStr string
	_ = json.Unmarshal(om["output"], &outStr)
	var trunc bool
	_ = json.Unmarshal(om["truncated"], &trunc)
	if outStr == "" || !trunc || len(outStr) > 2048 {
		t.Fatalf("output bounds/truncation wrong: len=%d truncated=%v raw=%s", len(outStr), trunc, b)
	}
	if code := extractExitCode(t, res); code != 7 {
		t.Fatalf("terminal/output exitStatus.exitCode = %d, want 7", code)
	}

	if _, herr := h.Handle(ctx, "terminal/release", json.RawMessage(`{"terminalId":"`+tid+`"}`)); herr != nil {
		t.Fatalf("release failed: %+v", herr)
	}
	if _, herr := h.Handle(ctx, "terminal/output", json.RawMessage(`{"terminalId":"`+tid+`"}`)); herr == nil {
		t.Fatal("output after release must fail with HostError")
	}

	for _, m := range []string{"terminal/output", "terminal/wait_for_exit", "terminal/kill", "terminal/release"} {
		if _, herr := h.Handle(ctx, m, json.RawMessage(`{"terminalId":"never-created"}`)); herr == nil {
			t.Fatalf("%s with unknown terminalId must return HostError", m)
		}
	}

	killCreate, _ := json.Marshal(map[string]any{
		"command": os.Args[0],
		"args":    []string{"-test.run=^$"},
		"cwd":     root,
		"env": []map[string]string{
			{"name": "GO_ACP_TERMINAL_HELPER", "value": "1"},
			{"name": "GO_ACP_OUT_BYTES", "value": "4"},
			{"name": "GO_ACP_SLEEP_MS", "value": "30000"},
		},
	})
	res, herr = h.Handle(ctx, "terminal/create", killCreate)
	if herr != nil {
		t.Fatalf("create long-lived failed: %+v", herr)
	}
	tid2 := extractTerminalID(t, res)
	if _, herr := h.Handle(ctx, "terminal/kill", json.RawMessage(`{"terminalId":"`+tid2+`"}`)); herr != nil {
		t.Fatalf("kill failed: %+v", herr)
	}
	waitCtx, wc := context.WithTimeout(context.Background(), 5*time.Second)
	defer wc()
	if _, herr := h.Handle(waitCtx, "terminal/wait_for_exit", json.RawMessage(`{"terminalId":"`+tid2+`"}`)); herr != nil {
		t.Fatalf("wait_for_exit after kill failed: %+v", herr)
	}
	_, _ = h.Handle(ctx, "terminal/release", json.RawMessage(`{"terminalId":"`+tid2+`"}`))

	outCwd, _ := json.Marshal(map[string]any{"command": os.Args[0], "cwd": t.TempDir()})
	if _, herr := h.Handle(ctx, "terminal/create", outCwd); herr == nil {
		t.Fatal("terminal/create outside WritableRoots must fail")
	}
}

func extractTerminalID(t *testing.T, v any) string {
	t.Helper()
	b, _ := json.Marshal(v)
	m := map[string]json.RawMessage{}
	_ = json.Unmarshal(b, &m)
	var id string
	_ = json.Unmarshal(m["terminalId"], &id)
	return id
}

func extractExitCode(t *testing.T, v any) int {
	t.Helper()
	b, _ := json.Marshal(v)
	m := map[string]json.RawMessage{}
	_ = json.Unmarshal(b, &m)
	es := map[string]json.RawMessage{}
	if err := json.Unmarshal(m["exitStatus"], &es); err != nil {
		t.Fatalf("missing exitStatus in %s", b)
	}
	var code int
	_ = json.Unmarshal(es["exitCode"], &code)
	return code
}

// ---------------------------------------------------------------------------
// Regression tests for independent review findings (non-TestACP prefix so the
// -list "^(TestACP)" check stays exactly 10 unique tests).
// ---------------------------------------------------------------------------

func TestRunEnforcesFrozenApprovalSandboxAndRolePrompt(t *testing.T) {
	t.Run("read-only-and-never-override-config-and-callback", func(t *testing.T) {
		tmp := t.TempDir()
		logPath := filepath.Join(tmp, "wire.jsonl")
		cbCalls := 0
		cb := func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
			cbCalls++
			yes := true
			a.Answer = &yes
			return a, nil
		}
		// Config 故意开到最大：WriteFiles=true、RequestPermission=true、Approval=ask + 自动批准回调。
		d := newHelperDriver(t, "host-bridge-never", logPath, func(c *Config) {
			c.HostPolicy = agent.HostPolicy{
				ReadFiles: true, WriteFiles: true, Terminal: false,
				RequestPermission: true, WritableRoots: []string{tmp},
			}
			c.ApprovalPolicy = agent.ApprovalPolicy("ask")
			c.RequestApproval = cb
		})

		res, err := d.Run(context.Background(), agent.Request{
			Cwd:      tmp,
			Prompt:   "user turn prompt",
			Sandbox:  agent.SandboxPolicy("read-only"),
			Approval: agent.ApprovalPolicy("never"),
			Role: agent.RoleSpec{
				Prompt:   "ROLE-SYSTEM-PROMPT-MARKER: you are reviewer",
				Sandbox:  agent.SandboxPolicy("workspace-write"), // req.Sandbox 优先
				Approval: agent.ApprovalPolicy("ask"),
			},
		}, nil)

		// 按 §7.2「不能映射只读沙箱则停止」：入口未声明强制沙箱时直接拒绝 Run（启动前/写入前拒绝）。
		if err == nil || !errors.Is(err, ErrSandboxUnsupported) {
			t.Fatalf("expected ErrSandboxUnsupported for read-only sandbox on non-sandboxed ACP entry, got res=%+v err=%v", res, err)
		}
		recs := readLogRecords(t, logPath)
		if hasMethod(recs, "session/new") || hasMethod(recs, "session/prompt") {
			t.Fatal("read-only sandbox must stop before starting session when sandbox unenforceable")
		}
	})

	t.Run("never-approval-overrides-ask-and-role-prompt-composed", func(t *testing.T) {
		tmp := t.TempDir()
		logPath := filepath.Join(tmp, "wire.jsonl")
		cbCalls := 0
		cb := func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
			cbCalls++
			yes := true
			a.Answer = &yes
			return a, nil
		}
		d := newHelperDriver(t, "host-bridge-never", logPath, func(c *Config) {
			c.HostPolicy = agent.HostPolicy{
				ReadFiles: true, WriteFiles: true, RequestPermission: true,
				WritableRoots: []string{tmp},
			}
			c.ApprovalPolicy = agent.ApprovalPolicy("ask")
			c.RequestApproval = cb
		})

		// req.Sandbox 为空按 HostPolicy 执行；req.Approval=never 必须覆盖 Config 的 ask。
		res, err := d.Run(context.Background(), agent.Request{
			Cwd: tmp, Prompt: "actual user prompt", Approval: agent.ApprovalPolicy("never"),
			Role: agent.RoleSpec{
				Prompt:   "ROLE-SYSTEM-PROMPT-MARKER",
				Approval: agent.ApprovalPolicy("ask"),
			},
		}, nil)
		if err != nil {
			t.Fatalf("Run failed: %v (res=%+v)", err, res)
		}
		if _, err := os.Stat(filepath.Join(tmp, "never-should-write.txt")); !os.IsNotExist(err) {
			t.Fatal("never policy run allowed file write to happen")
		}
		recs := readLogRecords(t, logPath)
		sawPermResult := false
		sawPromptLog := false
		for _, r := range recs {
			switch r.Tag {
			case "NEVER-WRITE-RESULT":
				t.Fatalf("never policy run attempted write after permission decision: %s", r.Raw)
			case "NEVER-PERM-RESULT":
				sawPermResult = true
				s := string(r.Obj["result"])
				if strings.Contains(s, "allow-") || !strings.Contains(s, "reject-1") {
					t.Fatalf("never policy must select reject-1, got %s", s)
				}
			case "SEEN-PROMPT":
				sawPromptLog = true
				s := string(r.Raw)
				roleIdx := strings.Index(s, "ROLE-SYSTEM-PROMPT-MARKER")
				userIdx := strings.Index(s, "actual user prompt")
				if roleIdx < 0 || userIdx < 0 || roleIdx > userIdx {
					t.Fatalf("prompt should contain role prompt before user prompt: %s", s)
				}
			}
		}
		if !sawPermResult || !sawPromptLog {
			t.Fatalf("missing permission or prompt evidence: perm=%v prompt=%v", sawPermResult, sawPromptLog)
		}
		if cbCalls != 0 {
			t.Fatalf("never policy must never invoke approval callback, got %d calls", cbCalls)
		}
	})
}

func TestHostLineLimitOverflowDoesNotPanic(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "lines.txt")
	if err := os.WriteFile(p, []byte("l1\nl2\nl3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := NewHost(HostConfig{Policy: agent.HostPolicy{ReadFiles: true, WritableRoots: []string{root}}})
	defer h.Close()

	for _, args := range []string{
		fmt.Sprintf(`{"path":%q,"line":2,"limit":%d}`, p, math.MaxInt),
		fmt.Sprintf(`{"path":%q,"line":1,"limit":%d}`, p, math.MaxInt),
	} {
		res, herr := h.Handle(context.Background(), "fs/read_text_file", json.RawMessage(args))
		if herr != nil {
			t.Fatalf("overflow limit returned error: %+v", herr)
		}
		b, _ := json.Marshal(res)
		var m map[string]string
		_ = json.Unmarshal(b, &m)
		if strings.TrimSpace(m["content"]) == "" {
			t.Fatalf("expected non-empty content for max limit, got %s", b)
		}
	}
	// limit=0 合法返回空内容
	zeroArgs, _ := json.Marshal(map[string]any{"path": p, "line": 1, "limit": 0})
	res, herr := h.Handle(context.Background(), "fs/read_text_file", zeroArgs)
	if herr != nil {
		t.Fatalf("limit=0 failed: %+v", herr)
	}
	b, _ := json.Marshal(res)
	if !strings.Contains(string(b), `"content":""`) {
		t.Fatalf("limit=0 expected empty content, got %s", b)
	}

	// 入站 handler panic 不能打崩测试进程，且对端收到 -32603 错误响应。
	c1, s1 := net.Pipe()
	defer c1.Close()
	defer s1.Close()
	cli := NewClient(c1, c1)
	defer cli.Close()
	cli.SetRequestHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *agent.HostError) {
		panic("intentional handler panic")
	})
	gotPanicReply := make(chan []byte, 1)
	go func() {
		fr := agent.NewFrameReader(s1, 0)
		b, err := fr.Next()
		if err == nil {
			gotPanicReply <- b
		}
	}()
	_, _ = s1.Write([]byte(`{"jsonrpc":"2.0","id":"panic-1","method":"boom","params":{}}` + "\n"))
	select {
	case raw := <-gotPanicReply:
		s := string(raw)
		if !strings.Contains(s, `-32603`) || strings.Contains(s, `"result"`) || !strings.Contains(s, `"panic-1"`) {
			t.Fatalf("panic recovery must reply -32603 with matching id, got %s", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("handler panic left peer hanging without error reply")
	}
}

func TestDriverCancelUnstartedAndSandboxRoleField(t *testing.T) {
	// 从未启动进程的 Cancel：ProcessTreeReaped=false、ClosedOutputs=false、DeliveryReceipt=false。
	d := NewDriver(Config{Command: []string{"nonexistent-binary-acp"}})
	facts, err := d.Cancel(context.Background(), "s-none")
	if err != nil {
		t.Fatalf("Cancel on idle driver returned error: %v", err)
	}
	if facts.ProcessTreeReaped || facts.ClosedOutputs || facts.DeliveryReceipt {
		t.Fatalf("idle Cancel must not report reaped/closed/delivered: %+v", facts)
	}

	// Role.Sandbox 单独给出（req.Sandbox 为空）也应触发沙箱拒绝。
	d2 := newHelperDriver(t, "caps-minimal", filepath.Join(t.TempDir(), "w.jsonl"), nil)
	res, err := d2.Run(context.Background(), agent.Request{
		Cwd:  t.TempDir(),
		Role: agent.RoleSpec{Sandbox: agent.SandboxPolicy("read-only")},
	}, nil)
	if err == nil || !errors.Is(err, ErrSandboxUnsupported) {
		t.Fatalf("Role.Sandbox=read-only must trigger ErrSandboxUnsupported, got %v (%+v)", err, res)
	}
}

func TestHostTerminalLimitCapAndKill(t *testing.T) {
	root := t.TempDir()
	h := NewHost(HostConfig{
		Policy:            agent.HostPolicy{Terminal: true, WritableRoots: []string{root}},
		MaxTerminalOutput: 1024, // 宿主硬上限 1 KiB
	})
	defer h.Close()
	ctx := context.Background()

	// 负数 OutputByteLimit -> -32602
	neg, _ := json.Marshal(map[string]any{"command": os.Args[0], "cwd": root, "outputByteLimit": -5})
	if _, herr := h.Handle(ctx, "terminal/create", neg); herr == nil || herr.Code != -32602 {
		t.Fatalf("negative outputByteLimit must be -32602, got %v", herr)
	}

	// 请求超大 OutputByteLimit，宿主仍按 maxOutput(1024) 截断。
	bigCreate, _ := json.Marshal(map[string]any{
		"command":         os.Args[0],
		"args":            []string{"-test.run=^$"},
		"cwd":             root,
		"outputByteLimit": 999999,
		"env": []map[string]string{
			{"name": "GO_ACP_TERMINAL_HELPER", "value": "1"},
			{"name": "GO_ACP_OUT_BYTES", "value": "65536"},
			{"name": "GO_ACP_EXIT_CODE", "value": "0"},
		},
	})
	res, herr := h.Handle(ctx, "terminal/create", bigCreate)
	if herr != nil {
		t.Fatalf("terminal/create failed: %+v", herr)
	}
	tid := extractTerminalID(t, res)
	_, _ = h.Handle(ctx, "terminal/wait_for_exit", json.RawMessage(`{"terminalId":"`+tid+`"}`))
	outRes, herr := h.Handle(ctx, "terminal/output", json.RawMessage(`{"terminalId":"`+tid+`"}`))
	if herr != nil {
		t.Fatalf("terminal/output failed: %+v", herr)
	}
	b, _ := json.Marshal(outRes)
	m := map[string]json.RawMessage{}
	_ = json.Unmarshal(b, &m)
	var s string
	_ = json.Unmarshal(m["output"], &s)
	if len(s) != 1024 {
		t.Fatalf("terminal output length = %d, want capped at host maxOutput 1024", len(s))
	}
	_, _ = h.Handle(ctx, "terminal/release", json.RawMessage(`{"terminalId":"`+tid+`"}`))
}

func TestDescribeHostActionMatchesRelativeExecutionPath(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	policy := agent.HostPolicy{ReadFiles: true, WriteFiles: true, WritableRoots: []string{root}}

	// 相对路径应基于 cwd 解析（而不是进程工作目录），与 Host 实际写路径一致。
	plan, _ := DescribeHostActionIn(policy, sub, "fs/write_text_file", json.RawMessage(`{"path":"out.txt","content":"hi"}`))
	if !plan.WriteKeys.Complete || len(plan.WriteKeys.Keys) != 1 {
		t.Fatalf("in-cwd relative write should be complete: %+v", plan.WriteKeys)
	}
	key := plan.WriteKeys.Keys[0]
	wantPath, _ := canonicalPath(filepath.Join(sub, "out.txt"))
	if key.Resource != wantPath || key.Identity != mustCanon(t, root) {
		t.Fatalf("DomainKey mismatch: got %+v, want Resource=%s Identity=%s", key, wantPath, root)
	}

	// Host 实际执行同 cwd 的相对路径写，确认落在同一规范路径。
	h := NewHost(HostConfig{Policy: policy, Cwd: sub})
	defer h.Close()
	if _, herr := h.Handle(context.Background(), "fs/write_text_file", json.RawMessage(`{"path":"out.txt","content":"hi"}`)); herr != nil {
		t.Fatalf("Host relative write failed: %+v", herr)
	}
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("expected written file at %s: %v", wantPath, err)
	}

	// 读根允许 cwd（即便 WritableRoots 为空）但不扩大写根。
	readPlan, _ := DescribeHostActionIn(agent.HostPolicy{ReadFiles: true}, sub, "fs/read_text_file", json.RawMessage(`{"path":"out.txt"}`))
	if !readPlan.ReadKeys.Complete {
		t.Fatalf("read within cwd should be complete even when WritableRoots empty: %+v", readPlan.ReadKeys)
	}
}

func mustCanon(t *testing.T, p string) string {
	t.Helper()
	c, err := canonicalPath(p)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDriverModelConfigOptionNegotiation(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "model-wire.jsonl")
	d := newHelperDriver(t, "load-and-events", logPath, func(c *Config) {
		c.Env = append(c.Env, "GO_ACP_MODEL_CONFIG=1")
	})
	res, err := d.Run(context.Background(), agent.Request{Cwd: tmp, Prompt: "hi", Model: "m-alt", Approval: agent.ApprovalPolicy("never")}, nil)
	if err != nil {
		t.Fatalf("Run with negotiated model failed: %v (res=%+v)", err, res)
	}
	if !d.Caps().ModelOverride {
		t.Fatal("ModelOverride should be true after configOptions model negotiated")
	}
	recs := readLogRecords(t, logPath)
	foundSetCfg := false
	for _, r := range recs {
		if r.Tag != "C2S" {
			continue
		}
		var m string
		_ = json.Unmarshal(r.Obj["method"], &m)
		if m == "session/set_config_option" {
			foundSetCfg = true
			pm := paramsMap(r.Obj["params"])
			if string(pm["configId"]) != `"model-config-1"` || string(pm["value"]) != `"m-alt"` {
				t.Fatalf("unexpected set_config_option params: %s", r.Raw)
			}
		}
		if m == "session/set_model" {
			t.Fatal("must not send legacy session/set_model")
		}
	}
	if !foundSetCfg {
		t.Fatal("session/set_config_option was not sent")
	}

	// 不在候选列表中的模型必须拒绝。
	_, err = d.Run(context.Background(), agent.Request{Cwd: tmp, Prompt: "hi", Model: "m-not-listed"}, nil)
	if err == nil {
		t.Fatal("model not in negotiated options must be rejected")
	}
}

func TestClientInvalidRequestAndPanicAndSetCloser(t *testing.T) {
	c1, s1 := net.Pipe()
	defer c1.Close()
	defer s1.Close()
	cli := NewClient(c1, c1)
	defer cli.Close()

	// 非字符串 method 且有 id -> -32600 Invalid Request
	got := make(chan []byte, 4)
	go func() {
		fr := agent.NewFrameReader(s1, 0)
		for {
			b, err := fr.Next()
			if err != nil {
				return
			}
			got <- b
		}
	}()
	_, _ = s1.Write([]byte(`{"jsonrpc":"2.0","id":"bad-1","method":123}` + "\n"))
	_, _ = s1.Write([]byte(`{"jsonrpc":"2.0","id":"bad-2"}` + "\n"))
	seen := map[string]bool{}
	timeout := time.After(3 * time.Second)
	for len(seen) < 2 {
		select {
		case raw := <-got:
			s := string(raw)
			if !strings.Contains(s, `"code":-32600`) {
				t.Fatalf("expected -32600 for invalid request, got %s", s)
			}
			if strings.Contains(s, "bad-1") {
				seen["bad-1"] = true
			}
			if strings.Contains(s, "bad-2") {
				seen["bad-2"] = true
			}
		case <-timeout:
			t.Fatalf("timeout waiting for invalid request errors, seen=%v", seen)
		}
	}
	cli.Close()

	// SetCloser 在 client 已关闭时立即关闭传入的 closer。
	closedCalled := make(chan struct{}, 1)
	cli.SetCloser(closerFunc(func() error {
		closedCalled <- struct{}{}
		return nil
	}))
	select {
	case <-closedCalled:
	case <-time.After(time.Second):
		t.Fatal("SetCloser after Close did not close underlying resource")
	}
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

func TestRunEventQueueDoesNotBlockReadLoop(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "flood-wire.jsonl")
	if err := os.WriteFile(filepath.Join(tmp, "flood.txt"), []byte("flood-host-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	// ev 传入无人消费的 channel（容量仅 1），readLoop 也必须能继续处理宿主 fs 请求和 prompt 回复。
	ev := make(chan agent.Event, 1)
	d := newHelperDriver(t, "flood", logPath, func(c *Config) {
		c.HostPolicy = agent.HostPolicy{ReadFiles: true, WritableRoots: []string{tmp}}
		c.Env = append(c.Env, "GO_ACP_TEST_ROOT="+tmp)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := d.Run(ctx, agent.Request{Cwd: tmp, Prompt: "flood", Approval: agent.ApprovalPolicy("never")}, ev)
	if err != nil {
		t.Fatalf("Run with congested ev channel failed: %v (res=%+v)", err, res)
	}
	recs := readLogRecords(t, logPath)
	foundHostResult := false
	for _, r := range recs {
		if r.Tag == "FLOOD-HOST-RESULT" && strings.Contains(string(r.Raw), "flood-host-ok") {
			foundHostResult = true
		}
	}
	if !foundHostResult {
		t.Fatal("readLoop blocked on congested ev channel and failed to serve fs/read_text_file")
	}
}
