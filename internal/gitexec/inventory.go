package gitexec

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
)

// VisibleFilesCommand lists tracked and non-ignored untracked paths, relative
// to the supplied working directory. A scope is a literal Git pathspec.
func VisibleFilesCommand(ctx context.Context, workDir, scope string) *exec.Cmd {
	args := []string{"--no-optional-locks", "-C", workDir, "ls-files",
		"--cached", "--others", "--exclude-standard", "-z"}
	if scope != "." {
		args = append(args, "--", ":(literal)"+scope)
	}
	cmd := CommandContext(ctx, args...)
	cmd.Env = InventoryEnvironment()
	return cmd
}

// InventoryEnvironment strips arbitrary GIT_* overrides supplied by the
// launcher, while keeping the user's standard global ignore configuration.
func InventoryEnvironment() []string {
	env := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin:/opt/homebrew/bin",
		"LANG=C", "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0",
		"GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat",
	}
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME"} {
		if value := os.Getenv(name); filepath.IsAbs(value) {
			env = append(env, name+"="+value)
		}
	}
	return env
}
