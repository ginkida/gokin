package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gokin/internal/ssh"
)

func TestSSHRemoteWorkdirAppliesBeforeEntireCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires a POSIX shell")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(root, `workspace ' $escaped`)
	if err := os.Mkdir(remote, 0700); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"remote_workdir": remote}
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", sshRemoteCommand(args, "pwd; printf ok"))
	cmd.Dir = root
	if output, err := cmd.Output(); err != nil || string(output) != remote+"\nok" {
		t.Fatalf("remote cwd wrapper = %q, %v", output, err)
	}
	args["remote_workdir"] = filepath.Join(remote, "missing")
	cmd = exec.CommandContext(t.Context(), "/bin/sh", "-c", sshRemoteCommand(args, "pwd; printf should-not-run"))
	cmd.Dir = root
	if output, err := cmd.Output(); err == nil || len(output) != 0 {
		t.Fatalf("command ran after failed cd: %q, %v", output, err)
	}
}

func TestSSHLocalTransferFollowsExecutorWorkspace(t *testing.T) {
	launch := resolvedTempDir(t)
	checkout := resolvedTempDir(t)
	const local = "transfer-loop"
	if err := os.Symlink(local, filepath.Join(checkout, local)); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}

	tool := NewSSHTool()
	t.Cleanup(tool.Cleanup)
	tool.configForCall = func(context.Context, map[string]any) (*ssh.SSHConfig, error) {
		return nil, errors.New("fixture stopped before SSH")
	}
	registry := NewRegistry()
	registry.MustRegister(tool)
	executor := NewExecutor(registry, nil, time.Second)
	test := func(dir, expect string) {
		t.Helper()
		cloned := CloneForegroundWorktreeRegistry(registry, dir, nil)
		if err := executor.BindWorkspace(ExecutorWorkspace{Registry: cloned, WorkDir: dir}); err != nil {
			t.Fatal(err)
		}
		for _, action := range []string{"upload", "download"} {
			result, err := executor.InvokeTool(t.Context(), "ssh", map[string]any{
				"action": action, "host": "fixture.invalid", "remote_path": "remote.txt", "local_path": local,
			})
			if err != nil || result.Success || !strings.Contains(result.Error, expect) {
				t.Fatalf("%s in %s: result = %+v, err = %v, want %q", action, dir, result, err, expect)
			}
		}
	}
	test(launch, "fixture stopped before SSH")
	test(checkout, "failed to resolve symlinks")

	ctx := context.WithValue(t.Context(), sshWorkDirKey{}, checkout)
	path, err := resolveSSHLocalPath(ctx, "download.txt")
	if err != nil || path != filepath.Join(checkout, "download.txt") {
		t.Fatalf("relative local path = %q, %v", path, err)
	}
	absolute := filepath.Join(launch, "upload.txt")
	if path, err := resolveSSHLocalPath(ctx, absolute); err != nil || path != absolute {
		t.Fatalf("absolute local path = %q, %v", path, err)
	}
}

func TestSSHRemoteWorkdirResolvesTransfersAndRejectsMalformedInput(t *testing.T) {
	tool := NewSSHTool()
	defer tool.Cleanup()
	for _, dir := range []any{"relative", "/untrusted\ncd /", "/nul\x00", 17} {
		if err := tool.Validate(map[string]any{"host": "example.invalid", "command": "pwd", "remote_workdir": dir}); err == nil || !strings.Contains(err.Error(), "remote_workdir") {
			t.Fatalf("malformed remote directory accepted: %v, %v", dir, err)
		}
	}
	args := map[string]any{"remote_workdir": "/repo/", "remote_path": "nested/data"}
	if path := sshRemotePath(args); path != "/repo/nested/data" {
		t.Fatalf("relative remote transfer path = %q", path)
	}
	args["remote_path"] = "/another/data"
	if path := sshRemotePath(args); path != "/another/data" {
		t.Fatalf("absolute remote transfer path = %q", path)
	}
}

func TestSSHLocalPathGuards(t *testing.T) {
	home := resolvedTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.Mkdir(filepath.Join(home, ".ssh"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id_fixture"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	paths := []string{"~/.ssh/id_fixture", filepath.Join(home, ".ssh", "id_fixture")}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		paths = append(paths, "~/.SSH/id_fixture", filepath.Join(home, ".Ssh", "id_fixture"))
	}
	for _, path := range paths {
		if got, err := resolveSSHLocalPath(t.Context(), path); err == nil {
			t.Errorf("credential path %s accepted as %s", path, got)
		}
	}
	if got, err := resolveSSHLocalPath(t.Context(), "~/notes.txt"); err != nil || got != filepath.Join(home, "notes.txt") {
		t.Errorf("home path = %q, %v", got, err)
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(home, "link")
		if err := os.Symlink("/etc/hosts", link); err != nil {
			t.Fatal(err)
		}
		if got, err := resolveSSHLocalPath(t.Context(), link); err == nil {
			t.Errorf("symlink reached a system file: %s", got)
		}
	}

	tool := NewSSHTool()
	t.Cleanup(tool.Cleanup)
	tool.configForCall = func(context.Context, map[string]any) (*ssh.SSHConfig, error) {
		return nil, errors.New("fixture stopped before SSH")
	}
	hook := filepath.Join(home, ".git", "hooks", "pre-commit")
	if err := os.MkdirAll(filepath.Dir(hook), 0700); err != nil {
		t.Fatal(err)
	}
	result, err := tool.downloadFile(t.Context(), map[string]any{"host": "fixture", "remote_path": "/tmp/x", "local_path": hook})
	if err != nil || result.Success || !strings.Contains(result.Error, ".git/") {
		t.Errorf("download into .git: %+v, %v", result, err)
	}
}
