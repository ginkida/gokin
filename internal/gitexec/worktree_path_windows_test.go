//go:build windows

package gitexec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsWorktreePathSpelling(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(root, "MixedCase")
	if err := os.Mkdir(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	if !sameWorktreePath(filepath.ToSlash(checkout), checkout) {
		t.Fatal("Windows Git path with forward slashes was rejected")
	}
	alias := filepath.Join(root, "mixedcase")
	if _, err := os.Stat(alias); err == nil && !sameWorktreePath(filepath.ToSlash(alias), checkout) {
		t.Fatal("different casing for the same Windows directory was rejected")
	}
	other := filepath.Join(root, "Different")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	if sameWorktreePath(strings.ToLower(filepath.ToSlash(other)), checkout) {
		t.Fatal("accepted a different Windows directory")
	}
}
