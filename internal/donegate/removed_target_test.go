package donegate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gokin/internal/testkit"
	"gokin/internal/tools"
)

func writeFixture(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// hostTool runs real commands with the host's warm build cache; the bash tool
// gives every new workspace an empty one.
type hostTool struct{ doneGateStubTool }

func (h *hostTool) Execute(ctx context.Context, args map[string]any) (tools.ToolResult, error) {
	command, _ := args["command"].(string)
	dir, _ := args["path"].(string)
	if h.name == "run_tests" {
		command = "go test ./..."
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	return tools.ToolResult{Success: err == nil, Content: string(output)}, nil
}

func shellRegistry() *tools.Registry {
	registry := tools.NewRegistry()
	registry.MustRegister(&hostTool{doneGateStubTool{name: "bash"}})
	registry.MustRegister(&hostTool{doneGateStubTool{name: "run_tests"}})
	return registry
}

func checksFor(work string, touched ...string) []Check {
	return BuildChecks(shellRegistry(), work, "update the code", []string{"edit"},
		DetectProfileWithTouchedPaths(work, touched), Policy{Mode: "strict"})
}

func checkKeys(checks []Check) string {
	var keys []string
	for _, check := range checks {
		if !strings.HasPrefix(check.Name, "git_") {
			keys = append(keys, check.key())
		}
	}
	slices.Sort(keys)
	return strings.Join(keys, " ")
}

func TestDeletedGoPackageIsVerifiedThroughItsModule(t *testing.T) {
	const mod, pkg = "module example.com/demo\n\ngo 1.23\n", "package old\n\nfunc F() {}\n"
	for _, tc := range []struct {
		name   string
		files  map[string]string
		touch  []string
		want   string
		passed bool
	}{
		{"directory gone", map[string]string{"go.mod": mod, "main.go": "package main\n\nfunc main() {}\n"},
			[]string{"old/a.go"}, "go_vet@. run_tests@go@.", true},
		{"directory without Go files", map[string]string{"go.mod": mod, "main.go": "package main\n\nfunc main() {}\n", "old/README": "x"},
			[]string{"old/a.go", "main.go"}, "go_vet@. run_tests@go@.", true},
		{"broken importer", map[string]string{"go.mod": mod, "main.go": "package main\n\nimport _ \"example.com/demo/old\"\n\nfunc main() {}\n"},
			[]string{"old/a.go"}, "go_vet@. run_tests@go@.", false},
		{"tests stay targeted", map[string]string{"go.mod": mod, "kept/a.go": pkg},
			[]string{"kept/a.go", "old/a.go"}, "go_vet@. go_vet@kept run_tests@go@kept", true},
		{"nested module", map[string]string{"go.mod": mod, "a.go": pkg, "sub/go.mod": "module example.com/sub\n\ngo 1.23\n", "sub/b.go": pkg},
			[]string{"sub/old/a.go"}, "go_vet@sub run_tests@go@sub", true},
		{"last package of the module", map[string]string{"go.mod": mod}, []string{"old/a.go"}, "go_vet@.", true},
		{"module file without a root package", map[string]string{"go.mod": mod, "kept/a.go": pkg},
			[]string{"go.mod"}, "go_vet@. run_tests@go@.", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := testkit.ResolvedTempDir(t)
			writeFixture(t, work, tc.files)
			checks := checksFor(work, tc.touch...)
			if got := checkKeys(checks); got != tc.want {
				t.Fatalf("checks = %q, want %q", got, tc.want)
			}
			if results := RunChecks(t.Context(), checks, 0, nil, nil); Passed(results) != tc.passed {
				t.Fatalf("passed != %v: %+v", tc.passed, results)
			}
		})
	}
}

func TestRepairMayRemoveTheFailingProject(t *testing.T) {
	const bad = "package old\n\nfunc F() { undefined() }\n"
	for name, remove := range map[string][]string{
		"directory":        {"old"},
		"module file":      {"old/go.mod"},
		"last Go file":     {"old/x.go"},
		"nothing (failed)": nil,
	} {
		t.Run(name, func(t *testing.T) {
			work := testkit.ResolvedTempDir(t)
			writeFixture(t, work, map[string]string{
				"a/go.mod": "module example.com/a\n\ngo 1.23\n", "a/x.go": "package a\n",
				"old/go.mod": "module example.com/old\n\ngo 1.23\n", "old/x.go": bad,
			})
			var state RepairState
			results := RunChecks(t.Context(), state.IncludeRechecks(work, checksFor(work, "old/x.go")), 0, nil, nil)
			if failed, reason := state.Next(results, 1, 3); len(failed) == 0 {
				t.Fatalf("expected a repair: %s %+v", reason, results)
			}
			for _, path := range remove {
				if err := os.RemoveAll(filepath.Join(work, path)); err != nil {
					t.Fatal(err)
				}
			}
			// The fresh list covers only a/, as if old/ were out of its limit.
			checks := state.IncludeRechecks(work, checksFor(work, "a/x.go"))
			results = RunChecks(t.Context(), checks, 0, nil, nil)
			if retained := strings.Contains(checkKeys(checks), "old"); retained != (remove == nil) || Passed(results) != (remove != nil) {
				t.Fatalf("checks=%q results=%+v", checkKeys(checks), results)
			}
		})
	}
}

func TestFailedDryRunIsRepairedAndCleared(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("requires local make")
	}
	work := testkit.ResolvedTempDir(t)
	writeFixture(t, work, map[string]string{"Makefile": "all:\n    echo spaces\n"})
	ctx, receipt := tools.ContextWithHeadlessPermissions(t.Context(), false, "default")
	var state RepairState
	results := RunChecks(ctx, state.IncludeRechecks(work, checksFor(work, "Makefile")), 0, nil, nil)
	if results[0].Success || results[0].Skipped || receipt.Verification().Status != "failed" {
		t.Fatalf("a failed dry run was skipped: %+v", results)
	}
	if failed, reason := state.Next(results, 1, 3); len(failed) != 1 {
		t.Fatalf("no repair: %s", reason)
	}
	writeFixture(t, work, map[string]string{"Makefile": "all:\n\techo tab\n"})
	results = RunChecks(ctx, state.IncludeRechecks(work, checksFor(work, "Makefile")), 0, nil, nil)
	// It clears its failure, but still proves no build.
	if !Passed(results) || !results[0].Skipped || receipt.Verification().Status != "not_run" {
		t.Fatalf("repaired dry run: %+v receipt=%+v", results, receipt.Verification())
	}
}

func TestHookRewrittenFailureIsRepairedByTheSameCommand(t *testing.T) {
	run := func(command string, success bool) []Check {
		return []Check{{Name: "go_vet@.", Run: func(context.Context) (tools.ToolResult, error) {
			return tools.ToolResult{Success: success, HookUpdatedInput: map[string]any{"command": command}}, nil
		}}}
	}
	for _, tc := range []struct {
		recheck string
		passed  bool
	}{{"rtk go vet .", true}, {"echo skipped", false}} {
		var state RepairState
		results := RunChecks(t.Context(), state.IncludeRechecks("root", run("rtk go vet .", false)), 0, nil, nil)
		if failed, reason := state.Next(results, 1, 3); len(failed) != 1 {
			t.Fatalf("no repair: %s", reason)
		}
		results = RunChecks(t.Context(), state.IncludeRechecks("root", run(tc.recheck, true)), 0, nil, nil)
		if Passed(results) != tc.passed || !results[0].Skipped {
			t.Fatalf("%s: %+v", tc.recheck, results)
		}
	}
}
