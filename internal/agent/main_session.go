package agent

import (
	"fmt"
	"strings"

	"gokin/internal/tools"
)

// MainSessionDefinition resolves the same catalog used by the Task tool.
func (r *AgentTypeRegistry) MainSessionDefinition(name string) (*DynamicAgentType, bool) {
	if definition, ok := r.GetDynamic(name); ok {
		return definition, true
	}
	builtin := strings.ToLower(name)
	if builtin == "general-purpose" {
		builtin = string(AgentTypeGeneral)
	}
	if !r.IsBuiltin(builtin) {
		return nil, false
	}
	allowed := AgentType(builtin).AllowedTools()
	return &DynamicAgentType{Name: name, AllowedTools: allowed, ToolsSpecified: allowed != nil}, true
}

// MainSessionToolCeiling resolves the profile against the live tool catalog.
// A nil ceiling inherits the launch authority; an empty ceiling denies all.
func (definition *DynamicAgentType) MainSessionToolCeiling(registry tools.ToolRegistry) ([]string, error) {
	if !definition.ToolsSpecified && len(definition.AllowedTools) == 0 && len(definition.DisallowedTools) == 0 {
		return nil, nil
	}
	if registry == nil {
		return nil, fmt.Errorf("agent tool registry is unavailable")
	}
	match := *definition
	match.ToolsSpecified = definition.ToolsSpecified || len(definition.AllowedTools) > 0
	names, matched := claudeAgentToolNames(&match, registry)
	if len(definition.AllowedTools) > 0 && !matched {
		return nil, fmt.Errorf("agent tools list does not match any available tool")
	}
	return names, nil
}
