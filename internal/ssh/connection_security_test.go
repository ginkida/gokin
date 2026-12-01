package ssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestConnectRejectsUntrustedHostKey(t *testing.T) {
	for _, changed := range []bool{false, true} {
		name := "unknown"
		if changed {
			name = "changed"
		}
		t.Run(name, func(t *testing.T) {
			server := newTestSSHServer(t)
			config := testClientConfig(server)
			config.KnownHostsPath = filepath.Join(t.TempDir(), "known_hosts")
			content := ""
			if changed {
				pub, _, err := ed25519.GenerateKey(rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				key, err := ssh.NewPublicKey(pub)
				if err != nil {
					t.Fatal(err)
				}
				content = knownhosts.Line([]string{server.listener.Addr().String()}, key) + "\n"
			}
			if err := os.WriteFile(config.KnownHostsPath, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			client := NewSSHClient(config)
			defer client.Close()
			err := client.Connect(t.Context())
			var keyErr *knownhosts.KeyError
			if !errors.As(err, &keyErr) {
				t.Fatalf("untrusted server must fail host key verification, got %v", err)
			}
			if changed != (len(keyErr.Want) > 0) {
				t.Fatalf("wrong key rejection: %+v", keyErr)
			}
			if client.IsConnected() {
				t.Fatal("untrusted connection was retained")
			}
		})
	}
}

func TestConnectBoundsStalledHandshake(t *testing.T) {
	for _, mode := range []string{"config_timeout", "context_deadline", "context_cancel"} {
		t.Run(mode, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			accepted := make(chan struct{})
			serverDone := make(chan struct{})
			t.Cleanup(func() {
				listener.Close()
				close(release)
				<-serverDone
			})
			go func() {
				defer close(serverDone)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				close(accepted)
				<-release // Accept TCP, but never send an SSH banner.
			}()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			configTimeout := 5 * time.Second
			wantErr := error(context.DeadlineExceeded)
			switch mode {
			case "config_timeout":
				configTimeout = 100 * time.Millisecond
			case "context_deadline":
				var deadlineCancel context.CancelFunc
				ctx, deadlineCancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer deadlineCancel()
			case "context_cancel":
				wantErr = context.Canceled
			}
			client := NewSSHClient(&SSHConfig{
				Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port,
				User: "test", Password: "test", Timeout: configTimeout,
				KnownHostsPath: generateTestKnownHosts(t),
			})
			result := make(chan error, 1)
			go func() { result <- client.Connect(ctx) }()
			select {
			case <-accepted:
			case <-time.After(2 * time.Second):
				t.Fatal("client did not reach TCP server")
			}
			if mode == "context_cancel" {
				cancel()
			}
			select {
			case err := <-result:
				defer client.Close()
				if !errors.Is(err, wantErr) {
					t.Fatalf("Connect error = %v, want %v", err, wantErr)
				}
				if client.IsConnected() {
					t.Fatal("cancelled handshake left a connected client")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("SSH handshake ignored timeout/cancellation")
			}
		})
	}
}

func TestConnectCancellationDoesNotCloseEstablishedConnection(t *testing.T) {
	server := newTestSSHServer(t)
	client := NewSSHClient(testClientConfig(server))
	defer client.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	output, code, err := client.Execute(t.Context(), "echo ok")
	if err != nil || code != 0 || output != "ok\n" {
		t.Fatalf("pooled connection did not survive handshake context: %q %d %v", output, code, err)
	}
}
