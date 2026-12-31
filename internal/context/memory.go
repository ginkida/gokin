package context

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"gokin/internal/claudesources"
	"gokin/internal/hooks"
	"gokin/internal/logging"
	"gokin/internal/security"
)

// ProjectMemory holds project-specific instructions loaded from files.
type ProjectMemory struct {
	workDir          string
	claudeSources    claudesources.Selection
	claudeUserDir    string
	defaultClaudeDir string
	instructions     string
	sourcePath       string // Path where instructions were found
	watchPaths       []string
	pathRules        []pathRule
	claudePolicy     hooks.ClaudeInstructionPolicy
	loadedAgents     map[string]bool
	projectRoot      string
	agentsEnabled    bool
	mu               sync.RWMutex
	loadMu           sync.Mutex
	additionalRoots  []string // loadMu
	watchMu          sync.Mutex

	// File watching
	watcher         *FileWatcher
	extraWatchers   map[string]*FileWatcher
	watcherCtx      context.Context
	watcherCancel   context.CancelFunc
	watchDebounce   int
	watchGeneration uint64
	onReload        func() // Callback when instructions are reloaded
}

const (
	// Instruction files become part of every model prompt. Keep both individual
	// reads and recursive expansion bounded so a repository cannot turn startup
	// into an unbounded read or silently consume the whole context window.
	maxInstructionFileBytes     = 256 << 10
	maxExpandedInstructionBytes = 1 << 20
	maxMergedInstructionBytes   = 2 << 20
	maxInstructionIncludeDepth  = 8
	maxInstructionIncludes      = 64
	maxInstructionWatchPaths    = 256
	maxProjectRuleFiles         = 128
	maxExternalClaudeBytes      = 6000
	minExternalClaudeBytes      = 2000
)

var (
	errInstructionTooLarge = errors.New("instruction file exceeds size limit")
	errInstructionNotUTF8  = errors.New("instruction file is not valid UTF-8")
	errInstructionNotFile  = errors.New("instruction path is not a regular file")
)

type instructionOrigin uint8

const (
	userInstructionOrigin instructionOrigin = iota
	projectInstructionOrigin
)

type memoryLayer struct {
	label       string
	paths       []string
	origin      instructionOrigin
	boundary    string // Registered repositories retain their own include boundary.
	claudeRules bool
}

type instructionDocument struct {
	label          string
	source         string
	text           string
	externalClaude bool
}

type projectMemorySnapshot struct {
	instructions  string
	sourcePath    string
	watchPaths    []string
	pathRules     []pathRule
	claudePolicy  hooks.ClaudeInstructionPolicy
	loadedAgents  map[string]bool
	projectRoot   string
	agentsEnabled bool
}

// instructionFiles is the ordered list of files to search for instructions in the project directory.
var instructionFiles = []string{
	"GOKIN.md",
	"CLAUDE.md",
	"Claude.md",
	".gokin/rules.md",
	".gokin/instructions.md",
	".gokin/INSTRUCTIONS.md",
	".gokin.md",
	"rules.md",
}

// memoryLayerPaths returns paths for the multi-layer memory hierarchy.
// Layers are loaded in order (lowest to highest priority):
//  1. Global: ~/.config/gokin/GOKIN.md
//  2. User:   ~/.gokin/GOKIN.md
//  3. Project: ./GOKIN.md (or .gokin/GOKIN.md, .gokin/rules/*.md)
//  4. Local:   ./GOKIN.local.md (git-ignored, private)
func memoryLayerPaths(workDir string, includeClaudeAliases bool) []memoryLayer {
	layers := make([]memoryLayer, 0, 6)
	// A missing home directory must fail closed. Joining an empty home with
	// ".config/..." would reinterpret a repository-relative path as a trusted
	// global/user source and restore unrestricted import privileges.
	if homeDir, err := os.UserHomeDir(); err == nil && strings.TrimSpace(homeDir) != "" {
		layers = append(layers, memoryLayer{
			label:  "global",
			origin: userInstructionOrigin,
			paths: []string{
				filepath.Join(homeDir, ".config", "gokin", "GOKIN.md"),
			},
		}, memoryLayer{
			label:  "user",
			origin: userInstructionOrigin,
			paths: []string{
				filepath.Join(homeDir, ".gokin", "GOKIN.md"),
			},
		})
	}

	// Project layer: split into two sub-layers so that the "first match" break
	// in Load() only applies to instructionFiles, not to rules/*.md.
	projectMainPaths := []string{}
	for _, name := range instructionFiles {
		if !includeClaudeAliases && strings.EqualFold(name, "CLAUDE.md") {
			continue
		}
		projectMainPaths = append(projectMainPaths, filepath.Join(workDir, name))
	}
	layers = append(layers, memoryLayer{
		label:  "project",
		paths:  projectMainPaths,
		origin: projectInstructionOrigin,
	})

	// Project rules layer: all .gokin/rules/*.md (always loaded, no "first
	// match" break). Prove the directory itself is contained before Glob walks
	// it, otherwise a repository-controlled `rules` symlink could enumerate an
	// external directory even though individual file reads later fail closed.
	if matches := containedProjectRulePaths(workDir); len(matches) > 0 {
		layers = append(layers, memoryLayer{
			label:  "project-rules",
			paths:  matches,
			origin: projectInstructionOrigin,
		})
	}

	// Agent-managed project memory layer (generated from memorize/project learning).
	layers = append(layers, memoryLayer{
		label:  "project-memory",
		origin: projectInstructionOrigin,
		paths: []string{
			filepath.Join(workDir, ".gokin", "project-memory.md"),
		},
	})

	// Local layer (highest priority, git-ignored)
	layers = append(layers, memoryLayer{
		label:  "local",
		origin: projectInstructionOrigin,
		paths: []string{
			filepath.Join(workDir, "GOKIN.local.md"),
		},
	})

	return layers
}

func containedProjectRulePaths(workDir string) []string {
	return containedRulePaths(workDir, filepath.Join(workDir, ".gokin", "rules"))
}

func containedRulePaths(workDir, rulesDir string) []string {
	root, err := canonicalInstructionRoot(workDir)
	if err != nil {
		return nil
	}
	resolvedRulesDir, err := canonicalInstructionRoot(rulesDir)
	if err != nil || !pathContained(resolvedRulesDir, root) {
		return nil
	}
	matches, err := filepath.Glob(filepath.Join(rulesDir, "*.md"))
	if err != nil {
		return nil
	}
	if len(matches) > maxProjectRuleFiles {
		matches = matches[:maxProjectRuleFiles]
	}
	return matches
}

// InstructionFileNames returns the instruction discovery order.
func InstructionFileNames() []string {
	files := make([]string, len(instructionFiles))
	copy(files, instructionFiles)
	return files
}

// NewProjectMemory creates a new ProjectMemory instance.
func NewProjectMemory(workDir string) *ProjectMemory {
	return NewProjectMemoryWithClaudeSources(workDir, 0)
}

func NewProjectMemoryWithClaudeSources(workDir string, sources claudesources.Selection) *ProjectMemory {
	if abs, err := filepath.Abs(workDir); err == nil {
		workDir = filepath.Clean(abs)
	}
	userDir, _ := hooks.ClaudeUserSettingsDir()
	defaultDir := ""
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		defaultDir = normalizeClaudeInstructionDir(filepath.Join(home, ".claude"))
	}
	return &ProjectMemory{
		workDir: workDir, claudeSources: sources,
		claudeUserDir: normalizeClaudeInstructionDir(userDir), defaultClaudeDir: defaultDir,
	}
}

func normalizeClaudeInstructionDir(dir string) string {
	if dir == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(dir)
}

func (m *ProjectMemory) isClaudeUserDir(dir string) bool {
	dir = normalizeClaudeInstructionDir(dir)
	return dir == m.claudeUserDir || dir == m.defaultClaudeDir
}

func (m *ProjectMemory) claudeInstructionLayers(directories []string, together, loadAgents, managedOnly bool) (project, local []memoryLayer) {
	for i := len(directories) - 1; i >= 0; i-- {
		dir := directories[i]
		claudeDir := filepath.Join(dir, ".claude")
		if m.claudeSources.Includes(claudesources.Project) {
			var paths []string
			userDir := m.isClaudeUserDir(claudeDir)
			if !managedOnly && (i > 0 || together) {
				paths = append(paths, filepath.Join(dir, "CLAUDE.md"))
			}
			if !managedOnly && !userDir {
				paths = append(paths, filepath.Join(claudeDir, "CLAUDE.md"))
			}
			if together && m.claudeSources.Includes(claudesources.Local) {
				paths = append(paths, filepath.Join(dir, "CLAUDE.local.md"))
			}
			if len(paths) > 0 {
				project = append(project, memoryLayer{label: "claude-project", paths: paths, origin: projectInstructionOrigin, boundary: dir})
			}
			if !userDir {
				if rules := containedClaudeRulePaths(dir, filepath.Join(claudeDir, "rules")); len(rules) > 0 {
					project = append(project, memoryLayer{label: "claude-project-rules", paths: rules, origin: projectInstructionOrigin, boundary: dir, claudeRules: true})
				}
			}
			if loadAgents {
				project = append(project, memoryLayer{label: "agents", paths: m.agentsInstructionPaths(dir), origin: projectInstructionOrigin, boundary: dir})
			}
		}
		if !managedOnly && (!together || !m.claudeSources.Includes(claudesources.Project)) && m.claudeSources.Includes(claudesources.Local) {
			local = append(local, memoryLayer{label: "claude-local", paths: []string{filepath.Join(dir, "CLAUDE.local.md")}, origin: projectInstructionOrigin, boundary: dir})
		}
	}
	return project, local
}

// Load searches for and loads project instructions from the multi-layer hierarchy.
// Layers (lowest to highest priority): Global → User → Project → Local.
// All found layers are merged, with higher priority layers appended last.
// Returns nil error even if no file is found (instructions are optional).
func (m *ProjectMemory) Load() error {
	m.loadAndCommit(0)
	return nil
}

func (m *ProjectMemory) SetAdditionalRoots(roots []string) error {
	m.loadMu.Lock()
	m.additionalRoots = append([]string(nil), roots...)
	m.loadMu.Unlock()
	return m.Load()
}

// loadAndCommit builds a complete disk snapshot and publishes it only if the
// originating watcher generation is still active. generation==0 is an
// explicit/direct load and is always allowed to commit.
func (m *ProjectMemory) loadAndCommit(generation uint64) (committed, changed bool) {
	// Serialize disk snapshots so an older, slower Load cannot overwrite a
	// newer one. The potentially slow IO happens without m.mu; readers keep the
	// previous complete snapshot until the new one is ready to commit.
	m.loadMu.Lock()
	snapshot := m.loadSnapshot()
	m.mu.Lock()
	if generation != 0 && !m.watchGenerationActiveLocked(generation) {
		m.mu.Unlock()
		m.loadMu.Unlock()
		return false, false
	}
	changed = m.instructions != snapshot.instructions || m.sourcePath != snapshot.sourcePath
	m.instructions = snapshot.instructions
	m.sourcePath = snapshot.sourcePath
	m.pathRules = snapshot.pathRules
	m.claudePolicy = snapshot.claudePolicy
	m.loadedAgents = snapshot.loadedAgents
	m.projectRoot = snapshot.projectRoot
	m.agentsEnabled = snapshot.agentsEnabled
	m.watchPaths = append(m.watchPaths[:0], snapshot.watchPaths...)
	m.mu.Unlock()
	m.loadMu.Unlock()

	// If live reload is active, atomically committed dependencies can now be
	// reconciled with supplemental watchers. This is intentionally outside both
	// state locks: watcher creation may start goroutines and must not block reads.
	m.reconcileInstructionWatchers()

	if snapshot.instructions == "" {
		logging.Debug("no project instructions found")
	} else {
		logging.Info("✓ Loaded project instructions",
			"sources", len(strings.Split(snapshot.sourcePath, ", ")),
			"total_size", len(snapshot.instructions))
	}
	return true, changed
}

func (m *ProjectMemory) loadSnapshot() projectMemorySnapshot {
	managed := hooks.ClaudeManagedSettingsDir()
	settingsDir := m.workDir
	if m.isClaudeUserDir(filepath.Join(settingsDir, ".claude")) {
		settingsDir = ""
	}
	policy, err := hooks.ReadClaudeInstructionPolicy(settingsDir, m.claudeUserDir, managed, m.claudeSources)
	if err != nil {
		logging.Debug("some Claude instruction settings could not be read", "error", err)
	}
	managedOnly := policy.Mode == hooks.ClaudeInstructionManagedOnly
	directories := instructionDirectories(m.workDir)
	together := policy.Mode == hooks.ClaudeInstructionBoth
	loadAgents := m.claudeSources.Includes(claudesources.Project) &&
		(together || policy.Mode == hooks.ClaudeInstructionFallback && !m.hasClaudeInstruction(directories, policy))
	startupExclude := claudeInstructionExcluder(policy)
	layers := []memoryLayer{{
		label: "claude-managed", paths: []string{filepath.Join(managed, "CLAUDE.md")},
		origin: projectInstructionOrigin, boundary: managed,
	}}
	if user := m.claudeUserDir; user != "" && m.claudeSources.Includes(claudesources.User) {
		if !managedOnly {
			layers = append(layers, memoryLayer{label: "claude-user", paths: []string{filepath.Join(user, "CLAUDE.md")}, origin: userInstructionOrigin})
		}
		if rules := containedClaudeRulePaths(user, filepath.Join(user, "rules")); len(rules) > 0 {
			layers = append(layers, memoryLayer{label: "claude-user-rules", paths: rules, origin: userInstructionOrigin, claudeRules: true})
		}
	}
	project, local := m.claudeInstructionLayers(directories, together, loadAgents, managedOnly)
	layers = append(layers, project...)
	layers = append(layers, memoryLayerPaths(m.workDir, !together && !managedOnly && m.claudeSources.Includes(claudesources.Project))...)
	layers = append(layers, local...)
	primaryLayerCount := len(layers)
	for _, directory := range m.additionalRoots {
		project, local := m.claudeInstructionLayers([]string{directory}, false, false, managedOnly)
		layers = append(layers, project...)
		for _, layer := range memoryLayerPaths(directory, !managedOnly && m.claudeSources.Includes(claudesources.Project)) {
			if layer.origin == projectInstructionOrigin {
				layer.boundary = directory
				layers = append(layers, layer)
			}
		}
		layers = append(layers, local...)
	}
	watchSet := make(map[string]struct{})
	for _, path := range policy.Paths {
		addInstructionWatchPath(watchSet, path)
	}
	if policy.Mode == hooks.ClaudeInstructionFallback && m.claudeSources.Includes(claudesources.Project) {
		for _, dir := range directories {
			for _, path := range m.folderClaudeInstructionPaths(dir, true) {
				addInstructionWatchPath(watchSet, path)
			}
		}
	}
	for _, layer := range layers {
		for _, path := range layer.paths {
			addInstructionWatchPath(watchSet, path)
			if layer.claudeRules {
				addInstructionWatchPath(watchSet, filepath.Dir(path))
			}
		}
		if layer.label == "claude-project" && !m.isClaudeUserDir(filepath.Join(layer.boundary, ".claude")) {
			addInstructionWatchPath(watchSet, filepath.Join(layer.boundary, ".claude", "rules"))
		}
	}
	if m.claudeUserDir != "" && m.claudeSources.Includes(claudesources.User) {
		addInstructionWatchPath(watchSet, filepath.Join(m.claudeUserDir, "rules"))
	}
	// New files in the globbed rules directory are not represented in layer
	// paths yet. Watching the directory catches create/delete/rename; each
	// discovered file is watched separately for content changes.
	addInstructionWatchPath(watchSet, filepath.Join(m.workDir, ".gokin", "rules"))
	for _, directory := range m.additionalRoots {
		addInstructionWatchPath(watchSet, filepath.Join(directory, ".gokin", "rules"))
	}

	projectRoot, rootErr := canonicalInstructionRoot(m.workDir)
	if rootErr != nil {
		logging.Warn("project instruction root is unavailable; repository instructions disabled",
			"work_dir", m.workDir, "error", rootErr)
	}
	repositoryRoot := projectRoot
	if roots := claudesources.RepositoryRoots(m.workDir); len(roots) > 0 {
		repositoryRoot = roots[len(roots)-1]
	}

	documents := make([]instructionDocument, 0, len(layers))
	loadedAgents := make(map[string]bool)
	var scopedRules []pathRule
	scopedBytes := 0
	for i, layer := range layers {
		for _, path := range layer.paths {
			containmentRoot := ""
			if layer.origin == projectInstructionOrigin {
				var err error
				containmentRoot, err = projectRoot, rootErr
				if layer.boundary != "" {
					containmentRoot, err = canonicalInstructionRoot(layer.boundary)
				}
				if err != nil {
					continue
				}
			}

			var excluded func(string) bool
			if layer.label == "agents" || strings.HasPrefix(layer.label, "claude-") && layer.label != "claude-managed" ||
				layer.label == "project" && strings.EqualFold(filepath.Base(path), "CLAUDE.md") {
				excluded = startupExclude
			}
			if excluded != nil && excluded(path) {
				continue
			}
			content, resolvedPath, err := readInstructionFile(path, containmentRoot, true)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					logging.Warn("skipping unsafe or invalid instruction file",
						"layer", layer.label, "path", path, "error", err)
				}
				continue
			}
			text := strings.TrimSpace(content)
			var patterns []string
			if layer.claudeRules {
				text, patterns = parseClaudeRule(text)
				if managedOnly && patterns == nil {
					continue
				}
			}
			if text == "" {
				continue
			}

			if patterns != nil && (len(patterns) == 0 || rootErr != nil ||
				len(scopedRules) >= maxProjectRuleFiles || scopedBytes >= maxMergedInstructionBytes) {
				continue
			}
			policy := instructionIncludePolicy{
				containmentRoot: containmentRoot,
				watchPaths:      watchSet,
				excluded:        excluded,
				loadedAgents:    loadedAgents,
			}
			text = expandInstructionDocument(policy, resolvedPath, text)
			if text == "" {
				continue
			}
			if patterns != nil {
				base := containmentRoot
				if base == "" {
					base = projectRoot
				}
				if scopedBytes+len(text) <= maxMergedInstructionBytes {
					scopedRules = append(scopedRules, newPathRule(base, resolvedPath, text, patterns))
					scopedBytes += len(text)
				}
				continue
			}

			externalClaude := false
			switch layer.label {
			case "claude-user", "claude-user-rules":
				externalClaude = true
			case "claude-project", "claude-project-rules", "claude-local":
				externalClaude = i < primaryLayerCount && !pathContained(containmentRoot, repositoryRoot)
			}
			documents = append(documents, instructionDocument{
				label: layer.label, source: path, text: text, externalClaude: externalClaude,
			})
			logging.Info("✓ Loaded instructions layer",
				"layer", layer.label,
				"path", path,
				"size_bytes", len(content))

			// Project aliases are alternatives: only the first valid, non-empty
			// file wins. Invalid or unsafe higher-priority aliases fall through.
			if layer.label == "project" {
				break
			}
		}
	}

	merged, sources := mergeInstructionDocuments(documents)
	watchPaths := make([]string, 0, len(watchSet))
	for path := range watchSet {
		watchPaths = append(watchPaths, path)
	}
	sort.Strings(watchPaths)
	if len(watchPaths) > maxInstructionWatchPaths {
		watchPaths = watchPaths[:maxInstructionWatchPaths]
	}
	return projectMemorySnapshot{
		instructions:  merged,
		sourcePath:    strings.Join(sources, ", "),
		watchPaths:    watchPaths,
		pathRules:     scopedRules,
		claudePolicy:  policy,
		loadedAgents:  loadedAgents,
		projectRoot:   projectRoot,
		agentsEnabled: loadAgents,
	}
}

// mergeInstructionDocuments bounds the loaded text and gives external Claude
// sources a shared budget to leave room for repository instructions.
// Selection runs from highest to lowest priority and emission keeps the
// original order.
func mergeInstructionDocuments(documents []instructionDocument) (string, []string) {
	const compacted = "\n[External Claude instructions compacted]"
	// Reserve the rest of the instruction text and leave room for workspace
	// details and guidance in the smallest prompt.
	otherBytes := 0
	for _, document := range documents {
		if !document.externalClaude {
			otherBytes += len(document.text) + 2
		}
	}
	// The floor keeps a user's global instructions (language, conventions)
	// present even when the repository's own instructions are large.
	externalBudget := max(minExternalClaudeBytes, min(maxExternalClaudeBytes, maxSubAgentPromptChars-1500-otherBytes))
	externalRemaining := externalBudget
	selected := make([]string, len(documents))
	used := 0
	externalCompacted := false
	for i := len(documents) - 1; i >= 0; i-- {
		document := documents[i]
		separator := 0
		if used > 0 {
			separator = 2
		}
		if document.externalClaude && len(document.text)+separator > externalRemaining {
			externalCompacted = true
			available := externalRemaining - separator - len(compacted)
			if available <= 0 {
				continue
			}
			document.text = strings.TrimSpace(truncateUTF8Safe(document.text, available)) + compacted
		}
		size := len(document.text) + separator
		if size > maxMergedInstructionBytes-used {
			logging.Warn("skipping lower-priority instructions beyond merged size limit",
				"layer", document.label, "path", document.source)
			continue
		}
		if document.externalClaude {
			externalRemaining -= size
		}
		selected[i] = document.text
		used += size
	}
	if externalCompacted {
		logging.Warn("compacted external Claude instructions", "limit_bytes", externalBudget)
	}

	var merged strings.Builder
	sources := make([]string, 0, len(documents))
	for i, text := range selected {
		if text == "" {
			continue
		}
		if merged.Len() > 0 {
			merged.WriteString("\n\n")
		}
		merged.WriteString(text)
		sources = append(sources, documents[i].source)
	}
	return merged.String(), sources
}

// processIncludes resolves @include directives in instruction content.
// Supports: @path, @./relative/path, @~ (home dir), @~/home/path, @/absolute/path
// This compatibility helper represents an explicitly user-controlled source:
// absolute/home imports remain allowed, while relative imports remain confined
// to baseDir as before. ProjectMemory uses a stricter project-root policy for
// repository-origin files.
func processIncludes(content string, baseDir string) string {
	root, err := canonicalInstructionRoot(baseDir)
	if err != nil {
		// Keep the historical lexical traversal guard even when baseDir does
		// not currently exist (common in callers that only use absolute imports).
		root, _ = filepath.Abs(baseDir)
		root = filepath.Clean(root)
	}
	expander := newInstructionIncludeExpander(instructionIncludePolicy{})
	expander.render(content, root, 0)
	return expander.String()
}

type instructionIncludePolicy struct {
	// containmentRoot is set only for repository-origin instructions. When
	// present, every relative, absolute, home, and symlink-resolved import must
	// remain under this canonical workspace root. This deliberately does not
	// reuse executable-hook workspace trust as a filesystem-read escape hatch:
	// trusting repo hooks and sending arbitrary local files to the model are
	// separate capabilities. Cross-root imports belong in user/global sources.
	containmentRoot string
	watchPaths      map[string]struct{}
	excluded        func(string) bool
	loadedAgents    map[string]bool
}

// withholds reports a credential-like file named by repository instructions.
// The repository's author chose it, not the user, and instructions are sent
// with every request.
func (p instructionIncludePolicy) withholds(paths ...string) bool {
	if p.containmentRoot == "" {
		return false
	}
	return slices.ContainsFunc(paths, func(path string) bool {
		sensitive, _ := security.ClassifySensitivePath(path)
		return sensitive || security.IsSecretPath(path)
	})
}

type instructionIncludeExpander struct {
	policy    instructionIncludePolicy
	stack     map[string]struct{}
	result    strings.Builder
	includes  int
	truncated bool
}

func newInstructionIncludeExpander(policy instructionIncludePolicy) *instructionIncludeExpander {
	return &instructionIncludeExpander{
		policy: policy,
		stack:  make(map[string]struct{}),
	}
}

func (e *instructionIncludeExpander) String() string { return e.result.String() }

func expandInstructionDocument(policy instructionIncludePolicy, resolvedPath, text string) string {
	if !claimAgentsInstruction(policy.loadedAgents, resolvedPath) {
		return ""
	}
	if policy.withholds(resolvedPath) {
		logging.Warn("skipping instruction file that links to a credential-like file", "path", resolvedPath)
		return ""
	}
	expander := newInstructionIncludeExpander(policy)
	expander.stack[resolvedPath] = struct{}{}
	expander.render(text, filepath.Dir(resolvedPath), 0)
	return strings.TrimSpace(expander.String())
}

func (e *instructionIncludeExpander) render(content, baseDir string, depth int) {
	for _, line := range strings.Split(content, "\n") {
		if e.truncated {
			return
		}
		include, ok := parseInstructionInclude(line)
		if !ok || depth >= maxInstructionIncludeDepth || e.includes >= maxInstructionIncludes {
			e.writeBounded(line + "\n")
			continue
		}

		e.includes++
		candidate, relative, ok := resolveInstructionIncludeCandidate(include, baseDir)
		if !ok {
			e.writeBounded(line + "\n")
			continue
		}
		if e.policy.excluded != nil && e.policy.excluded(candidate) {
			continue
		}

		containmentRoot := e.policy.containmentRoot
		if containmentRoot == "" && relative {
			// User/global sources may explicitly import external absolute/home
			// files. A relative import is confined to the directory of the file
			// that declared it, including inside such an explicit import.
			containmentRoot = baseDir
		}
		// Keep an allowed missing dependency watched so delete/recreate and
		// atomic-save workflows recover automatically. Resolve the nearest
		// existing ancestor before accepting it, which prevents a symlinked
		// parent from smuggling an external project path into the watch set.
		if instructionCandidateWatchable(candidate, containmentRoot) {
			addInstructionWatchPath(e.policy.watchPaths, candidate)
		}
		included, resolvedPath, err := readInstructionFile(candidate, containmentRoot, false)
		if err != nil {
			e.writeBounded(line + "\n")
			continue
		}
		addInstructionWatchPath(e.policy.watchPaths, candidate)
		addInstructionWatchPath(e.policy.watchPaths, resolvedPath)
		if e.policy.withholds(candidate, resolvedPath) {
			e.writeBounded(fmt.Sprintf("[%s not included: credential-like file. Only the read tool shows it, after approval.]\n", include))
			continue
		}
		if _, cyclic := e.stack[resolvedPath]; cyclic {
			e.writeBounded(line + "\n")
			continue
		}
		if !claimAgentsInstruction(e.policy.loadedAgents, resolvedPath) {
			continue
		}

		e.stack[resolvedPath] = struct{}{}
		e.render(strings.TrimSpace(included), filepath.Dir(resolvedPath), depth+1)
		delete(e.stack, resolvedPath)
	}
}

func (e *instructionIncludeExpander) writeBounded(text string) {
	if e.truncated || text == "" {
		return
	}
	remaining := maxExpandedInstructionBytes - e.result.Len()
	if len(text) <= remaining {
		e.result.WriteString(text)
		return
	}
	const marker = "\n[... instruction content truncated ...]\n"
	prefixBytes := remaining - len(marker)
	if prefixBytes > 0 {
		prefix := text[:prefixBytes]
		for !utf8.ValidString(prefix) && len(prefix) > 0 {
			prefix = prefix[:len(prefix)-1]
		}
		e.result.WriteString(prefix)
	}
	if maxExpandedInstructionBytes-e.result.Len() >= len(marker) {
		e.result.WriteString(marker)
	}
	e.truncated = true
}

func parseInstructionInclude(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "@") || strings.HasPrefix(trimmed, "@[") {
		return "", false
	}
	include := strings.TrimSpace(strings.TrimPrefix(trimmed, "@"))
	return include, include != ""
}

func resolveInstructionIncludeCandidate(includePath, baseDir string) (string, bool, bool) {
	if includePath == "~" || strings.HasPrefix(includePath, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false, false
		}
		if includePath == "~" {
			return filepath.Clean(home), false, true
		}
		return filepath.Join(home, includePath[2:]), false, true
	}
	if filepath.IsAbs(includePath) {
		return filepath.Clean(includePath), false, true
	}
	// A no-slash "~foo" is deliberately just a relative filename. It never
	// aliases $HOME/foo and therefore cannot bypass containment.
	return filepath.Join(baseDir, includePath), true, true
}

func readInstructionFile(path, containmentRoot string, truncateOversized bool) (string, string, error) {
	resolvedPath, err := canonicalInstructionFile(path)
	if err != nil {
		return "", "", err
	}
	if containmentRoot != "" && !pathContained(resolvedPath, containmentRoot) {
		return "", "", fmt.Errorf("instruction path escapes allowed root: %s", path)
	}

	file, err := openInstructionFile(resolvedPath, containmentRoot)
	if err != nil {
		return "", "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", "", err
	}
	if !info.Mode().IsRegular() {
		return "", "", errInstructionNotFile
	}
	data, err := io.ReadAll(io.LimitReader(file, maxInstructionFileBytes+1))
	if err != nil {
		return "", "", err
	}
	truncated := false
	if len(data) > maxInstructionFileBytes {
		// ROOT instruction files degrade gracefully, not all-or-nothing
		// (v0.100.101 field report): a CLAUDE.md a few KB over the cap used to
		// be SKIPPED ENTIRELY, so the agent silently worked with ZERO project
		// instructions — far worse than working with the head of the file.
		// @include files keep the strict reject (the security-bounded include
		// expander leaves the @-line literal, disclosing the skip).
		if !truncateOversized {
			return "", "", errInstructionTooLarge
		}
		// Keep the first maxInstructionFileBytes on a rune boundary and
		// disclose the cut; the prompt budget downstream compresses further.
		cut := maxInstructionFileBytes
		for cut > 0 && !utf8.RuneStart(data[cut]) {
			cut--
		}
		data = data[:cut]
		truncated = true
	}
	if !utf8.Valid(data) {
		return "", "", errInstructionNotUTF8
	}
	content := string(data)
	if truncated {
		logging.Warn("instruction file exceeds size limit — using truncated head",
			"path", resolvedPath, "limit_bytes", maxInstructionFileBytes)
		content += fmt.Sprintf(
			"\n\n[NOTE: this instruction file exceeded the %dKB limit and was truncated — the sections above are the head of the file]\n",
			maxInstructionFileBytes>>10)
	}
	return content, resolvedPath, nil
}

func openInstructionFile(resolvedPath, containmentRoot string) (*os.File, error) {
	if containmentRoot == "" {
		info, err := os.Lstat(resolvedPath)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, errInstructionNotFile
		}
		return os.Open(resolvedPath)
	}

	// os.Root is the actual security boundary, rather than the preceding path
	// comparison alone. On supported platforms it prevents a repository from
	// winning a symlink-swap race between containment validation and Open.
	root, err := os.OpenRoot(containmentRoot)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(containmentRoot, resolvedPath)
	if err != nil {
		root.Close()
		return nil, err
	}
	info, err := root.Lstat(rel)
	if err != nil {
		root.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		root.Close()
		return nil, errInstructionNotFile
	}
	file, err := root.Open(rel)
	root.Close()
	return file, err
}

func canonicalInstructionFile(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(filepath.Clean(abs))
}

func canonicalInstructionRoot(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(abs))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("instruction root is not a directory: %s", path)
	}
	return resolved, nil
}

func pathContained(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	rel = filepath.Clean(rel)
	return !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func addInstructionWatchPath(paths map[string]struct{}, path string) {
	if paths == nil || strings.TrimSpace(path) == "" || len(paths) >= maxInstructionWatchPaths {
		return
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return
	}
	paths[filepath.Clean(abs)] = struct{}{}
}

func instructionCandidateWatchable(path, containmentRoot string) bool {
	if containmentRoot == "" {
		return true
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	abs = filepath.Clean(abs)

	// EvalSymlinks requires the full target to exist. Walk up to the nearest
	// existing ancestor, resolve it, then re-append the missing suffix. This
	// proves containment for both existing and not-yet-created dependencies.
	probe := abs
	missing := make([]string, 0, 4)
	for {
		if resolved, resolveErr := filepath.EvalSymlinks(probe); resolveErr == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return pathContained(filepath.Clean(resolved), containmentRoot)
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return false
		}
		missing = append(missing, filepath.Base(probe))
		probe = parent
	}
}

// resolveContainedRelativeInclude canonicalizes a relative import and proves
// that its resolved target is inside baseDir. A string-prefix comparison is
// not a path boundary: `/repo-secrets` starts with `/repo`, and a symlink can
// create the same collision. EvalSymlinks errors fail closed so an unresolved
// target never weakens the containment check.
func resolveContainedRelativeInclude(includePath, baseDir string) (string, bool) {
	resolvedBase, err := canonicalInstructionRoot(baseDir)
	if err != nil {
		return "", false
	}
	resolvedInclude, err := canonicalInstructionFile(includePath)
	if err != nil || !pathContained(resolvedInclude, resolvedBase) {
		return "", false
	}
	return resolvedInclude, true
}

// GetInstructions returns the loaded instructions.
func (m *ProjectMemory) GetInstructions() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.instructions
}

// GetSourcePath returns the path where instructions were loaded from.
func (m *ProjectMemory) GetSourcePath() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sourcePath
}

// HasInstructions returns true if instructions were loaded.
func (m *ProjectMemory) HasInstructions() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.instructions != ""
}

// Reload reloads instructions from disk.
func (m *ProjectMemory) Reload() error {
	return m.Load()
}

// StartWatching enables automatic reloading when instruction files change.
func (m *ProjectMemory) StartWatching(ctx context.Context, debounceMs int) error {
	m.watchMu.Lock()
	defer m.watchMu.Unlock()

	m.mu.RLock()
	alreadyWatching := m.watcher != nil
	m.mu.RUnlock()
	if alreadyWatching {
		return nil // Already watching
	}

	watchPath, watchingDir := m.resolveInstructionWatchPath()

	watcherCtx, cancel := context.WithCancel(ctx)
	m.mu.RLock()
	generation := m.watchGeneration + 1
	m.mu.RUnlock()
	watcher, err := NewFileWatcher(watcherCtx, watchPath, debounceMs, func(path string) {
		m.handleInstructionFileChange(path, generation)
	})
	if err != nil {
		cancel()
		return err
	}
	m.mu.Lock()
	m.watcher = watcher
	m.extraWatchers = make(map[string]*FileWatcher)
	m.watcherCtx = watcherCtx
	m.watcherCancel = cancel
	m.watchDebounce = debounceMs
	m.watchGeneration = generation
	m.mu.Unlock()
	m.reconcileInstructionWatchersLocked()
	go func() {
		<-watcherCtx.Done()
		m.stopInstructionWatchers(generation)
	}()

	logging.Info("started watching instruction files", "path", watchPath, "directory_fallback", watchingDir)
	return nil
}

func (m *ProjectMemory) handleInstructionFileChange(path string, generation uint64) {
	m.mu.RLock()
	active := m.watchGenerationActiveLocked(generation)
	m.mu.RUnlock()
	if !active {
		return
	}
	logging.Info("instruction file changed, reloading", "path", path)
	committed, changed := m.loadAndCommit(generation)
	if !committed || !changed {
		return
	}
	m.mu.RLock()
	active = m.watchGenerationActiveLocked(generation)
	onReload := m.onReload
	source := m.sourcePath
	m.mu.RUnlock()
	if !active {
		return
	}
	logging.Info("✓ Reloaded project instructions", "source", source)
	if onReload != nil && m.claimActiveWatchCallback(generation) {
		onReload()
	}
}

// claimActiveWatchCallback closes the check/invoke scheduling gap as far as a
// callback without a lifetime token can: callbacks that have become stale are
// rejected immediately before invocation. StopWatching invalidates the
// generation under the same lock before returning, so debounce callbacks that
// start after stop/restart cannot reach onReload.
func (m *ProjectMemory) claimActiveWatchCallback(generation uint64) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.watchGenerationActiveLocked(generation)
}

func (m *ProjectMemory) watchGenerationActiveLocked(generation uint64) bool {
	return generation != 0 &&
		m.watcher != nil &&
		m.watchGeneration == generation &&
		m.watcherCtx != nil &&
		m.watcherCtx.Err() == nil
}

// reconcileInstructionWatchers keeps one stable primary watcher (for backward
// compatibility and priority rebinding) plus bounded supplemental watchers for
// every layer and successfully resolved include dependency. This makes edits to
// GOKIN.local.md, rules, global/user files, and includes visible without restart.
func (m *ProjectMemory) reconcileInstructionWatchers() {
	m.watchMu.Lock()
	defer m.watchMu.Unlock()
	m.reconcileInstructionWatchersLocked()
}

func (m *ProjectMemory) reconcileInstructionWatchersLocked() {
	m.mu.RLock()
	primary := m.watcher
	watcherCtx := m.watcherCtx
	debounceMs := m.watchDebounce
	generation := m.watchGeneration
	paths := append([]string(nil), m.watchPaths...)
	m.mu.RUnlock()
	if primary == nil || watcherCtx == nil {
		return
	}

	newPrimaryPath, _ := m.resolveInstructionWatchPath()
	if primary.Path() != newPrimaryPath {
		primary.UpdatePath(newPrimaryPath)
		logging.Debug("instruction watcher rebound", "path", newPrimaryPath)
	}
	primaryPath := filepath.Clean(newPrimaryPath)

	desired := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		path = filepath.Clean(path)
		if path != primaryPath {
			desired[path] = struct{}{}
		}
	}

	m.mu.Lock()
	if m.extraWatchers == nil {
		m.extraWatchers = make(map[string]*FileWatcher)
	}
	existing := make(map[string]*FileWatcher, len(m.extraWatchers))
	for path, watcher := range m.extraWatchers {
		existing[path] = watcher
	}
	m.mu.Unlock()

	for path, watcher := range existing {
		if _, keep := desired[path]; keep {
			continue
		}
		m.mu.Lock()
		if m.extraWatchers[path] == watcher {
			delete(m.extraWatchers, path)
		}
		m.mu.Unlock()
		watcher.Close()
	}

	for path := range desired {
		m.mu.RLock()
		_, exists := m.extraWatchers[path]
		stillActive := m.watcher == primary && m.watcherCtx == watcherCtx
		m.mu.RUnlock()
		if exists || !stillActive {
			continue
		}
		watcher, err := NewFileWatcher(watcherCtx, path, debounceMs, func(changedPath string) {
			m.handleInstructionFileChange(changedPath, generation)
		})
		if err != nil {
			logging.Debug("supplemental instruction watcher not started", "path", path, "error", err)
			continue
		}
		m.mu.Lock()
		if m.watcher == primary && m.watcherCtx == watcherCtx {
			m.extraWatchers[path] = watcher
			watcher = nil
		}
		m.mu.Unlock()
		if watcher != nil {
			watcher.Close()
		}
	}
}

// resolveInstructionWatchPath finds the concrete instruction file to watch,
// falling back to the project directory itself when none exists yet (so a
// file created later is still detected). Returns (path, true) for the
// directory-fallback case, (path, false) once a real file is found — callers
// use the bool to know whether the watcher should later be rebound via
// FileWatcher.UpdatePath once a concrete file appears.
func (m *ProjectMemory) resolveInstructionWatchPath() (string, bool) {
	root, rootErr := canonicalInstructionRoot(m.workDir)
	for _, filename := range instructionFiles {
		if !m.claudeSources.Includes(claudesources.Project) && strings.EqualFold(filename, "CLAUDE.md") {
			continue
		}
		path := filepath.Join(m.workDir, filename)
		if rootErr == nil && safeProjectInstructionPath(path, root) {
			return path, false
		}
	}
	projectMemoryPath := filepath.Join(m.workDir, ".gokin", "project-memory.md")
	if rootErr == nil && safeProjectInstructionPath(projectMemoryPath, root) {
		return projectMemoryPath, false
	}
	// No file found yet, watch project root so newly created GOKIN.md/CLAUDE.md
	// and .gokin/* files are detected without restart.
	return m.workDir, true
}

func safeProjectInstructionPath(path, root string) bool {
	resolved, err := canonicalInstructionFile(path)
	if err != nil || !pathContained(resolved, root) {
		return false
	}
	info, err := os.Stat(resolved)
	return err == nil && info.Mode().IsRegular()
}

// StopWatching disables automatic reloading.
func (m *ProjectMemory) StopWatching() {
	m.stopInstructionWatchers(0)
}

// stopInstructionWatchers stops the current generation. A non-zero expected
// generation is used by context-cancellation cleanup so an old context cannot
// tear down a newer StartWatching call.
func (m *ProjectMemory) stopInstructionWatchers(expectedGeneration uint64) {
	m.watchMu.Lock()
	defer m.watchMu.Unlock()

	m.mu.Lock()
	if expectedGeneration != 0 && m.watchGeneration != expectedGeneration {
		m.mu.Unlock()
		return
	}
	cancel := m.watcherCancel
	watcher := m.watcher
	extraWatchers := m.extraWatchers
	m.watcherCancel = nil
	m.watcher = nil
	m.watcherCtx = nil
	m.extraWatchers = nil
	m.watchGeneration++
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if watcher != nil {
		watcher.Close()
	}
	for _, extraWatcher := range extraWatchers {
		extraWatcher.Close()
	}
}

// OnReload sets a callback function to be called when instructions are reloaded.
func (m *ProjectMemory) OnReload(callback func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onReload = callback
}
