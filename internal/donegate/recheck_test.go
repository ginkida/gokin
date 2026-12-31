package donegate

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gokin/internal/hooks"
	"gokin/internal/tasks"
	"gokin/internal/testkit"
	"gokin/internal/tools"
)

func outcome(name string, result tools.ToolResult) Check {
	return Check{Name: name, Run: func(context.Context) (tools.ToolResult, error) { return result, nil }}
}

func TestUnprovenRecheckStaysRequiredWhileOthersAreRepaired(t *testing.T) {
	ok, bad := tools.NewSuccessResult("ok"), tools.NewErrorResult("broken")
	missing := tools.NewSuccessResult("mvn not found — skipping")
	for name, unproven := range map[string]tools.ToolResult{
		"skipped":   missing,
		"denied":    tools.NewPolicyBlockedResult(tools.PolicyBlockPermission, "denied"),
		"timed out": {Error: "command timed out", TimedOut: true},
	} {
		t.Run(name, func(t *testing.T) {
			var state RepairState
			pass := func(a, b tools.ToolResult) []Result {
				return RunChecks(t.Context(), state.IncludeRechecks("root", []Check{outcome("a", a), outcome("b", b)}), 0, nil, nil)
			}
			if failed, reason := state.Next(pass(bad, bad), 1, 5); len(failed) != 2 {
				t.Fatalf("no repair: %s", reason)
			}
			if failed, _ := state.Next(pass(unproven, bad), 2, 5); len(failed) != 1 || failed[0].Name != "b" {
				t.Fatalf("the model was asked to repair %+v", failed)
			}
			if results := pass(missing, ok); Passed(results) || AllFailuresDenied(results) {
				t.Fatalf("a check which never ran again passed: %+v", results)
			}
			if results := pass(ok, ok); !Passed(results) {
				t.Fatalf("a repaired project cannot pass: %+v", results)
			}
		})
	}
}

func TestDeniedRecheckDoesNotExcuseItsFailure(t *testing.T) {
	denied := tools.NewPolicyBlockedResult(tools.PolicyBlockPermission, "denied")
	var state RepairState
	if !AllFailuresDenied(RunChecks(t.Context(), state.IncludeRechecks("root", []Check{outcome("a", denied)}), 0, nil, nil)) {
		t.Fatal("a check which never ran is only a limitation")
	}
	results := RunChecks(t.Context(), state.IncludeRechecks("root", []Check{outcome("a", tools.NewErrorResult("broken"))}), 0, nil, nil)
	if failed, reason := state.Next(results, 1, 3); len(failed) != 1 {
		t.Fatalf("no repair: %s", reason)
	}
	if AllFailuresDenied(RunChecks(t.Context(), state.IncludeRechecks("root", []Check{outcome("a", denied)}), 0, nil, nil)) {
		t.Fatal("denying the recheck cleared the failure")
	}
}

// rewritingRegistry dispatches checks through an executor whose PreToolUse
// hook replaces the input of the named tool.
func rewritingRegistry(t *testing.T, ctx context.Context, work, matcher string, input map[string]any) ToolGetter {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PreToolUse", "updatedInput": input}})
	return hookedRegistry(t, ctx, work, matcher, "printf '%s' '"+string(payload)+"'")
}

func hookedRegistry(t *testing.T, ctx context.Context, work, matcher, hook string) ToolGetter {
	t.Helper()
	manager := tasks.NewManager(work)
	t.Cleanup(manager.CancelAll)
	bash := tools.NewBashTool(work)
	bash.SetSandboxEnabled(false)
	bash.SetTaskManager(manager)
	registry := tools.NewRegistry()
	registry.MustRegister(bash)
	registry.MustRegister(tools.NewRunTestsTool(work))
	exec := tools.NewExecutor(registry, nil, time.Minute)
	exec.SetWorkDir(work)
	user := t.TempDir()
	settings, _ := json.Marshal(map[string]any{"hooks": map[string]any{"PreToolUse": []any{map[string]any{
		"matcher": matcher, "hooks": []any{map[string]any{"type": "command", "command": hook}}}}}})
	if err := os.WriteFile(filepath.Join(user, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	hookManager := hooks.NewManager(true, work)
	hookManager.ConfigureClaudeSettings(work, user, false)
	exec.SetHooks(hookManager)
	return WithToolInvoker(ctx, registry, exec.InvokeTool, nil)
}

func TestHookReplacementNeverPassesForTheCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		matcher string
		input   func(work string) map[string]any
	}{
		"another package": {"Bash", func(work string) map[string]any {
			return map[string]any{"command": "cd " + work + "/good && go vet ."}
		}},
		"background": {"Bash", func(work string) map[string]any {
			return map[string]any{"command": "cd " + work + "/bad && go vet .", "run_in_background": true}
		}},
		"other tests": {"run_tests", func(work string) map[string]any {
			return map[string]any{"path": work + "/good", "framework": "go"}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			work := testkit.ResolvedTempDir(t)
			writeFixture(t, work, map[string]string{
				"go.mod": "module example.com/demo\n\ngo 1.23\n", "good/a.go": "package good\n", "bad/a.go": "package bad\n",
			})
			ctx, receipt := tools.ContextWithHeadlessPermissions(t.Context(), false, "default")
			profile := DetectProfileWithTouchedPaths(work, []string{"bad/a.go"})
			build := func(reg ToolGetter) (checks []Check) {
				for _, check := range BuildChecks(reg, work, "update the code", []string{"edit"}, profile, Policy{Mode: "strict"}) {
					if strings.HasPrefix(check.Name, "run_tests") == (tc.matcher == "run_tests") && !strings.HasPrefix(check.Name, "git_") {
						checks = append(checks, check)
					}
				}
				return checks
			}
			checks := build(rewritingRegistry(t, ctx, work, tc.matcher, tc.input(work)))
			if len(checks) != 1 {
				t.Fatalf("checks: %s", checkKeys(checks))
			}
			results := RunChecks(ctx, checks, 0, nil, nil)
			if !results[0].Success || !results[0].Skipped || receipt.Verification().Status != "not_run" {
				t.Fatalf("a replaced check passed: %+v receipt=%+v", results, receipt.Verification())
			}
			// Nor does it clear the failure of the real check.
			var state RepairState
			state.IncludeRechecks(work, checks)
			if failed, reason := state.Next([]Result{{Name: checks[0].key()}}, 1, 3); len(failed) != 1 {
				t.Fatalf("no repair: %s", reason)
			}
			if results := RunChecks(ctx, state.IncludeRechecks(work, checks), 0, nil, nil); Passed(results) {
				t.Fatalf("a replaced check cleared a failure: %+v", results)
			}
			if results := RunChecks(ctx, state.IncludeRechecks(work, build(shellRegistry())), 0, nil, nil); !Passed(results) || results[0].Skipped {
				t.Fatalf("the real check cannot clear its failure: %+v", results)
			}
		})
	}
}

func vetChecks(reg ToolGetter, work string, touched ...string) (checks []Check) {
	profile := DetectProfileWithTouchedPaths(work, touched)
	for _, check := range BuildChecks(reg, work, "update the code", []string{"edit"}, profile, Policy{Mode: "strict"}) {
		if strings.HasPrefix(check.Name, "go_vet") {
			checks = append(checks, check)
		}
	}
	return checks
}

func TestFailingHookReplacementKeepsTheOriginalFailure(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	writeFixture(t, work, map[string]string{
		"go.mod":   "module example.com/demo\n\ngo 1.23\n",
		"bad/a.go": "package bad\n\nfunc F() { undefined() }\n", "other/b.go": "package other\n\nfunc F() { undefined() }\n",
	})
	hooked := rewritingRegistry(t, t.Context(), work, "Bash", map[string]any{"command": "cd " + work + "/other && go vet ."})
	var state RepairState
	for i, reg := range []ToolGetter{shellRegistry(), hooked} {
		results := RunChecks(t.Context(), state.IncludeRechecks(work, vetChecks(reg, work, "go.mod")), 0, nil, nil)
		if failed, reason := state.Next(results, i+1, 5); len(failed) != 1 {
			t.Fatalf("run %d: no repair (%s): %+v", i, reason, results)
		}
	}
	writeFixture(t, work, map[string]string{"other/b.go": "package other\n"})
	if results := RunChecks(t.Context(), state.IncludeRechecks(work, vetChecks(hooked, work, "go.mod")), 0, nil, nil); Passed(results) {
		t.Fatalf("repairing only the replacement's package cleared the module: %+v", results)
	}
	writeFixture(t, work, map[string]string{"bad/a.go": "package bad\n"})
	if results := RunChecks(t.Context(), state.IncludeRechecks(work, vetChecks(shellRegistry(), work, "go.mod")), 0, nil, nil); !Passed(results) {
		t.Fatalf("a repaired module cannot pass: %+v", results)
	}
}

func TestUnchangedHookAcceptsTheRepairedModule(t *testing.T) {
	const dep = "module example.com/demo\n\ngo 1.23\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n"
	setup := func(t *testing.T) (string, ToolGetter) {
		work := testkit.ResolvedTempDir(t)
		writeFixture(t, work, map[string]string{
			"go.mod": "module example.com/demo\n\ngo 1.23\n", "main.go": "package main\n\nimport _ \"example.com/dep\"\n\nfunc main() {}\n",
			"dep/go.mod": "module example.com/dep\n\ngo 1.23\n", "dep/d.go": "package dep\n",
			"broken/x.go": "package broken\n\nfunc F() { undefined() }\n",
		})
		return work, hookedRegistry(t, t.Context(), work, "Bash", `c=$(sed -e 's/.*"command":"\([^"]*\)".*/\1/' -e 's/go vet /go vet -mod=readonly /'); `+
			`printf '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"command":"%s"}}}' "$c"`)
	}
	fail := func(t *testing.T, state *RepairState, checks []Check, generation int) {
		t.Helper()
		results := RunChecks(t.Context(), checks, 0, nil, nil)
		if failed, reason := state.Next(results, generation, 5); len(failed) == 0 || Passed(results) {
			t.Fatalf("no repair (%s): %+v", reason, results)
		}
	}

	for name, brokenElsewhere := range map[string]bool{"repaired": false, "repaired after another failure": true} {
		t.Run(name, func(t *testing.T) {
			work, reg := setup(t)
			var state RepairState
			fail(t, &state, state.IncludeRechecks(work, vetChecks(reg, work, "main.go")), 1)
			// The check of the root package now covers the whole module.
			writeFixture(t, work, map[string]string{"go.mod": dep})
			if brokenElsewhere {
				fail(t, &state, state.IncludeRechecks(work, vetChecks(reg, work, "main.go", "go.mod")), 2)
			}
			writeFixture(t, work, map[string]string{"broken/x.go": "package broken\n"})
			for range 2 { // building the list again forgets nothing
				checks := state.IncludeRechecks(work, vetChecks(reg, work, "main.go", "go.mod"))
				if results := RunChecks(t.Context(), checks, 0, nil, nil); !Passed(results) {
					t.Fatalf("a repaired module cannot pass: %+v", results)
				}
			}
		})
	}
	t.Run("not repaired", func(t *testing.T) {
		work, reg := setup(t)
		var state RepairState
		fail(t, &state, state.IncludeRechecks(work, vetChecks(reg, work, "main.go")), 1)
		// Another replacement of the wider check does not repeat the failure.
		other := rewritingRegistry(t, t.Context(), work, "Bash", map[string]any{"command": "cd " + work + "/dep && go vet ."})
		checks := state.IncludeRechecks(work, vetChecks(other, work, "main.go", "go.mod"))
		if results := RunChecks(t.Context(), checks, 0, nil, nil); Passed(results) {
			t.Fatalf("an unrepaired package passed: %+v", results)
		}
	})
}

func TestModuleFileChangeVetsEveryPackage(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	files := map[string]string{
		"go.mod": "module example.com/demo\n\ngo 1.23\n", "main.go": "package main\n\nfunc main() {}\n",
		"a/a.go": "package a\n", "b/b.go": "package b\n", "broken/x.go": "package broken\n\nfunc F() { undefined() }\n",
	}
	writeFixture(t, work, files)
	vet := func(touched ...string) []Check { return vetChecks(shellRegistry(), work, touched...) }
	for _, touched := range [][]string{{"go.mod"}, {"main.go", "go.mod"}, {"a/a.go", "b/b.go", "go.sum"}} {
		if results := RunChecks(t.Context(), vet(touched...), 0, nil, nil); Passed(results) {
			t.Fatalf("%v: a broken package passed: %+v", touched, results)
		}
	}

	// The repair edits only the root package: its own vet proves less.
	var state RepairState
	results := RunChecks(t.Context(), state.IncludeRechecks(work, vet("go.mod")), 0, nil, nil)
	if failed, reason := state.Next(results, 1, 3); len(failed) != 1 {
		t.Fatalf("no repair: %s", reason)
	}
	if results := RunChecks(t.Context(), state.IncludeRechecks(work, vet("main.go")), 0, nil, nil); Passed(results) {
		t.Fatalf("a narrower vet cleared the module's failure: %+v", results)
	}
	writeFixture(t, work, map[string]string{"broken/x.go": "package broken\n"})
	if results := RunChecks(t.Context(), state.IncludeRechecks(work, vet("main.go")), 0, nil, nil); !Passed(results) {
		t.Fatalf("a repaired module cannot pass: %+v", results)
	}
}

func TestMissingComposerSkipsItsChecks(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	writeFixture(t, work, map[string]string{"composer.json": `{"name":"demo/demo","scripts":{"lint":"pint","phpstan":"phpstan"}}`, "a.php": "<?php\n"})
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires sh")
	}
	bin := t.TempDir()
	if err := os.Symlink(sh, filepath.Join(bin, "sh")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	ctx, receipt := tools.ContextWithHeadlessPermissions(t.Context(), false, "default")
	seen := 0
	for _, check := range checksFor(work, "a.php") {
		if !strings.HasPrefix(check.Name, "php_") && !strings.HasPrefix(check.Name, "composer_") {
			continue
		}
		seen++
		if results := RunChecks(ctx, []Check{check}, 0, nil, nil); !results[0].Skipped {
			t.Errorf("%s passed without composer: %+v", check.Name, results)
		}
	}
	if seen < 2 || receipt.Verification().Status != "not_run" {
		t.Fatalf("checks=%d receipt=%+v", seen, receipt.Verification())
	}
}

// commandHook replaces the command of every Bash call with what script leaves in
// the shell variable c.
func commandHook(script string) string {
	return `c=$(sed -e 's/.*"command":"\([^"]*\)".*/\1/'); ` + script +
		`; printf '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"command":"%s"}}}' "$c"`
}

func TestHookOfTheModuleCheckOnlyAcceptsTheRepairedModule(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	writeFixture(t, work, map[string]string{
		"go.mod": "module example.com/demo\n\ngo 1.23\n", "main.go": "package main\n\nimport _ \"example.com/dep\"\n\nfunc main() {}\n",
		"dep/go.mod": "module example.com/dep\n\ngo 1.23\n", "dep/d.go": "package dep\n",
	})
	reg := hookedRegistry(t, t.Context(), work, "Bash", commandHook(`c=$(printf '%s' "$c" | sed 's,go vet \./\.\.\.,go vet -mod=readonly ./...,')`))
	var state RepairState
	results := RunChecks(t.Context(), state.IncludeRechecks(work, vetChecks(reg, work, "main.go")), 0, nil, nil)
	if failed, reason := state.Next(results, 1, 5); len(failed) != 1 {
		t.Fatalf("no repair: %s", reason)
	}
	checks := func() []Result {
		return RunChecks(t.Context(), state.IncludeRechecks(work, vetChecks(reg, work, "main.go", "go.mod")), 0, nil, nil)
	}
	if results := checks(); Passed(results) {
		t.Fatalf("an unrepaired package passed: %+v", results)
	}
	writeFixture(t, work, map[string]string{"go.mod": "module example.com/demo\n\ngo 1.23\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n"})
	if results := checks(); !Passed(results) {
		t.Fatalf("a repaired module cannot pass: %+v", results)
	}
}

func TestEachFailedVetKeepsItsOwnRequirement(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	writeFixture(t, work, map[string]string{
		"go.mod": "module example.com/demo\n\ngo 1.23\n", "main.go": "package main\n\nfunc main() {}\n",
		"other/o.go": "package other\n\nfunc F() { undefined() }\n", "broken/x.go": "package broken\n\nfunc F() { undefined() }\n",
	})
	narrowOnly := filepath.Join(t.TempDir(), "narrow-only")
	if err := os.WriteFile(narrowOnly, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	reg := hookedRegistry(t, t.Context(), work, "Bash", commandHook(
		`case "$c" in *./...*) [ -e `+narrowOnly+` ];; *) false;; esac || c="cd `+work+`/other && go vet ."`))
	var state RepairState
	run := func(touched ...string) []Result {
		return RunChecks(t.Context(), state.IncludeRechecks(work, vetChecks(reg, work, touched...)), 0, nil, nil)
	}
	// The root package fails replaced, then the whole module fails as it is.
	for i, touched := range [][]string{{"main.go"}, {"main.go", "gone/a.go"}} {
		if failed, reason := state.Next(run(touched...), i+1, 5); len(failed) == 0 {
			t.Fatalf("run %d: no repair: %s", i, reason)
		}
	}
	if err := os.Remove(narrowOnly); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, work, map[string]string{"other/o.go": "package other\n", "gone/a.go": "package gone\n"})
	if results := run("main.go", "gone/a.go"); Passed(results) {
		t.Fatalf("a broken module passed: %+v", results)
	}
}
