package agent

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"

	"gokin/internal/claudesources"
	"gokin/internal/hooks"
	"gokin/internal/logging"
	"gokin/internal/securefs"
)

type claudeAgentDirectory struct {
	root, relative, source string
}

const claudeAgentRefreshInterval = time.Second

type claudeAgentFiles struct {
	workspaceRoots []string
	userDir        string
	managedDir     string
	additional     *claudeFileCatalog
	nextScan       time.Time
	warnings       []string
}

// ConfigureClaudeAgentFiles samples launch-time additional directories and
// enables on-demand updates for project, user and managed definitions.
func (r *AgentTypeRegistry) ConfigureClaudeAgentFiles(workspace, userDir, managedDir string, additionalDirs []string) {
	r.claudeFilesMu.Lock()
	defer r.claudeFilesMu.Unlock()
	files := &claudeAgentFiles{
		workspaceRoots: claudesources.RepositoryRoots(workspace),
		userDir:        userDir, managedDir: managedDir,
		additional: newClaudeFileCatalog(),
	}
	if policy, err := hooks.ReadClaudeManagedAgentPolicy(managedDir); err == nil && !policy.OnlyManagedFiles {
		var directories []claudeAgentDirectory
		for _, dir := range additionalDirs {
			directories = append(directories, claudeAgentDirectory{dir, filepath.Join(".claude", "agents"), "claude:additional"})
		}
		files.additional.scan(directories)
		for _, warning := range files.additional.warnings {
			logging.Warn("Claude agent type", "warning", warning)
		}
	}
	r.claudeFiles = files
	r.scanClaudeAgentFiles(files)
}

func (r *AgentTypeRegistry) refreshClaudeAgentFiles() {
	r.claudeFilesMu.Lock()
	defer r.claudeFilesMu.Unlock()
	if files := r.claudeFiles; files != nil && !time.Now().Before(files.nextScan) {
		r.scanClaudeAgentFiles(files)
	}
}

// scanClaudeAgentFiles gathers a complete replacement before publishing it.
// A failed managed policy read removes ordinary and managed imports until the
// policy is readable again. The registry never serves a partially merged scan.
func (r *AgentTypeRegistry) scanClaudeAgentFiles(files *claudeAgentFiles) {
	catalog := newClaudeFileCatalog()
	policy, err := hooks.ReadClaudeManagedAgentPolicy(files.managedDir)
	if err != nil {
		catalog.warnings = append(catalog.warnings, err.Error())
	} else {
		projectPath := filepath.Join(".claude", "agents")
		var directories []claudeAgentDirectory
		if files.managedDir != "" {
			directories = append(directories, claudeAgentDirectory{files.managedDir, projectPath, "claude:managed"})
		}
		if !policy.OnlyManagedFiles {
			for index, root := range files.workspaceRoots {
				if index == len(files.workspaceRoots)-1 {
					root = claudesources.WorktreeProjectRoot(root, "agents")
				}
				directories = append(directories, claudeAgentDirectory{root, projectPath, "claude:project"})
			}
		}
		catalog.scan(directories)
		if !policy.OnlyManagedFiles {
			catalog.mergeAdditional(files.additional)
			if files.userDir != "" {
				catalog.scan([]claudeAgentDirectory{{files.userDir, "agents", "claude:user"}})
			}
		}
	}
	files.nextScan = time.Now().Add(claudeAgentRefreshInterval)
	if !slices.Equal(files.warnings, catalog.warnings) {
		for _, warning := range catalog.warnings {
			logging.Warn("Claude agent type", "warning", warning)
		}
		files.warnings = catalog.warnings
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.claudeSideloadBlocked != policy.DisableSideloads || !reflect.DeepEqual(r.claudeFileTypes, catalog.types) {
		r.claudeSideloadBlocked = policy.DisableSideloads
		r.claudeFileTypes = catalog.types
		r.revision++
	}
}

type claudeFileCatalog struct {
	types      map[string]*DynamicAgentType
	fileSizes  map[string]int
	totalBytes int
	warnings   []string
}

func newClaudeFileCatalog() *claudeFileCatalog {
	return &claudeFileCatalog{types: make(map[string]*DynamicAgentType), fileSizes: make(map[string]int)}
}

func (c *claudeFileCatalog) mergeAdditional(additional *claudeFileCatalog) {
	for _, name := range slices.Sorted(maps.Keys(additional.types)) {
		if c.types[name] != nil {
			continue
		}
		size := additional.fileSizes[name]
		if len(c.types) >= maxPluginAgentCount || c.totalBytes+size > maxPluginAgentCatalogBytes {
			c.warnings = append(c.warnings, "additional agent catalog limit reached")
			return
		}
		c.types[name] = additional.types[name]
		c.totalBytes += size
	}
}

func (c *claudeFileCatalog) scan(directories []claudeAgentDirectory) {
	seenDirectories := make(map[string]bool)
	for _, directory := range directories {
		canonical, err := filepath.EvalSymlinks(directory.root)
		if err != nil {
			if !os.IsNotExist(err) {
				c.warnings = append(c.warnings, fmt.Sprintf("%s agents: %v", directory.source, err))
			}
			continue
		}
		if directory.source == "claude:project" && canonical != directory.root {
			c.warnings = append(c.warnings, fmt.Sprintf("%s agents: workspace path changed", directory.root))
			continue
		}
		key := filepath.Join(canonical, directory.relative)
		if seenDirectories[key] {
			continue
		}
		seenDirectories[key] = true
		if len(c.types) >= maxPluginAgentCount || c.totalBytes >= maxPluginAgentCatalogBytes {
			break
		}
		root, err := os.OpenRoot(canonical)
		if err != nil {
			c.warnings = append(c.warnings, fmt.Sprintf("%s agents: %v", directory.source, err))
			continue
		}
		warn := func(err error) { c.warnings = append(c.warnings, fmt.Sprintf("%s agents: %v", directory.source, err)) }
		limitWarned := false
		walkClaudeAgentFiles(root, directory.relative, func(relative, _ string) {
			if len(c.types) >= maxPluginAgentCount || c.totalBytes >= maxPluginAgentCatalogBytes {
				if !limitWarned {
					warn(fmt.Errorf("agent catalog limit reached"))
					limitWarned = true
				}
				return
			}
			data, err := readClaudeAgentFile(canonical, relative, min(maxAgentTypeBytes, maxPluginAgentCatalogBytes-c.totalBytes))
			if err != nil {
				warn(fmt.Errorf("%s: %w", relative, err))
				return
			}
			c.totalBytes += len(data)
			definition, err := parseClaudeAgent(data, "", "", nil)
			if err != nil {
				warn(fmt.Errorf("%s: %w", relative, err))
				return
			}
			if definition != nil && c.types[definition.Name] == nil {
				definition.Source = directory.source
				c.types[definition.Name] = definition
				c.fileSizes[definition.Name] = len(data)
			}
		}, warn)
		_ = root.Close()
	}
}

// Stop at the nearest worktree boundary, including a linked worktree's .git
// file. Outside Git, only the launch directory contributes project agents.
func readClaudeAgentFile(root, relative string, limit int) ([]byte, error) {
	file, err := securefs.OpenRootRegularRead(root, relative)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > int64(limit) {
		return nil, fmt.Errorf("agent file exceeds %d-byte limit", limit)
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("agent file exceeds %d-byte limit", limit)
	}
	return data, nil
}
