package security

import (
	"os"
	"path/filepath"
	"testing"

	"gokin/internal/securefs"
)

func TestDenyPathKeySpellings(t *testing.T) {
	const want = "/users/me/.ssh/id"
	for _, path := range []string{"/Users/me/.ssh/id", "/users/ME/.SSH/ID", "/Users/me/.ſsh/id", "/System/Volumes/Data/Users/me/.ssh/id"} {
		if got := denyPathKeyFor("darwin", path); got != want {
			t.Errorf("darwin key(%q) = %q, want %q", path, got, want)
		}
	}
	if composed, split := denyPathKeyFor("darwin", "/caf\u00e9"), denyPathKeyFor("darwin", "/cafe\u0301"); composed != split {
		t.Errorf("accent forms differ: %q, %q", composed, split)
	}
	if got := denyPathKeyFor("darwin", "/System/Volumes/Database"); got != "/system/volumes/database" {
		t.Errorf("a neighbouring name lost its prefix: %q", got)
	}
	if got := denyPathKeyFor("linux", "/home/me/.SSH"); got != "/home/me/.SSH" {
		t.Errorf("linux names are case-sensitive, got %q", got)
	}
}

func TestClassifySensitivePathIgnoresUnicodeCase(t *testing.T) {
	for _, name := range []string{".ENV", "credentialſ.json"} {
		if sensitive, _ := ClassifySensitivePath(name); !sensitive {
			t.Errorf("%q is not recognized", name)
		}
	}
}

func TestIsBlockedWritePathGitSpellings(t *testing.T) {
	for _, path := range []string{"/repo/.git", "/repo/.GIT", "/repo/.Git/hooks/pre-commit", "/repo/sub/.giT/config"} {
		if IsBlockedWritePath(path) == nil {
			t.Errorf("%s must be blocked", path)
		}
	}
	for _, path := range []string{"/repo/.gitignore", "/repo/.github/workflows/ci.yml", "/repo/git/x.go", "/repo/a.git/x"} {
		if err := IsBlockedWritePath(path); err != nil {
			t.Errorf("%s must stay writable: %v", path, err)
		}
	}
}

func TestIsBlockedWritePathOwnerStoreSpelling(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "Config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "Data"))
	dir, err := securefs.WorktreeOwnerStorageDir()
	if err != nil {
		t.Fatal(err)
	}
	other := foldName(dir)
	if denyPathKey(other) != denyPathKey(dir) {
		t.Skip("names are case-sensitive on this platform")
	}
	if IsBlockedWritePath(filepath.Join(other, "owner.json")) == nil {
		t.Fatal("another spelling of the owner store must be blocked")
	}
}

func TestValidatorDeniesDotDotNamedSecret(t *testing.T) {
	root := resolveDir(t.TempDir())
	// "..key" is an ordinary name below root, not a way out of it.
	if !pathWithin(filepath.Join(root, "..key"), root) || pathWithin(filepath.Dir(root), root) {
		t.Fatal("pathWithin confuses a dotted name with the parent directory")
	}
	if err := os.WriteFile(filepath.Join(root, "..notes"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewPathValidator([]string{root}, false).ValidateFile(filepath.Join(root, "..notes")); err != nil {
		t.Fatal(err)
	}
}
