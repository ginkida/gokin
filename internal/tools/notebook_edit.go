package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/genai"

	"gokin/internal/fileutil"
	"gokin/internal/securefs"
	"gokin/internal/security"
	"gokin/internal/undo"
)

const notebookSizeLimit = LargeFileSizeMB * 1024 * 1024

// Serialize notebook commits across workspace tool instances.
var notebookCommitMu sync.Mutex

type NotebookEditTool struct {
	workDir       string
	pathValidator *security.PathValidator
	readTracker   *FileReadTracker
	undoManager   *undo.Manager
}

func NewNotebookEditTool(workDir string) *NotebookEditTool {
	return &NotebookEditTool{workDir: workDir, pathValidator: security.NewWorkspacePathValidator(workDir, []string{workDir}, false)}
}

func (t *NotebookEditTool) SetAllowedDirs(dirs []string) {
	t.pathValidator.SetAllowedDirs(append([]string{t.workDir}, dirs...))
}

func (t *NotebookEditTool) SetReadTracker(tracker *FileReadTracker)      { t.readTracker = tracker }
func (t *NotebookEditTool) SetUndoManager(manager *undo.Manager)         { t.undoManager = manager }
func (t *NotebookEditTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *NotebookEditTool) Name() string { return "notebook_edit" }
func (t *NotebookEditTool) Description() string {
	return "Replace, insert, or delete one cell in a Jupyter notebook (.ipynb). Read the notebook first. Use the cell ID or a zero-based cell-N address. Insert at the beginning by omitting cell_id, or after the given cell."
}

func (t *NotebookEditTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{Name: t.Name(), Description: t.Description(), Parameters: &genai.Schema{
		Type: genai.TypeObject,
		Properties: map[string]*genai.Schema{
			"notebook_path": {Type: genai.TypeString, Description: "Absolute path to the notebook file"},
			"cell_id":       {Type: genai.TypeString, Description: "Target cell ID or zero-based cell-N address"},
			"new_source":    {Type: genai.TypeString, Description: "New cell source. Use an empty string for deletion."},
			"cell_type":     {Type: genai.TypeString, Enum: []string{"code", "markdown"}, Description: "Required for insertion. For replacement the current type is the default."},
			"edit_mode":     {Type: genai.TypeString, Enum: []string{"replace", "insert", "delete"}, Description: "Defaults to replace"},
		},
		Required: []string{"notebook_path", "new_source"},
	}}
}

func (t *NotebookEditTool) Validate(args map[string]any) error {
	path, _ := GetString(args, "notebook_path")
	if !filepath.IsAbs(path) || !strings.EqualFold(filepath.Ext(path), ".ipynb") {
		return NewValidationError("notebook_path", "requires an absolute .ipynb path")
	}
	if _, ok := GetString(args, "new_source"); !ok {
		return NewValidationError("new_source", "requires a string")
	}
	for _, key := range []string{"edit_mode", "cell_id", "cell_type"} {
		if value, exists := args[key]; exists {
			if _, ok := value.(string); !ok {
				return NewValidationError(key, "requires a string")
			}
		}
	}
	mode := GetStringDefault(args, "edit_mode", "replace")
	cellType, hasType := GetString(args, "cell_type")
	if hasType && cellType != "code" && cellType != "markdown" {
		return NewValidationError("cell_type", "must be code or markdown")
	}
	switch mode {
	case "insert":
		if !hasType {
			return NewValidationError("cell_type", "is required for insert")
		}
	case "replace", "delete":
		if GetStringDefault(args, "cell_id", "") == "" {
			return NewValidationError("cell_id", "is required for replace and delete")
		}
	default:
		return NewValidationError("edit_mode", "must be replace, insert, or delete")
	}
	return nil
}

func (t *NotebookEditTool) notebookPath(args map[string]any) (string, error) {
	path, err := t.pathValidator.ValidateFile(GetStringDefault(args, "notebook_path", ""))
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(filepath.Ext(path), ".ipynb") {
		return "", fmt.Errorf("resolved path must be a .ipynb file")
	}
	return path, security.IsBlockedWritePath(path)
}

func (t *NotebookEditTool) readStamp(ctx context.Context, path string, info os.FileInfo) (notebookReadStamp, error) {
	tracker := readTrackerForContext(ctx, t.readTracker)
	if tracker != nil {
		if stamp, ok := tracker.notebookRead(path, info); ok {
			return stamp, nil
		}
	}
	return notebookReadStamp{}, fmt.Errorf("read-before-edit: call the read tool on %s before editing the notebook", path)
}

type notebookEditStampKey struct{}

type notebookEditStamp struct {
	path string
	read notebookReadStamp
}

// PrepareNotebookEdit binds the notebook read to the upcoming permission check.
func PrepareNotebookEdit(ctx context.Context, tool Tool, args map[string]any) (context.Context, error) {
	notebook, ok := tool.(*NotebookEditTool)
	if !ok {
		return ctx, nil
	}
	path, err := notebook.notebookPath(args)
	if err != nil {
		return ctx, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return ctx, err
	}
	if !info.Mode().IsRegular() || info.Size() > notebookSizeLimit {
		return ctx, fmt.Errorf("notebook must be a regular file of at most %d MB", LargeFileSizeMB)
	}
	stamp, err := notebook.readStamp(ctx, path, info)
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, notebookEditStampKey{}, notebookEditStamp{path: path, read: stamp}), nil
}

func (t *NotebookEditTool) Execute(ctx context.Context, args map[string]any) (ToolResult, error) {
	if err := t.Validate(args); err != nil {
		return ToolResult{}, err
	}
	path, err := t.notebookPath(args)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	dir, name := filepath.Split(path)
	root, err := securefs.OpenCanonicalRoot(filepath.Clean(dir))
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	defer root.Close()
	file, err := securefs.OpenRegularAt(root, name)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	stamp, err := t.readStamp(ctx, path, info)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	if approved, ok := ctx.Value(notebookEditStampKey{}).(notebookEditStamp); ok &&
		(approved.path != path || !os.SameFile(approved.read.info, stamp.info) || approved.read.digest != stamp.digest) {
		return NewErrorResult("notebook changed after the permission check; read it again"), nil
	}
	before, err := io.ReadAll(io.LimitReader(file, notebookSizeLimit+1))
	if err != nil || len(before) > notebookSizeLimit {
		return NewErrorResult("notebook is unreadable or exceeds the read size limit"), nil
	}
	if sha256.Sum256(before) != stamp.digest {
		return NewErrorResult("notebook changed since the last Read; read it again"), nil
	}
	result, after, err := editNotebook(before, path, args)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	if len(after) > notebookSizeLimit {
		return NewErrorResult("updated notebook exceeds the read size limit"), nil
	}

	notebookCommitMu.Lock()
	defer notebookCommitMu.Unlock()
	err = fileutil.AtomicWriteInRoot(root, name, after, info.Mode().Perm(), func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, err := os.Lstat(path)
		if err != nil || !os.SameFile(info, current) || current.Mode() != info.Mode() ||
			current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
			return fmt.Errorf("notebook changed while preparing the edit; read it again")
		}
		entry, err := securefs.OpenRegularAt(root, name)
		if err != nil {
			return err
		}
		defer entry.Close()
		data, err := io.ReadAll(io.LimitReader(entry, notebookSizeLimit+1))
		if err != nil || !bytes.Equal(before, data) {
			return fmt.Errorf("notebook changed while preparing the edit; read it again")
		}
		return nil
	})
	if err != nil && !errors.Is(err, fileutil.ErrAtomicWriteCommitUncertain) {
		return NewErrorResult(err.Error()), nil
	}
	if t.undoManager != nil {
		change := undo.NewFileChange(path, t.Name(), before, after, false)
		change.Mode = info.Mode().Perm()
		t.undoManager.Record(*change)
	}
	tracker := readTrackerForContext(ctx, t.readTracker)
	tracker.InvalidateFile(path)
	// Subsequent edits can use the version produced by this operation, which
	// the caller already knows. Any out-of-band change still invalidates it.
	if current, statErr := root.Lstat(name); statErr == nil && current.Mode().IsRegular() {
		tracker.recordNotebookRead(path, notebookReadStamp{info: current, digest: sha256.Sum256(after)})
	}
	result.accessedFile = path
	if err != nil {
		result.Content += "\nNotebook was updated, but syncing the parent directory failed: " + err.Error()
	}
	return result, nil
}

type notebookFields map[string]json.RawMessage

func (f notebookFields) str(key string) string {
	var text string
	_ = json.Unmarshal(f[key], &text)
	return text
}

func (f notebookFields) setString(key, value string) {
	f[key], _ = json.Marshal(value)
}

func editNotebook(before []byte, path string, args map[string]any) (ToolResult, []byte, error) {
	var doc notebookFields
	var format int
	var cells []notebookFields
	if json.Unmarshal(before, &doc) != nil || json.Unmarshal(doc["nbformat"], &format) != nil || format != 4 ||
		json.Unmarshal(doc["cells"], &cells) != nil || cells == nil {
		return ToolResult{}, nil, fmt.Errorf("expected a Jupyter nbformat 4 notebook with a cells array")
	}
	mode := GetStringDefault(args, "edit_mode", "replace")
	id := GetStringDefault(args, "cell_id", "")
	cellType := GetStringDefault(args, "cell_type", "")
	source := GetStringDefault(args, "new_source", "")
	var index = -1
	if id != "" {
		index = notebookCellIndex(cells, id)
		if index < 0 || cells[index] == nil {
			return ToolResult{}, nil, fmt.Errorf("cell %q was not found", id)
		}
	}
	oldSource := ""
	verb := "Updated"
	switch mode {
	case "insert":
		cell := notebookFields{"metadata": json.RawMessage(`{}`)}
		for {
			var random [4]byte
			if _, err := rand.Read(random[:]); err != nil {
				return ToolResult{}, nil, err
			}
			id = hex.EncodeToString(random[:])
			if notebookCellIndex(cells, id) < 0 {
				break
			}
		}
		cell.setString("id", id)
		setNotebookCellSource(cell, cellType, source)
		cells = slices.Insert(cells, index+1, cell)
		verb = "Inserted"
	case "replace", "delete":
		cell := cells[index]
		oldSource = cell.str("source")
		var lines []string
		if json.Unmarshal(cell["source"], &lines) == nil && lines != nil {
			oldSource = strings.Join(lines, "")
		}
		if cellType == "" || mode == "delete" {
			cellType = cell.str("cell_type")
		}
		if mode == "delete" {
			cells = slices.Delete(cells, index, index+1)
			verb = "Deleted"
		} else {
			setNotebookCellSource(cell, cellType, source)
		}
	}

	doc["cells"], _ = json.Marshal(cells)
	after, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		return ToolResult{}, nil, err
	}
	after = append(after, '\n')
	status := fmt.Sprintf("%s cell %s", verb, id)
	if mode != "delete" {
		status += " with " + source
	}
	result := NewSuccessResult(status)
	response := map[string]any{
		"notebook_path": path, "cell_id": id, "cell_type": cellType, "edit_mode": mode, "new_source": source,
		"original_file": string(before), "updated_file": string(after), "language": notebookLanguage(doc["metadata"]), "error": "",
	}
	if mode != "insert" {
		response["old_source"] = oldSource
	}
	result.HookToolResponse, _ = json.Marshal(response)
	result.HostToolResponse = result.HookToolResponse
	return result, after, nil
}

func notebookCellIndex(cells []notebookFields, id string) int {
	if index := slices.IndexFunc(cells, func(cell notebookFields) bool { return cell.str("id") == id }); index >= 0 {
		return index
	}
	if suffix, ok := strings.CutPrefix(id, "cell-"); ok {
		if index, err := strconv.Atoi(suffix); err == nil && index >= 0 && index < len(cells) && strconv.Itoa(index) == suffix {
			return index
		}
	}
	return -1
}

func setNotebookCellSource(cell notebookFields, cellType, source string) {
	cell.setString("cell_type", cellType)
	cell.setString("source", source)
	if cellType == "code" {
		cell["outputs"] = json.RawMessage(`[]`)
		cell["execution_count"] = json.RawMessage(`null`)
		delete(cell, "attachments")
		return
	}
	delete(cell, "outputs")
	delete(cell, "execution_count")
}

func notebookLanguage(raw json.RawMessage) string {
	var metadata struct {
		LanguageInfo struct{ Name string }
		Kernelspec   struct{ Language string }
	}
	// Metadata is optional on legacy notebooks.
	var fields notebookFields
	_ = json.Unmarshal(raw, &fields)
	_ = json.Unmarshal(fields["language_info"], &metadata.LanguageInfo)
	_ = json.Unmarshal(fields["kernelspec"], &metadata.Kernelspec)
	if metadata.LanguageInfo.Name != "" {
		return metadata.LanguageInfo.Name
	}
	if metadata.Kernelspec.Language != "" {
		return metadata.Kernelspec.Language
	}
	return "python"
}
