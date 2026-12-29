// Package outboxroot 提供只读角色的成员 outbox 根目录准备与路径校验。
// 它由 DSH 与 ACP Claude restricted 两种只读 outbox 方案共用，避免路径安全规则漂移。
package outboxroot

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// Root 是已规范化并验证过的成员只读 outbox 根。
type Root struct {
	// Repo 是规范化后的仓库根绝对路径。
	Repo string
	// Dir 是规范化后的成员 outbox 根绝对路径（<Repo>/.coagents/outbox/<member>）。
	Dir string

	owns       []string
	allowedRel []string // 角色 Owns 映射到成员 outbox 内的文件名（单层，已排序）
	allowedAbs []string // 白名单文件在 Root.Dir 下的绝对路径
}

// Prepare 计算并创建成员的只读 outbox 根，校验路径不经过符号链接/junction 等重解析点。
// 只允许 <repo>/.coagents/outbox/<member>；任一中间层为 reparse point 或解析后不等于
// 期望目录都 fail-closed；创建前逐层检查，避免先在重定向目标中建目录。
func Prepare(repoCwd, memberName string, owns []string) (*Root, error) {
	repoAbs, err := filepath.Abs(repoCwd)
	if err != nil {
		return nil, fmt.Errorf("outboxroot: 解析仓库根失败: %w", err)
	}
	if memberName == "" || memberName == "." || memberName == ".." ||
		strings.ContainsAny(memberName, `<>:"/\|?*`) || strings.ContainsRune(memberName, 0) {
		return nil, fmt.Errorf("outboxroot: 成员 ID %q 非法，拒绝运行", memberName)
	}
	repoReal, err := filepath.EvalSymlinks(repoAbs)
	if err != nil {
		return nil, fmt.Errorf("outboxroot: 规范化仓库根失败: %w", err)
	}
	if fi, statErr := os.Stat(repoReal); statErr != nil || !fi.IsDir() {
		return nil, fmt.Errorf("outboxroot: 仓库根 %s 不是可用目录: %v", repoReal, statErr)
	}
	base := filepath.Join(repoReal, ".coagents")
	outBase := filepath.Join(base, "outbox")
	outDir := filepath.Join(outBase, memberName)
	for _, p := range []string{base, outBase, outDir} {
		if err := ensureRealOutboxDir(p); err != nil {
			return nil, fmt.Errorf("outboxroot: 只读 outbox 根校验失败 (%s): %w", p, err)
		}
	}
	if err := rejectReparseEntries(outDir); err != nil {
		return nil, fmt.Errorf("outboxroot: 只读 outbox 目录 %s 含重解析条目: %w", outDir, err)
	}
	outReal, err := filepath.EvalSymlinks(outDir)
	if err != nil {
		return nil, fmt.Errorf("outboxroot: 规范化成员 outbox 目录失败: %w", err)
	}
	want := filepath.Join(repoReal, ".coagents", "outbox", memberName)
	if !sameCleanPath(outReal, want) {
		return nil, fmt.Errorf("outboxroot: 成员 outbox 目录 %s 不等于期望的 %s，拒绝运行", outReal, want)
	}
	files, err := whitelistFiles(owns)
	if err != nil {
		return nil, err
	}
	root := &Root{
		Repo: repoReal, Dir: outReal,
		owns: append([]string(nil), owns...),
	}
	for _, rel := range files {
		root.allowedRel = append(root.allowedRel, rel)
		root.allowedAbs = append(root.allowedAbs, filepath.Join(outReal, filepath.FromSlash(rel)))
	}
	return root, nil
}

// DirPath 返回成员 outbox 根规范绝对路径。
func (r *Root) DirPath() string { return r.Dir }

// RuntimeNote 返回 DSH 只读 outbox-root 模式的运行目录说明。
func (r *Root) RuntimeNote() string {
	return readOnlyOutboxRuntimeNote(r.Repo, r.Dir, r.owns)
}

// Owns 返回角色 outbox 白名单原始列表的副本。
func (r *Root) Owns() []string { return append([]string(nil), r.owns...) }

// AllowedFiles 返回成员 outbox 根下的白名单相对文件名（单层，已排序）。
func (r *Root) AllowedFiles() []string { return append([]string(nil), r.allowedRel...) }

// AllowedPaths 返回成员 outbox 白名单文件规范绝对路径副本。
func (r *Root) AllowedPaths() []string { return append([]string(nil), r.allowedAbs...) }

// Allows 判断 rawPath（相对路径以 baseCwd 解析）是否精确指向本成员白名单文件之一。
// 已存在文件用 EvalSymlinks 解引用；不存在文件按最近存在祖先生成规范路径。路径逃逸、
// 同级其它文件、outbox 下非白名单文件或经符号链接指向白名单外均返回 false。
func (r *Root) Allows(rawPath, baseCwd string) bool {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return false
	}
	p := trimmed
	if !filepath.IsAbs(p) {
		p = filepath.Join(baseCwd, p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	abs = filepath.Clean(abs)
	if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
		abs = resolved
	} else if errors.Is(evalErr, os.ErrNotExist) {
		cur := filepath.Dir(abs)
		rest := []string{filepath.Base(abs)}
		for {
			if resolved, err := filepath.EvalSymlinks(cur); err == nil {
				parts := append([]string{resolved}, reverseStrings(rest)...)
				abs = filepath.Clean(filepath.Join(parts...))
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			rest = append(rest, filepath.Base(cur))
			cur = parent
		}
	} else {
		return false
	}
	for _, allowed := range r.allowedAbs {
		if sameCleanPath(abs, allowed) {
			return true
		}
	}
	return false
}

func whitelistFiles(owns []string) ([]string, error) {
	seen := map[string]bool{}
	var files []string
	for _, own := range owns {
		own = strings.TrimSpace(own)
		if own == "" {
			continue
		}
		if strings.Contains(own, "\\") {
			return nil, fmt.Errorf("outboxroot: outbox 白名单项禁止反斜杠: %q", own)
		}
		slash := own
		if strings.HasPrefix(slash, "/") || filepath.VolumeName(own) != "" {
			return nil, fmt.Errorf("outboxroot: 非法 outbox 白名单项 %q", own)
		}
		for _, seg := range strings.Split(slash, "/") {
			if seg == ".." {
				return nil, fmt.Errorf("outboxroot: 禁止 .. 路径分段逃逸: %q", own)
			}
		}
		clean := path.Clean(slash)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
			return nil, fmt.Errorf("outboxroot: 非法 outbox 白名单项 %q", own)
		}
		if strings.HasPrefix(clean, "outbox/") {
			clean = strings.TrimPrefix(clean, "outbox/")
		} else if strings.Contains(clean, "/") {
			return nil, fmt.Errorf("outboxroot: outbox 白名单项必须是 outbox/<file> 形式: %q", own)
		}
		// 与 Engine memberOutboxWhitelist/角色 owns 验证对齐：允许 outbox/ 下嵌套相对路径，
		// 但清理后不能再以 outbox/ 开头（防双重前缀歧义）；绝对路径/.. 已在前拒绝。
		if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "outbox/") || strings.ContainsRune(clean, 0) {
			return nil, fmt.Errorf("outboxroot: 无效 outbox 白名单文件名 %q", own)
		}
		if !seen[clean] {
			seen[clean] = true
			files = append(files, clean)
		}
	}
	sort.Strings(files)
	return files, nil
}

// ensureRealOutboxDir 逐层确认目录存在且不是重解析点；缺失时只创建该层普通目录。
func ensureRealOutboxDir(p string) error {
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(p, 0o755); err != nil {
			return fmt.Errorf("创建目录失败: %w", err)
		}
		fi, err = os.Lstat(p)
	}
	if err != nil {
		return err
	}
	if isReparseOrSymlink(p, fi) {
		return errors.New("路径是符号链接/junction 等重解析点，拒绝使用")
	}
	if !fi.IsDir() {
		return errors.New("路径不是目录")
	}
	return nil
}

// rejectReparseEntries 拒绝 outbox 目录内预先存在的符号链接/junction；运行期新建条目
// 由厂商沙箱/逐次权限白名单约束（残留 TOCTOU 与 DSH 既有边界一致）。
func rejectReparseEntries(dir string) error {
	return filepath.WalkDir(dir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == dir {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if isReparseOrSymlink(p, fi) {
			return fmt.Errorf("%s 是符号链接/junction 等重解析点", p)
		}
		return nil
	})
}

func sameCleanPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func reverseStrings(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[len(in)-1-i] = s
	}
	return out
}

func readOnlyOutboxRuntimeNote(repoRoot, outboxDir string, owns []string) string {
	var b strings.Builder
	b.WriteString("【只读成员运行目录（必须遵守）】\n")
	fmt.Fprintf(&b, "- 你的当前工作目录是成员 outbox：%s。它是本会话唯一开放的仓库内可写目录；仓库根目录 %s 对你是只读的。\n", outboxDir, repoRoot)
	b.WriteString("- 读取仓库、.coagents/handoff，或查看 git diff 时，请使用仓库根绝对路径（例如 git -C <仓库根> ...）。\n")
	b.WriteString("- 角色模板中写的 outbox/<name> 交付物，实际写到当前目录下的 <name>；不要把 outbox/ 或 .coagents/ 前缀再拼进当前目录。\n")
	mapped := make([]string, 0, len(owns))
	for _, own := range owns {
		clean := strings.TrimSpace(strings.ReplaceAll(own, "\\", "/"))
		if strings.HasPrefix(clean, "outbox/") {
			mapped = append(mapped, strings.TrimPrefix(clean, "outbox/"))
		}
	}
	if len(mapped) > 0 {
		fmt.Fprintf(&b, "- 本步骤角色 outbox 白名单：outbox/%s；对应直接写到当前目录的 %s。\n", strings.Join(mapped, "、outbox/"), strings.Join(mapped, "、"))
	} else {
		b.WriteString("- 本步骤没有角色 outbox 白名单文件；不要写任何文件。\n")
	}
	b.WriteString("- 若本步骤 prompt 出现 .coagents/outbox/<member>/<name> 这样的路径，它对应的就是当前目录下的 <name>。\n")
	b.WriteString("- 不要在仓库根目录写任何文件（DSH 沙箱会拒绝）；只交付白名单内的 outbox 文件。")
	return b.String()
}
