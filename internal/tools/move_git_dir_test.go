package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMoveToolRefusesGitDirAsSource(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	result, err := NewMoveTool(dir).Execute(t.Context(), map[string]any{
		"source": filepath.Join(dir, ".git"), "destination": filepath.Join(dir, "plain"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Success {
		t.Error("moving .git away was allowed")
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		t.Errorf(".git is gone: %v", err)
	}
}
