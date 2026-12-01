package claudesources

import (
	"encoding/json"
	"fmt"
)

type WorktreeBaseRef string

const (
	WorktreeBaseFresh WorktreeBaseRef = "fresh"
	WorktreeBaseHead  WorktreeBaseRef = "head"
)

// ParseWorktreeBaseRef parses the baseRef property, independent of other
// worktree settings in the same document.
func ParseWorktreeBaseRef(value json.RawMessage) (WorktreeBaseRef, error) {
	if len(value) == 0 || isSettingsNull(value) {
		return "", nil
	}
	var base WorktreeBaseRef
	if err := json.Unmarshal(value, &base); err == nil && (base == WorktreeBaseHead || base == WorktreeBaseFresh) {
		return base, nil
	}
	return "", fmt.Errorf("baseRef must be fresh or head")
}
