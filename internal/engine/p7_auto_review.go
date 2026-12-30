package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"coagents/internal/agent"
	"coagents/internal/store"
	"coagents/internal/verdict"
)

// P7c：自动审阅派发（写者完成 → 每包按冻结 ReviewShards 生成只读 review step）、reviewMeta 解析与自动
// gated 提交（review step 完成 → 逐分片构造 ShardMeta → 复用 cmdSubmitReviewGated 收齐/通过/阻断）。
// 旧 AutoReview=false 包与 legacy review 路径完全不变；本文件只做 AutoReview=true 的显式 opt-in 路径。

const autoReviewFailCause = "auto-review"

// 可替换的文件操作仅用于测试注入 rename/写/删失败（生产默认即 os.Rename/writeFileAtomic/os.Remove）。
var (
	autoReviewQuarantineRename       = os.Rename
	autoReviewQuarantineWriteFile    = writeFileAtomic
	autoReviewQuarantineRemoveSource = os.Remove
)

// autoReviewMeta 是 review.json 顶层额外字段 reviewMeta 的冻结契约（reviewer 自报，Engine 不代填）。
type autoReviewMeta struct {
	Files      []string `json:"files"`
	CoveredACs []string `json:"coveredAcs"`
	Toolchain  string   `json:"toolchain"`
}

// reviewSessionRecordedWorktree 返回 reviewer 成员当前后端会话最近一次**实际完成步骤**（Status=StepDone）
// 所绑定的 worktree。只认 Done 步骤的 ResultSessionID：失败/取消步骤即使回传了请求所用的 SessionID
// （DSH 失败回执会带回已被其他 worktree 记录的旧 session），其工作树只是尝试/请求位置，不能当成该
// 会话的真实记录位；queued 请求里的 BackendSessionID 同样不算。找不到 Done 记录返回空。
func reviewSessionRecordedWorktree(st *RunState, member agent.MemberID, sessionID, excludeStepID string) string {
	if st == nil || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	for i := len(st.StepOrder) - 1; i >= 0; i-- {
		s := st.Steps[st.StepOrder[i]]
		if s == nil || s.ID == excludeStepID || s.MemberID != member || s.Status != StepDone {
			continue
		}
		if s.ResultSessionID == sessionID {
			return firstNonEmpty(s.Worktree, s.Cwd)
		}
	}
	return ""
}

// reviewSessionReusableForWorktree 判断审阅/终验步骤是否可继承成员当前的后端会话。DSH 只读 outbox 根模式把
// 进程 cwd 设为 <worktree>/.coagents/outbox/<member> 并绑定会话；同一 reviewer 成员跨不同包的 coder worktree
// 审阅时续用旧会话会被拒绝（session was recorded in <old worktree outbox>, not <new>）；P7f 自动 analyst 终验
// 步骤从初始 worktree 跨到 MissionDir 时同理。只有找不到会话的真实使用记录（例如会话由冻结绑定预置、尚未跑过
// 步骤）或记录的 worktree 与本次一致（同包 re-review/同 worktree 续跑）才可复用。
func reviewSessionReusableForWorktree(st *RunState, member agent.MemberID, sessionID, worktree, excludeStepID string) bool {
	if strings.TrimSpace(sessionID) == "" {
		return false
	}
	used := reviewSessionRecordedWorktree(st, member, sessionID, excludeStepID)
	if used == "" || strings.TrimSpace(worktree) == "" {
		return true
	}
	return sameDirPath(used, worktree)
}

// dispatchAutoReviews 在写者步骤把包转入 AwaitingReview 之后、persistRun 之前调用（finishStep default / rework
// Done 分支）。仅 AutoReview 包参与；只对真实写入已证实的写者步骤派发只读审阅 step。WriteNone/Unknown 或无效
// 分片/审阅成员一律 fail-closed needs-human（不审未证实候选、不部分派、不假通过）。同一 CodeVersion 任一 review
// step 已存在（任意状态）则整批不派；全部 shard 校验通过后才一起创建 step 并 enqueue，由既有 defer
// scheduleAfterChange 启动（不在本函数直接 launch，不调用旧 enqueueReviewForPackage）。
func (e *Engine) dispatchAutoReviews(st *RunState, pkg *PackageState, writer *Step) {
	if st == nil || pkg == nil || !pkg.AutoReview {
		return
	}
	if pkg.ReviewPassed || pkg.Status != PkgAwaitingReview {
		return
	}
	// 去重必须在写状态 fail-closed 之前：同轮 review step 已存在（任意状态）说明已派过，重触发不重复派/不改判。
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s != nil && s.WorkPackageID == pkg.ID && s.Kind == StepKindReview && s.ReviewRound == pkg.CodeVersion {
			return
		}
	}
	fail := func(reason string) {
		e.failAutoReview(st, pkg, reason)
	}
	if len(pkg.ReviewShards) == 0 {
		fail("自动审阅未派发：AutoReview 包缺少 ReviewShards 审阅分片配置")
		return
	}
	if writer == nil || writer.WorkPackageID != pkg.ID || writer.ReadOnly {
		fail("自动审阅未派发：缺少属于本工作包的非只读写者完成步骤")
		return
	}
	if writer.Status != StepDone {
		fail(fmt.Sprintf("自动审阅未派发：写者步骤 %s 未完成(Status=%s)", writer.ID, writer.Status))
		return
	}
	if writer.WriteState != WriteWritten {
		fail(fmt.Sprintf("自动审阅未派发：写者写入未证实(WriteState=%s)", writer.WriteState))
		return
	}
	sess := e.sessions[st.SessionID]
	if sess == nil {
		fail("自动审阅未派发：冻结会话缺失，无法校验审阅成员")
		return
	}
	if err := validateShardACCoverage(pkg); err != nil {
		fail("自动审阅未派发：审阅分片配置无效：" + err.Error())
		return
	}
	wt, _ := packageCandidateWriter(st, pkg)
	if wt == "" {
		fail("自动审阅未派发：候选写者 worktree 为空")
		return
	}

	type preparedReview struct {
		shard  ReviewShardSpec
		stepID string
		prompt string
		mb     MemberBinding
	}
	prepared := make([]preparedReview, 0, len(pkg.ReviewShards))
	seenShard := make(map[string]bool, len(pkg.ReviewShards))
	seenStep := make(map[string]bool, len(pkg.ReviewShards))
	for i, sh := range pkg.ReviewShards {
		if strings.TrimSpace(sh.ShardID) == "" {
			fail(fmt.Sprintf("自动审阅未派发：第 %d 个审阅分片缺少 ShardID", i+1))
			return
		}
		if seenShard[sh.ShardID] {
			fail(fmt.Sprintf("自动审阅未派发：审阅分片 ShardID %q 重复", sh.ShardID))
			return
		}
		seenShard[sh.ShardID] = true
		if sh.Sandbox != "" && sh.Sandbox != agent.SandboxPolicy("read-only") {
			fail(fmt.Sprintf("自动审阅未派发：分片 %s 的配置 Sandbox=%q 不是 read-only", sh.ShardID, sh.Sandbox))
			return
		}
		m := sh.Member
		if m == "" {
			fail(fmt.Sprintf("自动审阅未派发：分片 %s 未绑定审阅成员", sh.ShardID))
			return
		}
		mb, role, err := frozenMember(sess, m)
		if err != nil {
			fail(fmt.Sprintf("自动审阅未派发：分片 %s 的审阅成员 %s 不在冻结会话中: %v", sh.ShardID, m, err))
			return
		}
		if role.Disabled {
			fail(fmt.Sprintf("自动审阅未派发：分片 %s 的审阅成员 %s 在冻结规则中被禁用", sh.ShardID, m))
			return
		}
		if role.RoleID != "reviewer" {
			fail(fmt.Sprintf("自动审阅未派发：分片 %s 的成员 %s 不是冻结 reviewer 成员(RoleID=%q)", sh.ShardID, m, role.RoleID))
			return
		}
		if role.Sandbox != "read-only" {
			fail(fmt.Sprintf("自动审阅未派发：分片 %s 的审阅成员 %s 冻结沙箱为 %q，不是 read-only", sh.ShardID, m, role.Sandbox))
			return
		}
		if mb.MemberID != m || role.Member != m {
			fail(fmt.Sprintf("自动审阅未派发：分片 %s 的成员绑定不自洽（MemberID=%q/role.Member=%q，期望 %q）", sh.ShardID, mb.MemberID, role.Member, m))
			return
		}
		stepID := fmt.Sprintf("review-%s-v%d-%s", pkg.ID, pkg.CodeVersion, sh.ShardID)
		if _, exists := st.Steps[stepID]; exists || seenStep[stepID] {
			fail(fmt.Sprintf("自动审阅未派发：审阅步骤 ID %s 已存在，拒绝覆盖", stepID))
			return
		}
		seenStep[stepID] = true
		prepared = append(prepared, preparedReview{
			shard: sh, stepID: stepID, mb: mb, prompt: e.buildReviewPrompt(st, sess, pkg, sh),
		})
	}

	lastReviewStep := ""
	for _, pr := range prepared {
		mb := pr.mb
		// 跨包的 reviewer 成员不能把上一包 worktree 的会话带到本包；不兼容时新开后端会话。
		backendSession := mb.BackendSessionID
		if backendSession != "" && !reviewSessionReusableForWorktree(st, pr.shard.Member, backendSession, wt, "") {
			backendSession = ""
		}
		spec := StepSpec{
			ID: pr.stepID, RunID: st.ID, SessionID: st.SessionID,
			MemberID: pr.shard.Member, RoleID: roleIDForMember(sess, pr.shard.Member),
			Cwd: wt, Worktree: wt, WorkPackageID: pkg.ID, Round: pkg.CodeVersion,
			AgentID: mb.AgentID, Driver: mb.Driver, Entry: mb.Entry, EntryVersion: mb.EntryVersion,
			BackendSessionID: backendSession,
			Prompt:           pr.prompt, Kind: StepKindReview, Origin: originForSession(backendSession),
			ActionPlan: agent.ActionPlan{
				ID: "ap-" + pr.stepID, MemberID: string(pr.shard.Member),
				WriteKeys: agent.DomainSet{Complete: true},
			},
			Owns: append([]string(nil), pkg.Owns...), TargetReview: true, ReadOnly: true,
			FrozenRulesDigest: sess.RulesDigest,
			ShardID:           pr.shard.ShardID, ReviewRound: pkg.CodeVersion,
		}
		fillRoleStepSpec(&spec, sess, pr.shard.Member)
		step := &Step{StepSpec: spec, Status: StepQueued, WriteState: WriteUnknown, CreatedAt: nowUTC()}
		st.Steps[step.ID] = step
		st.StepOrder = append(st.StepOrder, step.ID)
		e.enqueueStep(st, step)
		lastReviewStep = step.ID
	}
	pkg.Status = PkgReviewing
	pkg.ActiveStepID = lastReviewStep
	pkg.Reason = "已自动派发只读审阅，等待审阅结果"
}

// cancelSupersededAutoReviewSteps 在新候选产生（CodeVersion 已递增）后，取消同一包旧轮次尚未启动的
// AutoReview 审阅分片：它们仍留在调度队列时会与写者 worktree 互斥而等待，rework 完成、新轮派发后却
// 可能先于新轮分片被准入，审阅新 HEAD 却带着旧 ReviewRound，完成时触发“轮次不匹配”把当前轮误判
// needs-human。这里只 queued-cancel 从未启动的步骤（与 applyCancelStep 的 queued 语义一致：无 Runner、
// 无写域预留/墓碑），并保留真实 system feed；正在运行或已完成的旧轮结果不在此改状态——若其送达，
// submitAutoShardReview 仍按既有轮次不匹配 fail-closed，绝不把旧结果计入新候选。
func (e *Engine) cancelSupersededAutoReviewSteps(st *RunState, pkg *PackageState) {
	if st == nil || pkg == nil || !pkg.AutoReview {
		return
	}
	for _, id := range st.StepOrder {
		s := st.Steps[id]
		if s == nil || s.WorkPackageID != pkg.ID || s.Kind != StepKindReview || s.ReviewRound <= 0 ||
			s.ReviewRound >= pkg.CodeVersion || s.Status != StepQueued {
			continue
		}
		changed, _, err := e.applyCancelStep(st, s)
		if err != nil || !changed {
			continue
		}
		body := fmt.Sprintf("步骤 %s（成员 %s，分片 %s）属于旧候选审阅轮次 v%d，已被新候选轮次 v%d 取代；在排队阶段取消，未启动执行",
			s.ID, s.MemberID, s.ShardID, s.ReviewRound, pkg.CodeVersion)
		s.Reason = body
		_ = e.feedStepStatus(st, s, 0, "cancelled", body)
	}
}

// buildReviewPrompt 用真实包/分片/冻结成员构造自动审阅 prompt：列出必需 AC、权威 handoff 路径、候选=当前
// worktree HEAD、只读约束、唯一可写 outbox/review.json，以及冻结 reviewMeta 契约与失败语义；不写伪造的文件/
// 工具链/测试/在线状态，也不声称 reviewer 会收到 ShardMeta（ShardMeta 由 Engine 从 reviewMeta 客观映射）。
func (e *Engine) buildReviewPrompt(st *RunState, sess *SessionState, pkg *PackageState, shard ReviewShardSpec) string {
	roleID := roleFrozenFor(sess, shard.Member).RoleID
	reviewPath := ".coagents/outbox/" + string(shard.Member) + "/review.json"
	var b strings.Builder
	fmt.Fprintf(&b, "你是工作包 %s 的只读审阅成员 %s（角色 %s），负责审阅分片 %s。\n\n", pkg.ID, shard.Member, roleID, shard.ShardID)
	b.WriteString("【审阅上下文】\n")
	fmt.Fprintf(&b, "Run: %s\n", st.ID)
	fmt.Fprintf(&b, "工作包 ID: %s\nGoal: %s\n", pkg.ID, pkg.Goal)
	b.WriteString("Owns（写者声明可改的仓库相对路径）:\n")
	for _, o := range pkg.Owns {
		fmt.Fprintf(&b, "- %s\n", o)
	}
	b.WriteString("包 ACs（本包声明）:\n")
	for _, ac := range pkg.ACs {
		fmt.Fprintf(&b, "- %s\n", ac)
	}
	b.WriteString("本分片 RequiredAC（必须全部覆盖，不得扩充/替换/少报）:\n")
	for _, ac := range shard.RequiredAC {
		fmt.Fprintf(&b, "- %s\n", ac)
	}
	b.WriteString("\n【权威输入与候选】\n")
	b.WriteString("- 本次 worktree 的 .coagents/handoff/spec.md 与 .coagents/handoff/plan.json 是 Engine 校验后写入的权威原件，只读；判定口径以 spec.md「## 验收标准」为准。\n")
	b.WriteString("- 待审候选 = 本次 worktree（即你的 cwd）当前 HEAD（git rev-parse HEAD）指向的提交；不要信任外部自报的候选/基线/规则摘要。\n")
	b.WriteString("- 只读审阅：不得修改任何代码、提交或改写 .coagents/handoff；唯一允许写入的文件是本次 worktree 下的 " + reviewPath + "（outbox 白名单仅允许该文件；写其它 outbox 文件或其它成员目录会被拒绝）。\n")
	b.WriteString("\n【交付 review.json】\n")
	fmt.Fprintf(&b, "- 必须写入 %s，合法 JSON，符合 review schema（verdict=pass|fail、summary、issues 等）。\n", reviewPath)
	b.WriteString("- review.json 顶层必须额外包含 reviewMeta；Engine 只做客观映射（不替你补写 RequiredFiles/Covered/Toolchain），缺/错/空/未覆盖将转 needs-human，不会通过：\n")
	exampleFiles := []string{"path/to/reviewed-file"}
	if len(pkg.Owns) > 0 {
		exampleFiles = []string{pkg.Owns[0]}
	}
	exampleMeta := mustJSON(map[string]any{
		"files": exampleFiles, "coveredAcs": append([]string(nil), shard.RequiredAC...),
		"toolchain": "<实际工具链/版本>",
	})
	fmt.Fprintf(&b, "{\"verdict\":\"pass|fail\",\"summary\":\"审查总结\",\"issues\":[...],\"reviewMeta\":%s}\n", exampleMeta)
	b.WriteString("- reviewMeta.files：非空，逐项为你实际审阅的仓库相对文件（不得编造）；\n")
	b.WriteString("- reviewMeta.coveredAcs：必须覆盖上面本分片的全部 RequiredAC，且不得包含未要求或未知 AC；\n")
	b.WriteString("- reviewMeta.toolchain：非空，如实填写你实际使用的工具链/版本；\n")
	b.WriteString("- 缺 reviewMeta、files/coveredAcs/toolchain 为空、coveredAcs 未覆盖 RequiredAC 或含未知 AC 时不会通过，将标记 needs-human；\n")
	b.WriteString("- 不伪造文件/工具链/测试结果/成员状态；未验证或失败如实写入 issues；结论以 review.json 为准，口头声称不能替代该文件。\n")
	return b.String()
}

// parseAutoReviewMeta 严格从 review.json 顶层 reviewMeta 解析冻结 JSON；任何缺失/类型错误/空值都返回真实错误，
// 调用方据此 needs-human（不替 reviewer 填 RequiredFiles/Covered/Toolchain）。未知顶层键由 ValidateReview 忽略。
func parseAutoReviewMeta(raw []byte) (*autoReviewMeta, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return nil, fmt.Errorf("review.json 不是合法 JSON 对象: %v", err)
	}
	rawMeta, ok := top["reviewMeta"]
	if !ok || strings.TrimSpace(string(rawMeta)) == "" || strings.TrimSpace(string(rawMeta)) == "null" {
		return nil, errors.New("review.json 缺少顶层 reviewMeta（需要 files/coveredAcs/toolchain）")
	}
	var meta autoReviewMeta
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		return nil, fmt.Errorf("reviewMeta JSON 解析失败（需要对象 files/coveredAcs/toolchain）: %w", err)
	}
	if len(meta.Files) == 0 {
		return nil, errors.New("reviewMeta.files 为空：必须自报实际审阅的仓库相对文件")
	}
	for i, f := range meta.Files {
		if strings.TrimSpace(f) == "" {
			return nil, fmt.Errorf("reviewMeta.files[%d] 为空", i)
		}
	}
	if len(meta.CoveredACs) == 0 {
		return nil, errors.New("reviewMeta.coveredAcs 为空：必须覆盖本分片全部 RequiredAC")
	}
	for i, ac := range meta.CoveredACs {
		if strings.TrimSpace(ac) == "" {
			return nil, fmt.Errorf("reviewMeta.coveredAcs[%d] 为空", i)
		}
	}
	if strings.TrimSpace(meta.Toolchain) == "" {
		return nil, errors.New("reviewMeta.toolchain 为空：必须如实自报工具链/版本")
	}
	return &meta, nil
}

// autoReviewSpecBytes 只读取派发时固定在 run handoff root 的权威 spec.md（与 launchStep 复制进 worktree
// .coagents/handoff/spec.md 的是同一原件字节）。绝不回退/采用派发后 analyst 续步新写的 artifact：root 在
// 自动派包后不再更新，而 analyst 后续续步可能合法改写其 outbox spec，即使去掉某 AC 也不得改变已派发
// 分片的 RequiredAC 覆盖口径（否则 reviewer 所读 worktree 权威 spec 与 Engine 覆盖计算不一致，合法审阅会被误拒）。
func (e *Engine) autoReviewSpecBytes(st *RunState) ([]byte, error) {
	if st == nil {
		return nil, errors.New("缺少 run 状态，无法读取权威 spec.md")
	}
	authDir := st.HandoffDir
	if authDir == "" {
		authDir = filepath.Join(e.st.RunDir(st.ID), "handoff")
	}
	b, err := os.ReadFile(filepath.Join(authDir, "spec.md"))
	if err != nil {
		return nil, fmt.Errorf("缺少权威 spec.md（run handoff root 不可用）: %w", err)
	}
	if len(b) == 0 {
		return nil, errors.New("权威 spec.md（run handoff root）为空")
	}
	return b, nil
}

// quarantineAutoReviewOutbox 在 AutoReview 的 review step 启动前，把上一轮（或同 reviewer 其它审阅步骤）留存在
// worktree outbox 的 review.json 移到 runDir/outbox-quarantine/<pkg>/<step>/ 保留审计，使 launchStep 的 before
// snapshot 不含该 key：本轮 reviewer 重写相同字节会产生真实新 ArtifactRecord；本轮未写则确实无产物而 fail-closed。
// 只对 AutoReview 包的 review step 生效；legacy review step 行为不变；raw 空时绝不回读旧文件复用旧 pass。
func (e *Engine) quarantineAutoReviewOutbox(st *RunState, step *Step, workDir string) error {
	if st == nil || step == nil || step.Kind != StepKindReview {
		return nil
	}
	pkg := st.Packages[step.WorkPackageID]
	if pkg == nil || !pkg.AutoReview {
		return nil
	}
	src := filepath.Join(workDir, ".coagents", "outbox", string(step.MemberID), "review.json")
	if _, err := os.Stat(src); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	qdir := filepath.Join(e.st.RunDir(st.ID), "outbox-quarantine",
		safeAutoReviewAuditName(pkg.ID), safeAutoReviewAuditName(step.ID))
	if err := os.MkdirAll(qdir, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(qdir, "review.json")
	for i := 2; ; i++ {
		_, statErr := os.Stat(dst)
		if errors.Is(statErr, os.ErrNotExist) {
			break
		}
		if statErr != nil {
			return statErr
		}
		if i > 1000 {
			return fmt.Errorf("outbox quarantine destination exhausted: %s", qdir)
		}
		dst = filepath.Join(qdir, fmt.Sprintf("review-%d.json", i))
	}
	if err := moveAutoReviewOutboxFile(src, dst); err != nil {
		return fmt.Errorf("move previous review outbox %s -> %s: %w", src, dst, err)
	}
	return nil
}

// moveAutoReviewOutboxFile 把旧 review outbox 移到 quarantine。优先同卷 rename；跨卷（如 Windows 下
// runDir 在 C: 用户数据根、worktree 在 D:/E:）rename 会失败，此时必须回退为：读源字节 → 在 runDir 内
// writeFileAtomic 原子写 dst → 回读校验 dst 字节与源完全相同 → 才删除 src。写入/校验失败时清理半成品
// dst、保留 src 并返回错误；删除源失败时保留已验证 dst、保留 src 并返回错误（fail-closed，绝不先丢源）。
func moveAutoReviewOutboxFile(src, dst string) error {
	if err := autoReviewQuarantineRename(src, dst); err == nil {
		return nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("cross-volume fallback read source: %w", err)
	}
	if err := autoReviewQuarantineWriteFile(dst, data); err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("cross-volume fallback write destination: %w", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("cross-volume fallback verify destination: %w", err)
	}
	if !bytes.Equal(got, data) {
		_ = os.Remove(dst)
		return errors.New("cross-volume fallback verify destination: copied bytes differ from source")
	}
	if err := autoReviewQuarantineRemoveSource(src); err != nil {
		return fmt.Errorf("cross-volume fallback remove source after verified copy: %w", err)
	}
	return nil
}

// safeAutoReviewAuditName 把包/步骤 ID 转成 Windows/POSIX 均安全的审计目录名（保留字母数字与 ._-，其余替换 _）。
func safeAutoReviewAuditName(s string) string {
	if s == "" {
		return "empty"
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// recordAutoReviewLaunchFailure 在 AutoReview 包的 review step launch 失败时，将包归约到真实 needs-human
// 原因（避免 pkg 滞留 PkgReviewing/旧 ActiveStepID）。既有 run/step NeedsHuman/原因及 ActiveStepID 保留不动；
// 非 AutoReview 包或非 review 步骤保持旧行为。
func recordAutoReviewLaunchFailure(st *RunState, step *Step, reason string) {
	if st == nil || step == nil || step.Kind != StepKindReview || reason == "" {
		return
	}
	pkg := st.Packages[step.WorkPackageID]
	if pkg == nil || !pkg.AutoReview {
		return
	}
	pkg.Status = PkgNeedsHuman
	pkg.Reason = reason
	pkg.AutoBlockedReason = reason
}

// buildAutoReviewShardMeta 把 reviewer 的 reviewMeta 做客观映射：RequiredAC 由分片配置强制；RequiredFiles/OwnedExact
// = reviewMeta.files；Toolchain = reviewMeta.toolchain；Dependencies/RequiredDomains 恒为显式非 nil 空数组；
// Covered 对每个 coveredAcs 从权威 spec 的 IndexSpecACs 取真实 span，生成 SourceRef 与 sha256(span.Raw)，
// 且 coveredAcs 必须覆盖全部 RequiredAC、不得含未要求/未知 AC。缺/错均返回错误，绝不代填。
func buildAutoReviewShardMeta(rm *autoReviewMeta, spec ReviewShardSpec, specBytes []byte) (ShardMeta, error) {
	if rm == nil {
		return ShardMeta{}, errors.New("缺少 reviewMeta 解析结果")
	}
	spans, err := verdict.IndexSpecACs(specBytes)
	if err != nil {
		return ShardMeta{}, fmt.Errorf("权威 spec.md 验收标准解析失败: %w", err)
	}
	if len(spans) == 0 {
		return ShardMeta{}, errors.New("权威 spec.md 未定义任何验收标准（## 验收标准 / ### AC-n）")
	}
	spanByAC := make(map[string]verdict.ACSpan, len(spans))
	for _, sp := range spans {
		spanByAC[sp.ID] = sp
	}
	required := append([]string(nil), spec.RequiredAC...)
	if len(required) == 0 {
		return ShardMeta{}, fmt.Errorf("分片 %s 未配置 RequiredAC，禁止用审阅者自报 AC 替代", spec.ShardID)
	}
	reqSet := make(map[string]bool, len(required))
	for _, ac := range required {
		if reqSet[ac] {
			continue
		}
		reqSet[ac] = true
		if _, ok := spanByAC[ac]; !ok {
			return ShardMeta{}, fmt.Errorf("权威 spec.md 缺少本分片必审 AC %q 的 span，拒绝伪造覆盖", ac)
		}
	}
	covered := make([]Coverage, 0, len(rm.CoveredACs))
	seenAC := make(map[string]bool, len(rm.CoveredACs))
	for _, ac := range rm.CoveredACs {
		if !reqSet[ac] {
			return ShardMeta{}, fmt.Errorf("reviewMeta.coveredAcs 含本分片未要求/未知的 AC %q（只允许 %s）", ac, strings.Join(required, ", "))
		}
		if seenAC[ac] {
			continue
		}
		seenAC[ac] = true
		sp := spanByAC[ac]
		covered = append(covered, Coverage{
			AC: ac, SourceRef: fmt.Sprintf("spec.md:%d-%d", sp.StartLine, sp.EndLine),
			SpanDigest: store.DigestBytes(sp.Raw), Complete: true,
		})
	}
	var missing []string
	for _, ac := range required {
		if !seenAC[ac] {
			missing = append(missing, ac)
		}
	}
	if len(missing) > 0 {
		return ShardMeta{}, fmt.Errorf("reviewMeta.coveredAcs 未覆盖本分片全部 RequiredAC，缺少: %s", strings.Join(missing, ", "))
	}
	files := append([]string(nil), rm.Files...)
	return ShardMeta{
		RequiredAC:      append([]string(nil), required...),
		Covered:         covered,
		RequiredFiles:   files,
		OwnedExact:      append([]string(nil), files...),
		Dependencies:    []agent.DomainKey{},
		RequiredDomains: []agent.DomainKey{},
		Toolchain:       rm.Toolchain,
		Source:          "review",
	}, nil
}

// autoShardMeta 解析 raw 的 reviewMeta 并读取权威 spec 生成客观 ShardMeta；RunID/Member/Artifact/Base/
// RuleDigest 留空交给 cmdSubmitReviewGated 从真实 gate 槽位补齐。
func (e *Engine) autoShardMeta(st *RunState, pkg *PackageState, spec ReviewShardSpec, raw []byte) (ShardMeta, error) {
	rm, err := parseAutoReviewMeta(raw)
	if err != nil {
		return ShardMeta{}, err
	}
	specBytes, err := e.autoReviewSpecBytes(st)
	if err != nil {
		return ShardMeta{}, err
	}
	return buildAutoReviewShardMeta(rm, spec, specBytes)
}

// failAutoReview 是自动审阅路径的 fail-closed 收口：真实原因写入包/run needs-human + system feed，不存在
// pass/pending/ApprovedSHA 伪造；AutoBlockedReason 与 gated fail 同源，后续合法通过/人工接管可按同源清理。
// 多包场景下若 run 已有其它包/无关的 needs-human 原因，保留该 run 级原因（只记录本包真实原因），避免互相
// 覆盖后人工接管/通过误清其它包的 needs-human；本包原因为当前 run 原因或 run 原本非 needs-human 时才写入新原因。
func (e *Engine) failAutoReview(st *RunState, pkg *PackageState, reason string) {
	preserveRunReason := st.NeedsHuman && strings.TrimSpace(st.Reason) != "" &&
		st.Reason != pkg.Reason && st.Reason != pkg.AutoBlockedReason
	prevRunReason := st.Reason
	pkg.Status = PkgNeedsHuman
	pkg.Reason = reason
	pkg.AutoBlockedReason = reason
	st.NeedsHuman = true
	if preserveRunReason {
		st.Reason = prevRunReason
	} else {
		st.Reason = reason
	}
	_ = e.feedNeedsHuman(st, pkg, autoReviewFailCause, reason)
}

// submitAutoShardReview 在自动审阅 step 完成且 raw 非空时，解析 reviewMeta、从真实 spec span 构造 ShardMeta、
// 以候选写者 worktree 当前 HEAD 为候选，复用 cmdSubmitReviewGated 完成 gate 收齐/pass/fail/incomplete 归约。
// 绝不经 legacy applyReview（shards>0 会 needs-human）；绝不替 reviewer 填 RequiredFiles/OwnedExact/Covered/
// Toolchain；真实 err 按 fail-closed 置 needs-human（errFeedWrite 仅 feed 失败不翻业务），persist 留给 finishStep。
func (e *Engine) submitAutoShardReview(st *RunState, pkg *PackageState, step *Step, raw []byte) {
	if pkg == nil || step == nil {
		return
	}
	if len(raw) == 0 {
		e.failAutoReview(st, pkg, "自动审阅者未产出 review.json")
		return
	}
	if strings.TrimSpace(step.ShardID) == "" || step.ReviewRound != pkg.CodeVersion {
		e.failAutoReview(st, pkg, fmt.Sprintf("自动审阅结果与当前候选轮次不匹配（step Round=%d，ShardID=%q，当前 CodeVersion=%d）",
			step.ReviewRound, step.ShardID, pkg.CodeVersion))
		return
	}
	spec := e.autoReviewSpecForStep(pkg, step)
	if spec == nil {
		e.failAutoReview(st, pkg, fmt.Sprintf("自动审阅步骤分片 %q 不在包审阅分片配置中", step.ShardID))
		return
	}
	if spec.Member == "" || spec.Member != step.MemberID {
		e.failAutoReview(st, pkg, fmt.Sprintf("自动审阅步骤成员 %q 不是分片 %s 绑定的审阅成员 %q", step.MemberID, spec.ShardID, spec.Member))
		return
	}
	if _, err := verdict.ValidateReview(raw); err != nil {
		e.failAutoReview(st, pkg, "自动审阅 review.json 协议校验失败: "+err.Error())
		return
	}
	meta, err := e.autoShardMeta(st, pkg, *spec, raw)
	if err != nil {
		e.failAutoReview(st, pkg, "自动审阅 reviewMeta 无效："+err.Error())
		return
	}
	wt, _ := packageCandidateWriter(st, pkg)
	if wt == "" {
		e.failAutoReview(st, pkg, "自动审阅提交失败：候选写者 worktree 为空")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), autoMergeTimeout)
	defer cancel()
	cand, err := gitRevParse(ctx, wt, "HEAD")
	if err != nil || !isHexGitOID(cand) {
		detail := errString(err)
		if detail == "" {
			detail = fmt.Sprintf("HEAD=%q 非完整 40 位 OID", cand)
		}
		e.failAutoReview(st, pkg, "自动审阅提交失败：无法核验候选写者 worktree HEAD: "+detail)
		return
	}
	prevRunNeedsHuman, prevRunReason := st.NeedsHuman, st.Reason
	prevPkgReason, prevPkgAutoReason := pkg.Reason, pkg.AutoBlockedReason
	prevRunUnrelated := prevRunNeedsHuman && strings.TrimSpace(prevRunReason) != "" &&
		prevRunReason != prevPkgReason && prevRunReason != prevPkgAutoReason
	p := ReviewSubmitPayload{
		RunID: st.ID, PackageID: pkg.ID, ReviewerMember: step.MemberID,
		ReviewRaw: append([]byte(nil), raw...), CommitSHA: cand, ShardID: step.ShardID, ShardMeta: meta,
	}
	_, gerr := e.cmdSubmitReviewGated(st, pkg, step.MemberID, p)
	if gerr == nil || errors.Is(gerr, errFeedWrite) {
		// cmdSubmitReviewGated 的 fail 闭包会把 run 级原因改为本包真实 gated 原因；调用前已有其它无关
		// needs-human 时恢复原 run 级原因（本包真实原因仍在 pkg.Reason/AutoBlockedReason，不丢失）。
		if prevRunUnrelated && st.NeedsHuman && pkg.Status == PkgNeedsHuman {
			st.Reason = prevRunReason
		}
		return
	}
	// 真实业务/持久化错误：handler 可能已置 pkg needs-human（如打回无法派生）；未置时补置并保留真实错误文本。
	if pkg.Status != PkgNeedsHuman {
		pkg.Status = PkgNeedsHuman
		if pkg.Reason == "" {
			pkg.Reason = "自动审阅提交失败: " + gerr.Error()
		} else {
			pkg.Reason += "；自动审阅提交失败: " + gerr.Error()
		}
		pkg.AutoBlockedReason = pkg.Reason
	}
	st.NeedsHuman = true
	if prevRunUnrelated {
		// 保留调用前已存在的其它包/无关 needs-human 原因；gated 错误路径可能已覆盖 st.Reason，这里恢复。
		st.Reason = prevRunReason
	} else {
		st.Reason = pkg.Reason
	}
	_ = e.feedNeedsHumanUnlessExplained(st, pkg, autoReviewFailCause, gerr.Error())
}

// autoReviewSpecForStep 查找该审阅步骤绑定的当前 shard 配置；找不到返回 nil 由调用方 fail-closed。
func (e *Engine) autoReviewSpecForStep(pkg *PackageState, step *Step) *ReviewShardSpec {
	if pkg == nil || step == nil {
		return nil
	}
	for i := range pkg.ReviewShards {
		if pkg.ReviewShards[i].ShardID == step.ShardID {
			return &pkg.ReviewShards[i]
		}
	}
	return nil
}
