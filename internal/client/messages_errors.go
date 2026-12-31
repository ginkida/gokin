package client

import (
	"encoding/json"
	"net/http"
	"strings"
)

// An SSE error comes after HTTP 200. Map its Messages error type back to
// a status so the same provider policy handles both transports.
func messagesErrorStatus(errType string) int {
	switch strings.ToLower(strings.TrimSpace(errType)) {
	case "authentication_error":
		return http.StatusUnauthorized
	case "permission_error":
		return http.StatusForbidden
	case "insufficient_balance", "insufficient_balance_error":
		return http.StatusPaymentRequired
	case "invalid_request_error":
		return http.StatusBadRequest
	case "not_found_error":
		return http.StatusNotFound
	case "rate_limit_error":
		return http.StatusTooManyRequests
	case "overloaded_error":
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func parseMessagesError(body []byte) (errType, message string) {
	var payload struct {
		Error struct {
			Type    string          `json:"type"`
			Message string          `json:"message"`
			Code    json.RawMessage `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &payload)
	message = payload.Error.Message
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	errType = payload.Error.Type
	if errType == "" && len(payload.Error.Code) > 0 {
		errType = strings.Trim(string(payload.Error.Code), `"`)
	}
	return errType, message
}
