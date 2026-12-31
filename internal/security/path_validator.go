package security

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unicode"

	"gokin/internal/securefs"
)

// PathValidator validates file paths to prevent directory traversal attacks.
type PathValidator struct {
	// mu guards allowedDirs, which is not fixed at construction: a directory
	// grant (/add-dir, or the executor's ask-on-access prompt) widens the scope
	// while tools may be mid-execution — parallel-safe tools run concurrently on
	// one shared instance. Callers used to swap the whole *PathValidator on the
	// tool instead, an unsynchronized pointer write that the race detector
	// reports against every concurrent read. Keeping the mutation inside the
	// validator fixes it in one place, leaving the eighty-odd read sites alone.
	mu                 sync.RWMutex
	allowedDirs        []string
	allowSecretPaths   []string
	secretPathRevision uint64

	// allowSymlinks is set once and never changes, so it needs no guard.
	allowSymlinks bool
	baseDir       string
}

// AllowedDirs returns a snapshot for OS sandbox launch scopes.
func (v *PathValidator) AllowedDirs() []string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return append([]string(nil), v.allowedDirs...)
}

// SetAllowedDirs replaces the allowed set. Grants only ever widen the scope, so
// a reader that observes the previous set fails closed — it rejects a path that
// has just become legal, rather than admitting one that has not.
func (v *PathValidator) SetAllowedDirs(dirs []string) {
	normalized := normalizeAllowedDirs(dirs)
	v.mu.Lock()
	v.allowedDirs = normalized
	v.mu.Unlock()
}

// NewPathValidator creates a new path validator.
func NewPathValidator(allowedDirs []string, allowSymlinks bool) *PathValidator {
	return &PathValidator{
		allowedDirs:   normalizeAllowedDirs(allowedDirs),
		allowSymlinks: allowSymlinks,
	}
}

// NewWorkspacePathValidator anchors relative paths to the tool's workspace.
// Additional directory grants change the allowed set without moving its base.
func NewWorkspacePathValidator(workDir string, allowedDirs []string, allowSymlinks bool) *PathValidator {
	validator := NewPathValidator(allowedDirs, allowSymlinks)
	if workDir != "" {
		validator.baseDir = normalizeAllowedDirs([]string{workDir})[0]
	}
	return validator
}

func normalizeAllowedDirs(dirs []string) []string {
	normalized := make([]string, len(dirs))
	for i, dir := range dirs {
		cleanDir := filepath.Clean(dir)
		if absDir, err := filepath.Abs(cleanDir); err == nil {
			cleanDir = absDir
		}
		if resolved, err := filepath.EvalSymlinks(cleanDir); err == nil {
			cleanDir = resolved
		}
		normalized[i] = cleanDir
	}
	return normalized
}

// Validate validates that a path is safe and within allowed directories.
// Uses filepath.EvalSymlinks for atomic symlink resolution to prevent TOCTOU races.
func (v *PathValidator) Validate(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("empty path")
	}

	// Additional security checks - do these first before any file operations
	if strings.Contains(path, "\x00") {
		return "", fmt.Errorf("null byte in path")
	}

	// Clean the path
	cleanPath := filepath.Clean(path)
	if v.baseDir != "" && !filepath.IsAbs(cleanPath) {
		if filepath.VolumeName(cleanPath) != "" {
			return "", fmt.Errorf("a drive-relative path has no workspace base")
		}
		cleanPath = filepath.Join(v.baseDir, cleanPath)
	}

	// Convert to absolute path for validation
	absPath, err := filepath.Abs(cleanPath)
	if err != nil {
		return "", fmt.Errorf("failed to resolve absolute path: %w", err)
	}

	// Check for symlink if not allowed (check ORIGINAL path before resolution,
	// because EvalSymlinks resolves all symlinks and checkSymlink would find
	// nothing on the resolved path)
	if !v.allowSymlinks {
		if err := v.checkSymlink(absPath); err != nil {
			return "", err
		}
	}

	// Use EvalSymlinks for atomic symlink resolution (prevents TOCTOU race).
	resolvedPath, err := evalSymlinksWithParentFallback(absPath)
	if err != nil {
		return "", err
	}

	if v.IsSecretPath(resolvedPath) {
		return "", secretPathError(resolvedPath)
	}

	// Check if resolved path is within allowed directories
	if !v.isAllowed(resolvedPath) {
		return "", fmt.Errorf("path '%s' is outside allowed directories", filepath.Base(path))
	}

	return resolvedPath, nil
}

// evalSymlinksWithParentFallback resolves all symlinks in absPath atomically.
// If the path does not exist yet (new file), it resolves the PARENT directory
// and re-joins the base name — so a new file under an allowed dir validates,
// but a symlinked parent still resolves to its real target. This is the exact
// normalization Validate uses; IsPathWithinAny reuses it so the out-of-workspace
// access gate and real enforcement can never diverge (security invariant).
func evalSymlinksWithParentFallback(absPath string) (string, error) {
	resolvedPath, err := filepath.EvalSymlinks(absPath)
	if err == nil {
		return resolvedPath, nil
	}
	if !os.IsNotExist(err) {
		return "", fmt.Errorf("failed to resolve symlinks: %w", err)
	}
	// Path doesn't exist yet — resolve the parent dir to block symlink attacks.
	parentDir := filepath.Dir(absPath)
	if parentDir == absPath {
		return "", fmt.Errorf("cannot resolve path root: %w", err)
	}
	resolvedParent, parentErr := evalSymlinksWithParentFallback(parentDir)
	if parentErr != nil && !os.IsNotExist(parentErr) {
		return "", fmt.Errorf("failed to resolve parent path: %w", parentErr)
	}
	if resolvedParent != "" {
		return filepath.Join(resolvedParent, filepath.Base(absPath)), nil
	}
	return absPath, nil
}

// IsPathWithinAny reports whether target resolves to a location inside ANY of
// dirs, using the identical normalization (Clean -> Abs -> EvalSymlinks with
// parent fallback) and containment logic (pathWithin) as PathValidator.Validate.
// It is the read-only pre-filter for the out-of-workspace access gate: it never
// grants access — it only answers "is this already inside an allowed area?" so
// the executor knows whether to prompt. The tool's own PathValidator remains the
// real enforcement boundary. Credential locations are denied even with empty
// dirs; the optional third argument applies user-configured secret exceptions.
// Empty dirs otherwise means no workspace restriction.
func IsPathWithinAny(target string, dirs []string, allowSecretPaths ...[]string) (bool, error) {
	if target == "" {
		return false, fmt.Errorf("empty path")
	}
	if strings.Contains(target, "\x00") {
		return false, fmt.Errorf("null byte in path")
	}

	absTarget, err := filepath.Abs(filepath.Clean(target))
	if err != nil {
		return false, fmt.Errorf("failed to resolve absolute path: %w", err)
	}
	resolvedTarget, err := evalSymlinksWithParentFallback(absTarget)
	if err != nil {
		return false, err
	}

	validator := NewPathValidator(nil, true)
	if len(allowSecretPaths) > 0 {
		validator.SetAllowSecretPaths(allowSecretPaths[0])
	}
	if validator.IsSecretPath(resolvedTarget) {
		return false, secretPathError(resolvedTarget)
	}
	if len(dirs) == 0 {
		return true, nil
	}

	for _, dir := range dirs {
		absDir, err := filepath.Abs(filepath.Clean(dir))
		if err != nil {
			continue
		}
		// Resolve the dir the same way NewPathValidator stores it.
		if resolved, rErr := filepath.EvalSymlinks(absDir); rErr == nil {
			absDir = resolved
		}
		if pathWithin(resolvedTarget, absDir) {
			return true, nil
		}
	}
	return false, nil
}

// ValidateFile validates a file path for read/write operations.
func (v *PathValidator) ValidateFile(path string) (string, error) {
	absPath, err := v.Validate(path)
	if err != nil {
		return "", err
	}

	// Check if parent directory exists
	dir := filepath.Dir(absPath)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return "", fmt.Errorf("parent directory does not exist: %s", dir)
	}

	return absPath, nil
}

// ValidateDir validates a directory path.
func (v *PathValidator) ValidateDir(path string) (string, error) {
	absPath, err := v.Validate(path)
	if err != nil {
		return "", err
	}

	// Check if it's actually a directory
	info, err := os.Stat(absPath)
	if err != nil {
		return "", fmt.Errorf("cannot access path: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not a directory: %s", path)
	}

	return absPath, nil
}

// Contains reports whether an absolute, resolved path is inside the allowed
// directories. Walkers use it for link targets they resolved themselves.
func (v *PathValidator) Contains(resolved string) bool {
	return v.isAllowed(resolved)
}

// isAllowed checks if the path is within allowed directories.
func (v *PathValidator) isAllowed(absPath string) bool {
	// If no restrictions, allow all (use with caution)
	v.mu.RLock()
	allowed := v.allowedDirs
	v.mu.RUnlock()
	if len(allowed) == 0 {
		return true
	}

	for _, allowedDir := range allowed {
		if v.isPathWithin(absPath, allowedDir) {
			return true
		}
	}
	return false
}

// isPathWithin checks if target is within base directory.
func (v *PathValidator) isPathWithin(target, base string) bool {
	return pathWithin(target, base)
}

// pathWithin checks if target is within base directory. Package-level so the
// validator and the IsPathWithinAny access gate share ONE containment
// definition (handles Windows cross-drive paths and "..": traversal).
func pathWithin(target, base string) bool {
	// Handle Windows cross-drive paths
	// filepath.Rel returns an error when target and base are on different drives
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}

	// A leading ".." component leaves base; a name such as "..key" does not, and
	// must not slip past a deny list built on this check.
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}

	// Double check: joined path must match exactly or be a subpath
	joined := filepath.Join(base, rel)
	// On Windows, paths are case-insensitive, so we need to compare accordingly
	if runtime.GOOS == "windows" {
		lowerJoined := strings.ToLower(joined)
		lowerBase := strings.ToLower(base)
		return lowerJoined == lowerBase || strings.HasPrefix(lowerJoined, strings.TrimRight(lowerBase, string(filepath.Separator))+string(filepath.Separator))
	}
	return joined == base || strings.HasPrefix(joined, strings.TrimRight(base, string(filepath.Separator))+string(filepath.Separator))
}

// checkSymlink checks if any component of the path is a symlink.
func (v *PathValidator) checkSymlink(path string) error {
	// Check each path component
	// Handle cross-platform paths
	sep := string(filepath.Separator)
	components := strings.Split(filepath.Clean(path), sep)

	current := ""
	if filepath.IsAbs(path) {
		if runtime.GOOS == "windows" {
			current = filepath.VolumeName(path) + sep
		} else {
			current = sep
		}
	}

	for _, comp := range components {
		if comp == "" {
			continue
		}
		current = filepath.Join(current, comp)

		info, err := os.Lstat(current)
		if err != nil {
			// Path doesn't exist yet, that's ok for new files
			if os.IsNotExist(err) {
				continue
			}
			return err
		}

		// Check if it's a symlink
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlinks not allowed: %s", current)
		}
	}

	return nil
}

// isGitDirName reports whether a path component names the .git entry on any
// filesystem gokin may run on. macOS and Windows open .GIT as .git, HFS+ also
// ignores zero-width characters, and Windows drops trailing dots and spaces and
// answers to the short name git~1. EvalSymlinks normalizes none of this on macOS.
func isGitDirName(component string) bool {
	component = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, component)
	if stream := strings.IndexByte(component, ':'); stream >= 0 {
		component = component[:stream] // NTFS stream: .git::$INDEX_ALLOCATION
	}
	component = strings.TrimRight(component, ". ")
	return strings.EqualFold(component, ".git") || strings.EqualFold(component, "git~1")
}

// IsBlockedWritePath returns an error if the resolved path points to a location
// that must never be written to by tools. The .git/ directory contains hooks,
// config, and attributes that can execute arbitrary code on git operations.
func IsBlockedWritePath(path string) error {
	cleanPath := filepath.Clean(path)
	// Block paths inside .git/ (hooks, config, attributes — all can execute code)
	// and the .git entry itself (in worktrees it's a file with gitdir: redirect
	// that can point to a directory with malicious hooks).
	for component := range strings.SplitSeq(filepath.ToSlash(cleanPath), "/") {
		if isGitDirName(component) {
			return fmt.Errorf("writing to .git/ directory is blocked for security reasons")
		}
	}
	if dir, err := securefs.WorktreeOwnerStorageDir(); err == nil && pathWithin(denyPathKey(cleanPath), denyPathKey(dir)) {
		return fmt.Errorf("writing to the worktree owner store is blocked")
	}
	return nil
}

// IsGrantableDir reports an error if resolvedDir (an absolute, symlink-resolved
// directory path) must never be added to the allowed set by a user grant. It
// refuses the filesystem root, OS system directories, the .git directory, and
// credential locations. HOME and its ancestors are too broad to grant. Ordinary
// project directories remain grantable even if they contain a .docker folder.
// Writes still require the normal per-tool permissions and IsBlockedWritePath.
func IsGrantableDir(resolvedDir string) error {
	clean := filepath.Clean(resolvedDir)
	key := denyPathKey(clean)

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, canonicalHome := range resolveSecretPaths([]string{home}) {
			if pathWithin(denyPathKey(canonicalHome), key) {
				return fmt.Errorf("refusing to grant your home directory (or a parent of it); grant the specific subdirectory, or copy the file into the workspace")
			}
		}
	}
	// Filesystem / volume root is too broad to ever grant.
	if key == string(filepath.Separator) || clean == filepath.VolumeName(clean)+string(filepath.Separator) {
		return fmt.Errorf("refusing to grant access to the filesystem root")
	}

	// .git is hard-blocked for writes anywhere; also refuse to grant it directly.
	if err := IsBlockedWritePath(clean); err != nil {
		return fmt.Errorf("refusing to grant access to a .git directory")
	}

	// OS system directories.
	systemDirs := []string{"/etc", "/sys", "/proc", "/dev", "/boot", "/var/run"}
	for _, d := range systemDirs {
		if withinBlockedDir(key, d) {
			return fmt.Errorf("refusing to grant access to system directory %s", d)
		}
	}

	if IsSecretPath(clean) {
		return fmt.Errorf("refusing to grant access to a credential location; copy the file into the workspace")
	}

	return nil
}

// withinBlockedDir reports whether clean is inside blocked, comparing against
// BOTH the literal blocked path and its symlink-resolved form. The grant target
// arrives already symlink-resolved (e.g. macOS /etc -> /private/etc), so a
// literal "/etc" blocklist entry would otherwise miss it.
func withinBlockedDir(clean, blocked string) bool {
	if pathWithin(clean, blocked) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(blocked); err == nil && resolved != blocked {
		return pathWithin(clean, resolved)
	}
	return false
}

// SanitizeFilename sanitizes a filename by removing dangerous characters.
func SanitizeFilename(name string) string {
	// Remove null bytes and other dangerous characters
	dangerous := []string{"\x00", "..", "/", "\\", ":", "*", "?", "\"", "<", ">", "|"}
	sanitized := name
	for _, dangerousChar := range dangerous {
		sanitized = strings.ReplaceAll(sanitized, dangerousChar, "_")
	}
	return sanitized
}

// JoinPathSafe joins path components safely.
func JoinPathSafe(base, rel string) (string, error) {
	if base == "" {
		return "", fmt.Errorf("base path cannot be empty")
	}

	cleanBase := filepath.Clean(base)
	cleanRel := filepath.Clean(rel)

	// Don't allow absolute paths in relative part
	if filepath.IsAbs(cleanRel) {
		return "", fmt.Errorf("relative path cannot be absolute")
	}

	joined := filepath.Join(cleanBase, cleanRel)

	// Verify the result is still within base (use separator-aware check to prevent prefix matching bugs)
	if joined != cleanBase && !strings.HasPrefix(joined, cleanBase+string(filepath.Separator)) {
		return "", fmt.Errorf("path traversal attempt detected")
	}

	return joined, nil
}
