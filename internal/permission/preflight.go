package permission

import (
	"context"
	"strings"
)

type permissionPreflightKey struct{}
type directHostReadKey struct{}

// AllowsDirectHostRead applies Read policy without a model invocation or an
// approval channel. Model grants and remembered approvals do not authorize
// direct filesystem access by an SDK host.
func (m *Manager) AllowsDirectHostRead(ctx context.Context, workDir, path string) bool {
	if m == nil {
		return false
	}
	ctx = ContextWithWorkDir(ctx, workDir)
	ctx = context.WithValue(ctx, directHostReadKey{}, true)
	result, err := m.Check(ctx, "read", map[string]any{"file_path": path})
	return err == nil && result.Allowed
}

// Preflight uses the dispatcher's policy evaluator without prompting or
// recording a user decision. An interactive ask remains eligible to execute;
// without an approval channel it is denied, just as at dispatch time.
func (m *Manager) Preflight(ctx context.Context, toolName string, args map[string]any, grants, denies []string, canPrompt bool) (*Response, error) {
	ctx = context.WithValue(ctx, permissionPreflightKey{}, canPrompt)
	return m.CheckWithTemporaryToolRules(ctx, toolName, args, grants, denies)
}

// UnconditionallyDenied classifies all inputs, never a sample argument map.
// Scoped allows keep an ask tool available even when other inputs need approval.
// The caller must also account for invocation-local grants and pre-tool hooks.
func (m *Manager) UnconditionallyDenied(ctx context.Context, toolName string, headless bool) bool {
	if m == nil {
		return false
	}
	// Scoped managers follow parent revocations through the same refresh path
	// as Check. A session decision for one input cannot classify all inputs.
	_ = m.refreshFromParent(ctx, toolName, nil, WorkDirFromContext(ctx))
	m.mu.RLock()
	defer m.mu.RUnlock()
	canonical := canonicalInvocationTool(ctx, toolName)
	if runRulesHideTool(m.runRules, toolName, canonical, headless) ||
		m.filePolicy.hidesTool(toolName, canonical, headless) {
		return true
	}
	if !m.enabled && m.sdkMode == "" {
		return false
	}
	policy := sdkModeToolPolicy(ctx, m.sdkMode, m.rules, toolName)
	if policy == LevelDeny {
		return true
	}
	if policy == LevelAllow || !headless {
		return false
	}
	// dontAsk still permits conservative read-only Bash inputs. Session
	// approvals are input-scoped; retain the tool if any might apply.
	dontAsk := m.dontAsk
	if m.sdkMode != "" {
		dontAsk = m.sdkMode == "dontAsk"
	}
	if toolName == "bash" && (dontAsk || m.sdkMode == "plan" && SDKPlanShellAvailable(ctx) ||
		m.sdkMode == "acceptEdits" && !m.filePolicy.ManagedOnly) || m.sessionCache.Len() > 0 {
		return false
	}
	for _, rule := range m.runRules.Allow {
		name, _, _ := strings.Cut(rule, "(")
		if toolRuleNameMatches(name, toolName) || toolRuleNameMatches(name, canonical) {
			return false
		}
	}
	return !m.filePolicy.mayAllowTool(toolName, canonical)
}

// RunRulesHideTool reports whether a process-scoped rule removes the whole
// tool from the schema, including when a skill can eventually grant it.
func (m *Manager) RunRulesHideTool(ctx context.Context, toolName string, withoutApproval bool) bool {
	if m == nil {
		return false
	}
	_ = m.refreshFromParent(ctx, toolName, nil, WorkDirFromContext(ctx))
	m.mu.RLock()
	defer m.mu.RUnlock()
	canonical := canonicalInvocationTool(ctx, toolName)
	return runRulesHideTool(m.runRules, toolName, canonical, withoutApproval) ||
		m.filePolicy.hidesTool(toolName, canonical, withoutApproval)
}

func runRulesHideTool(rules RunToolRules, toolName, canonical string, withoutApproval bool) bool {
	for _, rule := range rules.Deny {
		if ToolDenyRuleMatchesName(rule, toolName) || ToolDenyRuleMatchesName(rule, canonical) {
			return true
		}
	}
	if withoutApproval {
		for _, rule := range rules.Ask {
			if ToolDenyRuleMatchesName(rule, toolName) || ToolDenyRuleMatchesName(rule, canonical) {
				return true
			}
		}
	}
	return false
}
