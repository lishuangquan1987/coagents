package agent_test

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"coagents/internal/agent"
)

func TestProtoFrameLargeLineAndContentLength(t *testing.T) {
	big := `{"jsonrpc":"2.0","id":1,"method":"echo","params":{"text":"` + strings.Repeat("甲", 400_000) + `"}}`
	payload := []byte(big)
	stream := "Content-Length: " + itoa(len(payload)) + "\r\nContent-Type: application/json\r\n\r\n" + string(payload) + "\n" + string(payload) + "\n"

	r := agent.NewFrameReader(strings.NewReader(stream), 4<<20)
	got1, err := r.Next()
	if err != nil || !bytes.Equal(got1, payload) {
		t.Fatalf("content-length frame mismatch: len=%d err=%v", len(got1), err)
	}
	got2, err := r.Next()
	if err != nil || !bytes.Equal(got2, payload) {
		t.Fatalf("newline frame mismatch: len=%d err=%v", len(got2), err)
	}
	got3, err := r.Next()
	if !errors.Is(err, io.EOF) || len(got3) != 0 {
		t.Fatalf("expected clean EOF after third frame, got len=%d err=%v", len(got3), err)
	}
}

func TestProtoFrameLimitAndInvalidHeader(t *testing.T) {
	r := agent.NewFrameReader(strings.NewReader(`{"pad":"`+strings.Repeat("x", 1000)+`"}`+"\n"), 128)
	if _, err := r.Next(); err == nil {
		t.Fatal("oversized line accepted")
	}

	h := agent.NewFrameReader(strings.NewReader("Content-Length: -5\r\n\r\n{}"), 4096)
	if _, err := h.Next(); err == nil {
		t.Fatal("negative content length accepted")
	}
}

func TestProtoFrameWriteIsValidJSONLine(t *testing.T) {
	var buf bytes.Buffer
	if err := agent.WriteJSONLine(&buf, []byte(`{ "a" : 1 }`)); err != nil {
		t.Fatal(err)
	}
	if buf.String() != `{"a":1}`+"\n" {
		t.Fatalf("unexpected wire bytes: %q", buf.String())
	}
	if err := agent.WriteJSONLine(&buf, []byte(`{broken`)); err == nil {
		t.Fatal("invalid JSON written to wire")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
