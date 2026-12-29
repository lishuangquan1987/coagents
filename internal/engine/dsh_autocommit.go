package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/dsh"
	"coagents/internal/worktree"
)

// acpClaudeDriverID 是 Engine 中 Claude ACP 实例绑定的 driver ID（与 discovery/driverboot 同口径）。
// BuildAgents 仅在证书门控的 Claude restricted 会话下构造该驱动；其写者无 shell/Git、不能写仓库外
// 的 linked-worktree Git 元数据，因此写步骤由 Engine 代提交 owns 内改动（规则与 DSH 写者相同）。
const acpClaudeDriverID = "acp-claude"

// autoCommitWriterChangesWithReason 处理受信受限写者（DSH workspace-write 或 Claude restricted，
// 首个写步骤、同成员后续包或 rework 续改）已实际写盘、但未能自行 commit 的情况：Windows 链接
// worktree 的 Git 元数据在工作区外，厂商沙箱拒绝 git add/commit。Engine 作为受信宿主，仅当相对
// 当前 HEAD 的所有已改/新增文件都位于该包 owns 内时，才把这些改动提交到当前成员分支；任何 owns
// 外改动都拒绝并交 needs-human，不替模型掩盖越界。commitDetail 写入提交消息披露实际受限原因。
//
// 审计范围是 index vs HEAD（已暂存）、工作树 vs HEAD（--no-renames）与未跟踪文件的并集，
// 防止“已暂存 owns 外内容但工作树还原”或 rename detection 隐藏源路径；提交后再次核对实际
// 提交路径全部属于已验集合。被 gitignore 的 owns 外文件不属于候选提交（不会进入 commit），
// 保留为已知边界。允许 HEAD 已从 baseOID 前进（模型先自行 commit、上一包合并后的候选、rework 的候选），
// 但要求 HEAD 是运行 base 的后代（分支被改写/孤儿历史拒绝）；若 HEAD==base 且干净则自然 no-op。
func autoCommitWriterChangesWithReason(ctx context.Context, baseOID, workDir, pkgID string, owns []string, commitDetail string) (bool, string, error) {
	if strings.TrimSpace(baseOID) == "" || strings.TrimSpace(workDir) == "" || strings.TrimSpace(pkgID) == "" {
		return false, "", nil
	}
	head, err := gitRevParse(ctx, workDir, "HEAD")
	if err != nil {
		return false, "", fmt.Errorf("读取写者 worktree HEAD: %w", err)
	}
	// 审计相对当前 HEAD（不是固定 base）：模型可能已自行提交部分工作、上一包候选或 rework 候选已在 HEAD。
	// 只允许仍从本次 run base 派生出的历史，拒绝被改写为孤儿/无关历史的成员分支。
	if _, err := gitOutputRead(ctx, workDir, "merge-base", "--is-ancestor", baseOID, "HEAD"); err != nil {
		return false, "", fmt.Errorf("写者 worktree HEAD 不是本次运行 base 的后代（分支被改写？），拒绝自动提交: %w", err)
	}
	stagedOut, err := gitOutputRead(ctx, workDir, "diff", "--cached", "--name-only", "-z", "--no-renames", "HEAD", "--")
	if err != nil {
		return false, "", fmt.Errorf("读取写者已暂存改动失败: %w", err)
	}
	trackedOut, err := gitOutputRead(ctx, workDir, "diff", "--name-only", "-z", "--no-renames", "HEAD", "--")
	if err != nil {
		return false, "", fmt.Errorf("读取写者已跟踪改动失败: %w", err)
	}
	untrackedOut, err := gitOutputRead(ctx, workDir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return false, "", fmt.Errorf("读取写者未跟踪文件失败: %w", err)
	}
	stageSet := make(map[string]bool)
	for _, raw := range collectNULPaths(stagedOut) {
		rel := normalizeAutoCommitRel(raw)
		if rel == "" {
			continue
		}
		// 已暂存的 .coagents 会随整索引提交进入候选，必须拒绝（正常该目录被 git exclude）。
		if strings.HasPrefix(strings.ToLower(rel), ".coagents/") {
			return false, "", fmt.Errorf("索引含暂存的 .coagents 路径 %q，拒绝自动提交（工作包 %s）", rel, pkgID)
		}
		if !ownsAllowsChangedPath(owns, rel) {
			return false, "", fmt.Errorf("索引中存在 owns 外的改动 %q，拒绝自动提交（工作包 %s）", rel, pkgID)
		}
		stageSet[rel] = true
	}
	for _, raw := range collectNULPaths(trackedOut, untrackedOut) {
		rel := normalizeAutoCommitRel(raw)
		if rel == "" {
			continue
		}
		// .coagents 是 Engine 管理的 handoff/outbox 区域，不属于代码候选提交；正常会被 git exclude。
		if strings.HasPrefix(strings.ToLower(rel), ".coagents/") {
			continue
		}
		if !ownsAllowsChangedPath(owns, rel) {
			return false, "", fmt.Errorf("工作区存在 owns 外的改动 %q，拒绝自动提交（工作包 %s）", rel, pkgID)
		}
		stageSet[rel] = true
	}
	if len(stageSet) == 0 {
		return false, "", nil
	}
	stage := make([]string, 0, len(stageSet))
	for rel := range stageSet {
		stage = append(stage, rel)
	}
	sort.Strings(stage)
	addArgs := append([]string{"add", "--"}, stage...)
	if _, err := gitOutput(ctx, workDir, addArgs...); err != nil {
		return false, "", fmt.Errorf("git add 写者改动失败: %w", err)
	}
	// 提交前复核 index 恰为已验路径集合（不含任何未验证/已暂存 .coagents 条目）。
	cachedAfterOut, err := gitOutputRead(ctx, workDir, "diff", "--cached", "--name-only", "-z", "--no-renames", "HEAD", "--")
	if err != nil {
		return false, "", fmt.Errorf("复核自动提交索引失败: %w", err)
	}
	cachedAfter := collectNULPaths(cachedAfterOut)
	for _, raw := range cachedAfter {
		rel := normalizeAutoCommitRel(raw)
		if !stageSet[rel] {
			return false, "", fmt.Errorf("拒绝自动提交：git add 后索引仍含未验证路径 %q（工作包 %s）", rel, pkgID)
		}
	}
	if len(cachedAfter) != len(stageSet) {
		return false, "", fmt.Errorf("拒绝自动提交：索引条目数 %d 与已验路径数 %d 不一致（工作包 %s）", len(cachedAfter), len(stageSet), pkgID)
	}
	msg := fmt.Sprintf("%s: delivered changes (auto-committed by coagents engine; %s)", pkgID, commitDetail)
	if _, err := gitOutput(ctx, workDir, "-c", "user.name=Coagents Engine", "-c", "user.email=coagents@engine.local", "commit", "-m", msg); err != nil {
		return false, "", fmt.Errorf("git commit 写者改动失败: %w", err)
	}
	// 提交后复核：新提交实际包含的路径必须全部属于已验集合，不能夹带 any 未验证路径。
	shownOut, err := gitOutputRead(ctx, workDir, "diff-tree", "--no-commit-id", "--name-only", "-r", "-z", "--no-renames", "HEAD")
	if err != nil {
		return false, "", fmt.Errorf("复核自动提交内容失败: %w", err)
	}
	for _, raw := range collectNULPaths(shownOut) {
		rel := normalizeAutoCommitRel(raw)
		if !stageSet[rel] {
			return false, "", fmt.Errorf("自动提交校验失败：提交包含未验证路径 %q（工作包 %s）", rel, pkgID)
		}
	}
	newHead, err := gitRevParse(ctx, workDir, "HEAD")
	if err != nil {
		return false, "", fmt.Errorf("读取自动提交后 HEAD 失败: %w", err)
	}
	if newHead == "" || strings.EqualFold(newHead, head) {
		return false, "", fmt.Errorf("自动提交后 HEAD 未前进（仍为 %s）", head)
	}
	return true, newHead, nil
}

// autoCommitDSHWriterChanges 保留原有 DSH helper 签名与提交消息，供既有 DSH 自动提交测试直接验证。
func autoCommitDSHWriterChanges(ctx context.Context, baseOID, workDir, pkgID string, owns []string) (bool, string, error) {
	return autoCommitWriterChangesWithReason(ctx, baseOID, workDir, pkgID, owns, "DSH sandbox cannot write linked-worktree git metadata")
}

func normalizeAutoCommitRel(raw string) string {
	// git 的路径输出（含 -z）始终以 "/" 分隔，不再把反斜杠当分隔符：Linux 上真实文件名可含 "\"，
	// 无条件替换会让两个不同文件在 allow-list/复核中混同。owns 侧的反斜杠由 safeRelativePath 规范化。
	rel := strings.TrimPrefix(raw, "./")
	rel = path.Clean(rel)
	if rel == "." || rel == "" {
		return ""
	}
	return rel
}

func autoCommitPathFold(s string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(s)
	}
	return s
}

// ownsAllowsChangedPath 用工作包 owns 的规范化相对路径做 allow-list：允许 exact 文件或 owns 目录下文件；
// 大小写折叠只在默认大小写不敏感的平台（Windows/macOS）启用，Linux 保持大小写敏感；拒绝绝对路径与 ..。
func ownsAllowsChangedPath(owns []string, rel string) bool {
	rel = normalizeAutoCommitRel(rel)
	if rel == "" || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "../") || rel == ".." {
		return false
	}
	for _, own := range owns {
		o, err := safeRelativePath(own)
		if err != nil || o == "" {
			continue
		}
		ownClean := path.Clean(strings.ReplaceAll(o, "\\", "/"))
		ownFold, relFold := autoCommitPathFold(ownClean), autoCommitPathFold(rel)
		if relFold == ownFold || strings.HasPrefix(relFold, ownFold+"/") {
			return true
		}
	}
	return false
}

func collectNULPaths(parts ...string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0)
	for _, p := range parts {
		for _, item := range strings.Split(p, "\x00") {
			if item == "" || seen[item] {
				continue
			}
			seen[item] = true
			out = append(out, item)
		}
	}
	return out
}

// gitAbsPath 解析 git rev-parse 的路径输出（可能相对 dir），返回 clean 绝对路径。
func gitAbsPath(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitOutputRead(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	p := filepath.FromSlash(strings.TrimSpace(out))
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

// sameExistingDir 用 os.SameFile（文件身份）而不是字符串比较两个已存在目录。
// 仓库路径可经 junction/symlink 访问（例如 Windows mklink /J、subst，macOS /var → /private/var）：
// linked worktree 的 git --git-common-dir 常返回绝对真实路径，而主仓库返回相对 .git 后拼出链接路径；
// 两者字符串不同但确是同一目录，不能因此把合法成员 worktree 误判为 .git 被改写。
func sameExistingDir(a, b string) (bool, error) {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false, errors.New("目录路径为空")
	}
	fa, err := os.Stat(a)
	if err != nil {
		return false, fmt.Errorf("无法读取目录 %s: %w", a, err)
	}
	fb, err := os.Stat(b)
	if err != nil {
		return false, fmt.Errorf("无法读取目录 %s: %w", b, err)
	}
	if !fa.IsDir() || !fb.IsDir() {
		return false, nil
	}
	return os.SameFile(fa, fb), nil
}

// dshMemberWorktreeDir 返回产品 worktree.Manager 约定的成员 linked worktree 路径。
func dshMemberWorktreeDir(repo, runID, memberID string) string {
	return filepath.Join(repo, ".coagents", "worktrees", runID, memberID)
}

// verifyDSHMemberWorktreeIdentity 在自动提交前确认：
//  1. workDir 精确等于本次 run 的成员链接 worktree（<repo>/.coagents/worktrees/<run>/<member>）；
//  2. 当前分支精确等于成员分支 coagents/<run>/<member>（拒绝 main/其它分支或 detached）；
//  3. workDir 与主仓库的 Git common dir 相同（拒绝模型把 .git 文件改指向本地仓库绕过沙箱）。
//
// 目录比较用文件身份（os.SameFile）以兼容 junction/symlink 仓库路径。
// 任一不满足都返回错误交 needs-human；绝不把提交落到 main/用户分支或伪 Git 仓库。
func verifyDSHMemberWorktreeIdentity(ctx context.Context, repo, workDir, runID, memberID string) error {
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(workDir) == "" || strings.TrimSpace(runID) == "" || strings.TrimSpace(memberID) == "" {
		return errors.New("缺少 repo/run/member/worktree，无法核对成员 worktree 身份")
	}
	wantBranch, err := worktree.MemberBranch(runID, memberID)
	if err != nil {
		return fmt.Errorf("计算成员分支失败: %w", err)
	}
	wantDir := dshMemberWorktreeDir(repo, runID, memberID)
	wdAbs, err := filepath.Abs(workDir)
	if err != nil {
		return fmt.Errorf("解析 worktree 路径失败: %w", err)
	}
	wantAbs, err := filepath.Abs(wantDir)
	if err != nil {
		return fmt.Errorf("解析成员 worktree 期望路径失败: %w", err)
	}
	sameDir, dirErr := sameExistingDir(wdAbs, wantAbs)
	if dirErr != nil || !sameDir {
		return fmt.Errorf("worktree %s 不是本次成员 worktree %s，拒绝自动提交（不允许推进 main/仓库根/其它分支）", wdAbs, wantAbs)
	}
	actualBranch, err := gitOutputRead(ctx, workDir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return fmt.Errorf("读取成员 worktree 当前分支失败（detached 或非 Git 目录？）: %w", err)
	}
	if strings.TrimSpace(actualBranch) != wantBranch {
		return fmt.Errorf("当前分支 %q 不是成员分支 %q，拒绝自动提交", strings.TrimSpace(actualBranch), wantBranch)
	}
	actualCommon, err := gitAbsPath(ctx, workDir, "rev-parse", "--git-common-dir")
	if err != nil {
		return fmt.Errorf("读取 worktree Git common dir 失败: %w", err)
	}
	wantCommon, err := gitAbsPath(ctx, repo, "rev-parse", "--git-common-dir")
	if err != nil {
		return fmt.Errorf("读取仓库 Git common dir 失败: %w", err)
	}
	sameCommon, commonErr := sameExistingDir(actualCommon, wantCommon)
	if commonErr != nil || !sameCommon {
		return fmt.Errorf("成员 worktree 的 Git common dir %s 不等于仓库 %s（.git 指针被改写？），拒绝自动提交", actualCommon, wantCommon)
	}
	return nil
}

// dshWriterAutoCommitNeeded 只读判断该步骤是否确实需要 Engine 代提交：HEAD 仍等于 baseOID，
// 且存在已暂存、工作树已跟踪改动或未跟踪（排除 .coagents/）的路径。
// 用于非成员 worktree（如 legacy 仓库根）：已自行提交（HEAD 已前进）或无可交付改动时保持原 no-op，
// 避免新 guard 误伤；确实有改动时 wrapper 仍以身份错误交 needs-human，绝不提交到 main/其它分支。
func dshWriterAutoCommitNeeded(ctx context.Context, baseOID, workDir string) (bool, error) {
	head, err := gitRevParse(ctx, workDir, "HEAD")
	if err != nil {
		return false, fmt.Errorf("读取写者 worktree HEAD: %w", err)
	}
	if !strings.EqualFold(head, baseOID) {
		return false, nil
	}
	stagedOut, err := gitOutputRead(ctx, workDir, "diff", "--cached", "--name-only", "-z", "--no-renames", "HEAD", "--")
	if err != nil {
		return false, fmt.Errorf("读取写者已暂存改动失败: %w", err)
	}
	if stagedOut != "" {
		// 包括已暂存的 .coagents：交给身份检查拒绝更保守（helper 也会拒绝暂存 .coagents）。
		return true, nil
	}
	trackedOut, err := gitOutputRead(ctx, workDir, "diff", "--name-only", "-z", "--no-renames", "HEAD", "--")
	if err != nil {
		return false, fmt.Errorf("读取写者已跟踪改动失败: %w", err)
	}
	untrackedOut, err := gitOutputRead(ctx, workDir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return false, fmt.Errorf("读取写者未跟踪文件失败: %w", err)
	}
	for _, raw := range collectNULPaths(trackedOut, untrackedOut) {
		rel := normalizeAutoCommitRel(raw)
		if rel == "" || strings.HasPrefix(strings.ToLower(rel), ".coagents/") {
			continue
		}
		return true, nil
	}
	return false, nil
}

// writerCommitGuidance 给由 Engine 代提交的受限写者追加提示：
//   - DSH：Windows 链接 worktree 下 DSH 沙箱禁止写 Git 元数据（index/objects 在工作区外）；禁止
//     模型自行改写 .git/建本地替代仓库，由 Engine 在交付后按 owns 自动提交，若模型能找到合法提交
//     方式仍可正常 commit，本函数只是约束/告知。
//   - Claude restricted：无 shell/Git，不能提交；应直接用文件编辑工具写 owns 内真实文件并交付
//     outbox 报告，由 Engine 在交付后仅把 owns 内真实改动自动提交到成员分支。
//
// 其它驱动/未绑定成员返回空，不改变原行为；调用点只用于写者 prompt，只读步骤不追加本指引。
func writerCommitGuidance(sess *SessionState, member agent.MemberID) string {
	if sess == nil {
		return ""
	}
	mb, ok := sess.Bindings[string(member)]
	if !ok {
		return ""
	}
	switch mb.Driver {
	case dsh.Name:
		return "\n【Git 提交说明（DSH 链接 worktree）】\n" +
			"- 如果 git add/commit 被沙箱拒绝（Git 元数据位于工作区外）：不要改写 `.git` 文件、不要创建 `.gitlocal` 或任何本地替代 Git 仓库；保留 owns 内真实文件改动和 outbox 报告，并如实说明未能提交。\n" +
			"- Engine 会在本次交付后，仅把 owns 内的真实改动自动提交到你的成员分支（提交作者为 Coagents Engine，消息披露 auto-committed）；任何 owns 外改动都会被拒绝。\n" +
			"- 可以正常运行只读 git 查询/go test 等检查；只是不要尝试绕过沙箱写 Git 元数据。\n"
	case acpClaudeDriverID:
		return "\n【Git 提交说明（Claude restricted 写者）】\n" +
			"- 你没有 shell/终端，也不能写 `.git` 或执行 git add/commit；不要改写 `.git` 文件、不要创建 `.gitlocal` 或任何本地替代 Git 仓库。\n" +
			"- 直接使用文件编辑工具把改动写入 owns 内真实文件，并按角色要求在 outbox 交付报告（报告中如实说明未自行提交）。\n" +
			"- Engine 会在本次交付后，仅把 owns 内的真实改动自动提交到你的成员分支（提交作者为 Coagents Engine，消息披露 auto-committed）；任何 owns 外改动都会被拒绝。\n"
	default:
		return ""
	}
}

// autoCommitWriterInfo 返回允许 Engine 自动提交的受限写者驱动信息；其它驱动不做代提交。
func autoCommitWriterInfo(driver string) (label, reason, commitDetail string, ok bool) {
	switch driver {
	case dsh.Name:
		return "DSH", "DSH 沙箱拒绝写链接 worktree 的 Git 元数据", "DSH sandbox cannot write linked-worktree git metadata", true
	case acpClaudeDriverID:
		return "Claude restricted", "Claude restricted 无 shell/Git，无法写链接 worktree 的 Git 元数据", "Claude restricted writer has no shell/Git and cannot write linked-worktree git metadata", true
	default:
		return "", "", "", false
	}
}

// autoCommitWriterChanges 只在真实 DSH 或 Claude restricted 写步骤上尝试；其它驱动与只读步骤保持原行为。
// 失败不吞：返回错误由 finishStep 标记 needs-human，并保留现场供人工检查/提交。
func (e *Engine) autoCommitWriterChanges(st *RunState, pkg *PackageState, step *Step) error {
	if st == nil || pkg == nil || step == nil || step.ReadOnly {
		return nil
	}
	label, reason, commitDetail, ok := autoCommitWriterInfo(step.Driver)
	if !ok {
		return nil
	}
	workDir := firstNonEmpty(step.Worktree, step.Cwd, st.Cwd)
	if workDir == "" {
		return fmt.Errorf("%s 写者自动提交：worktree/cwd 为空", label)
	}
	repo := firstNonEmpty(st.Repo, e.repo)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// 先判定 workDir 是否为本次成员 worktree 目录（文件身份，兼容 junction/symlink 别名）。
	// 若不是（例如 legacy 仓库根）：仅当确实需要 Engine 代提交（HEAD==base 且有改动）才报身份错误；
	// 已自行提交（HEAD 已前进）或无可交付改动时保持原 no-op，不因新 guard 改变既有流程结果。
	memberDir, dirErr := sameExistingDir(workDir, dshMemberWorktreeDir(repo, st.ID, string(step.MemberID)))
	if dirErr != nil || !memberDir {
		needed, needErr := dshWriterAutoCommitNeeded(ctx, st.BaseOID, workDir)
		if needErr == nil && !needed {
			return nil
		}
		if err := verifyDSHMemberWorktreeIdentity(ctx, repo, workDir, st.ID, string(step.MemberID)); err != nil {
			return fmt.Errorf("%s 写者自动提交安全检查失败: %w", label, err)
		}
		// 理论上不可达：非成员目录路径但 verify 通过（比如目录后创建）；保守返回 no-op。
		return nil
	}
	if err := verifyDSHMemberWorktreeIdentity(ctx, repo, workDir, st.ID, string(step.MemberID)); err != nil {
		return fmt.Errorf("%s 写者自动提交安全检查失败: %w", label, err)
	}
	committed, sha, err := autoCommitWriterChangesWithReason(ctx, st.BaseOID, workDir, pkg.ID, pkg.Owns, commitDetail)
	if err != nil {
		return fmt.Errorf("%s 写者自动提交失败: %w", label, err)
	}
	if committed {
		// Engine 已逐路径验证 owns 并成功提交真实文件改动，这是写证据：Claude restricted ACP 不产生
		// DSH 式写工具事件，不能因此把已提交的真实写入留成 WriteUnknown；记录后 auto-review 才能派发。
		// 只在 committed=true 时标记，只读/无非 owns 改动/越界/失败仍不标 written。
		step.WriteState = WriteWritten
		step.Reason = fmt.Sprintf("%s 写者实际改动已由 Engine 自动提交（%s）；原因：%s", label, sha, reason)
	}
	return nil
}
