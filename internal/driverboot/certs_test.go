package driverboot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent/calibration"
)

func TestCertForDriverRequiresEntryMatch(t *testing.T) {
	root := t.TempDir()
	entryA := filepath.Join(root, "entry-a")
	entryB := filepath.Join(root, "entry-b")
	other := filepath.Join(root, "other", "entry-a")
	dshCert := testCert(t, "dsh", entryA, testDSHVersion)
	acpCert := testCert(t, "claude", entryB, "1.2.3")
	boot := New(Options{
		GlobalDir: t.TempDir(),
		Manifests: map[string]*calibration.Manifest{
			"dsh-native": dshCert,
			"acp-claude": acpCert,
		},
	})

	if got := boot.CertFor("dsh-native", entryA); got != dshCert {
		t.Fatalf("same entry must return cert, got %+v", got)
	}
	if got := boot.CertFor("dsh-native", entryB); got != nil {
		t.Fatalf("different entry must not borrow another entry's cert, got %+v", got)
	}
	if got := boot.CertFor("dsh-native", other); got != nil {
		t.Fatalf("same basename at a different path must not match, got %+v", got)
	}
	if got := boot.CertFor("acp-claude", entryB); got != acpCert {
		t.Fatalf("acp cert for matching entry, got %+v", got)
	}
	if got := boot.CertFor("acp-claude", entryA); got != nil {
		t.Fatalf("acp cert must not match unrelated entry, got %+v", got)
	}
	if got := boot.CertFor("unknown-driver", entryA); got != nil {
		t.Fatalf("unknown driver must return nil, got %+v", got)
	}
	// 既有语义：entryPath 为空时只按 driverID 查（LocalEngine 原 certForDriverLocked 行为）。
	if got := boot.CertFor("dsh-native", ""); got != dshCert {
		t.Fatalf("empty entry path must keep legacy driver-only lookup, got %+v", got)
	}
	// sameFilePath 的 EqualFold 语义：大小写不同的同一路径仍匹配。
	if got := boot.CertFor("dsh-native", strings.ToUpper(entryA)); got != dshCert {
		t.Fatalf("case-folded same entry must match, got %+v", got)
	}
}

func TestSameFilePathCase(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "Entry.EXE")
	if !sameFilePath(a, filepath.Join(dir, "entry.exe")) {
		t.Fatalf("same path with different case must compare equal")
	}
	if sameFilePath(a, filepath.Join(dir, "other.exe")) {
		t.Fatalf("different files must not compare equal")
	}
	cleaned := filepath.Join(dir, "sub", "..", "Entry.EXE")
	if !sameFilePath(cleaned, a) {
		t.Fatalf("path cleaned via .. must compare equal: %q vs %q", cleaned, a)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if rel, rerr := filepath.Rel(wd, a); rerr == nil {
		if !sameFilePath(rel, a) {
			t.Fatalf("relative path %q and absolute path %q must compare equal", rel, a)
		}
	}
}
