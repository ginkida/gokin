package permission

import (
	"context"
	"runtime"
)

type localSDKPlanModeKey struct{}

func ContextWithLocalSDKPlanMode(ctx context.Context) context.Context {
	return context.WithValue(ctx, localSDKPlanModeKey{}, true)
}

func SDKPlanFileReviewAvailable(ctx context.Context) bool {
	review, _ := ctx.Value(localSDKPlanModeKey{}).(bool)
	return review && !PermissionPromptSuppressed(ctx) && PromptHandlerFromContext(ctx) != nil
}

func SDKPlanShellAvailable(ctx context.Context) bool {
	local, _ := ctx.Value(localSDKPlanModeKey{}).(bool)
	return local && runtime.GOOS != "windows" && !PermissionPromptSuppressed(ctx)
}

func IsSDKPlanFileTool(name string) bool {
	return name == "edit" || name == "write" || name == "notebook_edit"
}

// SetSDKMode overlays the native permission rules for this process session.
// Changing it revokes earlier cached decisions and pending approvals.
func (m *Manager) SetSDKMode(mode string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sdkMode == mode {
		return
	}
	m.sdkMode = mode
	m.invalidateSDKAuthorityLocked()
}

func (m *Manager) invalidateSDKAuthorityLocked() {
	if m.cancelSDKMode != nil {
		m.cancelSDKMode()
	}
	m.sdkModeContext, m.cancelSDKMode = context.WithCancel(context.Background())
	m.sdkModeRevision++
	m.revision++
	m.sessionCache.Clear()
}

func (m *Manager) currentSDKModeContext() context.Context {
	for m.parent != nil {
		m = m.parent
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sdkModeContext
}

func (m *Manager) SDKMode() string {
	if m == nil {
		return ""
	}
	for m.parent != nil {
		m = m.parent
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sdkMode
}

// SDKModeFence is checked just before dispatch. A mode or rules change revokes
// authority held by an earlier approval or hook.
func (m *Manager) SDKModeFence() func() bool {
	if m == nil {
		return func() bool { return true }
	}
	for m.parent != nil {
		m = m.parent
	}
	m.mu.RLock()
	revision := m.sdkModeRevision
	m.mu.RUnlock()
	return func() bool {
		m.mu.RLock()
		defer m.mu.RUnlock()
		return m.sdkModeRevision == revision
	}
}

func sdkModeToolPolicy(ctx context.Context, mode string, rules *Rules, toolName string) Level {
	policy := invocationToolPolicy(ctx, rules, toolName)
	if policy == LevelDeny {
		return policy
	}
	switch mode {
	case "acceptEdits":
		switch toolName {
		case "write", "edit", "notebook_edit", "batch", "refactor", "copy", "move", "mkdir", "delete":
			return LevelAllow
		}
	case "bypassPermissions":
		canonical := canonicalInvocationTool(ctx, toolName)
		if value, exists := rules.ToolPolicies[toolName]; exists && value == LevelAsk {
			return LevelAsk
		}
		if value, exists := rules.ToolPolicies[canonical]; exists && value == LevelAsk {
			return LevelAsk
		}
		return LevelAllow
	}
	return policy
}
