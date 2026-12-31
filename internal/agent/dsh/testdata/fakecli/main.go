// Command fakecli is a controlled local dsh stand-in used only by unit tests.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var mu sync.Mutex
var seq int

func record(args []string, stdinData []byte) {
	dir := os.Getenv("COAGENTS_FAKE_DSH_RECORD")
	if dir == "" {
		return
	}
	mu.Lock()
	seq++
	id := seq
	mu.Unlock()
	wd, _ := os.Getwd()
	data := fmt.Sprintf("cwd=%s\nargv=%s\n", wd, strings.Join(args, "\x00"))
	base := fmt.Sprintf("call-%d-%d", time.Now().UnixNano(), id)
	_ = os.WriteFile(filepath.Join(dir, base+".txt"), []byte(data), 0o600)
	if stdinData != nil {
		_ = os.WriteFile(filepath.Join(dir, base+".stdin"), stdinData, 0o600)
	}
}

func main() {
	args := os.Args[1:]
	isVersion, isHelp := false, false
	for _, a := range args {
		if a == "--version" || a == "-V" {
			isVersion = true
		}
		if a == "--help" || a == "-h" {
			isHelp = true
		}
	}
	if isVersion {
		record(args, nil)
		fmt.Println("0.3.0-rc.4")
		return
	}
	if isHelp {
		record(args, nil)
		helpFile := os.Getenv("COAGENTS_FAKE_DSH_HELP")
		// 只有显式 --help 才是帮助；任务参数 "-" 或 prompt 内容不触发 help。
		headlessHelp := false
		for i, a := range args {
			if a == "headless" || (a == "--profile" && i+1 < len(args) && args[i+1] == "headless") {
				headlessHelp = true
				if hf := os.Getenv("COAGENTS_FAKE_DSH_HEADLESS_HELP"); hf != "" {
					helpFile = hf
				}
			}
		}
		// 仅测试用：模拟 fresh 冷启动 headless help 慢（如真实 10.7s）；不延迟 --version / 顶层 --help。
		if headlessHelp {
			if raw := os.Getenv("COAGENTS_FAKE_DSH_HEADLESS_HELP_DELAY"); raw != "" {
				if d, err := time.ParseDuration(raw); err == nil {
					time.Sleep(d)
				}
			}
		}
		b, _ := os.ReadFile(helpFile)
		os.Stdout.Write(b)
		return
	}

	var stdinData []byte
	if len(args) > 0 && args[len(args)-1] == "-" {
		stdinData, _ = io.ReadAll(os.Stdin)
	}
	record(args, stdinData)

	// JSONStream=false 降级测试模式：输出纯文本最终答案。
	if os.Getenv("COAGENTS_FAKE_DSH_PLAIN") == "1" {
		fmt.Println("plain final answer")
		return
	}

	switch os.Getenv("COAGENTS_FAKE_DSH_MODE") {
	case "events":
		fmt.Println(`{"type":"session","session_id":"sess-123"}`)
		fmt.Println(`{"type":"status","text":"running"}`)
		if os.Getenv("COAGENTS_FAKE_DSH_LARGE") == "1" {
			big := strings.Repeat("长", 70000)
			b, _ := json.Marshal(map[string]any{"type": "text", "text": big})
			fmt.Println(string(b))
		}
		fmt.Println(`{"type":"thinking","content":"let me think"}`)
		fmt.Println(`{"type":"tool_call","callId":"c1","tool":"bash","input":{"command":"go test"}}`)
		fmt.Println(`{"type":"tool_result","callId":"c1","status":"ok","result":"ok"}`)
		fmt.Println(`{"type":"text","text":"hello","truncated":true}`)
		fmt.Println(`{"type":"plan","content":"step 1"}`)
		fmt.Println(`{"type":"error","message":"nonfatal notice"}`)
		fmt.Println("plain non-json diagnostic line")
		fmt.Println(`{"type":"final","text":"done!"}`)
	case "echo-stdin":
		sid := "sess-stdin"
		for i, a := range args {
			if a == "--session-id" && i+1 < len(args) {
				sid = args[i+1]
			}
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"type": "session", "session_id": sid})
		b, _ := json.Marshal(map[string]any{"type": "final", "text": string(stdinData)})
		fmt.Println(string(b))
	case "exit-nonzero":
		fmt.Println(`{"type":"session","session_id":"sess-1"}`)
		fmt.Println(`{"type":"final","text":"partial answer"}`)
		fmt.Fprintln(os.Stderr, "boom: upstream tool failed")
		os.Exit(7)
	case "resume-session-mismatch":
		fmt.Println(`{"type":"session","session_id":"sess-DIFFERENT"}`)
		fmt.Println(`{"type":"final","text":"wrong session answer"}`)
		os.Exit(1)
	case "resume-auth-fail":
		fmt.Fprintln(os.Stderr, "error: session not found or authentication failed; token expired")
		os.Exit(1)
	case "resume-error-msg-no-code":
		fmt.Println(`{"type":"error","message":"quota exhausted for this account"}`)
		os.Exit(1)
	case "resume-structured-expired":
		fmt.Println(`{"type":"error","code":"session_not_found","message":"session gone","session_id":"sess-old"}`)
		os.Exit(1)
	case "resume-structured-expired-exit0":
		fmt.Println(`{"type":"error","code":"session_not_found","message":"session gone","session_id":"sess-old"}`)
		os.Exit(0)
	case "resume-nested-code":
		fmt.Println(`{"type":"error","error":{"code":"session_not_found","message":"nested"},"session_id":"sess-old"}`)
		os.Exit(1)
	case "resume-new-session-no-sessionid":
		// 新会话请求（非 resume）即使收到 session_not_found 也不应归类为会话过期。
		fmt.Println(`{"type":"error","code":"session_not_found","message":"session gone"}`)
		os.Exit(1)
	case "resume-tool-code":
		fmt.Println(`{"type":"session","session_id":"sess-old"}`)
		fmt.Println(`{"type":"tool_result","callId":"c1","code":"session_not_found","status":"error","result":"tool failed"}`)
		os.Exit(1)
	case "resume-ok":
		fmt.Println(`{"type":"session","session_id":"sess-old"}`)
		fmt.Println(`{"type":"final","text":"resumed"}`)
	case "resume-real-nocode":
		// 真实 0.3.0-rc.4 对未知 session 的实际输出：无顶层 code 的 error message + exit 1。
		fmt.Println(`{"type":"error","message":"session \"sess-old\" does not exist; omit --session-id to start a new Session"}`)
		fmt.Fprintln(os.Stderr, `dsh: session_not_found: session "sess-old" does not exist`)
		os.Exit(1)
	case "hang":
		time.Sleep(30 * time.Second)
	}
}
