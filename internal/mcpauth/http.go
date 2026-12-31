package mcpauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"gokin/internal/security"
)

func validateURL(address string) (*url.URL, error) {
	u, err := url.Parse(address)
	if err == nil {
		u.Scheme = strings.ToLower(u.Scheme)
	}
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("OAuth endpoint must be an absolute HTTPS URL")
	}
	if u.Scheme == "http" && !strings.EqualFold(u.Hostname(), "localhost") && !net.ParseIP(u.Hostname()).IsLoopback() {
		return nil, fmt.Errorf("OAuth HTTP endpoints are restricted to loopback hosts")
	}
	return u, nil
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

// resolveHost is a variable so that tests never ask a real name server.
var resolveHost = net.DefaultResolver.LookupIPAddr

func isLocalHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	ip := net.ParseIP(host)
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || ip != nil && !security.DefaultIPValidator.ValidateIP(ip).Valid
}

func localEndpointError(host string) error {
	return fmt.Errorf("the MCP server's OAuth metadata points to %s, a local or private address, and was refused; if this is your authorization server, set oauth.auth_server_metadata_url", host)
}

// checkEndpoint keeps a public MCP server from steering sign-in requests to
// this machine or its network through the metadata it supplies. Its own origin,
// a server that is local itself and metadata the user selected are exempt.
func (c *Client) checkEndpoint(endpoint *url.URL) (exempt bool, err error) {
	resource, err := url.Parse(c.Resource)
	if err != nil {
		return false, fmt.Errorf("invalid OAuth resource")
	}
	if c.Config.AuthServerMetadataURL != "" || sameOrigin(resource, endpoint) || isLocalHost(resource.Hostname()) {
		return true, nil
	}
	if isLocalHost(endpoint.Hostname()) {
		return false, localEndpointError(endpoint.Host)
	}
	return false, nil
}

// resourceIsInternal recognizes a server on a private network known by name;
// its authorization server is usually there too. Names decide only about other
// names: checkEndpoint has already refused literal local addresses.
func (c *Client) resourceIsInternal(ctx context.Context) bool {
	resource, err := url.Parse(c.Resource)
	if err != nil {
		return false
	}
	addresses, err := resolveHost(ctx, resource.Hostname())
	return err == nil && len(addresses) > 0 && !slices.ContainsFunc(addresses, func(address net.IPAddr) bool {
		return security.DefaultIPValidator.ValidateIP(address.IP).Valid
	})
}

// do sends an OAuth request. net/http errors include full URLs, and discovery
// URLs and token responses can contain credentials, so a failure is reported
// under the given text only.
func (c *Client) do(req *http.Request, failure string) (*http.Response, error) {
	exempt, err := c.checkEndpoint(req.URL)
	if err != nil {
		return nil, err
	}
	guarded := !exempt && !c.resourceIsInternal(req.Context())
	response, err := c.httpClient(guarded).Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		if guarded && strings.Contains(err.Error(), "SSRF protection") {
			return nil, localEndpointError(req.URL.Host)
		}
		return nil, errors.New(failure)
	}
	return response, nil
}

// httpClient checks the address actually dialed when guarded, as web_fetch
// does: a public name can resolve to a local address.
func (c *Client) httpClient(guarded bool) *http.Client {
	client := http.Client{Timeout: 30 * time.Second}
	if c.HTTP != nil {
		client = *c.HTTP
	}
	if client.Timeout == 0 {
		client.Timeout = 30 * time.Second
	}
	if guarded {
		client = *security.WithSSRFRedirectProtection(&client)
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 || !sameOrigin(req.URL, via[0].URL) {
			return fmt.Errorf("OAuth redirect changed origin; credentials were not forwarded")
		}
		return nil
	}
	return &client
}

func (c *Client) request(ctx context.Context, method, address string, body io.Reader, contentType string) (*http.Response, error) {
	if c.Guard != nil {
		if err := c.Guard(ctx); err != nil {
			return nil, err
		}
	}
	endpoint, err := validateURL(address)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return nil, fmt.Errorf("invalid OAuth request")
	}
	resource, _ := url.Parse(c.Resource)
	if resource != nil && sameOrigin(resource, endpoint) {
		for name, value := range c.Headers {
			if !strings.EqualFold(name, "Authorization") {
				req.Header.Set(name, value)
			}
		}
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	return c.do(req, "OAuth HTTP request failed")
}

func decodeDocument(response *http.Response, out any) error {
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("OAuth endpoint returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxDocumentBytes+1))
	if err != nil {
		return fmt.Errorf("could not read OAuth response")
	}
	if len(data) > maxDocumentBytes {
		return fmt.Errorf("OAuth response exceeds size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("invalid OAuth JSON response")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("invalid trailing OAuth response data")
	}
	return nil
}

func (c *Client) getJSON(ctx context.Context, address string, out any) (int, error) {
	response, err := c.request(ctx, http.MethodGet, address, nil, "")
	if err != nil {
		return 0, err
	}
	status := response.StatusCode
	return status, decodeDocument(response, out)
}
