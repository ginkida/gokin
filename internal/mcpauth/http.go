package mcpauth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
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

func (c *Client) httpClient() *http.Client {
	client := http.Client{Timeout: 30 * time.Second}
	if c.HTTP != nil {
		client = *c.HTTP
	}
	if client.Timeout == 0 {
		client.Timeout = 30 * time.Second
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
	resp, err := c.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// net/http errors include full URLs. Discovery URLs and token responses
		// can contain credentials, so diagnostics deliberately omit their text.
		return nil, fmt.Errorf("OAuth HTTP request failed")
	}
	return resp, nil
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
