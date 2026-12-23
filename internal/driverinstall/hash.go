package driverinstall

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// TreeDigest 计算包目录的规范化树摘要：对所有非目录常规文件的相对路径与内容 SHA-256 做规范编码后哈希。
// 排除 Coagents 自管标记文件，不包含符号链接等非普通文件（遇到非普通文件返回错误）。
// 构建 CatalogEntry.IntegritySHA256 必须使用该函数计算，整包所有文件都参与校验。
func TreeDigest(root string) (string, error) {
	return treeDigest(root)
}

func treeDigest(root string) (string, error) {
	var files []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == managedMarker {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("package contains non-regular file: %s", rel)
		}
		files = append(files, rel)
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(files)
	type item struct {
		Rel    string `json:"rel"`
		SHA256 string `json:"sha256"`
	}
	items := make([]item, 0, len(files))
	for _, rel := range files {
		s, err := shaFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		items = append(items, item{Rel: rel, SHA256: s})
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("marshal tree digest entries: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
