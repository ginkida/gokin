package app

import (
	"os"
	"path/filepath"
	"testing"

	"gokin/internal/config"
	"gokin/internal/permission"
)

func TestSDKReadFileRejectsRepointedLaunchRoot(t *testing.T) {
	parent := t.TempDir()
	work := filepath.Join(parent, "work")
	grant := filepath.Join(parent, "grant")
	outside := filepath.Join(parent, "outside")
	sdkTestFile(t, filepath.Join(work, "workspace.txt"), "workspace")
	sdkTestFile(t, filepath.Join(grant, "document.txt"), "granted")
	sdkTestFile(t, filepath.Join(outside, "document.txt"), "ungranted")
	cfg := &config.Config{}
	cfg.Tools.AllowedDirs = []string{grant}
	app := &App{
		config:      cfg,
		workDir:     work,
		permManager: permission.NewManager(permission.DefaultRules(), true),
	}
	request := map[string]any{"subtype": "read_file", "path": filepath.Join(grant, "document.txt")}
	result, err := sdkControl(t, app, request)
	if err != nil || result["contents"] != "granted" {
		t.Fatalf("initial grant: %v, %v", result, err)
	}
	if err := os.Rename(grant, filepath.Join(parent, "former")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, grant); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if result, err := sdkControl(t, app, request); err == nil {
		t.Fatalf("repointed grant exposed content: %v", result)
	}
}
