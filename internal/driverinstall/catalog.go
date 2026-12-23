package driverinstall

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"coagents/internal/agent/calibration"
)

var hex64Pattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// CatalogEntry 是一条受控安装目录项：来源、固定版本、包树完整性哈希与真实校准证书缺一不可。
type CatalogEntry struct {
	ID      string
	Package string
	Version string
	// IntegritySHA256 是规范化包目录树摘要（由 TreeDigest 计算，排除管理标记文件）。
	// 单文件包也同样对整包目录计算 TreeDigest，避免仅验单文件而放过同包恶意 DLL/脚本。
	IntegritySHA256   string
	EntryRelativePath string
	Cert              *calibration.Manifest
	RuntimeCheck      func() bool
}

// EntryArgv0 返回安装后入口的可执行文件名。
func (e CatalogEntry) EntryArgv0() string {
	if strings.TrimSpace(e.EntryRelativePath) != "" {
		return filepath.Base(e.EntryRelativePath)
	}
	return "entry.bin"
}

func (e CatalogEntry) validate() error {
	if strings.TrimSpace(e.ID) == "" || strings.ContainsAny(e.ID, `/\`) {
		return fmt.Errorf("invalid catalog id %q", e.ID)
	}
	v := strings.ToLower(strings.TrimSpace(e.Version))
	if v == "" || v == "latest" || v == "unknown" {
		return fmt.Errorf("catalog version must be pinned, got %q", e.Version)
	}
	if !hex64Pattern.MatchString(e.IntegritySHA256) {
		return fmt.Errorf("catalog entry requires a sha256 integrity digest")
	}
	if e.Cert == nil {
		return fmt.Errorf("catalog entry has no calibration manifest")
	}
	if err := e.Cert.CertifiedAvailable(); err != nil {
		return fmt.Errorf("catalog calibration certificate is not CertifiedAvailable: %w", err)
	}
	if e.Cert.Version != e.Version {
		return fmt.Errorf("catalog version %q does not match certificate version %q", e.Version, e.Cert.Version)
	}
	if e.RuntimeCheck != nil && !e.RuntimeCheck() {
		return fmt.Errorf("catalog runtime dependency check failed")
	}
	return nil
}

// InstalledVersion 是已通过原子激活的自管版本记录。
type InstalledVersion struct {
	ID          string `json:"id"`
	Version     string `json:"version"`
	Dir         string `json:"dir"`
	ActivatedAt string `json:"activatedAt"`
}

type markerFile struct {
	ManagedBy string `json:"managedBy"`
	ID        string `json:"id"`
	Version   string `json:"version"`
}

const managedMarker = ".coagents-managed.json"
const managedByValue = "coagents-driverinstall"

func writeManagedMarker(dir, id, version string) error {
	data, err := json.Marshal(markerFile{ManagedBy: managedByValue, ID: id, Version: version})
	if err != nil {
		return fmt.Errorf("marshal managed marker: %w", err)
	}
	path := filepath.Join(dir, managedMarker)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write managed marker: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("commit managed marker: %w", err)
	}
	return nil
}

func isManagedDir(dir string, id string) (bool, string) {
	abs, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return false, ""
	}
	m := readMarker(abs)
	if m == nil || m.ManagedBy != managedByValue {
		return false, abs
	}
	if id != "" && m.ID != id {
		return false, abs
	}
	return true, abs
}

func readMarker(dir string) *markerFile {
	b, err := os.ReadFile(filepath.Join(dir, managedMarker))
	if err != nil {
		return nil
	}
	var m markerFile
	if err := json.Unmarshal(b, &m); err != nil {
		return nil
	}
	return &m
}
