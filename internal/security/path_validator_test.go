package security

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPathValidator_EmptyPath(t *testing.T) {
	v := NewPathValidator(nil, true)
	_, err := v.Validate("")
	if err == nil {
		t.Error("empty path should error")
	}
}

func TestPathValidator_NullByte(t *testing.T) {
	v := NewPathValidator(nil, true)
	_, err := v.Validate("/tmp/test\x00evil")
	if err == nil {
		t.Error("null byte in path should error")
	}
}

func resolveDir(dir string) string {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return dir
	}
	return resolved
}

func TestPathValidator_AllowedDir(t *testing.T) {
	dir := resolveDir(t.TempDir())
	file := filepath.Join(dir, "test.txt")
	os.WriteFile(file, []byte("test"), 0644)

	v := NewPathValidator([]string{dir}, true)
	resolved, err := v.Validate(file)
	if err != nil {
		t.Fatalf("should allow file in allowed dir: %v", err)
	}
	if resolved == "" {
		t.Error("resolved path should not be empty")
	}
}

func TestPathValidator_OutsideAllowed(t *testing.T) {
	dir := resolveDir(t.TempDir())
	otherDir := resolveDir(t.TempDir())
	file := filepath.Join(otherDir, "test.txt")
	os.WriteFile(file, []byte("test"), 0644)

	v := NewPathValidator([]string{dir}, true)
	_, err := v.Validate(file)
	if err == nil {
		t.Error("should reject file outside allowed dirs")
	}
}

func TestPathValidator_RelativeAllowedDirRejectsOutsideAbsolutePath(t *testing.T) {
	workspace := resolveDir(t.TempDir())
	outside := resolveDir(t.TempDir())
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0644); err != nil {
		t.Fatal(err)
	}

	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(oldWd)
	if err := os.Chdir(workspace); err != nil {
		t.Fatal(err)
	}

	v := NewPathValidator([]string{"."}, true)
	if _, err := v.Validate(outsideFile); err == nil {
		t.Fatal("relative allowed dir should reject absolute path outside workspace")
	}
}

func TestPathValidator_AllowedDirSymlinkIsResolved(t *testing.T) {
	realDir := resolveDir(t.TempDir())
	linkParent := t.TempDir()
	linkDir := filepath.Join(linkParent, "workspace-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	file := filepath.Join(realDir, "test.txt")
	if err := os.WriteFile(file, []byte("test"), 0644); err != nil {
		t.Fatal(err)
	}

	v := NewPathValidator([]string{linkDir}, true)
	if _, err := v.Validate(file); err != nil {
		t.Fatalf("resolved allowed dir should allow file in symlink target: %v", err)
	}
}

func TestPathValidator_NoRestrictions(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "test.txt")
	os.WriteFile(file, []byte("test"), 0644)

	v := NewPathValidator(nil, true)
	_, err := v.Validate(file)
	if err != nil {
		t.Errorf("no restrictions should allow all: %v", err)
	}
}

func TestPathValidator_NewFile(t *testing.T) {
	dir := resolveDir(t.TempDir())
	newFile := filepath.Join(dir, "new.txt")

	v := NewPathValidator([]string{dir}, true)
	_, err := v.Validate(newFile)
	if err != nil {
		t.Errorf("new file in allowed dir should be ok: %v", err)
	}
}

func TestPathValidator_ValidateFile(t *testing.T) {
	dir := resolveDir(t.TempDir())
	file := filepath.Join(dir, "test.txt")
	os.WriteFile(file, []byte("test"), 0644)

	v := NewPathValidator([]string{dir}, true)
	_, err := v.ValidateFile(file)
	if err != nil {
		t.Errorf("ValidateFile: %v", err)
	}

	// Parent doesn't exist — use a subdir that truly doesn't exist
	_, err = v.ValidateFile(filepath.Join(dir, "nonexistent_subdir", "file.txt"))
	if err == nil {
		t.Error("ValidateFile should fail if parent doesn't exist")
	}
}

func TestPathValidator_ValidateDir(t *testing.T) {
	dir := resolveDir(t.TempDir())
	subDir := filepath.Join(dir, "sub")
	os.Mkdir(subDir, 0755)

	v := NewPathValidator([]string{dir}, true)
	_, err := v.ValidateDir(subDir)
	if err != nil {
		t.Errorf("ValidateDir: %v", err)
	}

	// File is not a directory
	file := filepath.Join(dir, "file.txt")
	os.WriteFile(file, []byte("test"), 0644)
	_, err = v.ValidateDir(file)
	if err == nil {
		t.Error("file should not pass ValidateDir")
	}
}

func TestSanitizeFilename(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"normal.txt", "normal.txt"},
		{"../traversal", "__traversal"},
		{"file\x00null", "file_null"},
		{"path/sep", "path_sep"},
		{`win\sep`, `win_sep`},
		{"col:on", "col_on"},
		{"star*", "star_"},
		{"quest?", "quest_"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := SanitizeFilename(tt.input)
			if got != tt.want {
				t.Errorf("SanitizeFilename(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestJoinPathSafe(t *testing.T) {
	// Normal join
	result, err := JoinPathSafe("/base", "sub/file.txt")
	if err != nil {
		t.Fatalf("normal join: %v", err)
	}
	if result != filepath.Join("/base", "sub/file.txt") {
		t.Errorf("result = %q", result)
	}

	// Traversal attempt
	_, err = JoinPathSafe("/base", "../../etc/passwd")
	if err == nil {
		t.Error("path traversal should be blocked")
	}

	// Absolute relative path
	_, err = JoinPathSafe("/base", "/etc/passwd")
	if err == nil {
		t.Error("absolute relative path should be blocked")
	}

	// Empty base
	_, err = JoinPathSafe("", "file.txt")
	if err == nil {
		t.Error("empty base should error")
	}
}

func TestWorktreeOwnerStoreCannotBeWrittenThroughSecretExceptions(t *testing.T) {
	root := resolveDir(t.TempDir())
	t.Setenv("XDG_DATA_HOME", root)
	dir := filepath.Join(root, "gokin", "sessions", "worktree-owners")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fixture.json")
	validator := NewPathValidator([]string{root}, false)
	if !validator.IsSecretPath(path) {
		t.Fatal("owner store was missing from protected paths")
	}
	validator.SetAllowSecretPaths([]string{dir})
	if err := IsBlockedWritePath(path); err == nil {
		t.Fatal("owner store became writable")
	}
}
