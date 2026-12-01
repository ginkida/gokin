package mcp

import "fmt"

// HTTPStatusError retains a bounded, decoded RPC error for era detection.
// Diagnostics omit arbitrary HTTP bodies and continuation/authentication data.
type HTTPStatusError struct {
	Status int
	RPC    *Error
}

func (e *HTTPStatusError) Error() string {
	if e.RPC != nil {
		return fmt.Sprintf("MCP HTTP status %d (RPC %d)", e.Status, e.RPC.Code)
	}
	return fmt.Sprintf("MCP HTTP status %d", e.Status)
}
func (e *HTTPStatusError) Unwrap() error {
	if e.RPC == nil {
		return nil
	}
	return e.RPC
}
