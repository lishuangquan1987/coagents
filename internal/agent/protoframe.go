package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// DefaultFrameLimit 是单帧默认上限（16 MiB），防止对端声明超大长度耗尽内存。
const DefaultFrameLimit = 16 << 20

// FrameReader 串行读取 ACP stdio 帧：同时兼容 LSP 风格 Content-Length 头和纯换行 JSONL，
// 供同一测试夹具或不同 ACP 入口使用。它不假设 64 KiB 扫描上限，但拒绝超过 maxLen 的单帧。
type FrameReader struct {
	r      *bufioReader
	maxLen int
	used   bool
}

type bufioReader struct {
	buf    []byte
	r      io.Reader
	err    error
	maxLen int
}

func newBufReader(r io.Reader, maxLen int) *bufioReader {
	initial := 64 * 1024
	if maxLen > 0 && maxLen+1 < initial {
		initial = maxLen + 1
	}
	if initial < 4096 {
		initial = 4096
	}
	return &bufioReader{r: r, buf: make([]byte, 0, initial), maxLen: maxLen}
}

func (b *bufioReader) fill() bool {
	if b.err != nil {
		return false
	}
	readSize := 4096
	if b.maxLen > 0 && b.maxLen+1-len(b.buf) < readSize {
		readSize = b.maxLen + 1 - len(b.buf)
		if readSize <= 0 {
			return false
		}
	}
	if cap(b.buf)-len(b.buf) < readSize {
		newCap := cap(b.buf)*2 + 4096
		if b.maxLen > 0 && newCap > b.maxLen+1 {
			newCap = b.maxLen + 1
		}
		if newCap < len(b.buf)+readSize {
			newCap = len(b.buf) + readSize
		}
		nb := make([]byte, len(b.buf), newCap)
		copy(nb, b.buf)
		b.buf = nb
	}
	tmp := make([]byte, readSize)
	n, err := b.r.Read(tmp)
	if n > 0 {
		b.buf = append(b.buf, tmp[:n]...)
	}
	if err != nil {
		b.err = err
	}
	return n > 0
}

func (b *bufioReader) readLine() ([]byte, error) {
	for {
		if i := bytes.IndexByte(b.buf, '\n'); i >= 0 {
			if b.maxLen > 0 && i > b.maxLen {
				return nil, fmt.Errorf("line exceeds limit %d", b.maxLen)
			}
			line := make([]byte, i)
			copy(line, b.buf[:i])
			b.buf = append([]byte(nil), b.buf[i+1:]...)
			return line, nil
		}
		// 无换行且累计字节已超过上限时立即停止扩容读取，防止超大单行耗尽内存。
		if b.maxLen > 0 && len(b.buf) > b.maxLen {
			return nil, fmt.Errorf("line exceeds limit %d", b.maxLen)
		}
		if b.err != nil {
			if len(b.buf) > 0 {
				line := b.buf
				b.buf = nil
				if errors.Is(b.err, io.EOF) {
					return line, io.ErrUnexpectedEOF
				}
				return nil, b.err
			}
			return nil, b.err
		}
		if !b.fill() {
			if b.err != nil {
				return nil, b.err
			}
			return nil, io.EOF
		}
	}
}

func (b *bufioReader) readExact(n int) ([]byte, error) {
	for len(b.buf) < n {
		if b.err != nil {
			return nil, io.ErrUnexpectedEOF
		}
		if !b.fill() {
			return nil, io.ErrUnexpectedEOF
		}
	}
	out := make([]byte, n)
	copy(out, b.buf[:n])
	b.buf = append([]byte(nil), b.buf[n:]...)
	return out, nil
}

func (b *bufioReader) skipBlank() error {
	for {
		for len(b.buf) > 0 && (b.buf[0] == '\r' || b.buf[0] == '\n' || b.buf[0] == ' ' || b.buf[0] == '\t') {
			b.buf = b.buf[1:]
		}
		if len(b.buf) > 0 {
			return nil
		}
		if b.err != nil {
			return b.err
		}
		if !b.fill() && b.err != nil {
			return b.err
		}
	}
}

// NewFrameReader 创建带单帧字节上限的读取器；maxLen<=0 时使用 DefaultFrameLimit。
func NewFrameReader(r io.Reader, maxLen int) *FrameReader {
	if maxLen <= 0 {
		maxLen = DefaultFrameLimit
	}
	return &FrameReader{r: newBufReader(r, maxLen), maxLen: maxLen}
}

// Next 返回下一帧的完整 JSON 字节（已去除帧尾换行和 Content-Length 头）。
func (f *FrameReader) Next() ([]byte, error) {
	if err := f.r.skipBlank(); err != nil {
		return nil, err
	}
	f.used = true
	// 若首行是 Content-Length 头则按 LSP 帧读取；否则把第一行作为换行 JSON。
	first, err := f.r.readLine()
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(first))
	if strings.HasPrefix(strings.ToLower(trimmed), "content-length:") {
		contentLen := -1
		for {
			line := strings.TrimSpace(strings.TrimRight(string(first), "\r\n"))
			if line == "" {
				break
			}
			parts := strings.SplitN(line, ":", 2)
			if len(parts) != 2 {
				return nil, fmt.Errorf("invalid frame header %q", line)
			}
			switch strings.ToLower(strings.TrimSpace(parts[0])) {
			case "content-length":
				n, err := strconv.Atoi(strings.TrimSpace(parts[1]))
				if err != nil || n < 0 {
					return nil, fmt.Errorf("invalid content-length %q", parts[1])
				}
				if n > f.maxLen {
					return nil, fmt.Errorf("frame exceeds limit %d: %d", f.maxLen, n)
				}
				contentLen = n
			case "content-type":
				// 元数据不影响 JSON-RPC 正文。
			default:
				return nil, fmt.Errorf("unsupported frame header %q", parts[0])
			}
			first, err = f.r.readLine()
			if err != nil {
				return nil, fmt.Errorf("incomplete frame header: %w", err)
			}
		}
		if contentLen < 0 {
			return nil, errors.New("missing Content-Length header")
		}
		body, err := f.r.readExact(contentLen)
		if err != nil {
			return nil, fmt.Errorf("read frame body: %w", err)
		}
		if !json.Valid(body) {
			return nil, errors.New("frame body is not valid JSON")
		}
		return body, nil
	}
	if len(trimmed) > f.maxLen {
		return nil, fmt.Errorf("line frame exceeds limit %d", f.maxLen)
	}
	// 非头 JSONL：累计读到换行或 EOF，并检查累计上限。
	buf := append([]byte(nil), bytes.TrimSpace(first)...)
	for !json.Valid(buf) {
		if len(buf) > f.maxLen {
			return nil, fmt.Errorf("line frame exceeds limit %d", f.maxLen)
		}
		line, err := f.r.readLine()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				if len(bytes.TrimSpace(buf)) == 0 {
					return nil, io.EOF
				}
			}
			return nil, err
		}
		buf = append(buf, ' ')
		buf = append(buf, bytes.TrimSpace(line)...)
	}
	return buf, nil
}

// WriteJSONLine 校验 payload 是合法 JSON 后，以紧凑换行 JSON 帧写入 w。
func WriteJSONLine(w io.Writer, payload []byte) error {
	if !json.Valid(payload) {
		return errors.New("refuse to write invalid JSON frame")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, payload); err != nil {
		return fmt.Errorf("compact JSON frame: %w", err)
	}
	out := append(compact.Bytes(), '\n')
	_, err := w.Write(out)
	return err
}
