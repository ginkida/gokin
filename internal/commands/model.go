package commands

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"gokin/internal/client"
	"gokin/internal/config"
	"gokin/internal/format"
)

// ModelCommand switches the current model.
type ModelCommand struct{}

func (c *ModelCommand) Name() string        { return "model" }
func (c *ModelCommand) Description() string { return "Switch AI model" }
func (c *ModelCommand) Usage() string {
	return `/model                  - Browse models (Tab changes provider)
/model list [provider|all] - Browse model IDs without switching
/model glm-5.3-flash    - GLM-5.3 Flash (default, native images, 1M context)
/model glm-5.4          - GLM-5.4 (flagship, vision, 1M context)
/model glm-5.3          - GLM-5.3 (1M context, always-on reasoning)
/model glm-5.2          - GLM-5.2 (previous flagship)
/model glm-5.1          - GLM-5.1 (previous flagship)
/model glm-5            - GLM-5 (stable)
/model glm-4.7          - GLM-4.7 (thinking-enabled)
/model deepseek-v4-pro  - DeepSeek V4 Pro (Strong-tier, 1M context)
/model deepseek-flash   - DeepSeek Flash (1M context, vision)
/model k3.1-pro         - Kimi Code (Plus 256K, Pro 1M)
/model k3.1-pro-highspeed - Kimi Code Pro and above (about 2x quota)
/model k3.2-flash       - Kimi Code Flash (1M context)`
}
func (c *ModelCommand) GetMetadata() CommandMetadata {
	return CommandMetadata{
		Category:    CategorySession,
		Icon:        "model",
		Priority:    0,
		RequiresAPI: true,
		HasArgs:     true,
		ArgHint:     "name",
	}
}

// ModelSelectorMarker tells the app to open the interactive model selector
// (the Ctrl+K picker). Same result-prefix mechanism as SettingsMarker.
const ModelSelectorMarker = "__modelselect:"

func (c *ModelCommand) Execute(ctx context.Context, args []string, app AppInterface) (string, error) {
	cfg := app.GetConfig()
	if cfg == nil {
		return "Failed to get configuration.", nil
	}

	if len(args) == 0 {
		return ModelSelectorMarker, nil
	}
	activeProvider := cfg.ModelProvider()
	setter := app.GetModelSetter()
	currentModel := cfg.Model.Name
	if setter != nil {
		currentModel = setter.GetModel()
	}
	if strings.EqualFold(args[0], "list") {
		return listModels(ctx, cfg, currentModel, args[1:]), nil
	}
	if setter == nil {
		return "Model switching not available.", nil
	}
	providerModels := client.GetModelsForProvider(activeProvider)

	// Switch to specified model
	if len(args) != 1 {
		return "Use the exact model ID from /model list, for example /model k3.1-pro", nil
	}
	newModel := args[0]
	// Kimi also knows "haiku", but the configured small model comes first.
	smallFastAlias := strings.EqualFold(strings.TrimSpace(newModel), "haiku")
	if activeProvider == "kimi" && !smallFastAlias {
		newModel = config.KimiModelAlias(currentModel, newModel)
	}
	if smallFastAlias {
		resolved, err := config.SmallFastModel(activeProvider, currentModel)
		if err != nil {
			return "", err
		}
		newModel = resolved
	}

	matchedProvider := activeProvider
	matchedModel, ambiguous := matchModelInProvider(newModel, providerModels)
	detected := config.DetectKnownProviderFromModel(newModel)
	localTag := activeProvider == "ollama" && (strings.Contains(newModel, ":") || detected == "" || detected == "ollama")
	if smallFastAlias || localTag {
		if err := config.ValidateModelSelection(activeProvider, currentModel, newModel); err != nil {
			return "", err
		}
		matchedModel, ambiguous = newModel, false
	}
	if ambiguous {
		return fmt.Sprintf("Ambiguous model name '%s'. Please be more specific.", newModel), nil
	}
	if matchedModel == "" {
		var crossProviderAmbiguous bool
		matchedProvider, matchedModel, crossProviderAmbiguous = matchModelAcrossProviders(newModel, activeProvider)
		if crossProviderAmbiguous {
			return fmt.Sprintf("Ambiguous model name '%s'. Please be more specific.", newModel), nil
		}
	}

	if matchedModel == "" {
		return fmt.Sprintf("Unknown model: %s\n\n%s", newModel, c.formatProviderModels(providerModels)), nil
	}

	if matchedProvider == activeProvider && matchedModel == currentModel {
		return fmt.Sprintf("Already using %s", currentModel), nil
	}

	unverified := ""
	if localTag {
		tags, err := client.InstalledOllamaModels(ctx, cfg)
		switch {
		case ctx.Err() != nil:
			return "", ctx.Err()
		case err != nil:
			// The server may simply not be running yet, so keep the choice.
			unverified = "\nNot verified: couldn't list the models installed on Ollama. If a request fails, run ollama pull " + matchedModel
		case !slices.ContainsFunc(tags, func(tag string) bool {
			return strings.EqualFold(tag, matchedModel) || strings.EqualFold(tag, matchedModel+":latest")
		}):
			return fmt.Sprintf("%s is not installed on Ollama. Keeping %s.\n\nRun ollama pull %s first, or see /model list.", matchedModel, currentModel, matchedModel), nil
		}
	}

	if matchedProvider != activeProvider {
		p := config.GetProvider(matchedProvider)
		if p == nil {
			return fmt.Sprintf("Unknown provider for model: %s", matchedProvider), nil
		}
		if p.KeyOptional && p.HasOAuth && !cfg.API.HasOAuthToken(matchedProvider) {
			return fmt.Sprintf("%s requires OAuth login.\n\nUse: /oauth-login %s", p.DisplayName, matchedProvider), nil
		}
		if !p.KeyOptional && !cfg.API.HasProvider(matchedProvider) {
			return fmt.Sprintf("%s is not configured.\n\nUse: /login %s", p.DisplayName, matchedProvider), nil
		}
	}

	// Stage the full model/provider selection first. ApplyConfig constructs and
	// installs the replacement client only after the snapshot commits, so a
	// conflict or client-build failure cannot mutate the live session early.
	cfg.SelectProvider(config.GetProvider(matchedProvider))
	cfg.Model.SelectName(matchedModel)

	if preset, ok := config.ModelPresets[matchedProvider]; ok {
		cfg.Model.MaxOutputTokens = preset.MaxOutputTokens
	}

	providerSwitched := matchedProvider != activeProvider
	if providerSwitched {
		// Persist the conversation boundary before publishing a client for a
		// different provider. If the clear cannot be saved, keeping the old
		// provider/history pair is safe; applying first would leave the new
		// client paired with rolled-back, provider-incompatible history.
		if err := clearConversationChecked(app); err != nil {
			return "", fmt.Errorf("model/provider was not switched because the old conversation could not be cleared safely: %w", err)
		}
	}

	if err := app.ApplyConfig(cfg); err != nil {
		if providerSwitched {
			return fmt.Sprintf("Failed to switch provider after the session was cleared safely: %v", err), nil
		}
		return fmt.Sprintf("Failed to save: %v", err), nil
	}

	// Find model info for nice output
	modelName := matchedModel
	for _, m := range client.GetModelsForProvider(matchedProvider) {
		if m.ID == matchedModel {
			modelName = m.Name
			break
		}
	}

	if providerSwitched {
		return fmt.Sprintf("Switched to %s (%s) on %s — session cleared", modelName, matchedModel, matchedProvider), nil
	}
	return fmt.Sprintf("Switched to %s (%s)%s", modelName, matchedModel, unverified), nil
}

// listModels is read-only. Browsing providers must never require their keys
// or switch the session. Only an active Ollama endpoint can supply local tags.
func listModels(ctx context.Context, cfg *config.Config, current string, args []string) string {
	active := cfg.ModelProvider()
	provider := active
	if len(args) > 0 {
		provider = strings.ToLower(strings.TrimSpace(args[0]))
	}
	if len(args) > 1 || (provider != "all" && config.GetProvider(provider) == nil) {
		return "Usage: /model list [" + strings.Join(config.AllProviderNames(), "|") + "]"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Current: %s (%s)\n", current, active)
	if provider == "ollama" && active == "ollama" {
		tags, err := client.InstalledOllamaModels(ctx, cfg)
		switch {
		case err != nil:
			sb.WriteString("\nOllama unavailable. Check the server and retry /model list.\n")
		case len(tags) == 0:
			sb.WriteString("\nNo installed models. Run ollama pull <tag> first.\n")
		default:
			sb.WriteString("\nInstalled on Ollama:\n")
			for _, tag := range tags {
				marker := "  "
				if tag == current || tag == current+":latest" {
					marker = "> "
				}
				fmt.Fprintln(&sb, marker+tag)
			}
		}
		sb.WriteString("\nOpen /model to select a tag or refresh with r.")
		return sb.String()
	}

	for _, name := range config.ProviderNames() {
		if provider != "all" && name != provider {
			continue
		}
		fmt.Fprintln(&sb, config.GetProvider(name).DisplayName)
		if name == "ollama" {
			sb.WriteString("  List installed tags with gokin models ollama --installed.\n")
			continue
		}
		for _, m := range client.GetModelsForProvider(name) {
			selected := name == active && m.ID == current
			if provider == "all" && m.Legacy && !selected {
				continue
			}
			marker := "  "
			if selected {
				marker = "> "
			}
			row := format.ModelRow(m.ID, m.Description, 74)
			fmt.Fprintln(&sb, marker+strings.ReplaceAll(row, "\n", "\n  "))
		}
	}
	if provider == "all" {
		sb.WriteString("\n/model list <provider> includes older IDs.")
	} else {
		sb.WriteString("\nUse /model list all to compare providers.")
	}
	sb.WriteString("\nSelect with /model <id>. Changing providers clears this conversation.")
	return sb.String()
}

func matchModelInProvider(query string, models []client.ModelInfo) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(query))
	if normalized == "" {
		return "", false
	}

	for _, m := range models {
		if strings.ToLower(m.ID) == normalized ||
			strings.ToLower(extractShortName(m.ID)) == normalized {
			return m.ID, false
		}
	}

	var matched string
	for _, m := range models {
		modelID := strings.ToLower(m.ID)
		shortName := strings.ToLower(extractShortName(m.ID))
		if strings.Contains(modelID, normalized) || strings.Contains(shortName, normalized) {
			if matched != "" {
				return "", true
			}
			matched = m.ID
		}
	}
	return matched, false
}

func matchModelAcrossProviders(query, activeProvider string) (string, string, bool) {
	type match struct {
		provider string
		model    string
	}
	var matches []match

	for _, provider := range config.ProviderNames() {
		if provider == activeProvider {
			continue
		}
		if modelID, ambiguous := matchModelInProvider(query, client.GetModelsForProvider(provider)); ambiguous {
			return "", "", true
		} else if modelID != "" {
			matches = append(matches, match{provider: provider, model: modelID})
		}
	}

	if len(matches) == 0 {
		return "", "", false
	}
	if len(matches) > 1 {
		return "", "", true
	}
	return matches[0].provider, matches[0].model, false
}

func (c *ModelCommand) formatProviderModels(models []client.ModelInfo) string {
	var sb strings.Builder
	sb.WriteString("Available models:\n")
	for _, m := range models {
		shortName := extractShortName(m.ID)
		fmt.Fprintf(&sb, "  %-8s %s\n", shortName, m.Description)
	}
	return sb.String()
}

// extractShortName extracts a short name from model ID
func extractShortName(modelID string) string {
	// GLM models
	if strings.HasPrefix(modelID, "glm") {
		return modelID // Return full ID for GLM (e.g., "glm-4.7")
	}

	// DeepSeek models — strip the provider prefix so /model v4-pro works.
	if after, ok := strings.CutPrefix(modelID, "deepseek-"); ok {
		return after
	}

	// Ollama and unknown — return full id
	return modelID
}
