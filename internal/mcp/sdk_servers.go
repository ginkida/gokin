package mcp

import (
	"context"
	"fmt"
	"slices"
	"sort"
)

// AddSDKServers commits a validated batch without replacing user/plugin
// servers or changing an already-registered SDK server's lifetime settings.
// The returned configurations are the exact live objects, including on replay.
func (m *Manager) AddSDKServers(ctx context.Context, candidates []*ServerConfig) ([]*ServerConfig, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, fmt.Errorf("MCP manager is shut down")
	}
	seen := map[string]bool{}
	owned := 0
	for _, cfg := range m.servers {
		if cfg.SDKOwnedBy(ctx) {
			owned++
		}
	}
	for _, cfg := range candidates {
		if cfg == nil || !cfg.SDKOwnedBy(ctx) {
			return nil, fmt.Errorf("SDK MCP registration belongs to a different connection")
		}
		if seen[cfg.Name] {
			return nil, fmt.Errorf("duplicate SDK MCP server %q", cfg.Name)
		}
		seen[cfg.Name] = true
		if override, ok := m.sdkOverrides[cfg.Name]; ok && override.owner.ctx.Err() == nil && m.servers[cfg.Name] == nil {
			return nil, fmt.Errorf("SDK MCP server %q was removed by a server set", cfg.Name)
		}
		if current := m.servers[cfg.Name]; current != nil && !current.SDKOwnedBy(ctx) {
			return nil, fmt.Errorf("SDK MCP server %q conflicts with an existing server", cfg.Name)
		}
		if current := m.servers[cfg.Name]; current != nil && (current.IsSDKExternalServer() || cfg.IsSDKExternalServer()) && current != cfg {
			return nil, fmt.Errorf("SDK MCP server %q is already registered", cfg.Name)
		}
		if current := m.servers[cfg.Name]; current != nil && !current.sdk.canMergePolicies(cfg.sdk) {
			return nil, fmt.Errorf("SDK MCP accumulated policy exceeds 1024 tools")
		}
		if m.servers[cfg.Name] == nil {
			owned++
		}
	}
	if owned > 128 {
		return nil, fmt.Errorf("SDK connection exceeds 128 registered MCP servers")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := make([]*ServerConfig, 0, len(candidates))
	for _, cfg := range candidates {
		if current := m.servers[cfg.Name]; current != nil {
			current.sdk.mergePolicies(cfg.sdk)
			result = append(result, current)
		} else {
			m.servers[cfg.Name] = cfg
			result = append(result, cfg)
		}
	}
	return result, nil
}

// RemoveSDKServer fences old tool/config references before disconnecting, and
// cannot remove a replacement installed by a newer owner or ordinary config.
func (m *Manager) RemoveSDKServer(cfg *ServerConfig) bool {
	m.mu.Lock()
	if cfg == nil || cfg.sdk == nil || m.servers[cfg.Name] != cfg {
		m.mu.Unlock()
		return false
	}
	cfg.retireSDK()
	client := m.detachClientLocked(cfg.Name)
	delete(m.servers, cfg.Name)
	delete(m.health, cfg.Name)
	m.mu.Unlock()
	if client != nil {
		_ = client.Close()
	}
	return true
}

// SDKConnectionContext returns only the connection lifetime, never the
// temporary control worker's context. It does not grant server authority.
func SDKConnectionContext(ctx context.Context) context.Context {
	if connection, _ := ctx.Value(sdkConnectionKey{}).(*sdkConnection); connection != nil {
		return connection.ctx
	}
	return nil
}

type localSDKMCPControlKey struct{}

// ContextWithLocalSDKMCPControl allows the process host to manage configured
// servers. An embedded connection has authority over its own registrations.
func ContextWithLocalSDKMCPControl(ctx context.Context) context.Context {
	return context.WithValue(ctx, localSDKMCPControlKey{}, true)
}

func IsLocalSDKMCPControl(ctx context.Context) bool {
	local, _ := ctx.Value(localSDKMCPControlKey{}).(bool)
	owner := SDKConnectionContext(ctx)
	return local && owner != nil && owner.Err() == nil
}

func sdkCanControlServer(ctx context.Context, cfg *ServerConfig) bool {
	if cfg == nil {
		return false
	}
	if cfg.sdk != nil {
		return cfg.SDKOwnedBy(ctx)
	}
	return IsLocalSDKMCPControl(ctx)
}

// RotateSDKServer retires the current client and approval generation before
// replacing it. A nil enabled value requests a reconnect of an enabled server.
func (m *Manager) RotateSDKServer(ctx context.Context, name string, enabled *bool) (*ServerConfig, error) {
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	current := m.servers[name]
	if m.closed || !sdkCanControlServer(ctx, current) {
		m.mu.Unlock()
		return nil, fmt.Errorf("MCP server %q is not available to this SDK connection", name)
	}
	if enabled == nil && current.Paused {
		m.mu.Unlock()
		return nil, fmt.Errorf("MCP server %q is disabled", name)
	}
	if enabled != nil && current.Paused == !*enabled {
		m.mu.Unlock()
		return current, nil
	}
	next := *current
	next.Paused = enabled != nil && !*enabled
	if current.sdk != nil {
		bindSDKGeneration(&next, current.sdk.connection, next.Paused)
		next.sdk.managedBySet = current.sdk.managedBySet
		next.sdk.mergePolicies(current.sdk)
		current.retireSDK()
	}
	client := m.detachClientLocked(name)
	delete(m.health, name)
	m.servers[name] = &next
	m.mu.Unlock()
	if client != nil {
		_ = client.Close()
	}
	return &next, nil
}

// ConnectSDKServer connects only the supplied generation. A disabled entry
// stays registered without a connection when initialize or set replays it.
func (m *Manager) ConnectSDKServer(ctx context.Context, cfg *ServerConfig) error {
	m.mu.RLock()
	isCurrent := m.servers[cfg.Name] == cfg && sdkCanControlServer(ctx, cfg)
	paused := cfg.Paused
	m.mu.RUnlock()
	if !isCurrent {
		return fmt.Errorf("SDK MCP server %q changed before connecting", cfg.Name)
	}
	if paused {
		return nil
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultServerTimeout
	}
	connectCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return m.connect(connectCtx, cfg.Name, cfg)
}

type SDKServerSetResult struct {
	Configs  []*ServerConfig
	Added    []string
	Removed  []string
	Replaced []string
	Errors   map[string]string
}

// Keep the installation's tool restrictions after an override is omitted and
// later added again. No connection settings or credentials are inherited.
type sdkOverride struct {
	owner            *sdkConnection
	permissionLevel  string
	allowedTools     []string
	pluginToolPrefix string
}

// ReplaceSDKServers replaces only this connection's ephemeral SDK catalog.
// Rejected names remain untouched. Launch-supplied external servers stay
// connected when omitted until their owner explicitly names them in a set.
func (m *Manager) ReplaceSDKServers(ctx context.Context, candidates []*ServerConfig, rejected ...string) (*SDKServerSetResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if owner := SDKConnectionContext(ctx); owner == nil || owner.Err() != nil {
		return nil, fmt.Errorf("SDK MCP set requires an active host connection")
	}
	if len(candidates) > 128 {
		return nil, fmt.Errorf("SDK connection exceeds 128 registered MCP servers")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, fmt.Errorf("MCP manager is shut down")
	}
	seen := map[string]bool{}
	retained := map[string]bool{}
	for _, name := range rejected {
		seen[name], retained[name] = true, true
	}
	result := &SDKServerSetResult{Configs: []*ServerConfig{}, Added: []string{}, Removed: []string{}, Errors: map[string]string{}}
	accepted := make([]*ServerConfig, 0, len(candidates))
	overrides := map[string]sdkOverride{}
	for _, cfg := range candidates {
		if cfg == nil || !cfg.SDKOwnedBy(ctx) {
			m.mu.Unlock()
			return nil, fmt.Errorf("SDK MCP registration belongs to a different connection")
		}
		if seen[cfg.Name] {
			m.mu.Unlock()
			return nil, fmt.Errorf("duplicate SDK MCP server %q", cfg.Name)
		}
		seen[cfg.Name] = true
		current := m.servers[cfg.Name]
		override, hasOverride := m.sdkOverrides[cfg.Name]
		if hasOverride && override.owner.ctx.Err() == nil && override.owner != cfg.sdk.connection {
			result.Errors[cfg.Name] = "MCP server name belongs to another connection"
			continue
		}
		if current != nil && !current.SDKOwnedBy(ctx) {
			if cfg.IsSDKExternalServer() {
				if current.sdk != nil || current.BuiltIn {
					result.Errors[cfg.Name] = "MCP server name is reserved"
					continue
				}
				overrides[cfg.Name] = sdkOverride{owner: cfg.sdk.connection,
					permissionLevel: current.PermissionLevel, allowedTools: slices.Clone(current.AllowedTools),
					pluginToolPrefix: current.pluginToolPrefix}
			} else {
				m.mu.Unlock()
				return nil, fmt.Errorf("SDK MCP server %q conflicts with an existing server", cfg.Name)
			}
		} else if hasOverride {
			override.owner = cfg.sdk.connection
			overrides[cfg.Name] = override
		}
		accepted = append(accepted, cfg)
	}
	total := len(accepted)
	for name, cfg := range m.servers {
		if cfg.SDKOwnedBy(ctx) && (retained[name] ||
			!seen[name] && cfg.IsSDKExternalServer() && !cfg.sdk.managedBySet) {
			total++
		}
	}
	if total > 128 {
		m.mu.Unlock()
		return nil, fmt.Errorf("SDK connection exceeds 128 registered MCP servers")
	}
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	// Bound retained installation rules even if a host repeatedly reloads
	// plugins and introduces fresh names.
	for name, previous := range m.sdkOverrides {
		if previous.owner.ctx.Err() != nil {
			delete(m.sdkOverrides, name)
		}
	}
	overrideCount := len(m.sdkOverrides)
	for name := range overrides {
		if _, exists := m.sdkOverrides[name]; !exists {
			overrideCount++
		}
	}
	if overrideCount > 256 {
		m.mu.Unlock()
		return nil, fmt.Errorf("SDK MCP installation overrides exceed 256 names")
	}
	if len(overrides) != 0 && m.sdkOverrides == nil {
		m.sdkOverrides = map[string]sdkOverride{}
	}
	for name, override := range overrides {
		m.sdkOverrides[name] = override
	}
	var closing []*Client
	retire := func(name string, cfg *ServerConfig) {
		cfg.retireSDK()
		if client := m.detachClientLocked(name); client != nil {
			closing = append(closing, client)
		}
		delete(m.servers, name)
		delete(m.health, name)
	}
	for name, cfg := range m.servers {
		if cfg.SDKOwnedBy(ctx) && !seen[name] && (!cfg.IsSDKExternalServer() || cfg.sdk.managedBySet) {
			retire(name, cfg)
			result.Removed = append(result.Removed, name)
		}
	}
	for _, cfg := range accepted {
		current := m.servers[cfg.Name]
		switch {
		case current != nil && !current.IsSDKExternalServer() && !cfg.IsSDKExternalServer():
			current.sdk.replacePolicies(cfg.sdk)
			result.Configs = append(result.Configs, current)
		case current != nil && current.IsSDKExternalServer() && cfg.IsSDKExternalServer() && sameSDKExternalConfig(current, cfg):
			if !current.sdk.managedBySet {
				result.Added = append(result.Added, cfg.Name)
				current.sdk.managedBySet = true
			}
			result.Configs = append(result.Configs, current)
		default:
			if override, exists := overrides[cfg.Name]; exists {
				if override.permissionLevel != "" {
					cfg.PermissionLevel = override.permissionLevel
				}
				cfg.AllowedTools = slices.Clone(override.allowedTools)
				cfg.pluginToolPrefix = override.pluginToolPrefix
			}
			if current != nil {
				cfg.Paused = current.Paused
				cfg.sdk.disabled.Store(cfg.Paused)
				retire(cfg.Name, current)
				result.Replaced = append(result.Replaced, cfg.Name)
			}
			cfg.sdk.managedBySet = cfg.IsSDKExternalServer()
			m.servers[cfg.Name] = cfg
			result.Configs = append(result.Configs, cfg)
			result.Added = append(result.Added, cfg.Name)
		}
	}
	m.mu.Unlock()
	for _, client := range closing {
		_ = client.Close()
	}
	sort.Strings(result.Added)
	sort.Strings(result.Removed)
	return result, nil
}
