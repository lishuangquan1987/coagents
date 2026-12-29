package worktree

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

var (
	// ErrNotGitWorktree 表示 Git 给出了确定性的“当前目录不是 Git 工作树”回答（exit 128 或 false）。
	ErrNotGitWorktree = errors.New("worktree: not a git worktree")
	// ErrGitCheckFailed 表示无法完成校验：Git 启动/执行失败或输出无法判定；调用方不应误导为“非 Git 工作区”。
	ErrGitCheckFailed = errors.New("worktree: git worktree check failed")
)

const (
	gitWorktreeMaxAttempts = 3
	gitWorktreeBaseBackoff = 100 * time.Millisecond
)

// gitWorktreeProbe / gitWorktreeRetrySleep 是包级测试注入点：测试替换后须在 t.Cleanup 恢复，且不得并行。
// 生产分别使用 defaultGitWorktreeProbe 与 time.Sleep。
var (
	gitWorktreeProbe      = defaultGitWorktreeProbe
	gitWorktreeRetrySleep = time.Sleep
)

// newGitWorktreeProbeCommand 构造统一的工作树探测命令：git -C <path> rev-parse --is-inside-work-tree。
// 设置 GIT_OPTIONAL_LOCKS=0 避免只读探测争用 Git 锁；stdout/stderr 由调用方分别捕获。
func newGitWorktreeProbeCommand(path string) *exec.Cmd {
	cmd := exec.Command("git", "-C", path, "rev-parse", "--is-inside-work-tree")
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	return cmd
}

// defaultGitWorktreeProbe 分别捕获 stdout 与 stderr：stderr 的警告/噪声不能污染 stdout 的 true/false 判定。
func defaultGitWorktreeProbe(path string) (stdout, stderr string, err error) {
	cmd := newGitWorktreeProbeCommand(path)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

// gitWorktreeStdoutAnswer 按行读取 stdout 的 TrimSpace 结果：容忍额外噪声行，只认整行 true/false。
func gitWorktreeStdoutAnswer(stdout string) (hasTrue, hasFalse bool) {
	for _, line := range strings.Split(stdout, "\n") {
		switch strings.TrimSpace(line) {
		case "true":
			hasTrue = true
		case "false":
			hasFalse = true
		}
	}
	return hasTrue, hasFalse
}

// CheckGitWorktree 只读校验 path 是否为 Git 工作树（不创建仓库、不执行 git init、不改任何状态）：
//   - stdout 有整行 true 且 err==nil → nil（stderr/stdout 额外噪声可容忍）；
//   - ExitError 退出码 128 → ErrNotGitWorktree（确定性 Git 回答，立即返回不重试）；
//   - err==nil 但 stdout 无 true 行而有 false 行 → ErrNotGitWorktree（立即返回）；
//   - 其它（Git 启动失败、非 128 非零退出、err nil 但 stdout 空/异常）最多尝试 3 次，退避 100ms/200ms；
//     后续出现确定性回答则按确定性返回，否则耗尽返回 ErrGitCheckFailed，detail 保留最后一次 err 与输出摘要。
func CheckGitWorktree(path string) error {
	var lastStdout, lastStderr string
	var lastErr error
	for attempt := 1; attempt <= gitWorktreeMaxAttempts; attempt++ {
		stdout, stderr, err := gitWorktreeProbe(path)
		lastStdout, lastStderr, lastErr = stdout, stderr, err
		if err == nil {
			hasTrue, hasFalse := gitWorktreeStdoutAnswer(stdout)
			if hasTrue {
				return nil
			}
			if hasFalse {
				return fmt.Errorf("%w: %s", ErrNotGitWorktree, path)
			}
		} else {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 {
				return fmt.Errorf("%w: %s", ErrNotGitWorktree, path)
			}
		}
		if attempt < gitWorktreeMaxAttempts {
			gitWorktreeRetrySleep(time.Duration(attempt) * gitWorktreeBaseBackoff)
		}
	}
	detail := gitWorktreeCheckFailureDetail(lastErr, lastStderr, lastStdout)
	return fmt.Errorf("%w: %s（%d 次尝试：%s）", ErrGitCheckFailed, path, gitWorktreeMaxAttempts, detail)
}

// gitWorktreeCheckFailureDetail 生成非空、受限长度的最后一次失败摘要，保留 err 与 stderr/stdout 线索。
func gitWorktreeCheckFailureDetail(err error, stderr, stdout string) string {
	errText := "<nil>"
	if err != nil {
		errText = err.Error()
	}
	return fmt.Sprintf("err=%s；stderr=%s；stdout=%s",
		truncateGitWorktreeDetail(errText, 140), truncateGitWorktreeDetail(stderr, 100), truncateGitWorktreeDetail(stdout, 100))
}

func truncateGitWorktreeDetail(text string, maxRunes int) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return "<空>"
	}
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	return string(runes[:maxRunes]) + "…"
}
