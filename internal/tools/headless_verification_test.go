package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gokin/internal/permission"
	"gokin/internal/testkit"

	"google.golang.org/genai"
)

func TestHeadlessVerificationTracksOutcomesAndInvalidatesAfterEdits(t *testing.T) {
	ctx, state := ContextWithHeadlessPermissions(t.Context(), false, "acceptEdits")
	call := &genai.FunctionCall{Name: "bash", Args: map[string]any{"command": "go test ./... -args secret-value"}}
	ObserveHeadlessToolResult(ctx, call, NewPolicyBlockedResult(PolicyBlockPermission, "denied"))
	if state.Verification().Status != "denied" {
		t.Fatal("permission refusal lost")
	}
	ObserveHeadlessToolResult(ctx, call, NewErrorResult("test failed"))
	if state.Verification().Status != "failed" {
		t.Fatal("failed retry lost")
	}
	ObserveHeadlessToolResult(ctx, call, NewSuccessResult("passed"))
	if state.Verification().Status != "passed" {
		t.Fatal("successful retry did not replace earlier failure")
	}
	data, err := json.Marshal(state.Verification())
	if err != nil || strings.Contains(string(data), "secret-value") {
		t.Fatalf("raw arguments leaked: %s %v", data, err)
	}
	ObserveHeadlessToolResult(ctx, &genai.FunctionCall{Name: "bash", Args: map[string]any{"command": "printf changed > m.go"}}, NewSuccessResult("changed"))
	if state.Verification().Status != "not_run" {
		t.Fatal("a shell write retained verification of older code")
	}
	ObserveHeadlessToolResult(ctx, call, NewSuccessResult("passed"))
	ObserveHeadlessToolResult(ctx, &genai.FunctionCall{Name: "edit", Args: map[string]any{"file_path": "m.go"}}, NewSuccessResult("edited"))
	if state.Verification().Status != "not_run" {
		t.Fatal("a check before the last edit claimed to verify the new code")
	}
	skipped := NewSuccessResult("skipped")
	skipped.VerificationSkipped = true
	ObserveHeadlessToolResult(ctx, &genai.FunctionCall{Name: "verify_code"}, skipped)
	if state.Verification().Status != "not_run" {
		t.Fatal("skipped check claimed verification")
	}
	ObserveHeadlessToolResult(ctx, &genai.FunctionCall{Name: "bash", Args: map[string]any{"command": "go test ./...", "run_in_background": true}}, NewSuccessResult("task started"))
	if state.Verification().Status != "not_run" {
		t.Fatal("a background shell launch claimed completed verification")
	}
}

func TestHeadlessVerificationCommandRecognitionIsConservative(t *testing.T) {
	for _, command := range []string{"go test ./...", "cd pkg && go vet .", "npm run lint", "pytest", "python3 -m unittest", "cargo check"} {
		if !IsVerificationCommand(command) {
			t.Errorf("unrecognized check %q", command)
		}
	}
	for _, command := range []string{`echo 'go test passed'`, "git diff --check", "go test ./... || true", "go test ./... | cat", "false && go test ./...", "echo $(go test)", "go test; true", "cat test-results", "go test ./... &", "go test -n ./...", "go test -help", "pytest --collect-only"} {
		if IsVerificationCommand(command) {
			t.Errorf("unproven check accepted: %q", command)
		}
	}
}

func TestVerificationCommandLiteralShellSyntax(t *testing.T) {
	for _, command := range []string{
		"cd 'pkg with spaces' && go test -run '^Test(A|B)$' ./...",
		"python3 -B -m unittest discover -q",
		".venv/bin/python -I -m pytest -q",
		"node --test test/price.test.js",
		"go test -run 'TestHandler$' && echo ok",
	} {
		if !IsVerificationCommand(command) {
			t.Errorf("missed check %q", command)
		}
	}
	for _, command := range []string{
		"cd . # && go test ./...", "go test '--help'", "node --test --help",
		"python -c 'print(1)' -m unittest", "python3 -m pytest --co",
		"npm run test --if-present", "npm test -- --listTests",
		"go test > generated.go", "go test ./... && echo ok > foo.go",
		"pytest -k \"$FILTER\"", "go test -run $(echo Integration)", "ruff check --fix .",
	} {
		if IsVerificationCommand(command) {
			t.Errorf("unproven or mutating check accepted %q", command)
		}
	}
}

func TestVerificationAcceptsMergedOutputAndEnvironment(t *testing.T) {
	for _, command := range []string{
		"go test ./... 2>&1", "go vet . 2>&1 && go test ./... 2>&1 && echo ok",
		"CGO_ENABLED=0 go build ./...", "cd svc && GOOS=linux GOFLAGS='-mod=mod -count=1' go test ./... 2>&1",
		"DATABASE_URL='postgres://u:p@db/x' pytest -q",
	} {
		if !IsVerificationCommand(command) {
			t.Errorf("missed check %q", command)
		}
	}
	for _, command := range []string{
		"go test ./... 2>&1 | tail -20", "go test ./... >out.txt 2>&1", "go test ./... >&out.txt", "go test 2>&-",
		"CGO_ENABLED=0 go build ./... || true", "MODE=$(cat mode) go test ./...", "CGO_ENABLED=0",
		"PATH=/tmp/fake go test ./...", "MAKEFLAGS=n make test", "GOFLAGS=-n go build ./...", "GOFLAGS='-count=1 -n' go vet .",
		"PYTEST_ADDOPTS=--collect-only pytest", "npm_config_if_present=true npm run test", "RUSTC_WRAPPER=true cargo check",
		"LD_PRELOAD=x.so go test ./...",
	} {
		if IsVerificationCommand(command) {
			t.Errorf("unproven check accepted %q", command)
		}
	}
	// Recognition describes a finished command; it never authorizes one.
	for _, command := range []string{"go test ./... 2>&1", "CGO_ENABLED=0 go build ./...", "X=1 cat go.mod"} {
		if permission.IsSideEffectFreeBashCommand(command) {
			t.Errorf("%q became side-effect free", command)
		}
	}

	ctx := ContextWithTurnVerification(t.Context())
	for _, command := range []string{"go vet ./...", "go test ./... 2>&1", "DATABASE_URL='postgres://u:p w@db/x' CGO_ENABLED=0 go build ./..."} {
		ObserveHeadlessToolResult(ctx, &genai.FunctionCall{Name: "bash", Args: map[string]any{"command": command}}, NewSuccessResult("ok"))
	}
	summary := TurnVerification(ctx)
	labels := summary.OutcomeLabels()
	if want := []string{"DATABASE_URL=… CGO_ENABLED=… go build ./...", "go test ./... 2>&1", "go vet ./..."}; summary.Status != "passed" || !slices.Equal(labels, want) {
		t.Fatalf("receipt %s %q", summary.Status, labels)
	}
}

func TestHeadlessVerificationRedirectsNeverClaimAPass(t *testing.T) {
	for _, tc := range []struct {
		command string
		success bool
		want    string
	}{
		{"go test ./... > generated.go", true, "not_run"},
		{"go test ./... > generated.go", false, "failed"},
		{"pytest >> 'log file.txt'", false, "failed"},
		{"go test ./... && echo ok > foo.go", false, "not_run"},
		{"go test ./... > $(echo foo)", false, "not_run"},
		{"go test ./... < input", false, "not_run"},
	} {
		ctx, state := ContextWithHeadlessPermissions(t.Context(), false, "default")
		RecordHeadlessVerification(ctx, "previous", "passed")
		call := &genai.FunctionCall{Name: "bash", Args: map[string]any{"command": tc.command}}
		ObserveHeadlessToolResult(ctx, call, ToolResult{Success: tc.success, completedBashProcess: true})
		if got := state.Verification(); got.Status != tc.want {
			t.Errorf("%s: success=%v, got %+v, want %q", tc.command, tc.success, got, tc.want)
		}
	}
}

func TestHeadlessVerificationRecordsRealSkippedVerifier(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	if err := os.WriteFile(filepath.Join(work, "package.json"), []byte(`{"name":"no-check-scripts"}`), 0600); err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	reg.MustRegister(NewVerifyCodeTool(work))
	executor := NewExecutor(reg, nil, 0)
	ctx, state := ContextWithHeadlessPermissions(t.Context(), false, "default")
	result, err := executor.InvokeTool(ctx, "verify_code", map[string]any{"path": work})
	if err != nil || !result.Success || !result.VerificationSkipped || state.Verification().Status != "not_run" {
		t.Fatalf("skipped verifier=%+v receipt=%+v err=%v", result, state.Verification(), err)
	}
}
