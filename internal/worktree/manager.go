// Package worktree 管理 mission/成员隔离工作树、写域审计与精确 OID 发布。
package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// reservedMissionLeaf 是 mission 分支在 coagents/<run-id>/ 下的固定保留叶子名。
const reservedMissionLeaf = "mission"

const memberWorktreeRollbackTimeout = 15 * time.Second

// memberWorktreeCreateBranch 是成员分支所有权的原子边界：只有本调用 git branch 成功，
// 后续 worktree attach 失败时回滚才允许删除该分支。外部并发同名分支若先出现，本调用失败且绝不回滚它。
var memberWorktreeCreateBranch = func(ctx context.Context, repo, branch, baseOID string) error {
	_, err := runGit(ctx, repo, "branch", branch, baseOID)
	return err
}

// memberWorktreeAdd 把已由 memberWorktreeCreateBranch 创建的本成员分支 attach 到 wtPath（不再用 -b 建分支）；
// 仅测试可替换以注入“git 已部分/完整创建但报告失败”。
var memberWorktreeAdd = func(ctx context.Context, repo, wtPath, branch, baseOID string) error {
	_, err := runGit(ctx, repo, "worktree", "add", wtPath, branch)
	return err
}

// memberWorktreeRollbackGit 默认即 runGit；仅测试可替换以验证回滚失败时原错与遗留必须一并返回。
var memberWorktreeRollbackGit = runGit

// Manager 为一个 run 创建和管理隔离 worktree。
//
// 命名说明：成员分支为 refs/heads/coagents/<runID>/<memberId>。若 mission 直接用
// refs/heads/coagents/<runID>，会与同前缀成员分支目录发生 Git loose ref D/F 冲突；
// 若放到 refs/heads 之外又不再是普通分支（git branch --show-current / checkout 异常）。
// 因此 mission 分支使用普通分支 coagents/<runID>/mission（语义对应 coagents/<runID> run 分支），
// 成员 memberId 显式拒绝保留叶子 "mission"，两者都在 refs/heads/ 下且互不为文件/目录前缀。
type Manager struct {
	Repo         string
	RunID        string
	MissionRef   string // refs/heads/coagents/<run-id>/mission
	MissionBr    string // coagents/<run-id>/mission
	BaseOID      string
	WorktreesDir string
}

// MemberWorktree 描述一个写成员独占分支与 worktree。
type MemberWorktree struct {
	MemberID string
	Branch   string
	Path     string
	BaseOID  string
}

// ReviewerWorktree 是 detached 只读审查快照。
type ReviewerWorktree struct {
	MemberID string
	OID      string
	Path     string
}

// MissionBranch 返回 run 的 mission 分支短名 coagents/<run-id>/mission。
// 使用 /mission 后缀是为了避开 Git refs 目录/文件 D/F 冲突，同时保持普通 refs/heads 分支语义。
func MissionBranch(runID string) (string, error) {
	if err := validateComponent(runID); err != nil {
		return "", fmt.Errorf("非法 run id %q: %w", runID, err)
	}
	return "coagents/" + runID + "/" + reservedMissionLeaf, nil
}

// MemberBranch 返回成员工作分支名 coagents/<run-id>/<memberId>；拒绝保留名 mission。
func MemberBranch(runID, memberID string) (string, error) {
	if _, err := MissionBranch(runID); err != nil {
		return "", err
	}
	if err := validateMemberID(memberID); err != nil {
		return "", err
	}
	if strings.EqualFold(memberID, reservedMissionLeaf) {
		return "", fmt.Errorf("memberId %q 与 mission 分支保留名冲突", memberID)
	}
	return "coagents/" + runID + "/" + memberID, nil
}

// validateMemberBranchName 只接受 coagents/<run-id>/<member-id> 精确三段成员分支名，且拒绝保留 mission 分支；
// 用于存在性查询与清理，保证任何调用都不可能误操作 mission/用户分支或其它非本次成员分支。
func validateMemberBranchName(branch string) error {
	parts := strings.Split(branch, "/")
	if len(parts) != 3 || parts[0] != "coagents" {
		return fmt.Errorf("只允许 coagents/<run-id>/<member-id> 成员分支: %q", branch)
	}
	if _, err := MissionBranch(parts[1]); err != nil {
		return fmt.Errorf("非法成员分支 %q: %w", branch, err)
	}
	if err := validateMemberID(parts[2]); err != nil {
		return fmt.Errorf("非法成员分支 %q: %w", branch, err)
	}
	if strings.EqualFold(parts[2], reservedMissionLeaf) {
		return fmt.Errorf("拒绝操作保留 mission 分支: %q", branch)
	}
	return nil
}

// MemberBranchExists 精确查询成员分支 refs/heads/<branch> 是否存在；仅接受 coagents/<run>/<member> 形态。
func MemberBranchExists(ctx context.Context, repo, branch string) (bool, error) {
	if err := validateMemberBranchName(branch); err != nil {
		return false, err
	}
	_, _, err := runGitRaw(ctx, repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("检查成员分支 %s 是否存在失败: %w", branch, err)
}

// DeleteMemberBranch 删除指定的本次新建成员分支（幂等：不存在返回 nil）。仅允许 coagents/<run>/<member>
// 且拒绝 mission；绝不触碰其它分支。调用方必须自行确认该分支是本次新建的（例如仅在 CreateMemberWorktreeAt
// 成功返回后记录）；本 helper 只提供命名范围安全，不判断归属。
func DeleteMemberBranch(ctx context.Context, repo, branch string) error {
	exists, err := MemberBranchExists(ctx, repo, branch)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if _, err := runGit(ctx, repo, "branch", "-D", branch); err != nil {
		return fmt.Errorf("删除本次新建成员分支 %s 失败: %w", branch, err)
	}
	return nil
}

func validateMemberID(memberID string) error {
	if err := validateComponent(memberID); err != nil {
		return fmt.Errorf("非法 memberId %q: %w", memberID, err)
	}
	return nil
}

func validateComponent(s string) error {
	if s == "" || s == "." || s == ".." || strings.TrimSpace(s) != s {
		return errors.New("不能为空、点号或含首尾空白")
	}
	if strings.ContainsAny(s, `/\`) || strings.Contains(s, "..") {
		return errors.New("不能包含路径分隔符或 '..'")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`~^:?*[]`, r) {
			return fmt.Errorf("包含非法字符 %q", r)
		}
	}
	if strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") || strings.HasSuffix(strings.ToLower(s), ".lock") {
		return errors.New("以点开头/结尾或以 .lock 结尾")
	}
	return nil
}

// validateOwns 规范化并校验写域；拒绝空泛根目录、绝对路径、.. 逃逸、.git 与运行管理目录。
func validateOwns(owns []string) ([]string, error) {
	if len(owns) == 0 {
		return nil, errors.New("owns 不能为空")
	}
	out := make([]string, 0, len(owns))
	seen := map[string]bool{}
	for _, raw := range owns {
		p, err := normalizeOwnPath(raw)
		if err != nil {
			return nil, fmt.Errorf("非法 owns 路径 %q: %w", raw, err)
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

func normalizeOwnPath(raw string) (string, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsRune(raw, '\x00') || strings.ContainsRune(raw, '\\') {
		return "", errors.New("为空、含边界空白、NUL 或反斜杠")
	}
	if strings.HasPrefix(raw, "/") || (len(raw) >= 2 && raw[1] == ':') {
		return "", errors.New("不允许绝对路径")
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", errors.New("不允许 '..' 路径段")
		}
	}
	p := path.Clean(raw)
	if p == "." || p == "/" {
		return "", errors.New("不允许空泛仓库根目录")
	}
	low := strings.ToLower(p)
	if low == ".git" || strings.HasPrefix(low, ".git/") || low == ".coagents" || strings.HasPrefix(low, ".coagents/") {
		return "", errors.New("不允许 .git 或 .coagents 管理目录")
	}
	if strings.ContainsAny(p, "*?[") {
		return "", errors.New("不允许 glob 元字符")
	}
	return p, nil
}

// pathWithinOwns 判断规范化相对路径 p 是否等于或属于 ownsDir 的后代。
func pathWithinOwns(p, ownsDir string) bool {
	if ownsDir == "." || ownsDir == "" {
		return false
	}
	return p == ownsDir || strings.HasPrefix(p, ownsDir+"/")
}

func pathsOverlap(a, b string) bool {
	return pathWithinOwns(a, b) || pathWithinOwns(b, a)
}

// gitBaseArgs 统一禁用外部 hooks、自动后台 gc 与 pathspec magic：
// 防止外部 hook 后台进程挂住 stdout/stderr 管道，或以 ':' 开头的文件名被当成 pathspec magic。
func gitBaseArgs(dir string) []string {
	noHooks := filepath.Join(os.TempDir(), "coagents-nonexistent-hooks-dir-9f3a7c")
	return []string{
		"--literal-pathspecs", "-C", dir,
		"-c", "core.autocrlf=false",
		"-c", "commit.gpgSign=false",
		"-c", "core.quotePath=false",
		"-c", "core.hooksPath=" + noHooks,
		"-c", "gc.auto=0",
	}
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := runGitRawStdout(ctx, dir, args...)
	return string(out), err
}

func runGitRaw(ctx context.Context, dir string, args ...string) (string, string, error) {
	full := append(gitBaseArgs(dir), args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	out := new(strings.Builder)
	errBuf := new(strings.Builder)
	cmd.Stdout = out
	cmd.Stderr = errBuf
	err := cmd.Run()
	return out.String(), errBuf.String(), wrapGitErr(args, err, errBuf.String())
}

func runGitRawStdout(ctx context.Context, dir string, args ...string) ([]byte, error) {
	full := append(gitBaseArgs(dir), args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, wrapGitErr(args, err, errBuf.String())
	}
	return outBuf.Bytes(), nil
}

func wrapGitErr(args []string, err error, stderr string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("git %s 失败: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr))
}

func gitCommonDir(ctx context.Context, dir string) (string, error) {
	s, err := runGit(ctx, dir, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(s)
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	return filepath.Clean(p), nil
}

func gitPrivateDir(ctx context.Context, dir string) (string, error) {
	s, err := runGit(ctx, dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	return filepath.Clean(strings.TrimSpace(s)), nil
}

// ensureGitExclude 将 .coagents/ 追加到 .git/info/exclude，不修改 tracked .gitignore。
func ensureGitExclude(ctx context.Context, repo string) error {
	common, err := gitCommonDir(ctx, repo)
	if err != nil {
		return err
	}
	infoDir := filepath.Join(common, "info")
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return err
	}
	excludeFile := filepath.Join(infoDir, "exclude")
	data, err := os.ReadFile(excludeFile)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == ".coagents/" {
			return nil
		}
	}
	prefix := ""
	if len(data) > 0 && !strings.HasSuffix(string(data), "\n") {
		prefix = "\n"
	}
	f, err := os.OpenFile(excludeFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(prefix + ".coagents/\n")
	return err
}

// NewManager 从经验证的 baseOID 创建 mission 分支（refs/heads/coagents/<run-id>/mission）。
// 若该分支已存在，要求其指向 baseOID，否则报错而不覆盖。
func NewManager(ctx context.Context, repo, runID, baseOID string) (*Manager, error) {
	if !isFullHexOID(baseOID) {
		return nil, fmt.Errorf("baseOID 必须是完整 40 位十六进制 OID: %q", baseOID)
	}
	mb, err := MissionBranch(runID)
	if err != nil {
		return nil, err
	}
	actualBase, err := runGit(ctx, repo, "rev-parse", "--verify", baseOID+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("baseOID 不是有效提交: %w", err)
	}
	if strings.TrimSpace(actualBase) != baseOID {
		return nil, fmt.Errorf("baseOID 未解析到自身提交: %s", strings.TrimSpace(actualBase))
	}
	ref := "refs/heads/" + mb
	if out, err := runGit(ctx, repo, "show-ref", "--verify", "--hash", ref); err == nil {
		if strings.TrimSpace(out) != baseOID {
			return nil, fmt.Errorf("mission 分支 %s 已存在且指向 %s，非 base %s", mb, strings.TrimSpace(out), baseOID)
		}
	} else if _, err := runGit(ctx, repo, "branch", mb, baseOID); err != nil {
		return nil, err
	}
	if err := ensureGitExclude(ctx, repo); err != nil {
		return nil, err
	}
	return &Manager{
		Repo:         repo,
		RunID:        runID,
		MissionRef:   ref,
		MissionBr:    mb,
		BaseOID:      baseOID,
		WorktreesDir: filepath.Join(repo, ".coagents", "worktrees", runID),
	}, nil
}

// CreateMissionWorktree 在指定路径以普通分支方式检出 mission 分支（非 detached）。
func (m *Manager) CreateMissionWorktree(ctx context.Context, wtPath string) error {
	if _, err := os.Stat(wtPath); err == nil {
		return fmt.Errorf("路径已存在: %s", wtPath)
	}
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		return err
	}
	_, err := runGit(ctx, m.Repo, "worktree", "add", wtPath, m.MissionBr)
	return err
}

// CreateMemberWorktree 从当前 mission HEAD 创建成员分支与 worktree。
func (m *Manager) CreateMemberWorktree(ctx context.Context, memberID string) (MemberWorktree, error) {
	return m.CreateMemberWorktreeAt(ctx, memberID, "")
}

// CreateMemberWorktreeAt 从指定 base（空则取当前 mission HEAD）创建成员 worktree。
// 先按路径探测与 MemberBranchExists（正确区分退出码 1=不存在与其它 git 错误）拒绝既有目标；再以独立的
// git branch 命令原子创建并取得成员分支所有权；末尾 git worktree add <path> <branch> 只 attach 已拥有分支。
// 外部并发同名分支若在预检后出现，本调用的 branch 创建失败、直接返回且不回滚删除外部分支；只有 branch 创建
// 成功后 worktree attach 失败（含 admin/path/checkout 失败）才用 fresh 超时 ctx 回滚本次自己的 branch、worktree
// path 与 admin 残留，绝不触碰调用前既有分支/路径/其它 worktree；回滚失败会把原错与如实遗留一并返回。
func (m *Manager) CreateMemberWorktreeAt(ctx context.Context, memberID, baseOID string) (MemberWorktree, error) {
	branch, err := MemberBranch(m.RunID, memberID)
	if err != nil {
		return MemberWorktree{}, err
	}
	wtPath := filepath.Join(m.WorktreesDir, memberID)
	if _, err := os.Stat(wtPath); err == nil {
		return MemberWorktree{}, fmt.Errorf("成员 worktree 路径已存在: %s", wtPath)
	} else if !os.IsNotExist(err) {
		return MemberWorktree{}, err
	}
	exists, err := MemberBranchExists(ctx, m.Repo, branch)
	if err != nil {
		return MemberWorktree{}, err
	}
	if exists {
		return MemberWorktree{}, fmt.Errorf("成员分支已存在（拒绝重名）: %s", branch)
	}
	if baseOID == "" {
		baseOID, err = m.CurrentMissionHEAD(ctx)
		if err != nil {
			return MemberWorktree{}, err
		}
	}
	if err := os.MkdirAll(m.WorktreesDir, 0o755); err != nil {
		return MemberWorktree{}, err
	}
	// 在创建前记录 worktree admin 目录已有条目；失败回滚时只清理“新增且 gitdir 指向本次 wtPath”的条目。
	var adminDir string
	var adminBefore map[string]bool
	if common, cdErr := gitCommonDir(ctx, m.Repo); cdErr == nil {
		adminDir = filepath.Join(common, "worktrees")
		if entries, rerr := os.ReadDir(adminDir); rerr == nil {
			adminBefore = make(map[string]bool, len(entries))
			for _, e := range entries {
				adminBefore[e.Name()] = true
			}
		} else if os.IsNotExist(rerr) {
			adminBefore = map[string]bool{}
		}
	}
	if err := memberWorktreeCreateBranch(ctx, m.Repo, branch, baseOID); err != nil {
		// branch 所有权边界：创建失败绝不进入回滚，避免误删预检后由外部并发建立的同名分支。
		return MemberWorktree{}, fmt.Errorf("创建成员分支 %s 失败: %w", branch, err)
	}
	if err := memberWorktreeAdd(ctx, m.Repo, wtPath, branch, baseOID); err != nil {
		rbErr := rollbackMemberWorktreeCreate(m.Repo, wtPath, branch, adminDir, adminBefore)
		if rbErr != nil {
			return MemberWorktree{}, fmt.Errorf("%w；回滚本次新建成员 worktree/branch 失败，遗留: %v", err, rbErr)
		}
		return MemberWorktree{}, err
	}
	return MemberWorktree{MemberID: memberID, Branch: branch, Path: wtPath, BaseOID: baseOID}, nil
}

// rollbackMemberWorktreeCreate 只针对本次调用在创建前确认不存在的精确成员 branch/wtPath 做回滚：
// fresh 15s ctx 下先尝试 git worktree remove --force --force，再清理由本次失败可能残留的 wtPath 目录、本次
// 新增且 gitdir 精确指向 wtPath 的 admin 条目，最后删除本次新建成员分支。既有 admin 条目（adminBefore 中已存在）
// 或无法证明归属的条目绝不触碰；返回的实际清理失败与原始 add 错误由调用方一并保留。
func rollbackMemberWorktreeCreate(repo, wtPath, branch, adminDir string, adminBefore map[string]bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), memberWorktreeRollbackTimeout)
	defer cancel()
	var errs []error
	// 路径/登记可能已由 git 创建；未登记时本命令报错可忽略，最终以实际残留为准。
	_, _ = memberWorktreeRollbackGit(ctx, repo, "worktree", "remove", "--force", "--force", wtPath)
	if _, statErr := os.Stat(wtPath); statErr == nil {
		if err := os.RemoveAll(wtPath); err != nil {
			errs = append(errs, fmt.Errorf("清理残留 worktree 路径 %s: %w", wtPath, err))
		}
	} else if !os.IsNotExist(statErr) {
		errs = append(errs, fmt.Errorf("检查残留 worktree 路径 %s: %w", wtPath, statErr))
	}
	if adminDir != "" && adminBefore != nil {
		if entries, rerr := os.ReadDir(adminDir); rerr == nil {
			for _, e := range entries {
				if adminBefore[e.Name()] || !e.IsDir() {
					continue
				}
				entryPath := filepath.Join(adminDir, e.Name())
				if !memberWorktreeAdminPointsTo(entryPath, wtPath) {
					continue
				}
				if err := os.RemoveAll(entryPath); err != nil {
					errs = append(errs, fmt.Errorf("清理残留 worktree admin %s: %w", entryPath, err))
				}
			}
		}
	}
	if err := rollbackCreatedMemberBranch(ctx, repo, branch); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// rollbackCreatedMemberBranch 删除本次新建的精确成员分支；查询失败时仍尝试强制删除并保留查询/删除错误。
func rollbackCreatedMemberBranch(ctx context.Context, repo, branch string) error {
	_, showErr := memberWorktreeRollbackGit(ctx, repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if showErr == nil {
		if _, delErr := memberWorktreeRollbackGit(ctx, repo, "branch", "-D", branch); delErr != nil {
			return fmt.Errorf("删除本次新建成员分支 %s 失败: %v", branch, delErr)
		}
		return nil
	}
	var ee *exec.ExitError
	if errors.As(showErr, &ee) && ee.ExitCode() == 1 {
		return nil // 分支不存在（尚未创建或已清理）
	}
	if _, delErr := memberWorktreeRollbackGit(ctx, repo, "branch", "-D", branch); delErr != nil {
		return fmt.Errorf("回滚本次新建成员分支 %s 失败（查询: %v；删除: %v）", branch, showErr, delErr)
	}
	return nil
}

// memberWorktreeAdminPointsTo 判断一个新增 admin 条目的 gitdir 是否精确指向本次 wtPath/.git。
func memberWorktreeAdminPointsTo(entryPath, wtPath string) bool {
	b, err := os.ReadFile(filepath.Join(entryPath, "gitdir"))
	if err != nil {
		return false
	}
	got := filepath.Clean(filepath.FromSlash(strings.TrimSpace(string(b))))
	want := filepath.Clean(filepath.Join(wtPath, ".git"))
	if runtime.GOOS == "windows" {
		return strings.EqualFold(got, want)
	}
	return got == want
}

// CreateReviewerWorktree 为 reviewer 创建独立 detached worktree 并核验 HEAD 精确等于 OID 且不在分支上。
func (m *Manager) CreateReviewerWorktree(ctx context.Context, memberID, oid string) (ReviewerWorktree, error) {
	return CreateReviewerWorktreeAt(ctx, m.Repo, m.WorktreesDir, memberID, oid)
}

// CreateReviewerWorktreeAt 在指定父目录下创建 detached reviewer worktree。
func CreateReviewerWorktreeAt(ctx context.Context, repo, parentDir, memberID, oid string) (ReviewerWorktree, error) {
	if err := validateMemberID(memberID); err != nil {
		return ReviewerWorktree{}, err
	}
	if !isFullHexOID(oid) {
		return ReviewerWorktree{}, fmt.Errorf("OID 必须是完整 40 位十六进制: %q", oid)
	}
	resolved, err := runGit(ctx, repo, "rev-parse", "--verify", oid+"^{commit}")
	if err != nil {
		return ReviewerWorktree{}, err
	}
	if strings.TrimSpace(resolved) != oid {
		return ReviewerWorktree{}, fmt.Errorf("OID 非精确提交: %s", oid)
	}
	wtPath := filepath.Join(parentDir, "review-"+memberID)
	if _, err := os.Stat(wtPath); err == nil {
		return ReviewerWorktree{}, fmt.Errorf("reviewer worktree 路径已存在: %s", wtPath)
	}
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return ReviewerWorktree{}, err
	}
	if _, err := runGit(ctx, repo, "worktree", "add", "--detach", wtPath, oid); err != nil {
		return ReviewerWorktree{}, err
	}
	head, err := runGit(ctx, wtPath, "rev-parse", "HEAD")
	if err != nil {
		return ReviewerWorktree{}, err
	}
	if strings.TrimSpace(head) != oid {
		return ReviewerWorktree{}, fmt.Errorf("reviewer HEAD %s 不等于目标 %s", strings.TrimSpace(head), oid)
	}
	// detached HEAD 时 symbolic-ref 退出码非 0 且无输出
	symOut, symErr := runGit(ctx, wtPath, "symbolic-ref", "-q", "HEAD")
	if symErr == nil || strings.TrimSpace(symOut) != "" {
		return ReviewerWorktree{}, fmt.Errorf("reviewer worktree 仍在分支上: %s", strings.TrimSpace(symOut))
	}
	return ReviewerWorktree{MemberID: memberID, OID: oid, Path: wtPath}, nil
}

// CurrentMissionHEAD 返回 mission 分支当前 OID。
func (m *Manager) CurrentMissionHEAD(ctx context.Context) (string, error) {
	out, err := runGit(ctx, m.Repo, "rev-parse", "--verify", m.MissionRef)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// CleanupWorktree 保守清理 worktree：默认绝不 force，也不删除分支引用。
// 若存在未提交改动或未合并到 keepRef 的提交且 allowDiscard=false，返回错误并保留现场。
func CleanupWorktree(ctx context.Context, repo, worktreePath, keepRef string, allowDiscard bool) error {
	dirty, err := WorktreeDirty(ctx, worktreePath)
	if err != nil {
		return err
	}
	merged := true
	if keepRef != "" {
		head, err := runGit(ctx, worktreePath, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if runGitBool(ctx, repo, "merge-base", "--is-ancestor", strings.TrimSpace(head), keepRef) != nil {
			merged = false
		}
	}
	if (dirty || !merged) && !allowDiscard {
		return fmt.Errorf("worktree %s 含未提交（dirty=%v）或未合并到 %s（merged=%v）内容，需显式授权后才可清理", worktreePath, dirty, keepRef, merged)
	}
	args := []string{"worktree", "remove"}
	if allowDiscard {
		// 仅调用方明确授权丢弃时才允许 force；绝不默认使用。
		args = append(args, "--force")
	}
	args = append(args, worktreePath)
	_, err = runGit(ctx, repo, args...)
	return err
}

// WorktreeDirty 检查工作区是否有未提交改动（含 staged、unstaged、untracked）。
func WorktreeDirty(ctx context.Context, dir string) (bool, error) {
	out, err := runGit(ctx, dir, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

func isFullHexOID(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}
