package gitexec

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"

	"gokin/internal/securefs"
)

// PlanRepository builds a temporary Git directory with only the data needed
// for status and diff. Git reads the working files in place and never loads
// the working repository's configuration or hooks.
func PlanRepository(workDir string) (string, func(), error) {
	admin := filepath.Join(workDir, ".git")
	common := admin
	info, err := os.Lstat(admin)
	if err != nil {
		return "", nil, fmt.Errorf("plan Git requires a checkout root: %w", err)
	}
	if !info.IsDir() {
		admin, common, err = LinkedWorktreeDirectories(workDir)
		if err != nil {
			return "", nil, err
		}
	}
	for _, name := range []string{"objects", "objects/info", "refs"} {
		if info, err := os.Lstat(filepath.Join(common, name)); err != nil || !info.IsDir() {
			return "", nil, fmt.Errorf("unsupported Git metadata directory %s", name)
		}
	}
	for _, name := range []string{"alternates", "http-alternates"} {
		if _, err := os.Lstat(filepath.Join(common, "objects", "info", name)); !os.IsNotExist(err) {
			return "", nil, fmt.Errorf("plan Git requires local object storage")
		}
	}

	dir, err := os.MkdirTemp("", "gokin-plan-git-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if err := copyPlanMetadata(admin, common, dir); err != nil {
		cleanup()
		return "", nil, err
	}
	return dir, cleanup, nil
}

func copyPlanMetadata(admin, common, dir string) error {
	root, err := securefs.OpenCanonicalRoot(admin)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range []string{"HEAD", "index"} {
		if err := copyPlanFile(root, name, filepath.Join(dir, name), 16<<20); err != nil && !(os.IsNotExist(err) && name != "HEAD") {
			return err
		}
	}
	shared, err := securefs.OpenCanonicalRoot(common)
	if err != nil {
		return err
	}
	defer shared.Close()
	if err := copyPlanFile(shared, "packed-refs", filepath.Join(dir, "packed-refs"), 16<<20); err != nil && !os.IsNotExist(err) {
		return err
	}
	refs := filepath.Join(common, "refs")
	count := 0
	if err := filepath.WalkDir(refs, func(path string, entry fs.DirEntry, err error) error {
		count++
		if err != nil || count > 8192 {
			return fs.ErrInvalid
		}
		rel, err := filepath.Rel(common, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.Mkdir(filepath.Join(dir, rel), 0700)
		}
		if !entry.Type().IsRegular() {
			return fs.ErrInvalid
		}
		parent, err := securefs.OpenCanonicalRoot(filepath.Dir(path))
		if err != nil {
			return err
		}
		defer parent.Close()
		return copyPlanFile(parent, filepath.Base(path), filepath.Join(dir, rel), 1024)
	}); err != nil {
		return err
	}
	return os.Symlink(filepath.Join(common, "objects"), filepath.Join(dir, "objects"))
}

func copyPlanFile(root *os.Root, name, target string, limit int64) error {
	file, err := securefs.OpenRegularAt(root, name)
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return fmt.Errorf("unavailable or oversized Git metadata %s", name)
	}
	return os.WriteFile(target, data, 0600)
}

func PlanCommand(ctx context.Context, workDir, gitDir string, args ...string) *exec.Cmd {
	args = append([]string{"--no-pager", "--git-dir=" + gitDir, "--work-tree=" + workDir}, args...)
	cmd := CommandContext(WithExecutable(ctx, "/usr/bin/git"), args...)
	cmd.Dir = workDir
	cmd.Env = PlanEnvironment()
	return cmd
}

func PlanEnvironment() []string {
	return []string{
		"PATH=/usr/bin:/bin", "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1",
	}
}

type planDirectoryKey struct{}

func WithPlanDirectory(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, planDirectoryKey{}, dir)
}

func PlanDirectory(ctx context.Context) string {
	dir, _ := ctx.Value(planDirectoryKey{}).(string)
	return dir
}
