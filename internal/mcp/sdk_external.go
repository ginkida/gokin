package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
)

// NewSDKExternalServerConfig parses the process transport supplied by the
// local SDK host. Credentials are literal values and stay out of status.
func NewSDKExternalServerConfig(ctx context.Context, name, workDir string, raw json.RawMessage) (*ServerConfig, error) {
	var entry struct {
		Type    string            `json:"type"`
		Command string            `json:"command"`
		Args    []string          `json:"args"`
		Env     map[string]string `json:"env"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
		Timeout float64           `json:"timeout"`
		Tools   json.RawMessage   `json:"tools"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entry); err != nil {
		return nil, fmt.Errorf("invalid or unsupported external MCP settings")
	}
	if entry.Type == "" {
		entry.Type = "stdio"
	}
	if len(entry.Args) > 128 || len(entry.Env) > 128 || len(entry.Headers) > 64 || entry.Timeout > 3600000 {
		return nil, fmt.Errorf("external MCP settings exceed limits")
	}
	switch entry.Type {
	case "stdio":
		if strings.TrimSpace(entry.Command) == "" || strings.ContainsAny(entry.Command, "\x00\r\n") ||
			entry.URL != "" || len(entry.Headers) != 0 || len(entry.Tools) != 0 {
			return nil, fmt.Errorf("invalid stdio MCP settings")
		}
		for _, arg := range entry.Args {
			if strings.ContainsRune(arg, 0) {
				return nil, fmt.Errorf("invalid stdio MCP argument")
			}
		}
		for key, value := range entry.Env {
			if !validPluginEnvName(key) || strings.ContainsRune(value, 0) {
				return nil, fmt.Errorf("invalid stdio MCP environment")
			}
		}
	case "http", "sse":
		if entry.Command != "" || len(entry.Args) != 0 || len(entry.Env) != 0 {
			return nil, fmt.Errorf("invalid HTTP MCP settings")
		}
		address, err := url.Parse(entry.URL)
		if err != nil || address.Hostname() == "" || address.User != nil || address.Fragment != "" ||
			(address.Scheme != "https" && (address.Scheme != "http" ||
				!strings.EqualFold(address.Hostname(), "localhost") && !net.ParseIP(address.Hostname()).IsLoopback())) {
			return nil, fmt.Errorf("MCP URL must use HTTPS or loopback HTTP")
		}
		headers := make(map[string]string, len(entry.Headers))
		for key, value := range entry.Headers {
			normalized := http.CanonicalHeaderKey(key)
			_, duplicate := headers[normalized]
			if !httpguts.ValidHeaderFieldName(key) || !httpguts.ValidHeaderFieldValue(value) || duplicate {
				return nil, fmt.Errorf("invalid or duplicate MCP header")
			}
			headers[normalized] = value
		}
		entry.Headers = headers
	default:
		return nil, fmt.Errorf("unsupported external MCP transport")
	}
	timeout := time.Duration(0)
	if entry.Timeout >= 1000 {
		timeout = time.Duration(entry.Timeout * float64(time.Millisecond))
	}
	if !validExternalMCPName(name) {
		return nil, fmt.Errorf("invalid external MCP server name")
	}
	cfg, err := newSDKOwnedServerConfig(ctx, name, timeout)
	if err != nil {
		return nil, err
	}
	cfg.Transport = entry.Type
	cfg.Command, cfg.Args, cfg.Env = entry.Command, entry.Args, entry.Env
	cfg.URL, cfg.Headers = entry.URL, entry.Headers
	cfg.WorkDir = workDir
	cfg.literalEnv = true
	if err := cfg.SetSDKToolPolicies(entry.Tools); err != nil {
		return nil, err
	}
	return cfg, nil
}

func validExternalMCPName(name string) bool {
	if sdkServerName.MatchString(name) {
		return true
	}
	parts := strings.Split(name, ":")
	return len(parts) == 3 && parts[0] == "plugin" &&
		validPluginMCPName(parts[1]) && validPluginMCPName(parts[2])
}

func sameSDKExternalConfig(a, b *ServerConfig) bool {
	return a.Transport == b.Transport && a.Command == b.Command && a.WorkDir == b.WorkDir &&
		a.URL == b.URL && a.Timeout == b.Timeout && slices.Equal(a.Args, b.Args) &&
		maps.Equal(a.Env, b.Env) && maps.Equal(a.Headers, b.Headers) &&
		maps.Equal(a.sdk.copyPolicies(), b.sdk.copyPolicies())
}

func (cfg *ServerConfig) sdkSource() string {
	if cfg.Transport == "sdk" {
		return "sdk"
	}
	return "dynamic"
}

func (cfg *ServerConfig) IsSDKExternalServer() bool {
	return cfg.sdk != nil && cfg.Transport != "sdk"
}
