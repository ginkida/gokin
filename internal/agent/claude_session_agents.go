package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"unicode/utf8"

	"gokin/internal/hooks"
	"gokin/internal/pluginpolicy"

	"gopkg.in/yaml.v3"
)

const MaxClaudeSessionAgentsBytes = maxPluginAgentCatalogBytes

// ClaudeSessionAgents contains a validated, immutable batch of launch definitions.
type ClaudeSessionAgents struct {
	definitions map[string]*DynamicAgentType
}

func (a ClaudeSessionAgents) Empty() bool { return len(a.definitions) == 0 }

func (a ClaudeSessionAgents) Equal(other ClaudeSessionAgents) bool {
	return (a.Empty() && other.Empty()) || reflect.DeepEqual(a.definitions, other.definitions)
}

// DecodeClaudeSessionAgents accepts the name-to-definition object shared by
// --agents and the SDK initialize request.
func DecodeClaudeSessionAgents(data []byte) (ClaudeSessionAgents, error) {
	if len(data) > MaxClaudeSessionAgentsBytes || !utf8.Valid(data) {
		return ClaudeSessionAgents{}, fmt.Errorf("agent definitions must be UTF-8 and at most %d bytes", MaxClaudeSessionAgentsBytes)
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return ClaudeSessionAgents{}, nil
	}
	if err := pluginpolicy.ValidateJSON(data); err != nil {
		return ClaudeSessionAgents{}, fmt.Errorf("agent definitions: %w", err)
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil || entries == nil {
		return ClaudeSessionAgents{}, fmt.Errorf("agent definitions must be an object keyed by name")
	}
	if len(entries) > maxPluginAgentCount {
		return ClaudeSessionAgents{}, fmt.Errorf("too many agent definitions (limit %d)", maxPluginAgentCount)
	}
	result := ClaudeSessionAgents{definitions: make(map[string]*DynamicAgentType, len(entries))}
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		definition, err := decodeClaudeSessionAgent(name, entries[name])
		if err != nil {
			return ClaudeSessionAgents{}, fmt.Errorf("agent %q: %w", name, err)
		}
		result.definitions[name] = definition
	}
	return result, nil
}

func decodeClaudeSessionAgent(name string, data json.RawMessage) (*DynamicAgentType, error) {
	if !validPluginAgentSegment(name) {
		return nil, fmt.Errorf("invalid name")
	}
	if len(data) > maxAgentTypeBytes {
		return nil, fmt.Errorf("definition exceeds %d bytes", maxAgentTypeBytes)
	}
	var fields map[string]yaml.Node
	if err := yaml.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("definition must be an object")
	}
	prompt := fields["prompt"]
	if prompt.Tag != "!!str" {
		return nil, fmt.Errorf("prompt must be a string")
	}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		node := fields[key]
		switch key {
		case "prompt", "initialPrompt", "description", "tools", "disallowedTools", "model", "effort", "maxTurns", "isolation", "color", "experimental":
			// Parsed below, or ignored for session definitions by Claude Code.
		case "background", "omitClaudeMd":
			if node.Tag != "!!null" && !(node.Tag == "!!bool" && node.Value == "false") {
				return nil, fmt.Errorf("field %s is not supported", key)
			}
		default:
			return nil, fmt.Errorf("field %s is not supported", key)
		}
	}
	delete(fields, "experimental")
	fields["name"] = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}
	return parseClaudeAgentFields(fields, prompt.Value, "", "", nil)
}

// CheckClaudeAgentSideloads checks local managed policy before an explicit
// configuration can publish agents.
func CheckClaudeAgentSideloads(managedDir string) error {
	policy, err := hooks.ReadClaudeManagedAgentPolicy(managedDir)
	if err != nil {
		return fmt.Errorf("read managed agent policy: %w", err)
	}
	if policy.DisableSideloads {
		return fmt.Errorf("agent definitions are disabled by managed disableSideloadFlags policy")
	}
	return nil
}

func (r *AgentTypeRegistry) SetClaudeSessionAgents(agents ClaudeSessionAgents, fromSDK bool) {
	if agents.Empty() {
		return
	}
	definitions := make(map[string]*DynamicAgentType, len(agents.definitions))
	for name, definition := range agents.definitions {
		copy := cloneDynamicAgentType(definition)
		copy.Source = "claude:cli"
		if fromSDK {
			copy.Source = "claude:sdk"
		}
		definitions[name] = copy
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if fromSDK {
		r.claudeSDKTypes = definitions
	} else {
		r.claudeCLITypes = definitions
	}
	r.revision++
}
