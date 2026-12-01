package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"gokin/internal/mcp"
	"gokin/internal/tools"
)

type sdkMCPRegistration struct {
	configs      []*mcp.ServerConfig
	external     []*mcp.ServerConfig
	failures     map[string]string
	recordLaunch func()
	manifests    map[string]string
	replace      bool
	added        []string
	removed      []string
}

type sdkMCPLaunchKey struct{}
type sdkMCPInitialRequestKey struct{}
type sdkMCPLaunch struct {
	acceptStdin bool
	argv        map[string]json.RawMessage
	mu          sync.Mutex
	applied     bool
	digest      [sha256.Size]byte
}

// ContextWithSDKMCPLaunch holds launch-only settings for a local SDK stream.
func ContextWithSDKMCPLaunch(ctx context.Context, acceptStdin bool, argv map[string]json.RawMessage) context.Context {
	return context.WithValue(ctx, sdkMCPLaunchKey{}, &sdkMCPLaunch{acceptStdin: acceptStdin, argv: argv})
}

// ContextWithSDKMCPInitialRequest grants publication to the first initialize.
func ContextWithSDKMCPInitialRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, sdkMCPInitialRequestKey{}, true)
}

func (registration *sdkMCPRegistration) prepareExternal(ctx context.Context, workDir string, raw json.RawMessage) (bool, error) {
	var incoming map[string]json.RawMessage
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &incoming); err != nil {
			// Older hosts may send an empty array instead of an empty object.
			var empty []json.RawMessage
			if json.Unmarshal(raw, &empty) != nil || len(empty) != 0 {
				return false, fmt.Errorf("initialize.mcpServers must be an object")
			}
		}
	}
	launch, _ := ctx.Value(sdkMCPLaunchKey{}).(*sdkMCPLaunch)
	if launch == nil {
		return len(incoming) == 0, nil
	}
	var digest [sha256.Size]byte
	if launch.acceptStdin && len(incoming) != 0 {
		// Canonicalize nested object order without converting numeric values to
		// floats. Remember only a digest of the credential-bearing payload.
		var normalized map[string]any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&normalized); err != nil {
			return false, err
		}
		data, err := json.Marshal(normalized)
		if err != nil {
			return false, err
		}
		digest = sha256.Sum256(data)
	}
	if initial, _ := ctx.Value(sdkMCPInitialRequestKey{}).(bool); !initial {
		launch.mu.Lock()
		defer launch.mu.Unlock()
		return len(incoming) == 0 || launch.applied && launch.digest == digest, nil
	}
	applied := len(incoming) == 0 || launch.acceptStdin
	if launch.acceptStdin && len(incoming) != 0 {
		registration.recordLaunch = func() {
			launch.mu.Lock()
			defer launch.mu.Unlock()
			launch.digest, launch.applied = digest, true
		}
	}
	entries := make(map[string]json.RawMessage, len(launch.argv)+len(incoming))
	for name, entry := range launch.argv {
		entries[name] = entry
	}
	if launch.acceptStdin {
		for name, entry := range incoming {
			entries[name] = entry
		}
	}
	if len(entries)+len(registration.configs) > 128 {
		return false, fmt.Errorf("SDK MCP exceeds 128 servers")
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cfg, err := mcp.NewSDKExternalServerConfig(ctx, name, workDir, entries[name])
		if err != nil {
			if registration.failures == nil {
				registration.failures = map[string]string{}
			}
			registration.failures[name] = err.Error()
			continue
		}
		registration.external = append(registration.external, cfg)
	}
	return applied, nil
}

func prepareSDKMCPSet(ctx context.Context, workDir string, raw json.RawMessage) (*sdkMCPRegistration, error) {
	if owner := mcp.SDKConnectionContext(ctx); owner == nil || owner.Err() != nil {
		return nil, fmt.Errorf("SDK MCP set requires an active host connection")
	}
	var servers map[string]json.RawMessage
	if err := json.Unmarshal(raw, &servers); err != nil || servers == nil {
		return nil, fmt.Errorf("mcp_set_servers requires a servers object")
	}
	if len(servers) > 128 {
		return nil, fmt.Errorf("SDK MCP exceeds 128 servers")
	}
	names := []string{}
	settings := map[string]json.RawMessage{}
	var external []*mcp.ServerConfig
	failures := map[string]string{}
	for key, value := range servers {
		var entry struct {
			Type    string          `json:"type"`
			Name    string          `json:"name"`
			Timeout json.RawMessage `json:"timeout"`
			Tools   json.RawMessage `json:"tools"`
		}
		if json.Unmarshal(value, &entry) != nil || entry.Type != "sdk" {
			cfg, err := mcp.NewSDKExternalServerConfig(ctx, key, workDir, value)
			if err != nil {
				failures[key] = err.Error()
			} else {
				external = append(external, cfg)
			}
			continue
		}
		decoder := json.NewDecoder(bytes.NewReader(value))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&entry); err != nil {
			return nil, fmt.Errorf("SDK MCP %q settings: %w", key, err)
		}
		if entry.Name != "" && entry.Name != key {
			return nil, fmt.Errorf("SDK MCP %q name differs from its registration key", key)
		}
		config := map[string]json.RawMessage{}
		if len(entry.Timeout) > 0 {
			config["timeout"] = entry.Timeout
		}
		if len(entry.Tools) > 0 {
			config["tools"] = entry.Tools
		}
		encoded, err := json.Marshal(config)
		if err != nil {
			return nil, err
		}
		names = append(names, key)
		settings[key] = encoded
	}
	sort.Strings(names)
	namesJSON, _ := json.Marshal(names)
	settingsJSON, _ := json.Marshal(settings)
	registration, err := prepareSDKMCP(ctx, map[string]json.RawMessage{"sdkMcpServers": namesJSON, "sdkMcpServerConfigs": settingsJSON})
	if err != nil {
		return nil, err
	}
	registration.replace = true
	registration.failures = failures
	sort.Slice(external, func(i, j int) bool { return external[i].Name < external[j].Name })
	registration.configs = append(registration.configs, external...)
	registration.added, registration.removed = []string{}, []string{}
	return registration, nil
}

func prepareSDKMCP(ctx context.Context, fields map[string]json.RawMessage) (*sdkMCPRegistration, error) {
	var names []string
	if raw := fields["sdkMcpServers"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &names); err != nil {
			return nil, err
		}
	}
	if len(names) > 128 {
		return nil, fmt.Errorf("SDK MCP exceeds 128 servers")
	}
	var settings map[string]json.RawMessage
	if raw := fields["sdkMcpServerConfigs"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &settings); err != nil {
			return nil, err
		}
	}
	registration := &sdkMCPRegistration{}
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			return nil, fmt.Errorf("duplicate SDK MCP server %q", name)
		}
		seen[name] = true
		var config struct {
			Timeout float64         `json:"timeout"`
			Tools   json.RawMessage `json:"tools"`
		}
		if raw, ok := settings[name]; ok {
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&config); err != nil {
				return nil, fmt.Errorf("SDK MCP %q settings: %w", name, err)
			}
		}
		if config.Timeout > 3600000 {
			return nil, fmt.Errorf("SDK MCP timeout exceeds one hour")
		}
		timeout := time.Duration(0)
		if config.Timeout >= 1000 {
			timeout = time.Duration(config.Timeout * float64(time.Millisecond))
		}
		cfg, err := mcp.NewSDKServerConfig(ctx, name, timeout)
		if err != nil {
			return nil, err
		}
		if err := cfg.SetSDKToolPolicies(config.Tools); err != nil {
			return nil, err
		}
		registration.configs = append(registration.configs, cfg)
	}
	// Manifests are an optional handshake optimization. Advertise that this
	// implementation performs the live exchange instead of replaying a cache.
	if raw, present := fields["sdkMcpServerManifests"]; present && len(names) > 0 {
		var manifests map[string]json.RawMessage
		valid := json.Unmarshal(raw, &manifests) == nil && manifests != nil
		registration.manifests = map[string]string{}
		for _, name := range names {
			entry, exists := manifests[name]
			if !valid {
				registration.manifests[name] = "malformed"
				continue
			}
			if !exists {
				continue
			}
			var value struct {
				Initialize mcp.InitializeResult `json:"initializeResult"`
			}
			if json.Unmarshal(entry, &value) != nil || value.Initialize.ProtocolVersion == "" || value.Initialize.ServerInfo == nil {
				registration.manifests[name] = "malformed"
			} else {
				registration.manifests[name] = "not_honoured"
			}
		}
	}
	return registration, nil
}

func (a *App) registerSDKMCP(ctx context.Context, registration *sdkMCPRegistration) (map[string]string, error) {
	configCount := len(registration.configs) + len(registration.external)
	if configCount == 0 && !registration.replace {
		return registration.failures, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mcpMutationMu.Lock()
	defer a.mcpMutationMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.config != nil && a.config.Bare {
		a.mu.Unlock()
		return nil, fmt.Errorf("bare mode does not load SDK MCP servers")
	}
	if a.shuttingDown {
		a.mu.Unlock()
		return nil, fmt.Errorf("application is shutting down")
	}
	manager := a.mcpManager
	if manager == nil {
		if configCount == 0 {
			a.mu.Unlock()
			return registration.failures, nil
		}
		// Explicit host registration is session-only opt-in, like an explicitly
		// selected plugin. Do not persist or enable automatic server discovery.
		manager = mcp.NewManager(nil)
		manager.SetToolsChangedCallback(a.SyncMCPToolsForServer)
		manager.SetElicitationHandler(a.handleMCPElicitation)
		a.mcpManager = manager
	}
	a.mu.Unlock()
	var configs []*mcp.ServerConfig
	var err error
	if registration.replace {
		var result *mcp.SDKServerSetResult
		rejected := make([]string, 0, len(registration.failures))
		for name := range registration.failures {
			rejected = append(rejected, name)
		}
		result, err = manager.ReplaceSDKServers(ctx, registration.configs, rejected...)
		if err == nil {
			configs = result.Configs
			registration.added, registration.removed = result.Added, result.Removed
			for _, name := range registration.removed {
				a.SyncMCPToolsForServer(name)
			}
			for _, name := range result.Replaced {
				a.SyncMCPToolsForServer(name)
			}
			for name, failure := range result.Errors {
				registration.failures[name] = failure
			}
		}
	} else {
		configs, err = manager.AddSDKServers(ctx, registration.configs)
	}
	if err != nil {
		return nil, err
	}
	failures := registration.failures
	if failures == nil {
		failures = map[string]string{}
	}
	for _, cfg := range registration.external {
		added, err := manager.AddSDKServers(ctx, []*mcp.ServerConfig{cfg})
		if err != nil {
			failures[cfg.Name] = err.Error()
			continue
		}
		configs = append(configs, added...)
	}
	for _, cfg := range configs {
		if err := a.connectSDKMCP(ctx, manager, cfg); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			failures[cfg.Name] = err.Error()
		}
	}
	return failures, nil
}

func (a *App) connectSDKMCP(ctx context.Context, manager *mcp.Manager, cfg *mcp.ServerConfig) error {
	mcp.WatchSDKServerLifetime(cfg, func() {
		if manager.RemoveSDKServer(cfg) {
			a.SyncMCPToolsForServer(cfg.Name)
		}
	})
	defer a.SyncMCPToolsForServer(cfg.Name)
	if err := manager.ConnectSDKServer(ctx, cfg); err != nil {
		if cfg.IsSDKExternalServer() {
			return fmt.Errorf("external MCP connection failed; inspect mcpServerStatus")
		}
		return err
	}
	if a.registry == nil || !cfg.SDKOwnedBy(ctx) {
		return nil
	}
	for _, tool := range manager.GetTools() {
		remote, ok := tool.(*mcp.MCPTool)
		if !ok || remote.GetServerName() != cfg.Name {
			continue
		}
		if old, exists := a.registry.Get(tool.Name()); exists {
			previous, owned := old.(*mcp.MCPTool)
			if !owned || previous.GetServerName() != cfg.Name || !previous.SDKOwnedBy(ctx) {
				manager.RemoveSDKServer(cfg)
				return fmt.Errorf("SDK MCP tool %q conflicts with an existing implementation", tool.Name())
			}
		}
	}
	return nil
}

func (a *App) changeSDKMCPConnection(ctx context.Context, data json.RawMessage, toggle bool) (map[string]any, error) {
	var request struct {
		Subtype string `json:"subtype"`
		Name    string `json:"serverName"`
		Enabled *bool  `json:"enabled"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return nil, err
	}
	if request.Name == "" || toggle != (request.Enabled != nil) {
		return nil, fmt.Errorf("MCP control requires serverName and a boolean enabled for toggle")
	}
	a.mcpMutationMu.Lock()
	defer a.mcpMutationMu.Unlock()
	a.mu.Lock()
	manager := a.mcpManager
	unavailable := a.shuttingDown || a.config != nil && a.config.Bare
	a.mu.Unlock()
	if manager == nil || unavailable {
		return nil, fmt.Errorf("SDK MCP is unavailable")
	}
	cfg, err := manager.RotateSDKServer(ctx, request.Name, request.Enabled)
	if err != nil {
		return nil, err
	}
	a.SyncMCPToolsForServer(cfg.Name)
	if err := a.connectSDKMCP(ctx, manager, cfg); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (a *App) sdkCanonicalToolName(name string) string {
	if a.registry != nil {
		if tool, ok := a.registry.Get(name); ok {
			return tools.ClaudeHookToolName(tool)
		}
	}
	return name
}

func (a *App) sdkMCPStatus(ctx context.Context) []mcp.SDKServerStatus {
	if manager := a.GetMCPManager(); manager != nil {
		return manager.SDKServerStatuses(ctx)
	}
	return []mcp.SDKServerStatus{}
}
