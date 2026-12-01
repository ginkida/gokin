package commands

import (
	"context"
	"fmt"
	"strings"

	"gokin/internal/mcp"
	"gokin/internal/mcpauth"
	"gokin/internal/permission"
)

type mcpAuthorizationPresenter interface {
	ShowMCPAuthorizationURL(authorizationURL, redirectURI string) error
}

// Consent belongs to the human command surface, never to mcp_admin or the
// provider conversation. In particular, callback URLs are not slash arguments.
func mcpAuth(ctx context.Context, mgr *mcp.Manager, app AppInterface, args []string) (string, error) {
	operation := strings.ToLower(args[0])
	if len(args) < 2 || len(args) > 3 || len(args) == 3 && (operation != "login" || args[2] != "--no-browser") {
		return "Usage: /mcp login NAME [--no-browser], /mcp logout NAME, /mcp auth-status NAME", nil
	}
	name := args[1]
	cfg, ok := mgr.GetServerConfig(name)
	if !ok {
		return "", fmt.Errorf("no MCP server named %q", name)
	}
	auth, err := cfg.OAuthClient(ctx)
	if err != nil {
		return "", err
	}
	if operation == "auth-status" {
		return fmt.Sprintf("MCP server %q: %s.", name, auth.Status()), nil
	}
	if operation == "login" {
		presenter, ok := app.(mcpAuthorizationPresenter)
		if !ok {
			return "", fmt.Errorf("OAuth sign-in requires an interactive display; use gokin mcp login %s --no-browser over SSH", name)
		}
		options := mcpauth.LoginOptions{Announce: presenter.ShowMCPAuthorizationURL}
		if len(args) == 2 {
			options.OpenBrowser = mcpauth.OpenBrowser
		}
		if err := auth.Login(ctx, options); err != nil {
			return "", err
		}
	}
	// Do not hold the application mutation lock while waiting for consent.
	// Revalidate the exact server definition before changing runtime tools.
	unlock := lockMCPConfigMutation(app)
	defer unlock()
	current, ok := mgr.GetServerConfig(name)
	if !ok || current != cfg {
		return "", fmt.Errorf("MCP server changed during authorization; retry for the current definition")
	}
	if err := cfg.CheckReady(ctx); err != nil {
		return "", err
	}
	if err := mgr.Disconnect(name); err != nil {
		return "", err
	}
	removeMCPAuthTools(app, name)
	if operation == "logout" {
		if err := auth.Logout(ctx); err != nil {
			return "", err
		}
		return fmt.Sprintf("Signed out of MCP server %q; tools disconnected.", name), nil
	}
	if cfg.Paused {
		return fmt.Sprintf("Signed in to MCP server %q. Server remains paused; use /mcp resume %s.", name, name), nil
	}
	if err := mgr.Connect(ctx, name); err != nil {
		return fmt.Sprintf("MCP credentials saved for %q, but reconnection failed: %v", name, err), nil
	}
	if err := registerMCPTools(app, mgr, name, cfg.PermissionLevel); err != nil {
		_ = mgr.Disconnect(name)
		return "", err
	}
	if client := app.GetMainClient(); client != nil && app.GetToolRegistry() != nil {
		client.SetTools(app.GetToolRegistry().GeminiTools())
	}
	return fmt.Sprintf("Signed in to MCP server %q; connected with %d tools.", name, countToolsForServer(mgr, name)), nil
}

func removeMCPAuthTools(app AppInterface, name string) {
	reg := app.GetToolRegistry()
	if reg == nil {
		return
	}
	for _, tool := range reg.List() {
		if mt, ok := tool.(*mcp.MCPTool); ok && mt.GetServerName() == name && reg.Unregister(mt.Name()) {
			permission.ClearToolRiskOverride(mt.Name())
		}
	}
	if client := app.GetMainClient(); client != nil {
		client.SetTools(reg.GeminiTools())
	}
}
