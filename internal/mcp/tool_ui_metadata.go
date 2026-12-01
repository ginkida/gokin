package mcp

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf16"
)

const maxToolUIMetadata = 4096

// toolUIMetadata projects only the MCP Apps keys. Invalid metadata can
// restrict visibility but must never grant model access.
func toolUIMetadata(data json.RawMessage) (map[string]json.RawMessage, bool) {
	var meta map[string]json.RawMessage
	if json.Unmarshal(data, &meta) != nil || meta == nil {
		return nil, false
	}
	projected := map[string]json.RawMessage{}
	if legacy := meta["ui/resourceUri"]; validToolUIURI(legacy, true) {
		projected["ui/resourceUri"] = legacy
	}
	raw := meta["ui"]
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return projected, false
	}
	var ui map[string]json.RawMessage
	object := json.Unmarshal(raw, &ui) == nil && ui != nil
	visibility, declared, validVisibility := toolUIVisibility(ui["visibility"])
	modelHidden := !object || declared && !slices.Contains(visibility, "model")
	if object && validVisibility && (ui["resourceUri"] == nil || validToolUIURI(ui["resourceUri"], false)) &&
		toolUIJSONFits(raw) {
		projected["ui"] = raw
	} else if declared || !object {
		projected["ui"], _ = json.Marshal(struct {
			Visibility []string `json:"visibility"`
		}{visibility})
	}
	return projected, modelHidden
}

func toolUIVisibility(raw json.RawMessage) (audiences []string, declared, valid bool) {
	audiences = []string{}
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return audiences, false, true
	}
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) != nil {
		return audiences, true, false
	}
	valid = true
	for _, value := range values {
		var audience string
		if json.Unmarshal(value, &audience) == nil && (audience == "model" || audience == "app") {
			if !slices.Contains(audiences, audience) {
				audiences = append(audiences, audience)
			}
		} else {
			valid = false
		}
	}
	return audiences, true, valid
}

func validToolUIURI(raw json.RawMessage, bounded bool) bool {
	var uri string
	return json.Unmarshal(raw, &uri) == nil && strings.HasPrefix(uri, "ui://") &&
		(!bounded || toolUIUnits(uri) <= maxToolUIMetadata)
}

func toolUIJSONFits(raw json.RawMessage) bool {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return false
	}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value) == nil && toolUIUnits(encoded.String())-1 <= maxToolUIMetadata
}

func toolUIUnits(value string) int {
	units := 0
	for _, r := range value {
		units += utf16.RuneLen(r)
		if units > maxToolUIMetadata+1 {
			break
		}
	}
	return units
}
