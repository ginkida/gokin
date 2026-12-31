package mcpauth

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type metadata struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	RegistrationEndpoint  string   `json:"registration_endpoint"`
	RevocationEndpoint    string   `json:"revocation_endpoint"`
	ChallengeMethods      []string `json:"code_challenge_methods_supported"`
	Scopes                []string `json:"scopes_supported"`
	AuthMethods           []string `json:"token_endpoint_auth_methods_supported"`
}

type resourceMetadata struct {
	Resource string   `json:"resource"`
	Servers  []string `json:"authorization_servers"`
	Scopes   []string `json:"scopes_supported"`
}

// BearerChallenge parses quoted commas and quoted-pair escapes instead of
// splitting authentication challenges at every comma.
func BearerChallenge(values []string) map[string]string {
	for _, value := range values {
		var fields []string
		start := 0
		quoted, escaped := false, false
		for i, r := range value {
			if escaped {
				escaped = false
				continue
			}
			if quoted && r == '\\' {
				escaped = true
				continue
			}
			if r == '"' {
				quoted = !quoted
			}
			if r == ',' && !quoted {
				fields = append(fields, value[start:i])
				start = i + 1
			}
		}
		fields = append(fields, value[start:])
		result := map[string]string{}
		inBearer := false
		for _, field := range fields {
			field = strings.TrimSpace(field)
			if len(field) >= 7 && strings.EqualFold(field[:7], "Bearer ") {
				inBearer = true
				field = strings.TrimSpace(field[7:])
			}
			if !inBearer {
				continue
			}
			key, raw, ok := strings.Cut(field, "=")
			if !ok || strings.ContainsAny(strings.TrimSpace(key), " \t") {
				break
			}
			raw = strings.TrimSpace(raw)
			if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
				var decoded strings.Builder
				for i := 1; i < len(raw)-1; i++ {
					if raw[i] == '\\' && i+1 < len(raw)-1 {
						i++
					}
					decoded.WriteByte(raw[i])
				}
				raw = decoded.String()
			}
			result[strings.ToLower(strings.TrimSpace(key))] = raw
		}
		if inBearer {
			return result
		}
	}
	return map[string]string{}
}

func metadataAddresses(issuer string) ([]string, error) {
	u, err := validateURL(issuer)
	if err != nil || u.RawQuery != "" {
		return nil, fmt.Errorf("invalid OAuth issuer")
	}
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	origin := u.Scheme + "://" + u.Host
	addresses := []string{origin + "/.well-known/oauth-authorization-server" + path, origin + "/.well-known/openid-configuration" + path}
	if path != "" {
		addresses = append(addresses, origin+path+"/.well-known/openid-configuration")
	}
	return addresses, nil
}

func (c *Client) discover(ctx context.Context) (metadata, string, error) {
	var m metadata
	if c.Config.AuthServerMetadataURL != "" {
		if _, err := c.getJSON(ctx, c.Config.AuthServerMetadataURL, &m); err != nil {
			return m, "", err
		}
		return c.checkMetadata(m, strings.Join(m.Scopes, " "))
	}
	resource, err := validateURL(c.Resource)
	if err != nil {
		return m, "", err
	}
	// Probe only the configured resource, with its explicitly configured gateway
	// headers. The authorization header is reserved for the eventual OAuth token.
	response, err := c.request(ctx, http.MethodGet, c.Resource, nil, "")
	if err != nil {
		return m, "", err
	}
	challenge := BearerChallenge(response.Header.Values("WWW-Authenticate"))
	response.Body.Close()
	metadataURL := challenge["resource_metadata"]
	var addresses []string
	if metadataURL != "" {
		addresses = []string{metadataURL}
	} else {
		origin := resource.Scheme + "://" + resource.Host
		path := strings.TrimSuffix(resource.EscapedPath(), "/")
		if path != "" {
			addresses = append(addresses, origin+"/.well-known/oauth-protected-resource"+path)
		}
		addresses = append(addresses, origin+"/.well-known/oauth-protected-resource")
	}
	var protected resourceMetadata
	found := false
	for _, address := range addresses {
		status, err := c.getJSON(ctx, address, &protected)
		if err == nil {
			found = true
			break
		}
		if metadataURL != "" || status != 404 && status != 405 {
			return m, "", err
		}
	}
	issuer := resource.Scheme + "://" + resource.Host
	if found {
		u, err := validateURL(protected.Resource)
		if err != nil || !sameOrigin(u, resource) || !(u.Path == resource.Path || strings.HasPrefix(resource.Path, strings.TrimSuffix(u.Path, "/")+"/")) || u.RawQuery != "" && u.RawQuery != resource.RawQuery {
			return m, "", fmt.Errorf("OAuth protected resource metadata does not match the configured server")
		}
		if len(protected.Servers) == 0 || len(protected.Servers) > 16 {
			return m, "", fmt.Errorf("OAuth resource metadata has no usable authorization server")
		}
		issuer = protected.Servers[0]
	}
	metadataURLs, err := metadataAddresses(issuer)
	if err != nil {
		return m, "", err
	}
	var lastErr error
	for _, address := range metadataURLs {
		m = metadata{}
		status, err := c.getJSON(ctx, address, &m)
		if err != nil {
			lastErr = err
			if status != 404 && status != 405 {
				return m, "", err
			}
			continue
		}
		if m.Issuer != issuer {
			return m, "", fmt.Errorf("OAuth issuer does not match discovered authorization server")
		}
		scope := challenge["scope"]
		if scope == "" {
			scope = strings.Join(protected.Scopes, " ")
		}
		return c.checkMetadata(m, scope)
	}
	return m, "", fmt.Errorf("OAuth metadata discovery failed: %w", lastErr)
}

func (c *Client) checkMetadata(m metadata, scope string) (metadata, string, error) {
	endpoints := []string{m.Issuer, m.AuthorizationEndpoint, m.TokenEndpoint}
	for _, address := range []string{m.RegistrationEndpoint, m.RevocationEndpoint} {
		if address != "" {
			endpoints = append(endpoints, address)
		}
	}
	for _, address := range endpoints {
		endpoint, err := validateURL(address)
		if err != nil {
			return m, "", err
		}
		// The browser, not this client, opens the authorization endpoint.
		if _, err := c.checkEndpoint(endpoint); err != nil {
			return m, "", err
		}
	}
	if !contains(m.ChallengeMethods, "S256") {
		return m, "", fmt.Errorf("OAuth server does not advertise PKCE S256 support")
	}
	if c.Config.Scopes != nil {
		scope = *c.Config.Scopes
	}
	parts := strings.Fields(scope)
	if contains(m.Scopes, "offline_access") && !contains(parts, "offline_access") {
		parts = append(parts, "offline_access")
	}
	return m, strings.Join(parts, " "), nil
}

// A configured client secret is trusted only for the resource origin or for
// authorization server metadata the user explicitly selected.
func (c *Client) checkConfidentialEndpoints(secret string, addresses ...string) error {
	if secret == "" || c.Config.ClientID == "" || c.Config.AuthServerMetadataURL != "" {
		return nil
	}
	resource, err := validateURL(c.Resource)
	if err != nil {
		return err
	}
	for _, address := range addresses {
		endpoint, err := validateURL(address)
		if err != nil || !sameOrigin(endpoint, resource) {
			return fmt.Errorf("a pre-registered OAuth client secret requires oauth.auth_server_metadata_url for cross-origin discovery")
		}
	}
	return nil
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func CanonicalResource(address string) (string, error) {
	u, err := validateURL(address)
	if err != nil {
		return "", err
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	if u.Path == "/" {
		u.Path = ""
	}
	return u.String(), nil
}

func (c *Client) Validate() error {
	if c.ClientSecret != "" && c.Config.ClientID == "" {
		return fmt.Errorf("OAuth client secret requires a pre-registered client ID")
	}
	if len(c.ClientSecret) > 64<<10 {
		return fmt.Errorf("OAuth client secret exceeds size limit")
	}
	if c.Config.CallbackPort < 0 || c.Config.CallbackPort > 65535 {
		return fmt.Errorf("OAuth callback port must be between 0 and 65535")
	}
	if len(c.Config.ClientID) > 4096 || strings.ContainsAny(c.Config.ClientID, "\x00\r\n") {
		return fmt.Errorf("invalid OAuth client ID")
	}
	if c.Config.Scopes != nil && (len(*c.Config.Scopes) > 16<<10 || strings.ContainsAny(*c.Config.Scopes, "\x00\r\n")) {
		return fmt.Errorf("invalid OAuth scope configuration")
	}
	if c.Config.AuthServerMetadataURL != "" {
		if len(c.Config.AuthServerMetadataURL) > 16<<10 {
			return fmt.Errorf("OAuth metadata URL exceeds size limit")
		}
		if _, err := validateURL(c.Config.AuthServerMetadataURL); err != nil {
			return err
		}
	}
	if _, err := CanonicalResource(c.Resource); err != nil {
		return err
	}
	for name := range c.Headers {
		if strings.EqualFold(name, "Authorization") {
			return fmt.Errorf("configured Authorization header takes precedence; remove it before OAuth sign-in")
		}
	}
	return nil
}

// ResolveRedirect rejects userinfo, fragments, non-loopback callbacks and
// duplicate query parameters before any authorization code can be redeemed.
func resolveRedirect(address string) (*url.URL, error) {
	u, err := validateURL(address)
	if err != nil || u.Scheme != "http" || u.RawQuery != "" || u.Port() == "" {
		return nil, fmt.Errorf("OAuth callback must be an HTTP loopback URL with an explicit port")
	}
	return u, nil
}
