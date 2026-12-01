package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"

	"gokin/internal/claudesources"
)

var builtInOutputStyleNames = []string{"default", "Proactive", "Concise", "Explanatory", "Learning"}

var builtInOutputStylePrompts = map[string]string{
	"Proactive":   "Anticipate the next steps needed to accomplish the user's request and take them when they are within scope.",
	"Concise":     "Keep responses brief. Include the facts and decisions the user needs to act.",
	"Explanatory": "Explain the important implementation decisions and tradeoffs in terms of the user's project.",
	"Learning":    "Help the user understand the code as you work. Explain the key steps and point out concrete opportunities to practice.",
}

type outputStyleCatalog struct {
	names  []string
	byName map[string]claudesources.OutputStyle
	forced *claudesources.OutputStyle
}

func (a *App) outputStyleMetadata() (string, []string) {
	a.runSystemPromptMu.RLock()
	defer a.runSystemPromptMu.RUnlock()
	style := a.runOutputStyle
	if style == "" {
		style = "default"
	}
	return style, append(slices.Clone(builtInOutputStyleNames), a.outputStyles.names...)
}

// Caller holds runSystemPromptMu.
func (a *App) outputStylePrompt() (string, bool) {
	if style := a.outputStyles.forced; style != nil {
		return style.Prompt, !style.KeepCodingInstructions
	}
	if style, exists := a.outputStyles.byName[a.runOutputStyle]; exists {
		return style.Prompt, !style.KeepCodingInstructions
	}
	return builtInOutputStylePrompts[a.runOutputStyle], false
}

func (a *App) initializeOutputStyles(ctx context.Context) {
	catalog := a.loadOutputStyles(ctx)
	manager := a.hooksManager
	ordinary, policy, _ := manager.SDKFileSettings()
	var style string
	for _, layer := range ordinary {
		_ = json.Unmarshal(layer.Settings["outputStyle"], &style)
	}
	_ = json.Unmarshal(policy["outputStyle"], &style)
	a.runSystemPromptMu.Lock()
	a.outputStyles, a.runOutputStyle = catalog, style
	a.runSystemPromptMu.Unlock()
}

func (a *App) reloadOutputStyles(ctx context.Context) (map[string]any, error) {
	a.sdkSettingsUpdateMu.Lock()
	defer a.sdkSettingsUpdateMu.Unlock()
	catalog := a.loadOutputStyles(ctx)
	a.runSystemPromptMu.Lock()
	if err := ctx.Err(); err != nil {
		a.runSystemPromptMu.Unlock()
		return nil, err
	}
	a.outputStyles = catalog
	a.runSystemPromptMu.Unlock()
	_, names := a.outputStyleMetadata()
	return map[string]any{"available_output_styles": names}, nil
}

func (a *App) loadOutputStyles(ctx context.Context) outputStyleCatalog {
	a.mu.Lock()
	manager, workDir := a.hooksManager, a.workDir
	bare := a.config == nil || a.config.Bare
	a.mu.Unlock()
	var catalog outputStyleCatalog
	if bare || manager == nil {
		return catalog
	}
	catalog.byName = make(map[string]claudesources.OutputStyle)
	add := func(style claudesources.OutputStyle) {
		if slices.Contains(builtInOutputStyleNames, style.Name) {
			return
		}
		if _, exists := catalog.byName[style.Name]; !exists {
			catalog.names = append(catalog.names, style.Name)
		}
		catalog.byName[style.Name] = style
	}
	load := func(base string) {
		if base == "" {
			return
		}
		for _, style := range claudesources.LoadOutputStyles(ctx, filepath.Join(base, "output-styles")) {
			add(style)
		}
	}
	plugins, _ := manager.ClaudePlugins()
	for _, plugin := range plugins {
		if ctx.Err() != nil {
			return catalog
		}
		for _, style := range claudesources.LoadOutputStyles(ctx, filepath.Join(plugin.Root(), "output-styles")) {
			prompt, err := plugin.ExpandContent(style.Prompt)
			if err == nil {
				style.Name, style.Prompt = plugin.Name+":"+style.Name, prompt
				add(style)
				if style.ForceForPlugin && catalog.forced == nil {
					catalog.forced = &style
				}
			}
		}
	}
	userDir, managedDir := manager.ClaudeSettingsDirectories()
	sources := manager.ClaudeSettingSources()
	if userDir != "" && sources.Includes(claudesources.User) {
		if canonical, err := filepath.EvalSymlinks(userDir); err == nil {
			load(canonical)
		}
	}
	if sources.Includes(claudesources.Project) && manager.ClaudeWorkspaceTrusted() {
		for _, root := range slices.Backward(claudesources.RepositoryRoots(workDir)) {
			load(filepath.Join(root, ".claude"))
		}
	}
	if managedDir != "" {
		load(filepath.Join(managedDir, ".claude"))
	}
	return catalog
}
