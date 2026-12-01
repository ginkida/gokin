package claudesources

import (
	"encoding/json"
	"io"
	"path/filepath"

	"gokin/internal/fileutil"
	"gokin/internal/securefs"
)

const maxPreferencesBytes = 4 << 20

type modelPreference struct {
	EffortLevel string `json:"effortLevel,omitempty"`
}

// modelPreferences projects only supported effort levels from settings.
func modelPreferences(data json.RawMessage) map[string]modelPreference {
	var models map[string]json.RawMessage
	_ = json.Unmarshal(data, &models)
	preferences := make(map[string]modelPreference)
	for model, raw := range models {
		var value modelPreference
		if json.Unmarshal(raw, &value) != nil || value.EffortLevel == "max" {
			continue
		}
		if _, err := NativeFlagEffort(value.EffortLevel); err == nil {
			preferences[model] = value
		}
	}
	return preferences
}

func ReadUserModelEffort(directory, model string) string {
	data, err := fileutil.ReadResolvedRegularFile(filepath.Join(directory, "settings.json"), maxPreferencesBytes)
	if err != nil {
		return ""
	}
	var fields SettingsFields
	if json.Unmarshal(data, &fields) != nil {
		return ""
	}
	effort, _ := NativeFlagEffort(modelPreferences(fields["modelSettings"])[model].EffortLevel)
	return effort
}

// ReadLocalStyleField reads only the selected style label. Style content
// and its trust checks are handled by the catalog.
func ReadLocalStyleField(path string) SettingsFields {
	if path == "" {
		return nil
	}
	file, err := securefs.OpenRootRegularRead(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return nil
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxPreferencesBytes+1))
	if err != nil || len(data) > maxPreferencesBytes {
		return nil
	}
	var fields SettingsFields
	if json.Unmarshal(data, &fields) != nil {
		return nil
	}
	return localStyleField(fields["outputStyle"])
}

func localStyleField(value json.RawMessage) SettingsFields {
	var style *string
	if json.Unmarshal(value, &style) != nil || style == nil {
		return nil
	}
	return SettingsFields{"outputStyle": value}
}

func ReadLocalOutputStyle(workDir string) string {
	canonical, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		return ""
	}
	var style string
	for _, path := range LocalSettingsPaths(canonical) {
		if value := ReadLocalStyleField(path)["outputStyle"]; value != nil {
			_ = json.Unmarshal(value, &style)
		}
	}
	return style
}
