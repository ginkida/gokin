// Package gitexec constructs host Git commands with execution-bearing
// repository configuration disabled. Bash has its separate OS policy.
package gitexec

import (
	"context"
	"os"
	"os/exec"
)

type hooksKey struct{}
type executableKey struct{}

// hookEvents are the hooks that Git runs in a repository someone works in. Since
// Git 2.54 they can also be commands in the configuration, which core.hooksPath
// does not affect.
var hookEvents = []string{
	"applypatch-msg", "pre-applypatch", "post-applypatch", "pre-commit", "pre-merge-commit",
	"prepare-commit-msg", "commit-msg", "post-commit", "pre-rebase", "post-checkout", "post-merge",
	"pre-push", "pre-auto-gc", "post-rewrite", "post-index-change", "reference-transaction",
	"push-to-checkout",
}

// eventSwitches turn all of them off, for Git 2.55 and later. Git 2.54 knows only
// switches by hook name, see hookKeys.
var eventSwitches = func() []string {
	switches := make([]string, len(hookEvents))
	for i, event := range hookEvents {
		switches[i] = "hook." + event + ".enabled=false"
	}
	return switches
}()

func WithExecutable(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, executableKey{}, path)
}

func CommandContext(ctx context.Context, args ...string) *exec.Cmd {
	hooks := os.DevNull
	if trusted, ok := ctx.Value(hooksKey{}).(string); ok {
		hooks = trusted
	}
	// Automatic maintenance would run gc.recentObjectsHook.
	safe := []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + hooks,
		"-c", "maintenance.auto=false", "-c", "gc.auto=0"}
	for _, setting := range eventSwitches {
		safe = append(safe, "-c", setting)
	}
	name := "git"
	if path, ok := ctx.Value(executableKey{}).(string); ok {
		name = path
	}
	return exec.CommandContext(ctx, name, append(safe, withoutDiffPrograms(args)...)...)
}
