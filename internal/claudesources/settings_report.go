package claudesources

import (
	"bytes"
	"encoding/json"
	"maps"
)

// SettingsFields holds the inspection view of a validated settings source.
// Values are immutable inside the launcher and copied at its API boundary.
type SettingsFields map[string]json.RawMessage

type SettingsSource struct {
	Source   string         `json:"source"`
	Settings SettingsFields `json:"settings"`
}

func (fields SettingsFields) Clone() SettingsFields {
	result := make(SettingsFields, len(fields))
	for key, value := range fields {
		result[key] = bytes.Clone(value)
	}
	return result
}

func projectSettingsFields(fields SettingsFields) SettingsFields {
	out := maps.Clone(fields)
	if hooks, ok := fields["hooks"]; ok {
		out["hooks"] = redactedHookFields(hooks)
	}
	return out
}

// InspectFileSettings exposes the fields imported from Claude settings by
// Gokin. In particular, arbitrary environment and provider data are excluded.
func InspectFileSettings(data []byte) (SettingsFields, error) {
	var raw SettingsFields
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	fields := make(SettingsFields)
	for _, key := range []string{"agent", "hooks", "disableAllHooks", "allowManagedHooksOnly"} {
		if value, ok := raw[key]; ok {
			fields[key] = value
		}
	}
	if value := localStyleField(raw["outputStyle"]); value != nil {
		fields["outputStyle"] = value["outputStyle"]
	}
	if models := modelPreferences(raw["modelSettings"]); len(models) > 0 {
		fields["modelSettings"], _ = json.Marshal(models)
	}
	return projectSettingsFields(fields), nil
}

func redactedHookFields(raw json.RawMessage) json.RawMessage {
	var events map[string][]struct {
		Matcher *string          `json:"matcher,omitempty"`
		Hooks   []SettingsFields `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &events); err != nil || events == nil {
		return json.RawMessage("null")
	}
	for _, groups := range events {
		for _, group := range groups {
			for _, hook := range group.Hooks {
				for key := range hook {
					switch key {
					case "type", "command", "args", "timeout", "once", "prompt", "model",
						"continueOnBlock", "onFailure", "server", "tool", "async", "asyncRewake":
					default:
						delete(hook, key)
					}
				}
			}
		}
	}
	value, _ := json.Marshal(events)
	return value
}

// MergeSettingsReport overlays scalar fields and combines permission lists
// and hook groups. Null removes a live override without hiding its base.
func MergeSettingsReport(base, overlay SettingsFields) SettingsFields {
	merged := base.Clone()
	for key, value := range overlay {
		if isSettingsNull(value) {
			continue
		}
		switch key {
		case "permissions":
			merged[key] = mergeReportObject(merged[key], value, true)
		case "hooks":
			merged[key] = mergeReportObject(merged[key], value, false)
		default:
			merged[key] = bytes.Clone(value)
		}
	}
	return merged
}

// MergeManagedSettingsReport preserves tombstones between managed drop-ins.
// A null can clear an earlier declaration in the same policy tier.
func MergeManagedSettingsReport(base, overlay SettingsFields) SettingsFields {
	merged := base.Clone()
	for key, value := range overlay {
		if isSettingsNull(value) {
			delete(merged, key)
		}
	}
	var oldHooks, newHooks SettingsFields
	if json.Unmarshal(merged["hooks"], &oldHooks) == nil && json.Unmarshal(overlay["hooks"], &newHooks) == nil {
		for event, value := range newHooks {
			if isSettingsNull(value) {
				delete(oldHooks, event)
			}
		}
		merged["hooks"], _ = json.Marshal(oldHooks)
	}
	return MergeSettingsReport(merged, overlay)
}

func isSettingsNull(value json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(value), []byte("null"))
}

func mergeReportObject(base, overlay json.RawMessage, permissions bool) json.RawMessage {
	merged := make(SettingsFields)
	_ = json.Unmarshal(base, &merged)
	if merged == nil {
		merged = make(SettingsFields)
	}
	var add SettingsFields
	_ = json.Unmarshal(overlay, &add)
	for name, value := range add {
		if permissions && name == "defaultMode" {
			merged[name] = value
			continue
		}
		var before, after []json.RawMessage
		_ = json.Unmarshal(merged[name], &before)
		if json.Unmarshal(value, &after) != nil || after == nil {
			continue
		}
		items := make([]json.RawMessage, 0, len(before)+len(after))
		items = append(items, before...)
		items = append(items, after...)
		if permissions {
			seen := make(map[string]bool)
			list := items[:0]
			for _, entry := range items {
				var rule string
				if json.Unmarshal(entry, &rule) == nil && !seen[rule] {
					seen[rule] = true
					list = append(list, entry)
				}
			}
			items = list
		}
		merged[name], _ = json.Marshal(items)
	}
	result, _ := json.Marshal(merged)
	return result
}
