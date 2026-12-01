package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
