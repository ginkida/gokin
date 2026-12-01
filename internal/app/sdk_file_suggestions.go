package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"gokin/internal/gitexec"
	"gokin/internal/security"
)

const (
	sdkFileSuggestionLimit = 15
	sdkFileIndexPathLimit  = 20_000
	sdkFileIndexByteLimit  = 4 << 20
	sdkFileIndexLifetime   = 500 * time.Millisecond
)

type sdkFileSuggestion struct {
	Path string `json:"path"`
}

type sdkSuggestionCandidate struct {
	name, folded, base string
}

type sdkSuggestionIndex struct {
	root       string
	observedAt time.Time
	stamp      [5]os.FileInfo
	candidates []sdkSuggestionCandidate
}

func (a *App) suggestSDKFiles(ctx context.Context, queryArg json.RawMessage) (map[string]any, error) {
	var query *string
	if json.Unmarshal(queryArg, &query) != nil || query == nil || len(*query) > 4096 {
		return nil, fmt.Errorf("file_suggestions requires a bounded query string")
	}
	a.ensureSDKRootBaseline()
	a.mu.Lock()
	workDir, manager := a.workDir, a.permManager
	var exceptions []string
	if a.config != nil {
		exceptions = append(exceptions, a.config.Tools.AllowSecretPaths...)
	}
	a.mu.Unlock()
	suggestions := []sdkFileSuggestion{}
	payload := map[string]any{"cwd": workDir, "suggestions": suggestions}
	if !sdkLocalSuggestionQuery(*query) || len(a.sdkRootBaseline) == 0 {
		return payload, nil
	}
	canonical, err := filepath.EvalSymlinks(workDir)
	if err != nil || canonical != a.sdkRootBaseline[0].canonical {
		return payload, nil
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return payload, nil
	}
	defer root.Close()

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	candidates, err := a.sdkSuggestionCandidates(ctx, root, canonical, *query == "")
	if err != nil {
		return nil, err
	}
	validator := security.NewPathValidator(nil, true)
	validator.SetAllowSecretPaths(exceptions)
	// Only names are cached. The filesystem and current (possibly changed)
	// policy are checked before each candidate can cross the SDK connection.
	for _, name := range rankSDKSuggestions(candidates, strings.ToLower(*query)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rel := filepath.FromSlash(strings.TrimSuffix(name, "/"))
		absolute := filepath.Join(canonical, rel)
		resolved, err := filepath.EvalSymlinks(absolute)
		if err != nil || resolved != absolute || validator.IsSecretPath(absolute) {
			continue
		}
		info, err := root.Lstat(rel)
		if err != nil || !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		if sensitive, _ := security.ClassifySensitivePath(absolute); sensitive ||
			!manager.AllowsDirectHostRead(ctx, workDir, absolute) {
			continue
		}
		name = strings.TrimSuffix(name, "/")
		if info.IsDir() {
			name += "/"
		}
		suggestions = append(suggestions, sdkFileSuggestion{Path: name})
		if len(suggestions) == sdkFileSuggestionLimit {
			break
		}
	}
	payload["suggestions"] = suggestions
	return payload, nil
}

func (a *App) sdkSuggestionCandidates(ctx context.Context, root *os.Root, canonical string, topOnly bool) ([]sdkSuggestionCandidate, error) {
	started := time.Now()
	stamp, stamped := sdkSuggestionIndexStamp(root, topOnly)
	if stamped {
		a.mu.Lock()
		cached := a.sdkFileIndex
		a.mu.Unlock()
		if cached != nil && cached.root == canonical && started.Sub(cached.observedAt) < sdkFileIndexLifetime &&
			sameSDKSuggestionStamp(cached.stamp, stamp) {
			return cached.candidates, nil
		}
	}
	index, err := sdkSuggestionPaths(ctx, root, canonical, topOnly)
	if err != nil {
		return nil, err
	}
	candidates := make([]sdkSuggestionCandidate, 0, len(index))
	for name := range index {
		folded := strings.ToLower(name)
		candidates = append(candidates, sdkSuggestionCandidate{name, folded, path.Base(strings.TrimSuffix(folded, "/"))})
	}
	sort.Slice(candidates, func(i, j int) bool {
		left, right := candidates[i].name, candidates[j].name
		if len(left) != len(right) {
			return len(left) < len(right)
		}
		return left < right
	})
	if stamped && time.Since(started) < sdkFileIndexLifetime {
		if after, ok := sdkSuggestionIndexStamp(root, topOnly); ok && sameSDKSuggestionStamp(stamp, after) {
			a.mu.Lock()
			if a.sdkFileIndex == nil || a.sdkFileIndex.observedAt.Before(started) {
				a.sdkFileIndex = &sdkSuggestionIndex{canonical, started, stamp, candidates}
			}
			a.mu.Unlock()
		}
	}
	return candidates, nil
}

func sdkSuggestionIndexStamp(root *os.Root, topOnly bool) ([5]os.FileInfo, bool) {
	var stamp [5]os.FileInfo
	if topOnly {
		return stamp, false
	}
	for i, name := range [...]string{".", ".gitignore", ".git", ".git/index", ".git/info/exclude"} {
		if i > 2 && (stamp[2] == nil || !stamp[2].IsDir()) {
			break
		}
		info, err := root.Lstat(name)
		if err != nil && !os.IsNotExist(err) {
			return stamp, false
		}
		stamp[i] = info
	}
	return stamp, stamp[0] != nil
}

func sameSDKSuggestionStamp(left, right [5]os.FileInfo) bool {
	for i, a := range left {
		b := right[i]
		if a == nil || b == nil {
			if a != b {
				return false
			}
		} else if !os.SameFile(a, b) || a.ModTime() != b.ModTime() || a.Size() != b.Size() || a.Mode() != b.Mode() {
			return false
		}
	}
	return true
}

func rankSDKSuggestions(candidates []sdkSuggestionCandidate, query string) []string {
	var scores [6][]string
	for _, candidate := range candidates {
		if score := sdkFileSuggestionScore(candidate, query); score > 0 {
			scores[score] = append(scores[score], candidate.name)
		}
	}
	ranked := scores[len(scores)-1]
	for i := len(scores) - 2; i > 0; i-- {
		ranked = append(ranked, scores[i]...)
	}
	return ranked
}

func sdkLocalSuggestionQuery(query string) bool {
	if strings.HasPrefix(query, "/") || strings.ContainsAny(query, "\x00\\") || filepath.VolumeName(query) != "" {
		return false
	}
	for _, part := range strings.Split(query, "/") {
		if part == ".." {
			return false
		}
	}
	return true
}

func sdkSuggestionPaths(ctx context.Context, root *os.Root, canonical string, topOnly bool) (map[string]struct{}, error) {
	index := map[string]struct{}{}
	indexBytes := 0
	add := func(name string) bool {
		if _, ok := index[name]; ok {
			return true
		}
		if len(index) == sdkFileIndexPathLimit || indexBytes+len(name) > sdkFileIndexByteLimit {
			return false
		}
		index[name] = struct{}{}
		indexBytes += len(name)
		return true
	}
	if !topOnly {
		err := sdkGitSuggestionPaths(ctx, canonical, add)
		if err == nil || sdkHasGitMetadata(canonical) {
			return index, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || name == "." {
			return nil
		}
		if entry.Name() == ".git" || entry.Type()&fs.ModeSymlink != 0 {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			keep := add(name + "/")
			if !keep {
				return fs.SkipAll
			}
			if topOnly {
				return fs.SkipDir
			}
		} else if entry.Type().IsRegular() && !add(name) {
			return fs.SkipAll
		}
		return nil
	})
	return index, err
}

func sdkGitSuggestionPaths(parent context.Context, workDir string, add func(string) bool) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	cmd := gitexec.VisibleFilesCommand(ctx, workDir, ".")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 4096), 16<<10)
	scanner.Split(func(data []byte, eof bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, 0); i >= 0 {
			return i + 1, data[:i], nil
		}
		if eof && len(data) != 0 {
			return 0, nil, io.ErrUnexpectedEOF
		}
		return 0, nil, nil
	})
	count := 0
	capped := false
	for scanner.Scan() {
		name := scanner.Text()
		count++
		if count > sdkFileIndexPathLimit {
			capped = true
			break
		}
		if !utf8.ValidString(name) || !fs.ValidPath(name) || name == "." ||
			strings.Contains(name, "\\") || strings.Contains("/"+name+"/", "/.git/") {
			continue
		}
		if !add(name) {
			capped = true
			break
		}
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if !add(dir + "/") {
				capped = true
				break
			}
		}
		if capped {
			break
		}
	}
	if capped || scanner.Err() != nil {
		cancel()
	}
	err = cmd.Wait()
	if err := parent.Err(); err != nil {
		return err
	}
	if capped {
		return nil
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return err
}

func sdkHasGitMetadata(dir string) bool {
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

func sdkFileSuggestionScore(entry sdkSuggestionCandidate, query string) int {
	if query == "" {
		return 1
	}
	candidate, base := entry.folded, entry.base
	switch {
	case candidate == query || base == query:
		return 5
	case strings.HasPrefix(candidate, query) || strings.HasPrefix(base, query):
		return 4
	case strings.Contains(candidate, query):
		return 3
	}
	for _, r := range query {
		i := strings.IndexRune(candidate, r)
		if i < 0 {
			return 0
		}
		candidate = candidate[i+utf8.RuneLen(r):]
	}
	return 2
}
