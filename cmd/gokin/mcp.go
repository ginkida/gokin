package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"unicode"

	"gokin/internal/config"
	"gokin/internal/hooks"
	"gokin/internal/mcp"
	"gokin/internal/mcpauth"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

type mcpCLIOptions struct {
	load    func() (*config.Config, error)
	save    func(*config.Config) error
	plugins func(*config.Config) ([]*mcp.ServerConfig, error)
	store   mcpauth.Store
	browser func(string) error
}

func newMCPCmd() *cobra.Command {
	return newMCPCmdWithOptions(mcpCLIOptions{
		load: func() (*config.Config, error) {
			cfg, err := loadConfiguredConfig(cfgFile)
			if err != nil {
				return nil, err
			}
			// A save writes every setting. Without this a default model would be
			// stored next to another provider.
			return cfg, config.NormalizeConfig(cfg)
		},
		save:    func(cfg *config.Config) error { return cfg.Save() },
		plugins: cliPluginMCPServers, browser: mcpauth.OpenBrowser,
	})
}

func cliPluginMCPServers(cfg *config.Config) ([]*mcp.ServerConfig, error) {
	if bare {
		return nil, nil
	}
	work, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	userDir, err := hooks.ClaudeUserSettingsDir()
	if err != nil {
		return nil, err
	}
	manager := hooks.NewManager(cfg.Hooks.Enabled, work)
	manager.ConfigureClaudeManagedSettings(hooks.ClaudeManagedSettingsDir())
	if noPlugins || os.Getenv("GOKIN_NO_PLUGINS") == "1" {
		if len(pluginDirs) != 0 {
			return nil, fmt.Errorf("--plugin-dir cannot be combined with --no-plugins")
		}
		manager.DisableClaudePlugins()
	} else {
		manager.ConfigureClaudePlugins(pluginDirs)
	}
	manager.ConfigureClaudeSettings(work, userDir, hooks.IsWorkspaceTrusted(work, cfg.Hooks.TrustedWorkspaces))
	if err := manager.RefreshClaudeSettings(); err != nil {
		return nil, err
	}
	return mcp.LoadClaudePluginServers(manager, work)
}

func newMCPCmdWithOptions(options mcpCLIOptions) *cobra.Command {
	root := &cobra.Command{Use: "mcp", Short: "Manage MCP servers and OAuth without starting a model"}
	lookup := func(ctx context.Context, cfg *config.Config, name string) (*mcp.ServerConfig, int, error) {
		for i, server := range cfg.MCP.Servers {
			if server.Name == name {
				return nativeMCPServer(server), i, nil
			}
		}
		if options.plugins != nil {
			servers, err := options.plugins(cfg)
			if err != nil {
				return nil, -1, err
			}
			for _, server := range servers {
				if server.Name == name {
					return server, -1, server.CheckReady(ctx)
				}
			}
		}
		return nil, -1, fmt.Errorf("no MCP server named %q", name)
	}
	root.AddCommand(&cobra.Command{Use: "list", Short: "List native and selected plugin servers", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := options.load()
		if err != nil {
			return err
		}
		for _, server := range cfg.MCP.Servers {
			fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\n", server.Name, server.Transport)
		}
		if options.plugins != nil {
			servers, err := options.plugins(cfg)
			if err != nil {
				return err
			}
			for _, server := range servers {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\tplugin\n", server.Name, server.Transport)
			}
		}
		return nil
	}})
	root.AddCommand(&cobra.Command{Use: "get NAME", Short: "Show public server and OAuth status (credential values omitted)", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := options.load()
		if err != nil {
			return err
		}
		server, _, err := lookup(cmd.Context(), cfg, args[0])
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Name: %s\nTransport: %s\n", server.Name, server.Transport)
		if server.Transport != "stdio" {
			auth, err := server.OAuthClient(cmd.Context())
			if err != nil {
				return err
			}
			auth.Store = options.store
			fmt.Fprintf(cmd.OutOrStdout(), "OAuth: %s\n", auth.Status())
		}
		return nil
	}})
	var transport string
	add := &cobra.Command{Use: "add NAME URL_OR_COMMAND [ARGS...]", Short: "Add a server to Gokin configuration", Args: cobra.MinimumNArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(args[0]) == "" || strings.ContainsAny(args[0], ":/\\") || strings.IndexFunc(args[0], unicode.IsSpace) >= 0 || strings.IndexFunc(args[0], unicode.IsControl) >= 0 {
			return fmt.Errorf("invalid native MCP server name")
		}
		if transport != "http" && transport != "sse" && transport != "stdio" {
			return fmt.Errorf("transport must be http, sse or stdio")
		}
		server := config.MCPServerConfig{Name: args[0], Transport: transport, AutoConnect: true, PermissionLevel: "high"}
		if transport == "stdio" {
			server.Command, server.Args = args[1], append([]string(nil), args[2:]...)
		} else {
			u, err := url.Parse(args[1])
			if len(args) != 2 || err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Scheme != "http" && u.Scheme != "https" {
				return fmt.Errorf("HTTP/SSE transport requires one absolute HTTP(S) URL without userinfo or fragment")
			}
			server.URL = args[1]
		}
		cfg, err := options.load()
		if err != nil {
			return err
		}
		for _, existing := range cfg.MCP.Servers {
			if existing.Name == server.Name {
				return fmt.Errorf("MCP server %q already exists", server.Name)
			}
		}
		cfg.MCP.Enabled = true
		cfg.MCP.Servers = append(cfg.MCP.Servers, server)
		if err := options.save(cfg); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Added MCP server %q. Use gokin mcp login %s if authorization is required.\n", server.Name, server.Name)
		return nil
	}}
	add.Flags().StringVarP(&transport, "transport", "t", "stdio", "stdio, http or sse")
	root.AddCommand(add)
	root.AddCommand(&cobra.Command{Use: "remove NAME", Short: "Remove a native server definition (use logout first to revoke tokens)", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := options.load()
		if err != nil {
			return err
		}
		_, index, err := lookup(cmd.Context(), cfg, args[0])
		if err != nil {
			return err
		}
		if index < 0 {
			return fmt.Errorf("plugin servers are managed by their owning plugin")
		}
		cfg.MCP.Servers = append(cfg.MCP.Servers[:index], cfg.MCP.Servers[index+1:]...)
		if err := options.save(cfg); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Removed MCP server %q.\n", args[0])
		return nil
	}})
	for _, operation := range []string{"login", "logout", "auth-status"} {
		operation := operation
		var noBrowser, secret bool
		var settings mcpauth.Config
		var scopes string
		command := &cobra.Command{Use: operation + " NAME", Short: operation + " for an HTTP/SSE MCP server", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := options.load()
			if err != nil {
				return err
			}
			server, index, err := lookup(cmd.Context(), cfg, args[0])
			if err != nil {
				return err
			}
			changed := false
			if operation == "login" {
				var public mcpauth.Config
				if server.OAuth != nil {
					public = server.OAuth.Clone()
				}
				for _, flag := range []string{"client-id", "callback-port", "oauth-scopes", "auth-server-metadata-url"} {
					if !cmd.Flags().Changed(flag) {
						continue
					}
					if index < 0 {
						return fmt.Errorf("configure public OAuth settings in the owning plugin; CLI overrides for plugin servers are not persisted")
					}
					changed = true
					switch flag {
					case "client-id":
						public.ClientID = settings.ClientID
					case "callback-port":
						public.CallbackPort = settings.CallbackPort
					case "oauth-scopes":
						public.Scopes = &scopes
					case "auth-server-metadata-url":
						public.AuthServerMetadataURL = settings.AuthServerMetadataURL
					}
				}
				server.OAuth = &public
			}
			auth, err := server.OAuthClient(cmd.Context())
			if err != nil {
				return err
			}
			auth.Store = options.store
			switch operation {
			case "auth-status":
				fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", server.Name, auth.Status())
				return nil
			case "logout":
				if err := auth.Logout(cmd.Context()); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Signed out of MCP server %q.\n", server.Name)
				return nil
			}
			if secret {
				auth.ClientSecret = os.Getenv("MCP_CLIENT_SECRET")
				if auth.ClientSecret == "" {
					input, ok := cmd.InOrStdin().(*os.File)
					if !ok || !term.IsTerminal(int(input.Fd())) {
						return fmt.Errorf("set MCP_CLIENT_SECRET or run --client-secret in a terminal with hidden input")
					}
					fmt.Fprint(cmd.ErrOrStderr(), "OAuth client secret: ")
					value, err := term.ReadPassword(int(input.Fd()))
					fmt.Fprintln(cmd.ErrOrStderr())
					if err != nil {
						return fmt.Errorf("could not read OAuth client secret")
					}
					auth.ClientSecret = string(value)
				}
			}
			login := mcpauth.LoginOptions{Announce: func(address, redirect string) error {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "Open this URL to authorize:\n%s\nCallback: %s\nOver SSH, forward the callback port or paste the full callback URL here after authorization:\n", address, redirect)
				return err
			}, Input: cmd.InOrStdin()}
			if !noBrowser {
				login.OpenBrowser = options.browser
			}
			if err := auth.Login(cmd.Context(), login); err != nil {
				return err
			}
			if changed {
				cfg.MCP.Servers[index].OAuth = server.OAuth
				if err := options.save(cfg); err != nil {
					return fmt.Errorf("OAuth credentials saved, but public settings could not be saved: %w", err)
				}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Signed in to MCP server %q.\n", server.Name)
			return nil
		}}
		if operation == "login" {
			command.Flags().BoolVar(&noBrowser, "no-browser", false, "display the authorization URL without opening a browser")
			command.Flags().StringVar(&settings.ClientID, "client-id", "", "preregistered OAuth client ID")
			command.Flags().IntVar(&settings.CallbackPort, "callback-port", 0, "fixed loopback callback port (0 chooses a free port)")
			command.Flags().StringVar(&scopes, "oauth-scopes", "", "space-separated OAuth scopes, including an explicitly empty set")
			command.Flags().StringVar(&settings.AuthServerMetadataURL, "auth-server-metadata-url", "", "explicit authorization server metadata URL")
			command.Flags().BoolVar(&secret, "client-secret", false, "read client secret from MCP_CLIENT_SECRET or hidden terminal input")
		}
		root.AddCommand(command)
	}
	return root
}

func nativeMCPServer(server config.MCPServerConfig) *mcp.ServerConfig {
	return &mcp.ServerConfig{Name: server.Name, Transport: server.Transport, Command: server.Command, Args: server.Args, Env: server.Env, URL: server.URL, Headers: server.Headers, Timeout: server.Timeout, OAuth: server.OAuth, Paused: server.Paused}
}
