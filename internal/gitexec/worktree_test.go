package gitexec

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLinkedWorktreeDirectoriesRequiresReciprocalPointers(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(root, "linked")
	common := filepath.Join(root, "main", ".git")
	admin := filepath.Join(common, "worktrees", "linked")
	for _, dir := range []string{checkout, admin} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	put := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(checkout, ".git"), "gitdir: ../main/.git/worktrees/linked")
	put(filepath.Join(admin, "commondir"), "../..")
	backlink := filepath.Join(admin, "gitdir")
	put(backlink, filepath.Join(root, "other", ".git"))
	if _, _, err := LinkedWorktreeDirectories(checkout); err == nil {
		t.Fatal("accepted a marker registered to a different checkout")
	}
	relative, err := filepath.Rel(admin, filepath.Join(checkout, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	put(backlink, relative)
	if gotAdmin, gotCommon, err := LinkedWorktreeDirectories(checkout); err != nil || gotAdmin != admin || gotCommon != common {
		t.Fatalf("linked checkout metadata = (%q, %q, %v)", gotAdmin, gotCommon, err)
	}
}
