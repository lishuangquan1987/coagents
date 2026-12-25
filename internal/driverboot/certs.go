package driverboot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"coagents/internal/agent/calibration"
	"coagents/internal/agent/dsh"
)

// loadCalibrationManifests 只读取已存在且通过 CertifiedAvailable() 的 manifest.json，绝不生成或伪造证书。
func loadCalibrationManifests(explicit map[string]*calibration.Manifest, manifestDir, globalDir string) map[string]*calibration.Manifest {
	out := map[string]*calibration.Manifest{}
	add := func(key string, m *calibration.Manifest) {
		if m == nil || m.CertifiedAvailable() != nil {
			return
		}
		if key == "" {
			key = normalizeCertDriverID(m)
		}
		if key != "" {
			out[key] = m
		}
	}
	for k, m := range explicit {
		add(k, m)
	}

	dirs := []string{}
	if manifestDir != "" {
		dirs = append(dirs, manifestDir)
	}
	if globalDir != "" {
		dirs = append(dirs, filepath.Join(globalDir, "calibration"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		homeCal := filepath.Join(home, ".coagents", "calibration")
		dup := false
		for _, d := range dirs {
			if filepath.Clean(d) == filepath.Clean(homeCal) {
				dup = true
			}
		}
		if !dup {
			dirs = append(dirs, homeCal)
		}
	}

	seenFile := map[string]bool{}
	for _, root := range dirs {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		// 支持两种布局：calibration/manifest.json（扁平）与 calibration/<driver>/manifest.json（一级子目录；
		// 不递归更深层，与既有 LocalEngine 行为一致）。
		candidates := []string{filepath.Join(root, "manifest.json")}
		for _, ent := range entries {
			if ent.IsDir() {
				candidates = append(candidates, filepath.Join(root, ent.Name(), "manifest.json"))
			}
		}
		for _, file := range candidates {
			abs, _ := filepath.Abs(file)
			if seenFile[abs] {
				continue
			}
			seenFile[abs] = true
			b, err := os.ReadFile(file)
			if err != nil {
				continue
			}
			var m calibration.Manifest
			if err := json.Unmarshal(b, &m); err != nil {
				continue
			}
			add("", &m)
		}
	}
	return out
}

func normalizeCertDriverID(m *calibration.Manifest) string {
	switch m.Driver {
	case "dsh", "dsh-native", "deepseek-harness":
		return dsh.Name
	case "claude", "acp-claude":
		return "acp-claude"
	case "codex", "acp-codex":
		return "acp-codex"
	case "reasonix", "acp-reasonix":
		return "acp-reasonix"
	}
	return m.Driver
}

func sameFilePath(a, b string) bool {
	ra, ea := filepath.Abs(a)
	rb, eb := filepath.Abs(b)
	if ea != nil || eb != nil {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return strings.EqualFold(filepath.Clean(ra), filepath.Clean(rb))
}
