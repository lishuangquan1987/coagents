package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// PackageSpec 是待准入工作包的最小声明。
type PackageSpec struct {
	ID   string
	Owns []string
	Base string // 开始所基于的 mission HEAD OID
	Deps []string
}

// PackageState 记录一个包的执行与发布状态。
type PackageState struct {
	ID          string
	Owns        []string
	Status      string // running | passed | published | conflict | ...
	MergeCommit string // 合入 mission 的 merge commit M
	MissionHead string
	ApprovedSHA string
}

// Approval 是绑定精确候选 SHA、范围与规则摘要的审核/授权凭证。
type Approval struct {
	Kind       string // "auto" 或 "manual"
	SourceSHA  string
	BaseOID    string
	Owns       []string
	RuleDigest string
	Passed     bool
}

// PublicationIntent 在 git merge 副作用前原子写入审计目录。
type PublicationIntent struct {
	IntentID     string `json:"intentId"`
	ActionID     string `json:"actionId"`
	RunID        string `json:"runId"`
	PackageID    string `json:"packageId"`
	Repo         string `json:"repo"`
	MissionRef   string `json:"missionRef"`
	MissionBr    string `json:"missionBranch"`
	OriginH      string `json:"originH"`
	SourceS      string `json:"sourceS"`
	ApprovedTree string `json:"approvedTree"` // SourceS 的 tree OID
	RuleDigest   string `json:"ruleDigest"`
	Status       string `json:"status"` // intent_saved
}

// PublicationResult 是合并完成或核验后的结果。
type PublicationResult struct {
	IntentID   string   `json:"intentId"`
	ActionID   string   `json:"actionId"`
	MergeSHA   string   `json:"mergeSha,omitempty"`
	Tree       string   `json:"tree,omitempty"`
	Parents    []string `json:"parents,omitempty"`
	SourceS    string   `json:"sourceS"`
	OriginH    string   `json:"originH"`
	NeedsHuman bool     `json:"needsHuman"`
	Conflicts  []string `json:"conflicts,omitempty"`
	Status     string   `json:"status"` // done | conflict | failed | not_executed | unknown | blocked
	Detail     string   `json:"detail,omitempty"`
}

// PublicationRecord 是审计目录中的完整记录（intent + result 合并视图）。
type PublicationRecord struct {
	Intent PublicationIntent  `json:"intent"`
	Result *PublicationResult `json:"result,omitempty"`
	Status string             `json:"status"`
}

var (
	// ErrMovedHead 表示 mission HEAD 在执行前已偏离 OriginH。
	ErrMovedHead = errors.New("mission HEAD 已移动，拒绝合并")
	// ErrDirtyTarget 表示目标工作区存在未提交改动。
	ErrDirtyTarget = errors.New("目标工作树不干净，拒绝合并")
	// ErrNeedsHuman 表示冲突或证据不明需人工介入。
	ErrNeedsHuman = errors.New("需要人工处理")
	// ErrApprovalMismatch 表示授权 SHA/范围/规则与候选不一致。
	ErrApprovalMismatch = errors.New("授权与候选提交或范围不匹配")
)

func runGitBool(ctx context.Context, dir string, args ...string) error {
	full := append(gitBaseArgs(dir), args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	_, err := cmd.CombinedOutput()
	return err
}

// writeFileAtomic 用同目录临时文件 + fsync + rename 原子写 JSON/文本。
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-pub-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func intentFilePath(auditDir, intentID string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, intentID)
	return filepath.Join(auditDir, "publication-"+safe+".json")
}
