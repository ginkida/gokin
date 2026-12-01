package hooks

import (
	"bytes"
	"encoding/json"
	"fmt"
)

const (
	flagHookProvenance = "claude:flag"
	sdkFlagHookLayer   = "sdk"
)

type ClaudeFlagHooks struct {
	definitions []ClaudeCommand
	fingerprint string
}

// PrepareClaudeFlagHooks validates a flag settings hook map before the
// application accepts it. A JSON null represents an empty layer.
func PrepareClaudeFlagHooks(raw []byte) (*ClaudeFlagHooks, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > 2<<20 || !json.Valid(raw) {
		return nil, fmt.Errorf("settings hooks must be valid JSON up to 2 MiB")
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return &ClaudeFlagHooks{}, nil
	}
	fields, err := settingsFields(append(append([]byte(`{"hooks":`), raw...), '}'), false)
	if err != nil {
		return nil, fmt.Errorf("settings hooks: %w", err)
	}
	definitions, err := parseClaudeHooks(*fields.hooks, 256, true)
	if err != nil {
		return nil, fmt.Errorf("settings hooks: %w", err)
	}
	return &ClaudeFlagHooks{definitions: definitions, fingerprint: CommandFingerprint(definitions)}, nil
}

func (h *ClaudeFlagHooks) count() int {
	if h == nil {
		return 0
	}
	return len(h.definitions)
}

func (m *Manager) ConfigureClaudeFlagHooks(hooks *ClaudeFlagHooks) {
	m.claudeMu.Lock()
	defer m.claudeMu.Unlock()
	m.claudeLaunchFlagHooks = hooks
}

func (m *Manager) ValidateSDKFlagHooks(hooks *ClaudeFlagHooks) error {
	m.claudeMu.Lock()
	defer m.claudeMu.Unlock()
	if hooks.count() == 0 {
		return nil
	}
	combined := m.claudeLaunchFlagHooks.count() + hooks.count()
	m.mu.RLock()
	scope, enabled := m.claudeScope, m.unmanagedHooksEnabledLocked()
	m.mu.RUnlock()
	if enabled && scope != nil {
		scope.mu.Lock()
		combined = max(combined, scope.count-len(scope.groups[flagHookProvenance+":"+sdkFlagHookLayer])+hooks.count())
		scope.mu.Unlock()
	}
	if combined > 256 {
		return fmt.Errorf("Claude settings hooks exceed 256 handlers after the SDK update")
	}
	return nil
}

func (m *Manager) SetSDKFlagHooks(hooks *ClaudeFlagHooks) {
	m.claudeMu.Lock()
	defer m.claudeMu.Unlock()
	m.claudeLiveFlagHooks = hooks
}
