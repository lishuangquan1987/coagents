package testkit

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// PipelineCall 记录本地脚本化执行器收到的一次步骤调用（供断言会话复用、轮次与 prompt）。
type PipelineCall struct {
	MemberID  string
	SessionID string // 后端 session ID
	Cwd       string
	Worktree  string
	OutboxDir string
	Prompt    string
	Round     int
	PackageID string
}

// PipelineStepSpec 是合并适配夹具使用的最小步骤输入。
type PipelineStepSpec struct {
	MemberID  string
	SessionID string
	Cwd       string
	Worktree  string
	OutboxDir string
	Prompt    string
	Round     int
	PackageID string
	ReviewFor string // 非空表示本次是 review 步骤，值为目标包 ID
}

// PipelineStepResult 是脚本化夹具返回的可观察执行结果。
type PipelineStepResult struct {
	SessionID string
	Final     string
	Err       error
	ErrKind   string
}

// PipelineScript 按「成员或角色+轮次」决定本地夹具行为：写指定 outbox 文件并返回结果。
type PipelineScript struct {
	mu    sync.Mutex
	calls []PipelineCall
	// Handle 为调用者注入的纯函数，返回要写入 outbox 的文件名->内容与最终结果；不能访问真实模型。
	Handle func(spec PipelineStepSpec) (files map[string][]byte, res PipelineStepResult)
}

// NewPipelineScript 创建本地受控脚本夹具；handler 为 nil 时默认产出一个空 report.md。
func NewPipelineScript(handler func(spec PipelineStepSpec) (map[string][]byte, PipelineStepResult)) *PipelineScript {
	return &PipelineScript{Handle: handler}
}

// Run 在调用方指定的目录真实写入 outbox 文件并返回脚本结果；所有调用追加到内存日志供断言。
func (s *PipelineScript) Run(ctx context.Context, spec PipelineStepSpec) (PipelineStepResult, error) {
	if err := ctx.Err(); err != nil {
		return PipelineStepResult{Err: err}, err
	}
	s.mu.Lock()
	s.calls = append(s.calls, PipelineCall{
		MemberID: spec.MemberID, SessionID: spec.SessionID, Cwd: spec.Cwd,
		Worktree: spec.Worktree, OutboxDir: spec.OutboxDir, Prompt: spec.Prompt,
		Round: spec.Round, PackageID: spec.PackageID,
	})
	h := s.Handle
	s.mu.Unlock()

	var files map[string][]byte
	res := PipelineStepResult{SessionID: spec.SessionID}
	if h != nil {
		files, res = h(spec)
	} else {
		files = map[string][]byte{"report.md": []byte("local fixture report\n")}
	}
	if res.SessionID == "" {
		res.SessionID = spec.SessionID
	}
	for name, body := range files {
		clean := filepath.Clean(name)
		if filepath.IsAbs(clean) || clean == ".." || len(clean) >= 2 && clean[:2] == ".." {
			return PipelineStepResult{}, fmt.Errorf("unsafe fixture outbox path %q", name)
		}
		dir := spec.OutboxDir
		if dir == "" && spec.Worktree != "" {
			dir = filepath.Join(spec.Worktree, ".coagents", "outbox", spec.MemberID)
		}
		p := filepath.Join(dir, clean)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return PipelineStepResult{}, err
		}
		if err := os.WriteFile(p, body, 0o644); err != nil {
			return PipelineStepResult{}, err
		}
	}
	return res, res.Err
}

// Calls 返回已收到的调用快照副本（按发生顺序）。
func (s *PipelineScript) Calls() []PipelineCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]PipelineCall(nil), s.calls...)
}
