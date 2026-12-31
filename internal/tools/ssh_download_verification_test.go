package tools

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gokinssh "gokin/internal/ssh"
	"gokin/internal/testkit"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"google.golang.org/genai"
)

func newSFTPFixture(t *testing.T, handlers sftp.Handlers) *gokinssh.SSHConfig {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		netConn, err := listener.Accept()
		if err != nil {
			return
		}
		conn, channels, requests, err := ssh.NewServerConn(netConn, config)
		if err != nil {
			netConn.Close()
			return
		}
		defer conn.Close()
		go ssh.DiscardRequests(requests)
		for channel := range channels {
			ch, requests, err := channel.Accept()
			if err != nil {
				return
			}
			go func() {
				defer ch.Close()
				for request := range requests {
					if request.Type == "subsystem" {
						request.Reply(true, nil)
						server := sftp.NewRequestServer(ch, handlers)
						defer server.Close()
						server.Serve()
						return
					}
					request.Reply(false, nil)
				}
			}()
		}
	}()
	hosts := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(hosts, []byte(knownhosts.Line([]string{listener.Addr().String()}, signer.PublicKey())+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	return &gokinssh.SSHConfig{Host: "127.0.0.1", Port: port, User: "fixture", Password: "fixture", KnownHostsPath: hosts, Timeout: 5 * time.Second}
}

type refusingSetstat struct{ sftp.FileCmder }

func (h refusingSetstat) Filecmd(r *sftp.Request) error {
	if r.Method == "Setstat" {
		return sftp.ErrSSHFxOpUnsupported
	}
	return h.FileCmder.Filecmd(r)
}

func TestSSHUploadReportsRefusedPermissions(t *testing.T) {
	handlers := sftp.InMemHandler()
	handlers.FileCmd = refusingSetstat{handlers.FileCmd}
	config := newSFTPFixture(t, handlers)
	tool := NewSSHTool()
	t.Cleanup(tool.Cleanup)
	tool.configForCall = func(context.Context, map[string]any) (*gokinssh.SSHConfig, error) {
		copied := *config
		return &copied, nil
	}
	source := filepath.Join(testkit.ResolvedTempDir(t), "app.txt")
	if err := os.WriteFile(source, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := tool.uploadFile(t.Context(), map[string]any{"host": config.Host, "local_path": source, "remote_path": "/app.txt"})
	if err != nil || !result.Success || !strings.Contains(result.Content, "uploaded successfully") || !strings.Contains(result.Content, "permissions") {
		t.Fatalf("upload hid the refused permissions: %+v, %v", result, err)
	}
}

func TestSSHDownloadInvalidatesVerificationAndDeclaresWrites(t *testing.T) {
	config := newSFTPFixture(t, sftp.InMemHandler())
	port := config.Port
	work := testkit.ResolvedTempDir(t)
	tool := NewSSHTool()
	t.Cleanup(tool.Cleanup)
	ctx, state := ContextWithHeadlessPermissions(t.Context(), false, "default")
	first := *config
	client, err := tool.sessionManager.GetOrCreate(ctx, &first)
	if err != nil {
		t.Fatal(err)
	}
	source, target := filepath.Join(work, "source.go"), filepath.Join(work, "target.go")
	if err := os.WriteFile(source, []byte("new source"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("verified source"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := client.Upload(ctx, source, "/remote.go"); err != nil {
		t.Fatal(err)
	}
	RecordHeadlessVerification(ctx, "earlier tests", "passed")
	args := map[string]any{"action": "download", "host": "127.0.0.1", "port": port, "user": "fixture", "remote_path": "/remote.go", "local_path": target}
	// This test covers download write evidence with the already authenticated
	// in-process Go transport. Native OpenSSH has separate integration coverage.
	tool.configForCall = func(context.Context, map[string]any) (*gokinssh.SSHConfig, error) {
		copied := *config
		return &copied, nil
	}
	result, err := tool.downloadFile(ctx, args)
	ObserveHeadlessToolResult(ctx, &genai.FunctionCall{Name: "ssh", Args: args}, result)
	data, readErr := os.ReadFile(target)
	paths := WrittenPathsFromResult(result)
	if err != nil || !result.Success || readErr != nil || string(data) != "new source" || len(paths) != 1 || paths[0] != target || state.Verification().Status != "not_run" {
		t.Fatalf("download lost write evidence: result=%+v err=%v data=%s readErr=%v paths=%v receipt=%+v", result, err, data, readErr, paths, state.Verification())
	}
}
