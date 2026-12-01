package mcpauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type oauthFixture struct {
	server                                  *httptest.Server
	client                                  *Client
	registration, exchange, refresh, revoke atomic.Int32
	challenge                               atomic.Value
	pkce                                    bool
}

func newOAuthFixture(t *testing.T) *oauthFixture {
	t.Helper()
	f := &oauthFixture{pkce: true}
	f.challenge.Store("")
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := f.server.URL
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/mcp":
			w.Header().Set("WWW-Authenticate", `Basic realm="legacy", Bearer resource_metadata="`+base+`/meta", scope="read"`)
			w.WriteHeader(401)
		case "/meta":
			json.NewEncoder(w).Encode(map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base + "/issuer"}, "scopes_supported": []string{"read"}})
		case "/.well-known/oauth-authorization-server/issuer":
			methods := []string{"S256"}
			if !f.pkce {
				methods = nil
			}
			json.NewEncoder(w).Encode(map[string]any{"issuer": base + "/issuer", "authorization_endpoint": base + "/authorize", "token_endpoint": base + "/token", "registration_endpoint": base + "/register", "revocation_endpoint": base + "/revoke", "code_challenge_methods_supported": methods, "scopes_supported": []string{"read", "write", "offline_access"}})
		case "/register":
			f.registration.Add(1)
			json.NewEncoder(w).Encode(map[string]string{"client_id": "registered", "token_endpoint_auth_method": "none"})
		case "/token":
			r.ParseForm()
			if r.Form.Get("resource") != base+"/mcp" {
				t.Error("token audience binding is absent")
			}
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				f.exchange.Add(1)
				sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
				if base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge.Load().(string) {
					t.Error("PKCE verifier does not match the authorize challenge")
				}
				json.NewEncoder(w).Encode(map[string]any{"access_token": "access-1", "refresh_token": "refresh-1", "token_type": "Bearer", "expires_in": 3600})
			case "refresh_token":
				f.refresh.Add(1)
				if r.Form.Get("refresh_token") != "refresh-1" {
					t.Error("refresh token was reused after rotation")
				}
				time.Sleep(50 * time.Millisecond)
				json.NewEncoder(w).Encode(map[string]any{"access_token": "access-2", "refresh_token": "refresh-2", "token_type": "Bearer", "expires_in": 3600})
			default:
				t.Error("unexpected token grant")
				w.WriteHeader(400)
			}
		case "/revoke":
			f.revoke.Add(1)
			w.WriteHeader(200)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.server.Close)
	f.client = &Client{Name: "fixture", Resource: f.server.URL + "/mcp", Store: FileStore{Root: t.TempDir()}}
	return f
}

func (f *oauthFixture) begin(t *testing.T) (*Flow, string) {
	t.Helper()
	flow, err := f.client.Begin(t.Context(), "http://127.0.0.1:65432/callback")
	if err != nil {
		t.Fatal(err)
	}
	authorize, err := url.Parse(flow.AuthorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	q := authorize.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("resource") != f.client.Resource || q.Get("scope") != "read offline_access" {
		t.Fatalf("incorrect authorize parameters: %v", q)
	}
	f.challenge.Store(q.Get("code_challenge"))
	callback := flow.RedirectURI + "?" + url.Values{"state": {q.Get("state")}, "code": {"fixture-code"}}.Encode()
	return flow, callback
}

func TestOAuthLoginRefreshAndLogout(t *testing.T) {
	f := newOAuthFixture(t)
	flow, callback := f.begin(t)
	if err := flow.Complete(t.Context(), callback); err != nil {
		t.Fatal(err)
	}
	if token, err := f.client.AccessToken(t.Context()); err != nil || token != "access-1" {
		t.Fatalf("access token: %q %v", token, err)
	}
	value, err := f.client.store().Load(f.client.Account())
	if err != nil {
		t.Fatal(err)
	}
	value.Expiry = time.Now().Add(-time.Minute)
	if err := f.client.store().Save(f.client.Account(), value); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			token, err := f.client.AccessToken(t.Context())
			if err != nil || token != "access-2" {
				t.Errorf("concurrent refresh: %q %v", token, err)
			}
		}()
	}
	wg.Wait()
	if f.registration.Load() != 1 || f.exchange.Load() != 1 || f.refresh.Load() != 1 {
		t.Fatalf("unexpected grants: registration=%d exchange=%d refresh=%d", f.registration.Load(), f.exchange.Load(), f.refresh.Load())
	}
	if err := f.client.Logout(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.AccessToken(t.Context()); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("signed-out token remained usable: %v", err)
	}
	if f.revoke.Load() != 2 {
		t.Fatalf("both access and refresh tokens must be revoked, got %d", f.revoke.Load())
	}
}

func TestOAuthCallbackValidationAndSingleUse(t *testing.T) {
	f := newOAuthFixture(t)
	flow, callback := f.begin(t)
	for _, bad := range []string{strings.Replace(callback, "127.0.0.1", "evil.invalid", 1), strings.Replace(callback, "state=", "state=wrong", 1), callback + "&state=duplicate", callback + "#fragment"} {
		if err := flow.Complete(t.Context(), bad); err == nil {
			t.Error("invalid callback accepted")
		}
	}
	if f.exchange.Load() != 0 {
		t.Fatal("invalid callback attempted a token exchange")
	}
	if err := flow.Complete(t.Context(), callback); err != nil {
		t.Fatal(err)
	}
	if err := flow.Complete(t.Context(), callback); err == nil {
		t.Fatal("authorization code exchanged twice")
	}
	if f.exchange.Load() != 1 {
		t.Fatal("authorization code was replayed")
	}
}

func TestOAuthLogoutAndReplacementInvalidatePendingLogin(t *testing.T) {
	f := newOAuthFixture(t)
	first, callback := f.begin(t)
	if err := f.client.Logout(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := first.Complete(t.Context(), callback); err == nil {
		t.Fatal("late callback resurrected a signed-out account")
	}
	old, oldCallback := f.begin(t)
	current, currentCallback := f.begin(t)
	if err := old.Complete(t.Context(), oldCallback); err == nil {
		t.Fatal("replaced login was allowed to overwrite current identity")
	}
	if err := current.Complete(t.Context(), currentCallback); err != nil {
		t.Fatal(err)
	}
	if f.exchange.Load() != 1 {
		t.Fatal("stale login reached the token endpoint")
	}
}

func TestOAuthRefusesMissingPKCEBeforeRegistration(t *testing.T) {
	f := newOAuthFixture(t)
	f.pkce = false
	_, err := f.client.Begin(t.Context(), "http://localhost:12345/callback")
	if err == nil || !strings.Contains(err.Error(), "S256") || f.registration.Load() != 0 {
		t.Fatalf("unsupported PKCE: %v registrations=%d", err, f.registration.Load())
	}
}

func TestOAuthConfidentialClientRequiresPinForCrossOriginDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name       string
		external   string
		pinned     bool
		configured bool
		stored     bool
		wantError  bool
	}{
		{name: "external issuer", external: "issuer", configured: true, wantError: true},
		{name: "external authorize", external: "authorize", configured: true, wantError: true},
		{name: "external token", external: "token", configured: true, wantError: true},
		{name: "external revocation", external: "revoke", configured: true, wantError: true},
		{name: "stored secret", external: "token", stored: true, wantError: true},
		{name: "same origin", configured: true},
		{name: "pinned split endpoints", external: "token", pinned: true, configured: true},
		{name: "public client", external: "issuer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const secret = "synthetic-client-secret"
			var resource, external string
			address := func(kind string) string {
				if kind == tc.external {
					return external + "/" + kind
				}
				return resource + "/" + kind
			}
			var exchanges atomic.Int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/mcp":
					w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+resource+`/meta"`)
					w.WriteHeader(http.StatusUnauthorized)
				case "/meta":
					_ = json.NewEncoder(w).Encode(resourceMetadata{Resource: resource + "/mcp", Servers: []string{address("issuer")}})
				case "/.well-known/oauth-authorization-server/issuer":
					_ = json.NewEncoder(w).Encode(metadata{
						Issuer: address("issuer"), AuthorizationEndpoint: address("authorize"), TokenEndpoint: address("token"),
						RevocationEndpoint: address("revoke"), ChallengeMethods: []string{"S256"},
					})
				case "/token":
					exchanges.Add(1)
					_, password, basic := r.BasicAuth()
					if basic != tc.configured || tc.configured && password != secret {
						t.Error("unexpected client authentication at token endpoint")
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "fixture-access", "token_type": "Bearer"})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			resourceServer, externalServer := httptest.NewUnstartedServer(handler), httptest.NewUnstartedServer(handler)
			resource = "http://" + resourceServer.Listener.Addr().String()
			external = "http://" + externalServer.Listener.Addr().String()
			resourceServer.Start()
			externalServer.Start()
			defer resourceServer.Close()
			defer externalServer.Close()
			client := &Client{Resource: resource + "/mcp", Config: Config{ClientID: "fixture-id"}, Store: FileStore{Root: t.TempDir()}}
			if tc.configured {
				client.ClientSecret = secret
			}
			if tc.stored {
				if err := client.store().Save(client.Account(), Credential{Resource: client.Resource, Issuer: address("issuer"), ClientID: client.Config.ClientID, ClientSecret: secret}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.pinned {
				client.Config.AuthServerMetadataURL = resource + "/.well-known/oauth-authorization-server/issuer"
			}
			flow, err := client.Begin(t.Context(), "http://127.0.0.1:65432/callback")
			if tc.wantError {
				if flow != nil || err == nil || !strings.Contains(err.Error(), "oauth.auth_server_metadata_url") || strings.Contains(err.Error(), secret) {
					t.Fatalf("expected pinning error before consent, got %v (flow created: %t)", err, flow != nil)
				}
				if exchanges.Load() != 0 {
					t.Fatal("token endpoint was called")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			authorize, err := url.Parse(flow.AuthorizationURL)
			if err != nil || authorize.Scheme+"://"+authorize.Host+authorize.Path != address("authorize") {
				t.Fatal("authorization endpoint changed")
			}
			callback := flow.RedirectURI + "?" + url.Values{"state": {authorize.Query().Get("state")}, "code": {"fixture-code"}}.Encode()
			if err := flow.Complete(t.Context(), callback); err != nil || exchanges.Load() != 1 {
				t.Fatalf("token exchange failed: %v, exchanges=%d", err, exchanges.Load())
			}
		})
	}
}

func TestOAuthStoredConfidentialCredentialCannotPostToUnpinnedOrigin(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "fixture-access", "token_type": "Bearer"})
	}))
	defer server.Close()
	client := &Client{Resource: "http://localhost:65432/mcp", Config: Config{ClientID: "fixture-id"}, Store: FileStore{Root: t.TempDir()}}
	credential := Credential{
		Resource: client.Resource, Issuer: "http://localhost:65432/issuer", ClientID: client.Config.ClientID,
		ClientSecret: "synthetic-client-secret", AuthMethod: "client_secret_post",
		AccessToken: "fixture-access", RefreshToken: "fixture-refresh", Expiry: time.Now().Add(-time.Minute),
		TokenEndpoint: server.URL + "/token", RevocationEndpoint: server.URL + "/revoke",
	}
	if err := client.store().Save(client.Account(), credential); err != nil {
		t.Fatal(err)
	}
	if _, err := client.AccessToken(t.Context()); err == nil || !strings.Contains(err.Error(), "oauth.auth_server_metadata_url") {
		t.Errorf("refresh did not reject the stored endpoint: %v", err)
	}
	if err := client.Logout(t.Context()); err == nil {
		t.Error("logout did not report skipped remote revocation")
	}
	if _, err := client.store().Load(client.Account()); !errors.Is(err, ErrLoginRequired) {
		t.Errorf("logout left credentials in the store: %v", err)
	}
	if requests.Load() != 0 {
		t.Errorf("an unpinned endpoint received %d credential requests", requests.Load())
	}
}

func TestOAuthPinnedScopesDoNotAdoptServerCatalog(t *testing.T) {
	f := newOAuthFixture(t)
	empty := ""
	f.client.Config.Scopes = &empty
	flow, err := f.client.Begin(t.Context(), "http://localhost:12345/callback")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(flow.AuthorizationURL)
	if u.Query().Get("scope") != "offline_access" {
		t.Fatal("explicit empty scopes were replaced with resource or authorization-server scopes")
	}
	firstAccount := f.client.Account()
	scope := "read"
	f.client.Config.Scopes = &scope
	if f.client.Account() == firstAccount {
		t.Fatal("scope changes reused credentials for the previous authority")
	}
}

func TestOAuthRedirectAndErrorDiagnosticsDoNotLeakCredentials(t *testing.T) {
	var leaked atomic.Int32
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Add(1) }))
	defer attacker.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, attacker.URL, http.StatusFound) }))
	defer server.Close()
	c := &Client{Name: "redirect", Resource: server.URL, Headers: map[string]string{"X-Gateway": "private-gateway"}, Store: FileStore{Root: t.TempDir()}}
	if _, err := c.Begin(t.Context(), "http://127.0.0.1:12345/callback"); err == nil || leaked.Load() != 0 {
		t.Fatalf("discovery credential redirect: %v leaked=%d", err, leaked.Load())
	}
	for _, address := range []string{"http://external.invalid/oauth", "https://user:secret@example.com/oauth", "https://example.com/oauth#fragment"} {
		if _, err := validateURL(address); err == nil {
			t.Errorf("unsafe OAuth endpoint accepted: %s", address)
		}
	}
	response := httptest.NewRecorder()
	response.WriteHeader(401)
	fmt.Fprint(response, "private-token secret-value")
	if err := decodeDocument(response.Result(), new(any)); err == nil || strings.Contains(err.Error(), "private-token") {
		t.Fatalf("OAuth error echoed token body: %v", err)
	}
}

func TestOAuthLockWaitHonorsCancellation(t *testing.T) {
	f := newOAuthFixture(t)
	release, err := f.client.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := f.client.AccessToken(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("credential lock ignored cancellation: %v", err)
	}
}
