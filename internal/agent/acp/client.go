package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"

	"coagents/internal/agent"
)

// JSON-RPC 2.0 与宿主错误码。
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
	CodeUnsupported    = -32000
)

// RPCError 是对端返回的 JSON-RPC error 对象。
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("json-rpc error %d: %s", e.Code, e.Message)
}

// RequestHandler 处理对端主动发来的 JSON-RPC 请求。
// 返回 *agent.HostError 非 nil 时线上只写 error 对象，绝不附带 result。
type RequestHandler func(ctx context.Context, method string, params json.RawMessage) (any, *agent.HostError)

type rpcReply struct {
	result json.RawMessage
	err    error
}

// Client 是 JSON-RPC 2.0 双向客户端；读循环单 goroutine 保证通知有序，
// 写端用 writeMu 串行化并复用 agent.WriteJSONLine 帧格式。
type Client struct {
	r io.Reader
	w io.Writer

	writeMu sync.Mutex

	mu       sync.Mutex
	pending  map[string]chan rpcReply
	closed   bool
	closeErr error
	closer   io.Closer

	reqHandler    RequestHandler
	notifyHandler func(string, json.RawMessage)
	onExit        func(error)
	trace         func(direction string, raw []byte)

	nextID atomic.Int64
	done   chan struct{}
	once   sync.Once
	ctx    context.Context
	cancel context.CancelFunc
}

// NewClient 创建客户端并启动后台读循环。
func NewClient(r io.Reader, w io.Writer) *Client {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{
		r:       r,
		w:       w,
		pending: make(map[string]chan rpcReply),
		done:    make(chan struct{}),
		ctx:     ctx,
		cancel:  cancel,
	}
	go c.readLoop()
	return c
}

// SetCloser 设置连接关闭时一并关闭的底层资源（如子进程 stdin 管道）。
// 若客户端已经关闭则立即关闭 cl，避免句柄泄漏。
func (c *Client) SetCloser(cl io.Closer) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		if cl != nil {
			_ = cl.Close()
		}
		return
	}
	c.closer = cl
	c.mu.Unlock()
}

// SetOnExit 设置读循环退出（对端断流/EOF/主动关闭）时的回调。
func (c *Client) SetOnExit(fn func(error)) {
	c.mu.Lock()
	c.onExit = fn
	c.mu.Unlock()
}

// SetRequestHandler 设置入站请求处理器。
func (c *Client) SetRequestHandler(h RequestHandler) {
	c.mu.Lock()
	c.reqHandler = h
	c.mu.Unlock()
}

// SetNotifyHandler 设置通知处理器；在读循环中顺序调用以保持 session/update 顺序。
func (c *Client) SetNotifyHandler(h func(string, json.RawMessage)) {
	c.mu.Lock()
	c.notifyHandler = h
	c.mu.Unlock()
}

// SetTrace 设置原始帧观测回调（direction 为 "stdin"/"stdout"）。仅供校准/诊断使用，
// 默认 nil；回调在读/写 goroutine 上同步调用，必须自行同步，并且不得直接持久化未脱敏帧。
func (c *Client) SetTrace(fn func(direction string, raw []byte)) {
	c.mu.Lock()
	c.trace = fn
	c.mu.Unlock()
}

func (c *Client) emitTrace(direction string, raw []byte) {
	c.mu.Lock()
	fn := c.trace
	c.mu.Unlock()
	if fn != nil {
		fn(direction, append([]byte(nil), raw...))
	}
}

func (c *Client) writeMessage(msg map[string]any) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal rpc message: %w", err)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return errors.New("acp client connection is closed")
	}
	if err := agent.WriteJSONLine(c.w, payload); err != nil {
		return fmt.Errorf("write rpc frame: %w", err)
	}
	c.emitTrace("stdin", payload)
	return nil
}

// Call 发送带单调递增 id 的请求，阻塞等待同 id 回复、ctx 取消或连接关闭。
func (c *Client) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := c.nextID.Add(1)
	key := strconv.FormatInt(id, 10)
	ch := make(chan rpcReply, 1)

	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("acp client connection is closed")
		}
		return nil, err
	}
	c.pending[key] = ch
	c.mu.Unlock()

	msg := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if err := c.writeMessage(msg); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return nil, err
	}

	select {
	case rep := <-ch:
		return rep.result, rep.err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return nil, ctx.Err()
	case <-c.done:
		c.mu.Lock()
		delete(c.pending, key)
		err := c.closeErr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("acp client connection closed")
		}
		return nil, err
	}
}

// Notify 发送无 id 的 JSON-RPC 通知，不等待也不产生回复。
func (c *Client) Notify(method string, params any) error {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	return c.writeMessage(msg)
}

// Done 返回连接终止时关闭的通道。
func (c *Client) Done() <-chan struct{} { return c.done }

// Close 关闭客户端并唤醒所有未决请求。
func (c *Client) Close() error {
	c.shutdown(errors.New("acp client closed by caller"), true)
	return nil
}

func (c *Client) shutdown(err error, closeUnderlying bool) {
	c.once.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.closeErr = err
		cl := c.closer
		c.mu.Unlock()
		c.cancel()
		close(c.done)
		if closeUnderlying && cl != nil {
			_ = cl.Close()
		}
		c.mu.Lock()
		fn := c.onExit
		c.mu.Unlock()
		if fn != nil {
			fn(err)
		}
	})
}

func (c *Client) readLoop() {
	fr := agent.NewFrameReader(c.r, 0)
	for {
		b, err := fr.Next()
		if err != nil {
			c.shutdown(fmt.Errorf("acp peer stream ended: %w", err), true)
			return
		}
		c.dispatch(b)
	}
}

func (c *Client) dispatch(b []byte) {
	c.emitTrace("stdout", b)
	obj := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &obj); err != nil {
		// 协议帧格式损坏时无法取得合法 id，按 JSON-RPC parse error（id=null）回应。
		_ = c.writeMessage(map[string]any{
			"jsonrpc": "2.0", "id": nil,
			"error": &agent.HostError{Code: CodeParseError, Message: "parse error"},
		})
		return
	}
	methodRaw, hasMethod := obj["method"]
	idRaw, hasID := obj["id"]
	if hasID {
		trimmed := bytes.TrimSpace(idRaw)
		if bytes.Equal(trimmed, []byte("null")) {
			hasID = false
		}
	}
	_, hasResult := obj["result"]
	_, hasErrObj := obj["error"]

	var method string
	methodValid := false
	if hasMethod {
		if err := json.Unmarshal(methodRaw, &method); err == nil && method != "" {
			methodValid = true
		}
	}

	switch {
	case hasMethod && !methodValid:
		// method 字段存在但不是非空字符串：无论有无 id 都不是合法请求。
		c.replyInvalidRequest(idRaw, hasID)
	case methodValid && hasID:
		// 入站请求：独立 goroutine 执行，避免 handler 回调客户端时阻塞读循环。
		go c.handleInbound(idRaw, method, obj["params"])
	case methodValid:
		// 通知：无 id，绝不回复。
		c.mu.Lock()
		nh := c.notifyHandler
		c.mu.Unlock()
		if nh != nil {
			nh(method, obj["params"])
		}
	case hasID && (hasResult || hasErrObj):
		// 响应：必须匹配 pending 才分发。
		key := string(bytes.TrimSpace(idRaw))
		c.mu.Lock()
		ch, ok := c.pending[key]
		if ok {
			delete(c.pending, key)
		}
		c.mu.Unlock()
		if !ok {
			return
		}
		if errRaw, ok := obj["error"]; ok && len(errRaw) > 0 && string(bytes.TrimSpace(errRaw)) != "null" {
			var rpcErr RPCError
			if json.Unmarshal(errRaw, &rpcErr) != nil {
				ch <- rpcReply{err: fmt.Errorf("malformed rpc error object: %s", errRaw)}
			} else {
				ch <- rpcReply{err: &rpcErr}
			}
			return
		}
		ch <- rpcReply{result: obj["result"]}
	default:
		// 既非请求/通知也非带 result/error 的响应（例如仅有 id 的消息）：Invalid Request。
		c.replyInvalidRequest(idRaw, hasID)
	}
}

func (c *Client) replyInvalidRequest(idRaw json.RawMessage, hasID bool) {
	msg := map[string]any{
		"jsonrpc": "2.0",
		"error":   &agent.HostError{Code: CodeInvalidRequest, Message: "invalid JSON-RPC request"},
	}
	if hasID {
		msg["id"] = idRaw
	} else {
		msg["id"] = nil
	}
	_ = c.writeMessage(msg)
}

func (c *Client) handleInbound(idRaw json.RawMessage, method string, params json.RawMessage) {
	replied := false
	defer func() {
		if r := recover(); r != nil {
			// handler panic 时打崩整个宿主进程不可接受；只要尚未回复就补发 -32603。
			if !replied {
				_ = c.writeMessage(map[string]any{
					"jsonrpc": "2.0", "id": idRaw,
					"error": &agent.HostError{Code: CodeInternalError, Message: "internal error: handler panicked"},
				})
			}
		}
	}()

	c.mu.Lock()
	h := c.reqHandler
	c.mu.Unlock()

	// 用 map[string]any 写入时 json.RawMessage 会原样嵌入，保留数字/字符串 id 原貌。
	out := map[string]any{"jsonrpc": "2.0", "id": idRaw}
	if h == nil {
		replied = true
		out["error"] = &agent.HostError{Code: CodeMethodNotFound, Message: "method not found: " + method}
		_ = c.writeMessage(out)
		return
	}
	res, herr := h(c.ctx, method, params)
	if herr != nil {
		if herr.Code == 0 {
			herr.Code = CodeInternalError
		}
		out["error"] = herr
	} else {
		if res == nil {
			res = map[string]any{}
		}
		out["result"] = res
	}
	replied = true
	_ = c.writeMessage(out)
}
