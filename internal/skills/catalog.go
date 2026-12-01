package skills

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"gokin/internal/claudesources"
	"gokin/internal/hooks"
	"gokin/internal/permission"

	"gopkg.in/yaml.v3"
)

const (
	// Skill bodies travel through the regular tool-result channel. Keeping the
	// source below that channel's cap prevents silently truncated workflows.
	MaxSkillBytes         = 28 * 1024
	maxDescriptionBytes   = 512
	maxDisplayNameBytes   = 128
	maxWhenToUseBytes     = 512
	maxArgumentHintBytes  = 256
	maxSkillArgumentBytes = 64
	maxSkillArgumentCount = 32
	MaxSkillCount         = 128
	MaxSkillScanEntries   = 256
	MaxCatalogBytes       = 2 * 1024 * 1024
)

var (
	validSkillName    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	validArgumentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,63}$`)
)

// Root is one skill-discovery directory. Earlier roots have higher priority.
type Root struct {
	Path                string
	Source              string
	Boundary            string // Optional trusted ancestor; Path may not resolve outside it.
	Commands            bool   // Legacy Claude command files rather than SKILL.md folders.
	worktreeReadThrough bool
}

// Skill is one validated, immutable workflow loaded from SKILL.md.
type Skill struct {
	Name                   string
	DisplayName            string
	Description            string
	WhenToUse              string
	ArgumentHint           string
	Arguments              []string
	AllowedTools           []string
	DisallowedTools        []string
	Body                   string
	Source                 string
	Path                   string
	DisableModelInvocation bool
	UserInvocable          bool
	Context                string
	Agent                  string
	Background             bool
	Model                  string
	Effort                 string
	Hooks                  []hooks.ClaudeCommand
	plugin                 *hooks.ClaudePlugin
}

type skillFrontmatter struct {
	Name                   yaml.Node `yaml:"name"`
	Description            yaml.Node `yaml:"description"`
	DisableModelInvocation bool      `yaml:"disable-model-invocation"`
	UserInvocable          *bool     `yaml:"user-invocable"`

	// Recognized Claude-compatible metadata. These fields do not grant
	// capabilities, so older Gokin runtimes may safely load the workflow even
	// before they surface the metadata in the UI.
	WhenToUse    yaml.Node `yaml:"when_to_use"`
	ArgumentHint yaml.Node `yaml:"argument-hint"`
	Arguments    yaml.Node `yaml:"arguments"`

	// Recognized execution controls. Silently ignoring any of these could run a
	// workflow with broader tools, a different agent/model, or missing hooks and
	// path/shell constraints. Keep their raw YAML shape for compatibility, then
	// reject them explicitly until the corresponding behavior is implemented.
	AllowedTools    yaml.Node `yaml:"allowed-tools"`
	DisallowedTools yaml.Node `yaml:"disallowed-tools"`
	Model           yaml.Node `yaml:"model"`
	Effort          yaml.Node `yaml:"effort"`
	Context         yaml.Node `yaml:"context"`
	Agent           yaml.Node `yaml:"agent"`
	Background      *bool     `yaml:"background"`
	Hooks           yaml.Node `yaml:"hooks"`
	Paths           yaml.Node `yaml:"paths"`
	Shell           yaml.Node `yaml:"shell"`
}

func (fm skillFrontmatter) unsupportedExecutionField() string {
	fields := []struct {
		name string
		node yaml.Node
	}{
		{"paths", fm.Paths},
		{"shell", fm.Shell},
	}
	for _, field := range fields {
		if field.node.Kind != 0 {
			return field.name
		}
	}
	return ""
}

// Catalog discovers skills and atomically swaps validated snapshots, so a
// model call can reload files without racing concurrent declaration/list calls.
type Catalog struct {
	mu               sync.RWMutex
	reloadMu         sync.Mutex
	roots            []Root
	additionalRoots  []Root // reloadMu; explicit registered repository roots
	claudeSources    claudesources.Selection
	skills           map[string]Skill
	warnings         []string
	metadata         [sha256.Size]byte
	metadataIsStable bool
	revision         uint64
	plugins          *hooks.Manager
}

// NewCatalog creates and initially loads a catalog.
func NewCatalog(roots []Root) *Catalog {
	return NewCatalogWithClaudeSources(roots, 0)
}

func NewCatalogWithClaudeSources(roots []Root, sources claudesources.Selection) *Catalog {
	c := &Catalog{
		roots:         append([]Root(nil), roots...),
		skills:        make(map[string]Skill),
		claudeSources: sources,
	}
	c.Reload()
	return c
}

// DefaultRoots returns project and user skill locations. Personal roots win
// over project roots, matching Claude Code's user-over-project precedence;
// native Gokin roots win over Claude-compatible roots at the same scope.
func DefaultRoots(workDir string) []Root {
	return DefaultRootsWithClaudeSources(workDir, 0)
}

func DefaultRootsWithClaudeSources(workDir string, sources claudesources.Selection, additionalDirs ...string) []Root {
	var roots, commandRoots []Root
	home, err := os.UserHomeDir()
	if err == nil && strings.TrimSpace(home) != "" {
		configBase := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
		if configBase == "" {
			configBase = filepath.Join(home, ".config")
		}
		dir := filepath.Join(configBase, "gokin")
		roots = append(roots, Root{Path: filepath.Join(dir, "skills"), Source: "global", Boundary: dir})
	}
	if sources.Includes(claudesources.User) {
		if dir, err := hooks.ClaudeUserSettingsDir(); err == nil {
			roots = append(roots, Root{Path: filepath.Join(dir, "skills"), Source: "claude-global", Boundary: dir})
			commandRoots = append(commandRoots, Root{Path: filepath.Join(dir, "commands"), Source: "claude-global", Boundary: dir, Commands: true})
		}
	}
	roots = append(roots, Root{Path: filepath.Join(workDir, ".gokin", "skills"), Source: "project", Boundary: workDir})
	if sources.Includes(claudesources.Project) {
		projectDirs := claudesources.RepositoryRoots(workDir)
		if len(projectDirs) == 0 && workDir != "" {
			projectDirs = []string{workDir}
		}
		for index, dir := range append(projectDirs, additionalDirs...) {
			project := filepath.Join(dir, ".claude")
			readThrough := index == len(projectDirs)-1
			roots = append(roots, Root{Path: filepath.Join(project, "skills"), Source: "claude-project", Boundary: dir, worktreeReadThrough: readThrough})
			commandRoots = append(commandRoots, Root{Path: filepath.Join(project, "commands"), Source: "claude-project", Boundary: dir, Commands: true, worktreeReadThrough: readThrough})
		}
	}
	return append(roots, commandRoots...)
}

func (root Root) discoveryRoot() Root {
	if root.worktreeReadThrough {
		kind := filepath.Base(root.Path)
		root.Boundary = claudesources.WorktreeProjectRoot(root.Boundary, kind)
		root.Path = filepath.Join(root.Boundary, ".claude", kind)
	}
	return root
}

// Reload rescans every root and atomically publishes a fresh snapshot. Broken
// skills are skipped with warnings; one malformed workflow must not disable all
// other project skills.
func (c *Catalog) Reload() []string {
	c.reloadMu.Lock()
	defer c.reloadMu.Unlock()
	return c.reloadLocked()
}

func (c *Catalog) SetAdditionalProjectRoots(directories []string) []string {
	c.reloadMu.Lock()
	defer c.reloadMu.Unlock()
	c.additionalRoots = nil
	for _, directory := range directories {
		c.additionalRoots = append(c.additionalRoots, Root{Path: filepath.Join(directory, ".gokin", "skills"), Source: "project", Boundary: directory})
		if c.claudeSources.Includes(claudesources.Project) {
			c.additionalRoots = append(c.additionalRoots,
				Root{Path: filepath.Join(directory, ".claude", "skills"), Source: "claude-project", Boundary: directory},
				Root{Path: filepath.Join(directory, ".claude", "commands"), Source: "claude-project", Boundary: directory, Commands: true})
		}
	}
	return c.reloadLocked()
}

// ReloadIfChanged avoids reparsing every bounded SKILL.md body when request
// schema is rebuilt but the discovery tree is unchanged. The fast fingerprint
// covers roots, bounded directory entries, and SKILL.md type/size/nanosecond
// mtime. Reload remains the authoritative path before an actual invocation, so
// even a filesystem that permits an in-place same-size, same-mtime rewrite
// cannot cause stale instructions to be executed.
func (c *Catalog) ReloadIfChanged() []string {
	c.reloadMu.Lock()
	defer c.reloadMu.Unlock()

	if c.plugins != nil {
		return c.reloadLocked()
	}
	metadata := c.metadataFingerprint()
	c.mu.RLock()
	unchanged := c.metadataIsStable && metadata == c.metadata
	warnings := append([]string(nil), c.warnings...)
	c.mu.RUnlock()
	if unchanged {
		return warnings
	}
	return c.reloadLocked()
}

func (c *Catalog) reloadLocked() []string {
	metadataBefore := c.metadataFingerprint()

	next := make(map[string]Skill)
	claimed := make(map[string]bool)
	var warnings []string
	seenRoots := make(map[string]bool)
	totalBytes := 0

	for _, root := range append(append([]Root(nil), c.roots...), c.additionalRoots...) {
		root = root.discoveryRoot()
		root.Path = filepath.Clean(strings.TrimSpace(root.Path))
		if root.Path == "." || seenRoots[root.Path] {
			continue
		}
		seenRoots[root.Path] = true

		secureRoot, err := openSkillRoot(root)
		if err != nil {
			if !os.IsNotExist(err) {
				warnings = append(warnings, fmt.Sprintf("open %s skills: %v", root.Source, err))
			}
			continue
		}
		if root.Commands {
			files, scanErr := commandFiles(secureRoot)
			if scanErr != nil {
				warnings = append(warnings, fmt.Sprintf("%s commands: %v", root.Source, scanErr))
			}
			for _, path := range files {
				name := strings.ReplaceAll(strings.TrimSuffix(filepath.ToSlash(path), ".md"), "/", ":")
				if claimed[name] || len(next) >= MaxSkillCount {
					continue
				}
				claimed[name] = true
				displayPath := filepath.Join(root.Path, path)
				skill, err := loadSkill(secureRoot, path, displayPath, name, root.Source, true)
				if err != nil {
					warnings = append(warnings, fmt.Sprintf("%s command %s: %v", root.Source, displayPath, err))
					continue
				}
				skillBytes := catalogSkillBytes(skill)
				if totalBytes+skillBytes > MaxCatalogBytes {
					warnings = append(warnings, fmt.Sprintf("skill catalog byte limit %d reached; %s ignored", MaxCatalogBytes, displayPath))
					continue
				}
				next[name], totalBytes = skill, totalBytes+skillBytes
			}
			secureRoot.Close()
			continue
		}
		dir, err := secureRoot.Open(".")
		if err != nil {
			secureRoot.Close()
			warnings = append(warnings, fmt.Sprintf("read %s skills: %v", root.Source, err))
			continue
		}
		entries, readErr := dir.ReadDir(MaxSkillScanEntries + 1)
		dir.Close()
		if readErr != nil && readErr != io.EOF {
			secureRoot.Close()
			warnings = append(warnings, fmt.Sprintf("read %s skills: %v", root.Source, readErr))
			continue
		}
		if len(entries) > MaxSkillScanEntries {
			warnings = append(warnings, fmt.Sprintf("%s skills: entry limit %d reached; remaining entries ignored", root.Source, MaxSkillScanEntries))
			entries = entries[:MaxSkillScanEntries]
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

		for _, entry := range entries {
			if len(next) >= MaxSkillCount {
				warnings = append(warnings, fmt.Sprintf("skill count limit %d reached; lower-priority skills ignored", MaxSkillCount))
				break
			}
			// A symlinked directory/file could escape the trusted skill root. Skills
			// are instructions, so fail closed instead of following it.
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			if _, err := secureRoot.Stat(filepath.Join(entry.Name(), ".claude-plugin", "plugin.json")); err == nil {
				continue
			}
			rawDirectoryName := entry.Name()
			directoryName := strings.ToLower(rawDirectoryName)
			relativePath := filepath.Join(entry.Name(), "SKILL.md")
			displayPath := filepath.Join(root.Path, relativePath)
			if rawDirectoryName != directoryName || strings.TrimSpace(rawDirectoryName) != rawDirectoryName || !validSkillName.MatchString(directoryName) {
				warnings = append(warnings, fmt.Sprintf("%s skill %s: invalid skill directory name %q", root.Source, displayPath, entry.Name()))
				continue
			}
			if claimed[directoryName] {
				continue // Earlier (more specific) directory key wins.
			}
			// Presence of a valid higher-priority directory reserves its invocation
			// key even when the document is malformed. Frontmatter metadata may not
			// make discovery fall through to a lower-priority workflow.
			claimed[directoryName] = true

			skill, err := loadSkill(secureRoot, relativePath, displayPath, directoryName, root.Source)
			if err != nil {
				if os.IsNotExist(err) {
					warnings = append(warnings, fmt.Sprintf("%s skill %s: SKILL.md is missing", root.Source, displayPath))
				} else {
					warnings = append(warnings, fmt.Sprintf("%s skill %s: %v", root.Source, displayPath, err))
				}
				continue
			}
			skillBytes := catalogSkillBytes(skill)
			if totalBytes+skillBytes > MaxCatalogBytes {
				warnings = append(warnings, fmt.Sprintf("skill catalog byte limit %d reached; %s ignored", MaxCatalogBytes, displayPath))
				continue
			}
			next[directoryName] = skill
			totalBytes += skillBytes
		}
		secureRoot.Close()
		if len(next) >= MaxSkillCount {
			break
		}
	}

	if c.plugins != nil {
		plugins, err := c.plugins.ClaudePlugins()
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("Claude plugins unavailable: %v", err))
		} else {
			c.loadPluginWorkflows(plugins, next, &totalBytes, &warnings)
		}
	}
	metadataAfter := c.metadataFingerprint()
	c.mu.Lock()
	c.skills = next
	c.warnings = append([]string(nil), warnings...)
	c.metadata = metadataAfter
	c.metadataIsStable = metadataBefore == metadataAfter
	c.revision++
	c.mu.Unlock()
	return warnings
}

// Revision identifies the last atomically published full catalog snapshot.
// It changes even when a forced Reload produces equal content; callers may use
// it only as a cache coherency token, never as durable project state.
func (c *Catalog) Revision() uint64 {
	c.mu.RLock()
	revision := c.revision
	c.mu.RUnlock()
	return revision
}

// metadataFingerprint is deliberately cheaper than Reload: it never opens or
// parses SKILL.md contents. Directory mtimes cover entry creation/removal;
// per-file metadata covers normal edits and atomic replacements. Every scan is
// bounded by the same entry limit as Reload and uses os.Root containment.
func (c *Catalog) metadataFingerprint() [sha256.Size]byte {
	// Build one bounded byte stream and hash it once. Writing every tiny field
	// through hash.Hash/io.WriteString made otherwise cheap metadata scans
	// allocate for each string and integer.
	var inline [4096]byte
	metadata := inline[:0]
	for _, root := range append(append([]Root(nil), c.roots...), c.additionalRoots...) {
		root = root.discoveryRoot()
		root.Path = filepath.Clean(strings.TrimSpace(root.Path))
		metadata = appendFingerprintString(metadata, root.Path)
		metadata = appendFingerprintString(metadata, root.Source)
		metadata = appendFingerprintString(metadata, root.Boundary)
		if root.Commands {
			metadata = appendFingerprintString(metadata, "commands")
		}
		if root.Path == "." {
			metadata = appendFingerprintString(metadata, "invalid-root")
			continue
		}
		rootInfo, rootStatErr := os.Lstat(root.Path)
		metadata = appendFingerprintFileInfo(metadata, rootInfo, rootStatErr)
		if rootStatErr != nil {
			// The root path is already part of the fingerprint. Retrying the same
			// absent/inaccessible path through os.Root only duplicates syscalls;
			// creation or permission repair changes the next Lstat result.
			continue
		}

		secureRoot, err := openSkillRoot(root)
		if err != nil {
			metadata = appendFingerprintError(metadata, err)
			continue
		}
		if root.Commands {
			files, err := commandFiles(secureRoot)
			metadata = appendFingerprintError(metadata, err)
			for _, path := range files {
				metadata = appendFingerprintString(metadata, path)
				info, err := secureRoot.Lstat(path)
				metadata = appendFingerprintFileInfo(metadata, info, err)
			}
			secureRoot.Close()
			continue
		}
		dir, err := secureRoot.Open(".")
		if err != nil {
			metadata = appendFingerprintError(metadata, err)
			secureRoot.Close()
			continue
		}
		entries, readErr := dir.ReadDir(MaxSkillScanEntries + 1)
		dir.Close()
		if readErr != nil && readErr != io.EOF {
			metadata = appendFingerprintError(metadata, readErr)
		}
		if len(entries) > MaxSkillScanEntries {
			entries = entries[:MaxSkillScanEntries]
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			metadata = appendFingerprintString(metadata, entry.Name())
			metadata = appendFingerprintUint64(metadata, uint64(entry.Type()))
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			info, statErr := secureRoot.Lstat(filepath.Join(entry.Name(), "SKILL.md"))
			metadata = appendFingerprintFileInfo(metadata, info, statErr)
		}
		secureRoot.Close()
	}
	return sha256.Sum256(metadata)
}

func appendFingerprintFileInfo(metadata []byte, info os.FileInfo, err error) []byte {
	if err != nil {
		return appendFingerprintError(metadata, err)
	}
	metadata = appendFingerprintString(metadata, "ok")
	metadata = appendFingerprintUint64(metadata, uint64(info.Mode()))
	metadata = appendFingerprintUint64(metadata, uint64(info.Size()))
	return appendFingerprintUint64(metadata, uint64(info.ModTime().UnixNano()))
}

func appendFingerprintError(metadata []byte, err error) []byte {
	metadata = appendFingerprintString(metadata, "error")
	switch {
	case err == nil:
		return metadata
	case os.IsNotExist(err):
		return appendFingerprintString(metadata, "not-exist")
	case os.IsPermission(err):
		return appendFingerprintString(metadata, "permission")
	default:
		return appendFingerprintString(metadata, err.Error())
	}
}

func appendFingerprintString(metadata []byte, value string) []byte {
	metadata = appendFingerprintUint64(metadata, uint64(len(value)))
	return append(metadata, value...)
}

func appendFingerprintUint64(metadata []byte, value uint64) []byte {
	var encoded [8]byte
	binary.LittleEndian.PutUint64(encoded[:], value)
	return append(metadata, encoded[:]...)
}

func openSkillRoot(root Root) (*os.Root, error) {
	rootPath, err := filepath.Abs(root.Path)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(root.Boundary) == "" {
		return os.OpenRoot(rootPath)
	}
	boundary, err := filepath.Abs(root.Boundary)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(boundary, rootPath)
	if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("skill root %s escapes boundary %s", rootPath, boundary)
	}
	boundaryRoot, err := os.OpenRoot(boundary)
	if err != nil {
		return nil, err
	}
	defer boundaryRoot.Close()
	return boundaryRoot.OpenRoot(rel)
}

func loadSkill(root *os.Root, relativePath, displayPath, invocationName, source string, command ...bool) (Skill, error) {
	info, err := root.Lstat(relativePath)
	if err != nil {
		return Skill{}, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return Skill{}, fmt.Errorf("SKILL.md must be a regular non-symlink file")
	}

	// os.Root keeps every open beneath the already-open catalog directory even
	// if the path is swapped between Lstat and Open.
	f, err := root.Open(relativePath)
	if err != nil {
		return Skill{}, err
	}
	defer f.Close()
	openedInfo, err := f.Stat()
	if err != nil || !openedInfo.Mode().IsRegular() {
		return Skill{}, fmt.Errorf("SKILL.md changed to a non-regular file during load")
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxSkillBytes+1))
	if err != nil {
		return Skill{}, err
	}
	if len(data) > MaxSkillBytes {
		return Skill{}, fmt.Errorf("file exceeds %d-byte limit", MaxSkillBytes)
	}
	if !utf8.Valid(data) {
		return Skill{}, fmt.Errorf("SKILL.md must be valid UTF-8")
	}

	return parseSkillData(data, displayPath, invocationName, source, command...)
}

func parseSkillData(data []byte, displayPath, invocationName, source string, command ...bool) (Skill, error) {
	if len(data) > MaxSkillBytes || !utf8.Valid(data) {
		return Skill{}, fmt.Errorf("skill must be bounded UTF-8")
	}
	isCommand := len(command) > 0 && command[0]
	if (isCommand || strings.HasPrefix(source, "claude-plugin:")) && !strings.HasPrefix(strings.TrimSpace(string(data)), "---") {
		data = append([]byte("---\n{}\n---\n"), data...)
	}
	fm, body, err := parseSkillDocument(string(data), isCommand)
	if err != nil {
		return Skill{}, err
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return Skill{}, fmt.Errorf("skill body is empty")
	}
	if _, err := ParseDynamicCommands(body); err != nil {
		return Skill{}, fmt.Errorf("dynamic context: %w", err)
	}

	displayName, err := boundedMetadataScalar(fm.Name, "name", maxDisplayNameBytes)
	if err != nil {
		return Skill{}, err
	}
	if displayName == "" {
		displayName = invocationName
	}
	description, err := boundedMetadataScalar(fm.Description, "description", maxDescriptionBytes)
	if err != nil {
		return Skill{}, err
	}
	if description == "" {
		description = boundedFallbackDescription(firstMarkdownParagraph(body), maxDescriptionBytes)
	}
	if description == "" && isCommand {
		description = "Run command " + invocationName
	}
	if description == "" && strings.HasPrefix(source, "claude-plugin:") {
		description = "Run plugin workflow " + invocationName
	}
	if description == "" {
		return Skill{}, fmt.Errorf("description is required when the body has no markdown paragraph")
	}
	whenToUse, err := boundedMetadataScalar(fm.WhenToUse, "when_to_use", maxWhenToUseBytes)
	if err != nil {
		return Skill{}, err
	}
	argumentHint, err := boundedMetadataScalar(fm.ArgumentHint, "argument-hint", maxArgumentHintBytes)
	if err != nil {
		return Skill{}, err
	}
	arguments, err := parseSkillArguments(fm.Arguments)
	if err != nil {
		return Skill{}, err
	}
	allowedTools, err := parseSkillAllowedTools(fm.AllowedTools)
	if err != nil {
		return Skill{}, err
	}
	disallowedTools, err := parseSkillDisallowedTools(fm.DisallowedTools)
	if err != nil {
		return Skill{}, err
	}
	skillHooks, err := hooks.ParseClaudeHooks(fm.Hooks)
	if err != nil {
		return Skill{}, fmt.Errorf("frontmatter hooks: %w", err)
	}

	userInvocable := true
	if fm.UserInvocable != nil {
		userInvocable = *fm.UserInvocable
	}
	background := true
	if fm.Background != nil {
		background = *fm.Background
	}
	return Skill{
		Name:                   invocationName,
		DisplayName:            displayName,
		Description:            description,
		WhenToUse:              whenToUse,
		ArgumentHint:           argumentHint,
		Arguments:              arguments,
		AllowedTools:           allowedTools,
		DisallowedTools:        disallowedTools,
		Body:                   body,
		Source:                 source,
		Path:                   displayPath,
		DisableModelInvocation: fm.DisableModelInvocation,
		UserInvocable:          userInvocable,
		Context:                fm.Context.Value,
		Agent:                  fm.Agent.Value,
		Background:             background,
		Model:                  strings.TrimSpace(fm.Model.Value),
		Effort:                 strings.TrimSpace(fm.Effort.Value),
		Hooks:                  skillHooks,
	}, nil
}

func parseSkillDisallowedTools(node yaml.Node) ([]string, error) {
	if node.Kind == 0 {
		return nil, nil
	}
	var raw []string
	switch node.Kind {
	case yaml.ScalarNode:
		return permission.ParseTemporaryToolDenyList(node.Value)
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
				return nil, fmt.Errorf("frontmatter disallowed-tools must contain only strings")
			}
			parsed, err := permission.ParseTemporaryToolDenyList(item.Value)
			if err != nil {
				return nil, fmt.Errorf("frontmatter disallowed-tools: %w", err)
			}
			raw = append(raw, parsed...)
		}
	default:
		return nil, fmt.Errorf("frontmatter disallowed-tools must be a space-separated string or a list of strings")
	}
	canonical, err := permission.CanonicalizeTemporaryToolDenies(raw)
	if err != nil {
		return nil, fmt.Errorf("frontmatter disallowed-tools: %w", err)
	}
	return canonical, nil
}

func parseSkillAllowedTools(node yaml.Node) ([]string, error) {
	if node.Kind == 0 {
		return nil, nil
	}
	var raw []string
	switch node.Kind {
	case yaml.ScalarNode:
		return permission.ParseTemporaryToolGrantList(node.Value)
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
				return nil, fmt.Errorf("frontmatter allowed-tools must contain only strings")
			}
			parsed, err := permission.ParseTemporaryToolGrantList(item.Value)
			if err != nil {
				return nil, fmt.Errorf("frontmatter allowed-tools: %w", err)
			}
			raw = append(raw, parsed...)
		}
	default:
		return nil, fmt.Errorf("frontmatter allowed-tools must be a space-separated string or a list of strings")
	}
	canonical, err := permission.CanonicalizeTemporaryToolGrants(raw)
	if err != nil {
		return nil, fmt.Errorf("frontmatter allowed-tools: %w", err)
	}
	return canonical, nil
}

func boundedMetadataScalar(node yaml.Node, field string, maxBytes int) (string, error) {
	if node.Kind == 0 {
		return "", nil
	}
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		return "", fmt.Errorf("frontmatter %s must be a string scalar", field)
	}
	if !utf8.ValidString(node.Value) {
		return "", fmt.Errorf("frontmatter %s must be valid UTF-8", field)
	}
	value := strings.Join(strings.Fields(node.Value), " ")
	if len(value) > maxBytes {
		return "", fmt.Errorf("frontmatter %s exceeds %d bytes", field, maxBytes)
	}
	return value, nil
}

func parseSkillArguments(node yaml.Node) ([]string, error) {
	if node.Kind == 0 {
		return nil, nil
	}
	var values []string
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Tag != "!!str" {
			return nil, fmt.Errorf("frontmatter arguments must be a space-separated string or a list of strings")
		}
		values = strings.Fields(node.Value)
	case yaml.SequenceNode:
		values = make([]string, 0, len(node.Content))
		for _, item := range node.Content {
			if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
				return nil, fmt.Errorf("frontmatter arguments must contain only string identifiers")
			}
			values = append(values, strings.TrimSpace(item.Value))
		}
	default:
		return nil, fmt.Errorf("frontmatter arguments must be a space-separated string or a list of strings")
	}

	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if len(value) > maxSkillArgumentBytes || !validArgumentName.MatchString(value) {
			return nil, fmt.Errorf("frontmatter argument %q is not a valid identifier", value)
		}
		if value == "ARGUMENTS" {
			return nil, fmt.Errorf("frontmatter argument %q is reserved", value)
		}
		if _, exists := seen[value]; exists {
			return nil, fmt.Errorf("frontmatter argument %q is duplicated", value)
		}
		seen[value] = struct{}{}
		result = append(result, value)
		if len(result) > maxSkillArgumentCount {
			return nil, fmt.Errorf("frontmatter arguments exceed %d unique identifiers", maxSkillArgumentCount)
		}
	}
	return result, nil
}

func firstMarkdownParagraph(body string) string {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	paragraph := make([]string, 0, 4)
	headingFallback := ""
	inFence := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			if len(paragraph) > 0 {
				return strings.Join(strings.Fields(strings.Join(paragraph, " ")), " ")
			}
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if trimmed == "" {
			if len(paragraph) > 0 {
				return strings.Join(strings.Fields(strings.Join(paragraph, " ")), " ")
			}
			continue
		}
		if len(paragraph) == 0 {
			if heading, ok := markdownHeading(trimmed); ok {
				if headingFallback == "" {
					headingFallback = heading
				}
				continue
			}
			if isMarkdownThematicBreak(trimmed) {
				continue
			}
		}
		paragraph = append(paragraph, trimmed)
	}
	if len(paragraph) > 0 {
		return strings.Join(strings.Fields(strings.Join(paragraph, " ")), " ")
	}
	return strings.Join(strings.Fields(headingFallback), " ")
}

func markdownHeading(line string) (string, bool) {
	count := 0
	for count < len(line) && count < 6 && line[count] == '#' {
		count++
	}
	if count == 0 || (count < len(line) && line[count] != ' ' && line[count] != '\t') {
		return "", false
	}
	return strings.TrimSpace(line[count:]), true
}

func isMarkdownThematicBreak(line string) bool {
	compact := strings.ReplaceAll(strings.ReplaceAll(line, " ", ""), "\t", "")
	if len(compact) < 3 {
		return false
	}
	marker := compact[0]
	if marker != '-' && marker != '*' && marker != '_' {
		return false
	}
	for i := 1; i < len(compact); i++ {
		if compact[i] != marker {
			return false
		}
	}
	return true
}

func boundedFallbackDescription(value string, maxBytes int) string {
	value = strings.TrimSpace(value)
	if len(value) <= maxBytes {
		return value
	}
	const ellipsis = "…"
	end := maxBytes - len(ellipsis)
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return strings.TrimSpace(value[:end]) + ellipsis
}

func catalogSkillBytes(skill Skill) int {
	total := len(skill.Name) + len(skill.DisplayName) + len(skill.Description) +
		len(skill.WhenToUse) + len(skill.ArgumentHint) + len(skill.Body) +
		len(skill.Source) + len(skill.Path)
	for _, argument := range skill.Arguments {
		total += len(argument)
	}
	for _, tool := range skill.AllowedTools {
		total += len(tool)
	}
	for _, tool := range skill.DisallowedTools {
		total += len(tool)
	}
	return total
}

func parseSkillDocument(document string, command ...bool) (skillFrontmatter, string, error) {
	document = strings.TrimPrefix(document, "\ufeff")
	document = strings.ReplaceAll(document, "\r\n", "\n")
	if !strings.HasPrefix(document, "---\n") {
		return skillFrontmatter{}, "", fmt.Errorf("YAML frontmatter is required")
	}
	rest := strings.TrimPrefix(document, "---\n")
	var fmText, body string
	if strings.HasPrefix(rest, "---\n") {
		// Empty frontmatter (`---` immediately followed by `---`) IS
		// terminated, but the `\n---\n` search below can't see a terminator
		// with zero bytes between the fences.
		fmText, body = "", strings.TrimPrefix(rest, "---\n")
	} else {
		idx := strings.Index(rest, "\n---\n")
		if idx < 0 {
			return skillFrontmatter{}, "", fmt.Errorf("unterminated frontmatter")
		}
		fmText, body = rest[:idx], rest[idx+len("\n---\n"):]
	}
	var fm skillFrontmatter
	decoder := yaml.NewDecoder(strings.NewReader(fmText))
	decoder.KnownFields(true)
	if err := decoder.Decode(&fm); err != nil {
		if err != io.EOF {
			return skillFrontmatter{}, "", fmt.Errorf("frontmatter: %w", err)
		}
		// Empty or comment-only frontmatter decodes to EOF — not an error:
		// name falls back to the directory name and description to the first
		// body paragraph, both designed fallbacks.
	}
	if len(command) > 0 && command[0] {
		// Command names come from the relative file path. Claude ignores name
		// and paths in legacy command files, while other execution controls
		// retain the same validation as skills.
		fm.Name, fm.Paths = yaml.Node{}, yaml.Node{}
	}
	if field := fm.unsupportedExecutionField(); field != "" {
		return fm, "", fmt.Errorf("frontmatter field %q is recognized but unsupported by this runtime", field)
	}
	if fm.Context.Kind != 0 && (fm.Context.Kind != yaml.ScalarNode || fm.Context.Tag != "!!str" || fm.Context.Value != "fork") {
		return fm, "", fmt.Errorf("frontmatter context must be fork")
	}
	if fm.Agent.Kind != 0 {
		if fm.Context.Value != "fork" {
			return fm, "", fmt.Errorf("frontmatter agent requires context: fork")
		}
		if fm.Agent.Kind != yaml.ScalarNode || fm.Agent.Tag != "!!str" || strings.TrimSpace(fm.Agent.Value) == "" || len(fm.Agent.Value) > 128 || strings.ContainsAny(fm.Agent.Value, "\n\r\x00") {
			return fm, "", fmt.Errorf("frontmatter agent must be a non-empty agent name")
		}
	}
	if fm.Background != nil && fm.Context.Value != "fork" {
		return fm, "", fmt.Errorf("frontmatter background requires context: fork")
	}
	for _, control := range []struct {
		name string
		node yaml.Node
	}{{"model", fm.Model}, {"effort", fm.Effort}} {
		if control.node.Kind == 0 {
			continue
		}
		value := strings.TrimSpace(control.node.Value)
		if control.node.Kind != yaml.ScalarNode || control.node.Tag != "!!str" || value == "" || len(value) > 128 || strings.ContainsAny(value, "\n\r\x00") {
			return fm, "", fmt.Errorf("frontmatter %s must be a non-empty scalar string", control.name)
		}
	}
	if fm.Effort.Kind != 0 {
		switch fm.Effort.Value {
		case "low", "medium", "high", "xhigh", "max":
		default:
			return fm, "", fmt.Errorf("frontmatter effort must be low, medium, high, xhigh, or max")
		}
	}
	return fm, body, nil
}

// Get returns a copy of a skill by its normalized name.
func (c *Catalog) Get(name string) (Skill, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	c.mu.RLock()
	skill, ok := c.skills[name]
	if !ok && !strings.Contains(name, ":") {
		for key, candidate := range c.skills {
			if candidate.plugin != nil && strings.HasSuffix(key, ":"+name) {
				if ok {
					ok = false
					break
				}
				skill, ok = candidate, true
			}
		}
	}
	c.mu.RUnlock()
	if ok {
		skill = cloneSkill(skill)
	}
	return skill, ok
}

// List returns all skills in deterministic name order.
func (c *Catalog) List() []Skill {
	c.mu.RLock()
	result := make([]Skill, 0, len(c.skills))
	for _, skill := range c.skills {
		result = append(result, cloneSkill(skill))
	}
	c.mu.RUnlock()
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

func cloneSkill(skill Skill) Skill {
	skill.Arguments = append([]string(nil), skill.Arguments...)
	skill.AllowedTools = append([]string(nil), skill.AllowedTools...)
	skill.DisallowedTools = append([]string(nil), skill.DisallowedTools...)
	skill.Hooks = hooks.CloneClaudeCommands(skill.Hooks)
	return skill
}

// Warnings returns the last reload's non-fatal discovery errors.
func (c *Catalog) Warnings() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]string(nil), c.warnings...)
}
