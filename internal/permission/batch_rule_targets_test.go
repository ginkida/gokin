package permission

import "testing"

// batch acts on `files`/`pattern`; an `operations` list the model adds is not
// what executes. It must not earn a scoped allow or dodge a scoped deny.
func TestBatchOperationsFieldCarriesNoPathAuthority(t *testing.T) {
	workDir := t.TempDir()
	args := map[string]any{
		"operation":  "delete",
		"files":      []any{"src/main.go"},
		"operations": []any{map[string]any{"file_path": "docs/a.md"}},
	}
	for _, pattern := range []string{"/docs/**", "docs/a.md", "/docs/a.md"} {
		if scopedToolRuleMatchesAt("edit", pattern, "batch", args, workDir, workDir, false) {
			t.Fatalf("allow %q matched a batch call through its operations field", pattern)
		}
	}
	denied := map[string]any{
		"operation":  "delete",
		"files":      []any{"secrets/key"},
		"operations": []any{map[string]any{"file_path": "ok.txt"}},
	}
	if !scopedToolRuleMatchesAt("edit", "/secrets/**", "batch", denied, workDir, workDir, true) {
		t.Fatal("scoped deny was skipped for a batch call whose targets are unknown")
	}
}
