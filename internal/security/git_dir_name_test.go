package security

import (
	"path/filepath"
	"testing"
)

func TestIsBlockedWritePathMatchesEverySpellingOfGitDir(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{
		".git", ".GIT/config", ".Git/hooks/pre-commit", "sub/.gIt/config",
		".git./config", ".git /config", "GIT~1/config", ".g\u200cit/config", ".git::$INDEX_ALLOCATION/config",
	} {
		if IsBlockedWritePath(filepath.Join(root, name)) == nil {
			t.Errorf("%q is writable", name)
		}
	}
	for _, name := range []string{".gitignore", ".github/workflows/ci.yml", "git/config", "a.git/config", ".gitattributes"} {
		if err := IsBlockedWritePath(filepath.Join(root, name)); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
}
