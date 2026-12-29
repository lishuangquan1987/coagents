package outboxroot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareAllowedFilesAndAllows(t *testing.T) {
	repo := t.TempDir()
	root, err := Prepare(repo, "analyst.analyst", []string{"outbox/spec.md", "outbox/plan.json", "report.md", "outbox/nested/notes.md"})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	files := root.AllowedFiles()
	if strings.Join(files, ",") != "nested/notes.md,plan.json,report.md,spec.md" {
		t.Fatalf("AllowedFiles = %v", files)
	}
	spec := filepath.Join(root.Dir, "spec.md")
	if !root.Allows(spec, root.Repo) {
		t.Fatal("absolute whitelist file should be allowed")
	}
	if !root.Allows(filepath.Join(".coagents", "outbox", "analyst.analyst", "spec.md"), root.Repo) {
		t.Fatal("relative whitelist file under repo should be allowed")
	}
	if !root.Allows(filepath.Join(root.Dir, "nested", "notes.md"), root.Repo) {
		t.Fatal("nested whitelist file under member outbox should be allowed")
	}
	if root.Allows(filepath.Join(root.Dir, "nested", "other.md"), root.Repo) {
		t.Fatal("non-whitelisted nested file must not be allowed")
	}
	if root.Allows(filepath.Join(root.Repo, "spec.md"), root.Repo) {
		t.Fatal("same filename at repo root must not be allowed")
	}
	if root.Allows(filepath.Join(root.Dir, "other.txt"), root.Repo) {
		t.Fatal("non-whitelisted file inside outbox root must not be allowed")
	}
	if root.Allows(filepath.Join(root.Dir, "..", "reviewer.reviewer", "review.json"), root.Repo) {
		t.Fatal("other member outbox file must not be allowed")
	}
	if root.Allows("spec.md", root.Repo) {
		t.Fatal("relative name must resolve against baseCwd (repo root), not outbox dir")
	}
}

func TestPrepareRejectsInvalidMemberAndOwnPaths(t *testing.T) {
	repo := t.TempDir()
	for _, member := range []string{"", ".", "..", "bad/member", `bad\member`, "bad:member"} {
		if _, err := Prepare(repo, member, []string{"outbox/spec.md"}); err == nil {
			t.Fatalf("invalid member %q must be rejected", member)
		}
	}
	for _, own := range []string{"../escape.md", "outbox/../escape.md", "/abs.md", "other/dir/file.md", `outbox\spec.md`, "outbox/outbox/spec.md"} {
		sub := t.TempDir()
		if _, err := Prepare(sub, "analyst.analyst", []string{own}); err == nil {
			t.Fatalf("invalid own %q must be rejected", own)
		}
	}
}

func TestAllowsRejectsSymlinkEscape(t *testing.T) {
	repo := t.TempDir()
	root, err := Prepare(repo, "analyst.analyst", []string{"outbox/spec.md"})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root.Dir, "spec.md")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if root.Allows(link, root.Repo) {
		t.Fatal("symlink at whitelist file pointing outside must not be allowed")
	}
}
