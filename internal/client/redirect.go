package client

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// sameServerRedirects keeps credentials, prompts and tool results on the
// configured server. Go drops only Authorization on a cross-host redirect:
// x-api-key and a 307/308 body would follow it to any host.
func sameServerRedirects(base *url.URL) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		sameScheme := strings.EqualFold(req.URL.Scheme, base.Scheme) ||
			strings.EqualFold(base.Scheme, "http") && strings.EqualFold(req.URL.Scheme, "https")
		if !sameScheme || !strings.EqualFold(req.URL.Host, base.Host) {
			return &TerminalProviderError{
				Code:    "cross_server_redirect",
				Message: fmt.Sprintf("redirect from %s to another server (%s) was refused; check the provider base URL", base.Host, req.URL.Host),
			}
		}
		if len(via) >= 10 {
			return &TerminalProviderError{Code: "too_many_redirects", Message: fmt.Sprintf("too many redirects from %s", base.Host)}
		}
		return nil
	}
}
