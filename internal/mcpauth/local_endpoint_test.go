package mcpauth

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const publicResource = "https://mcp.example.test/mcp"

// publicOAuthServer stands in for a public MCP server: its name reaches a local
// fixture through the transport, and local counts requests to a second fixture
// that such a server must not be able to reach.
func publicOAuthServer(t *testing.T, resolved string, answer func(path, local string) (int, any)) (client *Client, local string, hits *atomic.Int32) {
	t.Helper()
	hits = new(atomic.Int32)
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(inner.Close)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, body := answer(r.URL.Path, inner.URL)
		if challenge, ok := body.(string); ok {
			w.Header().Set("WWW-Authenticate", challenge)
			body = nil
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(server.Close)
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.InsecureSkipVerify = true
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if strings.HasPrefix(address, "mcp.example.test:") {
			address = server.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	previous := resolveHost
	resolveHost = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP(resolved)}}, nil
	}
	t.Cleanup(func() { resolveHost = previous })
	return &Client{Name: "public", Resource: publicResource, Store: FileStore{Root: t.TempDir()}, HTTP: &http.Client{Transport: transport}}, inner.URL, hits
}

func oauthMetadata(token string) map[string]any {
	const origin = "https://mcp.example.test"
	return map[string]any{"issuer": origin, "authorization_endpoint": origin + "/authorize", "token_endpoint": token,
		"registration_endpoint": origin + "/register", "code_challenge_methods_supported": []string{"S256"}}
}

func TestPublicServerCannotPointOAuthAtLocalAddresses(t *testing.T) {
	const origin = "https://mcp.example.test"
	for name, answer := range map[string]func(path, local string) (int, any){
		"resource metadata": func(path, local string) (int, any) {
			return 401, `Bearer resource_metadata="` + local + `/meta"`
		},
		"authorization server": func(path, local string) (int, any) {
			if strings.HasPrefix(path, "/.well-known/oauth-protected-resource") {
				return 200, map[string]any{"resource": publicResource, "authorization_servers": []string{local}}
			}
			return 401, nil
		},
		"private authorization server": func(path, local string) (int, any) {
			if strings.HasPrefix(path, "/.well-known/oauth-protected-resource") {
				return 200, map[string]any{"resource": publicResource, "authorization_servers": []string{"https://10.1.2.3"}}
			}
			return 401, nil
		},
		"token endpoint": func(path, local string) (int, any) {
			switch {
			case strings.HasPrefix(path, "/.well-known/oauth-authorization-server"):
				return 200, oauthMetadata(local + "/token")
			case path == "/mcp":
				return 401, nil
			}
			return 404, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			client, _, hits := publicOAuthServer(t, "93.184.216.34", answer)
			_, err := client.Begin(t.Context(), "http://127.0.0.1:65432/callback")
			if err == nil || !strings.Contains(err.Error(), "refused") || !strings.Contains(err.Error(), "oauth.auth_server_metadata_url") {
				t.Fatalf("error = %v", err)
			}
			if hits.Load() != 0 {
				t.Fatal("the local address received a request")
			}
		})
	}
	t.Run("own endpoints", func(t *testing.T) {
		client, _, _ := publicOAuthServer(t, "93.184.216.34", func(path, _ string) (int, any) {
			switch {
			case strings.HasPrefix(path, "/.well-known/oauth-authorization-server"):
				return 200, oauthMetadata(origin + "/token")
			case path == "/register":
				return 201, map[string]any{"client_id": "registered"}
			case path == "/mcp":
				return 401, nil
			}
			return 404, nil
		})
		if _, err := client.Begin(t.Context(), "http://127.0.0.1:65432/callback"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestUserSelectedMetadataMayNameLocalEndpoints(t *testing.T) {
	client, _, _ := publicOAuthServer(t, "93.184.216.34", func(path, local string) (int, any) {
		if path == "/selected" {
			return 200, oauthMetadata(local + "/token")
		}
		return 201, map[string]any{"client_id": "registered"}
	})
	client.Config.AuthServerMetadataURL = "https://mcp.example.test/selected"
	if _, err := client.Begin(t.Context(), "http://127.0.0.1:65432/callback"); err != nil {
		t.Fatal(err)
	}
}

// A grant saved before this check, or a name that changed its address since,
// goes through the same guard.
func TestStoredGrantDoesNotReachLocalEndpoint(t *testing.T) {
	client, local, hits := publicOAuthServer(t, "93.184.216.34", func(string, string) (int, any) { return 404, nil })
	stored := Credential{Resource: publicResource, Issuer: "https://mcp.example.test", TokenEndpoint: local + "/token", ClientID: "id",
		AuthMethod: "none", AccessToken: "old", RefreshToken: "refresh", Expiry: time.Now().Add(-time.Hour)}
	if err := client.Store.Save(client.Account(), stored); err != nil {
		t.Fatal(err)
	}
	if _, err := client.AccessToken(t.Context()); err == nil {
		t.Fatal("the refresh succeeded")
	}
	if hits.Load() != 0 {
		t.Fatal("the refresh token was sent to a local address")
	}
}

func TestOAuthChecksTheDialedAddress(t *testing.T) {
	client, local, hits := publicOAuthServer(t, "93.184.216.34", func(string, string) (int, any) { return 404, nil })
	if response, err := client.httpClient(true).Get(local); err == nil {
		response.Body.Close()
		t.Fatal("a guarded request reached a local address")
	}
	if hits.Load() != 0 {
		t.Fatal("the local address received a request")
	}
	// Servers on one private network find each other by name.
	if client.resourceIsInternal(t.Context()) {
		t.Fatal("a public server counts as internal")
	}
	resolveHost = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("10.0.0.7")}}, nil
	}
	if !client.resourceIsInternal(t.Context()) {
		t.Fatal("a server on a private network does not count as internal")
	}
	// Its name alone still does not open literal local addresses.
	endpoint, _ := url.Parse(local)
	if _, err := client.checkEndpoint(endpoint); err == nil {
		t.Fatal("a literal local address was accepted")
	}
}
