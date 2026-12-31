package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gokin/internal/config"
	"gokin/internal/donegate"
	"gokin/internal/testkit"
	"gokin/internal/tools"
)

func TestDoneGateReportSeparatesSkippedAndDeniedChecks(t *testing.T) {
	got := formatDoneGateReport([]donegate.Result{
		{Name: "vet", Success: true},
		{Name: "dry", Success: true, Skipped: true},
		{Name: "lint", PolicyBlock: &tools.PolicyBlock{Kind: tools.PolicyBlockPermission}, Error: "sensitive-policy-input"},
		{Name: "slow", TimedOut: true, Error: "check timed out"},
		{Name: "unit", Error: "assertion failed"},
	}, 1)
	for _, want := range []string{
		"1 passed, 2 failed, 1 skipped, 1 denied",
		"dry: SKIP", "lint: DENIED", "slow: TIMEOUT", "unit: FAIL",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
	if strings.Contains(got, "sensitive-policy-input") {
		t.Fatal("raw denial leaked into report")
	}
}

func TestDoneGateStopsNoOpRepairsAndRechecksNewPackages(t *testing.T) {
	for _, mode := range []string{"unchanged", "new_package", "flaky_pass"} {
		t.Run(mode, func(t *testing.T) {
			a, executor, model, bash := callerReviewGateApp(t)
			executor.SetWorkDir(a.workDir)
			a.registry.MustRegister(tools.NewWriteTool(a.workDir))
			path := filepath.Join(a.workDir, "other", "value.go")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			failure := tools.NewErrorResultWithContext("exit status 1", "value.go:3: unknown identifier")
			ok := tools.NewSuccessResult("ok")
			bash.results = []tools.ToolResult{failure, ok, ok, ok, ok, ok, ok}
			if mode == "unchanged" {
				bash.results[3] = failure
			} else if mode == "new_package" {
				model.EnqueueToolCall("write", map[string]any{"file_path": path, "content": "package other\n"})
			}
			model.EnqueueText("Resolved.")
			ctx, state := tools.ContextWithHeadlessPermissions(t.Context(), false, "acceptEdits")
			passed := a.enforceDoneGate(ctx, "Fix m.go")
			wantCalls, wantChecks, wantStatus := 1, 6, "passed"
			switch mode {
			case "unchanged":
				wantStatus = "failed"
			case "new_package":
				wantCalls, wantChecks = 2, 7
			}
			calls := model.Calls()
			if passed != (mode != "unchanged") || len(calls) != wantCalls || bash.CallCount() != wantChecks ||
				state.Verification().Status != wantStatus {
				t.Fatalf("passed=%v requests=%d checks=%d receipt=%+v", passed, len(calls), bash.CallCount(), state.Verification())
			}
			if !strings.Contains(calls[0].Message, "unknown identifier") {
				t.Fatal("repair prompt lost the diagnostic")
			}
		})
	}
}

func TestDoneGatePolicyBareIsDisabledWithoutMutatingConfig(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Bare = true
	cfg.DoneGate.Enabled = true
	app := &App{config: cfg}

	if policy := app.doneGatePolicy(); policy.Enabled {
		t.Fatalf("bare done-gate policy = %+v, want disabled", policy)
	}
	if !cfg.DoneGate.Enabled {
		t.Fatal("bare policy mutated persistent done-gate setting")
	}
}

func TestAppRecordResponseTouchedPaths_TracksSuccessfulMutationsOnly(t *testing.T) {
	dir := t.TempDir()
	app := &App{workDir: dir}

	app.recordResponseTouchedPaths("read", map[string]any{
		"file_path": filepath.Join(dir, "README.md"),
	}, tools.ToolResult{Success: true})
	app.recordResponseTouchedPaths("edit", map[string]any{
		"file_path": filepath.Join(dir, "internal", "app.go"),
	}, tools.ToolResult{Success: false})
	app.recordResponseTouchedPaths("edit", map[string]any{
		"file_path": filepath.Join(dir, "internal", "app.go"),
	}, tools.ToolResult{Success: true})
	app.recordResponseTouchedPaths("write", map[string]any{
		"file_path": filepath.Join(dir, "internal", "app.go"),
	}, tools.ToolResult{Success: true})
	app.recordResponseTouchedPaths("move", map[string]any{
		"source":      filepath.Join(dir, "internal", "old.go"),
		"destination": filepath.Join(dir, "internal", "new.go"),
	}, tools.ToolResult{Success: true})

	got := app.snapshotResponseTouchedPaths()
	want := []string{"internal/app.go", "internal/new.go", "internal/old.go"}
	if len(got) != len(want) {
		t.Fatalf("touched paths = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("touched paths[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestAppRecordResponseTouchedPaths_MergesWrittenPaths pins the v0.100.73 #2
// fix: a batch/refactor pattern-mode edit carries its targets as a "files" LIST
// or no path args at all, so its writes are self-declared via written_paths. The
// done-gate must merge those with the arg-side paths — otherwise a batch that
// broke a module records only an unrelated README write, the git ground-truth
// fallback is suppressed, and the broken module's checks are skipped (false PASS).
func TestAppRecordResponseTouchedPaths_MergesWrittenPaths(t *testing.T) {
	dir := t.TempDir()
	app := &App{workDir: dir}

	// A batch edit that broke packages/b (declared via written_paths — no scalar
	// path arg), plus an unrelated README write in the same turn.
	app.recordResponseTouchedPaths("batch", map[string]any{
		"operation": "replace",
	}, tools.NewSuccessResultWithData("done", map[string]any{
		"written_paths": []string{
			filepath.Join(dir, "packages", "b", "index.ts"),
			filepath.Join(dir, "packages", "b", "util.ts"),
		},
	}))
	app.recordResponseTouchedPaths("write", map[string]any{
		"file_path": filepath.Join(dir, "README.md"),
	}, tools.ToolResult{Success: true})

	got := app.snapshotResponseTouchedPaths()
	want := []string{"README.md", "packages/b/index.ts", "packages/b/util.ts"}
	if len(got) != len(want) {
		t.Fatalf("touched paths = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("touched paths[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestRunDoneGateChecks_RecordsSuccessfulVerificationEvidence(t *testing.T) {
	app := &App{}

	results := donegate.RunChecks(context.Background(), []donegate.Check{
		{
			Name:     "go_vet@.",
			Evidence: "go vet .",
			Run: func(context.Context) (tools.ToolResult, error) {
				return tools.NewSuccessResult("ok"), nil
			},
		},
	}, 0, app.reportDoneGateProgress, app.recordResponseVerificationEvidence)

	if len(results) != 1 || !results[0].Success {
		t.Fatalf("results = %+v, want one successful result", results)
	}

	got := app.snapshotResponseCommands()
	if len(got) != 1 || got[0] != "go vet ." {
		t.Fatalf("response commands = %v, want [go vet .]", got)
	}
}

func TestRunDoneGateChecks_DoesNotRecordFailedVerificationEvidence(t *testing.T) {
	app := &App{}

	results := donegate.RunChecks(context.Background(), []donegate.Check{
		{
			Name:     "go_vet@.",
			Evidence: "go vet .",
			Run: func(context.Context) (tools.ToolResult, error) {
				return tools.ToolResult{Success: false, Error: "vet failed"}, nil
			},
		},
	}, 0, app.reportDoneGateProgress, app.recordResponseVerificationEvidence)

	if len(results) != 1 || results[0].Success {
		t.Fatalf("results = %+v, want one failed result", results)
	}
	if got := app.snapshotResponseCommands(); len(got) != 0 {
		t.Fatalf("failed check should not record verification evidence, got %v", got)
	}
}

func TestDoneGateResultSummaryFormatsCounts(t *testing.T) {
	cases := []struct {
		passed int
		failed int
		want   string
	}{
		{passed: 3, failed: 0, want: "3 passed"},
		{passed: 0, failed: 2, want: "2 failed"},
		{passed: 3, failed: 1, want: "3 passed, 1 failed"},
	}

	for _, c := range cases {
		if got := formatDoneGateResultSummary(c.passed, c.failed); got != c.want {
			t.Fatalf("formatDoneGateResultSummary(%d,%d) = %q, want %q", c.passed, c.failed, got, c.want)
		}
	}
}

func TestFormatDoneGateResultSummary(t *testing.T) {
	cases := []struct {
		passed, failed int
		want           string
	}{
		{3, 0, "3 passed"},
		{0, 2, "2 failed"},
		{2, 1, "2 passed, 1 failed"},
		{0, 0, "0 passed"}, // edge: no results — falls into "failed == 0" branch
	}
	for _, tc := range cases {
		got := formatDoneGateResultSummary(tc.passed, tc.failed)
		if got != tc.want {
			t.Errorf("formatDoneGateResultSummary(%d, %d) = %q, want %q",
				tc.passed, tc.failed, got, tc.want)
		}
	}
}

func TestRunDoneGateAutoFixAccountsInternalModelUsage(t *testing.T) {
	mock := testkit.NewMockClient().EnqueueText("fixed the verification failure")
	application, _ := newHeadlessPolicyTestApp(t, mock, &appHeadlessScriptedTool{name: "unused"})

	err := application.runDoneGateAutoFix(context.Background(), "fix the project", []donegate.Result{
		{Name: "go_test", DisplayName: "go test", Success: false, Error: "tests failed"},
	}, 1, 1)
	if err != nil {
		t.Fatalf("runDoneGateAutoFix: %v", err)
	}
	stats := application.GetTokenStats()
	if stats.InputTokens != 10 || stats.OutputTokens == 0 {
		t.Fatalf("auto-fix usage was not accounted: %+v", stats)
	}
}
