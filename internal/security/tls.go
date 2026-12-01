package security

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/idna"
)

// TLSVersion represents a TLS protocol version
type TLSVersion string

const (
	// TLSVersionAuto lets the Go standard library decide (currently TLS 1.2+)
	TLSVersionAuto TLSVersion = "auto"
	// TLSVersion12 forces TLS 1.2
	TLSVersion12 TLSVersion = "1.2"
	// TLSVersion13 forces TLS 1.3
	TLSVersion13 TLSVersion = "1.3"
)

// TLSConfig holds TLS configuration for HTTP clients
type TLSConfig struct {
	// MinVersion is the minimum TLS version to use
	MinVersion TLSVersion
	// MaxVersion is the maximum TLS version to use
	MaxVersion TLSVersion
	// InsecureSkipVerify controls certificate verification (default: false)
	// WARNING: Only set to true for testing with self-signed certs
	InsecureSkipVerify bool
	// HandshakeTimeout is the timeout for TLS handshake
	HandshakeTimeout time.Duration
}

// DefaultTLSConfig returns the default secure TLS configuration
func DefaultTLSConfig() TLSConfig {
	return TLSConfig{
		MinVersion:         TLSVersion12, // Require TLS 1.2 minimum
		MaxVersion:         TLSVersion13, // Allow up to TLS 1.3
		InsecureSkipVerify: false,        // Always verify certificates
		HandshakeTimeout:   10 * time.Second,
	}
}

// IsProductionMode checks if the application is running in production mode.
// It checks common environment variables used to indicate production.
func IsProductionMode() bool {
	env := strings.ToLower(os.Getenv("GO_ENV"))
	if env == "production" || env == "prod" {
		return true
	}

	env = strings.ToLower(os.Getenv("APP_ENV"))
	if env == "production" || env == "prod" {
		return true
	}

	env = strings.ToLower(os.Getenv("NODE_ENV"))
	if env == "production" {
		return true
	}

	env = strings.ToLower(os.Getenv("ENVIRONMENT"))
	if env == "production" || env == "prod" {
		return true
	}

	// Check for explicit production flag
	if os.Getenv("PRODUCTION") == "1" || strings.ToLower(os.Getenv("PRODUCTION")) == "true" {
		return true
	}

	return false
}

// CreateTLSConfig creates a crypto/tls.Config from TLSConfig
func CreateTLSConfig(cfg TLSConfig) (*tls.Config, error) {
	// Block InsecureSkipVerify in production mode
	if cfg.InsecureSkipVerify {
		if IsProductionMode() {
			return nil, fmt.Errorf("InsecureSkipVerify is not allowed in production mode. " +
				"Set GO_ENV, APP_ENV, or ENVIRONMENT to a non-production value to allow insecure TLS")
		}
		// Warn about insecure configuration in non-production
		fmt.Fprintf(os.Stderr, "WARNING: InsecureSkipVerify is enabled - TLS certificates will not be verified!\n")
		fmt.Fprintf(os.Stderr, "WARNING: This is only acceptable for development/testing with self-signed certificates.\n")
	}

	tlsCfg := &tls.Config{
		InsecureSkipVerify: cfg.InsecureSkipVerify,
		MinVersion:         parseTLSVersion(cfg.MinVersion),
		MaxVersion:         parseTLSVersion(cfg.MaxVersion),
	}

	// Validate TLS version configuration (0 = Go default, which is TLS 1.2+)
	if tlsCfg.MinVersion != 0 && tlsCfg.MinVersion < tls.VersionTLS12 {
		return nil, fmt.Errorf("minimum TLS version must be at least 1.2")
	}

	if tlsCfg.MaxVersion > tls.VersionTLS13 {
		return nil, fmt.Errorf("maximum TLS version must be at most 1.3")
	}

	if tlsCfg.MinVersion != 0 && tlsCfg.MaxVersion != 0 && tlsCfg.MinVersion > tlsCfg.MaxVersion {
		return nil, fmt.Errorf("minimum TLS version cannot be greater than maximum")
	}

	// Use sensible cipher suites
	tlsCfg.CipherSuites = []uint16{
		tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_AES_128_GCM_SHA256,       // TLS 1.3
		tls.TLS_AES_256_GCM_SHA384,       // TLS 1.3
		tls.TLS_CHACHA20_POLY1305_SHA256, // TLS 1.3
	}

	return tlsCfg, nil
}

// parseTLSVersion converts a TLSVersion string to uint16
func parseTLSVersion(version TLSVersion) uint16 {
	switch version {
	case TLSVersion12:
		return tls.VersionTLS12
	case TLSVersion13:
		return tls.VersionTLS13
	case TLSVersionAuto:
		// Return 0 to let Go's default behavior determine the version
		// Go 1.13+ defaults to TLS 1.2+
		return 0
	default:
		// Default to TLS 1.2 for security
		return tls.VersionTLS12
	}
}

// CreateSecureHTTPClient creates an HTTP client with secure TLS configuration
func CreateSecureHTTPClient(cfg TLSConfig, timeout time.Duration) (*http.Client, error) {
	// Create TLS configuration
	tlsCfg, err := CreateTLSConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create TLS config: %w", err)
	}

	// Determine TLS handshake timeout
	tlsHandshakeTimeout := cfg.HandshakeTimeout
	if tlsHandshakeTimeout == 0 {
		tlsHandshakeTimeout = 10 * time.Second
	}

	// Create HTTP transport with TLS configuration.
	// Mirrors http.DefaultTransport but with custom TLS and ResponseHeaderTimeout.
	//
	// Use ResponseHeaderTimeout instead of http.Client.Timeout:
	// Client.Timeout covers the ENTIRE transaction (connect → headers → body read),
	// which kills SSE streaming that can last minutes. ResponseHeaderTimeout only
	// limits the time waiting for the first response header — once headers arrive,
	// the body (SSE stream) can be read indefinitely.
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   tlsHandshakeTimeout,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: 1 * time.Second,
	}

	// Configure dialer with timeout and keep-alive
	transport.DialContext = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext

	// Create HTTP client
	// Note: Client.Timeout is intentionally NOT set — it would kill SSE streaming.
	// Timeout is enforced via Transport.ResponseHeaderTimeout (connect → first header)
	// and StreamIdleTimeout (pauses between SSE chunks) at the application level.
	client := &http.Client{
		Transport: transport,
	}

	return client, nil
}

// CreateDefaultHTTPClient creates an HTTP client with default secure settings
func CreateDefaultHTTPClient() (*http.Client, error) {
	cfg := DefaultTLSConfig()
	return CreateSecureHTTPClient(cfg, 30*time.Second)
}

// WithSSRFRedirectProtection wraps an http.Client so that it cannot reach
// internal addresses:
//
//   - every redirect target is re-validated before it is followed, and
//   - every connection is checked against the address actually dialed.
//
// The dial-time check closes the DNS-rebinding gap: ValidateURLForSSRF judges
// one DNS answer, the transport resolves again when it connects, and a name
// with a short TTL can answer a public address first and 127.0.0.1 second.
//
// A configured HTTP(S)_PROXY is exempt: the transport dials the proxy, which
// is commonly a local process on 127.0.0.1, and the proxy then makes the
// target connection itself, out of this process's sight. Behind a proxy the
// URL pre-check is therefore the only defence, and a proxy that resolves names
// itself can still reach what its own resolver returns.
//
// The guard covers *http.Transport (and a nil Transport) dialing through
// DialContext. A wrapping RoundTripper or a transport with DialTLSContext keeps
// its own dial path and is not guarded.
//
// Only clients that must never reach local services may use this; provider
// clients (Ollama on localhost) must not.
func WithSSRFRedirectProtection(c *http.Client) *http.Client {
	return withSSRFProtection(c, DefaultIPValidator.isBlockedIP)
}

func withSSRFProtection(c *http.Client, blocked func(net.IP) bool) *http.Client {
	patched := *c // shallow copy — preserves Timeout, Jar
	base, ok := c.Transport.(*http.Transport)
	if c.Transport == nil {
		base, ok = http.DefaultTransport.(*http.Transport)
	}
	if ok {
		patched.Transport = guardTransport(base, blocked)
	}
	patched.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("too many redirects")
		}
		result := ValidateURLForSSRF(req.URL.String())
		if !result.Valid {
			return fmt.Errorf("SSRF protection blocked redirect to %s: %s", req.URL.Host, result.Reason)
		}
		return nil
	}
	return &patched
}

func guardTransport(base *http.Transport, blocked func(net.IP) bool) *http.Transport {
	transport := base.Clone()
	// A custom DialContext disables net/http's automatic HTTP/2 setup.
	transport.ForceAttemptHTTP2 = true
	var proxies sync.Map // proxy dial address -> struct{}
	if proxy := base.Proxy; proxy != nil {
		transport.Proxy = func(req *http.Request) (*url.URL, error) {
			proxyURL, err := proxy(req)
			if err == nil && proxyURL != nil {
				proxies.Store(proxyDialAddress(proxyURL), struct{}{})
			}
			return proxyURL, err
		}
	}
	plain := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	guarded := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		// Control sees the literal ip:port of each connection attempt, after
		// resolution and for every Happy Eyeballs candidate.
		Control: func(_, address string, _ syscall.RawConn) error {
			addrPort, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("SSRF protection: cannot verify connection address %q", address)
			}
			ip := net.IP(addrPort.Addr().WithZone("").AsSlice())
			if blocked(ip) {
				return fmt.Errorf("SSRF protection: connection to %s refused", ip)
			}
			return nil
		},
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		// The address is the unresolved host:port the transport asked for, so
		// a target name can never impersonate the configured proxy.
		if _, ok := proxies.Load(address); ok {
			return plain.DialContext(ctx, network, address)
		}
		return guarded.DialContext(ctx, network, address)
	}
	return transport
}

// proxyDialAddress mirrors net/http's canonical proxy address, including the
// ASCII form of an internationalized host name.
func proxyDialAddress(proxyURL *url.URL) string {
	host := proxyURL.Hostname()
	// Like net/http, convert only non-ASCII names; ASCII keeps its case.
	if !isASCII(host) {
		if ascii, err := idna.Lookup.ToASCII(host); err == nil {
			host = ascii
		}
	}
	port := proxyURL.Port()
	if port == "" {
		switch strings.ToLower(proxyURL.Scheme) {
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			port = "80"
		}
	}
	return net.JoinHostPort(host, port)
}

// ValidateTLSConfig checks if a TLS configuration is secure
func ValidateTLSConfig(cfg *tls.Config) []string {
	warnings := []string{}

	// Check minimum version (0 = Go default which is TLS 1.2+, so skip warning)
	if cfg.MinVersion != 0 && cfg.MinVersion < tls.VersionTLS12 {
		warnings = append(warnings, fmt.Sprintf("minimum TLS version is %s, should be at least 1.2", TLSVersionString(cfg.MinVersion)))
	}

	// Check if InsecureSkipVerify is enabled
	if cfg.InsecureSkipVerify {
		warnings = append(warnings, "InsecureSkipVerify is enabled - certificates will not be verified")
	}

	// Check for insecure cipher suites (basic check)
	if len(cfg.CipherSuites) == 0 {
		warnings = append(warnings, "no cipher suites specified - will use system defaults")
	}

	return warnings
}

// TLSVersionString returns a string representation of a TLS version number
func TLSVersionString(version uint16) string {
	switch version {
	case tls.VersionTLS10:
		return "TLS 1.0"
	case tls.VersionTLS11:
		return "TLS 1.1"
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS13:
		return "TLS 1.3"
	default:
		return fmt.Sprintf("Unknown (0x%04x)", version)
	}
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
