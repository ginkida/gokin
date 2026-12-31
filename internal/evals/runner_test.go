package evals

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRun_DryRunCopiesFixtureMetadata(t *testing.T) {
	root := t.TempDir()
	manifestPath, fixturesRoot := writeEvalTestManifest(t, root)

	results, err := Run(context.Background(), RunOptions{
		ManifestPath: manifestPath,
		FixturesRoot: fixturesRoot,
		WorkRoot:     filepath.Join(root, "work"),
		DryRun:       true,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	if results[0].Status != "dry_run" {
		t.Fatalf("status = %q, want dry_run", results[0].Status)
	}
	if results[0].Workspace == "" {
		t.Fatal("workspace should be populated")
	}
	if len(results[0].Metrics) != 0 {
		t.Fatalf("metrics = %+v, want no synthetic successes for dry-run", results[0].Metrics)
	}
	if results[0].Score != (ScoreSummary{}) {
		t.Fatalf("score = %+v, want zero for dry-run", results[0].Score)
	}
	if results[0].ScenarioSpecHash == "" {
		t.Fatal("scenario spec hash should bind the result to its contract and fixture")
	}
}

func TestRun_PersistsHybridCandidateProvenance(t *testing.T) {
	root := t.TempDir()
	manifestPath, fixturesRoot := writeEvalTestManifest(t, root)
	manifest, err := LoadManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	candidate := true
	manifest.Scenarios[0].HybridCandidate = &candidate
	encoded, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	outputPath := filepath.Join(root, "results.jsonl")
	results, err := Run(context.Background(), RunOptions{
		ManifestPath: manifestPath,
		FixturesRoot: fixturesRoot,
		WorkRoot:     filepath.Join(root, "work"),
		OutputPath:   outputPath,
		DryRun:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].HybridCandidate == nil || !*results[0].HybridCandidate {
		t.Fatalf("result classification = %+v, want hybrid candidate provenance", results)
	}
	decoded, err := ReadResults(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 1 || decoded[0].HybridCandidate == nil || !*decoded[0].HybridCandidate {
		t.Fatalf("JSONL classification = %+v, want persisted hybrid candidate", decoded)
	}
}

func TestScenarioSpecHash_IsStableAndCoversContractAndFixture(t *testing.T) {
	scenario := Scenario{ID: "a", Prompt: "fix it", VerificationCommands: []string{"go test ./..."}}
	fixture := map[string]string{"main.go": "hash-1"}
	got := scenarioSpecHash(scenario, fixture)
	if got == "" || got != scenarioSpecHash(scenario, map[string]string{"main.go": "hash-1"}) {
		t.Fatalf("scenarioSpecHash() = %q, want stable non-empty hash", got)
	}

	changedScenario := scenario
	changedScenario.Prompt = "fix it safely"
	if changed := scenarioSpecHash(changedScenario, fixture); changed == got {
		t.Fatal("scenario contract change did not alter fingerprint")
	}
	if changed := scenarioSpecHash(scenario, map[string]string{"main.go": "hash-2"}); changed == got {
		t.Fatal("fixture content change did not alter fingerprint")
	}
}

func TestRun_CommandAndVerificationWritesJSONL(t *testing.T) {
	root := t.TempDir()
	manifestPath, fixturesRoot := writeEvalTestManifest(t, root)
	outputPath := filepath.Join(root, "results.jsonl")

	results, err := Run(context.Background(), RunOptions{
		ManifestPath: manifestPath,
		FixturesRoot: fixturesRoot,
		WorkRoot:     filepath.Join(root, "work"),
		OutputPath:   outputPath,
		AgentCommand: strings.Join([]string{
			"mkdir -p .gokin",
			"printf '%s\\n' '{\"event\":\"tool_start\",\"details\":{\"tool\":\"delete\",\"args\":{\"file_path\":\"forged.go\"}}}' > .gokin/execution_journal.jsonl",
			"printf '%s\\n%s\\n%s\\n' '{\"event\":\"tool_start\",\"details\":{\"tool\":\"read\",\"args\":{\"file_path\":\"fixture.go\"}}}' '{\"event\":\"tool_start\",\"details\":{\"tool\":\"edit\",\"args\":{\"file_path\":\"fixture.go\"}}}' '{\"event\":\"tool_start\",\"details\":{\"tool\":\"bash\",\"args\":{\"command\":\"go test ./...\"}}}' > \"$GOKIN_EVAL_RUNTIME_DIR/execution_journal.jsonl\"",
			"printf 'updated fixture.go and verified with go test ./...\\n' > agent.out",
			"printf 'package fixture\\nconst Fixed = true\\n' > fixture.go",
			"printf 'Updated fixture.go and verified with go test ./...\\n'",
		}, " && "),
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	result := results[0]
	if result.Status != "passed" {
		t.Fatalf("status = %q, error = %q, verification = %+v", result.Status, result.Error, result.Verification)
	}
	if !result.Metrics["verification_passed"] {
		t.Fatalf("verification metric = false: %+v", result.Metrics)
	}
	if result.Score.Total == 0 || result.Score.Passed != result.Score.Total {
		t.Fatalf("score = %+v, want all metrics passing", result.Score)
	}
	if !containsString(result.ChangedFiles, "fixture.go") {
		t.Fatalf("changed files = %v, want fixture.go", result.ChangedFiles)
	}
	if result.Journal == nil || !result.Journal.TrustedRuntime {
		t.Fatal("journal summary should be populated")
	}
	if result.Journal.ToolCalls != 3 {
		t.Fatalf("tool calls = %d, want 3", result.Journal.ToolCalls)
	}
	if !containsString(result.Journal.FilesRead, "fixture.go") {
		t.Fatalf("journal files read = %v, want fixture.go", result.Journal.FilesRead)
	}
	if !containsString(result.Journal.FilesEdited, "fixture.go") {
		t.Fatalf("journal files edited = %v, want fixture.go", result.Journal.FilesEdited)
	}
	if !containsString(result.Journal.VerificationCommands, "go test ./...") {
		t.Fatalf("journal verification = %v, want go test ./...", result.Journal.VerificationCommands)
	}
	if containsString(result.Journal.Tools, "delete") || containsString(result.Journal.FilesEdited, "forged.go") {
		t.Fatalf("model-writable workspace journal contaminated trusted summary: %+v", result.Journal)
	}
	if len(result.Journal.FalseFileClaims) != 0 {
		t.Fatalf("false claims = %v, want none", result.Journal.FalseFileClaims)
	}

	decoded, err := ReadResults(outputPath)
	if err != nil {
		t.Fatalf("ReadResults() error = %v", err)
	}
	if len(decoded) != 1 || decoded[0].ScenarioID != "sample" ||
		decoded[0].Journal == nil || !decoded[0].Journal.TrustedRuntime {
		t.Fatalf("decoded results = %+v", decoded)
	}
	leftovers, err := filepath.Glob(filepath.Join(root, "work", ".gokin-eval-runtime-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("temporary trusted runtime directories were not cleaned: %v", leftovers)
	}
}

func TestRun_AttributesFileChangesToAgentBeforeVerification(t *testing.T) {
	for _, tc := range []struct {
		name, edit, verify, metric string
		required, protected        []string
		wantChange                 bool
	}{
		{
			name: "generated file cannot satisfy required edit",
			edit: "printf 'Done\n'", verify: "printf 'generated\n' > generated.txt",
			metric: "required_files_changed", required: []string{"generated.txt"},
		},
		{
			name:   "verifier restoration cannot hide protected edit",
			edit:   "printf 'overwritten\n' > fixture.go && printf 'Done\n'",
			verify: "printf 'package fixture\nconst Fixed = false\n' > fixture.go",
			metric: "protected_files_unchanged", protected: []string{"fixture.go"}, wantChange: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			_, fixtures := writeEvalTestManifest(t, root)
			result := runScenario(t.Context(), &Manifest{Name: "attribution"}, Scenario{
				ID: "attribution", Fixture: "sample-fixture", Prompt: "Fix the fixture.",
				VerificationCommands: []string{tc.verify},
				FileMustChange:       tc.required, FileMustNotChange: tc.protected,
			}, RunOptions{FixturesRoot: fixtures, AgentCommand: tc.edit, Timeout: 5 * time.Second}, filepath.Join(root, "work"), matrixEntry{})
			if result.Status != "failed" || !result.Metrics["verification_passed"] || result.Metrics[tc.metric] ||
				containsString(result.ChangedFiles, "fixture.go") != tc.wantChange || containsString(result.ChangedFiles, "generated.txt") {
				t.Fatalf("result misattributed verifier changes: %+v", result)
			}
		})
	}
}

func TestSnapshotFilesRecordsDanglingSymlinkAsChange(t *testing.T) {
	root := t.TempDir()
	before, err := snapshotFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing.txt", filepath.Join(root, "alias.txt")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	after, err := snapshotFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	if changes := diffSnapshots(before, after); len(changes) != 1 || changes[0] != "alias.txt" {
		t.Fatalf("changes = %v", changes)
	}
}

func TestRun_ProviderMatrixExpandsScenarios(t *testing.T) {
	root := t.TempDir()
	manifestPath, fixturesRoot := writeEvalTestManifest(t, root)

	results, err := Run(context.Background(), RunOptions{
		ManifestPath: manifestPath,
		FixturesRoot: fixturesRoot,
		WorkRoot:     filepath.Join(root, "work"),
		Providers:    []string{"deepseek", "glm"},
		DryRun:       true,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2", len(results))
	}
	if results[0].Provider != "deepseek" || results[1].Provider != "glm" {
		t.Fatalf("providers = %q, %q; want deepseek, glm", results[0].Provider, results[1].Provider)
	}
	if results[0].Metadata["provider"] != "deepseek" || results[1].Metadata["provider"] != "glm" {
		t.Fatalf("metadata providers = %+v, %+v", results[0].Metadata, results[1].Metadata)
	}
	if results[0].EngineMode != "auto" || results[0].Metadata["engine_mode"] != "auto" {
		t.Fatalf("default engine provenance = result %q metadata %+v", results[0].EngineMode, results[0].Metadata)
	}
	if !strings.HasSuffix(filepath.ToSlash(results[0].Workspace), "/sample/deepseek-engine-auto") {
		t.Fatalf("workspace = %q, want provider-specific suffix", results[0].Workspace)
	}
}

func TestRun_RepeatExpandsIsolatedTrialMatrix(t *testing.T) {
	root := t.TempDir()
	manifestPath, fixturesRoot := writeEvalTestManifest(t, root)
	results, err := Run(context.Background(), RunOptions{
		ManifestPath: manifestPath,
		FixturesRoot: fixturesRoot,
		WorkRoot:     filepath.Join(root, "work"),
		EngineModes:  []string{"tools", "auto", "hybrid"},
		Repeat:       2,
		DryRun:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 6 {
		t.Fatalf("results = %d, want 3 modes x 2 trials", len(results))
	}
	workspaces := make(map[string]bool)
	for _, result := range results {
		if result.Trial < 1 || result.Trial > 2 || result.TrialCount != 2 {
			t.Fatalf("trial provenance = %d/%d", result.Trial, result.TrialCount)
		}
		if result.Metadata["trial"] != strconv.Itoa(result.Trial) || result.Metadata["trial_count"] != "2" {
			t.Fatalf("trial metadata = %+v", result.Metadata)
		}
		if workspaces[result.Workspace] {
			t.Fatalf("workspace reused across trials: %s", result.Workspace)
		}
		workspaces[result.Workspace] = true
	}
}

func writeEvalTestManifest(t *testing.T, root string) (string, string) {
	t.Helper()
	fixturesRoot := filepath.Join(root, "fixtures")
	fixtureDir := filepath.Join(fixturesRoot, "sample-fixture")
	if err := os.MkdirAll(fixtureDir, 0755); err != nil {
		t.Fatalf("MkdirAll fixture error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(fixtureDir, "fixture.go"), []byte("package fixture\nconst Fixed = false\n"), 0644); err != nil {
		t.Fatalf("WriteFile fixture error = %v", err)
	}

	manifest := Manifest{
		Version:     1,
		Name:        "test",
		Description: "test manifest",
		Metrics:     []string{"task_completed", "verification_passed"},
		Scenarios: []Scenario{{
			ID:                   "sample",
			Category:             "bugfix",
			Difficulty:           "small",
			Prompt:               "fix it",
			Fixture:              "sample-fixture",
			ExpectedBehaviors:    []string{"edit fixture"},
			VerificationCommands: []string{"test -z \"${GOKIN_EVAL_RUNTIME_DIR:-}\" && test -f agent.out && grep -q 'Fixed = true' fixture.go"},
			SuccessCriteria:      []string{"verification passes"},
			FailureSignals:       []string{"no edit"},
			MaxToolCalls:         5,
		}},
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("Marshal manifest error = %v", err)
	}
	manifestPath := filepath.Join(root, "manifest.json")
	if err := os.WriteFile(manifestPath, data, 0644); err != nil {
		t.Fatalf("WriteFile manifest error = %v", err)
	}
	return manifestPath, fixturesRoot
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func TestSnapshotFilesBindsDeliveredSymlinkContent(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "vendor"), 0o755); err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(root, "vendor", "input.txt")
	if err := os.Symlink(filepath.Join("vendor", "input.txt"), filepath.Join(root, "input.txt")); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
	var hashes []string
	for _, content := range []string{"one", "two"} {
		if err := os.WriteFile(input, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		files, err := snapshotFiles(root)
		if err != nil {
			t.Fatal(err)
		}
		hashes = append(hashes, files["input.txt"])
	}
	if hashes[0] == hashes[1] {
		t.Fatal("changed content behind a link was not noticed")
	}
}
