package permission

import "context"

type readRulesKey struct{}

// ContextWithReadRules lets a tool that reports many files at once ask about
// each of them: its permission check saw no path. skillDenies returns the deny
// rules of the skills active at the time of the question and may be nil.
func ContextWithReadRules(ctx context.Context, manager *Manager, skillDenies func() []string, workDir string) context.Context {
	return context.WithValue(ctx, readRulesKey{}, func(ctx context.Context, path string) bool {
		args := map[string]any{"file_path": path}
		if skillDenies != nil && TemporaryToolRulesDeny(skillDenies(), "read", args, workDir) {
			return true
		}
		return manager != nil && manager.readDenied(ctx, args, workDir)
	})
}

// ReadDenied reports whether a deny rule forbids reading path, absolute or
// relative to the workspace. It never prompts. A file that only needs approval
// is not denied, and without a policy in ctx nothing is.
func ReadDenied(ctx context.Context, path string) bool {
	denied, _ := ctx.Value(readRulesKey{}).(func(context.Context, string) bool)
	return denied != nil && denied(ctx, path)
}

func (m *Manager) readDenied(ctx context.Context, args map[string]any, workDir string) bool {
	if m.refreshFromParent(ctx, "read", args, workDir) != nil {
		return true
	}
	m.mu.RLock()
	rules, runRules, filePolicy := m.rules, m.runRules, m.filePolicy
	enabled := m.enabled || m.sdkMode != ""
	m.mu.RUnlock()
	return enabled && rules.GetPolicy("read") == LevelDeny ||
		TemporaryToolRulesDeny(runRules.Deny, "read", args, workDir) ||
		filePolicy.matches(ctx, LevelDeny, "read", args, workDir)
}
