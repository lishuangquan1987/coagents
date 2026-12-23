// Package driverinstall 实现 Coagents 自有桥接的受控暂存、验通与原子安装。
package driverinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"coagents/internal/agent"
)

var (
	// ErrNoActiveVersion 表示指定驱动尚无激活版本。
	ErrNoActiveVersion = errors.New("no active version for driver")
	// ErrVersionInUse 表示版本仍被运行任务的租约占用。
	ErrVersionInUse = errors.New("version is held by a running lease")
	// ErrNotOwned 表示目录不是 Coagents 自管版本目录。
	ErrNotOwned = errors.New("directory is not managed by Coagents")
	// ErrInvalidProof 表示模型证明不足以证明真实入口可用。
	ErrInvalidProof = errors.New("proof does not establish model entry availability")
)

// Hooks 注入原子操作间的故障点，仅在测试中设置。回调在 Manager 锁外执行，可安全调用 Manager 方法。
type Hooks struct {
	BeforeCommitActive func() error
}

// FetchFunc 将目录项描述的固定内容复制/拉取到 dest。只应写 dest，不写厂商全局目录。
type FetchFunc func(ctx context.Context, e CatalogEntry, dest string) error

// CopyDirFetcher 返回将本地目录 src 原样复制到暂存目录的 fetcher（测试和本地包使用）。
func CopyDirFetcher(src string) FetchFunc {
	return func(ctx context.Context, e CatalogEntry, dest string) error {
		return copyDir(ctx, src, dest)
	}
}

// StagedInstall 是尚未验通的暂存目录；它不是可用安装候选。
type StagedInstall struct {
	ID      string
	Version string
	Dir     string
}

// ProofReceipt 是一次真实入口验证的产物摘要。模型进度与握手必须同时成立。
type ProofReceipt struct {
	HandshakeOK           bool
	ModelProgressObserved bool
	DeliveryReceipt       bool // 取消/停止请求送达证明（可证明验证器确实收到过取消回执）
	Version               string
	Entry                 string
	RunID                 string
	RawEvidencePath       string
	Cancelled             bool
	Stop                  agent.StopFacts
}

// UninstallResult 记录卸载后的重探与绑定保留事实。
type UninstallResult struct {
	Reprobed         bool
	ProbeStatus      agent.AgentStatus
	BindingsRetained bool
	Bindings         map[string]string
}

type leaseRecord struct {
	LeaseID string `json:"leaseId"`
	ID      string `json:"id"`
	Version string `json:"version"`
	RunID   string `json:"runId"`
}

// Manager 管理 root 下 versions/<id>/<version>、staging/、active/ 与 leases/。
// 所有安装版本不可原地覆盖；活动指针通过 active/<id>.json 原子切换。
type Manager struct {
	root string
	mu   sync.Mutex
	hook Hooks
}

// NewManager 创建以 root 为自管安装根目录的管理器。
func NewManager(root string) *Manager {
	return &Manager{root: root}
}

// SetHooks 设置测试故障注入钩子。
func (m *Manager) SetHooks(h Hooks) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hook = h
}

func (m *Manager) versionsDir(id string) string { return filepath.Join(m.root, "versions", id) }

func (m *Manager) activeFile(id string) string { return filepath.Join(m.root, "active", id+".json") }

// Stage 在暂存目录拉取并校验整包目录树摘要与入口文件，不改 active 指针。
// 完整性或前置不满足时清理本次新建暂存；不会触碰已有可用版本，也不写厂商全局配置。
func (m *Manager) Stage(ctx context.Context, e CatalogEntry, fetch FetchFunc) (StagedInstall, error) {
	if err := e.validate(); err != nil {
		return StagedInstall{}, err
	}
	if fetch == nil {
		return StagedInstall{}, errors.New("nil fetch function")
	}
	stagingRoot := filepath.Join(m.root, "staging")
	if err := os.MkdirAll(stagingRoot, 0o755); err != nil {
		return StagedInstall{}, err
	}
	tmpDir, err := os.MkdirTemp(stagingRoot, e.ID+"-"+e.Version+"-")
	if err != nil {
		return StagedInstall{}, err
	}
	if err := fetch(ctx, e, tmpDir); err != nil {
		return StagedInstall{}, errors.Join(fmt.Errorf("fetch staged package: %w", err), os.RemoveAll(tmpDir))
	}
	treeSum, err := TreeDigest(tmpDir)
	if err != nil {
		return StagedInstall{}, errors.Join(fmt.Errorf("compute package tree digest: %w", err), os.RemoveAll(tmpDir))
	}
	if treeSum != lowerHex(e.IntegritySHA256) {
		return StagedInstall{}, errors.Join(fmt.Errorf("package tree integrity mismatch: expected %s got %s", lowerHex(e.IntegritySHA256), treeSum), os.RemoveAll(tmpDir))
	}
	relEntry := e.EntryRelativePath
	if relEntry == "" {
		relEntry = e.EntryArgv0()
	}
	entryPath := filepath.Join(tmpDir, filepath.FromSlash(relEntry))
	st, err := os.Stat(entryPath)
	if err != nil || st.IsDir() {
		return StagedInstall{}, errors.Join(fmt.Errorf("staged entry missing: %s", relEntry), os.RemoveAll(tmpDir))
	}
	if err := writeManagedMarker(tmpDir, e.ID, e.Version); err != nil {
		return StagedInstall{}, errors.Join(err, os.RemoveAll(tmpDir))
	}
	return StagedInstall{ID: e.ID, Version: e.Version, Dir: tmpDir}, nil
}

// AcquireLease 为指定已安装版本登记一个运行任务租约，持有租约的版本禁止替换或卸载。
func (m *Manager) AcquireLease(id, ver, runID string) (string, error) {
	if err := safeComponent(id); err != nil {
		return "", err
	}
	if err := safeComponent(ver); err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(m.versionsDir(id), ver)); err != nil {
		return "", fmt.Errorf("cannot lease missing version %s/%s: %w", id, ver, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	leaseDir := filepath.Join(m.root, "leases")
	if err := os.MkdirAll(leaseDir, 0o755); err != nil {
		return "", err
	}
	suffix, err := randomSuffix()
	if err != nil {
		return "", err
	}
	lid := fmt.Sprintf("lease-%d-%s", time.Now().UnixNano(), suffix)
	lr := leaseRecord{LeaseID: lid, ID: id, Version: ver, RunID: runID}
	data, err := json.Marshal(lr)
	if err != nil {
		return "", fmt.Errorf("marshal lease: %w", err)
	}
	if err := os.WriteFile(filepath.Join(leaseDir, lid+".json"), data, 0o644); err != nil {
		return "", fmt.Errorf("write lease: %w", err)
	}
	return lid, nil
}

// ReleaseLease 释放指定租约。
func (m *Manager) ReleaseLease(leaseID string) error {
	if err := safeComponent(leaseID); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := os.Remove(filepath.Join(m.root, "leases", leaseID+".json")); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove lease file: %w", err)
	}
	return nil
}

func safeComponent(s string) error {
	if s == "" || s == "." || s == ".." || filepath.Base(s) != s {
		return fmt.Errorf("unsafe path component %q", s)
	}
	return nil
}

func randomSuffix() (string, error) {
	var b [4]byte
	if _, err := io.ReadFull(randReader(), b[:]); err != nil {
		return "", fmt.Errorf("read random suffix: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func (m *Manager) hasActiveLease(id, version string) (bool, error) {
	leaseDir := filepath.Join(m.root, "leases")
	entries, err := os.ReadDir(leaseDir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(leaseDir, entry.Name()))
		if err != nil {
			return false, fmt.Errorf("read lease %s: %w", entry.Name(), err)
		}
		var lr leaseRecord
		if err := json.Unmarshal(b, &lr); err != nil {
			// 无法解析归属的损坏租约返回明确错误要求人工核对，既不盲目放行删除也不伪装占用。
			return false, fmt.Errorf("corrupted lease record %s requires manual resolution: %w", entry.Name(), err)
		}
		if lr.ID == id && lr.Version == version {
			return true, nil
		}
	}
	return false, nil
}

func copyDir(ctx context.Context, src, dst string) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("non-regular file in package: %s", rel)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm()|0o100)
		if err != nil {
			in.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		closeOutErr := out.Close()
		closeInErr := in.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeOutErr != nil {
			return closeOutErr
		}
		return closeInErr
	})
}

func lowerHex(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'F' {
			b[i] = c + 32
		}
	}
	return string(b)
}

func shaFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
