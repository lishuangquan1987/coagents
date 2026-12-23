// Package proc owns real process groups, independently bounded output and evidence limits.
package proc

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"coagents/internal/agent"
)

// DefaultOutputLimit 是每条流独立保留的最大字节数；溢出后继续排空管道防止对端阻塞。
const DefaultOutputLimit = 8 << 20

// StartRecord 是进程创建时记录的身份事实，不从可能复用的 PID 事后反查冒充。
type StartRecord struct {
	PID         int
	Affiliation string
	Identity    []byte
}

// ProcessError 区分「已发取消请求」与「已确认整棵进程树回收」。
type ProcessError struct {
	Reaped bool
	Err    error
}

func (e *ProcessError) Error() string {
	if e.Err == nil {
		return "process tree reap not confirmed"
	}
	return e.Err.Error()
}

func (e *ProcessError) Unwrap() error { return e.Err }

// Exec 拥有单个后端子进程及其所属进程树与有界输出泵。
type Exec struct {
	mu      sync.Mutex
	ctl     *treeControl
	waitErr error
	start   StartRecord
	out     *StreamOutput
	done    chan struct{}
	outDone chan struct{}
	errDone chan struct{}
}

// Start 在 dir 启动 argv 并将整个进程树纳入平台归属控制（Windows Job Object / Unix 进程组）。
// stdout 与 stderr 使用独立有界缓冲互不挤占；ctx 取消时自动调用 Cancel。
// 驱动若需实时解析 stdout，可在启动后立即调用 StdoutReader() 接管实时读取，Wait 仍返回保留前缀。
func Start(ctx context.Context, dir string, env []string, argv ...string) (*Exec, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("empty process entry")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd, ctl, start, err := launch(dir, env, argv)
	if err != nil {
		return nil, err
	}
	e := &Exec{
		ctl:     ctl,
		start:   start,
		out:     NewBoundedOutput(DefaultOutputLimit),
		done:    make(chan struct{}),
		outDone: make(chan struct{}),
		errDone: make(chan struct{}),
	}
	go func() {
		_, _ = io.Copy(&e.out.Stdout, e.ctl.stdoutR())
		_ = e.ctl.stdoutR().Close()
		close(e.outDone)
	}()
	go func() {
		_, _ = io.Copy(&e.out.Stderr, e.ctl.stderrR())
		_ = e.ctl.stderrR().Close()
		close(e.errDone)
	}()
	go func() {
		err := cmd.Wait()
		e.mu.Lock()
		e.waitErr = err
		e.mu.Unlock()
		close(e.done)
	}()
	go func() {
		select {
		case <-ctx.Done():
			_ = e.Cancel()
		case <-e.done:
		}
	}()
	return e, nil
}

// StartRecord 返回启动时核验的进程身份。
func (e *Exec) StartRecord() StartRecord { return e.start }

// Wait 等待直接子进程退出及两个流泵结束，返回退出错误和独立有界捕获。
// 直接子进程退出不代表所有后代、工具或外部副作用停止。
func (e *Exec) Wait() (error, StreamOutput) {
	<-e.done
	<-e.outDone
	<-e.errDone
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.waitErr, e.out.snapshot()
}

// Cancel 先终止所属进程树，再等待实际回收确认。未确认回收时返回 *ProcessError。
func (e *Exec) Cancel() error {
	if err := e.ctl.terminate(); err != nil {
		return &ProcessError{Reaped: false, Err: err}
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-e.done:
			if !e.ctl.treeActive() {
				return nil
			}
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	return &ProcessError{Reaped: false, Err: errors.New("tree still has active processes after cancel")}
}

// StopFacts 汇总本次真实观测事实。Requested 保留给 Engine 意图记录（进程层不写 true）；
// 工具/外部副作用/作用域保持 unknown，绝不因进程退出或流关闭判完全停止。
func (e *Exec) StopFacts() agent.StopFacts {
	f := agent.NewStopFacts()
	f.ObservedAt = time.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	waited := false
	select {
	case <-e.done:
		waited = true
	default:
	}
	outClosed, errClosed := false, false
	select {
	case <-e.outDone:
		outClosed = true
	default:
	}
	select {
	case <-e.errDone:
		errClosed = true
	default:
	}
	limitsOK := true
	e.out.Stdout.mu.Lock()
	if e.out.Stdout.LimitErr != nil {
		limitsOK = false
	}
	e.out.Stdout.mu.Unlock()
	e.out.Stderr.mu.Lock()
	if e.out.Stderr.LimitErr != nil {
		limitsOK = false
	}
	e.out.Stderr.mu.Unlock()
	f.ClosedOutputs = outClosed && errClosed && limitsOK
	f.ProcessTreeReaped = waited && !e.ctl.treeActive()
	return f
}

// ExcludeScope 把未闭合写域加入 tombstone；tombstone 不会被其他键或时间消解。
func ExcludeScope(f *agent.StopFacts, scope string) {
	if f == nil || scope == "" {
		return
	}
	for _, existing := range f.UnknownScopes {
		if existing == scope {
			return
		}
	}
	f.UnknownScopes = append(f.UnknownScopes, scope)
}

// ProcessAliveForTest 检查指定 PID 是否仍在运行（用于测试校验孙进程确已回收）。
func ProcessAliveForTest(pid int) bool { return processAliveForTest(pid) }

// KillTestPID 终止测试遗留的子进程（用于清理故意遗留的孤儿孙进程）。
func KillTestPID(pid int) error { return killProcessForTest(pid) }

// ActivityMarker 读取外部产物是否存在非空内容；仅作证据观察，不改变停止事实。
func ActivityMarker(path string) (bool, string) {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return false, ""
	}
	return true, path
}
