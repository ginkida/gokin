package app

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"gokin/internal/chat"
	"gokin/internal/client"
	"gokin/internal/tools"
)

// MainAgentOptions describes how launch flags and saved session state select a profile.
type MainAgentOptions struct {
	Name           string
	ExplicitModel  bool
	ExplicitEffort bool
	Resumed        bool
	FromSession    bool
	FromSettings   bool
}

type mainAgentLaunch struct {
	MainAgentOptions
	active        bool
	fallback      bool
	initialPrompt string
	warning       string
}

// ConfigureMainAgentSelection records a launch choice. An SDK launch can
// resolve it after publishing the initial host-provided definitions.
func (a *App) ConfigureMainAgentSelection(options MainAgentOptions) {
	a.mainAgentMu.Lock()
	defer a.mainAgentMu.Unlock()
	options.Name = strings.TrimSpace(options.Name)
	a.mainAgent = mainAgentLaunch{MainAgentOptions: options}
}

// ActivateMainAgent installs the launch profile before any foreground work.
func (a *App) ActivateMainAgent(ctx context.Context) error {
	a.mainAgentMu.Lock()
	defer a.mainAgentMu.Unlock()
	selection := &a.mainAgent
	if selection.active || selection.fallback {
		return nil
	}
	var savedSubagents []string
	if a.session != nil {
		if policy := a.session.RunPolicy(); policy != nil {
			savedSubagents = policy.SubagentCeiling
		}
	}
	if selection.Name == "" {
		if savedSubagents != nil {
			a.setMainAgentSubagentCeiling(savedSubagents)
			a.clientSnapshot().SetTools(a.toolsForCurrentMode())
		}
		return nil
	}
	if a.agentTypeRegistry == nil {
		return fmt.Errorf("--agent is unavailable in minimal bare mode")
	}
	definition, found := a.agentTypeRegistry.MainSessionDefinition(selection.Name)
	if !found {
		switch {
		case selection.FromSession:
			selection.warning = fmt.Sprintf("Saved main agent %q is unavailable. Using the default prompt and model with the saved tool limits.", selection.Name)
		case selection.FromSettings:
			selection.warning = fmt.Sprintf("Configured main agent %q is unavailable. Using the default prompt and model.", selection.Name)
		default:
			return fmt.Errorf("main agent %q is unavailable", selection.Name)
		}
		selection.fallback = true
		if savedSubagents != nil {
			a.setMainAgentSubagentCeiling(savedSubagents)
			a.clientSnapshot().SetTools(a.toolsForCurrentMode())
		}
		return nil
	}
	if selection.FromSettings && (definition.Source == "project" || definition.Source == "claude:project") &&
		(a.hooksManager == nil || !a.hooksManager.ClaudeWorkspaceTrusted()) {
		return fmt.Errorf("configured main agent %q comes from an untrusted project; select it explicitly with --agent", selection.Name)
	}
	if strings.ContainsRune(definition.SystemPrompt, 0) {
		return fmt.Errorf("main agent %q system prompt contains a NUL byte", selection.Name)
	}
	ceiling, err := definition.MainSessionToolCeiling(a.registry)
	if err != nil {
		return fmt.Errorf("main agent %q: %w", selection.Name, err)
	}
	if err := a.applyMainAgentModel(ctx, selection, definition.Model, definition.Effort); err != nil {
		return fmt.Errorf("main agent %q: %w", selection.Name, err)
	}
	subagents := definition.AllowedAgentTypes
	if savedSubagents != nil {
		if subagents == nil {
			subagents = savedSubagents
		} else {
			subagents = slices.DeleteFunc(slices.Clone(subagents), func(name string) bool {
				return !slices.Contains(savedSubagents, name)
			})
		}
	}
	a.setMainAgentSubagentCeiling(subagents)
	a.mu.Lock()
	a.mainAgentTools = ceiling
	a.mu.Unlock()
	a.runSystemPromptMu.Lock()
	a.mainAgentPrompt = definition.SystemPrompt
	a.runSystemPromptMu.Unlock()
	target := a.clientSnapshot()
	target.SetTools(a.toolsForCurrentMode())
	a.applySystemInstruction(target, a.buildDefaultSystemInstruction(), false)

	// Persist only the profile name and effective capability floor. Prompt
	// text and any launch-only catalog must be supplied again on a new process.
	if a.session != nil {
		policy := a.session.RunPolicy()
		if policy == nil {
			policy = &chat.SessionRunPolicy{PermissionMode: "default"}
		}
		policy.MainAgent = selection.Name
		policy.SubagentCeiling = subagents
		if effective, restricted := a.toolCapabilitySnapshot(); restricted {
			policy.ToolCeiling = effective
		}
		a.session.SetRunPolicy(policy)
		if a.sessionManager != nil && a.sessionManager.PersistenceEnabled() {
			if err := a.PersistRunPolicy(); err != nil {
				return fmt.Errorf("persist main agent selection: %w", err)
			}
		}
	}
	if !selection.Resumed {
		selection.initialPrompt = definition.InitialPrompt
	}
	selection.active = true
	return nil
}

func (a *App) setMainAgentSubagentCeiling(names []string) {
	if tool, found := a.registry.Get("task"); found {
		if task, ok := tool.(*tools.TaskTool); ok {
			task.SetAgentTypeCeiling(names)
		}
	}
}

func (a *App) applyMainAgentModel(ctx context.Context, selection *mainAgentLaunch, model, effort string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.initSDKModelLocked(); err != nil {
		return err
	}
	if selection.ExplicitModel {
		model = ""
	}
	if selection.ExplicitEffort {
		effort = ""
	}
	target, nativeEffort := a.client.GetModel(), ""
	if model != "" || effort != "" {
		var err error
		target, nativeEffort, err = client.ResolveSkillModelSettings(a.client, model, effort)
		if err != nil {
			return err
		}
	}
	if target != a.client.GetModel() || nativeEffort != "" {
		if err := a.installTurnModelLocked(ctx, target, nativeEffort); err != nil {
			return err
		}
	}
	a.mainAgentEffort = nativeEffort
	a.sdkDefaultModel, a.sdkRequestedModel, a.sdkTurnModel = target, target, target
	return nil
}

func (a *App) activeMainAgentName() string {
	a.mainAgentMu.Lock()
	defer a.mainAgentMu.Unlock()
	if a.mainAgent.active {
		return a.mainAgent.Name
	}
	return ""
}

func (a *App) takeMainAgentInitialPrompt() string {
	a.mainAgentMu.Lock()
	defer a.mainAgentMu.Unlock()
	prompt := a.mainAgent.initialPrompt
	a.mainAgent.initialPrompt = ""
	return prompt
}

func (a *App) takeMainAgentWarning() string {
	a.mainAgentMu.Lock()
	defer a.mainAgentMu.Unlock()
	warning := a.mainAgent.warning
	a.mainAgent.warning = ""
	return warning
}
