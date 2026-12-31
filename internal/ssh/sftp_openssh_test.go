package ssh

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

func TestOpenSSHSFTPTransfersPublishCompleteFiles(t *testing.T) {
	remoteDir := t.TempDir()
	client, _ := newOpenSSHSFTPClient(t, remoteDir)
	const remotePath = "output with spaces.txt"
	check := func(filename, want string, mode os.FileMode) {
		t.Helper()
		got, err := os.ReadFile(filename)
		if err != nil || string(got) != want {
			t.Fatalf("file %q = %q, error = %v, want %q", filename, got, err, want)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(filename)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != mode {
				t.Fatalf("mode of %q = %o, want %o", filename, info.Mode().Perm(), mode)
			}
		}
	}
	remoteFile := filepath.Join(remoteDir, remotePath)
	if _, err := uploadSFTPFile(t.Context(), client, remotePath, strings.NewReader("first"), 5, 0600); err != nil {
		t.Fatal(err)
	}
	check(remoteFile, "first", 0600)
	if _, err := uploadSFTPFile(t.Context(), client, remotePath, strings.NewReader("second"), 6, 0640); err != nil {
		t.Fatal(err)
	}
	check(remoteFile, "second", 0640)

	local := filepath.Join(t.TempDir(), "downloaded.txt")
	if err := os.WriteFile(local, []byte("old local content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := downloadSFTPFile(t.Context(), client, remotePath, local); err != nil {
		t.Fatal(err)
	}
	check(local, "second", 0640)
	entries, err := os.ReadDir(remoteDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != remotePath {
		t.Fatalf("remote directory after transfers = %v, %v", entries, err)
	}
}

func TestOpenSSHSFTPDisconnectPreservesExistingUpload(t *testing.T) {
	remoteDir := t.TempDir()
	remoteFile := filepath.Join(remoteDir, "existing.txt")
	if err := os.WriteFile(remoteFile, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	client, disconnect := newOpenSSHSFTPClient(t, remoteDir)
	var partial bool
	reader := io.MultiReader(strings.NewReader("staged bytes"), uploadReaderFunc(func([]byte) (int, error) {
		entries, err := os.ReadDir(remoteDir)
		if err != nil {
			return 0, err
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".gokin-upload-") {
				staged, readErr := os.ReadFile(filepath.Join(remoteDir, entry.Name()))
				if readErr != nil {
					return 0, readErr
				}
				partial = string(staged) == "staged bytes"
			}
		}
		if err := disconnect(); err != nil {
			return 0, err
		}
		return 0, io.ErrUnexpectedEOF
	}))
	_, err := uploadSFTPFile(t.Context(), client, "existing.txt", reader, 24, 0600)
	if !partial || err == nil || !errors.Is(err, io.ErrUnexpectedEOF) ||
		!strings.Contains(err.Error(), "could not confirm cleanup") {
		t.Fatalf("upload after server exited: staged=%t, err=%v", partial, err)
	}
	contents, err := os.ReadFile(remoteFile)
	if err != nil || string(contents) != "original" {
		t.Fatalf("existing remote file = %q, err=%v", contents, err)
	}
}

func newOpenSSHSFTPClient(t *testing.T, dir string) (*sftp.Client, func() error) {
	t.Helper()
	program, err := exec.LookPath("sftp-server")
	if err != nil {
		for _, candidate := range []string{
			"/usr/libexec/sftp-server", "/usr/libexec/openssh/sftp-server", "/usr/lib/openssh/sftp-server",
			"/usr/lib/ssh/sftp-server",
		} {
			if info, err := os.Stat(candidate); err == nil && info.Mode().Perm()&0111 != 0 {
				program = candidate
				break
			}
		}
	}
	if program == "" {
		t.Skip("OpenSSH sftp-server is not installed")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, program, "-e", "-d", dir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	disconnected := false
	t.Cleanup(func() {
		_ = input.Close()
		if err := cmd.Wait(); err != nil && !disconnected {
			t.Errorf("sftp-server exit: %v\n%s", err, &stderr)
		}
	})
	client, err := sftp.NewClientPipe(output, input)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, func() error {
		err := cmd.Process.Kill()
		disconnected = err == nil
		return err
	}
}
