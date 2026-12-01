package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"gokin/internal/tools"
)

type SDKResourceContent struct {
	URI      string                     `json:"uri"`
	MIMEType string                     `json:"mimeType,omitempty"`
	Text     *string                    `json:"text,omitempty"`
	Blob     *string                    `json:"blob,omitempty"`
	Meta     map[string]json.RawMessage `json:"_meta,omitempty"`
}

// ReadSDKResource routes a widget resource to a single connected MCP server.
// This response goes directly to the local host and never becomes model input.
func (m *Manager) ReadSDKResource(ctx context.Context, name, uri string) ([]SDKResourceContent, error) {
	if !IsLocalSDKMCPControl(ctx) {
		return nil, fmt.Errorf("MCP UI resource reads require a local SDK connection")
	}
	if err := validateSDKResourceRequest(name, uri); err != nil {
		return nil, err
	}
	m.mu.RLock()
	cfg, client := m.servers[name], m.clients[name]
	status := m.disconnectedSDKStatusLocked(name, cfg)
	available := !m.closed && sdkCanControlServer(ctx, cfg)
	paused := cfg != nil && cfg.Paused
	m.mu.RUnlock()
	switch {
	case !available:
		return nil, fmt.Errorf("MCP server %q is not available to this SDK connection", name)
	case cfg.Transport == "sdk":
		return nil, fmt.Errorf("MCP server %q is provided by the SDK host; read its resources directly", name)
	case paused:
		return nil, fmt.Errorf("MCP server %q is disabled", name)
	case client == nil:
		return nil, fmt.Errorf("MCP server %q is %s; reconnect it before reading resources", name, status)
	}
	// A widget request must never open an elicitation UI or approve a task.
	ctx, _ = tools.ContextWithHeadlessPermissions(ctx, false, "")
	generation := client.generation.Load()
	var data json.RawMessage
	if err := client.callTyped(ctx, MethodResourcesRead, ReadResourceParams{URI: uri}, &data); err != nil {
		return nil, err
	}
	if len(data) > maxSDKResourceBytes {
		return nil, fmt.Errorf("MCP resource response exceeds %d bytes", maxSDKResourceBytes)
	}
	var resource struct {
		Contents []SDKResourceContent `json:"contents"`
	}
	if err := json.Unmarshal(data, &resource); err != nil || resource.Contents == nil {
		return nil, fmt.Errorf("invalid MCP resources/read response")
	}
	for _, part := range resource.Contents {
		if part.URI == "" || (part.Text == nil) == (part.Blob == nil) {
			return nil, fmt.Errorf("invalid MCP resource content")
		}
		for key := range part.Meta {
			if strings.HasPrefix(key, "com.anthropic/") {
				delete(part.Meta, key)
			}
		}
	}
	if err := cfg.CheckReady(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	current := !m.closed && m.servers[name] == cfg && m.clients[name] == client &&
		!cfg.Paused && client.generation.Load() == generation && sdkCanControlServer(ctx, cfg)
	m.mu.RUnlock()
	if !current {
		return nil, fmt.Errorf("MCP server %q changed during the resource read", name)
	}
	return resource.Contents, nil
}

const maxSDKResourceBytes = int(maxHTTPResponseBodyBytes)

func validateSDKResourceRequest(name, uri string) error {
	if name == "" || len(name) > 512 || strings.ContainsAny(name, "\x00\r\n") {
		return fmt.Errorf("MCP resource read requires a valid server name")
	}
	if len(uri) <= 8192 && strings.HasPrefix(uri, "ui://") {
		parsed, err := url.Parse(uri)
		if err == nil && (parsed.Host != "" || parsed.Path != "") {
			return nil
		}
	}
	return fmt.Errorf("MCP resource URI must use ui://")
}
