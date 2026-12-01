package agent

import (
	"fmt"
	"slices"
	"sort"
	"sync"

	"gokin/internal/hooks"
	"gokin/internal/tools"
)

// DynamicAgentType represents a user-defined agent type.
type DynamicAgentType struct {
	Name              string   `json:"name"`
	Description       string   `json:"description"`
	AllowedTools      []string `json:"allowed_tools"`
	AllowedAgentTypes []string `json:"allowed_agent_types,omitempty"`
	SystemPrompt      string   `json:"system_prompt"`
	InitialPrompt     string   `json:"initial_prompt,omitempty"`
	Priority          int      `json:"priority"` // Higher = evaluated first
	Model             string   `json:"model,omitempty"`
	Effort            string   `json:"effort,omitempty"`
	MaxTurns          int      `json:"max_turns,omitempty"`
	Isolation         string   `json:"isolation,omitempty"`
	DisallowedTools   []string `json:"disallowed_tools,omitempty"`
	ToolsSpecified    bool     `json:"tools_specified,omitempty"`
	claudeDefinition  bool
	plugin            *hooks.ClaudePlugin
	pluginManager     *hooks.Manager

	// Source records where the type was defined: "runtime"
	// (/register-agent-type), "project" (<workDir>/.gokin/agents/*.md) or
	// "global" (<configDir>/agents/*.md). Surfaced by /list-agent-types.
	Source string `json:"source,omitempty"`
}

// AgentTypeRegistry manages both built-in and dynamic agent types.
type AgentTypeRegistry struct {
	builtin               map[AgentType]bool
	dynamic               map[string]*DynamicAgentType
	revision              uint64
	mu                    sync.RWMutex
	pluginMu              sync.Mutex
	pluginManager         *hooks.Manager
	pluginTypes           map[string]*DynamicAgentType
	pluginFingerprint     string
	pluginWarnings        []string
	claudeFilesMu         sync.Mutex
	claudeFiles           *claudeAgentFiles
	claudeFileTypes       map[string]*DynamicAgentType
	hiddenClaudeTypes     map[string]bool
	claudeCLITypes        map[string]*DynamicAgentType
	claudeSDKTypes        map[string]*DynamicAgentType
	claudeSideloadBlocked bool
}

// NewAgentTypeRegistry creates a new registry with built-in types.
func NewAgentTypeRegistry() *AgentTypeRegistry {
	return &AgentTypeRegistry{
		builtin: map[AgentType]bool{
			AgentTypeExplore: true,
			AgentTypeBash:    true,
			AgentTypeGeneral: true,
			AgentTypePlan:    true,
			AgentTypeGuide:   true,
		},
		dynamic:  make(map[string]*DynamicAgentType),
		revision: 1,
	}
}

// RegisterDynamic registers a new dynamic agent type.
func (r *AgentTypeRegistry) RegisterDynamic(name, description string, tools []string, prompt string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Check for conflict with built-in types
	if r.builtin[AgentType(name)] {
		return fmt.Errorf("cannot override built-in agent type: %s", name)
	}

	r.dynamic[name] = &DynamicAgentType{
		Name:         name,
		Description:  description,
		AllowedTools: append([]string(nil), tools...),
		SystemPrompt: prompt,
		Source:       "runtime",
	}
	r.revision++

	return nil
}

// RegisterDynamicType registers a fully-specified dynamic type (file-based
// loading path — carries Source/Priority). Built-in names still win.
func (r *AgentTypeRegistry) RegisterDynamicType(dt *DynamicAgentType) error {
	if dt == nil || dt.Name == "" {
		return fmt.Errorf("agent type requires a name")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.builtin[AgentType(dt.Name)] {
		return fmt.Errorf("cannot override built-in agent type: %s", dt.Name)
	}
	r.dynamic[dt.Name] = cloneDynamicAgentType(dt)
	r.revision++
	return nil
}

// UnregisterDynamic removes a dynamic agent type.
func (r *AgentTypeRegistry) UnregisterDynamic(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	claudeType := r.claudeFileTypes[name] != nil || (!r.claudeSideloadBlocked && (r.claudeCLITypes[name] != nil || r.claudeSDKTypes[name] != nil))
	if r.dynamic[name] == nil && (!claudeType || r.hiddenClaudeTypes[name]) {
		return fmt.Errorf("dynamic type not found: %s", name)
	}
	delete(r.dynamic, name)
	if claudeType {
		if r.hiddenClaudeTypes == nil {
			r.hiddenClaudeTypes = make(map[string]bool)
		}
		r.hiddenClaudeTypes[name] = true
	}
	r.revision++
	return nil
}

func (r *AgentTypeRegistry) refreshAgentTypes() {
	r.refreshClaudeAgentFiles()
	r.refreshPluginAgents()
}

func (r *AgentTypeRegistry) dynamicTypeLocked(name string) *DynamicAgentType {
	if dt := r.dynamic[name]; dt != nil {
		return dt
	}
	if !r.hiddenClaudeTypes[name] {
		file := r.claudeFileTypes[name]
		if file != nil && file.Source == "claude:managed" {
			return file
		}
		if !r.claudeSideloadBlocked {
			if dt := r.claudeSDKTypes[name]; dt != nil {
				return dt
			}
			if dt := r.claudeCLITypes[name]; dt != nil {
				return dt
			}
		}
		if file != nil {
			return file
		}
	}
	return r.pluginTypes[name]
}

func (r *AgentTypeRegistry) eachDynamicTypeLocked(yield func(*DynamicAgentType)) {
	for _, layer := range []map[string]*DynamicAgentType{r.dynamic, r.claudeCLITypes, r.claudeSDKTypes, r.claudeFileTypes, r.pluginTypes} {
		for name, dt := range layer {
			if !r.builtin[AgentType(name)] && r.dynamicTypeLocked(name) == dt {
				yield(dt)
			}
		}
	}
}

// AgentTypeRevision is a cache coherency token for TaskTool declarations.
func (r *AgentTypeRegistry) AgentTypeRevision() uint64 {
	r.refreshAgentTypes()
	r.mu.RLock()
	revision := r.revision
	r.mu.RUnlock()
	return revision
}

// GetDynamic returns a dynamic agent type by name.
func (r *AgentTypeRegistry) GetDynamic(name string) (*DynamicAgentType, bool) {
	r.refreshAgentTypes()
	r.mu.RLock()
	defer r.mu.RUnlock()

	if r.builtin[AgentType(name)] {
		return nil, false
	}
	dt := r.dynamicTypeLocked(name)
	return cloneDynamicAgentType(dt), dt != nil
}

// IsBuiltin checks if a type is a built-in type.
func (r *AgentTypeRegistry) IsBuiltin(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.builtin[AgentType(name)]
}

// IsDynamic checks if a type is a dynamic type.
func (r *AgentTypeRegistry) IsDynamic(name string) bool {
	r.refreshAgentTypes()
	r.mu.RLock()
	defer r.mu.RUnlock()
	return !r.builtin[AgentType(name)] && r.dynamicTypeLocked(name) != nil
}

// Exists checks if a type (built-in or dynamic) exists.
func (r *AgentTypeRegistry) Exists(name string) bool {
	r.refreshAgentTypes()
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.builtin[AgentType(name)] || r.dynamicTypeLocked(name) != nil
}

// ListDynamic returns all dynamic agent types.
func (r *AgentTypeRegistry) ListDynamic() []*DynamicAgentType {
	r.refreshAgentTypes()
	r.mu.RLock()
	defer r.mu.RUnlock()

	types := make([]*DynamicAgentType, 0, len(r.dynamic))
	r.eachDynamicTypeLocked(func(dt *DynamicAgentType) {
		types = append(types, cloneDynamicAgentType(dt))
	})
	sort.Slice(types, func(i, j int) bool { return types[i].Name < types[j].Name })
	return types
}

// ListAll returns all agent type names (both built-in and dynamic).
func (r *AgentTypeRegistry) ListAll() []string {
	r.refreshAgentTypes()
	r.mu.RLock()
	defer r.mu.RUnlock()

	names := make([]string, 0, len(r.builtin)+len(r.dynamic))

	for t := range r.builtin {
		names = append(names, string(t))
	}
	r.eachDynamicTypeLocked(func(dt *DynamicAgentType) {
		names = append(names, dt.Name)
	})

	sort.Strings(names)
	return names
}

// SnapshotAgentTypes returns one deterministic, immutable-by-copy view of the
// complete catalog for model-facing tools. Holding one read lock across names
// and descriptions prevents a concurrent registration from producing a mixed
// declaration (for example, an enum entry with an empty description).
func (r *AgentTypeRegistry) SnapshotAgentTypes() []tools.AgentTypeDefinition {
	r.refreshAgentTypes()
	r.mu.RLock()
	defer r.mu.RUnlock()

	types := make([]tools.AgentTypeDefinition, 0, len(r.builtin)+len(r.dynamic))
	for agentType := range r.builtin {
		types = append(types, tools.AgentTypeDefinition{
			Name:        string(agentType),
			Description: builtinAgentTypeDescription(agentType),
		})
	}
	r.eachDynamicTypeLocked(func(dt *DynamicAgentType) {
		types = append(types, tools.AgentTypeDefinition{Name: dt.Name, Description: dt.Description, Model: dt.Model, MaxTurns: dt.MaxTurns})
	})
	sort.Slice(types, func(i, j int) bool { return types[i].Name < types[j].Name })
	return types
}

// GetToolsForType returns the allowed tools for a type.
func (r *AgentTypeRegistry) GetToolsForType(name string) []string {
	// Check dynamic first
	if dt, ok := r.GetDynamic(name); ok {
		return dt.AllowedTools
	}

	// Fall back to built-in
	return AgentType(name).AllowedTools()
}

// GetPromptForType returns the system prompt for a type.
func (r *AgentTypeRegistry) GetPromptForType(name string) string {
	if dt, ok := r.GetDynamic(name); ok {
		return dt.SystemPrompt
	}
	return "" // Built-in types use their own prompt builders
}

// GetDescriptionForType returns the description for a type.
func (r *AgentTypeRegistry) GetDescriptionForType(name string) string {
	if dt, ok := r.GetDynamic(name); ok {
		return dt.Description
	}

	return builtinAgentTypeDescription(AgentType(name))
}

func builtinAgentTypeDescription(agentType AgentType) string {
	switch agentType {
	case AgentTypeExplore:
		return "Explore and analyze codebases"
	case AgentTypeBash:
		return "Execute shell commands"
	case AgentTypeGeneral:
		return "General-purpose agent with full tool access"
	case AgentTypePlan:
		return "Design implementation strategies"
	case AgentTypeGuide:
		return "Answer questions about the CLI"
	default:
		return ""
	}
}

func cloneDynamicAgentType(dt *DynamicAgentType) *DynamicAgentType {
	if dt == nil {
		return nil
	}
	clone := *dt
	clone.AllowedTools = append([]string(nil), dt.AllowedTools...)
	clone.AllowedAgentTypes = slices.Clone(dt.AllowedAgentTypes)
	clone.DisallowedTools = append([]string(nil), dt.DisallowedTools...)
	return &clone
}
