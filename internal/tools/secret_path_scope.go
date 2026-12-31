package tools

import (
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	"gokin/internal/security"
)

// secretPathScoped exposes the stable validator without swapping it while
// parallel tools run. Kept alongside the allowedDirsSetter propagation path.
type secretPathScoped interface {
	secretPathValidator() *security.PathValidator
}

func (t *BatchTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *CopyTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *DeleteTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *DiffTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *EditTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *FindReferencesTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *GitBlameTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *GitDiffTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *GitLogTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *GitStatusTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *GlobTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *GoSearchTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *GoToDefinitionTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *GrepTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *LSPTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *ListDirTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *MkdirTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *MoveTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *ReadTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *RefactorTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *ReviewChangesTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *RunTestsTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *TreeTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *VerifyCodeTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

func (t *WriteTool) secretPathValidator() *security.PathValidator { return t.pathValidator }

// CheckImpactTool owns the same search engine as grep, including its deny set.
func (t *CheckImpactTool) secretPathValidator() *security.PathValidator {
	return t.engine.pathValidator
}

// credentialContent reports a file whose content only an explicit call naming
// it may return, judging a link by its own name and by what it opens.
func credentialContent(path string, validator *security.PathValidator) bool {
	if sensitive, _ := security.ClassifySensitivePath(path); sensitive {
		return true
	}
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	sensitive, _ := security.ClassifySensitivePath(path)
	return sensitive || validator.IsSecretPath(path)
}

// pathBelow names path relative to the workspace when it lies there: the
// workspace itself may be a skill or a worktree below .claude.
func pathBelow(workDir, path string) string {
	if root, err := filepath.EvalSymlinks(workDir); err == nil {
		workDir = root
	}
	if rel, err := filepath.Rel(workDir, path); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	return path
}

// walkScopedFiles prunes credential subtrees before enumerating them. WalkDir
// never descends into symlinked directories; a symlinked FILE is reported when
// its target is a regular file inside the validator's directories that is
// neither in a credential location nor credential-like (the target itself is
// still reported under its own name). refused, which may be nil, gets the name
// of every other matching link to a file, so a search never drops one silently.
// Glob matching is relative to
// the validated root so a pattern cannot introduce an unvalidated absolute or
// parent directory.
//
// The walk starts at the pattern's static prefix ("src/**/*.go" walks src/) and
// a pattern without "**" never descends deeper than it has segments, so a
// root-level "*.go" reads one directory instead of the whole tree.
func walkScopedFiles(root, pattern string, validator *security.PathValidator, visit func(string, fs.DirEntry) error, refused func(string)) error {
	slashPattern := path.Clean(filepath.ToSlash(pattern)) // "./*.go" is "*.go"
	if !doublestar.ValidatePattern(slashPattern) {
		return doublestar.ErrBadPattern
	}
	walkRoot := root
	if base, _ := doublestar.SplitPattern(slashPattern); base != "" && base != "." {
		walkRoot = filepath.Join(root, filepath.FromSlash(base))
		if rel, err := filepath.Rel(root, walkRoot); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil
		}
	}
	// A link inside the static prefix ("link/sub/*") is followed by the OS before
	// WalkDir sees it, so the place the walk really starts needs the same check.
	realRoot, err := filepath.EvalSymlinks(walkRoot)
	if err != nil {
		return nil
	}
	if !validator.Contains(realRoot) {
		if refused != nil {
			refused(walkRoot)
		}
		return nil
	}
	recursive := strings.Contains(slashPattern, "**")
	segments := strings.Count(strings.Trim(slashPattern, "/"), "/") + 1
	return filepath.WalkDir(walkRoot, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if rel, relErr := filepath.Rel(walkRoot, name); relErr != nil || validator.IsSecretPath(filepath.Join(realRoot, rel)) {
				return filepath.SkipDir
			}
			if !recursive && name != walkRoot {
				if rel, relErr := filepath.Rel(root, name); relErr == nil && strings.Count(filepath.ToSlash(rel), "/")+1 >= segments {
					return filepath.SkipDir
				}
			}
			return nil
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		matched, err := doublestar.Match(slashPattern, filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		if !matched {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(name)
			if err != nil {
				return nil
			}
			if info, err := os.Stat(target); err != nil || !info.Mode().IsRegular() {
				return nil
			}
			if !validator.Contains(target) || credentialContent(target, validator) {
				if refused != nil {
					refused(name)
				}
				return nil
			}
		}
		return visit(name, entry)
	})
}

// Cache-only metadata never enters model arguments or tool execution. Capture
// once before dispatch and reuse it for publication, so a policy change during
// a read cannot put old authority into the new policy's cache namespace.
func secretPathCacheArgs(tool Tool, args map[string]any) map[string]any {
	scoped, ok := tool.(secretPathScoped)
	if !ok || scoped.secretPathValidator() == nil {
		return args
	}
	revision := scoped.secretPathValidator().SecretPathRevision()
	if revision == 0 {
		return args
	}
	cloned := maps.Clone(args)
	if cloned == nil {
		cloned = make(map[string]any)
	}
	cloned["_gokin_secret_path_policy_revision"] = revision
	return cloned
}
