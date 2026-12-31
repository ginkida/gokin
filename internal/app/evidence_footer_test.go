package app

import (
	"strings"
	"testing"

	"gokin/internal/tools"
)

func observedCheck(name, status string) tools.VerificationSummary {
	return tools.VerificationSummary{
		Status: status,
		Checks: []tools.VerificationCheck{{Name: name, Status: status}},
	}
}

func TestBuildResponseEvidenceFooter_EmptyTouchedPathsSkips(t *testing.T) {
	if got := buildResponseEvidenceFooter("Done.", nil, observedCheck("go test ./...", "passed")); got != nil {
		t.Errorf("expected empty footer with no touched paths, got %+v", got)
	}
}

func TestBuildResponseEvidenceFooter_Outcomes(t *testing.T) {
	tests := []struct {
		name, tool, status, wantStatus, label string
	}{
		{"no checks", "", "not_run", "not_run", ""},
		{"command", "bash: go test ./internal/app/", "passed", "passed", "go test ./internal/app/"},
		{"test runner", "run_tests", "passed", "passed", "run tests"},
		{"tool error", "verify_code", "failed", "failed", "verify code"},
		{"refused", "run_tests", "denied", "denied", "run tests"},
		{"skipped", "verify_code", "not_run", "not_run", "verify code"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checks := observedCheck(test.tool, test.status)
			got := buildResponseEvidenceFooter("Wrote the refactor.",
				[]string{"internal/app/foo.go", "internal/app/bar.go"}, checks)
			if got == nil || got.Files != "foo.go, bar.go" || got.Status != test.wantStatus || got.Checks != test.label {
				t.Fatalf("incorrect summary: %+v", got)
			}
		})
	}
}

func TestBuildResponseEvidenceFooter_FileCap(t *testing.T) {
	files := []string{"a.go", "b.go", "c.go", "d.go", "e.go", "f.go"}
	got := buildResponseEvidenceFooter("x", files, tools.VerificationSummary{})
	if got == nil || got.Files != "a.go, b.go, c.go, d.go (+2 more)" {
		t.Fatalf("expected first four files with overflow, got %+v", got)
	}
}

func TestBuildResponseEvidenceFooter_DedupExactFilenames(t *testing.T) {
	response := "Updated internal/app/foo.go and bar.go. All tests passed."
	files := []string{"internal/app/foo.go", "internal/app/bar.go"}
	check := observedCheck("go test ./internal/app/", "passed")
	if got := buildResponseEvidenceFooter(response, files, check); got != nil {
		t.Errorf("expected skip when response covers everything, got %+v", got)
	}
	for _, status := range []string{"failed", "denied", "not_run"} {
		got := buildResponseEvidenceFooter(response, files, observedCheck("go test ./internal/app/", status))
		if got == nil || got.Status != status {
			t.Fatalf("positive model claim hid the observed %s outcome: %+v", status, got)
		}
	}
}

func TestBuildResponseEvidenceFooter_ResponseNamesFilesButNotVerification(t *testing.T) {
	response := "Wrote foo.go and bar.go. Let me know if you want anything else."
	got := buildResponseEvidenceFooter(response, []string{"foo.go", "bar.go"}, observedCheck("npm run lint", "passed"))
	if got == nil || got.Status != "passed" || got.Checks != "npm run lint" {
		t.Errorf("missing successful check: %+v", got)
	}
}

func TestBuildResponseEvidenceFooter_ResponseAlreadySaysNotVerified(t *testing.T) {
	for _, response := range []string{
		"Updated foo.go. Not verified; tests were not run.",
		"Обновил foo.go. Тесты не запускались.",
		"Изменил foo.go, но не проверял — запусти тесты сам.",
	} {
		if got := buildResponseEvidenceFooter(response, []string{"foo.go"}, tools.VerificationSummary{}); got != nil {
			t.Errorf("expected skip for no-verification disclaimer %q, got %+v", response, got)
		}
	}
}

func TestBuildResponseEvidenceFooter_ResponseMentionsVerificationCommand(t *testing.T) {
	response := "Updated foo.go. Ran `go test ./internal/app` successfully."
	got := buildResponseEvidenceFooter(response, []string{"foo.go"}, observedCheck("go test ./internal/app", "passed"))
	if got != nil {
		t.Errorf("expected skip when response quotes the command, got %+v", got)
	}
}

func TestCompletionReviewUsesTheSameVerificationOutcomeAsTheFooter(t *testing.T) {
	a := &App{responseToolsUsed: []string{"verify_code", "run_tests"}, responseTouchedPaths: []string{"main.go"},
		responseCommands: []string{"git checkout main.go", "go test ./..."}}
	for _, status := range []string{"not_run", "failed", "denied", "passed"} {
		checks := tools.VerificationSummary{Status: status}
		if status != "not_run" {
			checks = observedCheck("run_tests", status)
		}
		ledger := a.snapshotResponseEvidence(checks).FormatForCompletionReview()
		footer := a.buildEvidenceFooterIfEnabled("Done.", checks)
		if footer == nil || footer.Status != status || !strings.Contains(ledger, "verification: "+status) {
			t.Fatalf("inconsistent outcome for %s: %+v\n%s", status, footer, ledger)
		}
		if strings.Contains(ledger, "verification: "+status+" · go test") {
			t.Fatal("a historical command replaced the observed result")
		}
	}
}

func TestFormatEvidenceCommand_HumanizesToolNames(t *testing.T) {
	cases := map[string]string{
		"verify_code":   "verify code",
		"run_tests":     "run tests",
		"go test ./...": "go test ./...",
	}
	for in, want := range cases {
		if got := formatEvidenceCommand(in); got != want {
			t.Fatalf("formatEvidenceCommand(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatEvidenceCommands_TruncatesLongCommand(t *testing.T) {
	long := "go test ./... -run TestSomeExtremelyLongTestName -v -count=1 -race"
	got := formatEvidenceCommands([]string{long}, 2)
	if !strings.HasSuffix(strings.TrimSpace(got), "...") {
		t.Errorf("expected truncation ellipsis: %q", got)
	}
	if len(got) > 55 {
		t.Errorf("expected ≤55 chars after truncation, got %d: %q", len(got), got)
	}
}

func TestUniquePaths_PreservesOrder(t *testing.T) {
	got := uniquePaths([]string{"a", "b", "a", "c", "b"})
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d", len(got), len(want))
	}
	for i, g := range got {
		if g != want[i] {
			t.Errorf("idx %d: got %q, want %q", i, g, want[i])
		}
	}
}
