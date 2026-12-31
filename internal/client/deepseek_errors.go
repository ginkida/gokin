package client

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// DeepSeek's HTTP and SSE errors share one taxonomy. In particular, balance
// failures must not enter the patient overload loop even if their text mentions
// rate limits. See api-docs.deepseek.com/quick_start/error_codes/.
func newDeepSeekProviderError(status int, retryAfter time.Duration, errType, message string) error {
	lower := strings.ToLower(errType + " " + message)
	if status == 0 {
		status = messagesErrorStatus(errType)
	}
	terminal := func(code, hint string) error {
		return &TerminalProviderError{Code: code, Status: status, Message: terminalProviderMessage(hint, message)}
	}
	if status == http.StatusPaymentRequired || strings.Contains(lower, "insufficient balance") || strings.Contains(lower, "insufficient_balance") {
		return terminal("deepseek_insufficient_balance", "DeepSeek balance exhausted — top up at platform.deepseek.com or switch provider with /provider")
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return terminal("deepseek_authentication_failed", "DeepSeek authentication failed — verify the API key with /login deepseek")
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		if !messageIndicatesContextOverflow(strings.ToLower(message)) {
			return terminal("deepseek_invalid_request", "DeepSeek rejected the request — check the model and request parameters")
		}
	}
	return &HTTPError{StatusCode: status, RetryAfter: retryAfter, Message: fmt.Sprintf("DeepSeek API error (%s, status %d): %s", errType, status, message)}
}

func newDeepSeekHTTPError(status int, retryAfter time.Duration, body []byte) error {
	errType, message := parseMessagesError(body)
	return newDeepSeekProviderError(status, retryAfter, errType, message)
}
