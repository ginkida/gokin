package security

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// IPValidator provides SSRF protection by validating URLs and IP addresses.
// It blocks requests to private networks, localhost, and link-local addresses.
type IPValidator struct {
	// blockedNetworks are CIDR ranges that should not be accessed
	blockedNetworks []*net.IPNet
	// allowedSchemes are URL schemes that are permitted
	allowedSchemes map[string]bool
	// blockedSchemes are URL schemes that are explicitly blocked
	blockedSchemes map[string]bool
}

// NewIPValidator creates a new IPValidator with secure defaults.
func NewIPValidator() *IPValidator {
	v := &IPValidator{
		allowedSchemes: map[string]bool{
			"http":  true,
			"https": true,
		},
		blockedSchemes: map[string]bool{
			"file":       true,
			"ftp":        true,
			"gopher":     true,
			"data":       true,
			"javascript": true,
			"vbscript":   true,
			"dict":       true,
			"ldap":       true,
			"ldaps":      true,
		},
	}

	// Define blocked CIDR ranges
	blockedCIDRs := []string{
		// IPv4 private ranges
		"0.0.0.0/8",       // "This network"; 0.0.0.0 reaches the local host
		"10.0.0.0/8",      // Class A private
		"172.16.0.0/12",   // Class B private
		"192.168.0.0/16",  // Class C private
		"127.0.0.0/8",     // Loopback
		"169.254.0.0/16",  // Link-local
		"100.64.0.0/10",   // Carrier-grade NAT
		"192.0.0.0/24",    // IETF Protocol Assignments
		"192.0.2.0/24",    // TEST-NET-1
		"198.51.100.0/24", // TEST-NET-2
		"203.0.113.0/24",  // TEST-NET-3
		// 198.18.0.0/15 (benchmarking) is deliberately absent: fake-IP DNS
		// proxies (Clash, sing-box, Surge in TUN mode) answer every public
		// name from it, so blocking it broke all outbound requests for their
		// users while protecting nothing that lives there.
		"192.88.99.0/24",     // 6to4 Relay Anycast
		"168.63.129.16/32",   // Azure WireServer: public space, reachable only from inside the VM
		"224.0.0.0/4",        // Multicast
		"240.0.0.0/4",        // Reserved for future use
		"255.255.255.255/32", // Broadcast

		// IPv6 private/special ranges
		"::/96",           // Unspecified, loopback and IPv4-compatible (::a.b.c.d)
		"::1/128",         // Loopback
		"fe80::/10",       // Link-local
		"fc00::/7",        // Unique local address
		"fec0::/10",       // Deprecated site-local
		"64:ff9b:1::/48",  // Local-use NAT64 (RFC 8215); translates to private IPv4
		"::ffff:0:0:0/96", // IPv4-translated (SIIT)
		"ff00::/8",        // Multicast
		// IPv4-mapped (::ffff:a.b.c.d) and NAT64 (64:ff9b::a.b.c.d) addresses
		// are judged by the IPv4 address they carry, in isBlockedIP. They must
		// NOT be listed here: net.IPNet.Contains reduces "::ffff:0:0/96" to
		// 0.0.0.0/0, which blocked every IPv4 address on the internet.
		"100::/64",      // Discard prefix
		"2001:db8::/32", // Documentation
		"2001::/32",     // Teredo
		"2002::/16",     // 6to4
	}

	v.blockedNetworks = make([]*net.IPNet, 0, len(blockedCIDRs))
	for _, cidr := range blockedCIDRs {
		_, network, err := net.ParseCIDR(cidr)
		if err == nil {
			v.blockedNetworks = append(v.blockedNetworks, network)
		}
	}

	return v
}

// URLValidationResult contains the result of URL validation.
type URLValidationResult struct {
	Valid      bool
	Reason     string
	ResolvedIP net.IP // The resolved IP address, if DNS resolution was performed
}

// ValidateURL validates a URL for SSRF protection.
// It checks the scheme, resolves the hostname, and validates the IP address.
func (v *IPValidator) ValidateURL(rawURL string) URLValidationResult {
	if rawURL == "" {
		return URLValidationResult{
			Valid:  false,
			Reason: "empty URL",
		}
	}

	// Parse the URL
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return URLValidationResult{
			Valid:  false,
			Reason: fmt.Sprintf("invalid URL: %s", err),
		}
	}

	// Validate scheme
	scheme := strings.ToLower(parsedURL.Scheme)
	if v.blockedSchemes[scheme] {
		return URLValidationResult{
			Valid:  false,
			Reason: fmt.Sprintf("blocked URL scheme: %s", scheme),
		}
	}

	if !v.allowedSchemes[scheme] {
		return URLValidationResult{
			Valid:  false,
			Reason: fmt.Sprintf("unsupported URL scheme: %s", scheme),
		}
	}

	// Extract hostname
	hostname := parsedURL.Hostname()
	if hostname == "" {
		return URLValidationResult{
			Valid:  false,
			Reason: "missing hostname",
		}
	}

	// Check for obviously blocked hostnames
	lowerHost := strings.ToLower(hostname)
	if lowerHost == "localhost" || lowerHost == "localhost.localdomain" {
		return URLValidationResult{
			Valid:  false,
			Reason: "localhost is not allowed",
		}
	}

	// Check if it's a raw IP address
	if ip := net.ParseIP(hostname); ip != nil {
		if v.isBlockedIP(ip) {
			return URLValidationResult{
				Valid:      false,
				Reason:     fmt.Sprintf("blocked IP address: %s", ip),
				ResolvedIP: ip,
			}
		}
		return URLValidationResult{
			Valid:      true,
			Reason:     "IP address is allowed",
			ResolvedIP: ip,
		}
	}

	// Resolve hostname to IP addresses
	ips, err := net.LookupIP(hostname)
	if err != nil {
		return URLValidationResult{
			Valid:  false,
			Reason: fmt.Sprintf("DNS resolution failed: %s", err),
		}
	}

	if len(ips) == 0 {
		return URLValidationResult{
			Valid:  false,
			Reason: "hostname resolved to no IP addresses",
		}
	}

	// Check ALL resolved IPs (defense against DNS rebinding).
	// Note: This does not fully prevent DNS rebinding attacks, as DNS may return
	// different IPs between validation and the actual HTTP request. Full mitigation
	// requires DNS pinning via a custom net.Dialer / http.Transport that reuses
	// the resolved IP. This should be addressed in a future PR.
	for _, ip := range ips {
		if v.isBlockedIP(ip) {
			return URLValidationResult{
				Valid:      false,
				Reason:     fmt.Sprintf("hostname resolves to blocked IP: %s", ip),
				ResolvedIP: ip,
			}
		}
	}

	// Use the first IP for the result
	return URLValidationResult{
		Valid:      true,
		Reason:     "URL is allowed",
		ResolvedIP: ips[0],
	}
}

// nat64Prefix is the well-known NAT64 prefix (RFC 6052). DNS64 resolvers on
// IPv6-only networks synthesize addresses in it for IPv4-only hosts.
var nat64Prefix = net.IPNet{IP: net.ParseIP("64:ff9b::"), Mask: net.CIDRMask(96, 128)}

// isBlockedIP checks if an IP address is in any blocked network.
func (v *IPValidator) isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true // Nil IP is blocked
	}
	// An IPv4-mapped address is the IPv4 address it carries; a NAT64 address
	// is delivered to the IPv4 address in its last four bytes. Judge both by
	// that address so a private target cannot hide behind either form.
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	} else if ip16 := ip.To16(); ip16 == nil {
		return true // Not an IP address
	} else if nat64Prefix.Contains(ip16) {
		// An explicitly added IPv6 rule still applies to the NAT64 form.
		for _, network := range v.blockedNetworks {
			if network.Contains(ip16) {
				return true
			}
		}
		ip = net.IP(ip16[12:16])
	}
	for _, network := range v.blockedNetworks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// ValidateIP validates an IP address directly.
func (v *IPValidator) ValidateIP(ip net.IP) URLValidationResult {
	if ip == nil {
		return URLValidationResult{
			Valid:  false,
			Reason: "nil IP address",
		}
	}

	if v.isBlockedIP(ip) {
		return URLValidationResult{
			Valid:      false,
			Reason:     fmt.Sprintf("blocked IP address: %s", ip),
			ResolvedIP: ip,
		}
	}

	return URLValidationResult{
		Valid:      true,
		Reason:     "IP address is allowed",
		ResolvedIP: ip,
	}
}

// ValidateHostname validates a hostname by resolving it and checking the IPs.
func (v *IPValidator) ValidateHostname(hostname string) URLValidationResult {
	if hostname == "" {
		return URLValidationResult{
			Valid:  false,
			Reason: "empty hostname",
		}
	}

	// Check for obviously blocked hostnames
	lowerHost := strings.ToLower(hostname)
	if lowerHost == "localhost" || lowerHost == "localhost.localdomain" {
		return URLValidationResult{
			Valid:  false,
			Reason: "localhost is not allowed",
		}
	}

	// Check if it's already an IP
	if ip := net.ParseIP(hostname); ip != nil {
		return v.ValidateIP(ip)
	}

	// Resolve hostname
	ips, err := net.LookupIP(hostname)
	if err != nil {
		return URLValidationResult{
			Valid:  false,
			Reason: fmt.Sprintf("DNS resolution failed: %s", err),
		}
	}

	if len(ips) == 0 {
		return URLValidationResult{
			Valid:  false,
			Reason: "hostname resolved to no IP addresses",
		}
	}

	// Check all resolved IPs
	for _, ip := range ips {
		if v.isBlockedIP(ip) {
			return URLValidationResult{
				Valid:      false,
				Reason:     fmt.Sprintf("hostname resolves to blocked IP: %s", ip),
				ResolvedIP: ip,
			}
		}
	}

	return URLValidationResult{
		Valid:      true,
		Reason:     "hostname is allowed",
		ResolvedIP: ips[0],
	}
}

// AddBlockedNetwork adds a CIDR range to the blocklist.
func (v *IPValidator) AddBlockedNetwork(cidr string) error {
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		return fmt.Errorf("invalid CIDR: %w", err)
	}
	v.blockedNetworks = append(v.blockedNetworks, network)
	return nil
}

// AllowScheme adds a URL scheme to the allowed list.
func (v *IPValidator) AllowScheme(scheme string) {
	v.allowedSchemes[strings.ToLower(scheme)] = true
	delete(v.blockedSchemes, strings.ToLower(scheme))
}

// BlockScheme adds a URL scheme to the blocked list.
func (v *IPValidator) BlockScheme(scheme string) {
	v.blockedSchemes[strings.ToLower(scheme)] = true
	delete(v.allowedSchemes, strings.ToLower(scheme))
}

// DefaultIPValidator is a singleton validator with default security rules.
var DefaultIPValidator = NewIPValidator()

// ValidateURLForSSRF is a convenience function using the default validator.
func ValidateURLForSSRF(rawURL string) URLValidationResult {
	return DefaultIPValidator.ValidateURL(rawURL)
}
