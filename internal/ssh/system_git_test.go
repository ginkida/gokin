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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gokin/internal/gitexec"
	cryptossh "golang.org/x/crypto/ssh"
)

func TestGitSSHAuthenticatedCloneFetchPush(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git is not installed")
	}
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH is not installed")
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	git := func(args ...string) string {
		t.Helper()
		command := gitexec.CommandContext(ctx, args...)
		gitexec.KillProcessGroupOnCancel(command)
		data, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("Git %s: %v\n%s", args[0], err, data)
		}
		return strings.TrimSpace(string(data))
	}
	work := t.TempDir()
	bare, seed, clone := filepath.Join(work, "remote repo.git"), filepath.Join(work, "seed"), filepath.Join(work, "clone")
	git("init", "--bare", "--initial-branch=main", bare)
	git("init", "--initial-branch=main", seed)
	if err := os.WriteFile(filepath.Join(seed, "a.txt"), []byte("first\n"), 0600); err != nil {
		t.Fatal(err)
	}
	commit := func(dir, message string) string {
		t.Helper()
		git("-C", dir, "add", "-A")
		git("-C", dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-m", message)
		return git("-C", dir, "rev-parse", "HEAD")
	}
	first := commit(seed, "first")
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, _ := cryptossh.NewSignerFromKey(key)
	block, err := cryptossh.MarshalPrivateKey(key, "synthetic git acceptance")
	if err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(work, "identity with spaces")
	if err := os.WriteFile(identity, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatal(err)
	}
	auth := func(server *testSSHServer) {
		server.config.NoClientAuth = false
		server.config.PublicKeyCallback = func(_ cryptossh.ConnMetadata, public cryptossh.PublicKey) (*cryptossh.Permissions, error) {
			if bytes.Equal(public.Marshal(), signer.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, fmt.Errorf("client key rejected")
		}
	}
	jump := newTestSSHServer(t, auth, func(server *testSSHServer) { server.allowForward = true })
	server := newTestSSHServer(t, auth, withExecFn(func(channel cryptossh.Channel, remote string) int {
		return serveFixtureGit(ctx, channel, remote, bare)
	}))
	config := targetConfig(server) + " IdentityFile \"" + identity + "\"\n IdentitiesOnly yes\n ProxyJump bastion\n" + fmt.Sprintf("Host bastion\n HostName 127.0.0.1\n Port %d\n User fixture\n UserKnownHostsFile %s\n IdentityFile \"%s\"\n IdentitiesOnly yes\n", jump.port(), jump.knownHostsPath, identity)
	cfg := prepareFixture(t, writeSSHConfig(t, config))
	launcher, _, cleanup, err := SystemCommand(cfg, "unused")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	t.Setenv("GIT_SSH", launcher)
	remote := "fixture:" + bare
	git("-C", seed, "remote", "add", "origin", remote)
	git("-C", seed, "push", "-u", "origin", "main")
	git("clone", remote, clone)
	if got := git("-C", clone, "rev-parse", "HEAD"); got != first {
		t.Fatal("authenticated clone did not receive the remote commit")
	}
	if err := os.WriteFile(filepath.Join(seed, "a.txt"), []byte("second\n"), 0600); err != nil {
		t.Fatal(err)
	}
	second := commit(seed, "second")
	git("-C", seed, "push", "origin", "main")
	git("-C", clone, "fetch", "origin")
	if got := git("-C", clone, "rev-parse", "refs/remotes/origin/main"); got != second {
		t.Fatal("authenticated fetch did not update the remote-tracking ref")
	}
	git("-C", clone, "merge", "--ff-only", "origin/main")
	if err := os.WriteFile(filepath.Join(clone, "b.txt"), []byte("from clone\n"), 0600); err != nil {
		t.Fatal(err)
	}
	third := commit(clone, "from clone")
	git("-C", clone, "push", "origin", "HEAD:refs/heads/review")
	if got := git("--git-dir", bare, "rev-parse", "refs/heads/review"); got != third {
		t.Fatal("authenticated push did not publish the exact local commit")
	}
	if jump.forwarded.Load() < 5 || server.connections.Load() < 5 {
		t.Fatal("Git bypassed the authenticated SSH/bastion transport")
	}
	if err := os.WriteFile(filepath.Join(seed, "a.txt"), []byte("remote advanced\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fourth := commit(seed, "remote advanced")
	git("-C", seed, "push", "origin", "main")
	rejected := gitexec.CommandContext(ctx, "-C", clone, "push", "origin", "HEAD:main")
	gitexec.KillProcessGroupOnCancel(rejected)
	if _, err := rejected.CombinedOutput(); err == nil {
		t.Fatal("divergent push unexpectedly succeeded")
	}
	if got := git("--git-dir", bare, "rev-parse", "refs/heads/main"); got != fourth {
		t.Fatal("rejected push overwrote remote history")
	}
	if got := git("-C", clone, "rev-parse", "HEAD"); got != third {
		t.Fatal("rejected push changed the local commit")
	}
	// A remote is not accepted just because Git can contact it: remove target
	// trust and verify that the same operation fails before refs are modified.
	emptyHosts := filepath.Join(work, "empty-hosts")
	if err := os.WriteFile(emptyHosts, nil, 0600); err != nil {
		t.Fatal(err)
	}
	badConfig := strings.Replace(config, server.knownHostsPath, emptyHosts, 1)
	bad := prepareFixture(t, writeSSHConfig(t, badConfig))
	badLauncher, _, badCleanup, err := SystemCommand(bad, "unused")
	if err != nil {
		t.Fatal(err)
	}
	defer badCleanup()
	t.Setenv("GIT_SSH", badLauncher)
	command := gitexec.CommandContext(ctx, "-C", clone, "fetch", "origin")
	gitexec.KillProcessGroupOnCancel(command)
	if _, err := command.CombinedOutput(); err == nil {
		t.Fatal("Git accepted an untrusted SSH host key")
	}
	if got := git("--git-dir", bare, "rev-parse", "refs/heads/review"); got != third {
		t.Fatal("failed SSH authentication modified the remote")
	}
	_, wrongKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wrongBlock, err := cryptossh.MarshalPrivateKey(wrongKey, "rejected synthetic identity")
	if err != nil {
		t.Fatal(err)
	}
	wrongPath := filepath.Join(work, "wrong-key")
	if err := os.WriteFile(wrongPath, pem.EncodeToMemory(wrongBlock), 0600); err != nil {
		t.Fatal(err)
	}
	wrongConfig := strings.ReplaceAll(config, identity, wrongPath)
	wrong := prepareFixture(t, writeSSHConfig(t, wrongConfig))
	wrongLauncher, _, wrongCleanup, err := SystemCommand(wrong, "unused")
	if err != nil {
		t.Fatal(err)
	}
	defer wrongCleanup()
	t.Setenv("GIT_SSH", wrongLauncher)
	connections := server.connections.Load()
	denied := gitexec.CommandContext(ctx, "-C", clone, "fetch", "origin")
	gitexec.KillProcessGroupOnCancel(denied)
	if _, err := denied.CombinedOutput(); err == nil || server.connections.Load() != connections {
		t.Fatal("unrecognized client identity reached the remote Git service")
	}
}

func serveFixtureGit(ctx context.Context, channel cryptossh.Channel, remote, bare string) int {
	var service string
	for _, candidate := range []string{"git-upload-pack", "git-receive-pack"} {
		if remote == candidate+" "+shellWord(bare) {
			service = candidate
		}
	}
	if service == "" {
		io.WriteString(channel.Stderr(), "unexpected synthetic Git service")
		return 1
	}
	command := exec.CommandContext(ctx, "git", strings.TrimPrefix(service, "git-"), bare)
	gitexec.KillProcessGroupOnCancel(command)
	input, err := command.StdinPipe()
	if err != nil {
		return 1
	}
	defer input.Close()
	command.Stdout, command.Stderr = channel, channel.Stderr()
	if err := command.Start(); err != nil {
		return 1
	}
	go func() { io.Copy(input, channel); input.Close() }()
	err = command.Wait()
	if exit, ok := err.(*exec.ExitError); ok {
		return exit.ExitCode()
	}
	if err != nil {
		return 1
	}
	return 0
}
