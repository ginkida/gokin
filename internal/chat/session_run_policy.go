package chat

import "slices"

// SessionRunPolicy records capability limits. Nil ceilings are unrestricted,
// and empty non-nil ceilings permit no tools or subagent types respectively.
type SessionRunPolicy struct {
	ToolCeiling     []string `json:"tool_ceiling"`
	SubagentCeiling []string `json:"subagent_ceiling"`
	DeniedRules     []string `json:"denied_rules,omitempty"`
	PermissionMode  string   `json:"permission_mode"`
	MainAgent       string   `json:"main_agent,omitempty"`
}

func CloneRunPolicy(policy *SessionRunPolicy) *SessionRunPolicy {
	if policy == nil {
		return nil
	}
	copy := *policy
	copy.ToolCeiling = slices.Clone(policy.ToolCeiling)
	copy.SubagentCeiling = slices.Clone(policy.SubagentCeiling)
	copy.DeniedRules = slices.Clone(policy.DeniedRules)
	return &copy
}

func (s *Session) SetRunPolicy(policy *SessionRunPolicy) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runPolicy = CloneRunPolicy(policy)
}

func (s *Session) RunPolicy() *SessionRunPolicy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return CloneRunPolicy(s.runPolicy)
}
