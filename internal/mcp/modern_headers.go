package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"strings"
)

type headerBinding struct {
	name, kind string
	path       []string
}

func encodeMCPHeader(value string) string {
	safe := strings.TrimSpace(value) == value && !(strings.HasPrefix(value, "=?base64?") && strings.HasSuffix(value, "?="))
	for _, ch := range []byte(value) {
		if ch != '\t' && (ch < 0x20 || ch > 0x7e) {
			safe = false
		}
	}
	if safe {
		return value
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
}

func headerToken(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for _, ch := range []byte(value) {
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", rune(ch)) {
			continue
		}
		return false
	}
	return true
}

func compileHeaderBindings(schema map[string]any) ([]headerBinding, error) {
	var result []headerBinding
	names := map[string]bool{}
	var walk func(any, []string, bool, int) error
	walk = func(value any, path []string, reachable bool, depth int) error {
		if depth > 64 {
			return fmt.Errorf("header schema exceeds depth limit")
		}
		switch node := value.(type) {
		case map[string]any:
			if nameValue, annotated := node["x-mcp-header"]; annotated {
				name, ok := nameValue.(string)
				kind, _ := node["type"].(string)
				if !ok || !headerToken(name) || !reachable || len(path) == 0 || names[strings.ToLower(name)] || len(result) >= 32 || kind != "string" && kind != "integer" && kind != "boolean" {
					return fmt.Errorf("invalid x-mcp-header annotation")
				}
				names[strings.ToLower(name)] = true
				result = append(result, headerBinding{name: name, kind: kind, path: append([]string(nil), path...)})
			}
			for key, child := range node {
				switch key {
				case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies":
					if properties, ok := child.(map[string]any); ok {
						for property, field := range properties {
							validPath := key == "properties" && reachable
							nextPath := append(append([]string(nil), path...), property)
							if err := walk(field, nextPath, validPath, depth+1); err != nil {
								return err
							}
						}
					}
				case "items", "additionalItems", "contains", "not", "if", "then", "else", "additionalProperties", "unevaluatedProperties", "unevaluatedItems", "propertyNames", "contentSchema", "allOf", "anyOf", "oneOf", "prefixItems":
					if err := walk(child, nil, false, depth+1); err != nil {
						return err
					}
				}
			}
		case []any:
			for _, child := range node {
				if err := walk(child, nil, false, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	err := walk(schema, nil, true, 0)
	return result, err
}

// Keep the original schema once at the tool root, so annotations hidden inside
// composition/ref/array keywords can be rejected rather than silently dropped.
func (info *ToolInfo) UnmarshalJSON(data []byte) error {
	type plain ToolInfo
	var value plain
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	var raw struct {
		InputSchema json.RawMessage `json:"inputSchema"`
		Meta        json.RawMessage `json:"_meta"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if len(raw.InputSchema) > 0 && string(raw.InputSchema) != "null" {
		decoder := json.NewDecoder(bytes.NewReader(raw.InputSchema))
		decoder.UseNumber()
		if err := decoder.Decode(&value.schemaDocument); err != nil {
			return err
		}
	}
	value.uiMeta, value.modelHidden = toolUIMetadata(raw.Meta)
	*info = ToolInfo(value)
	return nil
}

func requestModernVersion(message *JSONRPCMessage) bool {
	params, _ := message.Params.(map[string]any)
	meta, _ := params["_meta"].(map[string]any)
	return meta[metaProtocolVersion] == ModernProtocolVersion
}

func (t *HTTPTransport) applyModernHeaders(request *http.Request, message *JSONRPCMessage) error {
	params, _ := message.Params.(map[string]any)
	for key := range request.Header {
		lower := strings.ToLower(key)
		if lower == "mcp-session-id" || lower == "last-event-id" || strings.HasPrefix(lower, "mcp-param-") {
			request.Header.Del(key)
		}
	}
	request.Header.Set("Mcp-Protocol-Version", ModernProtocolVersion)
	request.Header.Set("Mcp-Method", message.Method)
	request.Header.Del("Mcp-Name")
	if message.Method == MethodToolsCall || message.Method == MethodPromptsGet || message.Method == MethodResourcesRead || message.Method == "tasks/get" || message.Method == "tasks/update" || message.Method == "tasks/cancel" {
		key := "name"
		if message.Method == MethodResourcesRead {
			key = "uri"
		}
		if strings.HasPrefix(message.Method, "tasks/") {
			key = "taskId"
		}
		name, ok := params[key].(string)
		if !ok || name == "" || len(name) > 8192 {
			return fmt.Errorf("invalid MCP request name")
		}
		request.Header.Set("Mcp-Name", encodeMCPHeader(name))
	}
	if message.Method != MethodToolsCall {
		return nil
	}
	name, _ := params["name"].(string)
	t.mu.Lock()
	bindings := t.toolHeaders[name]
	invalid := t.invalidToolHeaders[name]
	t.mu.Unlock()
	if invalid {
		return fmt.Errorf("MCP tool has invalid mirrored-header annotations")
	}
	arguments, _ := params["arguments"].(map[string]any)
	size := 0
	for _, binding := range bindings {
		var value any = arguments
		for _, part := range binding.path {
			object, ok := value.(map[string]any)
			if !ok {
				value = nil
				break
			}
			value = object[part]
		}
		if value == nil {
			continue
		}
		var text string
		switch binding.kind {
		case "string":
			var ok bool
			text, ok = value.(string)
			if !ok {
				return fmt.Errorf("MCP mirrored parameter must be a string")
			}
		case "boolean":
			boolean, ok := value.(bool)
			if !ok {
				return fmt.Errorf("MCP mirrored parameter must be a boolean")
			}
			text = fmt.Sprint(boolean)
		case "integer":
			number, ok := value.(json.Number)
			if !ok || !boundedElicitationNumbers(number, 0) {
				return fmt.Errorf("MCP mirrored parameter must be a safe integer")
			}
			rat, ok := new(big.Rat).SetString(string(number))
			if !ok || !rat.IsInt() || !rat.Num().IsInt64() || rat.Num().Int64() < -(1<<53)+1 || rat.Num().Int64() > (1<<53)-1 {
				return fmt.Errorf("MCP mirrored integer exceeds the safe range")
			}
			text = rat.Num().String()
		}
		encoded := encodeMCPHeader(text)
		size += len(encoded) + len(binding.name)
		if len(encoded) > 8192 || size > 16<<10 {
			return fmt.Errorf("MCP mirrored headers exceed size limits")
		}
		request.Header.Set("Mcp-Param-"+binding.name, encoded)
	}
	return nil
}
