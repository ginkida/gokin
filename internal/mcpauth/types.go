// Package mcpauth implements user-authorized MCP OAuth without exposing
// credentials to the model, server configuration, or command output.
package mcpauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

var ErrLoginRequired = errors.New("MCP OAuth authentication required; run gokin mcp login <server>")
var ErrAuthorizationDeclined = errors.New("OAuth authorization was declined")

type Config struct {
	ClientID              string  `json:"clientId,omitempty" yaml:"client_id,omitempty"`
	CallbackPort          int     `json:"callbackPort,omitempty" yaml:"callback_port,omitempty"`
	Scopes                *string `json:"scopes,omitempty" yaml:"scopes,omitempty"`
	AuthServerMetadataURL string  `json:"authServerMetadataUrl,omitempty" yaml:"auth_server_metadata_url,omitempty"`
}

func (c Config) Clone() Config {
	if c.Scopes != nil {
		value := *c.Scopes
		c.Scopes = &value
	}
	return c
}

type Credential struct {
	Resource           string    `json:"resource"`
	Issuer             string    `json:"issuer"`
	TokenEndpoint      string    `json:"token_endpoint"`
	RevocationEndpoint string    `json:"revocation_endpoint,omitempty"`
	ClientID           string    `json:"client_id"`
	ClientSecret       string    `json:"client_secret,omitempty"`
	AuthMethod         string    `json:"auth_method"`
	AccessToken        string    `json:"access_token"`
	RefreshToken       string    `json:"refresh_token,omitempty"`
	Expiry             time.Time `json:"expiry,omitempty"`
	Scope              string    `json:"scope,omitempty"`
}

type Store interface {
	Load(key string) (Credential, error)
	Save(key string, value Credential) error
	Delete(key string) error
}

type Client struct {
	Name     string
	Resource string
	Config   Config
	Headers  map[string]string
	Store    Store
	HTTP     *http.Client
	// ClientSecret is supplied only by an explicit local credential-entry flow.
	ClientSecret string
	Guard        func(context.Context) error
}

func (c *Client) Account() string {
	data, _ := json.Marshal(struct {
		Name, Resource, ClientID, Metadata string
		Scopes                             *string
	}{c.Name, c.Resource, c.Config.ClientID, c.Config.AuthServerMetadataURL, c.Config.Scopes})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (c *Client) store() Store {
	if c.Store != nil {
		return c.Store
	}
	return DefaultStore{}
}

// HasCredentials checks local account metadata without prompting the system
// keychain. Ordinary unauthenticated MCP connections must stay noninteractive.
func (c *Client) HasCredentials() bool {
	if store, ok := c.store().(interface{ HasCredentials(string) bool }); ok {
		return store.HasCredentials(c.Account())
	}
	_, err := c.store().Load(c.Account())
	return err == nil
}

func (c *Client) Status() string {
	value, err := c.store().Load(c.Account())
	if err != nil {
		return "signed out (or credential store unavailable)"
	}
	if !value.Expiry.IsZero() && time.Until(value.Expiry) <= 30*time.Second {
		if value.RefreshToken != "" {
			return "signed in; access token needs refresh on next connection"
		}
		return "access token expired; sign in again"
	}
	return "signed in"
}

// All transports for one credential share a refresh lock. Entries are keyed
// by configured server identities, never by untrusted incoming event data.
var credentialLocks sync.Map

func (c *Client) lock(ctx context.Context) (func(), error) {
	value, _ := credentialLocks.LoadOrStore(c.Account(), make(chan struct{}, 1))
	gate := value.(chan struct{})
	select {
	case gate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release := func() {}
	if store, ok := c.store().(interface {
		Acquire(context.Context, string) (func(), error)
	}); ok {
		var err error
		release, err = store.Acquire(ctx, c.Account())
		if err != nil {
			<-gate
			return nil, err
		}
	}
	return func() { release(); <-gate }, nil
}

func (c *Client) AccessToken(ctx context.Context) (string, error) {
	return c.accessToken(ctx, "")
}

// LoginBinding identifies a local sign-in generation without reading a token
// or prompting the system keychain. Token refresh keeps this binding; a new
// sign-in or logout changes it. Remote task handles must not cross that boundary.
func (c *Client) LoginBinding(ctx context.Context) (string, error) {
	unlock, err := c.lock(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if c.Guard != nil {
		if err := c.Guard(ctx); err != nil {
			return "", err
		}
	}
	return c.loginBindingLocked()
}

func (c *Client) loginBindingLocked() (string, error) {
	versions, ok := c.store().(interface{ Generation(string) (string, error) })
	if !ok {
		return "", fmt.Errorf("OAuth credential store cannot bind remote tasks to a sign-in")
	}
	version, err := versions.Generation(c.Account())
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(c.Account() + "\x00" + version))
	return hex.EncodeToString(digest[:]), nil
}

// AccessTokenForLogin validates the generation while holding the same lease
// used for token refresh and logout, so a newly signed-in account cannot supply
// credentials for an older account's task query, input update or cancellation.
func (c *Client) AccessTokenForLogin(ctx context.Context, binding string) (string, error) {
	if binding == "" {
		return "", fmt.Errorf("OAuth sign-in binding is required")
	}
	return c.accessToken(ctx, binding)
}

func (c *Client) accessToken(ctx context.Context, binding string) (string, error) {
	unlock, err := c.lock(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if c.Guard != nil {
		if err := c.Guard(ctx); err != nil {
			return "", err
		}
	}
	if binding != "" {
		current, err := c.loginBindingLocked()
		if err != nil {
			return "", err
		}
		if current != binding {
			return "", fmt.Errorf("OAuth sign-in changed; original remote task outcome is unknown")
		}
	}
	value, err := c.store().Load(c.Account())
	if err != nil {
		return "", err
	}
	if value.Resource != c.Resource || !validBearer(value.AccessToken) || c.Config.ClientID != "" && value.ClientID != c.Config.ClientID {
		return "", ErrLoginRequired
	}
	if value.Expiry.IsZero() || time.Until(value.Expiry) > 30*time.Second {
		return value.AccessToken, nil
	}
	if value.RefreshToken == "" {
		return "", ErrLoginRequired
	}
	updated, err := c.refresh(ctx, value)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if c.Guard != nil {
		if err := c.Guard(ctx); err != nil {
			return "", err
		}
	}
	if err := c.store().Save(c.Account(), updated); err != nil {
		return "", err
	}
	return updated.AccessToken, nil
}
