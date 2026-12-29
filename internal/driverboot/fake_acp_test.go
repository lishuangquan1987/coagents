package driverboot

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)

// runFakeDriverbootACPAgent 仅由 TestMain 在 DRIVERBOOT_FAKE_ACP=1 时调用。
// 它支持 ProbeCandidate 对内置 Reasonix 的 --version / acp --help 只读探测，
// 并在被 acp.Driver.Handshake 作为子进程启动时对 initialize 返回最小合法回执。
func runFakeDriverbootACPAgent() int {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--version":
			fmt.Println("reasonix v9.9.9")
			return 0
		case "acp":
			if len(os.Args) > 2 && os.Args[2] == "--help" {
				fmt.Fprintln(os.Stderr, "Usage of acp:")
				fmt.Fprintln(os.Stderr, "  -model string")
				return 2
			}
		}
	}
	if os.Getenv("DRIVERBOOT_FAKE_ACP_FAIL") == "1" {
		return 1
	}
	sc := bufio.NewScanner(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		if req.Method == "initialize" {
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]any{"name": "reasonix", "version": "v9.9.9"},
					"agentCapabilities": map[string]any{
						"loadSession":         true,
						"sessionCapabilities": map[string]any{"resume": map[string]any{}},
					},
					"authMethods": []any{},
				},
			})
		}
	}
	return 0
}
