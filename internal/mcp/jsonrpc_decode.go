package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

func decodeRPC(data []byte, message *JSONRPCMessage) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(message); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("invalid trailing JSON-RPC data")
	}
	// Preserve established float64 IDs where exact, without rounding larger
	// server IDs before echoing them in a response.
	if number, ok := message.ID.(json.Number); ok {
		if value, err := number.Int64(); err == nil && value > -(1<<53) && value < (1<<53) {
			message.ID = float64(value)
		}
	}
	return nil
}
