package proc

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"
)

// LimitError 表示观测超出保留上限；观测不完整不等于对端已停止。
type LimitError struct{ Limit int }

func (e *LimitError) Error() string {
	return fmt.Sprintf("stream exceeds %d bytes; observation incomplete", e.Limit)
}

// Line 是一行记录字节（不含换行）与未消费余下流；连续调用应把上一行 Remainder 传给下一次 ReadLine。
type Line struct {
	Bytes     []byte
	Remainder io.Reader
}

type remainderReader struct {
	br *bufio.Reader
}

func (r *remainderReader) Read(p []byte) (int, error) { return r.br.Read(p) }

// ReadLine 读取一行（不受 64 KiB Scanner 上限限制），超出 limit 时返回 *LimitError 并排空当前行。
func ReadLine(r io.Reader, limit int) (Line, error) {
	br, ok := r.(*remainderReader)
	if !ok {
		br = &remainderReader{br: bufio.NewReaderSize(r, 32*1024)}
	}
	var out []byte
	overflow := false
	for {
		chunk, err := br.br.ReadSlice('\n')
		out = append(out, chunk...)
		if err == nil || errors.Is(err, io.EOF) {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return Line{}, err
		}
	}
	trim := bytes.TrimSuffix(out, []byte{'\n'})
	trim = bytes.TrimSuffix(trim, []byte{'\r'})
	if len(trim) > limit {
		overflow = true
	}
	if overflow {
		return Line{Remainder: br}, &LimitError{Limit: limit}
	}
	return Line{Bytes: append([]byte(nil), trim...), Remainder: br}, nil
}

// Capture 是单条流的有界保留缓冲。溢出只记录 LimitErr，仍持续排空底层管道。
type Capture struct {
	mu       sync.Mutex
	Limit    int
	Data     []byte
	LimitErr error
}

// Write 写入捕获；超出 Limit 的部分丢弃并记录 LimitErr，但向 io.Copy 返回完整长度。
func (c *Capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	left := c.Limit - len(c.Data)
	if left > 0 {
		c.Data = append(c.Data, p[:min(len(p), left)]...)
	}
	if len(p) > left && c.LimitErr == nil {
		c.LimitErr = &LimitError{Limit: c.Limit}
	}
	return len(p), nil
}

// StreamOutput 是一次执行独立的 stdout 与 stderr 捕获结果。
type StreamOutput struct {
	Stdout Capture
	Stderr Capture
}

func (c *Capture) clone() Capture {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Capture{Limit: c.Limit, Data: append([]byte(nil), c.Data...), LimitErr: c.LimitErr}
}

func (s *StreamOutput) snapshot() StreamOutput {
	return StreamOutput{Stdout: s.Stdout.clone(), Stderr: s.Stderr.clone()}
}

// NewBoundedOutput 创建独立有界的 stdout/stderr 缓冲。
func NewBoundedOutput(limit int) *StreamOutput {
	return &StreamOutput{Stdout: Capture{Limit: limit}, Stderr: Capture{Limit: limit}}
}
