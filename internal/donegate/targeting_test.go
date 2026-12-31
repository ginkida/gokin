package donegate

import (
	"os"
	"path/filepath"
	"testing"
)

// writeGoFiles creates the packages, because targets must exist on disk.
func writeGoFiles(t *testing.T, root string, files ...string) {
	t.Helper()
	for _, file := range files {
		path := filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("package "+filepath.Base(filepath.Dir(path))+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestModuleHasTouchedFile_EmptyTouchedReturnsTrue(t *testing.T) {
	// Safety fallback: no touched-paths info = run everything.
	if !moduleHasTouchedFile("/repo/mod-a", "/repo", nil) {
		t.Error("empty touched list should return true (full-sweep fallback)")
	}
}

func TestModuleHasTouchedFile_AbsolutePathMatch(t *testing.T) {
	if !moduleHasTouchedFile("/repo/mod-a", "/repo", []string{"/repo/mod-a/foo.go"}) {
		t.Error("abs path inside module should match")
	}
	if moduleHasTouchedFile("/repo/mod-a", "/repo", []string{"/repo/mod-b/foo.go"}) {
		t.Error("abs path in other module should not match")
	}
}

func TestModuleHasTouchedFile_RelativePathResolved(t *testing.T) {
	// Relative paths get resolved against workDir.
	if !moduleHasTouchedFile("/repo/mod-a", "/repo", []string{"mod-a/foo.go"}) {
		t.Error("relative path resolvable to module should match")
	}
	if moduleHasTouchedFile("/repo/mod-a", "/repo", []string{"mod-b/foo.go"}) {
		t.Error("relative path to other module should not match")
	}
}

func TestModuleHasTouchedFile_DeepPath(t *testing.T) {
	// Files deep within the module hierarchy still count as "inside".
	if !moduleHasTouchedFile("/repo/mod-a", "/repo", []string{"/repo/mod-a/pkg/sub/handler.go"}) {
		t.Error("deep file should count as touched")
	}
}

func TestModuleHasTouchedFile_SiblingPrefixDoesntMatch(t *testing.T) {
	// Prefix overlap trap: "mod-a" and "mod-a2" share a prefix but are
	// distinct modules. pathWithinDir must use proper path semantics.
	if moduleHasTouchedFile("/repo/mod-a", "/repo", []string{"/repo/mod-a2/foo.go"}) {
		t.Error("sibling with shared prefix must not match")
	}
}

func TestDoneGateGoVetTargets_FromTouchedGoFiles(t *testing.T) {
	root := t.TempDir()
	writeGoFiles(t, root, "internal/handler/user.go", "pkg/validator/rules.go")
	profile := Profile{
		GoModules: []string{root},
		WorkDir:   root,
		TouchedPaths: []string{
			"internal/handler/user.go",
			"internal/handler/user_test.go", // same dir
			"pkg/validator/rules.go",
		},
	}
	targets := doneGateGoVetTargets(profile, 5)
	if len(targets) != 2 {
		t.Fatalf("expected 2 unique dirs (handler + validator), got %d: %+v", len(targets), targets)
	}
	// Each should be a directory, framework=go.
	for _, tgt := range targets {
		if tgt.Framework != "go" {
			t.Errorf("expected framework=go, got %q", tgt.Framework)
		}
	}
}

func TestDoneGateGoVetTargets_GoModTriggersWholeModule(t *testing.T) {
	// go.mod edits should vet the whole module, not its directory.
	root := t.TempDir()
	writeGoFiles(t, root, "main.go")
	profile := Profile{
		GoModules:    []string{root},
		WorkDir:      root,
		TouchedPaths: []string{"go.mod"},
	}
	targets := doneGateGoVetTargets(profile, 5)
	if len(targets) != 1 || filepath.Clean(targets[0].Path) != root || !targets[0].Recursive {
		t.Errorf("go.mod edit should target the whole module, got %+v", targets)
	}
}

func TestDoneGateGoVetTargets_CapEnforced(t *testing.T) {
	root := t.TempDir()
	writeGoFiles(t, root, "a/foo.go", "b/foo.go", "c/foo.go", "d/foo.go", "e/foo.go")
	profile := Profile{
		GoModules: []string{root},
		WorkDir:   root,
		TouchedPaths: []string{
			"a/foo.go", "b/foo.go", "c/foo.go",
			"d/foo.go", "e/foo.go",
		},
	}
	targets := doneGateGoVetTargets(profile, 2)
	if len(targets) != 2 {
		t.Errorf("cap=2 not enforced; got %d", len(targets))
	}
}

func TestDoneGateGoVetTargets_NoTouchedGoYieldsEmpty(t *testing.T) {
	// If touched files don't include .go/go.mod/go.sum, we don't
	// produce vet targets (caller falls back to module-wide vet).
	profile := Profile{
		GoModules:    []string{"/repo"},
		WorkDir:      "/repo",
		TouchedPaths: []string{"/repo/README.md", "/repo/config.yaml"},
	}
	if got := doneGateGoVetTargets(profile, 5); got != nil {
		t.Errorf("non-Go touches should yield no targets, got %+v", got)
	}
}

func TestDoneGateGoVetTargets_NoModulesYieldsEmpty(t *testing.T) {
	profile := Profile{
		GoModules:    nil,
		WorkDir:      "/repo",
		TouchedPaths: []string{"/repo/foo.go"},
	}
	if got := doneGateGoVetTargets(profile, 5); got != nil {
		t.Errorf("no Go modules should yield no targets, got %+v", got)
	}
}
