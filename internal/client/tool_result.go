package client

import (
	"encoding/json"

	"gokin/internal/format"
)

// renderToolResult handles native tool envelopes and arbitrary structured
// results. Keep the textual error as some providers ignore the is_error flag.
func renderToolResult(response map[string]any) (text string, failed bool) {
	message, _ := response["error"].(string)
	content, _ := response["content"].(string)
	if success, native := response["success"].(bool); native && !success {
		// Bash puts the exit status and command output in separate fields.
		// An edit failure can include nearby lines in the same way.
		if message == "" {
			message = "tool call failed"
		}
		if format.HasDistinctOutput(message, content) {
			message += "\n" + content
		}
	}
	if message != "" {
		return "Error: " + message, true
	}
	if content != "" {
		return content, false
	}
	if len(response) == 0 {
		return "Operation completed", false
	}
	data, ok := response["data"]
	if !ok {
		data = response
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return "Error: tool result could not be serialized as JSON", true
	}
	return string(encoded), false
}

// Use the same block for immediate results and later history replay.
func anthropicToolResult(id string, response map[string]any) map[string]any {
	text, failed := renderToolResult(response)
	block := map[string]any{
		"type":        "tool_result",
		"tool_use_id": id,
		"id":          id, // Z.AI compatibility
		"content":     text,
	}
	if failed {
		block["is_error"] = true
	}
	return block
}
