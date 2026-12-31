package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gokin/internal/commands"
	"gokin/internal/hooks"
	"gokin/internal/mcp"
	"gokin/internal/pluginpolicy"
	"gokin/internal/security"
	"gokin/internal/tools"
)

type sdkRegisteredRepository struct {
	directory                     string
	instructions, skills, plugins bool
}

type sdkRootDirectory struct {
	path, canonical string
}

func (a *App) ensureSDKRootBaseline() {
	a.sdkRootBaselineOnce.Do(func() {
		a.mu.Lock()
		directories := []string{a.workDir}
		if a.config != nil {
			directories = append(directories, a.config.Tools.AllowedDirs...)
		}
		a.mu.Unlock()
		for _, directory := range directories {
			absolute, err := filepath.Abs(expandHomePath(directory))
			if err != nil {
				continue
			}
			if resolved, err := resolveGrantTarget(directory); err == nil {
				a.sdkRootBaseline = append(a.sdkRootBaseline, sdkRootDirectory{path: absolute, canonical: resolved})
			}
		}
	})
}

// HandleSDKControl is shared by the CLI connection and embedded SDK hosts.
// Controls operate on the live conversation; request correlation and interrupt
// ownership belong to the connection, not to an individual model request.
func (a *App) HandleSDKControl(ctx context.Context, data json.RawMessage) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) > 16<<20 {
		return nil, fmt.Errorf("control request exceeds 16 MiB")
	}
	if err := pluginpolicy.ValidateJSON(data); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("control request must be an object")
	}
	var subtype string
	if err := json.Unmarshal(fields["subtype"], &subtype); err != nil {
		return nil, fmt.Errorf("control request requires subtype")
	}
	switch subtype {
	case "stop_task":
		return stopSDKBackgroundTask(ctx, fields["task_id"])
	case "background_tasks":
		return backgroundSDKTasks(ctx, fields["tool_use_id"])
	case "get_task_output":
		return a.getSDKTaskOutput(ctx, fields["task_id"])
	case "file_suggestions":
		return a.suggestSDKFiles(ctx, fields["query"])
	case "read_file":
		return a.readSDKFile(ctx, data)
	case "get_context_usage":
		return a.sdkContextUsage(ctx, fields["detail"])
	case "get_usage":
		return a.sdkGetUsage()
	case "get_hooks_listing":
		a.mu.Lock()
		manager, bare, registry := a.hooksManager, a.config != nil && a.config.Bare, a.registry
		a.mu.Unlock()
		var skillHooks []*hooks.Hook
		if registry != nil {
			skillHooks = tools.SkillHooks(registry)
		}
		return manager.SDKListing(bare, skillHooks), nil
	case "get_settings":
		return a.sdkGetSettings(ctx)
	case "list_permission_rules":
		return a.listSDKPermissionRules(ctx)
	case "update_settings":
		return a.sdkUpdateSettings(ctx, fields["source"], fields["settings"])
	case "reload_output_styles":
		return a.reloadOutputStyles(ctx)
	case "set_permission_mode":
		return a.setSDKPermissionMode(ctx, fields["mode"])
	case "set_model":
		return a.setSDKModel(ctx, fields["model"])
	case "apply_flag_settings":
		return a.applySDKFlagSettings(ctx, fields["settings"])
	case "set_max_thinking_tokens":
		return a.setSDKThinkingBudget(ctx, fields["max_thinking_tokens"], fields["thinking_display"])
	case "rename_session":
		return a.renameSDKSession(ctx, data)
	case "initialize":
		a.sdkAgentInitMu.Lock()
		defer a.sdkAgentInitMu.Unlock()
		var progressSummaries *bool
		if raw, present := fields["agentProgressSummaries"]; present {
			if err := json.Unmarshal(raw, &progressSummaries); err != nil || progressSummaries == nil {
				return nil, fmt.Errorf("agentProgressSummaries must be a boolean")
			}
		}
		agentDefinitions, err := a.prepareSDKAgents(ctx, fields["agents"])
		if err != nil {
			return nil, err
		}
		var title string
		if raw := fields["title"]; len(raw) > 0 {
			var err error
			title, err = decodeSDKSessionTitle(raw)
			if err != nil {
				return nil, err
			}
		}

		registration, err := prepareSDKMCP(ctx, fields)
		if err != nil {
			return nil, err
		}
		mcpApplied, err := registration.prepareExternal(ctx, a.workDir, fields["mcpServers"])
		if err != nil {
			return nil, err
		}
		if err := hooks.RegisterSDKHooks(ctx, a.hooksManager, fields["hooks"]); err != nil {
			return nil, err
		}
		failures, err := a.registerSDKMCP(ctx, registration)
		if err != nil {
			return nil, err
		}
		if title != "" {
			if err := a.setSDKSessionTitle(ctx, title, "", true); err != nil {
				return nil, err
			}
		}
		if err := a.publishSDKAgents(ctx, agentDefinitions); err != nil {
			return nil, err
		}
		if err := a.configureSDKMainAgentPrompt(fields["systemPrompt"], fields["appendSystemPrompt"]); err != nil {
			return nil, err
		}
		if err := a.ActivateMainAgent(ctx); err != nil {
			return nil, err
		}
		if progressSummaries != nil {
			setSDKAgentProgressSummaries(ctx, *progressSummaries)
		}
		if registration.recordLaunch != nil {
			registration.recordLaunch()
		}
		result := a.sdkInitialization()
		if mcp.IsLocalSDKMCPControl(ctx) {
			result["capabilities"] = sdkMCPCallCapabilities()
		}
		if _, present := fields["mcpServers"]; present {
			result["mcp_servers_applied"] = mcpApplied
		}
		if registration.manifests != nil {
			result["sdk_mcp_manifests_parked"] = registration.manifests
		}
		if len(failures) > 0 {
			result["mcp_errors"] = failures
		}
		result["hook_on_failure_supported"] = true
		if _, present := fields["hooks"]; present {
			result["hooks_applied"] = true
		}
		if _, present := fields["plugins"]; present {
			result["plugins_applied"] = false
		}
		return result, nil
	case "mcp_message":
		return mcp.DeliverSDKMessage(ctx, data)
	case "mcp_status":
		return map[string]any{"mcpServers": a.sdkMCPStatus(ctx)}, nil
	case "mcp_call":
		return a.callSDKMCPTool(ctx, data)
	case "mcp_read_resource":
		var request struct {
			Server string `json:"serverName"`
			URI    string `json:"uri"`
		}
		if err := json.Unmarshal(data, &request); err != nil {
			return nil, fmt.Errorf("invalid mcp_read_resource request")
		}
		manager := a.GetMCPManager()
		if manager == nil {
			return nil, fmt.Errorf("no MCP servers are configured")
		}
		contents, err := manager.ReadSDKResource(ctx, request.Server, request.URI)
		if err != nil {
			return nil, err
		}
		return map[string]any{"contents": contents}, nil
	case "mcp_reconnect", "mcp_toggle":
		return a.changeSDKMCPConnection(ctx, data, subtype == "mcp_toggle")
	case "mcp_set_servers":
		registration, err := prepareSDKMCPSet(ctx, a.workDir, fields["servers"])
		if err != nil {
			return nil, err
		}
		failures, err := a.registerSDKMCP(ctx, registration)
		if err != nil {
			return nil, err
		}
		if failures == nil {
			failures = map[string]string{}
		}
		return map[string]any{"added": registration.added, "removed": registration.removed, "errors": failures}, nil
	case "get_binary_version":
		a.mu.Lock()
		runtimeVersion := a.config.Version
		a.mu.Unlock()
		return map[string]any{"version": runtimeVersion}, nil
	case "register_repo_root":
		var request struct {
			Subtype      string `json:"subtype"`
			Directory    string `json:"directory"`
			Instructions bool   `json:"reload_claude_md"`
			Plugins      bool   `json:"reload_plugins"`
			Skills       bool   `json:"reload_skills"`
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			return nil, err
		}
		return a.registerSDKRepository(ctx, request.Directory, request.Instructions, request.Skills, request.Plugins)
	case "reload_skills":
		if skill := a.sdkSkillTool(); skill != nil {
			skill.ReloadCatalog()
		}
		return map[string]any{"skills": a.sdkSkillCommands()}, nil
	case "reload_plugins":
		return a.reloadSDKPlugins(ctx, data)
	default:
		return nil, fmt.Errorf("unsupported control request subtype: %s", subtype)
	}
}

func (a *App) sdkSkillTool() *tools.SkillTool {
	if a.registry != nil {
		if registered, ok := a.registry.Get("skill"); ok {
			skill, _ := registered.(*tools.SkillTool)
			return skill
		}
	}
	return nil
}

func (a *App) sdkSkillCommands() []map[string]any {
	result := []map[string]any{}
	if skill := a.sdkSkillTool(); skill != nil {
		for _, entry := range skill.UserSkillSnapshot() {
			result = append(result, map[string]any{"name": entry.Name, "description": entry.Description, "argumentHint": entry.ArgumentHint})
		}
	}
	return result
}

func (a *App) sdkInitialization() map[string]any {
	cmds := a.sdkSkillCommands()
	if a.commandHandler != nil {
		for _, command := range a.commandHandler.ListCommands() {
			hint := ""
			if metadata, ok := command.(interface {
				GetMetadata() commands.CommandMetadata
			}); ok {
				hint = metadata.GetMetadata().ArgHint
			}
			cmds = append(cmds, map[string]any{"name": command.Name(), "description": command.Description(), "argumentHint": hint})
		}
	}
	sort.Slice(cmds, func(i, j int) bool { return cmds[i]["name"].(string) < cmds[j]["name"].(string) })
	models := []map[string]any{}
	agents := []map[string]any{}
	if a.agentTypeRegistry != nil {
		for _, definition := range a.agentTypeRegistry.SnapshotAgentTypes() {
			agents = append(agents, map[string]any{"name": definition.Name, "description": definition.Description, "model": definition.Model})
		}
	}
	if main := a.GetMainClient(); main != nil {
		models = append(models, map[string]any{"value": main.GetModel(), "displayName": main.GetModel(), "description": "Active model"})
	}
	style, available := a.outputStyleMetadata()
	return map[string]any{"commands": cmds, "agents": agents, "models": models, "account": map[string]any{}, "output_style": style, "available_output_styles": available}
}

func (a *App) registerSDKRepository(ctx context.Context, directory string, instructions, skillReload, pluginReload bool) (map[string]any, error) {
	if strings.TrimSpace(directory) == "" {
		return nil, fmt.Errorf("directory is required")
	}
	a.ensureSDKRootBaseline()
	if a.session == nil || a.hooksManager == nil {
		return nil, fmt.Errorf("repository registration requires an active session")
	}
	if !filepath.IsAbs(directory) {
		directory = filepath.Join(a.workDir, directory)
	}
	resolved, err := resolveGrantTarget(directory)
	if err != nil {
		return nil, err
	}
	if err := security.IsGrantableDir(resolved); err != nil {
		return nil, err
	}
	if err := a.lockSDKSessionLease(ctx); err != nil {
		return nil, err
	}
	defer a.sessionLeaseMu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	owner := a.ensureSessionStartHooksLocked()
	if !a.fileHookOwnerCurrentLocked(owner) {
		return nil, fmt.Errorf("repository registration belongs to a replaced conversation")
	}
	if lineage, ok := conversationLineageFromContext(ctx); ok && (lineage.sessionID != owner.id || lineage.epoch != a.recoveryEpoch.Load()) {
		return nil, fmt.Errorf("repository registration belongs to a stale turn")
	}
	allowed := false
	for _, directory := range a.sdkRootBaseline {
		parent := directory.canonical
		if sameShellDirectory(parent, resolved) {
			return nil, fmt.Errorf("already a registered working directory: %s", resolved)
		}
		within, err := security.IsPathWithinAny(resolved, []string{parent})
		allowed = allowed || err == nil && within
	}
	if !allowed {
		return nil, fmt.Errorf("directory must be a strict subdirectory of cwd or a launch-time --add-dir root")
	}
	for _, registered := range owner.sdkRepositories {
		if sameShellDirectory(registered.directory, resolved) {
			return nil, fmt.Errorf("already a registered working directory: %s", resolved)
		}
	}
	if len(owner.sdkRepositories) >= 128 {
		return nil, fmt.Errorf("at most 128 repositories may be registered")
	}
	a.mu.Lock()
	bare := a.config.Bare
	a.mu.Unlock()
	if bare && (instructions || skillReload || pluginReload) {
		return nil, fmt.Errorf("repository discovery is unavailable in bare mode")
	}
	if instructions && a.promptBuilder == nil {
		return nil, fmt.Errorf("project instruction loader is unavailable")
	}
	if skillReload && a.sdkSkillTool() == nil {
		return nil, fmt.Errorf("skill loader is unavailable")
	}
	// Build the discovery lists before publishing the new root. Each component
	// keeps its ordinary containment, source trust and managed-policy checks.
	repositories := append(append([]sdkRegisteredRepository(nil), owner.sdkRepositories...), sdkRegisteredRepository{resolved, instructions, skillReload, pluginReload})
	var instructionRoots, skillRoots, pluginRoots []string
	for _, registered := range repositories {
		if registered.instructions {
			instructionRoots = append(instructionRoots, registered.directory)
		}
		if registered.skills {
			skillRoots = append(skillRoots, registered.directory)
		}
		if registered.plugins {
			pluginRoots = append(pluginRoots, registered.directory)
		}
	}
	if pluginReload {
		preview, err := a.hooksManager.PreviewClaudePluginInstalls()
		if err != nil {
			return nil, err
		}
		preview.ConfigureClaudeRepositoryDirs(pluginRoots)
		if err := preview.RefreshClaudeSettings(); err != nil {
			return nil, err
		}
	}
	a.directoryGrantMu.Lock()
	_, grantErr := a.grantAllowedDirLocked(resolved, false)
	a.directoryGrantMu.Unlock()
	if grantErr != nil {
		return nil, grantErr
	}
	owner.sdkRepositories = repositories
	warnings := []string{}
	if instructions || skillReload || pluginReload {
		a.sdkRootsApplied = true
	}
	if instructions && a.promptBuilder != nil {
		if err := a.promptBuilder.SetAdditionalInstructionRoots(instructionRoots); err != nil {
			warnings = append(warnings, err.Error())
		}
		a.refreshSystemInstruction()
	}
	if skillReload {
		if skill := a.sdkSkillTool(); skill != nil {
			warnings = append(warnings, skill.SetAdditionalProjectRoots(skillRoots)...)
		}
	}
	if pluginReload {
		a.hooksManager.ConfigureClaudeRepositoryDirs(pluginRoots)
		if _, err := a.reloadClaudePluginsLocked(ctx, true, false); err != nil {
			warnings = append(warnings, err.Error())
		}
	}
	a.startDirectoryAddedLocked(owner, resolved, "register_repo_root")
	return map[string]any{"directory": resolved, "warnings": warnings}, nil
}

func (a *App) lockSDKSessionLease(ctx context.Context) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if a.sessionLeaseMu.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (a *App) resetSDKRepositoryComponentsLocked() {
	if !a.sdkRootsApplied {
		return
	}
	a.sdkRootsApplied = false
	if a.hooksManager != nil {
		a.hooksManager.ConfigureClaudeRepositoryDirs(nil)
	}
	if skill := a.sdkSkillTool(); skill != nil {
		skill.SetAdditionalProjectRoots(nil)
	}
	if a.promptBuilder != nil {
		_ = a.promptBuilder.SetAdditionalInstructionRoots(nil)
		a.refreshSystemInstruction()
	}
}

// SDKToolNames reports the effective capability ceiling rather than every
// registered implementation, so SDK metadata cannot advertise hidden tools.
func (a *App) SDKToolNames() []string {
	if names, bounded := a.toolCapabilitySnapshot(); bounded {
		return append([]string{}, names...)
	}
	if a.registry == nil {
		return []string{}
	}
	return a.registry.Names()
}
