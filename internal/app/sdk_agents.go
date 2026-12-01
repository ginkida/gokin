package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"gokin/internal/agent"
	"gokin/internal/hooks"
)

type sdkAgentLaunchKey struct{}

// ContextWithSDKAgentLaunch authorizes accepting launch definitions before any
// prompts have been admitted by the SDK transport.
func ContextWithSDKAgentLaunch(ctx context.Context) context.Context {
	return context.WithValue(ctx, sdkAgentLaunchKey{}, true)
}

// Called under sdkAgentInitMu, before any other initialize side effects.
func (a *App) prepareSDKAgents(ctx context.Context, data json.RawMessage) (agent.ClaudeSessionAgents, error) {
	// Older control clients sent an empty array for an absent agent catalog.
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '[' {
		var entries []json.RawMessage
		if json.Unmarshal(trimmed, &entries) == nil && len(entries) == 0 {
			return agent.ClaudeSessionAgents{}, nil
		}
	}
	definitions, err := agent.DecodeClaudeSessionAgents(data)
	if err != nil {
		return definitions, fmt.Errorf("initialize.agents: %w", err)
	}
	if definitions.Empty() {
		return definitions, nil
	}
	if a.sdkAgentInitDone {
		if definitions.Equal(a.sdkLaunchAgents) {
			return agent.ClaudeSessionAgents{}, nil
		}
		return agent.ClaudeSessionAgents{}, fmt.Errorf("initialize.agents already fixed for this session")
	}
	if launch, _ := ctx.Value(sdkAgentLaunchKey{}).(bool); !launch {
		return agent.ClaudeSessionAgents{}, fmt.Errorf("initialize.agents requires SDK startup before the first prompt")
	}
	if a.agentTypeRegistry == nil {
		return agent.ClaudeSessionAgents{}, fmt.Errorf("initialize.agents is unavailable in minimal bare mode")
	}
	if err := agent.CheckClaudeAgentSideloads(hooks.ClaudeManagedSettingsDir()); err != nil {
		return agent.ClaudeSessionAgents{}, fmt.Errorf("initialize.agents: %w", err)
	}
	return definitions, nil
}

func (a *App) publishSDKAgents(ctx context.Context, definitions agent.ClaudeSessionAgents) error {
	if !definitions.Empty() {
		if err := agent.CheckClaudeAgentSideloads(hooks.ClaudeManagedSettingsDir()); err != nil {
			return fmt.Errorf("initialize.agents: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		a.agentTypeRegistry.SetClaudeSessionAgents(definitions, true)
		a.sdkLaunchAgents = definitions
	}
	a.sdkAgentInitDone = true
	return nil
}

// The host may replace or append to the selected main agent's system prompt.
// SDK 0.3.328 serializes an explicit replacement as a string array.
func (a *App) configureSDKMainAgentPrompt(raw, rawAppend json.RawMessage) error {
	a.mainAgentMu.Lock()
	defer a.mainAgentMu.Unlock()
	if a.mainAgent.Name == "" || a.mainAgent.active || a.mainAgent.fallback {
		return nil
	}
	a.runSystemPromptMu.RLock()
	appended, replacement := a.runSystemPromptAppend, a.runSystemPromptReplacement
	replace := a.runSystemPromptReplace
	a.runSystemPromptMu.RUnlock()
	if len(raw) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		var segments []string
		if json.Unmarshal(raw, &segments) != nil {
			var text string
			if json.Unmarshal(raw, &text) != nil {
				return fmt.Errorf("main-agent initialize.systemPrompt requires a string or string array")
			}
			segments = []string{text}
		}
		// The process SDK encodes an omitted systemPrompt as [""].
		if text := strings.Join(segments, "\n"); strings.TrimSpace(text) != "" {
			replace, replacement = true, text
		}
	}
	if len(rawAppend) > 0 && json.Unmarshal(rawAppend, &appended) != nil {
		return fmt.Errorf("main-agent initialize.appendSystemPrompt requires a string")
	}
	if replace {
		return a.ConfigureRunSystemPrompt(&replacement, appended)
	}
	return a.ConfigureRunSystemPrompt(nil, appended)
}
