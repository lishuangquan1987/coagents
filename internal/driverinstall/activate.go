package driverinstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"coagents/internal/agent"
)

// StageAndActivate 将指定目录项已暂存且验证通过的版本激活；核对 CatalogEntry 与暂存项一致。
func (m *Manager) StageAndActivate(ctx context.Context, s StagedInstall, e CatalogEntry, p ProofReceipt) (InstalledVersion, error) {
	if e.ID != s.ID || e.Version != s.Version {
		return InstalledVersion{}, fmt.Errorf("catalog entry (%s/%s) does not match staged (%s/%s)", e.ID, e.Version, s.ID, s.Version)
	}
	return m.Activate(ctx, s, p)
}

// ProveAndActivate 先运行模型入口验证函数，只有拿到握手与模型进度证明才允许原子激活。
// 验证失败时：若未证实已启动进程停止（!ProvenStopped 或取消），保留暂存现场供审计；
// 若明确未启动验证或已证实停止的普通拒绝，则清理本次暂存目录，不留作新候选。
func (m *Manager) ProveAndActivate(ctx context.Context, s StagedInstall, prove func(context.Context, StagedInstall) (ProofReceipt, error)) (InstalledVersion, error) {
	if prove == nil {
		return InstalledVersion{}, errors.New("nil proof function")
	}
	p, err := prove(ctx, s)
	if err == nil {
		err = validateProof(ctx, s, p)
	}
	if err != nil {
		unprovenStop := p.Cancelled || ctx.Err() != nil || hasStartedUnprovenProof(p)
		if unprovenStop && !p.Stop.ProvenStopped() {
			return InstalledVersion{}, fmt.Errorf("model proof failed with unproven stop (staging retained for audit): %w", err)
		}
		return InstalledVersion{}, errors.Join(fmt.Errorf("model proof failed: %w", err), removeStagingDir(m.root, s.Dir))
	}
	return m.Activate(ctx, s, p)
}

func hasStartedUnprovenProof(p ProofReceipt) bool {
	return p.HandshakeOK || p.DeliveryReceipt
}

func removeStagingDir(root, dir string) error {
	clean, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return err
	}
	stagingRoot, err := filepath.Abs(filepath.Join(root, "staging"))
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(stagingRoot, clean)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return nil // 不在本次 staging 根下，不删除任何外部目录。
	}
	return os.RemoveAll(clean)
}

func validateProof(ctx context.Context, s StagedInstall, p ProofReceipt) error {
	if ctx != nil && ctx.Err() != nil {
		return fmt.Errorf("%w: context cancelled (%v)", ErrInvalidProof, ctx.Err())
	}
	if p.Cancelled || !p.HandshakeOK || !p.ModelProgressObserved {
		return fmt.Errorf("%w: cancelled=%t handshake=%t modelProgress=%t", ErrInvalidProof, p.Cancelled, p.HandshakeOK, p.ModelProgressObserved)
	}
	if p.Version != s.Version {
		return fmt.Errorf("%w: proof version %q != staged %q", ErrInvalidProof, p.Version, s.Version)
	}
	if p.RunID == "" || strings.TrimSpace(p.RawEvidencePath) == "" {
		return fmt.Errorf("%w: missing run id or raw evidence file", ErrInvalidProof)
	}
	st, err := os.Stat(p.RawEvidencePath)
	if err != nil || st.IsDir() || st.Size() == 0 {
		return fmt.Errorf("%w: raw evidence file unreadable or empty", ErrInvalidProof)
	}
	return nil
}

// Activate 把验证通过的暂存目录提交为不可变版本，再原子替换 active 指针。
// 任何提交前失败都保持原 active 版本不变；BeforeCommitActive 钩子在 Manager 锁外执行，不会死锁。
func (m *Manager) Activate(ctx context.Context, s StagedInstall, p ProofReceipt) (InstalledVersion, error) {
	if err := validateProof(ctx, s, p); err != nil {
		return InstalledVersion{}, err
	}
	// 在锁外执行提交前钩子，避免 hook 内调用 Manager 方法死锁。
	m.mu.Lock()
	hook := m.hook.BeforeCommitActive
	m.mu.Unlock()
	if hook != nil {
		if err := hook(); err != nil {
			return InstalledVersion{}, fmt.Errorf("abort before active pointer commit (previous active unchanged): %w", err)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return InstalledVersion{}, err
	}
	ok, cleanStaged := isManagedDir(s.Dir, s.ID)
	if !ok {
		return InstalledVersion{}, ErrNotOwned
	}
	finalDir := filepath.Join(m.versionsDir(s.ID), s.Version)
	if _, err := os.Stat(finalDir); err == nil {
		same, err := sameVersionContent(cleanStaged, finalDir)
		if err != nil || !same {
			return InstalledVersion{}, fmt.Errorf("version %s already exists with different content", s.Version)
		}
		if err := os.RemoveAll(cleanStaged); err != nil {
			return InstalledVersion{}, err
		}
		cleanStaged = finalDir
	} else {
		if err := os.MkdirAll(filepath.Dir(finalDir), 0o755); err != nil {
			return InstalledVersion{}, err
		}
		if err := os.Rename(cleanStaged, finalDir); err != nil {
			return InstalledVersion{}, fmt.Errorf("commit version directory: %w", err)
		}
		cleanStaged = finalDir
	}

	inst := InstalledVersion{
		ID:          s.ID,
		Version:     s.Version,
		Dir:         finalDir,
		ActivatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	data, err := json.MarshalIndent(inst, "", "  ")
	if err != nil {
		return InstalledVersion{}, err
	}
	if err := atomicWriteReplace(m.activeFile(s.ID), data); err != nil {
		return InstalledVersion{}, fmt.Errorf("commit active pointer: %w", err)
	}
	return inst, nil
}

// Active 返回指定驱动当前激活的不可变版本记录。
func (m *Manager) Active(id string) (InstalledVersion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.activeUnlocked(id)
}

func (m *Manager) activeUnlocked(id string) (InstalledVersion, error) {
	b, err := os.ReadFile(m.activeFile(id))
	if os.IsNotExist(err) {
		return InstalledVersion{}, ErrNoActiveVersion
	}
	if err != nil {
		return InstalledVersion{}, err
	}
	var inst InstalledVersion
	if err := json.Unmarshal(b, &inst); err != nil {
		return InstalledVersion{}, err
	}
	if ok, _ := isManagedDir(inst.Dir, id); !ok {
		return InstalledVersion{}, ErrNotOwned
	}
	return inst, nil
}

func sameVersionContent(a, b string) (bool, error) {
	da, err := TreeDigest(a)
	if err != nil {
		return false, err
	}
	db, err := TreeDigest(b)
	return da == db, err
}

// UninstallVersion 卸载指定版本的自管目录；非自管路径或存在运行租约时拒绝。
func (m *Manager) UninstallVersion(ctx context.Context, id, dir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ok, clean := isManagedDir(dir, id)
	versionsRoot, _ := filepath.Abs(filepath.Join(m.versionsDir(id)))
	rel, relErr := filepath.Rel(versionsRoot, clean)
	if !ok || relErr != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return ErrNotOwned
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 1 || parts[0] == "" {
		return ErrNotOwned
	}
	ver := parts[0]
	used, err := m.hasActiveLease(id, ver)
	if err != nil {
		return err
	}
	if used {
		return ErrVersionInUse
	}
	// 先尝试删除目录，成功后再清理 active 指针（若目录删除失败保留原 active 指针不动，避免指针与磁盘双丢）。
	// 若目录删成功但 active 清理失败，Active() 的 isManagedDir 校验会因目录不存在判 ErrNotOwned 而拒绝悬空指针。
	if err := os.RemoveAll(clean); err != nil {
		return fmt.Errorf("remove managed version dir: %w", err)
	}
	if active, err := m.activeUnlocked(id); err == nil && active.Version == ver {
		if err := os.Remove(m.activeFile(id)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove active pointer: %w", err)
		}
	}
	return nil
}

// Uninstall 卸载自管指定版本后执行重探回调并保留原角色绑定快照。
func (m *Manager) Uninstall(ctx context.Context, id, ver string, reprobe func() agent.ProbeResult, bindings func() map[string]string) (UninstallResult, error) {
	if ver != "" {
		dir := filepath.Join(m.versionsDir(id), ver)
		if _, err := os.Stat(dir); err == nil {
			if err := m.UninstallVersion(ctx, id, dir); err != nil {
				return UninstallResult{}, err
			}
		} else if !os.IsNotExist(err) {
			return UninstallResult{}, err
		}
	}
	res := UninstallResult{}
	if reprobe != nil {
		p := reprobe()
		res.Reprobed = true
		res.ProbeStatus = p.Classify()
		if res.ProbeStatus == "" {
			res.ProbeStatus = p.Status
		}
	}
	if bindings != nil {
		b := bindings()
		copied := make(map[string]string, len(b))
		for k, v := range b {
			copied[k] = v
		}
		res.Bindings = copied
		res.BindingsRetained = len(copied) > 0
	}
	return res, nil
}

func atomicWriteReplace(target string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".tmp-active-")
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
	// Windows Go 的 os.Rename 使用 MoveFileEx(MOVEFILE_REPLACE_EXISTING)；失败时直接返回，不做先删后写的非原子替换。
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("atomic replace active pointer: %w", err)
	}
	return nil
}
