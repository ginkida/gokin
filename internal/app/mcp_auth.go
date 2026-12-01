package app

import (
	"fmt"

	"gokin/internal/ui"
)

// ShowMCPAuthorizationURL delivers consent instructions only to the terminal.
// It never adds authorization URLs to provider messages or session history.
func (a *App) ShowMCPAuthorizationURL(address, redirect string) error {
	if !a.hasProgram() {
		return fmt.Errorf("OAuth sign-in needs an interactive terminal; use gokin mcp login NAME --no-browser")
	}
	a.safeSendToProgram(ui.StreamTextMsg(fmt.Sprintf("Open this URL to authorize the MCP server:\n%s\nCallback: %s\nOver SSH, forward the callback port or use gokin mcp login NAME --no-browser.\n", address, redirect)))
	return nil
}
