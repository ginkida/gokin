package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"google.golang.org/genai"

	"gokin/internal/security"
	"gokin/internal/undo"
)

// MoveTool moves/renames files or directories.
type MoveTool struct {
	workDir       string
	undoManager   *undo.Manager
	pathValidator *security.PathValidator
}

// NewMoveTool creates a new MoveTool instance.
func NewMoveTool(workDir string) *MoveTool {
	return &MoveTool{
		workDir:       workDir,
		pathValidator: security.NewWorkspacePathValidator(workDir, []string{workDir}, false),
	}
}

// SetUndoManager sets the undo manager for tracking changes.
func (t *MoveTool) SetUndoManager(manager *undo.Manager) {
	t.undoManager = manager
}

// SetAllowedDirs sets additional allowed directories for path validation.
func (t *MoveTool) SetAllowedDirs(dirs []string) {
	allDirs := append([]string{t.workDir}, dirs...)
	if t.pathValidator == nil {
		t.pathValidator = security.NewWorkspacePathValidator(t.workDir, allDirs, false)
		return
	}
	t.pathValidator.SetAllowedDirs(allDirs)
}

func (t *MoveTool) Name() string {
	return "move"
}

func (t *MoveTool) Description() string {
	return "Moves or renames a file or directory."
}

func (t *MoveTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{
		Name:        t.Name(),
		Description: t.Description(),
		Parameters: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"source": {
					Type:        genai.TypeString,
					Description: "The path to the source file or directory",
				},
				"destination": {
					Type:        genai.TypeString,
					Description: "The path to the destination",
				},
			},
			Required: []string{"source", "destination"},
		},
	}
}

func (t *MoveTool) Validate(args map[string]any) error {
	source, ok := GetString(args, "source")
	if !ok || source == "" {
		return NewValidationError("source", "is required")
	}

	dest, ok := GetString(args, "destination")
	if !ok || dest == "" {
		return NewValidationError("destination", "is required")
	}

	return nil
}

func (t *MoveTool) Execute(ctx context.Context, args map[string]any) (ToolResult, error) {
	source, _ := GetString(args, "source")
	dest, _ := GetString(args, "destination")

	// Validate paths
	if t.pathValidator == nil {
		return NewErrorResult("security error: path validator not initialized"), nil
	}

	validSource, err := t.pathValidator.Validate(source)
	if err != nil {
		return NewErrorResult(fmt.Sprintf("source path validation failed: %s", err)), nil
	}
	source = validSource

	validDest, err := t.pathValidator.Validate(dest)
	if err != nil {
		return NewErrorResult(fmt.Sprintf("destination path validation failed: %s", err)), nil
	}
	dest = validDest

	// Moving .git out of the way makes its config an ordinary, writable file.
	for _, path := range []string{source, dest} {
		if err := security.IsBlockedWritePath(path); err != nil {
			return NewErrorResult(err.Error()), nil
		}
	}

	// Check source exists
	srcInfo, err := os.Stat(source)
	if err != nil {
		if os.IsNotExist(err) {
			return NewErrorResult(fmt.Sprintf("source not found: %s", source)), nil
		}
		return NewErrorResult(fmt.Sprintf("error accessing source: %s", err)), nil
	}

	// Check if source and destination are the same
	if source == dest {
		return NewErrorResult("source and destination are the same"), nil
	}

	// Check if destination exists
	if _, err := os.Stat(dest); err == nil {
		return NewErrorResult(fmt.Sprintf("destination already exists: %s", dest)), nil
	}

	// Create destination directory if needed
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return NewErrorResult(fmt.Sprintf("failed to create destination directory: %s", err)), nil
	}

	// Perform the move
	if err := os.Rename(source, dest); err != nil {
		return NewErrorResult(fmt.Sprintf("move failed: %s", err)), nil
	}

	// Record for undo. Move is rename-only — undo just renames back, so we only
	// need the original source path. The undo manager has Tool=="move"-aware
	// dispatch in revertChange/applyChange (manager.go).
	if t.undoManager != nil {
		change := &undo.FileChange{
			FilePath:   dest,
			Tool:       "move",
			OldContent: []byte(source),
			WasNew:     false,
		}
		t.undoManager.Record(*change)
	}

	if srcInfo.IsDir() {
		return NewSuccessResultWithData(
			fmt.Sprintf("Moved directory %s to %s", source, dest),
			map[string]any{
				"changed":           true,
				"workspace_changed": true,
				"written_paths":     []string{source, dest},
			},
		), nil
	}
	return NewSuccessResultWithData(
		fmt.Sprintf("Moved %s to %s", source, dest),
		map[string]any{"changed": true, "written_paths": []string{source, dest}},
	), nil
}
