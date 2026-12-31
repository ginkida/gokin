package tools

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/genai"

	"gokin/internal/cache"
	"gokin/internal/git"
	"gokin/internal/hooks"
	"gokin/internal/logging"
	"gokin/internal/security"
)

// GrepPredictorInterface defines the interface for context predictors used by grep.
type GrepPredictorInterface interface {
	RecordAccess(path, accessType, fromFile string)
}

// GrepTool searches for patterns in files.
type GrepTool struct {
	workDir       string
	gitIgnore     *git.GitIgnore
	cache         *cache.SearchCache
	pathValidator *security.PathValidator
	predictor     GrepPredictorInterface
}

// NewGrepTool creates a new GrepTool instance.
func NewGrepTool(workDir string) *GrepTool {
	gitIgnore := git.NewGitIgnore(workDir)
	_ = gitIgnore.Load() // Ignore error - gitignore is optional

	return &GrepTool{
		workDir:       workDir,
		gitIgnore:     gitIgnore,
		pathValidator: security.NewPathValidator([]string{workDir}, false),
	}
}

// SetGitIgnore sets the gitignore instance for the tool.
func (t *GrepTool) SetGitIgnore(gi *git.GitIgnore) {
	t.gitIgnore = gi
}

// SetCache sets the search cache for the tool.
func (t *GrepTool) SetCache(c *cache.SearchCache) {
	t.cache = c
}

// SetAllowedDirs sets additional allowed directories for path validation.
func (t *GrepTool) SetAllowedDirs(dirs []string) {
	allDirs := append([]string{t.workDir}, dirs...)
	if t.pathValidator == nil {
		t.pathValidator = security.NewPathValidator(allDirs, false)
		return
	}
	t.pathValidator.SetAllowedDirs(allDirs)
}

// SetPredictor sets the context predictor for access pattern learning.
func (t *GrepTool) SetPredictor(p GrepPredictorInterface) {
	t.predictor = p
}

func (t *GrepTool) Name() string {
	return "grep"
}

func (t *GrepTool) Description() string {
	return `Searches for a regex pattern in files. Returns matching lines with file paths and line numbers.

PARAMETERS:
- pattern (required): Regex pattern to search for (e.g., "func.*Error", "TODO:", "import.*react")
- path (optional): File or directory to search in (default: current directory)
- glob (optional): Filter files by pattern (e.g., "*.go", "**/*.ts", "src/**/*.js")
- case_insensitive (optional): If true, ignore case (default: false)
- context_lines (optional): Number of lines to show before/after matches (default: 0)

REGEX TIPS:
- Literal search: "functionName" - finds exact text
- Wildcards: "handle.*Error" - matches handleError, handleUserError, etc.
- Word boundary: "\bfunc\b" - matches "func" but not "function"
- Alternatives: "(error|Error|ERROR)" - matches any case

LIMITATIONS:
- Maximum 500 matches returned
- Files >10MB are skipped
- Binary files are skipped
- Gitignored files are excluded
- Regex with 5+ second compile time will timeout

COMMON PATTERNS:
- Find function: "func\s+FunctionName"
- Find imports: "import.*package"
- Find TODOs: "TODO:|FIXME:|HACK:"
- Find errors: "error|Error|panic"

AFTER SEARCHING - YOU MUST:
1. Summarize: "Found X matches in Y files"
2. Group results by category/file
3. Highlight most relevant matches
4. If no results, explain why and suggest alternatives`
}

func (t *GrepTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{
		Name:        t.Name(),
		Description: t.Description(),
		Parameters: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"pattern": {
					Type:        genai.TypeString,
					Description: "The regex pattern to search for",
				},
				"path": {
					Type:        genai.TypeString,
					Description: "File or directory to search in. Defaults to current directory.",
				},
				"glob": {
					Type:        genai.TypeString,
					Description: "Glob pattern to filter files (e.g., '*.go', '**/*.ts')",
				},
				"case_insensitive": {
					Type:        genai.TypeBoolean,
					Description: "If true, search is case-insensitive",
				},
				"context_lines": {
					Type:        genai.TypeInteger,
					Description: "Number of context lines to show before and after matches",
				},
				"invert": {
					Type:        genai.TypeBoolean,
					Description: "If true, show lines that do NOT match the pattern (like grep -v)",
				},
				"count_only": {
					Type:        genai.TypeBoolean,
					Description: "If true, return only the count of matches per file instead of matching lines",
				},
			},
			Required: []string{"pattern"},
		},
	}
}

func (t *GrepTool) Validate(args map[string]any) error {
	pattern, ok := GetString(args, "pattern")
	if !ok || pattern == "" {
		return NewValidationError("pattern", "is required")
	}

	// Validate regex
	_, err := regexp.Compile(pattern)
	if err != nil {
		return NewValidationError("pattern", fmt.Sprintf("invalid regex: %s", err))
	}

	return nil
}

func (t *GrepTool) Execute(ctx context.Context, args map[string]any) (ToolResult, error) {
	pattern, _ := GetString(args, "pattern")
	searchPath := GetStringDefault(args, "path", t.workDir)
	globPattern := GetStringDefault(args, "glob", "")
	caseInsensitive := GetBoolDefault(args, "case_insensitive", false)
	contextLines := GetIntDefault(args, "context_lines", 0)
	const maxContextLines = 5
	if contextLines > maxContextLines {
		contextLines = maxContextLines
	}
	if contextLines < 0 {
		// A negative value would make start > end in searchFile, so the
		// match-emitting loop never runs and EVERY match is silently dropped
		// ("No matches found" false negative on an investigation-critical tool).
		contextLines = 0
	}
	invertMatch := GetBoolDefault(args, "invert", false)
	countOnly := GetBoolDefault(args, "count_only", false)

	// Make path absolute first (relative to workDir)
	if !filepath.IsAbs(searchPath) {
		searchPath = filepath.Join(t.workDir, searchPath)
	}

	// Validate path if validator is configured
	// Validation happens after making absolute to ensure proper path resolution
	if t.pathValidator != nil {
		validPath, err := t.pathValidator.Validate(searchPath)
		if err != nil {
			return NewErrorResult(fmt.Sprintf("path validation failed: %s", err)), nil
		}
		searchPath = validPath
	}

	files, skipped, err := t.getFilesWithSkipped(searchPath, globPattern)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	footer := skipped.footer()
	// Check cache first
	var cacheKey string
	if t.cache != nil && !hooks.AgentHookActive(ctx) {
		cacheKey = cache.GrepKey(pattern, searchPath, globPattern, caseInsensitive, contextLines)
		if cached, ok := t.cache.GetGrep(cacheKey); ok && grepCachePathsVisible(cached.Matches, files) {
			// Return cached results
			content := cache.FormatCachedGrep(cached, t.workDir)
			if len(cached.Matches) == 0 {
				return NewSuccessResult("No matches found. (cached)" + footer), nil
			}
			cachedCount := cached.MatchCount
			if cachedCount == 0 { // back-compat for entries cached before MatchCount existed
				cachedCount = len(cached.Matches)
			}
			summary := fmt.Sprintf("Found %d match(es) in %d file(s) (cached):\n\n", cachedCount, cached.FileCount)
			return NewSuccessResult(summary + content + footer), nil
		}
	}

	// Compile regex with timeout protection
	regexPattern := pattern
	if caseInsensitive {
		regexPattern = "(?i)" + pattern
	}

	var re *regexp.Regexp
	var compileErr error
	compileDone := make(chan struct{})

	go func() {
		defer close(compileDone)
		re, compileErr = regexp.Compile(regexPattern)
	}()

	compileTimer := time.NewTimer(5 * time.Second)
	select {
	case <-compileDone:
		compileTimer.Stop()
		if compileErr != nil {
			return NewErrorResult(fmt.Sprintf("invalid regex: %s", compileErr)), nil
		}
	case <-compileTimer.C:
		// Goroutine will leak but this is acceptable for rare pathological patterns
		return NewErrorResult("regex compilation timeout: pattern too complex"), nil
	case <-ctx.Done():
		compileTimer.Stop()
		return NewErrorResult("cancelled"), ctx.Err()
	}

	// Safety check: ensure regex was compiled successfully before use
	if re == nil {
		return NewErrorResult("regex compilation failed unexpectedly"), nil
	}

	// Report progress: searching N files
	onProgress := GetProgressCallback(ctx)
	if onProgress != nil && len(files) > 10 {
		onProgress(-1, fmt.Sprintf("Searching %d files for '%s'", len(files), pattern))
	}

	// Search files
	const maxMatches = 500
	var fileMatches []fileMatch
	if invertMatch {
		fileMatches = t.invertMatches(ctx, files, re)
	} else {
		fileMatches = t.searchParallel(ctx, files, re, contextLines, onProgress)
	}

	// Count-only mode
	if countOnly {
		var results strings.Builder
		totalCount := 0
		fileCount := 0
		perFile := map[string]int{}
		for _, fm := range fileMatches {
			relPath, _ := filepath.Rel(t.workDir, fm.path)
			if relPath == "" {
				relPath = fm.path
			}
			count := countRealMatches(fm.matches)
			if count > 0 {
				fmt.Fprintf(&results, "%s: %d\n", relPath, count)
				totalCount += count
				fileCount++
				perFile[relPath] = count
			}
		}
		if totalCount == 0 {
			return NewSuccessResult("No matches found." + footer), nil
		}
		summary := fmt.Sprintf("Total: %d match(es) in %d file(s):\n%s\n", totalCount, fileCount, actionableGrepSummary(perFile, true))
		return NewSuccessResult(summary + results.String() + footer), nil
	}

	// Build results and cache data
	var results strings.Builder
	var cacheMatches []cache.GrepMatch
	matchCount := 0
	fileCount := 0
	perFile := map[string]int{}

	for _, fm := range fileMatches {
		if matchCount >= maxMatches {
			break
		}

		fileCount++
		relPath, _ := filepath.Rel(t.workDir, fm.path)
		if relPath == "" {
			relPath = fm.path
		}
		beforeFileCount := matchCount

		// Record access pattern for predictive loading
		if t.predictor != nil {
			t.predictor.RecordAccess(fm.path, "grep", "")
		}

		for _, match := range fm.matches {
			if matchCount >= maxMatches {
				break
			}
			fmt.Fprintf(&results, "%s:%d: %s\n", relPath, match.lineNum, match.line)
			cacheMatches = append(cacheMatches, cache.GrepMatch{
				FilePath: fm.path,
				LineNum:  match.lineNum,
				Line:     match.line,
			})
			// Count only real matches — context lines are displayed but must not
			// inflate the reported count / the maxMatches cap / per-file density.
			if match.isMatch {
				matchCount++
			}
		}
		if delta := matchCount - beforeFileCount; delta > 0 {
			perFile[relPath] = delta
		}
	}

	// Cache the results
	if t.cache != nil && cacheKey != "" && !hooks.AgentHookActive(ctx) {
		t.cache.SetGrep(cacheKey, cache.GrepResult{
			Matches:    cacheMatches,
			MatchCount: matchCount, // real matches only (context excluded)
			FileCount:  fileCount,
		})
	}

	if matchCount == 0 {
		return NewSuccessResult("No matches found." + footer), nil
	}

	label := "Found"
	if invertMatch {
		label = "Found (inverted)"
	}
	summary := fmt.Sprintf("%s %d match(es) in %d file(s):\n\n", label, matchCount, fileCount)
	if matchCount >= maxMatches {
		summary = fmt.Sprintf("%s %d+ match(es) in %d file(s) (capped at %d — refine pattern for complete results):\n\n", label, matchCount, fileCount, maxMatches)
	}
	return NewSuccessResult(summary + actionableGrepSummary(perFile, false) + "\n" + results.String() + footer), nil
}

func actionableGrepSummary(perFile map[string]int, countOnly bool) string {
	if len(perFile) == 0 {
		return ""
	}
	type fileCount struct {
		path  string
		count int
	}
	files := make([]fileCount, 0, len(perFile))
	for path, count := range perFile {
		files = append(files, fileCount{path: path, count: count})
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].count != files[j].count {
			return files[i].count > files[j].count
		}
		return files[i].path < files[j].path
	})

	limit := 3
	if len(files) < limit {
		limit = len(files)
	}
	var b strings.Builder
	b.WriteString("Actionable summary:\n")
	b.WriteString("- Most relevant files by match density: ")
	for i := 0; i < limit; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s (%d)", files[i].path, files[i].count)
	}
	b.WriteString("\n")
	if countOnly {
		b.WriteString("- Next: run grep without count_only or read the top file(s) before editing.\n\n")
	} else {
		b.WriteString("- Next: read the most relevant file(s) with targeted offsets before editing; do not edit from grep snippets alone.\n\n")
	}
	return b.String()
}

// invertMatches returns lines that do NOT match the regex for each file.
func (t *GrepTool) invertMatches(ctx context.Context, files []string, re *regexp.Regexp) []fileMatch {
	var results []fileMatch

	for _, file := range files {
		select {
		case <-ctx.Done():
			return results
		default:
		}

		f, err := os.Open(file)
		if err != nil {
			continue
		}

		var matches []grepMatch
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
		lineNum := 0
		for scanner.Scan() {
			lineNum++
			line := scanner.Text()
			if !re.MatchString(line) {
				if runes := []rune(line); len(runes) > 500 {
					line = string(runes[:500]) + "..."
				}
				matches = append(matches, grepMatch{lineNum: lineNum, line: line})
			}
		}
		_ = f.Close()

		if len(matches) > 0 {
			results = append(results, fileMatch{path: file, matches: matches})
		}
	}

	// Rank by relevance (match count + source-file bonuses) rather than
	// alphabetical. Makes the top-of-list what the user most likely
	// wanted — first-party source with many hits — instead of whatever
	// sorts lexicographically first.
	sortFileMatchesByRelevance(results)

	return results
}

// searchParallel searches files concurrently using a worker pool.
func (t *GrepTool) searchParallel(ctx context.Context, files []string, re *regexp.Regexp, contextLines int, onProgress ProgressCallback) []fileMatch {
	var wg sync.WaitGroup
	var mu sync.Mutex
	results := make([]fileMatch, 0)

	// Limit concurrency to 10 workers
	semaphore := make(chan struct{}, 10)

	totalFiles := len(files)
	var searchedCount int64

searchLoop:
	for _, file := range files {
		select {
		case <-ctx.Done():
			break searchLoop
		default:
		}

		wg.Add(1)
		semaphore <- struct{}{}

		go func(f string) {
			defer wg.Done()
			defer func() { <-semaphore }()
			defer func() {
				if rec := recover(); rec != nil {
					logging.Error("grep goroutine panic",
						"file", f,
						"panic", rec,
						"stack", logging.PanicStack())
				}
			}()

			matches := t.searchFile(f, re, contextLines)

			mu.Lock()
			searchedCount++
			searched := searchedCount
			matchCount := len(results)
			if len(matches) > 0 {
				results = append(results, fileMatch{path: f, matches: matches})
				matchCount = len(results)
			}
			mu.Unlock()

			// Report progress every 50 files to avoid UI spam
			if onProgress != nil && totalFiles > 20 && searched%50 == 0 {
				progress := float64(searched) / float64(totalFiles)
				onProgress(progress, fmt.Sprintf("%d/%d files, %d matches", searched, totalFiles, matchCount))
			}
		}(file)
	}

	wg.Wait()

	// Rank by relevance — see invertMatches for rationale. The parallel
	// path is the hot one (99% of queries) so this is where the user
	// actually sees the ranking.
	sortFileMatchesByRelevance(results)

	return results
}

type grepMatch struct {
	lineNum int
	line    string
	isMatch bool // true = an actual regex match; false = a surrounding context line
}

// fileMatch holds all matches for a single file.
type fileMatch struct {
	path    string
	matches []grepMatch
}

// credentialSkips counts files that a search found but did not open.
type credentialSkips struct {
	count   int
	example string
	links   int
	link    string
}

func (s *credentialSkips) add(path string) {
	s.count++
	if s.example == "" {
		s.example = filepath.Base(path)
	}
}

func (s *credentialSkips) addLink(path string) {
	s.links++
	if s.link == "" {
		s.link = filepath.Base(path)
	}
}

func (s credentialSkips) footer() string {
	var note string
	if s.count > 0 {
		note = fmt.Sprintf("\n%d credential-like file(s) skipped (e.g. %s); search one explicitly with path=<file> (requires approval)", s.count, s.example)
	}
	return note + s.linkNote()
}

func (s credentialSkips) linkNote() string {
	if s.links == 0 {
		return ""
	}
	return fmt.Sprintf("\n%d linked file(s) or directories skipped (e.g. %s): the link leaves the workspace or opens a credential-like file; the user can add its directory with /add-dir", s.links, s.link)
}

// A cache entry must not reintroduce a file removed by the current deny set.
func grepCachePathsVisible(matches []cache.GrepMatch, files []string) bool {
	visible := make(map[string]bool, len(files))
	for _, file := range files {
		visible[file] = true
	}
	for _, match := range matches {
		if !visible[match.FilePath] {
			return false
		}
	}
	return true
}

func (t *GrepTool) getFiles(searchPath, globPattern string) ([]string, error) {
	files, _, err := t.getFilesWithSkipped(searchPath, globPattern)
	return files, err
}

func (t *GrepTool) getFilesWithSkipped(searchPath, globPattern string) ([]string, credentialSkips, error) {
	var skipped credentialSkips
	if t.pathValidator != nil {
		resolved, err := t.pathValidator.Validate(searchPath)
		if err != nil {
			return nil, skipped, err
		}
		searchPath = resolved
	}
	info, err := os.Stat(searchPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, skipped, fmt.Errorf("path not found: %s", searchPath)
		}
		return nil, skipped, fmt.Errorf("error accessing path: %w", err)
	}
	// An explicit file is authorized by the permission manager's read floor.
	if !info.IsDir() {
		return []string{searchPath}, skipped, nil
	}
	if globPattern == "" {
		globPattern = "**/*"
	}
	var files []string
	err = walkScopedFiles(searchPath, globPattern, t.pathValidator, func(path string, entry fs.DirEntry) error {
		if sensitive, _ := security.ClassifySensitivePath(path); sensitive {
			skipped.add(path)
			return nil
		}
		if t.pathValidator.IsSecretPath(path) {
			return nil
		}
		if t.gitIgnore != nil && t.gitIgnore.IsIgnored(path) {
			return nil
		}
		info, err := os.Stat(path) // follows a symlinked file to its real size
		if err == nil && info.Size() < 10*1024*1024 && !isBinaryFile(path) {
			files = append(files, path)
		}
		return nil
	}, func(path string) {
		if t.gitIgnore == nil || !t.gitIgnore.IsIgnored(path) {
			skipped.addLink(path)
		}
	})
	return files, skipped, err
}

func (t *GrepTool) searchFile(filePath string, re *regexp.Regexp, contextLines int) []grepMatch {
	file, err := os.Open(filePath)
	if err != nil {
		return nil
	}
	defer file.Close()

	// Read all lines for context support
	var allLines []string
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)

	for scanner.Scan() {
		allLines = append(allLines, scanner.Text())
	}

	// Identify the ACTUAL matching lines up front. isMatch is then derived from
	// this set (not from i==lineNum), so a context line that also matches the
	// pattern is correctly counted as a match, and context lines never inflate
	// the count.
	isMatchLine := make([]bool, len(allLines))
	anyMatch := false
	for i, line := range allLines {
		if re.MatchString(line) {
			isMatchLine[i] = true
			anyMatch = true
		}
	}
	if !anyMatch {
		return nil
	}

	var matches []grepMatch
	matchedLines := make(map[int]bool) // Track which lines are already included

	for lineNum := range allLines {
		if !isMatchLine[lineNum] {
			continue
		}
		start := max(lineNum-contextLines, 0)
		end := lineNum + contextLines
		if end >= len(allLines) {
			end = len(allLines) - 1
		}

		// Add all lines in range (the match plus its context), once each.
		for i := start; i <= end; i++ {
			if matchedLines[i] {
				continue // Skip already added lines
			}
			matchedLines[i] = true

			contextLine := allLines[i]
			// Truncate long lines
			if runes := []rune(contextLine); len(runes) > 500 {
				contextLine = string(runes[:500]) + "..."
			}
			matches = append(matches, grepMatch{
				lineNum: i + 1, // 1-indexed
				line:    contextLine,
				isMatch: isMatchLine[i],
			})
		}
	}

	return matches
}

// countRealMatches counts the entries that are actual regex matches (excluding
// surrounding context lines), so reported match counts aren't inflated by
// context_lines.
func countRealMatches(matches []grepMatch) int {
	n := 0
	for _, m := range matches {
		if m.isMatch {
			n++
		}
	}
	return n
}

// isBinaryFile checks if a file is likely binary based on extension or content.
func isBinaryFile(path string) bool {
	// Fast path: known binary extensions (no I/O)
	binaryExts := map[string]bool{
		".exe": true, ".dll": true, ".so": true, ".dylib": true,
		".o": true, ".a": true, ".lib": true,
		".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".ico": true,
		".bmp": true, ".webp": true, ".tiff": true, ".tif": true,
		".pdf": true, ".zip": true, ".tar": true, ".gz": true, ".rar": true,
		".7z": true, ".bz2": true, ".xz": true, ".zst": true,
		".mp3": true, ".mp4": true, ".avi": true, ".mov": true,
		".wav": true, ".flac": true, ".mkv": true,
		".woff": true, ".woff2": true, ".ttf": true, ".eot": true, ".otf": true,
		".wasm": true, ".class": true, ".pyc": true, ".pyo": true,
		".bin": true, ".dat": true, ".db": true, ".sqlite": true,
		".sqlite3": true,
	}

	ext := strings.ToLower(filepath.Ext(path))
	if binaryExts[ext] {
		return true
	}

	// Content sniffing: read first 512 bytes, look for null bytes
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	buf := make([]byte, 512)
	n, err := f.Read(buf)
	if err != nil && err != io.EOF {
		return false
	}
	for i := range n {
		if buf[i] == 0 {
			return true
		}
	}
	return false
}

// SupportsStreaming returns true as grep supports streaming output.
func (t *GrepTool) SupportsStreaming() bool {
	return true
}

// ExecuteStreaming runs grep with streaming output for large result sets.
func (t *GrepTool) ExecuteStreaming(ctx context.Context, args map[string]any) (*StreamingToolResult, error) {
	pattern, _ := GetString(args, "pattern")
	searchPath := GetStringDefault(args, "path", t.workDir)
	globPattern := GetStringDefault(args, "glob", "")
	caseInsensitive := GetBoolDefault(args, "case_insensitive", false)
	contextLines := GetIntDefault(args, "context_lines", 0)
	// Clamp to [0, 5] like the non-streaming path: a negative value makes
	// start > end in searchFile and silently drops every match.
	if contextLines > 5 {
		contextLines = 5
	}
	if contextLines < 0 {
		contextLines = 0
	}

	// Make path absolute
	if !filepath.IsAbs(searchPath) {
		searchPath = filepath.Join(t.workDir, searchPath)
	}

	// Validate path
	if t.pathValidator != nil {
		validPath, err := t.pathValidator.Validate(searchPath)
		if err != nil {
			return nil, fmt.Errorf("path validation failed: %w", err)
		}
		searchPath = validPath
	}

	// Compile regex
	regexPattern := pattern
	if caseInsensitive {
		regexPattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(regexPattern)
	if err != nil {
		return nil, fmt.Errorf("invalid regex: %w", err)
	}

	// Get files to search
	files, err := t.getFiles(searchPath, globPattern)
	if err != nil {
		return nil, err
	}

	// Create streaming result
	result, chunks, errChan, complete := NewStreamingToolResult(100)

	go func() {
		defer complete()
		defer func() {
			if r := recover(); r != nil {
				logging.Error("panic in streaming grep goroutine",
					"panic", r,
					"stack", logging.PanicStack())
				errChan <- fmt.Errorf("internal panic: %v", r)
			}
		}()

		const maxMatches = 500
		matchCount := 0
		fileCount := 0

		// Send header
		chunks <- fmt.Sprintf("Searching %d files for pattern: %s\n\n", len(files), pattern)

		for _, file := range files {
			select {
			case <-ctx.Done():
				errChan <- ctx.Err()
				return
			default:
			}

			if matchCount >= maxMatches {
				chunks <- fmt.Sprintf("\n... (reached %d match limit)\n", maxMatches)
				break
			}

			matches := t.searchFile(file, re, contextLines)
			if len(matches) == 0 {
				continue
			}

			fileCount++
			relPath, _ := filepath.Rel(t.workDir, file)
			if relPath == "" {
				relPath = file
			}

			for _, match := range matches {
				if matchCount >= maxMatches {
					break
				}
				chunks <- fmt.Sprintf("%s:%d: %s\n", relPath, match.lineNum, match.line)
				matchCount++
			}
		}

		// Send summary
		if matchCount == 0 {
			chunks <- "No matches found."
		} else {
			chunks <- fmt.Sprintf("\nFound %d match(es) in %d file(s).\n", matchCount, fileCount)
		}
	}()

	return result, nil
}
