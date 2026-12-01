package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"sort"

	"gokin/internal/mcpauth"
)

// SDKServerStatus deliberately contains no transport configuration. Env,
// headers, command arguments and credential-bearing URLs stay in the backend.
type SDKServerStatus struct {
	Name       string          `json:"name"`
	Status     string          `json:"status"`
	Source     string          `json:"source,omitempty"`
	ServerInfo *SDKServerInfo  `json:"serverInfo,omitempty"`
	Error      string          `json:"error,omitempty"`
	Tools      []SDKToolStatus `json:"tools,omitempty"`
}

type SDKServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type SDKToolStatus struct {
	Name        string                     `json:"name"`
	Description string                     `json:"description,omitempty"`
	Annotations *SDKToolAnnotations        `json:"annotations,omitempty"`
	Meta        map[string]json.RawMessage `json:"_meta,omitempty"`
}

type SDKToolAnnotations struct {
	ReadOnly    *bool `json:"readOnly,omitempty"`
	Destructive *bool `json:"destructive,omitempty"`
	OpenWorld   *bool `json:"openWorld,omitempty"`
}

// Tool annotations are server hints for display, never authority to execute.
type ToolAnnotations struct {
	ReadOnlyHint    *bool `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool `json:"destructiveHint,omitempty"`
	OpenWorldHint   *bool `json:"openWorldHint,omitempty"`
}

func (annotations *ToolAnnotations) UnmarshalJSON(data []byte) error {
	var values map[string]json.RawMessage
	*annotations = ToolAnnotations{}
	if json.Unmarshal(data, &values) != nil {
		return nil
	}
	for key, target := range map[string]**bool{"readOnlyHint": &annotations.ReadOnlyHint,
		"destructiveHint": &annotations.DestructiveHint, "openWorldHint": &annotations.OpenWorldHint} {
		var value bool
		if raw := values[key]; len(raw) > 0 && string(raw) != "null" && json.Unmarshal(raw, &value) == nil {
			*target = copyHint(&value)
		}
	}
	return nil
}

func copyHint(value *bool) *bool {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func (annotations *ToolAnnotations) sdkStatus() *SDKToolAnnotations {
	if annotations == nil {
		return nil
	}
	return &SDKToolAnnotations{ReadOnly: copyHint(annotations.ReadOnlyHint),
		Destructive: copyHint(annotations.DestructiveHint), OpenWorld: copyHint(annotations.OpenWorldHint)}
}

type sdkConnectionState struct {
	config *ServerConfig
	status string
}

// Caller holds m.mu. Retain only a classification, never a remote error body.
func (m *Manager) recordSDKConnectionStateLocked(cfg *ServerConfig, err error) {
	if m.servers[cfg.Name] != cfg {
		return
	}
	if err == nil {
		delete(m.connectionStates, cfg.Name)
		return
	}
	status := "failed"
	var auth *AuthRequiredError
	if errors.As(err, &auth) || errors.Is(err, mcpauth.ErrLoginRequired) {
		status = "needs-auth"
	}
	if m.connectionStates == nil {
		m.connectionStates = make(map[string]sdkConnectionState)
	}
	m.connectionStates[cfg.Name] = sdkConnectionState{config: cfg, status: status}
}

func (m *Manager) disconnectedSDKStatusLocked(name string, cfg *ServerConfig) string {
	if cfg != nil {
		if attempt := m.connecting[name]; attempt != nil && attempt.config == cfg {
			return "pending"
		}
		if state := m.connectionStates[name]; state.config == cfg {
			return state.status
		}
		if !cfg.AutoConnect {
			return "pending"
		}
	}
	return "failed"
}

// SDKServerStatuses is a detached, deterministic snapshot. An embedded host
// cannot inspect servers registered by another SDK connection on the same App.
func (m *Manager) SDKServerStatuses(ctx context.Context) []SDKServerStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := []SDKServerStatus{}
	for name, cfg := range m.servers {
		if cfg.sdk != nil && !cfg.SDKOwnedBy(ctx) {
			continue
		}
		status := SDKServerStatus{Name: name, Status: "failed"}
		if cfg.sdk != nil {
			status.Source = cfg.sdkSource()
		} else if cfg.pluginFingerprint != "" {
			status.Source = "plugin"
		}
		client := m.clients[name]
		switch {
		case cfg.Paused:
			status.Status = "disabled"
		case client != nil:
			status.Status = "connected"
			if info := client.GetServerInfo(); info != nil {
				status.ServerInfo = &SDKServerInfo{Name: info.Name, Version: info.Version}
			}
			for _, registered := range m.tools {
				tool, ok := registered.(*MCPTool)
				if ok && tool.client == client && tool.serverName == name {
					status.Tools = append(status.Tools, SDKToolStatus{Name: tool.toolName,
						Description: tool.description, Annotations: tool.statusAnnotations.sdkStatus(),
						Meta: copyToolUIMetadata(tool.uiMeta)})
				}
			}
			sort.Slice(status.Tools, func(i, j int) bool { return status.Tools[i].Name < status.Tools[j].Name })
		default:
			status.Status = m.disconnectedSDKStatusLocked(name, cfg)
			switch status.Status {
			case "needs-auth":
				status.Error = "MCP authentication required"
			case "failed":
				status.Error = "MCP server is not connected"
			}
		}
		result = append(result, status)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

func copyToolUIMetadata(data map[string]json.RawMessage) map[string]json.RawMessage {
	if len(data) == 0 {
		return nil
	}
	result := make(map[string]json.RawMessage, len(data))
	for key, value := range data {
		result[key] = append(json.RawMessage(nil), value...)
	}
	return result
}
