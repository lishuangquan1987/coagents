package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
)

// ScopeViolation 描述一项越界变更。
type ScopeViolation struct {
	Path   string `json:"path"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// ScopeError 汇总全部越界路径，便于审计与 UI 展示。
type ScopeError struct {
	Violations []ScopeViolation
}

func (e *ScopeError) Error() string {
	parts := make([]string, 0, len(e.Violations))
	for _, v := range e.Violations {
		parts = append(parts, fmt.Sprintf("%s (%s: %s)", v.Path, v.Status, v.Reason))
	}
	return "改动越出 owns 范围: " + strings.Join(parts, ", ")
}

type changedEntry struct {
	status string
	old    string
	new    string
}

// AuditDiff 审计 base...head 三点区间（merge-base 到 head）的全部变更路径、改名两路径及 symlink 目标。
// 不读取工作区 dirty 状态；symlink 通过 blob mode 120000 识别（兼容 Windows 普通文本文件形式）。
func AuditDiff(ctx context.Context, repo, baseOID, headOID string, owns []string) error {
	normOwns, err := validateOwns(owns)
	if err != nil {
		return err
	}
	baseOID = strings.TrimSpace(baseOID)
	headOID = strings.TrimSpace(headOID)
	if !isFullHexOID(baseOID) || !isFullHexOID(headOID) {
		return fmt.Errorf("AuditDiff 需要完整 40 位 OID: base=%q head=%q", baseOID, headOID)
	}
	mb, err := runGit(ctx, repo, "merge-base", baseOID, headOID)
	if err != nil {
		return fmt.Errorf("计算 merge-base 失败: %w", err)
	}
	mergeBase := strings.TrimSpace(mb)
	raw, err := runGitRawStdout(ctx, repo, "diff", "--name-status", "-z", "-M", mergeBase, headOID)
	if err != nil {
		return err
	}
	entries, err := parseNameStatusZ(raw)
	if err != nil {
		return err
	}
	var violations []ScopeViolation
	for _, e := range entries {
		if e.status[0] == 'R' || e.status[0] == 'C' {
			if !anyOwnsMatch(e.old, normOwns) {
				violations = append(violations, ScopeViolation{Path: e.old, Status: e.status, Reason: "改名/复制源路径不在 owns 内"})
			}
			if !anyOwnsMatch(e.new, normOwns) {
				violations = append(violations, ScopeViolation{Path: e.new, Status: e.status, Reason: "改名/复制目标路径不在 owns 内"})
			}
			if err := checkSymlink(ctx, repo, headOID, e.new, e.status, normOwns, &violations); err != nil {
				return err
			}
			continue
		}
		p := e.new
		if !anyOwnsMatch(p, normOwns) {
			violations = append(violations, ScopeViolation{Path: p, Status: e.status, Reason: "路径不在 owns 内"})
		}
		if e.status[0] != 'D' {
			if err := checkSymlink(ctx, repo, headOID, p, e.status, normOwns, &violations); err != nil {
				return err
			}
		}
	}
	if len(violations) > 0 {
		return &ScopeError{Violations: violations}
	}
	return nil
}

func checkSymlink(ctx context.Context, repo, headOID, p, status string, owns []string, violations *[]ScopeViolation) error {
	out, err := runGitRawStdout(ctx, repo, "ls-tree", "-z", headOID, "--", p)
	if err != nil {
		return fmt.Errorf("ls-tree 检查 symlink 失败 (%s): %w", p, err)
	}
	trimmed := bytes.TrimRight(out, "\x00")
	if len(trimmed) == 0 {
		return nil
	}
	// ls-tree -z 单路径输出单条 "<mode> <type> <sha>\t<path>"（若同名前缀多条则逐条检查）
	for _, entry := range strings.Split(string(trimmed), "\x00") {
		tab := strings.IndexByte(entry, '\t')
		if tab < 0 {
			return fmt.Errorf("ls-tree 输出格式异常: %q", entry)
		}
		meta := strings.Fields(entry[:tab])
		if len(meta) < 3 || meta[0] != "120000" {
			continue
		}
		targetBytes, err := runGitRawStdout(ctx, repo, "cat-file", "blob", meta[2])
		if err != nil {
			return fmt.Errorf("读取 symlink blob 失败 (%s): %w", p, err)
		}
		// symlink blob 内容即原始 target，不做 TrimSpace（首尾空格可能是路径合法字符），仅去掉尾部换行
		target := strings.TrimSuffix(string(targetBytes), "\n")
		if reason := symlinkTargetViolation(p, target, owns); reason != "" {
			*violations = append(*violations, ScopeViolation{Path: p, Status: status, Reason: fmt.Sprintf("symlink 目标 %q 越界: %s", target, reason)})
		}
	}
	return nil
}

func symlinkTargetViolation(linkPath, target string, owns []string) string {
	if target == "" {
		return "空目标"
	}
	if strings.Contains(target, `\`) {
		return "含反斜杠路径分隔符"
	}
	if strings.HasPrefix(target, "/") {
		return "绝对路径逃逸"
	}
	if len(target) >= 2 && target[1] == ':' {
		return "Windows 盘符绝对路径"
	}
	// symlink 目标相对于链接所在目录解析
	resolved := path.Clean(path.Join(path.Dir(linkPath), target))
	if resolved == ".." || strings.HasPrefix(resolved, "../") || resolved == "." {
		return "逃逸仓库根目录"
	}
	low := strings.ToLower(resolved)
	if low == ".git" || strings.HasPrefix(low, ".git/") || low == ".coagents" || strings.HasPrefix(low, ".coagents/") {
		return "指向 .git 或 .coagents 管理目录"
	}
	for _, o := range owns {
		if pathWithinOwns(resolved, o) {
			return ""
		}
	}
	return "目标解析到 owns 之外: " + resolved
}

func anyOwnsMatch(p string, owns []string) bool {
	p = path.Clean(p)
	for _, o := range owns {
		if pathWithinOwns(p, o) {
			return true
		}
	}
	return false
}

// parseNameStatusZ 解析 git diff --name-status -z：普通项为 "<status>\0<path>\0"，
// 改名/复制为 "R100\0<old>\0<new>\0"。
func parseNameStatusZ(raw []byte) ([]changedEntry, error) {
	parts := bytes.Split(raw, []byte{0})
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	var out []changedEntry
	for i := 0; i < len(parts); {
		st := string(parts[i])
		i++
		if st == "" {
			continue
		}
		switch st[0] {
		case 'R', 'C':
			if i+1 >= len(parts) {
				return nil, errors.New("截断的 rename name-status -z 输出")
			}
			out = append(out, changedEntry{status: st, old: string(parts[i]), new: string(parts[i+1])})
			i += 2
		default:
			if i >= len(parts) {
				return nil, errors.New("截断的 name-status -z 输出")
			}
			out = append(out, changedEntry{status: st, new: string(parts[i])})
			i++
		}
	}
	return out, nil
}
