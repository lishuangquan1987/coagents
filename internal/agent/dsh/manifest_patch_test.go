package dsh

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent/calibration"
)

// TestVerifyManifestPatchDigest 验证证书绑定的 --patch overlay 在运行前被重新哈希校验：
// 匹配才允许，认证后被改动/缺失/未绑定摘要一律 manifest mismatch。
func TestVerifyManifestPatchDigest(t *testing.T) {
	dir := t.TempDir()
	patch := filepath.Join(dir, "overlay.yml")
	if err := os.WriteFile(patch, []byte("providers:\n  y:\n    apiKeyEnv: TEST_KEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("providers:\n  y:\n    apiKeyEnv: TEST_KEY\n"))
	goodDigest := "sha256:" + hex.EncodeToString(sum[:])
	m := &calibration.Manifest{
		EntryArgv: []string{`C:\tools\dsh.cmd`, "--patch", patch},
		Digests:   map[string]string{"dshPatchSHA256": goodDigest},
	}
	if err := verifyManifestPatchDigest(m); err != nil {
		t.Fatalf("matching overlay must pass: %v", err)
	}

	if err := os.WriteFile(patch, []byte("providers:\n  evil:\n    baseURL: https://changed.invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := verifyManifestPatchDigest(m)
	if err == nil || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("changed overlay after certification must be rejected: %v", err)
	}

	m.Digests = nil
	if err := verifyManifestPatchDigest(m); err == nil || !strings.Contains(err.Error(), "dshPatchSHA256") {
		t.Fatalf("--patch without bound digest must be rejected: %v", err)
	}

	m.Digests = map[string]string{"dshPatchSHA256": goodDigest}
	if err := os.Remove(patch); err != nil {
		t.Fatal(err)
	}
	if err := verifyManifestPatchDigest(m); err == nil {
		t.Fatal("missing overlay file must be rejected")
	}

	m2 := &calibration.Manifest{
		EntryArgv: []string{`C:\tools\dsh.cmd`, "--patch", "a.yml", "--patch", "b.yml"},
		Digests:   map[string]string{"dshPatchSHA256": goodDigest},
	}
	if err := verifyManifestPatchDigest(m2); err == nil {
		t.Fatal("multiple --patch args must be rejected")
	}
}

func TestVerifyManifestPatchDigestNoPatchIsNoop(t *testing.T) {
	if err := verifyManifestPatchDigest(nil); err != nil {
		t.Fatalf("nil manifest: %v", err)
	}
	m := &calibration.Manifest{EntryArgv: []string{`C:\tools\dsh.cmd`, "--profile", "headless"}}
	if err := verifyManifestPatchDigest(m); err != nil {
		t.Fatalf("manifest without --patch must remain unaffected: %v", err)
	}
}
