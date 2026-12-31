package loops

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMemoryWriterRefusesLinkedDirectories(t *testing.T) {
	for _, linked := range []string{".gokin", filepath.Join(".gokin", "loops")} {
		t.Run(linked, func(t *testing.T) {
			work, outside := t.TempDir(), t.TempDir()
			target := outside
			if linked == ".gokin" {
				target = filepath.Join(outside, "loops")
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(filepath.Join(work, ".gokin"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(work, linked)); err != nil {
				t.Skip(err)
			}
			victim := filepath.Join(target, "loop-1.md")
			if err := os.WriteFile(victim, []byte("mine"), 0o600); err != nil {
				t.Fatal(err)
			}

			w := NewMemoryWriter(work)
			if err := w.WriteLoop(&Loop{ID: "loop-1", Task: "t"}); err == nil {
				t.Error("WriteLoop must refuse a linked directory")
			}
			if err := w.DeleteLoop("loop-1"); err == nil {
				t.Error("DeleteLoop must refuse a linked directory")
			}
			if data, err := os.ReadFile(victim); err != nil || string(data) != "mine" {
				t.Fatalf("file outside the workspace changed: %q, %v", data, err)
			}
		})
	}
}
