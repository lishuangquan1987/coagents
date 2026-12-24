package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// RecoveryRun 描述 ScanUnfinished 扫描出的未完结或被中断的 run。
type RecoveryRun struct {
	RunID            string   `json:"runId"`
	State            string   `json:"state"`
	InterruptedSteps []string `json:"interruptedSteps"`
	NeedsHuman       bool     `json:"needsHuman"`
	JournalCorrupt   bool     `json:"journalCorrupt"`
}

// BackupEntry 记录恢复备份中单个文件的路径、SHA-256 与字节数。
type BackupEntry struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// RecoveryBackupManifest 是备份目录内 manifest.json 的结构，记录原规则原文与未提交文件清单。
type RecoveryBackupManifest struct {
	Version        int           `json:"version"`
	CreatedAt      time.Time     `json:"createdAt"`
	SourceDir      string        `json:"sourceDir"`
	RulesFile      string        `json:"rulesFile"`
	RulesSHA256    string        `json:"rulesSha256"`
	Files          []BackupEntry `json:"files"`
	ManifestDigest string        `json:"manifestDigest"`
}

// RecoveryBackup 指向一次恢复备份目录及其已持久化 manifest。
type RecoveryBackup struct {
	Dir          string                 `json:"dir"`
	ManifestPath string                 `json:"manifestPath"`
	Manifest     RecoveryBackupManifest `json:"manifest"`
}

// GitVerifier 核验目录对应的 Git 仓库身份及预期提交/树对象。返回 error 表示身份不符。
type GitVerifier func(dir string, expectedOID, expectedTree string) error

// RecoveryLocationRequest 是带显式 {RecoverySource, NewPath} 的恢复位置请求。
type RecoveryLocationRequest struct {
	OriginPath     string
	RecoverySource string
	BackupDir      string // 已独立的有效恢复备份目录；origin 不可读且快照缺失时作为字节来源
	NewPath        string
	ExpectedOID    string
	ExpectedTree   string
	Files          []string
}

// RecoveryLocation 持久化在 runs/<runID>/recovery_location.json 的已核验位置证据。
type RecoveryLocation struct {
	OriginPath           string    `json:"originPath"`
	PreviousResolvedPath string    `json:"previousResolvedPath"`
	NewPath              string    `json:"newPath"`
	ActualRepo           string    `json:"actualRepo"`
	OID                  string    `json:"oid"`
	Tree                 string    `json:"tree"`
	BackupManifest       string    `json:"backupManifest"`
	CapturedAt           time.Time `json:"capturedAt"`
	Digest               string    `json:"digest"`
}

// ScanUnfinished 启动扫描所有 runs/*/meta.json：
//   - state == "running" 的 run 标记 interrupted；其中 state == "running"/"cancelling" 的 step 标为 interrupted；
//   - 检查 events.jsonl 是否存在损坏尾部（不截断不改写文件），若有则标 JournalCorrupt / AuditIncomplete / NeedsHuman；
//   - 持久化上述标记，绝不自动重跑模型或调用任何外部副作用函数。
func (s *Store) ScanUnfinished() ([]RecoveryRun, error) {
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	entries, err := os.ReadDir(filepath.Join(s.root, "runs"))
	if err != nil {
		return nil, err
	}
	var out []RecoveryRun
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		runID := ent.Name()
		if _, err := os.Stat(filepath.Join(s.RunDir(runID), "meta.json")); err != nil {
			continue
		}
		m, err := s.loadMetaUnlocked(runID)
		if err != nil {
			continue
		}
		jst, err := ReadJournalFile(s.eventsPath(runID))
		if err != nil {
			return nil, err
		}
		dirty := false
		// 第一步：处理残留 intent 状态（先做，避免后续从磁盘重读 meta 覆盖已算的 interrupted）。
		freezeCommitted := false
		if m.Frozen && m.FirstInputRecorded && m.SnapshotSHA256 != "" && m.SnapshotFile != "" {
			snapRaw, rerr := os.ReadFile(filepath.Join(s.RunDir(runID), filepath.FromSlash(m.SnapshotFile)))
			if rerr == nil && sha256Hex(snapRaw) == m.SnapshotSHA256 {
				freezeCommitted = true
			}
		}
		latest, _, err := s.latestIntents(runID)
		if err != nil {
			return nil, err
		}
		freezeActionID := "freeze:" + runID
		otherUnfinished := false
		for key, in := range latest {
			if freezeCommitted && in.ActionID == freezeActionID {
				if in.State != TxDone {
					inCopy := in
					if err := s.recordIntentState(runID, &inCopy, TxDone); err != nil {
						return nil, err
					}
					in.State = TxDone
					latest[key] = in
				}
				continue
			}
			if in.State == TxIntentSaved || in.State == TxStarted {
				inCopy := in
				if err := s.recordIntentState(runID, &inCopy, TxEffectUnknown); err != nil {
					return nil, err
				}
				in.State = TxEffectUnknown
				latest[key] = in
			}
			if in.State == TxEffectUnknown && in.ActionID != freezeActionID {
				otherUnfinished = true
			}
		}
		// recordIntentState 可能改写了 meta（如 UpdatedAt），以最新磁盘 meta 为底但保留下面完整计算的字段。
		if base, merr := s.loadMetaUnlocked(runID); merr == nil {
			m = base
		}
		if otherUnfinished {
			m.NeedsHuman = true
			dirty = true
		}

		// 第二步：计算 interrupted 与 NeedsHuman（全部留在内存 m，最后再统一 saveMeta）。
		// running/cancelling 步骤一律转为 interrupted（含 needs-human 等 run 状态的残留 cancelling）。
		{
			interruptedEarly := append([]string(nil), m.InterruptedSteps...)
			seenEarly := make(map[string]bool, len(interruptedEarly))
			for _, id := range interruptedEarly {
				seenEarly[id] = true
			}
			for stepID, st := range m.StepStates {
				if st == "running" || st == "cancelling" {
					m.StepStates[stepID] = "interrupted"
					if !seenEarly[stepID] {
						interruptedEarly = append(interruptedEarly, stepID)
						seenEarly[stepID] = true
					}
					dirty = true
				}
			}
			if len(interruptedEarly) != len(m.InterruptedSteps) {
				m.InterruptedSteps = interruptedEarly
				m.NeedsHuman = true
			}
		}
		if m.State == "running" || m.State == "interrupted" {
			// 把仍处于 running 的 step 标记为 interrupted，不碰已 done/failed 的 step。
			interrupted := append([]string(nil), m.InterruptedSteps...)
			seen := make(map[string]bool, len(interrupted))
			for _, id := range interrupted {
				seen[id] = true
			}
			addInterrupted := func(stepID string) {
				if stepID != "" && !seen[stepID] {
					interrupted = append(interrupted, stepID)
					seen[stepID] = true
				}
			}
			for stepID, st := range m.StepStates {
				if st == "running" || st == "cancelling" {
					m.StepStates[stepID] = "interrupted"
					addInterrupted(stepID)
					dirty = true
				}
			}
			// 同时收集 journal 中出现过但没有完成事件明确落定的 step（保守标记 interrupted）。
			for _, ev := range jst.Records {
				if ev.StepID == "" {
					continue
				}
				st, tracked := m.StepStates[ev.StepID]
				if !tracked || st == "running" || st == "interrupted" {
					if st != "done" && st != "failed" {
						m.StepStates[ev.StepID] = "interrupted"
						addInterrupted(ev.StepID)
						dirty = true
					}
				}
			}
			m.InterruptedSteps = interrupted
			if m.State == "running" {
				m.State = "interrupted"
				m.NeedsHuman = true
				dirty = true
			}
			if len(m.InterruptedSteps) > 0 {
				m.NeedsHuman = true
				dirty = true
			}
		}
		if jst.Corrupt {
			if !m.JournalCorrupt || !m.AuditIncomplete {
				dirty = true
			}
			m.JournalCorrupt = true
			m.JournalCorruptAt = jst.CorruptAt
			m.JournalCorruptWhy = jst.Reason
			m.AuditIncomplete = true
			m.NeedsHuman = true
		}
		// 第三步：若 freeze 权威提交点已生效且无其它未决 intent/损坏审计，补齐缺失的 session.frozen 事件并落盘合并后的 m。
		if freezeCommitted {
			if !otherUnfinished && !jst.Corrupt && len(m.InterruptedSteps) == 0 && m.State != "interrupted" {
				if m.NeedsHuman {
					m.NeedsHuman = false
					dirty = true
				}
			}
			jstNow, rerr := ReadJournalFile(s.eventsPath(runID))
			if rerr == nil && !jstNow.Corrupt {
				hasEv := false
				for _, ev := range jstNow.Records {
					if ev.Kind == "session.frozen" {
						hasEv = true
						break
					}
				}
				if !hasEv {
					// appendEventPersisted 会从磁盘读 meta 并更新 LastEventSeq；先合并 saveMeta 再补事件，避免旧 m 覆盖新事件序号。
					if dirty {
						if err := s.saveMeta(m); err != nil {
							return nil, err
						}
						dirty = false
					}
					if _, _, _, err := s.appendEventPersisted(runID, EventRecord{
						Kind:         "session.frozen",
						StepID:       m.FirstStepID,
						Body:         fmt.Sprintf("frozen group=%s rulesDigest=%s (backfilled on scan)", m.Group.Name, m.RulesDigest),
						PromptDigest: m.FirstPromptDigest,
					}); err != nil {
						return nil, err
					}
					if refreshed, rerr := s.loadMetaUnlocked(runID); rerr == nil {
						m = refreshed
					}
				}
			}
		}
		if dirty {
			if err := s.saveMeta(m); err != nil {
				return nil, err
			}
		}
		if m.State == "interrupted" || len(m.InterruptedSteps) > 0 || m.NeedsHuman {
			out = append(out, RecoveryRun{
				RunID:            runID,
				State:            m.State,
				InterruptedSteps: append([]string(nil), m.InterruptedSteps...),
				NeedsHuman:       m.NeedsHuman,
				JournalCorrupt:   m.JournalCorrupt,
			})
		}
	}
	return out, nil
}

func computeManifestDigest(m RecoveryBackupManifest) string {
	m.ManifestDigest = ""
	b, _ := json.Marshal(m)
	return sha256Hex(b)
}

// SaveRecoveryBackup 从 sourceDir 读取指定相对路径未提交文件的完整字节和当前冻结规则原文，
// 原子写入 runs/<runID>/recovery-backups/<ts>/ 目录：先写 payload 文件，最后原子写 manifest.json。
// 不删除、不修改 sourceDir 原件。
func (s *Store) SaveRecoveryBackup(runID string, sourceDir string, files []string) (RecoveryBackup, error) {
	if err := s.checkOpen(); err != nil {
		return RecoveryBackup{}, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	m, err := s.loadMetaUnlocked(runID)
	if err != nil {
		return RecoveryBackup{}, err
	}
	ts := time.Now().UTC()
	dirName := ts.Format("20060102T150405.000000000Z")
	backupDir := filepath.Join(s.RunDir(runID), "recovery-backups", dirName)
	if err := os.MkdirAll(filepath.Join(backupDir, "files"), 0o700); err != nil {
		return RecoveryBackup{}, err
	}
	h := s.getHooks()

	// 规则原文：优先取 meta.FrozenRulesJSON，其次取磁盘快照内的 FrozenRulesJSON。
	rulesRaw := copyBytes(m.FrozenRulesJSON)
	if len(rulesRaw) == 0 && m.SnapshotFile != "" {
		if raw, rerr := os.ReadFile(filepath.Join(s.RunDir(runID), filepath.FromSlash(m.SnapshotFile))); rerr == nil {
			var snap SessionSnapshot
			if json.Unmarshal(raw, &snap) == nil {
				rulesRaw = copyBytes(snap.FrozenRulesJSON)
			}
		}
	}
	if len(rulesRaw) == 0 {
		return RecoveryBackup{}, errors.New("no frozen rules available to preserve in recovery backup")
	}
	rulesFile := "frozen-rules.json"
	if err := s.atomicWriteFile(filepath.Join(backupDir, rulesFile), rulesRaw, 0o600, h.BeforeRename, h.AfterRename); err != nil {
		return RecoveryBackup{}, err
	}

	man := RecoveryBackupManifest{
		Version:     1,
		CreatedAt:   ts,
		SourceDir:   sourceDir,
		RulesFile:   rulesFile,
		RulesSHA256: sha256Hex(rulesRaw),
		Files:       make([]BackupEntry, 0, len(files)),
	}
	for _, rel := range files {
		relSlash := filepath.ToSlash(rel)
		if !isLocalRel(relSlash) {
			return RecoveryBackup{}, fmt.Errorf("backup file path %q is not a safe relative path", rel)
		}
		srcPath := filepath.Join(sourceDir, filepath.FromSlash(relSlash))
		info, err := os.Stat(srcPath)
		if err != nil {
			return RecoveryBackup{}, fmt.Errorf("stat uncommitted source file %s: %w", rel, err)
		}
		if info.IsDir() {
			return RecoveryBackup{}, fmt.Errorf("backup entry %s is a directory", rel)
		}
		body, err := os.ReadFile(srcPath)
		if err != nil {
			return RecoveryBackup{}, fmt.Errorf("read uncommitted source file %s: %w", rel, err)
		}
		storedRel := filepath.ToSlash(filepath.Join("files", filepath.FromSlash(relSlash)))
		dstPath := filepath.Join(backupDir, filepath.FromSlash(storedRel))
		if err := s.atomicWriteFile(dstPath, body, 0o600, h.BeforeRename, h.AfterRename); err != nil {
			return RecoveryBackup{}, err
		}
		man.Files = append(man.Files, BackupEntry{Path: storedRel, SHA256: sha256Hex(body), Size: int64(len(body))})
	}
	man.ManifestDigest = computeManifestDigest(man)
	mb, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return RecoveryBackup{}, err
	}
	mb = append(mb, '\n')
	manifestPath := filepath.Join(backupDir, "manifest.json")
	if err := s.atomicWriteFile(manifestPath, mb, 0o600, h.BeforeRename, h.AfterRename); err != nil {
		return RecoveryBackup{}, err
	}
	m.RecoverySource = dirName
	if err := s.saveMeta(m); err != nil {
		return RecoveryBackup{}, err
	}
	return RecoveryBackup{Dir: backupDir, ManifestPath: manifestPath, Manifest: man}, nil
}

// ReadRecoveryBackup 读取备份目录的 manifest，并返回按 manifest 确切存储键索引的原始字节映射。
// 规则文件键是 Manifest.RulesFile，普通文件键是各 Manifest.Files[].Path（files/...），
// 不再额外生成去前缀别名，避免源文件名为 files/... 或 frozen-rules.json 时发生键碰撞。
// 读取时逐个核验 SHA-256 和 manifest digest，损坏即报错。
func ReadRecoveryBackup(dir string) (RecoveryBackup, map[string][]byte, error) {
	mp := filepath.Join(dir, "manifest.json")
	raw, err := os.ReadFile(mp)
	if err != nil {
		return RecoveryBackup{}, nil, err
	}
	var man RecoveryBackupManifest
	if err := json.Unmarshal(raw, &man); err != nil {
		return RecoveryBackup{}, nil, fmt.Errorf("decode backup manifest: %w", err)
	}
	if computeManifestDigest(man) != man.ManifestDigest {
		return RecoveryBackup{}, nil, errors.New("recovery backup manifest digest mismatch")
	}
	out := make(map[string][]byte, len(man.Files)+1)
	rulesBytes, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(man.RulesFile)))
	if err != nil || sha256Hex(rulesBytes) != man.RulesSHA256 {
		return RecoveryBackup{}, nil, errors.New("backup frozen rules bytes missing or sha256 mismatch")
	}
	out[man.RulesFile] = rulesBytes
	for _, fe := range man.Files {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(fe.Path)))
		if err != nil || sha256Hex(b) != fe.SHA256 {
			return RecoveryBackup{}, nil, fmt.Errorf("backup file %s missing or sha256 mismatch", fe.Path)
		}
		out[fe.Path] = b
	}
	return RecoveryBackup{Dir: dir, ManifestPath: mp, Manifest: man}, out, nil
}

// ApplyRecoveryLocation 是用户显式给出原位置和新路径时的恢复入口。
// 顺序：先备份源位置（若存在可读文件）及原规则原文，再核验新路径（真实存在、非空目录、
// 包含预期文件、若给 expectedOID 则必须通过 verifyGit 或 .git 校验），最后持久化 RecoveryLocation。
// 不修改 FrozenRulesJSON，不释放 tombstone。
func (s *Store) ApplyRecoveryLocation(runID, originPath, newPath string, expectedOID, expectedTree string, verifyGit GitVerifier) (RecoveryLocation, error) {
	return s.ApplyRecoveryLocationRequest(runID, RecoveryLocationRequest{
		OriginPath:   originPath,
		NewPath:      newPath,
		ExpectedOID:  expectedOID,
		ExpectedTree: expectedTree,
	}, verifyGit)
}

// ApplyRecoveryLocationRequest 同 ApplyRecoveryLocation，支持显式 {RecoverySource, Files} 备份列表。
// 严格顺序：先把所有应保全的未提交文件（请求 Files ∪ 快照 SessionFiles，以及规则原文）落到恢复备份并算出
// manifest SHA-256，再核验新位置的每一个文件都存在、非空且 SHA 与备份 manifest 完全一致，最后做 Git OID 核验，
// 全部通过才持久化 RecoveryLocation。任一步失败均不持久化位置、不返回成功。
func (s *Store) ApplyRecoveryLocationRequest(runID string, req RecoveryLocationRequest, verifyGit GitVerifier) (RecoveryLocation, error) {
	if err := s.checkOpen(); err != nil {
		return RecoveryLocation{}, err
	}
	originPath := req.OriginPath
	if originPath == "" {
		originPath = req.RecoverySource
	}
	if originPath == "" || req.NewPath == "" {
		return RecoveryLocation{}, errors.New("both originPath/RecoverySource and NewPath are required")
	}

	// 收集快照中已冻结的未提交文件完整字节（若快照可验证读取）。
	snapBodies := make(map[string][]byte)
	snapSHAs := make(map[string]string)
	if snap, err := s.LoadSessionSnapshot(runID); err == nil {
		for _, sf := range snap.SessionFiles {
			rel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(sf.Path)))
			snapBodies[rel] = copyBytes(sf.Body)
			snapSHAs[rel] = sf.SHA256
		}
	}
	backupBodies := make(map[string][]byte)
	if req.BackupDir != "" {
		bk, bodies, berr := ReadRecoveryBackup(req.BackupDir)
		if berr != nil {
			return RecoveryLocation{}, fmt.Errorf("read verified recovery backup: %w", berr)
		}
		m, merr := s.LoadMeta(runID)
		if merr != nil {
			return RecoveryLocation{}, merr
		}
		if !bytes.Equal(bodies[bk.Manifest.RulesFile], m.FrozenRulesJSON) {
			return RecoveryLocation{}, errors.New("recovery backup frozen rules do not match run meta")
		}
		for _, fe := range bk.Manifest.Files {
			rel := strings.TrimPrefix(fe.Path, "files/")
			if !isLocalRel(rel) {
				return RecoveryLocation{}, fmt.Errorf("recovery backup path %q is not a safe relative path", fe.Path)
			}
			body, ok := bodies[filepath.ToSlash(fe.Path)]
			if !ok {
				return RecoveryLocation{}, fmt.Errorf("recovery backup entry %s has no verified bytes", fe.Path)
			}
			backupBodies[rel] = copyBytes(body)
		}
	}

	// 汇总必须备份的相对路径集合：显式 req.Files ∪ 快照 SessionFiles。
	pathSet := make(map[string]bool)
	for _, rel := range req.Files {
		pathSet[filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))] = true
	}
	for rel := range snapBodies {
		pathSet[rel] = true
	}

	originInfo, originStatErr := os.Stat(originPath)
	originReadable := originStatErr == nil && originInfo.IsDir()

	// 按优先级决定每个文件的备份字节：原位置可读原字节 > 快照完整字节；两者都没有则拒绝保全。
	bodies := make(map[string][]byte, len(pathSet))
	for rel := range pathSet {
		if !isLocalRel(rel) {
			return RecoveryLocation{}, fmt.Errorf("file path %q is not a safe relative path", rel)
		}
		preserved := false
		if b, ok := backupBodies[rel]; ok {
			// 显式独立备份已通过 manifest/SHA 核验时优先于会漂移的 origin 当前字节。
			bodies[rel] = copyBytes(b)
			preserved = true
		}
		if !preserved && originReadable {
			if b, rerr := os.ReadFile(filepath.Join(originPath, filepath.FromSlash(rel))); rerr == nil {
				bodies[rel] = b
				preserved = true
			}
		}
		if !preserved {
			if b, ok := snapBodies[rel]; ok {
				bodies[rel] = copyBytes(b)
				preserved = true
			}
		}
		if !preserved {
			return RecoveryLocation{}, fmt.Errorf("cannot preserve uncommitted file %s for recovery: origin %q unreadable/missing and snapshot has no copy; refusing to offer migration success", rel, originPath)
		}
	}

	// 1. 先持久化包含完整字节与规则原文的恢复备份 manifest。
	backup, err := s.saveRecoveryBackupFromBodies(runID, originPath, bodies)
	if err != nil {
		return RecoveryLocation{}, fmt.Errorf("save recovery backup before relocating: %w", err)
	}

	return s.verifyAndPersistLocation(runID, originPath, req.NewPath, req.ExpectedOID, req.ExpectedTree, verifyGit, backup.ManifestPath, snapSHAs)
}

func (s *Store) saveRecoveryBackupFromBodies(runID, sourceDir string, bodies map[string][]byte) (RecoveryBackup, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	m, err := s.loadMetaUnlocked(runID)
	if err != nil {
		return RecoveryBackup{}, err
	}
	rulesRaw := copyBytes(m.FrozenRulesJSON)
	if len(rulesRaw) == 0 {
		return RecoveryBackup{}, errors.New("no frozen rules available to preserve in recovery backup")
	}
	ts := time.Now().UTC()
	backupDir := filepath.Join(s.RunDir(runID), "recovery-backups", ts.Format("20060102T150405.000000000Z"))
	if err := os.MkdirAll(filepath.Join(backupDir, "files"), 0o700); err != nil {
		return RecoveryBackup{}, err
	}
	h := s.getHooks()
	rulesFile := "frozen-rules.json"
	if err := s.atomicWriteFile(filepath.Join(backupDir, rulesFile), rulesRaw, 0o600, h.BeforeRename, h.AfterRename); err != nil {
		return RecoveryBackup{}, err
	}
	man := RecoveryBackupManifest{
		Version:     1,
		CreatedAt:   ts,
		SourceDir:   sourceDir,
		RulesFile:   rulesFile,
		RulesSHA256: sha256Hex(rulesRaw),
	}
	// 排序保证 manifest 顺序稳定可复核。
	rels := make([]string, 0, len(bodies))
	for rel := range bodies {
		rels = append(rels, rel)
	}
	sortStrings(rels)
	for _, rel := range rels {
		body := bodies[rel]
		storedRel := filepath.ToSlash(filepath.Join("files", filepath.FromSlash(rel)))
		if err := s.atomicWriteFile(filepath.Join(backupDir, filepath.FromSlash(storedRel)), body, 0o600, h.BeforeRename, h.AfterRename); err != nil {
			return RecoveryBackup{}, err
		}
		man.Files = append(man.Files, BackupEntry{Path: storedRel, SHA256: sha256Hex(body), Size: int64(len(body))})
	}
	man.ManifestDigest = computeManifestDigest(man)
	mb, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return RecoveryBackup{}, err
	}
	manifestPath := filepath.Join(backupDir, "manifest.json")
	if err := s.atomicWriteFile(manifestPath, append(mb, '\n'), 0o600, h.BeforeRename, h.AfterRename); err != nil {
		return RecoveryBackup{}, err
	}
	m.RecoverySource = manifestPath
	if err := s.saveMeta(m); err != nil {
		return RecoveryBackup{}, err
	}
	return RecoveryBackup{Dir: backupDir, ManifestPath: manifestPath, Manifest: man}, nil
}

func sortStrings(a []string) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}

func (s *Store) verifyAndPersistLocation(runID, originPath, newPath, expectedOID, expectedTree string, verifyGit GitVerifier, manifestPath string, snapSHAs map[string]string) (RecoveryLocation, error) {
	// 2. 核验新路径：真实存在、非空目录、非同名假迁移。
	info, err := os.Stat(newPath)
	if err != nil || !info.IsDir() {
		return RecoveryLocation{}, fmt.Errorf("new recovery path %q must be an existing directory", newPath)
	}
	resolved, err := filepath.EvalSymlinks(newPath)
	if err != nil {
		return RecoveryLocation{}, fmt.Errorf("resolve new recovery path symlinks: %w", err)
	}
	entries, err := os.ReadDir(resolved)
	if err != nil {
		return RecoveryLocation{}, err
	}
	if len(entries) == 0 {
		return RecoveryLocation{}, fmt.Errorf("new recovery path %q is an empty directory", newPath)
	}
	if origResolved, oerr := filepath.EvalSymlinks(originPath); oerr == nil && filepath.Clean(origResolved) == filepath.Clean(resolved) {
		return RecoveryLocation{}, fmt.Errorf("new recovery path %q is the same directory as originPath (not a real relocation)", newPath)
	}
	mBefore, err := s.LoadMeta(runID)
	if err != nil {
		return RecoveryLocation{}, err
	}
	if mBefore.Cwd != "" {
		if mCwdResolved, cerr := filepath.EvalSymlinks(mBefore.Cwd); cerr == nil && filepath.Clean(mCwdResolved) == filepath.Clean(resolved) {
			return RecoveryLocation{}, fmt.Errorf("new recovery path %q equals recorded old cwd %q (refusing fake relocation to same path)", newPath, mBefore.Cwd)
		}
	}

	// 逐个核验备份 manifest 中记录的每一个文件在新位置存在、非空且 SHA 与备份完全一致。
	bk, _, err := ReadRecoveryBackup(filepath.Dir(manifestPath))
	if err != nil {
		return RecoveryLocation{}, fmt.Errorf("read back saved backup manifest for verification: %w", err)
	}
	for _, fe := range bk.Manifest.Files {
		rel := strings.TrimPrefix(fe.Path, "files/")
		cand := filepath.Join(resolved, filepath.FromSlash(rel))
		b, rerr := os.ReadFile(cand)
		if rerr != nil {
			return RecoveryLocation{}, fmt.Errorf("expected file %s missing in new recovery location %s: %w", rel, resolved, rerr)
		}
		if len(b) == 0 {
			return RecoveryLocation{}, fmt.Errorf("expected file %s is empty in new recovery location", rel)
		}
		gotSHA := sha256Hex(b)
		if gotSHA != fe.SHA256 {
			return RecoveryLocation{}, fmt.Errorf("file %s in new location has sha256 %s which differs from preserved backup sha256 %s (dirty or foreign content)", rel, gotSHA, fe.SHA256)
		}
		if snapSHA, ok := snapSHAs[rel]; ok && snapSHA != "" && gotSHA != snapSHA {
			return RecoveryLocation{}, fmt.Errorf("file %s in new location differs from frozen SessionFiles snapshot sha256 %s", rel, snapSHA)
		}
	}

	// Git 身份核验：有 verifyGit 则用它核验；未给 verifyGit 但给了 expectedOID 时调用真实 git rev-parse 核验，绝不只看 .git 文件夹存在。
	oid := expectedOID
	if verifyGit != nil && (expectedOID != "" || expectedTree != "") {
		if err := verifyGit(resolved, expectedOID, expectedTree); err != nil {
			return RecoveryLocation{}, fmt.Errorf("git identity verification failed: %w", err)
		}
	} else if expectedOID != "" || expectedTree != "" {
		if err := verifyGitWithRealGit(resolved, expectedOID, expectedTree); err != nil {
			return RecoveryLocation{}, err
		}
	}

	// 3. 持久化 RecoveryLocation（不改写 FrozenRulesJSON，不动 tombstone）。
	prevResolved, _ := filepath.EvalSymlinks(originPath)
	loc := RecoveryLocation{
		OriginPath:           originPath,
		PreviousResolvedPath: prevResolved,
		NewPath:              newPath,
		ActualRepo:           resolved,
		OID:                  oid,
		Tree:                 expectedTree,
		BackupManifest:       manifestPath,
		CapturedAt:           time.Now().UTC(),
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	m, err := s.loadMetaUnlocked(runID)
	if err != nil {
		return RecoveryLocation{}, err
	}
	loc.Digest = recoveryLocationDigest(loc)
	lb, err := json.MarshalIndent(loc, "", "  ")
	if err != nil {
		return RecoveryLocation{}, err
	}
	h := s.getHooks()
	if err := s.atomicWriteFile(filepath.Join(s.RunDir(runID), "recovery_location.json"), append(lb, '\n'), 0o600, h.BeforeRename, h.AfterRename); err != nil {
		return RecoveryLocation{}, err
	}
	m.RecoverySource = manifestPath
	m.Cwd = newPath
	m.RecoveryNotes = append(m.RecoveryNotes, fmt.Sprintf("recovery location verified at %s (backup=%s)", newPath, manifestPath))
	if err := s.saveMeta(m); err != nil {
		return RecoveryLocation{}, err
	}
	return loc, nil
}

func recoveryLocationDigest(loc RecoveryLocation) string {
	loc.Digest = ""
	b, _ := json.Marshal(loc)
	return sha256Hex(b)
}

// LoadRecoveryLocation 读取已持久化的恢复位置证据并校验 digest。
func (s *Store) LoadRecoveryLocation(runID string) (RecoveryLocation, error) {
	if err := s.checkOpen(); err != nil {
		return RecoveryLocation{}, err
	}
	raw, err := os.ReadFile(filepath.Join(s.RunDir(runID), "recovery_location.json"))
	if err != nil {
		return RecoveryLocation{}, err
	}
	var loc RecoveryLocation
	if err := json.Unmarshal(raw, &loc); err != nil {
		return RecoveryLocation{}, err
	}
	if recoveryLocationDigest(loc) != loc.Digest {
		return RecoveryLocation{}, errors.New("recovery location digest mismatch")
	}
	return loc, nil
}

func verifyGitWithRealGit(dir, expectedOID, expectedTree string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	runGit := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %s failed: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return strings.TrimSpace(string(out)), nil
	}
	if expectedOID != "" {
		head, err := runGit("-C", dir, "rev-parse", "HEAD")
		if err != nil {
			return fmt.Errorf("cannot verify git HEAD for recovery path: %w", err)
		}
		if head != expectedOID {
			return fmt.Errorf("git HEAD %s != expected OID %s in %s", head, expectedOID, dir)
		}
	}
	if expectedTree != "" {
		tree, err := runGit("-C", dir, "rev-parse", "HEAD^{tree}")
		if err != nil {
			return fmt.Errorf("cannot verify git tree for recovery path: %w", err)
		}
		if tree != expectedTree {
			return fmt.Errorf("git tree %s != expected tree %s in %s", tree, expectedTree, dir)
		}
	}
	return nil
}
