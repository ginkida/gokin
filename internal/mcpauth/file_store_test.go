package mcpauth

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
)

type testKeychain struct {
	value Credential
	err   error
	loads int
}

func (s *testKeychain) Load(string) (Credential, error) {
	s.loads++
	if s.err != nil {
		return Credential{}, s.err
	}
	if s.value.AccessToken == "" {
		return Credential{}, ErrLoginRequired
	}
	return s.value, nil
}
func (s *testKeychain) Save(_ string, value Credential) error {
	if s.err != nil {
		return s.err
	}
	s.value = value
	return nil
}
func (s *testKeychain) Delete(string) error {
	if s.err != nil {
		return s.err
	}
	s.value = Credential{}
	return nil
}

func TestDefaultStoreSSHPrivateFallback(t *testing.T) {
	keychain := &testKeychain{err: errStoreUnavailable}
	store := DefaultStore{File: FileStore{Root: t.TempDir()}, Keychain: keychain}
	client := &Client{Name: "ssh", Resource: "https://example.com/mcp", Store: store}
	account := client.Account()
	if client.HasCredentials() || keychain.loads != 0 {
		t.Fatal("credential discovery contacted the system keychain")
	}
	value := Credential{Resource: client.Resource, AccessToken: "private-test-token", ClientSecret: "private-test-secret"}
	if err := store.Save(account, value); err != nil {
		t.Fatal(err)
	}
	if !client.HasCredentials() {
		t.Fatal("file-backed account was not discovered")
	}
	got, err := store.Load(account)
	if err != nil || got != value {
		t.Fatalf("fallback load failed: %v", err)
	}
	path, _ := store.file().path(account, false)
	if runtime.GOOS != "windows" {
		for path, want := range map[string]os.FileMode{path: 0600, filepath.Dir(path): 0700} {
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != want {
				t.Fatalf("private permissions: %s %v", path, err)
			}
		}
	}
	if err := store.Delete(account); err != nil {
		t.Fatal(err)
	}
	if client.HasCredentials() {
		t.Fatal("signed-out account is still discoverable")
	}
	if _, err := store.Load(account); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("logout failed: %v", err)
	}
}

func TestDefaultStoreLockedKeychainCannotResurrectLogout(t *testing.T) {
	keychain := &testKeychain{}
	store := DefaultStore{File: FileStore{Root: t.TempDir()}, Keychain: keychain}
	client := &Client{Name: "keychain", Resource: "https://example.com/mcp", Store: store}
	account := client.Account()
	value := Credential{Resource: client.Resource, AccessToken: "old-access"}
	if err := store.Save(account, value); err != nil {
		t.Fatal(err)
	}
	if !client.HasCredentials() || keychain.loads != 0 {
		t.Fatal("public account marker required keychain access")
	}
	if store.file().HasCredentials(account) {
		t.Fatal("keychain credentials were duplicated on disk")
	}
	keychain.err = errStoreUnavailable
	if err := store.Delete(account); err != nil {
		t.Fatal(err)
	}
	keychain.err = nil
	if _, err := store.Load(account); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("old keychain credentials resurrected: %v", err)
	}
	if client.HasCredentials() {
		t.Fatal("logged-out keychain marker was accepted")
	}
	value.AccessToken = "new-access"
	if err := store.Save(account, value); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Load(account); err != nil || got.AccessToken != "new-access" {
		t.Fatalf("new explicit login failed: %v", err)
	}
}

func TestFileStoreRejectsSymlinkWithoutReadingOrChangingTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges")
	}
	store := FileStore{Root: t.TempDir()}
	account := strings.Repeat("a", 64)
	path, err := store.path(account, true)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(target, []byte("unchanged"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(account); err == nil {
		t.Fatal("credential symlink was read")
	}
	if err := store.Save(account, Credential{AccessToken: "secret"}); err == nil {
		t.Fatal("credential symlink was overwritten")
	}
	data, _ := os.ReadFile(target)
	info, _ := os.Stat(target)
	if string(data) != "unchanged" || info.Mode().Perm() != 0644 {
		t.Fatal("symlink target was modified")
	}
}

func TestOAuthRefreshProcessHelper(t *testing.T) {
	root := os.Getenv("GOKIN_TEST_OAUTH_STORE")
	if root == "" {
		t.Skip("subprocess helper")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := os.WriteFile(os.Getenv("GOKIN_TEST_OAUTH_READY"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(root, "start")); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	client := &Client{Name: "fixture", Resource: os.Getenv("GOKIN_TEST_OAUTH_RESOURCE"), Store: FileStore{Root: root}}
	if token, err := client.AccessToken(ctx); err != nil || token != "access-2" {
		t.Fatalf("shared refresh failed: %v", err)
	}
}

func TestOAuthCrossProcessRefreshRotatesExactlyOnce(t *testing.T) {
	f := newOAuthFixture(t)
	flow, callback := f.begin(t)
	if err := flow.Complete(t.Context(), callback); err != nil {
		t.Fatal(err)
	}
	store := f.client.Store.(FileStore)
	value, _ := store.Load(f.client.Account())
	value.Expiry = time.Now().Add(-time.Minute)
	if err := store.Save(f.client.Account(), value); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	commands := make([]*exec.Cmd, 2)
	outputs := make([]strings.Builder, 2)
	for i := range commands {
		ready := filepath.Join(store.Root, string(rune('a'+i))+"-ready")
		command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOAuthRefreshProcessHelper$", "-test.timeout=12s")
		command.Env = append(os.Environ(), "GOKIN_TEST_OAUTH_STORE="+store.Root, "GOKIN_TEST_OAUTH_RESOURCE="+f.client.Resource, "GOKIN_TEST_OAUTH_READY="+ready)
		command.Stdout, command.Stderr = &outputs[i], &outputs[i]
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		commands[i] = command
	}
	for _, name := range []string{"a-ready", "b-ready"} {
		for {
			if _, err := os.Stat(filepath.Join(store.Root, name)); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	if err := os.WriteFile(filepath.Join(store.Root, "start"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for i, command := range commands {
		if err := command.Wait(); err != nil {
			t.Fatalf("refresh subprocess: %v\n%s", err, outputs[i].String())
		}
	}
	if f.refresh.Load() != 1 {
		t.Fatalf("rotating refresh token used %d times across processes", f.refresh.Load())
	}
}
