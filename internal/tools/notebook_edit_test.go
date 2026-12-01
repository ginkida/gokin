package tools

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gokin/internal/undo"
)

func TestNotebookEditPreservesNotebookAndUndo(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fixture.ipynb")
	original := []byte(`{"nbformat":4,"nbformat_minor":2,"metadata":{"kernelspec":{"language":"julia"}},"future_field":9007199254740993,"cells":[{"cell_type":"code","source":["old\n","code"],"metadata":{},"execution_count":9,"outputs":[{}]},{"cell_type":"markdown","source":"kept","metadata":{},"attachments":{"file":{}}}]}`)
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	editor := NewNotebookEditTool(dir)
	undoManager := undo.NewManager()
	editor.SetUndoManager(undoManager)
	ctx := ContextWithFileReadTracker(t.Context(), NewFileReadTracker())
	reader := NewReadTool(dir)
	result, err := reader.Execute(ctx, map[string]any{"file_path": path})
	if err != nil || !result.Success || !strings.Contains(result.Content, "ID: cell-0") {
		t.Fatalf("read result: %+v, %v", result, err)
	}
	args := map[string]any{"notebook_path": path, "cell_id": "cell-0", "new_source": "new code"}
	approved, err := PrepareNotebookEdit(ctx, editor, args)
	if err != nil {
		t.Fatal(err)
	}
	result, err = editor.Execute(approved, args)
	if err != nil || !result.Success {
		t.Fatalf("edit: %+v, %v", result, err)
	}
	var output map[string]any
	if err := json.Unmarshal(result.HookToolResponse, &output); err != nil || output["old_source"] != "old\ncode" || output["language"] != "julia" {
		t.Fatalf("structured response %v, %v", output, err)
	}
	updated, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(updated, []byte("9007199254740993")) || !bytes.Contains(updated, []byte(`"attachments"`)) || output["updated_file"] != string(updated) {
		t.Fatalf("updated notebook: %s, %v", updated, err)
	}
	if _, err := undoManager.Undo(); err != nil {
		t.Fatal(err)
	}
	if restored, err := os.ReadFile(path); err != nil || !bytes.Equal(restored, original) {
		t.Fatalf("undo: %s, %v", restored, err)
	}
}

func TestNotebookEditRejectsSameSizeExternalChange(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fixture.ipynb")
	original := []byte(`{"nbformat":4,"cells":[{"cell_type":"markdown","source":"before"}]}`)
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	ctx := ContextWithFileReadTracker(t.Context(), NewFileReadTracker())
	if result, err := NewReadTool(dir).Execute(ctx, map[string]any{"file_path": path}); err != nil || !result.Success {
		t.Fatalf("read: %+v, %v", result, err)
	}
	editor := NewNotebookEditTool(dir)
	args := map[string]any{"notebook_path": path, "cell_id": "cell-0", "new_source": "edited"}
	approved, err := PrepareNotebookEdit(ctx, editor, args)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	external := bytes.ReplaceAll(original, []byte("before"), []byte("change"))
	if err := os.WriteFile(path, external, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if result, err := editor.Execute(approved, args); err != nil || result.Success || !strings.Contains(result.Error, "notebook changed since the last Read") {
		t.Fatalf("edit with a stale snapshot: %+v, %v", result, err)
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, external) {
		t.Fatalf("external data: %s, %v", data, err)
	}
}
