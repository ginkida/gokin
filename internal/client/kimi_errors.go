package client

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Kimi Code uses 429 for both transient overload and exhausted subscription
// windows. A window cannot be fixed by retrying the same turn. Keep context
// overflow recoverable by the application's history compaction path.
// https://www.kimi.com/code/docs/en/kimi-code/error-reference
func newKimiProviderError(status int, retryAfter time.Duration, errType, message string) error {
	if status == 0 {
		status = messagesErrorStatus(errType)
	}
	lower := strings.ToLower(errType + " " + message)
	terminal := func(code, hint string) error {
		return &TerminalProviderError{Code: code, Status: status, Message: terminalProviderMessage(hint, message)}
	}
	switch {
	case status == http.StatusUnauthorized:
		return terminal("kimi_authentication_failed", "Check your Kimi Code key with /login kimi and verify the endpoint")
	case strings.Contains(lower, "credit balance is insufficient"), strings.Contains(lower, "insufficient_balance"),
		strings.Contains(lower, "extra usage balance"), strings.Contains(lower, "extra usage limit"), status == http.StatusPaymentRequired:
		return terminal("kimi_insufficient_balance", "Check Kimi Code credits and Extra Usage limits or switch with /provider")
	case strings.Contains(lower, "5-hour usage limit"), strings.Contains(lower, "weekly (7-day) usage limit"),
		strings.Contains(lower, "weekly usage limit"), strings.Contains(lower, "monthly usage limit"),
		strings.Contains(lower, "usage limit for this"), strings.Contains(lower, "quota exhausted"), strings.Contains(lower, "quota has been fully"):
		return terminal("kimi_quota_exhausted", "Kimi Code usage limit reached. Wait for the quota to reset or switch with /provider")
	case status == http.StatusForbidden && (strings.Contains(lower, "256k") || strings.Contains(lower, "1m context")):
		return terminal("kimi_context_access_denied", "Kimi Code plan limit. Use --context-window 262144 or /model k3.2-flash")
	case status == http.StatusForbidden && strings.Contains(lower, "highspeed"):
		return terminal("kimi_highspeed_access_denied", "Check Kimi Code Highspeed access or use /model k3.1-pro")
	case status == http.StatusForbidden:
		return terminal("kimi_access_denied", "Check your Kimi Code subscription and model access with /model list")
	case status == http.StatusNotFound, strings.Contains(lower, "model id does not exist"):
		return terminal("kimi_model_not_found", "Check the Kimi Code endpoint and exact model ID with gokin models kimi")
	case strings.Contains(lower, "reasoning_content is missing"):
		return terminal("kimi_reasoning_replay_missing", "Kimi requires preserved reasoning for tool calls. Start a new session")
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		if !messageIndicatesContextOverflow(strings.ToLower(message)) {
			return terminal("kimi_invalid_request", "Kimi rejected the request. Check the model and request parameters")
		}
		status = http.StatusBadRequest
	}
	return &HTTPError{StatusCode: status, RetryAfter: retryAfter, Message: fmt.Sprintf("Kimi API error (%s, status %d): %s", errType, status, message)}
}
