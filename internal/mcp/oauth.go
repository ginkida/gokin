package mcp

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"gokin/internal/mcpauth"
)

// AuthRequiredError deliberately excludes response bodies and discovery URLs:
// either can contain credentials supplied by an untrusted remote server.
type AuthRequiredError struct{ Status int }

func (e *AuthRequiredError) Error() string {
	return fmt.Sprintf("MCP authentication required (HTTP %d); use /mcp login <server> or gokin mcp login <server>", e.Status)
}

func (c *ServerConfig) OAuthClient(ctx context.Context) (*mcpauth.Client, error) {
	if err := c.CheckReady(ctx); err != nil {
		return nil, err
	}
	if c.Transport != "http" && c.Transport != "sse" {
		return nil, fmt.Errorf("OAuth requires an HTTP or SSE MCP server")
	}
	resource, err := mcpauth.CanonicalResource(c.URL)
	if err != nil {
		return nil, err
	}
	var settings mcpauth.Config
	if c.OAuth != nil {
		settings = c.OAuth.Clone()
	}
	headers := make(map[string]string, len(c.Headers))
	for name, value := range c.Headers {
		headers[name] = value
	}
	client := &mcpauth.Client{Name: c.Name, Resource: resource, Config: settings, Headers: headers, Store: c.oauthStore, Guard: c.CheckReady}
	return client, client.Validate()
}

func (t *HTTPTransport) applyOAuth(ctx context.Context, request *http.Request) error {
	if t.oauth == nil || request.Header.Get("Authorization") != "" {
		return nil
	}
	authCtx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	var token string
	var err error
	if scope, ok := ctx.Value(taskRequestKey{}).(taskRequestScope); ok && scope.authentication != "" {
		token, err = t.oauth.AccessTokenForLogin(authCtx, scope.authentication)
	} else {
		token, err = t.oauth.AccessToken(authCtx)
	}
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	return nil
}

func hasAuthorization(headers map[string]string) bool {
	for name := range headers {
		if strings.EqualFold(name, "Authorization") {
			return true
		}
	}
	return false
}
