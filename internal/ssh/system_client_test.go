//go:build unix

package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cryptossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func writeSSHConfig(t *testing.T, body string) string {
	t.Helper()
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH is not installed")
	}
	path := filepath.Join(t.TempDir(), "ssh config")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func targetConfig(server *testSSHServer) string {
	return fmt.Sprintf("Host fixture\n HostName 127.0.0.1\n User fixture-user\n Port %d\n UserKnownHostsFile %s\n IdentityFile none\n", server.port(), server.knownHostsPath)
}

func prepareFixture(t *testing.T, path string) *SSHConfig {
	t.Helper()
	cfg, err := PrepareSystemConfig(t.Context(), &SSHConfig{Host: "fixture", ConfigPath: path, Timeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSystemSSHConfigExecSFTPAndConnectionReuse(t *testing.T) {
	server := newTestSSHServer(t, withExecFn(func(ch cryptossh.Channel, command string) int {
		if command == "fail" {
			io.WriteString(ch.Stderr(), "remote diagnostic")
			return 7
		}
		io.WriteString(ch, command)
		return 0
	}))
	config := writeSSHConfig(t, targetConfig(server)+"Host *\n User ignored-default\n StrictHostKeyChecking no\n ControlMaster auto\n ControlPersist yes\n")
	cfg := prepareFixture(t, config)
	if host, user, port := cfg.Destination(); host != "127.0.0.1" || user != "fixture-user" || port != server.port() {
		t.Fatalf("config destination = %s %s %d", host, user, port)
	}
	manager := NewSessionManager()
	defer manager.Stop()
	client, err := manager.GetOrCreate(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{`printf '%s' '$HOME; $(not-local)'`, "second"} {
		output, code, err := client.Execute(t.Context(), command)
		if err != nil || code != 0 || output != command {
			t.Fatalf("exec changed command: code=%d err=%v output=%q", code, err, output)
		}
	}
	output, code, err := client.Execute(t.Context(), "fail")
	if err != nil || code != 7 || !strings.Contains(output, "remote diagnostic") {
		t.Fatalf("remote exit status = %d %v %s", code, err, output)
	}
	local := filepath.Join(t.TempDir(), "source")
	if err := os.WriteFile(local, []byte("SFTP contents"), 0640); err != nil {
		t.Fatal(err)
	}
	if err := client.Upload(t.Context(), local, "/remote path with spaces"); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "download")
	if err := client.Download(t.Context(), "/remote path with spaces", target); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "SFTP contents" {
		t.Fatalf("SFTP roundtrip failed: %v", err)
	}
	if server.connections.Load() != 1 {
		t.Fatalf("OpenSSH connection was not reused: %d", server.connections.Load())
	}
	pool, err := manager.GetOrCreate(t.Context(), prepareFixture(t, config))
	if err != nil || pool != client {
		t.Fatal("unchanged alias did not reuse the session")
	}
	policyDir := filepath.Dir(client.native.policy)
	manager.Stop()
	if _, err := os.Stat(policyDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("owned control socket/config directory leaked")
	}
	if _, err := manager.GetOrCreate(t.Context(), cfg); err == nil {
		t.Fatal("stopped SSH manager accepted a new connection")
	}
}

func TestSystemSSHUsesAgentAndIdentityAgentOverride(t *testing.T) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, _ := cryptossh.NewSignerFromKey(private)
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: private}); err != nil {
		t.Fatal(err)
	}
	short, err := os.MkdirTemp("", "gka-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	socket := filepath.Join(short, "agent.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { defer connection.Close(); agent.ServeAgent(keyring, connection) }()
		}
	}()
	for _, override := range []bool{false, true} {
		t.Run(fmt.Sprint(override), func(t *testing.T) {
			server := newTestSSHServer(t, func(server *testSSHServer) {
				server.config.NoClientAuth = false
				server.config.PublicKeyCallback = func(_ cryptossh.ConnMetadata, key cryptossh.PublicKey) (*cryptossh.Permissions, error) {
					if bytes.Equal(key.Marshal(), signer.PublicKey().Marshal()) {
						return nil, nil
					}
					return nil, fmt.Errorf("untrusted client key")
				}
			})
			t.Setenv("SSH_AUTH_SOCK", socket)
			config := targetConfig(server)
			if override {
				t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "absent"))
				config += " IdentityAgent \"" + socket + "\"\n"
			}
			prepared := prepareFixture(t, writeSSHConfig(t, config))
			// The execution must use the same authentication environment as
			// preflight, even if another session changes the process environment.
			t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "changed-after-preflight"))
			client := NewSSHClient(prepared)
			defer client.Close()
			if output, code, err := client.Execute(t.Context(), "agent"); err != nil || code != 0 || output != "ok\n" {
				t.Fatalf("agent authentication failed: %d %v", code, err)
			}
		})
	}
}

func TestSystemSSHDisablesAgentAndX11Forwarding(t *testing.T) {
	config := writeSSHConfig(t, "Host *\n ForwardAgent yes\n ForwardX11 yes\n ForwardX11Trusted yes\n")
	cfg := prepareFixture(t, config)
	launcher, args, cleanup, err := SystemCommand(cfg, "unused")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	cmd := newSystemCommand(t.Context(), launcher, append([]string{"-G"}, args...)...)
	cmd.Env = cfg.SystemEnvironment()
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, option := range []string{"forwardagent", "forwardx11", "forwardx11trusted"} {
		if !strings.Contains("\n"+string(output), "\n"+option+" no\n") {
			t.Errorf("OpenSSH did not disable %s", option)
		}
	}
}

func TestSystemSSHProxyJumpAndStrictJumpHostTrust(t *testing.T) {
	for _, trusted := range []bool{true, false} {
		t.Run(fmt.Sprint(trusted), func(t *testing.T) {
			jump := newTestSSHServer(t, func(server *testSSHServer) { server.allowForward = true })
			target := newTestSSHServer(t)
			hosts := jump.knownHostsPath
			if !trusted {
				hosts = filepath.Join(t.TempDir(), "empty_hosts")
				if err := os.WriteFile(hosts, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			config := targetConfig(target) + fmt.Sprintf(" ProxyJump bastion\nHost bastion\n HostName 127.0.0.1\n Port %d\n User fixture-user\n UserKnownHostsFile %s\n StrictHostKeyChecking no\nHost *\n ConnectTimeout 2\n", jump.port(), hosts)
			client := NewSSHClient(prepareFixture(t, writeSSHConfig(t, config)))
			defer client.Close()
			output, code, err := client.Execute(t.Context(), "through jump")
			if trusted {
				if err != nil || code != 0 || output != "ok\n" || jump.forwarded.Load() != 1 {
					t.Fatalf("jump failed: %d %v forwards=%d", code, err, jump.forwarded.Load())
				}
			} else if err == nil || target.connections.Load() != 0 {
				t.Fatal("untrusted jump host was accepted despite strict policy")
			}
		})
	}
}

func TestSystemSSHPoolDoesNotReuseChangedIdentitySettings(t *testing.T) {
	server := newTestSSHServer(t)
	config := writeSSHConfig(t, targetConfig(server))
	manager := NewSessionManager()
	defer manager.Stop()
	first, err := manager.GetOrCreate(t.Context(), prepareFixture(t, config))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(targetConfig(server)+" IdentityAgent none\n"), 0600); err != nil {
		t.Fatal(err)
	}
	second, err := manager.GetOrCreate(t.Context(), prepareFixture(t, config))
	if err != nil {
		t.Fatal(err)
	}
	if first == second || first.IsConnected() || server.connections.Load() != 2 {
		t.Fatal("changed authentication settings reused an earlier connection")
	}
	if _, _, err := first.Execute(t.Context(), "stale operation"); err == nil || !strings.Contains(err.Error(), "closed or replaced") {
		t.Fatalf("old client accepted a call after the profile change: %v", err)
	}
	if server.connections.Load() != 2 {
		t.Fatal("old client reconnected using its retired configuration")
	}
}

func TestSystemSSHDoesNotFallBackWhenMasterSocketDisappears(t *testing.T) {
	server := newTestSSHServer(t, withExecFn(func(ch cryptossh.Channel, command string) int {
		if command == "remote exit 255" {
			return 255
		}
		if strings.HasPrefix(command, "cd ") {
			shell := exec.Command("/bin/sh", "-c", command)
			shell.Stdout, shell.Stderr = ch, ch.Stderr()
			if err := shell.Run(); err != nil {
				return 1
			}
			return 0
		}
		io.WriteString(ch, command)
		return 0
	}))
	config := writeSSHConfig(t, targetConfig(server))
	manager := NewSessionManager()
	defer manager.Stop()
	client, err := manager.GetOrCreate(t.Context(), prepareFixture(t, config))
	if err != nil {
		t.Fatal(err)
	}
	if _, code, err := client.Execute(t.Context(), "remote exit 255"); err != nil || code != 255 || !client.IsConnected() {
		t.Fatalf("remote 255 invalidated an active master: %d, %v", code, err)
	}
	if err := os.Remove(client.native.socket); err != nil {
		t.Fatal(err)
	}
	if output, _, err := client.Execute(t.Context(), "operation must not run"); err == nil || strings.Contains(output, "operation must not run") {
		t.Fatalf("lost control socket allowed an independent exec: %q, %v", output, err)
	}
	if server.connections.Load() != 1 || client.IsConnected() {
		t.Fatal("failed exec reconnected directly or left a stale master in service")
	}
	resumed, err := manager.GetOrCreate(t.Context(), prepareFixture(t, config))
	if err != nil || resumed == client {
		t.Fatalf("fresh acquisition did not restore the profile: %v", err)
	}
	workdir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workdir = filepath.Join(workdir, "workspace with ' and spaces")
	if err := os.Mkdir(workdir, 0700); err != nil {
		t.Fatal(err)
	}
	if output, code, err := resumed.Execute(t.Context(), CommandInDirectory(workdir, "pwd")); err != nil || code != 0 || output != workdir+"\n" || server.connections.Load() != 2 {
		t.Fatalf("explicit call did not recover the connection: %q, %d, %v", output, code, err)
	}
	if err := os.Remove(resumed.native.socket); err != nil {
		t.Fatal(err)
	}
	if err := resumed.Download(t.Context(), "/absent", filepath.Join(t.TempDir(), "download")); err == nil || !strings.Contains(err.Error(), "lost during SFTP") {
		t.Fatalf("lost control socket allowed an independent SFTP connection: %v", err)
	}
	if server.connections.Load() != 2 || resumed.IsConnected() {
		t.Fatal("failed SFTP reconnected directly or left a stale master in service")
	}
}

func TestSystemSSHPoolRejectsStaleProfileAfterDestinationChange(t *testing.T) {
	oldServer := newTestSSHServer(t)
	newServer := newTestSSHServer(t, withExecFn(func(ch cryptossh.Channel, command string) int {
		io.WriteString(ch, command)
		return 0
	}))
	config := writeSSHConfig(t, targetConfig(oldServer))
	manager := NewSessionManager()
	defer manager.Stop()
	oldProfile := prepareFixture(t, config)
	first, err := manager.GetOrCreate(t.Context(), oldProfile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(targetConfig(newServer)), 0600); err != nil {
		t.Fatal(err)
	}
	second, err := manager.GetOrCreate(t.Context(), prepareFixture(t, config))
	if err != nil {
		t.Fatal(err)
	}
	if first == second || first.IsConnected() || manager.Count() != 1 {
		t.Fatal("changing the configured destination left the earlier connection active")
	}
	if _, err := manager.GetOrCreate(t.Context(), oldProfile); err == nil || !strings.Contains(err.Error(), "profile changed") {
		t.Fatalf("stale operation accepted after destination change: %v", err)
	}
	if output, status, err := second.Execute(t.Context(), "new destination"); err != nil || status != 0 || output != "new destination" {
		t.Fatalf("new destination was not usable: %q, %d, %v", output, status, err)
	}
	if oldServer.connections.Load() != 1 || newServer.connections.Load() != 1 {
		t.Fatal("stale operation opened a new connection")
	}
}

func TestSystemSSHBackgroundCommandKeepsPreparedDestination(t *testing.T) {
	serverWithLabel := func(label string) *testSSHServer {
		return newTestSSHServer(t, withExecFn(func(ch cryptossh.Channel, command string) int {
			io.WriteString(ch, label+"\n"+command)
			return 0
		}))
	}
	first := serverWithLabel("first server")
	second := serverWithLabel("second server")
	configForPort := func(port int) string {
		return fmt.Sprintf("Host fixture\n HostName 127.0.0.1\n User fixture-user\n Port %d\n UserKnownHostsFile %q %q\n IdentityFile none\n", port, first.knownHostsPath, second.knownHostsPath)
	}
	path := writeSSHConfig(t, configForPort(first.port()))
	command := CommandInDirectory("/shared repo", "pwd")
	prepare := func() *exec.Cmd {
		t.Helper()
		config := prepareFixture(t, path)
		program, args, cleanup, err := SystemCommand(config, command)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cleanup)
		cmd := exec.CommandContext(t.Context(), program, args...)
		cmd.Env = config.SystemEnvironment()
		return cmd
	}
	oldCommand := prepare()
	if err := os.WriteFile(path, []byte(configForPort(second.port())), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		cmd   *exec.Cmd
		label string
	}{
		{oldCommand, "first server"},
		{prepare(), "second server"},
	} {
		output, err := test.cmd.CombinedOutput()
		if err != nil || string(output) != test.label+"\n"+command {
			t.Fatalf("standalone SSH command for %s: %q, %v", test.label, output, err)
		}
	}
	if first.connections.Load() != 1 || second.connections.Load() != 1 {
		t.Fatal("expected one standalone connection to each prepared destination")
	}
}

func TestSystemSSHCancelledCommandClosesRemoteChannel(t *testing.T) {
	started, finished := make(chan struct{}), make(chan struct{})
	server := newTestSSHServer(t, withExecFn(func(ch cryptossh.Channel, command string) int {
		if command != "wait" {
			io.WriteString(ch, "next command")
			return 0
		}
		close(started)
		defer close(finished)
		for {
			if _, err := io.WriteString(ch, "tick"); err != nil {
				return 0
			}
			time.Sleep(5 * time.Millisecond)
		}
	}))
	client := NewSSHClient(prepareFixture(t, writeSSHConfig(t, targetConfig(server))))
	defer client.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, _, err := client.Execute(ctx, "wait"); done <- err }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("remote command never started")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel result: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not join SSH subprocess")
	}
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("remote SSH channel survived canceled mux client")
	}
	if output, code, err := client.Execute(t.Context(), "next"); err != nil || code != 0 || output != "next command" || server.connections.Load() != 1 {
		t.Fatalf("cancellation poisoned a shared SSH connection: %d %v", code, err)
	}
}

func TestSystemSSHMultipleJumpHosts(t *testing.T) {
	first := newTestSSHServer(t, func(server *testSSHServer) { server.allowForward = true })
	second := newTestSSHServer(t, func(server *testSSHServer) { server.allowForward = true })
	target := newTestSSHServer(t)
	config := targetConfig(target) + " ProxyJump first,second\n"
	for name, server := range map[string]*testSSHServer{"first": first, "second": second} {
		config += fmt.Sprintf("Host %s\n HostName 127.0.0.1\n Port %d\n User fixture\n UserKnownHostsFile %s\n", name, server.port(), server.knownHostsPath)
	}
	client := NewSSHClient(prepareFixture(t, writeSSHConfig(t, config)))
	defer client.Close()
	if output, code, err := client.Execute(t.Context(), "two jumps"); err != nil || code != 0 || output != "ok\n" || first.forwarded.Load() != 1 || second.forwarded.Load() != 1 {
		t.Fatalf("multiple jumps failed: code=%d err=%v first=%d second=%d", code, err, first.forwarded.Load(), second.forwarded.Load())
	}
}

func TestSFTPStalledHandshakeIsCancelable(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprint(native), func(t *testing.T) {
			server := newTestSSHServer(t, func(server *testSSHServer) { server.stallSFTP = true })
			cfg := testClientConfig(server)
			if native {
				cfg = prepareFixture(t, writeSSHConfig(t, targetConfig(server)))
			}
			client := NewSSHClient(cfg)
			defer client.Close()
			if err := client.Connect(t.Context()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
			defer cancel()
			start := time.Now()
			if err := client.Download(ctx, "/stalled", filepath.Join(t.TempDir(), "target")); err == nil || time.Since(start) > 2*time.Second {
				t.Fatalf("stalled SFTP ignored cancellation: %v", err)
			}
		})
	}
}

func TestSystemSSHBoundsStalledHandshakeAndClosesProcess(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	closed := make(chan struct{})
	accepted := make(chan struct{})
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer connection.Close()
		close(accepted)
		io.Copy(io.Discard, connection)
		close(closed)
	}()
	config := writeSSHConfig(t, "Host *\n")
	client := NewSSHClient(&SSHConfig{SystemSSH: true, ConfigPath: config, Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, User: "fixture", Timeout: 200 * time.Millisecond})
	defer client.Close()
	start := time.Now()
	if err := client.Connect(t.Context()); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("stalled OpenSSH handshake: %v", err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		select {
		case <-accepted:
			t.Fatal("timed-out OpenSSH process kept its TCP connection")
		default: /* timed out before TCP startup */
		}
	}
}

func TestSystemSSHDefaultSystemInclude(t *testing.T) {
	if os.Getenv("GOKIN_TEST_SYSTEM_INCLUDE") != "1" {
		t.Skip("requires an isolated container system config fixture")
	}
	cfg, err := PrepareSystemConfig(t.Context(), &SSHConfig{SystemSSH: true, Host: "gokin-system-fixture", Timeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if host, user, port := cfg.Destination(); host != "192.0.2.8" || user != "system-relative" || port != 2227 {
		t.Fatalf("native system Include context lost: %s %s %d", host, user, port)
	}
}

func TestSystemSSHBoundsMatchExecAndConfigIncludesWork(t *testing.T) {
	include := filepath.Join(t.TempDir(), "nested config")
	if err := os.WriteFile(include, []byte("Host fixture\n HostName 192.0.2.1\n User from-include\n Port 2222\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config := writeSSHConfig(t, "Include \""+include+"\"\nHost *\n User fallback\n")
	cfg := prepareFixture(t, config)
	if host, user, port := cfg.Destination(); host != "192.0.2.1" || user != "from-include" || port != 2222 {
		t.Fatal("OpenSSH Include/Host precedence changed")
	}
	blocked := writeSSHConfig(t, "Match exec \"sleep 5\"\n User waited\n")
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := PrepareSystemConfig(ctx, &SSHConfig{SystemSSH: true, Host: "fixture", ConfigPath: blocked}); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("Match exec ignored cancellation: %v", err)
	}
}
