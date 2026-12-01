package permission

import (
	"context"
	"fmt"
)

// ConfirmWorktreeDiscard requests one-time approval from the current host,
// independently of allow rules, hook grants and bypass mode. The returned
// fence must be checked immediately before starting the destructive operation.
func (m *Manager) ConfirmWorktreeDiscard(ctx context.Context, reason string) (func() bool, error) {
	if m == nil || m.IsDontAsk() || m.SDKMode() == "plan" || PermissionPromptSuppressed(ctx) {
		return nil, fmt.Errorf("worktree discard requires explicit approval")
	}
	handler := PromptHandlerFromContext(ctx)
	input, ok := PromptInputFromContext(ctx)
	if handler == nil || !ok || input.ToolName != "exit_worktree" || input.ToolUseID == "" {
		return nil, fmt.Errorf("worktree discard requires an active approval host. Use action keep to preserve the worktree")
	}
	m.mu.RLock()
	revision := m.revision
	m.mu.RUnlock()
	modeCurrent := m.SDKModeFence()
	current := func() bool {
		m.mu.RLock()
		same := m.revision == revision
		m.mu.RUnlock()
		return same && modeCurrent() && ctx.Err() == nil && !m.IsDontAsk()
	}
	policy, err := m.Preflight(ctx, input.ToolName, input.Args, nil, nil, true)
	if err != nil || !policy.Allowed {
		return nil, fmt.Errorf("worktree discard is denied by the current permission policy")
	}
	if !current() {
		return nil, fmt.Errorf("worktree discard permission changed before approval")
	}
	req := NewRequest(input.ToolName, input.Args)
	req.Reason, req.RiskLevel, req.WorktreeDiscard = reason, RiskHigh, true
	promptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if mode := m.currentSDKModeContext(); mode != nil {
		stop := context.AfterFunc(mode, cancel)
		defer stop()
	}
	decision, err := handler(promptCtx, req)
	if err != nil {
		return nil, err
	}
	if !current() || promptCtx.Err() != nil {
		return nil, fmt.Errorf("worktree discard approval expired")
	}
	if decision != DecisionAllow || req.UpdatedInput != nil || req.PermissionUpdate != nil || req.RestrictPermissions != nil {
		return nil, fmt.Errorf("worktree discard requires one-time approval of the original request")
	}
	return current, nil
}
