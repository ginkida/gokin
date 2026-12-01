//go:build unix

package securefs

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOpenRootRegularReadRejectsSpecialEntries(t *testing.T) {
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(directory, "subdir")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "file"), []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("subdir", filepath.Join(directory, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(directory, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := OpenRootRegularRead(directory, filepath.Join("subdir", "file"))
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	for _, name := range []string{"fifo", "subdir", filepath.Join("alias", "file")} {
		if file, err := OpenRootRegularRead(directory, name); err == nil {
			file.Close()
			t.Errorf("unexpected read of %q", name)
		}
	}
}
