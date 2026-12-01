package mcpauth

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type LoginOptions struct {
	Announce    func(authorizationURL, redirectURI string) error
	OpenBrowser func(string) error
	// Input is used only by the standalone CLI. Interactive app sessions use
	// the loopback callback and do not start an unowned stdin reader.
	Input io.Reader
}

func OpenBrowser(address string) error {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.Command("open", address)
	case "windows":
		command = exec.Command("rundll32", "url.dll,FileProtocolHandler", address)
	default:
		command = exec.Command("xdg-open", address)
	}
	if err := command.Start(); err != nil {
		return fmt.Errorf("browser could not be opened; open the displayed authorization URL manually")
	}
	go func() { _ = command.Wait() }()
	return nil
}

// Login owns the callback listener and bounds the complete consent flow. It
// also accepts a pasted callback URL for SSH clients using --no-browser.
func (c *Client) Login(ctx context.Context, options LoginOptions) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := c.Validate(); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(c.Config.CallbackPort)))
	if err != nil {
		return fmt.Errorf("OAuth callback port is unavailable")
	}
	defer listener.Close()
	redirect := "http://localhost:" + strconv.Itoa(listener.Addr().(*net.TCPAddr).Port) + "/callback"
	flow, err := c.Begin(ctx, redirect)
	if err != nil {
		return err
	}
	callback := make(chan string, 1)
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'")
		if r.Method != http.MethodGet || r.URL.Path != "/callback" || len(r.URL.RawQuery) > 32<<10 {
			http.Error(w, "Invalid OAuth callback", 400)
			return
		}
		expected, _ := url.Parse(redirect)
		if r.Host != expected.Host {
			http.Error(w, "Invalid callback host", 400)
			return
		}
		address := redirect + "?" + r.URL.RawQuery
		if _, err := flow.CallbackCode(address); err != nil && !errors.Is(err, ErrAuthorizationDeclined) {
			http.Error(w, "Invalid OAuth callback state or authorization response", 400)
			return
		}
		select {
		case callback <- address:
			fmt.Fprintln(w, "Authorization received. Return to Gokin to finish sign-in.")
		default:
			http.Error(w, "Authorization already received", 409)
		}
	})}
	serverDone := make(chan struct{})
	go func() { defer close(serverDone); _ = server.Serve(listener) }()
	defer func() { server.Close(); <-serverDone }()
	if options.Announce == nil {
		return fmt.Errorf("OAuth sign-in requires an authorization URL presentation callback")
	}
	if err := options.Announce(flow.AuthorizationURL, redirect); err != nil {
		return err
	}
	if options.OpenBrowser != nil {
		_ = options.OpenBrowser(flow.AuthorizationURL)
	}
	manual := make(chan string, 1)
	if options.Input != nil {
		go func() {
			scanner := bufio.NewScanner(options.Input)
			scanner.Buffer(make([]byte, 4096), 32<<10)
			for scanner.Scan() {
				line := strings.TrimSpace(scanner.Text())
				if line == "" {
					continue
				}
				select {
				case manual <- line:
				case <-ctx.Done():
				}
				return
			}
		}()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-serverDone:
		return fmt.Errorf("OAuth callback listener stopped before authorization")
	case address := <-manual:
		return flow.Complete(ctx, address)
	case address := <-callback:
		return flow.Complete(ctx, address)
	}
}
