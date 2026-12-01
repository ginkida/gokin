package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gokin/internal/config"
	"gokin/internal/hooks"
)

func TestOutputStylesManagedAndUntrustedSources(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	user, work, managed := filepath.Join(root, "user"), filepath.Join(root, "work"), filepath.Join(root, "managed")
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(user, "output-styles", "shared.md"), "---\nname: Shared\n---\nuser fixture content")
	write(filepath.Join(work, ".claude", "output-styles", "untrusted.md"), "untrusted fixture content")
	write(filepath.Join(work, ".claude", "settings.json"), `{"outputStyle":"untrusted"}`)
	write(filepath.Join(managed, ".claude", "output-styles", "shared.md"), "---\nname: Shared\n---\nmanaged fixture content")
	write(filepath.Join(managed, "managed-settings.json"), `{"outputStyle":"Shared"}`)
	if err := os.Symlink(filepath.Join(work, ".claude", "output-styles", "untrusted.md"), filepath.Join(user, "output-styles", "linked.md")); err != nil {
		t.Fatal(err)
	}
	manager := hooks.NewManager(false, work)
	manager.ConfigureClaudeSettings(work, user, false)
	manager.ConfigureClaudeManagedSettings(managed)
	app := &App{config: &config.Config{}, workDir: work, hooksManager: manager}
	app.initializeOutputStyles(t.Context())
	name, names := app.outputStyleMetadata()
	if name != "Shared" || !slices.Equal(names, append(slices.Clone(builtInOutputStyleNames), "Shared")) {
		t.Fatalf("unexpected style metadata %q, %v", name, names)
	}
	result := app.composeRunSystemInstruction("base")
	if !strings.Contains(result, "managed fixture content") || strings.Contains(result, "user fixture content") {
		t.Fatalf("wrong style source: %q", result)
	}
}
