package config

import (
	"fmt"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// InputWindow returns the configured override, or zero for the model default.
// Local tags can be identical to hosted model IDs. Keep the provider in the key.
func (c ContextConfig) InputWindow(provider, model string) int {
	if c.RuntimeWindow > 0 {
		return c.RuntimeWindow
	}
	if n := c.ModelWindows[provider+"/"+model]; n > 0 {
		return n
	}
	return c.MaxInputTokens
}

// SaveModelSelection edits only the requested preferences. A nil window keeps
// the model's limit, zero removes it. Never write environment secrets or project
// overrides back to the user file. The caller validates IDs against its catalog.
func SaveModelSelection(path, provider, model string, window *int) (string, error) {
	if window != nil && *window < 0 {
		return "", fmt.Errorf("context window must be positive or 0 to reset")
	}
	if GetProvider(provider) == nil {
		return "", fmt.Errorf("unknown provider %q", provider)
	}
	if err := ValidateModelSelection(provider, "", model); err != nil {
		return "", err
	}
	if path = expandTilde(strings.TrimSpace(path)); path == "" {
		path = GetConfigPath()
	}
	if path == "" {
		return "", fmt.Errorf("could not determine config path")
	}
	err := UpdateConfigFile(path, func(existing []byte) ([]byte, error) {
		var doc yaml.Node
		if err := yaml.Unmarshal(existing, &doc); err != nil {
			return nil, fmt.Errorf("parse config %q: %w", path, err)
		}
		root, err := ensureYAMLMappingDocument(&doc)
		if err != nil {
			return nil, err
		}
		api, err := ensureYAMLMappingValue(root, "api")
		if err != nil {
			return nil, err
		}
		settings, err := ensureYAMLMappingValue(root, "model")
		if err != nil {
			return nil, err
		}
		// Decode only the selection. Other settings may contain unexpanded
		// environment references, and their original YAML must be preserved.
		var current struct {
			API struct {
				Active  string `yaml:"active_provider"`
				Backend string `yaml:"backend"`
			} `yaml:"api"`
			Model struct {
				Provider string `yaml:"provider"`
				Name     string `yaml:"name"`
				Preset   string `yaml:"preset"`
			} `yaml:"model"`
		}
		if err := root.Decode(&current); err != nil {
			return nil, err
		}
		cfg := Config{
			API:   APIConfig{ActiveProvider: current.API.Active, Backend: current.API.Backend},
			Model: ModelConfig{Provider: current.Model.Provider, Name: current.Model.Name, Preset: current.Model.Preset},
		}
		if cfg.ModelProvider() != provider {
			removeYAMLKey(settings, "custom_base_url")
		}
		if owner := cfg.LegacyKeyOwner(); owner != provider {
			label := yamlMappingValue(api, "legacy_key_provider")
			unlabelled := label == nil || label.Value == "" || label.Tag == "!!null"
			if key := yamlMappingValue(api, "api_key"); key != nil && key.Value != "" && unlabelled {
				setYAMLScalar(api, "legacy_key_provider", owner)
			}
		}
		if removedProvider(current.API.Active) || removedProvider(current.API.Backend) || removedProvider(current.Model.Provider) ||
			removedProvider(current.Model.Preset) || removedModel(current.Model.Name, savedProvider(current.Model.Provider, current.API.Active, current.API.Backend)) {
			removeYAMLKey(api, "api_key")
			removeYAMLKey(api, "legacy_key_provider")
			removeYAMLKey(settings, "custom_base_url")
		}
		removeYAMLKey(api, "minimax_key")
		removeYAMLKey(settings, "preset")
		setYAMLScalar(api, "active_provider", provider)
		setYAMLScalar(api, "backend", provider)
		setYAMLScalar(settings, "provider", provider)
		setYAMLScalar(settings, "name", model)
		if window != nil {
			if err := setModelWindow(root, provider+"/"+model, *window); err != nil {
				return nil, err
			}
		}
		return yaml.Marshal(&doc)
	})
	return path, err
}

func setModelWindow(root *yaml.Node, key string, tokens int) error {
	if tokens == 0 {
		if windows := yamlMappingValue(yamlMappingValue(root, "context"), "model_windows"); windows != nil {
			removeYAMLKey(windows, key)
		}
		return nil
	}
	ctx, err := ensureYAMLMappingValue(root, "context")
	if err != nil {
		return err
	}
	windows, err := ensureYAMLMappingValue(ctx, "model_windows")
	if err != nil {
		return err
	}
	setYAMLScalar(windows, key, strconv.Itoa(tokens))
	value := yamlMappingValue(windows, key)
	value.Tag, value.Style = "!!int", 0
	return nil
}

func removeYAMLKey(mapping *yaml.Node, key string) {
	if mapping.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content = append(mapping.Content[:i], mapping.Content[i+2:]...)
			return
		}
	}
}
