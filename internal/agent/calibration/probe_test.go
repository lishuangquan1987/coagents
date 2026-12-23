package calibration

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestRedactRemovesCredentialsAndHome(t *testing.T) {
	home := `C:\Users\alice`
	raw := []byte(`{
  "jsonrpc": "2.0",
  "id": 7,
  "method": "session/prompt",
  "params": {
    "cwd": "C:\\Users\\alice\\work\\proj",
    "posixCwd": "C:/Users/alice/work/proj",
    "authorization": "Bearer sk-live-secret-123",
    "headers": {
      "X-Api-Key": "ak-secret-456",
      "X-Auth-Token": "x-auth-secret-111",
      "X-Access-Token": "x-access-secret-222",
      "X-Refresh-Token": "x-refresh-secret-333",
      "X-Session-Token": "x-session-secret-444",
      "authToken": "auth-secret-555",
      "Cookie": "session=abcdef",
      "Set-Cookie": "sid=xyz; HttpOnly",
      "access_token": "tok-secret-789",
      "clientSecret": "shh-secret",
      "password": "p@ssw0rd"
    },
    "tokenCount": 1234,
    "maxTokens": 4096,
    "totalTokens": 5678,
    "note": "普通用户目录 C:\\Users\\alice 与认证头 Authorization: Bearer inline-token-value 都要处理"
  }
}`)
	out := RedactFrame(raw, home)

	for _, secret := range []string{
		"sk-live-secret-123", "ak-secret-456", "session=abcdef", "sid=xyz",
		"x-auth-secret-111", "x-access-secret-222", "x-refresh-secret-333", "x-session-secret-444", "auth-secret-555",
		"tok-secret-789", "shh-secret", "p@ssw0rd", "inline-token-value",
	} {
		if bytes.Contains(out, []byte(secret)) {
			t.Fatalf("脱敏结果仍泄漏秘密 %q: %s", secret, out)
		}
	}
	for _, h := range []string{`C:\Users\alice`, "C:/Users/alice", `C:\\Users\\alice`} {
		if strings.Contains(string(out), h) {
			t.Fatalf("脱敏结果仍包含主目录 %q: %s", h, out)
		}
	}
	if !strings.Contains(string(out), "<HOME>") {
		t.Fatalf("脱敏结果应以 <HOME> 替代主目录: %s", string(out))
	}

	var decoded map[string]any
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("JSON 脱敏后必须仍为合法 JSON: %v\n%s", err, out)
	}
	if decoded["method"] != "session/prompt" || decoded["id"] != float64(7) {
		t.Fatalf("协议 method/id 语义字段不得被篡改: %v", decoded)
	}
	params := decoded["params"].(map[string]any)
	if params["authorization"] != "<REDACTED>" {
		t.Fatalf("authorization 值应被替换为 <REDACTED>: %v", params["authorization"])
	}
	if !strings.Contains(params["cwd"].(string), "<HOME>") {
		t.Fatalf("cwd 中主目录应替换为 <HOME>: %v", params["cwd"])
	}
	for _, keepKey := range []string{"tokenCount", "maxTokens", "totalTokens"} {
		if params[keepKey] == "<REDACTED>" || params[keepKey] == nil {
			t.Fatalf("普通计数键 %s 不得被脱敏: %v", keepKey, params[keepKey])
		}
	}
	headers := params["headers"].(map[string]any)
	for _, hk := range []string{"X-Auth-Token", "X-Access-Token", "X-Refresh-Token", "X-Session-Token", "authToken"} {
		if headers[hk] != "<REDACTED>" {
			t.Fatalf("认证头 %s 应脱敏为 <REDACTED>: %v", hk, headers[hk])
		}
	}

	// 非 JSON 的 HTTP header 行也必须脱敏，同时保留其它行结构。
	httpRaw := []byte("POST /v1/messages HTTP/1.1\r\nAuthorization: Bearer raw-http-token\r\nApi-Key: raw-api-key\r\nContent-Type: application/json\r\n\r\n{\"ok\":true}")
	httpOut := string(RedactFrame(httpRaw, home))
	if strings.Contains(httpOut, "raw-http-token") || strings.Contains(httpOut, "raw-api-key") {
		t.Fatalf("HTTP header 认证值未清除: %s", httpOut)
	}
	if !strings.Contains(httpOut, "Content-Type: application/json") || !strings.Contains(httpOut, `"ok":true`) {
		t.Fatalf("非认证 header 与正文结构应保留: %s", httpOut)
	}
}

func TestRedactPreservesLargeIDAndInlineAuth(t *testing.T) {
	// > 2^53 的 JSON-RPC 整数 id 不得因 float64 转换丢精度。
	raw := []byte(`{"jsonrpc":"2.0","id":9007199254740993,"method":"x"}`)
	out := string(RedactFrame(raw, `C:\Users\alice`))
	if !strings.Contains(out, "9007199254740993") {
		t.Fatalf("大整数 id 精度丢失: %s", out)
	}

	// 非整段 JSON 的内嵌 Authorization（不在行首）也必须清理。
	text := "note: request failed with Authorization: Bearer inline-leaked-token here and X-Auth-Token: tok-inline-999 end"
	red := string(RedactFrame([]byte(text), `C:\Users\alice`))
	if strings.Contains(red, "inline-leaked-token") || strings.Contains(red, "tok-inline-999") {
		t.Fatalf("非行首内嵌认证头未脱敏: %s", red)
	}
}

func TestRedactFramePreservesEscapedQuotesInJSON(t *testing.T) {
	raw := []byte(`{"jsonrpc":"2.0","id":7,"params":{"text":"prefix Authorization: Bearer secret-tok-123\" , \"other\":\"keep\""}}`)
	out := RedactFrame(raw, "")
	if !json.Valid(out) {
		t.Fatalf("RedactFrame produced invalid JSON: %s", out)
	}
	if bytes.Contains(out, []byte("secret-tok-123")) {
		t.Fatalf("secret survived redaction: %s", out)
	}
}
