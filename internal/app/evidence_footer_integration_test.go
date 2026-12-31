package app

import (
	"testing"

	"gokin/internal/config"
	"gokin/internal/tools"
)

// TestAppBuildEvidenceFooterIfEnabled_RespectsConfigKnob — the main
// integration concern: a user that flips
// `completion.evidence_footer: false` must see zero footer even when
// touched-paths / verification would otherwise produce one.
func TestAppBuildEvidenceFooterIfEnabled_RespectsConfigKnob(t *testing.T) {
	app := &App{
		config: &config.Config{
			Completion: config.CompletionConfig{EvidenceFooter: false},
		},
		responseTouchedPaths: []string{"internal/app/foo.go"},
		responseCommands:     []string{"go test ./..."},
	}

	if got := app.buildEvidenceFooterIfEnabled("OK.", tools.VerificationSummary{Status: "not_run"}); got != nil {
		t.Errorf("expected empty footer when knob is off, got %+v", got)
	}
}

func TestAppBuildEvidenceFooterIfEnabled_DefaultOnProducesFooter(t *testing.T) {
	app := &App{
		config: &config.Config{
			Completion: config.CompletionConfig{EvidenceFooter: true},
		},
		responseTouchedPaths: []string{"internal/app/foo.go"},
		responseCommands:     []string{"go test ./..."},
	}

	got := app.buildEvidenceFooterIfEnabled("Wrote the change.", observedCheck("go test ./...", "passed"))
	if got == nil || got.Files != "foo.go" {
		t.Errorf("expected Changed clause: %+v", got)
	}
	if got == nil || got.Status != "passed" || got.Checks != "go test ./..." {
		t.Errorf("expected Verified clause: %+v", got)
	}
}

func TestAppBuildEvidenceFooterIfEnabled_BareSuppressesFooter(t *testing.T) {
	app := &App{
		config: &config.Config{
			Bare:       true,
			Completion: config.CompletionConfig{EvidenceFooter: true},
		},
		responseTouchedPaths: []string{"internal/app/foo.go"},
		responseCommands:     []string{"go test ./..."},
	}
	if got := app.buildEvidenceFooterIfEnabled("Wrote the change.", observedCheck("go test ./...", "passed")); got != nil {
		t.Fatalf("bare footer = %q, want empty", got)
	}
}

// Regression: with no config present (nil pointer), the method must not
// crash and must behave as if the knob is on — otherwise tests that
// construct a minimal App for other features would silently lose the
// footer and this feature would look accidentally broken.
func TestAppBuildEvidenceFooterIfEnabled_NilConfigTreatedAsEnabled(t *testing.T) {
	app := &App{
		config:               nil,
		responseTouchedPaths: []string{"foo.go"},
	}
	got := app.buildEvidenceFooterIfEnabled("OK.", tools.VerificationSummary{Status: "not_run"})
	if got == nil {
		t.Errorf("expected footer when config is nil (default-on), got empty")
	}
	if got == nil || got.Status != "not_run" {
		t.Errorf("expected missing verification to be explicit, got %+v", got)
	}
}
