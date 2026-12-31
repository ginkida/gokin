package evals

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCompareOutcomesMatchesDifferentAgentsOnIndependentEvidence(t *testing.T) {
	manifestPath, fixtures := writeEvalTestManifest(t, t.TempDir())
	manifest, err := LoadManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	scenario := &manifest.Scenarios[0]
	scenario.FileMustChange = []string{"fixture.go"}
	fixture, err := snapshotFiles(filepath.Join(fixtures, scenario.Fixture))
	if err != nil {
		t.Fatal(err)
	}
	reference := Result{
		ScenarioID: scenario.ID, ScenarioSpecHash: scenarioSpecHash(*scenario, fixture),
		RunSpecHash: strings.Repeat("a", 64),
		Provider:    "claude-code", Model: "haiku", EngineMode: "auto", Status: "passed",
		Metadata: map[string]string{"change_snapshot": "post_agent"}, ChangedFiles: []string{"fixture.go"},
		Agent:        CommandResult{Success: true, OutputPreview: "Fixed the fixture."},
		Verification: []CommandResult{{Command: scenario.VerificationCommands[0], Success: true}},
	}
	candidate := reference
	candidate.Provider, candidate.Model, candidate.EngineMode = "glm", "glm-5.3", "tools"
	candidate.RunSpecHash = strings.Repeat("b", 64)
	candidate.ChangedFiles = nil
	candidate.Metrics = map[string]bool{"required_files_changed": true}
	check := func(base, cur []Result) (OutcomeComparison, error) {
		return CompareOutcomes(manifest, fixtures, nil, base, cur)
	}
	comparison, err := check([]Result{reference}, []Result{candidate})
	if err != nil || len(comparison.Pairs) != 1 || comparison.BaselinePassed != 1 ||
		comparison.CurrentPassed != 0 || comparison.Current.Model != "glm-5.3" {
		t.Fatalf("comparison = %+v, %v", comparison, err)
	}

	for _, tc := range []struct {
		name   string
		change func(Result) []Result
		want   string
	}{
		{"stale fixture", func(row Result) []Result {
			row.ScenarioSpecHash = strings.Repeat("c", 64)
			return []Result{row}
		}, "scenario or fixture changed"},
		{"dry run", func(row Result) []Result {
			row.Status = "dry_run"
			return []Result{row}
		}, "scenario did not execute"},
		{"unavailable agent", func(row Result) []Result {
			row.Agent.Success = false
			return []Result{row}
		}, "agent process did not complete"},
		{"legacy snapshot", func(row Result) []Result {
			row.Metadata = nil
			return []Result{row}
		}, "before verification"},
		{"duplicate pair", func(row Result) []Result {
			return []Result{row, row}
		}, "duplicate result"},
		{"wrong trial count", func(row Result) []Result {
			row.Trial, row.TrialCount = 1, 2
			return []Result{row}
		}, "trial counts differ"},
		{"wrong verifier", func(row Result) []Result {
			row.Verification = []CommandResult{{Command: "true", Success: true}}
			return []Result{row}
		}, "inconsistent evidence"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := check([]Result{reference}, tc.change(candidate))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}
