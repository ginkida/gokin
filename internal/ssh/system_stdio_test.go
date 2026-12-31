//go:build unix

package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gokin/internal/gitexec"

	"github.com/pkg/sftp"
	cryptossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	stdioPeerArg    = "--gokin-test-stdio-ssh-peer"
	stdioPeerDirEnv = "GOKIN_TEST_SSH_STDIO_PEER_DIR"
	stdioPeerGitEnv = "GOKIN_TEST_SSH_STDIO_PEER_GIT"
)

func TestOpenSSHStdioAuthenticatesAndTransfers(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH is not installed")
	}
	dir := t.TempDir()
	writeKey := func(name string) cryptossh.PublicKey {
		t.Helper()
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		key, err := cryptossh.MarshalPrivateKey(private, "OpenSSH stdio fixture")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(key), 0600); err != nil {
			t.Fatal(err)
		}
		signer, err := cryptossh.NewSignerFromKey(private)
		if err != nil {
			t.Fatal(err)
		}
		return signer.PublicKey()
	}
	host, identity := writeKey("host"), writeKey("identity")
	writeKey("wrong-identity")
	for name, data := range map[string][]byte{
		"known_hosts":  []byte(knownhosts.Line([]string{"stdio.invalid"}, host) + "\n"),
		"identity.pub": cryptossh.MarshalAuthorizedKey(identity),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(stdioPeerDirEnv, dir)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := "Host stdio.invalid\n User fixture\n IdentityAgent none\n IdentitiesOnly yes\n ProxyCommand " +
		shellWord(executable) + " " + stdioPeerArg + "\n"
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	prepare := func(key string) *SSHConfig {
		t.Helper()
		configPath := writeSSHConfig(t, config+fmt.Sprintf(" IdentityFile %q\n UserKnownHostsFile %q\n",
			filepath.Join(dir, key), filepath.Join(dir, "known_hosts")))
		cfg, err := PrepareSystemConfig(ctx, &SSHConfig{
			Host: "stdio.invalid", SystemSSH: true, ConfigPath: configPath, Timeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := prepare("identity")
	run := func(cfg *SSHConfig) ([]byte, error) {
		launcher, args, cleanup, err := SystemCommand(cfg, "fixture-command")
		if err != nil {
			return nil, err
		}
		defer cleanup()
		command := newSystemCommand(ctx, launcher, args...)
		command.Env = cfg.SystemEnvironment()
		return command.CombinedOutput()
	}
	if output, err := run(cfg); err != nil || !strings.Contains(string(output), "authenticated fixture") {
		t.Fatalf("authenticated SSH command: %v, %s", err, output)
	}
	if output, err := run(prepare("wrong-identity")); err == nil || !strings.Contains(string(output), "Permission denied (publickey)") {
		t.Fatalf("unapproved identity reached the SSH command: %v, %s", err, output)
	}

	policy, cleanup, err := writeSystemPolicy(cfg.system.policy)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	launcher, err := systemLauncher(policy, cfg.system.program)
	if err != nil {
		t.Fatal(err)
	}
	standalone := &systemClient{cfg: cfg, ctx: ctx, policy: policy, launcher: launcher}
	client, closeSFTP, err := standalone.sftp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSFTP()
	const contents = "authenticated transfer"
	if _, err := uploadSFTPFile(ctx, client, "/fixture.txt", strings.NewReader(contents), int64(len(contents)), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "download.txt")
	if err := downloadSFTPFile(ctx, client, "/fixture.txt", path); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != contents {
		t.Fatalf("download = %q, %v", data, err)
	}

	t.Run("Git", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("Git is not installed")
		}
		bare, source, clone := filepath.Join(dir, "bare repo.git"), filepath.Join(dir, "source"), filepath.Join(dir, "clone")
		t.Setenv(stdioPeerGitEnv, bare)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		t.Setenv("GIT_TERMINAL_PROMPT", "0")
		t.Setenv("GIT_SSH_VARIANT", "ssh")
		t.Setenv("GIT_SSH", launcher)
		git := func(args ...string) string {
			t.Helper()
			command := gitexec.CommandContext(ctx, args...)
			gitexec.KillProcessGroupOnCancel(command)
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("git %q: %v\n%s", args, err, output)
			}
			return strings.TrimSpace(string(output))
		}
		commit := func(message string) string {
			t.Helper()
			git("-C", source, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test",
				"commit", "--allow-empty", "-m", message)
			return git("-C", source, "rev-parse", "HEAD")
		}
		remote := "fixture@stdio.invalid:" + bare
		git("init", "--bare", "--initial-branch=main", bare)
		git("init", "--initial-branch=main", source)
		first := commit("first")
		git("-C", source, "push", remote, "main")
		git("clone", remote, clone)
		if got := git("-C", clone, "rev-parse", "HEAD"); got != first {
			t.Fatalf("cloned commit = %s, want %s", got, first)
		}
		second := commit("second")
		git("-C", source, "push", remote, "main")
		git("-C", clone, "fetch", "origin")
		if got := git("-C", clone, "rev-parse", "origin/main"); got != second {
			t.Fatalf("fetched commit = %s, want %s", got, second)
		}
	})
}

// The proxy owns stdout, so run the peer before the Go test harness starts.
func init() {
	if len(os.Args) != 2 || os.Args[1] != stdioPeerArg {
		return
	}
	if err := runSSHStdioPeer(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runSSHStdioPeer() error {
	dir := os.Getenv(stdioPeerDirEnv)
	if dir == "" {
		return fmt.Errorf("missing SSH stdio fixture directory")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "host"))
	if err != nil {
		return err
	}
	host, err := cryptossh.ParsePrivateKey(raw)
	if err != nil {
		return err
	}
	raw, err = os.ReadFile(filepath.Join(dir, "identity.pub"))
	if err != nil {
		return err
	}
	allowed, _, _, _, err := cryptossh.ParseAuthorizedKey(raw)
	if err != nil {
		return err
	}
	config := &cryptossh.ServerConfig{PublicKeyCallback: func(meta cryptossh.ConnMetadata, key cryptossh.PublicKey) (*cryptossh.Permissions, error) {
		if meta.User() != "fixture" || !bytes.Equal(key.Marshal(), allowed.Marshal()) {
			return nil, fmt.Errorf("unexpected peer identity")
		}
		return nil, nil
	}}
	config.AddHostKey(host)
	server := &testSSHServer{config: config, sftpH: sftp.InMemHandler(), execFn: func(ch cryptossh.Channel, command string) int {
		if bare := os.Getenv(stdioPeerGitEnv); bare != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return serveFixtureGit(ctx, ch, command, bare)
		}
		if command != "fixture-command" {
			return 1
		}
		_, _ = io.WriteString(ch, "authenticated fixture\n")
		return 0
	}}
	conn, relay := net.Pipe()
	go func() {
		_, _ = io.Copy(relay, os.Stdin)
		_ = relay.Close()
	}()
	go func() { _, _ = io.Copy(os.Stdout, relay) }()
	server.handleConn(conn)
	return nil
}
