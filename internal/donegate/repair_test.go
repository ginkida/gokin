package donegate

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"gokin/internal/tools"
)

func TestRepairStateRetainsFailedTargetsAndRejectsSkippedRechecks(t *testing.T) {
	var state RepairState
	// A later edit can move a previously failing target outside the
	// per-project limit or replace the target for verify_code.
	const failure = "verify_code@a"
	skipped := func(context.Context) (tools.ToolResult, error) {
		return tools.ToolResult{Success: true, VerificationSkipped: true}, nil
	}
	ok := func(context.Context) (tools.ToolResult, error) {
		return tools.ToolResult{Success: true}, nil
	}
	state.IncludeRechecks("root", []Check{
		{Name: "verify_code", target: "a", Run: skipped},
		{Name: "lint", Run: ok},
	})
	if todo, _ := state.Next([]Result{{Name: failure}}, 1, 3); len(todo) != 1 {
		t.Fatal("expected a repair")
	}
	checks := state.IncludeRechecks("root", []Check{{Name: "verify_code", target: "b", Run: ok}})
	if len(checks) != 2 || checks[1].key() != failure || !checks[1].requiredRecheck {
		t.Fatalf("wrong targets after repair: %+v", checks)
	}
	results := RunChecks(t.Context(), checks, 0, nil, nil)
	if Passed(results) || !results[0].Success || !results[1].Skipped || results[1].Name != failure {
		t.Fatalf("skipped failure was lost: %+v", results)
	}
	if todo, _ := state.Next(results, 2, 3); len(todo) != 0 {
		t.Fatal("skipped recheck prompted the model again")
	}
	fresh := []Check{{Name: "verify_code", target: "a", Run: ok}}
	checks = state.IncludeRechecks("root", fresh)
	if len(checks) != 1 || !checks[0].requiredRecheck || fresh[0].requiredRecheck ||
		!Passed(RunChecks(t.Context(), checks, 0, nil, nil)) {
		t.Fatal("expected one fresh check without mutating the caller's slice")
	}
	if got := state.IncludeRechecks("other", nil); len(got) != 0 {
		t.Fatal("check escaped its original workspace")
	}
	if todo, _ := state.Next([]Result{{Name: failure}}, 1, 3); len(todo) != 1 || state.Attempts != 2 {
		t.Fatal("another checkout should have fresh checks and the original task budget")
	}
	state.ClearFailures()
	if state.Attempts != 2 || len(state.IncludeRechecks("other", nil)) != 0 {
		t.Fatal("passing a recheck should only release its targets")
	}
}

func TestFailureDetailKeepsAssertionAndRemovesSecrets(t *testing.T) {
	result := Result{
		Error: "exit status 1",
		Content: "DEMO_API_KEY=secret-fixture-12345678\n" + strings.Repeat("界", 500) +
			"\n\x1b[31mAssertionError:\u202e 5 != 0\x1b[0m",
	}
	detail := result.FailureDetail()
	if !strings.Contains(detail, "exit status 1") || !strings.Contains(detail, "AssertionError: 5 != 0") ||
		strings.Contains(detail, "secret-fixture") || strings.ContainsAny(detail, "\r\n\x1b\u202e") ||
		!utf8.ValidString(detail) || utf8.RuneCountInString(detail) > 280 {
		t.Fatalf("unexpected failure detail %q", detail)
	}
}

func TestBuildFixPromptAvoidsDuplicateOutputAndRefreshesReads(t *testing.T) {
	const diagnostic = "SyntaxError: invalid syntax"
	r := Result{Name: "verify_code", Error: "Verification failed:\n" + diagnostic, Content: diagnostic}
	prompt := BuildFixPrompt("fix the parser", []Result{r}, 1, 2)
	if strings.Count(prompt, diagnostic) != 1 || strings.Count(r.FailureDetail(), diagnostic) != 1 ||
		!strings.Contains(prompt, "Use read") {
		t.Fatalf("expected one diagnostic and the read-before-edit instruction: %q", prompt)
	}
}

func TestRepairStateSkipsInnerToolDeadline(t *testing.T) {
	const message = "command timed out after 1s"
	checks := []Check{{Name: "compile", Run: func(context.Context) (tools.ToolResult, error) {
		return tools.ToolResult{Error: message, TimedOut: true}, nil
	}}}
	results := RunChecks(t.Context(), checks, 0, nil, nil)
	if len(results) != 1 || !results[0].TimedOut || results[0].Error != message || Passed(results) {
		t.Fatalf("inner timeout was misreported: %+v", results)
	}
	var state RepairState
	if todo, _ := state.Next(results, 1, 3); len(todo) != 0 || state.Attempts != 0 {
		t.Fatal("an inner deadline should not cost an auto-fix attempt")
	}
}

func TestRepairStateRequiresProgressAndFiltersDeniedChecks(t *testing.T) {
	timeout := RunChecks(t.Context(), []Check{{
		Name: "integration",
		Run:  func(context.Context) (tools.ToolResult, error) { return tools.ToolResult{}, context.DeadlineExceeded },
	}}, 0, nil, nil)
	limited := append(timeout,
		Result{Name: "lint", PolicyBlock: &tools.PolicyBlock{Kind: tools.PolicyBlockPermission}, Error: "denied"},
		Result{Name: "dry-run", Skipped: true}, Result{Name: "build", Success: true})
	var repair RepairState
	if _, reason := repair.Next(limited, 1, 3); reason == "" || repair.Attempts != 0 {
		t.Fatalf("unavailable checks consumed an attempt: %+v", repair)
	}
	failed := append(limited, Result{Name: "tests", Content: "assertion failed"})
	if todo, reason := repair.Next(failed, 1, 3); len(todo) != 1 || todo[0].Name != "tests" || reason != "" {
		t.Fatalf("unexpected repair plan: %+v %s", todo, reason)
	}
	if _, reason := repair.Next(failed, 1, 3); !strings.Contains(reason, "same checks") || repair.Attempts != 1 {
		t.Fatal("no-op repair prompted the model again")
	}
	if todo, _ := repair.Next(failed, 2, 3); len(todo) != 1 || repair.Attempts != 2 {
		t.Fatal("editing the same file should permit another repair")
	}
	if todo, _ := repair.Next([]Result{{Name: "other"}}, 2, 3); len(todo) != 1 || repair.Attempts != 3 {
		t.Fatal("new failure should permit another repair")
	}
	if todo, _ := repair.Next(failed, 3, 3); len(todo) != 0 || repair.Attempts != 3 {
		t.Fatal("repair exceeded its budget")
	}
}

func TestBuildFixPromptBoundsDiagnosticsAndKeepsFailureTail(t *testing.T) {
	const secret = "DEMO_API_KEY=secret-fixture-12345678"
	checks := []Result{{Name: "irrelevant", PolicyBlock: &tools.PolicyBlock{Kind: tools.PolicyBlockPermission}},
		{Name: "tests", Error: "exit status 1",
			Content: "test_price.py\n" + secret + "\n" + strings.Repeat("世界", 3000) + "\nAssertionError: 5 != 0"}}
	for range 30 {
		checks = append(checks, Result{Name: "other", Content: strings.Repeat("x", 5000)})
	}
	prompt := BuildFixPrompt("fix the boundary", checks, 2, 3)
	for _, want := range []string{
		"test_price.py", "AssertionError: 5 != 0", "[REDACTED]", "more failed checks omitted", "2/3",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("missing %q", want)
		}
	}
	if !utf8.ValidString(prompt) || utf8.RuneCountInString(prompt) > fixDiagnosticLimit+1000 ||
		strings.Contains(prompt, "secret-fixture") || strings.Contains(prompt, "irrelevant") {
		t.Error("repair prompt contained oversized, invalid or restricted diagnostics")
	}
}
