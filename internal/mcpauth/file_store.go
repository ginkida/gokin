package mcpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gokin/internal/fileutil"
)

var errStoreUnavailable = errors.New("MCP OAuth system credential store is unavailable")

// FileStore supports headless hosts without a system keychain. Its root is
// inside Gokin's credential directory; account directories are 0700 and the
// bounded, atomically replaced credentials.json files are 0600.
type FileStore struct{ Root string }

func defaultRoot() string {
	root, err := os.UserConfigDir()
	if err != nil || root == "" {
		return ""
	}
	return filepath.Join(root, "gokin", "mcp", "oauth")
}

func (s FileStore) path(account string, create bool) (string, error) {
	if s.Root == "" || len(account) != 64 || strings.IndexFunc(account, func(r rune) bool { return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') }) >= 0 {
		return "", fmt.Errorf("invalid MCP OAuth credential location")
	}
	dir := filepath.Join(s.Root, account)
	if !create {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			return "", ErrLoginRequired
		} else if err != nil {
			return "", fmt.Errorf("MCP OAuth credential directory is unavailable")
		}
	}
	for _, path := range []string{s.Root, dir} {
		if err := fileutil.EnsurePrivateDir(path); err != nil {
			return "", fmt.Errorf("MCP OAuth credential directory must be private and must not be a symlink")
		}
	}
	return filepath.Join(dir, "credentials.json"), nil
}

func (s FileStore) Load(account string) (Credential, error) {
	path, err := s.path(account, false)
	if err != nil {
		return Credential{}, err
	}
	data, err := fileutil.ReadPrivateFile(path, maxDocumentBytes)
	if errors.Is(err, os.ErrNotExist) {
		return Credential{}, ErrLoginRequired
	}
	if err != nil {
		return Credential{}, fmt.Errorf("MCP OAuth credential file is unreadable or unsafe")
	}
	var value Credential
	if json.Unmarshal(data, &value) != nil {
		return Credential{}, fmt.Errorf("invalid stored MCP OAuth credentials; sign out and sign in again")
	}
	return value, nil
}

func (s FileStore) HasCredentials(account string) bool {
	path, err := s.path(account, false)
	if err != nil {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func (s FileStore) Save(account string, value Credential) error {
	path, err := s.path(account, true)
	if err != nil {
		return err
	}
	if err := fileutil.SecurePrivateFile(path); err != nil {
		return fmt.Errorf("MCP OAuth credential file is unsafe")
	}
	data, err := json.Marshal(value)
	if err != nil || len(data) > maxDocumentBytes {
		return fmt.Errorf("MCP OAuth credentials exceed storage limits")
	}
	if err := fileutil.AtomicWrite(path, data, 0600); err != nil {
		return fmt.Errorf("MCP OAuth credentials could not be saved")
	}
	return nil
}

func (s FileStore) Delete(account string) error {
	path, err := s.path(account, false)
	if errors.Is(err, ErrLoginRequired) {
		return nil
	}
	if err != nil {
		return err
	}
	version, err := randomValue()
	if err != nil {
		return err
	}
	if err := s.StartLogin(account, version); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("MCP OAuth credential file could not be removed")
	}
	return nil
}

func (s FileStore) StartLogin(account, version string) error {
	path, err := s.path(account, true)
	if err != nil {
		return err
	}
	if err := fileutil.AtomicWrite(filepath.Join(filepath.Dir(path), "generation"), []byte(version), 0600); err != nil {
		return fmt.Errorf("MCP OAuth login generation could not be saved")
	}
	return nil
}

func (s FileStore) Generation(account string) (string, error) {
	path, err := s.path(account, false)
	if errors.Is(err, ErrLoginRequired) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	data, err := fileutil.ReadPrivateFile(filepath.Join(filepath.Dir(path), "generation"), 256)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("MCP OAuth login generation is unavailable")
	}
	return string(data), nil
}

// DefaultStore prefers the system keychain. A private file fallback keeps
// authentication usable over SSH and on Linux hosts without a secret service.
// Existing file-backed credentials stay in that backend until logout.
type DefaultStore struct {
	File     FileStore
	Keychain Store
}

func (s DefaultStore) file() FileStore {
	if s.File.Root != "" {
		return s.File
	}
	return FileStore{Root: defaultRoot()}
}

func (s DefaultStore) keychain() Store {
	if s.Keychain != nil {
		return s.Keychain
	}
	return KeyringStore{}
}

func (s DefaultStore) StartLogin(account, version string) error {
	return s.file().StartLogin(account, version)
}
func (s DefaultStore) Generation(account string) (string, error) { return s.file().Generation(account) }

func (s DefaultStore) Acquire(ctx context.Context, account string) (func(), error) {
	return s.file().Acquire(ctx, account)
}

func (s DefaultStore) Load(account string) (Credential, error) {
	path, pathErr := s.file().path(account, false)
	if pathErr != nil && !errors.Is(pathErr, ErrLoginRequired) {
		return Credential{}, pathErr
	}
	if pathErr == nil {
		if _, err := os.Lstat(filepath.Join(filepath.Dir(path), "signed-out")); err == nil {
			return Credential{}, ErrLoginRequired
		} else if !errors.Is(err, os.ErrNotExist) {
			return Credential{}, fmt.Errorf("MCP OAuth credential state is unavailable")
		}
	}
	value, err := s.file().Load(account)
	if err == nil || !errors.Is(err, ErrLoginRequired) {
		return value, err
	}
	if pathErr != nil {
		return Credential{}, ErrLoginRequired
	}
	marker, err := os.Lstat(filepath.Join(filepath.Dir(path), "authenticated"))
	if errors.Is(err, os.ErrNotExist) {
		return Credential{}, ErrLoginRequired
	}
	if err != nil || !marker.Mode().IsRegular() {
		return Credential{}, fmt.Errorf("MCP OAuth credential state is unavailable or unsafe")
	}
	value, err = s.keychain().Load(account)
	if errors.Is(err, errStoreUnavailable) {
		return Credential{}, ErrLoginRequired
	}
	return value, err
}

func (s DefaultStore) HasCredentials(account string) bool {
	path, err := s.file().path(account, false)
	if err != nil {
		return false
	}
	dir := filepath.Dir(path)
	if _, err := os.Lstat(filepath.Join(dir, "signed-out")); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	info, err := os.Lstat(filepath.Join(dir, "authenticated"))
	return err == nil && info.Mode().IsRegular() || s.file().HasCredentials(account)
}

func (s DefaultStore) Save(account string, value Credential) error {
	path, err := s.file().path(account, true)
	if err != nil {
		return err
	}
	saved := false
	if _, err := s.file().Load(account); err == nil {
		if err := s.file().Save(account, value); err != nil {
			return err
		}
		saved = true
	} else if !errors.Is(err, ErrLoginRequired) {
		return err
	}
	if !saved {
		if err := s.keychain().Save(account, value); err == nil {
			saved = true
		} else if !errors.Is(err, errStoreUnavailable) {
			return err
		}
	}
	if !saved {
		if err := s.file().Save(account, value); err != nil {
			return err
		}
	}
	if err := fileutil.AtomicWrite(filepath.Join(filepath.Dir(path), "authenticated"), []byte("1\n"), 0600); err != nil {
		return fmt.Errorf("MCP OAuth sign-in state could not be saved")
	}
	if err := os.Remove(filepath.Join(filepath.Dir(path), "signed-out")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("MCP OAuth sign-in state could not be committed")
	}
	return nil
}

func (s DefaultStore) Delete(account string) error {
	path, err := s.file().path(account, true)
	if err != nil {
		return err
	}
	// This marker is authoritative even when a locked keychain cannot delete an
	// older entry. Unlocking it later must not silently resurrect a signed-out
	// account. A successful new explicit login removes the marker.
	if err := fileutil.AtomicWrite(filepath.Join(filepath.Dir(path), "signed-out"), []byte("1\n"), 0600); err != nil {
		return fmt.Errorf("MCP OAuth sign-out state could not be saved")
	}
	fileErr := s.file().Delete(account)
	keyErr := s.keychain().Delete(account)
	if errors.Is(keyErr, errStoreUnavailable) {
		keyErr = nil
	}
	return errors.Join(fileErr, keyErr)
}
