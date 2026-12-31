package security

import (
	"encoding/json"
	"regexp"
	"strings"
)

// SecretRedactor masks sensitive information in strings using common patterns.
type SecretRedactor struct {
	patterns  []*regexp.Regexp
	whitelist map[string]bool
}

// envStyleCredentialPattern matches NAME=value where NAME is UPPER_SNAKE and
// ends in a credential word. Shared with the outbound guard.
var envStyleCredentialPattern = regexp.MustCompile(`\b([A-Z0-9_]*(?:TOKEN|SECRET|PASSWORD|PASSWD|API_?KEY|PRIVATE_?KEY|CREDENTIALS?))=["']?([^\s"',;()\[\]{}]{8,})["']?`)

// truncatedPrivateKeyPattern matches a private key even when an output limit or
// a line range cut off its END line. Only the shape of the body then tells it
// from text: the header is followed by base64 lines, which it never is where
// source code merely names it. A line may carry the number, path or diff marker
// that a tool put in front of it, and JSON escapes the line breaks.
var truncatedPrivateKeyPattern = func() *regexp.Regexp {
	const (
		line   = `(?:\r|\\r)?(?:\n|\\n)[ \t>-]*(?:(?:\S*[:-])?\d+[\t:|-] ?)?`
		header = line + `(?:(?:Proc-Type|DEK-Info|Version|Comment|Hash): [^\r\n\\]*)?`
		full   = line + `[A-Za-z0-9+/]{16,}={0,2}`
		short  = line + `[A-Za-z0-9+/]{1,15}={0,2}`
		name   = ` (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----`
		end    = line + `-----END` + name
	)
	return regexp.MustCompile(`-----BEGIN` + name + `(?:` + header + `)*(?:` + full + `)+` +
		`(?:(?:` + short + `)?` + end + `|` + short + `\r?(?m:$))?`)
}()

// NewSecretRedactor creates a new redactor with default patterns for common secrets.
func NewSecretRedactor() *SecretRedactor {
	whitelist := map[string]bool{
		"true": true, "false": true, "null": true,
		"example": true, "test": true, "xxx": true,
		"localhost": true, "127.0.0.1": true,
		"0.0.0.0": true, "::1": true,
		"development": true, "staging": true, "production": true,
		"readme": true, "license": true,
	}

	return &SecretRedactor{
		whitelist: whitelist,
		patterns: []*regexp.Regexp{
			// ============================================================
			// API Keys and Tokens (with context)
			// ============================================================
			regexp.MustCompile(`(?i)(api[_-]?key|access[_-]?token|auth[_-]?token|secret|password|passwd|pwd)\s*[:=]\s*["']?([^\s"',;)\[\]}]{8,})["']?`),

			// Environment-style assignments whose UPPER_SNAKE name ends in a
			// credential word: CLAUDE_CODE_MESSAGING_TOKEN=…, STRIPE_SECRET=…,
			// DEPLOY_PRIVATE_KEY=…. The pattern above needs the credential
			// word at the start of the key, so these escaped it whenever the
			// value contained '-' or '_' (env/printenv output). Deliberately
			// case-SENSITIVE and '='-only: source code such as
			// `token = tokenizer.Next()` or `Token: cfg.GitHubToken` must not
			// be rewritten, or the model edits against text that isn't there.
			envStyleCredentialPattern,

			// ============================================================
			// Bearer Tokens (limited to 256 chars, stops at delimiter)
			// ============================================================
			regexp.MustCompile(`(?i)Bearer\s+([a-zA-Z0-9_\-\.]{10,256})(?:[\s"',;)\]}]|\r|\n|$)`),

			// ============================================================
			// AWS Keys
			// ============================================================
			regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
			regexp.MustCompile(`(?i)(aws[_-]?secret[_-]?key)\s*[:=]\s*([a-zA-Z0-9+/]{40})`),

			// ============================================================
			// GitHub Tokens
			// ============================================================
			regexp.MustCompile(`gh[pous]_[a-zA-Z0-9]{36}`),
			regexp.MustCompile(`github_pat_[A-Za-z0-9_]{22,}`),

			// ============================================================
			// Provider and SCM access tokens
			// ============================================================
			regexp.MustCompile(`sk-[A-Za-z0-9][A-Za-z0-9_-]{20,}`),
			regexp.MustCompile(`glpat-[A-Za-z0-9_-]{20,}`),

			// ============================================================
			// Stripe Keys
			// ============================================================
			regexp.MustCompile(`sk_live_[0-9a-zA-Z]{24}`),
			regexp.MustCompile(`sk_test_[0-9a-zA-Z]{24}`),

			// ============================================================
			// Google Cloud API Keys
			// ============================================================
			regexp.MustCompile(`AIza[0-9A-Za-z\-_]{35}`),

			// ============================================================
			// JWT Tokens (header.payload.signature)
			// ============================================================
			// JWT format: eyJ[base64].eyJ[base64].[signature]
			regexp.MustCompile(`eyJ[a-zA-Z0-9_-]+\.(?:eyJ[a-zA-Z0-9_-]+)?\.[a-zA-Z0-9_-]{20,}`),

			// ============================================================
			// PEM-encoded private keys (RSA, EC, ECDSA, Ed25519, etc.)
			// ============================================================
			// Covers: PRIVATE KEY, RSA PRIVATE KEY, EC PRIVATE KEY, etc.
			regexp.MustCompile(`-----BEGIN [A-Z]+ PRIVATE KEY-----[\s\S]+?-----END [A-Z]+ PRIVATE KEY-----`),
			regexp.MustCompile(`-----BEGIN [A-Z]+ KEY-----[\s\S]+?-----END [A-Z]+ KEY-----`),
			truncatedPrivateKeyPattern,

			// ============================================================
			// Base64-encoded secrets (suspicious patterns)
			// ============================================================
			// Base64 strings 16+ chars that look like secrets
			// Must be preceded by key label or assignment
			regexp.MustCompile(`(?i)(?:api[_-]?key|secret|token|auth)\s*[:=]\s*["']?[A-Za-z0-9+/]{16,}={0,2}["']?`),

			// ============================================================
			// Database URLs with passwords
			// ============================================================
			// postgres://user:password@host:port/db
			// mysql://user:password@host:port/db
			// No capture groups - full replacement
			regexp.MustCompile(`postgres://[^@]+:[^@]+@`),
			regexp.MustCompile(`mysql://[^@]+:[^@]+@`),
			regexp.MustCompile(`mongodb://[^@]+:[^@]+@`),

			// ============================================================
			// Redis URL with empty username (password-only)
			// ============================================================
			regexp.MustCompile(`redis://:[^@]+@`),

			// ============================================================
			// Connection strings with credentials
			// ============================================================
			// Server=host;Database=db;User=user;Password=secret;
			regexp.MustCompile(`(?i)(password|pwd)\s*[:=]\s*([^;'"\s]{8,})`),

			// ============================================================
			// Slack Webhooks
			// ============================================================
			// hooks.slack.com/services/T00000000/B00000000/XXXXXXXXXXXXXXXXXXXX
			regexp.MustCompile(`https?://hooks\.slack\.com/services/[A-Z0-9/]{30,}`),

			// ============================================================
			// Slack Bot Tokens
			// ============================================================
			// Format: xoxb-NUMBERS-NUMBERS-ALPHANUMERIC
			regexp.MustCompile(`xox[baprs]-[0-9]{10,}-[0-9]{10,}-[a-zA-Z0-9]{20,}`),

			// ============================================================
			// Discord Bot Tokens
			// ============================================================
			// Format: BASE64.TIMESTAMP.HMAC
			regexp.MustCompile(`[MN][A-Za-z\d]{23}\.[\w-]{6}\.[\w-]{27}`),

			// ============================================================
			// Twilio Account Tokens
			// ============================================================
			// ACxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
			regexp.MustCompile(`AC[a-zA-Z0-9]{32}`),

			// ============================================================
			// Firebase Service Account (matches base64-like strings)
			// ============================================================
			// Usually very long base64 in JSON
			regexp.MustCompile(`(?i)"private[_-]?key"\s*:\s*"[^"]{100,}"`),

			// ============================================================
			// Private key headers (bare, without full PEM block)
			// Matches any key-type prefix: RSA, DSA, EC, OPENSSH, ENCRYPTED, etc.
			// ============================================================
			regexp.MustCompile(`-----BEGIN (?:[A-Z]+ )?PRIVATE KEY-----`),

			// ============================================================
			// Authorization headers with basic auth
			// ============================================================
			// Authorization: Basic base64(user:pass)
			regexp.MustCompile(`(?i)Authorization:\s*Basic\s+[A-Za-z0-9+/]{20,}={0,2}`),
		},
	}
}

// Redact masks all detected secrets in the input string.
func (r *SecretRedactor) Redact(text string) string {
	if text == "" {
		return ""
	}

	result := redactSecretLiterals(text)
	for _, pattern := range r.patterns {
		if pattern.MatchString(result) {
			// If the pattern has submatches (like key=secret), we want to preserve the key part
			// and redact only the secret part.
			if pattern.NumSubexp() >= 1 {
				// We need a more complex replacement to preserve non-secret parts
				result = r.redactSubmatches(result, pattern)
			} else {
				result = pattern.ReplaceAllString(result, "[REDACTED]")
			}
		}
	}
	return result
}

// ContainsSecret reports whether text carries something the redactor would
// mask — a registered secret literal or a pattern match. Outbound tools use it
// to refuse sending a credential to a third party.
func (r *SecretRedactor) ContainsSecret(text string) bool {
	return text != "" && r.Redact(text) != text
}

// redactSubmatches handles patterns with capture groups (e.g., key=secret)
// Preserves the key name but redacts the secret value.
func (r *SecretRedactor) redactSubmatches(text string, pattern *regexp.Regexp) string {
	numGroups := pattern.NumSubexp()

	return pattern.ReplaceAllStringFunc(text, func(match string) string {
		subs := pattern.FindStringSubmatch(match)
		if len(subs) < 2 {
			return "[REDACTED]"
		}

		// subs[0] = full match (e.g., "apiKey: secret123")
		// subs[1] = first capture group (usually key name like "apiKey")
		// subs[2] = second capture group (usually the secret value)

		// Determine which capture group contains the secret
		// For patterns with 2+ groups, the last non-empty group is typically the secret
		var secret string
		var secretGroupIndex int

		// Find the last non-empty capture group (most likely the secret value)
		for i := numGroups; i >= 1; i-- {
			if i < len(subs) && subs[i] != "" {
				secret = subs[i]
				secretGroupIndex = i
				break
			}
		}

		if secret == "" {
			return "[REDACTED]"
		}

		// Check minimum length for secrets
		if len(secret) < 8 {
			return match // Don't redact short strings
		}

		// Check whitelist for safe values
		if r.isWhitelisted(secret) {
			return match // Don't redact safe values
		}

		// Replace only the secret part, preserving context
		// Find the position of the secret in the original match
		// We need to find where the capture group starts in the match
		result := match

		// For patterns with 2 groups (key=value), the second group is the secret
		// For patterns with 1 group, that group is the secret
		if numGroups >= 2 && secretGroupIndex == numGroups {
			// The secret is in the last group - replace it while keeping the prefix
			// Find where the secret appears in the match
			idx := strings.LastIndex(result, secret)
			if idx >= 0 {
				prefix := result[:idx]
				suffix := result[idx+len(secret):]
				result = prefix + "[REDACTED]" + suffix
			}
		} else if numGroups == 1 {
			// Single capture group: replace the captured secret while preserving
			// any surrounding context or delimiter included in the match.
			idx := strings.Index(result, secret)
			if idx >= 0 {
				prefix := result[:idx]
				suffix := result[idx+len(secret):]
				result = prefix + "[REDACTED]" + suffix
			}
		} else {
			// Multiple groups but secret is not in the last one
			// Replace the secret wherever it appears
			idx := strings.Index(result, secret)
			if idx >= 0 {
				prefix := result[:idx]
				suffix := result[idx+len(secret):]
				result = prefix + "[REDACTED]" + suffix
			}
		}

		return result
	})
}

// safeValues is a set of values that should never be redacted.
// Exact match only, with no substring matching to prevent bypass.
var safeValues = map[string]bool{
	"example": true, "test": true, "demo": true,
	"sample": true, "mock": true, "localhost": true,
	"127.0.0.1": true, "::1": true, "development": true,
	"staging": true, "production": true, "readme": true,
	"license": true, "changelog": true, "undefined": true,
	"placeholder": true, "dummy": true, "foobar": true,
	"redacted": true,
}

// isWhitelisted checks if a value should not be redacted.
func (r *SecretRedactor) isWhitelisted(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	lower = strings.Trim(lower, "\"'")

	if r.whitelist[lower] {
		return true
	}

	// Don't redact short words
	if len(lower) <= 4 {
		return true
	}

	return safeValues[lower]
}

// AddPattern adds a custom regex pattern to the redactor.
func (r *SecretRedactor) AddPattern(pattern string) error {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return err
	}
	r.patterns = append(r.patterns, re)
	return nil
}

// RedactMap redacts values in a map that might contain secrets.
func (r *SecretRedactor) RedactMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	redacted := make(map[string]any)
	for k, v := range m {
		if isSensitiveFieldName(k) && v != nil {
			// Secret values do not always have a recognizable vendor prefix.
			// Field names are stronger evidence than value heuristics, so fail
			// closed for explicit credential fields (including short passwords
			// and opaque, application-specific tokens).
			redacted[k] = "[REDACTED]"
			continue
		}
		redacted[k] = r.RedactAny(v)
	}
	return redacted
}

// isSensitiveFieldName recognizes exact credential field names while avoiding
// broad substring matches: diagnostic fields such as token_usage_pct and
// input_tokens must remain useful. Separators and casing are ignored so JSON,
// YAML and Go naming conventions receive the same treatment.
func isSensitiveFieldName(name string) bool {
	normalized := strings.ToLower(strings.TrimSpace(name))
	normalized = strings.NewReplacer("_", "", "-", "", ".", "", " ", "").Replace(normalized)

	switch normalized {
	case "apikey",
		"accesstoken",
		"authtoken",
		"bearertoken",
		"refreshtoken",
		"token",
		"secret",
		"secretkey",
		"clientsecret",
		"webhooksecret",
		"password",
		"passwd",
		"pwd",
		"authorization",
		"credential",
		"credentials",
		"privatekey":
		return true
	default:
		return false
	}
}

// RedactAny redacts secrets in values of any type.
// Handles string, map[string]any, []any natively.
// For typed slices/structs (e.g. []SearchResult), falls back to JSON
// round-trip to convert to generic types before redacting.
func (r *SecretRedactor) RedactAny(v any) any {
	if v == nil {
		return nil
	}
	switch val := v.(type) {
	case string:
		return r.Redact(val)
	case map[string]any:
		return r.RedactMap(val)
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = r.RedactAny(item)
		}
		return out
	default:
		// Typed slices ([]SomeStruct), typed maps (map[string]string), structs:
		// convert via JSON round-trip to generic types, then redact.
		data, err := json.Marshal(val)
		if err != nil {
			return v
		}
		var generic any
		if err := json.Unmarshal(data, &generic); err != nil {
			return v
		}
		// Only recurse if JSON produced a redactable type (string, map, slice).
		// Primitives (float64, bool) would loop forever, so return as-is.
		switch generic.(type) {
		case string, map[string]any, []any:
			return r.RedactAny(generic)
		default:
			return v
		}
	}
}
