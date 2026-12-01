package claudesources

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"gokin/internal/securefs"
)

const localSettingsName = "settings.local.json"

// LocalSettingsPaths lists local settings from lower to higher precedence.
// The last path is the location for new local settings. Git metadata is read
// directly so discovery does not execute repository configuration or hooks.
func LocalSettingsPaths(workspace string) []string {
	if workspace == "" {
		return nil
	}
	start := filepath.Join(workspace, ".claude", localSettingsName)
	paths := []string{start}
	roots := RepositoryRoots(workspace)
	if len(roots) == 0 {
		return paths
	}
	checkout := mainLocalCheckout(roots[len(roots)-1])
	if checkout == "" || checkout == roots[0] || !ownedLocalSettingsDirectory(checkout) {
		return paths
	}
	return append(paths, filepath.Join(checkout, ".claude", localSettingsName))
}

func mainLocalCheckout(repo string) string {
	marker := filepath.Join(repo, ".git")
	info, err := os.Lstat(marker)
	if err != nil || !ownedByCurrentUser(info) || !ownedDirectory(repo) {
		return ""
	}
	if info.IsDir() {
		if readOwnedGitPointer(marker, "HEAD") != "" {
			return repo
		}
		return ""
	}
	if !info.Mode().IsRegular() {
		return ""
	}
	pointer := readOwnedGitPointer(repo, ".git")
	value, ok := strings.CutPrefix(pointer, "gitdir: ")
	if !ok {
		return ""
	}
	admin := resolveGitPath(repo, value)
	if admin == "" || !ownedDirectory(admin) {
		return ""
	}
	commonPointer := readOwnedGitPointer(admin, "commondir")
	if commonPointer == "" {
		// A separate Git directory still has its checkout at the marker.
		if _, err := os.Lstat(filepath.Join(admin, "commondir")); os.IsNotExist(err) &&
			readOwnedGitPointer(admin, "HEAD") != "" {
			return repo
		}
		return ""
	}
	common := resolveGitPath(admin, commonPointer)
	if common == "" || filepath.Base(common) != ".git" ||
		filepath.Dir(admin) != filepath.Join(common, "worktrees") ||
		!ownedDirectory(common) || !ownedDirectory(filepath.Dir(admin)) ||
		readOwnedGitPointer(common, "HEAD") == "" {
		return ""
	}
	// Follow only Git's reciprocal registration. A lone .git pointer
	// cannot select another checkout as the authority for local settings.
	if backlink := resolveGitPath(admin, readOwnedGitPointer(admin, "gitdir")); backlink != marker {
		return ""
	}
	return filepath.Dir(common)
}

func ownedLocalSettingsDirectory(checkout string) bool {
	if home, err := os.UserHomeDir(); err == nil && resolveGitPath(checkout, home) == checkout {
		return false
	}
	if !ownedDirectory(checkout) {
		return false
	}
	dir := filepath.Join(checkout, ".claude")
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil || !info.IsDir() || !ownedByCurrentUser(info) {
		return false
	}
	info, err = os.Lstat(filepath.Join(dir, localSettingsName))
	return os.IsNotExist(err) || err == nil && info.Mode().IsRegular() && ownedByCurrentUser(info)
}

func ownedDirectory(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && ownedByCurrentUser(info)
}

func resolveGitPath(base, value string) string {
	if value == "" {
		return ""
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(base, value)
	}
	resolved, err := filepath.EvalSymlinks(value)
	if err != nil {
		return ""
	}
	return resolved
}

func readOwnedGitPointer(directory, name string) string {
	file, err := securefs.OpenRootRegularRead(directory, name)
	if err != nil {
		return ""
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !ownedByCurrentUser(info) || info.Size() > 8<<10 {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(file, 8<<10+1))
	if err != nil || len(data) > 8<<10 {
		return ""
	}
	line := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if strings.ContainsAny(line, "\r\n\x00") {
		return ""
	}
	return line
}
