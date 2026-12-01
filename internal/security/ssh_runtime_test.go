package security

import (
	"path/filepath"
	"testing"
)

func TestSSHRuntimeOverrideIsACredentialLocation(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GOKIN_SSH_RUNTIME_DIR", root)
	socket := filepath.Join(root, "session", "mux")
	if !IsSecretPath(socket) {
		t.Fatal("SSH control socket was not protected as a credential")
	}
	if _, err := NewPathValidator(nil, true).Validate(socket); err == nil {
		t.Fatal("tool path access could reach an SSH control socket")
	}
	other := t.TempDir()
	t.Setenv("GOKIN_SSH_RUNTIME_DIR", other)
	if !IsSecretPath(filepath.Join(other, "mux")) {
		t.Fatal("SSH runtime environment change did not invalidate the credential path cache")
	}
}
