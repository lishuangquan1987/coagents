package worktree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// MergeOptions 描述一次受控合并请求。
type MergeOptions struct {
	Repo       string
	MissionRef string
	WorkDir    string // 执行 merge 的目标工作树目录（须已检出目标分支）
	OriginH    string
	SourceS    string
	AuditDir   string

	IntentID   string
	ActionID   string
	RunID      string
	PackageID  string
	RuleDigest string

	Mode     string // "auto" 或 "manual"
	Owns     []string
	BaseOID  string
	Approval Approval

	// HookAfterMerge 仅用于测试在 git merge 成功后、result journal 落盘前注入崩溃。
	HookAfterMerge func(m MergedFact) error
}

// MergedFact 是 git 提交对象的事实三元组。
type MergedFact struct {
	Commit  string
	Tree    string
	Parents []string
}

// InspectMergeCommit 用 rev-parse / rev-list 读取 M 的真实 tree 与 parents。
func InspectMergeCommit(ctx context.Context, repo, commit string) (MergedFact, error) {
	rev, err := runGit(ctx, repo, "rev-parse", "--verify", commit+"^{commit}")
	if err != nil {
		return MergedFact{}, err
	}
	m := strings.TrimSpace(rev)
	tree, err := runGit(ctx, repo, "rev-parse", m+"^{tree}")
	if err != nil {
		return MergedFact{}, err
	}
	plist, err := runGit(ctx, repo, "rev-list", "--parents", "-n", "1", m)
	if err != nil {
		return MergedFact{}, err
	}
	fields := strings.Fields(plist)
	parents := []string{}
	if len(fields) > 1 {
		parents = append(parents, fields[1:]...)
	}
	return MergedFact{Commit: m, Tree: strings.TrimSpace(tree), Parents: parents}, nil
}

// VerifyMergeCommit 检查 M 恰有两个 parent 且顺序精确为 [H, S]，不信分支名或字符串包含。
func VerifyMergeCommit(ctx context.Context, repo, m, h, s string) error {
	fact, err := InspectMergeCommit(ctx, repo, m)
	if err != nil {
		return err
	}
	if len(fact.Parents) != 2 || fact.Parents[0] != h || fact.Parents[1] != s {
		return fmt.Errorf("merge %s parents = %v，期望精确 [%s %s]", fact.Commit, fact.Parents, h, s)
	}
	return nil
}

// IsMergedInto 核验 ancestor 是否为 ref（分支/commit）的祖先。
func IsMergedInto(ctx context.Context, repo, ancestor, ref string) bool {
	return runGitBool(ctx, repo, "merge-base", "--is-ancestor", ancestor, ref) == nil
}

// CanStartPackage 判断 pkg 是否可立即开始。
// 重叠包须在前包已确认合并进当前 missionHead（祖先核验，不只看 Status 字符串）且 pkg.Base 等于最新 missionHead 时放行。
func CanStartPackage(ctx context.Context, repo string, pkg PackageSpec, others []PackageState, missionHead string) (bool, string) {
	if missionHead == "" || pkg.Base == "" {
		return false, "缺少 mission HEAD 或包 Base OID"
	}
	if pkg.Base != missionHead {
		return false, "包 Base 未基于最新 mission HEAD，需先基于最新 mission 快照开始"
	}
	for _, other := range others {
		if other.ID == pkg.ID {
			continue
		}
		overlap := ownsListsOverlap(pkg.Owns, other.Owns)
		if other.Status == "published" {
			// 必须能通过祖先关系核实 MergeCommit 确已落入当前 missionHead
			if other.MergeCommit == "" || !IsMergedInto(ctx, repo, other.MergeCommit, missionHead) {
				if overlap {
					return false, "前包声明已发布但 MergeCommit 未能核实为当前 mission HEAD 祖先: " + other.ID
				}
			}
			continue
		}
		// running / passed / conflict / unknown 等未确认落进 mission 的状态均占用其 owns
		if overlap {
			return false, "owns 与未完成发布的包重叠，需等待其通过并合入 mission: " + other.ID
		}
	}
	return true, ""
}

func ownsListsOverlap(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			na, ea := normalizeOwnPath(x)
			nb, eb := normalizeOwnPath(y)
			if ea != nil || eb != nil {
				return true // 非法 owns 保守视为冲突
			}
			if pathsOverlap(na, nb) {
				return true
			}
		}
	}
	return false
}

// Merge 按精确 OID 把 SourceS 合入 mission：先持久化 intent，再核验 HEAD 未移动、工作树干净、授权与范围，
// 执行 git merge --no-ff --no-edit，核验 M 的 parents/tree 后写回 done。
// 冲突时保留现场（绝不 merge --abort），返回 NeedsHuman=true 的结果与冲突文件列表。
func Merge(ctx context.Context, opts MergeOptions) (PublicationResult, error) {
	intent, err := preparePublication(ctx, opts)
	if err != nil {
		return PublicationResult{}, err
	}
	if opts.WorkDir == "" {
		return PublicationResult{}, errors.New("MergeOptions.WorkDir 必须指定检出 mission 分支的工作树")
	}
	auditPath := intentFilePath(opts.AuditDir, intent.IntentID)

	// 幂等：已有同 intent 的记录时，内容完全一致且已完成才直接返回；任何字段不同拒绝重放
	if rec, ok, err := loadPublicationRecord(opts.AuditDir, intent.IntentID); err == nil && ok {
		sameContent := rec.Intent.OriginH == intent.OriginH && rec.Intent.SourceS == intent.SourceS &&
			rec.Intent.RuleDigest == intent.RuleDigest && rec.Intent.ActionID == intent.ActionID &&
			rec.Intent.MissionRef == intent.MissionRef
		if rec.Result != nil && rec.Status == "done" && sameContent {
			fact, fErr := InspectMergeCommit(ctx, opts.Repo, rec.Result.MergeSHA)
			if fErr == nil && verifyMergeTreeStrict(ctx, opts.Repo, intent.OriginH, intent.SourceS, fact) == nil {
				return *rec.Result, nil
			}
		}
		if rec.Status == "failed" && sameContent {
			// 上次执行前失败（未产生 git 副作用），允许同 action 重新校验后执行
		} else {
			return PublicationResult{Status: "blocked", NeedsHuman: true, Detail: "同 action/intent 已存在记录，拒绝非一致重放"}, fmt.Errorf("%w: 同 actionID 重复或非一致重放", ErrApprovalMismatch)
		}
	}

	// 副作用前先落 intent（原子写）
	if err := saveIntent(auditPath, intent); err != nil {
		return PublicationResult{}, err
	}

	// 再次核验目标分支绑定、CAS（ref 与 HEAD 均为 OriginH）与工作树干净度
	if err := ensureCleanAndAt(ctx, opts.WorkDir, intent.MissionRef, intent.OriginH); err != nil {
		res := PublicationResult{IntentID: intent.IntentID, ActionID: intent.ActionID, OriginH: intent.OriginH, SourceS: intent.SourceS, Status: "failed", NeedsHuman: true, Detail: err.Error()}
		saveErr := saveResult(opts.AuditDir, intent, res)
		return res, errors.Join(err, wrapAuditWriteErr(saveErr, "写入 pre-merge 失败记录失败"))
	}

	_, mergeStderr, mergeErr := runGitRaw(ctx, opts.WorkDir, "merge", "--no-ff", "--no-edit", intent.SourceS)
	if mergeErr != nil {
		conflicts, cErr := conflictFiles(ctx, opts.WorkDir)
		if len(conflicts) > 0 || isUnmergedState(ctx, opts.WorkDir) {
			res := PublicationResult{
				IntentID: intent.IntentID, ActionID: intent.ActionID,
				OriginH: intent.OriginH, SourceS: intent.SourceS,
				NeedsHuman: true, Conflicts: conflicts, Status: "conflict",
				Detail: strings.TrimSpace(mergeStderr),
			}
			// 保留冲突现场与候选提交，绝不 merge --abort；审计写失败也必须向上返回
			saveErr := saveResult(opts.AuditDir, intent, res)
			return res, errors.Join(
				fmt.Errorf("%w: 合并冲突文件 %v", ErrNeedsHuman, conflicts),
				cErr, wrapAuditWriteErr(saveErr, "写入冲突审计记录失败"),
			)
		}
		res := PublicationResult{IntentID: intent.IntentID, ActionID: intent.ActionID, OriginH: intent.OriginH, SourceS: intent.SourceS, Status: "failed", NeedsHuman: true, Detail: mergeErr.Error()}
		saveErr := saveResult(opts.AuditDir, intent, res)
		return res, errors.Join(mergeErr, cErr, wrapAuditWriteErr(saveErr, "写入 merge 失败记录失败"))
	}

	m, err := InspectMergeCommit(ctx, opts.WorkDir, "HEAD")
	if err != nil {
		return PublicationResult{}, err
	}

	// merge 后同时核验 MissionRef、HEAD 与当前 symbolic-ref 均精确指向 M，杜绝 detached 或 ref 脱节谎报 done
	refOID, refErr := runGit(ctx, opts.WorkDir, "rev-parse", "--verify", intent.MissionRef)
	headOID, headErr := runGit(ctx, opts.WorkDir, "rev-parse", "HEAD")
	symRef, symErr := runGit(ctx, opts.WorkDir, "symbolic-ref", "-q", "HEAD")
	postOK := refErr == nil && headErr == nil && symErr == nil &&
		strings.TrimSpace(refOID) == m.Commit && strings.TrimSpace(headOID) == m.Commit &&
		strings.TrimSpace(symRef) == intent.MissionRef

	if !postOK {
		detail := fmt.Sprintf("merge 后 ref/HEAD 与 M=%s 不一致: MissionRef=%q(%v), HEAD=%q(%v), symref=%q(%v)",
			m.Commit, strings.TrimSpace(refOID), refErr, strings.TrimSpace(headOID), headErr, strings.TrimSpace(symRef), symErr)
		res := PublicationResult{IntentID: intent.IntentID, ActionID: intent.ActionID, MergeSHA: m.Commit, Tree: m.Tree, Parents: m.Parents, OriginH: intent.OriginH, SourceS: intent.SourceS, Status: "unknown", NeedsHuman: true, Detail: detail}
		saveErr := saveResult(opts.AuditDir, intent, res)
		return res, errors.Join(ErrMovedHead, errors.New(detail), wrapAuditWriteErr(saveErr, "写入 post-merge 异常记录失败"))
	}

	if err := verifyMergedTree(ctx, opts.WorkDir, intent.OriginH, intent.SourceS, m); err != nil {
		res := PublicationResult{IntentID: intent.IntentID, ActionID: intent.ActionID, MergeSHA: m.Commit, Tree: m.Tree, Parents: m.Parents, OriginH: intent.OriginH, SourceS: intent.SourceS, Status: "unknown", NeedsHuman: true, Detail: err.Error()}
		saveErr := saveResult(opts.AuditDir, intent, res)
		return res, errors.Join(err, wrapAuditWriteErr(saveErr, "写入 tree 不符审计记录失败"))
	}

	if opts.HookAfterMerge != nil {
		// 仅供测试故障注入：模拟「git merge 已写、journal 未落」崩溃，不写 result
		if err := opts.HookAfterMerge(m); err != nil {
			return PublicationResult{}, err
		}
	}

	res := PublicationResult{
		IntentID: intent.IntentID, ActionID: intent.ActionID,
		MergeSHA: m.Commit, Tree: m.Tree, Parents: m.Parents,
		OriginH: intent.OriginH, SourceS: intent.SourceS,
		Status: "done",
	}
	if err := saveResult(opts.AuditDir, intent, res); err != nil {
		// merge 已产生 M 但 done 落盘失败：明确返回 M OID 与错误，供调用方触发 ReconcilePublication
		return res, fmt.Errorf("git merge 已产生提交 %s，但写入 done 审计记录失败（请调用 ReconcilePublication 对账）: %w", m.Commit, err)
	}
	return res, nil
}

func wrapAuditWriteErr(err error, msg string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", msg, err)
}

func preparePublication(ctx context.Context, opts MergeOptions) (PublicationIntent, error) {
	intentID := opts.IntentID
	if intentID == "" {
		intentID = opts.ActionID
	}
	if intentID == "" || opts.ActionID == "" {
		return PublicationIntent{}, errors.New("IntentID/ActionID 不能为空")
	}
	if opts.AuditDir == "" {
		return PublicationIntent{}, errors.New("AuditDir 不能为空")
	}
	originH, sourceS := opts.OriginH, opts.SourceS
	if !isFullHexOID(originH) || !isFullHexOID(sourceS) {
		return PublicationIntent{}, fmt.Errorf("OriginH 与 SourceS 必须是完整 40 位 OID: %q, %q", originH, sourceS)
	}
	resolvedH, err := runGit(ctx, opts.Repo, "rev-parse", "--verify", originH+"^{commit}")
	if err != nil || strings.TrimSpace(resolvedH) != originH {
		return PublicationIntent{}, fmt.Errorf("OriginH 不是精确已解析提交: %s", originH)
	}
	resolvedS, err := runGit(ctx, opts.Repo, "rev-parse", "--verify", sourceS+"^{commit}")
	if err != nil || strings.TrimSpace(resolvedS) != sourceS {
		return PublicationIntent{}, fmt.Errorf("SourceS 不是精确已解析提交: %s", sourceS)
	}

	if err := checkApprovalAndScope(ctx, opts); err != nil {
		return PublicationIntent{}, err
	}

	approvedTree, err := runGit(ctx, opts.Repo, "rev-parse", sourceS+"^{tree}")
	if err != nil {
		return PublicationIntent{}, err
	}
	// 必须显式指定 refs/heads/... 目标分支，绝不从 WorkDir 当前分支（可能是 main）隐式推断
	missionRef := strings.TrimSpace(opts.MissionRef)
	if missionRef == "" || !strings.HasPrefix(missionRef, "refs/heads/") {
		return PublicationIntent{}, fmt.Errorf("MergeOptions.MissionRef 必须是明确的 refs/heads/... 分支引用，实际: %q", missionRef)
	}
	return PublicationIntent{
		IntentID: intentID, ActionID: opts.ActionID,
		RunID: opts.RunID, PackageID: opts.PackageID,
		Repo: opts.Repo, MissionRef: missionRef, MissionBr: strings.TrimPrefix(missionRef, "refs/heads/"),
		OriginH: originH, SourceS: sourceS, ApprovedTree: strings.TrimSpace(approvedTree),
		RuleDigest: opts.RuleDigest, Status: "intent_saved",
	}, nil
}

func checkApprovalAndScope(ctx context.Context, opts MergeOptions) error {
	ap := opts.Approval
	if ap.SourceSHA != opts.SourceS {
		return fmt.Errorf("%w: 审批 SHA %s != 候选 %s", ErrApprovalMismatch, ap.SourceSHA, opts.SourceS)
	}
	switch opts.Mode {
	case "auto":
		if ap.Kind != "auto" || !ap.Passed {
			return fmt.Errorf("%w: auto 合并要求审核结论 Passed", ErrApprovalMismatch)
		}
		if ap.RuleDigest != opts.RuleDigest {
			return fmt.Errorf("%w: 规则摘要变化", ErrApprovalMismatch)
		}
	case "manual":
		if ap.Kind != "manual" || !ap.Passed {
			return fmt.Errorf("%w: manual 合并要求人工具名确认 Passed", ErrApprovalMismatch)
		}
	default:
		return fmt.Errorf("%w: 非法合并模式 %q", ErrApprovalMismatch, opts.Mode)
	}
	// 手动批准同样不能跳过范围审计：owns、base 必须与审批一致
	if len(opts.Owns) == 0 || ap.BaseOID == "" || ap.BaseOID != opts.BaseOID || !sameOwns(ap.Owns, opts.Owns) {
		return fmt.Errorf("%w: 审批 base/owns 与实际不一致或为空", ErrApprovalMismatch)
	}
	return AuditDiff(ctx, opts.Repo, opts.BaseOID, opts.SourceS, opts.Owns)
}

func sameOwns(a, b []string) bool {
	na, ea := validateOwns(a)
	nb, eb := validateOwns(b)
	if ea != nil || eb != nil || len(na) != len(nb) {
		return false
	}
	ma := map[string]bool{}
	for _, x := range na {
		ma[x] = true
	}
	for _, y := range nb {
		if !ma[y] {
			return false
		}
	}
	return true
}

func ensureCleanAndAt(ctx context.Context, workDir, missionRef, originH string) error {
	// 校验 WorkDir 当前检出的 symbolic-ref 精确等于目标 MissionRef，防止误合入 main 或 detached HEAD
	symRef, err := runGit(ctx, workDir, "symbolic-ref", "-q", "HEAD")
	if err != nil || strings.TrimSpace(symRef) != missionRef {
		return fmt.Errorf("%w: 目标工作树 %s 当前分支引用为 %q（非分离分支检查 err=%v），拒绝合入非目标分支 %s",
			ErrMovedHead, workDir, strings.TrimSpace(symRef), err, missionRef)
	}
	refHead, err := runGit(ctx, workDir, "rev-parse", "--verify", missionRef)
	if err != nil {
		return err
	}
	if strings.TrimSpace(refHead) != originH {
		return fmt.Errorf("%w: 目标分支 %s 当前 ref=%s != OriginH %s", ErrMovedHead, missionRef, strings.TrimSpace(refHead), originH)
	}
	head, err := runGit(ctx, workDir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if strings.TrimSpace(head) != originH {
		return fmt.Errorf("%w: 当前 HEAD %s != OriginH %s", ErrMovedHead, strings.TrimSpace(head), originH)
	}
	// 检查是否已有未完成的 merge 状态
	if isUnmergedState(ctx, workDir) {
		return fmt.Errorf("%w: 目标工作树存在未完成 merge", ErrDirtyTarget)
	}
	dirty, err := WorktreeDirty(ctx, workDir)
	if err != nil {
		return err
	}
	if dirty {
		return ErrDirtyTarget
	}
	return nil
}

func conflictFiles(ctx context.Context, workDir string) ([]string, error) {
	out, err := runGit(ctx, workDir, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range strings.Split(out, "\n") {
		if strings.TrimSpace(f) != "" {
			files = append(files, strings.TrimSpace(f))
		}
	}
	return files, nil
}

func isUnmergedState(ctx context.Context, workDir string) bool {
	gd, err := gitPrivateDir(ctx, workDir)
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(gd, "MERGE_HEAD"))
	return err == nil
}

func verifyMergedTree(ctx context.Context, workDir, h, s string, m MergedFact) error {
	if err := VerifyMergeCommit(ctx, workDir, m.Commit, h, s); err != nil {
		return err
	}
	expectedTree, err := expectedMergeTree(ctx, workDir, h, s)
	if err != nil {
		return err
	}
	if expectedTree != m.Tree {
		return fmt.Errorf("merge tree %s 与预期 merge-tree %s 不一致", m.Tree, expectedTree)
	}
	return nil
}

func expectedMergeTree(ctx context.Context, repo, h, s string) (string, error) {
	// 非冲突自动合并结果应与 git merge-tree --write-tree H S 计算的树一致
	expectedTree, err := runGit(ctx, repo, "merge-tree", "--write-tree", h, s)
	if err != nil {
		return "", fmt.Errorf("merge-tree 预检失败（存在冲突或非干净合并）: %w", err)
	}
	fields := strings.Fields(strings.TrimSpace(expectedTree))
	if len(fields) == 0 {
		return "", errors.New("merge-tree 输出为空")
	}
	return fields[0], nil
}

func verifyMergeTreeStrict(ctx context.Context, repo, h, s string, fact MergedFact) error {
	if err := VerifyMergeCommit(ctx, repo, fact.Commit, h, s); err != nil {
		return err
	}
	expected, err := expectedMergeTree(ctx, repo, h, s)
	if err != nil {
		return err
	}
	if fact.Tree != expected {
		return fmt.Errorf("merge %s tree=%s 与预期 merge-tree %s 不一致（疑似 commit-tree 伪造）", fact.Commit, fact.Tree, expected)
	}
	return nil
}

func saveIntent(filePath string, intent PublicationIntent) error {
	data, err := json.MarshalIndent(PublicationRecord{Intent: intent, Status: "intent_saved"}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filePath, append(data, '\n'))
}

func saveResult(auditDir string, intent PublicationIntent, res PublicationResult) error {
	data, err := json.MarshalIndent(PublicationRecord{Intent: intent, Result: &res, Status: res.Status}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(intentFilePath(auditDir, intent.IntentID), append(data, '\n'))
}

func loadPublicationRecord(auditDir, intentID string) (PublicationRecord, bool, error) {
	data, err := os.ReadFile(intentFilePath(auditDir, intentID))
	if err != nil {
		if os.IsNotExist(err) {
			return PublicationRecord{}, false, nil
		}
		return PublicationRecord{}, false, err
	}
	var rec PublicationRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return PublicationRecord{}, false, err
	}
	if rec.Intent.IntentID == "" {
		return PublicationRecord{}, false, errors.New("publication 记录缺少 intent")
	}
	return rec, true, nil
}

// CheckPublicationConflict 查询某 intent 当前是否处于冲突未决现场（供显式恢复/状态查询）。
func CheckPublicationConflict(ctx context.Context, auditDir, workDir, intentID string) (PublicationResult, error) {
	rec, ok, err := loadPublicationRecord(auditDir, intentID)
	if err != nil {
		return PublicationResult{}, err
	}
	if !ok {
		return PublicationResult{}, errors.New("未找到 publication intent: " + intentID)
	}
	if isUnmergedState(ctx, workDir) {
		conflicts, err := conflictFiles(ctx, workDir)
		if err != nil {
			return PublicationResult{}, err
		}
		return PublicationResult{IntentID: intentID, Status: "conflict", NeedsHuman: true, Conflicts: conflicts}, nil
	}
	if rec.Result != nil {
		return *rec.Result, nil
	}
	return PublicationResult{IntentID: intentID, Status: "unknown", NeedsHuman: true}, nil
}

// ReconcilePublication 在重启后按实际 git refs/parents/tree 与持久化 intent/result 对账，绝不盲目二次 merge。
func ReconcilePublication(ctx context.Context, repo, auditDir string, intent PublicationIntent) (PublicationResult, error) {
	rec, found, err := loadPublicationRecord(auditDir, intent.IntentID)
	if err != nil {
		return PublicationResult{}, err
	}
	if found {
		// 磁盘已有 intent 必须与本次请求 ActionID/OriginH/SourceS/MissionRef 一致，防止跨动作串账
		if rec.Intent.ActionID != intent.ActionID || rec.Intent.OriginH != intent.OriginH ||
			rec.Intent.SourceS != intent.SourceS || rec.Intent.MissionRef != intent.MissionRef {
			detail := fmt.Sprintf("对账请求与磁盘 intent 不一致: 磁盘 ActionID=%s H=%s S=%s ref=%s，传入 ActionID=%s H=%s S=%s ref=%s",
				rec.Intent.ActionID, rec.Intent.OriginH, rec.Intent.SourceS, rec.Intent.MissionRef,
				intent.ActionID, intent.OriginH, intent.SourceS, intent.MissionRef)
			return PublicationResult{IntentID: intent.IntentID, Status: "blocked", NeedsHuman: true, Detail: detail},
				fmt.Errorf("%w: %s", ErrApprovalMismatch, detail)
		}
	} else {
		rec = PublicationRecord{Intent: intent, Status: intent.Status}
	}
	in := rec.Intent

	// 已有 done 记录：核对 git 中 M 的 parents、merge-tree 及记录 tree 一致
	if rec.Result != nil && rec.Status == "done" {
		fact, fErr := InspectMergeCommit(ctx, repo, rec.Result.MergeSHA)
		if fErr != nil || verifyMergeTreeStrict(ctx, repo, in.OriginH, in.SourceS, fact) != nil ||
			(rec.Result.Tree != "" && fact.Tree != rec.Result.Tree) {
			return PublicationResult{IntentID: in.IntentID, Status: "unknown", NeedsHuman: true, Detail: "done 记录与实际 merge parents/tree 不符"}, ErrNeedsHuman
		}
		return *rec.Result, nil
	}

	missionRef := in.MissionRef
	if missionRef == "" {
		return PublicationResult{Status: "unknown", NeedsHuman: true, Detail: "intent 缺少 MissionRef"}, ErrNeedsHuman
	}
	headOut, err := runGit(ctx, repo, "rev-parse", "--verify", missionRef)
	if err != nil {
		return PublicationResult{Status: "unknown", NeedsHuman: true, Detail: "无法解析 mission ref"}, err
	}
	curHead := strings.TrimSpace(headOut)

	if curHead == in.OriginH {
		// mission ref 未移动：若某 worktree 卡在冲突 merge 中则报告冲突，否则报告未执行（可由上层按同一 actionID 安全重试）
		if wtDir, wtErr := findWorktreeForBranch(ctx, repo, missionRef); wtErr == nil && isUnmergedState(ctx, wtDir) {
			cf, _ := conflictFiles(ctx, wtDir)
			return PublicationResult{IntentID: in.IntentID, ActionID: in.ActionID, OriginH: in.OriginH, SourceS: in.SourceS, Status: "conflict", NeedsHuman: true, Conflicts: cf}, ErrNeedsHuman
		}
		return PublicationResult{IntentID: in.IntentID, ActionID: in.ActionID, OriginH: in.OriginH, SourceS: in.SourceS, Status: "not_executed", Detail: "mission HEAD 仍为 OriginH，merge 未执行"}, nil
	}

	// mission ref 已移动：必须同时满足 parents 精确为 [OriginH, SourceS] 且 tree 等于 merge-tree 计算结果，才算已完成
	fact, fErr := InspectMergeCommit(ctx, repo, curHead)
	if fErr == nil && verifyMergeTreeStrict(ctx, repo, in.OriginH, in.SourceS, fact) == nil {
		res := PublicationResult{
			IntentID: in.IntentID, ActionID: in.ActionID,
			MergeSHA: fact.Commit, Tree: fact.Tree, Parents: fact.Parents,
			OriginH: in.OriginH, SourceS: in.SourceS, Status: "done",
		}
		// 只补一条 done 记录，绝不再执行 git merge
		if err := saveResult(auditDir, in, res); err != nil {
			return res, err
		}
		return res, nil
	}

	return PublicationResult{
		IntentID: in.IntentID, Status: "unknown", NeedsHuman: true,
		Detail: fmt.Sprintf("mission HEAD 已变为 %s，但不是 [OriginH=%s, SourceS=%s] 预期树/父提交的正确 merge commit", curHead, in.OriginH, in.SourceS),
	}, ErrNeedsHuman
}

func findWorktreeForBranch(ctx context.Context, repo, branchRef string) (string, error) {
	out, err := runGit(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	cur := ""
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "worktree ") {
			cur = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
		} else if strings.HasPrefix(line, "branch ") && strings.TrimSpace(strings.TrimPrefix(line, "branch ")) == branchRef {
			return cur, nil
		}
	}
	return "", errors.New("未找到分支 worktree: " + branchRef)
}

// verifyCleanRangeCommitted 确认候选改动已提交到目标 branch（不含工作树未提交内容）。
func verifyCleanRangeCommitted(ctx context.Context, memberWorktree, branch, baseOID, sourceS string) error {
	brHead, err := runGit(ctx, memberWorktree, "rev-parse", "--verify", branch)
	if err != nil {
		return err
	}
	if strings.TrimSpace(brHead) != sourceS {
		return fmt.Errorf("候选分支 %s HEAD=%s 与已审 commit %s 不一致", branch, strings.TrimSpace(brHead), sourceS)
	}
	// 未提交改动（含 staged、unstaged、untracked）都不属于已审 commit 区间，拒绝作为已审候选合并
	dirty, err := WorktreeDirty(ctx, memberWorktree)
	if err != nil {
		return err
	}
	if dirty {
		return errors.New("成员 worktree 存在未提交改动，不能作为已审 commit 合并")
	}
	return nil
}

// MergeCommittedMember 面向 engine 的成员分支合并入口：要求成员 worktree 无未提交内容、候选 commit 等于 branch HEAD 且已审通过。
func MergeCommittedMember(ctx context.Context, repo, memberWorktree, missionWorktree, branch, baseOID, sourceS string, opts MergeOptions) (PublicationResult, error) {
	if err := verifyCleanRangeCommitted(ctx, memberWorktree, branch, baseOID, sourceS); err != nil {
		return PublicationResult{}, err
	}
	opts.Repo = repo
	if opts.WorkDir == "" {
		opts.WorkDir = missionWorktree
	}
	if opts.SourceS == "" {
		opts.SourceS = sourceS
	}
	if opts.OriginH == "" {
		h, err := runGit(ctx, missionWorktree, "rev-parse", "HEAD")
		if err != nil {
			return PublicationResult{}, err
		}
		opts.OriginH = strings.TrimSpace(h)
	}
	return Merge(ctx, opts)
}
