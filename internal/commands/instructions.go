package commands

import (
	"context"
	"fmt"
	"strings"

	appcontext "gokin/internal/context"
)

// InstructionsCommand displays the loaded project instructions.
type InstructionsCommand struct{}

// Name returns the command name.
func (c *InstructionsCommand) Name() string {
	return "instructions"
}

// Description returns the command description.
func (c *InstructionsCommand) Description() string {
	return "Show loaded project instructions (GOKIN.md/CLAUDE.md)"
}

// Usage returns the command usage.
func (c *InstructionsCommand) Usage() string {
	return "/instructions [--source]"
}

// GetMetadata returns command metadata for the palette.
func (c *InstructionsCommand) GetMetadata() CommandMetadata {
	return CommandMetadata{
		Category: CategorySession,
		Icon:     "note",
		Priority: 10,
		HasArgs:  true,
		ArgHint:  "[--source]",
	}
}

// Execute displays the project instructions.
func (c *InstructionsCommand) Execute(ctx context.Context, args []string, app AppInterface) (string, error) {
	showSource := false

	// Parse args
	for _, arg := range args {
		if arg == "--source" || arg == "-s" {
			showSource = true
		}
	}

	var projectMemory *appcontext.ProjectMemory
	if runtime, ok := app.(interface {
		ProjectInstructionMemory() *appcontext.ProjectMemory
	}); ok {
		projectMemory = runtime.ProjectInstructionMemory()
	} else {
		projectMemory = appcontext.NewProjectMemory(app.GetWorkDir())
		if err := projectMemory.Load(); err != nil {
			return "", fmt.Errorf("failed to load project instructions: %w", err)
		}
	}

	var output strings.Builder

	if projectMemory == nil || !projectMemory.HasInstructions() {
		output.WriteString("# No Project Instructions Found\n\n")
		output.WriteString("Searched for:\n")
		for _, filename := range appcontext.InstructionFileNames() {
			fmt.Fprintf(&output, "  - %s\n", filename)
		}
		output.WriteString("\n")
		output.WriteString("Create one of these files to provide project-specific context.")
		return output.String(), nil
	}

	// Show source info if requested
	if showSource {
		source := projectMemory.GetSourcePath()
		fmt.Fprintf(&output, "# Source: %s\n\n", source)
	}

	output.WriteString("# Project Instructions\n\n")
	output.WriteString(projectMemory.GetInstructions())
	output.WriteString("\n")

	return output.String(), nil
}
