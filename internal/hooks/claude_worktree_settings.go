package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gokin/internal/claudesources"
	"gokin/internal/securefs"
)

// ClaudeWorktreeSandboxBlocksRefresh suppresses startup changes when any of
// the applicable settings requests a sandbox or cannot be checked.
func ClaudeWorktreeSandboxBlocksRefresh(main, checkout string) bool {
	var paths []string
	for _, dir := range []string{main, checkout} {
		paths = append(paths, filepath.Join(dir, ".claude", "settings.json"), filepath.Join(dir, ".claude", "settings.local.json"))
	}
	if dir, err := ClaudeUserSettingsDir(); err == nil && dir != "" {
		paths = append(paths, filepath.Join(dir, "settings.json"))
	}
	managed, _, err := managedSettingsSources(ClaudeManagedSettingsDir())
	if err != nil {
		return true
	}
	for _, source := range managed {
		paths = append(paths, source.path)
	}
	for _, path := range paths {
		data, err := securefs.ReadResolvedRegularFile(path, maxClaudeSettingsBytes)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		var settings struct {
			Sandbox struct {
				Enabled bool `json:"enabled"`
			} `json:"sandbox"`
		}
		if err != nil || json.Unmarshal(data, &settings) != nil || settings.Sandbox.Enabled {
			return true
		}
	}
	return false
}

// ClaudeWorktreeRetentionDays reads the retention scalar without running
// settings hooks. An unreadable or invalid source prevents a sweep.
func ClaudeWorktreeRetentionDays(workDir, userDir, managedDir string, selection claudesources.Selection, flag *int) (int, error) {
	days := 30
	var paths []string
	if userDir != "" && selection.Includes(claudesources.User) {
		paths = append(paths, filepath.Join(userDir, "settings.json"))
	}
	if selection.Includes(claudesources.Project) {
		paths = append(paths, filepath.Join(workDir, ".claude", "settings.json"))
	}
	if selection.Includes(claudesources.Local) {
		paths = append(paths, claudesources.LocalSettingsPaths(workDir)...)
	}
	read := func(path string) error {
		data, err := securefs.ReadResolvedRegularFile(path, maxClaudeSettingsBytes)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := parseClaudeSettingsObject(data); err != nil {
			return err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		value, err := claudesources.ParseCleanupPeriodDays(fields["cleanupPeriodDays"])
		if value != nil {
			days = *value
		}
		return err
	}
	for _, path := range paths {
		if err := read(path); err != nil {
			return 0, err
		}
	}
	if flag != nil {
		days = *flag
	}
	managed, _, err := managedSettingsSources(managedDir)
	if err != nil {
		return 0, err
	}
	for _, source := range managed {
		if err := read(source.path); err != nil {
			return 0, err
		}
	}
	return days, nil
}

// ReadClaudeWorktreeBaseRef resolves the launch workspace's base selection.
// This scalar can be read independently of hook execution and project trust.
func ReadClaudeWorktreeBaseRef(workDir, userDir, managedDir string, selection claudesources.Selection, flag claudesources.WorktreeBaseRef) (claudesources.WorktreeBaseRef, error) {
	base := claudesources.WorktreeBaseFresh
	if canonical, err := filepath.EvalSymlinks(workDir); err == nil {
		workDir = canonical
	}
	var ordinary []string
	if userDir != "" && selection.Includes(claudesources.User) {
		ordinary = append(ordinary, filepath.Join(userDir, "settings.json"))
	}
	if selection.Includes(claudesources.Project) {
		ordinary = append(ordinary, filepath.Join(workDir, ".claude", "settings.json"))
	}
	if selection.Includes(claudesources.Local) {
		ordinary = append(ordinary, claudesources.LocalSettingsPaths(workDir)...)
	}
	for _, path := range ordinary {
		if data, err := securefs.ReadResolvedRegularFile(path, maxClaudeSettingsBytes); err == nil {
			if selected, err := worktreeBaseRef(data); err == nil && selected != "" {
				base = selected
			}
		}
	}
	if flag != "" {
		base = flag
	}

	managed, _, err := managedSettingsSources(managedDir)
	if err != nil {
		return "", err
	}
	totalBytes := 0
	for _, source := range managed {
		data, err := readClaudeSettings(source.path)
		if err != nil {
			return "", err
		}
		totalBytes += len(data)
		if totalBytes > maxManagedSettingsBytes {
			return "", fmt.Errorf("managed worktree settings exceed 16 MiB in total")
		}
		selected, err := worktreeBaseRef(data)
		if err != nil {
			return "", fmt.Errorf("Claude settings %s: %w", source.path, err)
		}
		if selected != "" {
			base = selected
		}
	}
	return base, nil
}

func worktreeBaseRef(data []byte) (claudesources.WorktreeBaseRef, error) {
	if len(data) == 0 {
		return "", nil
	}
	if _, err := parseClaudeSettingsObject(data); err != nil {
		return "", err
	}
	var fields struct {
		Worktree map[string]json.RawMessage `json:"worktree"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return "", err
	}
	return claudesources.ParseWorktreeBaseRef(fields.Worktree["baseRef"])
}
