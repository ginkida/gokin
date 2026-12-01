package mcpauth

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type Flow struct {
	AuthorizationURL string
	RedirectURI      string
	client           *Client
	credential       Credential
	verifier, state  string
	mu               sync.Mutex
	used             bool
}

func randomValue() (string, error) {
	data := make([]byte, 32)
	if _, err := rand.Read(data); err != nil {
		return "", fmt.Errorf("could not generate OAuth proof")
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func (c *Client) Begin(ctx context.Context, redirectURI string) (*Flow, error) {
	if c.Guard != nil {
		if err := c.Guard(ctx); err != nil {
			return nil, err
		}
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if _, err := resolveRedirect(redirectURI); err != nil {
		return nil, err
	}
	m, scope, err := c.discover(ctx)
	if err != nil {
		return nil, err
	}
	registration := Credential{Resource: c.Resource, Issuer: m.Issuer, TokenEndpoint: m.TokenEndpoint, RevocationEndpoint: m.RevocationEndpoint, ClientID: c.Config.ClientID, ClientSecret: c.ClientSecret, AuthMethod: "none", Scope: scope}
	stored, err := c.store().Load(c.Account())
	if err != nil && !errors.Is(err, ErrLoginRequired) {
		return nil, err
	}
	if err == nil && stored.Resource == c.Resource && stored.Issuer == m.Issuer && (registration.ClientID == "" || registration.ClientID == stored.ClientID) {
		registration.ClientID = stored.ClientID
		if registration.ClientSecret == "" {
			registration.ClientSecret = stored.ClientSecret
		}
		registration.AuthMethod = stored.AuthMethod
	}
	endpoints := []string{m.Issuer, m.AuthorizationEndpoint, m.TokenEndpoint}
	if m.RevocationEndpoint != "" {
		endpoints = append(endpoints, m.RevocationEndpoint)
	}
	if err := c.checkConfidentialEndpoints(registration.ClientSecret, endpoints...); err != nil {
		return nil, err
	}
	if registration.ClientID == "" {
		if m.RegistrationEndpoint == "" {
			return nil, fmt.Errorf("OAuth server requires a pre-registered client ID; configure oauth.clientId")
		}
		payload, _ := json.Marshal(map[string]any{"client_name": "Gokin", "redirect_uris": []string{redirectURI}, "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}, "token_endpoint_auth_method": "none"})
		response, err := c.request(ctx, http.MethodPost, m.RegistrationEndpoint, bytes.NewReader(payload), "application/json")
		if err != nil {
			return nil, err
		}
		var result struct {
			ClientID     string `json:"client_id"`
			ClientSecret string `json:"client_secret"`
			AuthMethod   string `json:"token_endpoint_auth_method"`
		}
		if err := decodeDocument(response, &result); err != nil {
			return nil, err
		}
		if result.ClientID == "" || len(result.ClientID) > 4096 {
			return nil, fmt.Errorf("OAuth registration returned no usable client ID")
		}
		registration.ClientID, registration.ClientSecret, registration.AuthMethod = result.ClientID, result.ClientSecret, result.AuthMethod
	}
	if registration.AuthMethod == "" || registration.AuthMethod == "none" && registration.ClientSecret != "" {
		registration.AuthMethod = "none"
		if registration.ClientSecret != "" {
			registration.AuthMethod = "client_secret_basic"
			if len(m.AuthMethods) > 0 && !contains(m.AuthMethods, "client_secret_basic") && contains(m.AuthMethods, "client_secret_post") {
				registration.AuthMethod = "client_secret_post"
			}
		}
	}
	if registration.AuthMethod != "none" && registration.AuthMethod != "client_secret_basic" && registration.AuthMethod != "client_secret_post" {
		return nil, fmt.Errorf("unsupported OAuth client authentication method")
	}
	if len(m.AuthMethods) > 0 && !contains(m.AuthMethods, registration.AuthMethod) {
		return nil, fmt.Errorf("OAuth server does not support the configured client authentication method")
	}
	state, err := randomValue()
	if err != nil {
		return nil, err
	}
	if versions, ok := c.store().(interface{ StartLogin(string, string) error }); ok {
		unlock, err := c.lock(ctx)
		if err != nil {
			return nil, err
		}
		err = versions.StartLogin(c.Account(), state)
		unlock()
		if err != nil {
			return nil, err
		}
	}
	verifier, err := randomValue()
	if err != nil {
		return nil, err
	}
	challenge := sha256.Sum256([]byte(verifier))
	authorize, _ := url.Parse(m.AuthorizationEndpoint)
	query := authorize.Query()
	query.Set("response_type", "code")
	query.Set("client_id", registration.ClientID)
	query.Set("redirect_uri", redirectURI)
	query.Set("state", state)
	query.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	query.Set("code_challenge_method", "S256")
	query.Set("resource", c.Resource)
	if scope != "" {
		query.Set("scope", scope)
	}
	authorize.RawQuery = query.Encode()
	return &Flow{AuthorizationURL: authorize.String(), RedirectURI: redirectURI, client: c, credential: registration, verifier: verifier, state: state}, nil
}

func (f *Flow) CallbackCode(callback string) (string, error) {
	u, err := url.Parse(callback)
	expected, _ := url.Parse(f.RedirectURI)
	if err != nil || u.Scheme != expected.Scheme || u.Host != expected.Host || u.Path != expected.Path || u.User != nil || u.Fragment != "" {
		return "", fmt.Errorf("OAuth callback URL does not match the requested redirect")
	}
	values, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(values["state"]) != 1 || !hmac.Equal([]byte(values.Get("state")), []byte(f.state)) {
		return "", fmt.Errorf("OAuth callback state mismatch")
	}
	if values.Get("error") != "" {
		return "", ErrAuthorizationDeclined
	}
	if len(values["code"]) != 1 || values.Get("code") == "" || len(values.Get("code")) > 16<<10 {
		return "", fmt.Errorf("OAuth callback has no usable authorization code")
	}
	return values.Get("code"), nil
}

func (f *Flow) Complete(ctx context.Context, callback string) error {
	code, err := f.CallbackCode(callback)
	if err != nil {
		return err
	}
	f.mu.Lock()
	if f.used {
		f.mu.Unlock()
		return fmt.Errorf("OAuth authorization code was already consumed; start a new sign-in")
	}
	f.used = true
	f.mu.Unlock()
	values := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {f.RedirectURI}, "code_verifier": {f.verifier}, "resource": {f.client.Resource}}
	unlock, err := f.client.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if versions, ok := f.client.store().(interface{ Generation(string) (string, error) }); ok {
		version, err := versions.Generation(f.client.Account())
		if err != nil {
			return err
		}
		if version != f.state {
			return fmt.Errorf("OAuth sign-in was replaced or cancelled; start a new sign-in")
		}
	}
	credential, err := f.client.tokenRequest(ctx, f.credential, values)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.client.Guard != nil {
		if err := f.client.Guard(ctx); err != nil {
			return err
		}
	}
	// Hold the credential lease through issuance and persistence. A concurrent
	// logout then deletes this result rather than being overwritten by it.
	return f.client.store().Save(f.client.Account(), credential)
}

func (c *Client) refresh(ctx context.Context, old Credential) (Credential, error) {
	return c.tokenRequest(ctx, old, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {old.RefreshToken}, "resource": {c.Resource}})
}

func (c *Client) tokenRequest(ctx context.Context, credential Credential, values url.Values) (Credential, error) {
	if c.Guard != nil {
		if err := c.Guard(ctx); err != nil {
			return Credential{}, err
		}
	}
	if _, err := validateURL(credential.TokenEndpoint); err != nil {
		return Credential{}, err
	}
	if err := c.checkConfidentialEndpoints(credential.ClientSecret, credential.Issuer, credential.TokenEndpoint); err != nil {
		return Credential{}, err
	}
	values.Set("client_id", credential.ClientID)
	if credential.AuthMethod == "client_secret_post" {
		values.Set("client_secret", credential.ClientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, credential.TokenEndpoint, strings.NewReader(values.Encode()))
	if err != nil {
		return Credential{}, fmt.Errorf("invalid OAuth token request")
	}
	if credential.AuthMethod == "client_secret_basic" {
		req.SetBasicAuth(url.QueryEscape(credential.ClientID), url.QueryEscape(credential.ClientSecret))
	}
	resource, _ := url.Parse(c.Resource)
	if sameOrigin(resource, req.URL) {
		for name, value := range c.Headers {
			if !strings.EqualFold(name, "Authorization") {
				req.Header.Set(name, value)
			}
		}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	response, err := c.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return Credential{}, ctx.Err()
		}
		return Credential{}, fmt.Errorf("OAuth token request failed")
	}
	var token struct {
		Access  string      `json:"access_token"`
		Refresh string      `json:"refresh_token"`
		Type    string      `json:"token_type"`
		Expiry  json.Number `json:"expires_in"`
		Scope   string      `json:"scope"`
	}
	if err := decodeDocument(response, &token); err != nil {
		return Credential{}, err
	}
	if !strings.EqualFold(token.Type, "Bearer") || !validBearer(token.Access) || len(token.Refresh) > 64<<10 {
		return Credential{}, fmt.Errorf("OAuth server returned an invalid bearer token")
	}
	credential.AccessToken = token.Access
	if token.Refresh != "" {
		credential.RefreshToken = token.Refresh
	}
	if token.Scope != "" {
		credential.Scope = token.Scope
	}
	credential.Expiry = time.Time{}
	if token.Expiry != "" {
		seconds, err := token.Expiry.Int64()
		if err != nil || seconds <= 0 || seconds > int64((1<<63-1)/time.Second) {
			return Credential{}, fmt.Errorf("OAuth server returned an invalid token lifetime")
		}
		credential.Expiry = time.Now().Add(time.Duration(seconds) * time.Second)
	}
	return credential, nil
}

func validBearer(token string) bool {
	if token == "" || len(token) > 64<<10 {
		return false
	}
	for _, r := range token {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

func (c *Client) Logout(ctx context.Context) error {
	unlock, lockErr := c.lock(ctx)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()
	value, err := c.store().Load(c.Account())
	var revokeErr error
	if err != nil && !errors.Is(err, ErrLoginRequired) {
		revokeErr = err
	}
	if err == nil && value.RevocationEndpoint != "" {
		for _, token := range []string{value.RefreshToken, value.AccessToken} {
			if token == "" {
				continue
			}
			values := url.Values{"token": {token}, "client_id": {value.ClientID}}
			// Revocation uses the same client authentication as the token endpoint.
			if value.AuthMethod == "client_secret_post" {
				values.Set("client_secret", value.ClientSecret)
			}
			if err := c.revoke(ctx, value, values); err != nil {
				revokeErr = err
			}
		}
	}
	if err := c.store().Delete(c.Account()); err != nil {
		return err
	}
	if revokeErr != nil {
		return fmt.Errorf("local MCP credentials removed, but remote token revocation failed")
	}
	return nil
}

func (c *Client) revoke(ctx context.Context, value Credential, values url.Values) error {
	if c.Guard != nil {
		if err := c.Guard(ctx); err != nil {
			return err
		}
	}
	if _, err := validateURL(value.RevocationEndpoint); err != nil {
		return err
	}
	if err := c.checkConfidentialEndpoints(value.ClientSecret, value.Issuer, value.RevocationEndpoint); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, value.RevocationEndpoint, strings.NewReader(values.Encode()))
	if err != nil {
		return fmt.Errorf("invalid OAuth revocation request")
	}
	if value.AuthMethod == "client_secret_basic" {
		req.SetBasicAuth(url.QueryEscape(value.ClientID), url.QueryEscape(value.ClientSecret))
	}
	resource, _ := url.Parse(c.Resource)
	if resource != nil && sameOrigin(resource, req.URL) {
		for name, header := range c.Headers {
			if !strings.EqualFold(name, "Authorization") {
				req.Header.Set(name, header)
			}
		}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("OAuth revocation request failed")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("OAuth revocation endpoint returned HTTP %d", response.StatusCode)
	}
	return nil
}
