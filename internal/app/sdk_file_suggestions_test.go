package app

import (
	"path/filepath"
	"testing"

	"gokin/internal/config"
	"gokin/internal/permission"
)

func TestSDKFileSuggestionsRechecksReadPolicyOnCacheHit(t *testing.T) {
	work := t.TempDir()
	sdkTestFile(t, filepath.Join(work, "notes.txt"), "planning")
	app := &App{
		config:      &config.Config{},
		workDir:     work,
		permManager: permission.NewManager(permission.DefaultRules(), true),
	}
	request := map[string]any{"subtype": "file_suggestions", "query": "notes"}
	result, err := sdkControl(t, app, request)
	if err != nil || len(result["suggestions"].([]sdkFileSuggestion)) != 1 {
		t.Fatalf("initial suggestions: %v, %v", result, err)
	}
	index := app.sdkFileIndex
	if index == nil {
		t.Fatal("fixture did not warm the name cache")
	}
	app.permManager.SetRules(permission.NewRulesFromConfig("allow", map[string]string{"read": "deny"}))
	result, err = sdkControl(t, app, request)
	if err != nil || len(result["suggestions"].([]sdkFileSuggestion)) != 0 {
		t.Fatalf("cached suggestion survived read revocation: %v, %v", result, err)
	}
	if app.sdkFileIndex != index {
		t.Fatal("the second response did not use the cached index")
	}
}
