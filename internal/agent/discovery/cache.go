package discovery

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrNoValidCache 表示 agents.json 不存在或不是一次已完成的完整发现。
var ErrNoValidCache = errors.New("no complete agents.json cache")

// preferencesFile 与发现结果分开存，避免在尚未完成全量扫描时误造 Completed=true 的 agents.json。
const preferencesFile = "preferences.json"

// GlobalDir 返回全局配置根 ~/.coagents（所有平台统一，不随 OS 配置目录迁移）。
func GlobalDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".coagents"), nil
}

func (s *Scanner) cachePath() string { return filepath.Join(s.opts.GlobalDir, GlobalCacheFile) }
func (s *Scanner) prefsPath() string { return filepath.Join(s.opts.GlobalDir, preferencesFile) }

type preferencesFileData struct {
	Schema int                         `json:"schema"`
	Manual []ManualEntry               `json:"manual"`
	Models map[string]ModelChoiceState `json:"models"`
}

// LoadCache 读取完整缓存；文件不存在、JSON 半截、Schema 不符或 Completed=false 一律返回 ErrNoValidCache，
// 绝不把坏文件里的半截状态读作可用实例。
func (s *Scanner) LoadCache() (*CacheFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadCacheLocked()
}

func (s *Scanner) loadCacheLocked() (*CacheFile, error) {
	cf, err := s.readRawCacheLocked()
	if err != nil {
		return nil, err
	}
	if cf.Schema != 1 || !cf.Completed || cf.LastFullAt.IsZero() {
		return nil, ErrNoValidCache
	}
	if cf.Models == nil {
		cf.Models = map[string]ModelChoiceState{}
	}
	return cf, nil
}

func (s *Scanner) readRawCacheLocked() (*CacheFile, error) {
	raw, err := os.ReadFile(s.cachePath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNoValidCache
		}
		return nil, fmt.Errorf("read agents.json: %w", err)
	}
	var cf CacheFile
	if err := json.Unmarshal(raw, &cf); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoValidCache, err)
	}
	return &cf, nil
}

// writeCacheAtomic 完整写入临时文件并 fsync，再由 os.Rename 原子替换目标。
func (s *Scanner) writeCacheAtomic(cf *CacheFile) error {
	if err := os.MkdirAll(s.opts.GlobalDir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal agents.json: %w", err)
	}
	return atomicWriteFile(s.cachePath(), data, 0o644)
}

func (s *Scanner) writePrefsAtomic(manual []ManualEntry, models map[string]ModelChoiceState) error {
	mc := make(map[string]ModelChoiceState, len(models))
	for k, v := range models {
		mc[k] = v
	}
	data, err := json.MarshalIndent(preferencesFileData{Schema: 1, Manual: append([]ManualEntry(nil), manual...), Models: mc}, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(s.prefsPath(), data, 0o644)
}

func (s *Scanner) loadPrefsLocked() ([]ManualEntry, map[string]ModelChoiceState) {
	raw, err := os.ReadFile(s.prefsPath())
	if err != nil {
		return nil, map[string]ModelChoiceState{}
	}
	var p preferencesFileData
	if err := json.Unmarshal(raw, &p); err != nil || p.Schema != 1 {
		return nil, map[string]ModelChoiceState{}
	}
	if p.Models == nil {
		p.Models = map[string]ModelChoiceState{}
	}
	return p.Manual, p.Models
}

func atomicWriteFile(target string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create cache dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".cache-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp cache: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp cache: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("fsync temp cache: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp cache: %w", err)
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return fmt.Errorf("chmod temp cache: %w", err)
	}
	// Go 在 Windows 的 os.Rename 使用 MoveFileEx(MOVEFILE_REPLACE_EXISTING) 原子替换，不做非原子的先删后写兜底。
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("atomic rename %s: %w", filepath.Base(target), err)
	}
	return nil
}

func (s *Scanner) persistModelChoiceLocked(instanceID string, st ModelChoiceState) error {
	models := make(map[string]ModelChoiceState, len(s.modelChoices)+1)
	for k, v := range s.modelChoices {
		models[k] = v
	}
	models[instanceID] = st
	if err := s.writePrefsAtomic(s.manual, models); err != nil {
		return err
	}
	s.modelChoices[instanceID] = st
	// 若已有完整缓存也同步更新 Models 字段，保持两边一致。
	if cf, err := s.loadCacheLocked(); err == nil {
		cf.Models[instanceID] = st
		if err := s.writeCacheAtomic(cf); err != nil {
			return fmt.Errorf("sync models in agents.json: %w", err)
		}
	}
	return nil
}
