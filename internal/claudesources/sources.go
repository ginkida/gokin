// Package claudesources describes the ordinary filesystem sources selected
// for a Claude-compatible launch. Managed sources are always independent.
package claudesources

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type Source uint8

const (
	User Source = 1 << iota
	Project
	Local
)

// Selection is a set of excluded sources. Its zero value loads all sources.
type Selection uint8

func (s Selection) Includes(source Source) bool {
	return source != 0 && s&Selection(source) == 0
}

func (s Selection) IncludesName(name string) bool {
	return s.Includes(sourceByName(name))
}

// Parse reads the explicit --setting-sources value. An empty value excludes
// every ordinary source.
func Parse(value string) (Selection, error) {
	excluded := Selection(User | Project | Local)
	if value == "" {
		return excluded, nil
	}
	for _, field := range strings.Split(value, ",") {
		source := sourceByName(strings.TrimSpace(field))
		if source == 0 {
			return 0, fmt.Errorf("unknown --setting-sources entry %q (expected user, project or local)", field)
		}
		excluded &^= Selection(source)
	}
	return excluded, nil
}

func sourceByName(name string) Source {
	switch name {
	case "user":
		return User
	case "project":
		return Project
	case "local":
		return Local
	default:
		return 0
	}
}

// RepositoryRoots returns the workspace followed by its parents through the
// nearest Git root. Outside Git the workspace alone owns project catalogs.
func RepositoryRoots(workspace string) []string {
	if workspace == "" {
		return nil
	}
	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return nil
	}
	workspace, err = filepath.EvalSymlinks(workspace)
	if err != nil {
		return nil
	}
	roots := []string{workspace}
	for dir := workspace; ; {
		if info, err := os.Lstat(filepath.Join(dir, ".git")); err == nil && (info.IsDir() || info.Mode().IsRegular()) {
			return roots
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return roots[:1]
		}
		dir = parent
		roots = append(roots, dir)
	}
}
