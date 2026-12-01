package gitexec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"gokin/internal/securefs"
)

type worktreeOrigin struct {
	ctx context.Context
	dir string
	env []string
}

func WorktreeOriginURL(ctx context.Context, top string) (string, error) {
	return worktreeRemoteURL(ctx, top, "origin")
}

func worktreeRemoteURL(ctx context.Context, top, remote string) (string, error) {
	urls, err := RunWorktreeGit(ctx, top, "config", "--local", "-z", "--get-all", "remote."+remote+".url")
	origin, _, _ := strings.Cut(urls, "\x00")
	if err != nil || origin == "" || strings.ContainsAny(origin, "\r\n\x00") {
		return "", fmt.Errorf("expected a configured Git origin")
	}
	if !filepath.IsAbs(origin) && !strings.Contains(origin, ":") {
		origin = filepath.Join(top, origin)
	}
	return origin, nil
}

func OpenWorktreeOrigin(ctx context.Context, top, common string) (*worktreeOrigin, error) {
	format, err := RunWorktreeGit(ctx, top, "rev-parse", "--show-object-format")
	if err != nil {
		return nil, err
	}
	if format != "sha1" && format != "sha256" {
		return nil, fmt.Errorf("unsupported Git object format %q", format)
	}
	objects := filepath.Join(common, "objects")
	objectRoot, err := securefs.OpenCanonicalRoot(objects)
	if err != nil {
		return nil, fmt.Errorf("open repository object directory: %w", err)
	}
	defer objectRoot.Close()
	for _, name := range []string{"info", "pack"} {
		if info, err := objectRoot.Lstat(name); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("invalid repository object directory %s", name)
		}
	}
	for _, path := range []string{"info/alternates", "info/http-alternates"} {
		if _, err := objectRoot.Lstat(filepath.FromSlash(path)); !os.IsNotExist(err) {
			return nil, fmt.Errorf("worktree fetch requires local Git object storage")
		}
	}

	dir, err := os.MkdirTemp("", "gokin-worktree-fetch-")
	if err != nil {
		return nil, err
	}
	if _, err := RunWorktreeGit(ctx, dir, "init", "--quiet", "--bare", "--template=", "--object-format="+format, "."); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &worktreeOrigin{ctx: ctx, dir: dir, env: worktreeFetchEnvironment(objects)}, nil
}

func (o *worktreeOrigin) Close() {
	_ = os.RemoveAll(o.dir)
}

func (o *worktreeOrigin) Run(args ...string) (string, error) {
	cmd := CommandContext(o.ctx, append([]string{"-c", "credential.interactive=false", "-c", "core.askPass="}, args...)...)
	cmd.Dir, cmd.Env = o.dir, o.env
	KillProcessGroupOnCancel(cmd)
	out, err := cmd.Output()
	if err != nil {
		// Git errors can contain a credential embedded in the origin URL.
		if o.ctx.Err() != nil {
			return "", o.ctx.Err()
		}
		return "", fmt.Errorf("Git %s failed: %w", args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (o *worktreeOrigin) Fetch(origin, ref string) (string, error) {
	if _, err := o.Run("fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--no-auto-maintenance", "--", origin, ref); err != nil {
		return "", err
	}
	return o.Run("rev-parse", "--verify", "FETCH_HEAD^{commit}")
}

func worktreeFetchEnvironment(objects string) []string {
	env := PlanEnvironment()
	// In the temporary bare repo, user Git configuration can supply HTTPS
	// credentials. The source repository's configuration cannot supply helpers.
	for i, value := range env {
		if strings.HasPrefix(value, "GIT_CONFIG_GLOBAL=") {
			env = append(env[:i], env[i+1:]...)
			break
		}
	}
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "SSH_AUTH_SOCK", "SystemRoot", "PATH"} {
		if value := os.Getenv(key); value != "" {
			if key == "PATH" {
				env[0] = key + "=" + value
			} else {
				env = append(env, key+"="+value)
			}
		}
	}
	ssh := "ssh"
	if runtime.GOOS != "windows" {
		ssh = "/usr/bin/ssh"
	}
	return append(env, "GIT_OBJECT_DIRECTORY="+objects, "GIT_ALLOW_PROTOCOL=https:http:ssh:file",
		"SSH_ASKPASS_REQUIRE=never", "GIT_SSH_VARIANT=ssh",
		"GIT_SSH_COMMAND="+ssh+" -o BatchMode=yes -o StrictHostKeyChecking=yes -o ClearAllForwardings=yes -o PermitLocalCommand=no -o RemoteCommand=none")
}
