package tools

import (
	"slices"
	"strings"
	"testing"

	"google.golang.org/genai"
)

func TestTurnVerificationIsIndependentOfHeadlessPermissions(t *testing.T) {
	ctx := ContextWithTurnVerification(t.Context())
	if IsHeadlessInvocation(ctx) || HeadlessPermissionDenied(ctx) {
		t.Fatal("observing an interactive turn must not install headless policy")
	}
	assert := func(status string, labels ...string) {
		t.Helper()
		s := TurnVerification(ctx)
		if s.Status != status || !slices.Equal(s.OutcomeLabels(), labels) {
			t.Fatalf("want %s %v, got %+v", status, labels, s)
		}
	}
	call := &genai.FunctionCall{Name: "run_tests"}
	assert("not_run")
	ObserveHeadlessToolResult(ctx, call, NewPolicyBlockedResult(PolicyBlockPermission, "denied"))
	assert("denied", "run_tests")
	ObserveHeadlessToolResult(ctx, call, NewErrorResult("tests failed"))
	assert("failed", "run_tests")
	RecordHeadlessVerificationCheck(ctx, "build1", "go build ./...", "passed")
	assert("failed", "run_tests")
	ObserveHeadlessToolResult(ctx, call, NewSuccessResult("tests passed"))
	RecordHeadlessInspectionCheck(ctx, "git", "git diff --check", "passed")
	assert("passed", "go build ./...", "run_tests")
	ObserveHeadlessToolResult(ctx, &genai.FunctionCall{
		Name: "edit", Args: map[string]any{"file_path": "x.go"},
	}, NewSuccessResult("edited"))
	assert("not_run")
	skipped := NewSuccessResult("verification skipped")
	skipped.VerificationSkipped = true
	ObserveHeadlessToolResult(ctx, &genai.FunctionCall{Name: "verify_code"}, skipped)
	assert("not_run", "verify_code")
	cmd := &genai.FunctionCall{Name: "bash", Args: map[string]any{"command": "echo 'go test ./...'"}}
	ObserveHeadlessToolResult(ctx, cmd, NewSuccessResult("go test ./..."))
	if got := TurnVerification(ctx); got.Status != "not_run" {
		t.Fatalf("mistook echoed command for completed tests: %+v", got)
	}
	cmd.Args["command"] = "go test ./... -args private-input"
	ObserveHeadlessToolResult(ctx, cmd, NewSuccessResult("passed"))
	s := TurnVerification(ctx)
	if labels := s.OutcomeLabels(); s.Status != "passed" || len(labels) != 1 ||
		strings.Contains(labels[0], "private-input") {
		t.Fatalf("bad command label: %+v", s)
	}
	if next := TurnVerification(ContextWithTurnVerification(ctx)); next.Status != "not_run" || len(next.Checks) != 0 {
		t.Fatalf("subsequent turn inherited evidence: %+v", next)
	}
}
